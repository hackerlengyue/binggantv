package dlna

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRound62SSDPOffPeerNotifyDoesNotSuppressGenuineReply proves an ssdp:alive
// NOTIFY whose LOCATION names a host other than its UDP sender cannot poison
// the scan's deduplication set and hide a later M-SEARCH reply carrying the
// same LOCATION. The search socket must validate the LOCATION against the UDP
// sender before the sink records it, exactly like the multicast listener.
func TestRound62SSDPOffPeerNotifyDoesNotSuppressGenuineReply(t *testing.T) {
	discovery, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen discovery socket: %v", err)
	}
	// darwin only configures 127.0.0.1 on loopback, so both packets are sent
	// from 127.0.0.1 while the LOCATION names another loopback address: the
	// announcement is off-peer even though the sender itself is on the LAN.
	attacker, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen sender socket: %v", err)
	}
	defer attacker.Close()

	restore := listenDiscoverySocket
	t.Cleanup(func() { listenDiscoverySocket = restore })
	listenDiscoverySocket = func() (*net.UDPConn, error) { return discovery, nil }

	location := "http://127.0.0.2:12345/description.xml"
	var mu sync.Mutex
	var requested []string
	client := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		requested = append(requested, req.URL.String())
		mu.Unlock()
		return round61DescriptionResponse(req, "uuid:round62-genuine"), nil
	})}

	target := discovery.LocalAddr().(*net.UDPAddr)
	// Off-peer NOTIFY carrying a renderer's URL. Before the fix the sink
	// recorded this LOCATION, so the reply below was discarded as a duplicate
	// and the device disappeared from the scan.
	spoofed := BuildSSDPNotifyPacket(SSDPAlive, mediaRendererType,
		"uuid:round62-spoofed::"+mediaRendererType, location, "test/1.0 UPnP/1.0", 0)
	if _, err := attacker.WriteToUDP(spoofed, target); err != nil {
		t.Fatalf("send spoofed NOTIFY: %v", err)
	}
	// Let the read loop consume the spoofed NOTIFY before the real reply.
	time.Sleep(50 * time.Millisecond)

	reply := "HTTP/1.1 200 OK\r\n" +
		"CACHE-CONTROL: max-age=1800\r\n" +
		"ST: " + mediaRendererType + "\r\n" +
		"USN: uuid:round62-genuine::" + mediaRendererType + "\r\n" +
		"LOCATION: " + location + "\r\n" +
		"SERVER: test/1.0 UPnP/1.0\r\n\r\n"
	if _, err := attacker.WriteToUDP([]byte(reply), target); err != nil {
		t.Fatalf("send genuine M-SEARCH reply: %v", err)
	}

	devices, err := discoverScan(t.Context(), client, 700*time.Millisecond, target.String(), nil, false)
	if err != nil {
		t.Fatalf("discoverScan: %v", err)
	}
	if len(devices) != 1 || devices[0].ID != "uuid:round62-genuine" {
		t.Fatalf("devices = %+v, want the genuine renderer announced after the off-peer NOTIFY", devices)
	}
	mu.Lock()
	requests := append([]string(nil), requested...)
	mu.Unlock()
	if len(requests) != 1 || !strings.EqualFold(requests[0], location) {
		t.Fatalf("description requests = %v, want exactly the genuine LOCATION %q", requests, location)
	}
}
