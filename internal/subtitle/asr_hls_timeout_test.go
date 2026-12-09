package subtitle

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func assertArgPair(t *testing.T, args []string, flag, want string) {
	t.Helper()
	idx := slices.Index(args, flag)
	if idx < 0 || idx+1 >= len(args) || args[idx+1] != want {
		t.Fatalf("args missing %s %s: %q", flag, want, args)
	}
}

func TestLiveASRFiniteHTTPArgsIncludeReconnectAndRWTimeoutWithoutStreamed(t *testing.T) {
	sess := NewLiveASRSession(LiveASRConfig{
		StreamURL: "https://vod.example.test/movie.mp4",
		IsFinite:  true,
	}, nil)

	args, err := sess.AudioCaptureArgs()
	if err != nil {
		t.Fatalf("AudioCaptureArgs: %v", err)
	}

	assertArgPair(t, args, "-reconnect", "1")
	assertArgPair(t, args, "-reconnect_on_network_error", "1")
	assertArgPair(t, args, "-reconnect_on_http_error", "5xx")
	assertArgPair(t, args, "-reconnect_delay_max", "5")
	assertArgPair(t, args, "-rw_timeout", asrCaptureRWTimeoutMicros)

	if slices.Contains(args, "-reconnect_streamed") {
		t.Fatalf("finite HTTP VOD args unexpectedly included -reconnect_streamed: %q", args)
	}

	for _, flag := range []string{"-vn", "-sn", "-dn"} {
		if !slices.Contains(args, flag) {
			t.Fatalf("finite HTTP VOD args missing %s: %q", flag, args)
		}
	}
}

func TestLiveASRLiveHTTPArgsIncludeReconnectStreamedAndRWTimeout(t *testing.T) {
	sess := NewLiveASRSession(LiveASRConfig{
		StreamURL: "https://live.example.test/channel.m3u8",
		IsFinite:  false,
	}, nil)

	args, err := sess.AudioCaptureArgs()
	if err != nil {
		t.Fatalf("AudioCaptureArgs: %v", err)
	}

	assertArgPair(t, args, "-reconnect", "1")
	assertArgPair(t, args, "-reconnect_streamed", "1")
	assertArgPair(t, args, "-reconnect_on_network_error", "1")
	assertArgPair(t, args, "-reconnect_on_http_error", "5xx")
	assertArgPair(t, args, "-reconnect_delay_max", "5")
	assertArgPair(t, args, "-rw_timeout", asrCaptureRWTimeoutMicros)

	for _, flag := range []string{"-vn", "-sn", "-dn"} {
		if !slices.Contains(args, flag) {
			t.Fatalf("live HTTP args missing %s: %q", flag, args)
		}
	}
}

func TestLiveASRLocalFileArgsOmitHTTPReconnectAndKeepNoVideoFlags(t *testing.T) {
	sess := NewLiveASRSession(LiveASRConfig{
		StreamURL: "/tmp/movie.mkv",
	}, nil)

	args, err := sess.AudioCaptureArgs()
	if err != nil {
		t.Fatalf("AudioCaptureArgs: %v", err)
	}

	for _, forbidden := range []string{"-reconnect", "-reconnect_streamed", "-rw_timeout"} {
		if slices.Contains(args, forbidden) {
			t.Fatalf("local file args unexpectedly included %s: %q", forbidden, args)
		}
	}
	for _, flag := range []string{"-vn", "-sn", "-dn"} {
		if !slices.Contains(args, flag) {
			t.Fatalf("local file args missing %s: %q", flag, args)
		}
	}
}

func TestResolveHLSAudioStreamSelectsLowestBandwidthMuxedVariant(t *testing.T) {
	var hits4K atomic.Int32
	var hitsMaster atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			hitsMaster.Add(1)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-STREAM-INF:BANDWIDTH=25000000,RESOLUTION=3840x2160,CODECS="hvc1.1.6.L150.90,mp4a.40.2"
variants/4k.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2"
variants/1080p.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS="avc1.4d401f,mp4a.40.2"
variants/sd.m3u8
`)
		case "/variants/4k.m3u8":
			hits4K.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	sess := NewLiveASRSession(LiveASRConfig{
		StreamURL:          srv.URL + "/master.m3u8",
		DisableSystemProxy: true,
	}, nil)

	gotURL, gotTrack := sess.resolveHLSAudioStream(t.Context(), sess.config.StreamURL)
	wantURL := srv.URL + "/variants/sd.m3u8"
	if gotURL != wantURL {
		t.Fatalf("resolveHLSAudioStream URL = %q, want %q", gotURL, wantURL)
	}
	if gotTrack != 0 {
		t.Fatalf("resolveHLSAudioStream track = %d, want 0", gotTrack)
	}
	if hitsMaster.Load() != 1 {
		t.Fatalf("master hits = %d, want 1", hitsMaster.Load())
	}
	if hits4K.Load() != 0 {
		t.Fatalf("4k variant hits = %d, want 0", hits4K.Load())
	}
}

func TestResolveHLSAudioStreamSelectsDemuxedAudioRendition(t *testing.T) {
	var videoHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/single.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,URI="audio.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=25000000,RESOLUTION=3840x2160,AUDIO="audio"
video_4k.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,AUDIO="audio"
video_sd.m3u8
`)
		case "/multi.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="Japanese",LANGUAGE="ja",DEFAULT=NO,AUTOSELECT=YES,URI="audio_ja.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,URI="audio_en.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=25000000,RESOLUTION=3840x2160,AUDIO="audio"
video_4k.m3u8
`)
		case "/video_4k.m3u8", "/video_sd.m3u8":
			videoHits.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	// Single pure-URI demuxed audio rendition with track 0 is 100% unambiguous.
	sess0 := NewLiveASRSession(LiveASRConfig{
		StreamURL:          srv.URL + "/single.m3u8",
		AudioTrackIndex:    0,
		DisableSystemProxy: true,
	}, nil)
	gotURL, gotTrack := sess0.resolveHLSAudioStream(t.Context(), sess0.config.StreamURL)
	if want := srv.URL + "/audio.m3u8"; gotURL != want || gotTrack != 0 {
		t.Fatalf("single demuxed track 0 resolved (%q, %d), want (%q, 0)", gotURL, gotTrack, want)
	}

	// Multi-rendition master fails open so FFmpeg keeps exact 0:a:<idx> parity.
	for _, track := range []int{0, 1} {
		sess := NewLiveASRSession(LiveASRConfig{
			StreamURL:          srv.URL + "/multi.m3u8",
			AudioTrackIndex:    track,
			DisableSystemProxy: true,
		}, nil)
		gotURL, gotTrack = sess.resolveHLSAudioStream(t.Context(), sess.config.StreamURL)
		if gotURL != sess.config.StreamURL || gotTrack != track {
			t.Fatalf("multi-rendition track %d resolved (%q, %d), want master fallback (%q, %d)", track, gotURL, gotTrack, sess.config.StreamURL, track)
		}
	}

	if videoHits.Load() != 0 {
		t.Fatalf("video variant hits = %d, want 0", videoHits.Load())
	}
}

func TestResolveHLSAudioStreamSkipsVideoOnlyLowBitrateVariant(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=400000,CODECS="avc1.4d401f"
video_only.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=8000000,CODECS="avc1.640028,mp4a.40.2"
muxed_high.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1500000,CODECS="avc1.640028,mp4a.40.2"
muxed_low.m3u8
`)
	}))
	t.Cleanup(srv.Close)

	sess := NewLiveASRSession(LiveASRConfig{
		StreamURL:          srv.URL + "/master.m3u8",
		DisableSystemProxy: true,
	}, nil)

	gotURL, gotTrack := sess.resolveHLSAudioStream(t.Context(), sess.config.StreamURL)
	wantURL := srv.URL + "/muxed_low.m3u8"
	if gotURL != wantURL || gotTrack != 0 {
		t.Fatalf("resolveHLSAudioStream = (%q, %d), want (%q, 0)", gotURL, gotTrack, wantURL)
	}
}

func TestResolveHLSAudioStreamFailOpenFallbacks(t *testing.T) {
	t.Run("media playlist non-master", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:6
#EXTINF:6.0,
seg0.ts
#EXTINF:6.0,
seg1.ts
`)
		}))
		t.Cleanup(srv.Close)

		rawURL := srv.URL + "/live.m3u8"
		sess := NewLiveASRSession(LiveASRConfig{
			StreamURL:          rawURL,
			DisableSystemProxy: true,
		}, nil)
		gotURL, gotTrack := sess.resolveHLSAudioStream(t.Context(), rawURL)
		if gotURL != rawURL || gotTrack != 0 {
			t.Fatalf("media playlist resolved (%q, %d), want fallback (%q, 0)", gotURL, gotTrack, rawURL)
		}
	})

	t.Run("HTTP 500 error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		rawURL := srv.URL + "/master.m3u8"
		sess := NewLiveASRSession(LiveASRConfig{
			StreamURL:          rawURL,
			DisableSystemProxy: true,
		}, nil)
		gotURL, gotTrack := sess.resolveHLSAudioStream(t.Context(), rawURL)
		if gotURL != rawURL || gotTrack != 0 {
			t.Fatalf("HTTP 500 resolved (%q, %d), want fallback (%q, 0)", gotURL, gotTrack, rawURL)
		}
	})

	t.Run("slow server timeout", func(t *testing.T) {
		prev := asrHLSResolveTimeout
		asrHLSResolveTimeout = 100 * time.Millisecond
		t.Cleanup(func() { asrHLSResolveTimeout = prev })

		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(func() {
			close(release)
			srv.Close()
		})

		rawURL := srv.URL + "/master.m3u8"
		sess := NewLiveASRSession(LiveASRConfig{
			StreamURL:          rawURL,
			DisableSystemProxy: true,
		}, nil)
		start := time.Now()
		gotURL, gotTrack := sess.resolveHLSAudioStream(context.Background(), rawURL)
		elapsed := time.Since(start)
		if gotURL != rawURL || gotTrack != 0 {
			t.Fatalf("timeout resolved (%q, %d), want fallback (%q, 0)", gotURL, gotTrack, rawURL)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("timeout fallback took %v, want bounded near %v", elapsed, asrHLSResolveTimeout)
		}
	})

	t.Run("cross-origin variant with credential headers falls back", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=800000,CODECS="avc1.4d401f,mp4a.40.2"
https://other-cdn.example.test/low.m3u8
`)
		}))
		t.Cleanup(srv.Close)

		rawURL := srv.URL + "/master.m3u8"
		sess := NewLiveASRSession(LiveASRConfig{
			StreamURL:          rawURL,
			Headers:            map[string]string{"Authorization": "Bearer secret-token"},
			DisableSystemProxy: true,
		}, nil)
		gotURL, gotTrack := sess.resolveHLSAudioStream(t.Context(), rawURL)
		if gotURL != rawURL || gotTrack != 0 {
			t.Fatalf("cross-origin credential resolved (%q, %d), want fallback (%q, 0)", gotURL, gotTrack, rawURL)
		}
	})

	t.Run("redirected master resolves relative URI against final URL", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/entry.m3u8":
				http.Redirect(w, r, "/cdn/v2/master.m3u8", http.StatusFound)
			case "/cdn/v2/master.m3u8":
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				fmt.Fprint(w, `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=20000000,CODECS="avc1.640028,mp4a.40.2"
high.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=600000,CODECS="avc1.4d401f,mp4a.40.2"
low.m3u8
`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		rawURL := srv.URL + "/entry.m3u8"
		sess := NewLiveASRSession(LiveASRConfig{
			StreamURL:          rawURL,
			DisableSystemProxy: true,
		}, nil)
		gotURL, gotTrack := sess.resolveHLSAudioStream(t.Context(), rawURL)
		wantURL := srv.URL + "/cdn/v2/low.m3u8"
		if gotURL != wantURL || gotTrack != 0 {
			t.Fatalf("redirected master resolved (%q, %d), want (%q, 0)", gotURL, gotTrack, wantURL)
		}
	})
}

// hlsTestFixtures generates small real MPEG-TS segments via local ffmpeg so
// regression tests can verify actual FFmpeg 0:a:<idx> PCM capture behavior.
type hlsTestFixtures struct {
	ffmpegBin string
	videoOnly []byte
	audio440  []byte
	audio880  []byte
	audio1320 []byte
	muxed440  []byte
	muxed880  []byte
}

func requireHLSFFmpegFixtures(t *testing.T) *hlsTestFixtures {
	t.Helper()
	bin, err := lookPathOrStandardPaths("ffmpeg")
	if err != nil {
		t.Skipf("ffmpeg not available: %v", err)
	}
	dir := t.TempDir()
	gen := func(name string, args ...string) []byte {
		t.Helper()
		out := filepath.Join(dir, name)
		full := append([]string{"-hide_banner", "-v", "error", "-y"}, args...)
		full = append(full, out)
		cmd := exec.CommandContext(t.Context(), bin, full...)
		if stderr, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generate %s: %v: %s", name, err, string(stderr))
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return data
	}
	return &hlsTestFixtures{
		ffmpegBin: bin,
		videoOnly: gen("v.ts", "-f", "lavfi", "-i", "color=c=black:s=64x64:d=1.2", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-f", "mpegts"),
		audio440:  gen("a440.ts", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000:duration=1.2", "-c:a", "aac", "-f", "mpegts"),
		audio880:  gen("a880.ts", "-f", "lavfi", "-i", "sine=frequency=880:sample_rate=16000:duration=1.2", "-c:a", "aac", "-f", "mpegts"),
		audio1320: gen("a1320.ts", "-f", "lavfi", "-i", "sine=frequency=1320:sample_rate=16000:duration=1.2", "-c:a", "aac", "-f", "mpegts"),
		muxed440:  gen("m440.ts", "-f", "lavfi", "-i", "color=c=black:s=64x64:d=1.2", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000:duration=1.2", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-f", "mpegts"),
		muxed880:  gen("m880.ts", "-f", "lavfi", "-i", "color=c=black:s=64x64:d=1.2", "-f", "lavfi", "-i", "sine=frequency=880:sample_rate=16000:duration=1.2", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-f", "mpegts"),
	}
}

func captureFFmpegPCM(t *testing.T, ffmpegBin, streamURL string, audioTrackIndex int) []byte {
	t.Helper()
	sess := NewLiveASRSession(LiveASRConfig{
		StreamURL:          streamURL,
		AudioTrackIndex:    audioTrackIndex,
		FFmpegPath:         ffmpegBin,
		DisableSystemProxy: true,
	}, nil)
	args, err := sess.audioCaptureArgsFor(streamURL, audioTrackIndex)
	if err != nil {
		t.Fatalf("audioCaptureArgsFor(%q, %d): %v", streamURL, audioTrackIndex, err)
	}
	cmd := exec.CommandContext(t.Context(), ffmpegBin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffmpeg capture (%q, 0:a:%d) failed: %v\nstderr: %s", streamURL, audioTrackIndex, err, stderr.String())
	}
	if stdout.Len() == 0 {
		t.Fatalf("ffmpeg capture (%q, 0:a:%d) produced 0 PCM bytes", streamURL, audioTrackIndex)
	}
	return stdout.Bytes()
}

func TestResolveHLSAudioStreamFinding1MissingCodecsAndExternalAudioGroup(t *testing.T) {
	fx := requireHLSFFmpegFixtures(t)

	mediaPlaylist := func(seg string) string {
		return fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.2,\n%s\n#EXT-X-ENDLIST\n", seg)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing-codecs.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			// Low-bitrate variant is actually video-only with missing CODECS;
			// high-bitrate variant is muxed. Resolver must fail open to master.
			fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-STREAM-INF:BANDWIDTH=400000
video_only.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2500000
muxed_440.m3u8
`)
		case "/codecs-with-audio-group.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			// Variant declares CODECS="avc1...,mp4a..." AND AUDIO="aud", where
			// audio actually lives in a separate rendition (multi-rendition so
			// demuxed rewrite fails open; variant must NOT be chosen as muxed).
			fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Track1",DEFAULT=YES,URI="audio_440.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Track2",DEFAULT=NO,URI="audio_880.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=600000,CODECS="avc1.4d401f,mp4a.40.2",AUDIO="aud"
video_only.m3u8
`)
		case "/codecs-with-dangling-audio-attr.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			// Variant carries AUDIO="aud" even without an explicit EXT-X-MEDIA
			// tag: must never be chosen as a muxed variant.
			fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-STREAM-INF:BANDWIDTH=600000,CODECS="avc1.4d401f,mp4a.40.2",AUDIO="aud"
video_only.m3u8
`)
		case "/video_only.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, mediaPlaylist("v.ts"))
		case "/muxed_440.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, mediaPlaylist("m440.ts"))
		case "/audio_440.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, mediaPlaylist("a440.ts"))
		case "/audio_880.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, mediaPlaylist("a880.ts"))
		case "/v.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(fx.videoOnly)
		case "/m440.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(fx.muxed440)
		case "/a440.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(fx.audio440)
		case "/a880.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(fx.audio880)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		name         string
		path         string
		verifyFFmpeg bool
	}{
		{name: "missing CODECS fails open and captures PCM", path: "/missing-codecs.m3u8", verifyFFmpeg: true},
		{name: "CODECS with separate AUDIO group fails open and captures PCM", path: "/codecs-with-audio-group.m3u8", verifyFFmpeg: true},
		{name: "variant carrying AUDIO attr is never selected as muxed", path: "/codecs-with-dangling-audio-attr.m3u8", verifyFFmpeg: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			masterURL := srv.URL + tc.path
			sess := NewLiveASRSession(LiveASRConfig{
				StreamURL:          masterURL,
				AudioTrackIndex:    0,
				DisableSystemProxy: true,
			}, nil)
			gotURL, gotTrack := sess.resolveHLSAudioStream(t.Context(), masterURL)
			if gotURL != masterURL || gotTrack != 0 {
				t.Fatalf("resolveHLSAudioStream = (%q, %d), want master fallback (%q, 0)", gotURL, gotTrack, masterURL)
			}
			if tc.verifyFFmpeg {
				pcm := captureFFmpegPCM(t, fx.ffmpegBin, gotURL, gotTrack)
				if len(pcm) < 16000 {
					t.Fatalf("captured PCM too short: %d bytes", len(pcm))
				}
			}
		})
	}
}

func TestResolveHLSAudioStreamFinding2TrackIdentityParityWithFFmpeg(t *testing.T) {
	fx := requireHLSFFmpegFixtures(t)

	mediaPlaylist := func(seg string) string {
		return fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.2,\n%s\n#EXT-X-ENDLIST\n", seg)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/multi-group.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			// Two distinct AUDIO groups; DEFAULT=YES on second group does NOT
			// mean FFmpeg 0:a:0 selects the second group.
			fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="g1",NAME="G1",DEFAULT=NO,AUTOSELECT=YES,URI="audio_440.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="g2",NAME="G2",DEFAULT=YES,AUTOSELECT=YES,URI="audio_880.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=1000000,AUDIO="g1"
video_only.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2000000,AUDIO="g2"
video_only.m3u8
`)
		case "/mixed-muxed-separate.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			// Single group mixing a muxed-only rendition (no URI) with separate
			// URI renditions. Track 0 and Track 2 must match unmodified master.
			fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Muxed",DEFAULT=YES,AUTOSELECT=YES
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Alt1",DEFAULT=NO,AUTOSELECT=YES,URI="audio_880.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Alt2",DEFAULT=NO,AUTOSELECT=YES,URI="audio_1320.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=1500000,CODECS="avc1.640028,mp4a.40.2",AUDIO="aud"
muxed_440.m3u8
`)
		case "/single-demuxed.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			// Unambiguous single pure-URI demuxed audio rendition: rewrites to
			// audio_440.m3u8 and captures identical PCM to master.
			fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main",DEFAULT=YES,AUTOSELECT=YES,URI="audio_440.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=10000000,AUDIO="aud"
video_only.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1000000,AUDIO="aud"
video_only.m3u8
`)
		case "/video_only.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, mediaPlaylist("v.ts"))
		case "/muxed_440.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, mediaPlaylist("m440.ts"))
		case "/audio_440.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, mediaPlaylist("a440.ts"))
		case "/audio_880.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, mediaPlaylist("a880.ts"))
		case "/audio_1320.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, mediaPlaylist("a1320.ts"))
		case "/v.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(fx.videoOnly)
		case "/m440.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(fx.muxed440)
		case "/a440.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(fx.audio440)
		case "/a880.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(fx.audio880)
		case "/a1320.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(fx.audio1320)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		name           string
		path           string
		track          int
		wantRewriteURL string // empty means expect fail-open to master
	}{
		{name: "multi-group track 0 fails open", path: "/multi-group.m3u8", track: 0},
		{name: "mixed muxed+separate track 0 fails open", path: "/mixed-muxed-separate.m3u8", track: 0},
		{name: "mixed muxed+separate track 2 fails open", path: "/mixed-muxed-separate.m3u8", track: 2},
		{name: "single unambiguous demuxed track 0 rewrites", path: "/single-demuxed.m3u8", track: 0, wantRewriteURL: srv.URL + "/audio_440.m3u8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			masterURL := srv.URL + tc.path
			sess := NewLiveASRSession(LiveASRConfig{
				StreamURL:          masterURL,
				AudioTrackIndex:    tc.track,
				DisableSystemProxy: true,
			}, nil)
			gotURL, gotTrack := sess.resolveHLSAudioStream(t.Context(), masterURL)
			if tc.wantRewriteURL == "" {
				if gotURL != masterURL || gotTrack != tc.track {
					t.Fatalf("resolveHLSAudioStream = (%q, %d), want master (%q, %d)", gotURL, gotTrack, masterURL, tc.track)
				}
			} else {
				if gotURL != tc.wantRewriteURL || gotTrack != 0 {
					t.Fatalf("resolveHLSAudioStream = (%q, %d), want (%q, 0)", gotURL, gotTrack, tc.wantRewriteURL)
				}
			}

			wantPCM := captureFFmpegPCM(t, fx.ffmpegBin, masterURL, tc.track)
			gotPCM := captureFFmpegPCM(t, fx.ffmpegBin, gotURL, gotTrack)
			if !bytes.Equal(gotPCM, wantPCM) {
				t.Fatalf("captured PCM differs from unmodified master (got %d bytes, want %d bytes)", len(gotPCM), len(wantPCM))
			}
		})
	}
}

