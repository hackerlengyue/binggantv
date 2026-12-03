package subtitle

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"binggantv/internal/netx"
)

// SecFix-02: defensive hardening for internal/subtitle. Each test pins one
// hostile input that used to reach a helper, an FFmpeg demuxer, or a parser.

// Reasoning tag literals are assembled from fragments so the test data is never
// rewritten by tooling that treats the raw sequence as markup.
var (
	reasoningOpen  = "<" + "think>"
	reasoningClose = "<" + "/think>"
)

func TestSecHardeningPunctuationRejectsOptionLikeText(t *testing.T) {
	// Trimmed forms only: the helper must never receive a positional value that
	// its CLI parser could read as an option.
	for _, text := range []string{
		"  --help",
		"\t--version",
		"\n--list-commands",
		"\r\n--help",
		" -h",
		"-v",
		"/?",
		"/help",
		"~response.txt",
		"=option",
		"@file",
		"\\flag",
		"payload\x00tail",
		"line\rbreak",
		"line\nbreak",
		"plain caption\n",
		"line\x0bbreak",
		"a & b",
		"x | y",
		"100% sure",
		"`command`",
	} {
		if punctuationCLITextSafe(text) {
			t.Errorf("punctuationCLITextSafe(%q) = true, want false", text)
		}
	}
	for _, text := range []string{"你好世界", "Hello, world!", "Why not?", "括号（测试）", "3:14", "a,b"} {
		if !punctuationCLITextSafe(text) {
			t.Errorf("punctuationCLITextSafe(%q) = false, want true", text)
		}
	}
}

func TestSecHardeningPunctuationSkipsHelperForOptionLikeText(t *testing.T) {
	modelDir := t.TempDir()
	modelFixture(t, modelDir, punctuationModelDirectory, "model.int8.onnx", "tokens.json")
	marker := filepath.Join(t.TempDir(), "punctuation-ran")
	t.Setenv("KANKAN_SEC_PUNCT_RAN", marker)
	cli := executableFixture(t, punctuationCLIName)

	restorer := NewPunctuationRestorer(modelDir, cli)
	for _, input := range []string{
		"  --help", " -h", "\t--version", "\n--list-commands", " /flag", " @file",
		"Hello\rworld", "Hello\nworld", "Hello world\n", "Hello\x00world",
	} {
		if got := restorer.Restore(t.Context(), input, true); got == "" {
			t.Errorf("Restore(%q) dropped the caption", input)
		}
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Errorf("punctuation helper was invoked for unsafe caption text: %v", err)
	}
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if got := restorer.Restore(t.Context(), "Hello world", true); got != "Hello world." {
		t.Errorf("ordinary caption = %q", got)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("ordinary caption did not invoke the configured helper: %v", err)
	}
}

func TestSecHardeningPunctuationRejectsBatchScriptPaths(t *testing.T) {
	for _, name := range []string{"helper.cmd", "helper.BaT", "helper.CMD. ", "helper.bat . ."} {
		if !isBatchScriptPath(name) {
			t.Errorf("isBatchScriptPath(%q) = false", name)
		}
	}
	if isBatchScriptPath("helper.cmd.exe") {
		t.Error("native executable classified as a batch script")
	}
	modelDir := t.TempDir()
	modelFixture(t, modelDir, punctuationModelDirectory, "model.int8.onnx", "tokens.json")
	shim := filepath.Join(t.TempDir(), "helper.CmD")
	if err := os.WriteFile(shim, []byte("@echo off\r\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if inv := NewPunctuationRestorer(modelDir, shim).invocation(); inv.bin != "" {
		t.Fatalf("batch shim was selected as the punctuation helper: %+v", inv)
	}
}

func TestSecHardeningWhisperBatchRejectsUnsafeArgumentsBeforeLaunch(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows batch command construction")
	}
	shim := filepath.Join(t.TempDir(), "whisper.cmd")
	for _, input := range []string{
		"%TEMP%", "audio%TEMP%.wav", "a&b", "a|b", "a^b", "a!b", "a(b)",
		`C:\clips\a&b.wav`, `C:\clips\a"b.wav`,
		"C:\\clips\\a\rb.wav", "C:\\clips\\a\nb.wav", "C:\\clips\\a\x00b.wav",
	} {
		if cmd, err := asrCommandContext(t.Context(), shim, []string{input}); err == nil || cmd != nil {
			t.Errorf("batch command constructed for unsafe input %q", input)
		}
	}
}

