package dlna

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	utf8BOM       = "\xef\xbb\xbf"
	soapNamespace = "http://schemas.xmlsoap.org/soap/envelope/"
	soapPrefix    = xml.Header + `<s:Envelope xmlns:s="` + soapNamespace +
		`" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`
	soapSuffix     = `</s:Body></s:Envelope>`
	httpProtocol   = "http-get:*:video/*:DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000"
	rtspProtocol   = "rtsp-rtp-udp:*:video/*:*"
	commandTimeout = 8 * time.Second
)

func BuildDIDLLite(title, streamURL string) string {
	protocol := httpProtocol
	class := "object.item.videoItem"
	scheme, _, _ := strings.Cut(streamURL, ":")
	switch strings.ToLower(scheme) {
	case "rtsp", "rtp", "udp":
		protocol = rtspProtocol
	}
	if mime := castAudioMIME(streamURL); mime != "" {
		protocol = strings.Replace(protocol, "video/*", mime, 1)
		class = "object.item.audioItem.audioBroadcast"
	}

	return `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"
           xmlns:dc="http://purl.org/dc/elements/1.1/"
           xmlns:sec="http://www.sec.co.kr/"
           xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/">
  <item id="f-0" parentID="0" restricted="0">
    <dc:title>` + escapeXML(title) + `</dc:title>
    <dc:creator>APTV</dc:creator>
    <upnp:class>` + class + `</upnp:class>
    <res protocolInfo="` + protocol + `">` + escapeXML(streamURL) + `</res>
  </item>
</DIDL-Lite>`
}

func castAudioMIME(streamURL string) string {
	u, err := url.Parse(streamURL)
	if err != nil {
		return ""
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".mp3", ".mp2", ".mpa":
		return "audio/mpeg"
	case ".aac", ".adts":
		return "audio/aac"
	case ".m4a", ".m4b":
		return "audio/mp4"
	case ".ogg", ".oga", ".opus":
		return "audio/ogg"
	case ".flac":
		return "audio/flac"
	case ".wav":
		return "audio/wav"
	case ".wma":
		return "audio/x-ms-wma"
	default:
		return ""
	}
}

func BuildSOAPEnvelope(serviceType, action, bodyXML string) []byte {
	const open, namespace, bodyStart, close = "<u:", ` xmlns:u="`, `">`, "</u:"
	var buf bytes.Buffer
	buf.Grow(len(soapPrefix) + len(soapSuffix) + len(open) + len(namespace) + len(bodyStart) + len(close) +
		len(serviceType) + len(action)*2 + len(bodyXML) + 1)
	buf.WriteString(soapPrefix)
	buf.WriteString(open)
	buf.WriteString(action)
	buf.WriteString(namespace)
	_ = xml.EscapeText(&buf, []byte(serviceType))
	buf.WriteString(bodyStart)
	buf.WriteString(bodyXML)
	buf.WriteString(close)
	buf.WriteString(action)
	buf.WriteByte('>')
	buf.WriteString(soapSuffix)
	return buf.Bytes()
}

func soapEnvelope(body string) []byte {
	return []byte(soapPrefix + body + soapSuffix)
}

func escapeXML(value string) string {
	var escaped strings.Builder
	_ = xml.EscapeText(&escaped, []byte(value))
	return escaped.String()
}

func soapArgument(name, value string) string {
	return "<" + name + ">" + escapeXML(value) + "</" + name + ">"
}

type soapElement struct {
	XMLName xml.Name
	Inner   string
	// Element is the action (or Fault) element of the already-validated strict
	// XML tree. Callers decode arguments and response values from it instead of
	// reparsing Inner with encoding/xml, whose name tables reject valid XML 1.0
	// Fifth Edition names.
	Element *strictXMLElement
}

// decodeSOAP validates one SOAP 1.1 envelope with the package's strict XML 1.0
// Fifth Edition + Namespaces 1.0 reader and returns the single action (or
// Fault) element inside Body. Real renderers have shipped envelopes with
// alternate prefixes, default or SOAP 1.2 namespaces, or no envelope namespace
// at all, so Envelope is matched by local name and Header/Body are structural
// children in the Envelope's own namespace. Prefixes must be declared: an
// undeclared `<x:Body>` is rejected. The envelope grammar is SOAP 1.1 §4: an
// optional Header (at most one, first), the required Body (exactly one), and
// optional extension elements only after Body. Header entries and post-Body
// extensions must be namespace-qualified.
func decodeSOAP(body []byte) (soapElement, error) {
	bom := bytes.HasPrefix(body, []byte(utf8BOM))
	if bom {
		body = body[len(utf8BOM):]
	}
	doc, err := parseStrictXMLWithOptions(body, strictXMLOptions{
		// SOAP 1.1 §3 forbids processing instructions anywhere in the message;
		// the strict reader still accepts a valid leading XML declaration.
		forbidProcInst: true,
		bom:            bom,
	})
	if err != nil {
		return soapElement{}, err
	}
	root := doc.Root
	if root.Local != "Envelope" {
		return soapElement{}, fmt.Errorf("expected SOAP Envelope root element, got %s", root.Local)
	}
	if err := validateSOAPEnvelopeAttributes(root); err != nil {
		return soapElement{}, err
	}
	envelopeNamespace := root.Name.Space

	var (
		headerSeen bool
		bodySeen   bool
		bodyElem   *strictXMLElement
	)
	for _, node := range root.Nodes {
		switch node.Kind {
		case strictXMLNodeText:
			if !isXMLWhitespaceString(node.Data) {
				return soapElement{}, fmt.Errorf("unexpected character data in SOAP Envelope")
			}
		case strictXMLNodeComment:
			// Comments carry no SOAP semantics; the strict reader already
			// validated their characters.
		case strictXMLNodeProcInst:
			return soapElement{}, fmt.Errorf("unexpected processing instruction in SOAP Envelope")
		case strictXMLNodeElement:
			child := node.Element
			switch {
			case child.Name.Space == envelopeNamespace && child.Local == "Header":
				if headerSeen || bodySeen {
					return soapElement{}, fmt.Errorf("SOAP Header must appear once before Body")
				}
				headerSeen = true
				if err := validateSOAPHeader(child, envelopeNamespace); err != nil {
					return soapElement{}, err
				}
			case child.Name.Space == envelopeNamespace && child.Local == "Body":
				if bodySeen {
					return soapElement{}, fmt.Errorf("SOAP envelope contains multiple Body elements")
				}
				bodySeen = true
				bodyElem = child
			default:
				if !bodySeen {
					return soapElement{}, fmt.Errorf("unexpected SOAP envelope child %s before Body", child.Local)
				}
				// SOAP 1.1 §4: extensions follow Body and are namespace-qualified.
				if child.Name.Space == "" {
					return soapElement{}, fmt.Errorf("SOAP envelope extension element %s is not namespace-qualified", child.Local)
				}
			}
		}
	}
	if bodyElem == nil {
		return soapElement{}, fmt.Errorf("SOAP envelope missing Body element")
	}

	var (
		element   soapElement
		elemCount int
	)
	for _, node := range bodyElem.Nodes {
		switch node.Kind {
		case strictXMLNodeText:
			if !isXMLWhitespaceString(node.Data) {
				return soapElement{}, fmt.Errorf("unexpected character data in SOAP Body")
			}
		case strictXMLNodeComment:
		case strictXMLNodeProcInst:
			return soapElement{}, fmt.Errorf("unexpected processing instruction in SOAP Body")
		case strictXMLNodeElement:
			elemCount++
			if elemCount > 1 {
				return soapElement{}, fmt.Errorf("expected one SOAP body element")
			}
			element = soapElement{
				XMLName: node.Element.Name,
				Inner:   node.Element.rawInnerXML(),
				Element: node.Element,
			}
		}
	}
	if elemCount != 1 {
		return soapElement{}, fmt.Errorf("expected one SOAP body element")
	}
	return element, nil
}