func TestLiveASRSessionRunFinding3FallsBackToMasterOnChildFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake whisper-cli helper is POSIX-only")
	}
	fx := requireHLSFFmpegFixtures(t)

	// Set up a tiny fake whisper-cli and dummy model file so LiveASRSession.Run
	// exercises real FFmpeg capture + decodeAudio + fallback end-to-end.
	modelDir := t.TempDir()
	modelFile := filepath.Join(modelDir, "test-model.bin")
	if err := os.WriteFile(modelFile, []byte("fake-ggml"), 0o600); err != nil {
		t.Fatalf("write fake model: %v", err)
	}
	whisperBin := filepath.Join(modelDir, "whisper-cli")
	script := `#!/bin/sh
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-of" ]; then
    shift
    out="$1"
  fi
  shift
done
if [ -n "$out" ]; then
  printf 'fallback ok\n' > "${out}.txt"
fi
`
	if err := os.WriteFile(whisperBin, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake whisper-cli: %v", err)
	}

	mediaPlaylist := func(seg string) string {
		return fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.2,\n%s\n#EXT-X-ENDLIST\n", seg)
	}

	t.Run("broken child HTTP 404 falls back to master", func(t *testing.T) {
		var masterHits atomic.Int32
		var brokenChildHits atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/master.m3u8":
				hit := masterHits.Add(1)
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				if hit == 1 {
					// Pre-resolver sees a low-bitrate child that 404s when FFmpeg opens it.
					fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-STREAM-INF:BANDWIDTH=600000,CODECS="avc1.4d401f,mp4a.40.2"
broken_child.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2000000,CODECS="avc1.640028,mp4a.40.2"
working_child.m3u8
`)
					return
				}
				// Master fallback serves the working child playlist directly.
				fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-STREAM-INF:BANDWIDTH=2000000,CODECS="avc1.640028,mp4a.40.2"
working_child.m3u8
`)
			case "/broken_child.m3u8":
				brokenChildHits.Add(1)
				w.WriteHeader(http.StatusNotFound)
			case "/working_child.m3u8":
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				fmt.Fprint(w, mediaPlaylist("m440.ts"))
			case "/m440.ts":
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = w.Write(fx.muxed440)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		var mu sync.Mutex
		var captions []string
		sess := NewLiveASRSession(LiveASRConfig{
			StreamURL:          srv.URL + "/master.m3u8",
			ModelDir:           modelDir,
			ModelID:            "test-model.bin",
			WhisperBinPath:     whisperBin,
			FFmpegPath:         fx.ffmpegBin,
			DisableSystemProxy: true,
		}, func(line LiveSubtitleLine) {
			mu.Lock()
			captions = append(captions, line.Original)
			mu.Unlock()
		})

		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		if err := sess.Run(ctx); err != nil {
			t.Fatalf("LiveASRSession.Run failed instead of falling back to master: %v", err)
		}
		if brokenChildHits.Load() != 1 {
			t.Fatalf("broken child hits = %d, want 1 (should fall back promptly without retrying child)", brokenChildHits.Load())
		}
		if masterHits.Load() < 2 {
			t.Fatalf("master hits = %d, want >= 2 (pre-resolve + fallback capture)", masterHits.Load())
		}
		mu.Lock()
		gotCaptions := len(captions)
		mu.Unlock()
		if gotCaptions == 0 {
			t.Fatal("expected at least one caption from fallback master capture")
		}
	})

	t.Run("cookie-gated child HTTP 401 falls back to master", func(t *testing.T) {
		var masterHits atomic.Int32
		var unauthChildHits atomic.Int32
		var authChildHits atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/master.m3u8":
				masterHits.Add(1)
				http.SetCookie(w, &http.Cookie{Name: "hls_sid", Value: "ok123", Path: "/"})
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main",DEFAULT=YES,URI="audio_cookie.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000000,AUDIO="aud"
video_only.m3u8
`)
			case "/audio_cookie.m3u8":
				c, err := r.Cookie("hls_sid")
				if err != nil || c.Value != "ok123" {
					unauthChildHits.Add(1)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				authChildHits.Add(1)
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				fmt.Fprint(w, mediaPlaylist("a440.ts"))
			case "/video_only.m3u8":
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				fmt.Fprint(w, mediaPlaylist("v.ts"))
			case "/a440.ts":
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = w.Write(fx.audio440)
			case "/v.ts":
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = w.Write(fx.videoOnly)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		var mu sync.Mutex
		var captions []string
		sess := NewLiveASRSession(LiveASRConfig{
			StreamURL:          srv.URL + "/master.m3u8",
			ModelDir:           modelDir,
			ModelID:            "test-model.bin",
			WhisperBinPath:     whisperBin,
			FFmpegPath:         fx.ffmpegBin,
			DisableSystemProxy: true,
		}, func(line LiveSubtitleLine) {
			mu.Lock()
			captions = append(captions, line.Original)
			mu.Unlock()
		})

		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		if err := sess.Run(ctx); err != nil {
			t.Fatalf("LiveASRSession.Run failed on cookie-gated child: %v", err)
		}
		if unauthChildHits.Load() != 1 {
			t.Fatalf("unauthenticated child hits = %d, want 1", unauthChildHits.Load())
		}
		if authChildHits.Load() < 1 {
			t.Fatalf("authenticated child hits = %d, want >= 1 after master fallback", authChildHits.Load())
		}
		if masterHits.Load() < 2 {
			t.Fatalf("master hits = %d, want >= 2", masterHits.Load())
		}
		mu.Lock()
		gotCaptions := len(captions)
		mu.Unlock()
		if gotCaptions == 0 {
			t.Fatal("expected at least one caption from cookie-authenticated master fallback")
		}
	})
}

func TestResolveHLSAudioStreamFinding4QueryTokenAndBinaryResponseAbort(t *testing.T) {
	t.Run("direct MP4 with m3u8 in query string triggers zero HTTP probes", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		rawURL := srv.URL + "/video.mp4?token=abc_m3u8_xyz#m3u8"
		sess := NewLiveASRSession(LiveASRConfig{
			StreamURL:          rawURL,
			DisableSystemProxy: true,
		}, nil)
		gotURL, gotTrack := sess.resolveHLSAudioStream(t.Context(), rawURL)
		if gotURL != rawURL || gotTrack != 0 {
			t.Fatalf("resolveHLSAudioStream = (%q, %d), want (%q, 0)", gotURL, gotTrack, rawURL)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP probe hits for MP4 with m3u8 query token, got %d", hits.Load())
		}
	})

	t.Run("binary video/mp4 response on .m3u8 path aborts without reading 1 MiB", func(t *testing.T) {
		var bytesWritten atomic.Int64
		chunk := bytes.Repeat([]byte("A"), 32*1024)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Stream 2 MiB in paced chunks so the Linux loopback TCP kernel buffer
			// does not absorb the full 2 MiB before the client's header-time Close
			// reaches the server.
			for range 64 {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(10 * time.Millisecond):
				}
				n, err := w.Write(chunk)
				bytesWritten.Add(int64(n))
				if err != nil {
					return
				}
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
		}))
		t.Cleanup(srv.Close)

		rawURL := srv.URL + "/misleading.m3u8"
		sess := NewLiveASRSession(LiveASRConfig{
			StreamURL:          rawURL,
			DisableSystemProxy: true,
		}, nil)
		gotURL, gotTrack := sess.resolveHLSAudioStream(t.Context(), rawURL)
		if gotURL != rawURL || gotTrack != 0 {
			t.Fatalf("resolveHLSAudioStream = (%q, %d), want (%q, 0)", gotURL, gotTrack, rawURL)
		}
		if written := bytesWritten.Load(); written >= asrHLSMaxPlaylistBytes {
			t.Fatalf("resolver drained %d bytes of video/mp4 response, want immediate abort well below %d", written, asrHLSMaxPlaylistBytes)
		}
	})

	t.Run("non-EXTM3U body on .m3u8 path aborts after 64-byte sniff", func(t *testing.T) {
		var bytesWritten atomic.Int64
		// First chunk is non-EXTM3U binary data; remaining chunks simulate a huge body.
		headerChunk := append([]byte("\x00\x00\x00\x18ftypmp42"), bytes.Repeat([]byte("B"), 1024)...)
		bigChunk := bytes.Repeat([]byte("C"), 64*1024)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			n, err := w.Write(headerChunk)
			bytesWritten.Add(int64(n))
			if err != nil {
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Give the client a moment to inspect the 64-byte prefix and close.
			for range 32 {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(10 * time.Millisecond):
				}
				n, err := w.Write(bigChunk)
				bytesWritten.Add(int64(n))
				if err != nil {
					return
				}
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
		}))
		t.Cleanup(srv.Close)

		rawURL := srv.URL + "/not_hls.m3u8"
		sess := NewLiveASRSession(LiveASRConfig{
			StreamURL:          rawURL,
			DisableSystemProxy: true,
		}, nil)
		gotURL, gotTrack := sess.resolveHLSAudioStream(t.Context(), rawURL)
		if gotURL != rawURL || gotTrack != 0 {
			t.Fatalf("resolveHLSAudioStream = (%q, %d), want (%q, 0)", gotURL, gotTrack, rawURL)
		}
		if written := bytesWritten.Load(); written >= asrHLSMaxPlaylistBytes {
			t.Fatalf("resolver drained %d bytes of non-EXTM3U response, want abort after 64-byte sniff", written)
		}
		if hasHLSPlaylistHeader([]byte("\x00\x00\x00\x18ftypmp42")) {
			t.Fatal("hasHLSPlaylistHeader accepted MP4 ftyp header")
		}
		if !hasHLSPlaylistHeader([]byte("\xef\xbb\xbf#EXTM3U\n#EXT-X-VERSION:3\n")) {
			t.Fatal("hasHLSPlaylistHeader rejected UTF-8 BOM #EXTM3U header")
		}
	})
}

// setupPCMCountingWhisper creates a tiny fake whisper-cli and dummy model file
// in a temp directory. Each transcription writes "pcm=<bytes>" (WAV size minus
// the 44-byte WAV header) so tests can assert exact PCM totals and monotonic
// caption timestamps end-to-end with real FFmpeg.
func setupPCMCountingWhisper(t *testing.T) (modelDir, whisperBin string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake whisper-cli helper is POSIX-only")
	}
	modelDir = t.TempDir()
	modelFile := filepath.Join(modelDir, "test-model.bin")
	if err := os.WriteFile(modelFile, []byte("fake-ggml"), 0o600); err != nil {
		t.Fatalf("write fake model: %v", err)
	}
	whisperBin = filepath.Join(modelDir, "whisper-cli")
	script := `#!/bin/sh
in=""
out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -f)
      shift
      in="$1"
      ;;
    -of)
      shift
      out="$1"
      ;;
  esac
  shift
done
if [ -n "$out" ]; then
  sz=0
  if [ -n "$in" ] && [ -f "$in" ]; then
    sz=$(wc -c < "$in" | tr -d ' ')
  fi
  if [ "$sz" -ge 44 ]; then
    pcm=$((sz - 44))
  else
    pcm=0
  fi
  printf 'pcm=%s\n' "$pcm" > "${out}.txt"
fi
`
	if err := os.WriteFile(whisperBin, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake whisper-cli: %v", err)
	}
	return modelDir, whisperBin
}

func sumCaptionPCMBytes(t *testing.T, lines []LiveSubtitleLine) int64 {
	t.Helper()
	var total int64
	for _, line := range lines {
		val, ok := strings.CutPrefix(strings.TrimSpace(line.Original), "pcm=")
		if !ok {
			t.Fatalf("unexpected stub caption %q, want pcm=<bytes>", line.Original)
		}
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil {
			t.Fatalf("parse stub caption %q: %v", line.Original, err)
		}
		total += n
	}
	return total
}

func TestLiveASRSessionRunMidStreamLiveFallbackOnChild401And404(t *testing.T) {
	modelDir, whisperBin := setupPCMCountingWhisper(t)
	fx := requireHLSFFmpegFixtures(t)

	for _, statusCode := range []int{http.StatusUnauthorized, http.StatusNotFound} {
		t.Run(fmt.Sprintf("child refresh HTTP %d falls back to cookie-setting master", statusCode), func(t *testing.T) {
			var masterHits atomic.Int32
			var unauthChildHits atomic.Int32
			var authChildHits atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/master.m3u8":
					masterHits.Add(1)
					http.SetCookie(w, &http.Cookie{Name: "hls_sid", Value: "live_ok", Path: "/"})
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main",DEFAULT=YES,URI="audio_live.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000000,AUDIO="aud"
video_only.m3u8
`)
				case "/audio_live.m3u8":
					c, err := r.Cookie("hls_sid")
					if err != nil || c.Value != "live_ok" {
						hit := unauthChildHits.Add(1)
						if hit == 1 {
							// First fetch succeeds and delivers seg0 (~40 KB PCM) as a live playlist.
							w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
							fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.2,\na440.ts\n")
							return
						}
						// Subsequent refresh fails with 401/404; FFmpeg 9.1 exits 0.
						w.WriteHeader(statusCode)
						return
					}
					authChildHits.Add(1)
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					// Authenticated master fallback delivers remaining segment cleanly.
					fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:1.2,\na880.ts\n#EXT-X-ENDLIST\n")
				case "/video_only.m3u8":
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.2,\nv.ts\n#EXT-X-ENDLIST\n")
				case "/a440.ts":
					w.Header().Set("Content-Type", "video/mp2t")
					_, _ = w.Write(fx.audio440)
				case "/a880.ts":
					w.Header().Set("Content-Type", "video/mp2t")
					_, _ = w.Write(fx.audio880)
				case "/v.ts":
					w.Header().Set("Content-Type", "video/mp2t")
					_, _ = w.Write(fx.videoOnly)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			var mu sync.Mutex
			var captions []LiveSubtitleLine
			sess := NewLiveASRSession(LiveASRConfig{
				StreamURL:          srv.URL + "/master.m3u8",
				IsFinite:           false,
				ChunkSeconds:       1,
				ModelDir:           modelDir,
				ModelID:            "test-model.bin",
				WhisperBinPath:     whisperBin,
				FFmpegPath:         fx.ffmpegBin,
				DisableSystemProxy: true,
			}, func(line LiveSubtitleLine) {
				mu.Lock()
				captions = append(captions, line)
				mu.Unlock()
			})

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if err := sess.Run(ctx); err != nil {
				t.Fatalf("LiveASRSession.Run failed: %v", err)
			}
			if masterHits.Load() < 2 {
				t.Fatalf("master hits = %d, want >= 2 (pre-resolve + fallback)", masterHits.Load())
			}
			if unauthChildHits.Load() < 2 {
				t.Fatalf("unauthenticated child hits = %d, want >= 2 (initial + failing refresh)", unauthChildHits.Load())
			}
			if authChildHits.Load() < 1 {
				t.Fatalf("authenticated child hits = %d, want >= 1 after master fallback", authChildHits.Load())
			}

			mu.Lock()
			got := slices.Clone(captions)
			mu.Unlock()
			if len(got) < 2 {
				t.Fatalf("captions emitted = %d, want >= 2 across child + master fallback", len(got))
			}
			for i := 1; i < len(got); i++ {
				if got[i].Timestamp.Before(got[i-1].Timestamp) {
					t.Fatalf("live caption timestamp jumped backward: [%d]=%v < [%d]=%v", i, got[i].Timestamp, i-1, got[i-1].Timestamp)
				}
			}
			totalPCM := sumCaptionPCMBytes(t, got)
			// Each 1.2s AAC segment decodes to ~40,960 PCM bytes; both segments together ~81,920 bytes.
			if totalPCM < 70_000 {
				t.Fatalf("total PCM bytes = %d, want >= 70000 (live fallback should capture remaining segment, not stop at ~40960)", totalPCM)
			}
		})
	}
}

