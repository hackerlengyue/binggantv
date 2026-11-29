package preview

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/source"
)

// Round 56 preview hardening: FFmpeg argv/input validation, bounded image
// decoding, temp-file lifecycle, cache bounds, and race coverage. Every
// fixture is a local POSIX shell script — no external network access and no
// dependency on /Applications/APTV.app.

func waitForRound56File(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", filepath.Base(path))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitRound56InFlightDrained(t *testing.T, mgr *Manager, keys ...string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		mgr.mu.Lock()
		busy := false
		for _, k := range keys {
			if _, ok := mgr.inFlight[k]; ok {
				busy = true
			}
		}
		mgr.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for in-flight jobs to drain: %v", keys)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func assertRound56NoTempFiles(t *testing.T, cacheDir string) {
	t.Helper()
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("ReadDir(%s): %v", cacheDir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") || strings.HasPrefix(e.Name(), "kankan-thumb-") {
			t.Fatalf("leaked temp thumbnail file %s in %s", e.Name(), cacheDir)
		}
	}
}

func posixShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// writeRound56FakeFFmpeg creates a POSIX fake ffmpeg. Behavior:
//   - every invocation records "invoked" into invokedPath;
//   - with waitRelease set, it blocks until releasePath exists (startedPath
//     is written first so tests get a deterministic "process is running"
//     handshake);
//   - unless garbage is set, it copies sampleJPEG into the LAST argv element
//     (the output path) and prints a 1920x1080 Input stream line on stderr;
//     with garbage set it writes undecodable bytes instead.
func writeRound56FakeFFmpeg(t *testing.T, path, invokedPath, startedPath, releasePath, sampleJPEG string, waitRelease, garbage bool) {
	t.Helper()
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	if invokedPath != "" {
		b.WriteString("printf 'invoked' > " + posixShellQuote(invokedPath) + "\n")
	}
	if startedPath != "" {
		b.WriteString("printf 'started' > " + posixShellQuote(startedPath) + "\n")
	}
	if waitRelease {
		b.WriteString("while [ ! -f " + posixShellQuote(releasePath) + " ]; do sleep 0.02; done\n")
	}
	b.WriteString("for last; do :; done\n")
	if garbage {
		b.WriteString("printf 'definitely-not-a-jpeg-or-png' > \"$last\"\n")
	} else {
		b.WriteString("cp " + posixShellQuote(sampleJPEG) + " \"$last\"\n")
		b.WriteString("echo \"Input #0, hls, from 'http://example.test/live.m3u8':\" >&2\n")
		b.WriteString("echo \"  Stream #0:0: Video: h264, yuv420p, 1920x1080, 25 fps\" >&2\n")
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestRound56ValidateFFmpegMediaInput(t *testing.T) {
	valid := []string{
		"http://example.test/live.ts",
		"HTTPS://example.test/live.m3u8",
		"rtsp://cam.local:554/stream",
		"rtmp://server/app/play",
		"rtp://@239.255.0.1:5004",
		"udp://@239.255.0.1:5004",
		"/tmp/movie collection/main.mp4",
		"file:///tmp/movie.mp4",
		"file:///-prefixed-inside-path.mp4", // leading dash only after the slash, safe argv
		"C:\\Videos\\a.mp4",
		"\\\\nas\\share\\clip.mkv",
		// POSIX filenames may legally contain control characters; bare local
		// paths must keep working.
		"/tmp/weird\nname.mp4",
		" -leading-space.mp4", // first argv byte is a space, not a dash
	}
	for _, in := range valid {
		if err := validateFFmpegMediaInput(in); err != nil {
			t.Errorf("validateFFmpegMediaInput(%q) = %v, want nil", in, err)
		}
	}
	invalid := []string{
		"",
		"   ",
		"\t",
		"-dash.mp4",
		"-i",
		"--option",
		"http://example.test/a\r\nb",
		"http://example.test/a\nb",
		"rtsp://cam/x\x00y",
		"-http://example.test/x.ts",
	}
	for _, in := range invalid {
		if err := validateFFmpegMediaInput(in); err == nil {
			t.Errorf("validateFFmpegMediaInput(%q) = nil, want error", in)
		}
	}
}

func TestRound56GrabRejectsInjectionBeforeFFmpeg(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "thumbs")
	invoked := filepath.Join(dir, "invoked")
	sampleJPEG := filepath.Join(dir, "sample.jpg")
	if err := os.WriteFile(sampleJPEG, makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 10, G: 120, B: 220, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeFF := filepath.Join(dir, "ffmpeg")
	writeRound56FakeFFmpeg(t, fakeFF, invoked, "", "", sampleJPEG, false, false)

	mgr := NewManager(cacheDir, fakeFF, 1, 3*time.Second)
	defer mgr.CancelAll()

	cases := []struct {
		name string
		req  ThumbnailRequest
		want string // expected error substring ("" = must succeed)
	}{
		{
			name: "header_crlf_rejected",
			req: ThumbnailRequest{
				Key: "inj-crlf", StreamURL: "http://example.test/x.ts",
				Headers:            map[string]string{"X-Evil": "value\r\nX-Smuggled: 1"},
				DisableSystemProxy: true,
			},
			want: "预览请求配置无效",
		},
		{
			name: "header_nul_rejected",
			req: ThumbnailRequest{
				Key: "inj-nul", StreamURL: "http://example.test/x.ts",
				Headers:            map[string]string{"X-Evil": "value\x00"},
				DisableSystemProxy: true,
			},
			want: "预览请求配置无效",
		},
		{
			name: "user_agent_crlf_rejected",
			req: ThumbnailRequest{
				Key: "inj-ua", StreamURL: "http://example.test/x.ts",
				UserAgent: "UA\r\nX-Smuggled: 1", DisableSystemProxy: true,
			},
			want: "预览请求配置无效",
		},
		{
			name: "referer_crlf_rejected",
			req: ThumbnailRequest{
				Key: "inj-ref", StreamURL: "http://example.test/x.ts",
				Referer: "http://example.test/\r\nX-Smuggled: 1", DisableSystemProxy: true,
			},
			want: "预览请求配置无效",
		},
		{
			name: "leading_dash_input_rejected",
			req:  ThumbnailRequest{Key: "inj-dash", StreamURL: "-maybe-an-option.mp4"},
			want: "预览输入无效",
		},
		{
			name: "url_cr_rejected",
			req:  ThumbnailRequest{Key: "inj-cr", StreamURL: "http://example.test/a\rb"},
			want: "预览输入无效",
		},
		{
			name: "url_lf_rejected",
			req:  ThumbnailRequest{Key: "inj-lf", StreamURL: "http://example.test/a\nb"},
			want: "预览输入无效",
		},
		{
			name: "url_nul_rejected",
			req:  ThumbnailRequest{Key: "inj-urlnul", StreamURL: "http://example.test/a\x00b"},
			want: "预览输入无效",
		},
		{
			name: "rtsp_with_proxy_unsupported",
			req: ThumbnailRequest{
				Key: "inj-rtsp-proxy", StreamURL: "rtsp://example.test/cam",
				ProxyURL: "http://127.0.0.1:9",
			},
			want: "暂不支持",
		},
		{
			name: "http_proxy_invalid_chars_rejected",
			req: ThumbnailRequest{
				Key: "inj-proxy", StreamURL: "http://example.test/x.ts",
				ProxyURL: "http://bad proxy:8080", DisableSystemProxy: true,
			},
			want: "预览代理配置无效",
		},
		{
			name: "local_file_url_still_works",
			req:  ThumbnailRequest{Key: "pos-local", StreamURL: "file://" + sampleJPEG},
			want: "",
		},
		{
			name: "http_direct_with_benign_header_still_works",
			req: ThumbnailRequest{
				Key: "pos-http", StreamURL: "http://example.test/live.ts",
				Headers: map[string]string{"X-Ok": "1"}, DisableSystemProxy: true,
			},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(invoked)
			img, outPath, err := mgr.grabFrameSync(context.Background(), fakeFF, tc.req)
			if tc.want != "" {
				if err == nil {
					t.Fatalf("expected failure containing %q, got success img=%v", tc.want, img != nil)
				}
				if !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
				}
				if img != nil || outPath != "" {
					t.Fatalf("failed grab must not return image/path: img=%v path=%q", img != nil, outPath)
				}
				if _, statErr := os.Stat(invoked); statErr == nil {
					t.Fatal("FFmpeg was invoked despite rejected input")
				}
				assertRound56NoTempFiles(t, cacheDir)
				return
			}
			if err != nil || img == nil {
				t.Fatalf("valid input rejected: err=%v img=%v", err, img != nil)
			}
			if _, statErr := os.Stat(invoked); statErr != nil {
				t.Fatal("FFmpeg was not invoked for valid input")
			}
			// Commit the temp file the sync API hands back and verify the
			// full success path leaves no temp behind.
			mgr.storeMemThumb(tc.req.Key, img, outPath)
			if _, ok := mgr.GetThumbnail(tc.req.Key); !ok {
				t.Fatalf("GetThumbnail(%q) missing after successful grab", tc.req.Key)
			}
			if label, ok := mgr.GetResolution(tc.req.Key); !ok || label != "1080P" {
				t.Fatalf("GetResolution(%q) = (%q, %v), want (1080P, true)", tc.req.Key, label, ok)
			}
			assertRound56NoTempFiles(t, cacheDir)
		})
	}
}

