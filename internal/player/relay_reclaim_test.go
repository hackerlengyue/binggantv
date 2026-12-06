package player

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func createOrphanSessionInNamespace(t *testing.T, tempBase string, files map[string][]byte) (sessionDir, lockPath string) {
	t.Helper()
	h, err := createLockedFFmpegHLSSessionDir(tempBase)
	if err != nil {
		t.Fatalf("createLockedFFmpegHLSSessionDir: %v", err)
	}
	sessionDir = h.Dir()
	lockPath = h.LockPath()
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(sessionDir, name), data, 0o600); err != nil {
			h.CloseLockOnly()
			t.Fatalf("write %s: %v", name, err)
		}
	}
	// Simulate sudden process crash: kernel releases the OS lock while the
	// directory, segments, and sibling lock file remain on disk.
	h.CloseLockOnly()
	return sessionDir, lockPath
}

func resetStartupReclaimState(t *testing.T) {
	t.Helper()
	startupHLSReclaim.mu.Lock()
	prevActive := startupHLSReclaim.activeRelays
	prevDone := startupHLSReclaim.done
	prevInFlight := startupHLSReclaim.inFlight
	prevStopping := startupHLSReclaim.stopping
	prevCancel := startupHLSReclaim.cancel
	prevRunDone := startupHLSReclaim.runDone
	prevNextRunDone := startupHLSReclaim.nextRunDone
	prevNextTempBase := startupHLSReclaim.nextTempBase
	prevNextOpts := startupHLSReclaim.nextOpts
	prevOpts := testStartupReclaimOpts
	startupHLSReclaim.activeRelays = 0
	startupHLSReclaim.done = false
	startupHLSReclaim.inFlight = false
	startupHLSReclaim.stopping = false
	startupHLSReclaim.cancel = nil
	startupHLSReclaim.runDone = nil
	startupHLSReclaim.nextRunDone = nil
	startupHLSReclaim.nextTempBase = ""
	startupHLSReclaim.nextOpts = ffmpegHLSReclaimOptions{}
	testStartupReclaimOpts = nil
	startupHLSReclaim.mu.Unlock()
	t.Cleanup(func() {
		startupHLSReclaim.mu.Lock()
		startupHLSReclaim.activeRelays = 0
		cancel := startupHLSReclaim.cancel
		waitCh := startupHLSReclaim.runDone
		nextCh := startupHLSReclaim.nextRunDone
		if startupHLSReclaim.inFlight {
			startupHLSReclaim.stopping = true
		}
		if cancel != nil {
			cancel()
		}
		startupHLSReclaim.mu.Unlock()
		if waitCh != nil {
			<-waitCh
		}
		if nextCh != nil {
			<-nextCh
		}
		startupHLSReclaim.mu.Lock()
		startupHLSReclaim.activeRelays = prevActive
		startupHLSReclaim.done = prevDone
		startupHLSReclaim.inFlight = prevInFlight
		startupHLSReclaim.stopping = prevStopping
		startupHLSReclaim.cancel = prevCancel
		startupHLSReclaim.runDone = prevRunDone
		startupHLSReclaim.nextRunDone = prevNextRunDone
		startupHLSReclaim.nextTempBase = prevNextTempBase
		startupHLSReclaim.nextOpts = prevNextOpts
		testStartupReclaimOpts = prevOpts
		startupHLSReclaim.mu.Unlock()
	})
}

func TestReclaimStaleFFmpegHLSDirs_UnlockedOrphanReclaimedImmediately(t *testing.T) {
	tempBase := t.TempDir()
	orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"index.m3u8":     []byte("#EXTM3U\n"),
		"index.m3u8.tmp": []byte("#EXTM3U\n"),
		"init.mp4":       []byte("init"),
		"seg_00000.ts":   []byte("ts-payload"),
		"seg_00001.m4s":  []byte("m4s-payload"),
	})

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 1 {
		res := reclaimStaleFFmpegHLSDirsOnce(context.Background(), tempBase, ffmpegHLSReclaimOptions{})
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 1 (diag=%+v)", reclaimed, res)
	}
	if _, err := os.Stat(orphanDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphaned kankan-hls dir still exists after reclaim: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphaned lock file still exists after reclaim: %v", err)
	}
}

func TestReclaimStaleFFmpegHLSDirs_CrashInterruptedCleanupAndOrphanLock(t *testing.T) {
	tempBase := t.TempDir()

	// 1. Simulate a crash right after renaming kankan-hls-* -> .cleanup-kankan-hls-*.
	dir1, lock1 := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("interrupted-cleanup"),
	})
	cleanupDir1 := filepath.Join(filepath.Dir(dir1), ffmpegHLSCleanupPrefix+filepath.Base(dir1))
	if err := os.Rename(dir1, cleanupDir1); err != nil {
		t.Fatal(err)
	}

	// 2. Simulate a crash right after locking .lock and before staging/creating dir.
	dir2, lock2 := createOrphanSessionInNamespace(t, tempBase, nil)
	if err := os.RemoveAll(dir2); err != nil {
		t.Fatal(err)
	}

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 1 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 1 (interrupted cleanup dir)", reclaimed)
	}
	for _, p := range []string{cleanupDir1, lock1, lock2} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s to be removed, stat err=%v", p, err)
		}
	}
}

func TestReclaimStaleFFmpegHLSDirs_PreservesActivelyLockedDir(t *testing.T) {
	tempBase := t.TempDir()
	h, err := createLockedFFmpegHLSSessionDir(tempBase)
	if err != nil {
		t.Fatalf("createLockedFFmpegHLSSessionDir: %v", err)
	}
	defer h.CleanupAndClose()

	// Unregister the in-process active entry so this directly exercises
	// cross-process OS kernel lock protection alone.
	if h.releaseActive != nil {
		h.releaseActive()
		h.releaseActive = nil
	}

	segPath := filepath.Join(h.Dir(), "seg_00000.ts")
	if err := os.WriteFile(segPath, []byte("live-segment"), 0o600); err != nil {
		t.Fatal(err)
	}

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 0 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 0 while lock is held", reclaimed)
	}
	if data, err := os.ReadFile(segPath); err != nil || string(data) != "live-segment" {
		t.Fatalf("live session segment altered or missing: data=%q err=%v", data, err)
	}

	liveDir := h.Dir()
	liveLock := h.LockPath()
	h.CloseLockOnly()
	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 1 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs after unlock = %d, want 1", reclaimed)
	}
	if _, err := os.Stat(liveDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unlocked dir still exists after reclaim: %v", err)
	}
	if _, err := os.Stat(liveLock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unlocked lock file still exists after reclaim: %v", err)
	}
}

func TestReclaimStaleFFmpegHLSDirs_PreservesInProcessActiveDir(t *testing.T) {
	tempBase := t.TempDir()
	orphanDir, _ := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("active"),
	})
	unregister := registerActiveFFmpegHLSDir(orphanDir)
	defer unregister()

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 0 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 0 for in-process active dir", reclaimed)
	}
	if _, err := os.Stat(orphanDir); err != nil {
		t.Fatalf("in-process active dir was removed: %v", err)
	}

	unregister()
	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 1 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs after unregister = %d, want 1", reclaimed)
	}
}

