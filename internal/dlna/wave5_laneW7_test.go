package dlna

// Wave-5 Lane W5-7 regression coverage for the four Audit M P2 findings:
//   1. MediaRenderer answered 401 to mandatory AVTransport:1 queries.
//   2. SSDP dropped every interface and peer on an RFC 3927 Auto-IP network.
//   3. SSDP ignored renderers whose LOCATION or service URLs used a hostname.
//   4. A slashless URLBase lost percent-encoded path segments when a relative
//      control URL was resolved.

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// wave5SCPDAction is one action entry of a rendered SCPD document.
type wave5SCPDAction struct {
	Name      string `xml:"name"`
	Arguments []struct {
		Name                 string `xml:"name"`
		RelatedStateVariable string `xml:"relatedStateVariable"`
	} `xml:"argumentList>argument"`
}

func wave5FetchSCPD(t *testing.T, addr string) string {
	t.Helper()
	response, err := http.Get("http://" + addr + avTransportPath + "/scpd.xml")
	if err != nil {
		t.Fatalf("GET SCPD: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read SCPD: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET SCPD = HTTP %d", response.StatusCode)
	}
	return string(body)
}

// wave5ReceiverSOAP performs one receiver SOAP call and returns the decoded
// response arguments plus the raw XML body.
func wave5ReceiverSOAP(t *testing.T, addr, action, arguments string) (map[string]string, string) {
	t.Helper()
	envelope := string(BuildSOAPEnvelope(avTransportType, action, instanceZero+arguments))
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+addr+avTransportPath+"/control", strings.NewReader(envelope))
	if err != nil {
		t.Fatalf("NewRequest %s: %v", action, err)
	}
	request.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	request.Header.Set("SOAPAction", `"`+avTransportType+"#"+action+`"`)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("%s: %v", action, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read %s response: %v", action, err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("%s = HTTP %d: %s", action, response.StatusCode, body)
	}
	message, err := decodeSOAP(body)
	if err != nil {
		t.Fatalf("decode %s response: %v", action, err)
	}
	if message.XMLName.Local != action+"Response" {
		t.Fatalf("%s response body = %q", action, message.XMLName.Local)
	}
	decoded, err := soapArgumentValues(message.Element)
	if err != nil {
		t.Fatalf("decode %s arguments: %v", action, err)
	}
	return decoded, string(body)
}

