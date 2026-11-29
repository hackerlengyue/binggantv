package subtitle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound58PunctuationModelSpec(t *testing.T) {
	wantURL := asrModelCDN + punctuationModelDirectory + ".tar.bz2"

	t.Run("missing model", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("KANKAN_ASR_MODEL_DIR", dir)

		spec := PunctuationModelSpec()
		equal(t, "ID", spec.ID, "punctuation")
		equal(t, "Name", spec.Name, "Punctuation (ZH/EN)")
		equal(t, "Language", spec.Language, "zh-en")
		equal(t, "Runtime", spec.Runtime, "offline")
		equal(t, "DownloadURL", spec.DownloadURL, wantURL)
		equal(t, "Installed", spec.Installed, false)
		equal(t, "LocalPath", spec.LocalPath, "")
		equal(t, "SupportsAutoDownload", SupportsAutoDownload(spec), true)

		restorer := NewPunctuationRestorer(dir, "")
		equal(t, "ModelInstalled", restorer.ModelInstalled(), false)
		if err := restorer.Validate(); !errors.Is(err, ErrPunctuationModelMissing) {
			t.Fatalf("Validate = %v, want ErrPunctuationModelMissing", err)
		}
	})

	t.Run("archive directory", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("KANKAN_ASR_MODEL_DIR", dir)
		modelFixture(t, dir, punctuationModelDirectory, "model.int8.onnx", "bpe.vocab")

		spec := PunctuationModelSpec()
		equal(t, "Installed", spec.Installed, true)
		equal(t, "LocalPath", filepath.Base(spec.LocalPath), punctuationModelDirectory)
		restorer := NewPunctuationRestorer(dir, "")
		equal(t, "ModelInstalled", restorer.ModelInstalled(), true)
		equal(t, "Validate", restorer.Validate(), nil)
	})

	t.Run("versioned install pointer", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("KANKAN_ASR_MODEL_DIR", dir)
		version := punctuationModelDirectory + ".v1700000000000000000"
		modelFixture(t, dir, version, "model.onnx", "vocab.txt")
		if err := os.WriteFile(filepath.Join(dir, punctuationModelDirectory+".active"), []byte(version+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		restorer := NewPunctuationRestorer(dir, "")
		if !restorer.ModelInstalled() {
			t.Fatal("versioned install should be detected through the active pointer")
		}
		spec := PunctuationModelSpec()
		if !spec.Installed || filepath.Base(spec.LocalPath) != version {
			t.Fatalf("spec = %+v, want active version %q", spec, version)
		}
	})

	t.Run("files in model root", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("KANKAN_ASR_MODEL_DIR", dir)
		for _, name := range []string{"model.int8.onnx", "bpe.vocab"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if !NewPunctuationRestorer(dir, "").ModelInstalled() {
			t.Fatal("model files extracted directly into the model root should be detected")
		}
	})
}

func TestRound58PunctuationRestoreFallback(t *testing.T) {
	restorer := NewPunctuationRestorer(filepath.Join(t.TempDir(), "missing"), "")
	if restorer.ModelInstalled() {
		t.Fatal("model must not be reported as installed")
	}

	cases := []struct {
		name  string
		text  string
		final bool
		want  string
	}{
		{"cjk statement", "今天天气很好", true, "今天天气很好。"},
		{"cjk question suffix", "你吃饭了吗", true, "你吃饭了吗？"},
		{"cjk question cue", "这是为什么", true, "这是为什么？"},
		{"cjk trailing comma", "你好，", true, "你好。"},
		{"cjk spacing", "你 好 ， 世 界", true, "你好，世界。"},
		{"cjk already punctuated", "你好。", true, "你好。"},
		{"cjk question already punctuated", "真的吗？", true, "真的吗？"},
		{"ellipsis stays", "等等…", true, "等等…"},
		{"english statement", "hello world", true, "Hello world."},
		{"english question suffix", "are you ready", true, "Are you ready?"},
		{"english is it", "is it ready", true, "Is it ready?"},
		{"english trailing comma", "hello,", true, "Hello."},
		{"english already punctuated", "Hello!", true, "Hello!"},
		{"english already question", "Why not?", true, "Why not?"},
		{"digit lead", "42 is the answer", true, "42 is the answer."},
		{"partial stays bare", "今天天气", false, "今天天气"},
		{"partial normalizes spacing", "你  好", false, "你好"},
		{"partial latin spacing", "hello   world", false, "hello world"},
		{"empty", "   ", true, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			equal(t, "Restore", restorer.Restore(t.Context(), tc.text, tc.final), tc.want)
		})
	}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	equal(t, "cancelled ctx falls back", restorer.Restore(cancelled, "hello world", true), "Hello world.")
}