func TestLiveASRSessionRunFiniteMidStreamInterruptedSegment(t *testing.T) {
	modelDir, whisperBin := setupPCMCountingWhisper(t)
	fx := requireHLSFFmpegFixtures(t)

	writeTruncatedSegment := func(w http.ResponseWriter, seg []byte) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		part := seg[:len(seg)/4]
		fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nContent-Type: video/mp2t\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(seg))
		_, _ = rw.Write(part)
		_ = rw.Flush()
	}

	t.Run("pre-resolved child truncated segment falls back to master at resumed offset", func(t *testing.T) {
		var masterHits atomic.Int32
		var authChildHits atomic.Int32
		var truncatedHits atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/master.m3u8":
				masterHits.Add(1)
				http.SetCookie(w, &http.Cookie{Name: "hls_sid", Value: "vod_ok", Path: "/"})
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main",DEFAULT=YES,URI="audio.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000000,AUDIO="aud"
video_only.m3u8
`)
			case "/audio.m3u8":
				if c, err := r.Cookie("hls_sid"); err == nil && c.Value == "vod_ok" {
					authChildHits.Add(1)
				}
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.2,\nseg0.ts\n#EXTINF:1.2,\nseg1.ts\n#EXT-X-ENDLIST\n")
			case "/video_only.m3u8":
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.2,\nv.ts\n#EXT-X-ENDLIST\n")
			case "/seg0.ts":
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = w.Write(fx.audio440)
			case "/seg1.ts":
				c, err := r.Cookie("hls_sid")
				if err != nil || c.Value != "vod_ok" {
					truncatedHits.Add(1)
					writeTruncatedSegment(w, fx.audio880)
					return
				}
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = w.Write(fx.audio880)
			case "/v.ts":
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = w.Write(fx.videoOnly)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		var mu sync.Mutex
		var captions []LiveSubtitleLine
		sess := NewLiveASRSession(LiveASRConfig{
			StreamURL:          srv.URL + "/master.m3u8",
			IsFinite:           true,
			PlaybackRate:       8,
			ChunkSeconds:       1,
			ModelDir:           modelDir,
			ModelID:            "test-model.bin",
			WhisperBinPath:     whisperBin,
			FFmpegPath:         fx.ffmpegBin,
			DisableSystemProxy: true,
		}, func(line LiveSubtitleLine) {
			mu.Lock()
			captions = append(captions, line)
			mu.Unlock()
		})

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		if err := sess.Run(ctx); err != nil {
			t.Fatalf("LiveASRSession.Run failed instead of falling back to master: %v", err)
		}
		if truncatedHits.Load() < 1 {
			t.Fatalf("expected truncated seg1 hit on child, got %d", truncatedHits.Load())
		}
		if masterHits.Load() < 2 {
			t.Fatalf("master hits = %d, want >= 2 (pre-resolve + fallback)", masterHits.Load())
		}
		if authChildHits.Load() < 1 {
			t.Fatalf("authenticated child hits = %d, want >= 1", authChildHits.Load())
		}

		mu.Lock()
		got := slices.Clone(captions)
		mu.Unlock()
		if len(got) < 2 {
			t.Fatalf("captions emitted = %d, want >= 2", len(got))
		}
		for i := 1; i < len(got); i++ {
			if got[i].MediaStart < got[i-1].MediaEnd {
				t.Fatalf("finite caption timestamp jumped backward: [%d].MediaStart=%v < [%d].MediaEnd=%v", i, got[i].MediaStart, i-1, got[i-1].MediaEnd)
			}
		}
		totalPCM := sumCaptionPCMBytes(t, got)
		if totalPCM < 65_000 {
			t.Fatalf("total PCM bytes = %d, want >= 65000 after master fallback", totalPCM)
		}
	})

	t.Run("direct finite HLS truncated segment returns error instead of nil", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/direct.m3u8":
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.2,\nseg0.ts\n#EXTINF:1.2,\nseg1.ts\n#EXT-X-ENDLIST\n")
			case "/seg0.ts":
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = w.Write(fx.audio440)
			case "/seg1.ts":
				writeTruncatedSegment(w, fx.audio880)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		sess := NewLiveASRSession(LiveASRConfig{
			StreamURL:          srv.URL + "/direct.m3u8",
			IsFinite:           true,
			PlaybackRate:       8,
			ChunkSeconds:       1,
			ModelDir:           modelDir,
			ModelID:            "test-model.bin",
			WhisperBinPath:     whisperBin,
			FFmpegPath:         fx.ffmpegBin,
			DisableSystemProxy: true,
		}, nil)

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		err := sess.Run(ctx)
		if err == nil {
			t.Fatal("LiveASRSession.Run returned nil on truncated finite HLS segment, want error")
		}
	})
}

// setupPCMCapturingWhisper creates a fake whisper-cli that appends each chunk's
// raw s16le PCM payload (after the 44-byte WAV header) to pcmOutPath and writes
// "pcm=<bytes>" to the caption output so tests can verify both exact PCM totals
// and tone continuity across handoffs.
func setupPCMCapturingWhisper(t *testing.T, pcmOutPath string) (modelDir, whisperBin string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake whisper-cli helper is POSIX-only")
	}
	modelDir = t.TempDir()
	modelFile := filepath.Join(modelDir, "test-model.bin")
	if err := os.WriteFile(modelFile, []byte("fake-ggml"), 0o600); err != nil {
		t.Fatalf("write fake model: %v", err)
	}
	whisperBin = filepath.Join(modelDir, "whisper-cli")
	script := fmt.Sprintf(`#!/bin/sh
in=""
out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -f)
      shift
      in="$1"
      ;;
    -of)
      shift
      out="$1"
      ;;
  esac
  shift
done
if [ -n "$out" ]; then
  sz=0
  if [ -n "$in" ] && [ -f "$in" ]; then
    sz=$(wc -c < "$in" | tr -d ' ')
    if [ "$sz" -gt 44 ]; then
      tail -c +45 "$in" >> %q
    fi
  fi
  if [ "$sz" -ge 44 ]; then
    pcm=$((sz - 44))
  else
    pcm=0
  fi
  printf 'pcm=%%s\n' "$pcm" > "${out}.txt"
fi
`, pcmOutPath)
	if err := os.WriteFile(whisperBin, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake whisper-cli: %v", err)
	}
	return modelDir, whisperBin
}

// dominantToneHz returns the candidate frequency with the highest DFT magnitude
// in the [startSec, startSec+durSec] window of 16 kHz mono s16le PCM.
func dominantToneHz(t *testing.T, pcm []byte, startSec, durSec float64, candidates []float64) float64 {
	t.Helper()
	const sampleRate = 16000.0
	startSample := int(math.Round(startSec * sampleRate))
	numSamples := int(math.Round(durSec * sampleRate))
	totalSamples := len(pcm) / 2
	if startSample < 0 || numSamples <= 0 || startSample+numSamples > totalSamples {
		t.Fatalf("PCM window [%.2fs, %.2fs] out of range (total %.2fs / %d bytes)",
			startSec, startSec+durSec, float64(totalSamples)/sampleRate, len(pcm))
	}
	bestFreq := 0.0
	bestMag := -1.0
	for _, freq := range candidates {
		var re, im float64
		omega := 2 * math.Pi * freq / sampleRate
		for i := range numSamples {
			off := (startSample + i) * 2
			s := float64(int16(binary.LittleEndian.Uint16(pcm[off : off+2])))
			angle := omega * float64(i)
			re += s * math.Cos(angle)
			im -= s * math.Sin(angle)
		}
		mag := math.Hypot(re, im)
		if mag > bestMag {
			bestMag = mag
			bestFreq = freq
		}
	}
	return bestFreq
}

func TestLiveASRSessionRunFiniteLateSegmentFallbackResumesOffset(t *testing.T) {
	fx := requireHLSFFmpegFixtures(t)

	// Build a real 9s continuous multi-tone HLS VOD playlist (6 x 1.5s distinct
	// tones: 300, 500, 700, 900, 1100, 1300 Hz) so we can verify both exact PCM
	// byte continuity and tone continuity across the StartOffset=1.1s handoff.
	vodDir := t.TempDir()
	vodPlaylist := filepath.Join(vodDir, "vod.m3u8")
	toneFreqs := []float64{300, 500, 700, 900, 1100, 1300}
	genCmd := exec.CommandContext(t.Context(), fx.ffmpegBin,
		"-hide_banner", "-v", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=300:sample_rate=16000:duration=1.5",
		"-f", "lavfi", "-i", "sine=frequency=500:sample_rate=16000:duration=1.5",
		"-f", "lavfi", "-i", "sine=frequency=700:sample_rate=16000:duration=1.5",
		"-f", "lavfi", "-i", "sine=frequency=900:sample_rate=16000:duration=1.5",
		"-f", "lavfi", "-i", "sine=frequency=1100:sample_rate=16000:duration=1.5",
		"-f", "lavfi", "-i", "sine=frequency=1300:sample_rate=16000:duration=1.5",
		"-filter_complex", "[0:a][1:a][2:a][3:a][4:a][5:a]concat=n=6:v=0:a=1[a]",
		"-map", "[a]",
		"-c:a", "aac", "-f", "hls", "-hls_time", "1.5", "-hls_playlist_type", "vod",
		"-hls_segment_filename", filepath.Join(vodDir, "seg%d.ts"),
		vodPlaylist,
	)
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Fatalf("generate 9s multi-tone HLS VOD fixture: %v: %s", err, string(out))
	}
	vodBytes, err := os.ReadFile(vodPlaylist)
	if err != nil {
		t.Fatalf("read vod.m3u8: %v", err)
	}

	const startOffset = 1100 * time.Millisecond

	// First measure uninterrupted baseline PCM bytes with StartOffset=1.1s.
	basePCMPath := filepath.Join(t.TempDir(), "baseline.pcm")
	baseModelDir, baseWhisperBin := setupPCMCapturingWhisper(t, basePCMPath)
	baseSrv := httptest.NewServer(http.FileServer(http.Dir(vodDir)))
	t.Cleanup(baseSrv.Close)
	var baseMu sync.Mutex
	var baseCaptions []LiveSubtitleLine
	baseSess := NewLiveASRSession(LiveASRConfig{
		StreamURL:          baseSrv.URL + "/vod.m3u8",
		IsFinite:           true,
		StartOffset:        startOffset,
		PlaybackRate:       8,
		ChunkSeconds:       2,
		ModelDir:           baseModelDir,
		ModelID:            "test-model.bin",
		WhisperBinPath:     baseWhisperBin,
		FFmpegPath:         fx.ffmpegBin,
		DisableSystemProxy: true,
	}, func(line LiveSubtitleLine) {
		baseMu.Lock()
		baseCaptions = append(baseCaptions, line)
		baseMu.Unlock()
	})
	baseCtx, baseCancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer baseCancel()
	if err := baseSess.Run(baseCtx); err != nil {
		t.Fatalf("baseline Run failed: %v", err)
	}
	baseMu.Lock()
	baselinePCM := sumCaptionPCMBytes(t, baseCaptions)
	baseMu.Unlock()
	if baselinePCM < 240_000 || baselinePCM > 270_000 {
		t.Fatalf("baseline PCM = %d, want ~255616 for 9s VOD from StartOffset=1.1s", baselinePCM)
	}

	type modeCase struct {
		name    string
		headers map[string]string
	}
	modes := []modeCase{
		{name: "direct"},
		{name: "same-origin-proxy", headers: map[string]string{"Authorization": "Bearer test-token"}},
	}

	for _, mode := range modes {
		for _, statusCode := range []int{http.StatusUnauthorized, http.StatusNotFound} {
			t.Run(fmt.Sprintf("%s/late_HTTP_%d", mode.name, statusCode), func(t *testing.T) {
				pcmOutPath := filepath.Join(t.TempDir(), "captured.pcm")
				modelDir, whisperBin := setupPCMCapturingWhisper(t, pcmOutPath)

				var masterHits atomic.Int32
				var failedSegHits atomic.Int32
				var fallbackChildHits atomic.Int32

				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/master.m3u8":
						hit := masterHits.Add(1)
						w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
						if hit == 1 {
							// Pre-resolver picks vod_unauth.m3u8 where seg4+ fail.
							fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main",DEFAULT=YES,URI="vod_unauth.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000000,AUDIO="aud"
video_only.m3u8
`)
							return
						}
						// Master fallback serves authenticated/working child playlist.
						fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main",DEFAULT=YES,URI="vod_ok.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000000,AUDIO="aud"
video_only.m3u8
`)
					case "/vod_unauth.m3u8":
						w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
						// Rewrite segment paths to /unauth/seg*.ts so seg4+ fail on child.
						body := strings.ReplaceAll(string(vodBytes), "seg", "unauth/seg")
						_, _ = w.Write([]byte(body))
					case "/vod_ok.m3u8":
						fallbackChildHits.Add(1)
						w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
						_, _ = w.Write(vodBytes)
					case "/video_only.m3u8":
						w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
						fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.2,\nv.ts\n#EXT-X-ENDLIST\n")
					case "/v.ts":
						w.Header().Set("Content-Type", "video/mp2t")
						_, _ = w.Write(fx.videoOnly)
					default:
						if strings.HasPrefix(r.URL.Path, "/unauth/") {
							name := strings.TrimPrefix(r.URL.Path, "/unauth/")
							if strings.HasPrefix(name, "seg") && strings.HasSuffix(name, ".ts") {
								if name >= "seg4.ts" {
									failedSegHits.Add(1)
									w.WriteHeader(statusCode)
									return
								}
								http.ServeFile(w, r, filepath.Join(vodDir, name))
								return
							}
						}
						name := strings.TrimPrefix(r.URL.Path, "/")
						if strings.HasPrefix(name, "seg") && strings.HasSuffix(name, ".ts") {
							http.ServeFile(w, r, filepath.Join(vodDir, name))
							return
						}
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				t.Cleanup(srv.Close)

				var mu sync.Mutex
				var captions []LiveSubtitleLine
				sess := NewLiveASRSession(LiveASRConfig{
					StreamURL:          srv.URL + "/master.m3u8",
					IsFinite:           true,
					StartOffset:        startOffset,
					PlaybackRate:       8,
					ChunkSeconds:       2,
					Headers:            mode.headers,
					ModelDir:           modelDir,
					ModelID:            "test-model.bin",
					WhisperBinPath:     whisperBin,
					FFmpegPath:         fx.ffmpegBin,
					DisableSystemProxy: true,
				}, func(line LiveSubtitleLine) {
					mu.Lock()
					captions = append(captions, line)
					mu.Unlock()
				})

				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				if err := sess.Run(ctx); err != nil {
					t.Fatalf("LiveASRSession.Run failed: %v", err)
				}
				if failedSegHits.Load() < 1 {
					t.Fatalf("expected seg4 failure hit on child, got %d", failedSegHits.Load())
				}
				if masterHits.Load() < 2 {
					t.Fatalf("master hits = %d, want >= 2", masterHits.Load())
				}
				if fallbackChildHits.Load() < 1 {
					t.Fatalf("fallback child hits = %d, want >= 1", fallbackChildHits.Load())
				}

				mu.Lock()
				got := slices.Clone(captions)
				mu.Unlock()
				if len(got) < 3 {
					t.Fatalf("captions emitted = %d, want >= 3", len(got))
				}
				if got[0].MediaStart != startOffset {
					t.Fatalf("first caption MediaStart = %v, want %v", got[0].MediaStart, startOffset)
				}
				for i := 0; i < len(got); i++ {
					if got[i].MediaEnd <= got[i].MediaStart {
						t.Fatalf("caption[%d] non-positive range: [%v, %v]", i, got[i].MediaStart, got[i].MediaEnd)
					}
					if i > 0 && got[i].MediaStart < got[i-1].MediaEnd {
						t.Fatalf("caption timestamp jumped backward: [%d].MediaStart=%v < [%d].MediaEnd=%v", i, got[i].MediaStart, i-1, got[i-1].MediaEnd)
					}
				}

				totalPCM := sumCaptionPCMBytes(t, got)
				const maxDelta = 4096 // ±128ms (2 AAC frames)
				diff := totalPCM - baselinePCM
				if diff < 0 {
					diff = -diff
				}
				if diff > maxDelta {
					t.Fatalf("total PCM bytes = %d (baseline = %d, delta = %d), want within ±%d bytes (no ~1s handoff gap)", totalPCM, baselinePCM, diff, maxDelta)
				}

				// Verify tone continuity across the entire stream including the
				// post-handoff 1100 Hz (6.0-7.5s media -> 4.9-6.4s captured) and
				// 1300 Hz (7.5-9.0s media -> 6.4-7.9s captured) segments.
				capturedPCM, err := os.ReadFile(pcmOutPath)
				if err != nil {
					t.Fatalf("read captured PCM: %v", err)
				}
				for _, tc := range []struct {
					windowStart float64
					wantHz      float64
				}{
					{0.7, 500},
					{2.2, 700},
					{3.7, 900},
					{5.2, 1100}, // directly across the seg4 handoff!
					{6.7, 1300},
				} {
					if gotHz := dominantToneHz(t, capturedPCM, tc.windowStart, 0.5, toneFreqs); gotHz != tc.wantHz {
						t.Fatalf("dominant tone at captured %.1fs = %.0f Hz, want %.0f Hz", tc.windowStart, gotHz, tc.wantHz)
					}
				}
			})
		}
	}
}

func TestLiveASRSessionRunFiniteIsolatedMiddleSegment404(t *testing.T) {
	fx := requireHLSFFmpegFixtures(t)

	// Build a continuous 6s 3-segment HLS VOD (3 x 2.0s distinct tones: 440,
	// 880, 1320 Hz). seg1.ts (~65,536 PCM bytes) returns HTTP 404 while seg0.ts
	// and seg2.ts return HTTP 200.
	vodDir := t.TempDir()
	vodPlaylist := filepath.Join(vodDir, "vod.m3u8")
	toneFreqs := []float64{440, 880, 1320}
	genCmd := exec.CommandContext(t.Context(), fx.ffmpegBin,
		"-hide_banner", "-v", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000:duration=2.0",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=16000:duration=2.0",
		"-f", "lavfi", "-i", "sine=frequency=1320:sample_rate=16000:duration=2.0",
		"-filter_complex", "[0:a][1:a][2:a]concat=n=3:v=0:a=1[a]",
		"-map", "[a]",
		"-c:a", "aac", "-f", "hls", "-hls_time", "2.0", "-hls_playlist_type", "vod",
		"-hls_segment_filename", filepath.Join(vodDir, "seg%d.ts"),
		vodPlaylist,
	)
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Fatalf("generate 6s 3-segment HLS VOD fixture: %v: %s", err, string(out))
	}
	vodBytes, err := os.ReadFile(vodPlaylist)
	if err != nil {
		t.Fatalf("read vod.m3u8: %v", err)
	}

	// Measure uninterrupted baseline PCM bytes (~194,560 bytes).
	basePCMPath := filepath.Join(t.TempDir(), "baseline.pcm")
	baseModelDir, baseWhisperBin := setupPCMCapturingWhisper(t, basePCMPath)
	baseSrv := httptest.NewServer(http.FileServer(http.Dir(vodDir)))
	t.Cleanup(baseSrv.Close)
	var baseMu sync.Mutex
	var baseCaptions []LiveSubtitleLine
	baseSess := NewLiveASRSession(LiveASRConfig{
		StreamURL:          baseSrv.URL + "/vod.m3u8",
		IsFinite:           true,
		PlaybackRate:       8,
		ChunkSeconds:       2,
		ModelDir:           baseModelDir,
		ModelID:            "test-model.bin",
		WhisperBinPath:     baseWhisperBin,
		FFmpegPath:         fx.ffmpegBin,
		DisableSystemProxy: true,
	}, func(line LiveSubtitleLine) {
		baseMu.Lock()
		baseCaptions = append(baseCaptions, line)
		baseMu.Unlock()
	})
	baseCtx, baseCancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer baseCancel()
	if err := baseSess.Run(baseCtx); err != nil {
		t.Fatalf("baseline Run failed: %v", err)
	}
	baseMu.Lock()
	baselinePCM := sumCaptionPCMBytes(t, baseCaptions)
	baseMu.Unlock()
	if baselinePCM < 180_000 {
		t.Fatalf("baseline PCM = %d, want >= 180000 for 6s 3-segment VOD", baselinePCM)
	}

	type modeCase struct {
		name    string
		headers map[string]string
	}
	modes := []modeCase{
		{name: "direct"},
		{name: "same-origin-proxy", headers: map[string]string{"Authorization": "Bearer test-token"}},
	}

	for _, mode := range modes {
		t.Run(mode.name+"/pre-resolved_child_middle_404_falls_back_to_master_and_recovers_seg1_seg2", func(t *testing.T) {
			pcmOutPath := filepath.Join(t.TempDir(), "captured.pcm")
			modelDir, whisperBin := setupPCMCapturingWhisper(t, pcmOutPath)

			var masterHits atomic.Int32
			var seg1FailHits atomic.Int32
			var fallbackChildHits atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/master.m3u8":
					hit := masterHits.Add(1)
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					if hit == 1 {
						fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main",DEFAULT=YES,URI="vod_missing_mid.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000000,AUDIO="aud"
video_only.m3u8
`)
						return
					}
					fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main",DEFAULT=YES,URI="vod_ok.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000000,AUDIO="aud"
