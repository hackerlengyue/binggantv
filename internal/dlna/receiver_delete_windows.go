//go:build windows

package dlna

import (
	"os"
	"strings"
	"syscall"
)

// openMediaReadShareDelete opens path for reading with FILE_SHARE_DELETE so
// replacing a pushed upload while a player is still downloading the previous
// file can unlink the old file on Windows instead of failing with a sharing
// violation.
func openMediaReadShareDelete(path string) (*os.File, error) {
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
