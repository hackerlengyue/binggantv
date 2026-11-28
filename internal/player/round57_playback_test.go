package player

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/video"
)

const round57NativeHLSURL = "KANKAN_TEST_NATIVE_HLS_URL"

func TestMain(m *testing.M) {
	if target := os.Getenv(round57NativeHLSURL); runtime.GOOS == "darwin" && target != "" {
		// AVFoundation schedules HTTP loading on the process's main run loop.
		result := make(chan error, 1)
		mygo.App.SetActivationPolicy(mygo.ActivationPolicyProhibited)
		mygo.App.WhenReady(func() {
			go func() {
				result <- round57CheckNativeVideo(target)
				mygo.App.Quit()
			}()
		})
		err := mygo.App.Run()
		if err == nil {
			err = <-result
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// Keep the earlier local-codec regression tests exercising the same decision.
func localVideoNeedsTranscode(ctx context.Context, opts StreamOptions) bool {
	_, _, transcode, _, _, _ := probeVideoOutputStrategy(ctx, opts)
	return transcode
}

func TestRound57DisguisedFMP4Proxy(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init.gif\"\n#EXTINF:2,\nseg_00000.avif\n#EXT-X-ENDLIST\n")
		case "/ts.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\nseg_00000.jpg\n#EXT-X-ENDLIST\n")
		case "/init.gif":
			w.Header().Set("Content-Type", "image/gif")
			fmt.Fprint(w, "init bytes")
		case "/seg_00000.avif":
			w.Header().Set("Content-Type", "application/octet-stream; charset=binary")
			http.ServeContent(w, r, "seg_00000.avif", time.Time{}, strings.NewReader("media bytes"))
		case "/seg_00000.jpg":
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "MPEG-TS bytes")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)
	relay := NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, tc := range []struct {
		path      string
		fragments []string
		want      []string
		content   string
	}{
		{"/live.m3u8", []string{".mp4", ".m4s"}, []string{"init bytes", "media bytes"}, "video/mp4"},
		{"/ts.m3u8", []string{".ts"}, []string{"MPEG-TS bytes"}, "video/mp2t"},
	} {
		sess, err := relay.StartSession(ctx, StreamOptions{URL: origin.URL + tc.path, DisableSystemProxy: true})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()
		playlist := string(round53Fetch(t, ctx, sess.LocalURL))
		base, _ := url.Parse(sess.LocalURL)
		var resources []string
		for line := range strings.SplitSeq(playlist, "\n") {
			if attrs, ok := strings.CutPrefix(line, "#EXT-X-MAP:"); ok {
				resources = append(resources, strings.TrimPrefix(strings.TrimSuffix(attrs, `"`), `URI="`))
			} else if strings.HasPrefix(line, "/proxy/") {
				resources = append(resources, line)
			}
		}
		if len(resources) != len(tc.fragments) {
			t.Fatalf("unexpected proxy playlist:\n%s", playlist)
		}
		for i, resource := range resources {
			target, err := base.Parse(resource)
			if err != nil || filepath.Ext(target.Path) != tc.fragments[i] {
				t.Fatalf("media URL = %q, error = %v", resource, err)
			}
			body, header, status := round57Get(t, ctx, target.String(), "")
			if status != http.StatusOK || header.Get("Content-Type") != tc.content || string(body) != tc.want[i] {
				t.Fatalf("GET %s = %d %s %q", target, status, header.Get("Content-Type"), body)
			}
			if tc.fragments[i] == ".m4s" {
				partial, headers, status := round57Get(t, ctx, target.String(), "bytes=6-")
				if status != http.StatusPartialContent || headers.Get("Content-Type") != "video/mp4" ||
					headers.Get("Content-Range") != "bytes 6-10/11" || string(partial) != "bytes" {
					t.Fatalf("ranged media = %d %v %q", status, headers, partial)
				}
			}
		}
	}
}

func round57Get(t *testing.T, ctx context.Context, target, byteRange string) ([]byte, http.Header, int) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return body, resp.Header, resp.StatusCode
}

