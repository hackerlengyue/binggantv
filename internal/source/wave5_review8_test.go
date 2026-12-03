package source

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// review8VariantPlaylist builds a media playlist whose segment URLs use the
// given directory so a restarted timeline can serve different identities at
// the same media sequences.
func review8VariantPlaylist(dir string, sequence uint64, count int) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", sequence)
	for i := range count {
		fmt.Fprintf(&b, "#EXTINF:2,\n%s/%d.ts\n", dir, sequence+uint64(i))
	}
	return b.String()
}

// TestWave5Review8HLSRestartConfirmsUnderRegistryPressure is the P2 regression:
// a full registry rejected every restarted reload, and the rejected commit
// discarded the restart observation, so the next reload could never confirm
// the reset and the obsolete window stayed pinned forever.
func TestWave5Review8HLSRestartConfirmsUnderRegistryPressure(t *testing.T) {
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/live/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	owner := registry.RegisterRoot(base.String(), HLSVariables{})
	commit := func(body string, fetchSeq uint64) (string, error) {
		t.Helper()
		return rewriteSameOriginProxyPlaylistWithFetchSeq(body, base, HLSVariables{}, &registry, true, owner, fetchSeq)
	}

	if _, err := commit(review6VariantPlaylist(10000, 8191), 2); err != nil {
		t.Fatalf("fill the registry: %v", err)
	}
	generation, ok := registry.generations[owner]
	if !ok || generation.windowStart != 10000 || len(generation.segments) != 8191 {
		t.Fatalf("initial generation = start %d runs %d, want the 10,000..18,190 window", generation.windowStart, len(generation.segments))
	}
	if len(registry.targets) != maxHLSProxyTargets {
		t.Fatalf("registry holds %d targets, want it filled to %d", len(registry.targets), maxHLSProxyTargets)
	}

	// The first restarted reload cannot fit next to the obsolete window, but
	// it must still record the observation so the next reload can confirm.
	if _, err := commit(review6VariantPlaylist(0, 2), 3); !errors.Is(err, ErrHLSProxyBudgetExceeded) {
		t.Fatalf("first restarted reload error = %v, want ErrHLSProxyBudgetExceeded", err)
	}
	body, err := commit(review6VariantPlaylist(5, 2), 4)
	if err != nil {
		t.Fatalf("restart confirmation reload: %v", err)
	}
	generation, ok = registry.generations[owner]
	if !ok {
		t.Fatal("variant generation missing after the confirmed restart")
	}
	if generation.windowStart != 5 || generation.windowEnd != 6 || len(generation.segments) != 2 {
		t.Fatalf("restarted window = start %d end %d runs %d, want the 5..6 two-run window", generation.windowStart, generation.windowEnd, len(generation.segments))
	}
	tokens := review6PlainTokens(body)
	if len(tokens) != 2 {
		t.Fatalf("restarted reload emitted %d segments, want 2", len(tokens))
	}
	for i, token := range tokens {
		if _, _, live := registry.Lookup(token); !live {
			t.Fatalf("restarted reload segment %d is not resolvable after Commit", i)
		}
	}
}

// TestWave5Review8HLSRestartNeedsForwardLiveEdge is the P3 regression for two
// stale windows whose start advances while their live edge moves backward: the
// origin cannot have restarted onto a timeline that ends before the previous
// observation.
func TestWave5Review8HLSRestartNeedsForwardLiveEdge(t *testing.T) {
	registry, base, _, owner := review6HLSFixture(t)
	commit := func(body string, fetchSeq uint64) {
		t.Helper()
		if _, err := rewriteSameOriginProxyPlaylistWithFetchSeq(body, base, HLSVariables{}, registry, true, owner, fetchSeq); err != nil {
			t.Fatalf("fetch %d: %v", fetchSeq, err)
		}
	}
	commit(review6VariantPlaylist(1000, 2), 2)
	commit(review6VariantPlaylist(5, 95), 3)  // live edge 99
	commit(review6VariantPlaylist(10, 10), 4) // live edge 19, behind 99
	generation, ok := registry.generations[owner]
	if !ok || generation.windowStart != 1000 || generation.windowEnd != 1001 {
		t.Fatalf("regressed restart observations replaced the window: %+v", generation)
	}
}

