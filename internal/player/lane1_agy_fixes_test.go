package player

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"binggantv/internal/source"
)

// TestHLSPreselectPreservesProxyOnRelayGuardedClient covers a client whose
// transport is already a *relayDialTransport with a configured forward proxy.
// Preselection must reuse that guard instead of rebuilding a restricted-dial
// guard from its proxy-free direct half.
func TestHLSPreselectPreservesProxyOnRelayGuardedClient(t *testing.T) {
	const entry = "http://public.example.invalid/master.m3u8"
	const master = "#EXTM3U\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360\nlow/index.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=2400000,RESOLUTION=1920x1080\nhigh/index.m3u8\n"

	var mu sync.Mutex
	var seen []string
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.String())
		mu.Unlock()
		if r.URL.String() != entry {
			http.Error(w, "unexpected proxy target", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, master)
	}))
	defer proxySrv.Close()

	for _, tc := range []struct {
		name  string
		start func(*RelayServer, context.Context, StreamOptions) (*Session, error)
	}{
		{"http proxy session", func(relay *RelayServer, ctx context.Context, opts StreamOptions) (*Session, error) {
			return relay.StartHTTPProxySession(ctx, opts)
		}},
		{"native proxy session", func(relay *RelayServer, ctx context.Context, opts StreamOptions) (*Session, error) {
			return relay.StartNativeProxySession(ctx, opts)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := NewRelayServer(false)
			defer relay.Close()

			sess, err := tc.start(relay, t.Context(), StreamOptions{
				URL:          entry,
				ProxyURL:     proxySrv.URL,
				HLSPreselect: true,
				PreferredDPI: DPIHigh,
			})
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			defer sess.Stop()

			if want := "http://public.example.invalid/high/index.m3u8"; sess.OriginalURL != want {
				t.Fatalf("OriginalURL = %q, want the preselected high variant %q; preselection did not use the configured proxy", sess.OriginalURL, want)
			}

			mu.Lock()
			requests := append([]string(nil), seen...)
			seen = nil
			mu.Unlock()
			if len(requests) != 1 || requests[0] != "GET "+entry {
				t.Fatalf("forward proxy saw %v, want a single GET of %s", requests, entry)
			}
		})
	}
}

func TestGuardRelayTransportToPublicDialIdempotent(t *testing.T) {
	opts := StreamOptions{URL: "http://public.example.invalid/live.ts"}

	proxyURL, err := url.Parse("http://127.0.0.1:3128")
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxyURL)
	client := &http.Client{Transport: transport}

	guardRelayTransportToPublicDial(client, opts)
	guard, ok := client.Transport.(*relayDialTransport)
	if !ok || guard == nil || guard.policy == nil || guard.direct == nil || guard.proxied == nil {
		t.Fatalf("first wrap = %T, want a relay guard with a proxy policy", client.Transport)
	}
	direct, proxied := guard.direct, guard.proxied

	guardRelayTransportToPublicDial(client, opts)
	again, ok := client.Transport.(*relayDialTransport)
	if !ok || again != guard || again.direct != direct || again.proxied != proxied || again.policy == nil {
		t.Fatalf("second wrap replaced the relay guard with %T; proxy policy would be lost", client.Transport)
	}
	client.CloseIdleConnections()

	// A client already guarded by source.WithRestrictedDialGuard must be left
	// alone as well: unwrapping it would expose only its proxied half.
	restricted := source.WithRestrictedDialGuard(&http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()})
	if restricted == nil || !source.IsRestrictedDialGuarded(restricted) {
		t.Fatal("source restricted-dial guard was not installed")
	}
	before := restricted.Transport
	guardRelayTransportToPublicDial(restricted, opts)
	if restricted.Transport != before {
		t.Fatalf("relay guard wrapped an already restricted-dial-guarded client (%T)", restricted.Transport)
	}
	restricted.CloseIdleConnections()
}

