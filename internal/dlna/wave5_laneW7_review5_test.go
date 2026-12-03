package dlna

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
)

// TestReview5SSDPEnablesIngressMetadataBeforeMSearch covers Finding 1 (P2):
// the SSDP scan must initialize the ingress-metadata datagram reader (enabling
// IP_RECVPKTINFO / IP_RECVIF / IP_PKTINFO) strictly before transmitting the
// first M-SEARCH datagram so fast replies queued before the read loop starts
// still carry kernel ingress interface metadata on live loopback sockets.
func TestReview5SSDPEnablesIngressMetadataBeforeMSearch(t *testing.T) {
	descServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = io.WriteString(w, round61DescriptionXML("uuid:review5-fast-reply"))
	}))
	defer descServer.Close()

	responder, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen loopback responder: %v", err)
	}
	defer responder.Close()

	var (
		readerInitialized   atomic.Bool
		firstMSearchSeen    atomic.Bool
		msearchBeforeReader atomic.Bool
		readerSawIfIndex    atomic.Int64
	)

	origReader := newSSDPDatagramReader
	t.Cleanup(func() { newSSDPDatagramReader = origReader })
	newSSDPDatagramReader = func(conn *net.UDPConn) ssdpDatagramReader {
		if firstMSearchSeen.Load() {
			msearchBeforeReader.Store(true)
		}
		realReader := origReader(conn)
		readerInitialized.Store(true)
		return review4DatagramReader{
			ssdpDatagramReader: realReader,
			read: func(p []byte) (int, *ipv4.ControlMessage, net.Addr, error) {
				n, cm, from, err := realReader.ReadFrom(p)
				if err == nil && cm != nil && cm.IfIndex > 0 {
					readerSawIfIndex.Store(int64(cm.IfIndex))
				}
				return n, cm, from, err
			},
		}
	}

	reply := []byte(fmt.Sprintf(
		"HTTP/1.1 200 OK\r\nST: %s\r\nUSN: uuid:review5-fast-reply::%s\r\nLOCATION: %s/description.xml\r\n\r\n",
		mediaRendererType, mediaRendererType, descServer.URL,
	))
	responderDone := make(chan error, 1)
	go func() {
		_ = responder.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 4096)
		_, from, err := responder.ReadFromUDP(buf)
		if err != nil {
			responderDone <- err
			return
		}
		firstMSearchSeen.Store(true)
		if !readerInitialized.Load() {
			msearchBeforeReader.Store(true)
		}
		// Reply immediately on the first M-SEARCH datagram to exercise the
		// fast-reply race window on the live loopback socket.
		_, err = responder.WriteToUDP(reply, from)
		responderDone <- err
	}()

	devices, err := discoverAt(t.Context(), directLANClient, 600*time.Millisecond, responder.LocalAddr().String(), nil)
	if err != nil {
		t.Fatalf("discoverAt: %v", err)
	}
	if err := <-responderDone; err != nil {
		t.Fatalf("loopback responder: %v", err)
	}
	if !readerInitialized.Load() {
		t.Fatal("newSSDPDatagramReader was never called")
	}
	if !firstMSearchSeen.Load() {
		t.Fatal("loopback responder never received M-SEARCH")
	}
	if msearchBeforeReader.Load() {
		t.Fatal("M-SEARCH was sent before ingress-metadata datagram reader was initialized")
	}
	if got := readerSawIfIndex.Load(); got <= 0 {
		t.Fatalf("live loopback reply ingress IfIndex = %d, want > 0", got)
	}
	if len(devices) != 1 || devices[0].ID != "uuid:review5-fast-reply" {
		t.Fatalf("discovered devices = %+v, want uuid:review5-fast-reply", devices)
	}
}

