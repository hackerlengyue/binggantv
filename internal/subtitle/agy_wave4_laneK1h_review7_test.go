package subtitle

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// laneK1hSymlink creates a symlink or skips the test when the platform refuses
// to create one (Windows without developer mode).
func laneK1hSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

// laneK1hPin pins path and returns an idempotent release function.
func laneK1hPin(t *testing.T, path string) func() {
	t.Helper()
	asrDirMu.Lock()
	pinASRPathLocked(path)
	asrDirMu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { unpinASRModelDir(path) }) }
}

func laneK1hDeferred(t *testing.T, path string) bool {
	t.Helper()
	asrDirMu.RLock()
	deferred := asrDeferredCleanup[canonicalPath(path)]
	asrDirMu.RUnlock()
	return deferred
}

// TestWave4LaneK1hAliasedDescendantPinNeverQueuesReplacementDirectory covers
// the alias hole in pinnedDescendantsMatchLocked: a pin taken through a
// symlinked directory is recognized by isPathPinnedLocked, so it must also be
// considered by the replacement check. When the pinned generation is replaced
// at the canonical path (even with a hardlink of the pinned inode) no
// tombstone may be written on the replacement.
func TestWave4LaneK1hAliasedDescendantPinNeverQueuesReplacementDirectory(t *testing.T) {
	root := t.TempDir()
	baseName := builtinASRModels[0].directory
	gen := modelFixture(t, root, baseName+".v1", "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
	aliasDir := filepath.Join(t.TempDir(), "gen-alias")
	laneK1hSymlink(t, gen, aliasDir)
	pinned := filepath.Join(aliasDir, "encoder.onnx")
	unpin := laneK1hPin(t, pinned)
	defer unpin()

	// Process B retires the pinned generation and publishes a replacement at
	// the canonical path, hardlinking the pinned inode into it so only the
	// recorded directory identity can tell the generations apart.
	retired := filepath.Join(root, "retired-generation")
	if err := os.Rename(gen, retired); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(gen, 0o755); err != nil {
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
		t.Fatal("replacement generation was tombstoned by an aliased descendant pin")
	}
	if laneK1hDeferred(t, gen) {
		t.Fatal("replacement generation was recorded as deferred cleanup")
	}

	unpin()
	if _, err := os.Lstat(filepath.Join(gen, "tokens.txt")); err != nil {
		t.Fatalf("unpin removed the replacement generation: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(gen, "encoder.onnx")); err != nil {
		t.Fatalf("unpin removed the replacement generation weight: %v", err)
	}
}

// TestWave4LaneK1hAliasedDescendantPinStillQueuesSameGeneration is the
// positive control for the alias matching: without a replacement, an aliased
// descendant pin must still defer the directory deletion.
func TestWave4LaneK1hAliasedDescendantPinStillQueuesSameGeneration(t *testing.T) {
	root := t.TempDir()
	baseName := builtinASRModels[0].directory
	gen := modelFixture(t, root, baseName+".v1", "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
	aliasDir := filepath.Join(t.TempDir(), "gen-alias")
	laneK1hSymlink(t, gen, aliasDir)
	pinned := filepath.Join(aliasDir, "encoder.onnx")
	unpin := laneK1hPin(t, pinned)
	defer unpin()

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, root); err != nil {
		t.Fatalf("DeleteASRModelIn: %v", err)
	}
	if !isRegularFileLstat(filepath.Join(gen, asrDeletePendingMarker)) {
		t.Fatal("aliased descendant pin did not queue the containing directory")
	}
	if !laneK1hDeferred(t, gen) {
		t.Fatal("aliased descendant pin was not recorded as deferred cleanup")
	}
	if _, err := os.Stat(pinned); err != nil {
		t.Fatalf("pinned weight disappeared while pinned: %v", err)
	}

	unpin()
	if _, err := os.Lstat(gen); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("queued generation still exists after unpin: %v", err)
	}
}

// TestWave4LaneK1hSymlinkTargetRecordsRealAncestors covers pins taken through
// a symlink that points directly at a weight file or at a nested directory.
// The real model directory must be recorded as an ancestor, so deleting it is
// deferred while the session still reads the pinned object.
func TestWave4LaneK1hSymlinkTargetRecordsRealAncestors(t *testing.T) {
	baseName := builtinASRModels[0].directory
	run := func(t *testing.T, target func(gen string) string) {
		t.Helper()
		root := t.TempDir()
		gen := modelFixture(t, root, baseName+".v1", "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
		if err := os.MkdirAll(filepath.Join(gen, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gen, "sub", "inner.onnx"), bytes.Repeat([]byte("i"), 1024), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(t.TempDir(), "external-link")
		laneK1hSymlink(t, target(gen), link)
		unpin := laneK1hPin(t, link)
		defer unpin()

		if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, root); err != nil {
			t.Fatalf("DeleteASRModelIn: %v", err)
		}
		if !isRegularFileLstat(filepath.Join(gen, asrDeletePendingMarker)) {
			t.Fatal("deletion of the real model directory missed the symlink pin")
		}
		if _, err := os.Stat(gen); err != nil {
			t.Fatalf("real model directory disappeared while pinned: %v", err)
		}
		if _, err := os.Stat(link); err != nil {
			t.Fatalf("pinned symlink target disappeared while pinned: %v", err)
		}

		unpin()
		if _, err := os.Lstat(gen); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("queued model directory still exists after unpin: %v", err)
		}
	}

	t.Run("symlink to weight file", func(t *testing.T) {
		run(t, func(gen string) string { return filepath.Join(gen, "encoder.onnx") })
	})
	t.Run("symlink to nested directory", func(t *testing.T) {
		run(t, func(gen string) string { return filepath.Join(gen, "sub") })
	})
}

// TestWave4LaneK1hSymlinkedFlatWeightQueuesMatchingDeletion covers the flat
// weight half: pinning through a symlink must record the real weight's
// identity, so deleting the canonical weight writes a valid v2 marker instead
// of returning success without queueing anything.
func TestWave4LaneK1hSymlinkedFlatWeightQueuesMatchingDeletion(t *testing.T) {
	root := t.TempDir()
	weight := filepath.Join(root, "ggml-english.bin")
	payload := bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(weight, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "weight-link.bin")
	laneK1hSymlink(t, weight, link)
	unpin := laneK1hPin(t, link)
	defer unpin()

	if spec := findModelSpec(t, BuiltinASRModelsIn(root), "english"); !spec.Installed {
		t.Fatalf("flat weight fixture should be installed before deletion: %+v", spec)
	}
	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, root); err != nil {
		t.Fatalf("DeleteASRModelIn: %v", err)
	}
	if _, err := os.Lstat(weight); err != nil {
		t.Fatalf("pinned flat weight was removed: %v", err)
	}
	sidecar := weight + asrDeletePendingMarker
	identity, state := readASRWeightSidecar(sidecar)
	if state != asrWeightSidecarVersioned {
		t.Fatalf("deferred flat weight sidecar state = %v, want versioned", state)
	}
	matches, matchErr := identity.matches(weight)
	if matchErr != nil || !matches {
		t.Fatalf("queued marker does not describe the pinned weight: matches=%v err=%v", matches, matchErr)
	}

	unpin()
	if _, err := os.Lstat(weight); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canonical flat weight survived unpin: %v", err)
	}
	if isRegularFileLstat(sidecar) {
		t.Fatal("deletion sidecar survived deferred removal")
	}
}