video_only.m3u8
`)
				case "/vod_missing_mid.m3u8":
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					body := strings.ReplaceAll(string(vodBytes), "seg", "broken/seg")
					_, _ = w.Write([]byte(body))
				case "/vod_ok.m3u8":
					fallbackChildHits.Add(1)
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					_, _ = w.Write(vodBytes)
				case "/video_only.m3u8":
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.2,\nv.ts\n#EXT-X-ENDLIST\n")
				case "/v.ts":
					w.Header().Set("Content-Type", "video/mp2t")
					_, _ = w.Write(fx.videoOnly)
				default:
					if strings.HasPrefix(r.URL.Path, "/broken/") {
						name := strings.TrimPrefix(r.URL.Path, "/broken/")
						if name == "seg1.ts" {
							seg1FailHits.Add(1)
							w.WriteHeader(http.StatusNotFound)
							return
						}
						if strings.HasPrefix(name, "seg") && strings.HasSuffix(name, ".ts") {
							http.ServeFile(w, r, filepath.Join(vodDir, name))
							return
						}
					}
					name := strings.TrimPrefix(r.URL.Path, "/")
					if strings.HasPrefix(name, "seg") && strings.HasSuffix(name, ".ts") {
						http.ServeFile(w, r, filepath.Join(vodDir, name))
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			var mu sync.Mutex
			var captions []LiveSubtitleLine
			sess := NewLiveASRSession(LiveASRConfig{
				StreamURL:          srv.URL + "/master.m3u8",
				IsFinite:           true,
				PlaybackRate:       8,
				ChunkSeconds:       2,
				Headers:            mode.headers,
				ModelDir:           modelDir,
				ModelID:            "test-model.bin",
				WhisperBinPath:     whisperBin,
				FFmpegPath:         fx.ffmpegBin,
				DisableSystemProxy: true,
			}, func(line LiveSubtitleLine) {
				mu.Lock()
				captions = append(captions, line)
				mu.Unlock()
			})

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if err := sess.Run(ctx); err != nil {
				t.Fatalf("LiveASRSession.Run failed instead of falling back to master: %v", err)
			}
			if seg1FailHits.Load() < 1 {
				t.Fatalf("expected seg1 404 hit on child, got %d", seg1FailHits.Load())
			}
			if masterHits.Load() < 2 {
				t.Fatalf("master hits = %d, want >= 2 (pre-resolve + fallback)", masterHits.Load())
			}
			if fallbackChildHits.Load() < 1 {
				t.Fatalf("fallback child hits = %d, want >= 1", fallbackChildHits.Load())
			}

			mu.Lock()
			got := slices.Clone(captions)
			mu.Unlock()
			for i := 1; i < len(got); i++ {
				if got[i].MediaStart < got[i-1].MediaEnd {
					t.Fatalf("caption timestamp jumped backward: [%d].MediaStart=%v < [%d].MediaEnd=%v", i, got[i].MediaStart, i-1, got[i-1].MediaEnd)
				}
			}

			totalPCM := sumCaptionPCMBytes(t, got)
			const maxDelta = 4096
			diff := totalPCM - baselinePCM
			if diff < 0 {
				diff = -diff
			}
			if diff > maxDelta {
				t.Fatalf("total PCM bytes = %d (baseline = %d, delta = %d), want within ±%d bytes (must recover seg1 + seg2)", totalPCM, baselinePCM, diff, maxDelta)
			}

			capturedPCM, err := os.ReadFile(pcmOutPath)
			if err != nil {
				t.Fatalf("read captured PCM: %v", err)
			}
			for _, tc := range []struct {
				windowStart float64
				wantHz      float64
			}{
				{0.5, 440},
				{2.5, 880},  // recovered middle seg1!
				{4.5, 1320}, // seg2!
			} {
				if gotHz := dominantToneHz(t, capturedPCM, tc.windowStart, 0.8, toneFreqs); gotHz != tc.wantHz {
					t.Fatalf("dominant tone at %.1fs = %.0f Hz, want %.0f Hz", tc.windowStart, gotHz, tc.wantHz)
				}
			}
		})

		t.Run(mode.name+"/direct_finite_middle_404_returns_error", func(t *testing.T) {
			modelDir, whisperBin := setupPCMCountingWhisper(t)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/direct.m3u8":
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					_, _ = w.Write(vodBytes)
				case "/seg1.ts":
					w.WriteHeader(http.StatusNotFound)
				default:
					name := strings.TrimPrefix(r.URL.Path, "/")
					if strings.HasPrefix(name, "seg") && strings.HasSuffix(name, ".ts") {
						http.ServeFile(w, r, filepath.Join(vodDir, name))
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			sess := NewLiveASRSession(LiveASRConfig{
				StreamURL:          srv.URL + "/direct.m3u8",
				IsFinite:           true,
				PlaybackRate:       8,
				ChunkSeconds:       2,
				Headers:            mode.headers,
				ModelDir:           modelDir,
				ModelID:            "test-model.bin",
				WhisperBinPath:     whisperBin,
				FFmpegPath:         fx.ffmpegBin,
				DisableSystemProxy: true,
			}, nil)

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if err := sess.Run(ctx); err == nil {
				t.Fatal("LiveASRSession.Run returned nil on isolated middle finite HLS segment 404, want error")
			}
		})
	}
}

func TestLiveASRSessionRunHealthyFiniteHLSNoFallback(t *testing.T) {
	modelDir, whisperBin := setupPCMCountingWhisper(t)
	fx := requireHLSFFmpegFixtures(t)

	var masterHits atomic.Int32
	var childHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			masterHits.Add(1)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main",DEFAULT=YES,URI="audio_ok.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000000,AUDIO="aud"
video_only.m3u8
`)
		case "/audio_ok.m3u8":
			childHits.Add(1)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.2,\na440.ts\n#EXTINF:1.2,\na880.ts\n#EXT-X-ENDLIST\n")
		case "/video_only.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.2,\nv.ts\n#EXT-X-ENDLIST\n")
		case "/a440.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(fx.audio440)
		case "/a880.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(fx.audio880)
		case "/v.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(fx.videoOnly)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	var mu sync.Mutex
	var captions []LiveSubtitleLine
	sess := NewLiveASRSession(LiveASRConfig{
		StreamURL:          srv.URL + "/master.m3u8",
		IsFinite:           true,
		PlaybackRate:       8,
		ChunkSeconds:       1,
		ModelDir:           modelDir,
		ModelID:            "test-model.bin",
		WhisperBinPath:     whisperBin,
		FFmpegPath:         fx.ffmpegBin,
		DisableSystemProxy: true,
	}, func(line LiveSubtitleLine) {
		mu.Lock()
		captions = append(captions, line)
		mu.Unlock()
	})

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := sess.Run(ctx); err != nil {
		t.Fatalf("healthy finite HLS Run failed: %v", err)
	}
	if masterHits.Load() != 1 {
		t.Fatalf("master hits = %d, want 1 (0 fallback retries on healthy finite HLS)", masterHits.Load())
	}
	if childHits.Load() < 1 {
		t.Fatalf("child hits = %d, want >= 1", childHits.Load())
	}
	mu.Lock()
	got := slices.Clone(captions)
	mu.Unlock()
	if len(got) == 0 {
		t.Fatal("expected captions from healthy finite HLS stream")
	}
	if totalPCM := sumCaptionPCMBytes(t, got); totalPCM < 70_000 {
		t.Fatalf("total PCM bytes = %d, want >= 70000 for 2-segment finite HLS", totalPCM)
	}
}

// generateHLSVOD encodes freqs as consecutive equal-length tones into an HLS
// VOD playlist under dir and returns the playlist bytes. Distinct tones make
// the captured PCM verifiable sample-for-sample across a seek handoff.
func generateHLSVOD(t *testing.T, ffmpegBin, dir, prefix string, freqs []float64, toneSeconds, hlsTime float64) []byte {
	t.Helper()
	args := []string{"-hide_banner", "-v", "error", "-y"}
	for _, f := range freqs {
		args = append(args, "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%g:sample_rate=16000:duration=%g", f, toneSeconds))
	}
	var graph strings.Builder
	for i := range freqs {
		fmt.Fprintf(&graph, "[%d:a]", i)
	}
	fmt.Fprintf(&graph, "concat=n=%d:v=0:a=1[a]", len(freqs))
	args = append(args,
		"-filter_complex", graph.String(), "-map", "[a]",
		"-c:a", "aac", "-f", "hls", "-hls_time", strconv.FormatFloat(hlsTime, 'f', -1, 64),
		"-hls_playlist_type", "vod",
		"-hls_segment_filename", filepath.Join(dir, prefix+"seg%d.ts"),
		filepath.Join(dir, prefix+".m3u8"),
	)
	cmd := exec.CommandContext(t.Context(), ffmpegBin, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate %s HLS VOD fixture: %v: %s", prefix, err, string(out))
	}
	playlist, err := os.ReadFile(filepath.Join(dir, prefix+".m3u8"))
	if err != nil {
		t.Fatalf("read %s.m3u8: %v", prefix, err)
	}
	return playlist
}

// hlsSegmentEntryLines extracts the #EXTINF+duration URI pairs of a media
// playlist, rewriting each URI under uriPrefix.
func hlsSegmentEntryLines(t *testing.T, playlist []byte, uriPrefix string) []string {
	t.Helper()
	var out []string
	lines := strings.Split(strings.ReplaceAll(string(playlist), "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "#EXTINF:") {
			continue
		}
		if i+1 >= len(lines) {
			t.Fatalf("playlist ends after %q", line)
		}
		uri := strings.TrimSpace(lines[i+1])
		out = append(out, line, uriPrefix+uri)
		i++
	}
	if len(out) == 0 {
		t.Fatal("playlist has no segment entries")
	}
	return out
}

