package player

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"binggantv/internal/netx"
	"binggantv/internal/source"
)

const (
	dashMediaType           = "application/dash+xml"
	maxDASHManifestBytes    = 8 << 20
	maxDASHXMLPreambleBytes = 256 << 10
	dashScopeMarker          = "dash:"
	dashNetPathScopeMarker   = "dash-netpath:"
	dashRootPathScopeMarker  = "dash-rootpath:"
	dashRelativeScopeMarker  = "dash-relative:"
	dashXLinkMarker          = "dash-xlink:"
	dashStaticLifetimePrefix = "static:"
	dashNetPathSegment      = ".kankan-dash-netpath"
	dashRootPathSegment     = ".kankan-dash-rootpath"
	dashRelativeSegment     = ".kankan-dash-relative"
	maxDASHNetPathHops      = 16
	dashXLinkNamespace      = "http://www.w3.org/1999/xlink"
	// Only the direct UTC timing scheme carries its clock inline. Every other
	// scheme names an external clock source the DASH client would contact
	// outside this relay.
	dashDirectUTCTimingScheme = "urn:mpeg:dash:utc:direct:2014"
	// Resolving a manifest materializes every effective BaseURL alternative at
	// every level. Nested alternatives multiply into a Cartesian product, so
	// cap both the alternatives kept per level and the cumulative resolutions
	// one rewrite may perform.
	maxDASHBaseAlternatives = 256
	maxDASHBaseResolutions  = 1 << 20
	maxDASHURLBytes         = 256 << 10
	maxDASHResolutionBytes  = 8 << 20
	// Dynamic MPD scopes expire if not refreshed by a manifest reload. Static
	// MPD scopes remain valid for the session lifetime under maxDASHScopeLeases.
	dashScopeTTL = 6 * time.Hour
	// The lease table also stays bounded when the shared target LRU evicts
	// entries before their leases expire.
	maxDASHScopeLeases = 8192
)

var (
	errDASHManifest = errors.New("invalid or oversized DASH manifest")
	// errDASHBaseBudget rejects a manifest whose BaseURL alternatives expand
	// past the relay's bounded-resolution budget.
	errDASHBaseBudget = errors.New("DASH manifest BaseURL alternatives exceed rewrite budget")
	dashURLFormat     = regexp.MustCompile(`(\$(?:Number|Time|Bandwidth|SubNumber)%)(0[0-9]+[diouxX]\$)`)
	dashURLUnformat   = regexp.MustCompile(`(\$(?:Number|Time|Bandwidth|SubNumber)%)25(0[0-9]+[diouxX]\$)`)
	dashRootPrefix    = regexp.MustCompile(`^<(?:[[:alpha:]_][[:alnum:]_.-]*:)?([[:alpha:]]+)[[:space:]/>]`)
)

func dashRoot(name string, fragment bool) bool {
	if name == "MPD" {
		return true
	}
	switch name {
	case "Period", "AdaptationSet", "EventStream", "SegmentList":
		return fragment
	}
	return false
}

func looksLikeDASH(prefix []byte, fragment bool) bool {
	prefix = bytes.TrimSpace(bytes.TrimPrefix(prefix, []byte("\xef\xbb\xbf")))
	if !bytes.HasPrefix(prefix, []byte("<")) {
		return false
	}
	dec := xml.NewDecoder(bytes.NewReader(prefix))
	for {
		// The prefix can stop in a long MPD opening tag. Only the root
		// name is needed here. The rewriter validates the full document.
		rest := bytes.TrimSpace(prefix[dec.InputOffset():])
		if match := dashRootPrefix.FindSubmatch(rest); match != nil {
			return dashRoot(string(match[1]), fragment)
		}
		tok, err := dec.RawToken()
		if err != nil {
			return false
		}
		switch t := tok.(type) {
		case xml.ProcInst, xml.Comment, xml.Directive, xml.CharData:
		case xml.StartElement:
			// dashRootPrefix only matches an ASCII-qualified root name. A
			// valid Unicode namespace prefix (for example <é:MPD>) names the
			// same element, so classify the decoded start element by its
			// local name, exactly as the rewriter does.
			return dashRoot(t.Name.Local, fragment)
		default:
			return false
		}
	}
}

// dashXMLPreambleIncomplete reports whether prefix could still be inside an
// XML preamble (BOM, whitespace, XML declaration/PI, comments, DOCTYPE, or a
// truncated root element name) before the root tag can be classified as DASH.
func dashXMLPreambleIncomplete(prefix []byte) bool {
	if len(prefix) == 0 {
		return false
	}
	const utf8BOM = "\xef\xbb\xbf"
	if len(prefix) < len(utf8BOM) && bytes.HasPrefix([]byte(utf8BOM), prefix) {
		return true
	}
	rest := bytes.TrimPrefix(prefix, []byte(utf8BOM))
	for {
		rest = trimXMLSpaceLeft(rest)
		if len(rest) == 0 {
			return true
		}
		if rest[0] != '<' {
			return false
		}
		if len(rest) == 1 {
			return true
		}
		switch rest[1] {
		case '?':
			end := bytes.Index(rest[2:], []byte("?>"))
			if end < 0 {
				return true
			}
			rest = rest[2+end+2:]
		case '!':
			if len(rest) == 2 {
				return true
			}
			if rest[2] == '-' {
				if len(rest) == 3 {
					return true
				}
				if rest[3] != '-' {
					return false
				}
				end := bytes.Index(rest[4:], []byte("-->"))
				if end < 0 {
					return true
				}
				rest = rest[4+end+3:]
				continue
			}
			const doctype = "<!DOCTYPE"
			if len(rest) < len(doctype) {
				return bytes.HasPrefix([]byte(doctype), rest)
			}
			if !bytes.HasPrefix(rest, []byte(doctype)) {
				return false
			}
			if len(rest) == len(doctype) {
				return true
			}
			if !isXMLSpace(rest[len(doctype)]) {
				return false
			}
			next, closed := skipXMLDoctype(rest[len(doctype):])
			if !closed {
				return true
			}
			rest = next
		default:
			// Root element start tag: keep reading only if the tag name itself
			// has not reached a delimiter (whitespace, '/', or '>') yet.
			name := rest[1:]
			if isTruncatedXMLRootName(name) {
				return true
			}
			// A non-ASCII namespace prefix never matches the byte regex the
			// fast classifier uses, so its complete start tag is required
			// before the element can be classified by its local name.
			if xmlStartTagUnicodeName(name) {
				return !xmlStartTagClosed(name)
			}
			return false
		}
	}
}

func isXMLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

func trimXMLSpaceLeft(b []byte) []byte {
	for len(b) > 0 && isXMLSpace(b[0]) {
		b = b[1:]
	}
	return b
}

