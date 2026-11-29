package dlna

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// round59NotifyEvent is one captured NOTIFY broadcast.
type round59NotifyEvent struct {
	byebye  bool
	packets [][]byte
}

// TestRound59ParseSSDPNotifyAndDeviceCache covers APTV Ch. 9.1.1: multicast
// NOTIFY ssdp:alive adds/refreshes a device and ssdp:byebye removes it by
// USN/UDN, alongside the existing M-SEARCH response parsing.
func TestRound59ParseSSDPNotifyAndDeviceCache(t *testing.T) {
	const udn = "uuid:11111111-2222-3333-4444-555555555555"
	alive := BuildSSDPNotifyPacket(SSDPAlive, mediaRendererType, udn+"::"+mediaRendererType,
		"http://192.168.1.20:8080/description.xml", "UPnP/1.0 kankan/1.0", 0)

	announcement, ok := ParseSSDPNotify(alive)
	if !ok {
		t.Fatalf("ParseSSDPNotify(alive) failed:\n%s", alive)
	}
	if announcement.Kind != SSDPAlive || announcement.NT != mediaRendererType {
		t.Fatalf("alive kind/NT = %v/%q", announcement.Kind, announcement.NT)
	}
	if announcement.UDN != udn {
		t.Fatalf("alive UDN = %q, want %q", announcement.UDN, udn)
	}
	if announcement.Location != "http://192.168.1.20:8080/description.xml" {
		t.Fatalf("alive location = %q", announcement.Location)
	}
	if announcement.MaxAge != defaultSSDPMaxAge {
		t.Fatalf("alive max-age = %s, want %s", announcement.MaxAge, defaultSSDPMaxAge)
	}
	if got := UDNFromUSN(udn + "::upnp:rootdevice"); got != udn {
		t.Fatalf("UDNFromUSN = %q, want %q", got, udn)
	}
	if got := UDNFromUSN("urn:schemas-upnp-org:service:AVTransport:1"); got != "" {
		t.Fatalf("UDNFromUSN(non-uuid) = %q, want empty", got)
	}

	cache := NewDeviceCache()
	if !cache.Apply(alive) {
		t.Fatal("DeviceCache.Apply(alive) = false")
	}
	devices := cache.Devices()
	if len(devices) != 1 || devices[0].ID != udn || devices[0].Location != "http://192.168.1.20:8080/description.xml" {
		t.Fatalf("cached devices = %+v", devices)
	}

	// A refresh with a new location updates the existing entry instead of duplicating it.
	refreshed := BuildSSDPNotifyPacket(SSDPAlive, mediaRendererType, udn+"::"+mediaRendererType,
		"http://192.168.1.21:9090/description.xml", "UPnP/1.0 kankan/1.0", 90*time.Second)
	if !cache.Apply(refreshed) {
		t.Fatal("DeviceCache.Apply(refresh) = false")
	}
	if got := cache.Len(); got != 1 {
		t.Fatalf("cache length after refresh = %d, want 1", got)
	}
	if device, ok := cache.Lookup(udn + "::upnp:rootdevice"); !ok || device.Location != "http://192.168.1.21:9090/description.xml" {
		t.Fatalf("Lookup after refresh = %+v, %v", device, ok)
	}

	// Expiry: a 90s max-age entry disappears once the clock passes it.
	now := time.Now()
	cache.nowFn = func() time.Time { return now.Add(2 * time.Minute) }
	if devices := cache.Devices(); len(devices) != 0 {
		t.Fatalf("expired devices still listed: %+v", devices)
	}

	// Re-add, then remove with a byebye that only carries the service USN.
	cache.nowFn = nil
	if !cache.Apply(alive) {
		t.Fatal("DeviceCache.Apply(alive after expiry) = false")
	}
	byebye := BuildSSDPNotifyPacket(SSDPByebye, avTransportType, udn+"::"+avTransportType, "", "", 0)
	parsed, ok := ParseSSDPNotify(byebye)
	if !ok || parsed.Kind != SSDPByebye {
		t.Fatalf("ParseSSDPNotify(byebye) = %+v, %v", parsed, ok)
	}
	if strings.Contains(string(byebye), "LOCATION:") || strings.Contains(string(byebye), "CACHE-CONTROL:") {
		t.Fatalf("byebye must not carry alive-only headers:\n%s", byebye)
	}
	if !cache.Apply(byebye) {
		t.Fatal("DeviceCache.Apply(byebye) = false")
	}
	if got := cache.Len(); got != 0 {
		t.Fatalf("cache length after byebye = %d, want 0", got)
	}

	// Non-NOTIFY packets are rejected.
	for _, packet := range []string{
		"M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nST: ssdp:all\r\n\r\n",
		"HTTP/1.1 200 OK\r\nST: upnp:rootdevice\r\nUSN: " + udn + "::upnp:rootdevice\r\n\r\n",
		"NOTIFY * HTTP/1.1\r\nNT: upnp:rootdevice\r\nNTS: ssdp:update\r\nUSN: " + udn + "\r\n\r\n",
		"NOTIFY * HTTP/1.1\r\nNT: upnp:rootdevice\r\nNTS: ssdp:alive\r\n\r\n",
	} {
		if _, ok := ParseSSDPNotify([]byte(packet)); ok {
			t.Fatalf("ParseSSDPNotify accepted unexpected packet:\n%s", packet)
		}
		if cache.Apply([]byte(packet)) {
			t.Fatalf("DeviceCache.Apply accepted unexpected packet:\n%s", packet)
		}
	}
}