// TestReview5MergeDiscoveredDevicesPrefersVerifiedScope covers Finding 2 (P3):
// when merging duplicate results for the same UDN, location, and peer IP, a
// verified ingress interface pin must upgrade an earlier unscoped entry and
// must never be overwritten by a later unscoped entry.
func TestReview5MergeDiscoveredDevicesPrefersVerifiedScope(t *testing.T) {
	const (
		udn = "uuid:review5-merge-scope"
		loc = "http://192.168.1.50:1234/description.xml"
	)
	peerIP := netip.MustParseAddr("192.168.1.50")
	unscoped := Device{
		ID:       udn,
		Location: loc,
		Peer:     PeerLink{Addr: peerIP},
	}
	indexOnly := Device{
		ID:       udn,
		Location: loc,
		Peer: PeerLink{
			Addr:           peerIP,
			InterfaceIndex: 7,
		},
	}
	fullScoped := Device{
		ID:       udn,
		Location: loc,
		Peer: PeerLink{
			Addr:           peerIP,
			Interface:      "en0",
			InterfaceIndex: 7,
			LocalAddr:      netip.MustParseAddr("192.168.1.10"),
		},
	}

	t.Run("unscoped then scoped upgrades PeerLink", func(t *testing.T) {
		byID := make(map[string]Device)
		mergeDiscoveredDevices(byID, []Device{unscoped})
		mergeDiscoveredDevices(byID, []Device{fullScoped})
		if got := byID[udn].Peer; got != fullScoped.Peer {
			t.Fatalf("merged Peer = %+v, want %+v", got, fullScoped.Peer)
		}
	})

	t.Run("scoped then unscoped keeps PeerLink", func(t *testing.T) {
		byID := make(map[string]Device)
		mergeDiscoveredDevices(byID, []Device{fullScoped})
		mergeDiscoveredDevices(byID, []Device{unscoped})
		if got := byID[udn].Peer; got != fullScoped.Peer {
			t.Fatalf("merged Peer = %+v, want %+v", got, fullScoped.Peer)
		}
	})

	t.Run("unscoped then index-only then full upgrades monotonically", func(t *testing.T) {
		byID := make(map[string]Device)
		mergeDiscoveredDevices(byID, []Device{unscoped})
		mergeDiscoveredDevices(byID, []Device{indexOnly})
		if got := byID[udn].Peer; got != indexOnly.Peer {
			t.Fatalf("after index-only merge Peer = %+v, want %+v", got, indexOnly.Peer)
		}
		mergeDiscoveredDevices(byID, []Device{fullScoped})
		if got := byID[udn].Peer; got != fullScoped.Peer {
			t.Fatalf("after full merge Peer = %+v, want %+v", got, fullScoped.Peer)
		}
	})

	t.Run("AutoIP scoped beats unscoped regardless of order", func(t *testing.T) {
		autoIP := netip.MustParseAddr("169.254.20.5")
		autoLoc := "http://169.254.20.5:1234/description.xml"
		autoUnscoped := Device{
			ID:       udn,
			Location: autoLoc,
			Peer:     PeerLink{Addr: autoIP},
		}
		autoScoped := Device{
			ID:       udn,
			Location: autoLoc,
			Peer: PeerLink{
				Addr:           autoIP,
				Interface:      "en1",
				InterfaceIndex: 9,
				LocalAddr:      netip.MustParseAddr("169.254.20.6"),
				AutoIP:         true,
			},
		}
		for _, order := range [][]Device{{autoUnscoped, autoScoped}, {autoScoped, autoUnscoped}} {
			byID := make(map[string]Device)
			mergeDiscoveredDevices(byID, order)
			if got := byID[udn].Peer; got != autoScoped.Peer || !got.AutoIPScoped() {
				t.Fatalf("merged AutoIP Peer = %+v, want %+v", got, autoScoped.Peer)
			}
		}
	})

	t.Run("different peer IP does not overwrite", func(t *testing.T) {
		otherPeer := Device{
			ID:       udn,
			Location: loc,
			Peer: PeerLink{
				Addr:           netip.MustParseAddr("192.168.1.99"),
				Interface:      "en0",
				InterfaceIndex: 7,
				LocalAddr:      netip.MustParseAddr("192.168.1.10"),
			},
		}
		byID := make(map[string]Device)
		mergeDiscoveredDevices(byID, []Device{unscoped})
		mergeDiscoveredDevices(byID, []Device{otherPeer})
		if got := byID[udn].Peer; got != unscoped.Peer {
			t.Fatalf("different peer IP overwrote existing entry: got %+v, want %+v", got, unscoped.Peer)
		}
	})

	t.Run("two scoped interfaces converge deterministically", func(t *testing.T) {
		scopedA := fullScoped
		scopedB := fullScoped
		scopedB.Peer.Interface = "en1"
		scopedB.Peer.InterfaceIndex = 8

		byAB := make(map[string]Device)
		mergeDiscoveredDevices(byAB, []Device{scopedA, scopedB})
		byBA := make(map[string]Device)
		mergeDiscoveredDevices(byBA, []Device{scopedB, scopedA})
		if byAB[udn].Peer != byBA[udn].Peer {
			t.Fatalf("merge order changed result: AB=%+v BA=%+v", byAB[udn].Peer, byBA[udn].Peer)
		}
	})
}

