package subtitle

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

// TestWave4LaneK1lSymlinkPinProtectsResolvedTargetFromReplacement covers review
// 10 finding 1: a pin taken through a symlink owns the resolved target it
// bound. When that target is replaced on disk, a deletion directed at the
// resolved path must not be queued on behalf of the stale snapshot — otherwise
// the eventual unpin would delete the replacement.
func TestWave4LaneK1lSymlinkPinProtectsResolvedTargetFromReplacement(t *testing.T) {
	t.Run("replaced weight is not queued on behalf of a stale pin", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "ggml-english.bin")
		laneK1kWriteWeight(t, target, 'o')
		link := filepath.Join(t.TempDir(), "ggml-english-link.bin")
		laneK1iSymlink(t, target, link)

		pin := laneK1kPin(t, link)
		released := false
		release := func() {
			if released {
				return
			}
			released = true
			laneK1kUnpin(t, pin)
		}
		defer func() {
			release()
			asrDirMu.Lock()
			delete(asrDeferredCleanup, canonicalPath(target))
			clearASRPinsForPathLocked(canonicalPath(link))
			asrDirMu.Unlock()
		}()

		// Publish a replacement weight at the exact resolved path while the
		// session still pins the link that originally bound the old inode.
		replacement := bytes.Repeat([]byte{'r'}, int(minVerifiedModelWeightBytes))
		staged := filepath.Join(root, "replacement-stage.bin")
		if err := os.WriteFile(staged, replacement, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(staged, target); err != nil {
			t.Fatal(err)
		}

		asrDirMu.Lock()
		pinned := isPathPinnedLocked(target)
		markErr := markDeferredCleanupLocked(target)
		deferred := asrDeferredCleanup[canonicalPath(target)]
		pending := isDeferredCleanupPathLocked(target)
		asrDirMu.Unlock()
		if !pinned {
			t.Fatal("the resolved target of an active symlink pin must still be seen as pinned")
		}
		if markErr != nil {
			t.Fatalf("markDeferredCleanupLocked(target): %v", markErr)
		}
		if deferred {
			t.Fatal("a replacement weight was recorded as deferred cleanup")
		}
		if isRegularFileLstat(target + asrDeletePendingMarker) {
			t.Fatal("a deletion sidecar was written for the replacement weight")
		}
		if pending {
			t.Fatal("the replacement weight was hidden as pending deletion")
		}

		release()
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("releasing the stale pin removed the replacement weight: %v", err)
		}
		if !bytes.Equal(got, replacement) {
			t.Fatal("releasing the stale pin damaged the replacement weight")
		}
		if isRegularFileLstat(target + asrDeletePendingMarker) {
			t.Fatal("a deletion sidecar appeared after releasing the stale pin")
		}
	})

	t.Run("matching pin record wins over the stale one", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "ggml-english.bin")
		laneK1kWriteWeight(t, target, 'a')
		link := filepath.Join(t.TempDir(), "ggml-english-link.bin")
		laneK1iSymlink(t, target, link)

		pinStale := laneK1kPin(t, link)
		pinFresh := uint64(0)
		t.Cleanup(func() {
			asrDirMu.Lock()
			unpinASRPathByIDLocked(pinStale)
			unpinASRPathByIDLocked(pinFresh)
			delete(asrDeferredCleanup, canonicalPath(target))
			asrDirMu.Unlock()
		})

		replacement := bytes.Repeat([]byte{'b'}, int(minVerifiedModelWeightBytes))
		staged := filepath.Join(root, "replacement-stage.bin")
		if err := os.WriteFile(staged, replacement, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(staged, target); err != nil {
			t.Fatal(err)
		}
		// A second session pins the replacement directly. Its record describes
		// the live occupant and must authorize queueing it.
		pinFresh = laneK1kPin(t, target)

		asrDirMu.Lock()
		markErr := markDeferredCleanupLocked(target)
		deferred := asrDeferredCleanup[canonicalPath(target)]
		asrDirMu.Unlock()
		if markErr != nil {
			t.Fatalf("markDeferredCleanupLocked(target): %v", markErr)
		}
		if !deferred {
			t.Fatal("the pin record that matches the live occupant did not authorize deferred deletion")
		}
		if !isRegularFileLstat(target + asrDeletePendingMarker) {
			t.Fatal("the queued replacement lost its deletion sidecar")
		}

		// The stale snapshot no longer protects anything, but releasing it must
		// not drain a weight the fresh session still owns.
		laneK1kUnpin(t, pinStale)
		pinStale = 0
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("releasing the stale pin removed a weight pinned by the fresh session: %v", err)
		}
		if !isRegularFileLstat(target + asrDeletePendingMarker) {
			t.Fatal("releasing the stale pin dropped the fresh session's deletion sidecar")
		}

		laneK1kUnpin(t, pinFresh)
		pinFresh = 0
		if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("releasing the fresh pin did not drain its queued weight: %v", err)
		}
	})
}

