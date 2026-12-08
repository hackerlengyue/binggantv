package source

import (
	"container/list"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"iter"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/regexp"
)

const (
	hlsDefineTag                 = "#EXT-X-DEFINE:"
	maxHLSProxyTargets           = 8192 // Keep simultaneous long video and alternate-audio windows.
	MaxExpandedHLSPlaylistBytes  = 16 << 20
	MaxHLSResolvedURILen         = 64 << 10
	maxHLSProxyRegistryBytes     = 16 << 20
	maxRecentDetachedGenerations = 16
	maxRecentDetachedRuns        = 2 * maxHLSProxyTargets
	// maxHLSKeySnapshotRefs bounds the key-token references one playlist window
	// may retain. Every run stores the active key set at its first segment, so a
	// manifest that rotates a growing set of KEYFORMATs would otherwise retain
	// runs × keys references while staying below the target/run registry limits.
	// The same bound applies to every key snapshot the registry keeps reachable
	// from committed generations, so successive deltas cannot accumulate
	// independently allocated key sets while reusing the same proxy targets.
	maxHLSKeySnapshotRefs = 2 * maxHLSProxyTargets
	// maxBackfillRuns matches the reachable graph's run budget. A stale-reload
	// backfill stops instead of building a merge it would have to reject.
	maxBackfillRuns = 2 * maxHLSProxyTargets
	// maxHLSMediaWindowRuns bounds the runs one staged playlist response may
	// build. It matches the reachable graph's run budget, so a response that
	// could never commit fails while rewriting instead of allocating runs it
	// would have to discard.
	maxHLSMediaWindowRuns = maxBackfillRuns
)

// ErrHLSPlaylistTooLarge is returned when EXT-X-DEFINE variable expansion or playlist
// rewriting would exceed the configured cumulative output byte budget.
var ErrHLSPlaylistTooLarge = errors.New("expanded HLS playlist exceeds size limit")

// ErrHLSProxyBudgetExceeded is returned when the targets of active playlists and
// a staged response cannot fit together in the proxy registry.
var ErrHLSProxyBudgetExceeded = errors.New("HLS playlist references more targets than the proxy registry can retain")

var errHLSInvalidIV = errors.New("HLS playlist has an invalid IV variable")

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
	hlsQuotedAttribute     = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])([A-Za-z0-9-]+[ \t]*=[ \t]*"[^"]*")`)
	hlsQuotedOrIVAttribute = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])([A-Za-z0-9-]+[ \t]*=[ \t]*"[^"]*"|IV[ \t]*=[^,]*)`)
	hlsVariableName        = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
)

// hasHLSUnquotedURI reports whether s contains an ASCII case-insensitive URI= or
// SERVER-URI= attribute assignment (with optional spaces/tabs before '=') preceded
// by start-of-string or a non-name byte, matching `(?i)(^|[^A-Za-z0-9_-])(URI|SERVER-URI)[ \t]*=`.
func hasHLSUnquotedURI(s string) bool {
	if strings.IndexByte(s, '=') < 0 {
		return false
	}
	isNameOrUnderscore := func(b byte) bool {
		return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '=' {
			continue
		}
		end := i
		for end > 0 && (s[end-1] == ' ' || s[end-1] == '\t') {
			end--
		}
		if end >= 3 && strings.EqualFold(s[end-3:end], "URI") {
			if end == 3 || !isNameOrUnderscore(s[end-4]) {
				return true
			}
			if end >= 10 && strings.EqualFold(s[end-10:end], "SERVER-URI") {
				if end == 10 || !isNameOrUnderscore(s[end-11]) {
					return true
				}
			}
		}
	}
	return false
}

// normalizeHLSLineBreaks strips a leading UTF-8 BOM and collapses CRLF and lone CR
// into LF in a single pass, returning text unchanged with zero allocations when no CR
// is present.
func normalizeHLSLineBreaks(text string) string {
	text = strings.TrimPrefix(text, "\uFEFF")
	if strings.IndexByte(text, '\r') < 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == '\r' {
			b.WriteByte('\n')
			if i+1 < len(text) && text[i+1] == '\n' {
				i++
			}
			continue
		}
		b.WriteByte(text[i])
	}
	return b.String()
}

// hlsForbiddenSeparator rejects NUL, VT and FF, which some players treat as
// line or attribute delimiters. CR is normalized separately as a line break.
func hlsForbiddenSeparator(s string) bool {
	return strings.ContainsAny(s, "\x00\v\f")
}

// hlsVariableRefs yields the byte spans of {$name} references. A malformed
// reference can contain another opening brace, so resume at the first byte
// outside the name rather than skipping ahead to a closing brace.
func hlsVariableRefs(raw string) iter.Seq2[int, int] {
	return func(yield func(int, int) bool) {
		for offset := 0; offset < len(raw); {
			start := strings.Index(raw[offset:], "{$")
			if start < 0 {
				return
			}
			start += offset
			end := start + 2
			for end < len(raw) {
				c := raw[end]
				if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
					break
				}
				end++
			}
			offset = end
			if end > start+2 && end < len(raw) && raw[end] == '}' {
				offset++
				if !yield(start, offset) {
					return
				}
			}
		}
	}
}

func hasHLSVariableRef(raw string) bool {
	for range hlsVariableRefs(raw) {
		return true
	}
	return false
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
	name = strings.TrimSpace(name)
	return strings.EqualFold(name, "URI") || strings.EqualFold(name, "SERVER-URI")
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

type hlsResourceType uint8

const (
	hlsResourceUnknown hlsResourceType = iota
	hlsResourcePlaylist
	hlsResourceSegment
	hlsResourceInit
	hlsResourceKey
	hlsResourceOther
)

type hlsReferenceRole uint8

const (
	hlsReferenceRegular hlsReferenceRole = iota
	hlsReferenceFullSegment
	hlsReferenceRenditionReport
	hlsReferenceActiveMap
	hlsReferenceActiveKey
)

func (kind hlsResourceType) isPlaylist(path string) bool {
	return kind == hlsResourcePlaylist || (kind == hlsResourceUnknown && isKnownPlaylistPath(path))
}

type hlsProxyTarget struct {
	kind      hlsResourceType
	url       string
	inherited HLSVariables
	recent    *list.Element
}

type hlsProxyTargetKey struct {
	kind              hlsResourceType
	url               string
	definitions       string
	staticDefinitions string
}

func hlsTargetKey(rawURL string, vars HLSVariables, kind hlsResourceType) hlsProxyTargetKey {
	return hlsProxyTargetKey{kind, rawURL, vars.definitions, vars.staticDefinitions}
}

// HLSProxyTargets maps opaque capabilities to upstream URLs and their inherited variables.
// Its zero value is ready to use.
type HLSProxyTargets struct {
	mu         sync.Mutex
	targets    map[string]hlsProxyTarget
	tokenKey   *hlsProxyTokenKey
	recent     list.List
	rootToken  string
	totalBytes int
	// Keep the latest generation of each playlist reachable from the root.
	// Superseded targets remain available via the LRU while capacity allows.
	generations map[string]hlsPlaylistGeneration
	protected   map[string]struct{}
	// Keep a bounded LRU of recent generations for playlists not followed from
	// the root (e.g. EXT-X-RENDITION-REPORT targets) so delta merges retain
	// their prior window without pinning retired root renditions.
	recentGens     map[string]*list.Element
	recentGenOrder list.List
	recentGenRuns  int
	// keySets canonicalizes key-token snapshots across every committed
	// generation, active or detached, so reloads that rotate between the same
	// key sets share one exact-size slice. keyRefs bounds the total token
	// references those snapshots retain; merge and backfill keep runs from
	// earlier reloads, so per-window accounting alone would let successive
	// deltas accumulate thousands of independently allocated key sets.
	keySets map[string][]string
	// keySetIDs maps an interned snapshot's first-token address to its content
	// ID. Commits and budget passes reuse that identity instead of joining (and
	// hashing) the same thousands of tokens once per run.
	keySetIDs map[*string]string
	keyRefs   int
	// resetCandidates tracks the first full reload of each playlist whose window
	// lies below the retained timeline: entirely below its media sequences, or a
	// fixed-start EVENT playlist that regrew a shorter window from the same
	// first sequence. A second reload advancing the live edge confirms the
	// origin restarted its sequence, so the obsolete window is replaced instead
	// of being pinned by every later reload.
	resetCandidates map[string]hlsResetCandidate
	fetchSeq        atomic.Uint64
}

// hlsResetCandidate is the first full reload observed below the retained
// window's media-sequence range. end records that observation's live edge so a
// later reload can only confirm the reset by moving the edge forward: a
// reordered window whose start merely advanced is not a restarted timeline.
type hlsResetCandidate struct {
	start, end uint64
	fetchSeq   uint64
}

func (a *HLSProxyTargets) nextFetchSeq() uint64 {
	return a.fetchSeq.Add(1)
}

type hlsProxyTokenKey struct {
	key  [32]byte
	pool sync.Pool
}

func (a *HLSProxyTargets) tokenKeyLocked() *hlsProxyTokenKey {
	if a.tokenKey == nil {
		a.tokenKey = new(hlsProxyTokenKey)
		_, _ = rand.Read(a.tokenKey.key[:])
	}
	return a.tokenKey
}

type hlsTokenHMAC struct {
	mac hash.Hash
	buf [256]byte
	sum [sha256.Size]byte
}

// Derive the same opaque token in every staged batch without publishing a
// target or reserving registry space. Length prefixes distinguish the fields.
func (secret *hlsProxyTokenKey) token(key hlsProxyTargetKey) string {
	h, _ := secret.pool.Get().(*hlsTokenHMAC)
	if h == nil {
		h = &hlsTokenHMAC{mac: hmac.New(sha256.New, secret.key[:])}
	} else {
		h.mac.Reset()
	}
	h.buf[0] = byte(key.kind)
	_, _ = h.mac.Write(h.buf[:1])
	for _, field := range [...]string{key.url, key.definitions, key.staticDefinitions} {
		binary.BigEndian.PutUint64(h.buf[:8], uint64(len(field)))
		_, _ = h.mac.Write(h.buf[:8])
		for off := 0; off < len(field); {
			n := copy(h.buf[:], field[off:])
			_, _ = h.mac.Write(h.buf[:n])
			off += n
		}
	}
	h.mac.Sum(h.sum[:0])
	var out [32]byte
	hex.Encode(out[:], h.sum[:16])
	secret.pool.Put(h)
	return string(out[:])
}

func (a *HLSProxyTargets) Register(rawURL string, inherited HLSVariables) string {
	return a.register(rawURL, inherited, false)
}

// RegisterRoot keeps the published entry point available for the lifetime of the proxy.
func (a *HLSProxyTargets) RegisterRoot(rawURL string, inherited HLSVariables) string {
	return a.register(rawURL, inherited, true)
}

func (a *HLSProxyTargets) register(rawURL string, inherited HLSVariables, root bool) string {
	key := hlsTargetKey(rawURL, inherited, hlsResourceUnknown)
	a.mu.Lock()
	defer a.mu.Unlock()
	token := a.tokenKeyLocked().token(key)
	if target, ok := a.targets[token]; ok {
		a.recent.MoveToFront(target.recent)
		if root {
			a.rootToken = token
		}
		return token
	}
	if a.targets == nil {
		a.targets = make(map[string]hlsProxyTarget, 16)
	}
	a.targets[token] = hlsProxyTarget{url: rawURL, inherited: inherited, recent: a.recent.PushFront(token)}
	a.totalBytes += len(rawURL) + len(inherited.definitions)
	if root {
		a.rootToken = token
	}
	a.trimLocked(a.protected)
	return token
}

func (a *HLSProxyTargets) evictLocked(node *list.Element) {
	token := node.Value.(string)
	a.recent.Remove(node)
	target, ok := a.targets[token]
	if !ok || target.recent != node {
		return
	}
	delete(a.targets, token)
	a.totalBytes -= len(target.url) + len(target.inherited.definitions)
	a.deleteRecentGenerationLocked(token)
	delete(a.resetCandidates, token)
}

func (a *HLSProxyTargets) Lookup(token string) (string, HLSVariables, bool) {
	target, ok := a.lookup(token)
	return target.url, target.inherited, ok
}

func (a *HLSProxyTargets) lookup(token string) (hlsProxyTarget, bool) {
	a.mu.Lock()
	target, ok := a.targets[token]
	if ok {
		a.recent.MoveToFront(target.recent)
	}
	a.mu.Unlock()
	return target, ok
}

// Clear releases all registered targets.
func (a *HLSProxyTargets) Clear() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.targets = nil
	a.tokenKey = nil
	a.recent.Init()
	a.rootToken = ""
	a.totalBytes = 0
	a.generations = nil
	a.protected = nil
	a.recentGens = nil
	a.recentGenOrder.Init()
	a.recentGenRuns = 0
	a.keySets = nil
	a.keySetIDs = nil
	a.keyRefs = 0
	a.resetCandidates = nil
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
	tokenKey  *hlsProxyTokenKey
	countCap  int
	bytesCap  int
	entries   []hlsBatchEntry
	index     map[hlsProxyTargetKey]int
	usedBytes int
	closed    bool
	owner     string
	fetchSeq  uint64
	window    hlsMediaWindow
}

