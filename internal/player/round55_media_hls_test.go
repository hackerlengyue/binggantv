package player

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"kankan/internal/netx"
	"kankan/internal/preview"
)

func TestRound55MiniMasterRenditionGroups(t *testing.T) {
	const master = `#EXTM3U
#EXT-X-MEDIA:TYPE=VIDEO,GROUP-ID="vid",NAME="Main",URI="camera.m3u8"
#EXT-X-MEDIA:TYPE=CLOSED-CAPTIONS,GROUP-ID="cc",NAME="English",INSTREAM-ID="CC1"
#EXT-X-MEDIA:TYPE=CLOSED-CAPTIONS,GROUP-ID="NONE",NAME="Other",INSTREAM-ID="CC2"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English",URI="audio.m3u8"
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="sub",NAME="English",URI="subs.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=120000,VIDEO="vid",CLOSED-CAPTIONS="cc",CODECS="avc1.64001f,mp4a.40.2",AUDIO="audio",SUBTITLES="sub"
video.m3u8
#EXT-X-STREAM-INF:VIDEO="missing",CLOSED-CAPTIONS=NONE,CODECS="avc1.64001f,mp4a.40.2",AUDIO="vid",SUBTITLES="sub",BANDWIDTH=100000
low.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=90000,CLOSED-CAPTIONS="NONE",SUBTITLES="missing"
alt.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=80000,AUDIO="missing",CLOSED-CAPTIONS="missing"
other.m3u8
`
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, master)
	}))
	defer origin.Close()

	resolved, err := ResolveHLSPreselect(t.Context(), origin.Client(), origin.URL+"/live/master.m3u8", DPIMain, nil, "")
	if err != nil || resolved == nil || !resolved.IsMiniMaster {
		t.Fatalf("preselection = %+v, %v", resolved, err)
	}
	for _, want := range []string{
		`#EXT-X-MEDIA:TYPE=VIDEO,GROUP-ID="vid",NAME="Main",URI="` + origin.URL + `/live/camera.m3u8"`,
		`#EXT-X-MEDIA:TYPE=CLOSED-CAPTIONS,GROUP-ID="cc",NAME="English",INSTREAM-ID="CC1"`,
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English",URI="` + origin.URL + `/live/audio.m3u8"`,
		`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="sub",NAME="English",URI="` + origin.URL + `/live/subs.m3u8"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=120000,VIDEO="vid",CLOSED-CAPTIONS="cc",CODECS="avc1.64001f,mp4a.40.2",AUDIO="audio",SUBTITLES="sub"`,
	} {
		if !strings.Contains(resolved.MiniMasterBody, want) {
			t.Errorf("missing %q in mini-master:\n%s", want, resolved.MiniMasterBody)
		}
	}

	parsed, err := ParseMasterPlaylist(master)
	if err != nil || parsed == nil {
		t.Fatalf("parse master = %+v, %v", parsed, err)
	}
	for _, tc := range []struct {
		index      int
		streamInf  string
		renditions int
	}{
		{1, `#EXT-X-STREAM-INF:CLOSED-CAPTIONS=NONE,CODECS="avc1.64001f,mp4a.40.2",SUBTITLES="sub",BANDWIDTH=100000`, 1},
		{2, `#EXT-X-STREAM-INF:BANDWIDTH=90000,CLOSED-CAPTIONS="NONE"`, 1},
		{3, `#EXT-X-STREAM-INF:BANDWIDTH=80000`, 0},
	} {
		mini := BuildMiniMaster(parsed, parsed.Variants[tc.index], nil)
		if !strings.Contains(mini, "\n"+tc.streamInf+"\n") || strings.Count(mini, "#EXT-X-MEDIA:") != tc.renditions {
			t.Errorf("variant %d expected %q and %d renditions, got:\n%s", tc.index, tc.streamInf, tc.renditions, mini)
		}
	}
}

func TestRound55RelayLocalFilenameWhitespace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Win32 normalizes trailing spaces in ordinary filenames")
	}
	ffmpeg, ffprobe := round55MediaTools(t)
	data := round51Generate(t, ffmpeg, "sample.mp4", "-f", "lavfi", "-i", "testsrc2=s=96x64:r=12:d=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-c:v", "libx264", "-c:a", "aac")
	input := filepath.Join(t.TempDir(), "sample.mp4 ")
	if err := os.WriteFile(input, data, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, input string }{
		{"filesystem path", input},
		{"file URI", (&url.URL{Scheme: "file", Path: input}).String()},
		{"file URI with literal space", "file://" + input},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			if metrics, err := ProbeStreamInfo(ctx, ffprobe, tc.input, "", nil, false); err != nil || metrics.VideoCodec != "h264" {
				t.Errorf("FFprobe on %q: metrics=%+v, err=%v", tc.input, metrics, err)
			}
			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartSession(ctx, StreamOptions{
				URL: tc.input, FusionAudioURL: tc.input, AllowLocalFile: true, FFmpegPath: ffmpeg,
				FFprobePath: ffprobe, DisableSystemProxy: true, Timeout: 4 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			if sess.OriginalURL != tc.input {
				t.Errorf("session URL = %q, want %q", sess.OriginalURL, tc.input)
			}
			round55CheckOutput(t, ctx, ffprobe, sess)
		})
	}
}

