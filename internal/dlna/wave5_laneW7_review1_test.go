package dlna

// Wave-5 Lane W5-7 Codex Sol High Review #1 regression coverage:
//   1. SOAP control keeps the verified discovery peer, also across redirects.
//   2. Connection pools are isolated per pinned peer for the same hostname.
//   3. A caller-supplied ordinary HTTP client cannot bypass discovery pinning
//      or route a verified fetch through a proxy.
//   4. A verified Auto-IP renderer passes both the SOAP URL guard and the dial
//      guard, while the reserved ranges and metadata endpoint stay blocked.
//   5. A URLBase ending in %2F keeps its last segment.
//   6. A spoofed announcement cannot suppress the real renderer's candidate.
//   7. The Auto-IP exemption is scoped to the ingress interface.
//   8. Local names and dual-stack answers verify without public answers.
//   9. GetMediaInfo reports the AVTransport:1 state values.
//  10. GetMediaInfo preserves the sender's CurrentURIMetaData.
//  11. Missing/malformed InstanceID is 402, not 718.
//  12. GetMediaInfo and GetPositionInfo share duration resolution.

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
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
)

// wave5ReviewSeenRequest records what a fake transport actually received.
type wave5ReviewSeenRequest struct {
	urlHost string
	host    string
	pin     PeerLink
	pinned  bool
}

// wave5ReviewRecordingTransport records every request and answers 200 with an
// empty body, which satisfies a control command and a SOAP action alike.
func wave5ReviewRecordingTransport(t *testing.T, seen *[]wave5ReviewSeenRequest, mu *sync.Mutex) http.RoundTripper {
	t.Helper()
	return round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		pin, pinned := req.Context().Value(lanPeerPinKey{}).(PeerLink)
		mu.Lock()
		*seen = append(*seen, wave5ReviewSeenRequest{
			urlHost: req.URL.Hostname(),
			host:    req.Host,
			pin:     pin,
			pinned:  pinned,
		})
		mu.Unlock()
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
	})
}

// TestWave5ReviewSOAPCarriesDevicePeer proves a discovered device's peer is
// applied to every SOAP control request, both when a cast connects a renderer
// and when a session command plays it. The package-test transport here is
// pin-aware (it performs no I/O), so it sees the advertised URL while the pin
// stays in the request context for the real pinned dialer.
func TestWave5ReviewSOAPCarriesDevicePeer(t *testing.T) {
	pin := netip.MustParseAddr("192.168.1.50")
	device := Device{
		ID:                     "uuid:review-pin",
		FriendlyName:           "Pinned renderer",
		AVTransportURL:         "http://renderer.local:1234/control",
		AVTransportServiceType: avTransportType,
		Peer:                   PeerLink{Addr: pin},
	}
	var mu sync.Mutex
	var seen []wave5ReviewSeenRequest
	client := &http.Client{Transport: wave5ReviewRecordingTransport(t, &seen, &mu)}

	controller := &Controller{client: *NewClient(client)}
	if _, _, err := controller.connectRenderer(t.Context(), device, "http://192.168.1.20/live", "title"); err != nil {
		t.Fatalf("connectRenderer: %v", err)
	}
	// A session command goes through the shared command gate path.
	session := &castSession{requestID: 1, device: device, commandsCtx: t.Context()}
	commandController := &Controller{client: *NewClient(client), castRequestID: 1, active: session}
	if err := commandController.Play(t.Context()); err != nil {
		t.Fatalf("Play: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 3 {
		t.Fatalf("SOAP requests = %d (%+v), want SetAVTransportURI, Play, and session Play", len(seen), seen)
	}
	for i, request := range seen {
		if !request.pinned || request.pin.Addr != pin {
			t.Fatalf("request %d pin = %+v (present %v), want %s", i, request.pin, request.pinned, pin)
		}
		if request.urlHost != "renderer.local" {
			t.Fatalf("request %d URL host = %q, want the advertised renderer name", i, request.urlHost)
		}
		if request.host != "renderer.local:1234" {
			t.Fatalf("request %d Host header = %q, want the advertised renderer name", i, request.host)
		}
	}
}

// TestWave5ReviewPerPinConnectionPoolIsolation runs two requests for the same
// hostname and port under two different pins. The pin pool must not hand the
// first peer's idle keep-alive connection to the second request: each peer gets
// its own pool keyed by the verified link.
func TestWave5ReviewPerPinConnectionPoolIsolation(t *testing.T) {
	const firstBody, secondBody = "first-peer", "second-peer"
	serverFor := func(body string) *httptest.Server {
		return httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, body)
		}))
	}
	first := serverFor(firstBody)
	first.Listener.Close()
	firstListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen IPv4 loopback: %v", err)
	}
	first.Listener = firstListener
	first.Start()
	t.Cleanup(first.Close)
	port := firstListener.Addr().(*net.TCPAddr).Port

	second := serverFor(secondBody)
	second.Listener.Close()
	secondListener, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port))
	if err != nil {
		t.Fatalf("listen IPv6 loopback on port %d: %v", port, err)
	}
	second.Listener = secondListener
	second.Start()
	t.Cleanup(second.Close)

	client := &http.Client{Transport: newPinPoolTransport(4, true)}
	fetch := func(pin netip.Addr) string {
		t.Helper()
		ctx := context.WithValue(t.Context(), lanPeerPinKey{}, PeerLink{Addr: pin})
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			fmt.Sprintf("http://renderer.test:%d/", port), nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET pinned to %s: %v", pin, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		return string(body)
	}

	if got := fetch(netip.MustParseAddr("127.0.0.1")); got != firstBody {
		t.Fatalf("first pin body = %q, want %q", got, firstBody)
	}
	// The identical hostname:port is now in the first pin's idle pool. A shared
	// transport would reuse that connection and answer with the first body.
	if got := fetch(netip.MustParseAddr("::1")); got != secondBody {
		t.Fatalf("second pin body = %q, want %q (a pooled connection crossed pins)", got, secondBody)
	}
}

