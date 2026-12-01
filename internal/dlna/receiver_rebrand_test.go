package dlna

import (
	"bufio"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestReceiverRebrandedDefaults pins the post-rebrand receiver identity: an
// unset FriendlyName advertises 饼干TV, and every SSDP reply and NOTIFY
// announcement carries the binggantv SERVER product token instead of the
// pre-rebrand "kankan/1.0" one.
func TestReceiverRebrandedDefaults(t *testing.T) {
	receiver := &Receiver{ListenAddr: "127.0.0.1:0", DisableSSDP: true}
	addr, err := receiver.Start(t.Context())
	if err != nil {
		t.Fatalf("Receiver.Start: %v", err)
	}
	t.Cleanup(func() {
		if err := receiver.Stop(); err != nil {
			t.Errorf("Receiver.Stop: %v", err)
		}
	})
	if name := round58aRun(t, receiver).friendlyName; name != "饼干TV" {
		t.Fatalf("friendly name = %q, want 饼干TV", name)
	}
	resp, err := http.Get("http://" + addr + descriptionPath)
	if err != nil {
		t.Fatalf("GET description: %v", err)
	}
	body := new(strings.Builder)
	if _, err := bufio.NewReader(resp.Body).WriteTo(body); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("read description: %v", err)
	}
	_ = resp.Body.Close()
	if !strings.Contains(body.String(), "<friendlyName>饼干TV</friendlyName>") {
		t.Fatalf("description does not advertise 饼干TV: %s", body.String())
	}

	// The M-SEARCH reply carries the SERVER header verbatim.
	if got := strings.TrimSpace(receiverSSDPServer); got != "UPnP/1.0 binggantv/1.0" {
		t.Fatalf("receiver SSDP SERVER = %q", got)
	}
	if strings.Contains(receiverSSDPServer, "kankan") {
		t.Fatalf("receiver SSDP SERVER still carries the pre-rebrand token: %q", receiverSSDPServer)
	}

	// Both the search replies and the NOTIFY announcements must use it.
	run := round58aRun(t, receiver)
	for _, packet := range run.notifyPackets(net.IPv4(127, 0, 0, 1), false) {
		if !strings.Contains(string(packet), "SERVER: "+receiverSSDPServer) {
			t.Fatalf("NOTIFY packet without the rebranded SERVER header: %s", packet)
		}
		if strings.Contains(string(packet), "kankan") {
			t.Fatalf("NOTIFY packet still carries the pre-rebrand product token: %s", packet)
		}
	}
}

// TestReceiverSSDPReplyUsesRebrandedServer drives the real M-SEARCH handler on
// a loopback socket so the reply format is pinned end to end, not just the
// constant it is built from.
func TestReceiverSSDPReplyUsesRebrandedServer(t *testing.T) {
	receiver := &Receiver{FriendlyName: "Reply TV", ListenAddr: "127.0.0.1:0", DisableSSDP: true}
	if _, err := receiver.Start(t.Context()); err != nil {
		t.Fatalf("Receiver.Start: %v", err)
	}
	t.Cleanup(func() {
		if err := receiver.Stop(); err != nil {
			t.Errorf("Receiver.Stop: %v", err)
		}
	})
	run := round58aRun(t, receiver)

	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen SSDP socket: %v", err)
	}
	client, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		_ = server.Close()
		t.Fatalf("listen client socket: %v", err)
	}
	t.Cleanup(func() {
		_ = server.Close()
		_ = client.Close()
	})

	var workers sync.WaitGroup
	workers.Go(func() { run.serveSSDP(ssdpListener{conn: server}) })
	t.Cleanup(func() {
		_ = server.Close()
		workers.Wait()
	})

	search := BuildMSearchPacket(avTransportType, 1, "test/1.0 UPnP/1.0")
	if _, err := client.WriteToUDP(search, server.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatalf("send M-SEARCH: %v", err)
	}
	if err := client.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	packet := make([]byte, 65535)
	n, _, err := client.ReadFromUDP(packet)
	if err != nil {
		t.Fatalf("read M-SEARCH reply: %v", err)
	}
	reply := string(packet[:n])
	if !strings.Contains(reply, "\r\nSERVER: "+receiverSSDPServer+"\r\n") {
		t.Fatalf("M-SEARCH reply SERVER header: %q", reply)
	}
	if strings.Contains(reply, "kankan") {
		t.Fatalf("M-SEARCH reply still carries the pre-rebrand product token: %q", reply)
	}
	if _, headers, err := readSSDPPacket([]byte(reply)); err != nil || headers.Get("ST") != avTransportType {
		t.Fatalf("reply is not valid SSDP: %q, %v", reply, err)
	}
}
