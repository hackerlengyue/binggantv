package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestWave5HLSKeySnapshotsDoNotPinOversizedBackingArrays is the P1 regression
// for slices.Clip: clipping a snapshot rewrites only the slice header, so the
// backing array sized for every active key format stays reachable while keyRefs
// charges only the surviving tokens. A window that rotates one format while
// thousands of formats are active used to pin one such array per rotation.
func TestWave5HLSKeySnapshotsDoNotPinOversizedBackingArrays(t *testing.T) {
	const (
		formats   = 2048
		rotations = 1024
	)
	var window hlsMediaWindow
	for i := range formats {
		window.beginActiveKey(fmt.Sprintf("format-%d", i))
		window.setActiveKey("shared")
	}
	window.addSegment("initial")
	if window.invalid {
		t.Fatal("small rotating key set marked the window invalid")
	}

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	for i := range rotations {
		window.beginActiveKey("format-0")
		window.setActiveKey(fmt.Sprintf("rotated-%d", i))
		window.addSegment(fmt.Sprintf("segment-%d", i))
	}
	runtime.KeepAlive(window)
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	if window.invalid {
		t.Fatal("rotation set exceeded the key snapshot budget")
	}
	if want := 1 + 2*rotations; window.keyRefs != want {
		t.Fatalf("interned key refs = %d, want %d", window.keyRefs, want)
	}
	if want := 1 + rotations; len(window.keySets) != want {
		t.Fatalf("interned key sets = %d, want %d", len(window.keySets), want)
	}
	for _, set := range window.keySets {
		if cap(set) != len(set) {
			t.Fatalf("snapshot retains capacity %d for length %d", cap(set), len(set))
		}
	}

	// Under the old clip-only interning the 1024 two-token snapshots kept one
	// 2048-entry backing array each (roughly 32 MiB of []string headers).
	const limit = 8 << 20
	if retained := int64(after.HeapAlloc) - int64(before.HeapAlloc); retained > limit {
		t.Fatalf("rotating key formats retained %d heap bytes, want at most %d; snapshots pin oversized backing arrays", retained, limit)
	}
}

// TestWave5HLSDeltaReloadKeySnapshotsStayWithinBudget is the P1 regression for
// the per-window key budget being applied to the freshly staged window only.
// Merged runs from earlier generations were retained unbudgeted, so successive
// delta reloads could grow the retained snapshots without bound even though
// every individual window stayed under maxHLSKeySnapshotRefs.
func TestWave5HLSDeltaReloadKeySnapshotsStayWithinBudget(t *testing.T) {
	const (
		keyPool  = 24
		perLoad  = 8
		maxLoads = 512
	)
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	root := registry.RegisterRoot(base.String(), HLSVariables{})
	playlist := func(reload int) string {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:100\n")
		if skip := perLoad * reload; skip > 0 {
			fmt.Fprintf(&b, "#EXT-X-SKIP:SKIPPED-SEGMENTS=%d\n", skip)
		}
		for segment := range perLoad {
			seed := uint32(reload*perLoad + segment)
			mask := seed*2654435761 + 0x9e3779b9
			b.WriteString("#EXT-X-KEY:METHOD=NONE\n")
			for key := range keyPool {
				if mask&(1<<uint(key)) == 0 {
					continue
				}
				fmt.Fprintf(&b, "#EXT-X-KEY:METHOD=AES-128,KEYFORMAT=\"fmt-%d\",URI=\"/key/%d.bin\"\n", key, key)
			}
			b.WriteString("#EXTINF:2,\n/seg.ts\n")
		}
		return b.String()
	}

	rejected := false
	for reload := 0; reload < maxLoads; reload++ {
		_, err := rewriteSameOriginProxyPlaylistWithFetchSeq(playlist(reload), base, HLSVariables{}, &registry, true, root, uint64(reload+1))
		if errors.Is(err, ErrHLSProxyBudgetExceeded) {
			rejected = true
			break
		}
		if err != nil {
			t.Fatalf("reload %d: %v", reload, err)
		}
		generation, ok := registry.generations[root]
		if !ok {
			t.Fatalf("reload %d: root generation missing", reload)
		}
		if want := hlsGenerationKeyRefs(map[string]hlsPlaylistGeneration{root: generation}); registry.keyRefs != want {
			t.Fatalf("reload %d: retained refs = %d, recomputed %d", reload, registry.keyRefs, want)
		}
		if registry.keyRefs > maxHLSKeySnapshotRefs {
			t.Fatalf("reload %d: retained key refs = %d, want at most %d", reload, registry.keyRefs, maxHLSKeySnapshotRefs)
		}
		// Every reload reuses the same segment and key URLs, so a rejected or
		// budgeted snapshot cannot hide behind fresh target registrations.
		if want := keyPool + 2; len(registry.targets) != want {
			t.Fatalf("reload %d: targets = %d, want %d reusing the same URLs", reload, len(registry.targets), want)
		}
		for _, set := range registry.keySets {
			if cap(set) != len(set) {
				t.Fatalf("reload %d: retained snapshot has capacity %d for length %d", reload, cap(set), len(set))
			}
		}
	}
	if !rejected {
		t.Fatalf("delta reloads never hit the key snapshot budget after %d loads", maxLoads)
	}
	if registry.keyRefs > maxHLSKeySnapshotRefs {
		t.Fatalf("rejected reload left %d retained key refs, want at most %d", registry.keyRefs, maxHLSKeySnapshotRefs)
	}
}

