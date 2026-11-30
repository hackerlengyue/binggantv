package preview

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// SecFix-10 preview-side regression coverage: the FFmpeg grabframe argv's
// protocol allowlist and hop-by-hop header filtering, plus the memory cache's
// byte budget.

// previewArgValue returns the value following flag in args.
func previewArgValue(args []string, flag string) (string, bool) {
	idx := slices.Index(args, flag)
	if idx < 0 || idx+1 >= len(args) {
		return "", false
	}
	return args[idx+1], true
}

// captureGrabArgv runs one grab through a recording FFmpeg shim and returns the
// argv it received. The shim writes each argument NUL-terminated so arguments
// containing spaces or newlines survive the round trip.
func captureGrabArgv(t *testing.T, req ThumbnailRequest) ([]string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	dir := t.TempDir()
	argPath := filepath.Join(dir, "argv")
	sampleJPEG := filepath.Join(dir, "sample.jpg")
	if err := os.WriteFile(sampleJPEG, makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 12, G: 90, B: 180, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	shim := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"printf '%s\\000' \"$@\" > " + posixShellQuote(argPath) + "\n" +
		"for last; do :; done\n" +
		"cp " + posixShellQuote(sampleJPEG) + " \"$last\"\n" +
		"echo \"  Stream #0:0: Video: h264, yuv420p, 1920x1080, 25 fps\" >&2\n"
	if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(filepath.Join(dir, "thumbs"), shim, 1, 3*time.Second)
	t.Cleanup(mgr.CancelAll)
	_, _, err := mgr.grabFrameSync(context.Background(), shim, req)

	raw, readErr := os.ReadFile(argPath)
	if readErr != nil {
		t.Fatalf("FFmpeg argv was not recorded (grab error %v): %v", err, readErr)
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00"), err
}

// TestSecFix10GrabRemoteProtocolWhitelist asserts the thumbnail grab cannot be
// steered into a local-file or concat demuxer by a hostile playlist.
func TestSecFix10GrabRemoteProtocolWhitelist(t *testing.T) {
	args, err := captureGrabArgv(t, ThumbnailRequest{
		Key: "remote", StreamURL: "https://origin.example/live/index.m3u8", DisableSystemProxy: true,
	})
	if err != nil {
		t.Fatalf("remote grab failed: %v", err)
	}
	whitelist, ok := previewArgValue(args, "-protocol_whitelist")
	if !ok {
		t.Fatalf("remote grab carries no -protocol_whitelist: %q", args)
	}
	protocols := strings.Split(whitelist, ",")
	for _, forbidden := range []string{"file", "concat", "subfile", "data", "pipe", "fd", "lavfi", "cache"} {
		if slices.Contains(protocols, forbidden) {
			t.Errorf("remote grab whitelist grants %q: %q", forbidden, whitelist)
		}
	}
	for _, required := range []string{"http", "https", "tls", "tcp", "crypto", "rtsp", "rtmp", "udp", "rtp"} {
		if !slices.Contains(protocols, required) {
			t.Errorf("remote grab whitelist is missing %q: %q", required, whitelist)
		}
	}
	// The allowlist must precede -i so FFmpeg applies it to that input.
	whitelistIdx := slices.Index(args, "-protocol_whitelist")
	inputIdx := slices.Index(args, "-i")
	if whitelistIdx < 0 || inputIdx < 0 || whitelistIdx > inputIdx {
		t.Fatalf("-protocol_whitelist is not before -i: %q", args)
	}
}

func TestSecFix10GrabLocalInputGetsFileOnlyWhitelist(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	sample := filepath.Join(t.TempDir(), "still.jpg")
	if err := os.WriteFile(sample, makeRound54JPEGBytes(t, 64, 64, color.RGBA{R: 4, G: 40, B: 90, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	args, err := captureGrabArgv(t, ThumbnailRequest{Key: "local", StreamURL: "file://" + sample})
	if err != nil {
		t.Fatalf("local grab failed: %v", err)
	}
	whitelist, ok := previewArgValue(args, "-protocol_whitelist")
	if !ok || whitelist != "file,pipe" {
		t.Fatalf("local grab whitelist = %q (present %t), want \"file,pipe\"", whitelist, ok)
	}
}

// TestSecFix10GrabDropsHopByHopHeaders asserts hop-by-hop and framing headers
// configured on a channel never reach FFmpeg's -headers argument.
func TestSecFix10GrabDropsHopByHopHeaders(t *testing.T) {
	var b strings.Builder
	writePreviewHeaderBlock(&b, map[string]string{
		"Transfer-Encoding":   "chunked",
		"Content-Length":      "4096",
		"Proxy-Authorization": "Basic {{SECRET_q7tzc4tl}}",
		"Proxy-Connection":    "keep-alive",
		"Connection":          "Upgrade",
		"Keep-Alive":          "timeout=5",
		"TE":                  "trailers",
		"Trailer":             "X-Checksum",
		"Upgrade":             "websocket",
		"Host":                "internal.example",
		"User-Agent":          "should-not-be-here",
		"X-Scoped":            "kept",
	})
	block := b.String()
	for _, leaked := range []string{"Transfer-Encoding", "Content-Length", "Proxy-Authorization",
		"Proxy-Connection", "Connection:", "Keep-Alive", "TE:", "Trailer", "Upgrade", "Host:"} {
		if strings.Contains(block, leaked) {
			t.Errorf("preview header block kept hop-by-hop header %q:\n%s", leaked, block)
		}
	}
	if strings.Contains(block, "User-Agent") {
		t.Errorf("preview header block duplicated -user_agent:\n%s", block)
	}
	if block != "X-Scoped: kept\r\n" {
		t.Errorf("preview header block = %q, want only \"X-Scoped: kept\\r\\n\"", block)
	}
}

func TestSecFix10PreviewHeaderBlockDropsControlBytes(t *testing.T) {
	var b strings.Builder
	writePreviewHeaderBlock(&b, map[string]string{
		"X-Good":   "ok",
		"X-Inject": "value\r\nX-Smuggled: 1",
		"X-Nul":    "value\x00",
		"X-Tail":   "value\r\n",
		"Host: X":  "value",
		"X-Bad\r":  "value",
	})
	block := b.String()
	if block != "X-Good: ok\r\n" {
		t.Fatalf("unexpected preview headers: %q", block)
	}
}

func TestSummarizeFFmpegErrorRedactsCredentials(t *testing.T) {
	const marker = "unit-test-credential"
	for _, stderr := range []string{
		"[tls @ 0123] Cannot open 'https://viewer:" + marker + "@origin.example/live'",
		"[hls @ 0123] Failed to open [https://origin.example/live?token=" + marker + "]",
		"[hls @ 0123] Invalid path [/live?%70assword=" + marker + "]",
		"[hls @ 0123] Invalid path [/live?token=" + marker + "]",
		"[hls @ 0123] Invalid path [/live?password=" + marker + "]",
		"[hls @ 0123] Invalid path [/live?key=" + marker + "]",
		"[hls @ 0123] Invalid path [/live?auth=" + marker + "]",
		"[hls @ 0123] Invalid path [/live?sig=" + marker + "]",
		"[hls @ 0123] Invalid path [/live?secret=" + marker + "]",
	} {
		if got := summarizeFFmpegError(stderr); got == "" || strings.Contains(got, marker) {
			t.Fatalf("expected a redacted diagnostic for %q", stderr)
		}
	}
	const safe = "Unexpected end of stream"
	if got := summarizeFFmpegError(safe + "\n[hls @ 0123] Opening 'https://origin.example/live?token=" + marker + "' for reading\n"); got != safe {
		t.Fatalf("expected the error before FFmpeg's opening line, got %q", got)
	}
	if got := summarizeFFmpegError("prefix" + stderrTruncationMarker + marker + "\n"); got != "" {
		t.Fatal("summary retained a partial diagnostic line containing a credential")
	}
}

func TestGrabFrameErrorRedactsFFmpegStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	shim := filepath.Join(t.TempDir(), "ffmpeg")
	const marker = "unit-test-credential"
	script := "#!/bin/sh\n" +
		"printf '%s\\n' '[in#0] cannot open https://viewer:" + marker + "@origin.example/live?token=" + marker + "' >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(t.TempDir(), shim, 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	_, _, err := mgr.grabFrameSync(t.Context(), shim, ThumbnailRequest{StreamURL: "https://origin.example/live"})
	if err == nil || strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), "cannot open") {
		t.Fatalf("expected a redacted FFmpeg failure, got %v", err)
	}
}

// TestSecFix10ThumbDimensionBounds pins the tightened decode bounds so a crafted
// image header cannot request a large allocation inside image.Decode.
func TestSecFix10ThumbDimensionBounds(t *testing.T) {
	if maxThumbDimension > 4096 {
		t.Errorf("maxThumbDimension = %d, want <= 4096", maxThumbDimension)
	}
	if maxThumbPixels > 8<<20 {
		t.Errorf("maxThumbPixels = %d, want <= %d", maxThumbPixels, 8<<20)
	}
	if maxMemoryThumbBytes <= 0 || maxMemoryThumbBytes > 32<<20 {
		t.Errorf("maxMemoryThumbBytes = %d, want (0, %d]", maxMemoryThumbBytes, 32<<20)
	}

	dir := t.TempDir()
	for _, tc := range []struct {
		name          string
		width, height uint32
		rejected      bool
	}{
		{"over dimension edge", maxThumbDimension + 1, 8, true},
		{"over pixel budget", 4000, 4000, true},
		{"within bounds", 360, 202, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "-")+".png")
			writeLogoHeaderPNG(t, path, tc.width, tc.height)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = decodeBoundedThumb(raw)
			boundErr := err != nil && strings.Contains(err.Error(), "超出限制")
			if tc.rejected && !boundErr {
				t.Fatalf("decodeBoundedThumb(%dx%d) = %v, want a dimension-bound rejection", tc.width, tc.height, err)
			}
			if !tc.rejected && boundErr {
				t.Fatalf("decodeBoundedThumb(%dx%d) rejected a valid size: %v", tc.width, tc.height, err)
			}
		})
	}
}