// TestNativeProxyRewritesExtensionlessHLSOnTwoByteRangeProbe covers range
// probes that stop inside the playlist magic ("#E") or inside the UTF-8 BOM.
// A full unranged probe must confirm the manifest; ordinary text must keep the
// original 206 body untouched.
func TestNativeProxyRewritesExtensionlessHLSOnTwoByteRangeProbe(t *testing.T) {
	const manifest = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2.0,\nsegment1.ts\n"
	const notHLS = "#Example file\nThis is not a playlist, just plain text.\n"
	segment := bytes.Repeat([]byte{0x47, 0x1f, 0xff, 0x10}, 47)

	for _, tc := range []struct {
		name         string
		body         string
		wantPlaylist bool
	}{
		{"plain manifest", manifest, true},
		{"utf8 bom manifest", "\xef\xbb\xbf" + manifest, true},
		{"non manifest", notHLS, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/live/segment1.ts" {
					w.Header().Set("Content-Type", "video/mp2t")
					_, _ = w.Write(segment)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				http.ServeContent(w, r, "stream", time.Time{}, bytes.NewReader(body))
			}))
			defer origin.Close()

			relay := NewRelayServer(false)
			defer relay.Close()

			sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
				URL:                origin.URL + "/live/stream",
				DisableSystemProxy: true,
				HTTPClient:         origin.Client(),
			})
			if err != nil {
				t.Fatalf("StartNativeProxySession: %v", err)
			}
			defer sess.Stop()

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", "bytes=0-1")
			resp, err := origin.Client().Do(req)
			if err != nil {
				t.Fatalf("two-byte range probe: %v", err)
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read relay response: %v", err)
			}

			if !tc.wantPlaylist {
				if resp.StatusCode != http.StatusPartialContent || string(got) != "#E" {
					t.Fatalf("non-HLS short range = HTTP %d %q, want 206 %q", resp.StatusCode, got, "#E")
				}
				if cr := resp.Header.Get("Content-Range"); !strings.HasPrefix(cr, "bytes 0-1/") {
					t.Fatalf("non-HLS Content-Range = %q, want the original 206 range", cr)
				}
				return
			}

			if resp.StatusCode != http.StatusOK || !strings.Contains(string(got), "#EXTM3U") {
				t.Fatalf("extensionless playlist short range = HTTP %d %q, want a rewritten 200 manifest", resp.StatusCode, got)
			}
			if strings.Contains(string(got), "segment1.ts\n") || !strings.Contains(string(got), "/proxy/"+sess.ID+"/") {
				t.Fatalf("manifest was not rewritten through the relay:\n%s", got)
			}

			segmentURL := nativeProxyPlaylistURI(t, string(got), sess.LocalURL)
			segResp, segBody := nativeProxyGet(t, origin.Client(), segmentURL)
			if segResp.StatusCode != http.StatusOK || !bytes.Equal(segBody, segment) {
				t.Fatalf("rewritten segment = HTTP %d, %d bytes, want 200 and %d bytes", segResp.StatusCode, len(segBody), len(segment))
			}
		})
	}
}

func TestScopeRTSPRedirectPreservesSameOriginCredentialsAndStripsCrossOrigin(t *testing.T) {
	headers := map[string]string{
		"Authorization": "Bearer secret",
		"Cookie":        "session=secret",
		"X-Provider":    "provider-token",
		"User-Agent":    "Kankan/1.0",
	}
	opts := StreamOptions{Headers: headers, Referer: "rtsp://cam.example/watch?token=secret"}

	for _, tc := range []struct {
		name, orig, redir, wantURL string
	}{
		{"same-origin relative", "rtsp://cam.example:554/live/main", "/live/backup", "rtsp://cam.example:554/live/backup"},
		{"same-origin explicit default port", "rtsp://cam.example:554/live/main", "rtsp://cam.example/live/backup", "rtsp://cam.example/live/backup"},
		{"same-origin omitted default port", "rtsp://cam.example/live/main", "rtsp://cam.example:554/live/backup", "rtsp://cam.example:554/live/backup"},
		{"same-origin userinfo", "rtsp://user:pass@cam.example/live/main", "rtsp://user:pass@cam.example/live/backup", "rtsp://user:pass@cam.example/live/backup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := scopeRTSPRedirect(tc.orig, tc.redir, opts)
			if scope.Refused {
				t.Fatalf("same-origin redirect was refused: %+v", scope)
			}
			if scope.URL != tc.wantURL {
				t.Fatalf("URL = %q, want %q", scope.URL, tc.wantURL)
			}
			if scope.Referer != opts.Referer {
				t.Fatalf("same-origin Referer = %q, want %q", scope.Referer, opts.Referer)
			}
			for name, want := range headers {
				if got := scope.Headers[name]; got != want {
					t.Fatalf("same-origin header %s = %q, want %q", name, got, want)
				}
			}
		})
	}

	for _, tc := range []struct {
		name, orig, redir, wantURL string
	}{
		{"cross-host", "rtsp://cam.example:554/live", "rtsp://other.example/live", "rtsp://other.example/live"},
		{"cross-port", "rtsp://cam.example:554/live", "rtsp://cam.example:8554/live", "rtsp://cam.example:8554/live"},
		{"cross-scheme", "rtsp://cam.example/live", "rtmp://cam.example/live", "rtmp://cam.example/live"},
		{"cross-origin userinfo", "rtsp://cam.example/live", "rtsp://user:pass@other.example/live", "rtsp://other.example/live"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := scopeRTSPRedirect(tc.orig, tc.redir, opts)
			if scope.Refused {
				t.Fatalf("cross-origin redirect was refused: %+v", scope)
			}
			if scope.URL != tc.wantURL {
				t.Fatalf("URL = %q, want %q", scope.URL, tc.wantURL)
			}
			if scope.Referer != "" {
				t.Fatalf("cross-origin Referer = %q, want it stripped", scope.Referer)
			}
			for _, name := range []string{"Authorization", "Cookie", "X-Provider"} {
				if value, ok := scope.Headers[name]; ok {
					t.Fatalf("cross-origin redirect leaked %s = %q", name, value)
				}
			}
			if got := scope.Headers["User-Agent"]; got != "Kankan/1.0" {
				t.Fatalf("cross-origin User-Agent = %q, want it preserved", got)
			}
		})
	}
}

