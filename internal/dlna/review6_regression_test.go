package dlna

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
)

// TestReview6PeerLinkPinsPeerSubnetSource covers the multi-homed NIC case: the
// interface's preferred address belongs to another attached subnet, so a
// private peer on 10.50.0.0/24 must be dialed from the interface's
// 10.50.0.10 address rather than 192.168.1.10. A peer on a subnet the NIC does
// not carry keeps the egress interface pin with no source bind.
func TestReview6PeerLinkPinsPeerSubnetSource(t *testing.T) {
	const ingress = 7
	interfaces := selectSSDPInterfaces([]ssdpInterfaceCandidate{{
		device: net.Interface{Index: ingress, Name: "en0", Flags: net.FlagUp | net.FlagMulticast},
		addrs: []net.Addr{
			&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.IPv4(10, 50, 0, 10), Mask: net.CIDRMask(24, 32)},
		},
	}})
	if len(interfaces) != 1 {
		t.Fatalf("selected interfaces = %+v, want one", interfaces)
	}
	scope := discoveryScopeForIngress(&ipv4.ControlMessage{IfIndex: ingress}, discoveryScope{}, interfaces)

	link := peerLinkFor(net.IPv4(10, 50, 0, 50), scope)
	if link.Interface != "en0" || link.InterfaceIndex != ingress {
		t.Fatalf("link = %+v, want the ingress interface pin", link)
	}
	if want := netip.MustParseAddr("10.50.0.10"); link.LocalAddr != want {
		t.Fatalf("LocalAddr = %v, want the peer's subnet address %v", link.LocalAddr, want)
	}
	dialer := peerDialerForLink(&net.Dialer{}, link)
	local, ok := dialer.LocalAddr.(*net.TCPAddr)
	if !ok || !local.IP.Equal(net.IPv4(10, 50, 0, 10)) {
		t.Fatalf("dial source = %v, want 10.50.0.10", dialer.LocalAddr)
	}
	if dialer.Control == nil {
		t.Fatal("dialer lost the egress interface pin")
	}

	offLink := peerLinkFor(net.IPv4(172, 16, 0, 50), scope)
	if offLink.InterfaceIndex != ingress {
		t.Fatalf("off-link link = %+v, want the ingress interface pin", offLink)
	}
	if offLink.LocalAddr.IsValid() {
		t.Fatalf("off-link LocalAddr = %v, want it unset so the kernel picks the source", offLink.LocalAddr)
	}
	offDialer := peerDialerForLink(&net.Dialer{}, offLink)
	if offDialer.LocalAddr != nil || offDialer.Control == nil {
		t.Fatalf("off-link dialer LocalAddr=%v Control set=%t, want source unset with the interface pin",
			offDialer.LocalAddr, offDialer.Control != nil)
	}
}

// TestReview6AnnouncementIngressMetadataBeforeJoin proves the announcement
// socket enables per-packet ingress metadata between binding and joining the
// multicast group. On Darwin the kernel attaches ancillary data when a
// datagram is queued, so joining first would discard early NOTIFYs.
func TestReview6AnnouncementIngressMetadataBeforeJoin(t *testing.T) {
	originalBind, originalJoin, originalReader := announcementSocketBind, announcementSocketJoin, newSSDPDatagramReader
	t.Cleanup(func() {
		announcementSocketBind, announcementSocketJoin, newSSDPDatagramReader = originalBind, originalJoin, originalReader
	})
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen loopback socket: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	var order []string
	announcementSocketBind = func(*net.UDPAddr) (*net.UDPConn, error) {
		order = append(order, "bind")
		return conn, nil
	}
	newSSDPDatagramReader = func(c *net.UDPConn) ssdpDatagramReader {
		order = append(order, "ingress-metadata")
		return udpDatagramReader{conn: c}
	}
	announcementSocketJoin = func(*net.UDPConn, *net.Interface, net.IP) error {
		order = append(order, "join-group")
		return nil
	}

	joined, err := listenAnnouncementSocketForInterface(nil)
	if err != nil {
		t.Fatalf("listen announcement socket: %v", err)
	}
	if joined != conn {
		t.Fatalf("returned socket = %p, want the bound socket %p", joined, conn)
	}
	want := []string{"bind", "ingress-metadata", "join-group"}
	if !slices.Equal(order, want) {
		t.Fatalf("socket setup order = %v, want %v", order, want)
	}
}

