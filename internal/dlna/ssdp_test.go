package dlna

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// isolateAnnouncementHooks restores both announcement seams after a test.
func isolateAnnouncementHooks(t *testing.T) {
	t.Helper()
	originalSocket, originalPerInterface := listenAnnouncementSocket, listenAnnouncementSocketForInterface
	t.Cleanup(func() {
		listenAnnouncementSocket, listenAnnouncementSocketForInterface = originalSocket, originalPerInterface
	})
}

// announcementFixture is one loopback listener standing in for the SSDP group,
// plus a sender socket that speaks as that listener's peer.
type announcementFixture struct {
	conn   *net.UDPConn
	sender *net.UDPConn
}

func newAnnouncementFixture(t *testing.T) *announcementFixture {
	t.Helper()
	listen := func() *net.UDPConn {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatalf("listen loopback udp socket: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	return &announcementFixture{conn: listen(), sender: listen()}
}

// announce sends one ssdp:alive NOTIFY for location to the fixture listener.
func (f *announcementFixture) announce(t *testing.T, location string) {
	t.Helper()
	packet := BuildSSDPNotifyPacket(SSDPAlive, mediaRendererType,
		"uuid:ssdp-wave2::"+mediaRendererType, location, "test/1.0 UPnP/1.0", 0)
	if _, err := f.sender.WriteToUDP(packet, f.conn.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatalf("send NOTIFY: %v", err)
	}
}

// TestSSDPAnnouncementsJoinEveryInterface proves the production announcement
// path joins the SSDP group on each LAN interface rather than only the one the
// default route picks, and that an announcement arriving on a secondary NIC is
// still discovered even when the primary interface cannot be joined.
func TestSSDPAnnouncementsJoinEveryInterface(t *testing.T) {
	var descriptionHits atomic.Int32
	description := round60DescriptionServer(t, "uuid:ssdp-wave2", &descriptionHits)

	secondary := newAnnouncementFixture(t)
	isolateAnnouncementHooks(t)
	if listenAnnouncementSocket != nil {
		t.Fatal("the default path must leave the single-socket override unset")
	}
	primaryIface := net.Interface{Index: 1, Name: "primary0", Flags: net.FlagUp | net.FlagMulticast}
	secondaryIface := net.Interface{Index: 2, Name: "secondary0", Flags: net.FlagUp | net.FlagMulticast}
	var mu sync.Mutex
	joined := make(map[string]int)
	listenAnnouncementSocketForInterface = func(iface *net.Interface) (*net.UDPConn, error) {
		if iface == nil {
			t.Errorf("fell back to the kernel-chosen interface instead of joining a named one")
			return nil, errors.New("no interface")
		}
		mu.Lock()
		joined[iface.Name]++
		mu.Unlock()
		switch iface.Name {
		case primaryIface.Name:
			return nil, errors.New("primary interface has no multicast route")
		case secondaryIface.Name:
			return secondary.conn, nil
		default:
			return nil, errors.New("unexpected interface")
		}
	}

	interfaces := []ssdpInterface{
		{device: primaryIface, ip: [4]byte{192, 168, 1, 10}},
		{device: secondaryIface, ip: [4]byte{192, 168, 1, 11}},
	}
	// The announcement names the loopback peer that actually sent it, so peer
	// pinning accepts it the same way it accepts a real renderer's NOTIFY.
	secondary.announce(t, description.URL+"/description.xml")

	discovery, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen discovery socket: %v", err)
	}
	t.Cleanup(func() { _ = discovery.Close() })
	originalDiscovery := listenDiscoverySocket
	t.Cleanup(func() { listenDiscoverySocket = originalDiscovery })
	listenDiscoverySocket = func() (*net.UDPConn, error) { return discovery, nil }

	devices, err := discoverScan(t.Context(), description.Client(), 2*time.Second, discovery.LocalAddr().String(), interfaces, true)
	if err != nil {
		t.Fatalf("discoverScan: %v", err)
	}
	if len(devices) != 1 || devices[0].ID != "uuid:ssdp-wave2" {
		t.Fatalf("devices = %+v, want the renderer announcing on the secondary interface", devices)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, name := range []string{primaryIface.Name, secondaryIface.Name} {
		if joined[name] != 1 {
			t.Fatalf("interface %q joined %d times, want exactly 1 (all joins: %v)", name, joined[name], joined)
		}
	}
}

// TestSSDPAnnouncementsFallBackToKernelInterface proves the announcement path
// falls back to the kernel-chosen interface when nothing is known about the
// LAN, and when every per-interface join fails.
func TestSSDPAnnouncementsFallBackToKernelInterface(t *testing.T) {
	for _, tc := range []struct {
		name       string
		interfaces []ssdpInterface
		joinErr    bool
	}{
		{name: "no interfaces"},
		{
			name:       "every join fails",
			interfaces: []ssdpInterface{{device: net.Interface{Index: 3, Name: "wlan0", Flags: net.FlagUp | net.FlagMulticast}, ip: [4]byte{192, 168, 1, 10}}},
			joinErr:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fallback := newAnnouncementFixture(t)
			isolateAnnouncementHooks(t)
			var fallbacks atomic.Int32
			listenAnnouncementSocket = nil
			listenAnnouncementSocketForInterface = func(iface *net.Interface) (*net.UDPConn, error) {
				if iface != nil {
					if !tc.joinErr {
						t.Errorf("joined %q instead of falling back", iface.Name)
					}
					return nil, errors.New("cannot join")
				}
				fallbacks.Add(1)
				return fallback.conn, nil
			}

			conns := listenAnnouncementSockets(tc.interfaces)
			if len(conns) != 1 || conns[0] != fallback.conn {
				t.Fatalf("sockets = %v, want exactly the fallback listener", conns)
			}
			if got := fallbacks.Load(); got != 1 {
				t.Fatalf("fallback joins = %d, want 1", got)
			}
		})
	}
}

// TestSSDPAnnouncementSocketsHonorTestHook proves a test that replaces
// listenAnnouncementSocket still receives exactly that socket and no
// per-interface listener is opened behind its back.
func TestSSDPAnnouncementSocketsHonorTestHook(t *testing.T) {
	fixture := newAnnouncementFixture(t)
	isolateAnnouncementHooks(t)
	previous := listenAnnouncementSocket
	listenAnnouncementSocket = func() (*net.UDPConn, error) { return fixture.conn, nil }
	listenAnnouncementSocketForInterface = func(iface *net.Interface) (*net.UDPConn, error) {
		t.Errorf("per-interface join attempted while the test hook was installed (iface %v)", iface)
		return nil, errors.New("not expected")
	}

	conns := listenAnnouncementSockets([]ssdpInterface{{device: net.Interface{Index: 9, Name: "en9", Flags: net.FlagUp | net.FlagMulticast}, ip: [4]byte{192, 168, 1, 30}}})
	if len(conns) != 1 || conns[0] != fixture.conn {
		t.Fatalf("sockets = %v, want only the hook's socket", conns)
	}

	// A failing hook yields no listeners instead of falling back.
	listenAnnouncementSocket = func() (*net.UDPConn, error) { return nil, errors.New("bind failed") }
	if conns := listenAnnouncementSockets(nil); len(conns) != 0 {
		t.Fatalf("sockets = %v, want none when the hook fails", conns)
	}

	listenAnnouncementSocket = previous
	listenAnnouncementSocketForInterface = func(iface *net.Interface) (*net.UDPConn, error) {
		if iface == nil || iface.Name != "en9" {
			t.Fatalf("restoring the legacy hook joined %v, want en9", iface)
		}
		return fixture.conn, nil
	}
	if conns := listenAnnouncementSockets([]ssdpInterface{{device: net.Interface{Name: "en9"}}}); len(conns) != 1 || conns[0] != fixture.conn {
		t.Fatalf("restoring the legacy hook yielded %v, want the per-interface socket", conns)
	}
}

// TestSSDPAnnouncementsCloseEverySocket proves every per-interface socket is
// closed by its reader once the scan ends, so a per-interface join cannot leak
// a listener on port 1900.
func TestSSDPAnnouncementsCloseEverySocket(t *testing.T) {
	fixtures := []*announcementFixture{newAnnouncementFixture(t), newAnnouncementFixture(t), newAnnouncementFixture(t)}
	isolateAnnouncementHooks(t)
	listenAnnouncementSocket = nil
	joined := make(chan struct{})
	next := 0
	listenAnnouncementSocketForInterface = func(iface *net.Interface) (*net.UDPConn, error) {
		if iface == nil {
			return nil, errors.New("unexpected fallback")
		}
		conn := fixtures[next].conn
		next++
		if next == len(fixtures) {
			close(joined)
		}
		return conn, nil
	}

	discovery, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen discovery socket: %v", err)
	}
	t.Cleanup(func() { _ = discovery.Close() })
	originalDiscovery := listenDiscoverySocket
	t.Cleanup(func() { listenDiscoverySocket = originalDiscovery })
	listenDiscoverySocket = func() (*net.UDPConn, error) { return discovery, nil }

	interfaces := []ssdpInterface{
		{device: net.Interface{Index: 1, Name: "a0", Flags: net.FlagUp | net.FlagMulticast}, ip: [4]byte{192, 168, 1, 1}},
		{device: net.Interface{Index: 2, Name: "b0", Flags: net.FlagUp | net.FlagMulticast}, ip: [4]byte{192, 168, 1, 2}},
		{device: net.Interface{Index: 3, Name: "c0", Flags: net.FlagUp | net.FlagMulticast}, ip: [4]byte{192, 168, 1, 3}},
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var scanErr error
	go func() {
		defer close(done)
		_, scanErr = discoverScan(ctx, nil, 5*time.Second, discovery.LocalAddr().String(), interfaces, true)
	}()
	defer func() { cancel(); <-done }()
	receive(t, joined)
	cancel()
	receive(t, done)
	if !errors.Is(scanErr, context.Canceled) {
		t.Fatalf("discoverScan = %v, want context.Canceled", scanErr)
	}
	for i, fixture := range fixtures {
		if err := fixture.conn.SetReadDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("announcement socket %d still open after cancellation: %v", i, err)
		}
	}
}

