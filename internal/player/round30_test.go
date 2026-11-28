package player

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRound30ProbeRetriesRejectedRangeAndBoundsReads(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		want          httpMediaProbe
		bytesRead     int
	}{
		{
			name:    "playlist",
			payload: "#EXTM3U\n" + strings.Repeat("#EXTINF:2,\ndemo-a.ts\n", 35) + "#EXT-X-ENDLIST\n",
			want:    httpMediaProbe{finite: true, isPlaylist: true, rejectedRange: true},
		},
		{
			name:      "binary",
			payload:   "demoftyp" + strings.Repeat("demo-b", maxFinitePlaylistProbeBytes/6),
			want:      httpMediaProbe{finite: true, isMP4: true, rejectedRange: true},
			bytesRead: 512,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			body := &round28ProbeBody{Reader: strings.NewReader(tc.payload)}
			rejected := &round28ProbeBody{Reader: strings.NewReader("")}
			client := &http.Client{Transport: round28ProbeTransport(func(req *http.Request) (*http.Response, error) {
				rng := req.Header.Get("Range")
				requests = append(requests, strings.TrimSpace(req.Method+" "+rng))
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/octet-stream"}},
					Request: req, Body: http.NoBody}
				if req.Method == http.MethodGet {
					if rng != "" {
						resp.StatusCode, resp.Body = http.StatusRequestedRangeNotSatisfiable, rejected
					} else {
						resp.ContentLength, resp.Body = int64(len(tc.payload)), body
					}
				}
				return resp, nil
			})}
			result := probeHTTPMedia(t.Context(), StreamOptions{
				URL: "http://127.0.0.1/demo-a", Timeout: time.Second, HTTPClient: client,
			})
			if result != tc.want || !slices.Equal(requests, []string{"HEAD", "GET bytes=0-511", "GET"}) {
				t.Fatalf("probe=%+v, requests=%v, want %+v and one non-ranged retry", result, requests, tc.want)
			}
			n := tc.bytesRead
			if n == 0 {
				n = len(tc.payload)
			}
			if got := len(tc.payload) - body.Len(); got != n || !body.closed || !rejected.closed {
				t.Fatalf("read %d bytes (want %d), retry closed=%t, 416 closed=%t", got, n, body.closed, rejected.closed)
			}
		})
	}
}

func TestRound30PlaylistTagsMustOccupyWholeLines(t *testing.T) {
	for _, tc := range []struct {
		name, tags         string
		finite, liveMarker bool
	}{
		{"embedded tags", "# demo-a #EXT-X-ENDLIST demo-b\r\n# demo-a #EXT-X-PLAYLIST-TYPE:VOD demo-b\n", false, true},
		{"tag suffixes", "#EXT-X-ENDLIST demo-a\n#EXT-X-PLAYLIST-TYPE:VODdemo-b\n", false, true},
		{"endlist", " \t#EXT-X-ENDLIST\r\n", true, false},
		{"VOD", "\t#EXT-X-PLAYLIST-TYPE:VOD \r\n", true, false},
		{"EVENT", " #EXT-X-PLAYLIST-TYPE:EVENT\r\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const playlist = "#EXTM3U\r\n#EXTINF:2,\ndemo-a.ts\n"
			body := playlist + tc.tags
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = io.WriteString(w, body)
			}))
			defer origin.Close()
			probe := probeHTTPMedia(t.Context(), StreamOptions{URL: origin.URL + "/demo-a", Timeout: time.Second})
			if probe.finite != tc.finite || !probe.isPlaylist {
				t.Fatalf("probe = %+v, want finite=%t and a local proxy", probe, tc.finite)
			}

			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "demo-a.m3u8"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			relay := NewRelayServer(false)
			relay.sessions["demo-b"] = &Session{tempDir: dir}
			rr := httptest.NewRecorder()
			relay.handleLocalHLS(rr, httptest.NewRequest(http.MethodGet, "/hls/demo-b/demo-a.m3u8", nil))
			if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "#EXT-X-APTV-TYPE live") != tc.liveMarker {
				t.Fatalf("local HLS status=%d, want live marker=%t\n%s", rr.Code, tc.liveMarker, rr.Body.String())
			}
		})
	}
}