type hlsBatchEntry struct {
	key         hlsProxyTargetKey
	token       string
	inherited   HLSVariables
	size        int
	follow      bool
	fullSegment bool
}

// NewBatch starts a staged registration set sized by the registry's non-pinned capacity.
func (a *HLSProxyTargets) NewBatch() *HLSProxyBatch {
	a.mu.Lock()
	tokenKey := a.tokenKeyLocked()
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
		tokenKey: tokenKey,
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
	return b.registerReference(rawURL, inherited, hlsResourceUnknown, hlsReferenceRegular)
}

func (b *HLSProxyBatch) registerReference(rawURL string, inherited HLSVariables, kind hlsResourceType, role hlsReferenceRole) (string, error) {
	if b == nil || b.registry == nil || b.closed {
		return "", ErrHLSProxyBatchClosed
	}
	key := hlsTargetKey(rawURL, inherited, kind)
	i, staged := b.index[key]
	if !staged {
		i = len(b.entries)
		if err := b.stage(hlsBatchEntry{key: key, inherited: inherited, size: len(rawURL) + len(inherited.definitions)}); err != nil {
			return "", err
		}
	}
	entry := &b.entries[i]
	token := entry.token
	entry.follow = entry.follow || (role != hlsReferenceRenditionReport && (kind == hlsResourcePlaylist || kind == hlsResourceUnknown))
	switch role {
	case hlsReferenceFullSegment:
		entry.fullSegment = true
		if !b.window.addSegment(token) {
			return "", ErrHLSProxyBudgetExceeded
		}
	case hlsReferenceActiveMap:
		b.window.setActiveMap(token)
	case hlsReferenceActiveKey:
		b.window.setActiveKey(token)
	}
	return token, nil
}

// stage checks the batch budget before deriving and storing a token.
func (b *HLSProxyBatch) stage(entry hlsBatchEntry) error {
	if b.closed {
		return ErrHLSProxyBatchClosed
	}
	if len(b.entries) >= b.countCap || b.usedBytes+entry.size > b.bytesCap {
		return ErrHLSProxyBudgetExceeded
	}
	entry.token = b.tokenKey.token(entry.key)
	b.index[entry.key] = len(b.entries)
	b.entries = append(b.entries, entry)
	b.usedBytes += entry.size
	return nil
}

// Abort discards every staged target without publishing it.
func (b *HLSProxyBatch) Abort() {
	if b != nil {
		b.close()
	}
}

func (b *HLSProxyBatch) close() {
	b.closed = true
	b.entries = nil
	b.index = nil
	b.usedBytes = 0
	b.fetchSeq = 0
	b.window = hlsMediaWindow{}
}