// TestWave5ReviewDiscoveryIgnoresCallerProxy proves a peer-verified discovery
// fetch through an ordinary http.Client never uses the caller's proxy: the
// enforced transport replaces it with a direct dial to the verified peer.
func TestWave5ReviewDiscoveryIgnoresCallerProxy(t *testing.T) {
	var descriptionHits atomic.Int32
	description := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		descriptionHits.Add(1)
		_, _ = io.WriteString(w, round61DescriptionXML("uuid:review-proxy"))
	}))
	defer description.Close()
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		http.Error(w, "proxy must not be used", http.StatusBadGateway)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	device, err := fetchDiscoveredDescription(t.Context(), client,
		description.URL+"/description.xml", net.ParseIP("127.0.0.1"), true)
	if err != nil {
		t.Fatalf("peer-verified description: %v", err)
	}
	if device.ID != "uuid:review-proxy" {
		t.Fatalf("device = %+v", device)
	}
	if descriptionHits.Load() != 1 {
		t.Fatalf("description requests = %d, want 1", descriptionHits.Load())
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("proxy requests = %d, want 0", proxyHits.Load())
	}
}

// wave5ReviewBypassTransport is deliberately not pin-aware: a caller-supplied
// RoundTripper may proxy or dial anywhere, so the peer-pin enforcement path
// must never hand it a pinned request.
type wave5ReviewBypassTransport struct{ t *testing.T }

func (f wave5ReviewBypassTransport) RoundTrip(*http.Request) (*http.Response, error) {
	f.t.Error("an untrusted caller transport received a pinned request")
	return nil, errors.New("untrusted transport must not be used")
}

// TestWave5ReviewCustomTransportIsBypassed proves a caller-supplied custom
// RoundTripper cannot receive, rewrite, or dial a pinned description fetch:
// the package-owned pinned transport performs the exchange at the verified
// peer instead.
func TestWave5ReviewCustomTransportIsBypassed(t *testing.T) {
	var seenHost string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHost = r.Host
		_, _ = io.WriteString(w, round61DescriptionXML("uuid:review-custom"))
	}))
	defer server.Close()
	serverAddr := strings.TrimPrefix(server.URL, "http://")

	client := &http.Client{Transport: wave5ReviewBypassTransport{t: t}}
	device, err := fetchDescriptionForPeer(t.Context(), client,
		"http://"+serverAddr+"/description.xml", net.ParseIP("127.0.0.1"))
	if err != nil || device.ID != "uuid:review-custom" {
		t.Fatalf("description: device=%+v err=%v", device, err)
	}
	if seenHost != serverAddr {
		t.Fatalf("pinned request Host header = %q, want %q", seenHost, serverAddr)
	}
}

