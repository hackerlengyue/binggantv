package subtitle

// Round58 Codex sign-off regressions.
//
// Covered defects:
//   1. P0  A sweep must atomically vacate a tombstoned model directory before
//          deleting it, so a concurrent reinstall at the live path survives.
//   2. P0  Windows helpers are started inside a kill-on-close Job Object and
//          the guard is exercised through the shared start/run helpers.
//   3. P1  The real punctuation archive (model.int8.onnx + tokens.json, no
//          sidecar vocabulary) validates and installs.
//   4. P1  sherpa-onnx-offline-punctuation is invoked with
//          --ct-transformer=<model> plus the text as its positional argument.
//   5. P1  Translator.Close keeps the cached custom-proxy client reusable.
//   6. P2  Legacy flat punctuation files in the ASR root are deleted without
//          touching sibling models or flat ASR models.
//   7. P2  A punctuation-only final still finalizes the partial and resets the
//          stabilizer.
//   8. P2  The helper-output guard rejects word/symbol edits but accepts real
//          punctuation restoration.
//   9. P2  A flat ASR model (tokens.txt plus ASR weights) is never detected or
//          deleted as a punctuation install, while a sidecar-free flat
//          punctuation model is detected and cleanly removed.
//  10. P2  The helper-output guard preserves decimal points and thousands
//          separators inside numeric tokens ("3.14" is not "314").

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func round58CodexTarBz2(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	if _, err := exec.LookPath("bzip2"); err != nil {
		t.Skip("bzip2 CLI unavailable to build test archive")
	}
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	for name, data := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	bzCmd := exec.Command("bzip2", "-c")
	bzCmd.Stdin = &tarBuf
	compressed, err := bzCmd.Output()
	if err != nil || len(compressed) == 0 {
		t.Fatalf("bzip2 test archive failed: %v", err)
	}
	return compressed
}

func round58CodexServe(t *testing.T, payload []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRound58CodexFixesSweepVacatesBeforeRemoval(t *testing.T) {
	base := t.TempDir()
	model := builtinModel(t, "mandarin")
	modelName := model.directory
	liveDir := modelFixture(t, base, modelName, "tokens.txt", "model.int8.onnx")
	if err := writeTombstoneFile(filepath.Join(liveDir, asrDeletePendingMarker)); err != nil {
		t.Fatal(err)
	}
	asrDirMu.Lock()
	delete(asrDeferredCleanup, canonicalPath(liveDir))
	asrDirMu.Unlock()

	origRemoveAll := asrRemoveAllFn
	t.Cleanup(func() { asrRemoveAllFn = origRemoveAll })

	var reaped []string
	reinstalled := false
	asrRemoveAllFn = func(path string) error {
		if strings.Contains(filepath.Base(path), asrReapPrefix) {
			reaped = append(reaped, path)
			if !reinstalled {
				reinstalled = true
				// A download reinstalls the model at the exact live path after
				// the sweep vacated it but before the background removal runs.
				modelFixture(t, base, modelName, "tokens.txt", "model.int8.onnx")
			}
		}
		return origRemoveAll(path)
	}

	CleanupStaleASRTempDirs(base)
	asrRemoveAllFn = origRemoveAll

	if !reinstalled || len(reaped) == 0 {
		t.Fatalf("sweep did not reap a vacated directory: reaped=%v reinstalled=%v", reaped, reinstalled)
	}
	if canonicalPath(reaped[0]) == canonicalPath(liveDir) {
		t.Fatalf("sweep removed the live path %q instead of a private reap path", liveDir)
	}
	if _, err := os.Stat(filepath.Join(liveDir, "model.int8.onnx")); err != nil {
		t.Fatalf("freshly reinstalled model was deleted by the sweep: %v", err)
	}
	if !findModelSpec(t, BuiltinASRModelsIn(base), model.id).Installed {
		t.Fatal("freshly reinstalled model is not reported as installed")
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), asrReapPrefix) {
			t.Fatalf("sweep left reap directory %q behind", entry.Name())
		}
	}
}

