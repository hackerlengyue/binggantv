//go:build !windows

package epg

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openReadShareDelete opens path for reading without ever blocking on a
// non-regular file. On non-Windows platforms the default open flags already
// permit a concurrent unlink, but a blocking open of a FIFO (or a device) that
// replaced the guide after the preliminary stat would hang the caller while it
// holds the shared cache-directory lock. The descriptor is opened non-blocking
// and without following symlinks, rejected unless it is a regular file, and
// only then switched back to blocking I/O for the parser.
func openReadShareDelete(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = unix.Close(fd)
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EINVAL}
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("epg: guide %q is not a regular file", path)
	}
	// Clear O_NONBLOCK only after the object was confirmed regular, so a
	// FIFO or device can never reach the XMLTV parser and a regular file
	// behaves exactly like a plain blocking open.
	if err := unix.SetNonblock(fd, false); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func openEPGSidecarFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// fileIdentity uniquely identifies one filesystem object on this host without
// deferring lookups to a later pathname check.
type fileIdentity struct {
	dev uint64
	ino uint64
}

// captureFileIdentity eagerly reads the filesystem object identity at path
// without following symlinks. Absent paths report (zero, false, nil); any other
// stat failure returns a non-nil error.
func captureFileIdentity(path string) (fileIdentity, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fileIdentity{}, false, nil
	}
	if err != nil {
		return fileIdentity{}, false, err
	}
	id, err := fileIdentityFromInfo(info, path)
	if err != nil {
		return fileIdentity{}, false, err
	}
	return id, true, nil
}

func fileIdentityFromFile(file *os.File) (fileIdentity, error) {
	info, err := file.Stat()
	if err != nil {
		return fileIdentity{}, err
	}
	return fileIdentityFromInfo(info, file.Name())
}

func fileIdentityFromInfo(info os.FileInfo, path string) (fileIdentity, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileIdentity{}, fmt.Errorf("epg: missing stat identity for %q", path)
	}
	return fileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino)}, nil
}
