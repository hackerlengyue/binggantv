package dlna

// Wave-5 Lane W5-7 Codex 6.2 Sol High Review #3 regression coverage for all 14 findings:
//   1. Redirect hooks cannot strip the peer pin, weaken caller context, or mutate via[0] across hops.
//   2. Windows IP_PKTINFO + WSARecvMsg (ReadMsgUDP) parsing and Auto-IP M-SEARCH discovery path.
//   3. NOTIFY sockets never grant Auto-IP scope from multicast membership alone without ingress metadata.
//   4. Interface-scoped peer dialing fails closed when interface bind fails; Windows IP_UNICAST_IF uses network byte order.
//   5. Private IPv4 peers retain ingress interface in PeerLink and transport pool key without widening Auto-IP.
//   6. Slow system DNS never starves the .local mDNS fallback under the shared deadline.
//   7. mDNS scopes queries to the announcing link and continues reading until the announcing peer verifies.
//   8. mDNS validates responder source port, on-link provenance, random query ID, and question matching.
//   9. Malformed/truncated mDNS packets are rejected wholly; label boundaries, RFC 1035 wire lengths, and ASCII case folding are enforced.
//  10. Pinned transport pool acquires entries per hop, retires evicted in-flight entries on body close, and caps MaxIdleConns.
//  11. DIDL validator enforces XML 1.0 whitespace only and strict XML declaration placement.
//  12. SOAP decoder strictly requires a single Envelope root, exactly one Body, one action element, and no trailing content.
//  13. AVTransport:1 advertises CurrentTrackURI as string and implements Next/Previous (711/718/402).
//  14. Hostname rejection tests stub both system DNS and .local mDNS fallback (never touching the live LAN).

import (
	"bytes"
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

// TestWave5Review3RedirectHookCannotStripPinOrMutateVia covers Finding 1:
// replacing req.Context() inside a caller CheckRedirect hook cannot drop the
// peer pin or strip the caller's deadline/cancellation, and mutating via[0] in
// hop 1 cannot steer hop 2 to a different host.
func TestWave5Review3RedirectHookCannotStripPinOrMutateVia(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, wave5Review2SOAPResponse)
	}))
	defer target.Close()

	_, targetPort, err := net.SplitHostPort(strings.TrimPrefix(target.URL, "http://"))
	if err != nil {
		t.Fatalf("split target port: %v", err)
	}

	// Redirector answers with a 307 to the same hostname ("renderer.local") on
	// target's port. Without the peer pin, dialing "renderer.local" would fall
	// back to ordinary DNS and fail (or hit another host).
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://renderer.local:"+targetPort+"/control", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()
	_, redirPort, err := net.SplitHostPort(strings.TrimPrefix(redirector.URL, "http://"))
	if err != nil {
		t.Fatalf("split redirector port: %v", err)
	}

	pin := PeerLink{Addr: netip.MustParseAddr("127.0.0.1")}
	ctx := withPeerLink(t.Context(), pin)

	// Hook replaces req.Context() with context.Background() on redirect.
	strippingClient := NewLANHTTPClient()
	strippingClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		*req = *req.WithContext(context.Background())
		return nil
	}
	info, err := NewClient(strippingClient).GetTransportInfo(ctx, "http://renderer.local:"+redirPort+"/control")
	if err != nil {
		t.Fatalf("redirected SOAP after hook stripped context: %v", err)
	}
	if info.CurrentTransportState != "PLAYING" || targetHits.Load() != 1 {
		t.Fatalf("state=%q hits=%d, want PLAYING and 1 pinned hit", info.CurrentTransportState, targetHits.Load())
	}

	// Verify caller cancellation is preserved even when the hook replaces
	// req.Context() with context.Background().
	blocked := make(chan struct{})
	slowTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-blocked:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(blocked)
		slowTarget.Close()
	}()
	_, slowPort, _ := net.SplitHostPort(strings.TrimPrefix(slowTarget.URL, "http://"))
	slowRedir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://renderer.local:"+slowPort+"/control", http.StatusTemporaryRedirect)
	}))
	defer slowRedir.Close()
	_, slowRedirPort, _ := net.SplitHostPort(strings.TrimPrefix(slowRedir.URL, "http://"))

	cancelCtx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := NewClient(strippingClient).GetTransportInfo(cancelCtx, "http://renderer.local:"+slowRedirPort+"/control"); err == nil {
		t.Fatal("expected timeout despite CheckRedirect replacing req.Context() with Background")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("caller deadline was stripped by redirect hook: elapsed=%v", elapsed)
	}

	// Multi-hop via[0] mutation: hop 1 mutates via[0].URL.Host to another host,
	// then hop 2 attempts to redirect to that foreign host. Must be rejected.
	hop := 0
	mutatingCaller := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		hop++
		if hop == 1 && len(via) > 0 {
			via[0].URL.Host = "192.168.1.99:1234"
		}
		return nil
	}}
	checked := withDLNARedirectCheck(mutatingCaller, func(target *url.URL) bool {
		return isHTTPURL(target) && dlnaHostAllowed(target.Hostname(), false)
	})
	first := httptest.NewRequest(http.MethodGet, "http://192.168.1.20:1234/description.xml", nil)
	hop1 := httptest.NewRequest(http.MethodGet, "http://192.168.1.20:1235/description.xml", nil)
	if err := checked.CheckRedirect(hop1, []*http.Request{first}); err != nil {
		t.Fatalf("hop 1 same-host redirect failed: %v", err)
	}
	hop2 := httptest.NewRequest(http.MethodGet, "http://192.168.1.99:1234/description.xml", nil)
	if err := checked.CheckRedirect(hop2, []*http.Request{first, hop1}); err == nil {
		t.Fatal("hop 2 succeeded after hop 1 mutated via[0].URL.Host")
	}
}