// TestWave4LaneK1lAncestorTombstoneHidesQueuedTree covers review 10 finding 2:
// ancestor visibility must come from the tombstone that is actually on disk,
// not only from process-local deferred bookkeeping. A tombstone published by
// another process (or surviving a restart) on an ancestor directory hides every
// model file reached through it.
func TestWave4LaneK1lAncestorTombstoneHidesQueuedTree(t *testing.T) {
	english := builtinModel(t, "english")

	// queuedModelFixture builds a queued directory tree plus a model directory
	// whose selected file is a symlink into it. The tombstone sits on an
	// ancestor above the file's immediate parent, and asrDeferredCleanup has no
	// entry for it.
	queuedModelFixture := func(t *testing.T, linkName string) (root, queued, selected string) {
		t.Helper()
		root = t.TempDir()
		queued = filepath.Join(root, "queued-install")
		weightDir := filepath.Join(queued, "nested")
		if err := os.MkdirAll(weightDir, 0o700); err != nil {
			t.Fatal(err)
		}
		laneK1kWriteWeight(t, filepath.Join(weightDir, "encoder.onnx"), 'q')
		laneK1kWriteWeight(t, filepath.Join(weightDir, "model.int8.onnx"), 'q')
		if err := os.WriteFile(filepath.Join(weightDir, "tokens.txt"), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeTombstoneFile(filepath.Join(queued, asrDeletePendingMarker)); err != nil {
			t.Fatal(err)
		}
		modelDir := modelFixture(t, root, english.directory, "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
		selected = filepath.Join(modelDir, linkName)
		if err := os.Remove(selected); err != nil {
			t.Fatal(err)
		}
		laneK1iSymlink(t, filepath.Join(weightDir, linkName), selected)
		return root, queued, selected
	}

	assertNoLocalQueueEntry := func(t *testing.T, queued string) {
		t.Helper()
		asrDirMu.RLock()
		local := asrDeferredCleanup[canonicalPath(queued)]
		asrDirMu.RUnlock()
		if local {
			t.Fatalf("test setup must not rely on in-memory deferred state for %q", queued)
		}
	}

	t.Run("symlinked weight inside a queued ancestor", func(t *testing.T) {
		root, queued, encoder := queuedModelFixture(t, "encoder.onnx")
		assertNoLocalQueueEntry(t, queued)

		asrDirMu.RLock()
		pending := isDeferredCleanupPathLocked(encoder)
		asrDirMu.RUnlock()
		if !pending {
			t.Fatal("a weight inside an on-disk tombstoned tree was not reported as pending deletion")
		}
		if _, _, err := english.sherpaFiles(root); !errors.Is(err, ErrASRMissingModelFiles) {
			t.Fatalf("sherpaFiles accepted a weight inside a queued ancestor: %v", err)
		}
		if spec := findModelSpec(t, BuiltinASRModelsIn(root), english.id); spec.Installed {
			t.Fatalf("catalog reported a weight inside a queued ancestor as installed: %+v", spec)
		}
	})

	t.Run("symlinked tokens table inside a queued ancestor", func(t *testing.T) {
		root, queued, tokens := queuedModelFixture(t, "tokens.txt")
		assertNoLocalQueueEntry(t, queued)

		asrDirMu.RLock()
		pending := isDeferredCleanupPathLocked(tokens)
		asrDirMu.RUnlock()
		if !pending {
			t.Fatal("a tokens table inside an on-disk tombstoned tree was not reported as pending deletion")
		}
		if _, _, err := english.sherpaFiles(root); !errors.Is(err, ErrASRTokensMissing) {
			t.Fatalf("sherpaFiles accepted a tokens symlink inside a queued ancestor: %v", err)
		}
		if spec := findModelSpec(t, BuiltinASRModelsIn(root), english.id); spec.Installed {
			t.Fatalf("catalog reported a tokens table inside a queued ancestor as installed: %+v", spec)
		}
	})

	t.Run("non-regular ancestor marker hides nothing", func(t *testing.T) {
		root := t.TempDir()
		queued := filepath.Join(root, "not-queued-install")
		weightDir := filepath.Join(queued, "nested")
		if err := os.MkdirAll(weightDir, 0o700); err != nil {
			t.Fatal(err)
		}
		weight := filepath.Join(weightDir, "encoder.onnx")
		laneK1kWriteWeight(t, weight, 'n')
		// A symlink named like a tombstone authorizes nothing: only a regular
		// in-directory marker hides the tree.
		payload := filepath.Join(root, "marker-payload.txt")
		if err := os.WriteFile(payload, []byte("not a tombstone"), 0o600); err != nil {
			t.Fatal(err)
		}
		laneK1iSymlink(t, payload, filepath.Join(queued, asrDeletePendingMarker))

		modelDir := modelFixture(t, root, english.directory, "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
		encoder := filepath.Join(modelDir, "encoder.onnx")
		if err := os.Remove(encoder); err != nil {
			t.Fatal(err)
		}
		laneK1iSymlink(t, weight, encoder)

		asrDirMu.RLock()
		pending := isDeferredCleanupPathLocked(encoder)
		asrDirMu.RUnlock()
		if pending {
			t.Fatal("a non-regular ancestor marker hid an otherwise intact model file")
		}
		if _, _, err := english.sherpaFiles(root); err != nil {
			t.Fatalf("sherpaFiles rejected a model under a non-regular ancestor marker: %v", err)
		}
		if spec := findModelSpec(t, BuiltinASRModelsIn(root), english.id); !spec.Installed {
			t.Fatalf("catalog hid a model under a non-regular ancestor marker: %+v", spec)
		}
	})
}

// TestWave4LaneK1lSherpaAcquisitionPinsSelectedSymlinkedFiles covers review 10
// finding 3: acquireBackend used to pin only the model directory, so a selected
// ONNX weight that is a symlink into a sibling installation left that sibling
// deletable while the session was still reading through the link. Every
// selected file is now pinned, which keeps the sibling installation alive
// until the session's release callback runs.
func TestWave4LaneK1lSherpaAcquisitionPinsSelectedSymlinkedFiles(t *testing.T) {
	root := t.TempDir()
	sibling := modelFixture(t, root, builtinModel(t, "mandarin").directory, "tokens.txt", "model.int8.onnx")
	siblingWeight := filepath.Join(sibling, "model.int8.onnx")

	english := builtinModel(t, "english")
	modelDir := modelFixture(t, root, english.directory, "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
	encoder := filepath.Join(modelDir, "encoder.onnx")
	if err := os.Remove(encoder); err != nil {
		t.Fatal(err)
	}
	laneK1iSymlink(t, siblingWeight, encoder)

	bin := sherpaFixture(t, asrSherpa, "sibling-alive", true)
	sess := NewLiveASRSession(LiveASRConfig{ModelDir: root, ModelID: english.id, WhisperBinPath: bin}, nil)
	b, unpin, err := sess.acquireBackend()
	if err != nil {
		t.Fatalf("acquireBackend: %v", err)
	}
	release := sync.OnceFunc(unpin)
	t.Cleanup(release)
	if b.modelDir != modelDir {
		t.Fatalf("acquired model dir = %q, want %q", b.modelDir, modelDir)
	}

	asrDirMu.RLock()
	weightPinned := isPathPinnedLocked(siblingWeight)
	dirPinned := isPathPinnedLocked(sibling)
	asrDirMu.RUnlock()
	if !weightPinned || !dirPinned {
		t.Fatalf("acquisition did not pin the symlinked sibling target: weight=%v dir=%v", weightPinned, dirPinned)
	}

	// Deleting the sibling installation while the session reads through the
	// link must be deferred, exactly like a directly pinned model directory.
	if err := DeleteASRModelIn(ASRModelSpec{ID: "mandarin"}, root); err != nil {
		t.Fatalf("DeleteASRModelIn(mandarin) while sibling weight pinned: %v", err)
	}
	if _, err := os.Stat(siblingWeight); err != nil {
		t.Fatalf("sibling weight was removed while the session still reads it: %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("sibling installation was removed while the session still reads it: %v", err)
	}
	if !isRegularFileLstat(filepath.Join(sibling, asrDeletePendingMarker)) {
		t.Fatal("deferred sibling deletion did not leave a tombstone")
	}
	if findModelSpec(t, BuiltinASRModelsIn(root), "mandarin").Installed {
		t.Fatal("the queued sibling installation was still reported as installed")
	}

	release()
	if _, err := os.Stat(sibling); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sibling installation still exists after the session released its pins: %v", err)
	}
}

func TestWave4LaneK1lStaleSymlinkPinProtectsReplacementThroughAliasedParent(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "model-root-alias")
	laneK1iSymlink(t, root, alias)
	name := "ggml-english.bin"
	weight := filepath.Join(root, name)
	aliasedWeight := filepath.Join(alias, name)
	target := filepath.Join(t.TempDir(), "previous.bin")
	laneK1kWriteWeight(t, target, 'o')
	laneK1iSymlink(t, target, weight)
	release := laneK1iPin(t, weight)
	t.Cleanup(release)

	if err := os.Remove(weight); err != nil {
		t.Fatal(err)
	}
	replacement := laneK1kWriteWeight(t, weight, 'r')
	info, err := os.Lstat(aliasedWeight)
	if err != nil {
		t.Fatal(err)
	}
	asrDirMu.RLock()
	pinned := isPathPinnedLocked(aliasedWeight)
	identity, found := pinnedIdentityLocked(aliasedWeight, info)
	asrDirMu.RUnlock()
	if !pinned {
		t.Fatal("deletion through the parent alias did not see the stale pin")
	}
	if !found || identity.matches(aliasedWeight, info) {
		t.Error("pin lookup through the parent alias did not return a stale identity")
	}

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, alias); err != nil {
		t.Fatalf("delete through parent alias: %v", err)
	}
	if laneK1iDeferred(t, aliasedWeight) || isRegularFileLstat(weight+asrDeletePendingMarker) {
		t.Error("deletion through the parent alias queued the replacement weight")
	}
	release()
	got, err := os.ReadFile(weight)
	if err != nil || !bytes.Equal(got, replacement) {
		t.Fatalf("releasing the stale pin did not preserve the replacement weight: %v", err)
	}
}

func TestWave4LaneK1lFreshSherpaPinAuthorizesSiblingDeletion(t *testing.T) {
	root := t.TempDir()
	sibling := modelFixture(t, root, builtinModel(t, "mandarin").directory, "tokens.txt", "model.int8.onnx")
	weight := filepath.Join(sibling, "model.int8.onnx")
	english := builtinModel(t, "english")
	modelDir := modelFixture(t, root, english.directory, "tokens.txt", "decoder.onnx", "joiner.onnx")
	laneK1iSymlink(t, weight, filepath.Join(modelDir, "encoder.onnx"))
	bin := sherpaFixture(t, asrSherpa, "sibling-alive", true)
	config := LiveASRConfig{ModelDir: root, ModelID: english.id, WhisperBinPath: bin}
	acquire := func() func() {
		t.Helper()
		sess := NewLiveASRSession(config, nil)
		_, unpin, err := sess.acquireBackend()
		if err != nil {
			t.Fatalf("acquireBackend: %v", err)
		}
		release := sync.OnceFunc(unpin)
		t.Cleanup(release)
		return release
	}
	releaseStale := acquire()
	staged := filepath.Join(sibling, "replacement-stage")
	laneK1kWriteWeight(t, staged, 'r')
	if err := os.Rename(staged, weight); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(sibling, asrDeletePendingMarker)
	spec := ASRModelSpec{ID: "mandarin"}
	if err := DeleteASRModelIn(spec, root); err != nil {
		t.Fatal(err)
	}
	if laneK1iDeferred(t, sibling) || isRegularFileLstat(marker) {
		t.Fatal("a stale pin alone queued the sibling directory with an unpinned replacement weight")
	}

	releaseFresh := acquire()
	if err := DeleteASRModelIn(spec, root); err != nil {
		t.Fatal(err)
	}
	if !laneK1iDeferred(t, sibling) || !isRegularFileLstat(marker) {
		t.Fatal("the fresh weight pin did not authorize a sibling directory tombstone")
	}
	releaseStale()
	if _, err := os.Stat(weight); err != nil {
		t.Fatalf("the sibling weight did not survive while the fresh pin was active: %v", err)
	}
	releaseFresh()
	if _, err := os.Lstat(sibling); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the sibling directory remained after both releases: %v", err)
	}
}

func TestWave4LaneK1lAncestorTombstonePreservesDirectoryWhitespace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Win32 normalizes trailing spaces in ordinary directory names")
	}
	root := t.TempDir()
	queued := filepath.Join(root, "queued dir ")
	weightDir := filepath.Join(queued, "nested")
	if err := os.MkdirAll(weightDir, 0o700); err != nil {
		t.Fatal(err)
	}
	weight := filepath.Join(weightDir, "encoder.onnx")
	laneK1kWriteWeight(t, weight, 'q')
	if err := writeTombstoneFile(filepath.Join(queued, asrDeletePendingMarker)); err != nil {
		t.Fatal(err)
	}
	if !hasAncestorDeletePendingMarker(weight) {
		t.Error("the ancestor walk missed the tombstone in a directory ending in a space")
	}
	asrDirMu.RLock()
	pending := isDeferredCleanupPathLocked(weight)
	asrDirMu.RUnlock()
	if !pending {
		t.Error("a descendant of the tombstoned directory was not reported as pending deletion")
	}

	// Trimming a basename made of spaces would skip its immediate parent.
	spaceDir := filepath.Join(queued, " ")
	if err := os.Mkdir(spaceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if !hasAncestorDeletePendingMarker(filepath.Dir(filepath.Join(spaceDir, "encoder.onnx"))) {
		t.Error("the ancestor walk missed the tombstone when the starting directory was named with a space")
	}
}

