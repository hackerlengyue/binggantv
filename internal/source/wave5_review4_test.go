package source

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func wave5RewrittenToken(t *testing.T, ref string) string {
	t.Helper()
	token, ok := strings.CutPrefix(strings.TrimSpace(ref), "/p/")
	if !ok {
		t.Fatalf("reference %q is not a proxy capability", ref)
	}
	token, _, _ = strings.Cut(token, ".")
	return token
}

func wave5PlainTokens(body string) []string {
	var out []string
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if token, ok := strings.CutPrefix(line, "/p/"); ok {
			token, _, _ = strings.Cut(token, ".")
			out = append(out, token)
		}
	}
	return out
}

func wave5TagTokens(t *testing.T, body, tag string) []string {
	t.Helper()
	var out []string
	for line := range strings.SplitSeq(body, "\n") {
		attrs, ok := strings.CutPrefix(line, tag+":")
		if !ok {
			continue
		}
		if uri := ParseHLSAttrList(attrs)["URI"]; uri != "" {
			out = append(out, wave5RewrittenToken(t, uri))
		}
	}
	return out
}

// TestWave5HLSKeySnapshotsAreInternedAndBounded is the P1 regression: a
// playlist that keeps changing its active key set used to retain one fresh
// slice of every active key per change, which grows quadratically while the
// registry only counts targets and runs.
func TestWave5HLSKeySnapshotsAreInternedAndBounded(t *testing.T) {
	var window hlsMediaWindow
	addSet := func(seg, first, second string) {
		window.beginActiveKey("identity")
		window.setActiveKey(first)
		window.beginActiveKey("drm")
		window.setActiveKey(second)
		window.addSegment(seg)
	}
	addSet("s1", "a", "b")
	addSet("s2", "b", "c")
	addSet("s3", "a", "b")
	addSet("s4", "b", "c")
	if window.invalid {
		t.Fatal("small rotating key set marked the window invalid")
	}
	if window.keyRefs != 4 || len(window.keySets) != 2 {
		t.Fatalf("interned key snapshots = %d refs in %d sets, want 2 sets of 2 refs", window.keyRefs, len(window.keySets))
	}
	for _, set := range window.keySets {
		if cap(set) != len(set) {
			t.Errorf("interned snapshot retains excess capacity %d for length %d", cap(set), len(set))
		}
	}

	var growing hlsMediaWindow
	for i := range 512 {
		format := fmt.Sprintf("format-%d", i)
		growing.beginActiveKey(format)
		growing.setActiveKey(fmt.Sprintf("token-%d", i))
		growing.addSegment(fmt.Sprintf("seg-%d", i))
	}
	if !growing.keyBudgetExceeded {
		t.Fatal("window with a growing key-format set never hit the key snapshot budget")
	}
	if growing.keyRefs > maxHLSKeySnapshotRefs {
		t.Fatalf("retained key refs = %d, want at most %d", growing.keyRefs, maxHLSKeySnapshotRefs)
	}
	retained := 0
	for _, set := range growing.keySets {
		retained += len(set)
		if cap(set) != len(set) {
			t.Errorf("retained snapshot has capacity %d for length %d", cap(set), len(set))
		}
	}
	if retained != growing.keyRefs {
		t.Fatalf("retained snapshot refs = %d, tracked = %d", retained, growing.keyRefs)
	}
	// The quadratic total would be 512*513/2 = 131328 refs.
	if growing.keyRefs >= 512*513/2/4 {
		t.Fatalf("key retention %d is not bounded well below the quadratic total", growing.keyRefs)
	}
}

