//go:build windows

package preview

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// openPreviewFile shares delete access so reads can overlap cache and logo
// removal. CreateFile bypasses os.Open, so normalize long paths here.
func openPreviewFile(name string) (*os.File, error) {
	path := name
	if !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) && !strings.HasPrefix(path, `\??\`) {
		var err error
		path, err = windows.FullPath(path)
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: name, Err: err}
		}
		if len(path) >= 248 {
			if strings.HasPrefix(path, `\\`) {
				path = `\\?\UNC\` + path[2:]
			} else {
				path = `\\?\` + path
			}
		}
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	handle, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(handle), name), nil
}
