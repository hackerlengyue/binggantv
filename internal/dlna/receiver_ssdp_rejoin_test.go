package dlna

import (
	"context"
	"errors"
	"net"
	"testing"
)

func TestReceiverRejoinsChangedSSDPInterfaces(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	run := &receiverRun{ctx: ctx}
	var opened []*net.UDPConn
	t.Cleanup(func() {
		cancel()
		for _, conn := range opened {
			_ = conn.Close()
		}
		run.workers.Wait()
	})
	a := ssdpInterface{device: net.Interface{Index: 1, Name: "a"}, ip: [4]byte{192, 168, 1, 10}}
	b := ssdpInterface{device: net.Interface{Index: 2, Name: "b"}, ip: [4]byte{192, 168, 2, 10}}
	nextA := a
	nextA.ip[3] = 11
	failNext := false
	listen := func(_ string, interfaces []ssdpInterface) ([]ssdpListener, error) {
		if failNext {
			failNext = false
			return nil, errors.New("interface not ready")
		}
		if len(interfaces) != 1 {
			t.Fatalf("join received %v, want one interface", interfaces)
		}
		iface := interfaces[0]
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		opened = append(opened, conn)
		return []ssdpListener{{conn: conn, key: ssdpInterfaceKey{iface.device.Index, iface.device.Name, iface.ip}}}, nil
	}
	if !run.refreshSSDP("", []ssdpInterface{a, b}, listen) || len(opened) != 2 {
		t.Fatal("initial memberships were not joined")
	}
	failNext = true
	if run.refreshSSDP("", []ssdpInterface{nextA, b}, listen) || len(run.ssdp) != 1 || run.ssdp[0].conn != opened[1] {
		t.Fatal("failed replacement join dropped the unaffected interface")
	}
	if err := opened[0].Close(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("old membership was not closed: %v", err)
	}
	if !run.refreshSSDP("", []ssdpInterface{nextA, b}, listen) || len(opened) != 3 ||
		len(run.ssdp) != 2 || !run.ssdp[1].key.matches(nextA) {
		t.Fatal("new address did not join on retry")
	}
	if run.refreshSSDP("", []ssdpInterface{b, nextA}, listen) || len(opened) != 3 {
		t.Fatal("reordering interfaces reopened memberships")
	}
	cancel()
	if run.refreshSSDP("", []ssdpInterface{a}, listen) || len(opened) != 3 {
		t.Fatal("canceled receiver rejoined multicast")
	}
}
