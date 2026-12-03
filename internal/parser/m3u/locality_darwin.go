//go:build darwin

package m3u

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// playlistLocalFilesystemTypes is the positive allowlist of mount types this
// parser may probe. Anything absent — network filesystems and every FUSE mount
// with an unlisted subtype — is treated as non-local, so the caller keeps the
// historical last-comma split instead of touching a path whose lookup could
// block on a server. devfs is local and included because system paths can sit
// on it.
var playlistLocalFilesystemTypes = map[string]struct{}{
	"apfs": {}, "hfs": {}, "msdos": {}, "exfat": {}, "udf": {}, "cd9660": {},
	"devfs": {}, "tmpfs": {}, "ntfs": {}, "ufs": {},
}

// playlistPathLocality reports whether path sits on local filesystems only. It
// reads the kernel mount table with MNT_NOWAIT, never the path itself, so a hung
// remote mount cannot block playlist parsing. Every mount point crossed from the
// root down to path (not just the deepest one) must carry MNT_LOCAL and be on
// the allowlist.
func playlistPathLocality(path string) (local, known bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return false, false
	}
	return playlistMountTableLocal(abs, playlistMountEntries())
}

func playlistMountEntries() []playlistMountEntry {
	// MNT_NOWAIT (2) returns cached statistics instead of contacting servers.
	count, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil || count <= 0 {
		return nil
	}
	mounts := make([]unix.Statfs_t, count+4)
	count, err = unix.Getfsstat(mounts, unix.MNT_NOWAIT)
	if err != nil || count <= 0 {
		return nil
	}
	if count >= len(mounts) {
		// The mount list grew between the two calls and may be truncated, so the
		// location of path is unknown; the caller must not probe it.
		return nil
	}
	entries := make([]playlistMountEntry, 0, count)
	for i := range count {
		mountPoint := playlistMountString(mounts[i].Mntonname[:])
		if mountPoint == "" {
			continue
		}
		entries = append(entries, playlistMountEntry{
			mountPoint: mountPoint,
			fsType:     playlistMountString(mounts[i].Fstypename[:]),
			local:      mounts[i].Flags&unix.MNT_LOCAL != 0,
			fsID:       mounts[i].Fsid.Val,
		})
	}
	return entries
}

// playlistDirFDIsLocal reports whether the mounted filesystem behind an opened
// directory handle is local. Both the MNT_LOCAL flag and the positive type
// allowlist must agree; an unknown type is never treated as local.
func playlistDirFDIsLocal(fd int) bool {
	var stat unix.Statfs_t
	if err := unix.Fstatfs(fd, &stat); err != nil {
		return false
	}
	return playlistDarwinStatfsIsLocal(stat)
}

func playlistDarwinStatfsIsLocal(stat unix.Statfs_t) bool {
	return stat.Flags&unix.MNT_LOCAL != 0 && playlistLocalFilesystemType(playlistMountString(stat.Fstypename[:]))
}

func playlistWalkDirLocality(fd int, path string, _ playlistMountEntry, mounts map[string]playlistMountEntry) (atMountPoint, local bool) {
	var stat unix.Statfs_t
	if unix.Fstatfs(fd, &stat) != nil || !playlistDarwinStatfsIsLocal(stat) {
		return false, false
	}
	// APFS firmlinks can reach the Data volume through another path spelling.
	// Match the actual filesystem to its identity in the local snapshot.
	mountPoint := playlistMountString(stat.Mntonname[:])
	if _, expectedMount := mounts[path]; expectedMount && mountPoint != path {
		return false, false
	}
	entry, ok := mounts[mountPoint]
	if !ok || !entry.local || entry.fsID != stat.Fsid.Val || !playlistLocalFilesystemType(entry.fsType) {
		return false, false
	}
	// Case folding only applies after the descriptor matches a known local
	// filesystem. A spelling match alone cannot authorize a device change.
	return strings.EqualFold(path, mountPoint), true
}

func playlistOpenWalkDir(parent int, name string, _ bool) (int, error) {
	return unix.Openat(parent, name, unix.O_SEARCH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

func playlistStatWalkFile(parent int, name string, _ playlistMountEntry, stat *unix.Stat_t) error {
	return unix.Fstatat(parent, name, stat, unix.AT_SYMLINK_NOFOLLOW)
}

// playlistMountString converts a NUL-terminated C string from Statfs_t.
func playlistMountString(raw []byte) string {
	n := 0
	for n < len(raw) && raw[n] != 0 {
		n++
	}
	if n == 0 {
		return ""
	}
	return string(raw[:n])
}
