package subtitle

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// laneK1iSymlink creates a symlink or skips the test when the platform refuses
// to create one (Windows without developer mode).
func laneK1iSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

// laneK1iPin pins path and returns an idempotent release function.
func laneK1iPin(t *testing.T, path string) func() {
	t.Helper()
	asrDirMu.Lock()
	pinASRPathLocked(path)
	asrDirMu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { unpinASRModelDir(path) }) }
}

func laneK1iDeferred(t *testing.T, path string) bool {
	t.Helper()
	asrDirMu.RLock()
	deferred := asrDeferredCleanup[canonicalPath(path)]
	asrDirMu.RUnlock()
	return deferred
}

// TestWave4LaneK1iSeparatePinIdentityNeverAuthorizesReplacementDirectory covers
// review 8 finding 1: ancestor identities used to live in one global table, so a
// directory pinned elsewhere and then moved into the generation path could lend
// its identity to a deletion of the replacement. Every pin now owns its own
// ancestor identities, so a replacement directory that is not the directory the
// weight was pinned under never authorizes a tombstone.
func TestWave4LaneK1iSeparatePinIdentityNeverAuthorizesReplacementDirectory(t *testing.T) {
	root := t.TempDir()
	baseName := builtinASRModels[0].directory
	gen := modelFixture(t, root, baseName+".v1", "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")

	// Pin the weight through an alias directory elsewhere: the written path is
	// not lexically under the generation path, so the old code could only prove
	// descendancy through dynamic resolution plus the shared ancestor table.
	aliasDir := filepath.Join(t.TempDir(), "gen-alias")
	laneK1iSymlink(t, gen, aliasDir)
	pinnedAlias := filepath.Join(aliasDir, "encoder.onnx")
	unpinWeight := laneK1iPin(t, pinnedAlias)
	defer unpinWeight()

	// Separately pin a weight inside a directory that is about to become the
	// replacement generation. Its pin records that directory's identity in the
	// old shared table.
	dirB := filepath.Join(t.TempDir(), "replacement-generation")
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	otherWeight := filepath.Join(dirB, "other-weight.bin")
	if err := os.WriteFile(otherWeight, bytes.Repeat([]byte("o"), 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	unpinOther := laneK1iPin(t, otherWeight)
	defer unpinOther()

	// Retire the pinned generation and move dirB into its path, hardlinking the
	// pinned inode so only directory identity can tell the occupants apart.
	retired := filepath.Join(root, "retired-generation")
	if err := os.Rename(gen, retired); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dirB, gen); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(retired, "encoder.onnx"), filepath.Join(gen, "encoder.onnx")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "tokens.txt"), []byte("fresh"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, root); err != nil {
		t.Fatalf("DeleteASRModelIn: %v", err)
	}
	if isRegularFileLstat(filepath.Join(gen, asrDeletePendingMarker)) {
		t.Fatal("replacement generation was tombstoned through another pin's ancestor identity")
	}
	if laneK1iDeferred(t, gen) {
		t.Fatal("replacement generation was recorded as deferred cleanup")
	}

	unpinWeight()
	for _, name := range []string{"tokens.txt", "other-weight.bin", "encoder.onnx"} {
		if _, err := os.Lstat(filepath.Join(gen, name)); err != nil {
			t.Fatalf("unpin removed %s from the replacement directory: %v", name, err)
		}
	}
}