// autoIPSOAPResponse is a minimal GetTransportInfo response.
const autoIPSOAPResponse = `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>` +
	`<u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">` +
	`<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus>` +
	`<CurrentSpeed>1</CurrentSpeed></u:GetTransportInfoResponse></s:Body></s:Envelope>`

// TestWave5ReviewAutoIPSOAPControl proves a discovered Auto-IP renderer can be
// controlled: the URL guard admits the verified peer, the dial guard admits the
// usable link-local address, and an actual SOAP exchange succeeds. The reserved
// /24s and the metadata endpoint remain rejected on both paths.
func TestWave5ReviewAutoIPSOAPControl(t *testing.T) {
	// The Auto-IP exemption requires the verified ingress scope: the interface
	// that received the announcement and its local Auto-IP address.
	link := PeerLink{
		Addr:      netip.MustParseAddr("169.254.20.5"),
		Interface: "en1",
		LocalAddr: netip.MustParseAddr("169.254.20.6"),
		AutoIP:    true,
	}
	var descriptionHits atomic.Int32
	descriptionClient := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		descriptionHits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(round61DescriptionXML("uuid:review-autoip"))),
			Request:    req,
		}, nil
	})}
	devices, err := fetchDiscoveredDescriptionsForLink(t.Context(), descriptionClient,
		"http://169.254.20.5:1234/description.xml", link, false)
	if err != nil || len(devices) != 1 {
		t.Fatalf("Auto-IP description: devices=%+v err=%v", devices, err)
	}
	device := devices[0]
	if device.AVTransportURL != "http://169.254.20.5:1234/control" {
		t.Fatalf("control URL = %q", device.AVTransportURL)
	}
	if !device.Peer.AutoIP || !device.Peer.AutoIPScoped() ||
		device.Peer.Addr != netip.MustParseAddr("169.254.20.5") ||
		device.Peer.Interface != "en1" {
		t.Fatalf("device peer = %+v, want a verified Auto-IP link", device.Peer)
	}
	if descriptionHits.Load() != 1 {
		t.Fatalf("description requests = %d, want 1", descriptionHits.Load())
	}

	// A bare link-local address with no verified scope never gets the
	// exemption, even when the address itself is a usable Auto-IP host.
	unscoped := device
	unscoped.Peer = PeerLink{Addr: netip.MustParseAddr("169.254.20.5"), AutoIP: true}
	noPin := NewClient(&http.Client{Transport: round58aRoundTripper(func(*http.Request) (*http.Response, error) {
		t.Fatal("an unscoped Auto-IP control request reached the transport")
		return nil, errors.New("unreachable")
	})})
	if err := noPin.Play(unscoped.withPeerPin(t.Context()), unscoped.AVTransportURL); err == nil {
		t.Fatal("an unscoped Auto-IP control URL was accepted")
	}

	var soapURL, soapHost string
	soapClient := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		soapURL, soapHost = req.URL.Hostname(), req.Host
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(autoIPSOAPResponse)),
			Request:    req,
		}, nil
	})})
	info, err := soapClient.GetTransportInfo(device.withPeerPin(t.Context()), device.AVTransportURL)
	if err != nil {
		t.Fatalf("Auto-IP GetTransportInfo: %v", err)
	}
	if info.CurrentTransportState != "PLAYING" {
		t.Fatalf("transport state = %q", info.CurrentTransportState)
	}
	if soapURL != "169.254.20.5" || soapHost != "169.254.20.5:1234" {
		t.Fatalf("SOAP request host = %q / %q", soapURL, soapHost)
	}

	// Without the verified pin the link-local control URL stays unreachable.
	if err := noPin.Play(t.Context(), device.AVTransportURL); err == nil {
		t.Fatal("Auto-IP control URL was accepted without a verified pin")
	}
	for _, addr := range []string{"169.254.169.254", "169.254.0.5", "169.254.255.5"} {
		ctx := context.WithValue(t.Context(), lanPeerPinKey{}, PeerLink{
			Addr:      netip.MustParseAddr(addr),
			Interface: "en1",
			LocalAddr: netip.MustParseAddr("169.254.20.6"),
			AutoIP:    true,
		})
		if err := noPin.Play(ctx, "http://"+addr+"/control"); err == nil {
			t.Fatalf("reserved Auto-IP control URL %s was accepted", addr)
		}
	}

	var dialed []string
	dial := func(_ context.Context, _ string, address string) (net.Conn, error) {
		dialed = append(dialed, address)
		return nil, errors.New("recorded")
	}
	pinned := context.WithValue(t.Context(), lanPeerPinKey{}, link)
	if _, err := dialLANContext(pinned, "tcp", "renderer.local:1234", dial, false); err == nil {
		t.Fatal("recording dial returned no error")
	}
	if len(dialed) != 1 || dialed[0] != "169.254.20.5:1234" {
		t.Fatalf("Auto-IP pin dials = %v, want [169.254.20.5:1234]", dialed)
	}
	unscopedCtx := context.WithValue(t.Context(), lanPeerPinKey{},
		PeerLink{Addr: netip.MustParseAddr("169.254.20.5"), AutoIP: true})
	if _, err := dialLANContext(unscopedCtx, "tcp", "renderer.local:1234", dial, false); !errors.Is(err, errDisallowedLANHost) {
		t.Fatalf("unscoped Auto-IP pin dial error = %v, want a rejection", err)
	}
	for _, addr := range []string{"169.254.169.254", "169.254.0.5", "169.254.255.5"} {
		dialed = nil
		reserved := context.WithValue(t.Context(), lanPeerPinKey{}, PeerLink{
			Addr:      netip.MustParseAddr(addr),
			Interface: "en1",
			LocalAddr: netip.MustParseAddr("169.254.20.6"),
			AutoIP:    true,
		})
		if _, err := dialLANContext(reserved, "tcp", "renderer.local:1234", dial, false); !errors.Is(err, errDisallowedLANHost) {
			t.Fatalf("reserved pin %s dial error = %v", addr, err)
		}
		if len(dialed) != 0 {
			t.Fatalf("reserved pin %s reached the dialer: %v", addr, dialed)
		}
	}
}