func TestSecHardeningValidateFFmpegMediaInputRejectsProtocols(t *testing.T) {
	for _, input := range []string{
		"subfile,,start,0,end,99,,:/etc/passwd",
		"subfile,,start,0,end,100,:file:///tmp/media.wav",
		"subfile:/etc/passwd",
		"SUBFILE:media.wav",
		" Concat:media.wav",
		"\tDATA:text/plain,hi",
		"Crypto:media.wav",
		"concat:/etc/passwd|",
		"concat:http://attacker.test/a.ts|http://attacker.test/b.ts",
		"data:text/plain,hi",
		"cache:file:///etc/passwd",
		"crypto:/etc/passwd",
		"async:/etc/passwd",
		"lavfi:testsrc",
		"fd:3",
		"pipe:0",
		"gopher://attacker.test/",
		"tcp://attacker.test:9",
	} {
		err := validateFFmpegMediaInput(input)
		if err == nil {
			t.Errorf("validateFFmpegMediaInput(%q) = nil, want a protocol rejection", input)
			continue
		}
		if !strings.Contains(err.Error(), "protocol") {
			t.Errorf("validateFFmpegMediaInput(%q) = %v, want a protocol rejection", input, err)
		}
	}

	for _, input := range []string{
		"https://example.test/live.m3u8",
		"http://example.test/live.ts",
		"rtsp://example.test/live",
		"rtsps://example.test/live",
		"rtmp://example.test/live",
		"rtmps://example.test/live",
		"rtp://@239.255.0.1:5004",
		"udp://@239.255.0.1:5004",
		"srt://example.test:9000",
		"mms://example.test/live",
		"mmsh://example.test/live",
		"file:///tmp/movie.mkv",
		"file:/tmp/movie.mkv",
		"/tmp/movie.mkv",
		`C:\Videos\movie.mkv`,
		`C:/Videos/movie.mkv`,
		"/tmp/a:b.mkv",
		"movie.mkv",
	} {
		if err := validateFFmpegMediaInput(input); err != nil {
			t.Errorf("validateFFmpegMediaInput(%q) = %v, want nil", input, err)
		}
	}
}

