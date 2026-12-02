package subtitle

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// laneK1kPin acquires one snapshot of path and returns its release token.
func laneK1kPin(t *testing.T, path string) uint64 {
	t.Helper()
	asrDirMu.Lock()
	defer asrDirMu.Unlock()
	id := pinASRPathWithIDLocked(path)
	if id == 0 {
		t.Fatalf("pin %q did not produce a token", path)
	}
	return id
}

func laneK1kUnpin(t *testing.T, id uint64) {
	t.Helper()
	asrDirMu.Lock()
	defer asrDirMu.Unlock()
	unpinASRPathByIDLocked(id)
}

func laneK1kWriteWeight(t *testing.T, path string, fill byte) []byte {
	t.Helper()
	payload := bytes.Repeat([]byte{fill}, int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	return payload
}

// TestWave4LaneK1kRetargetedSymlinkKeepsEachSessionsTarget covers review 9
// finding 1: pin records are per acquisition, not per spelling. Session 1 pins
// S -> TargetA, S is retargeted to TargetB, session 2 pins S, and both targets
// are queued. Each session keeps its own target protected; releasing session 1
// drains TargetA while TargetB stays protected until session 2 releases.
func TestWave4LaneK1kRetargetedSymlinkKeepsEachSessionsTarget(t *testing.T) {
	dir := t.TempDir()
	weightA := filepath.Join(dir, "target-a.bin")
	weightB := filepath.Join(dir, "target-b.bin")
	laneK1kWriteWeight(t, weightA, 'a')
	laneK1kWriteWeight(t, weightB, 'b')
	link := filepath.Join(t.TempDir(), "model-link.bin")
	laneK1iSymlink(t, weightA, link)

	pin1 := laneK1kPin(t, link)
	pin2 := uint64(0)
	t.Cleanup(func() {
		asrDirMu.Lock()
		unpinASRPathByIDLocked(pin1)
		unpinASRPathByIDLocked(pin2)
		clearASRPinsForPathLocked(canonicalPath(link))
		delete(asrDeferredCleanup, canonicalPath(weightA))
		delete(asrDeferredCleanup, canonicalPath(weightB))
		asrDirMu.Unlock()
	})
	if pin1 == pin2 {
		t.Fatalf("two acquisitions shared token %d", pin1)
	}

	// Session 2 opens the same spelling after the link was retargeted. Its
	// snapshot must bind TargetB, while session 1's keeps TargetA.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	laneK1iSymlink(t, weightB, link)
	pin2 = laneK1kPin(t, link)

	asrDirMu.Lock()
	if !isPathPinnedLocked(weightA) {
		asrDirMu.Unlock()
		t.Fatal("session 1 lost its original target after the symlink was retargeted")
	}
	if !isPathPinnedLocked(weightB) {
		asrDirMu.Unlock()
		t.Fatal("session 2's target is not protected")
	}
	if err := markDeferredCleanupLocked(weightA); err != nil {
		asrDirMu.Unlock()
		t.Fatalf("queue TargetA: %v", err)
	}
	if err := markDeferredCleanupLocked(weightB); err != nil {
		asrDirMu.Unlock()
		t.Fatalf("queue TargetB: %v", err)
	}
	asrDirMu.Unlock()

	for _, path := range []string{weightA, weightB} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("queued target %q disappeared while both sessions are active: %v", path, err)
		}
		if !isRegularFileLstat(path + asrDeletePendingMarker) {
			t.Fatalf("queued target %q lost its deletion sidecar", path)
		}
	}

	// Releasing session 1 must drain only TargetA; TargetB still belongs to
	// session 2's live snapshot.
	laneK1kUnpin(t, pin1)
	pin1 = 0
	if _, err := os.Lstat(weightA); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("release of session 1 left its queued target behind: %v", err)
	}
	if _, err := os.Lstat(weightB); err != nil {
		t.Fatalf("release of session 1 removed session 2's target: %v", err)
	}
	if !isRegularFileLstat(weightB + asrDeletePendingMarker) {
		t.Fatal("release of session 1 dropped session 2's deletion sidecar")
	}

	laneK1kUnpin(t, pin2)
	pin2 = 0
	if _, err := os.Lstat(weightB); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("release of session 2 did not drain its queued target: %v", err)
	}
}