func TestRound56ParseFFmpegVideoResolutionEdges(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
		w, h   int
	}{
		{
			name: "crlf_line_endings_parse",
			stderr: "Input #0, hls, from 'http://x/live.m3u8':\r\n" +
				"  Stream #0:0: Video: h264, yuv420p, 1920x1080, 25 fps\r\n" +
				"Stream mapping:\r\n" +
				"  Stream #0:0 -> #0:0\r\n" +
				"Output #0, image2:\r\n" +
				"  Stream #0:0: Video: mjpeg, yuvj420p, 360x202\r\n",
			w: 1920, h: 1080,
		},
		{
			name: "audio_only_mapping_falls_back_to_first_video",
			stderr: "Input #0, mpegts, from 'x.ts':\n" +
				"  Stream #0:0[0x100]: Video: h264, yuv420p, 1920x1080, 25 fps\n" +
				"  Stream #0:1[0x101]: Audio: aac, 48000 Hz, stereo\n" +
				"Stream mapping:\n" +
				"  Stream #0:1 -> #0:0\n",
			w: 1920, h: 1080,
		},
		{
			name: "secondary_output_mapping_uses_filter_id",
			stderr: "Input #0, matroska, from 'multi.mkv':\n" +
				"  Stream #0:0: Video: h264, yuv420p, 160x96, 25 fps\n" +
				"  Stream #0:1: Video: h264, yuv420p, 640x360, 25 fps\n" +
				"Stream mapping:\n" +
				"  Stream #0:0 -> #1:0\n",
			w: 160, h: 96,
		},
		{
			name: "primary_output_beats_filter_mapping",
			stderr: "Input #0, matroska, from 'multi.mkv':\n" +
				"  Stream #0:0: Video: h264, yuv420p, 160x96, 25 fps\n" +
				"  Stream #0:1: Video: h264, yuv420p, 640x360, 25 fps\n" +
				"Stream mapping:\n" +
				"  Stream #0:1 -> #0:0 (h264 (native) -> mjpeg (native))\n" +
				"  Stream #0:0 -> scale:default\n",
			w: 640, h: 360,
		},
		{
			name: "dimensions_below_minimum_rejected",
			stderr: "Input #0, mp4:\n" +
				"  Stream #0:0: Video: h264, yuv420p, 8x8, 25 fps\n",
			w: 0, h: 0,
		},
		{
			name: "dimensions_above_maximum_rejected",
			stderr: "Input #0, mp4:\n" +
				"  Stream #0:0: Video: h264, yuv420p, 20000x20000, 25 fps\n",
			w: 0, h: 0,
		},
		{
			name: "press_line_ends_mapping_section_falls_back",
			stderr: "Input #0, hls:\n" +
				"  Stream #0:0: Video: h264, yuv420p, 1280x720, 25 fps\n" +
				"Stream mapping:\n" +
				"  Press [q] to stop, [?] for help\n" +
				"  Stream #0:0 -> #0:0\n",
			w: 1280, h: 720,
		},
		{
			name: "duplicate_input_stream_first_dims_win",
			stderr: "Input #0, mp4:\n" +
				"  Stream #0:0: Video: h264, yuv420p, 160x96, 25 fps\n" +
				"  Stream #0:0: Video: h264, yuv420p, 3840x2160, 25 fps\n",
			w: 160, h: 96,
		},
		{
			name:   "empty_and_whitespace_stderr",
			stderr: "   \n\n  \n",
			w:      0, h: 0,
		},
		{
			name: "mapping_stream_without_video_entry_ignored",
			stderr: "Input #0, mpegts:\n" +
				"  Stream #0:0: Video: hevc, yuv420p10le, 3840x2160, 50 fps\n" +
				"Stream mapping:\n" +
				"  Stream #0:9 -> #0:0\n",
			w: 3840, h: 2160,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotW, gotH := parseFFmpegVideoResolution(tc.stderr)
			if gotW != tc.w || gotH != tc.h {
				t.Fatalf("parseFFmpegVideoResolution = (%d, %d), want (%d, %d)", gotW, gotH, tc.w, tc.h)
			}
		})
	}
}

func TestRound56DecodeBoundedThumbGuard(t *testing.T) {
	dir := t.TempDir()

	t.Run("valid_jpeg_decodes", func(t *testing.T) {
		img, err := decodeBoundedThumb(makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 5, G: 90, B: 160, A: 255}))
		if err != nil || img == nil {
			t.Fatalf("decodeBoundedThumb(valid) = (%v, %v)", img, err)
		}
	})

	t.Run("truncated_jpeg_rejected", func(t *testing.T) {
		raw := makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 5, G: 90, B: 160, A: 255})
		if _, err := decodeBoundedThumb(raw[:30]); err == nil {
			t.Fatal("truncated jpeg decoded without error")
		}
	})

	t.Run("garbage_rejected", func(t *testing.T) {
		if _, err := decodeBoundedThumb([]byte("definitely not an image")); err == nil {
			t.Fatal("garbage decoded without error")
		}
	})

	t.Run("empty_rejected", func(t *testing.T) {
		if _, err := decodeBoundedThumb(nil); err == nil {
			t.Fatal("empty input decoded without error")
		}
	})

	t.Run("huge_png_header_rejected_before_decode", func(t *testing.T) {
		bomb := filepath.Join(dir, "bomb.png")
		writeLogoHeaderPNG(t, bomb, 30000, 30000)
		raw, err := os.ReadFile(bomb)
		if err != nil {
			t.Fatal(err)
		}
		_, err = decodeBoundedThumb(raw)
		if err == nil {
			t.Fatal("30000x30000 PNG header accepted")
		}
		if !strings.Contains(err.Error(), "超出限制") {
			t.Fatalf("expected dimension-bound error, got: %v", err)
		}
	})

	t.Run("just_over_dimension_bound_rejected", func(t *testing.T) {
		over := filepath.Join(dir, "over.png")
		writeLogoHeaderPNG(t, over, 8193, 8)
		raw, err := os.ReadFile(over)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = decodeBoundedThumb(raw); err == nil || !strings.Contains(err.Error(), "超出限制") {
			t.Fatalf("expected dimension-bound error, got: %v", err)
		}
	})

	t.Run("in_bounds_header_still_reaches_decoder", func(t *testing.T) {
		// Header within every bound but with no pixel data: must reach
		// image.Decode and fail there, proving the guard only rejects
		// out-of-bounds headers rather than everything unusual.
		headOnly := filepath.Join(dir, "headonly.png")
		writeLogoHeaderPNG(t, headOnly, 6000, 5000)
		raw, err := os.ReadFile(headOnly)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = decodeBoundedThumb(raw); err == nil {
			t.Fatal("header-only PNG decoded without error")
		}
	})

	t.Run("GetThumbnail_rejects_planted_bomb_file", func(t *testing.T) {
		mgr := NewManager(dir, "", 1, time.Second)
		writeLogoHeaderPNG(t, mgr.diskPath("planted-bomb"), 30000, 30000)
		if err := os.WriteFile(mgr.diskPath("planted-garbage"), []byte("not an image at all"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mgr.diskPath("planted-good"), makeRound54JPEGBytes(t, 8, 8, color.RGBA{R: 200, G: 20, B: 20, A: 255}), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"planted-bomb", "planted-garbage", "planted-good"} {
			registerDiskThumbForTest(t, mgr, key)
		}
		if _, ok := mgr.GetThumbnail("planted-bomb"); ok {
			t.Fatal("planted bomb thumbnail was accepted")
		}
		if _, ok := mgr.GetThumbnail("planted-garbage"); ok {
			t.Fatal("garbage thumbnail was accepted")
		}
		img, ok := mgr.GetThumbnail("planted-good")
		if !ok || img == nil {
			t.Fatal("valid planted thumbnail failed to load")
		}
	})
}

func TestRound56CancelTimeoutAndDecodeErrorCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}

	t.Run("context_cancel_removes_temp", func(t *testing.T) {
		dir := t.TempDir()
		cacheDir := filepath.Join(dir, "thumbs")
		started := filepath.Join(dir, "started")
		release := filepath.Join(dir, "release")
		sample := filepath.Join(dir, "sample.jpg")
		if err := os.WriteFile(sample, makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 7, G: 70, B: 130, A: 255}), 0o644); err != nil {
			t.Fatal(err)
		}
		fakeFF := filepath.Join(dir, "ffmpeg")
		writeRound56FakeFFmpeg(t, fakeFF, "", started, release, sample, true, false)

		mgr := NewManager(cacheDir, fakeFF, 1, 3*time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		type grabResult struct {
			img  image.Image
			path string
			err  error
		}
		done := make(chan grabResult, 1)
		go func() {
			img, p, err := mgr.grabFrameSync(ctx, fakeFF, ThumbnailRequest{Key: "cancel-me", StreamURL: "http://example.test/x.ts"})
			done <- grabResult{img, p, err}
		}()
		waitForRound56File(t, started)
		cancel()
		select {
		case res := <-done:
			if res.err == nil || res.img != nil {
				t.Fatalf("cancelled grab returned (%v, %v)", res.img != nil, res.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for cancelled grab")
		}
		assertRound56NoTempFiles(t, cacheDir)
	})

	t.Run("timeout_removes_temp", func(t *testing.T) {
		dir := t.TempDir()
		cacheDir := filepath.Join(dir, "thumbs")
		fakeFF := filepath.Join(dir, "ffmpeg")
		script := "#!/bin/sh\nsleep 3\n"
		if err := os.WriteFile(fakeFF, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		mgr := NewManager(cacheDir, fakeFF, 1, 2*time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		img, path, err := mgr.grabFrameSync(ctx, fakeFF, ThumbnailRequest{Key: "timeout-me", StreamURL: "http://example.test/x.ts"})
		if err == nil || img != nil || path != "" {
			t.Fatalf("timed-out grab returned (%v, %q, %v)", img != nil, path, err)
		}
		assertRound56NoTempFiles(t, cacheDir)
	})

	t.Run("decode_error_removes_temp", func(t *testing.T) {
		dir := t.TempDir()
		cacheDir := filepath.Join(dir, "thumbs")
		fakeFF := filepath.Join(dir, "ffmpeg")
		writeRound56FakeFFmpeg(t, fakeFF, "", "", "", "", false, true)
		mgr := NewManager(cacheDir, fakeFF, 1, 3*time.Second)
		img, _, err := mgr.grabFrameSync(context.Background(), fakeFF, ThumbnailRequest{Key: "decode-me", StreamURL: "http://example.test/x.ts"})
		if err == nil || img != nil {
			t.Fatalf("garbage output decoded: img=%v err=%v", img != nil, err)
		}
		if !strings.Contains(err.Error(), "解码预览图失败") {
			t.Fatalf("expected decode failure, got: %v", err)
		}
		assertRound56NoTempFiles(t, cacheDir)
	})

	t.Run("ffmpeg_exit_error_removes_temp", func(t *testing.T) {
		dir := t.TempDir()
		cacheDir := filepath.Join(dir, "thumbs")
		fakeFF := filepath.Join(dir, "ffmpeg")
		script := "#!/bin/sh\necho 'stream unavailable' >&2\nexit 1\n"
		if err := os.WriteFile(fakeFF, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		mgr := NewManager(cacheDir, fakeFF, 1, 3*time.Second)
		if _, _, err := mgr.grabFrameSync(context.Background(), fakeFF, ThumbnailRequest{Key: "fail-me", StreamURL: "http://example.test/x.ts"}); err == nil {
			t.Fatal("failing ffmpeg reported success")
		}
		assertRound56NoTempFiles(t, cacheDir)
	})

	t.Run("missing_ffmpeg_no_temp_created", func(t *testing.T) {
		if FindFFmpeg("") != "" {
			t.Skip("system ffmpeg present: FindFFmpeg falls back to it, missing-tool path unreachable")
		}
		dir := t.TempDir()
		cacheDir := filepath.Join(dir, "thumbs")
		mgr := NewManager(cacheDir, filepath.Join(dir, "does-not-exist"), 1, 3*time.Second)
		_, _, err := mgr.grabFrameSync(context.Background(), filepath.Join(dir, "does-not-exist"), ThumbnailRequest{Key: "noff", StreamURL: "http://example.test/x.ts"})
		if err == nil || !strings.Contains(err.Error(), "未找到 ffmpeg") {
			t.Fatalf("expected missing-ffmpeg error, got: %v", err)
		}
		assertRound56NoTempFiles(t, cacheDir)
	})

	t.Run("manager_cancel_all_cleans_active_job_temp", func(t *testing.T) {
		dir := t.TempDir()
		cacheDir := filepath.Join(dir, "thumbs")
		started := filepath.Join(dir, "started")
		release := filepath.Join(dir, "release")
		sample := filepath.Join(dir, "sample.jpg")
		if err := os.WriteFile(sample, makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 9, G: 60, B: 120, A: 255}), 0o644); err != nil {
			t.Fatal(err)
		}
		fakeFF := filepath.Join(dir, "ffmpeg")
		writeRound56FakeFFmpeg(t, fakeFF, "", started, release, sample, true, false)
		mgr := NewManager(cacheDir, fakeFF, 1, 3*time.Second)

		var fired atomic.Bool
		mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
			Key: "active", StreamURL: "http://example.test/x.ts", Force: true,
		}, func(ThumbnailResult) { fired.Store(true) })
		waitForRound56File(t, started)
		mgr.CancelAll()
		waitRound56InFlightDrained(t, mgr, "active")
		if fired.Load() {
			t.Fatal("callback fired for a job cancelled by CancelAll")
		}
		assertRound56NoTempFiles(t, cacheDir)
	})
}

func TestRound56QueuedParentContextCancelNeverRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "thumbs")
	started1 := filepath.Join(dir, "job1-started")
	release := filepath.Join(dir, "release")
	marker2 := filepath.Join(dir, "job2-ran")
	sample := filepath.Join(dir, "sample.jpg")
	if err := os.WriteFile(sample, makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 12, G: 80, B: 140, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeFF := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *url1*)\n" +
		"    printf 'started' > " + posixShellQuote(started1) + "\n" +
		"    while [ ! -f " + posixShellQuote(release) + " ]; do sleep 0.02; done\n" +
		"    for last; do :; done\n" +
		"    cp " + posixShellQuote(sample) + " \"$last\"\n" +
		"    exit 0\n" +
		"    ;;\n" +
		"  *url2*) printf 'ran' > " + posixShellQuote(marker2) + "; exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(fakeFF, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cacheDir, fakeFF, 1, 5*time.Second)
	defer mgr.CancelAll()

	job1Done := make(chan ThumbnailResult, 1)
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key: "k1", StreamURL: "http://example.test/url1.ts", Force: true,
	}, func(res ThumbnailResult) { job1Done <- res })
	waitForRound56File(t, started1) // job1 now provably holds the only slot

	var job2Done atomic.Bool
	job2Ctx, cancelJob2 := context.WithCancel(context.Background())
	mgr.RequestThumbnail(job2Ctx, ThumbnailRequest{
		Key: "k2", StreamURL: "http://example.test/url2.ts", Force: true,
	}, func(ThumbnailResult) { job2Done.Store(true) })

	// Cancel job2 while it is queued, then let job1 finish so the semaphore
	// slot frees up — the queue select then has BOTH cases ready, and only
	// the post-acquire re-check guarantees the cancelled job never runs.
	cancelJob2()
	if err := os.WriteFile(release, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}

	select {
	case res := <-job1Done:
		if res.Err != nil || res.Image == nil {
			t.Fatalf("job1 failed: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for job1 success")
	}
	waitRound56InFlightDrained(t, mgr, "k1", "k2")

	if _, err := os.Stat(marker2); err == nil {
		t.Fatal("parent-cancelled queued job2 executed FFmpeg")
	}
	if job2Done.Load() {
		t.Fatal("parent-cancelled queued job2 invoked callback")
	}
	if _, ok := mgr.GetThumbnail("k1"); !ok {
		t.Fatal("job1 success was not committed")
	}
	assertRound56NoTempFiles(t, cacheDir)
}

func TestRound56ResolutionAndThumbVersionBounds(t *testing.T) {
	mgr := NewManager(t.TempDir(), "", 1, 2*time.Second)

	for i := 0; i < maxResolutionEntries+120; i++ {
		mgr.SetResolution(fmt.Sprintf("res-%d", i), 1920, 1080)
	}
	mgr.mu.Lock()
	resCount := len(mgr.resolutions)
	mgr.mu.Unlock()
	if resCount > maxResolutionEntries {
		t.Fatalf("resolutions map grew to %d entries, bound is %d", resCount, maxResolutionEntries)
	}
	if _, ok := mgr.GetResolution(fmt.Sprintf("res-%d", maxResolutionEntries+119)); !ok {
		t.Fatal("most recently stored resolution label was lost")
	}

	img := makeRound54SolidImage(4, 4, color.RGBA{R: 90, G: 20, B: 160, A: 255})
	for i := 0; i < maxThumbVersionEntries+100; i++ {
		mgr.storeMemThumb(fmt.Sprintf("tv-%d", i), img, "")
	}
	mgr.mu.Lock()
	verCount := len(mgr.thumbVer)
	thumbCount := len(mgr.thumbs)
	mgr.mu.Unlock()
	if verCount > maxThumbVersionEntries {
		t.Fatalf("thumbVer map grew to %d entries, bound is %d", verCount, maxThumbVersionEntries)
	}
	if thumbCount > maxMemoryThumbs {
		t.Fatalf("thumbs map grew to %d entries, bound is %d", thumbCount, maxMemoryThumbs)
	}

	// A disk thumbnail must still reload after the version map has been reset
	// wholesale (epoch bump): the epoch guard declines stale commits without
	// breaking fresh loads.
	if err := os.WriteFile(mgr.diskPath("reload-key"), makeRound54JPEGBytes(t, 8, 8, color.RGBA{R: 30, G: 200, B: 90, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	registerDiskThumbForTest(t, mgr, "reload-key")
	got, ok := mgr.GetThumbnail("reload-key")
	if !ok || got == nil {
		t.Fatal("disk reload broken after version-map resets")
	}

	mgr.SetResolution("post-reset", 3840, 2160)
	if label, ok := mgr.GetResolution("post-reset"); !ok || label != "4K" {
		t.Fatalf("GetResolution(post-reset) = (%q, %v)", label, ok)
	}
}

func TestRound56ManagerNilContextGuards(t *testing.T) {
	// ProbeStreamLatency with a nil context must return an unreachable entry
	// rather than panic inside http.NewRequestWithContext / dialers.
	entry := ProbeStreamLatency(nil, nil, "/tmp/local-only.mp4", "", nil)
	if entry.Reachable {
		t.Fatalf("local input must not be probed, got %+v", entry)
	}

	mgr := NewManager(t.TempDir(), "", 1, 2*time.Second)
	defer mgr.CancelAll()

	// Direct sync grab with nil ctx: rejected input must fail cleanly.
	if _, _, err := mgr.grabFrameSync(nil, "", ThumbnailRequest{Key: "nilctx", StreamURL: "-dash.mp4"}); err == nil {
		t.Fatal("nil-context grab with invalid input unexpectedly succeeded")
	}

	// Async request with nil ctx must still reach the callback with the error.
	done := make(chan ThumbnailResult, 1)
	mgr.RequestThumbnail(nil, ThumbnailRequest{Key: "nilctx-async", StreamURL: "http://example.test/\rx"}, func(res ThumbnailResult) {
		done <- res
	})
	select {
	case res := <-done:
		if res.Err == nil || !strings.Contains(res.Err.Error(), "预览输入无效") {
			t.Fatalf("expected validation error, got %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for nil-context request callback")
	}

	// Latency request with nil ctx on a local path returns without panicking.
	latDone := make(chan LatencyEntry, 1)
	mgr.RequestLatency(nil, nil, "lat-local", "/tmp/local-only.mp4", "", nil, func(e LatencyEntry) {
		latDone <- e
	})
	select {
	case <-latDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for nil-context latency callback")
	}
}

func TestRound56ConcurrentCacheOpsRace(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, "", 2, 2*time.Second)

	const keys = 24
	for i := 0; i < keys; i++ {
		if err := os.WriteFile(mgr.diskPath(fmt.Sprintf("raced-%d", i)), makeRound54JPEGBytes(t, 8, 8, color.RGBA{R: uint8(i * 10), G: 40, B: 90, A: 255}), 0o644); err != nil {
			t.Fatal(err)
		}
		registerDiskThumbForTest(t, mgr, fmt.Sprintf("raced-%d", i))
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				_, _ = mgr.GetThumbnail(fmt.Sprintf("raced-%d", (g+i)%keys))
			}
		}(g)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			mgr.SetResolution(fmt.Sprintf("racer-%d", i%keys), 1280, 720)
			_, _ = mgr.GetResolution(fmt.Sprintf("racer-%d", i%keys))
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			mgr.InvalidateThumbnails([]string{fmt.Sprintf("raced-%d", i%keys), fmt.Sprintf("racer-%d", i%keys)})
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 6; i++ {
			_ = mgr.ClearCache()
			mgr.CancelAll()
		}
	}()
	wg.Wait()

	if err := mgr.ClearCache(); err != nil {
		t.Fatalf("final ClearCache: %v", err)
	}
}

func TestRound56ConcurrentThumbnailPipelineRace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "thumbs")
	sample := filepath.Join(dir, "sample.jpg")
	if err := os.WriteFile(sample, makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 40, G: 130, B: 90, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeFF := filepath.Join(dir, "ffmpeg")
	writeRound56FakeFFmpeg(t, fakeFF, "", "", "", sample, false, false)

	mgr := NewManager(cacheDir, fakeFF, 4, 3*time.Second)

	var wg sync.WaitGroup
	const requesters = 6
	const perRequester = 10
	for g := 0; g < requesters; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perRequester; i++ {
				key := fmt.Sprintf("race-ch-%d", (g*7+i)%18)
				mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
					Key:                key,
					StreamURL:          "http://example.test/live" + key + ".ts",
					DisableSystemProxy: true,
					Force:              true,
				}, nil)
			}
		}(g)
	}
	// Cancel pressure is deliberately heavy: aborted jobs are EXPECTED to
	// vanish silently (no callback) — the invariant under test is that none
	// of them leaks a temp file, not that they finish.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			if i%2 == 0 {
				mgr.CancelAll()
			} else {
				_ = mgr.ClearCache()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	wg.Wait()

	mgr.CancelAll()
	deadline := time.Now().Add(8 * time.Second)
	for {
		mgr.mu.Lock()
		inFlight := len(mgr.inFlight)
		mgr.mu.Unlock()
		if inFlight == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for in-flight jobs to drain: %d left", inFlight)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// After the storm the pipeline must still deliver results: no cancels,
	// fresh requests on fresh keys.
	quietDone := make(chan ThumbnailResult, 4)
	for i := 0; i < 4; i++ {
		mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
			Key:                fmt.Sprintf("quiet-%d", i),
			StreamURL:          fmt.Sprintf("http://example.test/quiet%d.ts", i),
			DisableSystemProxy: true,
			Force:              true,
		}, func(res ThumbnailResult) { quietDone <- res })
	}
	for i := 0; i < 4; i++ {
		select {
		case res := <-quietDone:
			if res.Err != nil || res.Image == nil {
				t.Fatalf("post-storm request failed: %+v", res)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("pipeline wedged after cancel storm: no post-storm callback")
		}
	}
	assertRound56NoTempFiles(t, cacheDir)
}