func TestRound58CodexFixesPunctuationArchiveWithoutVocab(t *testing.T) {
	weight := bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes))
	tokens := []byte(`{"model_type":"bpe","vocab":{}}`)

	archive := round58CodexTarBz2(t, map[string][]byte{
		"model.int8.onnx": weight,
		"tokens.json":     tokens,
	})
	srv := round58CodexServe(t, archive)

	dir := t.TempDir()
	t.Setenv("KANKAN_ASR_MODEL_DIR", dir)
	spec := ASRModelSpec{
		ID:          punctuationModelID,
		Name:        punctuationModelName,
		DownloadURL: srv.URL + "/" + punctuationModelDirectory + ".tar.bz2",
	}
	if _, err := DownloadASRModel(t.Context(), srv.Client(), spec, dir); err != nil {
		t.Fatalf("DownloadASRModel(flat punctuation archive): %v", err)
	}
	installedDir := filepath.Join(dir, punctuationModelDirectory)
	for _, name := range []string{"model.int8.onnx", "tokens.json"} {
		if _, err := os.Stat(filepath.Join(installedDir, name)); err != nil {
			t.Fatalf("expected %s under %s: %v", name, installedDir, err)
		}
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s must not be installed flat in the ASR root", name)
		}
	}
	if !NewPunctuationRestorer(dir, "").ModelInstalled() {
		t.Fatal("vocab-less punctuation model must be reported as installed")
	}
	if got := PunctuationModelSpec(); !got.Installed || filepath.Base(got.LocalPath) != punctuationModelDirectory {
		t.Fatalf("PunctuationModelSpec = %+v, want installed canonical directory", got)
	}

	// Staged validation: the ONNX weights are required even though the sidecar
	// vocabulary is not.
	vocabless := t.TempDir()
	modelFixture(t, vocabless, punctuationModelDirectory, "model.int8.onnx", "tokens.json")
	if _, modelPath, vocabPath, ok := punctuationFilesIn(filepath.Join(vocabless, punctuationModelDirectory)); !ok {
		t.Fatal("model.int8.onnx + tokens.json must validate")
	} else if filepath.Base(modelPath) != "model.int8.onnx" || filepath.Base(vocabPath) != "tokens.json" {
		t.Fatalf("punctuationFilesIn = model %q vocab %q, want model.int8.onnx + tokens.json", modelPath, vocabPath)
	}
	noSidecar := t.TempDir()
	modelFixture(t, noSidecar, punctuationModelDirectory, "model.int8.onnx")
	if _, _, vocabPath, ok := punctuationFilesIn(filepath.Join(noSidecar, punctuationModelDirectory)); !ok {
		t.Fatal("model.int8.onnx without any sidecar vocabulary must validate")
	} else if vocabPath != "" {
		t.Fatalf("vocab path = %q, want empty for a sidecar-free model", vocabPath)
	}
	noModel := t.TempDir()
	modelFixture(t, noModel, punctuationModelDirectory, "tokens.json")
	if _, _, _, ok := punctuationFilesIn(filepath.Join(noModel, punctuationModelDirectory)); ok {
		t.Fatal("tokens.json without ONNX weights must not validate")
	}

	badArchive := round58CodexTarBz2(t, map[string][]byte{"tokens.json": tokens})
	badSrv := round58CodexServe(t, badArchive)
	badDir := t.TempDir()
	_, err := DownloadASRModel(t.Context(), badSrv.Client(), ASRModelSpec{
		ID:          punctuationModelID,
		Name:        punctuationModelName,
		DownloadURL: badSrv.URL + "/" + punctuationModelDirectory + ".tar.bz2",
	}, badDir)
	if err == nil || !strings.Contains(err.Error(), "缺少必要文件") {
		t.Fatalf("vocabulary-only archive = %v, want staged validation failure", err)
	}
	if _, statErr := os.Lstat(filepath.Join(badDir, punctuationModelDirectory)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("invalid punctuation archive was published: %v", statErr)
	}

	// A release tarball may wrap everything in a differently named top-level
	// directory; it is normalized to the canonical directory on install.
	wrappedArchive := round58CodexTarBz2(t, map[string][]byte{
		"sherpa-punct-wrapper/model.int8.onnx": weight,
		"sherpa-punct-wrapper/tokens.json":     tokens,
	})
	wrappedSrv := round58CodexServe(t, wrappedArchive)
	wrappedDir := t.TempDir()
	t.Setenv("KANKAN_ASR_MODEL_DIR", wrappedDir)
	if _, err := DownloadASRModel(t.Context(), wrappedSrv.Client(), ASRModelSpec{
		ID:          punctuationModelID,
		Name:        punctuationModelName,
		DownloadURL: wrappedSrv.URL + "/" + punctuationModelDirectory + ".tar.bz2",
	}, wrappedDir); err != nil {
		t.Fatalf("DownloadASRModel(wrapped punctuation archive): %v", err)
	}
	if _, err := os.Stat(filepath.Join(wrappedDir, punctuationModelDirectory, "model.int8.onnx")); err != nil {
		t.Fatalf("wrapped archive was not normalized into the canonical directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wrappedDir, punctuationModelDirectory, "sherpa-punct-wrapper")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrapper directory was kept instead of normalized: %v", err)
	}
}

