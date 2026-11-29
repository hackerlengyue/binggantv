package subtitle

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Round58 audit fixes: hot-path caching, cleanup lock discipline, Windows
// process-tree cancellation, bounded helper output, and cache eviction.

// referenceCueAt is the original linear CueAt; the optimized implementation
// must return identical results.
func referenceCueAt(cues []Cue, pos time.Duration) *Cue {
	var active *Cue
	for i := range cues {
		cue := &cues[i]
		if cue.Start <= pos && pos < cue.End && (active == nil || cue.Start > active.Start) {
			active = cue
		}
	}
	return active
}

func checkCueAtParity(t *testing.T, name string, cues []Cue, positions []time.Duration) {
	t.Helper()
	for _, pos := range positions {
		want := referenceCueAt(cues, pos)
		got := CueAt(cues, pos)
		if got != want {
			t.Fatalf("%s: CueAt(%v) = %+v, want %+v (cues=%d)", name, pos, got, want, len(cues))
		}
	}
}

func TestRound58AuditCueAtParityOverlappingEqualAndBoundary(t *testing.T) {
	sorted := []Cue{
		{Start: time.Second, End: 5 * time.Second, Text: "A"},
		{Start: 2 * time.Second, End: 4 * time.Second, Text: "B"},
		{Start: 2 * time.Second, End: 3 * time.Second, Text: "C"},
		{Start: 3 * time.Second, End: 6 * time.Second, Text: "D"},
	}
	var positions []time.Duration
	for pos := time.Duration(-500) * time.Millisecond; pos <= 7*time.Second; pos += 100 * time.Millisecond {
		positions = append(positions, pos)
	}
	checkCueAtParity(t, "sorted overlapping", sorted, positions)

	// Equal starts favor the first cue in slice order, including inside the
	// overlapping window where only a later equal-start cue is still active.
	equalStart := []Cue{
		{Start: 2 * time.Second, End: 2500 * time.Millisecond, Text: "first"},
		{Start: 2 * time.Second, End: 3 * time.Second, Text: "second"},
		{Start: 2 * time.Second, End: 4 * time.Second, Text: "third"},
	}
	for pos := time.Duration(0); pos <= 6*time.Second; pos += 50 * time.Millisecond {
		checkCueAtParity(t, "equal start", equalStart, []time.Duration{pos})
	}
	if cue := CueAt(equalStart, 2200*time.Millisecond); cue == nil || cue.Text != "first" {
		t.Fatalf("equal-start tie = %+v, want the first cue", cue)
	}
	if cue := CueAt(equalStart, 3500*time.Millisecond); cue == nil || cue.Text != "third" {
		t.Fatalf("equal-start active fallback = %+v, want third", cue)
	}

	// A later-start inactive cue must not hide an earlier active overlap, and
	// gaps between cues return nil.
	gapped := []Cue{
		{Start: 0, End: 2 * time.Second, Text: "early"},
		{Start: time.Second, End: 1500 * time.Millisecond, Text: "short"},
	}
	for _, tc := range []struct {
		pos  time.Duration
		want string
	}{
		{1200 * time.Millisecond, "short"},
		{1700 * time.Millisecond, "early"},
		{2500 * time.Millisecond, ""},
	} {
		cue := CueAt(gapped, tc.pos)
		got := ""
		if cue != nil {
			got = cue.Text
		}
		if got != tc.want {
			t.Fatalf("CueAt(%v) = %q, want %q", tc.pos, got, tc.want)
		}
	}

	// Exact boundaries: Start is inclusive, End exclusive.
	edge := []Cue{{Start: time.Second, End: 2 * time.Second, Text: "edge"}}
	if cue := CueAt(edge, time.Second); cue == nil {
		t.Fatal("CueAt must be active at the cue start")
	}
	if cue := CueAt(edge, 2*time.Second); cue != nil {
		t.Fatalf("CueAt must be inactive at the cue end: %+v", cue)
	}
	if cue := CueAt(edge, 0); cue != nil {
		t.Fatalf("CueAt before start = %+v", cue)
	}
	if cue := CueAt(nil, time.Second); cue != nil {
		t.Fatalf("CueAt on an empty slice = %+v", cue)
	}

	// Unsorted slices keep the exact legacy linear semantics.
	unsorted := []Cue{
		{Start: 2 * time.Second, End: 3 * time.Second, Text: "later"},
		{Start: time.Second, End: 3500 * time.Millisecond, Text: "wider"},
		{Start: 3500 * time.Millisecond, End: 4 * time.Second, Text: "last"},
	}
	for pos := time.Duration(0); pos <= 5*time.Second; pos += 100 * time.Millisecond {
		checkCueAtParity(t, "unsorted", unsorted, []time.Duration{pos})
	}
}

