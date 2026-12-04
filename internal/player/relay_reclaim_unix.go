//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package player

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	ffmpegHLSLocksSupported = true
	ffmpegHLSLockOpenFlags  = syscall.O_NONBLOCK
)

var (
	// Overridable in tests for fast deterministic timeout checks.
	unixNamespaceLockTimeout = 500 * time.Millisecond
	unixNamespaceLockPoll    = 5 * time.Millisecond
)

type unixNamespaceKey struct {
	dev uint64
	ino uint64
}

var unixNamespaceSems = struct {
	mu sync.Mutex
	m  map[unixNamespaceKey]chan struct{}
}{
	m: make(map[unixNamespaceKey]chan struct{}),
}

func getUnixNamespaceSem(key unixNamespaceKey) chan struct{} {
	unixNamespaceSems.mu.Lock()
	defer unixNamespaceSems.mu.Unlock()
	sem, ok := unixNamespaceSems.m[key]
	if !ok {
		sem = make(chan struct{}, 1)
		unixNamespaceSems.m[key] = sem
	}
	return sem
}

// lockNamespaceMutation acquires a strictly bounded, context-cancellable
// in-process + cross-process OS flock on nsRoot's directory inode to serialize
// metadata mutations (create, rename, SameFile-verified unlinkat/rmdir) inside
// the verified private namespace. Never held across directory draining or
// sleeps; returns ctx.Err() on cancellation or errNamespaceLockBusy on timeout.
func lockNamespaceMutation(ctx context.Context, nsRoot *os.Root) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if nsRoot == nil {
		return nil, errors.New("nil namespace root")
	}
	f, err := nsRoot.Open(".")
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	err = unix.Fstat(int(f.Fd()), &st)
	if err != nil {
		runtime.KeepAlive(f)
		_ = f.Close()
		return nil, err
	}
	key := unixNamespaceKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}
	sem := getUnixNamespaceSem(key)

	timeout := unixNamespaceLockTimeout
	if timeout <= 0 {
		timeout = 500 * time.Millisecond
	}
	poll := unixNamespaceLockPoll
	if poll <= 0 {
		poll = 5 * time.Millisecond
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		_ = f.Close()
		return nil, ctx.Err()
	case <-deadline.C:
		_ = f.Close()
		return nil, errNamespaceLockBusy
	}

	var pollTimer *time.Timer
	defer func() {
		if pollTimer != nil {
			pollTimer.Stop()
		}
	}()
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		runtime.KeepAlive(f)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !isLockContentionErr(err) {
			<-sem
			_ = f.Close()
			return nil, err
		}
		if pollTimer == nil {
			pollTimer = time.NewTimer(poll)
		} else {
			pollTimer.Reset(poll)
		}
		select {
		case <-ctx.Done():
			<-sem
			_ = f.Close()
			return nil, ctx.Err()
		case <-deadline.C:
			<-sem
			_ = f.Close()
			return nil, errNamespaceLockBusy
		case <-pollTimer.C:
		}
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			for {
				uErr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				runtime.KeepAlive(f)
				if !errors.Is(uErr, syscall.EINTR) {
					break
				}
			}
			_ = f.Close()
			<-sem
		})
	}, nil
}

func ffmpegHLSNamespaceName() (string, error) {
	return fmt.Sprintf("kankan-relay-u%d", os.Geteuid()), nil
}