// Codex Re-Review #12 (Wave-4 Lane K1):
// Pinning a weight symlink through one parent alias (alias1/ggml-tiny.bin ->
// oldTarget), replacing the link with a regular weight in the real directory,
// and calling DeleteASRModelIn through a second parent alias (alias2) must
// still recognize the pinned slot via resolvedWrittenPath and preserve the
// replacement weight both during DeleteASRModelIn and after unpinning.
func TestWave4LaneK1Review12TwoParentAliasesPreserveReplacementWeight(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink test")
	}
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	alias1 := filepath.Join(base, "alias1")
	alias2 := filepath.Join(base, "alias2")
	targetDir := filepath.Join(base, "targets")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, alias1); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, alias2); err != nil {
		t.Fatal(err)
	}

	oldTarget := filepath.Join(targetDir, "old.bin")
	laneK1kWriteWeight(t, oldTarget, 'o')
	realWeight := filepath.Join(realDir, "ggml-english.bin")
	if err := os.Symlink(oldTarget, realWeight); err != nil {
		t.Fatal(err)
	}

	// Pin the symlink through alias1.
	pinPath := filepath.Join(alias1, "ggml-english.bin")
	asrDirMu.Lock()
	token := pinASRPathWithIDLocked(pinPath)
	asrDirMu.Unlock()
	released := false
	release := func() {
		if !released {
			released = true
			unpinASRPathByID(token)
		}
	}
	t.Cleanup(release)

	// Replace the symlink in realDir with a regular replacement weight.
	staged := filepath.Join(realDir, "replacement-stage.bin")
	laneK1kWriteWeight(t, staged, 'r')
	if err := os.Rename(staged, realWeight); err != nil {
		t.Fatal(err)
	}

	// Deleting through alias2 must neither erase the replacement immediately
	// nor queue a sidecar for it.
	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, alias2); err != nil {
		t.Fatalf("DeleteASRModelIn via alias2: %v", err)
	}
	if _, err := os.Lstat(realWeight); err != nil {
		t.Fatalf("replacement weight was deleted immediately via alias2: %v", err)
	}
	if sidecar := realWeight + asrDeletePendingMarker; isRegularFileLstat(sidecar) {
		t.Fatalf("stale pin via alias1 wrote a deletion sidecar for replacement weight: %s", sidecar)
	}

	// Releasing the stale pin must leave the replacement weight intact.
	release()
	if _, err := os.Lstat(realWeight); err != nil {
		t.Fatalf("replacement weight was deleted on unpin: %v", err)
	}
}

