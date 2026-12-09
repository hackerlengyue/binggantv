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
	linkFileFn                 = linkFromHandle
	moveFileExFn               = windows.MoveFileEx
	fullPathFn                 = windows.FullPath
)

// rollbackFailureError marks an error whose rollback already failed. Retry
// must stop immediately: reopening the file cannot restore the original state
// (for example a read-only attribute that was cleared but could not be put
// back), so blind retries only repeat the damage.
type rollbackFailureError struct{ error }

func (e *rollbackFailureError) Unwrap() error { return e.error }

// Retry allows a scanner or another reader a bounded time to release a handle.
func Retry(change func() error) error {
	for delay := 10 * time.Millisecond; ; delay *= 2 {
		err := change()
		var rollback *rollbackFailureError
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
// The delete always runs through one handle opened relative to the parent
// directory: Go's path-based delete clears FILE_ATTRIBUTE_READONLY itself in
// its legacy fallback and, when that delete then fails, leaves the surviving
// file writable with no way for us to restore the original attribute. Owning
// the handle keeps the original attributes (and the rollback that puts them
// back) with this package.
func Remove(path string) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	return removeIn(root, filepath.Base(path))
}

func removeIn(root *os.Root, name string) error {
	return Retry(func() error { return removeThroughHandle(root, name) })
}

// removeThroughHandle deletes name through a handle opened relative to root.
// The handle never follows a reparse point and must name a regular file, so a
// directory, symlink or other non-thumbnail entry is refused rather than
// unlinked. The read-only attribute is captured from that same handle, which
// means the rollback below always sees the attributes the file actually had.
func removeThroughHandle(root *os.Root, name string) error {
	if !filepath.IsLocal(name) || name != filepath.Base(name) {
		return os.ErrInvalid
	}
	handle, err := openFileHandle(root, name, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES|windows.SYNCHRONIZE)
	if err != nil {
		return removeError(name, err)
	}
	defer func() { _ = ntCloseHandle(handle) }()
	return deleteThroughHandle(name, handle)
}

// openFileHandle opens name relative to root for access without following a
// reparse point, requiring a regular file. The FILE_WRITE_ATTRIBUTES access is
// required by the MS-FSA disposition check for
// FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE and by the legacy fallback that
// clears and restores the read-only bit; SYNCHRONIZE is required by
// FILE_SYNCHRONOUS_IO_NONALERT. Shared read/write/delete lets a scanner, an
// antivirus filter or another cache reader keep its own handle open.
func openFileHandle(root *os.Root, name string, access uint32) (windows.Handle, error) {
	if !filepath.IsLocal(name) || name != filepath.Base(name) {
		return 0, os.ErrInvalid
	}
	dir, err := root.Open(".")
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	ntName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	attr := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(dir.Fd()), ObjectName: ntName, Attributes: windows.OBJ_CASE_INSENSITIVE}
	attr.Length = uint32(unsafe.Sizeof(attr))
	var status windows.IO_STATUS_BLOCK
	var handle windows.Handle
	err = ntCreateFile(&handle, access, &attr, &status, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		return 0, err
	}
	return handle, nil
}

// deleteThroughHandle marks the file the handle refers to for deletion. It
// first uses POSIX disposition so a delete-sharing reader can keep reading
// after the name is unlinked. IGNORE_READONLY_ATTRIBUTE avoids an attribute
// change on file systems that support it. FAT32, exFAT, SMB shares and Windows < 10 1709
// reject that class or flag, so the legacy class is tried after clearing
// FILE_ATTRIBUTE_READONLY through this same handle; the original attributes are
// restored if the legacy delete still fails. Every failure path joins the
// errors that caused it, and a failed restore is marked as a rollback failure
// so Retry stops instead of reopening a file whose attribute state it can no
// longer recover.
func deleteThroughHandle(name string, handle windows.Handle) error {
	var status windows.IO_STATUS_BLOCK
	flags := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS | windows.FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE)
	err := ntSetInformationFile(handle, &status, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)), windows.FileDispositionInformationEx)
	if err == nil {
		return nil
	}
	if !unsupportedRenameSemantics(err) && !statusIs(err, windows.STATUS_ACCESS_DENIED) && !statusIs(err, windows.STATUS_CANNOT_DELETE) {
		return removeError(name, err)
	}
	var basic fileBasicInfo
	if infoErr := getFileInformationByEx(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); infoErr != nil {
		// The Ex disposition failure explains why the delete failed; the
		// attribute read explains why no rollback path was available.
		return errors.Join(removeError(name, err), removeError(name, infoErr))
	}
	original := basic.fileAttributes
	cleared := original&windows.FILE_ATTRIBUTE_READONLY != 0
	if cleared {
		payload := fileBasicInfo{fileAttributes: original &^ windows.FILE_ATTRIBUTE_READONLY}
		if payload.fileAttributes == 0 {
			payload.fileAttributes = windows.FILE_ATTRIBUTE_NORMAL
		}
		if setErr := setFileInformationByHandle(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&payload)), uint32(unsafe.Sizeof(payload))); setErr != nil {
			return errors.Join(removeError(name, err), removeError(name, setErr))
		}
	}
	var deleteFlag byte = 1
	if legacyErr := ntSetInformationFile(handle, &status, &deleteFlag, 1, windows.FileDispositionInformation); legacyErr != nil {
		if cleared {
			restore := fileBasicInfo{fileAttributes: original}
			if restoreErr := setFileInformationByHandle(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&restore)), uint32(unsafe.Sizeof(restore))); restoreErr != nil {
				// The file survives with its read-only attribute stripped: a
				// retry cannot restore what the failed rollback already lost.
				return &rollbackFailureError{errors.Join(removeError(name, legacyErr), restoreErr)}
			}
		}
		return removeError(name, legacyErr)
	}
	return nil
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
			return &rollbackFailureError{errors.Join(renameErr, restoreErr)}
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