func TestReclaimStaleFFmpegHLSDirs_NeverDeletesLegacyLocklessDirs(t *testing.T) {
	tempBase := t.TempDir()
	oldTime := time.Now().Add(-24 * time.Hour)

	// 1. Aged empty lockless dir in top-level tempBase (e.g. a suspended
	// previous-version relay right after MkdirTemp). MUST be preserved.
	topEmpty, err := os.MkdirTemp(tempBase, "kankan-hls-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(topEmpty, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// 2. Aged non-empty lockless dir in top-level tempBase. MUST be preserved.
	topNonEmpty, err := os.MkdirTemp(tempBase, "kankan-hls-*")
	if err != nil {
		t.Fatal(err)
	}
	seg := filepath.Join(topNonEmpty, "seg_00000.ts")
	if err := os.WriteFile(seg, []byte("older-build-live"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(seg, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(topNonEmpty, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// 3. Aged empty lockless dir inside private namespace. MUST be preserved.
	nsRoot, nsPath, err := openOrCreateHLSNamespace(tempBase, true)
	if err != nil {
		t.Fatal(err)
	}
	_ = nsRoot.Close()
	nsEmpty := filepath.Join(nsPath, "kankan-hls-lockless-empty")
	if err := os.Mkdir(nsEmpty, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(nsEmpty, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 0 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 0 (lockless dirs must never be deleted)", reclaimed)
	}
	for _, wantKept := range []string{topEmpty, topNonEmpty, seg, nsEmpty} {
		if _, err := os.Stat(wantKept); err != nil {
			t.Errorf("expected lockless path %s to be preserved, stat err=%v", wantKept, err)
		}
	}
}

func TestCreateLockedSessionDir_RetriesIfLockUnlinkedBeforeAcquire(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unlinking an open file inode before flock tests POSIX open-unlinked inode semantics")
	}
	tempBase := t.TempDir()

	var fired atomic.Int32
	prevHook := testAfterLockOpenBeforeLockFn
	testAfterLockOpenBeforeLockFn = func(nsRoot *os.Root, lockName string) {
		if fired.Add(1) == 1 {
			// Simulate a racing reclaimer locking and unlinking lockName while
			// the creator was paused between OpenFile and tryLock.
			_ = removeFileOnlyAt(nsRoot, lockName)
		}
	}
	t.Cleanup(func() { testAfterLockOpenBeforeLockFn = prevHook })

	h, err := createLockedFFmpegHLSSessionDir(tempBase)
	if err != nil {
		t.Fatalf("createLockedFFmpegHLSSessionDir: %v", err)
	}
	defer h.CleanupAndClose()

	if fired.Load() < 2 {
		t.Fatalf("expected creator to retry after unlinked lock inode; attempts=%d", fired.Load())
	}
	// The returned session's lock file MUST exist on disk and match the locked FD.
	diskInfo, err := os.Lstat(h.LockPath())
	if err != nil {
		t.Fatalf("published session lock path missing on disk: %v", err)
	}
	fdInfo, err := h.lockFile.Stat()
	if err != nil {
		t.Fatalf("lockFile.Stat: %v", err)
	}
	if !os.SameFile(diskInfo, fdInfo) {
		t.Fatal("published session lock FD does not match lock file on disk")
	}
}

func TestReclaimLockedNamespaceEntry_AbortsIfLockReplacedBeforeAcquire(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("replacing an open file inode before flock tests POSIX open-unlinked inode semantics")
	}
	tempBase := t.TempDir()
	orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("keep-on-lock-replace"),
	})

	var replaced atomic.Bool
	prevHook := testAfterLockOpenBeforeLockFn
	testAfterLockOpenBeforeLockFn = func(nsRoot *os.Root, lockName string) {
		if replaced.CompareAndSwap(false, true) {
			_ = removeFileOnlyAt(nsRoot, lockName)
			f, err := nsRoot.OpenFile(lockName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
			if err == nil {
				_ = f.Close()
			}
		}
	}
	t.Cleanup(func() { testAfterLockOpenBeforeLockFn = prevHook })

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 0 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 0 when lock inode changed before lock acquisition", reclaimed)
	}
	if _, err := os.Stat(orphanDir); err != nil {
		t.Fatalf("orphanDir was removed despite lock inode replacement: %v", err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("replacement lock file was removed: %v", err)
	}
}

func TestRemoveLockedSessionDir_AbortsIfSourceSwappedBeforeRename(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory swap race simulation uses POSIX rename")
	}
	tempBase := t.TempDir()
	orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("original"),
	})
	nsPath := filepath.Dir(orphanDir)
	dirName := filepath.Base(orphanDir)
	stashedOrig := filepath.Join(nsPath, "stashed-orig")
	replacementSeg := []byte("replacement-must-survive")

	prevHook := testBeforeRenameFn
	testBeforeRenameFn = func(nsRoot *os.Root, srcName, _ string) {
		if srcName != dirName {
			return
		}
		// Swap dirName with a brand new directory inode right before rename.
		_ = nsRoot.Rename(dirName, "stashed-orig")
		if err := nsRoot.Mkdir(dirName, 0o700); err == nil {
			_ = os.WriteFile(filepath.Join(nsPath, dirName, "seg_00000.ts"), replacementSeg, 0o600)
		}
	}
	t.Cleanup(func() { testBeforeRenameFn = prevHook })

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 0 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 0 when source inode changed before rename", reclaimed)
	}
	// RenameSelfNoReplace re-verifies SameFile under the namespace mutation lock
	// BEFORE renaming, so the swapped replacement is not even moved—its contents
	// remain untouched at orphanDir and .cleanup-<dirName> is never created!
	cleanupPath := filepath.Join(nsPath, ffmpegHLSCleanupPrefix+dirName)
	if _, err := os.Lstat(cleanupPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected cleanup dir %s created despite source swap: err=%v", cleanupPath, err)
	}
	swappedSeg := filepath.Join(orphanDir, "seg_00000.ts")
	if data, err := os.ReadFile(swappedSeg); err != nil || string(data) != string(replacementSeg) {
		t.Fatalf("swapped directory contents were drained or altered: data=%q err=%v", data, err)
	}
	if _, err := os.Stat(stashedOrig); err != nil {
		t.Fatalf("stashed original dir missing: %v", err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("lock file removed despite failed cleanup: %v", err)
	}

	// Subsequent retry/reclaim passes MUST ALSO refuse to touch orphanDir
	// because its identity and marker do not match the session bound in lockFile!
	testBeforeRenameFn = nil
	for retry := 1; retry <= 2; retry++ {
		if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 0 {
			t.Fatalf("retry #%d: ReclaimStaleFFmpegHLSDirs = %d, want 0 (bound dir identity mismatch)", retry, reclaimed)
		}
		if data, err := os.ReadFile(swappedSeg); err != nil || string(data) != string(replacementSeg) {
			t.Fatalf("retry #%d: swapped directory contents altered: data=%q err=%v", retry, data, err)
		}
	}
}

func TestReclaimLockedNamespaceEntry_RefusesUnboundOrCorruptLockIdentity(t *testing.T) {
	tempBase := t.TempDir()
	orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("must-not-delete"),
	})
	// Corrupt/empty the lock file so it has no bound kernel directory identity.
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 0 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 0 for unbound lock identity", reclaimed)
	}
	if data, err := os.ReadFile(filepath.Join(orphanDir, "seg_00000.ts")); err != nil || string(data) != "must-not-delete" {
		t.Fatalf("session file altered despite unbound lock identity: data=%q err=%v", data, err)
	}
}

func TestRenameNoReplaceAt_RefusesToOverwriteExistingDestination(t *testing.T) {
	tempBase := t.TempDir()
	root, err := os.OpenRoot(tempBase)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if err := os.Mkdir(filepath.Join(tempBase, "src"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(tempBase, "dst"), 0o700); err != nil {
		t.Fatal(err)
	}
	dstMarker := filepath.Join(tempBase, "dst", "keep.txt")
	if err := os.WriteFile(dstMarker, []byte("stay"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := renameNoReplaceAt(root, "src", "dst"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("renameNoReplaceAt(src, existing dst) = %v, want os.ErrExist", err)
	}
	if data, err := os.ReadFile(dstMarker); err != nil || string(data) != "stay" {
		t.Fatalf("existing dst was modified: data=%q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(tempBase, "src")); err != nil {
		t.Fatalf("src disappeared on failed no-replace rename: %v", err)
	}
}

func TestReclaimStaleFFmpegHLSDirs_RejectsSubdirectoriesSymlinksAndUnexpectedFiles(t *testing.T) {
	tempBase := t.TempDir()
	outsideVictim := t.TempDir()
	outsideFile := filepath.Join(outsideVictim, "precious.txt")
	if err := os.WriteFile(outsideFile, []byte("do-not-delete"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Orphan containing a subdirectory must NOT be recursively RemoveAll'd.
	dirWithSubdir, lockWithSubdir := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("keep-whole-dir"),
	})
	nestedDir := filepath.Join(dirWithSubdir, "nested")
	if err := os.Mkdir(nestedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	nestedFile := filepath.Join(nestedDir, "keep.txt")
	if err := os.WriteFile(nestedFile, []byte("nested-keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Orphan containing an unexpected non-HLS file must be left completely
	// intact (even its valid seg_00000.ts must not be partially deleted).
	dirWithUnexpected, lockWithUnexpected := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("seg-keep"),
		"notes.txt":    []byte("user-file"),
	})

	// 3. Orphan containing a symlink to outsideFile must be rejected.
	dirWithChildSymlink, _ := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"index.m3u8": []byte("#EXTM3U\n"),
	})
	if err := os.Symlink(outsideFile, filepath.Join(dirWithChildSymlink, "seg_00000.ts")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable on Windows without privilege: %v", err)
		}
		t.Fatal(err)
	}

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 0 {
		t.Fatalf("reclaimed = %d, want 0", reclaimed)
	}

	if data, err := os.ReadFile(outsideFile); err != nil || string(data) != "do-not-delete" {
		t.Fatalf("outsideFile altered: data=%q err=%v", data, err)
	}
	if _, err := os.Stat(lockWithSubdir); err != nil {
		t.Fatalf("lockWithSubdir was unexpectedly removed: %v", err)
	}
	checkPreserved := func(origDir, relFile, want string) {
		t.Helper()
		cleanupDir := filepath.Join(filepath.Dir(origDir), ffmpegHLSCleanupPrefix+filepath.Base(origDir))
		for _, base := range []string{origDir, cleanupDir} {
			if data, err := os.ReadFile(filepath.Join(base, relFile)); err == nil {
				if string(data) != want {
					t.Fatalf("%s content = %q, want %q", relFile, data, want)
				}
				return
			}
		}
		t.Fatalf("expected %s to remain preserved under %s or %s", relFile, origDir, cleanupDir)
	}
	checkPreserved(dirWithSubdir, filepath.Join("nested", "keep.txt"), "nested-keep")
	checkPreserved(dirWithSubdir, "seg_00000.ts", "keep-whole-dir")
	checkPreserved(dirWithUnexpected, "notes.txt", "user-file")
	checkPreserved(dirWithUnexpected, "seg_00000.ts", "seg-keep")
	if _, err := os.Stat(lockWithUnexpected); err != nil {
		t.Fatalf("lockWithUnexpected was unexpectedly removed: %v", err)
	}
}

func TestRemoveDirOnlyAtAndRemoveFileOnlyAtEnforceType(t *testing.T) {
	tempBase := t.TempDir()
	root, err := os.OpenRoot(tempBase)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if err := os.WriteFile(filepath.Join(tempBase, "plain.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeDirOnlyAt(root, "plain.txt"); err == nil {
		t.Fatal("removeDirOnlyAt unexpectedly succeeded on a regular file")
	}
	if _, err := os.Lstat(filepath.Join(tempBase, "plain.txt")); err != nil {
		t.Fatalf("regular file missing after failed removeDirOnlyAt: %v", err)
	}

	emptyTarget := filepath.Join(tempBase, "empty-target")
	if err := os.Mkdir(emptyTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(emptyTarget, filepath.Join(tempBase, "link-to-dir")); err != nil {
			t.Fatal(err)
		}
		if err := removeDirOnlyAt(root, "link-to-dir"); err == nil {
			t.Fatal("removeDirOnlyAt unexpectedly succeeded on a symlink")
		}
		if _, err := os.Lstat(filepath.Join(tempBase, "link-to-dir")); err != nil {
			t.Fatalf("symlink missing after failed removeDirOnlyAt: %v", err)
		}
	}

	if err := removeFileOnlyAt(root, "empty-target"); err == nil {
		t.Fatal("removeFileOnlyAt unexpectedly succeeded on a directory")
	}
	if _, err := os.Lstat(emptyTarget); err != nil {
		t.Fatalf("directory missing after failed removeFileOnlyAt: %v", err)
	}

	if err := removeDirOnlyAt(root, "empty-target"); err != nil {
		t.Fatalf("removeDirOnlyAt on empty dir: %v", err)
	}
	if err := removeFileOnlyAt(root, "plain.txt"); err != nil {
		t.Fatalf("removeFileOnlyAt on regular file: %v", err)
	}
}

func TestTempBaseRejectsNonStickyWritableParentOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sticky/mode bits test")
	}
	outer := t.TempDir()
	// Non-sticky world-writable tempBase must be rejected!
	unsafeBase := filepath.Join(outer, "world-writable-no-sticky")
	if err := os.Mkdir(unsafeBase, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unsafeBase, 0o777); err != nil {
		t.Fatal(err)
	}
	nsName, err := ffmpegHLSNamespaceName()
	if err != nil {
		t.Fatal(err)
	}
	nsPath := filepath.Join(unsafeBase, nsName)
	if err := os.Mkdir(nsPath, 0o700); err != nil {
		t.Fatal(err)
	}
	victimDir := filepath.Join(nsPath, "kankan-hls-victim")
	if err := os.Mkdir(victimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nsPath, "kankan-hls-victim.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := createLockedFFmpegHLSSessionDir(unsafeBase); !errors.Is(err, errUntrustedTempBase) {
		t.Fatalf("createLockedFFmpegHLSSessionDir(non-sticky 0777) err = %v, want errUntrustedTempBase", err)
	}
	if reclaimed := ReclaimStaleFFmpegHLSDirs(unsafeBase); reclaimed != 0 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs(non-sticky 0777) = %d, want 0", reclaimed)
	}
	if _, err := os.Stat(victimDir); err != nil {
		t.Fatalf("victimDir inside untrusted tempBase was touched: %v", err)
	}

	// Sticky 01777 tempBase owned by current user IS trusted.
	stickyBase := filepath.Join(outer, "sticky-tmp")
	if err := os.Mkdir(stickyBase, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stickyBase, os.ModeSticky|0o777); err != nil {
		t.Fatal(err)
	}
	h, err := createLockedFFmpegHLSSessionDir(stickyBase)
	if err != nil {
		t.Fatalf("createLockedFFmpegHLSSessionDir(sticky 01777): %v", err)
	}
	h.CleanupAndClose()
}

