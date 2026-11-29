package subtitle

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func writeFakeExecutable(t *testing.T, dir, name, script string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRound56FindBinaryInStandardPathsWithMinimalPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable permission and shell fixture test")
	}

	fallbackDir1 := t.TempDir()
	fallbackDir2 := t.TempDir()

	// Create a non-executable file in fallbackDir1 to verify it is skipped.
	nonExecFFmpeg := filepath.Join(fallbackDir1, "ffmpeg")
	if err := os.WriteFile(nonExecFFmpeg, []byte("not executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create a directory named sherpa-onnx in fallbackDir1 to verify directories are skipped.
	if err := os.Mkdir(filepath.Join(fallbackDir1, asrSherpa), 0o755); err != nil {
		t.Fatal(err)
	}

	wantFFmpeg := writeFakeExecutable(t, fallbackDir2, "ffmpeg", "exit 0\n")
	wantSherpa := writeFakeExecutable(t, fallbackDir2, asrSherpa, `printf '{"text":"ok"}\n' >&2`+"\n")
	wantSherpaOffline := writeFakeExecutable(t, fallbackDir1, asrSherpaOffline, `printf '{"text":"ok"}\n'`+"\n")
	wantMain := writeFakeExecutable(t, fallbackDir2, "main", "exit 0\n")

	origDirs := standardBinaryDirsFn
	standardBinaryDirsFn = func() []string { return []string{fallbackDir1, fallbackDir2} }
	t.Cleanup(func() { standardBinaryDirsFn = origDirs })

	// Simulate macOS Finder / launchd minimal PATH with none of our binaries.
	t.Setenv("PATH", t.TempDir())

	equal(t, "ffmpeg fallback", findBinaryInStandardPaths("ffmpeg"), wantFFmpeg)
	equal(t, "sherpa-onnx fallback", findBinaryInStandardPaths(asrSherpa), wantSherpa)
	equal(t, "sherpa-onnx-offline fallback", findBinaryInStandardPaths(asrSherpaOffline), wantSherpaOffline)
	equal(t, "whisper fallback to main", findBinaryInStandardPaths(asrWhisperCLI, asrWhisper, "main"), wantMain)

	// Higher-priority whisper-cli wins over legacy main once present.
	wantWhisperCLI := writeFakeExecutable(t, fallbackDir1, asrWhisperCLI, "exit 0\n")
	equal(t, "whisper-cli preferred over main", findBinaryInStandardPaths(asrWhisperCLI, asrWhisper, "main"), wantWhisperCLI)

	// Missing binary returns empty string and explicit missing paths do not search fallback dirs.
	equal(t, "missing binary", findBinaryInStandardPaths("definitely-nonexistent-binary"), "")
	if _, err := lookPathOrStandardPaths("/nonexistent/dir/ffmpeg"); err == nil {
		t.Fatal("lookPathOrStandardPaths should fail for explicit missing path")
	}

	// Wire check: LiveASRSession.backend resolves sherpa-onnx and whisper-cli under minimal PATH.
	modelsDir := t.TempDir()
	modelFixture(t, modelsDir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30", "tokens.txt", "model.int8.onnx")
	modelFixture(t, modelsDir, "english", "model.bin")

	sherpaSession := NewLiveASRSession(LiveASRConfig{ModelDir: modelsDir, ModelID: "mandarin"}, nil)
	sherpaBackend, err := sherpaSession.backend()
	if err != nil {
		t.Fatalf("sherpa backend with minimal PATH: %v", err)
	}
	equal(t, "sherpa backend bin", sherpaBackend.bin, wantSherpa)

	whisperSession := NewLiveASRSession(LiveASRConfig{ModelDir: modelsDir, ModelID: "english"}, nil)
	whisperBackend, err := whisperSession.backend()
	if err != nil {
		t.Fatalf("whisper backend with minimal PATH: %v", err)
	}
	equal(t, "whisper backend bin", whisperBackend.bin, wantWhisperCLI)

	// Wire check: LiveASRSession.Run resolves ffmpeg and whisper-cli via fallback dir when PATH is minimal.
	runFallbackDir := t.TempDir()
	// Fake ffmpeg emits 4 zero bytes (2 samples of 16kHz mono s16le PCM) using shell built-in printf.
	writeFakeExecutable(t, runFallbackDir, "ffmpeg", `printf '\0\0\0\0'`)
	writeFakeExecutable(t, runFallbackDir, asrWhisperCLI, `
while [ "$#" -gt 0 ]; do
  case "$1" in
    -of) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
printf 'Fallback ASR line\n' > "$out.txt"
`)
	standardBinaryDirsFn = func() []string { return []string{runFallbackDir} }

	var asrLines []LiveSubtitleLine
	runSession := NewLiveASRSession(LiveASRConfig{
		StreamURL:    filepath.Join(t.TempDir(), "sample.wav"),
		ModelDir:     modelsDir,
		ModelID:      "english",
		ChunkSeconds: 1,
	}, func(l LiveSubtitleLine) { asrLines = append(asrLines, l) })
	if err := runSession.Run(t.Context()); err != nil {
		t.Fatalf("LiveASRSession.Run with fallback ffmpeg/whisper: %v", err)
	}
	if len(asrLines) != 1 || asrLines[0].Original != "Fallback ASR line" {
		t.Fatalf("fallback ASR lines = %+v, want 1 line 'Fallback ASR line'", asrLines)
	}

	// Wire check: StreamEmbeddedSubtitlesWithOptions in captions.go resolves ffmpeg via fallback dir.
	captionFFmpegDir := t.TempDir()
	writeFakeExecutable(t, captionFFmpegDir, "ffmpeg", `printf 'WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nFallback cue\n\n'`)
	standardBinaryDirsFn = func() []string { return []string{captionFFmpegDir} }

	var cues []Cue
	if err := StreamEmbeddedSubtitlesWithOptions(t.Context(), "", filepath.Join(t.TempDir(), "sample.mkv"), "", nil, "", false, 0, func(c Cue) {
		cues = append(cues, c)
	}); err != nil {
		t.Fatalf("StreamEmbeddedSubtitlesWithOptions with fallback ffmpeg: %v", err)
	}
	if len(cues) != 1 || cues[0].Text != "Fallback cue" {
		t.Fatalf("fallback ffmpeg cues = %+v, want 1 cue 'Fallback cue'", cues)
	}
}

func TestRound56CleanupStaleASRTempDirs(t *testing.T) {
	modelsDir := t.TempDir()

	// Create a stale staging dir older than asrStaleStageMaxAge that MUST be swept.
	staleStage := filepath.Join(modelsDir, ".tmp-asr-stage-12345")
	if err := os.MkdirAll(filepath.Join(staleStage, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	staleFile := filepath.Join(staleStage, "nested", "partial.onnx")
	if err := os.WriteFile(staleFile, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-(asrStaleStageMaxAge + 5*time.Minute))
	for _, p := range []string{staleFile, filepath.Join(staleStage, "nested"), staleStage} {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	// Create a fresh untracked staging dir (simulating a concurrent second process)
	// that MUST NOT be deleted before asrStaleStageMaxAge.
	freshOtherProcStage := filepath.Join(modelsDir, ".tmp-asr-stage-other-proc")
	if err := os.MkdirAll(freshOtherProcStage, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create an old staging dir whose nested file was recently written: MUST NOT be deleted.
	activelyWritingStage := filepath.Join(modelsDir, ".tmp-asr-stage-writing")
	if err := os.MkdirAll(filepath.Join(activelyWritingStage, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	freshChild := filepath.Join(activelyWritingStage, "nested", "weights.onnx")
	if err := os.WriteFile(freshChild, []byte("in-progress"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(activelyWritingStage, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	stalePtrTmp := filepath.Join(modelsDir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30.active.tmp-99999")
	if err := os.WriteFile(stalePtrTmp, []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Unrelated directory whose name matches *.active.tmp-* MUST NOT be removed.
	dirNamedLikePtrTmp := filepath.Join(modelsDir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30.active.tmp-77777")
	if err := os.MkdirAll(filepath.Join(dirNamedLikePtrTmp, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Regular file with non-model prefix or non-numeric suffix MUST NOT be removed.
	unrelatedPtrLikeFile := filepath.Join(modelsDir, "unrelated.active.tmp-abc")
	if err := os.WriteFile(unrelatedPtrLikeFile, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Sidecar entries must never delete directories (whether the sidecar itself is a dir or a regular file).
	keepDirFromDirSidecar := filepath.Join(modelsDir, "custom-dir-a")
	if err := os.MkdirAll(keepDirFromDirSidecar, 0o755); err != nil {
		t.Fatal(err)
	}
	dirSidecar := keepDirFromDirSidecar + asrDeletePendingMarker
	if err := os.MkdirAll(dirSidecar, 0o755); err != nil {
		t.Fatal(err)
	}
	keepDirFromFileSidecar := filepath.Join(modelsDir, "custom-dir-b")
	if err := os.MkdirAll(keepDirFromFileSidecar, 0o755); err != nil {
		t.Fatal(err)
	}
	fileSidecarForDir := keepDirFromFileSidecar + asrDeletePendingMarker
	if err := os.WriteFile(fileSidecarForDir, []byte("pending\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create an old active in-flight stage dir tracked via canonicalPath that MUST NOT
	// be deleted even if older than asrStaleStageMaxAge.
	activeStage := filepath.Join(modelsDir, ".tmp-asr-stage-active")
	if err := os.MkdirAll(activeStage, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(activeStage, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	asrDirMu.Lock()
	asrActiveTempPaths[canonicalPath(activeStage)]++
	asrDirMu.Unlock()
	t.Cleanup(func() {
		asrDirMu.Lock()
		delete(asrActiveTempPaths, canonicalPath(activeStage))
		asrDirMu.Unlock()
	})

	// Create a healthy installed model and its live .active pointer that MUST remain untouched.
	healthyDir := modelFixture(t, modelsDir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30", "tokens.txt", "model.int8.onnx")
	livePtr := filepath.Join(modelsDir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30.active")
	if err := os.WriteFile(livePtr, []byte("sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	CleanupStaleASRTempDirs(modelsDir)

	if _, err := os.Stat(staleStage); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale stage dir was not removed: %v", err)
	}
	if _, err := os.Stat(stalePtrTmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale .active.tmp-* file was not removed: %v", err)
	}
	if _, err := os.Stat(freshOtherProcStage); err != nil {
		t.Errorf("fresh untracked stage dir from another process was prematurely removed: %v", err)
	}
	if _, err := os.Stat(activelyWritingStage); err != nil {
		t.Errorf("stage dir with recently modified child was prematurely removed: %v", err)
	}
	if _, err := os.Stat(activeStage); err != nil {
		t.Errorf("active stage dir was prematurely removed: %v", err)
	}
	if _, err := os.Stat(dirNamedLikePtrTmp); err != nil {
		t.Errorf("directory matching *.active.tmp-* was removed: %v", err)
	}
	if _, err := os.Stat(unrelatedPtrLikeFile); err != nil {
		t.Errorf("unrelated *.active.tmp-* file was removed: %v", err)
	}
	if _, err := os.Stat(keepDirFromDirSidecar); err != nil {
		t.Errorf("directory was removed via directory sidecar: %v", err)
	}
	if _, err := os.Stat(keepDirFromFileSidecar); err != nil {
		t.Errorf("directory was removed via file sidecar: %v", err)
	}
	if _, err := os.Stat(healthyDir); err != nil {
		t.Errorf("healthy model dir was removed: %v", err)
	}
	if _, err := os.Stat(livePtr); err != nil {
		t.Errorf("live .active pointer was removed: %v", err)
	}

	// Relative vs absolute path canonicalization: registering a relative path protects
	// the staging directory when CleanupStaleASRTempDirs is called with an absolute path.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if relStage, relErr := filepath.Rel(cwd, activeStage); relErr == nil {
		asrDirMu.Lock()
		delete(asrActiveTempPaths, canonicalPath(activeStage))
		asrActiveTempPaths[canonicalPath(relStage)]++
		asrDirMu.Unlock()
		CleanupStaleASRTempDirs(modelsDir)
		if _, err := os.Stat(activeStage); err != nil {
			t.Errorf("active stage dir registered via relative path was removed: %v", err)
		}
	}
}

func TestRound56FindBinaryWindowsRejectsScriptsAndExtensionless(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()

	// dir1 contains an extensionless file, .cmd, .bat, and a directory named ffmpeg.exe.
	for _, name := range []string{"ffmpeg", "ffmpeg.cmd", "ffmpeg.bat"} {
		if err := os.WriteFile(filepath.Join(dir1, name), []byte("script"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir1, "ffmpeg.exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	// dir2 contains the real regular .exe binary.
	wantExe := filepath.Join(dir2, "ffmpeg.exe")
	if err := os.WriteFile(wantExe, []byte("MZ"), 0o644); err != nil {
		t.Fatal(err)
	}

	equal(t, "windows skips extensionless/.cmd/.bat/dir and picks .exe",
		findBinaryInDirs([]string{dir1, dir2}, "windows", "ffmpeg"), wantExe)
	equal(t, "windows returns empty when only extensionless/.cmd/.bat exist",
		findBinaryInDirs([]string{dir1}, "windows", "ffmpeg"), "")
	equal(t, "windows accepts explicit .exe name",
		findBinaryInDirs([]string{dir1, dir2}, "windows", "ffmpeg.exe"), wantExe)
	equal(t, "windows rejects explicit .cmd name",
		findBinaryInDirs([]string{dir1, dir2}, "windows", "ffmpeg.cmd"), "")
	equal(t, "windows rejects explicit .bat name",
		findBinaryInDirs([]string{dir1, dir2}, "windows", "ffmpeg.bat"), "")

	for _, badPath := range []string{
		filepath.Join(dir1, "ffmpeg"),
		filepath.Join(dir1, "ffmpeg.cmd"),
		filepath.Join(dir1, "ffmpeg.bat"),
	} {
		if got, err := lookPathOrDirs(badPath, []string{dir1, dir2}, "windows"); err == nil {
			t.Errorf("lookPathOrDirs(%q, windows) = %q, want error", badPath, got)
		}
	}
	gotExplicit, err := lookPathOrDirs(filepath.Join(dir2, "ffmpeg"), nil, "windows")
	if err != nil {
		t.Fatalf("lookPathOrDirs(dir2/ffmpeg, windows) error = %v", err)
	}
	equal(t, "windows explicit path resolves .exe", gotExplicit, wantExe)
}

func TestRound56FailedDeletionPreservesTombstoneAndNeverReappears(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture test")
	}

	t.Run("failed directory sweep and unpin keep tombstone until unlocked", func(t *testing.T) {
		dir := t.TempDir()
		modelPath := modelFixture(t, dir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30", "tokens.txt", "model.int8.onnx")
		lockedWeight := filepath.Join(modelPath, "model.int8.onnx")
		bin := executableFixture(t, asrSherpa, `printf '{"text":"alive"}\n' >&2`)

		sess := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "mandarin", WhisperBinPath: bin}, nil)
		_, unpin, err := sess.acquireBackend()
		if err != nil {
			t.Fatalf("acquireBackend: %v", err)
		}
		var once sync.Once
		release := func() { once.Do(unpin) }
		defer release()

		if err := DeleteASRModelIn(ASRModelSpec{ID: "mandarin"}, dir); err != nil {
			t.Fatalf("DeleteASRModelIn: %v", err)
		}

		// Simulate a locked weight file preventing removal during final unpin AND restart sweep,
		// including the rename a sweep performs before removing a tombstoned directory outside the lock.
		locked := true
		origRemoveAll := asrRemoveAllFn
		asrRemoveAllFn = func(p string) error {
			if locked && canonicalPath(p) == canonicalPath(lockedWeight) {
				return errors.New("simulated file lock")
			}
			return origRemoveAll(p)
		}
		t.Cleanup(func() { asrRemoveAllFn = origRemoveAll })
		origRename := asrRenameFn
		asrRenameFn = func(oldPath, newPath string) error {
			if locked && canonicalPath(oldPath) == canonicalPath(modelPath) {
				return errors.New("simulated directory lock")
			}
			return origRename(oldPath, newPath)
		}
		t.Cleanup(func() { asrRenameFn = origRename })

		// Final unpin attempts deletion, fails on lockedWeight, MUST preserve tombstone and deferred state.
		release()
		tombstone := filepath.Join(modelPath, asrDeletePendingMarker)
		if _, err := os.Lstat(tombstone); err != nil {
			t.Fatalf("tombstone was lost after failed unpin deletion: %v", err)
		}
		if findModelSpec(t, BuiltinASRModelsIn(dir), "mandarin").Installed {
			t.Fatal("model reappeared after failed unpin deletion")
		}
		if _, _, err := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "mandarin", WhisperBinPath: bin}, nil).acquireBackend(); !errors.Is(err, ErrASRBackendUnavailable) {
			t.Fatalf("acquireBackend selected failed-delete model: %v", err)
		}

		// Simulate restart (clear in-memory deferred map) while lock persists: sweep fails
		// and MUST still keep tombstone and report Installed=false.
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(modelPath))
		asrDirMu.Unlock()

		CleanupStaleASRTempDirs(dir)
		if _, err := os.Lstat(tombstone); err != nil {
			t.Fatalf("tombstone was lost after failed restart sweep: %v", err)
		}
		if findModelSpec(t, BuiltinASRModelsIn(dir), "mandarin").Installed {
			t.Fatal("model reappeared after failed restart sweep")
		}

		// Once lock clears, the next sweep removes the model cleanly.
		locked = false
		CleanupStaleASRTempDirs(dir)
		if _, err := os.Lstat(modelPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("modelPath still exists after lock cleared: %v", err)
		}
	})

	t.Run("failed standalone file unpin and sweep keep sidecar until unlocked", func(t *testing.T) {
		dir := t.TempDir()
		weightFile := filepath.Join(dir, "ggml-english.bin")
		if err := os.WriteFile(weightFile, bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes)), 0o600); err != nil {
			t.Fatal(err)
		}
		bin := executableFixture(t, asrWhisperCLI, `exit 0`)

		sess := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "english", WhisperBinPath: bin}, nil)
		_, unpin, err := sess.acquireBackend()
		if err != nil {
			t.Fatalf("acquireBackend: %v", err)
		}
		var once sync.Once
		release := func() { once.Do(unpin) }
		defer release()

		if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err != nil {
			t.Fatalf("DeleteASRModelIn: %v", err)
		}
		sidecar := weightFile + asrDeletePendingMarker

		locked := true
		origRemove := asrRemoveFn
		asrRemoveFn = func(p string) error {
			if locked && canonicalPath(p) == canonicalPath(weightFile) {
				return errors.New("simulated file lock")
			}
			return origRemove(p)
		}
		t.Cleanup(func() { asrRemoveFn = origRemove })

		release()
		if _, err := os.Lstat(sidecar); err != nil {
			t.Fatalf("sidecar was removed despite failed target deletion: %v", err)
		}
		if findModelSpec(t, BuiltinASRModelsIn(dir), "english").Installed {
			t.Fatal("whisper file model reappeared after failed unpin deletion")
		}

		// Clear in-memory map to simulate restart while still locked.
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(weightFile))
		asrDirMu.Unlock()

		CleanupStaleASRTempDirs(dir)
		if _, err := os.Lstat(sidecar); err != nil {
			t.Fatalf("sidecar was removed during failed restart sweep: %v", err)
		}
		if findModelSpec(t, BuiltinASRModelsIn(dir), "english").Installed {
			t.Fatal("whisper file model reappeared after failed restart sweep")
		}

		locked = false
		CleanupStaleASRTempDirs(dir)
		if _, err := os.Lstat(weightFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("weightFile still exists after lock cleared: %v", err)
		}
		if _, err := os.Lstat(sidecar); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sidecar still exists after lock cleared: %v", err)
		}
	})
}

func TestRound56SymlinkedModelDirAndSymlinkTombstoneSafety(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink fixture test")
	}

	t.Run("symlinked model directory writes sibling sidecar and never touches external target", func(t *testing.T) {
		externalRoot := t.TempDir()
		externalModel := modelFixture(t, externalRoot, "shared-mandarin", "tokens.txt", "model.int8.onnx")

		modelsDir := t.TempDir()
		linkPath := filepath.Join(modelsDir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30")
		if err := os.Symlink(externalModel, linkPath); err != nil {
			t.Fatal(err)
		}
		bin := executableFixture(t, asrSherpa, `printf '{"text":"ok"}\n' >&2`)

		sess := NewLiveASRSession(LiveASRConfig{ModelDir: modelsDir, ModelID: "mandarin", WhisperBinPath: bin}, nil)
		_, unpin, err := sess.acquireBackend()
		if err != nil {
			t.Fatalf("acquireBackend: %v", err)
		}
		var once sync.Once
		release := func() { once.Do(unpin) }
		defer release()

		if err := DeleteASRModelIn(ASRModelSpec{ID: "mandarin"}, modelsDir); err != nil {
			t.Fatalf("DeleteASRModelIn: %v", err)
		}

		// Tombstone must NOT be created inside externalModel; it must be a sibling sidecar.
		if _, err := os.Lstat(filepath.Join(externalModel, asrDeletePendingMarker)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("tombstone was written inside external symlink target: %v", err)
		}
		sidecar := linkPath + asrDeletePendingMarker
		if !isRegularFileLstat(sidecar) {
			t.Fatalf("expected regular sibling sidecar %q", sidecar)
		}
		if findModelSpec(t, BuiltinASRModelsIn(modelsDir), "mandarin").Installed {
			t.Fatal("symlinked model should report Installed=false while delete-pending")
		}

		// Simulate restart: clear in-memory pin & deferred maps and run sweep.
		asrDirMu.Lock()
		delete(asrPinnedDirs, canonicalPath(linkPath))
		delete(asrDeferredCleanup, canonicalPath(linkPath))
		asrDirMu.Unlock()

		CleanupStaleASRTempDirs(modelsDir)
		if _, err := os.Lstat(linkPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("symlink %q was not unlinked on sweep: %v", linkPath, err)
		}
		if _, err := os.Lstat(sidecar); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sidecar %q still exists after sweep: %v", sidecar, err)
		}
		// External target directory and its files MUST remain completely intact!
		if _, err := os.Stat(filepath.Join(externalModel, "model.int8.onnx")); err != nil {
			t.Fatalf("external symlink target was damaged: %v", err)
		}
	})

	t.Run("pre-existing symlink at tombstone path is never followed or truncated", func(t *testing.T) {
		victimDir := t.TempDir()
		victimFile := filepath.Join(victimDir, "precious.txt")
		const original = "do-not-truncate-me"
		if err := os.WriteFile(victimFile, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}

		modelsDir := t.TempDir()
		modelPath := modelFixture(t, modelsDir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30", "tokens.txt", "model.int8.onnx")
		maliciousMarker := filepath.Join(modelPath, asrDeletePendingMarker)
		if err := os.Symlink(victimFile, maliciousMarker); err != nil {
			t.Fatal(err)
		}

		asrDirMu.Lock()
		markDeferredCleanupLocked(modelPath)
		delete(asrDeferredCleanup, canonicalPath(modelPath))
		asrDirMu.Unlock()

		got, err := os.ReadFile(victimFile)
		if err != nil {
			t.Fatalf("read victimFile: %v", err)
		}
		equal(t, "victim file untouched", string(got), original)
	})
}

func TestRound56TombstoneDeferredDeleteSurvivesRestartAndRespectsPin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture test")
	}

	t.Run("directory model tombstone survives restart", func(t *testing.T) {
		dir := t.TempDir()
		modelPath := modelFixture(t, dir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30", "tokens.txt", "model.int8.onnx")
		bin := executableFixture(t, asrSherpa, `printf '{"text":"alive"}\n' >&2`)

		sess := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "mandarin", WhisperBinPath: bin}, nil)
		_, unpin, err := sess.acquireBackend()
		if err != nil {
			t.Fatalf("acquireBackend: %v", err)
		}
		var once sync.Once
		release := func() { once.Do(unpin) }
		defer release()

		// Delete while pinned: must write tombstone and defer disk removal.
		if err := DeleteASRModelIn(ASRModelSpec{ID: "mandarin"}, dir); err != nil {
			t.Fatalf("DeleteASRModelIn while pinned: %v", err)
		}
		tombstone := filepath.Join(modelPath, asrDeletePendingMarker)
		if _, err := os.Stat(tombstone); err != nil {
			t.Fatalf("expected tombstone %q to exist while pinned: %v", tombstone, err)
		}

		// Sweeping while still pinned MUST NOT remove the active model directory.
		CleanupStaleASRTempDirs(dir)
		if _, err := os.Stat(modelPath); err != nil {
			t.Fatalf("CleanupStaleASRTempDirs removed actively pinned model: %v", err)
		}
		if findModelSpec(t, BuiltinASRModelsIn(dir), "mandarin").Installed {
			t.Fatal("mandarin should report Installed=false while delete-pending")
		}

		// Simulate abrupt app exit before unpin runs: clear in-memory pin & deferred maps
		// without calling unpin, leaving the tombstoned directory on disk.
		asrDirMu.Lock()
		delete(asrPinnedDirs, filepath.Clean(modelPath))
		delete(asrDeferredCleanup, filepath.Clean(modelPath))
		asrDirMu.Unlock()

		// On next launch, listing models automatically sweeps the unpinned tombstone
		// so the deleted model does NOT resurrect.
		if findModelSpec(t, BuiltinASRModelsIn(dir), "mandarin").Installed {
			t.Fatal("tombstoned model resurrected after simulated restart")
		}
		if _, err := os.Stat(modelPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("tombstoned model dir still exists on disk after restart sweep: %v", err)
		}
	})

	t.Run("standalone whisper file tombstone survives restart", func(t *testing.T) {
		dir := t.TempDir()
		weightFile := filepath.Join(dir, "ggml-english.bin")
		if err := os.WriteFile(weightFile, bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes)), 0o600); err != nil {
			t.Fatal(err)
		}
		bin := executableFixture(t, asrWhisperCLI, `exit 0`)

		sess := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "english", WhisperBinPath: bin}, nil)
		_, unpin, err := sess.acquireBackend()
		if err != nil {
			t.Fatalf("acquireBackend: %v", err)
		}
		var once sync.Once
		release := func() { once.Do(unpin) }
		defer release()

		if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err != nil {
			t.Fatalf("DeleteASRModelIn(english): %v", err)
		}
		sidecar := weightFile + asrDeletePendingMarker
		if _, err := os.Stat(sidecar); err != nil {
			t.Fatalf("expected sidecar tombstone %q: %v", sidecar, err)
		}

		// Sweep while pinned leaves the weight file intact.
		CleanupStaleASRTempDirs(dir)
		if _, err := os.Stat(weightFile); err != nil {
			t.Fatalf("CleanupStaleASRTempDirs removed actively pinned whisper file: %v", err)
		}

		// Simulate abrupt exit (clear in-memory maps).
		asrDirMu.Lock()
		delete(asrPinnedDirs, filepath.Clean(weightFile))
		delete(asrDeferredCleanup, filepath.Clean(weightFile))
		asrDirMu.Unlock()

		// Initializing a new session sweeps the unpinned tombstone and weight file.
		_ = NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "english", WhisperBinPath: bin}, nil)
		if _, err := os.Stat(weightFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("tombstoned whisper weight file still exists after restart: %v", err)
		}
		if _, err := os.Stat(sidecar); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sidecar tombstone still exists after restart: %v", err)
		}
	})
}
