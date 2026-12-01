//go:build windows

// Package fileops publishes staged files and handles transient Windows locks.
package fileops

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Retry allows a scanner or another reader a bounded time to release a handle.
func Retry(change func() error) error {
	for delay := 10 * time.Millisecond; ; delay *= 2 {
		err := change()
		if err == nil || delay > 160*time.Millisecond ||
			!(errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
				errors.Is(err, windows.ERROR_DELETE_PENDING) || errors.Is(err, windows.ERROR_ACCESS_DENIED)) {
			return err
		}
		time.Sleep(delay)
	}
}

// Replace publishes a staged file in the same directory without moving the old file aside.
func Replace(src, dst string) error {
	srcDir, dstDir := filepath.Dir(src), filepath.Dir(dst)
	if !strings.EqualFold(srcDir, dstDir) {
		return &os.LinkError{Op: "replace", Old: src, New: dst, Err: os.ErrInvalid}
	}
	root, err := os.OpenRoot(dstDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if srcDir != dstDir {
		// Different spellings can name the same NTFS directory. Compare its
		// identity because individual directories can also be case-sensitive.
		srcInfo, err := os.Stat(srcDir)
		if err != nil {
			return err
		}
		dstInfo, err := root.Stat(".")
		if err != nil {
			return err
		}
		if !os.SameFile(srcInfo, dstInfo) {
			return &os.LinkError{Op: "replace", Old: src, New: dst, Err: os.ErrInvalid}
		}
	}
	return ReplaceIn(root, filepath.Base(src), filepath.Base(dst))
}

// ReplaceIn keeps all operations relative to the validated directory. Go's Root.Rename
// uses POSIX rename semantics on modern Windows and falls back on older volumes.
func ReplaceIn(root *os.Root, src, dst string) error {
	return Retry(func() error {
		err := root.Rename(src, dst)
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return err
		}
		info, statErr := root.Lstat(dst)
		if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0200 != 0 {
			return err
		}
		return replaceReadOnly(root, src, dst)
	})
}

// A read-only destination needs FILE_RENAME_IGNORE_READONLY_ATTRIBUTE. Clearing the
// attribute by path would change the previous file even when publication fails.
func replaceReadOnly(root *os.Root, src, dst string) error {
	if !filepath.IsLocal(src) || !filepath.IsLocal(dst) || src != filepath.Base(src) || dst != filepath.Base(dst) {
		return os.ErrInvalid
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	name, err := windows.NewNTUnicodeString(src)
	if err != nil {
		return err
	}
	attr := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(dir.Fd()), ObjectName: name, Attributes: windows.OBJ_CASE_INSENSITIVE}
	attr.Length = uint32(unsafe.Sizeof(attr))
	var status windows.IO_STATUS_BLOCK
	var handle windows.Handle
	err = windows.NtCreateFile(&handle, windows.DELETE|windows.SYNCHRONIZE, &attr, &status, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		return renameError(src, dst, err)
	}
	defer windows.CloseHandle(handle)
	dest, err := windows.UTF16FromString(dst)
	if err != nil {
		return err
	}
	type renameInfo struct {
		flags     uint32
		root      windows.Handle
		nameBytes uint32
		name      [1]uint16
	}
	var layout renameInfo
	size := max(int(unsafe.Sizeof(layout)), int(unsafe.Offsetof(layout.name))+len(dest)*2)
	buf := make([]byte, size)
	info := (*renameInfo)(unsafe.Pointer(&buf[0]))
	info.flags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS | windows.FILE_RENAME_IGNORE_READONLY_ATTRIBUTE
	info.root = attr.RootDirectory
	info.nameBytes = uint32(len(dest)-1) * 2
	copy(unsafe.Slice(&info.name[0], len(dest)), dest)
	const fileRenameInformationEx = 65
	err = windows.NtSetInformationFile(handle, &status, &buf[0], uint32(size), fileRenameInformationEx)
	return renameError(src, dst, err)
}

func renameError(src, dst string, err error) error {
	if nt, ok := err.(windows.NTStatus); ok {
		err = nt.Errno()
	}
	if err != nil {
		return &os.LinkError{Op: "replace", Old: src, New: dst, Err: err}
	}
	return nil
}
