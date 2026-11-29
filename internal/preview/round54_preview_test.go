package preview

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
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

func TestRound54FormatResolutionLabel(t *testing.T) {
	cases := []struct {
		w, h int
		want string
	}{
		{3840, 2160, "4K"},
		{4096, 2160, "4K"},
		{7680, 4320, "4K"},
		{1920, 1080, "1080P"},
		{2560, 1440, "1080P"},
		{1280, 720, "720P"},
		{1366, 768, "720P"},
		{720, 576, "576P"},
		{640, 480, "480P"},
		{160, 90, "90P"},
		{0, 1080, "1080P"},
		{0, 0, ""},
		{1920, 0, ""},
		{-1, 1080, ""},
		{1920, -1080, ""},
	}
	for _, tc := range cases {
		if got := FormatResolutionLabel(tc.w, tc.h); got != tc.want {
			t.Errorf("FormatResolutionLabel(%d, %d) = %q, want %q", tc.w, tc.h, got, tc.want)
		}
	}
}

func TestRound54SetGetResolutionAndConcurrency(t *testing.T) {
	mgr := NewManager(t.TempDir(), "", 1, 2*time.Second)

	if label, ok := mgr.GetResolution(""); ok || label != "" {
		t.Fatalf("empty key got (%q, %v), want (\"\", false)", label, ok)
	}
	if label, ok := mgr.GetResolution("missing"); ok || label != "" {
		t.Fatalf("missing key got (%q, %v), want (\"\", false)", label, ok)
	}

	// Invalid dimensions or empty key must be ignored.
	mgr.SetResolution("", 1920, 1080)
	mgr.SetResolution("ch-invalid", 1920, 0)
	mgr.SetResolution("ch-neg", -1, 720)
	if _, ok := mgr.GetResolution("ch-invalid"); ok {
		t.Fatal("invalid resolution should not be stored")
	}
	if _, ok := mgr.GetResolution("ch-neg"); ok {
		t.Fatal("negative width resolution should not be stored")
	}

	mgr.SetResolution("ch-1", 1920, 1080)
	if label, ok := mgr.GetResolution("ch-1"); !ok || label != "1080P" {
		t.Fatalf("GetResolution(ch-1) = (%q, %v), want (1080P, true)", label, ok)
	}
	mgr.SetResolution("ch-1", 3840, 2160)
	if label, ok := mgr.GetResolution("ch-1"); !ok || label != "4K" {
		t.Fatalf("updated GetResolution(ch-1) = (%q, %v), want (4K, true)", label, ok)
	}

	// Concurrent reads and writes must be race-free.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				mgr.SetResolution("ch-race", 1280, 720+(id+j)%2*360)
				_, _ = mgr.GetResolution("ch-race")
			}
		}(i)
	}
	wg.Wait()
	if label, ok := mgr.GetResolution("ch-race"); !ok || (label != "720P" && label != "1080P") {
		t.Fatalf("GetResolution(ch-race) = (%q, %v)", label, ok)
	}

	if err := mgr.ClearCache(); err != nil {
		t.Fatalf("ClearCache: %v", err)
	}
	if label, ok := mgr.GetResolution("ch-1"); ok || label != "" {
		t.Fatalf("resolution survived ClearCache: (%q, %v)", label, ok)
	}
}