func TestSecHardeningFFmpegArgsGuardProtocols(t *testing.T) {
	// A remote capture must not be able to reach a local file, a concat list, or
	// a data/cache/subfile demuxer through the URL FFmpeg is given.
	remote := NewLiveASRSession(LiveASRConfig{StreamURL: "https://media.test/live.m3u8"}, nil)
	args, err := remote.audioCaptureArgs()
	if err != nil {
		t.Fatal(err)
	}
	idx := slices.Index(args, "-i")
	if idx < 2 || args[idx-1] != ffmpegNetworkProtocols || args[idx-2] != "-protocol_whitelist" {
		t.Fatalf("remote capture args = %q, want -protocol_whitelist immediately before -i", args)
	}
	protocols := strings.Split(ffmpegNetworkProtocols, ",")
	for _, forbidden := range []string{"file", "concat", "subfile", "data", "cache"} {
		if slices.Contains(protocols, forbidden) {
			t.Errorf("remote protocol whitelist grants %q", forbidden)
		}
	}
	for _, required := range []string{"http", "https", "tls", "tcp", "crypto"} {
		if !slices.Contains(protocols, required) {
			t.Errorf("remote protocol whitelist lacks %q", required)
		}
	}
	for _, input := range []string{"https://media.test/index.m3u8", "udp:239.255.0.1:5004"} {
		if got := ffmpegInputOptionsFor(input); !slices.Equal(got, []string{"-protocol_whitelist", ffmpegNetworkProtocols}) {
			t.Errorf("remote guard for %q = %v", input, got)
		}
	}

	// A local file only needs file access.
	local := NewLiveASRSession(LiveASRConfig{StreamURL: "/tmp/movie.mkv"}, nil)
	args, err = local.audioCaptureArgs()
	if err != nil {
		t.Fatal(err)
	}
	idx = slices.Index(args, "-i")
	if idx < 2 || args[idx-1] != ffmpegLocalProtocols || args[idx-2] != "-protocol_whitelist" {
		t.Fatalf("local capture args = %q, want the local whitelist immediately before -i", args)
	}

	// The insertion helper keeps every pre-existing option adjacent to -i.
	tail := []string{"-re", "-ss", "12.500", "-i", "/tmp/a.mkv", "-f", "s16le", "pipe:1"}
	got := ffmpegInputOptionsAfterPacing([]string{"-protocol_whitelist", ffmpegLocalProtocols}, tail)
	want := []string{"-re", "-ss", "12.500", "-protocol_whitelist", ffmpegLocalProtocols, "-i", "/tmp/a.mkv", "-f", "s16le", "pipe:1"}
	if !slices.Equal(got, want) {
		t.Fatalf("ffmpegInputOptionsAfterPacing = %q, want %q", got, want)
	}
	// And it never leaks into the output options when there is no input.
	if got := ffmpegInputOptionsAfterPacing([]string{"-x"}, []string{"pipe:1"}); !slices.Equal(got, []string{"pipe:1"}) {
		t.Fatalf("ffmpegInputOptionsAfterPacing without -i = %q", got)
	}
}

func TestSecHardeningFFmpegReadsHTTPSWithProtocolGuard(t *testing.T) {
	ffmpeg := ffmpegForTest(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "1\n00:00:01,000 --> 00:00:02,000\nHello over TLS\n")
	}))
	t.Cleanup(server.Close)
	args := []string{"-nostdin", "-v", "error"}
	if runtime.GOOS == "windows" {
		// Schannel uses the Windows trust store. Exercise the HTTPS protocol
		// whitelist against this loopback test server without installing a root.
		args = append(args, "-tls_verify", "0")
	} else {
		ca := filepath.Join(t.TempDir(), "test-ca.pem")
		if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-tls_verify", "1", "-ca_file", ca)
	}
	input, err := validatedFFmpegMediaInput("HTTPS" + strings.TrimPrefix(server.URL, "https") + "/captions.srt")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	args = append(args, ffmpegInputOptionsFor(input)...)
	args = append(args, "-i", input, "-map", "0:s:0", "-f", "webvtt", "pipe:1")
	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	cmd.Env = netx.LocalLoopbackDirectEnv(os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Hello over TLS") {
		t.Fatalf("HTTPS subtitle extraction = %q, %v", out, err)
	}
}

func TestSecHardeningStripThinkBlocksIsLinear(t *testing.T) {
	// The previous implementation lowercased the remaining text on every
	// iteration: 20k unterminated opens scanned ~3 GB of bytes.
	const reps = 20000
	text := "hello" + strings.Repeat(reasoningOpen+"reasoning", reps)
	start := time.Now()
	got := stripThinkBlocks(text)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("stripThinkBlocks took %v for %d repetitions", elapsed, reps)
	}
	equal(t, "unterminated reasoning is dropped", got, "hello")

	// Alternating complete blocks stay linear too, and the kept text is exact.
	var b strings.Builder
	b.WriteString("first")
	for range reps {
		b.WriteString(reasoningOpen + "x" + reasoningClose)
		b.WriteString("y")
	}
	start = time.Now()
	got = stripThinkBlocks(b.String())
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("stripThinkBlocks took %v for %d blocks", elapsed, reps)
	}
	equal(t, "complete blocks are dropped", got, "first"+strings.Repeat("y", reps))

	// A lone close tag resets everything seen so far, exactly as before.
	equal(t, "lone close tag", stripThinkBlocks("hidden "+reasoningClose+"kept"), "kept")
	start = time.Now()
	visible := strings.Repeat("visible", 20000)
	got = stripThinkBlocks(strings.Repeat(reasoningClose, 50000) + visible)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("stripThinkBlocks took %v for unmatched closing tags", elapsed)
	}
	if got != visible {
		t.Fatalf("unmatched closing tags returned %d bytes, want the %d-byte visible caption", len(got), len(visible))
	}
	equal(t, "no reasoning markup", stripThinkBlocks("plain caption"), "plain caption")
}