func TestRound58CodexFixesPunctuationCLIStockInvocation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture test")
	}

	modelDir := t.TempDir()
	modelFixture(t, modelDir, punctuationModelDirectory, "model.int8.onnx", "tokens.json")
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	t.Setenv("KANKAN_TEST_PUNCT_ARGS", argsFile)
	cli := executableFixture(t, "sherpa-onnx-offline-punctuation", `
[ "$#" -eq 2 ] || { echo "expected 2 arguments, got $#" >&2; exit 40; }
printf '%s\n' "$#" "$1" "$2" > "$KANKAN_TEST_PUNCT_ARGS"
case "$1" in
  --ct-transformer=*) ;;
  *) echo "unexpected argument: $1" >&2; exit 41 ;;
esac
[ -f "${1#--ct-transformer=}" ] || { echo "missing model: ${1#--ct-transformer=}" >&2; exit 42; }
printf '你好，世界。\n'
`)
	restorer := NewPunctuationRestorer(modelDir, cli)
	equal(t, "Restore", restorer.Restore(t.Context(), "你好世界", true), "你好，世界。")

	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("helper argument capture: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("captured %d argument lines, want 3: %q", len(lines), data)
	}
	equal(t, "argument count", lines[0], "2")
	wantModel := filepath.Join(modelDir, punctuationModelDirectory, "model.int8.onnx")
	equal(t, "model option", lines[1], "--ct-transformer="+wantModel)
	equal(t, "positional text", lines[2], "你好世界")

	// Text starting with "-" would be parsed as an unknown option, so the
	// helper must not be spawned for it.
	dashArgs := filepath.Join(t.TempDir(), "dash-args.txt")
	t.Setenv("KANKAN_TEST_PUNCT_ARGS", dashArgs)
	equal(t, "leading dash falls back", restorer.Restore(t.Context(), "-hello world", true), "-hello world.")
	if _, err := os.Lstat(dashArgs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("helper was invoked for a leading-dash caption: %v", err)
	}
}

func TestRound58CodexFixesTranslatorCloseKeepsCustomProxy(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxied.Add(1)
		fmt.Fprint(w, `{"result":"译文"}`)
	}))
	t.Cleanup(proxy.Close)

	tr := NewTranslator(TranslatorConfig{
		Provider:         ProviderMTranServer,
		EndpointOverride: "http://subtitle-provider.test/translate",
		UseCustomProxy:   true,
		CustomProxyType:  "HTTP",
		CustomProxyAddr:  proxy.URL,
	})
	t.Cleanup(tr.Close)

	if _, err := tr.Translate(t.Context(), "first line", nil, MediaContext{}); err != nil {
		t.Fatalf("Translate before Close: %v", err)
	}
	tr.mu.Lock()
	client := tr.customProxyClient
	tr.mu.Unlock()
	if client == nil {
		t.Fatal("custom proxy client was not cached")
	}

	tr.Close()

	tr.mu.Lock()
	afterClose := tr.customProxyClient
	tr.mu.Unlock()
	if afterClose != client {
		t.Fatalf("Close dropped the cached custom proxy client (%p vs %p)", afterClose, client)
	}
	// "second line" is uncached, so it exercises the proxy path after Close.
	if _, err := tr.Translate(t.Context(), "second line", nil, MediaContext{}); err != nil {
		t.Fatalf("Translate after Close with a custom proxy: %v", err)
	}
	if proxied.Load() != 2 {
		t.Fatalf("proxy saw %d requests, want 2", proxied.Load())
	}
}