func TestRound54ParseFFmpegVideoResolutionAndGrabCapture(t *testing.T) {
	t.Run("parse_stderr_samples", func(t *testing.T) {
		samples := []struct {
			name   string
			stderr string
			w, h   int
		}{
			{
				name: "1080p_input_ignores_scaled_output",
				stderr: "Input #0, hls, from 'http://example.test/live.m3u8':\n" +
					"  Stream #0:0: Video: h264 (High), yuv420p(tv, bt709), 1920x1080 [SAR 1:1 DAR 16:9], 25 fps\n" +
					"Stream mapping:\n" +
					"  Stream #0:0 -> #0:0\n" +
					"Output #0, image2, to '/tmp/out.jpg':\n" +
					"  Stream #0:0: Video: mjpeg, yuvj420p, 360x202 [SAR 1:1 DAR 16:9], q=2-31\n",
				w: 1920, h: 1080,
			},
			{
				name: "4k_hevc_mpegts_with_pid",
				stderr: "Input #0, mpegts, from 'http://example.test/uhd.ts':\n" +
					"  Stream #0:0[0x100](und): Video: hevc (Main 10) ([36][0][0][0] / 0x0024), yuv420p10le(tv, bt2020nc/bt2020/smpte2084), 3840x2160, 50 fps\n",
				w: 3840, h: 2160,
			},
			{
				name: "720p_no_space_before_bracket",
				stderr: "Input #0, mp4:\n" +
					"  Stream #0:1(eng): Video: h264, yuv420p, 1280x720[SAR 1:1 DAR 16:9], 30 fps\n",
				w: 1280, h: 720,
			},
			{
				name: "output_only_ignored",
				stderr: "Output #0, image2, to '/tmp/out.jpg':\n" +
					"  Stream #0:0: Video: mjpeg, yuv420p, 360x202\n",
				w: 0, h: 0,
			},
			{
				name: "multi_track_uses_ffmpeg_mapped_stream",
				stderr: "Input #0, matroska,webm, from '/tmp/multi.mkv':\n" +
					"  Stream #0:0: Video: h264 (High), yuv420p(tv, progressive), 160x96 [SAR 1:1 DAR 5:3], 25 fps\n" +
					"  Stream #0:1: Video: h264 (High), yuv420p(tv, progressive), 640x360 [SAR 1:1 DAR 16:9], 25 fps (default)\n" +
					"Stream mapping:\n" +
					"  Stream #0:1 -> #0:0 (h264 (native) -> mjpeg (native))\n" +
					"Output #0, image2, to '/tmp/out.jpg':\n" +
					"  Stream #0:0: Video: mjpeg, yuv420p, 360x202\n",
				w: 640, h: 360,
			},
			{
				name: "multi_track_filtergraph_mapping",
				stderr: "Input #0, matroska,webm, from '/tmp/multi.mkv':\n" +
					"  Stream #0:0: Video: h264, yuv420p, 160x96, 25 fps\n" +
					"  Stream #0:1[0x101](und): Video: h264, yuv420p, 640x360 [SAR 1:1 DAR 16:9], 25 fps (default)\n" +
					"Stream mapping:\n" +
					"  Stream #0:1 (h264) -> scale:default\n" +
					"  scale:default -> Stream #0:0 (mjpeg)\n" +
					"Output #0, image2, to '/tmp/out.jpg':\n" +
					"  Stream #0:0: Video: mjpeg, yuv420p, 360x202\n",
				w: 640, h: 360,
			},
			{
				name: "output_before_stream_mapping_ignores_output_dims",
				stderr: "Input #0, mp4, from '/tmp/multi.mp4':\n" +
					"  Stream #0:0: Audio: aac, 48000 Hz, stereo\n" +
					"  Stream #0:1: Video: h264, yuv420p, 160x96, 25 fps\n" +
					"  Stream #0:2: Video: h264, yuv420p, 1280x720, 25 fps (default)\n" +
					"Output #0, image2, to '/tmp/out.jpg':\n" +
					"  Stream #0:0: Video: mjpeg, yuv420p, 360x202\n" +
					"Stream mapping:\n" +
					"  Stream #0:2 -> #0:0 (h264 (native) -> mjpeg (native))\n",
				w: 1280, h: 720,
			},
		}
		for _, tc := range samples {
			t.Run(tc.name, func(t *testing.T) {
				gotW, gotH := parseFFmpegVideoResolution(tc.stderr)
				if gotW != tc.w || gotH != tc.h {
					t.Fatalf("parseFFmpegVideoResolution = (%d, %d), want (%d, %d)", gotW, gotH, tc.w, tc.h)
				}
			})
		}
	})

	t.Run("grab_records_resolution_from_fake_ffmpeg_stderr", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("uses POSIX shell fixture")
		}
		dir := t.TempDir()
		jpgPath := filepath.Join(dir, "frame.jpg")
		if err := os.WriteFile(jpgPath, makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 40, G: 120, B: 220, A: 255}), 0o644); err != nil {
			t.Fatal(err)
		}
		fakeFF := filepath.Join(dir, "ffmpeg")
		script := "#!/bin/sh\n" +
			"for last; do :; done\n" +
			"cp \"" + jpgPath + "\" \"$last\"\n" +
			"cat >&2 <<'EOF'\n" +
			"Input #0, hls, from 'http://example.test/live.m3u8':\n" +
			"  Stream #0:0: Video: h264 (High), yuv420p, 1920x1080 [SAR 1:1 DAR 16:9], 25 fps\n" +
			"Output #0, image2, to 'out.jpg':\n" +
			"  Stream #0:0: Video: mjpeg, yuv420p, 360x202\n" +
			"EOF\n"
		if err := os.WriteFile(fakeFF, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}

		mgr := NewManager(filepath.Join(dir, "cache"), fakeFF, 1, 3*time.Second)
		defer mgr.CancelAll()

		done := make(chan ThumbnailResult, 1)
		mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
			Key:       "ch-hd",
			StreamURL: "file://" + jpgPath,
		}, func(res ThumbnailResult) {
			done <- res
		})
		select {
		case res := <-done:
			if res.Err != nil || res.Image == nil {
				t.Fatalf("RequestThumbnail failed: %+v", res)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for RequestThumbnail")
		}

		if got, ok := mgr.GetResolution("ch-hd"); !ok || got != "1080P" {
			t.Fatalf("GetResolution(ch-hd) = (%q, %v), want (1080P, true)", got, ok)
		}
	})

	t.Run("real_ffmpeg_captures_original_resolution", func(t *testing.T) {
		ff := FindFFmpeg("")
		if ff == "" {
			t.Skip("ffmpeg unavailable")
		}
		dir := t.TempDir()
		clip := filepath.Join(dir, "clip720.mp4")
		cmd := exec.Command(ff, "-y", "-f", "lavfi", "-i", "color=c=green:s=1280x720:d=0.2", "-c:v", "libx264", "-pix_fmt", "yuv420p", clip)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("unable to generate sample mp4: %v (%s)", err, out)
		}

		mgr := NewManager(filepath.Join(dir, "cache"), ff, 1, 5*time.Second)
		defer mgr.CancelAll()

		img, _, err := mgr.grabFrameSync(context.Background(), ff, ThumbnailRequest{
			Key:       "real-720",
			StreamURL: clip,
		})
		if err != nil || img == nil {
			t.Fatalf("grabFrameSync failed: img=%v err=%v", img != nil, err)
		}
		if img.Bounds().Dx() != 360 {
			t.Fatalf("expected scaled thumbnail width 360, got %d", img.Bounds().Dx())
		}
		if got, ok := mgr.GetResolution("real-720"); !ok || got != "720P" {
			t.Fatalf("GetResolution(real-720) = (%q, %v), want (720P, true)", got, ok)
		}
	})

	t.Run("real_ffmpeg_multi_track_reports_selected_default_track_resolution", func(t *testing.T) {
		ff := FindFFmpeg("")
		if ff == "" {
			t.Skip("ffmpeg unavailable")
		}
		dir := t.TempDir()
		clip := filepath.Join(dir, "multi_track.mkv")
		cmd := exec.Command(ff, "-y",
			"-f", "lavfi", "-i", "color=c=red:s=160x96:d=0.2",
			"-f", "lavfi", "-i", "color=c=blue:s=640x360:d=0.2",
			"-map", "0:v", "-map", "1:v",
			"-c:v", "libx264", "-pix_fmt", "yuv420p",
			"-disposition:v:0", "0", "-disposition:v:1", "default",
			clip,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("unable to generate multi-track mkv: %v (%s)", err, out)
		}

		mgr := NewManager(filepath.Join(dir, "cache"), ff, 1, 5*time.Second)
		defer mgr.CancelAll()

		img, _, err := mgr.grabFrameSync(context.Background(), ff, ThumbnailRequest{
			Key:       "real-multi-360",
			StreamURL: clip,
		})
		if err != nil || img == nil {
			t.Fatalf("grabFrameSync failed: img=%v err=%v", img != nil, err)
		}
		if got, ok := mgr.GetResolution("real-multi-360"); !ok || got != "360P" {
			t.Fatalf("GetResolution(real-multi-360) = (%q, %v), want (360P, true)", got, ok)
		}
	})
}

