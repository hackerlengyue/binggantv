//go:build unix

package dlna

import "syscall"

func setMulticastInterface(fd uintptr, ip [4]byte) error {
	return syscall.SetsockoptInet4Addr(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, ip)
}
