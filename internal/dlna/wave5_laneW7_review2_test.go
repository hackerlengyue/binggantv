package dlna

// Wave-5 Lane W5-7 Codex Sol High Review #2 regression coverage:
//   1. Pinned SOAP traffic never reaches a caller RoundTripper, and a redirect
//      stays on the verified peer even when a caller CheckRedirect hook runs.
//   2. The pinned transport pool is bounded and closes evicted idle connections.
//   3. Per-packet ingress interface metadata scopes the Auto-IP exemption on
//      multihomed hosts.
//   4. The Auto-IP exemption requires a verified interface/local-address scope.
//   5. A bounded mDNS A query resolves .local names without the system resolver.
//   6. A pushed upload clears the previous SOAP stream's uriMetaData.
//   7. Ignored UPnP services are filtered before their URLs are verified.
//   8. The DIDL validator decodes numeric character references and rejects
//      trailing XML.
//   9. InstanceID must be scalar character data.
//  10. RenderingControl reports 702, not AVTransport's 718.
//  11. GetMediaInfo SCPD matches AVTransport:1 Table 1.

import (
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
)

// wave5Review2SOAPResponse is a minimal GetTransportInfo response.
const wave5Review2SOAPResponse = `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>` +
	`<u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">` +
	`<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus>` +
	`<CurrentSpeed>1</CurrentSpeed></u:GetTransportInfoResponse></s:Body></s:Envelope>`

// TestWave5Review2SOAPRedirectStaysPinned exercises a real SOAP redirect
// exchange through the package LAN client: the renderer answers 307 with a
// different port on the same host, and the pinned transport follows it to the
// verified peer. A caller CheckRedirect hook that rewrites the target to
// another host is rejected by the post-hook validation.
func TestWave5Review2SOAPRedirectStaysPinned(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, wave5Review2SOAPResponse)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/control", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	pin := PeerLink{Addr: netip.MustParseAddr("127.0.0.1")}
	linkContext := withPeerLink(t.Context(), pin)

	client := NewClient(NewLANHTTPClient())
	info, err := client.GetTransportInfo(linkContext, redirector.URL+"/control")
	if err != nil {
		t.Fatalf("redirected GetTransportInfo: %v", err)
	}
	if info.CurrentTransportState != "PLAYING" {
		t.Fatalf("transport state = %q", info.CurrentTransportState)
	}
	if got := targetHits.Load(); got != 1 {
		t.Fatalf("redirect target requests = %d, want 1", got)
	}

	// A caller hook receives the redirect request and rewrites it to a
	// different loopback host. The final request must be re-validated after the
	// hook, so the exchange is refused before it reaches that host.
	_, targetPort, err := net.SplitHostPort(strings.TrimPrefix(target.URL, "http://"))
	if err != nil {
		t.Fatalf("split target address: %v", err)
	}
	escaping := NewLANHTTPClient()
	escaping.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		req.URL.Host = net.JoinHostPort("127.0.0.2", targetPort)
		return nil
	}
	before := targetHits.Load()
	if _, err := NewClient(escaping).GetTransportInfo(linkContext, redirector.URL+"/control"); err == nil {
		t.Fatal("a caller CheckRedirect hook redirected the SOAP exchange to another host")
	}
	if got := targetHits.Load(); got != before {
		t.Fatalf("escaping redirect reached the target %d times, want 0", got-before)
	}
}

// TestWave5Review2CallerTransportCannotBypassSOAPPin proves an unpinned,
// non-package RoundTripper never receives a pinned SOAP request: the
// package-owned pinned transport performs the exchange.
func TestWave5Review2CallerTransportCannotBypassSOAPPin(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, wave5Review2SOAPResponse)
	}))
	defer server.Close()

	client := NewClient(&http.Client{Transport: wave5ReviewBypassTransport{t: t}})
	ctx := withPeerLink(t.Context(), PeerLink{Addr: netip.MustParseAddr("127.0.0.1")})
	info, err := client.GetTransportInfo(ctx, server.URL+"/control")
	if err != nil {
		t.Fatalf("pinned GetTransportInfo: %v", err)
	}
	if info.CurrentTransportState != "PLAYING" || hits.Load() != 1 {
		t.Fatalf("state=%q hits=%d, want one package-owned exchange", info.CurrentTransportState, hits.Load())
	}
}