// soapNextActor is the SOAP 1.1 predefined actor URI. A header entry carrying
// this actor (or no actor at all) is addressed to the ultimate receiver.
const soapNextActor = "http://schemas.xmlsoap.org/soap/actor/next"

// validateSOAPEnvelopeAttributes enforces SOAP 1.1 §4: an Envelope may carry
// namespace declarations and namespace-qualified attributes, but no unqualified
// attribute. encodingStyle is normally prefixed with the envelope prefix.
func validateSOAPEnvelopeAttributes(envelope *strictXMLElement) error {
	for _, attr := range envelope.Attrs {
		switch {
		case attr.Name.Space == "xmlns":
			continue
		case attr.Name.Space == "" && attr.Name.Local == "xmlns":
			continue
		case attr.Name.Space == "":
			return fmt.Errorf("SOAP Envelope attribute %s is not namespace-qualified", attr.Local)
		}
	}
	return nil
}

// validateSOAPHeader enforces SOAP 1.1 §4 on the Header element's immediate
// children: header entries are namespace-qualified elements, and only XML
// whitespace may appear beside them. A mandatory entry (s:mustUnderstand="1")
// addressed to this node cannot be ignored (§4.2.3), so it is reported as a
// soapMustUnderstandError; an invalid mustUnderstand value is rejected too.
func validateSOAPHeader(header *strictXMLElement, envelopeNamespace string) error {
	for _, node := range header.Nodes {
		switch node.Kind {
		case strictXMLNodeText:
			if !isXMLWhitespaceString(node.Data) {
				return fmt.Errorf("unexpected character data in SOAP Header")
			}
		case strictXMLNodeElement:
			entry := node.Element
			if entry.Name.Space == "" {
				return fmt.Errorf("SOAP header entry %s is not namespace-qualified", entry.Local)
			}
			mustUnderstand, present := soapHeaderAttribute(entry, envelopeNamespace, "mustUnderstand")
			if !present {
				continue
			}
			switch mustUnderstand {
			case "0":
				continue
			case "1":
				actor, _ := soapHeaderAttribute(entry, envelopeNamespace, "actor")
				if actor == "" || actor == soapNextActor {
					return &soapMustUnderstandError{
						Entry:  entry.Local,
						Reason: "unsupported mandatory header entry",
					}
				}
			default:
				return &soapMustUnderstandError{
					Entry:  entry.Local,
					Reason: fmt.Sprintf("invalid mustUnderstand value %q", mustUnderstand),
				}
			}
		case strictXMLNodeProcInst:
			return fmt.Errorf("unexpected processing instruction in SOAP Header")
		}
	}
	return nil
}

// soapHeaderAttribute returns the SOAP header attribute with the given local
// name. SOAP 1.1 qualifies header attributes with the envelope namespace; the
// receiver also accepts the canonical SOAP namespace when an envelope omitted
// its own namespace for compatibility with real renderers.
func soapHeaderAttribute(entry *strictXMLElement, envelopeNamespace, local string) (string, bool) {
	for _, attr := range entry.Attrs {
		if attr.Local != local {
			continue
		}
		if attr.Name.Space == soapNamespace || (envelopeNamespace != "" && attr.Name.Space == envelopeNamespace) {
			return attr.Value, true
		}
	}
	return "", false
}

// soapArgumentValues decodes the action element's direct child elements as SOAP
// arguments straight from the strict XML tree. The request was already fully
// validated, so any name the strict reader accepted (including XML 1.0 Fifth
// Edition names that encoding/xml rejects) decodes here.
func soapArgumentValues(action *strictXMLElement) (map[string]string, error) {
	if action == nil {
		return nil, fmt.Errorf("SOAP action element is missing")
	}
	args := make(map[string]string, len(action.Nodes))
	for _, node := range action.Nodes {
		switch node.Kind {
		case strictXMLNodeText:
			if !isXMLWhitespaceString(node.Data) {
				return nil, fmt.Errorf("unexpected character data in SOAP action")
			}
		case strictXMLNodeComment:
			// Comments carry no argument value.
		case strictXMLNodeProcInst:
			return nil, fmt.Errorf("unexpected processing instruction in SOAP action")
		case strictXMLNodeElement:
			arg := node.Element
			if _, exists := args[arg.Local]; exists {
				return nil, fmt.Errorf("duplicate SOAP argument %s", arg.Local)
			}
			// InstanceID is a scalar ui4. A malformed argument that nests child
			// elements under it is not a valid ui4, even if one child happens to
			// contain a number.
			if arg.Local == "InstanceID" && hasElementNode(arg) {
				return nil, fmt.Errorf("SOAP argument InstanceID must be scalar character data")
			}
			args[arg.Local] = arg.textContent()
		}
	}
	return args, nil
}

// hasElementNode reports whether the element has a direct child element.
func hasElementNode(element *strictXMLElement) bool {
	for _, node := range element.Nodes {
		if node.Kind == strictXMLNodeElement {
			return true
		}
	}
	return false
}

// validXMLDecl validates a raw XML declaration token against XML 1.0 §2.8:
//
//	XMLDecl      ::= '<?xml' VersionInfo EncodingDecl? SDDecl? S? '?>'
//	VersionInfo  ::= S 'version' Eq ("'" '1.0' "'" | '"' '1.0' '"')
//	EncodingDecl ::= S 'encoding' Eq ('"' EncName '"' | "'" EncName "'")
//	EncName      ::= [A-Za-z] ([A-Za-z0-9._] | '-')*
//	SDDecl       ::= S 'standalone' Eq ("'" ('yes' | 'no') "'" | '"' ('yes' | 'no') '"')
//	Eq           ::= S? '=' S?
func validXMLDecl(raw []byte) bool {
	if !bytes.HasPrefix(raw, []byte("<?xml")) || !bytes.HasSuffix(raw, []byte("?>")) {
		return false
	}
	rest := raw[len("<?xml") : len(raw)-len("?>")]

	rest, hasSpace := consumeXMLSpace(rest)
	if !hasSpace || !bytes.HasPrefix(rest, []byte("version")) {
		return false
	}
	version, rest, ok := parseXMLDeclAttrValue(rest[len("version"):])
	if !ok || string(version) != "1.0" {
		return false
	}

	rest, hasSpace = consumeXMLSpace(rest)
	if len(rest) == 0 {
		return true
	}
	if !hasSpace {
		return false
	}
	if bytes.HasPrefix(rest, []byte("encoding")) {
		enc, after, ok := parseXMLDeclAttrValue(rest[len("encoding"):])
		if !ok || !validXMLEncName(enc) {
			return false
		}
		rest, hasSpace = consumeXMLSpace(after)
		if len(rest) == 0 {
			return true
		}
		if !hasSpace {
			return false
		}
	}
	if bytes.HasPrefix(rest, []byte("standalone")) {
		sd, after, ok := parseXMLDeclAttrValue(rest[len("standalone"):])
		if !ok || (string(sd) != "yes" && string(sd) != "no") {
			return false
		}
		rest, _ = consumeXMLSpace(after)
		return len(rest) == 0
	}
	return false
}

func consumeXMLSpace(b []byte) ([]byte, bool) {
	i := 0
	for i < len(b) && (b[i] == 0x20 || b[i] == 0x09 || b[i] == 0x0A || b[i] == 0x0D) {
		i++
	}
	return b[i:], i > 0
}

