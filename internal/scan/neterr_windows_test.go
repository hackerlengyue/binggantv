package scan

import (
	"net"
	"os"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"

	"binggantv/internal/netx"
)

func TestWindowsCompletionErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		completion, socket syscall.Errno
		reason             ProbeErrorReason
	}{
		{windows.ERROR_SEM_TIMEOUT, syscall.ETIMEDOUT, ProbeReasonTimeout},
		{windows.ERROR_CONNECTION_REFUSED, syscall.ECONNREFUSED, ProbeReasonConnectionRefused},
		{windows.WSAENETRESET, syscall.ECONNRESET, ProbeReasonRequestFailed},
		{windows.ERROR_NETNAME_DELETED, syscall.ECONNRESET, ProbeReasonRequestFailed},
		{windows.ERROR_CONNECTION_ABORTED, syscall.ECONNABORTED, ProbeReasonRequestFailed},
		{windows.ERROR_HOST_UNREACHABLE, syscall.EHOSTUNREACH, ProbeReasonRequestFailed},
		{windows.ERROR_NETWORK_UNREACHABLE, syscall.ENETUNREACH, ProbeReasonRequestFailed},
		{windows.WSAENETDOWN, syscall.ENETUNREACH, ProbeReasonRequestFailed},
	} {
		err := &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("wsarecv", opaqueSocketError{tc.completion})}
		if !netx.MatchesSocketError(err, tc.socket) || probeErrorReason(err) != tc.reason {
			t.Errorf("completion %d: got %v, want socket %d and reason %v", tc.completion, probeErrorReason(err), tc.socket, tc.reason)
		}
	}
}
