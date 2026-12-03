package player

import (
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/idna"
)

// Limits that keep a hostile or looping upstream from growing the jar without
// bound. RFC 6265 §6.1 asks implementations to keep at least 50 cookies per
// domain and 4096 bytes per cookie; the product of the three caps below bounds
// one jar at roughly 13 MB even under deliberate abuse.
const (
	cookieJarMaxPerOrigin   = 100
	cookieJarMaxOrigins     = 32
	cookieJarMaxCookieBytes = 4096
	// Cap positive Max-Age at 100 years so multiplying by time.Second can never
	// overflow time.Duration (int64 nanoseconds, ~292 years) into a negative value.
	cookieJarMaxAgeSeconds = int64(100 * 365 * 24 * time.Hour / time.Second)
)

type storedCookie struct {
	name     string
	value    string
	path     string
	domain   string
	hostOnly bool
	secure   bool
	quoted   bool
	expiry   time.Time // zero means session cookie
}

// originScopedCookieJar stores HTTP session cookies strictly keyed by canonical
// scheme://host:port origin and enforces RFC 6265 path matching, Secure flag, and expiry.
type originScopedCookieJar struct {
	mu      sync.RWMutex
	origins map[string][]storedCookie
	// touched records, per origin, the jar-wide sequence number of its last
	// write; the least recently written origin is evicted once maxOrigins is
	// exceeded. It is kept in its own map so the origins field keeps its type.
	touched map[string]uint64
	seq     uint64
}

var cookieDomainIDNA = idna.New(idna.MapForLookup(), idna.BidiRule(), idna.VerifyDNSLength(true))

func newOriginScopedCookieJar() *originScopedCookieJar {
	return &originScopedCookieJar{
		origins: make(map[string][]storedCookie),
		touched: make(map[string]uint64),
	}
}

func (j *originScopedCookieJar) clone() *originScopedCookieJar {
	j.mu.RLock()
	defer j.mu.RUnlock()
	clone := newOriginScopedCookieJar()
	for origin, cookies := range j.origins {
		clone.origins[origin] = slices.Clone(cookies)
	}
	maps.Copy(clone.touched, j.touched)
	clone.seq = j.seq
	return clone
}

func defaultCookiePath(reqPath string) string {
	if reqPath == "" || !strings.HasPrefix(reqPath, "/") {
		return "/"
	}
	if idx := strings.LastIndexByte(reqPath, '/'); idx > 0 {
		return reqPath[:idx]
	}
	return "/"
}

func cookiePathMatches(reqPath, cookiePath string) bool {
	if cookiePath == "" || cookiePath == "/" {
		return true
	}
	if reqPath == "" {
		reqPath = "/"
	}
	if reqPath == cookiePath {
		return true
	}
	if strings.HasPrefix(reqPath, cookiePath) {
		if strings.HasSuffix(cookiePath, "/") {
			return true
		}
		return len(reqPath) > len(cookiePath) && reqPath[len(cookiePath)] == '/'
	}
	return false
}

// cookieDomainName canonicalizes DNS names and IP literals for Domain matching.
func cookieDomainName(name string) (string, bool) {
	literal := name
	if strings.HasPrefix(name, "[") && strings.HasSuffix(name, "]") {
		literal = name[1 : len(name)-1]
	}
	if addr, err := netip.ParseAddr(literal); err == nil {
		return addr.WithZone("").String(), true
	}
	ascii, err := cookieDomainIDNA.ToASCII(name)
	if err != nil {
		return "", false
	}
	_, err = netip.ParseAddr(ascii)
	return strings.ToLower(ascii), err == nil
}

func cookieDomainAttribute(ck *http.Cookie) (domain string, present bool) {
	if ck.Domain != "" {
		domain := strings.TrimSpace(ck.Domain)
		return domain, domain != ""
	}
	// net/http leaves Domain values containing non-ASCII bytes in Unparsed.
	// Keep a malformed explicit Domain distinct from an omitted attribute.
	for _, attr := range ck.Unparsed {
		name, value, ok := strings.Cut(attr, "=")
		if ok && strings.EqualFold(strings.TrimSpace(name), "Domain") {
			domain, present = strings.Trim(value, " \t"), true
		}
	}
	return domain, present
}

// cookieNameIsToken reports whether name is an HTTP token (RFC 9110 §5.6.2).
// Anything else ("a=b", "a b", "a;b") would change the structure of a
// "name=value; name2=value2" Cookie header once it is serialised again.
func cookieNameIsToken(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		b := name[i]
		if b <= 0x20 || b >= 0x7f || strings.IndexByte("()<>@,;:\\\"/[]?={}", b) >= 0 {
			return false
		}
	}
	return true
}

func cookieTextHasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// sanitizeCookieText strips control bytes (CR, LF, NUL, TAB, DEL, ...). A bare
// CR can survive header parsing, and echoing it back would let a hostile
// Set-Cookie smuggle extra header lines into the next outgoing request.
func sanitizeCookieText(s string) string {
	if !cookieTextHasControl(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 0x20 && c != 0x7f {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// liveCookiesLocked returns the origin's cookies with expired ones purged, so a
// cookie that is never re-sent cannot occupy memory forever. Vacated backing
// array slots are zeroed so retained strings can be collected immediately.
func (j *originScopedCookieJar) liveCookiesLocked(orig string, now time.Time) []storedCookie {
	cur := j.origins[orig]
	kept := cur[:0]
	for _, sc := range cur {
		if !sc.expiry.IsZero() && !sc.expiry.After(now) {
			continue
		}
		kept = append(kept, sc)
	}
	clear(cur[len(kept):])
	return kept
}

// evictOneCookieLocked drops one cookie to make room. Callers hold the write
// lock and pass an already purged slice. The cookie that expires soonest goes
// first; if every cookie is a session cookie the oldest entry goes instead.
func (j *originScopedCookieJar) evictOneCookieLocked(cur []storedCookie) []storedCookie {
	victim := -1
	for i, sc := range cur {
		if sc.expiry.IsZero() {
			continue
		}
		if victim < 0 || sc.expiry.Before(cur[victim].expiry) {
			victim = i
		}
	}
	if victim < 0 {
		victim = 0
	}
	copy(cur[victim:], cur[victim+1:])
	cur[len(cur)-1] = storedCookie{}
	return cur[:len(cur)-1]
}

// trimOriginsLocked purges expired cookies across all origins first so stale
// buckets never displace live sessions, then evicts least recently written
// origins while the jar still holds more origins than cookieJarMaxOrigins.
// Callers hold the write lock.
func (j *originScopedCookieJar) trimOriginsLocked(now time.Time) {
	if len(j.origins) <= cookieJarMaxOrigins {
		return
	}
	for orig := range j.origins {
		kept := j.liveCookiesLocked(orig, now)
		if len(kept) == 0 {
			delete(j.origins, orig)
			delete(j.touched, orig)
		} else {
			j.origins[orig] = kept
		}
	}
	for len(j.origins) > cookieJarMaxOrigins && len(j.touched) > 0 {
		oldest := ""
		var oldestSeq uint64
		for orig, seq := range j.touched {
			if oldest == "" || seq < oldestSeq {
				oldest, oldestSeq = orig, seq
			}
		}
		if oldest == "" {
			return
		}
		delete(j.origins, oldest)
		delete(j.touched, oldest)
	}
}

func (j *originScopedCookieJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if j == nil || u == nil || len(cookies) == 0 {
		return
	}
	orig := canonicalOrigin(u.String())
	_, authority, _ := strings.Cut(orig, "://")
	originHost, _, err := net.SplitHostPort(authority)
	if err != nil {
		return
	}
	now := time.Now()
	reqHost, hostIsIP := cookieDomainName(u.Hostname())
	reqEscapedPath := u.EscapedPath()

	j.mu.Lock()
	defer j.mu.Unlock()
	if j.origins == nil {
		j.origins = make(map[string][]storedCookie)
	}
	if j.touched == nil {
		j.touched = make(map[string]uint64)
	}
	j.seq++
	cur := j.liveCookiesLocked(orig, now)
	for _, ck := range cookies {
		if ck == nil {
			continue
		}
		rawDomain, hasDomain := cookieDomainAttribute(ck)
		hostOnly := !hasDomain
		domain := originHost
		if !hostOnly {
			var domainIsIP bool
			domain, domainIsIP = cookieDomainName(strings.TrimPrefix(rawDomain, "."))
			// RFC 6265 permits suffix matching for hostnames only.
			if domain == "" || (reqHost != domain && (hostIsIP || domainIsIP || !strings.HasSuffix(reqHost, "."+domain))) {
				continue
			}
		}
		if cookieTextHasControl(ck.Path) {
			continue
		}
		path := strings.TrimSpace(ck.Path)
		if path == "" || !strings.HasPrefix(path, "/") {
			path = defaultCookiePath(reqEscapedPath)
		}
		var expiry time.Time
		expired := false
		if ck.MaxAge < 0 {
			expired = true
		} else if ck.MaxAge > 0 {
			secs := int64(ck.MaxAge)
			if secs > cookieJarMaxAgeSeconds {
				secs = cookieJarMaxAgeSeconds
			}
			expiry = now.Add(time.Duration(secs) * time.Second)
		} else if !ck.Expires.IsZero() {
			expiry = ck.Expires
			if !expiry.After(now) {
				expired = true
			}
		}

		idx := -1
		name := strings.TrimSpace(ck.Name)
		for i, existing := range cur {
			if existing.name == name && existing.path == path && existing.domain == domain && existing.hostOnly == hostOnly {
				idx = i
				break
			}
		}
		if expired {
			if idx >= 0 {
				copy(cur[idx:], cur[idx+1:])
				cur[len(cur)-1] = storedCookie{}
				cur = cur[:len(cur)-1]
			}
			continue
		}
		// A cookie is only stored if it can be replayed verbatim: a token name
		// (taken as-is, control bytes included, so it is never rewritten), a
		// value without ";", and total metadata/payload within the 4096-byte budget.
		value := sanitizeCookieText(ck.Value)
		if !cookieNameIsToken(name) || strings.Contains(value, ";") ||
			len(name)+len(value)+len(path)+len(domain) > cookieJarMaxCookieBytes {
			continue
		}
		// Clone retained strings so substrings cannot pin an entire Set-Cookie
		// header or source URL in heap.
		sc := storedCookie{
			name:     strings.Clone(name),
			value:    strings.Clone(value),
			path:     strings.Clone(path),
			domain:   strings.Clone(domain),
			hostOnly: hostOnly,
			secure:   ck.Secure,
			quoted:   ck.Quoted,
			expiry:   expiry,
		}
		if idx >= 0 {
			cur[idx] = sc
		} else {
			if len(cur) >= cookieJarMaxPerOrigin {
				cur = j.evictOneCookieLocked(cur)
			}
			cur = append(cur, sc)
		}
	}
	if len(cur) == 0 {
		// Do not leak an empty bucket per origin that ever sent a cookie.
		delete(j.origins, orig)
		delete(j.touched, orig)
	} else {
		origKey := strings.Clone(orig)
		j.origins[origKey] = cur
		j.touched[origKey] = j.seq
	}
	j.trimOriginsLocked(now)
}

func (j *originScopedCookieJar) Cookies(u *url.URL) []*http.Cookie {
	if j == nil || u == nil {
		return nil
	}
	orig := canonicalOrigin(u.String())
	if orig == "" {
		return nil
	}
	now := time.Now()
	isHTTPS := strings.EqualFold(u.Scheme, "https")
	reqPath := u.EscapedPath()
	if reqPath == "" {
		reqPath = "/"
	}

	j.mu.RLock()
	cur := j.origins[orig]
	var matched []storedCookie
	for _, sc := range cur {
		if !sc.expiry.IsZero() && !sc.expiry.After(now) {
			continue
		}
		if sc.secure && !isHTTPS {
			continue
		}
		if !cookiePathMatches(reqPath, sc.path) {
			continue
		}
		matched = append(matched, sc)
	}
	j.mu.RUnlock()

	if len(matched) == 0 {
		return nil
	}
	// RFC 6265: cookies with longer paths are listed before shorter paths.
	sort.SliceStable(matched, func(i, j int) bool {
		return len(matched[i].path) > len(matched[j].path)
	})
	out := make([]*http.Cookie, len(matched))
	for i, sc := range matched {
		out[i] = &http.Cookie{Name: sc.name, Value: sc.value, Quoted: sc.quoted}
	}
	return out
}

// hopScopedCookieJar uses the session's origin buckets for every redirect.
// Once the request leaves its starting origin, a bounce cannot replay or
// overwrite that origin's cookies.
type hopScopedCookieJar struct {
	base        *originScopedCookieJar
	startOrigin string
	leftOrigin  atomic.Bool
}

func (h *hopScopedCookieJar) allows(u *url.URL) bool {
	return h != nil && h.base != nil && u != nil &&
		(!h.leftOrigin.Load() || canonicalOrigin(u.String()) != h.startOrigin)
}

func (h *hopScopedCookieJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if h.allows(u) {
		h.base.SetCookies(u, cookies)
	}
}

func (h *hopScopedCookieJar) Cookies(u *url.URL) []*http.Cookie {
	if !h.allows(u) {
		return nil
	}
	return h.base.Cookies(u)
}
