//go:build darwin || linux

package m3u

import (
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// hostLocalFilesystem names an allowlisted filesystem type of the machine the
// test runs on.
func hostLocalFilesystem() string {
	if runtime.GOOS == "darwin" {
		return "apfs"
	}
	return "ext4"
}

// TestWave62LocalityAllowlistRejectsUnknown covers Review #4 finding 4: the
// filesystem-type set is a positive allowlist, so network filesystems and FUSE
// mounts with unlisted subtypes are never treated as local.
func TestWave62LocalityAllowlistRejectsUnknown(t *testing.T) {
	for _, fsType := range []string{
		"nfs", "nfs4", "cifs", "smb3", "9p", "afs", "autofs", "ceph",
		"glusterfs", "fuse", "fuse.sshfs", "fuse.rclone", "fuse.unknownfs",
		"virtiofs", "osxfuse", "webdav", "davfs", "ftp",
	} {
		if playlistLocalFilesystemType(fsType) {
			t.Errorf("filesystem type %q is treated as local", fsType)
		}
	}
	for _, fsType := range []string{hostLocalFilesystem(), "tmpfs", "TMPFS"} {
		if !playlistLocalFilesystemType(fsType) {
			t.Errorf("local filesystem type %q is not allowlisted", fsType)
		}
	}
}

// TestWave62LocalityChecksEveryCrossedMount covers Review #4 finding 4: every
// mount point crossed from the root to the path must be local, not just the
// deepest one.
func TestWave62LocalityChecksEveryCrossedMount(t *testing.T) {
	local := hostLocalFilesystem()
	root := playlistMountEntry{mountPoint: "/", fsType: local, local: true}
	if got, known := playlistMountTableLocal("/playlists/clip.mp4", []playlistMountEntry{root}); !known || !got {
		t.Fatalf("local-only mount table = (%v, %v), want local", got, known)
	}

	// A remote ancestor above the target must reject it even when a deeper
	// mount is local.
	mounts := []playlistMountEntry{
		root,
		{mountPoint: "/mnt/share", fsType: "nfs", local: false},
		{mountPoint: "/mnt/share/local", fsType: local, local: true},
	}
	if got, known := playlistMountTableLocal("/mnt/share/local/clip.mp4", mounts); !known || got {
		t.Fatalf("local mount under a remote ancestor = (%v, %v), want rejected", got, known)
	}

	// An unrecognized type is rejected even when the mount flags claim local.
	mounts = []playlistMountEntry{
		root,
		{mountPoint: "/mnt/fuse", fsType: "fuse.unknownfs", local: true},
	}
	if got, known := playlistMountTableLocal("/mnt/fuse/clip.mp4", mounts); !known || got {
		t.Fatalf("unknown FUSE type = (%v, %v), want rejected", got, known)
	}

	// A path outside every mount is unknown, never local.
	if _, known := playlistMountTableLocal("/clip.mp4", []playlistMountEntry{
		{mountPoint: "/elsewhere", fsType: local, local: true},
	}); known {
		t.Fatal("path outside the mount table reported as known")
	}
}

// TestWave62LocalityDirHandleIsLocal covers Review #4 finding 4: each directory
// handle crossed is verified with fstatfs against the positive allowlist.
func TestWave62LocalityDirHandleIsLocal(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	if !playlistDirFDIsLocal(fd) {
		t.Fatalf("temp directory filesystem was not recognized as local on %s", runtime.GOOS)
	}
}

// TestWave62PlaylistStatNoFollowFinalFIFO covers the fstatat half of Review #4
// finding 3: inspecting the final component must not open it, so a FIFO cannot
// block the playlist parser.
func TestWave62PlaylistStatNoFollowFinalFIFO(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "pipe.mp4")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		info, err := playlistStatNoFollow(fifo)
		if err == nil && info.Mode().IsRegular() {
			t.Error("FIFO was reported as a regular file")
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("no-follow probe blocked on a FIFO")
	}
}
