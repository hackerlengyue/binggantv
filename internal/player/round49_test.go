package player

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"kankan/internal/preview"
	"kankan/internal/testmedia"
)

func TestRound49TruncatedGzipRangeRecoversFiniteMP4(t *testing.T) {
	ffmpeg := preview.FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("FFmpeg is required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "demo-a.mp4")
	cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi",
		"-i", "color=c=blue:s=64x64:r=25", "-t", "30", "-c:v", "libx264", "-g", "50",
		"-sc_threshold", "0", "-movflags", "+faststart", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate MP4: %v\n%s", err, out)
	}
	mp4, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	full := testmedia.StoredGzipPayload(t, mp4)
	partial := full[:29]
	reader, err := gzip.NewReader(bytes.NewReader(partial))
	if err != nil {
		t.Fatal(err)
	}
	prefix, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if len(prefix) < 8 || string(prefix[4:8]) != "ftyp" || !errors.Is(readErr, io.ErrUnexpectedEOF) {
		t.Fatalf("range fixture prefix=%q error=%v", prefix, readErr)
	}

	var mu sync.Mutex
	var requests []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeHeader := r.Header.Get("Range")
		mu.Lock()
		requests = append(requests, r.Method+" "+rangeHeader)
		mu.Unlock()
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Encoding", "gzip")
		body, status := full, http.StatusOK
		if rangeHeader == "bytes=0-511" {
			body, status = partial, http.StatusPartialContent
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(partial)-1, len(full)))
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(origin.Close)
	opts := StreamOptions{
		URL: origin.URL + "/demo-a", ForceTransmux: true, FFmpegPath: ffmpeg, Timeout: 5 * time.Second,
		SecondOpen: true, MiniBufferTimeSec: 1, DisableSystemProxy: true,
		Headers: map[string]string{"Accept-Encoding": "gzip"},
	}
	if got := probeHTTPMedia(ctx, opts); got != (httpMediaProbe{finite: true, isMP4: true, disableHTTPSeeking: true}) {
		t.Fatalf("probe = %+v, want finite non-HLS with HTTP seeking disabled", got)
	}
	mu.Lock()
	gotRequests := slices.Clone(requests)
	mu.Unlock()
	if want := []string{"HEAD ", "GET bytes=0-511", "GET "}; !slices.Equal(gotRequests, want) {
		t.Fatalf("probe requests = %q, want %q", gotRequests, want)
	}

	relay := NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	sess, err := relay.StartSession(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Stop)
	if sess.RelayMode != "ffmpeg-hls" || !sess.isFinite {
		t.Fatalf("playback mode=%s finite=%t", sess.RelayMode, sess.isFinite)
	}
	select {
	case <-sess.cmdDone:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	resp, err := origin.Client().Get(sess.LocalURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	playlist, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK ||
		!playlistHasTag(playlist, "#EXT-X-MEDIA-SEQUENCE:0") || !probePlaylistIsFinite(playlist) {
		t.Fatalf("finite playlist HTTP %d, %v:\n%s", resp.StatusCode, err, playlist)
	}
	var seconds float64
	for line := range strings.Lines(string(playlist)) {
		if value, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			number, _, _ := strings.Cut(value, ",")
			segment, err := strconv.ParseFloat(number, 64)
			if err != nil {
				t.Fatal(err)
			}
			seconds += segment
		}
	}
	if seconds != 30 {
		t.Fatalf("playlist retains %.3f seconds, want 30:\n%s", seconds, playlist)
	}
}

func TestRound49PlaybackRelayRejectsInvalidGzipPlaylists(t *testing.T) {
	testmedia.CheckInvalidGzipPlaylists(t, func(t *testing.T, upstream string) string {
		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
			URL: upstream, DisableSystemProxy: true, Headers: map[string]string{"Accept-Encoding": "gzip"},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)
		return sess.LocalURL
	})
}

func TestRound49ProbeKeepsGzipLengthAcrossDecode(t *testing.T) {
	mp4 := append([]byte("\x00\x00\x00\x18ftypisom"), bytes.Repeat([]byte{1}, 600)...)
	full := testmedia.StoredGzipPayload(t, mp4)
	for _, tc := range []struct {
		name, contentRange string
		partial            []byte
		retry              bool
	}{
		{"200 length only", "bytes 0-28/*", full[:29], true},
		{"decode failure on range", "bytes 0-28/*", bytes.Repeat([]byte{42}, 29), true},
		{"206 total only", fmt.Sprintf("bytes 0-%d/%d", len(full)-1, len(full)), full, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var ranges []string
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				rng := r.Header.Get("Range")
				mu.Lock()
				ranges = append(ranges, rng)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Encoding", "gzip")
				if rng != "" {
					w.Header().Set("Content-Range", tc.contentRange)
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(tc.partial)
					return
				}
				if got := r.Header.Get("Accept-Encoding"); got != "gzip" {
					t.Errorf("retry Accept-Encoding = %q", got)
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(full)))
				_, _ = w.Write(full)
			}))
			t.Cleanup(origin.Close)
			if probe := probeHTTPMedia(t.Context(), StreamOptions{
				URL: origin.URL + "/demo-a", DisableSystemProxy: true, Timeout: time.Second,
			}); probe != (httpMediaProbe{finite: true, isMP4: true, disableHTTPSeeking: tc.retry}) {
				t.Fatalf("media probe = %+v, want finite MP4 with HTTP seeking disabled=%t", probe, tc.retry)
			}
			want := []string{"bytes=0-511"}
			if tc.retry {
				want = append(want, "")
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(ranges, want) {
				t.Fatalf("GET ranges = %q, want %q", ranges, want)
			}
		})
	}
}