// buildDiscontinuityPlaylist concatenates two independently encoded HLS VOD
// playlists with #EXT-X-DISCONTINUITY between them. Each part starts its own
// PTS at zero, which is the PTS reset the capture must survive.
func buildDiscontinuityPlaylist(t *testing.T, first, second []byte) []byte {
	t.Helper()
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n")
	for _, line := range hlsSegmentEntryLines(t, first, "a/") {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteString("#EXT-X-DISCONTINUITY\n")
	for _, line := range hlsSegmentEntryLines(t, second, "b/") {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return []byte(b.String())
}

type pcmSessionResult struct {
	lines []LiveSubtitleLine
	pcm   []byte
	err   error
}

// runPCMSession runs a real LiveASRSession end-to-end with the PCM-capturing
// whisper stub, returning every final line and the concatenated PCM the
// recognizer received.
func runPCMSession(t *testing.T, cfg LiveASRConfig, timeout time.Duration) pcmSessionResult {
	t.Helper()
	pcmPath := filepath.Join(t.TempDir(), "captured.pcm")
	modelDir, whisperBin := setupPCMCapturingWhisper(t, pcmPath)
	cfg.ModelDir = modelDir
	cfg.ModelID = "test-model.bin"
	cfg.WhisperBinPath = whisperBin
	cfg.DisableSystemProxy = true
	var mu sync.Mutex
	var lines []LiveSubtitleLine
	sess := NewLiveASRSession(cfg, func(line LiveSubtitleLine) {
		mu.Lock()
		lines = append(lines, line)
		mu.Unlock()
	})
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	err := sess.Run(ctx)
	pcm, readErr := os.ReadFile(pcmPath)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatalf("read captured PCM: %v", readErr)
	}
	mu.Lock()
	defer mu.Unlock()
	return pcmSessionResult{lines: slices.Clone(lines), pcm: pcm, err: err}
}

// hlsSeekSkipBytes mirrors buildASRHLSSegmentSeekPlan's arithmetic to report
// how many leading bytes of the uninterrupted baseline a finite seek must
// discard: the segments before the enclosing one plus the exact leading
// samples of that segment.
func hlsSeekSkipBytes(t *testing.T, playlist []byte, offset time.Duration) int64 {
	t.Helper()
	pl, ok := parseASRHLSMediaPlaylist(string(playlist))
	if !ok {
		t.Fatalf("test playlist does not parse: %s", playlist)
	}
	cumulative := make([]time.Duration, len(pl.segments)+1)
	for i, seg := range pl.segments {
		cumulative[i+1] = cumulative[i] + seg.duration
	}
	first := 0
	for i := range pl.segments {
		if cumulative[i] <= offset {
			first = i
			continue
		}
		break
	}
	beforeSamples := int64(math.Round(float64(cumulative[first]) * 16000 / float64(time.Second)))
	delta := offset - cumulative[first]
	deltaSamples := int64(math.Round(float64(delta) * 16000 / float64(time.Second)))
	return (beforeSamples + deltaSamples) * 2
}

// assertExactSeekSuffix asserts that captured is the decoded baseline suffix
// starting at skip, allowing only sub-frame differences. Segment boundaries
// follow AAC frame quantization in muxed playlists, so the capture may start
// or end within one frame of the requested sample; anything larger is a
// dropped or replayed section. The codec's first frames after a seek can also
// decode differently because the decoder has no overlap state.
func assertExactSeekSuffix(t *testing.T, baseline, captured []byte, skip int64) {
	t.Helper()
	if skip < 0 || skip > int64(len(baseline)) {
		t.Fatalf("skip %d outside baseline %d bytes", skip, len(baseline))
	}
	suffix := baseline[skip:]
	const maxPrimingBytes = 4096 // two 16 kHz AAC frames
	const maxFrameBytes = 1600   // 50 ms at 16 kHz mono s16le
	delta := len(captured) - len(suffix)
	if delta > maxFrameBytes || delta < -maxFrameBytes {
		t.Fatalf("captured PCM = %d bytes, want %d (baseline %d - skip %d) within one %d-byte frame; dropped or replayed audio",
			len(captured), len(suffix), len(baseline), skip, maxFrameBytes)
	}
	got, want := captured, suffix
	if delta > 0 {
		got = got[delta:]
	} else if delta < 0 {
		want = want[-delta:]
	}
	lastDiff := -1
	for i := len(want) - 1; i >= 0; i-- {
		if got[i] != want[i] {
			lastDiff = i
			break
		}
	}
	if lastDiff >= maxPrimingBytes {
		t.Fatalf("captured audio diverges from the seek suffix at byte %d, want differences confined to the first %d bytes (decoder priming only)", lastDiff, maxPrimingBytes)
	}
}

// assertToneContinuity compares windows of the seeked capture with the same
// media positions of the uninterrupted baseline.
func assertToneContinuity(t *testing.T, baseline, captured []byte, offset time.Duration, candidates []float64) {
	t.Helper()
	if len(captured) == 0 {
		t.Fatal("captured PCM is empty")
	}
	capturedSeconds := float64(len(captured)) / 32000
	baselineSeconds := float64(len(baseline)) / 32000
	offSeconds := offset.Seconds()
	for start := 0.75; start+0.5 <= capturedSeconds; start += 1.25 {
		baseStart := offSeconds + start
		if baseStart+0.5 > baselineSeconds {
			break
		}
		want := dominantToneHz(t, baseline, baseStart, 0.5, candidates)
		if got := dominantToneHz(t, captured, start, 0.5, candidates); got != want {
			t.Fatalf("dominant tone at captured %.2fs = %.0f Hz, want %.0f Hz from the baseline at media %.2fs", start, got, want, baseStart)
		}
	}
}

// prefixHLSPlaylistURIs prefixes every segment URI line of a media playlist so
// a test server can serve fixture parts from separate directories.
func prefixHLSPlaylistURIs(playlist []byte, prefix string) string {
	lines := strings.Split(strings.ReplaceAll(string(playlist), "\r\n", "\n"), "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		lines[i] = prefix + trimmed
	}
	return strings.Join(lines, "\n")
}

// generateMuxedHLSVOD encodes a black video plus the tone sequence into one
// muxed HLS VOD, so segment boundaries follow video keyframes and the audio is
// interleaved exactly as in a real muxed variant.
func generateMuxedHLSVOD(t *testing.T, ffmpegBin, dir, prefix string, freqs []float64, toneSeconds, hlsTime float64) []byte {
	t.Helper()
	args := []string{"-hide_banner", "-v", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=black:s=64x64:d=%g", toneSeconds*float64(len(freqs)))}
	for _, f := range freqs {
		args = append(args,
			"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%g:sample_rate=16000:duration=%g", f, toneSeconds))
	}
	var graph strings.Builder
	for i := range freqs {
		fmt.Fprintf(&graph, "[%d:a]", i+1)
	}
	fmt.Fprintf(&graph, "concat=n=%d:v=0:a=1[a]", len(freqs))
	args = append(args,
		"-filter_complex", graph.String(), "-map", "0:v", "-map", "[a]",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-g", "30", "-c:a", "aac",
		"-f", "hls", "-hls_time", strconv.FormatFloat(hlsTime, 'f', -1, 64),
		"-hls_playlist_type", "vod",
		"-hls_segment_filename", filepath.Join(dir, prefix+"seg%d.ts"),
		filepath.Join(dir, prefix+".m3u8"),
	)
	cmd := exec.CommandContext(t.Context(), ffmpegBin, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate lagged muxed HLS fixture: %v: %s", err, string(out))
	}
	playlist, err := os.ReadFile(filepath.Join(dir, prefix+".m3u8"))
	if err != nil {
		t.Fatalf("read %s.m3u8: %v", prefix, err)
	}
	return playlist
}

// TestLiveASRSessionRunFiniteHLSSegmentExactSeek covers finding 1: a finite
// HLS seek must discard or replay no audio, including across
// #EXT-X-DISCONTINUITY PTS resets, for direct and same-origin proxy captures.
func TestLiveASRSessionRunFiniteHLSSegmentExactSeek(t *testing.T) {
	fx := requireHLSFFmpegFixtures(t)
	toneFreqs := []float64{300, 500, 700, 900, 1100, 1300}

	continuousDir := t.TempDir()
	continuousPlaylist := generateHLSVOD(t, fx.ffmpegBin, continuousDir, "vod", toneFreqs, 1.5, 1.5)
	if err := os.WriteFile(filepath.Join(continuousDir, "master-muxed.m3u8"), []byte(`#EXTM3U
#EXT-X-VERSION:3
#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=640x360,CODECS="avc1.4d401f,mp4a.40.2"
vod.m3u8
`), 0o600); err != nil {
		t.Fatal(err)
	}

	muxedDir := t.TempDir()
	muxedPlaylist := generateMuxedHLSVOD(t, fx.ffmpegBin, muxedDir, "vod", toneFreqs, 1.5, 1.5)

	discDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(discDir, "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(discDir, "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	firstHalf := generateHLSVOD(t, fx.ffmpegBin, filepath.Join(discDir, "a"), "vod", toneFreqs[:3], 1.5, 1.5)
	secondHalf := generateHLSVOD(t, fx.ffmpegBin, filepath.Join(discDir, "b"), "vod", toneFreqs[3:], 1.5, 1.5)
	discPlaylist := buildDiscontinuityPlaylist(t, firstHalf, secondHalf)
	if err := os.WriteFile(filepath.Join(discDir, "vod.m3u8"), discPlaylist, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(discDir, "master-demuxed.m3u8"), []byte(`#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Main",DEFAULT=YES,AUTOSELECT=YES,URI="vod.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000000,CODECS="avc1.4d401f,mp4a.40.2",AUDIO="aud"
video.m3u8
`), 0o600); err != nil {
		t.Fatal(err)
	}

	type seekFixture struct {
		name       string
		dir        string
		streamName string
		playlist   []byte
		offsets    []time.Duration
	}
	fixtures := []seekFixture{
		{name: "continuous", dir: continuousDir, streamName: "vod.m3u8", playlist: continuousPlaylist, offsets: []time.Duration{1100 * time.Millisecond, 4250 * time.Millisecond}},
		{name: "continuous-muxed-master", dir: continuousDir, streamName: "master-muxed.m3u8", playlist: continuousPlaylist, offsets: []time.Duration{4250 * time.Millisecond}},
		{name: "continuous-muxed", dir: muxedDir, streamName: "vod.m3u8", playlist: muxedPlaylist, offsets: []time.Duration{1100 * time.Millisecond, 4250 * time.Millisecond}},
		{name: "discontinuity", dir: discDir, streamName: "vod.m3u8", playlist: discPlaylist, offsets: []time.Duration{4250 * time.Millisecond, 7250 * time.Millisecond}},
		{name: "discontinuity-demuxed-master", dir: discDir, streamName: "master-demuxed.m3u8", playlist: discPlaylist, offsets: []time.Duration{7250 * time.Millisecond}},
	}
	modes := []struct {
		name    string
		headers map[string]string
	}{
		{name: "direct"},
		{name: "same-origin-proxy", headers: map[string]string{"Authorization": "Bearer test-token"}},
	}

	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			srv := httptest.NewServer(http.FileServer(http.Dir(fixture.dir)))
			t.Cleanup(srv.Close)
			streamURL := srv.URL + "/" + fixture.streamName

			baseline := runPCMSession(t, LiveASRConfig{
				StreamURL: streamURL, IsFinite: true, PlaybackRate: 8, ChunkSeconds: 1,
				FFmpegPath: fx.ffmpegBin,
			}, 30*time.Second)
			if baseline.err != nil {
				t.Fatalf("baseline capture failed: %v", baseline.err)
			}
			if len(baseline.pcm) < 200_000 {
				t.Fatalf("baseline PCM = %d bytes, want >= 200000 for the 9s fixture", len(baseline.pcm))
			}

			for _, offset := range fixture.offsets {
				for _, mode := range modes {
					t.Run(fmt.Sprintf("%s/offset_%dms", mode.name, offset.Milliseconds()), func(t *testing.T) {
						res := runPCMSession(t, LiveASRConfig{
							StreamURL: streamURL, IsFinite: true, StartOffset: offset,
							PlaybackRate: 8, ChunkSeconds: 1, Headers: mode.headers,
							FFmpegPath: fx.ffmpegBin,
						}, 30*time.Second)
						if res.err != nil {
							t.Fatalf("seek capture failed: %v", res.err)
						}
						skip := hlsSeekSkipBytes(t, fixture.playlist, offset)
						assertExactSeekSuffix(t, baseline.pcm, res.pcm, skip)
						assertToneContinuity(t, baseline.pcm, res.pcm, offset, toneFreqs)
						if len(res.lines) == 0 {
							t.Fatal("seek capture emitted no captions")
						}
						if res.lines[0].MediaStart != offset {
							t.Fatalf("first caption MediaStart = %v, want %v", res.lines[0].MediaStart, offset)
						}
						if got := sumCaptionPCMBytes(t, res.lines); got != int64(len(res.pcm)) {
							t.Fatalf("caption PCM sum = %d, captured = %d", got, len(res.pcm))
						}
					})
				}
			}
		})
	}
}

func TestFFmpegSkipPlaylistIndexClassification(t *testing.T) {
	const line = "[in#0 @ 0x7f0] Segment 3 of playlist 2 failed too many times, skipping"
	idx, ok := ffmpegSkipPlaylistIndex(line)
	if !ok || idx != 2 {
		t.Fatalf("skip index = (%d, %t), want (2, true)", idx, ok)
	}
	if _, ok := ffmpegSkipPlaylistIndex("Segment 0 of playlist failed too many times, skipping"); ok {
		t.Fatal("malformed skip line parsed as a playlist index")
	}
	if !ffmpegSkipIsFatal(line, 2) {
		t.Fatal("skip on the mapped audio playlist must be fatal")
	}
	if ffmpegSkipIsFatal(line, 0) {
		t.Fatal("skip on a different playlist than the mapped audio one must be ignored")
	}
	if !ffmpegSkipIsFatal(line, -1) {
		t.Fatal("skip without a known audio playlist index must stay fatal")
	}
	if !ffmpegSkipIsFatal("unparseable", 0) {
		t.Fatal("unparseable skip line must stay fatal")
	}
}

func TestSelectSharedGroupHLSAudioRenditionURI(t *testing.T) {
	base, err := url.Parse("https://cdn.example.test/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	master := func(renditions, variants string) string {
		return "#EXTM3U\n#EXT-X-VERSION:4\n" + renditions + variants
	}
	const twoRenditions = `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="A",DEFAULT=YES,AUTOSELECT=YES,URI="a.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="B",DEFAULT=NO,AUTOSELECT=YES,URI="b.m3u8"
`
	const oneVariant = `#EXT-X-STREAM-INF:BANDWIDTH=2000000,AUDIO="aud",CODECS="avc1.4d401f,mp4a.40.2"
video.m3u8
`
	playlist := master(twoRenditions, oneVariant)
	for track, want := range []string{"https://cdn.example.test/a.m3u8", "https://cdn.example.test/b.m3u8"} {
		got, ok := selectSharedGroupHLSAudioRenditionURI(playlist, base, track)
		if !ok || got != want {
			t.Fatalf("track %d rendition = (%q, %t), want %q", track, got, ok, want)
		}
		if idx, ok := hlsMasterAudioPlaylistIndex(playlist, track); !ok || idx != track {
			t.Fatalf("track %d playlist index = (%d, %t), want %d", track, idx, ok, track)
		}
	}
	if _, ok := selectSharedGroupHLSAudioRenditionURI(playlist, base, 2); ok {
		t.Fatal("out-of-range track must not select a rendition")
	}
	if _, ok := hlsMasterAudioPlaylistIndex(playlist, 2); ok {
		t.Fatal("out-of-range track must not map a playlist index")
	}

	failOpen := map[string]string{
		"mixed groups": `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="g1",NAME="A",URI="a.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="g2",NAME="B",URI="b.m3u8"
` + oneVariant,
		"missing URI": `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="A",DEFAULT=YES
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="B",URI="b.m3u8"
` + oneVariant,
		"duplicate URI": `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="A",URI="a.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="B",URI="a.m3u8"
` + oneVariant,
		"variant without the group": twoRenditions + `#EXT-X-STREAM-INF:BANDWIDTH=2000000,CODECS="avc1.4d401f,mp4a.40.2"
video.m3u8
`,
		"session key": twoRenditions + `#EXT-X-SESSION-KEY:METHOD=AES-128,URI="key.bin"
` + oneVariant,
	}
	for name, body := range failOpen {
		t.Run(name, func(t *testing.T) {
			if uri, ok := selectSharedGroupHLSAudioRenditionURI(master("", "")+body, base, 0); ok {
				t.Fatalf("ambiguous master selected %q", uri)
			}
			if idx, ok := hlsMasterAudioPlaylistIndex(master("", "")+body, 0); ok {
				t.Fatalf("ambiguous master mapped playlist index %d", idx)
			}
		})
	}
}

// TestLiveASRSessionRunFiniteMasterVideo404KeepsAudio covers finding 2: a
// master whose selected external audio rendition is healthy but whose unmapped
// video rendition returns HTTP 404 must still deliver the complete audio of the
// requested track and return nil, direct and through the same-origin proxy.
func TestLiveASRSessionRunFiniteMasterVideo404KeepsAudio(t *testing.T) {
	fx := requireHLSFFmpegFixtures(t)
	toneFreqs := []float64{440, 880}

	audioDirs := make([]string, 2)
	audioPlaylists := make([][]byte, 2)
	for i, freq := range toneFreqs {
		audioDirs[i] = t.TempDir()
		audioPlaylists[i] = generateHLSVOD(t, fx.ffmpegBin, audioDirs[i], "vod", []float64{freq}, 9, 3)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="A440",DEFAULT=YES,AUTOSELECT=YES,URI="audio_440.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="A880",DEFAULT=NO,AUTOSELECT=YES,URI="audio_880.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=640x360,CODECS="avc1.4d401f,mp4a.40.2",AUDIO="aud"
video.m3u8
`)
		case "/audio_440.m3u8", "/audio_880.m3u8":
			i := 0
			if r.URL.Path == "/audio_880.m3u8" {
				i = 1
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, prefixHLSPlaylistURIs(audioPlaylists[i], "a"+strconv.Itoa(i)+"/"))
		case "/video.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:3\n#EXTINF:3.0,\nvideo/seg0.ts\n#EXT-X-ENDLIST\n")
		default:
			for i := range audioDirs {
				prefix := "/a" + strconv.Itoa(i) + "/"
				if strings.HasPrefix(r.URL.Path, prefix) {
					http.ServeFile(w, r, filepath.Join(audioDirs[i], strings.TrimPrefix(r.URL.Path, prefix)))
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	baselines := make([][]byte, 2)
	for i := range audioDirs {
		res := runPCMSession(t, LiveASRConfig{
			StreamURL: srv.URL + "/audio_" + strconv.Itoa(440+440*i) + ".m3u8",
			IsFinite:  true, PlaybackRate: 8, ChunkSeconds: 1, FFmpegPath: fx.ffmpegBin,
		}, 30*time.Second)
		if res.err != nil {
			t.Fatalf("baseline track %d failed: %v", i, res.err)
		}
		if len(res.pcm) < 150_000 {
			t.Fatalf("baseline track %d PCM = %d bytes, want >= 150000", i, len(res.pcm))
		}
		baselines[i] = res.pcm
	}

	modes := []struct {
		name    string
		headers map[string]string
	}{
		{name: "direct"},
		{name: "same-origin-proxy", headers: map[string]string{"Authorization": "Bearer test-token"}},
	}
	for track := range toneFreqs {
		for _, mode := range modes {
			t.Run(fmt.Sprintf("track_%d/%s", track, mode.name), func(t *testing.T) {
				var videoHits atomic.Int32
				counting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasPrefix(r.URL.Path, "/video/") {
						videoHits.Add(1)
						w.WriteHeader(http.StatusNotFound)
						return
					}
					srv.Config.Handler.ServeHTTP(w, r)
				}))
				t.Cleanup(counting.Close)

				res := runPCMSession(t, LiveASRConfig{
					StreamURL: counting.URL + "/master.m3u8", IsFinite: true,
					AudioTrackIndex: track, PlaybackRate: 8, ChunkSeconds: 1,
					Headers: mode.headers, FFmpegPath: fx.ffmpegBin,
				}, 30*time.Second)
				if res.err != nil {
					t.Fatalf("capture failed on a healthy audio rendition with a 404 video rendition: %v", res.err)
				}
				if !bytes.Equal(res.pcm, baselines[track]) {
					t.Fatalf("captured %d PCM bytes (baseline %d) differ from the healthy rendition", len(res.pcm), len(baselines[track]))
				}
				if got := dominantToneHz(t, res.pcm, 2.0, 1.0, toneFreqs); got != toneFreqs[track] {
					t.Fatalf("dominant tone = %.0f Hz, want %.0f Hz for track %d", got, toneFreqs[track], track)
				}
				if hits := videoHits.Load(); hits != 0 {
					t.Fatalf("video rendition fetched %d times; audio capture must never open it", hits)
				}
			})
		}
	}
}

// TestLiveASRSessionRunFiniteHLSRecoversTransient503 covers finding 3: one
// transient HTTP 503 on a middle segment that FFmpeg retries successfully must
// not turn a complete capture into a terminal error.
func TestLiveASRSessionRunFiniteHLSRecoversTransient503(t *testing.T) {
	fx := requireHLSFFmpegFixtures(t)
	dir := t.TempDir()
	playlist := generateHLSVOD(t, fx.ffmpegBin, dir, "vod", []float64{440}, 12.096, 2)
	if !strings.Contains(string(playlist), "vodseg3.ts\n") {
		t.Fatalf("fixture playlist lacks the middle segment vodseg3.ts: %s", playlist)
	}

	serveVOD := func(w http.ResponseWriter, r *http.Request) bool {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == "vod.m3u8" || strings.HasSuffix(name, ".ts") {
			if filepath.Base(name) != name {
				return false
			}
			http.ServeFile(w, r, filepath.Join(dir, name))
			return true
		}
		return false
	}
	baselineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !serveVOD(w, r) {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(baselineSrv.Close)
	baseline := runPCMSession(t, LiveASRConfig{
		StreamURL: baselineSrv.URL + "/vod.m3u8", IsFinite: true,
		PlaybackRate: 8, ChunkSeconds: 1, FFmpegPath: fx.ffmpegBin,
	}, 30*time.Second)
	if baseline.err != nil {
		t.Fatalf("baseline capture failed: %v", baseline.err)
	}
	if len(baseline.pcm) < 300_000 {
		t.Fatalf("baseline PCM = %d bytes, want >= 300000 for a 12s fixture", len(baseline.pcm))
	}

	modes := []struct {
		name    string
		headers map[string]string
	}{
		{name: "direct"},
		{name: "same-origin-proxy", headers: map[string]string{"Authorization": "Bearer test-token"}},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			var seg3Hits atomic.Int32
			flakySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/vodseg3.ts" && seg3Hits.Add(1) == 1 {
					// A real CDN edge closes the connection on a 503. FFmpeg's
					// HTTP reconnect cannot retry it, so only the HLS demuxer's
					// segment retry recovers the segment.
					w.Header().Set("Connection", "close")
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if !serveVOD(w, r) {
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(flakySrv.Close)

			res := runPCMSession(t, LiveASRConfig{
				StreamURL: flakySrv.URL + "/vod.m3u8", IsFinite: true,
				PlaybackRate: 8, ChunkSeconds: 1, Headers: mode.headers,
				FFmpegPath: fx.ffmpegBin,
			}, 30*time.Second)
			if res.err != nil {
				t.Fatalf("recovered HTTP 503 turned into a terminal error: %v", res.err)
			}
			if hits := seg3Hits.Load(); hits < 2 {
				t.Fatalf("seg3 hits = %d, want >= 2 (503 then a successful retry)", hits)
			}
			if !bytes.Equal(res.pcm, baseline.pcm) {
				t.Fatalf("captured %d PCM bytes, want the complete %d-byte baseline after the recovered 503", len(res.pcm), len(baseline.pcm))
			}
		})
	}
}

// TestLiveASRSessionRunNonHLSSeekExactness pins FFmpeg 9.1's -ss behavior for
// finite non-HLS files (WAV/MP4/TS/MKV): the accurate seek pair must keep the
// decoded length exact and replay no audio. These inputs never take the HLS
// segment-seek path, so this protects the residual seek behavior.
func TestLiveASRSessionRunNonHLSSeekExactness(t *testing.T) {
	fx := requireHLSFFmpegFixtures(t)
	toneFreqs := []float64{300, 500, 700, 900, 1100, 1300}
	dir := t.TempDir()

	generate := func(name string, extra ...string) string {
		t.Helper()
		args := []string{"-hide_banner", "-v", "error", "-y"}
		for _, freq := range toneFreqs {
			args = append(args, "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%g:sample_rate=16000:duration=1.5", freq))
		}
		var graph strings.Builder
		for i := range toneFreqs {
			fmt.Fprintf(&graph, "[%d:a]", i)
		}
		fmt.Fprintf(&graph, "concat=n=%d:v=0:a=1[a]", len(toneFreqs))
		path := filepath.Join(dir, name)
		args = append(args, "-filter_complex", graph.String(), "-map", "[a]")
		args = append(args, extra...)
		args = append(args, path)
		cmd := exec.CommandContext(t.Context(), fx.ffmpegBin, args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generate %s: %v: %s", name, err, string(out))
		}
		return path
	}

	files := map[string]string{
		"wav": generate("tones.wav"),
		"mp4": generate("tones.mp4", "-c:a", "aac"),
		"ts":  generate("tones.ts", "-c:a", "aac", "-f", "mpegts"),
		"mkv": generate("tones.mkv", "-c:a", "aac"),
	}
	const offset = 4250 * time.Millisecond
	for name, path := range files {
		t.Run(name, func(t *testing.T) {
			baseline := runPCMSession(t, LiveASRConfig{
				StreamURL: path, PlaybackRate: 8, ChunkSeconds: 1, FFmpegPath: fx.ffmpegBin,
			}, 30*time.Second)
			if baseline.err != nil {
				t.Fatalf("baseline capture failed: %v", baseline.err)
			}
			if len(baseline.pcm) < 250_000 {
				t.Fatalf("baseline PCM = %d bytes, want >= 250000 for a 9s file", len(baseline.pcm))
			}
			res := runPCMSession(t, LiveASRConfig{
				StreamURL: path, StartOffset: offset, PlaybackRate: 8, ChunkSeconds: 1,
				FFmpegPath: fx.ffmpegBin,
			}, 30*time.Second)
			if res.err != nil {
				t.Fatalf("seek capture failed: %v", res.err)
			}
			skip := int64(math.Round(offset.Seconds()*16000)) * 2
			assertExactSeekSuffix(t, baseline.pcm, res.pcm, skip)
			assertToneContinuity(t, baseline.pcm, res.pcm, offset, toneFreqs)
		})
	}
}

// TestParseASRHLSMediaPlaylistScopesSegmentTags covers the rotated
// #EXT-X-KEY/#EXT-X-MAP finding at the parser: every segment-scoped tag that
// follows the first segment entry must stay attached to the next #EXTINF
// entry, never leak into the playlist header.
func TestParseASRHLSMediaPlaylistScopesSegmentTags(t *testing.T) {
	body := `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:0
#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"
#EXTINF:2.0,
seg0.ts
#EXT-X-DISCONTINUITY
#EXT-X-KEY:METHOD=AES-128,URI="key1.bin"
#EXT-X-PROGRAM-DATE-TIME:2026-01-01T00:00:02.000Z
#EXT-X-BYTERANGE:1000@2000
#EXTINF:2.0,
seg1.ts
#EXT-X-MAP:URI="init1.mp4"
#EXT-X-GAP
#EXTINF:2.0,
seg2.ts
#EXT-X-ENDLIST
`
	pl, ok := parseASRHLSMediaPlaylist(body)
	if !ok {
		t.Fatalf("playlist did not parse:\n%s", body)
	}
	wantHeader := []string{"#EXT-X-VERSION:4", "#EXT-X-TARGETDURATION:2", "#EXT-X-MEDIA-SEQUENCE:0"}
	if !slices.Equal(pl.header, wantHeader) {
		t.Fatalf("header = %q, want %q", pl.header, wantHeader)
	}
	wantTags := [][]string{
		{`#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"`, "#EXTINF:2.0,"},
		{
			"#EXT-X-DISCONTINUITY",
			`#EXT-X-KEY:METHOD=AES-128,URI="key1.bin"`,
			"#EXT-X-PROGRAM-DATE-TIME:2026-01-01T00:00:02.000Z",
			"#EXT-X-BYTERANGE:1000@2000",
			"#EXTINF:2.0,",
		},
		{`#EXT-X-MAP:URI="init1.mp4"`, "#EXT-X-GAP", "#EXTINF:2.0,"},
	}
	if len(pl.segments) != len(wantTags) {
		t.Fatalf("segments = %d, want %d", len(pl.segments), len(wantTags))
	}
	for i, want := range wantTags {
		if got := pl.segments[i].tags; !slices.Equal(got, want) {
			t.Fatalf("segment %d tags = %q, want %q", i, got, want)
		}
		if wantURI := "seg" + strconv.Itoa(i) + ".ts"; pl.segments[i].uri != wantURI {
			t.Fatalf("segment %d uri = %q, want %q", i, pl.segments[i].uri, wantURI)
		}
	}
	for _, forbidden := range []string{
		"#EXT-X-KEY:", "#EXT-X-MAP:", "#EXT-X-DISCONTINUITY", "#EXT-X-PROGRAM-DATE-TIME:",
		"#EXT-X-BYTERANGE:", "#EXT-X-GAP",
	} {
		for _, line := range pl.header {
			if strings.HasPrefix(line, forbidden) {
				t.Fatalf("segment-scoped tag %q leaked into header %q", line, pl.header)
			}
		}
	}
}

