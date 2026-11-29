package subtitle

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func findModelSpec(t *testing.T, models []ASRModelSpec, id string) ASRModelSpec {
	t.Helper()
	for _, m := range models {
		if m.ID == id {
			return m
		}
	}
	t.Fatalf("model %q not found in catalog", id)
	return ASRModelSpec{}
}

// builtinModel returns the built-in catalog entry for id so tests never depend
// on the declaration order (APTV lists english before mandarin).
func builtinModel(t *testing.T, id string) asrModel {
	t.Helper()
	for _, m := range builtinASRModels {
		if m.id == id {
			return m
		}
	}
	t.Fatalf("builtin ASR model %q not found", id)
	return asrModel{}
}

func TestDeleteASRModelInstalledAndIdempotent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KANKAN_ASR_MODEL_DIR", dir)

	mandarinDir := modelFixture(t, dir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30", "tokens.txt", "model.int8.onnx")
	japaneseDir := modelFixture(t, dir, "japanese", "tokens.txt", "encoder.int8.onnx", "decoder.onnx", "joiner.int8.onnx")
	englishWeight := filepath.Join(dir, "ggml-english.bin")
	if err := os.WriteFile(englishWeight, bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes)), 0o600); err != nil {
		t.Fatal(err)
	}

	before := BuiltinASRModels()
	mandarin := findModelSpec(t, before, "mandarin")
	english := findModelSpec(t, before, "english")
	japanese := findModelSpec(t, before, "japanese")
	french := findModelSpec(t, before, "french")
	if !mandarin.Installed || !english.Installed || !japanese.Installed {
		t.Fatalf("expected installed fixtures, got mandarin=%v english=%v japanese=%v",
			mandarin.Installed, english.Installed, japanese.Installed)
	}
	if french.Installed {
		t.Fatalf("expected french uninstalled initially")
	}

	// Deleting a non-installed model is a safe no-op.
	if err := DeleteASRModel(french); err != nil {
		t.Fatalf("DeleteASRModel(uninstalled) = %v, want nil", err)
	}

	// Delete mandarin and verify only mandarin is removed.
	if err := DeleteASRModel(mandarin); err != nil {
		t.Fatalf("DeleteASRModel(mandarin) = %v", err)
	}
	if _, err := os.Stat(mandarinDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mandarin dir still exists after delete: %v", err)
	}
	afterMandarin := BuiltinASRModels()
	if findModelSpec(t, afterMandarin, "mandarin").Installed {
		t.Fatal("mandarin still reported as Installed after DeleteASRModel")
	}
	if !findModelSpec(t, afterMandarin, "english").Installed || !findModelSpec(t, afterMandarin, "japanese").Installed {
		t.Fatal("deleting mandarin affected unrelated installed models")
	}

	// Repeating deletion is idempotent.
	if err := DeleteASRModel(mandarin); err != nil {
		t.Fatalf("second DeleteASRModel(mandarin) = %v, want nil", err)
	}

	// Delete Whisper file model and short-ID directory model.
	if err := DeleteASRModel(english); err != nil {
		t.Fatalf("DeleteASRModel(english) = %v", err)
	}
	if _, err := os.Stat(englishWeight); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("english weight still exists after delete: %v", err)
	}
	if err := DeleteASRModel(japanese); err != nil {
		t.Fatalf("DeleteASRModel(japanese) = %v", err)
	}
	if _, err := os.Stat(japaneseDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("japanese dir still exists after delete: %v", err)
	}

	afterAll := BuiltinASRModels()
	if findModelSpec(t, afterAll, "english").Installed || findModelSpec(t, afterAll, "japanese").Installed {
		t.Fatal("expected english and japanese to report Installed=false after deletion")
	}

	// Deleting against a non-existent base model directory is also a clean no-op.
	missingBase := filepath.Join(t.TempDir(), "does-not-exist")
	if err := DeleteASRModelIn(ASRModelSpec{ID: "mandarin"}, missingBase); err != nil {
		t.Fatalf("DeleteASRModelIn(missing base) = %v, want nil", err)
	}
}