func isLockContentionErr(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

func isSymlinkOpenErr(err error) bool {
	return errors.Is(err, syscall.ELOOP)
}

// verifyTrustedTempBaseDir verifies on the opened baseRoot directory FD that
// other non-root users cannot rename or replace our private namespace (or an
// ancestor directory leading to it): baseRoot must be owned by root or the
// current user and either not group/world writable (perm & 0o022 == 0) or
// sticky (S_ISVTX, e.g. /tmp 01777), and on macOS it must reside on a local
// ownership-enforcing filesystem with no non-owner/non-root allow ACL.
func verifyTrustedTempBaseDir(baseRoot *os.Root, _ bool) error {
	if baseRoot == nil {
		return errors.New("nil temp base root")
	}
	baseFile, err := baseRoot.Open(".")
	if err != nil {
		return err
	}
	defer baseFile.Close()

	var st unix.Stat_t
	fd := int(baseFile.Fd())
	err = unix.Fstat(fd, &st)
	if err != nil {
		runtime.KeepAlive(baseFile)
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		runtime.KeepAlive(baseFile)
		return errors.New("temp base is not a directory")
	}
	euid := uint32(os.Geteuid())
	if platErr := verifyPlatformDirSecurity(fd, euid); platErr != nil {
		runtime.KeepAlive(baseFile)
		return platErr
	}
	runtime.KeepAlive(baseFile)
	if st.Uid != 0 && st.Uid != euid {
		return errors.New("temp base or ancestor is owned by another non-root user")
	}
	perm := st.Mode & 0o777
	if perm&0o022 == 0 || st.Mode&unix.S_ISVTX != 0 {
		return nil
	}
	return errors.New("temp base or ancestor is writable by other users without sticky protection")
}

func createPrivateDirAt(parentRoot *os.Root, name string) error {
	if !isSafeSinglePathComponent(name) {
		return os.ErrInvalid
	}
	return parentRoot.Mkdir(name, 0o700)
}

func createPrivateMarkerFile(dirRoot *os.Root, name, content string) error {
	if !isSafeSinglePathComponent(name) {
		return os.ErrInvalid
	}
	f, err := dirRoot.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return err
	}
	if !verifyRegularFileHandleOwnedByCurrentUser(f) {
		_ = f.Close()
		return errors.New("created marker file failed handle verification")
	}
	if _, err := io.WriteString(f, content); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func verifyPrivateNamespaceDir(dirFile *os.File, info os.FileInfo) error {
	if dirFile == nil || info == nil || !info.IsDir() {
		return errors.New("HLS namespace is not a directory")
	}
	var st unix.Stat_t
	fd := int(dirFile.Fd())
	err := unix.Fstat(fd, &st)
	if err != nil {
		runtime.KeepAlive(dirFile)
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		runtime.KeepAlive(dirFile)
		return errors.New("HLS namespace handle is not a directory")
	}
	euid := uint32(os.Geteuid())
	if st.Uid != euid {
		runtime.KeepAlive(dirFile)
		return errors.New("HLS namespace directory is not owned by current user")
	}
	perm := st.Mode & 0o777
	if perm&0o077 != 0 {
		runtime.KeepAlive(dirFile)
		return errors.New("HLS namespace directory has group or world permissions")
	}
	if perm&0o700 != 0o700 {
		runtime.KeepAlive(dirFile)
		return errors.New("HLS namespace directory lacks owner rwx permissions")
	}
	if platErr := verifyPlatformDirSecurity(fd, euid); platErr != nil {
		runtime.KeepAlive(dirFile)
		return platErr
	}
	runtime.KeepAlive(dirFile)
	return nil
}

func openNewFFmpegHLSLockFile(dirRoot *os.Root, name string) (*os.File, error) {
	if !isSafeSinglePathComponent(name) {
		return nil, os.ErrInvalid
	}
	f, err := dirRoot.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	if !verifyRegularFileHandleOwnedByCurrentUser(f) {
		_ = f.Close()
		return nil, errors.New("created lock file failed handle verification")
	}
	return f, nil
}

func openExistingFFmpegHLSLockFile(dirRoot *os.Root, name string) (*os.File, error) {
	if !isSafeSinglePathComponent(name) {
		return nil, os.ErrInvalid
	}
	return dirRoot.OpenFile(name, os.O_RDWR|ffmpegHLSLockOpenFlags, 0)
}

// deleteLockedFileByHandle acquires the bounded namespace mutation lock,
// re-verifies under that lock that lockName still resolves to lockFile's exact
// inode, and unlinks it via file-only unlinkat while lockFile stays exclusively
// locked.
func deleteLockedFileByHandle(ctx context.Context, nsRoot *os.Root, lockName string, lockFile *os.File) error {
	unlockNS, err := lockNamespaceMutation(ctx, nsRoot)
	if err != nil {
		return err
	}
	defer unlockNS()

	openedInfo, err := lockFile.Stat()
	if err != nil {
		return err
	}
	curInfo, err := nsRoot.Lstat(lockName)
	if err != nil {
		return err
	}
	if !curInfo.Mode().IsRegular() || !os.SameFile(openedInfo, curInfo) {
		return nil
	}
	return removeFileOnlyAt(nsRoot, lockName)
}

// pinnedSessionDir holds ONE open, O_NOFOLLOW-verified, exclusively flocked
// directory FD on Unix and performs every directory operation (listing, marker
// read, child lstat, namespace-locked child unlink, namespace-locked rename,
// and namespace-locked SameFile-verified rmdir) strictly relative to that
// pinned FD.
type pinnedSessionDir struct {
	file             *os.File
	listFile         *os.File
	info             os.FileInfo
	dirID            string
	legacyDirID      string
	extraLegacyID    string
	hasPersistentGen bool
	flocked          bool
}

// createPinnedStageDir creates stageName inside nsRoot (called strictly while
// the caller already holds lockNamespaceMutation on Unix), immediately opens it
// with O_NOFOLLOW, verifies S_IFDIR, owner UID, 0o700 mode, SameFile, non-blocking
// flock, and strict emptiness before returning the pinned handle.
func createPinnedStageDir(_ context.Context, nsRoot *os.Root, stageName string) (*pinnedSessionDir, error) {
	if err := createPrivateDirAt(nsRoot, stageName); err != nil {
		return nil, err
	}
	dir, err := openPinnedSessionDirInternal(nsRoot, stageName, true)
	if err != nil {
		return nil, err
	}
	empty, transient := dir.IsStrictlyEmpty()
	if transient || !empty {
		_ = dir.Close()
		if transient {
			return nil, errors.New("failed to verify newly created stage directory is empty")
		}
		return nil, errInvalidSessionDirType
	}
	return dir, nil
}

func openPinnedSessionDir(nsRoot *os.Root, name string) (*pinnedSessionDir, error) {
	return openPinnedSessionDirInternal(nsRoot, name, false)
}

func openPinnedSessionDirInternal(nsRoot *os.Root, name string, requirePrivateMode bool) (*pinnedSessionDir, error) {
	if nsRoot == nil || !isSafeSinglePathComponent(name) {
		return nil, os.ErrInvalid
	}
	lstatInfo, err := nsRoot.Lstat(name)
	if err != nil {
		return nil, err
	}
	if lstatInfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !lstatInfo.IsDir() {
		return nil, errInvalidSessionDirType
	}
	if !isFileInfoOwnedByCurrentUser(lstatInfo) {
		return nil, errInvalidSessionDirOwner
	}

	parentFile, err := nsRoot.Open(".")
	if err != nil {
		return nil, err
	}
	defer parentFile.Close()
	var childFD int
	for {
		childFD, err = unix.Openat(int(parentFile.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		runtime.KeepAlive(parentFile)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	f := os.NewFile(uintptr(childFD), filepath.Join(nsRoot.Name(), name))
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		runtime.KeepAlive(f)
		_ = f.Close()
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != uint32(os.Geteuid()) {
		runtime.KeepAlive(f)
		_ = f.Close()
		return nil, errInvalidSessionDirOwner
	}
	if requirePrivateMode && st.Mode&0o777 != 0o700 {
		runtime.KeepAlive(f)
		_ = f.Close()
		return nil, errInvalidSessionDirOwner
	}
	dirID, extraLegacyID, hasPersistentGen := platformDirIdentity(int(f.Fd()), &st)
	runtime.KeepAlive(f)

	openInfo, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, statErr
	}
	if !openInfo.IsDir() || !os.SameFile(lstatInfo, openInfo) {
		_ = f.Close()
		return nil, errInvalidSessionDirType
	}

	// Acquire non-blocking exclusive flock on the directory FD to serialize
	// against winproc's crash supervisor (drainDirFD holds LOCK_EX while draining).
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		runtime.KeepAlive(f)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		if isLockContentionErr(err) {
			return nil, errSessionDirBusy
		}
		return nil, err
	}

	return &pinnedSessionDir{
		file:             f,
		info:             openInfo,
		dirID:            dirID,
		legacyDirID:      fmt.Sprintf("unix:%d:%d", uint64(st.Dev), uint64(st.Ino)),
		extraLegacyID:    extraLegacyID,
		hasPersistentGen: hasPersistentGen,
		flocked:          true,
	}, nil
}

func (d *pinnedSessionDir) Info() os.FileInfo {
	if d == nil {
		return nil
	}
	return d.info
}

func (d *pinnedSessionDir) DirID() string {
	if d == nil {
		return ""
	}
	return d.dirID
}

func (d *pinnedSessionDir) LegacyDirID() string {
	if d == nil {
		return ""
	}
	return d.legacyDirID
}

func (d *pinnedSessionDir) MatchesLegacyDirID(recorded string) bool {
	if d == nil || recorded == "" {
		return false
	}
	return (d.legacyDirID != "" && recorded == d.legacyDirID) ||
		(d.extraLegacyID != "" && recorded == d.extraLegacyID)
}

func (d *pinnedSessionDir) HasPersistentGen() bool {
	if d == nil {
		return false
	}
	return d.hasPersistentGen
}

func (d *pinnedSessionDir) Close() error {
	if d == nil {
		return nil
	}
	if d.listFile != nil {
		_ = d.listFile.Close()
		d.listFile = nil
	}
	if d.file != nil {
		if d.flocked {
			d.flocked = false
			for {
				err := syscall.Flock(int(d.file.Fd()), syscall.LOCK_UN)
				runtime.KeepAlive(d.file)
				if !errors.Is(err, syscall.EINTR) {
					break
				}
			}
		}
		err := d.file.Close()
		d.file = nil
		return err
	}
	return nil
}

func (d *pinnedSessionDir) ListNames(batchSize int, restart bool) ([]string, bool, error) {
	if d == nil || d.file == nil {
		return nil, true, os.ErrClosed
	}
	if batchSize <= 0 {
		batchSize = hlsReclaimDrainBatchSize
	}
	if restart || d.listFile == nil {
		if d.listFile != nil {
			_ = d.listFile.Close()
			d.listFile = nil
		}
		var listFD int
		var err error
		for {
			listFD, err = unix.Openat(int(d.file.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			runtime.KeepAlive(d.file)
			if !errors.Is(err, unix.EINTR) {
				break
			}
		}
		if err != nil {
			return nil, false, err
		}
		d.listFile = os.NewFile(uintptr(listFD), ".")
	}
	names, err := d.listFile.Readdirnames(batchSize)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return names, true, nil
		}
		return nil, false, err
	}
	if len(names) == 0 {
		return nil, true, nil
	}
	return names, false, nil
}

func (d *pinnedSessionDir) IsStrictlyEmpty() (bool, bool) {
	names, eof, err := d.ListNames(1, true)
	if err != nil {
		return false, true
	}
	return len(names) == 0 && eof, false
}

func (d *pinnedSessionDir) VerifyMarkerNonce(expectedNonce string) (bool, bool) {
	if d == nil || d.file == nil || !isValidSessionNonce(expectedNonce) {
		return false, false
	}
	dirFD := int(d.file.Fd())
	euid := uint32(os.Geteuid())

	var lst unix.Stat_t
	err := unix.Fstatat(dirFD, ffmpegHLSIDFileName, &lst, unix.AT_SYMLINK_NOFOLLOW)
	runtime.KeepAlive(d.file)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, false
		}
		return false, true
	}
	if lst.Mode&unix.S_IFMT != unix.S_IFREG || lst.Uid != euid {
		return false, false
	}

	var fd int
	for {
		fd, err = unix.Openat(dirFD, ffmpegHLSIDFileName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		runtime.KeepAlive(d.file)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) {
			return false, false
		}
		return false, true
	}
	f := os.NewFile(uintptr(fd), ffmpegHLSIDFileName)
	defer f.Close()

	var fst unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &fst); err != nil {
		runtime.KeepAlive(f)
		return false, true
	}
	runtime.KeepAlive(f)
	if fst.Mode&unix.S_IFMT != unix.S_IFREG || fst.Uid != euid || fst.Dev != lst.Dev || fst.Ino != lst.Ino {
		return false, false
	}

	buf := make([]byte, maxFFmpegHLSNonceFileLen+2)
	n, readErr := f.Read(buf)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return false, true
	}
	return strings.TrimSpace(string(buf[:n])) == expectedNonce, false
}