// TestSecFix10MemoryThumbByteBudget asserts the in-memory thumbnail cache is
// bounded by decoded bytes as well as by entry count, so a few large images
// cannot hold far more memory than the count bound implies.
func TestSecFix10MemoryThumbByteBudget(t *testing.T) {
	mgr := NewManager(t.TempDir(), "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)

	// Each 1000x1000 RGBA image estimates to ~4 MB, so the 32 MiB budget is
	// reached long before the 96-entry count bound.
	big := image.NewRGBA(image.Rect(0, 0, 1000, 1000))
	for i := range 20 {
		mgr.storeMemThumb(fmt.Sprintf("big-%d", i), big, "")
		mgr.mu.Lock()
		entries, bytes := len(mgr.thumbs), mgr.memThumbBytes
		mgr.mu.Unlock()
		if entries > maxMemoryThumbs {
			t.Fatalf("thumbs map grew to %d entries, bound is %d", entries, maxMemoryThumbs)
		}
		if bytes > maxMemoryThumbBytes {
			t.Fatalf("after %d stores the cache holds %d bytes, budget is %d", i+1, bytes, maxMemoryThumbBytes)
		}
		if entries == 0 {
			t.Fatalf("byte budget evicted the newest thumbnail at store %d", i+1)
		}
	}

	// Clearing the cache resets the byte accounting.
	mgr.ClearCache()
	mgr.mu.Lock()
	afterClear := mgr.memThumbBytes
	mgr.mu.Unlock()
	if afterClear != 0 {
		t.Errorf("memThumbBytes after ClearCache = %d, want 0", afterClear)
	}

	// Small thumbnails still fill the cache right up to the count bound: the
	// byte budget must not evict them prematurely.
	small := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for i := range maxMemoryThumbs {
		mgr.storeMemThumb(fmt.Sprintf("small-%d", i), small, "")
	}
	mgr.mu.Lock()
	smallEntries, smallBytes := len(mgr.thumbs), mgr.memThumbBytes
	mgr.mu.Unlock()
	if smallEntries != maxMemoryThumbs {
		t.Fatalf("small-thumbnail cache holds %d entries, want %d (byte budget evicted them early)", smallEntries, maxMemoryThumbs)
	}
	if smallBytes > maxMemoryThumbBytes {
		t.Fatalf("small-thumbnail cache holds %d bytes, budget is %d", smallBytes, maxMemoryThumbBytes)
	}

	// This 16-bit PNG layout passes dimension checks but exceeds the byte cap.
	oversized := &image.NRGBA64{Rect: image.Rect(0, 0, 4096, 1025)}
	mgr.storeMemThumb("oversized", oversized, "")
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	if _, cached := mgr.thumbs["oversized"]; cached || mgr.memThumbBytes != smallBytes {
		t.Fatalf("oversized thumbnail affected the cache: cached=%t bytes=%d", cached, mgr.memThumbBytes)
	}
}

// TestSecFix10ThumbByteEstimateSanity guards the accounting helper itself: an
// image never costs zero, and a nil image costs nothing.
func TestSecFix10ThumbByteEstimateSanity(t *testing.T) {
	if got := thumbEstimateBytes(nil); got != 0 {
		t.Errorf("thumbEstimateBytes(nil) = %d, want 0", got)
	}
	if got := thumbEstimateBytes(image.NewRGBA(image.Rect(0, 0, 0, 0))); got <= 0 {
		t.Errorf("thumbEstimateBytes(empty) = %d, want > 0", got)
	}
	const want = 100 * 50 * 4
	if got := thumbEstimateBytes(image.NewRGBA(image.Rect(0, 0, 100, 50))); got < want {
		t.Errorf("thumbEstimateBytes(100x50 RGBA) = %d, want >= %d", got, want)
	}
	// The estimate is the worst case, so a paletted image must not undershoot
	// the decoded pixel count either.
	pal := image.NewPaletted(image.Rect(0, 0, 100, 50), color.Palette{color.Black, color.White})
	if got := thumbEstimateBytes(pal); got < want {
		t.Errorf("thumbEstimateBytes(100x50 paletted) = %d, want >= %d", got, want)
	}
}

// TestSecFix10SummarizeFFmpegErrorRedactsAllSchemes covers RedTeam-19: FFmpeg
// stderr can carry RTSP, RTMP, SRT and Xtream URLs whose userinfo or path
// segments are credentials. Every scheme must be redacted to scheme://host.
func TestSecFix10SummarizeFFmpegErrorRedactsAllSchemes(t *testing.T) {
	const (
		userCred  = "camuser"
		passCred  = "PASS"
		xtreamPwd = "xtpassProd1"
	)
	cases := []struct {
		name string
		line string
		leak []string
		want string
	}{
		{
			name: "rtsp userinfo and path",
			line: "[rtsp @ 0x1] Could not open rtsp://" + userCred + ":" + passCred + "@10.0.0.5:554/live/ch1",
			leak: []string{passCred, userCred},
			want: "[rtsp @ 0x1] Could not open rtsp://10.0.0.5:554",
		},
		{
			name: "rtmp userinfo",
			line: "[flv @ 0x2] Failed to open rtmp://u:" + passCred + "@h/app/key",
			leak: []string{passCred},
			want: "[flv @ 0x2] Failed to open rtmp://h",
		},
		{
			name: "xtream path credentials",
			line: "[hls @ 0x3] Error opening http://panel.example:8080/live/xtuser/" + xtreamPwd + "/seg1.ts",
			leak: []string{xtreamPwd, "xtuser"},
			want: "[hls @ 0x3] Error opening http://panel.example:8080",
		},
		{
			name: "srt query credentials",
			line: "[srt @ 0x4] Connection failed srt://relay.example:9000?streamid=pub&passphrase=" + xtreamPwd,
			leak: []string{xtreamPwd},
			want: "[srt @ 0x4] Connection failed srt://relay.example:9000",
		},
		{
			name: "https userinfo query and fragment",
			line: "[tls @ 0x5] Cannot open https://viewer:" + passCred + "@origin.example/live?token=" + xtreamPwd + "#frag",
			leak: []string{passCred, xtreamPwd},
			want: "[tls @ 0x5] Cannot open https://origin.example",
		},
		{
			name: "percent-encoded scheme",
			line: "[hls @ 0x6] Invalid path [rtsp%3a%2f%2f" + userCred + "%3a" + passCred + "%4010.0.0.5%3a554%2flive%2fch1]",
			leak: []string{passCred, userCred},
			want: "[hls @ 0x6] Invalid path [rtsp://10.0.0.5:554]",
		},
		{
			name: "two urls on one line",
			line: "[hls @ 0x7] fallback from rtsp://a:" + passCred + "@one.example/s to http://b:" + xtreamPwd + "@two.example/x",
			leak: []string{passCred, xtreamPwd},
			want: "[hls @ 0x7] fallback from rtsp://one.example to http://two.example",
		},
		{
			name: "uppercase IPv6 authority",
			line: "[rtsp @ 0x8] Could not open [RTSP://" + userCred + ":" + passCred + "@[2001:db8::12]:554/live#private-fragment]",
			leak: []string{userCred, passCred, "private-fragment"},
			want: "[rtsp @ 0x8] Could not open [rtsp://[2001:db8::12]:554]",
		},
		{
			name: "punctuation inside URL",
			line: "[hls @ 0x9] Failed to open 'https://panel.example/live/xtuser/a(b)[c]'" + xtreamPwd + "/segment.ts': invalid input",
			leak: []string{"xtuser", xtreamPwd, "segment.ts"},
			want: "[hls @ 0x9] Failed to open 'https://panel.example': invalid input",
		},
		{
			name: "mixed percent-encoded scheme",
			line: "[srt @ 0xa] Cannot open %53%52T:%2F/relay.example:9000?passphrase=" + passCred,
			leak: []string{passCred},
			want: "[srt @ 0xa] Cannot open srt://relay.example:9000",
		},
		{
			name: "encoded URL in query preserves outer authority",
			line: "[tls @ 0xb] Cannot open https://" + userCred + "%2F:" + passCred + "@origin.example/live?next=rtsp%3A%2F%2Fother.example",
			leak: []string{userCred, passCred, "other.example"},
			want: "[tls @ 0xb] Cannot open https://origin.example",
		},
		{
			name: "malformed and empty authorities",
			line: "[rtsp @ 0xc] fallback from rtsp://[broken/" + passCred + " to srt:// or https://:443",
			leak: []string{passCred, "broken"},
			want: "[rtsp @ 0xc] fallback from [URL] to [URL] or [URL]",
		},
		{
			name: "quoted URL with raw whitespace",
			line: "[rtsp @ 0xd] Cannot open 'rtsp://" + userCred + ":broken before'" + passCred + "@origin.example/live' for input",
			leak: []string{userCred, passCred},
			want: "[rtsp @ 0xd] Cannot open '[URL]' for input",
		},
		{
			name: "adjacent quoted URLs",
			line: "[hls @ 0xe] Cannot open 'https://one.example/live/" + passCred + "','srt://two.example?passphrase=" + passCred + "'",
			leak: []string{passCred},
			want: "[hls @ 0xe] Cannot open 'https://one.example','srt://two.example'",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := summarizeFFmpegError(tc.line)
			for _, leak := range tc.leak {
				if strings.Contains(got, leak) {
					t.Fatalf("diagnostic leaked %q: %q", leak, got)
				}
			}
			if got != tc.want {
				t.Fatalf("summarizeFFmpegError(%q) = %q, want %q", tc.line, got, tc.want)
			}
		})
	}
	// The Xtream case must not leak through the whole summarizer pipeline
	// either: the URL sits mid-line, after a log prefix FFmpeg always emits.
	raw := "[hls @ 0x8] Failed to open http://panel.example:8080/live/xtuser/" + xtreamPwd + "/seg1.ts\n"
	if got := summarizeFFmpegError(raw); strings.Contains(got, xtreamPwd) || strings.Contains(got, "xtuser") {
		t.Fatalf("Xtream credentials survived the summary: %q", got)
	}
}
