package source

import (
	"container/list"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/regexp"
)

const (
	hlsDefineTag                = "#EXT-X-DEFINE:"
	maxHLSProxyTargets          = 4096
	MaxExpandedHLSPlaylistBytes = 16 << 20
	MaxHLSResolvedURILen        = 64 << 10
	maxHLSProxyRegistryBytes    = 16 << 20
)

// ErrHLSPlaylistTooLarge is returned when EXT-X-DEFINE variable expansion or playlist
// rewriting would exceed the configured cumulative output byte budget.
var ErrHLSPlaylistTooLarge = errors.New("expanded HLS playlist exceeds size limit")

// ErrHLSProxyBudgetExceeded is returned when a single playlist response references more
// distinct upstream targets than the proxy registry can retain without evicting members of
// that same response (for example a 4,096-segment VOD manifest under a pinned root).
var ErrHLSProxyBudgetExceeded = errors.New("HLS playlist references more targets than the proxy registry can retain")

// ErrHLSProxyBatchClosed is returned when a staged batch is reused after commit or abort.
var ErrHLSProxyBatchClosed = errors.New("HLS proxy batch is already closed")

// ErrHLSDisallowedURI is returned when a playlist references a URI that the proxy must
// never hand to the player: a local-file or protocol-demultiplexing scheme (file:,
// concat:, subfile:, pipe:, fd:, lavfi:, cache:, crypto:, ...) or any other scheme
// outside the HTTP(S) and opaque-metadata allowlists. Failing the whole manifest keeps
// such a reference out of the rewritten loopback playlist entirely.
var ErrHLSDisallowedURI = errors.New("HLS playlist references a disallowed URI scheme")

var (
	// The attribute anchor matches any byte that cannot continue an HLS attribute name
	// instead of only a comma or blank, so no other separator byte can keep
	// "URI=" / "SERVER-URI=" out of the checks below. The captured leading byte is part
	// of the match, so the rewrite loops below pass it through unchanged.
	hlsQuotedAttribute = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])([A-Za-z0-9-]+[ \t]*=[ \t]*"[^"]*")`)
	hlsVariableName    = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	hlsVariableRef     = regexp.MustCompile(`\{\$[a-zA-Z0-9_-]+\}`)
	hlsUnquotedURI     = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_-])(URI|SERVER-URI)[ \t]*=`)
)

// hlsVerticalSeparator and hlsNULSeparator hold the C0 bytes a valid HLS manifest never
// carries: NUL, VT and FF. Several parsers end a line or an attribute list on one of them,
// which would hide an attribute (URI="file:///etc/passwd") from this package while a player
// still acted on it. A lone CR is different: it is a real line break, so it is normalized
// before this check runs.
var (
	hlsVerticalSeparator = regexp.MustCompile("[\v\f]")
	hlsNULSeparator      = regexp.MustCompile("\x00")
)

// hlsForbiddenSeparator reports whether s carries a control byte this package refuses to
// treat as attribute syntax. It runs after CR normalization, so only NUL, VT and FF remain.
func hlsForbiddenSeparator(s string) bool {
	return hlsVerticalSeparator.MatchString(s) || hlsNULSeparator.MatchString(s)
}

// hlsIsNameSeparator reports whether the byte s[i], sitting at an attribute boundary,
// may legally separate it from what follows: a comma, a blank, or the "=" that closes
// the attribute name.
func hlsIsNameSeparator(s string, i int) bool {
	switch s[i] {
	case ',', '\t', ' ', '=':
		return true
	}
	return false
}

// hlsAnchorSeparator reports whether the byte the attribute anchor absorbed in front of an
// attribute name is one this package itself accepts as a separator, and returns it so the
// caller can write it back out.
//
// This is the second half of the attribute-anchor fix. The anchor deliberately matches any
// non-name byte so that a stray control character can never hide the attribute behind it; a
// byte that is not a separator this package parses is therefore reason enough to reject the
// whole playlist instead of publishing it to a player that reads the line differently.
func hlsAnchorSeparator(attrs string, m []int) (string, bool) {
	if len(m) < 4 || m[2] <= m[0] {
		return "", true
	}
	if m[2] > m[0]+1 || !hlsIsNameSeparator(attrs, m[0]) {
		return "", false
	}
	return attrs[m[0]:m[2]], true
}

// hlsOpaqueURISchemes lists the non-HTTP URI schemes that a playlist may keep verbatim.
// Players consume them as DRM licence, inline data or identity references; none of them
// can open a local file, spawn a process or reach a protocol demultiplexer.
var hlsOpaqueURISchemes = map[string]struct{}{
	"skd":  {},
	"urn":  {},
	"blob": {},
	"data": {},
}

// HLSVariables is an immutable snapshot of a playlist's resolved EXT-X-DEFINE values.
type HLSVariables struct {
	values      map[string]string
	definitions string
	// staticDefinitions holds only origin-independent NAME/VALUE entries.
	staticDefinitions string
	// queryOrigins records the canonical origin each QUERYPARAM-derived value was
	// captured from. Those values are credentials and may only be substituted into a
	// URI that resolves to the same origin.
	queryOrigins map[string]string
}

// Definitions serializes the definitions for a synthetic master. Query
// declarations resolve against the original upstream URL during proxy rewriting.
func (v HLSVariables) Definitions() string {
	if len(v.queryOrigins) == 0 {
		return v.staticDefinitions
	}
	var out strings.Builder
	out.WriteString(v.staticDefinitions)
	for _, name := range slices.Sorted(maps.Keys(v.queryOrigins)) {
		out.WriteString(hlsDefineTag + `QUERYPARAM="` + name + "\"\n")
	}
	return out.String()
}

// withoutQuerySecrets drops every QUERYPARAM-derived value, leaving only the static
// definitions. It is applied when inheriting into a child playlist of another origin.
func (v HLSVariables) withoutQuerySecrets() HLSVariables {
	if len(v.queryOrigins) == 0 {
		return v
	}
	values := make(map[string]string, len(v.values))
	for name, value := range v.values {
		if _, secret := v.queryOrigins[name]; !secret {
			values[name] = value
		}
	}
	if len(values) == 0 {
		values = nil
	}
	return HLSVariables{values: values, definitions: v.staticDefinitions, staticDefinitions: v.staticDefinitions}
}

// hlsURIReferenceScheme reports the lowercase scheme prefix of a playlist URI reference
// and whether the reference carries scheme syntax at all. FFmpeg demultiplexes on that
// first ':' (for example "subfile,,:/etc/passwd"), so anything appearing before the first
// path, query or fragment separator is treated as a protocol selector instead of a
// relative path.
func hlsURIReferenceScheme(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case c == ':':
			if i == 0 {
				return "", false
			}
			return strings.ToLower(raw[:i]), true
		case c == '/' || c == '?' || c == '#':
			return "", false
		}
	}
	return "", false
}