// TestWave5ReceiverMandatoryAVTransportActions proves the receiver publishes
// and answers the AVTransport:1 actions control points query before casting.
// A 401 Invalid Action here makes renderers disappear from "Cast to Device".
func TestWave5ReceiverMandatoryAVTransportActions(t *testing.T) {
	receiver := &Receiver{OnReceive: func(ReceivedMedia) {}}
	addr := secStartReceiver(t, receiver)

	scpd := wave5FetchSCPD(t, addr)
	var document struct {
		Actions        []wave5SCPDAction `xml:"actionList>action"`
		StateVariables []struct {
			Name string `xml:"name"`
		} `xml:"serviceStateTable>stateVariable"`
	}
	if err := xml.Unmarshal([]byte(scpd), &document); err != nil {
		t.Fatalf("decode SCPD: %v", err)
	}
	stateVariables := make(map[string]bool, len(document.StateVariables))
	for _, variable := range document.StateVariables {
		stateVariables[variable.Name] = true
	}
	actions := make(map[string]wave5SCPDAction, len(document.Actions))
	for _, action := range document.Actions {
		actions[action.Name] = action
	}
	for _, required := range []string{"GetMediaInfo", "GetDeviceCapabilities", "GetTransportSettings"} {
		action, ok := actions[required]
		if !ok {
			t.Fatalf("SCPD does not advertise mandatory action %s", required)
		}
		for _, argument := range action.Arguments {
			if !stateVariables[argument.RelatedStateVariable] {
				t.Errorf("%s argument %s references missing state variable %s",
					required, argument.Name, argument.RelatedStateVariable)
			}
		}
	}

	// A renderer with no media still answers GetMediaInfo successfully. With
	// no resource the playback medium is NONE, and the unimplemented next-URI
	// variables report NOT_IMPLEMENTED.
	empty, _ := wave5ReceiverSOAP(t, addr, "GetMediaInfo", "")
	if empty["NrTracks"] != "0" || empty["CurrentURI"] != "" || empty["CurrentURIMetaData"] != "" ||
		empty["NextURI"] != "NOT_IMPLEMENTED" || empty["NextURIMetaData"] != "NOT_IMPLEMENTED" ||
		empty["PlayMedium"] != "NONE" || empty["RecordMedium"] != "NOT_IMPLEMENTED" ||
		empty["WriteStatus"] != "NOT_IMPLEMENTED" || empty["MediaDuration"] != "00:00:00" {
		t.Fatalf("empty GetMediaInfo = %+v", empty)
	}

	stream := "http://192.168.1.20:8080/live?a=1&b=2"
	title := "Wave & <5>"
	wave5ReceiverSOAP(t, addr, "SetAVTransportURI",
		soapArgument("CurrentURI", stream)+soapArgument("CurrentURIMetaData", BuildDIDLLite(title, stream)))

	info, raw := wave5ReceiverSOAP(t, addr, "GetMediaInfo", "")
	if info["NrTracks"] != "1" || info["CurrentURI"] != stream {
		t.Fatalf("GetMediaInfo = %+v, want the current stream", info)
	}
	if got := metadataTitle(info["CurrentURIMetaData"]); got != title {
		t.Fatalf("CurrentURIMetaData title = %q, want %q", got, title)
	}
	if !strings.Contains(raw, "a=1&amp;b=2") {
		t.Fatalf("GetMediaInfo did not XML-escape CurrentURI: %s", raw)
	}
	if !strings.Contains(raw, "&amp;lt;") && !strings.Contains(raw, "&amp;amp;") {
		t.Fatalf("GetMediaInfo did not XML-escape metadata: %s", raw)
	}

	capabilities, _ := wave5ReceiverSOAP(t, addr, "GetDeviceCapabilities", "")
	if capabilities["PlayMedia"] != "NETWORK" || capabilities["RecMedia"] != "NOT_IMPLEMENTED" ||
		capabilities["RecQualityModes"] != "NOT_IMPLEMENTED" {
		t.Fatalf("GetDeviceCapabilities = %+v", capabilities)
	}
	settings, _ := wave5ReceiverSOAP(t, addr, "GetTransportSettings", "")
	if settings["PlayMode"] != "NORMAL" || settings["RecQualityMode"] != "NOT_IMPLEMENTED" {
		t.Fatalf("GetTransportSettings = %+v", settings)
	}
}