func (d *pinnedSessionDir) VerifyChildRegularOwned(child string) (bool, bool) {
	if d == nil || d.file == nil || !isExpectedFlatHLSArtifact(child) {
		return false, false
	}
	var st unix.Stat_t
	err := unix.Fstatat(int(d.file.Fd()), child, &st, unix.AT_SYMLINK_NOFOLLOW)
	runtime.KeepAlive(d.file)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return true, false
		}
		return false, true
	}
	return st.Mode&unix.S_IFMT == unix.S_IFREG && st.Uid == uint32(os.Geteuid()), false
}

// RemoveChildFile acquires the bounded namespace mutation lock, re-verifies
// under that lock that child is an expected flat regular file owned by the
// current user (not a symlink or directory), and unlinks it via unlinkat.
func (d *pinnedSessionDir) RemoveChildFile(ctx context.Context, nsRoot *os.Root, child string) error {
	if d == nil || d.file == nil || !isSafeSinglePathComponent(child) {
		return os.ErrInvalid
	}
	if !isExpectedFlatHLSArtifact(child) {
		return errInvalidSessionDirType
	}
	unlockNS, err := lockNamespaceMutation(ctx, nsRoot)
	if err != nil {
		return err
	}
	defer unlockNS()

	dirFD := int(d.file.Fd())
	var st unix.Stat_t
	err = unix.Fstatat(dirFD, child, &st, unix.AT_SYMLINK_NOFOLLOW)
	runtime.KeepAlive(d.file)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return os.ErrNotExist
		}
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return errInvalidSessionDirType
	}
	if st.Uid != uint32(os.Geteuid()) {
		return errInvalidSessionDirOwner
	}

	for {
		err = unix.Unlinkat(dirFD, child, 0)
		runtime.KeepAlive(d.file)
		if !errors.Is(err, unix.EINTR) {
			if errors.Is(err, unix.ENOENT) {
				return os.ErrNotExist
			}
			return err
		}
	}
}

