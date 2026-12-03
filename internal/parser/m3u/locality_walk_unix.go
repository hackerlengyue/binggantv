//go:build darwin || linux

package m3u

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// playlistStatNoFollow checks a mount snapshot and walks the target from the
// filesystem root with no-follow, handle-relative lookups. Only a mount from
// the local snapshot may introduce a different device during descent. The final
// component must stay on its parent's device and is inspected without opening
// it for I/O, so a FIFO is safe to probe.
func playlistStatNoFollow(target string) (os.FileInfo, error) {
	clean := filepath.Clean(target)
	if !filepath.IsAbs(clean) || clean == "/" {
		return nil, os.ErrInvalid
	}
	return playlistStatWithMounts(clean, playlistMountEntries())
}

func playlistStatWithMounts(clean string, entries []playlistMountEntry) (os.FileInfo, error) {
	if local, known := playlistMountTableLocal(clean, entries); !known || !local {
		return nil, os.ErrPermission
	}
	mounts := make(map[string]playlistMountEntry, len(entries))
	for _, entry := range entries {
		mounts[entry.mountPoint] = entry
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(fd) }()

	dir := "/"
	expected := mounts[dir]
	var parentStat unix.Stat_t
	if _, local := playlistWalkDirLocality(fd, dir, expected, mounts); !local {
		return nil, os.ErrPermission
	}
	if err := unix.Fstat(fd, &parentStat); err != nil {
		return nil, err
	}
	for _, part := range parts[:len(parts)-1] {
		dir = filepath.Join(dir, part)
		entry, mountPoint := mounts[dir]
		if mountPoint {
			expected = entry
		}
		next, err := playlistOpenWalkDir(fd, part, mountPoint)
		if err != nil {
			return nil, err
		}
		_ = unix.Close(fd)
		fd = next
		atMountPoint, local := playlistWalkDirLocality(fd, dir, expected, mounts)
		if !local {
			return nil, os.ErrPermission
		}
		var childStat unix.Stat_t
		if err := unix.Fstat(fd, &childStat); err != nil {
			return nil, err
		}
		if childStat.Dev != parentStat.Dev && !atMountPoint {
			return nil, os.ErrPermission
		}
		parentStat = childStat
	}

	last := parts[len(parts)-1]
	var stat unix.Stat_t
	if err := playlistStatWalkFile(fd, last, expected, &stat); err != nil {
		return nil, err
	}
	if stat.Dev != parentStat.Dev {
		return nil, os.ErrPermission
	}
	return playlistWalkFileInfo{name: last, size: stat.Size, mode: playlistWalkMode(uint32(stat.Mode))}, nil
}

// playlistWalkFileInfo is the minimal os.FileInfo an atomic, no-follow walk can
// return: the only fact the caller needs is whether the final entry is a
// regular file, and every other field comes from the handle-relative stat.
type playlistWalkFileInfo struct {
	name string
	size int64
	mode os.FileMode
}

func (i playlistWalkFileInfo) Name() string       { return i.name }
func (i playlistWalkFileInfo) Size() int64        { return i.size }
func (i playlistWalkFileInfo) Mode() os.FileMode  { return i.mode }
func (i playlistWalkFileInfo) ModTime() time.Time { return time.Time{} }
func (i playlistWalkFileInfo) IsDir() bool        { return i.mode.IsDir() }
func (i playlistWalkFileInfo) Sys() any           { return nil }

// playlistWalkMode maps a POSIX mode to the os.FileMode bit the caller checks.
// A regular file reports mode 0, which IsRegular accepts; every other kind is
// reported as its os.FileMode counterpart or as irregular, so it is rejected.
func playlistWalkMode(mode uint32) os.FileMode {
	switch mode & unix.S_IFMT {
	case unix.S_IFREG:
		return 0
	case unix.S_IFDIR:
		return os.ModeDir
	case unix.S_IFLNK:
		return os.ModeSymlink
	default:
		return os.ModeIrregular
	}
}
