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

// IPv6LookupState values returned by IPv6Detector.CachedHasIPv6Hosts.
const (
	IPv6LookupUnknown uint8 = iota // host not cached (or expired); caller may probe DNS
	IPv6LookupFalse                // known non-IPv6 literal or negatively cached hostname
	IPv6LookupTrue                 // known IPv6 literal or positively cached hostname
)

// ipv6CacheEntry is one cached reachability answer for a hostname, linked in
// an intrusive LRU/FIFO list (head = newest, tail = oldest) for O(1) eviction.
type ipv6CacheEntry struct {
	host    string
	hasIPv6 bool
	expires time.Time
	prev    *ipv6CacheEntry
	next    *ipv6CacheEntry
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
// CachedHasIPv6Until safe to call from UI render frames.
type IPv6Detector struct {
	mu          sync.Mutex
	initialized bool
	cache       map[string]*ipv6CacheEntry
	head        *ipv6CacheEntry // newest entry
	tail        *ipv6CacheEntry // oldest entry (O(1) eviction victim)
	flights     map[string]*ipv6Flight
	probeSlots  chan struct{}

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
		initialized:   true,
		cache:         make(map[string]*ipv6CacheEntry),
		probeSlots:    make(chan struct{}, maxConcurrentIPv6Probes),
		lookupIPFn:    ipv6DefaultLookup,
		now:           time.Now,
		ttl:           DefaultIPv6CacheTTL,
		maxEntries:    DefaultIPv6CacheCapacity,
		lookupTimeout: DefaultIPv6LookupTimeout,
	}
}