func TestSecHardeningStripThinkBlocksKeepsOffsetsOnUnicode(t *testing.T) {
	// The output must preserve the original bytes across case-insensitive tags.
	for _, text := range []string{
		"\u0130" + "before" + reasoningOpen + "hidden" + reasoningClose + "after",
		"\u0130demo" + reasoningOpen + "hidden",
		strings.Repeat("\u0130", 8) + reasoningClose + "tail",
	} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("stripThinkBlocks(%q) panicked: %v", text, r)
				}
			}()
			stripThinkBlocks(text)
		}()
	}
	equal(t, "lowercase keeps offsets",
		stripThinkBlocks("\u0130demo"+reasoningOpen+"reasoning"+reasoningClose+"text"),
		"\u0130demotext")
	equal(t, "nested reasoning preserves Unicode",
		stripThinkBlocks("İß<THINK>outside<think>inside</think>outside</THINK>kept"), "İßkept")
	equal(t, "invalid UTF-8 stays byte-exact", stripThinkBlocks("\xffİ<think>x</think>ß"), "\xffİß")
}

func TestSecHardeningParseASSCapsFormatFields(t *testing.T) {
	const columns = 100000
	hugeFormat := "[Events]\nFormat: " + strings.Repeat("Text,", columns) + "Text\n" +
		"Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,hello\n"
	start := time.Now()
	cues := ParseASS(hugeFormat)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("ParseASS with a %d-column Format line took %v", columns, elapsed)
	}
	// The oversized Format line is rejected, so the default layout parses the
	// dialogue instead of a million-field split.
	if len(cues) != 1 || cues[0].Text != "hello" {
		t.Fatalf("cues = %+v, want the dialogue parsed under the default layout", cues)
	}

	if _, ok := splitASSFormat(strings.Repeat("Text,", maxASSFormatFields)); ok {
		t.Fatal("splitASSFormat accepted a Format line wider than maxASSFormatFields")
	}
	names, ok := splitASSFormat("Layer, Start, End, Text")
	if !ok || !slices.Equal(names, []string{"Layer", " Start", " End", " Text"}) {
		t.Fatalf("splitASSFormat = %q, %t", names, ok)
	}
}

func TestSecHardeningFetchSubtitleFromURLStripsCredentialsOnCrossOriginRedirect(t *testing.T) {
	headers := map[string]string{
		"Authorization": "Bearer test-token",
		"Cookie":        "session=test-token",
		"X-Api-Key":     "test-token",
		"User-Agent":    "KanKan/2.0",
	}
	var mu sync.Mutex
	var seen http.Header
	target := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = r.Header.Clone()
		mu.Unlock()
		fmt.Fprint(w, "1\n00:00:01,000 --> 00:00:02,000\nHello\n")
	})
	redirector := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/captions.srt", http.StatusFound)
	})

	cues, err := FetchSubtitleFromURL(t.Context(), redirector.Client(), redirector.URL+"/captions.srt", headers)
	if err != nil || len(cues) != 1 {
		t.Fatalf("FetchSubtitleFromURL = %+v, %v", cues, err)
	}
	mu.Lock()
	for _, header := range []string{"Authorization", "Cookie", "X-Api-Key"} {
		if got := seen.Get(header); got != "" {
			t.Errorf("cross-origin redirect forwarded %s = %q", header, got)
		}
	}
	if got := seen.Get("User-Agent"); got != "KanKan/2.0" {
		t.Errorf("cross-origin redirect dropped the safe User-Agent: %q", got)
	}
	mu.Unlock()

	// A same-origin redirect keeps the credentials.
	same := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start.srt" {
			http.Redirect(w, r, "/captions.srt", http.StatusFound)
			return
		}
		for header, want := range headers {
			if got := r.Header.Get(header); got != want {
				t.Errorf("same-origin redirect sent %s = %q, want %q", header, got, want)
			}
		}
		fmt.Fprint(w, "1\n00:00:01,000 --> 00:00:02,000\nHello\n")
	})
	if _, err := FetchSubtitleFromURL(t.Context(), same.Client(), same.URL+"/start.srt", headers); err != nil {
		t.Fatalf("same-origin FetchSubtitleFromURL: %v", err)
	}
}