// TestRound59ReceiverNotifiesAliveAndByebye covers the receiver side of APTV
// Ch. 9.1.1: an ssdp:alive burst on Start, periodic refreshes, and the matching
// ssdp:byebye burst on Stop.
func TestRound59ReceiverNotifiesAliveAndByebye(t *testing.T) {
	var mu sync.Mutex
	var events []round59NotifyEvent
	receiver := &Receiver{
		FriendlyName:   "Notify TV",
		ListenAddr:     "127.0.0.1:0",
		SSDPAddr:       "127.0.0.1:0",
		notifyInterval: 10 * time.Millisecond,
		notifySender: func(packets [][]byte, byebye bool) error {
			copied := make([][]byte, len(packets))
			for i, packet := range packets {
				copied[i] = append([]byte(nil), packet...)
			}
			mu.Lock()
			events = append(events, round59NotifyEvent{byebye: byebye, packets: copied})
			mu.Unlock()
			return nil
		},
	}
	addr, err := receiver.Start(context.Background())
	if err != nil {
		t.Fatalf("Receiver.Start: %v", err)
	}

	countAlive := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, event := range events {
			if !event.byebye {
				n++
			}
		}
		return n
	}
	deadline := time.Now().Add(3 * time.Second)
	for countAlive() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("receiver sent %d alive bursts, want at least 2", countAlive())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := receiver.Stop(); err != nil {
		t.Fatalf("Receiver.Stop: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) == 0 || !events[len(events)-1].byebye {
		t.Fatalf("last announcement is not ssdp:byebye: %+v", events)
	}
	byebyeBursts := 0
	for _, event := range events {
		if event.byebye {
			byebyeBursts++
		}
	}
	if byebyeBursts != 1 {
		t.Fatalf("byebye bursts = %d, want exactly 1", byebyeBursts)
	}

	var seen map[string]bool
	for _, event := range events {
		if len(event.packets) != 6 {
			t.Fatalf("announcement burst has %d packets, want 6 targets", len(event.packets))
		}
		if !event.byebye {
			seen = make(map[string]bool)
		}
		for _, packet := range event.packets {
			announcement, ok := ParseSSDPNotify(packet)
			if !ok {
				t.Fatalf("receiver emitted an unparseable NOTIFY:\n%s", packet)
			}
			if announcement.UDN != receiver.id {
				t.Fatalf("announcement UDN = %q, want %q", announcement.UDN, receiver.id)
			}
			if event.byebye {
				if announcement.Kind != SSDPByebye {
					t.Fatalf("Stop burst carried %v, want ssdp:byebye", announcement.Kind)
				}
				continue
			}
			if announcement.Kind != SSDPAlive {
				t.Fatalf("Start burst carried %v, want ssdp:alive", announcement.Kind)
			}
			seen[announcement.NT] = true
			wantLocation := "http://" + addr + descriptionPath
			if announcement.Location != wantLocation {
				t.Fatalf("alive LOCATION = %q, want %q", announcement.Location, wantLocation)
			}
			if announcement.MaxAge != defaultSSDPMaxAge {
				t.Fatalf("alive max-age = %s, want %s", announcement.MaxAge, defaultSSDPMaxAge)
			}
		}
	}
	for _, target := range []string{"upnp:rootdevice", receiver.id, mediaRendererType, avTransportType, renderingControlType, connectionManagerType} {
		if !seen[target] {
			t.Fatalf("alive burst missing NT %q (saw %v)", target, seen)
		}
	}
}

// TestRound59LANInterfaceAndDiscoveryState covers the "未检测到可用局域网" helper
// added for APTV Ch. 9.1.1.
func TestRound59LANInterfaceAndDiscoveryState(t *testing.T) {
	originalInterfaces := listNetworkInterfaces
	originalAddresses := interfaceAddresses
	t.Cleanup(func() {
		listNetworkInterfaces = originalInterfaces
		interfaceAddresses = originalAddresses
	})

	listNetworkInterfaces = func() ([]net.Interface, error) {
		return []net.Interface{{Index: 1, Name: "lo0", Flags: net.FlagUp | net.FlagLoopback | net.FlagMulticast}}, nil
	}
	interfaceAddresses = func(net.Interface) ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)}}, nil
	}
	if HasUsableLANInterface() {
		t.Fatal("loopback-only host reports a usable LAN interface")
	}
	if got := DiscoveryStateFor(false, 0); got != DiscoveryNoLAN {
		t.Fatalf("DiscoveryStateFor(loopback) = %q, want %q", got, DiscoveryNoLAN)
	}
	if got := (DiscoveryNoLAN).Message(); got != "未检测到可用局域网" {
		t.Fatalf("NoLAN message = %q", got)
	}

	listNetworkInterfaces = func() ([]net.Interface, error) {
		return []net.Interface{{Index: 2, Name: "en0", Flags: net.FlagUp | net.FlagMulticast}}, nil
	}
	interfaceAddresses = func(net.Interface) ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("192.168.1.10"), Mask: net.CIDRMask(24, 32)}}, nil
	}
	if !HasUsableLANInterface() {
		t.Fatal("LAN host reports no usable interface")
	}
	for _, tc := range []struct {
		scanning bool
		devices  int
		want     DiscoveryState
	}{
		{true, 0, DiscoveryScanning},
		{false, 0, DiscoveryNotFound},
		{false, 2, DiscoveryIdle},
	} {
		if got := DiscoveryStateFor(tc.scanning, tc.devices); got != tc.want {
			t.Fatalf("DiscoveryStateFor(%t, %d) = %q, want %q", tc.scanning, tc.devices, got, tc.want)
		}
	}
	if got := DiscoveryScanning.Message(); got == "" {
		t.Fatal("scanning state has no message")
	}
}