// RenameSelfNoReplaceLocked re-verifies srcName == d.info under the caller-held
// namespace mutation lock, atomically renames srcName -> dstName without
// overwriting, and verifies dstName == d.info while keeping d.file open.
func (d *pinnedSessionDir) RenameSelfNoReplaceLocked(nsRoot *os.Root, srcName, dstName string) error {
	if d == nil || d.file == nil || nsRoot == nil {
		return os.ErrInvalid
	}
	curInfo, err := nsRoot.Lstat(srcName)
	if err != nil {
		return err
	}
	if curInfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !curInfo.IsDir() || !os.SameFile(d.info, curInfo) {
		return errInvalidSessionDirType
	}
	if err := renameNoReplaceAt(nsRoot, srcName, dstName); err != nil {
		return err
	}
	dstInfo, err := nsRoot.Lstat(dstName)
	if err != nil {
		return err
	}
	if dstInfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !dstInfo.IsDir() || !os.SameFile(d.info, dstInfo) {
		return errInvalidSessionDirType
	}
	runtime.KeepAlive(d.file)
	return nil
}

// RenameSelfNoReplace acquires the bounded namespace mutation lock and performs
// RenameSelfNoReplaceLocked.
func (d *pinnedSessionDir) RenameSelfNoReplace(ctx context.Context, nsRoot *os.Root, srcName, dstName string) error {
	unlockNS, err := lockNamespaceMutation(ctx, nsRoot)
	if err != nil {
		return err
	}
	defer unlockNS()
	return d.RenameSelfNoReplaceLocked(nsRoot, srcName, dstName)
}

