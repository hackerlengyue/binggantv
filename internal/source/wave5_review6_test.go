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
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// review6PlainTokens extracts the capability tokens of rewritten plain URI
// lines. Every emitted line must resolve through the registry: a token that
// the commit published but immediately trimmed is dead on arrival.
func review6PlainTokens(body string) []string {
	var out []string
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		token, ok := strings.CutPrefix(line, "/p/")
		if !ok {
			continue
		}
		token, _, _ = strings.Cut(token, ".")
		out = append(out, token)
	}
	return out
}

func review6VariantPlaylist(sequence uint64, count int) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", sequence)
	for i := range count {
		fmt.Fprintf(&b, "#EXTINF:2,\n/live/%d.ts\n", sequence+uint64(i))
	}
	return b.String()
}

// review6LargeM3U builds a subscription of exactly size bytes whose COMPLETE
// channel entries (an #EXTINF metadata line followed by a stream URL line) all
// end before the prefix cap; the final padding line only fills the tail.
func review6LargeM3U(t *testing.T, size int) []byte {
	t.Helper()
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	for i := 0; b.Len() < size-64; i++ {
		fmt.Fprintf(&b, "#EXTINF:-1,Channel %d\nhttp://127.0.0.1:8080/live/%d.ts\n", i, i)
	}
	pad := size - b.Len() - 2
	b.WriteString("#")
	b.WriteString(strings.Repeat("p", pad))
	b.WriteString("\n")
	if b.Len() != size {
		t.Fatalf("M3U fixture = %d bytes, want %d", b.Len(), size)
	}
	if size <= maxSniffPrefixBytes {
		t.Fatalf("M3U fixture of %d bytes does not exceed the %d-byte prefix cap", size, maxSniffPrefixBytes)
	}
	return []byte(b.String())
}

// TestWave5Review6SnifferAcceptsLargeM3USubscription is the P1 regression: a
// loopback origin serving a complete 72 KiB IPTV subscription told the sniffer
// (whose prefix cap is 64 KiB) only "#EXTM3U ... #EXTINF" lines, no HLS
// directive. The decisive-prefix check therefore stayed inconclusive, the
// capped prefix was rejected, and the full retry hit the same cap and rejected
// the subscription as unidentifiable.
func TestWave5Review6SnifferAcceptsLargeM3USubscription(t *testing.T) {
	const bodySize = 72808
	body := review6LargeM3U(t, bodySize)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		http.ServeContent(w, r, "subscription.m3u", time.Time{}, bytes.NewReader(body))
	}))
	t.Cleanup(srv.Close)

	sniffer := NewPlaylistSniffer(srv.Client())
	out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
	if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
		t.Fatalf("large complete M3U classification = %+v, want a cacheable playlist", out)
	}
	if hits.Load() != 1 {
		t.Fatalf("large complete M3U sniff made %d requests, want 1 (a complete entry is decisive)", hits.Load())
	}

	t.Run("truncated entry stays inconclusive", func(t *testing.T) {
		// The only channel URL is one long line that crosses the prefix cap, so
		// no complete URL line exists inside the prefix. A bare header plus an
		// #EXTINF without its URL must not be decisive.
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXTINF:-1,Channel\nhttp://127.0.0.1:8080/live/segment?")
		b.WriteString(strings.Repeat("a", 70000))
		b.WriteString("\n")
		truncated := []byte(b.String())
		var truncatedHits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			truncatedHits.Add(1)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			http.ServeContent(w, r, "truncated.m3u", time.Time{}, bytes.NewReader(truncated))
		}))
		t.Cleanup(server.Close)

		got := NewPlaylistSniffer(server.Client()).Sniff(t.Context(), server.URL, nil, "")
		if got.Kind != SniffOutcomeRejected || got.Cacheable {
			t.Fatalf("truncated M3U entry classification = %+v, want an uncacheable rejection", got)
		}
		if truncatedHits.Load() != 2 {
			t.Fatalf("truncated M3U entry made %d requests, want the full-body retry too", truncatedHits.Load())
		}
	})
}

