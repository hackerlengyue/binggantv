package preview

import (
	"context"
	"image/color"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// round59WriteFakeFFmpeg writes a POSIX ffmpeg stand-in that records its argv
// (one argument per line) and copies frame to the output path.
func round59WriteFakeFFmpeg(t *testing.T, frame, argsFile, stderr string) string {
	t.Helper()
	dir := t.TempDir()
	fakeFF := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		": > \"" + argsFile + "\"\n" +
		"for arg in \"$@\"; do printf '%s\\n' \"$arg\" >> \"" + argsFile + "\"; done\n" +
		"for last; do :; done\n" +
		"cp \"" + frame + "\" \"$last\"\n" +
		"cat >&2 <<'ROUND59EOF'\n" + stderr + "ROUND59EOF\n"
	if err := os.WriteFile(fakeFF, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return fakeFF
}

func round59Concurrency(m *Manager) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.concurrency
}

func round59WaitThumb(t *testing.T, mgr *Manager, req ThumbnailRequest) ThumbnailResult {
	t.Helper()
	done := make(chan ThumbnailResult, 1)
	mgr.RequestThumbnail(context.Background(), req, func(res ThumbnailResult) {
		done <- res
	})
	select {
	case res := <-done:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for thumbnail capture")
		return ThumbnailResult{}
	}
}

// TestRound59UnlimitedConcurrencyEnablesCaptures covers APTV Ch. 7.5's "-1 表示不限":
// -1 must run captures through the uncapped high limit instead of disabling
// previews, while 0 still disables them.
func TestRound59UnlimitedConcurrencyEnablesCaptures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	dir := t.TempDir()
	frame := filepath.Join(dir, "frame.jpg")
	if err := os.WriteFile(frame, makeRound54JPEGBytes(t, 64, 36, color.RGBA{R: 30, G: 120, B: 210, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeFF := round59WriteFakeFFmpeg(t, frame, filepath.Join(dir, "args.log"), "")

	mgr := NewManager("", fakeFF, -1, 5*time.Second)
	defer mgr.CancelAll()
	if got := round59Concurrency(mgr); got != maxUnlimitedConcurrency {
		t.Fatalf("NewManager(-1) concurrency = %d, want %d", got, maxUnlimitedConcurrency)
	}

	mgr.Configure(-1, 5*time.Second)
	if got := round59Concurrency(mgr); got != maxUnlimitedConcurrency {
		t.Fatalf("Configure(-1) concurrency = %d, want %d", got, maxUnlimitedConcurrency)
	}
	res := round59WaitThumb(t, mgr, ThumbnailRequest{Key: "unlimited", StreamURL: "file://" + frame})
	if res.Err != nil || res.Image == nil {
		t.Fatalf("capture with concurrency -1 failed: %+v", res)
	}

	// 0 keeps meaning "previews disabled".
	mgr.Configure(0, 5*time.Second)
	if got := round59Concurrency(mgr); got != 0 {
		t.Fatalf("Configure(0) concurrency = %d, want 0", got)
	}
	disabled := make(chan struct{}, 1)
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{Key: "disabled", StreamURL: "file://" + frame}, func(ThumbnailResult) {
		disabled <- struct{}{}
	})
	select {
	case <-disabled:
		t.Fatal("concurrency 0 still ran a capture")
	case <-time.After(150 * time.Millisecond):
	}
}

// TestRound59RTSPThumbnailAlwaysUsesTCP covers APTV Ch. 7.5 L1515 & Ch. 12.3:
// RTSP thumbnail grabs always pass -rtsp_transport tcp, regardless of the
// per-request RTSPOverTCP preference.
func TestRound59RTSPThumbnailAlwaysUsesTCP(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	dir := t.TempDir()
	frame := filepath.Join(dir, "frame.jpg")
	if err := os.WriteFile(frame, makeRound54JPEGBytes(t, 64, 36, color.RGBA{R: 200, G: 60, B: 40, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(dir, "args.log")
	fakeFF := round59WriteFakeFFmpeg(t, frame, argsFile,
		"Input #0, rtsp, from 'rtsp://example.test/live':\n"+
			"  Stream #0:0: Video: h264 (High), yuv420p, 1920x1080, 50 fps, 50 tbr\n"+
			"Output #0, image2, to 'out.jpg':\n"+
			"  Stream #0:0: Video: mjpeg, yuv420p, 360x202\n")

	mgr := NewManager("", fakeFF, 2, 5*time.Second)
	defer mgr.CancelAll()
	img, out, err := mgr.grabFrameSync(context.Background(), fakeFF, ThumbnailRequest{
		Key:         "rtsp-no-tcp-pref",
		StreamURL:   "rtsp://example.test/live",
		RTSPOverTCP: false,
	})
	if err != nil || img == nil {
		t.Fatalf("grabFrameSync(rtsp) failed: img=%v err=%v", img != nil, err)
	}
	if out != "" {
		t.Cleanup(func() { _ = os.Remove(out) })
	}

	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	transportAt := -1
	for i, arg := range args {
		if arg == "-rtsp_transport" {
			if transportAt != -1 {
				t.Fatalf("ffmpeg argv repeats -rtsp_transport: %v", args)
			}
			transportAt = i
		}
	}
	if transportAt < 0 || transportAt+1 >= len(args) || args[transportAt+1] != "tcp" {
		t.Fatalf("RTSP thumbnail args missing '-rtsp_transport tcp':\n%v", args)
	}
}

// TestRound59ThumbnailCachesFPS covers APTV Ch. 7.5/12.3: the FPS parsed from
// the same FFmpeg stderr line as the resolution is cached with zero extra
// FFmpeg processes.
func TestRound59ThumbnailCachesFPS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	dir := t.TempDir()
	frame := filepath.Join(dir, "frame.jpg")
	if err := os.WriteFile(frame, makeRound54JPEGBytes(t, 64, 36, color.RGBA{R: 50, G: 200, B: 90, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeFF := round59WriteFakeFFmpeg(t, frame, filepath.Join(dir, "args.log"),
		"Input #0, hls, from 'http://example.test/live.m3u8':\n"+
			"  Stream #0:0: Video: h264 (High), yuv420p, 1920x1080 [SAR 1:1 DAR 16:9], 50 fps, 50 tbr\n"+
			"Stream mapping:\n"+
			"  Stream #0:0 -> #0:0 (h264 (native) -> mjpeg (native))\n"+
			"Output #0, image2, to 'out.jpg':\n"+
			"  Stream #0:0: Video: mjpeg, yuv420p, 360x202\n")

	mgr := NewManager("", fakeFF, 2, 5*time.Second)
	defer mgr.CancelAll()
	res := round59WaitThumb(t, mgr, ThumbnailRequest{Key: "ch-fps", StreamURL: "file://" + frame})
	if res.Err != nil || res.Image == nil {
		t.Fatalf("capture failed: %+v", res)
	}

	if got := mgr.GetFPS("ch-fps"); got != 50 {
		t.Fatalf("GetFPS(ch-fps) = %g, want 50", got)
	}
	meta, ok := mgr.GetStreamMeta("ch-fps")
	if !ok || meta.Width != 1920 || meta.Height != 1080 || meta.FPS != 50 {
		t.Fatalf("GetStreamMeta(ch-fps) = %+v, %v", meta, ok)
	}
	if label, ok := mgr.GetResolution("ch-fps"); !ok || label != "1080P" {
		t.Fatalf("GetResolution(ch-fps) = (%q, %v), want 1080P", label, ok)
	}
	if fps := mgr.GetFPS(""); fps != 0 {
		t.Fatalf("GetFPS(\"\") = %g, want 0", fps)
	}
	if fps := mgr.GetFPS("missing"); fps != 0 {
		t.Fatalf("GetFPS(missing) = %g, want 0", fps)
	}
}

// TestRound59ParseFFmpegVideoStreamMetaFPS covers the stderr parsing of the FPS
// badge, including display-rate preference, tbr fallback, and stream mapping.
func TestRound59ParseFFmpegVideoStreamMetaFPS(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stderr  string
		width   int
		height  int
		wantFPS float64
	}{
		{
			name:    "fps field",
			stderr:  "Input #0, hls:\n  Stream #0:0: Video: h264, yuv420p, 1920x1080, 50 fps\n",
			width:   1920,
			height:  1080,
			wantFPS: 50,
		},
		{
			name:    "decimal fps wins over tbr",
			stderr:  "Input #0, hls:\n  Stream #0:0: Video: h264, yuv420p, 1280x720, 29.97 fps, 30 tbr\n",
			width:   1280,
			height:  720,
			wantFPS: 29.97,
		},
		{
			name:    "fps default suffix",
			stderr:  "Input #0, mp4:\n  Stream #0:1(eng): Video: h264, yuv420p, 640x360 [SAR 1:1 DAR 16:9], 25 fps (default)\n",
			width:   640,
			height:  360,
			wantFPS: 25,
		},
		{
			name:    "tbr fallback",
			stderr:  "Input #0, mpegts:\n  Stream #0:0: Video: mpeg2video, yuv420p, 720x576, 25 tbr\n",
			width:   720,
			height:  576,
			wantFPS: 25,
		},
		{
			name: "mapped stream wins",
			stderr: "Input #0, matroska,webm:\n" +
				"  Stream #0:0: Video: h264, yuv420p, 160x96, 25 fps\n" +
				"  Stream #0:1: Video: hevc, yuv420p, 3840x2160, 60 fps (default)\n" +
				"Stream mapping:\n" +
				"  Stream #0:1 -> #0:0 (hevc (native) -> mjpeg (native))\n" +
				"Output #0, image2, to 'out.jpg':\n" +
				"  Stream #0:0: Video: mjpeg, yuv420p, 360x202, 25 fps\n",
			width:   3840,
			height:  2160,
			wantFPS: 60,
		},
		{
			name:    "output section ignored",
			stderr:  "Output #0, image2, to 'out.jpg':\n  Stream #0:0: Video: mjpeg, yuv420p, 360x202, 25 fps\n",
			width:   0,
			height:  0,
			wantFPS: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, h, fps := parseFFmpegVideoStreamMeta(tc.stderr)
			if w != tc.width || h != tc.height || fps != tc.wantFPS {
				t.Fatalf("parseFFmpegVideoStreamMeta = (%d, %d, %g), want (%d, %d, %g)",
					w, h, fps, tc.width, tc.height, tc.wantFPS)
			}
			// The resolution-only wrapper keeps the existing contract.
			if wrapperW, wrapperH := parseFFmpegVideoResolution(tc.stderr); wrapperW != tc.width || wrapperH != tc.height {
				t.Fatalf("parseFFmpegVideoResolution = (%d, %d), want (%d, %d)", wrapperW, wrapperH, tc.width, tc.height)
			}
		})
	}
}
