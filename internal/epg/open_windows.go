//go:build windows

package epg

import (
	"os"
	"strings"
	"syscall"
)

// openReadShareDelete opens path for reading with FILE_SHARE_DELETE. Go's
// os.Open on Windows shares only read and write access, so a cached guide that
// is being parsed cannot be deleted (or replaced) by the disk-cache pruner.
// Sharing delete keeps warmup reads from blocking eviction and refresh.
func openReadShareDelete(path string) (*os.File, error) {
	return openReadShareDeleteWithFlags(path, syscall.FILE_ATTRIBUTE_NORMAL)
}

func openEPGSidecarFile(path string) (*os.File, error) {
	return openReadShareDeleteWithFlags(path, syscall.FILE_FLAG_OPEN_REPARSE_POINT)
}

func openReadShareDeleteWithFlags(path string, flags uint32) (*os.File, error) {
	longPath := path
	if !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) && !strings.HasPrefix(path, `\??\`) {
		full, err := syscall.FullPath(path)
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: path, Err: err}
		}
		longPath = full
		if strings.HasPrefix(full, `\\`) {
			longPath = `\\?\UNC\` + full[2:]
		} else if len(full) >= 248 {
			longPath = `\\?\` + full
		}
	}
	pathp, err := syscall.UTF16PtrFromString(longPath)
	if err != nil {
		return nil, err
	}
	handle, err := syscall.CreateFile(
		pathp,
		syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_EXISTING,
		flags,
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