func TestNamespaceRejectsNonPrivatePermissionsOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits test")
	}
	tempBase := t.TempDir()
	nsName, err := ffmpegHLSNamespaceName()
	if err != nil {
		t.Fatal(err)
	}
	nsPath := filepath.Join(tempBase, nsName)
	if err := os.Mkdir(nsPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nsPath, 0o755); err != nil {
		t.Fatal(err)
	}
	victimDir := filepath.Join(nsPath, "kankan-hls-victim")
	if err := os.Mkdir(victimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nsPath, "kankan-hls-victim.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := createLockedFFmpegHLSSessionDir(tempBase); !errors.Is(err, errUntrustedNamespace) {
		t.Fatalf("createLockedFFmpegHLSSessionDir(0755 ns) err = %v, want errUntrustedNamespace", err)
	}
	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 0 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 0 for non-private namespace", reclaimed)
	}
	if _, err := os.Stat(victimDir); err != nil {
		t.Fatalf("victimDir inside non-private namespace was touched: %v", err)
	}
}

func TestDrainVerifiedFlatHLSFiles_CancelsPromptlyMidDirectory(t *testing.T) {
	tempBase := t.TempDir()
	files := make(map[string][]byte, 320)
	for i := range 320 {
		files[fmt.Sprintf("seg_%05d.ts", i)] = []byte("x")
	}
	orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, files)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var inspected atomic.Int32
	prevHook := testBeforeDrainEntryFn
	testBeforeDrainEntryFn = func(string) {
		if inspected.Add(1) >= 5 {
			cancel()
		}
	}
	t.Cleanup(func() { testBeforeDrainEntryFn = prevHook })

	res := reclaimStaleFFmpegHLSDirsOnce(ctx, tempBase, ffmpegHLSReclaimOptions{})
	if !res.cancelled {
		t.Fatalf("expected cancelled=true, got %+v", res)
	}
	if got := inspected.Load(); got > 6 {
		t.Fatalf("drain inspected %d entries after cancel threshold 5; expected immediate cancellation", got)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("lock file removed despite cancellation: %v", err)
	}

	testBeforeDrainEntryFn = nil
	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 1 {
		t.Fatalf("resumed ReclaimStaleFFmpegHLSDirs = %d, want 1", reclaimed)
	}
	if _, err := os.Stat(orphanDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphanDir still exists after resumed reclaim: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lockPath still exists after resumed reclaim: %v", err)
	}
}

func TestStartupReclaim_ClosingFirstRelayDoesNotCancelScanWhileSecondAlive(t *testing.T) {
	tempBase := t.TempDir()
	for _, envName := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(envName, tempBase)
	}
	resetStartupReclaimState(t)

	orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("stale"),
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce atomic.Bool
	prevHook := testBeforeDrainEntryFn
	testBeforeDrainEntryFn = func(string) {
		if enteredOnce.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	t.Cleanup(func() { testBeforeDrainEntryFn = prevHook })

	relay1 := NewRelayServer(false)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		_ = relay1.Close()
		t.Fatal("startup reclaim did not start in time")
	}

	// Open a second RelayServer while the startup scan is mid-flight.
	relay2 := NewRelayServer(true)

	// Closing relay1 MUST NOT cancel the in-flight scan (and must not block on
	// the scan!) because relay2 is still alive.
	closeDone := make(chan error, 1)
	go func() { closeDone <- relay1.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			close(release)
			_ = relay2.Close()
			t.Fatalf("relay1.Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(release)
		_ = relay2.Close()
		t.Fatal("relay1.Close blocked while relay2 is still alive")
	}

	// Unblock the scan and verify it completes cleanly under relay2.
	close(release)
	select {
	case <-relay2.reclaimDone:
	case <-time.After(5 * time.Second):
		_ = relay2.Close()
		t.Fatal("startup reclaim did not finish under relay2")
	}
	if err := relay2.Close(); err != nil {
		t.Fatalf("relay2.Close: %v", err)
	}
	if _, err := os.Stat(orphanDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphanDir still exists after scan completed under relay2: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lockPath still exists after scan completed under relay2: %v", err)
	}
	startupHLSReclaim.mu.Lock()
	done := startupHLSReclaim.done
	startupHLSReclaim.mu.Unlock()
	if !done {
		t.Fatal("expected startupHLSReclaim.done=true after clean completion")
	}
}

func TestStartupReclaim_ResumesAfterAllRelaysCloseEarly(t *testing.T) {
	tempBase := t.TempDir()
	for _, envName := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(envName, tempBase)
	}
	resetStartupReclaimState(t)

	orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("stale"),
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce atomic.Bool
	prevHook := testBeforeDrainEntryFn
	testBeforeDrainEntryFn = func(string) {
		if enteredOnce.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	t.Cleanup(func() { testBeforeDrainEntryFn = prevHook })

	relay1 := NewRelayServer(false)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		_ = relay1.Close()
		t.Fatal("startup reclaim did not start in time")
	}

	// Unblock the drain hook right as relay1 closes so the goroutine sees
	// ctx.Err() != nil immediately and exits without completing.
	closeErrCh := make(chan error, 1)
	go func() { closeErrCh <- relay1.Close() }()
	time.Sleep(15 * time.Millisecond)
	close(release)
	if err := <-closeErrCh; err != nil {
		t.Fatalf("relay1.Close: %v", err)
	}

	startupHLSReclaim.mu.Lock()
	doneAfterCancel := startupHLSReclaim.done
	inFlightAfterCancel := startupHLSReclaim.inFlight
	startupHLSReclaim.mu.Unlock()
	if doneAfterCancel || inFlightAfterCancel {
		t.Fatalf("after early close: done=%v inFlight=%v, want false/false", doneAfterCancel, inFlightAfterCancel)
	}

	// Subsequent NewRelayServer resumes and completes the startup scan.
	testBeforeDrainEntryFn = nil
	relay2 := NewRelayServer(false)
	if relay2.reclaimDone == nil {
		_ = relay2.Close()
		t.Fatal("relay2 did not resume cancelled startup reclamation")
	}
	select {
	case <-relay2.reclaimDone:
	case <-time.After(5 * time.Second):
		_ = relay2.Close()
		t.Fatal("resumed startup reclamation did not complete")
	}
	if err := relay2.Close(); err != nil {
		t.Fatalf("relay2.Close: %v", err)
	}
	if _, err := os.Stat(orphanDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphanDir still exists after resumed scan: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lockPath still exists after resumed scan: %v", err)
	}
}