// TestWave5Review2PeerTransportPoolIsBounded fills a pool past its cap and
// proves the least recently used entry is evicted with its idle connection
// closed.
func TestWave5Review2PeerTransportPoolIsBounded(t *testing.T) {
	idle := make(chan struct{}, 1)
	closed := make(chan struct{}, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateIdle:
			select {
			case idle <- struct{}{}:
			default:
			}
		case http.StateClosed:
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	server.Start()
	defer server.Close()

	pool := newPinPoolTransport(2, false)
	loLink := PeerLink{Addr: netip.MustParseAddr("127.0.0.1")}
	pool.entryFor(loLink)
	req, err := http.NewRequestWithContext(withPeerLink(t.Context(), loLink), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := pool.RoundTrip(req)
	if err != nil {
		t.Fatalf("pinned GET: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	select {
	case <-idle:
	case <-time.After(2 * time.Second):
		t.Fatal("pinned connection never became idle")
	}

	// The loopback entry is now the oldest. Filling the pool to the cap pushes
	// it out.
	for i := 0; i < peerTransportMaxEntries; i++ {
		addr := netip.AddrFrom4([4]byte{10, 0, byte(i / 256), byte(i % 256)})
		pool.entryFor(PeerLink{Addr: addr})
	}
	pool.mu.Lock()
	entries, order := len(pool.pinned), len(pool.order)
	_, stillCached := pool.pinned[loLink.dedupKey()]
	pool.mu.Unlock()
	if entries != peerTransportMaxEntries || order != peerTransportMaxEntries {
		t.Fatalf("pool entries=%d order=%d, want %d", entries, order, peerTransportMaxEntries)
	}
	if stillCached {
		t.Fatal("least recently used transport was not evicted")
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("evicted transport did not close its idle connection")
	}
}

// TestWave5Review2FailedDialIsNotCached proves an unreachable peer does not
// occupy the bounded pool: the failed dial's transport is evicted at once.
func TestWave5Review2FailedDialIsNotCached(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve closed port: %v", err)
	}
	closedAddress := listener.Addr().String()
	_ = listener.Close()

	pool := newPinPoolTransport(2, false)
	link := PeerLink{Addr: netip.MustParseAddr("127.0.0.1")}
	request, err := http.NewRequestWithContext(withPeerLink(t.Context(), link),
		http.MethodGet, "http://"+closedAddress+"/", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if _, err := pool.RoundTrip(request); err == nil {
		t.Fatal("request to a closed port succeeded")
	}
	pool.mu.Lock()
	_, cached := pool.pinned[link.dedupKey()]
	entries := len(pool.pinned)
	pool.mu.Unlock()
	if cached || entries != 0 {
		t.Fatalf("failed dial left %d cached entries", entries)
	}
}

// wave5Review2Packet is one synthetic SSDP datagram with ingress metadata.
type wave5Review2Packet struct {
	data []byte
	cm   *ipv4.ControlMessage
	from *net.UDPAddr
}

// wave5Review2Reader replays packets and then returns EOF.
type wave5Review2Reader struct {
	mu      sync.Mutex
	packets []wave5Review2Packet
	index   int
	closed  bool
}

func (r *wave5Review2Reader) ReadFrom(p []byte) (int, *ipv4.ControlMessage, net.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.index >= len(r.packets) {
		return 0, nil, nil, io.EOF
	}
	packet := r.packets[r.index]
	r.index++
	return copy(p, packet.data), packet.cm, packet.from, nil
}

func (r *wave5Review2Reader) SetReadDeadline(time.Time) error { return nil }

func (r *wave5Review2Reader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return nil
}

// TestWave5Review2AnnouncementsUsePerPacketIngress delivers the same Auto-IP
// announcement twice, once reported as arriving on the LAN interface and once
// on the Auto-IP interface. Only the latter may receive the exemption.
func TestWave5Review2AnnouncementsUsePerPacketIngress(t *testing.T) {
	lanIface := ssdpInterface{device: net.Interface{Index: 7, Name: "lan0"}, ip: [4]byte{192, 168, 1, 10}}
	autoIface := ssdpInterface{device: net.Interface{Index: 8, Name: "auto0"}, ip: [4]byte{169, 254, 20, 6}}
	interfaces := []ssdpInterface{lanIface, autoIface}
	autoPeer := net.ParseIP("169.254.20.5")
	const location = "http://169.254.20.5:1234/description.xml"
	packet := BuildSSDPNotifyPacket(SSDPAlive, mediaRendererType,
		"uuid:review2-ingress::"+mediaRendererType, location, "", 0)

	for _, tc := range []struct {
		name      string
		cm        *ipv4.ControlMessage
		fallback  discoveryScope
		wantLinks int
	}{
		{
			name:      "lan ingress",
			cm:        &ipv4.ControlMessage{IfIndex: lanIface.device.Index},
			fallback:  discoveryScope{},
			wantLinks: 0,
		},
		{
			name:      "auto-ip ingress",
			cm:        &ipv4.ControlMessage{IfIndex: autoIface.device.Index},
			fallback:  discoveryScope{},
			wantLinks: 1,
		},
		{
			name:      "unknown ingress without metadata",
			cm:        nil,
			fallback:  discoveryScope{},
			wantLinks: 0,
		},
		{
			name:      "multicast membership alone without metadata is rejected",
			cm:        nil,
			fallback:  discoveryScope{known: true, iface: autoIface},
			wantLinks: 0,
		},
		{
			name:      "os-enforced receive scope fallback",
			cm:        nil,
			fallback:  discoveryScope{known: true, iface: autoIface, osEnforcedScope: true},
			wantLinks: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			locations := make(chan discoveryCandidate, 4)
			sink := &discoveryLocationSink{ctx: t.Context(), locations: locations, seen: make(map[string]struct{})}
			reader := &wave5Review2Reader{packets: []wave5Review2Packet{{
				data: packet,
				cm:   tc.cm,
				from: &net.UDPAddr{IP: autoPeer, Port: 1900},
			}}}
			readSSDPAnnouncements(t.Context(), reader, tc.fallback, sink, false, interfaces)
			if got := len(locations); got != tc.wantLinks {
				t.Fatalf("accepted candidates = %d, want %d", got, tc.wantLinks)
			}
			if tc.wantLinks == 0 {
				return
			}
			candidate := <-locations
			if !candidate.link.AutoIP || !candidate.link.AutoIPScoped() ||
				candidate.link.Interface != autoIface.device.Name ||
				candidate.link.LocalAddr != netip.AddrFrom4(autoIface.ip) {
				t.Fatalf("link = %+v, want the Auto-IP ingress scope", candidate.link)
			}
		})
	}
}

// TestWave5Review2SearchIngressScopesAutoIP covers the M-SEARCH socket policy:
// only a per-packet ingress interface with an Auto-IP address grants the
// exemption, and missing metadata never does.
func TestWave5Review2SearchIngressScopesAutoIP(t *testing.T) {
	lanIface := ssdpInterface{device: net.Interface{Index: 7, Name: "lan0"}, ip: [4]byte{192, 168, 1, 10}}
	autoIface := ssdpInterface{device: net.Interface{Index: 8, Name: "auto0"}, ip: [4]byte{169, 254, 20, 6}}
	interfaces := []ssdpInterface{lanIface, autoIface}
	autoPeer := net.ParseIP("169.254.20.5")
	for _, tc := range []struct {
		name   string
		cm     *ipv4.ControlMessage
		accept bool
	}{
		{"lan ingress", &ipv4.ControlMessage{IfIndex: lanIface.device.Index}, false},
		{"auto-ip ingress", &ipv4.ControlMessage{IfIndex: autoIface.device.Index}, true},
		{"no metadata", nil, false},
		{"unselected ingress", &ipv4.ControlMessage{IfIndex: 99}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := discoveryScopeForIngress(tc.cm, discoveryScope{}, interfaces)
			if got := scope.peerAllowed(autoPeer, false); got != tc.accept {
				t.Fatalf("peerAllowed = %t, want %t", got, tc.accept)
			}
			link := peerLinkFor(autoPeer, scope)
			if got := link.AutoIPScoped(); got != tc.accept {
				t.Fatalf("AutoIPScoped = %t, want %t (link %+v)", got, tc.accept, link)
			}
			if tc.accept && scope.peerAllowed(net.ParseIP("169.254.169.254"), false) {
				t.Fatal("reserved Auto-IP source passed the scoped policy")
			}
		})
	}
}

// TestWave5Review2PeerDialerBindsLocalScope proves the shared pinned dialer
// applies the verified local address to every dial path.
func TestWave5Review2PeerDialerBindsLocalScope(t *testing.T) {
	base := &net.Dialer{Timeout: time.Second}
	link := PeerLink{
		Addr:      netip.MustParseAddr("169.254.20.5"),
		Interface: "en1",
		LocalAddr: netip.MustParseAddr("169.254.20.6"),
		AutoIP:    true,
	}
	dialer := peerDialerForLink(base, link)
	local, ok := dialer.LocalAddr.(*net.TCPAddr)
	if !ok || !local.IP.Equal(net.ParseIP("169.254.20.6")) {
		t.Fatalf("pinned dialer LocalAddr = %v, want 169.254.20.6", dialer.LocalAddr)
	}
	if base.LocalAddr != nil {
		t.Fatal("peerDialerForLink mutated the shared base dialer")
	}
	if !link.AutoIPScoped() {
		t.Fatal("scoped Auto-IP link was not accepted")
	}
	for _, unscoped := range []PeerLink{
		{Addr: link.Addr, AutoIP: true},
		{Addr: link.Addr, AutoIP: true, Interface: "en1"},
		{Addr: link.Addr, AutoIP: true, LocalAddr: link.LocalAddr},
	} {
		if unscoped.AutoIPScoped() {
			t.Fatalf("unscoped link %+v was accepted", unscoped)
		}
		if peerLinkAllowed(unscoped) {
			t.Fatalf("unscoped link %+v passed the dial guard", unscoped)
		}
	}
}

// buildWave5Review2MDNSResponse appends one A answer to the question section of
// a captured query.
func buildWave5Review2MDNSResponse(query []byte, address netip.Addr) []byte {
	response := make([]byte, 12, 12+len(query)-12+16)
	copy(response, query[:12])
	binary.BigEndian.PutUint16(response[2:4], 0x8400) // QR + authoritative
	binary.BigEndian.PutUint16(response[6:8], 1)      // ANCOUNT
	response = append(response, query[12:]...)
	response = append(response,
		0xc0, 0x0c, // pointer to the question name
		0x00, 0x01, // A
		0x00, 0x01, // IN
		0x00, 0x00, 0x00, 120, // TTL
		0x00, 0x04)
	response = append(response, address.AsSlice()...)
	return response
}

// TestWave5Review2MDNSFallbackResolvesLocalName drives the pure-Go mDNS query
// over a local UDP socket seam and verifies the A record is parsed.
func TestWave5Review2MDNSFallbackResolvesLocalName(t *testing.T) {
	responder, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen responder: %v", err)
	}
	defer responder.Close()
	queries := make(chan []byte, 1)
	go func() {
		buffer := make([]byte, 1500)
		n, from, err := responder.ReadFromUDP(buffer)
		if err != nil {
			return
		}
		query := append([]byte(nil), buffer[:n]...)
		queries <- query
		_, _ = responder.WriteToUDP(buildWave5Review2MDNSResponse(query, netip.MustParseAddr("192.168.1.50")), from)
	}()

	originalDial := mdnsQueryDial
	t.Cleanup(func() { mdnsQueryDial = originalDial })
	mdnsQueryDial = func(ssdpInterface) (net.PacketConn, net.Addr, error) {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, nil, err
		}
		return conn, responder.LocalAddr(), nil
	}

	addresses, err := mdnsLookupA(t.Context(), "renderer.local", []ssdpInterface{{ip: [4]byte{127, 0, 0, 1}}})
	if err != nil {
		t.Fatalf("mDNS lookup: %v", err)
	}
	if len(addresses) != 1 || addresses[0] != netip.MustParseAddr("192.168.1.50") {
		t.Fatalf("mDNS addresses = %v, want 192.168.1.50", addresses)
	}
	query := <-queries
	if len(query) < 17 {
		t.Fatalf("mDNS query too short: %x", query)
	}
	if qd := binary.BigEndian.Uint16(query[4:6]); qd != 1 {
		t.Fatalf("mDNS query questions = %d, want 1", qd)
	}
	// The question class must request a unicast reply so the responder answers
	// this ephemeral socket instead of 5353.
	if class := binary.BigEndian.Uint16(query[len(query)-2:]); class&0x8000 == 0 {
		t.Fatalf("mDNS query class = %#x, want the unicast-response bit", class)
	}
}

