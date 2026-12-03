//go:build linux

package subtitle

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func asrDirCaseSensitivityOf(dir string) asrDirCaseSensitivity {
	const fsCasefoldFlag = 0x40000000 // FS_CASEFOLD_FL in Linux's <linux/fs.h>.
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrPermission) {
		return asrCaseUnknown
	}
	if err != nil {
		return asrCaseSensitive
	}
	defer unix.Close(fd)

	flags, err := unix.IoctlGetUint32(fd, unix.FS_IOC_GETFLAGS)
	if err != nil {
		// Filesystems that are case-insensitive by default but do not implement
		// FS_IOC_GETFLAGS (VFAT, exFAT, NTFS/ntfs3, CIFS, WSL2 drvfs) return
		// ENOTTY/EOPNOTSUPP/EINVAL here. Reporting "sensitive" would skip the
		// caller's os.SameFile fallback and misclassify them, so leave the
		// answer unknown instead.
		return asrCaseUnknown
	}
	if flags&fsCasefoldFlag != 0 {
		return asrCaseInsensitive
	}
	return asrCaseSensitive
}
