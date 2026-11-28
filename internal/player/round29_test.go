package player

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRound29FiniteHLSPlaylistProbe(t *testing.T) {
	const hlsType = "application/vnd.apple.mpegurl"
	longMedia := "#EXTM3U\n" + strings.Repeat("#EXTINF:2,\ndemo-b.ts\n", 35)
	const rangedGET = "GET bytes=0-511"
	tests := []struct {
		name, path, contentType, playlist, variant string
		ignoreRange, finite                        bool
		want                                       []string
	}{
		{name: "HLS MIME endlist", path: "/demo-a", contentType: hlsType,
			playlist: longMedia + "#EXT-X-ENDLIST\n", finite: true, want: []string{"HEAD", "GET"}},
		{name: "HLS extension VOD", path: "/demo-a.m3u8", contentType: "text/plain",
			playlist: longMedia + "#EXT-X-PLAYLIST-TYPE:VOD\n", finite: true, want: []string{"HEAD", "GET"}},
		{name: "206 prefix VOD", path: "/demo-a", contentType: "application/octet-stream",
			playlist: longMedia + "#EXT-X-PLAYLIST-TYPE:VOD\n", finite: true, want: []string{"HEAD", rangedGET, "GET"}},
		{name: "200 prefix endlist", path: "/demo-a", contentType: "text/plain", ignoreRange: true,
			playlist: longMedia + "#EXT-X-ENDLIST\n", finite: true, want: []string{"HEAD", rangedGET, "GET"}},
		{name: "long live playlist", path: "/demo-a", contentType: "text/plain",
			playlist: longMedia, want: []string{"HEAD", rangedGET, "GET"}},
		{name: "master probes relative first variant", path: "/demo-a/master.m3u8", contentType: hlsType,
			playlist: "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\ndemo-b.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2\nother.m3u8\n",
			variant:  longMedia + "#EXT-X-ENDLIST\n", finite: true, want: []string{"HEAD", "GET", "GET /demo-a/demo-b.m3u8"}},
		{name: "only one variant hop", path: "/demo-a/master.m3u8", contentType: hlsType,
			playlist: "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\ndemo-b.m3u8\n",
			variant:  "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nother.m3u8\n", want: []string{"HEAD", "GET", "GET /demo-a/demo-b.m3u8"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests := make(chan string, 8)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				request := r.Method
				rangeHeader := r.Header.Get("Range")
				if rangeHeader != "" {
					request += " " + rangeHeader
				}
				if r.URL.Path != tt.path {
					request += " " + r.URL.Path
				}
				requests <- request
				if r.Header.Get("Authorization") != "sample-header" {
					t.Errorf("same-origin request did not keep its headers")
				}
				w.Header().Set("Content-Type", tt.contentType)
				switch {
				case r.URL.Path == "/demo-a/demo-b.m3u8":
					_, _ = io.WriteString(w, tt.variant)
				case r.URL.Path != tt.path:
					http.NotFound(w, r)
				case rangeHeader != "" && !tt.ignoreRange:
					w.Header().Set("Content-Range", "bytes 0-511/"+strconv.Itoa(len(tt.playlist)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, tt.playlist[:512])
				default:
					_, _ = io.WriteString(w, tt.playlist)
				}
			}))
			got := probeHTTPMedia(t.Context(), StreamOptions{
				URL: server.URL + tt.path, Timeout: time.Second, HTTPClient: server.Client(),
				Headers: map[string]string{"Authorization": "sample-header"},
			}).finite
			server.Close()
			close(requests)
			var received []string
			for request := range requests {
				received = append(received, request)
			}
			if got != tt.finite || !reflect.DeepEqual(received, tt.want) {
				t.Errorf("finite=%t, requests %v, want %t and %v", got, received, tt.finite, tt.want)
			}
		})
	}
}

func TestRound29HLSProbeLimitsFullBody(t *testing.T) {
	playlist := "#EXTM3U\n#" + strings.Repeat("demo-a", maxFinitePlaylistProbeBytes/6) + "\n#EXT-X-ENDLIST\n"
	body := &round28ProbeBody{Reader: strings.NewReader(playlist)}
	client := &http.Client{Transport: round28ProbeTransport(func(req *http.Request) (*http.Response, error) {
		var responseBody io.ReadCloser = body
		if req.Method == http.MethodHead {
			responseBody = http.NoBody
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/x-mpegurl"}},
			Body: responseBody, Request: req}, nil
	})}
	if probeHTTPMedia(t.Context(), StreamOptions{URL: "http://127.0.0.1/demo-a", Timeout: time.Second, HTTPClient: client}).finite {
		t.Error("found an end tag beyond the probe limit")
	}
	if got := len(playlist) - body.Len(); got != maxFinitePlaylistProbeBytes || !body.closed {
		t.Errorf("read %d bytes, closed=%t", got, body.closed)
	}
}

func TestRound29CrossOriginHLSVariantDropsCredentials(t *testing.T) {
	variant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, k := range []string{"Authorization", "Cookie", "Proxy-Authorization", "Referer", "Range"} {
			if r.Header.Get(k) != "" {
				t.Errorf("variant received %s", k)
			}
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-ENDLIST\n")
	}))
	defer variant.Close()
	master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n"+variant.URL+"/demo-b.m3u8\n")
	}))
	defer master.Close()

	if !probeHTTPMedia(t.Context(), StreamOptions{
		URL: master.URL + "/demo-a", Timeout: time.Second, Referer: master.URL + "/demo-a",
		Headers: map[string]string{"Authorization": "sample-header", "Cookie": "demo-a=sample-header", "Proxy-Authorization": "sample-header"},
	}).finite {
		t.Error("finite cross-origin variant was missed")
	}
}

func TestRound29LiveCapableMediaNeedsFiniteLength(t *testing.T) {
	for _, contentType := range []string{"video/x-flv", "audio/mpeg", "audio/aac", "audio/ogg", "video/ogg", "application/ogg"} {
		for _, length := range []string{"chunked", "length", "range"} {
			t.Run(contentType+"/"+length, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", contentType)
					switch {
					case length == "length":
						w.Header().Set("Content-Length", "6")
					case length == "range" && r.Method == http.MethodGet:
						w.Header().Set("Content-Range", "bytes 0-5/1024")
						w.WriteHeader(http.StatusPartialContent)
					default:
						w.(http.Flusher).Flush()
					}
					_, _ = io.WriteString(w, "demo-a")
				}))
				defer server.Close()
				got := probeHTTPMedia(t.Context(), StreamOptions{URL: server.URL + "/demo-a", Timeout: time.Second}).finite
				if got != (length != "chunked") {
					t.Errorf("finite=%t for %s response", got, length)
				}
			})
		}
	}
}