func parseXMLDeclAttrValue(b []byte) (value, rest []byte, ok bool) {
	b, _ = consumeXMLSpace(b)
	if len(b) == 0 || b[0] != '=' {
		return nil, nil, false
	}
	b = b[1:]
	b, _ = consumeXMLSpace(b)
	if len(b) < 2 || (b[0] != '"' && b[0] != '\'') {
		return nil, nil, false
	}
	quote := b[0]
	end := bytes.IndexByte(b[1:], quote)
	if end < 0 {
		return nil, nil, false
	}
	return b[1 : 1+end], b[2+end:], true
}

func validXMLEncName(enc []byte) bool {
	if len(enc) == 0 || !isASCIIAlpha(enc[0]) {
		return false
	}
	for _, b := range enc[1:] {
		if !isASCIIAlpha(b) && (b < '0' || b > '9') && b != '.' && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

// soapMustUnderstandError reports a SOAP 1.1 §4.2.3 failure: a Header entry
// marked mandatory (s:mustUnderstand="1") is addressed to this receiver but is
// not supported, or the mustUnderstand value itself is invalid.
type soapMustUnderstandError struct {
	Entry  string
	Reason string
}

func (e *soapMustUnderstandError) Error() string {
	return fmt.Sprintf("SOAP header entry %q: %s", e.Entry, e.Reason)
}

// SOAPFault contains the error returned by a UPnP control service.
type SOAPFault struct {
	Code        int
	Description string
}

func (f *SOAPFault) Error() string {
	return fmt.Sprintf("UPnP error %d: %s", f.Code, f.Description)
}

var remoteLANClient = NewLANHTTPClient()

// Discovery keeps its own pool and can fetch explicitly selected loopback
// descriptions. Resolved addresses still go through the LAN dial guard.
var directLANClient = newLANHTTPClient(16, true)

var (
	errDisallowedLANHost = errors.New("UPnP HTTP target is not a LAN-reachable host")
	errNoLANAddress      = errors.New("UPnP HTTP target has no LAN-reachable address")
)

type localSOAPHostKey struct{}

// lanPeerPinKey carries the verified discovery PeerLink for the HTTP
// transport's dial guard. Discovery sets it only after it has proved the
// LOCATION hostname or literal address names that peer, so a hostname renderer
// is dialed at the verified peer address while the request keeps its hostname
// in the HTTP Host header and TLS ServerName. The pin is also the connection
// pool key: two peers never share a pooled connection.
type lanPeerPinKey struct{}

// withPeerLink returns ctx carrying link as the verified peer pin.
func withPeerLink(ctx context.Context, link PeerLink) context.Context {
	if !link.IsValid() {
		return ctx
	}
	return context.WithValue(ctx, lanPeerPinKey{}, link)
}

// peerLinkFromContext returns the verified peer pin carried by ctx.
func peerLinkFromContext(ctx context.Context) (PeerLink, bool) {
	link, ok := ctx.Value(lanPeerPinKey{}).(PeerLink)
	return link, ok && link.IsValid()
}

// peerLinkAllowed reports whether a pin may be dialed at all. Usable Auto-IP
// hosts are allowed only while the link carries the verified Auto-IP scope
// (ingress interface and its local address), while the reserved /24 ranges and
// the cloud metadata endpoint stay blocked.
func peerLinkAllowed(link PeerLink) bool {
	addr := link.Addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return false
	}
	if addr.IsLoopback() {
		return true
	}
	if isAutoIPAddr(addr) {
		// A link-local destination alone never proves which interface the
		// connection would leave through, so the exemption needs the verified
		// scope recorded at discovery time.
		return link.AutoIPScoped()
	}
	return dlnaHostAllowed(addr.String(), false)
}

// lanDialTimeout bounds both the TCP dial and the pre-dial DNS lookup.
const lanDialTimeout = 4 * time.Second

const (
	// peerTransportIdleTimeout retires an idle connection of a pinned peer, so
	// a pool entry never keeps a dead peer's socket open for the client's
	// lifetime.
	peerTransportIdleTimeout = 30 * time.Second
	// peerTransportMaxEntries bounds one pinned transport pool. The least
	// recently used entry is evicted (and its idle connections closed) beyond
	// the cap, so a long-lived client cannot grow the map without limit.
	peerTransportMaxEntries = 32
)

// NewLANHTTPClient creates a pooled transport for discovered LAN renderers.
// It bypasses environment proxies and filters DNS results at dial time. Each
// verified peer pin gets its own connection pool, so a pooled connection for
// one peer can never answer a request for another.
func NewLANHTTPClient() *http.Client {
	return newLANHTTPClient(4, false)
}

func newLANHTTPClient(maxIdleConnsPerHost int, allowLoopbackLiteral bool) *http.Client {
	return &http.Client{Transport: newPinPoolTransport(maxIdleConnsPerHost, allowLoopbackLiteral)}
}

// pinPoolTransport routes each request to a bounded, package-owned transport
// dedicated to its verified peer pin. http.Transport pools connections by URL
// host:port only, so sharing one transport between two pins for the same
// hostname would hand a connection dialed for the first peer to a request
// pinned to the second.
type pinPoolTransport struct {
	dialer               *net.Dialer
	maxIdleConnsPerHost  int
	allowLoopbackLiteral bool

	mu       sync.Mutex
	unpinned *http.Transport
	pinned   map[string]*pinnedTransportEntry
	order    []string // LRU order: oldest first
}

// pinnedTransportEntry is one pooled transport keyed by the full PeerLink.
type pinnedTransportEntry struct {
	key       string
	link      PeerLink
	transport *http.Transport
	evicted   bool
	active    int
}

func newPinPoolTransport(maxIdleConnsPerHost int, allowLoopbackLiteral bool) *pinPoolTransport {
	return &pinPoolTransport{
		dialer:               &net.Dialer{Timeout: lanDialTimeout, KeepAlive: 15 * time.Second},
		maxIdleConnsPerHost:  maxIdleConnsPerHost,
		allowLoopbackLiteral: allowLoopbackLiteral,
	}
}

// pinAwareTransport marks a transport that already isolates pinned peers.
func (*pinPoolTransport) pinAwareTransport() {}

func (t *pinPoolTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	link, ok := peerLinkFromContext(req.Context())
	if !ok {
		return t.unpinnedTransport().RoundTrip(req)
	}
	return t.roundTripPinned(link, req)
}

func (t *pinPoolTransport) CloseIdleConnections() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.unpinned != nil {
		t.unpinned.CloseIdleConnections()
	}
	for _, entry := range t.pinned {
		entry.transport.CloseIdleConnections()
	}
}

func (t *pinPoolTransport) unpinnedTransport() *http.Transport {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.unpinned == nil {
		perHost := max(t.maxIdleConnsPerHost, 1)
		t.unpinned = &http.Transport{
			IdleConnTimeout:     peerTransportIdleTimeout,
			MaxIdleConns:        max(perHost*peerTransportMaxEntries, 16),
			MaxIdleConnsPerHost: perHost,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return dialLANContext(ctx, network, address, t.dialer.DialContext, t.allowLoopbackLiteral)
			},
		}
	}
	return t.unpinned
}

// transportFor returns a package-owned RoundTripper pinned to link. It acquires
// the current pool entry per hop rather than holding a stale entry pointer
// across redirects, so an evicted entry can never be reopened outside pool
// cleanup.
func (t *pinPoolTransport) transportFor(link PeerLink) http.RoundTripper {
	return &pinnedPeerTransport{pool: t, link: link}
}

// roundTripPinned acquires the current pool entry for link, tracks its active
// lifetime through resp.Body.Close, and closes idle sockets if the entry was
// evicted while in use.
func (t *pinPoolTransport) roundTripPinned(link PeerLink, req *http.Request) (*http.Response, error) {
	if !peerLinkAllowed(link) {
		return nil, errDisallowedLANHost
	}
	entry := t.acquireEntry(link)
	resp, err := entry.transport.RoundTrip(req)
	if err != nil {
		t.releaseFailed(entry, err)
		t.releaseEntry(entry)
		return nil, err
	}
	if resp == nil || resp.Body == nil {
		t.releaseEntry(entry)
		return resp, nil
	}
	resp.Body = &cleanupReadCloser{
		ReadCloser: resp.Body,
		onClose: func() {
			t.releaseEntry(entry)
		},
	}
	return resp, nil
}