// buildWinsockPktInfoCmsg encodes one Winsock WSACMSGHDR + IN_PKTINFO record
// for either 64-bit (ptrSize=8) or 32-bit (ptrSize=4) Windows.
func buildWinsockPktInfoCmsg(ptrSize int, level, cmsgType int32, dst [4]byte, ifIndex uint32) []byte {
	hdrLen := ptrSize + 8
	cmsgLen := hdrLen + 8
	aligned := (cmsgLen + ptrSize - 1) &^ (ptrSize - 1)
	buf := make([]byte, aligned)
	if ptrSize == 8 {
		binary.LittleEndian.PutUint64(buf[0:8], uint64(cmsgLen))
	} else {
		binary.LittleEndian.PutUint32(buf[0:4], uint32(cmsgLen))
	}
	binary.LittleEndian.PutUint32(buf[ptrSize:ptrSize+4], uint32(level))
	binary.LittleEndian.PutUint32(buf[ptrSize+4:ptrSize+8], uint32(cmsgType))
	copy(buf[hdrLen:hdrLen+4], dst[:])
	binary.LittleEndian.PutUint32(buf[hdrLen+4:hdrLen+8], ifIndex)
	return buf
}

type fakeWinUDPMsgReader struct {
	mu      sync.Mutex
	packets []struct {
		data  []byte
		oob   []byte
		flags int
		from  *net.UDPAddr
	}
	idx int
}

func (f *fakeWinUDPMsgReader) ReadMsgUDP(b, oob []byte) (int, int, int, *net.UDPAddr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.idx >= len(f.packets) {
		return 0, 0, 0, nil, io.EOF
	}
	p := f.packets[f.idx]
	f.idx++
	return copy(b, p.data), copy(oob, p.oob), p.flags, p.from, nil
}

func (f *fakeWinUDPMsgReader) SetReadDeadline(time.Time) error { return nil }
func (f *fakeWinUDPMsgReader) Close() error                    { return nil }

// TestWave5Review3WindowsPktInfoAndAutoIPMSearch covers Finding 2:
// Winsock IP_PKTINFO + WSARecvMsg parsing on 32/64-bit layouts, MSG_CTRUNC and
// malformed OOB rejection, end-to-end Auto-IP M-SEARCH discovery via
// winPktInfoDatagramReader, and real host kernel ingress metadata retrieval.
func TestWave5Review3WindowsPktInfoAndAutoIPMSearch(t *testing.T) {
	// 1. Both 64-bit and 32-bit WSACMSGHDR + IN_PKTINFO wire parsing.
	for _, ptrSize := range []int{8, 4} {
		// Prepend an unrelated control message to verify iteration/alignment.
		other := buildWinsockPktInfoCmsg(ptrSize, winsockIPProtoIP, 99, [4]byte{1, 2, 3, 4}, 99)
		pktInfo := buildWinsockPktInfoCmsg(ptrSize, winsockIPProtoIP, winsockIP_PKTINFO, [4]byte{169, 254, 20, 6}, 14)
		oob := append(other, pktInfo...)
		cm := parseWindowsIPv4PktInfo(oob, ptrSize)
		if cm == nil || cm.IfIndex != 14 || !cm.Dst.Equal(net.IPv4(169, 254, 20, 6)) {
			t.Fatalf("ptrSize=%d parseWindowsIPv4PktInfo = %+v, want IfIndex=14 Dst=169.254.20.6", ptrSize, cm)
		}
	}

	// 2. Malformed, truncated, or zero-ifIndex control messages are rejected.
	if cm := parseWindowsIPv4PktInfo([]byte{1, 2, 3}, 8); cm != nil {
		t.Fatalf("truncated OOB produced %+v", cm)
	}
	zeroIdx := buildWinsockPktInfoCmsg(8, winsockIPProtoIP, winsockIP_PKTINFO, [4]byte{169, 254, 20, 6}, 0)
	if cm := parseWindowsIPv4PktInfo(zeroIdx, 8); cm != nil {
		t.Fatalf("zero ifIndex OOB produced %+v", cm)
	}
	badLen := buildWinsockPktInfoCmsg(8, winsockIPProtoIP, winsockIP_PKTINFO, [4]byte{169, 254, 20, 6}, 5)
	binary.LittleEndian.PutUint64(badLen[0:8], 4) // smaller than header
	if cm := parseWindowsIPv4PktInfo(badLen, 8); cm != nil {
		t.Fatalf("corrupt cmsg_len produced %+v", cm)
	}

	// 3. MSG_CTRUNC discards partial control metadata.
	validOOB := buildWinsockPktInfoCmsg(8, winsockIPProtoIP, winsockIP_PKTINFO, [4]byte{169, 254, 20, 6}, 14)
	truncFake := &fakeWinUDPMsgReader{}
	truncFake.packets = append(truncFake.packets, struct {
		data  []byte
		oob   []byte
		flags int
		from  *net.UDPAddr
	}{data: []byte("hi"), oob: validOOB, flags: winsockMsgCTrunc, from: &net.UDPAddr{IP: net.IPv4(169, 254, 20, 5), Port: 1900}})
	winReader := &winPktInfoDatagramReader{conn: truncFake, ptrSize: 8}
	buf := make([]byte, 64)
	if _, cm, _, err := winReader.ReadFrom(buf); err != nil || cm != nil {
		t.Fatalf("MSG_CTRUNC ReadFrom cm=%+v err=%v, want nil cm", cm, err)
	}

	// 4. End-to-end Auto-IP M-SEARCH discovery driven by raw Winsock OOB bytes
	// (no injected ipv4.ControlMessage).
	autoIface := ssdpInterface{
		device: net.Interface{Index: 14, Name: "Ethernet-AutoIP", Flags: net.FlagUp | net.FlagMulticast},
		ip:     [4]byte{169, 254, 20, 6},
	}
	const autoLoc = "http://169.254.20.5:1234/description.xml"
	msearchReply := []byte("HTTP/1.1 200 OK\r\nST: " + mediaRendererType + "\r\nUSN: uuid:win-autoip::" + mediaRendererType + "\r\nLOCATION: " + autoLoc + "\r\n\r\n")

	msgFake := &fakeWinUDPMsgReader{}
	msgFake.packets = append(msgFake.packets, struct {
		data  []byte
		oob   []byte
		flags int
		from  *net.UDPAddr
	}{data: msearchReply, oob: validOOB, from: &net.UDPAddr{IP: net.IPv4(169, 254, 20, 5), Port: 1900}})

	dummySink, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen dummy udp: %v", err)
	}
	defer dummySink.Close()

	origReader := newSSDPDatagramReader
	t.Cleanup(func() { newSSDPDatagramReader = origReader })
	newSSDPDatagramReader = func(*net.UDPConn) ssdpDatagramReader {
		return &winPktInfoDatagramReader{conn: msgFake, ptrSize: 8}
	}

	descClient := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(round61DescriptionXML("uuid:win-autoip"))),
			Request:    req,
		}, nil
	})}
	devices, err := discoverAt(t.Context(), descClient, time.Second, dummySink.LocalAddr().String(), []ssdpInterface{autoIface})
	if err != nil {
		t.Fatalf("discoverAt with Windows IP_PKTINFO reader: %v", err)
	}
	if len(devices) != 1 || devices[0].ID != "uuid:win-autoip" || !devices[0].Peer.AutoIPScoped() || devices[0].Peer.InterfaceIndex != 14 {
		t.Fatalf("discovered devices = %+v, want scoped Auto-IP device on index 14", devices)
	}

	// 5. Plain UDP fallback (no OOB metadata) fails closed for Auto-IP M-SEARCH.
	fallbackFake := &fakeWinUDPMsgReader{}
	fallbackFake.packets = append(fallbackFake.packets, struct {
		data  []byte
		oob   []byte
		flags int
		from  *net.UDPAddr
	}{data: msearchReply, oob: nil, from: &net.UDPAddr{IP: net.IPv4(169, 254, 20, 5), Port: 1900}})
	newSSDPDatagramReader = func(*net.UDPConn) ssdpDatagramReader {
		return &winPktInfoDatagramReader{conn: fallbackFake, ptrSize: 8}
	}
	devices, err = discoverAt(t.Context(), descClient, 300*time.Millisecond, dummySink.LocalAddr().String(), []ssdpInterface{autoIface})
	if err != nil {
		t.Fatalf("discoverAt fallback: %v", err)
	}
	if len(devices) != 0 {
		t.Fatalf("fallback without IP_PKTINFO accepted Auto-IP device: %+v", devices)
	}

	// 6. Real host kernel socket check: enabling packet info yields
	// real non-zero IfIndex on a loopback UDP packet without mocking.
	recvConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen loopback udp: %v", err)
	}
	defer recvConn.Close()
	realReader, err := openPlatformIngressReader(recvConn)
	if err != nil {
		t.Fatalf("enable packet ingress metadata: %v", err)
	}
	_ = realReader.SetReadDeadline(time.Now().Add(time.Second))
	sendConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen sender udp: %v", err)
	}
	defer sendConn.Close()
	if _, err := sendConn.WriteToUDP([]byte("ping"), recvConn.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatalf("send loopback ping: %v", err)
	}
	_, cm, _, err := realReader.ReadFrom(buf)
	if err != nil {
		t.Fatalf("realReader.ReadFrom: %v", err)
	}
	if cm == nil || cm.IfIndex <= 0 {
		t.Fatalf("real host kernel ingress metadata = %+v, want non-zero IfIndex", cm)
	}
}