// Codex Re-Review #13 (Wave-4 Lane K1):
//  1. Case-variant parent aliases (alias1 -> models, alias2 -> MODELS) on
//     case-insensitive filesystems must still recognize the same physical
//     written slot via parent OS file identity.
//  2. Distinct directories named "models " and "models" must not collapse to
//     the same recorded path when resolving parents.
func TestWave4LaneK1Review13CaseVariantParentAliasesPreserveReplacement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink test")
	}
	base := t.TempDir()
	lowerDir := filepath.Join(base, "models")
	upperDir := filepath.Join(base, "MODELS")
	if err := os.MkdirAll(lowerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	infoLower, err := os.Stat(lowerDir)
	if err != nil {
		t.Fatal(err)
	}
	infoUpper, err := os.Stat(upperDir)
	if err != nil || !os.SameFile(infoLower, infoUpper) {
		t.Skip("case-sensitive filesystem")
	}

	alias1 := filepath.Join(base, "alias1")
	alias2 := filepath.Join(base, "alias2")
	targetDir := filepath.Join(base, "targets")
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(lowerDir, alias1); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(upperDir, alias2); err != nil {
		t.Fatal(err)
	}

	oldTarget := filepath.Join(targetDir, "old.bin")
	laneK1kWriteWeight(t, oldTarget, 'o')
	realWeight := filepath.Join(lowerDir, "ggml-english.bin")
	if err := os.Symlink(oldTarget, realWeight); err != nil {
		t.Fatal(err)
	}

	asrDirMu.Lock()
	token := pinASRPathWithIDLocked(filepath.Join(alias1, "ggml-english.bin"))
	asrDirMu.Unlock()
	released := false
	release := func() {
		if !released {
			released = true
			unpinASRPathByID(token)
		}
	}
	t.Cleanup(release)

	staged := filepath.Join(lowerDir, "replacement-stage.bin")
	laneK1kWriteWeight(t, staged, 'r')
	if err := os.Rename(staged, realWeight); err != nil {
		t.Fatal(err)
	}

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, alias2); err != nil {
		t.Fatalf("DeleteASRModelIn via case-variant alias2: %v", err)
	}
	if _, err := os.Lstat(realWeight); err != nil {
		t.Fatalf("replacement weight deleted immediately via case-variant alias2: %v", err)
	}
	if sidecar := realWeight + asrDeletePendingMarker; isRegularFileLstat(sidecar) {
		t.Fatalf("stale pin wrote deletion sidecar via case-variant alias2: %s", sidecar)
	}

	release()
	if _, err := os.Lstat(realWeight); err != nil {
		t.Fatalf("replacement weight deleted on unpin: %v", err)
	}
}