func TestRound58PunctuationRestorerCLI(t *testing.T) {
	modelDir := t.TempDir()
	modelFixture(t, modelDir, punctuationModelDirectory, "model.int8.onnx", "bpe.vocab")

	// sherpa-onnx-offline-punctuation takes exactly one option
	// (--ct-transformer=<model>) plus the text as a positional argument.
	strictArgs := `
[ "$#" -eq 2 ] || { echo "expected 2 arguments, got $#" >&2; exit 40; }
case "$1" in
  --ct-transformer=*) ;;
  *) echo "unexpected argument: $1" >&2; exit 41 ;;
esac
[ -f "${1#--ct-transformer=}" ] || { echo "missing model: ${1#--ct-transformer=}" >&2; exit 42; }
`

	t.Run("helper output is used", func(t *testing.T) {
		cli := executableFixture(t, "sherpa-onnx-offline-punctuation", strictArgs+`
[ "$2" = "你好世界" ] || { echo "unexpected text: $2" >&2; exit 43; }
printf '你好，世界。\n'
`)
		restorer := NewPunctuationRestorer(modelDir, cli)
		equal(t, "Restore", restorer.Restore(t.Context(), "你好世界", true), "你好，世界。")
		// Partials must never spawn the helper.
		equal(t, "partial", restorer.Restore(t.Context(), "你好世界", false), "你好世界")
	})

	t.Run("helper output is used for multi-word text", func(t *testing.T) {
		cli := executableFixture(t, "sherpa-onnx-offline-punctuation", strictArgs+`
[ "$2" = "hello there" ] || { echo "unexpected text: $2" >&2; exit 43; }
printf 'Hello there!\n'
`)
		restorer := NewPunctuationRestorer(modelDir, cli)
		equal(t, "Restore", restorer.Restore(t.Context(), "hello there", true), "Hello there!")
	})

	t.Run("garbage output falls back", func(t *testing.T) {
		cli := executableFixture(t, "sherpa-onnx-offline-punctuation", strictArgs+`printf 'totally different text\n'`)
		restorer := NewPunctuationRestorer(modelDir, cli)
		equal(t, "Restore", restorer.Restore(t.Context(), "你好世界", true), "你好世界。")
	})

	t.Run("helper failure falls back", func(t *testing.T) {
		cli := executableFixture(t, "sherpa-onnx-offline-punctuation", strictArgs+"exit 3\n")
		restorer := NewPunctuationRestorer(modelDir, cli)
		equal(t, "Restore", restorer.Restore(t.Context(), "hello there", true), "Hello there.")
	})

	t.Run("missing helper falls back", func(t *testing.T) {
		restorer := NewPunctuationRestorer(modelDir, filepath.Join(t.TempDir(), "no-such-helper"))
		equal(t, "Restore", restorer.Restore(t.Context(), "hello there", true), "Hello there.")
	})

	t.Run("cancelled context bounds helper", func(t *testing.T) {
		cli := executableFixture(t, "sherpa-onnx-offline-punctuation", strictArgs+"exec sleep 5\n")
		restorer := NewPunctuationRestorer(modelDir, cli)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		got := restorer.Restore(ctx, "hello there", true)
		elapsed := time.Since(start)
		equal(t, "Restore", got, "Hello there.")
		if elapsed > 2*time.Second {
			t.Fatalf("cancelled restore took %v, want prompt fallback", elapsed)
		}
	})
}

func TestRound58DeletePunctuationModel(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KANKAN_ASR_MODEL_DIR", dir)

	modelFixture(t, dir, punctuationModelDirectory, "model.int8.onnx", "bpe.vocab")
	version := punctuationModelDirectory + ".v42"
	modelFixture(t, dir, version, "model.onnx", "vocab.txt")
	pointer := filepath.Join(dir, punctuationModelDirectory+".active")
	if err := os.WriteFile(pointer, []byte(version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !NewPunctuationRestorer(dir, "").ModelInstalled() {
		t.Fatal("fixture should be installed before delete")
	}

	if err := DeletePunctuationModelIn(dir); err != nil {
		t.Fatalf("DeletePunctuationModelIn: %v", err)
	}
	for _, path := range []string{
		filepath.Join(dir, punctuationModelDirectory),
		filepath.Join(dir, version),
		pointer,
	} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s still exists after delete (err=%v)", path, err)
		}
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("model root must be preserved: %v", err)
	}
	equal(t, "Installed after delete", PunctuationModelSpec().Installed, false)
	if err := DeletePunctuationModelIn(dir); err != nil {
		t.Fatalf("second delete should be idempotent: %v", err)
	}

	// The generic ASR delete path understands the punctuation model ID.
	modelFixture(t, dir, punctuationModelDirectory, "model.int8.onnx", "bpe.vocab")
	if err := DeleteASRModelIn(PunctuationModelSpec(), dir); err != nil {
		t.Fatalf("DeleteASRModelIn(punctuation): %v", err)
	}
	if NewPunctuationRestorer(dir, "").ModelInstalled() {
		t.Fatal("punctuation model should be removed through DeleteASRModelIn")
	}
}

