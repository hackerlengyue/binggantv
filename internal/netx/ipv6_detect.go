package netx

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultIPv6CacheTTL is how long a cached AAAA reachability answer stays
	// fresh before the host is probed again.
	DefaultIPv6CacheTTL = 10 * time.Minute
	// DefaultIPv6CacheCapacity bounds the detector cache so scrolling through
	// thousands of channels cannot grow it without bound.
	DefaultIPv6CacheCapacity = 512
	// DefaultIPv6LookupTimeout bounds a single AAAA lookup so a slow resolver
	// cannot stall a refresh for long.
	DefaultIPv6LookupTimeout = 2 * time.Second
	maxConcurrentIPv6Probes  = 16
)

// ipv6CacheEntry is one cached reachability answer for a hostname.
type ipv6CacheEntry struct {
	hasIPv6 bool
	expires time.Time
}

type ipv6Flight struct {
	done    chan struct{}
	hasIPv6 bool
	retry   bool
}

// IPv6Detector reports whether a channel URL resolves to a usable IPv6 address
// (APTV Ch. 6.7). Results, including negative ones and lookup failures, are
// cached per hostname in a bounded TTL cache so channel lists can be refreshed
// repeatedly without hammering DNS.
//
// A zero value is ready to use. All methods are safe for concurrent use; the
// mutex is never held while a DNS lookup is in flight, which keeps
// CachedHasIPv6 safe to call from UI render frames.
type IPv6Detector struct {
	mu         sync.Mutex
	cache      map[string]ipv6CacheEntry
	flights    map[string]*ipv6Flight
	probeSlots chan struct{}

	// lookupIPFn resolves host; overridable in tests for deterministic results.
	lookupIPFn func(ctx context.Context, host string) ([]netip.Addr, error)
	// now returns the cache clock; overridable in tests for TTL checks.
	now func() time.Time

	ttl           time.Duration
	maxEntries    int
	lookupTimeout time.Duration
}

// NewIPv6Detector returns a detector with the default TTL, capacity, timeout
// and system AAAA resolver.
func NewIPv6Detector() *IPv6Detector {
	return &IPv6Detector{
		cache:         make(map[string]ipv6CacheEntry),
		lookupIPFn:    ipv6DefaultLookup,
		now:           time.Now,
		ttl:           DefaultIPv6CacheTTL,
		maxEntries:    DefaultIPv6CacheCapacity,
		lookupTimeout: DefaultIPv6LookupTimeout,
	}
}

// defaultsLocked fills in configuration for zero-value detectors.
func (d *IPv6Detector) defaultsLocked() {
	if d.cache == nil {
		d.cache = make(map[string]ipv6CacheEntry)
	}
	if d.probeSlots == nil {
		d.probeSlots = make(chan struct{}, maxConcurrentIPv6Probes)
	}
	if d.lookupIPFn == nil {
		d.lookupIPFn = ipv6DefaultLookup
	}
	if d.now == nil {
		d.now = time.Now
	}
	if d.ttl <= 0 {
		d.ttl = DefaultIPv6CacheTTL
	}
	if d.maxEntries <= 0 {
		d.maxEntries = DefaultIPv6CacheCapacity
	}
	if d.lookupTimeout <= 0 {
		d.lookupTimeout = DefaultIPv6LookupTimeout
	}
}

// ipv6DefaultLookup performs an AAAA-only lookup with the system resolver.
func ipv6DefaultLookup(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip6", host)
}