func TestRound56RequestLatencyBoundedConcurrency(t *testing.T) {
	const totalKeys = 100

	var active atomic.Int32
	var highWater atomic.Int32
	var totalHits atomic.Int32
	release := make(chan struct{})
	allCapEntered := make(chan struct{})
	var capReachedOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := active.Add(1)
		totalHits.Add(1)
		for {
			hw := highWater.Load()
			if cur <= hw || highWater.CompareAndSwap(hw, cur) {
				break
			}
		}
		if cur >= int32(maxLatencyConcurrency) {
			capReachedOnce.Do(func() { close(allCapEntered) })
		}
		defer active.Add(-1)

		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ts-payload"))
	}))
	defer srv.Close()

	mgr := NewManager(t.TempDir(), "", 2, 3*time.Second)
	defer mgr.CancelAll()

	// Ensure transport allows more than maxLatencyConcurrency idle/active conns
	// to 127.0.0.1 so any concurrency cap observed comes purely from Manager.
	client := srv.Client()
	if tr, ok := client.Transport.(*http.Transport); ok && tr != nil {
		tr = tr.Clone()
		tr.MaxConnsPerHost = 0
		tr.MaxIdleConnsPerHost = totalKeys
		client = &http.Client{Transport: tr, Timeout: 5 * time.Second}
	}

	var doneCount atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < totalKeys; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("lat-key-%d", i)
			mgr.RequestLatency(context.Background(), client, key, fmt.Sprintf("%s/ch/%d.ts", srv.URL, i), "", nil, func(e LatencyEntry) {
				if e.Reachable {
					doneCount.Add(1)
				}
			})
		}(i)
	}
	wg.Wait()

	// Wait for the full latency semaphore batch to reach the test server.
	select {
	case <-allCapEntered:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %d concurrent probes (active=%d, highWater=%d, hits=%d)",
			maxLatencyConcurrency, active.Load(), highWater.Load(), totalHits.Load())
	}

	// Verify skipped keys were NOT poisoned as unreachable and NOT stuck in latInFlight.
	var skippedKey string
	mgr.mu.Lock()
	inFlightNow := len(mgr.latInFlight)
	for i := 0; i < totalKeys; i++ {
		k := fmt.Sprintf("lat-key-%d", i)
		if _, busy := mgr.latInFlight[k]; !busy {
			skippedKey = k
			break
		}
	}
	mgr.mu.Unlock()
	if inFlightNow > maxLatencyConcurrency {
		t.Fatalf("latInFlight grew to %d, cap is %d", inFlightNow, maxLatencyConcurrency)
	}
	if skippedKey == "" {
		t.Fatal("expected at least one skipped key under 100 concurrent latency requests")
	}
	if entry, ok := mgr.GetLatency(skippedKey); ok {
		t.Fatalf("skipped key %q was unexpectedly cached as %+v", skippedKey, entry)
	}

	// Release the blocked HTTP probes and wait for all in-flight probes to finish.
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		mgr.mu.Lock()
		busy := len(mgr.latInFlight)
		semUsed := len(mgr.latencySem)
		mgr.mu.Unlock()
		if busy == 0 && semUsed == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out draining latency probes: inFlight=%d semUsed=%d", busy, semUsed)
		}
		time.Sleep(10 * time.Millisecond)
	}

	if hw := highWater.Load(); hw > int32(maxLatencyConcurrency) {
		t.Fatalf("concurrent latency probes peaked at %d, cap is %d", hw, maxLatencyConcurrency)
	}
	if got := doneCount.Load(); got != int32(maxLatencyConcurrency) {
		t.Fatalf("admitted reachable probes = %d, want %d", got, maxLatencyConcurrency)
	}
	if entry, ok := mgr.GetLatency(skippedKey); ok {
		t.Fatalf("skipped key %q should still be uncached after batch completes, got %+v", skippedKey, entry)
	}

	// Retrying the previously skipped key must succeed cleanly once slots free.
	retryDone := make(chan LatencyEntry, 1)
	mgr.RequestLatency(context.Background(), client, skippedKey, srv.URL+"/ch/retry.ts", "", nil, func(e LatencyEntry) {
		retryDone <- e
	})
	select {
	case e := <-retryDone:
		if !e.Reachable || e.DelayMs <= 0 {
			t.Fatalf("retry of skipped key %q failed: %+v", skippedKey, e)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for retry of skipped key %q", skippedKey)
	}

	// Guard check: a zero-value Manager with nil latencySem must not panic or block.
	var zeroMgr Manager
	zeroDone := make(chan LatencyEntry, 1)
	zeroMgr.RequestLatency(context.Background(), client, "zero-key", srv.URL+"/ch/zero.ts", "", nil, func(e LatencyEntry) {
		zeroDone <- e
	})
	select {
	case e := <-zeroDone:
		if !e.Reachable {
			t.Fatalf("zero-value Manager latency probe failed: %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for zero-value Manager latency probe")
	}
}

func TestRound56NewManagerSweepsStaleTempFilesOnly(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "thumbs")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Aged temp regular files from crashed FFmpeg runs -> must be removed.
	stale1 := filepath.Join(cacheDir, ".tmp-11111.jpg")
	stale2 := filepath.Join(cacheDir, ".tmp-22222.JPG")
	if err := os.WriteFile(stale1, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale2, []byte("partial2"), 0o644); err != nil {
		t.Fatal(err)
	}
	aged := time.Now().Add(-staleTempFileAge - time.Minute)
	if err := os.Chtimes(stale1, aged, aged); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stale2, aged, aged); err != nil {
		t.Fatal(err)
	}

	// Fresh temp file from an active concurrent capture -> must be preserved.
	freshTmp := filepath.Join(cacheDir, ".tmp-active.jpg")
	if err := os.WriteFile(freshTmp, []byte("in-flight-capture"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Valid thumbnail, unrelated files, directory, and symlink -> must remain intact.
	validThumb := filepath.Join(cacheDir, "0123456789abcdef01234567.jpg")
	unrelatedTxt := filepath.Join(cacheDir, "notes.txt")
	unrelatedPng := filepath.Join(cacheDir, "logo.png")
	tempDirEntry := filepath.Join(cacheDir, ".tmp-dir.jpg")
	if err := os.WriteFile(validThumb, makeRound54JPEGBytes(t, 8, 8, color.RGBA{R: 10, G: 20, B: 30, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelatedTxt, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelatedPng, []byte("not-a-jpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tempDirEntry, 0o755); err != nil {
		t.Fatal(err)
	}

	var symlinkPath, symlinkTarget string
	if runtime.GOOS != "windows" {
		symlinkTarget = filepath.Join(t.TempDir(), "external.jpg")
		if err := os.WriteFile(symlinkTarget, []byte("target-keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		symlinkPath = filepath.Join(cacheDir, ".tmp-link.jpg")
		if err := os.Symlink(symlinkTarget, symlinkPath); err != nil {
			t.Fatal(err)
		}
	}

	NewManager(cacheDir, "", 1, 2*time.Second).WaitDiskIndexReady()

	for _, gone := range []string{stale1, stale2} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected stale temp file %s to be swept, stat err=%v", filepath.Base(gone), err)
		}
	}
	for _, keep := range []string{freshTmp, validThumb, unrelatedTxt, unrelatedPng, tempDirEntry} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("expected %s to remain intact, stat err=%v", filepath.Base(keep), err)
		}
	}
	if symlinkPath != "" {
		if _, err := os.Lstat(symlinkPath); err != nil {
			t.Fatalf("expected symlink %s to remain untouched, lstat err=%v", filepath.Base(symlinkPath), err)
		}
		if _, err := os.Stat(symlinkTarget); err != nil {
			t.Fatalf("expected symlink target to remain untouched, stat err=%v", err)
		}
	}
}

func TestRound56DiskCacheEvictionByFileCountAndBytes(t *testing.T) {
	commitTempThumb := func(t *testing.T, mgr *Manager, key string, payload []byte, modTime time.Time) string {
		t.Helper()
		f, err := os.CreateTemp(mgr.cacheDir, ".tmp-*.jpg")
		if err != nil {
			t.Fatal(err)
		}
		tmpPath := f.Name()
		if _, err := f.Write(payload); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if !modTime.IsZero() {
			if err := os.Chtimes(tmpPath, modTime, modTime); err != nil {
				t.Fatal(err)
			}
		}
		mgr.mu.Lock()
		gen := mgr.gen
		mgr.mu.Unlock()
		img := makeRound54SolidImage(8, 8, color.RGBA{R: 50, G: 100, B: 150, A: 255})
		finalPath, ok := mgr.commitDiskThumbIfGen(key, img, tmpPath, 1920, 1080, gen)
		if !ok || finalPath == "" {
			t.Fatalf("commitDiskThumbIfGen(%q) failed: ok=%v path=%q", key, ok, finalPath)
		}
		return finalPath
	}

	t.Run("evicts_oldest_by_file_count", func(t *testing.T) {
		cacheDir := filepath.Join(t.TempDir(), "thumbs")
		mgr := NewManager(cacheDir, "", 1, 2*time.Second)
		mgr.maxDiskFiles = 3
		mgr.maxDiskBytes = 64 << 20

		unrelated := filepath.Join(cacheDir, "readme.txt")
		unrelatedCover := filepath.Join(cacheDir, "cover.jpg")
		unrelatedUpperHex := filepath.Join(cacheDir, "0123456789ABCDEF01234567.jpg")
		unrelatedUpperExt := filepath.Join(cacheDir, "0123456789abcdef01234567.JPG")
		inFlightTmp := filepath.Join(cacheDir, ".tmp-inflight.jpg")
		ancient := time.Now().Add(-2 * time.Hour)
		for _, p := range []string{unrelated, unrelatedCover, unrelatedUpperHex, unrelatedUpperExt} {
			if err := os.WriteFile(p, []byte("keep-unrelated-payload"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, ancient, ancient); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(inFlightTmp, []byte("active-capture"), 0o644); err != nil {
			t.Fatal(err)
		}

		jpegBytes := makeRound54JPEGBytes(t, 16, 16, color.RGBA{R: 20, G: 80, B: 180, A: 255})
		baseTime := time.Now().Add(-10 * time.Minute)
		paths := make([]string, 5)
		for i := 0; i < 5; i++ {
			paths[i] = commitTempThumb(t, mgr, fmt.Sprintf("fc-%d", i), jpegBytes, baseTime.Add(time.Duration(i)*time.Minute))
		}

		files, totalBytes := mgr.CacheStats()
		if files != 3 {
			t.Fatalf("CacheStats files = %d, want 3 (unrelated JPEGs must not be counted)", files)
		}
		if wantBytes := int64(3 * len(jpegBytes)); totalBytes != wantBytes {
			t.Fatalf("CacheStats totalBytes = %d, want %d", totalBytes, wantBytes)
		}
		for i := 0; i < 2; i++ {
			if _, err := os.Stat(paths[i]); !os.IsNotExist(err) {
				t.Fatalf("expected oldest thumbnail %d (%s) to be evicted, err=%v", i, filepath.Base(paths[i]), err)
			}
		}
		for i := 2; i < 5; i++ {
			if _, err := os.Stat(paths[i]); err != nil {
				t.Fatalf("expected recent thumbnail %d (%s) to survive, err=%v", i, filepath.Base(paths[i]), err)
			}
		}
		for _, keep := range []string{unrelated, unrelatedCover, unrelatedUpperHex, unrelatedUpperExt, inFlightTmp} {
			if _, err := os.Stat(keep); err != nil {
				t.Fatalf("unrelated/temp file %s removed during eviction: %v", filepath.Base(keep), err)
			}
		}
	})

	t.Run("evicts_oldest_by_byte_cap", func(t *testing.T) {
		cacheDir := filepath.Join(t.TempDir(), "thumbs")
		mgr := NewManager(cacheDir, "", 1, 2*time.Second)
		mgr.maxDiskFiles = 100
		mgr.maxDiskBytes = 4096

		// Build a padded ~1600-byte payload so 2 files fit (3200 <= 4096) and 3 exceed (4800 > 4096).
		jpegBytes := makeRound54JPEGBytes(t, 16, 16, color.RGBA{R: 180, G: 40, B: 20, A: 255})
		padded := append([]byte(nil), jpegBytes...)
		for len(padded) < 1600 {
			padded = append(padded, 0x00)
		}

		baseTime := time.Now().Add(-10 * time.Minute)
		paths := make([]string, 4)
		for i := 0; i < 4; i++ {
			paths[i] = commitTempThumb(t, mgr, fmt.Sprintf("bc-%d", i), padded, baseTime.Add(time.Duration(i)*time.Minute))
		}

		files, totalBytes := mgr.CacheStats()
		if totalBytes > 4096 {
			t.Fatalf("CacheStats totalBytes = %d, exceeds cap 4096", totalBytes)
		}
		if files != 2 {
			t.Fatalf("CacheStats files = %d, want 2", files)
		}
		for i := 0; i < 2; i++ {
			if _, err := os.Stat(paths[i]); !os.IsNotExist(err) {
				t.Fatalf("expected oldest thumbnail %d to be evicted under byte cap, err=%v", i, err)
			}
		}
		for i := 2; i < 4; i++ {
			if _, err := os.Stat(paths[i]); err != nil {
				t.Fatalf("expected newest thumbnail %d to survive byte cap, err=%v", i, err)
			}
		}
	})

	t.Run("keeps_just_committed_even_if_larger_than_cap", func(t *testing.T) {
		cacheDir := filepath.Join(t.TempDir(), "thumbs")
		mgr := NewManager(cacheDir, "", 1, 2*time.Second)
		mgr.maxDiskFiles = 100
		mgr.maxDiskBytes = 100 // smaller than a single JPEG

		jpegBytes := makeRound54JPEGBytes(t, 16, 16, color.RGBA{R: 10, G: 190, B: 70, A: 255})
		baseTime := time.Now().Add(-5 * time.Minute)
		old1 := commitTempThumb(t, mgr, "huge-old-1", jpegBytes, baseTime)
		old2 := commitTempThumb(t, mgr, "huge-old-2", jpegBytes, baseTime.Add(time.Minute))
		// Even with an older ModTime than old2, just-committed keepBase must never be evicted.
		newest := commitTempThumb(t, mgr, "huge-new", jpegBytes, baseTime.Add(-time.Minute))

		if _, err := os.Stat(old1); !os.IsNotExist(err) {
			t.Fatalf("expected old1 evicted, err=%v", err)
		}
		if _, err := os.Stat(old2); !os.IsNotExist(err) {
			t.Fatalf("expected old2 evicted, err=%v", err)
		}
		if _, err := os.Stat(newest); err != nil {
			t.Fatalf("just-committed thumbnail was evicted: %v", err)
		}
	})
}

func TestRound56AuxiliaryPerKeyMapBoundsAndLatencyRace(t *testing.T) {
	mgr := NewManager(t.TempDir(), "", 2, 2*time.Second)
	defer mgr.CancelAll()

	// 1. failedAt bound: expired entries pruned first, active entries capped.
	now := time.Now()
	mgr.mu.Lock()
	for i := 0; i < maxFailedEntries+120; i++ {
		ts := now
		if i < 50 {
			ts = now.Add(-2 * thumbnailFailCooldown)
		}
		mgr.recordFailedLocked(fmt.Sprintf("fail-%d", i), ts)
	}
	failLen := len(mgr.failedAt)
	_, recentFailOK := mgr.failedAt[fmt.Sprintf("fail-%d", maxFailedEntries+119)]
	mgr.mu.Unlock()
	if failLen > maxFailedEntries {
		t.Fatalf("failedAt grew to %d, cap is %d", failLen, maxFailedEntries)
	}
	if !recentFailOK {
		t.Fatal("most recent failedAt entry was lost")
	}

	// 2. stale bound: prefers evicting non-in-memory keys so in-memory thumbs keep stale marks.
	img := makeRound54SolidImage(4, 4, color.RGBA{R: 10, G: 50, B: 200, A: 255})
	mgr.storeMemThumb("in-mem-keep", img, "")
	keys := make([]string, 0, maxStaleEntries+120)
	keys = append(keys, "in-mem-keep")
	for i := 0; i < maxStaleEntries+119; i++ {
		keys = append(keys, fmt.Sprintf("stale-%d", i))
	}
	mgr.InvalidateThumbnails(keys)
	mgr.mu.Lock()
	staleLen := len(mgr.stale)
	_, inMemStillStale := mgr.stale["in-mem-keep"]
	mgr.mu.Unlock()
	if staleLen > maxStaleEntries {
		t.Fatalf("stale map grew to %d, cap is %d", staleLen, maxStaleEntries)
	}
	if !inMemStillStale {
		t.Fatal("in-memory thumbnail lost its stale flag during stale-map eviction")
	}

	// 3. latencies bound: expired entries pruned first, active entries capped.
	mgr.mu.Lock()
	for i := 0; i < maxLatencyEntries+120; i++ {
		ts := now.Add(time.Duration(i) * time.Millisecond)
		if i < 50 {
			ts = now.Add(-2 * latencyCacheTTL)
		}
		mgr.storeLatencyLocked(fmt.Sprintf("lat-%d", i), LatencyEntry{DelayMs: 12, Reachable: true, ProbedAt: ts})
	}
	latLen := len(mgr.latencies)
	mgr.mu.Unlock()
	if latLen > maxLatencyEntries {
		t.Fatalf("latencies map grew to %d, cap is %d", latLen, maxLatencyEntries)
	}
	if _, ok := mgr.GetLatency(fmt.Sprintf("lat-%d", maxLatencyEntries+119)); !ok {
		t.Fatal("most recent latency entry was lost")
	}

	// 4. Race stress: concurrent RequestLatency + disk commit eviction + CancelAll + ClearCache.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	raceDir := filepath.Join(t.TempDir(), "race-thumbs")
	raceMgr := NewManager(raceDir, "", 2, 2*time.Second)
	raceMgr.maxDiskFiles = 4
	jpegBytes := makeRound54JPEGBytes(t, 12, 12, color.RGBA{R: 70, G: 110, B: 30, A: 255})

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				key := fmt.Sprintf("rlat-%d-%d", g, i)
				raceMgr.RequestLatency(context.Background(), srv.Client(), key, srv.URL+"/live.ts", "", nil, nil)
				_, _ = raceMgr.GetLatency(key)
			}
		}(g)
	}
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				f, err := os.CreateTemp(raceDir, ".tmp-*.jpg")
				if err != nil {
					continue
				}
				tmp := f.Name()
				_, _ = f.Write(jpegBytes)
				_ = f.Close()
				raceMgr.mu.Lock()
				gen := raceMgr.gen
				raceMgr.mu.Unlock()
				_, _ = raceMgr.commitDiskThumbIfGen(fmt.Sprintf("rthumb-%d-%d", g, i), img, tmp, 1280, 720, gen)
			}
		}(g)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 6; i++ {
			raceMgr.CancelAll()
			_ = raceMgr.ClearCache()
			time.Sleep(5 * time.Millisecond)
		}
	}()
	wg.Wait()

	raceMgr.CancelAll()
	deadline := time.Now().Add(5 * time.Second)
	for {
		raceMgr.mu.Lock()
		busy := len(raceMgr.latInFlight)
		semUsed := len(raceMgr.latencySem)
		raceMgr.mu.Unlock()
		if busy == 0 && semUsed == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out draining latency probes in race stress: busy=%d semUsed=%d", busy, semUsed)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRound56ManagedThumbFileNameCheck(t *testing.T) {
	valid := []string{
		"0123456789abcdef01234567.jpg",
		thumbDiskName("channel-1"),
		thumbDiskName(""),
	}
	for _, name := range valid {
		if !isManagedThumbFileName(name) {
			t.Errorf("isManagedThumbFileName(%q) = false, want true", name)
		}
	}
	invalid := []string{
		"cover.jpg",
		"0123456789ABCDEF01234567.jpg",
		"0123456789abcdef01234567.JPG",
		"0123456789abcdef0123456g.jpg",
		"0123456789abcdef0123456.jpg",
		"0123456789abcdef012345678.jpg",
		".tmp-1234567890123456789.jpg",
		"0123456789abcdef01234567.png",
	}
	for _, name := range invalid {
		if isManagedThumbFileName(name) {
			t.Errorf("isManagedThumbFileName(%q) = true, want false", name)
		}
	}
}

