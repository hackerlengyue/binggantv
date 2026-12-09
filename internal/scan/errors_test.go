package scan

import (
	"fmt"
	"net"
	"os"
	"runtime"
	"syscall"
	"testing"

	"binggantv/internal/netx"
)

type opaqueSocketError struct{ error }

func (e opaqueSocketError) Error() string { return "socket operation failed" }
func (e opaqueSocketError) Unwrap() error { return e.error }

func TestProbeSocketErrors(t *testing.T) {
	for _, tc := range []struct {
		code   syscall.Errno
		wsa    syscall.Errno
		reason ProbeErrorReason
	}{
		{syscall.ETIMEDOUT, 10060, ProbeReasonTimeout},
		{syscall.ECONNREFUSED, 10061, ProbeReasonConnectionRefused},
		{syscall.ECONNRESET, 10054, ProbeReasonRequestFailed},
		{syscall.ECONNABORTED, 10053, ProbeReasonRequestFailed},
		{syscall.EHOSTUNREACH, 10065, ProbeReasonRequestFailed},
		{syscall.ENETUNREACH, 10051, ProbeReasonRequestFailed},
	} {
		check := func(t *testing.T, code syscall.Errno) {
			err := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", opaqueSocketError{code})}
			if !netx.MatchesSocketError(err, tc.code) {
				t.Errorf("wrapped errno %d did not match socket error %d", code, tc.code)
			}
			if reason := probeErrorReason(err); reason != tc.reason {
				t.Errorf("errno %d classified as %s, want %s", code, reason, tc.reason)
			}
			if tc.reason == ProbeReasonTimeout {
				if bodyErr := newProbeContentError(err).(*ProbeError); bodyErr.Reason != ProbeReasonTimeout {
					t.Errorf("body timeout classified as %s", bodyErr.Reason)
				}
			}
		}
		t.Run(fmt.Sprintf("errno_%d", tc.code), func(t *testing.T) { check(t, tc.code) })
		if runtime.GOOS == "windows" {
			t.Run(fmt.Sprintf("winsock_%d", tc.wsa), func(t *testing.T) { check(t, tc.wsa) })
		}
	}
}