func TestStartupReclaim_NeverStarvesTailPastManyPersistentEntries(t *testing.T) {
	tempBase := t.TempDir()
	nsRoot, nsPath, err := openOrCreateHLSNamespace(tempBase, true)
	if err != nil {
		t.Fatal(err)
	}
	_ = nsRoot.Close()

	// Create 30 persistent non-reclaimable entries inside the namespace so
	// with maxScanEntries=2 and maxCandidates=1, scanning requires >15 slices.
	for i := range 30 {
		if err := os.WriteFile(filepath.Join(nsPath, fmt.Sprintf("keep-%02d.txt", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var orphans []string
	for range 5 {
		dir, _ := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
			"seg_00000.ts": []byte("stale"),
		})
		orphans = append(orphans, dir)
	}

	completed := runStartupReclaimLoop(context.Background(), tempBase, ffmpegHLSReclaimOptions{
		maxScanEntries: 2,
		maxCandidates:  1,
		followUpDelay:  time.Millisecond,
	})
	if !completed {
		t.Fatal("runStartupReclaimLoop returned false, want true")
	}
	for _, dir := range orphans {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("orphan %s still exists (tail starved): %v", dir, err)
		}
	}
}

func TestStartupReclaim_TransientReadDirErrorRetriesAndDoesNotMarkDoneOnFailure(t *testing.T) {
	t.Run("retries transient I/O error and completes", func(t *testing.T) {
		tempBase := t.TempDir()
		orphanDir, _ := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
			"seg_00000.ts": []byte("stale"),
		})

		var calls atomic.Int32
		prevHook := testBeforeNamespaceReaddirFn
		testBeforeNamespaceReaddirFn = func() error {
			if calls.Add(1) <= 2 {
				return errors.New("injected transient EIO")
			}
			return nil
		}
		t.Cleanup(func() { testBeforeNamespaceReaddirFn = prevHook })

		completed := runStartupReclaimLoop(context.Background(), tempBase, ffmpegHLSReclaimOptions{
			followUpDelay:     time.Millisecond,
			ioErrorRetryDelay: time.Millisecond,
			maxIOErrorRetries: 3,
		})
		if !completed {
			t.Fatal("expected runStartupReclaimLoop to recover after transient I/O errors")
		}
		if _, err := os.Stat(orphanDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphanDir still exists after retry recovery: %v", err)
		}
	})

	t.Run("persistent I/O error returns false and does not mark done", func(t *testing.T) {
		tempBase := t.TempDir()
		orphanDir, _ := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
			"seg_00000.ts": []byte("stale"),
		})

		prevHook := testBeforeNamespaceReaddirFn
		testBeforeNamespaceReaddirFn = func() error {
			return errors.New("injected persistent EIO")
		}
		t.Cleanup(func() { testBeforeNamespaceReaddirFn = prevHook })

		completed := runStartupReclaimLoop(context.Background(), tempBase, ffmpegHLSReclaimOptions{
			followUpDelay:     time.Millisecond,
			ioErrorRetryDelay: time.Millisecond,
			maxIOErrorRetries: 2,
		})
		if completed {
			t.Fatal("runStartupReclaimLoop returned true despite persistent Readdirnames I/O errors")
		}
		if _, err := os.Stat(orphanDir); err != nil {
			t.Fatalf("orphanDir should still exist when scan failed: %v", err)
		}
	})
}

func TestStartupReclaim_TransientLockUnlinkErrorRetriesAndPreventsFalseDone(t *testing.T) {
	t.Run("retries transient lock unlink error and completes", func(t *testing.T) {
		tempBase := t.TempDir()
		orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
			"seg_00000.ts": []byte("stale"),
		})

		var calls atomic.Int32
		prevHook := testBeforeLockUnlinkFn
		testBeforeLockUnlinkFn = func(string) error {
			if calls.Add(1) == 1 {
				return errors.New("injected transient lock unlink EIO")
			}
			return nil
		}
		t.Cleanup(func() { testBeforeLockUnlinkFn = prevHook })

		completed := runStartupReclaimLoop(context.Background(), tempBase, ffmpegHLSReclaimOptions{
			followUpDelay:     time.Millisecond,
			ioErrorRetryDelay: time.Millisecond,
			maxIOErrorRetries: 3,
		})
		if !completed {
			t.Fatal("expected runStartupReclaimLoop to retry and complete after transient lock unlink error")
		}
		if _, err := os.Stat(orphanDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphanDir still exists: %v", err)
		}
		if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("lockPath still exists after retry: %v", err)
		}
	})

	t.Run("persistent lock unlink error prevents done=true", func(t *testing.T) {
		tempBase := t.TempDir()
		_, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
			"seg_00000.ts": []byte("stale"),
		})

		prevHook := testBeforeLockUnlinkFn
		testBeforeLockUnlinkFn = func(string) error {
			return errors.New("injected persistent lock unlink EIO")
		}
		t.Cleanup(func() { testBeforeLockUnlinkFn = prevHook })

		completed := runStartupReclaimLoop(context.Background(), tempBase, ffmpegHLSReclaimOptions{
			followUpDelay:     time.Millisecond,
			ioErrorRetryDelay: time.Millisecond,
			maxIOErrorRetries: 2,
		})
		if completed {
			t.Fatal("runStartupReclaimLoop returned true despite persistent lock unlink failure")
		}
		if _, err := os.Stat(lockPath); err != nil {
			t.Fatalf("lockPath missing despite injected unlink failure: %v", err)
		}
	})
}