// review6HLSFixture builds a registry whose root master playlist declares one
// variant, returning the registry, the playlist base URL, the root token and
// the variant token.
func review6HLSFixture(t *testing.T) (*HLSProxyTargets, *url.URL, string, string) {
	t.Helper()
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	root := registry.RegisterRoot(base.String(), HLSVariables{})
	master, err := rewriteSameOriginProxyPlaylistWithFetchSeq(
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/live/index.m3u8\n",
		base, HLSVariables{}, &registry, true, root, 1,
	)
	if err != nil {
		t.Fatalf("master playlist: %v", err)
	}
	variants := review6PlainTokens(master)
	if len(variants) != 1 {
		t.Fatalf("master variants = %d, want 1", len(variants))
	}
	return &registry, base, root, variants[0]
}

// TestWave5Review6HLSStaleReloadKeepsEmittedTargets is the P2 regression: a
// stale detached reload stages URLs that are mostly already registered outside
// the protected set. The budget loop skipped those live entries and the trim
// then evicted them, so the 200 response carried capabilities that were dead
// before the player could request a single segment.
func TestWave5Review6HLSStaleReloadKeepsEmittedTargets(t *testing.T) {
	// The owner must be detached from the root: only an unreachable generation
	// prefers its prior window over the stale response's own targets, which is
	// the path that skipped those live entries in the budget.
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	registry.RegisterRoot(base.String(), HLSVariables{})
	registerOwner := registry.NewBatch()
	owner, err := registerOwner.registerReference("https://origin.example/detached.m3u8", HLSVariables{}, hlsResourcePlaylist, hlsReferenceRegular)
	if err != nil {
		t.Fatalf("stage detached owner: %v", err)
	}
	if err := registerOwner.Commit(); err != nil {
		t.Fatalf("publish detached owner: %v", err)
	}
	commit := func(body string, fetchSeq uint64) (string, error) {
		return rewriteSameOriginProxyPlaylistWithFetchSeq(body, base, HLSVariables{}, &registry, true, owner, fetchSeq)
	}
	if _, err := commit(review6VariantPlaylist(10000, 7934), 2); err != nil {
		t.Fatalf("prior variant window: %v", err)
	}
	if _, detached := registry.recentGens[owner]; !detached {
		t.Fatal("prior window was not retained as a detached generation")
	}

	// Half of the stale response's URLs are already live but sit outside the
	// active/protected graph.
	pre := registry.NewBatch()
	for i := range 128 {
		if _, err := pre.registerReference(fmt.Sprintf("https://origin.example/stale/%d.ts", i), HLSVariables{}, hlsResourceSegment, hlsReferenceRegular); err != nil {
			t.Fatalf("stage stale URL %d: %v", i, err)
		}
	}
	if err := pre.Commit(); err != nil {
		t.Fatalf("publish pre-registered stale URLs: %v", err)
	}

	// Fill the registry so publishing the stale reload's new URLs forces the
	// trim over capacity; the pre-registered URLs are the oldest unprotected
	// entries and used to be the first victims.
	for i := 0; len(registry.targets) < maxHLSProxyTargets; i++ {
		registry.Register(fmt.Sprintf("https://origin.example/filler/%d.ts", i), HLSVariables{})
	}

	var stale strings.Builder
	stale.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:100\n")
	for i := range 128 {
		fmt.Fprintf(&stale, "#EXTINF:2,\n/stale/%d.ts\n", i)
	}
	for i := range 256 {
		fmt.Fprintf(&stale, "#EXTINF:2,\n/stale/new-%d.ts\n", i)
	}
	body, err := commit(stale.String(), 3)
	if errors.Is(err, ErrHLSProxyBudgetExceeded) {
		// A clean up-front budget rejection is the other acceptable outcome;
		// publishing dead URLs is not.
		return
	}
	if err != nil {
		t.Fatalf("stale reload: %v", err)
	}
	tokens := review6PlainTokens(body)
	if len(tokens) != 384 {
		t.Fatalf("stale reload emitted %d segment references, want 384", len(tokens))
	}
	for i, token := range tokens {
		if _, _, ok := registry.Lookup(token); !ok {
			t.Fatalf("emitted segment %d (%s) is not resolvable after Commit", i, token)
		}
	}
}

