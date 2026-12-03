//go:build !linux

package dlna

import "net"

func disableAnnouncementMulticastAll(uintptr) error { return nil }

func configureAnnouncementSocket(*net.UDPConn) error { return nil }