func TestRound54IsThumbnailStaleFreshStaleAndDiskModTime(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, "", 1, 2*time.Second)

	// Missing key or non-positive maxAge must not be stale.
	if mgr.IsThumbnailStale("missing", time.Minute) {
		t.Fatal("missing thumbnail reported as stale")
	}
	if mgr.IsThumbnailStale("", time.Minute) {
		t.Fatal("empty key reported as stale")
	}

	// Fresh in-memory thumbnail.
	mgr.storeMemThumb("mem-fresh", makeRound54SolidImage(16, 16, color.RGBA{R: 10, G: 200, B: 10, A: 255}), "")
	if mgr.IsThumbnailStale("mem-fresh", 0) {
		t.Fatal("maxAge<=0 should return false")
	}
	if mgr.IsThumbnailStale("mem-fresh", time.Minute) {
		t.Fatal("freshly stored thumbnail should not be stale")
	}

	// Backdate capturedAt in memory to verify staleness transition.
	mgr.mu.Lock()
	mgr.capturedAt["mem-fresh"] = time.Now().Add(-2 * time.Minute)
	mgr.mu.Unlock()
	if !mgr.IsThumbnailStale("mem-fresh", time.Minute) {
		t.Fatal("2-minute-old in-memory thumbnail should be stale for 1m maxAge")
	}
	if mgr.IsThumbnailStale("mem-fresh", 5*time.Minute) {
		t.Fatal("2-minute-old in-memory thumbnail should not be stale for 5m maxAge")
	}

	// Disk cache ModTime seeding (stale file).
	const oldDiskKey = "disk-old"
	oldDiskPath := mgr.diskPath(oldDiskKey)
	if err := os.WriteFile(oldDiskPath, makeRound54JPEGBytes(t, 16, 16, color.RGBA{R: 200, G: 30, B: 30, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(oldDiskPath, twoHoursAgo, twoHoursAgo); err != nil {
		t.Fatal(err)
	}
	registerDiskThumbForTest(t, mgr, oldDiskKey)

	// Before GetThumbnail (disk-only): stale for 1h, fresh for 3h.
	if !mgr.IsThumbnailStale(oldDiskKey, time.Hour) {
		t.Fatal("disk thumbnail aged 2h should be stale before load for 1h maxAge")
	}
	if mgr.IsThumbnailStale(oldDiskKey, 3*time.Hour) {
		t.Fatal("disk thumbnail aged 2h should not be stale before load for 3h maxAge")
	}

	// Load from disk into memory: capturedAt must be seeded from ModTime (not time.Now()).
	if img, ok := mgr.GetThumbnail(oldDiskKey); !ok || img == nil {
		t.Fatal("GetThumbnail failed to load disk thumbnail")
	}
	if !mgr.IsThumbnailStale(oldDiskKey, time.Hour) {
		t.Fatal("disk thumbnail aged 2h should remain stale after GetThumbnail seeds ModTime")
	}
	if mgr.IsThumbnailStale(oldDiskKey, 3*time.Hour) {
		t.Fatal("disk thumbnail aged 2h should remain fresh for 3h maxAge after GetThumbnail")
	}

	// Fresh disk file must report non-stale before and after GetThumbnail.
	const freshDiskKey = "disk-fresh"
	if err := os.WriteFile(mgr.diskPath(freshDiskKey), makeRound54JPEGBytes(t, 16, 16, color.RGBA{R: 30, G: 30, B: 200, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	registerDiskThumbForTest(t, mgr, freshDiskKey)
	if mgr.IsThumbnailStale(freshDiskKey, time.Minute) {
		t.Fatal("fresh disk thumbnail should not be stale before load")
	}
	if _, ok := mgr.GetThumbnail(freshDiskKey); !ok {
		t.Fatal("GetThumbnail failed for fresh disk thumbnail")
	}
	if mgr.IsThumbnailStale(freshDiskKey, time.Minute) {
		t.Fatal("fresh disk thumbnail should not be stale after load")
	}
}

func TestRound54RequestRefreshKeepsExistingUntilSuccess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	redJPEG := makeRound54JPEGBytes(t, 16, 16, color.RGBA{R: 230, G: 20, B: 20, A: 255})
	greenJPEG := makeRound54JPEGBytes(t, 16, 16, color.RGBA{R: 20, G: 230, B: 20, A: 255})
	greenPath := filepath.Join(dir, "green.jpg")
	if err := os.WriteFile(greenPath, greenJPEG, 0o644); err != nil {
		t.Fatal(err)
	}

	modeFile := filepath.Join(dir, "mode")
	startedFile := filepath.Join(dir, "started")
	releaseFile := filepath.Join(dir, "release")
	fakeFF := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"printf '1' > \"" + startedFile + "\"\n" +
		"while [ ! -f \"" + releaseFile + "\" ]; do sleep 0.02; done\n" +
		"mode=$(cat \"" + modeFile + "\")\n" +
		"if [ \"$mode\" = \"fail\" ]; then\n" +
		"  echo 'stream unavailable' >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"for last; do :; done\n" +
		"cp \"" + greenPath + "\" \"$last\"\n" +
		"echo 'Input #0, hls:' >&2\n" +
		"echo '  Stream #0:0: Video: hevc, yuv420p, 3840x2160 [SAR 1:1 DAR 16:9], 50 fps' >&2\n"
	if err := os.WriteFile(fakeFF, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cacheDir, fakeFF, 1, 5*time.Second)
	defer mgr.CancelAll()

	const key = "ch-refresh"
	// Seed existing RED thumbnail on disk & in memory.
	if err := os.WriteFile(mgr.diskPath(key), redJPEG, 0o644); err != nil {
		t.Fatal(err)
	}
	registerDiskThumbForTest(t, mgr, key)
	initialImg, ok := mgr.GetThumbnail(key)
	if !ok || initialImg == nil {
		t.Fatal("failed to load initial RED thumbnail")
	}
	isRed := func(img image.Image) bool {
		r, g, _, _ := img.At(8, 8).RGBA()
		return r > g*2
	}
	isGreen := func(img image.Image) bool {
		r, g, _, _ := img.At(8, 8).RGBA()
		return g > r*2
	}
	if !isRed(initialImg) {
		t.Fatal("initial thumbnail is not red")
	}

	// Mark stale and trigger a FAILING refresh: existing RED thumbnail must remain throughout and after failure.
	mgr.InvalidateThumbnails([]string{key})
	if err := os.WriteFile(modeFile, []byte("fail"), 0o644); err != nil {
		t.Fatal(err)
	}
	doneCh := make(chan string, 2)
	mgr.RequestRefresh(key, "file://"+greenPath, "TestUA", map[string]string{"X-Test": "1"}, nil, "", true, false, func(k string) {
		doneCh <- k
	})

	// Wait until fake ffmpeg starts.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(startedFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for failing refresh to start")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// While refresh is in-flight, existing RED thumbnail must still be served!
	if cur, ok := mgr.GetThumbnail(key); !ok || !isRed(cur) {
		t.Fatal("existing RED thumbnail was cleared while refresh was in-flight")
	}

	// Release the failing job and wait for inFlight to clear.
	if err := os.WriteFile(releaseFile, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		mgr.mu.Lock()
		_, busy := mgr.inFlight[key]
		mgr.mu.Unlock()
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for failing refresh to finish")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// After failure: existing RED thumbnail must STILL be intact, and onDone must NOT have fired.
	select {
	case k := <-doneCh:
		t.Fatalf("onDone unexpectedly fired on failed refresh for %q", k)
	default:
	}
	if cur, ok := mgr.GetThumbnail(key); !ok || !isRed(cur) {
		t.Fatal("existing RED thumbnail was lost after failed refresh")
	}
	if !mgr.IsThumbnailStale(key, time.Hour) {
		t.Fatal("thumbnail should remain stale after failed refresh")
	}

	// Now invalidate (clears failure cooldown) and run a SUCCEEDING refresh to GREEN.
	_ = os.Remove(startedFile)
	_ = os.Remove(releaseFile)
	if err := os.WriteFile(modeFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr.InvalidateThumbnails([]string{key})
	mgr.RequestRefresh(key, "file://"+greenPath, "TestUA", nil, nil, "", true, false, func(k string) {
		doneCh <- k
	})

	deadline = time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(startedFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for succeeding refresh to start")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Still RED while replacement grab is running.
	if cur, ok := mgr.GetThumbnail(key); !ok || !isRed(cur) {
		t.Fatal("existing RED thumbnail disappeared before replacement frame completed")
	}

	if err := os.WriteFile(releaseFile, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case gotKey := <-doneCh:
		if gotKey != key {
			t.Fatalf("onDone key = %q, want %q", gotKey, key)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RequestRefresh onDone")
	}

	// Replacement must now be GREEN, fresh, and have recorded 4K resolution.
	if cur, ok := mgr.GetThumbnail(key); !ok || !isGreen(cur) {
		t.Fatal("expected GREEN thumbnail after successful RequestRefresh")
	}
	if mgr.IsThumbnailStale(key, time.Hour) {
		t.Fatal("refreshed thumbnail should no longer be stale")
	}
	if res, ok := mgr.GetResolution(key); !ok || res != "4K" {
		t.Fatalf("GetResolution(%q) = (%q, %v), want (4K, true)", key, res, ok)
	}
}

func TestRound54InvalidateThumbnails(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, "", 1, 2*time.Second)

	// Safe no-op on empty/nil slice.
	mgr.InvalidateThumbnails(nil)
	mgr.InvalidateThumbnails([]string{""})

	// 1. Fresh in-memory thumbnail + untouched peer.
	mgr.storeMemThumb("mem-1", makeRound54SolidImage(12, 12, color.RGBA{R: 100, G: 100, B: 200, A: 255}), "")
	mgr.storeMemThumb("mem-keep", makeRound54SolidImage(12, 12, color.RGBA{R: 50, G: 200, B: 50, A: 255}), "")

	// 2. Fresh disk-only thumbnail (not loaded in memory yet).
	if err := os.WriteFile(mgr.diskPath("disk-1"), makeRound54JPEGBytes(t, 12, 12, color.RGBA{R: 200, G: 100, B: 50, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	registerDiskThumbForTest(t, mgr, "disk-1")

	// Simulate an active failure cooldown on mem-1.
	mgr.mu.Lock()
	mgr.failedAt["mem-1"] = time.Now()
	mgr.mu.Unlock()

	mgr.InvalidateThumbnails([]string{"mem-1", "disk-1", "nonexistent"})

	// mem-1: marked stale, existing bitmap kept, failedAt cleared.
	if !mgr.IsThumbnailStale("mem-1", time.Hour) {
		t.Fatal("mem-1 should be stale after InvalidateThumbnails")
	}
	if img, ok := mgr.GetThumbnail("mem-1"); !ok || img == nil {
		t.Fatal("InvalidateThumbnails should preserve existing mem-1 bitmap until refreshed")
	}
	mgr.mu.Lock()
	_, hasFail := mgr.failedAt["mem-1"]
	mgr.mu.Unlock()
	if hasFail {
		t.Fatal("InvalidateThumbnails should clear failedAt cooldown for invalidated key")
	}

	// disk-1: marked stale both before AND after loading from disk into memory.
	if !mgr.IsThumbnailStale("disk-1", time.Hour) {
		t.Fatal("disk-1 should be stale before load after InvalidateThumbnails")
	}
	if img, ok := mgr.GetThumbnail("disk-1"); !ok || img == nil {
		t.Fatal("disk-1 should still load its existing disk bitmap after InvalidateThumbnails")
	}
	if !mgr.IsThumbnailStale("disk-1", time.Hour) {
		t.Fatal("disk-1 should remain stale after disk load until freshly re-captured")
	}

	// Storing a newly captured frame clears the stale flag.
	mgr.storeMemThumb("disk-1", makeRound54SolidImage(12, 12, color.RGBA{R: 10, G: 10, B: 240, A: 255}), "")
	if mgr.IsThumbnailStale("disk-1", time.Hour) {
		t.Fatal("disk-1 should become fresh after storing a new capture")
	}

	// Unrelated key stays fresh; nonexistent key reports false.
	if mgr.IsThumbnailStale("mem-keep", time.Hour) {
		t.Fatal("unrelated key mem-keep should not be marked stale")
	}
	if mgr.IsThumbnailStale("nonexistent", time.Hour) {
		t.Fatal("nonexistent key must not report stale")
	}
}
