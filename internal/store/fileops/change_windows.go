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

// The NT file APIs are package variables so Windows tests can observe the exact
// access mask a handle is opened with and the order in which it is closed
// relative to a rename. Every production call site uses them unchanged.
var (
	rootRename                 = (*os.Root).Rename
	ntCreateFile               = windows.NtCreateFile
	ntSetInformationFile       = windows.NtSetInformationFile
	ntCloseHandle              = windows.CloseHandle
	getFileInformationByHandle = windows.GetFileInformationByHandle
	getFileInformationByEx     = windows.GetFileInformationByHandleEx
	setFileInformationByHandle = windows.SetFileInformationByHandle
	linkFileFn                 = os.Link
	moveFileExFn               = windows.MoveFileEx
	fullPathFn                 = windows.FullPath
)

type replaceRollbackError struct{ error }

func (e *replaceRollbackError) Unwrap() error { return e.error }

// Retry allows a scanner or another reader a bounded time to release a handle.
func Retry(change func() error) error {
	for delay := 10 * time.Millisecond; ; delay *= 2 {
		err := change()
		var rollback *replaceRollbackError
		if err == nil || errors.As(err, &rollback) || delay > 160*time.Millisecond ||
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
		err := rootRename(root, src, dst)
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

// Remove deletes path, retrying brief sharing violations and, when the file
// system refuses an ordinary delete because the file is read-only, clearing the
// read-only attribute through the same open handle that performs the deletion.
// os.Remove fails with ERROR_ACCESS_DENIED for a read-only file on Windows, so
// a cache or logo file marked read-only by an older process or a backup tool
// could otherwise never be deleted.
func Remove(path string) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	return removeIn(root, filepath.Base(path))
}

func removeIn(root *os.Root, name string) error {
	return removeInWith(root, name, func(r *os.Root, name string) error { return r.Remove(name) })
}

// removeInWith is removeIn with the ordinary delete injectable. Tests use it to
// force access-denied removals so the removeReadOnly fallback runs even on
// Windows versions whose own os.Remove already clears FILE_ATTRIBUTE_READONLY.
func removeInWith(root *os.Root, name string, remove func(*os.Root, string) error) error {
	return Retry(func() error {
		err := remove(root, name)
		if err == nil || !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return err
		}
		return removeReadOnly(root, name)
	})
}