// Commit verifies the combined budget and publishes the batch atomically.
func (b *HLSProxyBatch) Commit() error {
	if b == nil || b.registry == nil || b.closed {
		return ErrHLSProxyBatchClosed
	}
	if b.window.keyBudgetExceeded {
		return ErrHLSProxyBudgetExceeded
	}
	reg := b.registry
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.tokenKey != b.tokenKey {
		return ErrHLSProxyBatchClosed
	}
	active := reg.protected
	generations := reg.generations
	staged := make(map[string]struct{}, len(b.entries))
	for _, entry := range b.entries {
		staged[entry.token] = struct{}{}
	}
	var (
		effectiveGen     hlsPlaylistGeneration
		stale            bool
		reachable        bool
		resetCandidate   hlsResetCandidate
		confirmedRestart bool
		deadDetached     []string
	)
	if b.owner != "" {
		if _, present := reg.targets[b.owner]; !present {
			return ErrHLSProxyBatchClosed
		}
		// Canonicalize the staged window's key snapshots against the
		// registry-wide interner before the merge copies them into the
		// generation. Merged and backfilled runs keep snapshots from earlier
		// reloads, so interning here is what lets an identical key set share one
		// exact-size allocation across generations instead of accumulating one
		// separately budgeted set per reload.
		keySets := maps.Clone(reg.keySets)
		if keySets == nil {
			keySets = make(map[string][]string, len(b.window.keySets))
		}
		canonical := make(map[*string][]string, len(b.window.keySets))
		for i := range b.window.segments {
			run := &b.window.segments[i]
			run.keyTokens = internHLSKeySnapshot(keySets, canonical, b.window.keySetIDs, run.keyTokens)
			run.mapKeyTokens = internHLSKeySnapshot(keySets, canonical, b.window.keySetIDs, run.mapKeyTokens)
		}
		prior, hasPrior := reg.lookupPriorGenerationLocked(b.owner)
		incoming := b.generation(prior)
		resetCandidate = reg.resetCandidates[b.owner]
		fromOldTimeline := incoming.fetchSeq > 0 && incoming.fetchSeq < prior.timelineFloorFetchSeq
		stale = hasPrior && isStaleHLSGeneration(prior, incoming)
		incoming.timelineFloorFetchSeq = prior.timelineFloorFetchSeq
		switch {
		case fromOldTimeline:
			effectiveGen = prior
		case stale:
			var restarted bool
			if b.window.skipped == 0 {
				resetCandidate, restarted = advanceHLSResetCandidate(resetCandidate, prior, incoming)
			}
			if restarted {
				confirmedRestart = true
				stale = false
				incoming.timelineFloorFetchSeq = incoming.fetchSeq
				effectiveGen = incoming
			} else {
				// Backfill only the skipped interval. Fetch order still belongs
				// to the response that supplied the retained explicit runs.
				effectiveGen = backfillHLSSkippedSegments(prior, incoming)
			}
		default:
			if incoming.fetchSeq >= resetCandidate.fetchSeq {
				resetCandidate = hlsResetCandidate{}
			}
			effectiveGen = incoming
			if incoming.fetchSeq == 0 {
				effectiveGen.fetchSeq = prior.fetchSeq
			}
		}
		// Record the restart observation before any budget check can reject the
		// staged response. The observation describes the origin, not this
		// publication: an over-budget reload must still let the next one confirm
		// the reset. A confirmed restart only clears its candidate once the
		// replacement actually commits; otherwise an over-budget confirmation
		// would discard the proof and the next reload would be treated as a
		// first observation again. The active generation and its segments stay
		// untouched until a confirmed replacement fits the budget.
		if !confirmedRestart {
			if resetCandidate.fetchSeq == 0 {
				delete(reg.resetCandidates, b.owner)
			} else {
				if reg.resetCandidates == nil {
					reg.resetCandidates = make(map[string]hlsResetCandidate, 4)
				}
				reg.resetCandidates[b.owner] = resetCandidate
			}
		}
		var err error
		generations, active, deadDetached, err = reg.reachableGenerationsLocked(b.owner, effectiveGen, staged)
		if err != nil {
			return err
		}
		_, reachable = generations[b.owner]
		if hlsGenerationKeyRefs(generations) > maxHLSKeySnapshotRefs {
			return ErrHLSProxyBudgetExceeded
		}
	}

	// Even an unrouted batch, a stale out-of-order reload, or an in-flight
	// request to a detached/rendition-report playlist must publish a complete
	// response without evicting newer active generations. Its own non-active
	// targets age out with ordinary LRU entries.
	protected := active
	if b.owner == "" || !reachable || stale {
		var extra int
		if b.owner != "" && !reachable && stale {
			// Prefer the effective (newer) generation's already-published URLs
			// over the stale response's own targets. The stale response is out
			// of order; its newer sibling must not lose its LL-HLS parts or
			// rotated segment URLs to it.
			extra = len(effectiveGen.segments) + len(effectiveGen.references) + 2
		} else {
			extra = len(b.entries) + 2
			if b.owner != "" && !reachable && !stale && b.window.skipped > 0 {
				extra += len(effectiveGen.segments)
			}
		}
		protected = make(map[string]struct{}, len(active)+extra)
		maps.Copy(protected, active)
		if reg.rootToken != "" {
			protected[reg.rootToken] = struct{}{}
		}
		if b.owner != "" {
			protected[b.owner] = struct{}{}
		}
		if b.owner != "" && !reachable && stale {
			reg.addGenerationDepsLocked(protected, effectiveGen)
		} else {
			for _, entry := range b.entries {
				protected[entry.token] = struct{}{}
			}
			if b.owner != "" && !reachable && !stale && b.window.skipped > 0 {
				reg.addSegmentDepsLocked(protected, effectiveGen.segments)
			}
		}
	}
	// Every target this response emits must survive its own Commit, including
	// entries that were already registered outside the protected graph. Charge
	// the union of the protected set and every staged token once, and trim with
	// that exact union, so publishing the response can never evict one of its
	// own capabilities. Otherwise the proxy would answer 200 with dead URLs.
	budget := make(map[string]struct{}, len(protected)+len(b.entries))
	maps.Copy(budget, protected)
	stagedSize := make(map[string]int, len(b.entries))
	for _, entry := range b.entries {
		budget[entry.token] = struct{}{}
		stagedSize[entry.token] = entry.size
	}
	required := len(budget)
	size := 0
	for token := range budget {
		if target, live := reg.targets[token]; live {
			size += len(target.url) + len(target.inherited.definitions)
		} else {
			size += stagedSize[token]
		}
	}
	// Reject the whole reload before publishing anything when the response's own
	// targets and the protected set cannot fit together.
	if required > maxHLSProxyTargets || size > maxHLSProxyRegistryBytes {
		return ErrHLSProxyBudgetExceeded
	}
	// The replacement fits and is about to publish, so a confirmed restart now
	// retires its candidate. Until here the candidate is kept so a confirmation
	// rejected over budget can be retried by a later reload that fits.
	if confirmedRestart {
		delete(reg.resetCandidates, b.owner)
	}
	// Detached generations whose dependencies aged out are dropped only once the
	// whole commit fits. An over-budget reload must leave every cache and
	// generation it inspected exactly as it found them.
	for _, token := range deadDetached {
		reg.deleteRecentGenerationLocked(token)
	}
	if reg.targets == nil {
		reg.targets = make(map[string]hlsProxyTarget, 16)
	}
	for _, entry := range b.entries {
		token := entry.token
		if target, live := reg.targets[token]; live {
			reg.recent.MoveToFront(target.recent)
		} else {
			reg.targets[token] = hlsProxyTarget{kind: entry.key.kind, url: entry.key.url, inherited: entry.inherited, recent: reg.recent.PushFront(token)}
			reg.totalBytes += entry.size
		}
	}
	if b.owner != "" && !reachable {
		if !stale {
			reg.refreshSegmentDepsLocked(effectiveGen.segments)
			for _, entry := range b.entries {
				reg.touchLocked(entry.token)
			}
		} else {
			// The stale response must not age the newer generation out of the
			// LRU. Refresh every still-live dependency, including the reference
			// entries (LL-HLS part URLs, keys, maps) that are not runs.
			reg.refreshSegmentDepsLocked(effectiveGen.segments)
			for _, ref := range effectiveGen.references {
				reg.touchLocked(ref.token)
			}
		}
	}
	if b.owner != "" {
		for tok, prevGen := range reg.generations {
			if _, stillReachable := generations[tok]; !stillReachable {
				if _, stillProtected := active[tok]; stillProtected {
					reg.putRecentGenerationLocked(tok, prevGen)
				}
			}
		}
		if reachable {
			reg.deleteRecentGenerationLocked(b.owner)
		} else {
			reg.putRecentGenerationLocked(b.owner, effectiveGen)
		}
	}
	for tok := range generations {
		// A generation promoted from the recent-detached cache into the root
		// reachable graph is now protected by `active`; its recent copy would
		// only double the run budget.
		reg.deleteRecentGenerationLocked(tok)
	}
	reg.generations = generations
	reg.protected = active
	reg.trimLocked(budget)
	reg.rebuildKeySnapshotsLocked()
	// Detached history is best-effort. Drop its oldest generations until the
	// key snapshots retained by the whole registry fit the budget; active
	// generations were already checked before anything was published.
	for reg.keyRefs > maxHLSKeySnapshotRefs {
		oldest := reg.recentGenOrder.Back()
		if oldest == nil {
			break
		}
		entry := oldest.Value.(hlsRecentGeneration)
		reg.recentGenRuns -= len(entry.gen.segments)
		reg.recentGenOrder.Remove(oldest)
		delete(reg.recentGens, entry.token)
		reg.rebuildKeySnapshotsLocked()
	}
	b.close()
	return nil
}

func (a *HLSProxyTargets) touchLocked(token string) {
	if target, live := a.targets[token]; live {
		a.recent.MoveToFront(target.recent)
	}
}

// hlsSegmentDeps walks each segment, map and distinct immutable key snapshot.
func hlsSegmentDeps(segments []hlsSegmentRun, visitedSnapshots map[*string]struct{}) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, seg := range segments {
			if !yield(seg.token) || seg.mapToken != "" && !yield(seg.mapToken) {
				return
			}
			for _, snapshot := range [2][]string{seg.mapKeyTokens, seg.keyTokens} {
				if !visitHLSKeySnapshot(visitedSnapshots, snapshot) {
					continue
				}
				for _, token := range snapshot {
					if !yield(token) {
						return
					}
				}
			}
		}
	}
}

func (a *HLSProxyTargets) refreshSegmentDepsLocked(segments []hlsSegmentRun) {
	visitedSnapshots := make(map[*string]struct{})
	for token := range hlsSegmentDeps(segments, visitedSnapshots) {
		a.touchLocked(token)
	}
}

func (a *HLSProxyTargets) addSegmentDepsLocked(protected map[string]struct{}, segments []hlsSegmentRun) {
	visitedSnapshots := make(map[*string]struct{})
	for token := range hlsSegmentDeps(segments, visitedSnapshots) {
		if _, live := a.targets[token]; live {
			protected[token] = struct{}{}
		}
	}
}

// addGenerationDepsLocked protects every still-live reference and segment
// dependency of a generation.
func (a *HLSProxyTargets) addGenerationDepsLocked(protected map[string]struct{}, generation hlsPlaylistGeneration) {
	for _, ref := range generation.references {
		if _, live := a.targets[ref.token]; live {
			protected[ref.token] = struct{}{}
		}
	}
	a.addSegmentDepsLocked(protected, generation.segments)
}

type hlsRecentGeneration struct {
	token string
	gen   hlsPlaylistGeneration
}

func (a *HLSProxyTargets) lookupPriorGenerationLocked(owner string) (hlsPlaylistGeneration, bool) {
	if gen, ok := a.generations[owner]; ok {
		return gen, true
	}
	if elem, ok := a.recentGens[owner]; ok {
		return elem.Value.(hlsRecentGeneration).gen, true
	}
	return hlsPlaylistGeneration{}, false
}