func TestRound57VariantSelectionAvoidsAudioOnly(t *testing.T) {
	const audio = "#EXT-X-STREAM-INF:BANDWIDTH=64000,CODECS=\"mp4a.40.2,ec-3\"\naudio.m3u8\n"
	const highAudio = "#EXT-X-STREAM-INF:BANDWIDTH=128000,CODECS=\"opus\"\nhq-audio.m3u8\n"
	const low = "#EXT-X-STREAM-INF:BANDWIDTH=500000,CODECS=\"avc1.42E01E,mp4a.40.2\"\nlow.m3u8\n"
	const high = "#EXT-X-STREAM-INF:BANDWIDTH=3000000,RESOLUTION=1280x720\nhigh.m3u8\n"
	for _, tc := range []struct {
		name, body                  string
		wantMain, wantHigh, wantLow string
	}{
		{"mixed", audio + low + high + highAudio, "low.m3u8", "high.m3u8", "low.m3u8"},
		{"only audio", audio + highAudio, "audio.m3u8", "hq-audio.m3u8", "audio.m3u8"},
		{"video group", audio + "#EXT-X-STREAM-INF:BANDWIDTH=500000,VIDEO=\"cam\",CODECS=\"mp4a.40.2\"\ncam.m3u8\n",
			"cam.m3u8", "cam.m3u8", "cam.m3u8"},
		{"missing codecs", audio + "#EXT-X-STREAM-INF:BANDWIDTH=500000\nunknown.m3u8\n",
			"unknown.m3u8", "unknown.m3u8", "unknown.m3u8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			master, err := ParseMasterPlaylist("#EXTM3U\n" + tc.body)
			if err != nil {
				t.Fatal(err)
			}
			for pref, want := range map[PreferredDPI]string{DPIMain: tc.wantMain, DPIHigh: tc.wantHigh, DPILow: tc.wantLow} {
				if got, ok := SelectVariant(master, pref); !ok || got.URI != want {
					t.Errorf("%s selected %q, want %q", pref, got.URI, want)
				}
			}
		})
	}
}

func TestRound57ExtensionlessHTTPMediaRouting(t *testing.T) {
	ffmpeg, ffprobe := round55MediaTools(t)
	flags := []string{"-f", "lavfi", "-i", "testsrc2=s=128x96:r=12:d=4",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=4", "-c:v", "libx264", "-g", "12", "-c:a", "aac"}
	mp4 := round51Generate(t, ffmpeg, "media.mp4", append(slices.Clone(flags), "-movflags", "+faststart")...)
	flv := round51Generate(t, ffmpeg, "media.flv", flags...)
	ts := round51Generate(t, ffmpeg, "media.ts", flags...)
	for _, tc := range []struct {
		name, contentType, mode string
		body                    []byte
	}{
		{"FLV signature", "application/octet-stream", "ffmpeg-hls", flv},
		{"FLV MIME", "video/x-flv", "ffmpeg-hls", flv},
		{"TS signature", "application/octet-stream", "ffmpeg-hls", ts},
		{"TS MIME", "video/mp2t", "ffmpeg-hls", ts},
		{"progressive MP4", "application/octet-stream", "hls-proxy", mp4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var heads atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					heads.Add(1)
				}
				w.Header().Set("Content-Type", tc.contentType)
				http.ServeContent(w, r, "opaque", time.Time{}, bytes.NewReader(tc.body))
			}))
			t.Cleanup(origin.Close)
			relay := NewRelayServer(false)
			t.Cleanup(func() { _ = relay.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			sess, err := relay.StartSession(ctx, StreamOptions{URL: origin.URL + "/channel", FFmpegPath: ffmpeg,
				FFprobePath: ffprobe, Timeout: 3 * time.Second, DisableSystemProxy: true})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Stop()
			if sess.RelayMode != tc.mode || heads.Load() != 1 {
				t.Fatalf("mode = %q, HEADs = %d, want %q and a single HTTP probe", sess.RelayMode, heads.Load(), tc.mode)
			}
			local, _ := url.Parse(sess.LocalURL)
			switch tc.mode {
			case "hls-proxy":
				body, header, status := round57Get(t, ctx, sess.LocalURL, "")
				if filepath.Ext(local.Path) != ".mp4" || status != http.StatusOK ||
					header.Get("Content-Type") != "video/mp4" || !bytes.Equal(body, mp4) {
					t.Fatalf("progressive proxy = %s, HTTP %d %v, %d bytes", sess.LocalURL, status, header, len(body))
				}
			case "ffmpeg-hls":
				playlist := round53Fetch(t, ctx, sess.LocalURL)
				segment := firstHLSSegment(playlist, false)
				if segment == "" {
					t.Fatalf("no TS segment in playlist:\n%s", playlist)
				}
				target, _ := local.Parse(segment)
				round53CheckSegment(t, ctx, ffmpeg, ffprobe, target.String(), "h264", "", 128, 96)
			}
		})
	}
}