// TestReview6AnnouncementJoinFailureClosesSocket proves a failed join releases
// the already-bound socket instead of leaking it.
func TestReview6AnnouncementJoinFailureClosesSocket(t *testing.T) {
	originalBind, originalJoin, originalReader := announcementSocketBind, announcementSocketJoin, newSSDPDatagramReader
	t.Cleanup(func() {
		announcementSocketBind, announcementSocketJoin, newSSDPDatagramReader = originalBind, originalJoin, originalReader
	})
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen loopback socket: %v", err)
	}
	announcementSocketBind = func(*net.UDPAddr) (*net.UDPConn, error) { return conn, nil }
	newSSDPDatagramReader = func(c *net.UDPConn) ssdpDatagramReader { return udpDatagramReader{conn: c} }
	announcementSocketJoin = func(*net.UDPConn, *net.Interface, net.IP) error {
		return errors.New("join failed")
	}
	group, err := net.ResolveUDPAddr("udp4", ssdpGroup)
	if err != nil {
		t.Fatal(err)
	}
	if joined, err := listenAnnouncementMulticastSocket(nil, group); err == nil || joined != nil {
		t.Fatalf("failed join returned socket=%v err=%v, want nil and an error", joined, err)
	}
	if err := conn.SetReadDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("socket after failed join is still open: %v", err)
	}
}