// hlsResetObservation reports whether a stale reload looks like a restarted
// timeline: either its whole window lies below the retained range, or it is a
// fixed-start EVENT playlist that regrew a shorter window from the same first
// media sequence.
func hlsResetObservation(prior, incoming hlsPlaylistGeneration) bool {
	if !prior.hasWindow || !incoming.hasWindow || !incoming.hasEnd {
		return false
	}
	if incoming.windowEnd < prior.windowStart {
		return true
	}
	return prior.hasEnd && incoming.windowStart == prior.windowStart && incoming.windowEnd < prior.windowEnd
}

// hlsResetTimelineChanged reports whether the incoming window serves a
// different segment identity than the retained generation at any media
// sequence the two windows share. A fixed-start EVENT playlist that regrew
// from the same first sequence may otherwise be indistinguishable from a
// shorter, stale copy of the retained window.
func hlsResetTimelineChanged(prior, incoming hlsPlaylistGeneration) bool {
	for i, j := 0, 0; i < len(incoming.segments) && j < len(prior.segments); {
		cur, old := incoming.segments[i], prior.segments[j]
		switch {
		case cur.last < old.first:
			i++
		case old.last < cur.first:
			j++
		case cur.token != old.token:
			return true
		case cur.last <= old.last:
			i++
		default:
			j++
		}
	}
	return false
}

// advanceHLSResetCandidate requires two full reloads ordered by fetch start.
// Both windows must lie below the retained timeline, but can have a gap when
// the origin advances between reloads. A confirmation must also move the live
// edge forward and, for a fixed-start EVENT playlist whose start sequence never
// changes, serve segment identities that differ from the retained generation;
// otherwise a reordered or shortened copy of the retained window could discard
// a live window the origin is still serving.
func advanceHLSResetCandidate(candidate hlsResetCandidate, prior, incoming hlsPlaylistGeneration) (hlsResetCandidate, bool) {
	if !hlsResetObservation(prior, incoming) ||
		incoming.fetchSeq <= prior.fetchSeq || incoming.fetchSeq <= candidate.fetchSeq {
		return candidate, false
	}
	if candidate.fetchSeq == 0 {
		return hlsResetCandidate{start: incoming.windowStart, end: incoming.windowEnd, fetchSeq: incoming.fetchSeq}, false
	}
	if incoming.windowEnd <= candidate.end {
		// The live edge moved backward: this is an out-of-order or stale
		// sibling, not confirmation of a new timeline.
		return candidate, false
	}
	if prior.hasEnd && incoming.windowStart == prior.windowStart && incoming.windowEnd < prior.windowEnd &&
		!hlsResetTimelineChanged(prior, incoming) {
		return candidate, false
	}
	return hlsResetCandidate{}, true
}

func (a *HLSProxyTargets) deleteRecentGenerationLocked(token string) {
	elem, ok := a.recentGens[token]
	if !ok {
		return
	}
	entry := elem.Value.(hlsRecentGeneration)
	a.recentGenRuns -= len(entry.gen.segments)
	a.recentGenOrder.Remove(elem)
	delete(a.recentGens, token)
}

func (a *HLSProxyTargets) putRecentGenerationLocked(token string, gen hlsPlaylistGeneration) {
	if len(gen.segments) > maxRecentDetachedRuns {
		a.deleteRecentGenerationLocked(token)
		return
	}
	if a.recentGens == nil {
		a.recentGens = make(map[string]*list.Element, maxRecentDetachedGenerations)
	}
	if elem, ok := a.recentGens[token]; ok {
		old := elem.Value.(hlsRecentGeneration)
		a.recentGenRuns -= len(old.gen.segments)
		elem.Value = hlsRecentGeneration{token: token, gen: gen}
		a.recentGenRuns += len(gen.segments)
		a.recentGenOrder.MoveToFront(elem)
	} else {
		elem := a.recentGenOrder.PushFront(hlsRecentGeneration{token: token, gen: gen})
		a.recentGens[token] = elem
		a.recentGenRuns += len(gen.segments)
	}
	for len(a.recentGens) > maxRecentDetachedGenerations || a.recentGenRuns > maxRecentDetachedRuns {
		oldest := a.recentGenOrder.Back()
		if oldest == nil {
			break
		}
		entry := oldest.Value.(hlsRecentGeneration)
		a.recentGenRuns -= len(entry.gen.segments)
		a.recentGenOrder.Remove(oldest)
		delete(a.recentGens, entry.token)
	}
}

// Map each input snapshot directly to its canonical slice. Looking up a
// content ID is only necessary the first time we see the input address.
func internHLSKeySnapshot(sets map[string][]string, canonical map[*string][]string, ids map[*string]string, tokens []string) []string {
	if len(tokens) == 0 {
		return nil
	}
	key := &tokens[0]
	if shared, ok := canonical[key]; ok {
		return shared
	}
	id, ok := ids[key]
	if !ok {
		id = strings.Join(tokens, "\x00")
	}
	shared, ok := sets[id]
	if !ok {
		shared = make([]string, len(tokens))
		copy(shared, tokens)
		sets[id] = shared
	}
	canonical[key] = shared
	return shared
}

func visitHLSKeySnapshot(visitedSnapshots map[*string]struct{}, snapshot []string) bool {
	if len(snapshot) == 0 {
		return false
	}
	key := &snapshot[0]
	if _, visited := visitedSnapshots[key]; visited {
		return false
	}
	visitedSnapshots[key] = struct{}{}
	return true
}

func equalHLSKeySnapshots(a, b []string) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0] || slices.Equal(a, b))
}

// hlsGenerationKeyRefs counts the distinct key-token references retained by a
// set of generations. Committed snapshots are interned by content, so every run
// sharing a key set shares one backing array and one address identity; counting
// addresses avoids re-joining every run's tokens under the registry mutex.
func hlsGenerationKeyRefs(generations map[string]hlsPlaylistGeneration) int {
	visitedSnapshots := make(map[*string]struct{}, 8)
	refs := 0
	for _, gen := range generations {
		for _, seg := range gen.segments {
			for _, snapshot := range [2][]string{seg.mapKeyTokens, seg.keyTokens} {
				if visitHLSKeySnapshot(visitedSnapshots, snapshot) {
					refs += len(snapshot)
				}
			}
		}
	}
	return refs
}

// rebuildKeySnapshotsLocked recomputes the registry-wide interner from every
// retained generation. Snapshots no committed generation references any more
// are released here, so replacing a window or dropping a detached generation
// cannot pin key sets that are no longer reachable. Address identities are
// rebuilt alongside so later passes never re-join a retained snapshot.
func (a *HLSProxyTargets) rebuildKeySnapshotsLocked() {
	sets := make(map[string][]string, 8)
	ids := make(map[*string]string, 8)
	visitedSnapshots := make(map[*string]struct{}, 8)
	refs := 0
	add := func(gen hlsPlaylistGeneration) {
		for _, seg := range gen.segments {
			for _, snapshot := range [2][]string{seg.mapKeyTokens, seg.keyTokens} {
				if !visitHLSKeySnapshot(visitedSnapshots, snapshot) {
					continue
				}
				key := &snapshot[0]
				id, interned := a.keySetIDs[key]
				if !interned {
					id = strings.Join(snapshot, "\x00")
				}
				if _, exists := sets[id]; exists {
					// A separately allocated snapshot with identical content is
					// accounted once; commits intern equal sets to one slice.
					ids[key] = id
					continue
				}
				sets[id] = snapshot
				ids[key] = id
				refs += len(snapshot)
			}
		}
	}
	for _, gen := range a.generations {
		add(gen)
	}
	for elem := a.recentGenOrder.Front(); elem != nil; elem = elem.Next() {
		add(elem.Value.(hlsRecentGeneration).gen)
	}
	a.keySets = sets
	a.keySetIDs = ids
	a.keyRefs = refs
}

// generationDepsLiveLocked reports whether every URL generation published is
// still available: either registered in the live target map or staged by the
// batch that is committing right now.
func (a *HLSProxyTargets) generationDepsLiveLocked(gen hlsPlaylistGeneration, staged map[string]struct{}, snapshotLive map[*string]bool) bool {
	live := func(token string) bool {
		if token == "" {
			return true
		}
		if _, ok := a.targets[token]; ok {
			return true
		}
		_, ok := staged[token]
		return ok
	}
	for _, ref := range gen.references {
		if !live(ref.token) {
			return false
		}
	}
	for _, seg := range gen.segments {
		if !live(seg.token) || !live(seg.mapToken) {
			return false
		}
		for _, snapshot := range [2][]string{seg.mapKeyTokens, seg.keyTokens} {
			if len(snapshot) == 0 {
				continue
			}
			key := &snapshot[0]
			allLive, checked := snapshotLive[key]
			if !checked {
				allLive = true
				for _, token := range snapshot {
					if !live(token) {
						allLive = false
						break
					}
				}
				snapshotLive[key] = allLive
			}
			if !allLive {
				return false
			}
		}
	}
	return true
}