func (t *pinPoolTransport) acquireEntry(link PeerLink) *pinnedTransportEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := t.entryLocked(link)
	entry.active++
	return entry
}

func (t *pinPoolTransport) releaseEntry(entry *pinnedTransportEntry) {
	t.mu.Lock()
	if entry.active > 0 {
		entry.active--
	}
	shouldClose := entry.evicted && entry.active == 0
	t.mu.Unlock()
	if shouldClose {
		entry.transport.CloseIdleConnections()
	}
}

func (t *pinPoolTransport) closeIdleFor(link PeerLink) {
	key := link.dedupKey()
	t.mu.Lock()
	entry := t.pinned[key]
	t.mu.Unlock()
	if entry != nil {
		entry.transport.CloseIdleConnections()
	}
}

func (t *pinPoolTransport) entryLocked(link PeerLink) *pinnedTransportEntry {
	key := link.dedupKey()
	if entry, ok := t.pinned[key]; ok {
		t.touchLocked(key)
		return entry
	}
	if t.pinned == nil {
		t.pinned = make(map[string]*pinnedTransportEntry)
	}
	entry := &pinnedTransportEntry{
		key:       key,
		link:      link,
		transport: newPinnedPeerTransport(link, t.dialer, t.maxIdleConnsPerHost),
	}
	t.pinned[key] = entry
	t.order = append(t.order, key)
	for len(t.order) > peerTransportMaxEntries {
		t.evictLocked(t.order[0])
	}
	return entry
}

func (t *pinPoolTransport) touchLocked(key string) {
	for i, candidate := range t.order {
		if candidate == key {
			copy(t.order[i:], t.order[i+1:])
			t.order[len(t.order)-1] = key
			return
		}
	}
	t.order = append(t.order, key)
}

func (t *pinPoolTransport) evictLocked(key string) {
	if entry, ok := t.pinned[key]; ok {
		delete(t.pinned, key)
		entry.evicted = true
		entry.transport.CloseIdleConnections()
	}
	for i, candidate := range t.order {
		if candidate == key {
			t.order = append(t.order[:i], t.order[i+1:]...)
			break
		}
	}
}