// TestWave5Review3NotifyCannotGrantAutoIPFromMembershipAlone covers Finding 3:
// even when an announcement listener joined multicast on an Auto-IP interface,
// missing ancillary data must NEVER grant the Auto-IP exemption.
func TestWave5Review3NotifyCannotGrantAutoIPFromMembershipAlone(t *testing.T) {
	autoIface := ssdpInterface{
		device: net.Interface{Index: 8, Name: "auto0", Flags: net.FlagUp | net.FlagMulticast},
		ip:     [4]byte{169, 254, 20, 6},
	}
	const autoLoc = "http://169.254.20.5:1234/description.xml"
	notifyPacket := BuildSSDPNotifyPacket(SSDPAlive, mediaRendererType,
		"uuid:review3-notify-autoip::"+mediaRendererType, autoLoc, "", 0)

	isolateAnnouncementHooks(t)
	dummyTarget, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen dummy target: %v", err)
	}
	defer dummyTarget.Close()

	for _, tc := range []struct {
		name string
		cm   *ipv4.ControlMessage
		want int
	}{
		{name: "no ingress", want: 0},
		{name: "matching ingress", cm: &ipv4.ControlMessage{IfIndex: autoIface.device.Index}, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notifyConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatalf("listen dummy notify: %v", err)
			}
			defer notifyConn.Close()
			listenAnnouncementSocketForInterface = func(iface *net.Interface) (*net.UDPConn, error) {
				if iface != nil && iface.Name == autoIface.device.Name {
					return notifyConn, nil
				}
				return nil, errors.New("not auto")
			}

			originalReader := newSSDPDatagramReader
			t.Cleanup(func() { newSSDPDatagramReader = originalReader })
			decisionReached := make(chan struct{})
			notification := &wave5Review2Reader{packets: []wave5Review2Packet{{
				data: notifyPacket,
				cm:   tc.cm,
				from: &net.UDPAddr{IP: net.IPv4(169, 254, 20, 5), Port: 1900},
			}}}
			newSSDPDatagramReader = func(conn *net.UDPConn) ssdpDatagramReader {
				if conn == notifyConn {
					return review4DatagramReader{ssdpDatagramReader: notification, read: func(p []byte) (int, *ipv4.ControlMessage, net.Addr, error) {
						n, cm, from, err := notification.ReadFrom(p)
						if errors.Is(err, io.EOF) {
							// The announcement loop only reads again after checking
							// the first packet's ingress and deciding whether to offer it.
							close(decisionReached)
						}
						return n, cm, from, err
					}}
				}
				return review4DatagramReader{ssdpDatagramReader: &wave5Review2Reader{}, read: func([]byte) (int, *ipv4.ControlMessage, net.Addr, error) {
					select {
					case <-decisionReached:
						return 0, nil, nil, io.EOF
					case <-t.Context().Done():
						return 0, nil, nil, t.Context().Err()
					case <-time.After(time.Second):
						return 0, nil, nil, errors.New("NOTIFY reader did not process the fixture")
					}
				}}
			}

			var descHits atomic.Int32
			client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
				descHits.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(round61DescriptionXML("uuid:review3-notify-autoip"))),
					Request:    req,
				}, nil
			})}

			devices, err := discoverScan(t.Context(), client, 2*time.Second, dummyTarget.LocalAddr().String(), []ssdpInterface{autoIface}, true)
			if err != nil {
				t.Fatalf("discoverScan: %v", err)
			}
			select {
			case <-decisionReached:
			default:
				t.Fatal("scan ended before the NOTIFY fixture reached the ingress decision")
			}
			if len(devices) != tc.want || int(descHits.Load()) != tc.want {
				t.Fatalf("NOTIFY with ingress %v: devices=%+v hits=%d, want %d", tc.cm, devices, descHits.Load(), tc.want)
			}
		})
	}
}