// TestReview6SOAPRejectsMisplacedXMLDeclarations proves an XML declaration is
// rejected anywhere except the first token of the document, including inside a
// skipped SOAP Header and inside the action element consumed by DecodeElement.
func TestReview6SOAPRejectsMisplacedXMLDeclarations(t *testing.T) {
	const declaration = `<?xml version="1.0"?>`
	const envelope = "http://schemas.xmlsoap.org/soap/envelope/"
	const action = "urn:schemas-upnp-org:service:AVTransport:1"
	legal := declaration + `<s:Envelope xmlns:s="` + envelope + `"><s:Header><h:Auth xmlns:h="urn:test">ok</h:Auth></s:Header>` +
		`<s:Body><u:Play xmlns:u="` + action + `"/></s:Body></s:Envelope>`
	if message, err := decodeSOAP([]byte(legal)); err != nil || message.XMLName.Local != "Play" {
		t.Fatalf("legal envelope with a leading declaration failed: message=%+v err=%v", message, err)
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "declaration inside Header",
			body: `<s:Envelope xmlns:s="` + envelope + `"><s:Header>` + declaration +
				`<h:Auth xmlns:h="urn:test">ok</h:Auth></s:Header><s:Body><u:Play xmlns:u="` + action + `"/></s:Body></s:Envelope>`,
		},
		{
			name: "empty declaration inside Header",
			body: `<s:Envelope xmlns:s="` + envelope + `"><s:Header><?xml?><h:Auth xmlns:h="urn:test">ok</h:Auth></s:Header>` +
				`<s:Body><u:Play xmlns:u="` + action + `"/></s:Body></s:Envelope>`,
		},
		{
			name: "declaration inside action",
			body: `<s:Envelope xmlns:s="` + envelope + `"><s:Body><u:Play xmlns:u="` + action + `">` + declaration +
				`<InstanceID>0</InstanceID></u:Play></s:Body></s:Envelope>`,
		},
		{
			name: "declaration inside skipped element",
			body: `<s:Envelope><Body><Get/></Body><Extra><?xml?></Extra></s:Envelope>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeSOAP([]byte(tc.body)); err == nil {
				t.Fatal("misplaced XML declaration was accepted")
			}
		})
	}
}

// TestReview6RejectedDIDLDoesNotSupplyTitle proves a DIDL document rejected by
// the strict metadata validator cannot still populate the receiver title or the
// regenerated DIDL-Lite.
func TestReview6RejectedDIDLDoesNotSupplyTitle(t *testing.T) {
	const stream = "http://192.168.1.20:8080/live"
	const leaked = "Rejected DIDL Title"
	for _, metadata := range []string{
		`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><?xml?><item><title>` + leaked + `</title></item></DIDL-Lite>`,
		`<?xml?><DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item><title>` + leaked + `</title></item></DIDL-Lite>`,
	} {
		run := &receiverRun{}
		if _, _, fault := run.applyAction("SetAVTransportURI", map[string]string{
			"CurrentURI":         stream,
			"CurrentURIMetaData": metadata,
		}); fault != nil {
			t.Fatalf("SetAVTransportURI faulted: %+v", fault)
		}
		if run.media.Title != "" {
			t.Fatalf("rejected DIDL supplied title %q", run.media.Title)
		}
		if run.uriMetaData != "" {
			t.Fatalf("rejected DIDL was stored: %q", run.uriMetaData)
		}
		if didl := run.currentMetaDataLocked(); strings.Contains(didl, leaked) {
			t.Fatalf("regenerated DIDL carries the rejected title: %s", didl)
		}
	}

	const valid = `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item><title>Accepted</title></item></DIDL-Lite>`
	run := &receiverRun{}
	if _, _, fault := run.applyAction("SetAVTransportURI", map[string]string{
		"CurrentURI":         stream,
		"CurrentURIMetaData": valid,
	}); fault != nil {
		t.Fatalf("valid metadata faulted: %+v", fault)
	}
	if run.media.Title != "Accepted" {
		t.Fatalf("valid DIDL title = %q, want Accepted", run.media.Title)
	}
}

// TestReview6MDNSStrictNAPTR covers malformed NAPTR RDATA (RFC 3403 §4.1):
// zero length, truncated fixed fields and character-strings, and a missing,
// truncated, compressed, or trailing replacement name invalidates the response.
func TestReview6MDNSStrictNAPTR(t *testing.T) {
	const (
		host = "renderer.local"
		id   = 0x3456
	)
	query, err := buildMDNSQueryWithID(host, id)
	if err != nil {
		t.Fatal(err)
	}
	valid := buildWave5Review2MDNSResponse(query, netip.MustParseAddr("192.168.1.50"))
	good := []byte{0, 10, 0, 20, 1, 's', 0, 0, 0}
	compressed := []byte{0, 10, 0, 20, 0, 0, 0, 0xc0, 12}
	for _, tc := range []struct {
		name  string
		rdata []byte
		ok    bool
	}{
		{"valid NAPTR", good, true},
		{"compressed replacement", compressed, false},
		{"zero length", nil, false},
		{"truncated fixed fields", []byte{0, 10, 0}, false},
		{"truncated flags", []byte{0, 10, 0, 20, 4, 's'}, false},
		{"truncated services", []byte{0, 10, 0, 20, 0, 3, 'x'}, false},
		{"missing replacement", []byte{0, 10, 0, 20, 0, 0, 0}, false},
		{"trailing replacement bytes", []byte{0, 10, 0, 20, 0, 0, 0, 0, 0}, false},
		{"truncated replacement label", []byte{0, 10, 0, 20, 0, 0, 0, 4, 'x'}, false},
		{"dangling compression pointer", []byte{0, 10, 0, 20, 0, 0, 0, 0xc0}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, section := range []struct {
				name  string
				count int
			}{{"answer", 6}, {"authority", 8}, {"additional", 10}} {
				packet := append([]byte(nil), valid...)
				packet[section.count+1]++
				packet = appendReview4MDNSRecord(packet, 12, 35, tc.rdata)
				if _, ok := parseMDNSAResponseStrict(packet, host, id); ok != tc.ok {
					t.Fatalf("%s section: packet valid = %t, want %t", section.name, ok, tc.ok)
				}
			}
		})
	}
}

// TestReview6MDNSNAPTRRegistersReplacementBoundary proves the validated
// replacement name registers its label boundaries for later compression
// pointers, like every other name-bearing record type.
func TestReview6MDNSNAPTRRegistersReplacementBoundary(t *testing.T) {
	const (
		host = "renderer.local"
		id   = 0x3457
	)
	query, err := buildMDNSQueryWithID(host, id)
	if err != nil {
		t.Fatal(err)
	}
	packet := buildWave5Review2MDNSResponse(query, netip.MustParseAddr("192.168.1.50"))
	packet[7] += 2 // Three answers: the A record, the NAPTR, and the pointer record.
	// order, preference, three empty character-strings, then replacement "x."
	replacementStart := len(packet) + 12 + 7
	packet = appendReview4MDNSRecord(packet, 12, 35, []byte{0, 10, 0, 20, 0, 0, 0, 1, 'x', 0})
	// Point a later owner name at the replacement's label boundary.
	packet = appendReview4MDNSRecord(packet, replacementStart, 1, []byte{192, 168, 1, 51})
	if _, ok := parseMDNSAResponseStrict(packet, host, id); !ok {
		t.Fatal("NAPTR replacement name boundary was not registered for compression")
	}
}