func TestRound56ConcurrentCommitAndEvictionPreservesFreshCommit(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "thumbs")
	mgr := NewManager(cacheDir, "", 2, 2*time.Second)
	mgr.maxDiskFiles = 2
	mgr.maxDiskBytes = 64 << 20

	oldPayload := makeRound54JPEGBytes(t, 8, 8, color.RGBA{R: 200, G: 10, B: 10, A: 255})
	freshPayload := makeRound54JPEGBytes(t, 12, 12, color.RGBA{R: 10, G: 210, B: 30, A: 255})
	triggerPayload := makeRound54JPEGBytes(t, 10, 10, color.RGBA{R: 10, G: 30, B: 220, A: 255})
	img := makeRound54SolidImage(8, 8, color.RGBA{R: 10, G: 210, B: 30, A: 255})

	writeTemp := func(payload []byte, modTime time.Time) string {
		f, err := os.CreateTemp(cacheDir, ".tmp-*.jpg")
		if err != nil {
			t.Fatal(err)
		}
		p := f.Name()
		if _, err := f.Write(payload); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, modTime, modTime); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// In every iteration, disk starts at maxDiskFiles=2 with fresh-key oldest
	// (T-10m) and old-key second oldest (T-5m). Concurrently:
	//   A commits "trigger" (mtime T), triggering eviction;
	//   B replaces "fresh-key" with freshPayload (mtime T+1m).
	// Because commit + eviction are serialized under diskMu.Lock(), in BOTH
	// possible orders (A->B or B->A) "fresh-key" MUST survive on disk with
	// freshPayload and "old-key" MUST be evicted.
	for iter := 0; iter < 40; iter++ {
		if err := mgr.ClearCache(); err != nil {
			t.Fatalf("iter %d ClearCache: %v", iter, err)
		}
		base := time.Now().Truncate(time.Second)
		freshKey := fmt.Sprintf("fresh-%d", iter)
		oldKey := fmt.Sprintf("old-%d", iter)
		triggerKey := fmt.Sprintf("trigger-%d", iter)

		if err := os.WriteFile(mgr.diskPath(freshKey), oldPayload, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(mgr.diskPath(freshKey), base.Add(-10*time.Minute), base.Add(-10*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mgr.diskPath(oldKey), oldPayload, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(mgr.diskPath(oldKey), base.Add(-5*time.Minute), base.Add(-5*time.Minute)); err != nil {
			t.Fatal(err)
		}

		tmpTrigger := writeTemp(triggerPayload, base)
		tmpFresh := writeTemp(freshPayload, base.Add(time.Minute))

		mgr.mu.Lock()
		gen := mgr.gen
		mgr.mu.Unlock()

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _ = mgr.commitDiskThumbIfGen(triggerKey, img, tmpTrigger, 1280, 720, gen)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, _ = mgr.commitDiskThumbIfGen(freshKey, img, tmpFresh, 1280, 720, gen)
		}()
		close(start)
		wg.Wait()

		gotFresh, err := os.ReadFile(mgr.diskPath(freshKey))
		if err != nil {
			t.Fatalf("iter %d: freshly committed %s was deleted by concurrent eviction: %v", iter, freshKey, err)
		}
		if !bytes.Equal(gotFresh, freshPayload) {
			t.Fatalf("iter %d: %s disk content mismatch (len=%d, want %d)", iter, freshKey, len(gotFresh), len(freshPayload))
		}
		if _, err := os.Stat(mgr.diskPath(triggerKey)); err != nil {
			t.Fatalf("iter %d: trigger %s missing: %v", iter, triggerKey, err)
		}
		if _, err := os.Stat(mgr.diskPath(oldKey)); !os.IsNotExist(err) {
			t.Fatalf("iter %d: expected %s evicted, stat err=%v", iter, oldKey, err)
		}
	}
}

func TestRound56InvalidatePreservesOverThousandDiskCachedKeys(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "thumbs")
	mgr := NewManager(cacheDir, "", 1, 2*time.Second)

	const diskCount = 1050
	const uncachedCount = maxStaleEntries + 200
	jpegBytes := makeRound54JPEGBytes(t, 4, 4, color.RGBA{R: 30, G: 120, B: 200, A: 255})

	diskKeys := make([]string, diskCount)
	allKeys := make([]string, 0, diskCount+uncachedCount)
	for i := 0; i < diskCount; i++ {
		k := fmt.Sprintf("disk-cached-%d", i)
		diskKeys[i] = k
		allKeys = append(allKeys, k)
		if err := os.WriteFile(mgr.diskPath(k), jpegBytes, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < uncachedCount; i++ {
		allKeys = append(allKeys, fmt.Sprintf("uncached-playlist-%d", i))
	}

	mgr.InvalidateThumbnails(allKeys)

	mgr.mu.Lock()
	staleLen := len(mgr.stale)
	mgr.mu.Unlock()
	if staleLen > maxStaleEntries {
		t.Fatalf("stale map grew to %d, cap is %d", staleLen, maxStaleEntries)
	}
	for _, k := range diskKeys {
		if !mgr.IsThumbnailStale(k, time.Hour) {
			t.Fatalf("disk-cached key %q lost its stale invalidation mark", k)
		}
	}
}

func TestRound56ConcurrentRequestLatencyDoesNotRepeatCompletedProbe(t *testing.T) {
	var hits atomic.Int32
	probeStarted := make(chan struct{}, 1)
	releaseProbe := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case probeStarted <- struct{}{}:
		default:
		}
		<-releaseProbe
		w.Header().Set("Content-Type", "video/mp2t")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	mgr := NewManager(t.TempDir(), "", 1, 2*time.Second)
	defer mgr.CancelAll()

	firstDone := make(chan LatencyEntry, 1)
	mgr.RequestLatency(context.Background(), srv.Client(), "same-key", srv.URL+"/live.ts", "", nil, func(e LatencyEntry) {
		firstDone <- e
	})
	select {
	case <-probeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first latency probe")
	}

	// Hammer RequestLatency for the same key across goroutines while releasing
	// the first probe so callers race right across the completion transition.
	var wg sync.WaitGroup
	const callers = 32
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				mgr.RequestLatency(context.Background(), srv.Client(), "same-key", srv.URL+"/live.ts", "", nil, nil)
			}
		}()
	}
	close(releaseProbe)
	wg.Wait()

	select {
	case e := <-firstDone:
		if !e.Reachable {
			t.Fatalf("first latency probe failed: %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first latency callback")
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		mgr.mu.Lock()
		busy := len(mgr.latInFlight)
		mgr.mu.Unlock()
		if busy == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for latInFlight to drain: %d", busy)
		}
		time.Sleep(10 * time.Millisecond)
	}

	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream probe hits = %d, want 1 (duplicate probe triggered)", got)
	}
}