type hlsPlaylistGeneration struct {
	references []hlsGenerationReference
	segments   []hlsSegmentRun
	hasWindow  bool
	// hasFirstExplicit/firstExplicit delimit the complete skipped interval of a
	// delta reload: [windowStart, firstExplicit) is the range the playlist
	// declares as omitted, so an older full reload may fill any uncovered
	// sub-range inside it without disturbing the newer explicit runs.
	hasFirstExplicit bool
	firstExplicit    uint64
	windowStart      uint64
	hasEnd           bool
	windowEnd        uint64 // Inclusive highest media sequence when hasEnd is true.
	trailingParts    int
	fetchSeq         uint64
	// Reloads started before the confirmed reset belong to the old timeline,
	// even if their media sequence is higher than the current window's.
	timelineFloorFetchSeq uint64
}

type hlsGenerationReference struct {
	token  string
	follow bool
}

// Runs keep consecutive byterange segments that use the same URL, init map,
// and active encryption keys compact.
type hlsSegmentRun struct {
	first, last uint64 // Inclusive media sequence numbers in a committed generation.
	token       string
	mapToken    string
	// mapKeyTokens is the key set that was active when mapToken was declared.
	// RFC 8216bis §4.4.4.4 decrypts an EXT-X-MAP with those keys, which may be
	// older than the keys of the segment that follows it.
	mapKeyTokens []string
	keyTokens    []string // Sorted unique active EXT-X-KEY tokens for this run.
}

type hlsMediaWindow struct {
	sequence          uint64
	hasSequence       bool
	skipped           uint64
	invalid           bool
	trailingParts     int
	segments          []hlsSegmentRun // Relative to the first explicitly listed segment.
	activeMap         string
	activeMapKeys     []string
	activeKeys        map[string]string
	pendingKeyFormat  string
	cachedKeyTokens   []string
	keyTokensValid    bool
	keyBudgetExceeded bool
	// keySets interns immutable key-token snapshots so repeated key sets share
	// one allocation, and keyRefs bounds the total snapshot storage retained by
	// this window. keySetIDs keys those snapshots by address so the commit pass
	// can dedupe them without joining their tokens again.
	keySets   map[string][]string
	keySetIDs map[*string]string
	keyRefs   int
}

func (w *hlsMediaWindow) setActiveMap(token string) {
	w.activeMap = token
	if token == "" {
		w.activeMapKeys = nil
	}
}

// beginActiveMap starts a new EXT-X-MAP declaration and snapshots the keys that
// are active now. RFC 8216bis §4.4.4.4 decrypts the map with those keys, which
// may stay older than the keys later media segments rotate to.
func (w *hlsMediaWindow) beginActiveMap() bool {
	w.activeMap = ""
	w.activeMapKeys = w.currentKeyTokens()
	return !w.keyBudgetExceeded
}

func (w *hlsMediaWindow) clearActiveKeys() {
	clear(w.activeKeys)
	w.pendingKeyFormat = ""
	w.cachedKeyTokens = nil
	w.keyTokensValid = true
}

func (w *hlsMediaWindow) beginActiveKey(format string) {
	if format == "" {
		format = "identity"
	}
	w.pendingKeyFormat = format
	if _, existed := w.activeKeys[format]; existed {
		delete(w.activeKeys, format)
		w.keyTokensValid = false
	}
}

func (w *hlsMediaWindow) setActiveKey(token string) {
	format := w.pendingKeyFormat
	if format == "" {
		format = "identity"
	}
	if w.activeKeys == nil {
		w.activeKeys = make(map[string]string, 2)
	}
	if w.activeKeys[format] != token {
		w.activeKeys[format] = token
		w.keyTokensValid = false
	}
}

func (w *hlsMediaWindow) currentKeyTokens() []string {
	if w.keyBudgetExceeded {
		return nil
	}
	if !w.keyTokensValid {
		switch {
		case len(w.activeKeys) == 0:
			w.cachedKeyTokens = nil
		case len(w.activeKeys) > maxHLSKeySnapshotRefs:
			// Bound the temporary sort buffer by the same limit as a snapshot.
			w.keyBudgetExceeded = true
			w.cachedKeyTokens = nil
		default:
			tokens := make([]string, 0, len(w.activeKeys))
			for _, tok := range w.activeKeys {
				if tok != "" {
					tokens = append(tokens, tok)
				}
			}
			slices.Sort(tokens)
			tokens = slices.Compact(tokens)
			if len(tokens) == 0 {
				tokens = nil
			} else {
				// Intern snapshots by content so a playlist that repeatedly
				// rotates between the same key sets shares one immutable slice.
				id := strings.Join(tokens, "\x00")
				if shared, ok := w.keySets[id]; ok {
					tokens = shared
				} else {
					if w.keyRefs+len(tokens) > maxHLSKeySnapshotRefs {
						w.keyBudgetExceeded = true
						w.cachedKeyTokens = nil
						return nil
					}
					// Copy into an exact-size slice. slices.Clip only rewrites
					// the slice header: the backing array sized for every active
					// format would stay reachable, and a two-token snapshot could
					// pin storage allocated for thousands of formats while
					// keyRefs charges only the two retained tokens.
					exact := make([]string, len(tokens))
					copy(exact, tokens)
					tokens = exact
					if w.keySets == nil {
						w.keySets = make(map[string][]string, 4)
					}
					w.keySets[id] = tokens
					w.keyRefs += len(tokens)
				}
				if w.keySetIDs == nil {
					w.keySetIDs = make(map[*string]string, 4)
				}
				w.keySetIDs[&tokens[0]] = id
			}
			w.cachedKeyTokens = tokens
		}
		w.keyTokensValid = true
	}
	return w.cachedKeyTokens
}

// addSegment appends a full segment reference to the window. It reports false
// once the run budget is reached: alternating URLs repeat the same few targets,
// so the unique-target budget alone cannot bound a staged response's runs.
func (w *hlsMediaWindow) addSegment(token string) bool {
	w.trailingParts = 0
	keys := w.currentKeyTokens()
	if w.keyBudgetExceeded {
		return false
	}
	var mapKeys []string
	if w.activeMap != "" {
		mapKeys = w.activeMapKeys
	}
	var first uint64
	if n := len(w.segments); n > 0 {
		last := &w.segments[n-1]
		if last.token == token && last.mapToken == w.activeMap &&
			equalHLSKeySnapshots(last.mapKeyTokens, mapKeys) && equalHLSKeySnapshots(last.keyTokens, keys) {
			last.last++
			return true
		}
		first = last.last + 1
	}
	if len(w.segments) >= maxHLSMediaWindowRuns {
		return false
	}
	w.segments = append(w.segments, hlsSegmentRun{
		first:        first,
		last:         first,
		token:        token,
		mapToken:     w.activeMap,
		mapKeyTokens: mapKeys,
		keyTokens:    keys,
	})
	return true
}

func (w *hlsMediaWindow) merge(prior []hlsSegmentRun) ([]hlsSegmentRun, bool) {
	if w.invalid || w.skipped > math.MaxUint64-w.sequence {
		return nil, false
	}
	start := w.sequence + w.skipped
	if n := len(w.segments); n > 0 && w.segments[n-1].last > math.MaxUint64-start {
		return nil, false
	}
	var segments []hlsSegmentRun
	if w.skipped > 0 {
		// Only the omitted interval survives from the previous window. Keep
		// absolute sequence numbers even if the prior window covers part of it.
		for _, run := range prior {
			if run.last < w.sequence || run.first >= start {
				continue
			}
			run.first = max(run.first, w.sequence)
			run.last = min(run.last, start-1)
			segments = append(segments, run)
		}
	}
	segments = slices.Grow(segments, len(w.segments))
	for _, run := range w.segments {
		run.first += start
		run.last += start
		if n := len(segments); n > 0 {
			tail := &segments[n-1]
			if tail.token == run.token && tail.mapToken == run.mapToken &&
				equalHLSKeySnapshots(tail.mapKeyTokens, run.mapKeyTokens) &&
				equalHLSKeySnapshots(tail.keyTokens, run.keyTokens) && run.first > 0 && tail.last == run.first-1 {
				tail.last = run.last
				continue
			}
		}
		segments = append(segments, run)
	}
	return segments, true
}

func (b *HLSProxyBatch) generation(prior hlsPlaylistGeneration) hlsPlaylistGeneration {
	segments, tracked := b.window.merge(prior.segments)
	var references []hlsGenerationReference
	for _, entry := range b.entries {
		if !entry.fullSegment || !tracked {
			references = append(references, hlsGenerationReference{token: entry.token, follow: entry.follow})
		}
	}
	var hasWindow, hasEnd bool
	var windowStart, windowEnd uint64
	var hasFirstExplicit bool
	var firstExplicit uint64
	if tracked && (b.window.hasSequence || b.window.skipped > 0 || len(b.window.segments) > 0 || b.window.trailingParts > 0) {
		hasWindow = true
		windowStart = b.window.sequence
		start := b.window.sequence + b.window.skipped
		hasFirstExplicit = true
		firstExplicit = start
		if n := len(b.window.segments); n > 0 {
			hasEnd = true
			windowEnd = start + b.window.segments[n-1].last
		} else if b.window.skipped > 0 {
			hasEnd = true
			windowEnd = start - 1
		}
	}
	return hlsPlaylistGeneration{
		references:       references,
		segments:         segments,
		hasWindow:        hasWindow,
		hasFirstExplicit: hasFirstExplicit,
		firstExplicit:    firstExplicit,
		windowStart:      windowStart,
		hasEnd:           hasEnd,
		windowEnd:        windowEnd,
		trailingParts:    b.window.trailingParts,
		fetchSeq:         b.fetchSeq,
	}
}

