package subtitle

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound41SubtitlesAndASRCaptureExtensionAgnosticHLS(t *testing.T) {
	ffmpeg := ffmpegForTest(t)
	dir := t.TempDir()
	captionPath, segmentPath := filepath.Join(dir, "demo-a.srt"), filepath.Join(dir, "demo-b.mp4")
	if err := os.WriteFile(captionPath, []byte("1\n00:00:00,100 --> 00:00:01,500\ndemo-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), ffmpeg, "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000:duration=2", "-i", captionPath,
		"-map", "0:a:0", "-map", "1:s:0", "-c:a", "aac", "-c:s", "mov_text", "-movflags", "+faststart", segmentPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create HLS segment: %v (%s)", err, out)
	}
	modelFixture(t, dir, "english", "model.bin")
	recognizer := executableFixture(t, "whisper-cli", `
while [ "$#" -gt 0 ]; do
	case "$1" in
		-f) input="$2"; shift 2 ;;
		-of) output="$2"; shift 2 ;;
		*) shift ;;
	esac
done
# Require a full second of captured PCM after the 44-byte WAV header.
test "$(wc -c < "$input")" -ge 32044
printf 'demo-b\n' > "$output.txt"
`)

	for _, path := range []string{"/demo-a.php", "/demo-a.m3u8", "/demo-a", "/demo-a.asp", "/demo-a.txt", "/demo-a.stream", "/demo-a.ts"} {
		for _, proxied := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/proxy=%t", path, proxied), func(t *testing.T) {
				var ranged, manifests, segments, proxyHits atomic.Int32
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if got := r.Header.Get("X-Demo"); got != "sample-header" {
						t.Errorf("upstream X-Demo = %q", got)
					}
					switch r.URL.Path {
					case path:
						if r.Header.Get("Range") != "" {
							ranged.Add(1)
							w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
							return
						}
						manifests.Add(1)
						w.Header().Set("Content-Type", "application/octet-stream")
						fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\ndemo-b.mp4\n#EXT-X-ENDLIST\n")
					case "/demo-b.mp4":
						segments.Add(1)
						http.ServeFile(w, r, segmentPath)
					default:
						http.NotFound(w, r)
					}
				}))
				defer origin.Close()
				proxyURL := ""
				if proxied {
					target, err := url.Parse(origin.URL)
					if err != nil {
						t.Fatal(err)
					}
					forward := httputil.NewSingleHostReverseProxy(target)
					proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						proxyHits.Add(1)
						if !r.URL.IsAbs() || r.URL.Host != target.Host {
							t.Errorf("expected absolute proxy request, got %s", r.URL)
						}
						forward.ServeHTTP(w, r)
					}))
					defer proxy.Close()
					proxyURL = proxy.URL
				}

				ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
				defer cancel()
				streamURL := origin.URL + path
				headers := map[string]string{"X-Demo": "sample-header"}
				var cues []Cue
				err := StreamEmbeddedSubtitlesWithOptions(ctx, ffmpeg, streamURL, "", headers, proxyURL, true, 0,
					func(cue Cue) { cues = append(cues, cue) })
				if err != nil || len(cues) != 1 || cues[0].Text != "demo-a" || cues[0].End <= cues[0].Start {
					t.Fatalf("embedded subtitle result: %+v, %v", cues, err)
				}
				if manifests.Load() == 0 || segments.Load() == 0 || (proxied && proxyHits.Load() < 2) ||
					(path != "/demo-a.m3u8" && ranged.Load() == 0) {
					t.Fatalf("subtitle requests: ranged=%d manifest=%d segment=%d proxy=%d",
						ranged.Load(), manifests.Load(), segments.Load(), proxyHits.Load())
				}
				ranged.Store(0)
				manifests.Store(0)
				segments.Store(0)
				proxyHits.Store(0)

				var lines []LiveSubtitleLine
				session := NewLiveASRSession(LiveASRConfig{
					StreamURL: streamURL, Headers: headers, ProxyURL: proxyURL, DisableSystemProxy: true,
					FFmpegPath: ffmpeg, WhisperBinPath: recognizer,
					ModelID: "english", ModelDir: dir, ChunkSeconds: 2,
				}, func(line LiveSubtitleLine) { lines = append(lines, line) })
				err = session.Run(ctx)
				if err != nil || len(lines) == 0 || lines[0].Original != "demo-b" || !lines[0].Final {
					t.Fatalf("ASR result: %+v, %v", lines, err)
				}
				if manifests.Load() == 0 || segments.Load() == 0 || (proxied && proxyHits.Load() < 2) ||
					(path != "/demo-a.m3u8" && ranged.Load() == 0) {
					t.Fatalf("ASR requests: ranged=%d manifest=%d segment=%d proxy=%d",
						ranged.Load(), manifests.Load(), segments.Load(), proxyHits.Load())
				}
			})
		}
	}
}