func skipXMLDoctype(b []byte) ([]byte, bool) {
	var quote byte
	bracketDepth := 0
	for i := 0; i < len(b); i++ {
		c := b[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if bracketDepth > 0 && bytes.HasPrefix(b[i:], []byte("<!--")) {
			end := bytes.Index(b[i+4:], []byte("-->"))
			if end < 0 {
				return nil, false
			}
			i += 4 + end + 2
			continue
		}
		if bracketDepth > 0 && bytes.HasPrefix(b[i:], []byte("<?")) {
			end := bytes.Index(b[i+2:], []byte("?>"))
			if end < 0 {
				return nil, false
			}
			i += 2 + end + 1
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case '>':
			if bracketDepth == 0 {
				return b[i+1:], true
			}
		}
	}
	return nil, false
}

func isTruncatedXMLRootName(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	isAlpha := func(c byte) bool {
		return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
	}
	if b[0] < utf8.RuneSelf && !isAlpha(b[0]) && b[0] != '_' {
		return false
	}
	seenColon := false
	for i := 1; i < len(b); i++ {
		c := b[i]
		switch {
		case c >= utf8.RuneSelf:
			// Continuation of a non-ASCII name (a Unicode namespace prefix).
		case isAlpha(c) || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-':
		case c == ':' && !seenColon:
			seenColon = true
		default:
			return false
		}
	}
	return true
}

// xmlStartTagUnicodeName reports whether the element name at the start of b
// contains a non-ASCII byte. Such a name cannot be matched by dashRootPrefix,
// so the caller has to wait for the complete start tag.
func xmlStartTagUnicodeName(b []byte) bool {
	for _, c := range b {
		if c >= utf8.RuneSelf {
			return true
		}
		if !(c >= 'A' && c <= 'Z') && !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') &&
			c != '_' && c != '.' && c != '-' && c != ':' {
			return false
		}
	}
	return false
}

// xmlStartTagClosed reports whether the start tag beginning at b has reached
// its closing '>' outside quoted attribute values.
func xmlStartTagClosed(b []byte) bool {
	var quote byte
	for i := 0; i < len(b); i++ {
		c := b[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '>':
			return true
		}
	}
	return false
}

type dashMPDType uint8

const (
	dashMPDUnknown dashMPDType = iota
	dashMPDStatic
	dashMPDDynamic
)

// A complete MPD opening tag can declare a static or dynamic presentation. If
// the sample stops mid-preamble or mid-tag, report dashMPDUnknown rather than
// guessing dynamic and overwriting a caller's finiteness hint.
func dashMPDPresentationType(prefix []byte) dashMPDType {
	dec := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(prefix, []byte("\xef\xbb\xbf"))))
	for {
		tok, err := dec.RawToken()
		if err != nil {
			return dashMPDUnknown
		}
		if start, ok := tok.(xml.StartElement); ok {
			if start.Name.Local != "MPD" {
				return dashMPDUnknown
			}
			for _, attr := range start.Attr {
				if attr.Name == (xml.Name{Local: "type"}) {
					switch attr.Value {
					case "static":
						return dashMPDStatic
					case "dynamic":
						return dashMPDDynamic
					default:
						return dashMPDUnknown
					}
				}
			}
			return dashMPDStatic // MPD@type defaults to static.
		}
	}
}

// readDASHProbePrefix reads incrementally from r (appending to existing, up to
// maxBytes total) and stops immediately as soon as the MPD opening tag
// classifies the presentation as static or dynamic, or (when knownDASH is
// false) as soon as the preamble is confirmed not to be DASH. Any bytes
// already received before a read error or deadline are returned so callers can
// still classify them.
func readDASHProbePrefix(r io.Reader, existing []byte, maxBytes int, knownDASH bool) ([]byte, bool, error) {
	buf := existing
	if dashMPDPresentationType(buf) != dashMPDUnknown {
		return buf, false, nil
	}
	if len(buf) >= maxBytes {
		return buf, false, nil
	}
	var chunk [4096]byte
	for len(buf) < maxBytes {
		want := len(chunk)
		if rem := maxBytes - len(buf); rem < want {
			want = rem
		}
		n, err := r.Read(chunk[:want])
		if n > 0 {
			buf = append(buf, chunk[:n]...)
			if dashMPDPresentationType(buf) != dashMPDUnknown {
				return buf, err == io.EOF, nil
			}
			if !knownDASH && !looksLikeDASH(buf, false) && !dashXMLPreambleIncomplete(buf) {
				if err == io.EOF {
					return buf, true, nil
				}
				return buf, false, err
			}
		}
		if err == io.EOF {
			return buf, true, nil
		}
		if err != nil {
			return buf, false, err
		}
		if n == 0 {
			break
		}
	}
	return buf, false, nil
}

// readProxyManifestPrefix buffers just enough to classify the body. When the
// initial read stops in an XML preamble, tokenization scans the continuation
// once and retains the bytes needed by the manifest rewriter or media copy.
func readProxyManifestPrefix(r io.Reader, scratch []byte, sniffXML bool) ([]byte, error) {
	n, err := readPrefix(r, scratch, 16)
	prefix := scratch[:n]
	if err != nil || !sniffXML || !dashXMLPreambleIncomplete(prefix) {
		return prefix, err
	}

	var buffer bytes.Buffer
	buffer.Write(prefix)
	continuation := io.LimitReader(r, int64(maxDASHXMLPreambleBytes-n))
	xmlPrefix := bytes.TrimPrefix(prefix, []byte("\xef\xbb\xbf"))
	dec := xml.NewDecoder(io.MultiReader(bytes.NewReader(xmlPrefix), io.TeeReader(continuation, &buffer)))
	for {
		tok, err := dec.RawToken()
		if err != nil {
			if buffer.Len() == maxDASHXMLPreambleBytes && dashXMLPreambleIncomplete(buffer.Bytes()) {
				return buffer.Bytes(), errDASHManifest
			}
			// A malformed or truncated prefix is classified from its bytes by
			// the caller, including the short-range retry path.
			var syntaxErr *xml.SyntaxError
			if errors.As(err, &syntaxErr) {
				err = nil
			}
			return buffer.Bytes(), err
		}
		switch tok := tok.(type) {
		case xml.ProcInst, xml.Comment, xml.Directive:
		case xml.CharData:
			if len(trimXMLSpaceLeft(tok)) != 0 {
				return buffer.Bytes(), nil
			}
		default:
			return buffer.Bytes(), nil
		}
	}
}

// dashScopedTarget mirrors a path under the directory authorized by the
// manifest. The token fixes the scheme, authority, credentials and directory.
// Keeping the path in the local URL lets DASH clients resolve and expand
// relative SegmentTemplates at any level of the manifest.
func dashScopedTarget(scope, localPath, rawQuery string, forceQuery bool) (string, bool) {
	base, err := url.Parse(scope)
	decoded, pathErr := url.PathUnescape(localPath)
	if err != nil || pathErr != nil || !validDASHPath(decoded) ||
		!strings.HasPrefix(decoded, base.Path) || !strings.HasPrefix(localPath, base.EscapedPath()) {
		return "", false
	}
	base.Path, base.RawPath, base.RawQuery, base.ForceQuery = decoded, localPath, rawQuery, forceQuery
	return base.String(), true
}

func dashLifetimeMarker(baseMarker string, persistent bool) string {
	if persistent {
		return baseMarker + dashStaticLifetimePrefix
	}
	return baseMarker
}

func dashXLinkKey(upstreamURL string, persistent bool) [sha256.Size]byte {
	return sha256.Sum256([]byte(dashLifetimeMarker(dashXLinkMarker, persistent) + upstreamURL))
}

type dashScopeLease struct {
	token     string
	expiresAt time.Time // zero for static-presentation scopes (no TTL expiry)
	xlinkKey  [sha256.Size]byte
	seq       uint64
}

