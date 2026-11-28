package subtitle

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
)

// Round55 caption edge tests: malformed WebVTT headers, cue ordering, UTF-16
// sidecars, ASS quirks, and translator cancel/failure-cache safety.

func TestRound55VTTCuesSurviveMissingHeaderSeparator(t *testing.T) {
	// A missing blank line after the header must not swallow every cue.
	noBlank := "WEBVTT\n00:00:01.000 --> 00:00:02.000\nHello\n"
	cues := ParseWebVTT(noBlank)
	if len(cues) != 1 || cues[0].Text != "Hello" {
		t.Fatalf("cues after header without blank line = %+v", cues)
	}

	// Well-formed headers with metadata keep skipping to the first blank line.
	withMeta := "WEBVTT\nKind: captions\nX-Todo: ignored\n\n00:00:01.000 --> 00:00:02.000\nHello\n"
	cues = ParseWebVTT(withMeta)
	if len(cues) != 1 || cues[0].Text != "Hello" {
		t.Fatalf("cues after metadata header = %+v", cues)
	}

	// A NOTE block before the first cue is still skipped.
	note := "WEBVTT\n\nNOTE a multi line\ncomment\n\n00:01.000 --> 00:02.000\nHi\n"
	cues = ParseWebVTT(note)
	if len(cues) != 1 || cues[0].Text != "Hi" || cues[0].Start != time.Second {
		t.Fatalf("cues after NOTE block = %+v", cues)
	}
}

func TestRound55VTTHeaderMetadataArrowKeepsFirstCue(t *testing.T) {
	// Header metadata containing "-->" is not a cue timing line, so it must be
	// skipped instead of swallowing the first real cue.
	raw := "WEBVTT\nX-Comment: A --> B\n00:00:01.000 --> 00:00:02.000\nHello\n"
	cues := ParseWebVTT(raw)
	if len(cues) != 1 || cues[0].Text != "Hello" || cues[0].Start != time.Second || cues[0].End != 2*time.Second {
		t.Fatalf("cues after header metadata containing --> = %+v", cues)
	}
	if auto := ParseAuto(raw); len(auto) != 1 || auto[0].Text != "Hello" {
		t.Fatalf("ParseAuto cues after header metadata containing --> = %+v", auto)
	}

	// The same metadata line as its own block (blank line after the header)
	// also leaves the cues intact.
	withBlank := "WEBVTT\nX-Comment: A --> B\n\n00:00:01.000 --> 00:00:02.000\nHello\n"
	if cues := ParseWebVTT(withBlank); len(cues) != 1 || cues[0].Text != "Hello" {
		t.Fatalf("cues after metadata block = %+v", cues)
	}

	// Every cue survives, not just the first one.
	two := "WEBVTT\nX-A: from --> to\nX-B: more --> text\n00:00:01.000 --> 00:00:02.000\nOne\n\n00:00:03.000 --> 00:00:04.000\nTwo\n"
	cues = ParseWebVTT(two)
	if len(cues) != 2 || cues[0].Text != "One" || cues[1].Text != "Two" {
		t.Fatalf("cues after multiple metadata arrows = %+v", cues)
	}

	// A real timing line still ends header recovery immediately.
	noBlank := "WEBVTT\n00:00:05.000 --> 00:00:06.000\nReal\n"
	if cues := ParseWebVTT(noBlank); len(cues) != 1 || cues[0].Text != "Real" {
		t.Fatalf("real timing line not recovered = %+v", cues)
	}
}

func TestRound55CuesSortedAndCueAtPicksLatestStart(t *testing.T) {
	raw := "1\n00:00:20,000 --> 00:00:30,000\nThird\n\n2\n00:00:05,000 --> 00:00:15,000\nFirst\n\n3\n00:00:10,000 --> 00:00:25,000\nSecond overlaps\n"
	cues := ParseSRT(raw)
	if len(cues) != 3 {
		t.Fatalf("cues = %+v", cues)
	}
	for i := 1; i < len(cues); i++ {
		if cues[i-1].Start > cues[i].Start {
			t.Fatalf("cues not in start order: %+v", cues)
		}
	}
	// The overlapping later cue wins while both are active.
	active := CueAt(cues, 12*time.Second)
	if active == nil || active.Text != "Second overlaps" {
		t.Fatalf("active at 12s = %+v", active)
	}
	if active := CueAt(cues, 40*time.Second); active != nil {
		t.Fatalf("active after all cues = %+v", active)
	}
}

func TestRound55SRTTagOnlyAndEmptyBlocks(t *testing.T) {
	raw := "1\n00:00:01,000 --> 00:00:02,000\n<i>\n\n2\n00:00:03,000 --> 00:00:04,000\n<b>real</b> &amp; text\n\n\n\n3\n\n00:00:05,000 --> 00:00:06,000\ntail\n"
	cues := ParseSRT(raw)
	if len(cues) != 2 {
		t.Fatalf("expected the tag-only block dropped: %+v", cues)
	}
	if cues[0].Text != "real & text" || cues[1].Text != "tail" {
		t.Fatalf("unexpected cue text: %+v", cues)
	}
}

func TestRound55ASSTextCommasAndOverrides(t *testing.T) {
	raw := `[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,{\\pos(1,2)}Hello,\Nworld {\i1}live{\i0}
Dialogue: 0,0:00:03.00,0:00:04.00
Comment: 0,0:00:05.00,0:00:06.00,Default,,0,0,0,,ignored
`
	cues := ParseASS(raw)
	if len(cues) != 1 {
		t.Fatalf("cues = %+v", cues)
	}
	if cues[0].Text != "Hello, world live" {
		t.Fatalf("ASS text = %q", cues[0].Text)
	}

	// A Format line without a Text field disables dialogue extraction.
	noText := "[Events]\nFormat: Layer, Start, End\nDialogue: 0,0:00:01.00,0:00:02.00\n"
	if cues := ParseASS(noText); len(cues) != 0 {
		t.Fatalf("dialogue extracted without Text format: %+v", cues)
	}
}