func TestWave4LaneK1Review13TrailingSpaceParentDirDoesNotCollide(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Win32 normalizes trailing spaces in directory names")
	}
	base := t.TempDir()
	spacedDir := filepath.Join(base, "models ")
	plainDir := filepath.Join(base, "models")
	if err := os.MkdirAll(spacedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(plainDir, 0o700); err != nil {
		t.Fatal(err)
	}

	spacedWeight := filepath.Join(spacedDir, "ggml-english.bin")
	plainWeight := filepath.Join(plainDir, "ggml-english.bin")
	laneK1kWriteWeight(t, spacedWeight, 's')
	laneK1kWriteWeight(t, plainWeight, 'p')

	asrDirMu.Lock()
	token := pinASRPathWithIDLocked(spacedWeight)
	asrDirMu.Unlock()
	t.Cleanup(func() { unpinASRPathByID(token) })

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, plainDir); err != nil {
		t.Fatalf("DeleteASRModelIn on plainDir: %v", err)
	}
	if _, err := os.Lstat(plainWeight); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unrelated weight in plainDir was not deleted (collided with trailing-space dir): err=%v", err)
	}
	if _, err := os.Lstat(spacedWeight); err != nil {
		t.Fatalf("pinned weight in spacedDir was touched: %v", err)
	}
}