type dashScopeLeases struct {
	byToken  map[string]*list.Element
	byXLink  map[[sha256.Size]byte]*list.Element
	expiring list.List // Dynamic leases, earliest expiry first.
	static   list.List // Static leases, least-recently published/used first.
	nextSeq  uint64
	now      func() time.Time
}

func (leases *dashScopeLeases) timeNow() time.Time {
	if leases.now != nil {
		return leases.now()
	}
	return time.Now()
}

func (leases *dashScopeLeases) remove(entry *list.Element) {
	lease := entry.Value.(dashScopeLease)
	delete(leases.byToken, lease.token)
	if lease.xlinkKey != ([sha256.Size]byte{}) && leases.byXLink[lease.xlinkKey] == entry {
		delete(leases.byXLink, lease.xlinkKey)
	}
	if lease.expiresAt.IsZero() {
		leases.static.Remove(entry)
	} else {
		leases.expiring.Remove(entry)
	}
}

func (leases *dashScopeLeases) touchStatic(entry *list.Element) {
	lease := entry.Value.(dashScopeLease)
	if !lease.expiresAt.IsZero() {
		return
	}
	leases.nextSeq++
	lease.seq = leases.nextSeq
	entry.Value = lease
	leases.static.MoveToBack(entry)
}

func (leases *dashScopeLeases) prune(now time.Time) {
	for entry := leases.expiring.Front(); entry != nil; entry = leases.expiring.Front() {
		if now.Before(entry.Value.(dashScopeLease).expiresAt) {
			break
		}
		leases.remove(entry)
	}
	for len(leases.byToken) > maxDASHScopeLeases {
		expFront := leases.expiring.Front()
		statFront := leases.static.Front()
		switch {
		case expFront == nil && statFront == nil:
			return
		case expFront == nil:
			leases.remove(statFront)
		case statFront == nil:
			leases.remove(expFront)
		case expFront.Value.(dashScopeLease).seq < statFront.Value.(dashScopeLease).seq:
			leases.remove(expFront)
		default:
			leases.remove(statFront)
		}
	}
}

func (leases *dashScopeLeases) publish(tokens map[string][sha256.Size]byte, persistent bool) {
	now := leases.timeNow()
	if leases.byToken == nil {
		leases.byToken = make(map[string]*list.Element, len(tokens))
	}
	var expiresAt time.Time
	if !persistent {
		expiresAt = now.Add(dashScopeTTL)
	}
	for token, xlinkKey := range tokens {
		if prior := leases.byToken[token]; prior != nil {
			leases.remove(prior)
		}
		leases.nextSeq++
		lease := dashScopeLease{
			token:     token,
			expiresAt: expiresAt,
			xlinkKey:  xlinkKey,
			seq:       leases.nextSeq,
		}
		var entry *list.Element
		if persistent {
			entry = leases.static.PushBack(lease)
		} else {
			entry = leases.expiring.PushBack(lease)
		}
		leases.byToken[token] = entry
		if xlinkKey != ([sha256.Size]byte{}) {
			if leases.byXLink == nil {
				leases.byXLink = make(map[[sha256.Size]byte]*list.Element)
			}
			leases.byXLink[xlinkKey] = entry
		}
	}
	leases.prune(now)
}

func (leases *dashScopeLeases) clear() {
	leases.byToken = nil
	leases.byXLink = nil
	leases.expiring.Init()
	leases.static.Init()
	leases.nextSeq = 0
}

func (s *Session) lookupDASHLease(token, marker string) (string, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	leases := &s.dashScopes
	leases.prune(leases.timeNow())
	entry := leases.byToken[token]
	if entry == nil {
		return "", false, false
	}
	target, _, ok := s.allowed.Lookup(token)
	if !ok {
		leases.remove(entry)
		return "", false, false
	}
	persistent := entry.Value.(dashScopeLease).expiresAt.IsZero()
	if persistent {
		rest, matched := strings.CutPrefix(target, marker+dashStaticLifetimePrefix)
		if !matched {
			return "", false, false
		}
		leases.touchStatic(entry)
		return rest, true, true
	}
	rest, matched := strings.CutPrefix(target, marker)
	if !matched || strings.HasPrefix(rest, dashStaticLifetimePrefix) {
		return "", false, false
	}
	return rest, false, true
}

func (s *Session) lookupDASHScope(token string) (string, bool) {
	scope, _, ok := s.lookupDASHLease(token, dashScopeMarker)
	return scope, ok
}

// An XLink hint belongs to the exact (upstreamURL, lifetime) registration so
// relative media requests keep normal range semantics and concurrent static vs
// dynamic manifests cannot cross-contaminate fragment lifetimes.
func (s *Session) lookupDASHXLink(upstreamURL string, scopePersistent bool) (bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	leases := &s.dashScopes
	leases.prune(leases.timeNow())
	entry := leases.byXLink[dashXLinkKey(upstreamURL, scopePersistent)]
	if entry == nil {
		return false, false
	}
	lease := entry.Value.(dashScopeLease)
	target, _, ok := s.allowed.Lookup(lease.token)
	if !ok {
		leases.remove(entry)
		return false, false
	}
	persistent := lease.expiresAt.IsZero()
	if persistent != scopePersistent {
		return false, false
	}
	expected := dashLifetimeMarker(dashXLinkMarker, persistent) + upstreamURL
	if target != expected {
		return false, false
	}
	leases.touchStatic(entry)
	return true, persistent
}

// dashHopSegment names a generated proxy hop in a local DASH path. The
// session ID makes the marker unambiguous: a literal upstream directory that
// merely shares the base name (for example /.kankan-dash-netpath/) is not a
// hop this session generated, so it passes through as a normal scoped path.
func (s *Session) dashHopSegment(base string) string {
	return base + "-" + s.ID
}

