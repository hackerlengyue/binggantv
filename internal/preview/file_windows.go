//go:build windows

package preview

import (
	"os"
	"strings"

	"binggantv/internal/store/fileops"
	"golang.org/x/sys/windows"
)

func normalizeWindowsPreviewPath(name string) (string, error) {
	path := name
	if !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) && !strings.HasPrefix(path, `\??\`) {
		var err error
		path, err = windows.FullPath(path)
		if err != nil {
			return "", &os.PathError{Op: "open", Path: name, Err: err}
		}
		if len(path) >= 248 {
			if strings.HasPrefix(path, `\\`) {
				path = `\\?\UNC\` + path[2:]
			} else {
				path = `\\?\` + path
			}
		}
	}
	return path, nil
}

// openPreviewFile shares delete access so reads can overlap cache and logo
// removal. CreateFile bypasses os.Open, so normalize long paths here.
func openPreviewFile(name string) (*os.File, error) {
	return openPreviewFileFlags(name, windows.GENERIC_READ, windows.FILE_ATTRIBUTE_NORMAL)
}

func openPreviewFileNoFollow(name string) (*os.File, error) {
	return openPreviewFileFlags(name, windows.GENERIC_READ, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT)
}

func openPreviewFileFlags(name string, access, flags uint32) (*os.File, error) {
	path, err := normalizeWindowsPreviewPath(name)
	if err != nil {
		return nil, err
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	handle, err := windows.CreateFile(p, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	if flags&windows.FILE_FLAG_OPEN_REPARSE_POINT != 0 {
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
			_ = windows.CloseHandle(handle)
			return nil, &os.PathError{Op: "stat", Path: name, Err: err}
		}
		if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
			_ = windows.CloseHandle(handle)
			return nil, &os.PathError{Op: "open", Path: name, Err: errFileNotRegular}
		}
	}
	return os.NewFile(uintptr(handle), name), nil
}

func createExclusiveRegularFile(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

func openPreviewFileForSync(name string) (*os.File, error) {
	var f *os.File
	err := fileops.Retry(func() error {
		var openErr error
		f, openErr = openPreviewFileFlags(name, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT)
		return openErr
	})
	return f, err
}

func thumbFileIdentity(os.FileInfo) (dev, ino uint64, ok bool) {
	return 0, 0, false
}

// thumbPathIdentity reads the identity of the exact regular file at path.
// os.FileInfo on Windows carries no file ID and os.SameFile loads IDs lazily
// from the path (so a replacement at the same path compares equal); a tombstone
// needs the volume serial number and 64-bit file index of the file it captured,
// read through an open handle.
func thumbPathIdentity(path string, info os.FileInfo) (dev, ino uint64, ok bool) {
	if info != nil && !info.Mode().IsRegular() {
		return 0, 0, false
	}
	return thumbOpenIdentity(path, false)
}

// thumbOpenIdentity reads the volume serial number and file index of the exact
// file or directory at path through a handle opened without following reparse
// points. Directories need FILE_FLAG_BACKUP_SEMANTICS to be opened at all.
func thumbOpenIdentity(path string, directory bool) (dev, ino uint64, ok bool) {
	normalized, err := normalizeWindowsPreviewPath(path)
	if err != nil {
		return 0, 0, false
	}
	p, err := windows.UTF16PtrFromString(normalized)
	if err != nil {
		return 0, 0, false
	}
	flags := uint32(windows.FILE_ATTRIBUTE_NORMAL)
	if directory {
		flags |= windows.FILE_FLAG_BACKUP_SEMANTICS
	} else {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	handle, err := windows.CreateFile(p, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return 0, 0, false
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return 0, 0, false
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return 0, 0, false
	}
	isDir := info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if isDir != directory {
		return 0, 0, false
	}
	return uint64(info.VolumeSerialNumber), uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow), true
}

// Windows does not expose a directory flush barrier for ordinary desktop apps.
func syncDirectory(string) (bool, error) { return false, nil }
