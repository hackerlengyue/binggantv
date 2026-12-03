//go:build windows

package dlna

import "syscall"

// setAnnouncementSocketReuse mirrors net's setDefaultMulticastSockopts on
// Windows: SO_REUSEADDR lets several per-interface announcement listeners bind
// the SSDP group port concurrently.
func setAnnouncementSocketReuse(fd uintptr) error {
	return syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
}