// removeReadOnly deletes name through an open handle instead of by path. The
// handle is verified non-directory and is opened without following a reparse
// point, and the delete uses FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE so the
// read-only attribute never needs to be cleared on a file that survives a
// failed delete. FILE_WRITE_ATTRIBUTES is part of the access mask because the
// MS-FSA disposition check requires it to honour that flag; opening with only
// DELETE makes some file systems return STATUS_CANNOT_DELETE for a read-only
// file, and SYNCHRONIZE is required by FILE_SYNCHRONOUS_IO_NONALERT.
func removeReadOnly(root *os.Root, name string) error {
	if !filepath.IsLocal(name) || name != filepath.Base(name) {
		return os.ErrInvalid
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	ntName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return err
	}
	attr := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(dir.Fd()), ObjectName: ntName, Attributes: windows.OBJ_CASE_INSENSITIVE}
	attr.Length = uint32(unsafe.Sizeof(attr))
	var status windows.IO_STATUS_BLOCK
	var handle windows.Handle
	err = ntCreateFile(&handle, windows.DELETE|windows.FILE_WRITE_ATTRIBUTES|windows.SYNCHRONIZE, &attr, &status, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		return removeError(name, err)
	}
	defer ntCloseHandle(handle)
	flags := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE)
	const fileDispositionInformationEx = 64
	err = ntSetInformationFile(handle, &status, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)), fileDispositionInformationEx)
	return removeError(name, err)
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
	err = ntCreateFile(&handle, windows.DELETE|windows.SYNCHRONIZE, &attr, &status, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		return renameError(src, dst, err)
	}
	defer ntCloseHandle(handle)

	// Stage 1: the modern FileRenameInformationEx class with POSIX semantics.
	// The destination was opened read-only, so IGNORE_READONLY is required for
	// the replace to succeed on it.
	buf, err := buildRenameInfo(attr.RootDirectory, dst, windows.FILE_RENAME_REPLACE_IF_EXISTS|windows.FILE_RENAME_POSIX_SEMANTICS|windows.FILE_RENAME_IGNORE_READONLY_ATTRIBUTE)
	if err != nil {
		return err
	}
	err = ntSetInformationFile(handle, &status, &buf[0], uint32(len(buf)), fileRenameInformationEx)
	if err == nil {
		return nil
	}
	// FAT32, exFAT, and some SMB shares do not implement POSIX rename semantics
	// (a few reject the Ex information class itself) and can report either the
	// unsupported flags or a plain access denial for the ignored read-only
	// attribute. Retrying still needs REPLACE_IF_EXISTS because the destination
	// is known to exist.
	if !unsupportedRenameSemantics(err) && !statusIs(err, windows.STATUS_ACCESS_DENIED) {
		return renameError(src, dst, err)
	}

	// Stage 2: drop POSIX semantics but keep IGNORE_READONLY_ATTRIBUTE.
	buf, err = buildRenameInfo(attr.RootDirectory, dst, windows.FILE_RENAME_REPLACE_IF_EXISTS|windows.FILE_RENAME_IGNORE_READONLY_ATTRIBUTE)
	if err != nil {
		return err
	}
	err = ntSetInformationFile(handle, &status, &buf[0], uint32(len(buf)), fileRenameInformationEx)
	if err == nil {
		return nil
	}
	if !unsupportedRenameSemantics(err) && !statusIs(err, windows.STATUS_ACCESS_DENIED) {
		return renameError(src, dst, err)
	}

	// Stage 3: the file system rejects FileRenameInformationEx itself. Use the
	// legacy FileRenameInformation class (10). Its first byte is the
	// ReplaceIfExists BOOLEAN, not the Ex flag word, so the only flag value it
	// understands is replacing the existing destination.
	buf, err = buildRenameInfo(attr.RootDirectory, dst, 1)
	if err != nil {
		return err
	}
	err = ntSetInformationFile(handle, &status, &buf[0], uint32(len(buf)), windows.FileRenameInformation)
	if err == nil {
		return nil
	}
	if !statusIs(err, windows.STATUS_ACCESS_DENIED) {
		return renameError(src, dst, err)
	}

	// Stage 4: legacy rename has no IGNORE_READONLY flag, so replacing a
	// read-only destination returns ACCESS_DENIED. Clear the attribute through a
	// handle opened relative to the same directory (never by path, and without
	// following a reparse point) and retry. The metadata handle is closed before
	// the retry: file systems that refuse to rename a file while another handle
	// to it is open would otherwise fail the retry with a sharing violation.
	// Only a failed retry restores the original attribute (through a fresh
	// handle); after a successful rename the destination name refers to the
	// replacement and must not be made read-only.
	original, attrErr := clearDestinationReadOnly(root, dst)
	if attrErr != nil {
		return renameError(src, dst, err)
	}
	retryErr := ntSetInformationFile(handle, &status, &buf[0], uint32(len(buf)), windows.FileRenameInformation)
	if retryErr != nil {
		renameErr := renameError(src, dst, retryErr)
		if restoreErr := restoreDestinationReadOnly(root, dst, original); restoreErr != nil {
			return &replaceRollbackError{errors.Join(renameErr, restoreErr)}
		}
		return renameErr
	}
	return nil
}

// fileRenameInformationEx is the FileRenameInformationEx information class
// (65); x/sys/windows exports only the legacy class.
const fileRenameInformationEx = 65

// renameInfo mirrors FILE_RENAME_INFORMATION and FILE_RENAME_INFORMATION_EX.
// The Ex class reads flags as a 32-bit word; the legacy class reads byte 0 as
// the ReplaceIfExists BOOLEAN, which is why the word is still correct there.
// RootDirectory is a HANDLE, so it must stay pointer-aligned on both 32-bit and
// 64-bit Windows; the flags word (4 bytes) is followed by natural padding.
type renameInfo struct {
	flags     uint32
	root      windows.Handle
	nameBytes uint32
	name      [1]uint16
}

// buildRenameInfo lays out a rename request buffer for name relative to root.
// The buffer is sized past the trailing [1]uint16 so the full UTF-16 name and
// its NUL terminator fit; nameBytes excludes the terminator, as the kernel
// expects.
func buildRenameInfo(root windows.Handle, name string, flags uint32) ([]byte, error) {
	dest, err := windows.UTF16FromString(name)
	if err != nil {
		return nil, err
	}
	var layout renameInfo
	size := max(int(unsafe.Sizeof(layout)), int(unsafe.Offsetof(layout.name))+len(dest)*2)
	buf := make([]byte, size)
	info := (*renameInfo)(unsafe.Pointer(&buf[0]))
	info.flags = flags
	info.root = root
	info.nameBytes = uint32(len(dest)-1) * 2
	copy(unsafe.Slice(&info.name[0], len(dest)), dest)
	return buf, nil
}

