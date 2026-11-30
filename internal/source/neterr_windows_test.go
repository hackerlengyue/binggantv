package source

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestWinsockTransportErrorClassification(t *testing.T) {
	assertSocketTransportError(t, windows.WSAECONNREFUSED, XtreamReasonOffline, false)
	assertSocketTransportError(t, windows.WSAECONNRESET, XtreamReasonConnectionLost, true)
	assertSocketTransportError(t, windows.WSAECONNABORTED, XtreamReasonConnectionLost, true)
	assertSocketTransportError(t, windows.WSAEHOSTUNREACH, XtreamReasonUnreachable, false)
	assertSocketTransportError(t, windows.WSAENETUNREACH, XtreamReasonUnreachable, false)
}