// hlsMetadataURITag reports whether tag may carry an opaque (non-HTTP) URI. Key, map and
// rendition metadata are the only places a player expects a licence or inline reference;
// segment lines and variant/rendition playlist references must always be HTTP(S).
func hlsMetadataURITag(tag string) bool {
	switch tag {
	case "#EXT-X-KEY", "#EXT-X-SESSION-KEY", "#EXT-X-MAP", "#EXT-X-MEDIA":
		return true
	}
	return false
}

// hlsURIAttribute reports whether a quoted HLS attribute carries a URI reference.
func hlsURIAttribute(name string) bool {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "URI", "SERVER-URI":
		return true
	}
	return false
}

// hlsReferenceOrigin returns the canonical origin a playlist URI reference resolves to,
// or "" when the reference is opaque or cannot be resolved.
func hlsReferenceOrigin(baseURL *url.URL, raw string) string {
	if scheme, ok := hlsURIReferenceScheme(raw); ok && scheme != "http" && scheme != "https" {
		return ""
	}
	if u, ok := resolveHLSHTTPReference(baseURL, raw); ok {
		return CanonicalOrigin(u.String())
	}
	return ""
}

type hlsProxyTarget struct {
	url       string
	inherited HLSVariables
	recent    *list.Element
}

type hlsProxyTargetKey struct {
	url               string
	definitions       string
	staticDefinitions string
}

func hlsTargetKey(rawURL string, vars HLSVariables) hlsProxyTargetKey {
	return hlsProxyTargetKey{rawURL, vars.definitions, vars.staticDefinitions}
}

// HLSProxyTargets maps opaque capabilities to upstream URLs and their inherited variables.
// Its zero value is ready to use.
type HLSProxyTargets struct {
	mu         sync.Mutex
	targets    map[string]hlsProxyTarget
	tokens     map[hlsProxyTargetKey]string
	recent     list.List
	rootToken  string
	totalBytes int
}

func (a *HLSProxyTargets) Register(rawURL string, inherited HLSVariables) string {
	return a.register(rawURL, inherited, false)
}

// RegisterRoot keeps the published entry point available for the lifetime of the proxy.
func (a *HLSProxyTargets) RegisterRoot(rawURL string, inherited HLSVariables) string {
	return a.register(rawURL, inherited, true)
}

func (a *HLSProxyTargets) register(rawURL string, inherited HLSVariables, root bool) string {
	key := hlsTargetKey(rawURL, inherited)
	a.mu.Lock()
	defer a.mu.Unlock()
	if token, ok := a.tokens[key]; ok {
		a.recent.MoveToFront(a.targets[token].recent)
		if root {
			a.rootToken = token
		}
		return token
	}
	if a.targets == nil {
		a.targets = make(map[string]hlsProxyTarget, 16)
		a.tokens = make(map[hlsProxyTargetKey]string, 16)
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	token := hex.EncodeToString(b[:])
	a.targets[token] = hlsProxyTarget{url: rawURL, inherited: inherited, recent: a.recent.PushFront(token)}
	a.tokens[key] = token
	a.totalBytes += len(rawURL) + len(inherited.definitions)
	if root {
		a.rootToken = token
	}
	for len(a.targets) > maxHLSProxyTargets || (a.totalBytes > maxHLSProxyRegistryBytes && len(a.targets) > 1) {
		oldest := a.recent.Back()
		if oldest == nil {
			break
		}
		if oldest.Value == a.rootToken {
			oldest = oldest.Prev()
		}
		if oldest == nil {
			break
		}
		oldToken := oldest.Value.(string)
		oldTarget := a.targets[oldToken]
		a.recent.Remove(oldest)
		delete(a.targets, oldToken)
		delete(a.tokens, hlsTargetKey(oldTarget.url, oldTarget.inherited))
		a.totalBytes -= len(oldTarget.url) + len(oldTarget.inherited.definitions)
	}
	return token
}

func (a *HLSProxyTargets) Lookup(token string) (string, HLSVariables, bool) {
	a.mu.Lock()
	target, ok := a.targets[token]
	if ok {
		a.recent.MoveToFront(target.recent)
	}
	a.mu.Unlock()
	return target.url, target.inherited, ok
}

// Clear releases all registered targets.
func (a *HLSProxyTargets) Clear() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.targets = nil
	a.tokens = nil
	a.recent.Init()
	a.rootToken = ""
	a.totalBytes = 0
}

// pinnedCountLocked reports how many registered entries the LRU may never evict (the root).
func (a *HLSProxyTargets) pinnedCountLocked() int {
	if a.rootToken == "" {
		return 0
	}
	if _, ok := a.targets[a.rootToken]; ok {
		return 1
	}
	return 0
}

func (a *HLSProxyTargets) pinnedBytesLocked() int {
	if a.rootToken == "" {
		return 0
	}
	if root, ok := a.targets[a.rootToken]; ok {
		return len(root.url) + len(root.inherited.definitions)
	}
	return 0
}

// HLSProxyBatch stages every target one playlist response rewrites to and publishes the
// whole set atomically. A manifest therefore resolves completely or not at all: later
// segments of a response can never evict earlier segments of that same response.
//
// A batch is owned by the goroutine that rewrites one playlist and must not be shared.
type HLSProxyBatch struct {
	registry  *HLSProxyTargets
	countCap  int
	bytesCap  int
	entries   []hlsBatchEntry
	index     map[hlsProxyTargetKey]int
	usedBytes int
	closed    bool
}

type hlsBatchEntry struct {
	key       hlsProxyTargetKey
	token     string
	url       string
	inherited HLSVariables
	size      int
}

// NewBatch starts a staged registration set sized by the registry's non-pinned capacity.
func (a *HLSProxyTargets) NewBatch() *HLSProxyBatch {
	a.mu.Lock()
	countCap := maxHLSProxyTargets - a.pinnedCountLocked()
	bytesCap := maxHLSProxyRegistryBytes - a.pinnedBytesLocked()
	a.mu.Unlock()
	if countCap < 0 {
		countCap = 0
	}
	if bytesCap < 0 {
		bytesCap = 0
	}
	return &HLSProxyBatch{
		registry: a,
		countCap: countCap,
		bytesCap: bytesCap,
		index:    make(map[hlsProxyTargetKey]int, 16),
	}
}

