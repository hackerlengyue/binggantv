//go:build freebsd || netbsd || openbsd || dragonfly

package player

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

func verifyPlatformDirSecurity(_ int, _ uint32) error {
	return nil
}

func platformDirIdentity(_ int, st *unix.Stat_t) (string, string, bool) {
	if st == nil || st.Gen == 0 {
		return "", "", false
	}
	return fmt.Sprintf("bsd:%d:%d:%d", uint64(st.Dev), uint64(st.Ino), uint64(st.Gen)), "", true
}

func renameNoReplaceAt(parentRoot *os.Root, oldName, newName string) error {
	if !isSafeSinglePathComponent(oldName) || !isSafeSinglePathComponent(newName) {
		return os.ErrInvalid
	}
	if _, err := parentRoot.Lstat(newName); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return os.ErrExist
		}
		return err
	}
	return parentRoot.Rename(oldName, newName)
}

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