// TestWave5SSDPAutoIPPolicy covers the narrow RFC 3927 exemption: usable
// Auto-IP hosts are accepted only for a scan with an Auto-IP interface, while
// the reserved /24s and the cloud metadata endpoint stay blocked everywhere.
func TestWave5SSDPAutoIPPolicy(t *testing.T) {
	for _, value := range []string{"169.254.1.0", "169.254.20.5", "169.254.168.255", "169.254.170.1", "169.254.254.255"} {
		address := netip.MustParseAddr(value)
		if !isAutoIPAddr(address) {
			t.Errorf("isAutoIPAddr(%s) = false, want true", value)
		}
		if _, ok := isUsableSSDPIPv4(net.ParseIP(value)); !ok {
			t.Errorf("isUsableSSDPIPv4(%s) rejected an Auto-IP interface address", value)
		}
	}
	for _, value := range []string{"169.254.0.1", "169.254.0.255", "169.254.169.254", "169.254.255.1", "169.254.255.255"} {
		address := netip.MustParseAddr(value)
		if isAutoIPAddr(address) {
			t.Errorf("isAutoIPAddr(%s) = true, want a reserved rejection", value)
		}
		if _, ok := isUsableSSDPIPv4(net.ParseIP(value)); ok {
			t.Errorf("isUsableSSDPIPv4(%s) accepted a reserved Auto-IP address", value)
		}
		if discoveryPeerAllowed(net.ParseIP(value), false, true) {
			t.Errorf("discoveryPeerAllowed(%s) accepted a reserved Auto-IP peer", value)
		}
	}

	candidate := func(name, addr string) ssdpInterfaceCandidate {
		return ssdpInterfaceCandidate{
			device: net.Interface{Name: name, Flags: net.FlagUp | net.FlagMulticast},
			addrs:  []net.Addr{&net.IPAddr{IP: net.ParseIP(addr)}},
		}
	}
	auto := selectSSDPInterfaces([]ssdpInterfaceCandidate{candidate("en0", "169.254.20.5")})
	if len(auto) != 1 || auto[0].ip != [4]byte{169, 254, 20, 5} {
		t.Fatalf("sole Auto-IP interface selection = %+v", auto)
	}
	if !discoveryAllowsAutoIP(auto) {
		t.Fatal("Auto-IP interface did not enable the discovery exemption")
	}
	if selected := selectSSDPInterfaces([]ssdpInterfaceCandidate{candidate("en0", "169.254.169.254")}); len(selected) != 0 {
		t.Fatalf("cloud metadata interface address selected: %+v", selected)
	}
	both := selectSSDPInterfaces([]ssdpInterfaceCandidate{
		candidate("en0", "192.168.1.5"),
		candidate("en1", "169.254.20.5"),
	})
	if len(both) != 2 || both[0].ip != [4]byte{192, 168, 1, 5} || both[1].ip != [4]byte{169, 254, 20, 5} {
		t.Fatalf("LAN/Auto-IP ordering = %+v", both)
	}

	if !discoveryPeerAllowed(net.ParseIP("169.254.20.5"), false, true) {
		t.Fatal("Auto-IP peer rejected in an Auto-IP scan")
	}
	if discoveryPeerAllowed(net.ParseIP("169.254.20.5"), false, false) {
		t.Fatal("Auto-IP peer accepted without an Auto-IP interface")
	}
	if !discoveryPeerAllowed(net.ParseIP("192.168.1.5"), false, false) {
		t.Fatal("ordinary private peer rejected")
	}

	peer := net.ParseIP("169.254.20.5")
	scoped := PeerLink{
		Addr:      netip.MustParseAddr("169.254.20.5"),
		Interface: "en1",
		LocalAddr: netip.MustParseAddr("169.254.20.6"),
		AutoIP:    true,
	}
	var hits atomic.Int32
	client := &http.Client{Transport: round58aRoundTripper(func(request *http.Request) (*http.Response, error) {
		hits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(round61DescriptionXML("uuid:wave5-autoip"))),
			Request:    request,
		}, nil
	})}
	devices, err := fetchDiscoveredDescriptionsForLink(t.Context(), client, "http://169.254.20.5:1234/description.xml", scoped, false)
	if err != nil || len(devices) != 1 || devices[0].AVTransportURL != "http://169.254.20.5:1234/control" {
		t.Fatalf("Auto-IP peer description: devices=%+v err=%v", devices, err)
	}
	if _, err := fetchDiscoveredDescription(t.Context(), client, "http://169.254.20.5:1234/description.xml", peer, false); err == nil {
		t.Fatal("an unscoped Auto-IP peer was accepted")
	}
	if _, err := fetchDiscoveredDescription(t.Context(), client, "http://169.254.169.254/description.xml", net.ParseIP("169.254.169.254"), false); err == nil {
		t.Fatal("cloud metadata peer was accepted")
	}
	if _, err := fetchDiscoveredDescription(t.Context(), client, "http://169.254.0.5/description.xml", net.ParseIP("169.254.0.5"), false); err == nil {
		t.Fatal("reserved Auto-IP peer was accepted")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("description fetches = %d, want only the usable Auto-IP peer", got)
	}
}