// resolveDASHRequest validates a DASH-scoped proxy request and resolves any
// generated hops using the base selected by the player. Each hop must start
// inside the current directory scope before it can change the upstream path
// or origin.
func (s *Session) resolveDASHRequest(tok, localPath, rawQuery string, forceQuery bool) (string, bool, bool) {
	scope, scopePersistent, ok := s.lookupDASHLease(tok, dashScopeMarker)
	if !ok {
		return "", false, false
	}
	curScope, curPath := scope, localPath
	type hopType struct{ marker, scope string }
	hopTypes := [...]hopType{
		{"/" + s.dashHopSegment(dashNetPathSegment) + "/", dashNetPathScopeMarker},
		{"/" + s.dashHopSegment(dashRootPathSegment) + "/", dashRootPathScopeMarker},
		{"/" + s.dashHopSegment(dashRelativeSegment) + "/", dashRelativeScopeMarker},
	}
	for hops := 0; hops < maxDASHNetPathHops; hops++ {
		index := -1
		var hop hopType
		for _, candidate := range hopTypes {
			if i := strings.Index(curPath, candidate.marker); i >= 0 && (index < 0 || i < index) {
				index, hop = i, candidate
			}
		}
		if index < 0 {
			target, ok := dashScopedTarget(curScope, curPath, rawQuery, forceQuery)
			return target, scopePersistent, ok
		}
		curBase, err := url.Parse(curScope)
		prefix, rest := curPath[:index], curPath[index+len(hop.marker):]
		prefixPath := prefix + "/"
		decodedPrefix, pathErr := url.PathUnescape(prefixPath)
		if err != nil || pathErr != nil || !validDASHPath(decodedPrefix) ||
			!strings.HasPrefix(decodedPrefix, curBase.Path) || !strings.HasPrefix(prefixPath, curBase.EscapedPath()) {
			return "", false, false
		}
		refTok, nextPath, hasSlash := strings.Cut(rest, "/")
		if !hasSlash || refTok == "" {
			return "", false, false
		}
		hopScope, hopPersistent, ok := s.lookupDASHLease(refTok, hop.scope)
		if !ok || hopPersistent != scopePersistent {
			return "", false, false
		}
		if hop.scope == dashNetPathScopeMarker {
			curScope = curBase.Scheme + ":" + hopScope
			curPath = "/" + nextPath
			continue
		}
		rootPath := hopScope
		if hop.scope == dashRelativeScopeMarker {
			// The prefix identifies the selected parent directory, even
			// when several alternatives share the same scheme and host.
			rootPath = ""
			for hopScope != "" {
				var parent, target string
				parent, hopScope, _ = strings.Cut(hopScope, "\n")
				target, hopScope, _ = strings.Cut(hopScope, "\n")
				if parent == prefixPath {
					rootPath = target
					break
				}
			}
			nextPath = strings.TrimPrefix(rootPath, "/") + nextPath
		}
		decoded, pathErr := url.PathUnescape(rootPath)
		if pathErr != nil || !validDASHPath(decoded) || !strings.HasPrefix(rootPath, "/") {
			return "", false, false
		}
		curScope = (&url.URL{
			Scheme: curBase.Scheme, User: curBase.User, Host: curBase.Host,
			Path: decoded, RawPath: rootPath,
		}).String()
		curPath = "/" + nextPath
	}
	return "", false, false
}

func (s *Session) serveDASHManifest(w http.ResponseWriter, resp *http.Response, prefix []byte, headOnly, fragment, parentPersistent bool, preOpenInFlight *preOpenCachedResponse) {
	// A coding this relay cannot decode was never inspected, and a HEAD probe
	// must not promise a manifest body the GET path would reject.
	if netx.HasContentEncoding(resp) {
		http.Error(w, "unsupported DASH manifest encoding", http.StatusBadGateway)
		return
	}
	if headOnly {
		w.Header().Set("Content-Type", dashMediaType)
		w.Header().Set("Cache-Control", "no-cache")
		extendRelayWriteDeadline(w)
		w.WriteHeader(http.StatusOK)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(io.MultiReader(bytes.NewReader(prefix), resp.Body), maxDASHManifestBytes+1))
	if err != nil {
		http.Error(w, sanitizedRelayError(err), http.StatusBadGateway)
		return
	}
	if len(raw) > maxDASHManifestBytes {
		http.Error(w, "upstream DASH manifest exceeds size limit", http.StatusBadGateway)
		return
	}
	// A chunked 200 that declares the whole representation through
	// Content-Range can still deliver a short body. A truncated XLink fragment
	// may end on a complete </Period> boundary and parse as valid XML, so
	// without this check the relay would rewrite it and silently drop every
	// trailing Period the origin promised.
	if hlsRangeBodyLengthMismatch(resp, len(raw)) {
		http.Error(w, "upstream returned a partial DASH manifest", http.StatusBadGateway)
		return
	}
	s.recordBytes(int64(len(raw)))
	s.recordDASHManifestLiveness(raw)
	rewritten, err := s.rewriteDASHManifestWithLifetime(raw, resp.Request.URL, fragment, parentPersistent)
	switch {
	case errors.Is(err, context.Canceled):
		http.Error(w, "session closed", http.StatusGone)
	case errors.Is(err, source.ErrHLSDisallowedURI):
		http.Error(w, "upstream DASH manifest references a disallowed URI", http.StatusBadGateway)
	case err != nil:
		http.Error(w, "upstream DASH manifest cannot be rewritten", http.StatusBadGateway)
	default:
		if preOpenInFlight != nil {
			hdr := make(http.Header)
			hdr.Set("Content-Type", dashMediaType)
			hdr.Set("Content-Length", strconv.Itoa(len(rewritten)))
			hdr.Set("Cache-Control", "no-cache")
			preOpenInFlight.statusCode = http.StatusOK
			preOpenInFlight.header = hdr
			preOpenInFlight.body = append([]byte(nil), rewritten...)
			return
		}
		w.Header().Set("Content-Type", dashMediaType)
		w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
		w.Header().Set("Cache-Control", "no-cache")
		extendRelayWriteDeadline(w)
		_, _ = w.Write(rewritten)
	}
}

