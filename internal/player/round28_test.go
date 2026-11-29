package player

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRound28ProbeFiniteHTTPMedia(t *testing.T) {
	const liveHLS = "#EXTM3U\n#EXTINF:2,\ndemo-b.ts\n"
	const hlsType = "application/vnd.apple.mpegurl"
	const generic = "application/octet-stream"
	type probeCase struct {
		name, headType, getType, payload, contentRange, acceptRanges string
		headStatus, getStatus                                        int
		chunked, wantGET, finite                                     bool
	}
	tests := []probeCase{
		{name: "finite MIME", headType: "Video/MP4; charset=binary", wantGET: true, finite: true},
		{name: "known lengths and byte ranges", headType: generic, payload: "demo-b", acceptRanges: "bytes", wantGET: true, finite: true},
		{name: "range with total", getType: generic, payload: "demo-b", getStatus: 206, contentRange: "bytes 0-5/300", wantGET: true, finite: true},
		{name: "range with unknown total", getType: generic, payload: "demo-b", getStatus: 206, contentRange: "bytes 0-5/*", wantGET: true},
		{name: "invalid range", getType: generic, payload: "demo-b", getStatus: 206, contentRange: "bytes 0-5/5", wantGET: true},
		{name: "ignored range with ftyp magic", headType: generic, payload: "\x00\x00\x00\x18ftypisom", wantGET: true, finite: true},
		{name: "ignored range with unrecognized prefix", headType: generic, payload: "demo-b", wantGET: true},
		{name: "live MPEG transport stream", headType: "video/mp2t", acceptRanges: "bytes", payload: "demo-b"},
		{name: "live chunked stream", getType: generic, payload: "demo-b", chunked: true, wantGET: true},
		{name: "live HLS MIME with bounded range", headType: hlsType, getType: hlsType, payload: liveHLS, contentRange: "bytes 0-28/300", getStatus: 206, wantGET: true},
		{name: "live HLS with generic MIME and byte ranges", headType: generic, getType: generic, payload: liveHLS, acceptRanges: "bytes", wantGET: true},
		{name: "HLS endlist", headType: hlsType, payload: liveHLS + "#EXT-X-ENDLIST\n", wantGET: true, finite: true},
		{name: "HLS VOD tag", headType: "text/plain", payload: "\xef\xbb\xbf#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n", wantGET: true, finite: true},
		{name: "upstream failure", headStatus: 503, getStatus: 503, wantGET: true},
	}
	for _, code := range []int{400, 403, 405, 501} {
		tests = append(tests, probeCase{
			name: "HEAD " + strconv.Itoa(code), headStatus: code, getType: "audio/mpeg", payload: "demo-b", wantGET: true, finite: true,
		})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			methods := make(chan string, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				methods <- req.Method
				if req.Header.Get("X-Sample") != "sample-header" || req.UserAgent() != "sample-header" ||
					req.Referer() != "http://127.0.0.1/demo-b" {
					t.Errorf("probe headers = %v", req.Header)
				}
				if tc.acceptRanges != "" {
					w.Header().Set("Accept-Ranges", tc.acceptRanges)
				}
				if req.Method == http.MethodHead {
					if tc.headType != "" {
						w.Header().Set("Content-Type", tc.headType)
						w.Header().Set("Content-Length", strconv.Itoa(len(tc.payload)))
					}
					w.WriteHeader(max(http.StatusOK, tc.headStatus))
					return
				}
				wantRange := "bytes=0-511"
				if tc.headType == hlsType {
					wantRange = ""
				}
				if got := req.Header.Get("Range"); got != wantRange {
					t.Errorf("GET range = %q, want %q", got, wantRange)
				}
				if tc.getType != "" {
					w.Header().Set("Content-Type", tc.getType)
				}
				if tc.contentRange != "" {
					w.Header().Set("Content-Range", tc.contentRange)
				}
				w.WriteHeader(max(http.StatusOK, tc.getStatus))
				if tc.chunked {
					w.(http.Flusher).Flush()
				}
				_, _ = io.WriteString(w, tc.payload)
			}))
			got := probeHTTPMedia(t.Context(), StreamOptions{
				URL: server.URL + "/demo-a", Timeout: time.Second, HTTPClient: server.Client(),
				Headers: map[string]string{"X-Sample": "sample-header"},
				Referer: "http://127.0.0.1/demo-b", UserAgent: "sample-header",
			}).finite
			if got != tc.finite {
				t.Errorf("probe returned finite=%t, want %t", got, tc.finite)
			}
			server.Close()
			close(methods)
			var sequence []string
			for method := range methods {
				sequence = append(sequence, method)
			}
			want := "HEAD"
			if tc.wantGET {
				want += " GET"
			}
			if strings.Join(sequence, " ") != want {
				t.Errorf("probe methods = %v, want %s", sequence, want)
			}
		})
	}
}

