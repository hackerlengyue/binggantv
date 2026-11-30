//go:build !windows

package scan

import (
	"errors"
	"syscall"
)

func matchesSocketError(err error, code syscall.Errno) bool {
	return errors.Is(err, code)
}
