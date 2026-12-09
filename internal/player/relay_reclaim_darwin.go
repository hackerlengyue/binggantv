//go:build darwin

package player

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/unix"

	"binggantv/internal/store/fileops"
)

// verifyPlatformDirSecurity verifies macOS-specific filesystem and extended ACL
// security on an open directory FD:
//  1. Must reside on a local ownership-enforcing mount (MNT_LOCAL set,
//     MNT_IGNORE_OWNERSHIP clear).
//  2. Must carry no extended ACL allow entry granting access to any group or
//     user other than ownerUID (or root).
func verifyPlatformDirSecurity(fd int, ownerUID uint32) error {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return err
	}
	if fs.Flags&unix.MNT_LOCAL == 0 {
		return errors.New("directory does not reside on a local filesystem")
	}
	if fs.Flags&unix.MNT_IGNORE_OWNERSHIP != 0 {
		return errors.New("directory resides on a volume with ownership disabled")
	}
	if !fileops.DarwinFDACLIsPrivateForOwner(fd, ownerUID) {
		return errors.New("directory carries a non-owner extended ACL")
	}
	return nil
}

// platformDirIdentity returns a persistent generation-distinguishing directory
// identity on macOS. It requires either a non-zero inode generation (st.Gen) or
// an APFS volume (whose 64-bit object IDs st.Ino are monotonic and non-reused)
// with a valid birth time (st.Btim.Sec > 0). Non-APFS filesystems with st.Gen == 0
// return hasPersistentGen=false while exposing any prior birth-time-only ID in
// extraLegacyID so marked pre-upgrade sessions are still reclaimed cleanly.
func platformDirIdentity(fd int, st *unix.Stat_t) (dirID string, extraLegacyID string, hasPersistentGen bool) {
	if st == nil {
		return "", "", false
	}
	formatted := fmt.Sprintf("darwin:%d:%d:%d:%d:%d", uint64(st.Dev), uint64(st.Ino), uint64(st.Gen), st.Btim.Sec, st.Btim.Nsec)
	if st.Gen == 0 {
		if st.Btim.Sec <= 0 {
			return "", "", false
		}
		var fs unix.Statfs_t
		if err := unix.Fstatfs(fd, &fs); err != nil {
			return "", formatted, false
		}
		if unix.ByteSliceToString(fs.Fstypename[:]) != "apfs" {
			return "", formatted, false
		}
	}
	return formatted, "", true
}

// renameNoReplaceAt atomically renames oldName to newName within parentRoot
// using Darwin's RENAME_EXCL flag so an existing destination is never
// overwritten.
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
		err = unix.RenameatxNp(fd, oldName, fd, newName, unix.RENAME_EXCL)
		runtime.KeepAlive(dirFile)
		if !errors.Is(err, unix.EINTR) {
			if errors.Is(err, unix.ENOENT) {
				return os.ErrNotExist
			}
			if errors.Is(err, unix.EEXIST) {
				return os.ErrExist
			}
			return err
		}
	}
}

// renameNoReplaceIntoDir atomically moves srcName in srcRoot into the pinned
// directory dstDir as dstName using Darwin's RENAME_EXCL flag.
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
		err = unix.RenameatxNp(srcFD, srcName, dstFD, dstName, unix.RENAME_EXCL)
		runtime.KeepAlive(srcDirFile)
		runtime.KeepAlive(dstDir.file)
		if !errors.Is(err, unix.EINTR) {
			if errors.Is(err, unix.ENOENT) {
				return os.ErrNotExist
			}
			if errors.Is(err, unix.EEXIST) {
				return os.ErrExist
			}
			return err
		}
	}
}