// IsIPv6LiteralURL reports whether rawURL's host is an IPv6 literal, without
// any DNS traffic. Both bracketed authority forms ("http://[2001:db8::1]:8080")
// and bare literals ("2001:db8::1", "[2001:db8::1]:8080") are recognized.
// IPv4-mapped forms such as "::ffff:192.0.2.1" are treated as IPv4, not IPv6.
func IsIPv6LiteralURL(rawURL string) bool {
	host := ipv6HostFromURL(rawURL)
	if host == "" {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return addr.Is6() && !addr.Is4In6()
}

// HasIPv6 reports whether the host of rawURL has a usable IPv6 address.
//
// IPv6 literals return true immediately and IPv4 literals return false
// immediately; neither touches the cache or DNS. Other hosts use the bounded
// TTL cache and share one lookup per hostname with a lookupTimeout deadline.
// Each caller can cancel its wait independently. Shared lookup failures are
// negatively cached so a dead host is not retried on every render.
func (d *IPv6Detector) HasIPv6(ctx context.Context, rawURL string) bool {
	if d == nil {
		return false
	}
	rawHost := ipv6HostFromURL(rawURL)
	if rawHost == "" {
		return false
	}
	if addr, err := netip.ParseAddr(rawHost); err == nil {
		return addr.Is6() && !addr.Is4In6()
	}

	host := ipv6NormalizeHost(rawHost)
	if host == "" {
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		// IPv4 (plain, mapped, or otherwise unmappable to IPv6) literal.
		return addr.Is6() && !addr.Is4In6()
	}

	if ctx == nil {
		ctx = context.Background()
	}

	for {
		d.mu.Lock()
		d.defaultsLocked()
		if has, known, _ := d.cachedValueLocked(host); known {
			d.mu.Unlock()
			return has
		}
		flight := d.flights[host]
		if flight == nil {
			flight = &ipv6Flight{done: make(chan struct{})}
			if d.flights == nil {
				d.flights = make(map[string]*ipv6Flight)
			}
			d.flights[host] = flight
			lookup, timeout := d.lookupIPFn, d.lookupTimeout
			d.mu.Unlock()

			d.startIPv6Lookup(ctx, host, flight, lookup, timeout)
		} else {
			d.mu.Unlock()
		}

		select {
		case <-flight.done:
			if !flight.retry || ctx.Err() != nil {
				return flight.hasIPv6
			}
		case <-ctx.Done():
			return false
		}
	}
}

func (d *IPv6Detector) startIPv6Lookup(ctx context.Context, host string, flight *ipv6Flight, lookup func(context.Context, string) ([]netip.Addr, error), timeout time.Duration) {
	// Wait for capacity before spawning a resolver goroutine. Once running,
	// the lookup can finish even if its original caller stops waiting.
	select {
	case d.probeSlots <- struct{}{}:
		if ctx.Err() == nil {
			go func() {
				defer func() { <-d.probeSlots }()
				d.resolveIPv6(context.WithoutCancel(ctx), host, flight, lookup, timeout)
			}()
			return
		}
		<-d.probeSlots
	case <-ctx.Done():
	}
	// No probe ran. Live callers sharing this flight can try again.
	flight.retry = true
	d.finishIPv6Flight(host, flight)
}

func (d *IPv6Detector) resolveIPv6(ctx context.Context, host string, flight *ipv6Flight, lookup func(context.Context, string) ([]netip.Addr, error), timeout time.Duration) {
	defer d.finishIPv6Flight(host, flight)
	lookupCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	addrs, err := lookup(lookupCtx, host)
	flight.hasIPv6 = ipv6ContainsUsableAddr(addrs)

	d.mu.Lock()
	defer d.mu.Unlock()
	ttl := d.ttl
	var dnsErr *net.DNSError
	if err != nil && !flight.hasIPv6 && !(errors.As(err, &dnsErr) && dnsErr.IsNotFound) {
		ttl = min(ttl, 15*time.Second)
	}
	d.storeResultLocked(host, flight.hasIPv6, ttl)
}

func (d *IPv6Detector) finishIPv6Flight(host string, flight *ipv6Flight) {
	d.mu.Lock()
	delete(d.flights, host)
	close(flight.done)
	d.mu.Unlock()
}

// CachedHasIPv6 answers from literals and the TTL cache only; it never performs
// a DNS lookup and never blocks on one. known is false when the host is neither
// a literal nor a fresh cache entry, letting the UI show a "checking" state and
// schedule a background HasIPv6 call.
func (d *IPv6Detector) CachedHasIPv6(rawURL string) (hasIPv6 bool, known bool) {
	hasIPv6, known, _ = d.CachedHasIPv6Until(rawURL)
	return
}

// CachedHasIPv6Until also returns the deadline of a cached hostname answer.
// Literal addresses have no cache deadline.
func (d *IPv6Detector) CachedHasIPv6Until(rawURL string) (hasIPv6 bool, known bool, expires time.Time) {
	if d == nil {
		return false, false, time.Time{}
	}
	rawHost := ipv6HostFromURL(rawURL)
	if rawHost == "" {
		return false, false, time.Time{}
	}
	if addr, err := netip.ParseAddr(rawHost); err == nil {
		return addr.Is6() && !addr.Is4In6(), true, time.Time{}
	}

	host := ipv6NormalizeHost(rawHost)
	if host == "" {
		return false, false, time.Time{}
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Is6() && !addr.Is4In6(), true, time.Time{}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.defaultsLocked()
	return d.cachedValueLocked(host)
}

// cachedValueLocked returns a fresh cached answer, evicting an expired entry.
func (d *IPv6Detector) cachedValueLocked(host string) (bool, bool, time.Time) {
	now := d.now()
	entry, ok := d.cache[host]
	if !ok {
		return false, false, time.Time{}
	}
	if !now.Before(entry.expires) {
		delete(d.cache, host)
		return false, false, time.Time{}
	}
	return entry.hasIPv6, true, entry.expires
}

// storeResultLocked inserts an answer, purging expired entries and evicting the
// entry closest to expiry only when adding a new key would reach capacity.
func (d *IPv6Detector) storeResultLocked(host string, hasIPv6 bool, ttl time.Duration) {
	now := d.now()
	if _, exists := d.cache[host]; !exists && len(d.cache) >= d.maxEntries {
		d.evictLocked(now)
	}
	d.cache[host] = ipv6CacheEntry{hasIPv6: hasIPv6, expires: now.Add(ttl)}
}

// evictLocked drops expired entries and shrinks the cache below maxEntries so
// the following insert cannot exceed the bound.
func (d *IPv6Detector) evictLocked(now time.Time) {
	if len(d.cache) < d.maxEntries {
		return
	}
	for host, entry := range d.cache {
		if !now.Before(entry.expires) {
			delete(d.cache, host)
		}
	}
	for len(d.cache) >= d.maxEntries {
		oldestHost := ""
		var oldestExpiry time.Time
		for host, entry := range d.cache {
			if oldestHost == "" || entry.expires.Before(oldestExpiry) {
				oldestHost, oldestExpiry = host, entry.expires
			}
		}
		if oldestHost == "" {
			return
		}
		delete(d.cache, oldestHost)
	}
}

// ipv6ContainsUsableAddr reports whether any resolved address is genuine IPv6.
// IPv4-mapped entries are unmapped first and therefore do not count.
func ipv6ContainsUsableAddr(addrs []netip.Addr) bool {
	for _, addr := range addrs {
		if addr.Unmap().Is6() {
			return true
		}
	}
	return false
}

// ipv6NormalizeHost canonicalizes a hostname for the DNS query and cache key.
// It lowercases ASCII letters and trims whitespace/brackets, but deliberately
// preserves a trailing root dot: "example.com." is an absolute FQDN that must
// be queried with the dot (bypassing OS DNS search suffixes) and must never
// share a cache entry with the relative name "example.com".
func ipv6NormalizeHost(host string) string {
	host = strings.TrimSpace(host)
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = strings.TrimSpace(host[1 : len(host)-1])
	}
	if host == "" {
		return ""
	}
	root := ""
	if strings.HasSuffix(host, ".") {
		host = strings.TrimSuffix(host, ".")
		root = "."
	}
	host = strings.ToLower(host)
	if host == "" {
		return ""
	}
	return host + root
}

// ipv6HostFromURL extracts the hostname from a URL, tolerating bracketed and
// bare IPv6 literals that net/url rejects or mis-splits. It never resolves DNS.
func ipv6HostFromURL(rawURL string) string {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return ""
	}

	// Zero-alloc fast path for common http(s)://host[:port]/... URLs without
	// brackets, userinfo, percent escapes, or control bytes.
	if host, ok := fastHTTPURLHost(s); ok {
		return host
	}

	if u, err := url.Parse(s); err == nil && u.Host != "" {
		// Older net/url modes mis-split unbracketed IPv6 authorities
		// ("http://2001:db8::1/x" yields Hostname "2001:db8:"), so try a
		// literal parse of the raw authority before trusting Hostname.
		if literal := ipv6LiteralHost(u.Host); literal != "" {
			return literal
		}
		if host := u.Hostname(); validIPv6Host(host) {
			return host
		}
	}

	// Strict net/url parsing (GODEBUG urlstrictcolons=1, the default for this
	// module) rejects unbracketed IPv6 authorities outright. Extract the
	// authority manually so "http://[2001:db8::1]" and its bare spelling both
	// get the zero-DNS fast path.
	if i := strings.Index(s, "://"); i >= 0 {
		rest := s[i+3:]
		if cut := strings.IndexAny(rest, "/?#"); cut >= 0 {
			rest = rest[:cut]
		}
		if literal := ipv6LiteralHost(rest); literal != "" {
			return literal
		}
	}

	// Scheme-less "host:port", bracketed "[::1]" and bare "2001:db8::1" forms.
	if host, _, err := net.SplitHostPort(s); err == nil {
		if literal := ipv6LiteralHost(host); literal != "" {
			return literal
		}
		host = strings.Trim(host, "[]")
		if validIPv6Host(host) {
			return host
		}
	}
	if literal := ipv6LiteralHost(s); literal != "" {
		return literal
	}
	if strings.ContainsAny(s, "/?#") || strings.Contains(s, "://") {
		return ""
	}
	if validIPv6Host(s) {
		return s
	}
	return ""
}