func validDASHPath(p string) bool {
	if !strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || hasControlByte(p) {
		return false
	}
	for part := range strings.SplitSeq(p, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

type dashManifestBuffer struct{ bytes.Buffer }

func (b *dashManifestBuffer) Write(p []byte) (int, error) {
	if len(p) > maxDASHManifestBytes-b.Len() {
		return 0, errDASHManifest
	}
	return b.Buffer.Write(p)
}

type dashElement struct {
	start    xml.StartElement
	children []xml.Token // Nested elements are stored as *dashElement.
}

func parseDASHXML(raw []byte, fragment bool) ([]xml.Token, error) {
	dec := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
	var document []xml.Token
	var stack []*dashElement
	var roots int
	var mpd bool
	for {
		tok, err := dec.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		depth := len(stack)
		switch t := tok.(type) {
		case xml.StartElement:
			if depth >= 64 {
				return nil, errDASHManifest
			}
			if depth == 0 {
				roots++
				if !dashRoot(t.Name.Local, fragment) || (roots > 1 && (!fragment || t.Name.Local == "MPD" || mpd)) {
					return nil, errDASHManifest
				}
				mpd = t.Name.Local == "MPD"
			}
			elem := &dashElement{start: t.Copy()}
			stack = append(stack, elem)
			tok = elem
		case xml.EndElement:
			if depth == 0 || stack[depth-1].start.Name != t.Name {
				return nil, errDASHManifest
			}
			stack = stack[:depth-1]
			continue
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(bytes.TrimPrefix(t, []byte("\xef\xbb\xbf")))) != 0 {
				return nil, errDASHManifest
			}
			tok = t.Copy()
		case xml.Directive:
			// Never let a downstream XML parser resolve a DTD entity.
			return nil, errDASHManifest
		default:
			tok = xml.CopyToken(t)
		}
		if depth == 0 {
			document = append(document, tok)
		} else {
			parent := stack[depth-1]
			parent.children = append(parent.children, tok)
		}
	}
	if roots == 0 || len(stack) != 0 {
		return nil, errDASHManifest
	}
	return document, nil
}

// dashBaseLevel carries the effective BaseURL alternatives for one element.
// The serialized form used for declaration comparisons is built lazily and at
// most once per level. Descendants that do not change the effective bases
// share the ancestor's level by pointer, so a manifest with hundreds of
// alternatives and thousands of Representations compares the same cached
// strings instead of rebuilding them per Representation.
type dashBaseLevel struct {
	urls    []*url.URL
	strings []string
}

func (level *dashBaseLevel) baseStrings() []string {
	if level.strings == nil {
		level.strings = dashBaseStrings(level.urls)
	}
	return level.strings
}

// dashBasesEqual reports whether two effective base lists describe the same
// upstream URLs. It lets a re-resolved declaration keep the ancestor's
// serialized comparison data when nothing actually changed.
func dashBasesEqual(a, b []*url.URL) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !dashURLsEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func dashURLsEqual(a, b *url.URL) bool {
	if a == b {
		return true
	}
	if a.Scheme != b.Scheme || a.Opaque != b.Opaque || a.Host != b.Host ||
		a.Path != b.Path || a.RawPath != b.RawPath || a.RawQuery != b.RawQuery ||
		a.ForceQuery != b.ForceQuery || a.Fragment != b.Fragment || a.RawFragment != b.RawFragment {
		return false
	}
	if a.User != b.User {
		au, ap, aok := "", "", false
		if a.User != nil {
			au = a.User.Username()
			ap, aok = a.User.Password()
		}
		bu, bp, bok := "", "", false
		if b.User != nil {
			bu = b.User.Username()
			bp, bok = b.User.Password()
		}
		if au != bu || ap != bp || aok != bok {
			return false
		}
	}
	return true
}

type dashAddressing struct {
	elem      *dashElement
	level     *dashBaseLevel
	needsBase bool
}

func dashAddressingElement(name string) bool {
	return name == "SegmentTemplate" || name == "SegmentList" || name == "SegmentBase"
}

func dashBaseStrings(bases []*url.URL) []string {
	out := make([]string, len(bases))
	for i, base := range bases {
		out[i] = base.String()
	}
	return out
}

// Only root-relative references, directory traversal, and explicit XML bases
// can have lost the effect of the Representation's base during ancestor
// rewriting. Network-path references (//host/path) are rewritten to relative
// scheme-inheriting proxy hops so they follow whichever BaseURL alternative
// the player selects.
func dashAddressingDeps(elem *dashElement) bool {
	for _, attr := range elem.start.Attr {
		if attr.Name == (xml.Name{Space: "xml", Local: "base"}) {
			return true
		}
		if attr.Name.Space == "" && dashURLAttribute(elem.start.Name.Local, attr.Name.Local) {
			ref := strings.TrimSpace(attr.Value)
			if i := strings.IndexAny(ref, "?#"); i >= 0 {
				ref = ref[:i]
			}
			if !strings.HasPrefix(ref, "//") && (strings.HasPrefix(ref, "/") || slices.Contains(strings.Split(ref, "/"), "..")) {
				return true
			}
		}
	}
	for _, tok := range elem.children {
		if child, ok := tok.(*dashElement); ok && dashAddressingDeps(child) {
			return true
		}
	}
	return false
}

// Inherit missing attributes and child groups. A local SegmentURL sequence
// replaces the inherited sequence, as do local timelines and initialization.
func mergeDASHAddressing(local, inherited *dashElement) *dashElement {
	if local == nil {
		return inherited
	}
	result := &dashElement{start: local.start.Copy(), children: slices.Clone(local.children)}
	localChildren := make(map[string]bool)
	for _, tok := range local.children {
		if child, ok := tok.(*dashElement); ok {
			localChildren[child.start.Name.Local] = true
		}
	}
	for _, attr := range inherited.start.Attr {
		if !slices.ContainsFunc(local.start.Attr, func(a xml.Attr) bool { return a.Name == attr.Name }) {
			result.start.Attr = append(result.start.Attr, attr)
		}
	}
	for _, tok := range inherited.children {
		if child, ok := tok.(*dashElement); ok && !localChildren[child.start.Name.Local] {
			result.children = append(result.children, child)
		}
	}
	return result
}

// dashResolutionBudget bounds the cumulative reference resolutions one
// manifest rewrite may perform. Relative BaseURL alternatives can multiply
// across MPD, Period, AdaptationSet, and Representation without registering a
// scope token, so the token budget and the manifest size limit alone cannot
// bound the expansion.
type dashResolutionBudget struct {
	resolutions int
	bytes       int
}

// Charge every alternative before parsing or resolving any of them. Count
// the decoded and escaped URL forms because resolution walks both.
func (budget *dashResolutionBudget) spend(bases []*url.URL, value string) error {
	if len(value) > maxDASHURLBytes || len(bases) > budget.resolutions {
		return errDASHBaseBudget
	}
	for _, base := range bases {
		size := dashURLSize(base)
		cost := size + len(value)
		if size > maxDASHURLBytes || cost > budget.bytes {
			return errDASHBaseBudget
		}
		budget.bytes -= cost
	}
	budget.resolutions -= len(bases)
	return nil
}

func dashURLSize(u *url.URL) int {
	size := len(u.Scheme) + len(u.Host) + len(u.Path) + len(u.RawPath) +
		len(u.RawQuery) + len(u.Fragment) + len(u.RawFragment) + len(u.Opaque)
	if u.User != nil {
		password, _ := u.User.Password()
		size += len(u.User.Username()) + len(password)
	}
	return size
}

func (s *Session) rewriteDASHManifest(raw []byte, origin *url.URL, fragment bool) ([]byte, error) {
	return s.rewriteDASHManifestWithLifetime(raw, origin, fragment, false)
}

func (s *Session) rewriteDASHManifestWithLifetime(raw []byte, origin *url.URL, fragment, parentPersistent bool) ([]byte, error) {
	local, err := url.Parse(s.LocalURL)
	if err != nil {
		return nil, err
	}
	document, err := parseDASHXML(raw, fragment)
	if err != nil {
		return nil, err
	}
	persistent := false
	switch dashDocumentMPDType(document) {
	case dashMPDStatic:
		persistent = true
	case dashMPDDynamic:
		persistent = false
	default:
		// Only genuine XLink fragments (Period, AdaptationSet, EventStream,
		// SegmentList) inherit their parent's lifetime; an MPD with an
		// unrecognized type attribute does not.
		persistent = fragment && dashDocumentIsFragment(document) && parentPersistent
	}
	batch := s.allowed.NewBatch()
	defer batch.Abort()
	// Each registered token gets a lease. XLink tokens additionally index
	// the exact (upstreamURL, lifetime) pair for manifest-only fetch behavior.
	tokens := make(map[string][sha256.Size]byte)
	prefix := local.Scheme + "://" + local.Host + "/proxy/" + s.ID + "/dash/"
	budget := dashResolutionBudget{resolutions: maxDASHBaseResolutions, bytes: maxDASHResolutionBytes}
	if dashURLSize(origin) > maxDASHURLBytes || len(origin.String()) > maxDASHURLBytes {
		return nil, errDASHBaseBudget
	}
	public := s.isPublicOrigin()
	scopeForTarget := func(target *url.URL) *url.URL {
		scope := target.ResolveReference(&url.URL{Path: "."})
		if i := strings.IndexByte(scope.EscapedPath(), '$'); i >= 0 {
			dir := scope.EscapedPath()[:strings.LastIndexByte(scope.EscapedPath()[:i], '/')+1]
			scope.RawPath = dir
			scope.Path, _ = url.PathUnescape(dir)
		}
		return scope
	}
	proxyURL := func(target *url.URL) (string, error) {
		if target.Path == "" {
			// A manifest can be served from a pathless URL
			// (http://origin.example.test). Its root scope is still "/", so
			// normalize a copy before validating without mutating the caller's
			// URL (which may be the shared response request URL).
			cp := *target
			cp.Path = "/"
			target = &cp
		}
		if !validDASHPath(target.Path) {
			return "", source.ErrHLSDisallowedURI
		}
		scope := scopeForTarget(target)
		token, err := batch.Register(dashLifetimeMarker(dashScopeMarker, persistent)+scope.String(), source.HLSVariables{})
		if err != nil {
			return "", err
		}
		tokens[token] = [sha256.Size]byte{}
		// The literal formatting directive is consumed by the DASH player
		// before it sends an HTTP request. Restore it after URL parsing.
		resource := dashURLUnformat.ReplaceAllString(target.RequestURI(), "${1}${2}")
		return prefix + token + resource, nil
	}
	proxyNetPathURL := func(target *url.URL) (string, error) {
		if !validDASHPath(target.Path) {
			return "", source.ErrHLSDisallowedURI
		}
		scope := scopeForTarget(target)
		netScope := strings.TrimPrefix(scope.String(), scope.Scheme+":")
		if !strings.HasPrefix(netScope, "//") {
			return "", source.ErrHLSDisallowedURI
		}
		token, err := batch.Register(dashLifetimeMarker(dashNetPathScopeMarker, persistent)+netScope, source.HLSVariables{})
		if err != nil {
			return "", err
		}
		tokens[token] = [sha256.Size]byte{}
		resource := dashURLUnformat.ReplaceAllString(target.RequestURI(), "${1}${2}")
		return s.dashHopSegment(dashNetPathSegment) + "/" + token + resource, nil
	}
	// proxyRootPathURL rewrites a root-relative (or directory-escaping
	// relative) reference as a hop relative to the selected parent BaseURL.
	// The token carries only the origin-relative path scope, so the player's
	// chosen parent alternative supplies the scheme and authority and
	// mixed-scheme failover survives an intermediate root-relative BaseURL.
	proxyRootPathURL := func(target *url.URL) (string, error) {
		if !validDASHPath(target.Path) {
			return "", source.ErrHLSDisallowedURI
		}
		scope := scopeForTarget(target)
		rootScope := scope.EscapedPath()
		if !validDASHPath(scope.Path) || !strings.HasPrefix(rootScope, "/") {
			return "", source.ErrHLSDisallowedURI
		}
		token, err := batch.Register(dashLifetimeMarker(dashRootPathScopeMarker, persistent)+rootScope, source.HLSVariables{})
		if err != nil {
			return "", err
		}
		tokens[token] = [sha256.Size]byte{}
		resource := dashURLUnformat.ReplaceAllString(target.RequestURI(), "${1}${2}")
		return s.dashHopSegment(dashRootPathSegment) + "/" + token + resource, nil
	}
	// Encode a shared relative URL whose hop maps each selected base
	// directory to the directory actually resolved for that alternative.
	proxyRelativeURL := func(dirs []string, targets []*url.URL) (string, error) {
		var directories strings.Builder
		var resource string
		for i, target := range targets {
			dir := scopeForTarget(target).EscapedPath()
			suffix := strings.TrimPrefix(target.EscapedPath(), dir)
			if i == 0 {
				resource = suffix
			} else if suffix != resource {
				return "", source.ErrHLSDisallowedURI
			}
			// Escaped paths contain no literal newlines. Store the pairs
			// directly so segment requests can look up a directory in place.
			directories.WriteString(dirs[i])
			directories.WriteByte('\n')
			directories.WriteString(dir)
			directories.WriteByte('\n')
		}
		token, err := batch.Register(dashLifetimeMarker(dashRelativeScopeMarker, persistent)+directories.String(), source.HLSVariables{})
		if err != nil {
			return "", err
		}
		tokens[token] = [sha256.Size]byte{}
		first := targets[0]
		if first.ForceQuery || first.RawQuery != "" {
			resource += "?" + first.RawQuery
		}
		resource = dashURLUnformat.ReplaceAllString(resource, "${1}${2}")
		return s.dashHopSegment(dashRelativeSegment) + "/" + token + "/" + resource, nil
	}
	rewriteRef := func(bases []*url.URL, value string, force, xlink bool) (string, []*url.URL, error) {
		value = strings.TrimSpace(value)
		if err := budget.spend(bases, value); err != nil {
			return "", nil, err
		}
		ref, err := url.Parse(dashURLFormat.ReplaceAllString(value, "${1}25${2}"))
		if err != nil || ref.Opaque != "" {
			return "", nil, source.ErrHLSDisallowedURI
		}
		relative := ref.Scheme == "" && ref.Host == "" && !strings.HasPrefix(ref.Path, "/")
		withinAll := relative
		var dirs []string
		if relative {
			dirs = make([]string, len(bases))
		}
		targets := make([]*url.URL, 0, len(bases))
		samePath := len(bases) > 1
		for i, base := range bases {
			target := base.ResolveReference(ref)
			if target.Path == "" {
				target.Path = "/"
			}
			if dashURLSize(target) > maxDASHURLBytes || len(target.String()) > maxDASHURLBytes {
				return "", nil, errDASHBaseBudget
			}
			if (target.Scheme != "http" && target.Scheme != "https") || !relayHostAllowed(target.Hostname(), !public) ||
				!validDASHPath(target.Path) {
				return "", nil, source.ErrHLSDisallowedURI
			}
			if relative {
				dirs[i] = base.ResolveReference(&url.URL{Path: "."}).EscapedPath()
				withinAll = withinAll && strings.HasPrefix(target.EscapedPath(), dirs[i])
			}
			if i > 0 && samePath {
				first := targets[0]
				samePath = target.EscapedPath() == first.EscapedPath() &&
					target.RawQuery == first.RawQuery && target.ForceQuery == first.ForceQuery
			}
			if xlink {
				request := *target
				request.Fragment, request.RawFragment = "", ""
				upstreamURL := request.String()
				token, err := batch.Register(dashLifetimeMarker(dashXLinkMarker, persistent)+upstreamURL, source.HLSVariables{})
				if err != nil {
					return "", nil, err
				}
				tokens[token] = dashXLinkKey(upstreamURL, persistent)
			}
			targets = append(targets, target)
		}

		first := targets[0]
		// A forced reference is normally rewritten to an absolute proxy URL.
		// An xml:base (or a relative attribute under one) is resolved against
		// every BaseURL alternative, so an absolute rewrite would pin every
		// later relative reference to the first alternative. Keep such a
		// reference relative instead: the DASH client resolves it against
		// whichever BaseURL alternative it selected, and that alternative's
		// proxy scope still confines the resolved path to its own directory.
		// XLink and <Location> references stay absolute because their exact
		// target marks a manifest fetch.
		perAlternative := force && !xlink && relative && withinAll && len(targets) > 1
		var rewritten string
		switch {
		case (!force || perAlternative) && withinAll:
			// Keep references within their parent directory relative.
			return value, targets, nil
		case (!force || len(targets) > 1) && !xlink && ref.Scheme == "" && ref.Host != "":
			// Network-path references inherit the selected parent's scheme,
			// including scheme-relative xml:base across mixed-scheme BaseURLs.
			rewritten, err = proxyNetPathURL(first)
		case ref.Scheme == "" && ref.Host == "" && samePath && !xlink:
			// A common path can inherit the selected parent's origin. XLink
			// references stay absolute so the client fetches the exact manifest
			// the relay registered instead of a relative hop it would resolve
			// outside the scoped proxy path.
			rewritten, err = proxyRootPathURL(first)
		case relative && !withinAll && len(targets) > 1 && !xlink:
			// XLink references must fall through to the absolute proxy URL for
			// the same reason: a relative hop is resolved against the local
			// manifest URL without the DASH scope token, which the relay rejects.
			rewritten, err = proxyRelativeURL(dirs, targets)
		default:
			rewritten, err = proxyURL(first)
		}
		if err == nil && first.Fragment != "" {
			rewritten += "#" + first.EscapedFragment()
		}
		return rewritten, targets, err
	}

	var out dashManifestBuffer
	enc := xml.NewEncoder(&out)

	// Return a copy of the rewritten start tag so the original addressing
	// nodes remain available for inheritance at deeper levels.
	rewriteXMLBase := func(elem *dashElement, bases []*url.URL) (xml.StartElement, []*url.URL, string, bool, error) {
		start := elem.start.Copy()
		for i, attr := range start.Attr {
			if attr.Name == (xml.Name{Space: "xml", Local: "base"}) {
				rewritten, targets, err := rewriteRef(bases, attr.Value, true, false)
				if err != nil {
					return start, nil, "", false, err
				}
				start.Attr[i].Value, bases = rewritten, targets
				return start, bases, attr.Value, true, nil
			}
		}
		return start, bases, "", false, nil
	}

	var stack []*dashElement
	var writeElement func(*dashElement, *dashBaseLevel, *url.URL, []dashAddressing) error
	writeElement = func(elem *dashElement, level *dashBaseLevel, docBase *url.URL, inherited []dashAddressing) error {
		bases := level.urls
		if elem.start.Name.Local == "UTCTiming" && !dashDirectUTCTiming(elem.start) {
			// An HTTP/NTP timing scheme names a clock source the DASH client
			// would contact directly, outside this relay's proxy and
			// destination policy. Only an inline direct timestamp is safe to
			// forward unchanged; the rest is omitted.
			return nil
		}
		if elem.start.Name.Local == "PatchLocation" {
			// The relay serves patch documents unrewritten, so an advertised
			// patch could replace scoped media URLs with unproxied ones. Omit
			// it until patches can be rewritten with compatible proxy URLs.
			return nil
		}
		if elem.start.Name.Local == "Location" {
			// A <Location> names the manifest used for the next refresh.
			// Resolve it against the document's XML Base chain (independent of
			// media BaseURL alternatives), and register its exact upstream
			// target like an XLink so the relay fetches the whole document
			// instead of forwarding a short range probe.
			start, docBases, _, _, err := rewriteXMLBase(elem, []*url.URL{docBase})
			if err != nil {
				return err
			}
			value, err := elem.urlText()
			if err != nil {
				return err
			}
			rewritten, _, err := rewriteRef(docBases, value, true, true)
			if err != nil {
				return err
			}
			return enc.EncodeElement(rewritten, dashQualifiedStart(start))
		}
		start, bases, rawXMLBase, elemHasXMLBase, err := rewriteXMLBase(elem, bases)
		if err != nil {
			return err
		}
		elemDocBase := docBase
		if elemHasXMLBase {
			trimmedXMLBase := strings.TrimSpace(rawXMLBase)
			if err := budget.spend([]*url.URL{docBase}, trimmedXMLBase); err != nil {
				return err
			}
			ref, parseErr := url.Parse(dashURLFormat.ReplaceAllString(trimmedXMLBase, "${1}25${2}"))
			if parseErr != nil || ref.Opaque != "" {
				return source.ErrHLSDisallowedURI
			}
			resolved := docBase.ResolveReference(ref)
			if resolved.Path == "" {
				resolved.Path = "/"
			}
			if dashURLSize(resolved) > maxDASHURLBytes || len(resolved.String()) > maxDASHURLBytes {
				return errDASHBaseBudget
			}
			elemDocBase = resolved
		}
		name := start.Name.Local
		stack = append(stack, elem)
		defer func() { stack = stack[:len(stack)-1] }()
		for i, attr := range start.Attr {
			force := attr.Name.Local == "href" && isDASHXLink(stack, attr.Name.Space)
			if force && attr.Value == "urn:mpeg:dash:resolve-to-zero:2013" {
				continue
			}
			if !force && (attr.Name.Space != "" || !dashURLAttribute(name, attr.Name.Local)) {
				continue
			}
			rewritten, _, err := rewriteRef(bases, attr.Value, force || elemHasXMLBase, force)
			if err != nil {
				return err
			}
			start.Attr[i].Value = rewritten
		}
		start = dashQualifiedStart(start)
		if err := enc.EncodeToken(start); err != nil {
			return err
		}

		// BaseURL applies to the whole element even when it follows a
		// SegmentTemplate or another child in the source XML. Preserve every
		// effective BaseURL alternative at this level for descendant resolution.
		var childBases []*url.URL
		seenChildBases := make(map[string]struct{})
		type rewrittenBase struct {
			start xml.StartElement
			value string
		}
		rewrittenBases := make(map[*dashElement]rewrittenBase)
		for _, tok := range elem.children {
			child, ok := tok.(*dashElement)
			if !ok || child.start.Name.Local != "BaseURL" {
				continue
			}
			value, err := child.urlText()
			if err != nil {
				return err
			}
			tag, urlBases, _, childHasXMLBase, err := rewriteXMLBase(child, bases)
			if err != nil {
				return err
			}
			rewritten, targets, err := rewriteRef(urlBases, value, len(stack) == 1 || childHasXMLBase, false)
			if err != nil {
				return err
			}
			for _, target := range targets {
				key := target.String()
				if _, exists := seenChildBases[key]; exists {
					continue
				}
				if len(childBases) >= maxDASHBaseAlternatives {
					// Fail before the alternative set grows without bound.
					return errDASHBaseBudget
				}
				seenChildBases[key] = struct{}{}
				childBases = append(childBases, target)
			}
			rewrittenBases[child] = rewrittenBase{dashQualifiedStart(tag), rewritten}
		}
		if len(childBases) == 0 {
			childBases = bases
		}
		// The serialized alternatives are compared only when an inherited
		// declaration reaches a Representation. Build them lazily and keep the
		// ancestor's level whenever a descendant does not change the effective
		// bases, so a Representation-heavy manifest (hundreds of alternatives
		// times thousands of Representations) does not allocate a fresh string
		// slice per Representation outside the resolution budget.
		childLevel := level
		if (elemHasXMLBase || len(rewrittenBases) != 0) && !dashBasesEqual(level.urls, childBases) {
			childLevel = &dashBaseLevel{urls: childBases}
		}
		if name == "MPD" && len(rewrittenBases) == 0 {
			// The synthesized base keeps the document path so a query-only
			// reference (?segment=...) resolves against the manifest itself,
			// while ordinary relative segments still resolve against its
			// directory per RFC 3986.
			local, err := proxyURL(bases[0])
			if err != nil {
				return err
			}
			start := dashQualifiedStart(xml.StartElement{Name: xml.Name{Space: elem.start.Name.Space, Local: "BaseURL"}})
			if err := enc.EncodeElement(local, start); err != nil {
				return err
			}
		}

		// Carry the raw declarations to Representation scope. This lets a
		// sibling resolve the original reference with its own accumulated bases.
		var localAddressing map[string]*dashElement
		if name == "MPD" || name == "Period" || name == "AdaptationSet" || name == "Representation" {
			for _, tok := range elem.children {
				if child, ok := tok.(*dashElement); ok && dashAddressingElement(child.start.Name.Local) {
					if localAddressing == nil {
						localAddressing = make(map[string]*dashElement)
					}
					localAddressing[child.start.Name.Local] = child
				}
			}
		}
		replacements := make(map[*dashElement]*dashElement)
		var additions []*dashElement
		if name == "Representation" {
			// Skip the inherited-base comparison entirely when no ancestor
			// declaration carried down to this Representation.
			for _, kind := range [...]string{"SegmentBase", "SegmentList", "SegmentTemplate"} {
				local := localAddressing[kind]
				if local == nil && len(localAddressing) != 0 {
					continue
				}
				rebase := slices.ContainsFunc(inherited, func(declaration dashAddressing) bool {
					if declaration.elem.start.Name.Local != kind || !declaration.needsBase {
						return false
					}
					if declaration.level == childLevel {
						// The effective bases never changed between the
						// declaration and this Representation.
						return false
					}
					return !slices.Equal(declaration.level.baseStrings(), childLevel.baseStrings())
				})
				if !rebase {
					continue
				}
				merged := local
				for _, declaration := range inherited {
					if declaration.elem.start.Name.Local == kind {
						merged = mergeDASHAddressing(merged, declaration.elem)
					}
				}
				if local != nil {
					replacements[local] = merged
				} else {
					additions = append(additions, merged)
				}
			}
		} else if len(localAddressing) != 0 {
			nearest := make([]dashAddressing, 0, len(localAddressing)+len(inherited))
			for kind, child := range localAddressing {
				needsBase := dashAddressingDeps(child)
				nearest = append(nearest, dashAddressing{child, childLevel, needsBase})
				for _, declaration := range inherited {
					if declaration.elem.start.Name.Local == kind {
						nearest = append(nearest, declaration)
					}
				}
			}
			inherited = nearest
		}

		for _, tok := range elem.children {
			if child, ok := tok.(*dashElement); ok {
				if rewritten, ok := rewrittenBases[child]; ok {
					if err := enc.EncodeElement(rewritten.value, rewritten.start); err != nil {
						return err
					}
					continue
				}
				if merged := replacements[child]; merged != nil {
					child = merged
				}
				if err := writeElement(child, childLevel, elemDocBase, inherited); err != nil {
					return err
				}
			} else if err := enc.EncodeToken(tok); err != nil {
				return err
			}
		}
		for _, child := range additions {
			if err := writeElement(child, childLevel, elemDocBase, nil); err != nil {
				return err
			}
		}
		return enc.EncodeToken(start.End())
	}
	for _, tok := range document {
		if elem, ok := tok.(*dashElement); ok {
			if err := writeElement(elem, &dashBaseLevel{urls: []*url.URL{origin}}, origin, nil); err != nil {
				return nil, err
			}
		} else if err := enc.EncodeToken(tok); err != nil {
			return nil, err
		}
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return nil, context.Canceled
	}
	if err := batch.Commit(); err != nil {
		return nil, err
	}
	s.dashScopes.publish(tokens, persistent)
	return out.Bytes(), nil
}

func dashDocumentIsFragment(document []xml.Token) bool {
	for _, tok := range document {
		elem, ok := tok.(*dashElement)
		if !ok {
			continue
		}
		return elem.start.Name.Local != "MPD" && dashRoot(elem.start.Name.Local, true)
	}
	return false
}

func dashDocumentMPDType(document []xml.Token) dashMPDType {
	for _, tok := range document {
		elem, ok := tok.(*dashElement)
		if !ok {
			continue
		}
		if elem.start.Name.Local != "MPD" {
			return dashMPDUnknown
		}
		for _, attr := range elem.start.Attr {
			if attr.Name == (xml.Name{Local: "type"}) {
				switch attr.Value {
				case "static":
					return dashMPDStatic
				case "dynamic":
					return dashMPDDynamic
				default:
					return dashMPDUnknown
				}
			}
		}
		return dashMPDStatic // MPD@type defaults to static.
	}
	return dashMPDUnknown
}

func dashURLAttribute(element, attr string) bool {
	switch element {
	case "SegmentTemplate":
		return attr == "media" || attr == "initialization" || attr == "index"
	case "SegmentURL":
		return attr == "media" || attr == "index"
	case "Initialization", "RepresentationIndex", "BitstreamSwitching":
		return attr == "sourceURL"
	}
	return false
}

// dashDirectUTCTiming reports whether a UTCTiming element carries its clock
// inline with a parseable timestamp (ISO/IEC 23009-1 §5.8.4.11). Any other
// scheme, including HTTP ISO/xsdate/head/NTP, NTP and unknown values, makes the
// client fetch an external clock source that this relay never validated.
func dashDirectUTCTiming(start xml.StartElement) bool {
	var scheme, value string
	for _, attr := range start.Attr {
		// Only unprefixed attributes name the scheme and value. A namespaced
		// attribute such as x:schemeIdUri is foreign metadata and must not
		// shadow an unprefixed external clock URL the client would contact.
		if attr.Name.Space != "" {
			continue
		}
		switch attr.Name.Local {
		case "schemeIdUri":
			scheme = strings.TrimSpace(attr.Value)
		case "value":
			value = strings.TrimSpace(attr.Value)
		}
	}
	if !strings.EqualFold(scheme, dashDirectUTCTimingScheme) || value == "" {
		return false
	}
	for _, layout := range [...]string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999"} {
		if _, err := time.Parse(layout, value); err == nil {
			return true
		}
	}
	return false
}

