package dlna

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestRound60SSDPNotifyLANPeerValidation covers the peer/LOCATION checks the
// multicast announcement listener applies before trusting an ssdp:alive
// packet: only the announcing peer's own LAN address is allowed, so a spoofed
// packet cannot point discovery at another private host.
func TestRound60SSDPNotifyLANPeerValidation(t *testing.T) {
	lanPeer := net.IPv4(192, 168, 1, 20)
	loopback := net.IPv4(127, 0, 0, 1)
	linkLocal := net.IPv4(169, 254, 10, 2)
	cases := []struct {
		name     string
		location string
		peer     net.IP
		want     bool
	}{
		{"peer advertises itself", "http://192.168.1.20:1234/desc.xml", lanPeer, true},
		{"peer advertises itself via IPv4-in-IPv6", "http://[::ffff:192.168.1.20]:1234/desc.xml", lanPeer, true},
		{"peer advertises another LAN host", "http://10.0.0.5/desc.xml", lanPeer, false},
		{"link-local target from a different peer", "http://169.254.10.2/desc.xml", lanPeer, false},
		{"link-local peer advertises itself", "http://169.254.10.2/desc.xml", linkLocal, true},
		{"public target", "http://8.8.8.8/desc.xml", lanPeer, false},
		{"loopback target from LAN peer", "http://127.0.0.1/desc.xml", lanPeer, false},
		{"hostname target", "http://renderer.example/desc.xml", lanPeer, false},
		{"non-HTTP scheme", "ftp://192.168.1.20/desc.xml", lanPeer, false},
		{"public peer", "http://8.8.8.8/desc.xml", net.IPv4(8, 8, 8, 8), false},
		{"loopback peer and target", "http://127.0.0.1:8080/desc.xml", loopback, true},
		{"loopback peer with different loopback target", "http://127.0.0.2:8080/desc.xml", loopback, false},
		{"loopback peer with LAN target", "http://192.168.1.20/desc.xml", loopback, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isLANPeerLocation(tc.location, tc.peer); got != tc.want {
				t.Fatalf("isLANPeerLocation(%q, %s) = %t, want %t", tc.location, tc.peer, got, tc.want)
			}
		})
	}
}

// round60DescriptionServer serves one valid UPnP description.
func round60DescriptionServer(t *testing.T, udn string, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		fmt.Fprintf(w, "<root><device><UDN>%s</UDN><friendlyName>%s</friendlyName><serviceList>"+
			"<service><serviceType>%s</serviceType><controlURL>/control</controlURL></service></serviceList></device></root>",
			udn, udn, avTransportType)
	}))
	t.Cleanup(server.Close)
	return server
}

// TestRound60SSDPDiscoveryReceivesMulticastNotify proves a NOTIFY sent to the
// announcement socket (standing in for 239.255.255.250:1900) is discovered,
// while an announcement from that peer pointing off-LAN is ignored before any
// description request is made.
func TestRound60SSDPDiscoveryReceivesMulticastNotify(t *testing.T) {
	var descriptionHits atomic.Int32
	description := round60DescriptionServer(t, "uuid:round60-notify", &descriptionHits)

	announcement, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen announcement socket: %v", err)
	}
	sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		_ = announcement.Close()
		t.Fatalf("listen sender socket: %v", err)
	}
	defer sender.Close()

	good := BuildSSDPNotifyPacket(SSDPAlive, mediaRendererType,
		"uuid:round60-notify::"+mediaRendererType, description.URL+"/description.xml", "test/1.0 UPnP/1.0", 0)
	offLAN := BuildSSDPNotifyPacket(SSDPAlive, mediaRendererType,
		"uuid:round60-offlan::"+mediaRendererType, "http://8.8.8.8/description.xml", "test/1.0 UPnP/1.0", 0)
	target := announcement.LocalAddr().(*net.UDPAddr)
	for _, packet := range [][]byte{good, offLAN} {
		if _, err := sender.WriteToUDP(packet, target); err != nil {
			t.Fatalf("send NOTIFY: %v", err)
		}
	}

	discovery, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen discovery socket: %v", err)
	}
	destination := discovery.LocalAddr().String()
	t.Cleanup(func() { _ = discovery.Close() })

	restoreDiscovery := listenDiscoverySocket
	restoreAnnouncement := listenAnnouncementSocket
	t.Cleanup(func() {
		listenDiscoverySocket = restoreDiscovery
		listenAnnouncementSocket = restoreAnnouncement
	})
	listenDiscoverySocket = func() (*net.UDPConn, error) { return discovery, nil }
	listenAnnouncementSocket = func() (*net.UDPConn, error) { return announcement, nil }

	devices, err := discoverScan(t.Context(), description.Client(), 700*time.Millisecond, destination, nil, true)
	if err != nil {
		t.Fatalf("discoverScan: %v", err)
	}
	if len(devices) != 1 || devices[0].ID != "uuid:round60-notify" {
		t.Fatalf("devices = %+v, want only the announcing LAN renderer", devices)
	}
	if devices[0].AVTransportURL != description.URL+"/control" {
		t.Fatalf("AVTransportURL = %q, want %q", devices[0].AVTransportURL, description.URL+"/control")
	}
	if got := descriptionHits.Load(); got != 1 {
		t.Fatalf("description requests = %d, want 1 (the off-LAN announcement must not be fetched)", got)
	}
}