func TestStartupReclaim_NewRelayAttachingDuringCancellationChainsSuccessor(t *testing.T) {
	tempBase := t.TempDir()
	for _, envName := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(envName, tempBase)
	}
	resetStartupReclaimState(t)

	orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("stale"),
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce atomic.Bool
	prevHook := testBeforeDrainEntryFn
	testBeforeDrainEntryFn = func(string) {
		if enteredOnce.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	t.Cleanup(func() { testBeforeDrainEntryFn = prevHook })

	relay1 := NewRelayServer(false)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		_ = relay1.Close()
		t.Fatal("startup reclaim did not start in time")
	}

	// Start closing relay1 while run #1 is blocked in the drain hook.
	closeErrCh := make(chan error, 1)
	go func() { closeErrCh <- relay1.Close() }()

	// Wait deterministically until detach1 has set stopping=true and cancelled run #1.
	deadline := time.Now().Add(2 * time.Second)
	for {
		startupHLSReclaim.mu.Lock()
		isStopping := startupHLSReclaim.stopping && startupHLSReclaim.inFlight
		startupHLSReclaim.mu.Unlock()
		if isStopping {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			<-closeErrCh
			t.Fatal("timed out waiting for coordinator to enter stopping state")
		}
		time.Sleep(time.Millisecond)
	}

	// Attach relay2 RIGHT IN THE CANCELLATION WINDOW before run #1 exits!
	relay2 := NewRelayServer(true)
	if relay2.reclaimDone == nil {
		close(release)
		<-closeErrCh
		_ = relay2.Close()
		t.Fatal("relay2 attaching during cancellation received nil reclaimDone")
	}
	if relay2.reclaimDone == relay1.reclaimDone {
		close(release)
		<-closeErrCh
		_ = relay2.Close()
		t.Fatal("relay2 received dying run's channel instead of a fresh successor channel")
	}

	// Unblock run #1: relay1.Close must finish promptly AND run #2 must
	// automatically launch and reclaim the orphan under relay2!
	close(release)
	select {
	case err := <-closeErrCh:
		if err != nil {
			_ = relay2.Close()
			t.Fatalf("relay1.Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = relay2.Close()
		t.Fatal("relay1.Close hung waiting on dying run")
	}

	select {
	case <-relay2.reclaimDone:
	case <-time.After(5 * time.Second):
		_ = relay2.Close()
		t.Fatal("chained successor startup scan did not complete under relay2")
	}
	if err := relay2.Close(); err != nil {
		t.Fatalf("relay2.Close: %v", err)
	}
	if _, err := os.Stat(orphanDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphanDir still exists after chained successor scan: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lockPath still exists after chained successor scan: %v", err)
	}
	startupHLSReclaim.mu.Lock()
	done := startupHLSReclaim.done
	startupHLSReclaim.mu.Unlock()
	if !done {
		t.Fatal("expected startupHLSReclaim.done=true after chained successor scan")
	}
}

func TestStartupReclaim_DetachedLastRelayDoesNotWaitForSubsequentNewRelayScan(t *testing.T) {
	tempBase := t.TempDir()
	for _, envName := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(envName, tempBase)
	}
	resetStartupReclaimState(t)

	orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("stale"),
	})

	run1Entered := make(chan struct{})
	run1Release := make(chan struct{})
	run2Entered := make(chan struct{})
	run2Release := make(chan struct{})
	var drainHits atomic.Int32
	prevHook := testBeforeDrainEntryFn
	testBeforeDrainEntryFn = func(string) {
		switch drainHits.Add(1) {
		case 1:
			close(run1Entered)
			<-run1Release
		case 2:
			close(run2Entered)
			<-run2Release
		}
	}
	t.Cleanup(func() { testBeforeDrainEntryFn = prevHook })

	relay1 := NewRelayServer(false)
	select {
	case <-run1Entered:
	case <-time.After(5 * time.Second):
		close(run1Release)
		close(run2Release)
		_ = relay1.Close()
		t.Fatal("startup reclaim run #1 did not enter drain in time")
	}

	// Close relay1 so run #1 enters stopping=true while blocked on run1Release.
	close1Err := make(chan error, 1)
	go func() { close1Err <- relay1.Close() }()
	for {
		startupHLSReclaim.mu.Lock()
		isStopping := startupHLSReclaim.stopping && startupHLSReclaim.inFlight
		startupHLSReclaim.mu.Unlock()
		if isStopping {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// Attach relay2 (queues nextRunDone) and immediately begin closing relay2
	// BEFORE run #1 exits (clearing nextRunDone and waiting ONLY on run #1).
	relay2 := NewRelayServer(true)
	close2Err := make(chan error, 1)
	go func() { close2Err <- relay2.Close() }()
	for {
		startupHLSReclaim.mu.Lock()
		cleared := startupHLSReclaim.activeRelays == 0 && startupHLSReclaim.nextRunDone == nil
		startupHLSReclaim.mu.Unlock()
		if cleared {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// Attach relay3 BEFORE run #1 exits: relay3 allocates a fresh successor run
	// (run #2) that will block on run2Release!
	relay3 := NewRelayServer(true)

	// Unblock run #1: BOTH relay1.Close and relay2.Close MUST return immediately
	// while run #2 is STILL BLOCKED under relay3!
	close(run1Release)

	select {
	case err := <-close1Err:
		if err != nil {
			close(run2Release)
			_ = relay3.Close()
			t.Fatalf("relay1.Close: %v", err)
		}
	case <-time.After(3 * time.Second):
		close(run2Release)
		_ = relay3.Close()
		t.Fatal("relay1.Close blocked on relay3's successor scan")
	}

	select {
	case err := <-close2Err:
		if err != nil {
			close(run2Release)
			_ = relay3.Close()
			t.Fatalf("relay2.Close: %v", err)
		}
	case <-time.After(3 * time.Second):
		close(run2Release)
		_ = relay3.Close()
		t.Fatal("relay2.Close blocked on relay3's fresh uncancelled scan")
	}

	// Confirm run #2 actually started under relay3 and was still blocked when
	// relay2.Close returned!
	select {
	case <-run2Entered:
	case <-time.After(3 * time.Second):
		close(run2Release)
		_ = relay3.Close()
		t.Fatal("relay3's successor scan did not start")
	}

	close(run2Release)
	select {
	case <-relay3.reclaimDone:
	case <-time.After(5 * time.Second):
		_ = relay3.Close()
		t.Fatal("relay3's successor scan did not complete")
	}
	if err := relay3.Close(); err != nil {
		t.Fatalf("relay3.Close: %v", err)
	}
	if _, err := os.Stat(orphanDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphanDir still exists: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lockPath still exists: %v", err)
	}
}

func readLockStateFromPath(t *testing.T, lockPath string) hlsLockState {
	t.Helper()
	f, err := os.Open(lockPath)
	if err != nil {
		t.Fatalf("open lock file %s: %v", lockPath, err)
	}
	defer f.Close()
	st, err := readLockState(f)
	if err != nil {
		t.Fatalf("readLockState(%s): %v", lockPath, err)
	}
	return st
}

func TestReclaimStaleFFmpegHLSDirs_CrashInterruptedStageEmptyShellAndUnverifiedCleanup(t *testing.T) {
	tempBase := t.TempDir()

	// 1. Crash-interrupted .stage-<stageTok> with matching .kankan-hls.id -> reclaimed.
	d1, l1 := createOrphanSessionInNamespace(t, tempBase, nil)
	st1 := readLockStateFromPath(t, l1)
	if !st1.valid || st1.stageTok == "" {
		t.Fatalf("expected v3 lock state with stageTok, got %+v", st1)
	}
	stage1 := filepath.Join(filepath.Dir(d1), ffmpegHLSStagePrefix+st1.stageTok)
	if err := os.Rename(d1, stage1); err != nil {
		t.Fatal(err)
	}

	// 2. Crash-interrupted .stage-<stageTok> strictly empty WITH matching persistent
	// dir_id in lock (crash after persisting dir_id and before moving .marker-* in) -> reclaimed.
	d2, l2 := createOrphanSessionInNamespace(t, tempBase, nil)
	st2 := readLockStateFromPath(t, l2)
	if err := os.Remove(filepath.Join(d2, ffmpegHLSIDFileName)); err != nil {
		t.Fatal(err)
	}
	stage2 := filepath.Join(filepath.Dir(d2), ffmpegHLSStagePrefix+st2.stageTok)
	if err := os.Rename(d2, stage2); err != nil {
		t.Fatal(err)
	}

	// 2b. Crash-leftover sibling .marker-<stageTok> with matching nonce -> marker + lock reclaimed.
	d2m, l2m := createOrphanSessionInNamespace(t, tempBase, nil)
	st2m := readLockStateFromPath(t, l2m)
	markerContent, err := os.ReadFile(filepath.Join(d2m, ffmpegHLSIDFileName))
	if err != nil {
		t.Fatal(err)
	}
	marker2m := filepath.Join(filepath.Dir(d2m), ffmpegHLSMarkerPrefix+st2m.stageTok)
	if err := os.WriteFile(marker2m, markerContent, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(d2m); err != nil {
		t.Fatal(err)
	}

	// 2c. Sibling .marker-<stageTok> with WRONG nonce -> MUST NOT be deleted; lock retained.
	d2bad, l2bad := createOrphanSessionInNamespace(t, tempBase, nil)
	st2bad := readLockStateFromPath(t, l2bad)
	marker2bad := filepath.Join(filepath.Dir(d2bad), ffmpegHLSMarkerPrefix+st2bad.stageTok)
	if err := os.WriteFile(marker2bad, []byte(ffmpegHLSNoncePrefix+"00000000000000000000000000000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(d2bad); err != nil {
		t.Fatal(err)
	}

	// 2d. Crash right after Mkdir(.stage-<stageTok>) before recording dir_id
	// (st.dirID == "", sibling .marker-<stageTok> verified with matching nonce,
	// and .stage-<stageTok> strictly empty) -> recovered cleanly in order
	// (stage first, then marker, then lock)!
	d2pre, l2pre := createOrphanSessionInNamespace(t, tempBase, nil)
	st2pre := readLockStateFromPath(t, l2pre)
	if err := os.RemoveAll(d2pre); err != nil {
		t.Fatal(err)
	}
	preState := hlsLockState{valid: true, nonce: st2pre.nonce, stageTok: st2pre.stageTok}
	if err := os.WriteFile(l2pre, []byte(formatLockStateV3Record(preState)), 0o600); err != nil {
		t.Fatal(err)
	}
	stage2pre := filepath.Join(filepath.Dir(d2pre), ffmpegHLSStagePrefix+st2pre.stageTok)
	marker2pre := filepath.Join(filepath.Dir(d2pre), ffmpegHLSMarkerPrefix+st2pre.stageTok)
	if err := os.Mkdir(stage2pre, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker2pre, []byte(st2pre.nonce+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2e. Same pre-dir_id state (st.dirID == ""), with sibling marker missing ->
	// empty .stage-<stageTok> MUST BE STRICTLY REFUSED!
	d2nomark, l2nomark := createOrphanSessionInNamespace(t, tempBase, nil)
	st2nomark := readLockStateFromPath(t, l2nomark)
	if err := os.RemoveAll(d2nomark); err != nil {
		t.Fatal(err)
	}
	noMarkState := hlsLockState{valid: true, nonce: st2nomark.nonce, stageTok: st2nomark.stageTok}
	if err := os.WriteFile(l2nomark, []byte(formatLockStateV3Record(noMarkState)), 0o600); err != nil {
		t.Fatal(err)
	}
	stage2nomark := filepath.Join(filepath.Dir(d2nomark), ffmpegHLSStagePrefix+st2nomark.stageTok)
	if err := os.Mkdir(stage2nomark, 0o700); err != nil {
		t.Fatal(err)
	}

	// 3. Empty kankan-hls-* dir WITHOUT .kankan-hls.id -> STRICTLY REFUSED
	// (zero unverified empty-directory deletion exceptions!).
	d3, l3 := createOrphanSessionInNamespace(t, tempBase, nil)
	if err := os.Remove(filepath.Join(d3, ffmpegHLSIDFileName)); err != nil {
		t.Fatal(err)
	}

	// 4. Empty .cleanup-kankan-hls-* WITHOUT .kankan-hls.id and WITHOUT finalizing -> STRICTLY REFUSED.
	d4, l4 := createOrphanSessionInNamespace(t, tempBase, nil)
	if err := os.Remove(filepath.Join(d4, ffmpegHLSIDFileName)); err != nil {
		t.Fatal(err)
	}
	cleanup4 := filepath.Join(filepath.Dir(d4), ffmpegHLSCleanupPrefix+filepath.Base(d4))
	if err := os.Rename(d4, cleanup4); err != nil {
		t.Fatal(err)
	}

	// 5. Pre-upgrade 0-byte lock file with strictly empty dir -> STRICTLY REFUSED
	// (unbound directory is NEVER deleted!).
	d5, l5 := createOrphanSessionInNamespace(t, tempBase, nil)
	if err := os.Remove(filepath.Join(d5, ffmpegHLSIDFileName)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l5, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// 6. Pre-upgrade 0-byte orphan lock file with NO associated dir -> lock cleanly removed.
	d6, l6 := createOrphanSessionInNamespace(t, tempBase, nil)
	if err := os.RemoveAll(d6); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l6, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 3 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 3 (stage1 + persistent dir_id stage2 + marker-proven pre-dir_id stage2pre)", reclaimed)
	}
	for _, wantGone := range []string{stage1, l1, stage2, l2, marker2m, l2m, stage2pre, marker2pre, l2pre, l6} {
		if _, err := os.Stat(wantGone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s to be reclaimed, stat err=%v", wantGone, err)
		}
	}
	for _, wantKept := range []string{marker2bad, l2bad, stage2nomark, l2nomark, d3, l3, cleanup4, l4, d5, l5} {
		if _, err := os.Stat(wantKept); err != nil {
			t.Errorf("expected unverified entry %s to be strictly preserved, stat err=%v", wantKept, err)
		}
	}
}

func TestDrainVerifiedFlatHLSFiles_UnlinksMarkerLastAndResumesOnCancel(t *testing.T) {
	tempBase := t.TempDir()
	files := make(map[string][]byte, 20)
	for i := range 20 {
		files[fmt.Sprintf("seg_%05d.ts", i)] = []byte("x")
	}
	orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, files)
	cleanupDir := filepath.Join(filepath.Dir(orphanDir), ffmpegHLSCleanupPrefix+filepath.Base(orphanDir))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Cancel mid-deletion (after Pass 1 finishes verifying 21 files + 5 files deleted in Pass 2).
	var calls atomic.Int32
	prevHook := testBeforeDrainEntryFn
	testBeforeDrainEntryFn = func(string) {
		if calls.Add(1) >= 26 {
			cancel()
		}
	}
	t.Cleanup(func() { testBeforeDrainEntryFn = prevHook })

	res := reclaimStaleFFmpegHLSDirsOnce(ctx, tempBase, ffmpegHLSReclaimOptions{})
	if !res.cancelled {
		t.Fatalf("expected cancelled=true, got %+v", res)
	}
	// .kankan-hls.id MUST still exist inside .cleanup-* so resumed scan recognizes it!
	if _, err := os.Stat(filepath.Join(cleanupDir, ffmpegHLSIDFileName)); err != nil {
		t.Fatalf(".kankan-hls.id was unlinked before remaining segments were drained: %v", err)
	}

	testBeforeDrainEntryFn = nil
	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 1 {
		t.Fatalf("resumed ReclaimStaleFFmpegHLSDirs = %d, want 1", reclaimed)
	}
	if _, err := os.Stat(cleanupDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanupDir still exists after resume: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lockPath still exists after resume: %v", err)
	}
}

func TestRemoveLockedSessionDir_RenameErrNotExistWithSurvivingEntryReportsTransient(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hook renames dirName right before renameNoReplaceAt")
	}
	tempBase := t.TempDir()
	orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("stale"),
	})
	nsPath := filepath.Dir(orphanDir)
	dirName := filepath.Base(orphanDir)

	prevHook := testBeforeRenameFn
	testBeforeRenameFn = func(nsRoot *os.Root, srcName, dstName string) {
		if srcName == dirName {
			// Move dirName directly to cleanupName right before renameNoReplaceAt
			// so renameNoReplaceAt gets ENOENT while cleanupName still exists!
			_ = nsRoot.Rename(srcName, dstName)
		}
	}
	t.Cleanup(func() { testBeforeRenameFn = prevHook })

	res := reclaimStaleFFmpegHLSDirsOnce(context.Background(), tempBase, ffmpegHLSReclaimOptions{})
	if !res.hadIOErr {
		t.Fatalf("expected hadIOErr=true when rename returned ENOENT with surviving cleanup dir, got %+v", res)
	}
	// Next pass (without the hook) recovers and cleans up cleanly!
	testBeforeRenameFn = nil
	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 1 {
		t.Fatalf("retry ReclaimStaleFFmpegHLSDirs = %d, want 1", reclaimed)
	}
	if _, err := os.Stat(filepath.Join(nsPath, ffmpegHLSCleanupPrefix+dirName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup dir still exists after retry: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lockPath still exists after retry: %v", err)
	}
}

func TestDeletePinnedDirHandle_SucceedsWithOpenFDOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX open-FD unlinkat(AT_REMOVEDIR) test")
	}
	tempBase := t.TempDir()
	root, err := os.OpenRoot(tempBase)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.Mkdir("pinned-empty", 0o700); err != nil {
		t.Fatal(err)
	}
	pinned, err := openPinnedSessionDir(root, "pinned-empty")
	if err != nil {
		t.Fatalf("openPinnedSessionDir: %v", err)
	}
	if !pinned.Info().IsDir() || pinned.DirID() == "" {
		_ = pinned.Close()
		t.Fatalf("expected valid directory info and dirID, got info=%v dirID=%q", pinned.Info(), pinned.DirID())
	}
	if err := pinned.DeleteSelf(context.Background(), root, "pinned-empty"); err != nil {
		t.Fatalf("DeleteSelf: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tempBase, "pinned-empty")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pinned-empty still exists after DeleteSelf: %v", err)
	}
}

func TestLockStateV3AppendOnlyJournalRecoversFromTruncatedTrailingLine(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "kankan-hls-journal.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	nonce, err := newSessionNonce()
	if err != nil {
		t.Fatal(err)
	}
	stageTok, err := randomHexToken(16)
	if err != nil {
		t.Fatal(err)
	}

	st1 := hlsLockState{valid: true, nonce: nonce, stageTok: stageTok}
	if err := appendLockState(f, st1); err != nil {
		t.Fatalf("appendLockState(st1): %v", err)
	}
	st2 := hlsLockState{valid: true, nonce: nonce, stageTok: stageTok, dirID: "darwin:1:2:3:4:5"}
	if err := appendLockState(f, st2); err != nil {
		t.Fatalf("appendLockState(st2): %v", err)
	}

	// Simulate a mid-append crash leaving a truncated / CRC-corrupt trailing line
	// WITHOUT a trailing newline and WITHOUT truncating previous valid records!
	if _, err := f.Seek(0, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("v3 deadbeef nonce=" + nonce + " stage=" + stageTok[:8]); err != nil {
		t.Fatal(err)
	}

	got, err := readLockState(f)
	if err != nil {
		t.Fatalf("readLockState after truncated append: %v", err)
	}
	if !got.valid || got.nonce != st2.nonce || got.stageTok != st2.stageTok || got.dirID != st2.dirID || got.finalizing != "" {
		t.Fatalf("readLockState = %+v, want %+v", got, st2)
	}

	// Appending a subsequent valid finalizing record DIRECTLY after the torn
	// partial line (NO manual newline!) MUST NOT fuse with the torn line—
	// appendLockState prefixes '\n' so readLockState cleanly parses st3!
	st3 := hlsLockState{valid: true, nonce: nonce, stageTok: stageTok, dirID: st2.dirID, finalizing: st2.dirID}
	if err := appendLockState(f, st3); err != nil {
		t.Fatalf("appendLockState(st3): %v", err)
	}
	got3, err := readLockState(f)
	if err != nil {
		t.Fatalf("readLockState after st3: %v", err)
	}
	if !got3.valid || got3.finalizing != st3.finalizing {
		t.Fatalf("readLockState(st3) = %+v, want finalizing=%q", got3, st3.finalizing)
	}

	// An unterminated v3 line (even with valid CRC, missing trailing '\n') is
	// ignored until newline-terminated.
	untermPath := filepath.Join(t.TempDir(), "kankan-hls-unterm.lock")
	recNoNL := strings.TrimSuffix(formatLockStateV3Record(st1), "\n")
	if err := os.WriteFile(untermPath, []byte(recNoNL), 0o600); err != nil {
		t.Fatal(err)
	}
	uf, err := os.Open(untermPath)
	if err != nil {
		t.Fatal(err)
	}
	defer uf.Close()
	if gotU, err := readLockState(uf); err != nil || gotU.valid {
		t.Fatalf("unterminated v3 record should be ignored, got %+v err=%v", gotU, err)
	}

	// Torn v3 append on top of a legacy v1 lock file MUST still recover the
	// intact v1 nonce instead of stranding the marked session directory.
	v1TornPath := filepath.Join(t.TempDir(), "kankan-hls-v1-torn.lock")
	if err := os.WriteFile(v1TornPath, []byte(nonce+"\n\nv3 deadbeef nonce="+nonce[:20]), 0o600); err != nil {
		t.Fatal(err)
	}
	v1f, err := os.Open(v1TornPath)
	if err != nil {
		t.Fatal(err)
	}
	defer v1f.Close()
	if gotV1, err := readLockState(v1f); err != nil || !gotV1.valid || gotV1.nonce != nonce {
		t.Fatalf("v1 lock with torn v3 append = %+v err=%v, want valid nonce=%q", gotV1, err, nonce)
	}

	// Torn v3 append on top of a legacy v2 lock file MUST still recover the
	// intact v2 prefix.
	v2TornPath := filepath.Join(t.TempDir(), "kankan-hls-v2-torn.lock")
	v2Content := ffmpegHLSLockV2Header + "\nnonce=" + nonce + "\ndir_id=unix:1:2\n\nv3 deadbeef non"
	if err := os.WriteFile(v2TornPath, []byte(v2Content), 0o600); err != nil {
		t.Fatal(err)
	}
	v2f, err := os.Open(v2TornPath)
	if err != nil {
		t.Fatal(err)
	}
	defer v2f.Close()
	if gotV2, err := readLockState(v2f); err != nil || !gotV2.valid || !gotV2.legacyDirID || gotV2.nonce != nonce || gotV2.dirID != "unix:1:2" {
		t.Fatalf("v2 lock with torn v3 append = %+v err=%v, want valid legacy v2 state", gotV2, err)
	}
}

func TestReclaimStaleFFmpegHLSDirs_LegacyV2LockDirID(t *testing.T) {
	tempBase := t.TempDir()

	// 1. Legacy v2 lock file with old non-generation dir_id (e.g. unix:<dev>:<ino>)
	// AND matching .kankan-hls.id -> MUST be cleanly reclaimed (not stranded).
	d1, l1 := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("legacy-v2"),
	})
	st1 := readLockStateFromPath(t, l1)
	nsRoot, _, err := openOrCreateHLSNamespace(tempBase, false)
	if err != nil {
		t.Fatal(err)
	}
	p1, err := openPinnedSessionDir(nsRoot, filepath.Base(d1))
	if err != nil {
		_ = nsRoot.Close()
		t.Fatal(err)
	}
	legacyID1 := p1.LegacyDirID()
	_ = p1.Close()

	v2Marked := ffmpegHLSLockV2Header + "\nnonce=" + st1.nonce + "\ndir_id=" + legacyID1 + "\n"
	if err := os.WriteFile(l1, []byte(v2Marked), 0o600); err != nil {
		_ = nsRoot.Close()
		t.Fatal(err)
	}

	// 2. Legacy v2 lock file with dir_id + finalizing WITHOUT .kankan-hls.id ->
	// MUST BE STRICTLY REFUSED (legacy v2 dir_id never authorizes markerless deletion!).
	d2, l2 := createOrphanSessionInNamespace(t, tempBase, nil)
	st2 := readLockStateFromPath(t, l2)
	p2, err := openPinnedSessionDir(nsRoot, filepath.Base(d2))
	if err != nil {
		_ = nsRoot.Close()
		t.Fatal(err)
	}
	legacyID2 := p2.LegacyDirID()
	_ = p2.Close()
	_ = nsRoot.Close()

	if err := os.Remove(filepath.Join(d2, ffmpegHLSIDFileName)); err != nil {
		t.Fatal(err)
	}
	cleanup2 := filepath.Join(filepath.Dir(d2), ffmpegHLSCleanupPrefix+filepath.Base(d2))
	if err := os.Rename(d2, cleanup2); err != nil {
		t.Fatal(err)
	}
	v2Markerless := ffmpegHLSLockV2Header + "\nnonce=" + st2.nonce + "\ndir_id=" + legacyID2 + "\nfinalizing=" + legacyID2 + "\n"
	if err := os.WriteFile(l2, []byte(v2Markerless), 0o600); err != nil {
		t.Fatal(err)
	}

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 1 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 1 (marked legacy v2 reclaimed, markerless refused)", reclaimed)
	}
	for _, wantGone := range []string{d1, l1} {
		if _, err := os.Stat(wantGone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected marked legacy v2 %s to be reclaimed, err=%v", wantGone, err)
		}
	}
	for _, wantKept := range []string{cleanup2, l2} {
		if _, err := os.Stat(wantKept); err != nil {
			t.Errorf("expected markerless legacy v2 %s to be strictly preserved, err=%v", wantKept, err)
		}
	}
}