func TestRound58CodexFixesDeleteLegacyRootPunctuation(t *testing.T) {
	base := t.TempDir()
	sibling := modelFixture(t, base, "japanese", "tokens.txt", "model.onnx")
	weight := bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes))
	for _, name := range []string{"model.int8.onnx", "tokens.json"} {
		if err := os.WriteFile(filepath.Join(base, name), weight, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(base, "model.int8.onnx"+asrDeletePendingMarker)
	if err := os.WriteFile(marker, []byte("pending\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(base, "notes.txt")
	if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := DeletePunctuationModelIn(base); err != nil {
		t.Fatalf("DeletePunctuationModelIn with legacy root files: %v", err)
	}
	for _, path := range []string{
		filepath.Join(base, "model.int8.onnx"),
		filepath.Join(base, "tokens.json"),
		marker,
	} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s still exists after delete", path)
		}
	}
	if _, err := os.Stat(filepath.Join(sibling, "tokens.txt")); err != nil {
		t.Fatalf("sibling ASR model was damaged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "japanese", "model.onnx")); err != nil {
		t.Fatalf("sibling ASR weights were damaged: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated root file was deleted: %v", err)
	}
	if _, err := os.Stat(base); err != nil {
		t.Fatalf("ASR root must be preserved: %v", err)
	}

	// A flat ASR model that uses tokens.txt is not a punctuation install and
	// must survive punctuation deletion.
	asrRoot := t.TempDir()
	modelFixture(t, asrRoot, "", "tokens.txt", "model.int8.onnx")
	if err := DeletePunctuationModelIn(asrRoot); err != nil {
		t.Fatalf("DeletePunctuationModelIn(flat ASR root): %v", err)
	}
	for _, name := range []string{"tokens.txt", "model.int8.onnx"} {
		if _, err := os.Stat(filepath.Join(asrRoot, name)); err != nil {
			t.Fatalf("flat ASR model file %s was deleted: %v", name, err)
		}
	}
}

func TestRound58CodexFixesPunctuationOnlyFinalClosesPartial(t *testing.T) {
	var got []LiveSubtitleLine
	sess := NewLiveASRSession(LiveASRConfig{
		ModelDir:          t.TempDir(),
		DisplayMode:       DisplayModeSmooth,
		EnablePunctuation: true,
	}, func(line LiveSubtitleLine) { got = append(got, line) })
	if sess.stabilizer == nil {
		t.Fatal("smooth mode should construct a stabilizer")
	}
	now := time.Unix(1_700_000_000, 0)
	sess.stabilizer.nowFn = func() time.Time { return now }

	if err := sess.FeedCaption(t.Context(), "hello", false); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("partial emitted %d lines, want 1", len(got))
	}
	partialID := got[0].ID

	now = now.Add(50 * time.Millisecond)
	if err := sess.FeedCaption(t.Context(), "，", true); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("punctuation-only final was dropped: %+v", got)
	}
	final := got[1]
	if !final.Final {
		t.Fatalf("punctuation-only final lost its Final flag: %+v", final)
	}
	equal(t, "final keeps the recognized text", final.Original, "，")
	equal(t, "final reuses the partial ID", final.ID, partialID)

	// The final must have reset the smooth window and closed the partial: a
	// partial arriving inside the window is emitted immediately under a new ID.
	now = now.Add(50 * time.Millisecond)
	if err := sess.FeedCaption(t.Context(), "world", false); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("partial after punctuation-only final was throttled: %+v", got)
	}
	if got[2].ID == partialID {
		t.Fatalf("next partial reopened the finalized ID %d", partialID)
	}
}