// TestWave5ReviewTerminalEscapedSlashURLBase proves a URLBase ending in %2F
// keeps its last segment when a relative control URL is resolved.
func TestWave5ReviewTerminalEscapedSlashURLBase(t *testing.T) {
	base, err := url.Parse("http://192.168.1.20:8080/renderers/living%2F")
	if err != nil {
		t.Fatalf("parse base: %v", err)
	}
	resolved, err := resolveControlURL(base, "control", true)
	if err != nil {
		t.Fatalf("resolve control URL: %v", err)
	}
	const want = "http://192.168.1.20:8080/renderers/living%2F/control"
	if got := resolved.String(); got != want {
		t.Fatalf("resolved URL = %q, want %q", got, want)
	}
	if got := resolved.EscapedPath(); got != "/renderers/living%2F/control" {
		t.Fatalf("escaped path = %q", got)
	}

	body := "<root><URLBase>http://192.168.1.20:8080/renderers/living%2F</URLBase><device>" +
		"<UDN>uuid:review-escaped</UDN><serviceList><service><serviceType>" + avTransportType +
		"</serviceType><controlURL>control</controlURL></service></serviceList></device></root>"
	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	device, err := fetchDescriptionForPeer(t.Context(), client,
		"http://192.168.1.20:8080/description.xml", net.ParseIP("192.168.1.20"))
	if err != nil || device.AVTransportURL != want {
		t.Fatalf("description control URL: device=%+v err=%v", device, err)
	}
}