func TestWave4LaneK1Review14ResolvedSlotPreservesReplacement(t *testing.T) {
	for _, targetName := range []string{"ggml-english.bin", "GGML-ENGLISH.BIN"} {
		t.Run(targetName, func(t *testing.T) {
			root := t.TempDir()
			models := filepath.Join(root, "models")
			if err := os.Mkdir(models, 0o700); err != nil {
				t.Fatal(err)
			}
			upperModels := filepath.Join(root, "MODELS")
			if _, err := os.Stat(upperModels); errors.Is(err, os.ErrNotExist) {
				t.Skip("case-sensitive filesystem")
			} else if err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(root, "alias")
			laneK1iSymlink(t, upperModels, alias)
			target := filepath.Join(models, "ggml-english.bin")
			laneK1kWriteWeight(t, target, 'o')
			sessionPath := filepath.Join(root, "session.bin")
			laneK1iSymlink(t, filepath.Join(models, targetName), sessionPath)
			release := laneK1iPin(t, sessionPath)
			t.Cleanup(release)

			staged := filepath.Join(models, "staged.bin")
			replacement := laneK1kWriteWeight(t, staged, 'r')
			if err := os.Rename(staged, target); err != nil {
				t.Fatal(err)
			}
			if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, alias); err != nil {
				t.Fatal(err)
			}
			checkReplacement := func(phase string) {
				t.Helper()
				got, err := os.ReadFile(target)
				if err != nil || !bytes.Equal(got, replacement) {
					t.Fatalf("replacement weight did not survive %s: %v", phase, err)
				}
				if _, err := os.Lstat(target + asrDeletePendingMarker); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected marker %s: %v", phase, err)
				}
			}
			checkReplacement("deletion through the case-variant alias")
			release()
			checkReplacement("unpinning")
		})
	}
}

func TestWave4LaneK1Review15ResolvedSlotPreservesReplacementSymlink(t *testing.T) {
	root := t.TempDir()
	models := filepath.Join(root, "models")
	if err := os.Mkdir(models, 0o700); err != nil {
		t.Fatal(err)
	}
	upperModels := filepath.Join(root, "MODELS")
	if _, err := os.Stat(upperModels); errors.Is(err, os.ErrNotExist) {
		t.Skip("case-sensitive filesystem")
	} else if err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(models, "ggml-english.bin")
	laneK1kWriteWeight(t, target, 'o')
	sessionPath := filepath.Join(root, "session.bin")
	laneK1iSymlink(t, target, sessionPath)
	release := laneK1iPin(t, sessionPath)
	t.Cleanup(release)

	replacement := filepath.Join(root, "replacement.bin")
	laneK1kWriteWeight(t, replacement, 'r')
	staged := filepath.Join(models, "staged-link.bin")
	laneK1iSymlink(t, replacement, staged)
	if err := os.Rename(staged, target); err != nil {
		t.Fatal(err)
	}

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, upperModels); err != nil {
		t.Fatal(err)
	}
	assertPreserved := func(phase string) {
		t.Helper()
		if got, err := os.Readlink(target); err != nil || got != replacement {
			t.Fatalf("replacement symlink after %s points to %q, want %q: %v", phase, got, replacement, err)
		}
		if _, err := os.Lstat(target + asrDeletePendingMarker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no deletion marker after %s: %v", phase, err)
		}
	}
	assertPreserved("deleting through MODELS")
	release()
	assertPreserved("unpinning")
}