func TestRound58ParseDisplayMode(t *testing.T) {
	cases := map[string]DisplayMode{
		"realtime":  DisplayModeRealtime,
		"real-time": DisplayModeRealtime,
		"实时模式":      DisplayModeRealtime,
		"实时":        DisplayModeRealtime,
		"REALTIME":  DisplayModeRealtime,
		"smooth":    DisplayModeSmooth,
		"平滑模式":      DisplayModeSmooth,
		"  Stable ": DisplayModeStable,
		"stable":    DisplayModeStable,
		"稳定模式":      DisplayModeStable,
		"":          DisplayModeSmooth,
		"bogus":     DisplayModeSmooth,
	}
	for raw, want := range cases {
		equal(t, fmt.Sprintf("ParseDisplayMode(%q)", raw), ParseDisplayMode(raw), want)
	}
	for _, mode := range []DisplayMode{DisplayModeRealtime, DisplayModeSmooth, DisplayModeStable} {
		equal(t, "Label round-trip "+string(mode), ParseDisplayMode(mode.Label()), mode)
	}
	equal(t, "smooth label", DisplayModeSmooth.Label(), "平滑模式")
}

func TestRound58StabilizerRealtimeAndStable(t *testing.T) {
	t.Run("realtime emits everything", func(t *testing.T) {
		st := NewSubtitleStabilizer(DisplayModeRealtime, 0)
		equal(t, "Mode", st.Mode(), DisplayModeRealtime)
		for _, text := range []string{"今天", "今天天气", "今天天气很好"} {
			line, ok := st.Process(LiveSubtitleLine{Original: text})
			if !ok || line.Original != text {
				t.Fatalf("realtime dropped %q (ok=%v line=%+v)", text, ok, line)
			}
		}
		line, ok := st.Process(LiveSubtitleLine{Original: "今天天气很好", Final: true})
		if !ok || !line.Final {
			t.Fatalf("realtime dropped final: ok=%v line=%+v", ok, line)
		}
		equal(t, "Original trimmed", mustProcess(t, st, LiveSubtitleLine{Original: "  spaced  "}).Original, "spaced")
		if _, ok := st.Process(LiveSubtitleLine{Original: "   "}); ok {
			t.Fatal("empty line must never be emitted")
		}
	})

	t.Run("stable drops partials", func(t *testing.T) {
		st := NewSubtitleStabilizer(DisplayModeStable, 0)
		equal(t, "Mode", st.Mode(), DisplayModeStable)
		for _, text := range []string{"今天", "今天天气", "今天天气很好"} {
			if _, ok := st.Process(LiveSubtitleLine{Original: text}); ok {
				t.Fatalf("stable mode emitted partial %q", text)
			}
		}
		line, ok := st.Process(LiveSubtitleLine{Original: "今天天气很好", Final: true})
		if !ok || !line.Final || line.Original != "今天天气很好" {
			t.Fatalf("stable mode must emit the final: ok=%v line=%+v", ok, line)
		}
	})

	t.Run("defaults", func(t *testing.T) {
		st := NewSubtitleStabilizer("", 0)
		equal(t, "default mode", st.Mode(), DisplayModeSmooth)
		equal(t, "default window", st.SmoothWindow(), DefaultSmoothWindow)
		equal(t, "custom window", NewSubtitleStabilizer(DisplayModeSmooth, 75*time.Millisecond).SmoothWindow(), 75*time.Millisecond)
	})
}

func mustProcess(t *testing.T, st *SubtitleStabilizer, line LiveSubtitleLine) LiveSubtitleLine {
	t.Helper()
	out, ok := st.Process(line)
	if !ok {
		t.Fatalf("Process(%+v) dropped the line", line)
	}
	return out
}