// TestWave5Review8HLSEventRestartConfirms is the P3 regression for a fixed-start
// EVENT playlist: its media sequence never advances, so requiring the window
// start to grow left the retained (longer) window pinned even though the origin
// served a different timeline that kept regrowing.
func TestWave5Review8HLSEventRestartConfirms(t *testing.T) {
	registry, base, _, owner := review6HLSFixture(t)
	commit := func(body string, fetchSeq uint64) (string, error) {
		t.Helper()
		return rewriteSameOriginProxyPlaylistWithFetchSeq(body, base, HLSVariables{}, registry, true, owner, fetchSeq)
	}
	if _, err := commit(review6VariantPlaylist(0, 100), 2); err != nil {
		t.Fatalf("retained EVENT window: %v", err)
	}
	if _, err := commit(review8VariantPlaylist("/new", 0, 2), 3); err != nil {
		t.Fatalf("restarted EVENT reload 0..1: %v", err)
	}
	body, err := commit(review8VariantPlaylist("/new", 0, 4), 4)
	if err != nil {
		t.Fatalf("restarted EVENT reload 0..3: %v", err)
	}
	generation, ok := registry.generations[owner]
	if !ok {
		t.Fatal("variant generation missing after the EVENT restart")
	}
	if generation.windowStart != 0 || generation.windowEnd != 3 || len(generation.segments) != 4 {
		t.Fatalf("EVENT window = start %d end %d runs %d, want the regrown 0..3 window", generation.windowStart, generation.windowEnd, len(generation.segments))
	}
	for i, token := range review6PlainTokens(body) {
		if _, _, live := registry.Lookup(token); !live {
			t.Fatalf("EVENT reload segment %d is not resolvable after Commit", i)
		}
	}
}

// TestWave5Review8HLSOverBudgetCommitKeepsDetachedGeneration is the P3
// regression: reachableGenerationsLocked deleted a detached generation whose
// segment had aged out before Commit ran its budget checks, so a rejected
// master update still destroyed the cached generation.
func TestWave5Review8HLSOverBudgetCommitKeepsDetachedGeneration(t *testing.T) {
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	root := registry.RegisterRoot(base.String(), HLSVariables{})
	commit := func(body, owner string, fetchSeq uint64) (string, error) {
		t.Helper()
		return rewriteSameOriginProxyPlaylistWithFetchSeq(body, base, HLSVariables{}, &registry, true, owner, fetchSeq)
	}

	master, err := commit("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/primary\n", root, 1)
	if err != nil {
		t.Fatalf("initial master: %v", err)
	}
	primary := review6PlainTokens(master)[0]
	var primaryPlaylist strings.Builder
	primaryPlaylist.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:1000\n#EXT-X-RENDITION-REPORT:URI=\"/report\",LAST-MSN=0\n")
	for i := range 8187 {
		fmt.Fprintf(&primaryPlaylist, "#EXTINF:2,\n/primary/%d.ts\n", 1000+i)
	}
	primaryBody, err := commit(primaryPlaylist.String(), primary, 2)
	if err != nil {
		t.Fatalf("primary window: %v", err)
	}
	reports := wave5TagTokens(t, primaryBody, "#EXT-X-RENDITION-REPORT")
	if len(reports) != 1 {
		t.Fatalf("rendition reports = %d, want 1", len(reports))
	}
	report := reports[0]
	if _, err := commit(review6VariantPlaylist(100, 2), report, 3); err != nil {
		t.Fatalf("detached report generation: %v", err)
	}
	if _, ok := registry.recentGens[report]; !ok {
		t.Fatal("report-only rendition was not cached as a detached generation")
	}

	// Age one detached segment out through the ordinary LRU eviction path.
	registry.mu.Lock()
	detached := registry.recentGens[report].Value.(hlsRecentGeneration).gen
	victim := detached.segments[0].token
	if target, live := registry.targets[victim]; live {
		registry.evictLocked(target.recent)
	}
	_, stillLive := registry.targets[victim]
	registry.mu.Unlock()
	if stillLive {
		t.Fatal("detached segment was not aged out")
	}
	targetsBefore := len(registry.targets)

	// The refreshed master references the detached playlist plus enough extra
	// variants that the protected graph no longer fits the registry budget.
	var refreshed strings.Builder
	refreshed.WriteString("#EXTM3U\n")
	for _, path := range []string{"/primary", "/report", "/x1", "/x2", "/x3"} {
		fmt.Fprintf(&refreshed, "#EXT-X-STREAM-INF:BANDWIDTH=1\n%s\n", path)
	}
	if _, err := commit(refreshed.String(), root, 4); !errors.Is(err, ErrHLSProxyBudgetExceeded) {
		t.Fatalf("over-budget master update error = %v, want ErrHLSProxyBudgetExceeded", err)
	}
	if _, ok := registry.recentGens[report]; !ok {
		t.Fatal("over-budget commit deleted the detached generation")
	}
	if len(registry.targets) != targetsBefore {
		t.Fatalf("over-budget commit changed the target set: %d targets, want %d", len(registry.targets), targetsBefore)
	}
}