// TestSSDPAnnouncementSocketsRejectsNilInterfaceHooks keeps the fallback free of
// nil-pointer surprises from a hook that returns (nil, nil).
func TestSSDPAnnouncementSocketsRejectsNilInterfaceHooks(t *testing.T) {
	isolateAnnouncementHooks(t)
	listenAnnouncementSocket = nil
	calls := 0
	listenAnnouncementSocketForInterface = func(iface *net.Interface) (*net.UDPConn, error) {
		calls++
		return nil, nil
	}
	if conns := listenAnnouncementSockets([]ssdpInterface{
		{device: net.Interface{Index: 1, Name: "a0", Flags: net.FlagUp | net.FlagMulticast}},
	}); len(conns) != 0 {
		t.Fatalf("sockets = %v, want none", conns)
	}
	// Once per interface, then once for the kernel-chosen fallback.
	if calls != 2 {
		t.Fatalf("interface joins = %d, want 2", calls)
	}
}

func TestSSDPAnnouncementsCloseSocketsWhenCancelledDuringJoins(t *testing.T) {
	discovery := newAnnouncementFixture(t).conn
	fixtures := []*announcementFixture{newAnnouncementFixture(t), newAnnouncementFixture(t), newAnnouncementFixture(t)}
	isolateAnnouncementHooks(t)
	originalDiscovery := listenDiscoverySocket
	t.Cleanup(func() { listenDiscoverySocket = originalDiscovery })
	listenDiscoverySocket = func() (*net.UDPConn, error) { return discovery, nil }

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	interfaces := []ssdpInterface{
		{device: net.Interface{Index: 1}},
		{device: net.Interface{Index: 2}},
		{device: net.Interface{Index: 3}},
	}
	listenAnnouncementSocketForInterface = func(iface *net.Interface) (*net.UDPConn, error) {
		if iface == nil {
			t.Fatal("unexpected default-interface join after a successful join")
		}
		conn := fixtures[iface.Index-1].conn
		if iface.Index == 1 {
			return conn, nil
		}
		if iface.Index == len(interfaces) {
			cancel()
		}
		return conn, errors.New("join failed after opening socket")
	}

	if _, err := discoverScan(ctx, nil, 5*time.Second, discovery.LocalAddr().String(), interfaces, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("discoverScan = %v, want context.Canceled", err)
	}
	for i, fixture := range fixtures {
		if err := fixture.conn.SetReadDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
			t.Errorf("announcement socket %d still open after cancellation: %v", i, err)
		}
	}
}