// fileBasicInfo mirrors FILE_BASIC_INFO, the buffer used by
// Get/SetFileInformationByHandleEx(FileBasicInfo). The explicit trailing
// padding keeps the layout at the kernel's 40 bytes on 32-bit Windows too,
// where Go would otherwise align int64 fields to only 4 bytes and truncate the
// buffer the API writes.
type fileBasicInfo struct {
	creationTime   int64
	lastAccessTime int64
	lastWriteTime  int64
	changeTime     int64
	fileAttributes uint32
	_              uint32
}

type destinationFileIdentity struct {
	volumeSerial uint32
	fileIndexHi  uint32
	fileIndexLo  uint32
}

type clearedDestinationAttrs struct {
	attributes uint32
	identity   destinationFileIdentity
}

// clearDestinationReadOnly removes FILE_ATTRIBUTE_READONLY from dst through a
// handle opened relative to root, so neither a reparse point nor a concurrent
// path rename can redirect the change. FILE_WRITE_ATTRIBUTES is requested
// because that is the access the attribute write requires, and SYNCHRONIZE is
// required by FILE_SYNCHRONOUS_IO_NONALERT. The handle is closed before the
// caller retries the rename: legacy file systems that refuse to rename a file
// while another handle to it is open would otherwise fail the retry with a
// sharing violation. The original attributes and volume/file identity are
// returned so a failed retry can verify the reopened handle still refers to
// the same file before restoring them; after a successful rename (or a
// concurrent replacement by another writer) the replacement must not be made
// read-only.
func clearDestinationReadOnly(root *os.Root, dst string) (clearedDestinationAttrs, error) {
	if !filepath.IsLocal(dst) || dst != filepath.Base(dst) {
		return clearedDestinationAttrs{}, os.ErrInvalid
	}
	dir, err := root.Open(".")
	if err != nil {
		return clearedDestinationAttrs{}, err
	}
	defer dir.Close()
	name, err := windows.NewNTUnicodeString(dst)
	if err != nil {
		return clearedDestinationAttrs{}, err
	}
	attr := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(dir.Fd()), ObjectName: name, Attributes: windows.OBJ_CASE_INSENSITIVE}
	attr.Length = uint32(unsafe.Sizeof(attr))
	var status windows.IO_STATUS_BLOCK
	var handle windows.Handle
	err = ntCreateFile(&handle, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES|windows.SYNCHRONIZE, &attr, &status, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		return clearedDestinationAttrs{}, attributeError(dst, err)
	}
	var fileInfo windows.ByHandleFileInformation
	if err := getFileInformationByHandle(handle, &fileInfo); err != nil {
		_ = ntCloseHandle(handle)
		return clearedDestinationAttrs{}, attributeError(dst, err)
	}
	id := destinationFileIdentity{
		volumeSerial: fileInfo.VolumeSerialNumber,
		fileIndexHi:  fileInfo.FileIndexHigh,
		fileIndexLo:  fileInfo.FileIndexLow,
	}
	var basic fileBasicInfo
	if err := getFileInformationByEx(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		_ = ntCloseHandle(handle)
		return clearedDestinationAttrs{}, attributeError(dst, err)
	}
	original := basic.fileAttributes
	cleared := original &^ windows.FILE_ATTRIBUTE_READONLY
	if cleared == 0 {
		// A zero attributes value means "leave the attributes unchanged".
		cleared = windows.FILE_ATTRIBUTE_NORMAL
	}
	payload := fileBasicInfo{fileAttributes: cleared}
	if err := setFileInformationByHandle(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&payload)), uint32(unsafe.Sizeof(payload))); err != nil {
		_ = ntCloseHandle(handle)
		return clearedDestinationAttrs{}, attributeError(dst, err)
	}
	if err := ntCloseHandle(handle); err != nil {
		return clearedDestinationAttrs{}, attributeError(dst, err)
	}
	return clearedDestinationAttrs{attributes: original, identity: id}, nil
}

