package source

import (
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"
)

func TestSocketTransportErrorClassification(t *testing.T) {
	assertSocketTransportError(t, syscall.ECONNREFUSED, XtreamReasonOffline, false)
	assertSocketTransportError(t, syscall.ECONNRESET, XtreamReasonConnectionLost, true)
	assertSocketTransportError(t, syscall.ECONNABORTED, XtreamReasonConnectionLost, true)
	assertSocketTransportError(t, syscall.EPIPE, XtreamReasonConnectionLost, true)
	assertSocketTransportError(t, syscall.EHOSTUNREACH, XtreamReasonUnreachable, false)
	assertSocketTransportError(t, syscall.ENETUNREACH, XtreamReasonUnreachable, false)
}

func assertSocketTransportError(t *testing.T, code syscall.Errno, wantReason XtreamReason, wantRetry bool) {
	t.Helper()
	err := &url.Error{Op: "Get", URL: "http://example.test/", Err: &net.OpError{
		Op: "read", Net: "tcp", Err: os.NewSyscallError("recv", code),
	}}
	if got := classifyXtreamTransportError(err); got != wantReason {
		t.Errorf("Xtream reason for socket error %d = %q, want %q", code, got, wantReason)
	}
	if got := retryableTransportError(err); got != wantRetry {
		t.Errorf("retryable for socket error %d = %t, want %t", code, got, wantRetry)
	}
}