func TestWave4LaneK1Review14DeletePreservesModelDirectoryWhitespace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Win32 normalizes trailing spaces in ordinary directory names")
	}
	root := t.TempDir()
	plain := filepath.Join(root, "models")
	spaced := filepath.Join(root, "models ")
	for _, dir := range []string{plain, spaced} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	plainWeight := filepath.Join(plain, "ggml-english.bin")
	spacedWeight := filepath.Join(spaced, "ggml-english.bin")
	plainPayload := laneK1kWriteWeight(t, plainWeight, 'p')
	laneK1kWriteWeight(t, spacedWeight, 's')

	t.Setenv("KANKAN_ASR_MODEL_DIR", spaced)
	if got := asrModelDir("  "); got != spaced {
		t.Errorf("blank model directory selected %q, want %q", got, spaced)
	}
	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, spaced); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(spacedWeight); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("weight in the trailing-space directory was not deleted: %v", err)
	}
	if got, err := os.ReadFile(plainWeight); err != nil || !bytes.Equal(got, plainPayload) {
		t.Errorf("weight in the plain directory changed: %v", err)
	}
}

func TestWave4LaneK1Review14DirectoryPinPreservesResolvedWhitespace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Win32 normalizes trailing spaces in ordinary directory names")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(root, "models")
	spaced := filepath.Join(root, "models ")
	for _, dir := range []string{plain, spaced} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "session-dir")
	laneK1iSymlink(t, spaced, link)
	token := laneK1kPin(t, link)
	t.Cleanup(func() { unpinASRPathByID(token) })
	asrDirMu.RLock()
	rec := asrPinRecords[token]
	asrDirMu.RUnlock()

	if rec.resolvedPath != spaced {
		t.Errorf("resolved directory = %q, want %q", rec.resolvedPath, spaced)
	}
	plainInfo, err := os.Stat(plain)
	if err != nil {
		t.Fatal(err)
	}
	spacedInfo, err := os.Stat(spaced)
	if err != nil {
		t.Fatal(err)
	}
	if !rec.hasTarget || !rec.targetIdentity.matches(spaced, spacedInfo) || rec.targetIdentity.matches(plain, plainInfo) {
		t.Fatal("directory pin did not capture the identity of the trailing-space directory")
	}
}

func TestWave4LaneK1Review14StaleCaseVariantHardlinkDoesNotBlockDeletion(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "ggml-english.bin")
	pinned := filepath.Join(root, "GGML-ENGLISH.BIN")
	laneK1kWriteWeight(t, pinned, 'o')
	if _, err := os.Lstat(target); err == nil {
		t.Skip("case-insensitive filesystem")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	release := laneK1iPin(t, pinned)
	t.Cleanup(release)

	// The snapshot describes the original inode. Both live names now refer to
	// a different inode, so deleting target must be independent of the pin.
	staged := filepath.Join(root, "staged.bin")
	replacement := laneK1kWriteWeight(t, staged, 'r')
	if err := os.Rename(staged, pinned); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(pinned, target); err != nil {
		t.Fatal(err)
	}
	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale pin on the case-variant hard link blocked deletion: %v", err)
	}
	release()
	if got, err := os.ReadFile(pinned); err != nil || !bytes.Equal(got, replacement) {
		t.Errorf("deletion changed the other directory entry: %v", err)
	}
}

func TestWave4LaneK1Review16MovedSymlinkAtResolvedSlotIsPreserved(t *testing.T) {
	root := t.TempDir()
	models := filepath.Join(root, "models")
	alias := filepath.Join(models, "alias")
	if err := os.MkdirAll(alias, 0o700); err != nil {
		t.Fatal(err)
	}
	name := "ggml-english.bin"
	target := filepath.Join(models, name)
	laneK1kWriteWeight(t, target, 'o')
	// After the move, the same link text resolves one directory higher.
	laneK1kWriteWeight(t, filepath.Join(root, name), 'r')
	relative := filepath.Join("..", name)
	link := filepath.Join(alias, "link.bin")
	laneK1iSymlink(t, relative, link)
	release := laneK1iPin(t, link)
	t.Cleanup(release)

	if err := os.Rename(link, target); err != nil {
		t.Fatal(err)
	}
	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, models); err != nil {
		t.Fatal(err)
	}
	if laneK1iDeferred(t, target) {
		t.Error("deletion queued the moved symlink at the resolved slot")
	}
	if _, err := os.Lstat(target + asrDeletePendingMarker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("deletion wrote a marker for the moved symlink: %v", err)
	}
	release()
	if got, err := os.Readlink(target); err != nil || got != relative {
		t.Errorf("moved symlink after unpin = %q, want %q: %v", got, relative, err)
	}
}

