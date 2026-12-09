//go:build !windows

package netx

import (
	"errors"
	"syscall"
)

// MatchesSocketError reports whether err matches the POSIX socket errno code.
func MatchesSocketError(err error, code syscall.Errno) bool {
	return errors.Is(err, code)
}