// TestWave5HLSBackfillScansOlderWindowOnce is the P2 regression for the
// interior-gap backfill rescanning the whole older window for every gap under
// the registry mutex. The walk must inspect each older run a bounded number of
// times regardless of how many interior gaps the newer generation has.
func TestWave5HLSBackfillScansOlderWindowOnce(t *testing.T) {
	const gaps = 4000
	prior := hlsPlaylistGeneration{
		hasWindow:        true,
		windowStart:      100,
		hasFirstExplicit: true,
		firstExplicit:    100 + 2*gaps,
		segments:         make([]hlsSegmentRun, 0, gaps),
	}
	for i := range gaps {
		seq := uint64(100 + 2*i)
		prior.segments = append(prior.segments, hlsSegmentRun{first: seq, last: seq})
	}
	older := hlsPlaylistGeneration{hasWindow: true, segments: make([]hlsSegmentRun, 0, gaps)}
	for i := range gaps {
		seq := uint64(101 + 2*i)
		older.segments = append(older.segments, hlsSegmentRun{first: seq, last: seq})
	}

	backfilled, visits := backfillHLSSkippedSegmentsScanned(prior, older)
	if visits > 4*gaps {
		t.Fatalf("interior-gap backfill inspected %d older runs for %d gaps, want a single linear pass", visits, gaps)
	}
	covered := 0
	for _, run := range backfilled.segments {
		covered += int(run.last - run.first + 1)
	}
	if want := 2 * gaps; covered != want {
		t.Fatalf("backfilled window covers %d media sequences, want %d", covered, want)
	}
}

func BenchmarkWave5HLSBackfillInteriorGaps(b *testing.B) {
	const gaps = 4096
	prior := hlsPlaylistGeneration{
		hasWindow:        true,
		windowStart:      100,
		hasFirstExplicit: true,
		firstExplicit:    100 + 2*gaps,
		segments:         make([]hlsSegmentRun, 0, gaps),
	}
	for i := range gaps {
		seq := uint64(100 + 2*i)
		prior.segments = append(prior.segments, hlsSegmentRun{first: seq, last: seq})
	}
	older := hlsPlaylistGeneration{hasWindow: true, segments: make([]hlsSegmentRun, 0, gaps)}
	for i := range gaps {
		seq := uint64(101 + 2*i)
		older.segments = append(older.segments, hlsSegmentRun{first: seq, last: seq})
	}
	base := prior.segments
	b.ResetTimer()
	for range b.N {
		candidate := prior
		candidate.segments = append([]hlsSegmentRun(nil), base...)
		backfillHLSSkippedSegmentsScanned(candidate, older)
	}
}