// TestWave5Review3InterfaceBindFailsClosed covers Finding 4:
// when a scoped interface bind is requested and interface lookup or setsockopt
// fails, dialing MUST fail closed (never connect using LocalAddr alone).
// Also verifies Winsock IP_UNICAST_IF encodes ifIndex in network byte order.
func TestWave5Review3InterfaceBindFailsClosed(t *testing.T) {
	// Verify Windows IP_UNICAST_IF network-byte-order encoding (htonl).
	if got := encodeWindowsIPUnicastIF(5); got != [4]byte{0, 0, 0, 5} {
		t.Fatalf("encodeWindowsIPUnicastIF(5) = %v, want [0 0 0 5]", got)
	}
	if got := encodeWindowsIPUnicastIF(0x01020304); got != [4]byte{1, 2, 3, 4} {
		t.Fatalf("encodeWindowsIPUnicastIF(0x01020304) = %v, want [1 2 3 4]", got)
	}

	// Start a live loopback TCP listener to prove a failed interface bind never
	// falls through and establishes a connection.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp4: %v", err)
	}
	defer ln.Close()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()

	for _, tc := range []struct {
		name string
		link PeerLink
	}{
		{
			name: "nonexistent interface name fails closed",
			link: PeerLink{
				Addr:      netip.MustParseAddr("127.0.0.1"),
				Interface: "nonexistent-dlna-if-9999",
				LocalAddr: netip.MustParseAddr("127.0.0.1"),
			},
		},
		{
			name: "invalid interface index fails closed",
			link: PeerLink{
				Addr:           netip.MustParseAddr("127.0.0.1"),
				InterfaceIndex: 999999,
				LocalAddr:      netip.MustParseAddr("127.0.0.1"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialer := peerDialerForLink(&net.Dialer{Timeout: time.Second}, tc.link)
			conn, err := dialer.DialContext(t.Context(), "tcp4", ln.Addr().String())
			if err == nil {
				_ = conn.Close()
				t.Fatal("dial succeeded despite invalid egress interface binding")
			}
		})
	}
	if got := accepted.Load(); got != 0 {
		t.Fatalf("listener accepted %d connections after failed interface binds, want 0", got)
	}
}

// TestWave5Review3PrivateIPv4RetainsIngressInterface covers Finding 5:
// private IPv4 peers on overlapping RFC 1918 LANs keep their ingress interface
// in PeerLink and get distinct transport pool entries, while keeping Auto-IP
// strictness separate.
func TestWave5Review3PrivateIPv4RetainsIngressInterface(t *testing.T) {
	lanA := ssdpInterface{
		device:   net.Interface{Index: 2, Name: "eth0"},
		ip:       [4]byte{192, 168, 1, 10},
		prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")},
		locals:   []netip.Prefix{netip.MustParsePrefix("192.168.1.10/24")},
	}
	lanB := ssdpInterface{
		device:   net.Interface{Index: 3, Name: "eth1"},
		ip:       [4]byte{192, 168, 1, 10},
		prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")},
		locals:   []netip.Prefix{netip.MustParsePrefix("192.168.1.10/24")},
	}
	interfaces := []ssdpInterface{lanA, lanB}
	peer := net.ParseIP("192.168.1.50")

	scopeA := discoveryScopeForIngress(&ipv4.ControlMessage{IfIndex: 2}, discoveryScope{}, interfaces)
	scopeB := discoveryScopeForIngress(&ipv4.ControlMessage{IfIndex: 3}, discoveryScope{}, interfaces)
	linkA := peerLinkFor(peer, scopeA)
	linkB := peerLinkFor(peer, scopeB)

	if linkA.AutoIP || linkB.AutoIP {
		t.Fatalf("private IPv4 links must not set AutoIP: A=%+v B=%+v", linkA, linkB)
	}
	if linkA.Interface != "eth0" || linkA.InterfaceIndex != 2 || linkA.LocalAddr != netip.MustParseAddr("192.168.1.10") {
		t.Fatalf("linkA = %+v, want eth0 index 2 local 192.168.1.10", linkA)
	}
	if linkB.Interface != "eth1" || linkB.InterfaceIndex != 3 || linkB.LocalAddr != netip.MustParseAddr("192.168.1.10") {
		t.Fatalf("linkB = %+v, want eth1 index 3 local 192.168.1.10", linkB)
	}
	if linkA.dedupKey() == linkB.dedupKey() {
		t.Fatalf("overlapping RFC 1918 peers collapsed to same dedupKey %q", linkA.dedupKey())
	}

	pool := newPinPoolTransport(2, false)
	entryA := pool.entryFor(linkA)
	entryB := pool.entryFor(linkB)
	if entryA == entryB {
		t.Fatal("overlapping RFC 1918 peers on different interfaces shared one pooled transport")
	}

	// An unscoped private IPv4 peer (no ingress info) still has no interface
	// binding so existing non-Auto-IP flows without ingress metadata continue
	// to work.
	unscoped := peerLinkFor(peer, discoveryScope{})
	if unscoped.Interface != "" || unscoped.InterfaceIndex != 0 || unscoped.LocalAddr.IsValid() || unscoped.AutoIP {
		t.Fatalf("unscoped private link = %+v, want bare peer address", unscoped)
	}
	unscopedDialer := peerDialerForLink(&net.Dialer{Timeout: time.Second}, unscoped)
	if unscopedDialer.Control != nil || unscopedDialer.LocalAddr != nil {
		t.Fatalf("unscoped private dialer unexpectedly bound Control/LocalAddr")
	}
}