// TestWave5SnifferDoesNotCacheTruncatedPartialRange is the P2 regression for a
// 206 whose Content-Length matches Content-Range but whose connection closes
// early. Go reports io.ErrUnexpectedEOF; the sniffer used to treat the decisive
// prefix as a complete stream and cache it.
func TestWave5SnifferDoesNotCacheTruncatedPartialRange(t *testing.T) {
	const manifest = "#EXTM3U\n#EXT-X-TARGETDURATION:8\n#EXTINF:8,\nseg.ts\n"
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes 0-4095/4096")
			w.Header().Set("Content-Length", "4096")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, manifest) // Fewer bytes than promised.
			return
		}
		_, _ = io.WriteString(w, manifest)
	}))
	t.Cleanup(srv.Close)

	sniffer := NewPlaylistSniffer(srv.Client())
	out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
	if hits.Load() != 2 {
		t.Fatalf("truncated ranged sniff made %d requests, want a synthetic-range retry", hits.Load())
	}
	if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
		t.Fatalf("sniff after full retry = %+v", out)
	}
	if again := sniffer.Sniff(t.Context(), srv.URL, nil, ""); hits.Load() != 2 || again.Kind != SniffOutcomeSingleStream {
		t.Fatalf("cached sniff = %+v after %d requests", again, hits.Load())
	}

	// A caller-supplied Range cannot be retried without Range, so the truncated
	// body must stay uncacheable.
	hits.Store(0)
	explicit := sniffer.Sniff(t.Context(), srv.URL, map[string]string{"Range": "bytes=0-4095"}, "")
	if explicit.Kind != SniffOutcomeRejected || explicit.Cacheable || hits.Load() != 1 {
		t.Fatalf("explicit-range truncated sniff = %+v after %d requests", explicit, hits.Load())
	}
}

// TestWave5SnifferAcceptsCompleteGzipPartial is the P2 regression for a gzip
// 206 that covers the whole declared representation: the decoded prefix is
// shorter than the wire span, so completeness must be proven by the validated
// wire byte count instead of !resp.Uncompressed. The minimal M3U is not
// decisive on its own, which is exactly the case that used to be rejected as
// inconclusive and retried.
func TestWave5SnifferAcceptsCompleteGzipPartial(t *testing.T) {
	const manifest = "#EXTM3U\n"
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := io.WriteString(gz, manifest); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		if r.Header.Get("Range") == "" {
			_, _ = io.WriteString(w, manifest)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", compressed.Len()-1, compressed.Len()))
		w.Header().Set("Content-Length", strconv.Itoa(compressed.Len()))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(compressed.Bytes())
	}))
	t.Cleanup(srv.Close)

	sniffer := NewPlaylistSniffer(srv.Client())
	out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
	if out.Kind != SniffOutcomePlaylist || !out.Cacheable || out.StatusCode != http.StatusPartialContent {
		t.Fatalf("complete gzip 206 = %+v", out)
	}
	if hits.Load() != 1 {
		t.Fatalf("complete gzip 206 made %d requests, want no retry", hits.Load())
	}
	_ = sniffer.Sniff(t.Context(), srv.URL, nil, "")
	if hits.Load() != 1 {
		t.Fatalf("complete gzip 206 was not cached (%d requests)", hits.Load())
	}
}