// buildExactSizeMDNSResponse builds a valid mDNS A-record response whose total
// wire size is exactSize bytes by appending one valid Additional TXT record.
func buildExactSizeMDNSResponse(t *testing.T, query []byte, answerIP netip.Addr, exactSize int) []byte {
	t.Helper()
	base := buildWave5Review2MDNSResponse(query, answerIP)
	remaining := exactSize - len(base)
	if remaining < 13 {
		t.Fatalf("cannot pad %d-byte response to %d bytes", len(base), exactSize)
	}
	rdataLen := remaining - 12
	txt := make([]byte, 0, rdataLen)
	for rem := rdataLen; rem > 0; {
		if rem > 256 {
			txt = append(txt, 255)
			for range 255 {
				txt = append(txt, 'a')
			}
			rem -= 256
		} else {
			txt = append(txt, byte(rem-1))
			for range rem - 1 {
				txt = append(txt, 'a')
			}
			rem = 0
		}
	}
	packet := append([]byte(nil), base...)
	packet[11]++ // ARCOUNT += 1
	packet = appendReview4MDNSRecord(packet, 12, 16, txt)
	if len(packet) != exactSize {
		t.Fatalf("padded mDNS packet len = %d, want %d", len(packet), exactSize)
	}
	return packet
}

type review5TruncatingUDPConn struct {
	net.PacketConn
	query []byte
	reply []byte
	from  *net.UDPAddr
	flags int
	reads int
}

func (c *review5TruncatingUDPConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	c.query = append([]byte(nil), p...)
	return len(p), nil
}

func (c *review5TruncatingUDPConn) ReadMsgUDP(b, _ []byte) (int, int, int, *net.UDPAddr, error) {
	c.reads++
	if c.reads > 1 {
		return 0, 0, 0, nil, io.EOF
	}
	return copy(b, c.reply), 0, c.flags, c.from, nil
}