func TestDeviceCacheRefreshDoesNotReviveStaleDescription(t *testing.T) {
	device := Device{ID: "uuid:player", Location: "http://192.168.1.3/desc", AVTransportURL: "http://192.168.1.3/control"}
	for _, tc := range []struct {
		name, oldLocation, location string
		elapsed                     time.Duration
		wantControl                 string
	}{
		{"refresh", device.Location, device.Location, time.Second, device.AVTransportURL},
		{"first location", "", device.Location, time.Second, device.AVTransportURL},
		{"relocated", device.Location, "http://192.168.1.8/desc", time.Second, ""},
		{"expired", device.Location, device.Location, defaultSSDPMaxAge, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := NewDeviceCache()
			now := time.Now()
			cache.nowFn = func() time.Time { return now }
			previous := device
			previous.Location = tc.oldLocation
			cache.Put(previous)
			now = now.Add(tc.elapsed)
			cache.ApplyAnnouncement(SSDPAnnouncement{Kind: SSDPAlive, UDN: device.ID, Location: tc.location})
			got, ok := cache.Lookup(device.ID)
			if !ok || got.Location != tc.location || got.AVTransportURL != tc.wantControl {
				t.Fatalf("refreshed entry = %+v, present %v", got, ok)
			}
		})
	}
}

