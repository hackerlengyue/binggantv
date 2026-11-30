//go:build !windows

package source

import (
	"errors"
	"syscall"
)

func matchesSocketError(err error, code syscall.Errno) bool {
	return errors.Is(err, code)
}