// TestWave5Review2HostnameMDNSFallbackKeepsVerification proves the fallback is
// limited to .local names and keeps the announcing-IPv4 rules.
func TestWave5Review2HostnameMDNSFallbackKeepsVerification(t *testing.T) {
	peer := net.ParseIP("192.168.1.50")
	wave5StubLANPeerLookup(t, map[string][]string{}, nil) // system resolver fails
	original := lookupMDNSPeer
	t.Cleanup(func() { lookupMDNSPeer = original })

	lookupMDNSPeer = func(context.Context, string, PeerLink) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("192.168.1.50")}, nil
	}
	if !hostnameResolvesOnlyToPeer(t.Context(), "renderer.local", peer) {
		t.Fatal("mDNS fallback did not resolve the .local renderer")
	}

	for _, tc := range []struct {
		name     string
		host     string
		answers  []netip.Addr
		fallback bool
		want     bool
	}{
		{"missing peer", "renderer.local", []netip.Addr{netip.MustParseAddr("192.168.1.99")}, true, false},
		{"peer plus loopback", "renderer.local", []netip.Addr{netip.MustParseAddr("192.168.1.50"), netip.MustParseAddr("127.0.0.1")}, true, false},
		{"peer plus metadata", "renderer.local", []netip.Addr{netip.MustParseAddr("192.168.1.50"), netip.MustParseAddr("169.254.169.254")}, true, false},
		{"non mDNS name", "renderer.lan", []netip.Addr{netip.MustParseAddr("192.168.1.50")}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var called atomic.Bool
			lookupMDNSPeer = func(context.Context, string, PeerLink) ([]netip.Addr, error) {
				called.Store(true)
				return tc.answers, nil
			}
			if got := hostnameResolvesOnlyToPeer(t.Context(), tc.host, peer); got != tc.want {
				t.Fatalf("hostnameResolvesOnlyToPeer(%q) = %t, want %t", tc.host, got, tc.want)
			}
			if called.Load() != tc.fallback {
				t.Fatalf("mDNS fallback called = %t, want %t", called.Load(), tc.fallback)
			}
		})
	}
}

