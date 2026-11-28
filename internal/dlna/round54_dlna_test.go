package dlna

import (
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
)

func TestRound54SelectSSDPInterfacesFiltersLinkLocalAndPrioritizesPrivateLAN(t *testing.T) {
	lanFlags := net.FlagUp | net.FlagMulticast | net.FlagBroadcast
	ipNet := func(s string) *net.IPNet {
		return &net.IPNet{IP: net.ParseIP(s), Mask: net.CIDRMask(24, 32)}
	}

	candidates := []ssdpInterfaceCandidate{
		{
			device: net.Interface{Name: "awdl0", Flags: lanFlags},
			addrs:  []net.Addr{ipNet("169.254.42.10")},
		},
		{
			device: net.Interface{Name: "llw0", Flags: lanFlags},
			addrs:  []net.Addr{ipNet("169.254.99.1"), ipNet("fe80::1")},
		},
		{
			device: net.Interface{Name: "loopfake", Flags: lanFlags},
			addrs:  []net.Addr{ipNet("127.0.0.1")},
		},
		{
			device: net.Interface{Name: "unspec", Flags: lanFlags},
			addrs:  []net.Addr{ipNet("0.0.0.0")},
		},
		{
			device: net.Interface{Name: "wan0", Flags: lanFlags},
			addrs:  []net.Addr{ipNet("203.0.113.15")},
		},
		{
			device: net.Interface{Name: "cgnat0", Flags: lanFlags},
			addrs:  []net.Addr{ipNet("100.64.0.8")},
		},
		{
			device: net.Interface{Name: "en0", Flags: lanFlags},
			addrs:  []net.Addr{ipNet("169.254.1.2"), ipNet("198.51.100.5"), ipNet("192.168.1.20")},
		},
		{
			device: net.Interface{Name: "en1", Flags: lanFlags},
			addrs:  []net.Addr{ipNet("10.0.0.12")},
		},
		{
			device: net.Interface{Name: "en2", Flags: lanFlags},
			addrs:  []net.Addr{ipNet("172.16.4.9")},
		},
		{
			device: net.Interface{Name: "down0", Flags: net.FlagMulticast},
			addrs:  []net.Addr{ipNet("192.168.99.1")},
		},
		{
			device: net.Interface{Name: "utun0", Flags: lanFlags | net.FlagPointToPoint},
			addrs:  []net.Addr{ipNet("10.8.0.2")},
		},
	}

	got := selectSSDPInterfaces(candidates)
	want := []struct {
		name string
		ip   string
	}{
		{"en0", "192.168.1.20"},
		{"en1", "10.0.0.12"},
		{"en2", "172.16.4.9"},
		{"wan0", "203.0.113.15"},
		{"cgnat0", "100.64.0.8"},
	}
	if len(got) != len(want) {
		t.Fatalf("selectSSDPInterfaces returned %d interfaces (%+v), want %d", len(got), got, len(want))
	}
	for i, w := range want {
		gotIP := net.IP(got[i].ip[:]).String()
		if got[i].device.Name != w.name || gotIP != w.ip {
			t.Fatalf("index %d: got (%s, %s), want (%s, %s)", i, got[i].device.Name, gotIP, w.name, w.ip)
		}
	}
}

func TestRound54ReceiverPauseStateTransitions(t *testing.T) {
	ctx := t.Context()
	var (
		mu      sync.Mutex
		actions []string
	)
	receiver := &Receiver{
		ListenAddr:  "127.0.0.1:0",
		DisableSSDP: true,
		OnReceive: func(media ReceivedMedia) {
			mu.Lock()
			actions = append(actions, media.Action)
			mu.Unlock()
		},
	}
	addr, err := receiver.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = receiver.Stop() })

	endpoint := "http://" + addr + "/AVTransport/control"
	client := NewClient(nil)

	assertState := func(want string) {
		t.Helper()
		info, err := client.call(ctx, endpoint, avTransportType, "GetTransportInfo", instanceZero)
		if err != nil || !strings.Contains(info, soapArgument("CurrentTransportState", want)) {
			t.Fatalf("GetTransportInfo = %q, err=%v; want %s", info, err, want)
		}
	}
	assertFault701 := func(err error, stage string) {
		t.Helper()
		var fault *SOAPFault
		if !errors.As(err, &fault) || fault.Code != 701 {
			t.Fatalf("%s: got error %v, want SOAP fault 701", stage, err)
		}
	}
	actionCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(actions)
	}

	// 1. Pause in NO_MEDIA_PRESENT fails with 701 and does not fire OnReceive.
	assertState("NO_MEDIA_PRESENT")
	assertFault701(client.Pause(ctx, endpoint), "Pause in NO_MEDIA_PRESENT")
	assertState("NO_MEDIA_PRESENT")
	if n := actionCount(); n != 0 {
		t.Fatalf("OnReceive fired %d times after rejected Pause in NO_MEDIA_PRESENT", n)
	}

	// 2. Pause in STOPPED (after SetAVTransportURI) fails with 701, preserves STOPPED, and does not fire OnReceive.
	if err := client.SetAVTransportURI(ctx, endpoint, "http://127.0.0.1/demo.mp4", "demo"); err != nil {
		t.Fatal(err)
	}
	assertState("STOPPED")
	before := actionCount()
	assertFault701(client.Pause(ctx, endpoint), "Pause in STOPPED after SetAVTransportURI")
	assertState("STOPPED")
	if n := actionCount(); n != before {
		t.Fatalf("OnReceive fired after rejected Pause in STOPPED: got %d, want %d", n, before)
	}

	// 3. Play -> Pause transitions PLAYING to PAUSED_PLAYBACK, and idempotent Pause succeeds.
	if err := client.Play(ctx, endpoint); err != nil {
		t.Fatal(err)
	}
	assertState("PLAYING")
	if err := client.Pause(ctx, endpoint); err != nil {
		t.Fatalf("Pause from PLAYING failed: %v", err)
	}
	assertState("PAUSED_PLAYBACK")
	if err := client.Pause(ctx, endpoint); err != nil {
		t.Fatalf("idempotent Pause from PAUSED_PLAYBACK failed: %v", err)
	}
	assertState("PAUSED_PLAYBACK")

	// 4. Stop -> Pause fails with 701, preserves STOPPED, and does not fire OnReceive.
	if err := client.Stop(ctx, endpoint); err != nil {
		t.Fatal(err)
	}
	assertState("STOPPED")
	before = actionCount()
	assertFault701(client.Pause(ctx, endpoint), "Pause in STOPPED after Stop")
	assertState("STOPPED")
	if n := actionCount(); n != before {
		t.Fatalf("OnReceive fired after rejected Pause following Stop: got %d, want %d", n, before)
	}

	mu.Lock()
	gotActions := append([]string(nil), actions...)
	mu.Unlock()
	wantActions := []string{"SetAVTransportURI", "Play", "Pause", "Pause", "Stop"}
	if len(gotActions) != len(wantActions) {
		t.Fatalf("OnReceive actions = %v, want %v", gotActions, wantActions)
	}
	for i := range wantActions {
		if gotActions[i] != wantActions[i] {
			t.Fatalf("OnReceive actions = %v, want %v", gotActions, wantActions)
		}
	}
}