func compareHLSMediaWindow(a, b hlsPlaylistGeneration) int {
	switch {
	case a.hasEnd && b.hasEnd:
		if a.windowEnd < b.windowEnd {
			return -1
		}
		if a.windowEnd > b.windowEnd {
			return 1
		}
	case !a.hasEnd && !b.hasEnd:
		// Both have no segments yet; compare windowStart below.
	case a.hasEnd:
		// a's next MSN is a.windowEnd+1; b's next MSN is b.windowStart.
		if a.windowEnd >= b.windowStart {
			return 1
		}
		if a.windowEnd+1 < b.windowStart {
			return -1
		}
	default:
		// b has end, a does not.
		return -compareHLSMediaWindow(b, a)
	}
	// At the same ending media sequence, trailing LL-HLS part progress is the
	// media progress that matters: a reload whose window merely starts later
	// must not discard parts the other response already published. Compare part
	// progress before the window start.
	if a.trailingParts < b.trailingParts {
		return -1
	}
	if a.trailingParts > b.trailingParts {
		return 1
	}
	if a.windowStart < b.windowStart {
		return -1
	}
	if a.windowStart > b.windowStart {
		return 1
	}
	return 0
}

func isStaleHLSGeneration(prior, incoming hlsPlaylistGeneration) bool {
	if incoming.fetchSeq > 0 && incoming.fetchSeq < prior.timelineFloorFetchSeq {
		return true
	}
	if prior.hasWindow && incoming.hasWindow {
		if cmp := compareHLSMediaWindow(incoming, prior); cmp != 0 {
			return cmp < 0
		}
	}
	return incoming.fetchSeq > 0 && prior.fetchSeq > 0 && incoming.fetchSeq < prior.fetchSeq
}

// backfillHLSSkippedSegments fills uncovered media-sequence ranges from a
// delayed full reload. A delta reload declares [windowStart, firstExplicit) as
// skipped and retains whatever the prior window supplied there. When an older
// full reload arrives late, every sub-range of that interval the newer
// generation still lacks — including interior gaps after its first retained run
// — is filled from it, while newer explicit runs stay intact.
func backfillHLSSkippedSegments(prior, older hlsPlaylistGeneration) hlsPlaylistGeneration {
	backfilled, _ := backfillHLSSkippedSegmentsScanned(prior, older)
	return backfilled
}

// backfillHLSSkippedSegmentsScanned also reports how many older runs the walk
// inspected, so tests can assert the scan stays linear in the two windows
// instead of rescanning every older run for every interior gap.
//
// Both run lists are sorted, and the gaps are emitted in increasing sequence
// order, so one monotonic cursor over older.segments is enough: a run is only
// revisited while it keeps overlapping the (disjoint, increasing) gaps it is
// clipped into, which is exactly the output it produces.
func backfillHLSSkippedSegmentsScanned(prior, older hlsPlaylistGeneration) (hlsPlaylistGeneration, int) {
	if !prior.hasWindow || !older.hasWindow || len(older.segments) == 0 {
		return prior, 0
	}
	backfillEnd := prior.windowStart
	if prior.hasFirstExplicit {
		backfillEnd = prior.firstExplicit
	} else if len(prior.segments) > 0 {
		// Generations built before the explicit marker can only prove a leading
		// gap before their first retained run.
		backfillEnd = prior.segments[0].first
	}
	if backfillEnd <= prior.windowStart {
		return prior, 0
	}
	var filled []hlsSegmentRun
	visits := 0
	cursor := 0
	appendGap := func(lo, hi uint64) bool {
		if lo > hi {
			return true
		}
		for cursor < len(older.segments) && older.segments[cursor].last < lo {
			cursor++
			visits++
		}
		for i := cursor; i < len(older.segments) && older.segments[i].first <= hi; i++ {
			visits++
			// The merged window may hold at most as many runs as the reachable
			// graph accepts. Enforce that budget while constructing instead of
			// allocating and sorting an oversized merge only to reject it.
			if len(prior.segments)+len(filled) >= maxBackfillRuns {
				return false
			}
			filledRun := older.segments[i]
			filledRun.first = max(filledRun.first, lo)
			filledRun.last = min(filledRun.last, hi)
			filled = append(filled, filledRun)
		}
		return true
	}
	next := prior.windowStart
	for _, run := range prior.segments {
		if run.first >= backfillEnd {
			break
		}
		if run.last < next {
			continue
		}
		if run.first > next {
			if !appendGap(next, min(run.first-1, backfillEnd-1)) {
				return prior, visits
			}
		}
		if run.last+1 > next {
			next = run.last + 1
		}
		if next >= backfillEnd {
			break
		}
	}
	if next < backfillEnd {
		if !appendGap(next, backfillEnd-1) {
			return prior, visits
		}
	}
	if len(filled) == 0 {
		return prior, visits
	}
	combined := make([]hlsSegmentRun, 0, len(filled)+len(prior.segments))
	combined = append(combined, filled...)
	combined = append(combined, prior.segments...)
	slices.SortStableFunc(combined, func(a, b hlsSegmentRun) int {
		switch {
		case a.first < b.first:
			return -1
		case a.first > b.first:
			return 1
		}
		return 0
	})
	merged := make([]hlsSegmentRun, 0, len(combined))
	for _, run := range combined {
		if n := len(merged); n > 0 {
			tail := &merged[n-1]
			if tail.token == run.token && tail.mapToken == run.mapToken &&
				equalHLSKeySnapshots(tail.mapKeyTokens, run.mapKeyTokens) &&
				equalHLSKeySnapshots(tail.keyTokens, run.keyTokens) && run.first > 0 && tail.last == run.first-1 {
				tail.last = run.last
				continue
			}
		}
		merged = append(merged, run)
	}
	prior.segments = merged
	return prior, visits
}

// reachableGenerationsLocked follows declared child playlists from the root.
// Rendition reports protect their own URL but do not extend the playlist graph.
// staged holds the tokens the committing batch is about to publish, so a
// detached generation whose URLs are no longer live but are staged again can
// still be promoted. deadDetached lists detached generations that outlived
// their segments; the caller deletes them only after every budget check passes,
// so a rejected commit leaves the cache untouched.
func (a *HLSProxyTargets) reachableGenerationsLocked(owner string, generation hlsPlaylistGeneration, staged map[string]struct{}) (map[string]hlsPlaylistGeneration, map[string]struct{}, []string, error) {
	generations := make(map[string]hlsPlaylistGeneration, len(a.generations)+1)
	protected := make(map[string]struct{}, len(a.protected))
	var deadDetached []string
	if a.rootToken == "" {
		return generations, protected, deadDetached, nil
	}
	pending := []string{a.rootToken}
	protected[a.rootToken] = struct{}{}
	memberships, runs := 0, 0
	visitedSnapshots := make(map[*string]struct{})
	snapshotLive := make(map[*string]bool)
	for len(pending) != 0 {
		token := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if _, visited := generations[token]; visited {
			continue
		}
		children, published := a.generations[token]
		if token == owner {
			children, published = generation, true
		}
		if !published {
			// A rendition that was only reachable through EXT-X-RENDITION-REPORT
			// keeps its latest generation in the detached cache. When the root
			// now declares it as a regular variant, promote that generation so
			// the URLs it already published are protected immediately.
			if elem, cached := a.recentGens[token]; cached {
				candidate := elem.Value.(hlsRecentGeneration).gen
				if a.generationDepsLiveLocked(candidate, staged, snapshotLive) {
					children, published = candidate, true
				} else {
					// The detached cache outlived its segments, keys or maps.
					// Promoting it would protect tokens the registry can no
					// longer serve, and could reject a master refresh over dead
					// URLs. Delete it after the commit's budget checks pass.
					deadDetached = append(deadDetached, token)
				}
			}
		}
		if !published {
			continue
		}
		generations[token] = children
		memberships += len(children.references)
		runs += len(children.segments)
		if memberships > 2*maxHLSProxyTargets || runs > 2*maxHLSProxyTargets {
			return nil, nil, nil, ErrHLSProxyBudgetExceeded
		}
		for _, child := range children.references {
			protected[child.token] = struct{}{}
			if child.follow {
				pending = append(pending, child.token)
			}
		}
		for token := range hlsSegmentDeps(children.segments, visitedSnapshots) {
			protected[token] = struct{}{}
		}
	}
	return generations, protected, deadDetached, nil
}

