package subtitle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRound59SherpaASRErrorsStayDistinct(t *testing.T) {
	cases := []struct {
		err    error
		reason string
	}{
		{ErrASRNoActiveModel, "模型未选择"},
		{ErrASRModelDirMissing, "模型目录不存在"},
		{ErrASRTokensMissing, "缺 tokens.txt"},
		{ErrASRMissingModelFiles, "缺少模型权重文件"},
		{ErrASRUnsupportedFamily, "模型类型不支持"},
		{ErrASRRecognizerInitFailed, "模型初始化失败"},
	}
	seen := map[string]bool{}
	for _, tc := range cases {
		if tc.err == nil {
			t.Fatalf("sentinel for %q is nil", tc.reason)
		}
		if got := FormatASRError(tc.err); got != tc.reason {
			t.Errorf("FormatASRError(%v) = %q, want %q", tc.err, got, tc.reason)
		}
		if got := FormatASRError(fmt.Errorf("backend: %w", tc.err)); got != tc.reason {
			t.Errorf("wrapped FormatASRError = %q, want %q", got, tc.reason)
		}
		if seen[tc.reason] {
			t.Errorf("duplicate reason %q", tc.reason)
		}
		seen[tc.reason] = true
	}
	if got := FormatASRError(nil); got != "" {
		t.Errorf("FormatASRError(nil) = %q, want empty", got)
	}
	if got := FormatASRError(errors.New("boom")); got != "boom" {
		t.Errorf("FormatASRError(unknown) = %q, want the original message", got)
	}
}