func TestRound58StabilizerSmoothJitterAndRegression(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	st := NewSubtitleStabilizer(DisplayModeSmooth, 220*time.Millisecond)
	st.nowFn = func() time.Time { return now }

	// First partial emits immediately.
	line := mustProcess(t, st, LiveSubtitleLine{Original: "今天"})
	equal(t, "first partial", line.Original, "今天")

	// A longer partial inside the jitter window is throttled.
	now = now.Add(100 * time.Millisecond)
	if _, ok := st.Process(LiveSubtitleLine{Original: "今天天气"}); ok {
		t.Fatal("partial inside the smooth window must be dropped")
	}

	// After the window a longer partial emits.
	now = now.Add(130 * time.Millisecond)
	line = mustProcess(t, st, LiveSubtitleLine{Original: "今天天气很好"})
	equal(t, "post-window partial", line.Original, "今天天气很好")

	// Duplicate partials never re-render.
	now = now.Add(300 * time.Millisecond)
	if _, ok := st.Process(LiveSubtitleLine{Original: "今天天气很好"}); ok {
		t.Fatal("duplicate partial must be dropped")
	}

	// A shorter strict prefix is recognizer rollback noise.
	now = now.Add(300 * time.Millisecond)
	if _, ok := st.Process(LiveSubtitleLine{Original: "今天天气"}); ok {
		t.Fatal("regressing prefix partial must be dropped")
	}

	// Finals bypass the window entirely.
	now = now.Add(10 * time.Millisecond)
	line = mustProcess(t, st, LiveSubtitleLine{Original: "今天天气很好", Final: true})
	if !line.Final {
		t.Fatalf("final line lost its Final flag: %+v", line)
	}

	// The final resets the window so a new utterance is not delayed.
	now = now.Add(10 * time.Millisecond)
	line = mustProcess(t, st, LiveSubtitleLine{Original: "你好"})
	equal(t, "next utterance", line.Original, "你好")

	// Unrelated shorter text is new content, not a regression.
	now = now.Add(300 * time.Millisecond)
	line = mustProcess(t, st, LiveSubtitleLine{Original: "再见"})
	equal(t, "unrelated partial", line.Original, "再见")

	st.Reset()
	line = mustProcess(t, st, LiveSubtitleLine{Original: "重新开始"})
	equal(t, "after Reset", line.Original, "重新开始")
}

func TestRound58StabilizerSetMode(t *testing.T) {
	st := NewSubtitleStabilizer(DisplayModeStable, 0)
	st.SetMode(DisplayModeRealtime)
	equal(t, "Mode after realtime", st.Mode(), DisplayModeRealtime)
	if _, ok := st.Process(LiveSubtitleLine{Original: "部分"}); !ok {
		t.Fatal("realtime must emit partials after SetMode")
	}

	st.SetMode("稳定模式")
	equal(t, "Mode after Chinese label", st.Mode(), DisplayModeStable)
	if _, ok := st.Process(LiveSubtitleLine{Original: "部分"}); ok {
		t.Fatal("stable must drop partials after SetMode")
	}

	var nilStabilizer *SubtitleStabilizer
	equal(t, "nil Mode", nilStabilizer.Mode(), DisplayModeSmooth)
	nilStabilizer.SetMode(DisplayModeStable)
	nilStabilizer.Reset()
	if _, ok := nilStabilizer.Process(LiveSubtitleLine{Original: "line"}); !ok {
		t.Fatal("nil stabilizer must pass lines through")
	}
}

func TestRound58StabilizerConcurrent(t *testing.T) {
	st := NewSubtitleStabilizer(DisplayModeSmooth, time.Millisecond)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				st.Process(LiveSubtitleLine{Original: fmt.Sprintf("部分 %d", worker), Final: i%50 == 0})
				_ = st.Mode()
				_ = st.SmoothWindow()
				if i%37 == 0 {
					st.SetMode(DisplayModeRealtime)
					st.SetMode(DisplayModeSmooth)
				}
				if i%41 == 0 {
					st.Reset()
				}
			}
		}(worker)
	}
	wg.Wait()
}

func TestRound58SessionZeroValueIsBackwardCompatible(t *testing.T) {
	var got []LiveSubtitleLine
	sess := NewLiveASRSession(LiveASRConfig{}, func(line LiveSubtitleLine) {
		got = append(got, line)
	})
	if sess.stabilizer != nil || sess.punctuation != nil {
		t.Fatal("zero-value config must not construct caption post-processing")
	}

	if err := sess.FeedCaption(t.Context(), "hello", false); err != nil {
		t.Fatal(err)
	}
	if err := sess.FeedCaption(t.Context(), "hello world", true); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("emitted %d lines, want 2: %+v", len(got), got)
	}
	equal(t, "partial text", got[0].Original, "hello")
	equal(t, "partial final flag", got[0].Final, false)
	equal(t, "final text", got[1].Original, "hello world")
	equal(t, "final flag", got[1].Final, true)
	equal(t, "shared ID", got[1].ID, got[0].ID)
}