// ipv6LiteralHost returns authority's address when it is an IP literal,
// dropping userinfo, brackets and a port. It returns "" for hostnames.
func ipv6LiteralHost(authority string) string {
	host := strings.TrimSpace(authority)
	if i := strings.LastIndexByte(host, '@'); i >= 0 {
		host = host[i+1:]
	}
	if strings.HasPrefix(host, "[") {
		end := strings.IndexByte(host, ']')
		if end <= 1 {
			return ""
		}
		literal := host[1:end]
		if _, err := netip.ParseAddr(literal); err != nil {
			return ""
		}
		return literal
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	return addr.String()
}

// fastHTTPURLHost extracts the hostname from a plain http:// or https:// URL
// without calling url.Parse. Any non-trivial syntax (brackets, userinfo,
// percent escapes, control bytes, non-numeric port) returns ("", false) so the
// caller falls back to full url.Parse + IPv6 literal handling.
func fastHTTPURLHost(s string) (string, bool) {
	var rest string
	switch {
	case len(s) > 7 && strings.EqualFold(s[:7], "http://"):
		rest = s[7:]
	case len(s) > 8 && strings.EqualFold(s[:8], "https://"):
		rest = s[8:]
	default:
		return "", false
	}
	authEnd := len(rest)
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == '/' || c == '?' || c == '#' {
			authEnd = i
			break
		}
	}
	// Verify tail has no control bytes or invalid percent escapes that would
	// cause url.Parse to fail.
	for i := authEnd; i < len(rest); i++ {
		c := rest[i]
		if c < 0x20 || c == 0x7f || c == '%' {
			return "", false
		}
	}
	auth := rest[:authEnd]
	if auth == "" {
		return "", false
	}
	colon := -1
	for i := 0; i < len(auth); i++ {
		c := auth[i]
		if c <= ' ' || c >= 0x7f || c == '@' || c == '[' || c == ']' || c == '%' || c == '\\' {
			return "", false
		}
		if c == ':' {
			if colon >= 0 {
				return "", false
			}
			colon = i
		}
	}
	host := auth
	if colon >= 0 {
		host = auth[:colon]
		for i := colon + 1; i < len(auth); i++ {
			if auth[i] < '0' || auth[i] > '9' {
				return "", false
			}
		}
	}
	if host == "" || len(host) > 253 {
		return "", false
	}
	return host, true
}

// validIPv6Host rejects empty, over-long and URL-delimiter-bearing hostnames.
func validIPv6Host(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, r := range host {
		switch {
		case r <= ' ' || r == 0x7f:
			return false
		case r == '/' || r == '\\' || r == '?' || r == '#' || r == '@' || r == ':':
			return false
		}
	}
	return true
}
