//go:build darwin

package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// darwinPCCaseSensitive is Darwin's _PC_CASE_SENSITIVE from <sys/unistd.h> (stable kernel ABI = 11).
	darwinPCCaseSensitive = 11
	// darwinMaxPathLen is Darwin's MAXPATHLEN / PATH_MAX from <sys/param.h> (1024 bytes),
	// the fixed buffer size expected by fcntl(fd, F_GETPATH, buf).
	darwinMaxPathLen = 1024
)

var darwinPathconfFn = unix.Pathconf

func dirIsCaseInsensitive(dir string) bool {
	for cur := dir; ; {
		val, err := darwinPathconfFn(cur, darwinPCCaseSensitive)
		if err == nil {
			switch {
			case val == 1:
				return false
			case val == 0:
				return true
			default:
				// POSIX pathconf returns -1 with errno=0 when _PC_CASE_SENSITIVE
				// is unsupported/indeterminate on the mount (e.g., SMB, exFAT, FUSE).
				// Never interpret -1 as case-sensitive; probe the directory safely.
				return probeDirCaseInsensitive(cur, true)
			}
		}
		if !errors.Is(err, unix.ENOENT) {
			return probeDirCaseInsensitive(cur, true)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return probeDirCaseInsensitive(cur, true)
		}
		cur = parent
	}
}

func dirIsNFDInsensitive(_ string) bool {
	return true
}

// canonicalOnDiskBase returns the kernel-canonical on-disk basename for an existing
// non-symlink dbPath via Darwin's F_GETPATH, unifying case and Unicode normalization
// (e.g. APFS NFC/NFD or Greek Sigma variants) to the exact stored dentry spelling.
// If dbPath does not exist yet or is a symlink (ELOOP), it falls back to filepath.Base(dbPath).
func canonicalOnDiskBase(dbPath string) string {
	base := filepath.Base(dbPath)
	fd, err := unix.Open(dbPath, unix.O_EVTONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) {
			return base
		}
		fd, err = unix.Open(dbPath, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return base
		}
	}
	defer unix.Close(fd)

	var buf [darwinMaxPathLen]byte
	if _, _, errno := unix.Syscall(unix.SYS_FCNTL, uintptr(fd), unix.F_GETPATH, uintptr(unsafe.Pointer(&buf[0]))); errno != 0 {
		return base
	}
	n := bytes.IndexByte(buf[:], 0)
	if n <= 0 {
		return base
	}
	realBase := filepath.Base(string(buf[:n]))
	if realBase == "" || realBase == "." || realBase == "/" {
		return base
	}
	return realBase
}
