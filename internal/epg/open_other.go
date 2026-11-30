//go:build !windows

package epg

import (
	"os"
	"syscall"
)

// openReadShareDelete opens path for reading. On non-Windows platforms the
// default open flags already permit a concurrent unlink, so this is os.Open.
func openReadShareDelete(path string) (*os.File, error) {
	return os.Open(path)
}

func openEPGSidecarFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// replaceFile publishes src at dst using a single atomic rename(2). POSIX lets a
// rename replace a destination another goroutine still has open, so a concurrent
// disk read cannot block a cache refresh. A rename failure leaves the existing
// destination untouched.
func replaceFile(src, dst string) error {
	return os.Rename(src, dst)
}
