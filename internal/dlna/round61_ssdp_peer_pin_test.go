package dlna

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// round61DescriptionXML returns a minimal renderer description.
func round61DescriptionXML(udn string) string {
	return fmt.Sprintf("<root><device><UDN>%s</UDN><friendlyName>%s</friendlyName><serviceList>"+
		"<service><serviceType>%s</serviceType><controlURL>/control</controlURL></service></serviceList></device></root>",
		udn, udn, avTransportType)
}

func round61DescriptionResponse(req *http.Request, udn string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/xml; charset=utf-8"}},
		Body:       io.NopCloser(strings.NewReader(round61DescriptionXML(udn))),
		Request:    req,
	}
}

// TestRound61SSDPNotifyOnSearchSocketPinsSender proves an ssdp:alive NOTIFY
// accepted on the M-SEARCH discovery socket is pinned to its UDP sender. The
// announcing peer's own address is fetched, while a LOCATION naming any other
// host — here another loopback address — is rejected before any request is
// made. Before the fix the search socket discarded the sender and handed the
// LOCATION to the unrestricted reply path.
func TestRound61SSDPNotifyOnSearchSocketPinsSender(t *testing.T) {
	discovery, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen discovery socket: %v", err)
	}
	sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		_ = discovery.Close()
		t.Fatalf("listen sender socket: %v", err)
	}
	defer sender.Close()

	restore := listenDiscoverySocket
	t.Cleanup(func() { listenDiscoverySocket = restore })
	listenDiscoverySocket = func() (*net.UDPConn, error) { return discovery, nil }

	var mu sync.Mutex
	var requested []string
	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		requested = append(requested, req.URL.String())
		mu.Unlock()
		return round61DescriptionResponse(req, "uuid:round61-good"), nil
	})}

	good := BuildSSDPNotifyPacket(SSDPAlive, mediaRendererType,
		"uuid:round61-good::"+mediaRendererType, "http://127.0.0.1:12345/description.xml", "test/1.0 UPnP/1.0", 0)
	spoofed := BuildSSDPNotifyPacket(SSDPAlive, mediaRendererType,
		"uuid:round61-spoofed::"+mediaRendererType, "http://127.0.0.2:12345/description.xml", "test/1.0 UPnP/1.0", 0)
	target := discovery.LocalAddr().(*net.UDPAddr)
	for _, packet := range [][]byte{good, spoofed} {
		if _, err := sender.WriteToUDP(packet, target); err != nil {
			t.Fatalf("send NOTIFY: %v", err)
		}
	}

	devices, err := discoverScan(t.Context(), client, 700*time.Millisecond, target.String(), nil, false)
	if err != nil {
		t.Fatalf("discoverScan: %v", err)
	}
	if len(devices) != 1 || devices[0].ID != "uuid:round61-good" {
		t.Fatalf("devices = %+v, want only the NOTIFY fetched from its own sender address", devices)
	}
	mu.Lock()
	requests := append([]string(nil), requested...)
	mu.Unlock()
	if len(requests) != 1 || !strings.Contains(requests[0], "127.0.0.1") {
		t.Fatalf("description requests = %v, want exactly the sender's own address", requests)
	}
	if strings.Contains(requests[0], "127.0.0.2") {
		t.Fatal("spoofed NOTIFY LOCATION was fetched")
	}
}

// TestRound61SSDPRedirectPinsAnnouncingPeer proves the peer pin applies to
// every redirect hop: an announcement from 192.168.1.50 whose description
// redirects to 192.168.1.99 is rejected before the second request, while a
// redirect that keeps naming 192.168.1.50 (only the port changes) succeeds.
func TestRound61SSDPRedirectPinsAnnouncingPeer(t *testing.T) {
	peer := net.IPv4(192, 168, 1, 50)

	var mu sync.Mutex
	var requested []string
	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		requested = append(requested, req.URL.String())
		mu.Unlock()
		switch req.URL.Hostname() {
		case "192.168.1.50":
			if req.URL.Path == "/start.xml" {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"http://192.168.1.99:8080/description.xml"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}
			return round61DescriptionResponse(req, "uuid:round61-same-peer"), nil
		default:
			return nil, fmt.Errorf("unexpected request to %s", req.URL)
		}
	})}

	_, err := fetchDescriptionForPeer(t.Context(), client, "http://192.168.1.50:1234/start.xml", peer)
	if err == nil || !strings.Contains(err.Error(), "left the LAN") {
		t.Fatalf("redirect to another private LAN host error = %v, want a left-the-LAN rejection", err)
	}
	mu.Lock()
	requests := append([]string(nil), requested...)
	mu.Unlock()
	if len(requests) != 1 {
		t.Fatalf("redirect target was requested: %v", requests)
	}

	// A redirect that stays on the announcing peer (different port, path) is
	// still followed.
	samePeer := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/start.xml" {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"http://192.168.1.50:5678/description.xml"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}
		return round61DescriptionResponse(req, "uuid:round61-same-peer"), nil
	})}
	device, err := fetchDescriptionForPeer(t.Context(), samePeer, "http://192.168.1.50:1234/start.xml", peer)
	if err != nil {
		t.Fatalf("same-peer redirect: %v", err)
	}
	if device.ID != "uuid:round61-same-peer" {
		t.Fatalf("device ID = %q", device.ID)
	}
}

// TestRound61SSDPPeerPinningRejectsOtherPrivateHosts covers the IP comparison
// itself for the exact private addresses a spoofing host would use.
func TestRound61SSDPPeerPinningRejectsOtherPrivateHosts(t *testing.T) {
	peer := net.IPv4(192, 168, 1, 50)
	cases := []struct {
		location string
		want     bool
	}{
		{"http://192.168.1.50:1234/description.xml", true},
		{"http://192.168.1.99:1234/description.xml", false},
		{"http://10.0.0.5/description.xml", false},
		{"http://169.254.10.2/description.xml", false},
		{"http://[::ffff:192.168.1.50]:1234/description.xml", true},
	}
	for _, tc := range cases {
		if got := isLANPeerLocation(tc.location, peer); got != tc.want {
			t.Fatalf("isLANPeerLocation(%q, %s) = %t, want %t", tc.location, peer, got, tc.want)
		}
	}
}
