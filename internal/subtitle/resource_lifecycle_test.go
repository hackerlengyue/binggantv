package subtitle

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestAbandonedTranslationDoesNotOpenCircuitBreaker(t *testing.T) {
	started, respond := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(respond) })
	defer release()
	tr := NewTranslator(TranslatorConfig{Provider: ProviderMTranServer, UseCustomProxy: true})
	tr.customProxyErr = nil
	calls := 0
	tr.customProxyClient = &http.Client{Transport: providerTestTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		status, body := http.StatusOK, `{"result":"translated"}`
		if calls == 1 {
			close(started)
			<-respond
			status, body = http.StatusTooManyRequests, "rate limited"
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: req}, nil
	})}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan error, 1)
	go func() {
		_, err := tr.Translate(ctx, "first", nil, MediaContext{})
		first <- err
	}()
	awaitSignal(t, started, "provider request")
	tr.mu.Lock()
	var call *inFlightCall
	for _, active := range tr.inFlight {
		call = active
	}
	tr.mu.Unlock()
	if call == nil {
		t.Fatal("provider request was not registered")
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoned subscriber returned %v", err)
	}
	release()
	awaitSignal(t, call.done, "abandoned request cleanup")
	if !breakerTripsOn(call.err) {
		t.Fatalf("expected provider rejection after cancellation, got %v", call.err)
	}
	expectTranslation(t, tr, "next", "translated", nil, MediaContext{})
}

func TestASRStderrTailBoundsLargeWrites(t *testing.T) {
	tail := &tailBuffer{limit: 8}
	tail.Write([]byte("previous"))
	input := []byte(strings.Repeat("x", 64<<10) + "last")
	n, err := tail.Write(input)
	if n != len(input) || err != nil || tail.String() != "xxxxlast" {
		t.Fatalf("write = %d, %v, tail = %q", n, err, tail.String())
	}
	if cap(tail.buf) > tail.limit {
		t.Fatalf("tail retained %d bytes for an %d-byte limit", cap(tail.buf), tail.limit)
	}
}

func TestEmptyFinalStartsNewSmoothCaption(t *testing.T) {
	var lines []LiveSubtitleLine
	session := NewLiveASRSession(LiveASRConfig{DisplayMode: DisplayModeSmooth}, func(line LiveSubtitleLine) {
		lines = append(lines, line)
	})
	for _, item := range []struct {
		text  string
		final bool
	}{{"again", false}, {"", true}, {"again", false}} {
		if err := session.FeedCaption(t.Context(), item.text, item.final); err != nil {
			t.Fatal(err)
		}
	}
	if len(lines) != 2 || lines[0].ID == lines[1].ID {
		t.Fatalf("consecutive utterances emitted %+v", lines)
	}
}

func TestRecordedWeightSizeSurvivesLegacyFallback(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "test-model")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	model := filepath.Join(dir, "model.bin")
	if err := os.WriteFile(model, make([]byte, minVerifiedModelWeightBytes+1), 0600); err != nil {
		t.Fatal(err)
	}
	if got := findWhisperModel(root, "test-model"); got != model {
		t.Fatalf("unmarked model = %q", got)
	}
	if err := writeASRCompleteMarker(dir); err != nil {
		t.Fatal(err)
	}
	if got := findWhisperModel(root, "test-model"); got != model {
		t.Fatalf("intact model = %q", got)
	}
	if err := os.Truncate(model, minVerifiedModelWeightBytes); err != nil {
		t.Fatal(err)
	}
	if got := findWhisperModel(root, "test-model"); got != "" {
		t.Fatalf("selected truncated weight %q despite recorded size", got)
	}
}

