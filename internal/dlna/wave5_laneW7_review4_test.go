package dlna

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
)

func TestReview4PrivatePeerRetainsUnlistedIngress(t *testing.T) {
	const ingress = 42
	scope := discoveryScopeForIngress(&ipv4.ControlMessage{IfIndex: ingress}, discoveryScope{}, nil)
	link := peerLinkFor(net.IPv4(192, 168, 1, 50), scope)
	if link.InterfaceIndex != ingress || link.AutoIP {
		t.Fatalf("private peer link = %+v, want ingress index %d without Auto-IP scope", link, ingress)
	}
}

func TestReview4UnauthorizedAutoIPCannotReuseConnection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer server.Close()

	pool := newPinPoolTransport(2, false)
	defer pool.CloseIdleConnections()
	allowed := PeerLink{
		Addr:           netip.MustParseAddr("169.254.20.5"),
		InterfaceIndex: 8,
		LocalAddr:      netip.MustParseAddr("169.254.20.6"),
		AutoIP:         true,
	}
	denied := allowed
	denied.AutoIP = false

	// Exercise real HTTP keep-alive without requiring a host Auto-IP alias.
	entry := pool.entryFor(allowed)
	entry.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return dialPeerLink(ctx, network, address, allowed, func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		})
	}

	request := func(ctx context.Context, link PeerLink) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			return err
		}
		resp, err := pool.transportFor(link).RoundTrip(req)
		if err != nil {
			return err
		}
		_, readErr := io.Copy(io.Discard, resp.Body)
		return errors.Join(readErr, resp.Body.Close())
	}

	if err := request(t.Context(), allowed); err != nil {
		t.Fatalf("warm authorized connection: %v", err)
	}
	reused := false
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
	})
	if err := request(ctx, allowed); err != nil || !reused {
		t.Fatalf("authorized keep-alive request: reused=%t err=%v", reused, err)
	}
	if err := request(t.Context(), denied); !errors.Is(err, errDisallowedLANHost) {
		t.Errorf("unauthorized request with a warm connection: got %v, want %v", err, errDisallowedLANHost)
	}
	if denied.dedupKey() == allowed.dedupKey() {
		t.Error("authorized and unauthorized pins have the same pool key")
	}
	if len(pool.pinned) != 1 || pool.pinned[allowed.dedupKey()] != entry {
		t.Fatalf("unauthorized request changed the pool: %v", pool.pinned)
	}
}

func TestReview4MDNSKnownRecordData(t *testing.T) {
	const (
		host = "renderer.local"
		id   = 0x1234
	)
	query, err := buildMDNSQueryWithID(host, id)
	if err != nil {
		t.Fatal(err)
	}
	valid := buildWave5Review2MDNSResponse(query, netip.MustParseAddr("192.168.1.50"))
	for _, tc := range []struct {
		name string
		typ  uint16
		good []byte
		bad  []byte
	}{
		{"A", 1, []byte{192, 168, 1, 50}, []byte{1}},
		{"AAAA", 28, make([]byte, 16), make([]byte, 15)},
		{"PTR", 12, []byte{0xc0, 12}, []byte{0xc0, 12, 0}},
		{"CNAME", 5, []byte{0xc0, 12}, []byte{0xc0}},
		{"NS", 2, []byte{0xc0, 12}, []byte{0x40}},
		{"SRV", 33, []byte{0, 0, 0, 0, 0, 80, 1, 'x', 0}, []byte{0, 0, 0, 0, 0, 80}},
		{"TXT", 16, []byte{1, 'a', 0, 1, 'b'}, []byte{1, 'a', 2, 'b'}},
		{"NSEC", 47, []byte{0xc0, 12, 0, 1, 0x40}, []byte{0xc0, 12, 0, 2, 0x40}},
		{"NSEC descending windows", 47, []byte{0xc0, 12, 0, 1, 0x40}, []byte{0xc0, 12, 1, 1, 0x40, 0, 1, 0x40}},
		{"NSEC padded window", 47, []byte{0xc0, 12, 0, 1, 0x40}, []byte{0xc0, 12, 0, 2, 0x40, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, section := range []struct {
				name  string
				count int
			}{{"answer", 6}, {"authority", 8}, {"additional", 10}} {
				t.Run(section.name, func(t *testing.T) {
					for _, fixture := range []struct {
						rdata []byte
						ok    bool
					}{{tc.good, true}, {tc.bad, false}} {
						packet := append([]byte(nil), valid...)
						packet[section.count+1]++
						packet = appendReview4MDNSRecord(packet, 12, tc.typ, fixture.rdata)
						if _, ok := parseMDNSAResponseStrict(packet, host, id); ok != fixture.ok {
							t.Errorf("rdata %x: packet valid = %t, want %t", fixture.rdata, ok, fixture.ok)
						}
					}
				})
			}
		})
	}
}

