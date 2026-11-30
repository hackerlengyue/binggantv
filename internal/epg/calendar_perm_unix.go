//go:build !windows

package epg

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// calendarDirIsPrivate checks the owner and the Unix group and other write bits.
func calendarDirIsPrivate(_ *os.Root, info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid()) && info.Mode().Perm()&0o022 == 0
}

// restrictCalendarDir makes a freshly created export directory owner-only. On Unix the
// process umask normally already leaves MkdirTemp at 0700; setting it explicitly keeps the
// guarantee when the umask was cleared.
func restrictCalendarDir(dir string) error {
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("epg: restrict calendar directory %q: %w", dir, err)
	}
	return nil
}
