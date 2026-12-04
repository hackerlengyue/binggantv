//go:build linux

package player

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// linuxFSIOCGetVersion is Linux's FS_IOC_GETVERSION = _IOR('v', 1, long).
const linuxFSIOCGetVersion = uintptr(0x80007601) | (unsafe.Sizeof(uintptr(0)) << 16)

func verifyPlatformDirSecurity(_ int, _ uint32) error {
	return nil
}

// platformDirIdentity returns a persistent generation-distinguishing directory
// identity using FS_IOC_GETVERSION (optionally enriched with statx birth time).
// Timestamps alone never suffice for markerless deletion: when FS_IOC_GETVERSION
// fails (for example on tmpfs), hasPersistentGen is false, while any prior
// birth-time-only ID is returned as extraLegacyID so already-marked sessions
// from earlier builds are still reclaimed cleanly when .kankan-hls.id matches.
func platformDirIdentity(fd int, st *unix.Stat_t) (dirID string, extraLegacyID string, hasPersistentGen bool) {
	if st == nil {
		return "", "", false
	}
	var stx unix.Statx_t
	var bSec int64
	var bNsec uint32
	if stxErr := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_INO|unix.STATX_BTIME, &stx); stxErr == nil &&
		(stx.Mask&unix.STATX_BTIME) != 0 && stx.Btime.Sec > 0 {
		bSec = stx.Btime.Sec
		bNsec = stx.Btime.Nsec
		extraLegacyID = fmt.Sprintf("linux:%d:%d:0:%d:%d", uint64(st.Dev), uint64(st.Ino), bSec, bNsec)
	}

	var gen uint64
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), linuxFSIOCGetVersion, uintptr(unsafe.Pointer(&gen)))
	if errno != 0 || gen == 0 {
		return "", extraLegacyID, false
	}
	return fmt.Sprintf("linux:%d:%d:%d:%d:%d", uint64(st.Dev), uint64(st.Ino), gen, bSec, bNsec), extraLegacyID, true
}

// renameNoReplaceAt atomically renames oldName to newName within parentRoot
// using Linux's RENAME_NOREPLACE flag so an existing destination is never
// overwritten. On filesystems that do not support RENAME_NOREPLACE, falls back
// after verifying newName does not exist inside the verified private namespace.
func renameNoReplaceAt(parentRoot *os.Root, oldName, newName string) error {
	if !isSafeSinglePathComponent(oldName) || !isSafeSinglePathComponent(newName) {
		return os.ErrInvalid
	}
	dirFile, err := parentRoot.Open(".")
	if err != nil {
		return err
	}
	defer dirFile.Close()
	fd := int(dirFile.Fd())
	for {
		err = unix.Renameat2(fd, oldName, fd, newName, unix.RENAME_NOREPLACE)
		runtime.KeepAlive(dirFile)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err == nil {
			return nil
		}
		if errors.Is(err, unix.ENOENT) {
			return os.ErrNotExist
		}
		if errors.Is(err, unix.EEXIST) {
			return os.ErrExist
		}
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) {
			if _, statErr := parentRoot.Lstat(newName); !errors.Is(statErr, os.ErrNotExist) {
				if statErr == nil {
					return os.ErrExist
				}
				return statErr
			}
			return parentRoot.Rename(oldName, newName)
		}
		return err
	}
}

// renameNoReplaceIntoDir atomically moves srcName in srcRoot into the pinned
// directory dstDir as dstName using Linux's RENAME_NOREPLACE flag.
func renameNoReplaceIntoDir(srcRoot *os.Root, srcName string, dstDir *pinnedSessionDir, dstName string) error {
	if dstDir == nil || dstDir.file == nil || !isSafeSinglePathComponent(srcName) || !isSafeSinglePathComponent(dstName) {
		return os.ErrInvalid
	}
	srcDirFile, err := srcRoot.Open(".")
	if err != nil {
		return err
	}
	defer srcDirFile.Close()
	srcFD := int(srcDirFile.Fd())
	dstFD := int(dstDir.file.Fd())
	for {
		err = unix.Renameat2(srcFD, srcName, dstFD, dstName, unix.RENAME_NOREPLACE)
		runtime.KeepAlive(srcDirFile)
		runtime.KeepAlive(dstDir.file)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err == nil {
			return nil
		}
		if errors.Is(err, unix.ENOENT) {
			return os.ErrNotExist
		}
		if errors.Is(err, unix.EEXIST) {
			return os.ErrExist
		}
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) {
			var st unix.Stat_t
			statErr := unix.Fstatat(dstFD, dstName, &st, unix.AT_SYMLINK_NOFOLLOW)
			runtime.KeepAlive(dstDir.file)
			if statErr == nil {
				return os.ErrExist
			}
			if !errors.Is(statErr, unix.ENOENT) {
				return statErr
			}
			err = unix.Renameat(srcFD, srcName, dstFD, dstName)
			runtime.KeepAlive(srcDirFile)
			runtime.KeepAlive(dstDir.file)
			if errors.Is(err, unix.ENOENT) {
				return os.ErrNotExist
			}
			return err
		}
		return err
	}
}