type countingReader struct {
	r    io.Reader
	read int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}

func TestRound56ReadBoundedRegularFile(t *testing.T) {
	dir := t.TempDir()

	t.Run("exact_limit_succeeds", func(t *testing.T) {
		p := filepath.Join(dir, "exact.bin")
		want := bytes.Repeat([]byte("a"), 64)
		if err := os.WriteFile(p, want, 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := readBoundedRegularFile(p, 64)
		if err != nil {
			t.Fatalf("readBoundedRegularFile(exact) = %v, want nil", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("content mismatch: got %d bytes, want %d", len(got), len(want))
		}
	})

	t.Run("oversized_regular_file_rejected", func(t *testing.T) {
		p := filepath.Join(dir, "over.bin")
		if err := os.WriteFile(p, bytes.Repeat([]byte("b"), 65), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := readBoundedRegularFile(p, 64); !errors.Is(err, errFileTooLarge) {
			t.Fatalf("readBoundedRegularFile(oversized) = %v, want errFileTooLarge", err)
		}
	})

	t.Run("directory_rejected", func(t *testing.T) {
		sub := filepath.Join(dir, "subdir")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := readBoundedRegularFile(sub, 64); !errors.Is(err, errFileNotRegular) {
			t.Fatalf("readBoundedRegularFile(dir) = %v, want errFileNotRegular", err)
		}
	})

	t.Run("reader_caps_allocation_without_stat", func(t *testing.T) {
		// Proves LimitReader enforces maxBytes+1 even when Stat is absent or
		// a file grows concurrently after f.Stat().
		const limit int64 = 64
		cr := &countingReader{r: bytes.NewReader(bytes.Repeat([]byte("z"), 4096))}
		if _, err := readBoundedReader(cr, limit); !errors.Is(err, errFileTooLarge) {
			t.Fatalf("readBoundedReader(oversized) = %v, want errFileTooLarge", err)
		}
		if cr.read > limit+1 {
			t.Fatalf("readBoundedReader read %d bytes, exceeded bound %d", cr.read, limit+1)
		}
	})
}

func TestRound56FakeFFmpegFixtureWithSpacesInPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	dir := filepath.Join(t.TempDir(), "dir with spaces", "it's a fixture")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(dir, "thumb cache")
	invoked := filepath.Join(dir, "was invoked")
	started := filepath.Join(dir, "job started")
	release := filepath.Join(dir, "release now")
	sample := filepath.Join(dir, "sample frame.jpg")
	if err := os.WriteFile(sample, makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 80, G: 160, B: 40, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeFF := filepath.Join(dir, "fake ffmpeg")
	writeRound56FakeFFmpeg(t, fakeFF, invoked, started, release, sample, true, false)

	mgr := NewManager(cacheDir, fakeFF, 1, 5*time.Second)
	defer mgr.CancelAll()

	done := make(chan ThumbnailResult, 1)
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key:                "space-key",
		StreamURL:          "http://example.test/space.ts",
		DisableSystemProxy: true,
		Force:              true,
	}, func(res ThumbnailResult) {
		done <- res
	})

	waitForRound56File(t, started)
	if err := os.WriteFile(release, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.Err != nil || res.Image == nil {
			t.Fatalf("RequestThumbnail with spaces in fixture paths failed: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for spaced-path fake ffmpeg")
	}
	if _, err := os.Stat(invoked); err != nil {
		t.Fatalf("invoked marker missing: %v", err)
	}
	assertRound56NoTempFiles(t, cacheDir)
}

func resetRound56ProxyEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"HTTP_PROXY", "http_proxy",
		"HTTPS_PROXY", "https_proxy",
		"ALL_PROXY", "all_proxy",
		"NO_PROXY", "no_proxy",
	} {
		t.Setenv(key, "")
	}
	for _, entry := range os.Environ() {
		name, _, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(name, "no_proxy") {
			t.Setenv(name, "")
		}
	}
}