// TestWave5ReviewSpoofedCandidateCannotSuppressPeer proves candidates are
// deduplicated per (location, peer, interface), so a spoofed announcement for
// the real renderer's LOCATION does not consume its slot; only the verified
// sender yields a device.
func TestWave5ReviewSpoofedCandidateCannotSuppressPeer(t *testing.T) {
	locations := make(chan discoveryCandidate, 8)
	sink := &discoveryLocationSink{ctx: t.Context(), locations: locations, seen: make(map[string]struct{})}
	const location = "http://renderer.local:1234/description.xml"
	spoof := discoveryCandidate{location: location, link: PeerLink{Addr: netip.MustParseAddr("192.168.1.99")}}
	real := discoveryCandidate{location: location, link: PeerLink{Addr: netip.MustParseAddr("192.168.1.50")}}
	if !sink.offer(spoof) || !sink.offer(real) {
		t.Fatal("sink stopped accepting candidates")
	}
	if !sink.offer(spoof) {
		t.Fatal("duplicate candidate stopped the scan")
	}
	if got := len(locations); got != 2 {
		t.Fatalf("queued candidates = %d, want the spoof and the real peer", got)
	}

	wave5StubLANPeerLookup(t, map[string][]string{"renderer.local": {"192.168.1.50"}}, nil)
	var requests atomic.Int32
	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		requests.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(round61DescriptionXML("uuid:review-real"))),
			Request:    req,
		}, nil
	})}
	if _, err := fetchDiscoveredDescription(t.Context(), client, location,
		net.ParseIP("192.168.1.99"), false); err == nil {
		t.Fatal("the spoofed peer's hostname was accepted")
	}
	if requests.Load() != 0 {
		t.Fatalf("spoofed description fetches = %d, want 0", requests.Load())
	}
	device, err := fetchDiscoveredDescription(t.Context(), client, location,
		net.ParseIP("192.168.1.50"), false)
	if err != nil || device.ID != "uuid:review-real" {
		t.Fatalf("real peer description: device=%+v err=%v", device, err)
	}
	if requests.Load() != 1 {
		t.Fatalf("description fetches = %d, want only the verified peer", requests.Load())
	}
}

// TestWave5ReviewAutoIPScopeStaysOnIngressInterface proves the Auto-IP
// exemption is tied to the listener's interface: a LAN listener rejects an
// Auto-IP source even when another interface has an Auto-IP address, and the
// verified link carries the interface/local-address binding onto the Device.
func TestWave5ReviewAutoIPScopeStaysOnIngressInterface(t *testing.T) {
	autoPeer := net.ParseIP("169.254.20.5")
	lanScope := discoveryScope{
		known: true,
		iface: ssdpInterface{device: net.Interface{Name: "en0"}, ip: [4]byte{192, 168, 1, 10}},
	}
	autoScope := discoveryScope{
		known: true,
		iface: ssdpInterface{device: net.Interface{Name: "en1"}, ip: [4]byte{169, 254, 20, 5}},
	}
	if lanScope.peerAllowed(autoPeer, false) {
		t.Fatal("a LAN listener accepted an Auto-IP source")
	}
	if !autoScope.peerAllowed(autoPeer, false) {
		t.Fatal("an Auto-IP listener rejected an Auto-IP source")
	}
	link := peerLinkFor(autoPeer, autoScope)
	if !link.AutoIP || link.Interface != "en1" ||
		link.LocalAddr != netip.MustParseAddr("169.254.20.5") {
		t.Fatalf("Auto-IP link = %+v, want the ingress interface binding", link)
	}
	if got := peerLinkFor(autoPeer, lanScope); got.AutoIP || got.Interface != "" {
		t.Fatalf("LAN-scoped link = %+v, want no Auto-IP exemption", got)
	}

	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(round61DescriptionXML("uuid:review-scope"))),
			Request:    req,
		}, nil
	})}
	devices, err := fetchDiscoveredDescriptionsForLink(t.Context(), client,
		"http://169.254.20.5:1234/description.xml", link, false)
	if err != nil || len(devices) != 1 {
		t.Fatalf("Auto-IP description: devices=%+v err=%v", devices, err)
	}
	if devices[0].Peer.Interface != "en1" || !devices[0].Peer.AutoIP {
		t.Fatalf("device peer = %+v, want the ingress interface carried through", devices[0].Peer)
	}
}