// TestNativeProxyKeepsRangeBodyWhenProbeDoesNotConfirmPlaylist guards the
// original 206 prefix against the unranged probe: when the probe carries
// different non-HLS bytes, or fails mid-read, the relayed range body must stay
// byte-for-byte the ranged response.
func TestNativeProxyKeepsRangeBodyWhenProbeDoesNotConfirmPlaylist(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe func(http.ResponseWriter)
	}{
		{
			name: "different non-HLS bytes",
			probe: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = io.WriteString(w, "NOPE_DIFFERENT_BYTES")
			},
		},
		{
			name: "non-token EXTM3Ufoo prefix",
			probe: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = io.WriteString(w, "#EXTM3Ufoo\nnot a playlist\n")
			},
		},
		{
			name: "partial 200 with Content-Range",
			probe: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Range", "bytes 0-19/200")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:4,\n")
			},
		},
		{
			name: "probe read error after valid HLS header",
			probe: func(w http.ResponseWriter) {
				hijacker, ok := w.(http.Hijacker)
				if !ok {
					http.Error(w, "origin does not support hijacking", http.StatusInternalServerError)
					return
				}
				conn, buf, err := hijacker.Hijack()
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				// Send a valid #EXTM3U header, declare more bytes than sent, then
				// hang up so readPrefix returns an unexpected EOF with a valid header.
				_, _ = io.WriteString(buf, "HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Length: 100\r\nConnection: close\r\n\r\n#EXTM3U\n")
				_ = buf.Flush()
				_ = conn.Close()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == "" {
					tc.probe(w)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Range", "bytes 0-1/2")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, "#E")
			}))
			defer origin.Close()

			relay := NewRelayServer(false)
			defer relay.Close()

			sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
				URL:                origin.URL + "/live/stream",
				DisableSystemProxy: true,
				HTTPClient:         origin.Client(),
			})
			if err != nil {
				t.Fatalf("StartNativeProxySession: %v", err)
			}
			defer sess.Stop()

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", "bytes=0-1")
			resp, err := origin.Client().Do(req)
			if err != nil {
				t.Fatalf("range request: %v", err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read relay response: %v", err)
			}
			if resp.StatusCode != http.StatusPartialContent || string(body) != "#E" {
				t.Fatalf("range response = HTTP %d %q, want 206 %q", resp.StatusCode, body, "#E")
			}
			if cr := resp.Header.Get("Content-Range"); cr != "bytes 0-1/2" {
				t.Fatalf("Content-Range = %q, want the original range", cr)
			}
		})
	}
}