// TestReview5MDNSRejectsOversizedAndTruncatedDatagrams covers Finding 3 (P3):
// oversized mDNS datagrams (> mdnsMaxPacketSize) whose first mdnsMaxPacketSize
// bytes form a complete valid DNS packet must be rejected rather than silently
// truncated and accepted, and MSG_TRUNC datagrams must also be rejected.
func TestReview5MDNSRejectsOversizedAndTruncatedDatagrams(t *testing.T) {
	const host = "renderer.local"
	answerIP := netip.MustParseAddr("127.0.0.1")

	// Sanity check: direct parser rejects > mdnsMaxPacketSize too.
	sampleQuery, err := buildMDNSQueryWithID(host, 0x4242)
	if err != nil {
		t.Fatal(err)
	}
	exactPacket := buildExactSizeMDNSResponse(t, sampleQuery, answerIP, mdnsMaxPacketSize)
	if addrs, ok := parseMDNSAResponseStrict(exactPacket, host, 0x4242); !ok || len(addrs) != 1 || addrs[0] != answerIP {
		t.Fatalf("exact %d-byte response: addrs=%v ok=%t, want %v", mdnsMaxPacketSize, addrs, ok, answerIP)
	}
	if _, ok := parseMDNSAResponseStrict(append(append([]byte(nil), exactPacket...), 0x00), host, 0x4242); ok {
		t.Fatalf("direct parser accepted %d-byte packet (> mdnsMaxPacketSize)", mdnsMaxPacketSize+1)
	}

	// Live loopback UDP test: exact 9000-byte packet is accepted; 9001-byte and
	// 9064-byte packets with the exact valid 9000-byte prefix are rejected.
	for _, tc := range []struct {
		name      string
		extraByte int
		wantOK    bool
	}{
		{name: "exact max size accepted", extraByte: 0, wantOK: true},
		{name: "max size plus 1 byte rejected", extraByte: 1, wantOK: false},
		{name: "max size plus 64 bytes rejected", extraByte: 64, wantOK: false},
	} {
		t.Run("loopback_"+tc.name, func(t *testing.T) {
			responder, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatalf("listen loopback responder: %v", err)
			}
			defer responder.Close()

			origDial := mdnsQueryDial
			t.Cleanup(func() { mdnsQueryDial = origDial })
			mdnsQueryDial = func(ssdpInterface) (net.PacketConn, net.Addr, error) {
				conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					return nil, nil, err
				}
				return conn, responder.LocalAddr(), nil
			}

			responderErr := make(chan error, 1)
			go func() {
				_ = responder.SetReadDeadline(time.Now().Add(2 * time.Second))
				qBuf := make([]byte, 1024)
				qn, from, err := responder.ReadFromUDP(qBuf)
				if err != nil {
					responderErr <- err
					return
				}
				pkt := buildExactSizeMDNSResponse(t, qBuf[:qn], answerIP, mdnsMaxPacketSize)
				if tc.extraByte > 0 {
					pkt = append(pkt, make([]byte, tc.extraByte)...)
				}
				_, err = responder.WriteToUDP(pkt, from)
				responderErr <- err
			}()

			ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
			defer cancel()
			addrs, _ := mdnsLookupPeer(ctx, host, PeerLink{}, []ssdpInterface{{}})
			if err := <-responderErr; err != nil {
				t.Fatalf("loopback responder: %v", err)
			}
			gotOK := len(addrs) == 1 && addrs[0] == answerIP
			if gotOK != tc.wantOK {
				t.Fatalf("mdnsLookupPeer(extra=%d): addrs=%v ok=%t, want %t", tc.extraByte, addrs, gotOK, tc.wantOK)
			}
		})
	}

	// Verify MSG_TRUNC flag via ReadMsgUDP rejects even a short valid response.
	if mdnsMsgTruncFlag != 0 {
		t.Run("ReadMsgUDP_MSG_TRUNC_rejected", func(t *testing.T) {
			dummySock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer dummySock.Close()
			peer := netip.MustParseAddr("192.168.1.50")
			dest := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: mdnsPort}
			fake := &review5TruncatingUDPConn{
				PacketConn: dummySock,
				from:       &net.UDPAddr{IP: peer.AsSlice(), Port: mdnsPort},
				flags:      mdnsMsgTruncFlag,
			}
			origDial := mdnsQueryDial
			t.Cleanup(func() { mdnsQueryDial = origDial })
			fakeWrapper := &review5DynamicTruncConn{review5TruncatingUDPConn: fake, peer: peer}
			mdnsQueryDial = func(ssdpInterface) (net.PacketConn, net.Addr, error) {
				return fakeWrapper, dest, nil
			}
			addrs, err := mdnsLookupPeer(t.Context(), host, PeerLink{Addr: peer}, []ssdpInterface{{}})
			if len(addrs) != 0 || !errors.Is(err, io.EOF) {
				t.Fatalf("MSG_TRUNC response was not rejected: addrs=%v err=%v", addrs, err)
			}
		})
	}

	// Verify winPktInfoDatagramReader turns winsockMsgTrunc into errDatagramTruncated
	// and scoped mdnsLookupPeer skips the truncated packet rather than parsing it.
	t.Run("winPktInfo_MSG_TRUNC_rejected", func(t *testing.T) {
		const ifIndex = 19
		peer := netip.MustParseAddr("192.168.1.50")
		iface := ssdpInterface{
			device:   net.Interface{Index: ifIndex},
			ip:       [4]byte{192, 168, 1, 10},
			prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")},
		}
		dummySock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer dummySock.Close()
		conn := &review4MDNSConn{PacketConn: dummySock}

		origDial, origReader := mdnsQueryDial, openMDNSIngressReader
		t.Cleanup(func() { mdnsQueryDial, openMDNSIngressReader = origDial, origReader })
		mdnsQueryDial = func(ssdpInterface) (net.PacketConn, net.Addr, error) {
			return conn, &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: mdnsPort}, nil
		}
		openMDNSIngressReader = func(net.PacketConn) (ssdpDatagramReader, error) {
			return &winPktInfoDatagramReader{
				conn: &review5LazyWinTruncReader{
					query:   &conn.query,
					peer:    peer,
					ifIndex: ifIndex,
				},
				ptrSize: 8,
			}, nil
		}
		addrs, err := mdnsLookupPeer(t.Context(), host, PeerLink{Addr: peer, InterfaceIndex: ifIndex}, []ssdpInterface{iface})
		if len(addrs) != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("winPktInfo MSG_TRUNC response was not rejected: addrs=%v err=%v", addrs, err)
		}
	})

	// Verify scoped ingressReader receives a mdnsMaxPacketSize+1 buffer and
	// rejects a 9001-byte packet whose 9000-byte prefix is a valid DNS response.
	t.Run("scoped_ingress_oversized_rejected", func(t *testing.T) {
		const ifIndex = 23
		peer := netip.MustParseAddr("192.168.1.50")
		iface := ssdpInterface{
			device:   net.Interface{Index: ifIndex},
			ip:       [4]byte{192, 168, 1, 10},
			prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")},
		}
		dummySock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer dummySock.Close()
		conn := &review4MDNSConn{PacketConn: dummySock}

		origDial, origReader := mdnsQueryDial, openMDNSIngressReader
		t.Cleanup(func() { mdnsQueryDial, openMDNSIngressReader = origDial, origReader })
		mdnsQueryDial = func(ssdpInterface) (net.PacketConn, net.Addr, error) {
			return conn, &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: mdnsPort}, nil
		}
		var reads int
		openMDNSIngressReader = func(net.PacketConn) (ssdpDatagramReader, error) {
			return review4DatagramReader{read: func(p []byte) (int, *ipv4.ControlMessage, net.Addr, error) {
				if len(p) != mdnsMaxPacketSize+1 {
					t.Errorf("scoped mDNS read buffer len = %d, want %d", len(p), mdnsMaxPacketSize+1)
				}
				reads++
				if reads > 1 {
					return 0, nil, nil, io.EOF
				}
				pkt := append(buildExactSizeMDNSResponse(t, conn.query, peer, mdnsMaxPacketSize), 0x00)
				return copy(p, pkt), &ipv4.ControlMessage{IfIndex: ifIndex}, &net.UDPAddr{IP: peer.AsSlice(), Port: mdnsPort}, nil
			}}, nil
		}
		addrs, err := mdnsLookupPeer(t.Context(), host, PeerLink{Addr: peer, InterfaceIndex: ifIndex}, []ssdpInterface{iface})
		if len(addrs) != 0 || !errors.Is(err, io.EOF) || reads != 2 {
			t.Fatalf("scoped oversized response was not rejected: addrs=%v err=%v reads=%d", addrs, err, reads)
		}
	})
}

