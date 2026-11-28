package player

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound32FFmpegTransmuxesStandardMIMEHLSThroughRelay(t *testing.T) {
	const mime = "application/vnd.apple.mpegurl"
	t.Run("playlist URL", func(t *testing.T) {
		testRangeRejectingHLS(t, "/demo-a.m3u8", mime, false, http.StatusOK)
	})
	t.Run("extensionless URL", func(t *testing.T) {
		testRangeRejectingHLS(t, "/demo-a", mime, false, http.StatusOK)
	})
	t.Run("catch-up playlist marked finite", func(t *testing.T) {
		testRangeRejectingHLS(t, "/demo-a.m3u8", mime, true, http.StatusOK)
	})
}

func TestRound32FFmpegRelaysNonPlaylistThatRejectsRanges(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	file := filepath.Join(t.TempDir(), "demo-a.mp4")
	cmd := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=size=64x64:rate=25",
		"-t", "4", "-c:v", "mpeg4", "-movflags", "frag_keyframe+empty_moov", file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate MP4: %v\n%s", err, out)
	}
	var probeRange, playbackRange atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Range") {
		case "":
			w.Header().Set("Content-Type", "application/octet-stream")
			http.ServeFile(w, r, file)
		default:
			switch r.Header.Get("Range") {
			case "bytes=0-511":
				probeRange.Add(1)
			case "bytes=0-":
				playbackRange.Add(1)
			}
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		}
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartSession(ctx, StreamOptions{URL: origin.URL + "/demo-a.bin", FFmpegPath: ffmpeg,
		ForceTransmux: true, DisableSystemProxy: true, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if sess.upstreamSess == nil || !strings.Contains(sess.upstreamSess.LocalURL, "/stream.bin?") {
		t.Fatal("expected local proxy to preserve the non-playlist extension")
	}
	select {
	case <-sess.cmdDone:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if probeRange.Load() != 1 || playbackRange.Load() == 0 {
		t.Fatalf("range attempts: probe=%d playback=%d", probeRange.Load(), playbackRange.Load())
	}
}