func TestRound58AuditCueAtParityAtScale(t *testing.T) {
	const count = 10_000
	cues := make([]Cue, count)
	for i := range cues {
		start := time.Duration(i) * 2 * time.Second
		cues[i] = Cue{Start: start, End: start + 3*time.Second, Text: fmt.Sprintf("cue-%d", i)}
	}
	positions := make([]time.Duration, 0, 512)
	for step := 0; step < 512; step++ {
		positions = append(positions, time.Duration(step)*40*time.Second+1500*time.Millisecond)
	}
	// Exact start/end boundaries around a few cues, including the last cue.
	for _, idx := range []int{0, 1, count / 2, count - 2, count - 1} {
		positions = append(positions, cues[idx].Start, cues[idx].End, cues[idx].Start-1)
	}
	checkCueAtParity(t, "10k cues", cues, positions)

	// The last cue is active at its start and inactive at its end.
	if cue := CueAt(cues, cues[count-1].Start); cue == nil || cue.Text != cues[count-1].Text {
		t.Fatalf("last cue at start = %+v", cue)
	}
	if cue := CueAt(cues, cues[count-1].End); cue != nil {
		t.Fatalf("last cue at end = %+v, want nil", cue)
	}
}

func translatorCacheState(tr *Translator) (map[string]string, []string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	entries := make(map[string]string, len(tr.cache))
	for key, value := range tr.cache {
		entries[key] = value
	}
	return entries, slices.Clone(tr.cacheOrder)
}