// TestWave5Review6HLSSharedKeySnapshotCommitAllocations is the P2 regression
// for re-serializing one shared key snapshot once per run under the registry
// mutex: thousands of runs sharing a single 2,048-token snapshot spent roughly
// a gigabyte of joined strings inside Commit.
func TestWave5Review6HLSSharedKeySnapshotCommitAllocations(t *testing.T) {
	const (
		keyFormats = 2048
		runs       = 4096
	)
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	root := registry.RegisterRoot(base.String(), HLSVariables{})
	batch := registry.NewBatch()
	batch.owner = root
	batch.fetchSeq = 1
	for i := range keyFormats {
		batch.window.beginActiveKey(fmt.Sprintf("format-%d", i))
		batch.window.setActiveKey(fmt.Sprintf("key-token-%04d-%s", i, strings.Repeat("k", 24)))
	}
	for i := range runs {
		if _, err := batch.registerReference(fmt.Sprintf("https://origin.example/seg/%d.ts", i), HLSVariables{}, hlsResourceSegment, hlsReferenceFullSegment); err != nil {
			t.Fatalf("stage segment %d: %v", i, err)
		}
	}
	if batch.window.invalid {
		t.Fatal("shared key snapshot exceeded the window budget")
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	if err := batch.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)

	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 64<<20 {
		t.Fatalf("commit allocated %d bytes for %d runs sharing one snapshot; a shared snapshot must be serialized once, not per run", allocated, runs)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("commit took %v for %d runs sharing one snapshot", elapsed, runs)
	}

	generation, ok := registry.generations[root]
	if !ok || len(generation.segments) != runs {
		t.Fatalf("committed generation has %d runs, want %d", len(generation.segments), runs)
	}
	first := &generation.segments[0].keyTokens[0]
	for i := range generation.segments {
		snapshot := generation.segments[i].keyTokens
		if len(snapshot) != keyFormats || &snapshot[0] != first {
			t.Fatalf("run %d does not share the canonical key snapshot", i)
		}
	}
	if registry.keyRefs != keyFormats {
		t.Fatalf("registry key refs = %d, want %d", registry.keyRefs, keyFormats)
	}
}

// TestWave5Review6HLSRunLimitStopsStaging is the P2 regression: two
// alternating segment URLs never consume the unique-target budget, so the run
// budget was checked only after the whole response had been staged and merged.
func TestWave5Review6HLSRunLimitStopsStaging(t *testing.T) {
	const runLimit = 2 * maxHLSProxyTargets
	const segments = 2 * runLimit

	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	root := registry.RegisterRoot(base.String(), HLSVariables{})
	batch := registry.NewBatch()
	batch.owner = root
	batch.fetchSeq = 1

	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
	for i := range segments {
		fmt.Fprintf(&playlist, "#EXTINF:2,\n/%d.ts\n", i%2)
	}
	_, err = rewriteProxyHLSPlaylist(playlist.String(), base, HLSVariables{}, MaxExpandedHLSPlaylistBytes, &batch.window, func(absURL, ext string, vars HLSVariables, kind hlsResourceType, role hlsReferenceRole) (string, error) {
		token, registerErr := batch.registerReference(absURL, vars, kind, role)
		if registerErr != nil {
			return "", registerErr
		}
		return "/p/" + token + ext, nil
	})
	if !errors.Is(err, ErrHLSProxyBudgetExceeded) {
		t.Fatalf("alternating %d segments over the %d-run limit returned %v, want the run budget error", segments, runLimit, err)
	}
	if staged := len(batch.window.segments); staged > runLimit {
		t.Fatalf("staged %d runs before failing, want at most %d", staged, runLimit)
	}
}