// TestWave5Review2PushedUploadClearsPreviousMetaData transitions from a SOAP
// stream with custom DIDL to a pushed upload and proves both media queries
// report fresh upload metadata.
func TestWave5Review2PushedUploadClearsPreviousMetaData(t *testing.T) {
	receiver := &Receiver{OnReceive: func(ReceivedMedia) {}}
	addr := secStartReceiver(t, receiver)
	const supplied = `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/">` +
		`<item id="soap" parentID="0" restricted="0"><dc:title>SOAP supplied</dc:title></item></DIDL-Lite>`
	wave5ReceiverSOAP(t, addr, "SetAVTransportURI",
		soapArgument("CurrentURI", "http://192.168.1.20:8080/live")+soapArgument("CurrentURIMetaData", supplied))
	if info, _ := wave5ReceiverSOAP(t, addr, "GetMediaInfo", ""); info["CurrentURIMetaData"] != supplied {
		t.Fatalf("GetMediaInfo before upload = %q, want the SOAP DIDL", info["CurrentURIMetaData"])
	}

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+addr+mediaUploadPath+"?ext=.mp4&title=Uploaded", strings.NewReader("fake-media"))
	if err != nil {
		t.Fatalf("NewRequest upload: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("POST /media/upload: %v", err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("upload status = %d, want 201", response.StatusCode)
	}

	info, _ := wave5ReceiverSOAP(t, addr, "GetMediaInfo", "")
	if strings.Contains(info["CurrentURIMetaData"], "SOAP supplied") {
		t.Fatalf("GetMediaInfo kept the previous SOAP metadata: %q", info["CurrentURIMetaData"])
	}
	if title := metadataTitle(info["CurrentURIMetaData"]); title != "Uploaded" {
		t.Fatalf("GetMediaInfo metadata title = %q, want the upload title", title)
	}
	position, _ := wave5ReceiverSOAP(t, addr, "GetPositionInfo", "")
	if strings.Contains(position["TrackMetaData"], "SOAP supplied") {
		t.Fatalf("GetPositionInfo kept the previous SOAP metadata: %q", position["TrackMetaData"])
	}
	if title := metadataTitle(position["TrackMetaData"]); title != "Uploaded" {
		t.Fatalf("GetPositionInfo metadata title = %q, want the upload title", title)
	}
}