// Register stages rawURL and returns the token the rewritten playlist must reference.
// It fails before anything is published when the manifest cannot fit the registry at all,
// so a caller can discard the whole playlist instead of handing the player dead URLs.
//
// Every distinct target costs its full size in the batch budget, even when it is already
// registered: Commit may never evict a member of its own batch, so the protected set is
// the pinned root plus every staged target and that whole set must fit the registry.
func (b *HLSProxyBatch) Register(rawURL string, inherited HLSVariables) (string, error) {
	if b == nil || b.registry == nil || b.closed {
		return "", ErrHLSProxyBatchClosed
	}
	key := hlsTargetKey(rawURL, inherited)
	if i, ok := b.index[key]; ok {
		return b.entries[i].token, nil
	}
	// Reject before doing any bookkeeping: a crafted manifest must not be able to stage
	// 16+ MiB of duplicate or oversized URLs ahead of the failure.
	size := len(rawURL) + len(inherited.definitions)
	if len(b.entries) >= b.countCap || b.usedBytes+size > b.bytesCap {
		return "", ErrHLSProxyBudgetExceeded
	}

	reg := b.registry
	reg.mu.Lock()
	if token, ok := reg.tokens[key]; ok {
		if target, live := reg.targets[token]; live {
			reg.recent.MoveToFront(target.recent)
			reg.mu.Unlock()
			return token, b.stage(hlsBatchEntry{key: key, token: token, url: rawURL, inherited: inherited, size: size})
		}
	}
	reg.mu.Unlock()

	var raw [16]byte
	_, _ = rand.Read(raw[:])
	token := hex.EncodeToString(raw[:])
	return token, b.stage(hlsBatchEntry{key: key, token: token, url: rawURL, inherited: inherited, size: size})
}

// stage appends one entry, re-checking the batch budget immediately before the append so
// an oversized EXT-X-DEFINE payload (a definitions block counts against the registry byte
// budget exactly like the URL does) can never be half-committed.
func (b *HLSProxyBatch) stage(entry hlsBatchEntry) error {
	if b.closed {
		return ErrHLSProxyBatchClosed
	}
	if len(b.entries) >= b.countCap || b.usedBytes+entry.size > b.bytesCap {
		return ErrHLSProxyBudgetExceeded
	}
	b.index[entry.key] = len(b.entries)
	b.entries = append(b.entries, entry)
	b.usedBytes += entry.size
	return nil
}

// Abort discards every staged target. Nothing was published, so the registry is unchanged.
func (b *HLSProxyBatch) Abort() {
	if b == nil {
		return
	}
	b.closed = true
	b.entries = nil
	b.index = nil
	b.usedBytes = 0
}

// Commit publishes every staged target, then evicts older targets (never the pinned root
// and never a member of this batch) until the registry is back within its budget.
//
// The protected set is re-verified under the registry lock before publishing: the pinned
// root may have moved (or other manifests may have filled the registry) since NewBatch.
// Eviction can never remove a protected member, so an over-budget protected set is
// rejected as a whole and nothing is published.
func (b *HLSProxyBatch) Commit() error {
	if b == nil || b.registry == nil || b.closed {
		return ErrHLSProxyBatchClosed
	}
	reg := b.registry
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.pinnedCountLocked()+len(b.entries) > maxHLSProxyTargets ||
		reg.pinnedBytesLocked()+b.usedBytes > maxHLSProxyRegistryBytes {
		return ErrHLSProxyBudgetExceeded
	}
	if reg.targets == nil {
		reg.targets = make(map[string]hlsProxyTarget, 16)
		reg.tokens = make(map[hlsProxyTargetKey]string, 16)
	}
	protected := make(map[string]struct{}, len(b.entries))
	for i := range b.entries {
		entry := &b.entries[i]
		if token, ok := reg.tokens[entry.key]; ok {
			if target, live := reg.targets[token]; live {
				reg.recent.MoveToFront(target.recent)
				if token == entry.token {
					protected[token] = struct{}{}
					continue
				}
				// A concurrent manifest published this target first. Keep this response's own
				// capability resolvable as well: its playlist was already rewritten with it,
				// so reusing the other token would hand the player a dead URL.
				reg.targets[entry.token] = hlsProxyTarget{url: entry.url, inherited: entry.inherited, recent: reg.recent.PushFront(entry.token)}
				reg.tokens[entry.key] = entry.token
				reg.totalBytes += entry.size
				protected[entry.token] = struct{}{}
				continue
			}
		}
		reg.targets[entry.token] = hlsProxyTarget{url: entry.url, inherited: entry.inherited, recent: reg.recent.PushFront(entry.token)}
		reg.tokens[entry.key] = entry.token
		reg.totalBytes += entry.size
		protected[entry.token] = struct{}{}
	}
	for len(reg.targets) > maxHLSProxyTargets || (reg.totalBytes > maxHLSProxyRegistryBytes && len(reg.targets) > 1) {
		oldest := reg.recent.Back()
		for oldest != nil {
			token := oldest.Value.(string)
			if token == reg.rootToken {
				oldest = oldest.Prev()
				continue
			}
			if _, keep := protected[token]; keep {
				oldest = oldest.Prev()
				continue
			}
			break
		}
		if oldest == nil {
			break
		}
		evictedToken := oldest.Value.(string)
		evicted := reg.targets[evictedToken]
		reg.recent.Remove(oldest)
		delete(reg.targets, evictedToken)
		evictedKey := hlsTargetKey(evicted.url, evicted.inherited)
		if mapped, ok := reg.tokens[evictedKey]; ok && mapped == evictedToken {
			delete(reg.tokens, evictedKey)
		}
		reg.totalBytes -= len(evicted.url) + len(evicted.inherited.definitions)
	}
	b.closed = true
	b.entries = nil
	b.index = nil
	b.usedBytes = 0
	return nil
}

var hlsDeliveryDirectives = [...]string{"_HLS_msn", "_HLS_part", "_HLS_skip"}

// ForwardHLSDeliveryDirectives replaces stale reload controls on an allowlisted
// target, preserving the raw encoding and ordering of other query fields.
// It reports whether the incoming request asks for a blocking reload.
func ForwardHLSDeliveryDirectives(target *url.URL, incoming url.Values) bool {
	directives := url.Values{}
	for _, name := range hlsDeliveryDirectives {
		if incoming.Has(name) {
			directives.Set(name, incoming.Get(name))
		}
	}
	var fields []string
	if target.RawQuery != "" {
		for field := range strings.SplitSeq(target.RawQuery, "&") {
			key, _, _ := strings.Cut(field, "=")
			name, err := url.PathUnescape(key)
			if err != nil || !slices.Contains(hlsDeliveryDirectives[:], name) {
				fields = append(fields, field)
			}
		}
	}
	if len(directives) > 0 {
		fields = append(fields, directives.Encode())
	}
	target.RawQuery = strings.Join(fields, "&")
	return directives.Has("_HLS_msn") || directives.Has("_HLS_part")
}