// DeleteSelf acquires the bounded namespace mutation lock, re-verifies under
// that lock that name is not a symlink and still resolves to this pinned
// directory inode, removes it via directory-only unlinkat(AT_REMOVEDIR) while
// keeping d.file open, and closes d afterwards.
func (d *pinnedSessionDir) DeleteSelf(ctx context.Context, nsRoot *os.Root, name string) error {
	if d == nil || d.file == nil {
		return nil
	}
	defer d.Close()

	unlockNS, err := lockNamespaceMutation(ctx, nsRoot)
	if err != nil {
		return err
	}
	defer unlockNS()

	curInfo, err := nsRoot.Lstat(name)
	if err != nil {
		return err
	}
	if curInfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !curInfo.IsDir() || !os.SameFile(d.info, curInfo) {
		return errInvalidSessionDirType
	}
	err = removeDirOnlyAt(nsRoot, name)
	runtime.KeepAlive(d.file)
	return err
}

func tryLockFFmpegHLSFile(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		runtime.KeepAlive(f)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func unlockFFmpegHLSFile(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		runtime.KeepAlive(f)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func isFileInfoOwnedByCurrentUser(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Uid == uint32(os.Geteuid())
}

func verifyRegularFileHandleOwnedByCurrentUser(f *os.File) bool {
	if f == nil {
		return false
	}
	var st unix.Stat_t
	err := unix.Fstat(int(f.Fd()), &st)
	runtime.KeepAlive(f)
	if err != nil {
		return false
	}
	return st.Mode&unix.S_IFMT == unix.S_IFREG && st.Uid == uint32(os.Geteuid())
}

func removeDirOnlyAt(parentRoot *os.Root, name string) error {
	if !isSafeSinglePathComponent(name) {
		return os.ErrInvalid
	}
	dirFile, err := parentRoot.Open(".")
	if err != nil {
		return err
	}
	defer dirFile.Close()
	for {
		err = unix.Unlinkat(int(dirFile.Fd()), name, unix.AT_REMOVEDIR)
		runtime.KeepAlive(dirFile)
		if !errors.Is(err, unix.EINTR) {
			if errors.Is(err, unix.ENOENT) {
				return os.ErrNotExist
			}
			return err
		}
	}
}

func removeFileOnlyAt(parentRoot *os.Root, name string) error {
	if !isSafeSinglePathComponent(name) {
		return os.ErrInvalid
	}
	dirFile, err := parentRoot.Open(".")
	if err != nil {
		return err
	}
	defer dirFile.Close()
	for {
		err = unix.Unlinkat(int(dirFile.Fd()), name, 0)
		runtime.KeepAlive(dirFile)
		if !errors.Is(err, unix.EINTR) {
			if errors.Is(err, unix.ENOENT) {
				return os.ErrNotExist
			}
			return err
		}
	}
}