// TestWave5Review2IgnoredServiceURLNotVerified proves a service the receiver
// never uses is filtered before its control URL is resolved or verified.
func TestWave5Review2IgnoredServiceURLNotVerified(t *testing.T) {
	peer := net.ParseIP("192.168.1.50")
	var lookups atomic.Int32
	wave5StubLANPeerLookup(t, map[string][]string{}, &lookups)
	body := `<root><device><UDN>uuid:review2-services</UDN><serviceList>` +
		`<service><serviceType>urn:schemas-upnp-org:service:ContentDirectory:1</serviceType>` +
		`<controlURL>http://ignored.local:1234/control</controlURL></service>` +
		`<service><serviceType>` + avTransportType + `</serviceType>` +
		`<controlURL>http://192.168.1.50:1234/control</controlURL></service>` +
		`</serviceList></device></root>`
	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}
	device, err := fetchDescriptionForPeer(t.Context(), client,
		"http://192.168.1.50/description.xml", peer)
	if err != nil {
		t.Fatalf("description: %v", err)
	}
	if device.AVTransportURL != "http://192.168.1.50:1234/control" {
		t.Fatalf("AVTransport URL = %q", device.AVTransportURL)
	}
	if got := lookups.Load(); got != 0 {
		t.Fatalf("hostname lookups for ignored services = %d, want 0", got)
	}
}