func isDASHXLink(stack []*dashElement, prefix string) bool {
	if prefix == "" {
		return false
	}
	for i := len(stack) - 1; i >= 0; i-- {
		for _, attr := range stack[i].start.Attr {
			if attr.Name.Space == "xmlns" && attr.Name.Local == prefix {
				return attr.Value == dashXLinkNamespace
			}
		}
	}
	return false
}

// RawToken preserves the namespace prefixes, including those used by
// attributes that aren't rewritten. Encode the qualified names verbatim.
func dashQualifiedName(name xml.Name) xml.Name {
	if name.Space != "" {
		return xml.Name{Local: name.Space + ":" + name.Local}
	}
	return name
}

func dashQualifiedStart(start xml.StartElement) xml.StartElement {
	start.Name = dashQualifiedName(start.Name)
	start.Attr = slices.Clone(start.Attr)
	for i := range start.Attr {
		start.Attr[i].Name = dashQualifiedName(start.Attr[i].Name)
	}
	return start
}

func (e *dashElement) urlText() (string, error) {
	var value strings.Builder
	for _, tok := range e.children {
		switch t := tok.(type) {
		case xml.CharData:
			value.Write(t)
		case xml.Comment:
		default:
			return "", errDASHManifest
		}
	}
	return value.String(), nil
}
