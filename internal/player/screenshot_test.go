package player

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func makeValidTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 12, G: 180, B: 240, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestPublishScreenshotPNGFallsBackToExclusiveCopy(t *testing.T) {
	dir := t.TempDir()
	staged := filepath.Join(dir, "staged.png")
	dest := filepath.Join(dir, "output.png")
	frame := makeValidTestPNG(t)
	if err := os.WriteFile(staged, frame, 0o600); err != nil {
		t.Fatal(err)
	}

	linkUnsupported := func(string, string) error { return errors.ErrUnsupported }
	if err := publishScreenshotPNG(t.Context(), staged, dest, linkUnsupported); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(dest); err != nil || !bytes.Equal(data, frame) {
		t.Fatalf("copied screenshot differs from staging file: %v", err)
	}
	if err := os.WriteFile(dest, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, linkErr := range []error{errors.ErrUnsupported, os.ErrExist} {
		link := func(string, string) error { return linkErr }
		if err := publishScreenshotPNG(t.Context(), staged, dest, link); !errors.Is(err, os.ErrExist) {
			t.Fatalf("collision with link error %v: got %v, want os.ErrExist", linkErr, err)
		}
	}
	if data, err := os.ReadFile(dest); err != nil || string(data) != "existing" {
		t.Fatalf("collision modified existing file: %q, %v", data, err)
	}

	incomplete := filepath.Join(dir, "incomplete.png")
	if err := publishScreenshotPNG(t.Context(), dir, incomplete, linkUnsupported); err == nil {
		t.Fatal("copying from a directory succeeded")
	}
	if _, err := os.Stat(incomplete); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed copy left a destination: %v", err)
	}
}