type round56ConnectProxyStub struct {
	srv     *httptest.Server
	hits    atomic.Int32
	mu      sync.Mutex
	targets []string
}

func startRound56ConnectProxy(t *testing.T, statusCode int) *round56ConnectProxyStub {
	t.Helper()
	stub := &round56ConnectProxyStub{}
	stub.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.hits.Add(1)
		stub.mu.Lock()
		stub.targets = append(stub.targets, r.Host)
		stub.mu.Unlock()
		w.WriteHeader(statusCode)
	}))
	t.Cleanup(stub.srv.Close)
	return stub
}

func (s *round56ConnectProxyStub) lastTargets() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.targets...)
}

type round56SOCKS5ProxyStub struct {
	addr    string
	hits    atomic.Int32
	mu      sync.Mutex
	targets []string
}

func startRound56SOCKS5Proxy(t *testing.T, replyCode byte) *round56SOCKS5ProxyStub {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks5 stub: %v", err)
	}
	stub := &round56SOCKS5ProxyStub{addr: ln.Addr().String()}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			stub.hits.Add(1)
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				br := bufio.NewReader(c)
				hdr := make([]byte, 2)
				if _, err := io.ReadFull(br, hdr); err != nil || hdr[0] != 0x05 {
					return
				}
				methods := make([]byte, int(hdr[1]))
				if _, err := io.ReadFull(br, methods); err != nil {
					return
				}
				if _, err := c.Write([]byte{0x05, 0x00}); err != nil {
					return
				}
				reqHdr := make([]byte, 4)
				if _, err := io.ReadFull(br, reqHdr); err != nil || reqHdr[0] != 0x05 || reqHdr[1] != 0x01 {
					return
				}
				var host string
				switch reqHdr[3] {
				case 0x01:
					ip := make([]byte, 4)
					if _, err := io.ReadFull(br, ip); err != nil {
						return
					}
					host = net.IP(ip).String()
				case 0x03:
					lenByte, err := br.ReadByte()
					if err != nil {
						return
					}
					dom := make([]byte, int(lenByte))
					if _, err := io.ReadFull(br, dom); err != nil {
						return
					}
					host = string(dom)
				case 0x04:
					ip := make([]byte, 16)
					if _, err := io.ReadFull(br, ip); err != nil {
						return
					}
					host = net.IP(ip).String()
				default:
					return
				}
				var portBuf [2]byte
				if _, err := io.ReadFull(br, portBuf[:]); err != nil {
					return
				}
				port := int(binary.BigEndian.Uint16(portBuf[:]))
				stub.mu.Lock()
				stub.targets = append(stub.targets, net.JoinHostPort(host, fmt.Sprintf("%d", port)))
				stub.mu.Unlock()
				_, _ = c.Write([]byte{0x05, replyCode, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return stub
}

func (s *round56SOCKS5ProxyStub) lastTargets() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.targets...)
}