func TestDeleteASRModelVersionedActivePointer(t *testing.T) {
	dir := t.TempDir()
	baseName := "sherpa-onnx-streaming-zipformer-en-kroko-2025-08-06"
	v1Dir := modelFixture(t, dir, baseName+".v100", "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
	v2Dir := modelFixture(t, dir, baseName+".v200", "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
	origDir := modelFixture(t, dir, baseName, "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
	ptrPath := filepath.Join(dir, baseName+".active")
	if err := os.WriteFile(ptrPath, []byte(baseName+".v200\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	spec := findModelSpec(t, BuiltinASRModelsIn(dir), "english")
	if !spec.Installed || spec.LocalPath != v2Dir {
		t.Fatalf("expected active v2 installed, got installed=%v path=%q want=%q", spec.Installed, spec.LocalPath, v2Dir)
	}

	if err := DeleteASRModelIn(spec, dir); err != nil {
		t.Fatalf("DeleteASRModelIn(versioned english) = %v", err)
	}
	for _, p := range []string{ptrPath, v1Dir, v2Dir, origDir} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("path %q still exists after delete: %v", p, err)
		}
	}
	if findModelSpec(t, BuiltinASRModelsIn(dir), "english").Installed {
		t.Fatal("english still reported as Installed after deleting versioned directories")
	}
}

func TestDeleteASRModelValidationAndPathSafety(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "keep-me")
	if err := os.MkdirAll(sentinel, 0o700); err != nil {
		t.Fatal(err)
	}
	outsideSentinel := filepath.Join(t.TempDir(), "outside-keep")
	if err := os.MkdirAll(outsideSentinel, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, badID := range []string{"", "   ", ".", "..", "../keep-me", "mandarin/../english", `mandarin\foo`, "mandarin\x00", "unknown-custom"} {
		if err := DeleteASRModelIn(ASRModelSpec{ID: badID}, dir); err == nil {
			t.Errorf("DeleteASRModelIn(ID=%q) = nil, want error", badID)
		}
	}

	for _, badDir := range []string{string(filepath.Separator), "."} {
		if err := DeleteASRModelIn(ASRModelSpec{ID: "mandarin"}, badDir); err == nil {
			t.Errorf("DeleteASRModelIn(modelDir=%q) = nil, want error", badDir)
		}
	}

	// Spoofed LocalPath must be ignored and never deleted.
	if err := DeleteASRModelIn(ASRModelSpec{ID: "mandarin", LocalPath: outsideSentinel}, dir); err != nil {
		t.Fatalf("DeleteASRModelIn with spoofed LocalPath = %v", err)
	}
	if _, err := os.Stat(outsideSentinel); err != nil {
		t.Fatalf("spoofed LocalPath target was deleted: %v", err)
	}

	// Tampered .active file pointing to another directory must not delete that sibling.
	ptrPath := filepath.Join(dir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30.active")
	if err := os.WriteFile(ptrPath, []byte("keep-me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := DeleteASRModelIn(ASRModelSpec{ID: "mandarin"}, dir); err != nil {
		t.Fatalf("DeleteASRModelIn with tampered .active = %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("unrelated sibling directory was deleted via tampered .active: %v", err)
	}
}

func TestDeleteASRModelRespectsActiveSessionPinning(t *testing.T) {
	t.Run("sherpa directory deferred cleanup across overlapping sessions", func(t *testing.T) {
		dir := t.TempDir()
		modelPath := modelFixture(t, dir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30", "tokens.txt", "model.int8.onnx")
		bin := executableFixture(t, asrSherpa, `
for arg in "$@"; do
  case "$arg" in
    --tokens=*|--zipformer2-ctc-model=*) f="${arg#*=}"; [ -f "$f" ] || exit 11 ;;
  esac
done
printf '{"text":"still-alive"}\n' >&2
`)
		wav := filepath.Join(t.TempDir(), "chunk.wav")
		if err := writeASRWAV(wav, []byte{0, 0}); err != nil {
			t.Fatal(err)
		}

		s1 := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "mandarin", WhisperBinPath: bin}, nil)
		s2 := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "mandarin", WhisperBinPath: bin}, nil)
		b1, unpin1, err := s1.acquireBackend()
		if err != nil {
			t.Fatalf("s1 acquireBackend: %v", err)
		}
		var unpin1Once sync.Once
		release1 := func() { unpin1Once.Do(unpin1) }
		defer release1()
		b2, unpin2, err := s2.acquireBackend()
		if err != nil {
			t.Fatalf("s2 acquireBackend: %v", err)
		}
		var unpin2Once sync.Once
		release2 := func() { unpin2Once.Do(unpin2) }
		defer release2()

		spec := findModelSpec(t, BuiltinASRModelsIn(dir), "mandarin")
		if !spec.Installed {
			t.Fatal("mandarin should be installed before delete")
		}

		// Delete while both sessions have the model directory pinned.
		if err := DeleteASRModelIn(spec, dir); err != nil {
			t.Fatalf("DeleteASRModelIn while pinned = %v", err)
		}
		// Immediately reported as uninstalled and unavailable for new sessions.
		if findModelSpec(t, BuiltinASRModelsIn(dir), "mandarin").Installed {
			t.Fatal("mandarin should report Installed=false immediately after DeleteASRModelIn")
		}
		s3 := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "mandarin", WhisperBinPath: bin}, nil)
		if _, _, err := s3.acquireBackend(); !errors.Is(err, ErrASRBackendUnavailable) {
			t.Fatalf("new session acquireBackend after delete = %v, want ErrASRBackendUnavailable", err)
		}

		// Directory must remain intact for active sessions.
		if _, err := os.Stat(modelPath); err != nil {
			t.Fatalf("pinned model dir was removed prematurely: %v", err)
		}
		if got, err := b1.transcribe(t.Context(), wav); err != nil || got != "still-alive" {
			t.Fatalf("b1 transcribe while pinned = %q, %v", got, err)
		}

		// Releasing only the first session must keep files intact for the second.
		release1()
		if _, err := os.Stat(modelPath); err != nil {
			t.Fatalf("model dir removed while second session still pinned it: %v", err)
		}
		if got, err := b2.transcribe(t.Context(), wav); err != nil || got != "still-alive" {
			t.Fatalf("b2 transcribe after s1 release = %q, %v", got, err)
		}

		// Releasing the last session executes deferred cleanup.
		release2()
		if _, err := os.Stat(modelPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("model dir still exists after final unpin: %v", err)
		}
		asrDirMu.RLock()
		pinned := asrPinnedDirs[modelPath]
		deferred := asrDeferredCleanup[modelPath]
		asrDirMu.RUnlock()
		if pinned != 0 || deferred {
			t.Fatalf("lingering pin state after release: pinned=%d deferred=%v", pinned, deferred)
		}
	})

	t.Run("whisper model deferred cleanup on release", func(t *testing.T) {
		dir := t.TempDir()
		modelDir := modelFixture(t, dir, "english", "model.bin")
		bin := executableFixture(t, asrWhisperCLI, `
while [ "$#" -gt 0 ]; do
  case "$1" in
    -m) [ -f "$2" ] || exit 11; shift 2 ;;
    -of) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
printf 'whisper-alive\n' > "$out.txt"
`)
		wav := filepath.Join(t.TempDir(), "chunk.wav")
		if err := writeASRWAV(wav, []byte{0, 0}); err != nil {
			t.Fatal(err)
		}

		sess := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "english", WhisperBinPath: bin}, nil)
		b, unpin, err := sess.acquireBackend()
		if err != nil {
			t.Fatalf("acquireBackend: %v", err)
		}
		var unpinOnce sync.Once
		release := func() { unpinOnce.Do(unpin) }
		defer release()

		if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err != nil {
			t.Fatalf("DeleteASRModelIn(whisper english) = %v", err)
		}
		if findModelSpec(t, BuiltinASRModelsIn(dir), "english").Installed {
			t.Fatal("english whisper model should report Installed=false immediately after delete")
		}
		if got, err := b.transcribe(t.Context(), wav); err != nil || got != "whisper-alive" {
			t.Fatalf("whisper transcribe while pinned = %q, %v", got, err)
		}

		release()
		if _, err := os.Stat(modelDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("whisper model dir still exists after unpin: %v", err)
		}
	})

	t.Run("versioned active pointer deferred cleanup on release", func(t *testing.T) {
		dir := t.TempDir()
		baseName := "sherpa-onnx-streaming-zipformer-en-kroko-2025-08-06"
		v1Dir := modelFixture(t, dir, baseName+".v1", "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
		v2Dir := modelFixture(t, dir, baseName+".v2", "tokens.txt", "encoder.onnx", "decoder.onnx", "joiner.onnx")
		ptrPath := filepath.Join(dir, baseName+".active")
		if err := os.WriteFile(ptrPath, []byte(baseName+".v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		bin := executableFixture(t, asrSherpa, `
for arg in "$@"; do
  case "$arg" in
    --tokens=*|--encoder=*|--decoder=*|--joiner=*) f="${arg#*=}"; [ -f "$f" ] || exit 11 ;;
  esac
done
printf '{"text":"v2-alive"}\n' >&2
`)
		wav := filepath.Join(t.TempDir(), "chunk.wav")
		if err := writeASRWAV(wav, []byte{0, 0}); err != nil {
			t.Fatal(err)
		}

		sess := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "english", WhisperBinPath: bin}, nil)
		b, unpin, err := sess.acquireBackend()
		if err != nil {
			t.Fatalf("acquireBackend: %v", err)
		}
		var unpinOnce sync.Once
		release := func() { unpinOnce.Do(unpin) }
		defer release()

		if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err != nil {
			t.Fatalf("DeleteASRModelIn: %v", err)
		}
		// Unpinned v1 and .active pointer removed immediately; pinned v2 stays alive.
		if _, err := os.Stat(ptrPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf(".active pointer still exists: %v", err)
		}
		if _, err := os.Stat(v1Dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unpinned v1Dir still exists: %v", err)
		}
		if _, err := os.Stat(v2Dir); err != nil {
			t.Fatalf("pinned v2Dir removed prematurely: %v", err)
		}
		if findModelSpec(t, BuiltinASRModelsIn(dir), "english").Installed {
			t.Fatal("english should report Installed=false after delete")
		}
		if got, err := b.transcribe(t.Context(), wav); err != nil || got != "v2-alive" {
			t.Fatalf("v2 transcribe while pinned = %q, %v", got, err)
		}

		release()
		if _, err := os.Stat(v2Dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("pinned v2Dir still exists after release: %v", err)
		}
	})

	t.Run("explicit file path inside model dir defers parent directory removal until release", func(t *testing.T) {
		dir := t.TempDir()
		modelDir := modelFixture(t, dir, "english", "model.bin")
		weightFile := filepath.Join(modelDir, "model.bin")
		bin := executableFixture(t, asrWhisperCLI, `
while [ "$#" -gt 0 ]; do
  case "$1" in
    -m) [ -f "$2" ] || exit 11; shift 2 ;;
    -of) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
printf 'explicit-pin-alive\n' > "$out.txt"
`)
		wav := filepath.Join(t.TempDir(), "chunk.wav")
		if err := writeASRWAV(wav, []byte{0, 0}); err != nil {
			t.Fatal(err)
		}

		// Acquire backend using the explicit file path inside <model-dir>/english.
		sess := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: weightFile, WhisperBinPath: bin}, nil)
		b, unpin, err := sess.acquireBackend()
		if err != nil {
			t.Fatalf("acquireBackend(explicit file path): %v", err)
		}
		var unpinOnce sync.Once
		release := func() { unpinOnce.Do(unpin) }
		defer release()

		// Deleting the English model must defer cleanup while the child file is pinned.
		if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err != nil {
			t.Fatalf("DeleteASRModelIn(english): %v", err)
		}
		if _, err := os.Stat(weightFile); err != nil {
			t.Fatalf("pinned weight file %q was removed prematurely: %v", weightFile, err)
		}
		if findModelSpec(t, BuiltinASRModelsIn(dir), "english").Installed {
			t.Fatal("english should report Installed=false immediately after DeleteASRModelIn")
		}
		sessNew := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: weightFile, WhisperBinPath: bin}, nil)
		if _, _, err := sessNew.acquireBackend(); !errors.Is(err, ErrASRBackendUnavailable) {
			t.Fatalf("new session acquireBackend after delete = %v, want ErrASRBackendUnavailable", err)
		}
		if got, err := b.transcribe(t.Context(), wav); err != nil || got != "explicit-pin-alive" {
			t.Fatalf("transcribe while explicit file pinned = %q, %v", got, err)
		}

		// Releasing the explicit file pin must immediately remove both the file and its parent directory.
		release()
		if _, err := os.Stat(weightFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("weight file %q still exists after release: %v", weightFile, err)
		}
		if _, err := os.Stat(modelDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("model dir %q still exists after release: %v", modelDir, err)
		}
		asrDirMu.RLock()
		pinnedFile := asrPinnedDirs[weightFile]
		deferredDir := asrDeferredCleanup[modelDir]
		asrDirMu.RUnlock()
		if pinnedFile != 0 || deferredDir {
			t.Fatalf("lingering pin state after release: pinnedFile=%d deferredDir=%v", pinnedFile, deferredDir)
		}
	})
}

func TestDeleteASRModelConcurrentPinAndDelete(t *testing.T) {
	dir := t.TempDir()
	modelPath := modelFixture(t, dir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30", "tokens.txt", "model.int8.onnx")
	bin := executableFixture(t, asrSherpa, `printf '{"text":"ok"}\n' >&2`)

	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sess := NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "mandarin", WhisperBinPath: bin}, nil)
			if _, unpin, err := sess.acquireBackend(); err == nil {
				_ = BuiltinASRModelsIn(dir)
				unpin()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := DeleteASRModelIn(ASRModelSpec{ID: "mandarin"}, dir); err != nil {
			t.Errorf("concurrent DeleteASRModelIn: %v", err)
		}
	}()
	wg.Wait()

	if _, err := os.Stat(modelPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("modelPath still exists after concurrent pin+delete settled: %v", err)
	}
	if findModelSpec(t, BuiltinASRModelsIn(dir), "mandarin").Installed {
		t.Fatal("mandarin still reported installed after concurrent delete settled")
	}
}
