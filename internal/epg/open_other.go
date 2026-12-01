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