type review5DynamicTruncConn struct {
	*review5TruncatingUDPConn
	peer netip.Addr
}

func (c *review5DynamicTruncConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	c.reply = buildWave5Review2MDNSResponse(p, c.peer)
	return c.review5TruncatingUDPConn.WriteTo(p, addr)
}

type review5LazyWinTruncReader struct {
	query   *[]byte
	peer    netip.Addr
	ifIndex int
	reads   int
}

func (r *review5LazyWinTruncReader) ReadMsgUDP(b, oob []byte) (int, int, int, *net.UDPAddr, error) {
	r.reads++
	if r.reads > 1 {
		return 0, 0, 0, nil, io.EOF
	}
	pkt := buildWave5Review2MDNSResponse(*r.query, r.peer)
	rawOOB := buildWinsockPktInfoCmsg(8, winsockIPProtoIP, winsockIP_PKTINFO, [4]byte{192, 168, 1, 10}, uint32(r.ifIndex))
	return copy(b, pkt), copy(oob, rawOOB), winsockMsgTrunc, &net.UDPAddr{IP: r.peer.AsSlice(), Port: mdnsPort}, nil
}

func (r *review5LazyWinTruncReader) SetReadDeadline(time.Time) error { return nil }
func (r *review5LazyWinTruncReader) Close() error                    { return nil }