func openDestinationAttrsHandle(root *os.Root, dst string) (windows.Handle, destinationFileIdentity, error) {
	if !filepath.IsLocal(dst) || dst != filepath.Base(dst) {
		return 0, destinationFileIdentity{}, os.ErrInvalid
	}
	dir, err := root.Open(".")
	if err != nil {
		return 0, destinationFileIdentity{}, err
	}
	defer dir.Close()
	name, err := windows.NewNTUnicodeString(dst)
	if err != nil {
		return 0, destinationFileIdentity{}, err
	}
	attr := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(dir.Fd()), ObjectName: name, Attributes: windows.OBJ_CASE_INSENSITIVE}
	attr.Length = uint32(unsafe.Sizeof(attr))
	var status windows.IO_STATUS_BLOCK
	var handle windows.Handle
	err = ntCreateFile(&handle, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES|windows.SYNCHRONIZE, &attr, &status, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		return 0, destinationFileIdentity{}, err
	}
	var fileInfo windows.ByHandleFileInformation
	if err := getFileInformationByHandle(handle, &fileInfo); err != nil {
		_ = ntCloseHandle(handle)
		return 0, destinationFileIdentity{}, err
	}
	id := destinationFileIdentity{
		volumeSerial: fileInfo.VolumeSerialNumber,
		fileIndexHi:  fileInfo.FileIndexHigh,
		fileIndexLo:  fileInfo.FileIndexLow,
	}
	return handle, id, nil
}

// clearDestinationReadOnly removes FILE_ATTRIBUTE_READONLY from dst through a
// handle opened relative to root, closing the handle before returning so the
// retry rename never hits a sharing violation on legacy filesystems.
func clearDestinationReadOnly(root *os.Root, dst string) (clearedDestinationAttrs, error) {
	handle, id, err := openDestinationAttrsHandle(root, dst)
	if err != nil {
		if errors.Is(err, os.ErrInvalid) {
			return clearedDestinationAttrs{}, err
		}
		return clearedDestinationAttrs{}, attributeError(dst, err)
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
// file index.
func restoreDestinationReadOnly(root *os.Root, dst string, saved clearedDestinationAttrs) error {
	handle, current, err := openDestinationAttrsHandle(root, dst)
	if err != nil {
		if errors.Is(err, os.ErrInvalid) {
			return err
		}
		if statusIs(err, windows.STATUS_OBJECT_NAME_NOT_FOUND) || statusIs(err, windows.STATUS_OBJECT_PATH_NOT_FOUND) {
			return nil
		}
		return attributeError(dst, err)
	}
	defer ntCloseHandle(handle)
	if current != saved.identity {
		return nil
	}
	payload := fileBasicInfo{fileAttributes: saved.attributes}
	return attributeError(dst, setFileInformationByHandle(handle, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&payload)), uint32(unsafe.Sizeof(payload))))
}