// HLSBlockingReloadClient prepares a reusable client for blocking playlist reloads.
// Keep the base client's connection setup, proxy and redirect policies.
func HLSBlockingReloadClient(base *http.Client) *http.Client {
	const minimum = 20 * time.Second
	client := *base
	if client.Timeout > 0 && client.Timeout < minimum {
		client.Timeout = minimum
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if widened, changed := widenHLSResponseHeaderTimeout(transport, minimum); changed {
		client.Transport = widened
		return &client
	}
	if client.Timeout == base.Timeout {
		return base
	}
	return &client
}

// widenHLSResponseHeaderTimeout returns transport with every reachable,
// explicitly short *http.Transport.ResponseHeaderTimeout widened to minimum.
// The wrapper stack is rebuilt around the widened transports instead of being
// flattened: dropping a *restrictedDialTransport would silently reopen direct
// connections to private addresses, and dropping an unknown wrapper would
// discard whatever policy it implements. Wrapper fields other than the wrapped
// transport are carried over unchanged, so a custom retry backoff or sleep hook
// keeps working. It reports false when nothing needed widening or when an
// opaque wrapper hides the connection setup, and the transport is then reused
// as it is.
func widenHLSResponseHeaderTimeout(transport http.RoundTripper, minimum time.Duration) (http.RoundTripper, bool) {
	// widen clones one layer, recursing into the transports it wraps. A layer
	// whose effective ResponseHeaderTimeout is already wide enough (or unset,
	// meaning no timeout at all) is returned untouched.
	var widen func(rt http.RoundTripper) (http.RoundTripper, bool)
	widen = func(rt http.RoundTripper) (http.RoundTripper, bool) {
		switch layer := rt.(type) {
		case *http.Transport:
			if layer == nil || layer.ResponseHeaderTimeout <= 0 || layer.ResponseHeaderTimeout >= minimum {
				return rt, false
			}
			clone := layer.Clone()
			clone.ResponseHeaderTimeout = minimum
			return clone, true
		case *retryingRoundTripper:
			if layer == nil {
				return rt, false
			}
			base, changed := widen(layer.Unwrap())
			if !changed {
				return rt, false
			}
			clone := *layer
			clone.base = base
			return &clone, true
		case *restrictedDialTransport:
			if layer == nil {
				return rt, false
			}
			direct, directChanged := widen(layer.direct)
			proxied, proxiedChanged := widen(layer.proxied)
			if !directChanged && !proxiedChanged {
				return rt, false
			}
			// The derived guard owns the widened sides. Borrowed sides keep
			// their original owner's idle-connection lifecycle.
			closers := make([]func(), 2, max(2, len(layer.closers)))
			for i, side := range [...]struct {
				transport http.RoundTripper
				changed   bool
			}{{direct, directChanged}, {proxied, proxiedChanged}} {
				if closer, ok := side.transport.(interface{ CloseIdleConnections() }); side.changed && ok {
					closers[i] = closer.CloseIdleConnections
				}
			}
			// The first two original hooks belong to the direct and proxied
			// sides respectively. Carry over any additional hooks.
			if len(layer.closers) > 2 {
				closers = append(closers, layer.closers[2:]...)
			}
			return &restrictedDialTransport{
				policy:  layer.policy,
				direct:  direct,
				proxied: proxied,
				closers: closers,
			}, true
		default:
			// A foreign RoundTripper (a test double, a tracing wrapper, another
			// package's guard) cannot be rebuilt without losing its behaviour, and
			// its inner transport is not reachable from here.
			return rt, false
		}
	}
	return widen(transport)
}

// ExpandHLSPlaylistURIs substitutes variables in URI lines and quoted attributes.
// Imported names are read from the parent scope, when supplied.
func ExpandHLSPlaylistURIs(text string, baseURL *url.URL, parent ...HLSVariables) string {
	var inherited HLSVariables
	if len(parent) > 0 {
		inherited = parent[0]
	}
	expanded, _ := ExpandHLSPlaylistWithVariables(text, baseURL, inherited)
	return expanded
}

// ExpandHLSPlaylistWithVariables also returns the resolved definitions for child playlists.
func ExpandHLSPlaylistWithVariables(text string, baseURL *url.URL, inherited HLSVariables) (string, HLSVariables) {
	expanded, vars, err := ExpandHLSPlaylistWithVariablesBounded(text, baseURL, inherited, MaxExpandedHLSPlaylistBytes)
	if err != nil {
		return "", HLSVariables{}
	}
	return expanded, vars
}

// ExpandHLSPlaylistWithVariablesBounded expands EXT-X-DEFINE variables while enforcing a
// cumulative output byte budget so repeated references to large values cannot exhaust memory.
func ExpandHLSPlaylistWithVariablesBounded(text string, baseURL *url.URL, inherited HLSVariables, maxBytes int) (string, HLSVariables, error) {
	if maxBytes <= 0 {
		maxBytes = MaxExpandedHLSPlaylistBytes
	}
	text = strings.TrimPrefix(text, "\uFEFF")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	// A lone CR is a line break to every HLS parser. Normalizing it here keeps a bare
	// "\r" from fusing two lines into one, where the second half would ride along inside
	// the first as an attribute the rewrite never inspects on its own line.
	text = strings.ReplaceAll(text, "\r", "\n")
	// A NUL, VT or FF is never part of a valid manifest, but several parsers end an
	// attribute list on one, so they would read an attribute this package never saw.
	if hlsForbiddenSeparator(text) {
		return "", HLSVariables{}, ErrHLSDisallowedURI
	}
	if len(text) > maxBytes {
		return "", HLSVariables{}, ErrHLSPlaylistTooLarge
	}
	if !strings.Contains(text, hlsDefineTag) {
		return text, HLSVariables{}, nil
	}
	lines := strings.Split(text, "\n")
	values := make(map[string]string)
	// queryOrigins records which values are query-string credentials and the origin they
	// were captured from. The query string of this request is the source of both the
	// secret and its scope: a master's own parameters belong to the master's origin.
	var queryOrigins map[string]string
	queryOrigin := ""
	if baseURL != nil {
		queryOrigin = CanonicalOrigin(baseURL.String())
	}
	for _, line := range lines {
		definition, ok := strings.CutPrefix(strings.TrimSpace(line), hlsDefineTag)
		if !ok {
			continue
		}
		attrs := ParseHLSAttrList(definition)
		name := attrs["NAME"]
		value, found := attrs["VALUE"]
		secret := false
		// secretOrigin is the origin a query credential was captured from. An IMPORT
		// must preserve its parent scope rather than re-scoping the value to this
		// playlist's own origin, otherwise a child on another origin would launder
		// the parent's credential into that origin.
		secretOrigin := ""
		if param := attrs["QUERYPARAM"]; param != "" {
			name = param
			value, found = hlsQueryParam(baseURL, param)
			secret = true
			secretOrigin = queryOrigin
		} else if imported := attrs["IMPORT"]; imported != "" {
			name = imported
			value, found = inherited.values[name]
			if orig, ok := inherited.queryOrigins[name]; ok {
				secret = true
				secretOrigin = orig
				found = found && secretOrigin != "" && secretOrigin == queryOrigin
			}
		}
		if !found || !hlsVariableName.MatchString(name) || strings.ContainsAny(value, "\"\r\n\x00") {
			continue
		}
		values[name] = value
		if secret {
			queryOrigins = ensureHLSOriginMap(queryOrigins)
			queryOrigins[name] = secretOrigin
			continue
		}
		delete(queryOrigins, name)
	}

	var definitions, staticDefinitions strings.Builder
	for _, name := range slices.Sorted(maps.Keys(values)) {
		entry := hlsDefineTag + `NAME="` + name + `",VALUE="` + values[name] + "\"\n"
		if definitions.Len()+len(entry) > maxBytes {
			return "", HLSVariables{}, ErrHLSPlaylistTooLarge
		}
		definitions.WriteString(entry)
		if _, secret := queryOrigins[name]; !secret {
			staticDefinitions.WriteString(entry)
		}
	}

	usedBytes := 0
	account := func(n int) error {
		if n < 0 || usedBytes+n > maxBytes {
			return ErrHLSPlaylistTooLarge
		}
		usedBytes += n
		return nil
	}

	// expand substitutes variables for a reference that resolved to targetOrigin. Values
	// captured from another origin's query string are credentials: they are left
	// unexpanded, and the caller drops the whole reference (see expandURI).
	expandFor := func(raw, targetOrigin string) (string, error) {
		matches := hlsVariableRef.FindAllStringIndex(raw, -1)
		if len(matches) == 0 {
			if err := account(len(raw)); err != nil {
				return "", err
			}
			return raw, nil
		}
		// Compute expanded size before allocating so malicious expansions fail fast.
		outLen := len(raw)
		for _, m := range matches {
			ref := raw[m[0]:m[1]]
			name := ref[2 : len(ref)-1]
			if val, ok := values[name]; ok && hlsValueScopedTo(queryOrigins, name, targetOrigin) {
				outLen += len(val) - len(ref)
				if usedBytes+outLen > maxBytes {
					return "", ErrHLSPlaylistTooLarge
				}
			}
		}
		if err := account(outLen); err != nil {
			return "", err
		}
		var b strings.Builder
		b.Grow(outLen)
		last := 0
		for _, m := range matches {
			b.WriteString(raw[last:m[0]])
			ref := raw[m[0]:m[1]]
			name := ref[2 : len(ref)-1]
			if val, ok := values[name]; ok && hlsValueScopedTo(queryOrigins, name, targetOrigin) {
				b.WriteString(val)
			} else {
				b.WriteString(ref)
			}
			last = m[1]
		}
		b.WriteString(raw[last:])
		return b.String(), nil
	}
	// expandSelective substitutes only the references accepted by allow. It runs before
	// the origin of a reference is known, so it is used to compute that origin from the
	// harmless (non-credential) substitutions alone.
	expandSelective := func(raw string, allow func(name string) bool) (string, error) {
		matches := hlsVariableRef.FindAllStringIndex(raw, -1)
		if len(matches) == 0 {
			if err := account(len(raw)); err != nil {
				return "", err
			}
			return raw, nil
		}
		outLen := len(raw)
		for _, m := range matches {
			ref := raw[m[0]:m[1]]
			name := ref[2 : len(ref)-1]
			if val, ok := values[name]; ok && allow(name) {
				outLen += len(val) - len(ref)
				if usedBytes+outLen > maxBytes {
					return "", ErrHLSPlaylistTooLarge
				}
			}
		}
		if err := account(outLen); err != nil {
			return "", err
		}
		var b strings.Builder
		b.Grow(outLen)
		last := 0
		for _, m := range matches {
			b.WriteString(raw[last:m[0]])
			ref := raw[m[0]:m[1]]
			name := ref[2 : len(ref)-1]
			if val, ok := values[name]; ok && allow(name) {
				b.WriteString(val)
			} else {
				b.WriteString(ref)
			}
			last = m[1]
		}
		b.WriteString(raw[last:])
		return b.String(), nil
	}
	expandStatic := func(raw string) (string, error) {
		return expandSelective(raw, func(name string) bool {
			_, secret := queryOrigins[name]
			return !secret
		})
	}
	// expandURI expands one URI reference in two passes so a credential can never steer
	// the request at a different origin than the one it was captured from.
	//
	// A single pass is exploitable: a reference such as "{$evilBase}?tok={$secret}"
	// resolves to the origin of the (harmless) static value, which then licenses the
	// credential, and the concatenated result retargets the request to evil.example
	// while carrying the token. The first pass therefore expands ONLY non-credential
	// values, the origin is computed from that result, and only then are credentials
	// scoped to it substituted.
	expandURI := func(raw string) (string, error) {
		staticExpanded, err := expandStatic(raw)
		if err != nil {
			return "", err
		}
		origin := hlsReferenceOrigin(baseURL, staticExpanded)
		if hlsUnscopedQuerySecret(queryOrigins, staticExpanded, origin) {
			// The static expansion itself smuggled a credential reference into a
			// scope it does not belong to. Drop the reference.
			if err := account(len(staticExpanded)); err != nil {
				return "", err
			}
			return "", nil
		}
		if !hlsVariableRef.MatchString(staticExpanded) {
			return staticExpanded, nil
		}
		finalExpanded, err := expandFor(staticExpanded, origin)
		if err != nil {
			return "", err
		}
		// A credential may not move the target: if substituting it changed the origin
		// (for example "ok.example/{$secret}" with a value of "//evil.example/x"),
		// the reference is dropped rather than handed to the player.
		if hlsReferenceOrigin(baseURL, finalExpanded) != origin {
			if err := account(len(finalExpanded)); err != nil {
				return "", err
			}
			return "", nil
		}
		if hlsUnscopedQuerySecret(queryOrigins, finalExpanded, origin) {
			if err := account(len(finalExpanded)); err != nil {
				return "", err
			}
			return "", nil
		}
		return finalExpanded, nil
	}

	for i, line := range lines {
		if i > 0 {
			if err := account(1); err != nil {
				return "", HLSVariables{}, err
			}
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, hlsDefineTag) {
			if err := account(len(line)); err != nil {
				return "", HLSVariables{}, err
			}
			continue
		}
		if !strings.HasPrefix(trimmed, "#") {
			exp, err := expandURI(trimmed)
			if err != nil {
				return "", HLSVariables{}, err
			}
			lines[i] = exp
			continue
		}
		tag, attrs, isTag := strings.Cut(trimmed, ":")
		if isTag && strings.HasPrefix(tag, "#EXT") && tag != "#EXTINF" {
			if err := account(len(tag) + 1); err != nil {
				return "", HLSVariables{}, err
			}
			// URI attributes are expanded for the origin they resolve to; every other
			// attribute is never published, so it only needs the static values.
			expAttrs, err := rewriteHLSQuotedAttributesErr(attrs, func(name, value string) (string, error) {
				if hlsURIAttribute(name) {
					return expandURI(value)
				}
				return expandStatic(value)
			}, account)
			if err != nil {
				return "", HLSVariables{}, err
			}
			lines[i] = tag + ":" + expAttrs
		} else {
			if err := account(len(line)); err != nil {
				return "", HLSVariables{}, err
			}
		}
	}
	return strings.Join(lines, "\n"), HLSVariables{
		values:            values,
		definitions:       definitions.String(),
		staticDefinitions: staticDefinitions.String(),
		queryOrigins:      queryOrigins,
	}, nil
}

// ensureHLSOriginMap allocates the QUERYPARAM provenance map on first use.
func ensureHLSOriginMap(m map[string]string) map[string]string {
	if m == nil {
		return make(map[string]string, 2)
	}
	return m
}

// hlsValueScopedTo reports whether a resolved variable may be substituted into a reference
// that resolves to targetOrigin. A QUERYPARAM-derived value is a credential captured from
// one origin's query string and is only ever sent back to that same origin. An empty
// targetOrigin means the reference is opaque or unresolvable, which is never a licence to
// publish a credential.
func hlsValueScopedTo(queryOrigins map[string]string, name, targetOrigin string) bool {
	origin, secret := queryOrigins[name]
	if !secret {
		return true
	}
	return origin != "" && origin == targetOrigin
}

// hlsUnscopedQuerySecret reports whether raw references a QUERYPARAM-derived value that may
// not be sent to targetOrigin, i.e. whether the reference has to be dropped entirely.
func hlsUnscopedQuerySecret(queryOrigins map[string]string, raw, targetOrigin string) bool {
	if len(queryOrigins) == 0 {
		return false
	}
	for _, m := range hlsVariableRef.FindAllString(raw, -1) {
		name := m[2 : len(m)-1]
		if _, secret := queryOrigins[name]; secret && !hlsValueScopedTo(queryOrigins, name, targetOrigin) {
			return true
		}
	}
	return false
}

func rewriteHLSQuotedAttributesErr(attrs string, rewrite func(name, value string) (string, error), account func(int) error) (string, error) {
	matches := hlsQuotedAttribute.FindAllStringSubmatchIndex(attrs, -1)
	if len(matches) == 0 {
		// A lone separator byte in front of the leading attribute fails the anchor too, so
		// a matchless attribute list must not carry one.
		if hlsForbiddenSeparator(attrs) {
			return "", ErrHLSDisallowedURI
		}
		if err := account(len(attrs)); err != nil {
			return "", err
		}
		return attrs, nil
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		gap := attrs[last:m[0]]
		if err := account(len(gap)); err != nil {
			return "", err
		}
		lead, ok := hlsAnchorSeparator(attrs, m)
		if !ok {
			return "", ErrHLSDisallowedURI
		}
		if err := account(len(lead)); err != nil {
			return "", err
		}
		b.WriteString(gap)
		b.WriteString(lead)
		attr := attrs[m[2]:m[3]]
		name, _, _ := strings.Cut(strings.TrimLeft(attr, ", \t"), "=")
		quote := strings.IndexByte(attr, '"')
		prefix := attr[:quote+1]
		if err := account(len(prefix) + 1); err != nil {
			return "", err
		}
		val, err := rewrite(strings.TrimSpace(name), attr[quote+1:len(attr)-1])
		if err != nil {
			return "", err
		}
		b.WriteString(prefix)
		b.WriteString(val)
		b.WriteByte('"')
		last = m[1]
	}
	tail := attrs[last:]
	if err := account(len(tail)); err != nil {
		return "", err
	}
	b.WriteString(tail)
	return b.String(), nil
}

func hlsQueryParam(baseURL *url.URL, name string) (string, bool) {
	if baseURL == nil {
		return "", false
	}
	for field := range strings.SplitSeq(baseURL.RawQuery, "&") {
		key, value, _ := strings.Cut(field, "=")
		decodedKey, err := url.PathUnescape(key)
		if err == nil && decodedKey == name {
			if decoded, err := url.PathUnescape(value); err == nil {
				return decoded, true
			}
		}
	}
	return "", false
}

func rewriteHLSURIAttributesErr(attrs string, rewrite func(string) (string, error)) (string, error) {
	matches := hlsQuotedAttribute.FindAllStringSubmatchIndex(attrs, -1)
	if len(matches) == 0 {
		if hlsUnquotedURI.MatchString(attrs) || hlsForbiddenSeparator(attrs) {
			return "", ErrHLSDisallowedURI
		}
		return attrs, nil
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		gap := attrs[last:m[0]]
		lead, ok := hlsAnchorSeparator(attrs, m)
		if !ok || hlsUnquotedURI.MatchString(gap) {
			return "", ErrHLSDisallowedURI
		}
		b.WriteString(gap)
		b.WriteString(lead)
		attr := attrs[m[2]:m[3]]
		name, _, _ := strings.Cut(strings.TrimLeft(attr, ", \t"), "=")
		quote := strings.IndexByte(attr, '"')
		val := attr[quote+1 : len(attr)-1]
		if val != "" && hlsURIAttribute(name) {
			rewritten, err := rewrite(val)
			if err != nil {
				return "", err
			}
			val = rewritten
		}
		b.WriteString(attr[:quote+1])
		b.WriteString(val)
		b.WriteByte('"')
		last = m[1]
	}
	tail := attrs[last:]
	if hlsUnquotedURI.MatchString(tail) {
		return "", ErrHLSDisallowedURI
	}
	b.WriteString(tail)
	return b.String(), nil
}

func resolveHLSHTTPReference(baseURL *url.URL, raw string) (*url.URL, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, false
	}
	if u.Scheme == "" && baseURL != nil {
		u = baseURL.ResolveReference(u)
	}
	return u, u.Scheme == "" || u.Scheme == "https" || u.Scheme == "http"
}

