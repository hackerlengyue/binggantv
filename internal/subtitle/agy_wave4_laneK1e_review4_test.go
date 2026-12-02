package subtitle

import (
	"bytes"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// holdASRModelRootLock takes the cross-process model-root lock on a fresh
// descriptor so a test can deterministically keep a publisher or marker writer
// waiting.
func holdASRModelRootLock(t *testing.T, root string) *os.File {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(root, asrFlatLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := lockASRFlatFile(f); err != nil {
		_ = f.Close()
		t.Fatalf("acquire model-root lock: %v", err)
	}
	t.Cleanup(func() {
		_ = unlockASRFlatFile(f)
		_ = f.Close()
	})
	return f
}

func releaseASRModelRootLock(t *testing.T, f *os.File) {
	t.Helper()
	if err := unlockASRFlatFile(f); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func asrModelRootLockHeldByOther(root string) bool {
	f, err := os.OpenFile(filepath.Join(root, asrFlatLockName), os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := lockASRFlatFile(f); err != nil {
		return asrFlatLockBusy(err)
	}
	_ = unlockASRFlatFile(f)
	return false
}

type asrStageInstall struct {
	dir      string
	modelDir string
}

func (s asrStageInstall) install(t *testing.T, content string) {
	t.Helper()
	stage := t.TempDir()
	sub := filepath.Join(stage, s.modelDir)
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "tokens.txt"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(stage)
	if err != nil {
		t.Fatal(err)
	}
	if err := publishASRStage(s.dir, stage, entries); err != nil {
		t.Fatalf("publish %q: %v", content, err)
	}
}

// TestWave4LaneK1eActivePointerPublishHoldsModelRootLock covers the concurrent
// install race: the pointer read, generation rename, pointer publication and
// generation pruning all run inside one model-root critical section, so a
// second publisher can never switch .active to a generation the first
// publisher is about to retire.
func TestWave4LaneK1eActivePointerPublishHoldsModelRootLock(t *testing.T) {
	install := asrStageInstall{dir: t.TempDir(), modelDir: "sherpa-onnx-lane-k1e-model"}
	install.install(t, "one")
	install.install(t, "two")

	oldHook := asrActivePointerPublishedFn
	t.Cleanup(func() { asrActivePointerPublishedFn = oldHook })
	var lockHeld bool
	asrActivePointerPublishedFn = func(string) {
		lockHeld = asrModelRootLockHeldByOther(install.dir)
	}
	install.install(t, "three")
	if !lockHeld {
		t.Fatal("generation pruning ran without holding the model-root lock")
	}

	// .active must always name a directory that exists.
	pointer := filepath.Join(install.dir, install.modelDir+".active")
	data, err := os.ReadFile(pointer)
	if err != nil {
		t.Fatalf("read .active: %v", err)
	}
	active := strings.TrimSpace(string(data))
	if active == "" {
		t.Fatal(".active pointer is empty")
	}
	if _, err := os.Stat(filepath.Join(install.dir, active)); err != nil {
		t.Fatalf(".active names %q, which does not exist: %v", active, err)
	}
}

// TestWave4LaneK1ePublishWaitsForModelRootLock proves publication is serialized
// across processes: while another holder owns the model-root lock the staged
// generation is not moved into place, and once the lock is released it is.
func TestWave4LaneK1ePublishWaitsForModelRootLock(t *testing.T) {
	dir := t.TempDir()
	const modelDir = "sherpa-onnx-lane-k1e-wait-model"
	stage := t.TempDir()
	sub := filepath.Join(stage, modelDir)
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "tokens.txt"), []byte("wait"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(stage)
	if err != nil {
		t.Fatal(err)
	}

	oldWait := asrFlatLockWait
	asrFlatLockWait = 5 * time.Second
	t.Cleanup(func() { asrFlatLockWait = oldWait })

	lockFile := holdASRModelRootLock(t, dir)
	done := make(chan error, 1)
	go func() { done <- publishASRStage(dir, stage, entries) }()
	select {
	case err := <-done:
		t.Fatalf("publish completed while another process held the lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	releaseASRModelRootLock(t, lockFile)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("publish after unlock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publish did not finish after the lock was released")
	}
	if _, err := os.Stat(filepath.Join(dir, modelDir, "tokens.txt")); err != nil {
		t.Fatalf("model was not published after the lock was released: %v", err)
	}
}

// TestWave4LaneK1eSweepNeverUnlinksReservedControlFiles covers the lock-file
// sidecar hazard: a marker whose derived target is the cross-process lock (or
// an .active pointer) must never authorize unlinking that control path.
func TestWave4LaneK1eSweepNeverUnlinksReservedControlFiles(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, asrFlatLockName)
	if err := os.WriteFile(lockPath, []byte("lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath+asrDeletePendingMarker, []byte("pending\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pointer := filepath.Join(dir, builtinASRModels[0].directory+".active")
	pointerPayload := []byte(builtinASRModels[0].directory + "\n")
	if err := os.WriteFile(pointer, pointerPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pointer+asrDeletePendingMarker, []byte("pending\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lockBefore, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	pointerBefore, err := os.Stat(pointer)
	if err != nil {
		t.Fatal(err)
	}

	CleanupStaleASRTempDirs(dir)

	lockAfter, err := os.Stat(lockPath)
	if err != nil {
		t.Fatalf("sweep unlinked the cross-process lock file: %v", err)
	}
	if !os.SameFile(lockBefore, lockAfter) {
		t.Fatal("sweep replaced the cross-process lock inode")
	}
	pointerAfter, err := os.Stat(pointer)
	if err != nil {
		t.Fatalf("sweep unlinked the .active pointer: %v", err)
	}
	if !os.SameFile(pointerBefore, pointerAfter) {
		t.Fatal("sweep replaced the .active pointer inode")
	}
	got, err := os.ReadFile(pointer)
	if err != nil || !bytes.Equal(got, pointerPayload) {
		t.Fatalf(".active pointer changed: %q, %v", got, err)
	}
}

func clearASRPinState(t *testing.T, path string) {
	t.Helper()
	clean := canonicalPath(path)
	t.Cleanup(func() {
		asrDirMu.Lock()
		clearASRPinsForPathLocked(clean)
		delete(asrDeferredCleanup, clean)
		asrDirMu.Unlock()
	})
}

// TestWave4LaneK1ePinnedDeleteNeverQueuesReplacementWeight covers the pinned
// delete race: the pin binds the original file identity, and a replacement
// published while the marking waited for the lock must not be queued (or later
// deleted by unpin).
func TestWave4LaneK1ePinnedDeleteNeverQueuesReplacementWeight(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	oldPayload := bytes.Repeat([]byte("o"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(weight, oldPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	asrDirMu.Lock()
	pinASRPathLocked(weight)
	asrDirMu.Unlock()
	clearASRPinState(t, weight)

	oldWait := asrFlatLockWait
	asrFlatLockWait = 5 * time.Second
	t.Cleanup(func() { asrFlatLockWait = oldWait })

	// Delete waits for the model-root lock while another process publishes a
	// replacement at the same name with the same size, permissions and mtime.
	lockFile := holdASRModelRootLock(t, dir)
	markDone := make(chan error, 1)
	go func() {
		asrDirMu.Lock()
		err := markDeferredCleanupLocked(weight)
		asrDirMu.Unlock()
		markDone <- err
	}()
	time.Sleep(50 * time.Millisecond)

	info, err := os.Stat(weight)
	if err != nil {
		t.Fatal(err)
	}
	replacement := bytes.Repeat([]byte("n"), len(oldPayload))
	tmp := filepath.Join(dir, "replacement.tmp")
	if err := os.WriteFile(tmp, replacement, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, weight); err != nil {
		t.Fatal(err)
	}
	releaseASRModelRootLock(t, lockFile)

	select {
	case err := <-markDone:
		if err != nil {
			t.Fatalf("mark pinned delete: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pinned delete marking did not finish")
	}
	if isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("replacement weight was marked for deletion")
	}
	asrDirMu.RLock()
	deferred := asrDeferredCleanup[canonicalPath(weight)]
	asrDirMu.RUnlock()
	if deferred {
		t.Fatal("replacement weight was recorded as deferred cleanup")
	}

	unpinASRModelDir(weight)
	got, err := os.ReadFile(weight)
	if err != nil || !bytes.Equal(got, replacement) {
		t.Fatalf("unpin deleted or changed the replacement weight: %v", err)
	}
}

// TestWave4LaneK1ePinnedDeleteLockTimeoutIsReported verifies a pinned-delete
// marking that cannot take the model-root lock reports the timeout and never
// sets the in-memory deferred flag (which would hide an installed weight).
func TestWave4LaneK1ePinnedDeleteLockTimeoutIsReported(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	if err := os.WriteFile(weight, bytes.Repeat([]byte("o"), int(minVerifiedModelWeightBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	asrDirMu.Lock()
	pinASRPathLocked(weight)
	asrDirMu.Unlock()
	clearASRPinState(t, weight)

	oldWait, oldPoll := asrFlatLockWait, asrFlatLockPoll
	asrFlatLockWait, asrFlatLockPoll = 20*time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() { asrFlatLockWait, asrFlatLockPoll = oldWait, oldPoll })

	_ = holdASRModelRootLock(t, dir)

	asrDirMu.Lock()
	err := markDeferredCleanupLocked(weight)
	deferred := asrDeferredCleanup[canonicalPath(weight)]
	asrDirMu.Unlock()
	if !errors.Is(err, errASRFlatLockTimeout) {
		t.Fatalf("marking under a held lock = %v, want the lock timeout", err)
	}
	if deferred {
		t.Fatal("timed-out marking claimed the weight is scheduled for deletion")
	}
	if _, statErr := os.Lstat(weight); statErr != nil {
		t.Fatalf("timed-out marking removed the weight: %v", statErr)
	}
	if isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("timed-out marking wrote a deletion marker")
	}
}

// TestWave4LaneK1ePinnedDeleteMarkerFailureIsReported verifies a marker write
// failure during a pinned delete is propagated instead of being swallowed.
func TestWave4LaneK1ePinnedDeleteMarkerFailureIsReported(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	if err := os.WriteFile(weight, bytes.Repeat([]byte("o"), int(minVerifiedModelWeightBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	asrDirMu.Lock()
	pinASRPathLocked(weight)
	asrDirMu.Unlock()
	clearASRPinState(t, weight)

	sentinel := errors.New("marker write failed")
	oldWrite := asrWeightTombstoneWriteFn
	t.Cleanup(func() { asrWeightTombstoneWriteFn = oldWrite })
	asrWeightTombstoneWriteFn = func(string) error { return sentinel }

	asrDirMu.Lock()
	err := deleteFlatASRWeightLocked(weight)
	deferred := asrDeferredCleanup[canonicalPath(weight)]
	asrDirMu.Unlock()
	if !errors.Is(err, sentinel) {
		t.Fatalf("pinned delete with a failing marker = %v, want the marker error", err)
	}
	if deferred {
		t.Fatal("failed marker write still recorded the weight as deferred")
	}
	if _, statErr := os.Lstat(weight); statErr != nil {
		t.Fatalf("failed marker write deleted the weight: %v", statErr)
	}
}

// TestWave4LaneK1eLegacyMarkerRequiresExactBytes verifies only the exact legacy
// byte sequences authorize a deletion; whitespace-padded near-misses do not.
func TestWave4LaneK1eLegacyMarkerRequiresExactBytes(t *testing.T) {
	legacy := []string{"", "pending", "pending\n", "pending\r\n"}
	for _, data := range legacy {
		if _, state := parseASRWeightSidecarBytes([]byte(data)); state != asrWeightSidecarLegacy {
			t.Fatalf("legacy marker %q state = %v, want legacy", data, state)
		}
	}
	corrupt := []string{" pending", "pending ", "  pending  ", "\npending\n", "pending\r", "Pending", "pending\npending\n"}
	for _, data := range corrupt {
		if _, state := parseASRWeightSidecarBytes([]byte(data)); state != asrWeightSidecarCorrupt {
			t.Fatalf("near-miss marker %q state = %v, want corrupt", data, state)
		}
	}
}

// TestWave4LaneK1eVanishedSidecarNeverAuthorizesUnlink covers the
// Lstat-then-read window: a marker that disappears must fail closed, never fall
// through to an unlink of the target.
func TestWave4LaneK1eVanishedSidecarNeverAuthorizesUnlink(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	payload := bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(weight, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	sidecar := weight + asrDeletePendingMarker
	if err := os.WriteFile(sidecar, []byte("pending\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	asrDirMu.Lock()
	asrDeferredCleanup[canonicalPath(weight)] = true
	asrDirMu.Unlock()
	t.Cleanup(func() {
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(weight))
		asrDirMu.Unlock()
	})

	oldRead := asrReadWeightSidecarFn
	t.Cleanup(func() { asrReadWeightSidecarFn = oldRead })
	asrReadWeightSidecarFn = func(path string) (asrWeightIdentity, asrWeightSidecarState) {
		_ = os.Remove(path)
		return readASRWeightSidecar(path)
	}

	CleanupStaleASRTempDirs(dir)

	got, err := os.ReadFile(weight)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("vanished marker authorized deleting the weight: %v", err)
	}
}

// TestWave4LaneK1eDirectDeleteRefusesInvalidSidecar verifies an explicit flat
// deletion validates an existing marker first: corrupt, unreadable and
// mismatched markers all fail closed without unlinking the target.
func TestWave4LaneK1eDirectDeleteRefusesInvalidSidecar(t *testing.T) {
	payload := bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes))
	setup := func(t *testing.T) (string, string) {
		t.Helper()
		dir := t.TempDir()
		weight := filepath.Join(dir, "ggml-english.bin")
		if err := os.WriteFile(weight, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir, weight
	}
	deleteOnce := func(t *testing.T, weight string) error {
		t.Helper()
		asrDirMu.Lock()
		defer asrDirMu.Unlock()
		return deleteFlatASRWeightLocked(weight)
	}

	t.Run("corrupt", func(t *testing.T) {
		_, weight := setup(t)
		if err := os.WriteFile(weight+asrDeletePendingMarker,
			[]byte(asrWeightTombstoneHeader+"\nsize=oops\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := deleteOnce(t, weight); err == nil {
			t.Fatal("direct delete accepted a corrupt sidecar")
		}
		if _, err := os.Lstat(weight); err != nil {
			t.Fatalf("corrupt sidecar authorized deleting the weight: %v", err)
		}
	})

	t.Run("mismatched", func(t *testing.T) {
		dir, weight := setup(t)
		if err := writeASRWeightTombstone(weight); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(weight)
		if err != nil {
			t.Fatal(err)
		}
		replacement := bytes.Repeat([]byte("n"), len(payload))
		tmp := filepath.Join(dir, "replacement.tmp")
		if err := os.WriteFile(tmp, replacement, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, weight); err != nil {
			t.Fatal(err)
		}
		if err := deleteOnce(t, weight); err == nil {
			t.Fatal("direct delete accepted a marker describing another file")
		}
		if got, err := os.ReadFile(weight); err != nil || !bytes.Equal(got, replacement) {
			t.Fatalf("mismatched sidecar authorized deleting the replacement: %v", err)
		}
	})

	t.Run("unreadable", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 000 does not block reads for this user")
		}
		_, weight := setup(t)
		sidecar := weight + asrDeletePendingMarker
		if err := writeASRWeightTombstone(weight); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(sidecar, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sidecar, 0o600) })
		if err := deleteOnce(t, weight); err == nil {
			t.Fatal("direct delete accepted an unreadable sidecar")
		}
		if _, err := os.Lstat(weight); err != nil {
			t.Fatalf("unreadable sidecar authorized deleting the weight: %v", err)
		}
	})
}

// TestWave4LaneK1eChmodInvalidatesWeightIdentity verifies the v2 identity
// records the full mode, so a permission change makes the marker stale instead
// of authorizing an unlink.
func TestWave4LaneK1eChmodInvalidatesWeightIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows does not expose Unix permission bits")
	}
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	payload := bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(weight, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeASRWeightTombstone(weight); err != nil {
		t.Fatal(err)
	}
	identity, state := readASRWeightSidecar(weight + asrDeletePendingMarker)
	if state != asrWeightSidecarVersioned {
		t.Fatalf("sidecar state = %v, want versioned", state)
	}
	if err := os.Chmod(weight, 0o644); err != nil {
		t.Fatal(err)
	}
	matches, err := identity.matches(weight)
	if err != nil {
		t.Fatal(err)
	}
	if matches {
		t.Fatal("identity still matches after a permission change")
	}

	CleanupStaleASRTempDirs(dir)
	if _, err := os.Lstat(weight); err != nil {
		t.Fatalf("chmod made a stale marker delete the weight: %v", err)
	}
}

// TestWave4LaneK1eRecoveryKeepsIdenticalReinstall covers the crash window after
// the weight was replaced and before the committed phase was journaled: an
// identical reinstall (same bytes, permissions and mtime) is a new inode, so
// recovery must not restore the old delete marker over it.
func TestWave4LaneK1eRecoveryKeepsIdenticalReinstall(t *testing.T) {
	dir := t.TempDir()
	const weightName = "ggml-english.bin"
	weight := filepath.Join(dir, weightName)
	payload := bytes.Repeat([]byte("i"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(weight, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(weight)
	if err != nil {
		t.Fatal(err)
	}
	weight, _, _ = parkASRFlatSidecar(t, dir, weightName, "pending\n")

	// Reinstall identical bytes at the same path through a rename, preserving
	// size, permissions and mtime. Only the inode differs.
	tmp := filepath.Join(dir, "identical-reinstall.tmp")
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, weight); err != nil {
		t.Fatal(err)
	}
	if before, after := info.ModTime(), mustStat(t, weight).ModTime(); !before.Equal(after) {
		t.Fatalf("test setup did not preserve mtime: %v vs %v", before, after)
	}

	reconcileASRFlatTransactions(dir)

	if isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("recovery restored the old delete marker over an identical reinstall")
	}
	CleanupStaleASRTempDirs(dir)
	got, err := os.ReadFile(weight)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("identical reinstall was deleted: %v", err)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrFlatTxPrefix); len(names) != 0 {
		t.Fatalf("recovery left transaction records: %v", names)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrVerifyPrefix); len(names) != 0 {
		t.Fatalf("recovery left parked markers: %v", names)
	}
}

func mustStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// TestWave4LaneK1eRollbackRetainsJournalUntilParkedMarkerRemoved verifies a
// rollback whose parked-marker removal fails keeps the journal, so a later
// reconcile cleans both once the removal works.
func TestWave4LaneK1eRollbackRetainsJournalUntilParkedMarkerRemoved(t *testing.T) {
	dir := t.TempDir()
	const weightName = "ggml-english.bin"
	stage, entries := flatWeightStage(t, weightName, int(minVerifiedModelWeightBytes))
	dst := filepath.Join(dir, weightName)
	sidecar := dst + asrDeletePendingMarker
	oldPayload := bytes.Repeat([]byte("o"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(dst, oldPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeASRWeightTombstone(dst); err != nil {
		t.Fatal(err)
	}

	sentinel := errors.New("weight locked")
	oldPublish := asrPublishRenameFn
	oldRemove := asrRemoveFn
	t.Cleanup(func() {
		asrPublishRenameFn = oldPublish
		asrRemoveFn = oldRemove
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(dst))
		asrDirMu.Unlock()
	})
	asrPublishRenameFn = func(oldpath, newpath string) error {
		switch {
		case oldpath == sidecar:
			return os.Rename(oldpath, newpath)
		case oldpath == filepath.Join(stage, weightName):
			return sentinel
		case strings.Contains(filepath.Base(oldpath), asrVerifyPrefix):
			return errors.New("restore locked")
		default:
			return os.Rename(oldpath, newpath)
		}
	}
	asrRemoveFn = func(path string) error {
		if strings.HasPrefix(filepath.Base(path), asrVerifyPrefix) {
			return errors.New("parked marker busy")
		}
		return oldRemove(path)
	}

	err := publishASRStage(dir, stage, entries)
	if !errors.Is(err, sentinel) {
		t.Fatalf("publish error = %v, want the publication failure", err)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrFlatTxPrefix); len(names) != 1 {
		t.Fatalf("journal after failed cleanup = %v, want exactly one record", names)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrVerifyPrefix); len(names) != 1 {
		t.Fatalf("parked marker after failed cleanup = %v, want exactly one", names)
	}
	if !isRegularFileLstat(sidecar) {
		t.Fatal("rollback did not recreate the original marker")
	}

	asrRemoveFn = oldRemove
	reconcileASRFlatTransactions(dir)
	if names := asrDirNamesWithPrefix(t, dir, asrFlatTxPrefix); len(names) != 0 {
		t.Fatalf("reconcile left transaction records: %v", names)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrVerifyPrefix); len(names) != 0 {
		t.Fatalf("reconcile left parked markers: %v", names)
	}
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, oldPayload) {
		t.Fatalf("reconcile disturbed the old weight: %v", err)
	}
	if !isRegularFileLstat(sidecar) {
		t.Fatal("reconcile dropped the recreated deletion marker")
	}
}

// TestWave4LaneK1ePublicationCleanupHoldsModelRootLock verifies the committed
// journal and parked marker are removed while the model-root lock is still
// held, not after it is released.
func TestWave4LaneK1ePublicationCleanupHoldsModelRootLock(t *testing.T) {
	dir := t.TempDir()
	const weightName = "ggml-english.bin"
	stage, entries := flatWeightStage(t, weightName, int(minVerifiedModelWeightBytes))
	dst := filepath.Join(dir, weightName)
	if err := os.WriteFile(dst, bytes.Repeat([]byte("o"), int(minVerifiedModelWeightBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeASRWeightTombstone(dst); err != nil {
		t.Fatal(err)
	}

	oldRemove := asrRemoveFn
	t.Cleanup(func() {
		asrRemoveFn = oldRemove
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(dst))
		asrDirMu.Unlock()
	})
	observed := false
	asrRemoveFn = func(path string) error {
		if strings.HasPrefix(filepath.Base(path), asrVerifyPrefix) {
			observed = true
			if !asrModelRootLockHeldByOther(dir) {
				t.Error("publication cleanup ran without the model-root lock")
			}
		}
		return oldRemove(path)
	}

	if err := publishASRStage(dir, stage, entries); err != nil {
		t.Fatal(err)
	}
	if !observed {
		t.Fatal("publication did not remove the parked marker")
	}
	if names := asrDirNamesWithPrefix(t, dir, asrFlatTxPrefix); len(names) != 0 {
		t.Fatalf("publication left transaction records: %v", names)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrVerifyPrefix); len(names) != 0 {
		t.Fatalf("publication left parked markers: %v", names)
	}
}

// TestWave4LaneK1eGuardedProxyPolicyRequiresExactFieldType verifies the
// reflection guard fails closed for a future field with a different signature
// instead of reading it as the old function type.
func TestWave4LaneK1eGuardedProxyPolicyRequiresExactFieldType(t *testing.T) {
	if _, ok := asrReadGuardedProxyPolicy(&asrWrongPolicyGuard{policy: func(int) {}}); ok {
		t.Fatal("guard with func(int) field was treated as inspectable")
	}
	if _, ok := asrReadGuardedProxyPolicy(&asrWrongPolicyGuard2{policy: func(*http.Request) error { return nil }}); ok {
		t.Fatal("guard with a mismatched func signature was treated as inspectable")
	}
	want := func(*http.Request) (*url.URL, error) { return nil, nil }
	got, ok := asrReadGuardedProxyPolicy(&asrRightPolicyGuard{policy: want})
	if !ok || got == nil {
		t.Fatalf("exact policy field was not inspectable: ok=%v nil=%v", ok, got == nil)
	}
	if _, err := got(nil); err != nil {
		t.Fatalf("recovered policy is not callable: %v", err)
	}
	if policy, ok := asrReadGuardedProxyPolicy(&asrRightPolicyGuard{}); !ok || policy != nil {
		t.Fatal("nil direct-only policy was not recovered")
	}
}

type asrWrongPolicyGuard struct {
	policy func(int)
}

func (asrWrongPolicyGuard) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unused")
}

type asrWrongPolicyGuard2 struct {
	policy func(*http.Request) error
}

func (asrWrongPolicyGuard2) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unused")
}

type asrRightPolicyGuard struct {
	policy func(*http.Request) (*url.URL, error)
}

func (asrRightPolicyGuard) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unused")
}