// TestWave4LaneK1kCorruptAliasSidecarDoesNotMaskQueuedTarget covers review 9
// finding 2: a corrupt sidecar beside a symlink must not short-circuit the
// resolved target's valid sidecar.
func TestWave4LaneK1kCorruptAliasSidecarDoesNotMaskQueuedTarget(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	laneK1kWriteWeight(t, weight, 'w')
	if err := writeASRWeightTombstone(weight); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "ggml-english-link.bin")
	laneK1iSymlink(t, weight, link)
	if err := os.WriteFile(link+asrDeletePendingMarker, []byte("not-a-marker\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	asrDirMu.RLock()
	pending := isDeferredCleanupPathLocked(link)
	asrDirMu.RUnlock()
	if !pending {
		t.Fatal("corrupt sidecar beside the symlink masked the target's queued deletion")
	}
	if !hasDeletePendingMarker(link) {
		t.Fatal("symlink missed the target's queued deletion marker")
	}
}

// TestWave4LaneK1kStaleSidecarDoesNotHideReplacementSymlink covers review 9
// finding 3: a queued weight that was moved elsewhere and replaced by a symlink
// to the moved file must stay visible. Availability (which must not follow the
// replacement link) and cleanup (which Lstats the link) agree on rejecting the
// stale sidecar, and cleanup drops the marker without unlinking the link.
func TestWave4LaneK1kStaleSidecarDoesNotHideReplacementSymlink(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	payload := laneK1kWriteWeight(t, weight, 'o')
	if err := writeASRWeightTombstone(weight); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(dir, "ggml-english-moved.bin")
	if err := os.Rename(weight, moved); err != nil {
		t.Fatal(err)
	}
	laneK1iSymlink(t, moved, weight)

	asrDirMu.Lock()
	asrDeferredCleanup[canonicalPath(weight)] = true
	pending := isDeferredCleanupPathLocked(weight)
	asrDirMu.Unlock()
	if pending {
		t.Fatal("stale sidecar hid the replacement symlink from the catalog")
	}

	asrDirMu.Lock()
	removeDeferredPathLocked(weight)
	deferred := asrDeferredCleanup[canonicalPath(weight)]
	asrDirMu.Unlock()
	if deferred {
		t.Fatal("cleanup kept a deferred entry for the rejected stale sidecar")
	}
	info, err := os.Lstat(weight)
	if err != nil {
		t.Fatalf("cleanup unlinked the replacement symlink: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("cleanup replaced the replacement symlink with %v", info.Mode())
	}
	got, err := os.ReadFile(moved)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("cleanup damaged the moved weight: %v", err)
	}
	if isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("cleanup left the stale identity sidecar in place")
	}
}

// TestWave4LaneK1kSherpaQueuedWeightSymlinkRejected covers review 9 finding 4:
// a Sherpa model whose required ONNX weight or tokens file is a symlink to a
// weight queued for deletion must be rejected both by sherpaFiles (backend
// acquisition) and by the catalog listing.
func TestWave4LaneK1kSherpaQueuedWeightSymlinkRejected(t *testing.T) {
	queuedWeight := func(t *testing.T, name string, size int) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		payload := bytes.Repeat([]byte("q"), size)
		if err := os.WriteFile(path, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeASRWeightTombstone(path); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("transducer encoder", func(t *testing.T) {
		root := t.TempDir()
		model := builtinASRModels[0]
		modelDir := modelFixture(t, root, model.directory, "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
		encoder := filepath.Join(modelDir, "encoder.onnx")
		if err := os.Remove(encoder); err != nil {
			t.Fatal(err)
		}
		laneK1iSymlink(t, queuedWeight(t, "queued-encoder.onnx", int(minVerifiedModelWeightBytes)), encoder)

		if _, _, err := model.sherpaFiles(root); !errors.Is(err, ErrASRMissingModelFiles) {
			t.Fatalf("sherpaFiles accepted a queued encoder symlink: %v", err)
		}
		if spec := findModelSpec(t, BuiltinASRModelsIn(root), model.id); spec.Installed {
			t.Fatalf("catalog reported a queued encoder symlink as installed: %+v", spec)
		}
	})

	t.Run("ctc model", func(t *testing.T) {
		root := t.TempDir()
		model := builtinASRModels[1]
		modelDir := modelFixture(t, root, model.directory, "tokens.txt", "model.int8.onnx")
		weight := filepath.Join(modelDir, "model.int8.onnx")
		if err := os.Remove(weight); err != nil {
			t.Fatal(err)
		}
		laneK1iSymlink(t, queuedWeight(t, "queued-model.int8.onnx", int(minVerifiedModelWeightBytes)), weight)

		if _, _, err := model.sherpaFiles(root); !errors.Is(err, ErrASRMissingModelFiles) {
			t.Fatalf("sherpaFiles accepted a queued CTC weight symlink: %v", err)
		}
		if spec := findModelSpec(t, BuiltinASRModelsIn(root), model.id); spec.Installed {
			t.Fatalf("catalog reported a queued CTC weight symlink as installed: %+v", spec)
		}
	})

	t.Run("tokens", func(t *testing.T) {
		root := t.TempDir()
		model := builtinASRModels[0]
		modelDir := modelFixture(t, root, model.directory, "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
		tokens := filepath.Join(modelDir, "tokens.txt")
		if err := os.Remove(tokens); err != nil {
			t.Fatal(err)
		}
		laneK1iSymlink(t, queuedWeight(t, "queued-tokens.txt", 4096), tokens)

		if _, _, err := model.sherpaFiles(root); !errors.Is(err, ErrASRTokensMissing) {
			t.Fatalf("sherpaFiles accepted a queued tokens symlink: %v", err)
		}
		if spec := findModelSpec(t, BuiltinASRModelsIn(root), model.id); spec.Installed {
			t.Fatalf("catalog reported a queued tokens symlink as installed: %+v", spec)
		}
	})
}