func (a *HLSProxyTargets) trimLocked(protected map[string]struct{}) {
	for oldest := a.recent.Back(); oldest != nil &&
		(len(a.targets) > maxHLSProxyTargets || (a.totalBytes > maxHLSProxyRegistryBytes && len(a.targets) > 1)); {
		prev := oldest.Prev()
		token := oldest.Value.(string)
		if _, keep := protected[token]; !keep && token != a.rootToken {
			a.evictLocked(oldest)
		}
		oldest = prev
	}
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
// discard whatever policy it implements. Protocol handlers registered through
// Transport.RegisterProtocol are carried onto the widened clone by
// CloneHTTPTransport, because a plain Transport.Clone would silently drop them
// and change which RoundTripper answers a blocking reload request. Wrapper
// fields other than the wrapped transport are carried over unchanged, so a
// custom retry backoff or sleep hook keeps working. It reports false when
// nothing needed widening or when an opaque wrapper hides the connection setup,
// and the transport is then reused as it is.
func widenHLSResponseHeaderTimeout(transport http.RoundTripper, minimum time.Duration) (http.RoundTripper, bool) {
	// widen clones one layer, recursing into the transports it wraps. A layer
	// whose effective ResponseHeaderTimeout is already wide enough (or unset,
	// meaning no timeout at all) is returned untouched.
	var widen func(rt http.RoundTripper, depth int) (http.RoundTripper, bool)
	widen = func(rt http.RoundTripper, depth int) (http.RoundTripper, bool) {
		if depth > 16 {
			return rt, false
		}
		switch layer := rt.(type) {
		case *http.Transport:
			if layer == nil || layer.ResponseHeaderTimeout <= 0 || layer.ResponseHeaderTimeout >= minimum {
				return rt, false
			}
			clone := CloneHTTPTransport(layer)
			clone.ResponseHeaderTimeout = minimum
			return clone, true
		case *retryingRoundTripper:
			if layer == nil {
				return rt, false
			}
			base, changed := widen(layer.Unwrap(), depth+1)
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
			direct, directChanged := widen(layer.direct, depth+1)
			proxied, proxiedChanged := widen(layer.proxied, depth+1)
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
				policy:        layer.policy,
				direct:        direct,
				proxied:       proxied,
				altProto:      layer.altProto,
				externalHTTP2: layer.externalHTTP2,
				closers:       closers,
			}, true
		case TransportWrapper:
			base := layer.Unwrap()
			if base == nil {
				base = http.DefaultTransport
			}
			inner, changed := widen(base, depth+1)
			if !changed {
				return rt, false
			}
			return layer.CloneWithBase(inner), true
		default:
			// A foreign RoundTripper (a test double, a tracing wrapper, another
			// package's guard) cannot be rebuilt without losing its behaviour, and
			// its inner transport is not reachable from here.
			return rt, false
		}
	}
	return widen(transport, 0)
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
	text = normalizeHLSLineBreaks(text)
	// A NUL, VT or FF is never part of a valid manifest, but several parsers end an
	// attribute list on one, so they would read an attribute this package never saw.
	if hlsForbiddenSeparator(text) {
		return "", HLSVariables{}, ErrHLSDisallowedURI
	}
	return expandNormalizedHLSPlaylist(text, baseURL, inherited, maxBytes)
}