// TestRound60SSDPDiscoveryClosesAnnouncementSocketOnCancel proves the
// announcement listener is torn down as soon as the scan context finishes.
func TestRound60SSDPDiscoveryClosesAnnouncementSocketOnCancel(t *testing.T) {
	announcement, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen announcement socket: %v", err)
	}
	discovery, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		_ = announcement.Close()
		t.Fatalf("listen discovery socket: %v", err)
	}
	destination := discovery.LocalAddr().String()
	t.Cleanup(func() { _ = discovery.Close() })

	restoreDiscovery := listenDiscoverySocket
	restoreAnnouncement := listenAnnouncementSocket
	t.Cleanup(func() {
		listenDiscoverySocket = restoreDiscovery
		listenAnnouncementSocket = restoreAnnouncement
	})
	listenDiscoverySocket = func() (*net.UDPConn, error) { return discovery, nil }
	listenAnnouncementSocket = func() (*net.UDPConn, error) { return announcement, nil }

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, scanErr := discoverScan(ctx, nil, 5*time.Second, destination, nil, true)
		done <- scanErr
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("discoverScan after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("discoverScan did not return after cancellation")
	}
	if err := announcement.SetReadDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("announcement socket still open after cancellation: %v", err)
	}
}

// TestRound60SSDPNotifyRedirectStaysOnLAN proves description redirects are
// pinned to the announcing peer's own address: redirects that keep naming the
// peer are followed, off-LAN ones are rejected before the request leaves the
// host, and another private LAN address is rejected as well.
func TestRound60SSDPNotifyRedirectStaysOnLAN(t *testing.T) {
	loopback := net.IPv4(127, 0, 0, 1)
	description := round60DescriptionServer(t, "uuid:round60-redirect", nil)

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, description.URL+"/description.xml", http.StatusFound)
	}))
	t.Cleanup(redirect.Close)

	device, err := fetchDescriptionForPeer(t.Context(), redirect.Client(), redirect.URL, loopback)
	if err != nil {
		t.Fatalf("same-LAN redirect: %v", err)
	}
	if device.ID != "uuid:round60-redirect" {
		t.Fatalf("redirected device ID = %q", device.ID)
	}

	offLAN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://8.8.8.8/description.xml", http.StatusFound)
	}))
	t.Cleanup(offLAN.Close)
	if _, err := fetchDescriptionForPeer(t.Context(), offLAN.Client(), offLAN.URL, loopback); err == nil ||
		!strings.Contains(err.Error(), "left the LAN") {
		t.Fatalf("off-LAN redirect error = %v, want a left-the-LAN rejection", err)
	}

	// A LAN peer may not steer discovery into this host's loopback either; the
	// rejection happens before any request is made.
	var hits atomic.Int32
	local := round60DescriptionServer(t, "uuid:round60-local", &hits)
	if _, err := fetchDescriptionForPeer(t.Context(), local.Client(), local.URL,
		net.IPv4(192, 168, 1, 20)); err == nil {
		t.Fatal("loopback LOCATION from a LAN peer was accepted")
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("loopback LOCATION from a LAN peer was fetched %d times", got)
	}
}