// TestWave5Review8SnifferVerifiesChunkedRangeBoundary is the P3 regression for
// a chunked 206 whose declared span is one byte longer than the sniff cap: the
// decisive prefix let the sniffer return and cache before it noticed that the
// origin closed one byte short of the declared span.
func TestWave5Review8SnifferVerifiesChunkedRangeBoundary(t *testing.T) {
	entry := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n"
	const declared = maxSniffPrefixBytes + 1
	body := entry + strings.Repeat("\n", declared-len(entry))
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", declared-1, 200000))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, body[:maxSniffPrefixBytes])
		w.(http.Flusher).Flush()
		// Keep the connection open briefly so a sniffer that never probes the
		// boundary returns and caches before the short body is observable.
		time.Sleep(50 * time.Millisecond)
	}))
	t.Cleanup(srv.Close)

	sniffer := NewPlaylistSniffer(srv.Client())
	for range 2 {
		out := sniffer.Sniff(t.Context(), srv.URL, map[string]string{"Range": "bytes=0-65535"}, "")
		if out.Kind != SniffOutcomeRejected || out.Cacheable {
			t.Fatalf("truncated chunked 206 = %+v, want an uncacheable rejection", out)
		}
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("truncated chunked 206 made %d origin requests, want 2 (never cached)", got)
	}
}

// TestWave5Review8SnifferAcceptsLargeRawPCM is the P3 regression for raw media
// larger than the sniff cap: complete-line filtering stripped every byte of a
// newline-free PCM payload and the response was rejected as empty.
func TestWave5Review8SnifferAcceptsLargeRawPCM(t *testing.T) {
	pcm := bytes.Repeat([]byte{0}, 3*maxSniffPrefixBytes/2)

	t.Run("full body", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "audio/L16")
			_, _ = w.Write(pcm)
		}))
		t.Cleanup(srv.Close)

		sniffer := NewPlaylistSniffer(srv.Client())
		for range 2 {
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
				t.Fatalf("large raw PCM = %+v, want a cacheable single stream", out)
			}
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("large raw PCM made %d origin requests, want 1 (a media MIME is decisive)", got)
		}
	})

	t.Run("ranged body", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "audio/L16")
			if r.Header.Get("Range") == "" {
				_, _ = w.Write(pcm)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", maxSniffPrefixBytes-1, len(pcm)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(pcm[:maxSniffPrefixBytes])
		}))
		t.Cleanup(srv.Close)

		sniffer := NewPlaylistSniffer(srv.Client())
		headers := map[string]string{"Range": "bytes=0-65535"}
		for range 2 {
			out := sniffer.Sniff(t.Context(), srv.URL, headers, "")
			if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
				t.Fatalf("ranged raw PCM = %+v, want a cacheable single stream", out)
			}
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("ranged raw PCM made %d origin requests, want 1", got)
		}
	})
}

func review8MultipartBody(token, content string) (string, string) {
	var b bytes.Buffer
	writer := multipart.NewWriter(&b)
	_ = writer.WriteField("token", token)
	_ = writer.WriteField("content", content)
	_ = writer.Close()
	return b.String(), writer.FormDataContentType()
}