// TestScopeRTSPRedirectPreservesSameOriginURLCredentials covers absolute
// same-origin Locations that omit the userinfo carried by the original input
// URL, while cross-origin and explicitly credentialed redirects are unchanged.
func TestScopeRTSPRedirectPreservesSameOriginURLCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, orig, redir, wantURL string
	}{
		{
			name:    "same-origin absolute without userinfo",
			orig:    "rtsp://user:pass@cam.example:554/live",
			redir:   "rtsp://cam.example/live2",
			wantURL: "rtsp://user:pass@cam.example/live2",
		},
		{
			name:    "same-origin explicit userinfo wins",
			orig:    "rtsp://user:pass@cam.example:554/live",
			redir:   "rtsp://user:other@cam.example/live2",
			wantURL: "rtsp://user:other@cam.example/live2",
		},
		{
			name:    "cross-origin drops userinfo",
			orig:    "rtsp://user:pass@cam.example:554/live",
			redir:   "rtsp://other.example/live2",
			wantURL: "rtsp://other.example/live2",
		},
		{
			name:    "trailing-dot DNS root is distinct origin and drops userinfo",
			orig:    "rtsp://user:pass@cam.example:554/live",
			redir:   "rtsp://cam.example./live2",
			wantURL: "rtsp://cam.example./live2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := scopeRTSPRedirect(tc.orig, tc.redir, StreamOptions{})
			if scope.Refused {
				t.Fatalf("redirect was refused: %+v", scope)
			}
			if scope.URL != tc.wantURL {
				t.Fatalf("URL = %q, want %q", scope.URL, tc.wantURL)
			}
			got, err := url.Parse(scope.URL)
			if err != nil {
				t.Fatalf("parse relocated URL: %v", err)
			}
			want, err := url.Parse(tc.wantURL)
			if err != nil {
				t.Fatalf("parse expected URL: %v", err)
			}
			if (got.User == nil) != (want.User == nil) || (got.User != nil && got.User.String() != want.User.String()) {
				t.Fatalf("userinfo = %v, want %v", got.User, want.User)
			}
		})
	}
}

// mp4TestBox builds an ISO BMFF box with a 32-bit size field.
func mp4TestBox(kind string, payload []byte) []byte {
	box := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(box[:4], uint32(len(box)))
	copy(box[4:8], kind)
	copy(box[8:], payload)
	return box
}

// mp4TestTruncatedLargeBox builds the 12-byte beginning of a box whose 32-bit
// size is 1 (largesize follows) but whose 64-bit size field is cut short.
func mp4TestTruncatedLargeBox(kind string) []byte {
	box := make([]byte, 12)
	binary.BigEndian.PutUint32(box[:4], 1)
	copy(box[4:8], kind)
	binary.BigEndian.PutUint32(box[8:12], 0x40)
	return box
}

func mp4TestVideoTrack() []byte {
	hdlrPayload := make([]byte, 24)
	copy(hdlrPayload[8:12], "vide")
	return mp4TestBox("trak", mp4TestBox("mdia", mp4TestBox("hdlr", hdlrPayload)))
}

func mp4TestProbeMedia(t *testing.T, moovPayload []byte) mp4Media {
	t.Helper()
	data := append(mp4TestBox("ftyp", []byte("isomisom")), mp4TestBox("moov", moovPayload)...)
	p := mediaPrefix{data: data, rest: strings.NewReader("")}
	media := probeMP4Media(&p)
	if p.err != nil {
		t.Fatalf("probe error: %v", p.err)
	}
	return media
}

// TestProbeMP4DoesNotOverreadOnTruncatedLargeBoxHeaderInTrack ensures a
// truncated 64-bit box header inside one track consumes only its own remaining
// bytes, so the following video track is still parsed.
func TestProbeMP4DoesNotOverreadOnTruncatedLargeBoxHeaderInTrack(t *testing.T) {
	t.Run("track children", func(t *testing.T) {
		moov := append(mp4TestBox("trak", mp4TestTruncatedLargeBox("opqa")), mp4TestVideoTrack()...)
		media := mp4TestProbeMedia(t, moov)
		if !media.hasVideo {
			t.Fatal("video track after a truncated large-size child was not detected")
		}
	})

	t.Run("sample descriptions", func(t *testing.T) {
		stsdPayload := make([]byte, 8)
		binary.BigEndian.PutUint32(stsdPayload[4:8], 1) // one sample description entry
		stsdPayload = append(stsdPayload, mp4TestTruncatedLargeBox("avc1")...)
		track := mp4TestBox("trak", mp4TestBox("mdia", mp4TestBox("minf", mp4TestBox("stbl", mp4TestBox("stsd", stsdPayload)))))
		moov := append(track, mp4TestVideoTrack()...)
		media := mp4TestProbeMedia(t, moov)
		if !media.hasVideo {
			t.Fatal("video track after a truncated large-size sample description was not detected")
		}
	})
}
