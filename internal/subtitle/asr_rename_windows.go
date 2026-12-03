//go:build windows

package subtitle

import (
	"os"

	"golang.org/x/sys/windows"
)

// renameNoReplace moves src to dst with MoveFileEx without
// MOVEFILE_REPLACE_EXISTING, which fails atomically when dst already exists
// instead of replacing it. Checking os.Stat first and then renaming has a
// TOCTOU window in which another process can create an entry at dst.
func renameNoReplace(src, dst string) error {
	// MoveFileEx does not add the \\?\ long-path prefix the way os.Rename
	// does, so normalize both sides before the raw call.
	srcPath, err := asrWindowsLongPath(src)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	dstPath, err := asrWindowsLongPath(dst)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	from, err := windows.UTF16PtrFromString(srcPath)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(dstPath)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(from, to, 0); err != nil {
		if err == windows.ERROR_ALREADY_EXISTS || err == windows.ERROR_FILE_EXISTS {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: os.ErrExist}
		}
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	return nil
}
