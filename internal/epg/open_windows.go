//go:build windows

package epg

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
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

// fileRenameInfo mirrors Windows' FILE_RENAME_INFO. The first four bytes hold
// the union of BOOLEAN ReplaceIfExists and DWORD Flags. On amd64 and arm64 the
// pointer is aligned at offset 8, FileNameLength is at 16, and FileName is at 20.
type fileRenameInfo struct {
	Flags          uint32
	RootDirectory  windows.Handle
	FileNameLength uint32
	FileName       [1]uint16
}

// winRenameAttempts and winRenameRetryDelay bound how long replaceFile keeps
// retrying a rename that lost a race with a transient handle.
const (
	winRenameAttempts    = 6
	winRenameRetryDelay  = 10 * time.Millisecond
	winRenameMaxBackoff  = 160 * time.Millisecond
	winRenameFallbackExt = ".replaced-"
)

// replaceFile publishes src at dst, replacing any existing entry.
//
// A plain MoveFileEx fails with ERROR_ACCESS_DENIED when another handle has dst
// open without FILE_SHARE_DELETE, and readDisk keeps guides open for as long as
// their XMLTV is being parsed, so a refresh racing a warmup used to leave the
// old guide on disk. The primary path therefore renames through a handle opened
// with DELETE, using FileRenameInfoEx with POSIX semantics so the old name is
// retired immediately instead of lingering as a "deleted" name. Where that class
// is unavailable (pre-1709 builds, some network and non-NTFS volumes) the
// fallback moves dst aside to a unique sibling name, which only needs
// FILE_SHARE_DELETE on the reader's handle, and then renames src into place.
func replaceFile(src, dst string) error {
	var err error
	for attempt := 0; attempt < winRenameAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(winRenameBackoff(attempt))
		}
		var retry bool
		err, retry = tryReplaceFile(src, dst)
		if err == nil {
			return nil
		}
		if !retry {
			break
		}
	}
	return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
}

// tryReplaceFile renames src to dst through a DELETE-capable handle with
// FileRenameInfoEx and POSIX semantics so an existing dst is replaced even while
// it is open. The handle is opened without FILE_SHARE_WRITE so the rename cannot
// race a writer appending to the staged file.
func tryReplaceFile(src, dst string) (err error, retry bool) {
	srcPath, err := winLongPath(src)
	if err != nil {
		return err, false
	}
	dstPath, err := winLongPath(dst)
	if err != nil {
		return err, false
	}
	name, err := windows.UTF16FromString(dstPath)
	if err != nil {
		return err, false
	}
	srcPtr, err := syscall.UTF16PtrFromString(srcPath)
	if err != nil {
		return err, false
	}
	handle, err := windows.CreateFile(
		srcPtr,
		windows.DELETE|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return err, winRenameTransient(err)
	}
	defer windows.CloseHandle(handle)

	const flags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS
	err = setFileRenameInfo(handle, name, windows.FileRenameInfoEx, flags)
	if winRenameCanMoveAside(err) {
		return replaceFileAside(handle, dst, dstPath, name)
	}
	return err, winRenameTransient(err)
}

func setFileRenameInfo(handle windows.Handle, name []uint16, class, flags uint32) error {
	const (
		nameOffset = int(unsafe.Offsetof(fileRenameInfo{}.FileName))
		unitBytes  = int(unsafe.Sizeof(uint16(0)))
		structSize = int(unsafe.Sizeof(fileRenameInfo{}))
	)
	// Include the complete UTF-16 name in the buffer. The length field counts
	// bytes and excludes the terminating NUL.
	bufferSize := max(structSize, nameOffset+len(name)*unitBytes)
	buffer := make([]byte, bufferSize)
	info := (*fileRenameInfo)(unsafe.Pointer(&buffer[0]))
	info.Flags = flags
	info.FileNameLength = uint32((len(name) - 1) * unitBytes)
	copy(unsafe.Slice((*uint16)(unsafe.Pointer(&buffer[nameOffset])), len(name)), name)
	return windows.SetFileInformationByHandle(handle, class, &buffer[0], uint32(bufferSize))
}

// replaceFileAside replaces dst with src by first moving dst out of the way to a
// unique sibling name. Moving the destination only requires its open handles to
// share delete access, so this works where FileRenameInfoEx is unavailable. The
// moved-aside copy is removed on a best-effort basis: a reader that still holds
// it open keeps the name alive until it closes, and the file lives in the cache
// directory, which the pruner and ClearCache both sweep for entry names.
func replaceFileAside(handle windows.Handle, dst, dstPath string, name []uint16) (err error, retry bool) {
	aside, err := winUniqueSibling(dst)
	if err != nil {
		return err, false
	}
	hadDst := false
	if info, statErr := os.Lstat(dst); statErr == nil {
		if info.IsDir() {
			return windows.ERROR_ACCESS_DENIED, false
		}
		err := winMoveFileNoReplace(dstPath, aside)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err, winRenameTransient(err)
		}
		hadDst = err == nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr, winRenameTransient(statErr)
	}
	// Use the staged file's existing handle. A concurrent publisher may have
	// filled the gap left by the move, so publish and roll back without replacing.
	if err := setFileRenameInfo(handle, name, windows.FileRenameInfo, 0); err != nil {
		if hadDst {
			if restoreErr := winMoveFileNoReplace(aside, dstPath); restoreErr != nil {
				// Preserve the displaced file and surface its path if rollback fails.
				return errors.Join(err, &os.LinkError{Op: "restore", Old: aside, New: dst, Err: restoreErr}), false
			}
		}
		return err, winRenameTransient(err)
	}
	if hadDst {
		_ = os.Remove(aside)
	}
	return nil, false
}

func winMoveFileNoReplace(src, dst string) error {
	srcp, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	dstp, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(srcp, dstp, 0)
}

// winUniqueSibling builds a sibling name scoped to the cache key, including
// when the destination is a sidecar. The move refuses any existing name.
func winUniqueSibling(path string) (string, error) {
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	dir, base := filepath.Dir(path), filepath.Base(path)
	if key, ok := guideSidecarKey(base); ok {
		base = key
	}
	return winLongPath(filepath.Join(dir, base+winRenameFallbackExt+hex.EncodeToString(random[:])))
}

// winLongPath applies the same prefixing rules the share-delete openers use so a
// rename can reach paths past MAX_PATH.
func winLongPath(path string) (string, error) {
	if strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) || strings.HasPrefix(path, `\??\`) {
		return path, nil
	}
	full, err := syscall.FullPath(path)
	if err != nil {
		return "", &os.PathError{Op: "rename", Path: path, Err: err}
	}
	if strings.HasPrefix(full, `\\`) {
		return `\\?\UNC\` + full[2:], nil
	}
	return `\\?\` + full, nil
}

// winRenameBackoff spreads retries of a rename that raced another handle.
func winRenameBackoff(attempt int) time.Duration {
	delay := winRenameRetryDelay
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= winRenameMaxBackoff {
			return winRenameMaxBackoff
		}
	}
	return delay
}

// winRenameTransient reports a failure that another handle closing can clear.
func winRenameTransient(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_DELETE_PENDING) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

// winRenameCanMoveAside covers unsupported classes or flags and rename errors
// that can occur when a filesystem refuses to replace an open destination.
func winRenameCanMoveAside(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_PARAMETER) ||
		errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION) ||
		errors.Is(err, windows.ERROR_CALL_NOT_IMPLEMENTED) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
