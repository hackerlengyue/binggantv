package dlna

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
)

type syntheticDatagram struct {
	payload []byte
	control *ipv4.ControlMessage
	from    *net.UDPAddr
}

type syntheticDatagramReader struct {
	ch       chan syntheticDatagram
	closed   chan struct{}
	deadline time.Time
	mu       sync.Mutex
	once     sync.Once
}

func newSyntheticDatagramReader() *syntheticDatagramReader {
	return &syntheticDatagramReader{
		ch:     make(chan syntheticDatagram, 8),
		closed: make(chan struct{}),
	}
}

func (r *syntheticDatagramReader) deliver(pkt syntheticDatagram) {
	select {
	case r.ch <- pkt:
	case <-r.closed:
	}
}

func (r *syntheticDatagramReader) ReadFrom(p []byte) (int, *ipv4.ControlMessage, net.Addr, error) {
	r.mu.Lock()
	dl := r.deadline
	r.mu.Unlock()
	var timer <-chan time.Time
	if !dl.IsZero() {
		wait := time.Until(dl)
		if wait <= 0 {
			return 0, nil, nil, context.DeadlineExceeded
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		timer = t.C
	}
	select {
	case pkt := <-r.ch:
		n := copy(p, pkt.payload)
		return n, pkt.control, pkt.from, nil
	case <-r.closed:
		return 0, nil, nil, net.ErrClosed
	case <-timer:
		return 0, nil, nil, context.DeadlineExceeded
	}
}

func (r *syntheticDatagramReader) SetReadDeadline(t time.Time) error {
	r.mu.Lock()
	r.deadline = t
	r.mu.Unlock()
	return nil
}

func (r *syntheticDatagramReader) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

func TestSSDPDiscoveryProbesSecondaryIPv4SubnetAndRetainsLocalAddr(t *testing.T) {
	primaryIP := net.IPv4(192, 168, 10, 5).To4()
	secondaryIP := net.IPv4(10, 20, 30, 5).To4()
	rendererIP := net.IPv4(10, 20, 30, 99).To4()
	primarySrc := [4]byte(primaryIP)
	secondarySrc := [4]byte(secondaryIP)

	selected := selectSSDPInterfaces([]ssdpInterfaceCandidate{
		{
			device: net.Interface{Index: 7, Name: "en0", Flags: net.FlagUp | net.FlagMulticast},
			addrs: []net.Addr{
				&net.IPNet{IP: primaryIP, Mask: net.CIDRMask(24, 32)},
				&net.IPNet{IP: secondaryIP, Mask: net.CIDRMask(24, 32)},
			},
		},
	})
	if len(selected) != 1 {
		t.Fatalf("selectSSDPInterfaces = %d interfaces, want 1", len(selected))
	}
	sources := msearchProbeSources(selected[0])
	if len(sources) != 2 || sources[0] != primarySrc || sources[1] != secondarySrc {
		t.Fatalf("msearchProbeSources = %v, want [%v %v]", sources, primarySrc, secondarySrc)
	}

	// Hook discovery sockets, probe socket creation, packet transmission, and
	// datagram readers so the full multicast discoverScan runs deterministically
	// without real secondary-subnet NIC bindings.
	origDiscovery := listenDiscoverySocket
	origProbeListen := listenMSearchProbeSocket
	origProbeWrite := writeMSearchProbePacket
	origReader := newSSDPDatagramReader
	t.Cleanup(func() {
		listenDiscoverySocket = origDiscovery
		listenMSearchProbeSocket = origProbeListen
		writeMSearchProbePacket = origProbeWrite
		newSSDPDatagramReader = origReader
	})

	newLoopbackUDP := func() *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatalf("listen loopback udp: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	wildcardConn := newLoopbackUDP()
	listenDiscoverySocket = func() (*net.UDPConn, error) { return wildcardConn, nil }

	var mu sync.Mutex
	boundSources := make(map[[4]byte]int)
	probedSources := make(map[[4]byte]int)
	connToSource := make(map[*net.UDPConn][4]byte)
	sourceToReader := make(map[[4]byte]*syntheticDatagramReader)
	repliedOnce := false

	listenMSearchProbeSocket = func(source [4]byte) (*net.UDPConn, error) {
		c := newLoopbackUDP()
		mu.Lock()
		boundSources[source]++
		connToSource[c] = source
		mu.Unlock()
		return c, nil
	}

	wildcardReader := newSyntheticDatagramReader()
	newSSDPDatagramReader = func(conn *net.UDPConn) ssdpDatagramReader {
		if conn == wildcardConn {
			return wildcardReader
		}
		r := newSyntheticDatagramReader()
		mu.Lock()
		if src, ok := connToSource[conn]; ok {
			sourceToReader[src] = r
		}
		mu.Unlock()
		return r
	}

	const descLocation = "http://10.20.30.99:8008/description.xml"
	const udn = "uuid:secondary-subnet-renderer"
	msearchReply := []byte(fmt.Sprintf(
		"HTTP/1.1 200 OK\r\nST: %s\r\nUSN: %s::%s\r\nLOCATION: %s\r\nCACHE-CONTROL: max-age=1800\r\n\r\n",
		mediaRendererType, udn, mediaRendererType, descLocation,
	))

	writeMSearchProbePacket = func(probe msearchProbeSocket, packet []byte, target *net.UDPAddr) (int, error) {
		mu.Lock()
		probedSources[probe.source]++
		shouldReply := probe.source == secondarySrc && !repliedOnce
		if shouldReply {
			repliedOnce = true
		}
		reader := sourceToReader[probe.source]
		mu.Unlock()
		if shouldReply && reader != nil {
			// Renderer answers ONLY the secondary subnet probe, simulating no
			// return route to the preferred primary subnet 192.168.10.0/24.
			reader.deliver(syntheticDatagram{
				payload: msearchReply,
				control: &ipv4.ControlMessage{IfIndex: 7, Dst: secondaryIP},
				from:    &net.UDPAddr{IP: rendererIP, Port: 1900},
			})
		}
		return len(packet), nil
	}

	var observedLink PeerLink
	var observedFetch bool
	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != descLocation {
			return nil, fmt.Errorf("unexpected description request %s", req.URL)
		}
		link, ok := peerLinkFromContext(req.Context())
		mu.Lock()
		observedLink = link
		observedFetch = ok
		mu.Unlock()
		body := round61DescriptionXML(udn)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/xml"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}

	devices, err := discoverScan(t.Context(), client, 250*time.Millisecond, ssdpGroup, selected, false)
	if err != nil {
		t.Fatalf("discoverScan: %v", err)
	}

	mu.Lock()
	primaryBound := boundSources[primarySrc]
	secondaryBound := boundSources[secondarySrc]
	primarySent := probedSources[primarySrc]
	secondarySent := probedSources[secondarySrc]
	gotFetch := observedFetch
	gotFetchLink := observedLink
	mu.Unlock()

	if primaryBound != 1 || secondaryBound != 1 {
		t.Fatalf("bound probe sockets primary=%d secondary=%d, want 1 each", primaryBound, secondaryBound)
	}
	if primarySent == 0 || secondarySent == 0 {
		t.Fatalf("M-SEARCH packets sent primary=%d secondary=%d, want >0 on both subnets", primarySent, secondarySent)
	}
	if len(devices) != 1 || devices[0].ID != udn {
		t.Fatalf("discovered devices = %+v, want secondary-subnet renderer %q", devices, udn)
	}

	wantPeer := netip.MustParseAddr("10.20.30.99")
	wantLocal := netip.MustParseAddr("10.20.30.5")
	if !gotFetch || gotFetchLink.Addr != wantPeer || gotFetchLink.Interface != "en0" ||
		gotFetchLink.InterfaceIndex != 7 || gotFetchLink.LocalAddr != wantLocal {
		t.Fatalf("description fetch PeerLink = %+v (ok=%v), want peer=%s iface=en0(7) local=%s",
			gotFetchLink, gotFetch, wantPeer, wantLocal)
	}
	if devPeer := devices[0].Peer; devPeer.Addr != wantPeer || devPeer.Interface != "en0" ||
		devPeer.InterfaceIndex != 7 || devPeer.LocalAddr != wantLocal {
		t.Fatalf("device.Peer = %+v, want peer=%s iface=en0(7) local=%s",
			devPeer, wantPeer, wantLocal)
	}
	ctrlLink, ok := peerLinkFromContext(devices[0].withPeerPin(t.Context()))
	if !ok || ctrlLink.LocalAddr != wantLocal || ctrlLink.Interface != "en0" || ctrlLink.InterfaceIndex != 7 {
		t.Fatalf("device.withPeerPin PeerLink = %+v (ok=%v), want local=%s iface=en0(7)", ctrlLink, ok, wantLocal)
	}
}

func TestSSDPProbeSourceFallbackPreservesAutoIPSecurity(t *testing.T) {
	iface := selectSSDPInterfaces([]ssdpInterfaceCandidate{
		{
			device: net.Interface{Index: 7, Name: "en0", Flags: net.FlagUp | net.FlagMulticast},
			addrs: []net.Addr{
				&net.IPNet{IP: net.IPv4(192, 168, 10, 5), Mask: net.CIDRMask(24, 32)},
				&net.IPNet{IP: net.IPv4(10, 20, 30, 5), Mask: net.CIDRMask(24, 32)},
				&net.IPNet{IP: net.IPv4(169, 254, 10, 5), Mask: net.CIDRMask(16, 32)},
			},
		},
	})[0]
	probe := msearchProbeSocket{source: [4]byte{10, 20, 30, 5}, iface: iface}

	// Without kernel IP_PKTINFO or OS-enforced interface binding, a private
	// peer on the probe's subnet retains LocalAddr as a source hint while
	// leaving the verified egress interface pin unset so overlapping private
	// subnets on a multihomed host cannot pin HTTP/SOAP to the wrong LAN.
	privLink := peerLinkForProbe(net.IPv4(10, 20, 30, 99), discoveryScope{}, probe)
	if privLink.LocalAddr != netip.MustParseAddr("10.20.30.5") {
		t.Fatalf("private peer fallback LocalAddr = %v, want 10.20.30.5", privLink.LocalAddr)
	}
	if privLink.Interface != "" || privLink.InterfaceIndex != 0 {
		t.Fatalf("private peer fallback unexpectedly set interface pin without verified ingress: %+v", privLink)
	}
	unpinnedDialer := peerDialerForLink(&net.Dialer{}, privLink)
	if tcpAddr, ok := unpinnedDialer.LocalAddr.(*net.TCPAddr); !ok || !tcpAddr.IP.Equal(net.IPv4(10, 20, 30, 5)) {
		t.Fatalf("unpinned dialer LocalAddr = %v, want 10.20.30.5", unpinnedDialer.LocalAddr)
	}
	if unpinnedDialer.Control != nil {
		t.Fatal("unpinned dialer unexpectedly bound egress interface without verified ingress")
	}

	// With verified kernel packet ingress metadata, the interface pin IS set.
	verifiedScope := discoveryScopeForIngress(&ipv4.ControlMessage{IfIndex: 7}, discoveryScope{}, []ssdpInterface{iface})
	verifiedLink := peerLinkForProbe(net.IPv4(10, 20, 30, 99), verifiedScope, probe)
	if verifiedLink.LocalAddr != netip.MustParseAddr("10.20.30.5") || verifiedLink.Interface != "en0" || verifiedLink.InterfaceIndex != 7 {
		t.Fatalf("verified ingress link = %+v, want 10.20.30.5 pinned to en0(7)", verifiedLink)
	}
	if pinnedDialer := peerDialerForLink(&net.Dialer{}, verifiedLink); pinnedDialer.Control == nil {
		t.Fatal("verified ingress dialer did not bind egress interface")
	}

	// With an OS-enforced receive interface scope, the interface pin IS set.
	enforcedScope := discoveryScopeForIngress(nil, discoveryScope{iface: iface, known: true, osEnforcedScope: true}, []ssdpInterface{iface})
	enforcedLink := peerLinkForProbe(net.IPv4(10, 20, 30, 99), enforcedScope, probe)
	if enforcedLink.LocalAddr != netip.MustParseAddr("10.20.30.5") || enforcedLink.Interface != "en0" || enforcedLink.InterfaceIndex != 7 {
		t.Fatalf("OS-enforced scope link = %+v, want 10.20.30.5 pinned to en0(7)", enforcedLink)
	}

	// Without kernel IP_PKTINFO, an Auto-IP peer is STILL rejected by scope and
	// never granted AutoIP scope.
	autoScope := discoveryScopeForIngress(nil, discoveryScope{}, []ssdpInterface{iface})
	if autoScope.peerAllowed(net.IPv4(169, 254, 10, 99), false) {
		t.Fatal("Auto-IP peer was allowed without per-packet kernel ingress metadata")
	}
	autoLink := peerLinkForProbe(net.IPv4(169, 254, 10, 99), autoScope, msearchProbeSocket{source: [4]byte{169, 254, 10, 5}, iface: iface})
	if autoLink.AutoIP || autoLink.LocalAddr.IsValid() || autoLink.Interface != "" {
		t.Fatalf("Auto-IP peer without ingress metadata unexpectedly got link scope: %+v", autoLink)
	}
}

func TestSSDPDiscoveryBudgetNotExhaustedBySameSubnetAliases(t *testing.T) {
	// Configure 16 same-subnet IPv4 aliases on a single NIC.
	var addrs []net.Addr
	for host := byte(1); host <= 16; host++ {
		addrs = append(addrs, &net.IPNet{IP: net.IPv4(192, 168, 10, host), Mask: net.CIDRMask(24, 32)})
	}
	selected := selectSSDPInterfaces([]ssdpInterfaceCandidate{{
		device: net.Interface{Index: 9, Name: "en0", Flags: net.FlagUp | net.FlagMulticast},
		addrs:  addrs,
	}})
	if len(selected) != 1 {
		t.Fatalf("selectSSDPInterfaces = %d, want 1", len(selected))
	}
	sources := msearchProbeSources(selected[0])
	if len(sources) != 16 {
		t.Fatalf("len(msearchProbeSources) = %d, want 16 aliases", len(sources))
	}

	origDiscovery := listenDiscoverySocket
	origProbeListen := listenMSearchProbeSocket
	origProbeWrite := writeMSearchProbePacket
	origReader := newSSDPDatagramReader
	t.Cleanup(func() {
		listenDiscoverySocket = origDiscovery
		listenMSearchProbeSocket = origProbeListen
		writeMSearchProbePacket = origProbeWrite
		newSSDPDatagramReader = origReader
	})

	newLoopbackUDP := func() *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatalf("listen loopback udp: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	wildcardConn := newLoopbackUDP()
	listenDiscoverySocket = func() (*net.UDPConn, error) { return wildcardConn, nil }

	const rendererCount = 24 // 24 renderers * 16 aliases = 384 replies > 256 budget!
	var mu sync.Mutex
	connToSource := make(map[*net.UDPConn][4]byte)
	sourceToReader := make(map[[4]byte]*syntheticDatagramReader)
	repliedPerSource := make(map[[4]byte]bool)

	listenMSearchProbeSocket = func(source [4]byte) (*net.UDPConn, error) {
		c := newLoopbackUDP()
		mu.Lock()
		connToSource[c] = source
		mu.Unlock()
		return c, nil
	}

	wildcardReader := newSyntheticDatagramReader()
	newSSDPDatagramReader = func(conn *net.UDPConn) ssdpDatagramReader {
		if conn == wildcardConn {
			return wildcardReader
		}
		r := &syntheticDatagramReader{
			ch:     make(chan syntheticDatagram, rendererCount+4),
			closed: make(chan struct{}),
		}
		mu.Lock()
		if src, ok := connToSource[conn]; ok {
			sourceToReader[src] = r
		}
		mu.Unlock()
		return r
	}

	// Renderer 24 intentionally rejects dials from alias .1 and only accepts
	// an alternative alias (.2..16), verifying that retained source alternatives
	// remain usable for dialing while sharing a single budget slot.
	fallbackRendererIP := netip.MustParseAddr("192.168.10.124")
	blockedLocal := netip.MustParseAddr("192.168.10.1")

	writeMSearchProbePacket = func(probe msearchProbeSocket, packet []byte, target *net.UDPAddr) (int, error) {
		mu.Lock()
		already := repliedPerSource[probe.source]
		repliedPerSource[probe.source] = true
		reader := sourceToReader[probe.source]
		mu.Unlock()
		if !already && reader != nil {
			for i := 1; i <= rendererCount; i++ {
				peerIP := net.IPv4(192, 168, 10, byte(100+i)).To4()
				loc := fmt.Sprintf("http://192.168.10.%d:8008/description.xml", 100+i)
				udn := fmt.Sprintf("uuid:alias-budget-renderer-%02d", i)
				reply := []byte(fmt.Sprintf(
					"HTTP/1.1 200 OK\r\nST: %s\r\nUSN: %s::%s\r\nLOCATION: %s\r\nCACHE-CONTROL: max-age=1800\r\n\r\n",
					mediaRendererType, udn, mediaRendererType, loc,
				))
				reader.deliver(syntheticDatagram{
					payload: reply,
					control: &ipv4.ControlMessage{IfIndex: 9, Dst: net.IP(probe.source[:])},
					from:    &net.UDPAddr{IP: peerIP, Port: 1900},
				})
			}
		}
		return len(packet), nil
	}

	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		link, ok := peerLinkFromContext(req.Context())
		if !ok {
			return nil, fmt.Errorf("missing peer link for %s", req.URL)
		}
		if link.Addr == fallbackRendererIP && link.LocalAddr == blockedLocal {
			return nil, fmt.Errorf("simulated ACL failure from %s", link.LocalAddr)
		}
		ipBytes := link.Addr.As4()
		idx := int(ipBytes[3]) - 100
		udn := fmt.Sprintf("uuid:alias-budget-renderer-%02d", idx)
		body := round61DescriptionXML(udn)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/xml"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}

	devices, err := discoverScan(t.Context(), client, 400*time.Millisecond, ssdpGroup, selected, false)
	if err != nil {
		t.Fatalf("discoverScan: %v", err)
	}
	if len(devices) != rendererCount {
		t.Fatalf("discovered %d devices, want all %d distinct renderers without alias budget exhaustion", len(devices), rendererCount)
	}
	foundByID := make(map[string]Device, len(devices))
	for _, dev := range devices {
		foundByID[dev.ID] = dev
	}
	for i := 1; i <= rendererCount; i++ {
		udn := fmt.Sprintf("uuid:alias-budget-renderer-%02d", i)
		dev, ok := foundByID[udn]
		if !ok {
			t.Fatalf("missing renderer %s (starved by alias duplicates)", udn)
		}
		if i == rendererCount && dev.Peer.LocalAddr == blockedLocal {
			t.Fatalf("renderer %s unexpectedly succeeded with blocked local source %v", udn, dev.Peer.LocalAddr)
		}
	}

	// Deterministic sink unit check: 256 distinct renderers * 16 aliases (4096
	// offers) fit in the 256-slot budget; at 256 entries an unseen 257th
	// renderer is dropped without returning false (so the receive loop stays
	// alive), and a late source alias for an already-admitted entry still
	// reaches and re-queues that entry after its first source fails.
	t.Run("sink budgets distinct peers and admits late fallback alias at full budget", func(t *testing.T) {
		ch := make(chan *discoveryCandidateEntry, maxDiscoveryLocations)
		sink := newDiscoveryLocationSink(t.Context(), ch)
		firstPeer := netip.AddrFrom4([4]byte{10, 0, 0, 1})
		firstLoc := "http://10.0.0.1:8008/desc.xml"
		firstAlias := PeerLink{
			Addr:           firstPeer,
			Interface:      "en0",
			InterfaceIndex: 9,
			LocalAddr:      netip.MustParseAddr("192.168.10.1"),
		}
		if !sink.offer(discoveryCandidate{location: firstLoc, link: firstAlias}) {
			t.Fatal("first offer rejected")
		}
		firstEntry := <-ch
		gotFirst, ok := sink.nextLink(firstEntry)
		if !ok || gotFirst != firstAlias {
			t.Fatalf("first nextLink = %+v (ok=%v), want %+v", gotFirst, ok, firstAlias)
		}
		// Simulate first source failing so the entry is drained and unfinished.
		if _, ok := sink.nextLink(firstEntry); ok {
			t.Fatal("expected firstEntry to drain after single alias")
		}

		// Fill the remaining 255 slots with 16 aliases each.
		for r := 1; r < maxDiscoveryLocations; r++ {
			peer := netip.AddrFrom4([4]byte{10, 0, byte(r / 200), byte(r%200 + 1)})
			loc := fmt.Sprintf("http://%s:8008/desc.xml", peer)
			for alias := byte(1); alias <= 16; alias++ {
				cand := discoveryCandidate{
					location: loc,
					link: PeerLink{
						Addr:           peer,
						Interface:      "en0",
						InterfaceIndex: 9,
						LocalAddr:      netip.AddrFrom4([4]byte{192, 168, 10, alias}),
					},
				}
				if !sink.offer(cand) {
					t.Fatalf("offer rejected before budget full: renderer=%d alias=%d", r, alias)
				}
			}
		}
		if len(ch) != maxDiscoveryLocations-1 {
			t.Fatalf("queued remaining entries = %d, want %d", len(ch), maxDiscoveryLocations-1)
		}

		// 257th unseen renderer must be dropped (not admitted), while offer
		// keeps returning true so the reader loop does not terminate early.
		overflow := discoveryCandidate{
			location: "http://10.0.99.99:8008/desc.xml",
			link: PeerLink{
				Addr:           netip.MustParseAddr("10.0.99.99"),
				Interface:      "en0",
				InterfaceIndex: 9,
				LocalAddr:      netip.MustParseAddr("192.168.10.1"),
			},
		}
		if !sink.offer(overflow) {
			t.Fatal("offer returned false on unseen candidate at full budget, which would prematurely stop the receive loop")
		}
		if len(sink.entries) != maxDiscoveryLocations || len(ch) != maxDiscoveryLocations-1 {
			t.Fatalf("257th unseen renderer was admitted past cap: entries=%d queued=%d", len(sink.entries), len(ch))
		}

		// A late source alias arriving AFTER the budget is full must still reach
		// the already-admitted firstEntry and re-queue it for fallback dialing.
		secondAlias := PeerLink{
			Addr:           firstPeer,
			Interface:      "en0",
			InterfaceIndex: 9,
			LocalAddr:      netip.MustParseAddr("192.168.10.2"),
		}
		if !sink.offer(discoveryCandidate{location: firstLoc, link: secondAlias}) {
			t.Fatal("late fallback alias offer rejected at full budget")
		}
		// Drain the 255 queued entries to reach the re-queued firstEntry.
		var requeued *discoveryCandidateEntry
		for i := 0; i < maxDiscoveryLocations; i++ {
			requeued = <-ch
		}
		if requeued != firstEntry {
			t.Fatal("late fallback alias did not reuse and re-queue the existing budgeted entry")
		}
		gotSecond, ok := sink.nextLink(requeued)
		if !ok || gotSecond != secondAlias {
			t.Fatalf("second nextLink = %+v (ok=%v), want %+v", gotSecond, ok, secondAlias)
		}
		sink.markSucceeded(requeued)
		thirdAlias := PeerLink{
			Addr:           firstPeer,
			Interface:      "en0",
			InterfaceIndex: 9,
			LocalAddr:      netip.MustParseAddr("192.168.10.3"),
		}
		if !sink.offer(discoveryCandidate{location: firstLoc, link: thirdAlias}) {
			t.Fatal("offer after success returned false")
		}
		if len(ch) != 0 {
			t.Fatal("succeeded entry was unexpectedly re-queued on subsequent alias")
		}
	})

	// End-to-end receive-loop check: after 256 entries fill the sink, an unseen
	// 257th packet on readSearchResponsesForProbe must not stop the loop before
	// a later source alias for an admitted entry is read.
	t.Run("receive loop keeps reading late aliases after budget fills", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ch := make(chan *discoveryCandidateEntry, maxDiscoveryLocations)
		sink := newDiscoveryLocationSink(ctx, ch)

		iface := selected[0]
		probe := msearchProbeSocket{source: [4]byte{192, 168, 10, 2}, iface: iface}
		targetPeer := net.IPv4(192, 168, 10, 50).To4()
		targetLoc := "http://192.168.10.50:8008/description.xml"

		// Pre-admit targetPeer via alias .1 (exhausted without success) + 255 others.
		admittedLink := PeerLink{
			Addr:           netip.MustParseAddr("192.168.10.50"),
			Interface:      "en0",
			InterfaceIndex: 9,
			LocalAddr:      netip.MustParseAddr("192.168.10.1"),
		}
		sink.offer(discoveryCandidate{location: targetLoc, link: admittedLink})
		admittedEntry := <-ch
		_, _ = sink.nextLink(admittedEntry)
		_, _ = sink.nextLink(admittedEntry) // drain so queued=false

		for r := 1; r < maxDiscoveryLocations; r++ {
			peer := netip.AddrFrom4([4]byte{10, 1, byte(r / 200), byte(r%200 + 1)})
			sink.offer(discoveryCandidate{
				location: fmt.Sprintf("http://%s:8008/description.xml", peer),
				link: PeerLink{
					Addr:           peer,
					Interface:      "en0",
					InterfaceIndex: 9,
					LocalAddr:      netip.MustParseAddr("192.168.10.1"),
				},
			})
			<-ch
		}

		reader := &syntheticDatagramReader{
			ch:     make(chan syntheticDatagram, 4),
			closed: make(chan struct{}),
		}
		// Packet 1: unseen 257th renderer arrives first while budget is full.
		reader.deliver(syntheticDatagram{
			payload: []byte("HTTP/1.1 200 OK\r\nST: " + mediaRendererType + "\r\nUSN: uuid:overflow::" + mediaRendererType + "\r\nLOCATION: http://10.99.99.99:8008/description.xml\r\n\r\n"),
			control: &ipv4.ControlMessage{IfIndex: 9, Dst: net.IPv4(192, 168, 10, 2)},
			from:    &net.UDPAddr{IP: net.IPv4(10, 99, 99, 99), Port: 1900},
		})
		// Packet 2: late alias .2 for the already-admitted targetPeer arrives after.
		reader.deliver(syntheticDatagram{
			payload: []byte("HTTP/1.1 200 OK\r\nST: " + mediaRendererType + "\r\nUSN: uuid:target::" + mediaRendererType + "\r\nLOCATION: " + targetLoc + "\r\n\r\n"),
			control: &ipv4.ControlMessage{IfIndex: 9, Dst: net.IPv4(192, 168, 10, 2)},
			from:    &net.UDPAddr{IP: targetPeer, Port: 1900},
		})

		done := make(chan struct{})
		go func() {
			defer close(done)
			readSearchResponsesForProbe(ctx, reader, probe, sink, false, selected)
		}()

		select {
		case gotEntry := <-ch:
			if gotEntry != admittedEntry {
				t.Fatalf("unexpected entry re-queued: %+v", gotEntry)
			}
			gotLink, ok := sink.nextLink(gotEntry)
			if !ok || gotLink.LocalAddr != netip.MustParseAddr("192.168.10.2") {
				t.Fatalf("late alias link = %+v (ok=%v), want LocalAddr 192.168.10.2", gotLink, ok)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("receive loop stopped on 257th unseen candidate and dropped late alias for admitted entry")
		}
		cancel()
		<-done
	})
}

func TestSSDPDiscoveryOverlappingLANsWithoutIngressMetadataDoNotSuppressEachOther(t *testing.T) {
	lanASrc := [4]byte{192, 168, 10, 5}
	lanBSrc := [4]byte{192, 168, 10, 7}
	sharedPeerIP := net.IPv4(192, 168, 10, 99).To4()
	const sharedLoc = "http://192.168.10.99:8008/description.xml"

	selected := selectSSDPInterfaces([]ssdpInterfaceCandidate{
		{
			device: net.Interface{Index: 7, Name: "en0", Flags: net.FlagUp | net.FlagMulticast},
			addrs:  []net.Addr{&net.IPNet{IP: net.IP(lanASrc[:]), Mask: net.CIDRMask(24, 32)}},
		},
		{
			device: net.Interface{Index: 8, Name: "en1", Flags: net.FlagUp | net.FlagMulticast},
			addrs:  []net.Addr{&net.IPNet{IP: net.IP(lanBSrc[:]), Mask: net.CIDRMask(24, 32)}},
		},
	})
	if len(selected) != 2 {
		t.Fatalf("selectSSDPInterfaces = %d interfaces, want 2", len(selected))
	}

	origDiscovery := listenDiscoverySocket
	origProbeListen := listenMSearchProbeSocket
	origProbeWrite := writeMSearchProbePacket
	origReader := newSSDPDatagramReader
	t.Cleanup(func() {
		listenDiscoverySocket = origDiscovery
		listenMSearchProbeSocket = origProbeListen
		writeMSearchProbePacket = origProbeWrite
		newSSDPDatagramReader = origReader
	})

	newLoopbackUDP := func() *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatalf("listen loopback udp: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	wildcardConn := newLoopbackUDP()
	listenDiscoverySocket = func() (*net.UDPConn, error) { return wildcardConn, nil }

	var mu sync.Mutex
	connToSource := make(map[*net.UDPConn][4]byte)
	sourceToReader := make(map[[4]byte]*syntheticDatagramReader)
	lanAReplied := false
	lanBReplied := false
	lanAFetched := make(chan struct{})
	var lanAFetchedOnce sync.Once

	listenMSearchProbeSocket = func(source [4]byte) (*net.UDPConn, error) {
		c := newLoopbackUDP()
		mu.Lock()
		connToSource[c] = source
		mu.Unlock()
		return c, nil
	}

	wildcardReader := newSyntheticDatagramReader()
	newSSDPDatagramReader = func(conn *net.UDPConn) ssdpDatagramReader {
		if conn == wildcardConn {
			return wildcardReader
		}
		r := newSyntheticDatagramReader()
		mu.Lock()
		if src, ok := connToSource[conn]; ok {
			sourceToReader[src] = r
		}
		mu.Unlock()
		return r
	}

	makeReply := func(udn string) []byte {
		return []byte(fmt.Sprintf(
			"HTTP/1.1 200 OK\r\nST: %s\r\nUSN: %s::%s\r\nLOCATION: %s\r\nCACHE-CONTROL: max-age=1800\r\n\r\n",
			mediaRendererType, udn, mediaRendererType, sharedLoc,
		))
	}

	writeMSearchProbePacket = func(probe msearchProbeSocket, packet []byte, target *net.UDPAddr) (int, error) {
		mu.Lock()
		reader := sourceToReader[probe.source]
		sendA := probe.source == lanASrc && !lanAReplied
		if sendA {
			lanAReplied = true
		}
		sendB := probe.source == lanBSrc && !lanBReplied
		if sendB {
			lanBReplied = true
		}
		mu.Unlock()

		// Deliver replies with control == nil (no kernel ingress metadata).
		// Deliver LAN B only after LAN A's description fetch has already
		// succeeded so any shared-entry markSucceeded bug would suppress LAN B.
		if sendA && reader != nil {
			reader.deliver(syntheticDatagram{
				payload: makeReply("uuid:overlapping-lan-a"),
				control: nil,
				from:    &net.UDPAddr{IP: sharedPeerIP, Port: 1900},
			})
		}
		if sendB && reader != nil {
			go func(r *syntheticDatagramReader) {
				select {
				case <-lanAFetched:
				case <-time.After(150 * time.Millisecond):
				}
				r.deliver(syntheticDatagram{
					payload: makeReply("uuid:overlapping-lan-b"),
					control: nil,
					from:    &net.UDPAddr{IP: sharedPeerIP, Port: 1900},
				})
			}(reader)
		}
		return len(packet), nil
	}

	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		link, ok := peerLinkFromContext(req.Context())
		if !ok {
			return nil, fmt.Errorf("missing peer link for %s", req.URL)
		}
		if link.Interface != "" || link.InterfaceIndex != 0 {
			return nil, fmt.Errorf("unexpected unverified interface pin: %+v", link)
		}
		var udn string
		switch link.LocalAddr {
		case netip.AddrFrom4(lanASrc):
			udn = "uuid:overlapping-lan-a"
			lanAFetchedOnce.Do(func() { close(lanAFetched) })
		case netip.AddrFrom4(lanBSrc):
			udn = "uuid:overlapping-lan-b"
		default:
			return nil, fmt.Errorf("unexpected LocalAddr %v", link.LocalAddr)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/xml"}},
			Body:       io.NopCloser(strings.NewReader(round61DescriptionXML(udn))),
			Request:    req,
		}, nil
	})}

	devices, err := discoverScan(t.Context(), client, 450*time.Millisecond, ssdpGroup, selected, false)
	if err != nil {
		t.Fatalf("discoverScan: %v", err)
	}
	byID := make(map[string]Device, len(devices))
	for _, dev := range devices {
		byID[dev.ID] = dev
	}
	devA, okA := byID["uuid:overlapping-lan-a"]
	devB, okB := byID["uuid:overlapping-lan-b"]
	if !okA || !okB {
		t.Fatalf("discovered devices = %+v, want both overlapping-LAN renderers (lanA=%v lanB=%v)", devices, okA, okB)
	}
	if devA.Peer.LocalAddr != netip.AddrFrom4(lanASrc) || devA.Peer.Interface != "" || devA.Peer.InterfaceIndex != 0 {
		t.Fatalf("LAN A peer = %+v, want unpinned LocalAddr %v", devA.Peer, netip.AddrFrom4(lanASrc))
	}
	if devB.Peer.LocalAddr != netip.AddrFrom4(lanBSrc) || devB.Peer.Interface != "" || devB.Peer.InterfaceIndex != 0 {
		t.Fatalf("LAN B peer = %+v, want unpinned LocalAddr %v", devB.Peer, netip.AddrFrom4(lanBSrc))
	}
}

func TestMSearchProbeSourcesDeduplicatePrioritizeSubnetsAndBoundCount(t *testing.T) {
	addrs := []net.Addr{
		// Many aliases on the primary subnet 192.168.10.0/24 (plus a duplicate).
		&net.IPNet{IP: net.IPv4(192, 168, 10, 1), Mask: net.CIDRMask(24, 32)},
		&net.IPNet{IP: net.IPv4(192, 168, 10, 1), Mask: net.CIDRMask(24, 32)},
	}
	for host := byte(2); host <= 25; host++ {
		addrs = append(addrs, &net.IPNet{IP: net.IPv4(192, 168, 10, host), Mask: net.CIDRMask(24, 32)})
	}
	// Secondary private subnet, Auto-IP alias, and unusable addresses that must be filtered.
	addrs = append(addrs,
		&net.IPNet{IP: net.IPv4(10, 20, 30, 5), Mask: net.CIDRMask(24, 32)},
		&net.IPNet{IP: net.IPv4(169, 254, 10, 5), Mask: net.CIDRMask(16, 32)},
		&net.IPNet{IP: net.IPv4(169, 254, 169, 254), Mask: net.CIDRMask(16, 32)},
		&net.IPNet{IP: net.IPv4(127, 0, 0, 1), Mask: net.CIDRMask(8, 32)},
	)

	selected := selectSSDPInterfaces([]ssdpInterfaceCandidate{{
		device: net.Interface{Index: 3, Name: "en0", Flags: net.FlagUp | net.FlagMulticast},
		addrs:  addrs,
	}})
	if len(selected) != 1 {
		t.Fatalf("selectSSDPInterfaces = %d, want 1", len(selected))
	}
	sources := msearchProbeSources(selected[0])
	if len(sources) != maxMSearchProbeSourcesPerInterface {
		t.Fatalf("len(msearchProbeSources) = %d, want cap %d", len(sources), maxMSearchProbeSourcesPerInterface)
	}
	if sources[0] != [4]byte{192, 168, 10, 1} {
		t.Fatalf("sources[0] = %v, want preferred primary 192.168.10.1", sources[0])
	}
	hasSecondary, hasAutoIP := false, false
	seen := make(map[[4]byte]bool)
	for _, s := range sources {
		if seen[s] {
			t.Fatalf("duplicate probe source %v", s)
		}
		seen[s] = true
		if s == [4]byte{10, 20, 30, 5} {
			hasSecondary = true
		}
		if s == [4]byte{169, 254, 10, 5} {
			hasAutoIP = true
		}
		if s == [4]byte{169, 254, 169, 254} || s == [4]byte{127, 0, 0, 1} {
			t.Fatalf("unusable address %v included in probe sources", s)
		}
	}
	if !hasSecondary || !hasAutoIP {
		t.Fatalf("distinct subnets crowded out by primary aliases: secondary=%v autoIP=%v sources=%v", hasSecondary, hasAutoIP, sources)
	}
}
