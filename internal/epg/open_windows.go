//go:build windows

package epg

import (
	"encoding/binary"
	"errors"
	"os"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// openReadShareDelete opens path for reading with FILE_SHARE_DELETE. Go's
// os.Open on Windows shares only read and write access, so a cached guide that
// is being parsed cannot be deleted (or replaced) by the disk-cache pruner.
// Sharing delete keeps warmup reads from blocking eviction and refresh.
//
// The open never follows a final-component reparse point: the guide cache
// captures the target's identity before opening (cache.go), so following a
// symlink or mount point here would let the handle refer to a different object
// than the one that was validated. openReadShareDeleteWithFlags rejects any
// non-regular, non-disk handle before returning it.
func openReadShareDelete(path string) (*os.File, error) {
	return openReadShareDeleteWithFlags(path, syscall.FILE_ATTRIBUTE_NORMAL|syscall.FILE_FLAG_OPEN_REPARSE_POINT)
}

func openEPGSidecarFile(path string) (*os.File, error) {
	return openReadShareDeleteWithFlags(path, syscall.FILE_ATTRIBUTE_NORMAL|syscall.FILE_FLAG_OPEN_REPARSE_POINT)
}

// fileIdentity eagerly captures a Windows volume serial number and file ID
// from an open handle. The identity comes from FILE_ID_INFO (a 64-bit volume
// serial and 128-bit file ID) so two distinct objects can never compare equal
// merely because a filesystem reports the legacy 64-bit index, which ReFS may
// return as the 0xFFFFFFFF/0xFFFFFFFF sentinel for every file. Go's path-based
// os.Lstat defers reading the file ID until os.SameFile, which can otherwise
// reopen a later replacement at the same path; this type is captured eagerly.
type fileIdentity struct {
	volumeSerialNumber uint64
	fileID             [16]byte
}

// windowsFileIDInfo mirrors the FILE_ID_INFO structure filled by
// GetFileInformationByHandleEx(FileIdInfo).
type windowsFileIDInfo struct {
	VolumeSerialNumber uint64
	FileID             [16]byte
}

// errFileIdentityUnsupported reports that the filesystem cannot supply an
// identity that reliably distinguishes two objects. Callers fail closed.
var errFileIdentityUnsupported = errors.New("epg: filesystem cannot supply a reliable file identity")

// fileIdentityFromHandle captures the robust identity of one open handle. The
// legacy GetFileInformationByHandle fallback is used only when the filesystem
// reports that FileIdInfo is unsupported or invalid, and even then a ReFS
// sentinel or an all-zero index is rejected instead of accepted as an identity.
func fileIdentityFromHandle(handle windows.Handle) (fileIdentity, error) {
	var info windowsFileIDInfo
	err := windows.GetFileInformationByHandleEx(
		handle, windows.FileIdInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)),
	)
	if err == nil {
		if info.FileID == ([16]byte{}) {
			return fileIdentity{}, errFileIdentityUnsupported
		}
		return fileIdentity{volumeSerialNumber: info.VolumeSerialNumber, fileID: info.FileID}, nil
	}
	if !windowsFileIDFallbackAllowed(err) {
		return fileIdentity{}, err
	}
	var legacy windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &legacy); err != nil {
		return fileIdentity{}, err
	}
	if !legacyFileIDReliable(legacy) {
		// ReFS can report the 0xFFFFFFFF/0xFFFFFFFF sentinel (or an all-zero
		// index) for every object through the legacy 64-bit API. Comparing
		// those values would equate distinct files, so fail closed.
		return fileIdentity{}, errFileIdentityUnsupported
	}
	var identity fileIdentity
	identity.volumeSerialNumber = uint64(legacy.VolumeSerialNumber)
	binary.LittleEndian.PutUint32(identity.fileID[8:12], legacy.FileIndexHigh)
	binary.LittleEndian.PutUint32(identity.fileID[12:16], legacy.FileIndexLow)
	return identity, nil
}

// windowsFileIDFallbackAllowed reports whether FileIdInfo failed because the
// filesystem does not implement it rather than because the handle is invalid.
func windowsFileIDFallbackAllowed(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_FUNCTION) ||
		errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_PARAMETER)
}

// legacyFileIDReliable rejects the legacy values that cannot distinguish two
// objects: an all-zero index (even when a volume serial number is present,
// mirroring the FILE_ID_INFO zero-ID check) and the ReFS sentinel.
func legacyFileIDReliable(info windows.ByHandleFileInformation) bool {
	if info.FileIndexHigh == 0 && info.FileIndexLow == 0 {
		return false
	}
	if info.FileIndexHigh == 0xFFFFFFFF && info.FileIndexLow == 0xFFFFFFFF {
		return false
	}
	return true
}

func captureFileIdentity(path string) (fileIdentity, bool, error) {
	longPath, err := windowsLongPath(path)
	if err != nil {
		return fileIdentity{}, false, &os.PathError{Op: "open", Path: path, Err: err}
	}
	pathp, err := windows.UTF16PtrFromString(longPath)
	if err != nil {
		return fileIdentity{}, false, err
	}
	handle, err := windows.CreateFile(
		pathp,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		pathErr := &os.PathError{Op: "open", Path: path, Err: err}
		if errors.Is(pathErr, os.ErrNotExist) {
			return fileIdentity{}, false, nil
		}
		return fileIdentity{}, false, pathErr
	}
	defer windows.CloseHandle(handle)
	identity, err := fileIdentityFromHandle(handle)
	if err != nil {
		return fileIdentity{}, false, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	return identity, true, nil
}

func fileIdentityFromFile(file *os.File) (fileIdentity, error) {
	identity, err := fileIdentityFromHandle(windows.Handle(file.Fd()))
	runtime.KeepAlive(file)
	if err != nil {
		return fileIdentity{}, err
	}
	return identity, nil
}

func windowsLongPath(path string) (string, error) {
	if strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) || strings.HasPrefix(path, `\??\`) {
		return path, nil
	}
	full, err := syscall.FullPath(path)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(full, `\\`) {
		return `\\?\UNC\` + full[2:], nil
	}
	if len(full) >= 248 {
		return `\\?\` + full, nil
	}
	return full, nil
}

func openReadShareDeleteWithFlags(path string, flags uint32) (*os.File, error) {
	longPath, err := windowsLongPath(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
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
	if err := requireRegularDiskHandle(windows.Handle(handle)); err != nil {
		_ = syscall.CloseHandle(handle)
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(handle), path)
	if file == nil {
		_ = syscall.CloseHandle(handle)
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EINVAL}
	}
	return file, nil
}

// errEPGNotRegularDisk reports a handle that is not a regular file stored on a
// disk volume. The guide parser may only read such handles: a reparse point
// opened with FILE_FLAG_OPEN_REPARSE_POINT is the link itself (not the target
// whose identity was validated), and a directory, pipe, or device has no guide
// bytes to parse.
var errEPGNotRegularDisk = errors.New("epg: guide path is not a regular file on disk")

// requireRegularDiskHandle verifies an opened handle before it can be read as a
// cached guide. GetFileType rejects pipes, character devices, and console
// handles; the attributes reject directories and reparse points (symlinks,
// junction points, mount points) that the OPEN_REPARSE_POINT open returned
// instead of following.
func requireRegularDiskHandle(handle windows.Handle) error {
	fileType, err := windows.GetFileType(handle)
	if err != nil {
		return err
	}
	if fileType != windows.FILE_TYPE_DISK {
		return errEPGNotRegularDisk
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		return errEPGNotRegularDisk
	}
	return nil
}