func expandNormalizedHLSPlaylist(text string, baseURL *url.URL, inherited HLSVariables, maxBytes int) (string, HLSVariables, error) {
	if len(text) > maxBytes {
		return "", HLSVariables{}, ErrHLSPlaylistTooLarge
	}
	if !strings.Contains(text, hlsDefineTag) && !(strings.Contains(text, "{$") && strings.Contains(text, "IV")) {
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
		// Clone retained names, values, and origins so inherited variable
		// snapshots never pin the full source manifest buffer in memory.
		name = strings.Clone(name)
		value = strings.Clone(value)
		values[name] = value
		if secret {
			queryOrigins = ensureHLSOriginMap(queryOrigins)
			queryOrigins[name] = strings.Clone(secretOrigin)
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

	// Count the expanded bytes before allocating. Count every replacement in
	// order, preserving the budget check even when a later value is shorter.
	expand := func(raw, targetOrigin string) (string, error) {
		outLen := len(raw)
		changed := false
		for start, end := range hlsVariableRefs(raw) {
			name := raw[start+2 : end-1]
			if val, ok := values[name]; ok && hlsValueScopedTo(queryOrigins, name, targetOrigin) {
				changed = true
				outLen += len(val) - (end - start)
				if usedBytes+outLen > maxBytes {
					return "", ErrHLSPlaylistTooLarge
				}
			}
		}
		if err := account(outLen); err != nil {
			return "", err
		}
		if !changed {
			return raw, nil
		}
		var b strings.Builder
		b.Grow(outLen)
		last := 0
		for start, end := range hlsVariableRefs(raw) {
			name := raw[start+2 : end-1]
			if val, ok := values[name]; ok && hlsValueScopedTo(queryOrigins, name, targetOrigin) {
				b.WriteString(raw[last:start])
				b.WriteString(val)
				last = end
			}
		}
		b.WriteString(raw[last:])
		return b.String(), nil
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
		beforeURI := usedBytes
		staticExpanded, err := expand(raw, "")
		if err != nil {
			return "", err
		}
		if !hasHLSVariableRef(staticExpanded) {
			return staticExpanded, nil
		}
		origin := hlsReferenceOrigin(baseURL, staticExpanded)
		if hlsUnscopedQuerySecret(queryOrigins, staticExpanded, origin) {
			// The static expansion itself smuggled a credential reference into a
			// scope it does not belong to. Drop the reference.
			return "", nil
		}
		// Bound both passes, charging the larger result once for this URI.
		// Even a dropped reference consumes expansion work.
		staticBytes := usedBytes
		usedBytes = beforeURI
		finalExpanded, err := expand(staticExpanded, origin)
		usedBytes = max(usedBytes, staticBytes)
		if err != nil {
			return "", err
		}
		// A credential may not move the target: if substituting it changed the origin
		// (for example "ok.example/{$secret}" with a value of "//evil.example/x"),
		// the reference is dropped rather than handed to the player.
		if hlsReferenceOrigin(baseURL, finalExpanded) != origin {
			return "", nil
		}
		if hlsUnscopedQuerySecret(queryOrigins, finalExpanded, origin) {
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
			typedIV := tag == "#EXT-X-KEY" || tag == "#EXT-X-SESSION-KEY"
			expAttrs, err := rewriteHLSAttributesErr(attrs, typedIV, func(name, value string) (string, error) {
				if typedIV && name == "IV" && strings.Contains(value, "{$") {
					// IV is printed in the manifest, unlike variables resolved
					// inside proxied URIs. Only the dedicated iv query parameter
					// is public in this context.
					for start, end := range hlsVariableRefs(value) {
						variable := value[start+2 : end-1]
						if _, fromQuery := queryOrigins[variable]; fromQuery && variable != "iv" {
							return "", errHLSInvalidIV
						}
					}
					resolved, err := expand(value, queryOrigin)
					if err != nil {
						return "", err
					}
					digits := strings.TrimPrefix(strings.TrimPrefix(resolved, "0x"), "0X")
					if len(digits) == len(resolved) || len(digits) == 0 || len(digits) > 32 ||
						strings.IndexFunc(digits, func(c rune) bool {
							return !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F')
						}) >= 0 {
						return "", errHLSInvalidIV
					}
					return resolved, nil
				}
				if hlsURIAttribute(name) {
					return expandURI(value)
				}
				return expand(value, "")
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
	for start, end := range hlsVariableRefs(raw) {
		name := raw[start+2 : end-1]
		if _, secret := queryOrigins[name]; secret && !hlsValueScopedTo(queryOrigins, name, targetOrigin) {
			return true
		}
	}
	return false
}

func rewriteHLSAttributesErr(attrs string, typedIV bool, rewrite func(name, value string) (string, error), account func(int) error) (string, error) {
	pattern := hlsQuotedAttribute
	if typedIV {
		pattern = hlsQuotedOrIVAttribute
	}
	matches := pattern.FindAllStringSubmatchIndex(attrs, -1)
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
		if typedIV && strings.TrimSpace(name) == "IV" {
			eq := strings.IndexByte(attr, '=')
			value := strings.TrimSpace(attr[eq+1:])
			if strings.Contains(value, "{$") {
				if quote >= 0 {
					return "", errHLSInvalidIV
				}
				if err := account(eq + 1); err != nil {
					return "", err
				}
				resolved, err := rewrite("IV", value)
				if err != nil {
					return "", err
				}
				b.WriteString(attr[:eq+1])
				b.WriteString(resolved)
			} else {
				if err := account(len(attr)); err != nil {
					return "", err
				}
				b.WriteString(attr)
			}
			last = m[1]
			continue
		}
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
	var b strings.Builder
	matchedEnd, writtenEnd := 0, 0
	isNameByte := func(c byte) bool {
		return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-'
	}
	skipSpace := func(i int) int {
		for i < len(attrs) && (attrs[i] == ' ' || attrs[i] == '\t') {
			i++
		}
		return i
	}
	for anchor := 0; anchor < len(attrs); {
		// The regex grammar anchors at the start or consumes a non-name
		// separator. Search from the end of each match, including its quote.
		nameStart := anchor
		if anchor != 0 || !isNameByte(attrs[anchor]) {
			if isNameByte(attrs[anchor]) || attrs[anchor] == '_' {
				anchor++
				continue
			}
			nameStart++
		}
		nameEnd := nameStart
		for nameEnd < len(attrs) && isNameByte(attrs[nameEnd]) {
			nameEnd++
		}
		if nameEnd == nameStart {
			anchor++
			continue
		}
		eq := skipSpace(nameEnd)
		if eq == len(attrs) || attrs[eq] != '=' {
			anchor = max(anchor+1, nameEnd)
			continue
		}
		open := skipSpace(eq + 1)
		if open == len(attrs) || attrs[open] != '"' {
			anchor = max(anchor+1, nameEnd)
			continue
		}
		valueStart := open + 1
		quote := strings.IndexByte(attrs[valueStart:], '"')
		if quote < 0 {
			break
		}
		valueEnd := valueStart + quote
		if (nameStart != anchor && !hlsIsNameSeparator(attrs, anchor)) ||
			(anchor > matchedEnd && hasHLSUnquotedURI(attrs[matchedEnd:anchor])) {
			return "", ErrHLSDisallowedURI
		}
		val := attrs[valueStart:valueEnd]
		if val != "" && hlsURIAttribute(attrs[nameStart:nameEnd]) {
			rewritten, err := rewrite(val)
			if err != nil {
				return "", err
			}
			if rewritten != val {
				if writtenEnd == 0 {
					b.Grow(len(attrs))
				}
				b.WriteString(attrs[writtenEnd:valueStart])
				b.WriteString(rewritten)
				writtenEnd = valueEnd
			}
		}
		matchedEnd = valueEnd + 1
		anchor = matchedEnd
	}
	if hasHLSUnquotedURI(attrs[matchedEnd:]) || (matchedEnd == 0 && hlsForbiddenSeparator(attrs)) {
		return "", ErrHLSDisallowedURI
	}
	if writtenEnd == 0 {
		return attrs, nil
	}
	b.WriteString(attrs[writtenEnd:])
	return b.String(), nil
}

func resolveHLSHTTPReference(baseURL *url.URL, raw string) (*url.URL, bool) {
	if strings.ContainsRune(raw, '\\') {
		return nil, false
	}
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
	return rewriteProxyHLSPlaylist(text, baseURL, inherited, maxBytes, nil, func(absURL, ext string, vars HLSVariables, _ hlsResourceType, _ hlsReferenceRole) (string, error) {
		return proxyURI(absURL, ext, vars)
	})
}

func rewriteProxyHLSPlaylist(text string, baseURL *url.URL, inherited HLSVariables, maxBytes int, window *hlsMediaWindow, proxyURI func(absURL, ext string, vars HLSVariables, kind hlsResourceType, role hlsReferenceRole) (string, error)) (string, error) {
	if maxBytes <= 0 {
		maxBytes = MaxExpandedHLSPlaylistBytes
	}
	// Same line-break normalization and control-byte guard as the expander: normalize once
	// here and hand the already-normalized text to expandNormalizedHLSPlaylist.
	text = normalizeHLSLineBreaks(text)
	if hlsForbiddenSeparator(text) {
		return "", ErrHLSDisallowedURI
	}
	resolvedBytes := 0
	rewrite := func(raw string, kind hlsResourceType, role hlsReferenceRole, defaultExt string, vars HLSVariables) (string, error) {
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
		if kind == hlsResourcePlaylist {
			ext = ".m3u8"
		} else if ext == ".m3u8" {
			ext = defaultExt
		}
		return proxyURI(abs, ext, vars, kind, role)
	}

	expanded, variables, err := expandNormalizedHLSPlaylist(text, baseURL, inherited, maxBytes)
	if err != nil {
		return "", err
	}
	segmentExt := ".ts"
	// Only definitions safe for any origin can be forwarded.
	var downstreamDefinitions string
	staticDefinitions := strings.TrimSuffix(variables.staticDefinitions, "\n")
	for line := range strings.SplitSeq(expanded, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#EXT-X-MAP:") {
			segmentExt = ".m4s"
		}
		if downstreamDefinitions == "" && staticDefinitions != "" &&
			!strings.HasPrefix(line, hlsDefineTag) && hasHLSVariableRef(line) {
			downstreamDefinitions = staticDefinitions
		}
		if segmentExt == ".m4s" && (staticDefinitions == "" || downstreamDefinitions != "") {
			break
		}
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
	firstLine := true
	for line := range strings.SplitSeq(expanded, "\n") {
		line = strings.TrimSpace(line)
		if !firstLine {
			if out.Len()+1 > maxBytes {
				return "", ErrHLSPlaylistTooLarge
			}
			out.WriteByte('\n')
		}
		firstLine = false
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "#") {
			var vars HLSVariables
			kind := hlsResourceSegment
			role := hlsReferenceFullSegment
			if nextIsVariant {
				kind = hlsResourcePlaylist
				role = hlsReferenceRegular
				// Only static definitions (and same-origin credentials, see
				// inheritForOrigin) may be carried into the child playlist.
				vars = inheritForOrigin(baseURL, line, variables)
			}
			rewritten, err := rewrite(line, kind, role, segmentExt, vars)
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
		if tag == "#EXT-X-STREAM-INF" || (tag == "#EXT-X-I-FRAME-STREAM-INF" && findHLSAttr(rawAttrs, "URI") == "") {
			nextIsVariant = true
		}
		if ok && strings.HasPrefix(tag, "#EXT") && tag != "#EXTINF" {
			var vars HLSVariables
			kind := hlsResourceOther
			role := hlsReferenceRegular
			defaultExt := ".ts"
			switch tag {
			case "#EXT-X-MEDIA-SEQUENCE", "#EXT-X-SKIP":
				if window != nil {
					raw := strings.TrimSpace(rawAttrs)
					field := &window.sequence
					if tag == "#EXT-X-SKIP" {
						raw = findHLSAttr(raw, "SKIPPED-SEGMENTS")
						field = &window.skipped
					} else {
						window.hasSequence = true
					}
					value, err := strconv.ParseUint(raw, 10, 64)
					window.invalid = window.invalid || err != nil
					*field = value
				}
			case "#EXT-X-MEDIA", "#EXT-X-I-FRAME-STREAM-INF", "#EXT-X-IMAGE-STREAM-INF":
				vars = variables
				if uri := findHLSAttr(rawAttrs, "URI"); uri != "" {
					vars = inheritForOrigin(baseURL, uri, variables)
				}
				kind = hlsResourcePlaylist
			case "#EXT-X-RENDITION-REPORT":
				role = hlsReferenceRenditionReport
				vars = inherited
				if uri := findHLSAttr(rawAttrs, "URI"); uri != "" {
					vars = inheritForOrigin(baseURL, uri, inherited)
				}
				kind = hlsResourcePlaylist
			case "#EXT-X-KEY":
				kind = hlsResourceKey
				if strings.EqualFold(findHLSAttr(rawAttrs, "METHOD"), "NONE") {
					if window != nil {
						window.clearActiveKeys()
					}
				} else {
					role = hlsReferenceActiveKey
					if window != nil {
						window.beginActiveKey(findHLSAttr(rawAttrs, "KEYFORMAT"))
					}
				}
			case "#EXT-X-SESSION-KEY":
				kind = hlsResourceKey
			case "#EXT-X-MAP":
				kind = hlsResourceInit
				role = hlsReferenceActiveMap
				defaultExt = ".mp4"
				if window != nil {
					// Snapshot the keys active at declaration time: the map is
					// decrypted with this set even when following segments rotate
					// to a different EXT-X-KEY.
					if !window.beginActiveMap() {
						return "", ErrHLSProxyBudgetExceeded
					}
				}
			case "#EXT-X-PART":
				kind = hlsResourceSegment
				defaultExt = segmentExt
				if window != nil {
					window.trailingParts++
				}
			case "#EXT-X-PRELOAD-HINT":
				switch findHLSAttr(rawAttrs, "TYPE") {
				case "MAP":
					kind = hlsResourceInit
					defaultExt = ".mp4"
				case "PART":
					kind = hlsResourceSegment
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
				return rewrite(value, kind, role, defaultExt, vars)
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
	origin := hlsReferenceOrigin(baseURL, raw)
	if origin == "" {
		return vars.withoutQuerySecrets()
	}
	for name := range vars.queryOrigins {
		if _, carried := vars.values[name]; !carried {
			continue
		}
		if hlsValueScopedTo(vars.queryOrigins, name, origin) {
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

// scanHLSAttrList visits each attribute key/value pair in s using zero allocations.
func scanHLSAttrList(s string, visit func(rawKey, val string)) {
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
		rawKey := strings.TrimSpace(s[kStart:i])
		i++ // skip '='
		// HLS attribute lists generated by some packagers carry spaces or tabs
		// around '=', which the proxy's rewriter accepts. Skip them here
		// too so a quoted value is not read as an unquoted one and its comma
		// does not truncate the rest of the list.
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		var val string
		if s[i] == '"' {
			i++
			vStart := i
			for i < n {
				// A backslash escapes the next byte inside a quoted value, so
				// \" is a literal quote rather than the closing delimiter and
				// the comma and attributes after the value stay in the list.
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == '"' {
					val = s[vStart:i]
					i++
					goto emit
				}
				i++
			}
			val = s[vStart:i]
		} else {
			vStart := i
			for i < n && s[i] != ',' {
				i++
			}
			val = strings.TrimSpace(s[vStart:i])
		}
	emit:
		if rawKey != "" {
			visit(rawKey, val)
		}
	}
}

// findHLSAttr returns the last value for targetKey (ASCII case-insensitive) in a
// comma-separated HLS attribute list without allocating a map.
func findHLSAttr(s, targetKey string) string {
	var found string
	scanHLSAttrList(s, func(rawKey, val string) {
		if strings.EqualFold(rawKey, targetKey) {
			found = val
		}
	})
	return found
}

// ParseHLSAttrList parses a comma-separated HLS attribute list.
func ParseHLSAttrList(s string) map[string]string {
	out := make(map[string]string)
	scanHLSAttrList(s, func(rawKey, val string) {
		out[strings.ToUpper(rawKey)] = val
	})
	return out
}