// TestWave5Review6HLSOriginRestartResetsWindow is the P2 regression for a live
// origin restart: after a 4,100-segment window at sequence 10,000, sequential
// reloads of the restarted stream at sequences 0 and 1 were both treated as
// stale siblings and backfilled against the obsolete window, pinning it
// forever.
func TestWave5Review6HLSOriginRestartResetsWindow(t *testing.T) {
	t.Run("single out-of-order stale reload keeps the window", func(t *testing.T) {
		registry, base, _, owner := review6HLSFixture(t)
		commit := func(body string, fetchSeq uint64) (string, error) {
			return rewriteSameOriginProxyPlaylistWithFetchSeq(body, base, HLSVariables{}, registry, true, owner, fetchSeq)
		}
		if _, err := commit(review6VariantPlaylist(10000, 4100), 2); err != nil {
			t.Fatalf("prior variant window: %v", err)
		}
		staleBody, err := commit(review6VariantPlaylist(10005, 10), 3)
		if err != nil {
			t.Fatalf("stale reload: %v", err)
		}
		generation, ok := registry.generations[owner]
		if !ok {
			t.Fatal("variant generation missing")
		}
		if generation.windowStart != 10000 || generation.windowEnd != 14099 || len(generation.segments) != 4100 {
			t.Fatalf("stale reload replaced the active window: start=%d end=%d runs=%d", generation.windowStart, generation.windowEnd, len(generation.segments))
		}
		for i, token := range review6PlainTokens(staleBody) {
			if _, _, ok := registry.Lookup(token); !ok {
				t.Fatalf("stale reload segment %d is not resolvable", i)
			}
		}
	})

	t.Run("sequential restarted reloads replace the obsolete window", func(t *testing.T) {
		registry, base, _, owner := review6HLSFixture(t)
		commit := func(body string, fetchSeq uint64) (string, error) {
			return rewriteSameOriginProxyPlaylistWithFetchSeq(body, base, HLSVariables{}, registry, true, owner, fetchSeq)
		}
		if _, err := commit(review6VariantPlaylist(10000, 4100), 2); err != nil {
			t.Fatalf("prior variant window: %v", err)
		}

		firstBody, err := commit(review6VariantPlaylist(0, 1), 3)
		if err != nil {
			t.Fatalf("restart reload at sequence 0: %v", err)
		}
		generation, ok := registry.generations[owner]
		if !ok || generation.windowStart != 10000 || len(generation.segments) != 4100 {
			t.Fatalf("a single lower-sequence reload evicted the active window: %+v", generation)
		}
		first := review6PlainTokens(firstBody)
		if len(first) != 1 {
			t.Fatalf("restart reload at sequence 0 emitted %d segments, want 1", len(first))
		}
		if _, _, ok := registry.Lookup(first[0]); !ok {
			t.Fatal("restart reload at sequence 0 emitted a dead reference")
		}

		secondBody, err := commit(review6VariantPlaylist(1, 1), 4)
		if err != nil {
			t.Fatalf("restart reload at sequence 1: %v", err)
		}
		generation, ok = registry.generations[owner]
		if !ok {
			t.Fatal("variant generation missing after restart")
		}
		if generation.windowStart != 1 || generation.windowEnd != 1 || len(generation.segments) != 1 {
			t.Fatalf("restarted window = start %d end %d runs %d, want the 1/1 single-run window", generation.windowStart, generation.windowEnd, len(generation.segments))
		}
		second := review6PlainTokens(secondBody)
		if len(second) != 1 {
			t.Fatalf("restart reload at sequence 1 emitted %d segments, want 1", len(second))
		}
		if _, _, ok := registry.Lookup(second[0]); !ok {
			t.Fatal("restart reload at sequence 1 emitted a dead reference")
		}
	})
}

