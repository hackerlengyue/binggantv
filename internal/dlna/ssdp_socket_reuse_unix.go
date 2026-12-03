//go:build unix && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd

package dlna

import "syscall"

// setAnnouncementSocketReuse mirrors net's setDefaultMulticastSockopts on the
// non-BSD Unixes: SO_REUSEADDR alone lets several per-interface announcement
// listeners bind the SSDP group port concurrently.
func setAnnouncementSocketReuse(fd uintptr) error {
	return syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
}