// TestReview5MDNSStandardNameBearingRecords covers Finding 4 (P3):
// standard name-bearing RDATA formats (MX, SOA, DNAME, MD, MF, MB, MG, MR,
// MINFO, RP, AFSDB, RT, KX, PX) are strictly validated for exact RDLENGTH and
// register their parsed domain name boundaries as compression pointer targets.
func TestReview5MDNSStandardNameBearingRecords(t *testing.T) {
	const (
		host = "renderer.local"
		id   = 0x2345
	)
	query, err := buildMDNSQueryWithID(host, id)
	if err != nil {
		t.Fatal(err)
	}
	valid := buildWave5Review2MDNSResponse(query, netip.MustParseAddr("192.168.1.50"))
	soaTimers := make([]byte, 20)
	soaGood := append(append([]byte{1, 'a', 0}, []byte{1, 'b', 0}...), soaTimers...)
	soaShort := append(append([]byte{1, 'a', 0}, []byte{1, 'b', 0}...), make([]byte, 19)...)
	soaLong := append(append([]byte{1, 'a', 0}, []byte{1, 'b', 0}...), make([]byte, 21)...)

	for _, tc := range []struct {
		name string
		typ  uint16
		good []byte
		bads [][]byte
	}{
		{
			name: "MX",
			typ:  15,
			good: []byte{0, 10, 4, 'm', 'a', 'i', 'l', 0xc0, 12},
			bads: [][]byte{
				{},                    // empty
				{0},                   // 1 byte
				{0, 10},               // preference only, missing exchange name
				{0, 10, 4, 'm', 'a'},  // truncated label
				{0, 10, 1, 'm', 0, 0}, // trailing garbage byte
				{0, 10, 0xc0, 0x00},   // invalid pointer into header
			},
		},
		{
			name: "SOA",
			typ:  6,
			good: soaGood,
			bads: [][]byte{
				{1, 'a', 0}, // missing rname and timers
				soaShort,    // 19 timer bytes
				soaLong,     // 21 timer bytes
			},
		},
		{
			name: "DNAME",
			typ:  39,
			good: []byte{1, 'd', 0},
			bads: [][]byte{{}, {1, 'd', 0, 0}, {3, 'a'}},
		},
		{
			name: "MD",
			typ:  3,
			good: []byte{1, 'm', 0},
			bads: [][]byte{{}, {1, 'm', 0, 0}},
		},
		{
			name: "MF",
			typ:  4,
			good: []byte{1, 'm', 0},
			bads: [][]byte{{}, {1, 'm', 0, 0}},
		},
		{
			name: "MB",
			typ:  7,
			good: []byte{1, 'm', 0},
			bads: [][]byte{{}, {1, 'm', 0, 0}},
		},
		{
			name: "MG",
			typ:  8,
			good: []byte{1, 'm', 0},
			bads: [][]byte{{}, {1, 'm', 0, 0}},
		},
		{
			name: "MR",
			typ:  9,
			good: []byte{1, 'm', 0},
			bads: [][]byte{{}, {1, 'm', 0, 0}},
		},
		{
			name: "MINFO",
			typ:  14,
			good: []byte{1, 'r', 0, 1, 'e', 0},
			bads: [][]byte{{1, 'r', 0}, {1, 'r', 0, 1, 'e', 0, 0}},
		},
		{
			name: "RP",
			typ:  17,
			good: []byte{1, 'm', 0, 1, 't', 0},
			bads: [][]byte{{1, 'm', 0}, {1, 'm', 0, 1, 't', 0, 0}},
		},
		{
			name: "AFSDB",
			typ:  18,
			good: []byte{0, 1, 1, 'h', 0},
			bads: [][]byte{{0, 1}, {0, 1, 1, 'h', 0, 0}},
		},
		{
			name: "RT",
			typ:  21,
			good: []byte{0, 5, 1, 'r', 0},
			bads: [][]byte{{0, 5}, {0, 5, 1, 'r', 0, 0}},
		},
		{
			name: "KX",
			typ:  36,
			good: []byte{0, 5, 1, 'k', 0},
			bads: [][]byte{{0, 5}, {0, 5, 1, 'k', 0, 0}},
		},
		{
			name: "PX",
			typ:  26,
			good: []byte{0, 10, 1, 'a', 0, 1, 'b', 0},
			bads: [][]byte{{0, 10}, {0, 10, 1, 'a', 0}, {0, 10, 1, 'a', 0, 1, 'b', 0, 0}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, section := range []struct {
				name  string
				count int
			}{{"answer", 6}, {"authority", 8}, {"additional", 10}} {
				t.Run(section.name, func(t *testing.T) {
					goodPkt := append([]byte(nil), valid...)
					goodPkt[section.count+1]++
					goodPkt = appendReview4MDNSRecord(goodPkt, 12, tc.typ, tc.good)
					if _, ok := parseMDNSAResponseStrict(goodPkt, host, id); !ok {
						t.Errorf("valid %s rdata %x rejected", tc.name, tc.good)
					}
					for i, bad := range tc.bads {
						badPkt := append([]byte(nil), valid...)
						badPkt[section.count+1]++
						badPkt = appendReview4MDNSRecord(badPkt, 12, tc.typ, bad)
						if _, ok := parseMDNSAResponseStrict(badPkt, host, id); ok {
							t.Errorf("malformed %s rdata[%d] %x accepted", tc.name, i, bad)
						}
					}
				})
			}
		})
	}

	// Compression pointer into an earlier MX exchange name (and its suffix)
	// must be accepted, while a pointer into the MX preference field must fail.
	t.Run("compression_into_MX_exchange_name", func(t *testing.T) {
		mxRData := []byte{0, 0, 4, 'm', 'a', 'i', 'l', 8, 'r', 'e', 'n', 'd', 'e', 'r', 'e', 'r', 5, 'l', 'o', 'c', 'a', 'l', 0}
		for _, tc := range []struct {
			name      string
			ptrOffset int // offset inside mxRData
			wantOK    bool
		}{
			{name: "pointer into MX preference zero byte rejected", ptrOffset: 0, wantOK: false},
			{name: "pointer to MX exchange full name accepted", ptrOffset: 2, wantOK: true},
			{name: "pointer to MX exchange renderer.local suffix accepted", ptrOffset: 7, wantOK: true},
			{name: "pointer into middle of MX label rejected", ptrOffset: 4, wantOK: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				packet := append([]byte(nil), valid...)
				packet[11] = 2 // ARCOUNT = 2
				rdataStart := len(packet) + 12
				packet = appendReview4MDNSRecord(packet, 12, 15, mxRData)
				packet = appendReview4MDNSRecord(packet, rdataStart+tc.ptrOffset, 1, []byte{192, 168, 1, 51})
				if _, ok := parseMDNSAResponseStrict(packet, host, id); ok != tc.wantOK {
					t.Fatalf("pointer offset %d: ok=%t, want %t", tc.ptrOffset, ok, tc.wantOK)
				}
			})
		}

		// Also verify an Answer A record whose owner compresses into an earlier
		// Answer MX record's exchange name resolves the target IP.
		mxAnswer := append([]byte(nil), query...)
		mxAnswer[2] = 0x84 // QR=1, AA=1
		mxAnswer[3] = 0x00
		mxAnswer[7] = 2 // ANCOUNT = 2
		rdataStart := len(mxAnswer) + 12
		mxAnswer = appendReview4MDNSRecord(mxAnswer, 12, 15, mxRData)
		// Owner of the second Answer A record points to "renderer.local" inside MX exchange.
		mxAnswer = appendReview4MDNSRecord(mxAnswer, rdataStart+7, 1, []byte{192, 168, 1, 77})
		addrs, ok := parseMDNSAResponseStrict(mxAnswer, host, id)
		if !ok || len(addrs) != 1 || addrs[0] != netip.MustParseAddr("192.168.1.77") {
			t.Fatalf("A record compressed to MX exchange suffix: addrs=%v ok=%t, want 192.168.1.77", addrs, ok)
		}
	})
}