// TestWave5Review8LANUploadChunkedMultipartGrowsIncrementally is the P3
// regression for unknown-length multipart uploads reserving the full 96 MiB
// playlist peak up front: a small chunked upload was refused while a request
// with a known length of the same size succeeded.
func TestWave5Review8LANUploadChunkedMultipartGrowsIncrementally(t *testing.T) {
	var uploads atomic.Int32
	srv, err := StartLANUploadServer("127.0.0.1:0", func(_ string, raw []byte) error {
		uploads.Add(1)
		if string(raw) != "channel,https://example.test/live" {
			t.Errorf("callback payload = %q", raw)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	hold := srv.pending.reserve(40 << 20)
	if hold == nil {
		t.Fatal("40 MiB hold reservation was rejected")
	}
	t.Cleanup(func() { hold.resize(0) })

	body, contentType := review8MultipartBody(srv.Token(), "channel,https://example.test/live")
	post := func(t *testing.T, chunked bool) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/upload", bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", contentType)
		if chunked {
			req.ContentLength = -1
			req.TransferEncoding = []string{"chunked"}
		}
		recorder := httptest.NewRecorder()
		srv.server.Handler.ServeHTTP(recorder, req)
		return recorder.Code
	}

	if status := post(t, false); status != http.StatusOK {
		t.Fatalf("known-length multipart upload = HTTP %d, want 200", status)
	}
	if status := post(t, true); status != http.StatusOK {
		t.Fatalf("chunked multipart upload = HTTP %d, want 200 like the known-length upload", status)
	}
	if uploads.Load() != 2 {
		t.Fatalf("callback ran %d times, want 2", uploads.Load())
	}
	waitLANUploadBudget(t, srv, hold.bytes)
}

func waitLANUploadBudget(t *testing.T, srv *LANUploadServer, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		srv.pending.mu.Lock()
		used := srv.pending.used
		srv.pending.mu.Unlock()
		if used == want || time.Now().After(deadline) {
			if used != want {
				t.Fatalf("pending upload budget = %d, want %d", used, want)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestWave5Review8LANUploadChunkedMultipartStillBudgetsGrowth proves the small
// initial reservation does not let an oversized chunked upload bypass the
// pending budget, and that a rejected upload releases its reservation.
func TestWave5Review8LANUploadChunkedMultipartStillBudgetsGrowth(t *testing.T) {
	srv, err := StartLANUploadServer("127.0.0.1:0", func(string, []byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	srv.pending.mu.Lock()
	srv.pending.limit = 1 << 20
	srv.pending.mu.Unlock()

	body, contentType := review8MultipartBody(srv.Token(), strings.Repeat("a", 2<<20))
	req := httptest.NewRequest(http.MethodPost, "/upload", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	recorder := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("oversized chunked multipart upload = HTTP %d, want 503", recorder.Code)
	}
	waitLANUploadBudget(t, srv, 0)
}

// TestWave5Review8SnifferKeepsLargeHTMLJSONRejection is the Audit AS P3
// regression: a >64 KiB HTML or JSON body cut at the sniff cap lost its
// specific, cacheable rejection and became the generic uncacheable
// "insufficient response" outcome.
func TestWave5Review8SnifferKeepsLargeHTMLJSONRejection(t *testing.T) {
	const pad = maxSniffPrefixBytes
	for _, tc := range []struct {
		name       string
		body       string
		headers    map[string]string
		wantPhrase string
	}{
		{"minified json", `{"error":"blocked"}` + strings.Repeat(" ", pad), map[string]string{"Content-Type": "application/json"}, "JSON"},
		{"text plain json lead", `[{"error":"blocked"}]` + strings.Repeat(" ", pad), map[string]string{"Content-Type": "text/plain"}, "JSON"},
		{"minified html", "<!DOCTYPE html><html><body>" + strings.Repeat("x", pad), map[string]string{"Content-Type": "text/html"}, "HTML"},
		{"lined html", "<!DOCTYPE html>\n<html>\n<body>\n" + strings.Repeat("<div>blocked</div>\n", pad/16), map[string]string{"Content-Type": "text/html"}, "HTML"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				for name, value := range tc.headers {
					w.Header().Set(name, value)
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			headers := map[string]string{"Range": "bytes=0-65535"}
			for range 2 {
				out := sniffer.Sniff(t.Context(), srv.URL, headers, "")
				if out.Kind != SniffOutcomeRejected || !out.Cacheable {
					t.Fatalf("%s = %+v, want a cacheable rejection", tc.name, out)
				}
				if !strings.Contains(out.Detail, tc.wantPhrase) {
					t.Fatalf("%s detail = %q, want it to mention %s", tc.name, out.Detail, tc.wantPhrase)
				}
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("%s made %d origin requests, want 1 (the rejection must be cached)", tc.name, got)
			}
		})
	}
}

// TestWave5Review8SnifferAcceptsBareRelativeM3ULines is the P2 regression: a
// >64 KiB redirected M3U whose complete entries are bare relative routes (no
// #EXTINF) is accepted by the importer, but decisive prefix detection required
// #EXTINF and rejected it as inconclusive.
func TestWave5Review8SnifferAcceptsBareRelativeM3ULines(t *testing.T) {
	for _, tc := range []struct {
		name string
		sep  string
	}{
		{"lf", "\n"},
		{"cr", "\r"},
		{"crlf", "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			b.WriteString("#EXTM3U")
			b.WriteString(tc.sep)
			for i := 0; b.Len() <= maxSniffPrefixBytes+256; i++ {
				fmt.Fprintf(&b, "media/channel%d.ts%s", i, tc.sep)
			}
			body := b.String()
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirect" {
					http.Redirect(w, r, "/lists/channels.m3u", http.StatusFound)
					return
				}
				hits.Add(1)
				w.Header().Set("Content-Type", "audio/x-mpegurl")
				_, _ = io.WriteString(w, body)
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			for range 2 {
				out := sniffer.Sniff(t.Context(), srv.URL+"/redirect", nil, "")
				if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
					t.Fatalf("bare relative routes (%s) = %+v, want a cacheable playlist", tc.name, out)
				}
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("bare relative routes (%s) made %d origin requests, want 1", tc.name, got)
			}
		})
	}
}