// NormalizeWindowsLongPath expands path to an absolute Windows path and adds
// the \\?\ (or \\?\UNC\) extended-length prefix when needed, preserving paths
// that already carry a device or NT namespace prefix. When alwaysPrefixUNC is
// true, every resolved UNC share receives the \\?\UNC\ prefix regardless of
// length.
func NormalizeWindowsLongPath(path string, alwaysPrefixUNC bool) (string, error) {
	if path == "" {
		return "", os.ErrInvalid
	}
	if WindowsPathHasDevicePrefix(path) {
		return path, nil
	}
	full, err := fullPathFn(path)
	if err != nil {
		return "", err
	}
	if WindowsPathHasDevicePrefix(full) {
		return full, nil
	}
	if alwaysPrefixUNC && strings.HasPrefix(full, `\\`) {
		return `\\?\UNC\` + full[2:], nil
	}
	return addWindowsLongPathPrefix(full), nil
}

func normalizeWindowsLongPath(path string) (string, error) {
	return NormalizeWindowsLongPath(path, false)
}

// RenameNoReplace atomically moves src to dst with MoveFileEx without
// MOVEFILE_REPLACE_EXISTING so an existing destination is never overwritten.
func RenameNoReplace(src, dst string) error {
	srcPath, err := NormalizeWindowsLongPath(src, true)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	dstPath, err := NormalizeWindowsLongPath(dst, true)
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

// RestoreNoClobber renames src to dst only when dst does not exist. The link is
// created atomically, so a file another process creates at dst after a separate
// existence check can never be overwritten. A file system without hard-link
// support falls back to MoveFileEx without MOVEFILE_REPLACE_EXISTING, which also
// fails when dst exists. Both paths are normalized to extended-length form
// before calling MoveFileEx so long paths remain supported on fallback volumes.
func RestoreNoClobber(src, dst string) error {
	srcRoot, err := os.OpenRoot(filepath.Dir(src))
	if err != nil {
		return &os.LinkError{Op: "restore", Old: src, New: dst, Err: err}
	}
	defer srcRoot.Close()

	name := filepath.Base(src)
	var handle windows.Handle
	err = Retry(func() error {
		var openErr error
		handle, openErr = openFileHandle(srcRoot, name, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES|windows.SYNCHRONIZE)
		return removeError(src, openErr)
	})
	if err != nil {
		return &os.LinkError{Op: "restore", Old: src, New: dst, Err: err}
	}
	// Keep the source handle open through publication and cleanup so its file
	// identity cannot be reused even if another writer removes both names.
	defer func() {
		if handle != 0 {
			_ = ntCloseHandle(handle)
		}
	}()
	linked, err := regularFileIdentity(handle)
	if err != nil {
		return &os.LinkError{Op: "restore", Old: src, New: dst, Err: err}
	}
	err = Retry(func() error { return linkFileFn(handle, dst) })
	if err == nil {
		err = Retry(func() error { return removeIfIdentity(srcRoot, name, linked) })
		if err != nil && !os.IsNotExist(err) {
			return &os.LinkError{Op: "restore", Old: src, New: dst, Err: err}
		}
		return nil
	}
	if !errors.Is(err, windows.ERROR_NOT_SUPPORTED) && !errors.Is(err, windows.ERROR_INVALID_FUNCTION) {
		return &os.LinkError{Op: "restore", Old: src, New: dst, Err: err}
	}
	_ = ntCloseHandle(handle)
	handle = 0
	return moveRestoreNoClobber(src, dst)
}

func linkFromHandle(handle windows.Handle, dst string) error {
	dir, err := os.Open(filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer dir.Close()
	// FILE_LINK_INFORMATION uses the same layout as FILE_RENAME_INFORMATION.
	// Its initial ReplaceIfExists field is false and the name is relative
	// to the open destination directory.
	buf, err := buildRenameInfo(windows.Handle(dir.Fd()), filepath.Base(dst), 0)
	if err != nil {
		return err
	}
	const fileLinkInformation = 11
	var status windows.IO_STATUS_BLOCK
	err = ntSetInformationFile(handle, &status, &buf[0], uint32(len(buf)), fileLinkInformation)
	if statusIs(err, windows.STATUS_INVALID_INFO_CLASS) || statusIs(err, windows.STATUS_NOT_IMPLEMENTED) {
		return windows.ERROR_NOT_SUPPORTED
	}
	if statusIs(err, windows.STATUS_OBJECT_NAME_COLLISION) {
		return os.ErrExist
	}
	if nt, ok := err.(windows.NTStatus); ok {
		return nt.Errno()
	}
	return err
}

func moveRestoreNoClobber(src, dst string) error {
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
	if err := Retry(func() error { return moveFileExFn(from, to, 0) }); err != nil {
		return &os.LinkError{Op: "restore", Old: src, New: dst, Err: err}
	}
	return nil
}

// removeIfIdentity opens name relative to root for deletion, verifies through
// that exact handle that it still names the linked file, and deletes through
// the same handle. A name now holding a different file is left untouched, and
// a name that cannot be verified (a directory, or a handle whose identity
// cannot be read) is skipped: this cleanup is optional once dst is published.
func removeIfIdentity(root *os.Root, name string, linked destinationFileIdentity) error {
	handle, err := openFileHandle(root, name, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES|windows.SYNCHRONIZE)
	if err != nil {
		if statusIs(err, windows.STATUS_FILE_IS_A_DIRECTORY) {
			return nil
		}
		return removeError(name, err)
	}
	defer func() { _ = ntCloseHandle(handle) }()
	current, err := regularFileIdentity(handle)
	if err != nil || current != linked {
		return nil
	}
	return deleteThroughHandle(name, handle)
}

func regularFileIdentity(handle windows.Handle) (destinationFileIdentity, error) {
	var info windows.ByHandleFileInformation
	if err := getFileInformationByHandle(handle, &info); err != nil {
		return destinationFileIdentity{}, err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return destinationFileIdentity{}, os.ErrInvalid
	}
	return destinationFileIdentity{
		volumeSerial: info.VolumeSerialNumber,
		fileIndexHi:  info.FileIndexHigh,
		fileIndexLo:  info.FileIndexLow,
	}, nil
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