func TestRound58AuditTranslatorCacheEvictsOldestQuarter(t *testing.T) {
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"result":"译文"}`)
	})
	tr := NewTranslator(TranslatorConfig{Provider: ProviderMTranServer, MTranServerBaseURL: srv.URL})

	tr.mu.Lock()
	for i := 0; i < maxCacheEntries; i++ {
		key := fmt.Sprintf("text-%d", i)
		tr.cache[key] = "cached"
		tr.cacheOrder = append(tr.cacheOrder, key)
	}
	tr.mu.Unlock()

	const fresh = "fresh subtitle"
	got, err := tr.Translate(t.Context(), fresh, nil, MediaContext{})
	if err != nil || got != "译文" {
		t.Fatalf("Translate = %q, %v", got, err)
	}

	entries, order := translatorCacheState(tr)
	evicted := maxCacheEntries / cacheEvictionRatio
	wantLen := maxCacheEntries - evicted + 1
	if len(entries) != wantLen {
		t.Fatalf("cache size after eviction = %d, want %d (full wipe would be 1)", len(entries), wantLen)
	}
	if len(order) != wantLen {
		t.Fatalf("cache order size = %d, want %d", len(order), wantLen)
	}
	for i := 0; i < evicted; i++ {
		if _, ok := entries[fmt.Sprintf("text-%d", i)]; ok {
			t.Fatalf("oldest key text-%d was not evicted", i)
		}
	}
	wantOrder := make([]string, 0, wantLen)
	for i := evicted; i < maxCacheEntries; i++ {
		wantOrder = append(wantOrder, fmt.Sprintf("text-%d", i))
	}
	wantOrder = append(wantOrder, fresh)
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("cache order after eviction = %q, want %q", order, wantOrder)
	}

	// Repeated hits never grow the map.
	if _, err := tr.Translate(t.Context(), fresh, nil, MediaContext{}); err != nil {
		t.Fatal(err)
	}
	if entries, _ := translatorCacheState(tr); len(entries) != wantLen {
		t.Fatalf("cache hit changed cache size to %d", len(entries))
	}
}

func TestRound58AuditTranslatorReusesCustomProxyClient(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "subtitle-provider.test" {
			t.Errorf("proxy received unexpected target host %q", r.URL.Host)
		}
		proxied.Add(1)
		fmt.Fprint(w, `{"result":"译文"}`)
	}))
	t.Cleanup(proxy.Close)

	config := TranslatorConfig{
		Provider:         ProviderMTranServer,
		EndpointOverride: "http://subtitle-provider.test/translate",
		UseCustomProxy:   true,
		CustomProxyType:  "HTTP",
		CustomProxyAddr:  proxy.URL,
	}
	tr := NewTranslator(config)
	t.Cleanup(tr.Close)

	tr.mu.Lock()
	first := tr.customProxyClient
	tr.mu.Unlock()
	if first == nil {
		t.Fatal("custom proxy client was not built during NewTranslator")
	}

	for _, text := range []string{"first line", "second line", "third line"} {
		if _, err := tr.Translate(t.Context(), text, nil, MediaContext{}); err != nil {
			t.Fatalf("Translate(%q): %v", text, err)
		}
		tr.mu.Lock()
		current := tr.customProxyClient
		tr.mu.Unlock()
		if current != first {
			t.Fatal("custom proxy client was rebuilt between subtitle lines")
		}
	}
	if proxied.Load() != 3 {
		t.Fatalf("proxy saw %d requests, want 3", proxied.Load())
	}

	// UpdateConfig is the only path that rebuilds the client.
	tr.UpdateConfig(config)
	tr.mu.Lock()
	second := tr.customProxyClient
	tr.mu.Unlock()
	if second == nil || second == first {
		t.Fatalf("UpdateConfig did not rebuild the custom proxy client (%p vs %p)", second, first)
	}

	// Close only releases idle sockets: the pooled client stays cached and the
	// translator keeps working with the configured custom proxy.
	tr.Close()
	tr.mu.Lock()
	afterClose := tr.customProxyClient
	tr.mu.Unlock()
	if afterClose != second {
		t.Fatalf("Close replaced the cached custom proxy client (%p vs %p)", afterClose, second)
	}
	if _, err := tr.Translate(t.Context(), "after close", nil, MediaContext{}); err != nil {
		t.Fatalf("Translate after Close: %v", err)
	}
	if proxied.Load() != 4 {
		t.Fatalf("proxy saw %d requests after Close, want 4", proxied.Load())
	}
}

func TestRound58AuditTranslatorCustomProxyErrorSurfaces(t *testing.T) {
	tr := NewTranslator(TranslatorConfig{
		Provider:        ProviderMTranServer,
		UseCustomProxy:  true,
		CustomProxyType: "HTTP",
		CustomProxyAddr: "not a valid proxy address",
	})
	t.Cleanup(tr.Close)
	if _, err := tr.Translate(t.Context(), "hello", nil, MediaContext{}); err == nil || !strings.Contains(err.Error(), "invalid translation proxy") {
		t.Fatalf("Translate with invalid proxy = %v", err)
	}
}

func TestRound58AuditPunctuationCLILookupCachedWithinTTL(t *testing.T) {
	now := time.Now()
	origNow, origTTL := punctuationNowFn, punctuationResolveTTL
	punctuationNowFn = func() time.Time { return now }
	punctuationResolveTTL = 30 * time.Second
	t.Cleanup(func() {
		punctuationNowFn, punctuationResolveTTL = origNow, origTTL
	})

	modelDir := t.TempDir()
	modelFixture(t, modelDir, punctuationModelDirectory, "model.int8.onnx", "bpe.vocab")
	cli := executableFixture(t, "sherpa-onnx-offline-punctuation", `printf '你好，世界。\n'`)
	restorer := NewPunctuationRestorer(modelDir, cli)

	equal(t, "initial CLI restore", restorer.Restore(t.Context(), "你好世界", true), "你好，世界。")

	// Removing the model must not disable punctuation within the TTL: the
	// resolved (binary, model, vocab) triple is cached.
	if err := os.RemoveAll(filepath.Join(modelDir, punctuationModelDirectory)); err != nil {
		t.Fatal(err)
	}
	equal(t, "cached CLI restore", restorer.Restore(t.Context(), "你好世界", true), "你好，世界。")

	// Once the cached resolution expires, the missing model forces fallback.
	now = now.Add(punctuationResolveTTL + time.Second)
	equal(t, "expired CLI restore", restorer.Restore(t.Context(), "你好世界", true), "你好世界。")
}

func TestRound58AuditPunctuationCLIOutputBounded(t *testing.T) {
	modelDir := t.TempDir()
	modelFixture(t, modelDir, punctuationModelDirectory, "model.int8.onnx", "bpe.vocab")

	small := NewPunctuationRestorer(modelDir, executableFixture(t, "sherpa-onnx-offline-punctuation", `printf 'Hello world!\n'`))
	equal(t, "small helper output is used", small.Restore(t.Context(), "hello world", true), "Hello world!")

	// 1.2 MiB of padding before a line that would otherwise match: the bounded
	// writer must reject the output and fall back to local punctuation.
	big := NewPunctuationRestorer(modelDir, executableFixture(t, "sherpa-onnx-offline-punctuation", `