// TestReview5XMLDeclarationGrammar covers Finding 5 (P3):
// both SOAP and DIDL parsers must strictly enforce XML 1.0 §2.8 XMLDecl grammar.
func TestReview5XMLDeclarationGrammar(t *testing.T) {
	for _, parser := range []struct {
		name  string
		root  string
		valid func(string) bool
	}{
		{
			name: "SOAP",
			root: "<Envelope><Body><Get/></Body></Envelope>",
			valid: func(s string) bool {
				_, err := decodeSOAP([]byte(s))
				return err == nil
			},
		},
		{
			name: "DIDL",
			root: "<DIDL-Lite/>",
			valid: func(s string) bool {
				return sanitizeCurrentURIMetaData(s) != ""
			},
		},
	} {
		t.Run(parser.name, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				decl string
				ok   bool
			}{
				{name: "version double quotes", decl: `<?xml version="1.0"?>`, ok: true},
				{name: "version single quotes", decl: `<?xml version='1.0'?>`, ok: true},
				{name: "trailing whitespace", decl: `<?xml version="1.0" ?>`, ok: true},
				{name: "version and UTF-8 encoding", decl: `<?xml version="1.0" encoding="UTF-8"?>`, ok: true},
				{name: "version and lowercase utf-8", decl: `<?xml version="1.0" encoding="utf-8"?>`, ok: true},
				{name: "version and standalone yes", decl: `<?xml version="1.0" standalone="yes"?>`, ok: true},
				{name: "version and standalone no", decl: `<?xml version="1.0" standalone="no"?>`, ok: true},
				{name: "full valid decl double quotes", decl: `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`, ok: true},
				{name: "full valid decl single quotes", decl: `<?xml version='1.0' encoding='UTF-8' standalone='no'?>`, ok: true},
				{name: "spaces around equals", decl: `<?xml version = "1.0" encoding = "UTF-8" standalone = "yes" ?>`, ok: true},
				{name: "BOM plus full valid decl", decl: "\xef\xbb\xbf" + `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`, ok: true},
				{name: "empty xml decl", decl: `<?xml?>`, ok: false},
				{name: "whitespace-only xml decl", decl: `<?xml ?>`, ok: false},
				{name: "missing version with encoding", decl: `<?xml encoding="UTF-8"?>`, ok: false},
				{name: "missing version with standalone", decl: `<?xml standalone="yes"?>`, ok: false},
				{name: "version 2.0", decl: `<?xml version="2.0"?>`, ok: false},
				{name: "version 1.1", decl: `<?xml version="1.1"?>`, ok: false},
				{name: "empty version", decl: `<?xml version=""?>`, ok: false},
				{name: "duplicate version", decl: `<?xml version="1.0" version="1.0"?>`, ok: false},
				{name: "duplicate encoding", decl: `<?xml version="1.0" encoding="UTF-8" encoding="UTF-8"?>`, ok: false},
				{name: "duplicate standalone", decl: `<?xml version="1.0" standalone="yes" standalone="no"?>`, ok: false},
				{name: "misordered standalone before encoding", decl: `<?xml version="1.0" standalone="yes" encoding="UTF-8"?>`, ok: false},
				{name: "missing space before encoding", decl: `<?xml version="1.0"encoding="UTF-8"?>`, ok: false},
				{name: "missing space before standalone", decl: `<?xml version="1.0" encoding="UTF-8"standalone="yes"?>`, ok: false},
				{name: "empty encoding", decl: `<?xml version="1.0" encoding=""?>`, ok: false},
				{name: "invalid encoding start digit", decl: `<?xml version="1.0" encoding="1UTF-8"?>`, ok: false},
				{name: "invalid encoding slash", decl: `<?xml version="1.0" encoding="UTF/8"?>`, ok: false},
				{name: "uppercase standalone YES", decl: `<?xml version="1.0" standalone="YES"?>`, ok: false},
				{name: "invalid standalone true", decl: `<?xml version="1.0" standalone="true"?>`, ok: false},
				{name: "unknown attribute", decl: `<?xml version="1.0" foo="bar"?>`, ok: false},
				{name: "mismatched quotes on version", decl: `<?xml version="1.0'?>`, ok: false},
				{name: "mismatched quotes on encoding", decl: `<?xml version="1.0" encoding="UTF-8'?>`, ok: false},
				{name: "mismatched quotes on standalone", decl: `<?xml version="1.0" standalone="yes'?>`, ok: false},
				{name: "uppercase XML target", decl: `<?XML version="1.0"?>`, ok: false},
				{name: "non-XML NBSP whitespace", decl: "<?xml\u00a0version=\"1.0\"?>", ok: false},
				{name: "attribute name prefix collision versionx", decl: `<?xml versionx="1.0"?>`, ok: false},
				{name: "attribute name prefix collision encodingx", decl: `<?xml version="1.0" encodingx="UTF-8"?>`, ok: false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					doc := tc.decl + parser.root
					if got := parser.valid(doc); got != tc.ok {
						t.Fatalf("decl %q: valid=%t, want %t", tc.decl, got, tc.ok)
					}
				})
			}
		})
	}

	// Direct grammar unit checks for EncName independent of Go's CharsetReader.
	t.Run("validXMLDecl_EncName", func(t *testing.T) {
		for _, tc := range []struct {
			decl string
			ok   bool
		}{
			{`<?xml version="1.0" encoding="ISO-8859-1"?>`, true},
			{`<?xml version="1.0" encoding="US-ASCII"?>`, true},
			{`<?xml version="1.0" encoding="UTF_8.1"?>`, true},
			{`<?xml version="1.0" encoding="-UTF-8"?>`, false},
			{`<?xml version="1.0" encoding="_UTF-8"?>`, false},
			{`<?xml version="1.0" encoding=".UTF-8"?>`, false},
			{`<?xml version="1.0" encoding="UTF 8"?>`, false},
		} {
			if got := validXMLDecl([]byte(tc.decl)); got != tc.ok {
				t.Errorf("validXMLDecl(%q) = %t, want %t", tc.decl, got, tc.ok)
			}
		}
	})
}
