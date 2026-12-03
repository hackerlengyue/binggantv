package player

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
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

	outPath := filepath.Join(tmpDir, "out", "capture.png")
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
	if err == nil || !strings.Contains(err.Error(), "截图超时") {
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
	if err == nil {
		t.Fatal("expected failure error")
	}
	for _, secret := range []string{"supersecretpass", "tok999", "secret-bearer-xyz", "iptv.example.com"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error leaked sensitive token %q: %v", secret, err)
		}
	}
}
