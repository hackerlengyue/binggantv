package player

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound31RelayRetriesOnlyRejectedZeroOffsetRanges(t *testing.T) {
	for _, tc := range []struct {
		rangeHeader string
		requests    []string
		wantStatus  int
		rejectAll   bool
	}{
		{"bytes=0-", []string{"bytes=0-", ""}, http.StatusOK, false},
		{" Bytes=0-511 ", []string{"Bytes=0-511", ""}, http.StatusOK, false},
		{"bytes=999999-", []string{"bytes=999999-"}, http.StatusRequestedRangeNotSatisfiable, false},
		{"bytes=0-1", []string{"bytes=0-1", ""}, http.StatusRequestedRangeNotSatisfiable, true},
		{"", []string{""}, http.StatusOK, false},
	} {
		t.Run(tc.rangeHeader, func(t *testing.T) {
			const target = "http://127.0.0.1/demo-a"
			var requests []string
			var bodies []*round28ProbeBody
			client := &http.Client{Transport: round28ProbeTransport(func(req *http.Request) (*http.Response, error) {
				rng := req.Header.Get("Range")
				if req.Method != http.MethodGet || req.URL.String() != target ||
					req.Header.Get("Authorization") != "sample-header" || req.UserAgent() != "demo-a" {
					t.Errorf("unexpected upstream request: %s %s %v", req.Method, req.URL, req.Header)
				}
				if len(bodies) > 0 && !bodies[len(bodies)-1].closed {
					t.Error("previous response body was open when the retry started")
				}
				requests = append(requests, rng)
				status, payload := http.StatusOK, "#EXTM3U\n#EXTINF:2,\ndemo-b.ts\n#EXT-X-ENDLIST\n"
				if rng != "" || tc.rejectAll {
					status, payload = http.StatusRequestedRangeNotSatisfiable, "demo-a"
				}
				body := &round28ProbeBody{Reader: strings.NewReader(payload)}
				bodies = append(bodies, body)
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/octet-stream"}},
					Request: req, Body: body}, nil
			})}
			relay := NewRelayServer(false)
			sess := &Session{ID: "demo-a", client: client, origOrigin: canonicalOrigin(target), ua: "demo-a",
				jar: newOriginScopedCookieJar(), headers: map[string]string{"Authorization": "sample-header"}}
			relay.sessions[sess.ID] = sess
			token := sess.registerAllowedURL(target)
			req := httptest.NewRequest(http.MethodGet, "/proxy/demo-a/stream.m3u8?t="+token, nil)
			req.Header.Set("Range", tc.rangeHeader)
			w := httptest.NewRecorder()
			relay.handleProxy(w, req)
			if w.Code != tc.wantStatus || !slices.Equal(requests, tc.requests) {
				t.Fatalf("HTTP %d, upstream ranges %q, want HTTP %d and %q", w.Code, requests, tc.wantStatus, tc.requests)
			}
			for _, body := range bodies {
				if !body.closed {
					t.Error("response body was left open")
				}
			}
			if w.Code == http.StatusOK && (w.Header().Get("Content-Type") != "application/vnd.apple.mpegurl" ||
				!strings.Contains(w.Body.String(), "/proxy/demo-a/seg.ts?t=")) {
				t.Errorf("expected a rewritten HLS playlist, got %v\n%s", w.Header(), w.Body.String())
			}
		})
	}
}

func TestRound31FFmpegTransmuxesVODFromRangeRejectingOrigin(t *testing.T) {
	testRangeRejectingHLS(t, "/demo-a", "application/octet-stream", false, http.StatusOK)
}

func testRangeRejectingHLS(t *testing.T, playlistPath, contentType string, isFinite bool, headStatus int) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	playlist := filepath.Join(dir, "demo-a.m3u8")
	cmd := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=size=64x64:rate=25",
		"-t", "30", "-c:v", "mpeg2video", "-g", "25", "-bf", "0", "-f", "hls", "-hls_time", "2",
		"-hls_list_size", "0", "-hls_segment_filename", filepath.Join(dir, "demo-b-%05d.ts"), playlist)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate VOD: %v\n%s", err, out)
	}
	var playbackRange, segmentRange atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == playlistPath && r.Method == http.MethodHead && headStatus != http.StatusOK {
			w.WriteHeader(headStatus)
			return
		}
		if rng := r.Header.Get("Range"); rng != "" {
			if r.URL.Path == playlistPath && rng == "bytes=0-" {
				playbackRange.Add(1)
			}
			if strings.HasSuffix(r.URL.Path, ".ts") {
				segmentRange.Add(1)
			}
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if r.URL.Path == playlistPath {
			w.Header().Set("Content-Type", contentType)
			http.ServeFile(w, r, playlist)
			return
		}
		http.ServeFile(w, r, filepath.Join(dir, filepath.Base(r.URL.Path)))
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartSession(ctx, StreamOptions{URL: origin.URL + playlistPath, FFmpegPath: ffmpeg,
		ForceTransmux: true, DisableSystemProxy: true, IsFinite: isFinite, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if sess.upstreamSess == nil || !strings.Contains(sess.upstreamSess.LocalURL, "/stream.m3u8?") {
		t.Fatal("FFmpeg opened the playlist without the local HLS proxy")
	}
	select {
	case <-sess.cmdDone:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sess.LocalURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := origin.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK ||
		!playlistHasTag(body, "#EXT-X-MEDIA-SEQUENCE:0") || !playlistHasTag(body, "#EXT-X-ENDLIST") ||
		strings.Count(string(body), "#EXTINF:") != 15 {
		t.Fatalf("incomplete transmux, status=%d error=%v\n%s", resp.StatusCode, err, body)
	}
	for i := range 15 {
		name := fmt.Sprintf("seg_%05d.ts", i)
		if !playlistHasTag(body, name) {
			t.Errorf("segment %s missing from output playlist", name)
		}
		if stat, err := os.Stat(filepath.Join(sess.tempDir, name)); err != nil || stat.Size() == 0 {
			t.Errorf("segment %s unavailable: %v", name, err)
		}
	}
	wantPlaylistRange := !strings.HasSuffix(playlistPath, ".m3u8")
	if got := playbackRange.Load() > 0; got != wantPlaylistRange {
		t.Errorf("upstream saw playlist ranges=%t for %s, want %t", got, playlistPath, wantPlaylistRange)
	}
	if segmentRange.Load() == 0 {
		t.Error("upstream saw no segment ranges")
	}
}