// TestWave5ReviewLocalHostnameAnswers covers the widened local-name policy and
// the dual-stack resolver rule.
func TestWave5ReviewLocalHostnameAnswers(t *testing.T) {
	for host, want := range map[string]bool{
		"renderer":              true,
		"renderer.local":        true,
		"renderer.lan":          true,
		"renderer.internal":     true,
		"renderer.home":         true,
		"renderer.home.arpa":    true,
		"renderer.example.com":  false,
		"renderer.lan.evil.com": false,
	} {
		if got := lanPeerHostnameCandidate(host); got != want {
			t.Errorf("lanPeerHostnameCandidate(%q) = %t, want %t", host, got, want)
		}
	}

	peer := net.ParseIP("192.168.1.50")
	for _, tc := range []struct {
		name    string
		host    string
		answers []string
		want    bool
	}{
		{"home.arpa", "renderer.home.arpa", []string{"192.168.1.50"}, true},
		{"lan", "renderer.lan", []string{"192.168.1.50"}, true},
		{"internal", "renderer.internal", []string{"192.168.1.50"}, true},
		{"home", "renderer.home", []string{"192.168.1.50"}, true},
		{"single label", "renderer", []string{"192.168.1.50"}, true},
		{"dual stack IPv6", "renderer.local", []string{"192.168.1.50", "fe80::1"}, true},
		{"peer plus LAN", "renderer.local", []string{"192.168.1.50", "192.168.1.99"}, true},
		{"peer absent", "renderer.local", []string{"192.168.1.99"}, false},
		{"peer plus loopback", "renderer.local", []string{"192.168.1.50", "127.0.0.1"}, false},
		{"peer plus metadata", "renderer.local", []string{"192.168.1.50", "169.254.169.254"}, false},
		{"peer plus public IPv4", "renderer.local", []string{"192.168.1.50", "8.8.8.8"}, false},
		{"empty", "renderer.local", []string{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := map[string][]string{tc.host: tc.answers}
			wave5StubLANPeerLookup(t, table, nil)
			if got := hostnameResolvesOnlyToPeer(t.Context(), tc.host, peer); got != tc.want {
				t.Fatalf("hostnameResolvesOnlyToPeer(%q, %v) = %t, want %t", tc.host, tc.answers, got, tc.want)
			}
		})
	}

	// End-to-end: a .home.arpa renderer now discovers successfully.
	wave5StubLANPeerLookup(t, map[string][]string{"renderer.home.arpa": {"192.168.1.50"}}, nil)
	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(round61DescriptionXML("uuid:review-home-arpa"))),
			Request:    req,
		}, nil
	})}
	device, err := fetchDiscoveredDescription(t.Context(), client,
		"http://renderer.home.arpa:1234/description.xml", peer, false)
	if err != nil || device.ID != "uuid:review-home-arpa" {
		t.Fatalf(".home.arpa description: device=%+v err=%v", device, err)
	}
}

// TestWave5ReviewMediaInfoAVTransportValues covers the corrected GetMediaInfo
// state values and the NextAVTransportURI SCPD data type.
func TestWave5ReviewMediaInfoAVTransportValues(t *testing.T) {
	receiver := &Receiver{OnReceive: func(ReceivedMedia) {}}
	addr := secStartReceiver(t, receiver)

	scpd := wave5FetchSCPD(t, addr)
	var document struct {
		StateVariables []struct {
			Name     string `xml:"name"`
			DataType string `xml:"dataType"`
		} `xml:"serviceStateTable>stateVariable"`
	}
	if err := xml.Unmarshal([]byte(scpd), &document); err != nil {
		t.Fatalf("decode SCPD: %v", err)
	}
	types := make(map[string]string, len(document.StateVariables))
	for _, variable := range document.StateVariables {
		types[variable.Name] = variable.DataType
	}
	if types["NextAVTransportURI"] != "string" {
		t.Fatalf("NextAVTransportURI dataType = %q, want string", types["NextAVTransportURI"])
	}

	const stream = "http://192.168.1.20:8080/live"
	wave5ReceiverSOAP(t, addr, "SetAVTransportURI", soapArgument("CurrentURI", stream))
	info, _ := wave5ReceiverSOAP(t, addr, "GetMediaInfo", "")
	if info["NrTracks"] != "1" || info["PlayMedium"] != "NETWORK" {
		t.Fatalf("GetMediaInfo = %+v, want one resource on NETWORK", info)
	}
	if info["NextURI"] != "NOT_IMPLEMENTED" || info["NextURIMetaData"] != "NOT_IMPLEMENTED" {
		t.Fatalf("GetMediaInfo next URI = %+v, want NOT_IMPLEMENTED", info)
	}
}

