//go:build !windows

package epg

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// calendarUnixInfoIsPrivate checks owner and Unix group/other write bits on a
// FileInfo returned from fstat.
func calendarUnixInfoIsPrivate(info fs.FileInfo) bool {
	if info == nil || !info.IsDir() {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid()) && info.Mode().Perm()&0o022 == 0
}

// calendarFileACLIsPrivate inspects any extended ACL on an open directory file
// descriptor while keeping the file alive.
func calendarFileACLIsPrivate(f *os.File) bool {
	if f == nil {
		return false
	}
	raw, err := f.SyscallConn()
	if err != nil {
		fd := f.Fd()
		ok := calendarFDACLIsPrivate(int(fd))
		runtime.KeepAlive(f)
		return ok
	}
	ok := false
	if err := raw.Control(func(fd uintptr) {
		ok = calendarFDACLIsPrivate(int(fd))
	}); err != nil {
		return false
	}
	return ok
}

// calendarDirIsPrivate validates ownership, mode bits and any extended ACL on
// the directory FD pinned by root itself rather than trusting a caller-supplied
// FileInfo from an earlier path lookup.
func calendarDirIsPrivate(root *os.Root, _ fs.FileInfo) bool {
	if root == nil {
		return false
	}
	f, err := root.Open(".")
	if err != nil {
		return false
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return false
	}
	return calendarUnixInfoIsPrivate(opened) && calendarFileACLIsPrivate(f)
}

// calendarParentDirIsTrusted reports whether the opened parent directory root
// prevents other non-root users from renaming or replacing our newly created
// export directory: either it is owned by the current user and not group/world
// writable, or it is a sticky temp directory (such as /tmp) owned by root or
// the current user, and on Darwin it carries no unexpected non-owner allow ACL.
func calendarParentDirIsTrusted(parentRoot *os.Root) bool {
	if parentRoot == nil {
		return false
	}
	f, err := parentRoot.Open(".")
	if err != nil {
		return false
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.IsDir() {
		return false
	}
	stat, ok := opened.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	if !calendarFileACLIsPrivate(f) {
		return false
	}
	euid := uint32(os.Geteuid())
	if stat.Uid == euid && opened.Mode().Perm()&0o022 == 0 {
		return true
	}
	return opened.Mode()&os.ModeSticky != 0 && (stat.Uid == 0 || stat.Uid == euid)
}

// createCalendarDir creates a calendar export directory with its final mode in
// the Mkdir call itself. Mkdir mode bits are only ever cleared by the umask, so
// the directory is owner-only from the moment it appears; no chmod of a path
// that another process could have substituted is needed.
func createCalendarDir(dir string) error {
	return os.Mkdir(dir, 0o700)
}

// createCalendarDirIn creates name directly inside the pinned parent root and
// returns the created directory's identity so validation and failure cleanup
// target that exact inode rather than whatever a later path lookup resolves.
func createCalendarDirIn(parentRoot *os.Root, name string) (fileIdentity, error) {
	if err := parentRoot.Mkdir(name, 0o700); err != nil {
		return fileIdentity{}, err
	}
	info, err := parentRoot.Lstat(name)
	if err != nil {
		return fileIdentity{}, err
	}
	identity, err := fileIdentityFromInfo(info, filepath.Join(parentRoot.Name(), name))
	if err != nil {
		return fileIdentity{}, err
	}
	return identity, nil
}

// openCalendarDir opens path without following a leaf symlink, validates the
// opened directory FD itself, and returns an *os.Root pinned to that exact
// inode while the validated FD stays open.
func openCalendarDir(path string, requirePrivate bool) (*os.Root, error) {
	cleaned := filepath.Clean(path)
	fd, err := unix.Open(cleaned, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: cleaned, Err: err}
	}
	dirFile := os.NewFile(uintptr(fd), cleaned)
	defer dirFile.Close()
	opened, err := dirFile.Stat()
	if err != nil || !opened.IsDir() {
		return nil, fmt.Errorf("epg: calendar path %q is not a real directory", cleaned)
	}
	if requirePrivate && (!calendarUnixInfoIsPrivate(opened) || !calendarFileACLIsPrivate(dirFile)) {
		return nil, fmt.Errorf("epg: could not verify calendar directory %q", cleaned)
	}
	root, err := os.OpenRoot(cleaned)
	if err != nil {
		return nil, err
	}
	rf, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	rstat, statErr := rf.Stat()
	rf.Close()
	if statErr != nil || !os.SameFile(opened, rstat) {
		root.Close()
		return nil, fmt.Errorf("epg: calendar directory %q changed while opening", cleaned)
	}
	return root, nil
}