// TestWave5Review3SlowSystemDNSDoesNotStarveMDNS covers Finding 6:
// a slow system DNS lookup that blocks until context cancellation must not
// consume the whole deadline and starve the .local mDNS fallback.
func TestWave5Review3SlowSystemDNSDoesNotStarveMDNS(t *testing.T) {
	origSys := lookupLANPeerHost
	origMDNS := lookupMDNSPeer
	t.Cleanup(func() {
		lookupLANPeerHost = origSys
		lookupMDNSPeer = origMDNS
	})

	sysCancelled := make(chan struct{}, 1)
	lookupLANPeerHost = func(ctx context.Context, host string) ([]netip.Addr, error) {
		<-ctx.Done()
		select {
		case sysCancelled <- struct{}{}:
		default:
		}
		return nil, ctx.Err()
	}
	var mdnsCalled atomic.Bool
	lookupMDNSPeer = func(ctx context.Context, host string, link PeerLink) ([]netip.Addr, error) {
		mdnsCalled.Store(true)
		if ctx.Err() != nil {
			t.Errorf("mDNS fallback received expired context: %v", ctx.Err())
			return nil, ctx.Err()
		}
		return []netip.Addr{netip.MustParseAddr("192.168.1.50")}, nil
	}

	start := time.Now()
	if !hostnameResolvesOnlyToPeer(t.Context(), "renderer.local", net.ParseIP("192.168.1.50")) {
		t.Fatal("slow system DNS starved .local mDNS fallback")
	}
	if !mdnsCalled.Load() {
		t.Fatal("mDNS fallback was never called")
	}
	if elapsed := time.Since(start); elapsed >= 700*time.Millisecond {
		t.Fatalf("lookup took %v, expected concurrent mDNS win well before 1s deadline", elapsed)
	}
	select {
	case <-sysCancelled:
	case <-time.After(time.Second):
		t.Fatal("losing slow system DNS context was not cancelled")
	}
}

// TestWave5Review3MDNSScopingAndPeerContinuation covers Finding 7:
// mDNS scopes queries to the announcing SSDP interface when known, and when
// multiple responses/interfaces answer the same .local name, keeps reading
// until the announcing peer is verified rather than stopping on the first A record.
func TestWave5Review3MDNSScopingAndPeerContinuation(t *testing.T) {
	lanA := ssdpInterface{device: net.Interface{Index: 2, Name: "eth0"}, ip: [4]byte{192, 168, 1, 10}}
	lanB := ssdpInterface{device: net.Interface{Index: 3, Name: "eth1"}, ip: [4]byte{192, 168, 2, 10}}
	linkB := PeerLink{
		Addr:           netip.MustParseAddr("192.168.2.50"),
		Interface:      "eth1",
		InterfaceIndex: 3,
		LocalAddr:      netip.MustParseAddr("192.168.2.10"),
	}
	scoped := mdnsInterfacesForLink(linkB, []ssdpInterface{lanA, lanB})
	if len(scoped) != 1 || scoped[0].device.Index != 3 {
		t.Fatalf("mdnsInterfacesForLink = %+v, want only eth1 (index 3)", scoped)
	}

	// Responder 1 (first interface) answers with a different device's IP.
	// Responder 2 (second interface) answers with the announcing peer's IP.
	resp1, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen resp1: %v", err)
	}
	defer resp1.Close()
	resp2, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen resp2: %v", err)
	}
	defer resp2.Close()

	go func() {
		buf := make([]byte, 1500)
		n, from, err := resp1.ReadFromUDP(buf)
		if err != nil {
			return
		}
		_, _ = resp1.WriteToUDP(buildWave5Review2MDNSResponse(buf[:n], netip.MustParseAddr("192.168.1.99")), from)
	}()
	go func() {
		buf := make([]byte, 1500)
		n, from, err := resp2.ReadFromUDP(buf)
		if err != nil {
			return
		}
		// Send an unrelated answer first, then the announcing peer's answer on the same link.
		_, _ = resp2.WriteToUDP(buildWave5Review2MDNSResponse(buf[:n], netip.MustParseAddr("192.168.2.88")), from)
		_, _ = resp2.WriteToUDP(buildWave5Review2MDNSResponse(buf[:n], netip.MustParseAddr("192.168.2.50")), from)
	}()

	origDial := mdnsQueryDial
	t.Cleanup(func() { mdnsQueryDial = origDial })
	mdnsQueryDial = func(iface ssdpInterface) (net.PacketConn, net.Addr, error) {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, nil, err
		}
		if iface.ip == lanA.ip {
			return conn, resp1.LocalAddr(), nil
		}
		return conn, resp2.LocalAddr(), nil
	}

	unscopedLink := PeerLink{Addr: netip.MustParseAddr("192.168.2.50")}
	addrs, err := mdnsLookupPeer(t.Context(), "renderer.local", unscopedLink, []ssdpInterface{{ip: lanA.ip}, {ip: lanB.ip}})
	if err != nil {
		t.Fatalf("mdnsLookupPeer: %v", err)
	}
	if !peerAnswersAllowed(addrs, netip.MustParseAddr("192.168.2.50")) {
		t.Fatalf("mdnsLookupPeer stopped before verifying announcing peer: got %v", addrs)
	}
}