// TestWave4LaneK1iRemovedOrRetargetedSymlinkKeepsTargetPinned covers review 8
// finding 2: a pin must keep protecting the object that existed at pin time even
// when its symlink is unlinked or retargeted afterwards. Dynamic re-resolution
// at deletion time used to lose the protection and reap the original model.
func TestWave4LaneK1iRemovedOrRetargetedSymlinkKeepsTargetPinned(t *testing.T) {
	for _, tc := range []struct {
		name     string
		retarget bool
	}{
		{"removed symlink", false},
		{"retargeted symlink", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			baseName := builtinASRModels[0].directory
			gen := modelFixture(t, root, baseName+".v1", "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
			link := filepath.Join(t.TempDir(), "model-link")
			laneK1iSymlink(t, filepath.Join(gen, "encoder.onnx"), link)
			unpin := laneK1iPin(t, link)
			defer unpin()

			var other string
			if tc.retarget {
				other = filepath.Join(t.TempDir(), "other.bin")
				if err := os.WriteFile(other, bytes.Repeat([]byte("t"), 4096), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if tc.retarget {
				laneK1iSymlink(t, other, link)
			}

			if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, root); err != nil {
				t.Fatalf("DeleteASRModelIn: %v", err)
			}
			if !isRegularFileLstat(filepath.Join(gen, asrDeletePendingMarker)) {
				t.Fatal("deletion of the pinned real directory missed the removed/retargeted link")
			}
			if _, err := os.Stat(filepath.Join(gen, "encoder.onnx")); err != nil {
				t.Fatalf("pinned real weight disappeared while pinned: %v", err)
			}
			if _, err := os.Stat(gen); err != nil {
				t.Fatalf("pinned real directory disappeared while pinned: %v", err)
			}

			unpin()
			if _, err := os.Lstat(gen); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("queued generation still exists after unpin: %v", err)
			}
			if tc.retarget {
				if _, err := os.Lstat(other); err != nil {
					t.Fatalf("unpin removed the retargeted link's file: %v", err)
				}
			}
			// Ancestor identities belong to the pin record, so dropping the pin
			// drops all of them with no global table left behind.
			cleanLink := canonicalPath(link)
			asrDirMu.RLock()
			_, pinned := asrPinnedDirs[cleanLink]
			recorded := asrLatestPinRecordForPathLocked(cleanLink) != nil
			leaked := false
			for _, rec := range asrPinRecords {
				if rec.writtenPath == cleanLink {
					leaked = true
				}
			}
			asrDirMu.RUnlock()
			if pinned || recorded || leaked {
				t.Fatalf("pin state leaked after unpin: pinned=%v record=%v leak=%v", pinned, recorded, leaked)
			}
		})
	}
}

// TestWave4LaneK1iCaseVariantSpellingStillQueuesGeneration covers review 8
// finding 3: a case-variant spelling of the generation directory must still be
// recognized as the same directory by OS identity, so an unchanged generation
// is tombstoned and deleted instead of silently skipped.
func TestWave4LaneK1iCaseVariantSpellingStillQueuesGeneration(t *testing.T) {
	root := t.TempDir()
	baseName := builtinASRModels[0].directory
	gen := modelFixture(t, root, baseName+".v1", "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
	variantGen := filepath.Join(root, strings.ToUpper(baseName)+".v1")
	pinned := filepath.Join(variantGen, "encoder.onnx")
	if _, err := os.Lstat(pinned); err != nil {
		t.Skipf("filesystem is case-sensitive: %v", err)
	}
	unpin := laneK1iPin(t, pinned)
	defer unpin()

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, root); err != nil {
		t.Fatalf("DeleteASRModelIn: %v", err)
	}
	if !isRegularFileLstat(filepath.Join(gen, asrDeletePendingMarker)) {
		t.Fatal("case-variant descendant pin did not queue the unchanged generation")
	}

	unpin()
	if _, err := os.Lstat(gen); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("queued generation still exists after unpin: %v", err)
	}
}