// openCalendarChildDir opens name inside the pinned parentRoot with O_NOFOLLOW,
// validates the opened child FD itself, and returns an *os.Root pinned to that
// exact inode.
func openCalendarChildDir(parentRoot *os.Root, name string, requirePrivate bool) (*os.Root, error) {
	pf, err := parentRoot.Open(".")
	if err != nil {
		return nil, err
	}
	defer pf.Close()
	var childFD int
	var openErr error
	if raw, connErr := pf.SyscallConn(); connErr == nil {
		if ctrlErr := raw.Control(func(pfd uintptr) {
			childFD, openErr = unix.Openat(int(pfd), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}); ctrlErr != nil {
			return nil, ctrlErr
		}
	} else {
		childFD, openErr = unix.Openat(int(pf.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		runtime.KeepAlive(pf)
	}
	if openErr != nil {
		return nil, &os.PathError{Op: "openat", Path: filepath.Join(parentRoot.Name(), name), Err: openErr}
	}
	childFile := os.NewFile(uintptr(childFD), filepath.Join(parentRoot.Name(), name))
	defer childFile.Close()
	opened, err := childFile.Stat()
	if err != nil || !opened.IsDir() {
		return nil, fmt.Errorf("epg: calendar path %q is not a real directory", filepath.Join(parentRoot.Name(), name))
	}
	if requirePrivate && (!calendarUnixInfoIsPrivate(opened) || !calendarFileACLIsPrivate(childFile)) {
		return nil, fmt.Errorf("epg: could not verify calendar directory %q", filepath.Join(parentRoot.Name(), name))
	}
	root, err := parentRoot.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	rf, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	rstat, statErr := rf.Stat()
	rf.Close()
	if statErr != nil || !os.SameFile(opened, rstat) {
		root.Close()
		return nil, fmt.Errorf("epg: calendar directory %q changed while opening", filepath.Join(parentRoot.Name(), name))
	}
	return root, nil
}

// openCalendarChildDirForCreate opens a freshly created export directory inside
// parentRoot with O_NOFOLLOW, verifies its opened FD matches the identity
// captured at creation and passes ownership/mode/ACL checks, and leaves the
// directory untouched on failure rather than unlinking by pathname.
func openCalendarChildDirForCreate(parentRoot *os.Root, name string, createdID fileIdentity) (*os.Root, error) {
	root, err := openCalendarChildDir(parentRoot, name, true)
	if err != nil {
		return nil, err
	}
	rf, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	openedID, idErr := fileIdentityFromFile(rf)
	rf.Close()
	if idErr != nil || openedID != createdID {
		root.Close()
		return nil, fmt.Errorf("epg: calendar directory %q changed while opening", filepath.Join(parentRoot.Name(), name))
	}
	return root, nil
}

// removeStaleCalendarFallbackDir closes dir and removes an empty stale fallback
// directory relative to the verified trusted parentRoot. Because parentRoot is
// either user-private or sticky, other non-root users cannot replace an entry
// owned by this user; removal uses a single parent-relative unlinkat without
// pathname retries.
func removeStaleCalendarFallbackDir(parentRoot *os.Root, name string, dir *os.Root, stale fs.FileInfo) {
	if dir != nil {
		dir.Close()
	}
	if stale == nil || !calendarParentDirIsTrusted(parentRoot) {
		return
	}
	if current, err := parentRoot.Lstat(name); err == nil && current.IsDir() && os.SameFile(stale, current) {
		_ = parentRoot.Remove(name)
	}
}

// restrictCalendarDir makes a freshly created export directory owner-only. On
// Unix the process umask normally already leaves MkdirTemp at 0700; setting it
// explicitly keeps the guarantee when the umask was cleared. Production export
// directories are created through createCalendarDir and do not need this.
func restrictCalendarDir(dir string) error {
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("epg: restrict calendar directory %q: %w", dir, err)
	}
	return nil
}
