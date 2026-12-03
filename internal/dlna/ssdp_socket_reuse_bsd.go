//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package dlna

import "syscall"

// setAnnouncementSocketReuse mirrors net's setDefaultMulticastSockopts on the
// BSDs: SO_REUSEADDR plus SO_REUSEPORT let several per-interface announcement
// listeners bind the SSDP group port concurrently.
func setAnnouncementSocketReuse(fd uintptr) error {
	if err := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
		return err
	}
	return syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEPORT, 1)
}