func TestRound58CodexFixesCaptionContentGuard(t *testing.T) {
	cases := []struct {
		name      string
		candidate string
		original  string
		want      bool
	}{
		{"cjk punctuation inserted", "你好，世界。", "你好世界", true},
		{"english punctuation inserted", "Hello, world!", "hello world", true},
		{"already punctuated", "你好世界。", "你好世界", true},
		{"question mark inserted", "are you ready?", "are you ready", true},
		{"word split", "a part", "apart", false},
		{"word joined", "apart", "a part", false},
		{"percent dropped", "50", "50%", false},
		{"percent added", "50%", "50", false},
		{"currency dropped", "100", "$100", false},
		{"hyphen dropped", "coop", "co-op", false},
		{"slash dropped", "202401", "2024/01", false},
		{"word dropped", "世界", "你好世界", false},
		{"empty candidate", "   ", "hello", false},
		{"empty original", "hello", "   ", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			equal(t, "sameCaptionContent", sameCaptionContent(tc.candidate, tc.original), tc.want)
		})
	}

	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture test")
	}
	modelDir := t.TempDir()
	modelFixture(t, modelDir, punctuationModelDirectory, "model.int8.onnx", "tokens.json")
	split := NewPunctuationRestorer(modelDir, executableFixture(t, "sherpa-onnx-offline-punctuation", `printf 'apart\n'`))
	equal(t, "word split rejected end to end", split.Restore(t.Context(), "a part", true), "A part.")
	percent := NewPunctuationRestorer(modelDir, executableFixture(t, "sherpa-onnx-offline-punctuation", `printf '50\n'`))
	equal(t, "dropped percent rejected end to end", percent.Restore(t.Context(), "50%", true), "50%.")
}

func TestRound58CodexFixesFlatASRIsNotPunctuation(t *testing.T) {
	base := t.TempDir()
	t.Setenv("KANKAN_ASR_MODEL_DIR", base)
	modelFixture(t, base, "", "model.int8.onnx", "tokens.txt")

	if NewPunctuationRestorer(base, "").ModelInstalled() {
		t.Fatal("flat ASR model (tokens.txt + model.int8.onnx) was detected as punctuation")
	}
	if _, _, _, ok := punctuationFilesIn(base); ok {
		t.Fatal("punctuationFilesIn classified a flat ASR model as punctuation")
	}
	if PunctuationModelSpec().Installed {
		t.Fatal("PunctuationModelSpec reported a flat ASR model as installed")
	}
	if PunctuationModelSpec().LocalPath != "" {
		t.Fatalf("PunctuationModelSpec.LocalPath = %q, want empty", PunctuationModelSpec().LocalPath)
	}

	// A transducer ASR layout is rejected for the same reason, even without its
	// token table.
	transducer := t.TempDir()
	modelFixture(t, transducer, "", "model.int8.onnx", "encoder.int8.onnx", "decoder.int8.onnx", "joiner.int8.onnx")
	if NewPunctuationRestorer(transducer, "").ModelInstalled() {
		t.Fatal("transducer ASR layout was detected as punctuation")
	}

	// A Whisper-style flat layout is rejected as well.
	whisper := t.TempDir()
	modelFixture(t, whisper, "", "model.bin", "tokens.txt")
	if NewPunctuationRestorer(whisper, "").ModelInstalled() {
		t.Fatal("Whisper ASR layout was detected as punctuation")
	}

	// A directory whose name matches a built-in ASR spec is never punctuation,
	// even when it only holds CT-transformer-looking files.
	named := filepath.Join(t.TempDir(), builtinASRModels[0].id)
	modelFixture(t, named, "", "model.int8.onnx", "tokens.json")
	if NewPunctuationRestorer(named, "").ModelInstalled() {
		t.Fatal("built-in ASR model directory was detected as punctuation")
	}

	// Punctuation deletion must leave the flat ASR model untouched.
	if err := DeletePunctuationModelIn(base); err != nil {
		t.Fatalf("DeletePunctuationModelIn(flat ASR): %v", err)
	}
	for _, name := range []string{"model.int8.onnx", "tokens.txt"} {
		if _, err := os.Stat(filepath.Join(base, name)); err != nil {
			t.Fatalf("flat ASR file %s was deleted: %v", name, err)
		}
	}
}

