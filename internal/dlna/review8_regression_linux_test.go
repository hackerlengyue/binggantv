//go:build linux

package dlna

import (
	"errors"
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

func TestReview8DisableAnnouncementMulticastAllReportsSetsockoptError(t *testing.T) {
	if err := disableAnnouncementMulticastAll(^uintptr(0)); !errors.Is(err, unix.EBADF) {
		t.Fatalf("setsockopt on invalid descriptor: got %v, want EBADF", err)
	}
}

func TestReview8AnnouncementConfigureFailureAbortsJoin(t *testing.T) {
	bind, join := announcementSocketBind, announcementSocketJoin
	t.Cleanup(func() {
		announcementSocketBind, announcementSocketJoin = bind, join
	})
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	announcementSocketBind = func(*net.UDPAddr) (*net.UDPConn, error) {
		return conn, nil
	}
	announcementSocketJoin = func(*net.UDPConn, *net.Interface, net.IP) error {
		t.Error("join attempted after socket configuration failed")
		return nil
	}
	group := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250)}
	if got, err := listenAnnouncementMulticastSocket(nil, group); got != nil || !errors.Is(err, net.ErrClosed) {
		t.Errorf("listener = %v, error = %v, want nil listener and net.ErrClosed", got, err)
	}
}
