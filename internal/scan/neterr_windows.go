package scan

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

func matchesSocketError(err error, code syscall.Errno) bool {
	var winsock syscall.Errno
	switch code {
	case syscall.ETIMEDOUT:
		winsock = windows.WSAETIMEDOUT
	case syscall.ECONNREFUSED:
		winsock = windows.WSAECONNREFUSED
	case syscall.ECONNRESET:
		winsock = windows.WSAECONNRESET
	case syscall.ECONNABORTED:
		winsock = windows.WSAECONNABORTED
	case syscall.EHOSTUNREACH:
		winsock = windows.WSAEHOSTUNREACH
	case syscall.ENETUNREACH:
		winsock = windows.WSAENETUNREACH
	}
	return errors.Is(err, code) || (winsock != 0 && errors.Is(err, winsock))
}