func TestRound58SessionRealtimeWithPunctuation(t *testing.T) {
	var got []LiveSubtitleLine
	sess := NewLiveASRSession(LiveASRConfig{
		ModelDir:          t.TempDir(),
		DisplayMode:       DisplayModeRealtime,
		EnablePunctuation: true,
	}, func(line LiveSubtitleLine) { got = append(got, line) })

	if err := sess.FeedCaption(t.Context(), "hello", false); err != nil {
		t.Fatal(err)
	}
	if err := sess.FeedCaption(t.Context(), "hello world", false); err != nil {
		t.Fatal(err)
	}
	if err := sess.FeedCaption(t.Context(), "hello world", true); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("emitted %d lines, want 3: %+v", len(got), got)
	}
	equal(t, "partial is clean only", got[0].Original, "hello")
	equal(t, "second partial is clean only", got[1].Original, "hello world")
	equal(t, "final is punctuated", got[2].Original, "Hello world.")
	for i, line := range got {
		equal(t, fmt.Sprintf("line %d shares the partial ID", i), line.ID, got[0].ID)
	}
}

func TestRound58SessionStableDropsPartials(t *testing.T) {
	var got []LiveSubtitleLine
	sess := NewLiveASRSession(LiveASRConfig{
		ModelDir:          t.TempDir(),
		DisplayMode:       DisplayModeStable,
		EnablePunctuation: true,
	}, func(line LiveSubtitleLine) { got = append(got, line) })

	for _, partial := range []string{"你 好", "你 好 吗"} {
		if err := sess.FeedCaption(t.Context(), partial, false); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 0 {
		t.Fatalf("stable mode emitted partials: %+v", got)
	}
	if err := sess.FeedCaption(t.Context(), "你 好 吗", true); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("stable mode emitted %d finals, want 1: %+v", len(got), got)
	}
	equal(t, "final text", got[0].Original, "你好吗？")
	equal(t, "final flag", got[0].Final, true)
	equal(t, "fresh ID", got[0].ID, uint64(1))
}

func TestRound58SessionSmoothThrottlesAndTranslatesFinalsOnly(t *testing.T) {
	var requests atomic.Int32
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, `{"result":"译文"}`)
	})
	tr := NewTranslator(TranslatorConfig{Provider: ProviderMTranServer, MTranServerBaseURL: srv.URL, TargetLang: "zh-Hans"})

	var got []LiveSubtitleLine
	sess := NewLiveASRSession(LiveASRConfig{
		ModelDir:          t.TempDir(),
		DisplayMode:       DisplayModeSmooth,
		EnablePunctuation: true,
		Translator:        tr,
	}, func(line LiveSubtitleLine) { got = append(got, line) })
	if sess.stabilizer == nil {
		t.Fatal("smooth mode should construct a stabilizer")
	}

	now := time.Unix(1_700_000_000, 0)
	sess.stabilizer.nowFn = func() time.Time { return now }

	if err := sess.FeedCaption(t.Context(), "hello", false); err != nil {
		t.Fatal(err)
	}
	now = now.Add(50 * time.Millisecond)
	if err := sess.FeedCaption(t.Context(), "hello there", false); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("throttled partial leaked through: %+v", got)
	}
	if requests.Load() != 0 {
		t.Fatal("partial captions must not trigger translation")
	}

	now = now.Add(300 * time.Millisecond)
	if err := sess.FeedCaption(t.Context(), "hello there friend", false); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("post-window partial missing: %+v", got)
	}

	if err := sess.FeedCaption(t.Context(), "hello there friend", true); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("final missing: %+v", got)
	}
	final := got[2]
	equal(t, "final text", final.Original, "Hello there friend.")
	equal(t, "final translated", final.Translated, "译文")
	equal(t, "final flag", final.Final, true)
	if final.TranslationGen != tr.ConfigVersion() {
		t.Fatalf("TranslationGen = %d, want %d", final.TranslationGen, tr.ConfigVersion())
	}
	equal(t, "translation request count", requests.Load(), int32(1))
	for i := 0; i < 2; i++ {
		equal(t, fmt.Sprintf("partial %d translated", i), got[i].Translated, "")
	}
}
