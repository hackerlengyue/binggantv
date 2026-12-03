//go:build windows

package dlna

import "syscall"

func setMulticastInterface(fd uintptr, ip [4]byte) error {
	return syscall.SetsockoptInet4Addr(syscall.Handle(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, ip)
}

func joinMulticastGroupAnyInterface(fd uintptr, group [4]byte) error {
	return syscall.SetsockoptIPMreq(syscall.Handle(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, &syscall.IPMreq{
		Multiaddr: group,
	})
}