func TestRound41SubtitlesAndASRRejectInvalidOptionsBeforeFFmpeg(t *testing.T) {
	dir := t.TempDir()
	modelFixture(t, dir, "english", "model.bin")
	marker := filepath.Join(dir, "ran")
	t.Setenv("KANKAN_TEST_SUBTITLE_RAN", marker)
	ffmpeg := executableFixture(t, "ffmpeg", `printf 'demo-a' > "$KANKAN_TEST_SUBTITLE_RAN"`)
	whisper := executableFixture(t, "whisper-cli", "exit 1")
	const streamURL = "http://127.0.0.1:1/demo-a.php"
	for _, tc := range []struct {
		name, ua, proxy  string
		headers          map[string]string
		wantSub, wantASR string
	}{
		{
			name: "header", headers: map[string]string{"X-Demo": "sample-header\r\nX-Demo: demo-b"},
			wantSub: "invalid subtitle extraction request: invalid stream header", wantASR: "invalid stream header",
		},
		{
			name: "user agent", ua: "demo-a\x00",
			wantSub: "invalid subtitle extraction request: invalid stream user agent", wantASR: "invalid stream user agent",
		},
		{
			name: "proxy", proxy: "://demo-a",
			wantSub: `invalid subtitle extraction proxy: invalid proxy URL "://demo-a"`,
			wantASR: `invalid ASR proxy: invalid proxy URL "://demo-a"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := StreamEmbeddedSubtitlesWithOptions(t.Context(), ffmpeg, streamURL, tc.ua, tc.headers, tc.proxy, true, 0, nil)
			if err == nil || err.Error() != tc.wantSub {
				t.Errorf("embedded extraction error = %v, want %q", err, tc.wantSub)
			}
			session := NewLiveASRSession(LiveASRConfig{
				StreamURL: streamURL, Headers: tc.headers, UserAgent: tc.ua, ProxyURL: tc.proxy, DisableSystemProxy: true,
				FFmpegPath: ffmpeg, WhisperBinPath: whisper, ModelID: "english", ModelDir: dir,
			}, nil)
			if err := session.Run(t.Context()); err == nil || err.Error() != tc.wantASR {
				t.Errorf("ASR error = %v, want %q", err, tc.wantASR)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("FFmpeg started with invalid input: %v", err)
			}
		})
	}
}

func TestRound41SubtitlesAndASRDoNotReplayAfterOutput(t *testing.T) {
	dir := t.TempDir()
	modelFixture(t, dir, "mandarin", "tokens.txt", "model.int8.onnx")
	recognizer := executableFixture(t, asrSherpa, `printf '%s\n' '{"text":"demo-b"}' >&2`)
	const streamURL = "http://127.0.0.1:1/demo-a.php"
	for _, kind := range []string{"embedded", "live ASR"} {
		t.Run(kind, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "capture")
			t.Setenv("KANKAN_TEST_SUBTITLE_CAPTURE", marker)
			const start = `printf 'demo-a\n' >> "$KANKAN_TEST_SUBTITLE_CAPTURE"
`
			var published int
			var err error
			switch kind {
			case "embedded":
				ffmpeg := executableFixture(t, "ffmpeg", start+`printf 'WEBVTT\n\n00:00:00.000 --> 00:00:01.000\ndemo-a\n\n'
exit 1
`)
				err = StreamEmbeddedSubtitlesWithOptions(t.Context(), ffmpeg, streamURL, "", nil, "", true, 0,
					func(Cue) { published++ })
			case "live ASR":
				ffmpeg := executableFixture(t, "ffmpeg", start+`dd if=/dev/zero bs=32000 count=1 2>/dev/null
exit 1
`)
				session := NewLiveASRSession(LiveASRConfig{
					StreamURL: streamURL, FFmpegPath: ffmpeg, WhisperBinPath: recognizer,
					ModelID: "mandarin", ModelDir: dir, DisableSystemProxy: true, ChunkSeconds: 1,
				}, func(LiveSubtitleLine) { published++ })
				err = session.Run(t.Context())
			}
			captures, readErr := os.ReadFile(marker)
			if err == nil || published != 1 || readErr != nil || string(captures) != "demo-a\n" {
				t.Fatalf("published=%d, captures=%q, capture error=%v, read error=%v", published, captures, err, readErr)
			}
		})
	}
}