func TestRound57HEVCTransportStreamOutputStrategy(t *testing.T) {
	ffmpeg, ffprobe := round55MediaTools(t)
	encoders, err := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-encoders").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(encoders, []byte(" libx265 ")) {
		t.Skip("HEVC fixture requires libx265")
	}
	ts := round51Generate(t, ffmpeg, "hevc.ts", "-f", "lavfi", "-i", "testsrc2=s=128x96:r=12:d=4",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=4", "-c:v", "libx265",
		"-x265-params", "pools=1:frame-threads=1:keyint=12:min-keyint=12:scenecut=0:log-level=error", "-c:a", "aac")
	const media = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nmedia.ts\n#EXT-X-ENDLIST\n"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/channel", "/media.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			http.ServeContent(w, r, "media.ts", time.Time{}, bytes.NewReader(ts))
		case "/live.m3u8", "/cctv1hd265.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, media)
		case "/master":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=200000,CODECS=\"hvc1.1.6.L93.B0,mp4a.40.2\"\nlive.m3u8\n")
		case "/redirect":
			http.Redirect(w, r, "/cctv1hd265.m3u8", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)
	for _, tc := range []struct {
		name, path  string
		force, hint bool
	}{
		{"raw TS without a codec hint", "/channel", false, false},
		{"forced HLS without a codec hint", "/live.m3u8", true, false},
		{"extensionless master with HEVC CODECS", "/master", false, true},
		{"extensionless redirected HLS", "/redirect", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := NewRelayServer(false)
			t.Cleanup(func() { _ = relay.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			opts := StreamOptions{URL: origin.URL + tc.path, ForceTransmux: tc.force,
				FFmpegPath: ffmpeg, FFprobePath: ffprobe, Timeout: 4 * time.Second, DisableSystemProxy: true}
			sess, err := relay.StartSession(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Stop()
			if runtime.GOOS != "darwin" {
				if tc.hint {
					if sess.RelayMode != "hls-proxy" {
						t.Fatalf("hinted native playlist mode = %q", sess.RelayMode)
					}
					return
				}
				raw := round53Fetch(t, ctx, sess.LocalURL)
				segment := firstHLSSegment(raw, false)
				if segment == "" {
					t.Fatalf("expected a transcoded TS segment:\n%s", raw)
				}
				target := strings.TrimSuffix(sess.LocalURL, "index.m3u8") + segment
				round53CheckSegment(t, ctx, ffmpeg, ffprobe, target, "h264", "Constrained Baseline", 128, 96)
				return
			}
			if sess.RelayMode != "ffmpeg-hls" {
				t.Fatalf("HEVC relay mode = %q", sess.RelayMode)
			}
			raw, header, status := round57Get(t, ctx, sess.LocalURL, "")
			segment := firstHLSSegment(raw, true)
			if status != http.StatusOK || header.Get("Content-Type") != "application/vnd.apple.mpegurl" ||
				!strings.Contains(string(raw), `#EXT-X-MAP:URI="init.mp4"`) || segment == "" {
				t.Fatalf("expected fMP4 HLS, got HTTP %d %v\n%s", status, header, raw)
			}
			for _, name := range []string{"init.mp4", segment} {
				target := strings.TrimSuffix(sess.LocalURL, "index.m3u8") + name
				body, headers, status := round57Get(t, ctx, target, "")
				if status != http.StatusOK || headers.Get("Content-Type") != "video/mp4" || len(body) == 0 {
					t.Errorf("local %s = %d %v (%d bytes)", name, status, headers, len(body))
				}
			}
			init := filepath.Join(sess.tempDir, "init.mp4")
			tag, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "v:0",
				"-show_entries", "stream=codec_tag_string", "-of", "csv=p=0", init).Output()
			if err != nil || strings.TrimSpace(string(tag)) != "hvc1" {
				t.Fatalf("MP4 video tag = %q, error = %v", tag, err)
			}
			round53CheckSegment(t, ctx, ffmpeg, ffprobe, sess.LocalURL, "hevc", "Main", 128, 96)
			if tc.path == "/channel" {
				executable, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(ctx, executable, "-test.run=^$")
				cmd.Env = append(os.Environ(), round57NativeHLSURL+"="+sess.LocalURL)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("native HEVC playback: %v\n%s", err, out)
				} else {
					t.Log(strings.TrimSpace(string(out)))
				}
			}
		})
	}
}