// wave5StubLANPeerLookup replaces both the system resolver and the .local mDNS
// fallback seams for one test so hostname rejection tests never query the live LAN.
func wave5StubLANPeerLookup(t *testing.T, table map[string][]string, calls *atomic.Int32) {
	t.Helper()
	original := lookupLANPeerHost
	originalMDNS := lookupMDNSPeer
	t.Cleanup(func() {
		lookupLANPeerHost = original
		lookupMDNSPeer = originalMDNS
	})
	lookupLANPeerHost = func(ctx context.Context, host string) ([]netip.Addr, error) {
		if calls != nil {
			calls.Add(1)
		}
		values, ok := table[host]
		if !ok {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		addresses := make([]netip.Addr, 0, len(values))
		for _, value := range values {
			address, err := netip.ParseAddr(value)
			if err != nil {
				return nil, err
			}
			addresses = append(addresses, address)
		}
		return addresses, nil
	}
	lookupMDNSPeer = func(ctx context.Context, host string, link PeerLink) ([]netip.Addr, error) {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
}

// TestWave5SSDPHostnameRendererPinnedToPeer proves a renderer that names
// itself by DHCP or mDNS hostname is discovered once the bounded resolver maps
// the name to the announcing peer, that the request keeps the hostname in the
// Host header, and that the enforced transport addresses the connection to the
// pinned peer instead of resolving the hostname again.
func TestWave5SSDPHostnameRendererPinnedToPeer(t *testing.T) {
	peer := net.ParseIP("192.168.1.50")
	wave5StubLANPeerLookup(t, map[string][]string{"renderer.local": {"192.168.1.50"}}, nil)

	var requests atomic.Int32
	var pinValue PeerLink
	var pinFound bool
	var hostHeader string
	client := &http.Client{Transport: round58aRoundTripper(func(request *http.Request) (*http.Response, error) {
		requests.Add(1)
		pinValue, pinFound = request.Context().Value(lanPeerPinKey{}).(PeerLink)
		// The package-test transport is pin-aware and performs no I/O, so it
		// receives the advertised URL; the pin in the request context is what a
		// real pinned dialer uses instead of resolving the hostname again.
		if got := request.URL.Hostname(); got != "renderer.local" {
			t.Errorf("request URL hostname = %q, want the advertised renderer name", got)
		}
		hostHeader = request.Host
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(round61DescriptionXML("uuid:wave5-hostname"))),
			Request:    request,
		}, nil
	})}

	device, err := fetchDiscoveredDescription(t.Context(), client,
		"http://renderer.local:1234/description.xml", peer, false)
	if err != nil {
		t.Fatalf("hostname description: %v", err)
	}
	if device.AVTransportURL != "http://renderer.local:1234/control" {
		t.Fatalf("control URL = %q, want the hostname URL", device.AVTransportURL)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("description requests = %d, want 1", got)
	}
	if !pinFound || pinValue.Addr != netip.MustParseAddr("192.168.1.50") {
		t.Fatalf("verified peer pin = %+v (present %v), want 192.168.1.50", pinValue, pinFound)
	}
	if hostHeader != "renderer.local:1234" {
		t.Fatalf("Host header = %q, want the advertised renderer name", hostHeader)
	}
	if device.Peer.Addr != netip.MustParseAddr("192.168.1.50") {
		t.Fatalf("device peer = %+v, want the verified peer", device.Peer)
	}

	control, err := url.Parse("http://renderer.local:1234/control")
	if err != nil {
		t.Fatalf("parse control URL: %v", err)
	}
	if !verifyLANPeerURL(t.Context(), control, peer, false, false) {
		t.Fatal("verifyLANPeerURL rejected a hostname that maps to the peer")
	}
	metadata, err := url.Parse("http://169.254.169.254/latest/meta-data/")
	if err != nil {
		t.Fatalf("parse metadata URL: %v", err)
	}
	if verifyLANPeerURL(t.Context(), metadata, net.ParseIP("169.254.169.254"), false, true) {
		t.Fatal("verifyLANPeerURL accepted the cloud metadata endpoint")
	}

	// A hostname resolving to an Auto-IP peer is accepted by the same narrow
	// policy only when the peer carries the verified Auto-IP scope.
	autoPeer := net.ParseIP("169.254.20.5")
	wave5StubLANPeerLookup(t, map[string][]string{"renderer.local": {"169.254.20.5"}}, nil)
	client = &http.Client{Transport: round58aRoundTripper(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(round61DescriptionXML("uuid:wave5-autoip-name"))),
			Request:    request,
		}, nil
	})}
	autoLink := PeerLink{
		Addr:      netip.MustParseAddr("169.254.20.5"),
		Interface: "en1",
		LocalAddr: netip.MustParseAddr("169.254.20.6"),
		AutoIP:    true,
	}
	if _, err := fetchDiscoveredDescriptionsForLink(t.Context(), client, "http://renderer.local:1234/description.xml", autoLink, false); err != nil {
		t.Fatalf("Auto-IP hostname description: %v", err)
	}
	if _, err := fetchDiscoveredDescription(t.Context(), client, "http://renderer.local:1234/description.xml", autoPeer, false); err == nil {
		t.Fatal("an unscoped Auto-IP hostname description was accepted")
	}
}