func TestWave4LaneK1Review16UnknownCaseSensitivityUsesSlotLookup(t *testing.T) {
	dir := t.TempDir()
	const upper, lower = "GGML-ENGLISH.BIN", "ggml-english.bin"
	upperPath, lowerPath := filepath.Join(dir, upper), filepath.Join(dir, lower)
	laneK1kWriteWeight(t, upperPath, 'o')
	matches := func() bool {
		return sameASRSlotBase(dir, upper, lower, func(string) asrDirCaseSensitivity { return asrCaseUnknown })
	}

	if _, err := os.Lstat(lowerPath); errors.Is(err, os.ErrNotExist) {
		if matches() {
			t.Error("a missing case variant matched the existing entry")
		}
		laneK1kWriteWeight(t, lowerPath, 'r')
		if matches() {
			t.Error("case variants with distinct inodes matched")
		}
		if err := os.Remove(lowerPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(upperPath, lowerPath); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	if !matches() {
		t.Error("case variants with the same inode did not match")
	}
}

func TestWave4LaneK1Review16LinuxUnreadableParentUsesSlotLookup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux directory casefold query")
	}
	dir := t.TempDir()
	const upper, lower = "GGML-ENGLISH.BIN", "ggml-english.bin"
	upperPath, lowerPath := filepath.Join(dir, upper), filepath.Join(dir, lower)
	laneK1kWriteWeight(t, upperPath, 'o')
	release := laneK1iPin(t, upperPath)
	t.Cleanup(release)
	staged := filepath.Join(dir, "replacement.bin")
	replacement := laneK1kWriteWeight(t, staged, 'r')
	if err := os.Rename(staged, upperPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(lowerPath); errors.Is(err, os.ErrNotExist) {
		// Exercise the same-inode fallback on filesystems without casefold.
		if err := os.Link(upperPath, lowerPath); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error(err)
		}
	})
	if f, err := os.Open(dir); err == nil {
		f.Close()
		t.Skip("current user can open directories without read permission")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	if got := asrDirCaseSensitivityOf(dir); got != asrCaseUnknown {
		t.Errorf("case sensitivity for unreadable parent = %v, want unknown", got)
	}
	if !sameASRSlotBase(dir, upper, lower, asrDirCaseSensitivityOf) {
		t.Error("searchable entries with the same inode did not match")
	}
	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(lowerPath + asrDeletePendingMarker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("deletion wrote a marker for the replacement: %v", err)
	}
	release()
	if got, err := os.ReadFile(lowerPath); err != nil || !bytes.Equal(got, replacement) {
		t.Errorf("deletion or unpin removed the replacement: %v", err)
	}

	if err := os.Chmod(dir, 0o200); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(lowerPath); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected lookup to be denied without search permission: %v", err)
	}
	if !sameASRSlotBase(dir, upper, lower, asrDirCaseSensitivityOf) {
		t.Error("case variants with denied lookups did not match")
	}
}

func TestWave4LaneK1Review16WindowsChildPrefixUsesDirectoryIdentity(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "models", "nested")
	other := filepath.Join(root, "MODELS", "nested")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := other
	if _, err := os.Stat(other); err == nil {
		// On a case-insensitive filesystem, keep the case variant as a
		// positive control and create a distinct directory for the negative.
		other = filepath.Join(root, "other", "nested")
	} else if errors.Is(err, os.ErrNotExist) {
		alias = ""
	} else {
		t.Fatal(err)
	}
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	// Supply the suffix Windows filepath.Rel returns after folding the prefix.
	rel := filepath.Join("english", "encoder.onnx")
	if asrChildPrefixMatches(base, filepath.Join(other, rel), rel) {
		t.Error("a differently spelled prefix with a distinct directory identity matched")
	}
	if !asrChildPrefixMatches(base, filepath.Join(base, rel), rel) {
		t.Error("an exact directory prefix did not match")
	}
	if alias != "" && !asrChildPrefixMatches(base, filepath.Join(alias, rel), rel) {
		t.Error("a case-variant prefix for the same directory did not match")
	}
	if runtime.GOOS == "windows" && alias == "" && isSafeChildPath(base, filepath.Join(other, rel)) {
		t.Error("a child of a distinct Windows case-variant directory matched")
	}
}
