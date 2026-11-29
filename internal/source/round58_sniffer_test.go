package source

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"golang.org/x/text/encoding/simplifiedchinese"
)

const (
	sniffTestM3UList = "#EXTM3U\n" +
		"#EXTINF:-1 tvg-id=\"cctv1\" tvg-name=\"CCTV-1\" group-title=\"央视\",CCTV-1 综合\n" +
		"http://example.com/live/1.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"cctv2\" group-title=\"央视\",CCTV-2 财经\n" +
		"http://example.com/live/2.ts\n"

	sniffTestTXTList = "CCTV-1,http://example.com/live/1.m3u8\n" +
		"CCTV-2,rtsp://example.com/live/2\n"

	sniffTestMediaPlaylist = "#EXTM3U\n" +
		"#EXT-X-VERSION:3\n" +
		"#EXT-X-TARGETDURATION:6\n" +
		"#EXT-X-MEDIA-SEQUENCE:12\n" +
		"#EXTINF:6.000,\n" +
		"seg-1.ts\n" +
		"#EXTINF:6.000,\n" +
		"seg-2.ts\n"

	sniffTestMasterPlaylist = "#EXTM3U\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=1280000,RESOLUTION=640x360\n" +
		"low/index.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=2560000,RESOLUTION=1280x720\n" +
		"high/index.m3u8\n"
)

func sniffTestTSBytes() []byte {
	buf := make([]byte, 188*4)
	for i := 0; i < 4; i++ {
		buf[i*188] = 0x47
		// Fill with printable filler so only the sync bytes are special.
		for j := 1; j < 188; j++ {
			buf[i*188+j] = 'a'
		}
	}
	return buf
}

func utf16LEWithBOM(s string) []byte {
	return append([]byte{0xFF, 0xFE}, utf16LEBytes(s)...)
}

func utf16LEBytes(s string) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 0, len(units)*2)
	for _, unit := range units {
		out = append(out, byte(unit), byte(unit>>8))
	}
	return out
}

func TestRound58DetectURLRTSPSScheme(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want URLKind
	}{
		{"rtsps", "rtsps://camera.example.com:322/live/main", URLKindSingleChannel},
		{"rtsps uppercase scheme", "RTSPS://camera.example.com/live/main", URLKindSingleChannel},
		{"rtsp", "rtsp://192.168.1.2/live/ch1", URLKindSingleChannel},
		{"rtmp", "rtmp://example.com/live/stream", URLKindSingleChannel},
		{"rtmps", "rtmps://example.com/live/stream", URLKindSingleChannel},
		{"rtp", "rtp://239.0.0.1:1234", URLKindSingleChannel},
		{"udp", "udp://@239.0.0.1:1234", URLKindSingleChannel},
		{"hls single stream", "https://iptv.example.com/live/ch1.m3u8", URLKindSingleChannel},
		{"plain m3u list", "https://iptv.example.com/list.m3u", URLKindRemote},
		{"xtream list", "http://panel.example:8080/get.php?username=alice&password=secret", URLKindXtreamList},
		{"xtream channel", "http://panel.example:8080/live/alice/secret/42.ts", URLKindXtreamChannel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectURL(tc.raw); got.Kind != tc.want {
				t.Fatalf("DetectURL(%q).Kind = %q, want %q", tc.raw, got.Kind, tc.want)
			}
		})
	}

	det := DetectURL("rtsps://camera.example.com:322/live/main")
	if det.Title != "main" {
		t.Fatalf("rtsps title = %q, want %q", det.Title, "main")
	}
}