// releaseFailed drops the entry of a failed dial, so an unreachable peer does
// not occupy the bounded pool or keep a broken transport cached.
func (t *pinPoolTransport) releaseFailed(entry *pinnedTransportEntry, err error) {
	if err == nil || !isPinnedDialFailure(err) {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if current, ok := t.pinned[entry.key]; ok && current == entry {
		t.evictLocked(entry.key)
	}
}

// isPinnedDialFailure reports whether err is a TCP dial failure as opposed to
// an HTTP or body error on an established connection.
func isPinnedDialFailure(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// pinnedPeerTransport is the RoundTripper bound to one verified PeerLink. It
// acquires the current pool entry on every hop so eviction between redirect
// hops never reopens an evicted transport outside pool cleanup.
type pinnedPeerTransport struct {
	pool *pinPoolTransport
	link PeerLink
}

func (t *pinnedPeerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.pool.roundTripPinned(t.link, req)
}

func (t *pinnedPeerTransport) CloseIdleConnections() {
	t.pool.closeIdleFor(t.link)
}

// cleanupReadCloser runs onClose once after the underlying body closes.
type cleanupReadCloser struct {
	io.ReadCloser
	once    sync.Once
	onClose func()
}

func (c *cleanupReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.once.Do(c.onClose)
	return err
}

// newPinnedPeerTransport builds the package-owned transport for one verified
// link. Its dialer is shared state: the source address and egress interface of
// link are applied here for every pinned path. MaxIdleConns caps total idle
// sockets for this entry across all hostnames and ports.
func newPinnedPeerTransport(link PeerLink, base *net.Dialer, maxIdleConnsPerHost int) *http.Transport {
	dialer := peerDialerForLink(base, link)
	maxIdle := max(maxIdleConnsPerHost, 1)
	return &http.Transport{
		IdleConnTimeout:     peerTransportIdleTimeout,
		MaxIdleConns:        maxIdle,
		MaxIdleConnsPerHost: maxIdle,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return dialPeerLink(ctx, network, address, link, dialer.DialContext)
		},
	}
}

// peerDialerForLink returns the single dialer configuration shared by every
// pinned path: it binds the local source address and, when an ingress interface
// is recorded, the egress interface of link. Binding fails closed if the
// requested interface cannot be bound.
func peerDialerForLink(base *net.Dialer, link PeerLink) *net.Dialer {
	dialer := *base
	if link.LocalAddr.IsValid() {
		local := link.LocalAddr.Unmap()
		tcpAddr := &net.TCPAddr{IP: net.IP(local.AsSlice())}
		if local.Is6() && local.IsLinkLocalUnicast() && link.Interface != "" {
			tcpAddr.Zone = link.Interface
		}
		dialer.LocalAddr = tcpAddr
	}
	if link.Interface != "" || link.InterfaceIndex > 0 {
		bindPeerDialerToInterface(&dialer, link.Interface, link.InterfaceIndex)
	}
	return &dialer
}

// enforcedPeerPool is the package-owned bounded connection pool used whenever
// a caller supplies an ordinary http.Client. Every request carrying a verified
// pin is sent through a transport built here, never through the caller's
// RoundTripper: an arbitrary transport may dial or proxy anywhere regardless
// of the URL it is handed.
var enforcedPeerPool = newPinPoolTransport(4, false)

// enforcePeerPinnedClient returns a client that binds the entire exchange
// (including every redirect hop) to the verified peer pin carried by ctx. Even
// if a caller CheckRedirect hook replaces req.Context(), the exchange transport
// still dials the original pin and preserves the caller's deadline and
// cancellation.
func enforcePeerPinnedClient(ctx context.Context, client *http.Client) *http.Client {
	if client == nil {
		client = remoteLANClient
	}
	link, ok := peerLinkFromContext(ctx)
	if !ok || !link.IsValid() {
		return client
	}
	enforced := *client
	transport := client.Transport
	usingDefaultTransport := transport == nil
	if usingDefaultTransport {
		// A nil Transport uses DefaultTransport in net/http. Only inherit
		// options from a standard transport when using that default.
		if tr, ok := http.DefaultTransport.(*http.Transport); ok {
			transport = tr
		}
	}
	var inner http.RoundTripper
	switch tr := transport.(type) {
	case *pinPoolTransport:
		inner = tr.transportFor(link)
	case interface{ pinAwareTransport() }:
		inner = transport
	case *http.Transport:
		var stockProtocols bool
		if tr != nil {
			// Synchronize with net/http.Transport's lazy HTTP/2 initialization
			// before reading its TLS and protocol settings.
			clone := tr.Clone()
			stockProtocols = usingDefaultTransport && tr == stockDefaultTransport &&
				defaultTransportHasStockProtocols(tr, clone)
		}
		if usingDefaultTransport && (stockProtocols || !defaultTransportHasCustomProtocols(tr)) {
			inner = enforcedPeerPool.transportFor(link)
			break
		}
		switch {
		case hasCustomPinnedTransportOptions(tr) || usingDefaultTransport:
			// Preserve caller-supplied safe transport options (TLS config,
			// protocol/HTTP2 settings, timeouts, keep-alive and limits) on a
			// package-owned pinned transport that is closed after the exchange,
			// so a per-request clone never strands idle connections or adopts
			// arbitrary dialers/proxies. A replaced http.DefaultTransport with
			// explicit TLS or protocol settings takes this path even when the
			// remaining fields match the stock defaults.
			inner = &singleUsePinnedTransport{
				transport: newPinnedTransportFrom(link, tr),
			}
		default:
			inner = enforcedPeerPool.transportFor(link)
		}
	default:
		inner = enforcedPeerPool.transportFor(link)
	}
	enforced.Transport = &exchangePinnedTransport{
		inner:     inner,
		callerCtx: ctx,
		link:      link,
	}
	return &enforced
}

var stockDefaultTransport, _ = http.DefaultTransport.(*http.Transport)

// Use an independent default to distinguish net/http's lazy HTTP/2 settings
// from configuration added to the original transport by a caller.
var initializedStockProtocols = sync.OnceValue(func() *http.Transport {
	tr := &http.Transport{ForceAttemptHTTP2: true}
	_ = tr.Clone()
	return tr
})

func defaultTransportHasStockProtocols(tr, clone *http.Transport) bool {
	stock := initializedStockProtocols()
	return tr.ForceAttemptHTTP2 == stock.ForceAttemptHTTP2 &&
		tr.Protocols == nil && tr.DialTLS == nil && tr.DialTLSContext == nil &&
		reflect.DeepEqual(clone.TLSClientConfig, stock.TLSClientConfig) &&
		reflect.DeepEqual(clone.HTTP2, stock.HTTP2) &&
		(tr.TLSNextProto == nil) == (stock.TLSNextProto == nil) &&
		maps.EqualFunc(tr.TLSNextProto, stock.TLSNextProto, func(a, b func(string, *tls.Conn) http.RoundTripper) bool {
			return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
		})
}

// defaultTransportHasCustomProtocols reports whether a transport installed as
// http.DefaultTransport carries explicit TLS trust/identity or protocol
// selection configuration that the shared pool would discard. A replacement
// may request HTTP/2 either explicitly or through net/http's lazy defaults.
func defaultTransportHasCustomProtocols(tr *http.Transport) bool {
	if tr == nil {
		return false
	}
	if tr.ForceAttemptHTTP2 || tr.TLSClientConfig != nil || tr.HTTP2 != nil || tr.Protocols != nil ||
		tr.TLSNextProto != nil || tr.DialTLS != nil || tr.DialTLSContext != nil {
		return true
	}
	return tr.Dial != nil || tr.DialContext != nil
}

// hasCustomPinnedTransportOptions reports whether tr sets any safe transport
// option worth preserving on a single-use package-owned pinned transport.
func hasCustomPinnedTransportOptions(tr *http.Transport) bool {
	if tr == nil {
		return false
	}
	return tr.TLSClientConfig != nil ||
		tr.TLSHandshakeTimeout != 0 ||
		tr.ResponseHeaderTimeout != 0 ||
		tr.ExpectContinueTimeout != 0 ||
		tr.IdleConnTimeout != 0 ||
		tr.MaxIdleConns != 0 ||
		tr.MaxIdleConnsPerHost != 0 ||
		tr.MaxConnsPerHost != 0 ||
		tr.MaxResponseHeaderBytes != 0 ||
		tr.DisableKeepAlives ||
		tr.DisableCompression ||
		tr.ForceAttemptHTTP2 ||
		tr.Protocols != nil ||
		tr.HTTP2 != nil ||
		tr.TLSNextProto != nil
}

// transportEnablesHTTP2 reports whether tr enables HTTP/2 according to
// net/http.Transport's protocol selection rules.
func transportEnablesHTTP2(tr *http.Transport) bool {
	if tr == nil {
		return false
	}
	if tr.Protocols != nil {
		return tr.Protocols.HTTP2()
	}
	if tr.TLSNextProto != nil {
		return tr.TLSNextProto["h2"] != nil
	}
	if tr.ForceAttemptHTTP2 {
		return true
	}
	return tr.TLSClientConfig == nil &&
		tr.DialContext == nil && tr.Dial == nil &&
		tr.DialTLSContext == nil && tr.DialTLS == nil
}

// newPinnedTransportFrom builds a package-owned pinned transport that preserves
// tr's safe TLS, HTTP/2 protocol, timeout, and connection-limit options without
// adopting caller dialers, proxies, or arbitrary TLSNextProto hooks.
func newPinnedTransportFrom(link PeerLink, tr *http.Transport) *http.Transport {
	pinned := newPinnedPeerTransport(link, enforcedPeerPool.dialer, enforcedPeerPool.maxIdleConnsPerHost)
	pinned.TLSHandshakeTimeout = tr.TLSHandshakeTimeout
	pinned.ResponseHeaderTimeout = tr.ResponseHeaderTimeout
	pinned.ExpectContinueTimeout = tr.ExpectContinueTimeout
	if tr.IdleConnTimeout > 0 {
		pinned.IdleConnTimeout = tr.IdleConnTimeout
	}
	if tr.MaxIdleConns > 0 {
		pinned.MaxIdleConns = tr.MaxIdleConns
	}
	if tr.MaxIdleConnsPerHost > 0 {
		pinned.MaxIdleConnsPerHost = tr.MaxIdleConnsPerHost
	}
	if tr.MaxConnsPerHost > 0 {
		pinned.MaxConnsPerHost = tr.MaxConnsPerHost
	}
	if tr.MaxResponseHeaderBytes > 0 {
		pinned.MaxResponseHeaderBytes = tr.MaxResponseHeaderBytes
	}
	pinned.DisableKeepAlives = tr.DisableKeepAlives
	pinned.DisableCompression = tr.DisableCompression

	http2Enabled := transportEnablesHTTP2(tr)
	if tr.Protocols != nil {
		protocols := *tr.Protocols
		pinned.Protocols = &protocols
	} else if http2Enabled {
		pinned.ForceAttemptHTTP2 = true
	}
	if tr.HTTP2 != nil {
		h2 := *tr.HTTP2
		pinned.HTTP2 = &h2
	}
	if tr.TLSClientConfig != nil {
		tlsConfig := tr.TLSClientConfig.Clone()
		if len(tlsConfig.NextProtos) > 0 {
			http1Enabled := tr.Protocols == nil || tr.Protocols.HTTP1()
			filtered := make([]string, 0, len(tlsConfig.NextProtos))
			for _, proto := range tlsConfig.NextProtos {
				if (proto == "h2" && http2Enabled) || (proto == "http/1.1" && http1Enabled) {
					filtered = append(filtered, proto)
				}
			}
			tlsConfig.NextProtos = filtered
		}
		pinned.TLSClientConfig = tlsConfig
	}
	return pinned
}

// exchangePinnedTransport binds an entire HTTP exchange (including redirects)
// to link and callerCtx so a caller CheckRedirect hook cannot strip the peer
// pin or weaken the caller's deadline/cancellation by replacing req.Context().
type exchangePinnedTransport struct {
	inner     http.RoundTripper
	callerCtx context.Context
	link      PeerLink
}

func (t *exchangePinnedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	reqCtx := req.Context()
	if reqCtx == t.callerCtx {
		return t.inner.RoundTrip(req)
	}
	// Derive from callerCtx so caller deadline, cancellation, and verified pin
	// always hold, while still honoring any cancellation or tighter deadline on
	// reqCtx (such as http.Client.Timeout).
	boundCtx, cancel := context.WithCancelCause(t.callerCtx)
	var deadlineCancel context.CancelFunc
	if reqDeadline, ok := reqCtx.Deadline(); ok {
		if callerDeadline, hasCaller := boundCtx.Deadline(); !hasCaller || reqDeadline.Before(callerDeadline) {
			boundCtx, deadlineCancel = context.WithDeadline(boundCtx, reqDeadline)
		}
	}
	boundCtx = withPeerLink(boundCtx, t.link)
	stop := context.AfterFunc(reqCtx, func() {
		cancel(context.Cause(reqCtx))
	})
	cleanup := func() {
		stop()
		if deadlineCancel != nil {
			deadlineCancel()
		}
		cancel(nil)
	}
	resp, err := t.inner.RoundTrip(req.WithContext(boundCtx))
	if err != nil {
		cleanup()
		return nil, err
	}
	if resp == nil || resp.Body == nil {
		cleanup()
		return resp, nil
	}
	resp.Body = &cleanupReadCloser{
		ReadCloser: resp.Body,
		onClose:    cleanup,
	}
	return resp, nil
}

func (t *exchangePinnedTransport) CloseIdleConnections() {
	if closer, ok := t.inner.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// singleUsePinnedTransport closes its package-owned pinned transport's idle
// connections after each exchange, so carrying a caller's TLS settings does
// not leak connection pools across requests.
type singleUsePinnedTransport struct {
	transport *http.Transport
}

func (t *singleUsePinnedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.transport.RoundTrip(req)
	if err != nil {
		t.transport.CloseIdleConnections()
		return nil, err
	}
	if resp == nil || resp.Body == nil {
		t.transport.CloseIdleConnections()
		return resp, nil
	}
	resp.Body = &cleanupReadCloser{
		ReadCloser: resp.Body,
		onClose: func() {
			t.transport.CloseIdleConnections()
		},
	}
	return resp, nil
}

func (t *singleUsePinnedTransport) CloseIdleConnections() {
	t.transport.CloseIdleConnections()
}

// dialLANContext applies the UPnP host guard and dials one LAN HTTP target.
// When the context carries a verified discovery peer, the connection is pinned
// to that peer's address without resolving the request hostname again.
func dialLANContext(ctx context.Context, network, address string,
	dial func(context.Context, string, string) (net.Conn, error), allowLoopbackLiteral bool) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if link, ok := peerLinkFromContext(ctx); ok {
		return dialPeerLink(ctx, network, address, link, dial)
	}
	localSOAPHost, _ := ctx.Value(localSOAPHostKey{}).(string)
	ip, parseErr := netip.ParseAddr(host)
	allowLocal := localSOAPHost == host || (allowLoopbackLiteral && ip.Unmap().IsLoopback())
	if !dlnaHostAllowed(host, allowLocal) {
		return nil, errDisallowedLANHost
	}
	if parseErr == nil {
		return dial(ctx, network, address)
	}
	ctx, cancel := context.WithTimeout(ctx, lanDialTimeout)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	return dialLANIPs(ctx, network, port, ips, dial)
}

// dialPeerLink dials the pinned peer with the port of the requested address.
// The guard re-validates the pin, so the Auto-IP exemption never widens to the
// reserved /24 ranges or the cloud metadata endpoint.
func dialPeerLink(ctx context.Context, network, address string, link PeerLink,
	dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if !peerLinkAllowed(link) {
		return nil, errDisallowedLANHost
	}
	return dial(ctx, network, net.JoinHostPort(link.dialHost(), port))
}

// soapControlTargetAllowed extends the LAN host guard with the verified Auto-IP
// exemption. An Auto-IP control URL is accepted only while the context carries
// the matching peer pin with its verified Auto-IP scope; the reserved ranges
// and metadata endpoint remain rejected by peerLinkAllowed.
func soapControlTargetAllowed(ctx context.Context, host string, allowLoopback bool) bool {
	if dlnaHostAllowed(host, allowLoopback) {
		return true
	}
	link, ok := peerLinkFromContext(ctx)
	if !ok || !link.AutoIPScoped() || !peerLinkAllowed(link) {
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().WithZone("") == link.Addr.Unmap().WithZone("")
	}
	return hostnameResolvesOnlyToPeerLink(ctx, host, link)
}

func dialLANIPs(ctx context.Context, network, port string, ips []netip.Addr,
	dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	lastErr := errNoLANAddress
	for _, ip := range ips {
		if !dlnaHostAllowed(ip.String(), false) {
			continue
		}
		conn, err := dial(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// Client sends UPnP SOAP commands. The zero value uses the dial-time checked
// LAN transport. An explicit loopback IP can address a local receiver.
// Set HTTPClient to supply a custom transport.
type Client struct {
	HTTPClient *http.Client
}

func NewClient(client *http.Client) *Client {
	return &Client{HTTPClient: client}
}

type PositionInfo struct {
	TrackDuration time.Duration
	RelTime       time.Duration
	TrackURI      string
	// Epoch is the controller's monotonic ordering epoch when this sample was
	// captured under the command gate. Seek, SetNext, and Cast advance the
	// epoch so UI callbacks can ignore polls captured before a completed seek.
	Epoch uint64
	// PositionUnknown is true when RelTime was not reliably measured for
	// TrackURI (for example, GetPositionInfo faulted and GetMediaInfo provided
	// fallback metadata, or GetPositionInfo omitted TrackURI after a track
	// transition so its RelTime/TrackDuration cannot be trusted).
	PositionUnknown bool
}

// MediaInfo is the active media summary reported by AVTransport GetMediaInfo.
type MediaInfo struct {
	NrTracks        int
	MediaDuration   time.Duration
	CurrentURI      string
	NextURI         string
	nrTracksInvalid bool
}

type positionTrackInfo struct {
	PositionInfo
	track        int
	trackInvalid bool
}

const (
	upnpErrorSeekModeNotSupported = 710
	seekUnitRelTime               = "REL_TIME"
	seekUnitAbsTime               = "ABS_TIME"
)

func isSOAPFaultCode(err error, code int) bool {
	var fault *SOAPFault
	return errors.As(err, &fault) && fault.Code == code
}

type soapHTTPError struct {
	action     string
	statusCode int
}

func (e *soapHTTPError) Error() string {
	return fmt.Sprintf("%s: HTTP %d", e.action, e.statusCode)
}

type soapPreSendError struct {
	err error
}

func (e *soapPreSendError) Error() string { return e.err.Error() }
func (e *soapPreSendError) Unwrap() error { return e.err }

const instanceZero = "<InstanceID>0</InstanceID>"

// avTransportServiceOrDefault normalizes an advertised AVTransport service type.
// Both UPnP service versions are accepted; empty or unrecognized values (such
// as those of hand-built Device literals) default to AVTransport:1.
func avTransportServiceOrDefault(serviceType string) string {
	if strings.TrimSpace(serviceType) == avTransport2Type {
		return avTransport2Type
	}
	return avTransportType
}

// renderingControlServiceOrDefault normalizes an advertised RenderingControl
// service type the same way, defaulting to RenderingControl:1.
func renderingControlServiceOrDefault(serviceType string) string {
	if strings.TrimSpace(serviceType) == renderingControl2Type {
		return renderingControl2Type
	}
	return renderingControlType
}

func (c *Client) SetAVTransportURI(ctx context.Context, controlURL, streamURL, title string) error {
	return c.SetAVTransportURIWithService(ctx, controlURL, avTransportType, streamURL, title)
}

// SetAVTransportURIWithService targets a device advertising a specific
// AVTransport service version. An empty or unknown service type falls back to
// AVTransport:1.
func (c *Client) SetAVTransportURIWithService(ctx context.Context, controlURL, serviceType, streamURL, title string) error {
	return c.transportService(ctx, controlURL, serviceType, "SetAVTransportURI",
		soapArgument("CurrentURI", streamURL)+soapArgument("CurrentURIMetaData", BuildDIDLLite(title, streamURL)))
}

func (c *Client) SetNextAVTransportURI(ctx context.Context, controlURL, streamURL, title string) error {
	return c.SetNextAVTransportURIWithService(ctx, controlURL, avTransportType, streamURL, title)
}

// SetNextAVTransportURIWithService targets a device advertising a specific
// AVTransport service version.
func (c *Client) SetNextAVTransportURIWithService(ctx context.Context, controlURL, serviceType, streamURL, title string) error {
	return c.transportService(ctx, controlURL, serviceType, "SetNextAVTransportURI",
		soapArgument("NextURI", streamURL)+soapArgument("NextURIMetaData", BuildDIDLLite(title, streamURL)))
}

func (c *Client) Play(ctx context.Context, controlURL string) error {
	return c.PlayWithService(ctx, controlURL, avTransportType)
}

// PlayWithService targets a device advertising a specific AVTransport service
// version.
func (c *Client) PlayWithService(ctx context.Context, controlURL, serviceType string) error {
	return c.transportService(ctx, controlURL, serviceType, "Play", "<Speed>1</Speed>")
}

func (c *Client) Pause(ctx context.Context, controlURL string) error {
	return c.PauseWithService(ctx, controlURL, avTransportType)
}

// PauseWithService targets a device advertising a specific AVTransport service
// version.
func (c *Client) PauseWithService(ctx context.Context, controlURL, serviceType string) error {
	return c.transportService(ctx, controlURL, serviceType, "Pause", "")
}

func (c *Client) Stop(ctx context.Context, controlURL string) error {
	return c.StopWithService(ctx, controlURL, avTransportType)
}

// StopWithService targets a device advertising a specific AVTransport service
// version.
func (c *Client) StopWithService(ctx context.Context, controlURL, serviceType string) error {
	return c.transportService(ctx, controlURL, serviceType, "Stop", "")
}

func (c *Client) Seek(ctx context.Context, controlURL string, target time.Duration) error {
	return c.SeekWithService(ctx, controlURL, avTransportType, target)
}

// SeekWithService targets a device advertising a specific AVTransport service
// version.
func (c *Client) SeekWithService(ctx context.Context, controlURL, serviceType string, target time.Duration) error {
	return c.seekWithServiceUnit(ctx, controlURL, serviceType, seekUnitRelTime, target)
}

func (c *Client) seekWithServiceUnit(ctx context.Context, controlURL, serviceType, unit string, target time.Duration) error {
	if target < 0 {
		return fmt.Errorf("seek position must be non-negative")
	}
	return c.transportService(ctx, controlURL, serviceType, "Seek", soapArgument("Unit", unit)+soapArgument("Target", formatUPnPTime(target)))
}

func (c *Client) GetPositionInfo(ctx context.Context, controlURL string) (PositionInfo, error) {
	return c.GetPositionInfoWithService(ctx, controlURL, avTransportType)
}

// GetPositionInfoWithService targets a device advertising a specific
// AVTransport service version.
func (c *Client) GetPositionInfoWithService(ctx context.Context, controlURL, serviceType string) (PositionInfo, error) {
	info, err := c.getPositionTrackInfoWithService(ctx, controlURL, serviceType)
	if err != nil {
		return PositionInfo{}, err
	}
	return info.PositionInfo, nil
}

func (c *Client) getPositionTrackInfoWithService(ctx context.Context, controlURL, serviceType string) (positionTrackInfo, error) {
	message, err := c.call(ctx, controlURL, avTransportServiceOrDefault(serviceType), "GetPositionInfo", instanceZero)
	if err != nil {
		return positionTrackInfo{}, err
	}
	if message.Inner == "" {
		return positionTrackInfo{}, fmt.Errorf("GetPositionInfo response has no position information")
	}
	duration, err := parseOptionalUPnPTime(message.childText("TrackDuration"))
	if err != nil {
		return positionTrackInfo{}, fmt.Errorf("invalid TrackDuration: %w", err)
	}
	position, err := parseOptionalUPnPTime(message.childText("RelTime"))
	if err != nil {
		return positionTrackInfo{}, fmt.Errorf("invalid RelTime: %w", err)
	}
	track, trackInvalid := parseOptionalUPnPUInt(message.childText("Track"))
	return positionTrackInfo{
		PositionInfo: PositionInfo{TrackDuration: duration, RelTime: position, TrackURI: message.childText("TrackURI")},
		track:        track,
		trackInvalid: trackInvalid,
	}, nil
}

func (c *Client) GetMediaInfo(ctx context.Context, controlURL string) (MediaInfo, error) {
	return c.GetMediaInfoWithService(ctx, controlURL, avTransportType)
}

// GetMediaInfoWithService targets a device advertising a specific AVTransport
// service version and returns its current URI, next URI, and media duration.
func (c *Client) GetMediaInfoWithService(ctx context.Context, controlURL, serviceType string) (MediaInfo, error) {
	message, err := c.call(ctx, controlURL, avTransportServiceOrDefault(serviceType), "GetMediaInfo", instanceZero)
	if err != nil {
		return MediaInfo{}, err
	}
	if message.Inner == "" {
		return MediaInfo{}, fmt.Errorf("GetMediaInfo response has no media information")
	}
	duration, err := parseOptionalUPnPTime(message.childText("MediaDuration"))
	if err != nil {
		return MediaInfo{}, fmt.Errorf("invalid MediaDuration: %w", err)
	}
	nrTracks, nrTracksInvalid := parseOptionalUPnPUInt(message.childText("NrTracks"))
	return MediaInfo{
		NrTracks:        nrTracks,
		MediaDuration:   duration,
		CurrentURI:      message.childText("CurrentURI"),
		NextURI:         message.childText("NextURI"),
		nrTracksInvalid: nrTracksInvalid,
	}, nil
}

// TransportInfo is the renderer playback state reported by GetTransportInfo.
type TransportInfo struct {
	CurrentTransportState  string
	CurrentTransportStatus string
	CurrentSpeed           string
}

// GetTransportInfo asks the renderer for its current transport state, which
// reveals casts the device stopped on its own (STOPPED or NO_MEDIA_PRESENT).
func (c *Client) GetTransportInfo(ctx context.Context, controlURL string) (TransportInfo, error) {
	return c.GetTransportInfoWithService(ctx, controlURL, avTransportType)
}

// GetTransportInfoWithService targets a device advertising a specific
// AVTransport service version.
func (c *Client) GetTransportInfoWithService(ctx context.Context, controlURL, serviceType string) (TransportInfo, error) {
	message, err := c.call(ctx, controlURL, avTransportServiceOrDefault(serviceType), "GetTransportInfo", instanceZero)
	if err != nil {
		return TransportInfo{}, err
	}
	if message.Inner == "" {
		return TransportInfo{}, fmt.Errorf("GetTransportInfo response has no transport information")
	}
	return TransportInfo{
		CurrentTransportState:  strings.TrimSpace(message.childText("CurrentTransportState")),
		CurrentTransportStatus: strings.TrimSpace(message.childText("CurrentTransportStatus")),
		CurrentSpeed:           strings.TrimSpace(message.childText("CurrentSpeed")),
	}, nil
}

func (c *Client) SetVolume(ctx context.Context, renderingURL string, volume0to100 int) error {
	return c.SetVolumeWithService(ctx, renderingURL, renderingControlType, volume0to100)
}

// SetVolumeWithService targets a device advertising a specific
// RenderingControl service version.
func (c *Client) SetVolumeWithService(ctx context.Context, renderingURL, serviceType string, volume0to100 int) error {
	if volume0to100 < 0 || volume0to100 > 100 {
		return fmt.Errorf("volume must be between 0 and 100")
	}
	return c.renderService(ctx, renderingURL, serviceType, "SetVolume", soapArgument("DesiredVolume", strconv.Itoa(volume0to100)))
}

func (c *Client) SetMute(ctx context.Context, renderingURL string, muted bool) error {
	return c.SetMuteWithService(ctx, renderingURL, renderingControlType, muted)
}

// SetMuteWithService targets a device advertising a specific RenderingControl
// service version.
func (c *Client) SetMuteWithService(ctx context.Context, renderingURL, serviceType string, muted bool) error {
	value := "0"
	if muted {
		value = "1"
	}
	return c.renderService(ctx, renderingURL, serviceType, "SetMute", soapArgument("DesiredMute", value))
}

func (c *Client) transport(ctx context.Context, endpoint, action, argumentXML string) error {
	return c.transportService(ctx, endpoint, avTransportType, action, argumentXML)
}

// childText returns the direct character data of the first direct child element
// of the SOAP action element with the given local name.
func (e soapElement) childText(local string) string {
	return e.Element.childText(local)
}

func (c *Client) transportService(ctx context.Context, endpoint, serviceType, action, argumentXML string) error {
	_, err := c.call(ctx, endpoint, avTransportServiceOrDefault(serviceType), action, instanceZero+argumentXML)
	return err
}

func (c *Client) renderService(ctx context.Context, endpoint, serviceType, action, argumentXML string) error {
	_, err := c.call(ctx, endpoint, renderingControlServiceOrDefault(serviceType), action, instanceZero+"<Channel>Master</Channel>"+argumentXML)
	return err
}

func (c *Client) call(ctx context.Context, endpoint, service, action, argumentXML string) (soapElement, error) {
	controlURL, err := parseHTTPURL(endpoint)
	if err != nil {
		return soapElement{}, &soapPreSendError{err: fmt.Errorf("%s control URL: %w", action, err)}
	}
	// A verified Auto-IP peer is allowed through the URL guard only while the
	// pin is present; the reserved ranges and metadata endpoint stay blocked.
	if !soapControlTargetAllowed(ctx, controlURL.Hostname(), true) {
		return soapElement{}, &soapPreSendError{err: fmt.Errorf("%s control URL is not a reachable host", action)}
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	// A caller can explicitly control a local receiver. SSDP descriptions and
	// redirects still reject loopback targets before issuing a request.
	if ip, err := netip.ParseAddr(controlURL.Hostname()); err == nil && ip.Unmap().IsLoopback() {
		ctx = context.WithValue(ctx, localSOAPHostKey{}, controlURL.Hostname())
	}
	body := BuildSOAPEnvelope(service, action, argumentXML)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return soapElement{}, &soapPreSendError{err: fmt.Errorf("%s: %w", action, err)}
	}
	req.Header.Set("Content-Type", "text/xml; charset=\"utf-8\"")
	req.Header.Set("SOAPAction", `"`+service+"#"+action+`"`)
	client := c.HTTPClient
	if client == nil {
		client = remoteLANClient
	}
	// Every control request carrying a verified discovery peer is sent through
	// a pin-enforcing transport, including redirects; a caller-supplied ordinary
	// client cannot resolve the advertised hostname again or use a proxy.
	client = enforcePeerPinnedClient(ctx, client)
	checked := withDLNARedirectCheckHost(client, controlURL.Hostname(), func(target *url.URL) bool {
		if !isHTTPURL(target) {
			return false
		}
		// A verified loopback peer (the receiver hosted on this machine) may
		// redirect to another port on the same loopback host. Every other
		// redirect target keeps the strict LAN rule.
		allowLoopbackRedirect := false
		if link, ok := peerLinkFromContext(ctx); ok && link.Addr.Unmap().IsLoopback() {
			allowLoopbackRedirect = true
		}
		return soapControlTargetAllowed(ctx, target.Hostname(), allowLoopbackRedirect)
	})
	resp, err := checked.Do(req)
	if err != nil {
		return soapElement{}, fmt.Errorf("%s: %w", action, err)
	}
	defer resp.Body.Close()
	response, err := readXMLBody(resp.Body)
	if err != nil {
		return soapElement{}, fmt.Errorf("%s: %w", action, err)
	}
	success := resp.StatusCode >= 200 && resp.StatusCode < 300
	if len(bytes.TrimSpace(response)) == 0 && success {
		return soapElement{}, nil
	}
	message, decodeErr := decodeSOAP(response)
	if decodeErr == nil && message.XMLName.Local == "Fault" {
		return soapElement{}, decodeSOAPFault(action, message)
	}
	if !success {
		return soapElement{}, &soapHTTPError{action: action, statusCode: resp.StatusCode}
	}
	if decodeErr != nil {
		return soapElement{}, fmt.Errorf("decode %s SOAP response: %w", action, decodeErr)
	}
	if message.XMLName.Local != action+"Response" {
		return soapElement{}, fmt.Errorf("%s: unexpected SOAP response %s", action, message.XMLName.Local)
	}
	return message, nil
}

// decodeSOAPFault reads a SOAP Fault from the strict XML tree that decodeSOAP
// already validated, so Fifth Edition names in the fault payload decode too.
func decodeSOAPFault(action string, fault soapElement) error {
	if fault.Element == nil {
		return fmt.Errorf("%s: invalid SOAP fault", action)
	}
	result := &SOAPFault{}
	// SOAP 1.1 spells the detail container "detail"; some devices use "Detail".
	upnpError := fault.Element.childElement("detail").childElement("UPnPError")
	if upnpError == nil {
		upnpError = fault.Element.childElement("Detail").childElement("UPnPError")
	}
	if upnpError != nil {
		if codeText := strings.TrimSpace(upnpError.childText("errorCode")); codeText != "" {
			code, err := strconv.Atoi(codeText)
			if err != nil {
				return fmt.Errorf("%s: invalid SOAP fault: invalid errorCode %q", action, codeText)
			}
			result.Code = code
		}
		result.Description = upnpError.childText("errorDescription")
	}
	reason := fault.Element.childElement("Reason").childText("Text")
	result.Description = cmp.Or(result.Description, fault.Element.childText("faultstring"), reason)
	return fmt.Errorf("%s: %w", action, result)
}

func formatUPnPTime(d time.Duration) string {
	seconds := int64(d / time.Second)
	return fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
}

func parseOptionalUPnPTime(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" || value == "NOT_IMPLEMENTED" {
		return 0, nil
	}
	return parseUPnPTime(value)
}

func parseOptionalUPnPUInt(value string) (int, bool) {
	value = strings.TrimSpace(value)
	if value == "" || value == "NOT_IMPLEMENTED" {
		return 0, false
	}
	n, err := strconv.ParseUint(value, 10, 31)
	if err != nil {
		return 0, true
	}
	return int(n), false
}

func parseUPnPTime(value string) (time.Duration, error) {
	fields := strings.Split(value, ":")
	invalidTime := fmt.Errorf("invalid UPnP time %q", value)
	if len(fields) != 3 {
		return 0, invalidTime
	}
	h, hErr := strconv.ParseUint(fields[0], 10, 32)
	m, mErr := strconv.ParseUint(fields[1], 10, 8)
	wholeSeconds, fraction, fractional := strings.Cut(fields[2], ".")
	s, sErr := strconv.ParseUint(wholeSeconds, 10, 8)
	if hErr != nil || mErr != nil || sErr != nil || m >= 60 || s >= 60 || h > uint64(math.MaxInt64/int64(time.Hour)) {
		return 0, invalidTime
	}
	clock := time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s)*time.Second
	if clock < 0 {
		return 0, invalidTime
	}
	if !fractional {
		return clock, nil
	}
	if fraction == "" || strings.Trim(fraction, "0123456789") != "" {
		return 0, invalidTime
	}
	subsecond, err := time.ParseDuration("0." + fraction + "s")
	if err != nil || clock > math.MaxInt64-subsecond {
		return 0, invalidTime
	}
	return clock + subsecond, nil
}