func TestPublishScreenshotPNGInRootSameRootFallbackAndCrossRoot(t *testing.T) {
	primaryDir := t.TempDir()
	stageDir := filepath.Join(primaryDir, ".kankan-shot-unit")
	if err := os.Mkdir(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	frame := makeValidTestPNG(t)
	if err := os.WriteFile(filepath.Join(stageDir, "native.png"), frame, 0o600); err != nil {
		t.Fatal(err)
	}

	dirRoot, err := os.OpenRoot(primaryDir)
	if err != nil {
		t.Fatal(err)
	}
	defer dirRoot.Close()
	stageRoot, err := dirRoot.OpenRoot(".kankan-shot-unit")
	if err != nil {
		t.Fatal(err)
	}
	defer stageRoot.Close()

	if err := ValidateScreenshotPNGInRoot(stageRoot, "native.png"); err != nil {
		t.Fatalf("ValidateScreenshotPNGInRoot valid PNG: %v", err)
	}

	// Same-root hard link succeeds and collision returns os.ErrExist.
	relSrc := filepath.Join(".kankan-shot-unit", "native.png")
	if err := PublishScreenshotPNGInRoot(t.Context(), stageRoot, "native.png", dirRoot, "linked.png", relSrc); err != nil {
		t.Fatalf("same-root publish failed: %v", err)
	}
	if err := PublishScreenshotPNGInRoot(t.Context(), stageRoot, "native.png", dirRoot, "linked.png", relSrc); !errors.Is(err, os.ErrExist) {
		t.Fatalf("collision error = %v, want os.ErrExist", err)
	}

	// Fallback exclusive copy when hard link is unsupported.
	linkUnsupported := func(string, string) error { return errors.ErrUnsupported }
	if err := publishScreenshotPNGInRoot(t.Context(), stageRoot, "native.png", dirRoot, "copied.png", relSrc, linkUnsupported); err != nil {
		t.Fatalf("same-root copy fallback failed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(primaryDir, "copied.png")); err != nil || !bytes.Equal(data, frame) {
		t.Fatalf("copied PNG mismatch: err=%v", err)
	}

	// Cross-root publication (fallback directory) copies cleanly and detects collisions.
	fallbackDir := t.TempDir()
	fallbackRoot, err := os.OpenRoot(fallbackDir)
	if err != nil {
		t.Fatal(err)
	}
	defer fallbackRoot.Close()
	if err := PublishScreenshotPNGInRoot(t.Context(), stageRoot, "native.png", fallbackRoot, "fallback.png", ""); err != nil {
		t.Fatalf("cross-root publish failed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(fallbackDir, "fallback.png")); err != nil || !bytes.Equal(data, frame) {
		t.Fatalf("cross-root PNG mismatch: err=%v", err)
	}
	if err := PublishScreenshotPNGInRoot(t.Context(), stageRoot, "native.png", fallbackRoot, "fallback.png", ""); !errors.Is(err, os.ErrExist) {
		t.Fatalf("cross-root collision error = %v, want os.ErrExist", err)
	}
}

func TestCaptureScreenshotWithFFmpegLocalFileProvenanceBlocked(t *testing.T) {
	localFile := filepath.Join(t.TempDir(), "sample.mp4")
	if err := os.WriteFile(localFile, []byte("not-a-real-mp4"), 0o644); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(t.TempDir(), "shot.png")
	err := CaptureScreenshotWithFFmpeg(context.Background(), ScreenshotFallbackOptions{
		URL:            localFile,
		AllowLocalFile: false,
	}, outPath)
	if err == nil || !strings.Contains(err.Error(), "本地文件路径") {
		t.Fatalf("expected local file provenance rejection, got: %v", err)
	}
}

func TestCaptureScreenshotWithFFmpegProxyRejectsNonHTTPDirectFallback(t *testing.T) {
	outPath := filepath.Join(t.TempDir(), "shot.png")
	err := CaptureScreenshotWithFFmpeg(context.Background(), ScreenshotFallbackOptions{
		URL:      "rtsp://example.com:554/live",
		ProxyURL: "http://127.0.0.1:7890",
	}, outPath)
	if err == nil || !strings.Contains(err.Error(), "禁止回退直连") {
		t.Fatalf("expected proxy non-HTTP direct fallback block, got: %v", err)
	}
}

func TestCaptureScreenshotWithFFmpegSuccessTimeoutAndRedaction(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub ffmpeg test runs on unix")
	}

	tmpDir := t.TempDir()
	samplePNG := makeValidTestPNG(t)
	fixturePNG := filepath.Join(tmpDir, "fixture.png")
	if err := os.WriteFile(fixturePNG, samplePNG, 0o644); err != nil {
		t.Fatal(err)
	}
	argsLog := filepath.Join(tmpDir, "args.txt")

	// 1. Success stub: records argv and copies valid PNG to the last argument.
	okScript := filepath.Join(tmpDir, "ffmpeg-ok.sh")
	scriptBody := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > \"" + argsLog + "\"\n" +
		"for last; do :; done\n" +
		"cp \"" + fixturePNG + "\" \"$last\"\n"
	if err := os.WriteFile(okScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Chdir(tmpDir)
	outPath := filepath.Join("-capture:output", "capture.png")
	err := CaptureScreenshotWithFFmpeg(context.Background(), ScreenshotFallbackOptions{
		FFmpegPath:  okScript,
		URL:         "rtsp://example.com:554/stream",
		RTSPOverTCP: true,
		SeekSec:     12.5,
		Timeout:     3 * time.Second,
	}, outPath)
	if err != nil {
		t.Fatalf("CaptureScreenshotWithFFmpeg failed: %v", err)
	}
	if err := ValidateScreenshotPNGFile(outPath); err != nil {
		t.Fatalf("ValidateScreenshotPNGFile failed: %v", err)
	}
	loggedArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	argText := string(loggedArgs)
	args := strings.Split(strings.TrimSuffix(argText, "\n"), "\n")
	if dest := args[len(args)-1]; !filepath.IsAbs(dest) || filepath.Base(filepath.Dir(dest)) != filepath.Dir(outPath) {
		t.Fatalf("unsafe FFmpeg output argument: %q", dest)
	}
	for _, want := range []string{"-rtsp_transport", "-ss", "12.500", "-protocol_whitelist", "-frames:v", "1", "-vcodec", "png"} {
		if !strings.Contains(argText, want) {
			t.Errorf("expected ffmpeg arg %q in %q", want, argText)
		}
	}

	// 2. Timeout stub: hangs until killed by process-group timeout.
	hangScript := filepath.Join(tmpDir, "ffmpeg-hang.sh")
	if err := os.WriteFile(hangScript, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = CaptureScreenshotWithFFmpeg(context.Background(), ScreenshotFallbackOptions{
		FFmpegPath: hangScript,
		URL:        "rtsp://example.com:554/stream",
		Timeout:    180 * time.Millisecond,
	}, filepath.Join(tmpDir, "timeout.png"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected timeout error, got: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("timeout took too long to reap process group: %v", elapsed)
	}

	// 3. Error redaction stub: emits credentials & URLs on stderr.
	failScript := filepath.Join(tmpDir, "ffmpeg-fail.sh")
	failBody := "#!/bin/sh\n" +
		"echo 'Authorization: Bearer secret-bearer-xyz' >&2\n" +
		"echo 'http://alice:supersecretpass@iptv.example.com/live/ch1.m3u8?token=tok999: Server returned 403 Forbidden' >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(failScript, []byte(failBody), 0o755); err != nil {
		t.Fatal(err)
	}
	err = CaptureScreenshotWithFFmpeg(context.Background(), ScreenshotFallbackOptions{
		FFmpegPath: failScript,
		URL:        "rtsp://alice:supersecretpass@iptv.example.com/live/ch1?token=tok999",
		Timeout:    3 * time.Second,
	}, filepath.Join(tmpDir, "fail.png"))
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected a redacted stderr diagnostic with a typed exit cause, got %v", err)
	}
	for _, secret := range []string{"supersecretpass", "tok999", "secret-bearer-xyz", "iptv.example.com"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error leaked sensitive token %q: %v", secret, err)
		}
	}
}

func TestCaptureScreenshotValidatesCompleteBoundedPNG(t *testing.T) {
	valid := makeValidTestPNG(t)
	oversized := bytes.Clone(valid)
	// Rewrite IHDR width and its CRC so DecodeConfig can read the large dimensions.
	binary.BigEndian.PutUint32(oversized[16:20], screenshotMaxPNGDimension+1)
	binary.BigEndian.PutUint32(oversized[29:33], crc32.ChecksumIEEE(oversized[12:29]))
	for _, tc := range []struct {
		name string
		data []byte
		want error
	}{
		{"valid", valid, nil},
		{"truncated after signature", valid[:9], ErrScreenshotInvalidPNG},
		{"missing IEND", valid[:len(valid)-12], ErrScreenshotInvalidPNG},
		{"trailing bytes", append(bytes.Clone(valid), 1), ErrScreenshotInvalidPNG},
		{"oversized IHDR", oversized, ErrScreenshotInvalidPNG},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "shot.png")
			if err := os.WriteFile(path, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			if got := ValidateScreenshotPNGFile(path); !errors.Is(got, tc.want) {
				t.Fatalf("ValidateScreenshotPNGFile = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCaptureScreenshotFFmpegRetriesWithGuardedInputOnStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX FFmpeg stub")
	}
	dir := t.TempDir()
	logFile := filepath.Join(dir, "inputs")
	fixture := filepath.Join(dir, "fixture.png")
	if err := os.WriteFile(fixture, makeValidTestPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHOT_INPUT_LOG", logFile)
	t.Setenv("SHOT_FIXTURE", fixture)
	script := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
while [ "$1" != "-i" ]; do shift; done
input="$2"
printf '%s\n' "$input" >> "$SHOT_INPUT_LOG"
case "$input" in
	*/proxy/*) for last; do :; done; /bin/cp "$SHOT_FIXTURE" "$last" ;;
	*) echo 'HTTP response rejected by fixture' >&2; exit 7 ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	const target = "http://127.0.0.1:18080/frame.m3u8"
	out := filepath.Join(dir, "shot.png")
	if err := CaptureScreenshotWithFFmpeg(t.Context(), ScreenshotFallbackOptions{
		FFmpegPath: script, URL: target, DisableSystemProxy: true,
	}, out); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	inputs := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(inputs) != 2 || inputs[0] != target || !strings.Contains(inputs[1], "/proxy/") {
		t.Fatalf("unexpected FFmpeg input sequence: %v", inputs)
	}
}

func TestCaptureScreenshotFFmpegKeepsRefererInsideProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX FFmpeg stub")
	}
	dir := t.TempDir()
	argsLog, fixture := filepath.Join(dir, "args"), filepath.Join(dir, "fixture.png")
	if err := os.WriteFile(fixture, makeValidTestPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHOT_ARGS_LOG", argsLog)
	t.Setenv("SHOT_FIXTURE", fixture)
	script := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
printf '%s\n' "$@" > "$SHOT_ARGS_LOG"
for last; do :; done
/bin/cp "$SHOT_FIXTURE" "$last"
`), 0o700); err != nil {
		t.Fatal(err)
	}

	// This loopback input alone would allow direct FFmpeg access.
	const target = "http://127.0.0.1:18080/frame.mp4"
	const referer = "https://player.example.test/watch?session=screenshot-fixture"
	if err := CaptureScreenshotWithFFmpeg(t.Context(), ScreenshotFallbackOptions{
		FFmpegPath: script, URL: target, Referer: referer, DisableSystemProxy: true,
	}, filepath.Join(dir, "shot.png")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	args := string(data)
	if !strings.Contains(args, "/proxy/") || strings.Contains(args, target) || strings.Contains(args, referer) {
		t.Fatalf("FFmpeg should receive the local proxy URL without Referer, args = %q", args)
	}
}

func TestCaptureScreenshotFFmpegRejectsUnsupportedInputBeforeLaunching(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX FFmpeg stub")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "ffmpeg")
	marker := filepath.Join(dir, "launched")
	t.Setenv("SHOT_MARKER", marker)
	if err := os.WriteFile(script, []byte("#!/bin/sh\n: > \"$SHOT_MARKER\"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	opts := ScreenshotFallbackOptions{FFmpegPath: script, AllowLocalFile: true}
	for _, target := range []string{"tcp://fixture.example:1234", "tls://fixture.example:1234", "httpproxy://fixture.example:1234", "-"} {
		t.Run(target, func(t *testing.T) {
			opts.URL = target
			err := CaptureScreenshotWithFFmpeg(t.Context(), opts, filepath.Join(dir, "shot.png"))
			var exitErr *exec.ExitError
			if err == nil || errors.As(err, &exitErr) {
				t.Fatalf("unsupported input reached the FFmpeg stub: %v", err)
			}
		})
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("FFmpeg ran for an unsupported input: %v", err)
	}
}

func TestCaptureScreenshotFFmpegUsesOwnedProcessGroupAndDoesNotReplace(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("requires Unix process group observation")
	}
	dir := t.TempDir()
	fixture := filepath.Join(dir, "fixture.png")
	ids := filepath.Join(dir, "ids")
	if err := os.WriteFile(fixture, makeValidTestPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHOT_FIXTURE", fixture)
	t.Setenv("SHOT_PROCESS_IDS", ids)
	script := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
{ printf '%s ' "$$"; ps -o pgid= -p "$$"; } > "$SHOT_PROCESS_IDS"
for last; do :; done
/bin/cp "$SHOT_FIXTURE" "$last"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "shot.png")
	if err := os.WriteFile(out, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := CaptureScreenshotWithFFmpeg(t.Context(), ScreenshotFallbackOptions{
		FFmpegPath: script, URL: "rtsp://fixture.example/frame", DisableSystemProxy: true,
	}, out)
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("publication error = %v, want os.ErrExist", err)
	}
	if got, err := os.ReadFile(out); err != nil || string(got) != "existing" {
		t.Fatalf("FFmpeg replaced the destination: %q, %v", got, err)
	}
	data, err := os.ReadFile(ids)
	if err != nil {
		t.Fatal(err)
	}
	if fields := strings.Fields(string(data)); len(fields) != 2 || fields[0] == fields[1] {
		t.Fatalf("FFmpeg process group should be anchored by a separate owner, got PID and PGID %q", data)
	}
}

func TestCaptureScreenshotFFmpegOpensAuthorizedFilePathLiterally(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX FFmpeg stub")
	}
	dir := t.TempDir()
	input := filepath.Join(dir, "video 100%.mp4")
	fixture := filepath.Join(dir, "fixture.png")
	if err := os.WriteFile(fixture, makeValidTestPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHOT_EXPECTED_INPUT", input)
	t.Setenv("SHOT_FIXTURE", fixture)
	script := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
while [ "$1" != "-i" ]; do shift; done
[ "$2" = "$SHOT_EXPECTED_INPUT" ] || exit 8
for last; do :; done
/bin/cp "$SHOT_FIXTURE" "$last"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := CaptureScreenshotWithFFmpeg(t.Context(), ScreenshotFallbackOptions{
		FFmpegPath: script, URL: input, AllowLocalFile: true,
	}, filepath.Join(dir, "shot.png")); err != nil {
		t.Fatal(err)
	}
}