// ResolveHLSURIAttributes makes the HTTP(S) URI attributes in a playlist tag absolute.
func ResolveHLSURIAttributes(line string, baseURL *url.URL) string {
	out, err := ResolveHLSURIAttributesBounded(line, baseURL, MaxExpandedHLSPlaylistBytes)
	if err != nil {
		return line
	}
	return out
}

// ResolveHLSURIAttributesBounded resolves HTTP(S) URI attributes while enforcing per-URI
// and line byte budgets so long base URL paths cannot expand into unbounded strings.
func ResolveHLSURIAttributesBounded(line string, baseURL *url.URL, maxLineBytes int) (string, error) {
	if maxLineBytes <= 0 {
		maxLineBytes = MaxExpandedHLSPlaylistBytes
	}
	tag, attrs, ok := strings.Cut(line, ":")
	if !ok || baseURL == nil {
		if len(line) > maxLineBytes {
			return "", ErrHLSPlaylistTooLarge
		}
		return line, nil
	}
	used := len(tag) + 1
	rewritten, err := rewriteHLSURIAttributesErr(attrs, func(raw string) (string, error) {
		if u, ok := resolveHLSHTTPReference(baseURL, raw); ok {
			abs := u.String()
			if len(abs) > MaxHLSResolvedURILen || used+len(abs) > maxLineBytes {
				return "", ErrHLSPlaylistTooLarge
			}
			used += len(abs)
			return abs, nil
		}
		return raw, nil
	})
	if err != nil {
		return "", err
	}
	out := tag + ":" + rewritten
	if len(out) > maxLineBytes {
		return "", ErrHLSPlaylistTooLarge
	}
	return out, nil
}