// TestParseASRHLSMediaPlaylistDropsTrailingSegmentTags covers tags left after
// the final URI: they describe no segment and must not reach the header.
func TestParseASRHLSMediaPlaylistDropsTrailingSegmentTags(t *testing.T) {
	body := `#EXTM3U
#EXT-X-VERSION:3
#EXTINF:2.0,
seg0.ts
#EXT-X-KEY:METHOD=AES-128,URI="stale.bin"
#EXT-X-ENDLIST
`
	pl, ok := parseASRHLSMediaPlaylist(body)
	if !ok {
		t.Fatalf("playlist did not parse:\n%s", body)
	}
	if want := []string{"#EXT-X-VERSION:3"}; !slices.Equal(pl.header, want) {
		t.Fatalf("header = %q, want %q", pl.header, want)
	}
	if len(pl.segments) != 1 {
		t.Fatalf("segments = %d, want 1", len(pl.segments))
	}
	for _, tag := range pl.segments[0].tags {
		if strings.Contains(tag, "stale.bin") {
			t.Fatalf("trailing key tag leaked into segment tags %q", pl.segments[0].tags)
		}
	}
}

// TestBuildASRHLSSegmentSeekPlanScopesRotationState covers the seek plan built
// from rotating keys and init sections: the kept segments must start with the
// state that applied before the first kept segment, and must not replay a
// superseded key or init section the first kept segment redeclares.
func TestBuildASRHLSSegmentSeekPlanScopesRotationState(t *testing.T) {
	body := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:7
#EXT-X-DISCONTINUITY-SEQUENCE:3
#EXT-X-MAP:URI="init0.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"
#EXTINF:2.0,
seg0.ts
#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"
#EXTINF:2.0,
seg1.ts
#EXT-X-DISCONTINUITY
#EXT-X-KEY:METHOD=AES-128,URI="key1.bin"
#EXT-X-MAP:URI="init1.mp4"
#EXTINF:2.0,
seg2.ts
#EXT-X-ENDLIST
`
	pl, ok := parseASRHLSMediaPlaylist(body)
	if !ok {
		t.Fatalf("playlist did not parse:\n%s", body)
	}
	resolve := func(raw string) (string, bool) { return "https://cdn.example.test/" + raw, true }

	plan, ok := buildASRHLSSegmentSeekPlan(pl, 2500*time.Millisecond, resolve)
	if !ok {
		t.Fatal("seek plan for the last pre-rotation segment was rejected")
	}
	want := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:8
#EXT-X-DISCONTINUITY-SEQUENCE:3
#EXT-X-MAP:URI="https://cdn.example.test/init0.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key0.bin"
#EXTINF:2.0,
https://cdn.example.test/seg1.ts
#EXT-X-DISCONTINUITY
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key1.bin"
#EXT-X-MAP:URI="https://cdn.example.test/init1.mp4"
#EXTINF:2.0,
https://cdn.example.test/seg2.ts
#EXT-X-ENDLIST
`
	if plan.playlist != want {
		t.Fatalf("seek playlist:\n%s\nwant:\n%s", plan.playlist, want)
	}
	if wantSkip := int64(500 * 16 * 2); plan.skipBytes != wantSkip {
		t.Fatalf("skipBytes = %d, want %d", plan.skipBytes, wantSkip)
	}

	plan, ok = buildASRHLSSegmentSeekPlan(pl, 4500*time.Millisecond, resolve)
	if !ok {
		t.Fatal("seek plan for the first post-rotation segment was rejected")
	}
	if !strings.Contains(plan.playlist, "#EXT-X-MEDIA-SEQUENCE:9\n") {
		t.Fatalf("post-rotation plan lacks media sequence 9:\n%s", plan.playlist)
	}
	for _, superseded := range []string{"key0.bin", "init0.mp4"} {
		if strings.Contains(plan.playlist, superseded) {
			t.Fatalf("post-rotation plan replays superseded %s:\n%s", superseded, plan.playlist)
		}
	}
	if !strings.Contains(plan.playlist, `#EXT-X-MAP:URI="https://cdn.example.test/init1.mp4"`) ||
		!strings.Contains(plan.playlist, `#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key1.bin"`) {
		t.Fatalf("post-rotation plan lost the first segment's own key/init:\n%s", plan.playlist)
	}
}

// TestBuildASRHLSSegmentSeekPlanAdvancesDiscontinuitySequence covers the
// discontinuity sequence number carried by a truncated playlist: every
// #EXT-X-DISCONTINUITY dropped ahead of the first kept segment must advance it.
func TestBuildASRHLSSegmentSeekPlanAdvancesDiscontinuitySequence(t *testing.T) {
	body := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:2
#EXT-X-DISCONTINUITY-SEQUENCE:3
#EXTINF:2.0,
seg0.ts
#EXT-X-DISCONTINUITY
#EXTINF:2.0,
seg1.ts
#EXTINF:2.0,
seg2.ts
#EXT-X-ENDLIST
`
	pl, ok := parseASRHLSMediaPlaylist(body)
	if !ok {
		t.Fatalf("playlist did not parse:\n%s", body)
	}
	resolve := func(raw string) (string, bool) { return raw, true }
	plan, ok := buildASRHLSSegmentSeekPlan(pl, 4500*time.Millisecond, resolve)
	if !ok {
		t.Fatal("seek plan was rejected")
	}
	if !strings.Contains(plan.playlist, "#EXT-X-DISCONTINUITY-SEQUENCE:4\n") {
		t.Fatalf("plan lacks the advanced discontinuity sequence:\n%s", plan.playlist)
	}
}

// TestBuildASRHLSSegmentSeekPlanKeyFormats covers per-KEYFORMAT key state and
// #EXT-X-KEY:METHOD=NONE clearing when the rotation happens ahead of the first
// kept segment.
func TestBuildASRHLSSegmentSeekPlanKeyFormats(t *testing.T) {
	const prefix = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:2
#EXTINF:2.0,
seg0.ts
`
	const suffix = `#EXTINF:2.0,
seg2.ts
#EXT-X-ENDLIST
`
	cases := []struct {
		name        string
		rotation    string
		wantPresent []string
		wantAbsent  []string
	}{
		{
			name: "two-key-formats",
			rotation: `#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://key0",KEYFORMAT="com.apple.streamingkeydelivery"
`,
			wantPresent: []string{"key0.bin", `skd://key0",KEYFORMAT="com.apple.streamingkeydelivery`},
		},
		{
			name: "method-none-clears",
			rotation: `#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"
#EXT-X-KEY:METHOD=NONE
`,
			wantAbsent: []string{"key0.bin"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := prefix + tc.rotation + "#EXTINF:2.0,\nseg1.ts\n" + suffix
			pl, ok := parseASRHLSMediaPlaylist(body)
			if !ok {
				t.Fatalf("playlist did not parse:\n%s", body)
			}
			resolve := func(raw string) (string, bool) { return raw, true }
			plan, ok := buildASRHLSSegmentSeekPlan(pl, 4500*time.Millisecond, resolve)
			if !ok {
				t.Fatal("seek plan was rejected")
			}
			for _, want := range tc.wantPresent {
				if !strings.Contains(plan.playlist, want) {
					t.Fatalf("plan lacks %q:\n%s", want, plan.playlist)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(plan.playlist, absent) {
					t.Fatalf("plan still contains %q:\n%s", absent, plan.playlist)
				}
			}
		})
	}
}

// TestBuildASRHLSSegmentSeekPlanPinsImplicitByteRanges covers @-less
// #EXT-X-BYTERANGE offsets: the sub-range starts where the previous sub-range
// of the same URI ended, which may be a segment the truncation drops.
func TestBuildASRHLSSegmentSeekPlanPinsImplicitByteRanges(t *testing.T) {
	body := `#EXTM3U
#EXT-X-VERSION:4
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:0
#EXT-X-BYTERANGE:10000@0
#EXTINF:2.0,
media.ts
#EXT-X-BYTERANGE:12000
#EXTINF:2.0,
media.ts
#EXT-X-BYTERANGE:8000
#EXTINF:2.0,
media.ts
#EXT-X-ENDLIST
`
	pl, ok := parseASRHLSMediaPlaylist(body)
	if !ok {
		t.Fatalf("playlist did not parse:\n%s", body)
	}
	resolve := func(raw string) (string, bool) { return raw, true }
	plan, ok := buildASRHLSSegmentSeekPlan(pl, 2500*time.Millisecond, resolve)
	if !ok {
		t.Fatal("seek plan was rejected")
	}
	for _, want := range []string{"#EXT-X-BYTERANGE:12000@10000\n", "#EXT-X-BYTERANGE:8000@22000\n"} {
		if !strings.Contains(plan.playlist, want) {
			t.Fatalf("plan lacks resolved byte range %q:\n%s", want, plan.playlist)
		}
	}
	for _, stale := range []string{"#EXT-X-BYTERANGE:10000@0\n", "#EXT-X-BYTERANGE:12000\n"} {
		if strings.Contains(plan.playlist, stale) {
			t.Fatalf("plan kept stale byte range %q:\n%s", stale, plan.playlist)
		}
	}

	malformed := strings.Replace(body, "#EXT-X-BYTERANGE:12000", "#EXT-X-BYTERANGE:oops", 1)
	badPl, ok := parseASRHLSMediaPlaylist(malformed)
	if !ok {
		t.Fatalf("malformed-byte-range playlist did not parse:\n%s", malformed)
	}
	if _, ok := buildASRHLSSegmentSeekPlan(badPl, 2500*time.Millisecond, resolve); ok {
		t.Fatal("malformed byte range produced a seek plan")
	}
}

// encryptHLSVODSegmentsAES128 rewrites an unencrypted HLS VOD fixture into
// AES-128 encrypted segments. Segments before segsBeforeRotation use key0 and
// the rest key1; the playlist declares each key just before its first segment.
// Every segment is encrypted with the IV of its media sequence number, the
// RFC 8216 default when #EXT-X-KEY omits an IV attribute. includeMediaSequence
// controls whether the source playlist carries #EXT-X-MEDIA-SEQUENCE:0.
func encryptHLSVODSegmentsAES128(t *testing.T, dir string, playlist []byte, includeMediaSequence bool, segsBeforeRotation int) []byte {
	t.Helper()
	key0 := make([]byte, 16)
	key1 := make([]byte, 16)
	for i := range key0 {
		key0[i] = byte(i + 1)
		key1[i] = byte(0x80 + i)
	}
	keys := [][]byte{key0, key1}
	keyNames := []string{"key0.bin", "key1.bin"}
	for i, key := range keys {
		if err := os.WriteFile(filepath.Join(dir, keyNames[i]), key, 0o600); err != nil {
			t.Fatalf("write %s: %v", keyNames[i], err)
		}
	}
	entries := hlsSegmentEntryLines(t, playlist, "")
	if len(entries)%2 != 0 {
		t.Fatalf("segment entries are not #EXTINF/URI pairs: %q", entries)
	}
	segments := len(entries) / 2
	if segments <= segsBeforeRotation {
		t.Fatalf("playlist has %d segments, need more than %d to rotate the key", segments, segsBeforeRotation)
	}
	for i := 0; i < segments; i++ {
		key := keys[0]
		if i >= segsBeforeRotation {
			key = keys[1]
		}
		encryptHLSVODSegmentAES128(t, filepath.Join(dir, entries[2*i+1]), key, int64(i))
	}
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n")
	if includeMediaSequence {
		b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	}
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	for i := 0; i < segments; i++ {
		switch i {
		case 0:
			fmt.Fprintf(&b, "#EXT-X-KEY:METHOD=AES-128,URI=%q\n", keyNames[0])
		case segsBeforeRotation:
			fmt.Fprintf(&b, "#EXT-X-KEY:METHOD=AES-128,URI=%q\n", keyNames[1])
		}
		b.WriteString(entries[2*i])
		b.WriteByte('\n')
		b.WriteString(entries[2*i+1])
		b.WriteByte('\n')
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return []byte(b.String())
}

// encryptHLSVODSegmentAES128 encrypts one MPEG-TS segment in place with
// AES-128-CBC and PKCS7 padding, deriving the HLS default IV from the
// segment's media sequence number.
func encryptHLSVODSegmentAES128(t *testing.T, path string, key []byte, sequence int64) {
	t.Helper()
	plain, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read segment %s: %v", path, err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes cipher: %v", err)
	}
	padding := aes.BlockSize - len(plain)%aes.BlockSize
	padded := make([]byte, len(plain)+padding)
	copy(padded, plain)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(padding)
	}
	var iv [aes.BlockSize]byte
	binary.BigEndian.PutUint64(iv[8:], uint64(sequence))
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(encrypted, padded)
	if err := os.WriteFile(path, encrypted, 0o600); err != nil {
		t.Fatalf("write encrypted segment %s: %v", path, err)
	}
}

// hlsSeekOffsetInsideSegment returns the midpoint of the segment at index so a
// seek plan starts exactly at that segment.
func hlsSeekOffsetInsideSegment(t *testing.T, playlist []byte, index int) time.Duration {
	t.Helper()
	pl, ok := parseASRHLSMediaPlaylist(string(playlist))
	if !ok {
		t.Fatalf("test playlist does not parse:\n%s", playlist)
	}
	if index < 0 || index >= len(pl.segments) {
		t.Fatalf("segment index %d outside playlist of %d segments", index, len(pl.segments))
	}
	var start time.Duration
	for i := 0; i < index; i++ {
		start += pl.segments[i].duration
	}
	return start + pl.segments[index].duration/2
}

