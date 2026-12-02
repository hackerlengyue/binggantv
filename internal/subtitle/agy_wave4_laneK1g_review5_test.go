package subtitle

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// assertDeletionHoldsModelRootLock drives one model deletion and verifies that
// every critical-section stage runs while the cross-process model-root lock is
// held by this process. The lock probe opens a second descriptor, which the
// kernel treats as conflicting with the lock the deletion itself holds.
func assertDeletionHoldsModelRootLock(t *testing.T, root string, remove func() error) {
	t.Helper()
	oldHook := asrDeleteCriticalSectionFn
	t.Cleanup(func() { asrDeleteCriticalSectionFn = oldHook })
	seen := map[string]bool{}
	var unlocked []string
	asrDeleteCriticalSectionFn = func(stage string) {
		seen[stage] = true
		if !asrModelRootLockHeldByOther(root) {
			unlocked = append(unlocked, stage)
		}
	}
	if err := remove(); err != nil {
		t.Fatalf("delete: %v", err)
	}
	for _, want := range []string{"pointer-removed", "targets-enumerated", "target-removed"} {
		if !seen[want] {
			t.Fatalf("deletion never reached stage %q (seen %v)", want, seen)
		}
	}
	if len(unlocked) != 0 {
		t.Fatalf("model-root lock was not held at deletion stages %v", unlocked)
	}
}