// TestWave5LANUploadReservesCumulativeMultipartPeak is the P2 regression for
// the multipart reservation accounting: budgeting each payload part against the
// same single-buffer peak ignored the buffers that remain live while the next
// part grows. An 8 MiB file followed by a 16 MiB content part peaks at 64 MiB
// (16 MiB retained + 16 MiB old + 32 MiB new), not at the 56 MiB a single
// request estimate suggests.
func TestWave5LANUploadReservesCumulativeMultipartPeak(t *testing.T) {
	const (
		fileSize    = 8<<20 + 1
		contentSize = 16<<20 + 1
	)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	filePart, err := writer.CreateFormFile("file", "huge.m3u")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := filePart.Write(bytes.Repeat([]byte("f"), fileSize)); err != nil {
		t.Fatal(err)
	}
	contentPart, err := writer.CreateFormField("content")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := contentPart.Write(bytes.Repeat([]byte("c"), contentSize)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	payload := body.String()

	expected := int64(len(payload)) + int64(len(defaultLANUploadTitle)) + lanUploadMetadataOverheadBytes
	naive := lanUploadBufferPeakBytes(expected)
	const cumulativePeak = int64(64 << 20) // 16 MiB retained file buffer + 16 MiB + 32 MiB at the content part's last growth.
	if naive >= cumulativePeak {
		t.Fatalf("fixture does not distinguish cumulative peak: single-buffer estimate %d >= %d", naive, cumulativePeak)
	}

	start := func(t *testing.T, limit int64) *LANUploadServer {
		t.Helper()
		srv, err := StartLANUploadServer("127.0.0.1:0", func(string, []byte) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = srv.Close() })
		srv.pending.mu.Lock()
		srv.pending.limit = limit
		srv.pending.mu.Unlock()
		return srv
	}

	t.Run("single-buffer estimate is rejected", func(t *testing.T) {
		srv := start(t, naive)
		if status := wave5PostLANUpload(t, srv, writer.FormDataContentType(), payload); status != http.StatusServiceUnavailable {
			t.Fatalf("upload with %d-byte budget = HTTP %d, want 503 for the %d-byte cumulative peak", naive, status, cumulativePeak)
		}
	})
	t.Run("cumulative peak is accepted", func(t *testing.T) {
		srv := start(t, cumulativePeak)
		if status := wave5PostLANUpload(t, srv, writer.FormDataContentType(), payload); status != http.StatusOK {
			t.Fatalf("upload with %d-byte budget = HTTP %d, want 200", cumulativePeak, status)
		}
	})
}

