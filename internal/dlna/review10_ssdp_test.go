package dlna

// Review #10 regression coverage (findings 1-2):
//  1. Every multicast M-SEARCH probe source binds its own receive-enabled
//     source-IP socket instead of relying on IP_MULTICAST_IF on a wildcard
//     socket, and replies are read from all probe sockets.
//  2. FreeBSD scoped dials fail closed unless a FIB routes the destination out
//     the requested interface, and SO_SETFIB + source bind are applied when it
//     does.

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestReview10MSearchProbesFromBoundSourceSocket covers finding 1 end to end:
// a multicast scan must send M-SEARCH from a dedicated socket bound to the
// probe source address, not from the shared wildcard discovery socket. A
// loopback renderer reads the M-SEARCH, records the source port, replies to it,
// and the scan must still discover the renderer from that probe socket.
func TestReview10MSearchProbesFromBoundSourceSocket(t *testing.T) {
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("cannot list interfaces: %v", err)
	}
	var interfaces []ssdpInterface
	for _, iface := range ifaces {
		const flags = net.FlagUp | net.FlagLoopback | net.FlagMulticast
		if iface.Flags&flags == flags {
			interfaces = append(interfaces, ssdpInterface{
				device: iface,
				ip:     [4]byte{127, 0, 0, 1},
				locals: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/8")},
			})
			break
		}
	}
	if len(interfaces) == 0 {
		t.Skip("no multicast-capable loopback")
	}
	sockets, err := listenSSDP("239.255.255.250:0", interfaces)
	if err != nil {
		t.Skipf("cannot join multicast on loopback: %v", err)
	}
	socket := sockets[0]
	defer socket.conn.Close()
	group := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: socket.conn.LocalAddr().(*net.UDPAddr).Port}
	requireMulticastLoopback(t, socket.conn, &interfaces[0].device, group)

	descServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = io.WriteString(w, round61DescriptionXML("uuid:review10-bound-source"))
	}))
	defer descServer.Close()

	discovery, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen discovery socket: %v", err)
	}
	originalDiscovery := listenDiscoverySocket
	t.Cleanup(func() { listenDiscoverySocket = originalDiscovery })
	listenDiscoverySocket = func() (*net.UDPConn, error) { return discovery, nil }
	wildcardPort := discovery.LocalAddr().(*net.UDPAddr).Port

	sourcePort := make(chan int, 1)
	responderErr := make(chan error, 1)
	go func() {
		_ = socket.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buffer := make([]byte, 4096)
		_, from, err := socket.conn.ReadFromUDP(buffer)
		if err != nil {
			responderErr <- err
			return
		}
		sourcePort <- from.Port
		reply := fmt.Sprintf("HTTP/1.1 200 OK\r\nST: %s\r\nUSN: uuid:review10-bound-source::%s\r\nLOCATION: %s/description.xml\r\n\r\n",
			mediaRendererType, mediaRendererType, descServer.URL)
		_, err = socket.conn.WriteToUDP([]byte(reply), from)
		responderErr <- err
	}()

	devices, err := discoverAt(t.Context(), nil, 2*time.Second, group.String(), interfaces)
	if err != nil {
		t.Fatalf("discoverAt: %v", err)
	}
	if err := <-responderErr; err != nil {
		t.Fatalf("loopback responder: %v", err)
	}
	if got := <-sourcePort; got == wildcardPort {
		t.Fatalf("M-SEARCH source port = wildcard discovery socket port %d; want a dedicated source-bound socket", got)
	}
	if len(devices) != 1 || devices[0].ID != "uuid:review10-bound-source" {
		t.Fatalf("discovered devices = %+v, want uuid:review10-bound-source", devices)
	}
}

