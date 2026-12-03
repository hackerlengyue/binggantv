package preview

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeRound54SolidImage(w, h int, c color.RGBA) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func makeRound54JPEGBytes(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, makeRound54SolidImage(w, h, c), &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("jpeg encode: %v", err)
	}
	return buf.Bytes()
}

func appendPNGChunk(dst []byte, typ string, data []byte) []byte {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
	dst = append(dst, lenBuf[:]...)
	dst = append(dst, typ...)
	dst = append(dst, data...)
	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte(typ))
	_, _ = crc.Write(data)
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc.Sum32())
	return append(dst, crcBuf[:]...)
}

func writeLogoHeaderPNG(t *testing.T, path string, w, h uint32) {
	t.Helper()
	raw := []byte("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8
	ihdr[9] = 6
	raw = appendPNGChunk(raw, "IHDR", ihdr)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || format != "png" || cfg.Width != int(w) || cfg.Height != int(h) {
		t.Fatalf("crafted %s header not parseable: cfg=%+v format=%q err=%v", filepath.Base(path), cfg, format, err)
	}
}

// The child receives exactly the same argv and environment as FFmpeg.
func TestMain(m *testing.M) {
	switch os.Getenv("KANKAN_PREVIEW_TEST_FFMPEG") {
	case "capture":
		dir := os.Getenv("KANKAN_PREVIEW_TEST_DIR")
		if err := os.WriteFile(filepath.Join(dir, "argv"), []byte(strings.Join(os.Args[1:], "\x00")), 0600); err != nil {
			panic(err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "sample.jpg"))
		if err != nil {
			panic(err)
		}
		if err := os.WriteFile(os.Args[len(os.Args)-1], data, 0600); err != nil {
			panic(err)
		}
		fmt.Fprintln(os.Stderr, "  Stream #0:0: Video: h264, yuv420p, 1920x1080, 25 fps")
		os.Exit(0)
	case "fail":
		fmt.Fprintln(os.Stderr, "[in#0] cannot open https://viewer:unit-test-credential@origin.example/live?token=unit-test-credential")
		os.Exit(1)
	case "fetch":
		// Behaves like a player: fetch the -i target with the -user_agent and
		// -headers argv values, then produce the sample frame. This lets a test
		// observe what the configured preview request actually delivers upstream.
		dir := os.Getenv("KANKAN_PREVIEW_TEST_DIR")
		if err := os.WriteFile(filepath.Join(dir, "argv"), []byte(strings.Join(os.Args[1:], "\x00")), 0600); err != nil {
			panic(err)
		}
		target, userAgent, headerBlock := previewShimInvocation(os.Args[1:])
		if target == "" {
			panic("preview shim: no -i target")
		}
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			panic(err)
		}
		if userAgent != "" {
			req.Header.Set("User-Agent", userAgent)
		}
		for _, line := range strings.Split(headerBlock, "\r\n") {
			name, value, ok := strings.Cut(line, ": ")
			if !ok {
				continue
			}
			req.Header.Set(name, value)
		}
		resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if err != nil {
			fmt.Fprintln(os.Stderr, "[in#0] shim fetch failed:", err)
			os.Exit(1)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			fmt.Fprintf(os.Stderr, "[in#0] shim fetch status %d\n", resp.StatusCode)
			os.Exit(1)
		}
		data, err := os.ReadFile(filepath.Join(dir, "sample.jpg"))
		if err != nil {
			panic(err)
		}
		if err := os.WriteFile(os.Args[len(os.Args)-1], data, 0600); err != nil {
			panic(err)
		}
		fmt.Fprintln(os.Stderr, "  Stream #0:0: Video: h264, yuv420p, 1920x1080, 25 fps")
		os.Exit(0)
	case "appendfail":
		// Records every invocation (JSON keeps arbitrary argv bytes intact) and
		// exits nonzero, so a grab that falls back to the proxy retry runs FFmpeg
		// twice and both argvs stay observable.
		dir := os.Getenv("KANKAN_PREVIEW_TEST_DIR")
		path := filepath.Join(dir, "argv.json")
		var records [][]string
		if raw, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(raw, &records)
		}
		records = append(records, os.Args[1:])
		raw, err := json.Marshal(records)
		if err != nil {
			panic(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			panic(err)
		}
		fmt.Fprintln(os.Stderr, "[in#0] shim failure")
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// previewShimInvocation extracts the argv values the preview grab passes to
// FFmpeg that a fetch shim must honour.
func previewShimInvocation(args []string) (target, userAgent, headerBlock string) {
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "-i":
			target = args[i+1]
		case "-user_agent":
			userAgent = args[i+1]
		case "-headers":
			headerBlock = args[i+1]
		}
	}
	return target, userAgent, headerBlock
}

func fakePreviewFFmpeg(t *testing.T, action string) string {
	t.Helper()
	t.Setenv("KANKAN_PREVIEW_TEST_FFMPEG", action)
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func setTestDirectorySyncSupport(t *testing.T, supported bool) {
	t.Helper()
	saved := syncDirectoryFn
	syncDirectoryFn = func(string) (bool, error) { return supported, nil }
	t.Cleanup(func() { syncDirectoryFn = saved })
}