// TestWave5Review3MDNSOriginAndQueryIdentity covers Finding 8:
// mDNS queries carry a non-zero transaction ID, replies from a spoofed UDP
// port, wrong ID, mismatched question, or no question are rejected, and
// on-link IP provenance is enforced.
func TestWave5Review3MDNSOriginAndQueryIdentity(t *testing.T) {
	// 1. Origin IP/port provenance checks.
	lanIface := ssdpInterface{
		device:   net.Interface{Index: 2, Name: "eth0"},
		ip:       [4]byte{192, 168, 1, 10},
		prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")},
	}
	dest5353 := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	peerLink := PeerLink{Addr: netip.MustParseAddr("192.168.1.50"), Interface: "eth0", InterfaceIndex: 2}
	for _, tc := range []struct {
		name string
		src  *net.UDPAddr
		want bool
	}{
		{"announcing peer on 5353", &net.UDPAddr{IP: net.IPv4(192, 168, 1, 50), Port: 5353}, true},
		{"on-link proxy on 5353", &net.UDPAddr{IP: net.IPv4(192, 168, 1, 1), Port: 5353}, true},
		{"wrong source port", &net.UDPAddr{IP: net.IPv4(192, 168, 1, 50), Port: 54321}, false},
		{"off-link private subnet", &net.UDPAddr{IP: net.IPv4(10, 0, 0, 50), Port: 5353}, false},
		{"public IP", &net.UDPAddr{IP: net.IPv4(8, 8, 8, 8), Port: 5353}, false},
		{"cloud metadata IP", &net.UDPAddr{IP: net.IPv4(169, 254, 169, 254), Port: 5353}, false},
		{"loopback IP on LAN query", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5353}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mdnsSourceAllowed(tc.src, dest5353, lanIface, peerLink); got != tc.want {
				t.Fatalf("mdnsSourceAllowed(%v) = %t, want %t", tc.src, got, tc.want)
			}
		})
	}

	// 2. Wire test: only the matching legacy unicast reply from the real responder succeeds.
	responder, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen responder: %v", err)
	}
	defer responder.Close()
	spoofer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen spoofer: %v", err)
	}
	defer spoofer.Close()

	queryIDCh := make(chan uint16, 1)
	go func() {
		buf := make([]byte, 1500)
		n, from, err := responder.ReadFromUDP(buf)
		if err != nil {
			return
		}
		query := append([]byte(nil), buf[:n]...)
		qid := binary.BigEndian.Uint16(query[0:2])
		queryIDCh <- qid

		// Packet 1: valid response but sent from wrong UDP port (spoofer).
		_, _ = spoofer.WriteToUDP(buildWave5Review2MDNSResponse(query, netip.MustParseAddr("192.168.1.99")), from)

		// Packet 2: wrong transaction ID from right port.
		wrongID := buildWave5Review2MDNSResponse(query, netip.MustParseAddr("192.168.1.98"))
		binary.BigEndian.PutUint16(wrongID[0:2], qid^0x00ff)
		_, _ = responder.WriteToUDP(wrongID, from)

		// Packet 3: matching ID but wrong question name.
		otherQuery, _ := buildMDNSQueryWithID("other.local", qid)
		wrongQ := buildWave5Review2MDNSResponse(otherQuery, netip.MustParseAddr("192.168.1.97"))
		_, _ = responder.WriteToUDP(wrongQ, from)

		// Send questionless packets first, with and without the matching ID.
		questionless := buildMDNSZeroIDResponse("renderer.local", netip.MustParseAddr("192.168.1.96"))
		_, _ = responder.WriteToUDP(questionless, from)
		binary.BigEndian.PutUint16(questionless[0:2], qid)
		_, _ = responder.WriteToUDP(questionless, from)

		_, _ = responder.WriteToUDP(buildWave5Review2MDNSResponse(query, netip.MustParseAddr("192.168.1.50")), from)
	}()

	origDial := mdnsQueryDial
	t.Cleanup(func() { mdnsQueryDial = origDial })
	mdnsQueryDial = func(ssdpInterface) (net.PacketConn, net.Addr, error) {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, nil, err
		}
		return conn, responder.LocalAddr(), nil
	}

	addrs, err := mdnsLookupPeer(t.Context(), "renderer.local", PeerLink{}, []ssdpInterface{{ip: [4]byte{127, 0, 0, 1}}})
	if err != nil {
		t.Fatalf("mdnsLookupPeer: %v", err)
	}
	if len(addrs) != 1 || addrs[0] != netip.MustParseAddr("192.168.1.50") {
		t.Fatalf("addresses = %v, want only [192.168.1.50] after rejecting spoofed packets", addrs)
	}
	if qid := <-queryIDCh; qid == 0 {
		t.Fatal("mDNS query used fixed transaction ID 0 instead of random non-zero ID")
	}
}

func buildMDNSZeroIDResponse(host string, addr netip.Addr) []byte {
	var buf bytes.Buffer
	// ID=0, QR+AA=0x8400, QD=0, AN=1, NS=0, AR=0
	buf.Write([]byte{0, 0, 0x84, 0x00, 0, 0, 0, 1, 0, 0, 0, 0})
	for _, label := range strings.Split(host, ".") {
		buf.WriteByte(byte(len(label)))
		buf.WriteString(label)
	}
	buf.WriteByte(0)
	buf.Write([]byte{0, 1, 0, 1, 0, 0, 0, 120, 0, 4})
	buf.Write(addr.AsSlice())
	return buf.Bytes()
}

// TestWave5Review3MalformedMDNSPacketsRejected covers Finding 9:
// truncation in later answers/authority/additional sections, trailing bytes,
// flattened label spoofing, non-ASCII Unicode folding, >255 wire length, and
// header-pointing compression pointers are all rejected completely.
func TestWave5Review3MalformedMDNSPacketsRejected(t *testing.T) {
	query, err := buildMDNSQueryWithID("renderer.local", 0x1234)
	if err != nil {
		t.Fatalf("buildMDNSQueryWithID: %v", err)
	}
	valid := buildWave5Review2MDNSResponse(query, netip.MustParseAddr("192.168.1.50"))
	if addrs, ok := parseMDNSAResponseStrict(valid, "RENDERER.LOCAL", 0x1234); !ok || len(addrs) != 1 {
		t.Fatalf("valid ASCII-case-folded response rejected: addrs=%v ok=%v", addrs, ok)
	}

	// 1. Valid answer 1 followed by truncated answer 2 -> entire packet rejected.
	truncAnswer2 := append([]byte(nil), valid...)
	binary.BigEndian.PutUint16(truncAnswer2[6:8], 2)         // ANCOUNT = 2
	truncAnswer2 = append(truncAnswer2, 0xc0, 0x0c, 0, 1, 0) // truncated RR header
	if addrs, ok := parseMDNSAResponseStrict(truncAnswer2, "renderer.local", 0x1234); ok || len(addrs) != 0 {
		t.Fatalf("truncated second answer produced addrs=%v ok=%v", addrs, ok)
	}

	// 2. Valid answer followed by truncated additional record -> rejected.
	truncAdd := append([]byte(nil), valid...)
	binary.BigEndian.PutUint16(truncAdd[10:12], 1) // ARCOUNT = 1
	truncAdd = append(truncAdd, 0xc0, 0x0c, 0, 16, 0, 1, 0, 0, 0, 60, 0, 10, 1, 2)
	if addrs, ok := parseMDNSAResponseStrict(truncAdd, "renderer.local", 0x1234); ok || len(addrs) != 0 {
		t.Fatalf("truncated additional record produced addrs=%v ok=%v", addrs, ok)
	}

	// 3. Valid answer followed by trailing garbage bytes -> rejected.
	trailing := append(append([]byte(nil), valid...), 0xde, 0xad)
	if addrs, ok := parseMDNSAResponseStrict(trailing, "renderer.local", 0x1234); ok || len(addrs) != 0 {
		t.Fatalf("trailing garbage produced addrs=%v ok=%v", addrs, ok)
	}

	// 4. Single label containing an embedded dot ("renderer.local") must NOT
	// match two-label ["renderer", "local"].
	var singleLabel bytes.Buffer
	singleLabel.Write([]byte{0, 0, 0x84, 0x00, 0, 0, 0, 1, 0, 0, 0, 0})
	singleLabel.WriteByte(byte(len("renderer.local")))
	singleLabel.WriteString("renderer.local")
	singleLabel.WriteByte(0)
	singleLabel.Write([]byte{0, 1, 0, 1, 0, 0, 0, 120, 0, 4, 192, 168, 1, 50})
	if addrs, ok := parseMDNSAResponseStrict(singleLabel.Bytes(), "renderer.local", 0); ok && len(addrs) != 0 {
		t.Fatalf("embedded-dot label matched multi-label host: %v", addrs)
	}

	// 5. Unicode Kelvin sign U+212A must NOT case-fold to ASCII 'k'.
	if equalFoldASCII([]byte("\xe2\x84\xaa"), []byte("k")) {
		t.Fatal("equalFoldASCII folded non-ASCII Kelvin sign to k")
	}

	// 6. Expanded wire length > 255 octets (63+63+63+62 = 254 presentation chars,
	// but 64+64+64+63+1 = 256 wire octets including root null) must be rejected,
	// while 63+63+63+61 = 255 wire octets is accepted.
	buildWireName := func(lengths ...int) []byte {
		var b bytes.Buffer
		b.Write(make([]byte, 12))
		for _, n := range lengths {
			b.WriteByte(byte(n))
			b.Write(bytes.Repeat([]byte("a"), n))
		}
		b.WriteByte(0)
		return b.Bytes()
	}
	maxName := buildWireName(63, 63, 63, 61)
	if _, _, ok := newMDNSNameReader(maxName).read(12, len(maxName)); !ok {
		t.Fatal("name reader rejected 255-octet wire name at RFC 1035 limit")
	}
	longName := buildWireName(63, 63, 63, 62)
	if _, _, ok := newMDNSNameReader(longName).read(12, len(longName)); ok {
		t.Fatal("name reader accepted 256-octet wire name (>255)")
	}

	// 7. Compression pointer into the 12-byte DNS header (< 12) must be rejected.
	headerPtr := make([]byte, 16)
	headerPtr[12] = 0xc0
	headerPtr[13] = 0x04
	if _, _, ok := newMDNSNameReader(headerPtr).read(12, len(headerPtr)); ok {
		t.Fatal("name reader accepted compression pointer into DNS header")
	}
}