// TestWave4LaneK1iCorruptSidecarOverridesStaleDeferredFlag covers review 8
// finding 4: the in-memory deferred flag used to hide an intact model before the
// on-disk marker was validated. Corrupting the sidecar while the deletion is
// queued and still pinned must make the catalog and backend report the model as
// available again.
func TestWave4LaneK1iCorruptSidecarOverridesStaleDeferredFlag(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	payload := bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(weight, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	bin := executableFixture(t, asrWhisperCLI)
	unpin := laneK1iPin(t, weight)
	defer unpin()

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err != nil {
		t.Fatalf("DeleteASRModelIn: %v", err)
	}
	sidecar := weight + asrDeletePendingMarker
	if !isRegularFileLstat(sidecar) {
		t.Fatal("pinned delete did not queue the flat weight")
	}
	asrDirMu.RLock()
	staleFlag := asrDeferredCleanup[canonicalPath(weight)]
	asrDirMu.RUnlock()
	if !staleFlag {
		t.Fatal("pinned delete did not set the in-memory deferred flag")
	}

	// Corrupt the marker without clearing the in-memory flag: exactly the stale
	// state review 8 describes.
	if err := os.WriteFile(sidecar, []byte("not-a-marker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	asrDirMu.RLock()
	pending := isDeferredCleanupPathLocked(weight)
	asrDirMu.RUnlock()
	if pending {
		t.Fatal("corrupt sidecar still reported the intact weight as pending deletion")
	}

	spec := findModelSpec(t, BuiltinASRModelsIn(dir), "english")
	if !spec.Installed || spec.LocalPath == "" {
		t.Fatalf("catalog hid the intact model behind a corrupt sidecar: %+v", spec)
	}
	sess := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "english", WhisperBinPath: bin}, nil)
	backend, err := sess.backend()
	if err != nil {
		t.Fatalf("backend refused the intact model behind a corrupt sidecar: %v", err)
	}
	if canonicalPath(backend.modelDir) != canonicalPath(weight) {
		t.Fatalf("backend model = %q, want %q", backend.modelDir, weight)
	}

	unpin()
	if _, err := os.Lstat(weight); err != nil {
		t.Fatalf("unpin deleted a weight guarded by a corrupt marker: %v", err)
	}
}

// TestWave4LaneK1iSymlinkCannotReopenQueuedWeight covers review 8 finding 5: a
// deletion queued beside the canonical weight must also be visible when the same
// weight is reached through a symlink, so a new session cannot reopen it.
func TestWave4LaneK1iSymlinkCannotReopenQueuedWeight(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	payload := bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(weight, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	bin := executableFixture(t, asrWhisperCLI)
	unpin := laneK1iPin(t, weight)
	defer unpin()

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err != nil {
		t.Fatalf("DeleteASRModelIn: %v", err)
	}
	if !isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("pinned delete did not queue the canonical weight")
	}

	link := filepath.Join(t.TempDir(), "ggml-english.bin")
	laneK1iSymlink(t, weight, link)
	if !hasDeletePendingMarker(link) {
		t.Fatal("symlink missed the canonical weight's deletion marker")
	}
	asrDirMu.RLock()
	pending := isDeferredCleanupPathLocked(link)
	asrDirMu.RUnlock()
	if !pending {
		t.Fatal("symlink missed the canonical weight's queued deletion")
	}

	sess := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: link, WhisperBinPath: bin}, nil)
	if _, err := sess.backend(); !errors.Is(err, ErrASRBackendUnavailable) {
		t.Fatalf("backend reopened a queued weight through a symlink: %v", err)
	}

	unpin()
	if _, err := os.Lstat(weight); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("queued weight survived unpin: %v", err)
	}
}

// TestWave4LaneK1iPinnedModelSymlinkDefersAndUnlinksLinkOnly covers review 8
// finding 6: deleting a pinned model symlink used to compare the link's Lstat
// identity against the real target's identity, silently skip queueing, and
// leave the link installed. The pin snapshot now binds the link itself, so the
// deletion is deferred and unpin removes only the link.
func TestWave4LaneK1iPinnedModelSymlinkDefersAndUnlinksLinkOnly(t *testing.T) {
	root := t.TempDir()
	external := filepath.Join(t.TempDir(), "external-weight.bin")
	payload := bytes.Repeat([]byte("e"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(external, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "ggml-english.bin")
	laneK1iSymlink(t, external, link)
	unpin := laneK1iPin(t, link)
	defer unpin()

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, root); err != nil {
		t.Fatalf("DeleteASRModelIn: %v", err)
	}
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("pinned model symlink disappeared during deletion: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("pinned model symlink was replaced with %v", info.Mode())
	}
	sidecar := link + asrDeletePendingMarker
	identity, state := readASRWeightSidecar(sidecar)
	if state != asrWeightSidecarVersioned {
		t.Fatalf("deferred symlink sidecar state = %v, want versioned", state)
	}
	if matches, matchErr := identity.matches(link); matchErr != nil || !matches {
		t.Fatalf("queued marker does not describe the pinned symlink: matches=%v err=%v", matches, matchErr)
	}

	unpin()
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("queued model symlink survived unpin: %v", err)
	}
	if isRegularFileLstat(sidecar) {
		t.Fatal("deletion sidecar survived deferred removal")
	}
	got, err := os.ReadFile(external)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("unpin touched the external symlink target: %v", err)
	}
}