// defaultsLocked fills in configuration for zero-value detectors.
func (d *IPv6Detector) defaultsLocked() {
	if d.initialized {
		return
	}
	if d.cache == nil {
		d.cache = make(map[string]*ipv6CacheEntry)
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
	d.initialized = true
}

// ipv6DefaultLookup performs an AAAA-only lookup with the system resolver.
func ipv6DefaultLookup(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip6", host)
}

// mightBeIPLiteral quickly filters out ordinary DNS hostnames before invoking
// netip.ParseAddr, avoiding error-struct heap allocations on hostname lookups.
func mightBeIPLiteral(s string) bool {
	if len(s) == 0 {
		return false
	}
	if strings.IndexByte(s, ':') >= 0 {
		return true
	}
	first, last := s[0], s[len(s)-1]
	if first < '0' || first > '9' || last < '0' || last > '9' {
		return false
	}
	for i := 1; i < len(s)-1; i++ {
		c := s[i]
		if (c < '0' || c > '9') && c != '.' {
			return false
		}
	}
	return true
}

// parseNormalizedHostOrIP normalizes rawHost once and classifies literal IP
// addresses without calling netip.ParseAddr twice or allocating on hostnames.
func parseNormalizedHostOrIP(rawHost string) (host string, isLiteral, isIPv6 bool) {
	host = ipv6NormalizeHost(rawHost)
	if host == "" {
		return "", false, false
	}
	if mightBeIPLiteral(host) {
		if addr, err := netip.ParseAddr(host); err == nil {
			return host, true, addr.Is6() && !addr.Is4In6()
		}
	}
	return host, false, false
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
	host, isLiteral, isIPv6 := parseNormalizedHostOrIP(rawHost)
	if isLiteral {
		return isIPv6
	}
	if host == "" {
		return false
	}

	if ctx == nil {
		ctx = context.Background()
	}

	for {
		d.mu.Lock()
		d.defaultsLocked()
		if has, known, _ := d.cachedValueLocked(host, d.now()); known {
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

// CachedHasIPv6Until answers from literals and the TTL cache only (never
// performing DNS) and returns the deadline of a cached hostname answer.
// Literal addresses have no cache deadline.
func (d *IPv6Detector) CachedHasIPv6Until(rawURL string) (hasIPv6 bool, known bool, expires time.Time) {
	if d == nil || rawURL == "" {
		return false, false, time.Time{}
	}
	var host string
	if h, hasUpper, isLiteral, isIPv6, ok := fastHTTPURLHostInfo(rawURL); ok {
		if isLiteral {
			return isIPv6, true, time.Time{}
		}
		if hasUpper {
			host = strings.ToLower(h)
		} else {
			host = h
		}
	} else {
		rawHost := ipv6HostFromURL(rawURL)
		if rawHost == "" {
			return false, false, time.Time{}
		}
		var isLiteral, isIPv6 bool
		host, isLiteral, isIPv6 = parseNormalizedHostOrIP(rawHost)
		if isLiteral {
			return isIPv6, true, time.Time{}
		}
		if host == "" {
			return false, false, time.Time{}
		}
	}
	d.mu.Lock()
	if !d.initialized {
		d.defaultsLocked()
	}
	hasIPv6, known, expires = d.cachedValueLocked(host, d.now())
	d.mu.Unlock()
	return hasIPv6, known, expires
}

// CachedHasIPv6Hosts classifies a batch of hostnames or IP literals under a
// single mutex acquisition and clock read, returning a slice parallel to hosts
// containing IPv6LookupUnknown, IPv6LookupFalse, or IPv6LookupTrue. If now is
// zero, the detector's clock is sampled once.
func (d *IPv6Detector) CachedHasIPv6Hosts(hosts []string, now time.Time) []uint8 {
	if len(hosts) == 0 {
		return nil
	}
	out := make([]uint8, len(hosts))
	if d == nil {
		return out
	}
	d.mu.Lock()
	if !d.initialized {
		d.defaultsLocked()
	}
	if now.IsZero() {
		now = d.now()
	}
	var prevRaw string
	var prevState uint8
	for i, rawHost := range hosts {
		if rawHost == "" {
			continue
		}
		if i > 0 && rawHost == prevRaw {
			out[i] = prevState
			continue
		}
		state := d.lookupHostStateLocked(rawHost, now)
		out[i] = state
		prevRaw = rawHost
		prevState = state
	}
	d.mu.Unlock()
	return out
}

func (d *IPv6Detector) lookupHostStateLocked(rawHost string, now time.Time) uint8 {
	// Fast path: cached keys are always canonical lowercase hostnames (never IP literals).
	if entry, ok := d.cache[rawHost]; ok {
		if !now.Before(entry.expires) {
			d.lruRemoveLocked(entry)
			delete(d.cache, rawHost)
			return IPv6LookupUnknown
		}
		if entry.hasIPv6 {
			return IPv6LookupTrue
		}
		return IPv6LookupFalse
	}
	host, isLiteral, isIPv6 := parseNormalizedHostOrIP(rawHost)
	if isLiteral {
		if isIPv6 {
			return IPv6LookupTrue
		}
		return IPv6LookupFalse
	}
	if host == "" || host == rawHost {
		return IPv6LookupUnknown
	}
	entry, ok := d.cache[host]
	if !ok {
		return IPv6LookupUnknown
	}
	if !now.Before(entry.expires) {
		d.lruRemoveLocked(entry)
		delete(d.cache, host)
		return IPv6LookupUnknown
	}
	if entry.hasIPv6 {
		return IPv6LookupTrue
	}
	return IPv6LookupFalse
}

func (d *IPv6Detector) lruPushFrontLocked(e *ipv6CacheEntry) {
	e.prev = nil
	e.next = d.head
	if d.head != nil {
		d.head.prev = e
	} else {
		d.tail = e
	}
	d.head = e
}

func (d *IPv6Detector) lruRemoveLocked(e *ipv6CacheEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else if d.head == e {
		d.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else if d.tail == e {
		d.tail = e.prev
	}
	e.prev = nil
	e.next = nil
}

func (d *IPv6Detector) lruMoveToFrontLocked(e *ipv6CacheEntry) {
	if d.head == e {
		return
	}
	d.lruRemoveLocked(e)
	d.lruPushFrontLocked(e)
}

// cachedValueLocked returns a fresh cached answer, evicting an expired entry.
func (d *IPv6Detector) cachedValueLocked(host string, now time.Time) (bool, bool, time.Time) {
	entry, ok := d.cache[host]
	if !ok {
		return false, false, time.Time{}
	}
	if !now.Before(entry.expires) {
		d.lruRemoveLocked(entry)
		delete(d.cache, host)
		return false, false, time.Time{}
	}
	return entry.hasIPv6, true, entry.expires
}

// storeResultLocked inserts an answer, purging expired tail entries and
// evicting the oldest entry in O(1) when adding a new key would reach capacity.
func (d *IPv6Detector) storeResultLocked(host string, hasIPv6 bool, ttl time.Duration) {
	now := d.now()
	if existing, exists := d.cache[host]; exists {
		existing.hasIPv6 = hasIPv6
		existing.expires = now.Add(ttl)
		d.lruMoveToFrontLocked(existing)
		return
	}
	var recycled *ipv6CacheEntry
	if len(d.cache) >= d.maxEntries {
		recycled = d.evictLocked(now)
	}
	if recycled == nil {
		recycled = &ipv6CacheEntry{}
	}
	recycled.host = host
	recycled.hasIPv6 = hasIPv6
	recycled.expires = now.Add(ttl)
	recycled.prev = nil
	recycled.next = nil
	d.cache[host] = recycled
	d.lruPushFrontLocked(recycled)
}

// evictLocked drops expired tail entries and shrinks the cache below maxEntries
// in O(1) amortized time, returning one recycled entry node when evicted.
func (d *IPv6Detector) evictLocked(now time.Time) *ipv6CacheEntry {
	var recycled *ipv6CacheEntry
	for d.tail != nil && !now.Before(d.tail.expires) {
		victim := d.tail
		d.lruRemoveLocked(victim)
		delete(d.cache, victim.host)
		recycled = victim
	}
	for len(d.cache) >= d.maxEntries && d.tail != nil {
		victim := d.tail
		d.lruRemoveLocked(victim)
		delete(d.cache, victim.host)
		recycled = victim
	}
	return recycled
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

const (
	fastURLBadTail uint8 = 1 << iota
	fastURLBadAuth
	fastURLAuthEnd
	fastURLHexOrIPv6
	fastURLDigit
	fastURLUpper
)

var fastURLCharFlags = func() [256]uint8 {
	var t [256]uint8
	for c := range 256 {
		if c <= ' ' || c >= 0x7f {
			t[c] |= fastURLBadTail | fastURLBadAuth
		}
	}
	for _, c := range []byte{'%', '"', '<', '>', '\\', '^', '`', '{', '|', '}'} {
		t[c] |= fastURLBadTail | fastURLBadAuth
	}
	for _, c := range []byte{'@', '[', ']'} {
		t[c] |= fastURLBadAuth
	}
	t['/'] |= fastURLAuthEnd
	t['?'] |= fastURLAuthEnd
	t['#'] |= fastURLAuthEnd
	for c := '0'; c <= '9'; c++ {
		t[c] |= fastURLDigit | fastURLHexOrIPv6
	}
	for c := 'a'; c <= 'f'; c++ {
		t[c] |= fastURLHexOrIPv6
	}
	for c := 'A'; c <= 'F'; c++ {
		t[c] |= fastURLHexOrIPv6
	}
	for c := 'A'; c <= 'Z'; c++ {
		t[c] |= fastURLUpper
	}
	t[':'] |= fastURLHexOrIPv6
	t['.'] |= fastURLHexOrIPv6
	return t
}()

// FastHTTPURLHost extracts the hostname from a plain http:// or https:// URL
// (including bracketed IPv6 literals without zone IDs) without calling url.Parse
// or allocating. Any non-trivial syntax (userinfo, zone IDs, percent escapes,
// control bytes, non-numeric port, non-HTTP scheme) returns ("", false) so the
// caller can fall back to full url.Parse handling.
func FastHTTPURLHost(rawURL string) (host string, ok bool) {
	host, _, _, _, ok = fastHTTPURLHostInfo(rawURL)
	return host, ok
}

func fastHTTPURLHost(s string) (string, bool) {
	host, _, _, _, ok := fastHTTPURLHostInfo(s)
	return host, ok
}

// fastHTTPURLHostInfo extracts the hostname from a plain http:// or https:// URL
// in a single table-driven pass without calling url.Parse or allocating.
func fastHTTPURLHostInfo(s string) (host string, hasUpper, isLiteral, isIPv6, ok bool) {
	if len(s) <= 7 || (s[0] != 'h' && s[0] != 'H') {
		return "", false, false, false, false
	}
	var rest string
	if s[:7] == "http://" || strings.EqualFold(s[:7], "http://") {
		rest = s[7:]
	} else if len(s) > 8 && (s[:8] == "https://" || strings.EqualFold(s[:8], "https://")) {
		rest = s[8:]
	} else {
		return "", false, false, false, false
	}
	if len(rest) == 0 {
		return "", false, false, false, false
	}

	if rest[0] == '[' {
		closeIdx := strings.IndexByte(rest, ']')
		if closeIdx <= 1 {
			return "", false, false, false, false
		}
		literal := rest[1:closeIdx]
		for i := 0; i < len(literal); i++ {
			if fastURLCharFlags[literal[i]]&fastURLHexOrIPv6 == 0 {
				return "", false, false, false, false
			}
		}
		i := closeIdx + 1
		if i < len(rest) && rest[i] == ':' {
			i++
			for i < len(rest) && fastURLCharFlags[rest[i]]&fastURLDigit != 0 {
				i++
			}
		}
		if i < len(rest) && fastURLCharFlags[rest[i]]&fastURLAuthEnd == 0 {
			return "", false, false, false, false
		}
		for j := i; j < len(rest); j++ {
			if fastURLCharFlags[rest[j]]&fastURLBadTail != 0 {
				return "", false, false, false, false
			}
		}
		addr, err := netip.ParseAddr(literal)
		if err != nil || !addr.Is6() {
			return "", false, false, false, false
		}
		return literal, false, true, !addr.Is4In6(), true
	}

	// Single scan across authority: detect end, bad chars, uppercase, IPv4 shape, and optional :port.
	authEnd := len(rest)
	colon := -1
	allIPv4Chars := rest[0] >= '0' && rest[0] <= '9'
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		f := fastURLCharFlags[c]
		if f&fastURLAuthEnd != 0 {
			authEnd = i
			break
		}
		if f&fastURLBadAuth != 0 {
			return "", false, false, false, false
		}
		if c == ':' {
			if colon >= 0 {
				return "", false, false, false, false
			}
			colon = i
			continue
		}
		if colon >= 0 {
			if f&fastURLDigit == 0 {
				return "", false, false, false, false
			}
		} else {
			if f&fastURLUpper != 0 {
				hasUpper = true
			}
			if allIPv4Chars && f&fastURLDigit == 0 && c != '.' {
				allIPv4Chars = false
			}
		}
	}
	hostEnd := authEnd
	if colon >= 0 {
		hostEnd = colon
	}
	if hostEnd == 0 || hostEnd > 253 {
		return "", false, false, false, false
	}
	for i := authEnd; i < len(rest); i++ {
		if fastURLCharFlags[rest[i]]&fastURLBadTail != 0 {
			return "", false, false, false, false
		}
	}
	host = rest[:hostEnd]
	if allIPv4Chars && host[hostEnd-1] >= '0' && host[hostEnd-1] <= '9' {
		if addr, err := netip.ParseAddr(host); err == nil {
			return host, false, true, addr.Is6() && !addr.Is4In6(), true
		}
	}
	return host, hasUpper, false, false, true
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
