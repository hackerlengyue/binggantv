//go:build linux

package fileops

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// QueryDirCaseSensitivity queries Linux FS_IOC_GETFLAGS (FS_CASEFOLD_FL) on dir.
// Filesystems without FS_IOC_GETFLAGS support return DirCaseUnknown.
func QueryDirCaseSensitivity(dir string) (DirCaseSensitivity, error) {
	const fsCasefoldFlag = 0x40000000 // FS_CASEFOLD_FL in Linux <linux/fs.h>
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrPermission) {
		return DirCaseUnknown, err
	}
	if err != nil {
		return DirCaseSensitive, err
	}
	defer unix.Close(fd)

	flags, err := unix.IoctlGetUint32(fd, unix.FS_IOC_GETFLAGS)
	if err != nil {
		return DirCaseUnknown, err
	}
	if flags&fsCasefoldFlag != 0 {
		return DirCaseInsensitive, nil
	}
	return DirCaseSensitive, nil
}