func TestReview4MDNSCompressionRequiresParsedBoundary(t *testing.T) {
	const (
		host = "renderer.local"
		id   = 0x1234
	)
	query, err := buildMDNSQueryWithID(host, id)
	if err != nil {
		t.Fatal(err)
	}
	answer := buildWave5Review2MDNSResponse(query, netip.MustParseAddr("192.168.1.50"))
	for _, tc := range []struct {
		name   string
		typ    uint16
		rdata  []byte
		offset int
		ok     bool
	}{
		{"middle of A data looks like a root label", 1, []byte{192, 0, 1, 50}, 1, false},
		{"middle of PTR label looks like a root label", 12, []byte{2, 'x', 0, 0}, 2, false},
		{"PTR suffix", 12, []byte{1, 'x', 1, 'y', 0}, 2, true},
		{"CNAME compression pointer", 5, []byte{0xc0, 12}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			packet := append([]byte(nil), answer...)
			packet[11] = 2
			rdataStart := len(packet) + 12
			packet = appendReview4MDNSRecord(packet, 12, tc.typ, tc.rdata)
			packet = appendReview4MDNSRecord(packet, rdataStart+tc.offset, 1, []byte{192, 168, 1, 51})
			if _, ok := parseMDNSAResponseStrict(packet, host, id); ok != tc.ok {
				t.Fatalf("packet valid = %t, want %t", ok, tc.ok)
			}
		})
	}
}

func appendReview4MDNSRecord(packet []byte, ownerOffset int, typ uint16, data []byte) []byte {
	packet = binary.BigEndian.AppendUint16(packet, 0xc000|uint16(ownerOffset))
	packet = binary.BigEndian.AppendUint16(packet, typ)
	packet = append(packet, 0, 1, 0, 0, 0, 10) // IN, TTL 10
	packet = binary.BigEndian.AppendUint16(packet, uint16(len(data)))
	return append(packet, data...)
}

func TestReview4XMLDocumentBoundaries(t *testing.T) {
	const declaration = `<?xml version="1.0" encoding="UTF-8"?>`
	for _, parser := range []struct {
		name  string
		root  string
		valid func(string) bool
	}{
		{"SOAP", "<Envelope><Body><Get/></Body></Envelope>", func(s string) bool {
			_, err := decodeSOAP([]byte(s))
			return err == nil
		}},
		{"DIDL", "<DIDL-Lite/>", func(s string) bool {
			return sanitizeCurrentURIMetaData(s) != ""
		}},
	} {
		t.Run(parser.name, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				text string
				ok   bool
			}{
				{"leading BOM", "\xef\xbb\xbf" + declaration + parser.root, true},
				{"double BOM", "\xef\xbb\xbf\xef\xbb\xbf" + parser.root, false},
				{"misplaced BOM", " \xef\xbb\xbf" + parser.root, false},
				{"literal whitespace", " \t\r\n" + parser.root + "\r\n\t ", true},
				{"leading space reference", "&#x20;" + parser.root, false},
				{"trailing space reference", parser.root + "&#x20;", false},
				{"leading NEL reference", "&#x85;" + parser.root, false},
				{"trailing NEL reference", parser.root + "&#x85;", false},
				{"leading CDATA", "<![CDATA[ ]]>" + parser.root, false},
				{"trailing CDATA", parser.root + "<![CDATA[ ]]>", false},
				{"leading empty CDATA", "<![CDATA[]]>" + parser.root, false},
				{"trailing empty CDATA", parser.root + "<![CDATA[]]>", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if got := parser.valid(tc.text); got != tc.ok {
						t.Fatalf("document valid = %t, want %t", got, tc.ok)
					}
				})
			}
		})
	}
}

type review4DatagramReader struct {
	ssdpDatagramReader
	read func([]byte) (int, *ipv4.ControlMessage, net.Addr, error)
}

func (r review4DatagramReader) ReadFrom(p []byte) (int, *ipv4.ControlMessage, net.Addr, error) {
	return r.read(p)
}

type review4MDNSConn struct {
	net.PacketConn
	query []byte
}

func (c *review4MDNSConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	c.query = append([]byte(nil), p...)
	return len(p), nil
}