func TestRound28FiniteProbeRedirectAndTimeout(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" || req.Referer() != "" {
			t.Error("probe sent origin-scoped headers to a different origin")
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/demo-b" {
			<-req.Context().Done()
			return
		}
		if req.Header.Get("Authorization") != "sample-header" || req.Referer() != "http://127.0.0.1/demo-a" {
			t.Error("probe omitted headers at the original URL")
		}
		http.Redirect(w, req, target.URL+"/demo-b.mp4", http.StatusFound)
	}))
	defer origin.Close()
	opts := StreamOptions{
		URL: origin.URL + "/demo-a", Timeout: time.Second,
		Headers: map[string]string{"Authorization": "sample-header"}, Referer: "http://127.0.0.1/demo-a",
	}
	if !probeHTTPMedia(t.Context(), opts).finite {
		t.Error("redirected media extension was ignored")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	opts.URL = origin.URL + "/demo-b"
	opts.Timeout = 30 * time.Millisecond
	started := time.Now()
	if probeHTTPMedia(ctx, opts).finite || time.Since(started) > time.Second {
		t.Error("stalled probe exceeded its startup budget or reported finite")
	}
}

type round28ProbeTransport func(*http.Request) (*http.Response, error)

func (fn round28ProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type round28ProbeBody struct {
	*strings.Reader
	closed bool
}

func (b *round28ProbeBody) Close() error {
	b.closed = true
	return nil
}

func TestRound28FiniteProbeClosesBodyAfter512Bytes(t *testing.T) {
	payload := "demoftyp" + strings.Repeat("demo-a", 240)
	body := &round28ProbeBody{Reader: strings.NewReader(payload)}
	headBody := &round28ProbeBody{Reader: strings.NewReader("")}
	client := &http.Client{Transport: round28ProbeTransport(func(req *http.Request) (*http.Response, error) {
		resp := &http.Response{
			StatusCode: http.StatusOK, ContentLength: int64(len(payload)),
			Header: http.Header{"Content-Type": {"application/octet-stream"}},
		}
		if req.Method == http.MethodHead {
			resp.Body = headBody
		} else {
			resp.Body = body
		}
		return resp, nil
	})}
	if !probeHTTPMedia(t.Context(), StreamOptions{URL: "http://127.0.0.1/demo-a", Timeout: time.Second, HTTPClient: client}).finite {
		t.Fatal("probe ignored the configured HTTP transport or the MP4 prefix")
	}
	if !headBody.closed || !body.closed || len(payload)-body.Len() != 512 {
		t.Errorf("probe read %d bytes, HEAD closed=%t, GET closed=%t", len(payload)-body.Len(), headBody.closed, body.closed)
	}
}

func TestRound28FFmpegRelayUsesFiniteProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("FFmpeg argument fixture requires a shell")
	}
	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	script := `#!/bin/sh
for playlist do :; done
printf '%s\n' "$@" > "${playlist%/*}/args"
printf 'mpegts' > "${playlist%/*}/seg_00000.ts"
printf '#EXTM3U\n#EXTINF:2,\nseg_00000.ts\n' > "$playlist"
`
	if err := os.WriteFile(ffmpeg, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, contentType, playlistTag string
		status                         int
		finite                         bool
	}{
		{name: "finite", contentType: "video/mp4", status: http.StatusOK, finite: true},
		{name: "live transport stream", contentType: "video/mp2t", status: http.StatusOK},
		{name: "live chunked FLV", contentType: "video/x-flv", status: http.StatusOK},
		{name: "probe failure", status: http.StatusInternalServerError},
		{name: "event output", contentType: "video/mp2t", status: http.StatusOK, playlistTag: "#EXT-X-PLAYLIST-TYPE:EVENT"},
		{name: "VOD output", contentType: "video/mp2t", status: http.StatusOK, playlistTag: "#EXT-X-PLAYLIST-TYPE:VOD"},
		{name: "ended output", contentType: "video/mp2t", status: http.StatusOK, playlistTag: "#EXT-X-ENDLIST"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				if tc.contentType == "video/x-flv" {
					w.(http.Flusher).Flush()
					_, _ = io.WriteString(w, "FLV")
				}
			}))
			defer server.Close()
			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartSession(t.Context(), StreamOptions{
				URL: server.URL + "/demo-a", FFmpegPath: ffmpeg, ForceTransmux: true, Timeout: time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(sess.tempDir, "args"))
			if err != nil {
				t.Fatal(err)
			}
			args := string(raw)
			if strings.Contains(args, "-hls_list_size\n0\n") != tc.finite ||
				strings.Contains(args, "-hls_playlist_type\nevent\n") != tc.finite ||
				strings.Contains(args, "delete_segments+independent_segments+temp_file") == tc.finite {
				t.Errorf("FFmpeg args with finite=%t:\n%s", tc.finite, args)
			}
			if tc.playlistTag != "" {
				path := filepath.Join(sess.tempDir, "index.m3u8")
				playlist, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, append(playlist, tc.playlistTag+"\n"...), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			resp, err := http.Get(sess.LocalURL)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			playlist, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			wantLive := !tc.finite && tc.playlistTag == ""
			if resp.StatusCode != http.StatusOK || strings.Contains(string(playlist), "#EXT-X-APTV-TYPE live") != wantLive ||
				!strings.Contains(string(playlist), "#EXT-X-APP APTV") {
				t.Errorf("playlist with live=%t: %s\n%s", wantLive, resp.Status, playlist)
			}
		})
	}
}