func TestReceiverNotifyAddrUsesConfiguredMulticast(t *testing.T) {
	if got := receiverNotifyAddr(""); got != ssdpGroup {
		t.Fatalf("default notify address = %q, want %q", got, ssdpGroup)
	}
	if got := receiverNotifyAddr("127.0.0.1:0"); got != ssdpGroup {
		t.Fatalf("unicast SSDPAddr changed the notify address to %q", got)
	}
	const configured = "239.255.255.250:1901"
	if got := receiverNotifyAddr(configured); got != configured {
		t.Fatalf("configured notify address = %q, want %q", got, configured)
	}

	run := &receiverRun{
		httpAddr:   &net.TCPAddr{IP: net.IPv4zero, Port: 8080},
		udn:        "uuid:receiver",
		notifyAddr: configured,
	}
	for _, packet := range run.notifyPackets(net.IPv4(127, 0, 0, 1), false) {
		if !strings.Contains(string(packet), "HOST: "+configured+"\r\n") {
			t.Fatalf("NOTIFY packet does not address the configured group: %s", packet)
		}
	}
}

type fakeUDPMsgReader struct {
	n, oobn, flags int
	from           *net.UDPAddr
	err            error
}

func (f fakeUDPMsgReader) ReadMsgUDP([]byte, []byte) (int, int, int, *net.UDPAddr, error) {
	return f.n, f.oobn, f.flags, f.from, f.err
}

func (f fakeUDPMsgReader) SetReadDeadline(time.Time) error { return nil }
func (f fakeUDPMsgReader) Close() error                    { return nil }

func TestWinPktInfoReaderDiscardsTruncatedControlDatagram(t *testing.T) {
	from := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 9), Port: 1900}
	reader := &winPktInfoDatagramReader{
		conn:    fakeUDPMsgReader{n: 32, flags: winsockMsgCTrunc, from: from, err: errors.New("WSAEMSGSIZE")},
		ptrSize: 8,
	}
	_, _, addr, err := reader.ReadFrom(make([]byte, 64))
	if !errors.Is(err, errDatagramTruncated) {
		t.Fatalf("ReadFrom error = %v, want errDatagramTruncated", err)
	}
	if addr == nil || addr.String() != from.String() {
		t.Fatalf("truncated datagram lost its source address: %v", addr)
	}
}

// TestReceiverDisabledSSDPDoesNotResolveNotifyAddr is the P3-3 regression: a
// hostname SSDPAddr must not be resolved during Start when announcements are
// disabled entirely.
func TestReceiverDisabledSSDPDoesNotResolveNotifyAddr(t *testing.T) {
	receiver := &Receiver{
		FriendlyName: "Test",
		ListenAddr:   "127.0.0.1:0",
		DisableSSDP:  true,
		SSDPAddr:     "announce.invalid:1900",
	}
	if _, err := receiver.Start(t.Context()); err != nil {
		t.Fatalf("Receiver.Start: %v", err)
	}
	t.Cleanup(func() {
		if err := receiver.Stop(); err != nil {
			t.Errorf("Receiver.Stop: %v", err)
		}
	})
	receiver.mu.Lock()
	run := receiver.run
	receiver.mu.Unlock()
	if run == nil {
		t.Fatal("receiver did not keep its run")
	}
	if run.notifyAddr != "" || run.notifyDone != nil {
		t.Fatalf("disabled SSDP started announcements: addr=%q done=%v", run.notifyAddr, run.notifyDone != nil)
	}
}