// TestWave5HLSDeltaReloadPreservesMapDeclarationKeys is the P2 regression for
// RFC 8216bis §4.4.4.4: the EXT-X-MAP is decrypted with the EXT-X-KEY active
// when it was declared. A later delta that omits that key must still retain it.
func TestWave5HLSDeltaReloadPreservesMapDeclarationKeys(t *testing.T) {
	const (
		windowSize = 4500
		auxSize    = maxHLSProxyTargets - windowSize - 16
	)
	var phase atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\n/live\n#EXT-X-STREAM-INF:BANDWIDTH=2000\n/aux\n")
		case "/live":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
			switch phase.Load() {
			case 0:
				// The map is declared under key A, then the media segments
				// rotate to key B before the first segment.
				io.WriteString(w, "#EXT-X-MEDIA-SEQUENCE:100\n")
				io.WriteString(w, "#EXT-X-KEY:METHOD=AES-128,URI=\"/keyA.bin\"\n")
				io.WriteString(w, "#EXT-X-MAP:URI=\"/initA.mp4\"\n")
				io.WriteString(w, "#EXT-X-KEY:METHOD=AES-128,URI=\"/keyB.bin\"\n")
				for i := range windowSize {
					fmt.Fprintf(w, "#EXTINF:2,\n/live/%d.m4s\n", i)
				}
			default:
				// The delta skips the map's key A entirely and rotates the
				// explicit tail to key C.
				io.WriteString(w, "#EXT-X-MEDIA-SEQUENCE:120\n")
				io.WriteString(w, "#EXT-X-SKIP:SKIPPED-SEGMENTS=4480\n")
				io.WriteString(w, "#EXT-X-KEY:METHOD=AES-128,URI=\"/keyC.bin\"\n")
				io.WriteString(w, "#EXT-X-MAP:URI=\"/initC.mp4\"\n")
				for i := 4600; i < 4620; i++ {
					fmt.Fprintf(w, "#EXTINF:2,\n/live/%d.m4s\n", i)
				}
			}
		case "/aux":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
			for i := range auxSize {
				fmt.Fprintf(w, "#EXTINF:2,\n/aux/%d.ts\n", i)
			}
		default:
			io.WriteString(w, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	local := wave5Proxy(t, srv.URL+"/master.m3u8")
	resp, body := wave5ProxyGet(t, local, nil)
	refs := wave5MediaReferences(body)
	if resp.StatusCode != http.StatusOK || len(refs) != 2 {
		t.Fatalf("master = HTTP %d %q", resp.StatusCode, body)
	}
	live, aux := wave5LocalTarget(t, local, refs[0]), wave5LocalTarget(t, local, refs[1])

	resp, fullBody := wave5ProxyGet(t, live, nil)
	fullSegs := wave5MediaReferences(fullBody)
	fullKeys := wave5TagTokens(t, fullBody, "#EXT-X-KEY")
	fullMaps := wave5TagTokens(t, fullBody, "#EXT-X-MAP")
	if resp.StatusCode != http.StatusOK || len(fullSegs) != windowSize || len(fullKeys) != 2 || len(fullMaps) != 1 {
		t.Fatalf("full live = HTTP %d segs=%d keys=%d maps=%d", resp.StatusCode, len(fullSegs), len(fullKeys), len(fullMaps))
	}
	// Touch expired segments so they sit ahead of the map's key in the LRU.
	for i := range 20 {
		wave5AssertSegment(t, local, fullSegs[i], fmt.Sprintf("/live/%d.m4s", i))
	}

	phase.Store(1)
	resp, deltaBody := wave5ProxyGet(t, live+"?_HLS_skip=YES", nil)
	deltaKeys := wave5TagTokens(t, deltaBody, "#EXT-X-KEY")
	deltaMaps := wave5TagTokens(t, deltaBody, "#EXT-X-MAP")
	if resp.StatusCode != http.StatusOK || len(deltaKeys) != 1 || len(deltaMaps) != 1 {
		t.Fatalf("delta live = HTTP %d keys=%d maps=%d", resp.StatusCode, len(deltaKeys), len(deltaMaps))
	}

	resp, body = wave5ProxyGet(t, aux, nil)
	if got := len(wave5MediaReferences(body)); resp.StatusCode != http.StatusOK || got != auxSize {
		t.Fatalf("aux = HTTP %d with %d refs", resp.StatusCode, got)
	}

	// keyA decrypts the retained map; keyB decrypts the retained segments;
	// the delta's own keyC/initC stay live as well.
	wave5AssertSegment(t, local, fullKeys[0], "/keyA.bin")
	wave5AssertSegment(t, local, fullKeys[1], "/keyB.bin")
	wave5AssertSegment(t, local, fullMaps[0], "/initA.mp4")
	wave5AssertSegment(t, local, deltaKeys[0], "/keyC.bin")
	wave5AssertSegment(t, local, deltaMaps[0], "/initC.mp4")
	wave5AssertSegment(t, local, fullSegs[20], "/live/20.m4s")
	wave5AssertSegment(t, local, fullSegs[4469], "/live/4469.m4s")

	resp, _ = wave5ProxyGet(t, wave5LocalTarget(t, local, fullSegs[0]), nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("expired segment 0 = HTTP %d, want 403", resp.StatusCode)
	}
}

// TestWave5HLSOutOfOrderBackfillFillsInteriorSkippedGap is the P2 regression
// for a delayed full reload covering sequences inside a newer delta's skipped
// interval, after its first retained run.
func TestWave5HLSOutOfOrderBackfillFillsInteriorSkippedGap(t *testing.T) {
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	root := registry.RegisterRoot(base.String(), HLSVariables{})
	commit := func(text string, fetchSeq uint64) string {
		t.Helper()
		body, err := rewriteSameOriginProxyPlaylistWithFetchSeq(text, base, HLSVariables{}, &registry, true, root, fetchSeq)
		if err != nil {
			t.Fatalf("commit fetch %d: %v", fetchSeq, err)
		}
		return body
	}
	segmentPlaylist := func(sequence uint64, dir string, first, count int) string {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
		fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", sequence)
		for i := first; i < first+count; i++ {
			fmt.Fprintf(&b, "#EXTINF:2,\n/%s/%d.ts\n", dir, i)
		}
		return b.String()
	}

	commit(segmentPlaylist(100, "full", 100, 3), 1)
	// Delta: skips [101,106), retains 101-102 from the previous window and
	// explicitly lists 106-107.
	commit("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:101\n#EXT-X-SKIP:SKIPPED-SEGMENTS=5\n#EXTINF:2,\n/delta/106.ts\n#EXTINF:2,\n/delta/107.ts\n", 2)
	// Delayed full reload covers 103-105, the interior of the skipped interval.
	commit(segmentPlaylist(103, "old", 103, 3), 1)

	generation, ok := registry.generations[root]
	if !ok {
		t.Fatal("root generation missing after out-of-order backfill")
	}
	covered := make(map[uint64]string)
	for _, run := range generation.segments {
		for seq := run.first; seq <= run.last; seq++ {
			covered[seq] = run.token
		}
	}
	for seq := uint64(101); seq <= 107; seq++ {
		if _, ok := covered[seq]; !ok {
			t.Errorf("media sequence %d missing from the merged window", seq)
		}
	}
	wantURLs := map[uint64]string{
		101: "https://origin.example/full/101.ts",
		102: "https://origin.example/full/102.ts",
		103: "https://origin.example/old/103.ts",
		104: "https://origin.example/old/104.ts",
		105: "https://origin.example/old/105.ts",
		106: "https://origin.example/delta/106.ts",
		107: "https://origin.example/delta/107.ts",
	}
	for seq, want := range wantURLs {
		token, ok := covered[seq]
		if !ok {
			continue
		}
		got, _, live := registry.Lookup(token)
		if !live || got != want {
			t.Errorf("sequence %d URL = %q live=%v, want %q", seq, got, live, want)
		}
	}
	if generation.fetchSeq != 2 {
		t.Errorf("stale reload changed retained fetchSeq to %d, want the delta's 2", generation.fetchSeq)
	}
}

// TestWave5HLSStaleReloadDoesNotRaiseFetchSeq is the P2 regression for the
// stale-reload fetch order: rejecting fetch 3 (an older window) must not make
// fetch 2 look stale afterwards.
func TestWave5HLSStaleReloadDoesNotRaiseFetchSeq(t *testing.T) {
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	root := registry.RegisterRoot(base.String(), HLSVariables{})
	commit := func(text string, fetchSeq uint64) string {
		t.Helper()
		body, err := rewriteSameOriginProxyPlaylistWithFetchSeq(text, base, HLSVariables{}, &registry, true, root, fetchSeq)
		if err != nil {
			t.Fatalf("commit fetch %d: %v", fetchSeq, err)
		}
		return body
	}
	playlist := func(sequence int, generation int) string {
		return fmt.Sprintf("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXTINF:2,\n/v/%d.ts?gen=%d\n", sequence, sequence, generation)
	}

	first := commit(playlist(100, 1), 1)
	firstToken := wave5RewrittenToken(t, wave5MediaReferences(first)[0])
	commit(playlist(90, 3), 3)
	if generation, ok := registry.generations[root]; !ok || generation.fetchSeq != 1 {
		t.Fatalf("stale fetch 3 changed the stored generation: %+v", generation)
	}

	refreshed := commit(playlist(100, 2), 2)
	refreshedToken := wave5RewrittenToken(t, wave5MediaReferences(refreshed)[0])
	generation, ok := registry.generations[root]
	if !ok {
		t.Fatal("root generation missing after refreshed fetch")
	}
	if generation.fetchSeq != 2 {
		t.Fatalf("stored fetchSeq = %d, want 2 (fetch 2 must not look stale)", generation.fetchSeq)
	}
	if len(generation.segments) != 1 || generation.segments[0].token != refreshedToken || refreshedToken == firstToken {
		t.Fatalf("retained segment token = %v, want refreshed token %s", generation.segments, refreshedToken)
	}
}

// TestWave5HLSMasterPromotesReportOnlyRendition is the P2 regression for a
// rendition first discovered through EXT-X-RENDITION-REPORT and later listed as
// a regular variant: its already-published URLs must become protected.
func TestWave5HLSMasterPromotesReportOnlyRendition(t *testing.T) {
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	root := registry.RegisterRoot(base.String(), HLSVariables{})
	commitAs := func(owner, text string, fetchSeq uint64) string {
		t.Helper()
		body, err := rewriteSameOriginProxyPlaylistWithFetchSeq(text, base, HLSVariables{}, &registry, true, owner, fetchSeq)
		if err != nil {
			t.Fatalf("commit fetch %d: %v", fetchSeq, err)
		}
		return body
	}

	master := commitAs(root, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/primary\n#EXT-X-STREAM-INF:BANDWIDTH=2\n/aux\n", 1)
	variants := wave5PlainTokens(master)
	if len(variants) != 2 {
		t.Fatalf("master variants = %d", len(variants))
	}
	primary := commitAs(variants[0], "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n/primary/0.ts\n#EXT-X-RENDITION-REPORT:URI=\"/report\",LAST-MSN=0\n", 2)
	reports := wave5TagTokens(t, primary, "#EXT-X-RENDITION-REPORT")
	if len(reports) != 1 {
		t.Fatalf("rendition reports = %d", len(reports))
	}
	reportToken := reports[0]
	report := commitAs(reportToken, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:100\n#EXTINF:2,\n/report/a.m4s\n#EXTINF:2,\n/report/b.m4s\n#EXTINF:2,\n/report/c.m4s\n", 3)
	reportSegments := wave5PlainTokens(report)
	if len(reportSegments) != 3 {
		t.Fatalf("report segments = %d", len(reportSegments))
	}
	if _, ok := registry.generations[reportToken]; ok {
		t.Fatal("report-only rendition unexpectedly reachable from the root")
	}
	if _, ok := registry.recentGens[reportToken]; !ok {
		t.Fatal("report-only rendition was not cached as a detached generation")
	}

	// The refreshed master now lists the report URL as a regular variant.
	commitAs(root, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/primary\n#EXT-X-STREAM-INF:BANDWIDTH=2\n/aux\n#EXT-X-STREAM-INF:BANDWIDTH=3\n/report\n", 4)
	if _, ok := registry.generations[reportToken]; !ok {
		t.Fatal("promoted rendition generation is missing from the reachable graph")
	}
	if _, ok := registry.recentGens[reportToken]; ok {
		t.Fatal("promoted rendition is still budgeted as a detached generation")
	}

	// Fill the registry completely and force one more insertion: the promoted
	// rendition's published segments must be protected from the LRU trim.
	for i := 0; len(registry.targets) < maxHLSProxyTargets; i++ {
		registry.Register(fmt.Sprintf("https://origin.example/filler/%d.ts", i), HLSVariables{})
	}
	registry.Register("https://origin.example/filler/overflow.ts", HLSVariables{})
	for _, token := range reportSegments {
		if _, _, ok := registry.Lookup(token); !ok {
			t.Fatalf("promoted rendition segment %s was evicted under registry pressure", token)
		}
	}
}

// TestWave5HLSStaleReportReloadKeepsNewerParts is the P2 regression for a stale
// reload of a report-only rendition evicting the newer generation's LL-HLS
// parts and segment URLs.
func TestWave5HLSStaleReportReloadKeepsNewerParts(t *testing.T) {
	const windowSize = 4500
	var registry HLSProxyTargets
	base, err := url.Parse("https://origin.example/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	root := registry.RegisterRoot(base.String(), HLSVariables{})
	commitAs := func(owner, text string, fetchSeq uint64) string {
		t.Helper()
		body, err := rewriteSameOriginProxyPlaylistWithFetchSeq(text, base, HLSVariables{}, &registry, true, owner, fetchSeq)
		if err != nil {
			t.Fatalf("commit fetch %d: %v", fetchSeq, err)
		}
		return body
	}

	master := commitAs(root, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/primary\n#EXT-X-STREAM-INF:BANDWIDTH=2\n/aux\n", 1)
	variants := wave5PlainTokens(master)
	if len(variants) != 2 {
		t.Fatalf("master variants = %d", len(variants))
	}
	primaryBody := commitAs(variants[0], "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n/primary/0.ts\n#EXT-X-RENDITION-REPORT:URI=\"/report\",LAST-MSN=0\n", 2)
	reports := wave5TagTokens(t, primaryBody, "#EXT-X-RENDITION-REPORT")
	if len(reports) != 1 {
		t.Fatalf("rendition reports = %d", len(reports))
	}
	reportToken := reports[0]

	reportPlaylist := func(dir string, parts int, fetchSeq uint64) (string, error) {
		t.Helper()
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:100\n")
		for i := range windowSize {
			fmt.Fprintf(&b, "#EXTINF:2,\n/report/%s/%d.m4s\n", dir, i)
		}
		for p := range parts {
			fmt.Fprintf(&b, "#EXT-X-PART:DURATION=0.5,URI=\"/report/%s/part-%d.m4s\"\n", dir, p)
		}
		return rewriteSameOriginProxyPlaylistWithFetchSeq(b.String(), base, HLSVariables{}, &registry, true, reportToken, fetchSeq)
	}
	newerBody, err := reportPlaylist("new", 2, 2)
	if err != nil {
		t.Fatalf("newer report fetch: %v", err)
	}
	newerParts := wave5TagTokens(t, newerBody, "#EXT-X-PART")
	newerSegments := wave5PlainTokens(newerBody)
	if len(newerParts) != 2 || len(newerSegments) != windowSize {
		t.Fatalf("newer report parts=%d segments=%d", len(newerParts), len(newerSegments))
	}
	// The older fetch (lower order) is released after the newer generation
	// committed, so it is stale and carries one part. Every URL it would emit
	// is a fresh target, so all of them together cannot fit next to the
	// protected newer generation: the commit must be rejected instead of
	// answering 200 with capabilities the post-commit trim would evict.
	targetsBefore := len(registry.targets)
	_, err = reportPlaylist("old", 1, 1)
	if !errors.Is(err, ErrHLSProxyBudgetExceeded) {
		t.Fatalf("oversized stale report reload error = %v, want ErrHLSProxyBudgetExceeded", err)
	}
	if len(registry.targets) != targetsBefore {
		t.Fatalf("rejected stale reload changed the registry: %d targets, want %d", len(registry.targets), targetsBefore)
	}

	for _, token := range []string{newerParts[1], newerSegments[0]} {
		if _, _, ok := registry.Lookup(token); !ok {
			t.Fatalf("newer report target %s was evicted by the stale reload", token)
		}
	}
	if _, ok := registry.generations[reportToken]; ok {
		t.Fatal("report-only rendition must stay detached")
	}
	if elem, ok := registry.recentGens[reportToken]; !ok || elem.Value.(hlsRecentGeneration).gen.trailingParts != 2 {
		t.Fatalf("detached report generation lost its newer part progress")
	}

	// A stale reload that reuses the newer generation's URLs does fit. Every
	// capability it emits must still resolve after the commit, and the newer
	// part progress must be retained.
	fittingBody, err := reportPlaylist("new", 1, 1)
	if err != nil {
		t.Fatalf("fitting stale report reload: %v", err)
	}
	if got := wave5TagTokens(t, fittingBody, "#EXT-X-PART"); len(got) != 1 {
		t.Fatalf("fitting stale reload returned %d part refs, want 1", len(got))
	}
	for _, token := range wave5PlainTokens(fittingBody) {
		if _, _, ok := registry.Lookup(token); !ok {
			t.Fatalf("stale reload returned HTTP 200 with evicted segment capability %s", token)
		}
	}
	for _, token := range wave5TagTokens(t, fittingBody, "#EXT-X-PART") {
		if _, _, ok := registry.Lookup(token); !ok {
			t.Fatalf("stale reload returned HTTP 200 with evicted part capability %s", token)
		}
	}
	if _, _, ok := registry.Lookup(newerParts[1]); !ok {
		t.Fatal("fitting stale reload evicted the newer part")
	}
	if elem, ok := registry.recentGens[reportToken]; !ok || elem.Value.(hlsRecentGeneration).gen.trailingParts != 2 {
		t.Fatalf("fitting stale reload changed the retained part progress")
	}
}

// TestWave5SnifferDecisiveCROnlyPrefixAtCap is the P3 regression for a CR-only
// HLS prefix reaching the sniff cap on an open stream: the early-return check
// must use the same CR-or-LF line rule as the classifier instead of blocking
// on the extra probe byte.
func TestWave5SnifferDecisiveCROnlyPrefixAtCap(t *testing.T) {
	var prefix strings.Builder
	prefix.WriteString("#EXTM3U\r#EXT-X-TARGETDURATION:2\r")
	for prefix.Len() < maxSniffPrefixBytes {
		prefix.WriteString("#EXTINF:2,\r")
	}
	body := prefix.String()[:maxSniffPrefixBytes]
	if strings.ContainsRune(body, '\n') {
		t.Fatal("fixture unexpectedly contains a line feed")
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.WriteString(w, body)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	sniffer := NewPlaylistSniffer(&http.Client{Timeout: 5 * time.Second})
	out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
	if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
		t.Fatalf("CR-only capped HLS prefix = %+v", out)
	}
	_ = sniffer.Sniff(t.Context(), srv.URL, nil, "")
	if hits.Load() != 1 {
		t.Fatalf("decisive CR-only prefix made %d requests", hits.Load())
	}
}

// TestWave5LANUploadReservationCoversBufferPeak is the P3 regression for the
// pending budget undercounting multipart buffer growth and the final compact
// copy.
func TestWave5LANUploadReservationCoversBufferPeak(t *testing.T) {
	const payload = int64(32<<20) + 1
	peak := lanUploadBufferPeakBytes(payload)
	if peak <= 2*payload || peak < 3*(payload-1) {
		t.Fatalf("reservation peak for %d bytes = %d, want the 64 MiB grown buffer plus the 32 MiB copy", payload, peak)
	}
	budget := &lanUploadBudget{limit: maxPendingLANUploadBytes}
	first := budget.reserve(peak)
	if first == nil {
		t.Fatalf("single %d-byte peak reservation was rejected", peak)
	}
	if second := budget.reserve(peak); second != nil {
		t.Fatal("two transient peak reservations fit the pending budget although their peak exceeds it")
	}
	first.resize(0)
	if got := lanUploadBufferPeakBytes(100); got != 100 {
		t.Fatalf("small payload peak = %d, want no gratuitous growth charge", got)
	}

	// The handler must charge the peak while staging a multipart body: with a
	// limit just below it the upload is refused even though the retained
	// payload alone would fit.
	payloadBody := strings.Repeat("a", 40<<10)
	body := "--boundary\r\nContent-Disposition: form-data; name=\"content\"\r\n\r\n" + payloadBody + "\r\n--boundary--\r\n"
	expected := int64(len(body)) + int64(len(defaultLANUploadTitle)) + lanUploadMetadataOverheadBytes
	wantPeak := lanUploadBufferPeakBytes(expected)
	if wantPeak <= expected {
		t.Fatalf("fixture does not exercise buffer growth: peak %d <= size %d", wantPeak, expected)
	}
	srv, err := StartLANUploadServer("127.0.0.1:0", func(string, []byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	srv.pending.mu.Lock()
	srv.pending.limit = wantPeak - 1
	srv.pending.mu.Unlock()
	if status := wave5PostLANUpload(t, srv, "multipart/form-data; boundary=boundary", body); status != http.StatusServiceUnavailable {
		t.Fatalf("upload with transient budget %d below peak %d = HTTP %d, want 503", wantPeak-1, wantPeak, status)
	}
	srv.pending.mu.Lock()
	srv.pending.limit = wantPeak
	srv.pending.mu.Unlock()
	if status := wave5PostLANUpload(t, srv, "multipart/form-data; boundary=boundary", body); status != http.StatusOK {
		t.Fatalf("upload with transient budget %d = HTTP %d, want 200", wantPeak, status)
	}
}

// TestWave5LANLegacyCallbackReleasesReservation is the P3 regression for the
// synchronous legacy callback leaking its reservation until shutdown.
func TestWave5LANLegacyCallbackReleasesReservation(t *testing.T) {
	var calls atomic.Int32
	srv, err := StartLANUploadServer("127.0.0.1:0", func(_ string, raw []byte) error {
		calls.Add(1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	payload := strings.Repeat("a", 1<<20)
	body := "--boundary\r\nContent-Disposition: form-data; name=\"content\"\r\n\r\n" + payload + "\r\n--boundary--\r\n"
	// Each leaked upload would reserve its buffer peak (~1.5 MiB), so 96
	// uploads exceed the 128 MiB pending budget without the immediate release.
	for i := range 96 {
		if status := wave5PostLANUpload(t, srv, "multipart/form-data; boundary=boundary", body); status != http.StatusOK {
			t.Fatalf("legacy upload %d = HTTP %d, want 200", i+1, status)
		}
	}
	if calls.Load() != 96 {
		t.Fatalf("legacy callback ran %d times", calls.Load())
	}
	srv.pending.mu.Lock()
	defer srv.pending.mu.Unlock()
	if srv.pending.used != 0 {
		t.Fatalf("legacy uploads still charge %d bytes", srv.pending.used)
	}
}