head -c 1200000 /dev/zero | tr '\0' ' '
printf '\nHello world!\n'
`))
	equal(t, "oversized helper output falls back", big.Restore(t.Context(), "hello world", true), "Hello world.")
}

func TestRound58AuditAudioCaptureArgsUserAgentNotDuplicated(t *testing.T) {
	session := NewLiveASRSession(LiveASRConfig{
		StreamURL: "https://example.test/live.m3u8",
		UserAgent: "KanKan/2.0",
		Headers:   map[string]string{"User-Agent": "HeaderUA", "X-Test": "1"},
	}, nil)
	args, err := session.audioCaptureArgs()
	if err != nil {
		t.Fatal(err)
	}
	headerIdx := slices.Index(args, "-headers")
	if headerIdx < 0 || headerIdx+1 >= len(args) {
		t.Fatalf("missing -headers in %q", args)
	}
	headers := args[headerIdx+1]
	if strings.Contains(strings.ToLower(headers), "user-agent") {
		t.Fatalf("User-Agent duplicated in FFmpeg headers: %q", headers)
	}
	if !strings.Contains(headers, "X-Test: 1\r\n") {
		t.Fatalf("other headers were dropped: %q", headers)
	}
	uaIdx := slices.Index(args, "-user_agent")
	if uaIdx < 0 || uaIdx+1 >= len(args) || args[uaIdx+1] != "KanKan/2.0" {
		t.Fatalf("missing -user_agent in %q", args)
	}

	// Without an explicit UserAgent the header is forwarded as before.
	session = NewLiveASRSession(LiveASRConfig{
		StreamURL: "https://example.test/live.m3u8",
		Headers:   map[string]string{"user-agent": "HeaderUA"},
	}, nil)
	args, err = session.audioCaptureArgs()
	if err != nil {
		t.Fatal(err)
	}
	headerIdx = slices.Index(args, "-headers")
	if headerIdx < 0 || headerIdx+1 >= len(args) || !strings.Contains(args[headerIdx+1], "user-agent: HeaderUA") {
		t.Fatalf("User-Agent header should be forwarded when no explicit UA is set: %q", args)
	}
}

func TestRound58AuditActivePointerTempNamesIncludePunctuation(t *testing.T) {
	for _, name := range []string{
		punctuationModelDirectory + ".active.tmp-1",
		punctuationModelID + ".active.tmp-42",
		builtinASRModels[0].directory + ".active.tmp-7",
		builtinASRModels[0].id + ".active.tmp-7",
	} {
		if !isValidActivePointerTempName(name) {
			t.Errorf("isValidActivePointerTempName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{
		".active.tmp-1",
		punctuationModelDirectory + ".active.tmp-",
		punctuationModelDirectory + ".active.tmp-x",
		"unrelated-model.active.tmp-1",
		punctuationModelDirectory + ".tmp-1",
	} {
		if isValidActivePointerTempName(name) {
			t.Errorf("isValidActivePointerTempName(%q) = true, want false", name)
		}
	}
}

func TestRound58AuditBackendErrorsWrapSecondaryCauses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("exec.LookPath error identity differs on Windows")
	}

	missingBin := filepath.Join(t.TempDir(), "missing-whisper")
	session := NewLiveASRSession(LiveASRConfig{
		ModelDir:       t.TempDir(),
		ModelID:        "english",
		WhisperBinPath: missingBin,
	}, nil)
	_, err := session.backend()
	if !errors.Is(err, ErrASRBackendUnavailable) {
		t.Fatalf("backend error = %v, want ErrASRBackendUnavailable", err)
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backend error does not unwrap the executable lookup failure: %v", err)
	}

	// The sherpa-onnx missing-model branch wraps both the sentinel and the
	// underlying filesystem cause.
	session = NewLiveASRSession(LiveASRConfig{ModelDir: t.TempDir(), ModelID: "mandarin"}, nil)
	_, err = session.backend()
	if !errors.Is(err, ErrASRBackendUnavailable) {
		t.Fatalf("sherpa backend error = %v, want ErrASRBackendUnavailable", err)
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sherpa backend error does not unwrap the missing model directory: %v", err)
	}
}

func TestRound58AuditAutoStageSweepIsThrottled(t *testing.T) {
	start := time.Now()
	now := start
	origNow := asrNowFn
	asrNowFn = func() time.Time { return now }
	t.Cleanup(func() { asrNowFn = origNow })

	base := t.TempDir()
	baseKey := canonicalPath(base)
	asrAutoSweepMu.Lock()
	delete(asrAutoSweepLast, baseKey)
	asrAutoSweepMu.Unlock()
	t.Cleanup(func() {
		asrAutoSweepMu.Lock()
		delete(asrAutoSweepLast, baseKey)
		asrAutoSweepMu.Unlock()
	})

	oldTime := start.Add(-(asrStaleStageMaxAge + time.Minute))
	makeStaleStage := func(name string) string {
		t.Helper()
		stage := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Join(stage, "nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(stage, "nested", "partial.onnx")
		if err := os.WriteFile(file, []byte("partial"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{file, filepath.Join(stage, "nested"), stage} {
			if err := os.Chtimes(path, oldTime, oldTime); err != nil {
				t.Fatal(err)
			}
		}
		return stage
	}
	exists := func(path string) bool {
		_, err := os.Lstat(path)
		return err == nil
	}

	// First catalog poll performs the sweep.
	first := makeStaleStage(".tmp-asr-stage-first")
	BuiltinASRModelsIn(base)
	if exists(first) {
		t.Fatal("first automatic sweep did not remove the stale stage")
	}

	// Within the throttle window the staging walk is skipped.
	second := makeStaleStage(".tmp-asr-stage-second")
	BuiltinASRModelsIn(base)
	if !exists(second) {
		t.Fatal("automatic sweep was not throttled within 5 minutes")
	}

	// Explicit cleanup is never throttled.
	CleanupStaleASRTempDirs(base)
	if exists(second) {
		t.Fatal("explicit CleanupStaleASRTempDirs did not sweep immediately")
	}

	// After the interval the automatic sweep runs again.
	third := makeStaleStage(".tmp-asr-stage-third")
	BuiltinASRModelsIn(base)
	if !exists(third) {
		t.Fatal("automatic sweep ran before the throttle interval elapsed")
	}
	now = now.Add(asrAutoStageSweepInterval)
	BuiltinASRModelsIn(base)
	if exists(third) {
		t.Fatal("automatic sweep did not run after the throttle interval")
	}
}

func TestRound58AuditCleanupDoesNotHoldLockDuringSweep(t *testing.T) {
	// A sweep in progress must not block model catalog reads: the recursive
	// work runs outside asrDirMu. Concurrent callers merely have to finish
	// without deadlocking; the race detector validates the map discipline.
	base := t.TempDir()
	modelFixture(t, base, builtinASRModels[0].directory, "tokens.txt", "model.int8.onnx")
	stale := filepath.Join(base, ".tmp-asr-stage-concurrent")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-(asrStaleStageMaxAge + time.Minute))
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if worker%2 == 0 {
					CleanupStaleASRTempDirs(base)
				} else {
					BuiltinASRModelsIn(base)
				}
			}
		}(worker)
	}
	wg.Wait()

	if _, err := os.Lstat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale stage survived concurrent sweeps: %v", err)
	}
}

func TestRound58AuditDownloadRejectsIncompletePunctuationArchive(t *testing.T) {
	if _, err := exec.LookPath("bzip2"); err != nil {
		t.Skip("bzip2 CLI unavailable to build test archive")
	}

	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	vocab := []byte("0 <unk>\n1 你\n")
	if err := tw.WriteHeader(&tar.Header{Name: punctuationModelDirectory + "/bpe.vocab", Mode: 0o644, Size: int64(len(vocab))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(vocab); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	bzCmd := exec.Command("bzip2", "-c")
	bzCmd.Stdin = &tarBuf
	compressed, err := bzCmd.Output()
	if err != nil || len(compressed) == 0 {
		t.Fatalf("bzip2 test archive failed: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(compressed)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	spec := ASRModelSpec{
		ID:          punctuationModelID,
		Name:        punctuationModelName,
		DownloadURL: srv.URL + "/" + punctuationModelDirectory + ".tar.bz2",
	}
	_, err = DownloadASRModel(t.Context(), srv.Client(), spec, dir)
	if err == nil || !strings.Contains(err.Error(), "缺少必要文件") {
		t.Fatalf("incomplete punctuation archive = %v, want staged validation failure", err)
	}
	if _, statErr := os.Lstat(filepath.Join(dir, punctuationModelDirectory)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("incomplete archive was published: %v", statErr)
	}

	// Sanity check that the staged validator accepts a complete punctuation
	// model layout.
	complete := t.TempDir()
	modelFixture(t, complete, punctuationModelDirectory, "model.int8.onnx", "bpe.vocab")
	if _, _, _, ok := punctuationFilesIn(filepath.Join(complete, punctuationModelDirectory)); !ok {
		t.Fatal("complete punctuation fixture should validate")
	}
}

func TestRound58AuditDecodeAudioReusesBuffers(t *testing.T) {
	modelDir := t.TempDir()
	modelFixture(t, modelDir, "english", "model.bin")
	bin := executableFixture(t, asrWhisperCLI, `
while [ "$#" -gt 0 ]; do
  case "$1" in
    -of) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
printf 'reused buffer line\n' > "$out.txt"
`)
	// A fake FFmpeg emits three chunks of zero PCM, so decodeAudio cycles
	// through its recycled buffers.
	ffmpeg := executableFixture(t, "ffmpeg", `head -c 96000 /dev/zero`)
	var lines []LiveSubtitleLine
	session := NewLiveASRSession(LiveASRConfig{
		StreamURL:      "http://example.test/live",
		ModelDir:       modelDir,
		ModelID:        "english",
		FFmpegPath:     ffmpeg,
		WhisperBinPath: bin,
		ChunkSeconds:   1,
	}, func(line LiveSubtitleLine) { lines = append(lines, line) })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := session.Run(ctx); err != nil {
		t.Fatalf("Run with recycled buffers: %v", err)
	}
	if len(lines) == 0 {
		t.Fatal("no captions emitted")
	}
	for _, line := range lines {
		if strings.TrimSpace(line.Original) == "" {
			t.Fatalf("empty caption from recycled buffer: %+v", line)
		}
	}
}