func TestWave5Review6LANUploadReservesFormIncrementally(t *testing.T) {
	srv, err := StartLANUploadServer("127.0.0.1:0", func(string, []byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	prefix := "token=" + url.QueryEscape(srv.Token()) + "&content="
	body := prefix + strings.Repeat("a", lanPreAuthFormBytes-len(prefix))
	if len(body) != lanPreAuthFormBytes {
		t.Fatalf("form fixture = %d bytes, want %d", len(body), lanPreAuthFormBytes)
	}
	reader, writer := io.Pipe()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, strings.SplitN(srv.UploadURL(), "?", 2)[0], reader)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	done := make(chan struct{})
	go func() {
		defer close(done)
		client := &http.Client{Timeout: 10 * time.Second}
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()

	if _, err := writer.Write([]byte(body[:16<<10])); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var used int64
	for {
		srv.pending.mu.Lock()
		used = srv.pending.used
		srv.pending.mu.Unlock()
		if used >= 8<<10 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if used < 8<<10 || used > 32<<10 {
		t.Fatalf("partially read form reserved %d bytes, want only the staged field capacity", used)
	}

	_ = writer.CloseWithError(errors.New("test abort"))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("aborted upload request did not finish")
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		srv.pending.mu.Lock()
		used = srv.pending.used
		srv.pending.mu.Unlock()
		if used == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if used != 0 {
		t.Fatalf("aborted upload still reserves %d bytes", used)
	}
}

// TestWave5Review6LANUploadMultipartTrimDoesNotCopy is the P2 regression for
// multipart text converted []byte -> string -> []byte before selection: the
// trimmed upload allocated a second full-size copy outside every growth check.
func TestWave5Review6LANUploadMultipartTrimDoesNotCopy(t *testing.T) {
	const contentSize = 16 << 20
	const marker = "channel,https://example.test/live"
	padding := contentSize - len(marker)
	content := strings.Repeat(" ", padding/2) + marker + strings.Repeat(" ", padding-padding/2)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormField("content")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	var uploaded atomic.Int64
	srv, err := StartLANUploadServer("127.0.0.1:0", func(_ string, raw []byte) error {
		uploaded.Store(int64(len(raw)))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	req := httptest.NewRequest(http.MethodPost, "/upload", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("X-Upload-Token", srv.Token())

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	recorder := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(recorder, req)
	runtime.ReadMemStats(&after)

	if recorder.Code != http.StatusOK {
		t.Fatalf("multipart upload = HTTP %d: %s", recorder.Code, recorder.Body.String())
	}
	if uploaded.Load() != int64(len(marker)) {
		t.Fatalf("callback payload = %d bytes, want the %d-byte trimmed text", uploaded.Load(), len(marker))
	}
	// Growing the 16 MiB part buffer costs about two content sizes; the old
	// []byte -> string -> []byte path added one more full-size string copy.
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 5*contentSize/2 {
		t.Fatalf("multipart trim allocated %d bytes for %d bytes of text; the text must be trimmed in place", allocated, contentSize)
	}
}

// TestWave5Review6LANUploadFormTokenHandoffSingleCharge is the P3 regression
// for the pre-auth form reservation staying charged while takeSlot acquired a
// second reservation for the same request's bytes: a 1 MiB upload that fits
// the budget with a header token was refused with a valid form-body token.
func TestWave5Review6LANUploadFormTokenHandoffSingleCharge(t *testing.T) {
	const contentSize = 1 << 20
	content := strings.Repeat("a", contentSize)
	srv, err := StartLANUploadServer("127.0.0.1:0", func(_ string, raw []byte) error {
		if len(raw) != contentSize {
			t.Errorf("callback payload = %d bytes, want %d", len(raw), contentSize)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	srv.pending.mu.Lock()
	srv.pending.limit = 5 << 20
	srv.pending.mu.Unlock()

	post := func(t *testing.T, body string, headerToken bool) int {
		t.Helper()
		target, _, _ := strings.Cut(srv.UploadURL(), "?")
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if headerToken {
			req.Header.Set("X-Upload-Token", srv.Token())
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	headerBody := url.Values{"title": {"t"}, "content": {content}}.Encode()
	if status := post(t, headerBody, true); status != http.StatusOK {
		t.Fatalf("header-token upload with a 5 MiB budget = HTTP %d, want 200", status)
	}
	formBody := url.Values{"token": {srv.Token()}, "title": {"t"}, "content": {content}}.Encode()
	if status := post(t, formBody, false); status != http.StatusOK {
		t.Fatalf("form-token upload with a 5 MiB budget = HTTP %d, want 200 like the header-token upload", status)
	}
}