func TestRound55DecodeCaptionBytesUTF16(t *testing.T) {
	text := "1\r\n00:00:01,000 --> 00:00:02,000\r\nHi\r\n"

	le := append([]byte{0xff, 0xfe}, utf16Bytes(text, binary.LittleEndian)...)
	cues := ParseAutoBytes(le)
	if len(cues) != 1 || cues[0].Text != "Hi" {
		t.Fatalf("UTF-16LE cues = %+v", cues)
	}

	be := append([]byte{0xfe, 0xff}, utf16Bytes(text, binary.BigEndian)...)
	cues = ParseAutoBytes(be)
	if len(cues) != 1 || cues[0].Text != "Hi" {
		t.Fatalf("UTF-16BE cues = %+v", cues)
	}

	// An odd trailing byte is ignored rather than corrupting the tail.
	odd := append(append([]byte{0xff, 0xfe}, utf16Bytes(text, binary.LittleEndian)...), 0x00)
	cues = ParseAutoBytes(odd)
	if len(cues) != 1 || cues[0].Text != "Hi" {
		t.Fatalf("UTF-16LE with odd tail = %+v", cues)
	}

	// UTF-8 with BOM still works byte-for-byte.
	if got := DecodeCaptionBytes(append([]byte("\xef\xbb\xbf"), text...)); !strings.HasPrefix(got, "1\r\n") {
		t.Fatalf("UTF-8 BOM stripped = %q", got)
	}
}

func utf16Bytes(s string, order binary.ByteOrder) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, len(units)*2)
	for i, unit := range units {
		order.PutUint16(out[i*2:], unit)
	}
	return out
}

func round55TranslatorConfig(baseURL string) TranslatorConfig {
	return TranslatorConfig{
		Provider:   ProviderLLM,
		LLMBaseURL: baseURL,
		LLMModel:   "test-model",
		TargetLang: "zh-Hans",
	}
}

func TestRound55TranslateSharesOneFlightAndUnquotesLLM(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(150 * time.Millisecond) // keep both subscribers in one flight
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"\"Hello\nworld\""}}]}`)
	}))
	defer srv.Close()

	tr := NewTranslator(round55TranslatorConfig(srv.URL))
	ctx := context.Background()
	var wg sync.WaitGroup
	results := make([]string, 2)
	errs := make([]error, 2)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = tr.Translate(ctx, "Hello world", nil, MediaContext{})
		}(i)
	}
	wg.Wait()
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("translate %d: %v", i, errs[i])
		}
		if results[i] != "Hello world" {
			t.Fatalf("translate %d = %q, want unquoted flattened text", i, results[i])
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("shared flight issued %d upstream requests, want 1", got)
	}

	// The successful result is cached; no further requests are made.
	calls.Store(0)
	if got, err := tr.Translate(ctx, "Hello world", nil, MediaContext{}); err != nil || got != "Hello world" {
		t.Fatalf("cached translate = %q %v", got, err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("cached translate issued %d requests", got)
	}
}

func TestRound55TranslateCancelIsSafeAndNotFailureCached(t *testing.T) {
	var fast atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !fast.Load() {
			select {
			case <-time.After(3 * time.Second):
			case <-r.Context().Done():
			}
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
	}))
	defer srv.Close()

	tr := NewTranslator(round55TranslatorConfig(srv.URL))
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := tr.Translate(ctx, "slow text", nil, MediaContext{})
		errCh <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("canceled translate unexpectedly succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled translate did not return")
	}

	// A pre-canceled context returns immediately without any request.
	if _, err := tr.Translate(ctx, "slow text", nil, MediaContext{}); err == nil {
		t.Fatal("pre-canceled translate unexpectedly succeeded")
	}

	// The cancellation was not failure-cached: a fresh call succeeds.
	fast.Store(true)
	fresh := context.Background()
	got, err := tr.Translate(fresh, "slow text", nil, MediaContext{})
	if err != nil {
		t.Fatalf("translate after cancellation: %v", err)
	}
	if got != "OK" {
		t.Fatalf("translate after cancellation = %q", got)
	}
}

func TestRound55TranslateFailureCacheSuppressesRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	tr := NewTranslator(round55TranslatorConfig(srv.URL))
	ctx := context.Background()
	if _, err := tr.Translate(ctx, "failing text", nil, MediaContext{}); err == nil {
		t.Fatal("failing provider unexpectedly succeeded")
	}
	if _, err := tr.Translate(ctx, "failing text", nil, MediaContext{}); err == nil {
		t.Fatal("second call unexpectedly succeeded")
	} else if !strings.Contains(err.Error(), ErrTranslationRecentlyFailed.Error()) {
		t.Fatalf("second call error = %v, want the failure-cache message", err)
	}
}

func TestRound55ProviderRedirectIsNotFollowed(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"hijacked"}}]}`)
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/chat/completions", http.StatusFound)
	}))
	defer redirector.Close()

	cfg := round55TranslatorConfig(redirector.URL)
	tr := NewTranslator(cfg)
	if _, err := tr.Translate(context.Background(), "redirect me", nil, MediaContext{}); err == nil {
		t.Fatal("provider redirect was followed")
	}
}