func TestSecHardeningASRDownloadRequiresHTTPS(t *testing.T) {
	for _, tc := range []struct {
		url     string
		wantErr bool
	}{
		{"https://download.example.test/model.tar.bz2", false},
		{"HTTPS://download.example.test/model.tar.bz2", false},
		{"http://127.0.0.1:8080/model.tar.bz2", false},
		{"http://localhost:8080/model.tar.bz2", false},
		{"http://[::1]:8080/model.tar.bz2", false},
		{"http://download.example.test/model.tar.bz2", true},
		{"http://10.0.0.5/model.tar.bz2", true},
		{"ftp://download.example.test/model.tar.bz2", true},
		{"file:///etc/passwd", true},
		{"", true},
	} {
		err := checkASRDownloadURL(tc.url)
		if (err != nil) != tc.wantErr {
			t.Errorf("checkASRDownloadURL(%q) = %v, want error %t", tc.url, err, tc.wantErr)
		}
	}

	dir := t.TempDir()
	t.Setenv("KANKAN_ASR_MODEL_DIR", dir)
	insecure := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("insecure download URL was dialed")
	})
	spec := ASRModelSpec{
		ID:          builtinASRModels[0].id,
		Name:        builtinASRModels[0].name,
		DownloadURL: strings.Replace(insecure.URL, "127.0.0.1", "insecure.invalid", 1) + "/model.tar.bz2",
	}
	if _, err := DownloadASRModel(t.Context(), insecure.Client(), spec, dir); err == nil ||
		!strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("DownloadASRModel(insecure URL) = %v, want an HTTPS rejection", err)
	}

	// An HTTPS -> HTTP redirect downgrade is refused as well.
	downgradeTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("downgraded redirect was followed")
	}))
	t.Cleanup(downgradeTarget.Close)
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, downgradeTarget.URL+"/model.tar.bz2", http.StatusFound)
	}))
	t.Cleanup(secure.Close)
	spec.DownloadURL = secure.URL + "/model.tar.bz2"
	_, err := DownloadASRModel(t.Context(), secure.Client(), spec, dir)
	if !errors.Is(err, asrDownloadSchemeError) {
		t.Fatalf("DownloadASRModel(HTTPS downgrade) = %v, want a downgrade rejection", err)
	}

	// A loopback HTTP mirror can upgrade to HTTPS, after which the download
	// must stay on HTTPS for the rest of the redirect chain.
	start := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, secure.URL+"/model.tar.bz2", http.StatusFound)
	})
	spec.DownloadURL = start.URL + "/model.tar.bz2"
	if _, err := DownloadASRModel(t.Context(), secure.Client(), spec, dir); !errors.Is(err, asrDownloadSchemeError) {
		t.Fatalf("DownloadASRModel(HTTP upgrade then downgrade) = %v, want a downgrade rejection", err)
	}
}

// subtitleFramingHeaders are well-formed fields that pass a plain RFC 7230 header check, so the
// source layer forwards them, yet must never reach FFmpeg's -headers: each one reconfigures how
// FFmpeg frames or routes its own request.
func subtitleFramingHeaders() map[string]string {
	return map[string]string{
		"Host":               "evil.example",
		"Content-Length":     "0",
		"Transfer-Encoding":  "chunked",
		"Connection":         "close",
		"Keep-Alive":         "timeout=5",
		"Proxy-Connection":   "keep-alive",
		"Proxy-Authenticate": "Basic realm=media",
		"Te":                 "trailers",
		"Trailer":            "X-Checksum",
		"Upgrade":            "websocket",
		"Expect":             "100-continue",
	}
}