// TestWave5ReviewMediaInfoPreservesMetaData proves a bounded, valid
// CurrentURIMetaData survives SetAVTransportURI and is returned XML-escaped,
// with generated DIDL-Lite only as the fallback.
func TestWave5ReviewMediaInfoPreservesMetaData(t *testing.T) {
	receiver := &Receiver{OnReceive: func(ReceivedMedia) {}}
	addr := secStartReceiver(t, receiver)
	const stream = "http://192.168.1.20:8080/live?a=1&b=2"
	const metadata = `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/">` +
		`<item id="supplied" parentID="0" restricted="0"><dc:title>Supplied &amp; custom</dc:title></item></DIDL-Lite>`
	wave5ReceiverSOAP(t, addr, "SetAVTransportURI",
		soapArgument("CurrentURI", stream)+soapArgument("CurrentURIMetaData", metadata))
	info, raw := wave5ReceiverSOAP(t, addr, "GetMediaInfo", "")
	if got := info["CurrentURIMetaData"]; got != metadata {
		t.Fatalf("CurrentURIMetaData = %q, want the supplied document", got)
	}
	if got := metadataTitle(info["CurrentURIMetaData"]); got != "Supplied & custom" {
		t.Fatalf("metadata title = %q", got)
	}
	if !strings.Contains(raw, "&amp;amp;") {
		t.Fatalf("GetMediaInfo did not XML-escape the supplied metadata: %s", raw)
	}
	// GetPositionInfo describes the same current media.
	position, _ := wave5ReceiverSOAP(t, addr, "GetPositionInfo", "")
	if got := position["TrackMetaData"]; got != metadata {
		t.Fatalf("TrackMetaData = %q, want the supplied document", got)
	}

	// Empty metadata falls back to a generated DIDL-Lite document.
	wave5ReceiverSOAP(t, addr, "SetAVTransportURI", soapArgument("CurrentURI", stream))
	fallback, _ := wave5ReceiverSOAP(t, addr, "GetMediaInfo", "")
	if got := fallback["CurrentURIMetaData"]; !strings.Contains(got, "<DIDL-Lite") || !strings.Contains(got, escapeXML(stream)) {
		t.Fatalf("fallback metadata = %q, want generated DIDL-Lite", got)
	}

	// Malformed metadata is not echoed; the receiver regenerates it.
	wave5ReceiverSOAP(t, addr, "SetAVTransportURI",
		soapArgument("CurrentURI", stream)+soapArgument("CurrentURIMetaData", "<not-didl>"))
	invalid, _ := wave5ReceiverSOAP(t, addr, "GetMediaInfo", "")
	if got := invalid["CurrentURIMetaData"]; got == "<not-didl>" || !strings.Contains(got, "<DIDL-Lite") {
		t.Fatalf("invalid metadata was preserved: %q", got)
	}

	// Oversized metadata is bounded and falls back as well.
	oversized := "<DIDL-Lite>" + strings.Repeat("x", maxStoredMetadataBytes) + "</DIDL-Lite>"
	wave5ReceiverSOAP(t, addr, "SetAVTransportURI",
		soapArgument("CurrentURI", stream)+soapArgument("CurrentURIMetaData", oversized))
	bounded, _ := wave5ReceiverSOAP(t, addr, "GetMediaInfo", "")
	if strings.Contains(bounded["CurrentURIMetaData"], strings.Repeat("x", 1024)) {
		t.Fatal("oversized metadata was stored")
	}
}

// wave5ReviewSOAPFault sends an action and decodes the UPnP fault code.
func wave5ReviewSOAPFault(t *testing.T, addr, serviceType, path, action, arguments string) (int, int) {
	t.Helper()
	envelope := string(BuildSOAPEnvelope(serviceType, action, arguments))
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+addr+path+"/control", strings.NewReader(envelope))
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
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read %s response: %v", action, err)
	}
	message, err := decodeSOAP(body)
	if err != nil {
		t.Fatalf("decode %s response: %v", action, err)
	}
	if message.XMLName.Local != "Fault" {
		return response.StatusCode, 0
	}
	var fault *SOAPFault
	if !errors.As(decodeSOAPFault(action, message), &fault) {
		t.Fatalf("%s: response is a fault but has no UPnP error code: %s", action, body)
	}
	return response.StatusCode, fault.Code
}

