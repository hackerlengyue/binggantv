//go:build windows

package player

import (
	"os"
	"syscall"
)

// openRelayFile opens a relay-served file with FILE_SHARE_DELETE so the temp
// directory holding it can be removed while a segment response is still
// winding down; without the share flag Windows fails RemoveAll with a sharing
// violation and the session's temp dir would be leaked.
func openRelayFile(name string) (*os.File, error) {
	path, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	handle, err := syscall.CreateFile(
		path,
		syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_EXISTING,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(handle), name), nil
}