// TestWave5SSDPHostnameRendererRejectedUnlessPeer proves a hostname is only
// trusted when every resolved address is the announcing peer and the name is a
// DHCP/mDNS style name; loopback, metadata, public names, and mixed answers
// never reach the transport.
func TestWave5SSDPHostnameRendererRejectedUnlessPeer(t *testing.T) {
	peer := net.ParseIP("192.168.1.50")
	for _, tc := range []struct {
		name    string
		host    string
		answers []string
		lookups int32
	}{
		{name: "other private host", host: "renderer.local", answers: []string{"192.168.1.99"}, lookups: 1},
		{name: "loopback", host: "renderer.local", answers: []string{"127.0.0.1"}, lookups: 1},
		{name: "metadata", host: "renderer.local", answers: []string{"169.254.169.254"}, lookups: 1},
		{name: "empty answer", host: "renderer.local", answers: []string{}, lookups: 1},
		{name: "unresolvable", host: "printer.local", lookups: 1},
		{name: "public multi-label", host: "renderer.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := make(map[string][]string)
			if tc.answers != nil {
				table[tc.host] = tc.answers
			}
			var lookups atomic.Int32
			wave5StubLANPeerLookup(t, table, &lookups)
			var requests atomic.Int32
			client := &http.Client{Transport: round58aRoundTripper(func(request *http.Request) (*http.Response, error) {
				requests.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(round61DescriptionXML("uuid:wave5-reject"))),
					Request:    request,
				}, nil
			})}
			if _, err := fetchDiscoveredDescription(t.Context(), client,
				"http://"+tc.host+":1234/description.xml", peer, false); err == nil {
				t.Fatal("hostname description was accepted")
			}
			if got := requests.Load(); got != 0 {
				t.Fatalf("description requests = %d, want 0", got)
			}
			if got := lookups.Load(); got != tc.lookups {
				t.Fatalf("resolver calls = %d, want %d", got, tc.lookups)
			}
		})
	}
}

// TestWave5SSDPHostnameControlURLMustResolveToPeer proves service URLs are
// subject to the same hostname policy as LOCATION.
func TestWave5SSDPHostnameControlURLMustResolveToPeer(t *testing.T) {
	peer := net.ParseIP("192.168.1.50")
	wave5StubLANPeerLookup(t, map[string][]string{
		"renderer.local": {"192.168.1.50"},
		"other.local":    {"192.168.1.99"},
	}, nil)

	onPeer := strings.Replace(round61DescriptionXML("uuid:wave5-control-name"),
		"/control", "http://renderer.local:1234/control", 1)
	client := &http.Client{Transport: round58aRoundTripper(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(onPeer)),
			Request:    request,
		}, nil
	})}
	device, err := fetchDiscoveredDescription(t.Context(), client,
		"http://renderer.local:1234/description.xml", peer, false)
	if err != nil || device.AVTransportURL != "http://renderer.local:1234/control" {
		t.Fatalf("on-peer hostname control URL: device=%+v err=%v", device, err)
	}

	offPeer := strings.Replace(round61DescriptionXML("uuid:wave5-control-name"),
		"/control", "http://other.local:1234/control", 1)
	client = &http.Client{Transport: round58aRoundTripper(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(offPeer)),
			Request:    request,
		}, nil
	})}
	if _, err := fetchDiscoveredDescription(t.Context(), client,
		"http://renderer.local:1234/description.xml", peer, false); err == nil {
		t.Fatal("off-peer hostname control URL was accepted")
	}
}

