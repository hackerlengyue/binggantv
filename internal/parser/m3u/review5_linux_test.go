package m3u

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestReview5LinuxMountUnicodeWhitespace(t *testing.T) {
	const mounts = "12 1 8:1 / / rw - ext4 /dev/vda rw\n" +
		"13 12 0:3 / /mnt/shared\u00a0media rw shared:1 - nfs nas:/share rw\n" +
		"14 12 0:4 /\t/mnt/shared\\040media\trw - nfs nas:/share rw\n"
	entries := parsePlaylistLinuxMounts(mounts)
	for _, path := range []string{"/mnt/shared\u00a0media/clip.mp4", "/mnt/shared media/clip.mp4"} {
		if local, known := playlistMountTableLocal(path, entries); local || !known {
			t.Errorf("%q locality = (%t, %t), want known remote", path, local, known)
		}
	}
	if local, known := playlistMountTableLocal("/playlists/clip.mp4", entries); !local || !known {
		t.Errorf("root locality = (%t, %t), want known local", local, known)
	}
}

func TestReview5LinuxFilesystemMagic(t *testing.T) {
	for name, magic := range map[string]uint32{
		"ext2": 0xEF53, "ext3": 0xEF53, "ext4": 0xEF53, "xfs": 0x58465342, "btrfs": 0x9123683E,
		"zfs": 0x2FC12FC1, "tmpfs": 0x01021994, "ramfs": 0x858458F6, "overlay": 0x794C7630,
		"f2fs": 0xF2F52010, "jfs": 0x3153464A, "reiserfs": 0x52654973, "vfat": 0x4D44,
		"msdos": 0x4D44, "exfat": 0x2011BAB0, "ntfs": 0x5346544E, "ntfs3": 0x7366746E,
		"squashfs": 0x73717368, "erofs": 0xE0F5E1E2, "bcachefs": 0xCA451A4E, "iso9660": 0x9660,
		"udf": 0x15013346, "ufs": 0x00011954, "hfs": 0x4244, "hfsplus": 0x482B, "nilfs2": 0x3434,
	} {
		// Use the architecture's actual statfs field width and signedness.
		var stat unix.Statfs_t
		for bit := 0; bit < 32; bit++ {
			if magic&(1<<bit) != 0 {
				stat.Type |= 1 << bit
			}
		}
		if !playlistLocalFilesystemType(name) || !playlistLinuxStatfsIsLocal(stat) {
			t.Errorf("%s (%#x) not allowed by both locality checks", name, magic)
		}
	}
}