func closedRound56Addr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen closed addr: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestRound56ProbeStreamLatencyNonHTTPProxyPolicy(t *testing.T) {
	t.Run("proxy_request_scheme_and_ports", func(t *testing.T) {
		cases := []struct {
			rawURL     string
			wantScheme string
			wantHost   string
		}{
			{"rtsp://media.example.test/live", "rtsp", "media.example.test:554"},
			{"rtsp://media.example.test:8554/live", "rtsp", "media.example.test:8554"},
			{"rtmp://media.example.test/app/play", "rtmp", "media.example.test:1935"},
			{"rtmp://media.example.test:1936/app/play", "rtmp", "media.example.test:1936"},
			{"rtmps://media.example.test/app/play", "https", "media.example.test:443"},
			{"rtmps://media.example.test:8443/app/play", "https", "media.example.test:8443"},
		}
		for _, tc := range cases {
			var gotScheme, gotHost string
			client := &http.Client{
				Transport: &http.Transport{
					Proxy: func(req *http.Request) (*url.URL, error) {
						gotScheme = req.URL.Scheme
						gotHost = req.URL.Host
						return nil, errors.New("stop-after-inspect")
					},
				},
			}
			entry := ProbeStreamLatency(context.Background(), client, tc.rawURL, "", nil)
			if entry.Reachable {
				t.Fatalf("ProbeStreamLatency(%q) unexpectedly reachable on proxy error", tc.rawURL)
			}
			if gotScheme != tc.wantScheme || gotHost != tc.wantHost {
				t.Fatalf("ProbeStreamLatency(%q) passed (%q, %q) to tr.Proxy, want (%q, %q)",
					tc.rawURL, gotScheme, gotHost, tc.wantScheme, tc.wantHost)
			}
		}
	})

	t.Run("http_proxy_only_ignored_by_rtsp_rtmp_rtmps", func(t *testing.T) {
		resetRound56ProxyEnv(t)
		httpProxy := startRound56ConnectProxy(t, http.StatusOK)
		t.Setenv("HTTP_PROXY", httpProxy.srv.URL)

		client, err := source.NewHTTPClient(2*time.Second, source.ProxyConfig{UseSystemProxy: true})
		if err != nil {
			t.Fatal(err)
		}
		// Port 0 fails locally at dial time even when a host TUN intercepts TEST-NET IPs,
		// while a buggy HTTP_PROXY lookup would still tunnel CONNECT and report Reachable=true.
		for _, rawURL := range []string{
			"rtsp://192.0.2.10:0/live",
			"rtmp://192.0.2.10:0/live",
			"rtmps://192.0.2.10:0/live",
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			entry := ProbeStreamLatency(ctx, client, rawURL, "", nil)
			cancel()
			if entry.Reachable {
				t.Fatalf("%s reported Reachable=true with only HTTP_PROXY set (hits=%d)", rawURL, httpProxy.hits.Load())
			}
		}
		// Also probe default-port URLs and verify HTTP_PROXY is never contacted.
		for _, rawURL := range []string{
			"rtsp://192.0.2.10/live",
			"rtmp://192.0.2.10/live",
			"rtmps://192.0.2.10/live",
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			_ = ProbeStreamLatency(ctx, client, rawURL, "", nil)
			cancel()
		}
		if got := httpProxy.hits.Load(); got != 0 {
			t.Fatalf("HTTP_PROXY received %d spurious hits from rtsp/rtmp/rtmps probes (targets=%v)", got, httpProxy.lastTargets())
		}
	})

	t.Run("https_proxy_only_applies_to_rtmps_only", func(t *testing.T) {
		resetRound56ProxyEnv(t)
		httpsProxy := startRound56ConnectProxy(t, http.StatusOK)
		t.Setenv("HTTPS_PROXY", httpsProxy.srv.URL)

		client, err := source.NewHTTPClient(2*time.Second, source.ProxyConfig{UseSystemProxy: true})
		if err != nil {
			t.Fatal(err)
		}

		// rtmps:// must honor HTTPS_PROXY (both default 443 and custom port).
		for _, tc := range []struct {
			rawURL     string
			wantTarget string
		}{
			{"rtmps://media.example.test/live", "media.example.test:443"},
			{"rtmps://media.example.test:8443/live", "media.example.test:8443"},
		} {
			entry := ProbeStreamLatency(context.Background(), client, tc.rawURL, "", nil)
			if !entry.Reachable || entry.DelayMs <= 0 {
				t.Fatalf("ProbeStreamLatency(%q) via HTTPS_PROXY = %+v, want Reachable=true", tc.rawURL, entry)
			}
		}
		targets := httpsProxy.lastTargets()
		if len(targets) != 2 || targets[0] != "media.example.test:443" || targets[1] != "media.example.test:8443" {
			t.Fatalf("HTTPS_PROXY targets = %v, want [media.example.test:443 media.example.test:8443]", targets)
		}

		// rtsp:// and rtmp:// must NOT spuriously use HTTPS_PROXY.
		hitsBefore := httpsProxy.hits.Load()
		for _, rawURL := range []string{
			"rtsp://192.0.2.10:0/live",
			"rtmp://192.0.2.10:0/live",
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			entry := ProbeStreamLatency(ctx, client, rawURL, "", nil)
			cancel()
			if entry.Reachable {
				t.Fatalf("%s unexpectedly reachable via HTTPS_PROXY", rawURL)
			}
		}
		if got := httpsProxy.hits.Load(); got != hitsBefore {
			t.Fatalf("HTTPS_PROXY received %d spurious hits from rtsp/rtmp probes", got-hitsBefore)
		}
	})

	t.Run("https_proxy_reject_and_dead_fail_closed_for_rtmps", func(t *testing.T) {
		resetRound56ProxyEnv(t)
		rejectProxy := startRound56ConnectProxy(t, http.StatusForbidden)
		t.Setenv("HTTPS_PROXY", rejectProxy.srv.URL)

		client, err := source.NewHTTPClient(2*time.Second, source.ProxyConfig{UseSystemProxy: true})
		if err != nil {
			t.Fatal(err)
		}
		entry := ProbeStreamLatency(context.Background(), client, "rtmps://media.example.test/live", "", nil)
		if entry.Reachable {
			t.Fatalf("rtmps probe through 403 HTTPS_PROXY reported Reachable=true: %+v", entry)
		}
		if rejectProxy.hits.Load() != 1 {
			t.Fatalf("expected rejecting HTTPS_PROXY to receive 1 hit, got %d", rejectProxy.hits.Load())
		}

		t.Setenv("HTTPS_PROXY", "http://"+closedRound56Addr(t))
		entry = ProbeStreamLatency(context.Background(), client, "rtmps://media.example.test/live", "", nil)
		if entry.Reachable {
			t.Fatalf("rtmps probe through dead HTTPS_PROXY reported Reachable=true: %+v", entry)
		}
	})

	t.Run("all_proxy_http_connect_applies_to_rtsp_rtmp_rtmps", func(t *testing.T) {
		resetRound56ProxyEnv(t)
		allProxy := startRound56ConnectProxy(t, http.StatusOK)
		t.Setenv("ALL_PROXY", allProxy.srv.URL)

		client, err := source.NewHTTPClient(2*time.Second, source.ProxyConfig{UseSystemProxy: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, rawURL := range []string{
			"rtsp://media.example.test/live",
			"rtmp://media.example.test/live",
			"rtmps://media.example.test/live",
		} {
			entry := ProbeStreamLatency(context.Background(), client, rawURL, "", nil)
			if !entry.Reachable || entry.DelayMs <= 0 {
				t.Fatalf("ProbeStreamLatency(%q) via ALL_PROXY = %+v, want Reachable=true", rawURL, entry)
			}
		}
		wantTargets := []string{
			"media.example.test:554",
			"media.example.test:1935",
			"media.example.test:443",
		}
		gotTargets := allProxy.lastTargets()
		if len(gotTargets) != len(wantTargets) {
			t.Fatalf("ALL_PROXY targets = %v, want %v", gotTargets, wantTargets)
		}
		for i, want := range wantTargets {
			if gotTargets[i] != want {
				t.Fatalf("ALL_PROXY target[%d] = %q, want %q", i, gotTargets[i], want)
			}
		}

		// Dead ALL_PROXY must fail closed for all three schemes.
		t.Setenv("ALL_PROXY", "http://"+closedRound56Addr(t))
		for _, rawURL := range []string{
			"rtsp://media.example.test/live",
			"rtmp://media.example.test/live",
			"rtmps://media.example.test/live",
		} {
			if entry := ProbeStreamLatency(context.Background(), client, rawURL, "", nil); entry.Reachable {
				t.Fatalf("%s through dead ALL_PROXY reported Reachable=true", rawURL)
			}
		}
	})

	t.Run("all_proxy_socks5_applies_to_rtsp_rtmp_rtmps", func(t *testing.T) {
		resetRound56ProxyEnv(t)
		socksProxy := startRound56SOCKS5Proxy(t, 0x00)
		t.Setenv("ALL_PROXY", "socks5://"+socksProxy.addr)

		client, err := source.NewHTTPClient(2*time.Second, source.ProxyConfig{UseSystemProxy: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, rawURL := range []string{
			"rtsp://media.example.test/live",
			"rtmp://media.example.test/live",
			"rtmps://media.example.test/live",
		} {
			entry := ProbeStreamLatency(context.Background(), client, rawURL, "", nil)
			if !entry.Reachable || entry.DelayMs <= 0 {
				t.Fatalf("ProbeStreamLatency(%q) via SOCKS5 ALL_PROXY = %+v, want Reachable=true", rawURL, entry)
			}
		}
		wantTargets := []string{
			"media.example.test:554",
			"media.example.test:1935",
			"media.example.test:443",
		}
		gotTargets := socksProxy.lastTargets()
		if len(gotTargets) != len(wantTargets) {
			t.Fatalf("SOCKS5 ALL_PROXY targets = %v, want %v", gotTargets, wantTargets)
		}
		for i, want := range wantTargets {
			if gotTargets[i] != want {
				t.Fatalf("SOCKS5 ALL_PROXY target[%d] = %q, want %q", i, gotTargets[i], want)
			}
		}

		// Rejecting SOCKS5 proxy must fail closed.
		rejectSocks := startRound56SOCKS5Proxy(t, 0x05)
		t.Setenv("ALL_PROXY", "socks5://"+rejectSocks.addr)
		for _, rawURL := range []string{
			"rtsp://media.example.test/live",
			"rtmp://media.example.test/live",
			"rtmps://media.example.test/live",
		} {
			if entry := ProbeStreamLatency(context.Background(), client, rawURL, "", nil); entry.Reachable {
				t.Fatalf("%s through rejecting SOCKS5 ALL_PROXY reported Reachable=true", rawURL)
			}
		}
	})

	t.Run("precedence_https_over_all_and_http_never_matched", func(t *testing.T) {
		resetRound56ProxyEnv(t)
		httpProxy := startRound56ConnectProxy(t, http.StatusOK)
		httpsProxy := startRound56ConnectProxy(t, http.StatusOK)
		allProxy := startRound56ConnectProxy(t, http.StatusOK)
		t.Setenv("HTTP_PROXY", httpProxy.srv.URL)
		t.Setenv("HTTPS_PROXY", httpsProxy.srv.URL)
		t.Setenv("ALL_PROXY", allProxy.srv.URL)

		client, err := source.NewHTTPClient(2*time.Second, source.ProxyConfig{UseSystemProxy: true})
		if err != nil {
			t.Fatal(err)
		}

		if e := ProbeStreamLatency(context.Background(), client, "rtmps://media.example.test/live", "", nil); !e.Reachable {
			t.Fatalf("rtmps probe failed: %+v", e)
		}
		if e := ProbeStreamLatency(context.Background(), client, "rtsp://media.example.test/live", "", nil); !e.Reachable {
			t.Fatalf("rtsp probe failed: %+v", e)
		}
		if e := ProbeStreamLatency(context.Background(), client, "rtmp://media.example.test/live", "", nil); !e.Reachable {
			t.Fatalf("rtmp probe failed: %+v", e)
		}

		if got := httpProxy.hits.Load(); got != 0 {
			t.Fatalf("HTTP_PROXY hits = %d, want 0", got)
		}
		if got := httpsProxy.lastTargets(); len(got) != 1 || got[0] != "media.example.test:443" {
			t.Fatalf("HTTPS_PROXY targets = %v, want [media.example.test:443]", got)
		}
		if got := allProxy.lastTargets(); len(got) != 2 || got[0] != "media.example.test:554" || got[1] != "media.example.test:1935" {
			t.Fatalf("ALL_PROXY targets = %v, want [media.example.test:554 media.example.test:1935]", got)
		}
	})

	t.Run("no_proxy_bypasses_system_proxy", func(t *testing.T) {
		resetRound56ProxyEnv(t)
		proxy := startRound56ConnectProxy(t, http.StatusOK)
		t.Setenv("HTTPS_PROXY", proxy.srv.URL)
		t.Setenv("ALL_PROXY", proxy.srv.URL)
		t.Setenv("NO_PROXY", "192.0.2.10")

		client, err := source.NewHTTPClient(2*time.Second, source.ProxyConfig{UseSystemProxy: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, rawURL := range []string{
			"rtsp://192.0.2.10:0/live",
			"rtmp://192.0.2.10:0/live",
			"rtmps://192.0.2.10:0/live",
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			entry := ProbeStreamLatency(ctx, client, rawURL, "", nil)
			cancel()
			if entry.Reachable {
				t.Fatalf("%s unexpectedly reachable when bypassed by NO_PROXY", rawURL)
			}
		}
		if got := proxy.hits.Load(); got != 0 {
			t.Fatalf("proxy received %d hits despite NO_PROXY match", got)
		}
	})

	t.Run("direct_local_tcp_listener_no_proxy", func(t *testing.T) {
		resetRound56ProxyEnv(t)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen direct tcp: %v", err)
		}
		var directHits atomic.Int32
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				directHits.Add(1)
				_ = conn.Close()
			}
		}()
		t.Cleanup(func() {
			_ = ln.Close()
			wg.Wait()
		})

		directClient, err := source.NewHTTPClient(2*time.Second, source.ProxyConfig{UseSystemProxy: false})
		if err != nil {
			t.Fatal(err)
		}
		sysClient, err := source.NewHTTPClient(2*time.Second, source.ProxyConfig{UseSystemProxy: true})
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		for _, cl := range []*http.Client{directClient, sysClient} {
			for _, scheme := range []string{"rtsp", "rtmp", "rtmps"} {
				rawURL := fmt.Sprintf("%s://%s/live", scheme, addr)
				entry := ProbeStreamLatency(context.Background(), cl, rawURL, "", nil)
				if !entry.Reachable || entry.DelayMs <= 0 {
					t.Fatalf("direct ProbeStreamLatency(%q) = %+v, want Reachable=true", rawURL, entry)
				}
			}
		}
		deadline := time.Now().Add(2 * time.Second)
		for directHits.Load() < 6 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := directHits.Load(); got != 6 {
			t.Fatalf("direct TCP listener hits = %d, want 6", got)
		}
	})
}