// TestWave5LANPeerPinDialsVerifiedPeer proves the shared LAN transport dials
// the verified peer address instead of resolving the request hostname again.
func TestWave5LANPeerPinDialsVerifiedPeer(t *testing.T) {
	pin := netip.MustParseAddr("192.168.1.50")
	ctx := context.WithValue(t.Context(), lanPeerPinKey{}, PeerLink{Addr: pin})
	var dialed []string
	record := func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("recorded")
	}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		dialed = append(dialed, address)
		return record(ctx, network, address)
	}
	if _, err := dialLANContext(ctx, "tcp", "renderer.local:1234", dial, false); err == nil {
		t.Fatal("recording dial returned no error")
	}
	if len(dialed) != 1 || dialed[0] != "192.168.1.50:1234" {
		t.Fatalf("pinned dials = %v, want [192.168.1.50:1234]", dialed)
	}

	// Without a pin, the general guard still rejects the metadata endpoint and
	// never hands it to the dialer.
	dialed = nil
	if _, err := dialLANContext(t.Context(), "tcp", "169.254.169.254:80", dial, false); !errors.Is(err, errDisallowedLANHost) {
		t.Fatalf("metadata dial error = %v, want errDisallowedLANHost", err)
	}
	if len(dialed) != 0 {
		t.Fatalf("metadata endpoint reached the dialer: %v", dialed)
	}

	// A pin to the metadata endpoint or a reserved Auto-IP /24 is rejected by
	// the pin guard even though the peer was "verified" by a caller.
	for _, addr := range []string{"169.254.169.254", "169.254.0.5", "169.254.255.5"} {
		reserved := context.WithValue(t.Context(), lanPeerPinKey{}, PeerLink{
			Addr:      netip.MustParseAddr(addr),
			Interface: "en1",
			LocalAddr: netip.MustParseAddr("169.254.20.6"),
			AutoIP:    true,
		})
		if _, err := dialLANContext(reserved, "tcp", "renderer.local:1234", dial, false); !errors.Is(err, errDisallowedLANHost) {
			t.Fatalf("reserved pin %s error = %v, want errDisallowedLANHost", addr, err)
		}
	}
}

// TestWave5ResolveControlURLPreservesEscapedPath covers the slashless URLBase
// bug: appending to Path alone discarded RawPath and turned %2F into a path
// separator, addressing the wrong SOAP endpoint.
func TestWave5ResolveControlURLPreservesEscapedPath(t *testing.T) {
	base, err := url.Parse("http://192.168.1.20:8080/renderers/living%2Froom")
	if err != nil {
		t.Fatalf("parse base: %v", err)
	}
	resolved, err := resolveControlURL(base, "control", true)
	if err != nil {
		t.Fatalf("resolve control URL: %v", err)
	}
	const wantEscaped = "http://192.168.1.20:8080/renderers/living%2Froom/control"
	if got := resolved.String(); got != wantEscaped {
		t.Fatalf("resolved URL = %q, want %q", got, wantEscaped)
	}
	if got := resolved.EscapedPath(); got != "/renderers/living%2Froom/control" {
		t.Fatalf("escaped path = %q", got)
	}
	if got := resolved.RawPath; got != "/renderers/living%2Froom/control" {
		t.Fatalf("raw path = %q", got)
	}
	if got := resolved.Path; got != "/renderers/living/room/control" {
		t.Fatalf("decoded path = %q", got)
	}

	// Query-only references extend the base URI without gaining a separator,
	// and still keep the encoded segment.
	query, err := resolveControlURL(base, "?ctl=avt", true)
	if err != nil {
		t.Fatalf("resolve query reference: %v", err)
	}
	if got := query.String(); got != "http://192.168.1.20:8080/renderers/living%2Froom?ctl=avt" {
		t.Fatalf("query reference = %q", got)
	}

	// The same case through a full description parse.
	body := "<root><URLBase>http://192.168.1.20:8080/renderers/living%2Froom</URLBase><device><UDN>uuid:wave5-escaped</UDN>" +
		"<serviceList><service><serviceType>" + avTransportType + "</serviceType><controlURL>control</controlURL></service></serviceList></device></root>"
	peer := net.ParseIP("192.168.1.20")
	client := &http.Client{Transport: round58aRoundTripper(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    request,
		}, nil
	})}
	device, err := fetchDescriptionForPeer(t.Context(), client, "http://192.168.1.20:8080/description.xml", peer)
	if err != nil || device.AVTransportURL != wantEscaped {
		t.Fatalf("description control URL: device=%+v err=%v", device, err)
	}
}