// restoreDestinationReadOnly puts the attributes captured by
// clearDestinationReadOnly back through a fresh handle relative to root, only
// after confirming the reopened handle has the same volume serial number and
// file index. If another writer replaced or removed dst before rollback ran,
// the replacement is left untouched.
func restoreDestinationReadOnly(root *os.Root, dst string, saved clearedDestinationAttrs) error {
	if !filepath.IsLocal(dst) || dst != filepath.Base(dst) {
		return os.ErrInvalid
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	name, err := windows.NewNTUnicodeString(dst)
	if err != nil {
		return err
	}
	attr := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(dir.Fd()), ObjectName: name, Attributes: windows.OBJ_CASE_INSENSITIVE}
	attr.Length = uint32(unsafe.Sizeof(attr))
	var status windows.IO_STATUS_BLOCK
	var handle windows.Handle
	err = ntCreateFile(&handle, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES|windows.SYNCHRONIZE, &attr, &status, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		if statusIs(err, windows.STATUS_OBJECT_NAME_NOT_FOUND) || statusIs(err, windows.STATUS_OBJECT_PATH_NOT_FOUND) {
			return nil
		}
		return attributeError(dst, err)
	}
	defer ntCloseHandle(handle)
	var fileInfo windows.ByHandleFileInformation
	if err := getFileInformationByHandle(handle, &fileInfo); err != nil {
		return attributeError(dst, err)
	}
	current := destinationFileIdentity{
		volumeSerial: fileInfo.VolumeSerialNumber,
		fileIndexHi:  fileInfo.FileIndexHigh,
		fileIndexLo:  fileInfo.FileIndexLow,
	}
	if current != saved.identity {
		return nil
	}
	payload := fileBasicInfo{fileAttributes: saved.attributes}
	return attributeError(dst, setFileInformationByHandle(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&payload)), uint32(unsafe.Sizeof(payload))))
}

func normalizeWindowsLongPath(path string) (string, error) {
	if path == "" {
		return "", os.ErrInvalid
	}
	if strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) || strings.HasPrefix(path, `\??\`) {
		return path, nil
	}
	full, err := fullPathFn(path)
	if err != nil {
		return "", err
	}
	return addWindowsLongPathPrefix(full), nil
}

// RestoreNoClobber renames src to dst only when dst does not exist. The link is
// created atomically, so a file another process creates at dst after a separate
// existence check can never be overwritten. A file system without hard-link
// support falls back to MoveFileEx without MOVEFILE_REPLACE_EXISTING, which also
// fails when dst exists. Both paths are normalized to extended-length form
// before calling MoveFileEx so long paths remain supported on fallback volumes.
func RestoreNoClobber(src, dst string) error {
	if err := linkFileFn(src, dst); err == nil {
		return os.Remove(src)
	} else if !errors.Is(err, windows.ERROR_NOT_SUPPORTED) && !errors.Is(err, windows.ERROR_INVALID_FUNCTION) {
		return err
	}
	normSrc, err := normalizeWindowsLongPath(src)
	if err != nil {
		return &os.LinkError{Op: "restore", Old: src, New: dst, Err: err}
	}
	normDst, err := normalizeWindowsLongPath(dst)
	if err != nil {
		return &os.LinkError{Op: "restore", Old: src, New: dst, Err: err}
	}
	from, err := windows.UTF16PtrFromString(normSrc)
	if err != nil {
		return &os.LinkError{Op: "restore", Old: src, New: dst, Err: err}
	}
	to, err := windows.UTF16PtrFromString(normDst)
	if err != nil {
		return &os.LinkError{Op: "restore", Old: src, New: dst, Err: err}
	}
	if err := moveFileExFn(from, to, 0); err != nil {
		return &os.LinkError{Op: "restore", Old: src, New: dst, Err: err}
	}
	return nil
}

// RestoreNoClobberWithCopyCheckpoint publishes a synced staging file. Windows
// has an atomic no-replace move and does not need the copy checkpoint.
func RestoreNoClobberWithCopyCheckpoint(src, dst string, _ func(os.FileInfo) error) error {
	return RestoreNoClobber(src, dst)
}

// RestoreNoClobberWithCopyRecovery uses the atomic Windows move, so neither
// exclusive-copy callback is needed.
func RestoreNoClobberWithCopyRecovery(src, dst string, _ func() error, _ func(os.FileInfo) error) error {
	return RestoreNoClobber(src, dst)
}

func statusIs(err error, want windows.NTStatus) bool {
	nt, ok := err.(windows.NTStatus)
	return ok && nt == want
}

// unsupportedRenameSemantics reports whether a FileRenameInformationEx call
// failed because the file system does not support the requested rename flags
// or the information class itself.
func unsupportedRenameSemantics(err error) bool {
	nt, ok := err.(windows.NTStatus)
	if !ok {
		return false
	}
	switch nt {
	case windows.STATUS_INVALID_PARAMETER, windows.STATUS_NOT_SUPPORTED, windows.STATUS_INVALID_INFO_CLASS:
		return true
	}
	return false
}

func attributeError(name string, err error) error {
	if nt, ok := err.(windows.NTStatus); ok {
		err = nt.Errno()
	}
	if err != nil {
		return &os.PathError{Op: "attributes", Path: name, Err: err}
	}
	return nil
}

func removeError(name string, err error) error {
	if nt, ok := err.(windows.NTStatus); ok {
		err = nt.Errno()
	}
	if err != nil {
		return &os.PathError{Op: "remove", Path: name, Err: err}
	}
	return nil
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
