//go:build windows

package dlna

import (
	"net"
	"syscall"
	"testing"
)

// TestReview9WindowsUnicastInterfaceFamilyOption proves the Windows binder
// applies IPV6_UNICAST_IF to an AF_INET6 socket and IP_UNICAST_IF to an AF_INET
// socket. The IPv4-only option on an IPv6 socket fails with WSAENOPROTOOPT, so
// an interface-scoped IPv6 peer dial used to fail closed.
func TestReview9WindowsUnicastInterfaceFamilyOption(t *testing.T) {
	index := windowsLoopbackIndex(t)

	t.Run("AF_INET6 socket accepts IPV6_UNICAST_IF", func(t *testing.T) {
		fd, err := syscall.Socket(syscall.AF_INET6, syscall.SOCK_STREAM, syscall.IPPROTO_TCP)
		if err != nil {
			t.Skipf("open AF_INET6 socket: %v", err)
		}
		defer syscall.Close(fd)
		if err := bindUnicastInterface(uintptr(fd), "tcp6", index); err != nil {
			t.Fatalf("IPV6_UNICAST_IF on AF_INET6 socket: %v", err)
		}
	})

	t.Run("AF_INET socket accepts IP_UNICAST_IF", func(t *testing.T) {
		fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, syscall.IPPROTO_TCP)
		if err != nil {
			t.Skipf("open AF_INET socket: %v", err)
		}
		defer syscall.Close(fd)
		if err := bindUnicastInterface(uintptr(fd), "tcp4", index); err != nil {
			t.Fatalf("IP_UNICAST_IF on AF_INET socket: %v", err)
		}
	})
}

// windowsLoopbackIndex returns the loopback interface index used by the runtime
// socket-option test.
func windowsLoopbackIndex(t *testing.T) int {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("list interfaces: %v", err)
	}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback != 0 && iface.Index > 0 {
			return iface.Index
		}
	}
	t.Skip("no loopback interface")
	return 0
}