// TestLiveASRSessionRunFiniteHLSRotatingAES128KeysSeek covers the rotated
// #EXT-X-KEY finding end to end: a seek before the key rotation must decrypt
// the kept segments with key0 and a seek after it with key1, matching the
// uninterrupted baseline byte for byte. Both the explicit and the omitted
// #EXT-X-MEDIA-SEQUENCE forms run direct and through the same-origin proxy,
// because an omitted tag defaults the AES-128 IVs to the segment's media
// sequence number.
func TestLiveASRSessionRunFiniteHLSRotatingAES128KeysSeek(t *testing.T) {
	fx := requireHLSFFmpegFixtures(t)
	toneFreqs := []float64{300, 500, 700, 900}
	modes := []struct {
		name    string
		headers map[string]string
	}{
		{name: "direct"},
		{name: "same-origin-proxy", headers: map[string]string{"Authorization": "Bearer test-token"}},
	}
	variants := []struct {
		name                 string
		includeMediaSequence bool
	}{
		{name: "explicit-media-sequence", includeMediaSequence: true},
		{name: "default-media-sequence", includeMediaSequence: false},
	}
	for _, variant := range variants {
		t.Run(variant.name, func(t *testing.T) {
			dir := t.TempDir()
			plain := generateHLSVOD(t, fx.ffmpegBin, dir, "vod", toneFreqs, 1.5, 1.5)
			const rotatedAt = 2
			encrypted := encryptHLSVODSegmentsAES128(t, dir, plain, variant.includeMediaSequence, rotatedAt)
			if err := os.WriteFile(filepath.Join(dir, "vod.m3u8"), encrypted, 0o600); err != nil {
				t.Fatalf("write encrypted playlist: %v", err)
			}
			srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
			t.Cleanup(srv.Close)
			streamURL := srv.URL + "/vod.m3u8"

			baseline := runPCMSession(t, LiveASRConfig{
				StreamURL: streamURL, IsFinite: true, PlaybackRate: 8, ChunkSeconds: 1,
				FFmpegPath: fx.ffmpegBin,
			}, 30*time.Second)
			if baseline.err != nil {
				t.Fatalf("baseline capture failed: %v", baseline.err)
			}
			if len(baseline.pcm) < 150_000 {
				t.Fatalf("baseline PCM = %d bytes, want >= 150000 for the 6s fixture", len(baseline.pcm))
			}

			seeks := []struct {
				name   string
				offset time.Duration
			}{
				{name: "before-key-rotation", offset: hlsSeekOffsetInsideSegment(t, encrypted, rotatedAt-1)},
				{name: "after-key-rotation", offset: hlsSeekOffsetInsideSegment(t, encrypted, rotatedAt)},
			}
			for _, seek := range seeks {
				for _, mode := range modes {
					t.Run(seek.name+"/"+mode.name, func(t *testing.T) {
						res := runPCMSession(t, LiveASRConfig{
							StreamURL: streamURL, IsFinite: true, StartOffset: seek.offset,
							PlaybackRate: 8, ChunkSeconds: 1, Headers: mode.headers,
							FFmpegPath: fx.ffmpegBin,
						}, 30*time.Second)
						if res.err != nil {
							t.Fatalf("seek capture failed: %v", res.err)
						}
						skip := hlsSeekSkipBytes(t, encrypted, seek.offset)
						assertExactSeekSuffix(t, baseline.pcm, res.pcm, skip)
						assertToneContinuity(t, baseline.pcm, res.pcm, seek.offset, toneFreqs)
					})
				}
			}
		})
	}
}

// TestBuildASRHLSSegmentSeekPlanDefaultsMediaSequence covers the RFC 8216
// default of an omitted #EXT-X-MEDIA-SEQUENCE: the derived playlist must still
// carry the media sequence number of its first segment, because AES-128
// default IVs derive from it.
func TestBuildASRHLSSegmentSeekPlanDefaultsMediaSequence(t *testing.T) {
	body := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:2
#EXTINF:2.0,
seg0.ts
#EXTINF:2.0,
seg1.ts
#EXTINF:2.0,
seg2.ts
#EXT-X-ENDLIST
`
	pl, ok := parseASRHLSMediaPlaylist(body)
	if !ok {
		t.Fatalf("playlist did not parse:\n%s", body)
	}
	resolve := func(raw string) (string, bool) { return raw, true }
	plan, ok := buildASRHLSSegmentSeekPlan(pl, 2500*time.Millisecond, resolve)
	if !ok {
		t.Fatal("seek plan was rejected")
	}
	if !strings.Contains(plan.playlist, "#EXT-X-MEDIA-SEQUENCE:1\n") {
		t.Fatalf("plan of a playlist without #EXT-X-MEDIA-SEQUENCE lacks sequence 1:\n%s", plan.playlist)
	}
}

// TestBuildASRHLSSegmentSeekPlanEncryptedMapKeyState covers RFC 8216 section
// 4.3.2.4: an init section is encrypted only by the EXT-X-KEY active when its
// #EXT-X-MAP tag appeared. The carried map state must be replayed exactly, so a
// map declared while no key was active is emitted before any EXT-X-KEY, while
// media keys that only took effect after the map stay after it.
func TestBuildASRHLSSegmentSeekPlanEncryptedMapKeyState(t *testing.T) {
	const head = `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:0
`
	resolve := func(raw string) (string, bool) { return "https://cdn.example.test/" + raw, true }
	plan := func(body string, offset time.Duration) string {
		t.Helper()
		pl, ok := parseASRHLSMediaPlaylist(head + body + "#EXT-X-ENDLIST\n")
		if !ok {
			t.Fatalf("playlist did not parse:\n%s", head+body)
		}
		p, ok := buildASRHLSSegmentSeekPlan(pl, offset, resolve)
		if !ok {
			t.Fatalf("seek plan was rejected:\n%s", head+body)
		}
		return p.playlist
	}

	t.Run("unencrypted map before media key", func(t *testing.T) {
		// init.mp4 appears before the key: FFmpeg must see the map first and
		// treat the init section as clear, or it rejects the whole input.
		got := plan(`#EXT-X-MAP:URI="init0.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"
#EXTINF:2.0,
seg0.m4s
#EXTINF:2.0,
seg1.m4s
`, 2500*time.Millisecond)
		want := `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:1
#EXT-X-MAP:URI="https://cdn.example.test/init0.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key0.bin"
#EXTINF:2.0,
https://cdn.example.test/seg1.m4s
#EXT-X-ENDLIST
`
		if got != want {
			t.Fatalf("seek playlist:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("map key then rotated media key", func(t *testing.T) {
		got := plan(`#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"
#EXT-X-MAP:URI="init0.mp4"
#EXTINF:2.0,
seg0.m4s
#EXT-X-KEY:METHOD=AES-128,URI="key1.bin"
#EXTINF:2.0,
seg1.m4s
#EXTINF:2.0,
seg2.m4s
`, 4500*time.Millisecond)
		want := `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:2
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key0.bin"
#EXT-X-MAP:URI="https://cdn.example.test/init0.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key1.bin"
#EXTINF:2.0,
https://cdn.example.test/seg2.m4s
#EXT-X-ENDLIST
`
		if got != want {
			t.Fatalf("seek playlist:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("map key cleared before first kept segment", func(t *testing.T) {
		got := plan(`#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"
#EXT-X-MAP:URI="init0.mp4"
#EXTINF:2.0,
seg0.m4s
#EXT-X-KEY:METHOD=NONE
#EXTINF:2.0,
seg1.m4s
#EXTINF:2.0,
seg2.m4s
`, 4500*time.Millisecond)
		want := `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:2
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key0.bin"
#EXT-X-MAP:URI="https://cdn.example.test/init0.mp4"
#EXT-X-KEY:METHOD=NONE
#EXTINF:2.0,
https://cdn.example.test/seg2.m4s
#EXT-X-ENDLIST
`
		if got != want {
			t.Fatalf("seek playlist:\n%s\nwant:\n%s", got, want)
		}
	})
}

// generateFMP4HLSVOD encodes the tone sequence as a fragmented-MP4 HLS VOD so
// the playlist carries a shared #EXT-X-MAP init section and .m4s media
// segments, which is the layout an encrypted fMP4 stream seeks through.
func generateFMP4HLSVOD(t *testing.T, ffmpegBin, dir, prefix string, freqs []float64, toneSeconds, hlsTime float64) []byte {
	t.Helper()
	args := []string{"-hide_banner", "-v", "error", "-y"}
	for _, f := range freqs {
		args = append(args, "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%g:sample_rate=16000:duration=%g", f, toneSeconds))
	}
	var graph strings.Builder
	for i := range freqs {
		fmt.Fprintf(&graph, "[%d:a]", i)
	}
	fmt.Fprintf(&graph, "concat=n=%d:v=0:a=1[a]", len(freqs))
	args = append(args,
		"-filter_complex", graph.String(), "-map", "[a]",
		"-c:a", "aac", "-f", "hls", "-hls_time", strconv.FormatFloat(hlsTime, 'f', -1, 64),
		"-hls_playlist_type", "vod",
		"-hls_segment_type", "fmp4",
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(dir, prefix+"seg%d.m4s"),
		filepath.Join(dir, prefix+".m3u8"),
	)
	cmd := exec.CommandContext(t.Context(), ffmpegBin, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate %s fMP4 HLS VOD fixture: %v: %s", prefix, err, out)
	}
	playlist, err := os.ReadFile(filepath.Join(dir, prefix+".m3u8"))
	if err != nil {
		t.Fatalf("read %s.m3u8: %v", prefix, err)
	}
	return playlist
}

// encryptHLSFMP4VODSegmentsAES128 converts an unencrypted fMP4 HLS fixture:
// every media segment is encrypted with AES-128 and the segment's media
// sequence number as IV, while init.mp4 stays unencrypted. The rewritten
// playlist keeps #EXT-X-MAP before the first #EXT-X-KEY, the order in which
// the init section must be read without a key.
func encryptHLSFMP4VODSegmentsAES128(t *testing.T, dir string, playlist []byte, key []byte) []byte {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "key0.bin"), key, 0o600); err != nil {
		t.Fatalf("write key0.bin: %v", err)
	}
	var b strings.Builder
	segments := int64(0)
	insertedKey := false
	hasMap := false
	for _, raw := range strings.Split(strings.ReplaceAll(string(playlist), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case line == "":
		case !strings.HasPrefix(line, "#"):
			encryptHLSVODSegmentAES128(t, filepath.Join(dir, line), key, segments)
			segments++
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			hasMap = true
		case strings.HasPrefix(line, "#EXTINF:") && !insertedKey:
			// Insert the media key after the map so the init section is
			// declared with no key active.
			b.WriteString(`#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"`)
			b.WriteByte('\n')
			insertedKey = true
		}
		if line != "" {
			b.WriteString(raw)
			b.WriteByte('\n')
		}
	}
	if !hasMap || !insertedKey || segments == 0 {
		t.Fatalf("fMP4 fixture lacks map=%t key=%t segments=%d", hasMap, insertedKey, segments)
	}
	return []byte(b.String())
}

// TestLiveASRSessionRunFiniteHLSEncryptedFMP4Seek covers the encrypted fMP4
// seek end to end: init.mp4 is declared before #EXT-X-KEY and stays
// unencrypted, so both the direct and proxied seek playlist must emit
// #EXT-X-MAP before the media key or FFmpeg rejects the input and captures no
// PCM at all. The captured audio must match the uninterrupted baseline.
func TestLiveASRSessionRunFiniteHLSEncryptedFMP4Seek(t *testing.T) {
	fx := requireHLSFFmpegFixtures(t)
	toneFreqs := []float64{300, 500, 700, 900}
	dir := t.TempDir()
	plain := generateFMP4HLSVOD(t, fx.ffmpegBin, dir, "vod", toneFreqs, 1.5, 1.5)
	key := make([]byte, 16)
	for i := range key {
		key[i] = byte(i + 1)
	}
	encrypted := encryptHLSFMP4VODSegmentsAES128(t, dir, plain, key)
	if err := os.WriteFile(filepath.Join(dir, "vod.m3u8"), encrypted, 0o600); err != nil {
		t.Fatalf("write encrypted playlist: %v", err)
	}
	mapIdx := strings.Index(string(encrypted), "#EXT-X-MAP:")
	keyIdx := strings.Index(string(encrypted), "#EXT-X-KEY:")
	if mapIdx < 0 || keyIdx < 0 || keyIdx < mapIdx {
		t.Fatalf("fixture must declare #EXT-X-MAP before #EXT-X-KEY:\n%s", encrypted)
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(srv.Close)
	streamURL := srv.URL + "/vod.m3u8"

	baseline := runPCMSession(t, LiveASRConfig{
		StreamURL: streamURL, IsFinite: true, PlaybackRate: 8, ChunkSeconds: 1,
		FFmpegPath: fx.ffmpegBin,
	}, 30*time.Second)
	if baseline.err != nil {
		t.Fatalf("baseline capture failed: %v", baseline.err)
	}
	if len(baseline.pcm) < 150_000 {
		t.Fatalf("baseline PCM = %d bytes, want >= 150000 for the 6s fixture", len(baseline.pcm))
	}

	offset := 2100 * time.Millisecond
	pl, ok := parseASRHLSMediaPlaylist(string(encrypted))
	if !ok {
		t.Fatalf("encrypted fMP4 playlist did not parse:\n%s", encrypted)
	}
	plan, ok := buildASRHLSSegmentSeekPlan(pl, offset, func(raw string) (string, bool) {
		return srv.URL + "/" + raw, true
	})
	if !ok {
		t.Fatal("encrypted fMP4 seek plan was rejected")
	}
	if mapIdx, keyIdx := strings.Index(plan.playlist, "#EXT-X-MAP:"), strings.Index(plan.playlist, "#EXT-X-KEY:"); mapIdx < 0 || keyIdx < 0 || keyIdx < mapIdx {
		t.Fatalf("seek plan must emit #EXT-X-MAP before any media #EXT-X-KEY:\n%s", plan.playlist)
	}

	modes := []struct {
		name    string
		headers map[string]string
	}{
		{name: "direct"},
		{name: "same-origin-proxy", headers: map[string]string{"Authorization": "Bearer test-token"}},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			res := runPCMSession(t, LiveASRConfig{
				StreamURL: streamURL, IsFinite: true, StartOffset: offset,
				PlaybackRate: 8, ChunkSeconds: 1, Headers: mode.headers,
				FFmpegPath: fx.ffmpegBin,
			}, 30*time.Second)
			if res.err != nil {
				t.Fatalf("seek capture failed: %v", res.err)
			}
			skip := hlsSeekSkipBytes(t, encrypted, offset)
			assertExactSeekSuffix(t, baseline.pcm, res.pcm, skip)
			assertToneContinuity(t, baseline.pcm, res.pcm, offset, toneFreqs)
			if len(res.lines) == 0 {
				t.Fatal("seek capture emitted no captions")
			}
			if res.lines[0].MediaStart != offset {
				t.Fatalf("first caption MediaStart = %v, want %v", res.lines[0].MediaStart, offset)
			}
		})
	}
}

// TestParseASRHLSMediaPlaylistKeepsPlaylistTagsAfterSegmentTags covers RFC
// 8216 section 4.3.3.2: playlist-level tags that follow a segment-scoped tag
// but precede the first segment apply to the whole playlist and belong in the
// header, not in the next segment's pending tags. Tags after the first segment
// stay scoped to the segment that follows them.
func TestParseASRHLSMediaPlaylistKeepsPlaylistTagsAfterSegmentTags(t *testing.T) {
	body := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:2
#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"
#EXT-X-MEDIA-SEQUENCE:17
#EXT-X-DISCONTINUITY-SEQUENCE:4
#EXT-X-INDEPENDENT-SEGMENTS
#EXTINF:2.0,
seg0.ts
#EXT-X-PLAYLIST-TYPE:VOD
#EXTINF:2.0,
seg1.ts
#EXT-X-ENDLIST
`
	pl, ok := parseASRHLSMediaPlaylist(body)
	if !ok {
		t.Fatalf("playlist did not parse:\n%s", body)
	}
	wantHeader := []string{
		"#EXT-X-VERSION:3", "#EXT-X-TARGETDURATION:2", "#EXT-X-MEDIA-SEQUENCE:17",
		"#EXT-X-DISCONTINUITY-SEQUENCE:4", "#EXT-X-INDEPENDENT-SEGMENTS",
	}
	if !slices.Equal(pl.header, wantHeader) {
		t.Fatalf("header = %q, want %q", pl.header, wantHeader)
	}
	if len(pl.segments) != 2 {
		t.Fatalf("segments = %d, want 2", len(pl.segments))
	}
	wantSeg0 := []string{`#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"`, "#EXTINF:2.0,"}
	if got := pl.segments[0].tags; !slices.Equal(got, wantSeg0) {
		t.Fatalf("segment 0 tags = %q, want %q", got, wantSeg0)
	}
	wantSeg1 := []string{"#EXT-X-PLAYLIST-TYPE:VOD", "#EXTINF:2.0,"}
	if got := pl.segments[1].tags; !slices.Equal(got, wantSeg1) {
		t.Fatalf("segment 1 tags = %q, want %q", got, wantSeg1)
	}
}