func TestReclaimStaleFFmpegHLSDirs_FinalizationRecoveryAndReplacementRefusal(t *testing.T) {
	t.Run("recovers empty cleanup dir after crash between marker unlink and DeleteSelf", func(t *testing.T) {
		tempBase := t.TempDir()
		orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
			"index.m3u8":   []byte("#EXTM3U\n"),
			"seg_00000.ts": []byte("stale"),
		})
		cleanupDir := filepath.Join(filepath.Dir(orphanDir), ffmpegHLSCleanupPrefix+filepath.Base(orphanDir))

		prevHook := testAfterUnlinkMarkerBeforeDelFn
		testAfterUnlinkMarkerBeforeDelFn = func(string) error {
			return errors.New("injected crash after marker unlink")
		}
		t.Cleanup(func() { testAfterUnlinkMarkerBeforeDelFn = prevHook })

		res := reclaimStaleFFmpegHLSDirsOnce(context.Background(), tempBase, ffmpegHLSReclaimOptions{})
		if !res.hadIOErr {
			t.Fatalf("expected hadIOErr=true when failing after marker unlink, got %+v", res)
		}
		entries, err := os.ReadDir(cleanupDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected empty cleanupDir after marker unlink, entries=%d err=%v", len(entries), err)
		}
		rawLock, err := os.ReadFile(lockPath)
		if err != nil || !strings.Contains(string(rawLock), "finalizing=") {
			t.Fatalf("expected lock file to contain finalizing=<dirID>, got %q err=%v", string(rawLock), err)
		}

		// Clear hook: next scan recovers the finalized empty cleanup dir + lock cleanly!
		testAfterUnlinkMarkerBeforeDelFn = nil
		if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 1 {
			t.Fatalf("recovery ReclaimStaleFFmpegHLSDirs = %d, want 1", reclaimed)
		}
		for _, p := range []string{orphanDir, cleanupDir, lockPath} {
			if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("expected %s gone after finalization recovery, err=%v", p, err)
			}
		}
	})

	t.Run("refuses replacement empty dir with different dir_id even when finalizing is persisted", func(t *testing.T) {
		tempBase := t.TempDir()
		orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
			"seg_00000.ts": []byte("stale"),
		})
		cleanupDir := filepath.Join(filepath.Dir(orphanDir), ffmpegHLSCleanupPrefix+filepath.Base(orphanDir))

		prevHook := testAfterUnlinkMarkerBeforeDelFn
		testAfterUnlinkMarkerBeforeDelFn = func(string) error {
			return errors.New("injected crash after marker unlink")
		}
		t.Cleanup(func() { testAfterUnlinkMarkerBeforeDelFn = prevHook })

		res := reclaimStaleFFmpegHLSDirsOnce(context.Background(), tempBase, ffmpegHLSReclaimOptions{})
		if !res.hadIOErr {
			t.Fatalf("expected hadIOErr=true, got %+v", res)
		}
		testAfterUnlinkMarkerBeforeDelFn = nil

		// Replace cleanupDir with a brand-new empty directory (different inode/FileID).
		if err := os.Remove(cleanupDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(cleanupDir, 0o700); err != nil {
			t.Fatal(err)
		}

		if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 0 {
			t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 0 for replaced empty cleanup dir", reclaimed)
		}
		if _, err := os.Stat(cleanupDir); err != nil {
			t.Fatalf("replaced empty cleanupDir was unexpectedly deleted: %v", err)
		}
		if _, err := os.Stat(lockPath); err != nil {
			t.Fatalf("lockPath should be retained when replaced cleanupDir survives: %v", err)
		}
	})
}