func TestRound59ASRErrorsMapFromBackend(t *testing.T) {
	dir := t.TempDir()

	assertReason := func(name string, session *LiveASRSession, want string) {
		t.Helper()
		_, _, err := session.acquireBackend()
		if err == nil {
			t.Fatalf("%s: expected a backend error", name)
		}
		if !errors.Is(err, ErrASRBackendUnavailable) {
			t.Fatalf("%s: error %v does not wrap ErrASRBackendUnavailable", name, err)
		}
		if got := FormatASRError(err); got != want {
			t.Fatalf("%s: FormatASRError = %q, want %q (err=%v)", name, got, want, err)
		}
	}

	assertReason("no model selected",
		NewLiveASRSession(LiveASRConfig{ModelDir: dir}, nil), "模型未选择")
	assertReason("model directory missing",
		NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "japanese"}, nil), "模型目录不存在")

	modelFixture(t, dir, "reazonspeech-k2-v2", "encoder.onnx")
	assertReason("tokens missing",
		NewLiveASRSession(LiveASRConfig{ModelDir: dir, ModelID: "japanese"}, nil), "缺 tokens.txt")

	weightsDir := t.TempDir()
	modelFixture(t, weightsDir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30", "tokens.txt")
	assertReason("weights missing",
		NewLiveASRSession(LiveASRConfig{ModelDir: weightsDir, ModelID: "mandarin"}, nil), "缺少模型权重文件")

	// A recognizer-family mismatch between the requested executable and the
	// model runtime is APTV's unsupportedModelFamily branch.
	completeDir := t.TempDir()
	modelFixture(t, completeDir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30", "tokens.txt", "model.int8.onnx")
	offlineBin := filepath.Join(t.TempDir(), "sherpa-onnx-offline")
	if err := os.WriteFile(offlineBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	assertReason("unsupported family",
		NewLiveASRSession(LiveASRConfig{ModelDir: completeDir, ModelID: "mandarin", WhisperBinPath: offlineBin}, nil),
		"模型类型不支持")

	assertReason("recognizer init failed",
		NewLiveASRSession(LiveASRConfig{
			ModelDir:       completeDir,
			ModelID:        "mandarin",
			WhisperBinPath: filepath.Join(t.TempDir(), "missing-sherpa-onnx"),
		}, nil), "模型初始化失败")
}

func TestRound59TranslationErrorCodesAreDistinct(t *testing.T) {
	codes := []TranslationErrorCode{
		TransErrMissingAPIKey,
		TransErrMissingCredentials,
		TransErrInvalidEndpoint,
		TransErrInvalidResponse,
		TransErrRateLimited,
		TransErrGoogleWebRateLimited,
		TransErrTimeout,
		TransErrNetworkError,
		TransErrHTTPStatus,
		TransErrAuthFailed,
		TransErrQuotaExceeded,
		TransErrSystemUnavailable,
	}
	seen := map[TranslationErrorCode]bool{}
	for _, code := range codes {
		if code == "" {
			t.Fatal("empty translation error code")
		}
		if seen[code] {
			t.Errorf("duplicate translation error code %q", code)
		}
		seen[code] = true
	}

	tr := NewTranslator(TranslatorConfig{Provider: ProviderSystem})
	_, err := tr.Translate(t.Context(), "hello", nil, MediaContext{})
	var requestErr *TranslationRequestError
	if !errors.As(err, &requestErr) {
		t.Fatalf("system translation error = %v, want *TranslationRequestError", err)
	}
	equal(t, "system code", requestErr.Code, TransErrSystemUnavailable)
	if !errors.Is(err, ErrSystemTranslationUnavailable) {
		t.Fatalf("system error %v no longer wraps ErrSystemTranslationUnavailable", err)
	}
}

func TestRound59GoogleWebRateLimitError(t *testing.T) {
	t.Run("HTTP 429", func(t *testing.T) {
		server := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"code":429,"message":"Too Many Requests"}}`)
		})
		_, err := requestGoogle(t.Context(), TranslatorConfig{
			Provider: ProviderGoogle, TargetLang: "zh-Hans", EndpointOverride: server.URL,
		}, "hello")
		assertGoogleWebRateLimited(t, err)
	})

	t.Run("HTML block page with HTTP 200", func(t *testing.T) {
		server := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<!DOCTYPE html><html><body>Our systems have detected unusual traffic.</body></html>")
		})
		_, err := requestGoogle(t.Context(), TranslatorConfig{
			Provider: ProviderGoogle, TargetLang: "zh-Hans", EndpointOverride: server.URL,
		}, "hello")
		assertGoogleWebRateLimited(t, err)
	})

	t.Run("propagates through Translator", func(t *testing.T) {
		server := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		})
		tr := NewTranslator(TranslatorConfig{
			Provider: ProviderGoogle, TargetLang: "zh-Hans", EndpointOverride: server.URL,
		})
		_, err := tr.Translate(t.Context(), "hello", nil, MediaContext{})
		assertGoogleWebRateLimited(t, err)
	})
}

func assertGoogleWebRateLimited(t *testing.T, err error) {
	t.Helper()
	var requestErr *TranslationRequestError
	if !errors.As(err, &requestErr) {
		t.Fatalf("error = %v, want *TranslationRequestError", err)
	}
	equal(t, "code", requestErr.Code, TransErrGoogleWebRateLimited)
	equal(t, "provider", requestErr.Provider, ProviderGoogle)
	if !strings.Contains(err.Error(), "rate limited") {
		t.Errorf("rate limit error %q lacks actionable guidance", err)
	}
	for _, leaked := range []string{"hello", "q=hello"} {
		if strings.Contains(err.Error(), leaked) {
			t.Errorf("error %q leaks subtitle text %q", err, leaked)
		}
	}
}

func TestRound59LLMUserMessageAPTVShape(t *testing.T) {
	config := TranslatorConfig{LLMEnableContext: true, LLMMaxContextLines: 2}
	got := llmUserMessage(config, "current", []string{"discard", "old1", "old2"}, MediaContext{
		ChannelName: "CCTV-1", Category: "News", ProgramTitle: "Bulletin",
	})
	want := "Live TV context (reference metadata only):\n" +
		"Channel: CCTV-1\n" +
		"Channel category: News\n" +
		"Current program: Bulletin\n\n" +
		"Previous subtitle context (oldest to newest, for reference only; do not translate these lines):\n" +
		"old1\nold2\n\n" +
		"Current subtitle to translate:\ncurrent"
	equal(t, "full prompt", got, want)

	// LLMEnableContext gates only rule 7 (previous lines); the live TV metadata
	// for rule 8 must survive.
	config.LLMEnableContext = false
	got = llmUserMessage(config, "current", []string{"old1"}, MediaContext{ChannelName: "CCTV-1", Category: "News"})
	want = "Live TV context (reference metadata only):\n" +
		"Channel: CCTV-1\n" +
		"Channel category: News\n\n" +
		"Current subtitle to translate:\ncurrent"
	equal(t, "metadata without history", got, want)

	// No metadata and no history: no empty boilerplate sections.
	got = llmUserMessage(TranslatorConfig{}, "current", nil, MediaContext{})
	equal(t, "bare prompt", got, "Current subtitle to translate:\ncurrent")

	got = llmUserMessage(TranslatorConfig{LLMEnableContext: true, LLMMaxContextLines: 5},
		"current", []string{"  ", ""}, MediaContext{ProgramTitle: "  "})
	equal(t, "blank sections omitted", got, "Current subtitle to translate:\ncurrent")
}

func TestRound59LLMThinkingPayload(t *testing.T) {
	cases := []struct {
		name           string
		model          string
		wantThinking   bool
		wantEnableFlag bool
	}{
		{"anthropic", "claude-sonnet-4-20250514", true, false},
		{"glm", "glm-4.5", true, false},
		{"doubao", "doubao-seed-1.6", true, false},
		{"qwen", "qwen-plus", false, true},
		{"generic", "subtitle-test", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body struct {
				EnableThinking *bool `json:"enable_thinking"`
				Thinking       *struct {
					Type string `json:"type"`
				} `json:"thinking"`
			}
			server := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				decodeRequest(t, r, &body)
				fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
			})
			_, err := requestLLM(t.Context(), TranslatorConfig{
				Provider: ProviderLLM, LLMBaseURL: server.URL, LLMModel: tc.model,
				LLMDisableThinking: true,
			}, "hello")
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantThinking {
				if body.Thinking == nil || body.Thinking.Type != "disabled" {
					t.Errorf("thinking = %+v, want {\"type\":\"disabled\"}", body.Thinking)
				}
			} else if body.Thinking != nil {
				t.Errorf("thinking = %+v, want omitted", body.Thinking)
			}
			if tc.wantEnableFlag {
				if body.EnableThinking == nil || *body.EnableThinking {
					t.Errorf("enable_thinking = %v, want explicit false", body.EnableThinking)
				}
			} else if body.EnableThinking != nil {
				t.Errorf("enable_thinking = %v, want omitted", *body.EnableThinking)
			}
			if body.Thinking != nil && body.EnableThinking != nil {
				t.Error("thinking and enable_thinking must never be sent together")
			}
		})
	}
}

func TestRound59ASRModelCatalogOrderAndFiles(t *testing.T) {
	dir := t.TempDir()
	models := BuiltinASRModelsIn(dir)
	wantOrder := []string{"english", "mandarin", "cantonese", "japanese", "korean", "spanish", "german", "french"}
	if len(models) != len(wantOrder) {
		t.Fatalf("model count = %d, want %d", len(models), len(wantOrder))
	}
	for i, id := range wantOrder {
		equal(t, fmt.Sprintf("model %d", i), models[i].ID, id)
	}
	for _, id := range []string{"cantonese", "japanese", "korean"} {
		spec := findModelSpec(t, models, id)
		if len(spec.Files) == 0 {
			t.Fatalf("%s has no multi-file manifest", id)
		}
		for _, file := range spec.Files {
			if !strings.HasPrefix(file.URL, asrModelCDN) {
				t.Errorf("%s file URL %q is not on the model CDN", id, file.URL)
			}
			if !strings.HasPrefix(file.RelativePath, specDownloadDirectory(t, id)+"/") {
				t.Errorf("%s file path %q is not rooted in the model directory", id, file.RelativePath)
			}
		}
	}
	for _, id := range []string{"english", "mandarin", "spanish", "german", "french"} {
		if files := findModelSpec(t, models, id).Files; len(files) != 0 {
			t.Errorf("%s archive model unexpectedly has %d manifest files", id, len(files))
		}
	}
}

func specDownloadDirectory(t *testing.T, id string) string {
	t.Helper()
	m := builtinModel(t, id)
	return m.directory
}

func TestRound59ASRMultiFileDownloadReportsProgress(t *testing.T) {
	dir := t.TempDir()
	spec := findModelSpec(t, BuiltinASRModelsIn(dir), "cantonese")
	modelDirectory := specDownloadDirectory(t, "cantonese")

	payloads := []struct {
		name string
		data []byte
	}{
		{"model.int8.onnx", bytes.Repeat([]byte("w"), 4096)},
		{"tokens.txt", []byte("0 <blk>\n1 你\n")},
	}
	var requested []string
	server := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		requested = append(requested, name)
		for _, payload := range payloads {
			if name == payload.name {
				_, _ = w.Write(payload.data)
				return
			}
		}
		http.NotFound(w, r)
	})

	files := make([]ASRDownloadFile, 0, len(payloads))
	var totalSize int64
	for _, payload := range payloads {
		sum := sha256.Sum256(payload.data)
		files = append(files, ASRDownloadFile{
			URL:          server.URL + "/" + payload.name,
			RelativePath: modelDirectory + "/" + payload.name,
			Size:         int64(len(payload.data)),
			SHA256:       hex.EncodeToString(sum[:]),
		})
		totalSize += int64(len(payload.data))
	}
	spec.Files = files

	var progress []ASRDownloadProgress
	installedDir, err := DownloadASRModelWithProgress(t.Context(), server.Client(), spec, dir, func(p ASRDownloadProgress) {
		progress = append(progress, p)
	})
	if err != nil {
		t.Fatalf("DownloadASRModelWithProgress: %v", err)
	}
	if installedDir != dir {
		t.Errorf("installed dir = %q, want %q", installedDir, dir)
	}
	if !slices.Equal(requested, []string{"model.int8.onnx", "tokens.txt"}) {
		t.Errorf("download order = %v, want manifest order", requested)
	}

	if len(progress) < 3 {
		t.Fatalf("progress events = %+v, want at least downloading/extracting/installed", progress)
	}
	equal(t, "first status", progress[0].Status, ASRStatusDownloading)
	equal(t, "last status", progress[len(progress)-1].Status, ASRStatusInstalled)
	equal(t, "last fraction", progress[len(progress)-1].Fraction, 1.0)
	equal(t, "last bytes done", progress[len(progress)-1].BytesDone, totalSize)
	equal(t, "last bytes total", progress[len(progress)-1].BytesTotal, totalSize)
	sawExtracting := false
	previousFraction := progress[0].Fraction
	for _, event := range progress {
		if event.Status == ASRStatusExtracting {
			sawExtracting = true
		}
		if event.Fraction < previousFraction {
			t.Fatalf("progress fraction went backwards: %+v", progress)
		}
		previousFraction = event.Fraction
	}
	if !sawExtracting {
		t.Fatalf("progress never reported extracting: %+v", progress)
	}

	for _, payload := range payloads {
		path := filepath.Join(dir, modelDirectory, payload.name)
		data, readErr := os.ReadFile(path)
		if readErr != nil || !bytes.Equal(data, payload.data) {
			t.Fatalf("installed %s = %d bytes, %v; want %d bytes", path, len(data), readErr, len(payload.data))
		}
	}
	if !findModelSpec(t, BuiltinASRModelsIn(dir), "cantonese").Installed {
		t.Fatal("multi-file model is not reported as installed")
	}
}

func TestRound59ASRMultiFileDownloadRejectsBadChecksum(t *testing.T) {
	dir := t.TempDir()
	spec := findModelSpec(t, BuiltinASRModelsIn(dir), "cantonese")
	modelDirectory := specDownloadDirectory(t, "cantonese")

	server := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("w"), 2048))
	})
	spec.Files = []ASRDownloadFile{{
		URL:          server.URL + "/model.int8.onnx",
		RelativePath: modelDirectory + "/model.int8.onnx",
		Size:         2048,
		SHA256:       strings.Repeat("0", 64),
	}}

	var last ASRDownloadProgress
	_, err := DownloadASRModelWithProgress(t.Context(), server.Client(), spec, dir, func(p ASRDownloadProgress) {
		last = p
	})
	if err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("checksum mismatch error = %v", err)
	}
	equal(t, "error status", last.Status, ASRStatusError)
	if _, statErr := os.Lstat(filepath.Join(dir, modelDirectory)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("checksum failure published the model: %v", statErr)
	}
	if findModelSpec(t, BuiltinASRModelsIn(dir), "cantonese").Installed {
		t.Fatal("checksum failure left the model marked installed")
	}
}

func TestRound59ProviderNetworkErrorCodes(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		server := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(200 * time.Millisecond)
		})
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		_, err := providerHTTP(ctx, http.MethodGet, server.URL, nil, nil)
		var requestErr *TranslationRequestError
		if !errors.As(err, &requestErr) || requestErr.Code != TransErrTimeout {
			t.Fatalf("timeout error = %v, want TransErrTimeout", err)
		}
	})

	t.Run("network", func(t *testing.T) {
		closed := testServer(t, func(w http.ResponseWriter, r *http.Request) {})
		closedURL := closed.URL
		closed.Close()
		_, err := providerHTTP(t.Context(), http.MethodGet, closedURL, nil, nil)
		var requestErr *TranslationRequestError
		if !errors.As(err, &requestErr) || requestErr.Code != TransErrNetworkError {
			t.Fatalf("network error = %v, want TransErrNetworkError", err)
		}
		if strings.Contains(err.Error(), closedURL) {
			t.Fatalf("network error leaks the endpoint URL: %v", err)
		}
	})

	t.Run("invalid endpoint", func(t *testing.T) {
		_, err := providerHTTP(t.Context(), http.MethodGet, "ftp://example.test", nil, nil)
		var requestErr *TranslationRequestError
		if !errors.As(err, &requestErr) || requestErr.Code != TransErrInvalidEndpoint {
			t.Fatalf("invalid endpoint error = %v, want TransErrInvalidEndpoint", err)
		}
	})
}

func TestRound59FetchSubtitleFromURL(t *testing.T) {
	const vtt = "WEBVTT\n\n00:00:01.000 --> 00:00:02.500\nHello\n"
	server := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/captions.vtt" {
			if got := r.Header.Get("User-Agent"); got != "KanKan/2.0" {
				t.Errorf("User-Agent = %q, want forwarded value", got)
			}
		}
		switch r.URL.Path {
		case "/captions.vtt":
			w.Header().Set("Content-Type", "text/vtt")
			fmt.Fprint(w, vtt)
		case "/captions.srt":
			fmt.Fprint(w, "1\n00:00:03,000 --> 00:00:04,000\nWorld\n")
		case "/huge.srt":
			_, _ = w.Write(bytes.Repeat([]byte("x"), maxURLSubtitleBytes+1))
		default:
			http.NotFound(w, r)
		}
	})

	cues, err := FetchSubtitleFromURL(t.Context(), server.Client(), server.URL+"/captions.vtt", map[string]string{"User-Agent": "KanKan/2.0"})
	wantVTT := []Cue{{Start: time.Second, End: 2500 * time.Millisecond, Text: "Hello"}}
	if err != nil || !slices.Equal(cues, wantVTT) {
		t.Fatalf("WebVTT cues = %+v, %v; want %+v", cues, err, wantVTT)
	}

	cues, err = FetchSubtitleFromURL(t.Context(), server.Client(), server.URL+"/captions.srt", nil)
	wantSRT := []Cue{{Start: 3 * time.Second, End: 4 * time.Second, Text: "World"}}
	if err != nil || !slices.Equal(cues, wantSRT) {
		t.Fatalf("SRT cues = %+v, %v; want %+v", cues, err, wantSRT)
	}

	if _, err := FetchSubtitleFromURL(t.Context(), server.Client(), server.URL+"/huge.srt", nil); err == nil || !strings.Contains(err.Error(), "8 MiB") {
		t.Fatalf("oversized subtitle error = %v", err)
	}
	if _, err := FetchSubtitleFromURL(t.Context(), server.Client(), server.URL+"/missing.srt", nil); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("missing subtitle error = %v", err)
	}
	if _, err := FetchSubtitleFromURL(t.Context(), server.Client(), "ftp://example.test/captions.srt", nil); err == nil {
		t.Fatal("non-HTTP subtitle URL was accepted")
	}
}