// TestBuildASRHLSSegmentSeekPlanMediaSequenceAfterKey covers a playlist-level
// #EXT-X-MEDIA-SEQUENCE placed after #EXT-X-KEY before the first segment: it
// must reach the header so the truncated plan continues the real media
// sequence numbers, which are the default AES-128 IVs.
func TestBuildASRHLSSegmentSeekPlanMediaSequenceAfterKey(t *testing.T) {
	body := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:2
#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"
#EXT-X-MEDIA-SEQUENCE:17
#EXTINF:2.0,
seg0.ts
#EXTINF:2.0,
seg1.ts
#EXTINF:2.0,
seg2.ts
#EXT-X-ENDLIST
`
	pl, ok := parseASRHLSMediaPlaylist(body)
	if !ok {
		t.Fatalf("playlist did not parse:\n%s", body)
	}
	resolve := func(raw string) (string, bool) { return raw, true }
	plan, ok := buildASRHLSSegmentSeekPlan(pl, 2500*time.Millisecond, resolve)
	if !ok {
		t.Fatal("seek plan was rejected")
	}
	if !strings.Contains(plan.playlist, "#EXT-X-MEDIA-SEQUENCE:18\n") {
		t.Fatalf("plan of a playlist with sequence 17 lacks sequence 18:\n%s", plan.playlist)
	}
	if strings.Contains(plan.playlist, "#EXT-X-MEDIA-SEQUENCE:1\n") {
		t.Fatalf("plan fell back to sequence 1:\n%s", plan.playlist)
	}
}

// TestLiveASRSessionRunFiniteHLSMediaSequenceAfterKeySeek covers the same
// #EXT-X-MEDIA-SEQUENCE placement end to end: every segment is encrypted with
// the IV of its real media sequence number (17, 18, ...), so a seek whose
// derived playlist forgets the tag decrypts with the wrong IV.
func TestLiveASRSessionRunFiniteHLSMediaSequenceAfterKeySeek(t *testing.T) {
	fx := requireHLSFFmpegFixtures(t)
	toneFreqs := []float64{300, 500, 700, 900}
	dir := t.TempDir()
	plain := generateHLSVOD(t, fx.ffmpegBin, dir, "vod", toneFreqs, 1.5, 1.5)
	entries := hlsSegmentEntryLines(t, plain, "")
	const baseSequence = 17
	key := make([]byte, 16)
	for i := range key {
		key[i] = byte(i + 1)
	}
	if err := os.WriteFile(filepath.Join(dir, "key0.bin"), key, 0o600); err != nil {
		t.Fatalf("write key0.bin: %v", err)
	}
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-PLAYLIST-TYPE:VOD\n")
	b.WriteString(`#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"` + "\n")
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", baseSequence)
	for i := range len(entries) / 2 {
		encryptHLSVODSegmentAES128(t, filepath.Join(dir, entries[2*i+1]), key, int64(baseSequence+i))
		b.WriteString(entries[2*i])
		b.WriteByte('\n')
		b.WriteString(entries[2*i+1])
		b.WriteByte('\n')
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	encrypted := []byte(b.String())
	if err := os.WriteFile(filepath.Join(dir, "vod.m3u8"), encrypted, 0o600); err != nil {
		t.Fatalf("write encrypted playlist: %v", err)
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(srv.Close)
	streamURL := srv.URL + "/vod.m3u8"

	baseline := runPCMSession(t, LiveASRConfig{
		StreamURL: streamURL, IsFinite: true, PlaybackRate: 8, ChunkSeconds: 1,
		FFmpegPath: fx.ffmpegBin,
	}, 30*time.Second)
	if baseline.err != nil {
		t.Fatalf("baseline capture failed: %v", baseline.err)
	}
	if len(baseline.pcm) < 150_000 {
		t.Fatalf("baseline PCM = %d bytes, want >= 150000 for the 6s fixture", len(baseline.pcm))
	}

	offset := 2100 * time.Millisecond
	pl, ok := parseASRHLSMediaPlaylist(string(encrypted))
	if !ok {
		t.Fatalf("encrypted playlist did not parse:\n%s", encrypted)
	}
	plan, ok := buildASRHLSSegmentSeekPlan(pl, offset, func(raw string) (string, bool) {
		return srv.URL + "/" + raw, true
	})
	if !ok {
		t.Fatal("seek plan was rejected")
	}
	if !strings.Contains(plan.playlist, fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d\n", baseSequence+1)) {
		t.Fatalf("plan lacks media sequence %d:\n%s", baseSequence+1, plan.playlist)
	}

	modes := []struct {
		name    string
		headers map[string]string
	}{
		{name: "direct"},
		{name: "same-origin-proxy", headers: map[string]string{"Authorization": "Bearer test-token"}},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			res := runPCMSession(t, LiveASRConfig{
				StreamURL: streamURL, IsFinite: true, StartOffset: offset,
				PlaybackRate: 8, ChunkSeconds: 1, Headers: mode.headers,
				FFmpegPath: fx.ffmpegBin,
			}, 30*time.Second)
			if res.err != nil {
				t.Fatalf("seek capture failed: %v", res.err)
			}
			skip := hlsSeekSkipBytes(t, encrypted, offset)
			assertExactSeekSuffix(t, baseline.pcm, res.pcm, skip)
			assertToneContinuity(t, baseline.pcm, res.pcm, offset, toneFreqs)
			if len(res.lines) == 0 {
				t.Fatal("seek capture emitted no captions")
			}
		})
	}
}

// TestBuildASRHLSSegmentSeekPlanRejectsInvalidImplicitByteRanges covers RFC
// 8216 section 4.3.2.2: an @-less #EXT-X-BYTERANGE starts where the
// immediately preceding Media Segment's sub-range of the same resource ended.
// A missing predecessor, an intervening different URI, or an intervening
// unranged segment of the same URI all make the playlist invalid rather than
// silently reusing a stale offset.
func TestBuildASRHLSSegmentSeekPlanRejectsInvalidImplicitByteRanges(t *testing.T) {
	const head = "#EXTM3U\n#EXT-X-VERSION:4\n#EXT-X-TARGETDURATION:2\n"
	resolve := func(raw string) (string, bool) { return raw, true }
	plan := func(body string) (*asrHLSSeekPlan, bool) {
		t.Helper()
		pl, ok := parseASRHLSMediaPlaylist(head + body + "#EXT-X-ENDLIST\n")
		if !ok {
			t.Fatalf("playlist did not parse:\n%s", head+body)
		}
		return buildASRHLSSegmentSeekPlan(pl, 2500*time.Millisecond, resolve)
	}
	invalid := []struct {
		name string
		body string
	}{
		{
			name: "first segment without predecessor",
			body: "#EXT-X-BYTERANGE:3\n#EXTINF:2.0,\nsegA.ts\n#EXTINF:2.0,\nsegB.ts\n",
		},
		{
			name: "different uri between same uri",
			body: "#EXT-X-BYTERANGE:25@0\n#EXTINF:2.0,\nsegA.ts\n#EXTINF:2.0,\nsegB.ts\n#EXT-X-BYTERANGE:3\n#EXTINF:2.0,\nsegA.ts\n",
		},
		{
			name: "different uri with byte range between same uri",
			body: "#EXT-X-BYTERANGE:25@0\n#EXTINF:2.0,\nsegA.ts\n#EXT-X-BYTERANGE:10@0\n#EXTINF:2.0,\nsegB.ts\n#EXT-X-BYTERANGE:3\n#EXTINF:2.0,\nsegA.ts\n",
		},
		{
			name: "unranged same uri between ranges",
			body: "#EXT-X-BYTERANGE:25@0\n#EXTINF:2.0,\nsegA.ts\n#EXTINF:2.0,\nsegA.ts\n#EXT-X-BYTERANGE:3\n#EXTINF:2.0,\nsegA.ts\n",
		},
		{
			name: "byte range end overflow",
			body: "#EXT-X-BYTERANGE:9223372036854775807@1\n#EXTINF:2.0,\nsegA.ts\n#EXTINF:2.0,\nsegB.ts\n",
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := plan(tc.body); ok {
				t.Fatalf("invalid implicit byte range produced a seek plan:\n%s", tc.body)
			}
		})
	}

	t.Run("immediately contiguous ranges resolve", func(t *testing.T) {
		p, ok := plan("#EXT-X-BYTERANGE:25@0\n#EXTINF:2.0,\nsegA.ts\n#EXT-X-BYTERANGE:3\n#EXTINF:2.0,\nsegA.ts\n#EXTINF:2.0,\nsegB.ts\n")
		if !ok {
			t.Fatal("seek plan for contiguous sub-ranges was rejected")
		}
		if !strings.Contains(p.playlist, "#EXT-X-BYTERANGE:3@25\n") {
			t.Fatalf("plan lacks the resolved implicit byte range:\n%s", p.playlist)
		}
	})
}

// TestBuildASRHLSSegmentSeekPlanFirstKeptMapKeyOrder covers RFC 8216 section
// 4.3.2.4 when the first kept segment declares its own #EXT-X-MAP alongside an
// #EXT-X-KEY: a key appearing after that map does not apply to the map, so any
// inherited key active at the start of the segment must still be emitted ahead
// of it, whereas a key appearing before the map supersedes the inherited key.
func TestBuildASRHLSSegmentSeekPlanFirstKeptMapKeyOrder(t *testing.T) {
	const head = `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:0
`
	resolve := func(raw string) (string, bool) { return "https://cdn.example.test/" + raw, true }
	plan := func(body string, offset time.Duration) string {
		t.Helper()
		pl, ok := parseASRHLSMediaPlaylist(head + body + "#EXT-X-ENDLIST\n")
		if !ok {
			t.Fatalf("playlist did not parse:\n%s", head+body)
		}
		p, ok := buildASRHLSSegmentSeekPlan(pl, offset, resolve)
		if !ok {
			t.Fatalf("seek plan was rejected:\n%s", head+body)
		}
		return p.playlist
	}

	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "map before rotated key keeps inherited key",
			body: `#EXT-X-MAP:URI="init0.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="key0.bin",IV=0x00000000000000000000000000000001
#EXTINF:2.0,
seg0.m4s
#EXT-X-MAP:URI="init1.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="key1.bin"
#EXTINF:2.0,
seg1.m4s
`,
			want: `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:1
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key0.bin",IV=0x00000000000000000000000000000001
#EXT-X-MAP:URI="https://cdn.example.test/init1.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key1.bin"
#EXTINF:2.0,
https://cdn.example.test/seg1.m4s
#EXT-X-ENDLIST
`,
		},
		{
			name: "map before method none keeps inherited key",
			body: `#EXT-X-MAP:URI="init0.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="key0.bin",IV=0x00000000000000000000000000000001
#EXTINF:2.0,
seg0.m4s
#EXT-X-MAP:URI="init1.mp4"
#EXT-X-KEY:METHOD=NONE
#EXTINF:2.0,
seg1.m4s
`,
			want: `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:1
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key0.bin",IV=0x00000000000000000000000000000001
#EXT-X-MAP:URI="https://cdn.example.test/init1.mp4"
#EXT-X-KEY:METHOD=NONE
#EXTINF:2.0,
https://cdn.example.test/seg1.m4s
#EXT-X-ENDLIST
`,
		},
		{
			name: "rotated key before map supersedes inherited key",
			body: `#EXT-X-MAP:URI="init0.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="key0.bin",IV=0x00000000000000000000000000000001
#EXTINF:2.0,
seg0.m4s
#EXT-X-KEY:METHOD=AES-128,URI="key1.bin",IV=0x00000000000000000000000000000002
#EXT-X-MAP:URI="init1.mp4"
#EXTINF:2.0,
seg1.m4s
`,
			want: `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:1
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key1.bin",IV=0x00000000000000000000000000000002
#EXT-X-MAP:URI="https://cdn.example.test/init1.mp4"
#EXTINF:2.0,
https://cdn.example.test/seg1.m4s
#EXT-X-ENDLIST
`,
		},
		{
			name: "method none before map clears inherited key",
			body: `#EXT-X-MAP:URI="init0.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="key0.bin",IV=0x00000000000000000000000000000001
#EXTINF:2.0,
seg0.m4s
#EXT-X-KEY:METHOD=NONE
#EXT-X-MAP:URI="init1.mp4"
#EXTINF:2.0,
seg1.m4s
`,
			want: `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:1
#EXT-X-KEY:METHOD=NONE
#EXT-X-MAP:URI="https://cdn.example.test/init1.mp4"
#EXTINF:2.0,
https://cdn.example.test/seg1.m4s
#EXT-X-ENDLIST
`,
		},
		{
			name: "carried clear map with rotated key on first kept segment",
			body: `#EXT-X-MAP:URI="init0.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="key0.bin"
#EXTINF:2.0,
seg0.m4s
#EXT-X-KEY:METHOD=AES-128,URI="key1.bin"
#EXTINF:2.0,
seg1.m4s
`,
			want: `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:1
#EXT-X-MAP:URI="https://cdn.example.test/init0.mp4"
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key1.bin"
#EXTINF:2.0,
https://cdn.example.test/seg1.m4s
#EXT-X-ENDLIST
`,
		},
		{
			name: "carried encrypted map with method none on first kept segment",
			body: `#EXT-X-KEY:METHOD=AES-128,URI="key0.bin",IV=0x00000000000000000000000000000001
#EXT-X-MAP:URI="init0.mp4"
#EXTINF:2.0,
seg0.m4s
#EXT-X-KEY:METHOD=NONE
#EXTINF:2.0,
seg1.m4s
`,
			want: `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:1
#EXT-X-KEY:METHOD=AES-128,URI="https://cdn.example.test/key0.bin",IV=0x00000000000000000000000000000001
#EXT-X-MAP:URI="https://cdn.example.test/init0.mp4"
#EXT-X-KEY:METHOD=NONE
#EXTINF:2.0,
https://cdn.example.test/seg1.m4s
#EXT-X-ENDLIST
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := plan(tc.body, 2100*time.Millisecond)
			if got != tc.want {
				t.Fatalf("seek playlist:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// encryptFileAES128WithIV encrypts srcPath to dstPath with AES-128-CBC and
// PKCS7 padding using an explicit 16-byte IV.
func encryptFileAES128WithIV(t *testing.T, srcPath, dstPath string, key, iv []byte) {
	t.Helper()
	plain, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatalf("read %s: %v", srcPath, err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes cipher: %v", err)
	}
	padding := aes.BlockSize - len(plain)%aes.BlockSize
	padded := make([]byte, len(plain)+padding)
	copy(padded, plain)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(padding)
	}
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(encrypted, padded)
	if err := os.WriteFile(dstPath, encrypted, 0o600); err != nil {
		t.Fatalf("write %s: %v", dstPath, err)
	}
}

// TestLiveASRSessionRunFiniteHLSEncryptedFirstKeptMapSeek reproduces the RFC
// 8216 section 4.3.2.4 case end to end: segment 0 activates key0, and segment
// 1 (the first retained segment after a 2.1s seek) declares an AES-128
// encrypted init1.mp4 under inherited key0 followed by either a rotated key1
// or METHOD=NONE. Both direct and same-origin proxy seeks must emit key0 ahead
// of init1.mp4 and match the uninterrupted baseline PCM byte for byte.
func TestLiveASRSessionRunFiniteHLSEncryptedFirstKeptMapSeek(t *testing.T) {
	fx := requireHLSFFmpegFixtures(t)
	toneFreqs := []float64{300, 500, 700, 900}
	key0 := make([]byte, 16)
	key1 := make([]byte, 16)
	iv0 := make([]byte, 16)
	for i := range 16 {
		key0[i] = byte(i + 1)
		key1[i] = byte(i + 33)
	}
	iv0[15] = 1
	const key0Tag = `#EXT-X-KEY:METHOD=AES-128,URI="key0.bin",IV=0x00000000000000000000000000000001`

	scenarios := []struct {
		name      string
		seg1Key   string
		useKey1   bool
	}{
		{
			name:    "rotate-to-key1",
			seg1Key: `#EXT-X-KEY:METHOD=AES-128,URI="key1.bin"`,
			useKey1: true,
		},
		{
			name:    "clear-with-none",
			seg1Key: `#EXT-X-KEY:METHOD=NONE`,
			useKey1: false,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			dir := t.TempDir()
			plain := generateFMP4HLSVOD(t, fx.ffmpegBin, dir, "vod", toneFreqs, 1.5, 1.5)
			entries := hlsSegmentEntryLines(t, plain, "")
			if len(entries)/2 < 3 {
				t.Fatalf("expected at least 3 fMP4 segments, got %d", len(entries)/2)
			}
			if err := os.WriteFile(filepath.Join(dir, "key0.bin"), key0, 0o600); err != nil {
				t.Fatalf("write key0.bin: %v", err)
			}
			if sc.useKey1 {
				if err := os.WriteFile(filepath.Join(dir, "key1.bin"), key1, 0o600); err != nil {
					t.Fatalf("write key1.bin: %v", err)
				}
			}
			init0Path := filepath.Join(dir, "init.mp4")
			init1Path := filepath.Join(dir, "init1.mp4")
			encryptFileAES128WithIV(t, init0Path, init1Path, key0, iv0)
			encryptFileAES128WithIV(t, filepath.Join(dir, entries[1]), filepath.Join(dir, entries[1]), key0, iv0)
			if sc.useKey1 {
				for i := 1; i < len(entries)/2; i++ {
					encryptHLSVODSegmentAES128(t, filepath.Join(dir, entries[2*i+1]), key1, int64(i))
				}
			}

			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n")
			b.WriteString(`#EXT-X-MAP:URI="init.mp4"` + "\n")
			b.WriteString(key0Tag + "\n")
			b.WriteString(entries[0] + "\n" + entries[1] + "\n")
			b.WriteString(`#EXT-X-MAP:URI="init1.mp4"` + "\n")
			b.WriteString(sc.seg1Key + "\n")
			for i := 1; i < len(entries)/2; i++ {
				b.WriteString(entries[2*i] + "\n" + entries[2*i+1] + "\n")
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			playlist := []byte(b.String())
			if err := os.WriteFile(filepath.Join(dir, "vod.m3u8"), playlist, 0o600); err != nil {
				t.Fatalf("write vod.m3u8: %v", err)
			}

			srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
			t.Cleanup(srv.Close)
			streamURL := srv.URL + "/vod.m3u8"

			baseline := runPCMSession(t, LiveASRConfig{
				StreamURL: streamURL, IsFinite: true, PlaybackRate: 8, ChunkSeconds: 1,
				FFmpegPath: fx.ffmpegBin,
			}, 30*time.Second)
			if baseline.err != nil {
				t.Fatalf("baseline capture failed: %v", baseline.err)
			}
			if len(baseline.pcm) < 150_000 {
				t.Fatalf("baseline PCM = %d bytes, want >= 150000 for the 6s fixture", len(baseline.pcm))
			}

			offset := 2100 * time.Millisecond
			pl, ok := parseASRHLSMediaPlaylist(string(playlist))
			if !ok {
				t.Fatalf("playlist did not parse:\n%s", playlist)
			}
			plan, ok := buildASRHLSSegmentSeekPlan(pl, offset, func(raw string) (string, bool) {
				return srv.URL + "/" + raw, true
			})
			if !ok {
				t.Fatal("seek plan was rejected")
			}
			key0Idx := strings.Index(plan.playlist, "key0.bin")
			init1Idx := strings.Index(plan.playlist, "init1.mp4")
			if key0Idx < 0 || init1Idx < 0 || key0Idx > init1Idx {
				t.Fatalf("seek plan must emit key0.bin before init1.mp4:\n%s", plan.playlist)
			}

			modes := []struct {
				name    string
				headers map[string]string
			}{
				{name: "direct"},
				{name: "same-origin-proxy", headers: map[string]string{"Authorization": "Bearer test-token"}},
			}
			for _, mode := range modes {
				t.Run(mode.name, func(t *testing.T) {
					res := runPCMSession(t, LiveASRConfig{
						StreamURL: streamURL, IsFinite: true, StartOffset: offset,
						PlaybackRate: 8, ChunkSeconds: 1, Headers: mode.headers,
						FFmpegPath: fx.ffmpegBin,
					}, 30*time.Second)
					if res.err != nil {
						t.Fatalf("seek capture failed: %v", res.err)
					}
					skip := hlsSeekSkipBytes(t, playlist, offset)
					assertExactSeekSuffix(t, baseline.pcm, res.pcm, skip)
					assertToneContinuity(t, baseline.pcm, res.pcm, offset, toneFreqs)
					if len(res.lines) == 0 {
						t.Fatal("seek capture emitted no captions")
					}
					if res.lines[0].MediaStart != offset {
						t.Fatalf("first caption MediaStart = %v, want %v", res.lines[0].MediaStart, offset)
					}
				})
			}
		})
	}
}