// TestWave5ReviewInstanceIDFaultCodes proves a missing or malformed InstanceID
// is Invalid Args (402) while only a valid nonzero ui4 is Invalid InstanceID
// (718). ConnectionManager actions take no InstanceID and stay unaffected.
func TestWave5ReviewInstanceIDFaultCodes(t *testing.T) {
	receiver := &Receiver{OnReceive: func(ReceivedMedia) {}}
	addr := secStartReceiver(t, receiver)

	for _, tc := range []struct {
		name      string
		arguments string
		wantCode  int
	}{
		{name: "missing", arguments: "", wantCode: 402},
		{name: "non-numeric", arguments: soapArgument("InstanceID", "abc"), wantCode: 402},
		{name: "negative", arguments: soapArgument("InstanceID", "-1"), wantCode: 402},
		{name: "too large", arguments: soapArgument("InstanceID", "4294967296"), wantCode: 402},
		{name: "nonzero ui4", arguments: soapArgument("InstanceID", "1"), wantCode: 718},
		{name: "zero", arguments: instanceZero, wantCode: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, code := wave5ReviewSOAPFault(t, addr, avTransportType, avTransportPath,
				"GetTransportInfo", tc.arguments)
			if code != tc.wantCode {
				t.Fatalf("GetTransportInfo fault = %d (HTTP %d), want %d", code, status, tc.wantCode)
			}
			if tc.wantCode == 0 {
				if status != http.StatusOK {
					t.Fatalf("GetTransportInfo HTTP = %d, want 200", status)
				}
				return
			}
			if status != http.StatusInternalServerError {
				t.Fatalf("fault HTTP = %d, want 500", status)
			}
		})
	}

	// ConnectionManager has no InstanceID argument; an action without one must
	// not be rejected by the AVTransport argument validation.
	status, code := wave5ReviewSOAPFault(t, addr, connectionManagerType, connectionManagerPath,
		"GetProtocolInfo", "")
	if status != http.StatusOK || code != 0 {
		t.Fatalf("GetProtocolInfo = HTTP %d code %d, want success", status, code)
	}
}

// TestWave5ReviewSharedDurationResolution proves a receiver configured only
// with PositionProvider reports the live duration from GetMediaInfo even when
// GetMediaInfo is called first, matching GetPositionInfo.
func TestWave5ReviewSharedDurationResolution(t *testing.T) {
	receiver := &Receiver{
		OnReceive: func(ReceivedMedia) {},
		PositionProvider: func() (time.Duration, time.Duration) {
			return 5 * time.Second, 42 * time.Second
		},
	}
	addr := secStartReceiver(t, receiver)
	wave5ReceiverSOAP(t, addr, "SetAVTransportURI",
		soapArgument("CurrentURI", "http://192.168.1.20:8080/live"))
	wave5ReceiverSOAP(t, addr, "Play", "")

	info, _ := wave5ReceiverSOAP(t, addr, "GetMediaInfo", "")
	if info["MediaDuration"] != "00:00:42" {
		t.Fatalf("GetMediaInfo first MediaDuration = %q, want the live 00:00:42", info["MediaDuration"])
	}
	position, _ := wave5ReceiverSOAP(t, addr, "GetPositionInfo", "")
	if position["TrackDuration"] != "00:00:42" {
		t.Fatalf("GetPositionInfo TrackDuration = %q, want 00:00:42", position["TrackDuration"])
	}
	if position["RelTime"] != "00:00:05" {
		t.Fatalf("GetPositionInfo RelTime = %q, want 00:00:05", position["RelTime"])
	}
	// A second GetMediaInfo keeps reporting the same duration.
	again, _ := wave5ReceiverSOAP(t, addr, "GetMediaInfo", "")
	if again["MediaDuration"] != "00:00:42" {
		t.Fatalf("second GetMediaInfo MediaDuration = %q", again["MediaDuration"])
	}
}
