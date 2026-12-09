package netx

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// MatchesSocketError reports whether err matches the POSIX socket errno code,
// including Windows WSA and overlapped Win32 completion equivalents.
func MatchesSocketError(err error, code syscall.Errno) bool {
	if errors.Is(err, code) {
		return true
	}
	switch code {
	case syscall.ECONNREFUSED:
		return errors.Is(err, windows.WSAECONNREFUSED) || errors.Is(err, windows.ERROR_CONNECTION_REFUSED)
	case syscall.ETIMEDOUT:
		return errors.Is(err, windows.WSAETIMEDOUT) || errors.Is(err, windows.ERROR_SEM_TIMEOUT)
	case syscall.ECONNRESET:
		return errors.Is(err, windows.WSAECONNRESET) || errors.Is(err, windows.WSAENETRESET) || errors.Is(err, windows.ERROR_NETNAME_DELETED)
	case syscall.ECONNABORTED:
		return errors.Is(err, windows.WSAECONNABORTED) || errors.Is(err, windows.ERROR_CONNECTION_ABORTED)
	case syscall.EHOSTUNREACH:
		return errors.Is(err, windows.WSAEHOSTUNREACH) || errors.Is(err, windows.ERROR_HOST_UNREACHABLE)
	case syscall.ENETUNREACH:
		return errors.Is(err, windows.WSAENETUNREACH) || errors.Is(err, windows.WSAENETDOWN) || errors.Is(err, windows.ERROR_NETWORK_UNREACHABLE)
	}
	return false
}