func TestRound30FFmpegTransmuxesExtensionlessVOD(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	file := filepath.Join(dir, "demo-a.m3u8")
	cmd := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi",
		"-i", "color=size=64x64:rate=25", "-t", "30", "-c:v", "mpeg2video", "-g", "25", "-bf", "0",
		"-f", "hls", "-hls_time", "2", "-hls_list_size", "0",
		"-hls_segment_filename", filepath.Join(dir, "demo-b-%05d.ts"), file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate VOD: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	playlist := strings.Replace(string(raw), "#EXTM3U\n", "#EXTM3U\n# "+strings.Repeat("demo-a ", 80)+"\n", 1)
	if len(playlist) < 512 || strings.Contains(playlist[:512], "#EXT-X-ENDLIST") ||
		strings.Count(playlist, "#EXTINF:") != 15 {
		t.Fatalf("unexpected VOD fixture:\n%s", playlist)
	}

	files := http.FileServer(http.Dir(dir))
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/demo-a" || r.URL.Path == "/demo-a.txt" {
			w.Header().Set("Content-Type", "application/octet-stream")
			if r.Header.Get("Range") == "bytes=0-511" {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			_, _ = io.WriteString(w, playlist)
			return
		}
		files.ServeHTTP(w, r)
	}))
	defer origin.Close()
	for _, tc := range []struct {
		path     string
		isFinite bool
	}{
		{path: "/demo-a"},
		{path: "/demo-a.txt", isFinite: true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartSession(ctx, StreamOptions{URL: origin.URL + tc.path, FFmpegPath: ffmpeg,
				ForceTransmux: true, DisableSystemProxy: true, IsFinite: tc.isFinite, Timeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			if sess.upstreamSess == nil || !strings.Contains(sess.upstreamSess.LocalURL, "/proxy/"+sess.upstreamSess.ID+"/stream.m3u8?") {
				t.Fatal("FFmpeg did not receive a local HLS proxy URL")
			}
			fetch := func(url string) (string, string) {
				t.Helper()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := origin.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("HTTP %d, error=%v, body=%q", resp.StatusCode, err, body)
				}
				return string(body), resp.Header.Get("Content-Type")
			}
			upstream, mime := fetch(sess.upstreamSess.LocalURL)
			if mime != "application/vnd.apple.mpegurl" || strings.Count(upstream, "#EXTINF:") != 15 {
				t.Fatalf("proxied VOD has MIME %q and %d segments", mime, strings.Count(upstream, "#EXTINF:"))
			}
			select {
			case <-sess.cmdDone:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			output, _ := fetch(sess.LocalURL)
			if !playlistHasTag([]byte(output), "#EXT-X-MEDIA-SEQUENCE:0") ||
				!playlistHasTag([]byte(output), "#EXT-X-PLAYLIST-TYPE:EVENT") ||
				!playlistHasTag([]byte(output), "#EXT-X-ENDLIST") || strings.Count(output, "#EXTINF:") != 15 {
				t.Fatalf("transmux did not preserve all 15 segments from sequence 0:\n%s", output)
			}
			for i := range 15 {
				if !strings.Contains(output, fmt.Sprintf("\nseg_%05d.ts\n", i)) {
					t.Fatalf("segment %d missing from output:\n%s", i, output)
				}
			}
		})
	}
}

func TestRound30CancelFFprobeClosesStalledSOCKSHandshake(t *testing.T) {
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	proxy := "socks5://" + listener.Addr().String()
	finished := make(chan error, 1)
	go func() {
		_, err := ProbeStreamInfoWithProxyOpts(ctx, ffprobe, "http://demo-a/demo-b", "", nil, proxy, false, false)
		finished <- err
	}()
	conn, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var greeting [3]byte
	if _, err := io.ReadFull(conn, greeting[:]); err != nil || greeting != [3]byte{5, 1, 0} {
		t.Fatalf("greeting %v, error %v", greeting, err)
	}
	deadline := time.Now().Add(750 * time.Millisecond)
	if err := conn.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := conn.Read(greeting[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("SOCKS socket was not promptly closed after FFprobe cancellation: %v", err)
	}
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("canceled FFprobe succeeded")
		}
	case <-time.After(time.Until(deadline)):
		t.Fatal("FFprobe did not return after cancellation")
	}
}