func round57CheckNativeVideo(target string) error {
	var p *ui.VideoPlayer
	var view *ui.Tester
	var err error
	mygo.RunOnMain(func() {
		p, err = video.OpenURL(target)
		if err == nil {
			p.SetMuted(true)
			view = ui.NewTester(func(c *ui.Context) { ui.Video(c, p).Size(128, 96) }, 128, 96)
		}
	})
	if err != nil {
		return err
	}
	defer mygo.RunOnMain(p.Close)
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	var ready bool
	var w, h int
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); <-ticker.C {
		mygo.RunOnMain(func() {
			view.Frame()
			ready, err = p.Ready(), p.Err()
			w, h = p.Size()
		})
		if err != nil {
			return err
		}
		if ready && w == 128 && h == 96 {
			fmt.Printf("AVFoundation Ready() = true, Size() = %dx%d\n", w, h)
			return nil
		}
	}
	return fmt.Errorf("AVFoundation did not decode a frame within 8s (Ready() = %t, Size() = %dx%d)", ready, w, h)
}

func TestRound57FFmpegHLSSegmentsMustExist(t *testing.T) {
	dir := t.TempDir()
	playlist := []byte("#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2,\nseg_00000.m4s\n#EXTINF:2,\nseg_00001.m4s\n")
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("seg_00001.m4s", "later segment")
	if hasReadyHLSSegment(dir, playlist, true) {
		t.Fatal("playlist was ready without the first segment")
	}
	write("seg_00000.m4s", "first segment")
	write("init.mp4", "")
	if hasReadyHLSSegment(dir, playlist, true) {
		t.Fatal("playlist was ready with an empty initialization segment")
	}
	write("init.mp4", "initialization segment")
	if !hasReadyHLSSegment(dir, playlist, true) {
		t.Fatal("non-empty first and init segments were not accepted")
	}
	write("seg_00000.m4s", "")
	if hasReadyHLSSegment(dir, playlist, true) {
		t.Fatal("playlist was ready with an empty first segment")
	}
}