func TestShortIDModelUpdatePublishesNewWeights(t *testing.T) {
	dir := t.TempDir()
	model := builtinModel(t, "cantonese")
	var payload string
	client := &http.Client{Transport: providerTestTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload))}, nil
	})}
	spec := ASRModelSpec{ID: model.id, Files: []ASRDownloadFile{
		{RelativePath: model.id + "/tokens.txt", URL: "https://models.example/tokens"},
		{RelativePath: model.id + "/model.int8.onnx", URL: "https://models.example/weights"},
	}}
	for i, rootName := range []string{model.id, model.id, model.directory, model.id} {
		payload = fmt.Sprintf("revision-%d", i) + strings.Repeat("w", int(minVerifiedModelWeightBytes))
		spec.Files[0].RelativePath = rootName + "/tokens.txt"
		spec.Files[1].RelativePath = rootName + "/model.int8.onnx"
		if _, err := DownloadASRModel(t.Context(), client, spec, dir); err != nil {
			t.Fatal(err)
		}
		installed := findModelSpec(t, BuiltinASRModelsIn(dir), model.id)
		b, err := os.ReadFile(filepath.Join(installed.LocalPath, "model.int8.onnx"))
		if err != nil || string(b) != payload {
			t.Fatalf("resolved %q after installing %q: %v", b, payload, err)
		}
	}
}

func TestLegacyShortIDModelVersionCanBeUsedAndRemoved(t *testing.T) {
	dir := t.TempDir()
	model := builtinModel(t, "cantonese")
	modelFixture(t, dir, model.id, "tokens.txt", "model.int8.onnx")
	name := model.id + ".v123"
	version := modelFixture(t, dir, name, "tokens.txt", "model.int8.onnx")
	pointer := filepath.Join(dir, model.id+".active")
	if err := os.WriteFile(pointer, []byte(name), 0600); err != nil {
		t.Fatal(err)
	}
	unrelated := modelFixture(t, dir, model.id+".video", "keep")
	active := findModelSpec(t, BuiltinASRModelsIn(dir), model.id)
	if active.LocalPath != version {
		t.Errorf("catalog selected %q, expected %q", active.LocalPath, version)
	}
	if err := DeleteASRModelIn(active, dir); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{pointer, version} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("legacy installation path survived: %s (%v)", path, err)
		}
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Errorf("unrelated directory: %v", err)
	}
}