func TestReclaimStaleFFmpegHLSDirs_RefusesEmptyReplacementAtAllLocations(t *testing.T) {
	tempBase := t.TempDir()

	// 1. Replace dirName with a fresh empty directory (different DirID, no marker).
	d1, l1 := createOrphanSessionInNamespace(t, tempBase, nil)
	if err := os.RemoveAll(d1); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(d1, 0o700); err != nil {
		t.Fatal(err)
	}

	// 2. Replace .stage-<stageTok> with a fresh empty directory (different DirID, no marker).
	d2, l2 := createOrphanSessionInNamespace(t, tempBase, nil)
	st2 := readLockStateFromPath(t, l2)
	stage2 := filepath.Join(filepath.Dir(d2), ffmpegHLSStagePrefix+st2.stageTok)
	if err := os.RemoveAll(d2); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(stage2, 0o700); err != nil {
		t.Fatal(err)
	}

	// 3. Replace .cleanup-<dirName> with a fresh empty directory (different DirID, no marker).
	d3, l3 := createOrphanSessionInNamespace(t, tempBase, nil)
	cleanup3 := filepath.Join(filepath.Dir(d3), ffmpegHLSCleanupPrefix+filepath.Base(d3))
	if err := os.RemoveAll(d3); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cleanup3, 0o700); err != nil {
		t.Fatal(err)
	}

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 0 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 0 (all empty replacements must be refused)", reclaimed)
	}
	for _, wantKept := range []string{d1, l1, stage2, l2, cleanup3, l3} {
		if _, err := os.Stat(wantKept); err != nil {
			t.Errorf("expected replacement/lock %s to be strictly preserved, err=%v", wantKept, err)
		}
	}
}

func TestCreateLockedSessionDir_SymlinkSwapAtStageRejectedAndRetainsLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	t.Run("openPinnedSessionDir rejects symlink without touching target", func(t *testing.T) {
		tempBase := t.TempDir()
		outsideDir := t.TempDir()
		outsideSentinel := filepath.Join(outsideDir, "precious.txt")
		if err := os.WriteFile(outsideSentinel, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(tempBase)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		linkPath := filepath.Join(tempBase, ".stage-symlink")
		if err := os.Symlink(outsideDir, linkPath); err != nil {
			t.Fatal(err)
		}
		dir, openErr := openPinnedSessionDir(root, ".stage-symlink")
		if openErr == nil {
			_ = dir.Close()
			t.Fatal("expected openPinnedSessionDir to reject symlink")
		}
		if !isValidationRejectionErr(openErr) {
			t.Fatalf("expected validation rejection error for symlink, got %v", openErr)
		}
		if got, err := os.ReadFile(outsideSentinel); err != nil || string(got) != "keep" {
			t.Fatalf("outsideDir sentinel was touched: data=%q err=%v", got, err)
		}
	})

	t.Run("conflicting entry at dirName before publish retries cleanly without touching foreign dir", func(t *testing.T) {
		tempBase := t.TempDir()
		var plantedDir string
		var plantedSentinel string
		var plantedLock string
		var plantedStage string
		var attempts atomic.Int32

		prevHook := testBeforePublishStageFn
		testBeforePublishStageFn = func(nsRoot *os.Root, stageName, dirName string) {
			if attempts.Add(1) == 1 {
				nsPath := nsRoot.Name()
				plantedDir = filepath.Join(nsPath, dirName)
				plantedSentinel = filepath.Join(plantedDir, "keep.txt")
				plantedLock = filepath.Join(nsPath, dirName+ffmpegHLSLockFileSuffix)
				plantedStage = filepath.Join(nsPath, stageName)
				_ = os.Mkdir(plantedDir, 0o700)
				_ = os.WriteFile(plantedSentinel, []byte("foreign"), 0o600)
			}
		}
		t.Cleanup(func() { testBeforePublishStageFn = prevHook })

		h, err := createLockedFFmpegHLSSessionDir(tempBase)
		if err != nil {
			t.Fatalf("expected retry after dirName collision to succeed, got err=%v", err)
		}
		defer h.CleanupAndClose()

		if h.Dir() == plantedDir {
			t.Fatalf("new session reused collided dirName %s", plantedDir)
		}
		got, err := os.ReadFile(plantedSentinel)
		if err != nil || string(got) != "foreign" {
			t.Fatalf("foreign plantedDir was modified: data=%q err=%v", got, err)
		}
		if _, err := os.Lstat(plantedStage); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("aborted stage dir %s was not cleaned up: %v", plantedStage, err)
		}
		if _, err := os.Lstat(plantedLock); err != nil {
			t.Fatalf("lock for collided dirName should be retained while foreign dir survives: %v", err)
		}
	})

	t.Run("symlink swap of stageName right before publish is rejected", func(t *testing.T) {
		tempBase := t.TempDir()
		outsideDir := t.TempDir()
		outsideSentinel := filepath.Join(outsideDir, "precious.txt")
		if err := os.WriteFile(outsideSentinel, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}

		prevHook := testBeforePublishStageFn
		testBeforePublishStageFn = func(nsRoot *os.Root, stageName, _ string) {
			stagePath := filepath.Join(nsRoot.Name(), stageName)
			_ = os.RemoveAll(stagePath)
			_ = os.Symlink(outsideDir, stagePath)
		}
		t.Cleanup(func() { testBeforePublishStageFn = prevHook })

		h, err := createLockedFFmpegHLSSessionDir(tempBase)
		if err == nil {
			h.CleanupAndClose()
			t.Fatal("expected createLockedFFmpegHLSSessionDir to reject symlinked stageName at publish")
		}
		got, err := os.ReadFile(outsideSentinel)
		if err != nil || string(got) != "keep" {
			t.Fatalf("outsideDir sentinel was harmed: data=%q err=%v", got, err)
		}
	})
}

