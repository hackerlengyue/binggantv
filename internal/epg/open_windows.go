//go:build windows

package epg

import (
	"os"
	"syscall"
)

// openReadShareDelete opens path for reading with FILE_SHARE_DELETE. Go's
// os.Open on Windows shares only read and write access, so a cached guide that
// is being parsed cannot be deleted (or replaced) by the disk-cache pruner.
// Sharing delete keeps warmup reads from blocking eviction and refresh.
func openReadShareDelete(path string) (*os.File, error) {
	pathp, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := syscall.CreateFile(
		pathp,
		syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_EXISTING,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(handle), path)
	if file == nil {
		_ = syscall.CloseHandle(handle)
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EINVAL}
	}
	return file, nil
}