// RewriteProxyHLSPlaylist resolves playlist references and passes each upstream URL and
// its local filename extension to the proxy that will serve it.
func RewriteProxyHLSPlaylist(text string, baseURL *url.URL, proxyURI func(absURL, ext string) string) string {
	return RewriteProxyHLSPlaylistWithVariables(text, baseURL, HLSVariables{}, func(absURL, ext string, _ HLSVariables) string {
		return proxyURI(absURL, ext)
	})
}

// RewriteProxyHLSPlaylistWithVariables propagates a snapshot of the master variables
// alongside each child playlist URL. Media playlists opt in to those values with IMPORT.
func RewriteProxyHLSPlaylistWithVariables(text string, baseURL *url.URL, inherited HLSVariables, proxyURI func(absURL, ext string, vars HLSVariables) string) string {
	out, err := RewriteProxyHLSPlaylistWithVariablesBounded(text, baseURL, inherited, MaxExpandedHLSPlaylistBytes, proxyURI)
	if err != nil {
		return ""
	}
	return out
}

// RewriteProxyHLSPlaylistWithVariablesBounded expands variables and rewrites playlist URIs
// within maxBytes, returning ErrHLSPlaylistTooLarge if expanded output or cumulative resolved
// upstream URIs exceed the configured budget.
func RewriteProxyHLSPlaylistWithVariablesBounded(text string, baseURL *url.URL, inherited HLSVariables, maxBytes int, proxyURI func(absURL, ext string, vars HLSVariables) string) (string, error) {
	return RewriteProxyHLSPlaylistWithVariablesBoundedErr(text, baseURL, inherited, maxBytes, func(absURL, ext string, vars HLSVariables) (string, error) {
		return proxyURI(absURL, ext, vars), nil
	})
}