func TestRound57FFmpegSecondOpenProbeFloor(t *testing.T) {
	opts := StreamOptions{URL: "https://example.test/live", SecondOpen: true, UseFMP4HLS: true, CopyVideoCodec: "HEVC"}
	args := strings.Join(BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.m4s", "index.m3u8", false), " ")
	for _, want := range []string{"-probesize 1048576 -analyzeduration 1500000", "-c:v copy -tag:v hvc1",
		"-hls_segment_type fmp4 -hls_fmp4_init_filename init.mp4", "-hls_segment_filename seg_%05d.m4s"} {
		if !strings.Contains(args, want) {
			t.Errorf("args lack %q: %s", want, args)
		}
	}
	opts.SecondOpen, opts.TranscodeVideo = false, true
	args = strings.Join(BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.m4s", "index.m3u8", false), " ")
	if !strings.Contains(args, "-c:v libx264 -preset ultrafast -tune zerolatency -pix_fmt yuv420p -force_key_frames expr:gte(t,n_forced*2)") ||
		strings.Contains(args, "-tag:v") || strings.Contains(args, "-probesize") {
		t.Fatalf("full-probe transcode arguments = %s", args)
	}
}

func round57FFmpegScript(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("FFmpeg process fixture requires a shell")
	}
	path := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\nfor playlist do :; done\ndir=${playlist%/*}\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRound57SessionExitErrAfterReady(t *testing.T) {
	ffmpeg := round57FFmpegScript(t, `
printf 'segment' > "$dir/seg_00000.ts"
printf '#EXTM3U\n#EXTINF:2,\nseg_00000.ts\n' > "$playlist"
while [ ! -e "$dir/fail" ]; do sleep 0.02; done
exit 7
`)
	relay := NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sess, err := relay.StartSession(ctx, StreamOptions{URL: "rtsp://127.0.0.1/fixture", FFmpegPath: ffmpeg})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()
	if err := sess.ExitErr(); err != nil {
		t.Fatalf("process error while running: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sess.tempDir, "fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sess.cmdDone:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var status *exec.ExitError
	if err := sess.ExitErr(); !errors.As(err, &status) || status.ExitCode() != 7 {
		t.Fatalf("process error after startup = %v, want exit status 7", err)
	}
}

func TestRound57FFmpegRetriesCopyStartup(t *testing.T) {
	ffmpeg, ffprobe := round55MediaTools(t)
	dir := t.TempDir()
	av := filepath.Join(dir, "audio-video.ts")
	audio := filepath.Join(dir, "audio-only.ts")
	generate := func(path string, flags ...string) {
		t.Helper()
		args := append([]string{"-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-c:a", "aac"}, flags...)
		cmd := exec.CommandContext(t.Context(), ffmpeg, append(args, path)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", filepath.Base(path), err, out)
		}
	}
	generate(av, "-f", "lavfi", "-i", "testsrc2=s=128x96:r=12:d=2", "-c:v", "libx264")
	generate(audio)
	for _, tc := range []struct {
		name, mode, input string
		wantAttempts      int
	}{
		{"long GOP", "long", av, 2},
		{"delayed video", "delayed", av, 2},
		{"genuine radio", "delayed", audio, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attemptsFile := filepath.Join(t.TempDir(), "attempts")
			t.Setenv("ROUND57_TEST_ATTEMPTS", attemptsFile)
			t.Setenv("ROUND57_TEST_COPY", tc.mode)
			t.Setenv("ROUND57_TEST_AUDIO", audio)
			t.Setenv("ROUND57_TEST_AV", av)
			shim := round57FFmpegScript(t, `
printf '%s\n' "$dir" >> "$ROUND57_TEST_ATTEMPTS"
printf '%s\n' "$@" > "$dir/args"
case " $* " in
  *" -c:v copy "*)
    if [ "$ROUND57_TEST_COPY" = long ]; then exec sleep 60; fi
    cp "$ROUND57_TEST_AUDIO" "$dir/seg_00000.ts"
    ;;
  *) cp "$ROUND57_TEST_AV" "$dir/seg_00000.ts" ;;
esac
printf '#EXTM3U\n#EXTINF:2,\nseg_00000.ts\n#EXT-X-ENDLIST\n' > "$playlist"
`)
			relay := NewRelayServer(false)
			t.Cleanup(func() { _ = relay.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), 22*time.Second)
			defer cancel()
			start := time.Now()
			// The timeout fixture uses a live URL so the copy attempt gets its full keyframe budget.
			opts := StreamOptions{URL: tc.input, AllowLocalFile: true, FFmpegPath: shim,
				FFprobePath: ffprobe, SecondOpen: true, DisableSystemProxy: true, Timeout: time.Second}
			if tc.mode == "long" {
				opts.URL = "rtsp://127.0.0.1/fixture"
			}
			sess, err := relay.StartSession(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Stop()
			raw, err := os.ReadFile(attemptsFile)
			if err != nil {
				t.Fatal(err)
			}
			attempts := strings.Fields(string(raw))
			if len(attempts) != tc.wantAttempts || attempts[len(attempts)-1] != sess.tempDir {
				t.Fatalf("attempts = %v, active directory = %q, want %d attempts", attempts, sess.tempDir, tc.wantAttempts)
			}
			args, err := os.ReadFile(filepath.Join(sess.tempDir, "args"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantAttempts == 2 {
				if _, err := os.Stat(attempts[0]); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("prior attempt directory remains: %v", err)
				}
				if !strings.Contains(string(args), "-c:v\nlibx264\n") || strings.Contains(string(args), "-probesize\n") ||
					!strings.Contains(string(args), "-force_key_frames\nexpr:gte(t,n_forced*2)\n") {
					t.Fatalf("unexpected retry args:\n%s", args)
				}
				if tc.mode == "long" && time.Since(start) < 12*time.Second {
					t.Fatal("live copy was retried in less than 12 seconds")
				}
			} else if !strings.Contains(string(args), "-c:v\ncopy\n") {
				t.Fatalf("audio-only session did not retain copy settings:\n%s", args)
			}
		})
	}
}

func TestRound57LiveFFmpegEOFAndSlowHeadFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell shim requires Unix")
	}
	t.Run("live FFmpeg clean EOF reports ExitErr while finite EOF stays nil", func(t *testing.T) {
		shim := round57FFmpegScript(t, `
printf 'ts' > "$dir/seg_00000.ts"
printf '#EXTM3U\n#EXTINF:2,\nseg_00000.ts\n' > "$playlist"
while [ ! -f "$dir/eof" ]; do sleep 0.05; done
exit 0
`)
		for _, tc := range []struct {
			name     string
			isFinite bool
			wantErr  bool
		}{
			{"live EOF", false, true},
			{"finite EOF", true, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				relay := NewRelayServer(false)
				t.Cleanup(func() { _ = relay.Close() })
				ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
				defer cancel()
				sess, err := relay.StartSession(ctx, StreamOptions{
					URL: "rtsp://127.0.0.1/live", ForceTransmux: true, IsFinite: tc.isFinite,
					FFmpegPath: shim, DisableSystemProxy: true, Timeout: 3 * time.Second,
				})
				if err != nil {
					t.Fatal(err)
				}
				defer sess.Stop()
				if err := os.WriteFile(filepath.Join(sess.tempDir, "eof"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				select {
				case <-sess.cmdDone:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if gotErr := sess.ExitErr() != nil; gotErr != tc.wantErr {
					t.Fatalf("ExitErr() = %v, wantErr = %t", sess.ExitErr(), tc.wantErr)
				}
			})
		}
	})

	t.Run("stalled HEAD does not starve GET FLV probe", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
				}
				return
			}
			w.Header().Set("Content-Type", "video/x-flv")
			_, _ = w.Write([]byte{'F', 'L', 'V', 0x01, 0x05, 0x00, 0x00, 0x00, 0x09})
		}))
		t.Cleanup(origin.Close)
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
		defer cancel()
		probe := probeHTTPMedia(ctx, StreamOptions{
			URL: origin.URL + "/channel", DisableSystemProxy: true, Timeout: 2 * time.Second,
		})
		if !probe.needsFFmpeg {
			t.Fatalf("expected stalled HEAD to fall back to GET FLV detection, got %+v", probe)
		}
	})

	t.Run("finite HTTP TS files preserve live probe mode while allowing clean FFmpeg EOF", func(t *testing.T) {
		var tsBody []byte
		for range 4 {
			pkt := make([]byte, 188)
			pkt[0] = 0x47
			tsBody = append(tsBody, pkt...)
		}
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/finite-head.ts":
				w.Header().Set("Content-Type", "video/mp2t")
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(tsBody)))
				w.WriteHeader(http.StatusOK)
				if r.Method != http.MethodHead {
					_, _ = w.Write(tsBody)
				}
			case "/finite-get":
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(tsBody)))
				_, _ = w.Write(tsBody)
			case "/live-chunked":
				if r.Method == http.MethodHead {
					w.Header().Set("Content-Type", "video/mp2t")
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("Content-Type", "video/mp2t")
				fl, _ := w.(http.Flusher)
				_, _ = w.Write(tsBody)
				if fl != nil {
					fl.Flush()
				}
			}
		}))
		t.Cleanup(origin.Close)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		for _, tc := range []struct {
			path            string
			wantKnownLength bool
		}{
			{"/finite-head.ts", true},
			{"/finite-get", true},
			{"/live-chunked", false},
		} {
			p := probeHTTPMedia(ctx, StreamOptions{URL: origin.URL + tc.path, DisableSystemProxy: true, Timeout: 2 * time.Second})
			if !p.isRawTS || !p.needsFFmpeg || p.finite || p.knownLength != tc.wantKnownLength {
				t.Fatalf("%s probe = %+v, want isRawTS=true needsFFmpeg=true finite=false knownLength=%t", tc.path, p, tc.wantKnownLength)
			}
		}

		// Clean FFmpeg exit with #EXT-X-ENDLIST: finite HTTP TS must NOT report ExitErr or LiveEOFAfterEndList,
		// whereas unknown-length live TS delays failover until vp.Ended() via LiveEOFAfterEndList() == true.
		shim := round57FFmpegScript(t, `
printf 'ts' > "$dir/seg_00000.ts"
printf '#EXTM3U\n#EXTINF:2,\nseg_00000.ts\n#EXT-X-ENDLIST\n' > "$playlist"
exit 0
`)
		for _, tc := range []struct {
			path        string
			wantLiveEOF bool
		}{
			{"/finite-head.ts", false},
			{"/finite-get", false},
			{"/live-chunked", true},
		} {
			relay := NewRelayServer(false)
			t.Cleanup(func() { _ = relay.Close() })
			sess, err := relay.StartSession(ctx, StreamOptions{
				URL: origin.URL + tc.path, ForceTransmux: true, FFmpegPath: shim,
				DisableSystemProxy: true, Timeout: 3 * time.Second,
			})
			if err != nil {
				t.Fatalf("%s StartSession: %v", tc.path, err)
			}
			defer sess.Stop()
			select {
			case <-sess.cmdDone:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if err := sess.ExitErr(); err != nil {
				t.Fatalf("%s clean ENDLIST exit prematurely returned ExitErr=%v", tc.path, err)
			}
			if got := sess.LiveEOFAfterEndList(); got != tc.wantLiveEOF {
				t.Fatalf("%s LiveEOFAfterEndList() = %t, want %t", tc.path, got, tc.wantLiveEOF)
			}
		}

		// Multi-segment (20s) finite HTTP TS must use finite HLS (no delete_segments) so segment 0 is never lost.
		ffmpeg, ffprobe := round55MediaTools(t)
		ts20Path := filepath.Join(t.TempDir(), "finite20.ts")
		gen20 := exec.CommandContext(t.Context(), ffmpeg,
			"-v", "error",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=20",
			"-f", "lavfi", "-i", "testsrc2=s=128x96:r=10:d=20",
			"-c:a", "aac", "-c:v", "libx264", "-preset", "ultrafast", "-g", "10", "-pix_fmt", "yuv420p",
			"-f", "mpegts", ts20Path,
		)
		if out, err := gen20.CombinedOutput(); err != nil {
			t.Fatalf("build finite20.ts: %v\n%s", err, out)
		}
		ts20Bytes, err := os.ReadFile(ts20Path)
		if err != nil {
			t.Fatal(err)
		}
		finiteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			http.ServeContent(w, r, "finite20.ts", time.Time{}, bytes.NewReader(ts20Bytes))
		}))
		t.Cleanup(finiteSrv.Close)
		finiteRelay := NewRelayServer(false)
		t.Cleanup(func() { _ = finiteRelay.Close() })
		fctx, fcancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer fcancel()
		fsess, err := finiteRelay.StartSession(fctx, StreamOptions{
			URL: finiteSrv.URL + "/clip.ts", FFmpegPath: ffmpeg, FFprobePath: ffprobe,
			SecondOpen: true, DisableSystemProxy: true, Timeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("StartSession(finite20.ts): %v", err)
		}
		defer fsess.Stop()
		select {
		case <-fsess.cmdDone:
		case <-fctx.Done():
			t.Fatal(fctx.Err())
		}
		if err := fsess.ExitErr(); err != nil {
			t.Fatalf("finite20.ts clean exit reported ExitErr=%v", err)
		}
		plRaw, err := os.ReadFile(filepath.Join(fsess.tempDir, "index.m3u8"))
		if err != nil {
			t.Fatal(err)
		}
		firstSeg := firstHLSSegment(plRaw, false)
		if firstSeg != "seg_00000.ts" || !strings.Contains(string(plRaw), "#EXT-X-ENDLIST") {
			t.Fatalf("finite20.ts lost start of file: firstSeg=%q\n%s", firstSeg, plRaw)
		}
		if _, err := os.Stat(filepath.Join(fsess.tempDir, "seg_00000.ts")); err != nil {
			t.Fatalf("finite20.ts deleted seg_00000.ts: %v", err)
		}
	})

	t.Run("late-starting video in TS is not misclassified as audio-only by short probe", func(t *testing.T) {
		ffmpeg, ffprobe := round55MediaTools(t)
		dir := t.TempDir()
		part1 := filepath.Join(dir, "part1-audio.ts")
		part2 := filepath.Join(dir, "part2-av.ts")
		lateTS := filepath.Join(dir, "late-video.ts")
		// Build a TS stream whose first 4 seconds have ONLY an audio PID in PAT/PMT,
		// followed by 2 seconds of audio+H.264 video (beyond the 1.5s short probe window).
		cmd1 := exec.CommandContext(t.Context(), ffmpeg,
			"-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=4",
			"-c:a", "aac", "-streamid", "0:256", "-f", "mpegts", part1,
		)
		if out, err := cmd1.CombinedOutput(); err != nil {
			t.Fatalf("build part1: %v\n%s", err, out)
		}
		cmd2 := exec.CommandContext(t.Context(), ffmpeg,
			"-v", "error",
			"-f", "lavfi", "-i", "sine=frequency=660:duration=2",
			"-f", "lavfi", "-i", "testsrc2=s=128x96:r=12:d=2",
			"-map", "0:a:0", "-map", "1:v:0",
			"-c:a", "aac", "-c:v", "libx264", "-pix_fmt", "yuv420p",
			"-streamid", "0:256", "-streamid", "1:257",
			"-output_ts_offset", "4", "-f", "mpegts", part2,
		)
		if out, err := cmd2.CombinedOutput(); err != nil {
			t.Fatalf("build part2: %v\n%s", err, out)
		}
		b1, err := os.ReadFile(part1)
		if err != nil {
			t.Fatal(err)
		}
		b2, err := os.ReadFile(part2)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lateTS, append(b1, b2...), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		_, _, _, hasVideo, audioOnly, needsFull := probeVideoOutputStrategy(ctx, StreamOptions{
			URL: lateTS, AllowLocalFile: true, FFprobePath: ffprobe, SecondOpen: true, Timeout: 10 * time.Second,
		})
		if !hasVideo || audioOnly || !needsFull {
			t.Fatalf("probeVideoOutputStrategy(late-video.ts) = hasVideo:%t audioOnly:%t needsFull:%t, want true/false/true",
				hasVideo, audioOnly, needsFull)
		}
		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartSession(ctx, StreamOptions{
			URL: lateTS, AllowLocalFile: true, ForceTransmux: true, IsFinite: true,
			SecondOpen: true, FFmpegPath: ffmpeg, FFprobePath: ffprobe, DisableSystemProxy: true, Timeout: 10 * time.Second,
		})
		if err != nil {
			t.Fatalf("StartSession(late-video.ts): %v", err)
		}
		defer sess.Stop()
		if sess.AudioOnly {
			t.Fatal("late-video.ts was erroneously marked AudioOnly=true")
		}
		select {
		case <-sess.cmdDone:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if err := sess.ExitErr(); err != nil {
			t.Fatalf("finite late-video.ts clean FFmpeg exit returned ExitErr=%v", err)
		}

		// Real-time 1x AAC-over-TS radio stream with default 5s Timeout:
		// full confirmation probe must NOT be clamped to 5s (default FFprobe analysis takes ~5.5s).
		t.Run("realtime AAC-over-TS confirms audio-only under default 5s timeout", func(t *testing.T) {
			radioTSPath := filepath.Join(t.TempDir(), "radio.ts")
			genRadio := exec.CommandContext(t.Context(), ffmpeg,
				"-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=8",
				"-c:a", "aac", "-f", "mpegts", radioTSPath,
			)
			if out, err := genRadio.CombinedOutput(); err != nil {
				t.Fatalf("build radio.ts: %v\n%s", err, out)
			}
			radioBytes, err := os.ReadFile(radioTSPath)
			if err != nil {
				t.Fatal(err)
			}
			// Drip 8s of TS packets at ~1x real-time pace (80 ticks of 100ms).
			radioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				w.WriteHeader(http.StatusOK)
				if r.Method == http.MethodHead {
					return
				}
				fl, _ := w.(http.Flusher)
				const ticks = 80
				chunk := len(radioBytes) / ticks
				if chunk < 188 {
					chunk = 188
				}
				// Round chunk to 188-byte MPEG-TS packet boundary.
				chunk = (chunk / 188) * 188
				for off := 0; off < len(radioBytes); off += chunk {
					end := min(len(radioBytes), off+chunk)
					if _, wErr := w.Write(radioBytes[off:end]); wErr != nil {
						return
					}
					if fl != nil {
						fl.Flush()
					}
					select {
					case <-r.Context().Done():
						return
					case <-time.After(100 * time.Millisecond):
					}
				}
			}))
			t.Cleanup(radioSrv.Close)
			rctx, rcancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer rcancel()
			_, _, _, hv, ao, _ := probeVideoOutputStrategy(rctx, StreamOptions{
				URL: radioSrv.URL + "/radio", FFprobePath: ffprobe,
				SecondOpen: true, DisableSystemProxy: true, Timeout: 5 * time.Second,
			})
			if hv || !ao {
				t.Fatalf("realtime AAC-over-TS under 5s default timeout = hasVideo:%t audioOnly:%t, want false/true", hv, ao)
			}
		})

		// Also verify the pure short-probe audio-only -> full-probe recovery and full-probe failure paths:
		// 1) short probe sees audio-only, full probe discovers video -> needsFull=true, audioOnly=false.
		// 2) short probe sees audio-only, full probe fails -> audioOnly=false (watchdog & segment validation stay active).
		for _, tc := range []struct {
			name          string
			fullProbeBody string
			wantHasVideo  bool
			wantAudioOnly bool
			wantNeedsFull bool
		}{
			{
				name:          "short audio-only recovers via default probe",
				fullProbeBody: `printf '{"streams":[{"codec_type":"audio","codec_name":"aac"},{"codec_type":"video","codec_name":"h264","pix_fmt":"yuv420p"}]}\n'`,
				wantHasVideo:  true,
				wantAudioOnly: false,
				wantNeedsFull: true,
			},
			{
				name:          "short audio-only with failing full probe does not suppress watchdog",
				fullProbeBody: `exit 1`,
				wantHasVideo:  false,
				wantAudioOnly: false,
				wantNeedsFull: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				shim := filepath.Join(t.TempDir(), "ffprobe")
				script := "#!/bin/sh\ncase \" $* \" in\n  *\" -analyzeduration \"*) printf '{\"streams\":[{\"codec_type\":\"audio\",\"codec_name\":\"aac\"}]}\\n' ;;\n  *) " + tc.fullProbeBody + " ;;\nesac\n"
				if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				_, _, _, hv, ao, nf := probeVideoOutputStrategy(ctx, StreamOptions{
					URL: lateTS, AllowLocalFile: true, FFprobePath: shim, SecondOpen: true, Timeout: 5 * time.Second,
				})
				if hv != tc.wantHasVideo || ao != tc.wantAudioOnly || nf != tc.wantNeedsFull {
					t.Fatalf("%s = hasVideo:%t audioOnly:%t needsFull:%t, want %t/%t/%t",
						tc.name, hv, ao, nf, tc.wantHasVideo, tc.wantAudioOnly, tc.wantNeedsFull)
				}
			})
		}
	})
}
