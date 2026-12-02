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
	if errors.Is(err, os.ErrPermission) {
		return asrCaseUnknown
	}
	if err == nil && flags&fsCasefoldFlag != 0 {
		return asrCaseInsensitive
	}
	return asrCaseSensitive
}