// RewriteProxyHLSPlaylistWithVariablesBoundedErr is RewriteProxyHLSPlaylistWithVariablesBounded
// with a fallible URI factory, so a caller that stages registrations (see HLSProxyBatch) can
// abort the whole rewrite when a playlist exceeds its target budget.
func RewriteProxyHLSPlaylistWithVariablesBoundedErr(text string, baseURL *url.URL, inherited HLSVariables, maxBytes int, proxyURI func(absURL, ext string, vars HLSVariables) (string, error)) (string, error) {
	if maxBytes <= 0 {
		maxBytes = MaxExpandedHLSPlaylistBytes
	}
	// Same line-break normalization and control-byte guard as the expander: this function
	// splits the playlist on its own, so a manifest that reaches it must not carry a lone
	// CR or a C0 separator that could hide an attribute from the checks below.
	text = strings.TrimPrefix(text, "\uFEFF")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	if hlsForbiddenSeparator(text) {
		return "", ErrHLSDisallowedURI
	}
	resolvedBytes := 0
	rewrite := func(raw string, playlist bool, defaultExt string, vars HLSVariables) (string, error) {
		if scheme, hasScheme := hlsURIReferenceScheme(raw); hasScheme && scheme != "http" && scheme != "https" {
			return "", ErrHLSDisallowedURI
		}
		u, ok := resolveHLSHTTPReference(baseURL, raw)
		if !ok {
			// Opacity is rejected here: it stays allowed only on the key, map and
			// rendition metadata tags that passHLSURI checks explicitly.
			return "", ErrHLSDisallowedURI
		}
		abs := u.String()
		if len(abs) > MaxHLSResolvedURILen || resolvedBytes+len(abs) > maxBytes {
			return "", ErrHLSPlaylistTooLarge
		}
		resolvedBytes += len(abs)
		ext := proxyHLSExtension(path.Ext(u.Path), defaultExt)
		if playlist || isKnownPlaylistPath(u.Path) {
			ext = ".m3u8"
		}
		return proxyURI(abs, ext, vars)
	}

	expanded, variables, err := ExpandHLSPlaylistWithVariablesBounded(text, baseURL, inherited, maxBytes)
	if err != nil {
		return "", err
	}
	lines := strings.Split(expanded, "\n")
	segmentExt := ".ts"
	if slices.ContainsFunc(lines, func(line string) bool {
		return strings.HasPrefix(strings.TrimSpace(line), "#EXT-X-MAP:")
	}) {
		segmentExt = ".m4s"
	}
	// Native players may still need definitions for reference types handled
	// downstream, such as variables in hexadecimal attributes. Only definitions that
	// are safe for any origin are published; a QUERYPARAM credential stays out of the
	// loopback manifest.
	var downstreamDefinitions string
	if variables.staticDefinitions != "" && slices.ContainsFunc(lines, func(line string) bool {
		line = strings.TrimSpace(line)
		return !strings.HasPrefix(line, hlsDefineTag) && hlsVariableRef.MatchString(line)
	}) {
		downstreamDefinitions = strings.TrimSuffix(variables.staticDefinitions, "\n")
	}
	var out strings.Builder
	out.Grow(min(len(expanded)+128, maxBytes))
	writeChunk := func(s string) error {
		if out.Len()+len(s) > maxBytes {
			return ErrHLSPlaylistTooLarge
		}
		out.WriteString(s)
		return nil
	}
	nextIsVariant := false
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if i > 0 {
			if out.Len()+1 > maxBytes {
				return "", ErrHLSPlaylistTooLarge
			}
			out.WriteByte('\n')
		}
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "#") {
			var vars HLSVariables
			if nextIsVariant {
				// Only static definitions (and same-origin credentials, see
				// inheritForOrigin) may be carried into the child playlist.
				vars = inheritForOrigin(baseURL, line, variables)
			}
			rewritten, err := rewrite(line, nextIsVariant, segmentExt, vars)
			if err != nil {
				return "", err
			}
			if err := writeChunk(rewritten); err != nil {
				return "", err
			}
			nextIsVariant = false
			continue
		}
		if strings.HasPrefix(line, hlsDefineTag) {
			// Drop upstream-only IMPORT and QUERYPARAM declarations from the
			// loopback response, using literal definitions if still needed.
			if err := writeChunk(downstreamDefinitions); err != nil {
				return "", err
			}
			downstreamDefinitions = ""
			continue
		}
		tag, rawAttrs, ok := strings.Cut(line, ":")
		if tag == "#EXT-X-STREAM-INF" || (tag == "#EXT-X-I-FRAME-STREAM-INF" && ParseHLSAttrList(rawAttrs)["URI"] == "") {
			nextIsVariant = true
		}
		if ok && strings.HasPrefix(tag, "#EXT") && tag != "#EXTINF" {
			var vars HLSVariables
			playlist := false
			defaultExt := ".ts"
			switch tag {
			case "#EXT-X-MEDIA", "#EXT-X-I-FRAME-STREAM-INF":
				vars = variables
				if uri := ParseHLSAttrList(rawAttrs)["URI"]; uri != "" {
					vars = inheritForOrigin(baseURL, uri, variables)
				}
				playlist = true
			case "#EXT-X-RENDITION-REPORT":
				vars = inherited
				if uri := ParseHLSAttrList(rawAttrs)["URI"]; uri != "" {
					vars = inheritForOrigin(baseURL, uri, inherited)
				}
				playlist = true
			case "#EXT-X-MAP":
				defaultExt = ".mp4"
			case "#EXT-X-PART":
				defaultExt = segmentExt
			case "#EXT-X-PRELOAD-HINT":
				switch ParseHLSAttrList(rawAttrs)["TYPE"] {
				case "MAP":
					defaultExt = ".mp4"
				case "PART":
					defaultExt = segmentExt
				}
			}
			rewrittenAttrs, err := rewriteHLSURIAttributesErr(rawAttrs, func(value string) (string, error) {
				// Key, map and rendition tags may keep an opaque DRM/inline reference;
				// every other URI attribute must resolve to HTTP(S).
				if hlsMetadataURITag(tag) {
					if scheme, hasScheme := hlsURIReferenceScheme(value); hasScheme && scheme != "http" && scheme != "https" {
						if _, opaque := hlsOpaqueURISchemes[scheme]; opaque {
							return value, nil
						}
						return "", ErrHLSDisallowedURI
					}
				}
				return rewrite(value, playlist, defaultExt, vars)
			})
			if err != nil {
				return "", err
			}
			line = tag + ":" + rewrittenAttrs
		}
		if err := writeChunk(line); err != nil {
			return "", err
		}
	}
	return out.String(), nil
}