// TestWave4LaneK1hInvalidSidecarKeepsIntactModelAvailable covers the pending
// check: only a valid legacy marker or a versioned marker matching the live
// weight may hide a model. A corrupt or mismatched sidecar must leave the
// intact model available while sweeps and explicit deletion still refuse to
// unlink it.
func TestWave4LaneK1hInvalidSidecarKeepsIntactModelAvailable(t *testing.T) {
	payload := bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes))
	writeWeight := func(t *testing.T) (string, string) {
		t.Helper()
		dir := t.TempDir()
		weight := filepath.Join(dir, "ggml-english.bin")
		if err := os.WriteFile(weight, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir, weight
	}
	clearDeferred := func(t *testing.T, path string) {
		t.Helper()
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(path))
		asrDirMu.Unlock()
	}

	t.Run("corrupt sidecar", func(t *testing.T) {
		dir, weight := writeWeight(t)
		sidecar := weight + asrDeletePendingMarker
		if err := os.WriteFile(sidecar, []byte(asrWeightTombstoneHeader+"\nsize=oops\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		clearDeferred(t, weight)

		spec := findModelSpec(t, BuiltinASRModelsIn(dir), "english")
		if !spec.Installed || spec.LocalPath == "" {
			t.Fatalf("intact model with a corrupt sidecar was hidden: %+v", spec)
		}
		asrDirMu.RLock()
		pending := isDeferredCleanupPathLocked(weight)
		asrDirMu.RUnlock()
		if pending {
			t.Fatal("corrupt sidecar still marks the intact weight as pending deletion")
		}

		if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err == nil {
			t.Fatal("explicit delete accepted a corrupt sidecar")
		}
		if _, err := os.Lstat(weight); err != nil {
			t.Fatalf("corrupt sidecar authorized unlinking the weight: %v", err)
		}
		if !isRegularFileLstat(sidecar) {
			t.Fatal("corrupt sidecar was dropped")
		}
	})

	t.Run("mismatched v2 sidecar", func(t *testing.T) {
		dir, weight := writeWeight(t)
		otherDir := t.TempDir()
		other := filepath.Join(otherDir, "other.bin")
		if err := os.WriteFile(other, bytes.Repeat([]byte("o"), len(payload)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeASRWeightTombstone(other); err != nil {
			t.Fatal(err)
		}
		sidecarBytes, readErr := os.ReadFile(other + asrDeletePendingMarker)
		if readErr != nil {
			t.Fatal(readErr)
		}
		sidecar := weight + asrDeletePendingMarker
		if err := os.WriteFile(sidecar, sidecarBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		clearDeferred(t, weight)

		asrDirMu.RLock()
		pending := isDeferredCleanupPathLocked(weight)
		asrDirMu.RUnlock()
		if pending {
			t.Fatal("mismatched sidecar still marks the intact weight as pending deletion")
		}
		spec := findModelSpec(t, BuiltinASRModelsIn(dir), "english")
		if !spec.Installed || spec.LocalPath == "" {
			t.Fatalf("intact model with a mismatched sidecar was hidden: %+v", spec)
		}
		if _, err := os.Lstat(weight); err != nil {
			t.Fatalf("mismatched sidecar authorized unlinking the weight: %v", err)
		}
	})

	t.Run("punctuation flat install", func(t *testing.T) {
		dir := t.TempDir()
		modelPath := filepath.Join(dir, "model.int8.onnx")
		if err := os.WriteFile(modelPath, bytes.Repeat([]byte("m"), 4096), 0o600); err != nil {
			t.Fatal(err)
		}
		sidecar := modelPath + asrDeletePendingMarker
		if err := os.WriteFile(sidecar, []byte(asrWeightTombstoneHeader+"\nsize=oops\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		restorer := NewPunctuationRestorer(dir, "")
		if !restorer.ModelInstalled() {
			t.Fatal("intact punctuation model with a corrupt sidecar was hidden")
		}
		if err := DeletePunctuationModelIn(dir); err == nil {
			t.Fatal("explicit punctuation delete accepted a corrupt sidecar")
		}
		if _, err := os.Lstat(modelPath); err != nil {
			t.Fatalf("corrupt sidecar authorized unlinking the punctuation model: %v", err)
		}
		if !isRegularFileLstat(sidecar) {
			t.Fatal("corrupt punctuation sidecar was dropped")
		}
	})
}