func TestTempBaseRejectsUntrustedAncestorChainOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX ancestor permissions test")
	}
	outer := t.TempDir()
	// Non-sticky world-writable ancestor ABOVE an otherwise 0700 tempBase.
	unsafeAncestor := filepath.Join(outer, "writable-ancestor")
	if err := os.Mkdir(unsafeAncestor, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unsafeAncestor, 0o777); err != nil {
		t.Fatal(err)
	}
	privateTempBase := filepath.Join(unsafeAncestor, "private-temp")
	if err := os.Mkdir(privateTempBase, 0o700); err != nil {
		t.Fatal(err)
	}
	nsName, err := ffmpegHLSNamespaceName()
	if err != nil {
		t.Fatal(err)
	}
	nsPath := filepath.Join(privateTempBase, nsName)
	if err := os.Mkdir(nsPath, 0o700); err != nil {
		t.Fatal(err)
	}
	victimDir := filepath.Join(nsPath, "kankan-hls-victim")
	if err := os.Mkdir(victimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nsPath, "kankan-hls-victim.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := createLockedFFmpegHLSSessionDir(privateTempBase); !errors.Is(err, errUntrustedTempBase) {
		t.Fatalf("createLockedFFmpegHLSSessionDir(untrusted ancestor) err = %v, want errUntrustedTempBase", err)
	}
	if reclaimed := ReclaimStaleFFmpegHLSDirs(privateTempBase); reclaimed != 0 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs(untrusted ancestor) = %d, want 0", reclaimed)
	}
	if _, err := os.Stat(victimDir); err != nil {
		t.Fatalf("victimDir under untrusted ancestor was touched: %v", err)
	}
}

func TestSessionCleanupHoldsLockDuringRenameAndDrain(t *testing.T) {
	if !ffmpegHLSLocksSupported {
		t.Skip("OS advisory locks unsupported on this platform")
	}
	tempBase := t.TempDir()
	h, err := createLockedFFmpegHLSSessionDir(tempBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.Dir(), "seg_00000.ts"), []byte("seg"), 0o600); err != nil {
		h.CleanupAndClose()
		t.Fatal(err)
	}
	lockPath := h.LockPath()
	dirPath := h.Dir()

	var lockStillHeldAtRename atomic.Bool
	prevRenameHook := testBeforeRenameFn
	testBeforeRenameFn = func(nsRoot *os.Root, _, _ string) {
		probe, err := openExistingFFmpegHLSLockFile(nsRoot, filepath.Base(lockPath))
		if err != nil {
			return
		}
		defer probe.Close()
		if err := tryLockFFmpegHLSFile(probe); err != nil {
			lockStillHeldAtRename.Store(true)
		} else {
			_ = unlockFFmpegHLSFile(probe)
		}
	}
	t.Cleanup(func() { testBeforeRenameFn = prevRenameHook })

	h.CleanupAndClose()

	if !lockStillHeldAtRename.Load() {
		t.Fatal("OS lock was released before renaming session directory for cleanup")
	}
	if _, err := os.Stat(dirPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("session dir still exists after CleanupAndClose: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock file still exists after CleanupAndClose: %v", err)
	}
}

func TestStartFFmpegHLSAttempt_HoldsLockWhileActiveAndCleansUpOnStop(t *testing.T) {
	tempBase := t.TempDir()
	for _, envName := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(envName, tempBase)
	}
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KANKAN_PLAYER_TEST_FAKE_HLS_FFMPEG", "1")

	orphanDir, orphanLock := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("stale"),
	})

	opts := StreamOptions{
		URL:                "rtsp://stream.example:554/live",
		FFmpegPath:         tool,
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	}
	sess, err := startFFmpegHLSAttempt(t.Context(), "127.0.0.1:1", tool, opts, opts.URL, false, false, false, false)
	if err != nil {
		t.Fatalf("startFFmpegHLSAttempt: %v", err)
	}
	defer sess.Stop()

	nsName, err := ffmpegHLSNamespaceName()
	if err != nil {
		t.Fatal(err)
	}
	if got := filepath.Base(filepath.Dir(sess.tempDir)); got != nsName {
		t.Fatalf("session parent dir = %q, want private namespace %q", got, nsName)
	}
	if runtime.GOOS != "windows" {
		nsInfo, err := os.Stat(filepath.Dir(sess.tempDir))
		if err != nil {
			t.Fatal(err)
		}
		if nsInfo.Mode().Perm()&0o077 != 0 {
			t.Fatalf("namespace permissions = %04o, want 0700 (no group/other bits)", nsInfo.Mode().Perm())
		}
	}

	lockPath := sess.tempDir + ffmpegHLSLockFileSuffix
	info, err := os.Lstat(lockPath)
	if err != nil {
		t.Fatalf("expected active session sibling lock file %s: %v", lockPath, err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("lock file mode = %v, want regular file", info.Mode())
	}
	if !isActiveFFmpegHLSDir(sess.tempDir) {
		t.Fatalf("expected %s to be registered in activeFFmpegHLSDirs", sess.tempDir)
	}

	if ffmpegHLSLocksSupported {
		if nsRoot, err := os.OpenRoot(filepath.Dir(lockPath)); err == nil {
			probeFile, err := openExistingFFmpegHLSLockFile(nsRoot, filepath.Base(lockPath))
			_ = nsRoot.Close()
			if err != nil {
				t.Fatalf("openExistingFFmpegHLSLockFile on live session lock: %v", err)
			}
			lockErr := tryLockFFmpegHLSFile(probeFile)
			if lockErr == nil {
				_ = unlockFFmpegHLSFile(probeFile)
				_ = probeFile.Close()
				t.Fatal("acquired lock on live session's sibling lock file; expected busy")
			}
			_ = probeFile.Close()
		}
	}

	relay := &RelayServer{sessions: map[string]*Session{sess.ID: sess}}
	for _, hidden := range []string{ffmpegHLSLockFileName, ffmpegHLSIDFileName} {
		req := httptest.NewRequest(http.MethodGet, "/hls/"+sess.ID+"/"+hidden, nil)
		rec := httptest.NewRecorder()
		relay.handleLocalHLS(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET /hls/%s/%s = HTTP %d, want 404", sess.ID, hidden, rec.Code)
		}
	}

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 1 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 1 (orphan only)", reclaimed)
	}
	if _, err := os.Stat(orphanDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan dir still exists after reclaim: %v", err)
	}
	if _, err := os.Stat(orphanLock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan lock still exists after reclaim: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sess.tempDir, "seg_00000.ts")); err != nil {
		t.Fatalf("live session segment missing after reclaim: %v", err)
	}

	liveDir := sess.tempDir
	sess.Stop()
	if _, err := os.Stat(liveDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("live session tempDir still exists after Stop: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("live session lock file still exists after Stop: %v", err)
	}
	if isActiveFFmpegHLSDir(liveDir) {
		t.Fatalf("live session tempDir %s still registered after Stop", liveDir)
	}
}

func TestNewRelayServerTriggersAsyncStartupReclamationOnce(t *testing.T) {
	tempBase := t.TempDir()
	for _, envName := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(envName, tempBase)
	}
	resetStartupReclaimState(t)

	orphanDir, lockPath := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("stale"),
	})

	relay := NewRelayServer(false)
	if relay.reclaimDone == nil {
		_ = relay.Close()
		t.Fatal("first NewRelayServer did not schedule startup reclamation")
	}
	select {
	case <-relay.reclaimDone:
	case <-time.After(5 * time.Second):
		_ = relay.Close()
		t.Fatal("startup reclamation did not complete in time")
	}

	// Once completed cleanly, a subsequent NewRelayServer does not spawn a new scan.
	relay2 := NewRelayServer(true)
	if relay2.reclaimDone != nil {
		_ = relay2.Close()
		_ = relay.Close()
		t.Fatal("second NewRelayServer unexpectedly started a second startup reclamation after completion")
	}
	_ = relay2.Close()

	if err := relay.Close(); err != nil {
		t.Fatalf("relay.Close: %v", err)
	}
	if _, err := os.Stat(orphanDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("startup reclamation did not remove orphaned dir %s: %v", orphanDir, err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("startup reclamation did not remove orphaned lock %s: %v", lockPath, err)
	}
}