// TestReview10MSearchBindsEveryProbeSourceAndReadsReplies covers finding 1 at
// the socket-seam level: every distinct probe source of every selected
// interface gets its own bound socket, replies written to each of those sockets
// are discovered, and every probe socket is closed when the scan returns.
func TestReview10MSearchBindsEveryProbeSourceAndReadsReplies(t *testing.T) {
	descServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = io.WriteString(w, round61DescriptionXML("uuid:"+req.URL.Query().Get("udn")))
	}))
	defer descServer.Close()

	interfaces := []ssdpInterface{
		{
			device: net.Interface{Index: 1, Name: "lo0"},
			ip:     [4]byte{127, 0, 0, 1},
		},
		{
			device: net.Interface{Index: 2, Name: "lan0"},
			ip:     [4]byte{192, 168, 1, 10},
			locals: []netip.Prefix{
				netip.MustParsePrefix("192.168.1.10/24"),
				netip.MustParsePrefix("169.254.20.10/16"),
			},
		},
	}
	wantSources := [][4]byte{
		{127, 0, 0, 1},
		{192, 168, 1, 10},
		{169, 254, 20, 10},
	}

	var (
		mu      sync.Mutex
		sources [][4]byte
		opened  []*net.UDPConn
		counter atomic.Int32
	)
	originalProbe := listenMSearchProbeSocket
	t.Cleanup(func() { listenMSearchProbeSocket = originalProbe })
	listenMSearchProbeSocket = func(source [4]byte) (*net.UDPConn, error) {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		// The fake sources are not local addresses on this host, so every fake
		// socket egresses loopback for its (unused) multicast transmit.
		if err := configureMulticast(conn, [4]byte{127, 0, 0, 1}); err != nil {
			_ = conn.Close()
			return nil, err
		}
		mu.Lock()
		sources = append(sources, source)
		opened = append(opened, conn)
		mu.Unlock()

		// Generate one distinct reply for this probe socket. The reply is sent
		// from a separate loopback socket to the probe socket's exact bound
		// address, so discovery only sees it while reading that probe's socket.
		udn := fmt.Sprintf("review10-probe-%d", counter.Add(1))
		go func() {
			time.Sleep(30 * time.Millisecond)
			responder, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return
			}
			defer responder.Close()
			reply := fmt.Sprintf("HTTP/1.1 200 OK\r\nST: %s\r\nUSN: uuid:%s::%s\r\nLOCATION: %s/description.xml?udn=%s\r\n\r\n",
				mediaRendererType, udn, mediaRendererType, descServer.URL, udn)
			_, _ = responder.WriteToUDP([]byte(reply), conn.LocalAddr().(*net.UDPAddr))
		}()
		return conn, nil
	}

	devices, err := discoverAt(t.Context(), nil, 1200*time.Millisecond, "239.255.255.250:1900", interfaces)
	if err != nil {
		t.Fatalf("discoverAt: %v", err)
	}

	mu.Lock()
	gotSources := append([][4]byte(nil), sources...)
	gotOpened := append([]*net.UDPConn(nil), opened...)
	mu.Unlock()
	if len(gotSources) != len(wantSources) {
		t.Fatalf("probe sources = %v, want %v", gotSources, wantSources)
	}
	for i := range wantSources {
		if gotSources[i] != wantSources[i] {
			t.Fatalf("probe sources = %v, want %v", gotSources, wantSources)
		}
	}
	if len(gotOpened) != len(wantSources) {
		t.Fatalf("opened probe sockets = %d, want %d", len(gotOpened), len(wantSources))
	}
	for i, conn := range gotOpened {
		if err := conn.SetReadDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("probe socket %d still open after discoverAt returned: %v", i, err)
		}
	}

	// Two replies (ports) reach two distinct probe sockets and must both be
	// discovered; a reader attached to only one socket would lose the other.
	if len(devices) < 2 {
		t.Fatalf("discovered devices = %+v, want replies from multiple probe sockets", devices)
	}
	seen := map[string]bool{}
	for _, device := range devices {
		seen[device.ID] = true
	}
	found := 0
	for id := range seen {
		if len(id) > len("uuid:review10-probe-") && id[:len("uuid:review10-probe-")] == "uuid:review10-probe-" {
			found++
		}
	}
	if found < 2 {
		t.Fatalf("discovered probe replies = %v, want at least two distinct probe sockets", seen)
	}
}