func TestReview4ScopedMDNSRequiresIngressAndOnLinkSource(t *testing.T) {
	const ifIndex = 424242
	iface := ssdpInterface{
		device:   net.Interface{Index: ifIndex},
		ip:       [4]byte{192, 168, 1, 10},
		prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")},
	}
	setupErr := errors.New("packet info unavailable")
	originalDial, originalReader := mdnsQueryDial, openMDNSIngressReader
	t.Cleanup(func() { mdnsQueryDial, openMDNSIngressReader = originalDial, originalReader })

	for _, tc := range []struct {
		name      string
		cm        *ipv4.ControlMessage
		source    string
		unknown   bool
		enableErr error
		ok        bool
	}{
		{name: "missing metadata", source: "192.168.1.50"},
		{name: "missing ingress index", cm: &ipv4.ControlMessage{}, source: "192.168.1.50"},
		{name: "wrong ingress", cm: &ipv4.ControlMessage{IfIndex: 2}, source: "192.168.1.50"},
		{name: "off-link SSDP peer", cm: &ipv4.ControlMessage{IfIndex: ifIndex}, source: "192.168.2.50"},
		{name: "unknown subnet", cm: &ipv4.ControlMessage{IfIndex: ifIndex}, source: "192.168.1.50", unknown: true},
		{name: "matching ingress and subnet", cm: &ipv4.ControlMessage{IfIndex: ifIndex}, source: "192.168.1.50", ok: true},
		{name: "cannot enable metadata", source: "192.168.1.50", enableErr: setupErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer socket.Close()
			conn := &review4MDNSConn{PacketConn: socket}
			mdnsQueryDial = func(ssdpInterface) (net.PacketConn, net.Addr, error) {
				return conn, &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: mdnsPort}, nil
			}
			peer := netip.MustParseAddr(tc.source)
			var reads int
			openMDNSIngressReader = func(receiving net.PacketConn) (ssdpDatagramReader, error) {
				if receiving != conn || len(conn.query) != 0 {
					t.Fatal("ingress metadata setup did not precede sending the query")
				}
				if tc.enableErr != nil {
					return nil, tc.enableErr
				}
				return review4DatagramReader{read: func(p []byte) (int, *ipv4.ControlMessage, net.Addr, error) {
					reads++
					if reads > 1 {
						return 0, nil, nil, io.EOF
					}
					reply := buildWave5Review2MDNSResponse(conn.query, peer)
					return copy(p, reply), tc.cm, &net.UDPAddr{IP: peer.AsSlice(), Port: mdnsPort}, nil
				}}, nil
			}

			queryIface := iface
			if tc.unknown {
				queryIface.prefixes = nil
				queryIface.ip = [4]byte{}
			}
			link := PeerLink{Addr: peer, InterfaceIndex: ifIndex}
			addrs, err := mdnsLookupPeer(t.Context(), "renderer.local", link, []ssdpInterface{queryIface})
			switch {
			case tc.enableErr != nil:
				if !errors.Is(err, tc.enableErr) || len(addrs) != 0 || len(conn.query) != 0 {
					t.Fatalf("failed setup: addrs=%v err=%v query=%x", addrs, err, conn.query)
				}
			case tc.ok:
				if err != nil || len(addrs) != 1 || addrs[0] != peer {
					t.Fatalf("valid scoped reply: addrs=%v err=%v", addrs, err)
				}
			default:
				if len(addrs) != 0 || !errors.Is(err, io.EOF) || reads != 2 {
					t.Fatalf("scoped reply was not rejected: addrs=%v err=%v reads=%d", addrs, err, reads)
				}
			}
		})
	}
}

func TestReview4MDNSFailsOnMulticastSetupError(t *testing.T) {
	setupErr := errors.New("multicast interface unavailable")
	var opened *net.UDPConn
	original := configureMDNSMulticast
	t.Cleanup(func() { configureMDNSMulticast = original })
	configureMDNSMulticast = func(conn *net.UDPConn, iface ssdpInterface) error {
		opened = conn
		if iface.device.Index != 42 {
			t.Errorf("configured multicast interface index %d, want 42", iface.device.Index)
		}
		return setupErr
	}
	link := PeerLink{Addr: netip.MustParseAddr("192.168.1.50"), InterfaceIndex: 42}
	addrs, err := mdnsLookupPeer(t.Context(), "renderer.local", link, mdnsInterfacesForLink(link, nil))
	if len(addrs) != 0 || !errors.Is(err, setupErr) {
		t.Errorf("failed multicast setup: addrs=%v err=%v", addrs, err)
	}
	if opened == nil {
		t.Fatal("multicast interface setup was never attempted")
	}
	defer opened.Close()
	if err := opened.SetReadDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("socket after failed multicast setup: %v, want closed", err)
	}
}