func TestRound58ClassifyPrefix(t *testing.T) {
	gbkTXTList, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("央视一套,http://example.com/live/1.m3u8\n"))
	if err != nil {
		t.Fatalf("encode GBK fixture: %v", err)
	}

	cases := []struct {
		name          string
		contentType   string
		prefix        []byte
		wantKind      SniffOutcomeKind
		wantCacheable bool
	}{
		{"m3u iptv list", "audio/x-mpegurl", []byte(sniffTestM3UList), SniffOutcomePlaylist, true},
		{"m3u iptv list with BOM and leading blank lines", "text/plain", append([]byte{0xEF, 0xBB, 0xBF}, []byte("\n  "+sniffTestM3UList)...), SniffOutcomePlaylist, true},
		{"m3u list with html mime", "text/html", []byte(sniffTestM3UList), SniffOutcomePlaylist, true},
		{"txt list", "text/plain; charset=utf-8", []byte(sniffTestTXTList), SniffOutcomePlaylist, true},
		{"txt list uppercase scheme", "text/plain", []byte("CCTV,HTTP://example.com/live/1.m3u8\n"), SniffOutcomePlaylist, true},
		{"txt list gbk", "text/plain", gbkTXTList, SniffOutcomePlaylist, true},
		{"txt list utf16le", "text/plain", utf16LEWithBOM(sniffTestTXTList), SniffOutcomePlaylist, true},
		{"txt list utf16le without bom", "text/plain", utf16LEBytes(sniffTestTXTList), SniffOutcomePlaylist, true},
		{"m3u list utf16le", "text/plain", utf16LEWithBOM(sniffTestM3UList), SniffOutcomePlaylist, true},
		{"hls media playlist", "application/vnd.apple.mpegurl", []byte(sniffTestMediaPlaylist), SniffOutcomeSingleStream, true},
		{"hls master playlist", "application/vnd.apple.mpegurl", []byte(sniffTestMasterPlaylist), SniffOutcomeSingleStream, true},
		{"hls media playlist with text mime", "text/plain", []byte(sniffTestMediaPlaylist), SniffOutcomeSingleStream, true},
		{"mpeg-ts bytes as octet-stream", "application/octet-stream", sniffTestTSBytes(), SniffOutcomeSingleStream, true},
		{"video mp2t text-ish", "video/mp2t", []byte("freebytes-not-a-list"), SniffOutcomeSingleStream, true},
		{"audio aac", "audio/aac", []byte{0xFF, 0xF1, 0x50, 0x80}, SniffOutcomeSingleStream, true},
		{"flv magic", "application/octet-stream", []byte("FLV\x01\x05\x00\x00\x00\x09"), SniffOutcomeSingleStream, true},
		{"mpegurl without body markers", "application/x-mpegURL", []byte("freebytes"), SniffOutcomeSingleStream, true},
		{"single stream url body", "text/plain", []byte("https://cdn.example.com/live/abc.m3u8"), SniffOutcomeSingleStream, true},
		{"html doctype", "text/html; charset=utf-8", []byte("<!DOCTYPE html><html><body>404</body></html>"), SniffOutcomeRejected, true},
		{"html without doctype", "", []byte("<html>\n<head><title>登录</title></head></html>"), SniffOutcomeRejected, true},
		{"html mime only", "text/html", []byte("please login"), SniffOutcomeRejected, true},
		{"json error", "application/json", []byte(`{"code":401,"msg":"expired"}`), SniffOutcomeRejected, true},
		{"json without mime", "text/plain", []byte(`  {"error":"bad token"}`), SniffOutcomeRejected, true},
		{"json array", "text/plain", []byte(`[{"name":"a"}]`), SniffOutcomeRejected, true},
		{"empty body", "text/plain", nil, SniffOutcomeRejected, true},
		{"whitespace body", "text/plain", []byte(" \r\n\t "), SniffOutcomeRejected, true},
		{"unrecognized text", "text/plain", []byte("hello world, this is not a playlist"), SniffOutcomeRejected, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := ClassifyPrefix(tc.contentType, tc.prefix)
			if out.Kind != tc.wantKind {
				t.Fatalf("ClassifyPrefix(%q, %q).Kind = %q, want %q (detail %q)",
					tc.contentType, truncateSniffFixture(tc.prefix), out.Kind, tc.wantKind, out.Detail)
			}
			if out.Cacheable != tc.wantCacheable {
				t.Fatalf("ClassifyPrefix(%q, %q).Cacheable = %v, want %v",
					tc.contentType, truncateSniffFixture(tc.prefix), out.Cacheable, tc.wantCacheable)
			}
			if out.Detail == "" {
				t.Fatalf("ClassifyPrefix(%q, %q) returned an empty Detail", tc.contentType, truncateSniffFixture(tc.prefix))
			}
			if out.StatusCode != 0 {
				t.Fatalf("ClassifyPrefix must not invent a status code, got %d", out.StatusCode)
			}
		})
	}
}