// TestWave5LANUploadChargesUnverifiedFormBody is the P2 regression for the
// urlencoded form body being decoded before any reservation existed: an
// unverified LAN peer could pin parse buffers outside the pending budget.
func TestWave5LANUploadChargesUnverifiedFormBody(t *testing.T) {
	srv, err := StartLANUploadServer("127.0.0.1:0", func(string, []byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	body := "token=" + url.QueryEscape(srv.Token()) + "&content=" + strings.Repeat("a", 1<<20)
	reader, writer := io.Pipe()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, strings.SplitN(srv.UploadURL(), "?", 2)[0], reader)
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

	// The token sits in the body, so the handler must read (and reserve) the
	// body before it can verify the upload. Keep the body incomplete while the
	// reservation is inspected.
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

func TestWave5LANUploadChargesVerifiedFormGrowth(t *testing.T) {
	srv, err := StartLANUploadServer("127.0.0.1:0", func(string, []byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	content := strings.Repeat("a", 1<<20)
	body := "title=t&content=" + content
	limit := int64(len(content) - 1)
	srv.pending.mu.Lock()
	srv.pending.limit = limit
	srv.pending.mu.Unlock()

	if status := wave5PostLANUpload(t, srv, "application/x-www-form-urlencoded", body); status != http.StatusServiceUnavailable {
		t.Fatalf("urlencoded upload with %d-byte budget = HTTP %d, want 503 when the decoded content cannot fit", limit, status)
	}
}

// TestWave5HLSLLHLSPartProgressBeatsLaterWindowStart is the P2 regression for
// comparing LL-HLS progress: at the same ending media sequence, a reload whose
// window merely starts later must not replace a generation that has more
// trailing parts.
func TestWave5HLSLLHLSPartProgressBeatsLaterWindowStart(t *testing.T) {
	const windowSize = 4500
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	root := registry.RegisterRoot(base.String(), HLSVariables{})
	playlist := func(sequence uint64, count, parts int) string {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
		fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", sequence)
		for i := range count {
			fmt.Fprintf(&b, "#EXTINF:2,\n/live/%d.ts\n", sequence+uint64(i))
		}
		for part := range parts {
			fmt.Fprintf(&b, "#EXT-X-PART:DURATION=0.5,URI=\"/live/part-%d.m4s\"\n", part)
		}
		return b.String()
	}
	first, err := rewriteSameOriginProxyPlaylistWithFetchSeq(playlist(100, windowSize, 2), base, HLSVariables{}, &registry, true, root, 1)
	if err != nil {
		t.Fatalf("first reload: %v", err)
	}
	parts := wave5TagTokens(t, first, "#EXT-X-PART")
	if len(parts) != 2 {
		t.Fatalf("first reload parts = %d, want 2", len(parts))
	}

	// Same ending media sequence (4599) but the window starts ten segments
	// later and only one trailing part remains.
	second, err := rewriteSameOriginProxyPlaylistWithFetchSeq(playlist(110, windowSize-10, 1), base, HLSVariables{}, &registry, true, root, 2)
	if err != nil {
		t.Fatalf("stale reload must still answer: %v", err)
	}
	if got := len(wave5TagTokens(t, second, "#EXT-X-PART")); got != 1 {
		t.Fatalf("stale reload answered with %d parts, want its own 1", got)
	}
	generation, ok := registry.generations[root]
	if !ok {
		t.Fatal("root generation missing")
	}
	if generation.windowStart != 100 || generation.trailingParts != 2 {
		t.Fatalf("retained window starts at %d with %d parts, want the higher-progress 100/2", generation.windowStart, generation.trailingParts)
	}
	if generation.fetchSeq != 1 {
		t.Fatalf("stale reload raised the retained fetch order to %d", generation.fetchSeq)
	}
	for _, token := range parts {
		if _, _, ok := registry.Lookup(token); !ok {
			t.Fatalf("retained part %s was evicted by the later-starting stale reload", token)
		}
	}
}

// TestWave5HLSLLHLSAcceptedPartProgressKeepsOwnFetchSeq is the P2 regression
// for fetch-order inflation: a reload accepted for its part progress must store
// its own fetch order, otherwise a later request that reaches the same progress
// looks stale.
func TestWave5HLSLLHLSAcceptedPartProgressKeepsOwnFetchSeq(t *testing.T) {
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	root := registry.RegisterRoot(base.String(), HLSVariables{})
	playlist := func(parts int) string {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:100\n")
		for seq := 100; seq < 102; seq++ {
			fmt.Fprintf(&b, "#EXTINF:2,\n/live/%d.ts\n", seq)
		}
		for part := range parts {
			fmt.Fprintf(&b, "#EXT-X-PART:DURATION=0.5,URI=\"/live/part-%d.m4s\"\n", part)
		}
		return b.String()
	}
	commit := func(parts int, fetchSeq uint64) {
		t.Helper()
		if _, err := rewriteSameOriginProxyPlaylistWithFetchSeq(playlist(parts), base, HLSVariables{}, &registry, true, root, fetchSeq); err != nil {
			t.Fatalf("fetch %d: %v", fetchSeq, err)
		}
	}

	commit(1, 10)
	// Higher part progress wins even though this fetch started earlier.
	commit(2, 8)
	generation := registry.generations[root]
	if generation.trailingParts != 2 || generation.fetchSeq != 8 {
		t.Fatalf("accepted reload stored parts=%d fetch=%d, want parts=2 fetch=8", generation.trailingParts, generation.fetchSeq)
	}
	// The same progress from a later fetch must be accepted against the fetch
	// order that actually supplied the retained URLs, not the inflated 10.
	commit(2, 9)
	generation = registry.generations[root]
	if generation.trailingParts != 2 || generation.fetchSeq != 9 {
		t.Fatalf("equal-progress fetch 9 stored parts=%d fetch=%d, want parts=2 fetch=9", generation.trailingParts, generation.fetchSeq)
	}
}

// TestWave5HLSDeadDetachedGenerationIsNotPromoted is the P2 regression for a
// master refresh promoting a rendition-report generation whose URLs were
// evicted long ago: the dead dependencies counted against capacity and could
// reject the refresh for URLs the proxy can never serve.
func TestWave5HLSDeadDetachedGenerationIsNotPromoted(t *testing.T) {
	const (
		liveSegments   = 500
		reportSegments = 3844
	)
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	root := registry.RegisterRoot(base.String(), HLSVariables{})
	commit := func(owner, text string, fetchSeq uint64) (string, error) {
		return rewriteSameOriginProxyPlaylistWithFetchSeq(text, base, HLSVariables{}, &registry, true, owner, fetchSeq)
	}

	master, err := commit(root, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/primary\n", 1)
	if err != nil {
		t.Fatalf("master: %v", err)
	}
	variants := wave5PlainTokens(master)
	if len(variants) != 1 {
		t.Fatalf("master variants = %d, want 1", len(variants))
	}
	primaryToken := variants[0]

	var primary strings.Builder
	primary.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:100\n")
	for i := range liveSegments {
		fmt.Fprintf(&primary, "#EXTINF:2,\n/primary/%d.ts\n", i)
	}
	primary.WriteString("#EXT-X-RENDITION-REPORT:URI=\"/report\",LAST-MSN=100\n")
	primaryBody, err := commit(primaryToken, primary.String(), 2)
	if err != nil {
		t.Fatalf("primary: %v", err)
	}
	reports := wave5TagTokens(t, primaryBody, "#EXT-X-RENDITION-REPORT")
	if len(reports) != 1 {
		t.Fatalf("rendition reports = %d, want 1", len(reports))
	}
	reportToken := reports[0]

	// The detached generation holds 2*reportSegments distinct targets: one
	// segment and one key per media sequence, so promoting it adds more tokens
	// than the live graph can protect at once.
	var report strings.Builder
	report.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:100\n")
	for i := range reportSegments {
		fmt.Fprintf(&report, "#EXT-X-KEY:METHOD=AES-128,KEYFORMAT=\"k\",URI=\"/key/%d.bin\"\n#EXTINF:2,\n/report/%d.m4s\n", i, i)
	}
	reportBody, err := commit(reportToken, report.String(), 3)
	if err != nil {
		t.Fatalf("detached report rendition: %v", err)
	}
	if _, ok := registry.generations[reportToken]; ok {
		t.Fatal("report-only rendition unexpectedly reachable from the root")
	}
	if _, ok := registry.recentGens[reportToken]; !ok {
		t.Fatal("report-only rendition was not cached as a detached generation")
	}
	reportSegRefs := wave5MediaReferences(reportBody)
	reportKeyTokens := wave5TagTokens(t, reportBody, "#EXT-X-KEY")
	if len(reportSegRefs) != reportSegments || len(reportKeyTokens) != reportSegments {
		t.Fatalf("report rendition segments=%d keys=%d, want %d", len(reportSegRefs), len(reportKeyTokens), reportSegments)
	}
	firstReportSegment := wave5RewrittenToken(t, reportSegRefs[0])

	// FIFO pressure: the primary graph is protected, the detached rendition's
	// own URLs are not, so they are the first entries the LRU trim evicts.
	for i := 0; i < maxHLSProxyTargets+16; i++ {
		registry.Register(fmt.Sprintf("https://origin.example/filler/%d.ts", i), HLSVariables{})
	}
	if _, _, ok := registry.Lookup(firstReportSegment); ok {
		t.Fatal("detached rendition dependency survived the eviction pressure")
	}

	// The refresh lists the rendition as a regular variant and adds two new
	// variants. A promotion of the dead generation would protect 7688 dead
	// tokens next to the 505 live ones and overflow the registry.
	refreshed, err := commit(root, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/primary\n#EXT-X-STREAM-INF:BANDWIDTH=2\n/report\n#EXT-X-STREAM-INF:BANDWIDTH=3\n/new-a\n#EXT-X-STREAM-INF:BANDWIDTH=4\n/new-b\n", 4)
	if err != nil {
		t.Fatalf("master refresh rejected because of a dead detached generation: %v", err)
	}
	refs := wave5PlainTokens(refreshed)
	if len(refs) != 4 {
		t.Fatalf("refreshed master variants = %d, want 4", len(refs))
	}
	for _, token := range refs {
		if _, _, ok := registry.Lookup(token); !ok {
			t.Fatalf("master variant %s is not live after the refresh", token)
		}
	}
	if _, ok := registry.generations[reportToken]; ok {
		t.Fatal("dead detached generation was promoted into the reachable graph")
	}
	if _, ok := registry.recentGens[reportToken]; ok {
		t.Fatal("dead detached generation was kept in the detached cache")
	}
}

// TestWave5HLSRewritesCROnlyPlaylist is the P2 regression for a CR-only
// playlist recognized by the sniffer but split as a single line by the rewriter,
// leaving every URI unproxied.
func TestWave5HLSRewritesCROnlyPlaylist(t *testing.T) {
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/live/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	root := registry.RegisterRoot(base.String(), HLSVariables{})
	playlist := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-TARGETDURATION:2",
		"#EXT-X-MEDIA-SEQUENCE:100",
		`#EXT-X-KEY:METHOD=AES-128,URI="/key.bin"`,
		`#EXT-X-MAP:URI="/init.mp4"`,
		"#EXTINF:2,",
		"/seg/100.ts",
		"#EXTINF:2,",
		"/seg/101.ts",
		`#EXT-X-PART:DURATION=0.5,URI="/seg/101.0.m4s"`,
		"",
	}, "\r")
	if strings.ContainsRune(playlist, '\n') {
		t.Fatal("fixture unexpectedly contains a line feed")
	}

	body, err := rewriteSameOriginProxyPlaylistWithFetchSeq(playlist, base, HLSVariables{}, &registry, true, root, 1)
	if err != nil {
		t.Fatalf("CR-only playlist rewrite: %v", err)
	}
	if strings.ContainsRune(body, '\r') {
		t.Fatal("rewritten playlist still contains a bare carriage return")
	}
	segments := wave5MediaReferences(body)
	keys := wave5TagTokens(t, body, "#EXT-X-KEY")
	maps := wave5TagTokens(t, body, "#EXT-X-MAP")
	parts := wave5TagTokens(t, body, "#EXT-X-PART")
	if len(segments) != 2 || len(keys) != 1 || len(maps) != 1 || len(parts) != 1 {
		t.Fatalf("CR-only rewrite segments=%d keys=%d maps=%d parts=%d, want 2/1/1/1", len(segments), len(keys), len(maps), len(parts))
	}
	want := map[string]string{
		wave5RewrittenToken(t, segments[0]): "https://origin.example/seg/100.ts",
		wave5RewrittenToken(t, segments[1]): "https://origin.example/seg/101.ts",
		keys[0]:                             "https://origin.example/key.bin",
		maps[0]:                             "https://origin.example/init.mp4",
		parts[0]:                            "https://origin.example/seg/101.0.m4s",
	}
	for token, wantURL := range want {
		got, _, ok := registry.Lookup(token)
		if !ok || got != wantURL {
			t.Errorf("CR-only playlist token %s resolved to %q live=%v, want %q", token, got, ok, wantURL)
		}
	}
}