func TestTranslationBackoffWithConcurrentRequests(t *testing.T) {
	for _, slots := range []int{1, 2} {
		t.Run(fmt.Sprintf("slots=%d", slots), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first, second := make(chan struct{}), make(chan struct{})
				var calls atomic.Int32
				tr := NewTranslator(TranslatorConfig{Provider: ProviderMTranServer, UseCustomProxy: true})
				tr.sem = make(chan struct{}, slots)
				tr.customProxyErr = nil
				tr.customProxyClient = &http.Client{Transport: providerTestTransport(func(req *http.Request) (*http.Response, error) {
					status := http.StatusOK
					switch calls.Add(1) {
					case 1:
						<-first
						status = http.StatusTooManyRequests
					case 2:
						<-second
					}
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"result":"translated"}`)), Request: req}, nil
				})}
				translate := func(line string) <-chan error {
					out := make(chan error, 1)
					go func() {
						_, err := tr.Translate(t.Context(), line, nil, MediaContext{})
						out <- err
					}()
					synctest.Wait()
					return out
				}
				a, b := translate("first"), translate("second")
				close(first)
				err := <-a
				close(second)
				if !breakerTripsOn(err) {
					t.Fatalf("first rejection = %v", err)
				}
				err = <-b
				if slots == 1 && !errors.Is(err, ErrTranslationRecentlyFailed) {
					t.Errorf("queued line = %v", err)
				}
				if slots == 2 && err != nil {
					t.Errorf("in-flight success = %v", err)
				}
				if err := <-translate("third"); !errors.Is(err, ErrTranslationRecentlyFailed) || calls.Load() != int32(slots) {
					t.Errorf("during cooldown: error %v, provider calls %d, want %d", err, calls.Load(), slots)
				}
				time.Sleep(breakerMinBackoff)
				if err := <-translate("third"); err != nil {
					t.Fatalf("after cooldown: %v", err)
				}
			})
		})
	}
}

func TestModelVersionCleanupKeepsNeighboringPaths(t *testing.T) {
	model := builtinModel(t, "cantonese")
	for _, op := range []string{"ASR delete", "punctuation delete", "ASR reinstall"} {
		t.Run(op, func(t *testing.T) {
			root := t.TempDir()
			name := model.directory
			if op == "punctuation delete" {
				name = punctuationModelDirectory
			}
			neighbor := modelFixture(t, root, name+".video", "keep")
			file := filepath.Join(root, name+".v123")
			if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			modelFixture(t, root, name, "model.int8.onnx")
			switch op {
			case "ASR delete":
				if err := DeleteASRModelIn(ASRModelSpec{ID: model.id}, root); err != nil {
					t.Fatal(err)
				}
			case "punctuation delete":
				if err := DeletePunctuationModelIn(root); err != nil {
					t.Fatal(err)
				}
			case "ASR reinstall":
				stage := t.TempDir()
				modelFixture(t, stage, name, "model.int8.onnx", "tokens.txt")
				entries, err := finalizeASRStage(stage, model.id)
				if err != nil {
					t.Fatal(err)
				}
				if err := publishASRStage(root, stage, entries); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range []string{filepath.Join(neighbor, "keep"), file} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("unrelated path removed: %v", err)
				}
			}
		})
	}
}

func TestConcurrentRejectionPreservesLongerRetryAfter(t *testing.T) {
	tr := NewTranslator(TranslatorConfig{Provider: ProviderGoogle})
	rejection := func(delay time.Duration) error {
		return &TranslationRequestError{StatusCode: http.StatusTooManyRequests, RetryAfter: delay}
	}
	tr.recordBreakerLocked(ProviderGoogle, rejection(time.Minute))
	first := tr.breakers[ProviderGoogle].until
	tr.recordBreakerLocked(ProviderGoogle, rejection(time.Second))
	if tr.breakers[ProviderGoogle].until.Before(first) {
		t.Fatalf("overlapping 429 shortened the cooldown by %s", first.Sub(tr.breakers[ProviderGoogle].until))
	}
}

func TestPunctuationDiscoveryIgnoresNeighboringDirectory(t *testing.T) {
	root := t.TempDir()
	modelFixture(t, root, punctuationModelDirectory+".video", "model.int8.onnx")
	if NewPunctuationRestorer(root, "").ModelInstalled() {
		t.Fatal("detected an unrelated directory as a punctuation model")
	}
	modelFixture(t, root, punctuationModelDirectory+".v42", "model.int8.onnx")
	if !NewPunctuationRestorer(root, "").ModelInstalled() {
		t.Fatal("genuine version was skipped")
	}
}

func TestModelManifestWindowsPaths(t *testing.T) {
	if got, ok := cleanASRDownloadPath(`subdir\model.bin`); !ok || got != "subdir/model.bin" {
		t.Fatalf("Windows relative path = %q, %v", got, ok)
	}
	for _, p := range []string{`..\model.bin`, `dir\..\model.bin`, `C:\model.bin`, `\\share\model.bin`, `dir\model.bin:stream`, `dir\model?.bin`, `dir\model.bin.`, `model.bin `} {
		if _, ok := cleanASRDownloadPath(p); ok {
			t.Errorf("accepted invalid model path %q", p)
		}
	}
}

func TestDuplicateModelFileKeepsPreviousInstallation(t *testing.T) {
	root := t.TempDir()
	const name = "custom.bin"
	dst := filepath.Join(root, name)
	if err := os.WriteFile(dst, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: providerTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(strings.Repeat("w", int(minVerifiedModelWeightBytes))))}, nil
	})}
	file := ASRDownloadFile{RelativePath: name, URL: "https://models.example/weights"}
	spec := ASRModelSpec{ID: "custom", Files: []ASRDownloadFile{file, file}}
	if _, err := DownloadASRModel(t.Context(), client, spec, root); !errors.Is(err, os.ErrExist) {
		t.Fatalf("duplicate model entry returned %v", err)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "original" {
		t.Fatalf("prior installation = %q, %v", data, err)
	}
}

func TestASRTarNormalizesEntryBeforeExclusiveCreate(t *testing.T) {
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	for _, entry := range []struct{ name, data string }{
		{`model\tokens.txt`, "first"}, {"model/tokens.txt", "later"},
	} {
		err := w.WriteHeader(&tar.Header{Name: entry.name, Typeflag: tar.TypeReg, Mode: 0600, Size: int64(len(entry.data))})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, entry.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := extractASRTar(&archive, dir, 1<<20); !errors.Is(err, os.ErrExist) {
		t.Fatalf("duplicate entry returned %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "model", "tokens.txt")); err != nil || string(got) != "first" {
		t.Fatalf("first extracted entry = %q, %v", got, err)
	}
}