// forbiddenFFmpegHeaderLines are the case-folded "name:" prefixes a -headers block must never
// contain.
var forbiddenFFmpegHeaderLines = []string{"host:", "content-length:", "transfer-encoding:",
	"connection:", "keep-alive:", "proxy-connection:", "proxy-authorization:", "proxy-authenticate:", "te:", "trailer:",
	"upgrade:", "expect:"}

// TestSecHardeningFFmpegHeaderBlockDropsFramingAndInjection pins RedTeam-18 P1. Both FFmpeg
// argument builders used to copy the channel's stored headers into -headers verbatim, so a
// playlist could set Host, Content-Length or Transfer-Encoding and reshape FFmpeg's own request,
// and a value carrying CRLF or NUL could append a header line or truncate FFmpeg's C string.
func TestSecHardeningFFmpegHeaderBlockDropsFramingAndInjection(t *testing.T) {
	for _, name := range []string{
		"host", "Host", "HOST", " content-length", "Transfer-Encoding", "connection",
		"keep-alive", "Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate", "te", "Trailer", "upgrade", "Expect",
	} {
		if !isForbiddenSubtitleFFmpegHeader(name) {
			t.Errorf("isForbiddenSubtitleFFmpegHeader(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"X-Test", "Authorization", "Cookie", "Referer", "User-Agent", "Range"} {
		if isForbiddenSubtitleFFmpegHeader(name) {
			t.Errorf("isForbiddenSubtitleFFmpegHeader(%q) = true, want false", name)
		}
	}

	for _, tc := range []struct{ name, value string }{
		{"X-Ok", "a\r\nInjected: 1"},
		{"X-Ok", "a\nInjected: 1"},
		{"X-Ok", "a\x00b"},
		{"Bad Name", "v"},
		{"X-Bad", "v\x01"},
		{"", "v"},
		{"Host", "evil.example"},
		{"Content-Length", "0"},
	} {
		if _, _, ok := sanitizeSubtitleFFmpegHeader(tc.name, tc.value); ok {
			t.Errorf("sanitizeSubtitleFFmpegHeader(%q, %q) accepted the field", tc.name, tc.value)
		}
	}
	if name, value, ok := sanitizeSubtitleFFmpegHeader(" X-Test\t", " v "); !ok || name != "X-Test" || value != "v" {
		t.Errorf("sanitizeSubtitleFFmpegHeader trimmed to (%q, %q, %v)", name, value, ok)
	}

	// The shared block writer is what both builders call.
	build := func(headers map[string]string, userAgent string) string {
		t.Helper()
		var b strings.Builder
		writeSubtitleFFmpegHeaderBlock(&b, headers, userAgent)
		return b.String()
	}
	mixed := subtitleFramingHeaders()
	mixed["X-Keep"] = "kept"
	mixed["Authorization"] = "Bearer test-token"
	mixed["X-Inject"] = "ok\r\nX-Smuggled: 1"
	mixed["X-Nul"] = "a\x00b"
	mixed["user-agent"] = "HeaderUA"
	block := build(mixed, "KanKan/2.0")
	lowered := strings.ToLower(block)
	for _, forbidden := range forbiddenFFmpegHeaderLines {
		if strings.Contains(lowered, forbidden) {
			t.Errorf("-headers kept %q: %q", forbidden, block)
		}
	}
	if strings.Contains(block, "\x00") {
		t.Errorf("-headers carries a NUL: %q", block)
	}
	for _, dropped := range []string{"X-Smuggled", "X-Inject", "X-Nul", "user-agent"} {
		if strings.Contains(block, dropped) {
			t.Errorf("-headers kept %q: %q", dropped, block)
		}
	}
	for _, kept := range []string{"X-Keep: kept\r\n", "Authorization: Bearer test-token"} {
		if !strings.Contains(block, kept) {
			t.Errorf("-headers dropped %q: %q", kept, block)
		}
	}
	if strings.Contains(strings.ReplaceAll(strings.TrimSuffix(block, "\r\n"), "\r\n", ""), "\n") {
		t.Errorf("-headers is not CRLF-terminated lines: %q", block)
	}
	// Without -user_agent the User-Agent field is forwarded as a plain header line.
	if got := build(map[string]string{"user-agent": "HeaderUA"}, ""); got != "user-agent: HeaderUA\r\n" {
		t.Errorf("User-Agent block without an explicit agent = %q", got)
	}

	args, err := NewLiveASRSession(LiveASRConfig{
		StreamURL: "https://media.test/live.m3u8",
		UserAgent: "KanKan/2.0",
		Headers:   subtitleFramingHeaders(),
	}, nil).audioCaptureArgs()
	if err != nil {
		t.Fatalf("audioCaptureArgs: %v", err)
	}
	// Every framing field alone is enough to produce -headers, so the block must exist and be
	// empty of them: with all of them dropped there is nothing left to write.
	if slices.Contains(args, "-headers") {
		idx := slices.Index(args, "-headers")
		if idx+1 >= len(args) || args[idx+1] != "" {
			t.Fatalf("audioCaptureArgs wrote framing headers into -headers: %q", args)
		}
	}
}

// TestSecHardeningEmbeddedSubtitleHeadersSanitized covers the embedded-caption path: a stored
// framing or credential header must not reach FFmpeg, and a value carrying CRLF is refused
// before FFmpeg is started at all.
func TestSecHardeningEmbeddedSubtitleHeadersSanitized(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv("KANKAN_TEST_ARGS", argsFile)
	ffmpeg := executableFixture(t, "ffmpeg")

	headers := subtitleFramingHeaders()
	headers["Proxy-Authorization"] = "Basic dXNlcjpwYXNz"
	var cues []Cue
	if err := StreamEmbeddedSubtitlesWithOptions(t.Context(), ffmpeg,
		"http://media.test/live.m3u8", "KanKan/2.0", headers, "", true, 0, func(c Cue) {
			cues = append(cues, c)
		}); err != nil {
		t.Fatalf("embedded subtitle extraction: %v", err)
	}
	if len(cues) != 1 {
		t.Fatalf("cues = %+v", cues)
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read captured ffmpeg args: %v", err)
	}
	lines := strings.Split(string(raw), "\x00")
	// A credential header routes the extraction through the same-origin proxy, so no -headers
	// argument is built at all; that is the stronger guarantee and must hold here.
	if idx := slices.Index(lines, "-headers"); idx >= 0 {
		block := ""
		if idx+1 < len(lines) {
			block = strings.ToLower(lines[idx+1])
		}
		for _, forbidden := range forbiddenFFmpegHeaderLines {
			if strings.Contains(block, forbidden) {
				t.Errorf("embedded path forwarded %q to FFmpeg: %q", forbidden, lines)
			}
		}
	}

	// A CRLF value is rejected before FFmpeg starts, so the fixture must not run again.
	if removeErr := os.Remove(argsFile); removeErr != nil && !os.IsNotExist(removeErr) {
		t.Fatal(removeErr)
	}
	if err := StreamEmbeddedSubtitlesWithOptions(t.Context(), ffmpeg, "http://media.test/live.m3u8",
		"", map[string]string{"X-Inject": "ok\r\nX-Smuggled: 1"}, "", true, 0, nil); err == nil {
		t.Fatal("an injected header value must be refused, not forwarded")
	}
	if _, statErr := os.Lstat(argsFile); !os.IsNotExist(statErr) {
		t.Errorf("FFmpeg ran for a header value carrying CRLF: %v", statErr)
	}
}

func TestSecHardeningFFmpegFailureDetailRedactsURLCredentials(t *testing.T) {
	const stream = "https://media.example/live.m3u8"
	const testCredential = "PASS" + "-demo"
	headers := map[string]string{"X-Token": testCredential}
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"RTSP userinfo", "rtsp://camuser:" + testCredential + "@10.0.0.5:554/live/ch1", "rtsp://10.0.0.5:554"},
		{"RTMP stream key", "rtmp://u:" + testCredential + "@media.example/app/private-key", "rtmp://media.example"},
		{"Xtream path", "http://panel.example:8080/live/xtuser/xtpassProd1/seg1.ts?token=private#fragment", "http://panel.example:8080"},
		{"IPv6 authority", "rtsp://camuser:" + testCredential + "@[fd00::1]:554/live/private", "rtsp://[fd00::1]:554"},
		{"encoded scheme separator", "rtsp%3A%2f%2Fcamuser%3APASS-demo%40media.example%2Flive", "[URL]"},
		{"invalid URL", "rtsp://camuser:" + testCredential + "@media.example:invalid/live", "[URL]"},
		{"configured input", stream, "[stream]"},
		{"configured input with query", stream + "?token=" + testCredential, "https://media.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stderr := "[ffmpeg]\nFailed to open (" + tc.raw + "): timeout, X-Token: " + testCredential
			got := ffmpegFailureDetail(stderr, stream, headers)
			for _, secret := range []string{"camuser", "PASS", "xtuser", "xtpassProd1"} {
				if strings.Contains(got, secret) {
					t.Errorf("credential survived redaction: %q", got)
				}
			}
			if want := "[ffmpeg] Failed to open (" + tc.want + "): timeout, X-Token: [redacted]"; got != want {
				t.Errorf("ffmpegFailureDetail = %q, want %q", got, want)
			}
		})
	}
	t.Run("configured input containing punctuation", func(t *testing.T) {
		input := "rtsp://camuser:" + testCredential + "'suffix@media.example/live"
		if got := ffmpegFailureDetail("Failed to open "+input, input, nil); got != "Failed to open [stream]" {
			t.Errorf("ffmpegFailureDetail = %q, want configured input redacted", got)
		}
	})
}