// TestWave5Review2MetaDataValidatorRejectsNumericControls covers numeric
// character references, attribute values, and trailing XML.
func TestWave5Review2MetaDataValidatorRejectsNumericControls(t *testing.T) {
	valid := `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/">` +
		`<item id="ok"><dc:title xmlns:dc="http://purl.org/dc/elements/1.1/">Title &amp; more</dc:title></item></DIDL-Lite>`
	if got := sanitizeCurrentURIMetaData(valid); got != valid {
		t.Fatalf("valid metadata = %q, want it preserved", got)
	}
	for _, tc := range []struct {
		name     string
		metadata string
	}{
		{"C1 numeric reference in text", `<DIDL-Lite><item><title>&#x85;title</title></item></DIDL-Lite>`},
		{"bidi numeric reference in text", `<DIDL-Lite><item><title>title&#x202e;</title></item></DIDL-Lite>`},
		{"numeric reference in attribute", `<DIDL-Lite><item id="&#x85;"></item></DIDL-Lite>`},
		{"bidi numeric reference in attribute", `<DIDL-Lite><item id="&#x202e;"></item></DIDL-Lite>`},
		{"trailing element", `<DIDL-Lite></DIDL-Lite><evil/>`},
		{"trailing text", `<DIDL-Lite></DIDL-Lite>junk`},
		{"leading text", `junk<DIDL-Lite></DIDL-Lite>`},
		{"doctype", `<!DOCTYPE DIDL-Lite><DIDL-Lite></DIDL-Lite>`},
		{"unclosed root", `<DIDL-Lite>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeCurrentURIMetaData(tc.metadata); got != "" {
				t.Fatalf("metadata was preserved: %q", got)
			}
		})
	}
}

// wave5Review2RawSOAP posts one SOAP action with a caller-supplied raw body and
// returns the HTTP status and UPnP fault code.
func wave5Review2RawSOAP(t *testing.T, addr, serviceType, path, action, body string) (int, int) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+addr+path+"/control", strings.NewReader(string(BuildSOAPEnvelope(serviceType, action, body))))
	if err != nil {
		t.Fatalf("NewRequest %s: %v", action, err)
	}
	request.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	request.Header.Set("SOAPAction", `"`+serviceType+"#"+action+`"`)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("%s: %v", action, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read %s response: %v", action, err)
	}
	message, err := decodeSOAP(raw)
	if err != nil {
		t.Fatalf("decode %s response: %v", action, err)
	}
	if message.XMLName.Local != "Fault" {
		return response.StatusCode, 0
	}
	var fault *SOAPFault
	if !errors.As(decodeSOAPFault(action, message), &fault) {
		t.Fatalf("%s: fault has no UPnP error code: %s", action, raw)
	}
	return response.StatusCode, fault.Code
}

// TestWave5Review2InstanceIDMustBeScalar rejects an InstanceID with nested
// child elements as Invalid Args.
func TestWave5Review2InstanceIDMustBeScalar(t *testing.T) {
	receiver := &Receiver{OnReceive: func(ReceivedMedia) {}}
	addr := secStartReceiver(t, receiver)
	status, code := wave5Review2RawSOAP(t, addr, avTransportType, avTransportPath,
		"GetTransportInfo", `<InstanceID><nested>0</nested></InstanceID>`)
	if status != http.StatusInternalServerError || code != 402 {
		t.Fatalf("nested InstanceID = HTTP %d code %d, want 402", status, code)
	}
	status, code = wave5Review2RawSOAP(t, addr, avTransportType, avTransportPath,
		"GetTransportInfo", `<InstanceID>0</InstanceID>`)
	if status != http.StatusOK || code != 0 {
		t.Fatalf("scalar InstanceID = HTTP %d code %d, want success", status, code)
	}
}

// TestWave5Review2RenderingControlInstanceIDFault proves RenderingControl
// reports 702 for a nonzero InstanceID while AVTransport keeps 718.
func TestWave5Review2RenderingControlInstanceIDFault(t *testing.T) {
	receiver := &Receiver{OnReceive: func(ReceivedMedia) {}}
	addr := secStartReceiver(t, receiver)

	status, code := wave5ReviewSOAPFault(t, addr, renderingControlType, renderingControlPath,
		"GetVolume", soapArgument("InstanceID", "1")+soapArgument("Channel", "Master"))
	if status != http.StatusInternalServerError || code != 702 {
		t.Fatalf("RenderingControl nonzero InstanceID = HTTP %d code %d, want 702", status, code)
	}
	status, code = wave5ReviewSOAPFault(t, addr, renderingControlType, renderingControlPath,
		"GetVolume", soapArgument("InstanceID", "abc")+soapArgument("Channel", "Master"))
	if status != http.StatusInternalServerError || code != 402 {
		t.Fatalf("RenderingControl malformed InstanceID = HTTP %d code %d, want 402", status, code)
	}
	status, code = wave5ReviewSOAPFault(t, addr, avTransportType, avTransportPath,
		"GetTransportInfo", soapArgument("InstanceID", "1"))
	if status != http.StatusInternalServerError || code != 718 {
		t.Fatalf("AVTransport nonzero InstanceID = HTTP %d code %d, want 718", status, code)
	}
}

// TestWave5Review2SCPDMediaInfoSchema checks the AVTransport:1 Table 1 data
// types and the NumberOfTracks range.
func TestWave5Review2SCPDMediaInfoSchema(t *testing.T) {
	receiver := &Receiver{OnReceive: func(ReceivedMedia) {}}
	addr := secStartReceiver(t, receiver)
	var document struct {
		StateVariables []struct {
			Name              string `xml:"name"`
			DataType          string `xml:"dataType"`
			AllowedValueRange *struct {
				Minimum string `xml:"minimum"`
				Maximum string `xml:"maximum"`
			} `xml:"allowedValueRange"`
		} `xml:"serviceStateTable>stateVariable"`
	}
	if err := xml.Unmarshal([]byte(wave5FetchSCPD(t, addr)), &document); err != nil {
		t.Fatalf("decode SCPD: %v", err)
	}
	variables := make(map[string]struct {
		dataType string
		minimum  string
		maximum  string
	}, len(document.StateVariables))
	for _, variable := range document.StateVariables {
		ranged := struct{ dataType, minimum, maximum string }{dataType: variable.DataType}
		if variable.AllowedValueRange != nil {
			ranged.minimum = variable.AllowedValueRange.Minimum
			ranged.maximum = variable.AllowedValueRange.Maximum
		}
		variables[variable.Name] = ranged
	}
	if got := variables["AVTransportURI"].dataType; got != "string" {
		t.Fatalf("AVTransportURI dataType = %q, want string", got)
	}
	tracks, ok := variables["NumberOfTracks"]
	if !ok {
		t.Fatal("NumberOfTracks state variable is missing")
	}
	if tracks.minimum != "0" || tracks.maximum != "1" {
		t.Fatalf("NumberOfTracks range = %q..%q, want 0..1", tracks.minimum, tracks.maximum)
	}
}

// TestWave5Review2RedirectCheckRejectsCallerMutation covers the redirect
// wrapper directly: the post-hook validation sees the mutated request and a
// hook that rewrites via[0] cannot fool the same-host rule.
func TestWave5Review2RedirectCheckRejectsCallerMutation(t *testing.T) {
	baseURL, err := url.Parse("http://192.168.1.20:1234/control")
	if err != nil {
		t.Fatalf("parse base URL: %v", err)
	}
	original := httptest.NewRequest(http.MethodPost, baseURL.String(), nil)
	caller := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		// Rewrite both the redirect target and the recorded first request: the
		// pre-hook copy of the original host must still reject this.
		req.URL.Host = "192.168.1.99:1234"
		if len(via) > 0 {
			via[0].URL.Host = "192.168.1.99:1234"
		}
		return nil
	}}
	checked := withDLNARedirectCheck(caller, func(target *url.URL) bool {
		return isHTTPURL(target) && dlnaHostAllowed(target.Hostname(), false)
	})
	redirect := httptest.NewRequest(http.MethodPost, "http://192.168.1.20:1234/control", nil)
	if err := checked.CheckRedirect(redirect, []*http.Request{original}); err == nil {
		t.Fatal("a caller hook rewrote the redirect away from the verified host")
	}
}
