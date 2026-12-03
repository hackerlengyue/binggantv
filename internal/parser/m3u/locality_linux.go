//go:build linux

package m3u

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// playlistLocalFilesystemTypes is the positive allowlist of kernel filesystem
// types this parser may probe. Anything absent — NFS, CIFS, 9p, every FUSE
// mount including network-backed ones with unlisted subtypes, and filesystems
// this build has never heard of — is treated as non-local, so the caller keeps
// the historical last-comma split instead of touching a path whose lookup could
// block on a server.
var playlistLocalFilesystemTypes = map[string]uint32{
	"ext2": 0xEF53, "ext3": 0xEF53, "ext4": 0xEF53,
	"xfs": 0x58465342, "btrfs": 0x9123683E, "zfs": 0x2FC12FC1,
	"tmpfs": 0x01021994, "ramfs": 0x858458F6, "overlay": 0x794C7630,
	"f2fs": 0xF2F52010, "jfs": 0x3153464A, "reiserfs": 0x52654973,
	"vfat": 0x4D44, "msdos": 0x4D44, "exfat": 0x2011BAB0,
	"ntfs": 0x5346544E, "ntfs3": 0x7366746E, "squashfs": 0x73717368,
	"erofs": 0xE0F5E1E2, "bcachefs": 0xCA451A4E, "iso9660": 0x9660,
	"udf": 0x15013346, "ufs": 0x00011954,
	"hfs": 0x4244, "hfsplus": 0x482B, "nilfs2": 0x3434,
}

var playlistLocalFilesystemMagics = func() map[uint32]struct{} {
	magics := make(map[uint32]struct{}, len(playlistLocalFilesystemTypes))
	for _, magic := range playlistLocalFilesystemTypes {
		magics[magic] = struct{}{}
	}
	return magics
}()

func playlistPathLocality(path string) (local, known bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return false, false
	}
	return playlistMountTableLocal(abs, playlistMountEntries())
}

func playlistMountEntries() []playlistMountEntry {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	return parsePlaylistLinuxMounts(string(data))
}

func parsePlaylistLinuxMounts(data string) []playlistMountEntry {
	mounts := make([]playlistMountEntry, 0, 16)
	for line := range strings.SplitSeq(data, "\n") {
		fields := strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' })
		if len(fields) < 10 {
			continue
		}
		sep := slices.Index(fields[6:], "-")
		id, err := strconv.ParseUint(fields[0], 10, 64)
		if sep < 0 || sep+9 >= len(fields) || err != nil || id == 0 {
			continue
		}
		mounts = append(mounts, playlistMountEntry{
			mountPoint: playlistUnescapeMountField(fields[4]),
			fsType:     fields[sep+7],
			local:      true,
			mountID:    id,
		})
	}
	return mounts
}

// playlistDirFDIsLocal checks a directory handle against the same allowlist
// used by the mount snapshot.
func playlistDirFDIsLocal(fd int) bool {
	var stat unix.Statfs_t
	return unix.Fstatfs(fd, &stat) == nil && playlistLinuxStatfsIsLocal(stat)
}

func playlistLinuxStatfsIsLocal(stat unix.Statfs_t) bool {
	_, ok := playlistLocalFilesystemMagics[uint32(stat.Type)]
	return ok
}

func playlistWalkDirLocality(fd int, path string, expected playlistMountEntry, _ map[string]playlistMountEntry) (atMountPoint, local bool) {
	// Check the mount ID before statfs, which can contact a remote server.
	if id, err := playlistLinuxMountID(fd); err != nil || id != expected.mountID {
		return false, false
	}
	return path == expected.mountPoint, playlistDirFDIsLocal(fd)
}

func playlistLinuxMountID(fd int) (uint64, error) {
	var stat unix.Statx_t
	err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_STATX_DONT_SYNC, unix.STATX_MNT_ID, &stat)
	if err == nil && stat.Mask&unix.STATX_MNT_ID != 0 {
		return stat.Mnt_id, nil
	}
	// Older Linux kernels expose the same ID on the open descriptor.
	data, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		return 0, err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if raw, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			return strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
		}
	}
	return 0, os.ErrPermission
}

func playlistOpenWalkDir(parent int, name string, mountPoint bool) (int, error) {
	flags := unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	if !mountPoint {
		if fd, err := playlistOpenSameMount(parent, name, flags); err != unix.ENOSYS {
			return fd, err
		}
	}
	// O_PATH obtains a handle without opening the directory for I/O. The
	// caller verifies its mount ID before using it for another lookup.
	return unix.Openat(parent, name, flags, 0)
}

func playlistStatWalkFile(parent int, name string, expected playlistMountEntry, stat *unix.Stat_t) error {
	flags := unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := playlistOpenSameMount(parent, name, flags)
	if err == unix.ENOSYS {
		fd, err = unix.Openat(parent, name, flags, 0)
		if err == nil {
			if id, idErr := playlistLinuxMountID(fd); idErr != nil || id != expected.mountID {
				_ = unix.Close(fd)
				return os.ErrPermission
			}
		}
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Fstat(fd, stat)
}

func playlistOpenSameMount(parent int, name string, flags int) (int, error) {
	fd, err := unix.Openat2(parent, name, &unix.OpenHow{
		Flags:   uint64(flags),
		Resolve: unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_SYMLINKS,
	})
	if err == unix.EXDEV {
		return -1, os.ErrPermission
	}
	return fd, err
}

// playlistUnescapeMountField decodes the octal escapes (\040 for space, ...)
// the kernel writes in /proc/self/mountinfo.
func playlistUnescapeMountField(raw string) string {
	if !strings.ContainsRune(raw, '\\') {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+3 < len(raw) &&
			raw[i+1] >= '0' && raw[i+1] <= '3' && raw[i+2] >= '0' && raw[i+2] <= '7' && raw[i+3] >= '0' && raw[i+3] <= '7' {
			b.WriteByte((raw[i+1]-'0')<<6 | (raw[i+2]-'0')<<3 | (raw[i+3] - '0'))
			i += 3
			continue
		}
		b.WriteByte(raw[i])
	}
	return b.String()
}