func TestFiniteASRCapturePacesAtPlaybackRate(t *testing.T) {
	cases := []struct {
		name     string
		rate     float64
		wantRate float64
		wantPace []string
	}{
		{"half speed", 0.5, 0.5, []string{"-readrate", "0.5"}},
		{"normal speed", 1, 1, []string{"-re"}},
		{"double speed", 2, 2, []string{"-readrate", "2"}},
		{"zero defaults to normal", 0, 1, []string{"-re"}},
		{"negative defaults to normal", -2, 1, []string{"-re"}},
		{"NaN defaults to normal", math.NaN(), 1, []string{"-re"}},
		{"positive infinity defaults to normal", math.Inf(1), 1, []string{"-re"}},
		{"negative infinity defaults to normal", math.Inf(-1), 1, []string{"-re"}},
		{"low rate clamps to minimum", 1e-9, 0.25, []string{"-readrate", "0.25"}},
		{"high rate clamps to maximum", 1e300, 4, []string{"-readrate", "4"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := LiveASRConfig{
				StreamURL:    "/tmp/movie.mkv",
				PlaybackRate: tc.rate,
			}
			if got := NewLiveASRSession(config, nil).config.PlaybackRate; got != tc.wantRate {
				t.Errorf("configured rate = %v, want %v", got, tc.wantRate)
			}
			// Check argument construction with the raw rate independently of the constructor.
			args, err := (&LiveASRSession{config: config}).audioCaptureArgs()
			if err != nil {
				t.Fatal(err)
			}
			idx := slices.Index(args, "-i")
			if idx < 0 {
				t.Fatalf("capture args lack -i: %q", args)
			}
			input := args[:idx]
			if !slices.Contains(input, tc.wantPace[0]) {
				t.Fatalf("input pacing = %q, want %q", input, tc.wantPace)
			}
			if len(tc.wantPace) > 1 {
				at := slices.Index(input, tc.wantPace[0])
				if at+1 >= len(input) || input[at+1] != tc.wantPace[1] {
					t.Fatalf("pacing value after %q = %q, want %q", tc.wantPace[0], input[at+1:], tc.wantPace[1])
				}
			}
			if tc.wantPace[0] != "-re" && slices.Contains(input, "-re") {
				t.Fatalf("rate %v kept -re alongside -readrate: %q", tc.rate, input)
			}
		})
	}
}
