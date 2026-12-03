//go:build windows

package m3u

import (
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// playlistStatNoFollow walks target from its volume root, opening every
// component relative to the parent directory handle with FILE_OPEN_REPARSE_POINT
// so a symlink, junction, or mount-point reparse point is opened as itself and
// never followed. Because reparse points are never traversed, the walk cannot
// jump to another volume partway through either.
func playlistStatNoFollow(target string) (os.FileInfo, error) {
	clean := filepath.Clean(target)
	volume := filepath.VolumeName(clean)
	if volume == "" {
		return nil, os.ErrInvalid
	}
	rel := strings.TrimPrefix(clean, volume)
	parts := strings.Split(strings.TrimLeft(rel, `\`), `\`)
	if len(parts) == 0 || parts[0] == "" {
		return nil, os.ErrInvalid
	}

	rootName, err := windows.UTF16PtrFromString(volume + `\`)
	if err != nil {
		return nil, os.ErrInvalid
	}
	root, err := windows.CreateFile(
		rootName,
		windows.FILE_READ_ATTRIBUTES|windows.FILE_TRAVERSE|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(root)

	current := root
	defer func() {
		if current != root {
			windows.CloseHandle(current)
		}
	}()
	for i := 0; i < len(parts)-1; i++ {
		part := parts[i]
		if part == "" || part == "." || part == ".." {
			return nil, os.ErrInvalid
		}
		next, err := playlistOpenHandleRelative(current, part, true)
		if err != nil {
			return nil, err
		}
		if err := playlistHandleIsDirectory(next); err != nil {
			windows.CloseHandle(next)
			return nil, err
		}
		if current != root {
			windows.CloseHandle(current)
		}
		current = next
	}

	last := parts[len(parts)-1]
	if last == "" || last == "." || last == ".." {
		return nil, os.ErrInvalid
	}
	handle, openErr := playlistOpenHandleRelative(current, last, false)
	if openErr != nil {
		return nil, openErr
	}
	defer windows.CloseHandle(handle)
	info, err := playlistHandleInfo(handle)
	if err != nil {
		return nil, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		// Opened as the reparse point itself; never inspect or follow it.
		return &playlistWalkFileInfo{name: last, mode: os.ModeSymlink}, nil
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return &playlistWalkFileInfo{name: last, mode: os.ModeDir}, nil
	}
	size := int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow)
	return &playlistWalkFileInfo{name: last, size: size}, nil
}

// playlistOpenHandleRelative opens name relative to parent without following a
// reparse point. Directory names are opened with FILE_DIRECTORY_FILE; the final
// file with FILE_NON_DIRECTORY_FILE, so a directory cannot stand in for it.
func playlistOpenHandleRelative(parent windows.Handle, name string, directory bool) (windows.Handle, error) {
	ntName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	attributes := &windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: parent,
		ObjectName:    ntName,
		Attributes:    windows.OBJ_CASE_INSENSITIVE,
	}
	options := uint32(windows.FILE_SYNCHRONOUS_IO_NONALERT | windows.FILE_OPEN_REPARSE_POINT)
	access := uint32(windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE)
	if directory {
		access |= windows.FILE_TRAVERSE
		options |= windows.FILE_DIRECTORY_FILE
	} else {
		options |= windows.FILE_NON_DIRECTORY_FILE
	}
	var (
		handle windows.Handle
		iosb   windows.IO_STATUS_BLOCK
	)
	err = windows.NtCreateFile(
		&handle,
		access,
		attributes,
		&iosb,
		nil,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_OPEN,
		options,
		0,
		0,
	)
	if err != nil {
		return 0, err
	}
	return handle, nil
}

// playlistHandleInfo queries the opened handle, never the path.
func playlistHandleInfo(handle windows.Handle) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(handle, &info)
	return info, err
}

// playlistHandleIsDirectory verifies an intermediate component really is a
// plain directory (FILE_DIRECTORY_FILE already enforces the kind; the attribute
// check rejects a reparse point that was opened as itself).
func playlistHandleIsDirectory(handle windows.Handle) error {
	info, err := playlistHandleInfo(handle)
	if err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return os.ErrPermission
	}
	return nil
}

// playlistWalkFileInfo is the minimal os.FileInfo an atomic, no-follow walk can
// return: the caller only checks whether the final entry is a regular file.
type playlistWalkFileInfo struct {
	name string
	size int64
	mode os.FileMode
}

func (i *playlistWalkFileInfo) Name() string       { return i.name }
func (i *playlistWalkFileInfo) Size() int64        { return i.size }
func (i *playlistWalkFileInfo) Mode() os.FileMode  { return i.mode }
func (i *playlistWalkFileInfo) ModTime() time.Time { return time.Time{} }
func (i *playlistWalkFileInfo) IsDir() bool        { return i.mode.IsDir() }
func (i *playlistWalkFileInfo) Sys() any           { return nil }