// inheritForOrigin decides which definitions a child playlist may inherit from the
// playlist that references it. Static NAME/VALUE definitions are harmless and always
// travel with the reference; a QUERYPARAM-derived value is a credential and only travels
// to a child playlist on the origin that credential was captured from.
func inheritForOrigin(baseURL *url.URL, raw string, vars HLSVariables) HLSVariables {
	if len(vars.queryOrigins) == 0 {
		return vars
	}
	if hlsReferenceOrigin(baseURL, raw) == "" {
		return vars.withoutQuerySecrets()
	}
	for name := range vars.queryOrigins {
		if _, carried := vars.values[name]; !carried {
			continue
		}
		if hlsValueScopedTo(vars.queryOrigins, name, hlsReferenceOrigin(baseURL, raw)) {
			return vars
		}
	}
	return vars.withoutQuerySecrets()
}

func proxyHLSExtension(ext, defaultExt string) string {
	ext = strings.ToLower(ext)
	// Keep only extensions accepted by both FFmpeg 9.1 HLS allowlists.
	switch ext {
	case ".3gp", ".aac", ".avi", ".ac3", ".eac3", ".flac", ".mkv", ".m3u8", ".m4a", ".m4s", ".m4v", ".mpg", ".mov",
		".mp2", ".mp3", ".mp4", ".mpeg", ".mpegts", ".ogg", ".ogv", ".oga", ".ts", ".vob", ".vtt", ".wav", ".webvtt",
		".cmfv", ".cmfa", ".ec3", ".fmp4":
		return ext
	default:
		return defaultExt
	}
}

// ParseHLSAttrList parses a comma-separated HLS attribute list.
func ParseHLSAttrList(s string) map[string]string {
	out := make(map[string]string)
	i := 0
	n := len(s)
	for i < n {
		for i < n && (s[i] == ',' || s[i] == ' ' || s[i] == '\t') {
			i++
		}
		kStart := i
		for i < n && s[i] != '=' && s[i] != ',' {
			i++
		}
		if i >= n || s[i] != '=' {
			break
		}
		key := strings.ToUpper(strings.TrimSpace(s[kStart:i]))
		i++ // skip '='
		if i >= n {
			break
		}
		var val string
		if s[i] == '"' {
			i++
			vStart := i
			for i < n && s[i] != '"' {
				i++
			}
			val = s[vStart:i]
			if i < n && s[i] == '"' {
				i++
			}
		} else {
			vStart := i
			for i < n && s[i] != ',' {
				i++
			}
			val = strings.TrimSpace(s[vStart:i])
		}
		if key != "" {
			out[key] = val
		}
	}
	return out
}