func truncateSniffFixture(b []byte) string {
	if len(b) > 48 {
		return string(b[:48]) + "..."
	}
	return string(b)
}

func TestRound58ClassifyPrefixDoesNotMutateInput(t *testing.T) {
	prefix := []byte(sniffTestM3UList)
	before := string(prefix)
	_ = ClassifyPrefix("audio/x-mpegurl", prefix)
	if string(prefix) != before {
		t.Fatal("ClassifyPrefix mutated its input prefix")
	}
}

func TestRound58SniffLive(t *testing.T) {
	var hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/iptv.m3u", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "audio/x-mpegurl")
		_, _ = io.WriteString(w, sniffTestM3UList)
	})
	mux.HandleFunc("/hls/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, sniffTestMasterPlaylist)
	})
	mux.HandleFunc("/hls/media.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, sniffTestMediaPlaylist)
	})
	mux.HandleFunc("/list.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, sniffTestTXTList)
	})
	mux.HandleFunc("/live.ts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(sniffTestTSBytes())
	})
	mux.HandleFunc("/index.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<!DOCTYPE html><html><body>login required</body></html>")
	})
	mux.HandleFunc("/error.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":403,"msg":"expired"}`)
	})
	mux.HandleFunc("/empty", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	mux.HandleFunc("/gone", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
	})
	mux.HandleFunc("/unavailable", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	mux.HandleFunc("/rate-limited", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	})
	mux.HandleFunc("/gzip.m3u", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/x-mpegurl")
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_, _ = io.WriteString(gz, sniffTestM3UList)
		_ = gz.Close()
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	s := NewPlaylistSniffer(srv.Client())

	cases := []struct {
		name       string
		path       string
		headers    map[string]string
		wantKind   SniffOutcomeKind
		wantStatus int
		wantCache  bool
	}{
		{"m3u list", "/iptv.m3u", nil, SniffOutcomePlaylist, 200, true},
		{"txt list", "/list.txt", nil, SniffOutcomePlaylist, 200, true},
		{"hls master", "/hls/master.m3u8", nil, SniffOutcomeSingleStream, 200, true},
		{"hls media", "/hls/media.m3u8", nil, SniffOutcomeSingleStream, 200, true},
		{"mpeg-ts", "/live.ts", nil, SniffOutcomeSingleStream, 200, true},
		{"html page 200", "/index.html", nil, SniffOutcomeRejected, 200, true},
		{"json error 200", "/error.json", nil, SniffOutcomeRejected, 200, true},
		{"empty body", "/empty", nil, SniffOutcomeRejected, 200, true},
		{"404", "/missing", nil, SniffOutcomeRejected, 404, true},
		{"410", "/gone", nil, SniffOutcomeRejected, 410, true},
		{"503", "/unavailable", nil, SniffOutcomeRejected, 503, false},
		{"429", "/rate-limited", nil, SniffOutcomeRejected, 429, false},
		{"explicit gzip", "/gzip.m3u", map[string]string{"Accept-Encoding": "gzip"}, SniffOutcomePlaylist, 200, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := s.Sniff(context.Background(), srv.URL+tc.path, tc.headers, "")
			if out.Kind != tc.wantKind {
				t.Fatalf("Sniff(%s).Kind = %q, want %q (detail %q)", tc.path, out.Kind, tc.wantKind, out.Detail)
			}
			if out.StatusCode != tc.wantStatus {
				t.Fatalf("Sniff(%s).StatusCode = %d, want %d", tc.path, out.StatusCode, tc.wantStatus)
			}
			if out.Cacheable != tc.wantCache {
				t.Fatalf("Sniff(%s).Cacheable = %v, want %v", tc.path, out.Cacheable, tc.wantCache)
			}
			if out.Detail == "" {
				t.Fatalf("Sniff(%s) returned an empty Detail", tc.path)
			}
		})
	}

	if hits.Load() == 0 {
		t.Fatal("the M3U handler was never called")
	}
}

func TestRound58SniffCacheHitAndTTLExpiry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	s := NewPlaylistSniffer(srv.Client())
	var nowMu sync.Mutex
	now := time.Unix(1_700_000_000, 0)
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}
	s.nowFn = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	target := srv.URL + "/expired.m3u"
	first := s.Sniff(context.Background(), target, nil, "")
	if first.Kind != SniffOutcomeRejected || !first.Cacheable || first.StatusCode != http.StatusNotFound {
		t.Fatalf("first sniff = %+v, want a cacheable 404 rejection", first)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits after first sniff = %d, want 1", hits.Load())
	}

	second := s.Sniff(context.Background(), target, nil, "")
	if second != first {
		t.Fatalf("cached outcome = %+v, want identical %+v", second, first)
	}
	if hits.Load() != 1 {
		t.Fatalf("cache hit refetched: hits = %d, want 1", hits.Load())
	}

	advance(sniffCacheTTL - time.Second)
	_ = s.Sniff(context.Background(), target, nil, "")
	if hits.Load() != 1 {
		t.Fatalf("outcome expired too early: hits = %d, want 1", hits.Load())
	}

	advance(2 * time.Second)
	_ = s.Sniff(context.Background(), target, nil, "")
	if hits.Load() != 2 {
		t.Fatalf("expired outcome was not refetched: hits = %d, want 2", hits.Load())
	}

	s.ClearCache()
	_ = s.Sniff(context.Background(), target, nil, "")
	if hits.Load() != 3 {
		t.Fatalf("ClearCache did not clear entries: hits = %d, want 3", hits.Load())
	}
}

func TestRound58SniffTransientFailureNotCached(t *testing.T) {
	var hits atomic.Int32
	var unhealthy atomic.Bool
	unhealthy.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if unhealthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, sniffTestTXTList)
	}))
	defer srv.Close()

	s := NewPlaylistSniffer(srv.Client())
	target := srv.URL + "/flaky.txt"

	first := s.Sniff(context.Background(), target, nil, "")
	if first.Kind != SniffOutcomeRejected || first.Cacheable {
		t.Fatalf("503 sniff = %+v, want a non-cacheable rejection", first)
	}

	unhealthy.Store(false)
	second := s.Sniff(context.Background(), target, nil, "")
	if second.Kind != SniffOutcomePlaylist {
		t.Fatalf("second sniff = %+v, want playlist after recovery", second)
	}
	if hits.Load() != 2 {
		t.Fatalf("transient rejection was cached: hits = %d, want 2", hits.Load())
	}
}

func TestRound58SniffCacheBounded(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	s := NewPlaylistSniffer(srv.Client())
	total := sniffCacheMaxEntries + 24
	for i := 0; i < total; i++ {
		out := s.Sniff(context.Background(), fmt.Sprintf("%s/cache/%03d.m3u", srv.URL, i), nil, "")
		if out.Kind != SniffOutcomeRejected {
			t.Fatalf("sniff %d = %+v, want rejection", i, out)
		}
	}
	s.mu.Lock()
	size := len(s.entries)
	s.mu.Unlock()
	if size > sniffCacheMaxEntries {
		t.Fatalf("cache holds %d entries, want at most %d", size, sniffCacheMaxEntries)
	}
	if size != sniffCacheMaxEntries {
		t.Fatalf("cache holds %d entries, want exactly %d", size, sniffCacheMaxEntries)
	}
	if hits.Load() != int32(total) {
		t.Fatalf("hits = %d, want %d", hits.Load(), total)
	}
}

func TestRound58SniffCacheCredentialScoping(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, sniffTestTXTList)
	}))
	defer srv.Close()

	s := NewPlaylistSniffer(srv.Client())
	target := srv.URL + "/secure.txt"
	authHeaders := map[string]string{"Authorization": "Bearer secret-token"}

	_ = s.Sniff(context.Background(), target, authHeaders, "")
	_ = s.Sniff(context.Background(), target, authHeaders, "")
	if hits.Load() != 2 {
		t.Fatalf("credential requests were cached: hits = %d, want 2", hits.Load())
	}

	// A URL cached from a header-free request must not be served to a request
	// that carries credentials.
	_ = s.Sniff(context.Background(), target, nil, "")
	cachedHits := hits.Load()
	out := s.Sniff(context.Background(), target, authHeaders, "")
	if out.Kind != SniffOutcomePlaylist || hits.Load() != cachedHits+1 {
		t.Fatalf("credential request served from URL cache: hits = %d (before %d), outcome = %+v",
			hits.Load(), cachedHits, out)
	}

	// Non-credential headers still participate in the URL cache.
	safeTarget := srv.URL + "/safe.txt"
	safeHeaders := map[string]string{"Accept-Language": "zh-CN"}
	_ = s.Sniff(context.Background(), safeTarget, safeHeaders, "")
	before := hits.Load()
	_ = s.Sniff(context.Background(), safeTarget, safeHeaders, "")
	if hits.Load() != before {
		t.Fatalf("safe-header requests missed the cache: hits = %d, want %d", hits.Load(), before)
	}
}

func TestRound58SniffPrefixCap(t *testing.T) {
	body := &endlessSniffBody{}
	client := &http.Client{Transport: sniffRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": []string{"video/mp2t"}},
			Body:       body,
			Request:    req,
		}, nil
	})}
	s := NewPlaylistSniffer(client)

	out := s.Sniff(context.Background(), "https://cdn.example.com/live/endless.ts", nil, "")
	if out.Kind != SniffOutcomeSingleStream {
		t.Fatalf("endless stream = %+v, want single_stream", out)
	}
	if body.served != maxSniffPrefixBytes {
		t.Fatalf("sniffer read %d bytes of a huge stream, want exactly %d", body.served, maxSniffPrefixBytes)
	}
}

type sniffRoundTripFunc func(*http.Request) (*http.Response, error)

func (f sniffRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// endlessSniffBody emulates a never-ending MPEG-TS stream.
type endlessSniffBody struct {
	served int
}

func (b *endlessSniffBody) Read(p []byte) (int, error) {
	for i := 0; i < len(p); i++ {
		if i%188 == 0 {
			p[i] = 0x47
		} else {
			p[i] = 'a'
		}
	}
	b.served += len(p)
	return len(p), nil
}

func (b *endlessSniffBody) Close() error { return nil }

func TestRound58SniffCrossOriginRedirectStripsCredentials(t *testing.T) {
	type capturedHeaders struct {
		authorization  string
		apiKey         string
		cookie         string
		userAgent      string
		acceptLanguage string
	}
	var got capturedHeaders
	var mu sync.Mutex
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = capturedHeaders{
			authorization:  r.Header.Get("Authorization"),
			apiKey:         r.Header.Get("X-Api-Key"),
			cookie:         r.Header.Get("Cookie"),
			userAgent:      r.Header.Get("User-Agent"),
			acceptLanguage: r.Header.Get("Accept-Language"),
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, sniffTestTXTList)
	}))
	defer backend.Close()

	var redirected atomic.Bool
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/final" {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, sniffTestTXTList)
			return
		}
		redirected.Store(true)
		http.Redirect(w, r, backend.URL+"/final", http.StatusFound)
	}))
	defer front.Close()

	s := NewPlaylistSniffer(front.Client())
	out := s.Sniff(context.Background(), front.URL+"/start", map[string]string{
		"Authorization":   "Bearer sniff-test-token",
		"X-Api-Key":       "top-secret-key",
		"Cookie":          "sid=session",
		"Accept-Language": "zh-CN",
	}, "SniffBot/1.0")

	if !redirected.Load() {
		t.Fatal("the front server never issued the cross-origin redirect")
	}
	if out.Kind != SniffOutcomePlaylist {
		t.Fatalf("redirected sniff = %+v, want playlist", out)
	}
	mu.Lock()
	seen := got
	mu.Unlock()
	if seen.authorization != "" {
		t.Fatalf("cross-origin redirect leaked Authorization %q", seen.authorization)
	}
	if seen.apiKey != "" {
		t.Fatalf("cross-origin redirect leaked X-Api-Key %q", seen.apiKey)
	}
	if seen.cookie != "" {
		t.Fatalf("cross-origin redirect leaked Cookie %q", seen.cookie)
	}
	if seen.userAgent != "SniffBot/1.0" {
		t.Fatalf("User-Agent = %q, want the fallback UA", seen.userAgent)
	}
	if seen.acceptLanguage != "zh-CN" {
		t.Fatalf("safe header Accept-Language = %q, want it forwarded", seen.acceptLanguage)
	}
}

func TestRound58SniffSameOriginRedirectKeepsCredentials(t *testing.T) {
	var seenAuth atomic.Value
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/final", http.StatusFound)
	})
	mux.HandleFunc("/final", func(w http.ResponseWriter, r *http.Request) {
		seenAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, sniffTestTXTList)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	s := NewPlaylistSniffer(srv.Client())
	out := s.Sniff(context.Background(), srv.URL+"/start", map[string]string{
		"Authorization": "Bearer same-origin-token",
	}, "")
	if out.Kind != SniffOutcomePlaylist {
		t.Fatalf("same-origin redirected sniff = %+v, want playlist", out)
	}
	value, _ := seenAuth.Load().(string)
	if value != "Bearer same-origin-token" {
		t.Fatalf("same-origin redirect dropped Authorization: %q", value)
	}
}

func TestRound58SniffNilAndInvalidInput(t *testing.T) {
	var s *PlaylistSniffer
	if out := s.Sniff(context.Background(), "", nil, ""); out.Kind != SniffOutcomeRejected || !out.Cacheable {
		t.Fatalf("empty URL outcome = %+v, want cacheable rejection", out)
	}
	if out := s.Sniff(context.Background(), "rtsps://camera.example.com/live/main", nil, ""); out.Kind != SniffOutcomeRejected {
		t.Fatalf("rtsps outcome = %+v, want rejection", out)
	}
	if out := s.Sniff(context.Background(), "http://", nil, ""); out.Kind != SniffOutcomeRejected {
		t.Fatalf("hostless URL outcome = %+v, want rejection", out)
	}
	s.ClearCache() // nil receiver must be safe.

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, sniffTestTXTList)
	}))
	defer srv.Close()

	out := s.Sniff(context.Background(), srv.URL+"/list.txt", nil, "")
	if out.Kind != SniffOutcomePlaylist {
		t.Fatalf("nil sniffer outcome = %+v, want playlist", out)
	}
}

func TestRound58SniffConcurrentUse(t *testing.T) {
	var hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/iptv.m3u", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "audio/x-mpegurl")
		_, _ = io.WriteString(w, sniffTestM3UList)
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	s := NewPlaylistSniffer(srv.Client())
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 12; j++ {
				path := "/iptv.m3u"
				want := SniffOutcomePlaylist
				if (i+j)%3 == 0 {
					path = "/missing"
					want = SniffOutcomeRejected
				}
				out := s.Sniff(context.Background(), srv.URL+path, nil, "")
				if out.Kind != want {
					t.Errorf("goroutine %d iteration %d: kind = %q, want %q", i, j, out.Kind, want)
					return
				}
				if j%4 == 0 {
					s.ClearCache()
				}
			}
		}(i)
	}
	wg.Wait()
	if hits.Load() == 0 {
		t.Fatal("server was never hit")
	}
}