// TestWave4LaneK1gDeletionHoldsModelRootLockAcrossCriticalSection covers
// finding 1: the .active removal, generation enumeration and every removal or
// tombstoning must happen under one continuous model-root OS lock, so no
// publisher can install a generation in between and have it deleted.
func TestWave4LaneK1gDeletionHoldsModelRootLockAcrossCriticalSection(t *testing.T) {
	t.Run("asr model", func(t *testing.T) {
		dir := t.TempDir()
		baseName := builtinASRModels[0].directory
		gen := modelFixture(t, dir, baseName+".v1", "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
		pointer := filepath.Join(dir, baseName+".active")
		if err := os.WriteFile(pointer, []byte(filepath.Base(gen)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		assertDeletionHoldsModelRootLock(t, dir, func() error {
			return DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir)
		})
	})

	t.Run("punctuation model", func(t *testing.T) {
		dir := t.TempDir()
		genName := punctuationModelDirectory + ".v2"
		modelFixture(t, dir, genName, "model.int8.onnx")
		pointer := filepath.Join(dir, punctuationModelDirectory+".active")
		if err := os.WriteFile(pointer, []byte(genName), 0o644); err != nil {
			t.Fatal(err)
		}
		assertDeletionHoldsModelRootLock(t, dir, func() error {
			return DeletePunctuationModelIn(dir)
		})
	})
}

// TestWave4LaneK1gReservedNamesAreCaseInsensitive covers finding 2: reserved
// control names must match case-insensitively, because a case-insensitive
// filesystem aliases them to the live control inodes.
func TestWave4LaneK1gReservedNamesAreCaseInsensitive(t *testing.T) {
	names := []string{
		strings.ToUpper(asrFlatLockName),
		".Kankan-Delete-Pending",
		strings.ToUpper(asrVerifyPrefix) + "1-1.active",
		strings.ToUpper(asrFlatTxPrefix) + "1-1.json",
		strings.ToUpper(asrReapPrefix) + "1-1",
		builtinASRModels[0].id + ".ACTIVE",
		builtinASRModels[0].id + ".Active.TMP-12",
	}
	for _, name := range names {
		if !isASRReservedFlatName(name) {
			t.Errorf("isASRReservedFlatName(%q) = false, want reserved", name)
		}
	}
}

// TestWave4LaneK1gSweepNeverUnlinksControlAliases covers finding 2's identity
// half: a hardlink (or case alias) of the lock file or of an .active pointer
// must never be unlinked through a sidecar-derived target name.
func TestWave4LaneK1gSweepNeverUnlinksControlAliases(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, asrFlatLockName)
	if err := os.WriteFile(lockPath, []byte("lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	lockInfo, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}

	// A hardlink of the live lock inode under an ordinary weight name.
	lockAlias := filepath.Join(dir, "ggml-english.bin")
	if err := os.Link(lockPath, lockAlias); err != nil {
		t.Fatalf("hardlink lock alias: %v", err)
	}
	if err := os.WriteFile(lockAlias+asrDeletePendingMarker, []byte("pending\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A hardlink of a live .active pointer under another weight name.
	pointer := filepath.Join(dir, builtinASRModels[0].directory+".active")
	if err := os.WriteFile(pointer, []byte("generation\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pointerInfo, err := os.Stat(pointer)
	if err != nil {
		t.Fatal(err)
	}
	pointerAlias := filepath.Join(dir, "ggml-mandarin.bin")
	if err := os.Link(pointer, pointerAlias); err != nil {
		t.Fatalf("hardlink pointer alias: %v", err)
	}
	if err := os.WriteFile(pointerAlias+asrDeletePendingMarker, []byte("pending\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A case variant of the lock name must not be swept either, even on a
	// case-sensitive filesystem where it is a different file.
	upperLock := filepath.Join(dir, strings.ToUpper(asrFlatLockName))
	if err := os.WriteFile(upperLock, []byte("uppercase lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upperLock+asrDeletePendingMarker, []byte("pending\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		asrDirMu.Lock()
		for _, target := range []string{lockAlias, pointerAlias, upperLock} {
			delete(asrDeferredCleanup, canonicalPath(target))
		}
		asrDirMu.Unlock()
	})

	CleanupStaleASRTempDirs(dir)

	for _, check := range []struct {
		name string
		path string
		info os.FileInfo
	}{
		{"lock", lockPath, lockInfo},
		{"lock hardlink alias", lockAlias, lockInfo},
		{"pointer alias", pointerAlias, pointerInfo},
		{"case-variant lock name", upperLock, nil},
	} {
		after, statErr := os.Stat(check.path)
		if statErr != nil {
			t.Fatalf("sweep unlinked the %s at %q: %v", check.name, check.path, statErr)
		}
		if check.info != nil && !os.SameFile(check.info, after) {
			t.Fatalf("sweep replaced the %s inode at %q", check.name, check.path)
		}
	}
}

// TestWave4LaneK1gPinIdentityDetectsInPlaceRewrite covers finding 3's digest
// half: a truncating in-place rewrite can preserve inode, size, mode and even
// mtime, so only a SHA-256 recorded at pin time can tell it apart.
func TestWave4LaneK1gPinIdentityDetectsInPlaceRewrite(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	original := bytes.Repeat([]byte("o"), 4096)
	if err := os.WriteFile(weight, original, 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(weight)
	if err != nil {
		t.Fatal(err)
	}

	asrDirMu.Lock()
	pinASRPathLocked(weight)
	record := asrLatestPinRecordForPathLocked(canonicalPath(weight))
	asrDirMu.Unlock()
	if record == nil {
		t.Fatal("pin did not record an identity")
	}
	var unpinOnce sync.Once
	unpin := func() {
		unpinOnce.Do(func() { unpinASRModelDir(weight) })
	}
	defer unpin()

	replacement := bytes.Repeat([]byte("n"), len(original))
	if err := os.WriteFile(weight, replacement, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(weight, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(weight)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || after.Size() != before.Size() ||
		!after.ModTime().Equal(before.ModTime()) || after.Mode() != before.Mode() {
		t.Fatalf("test setup did not preserve stat identity: before=%+v after=%+v", before, after)
	}
	if record.targetIdentity.matches(weight, after) {
		t.Fatal("pin identity accepted an in-place rewrite with identical metadata")
	}

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err != nil {
		t.Fatalf("DeleteASRModelIn: %v", err)
	}
	if isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("in-place rewrite was queued for deletion")
	}
	unpin()
	got, readErr := os.ReadFile(weight)
	if readErr != nil || !bytes.Equal(got, replacement) {
		t.Fatalf("unpin deleted the rewritten weight: %v", readErr)
	}
}

// TestWave4LaneK1gDescendantPinNeverQueuesReplacementDirectory covers finding
// 3's ancestor half: a pin on <genDir>/model.onnx must not tombstone a
// replacement <genDir>, even when the pinned inode was hardlinked into it.
func TestWave4LaneK1gDescendantPinNeverQueuesReplacementDirectory(t *testing.T) {
	dir := t.TempDir()
	baseName := builtinASRModels[0].directory
	gen := modelFixture(t, dir, baseName, "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
	pinnedChild := filepath.Join(gen, "encoder.onnx")

	asrDirMu.Lock()
	pinASRPathLocked(pinnedChild)
	asrDirMu.Unlock()
	var unpinOnce sync.Once
	unpin := func() {
		unpinOnce.Do(func() { unpinASRModelDir(pinnedChild) })
	}
	defer unpin()

	// Process B retires the old generation and publishes a replacement at the
	// same name, hardlinking the pinned inode into it so only the ancestor
	// directory identity can detect the replacement.
	retired := filepath.Join(dir, "retired-generation")
	if err := os.Rename(gen, retired); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(gen, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(retired, "encoder.onnx"), pinnedChild); err != nil {
		t.Fatalf("hardlink pinned child into replacement: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gen, "tokens.txt"), []byte("fresh"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err != nil {
		t.Fatalf("DeleteASRModelIn: %v", err)
	}
	if isRegularFileLstat(filepath.Join(gen, asrDeletePendingMarker)) {
		t.Fatal("replacement generation was tombstoned by a descendant pin")
	}
	unpin()
	if _, err := os.Lstat(pinnedChild); err != nil {
		t.Fatalf("unpin removed the replacement generation: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(gen, "tokens.txt")); err != nil {
		t.Fatalf("replacement generation content was removed: %v", err)
	}
}

// TestWave4LaneK1gDirectDeleteRefusesNonRegularMarker covers finding 4: a
// symlink, directory or otherwise unreadable marker must fail closed instead
// of being skipped and letting the weight be unlinked.
func TestWave4LaneK1gDirectDeleteRefusesNonRegularMarker(t *testing.T) {
	payload := bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes))
	deleteOnce := func(t *testing.T, weight string) error {
		t.Helper()
		asrDirMu.Lock()
		defer asrDirMu.Unlock()
		return deleteFlatASRWeightLocked(weight)
	}
	run := func(t *testing.T, marker func(t *testing.T, sidecar string)) {
		t.Helper()
		dir := t.TempDir()
		weight := filepath.Join(dir, "ggml-english.bin")
		if err := os.WriteFile(weight, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		marker(t, weight+asrDeletePendingMarker)
		if err := deleteOnce(t, weight); err == nil {
			t.Fatal("direct delete accepted a non-regular marker")
		}
		got, err := os.ReadFile(weight)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("non-regular marker authorized deleting the weight: %v", err)
		}
	}

	t.Run("symlink marker", func(t *testing.T) {
		run(t, func(t *testing.T, sidecar string) {
			target := filepath.Join(t.TempDir(), "legacy-marker")
			if err := os.WriteFile(target, []byte("pending\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, sidecar); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		})
	})

	t.Run("directory marker", func(t *testing.T) {
		run(t, func(t *testing.T, sidecar string) {
			if err := os.Mkdir(sidecar, 0o700); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("non-ENOENT lstat error", func(t *testing.T) {
		dir := t.TempDir()
		blocker := filepath.Join(dir, "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if present, err := lstatASRDeletionMarker(filepath.Join(blocker, "marker")); err == nil || present {
			t.Fatalf("marker under a regular file = (%v, %v), want a fail-closed error", present, err)
		}
	})
}

// TestWave4LaneK1gReconcileRestoresEmptyLegacyMarker covers finding 5: a
// zero-byte legacy marker is valid, so crash recovery must restore it even
// though its recorded bytes are empty.
func TestWave4LaneK1gReconcileRestoresEmptyLegacyMarker(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	if err := os.WriteFile(weight, bytes.Repeat([]byte("o"), 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	sidecar := weight + asrDeletePendingMarker
	if err := os.WriteFile(sidecar, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	identity, err := newASRWeightIdentity(weight)
	if err != nil {
		t.Fatal(err)
	}
	parked := newASRVerifyFilePath(dir, asrDeletePendingMarker)
	if parked == "" {
		t.Fatal("could not allocate a parked marker path")
	}
	if err := os.Rename(sidecar, parked); err != nil {
		t.Fatal(err)
	}
	fileID := encodeASRFileIdentity(identity.fileID)
	txPath := newASRFlatTxPath(dir)
	if txPath == "" {
		t.Fatal("could not allocate a transaction record path")
	}
	record := fmt.Sprintf(
		`{"version":%d,"phase":%q,"target":%q,"parked":%q,"original_sidecar_present":true,`+
			`"size":%d,"mtime":%d,"mode":%d,"sha256":%q,"fileid":%q}`,
		asrFlatTxVersion, asrFlatTxPhaseParking, filepath.Base(weight), filepath.Base(parked),
		identity.size, identity.modTime, identity.mode,
		hex.EncodeToString(identity.sha256[:]), fileID)
	if err := os.WriteFile(txPath, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}

	reconcileASRFlatTransactions(dir)

	restored, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatalf("zero-byte legacy marker was not restored: %v", err)
	}
	if len(restored) != 0 {
		t.Fatalf("restored marker = %q, want the exact zero-byte legacy marker", restored)
	}
	if _, err := os.Lstat(parked); !os.IsNotExist(err) {
		t.Fatalf("parked marker survived the restore: %v", err)
	}
	if _, err := os.Lstat(txPath); !os.IsNotExist(err) {
		t.Fatalf("transaction record survived the restore: %v", err)
	}
}

// TestWave4LaneK1gJournalRecoveryRejectsUnsafeModelRoot covers finding 7: no
// lock or journal sweep may run against "", "." or a filesystem root.
func TestWave4LaneK1gJournalRecoveryRejectsUnsafeModelRoot(t *testing.T) {
	for _, raw := range []string{"", ".", "..", string(filepath.Separator)} {
		if root, ok := asrValidModelRoot(raw); ok {
			t.Errorf("asrValidModelRoot(%q) = %q, true; want rejected", raw, root)
		}
	}

	dir := t.TempDir()
	t.Chdir(dir)
	reconcileASRFlatTransactions(".")
	CleanupStaleASRTempDirs(".")
	if pathExistsLstat(filepath.Join(dir, asrFlatLockName)) {
		t.Fatal("journal recovery created a model-root lock in the working directory")
	}
	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, "."); err == nil {
		t.Fatal("DeleteASRModelIn accepted a \".\" model root")
	}
	if pathExistsLstat(filepath.Join(dir, asrFlatLockName)) {
		t.Fatal("delete created a model-root lock in the working directory")
	}
}

// TestWave4LaneK1gTunnelSetupBindsRequestContext covers finding 6: net/http
// detaches the request context before DialTLSContext, so the proxy TCP dial
// itself has to recover the live request context to honor its cancellation and
// deadline.
func TestWave4LaneK1gTunnelSetupBindsRequestContext(t *testing.T) {
	oldLookup := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = oldLookup })
	asrDownloadLookupIPFn = asrProxyPublicLookup

	proxyURL := &url.URL{Scheme: "http", Host: "127.0.0.1:1"}
	dialDeadline := make(chan time.Time, 1)
	dialCanceled := make(chan struct{}, 1)
	client := &http.Client{Transport: &http.Transport{
		Proxy: func(*http.Request) (*url.URL, error) { return proxyURL, nil },
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if deadline, ok := ctx.Deadline(); ok {
				dialDeadline <- deadline
			} else {
				dialDeadline <- time.Time{}
			}
			<-ctx.Done()
			dialCanceled <- struct{}{}
			return nil, ctx.Err()
		},
	}}
	clientForURL, cleanup, err := asrDownloadClient(client)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	requestDeadline := time.Now().Add(200 * time.Millisecond)
	ctx, cancel := context.WithDeadline(t.Context(), requestDeadline)
	defer cancel()
	endpoint, err := url.Parse("https://example.com/model.tar.bz2")
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := clientForURL(endpoint).Do(req); err == nil {
		t.Fatal("blocked proxy dial unexpectedly succeeded")
	}
	select {
	case <-dialCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("proxy TCP dial did not inherit the request cancellation")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("cancellation took %v; the proxy dial was not bound to the request", elapsed)
	}
	select {
	case deadline := <-dialDeadline:
		if deadline.IsZero() {
			t.Fatal("proxy TCP dial ran without the overall setup deadline")
		}
		// The single setup deadline starts before the proxy dial and is the
		// earlier of the request deadline and the tunnel timeout.
		if deadline.After(requestDeadline.Add(50 * time.Millisecond)) {
			t.Fatalf("proxy dial deadline %v is not bounded by the request deadline %v", deadline, requestDeadline)
		}
		if deadline.Before(start) {
			t.Fatalf("proxy dial deadline %v predates the dial", deadline)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("proxy TCP dial never ran")
	}
}