func TestRound58CodexFixesFlatPunctuationDelete(t *testing.T) {
	base := t.TempDir()
	t.Setenv("KANKAN_ASR_MODEL_DIR", base)
	sibling := modelFixture(t, base, "japanese", "tokens.txt", "model.onnx")
	modelFixture(t, base, "", "model.int8.onnx")

	restorer := NewPunctuationRestorer(base, "")
	if !restorer.ModelInstalled() {
		t.Fatal("sidecar-free flat punctuation model was not detected as installed")
	}
	if !PunctuationModelSpec().Installed {
		t.Fatal("PunctuationModelSpec did not report the sidecar-free flat model")
	}

	if err := DeletePunctuationModelIn(base); err != nil {
		t.Fatalf("DeletePunctuationModelIn: %v", err)
	}
	if restorer.ModelInstalled() {
		t.Fatal("flat punctuation model is still reported as installed after delete")
	}
	if _, err := os.Lstat(filepath.Join(base, "model.int8.onnx")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("flat model.int8.onnx survived deletion: %v", err)
	}
	if _, err := os.Stat(base); err != nil {
		t.Fatalf("ASR root must be preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sibling, "model.onnx")); err != nil {
		t.Fatalf("sibling ASR model was damaged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sibling, "tokens.txt")); err != nil {
		t.Fatalf("sibling ASR token table was damaged: %v", err)
	}

	// The delete stays idempotent once the flat weight is gone.
	if err := DeletePunctuationModelIn(base); err != nil {
		t.Fatalf("second delete should be idempotent: %v", err)
	}
}

func TestRound58CodexFixesNumericCaptionContent(t *testing.T) {
	cases := []struct {
		name      string
		candidate string
		original  string
		want      bool
	}{
		{"decimal point dropped", "Paid 314 dollars.", "paid 3.14 dollars", false},
		{"decimal point kept", "Paid 3.14 dollars.", "paid 3.14 dollars", true},
		{"thousands comma dropped", "Paid 1000 dollars.", "paid 1,000 dollars", false},
		{"thousands comma kept", "Paid 1,000 dollars.", "paid 1,000 dollars", true},
		{"sentence comma still ignored", "Hello, world!", "hello world", true},
		{"sentence period still ignored", "Version 3.", "version 3", true},
		{"spaced separators are not numeric", "Pi is 3 . 14", "pi is 3.14", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			equal(t, "sameCaptionContent", sameCaptionContent(tc.candidate, tc.original), tc.want)
		})
	}

	if key, ok := captionContentKey("Paid 3.14 dollars."); !ok || key != "paid 3.14 dollars" {
		t.Fatalf("captionContentKey(decimal) = %q, %v; want the decimal point preserved", key, ok)
	}
	if key, ok := captionContentKey("Paid 1,000 dollars."); !ok || key != "paid 1,000 dollars" {
		t.Fatalf("captionContentKey(thousands) = %q, %v; want the separator preserved", key, ok)
	}

	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture test")
	}
	modelDir := t.TempDir()
	modelFixture(t, modelDir, punctuationModelDirectory, "model.int8.onnx", "tokens.json")
	dropped := NewPunctuationRestorer(modelDir, executableFixture(t, "sherpa-onnx-offline-punctuation", `printf 'Paid 314 dollars.\n'`))
	equal(t, "dropped decimal rejected end to end", dropped.Restore(t.Context(), "paid 3.14 dollars", true), "Paid 3.14 dollars.")
	kept := NewPunctuationRestorer(modelDir, executableFixture(t, "sherpa-onnx-offline-punctuation", `printf 'Paid 3.14 dollars!\n'`))
	equal(t, "kept decimal accepted end to end", kept.Restore(t.Context(), "paid 3.14 dollars", true), "Paid 3.14 dollars!")
}

func TestRound58CodexFixesSubprocessGuardWiring(t *testing.T) {
	if _, err := startSubprocess(nil); err == nil {
		t.Fatal("startSubprocess(nil) = nil error")
	}
	if err := runSubprocess(nil); err == nil {
		t.Fatal("runSubprocess(nil) = nil error")
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture test")
	}

	script := executableFixture(t, "helper", "printf 'guard-ok\\n'")
	var out bytes.Buffer
	cmd := exec.Command(script)
	cmd.Stdout = &out
	if err := runSubprocess(cmd); err != nil {
		t.Fatalf("runSubprocess: %v", err)
	}
	equal(t, "runSubprocess output", strings.TrimSpace(out.String()), "guard-ok")

	var out2 bytes.Buffer
	cmd2 := exec.Command(script)
	cmd2.Stdout = &out2
	release, err := startSubprocess(cmd2)
	if err != nil {
		t.Fatalf("startSubprocess: %v", err)
	}
	if err := cmd2.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	release()
	release() // releasing twice must stay safe
	equal(t, "startSubprocess output", strings.TrimSpace(out2.String()), "guard-ok")
}