func TestRound55RemoteLegacyContainerVideoCodec(t *testing.T) {
	ffmpeg, ffprobe := round55MediaTools(t)
	for _, tc := range []struct {
		name, container, inputPath, mime, encoder string
		h264Copy                                  bool
	}{
		{"MPEG-4 AVI", "sample.avi", "/stream.avi", "video/x-msvideo", "mpeg4", false},
		{"FLV1 with extensionless URL", "sample.flv", "/stream", "application/octet-stream", "flv", false},
		{"H.264 FLV", "sample.flv", "/stream.flv", "video/x-flv", "libx264", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"-f", "lavfi", "-i", "testsrc2=s=96x64:r=15:d=2",
				"-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-c:v", tc.encoder, "-c:a", "libmp3lame", "-ar", "44100"}
			if tc.h264Copy {
				args = append(args, "-profile:v", "high", "-bf", "2")
			}
			data := round51Generate(t, ffmpeg, tc.container, args...)

			// Only the configured forward proxy can serve the authenticated source.
			const targetOrigin = "http://iptv.example"
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Host != "iptv.example" || r.URL.Path != tc.inputPath ||
					r.UserAgent() != "Round55/1.0" || r.Header.Get("Authorization") != "Bearer test-token" ||
					r.Referer() != targetOrigin+"/guide" {
					http.Error(w, "missing media request options", http.StatusForbidden)
					return
				}
				w.Header().Set("Content-Type", tc.mime)
				http.ServeContent(w, r, tc.container, time.Time{}, bytes.NewReader(data))
			}))
			defer proxy.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			relay := NewRelayServer(false)
			defer relay.Close()
			opts := StreamOptions{
				URL: targetOrigin + tc.inputPath, ProxyURL: proxy.URL, Timeout: 5 * time.Second,
				UserAgent: "Round55/1.0", Headers: map[string]string{"Authorization": "Bearer test-token"},
				Referer: targetOrigin + "/guide", FFmpegPath: ffmpeg, FFprobePath: ffprobe,
				ForceTransmux: tc.inputPath == "/stream",
			}
			sess, err := relay.StartSession(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			segment := round55CheckOutput(t, ctx, ffprobe, sess)
			decode := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-xerror", "-i",
				sess.LocalURL, "-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-")
			decode.Env = netx.NoProxyEnv(os.Environ())
			if out, err := decode.CombinedOutput(); err != nil {
				t.Fatalf("decode relayed HLS: %v\n%s", err, out)
			}
			if tc.h264Copy {
				out, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "v:0",
					"-show_entries", "stream=profile,has_b_frames", "-of", "default=nw=1",
					filepath.Join(sess.tempDir, filepath.Base(segment))).CombinedOutput()
				if err != nil || !strings.Contains(string(out), "profile=High") || !strings.Contains(string(out), "has_b_frames=2") {
					t.Fatalf("H.264 stream copy lost the source profile or B-frames: %s, %v", out, err)
				}
			}
		})
	}
}

func round55MediaTools(t *testing.T) (string, string) {
	t.Helper()
	ffmpeg, ffprobe := preview.FindFFmpeg(""), FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe required")
	}
	return ffmpeg, ffprobe
}

func round55CheckOutput(t *testing.T, ctx context.Context, ffprobe string, sess *Session) string {
	t.Helper()
	select {
	case <-sess.cmdDone:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	raw, _, segments, _ := round51Playlist(t, ctx, sess)
	if segments == 0 || !strings.Contains(raw, "#EXT-X-ENDLIST") {
		t.Fatalf("incomplete HLS output:\n%s", raw)
	}
	segment := strings.TrimSuffix(sess.LocalURL, "index.m3u8") + "seg_00000.ts"
	metrics, err := ProbeStreamInfo(ctx, ffprobe, segment, "", nil, false)
	if err != nil || metrics.VideoCodec != "h264" || metrics.AudioCodec != "aac" {
		t.Fatalf("relayed segment codecs: %+v, %v", metrics, err)
	}
	return segment
}

func TestRound55Relay502HidesUpstreamCredentials(t *testing.T) {
	urlErr := &url.Error{
		Op:  "Get",
		URL: "http://xtream.example:8080/live/alice_user/super_secret_pass/12345.ts",
		Err: errors.New("dial tcp: connection refused"),
	}
	got := sanitizedRelayError(urlErr)
	if strings.Contains(got, "alice_user") || strings.Contains(got, "super_secret_pass") || strings.Contains(got, "xtream.example") {
		t.Fatalf("sanitizedRelayError leaked upstream URL/credentials: %q", got)
	}
	if !strings.Contains(got, "connection refused") {
		t.Fatalf("expected underlying error cause preserved, got %q", got)
	}
	if eofGot := sanitizedRelayError(io.ErrUnexpectedEOF); eofGot != "unexpected EOF" {
		t.Fatalf("sanitizedRelayError(ErrUnexpectedEOF) = %q, want %q", eofGot, "unexpected EOF")
	}
}