// TestWave5Review3EvictedInFlightEntryClosesAndCapsIdleConns covers Finding 10:
// an entry evicted while a request is in flight closes its socket as soon as
// resp.Body closes, the next hop on the same pinnedPeerTransport acquires a
// newly tracked pool entry rather than reviving the evicted one, and every
// pooled transport sets an explicit MaxIdleConns cap.
func TestWave5Review3EvictedInFlightEntryClosesAndCapsIdleConns(t *testing.T) {
	closed := make(chan struct{}, 4)
	releaseBody := make(chan struct{})
	inHandler := make(chan struct{}, 2)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hold" {
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case inHandler <- struct{}{}:
			default:
			}
			<-releaseBody
		}
		_, _ = io.WriteString(w, "ok")
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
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
	wrapper := pool.transportFor(loLink)

	// Start request 1 on /hold so the entry is active while we evict it.
	req1, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/hold", nil)
	respCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := wrapper.RoundTrip(req1)
		if err != nil {
			errCh <- err
			return
		}
		respCh <- resp
	}()

	select {
	case <-inHandler:
	case err := <-errCh:
		t.Fatalf("req1 failed: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("req1 never reached server")
	}

	pool.mu.Lock()
	firstEntry := pool.pinned[loLink.dedupKey()]
	pool.mu.Unlock()
	if firstEntry == nil {
		t.Fatal("expected pool entry for loLink")
	}
	if firstEntry.transport.MaxIdleConns <= 0 {
		t.Fatalf("pooled transport MaxIdleConns = %d, want explicit positive cap", firstEntry.transport.MaxIdleConns)
	}

	// Evict loLink while req1 is STILL in flight.
	for i := 0; i < peerTransportMaxEntries; i++ {
		addr := netip.AddrFrom4([4]byte{10, 1, byte(i / 256), byte(i % 256)})
		pool.entryFor(PeerLink{Addr: addr})
	}
	close(releaseBody)

	var resp1 *http.Response
	select {
	case resp1 = <-respCh:
	case err := <-errCh:
		t.Fatalf("req1 error: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for req1 response")
	}
	_, _ = io.Copy(io.Discard, resp1.Body)
	_ = resp1.Body.Close()

	// Closing resp1.Body must retire the evicted entry's socket immediately.
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("evicted in-flight entry did not close its socket upon body close")
	}

	// A second hop through the SAME wrapper must acquire a fresh pool-tracked
	// entry rather than reusing the evicted firstEntry.
	req2, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/next", nil)
	resp2, err := wrapper.RoundTrip(req2)
	if err != nil {
		t.Fatalf("req2 failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp2.Body)
	_ = resp2.Body.Close()

	pool.mu.Lock()
	secondEntry := pool.pinned[loLink.dedupKey()]
	pool.mu.Unlock()
	if secondEntry == nil || secondEntry == firstEntry {
		t.Fatal("second hop revived evicted entry instead of acquiring a fresh tracked entry")
	}
}

// TestWave5Review3DIDLFramingStrict covers Finding 11:
// XML 1.0 whitespace only (rejecting NEL U+0085 and NBSP U+00A0 raw or
// numeric-referenced) and strict XML declaration placement.
func TestWave5Review3DIDLFramingStrict(t *testing.T) {
	validWithDecl := `<?xml version="1.0" encoding="utf-8"?><DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"></DIDL-Lite>`
	if got := sanitizeCurrentURIMetaData(validWithDecl); got != validWithDecl {
		t.Fatalf("valid DIDL with leading XML declaration was rejected: %q", got)
	}

	for _, tc := range []struct {
		name     string
		metadata string
	}{
		{"encoded NEL before root", "&#x85;<DIDL-Lite></DIDL-Lite>"},
		{"encoded NEL after root", "<DIDL-Lite></DIDL-Lite>&#x85;"},
		{"raw NEL before root", "\u0085<DIDL-Lite></DIDL-Lite>"},
		{"raw NEL after root", "<DIDL-Lite></DIDL-Lite>\u0085"},
		{"encoded NBSP before root", "&#xA0;<DIDL-Lite></DIDL-Lite>"},
		{"encoded NBSP after root", "<DIDL-Lite></DIDL-Lite>&#xA0;"},
		{"raw NBSP after root", "<DIDL-Lite></DIDL-Lite>\u00a0"},
		{"xml decl after root", `<DIDL-Lite></DIDL-Lite><?xml version="1.0"?>`},
		{"xml decl after whitespace", ` <?xml version="1.0"?><DIDL-Lite></DIDL-Lite>`},
		{"xml decl after comment", `<!-- c --><?xml version="1.0"?><DIDL-Lite></DIDL-Lite>`},
		{"xml decl inside root", `<DIDL-Lite><?xml version="1.0"?></DIDL-Lite>`},
		{"uppercase XML decl", `<?XML version="1.0"?><DIDL-Lite></DIDL-Lite>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeCurrentURIMetaData(tc.metadata); got != "" {
				t.Fatalf("invalid DIDL framing was accepted: %q", got)
			}
		})
	}
}

// TestWave5Review3StrictSOAPDecoder covers Finding 12:
// reject trailing roots, repeated Body elements, missing Body, and trailing junk
// while accepting valid envelopes (including optional SOAP Header).
func TestWave5Review3StrictSOAPDecoder(t *testing.T) {
	validWithHeader := `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">` +
		`<s:Header><h:Auth xmlns:h="urn:test">ok</h:Auth></s:Header>` +
		`<s:Body><u:Play xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><InstanceID>0</InstanceID></u:Play></s:Body>` +
		`</s:Envelope>`
	elem, err := decodeSOAP([]byte(validWithHeader))
	if err != nil || elem.XMLName.Local != "Play" {
		t.Fatalf("valid SOAP envelope with Header failed: elem=%+v err=%v", elem, err)
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "trailing second root",
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:Play/></s:Body></s:Envelope><evil/>`,
		},
		{
			name: "repeated Body elements",
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:Play/></s:Body><s:Body><u:Stop/></s:Body></s:Envelope>`,
		},
		{
			name: "missing Body element",
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Header/></s:Envelope>`,
		},
		{
			name: "two elements inside Body",
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:Play/><u:Stop/></s:Body></s:Envelope>`,
		},
		{
			name: "trailing xml declaration",
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:Play/></s:Body></s:Envelope><?xml version="1.0"?>`,
		},
		{
			name: "trailing text",
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:Play/></s:Body></s:Envelope>junk`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if elem, err := decodeSOAP([]byte(tc.body)); err == nil {
				t.Fatalf("malformed SOAP envelope was accepted: %+v", elem)
			}
		})
	}
}

// TestWave5Review3AVTransportSchemaAndNextPrevious covers Finding 13:
// CurrentTrackURI is advertised as string, and Next/Previous are advertised in
// SCPD and return 711 (Illegal seek target) on InstanceID=0, 718 on nonzero
// InstanceID, and 402 on malformed InstanceID.
func TestWave5Review3AVTransportSchemaAndNextPrevious(t *testing.T) {
	receiver := &Receiver{OnReceive: func(ReceivedMedia) {}}
	addr := secStartReceiver(t, receiver)

	var scpd struct {
		Actions []struct {
			Name string `xml:"name"`
		} `xml:"actionList>action"`
		Variables []struct {
			Name     string `xml:"name"`
			DataType string `xml:"dataType"`
		} `xml:"serviceStateTable>stateVariable"`
	}
	if err := xml.Unmarshal([]byte(wave5FetchSCPD(t, addr)), &scpd); err != nil {
		t.Fatalf("decode SCPD: %v", err)
	}
	actions := make(map[string]bool, len(scpd.Actions))
	for _, a := range scpd.Actions {
		actions[a.Name] = true
	}
	for _, required := range []string{"Next", "Previous"} {
		if !actions[required] {
			t.Fatalf("AVTransport SCPD missing required action %q", required)
		}
	}
	foundTrackURI := false
	for _, v := range scpd.Variables {
		if v.Name == "CurrentTrackURI" {
			foundTrackURI = true
			if v.DataType != "string" {
				t.Fatalf("CurrentTrackURI dataType = %q, want string", v.DataType)
			}
		}
	}
	if !foundTrackURI {
		t.Fatal("CurrentTrackURI state variable missing from SCPD")
	}

	for _, action := range []string{"Next", "Previous"} {
		// InstanceID=0 -> 711 Illegal seek target (not 401 Invalid Action).
		status, code := wave5ReviewSOAPFault(t, addr, avTransportType, avTransportPath,
			action, soapArgument("InstanceID", "0"))
		if status != http.StatusInternalServerError || code != 711 {
			t.Fatalf("%s(InstanceID=0) = HTTP %d code %d, want 500 / 711", action, status, code)
		}
		// Nonzero valid InstanceID -> 718 Invalid InstanceID.
		status, code = wave5ReviewSOAPFault(t, addr, avTransportType, avTransportPath,
			action, soapArgument("InstanceID", "1"))
		if status != http.StatusInternalServerError || code != 718 {
			t.Fatalf("%s(InstanceID=1) = HTTP %d code %d, want 500 / 718", action, status, code)
		}
		// Malformed InstanceID -> 402 Invalid Args.
		status, code = wave5ReviewSOAPFault(t, addr, avTransportType, avTransportPath,
			action, soapArgument("InstanceID", "bad"))
		if status != http.StatusInternalServerError || code != 402 {
			t.Fatalf("%s(InstanceID=bad) = HTTP %d code %d, want 500 / 402", action, status, code)
		}
	}
}

// TestWave5Review3HostnameStubPreventsLiveLANMDNS covers Finding 14:
// wave5StubLANPeerLookup stubs both the system resolver and the .local mDNS
// fallback so hostname rejection tests never touch the live LAN.
func TestWave5Review3HostnameStubPreventsLiveLANMDNS(t *testing.T) {
	origDial := mdnsQueryDial
	t.Cleanup(func() { mdnsQueryDial = origDial })
	mdnsQueryDial = func(ssdpInterface) (net.PacketConn, net.Addr, error) {
		t.Fatal("hostname rejection test touched live mDNS query dial")
		return nil, nil, errors.New("unexpected live LAN query")
	}
	wave5StubLANPeerLookup(t, map[string][]string{"renderer.local": {"192.168.1.99"}}, nil)
	if hostnameResolvesOnlyToPeer(t.Context(), "renderer.local", net.ParseIP("192.168.1.50")) {
		t.Fatal("mismatched .local host was accepted")
	}
}
