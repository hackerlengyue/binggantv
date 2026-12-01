package source

import (
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWinsockTransportErrorClassification(t *testing.T) {
	assertSocketTransportError(t, windows.WSAECONNREFUSED, XtreamReasonOffline, false)
	assertSocketTransportError(t, windows.WSAECONNRESET, XtreamReasonConnectionLost, true)
	assertSocketTransportError(t, windows.WSAECONNABORTED, XtreamReasonConnectionLost, true)
	assertSocketTransportError(t, windows.WSAEHOSTUNREACH, XtreamReasonUnreachable, false)
	assertSocketTransportError(t, windows.WSAENETUNREACH, XtreamReasonUnreachable, false)
	for _, code := range []syscall.Errno{windows.WSAETIMEDOUT, windows.ERROR_SEM_TIMEOUT} {
		assertSocketTransportError(t, code, XtreamReasonTimeout, true)
	}
	for _, code := range []syscall.Errno{windows.ERROR_NETNAME_DELETED, windows.ERROR_CONNECTION_ABORTED, windows.WSAENETRESET} {
		assertSocketTransportError(t, code, XtreamReasonConnectionLost, true)
	}
	assertSocketTransportError(t, windows.ERROR_CONNECTION_REFUSED, XtreamReasonOffline, false)
	assertSocketTransportError(t, windows.ERROR_NETWORK_UNREACHABLE, XtreamReasonUnreachable, false)
	assertSocketTransportError(t, windows.ERROR_HOST_UNREACHABLE, XtreamReasonUnreachable, false)
	assertSocketTransportError(t, windows.WSAENETDOWN, XtreamReasonUnreachable, false)
}
