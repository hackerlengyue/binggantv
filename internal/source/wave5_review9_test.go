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
)

// review9ChunkBody feeds a multipart body in transport-sized chunks so the
// multipart reader's 4 KiB buffer windows end where a chunked client's writes
// end: at the chosen chunk boundaries instead of always four kilobytes apart.
type review9ChunkBody struct {
	body      []byte
	off       int
	chunkSize int
}

func (r *review9ChunkBody) Read(p []byte) (int, error) {
	if r.off >= len(r.body) {
		return 0, io.EOF
	}
	end := min(len(r.body), (r.off/r.chunkSize+1)*r.chunkSize)
	n := copy(p, r.body[r.off:end])
	r.off += n
	return n, nil
}

// TestWave5Review9HLSRestartCandidateSurvivesRejectedConfirmation is the P2
// regression for a confirmed restart whose replacement is rejected by the
// registry budget: the confirmation used to clear the restart candidate before
// the budget check, so the next reload was treated as a first observation,
// merged the obsolete retained window again, and stayed over budget forever.
func TestWave5Review9HLSRestartCandidateSurvivesRejectedConfirmation(t *testing.T) {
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

	master, err := commit("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/live/a.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2\n/live/b.m3u8\n", root, 1)
	if err != nil {
		t.Fatalf("master playlist: %v", err)
	}
	variants := review6PlainTokens(master)
	if len(variants) != 2 {
		t.Fatalf("master variants = %d, want 2", len(variants))
	}
	large, small := variants[0], variants[1]

	// Fill every registry slot with the two active variants: the large one and
	// a two-run window on the small one. root + two variant references plus the
	// windows add up to exactly maxHLSProxyTargets.
	if _, err := commit(review6VariantPlaylist(10000, maxHLSProxyTargets-5), large, 2); err != nil {
		t.Fatalf("large variant window: %v", err)
	}
	if _, err := commit(review6VariantPlaylist(500, 2), small, 3); err != nil {
		t.Fatalf("small variant window: %v", err)
	}
	if got := len(registry.targets); got != maxHLSProxyTargets {
		t.Fatalf("registry holds %d targets, want it filled to %d", got, maxHLSProxyTargets)
	}

	// First restart observation 0..1: it cannot fit next to the retained window
	// but must be recorded for the next reload to confirm.
	if _, err := commit(review6VariantPlaylist(0, 2), small, 4); !errors.Is(err, ErrHLSProxyBudgetExceeded) {
		t.Fatalf("first restart reload error = %v, want ErrHLSProxyBudgetExceeded", err)
	}
	// Confirming reload 1..3 proves the timeline restarted, so it replaces the
	// retained window, but the replacement itself (three runs) does not fit.
	// The rejected confirmation must keep the candidate for a later retry.
	if _, err := commit(review6VariantPlaylist(1, 3), small, 5); !errors.Is(err, ErrHLSProxyBudgetExceeded) {
		t.Fatalf("confirming restart reload error = %v, want ErrHLSProxyBudgetExceeded", err)
	}
	if got := len(registry.targets); got != maxHLSProxyTargets {
		t.Fatalf("rejected restart reloads changed the target set: %d targets, want %d", got, maxHLSProxyTargets)
	}

	// The 3..4 window fits exactly once the retained window is retired, which
	// only a still-confirmed restart allows.
	body, err := commit(review6VariantPlaylist(3, 2), small, 6)
	if err != nil {
		t.Fatalf("fitting restart reload: %v", err)
	}
	generation, ok := registry.generations[small]
	if !ok {
		t.Fatal("small variant generation missing after the confirmed restart")
	}
	if generation.windowStart != 3 || generation.windowEnd != 4 || len(generation.segments) != 2 {
		t.Fatalf("restarted window = start %d end %d runs %d, want the 3..4 two-run window",
			generation.windowStart, generation.windowEnd, len(generation.segments))
	}
	for i, token := range review6PlainTokens(body) {
		if _, _, live := registry.Lookup(token); !live {
			t.Fatalf("restarted reload segment %d is not resolvable after Commit", i)
		}
	}
}

// TestWave5Review9SnifferSignaturesBeatRawMediaMIME is the P3 regression for a
// >64 KiB playlist, HTML page, or JSON body served with an audio/mpeg
// Content-Type: the raw-media MIME fallback classified all three as a single
// stream before the recognizable signature could be inspected.
func TestWave5Review9SnifferSignaturesBeatRawMediaMIME(t *testing.T) {
	m3uBody := review6LargeM3U(t, maxSniffPrefixBytes+4096)
	htmlBody := []byte("<!DOCTYPE html><html><body>" + strings.Repeat("<div>blocked</div>", maxSniffPrefixBytes/16))
	jsonBody := []byte(`{"error":"blocked"}` + strings.Repeat(" ", maxSniffPrefixBytes))
	pcmBody := bytes.Repeat([]byte{0}, maxSniffPrefixBytes+maxSniffPrefixBytes/2)

	tests := []struct {
		name        string
		body        []byte
		contentType string
		wantKind    SniffOutcomeKind
		wantDetail  string
	}{
		{"m3u playlist", m3uBody, "audio/mpeg", SniffOutcomePlaylist, "M3U"},
		{"html page", htmlBody, "audio/mpeg", SniffOutcomeRejected, "HTML"},
		{"json body", jsonBody, "audio/mpeg", SniffOutcomeRejected, "JSON"},
		{"raw pcm control", pcmBody, "audio/L16", SniffOutcomeSingleStream, "媒体流"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = w.Write(tc.body)
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			for range 2 {
				out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
				if out.Kind != tc.wantKind || !out.Cacheable {
					t.Fatalf("%s = %+v, want a cacheable %s", tc.name, out, tc.wantKind)
				}
				if !strings.Contains(out.Detail, tc.wantDetail) {
					t.Fatalf("%s detail = %q, want it to mention %s", tc.name, out.Detail, tc.wantDetail)
				}
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("%s made %d origin requests, want 1 (the outcome must be cacheable)", tc.name, got)
			}
		})
	}
}

// TestWave5Review9SnifferRejectsUncleanChunked206Boundary is the P3 regression
// for a chunked 206 that declares exactly the sniff cap minus one byte, flushes
// a recognizable HLS prefix, then closes before the terminal chunk. The
// declared span is complete, but the framing error proves the body did not end
// on a clean boundary, so the response must never be cached.
func TestWave5Review9SnifferRejectsUncleanChunked206Boundary(t *testing.T) {
	const declared = maxSniffPrefixBytes - 1
	prefix := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n"
	body := prefix + strings.Repeat("\n", declared-len(prefix))
	if len(body) != declared {
		t.Fatalf("fixture body = %d bytes, want %d", len(body), declared)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("response writer does not support hijacking")
			return
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = fmt.Fprintf(rw, "HTTP/1.1 206 Partial Content\r\n")
		_, _ = fmt.Fprintf(rw, "Content-Type: application/vnd.apple.mpegurl\r\n")
		_, _ = fmt.Fprintf(rw, "Content-Range: bytes 0-%d/131072\r\n", declared-1)
		_, _ = fmt.Fprintf(rw, "Transfer-Encoding: chunked\r\n\r\n")
		_, _ = fmt.Fprintf(rw, "%x\r\n", len(body))
		_, _ = rw.WriteString(body)
		_, _ = rw.WriteString("\r\n")
		// Flush the complete chunk and close without the terminating zero
		// chunk, so the client observes io.ErrUnexpectedEOF.
		_ = rw.Flush()
	}))
	t.Cleanup(srv.Close)

	sniffer := NewPlaylistSniffer(srv.Client())
	headers := map[string]string{"Range": "bytes=0-65535"}
	for range 2 {
		out := sniffer.Sniff(t.Context(), srv.URL, headers, "")
		if out.Cacheable {
			t.Fatalf("unclean chunked 206 = %+v, want an uncacheable outcome", out)
		}
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("unclean chunked 206 made %d origin requests, want 2 (never cached)", got)
	}
}

// TestWave5Review9LANUploadChunkedBoundaryNeedsNoGrowth is the P3 regression
// for a chunked multipart part that ends exactly on the initial read buffer:
// the reader reserved a 96 KiB growth peak before checking whether the part had
// already reached io.EOF, so an upload that needed no extra memory was refused
// with HTTP 503 while 64 KiB of pending capacity was still free.
func TestWave5Review9LANUploadChunkedBoundaryNeedsNoGrowth(t *testing.T) {
	payload := strings.Repeat("a", readLimitedReadChunk)
	var uploads atomic.Int32
	srv, err := StartLANUploadServer("127.0.0.1:0", func(_ string, raw []byte) error {
		uploads.Add(1)
		if string(raw) != payload {
			t.Errorf("callback payload = %d bytes, want %d", len(raw), len(payload))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	// Leave exactly 64 KiB of pending capacity after this request's own
	// metadata slot: the buggy growth probe tries to reserve 96 KiB.
	hold := srv.pending.reserve(int64(maxPendingLANUploadBytes) - lanFormBaseBytes - (64 << 10))
	if hold == nil {
		t.Fatal("pending hold reservation was rejected")
	}
	t.Cleanup(func() { hold.resize(0) })

	body, contentType := review9MultipartBody(srv.Token(), payload)
	payloadStart := bytes.Index(body, []byte(payload))
	if payloadStart < 0 {
		t.Fatal("multipart body does not contain the payload")
	}
	// Pick a transport chunk size that makes the last payload chunk end exactly
	// at the declared payload boundary, so the part reaches io.EOF only on the
	// next read and the 32 KiB read buffer fills exactly at the payload end.
	chunkSize := 0
	for size := 4096; size >= 2; size-- {
		remainder := payloadStart % size
		leading := 0
		if remainder != 0 {
			leading = size - remainder
		}
		if leading < len(payload) && (len(payload)-leading)%size == 0 && leading+size <= len(payload) {
			chunkSize = size
			break
		}
	}
	if chunkSize == 0 {
		t.Fatalf("no aligned transport chunk size for a %d-byte payload at offset %d", len(payload), payloadStart)
	}

	req := httptest.NewRequest(http.MethodPost, "/upload", &review9ChunkBody{body: body, chunkSize: chunkSize})
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	recorder := httptest.NewRecorder()
	srv.server.Handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("chunked multipart upload ending on the read buffer = HTTP %d (%s), want 200",
			recorder.Code, strings.TrimSpace(recorder.Body.String()))
	}
	if uploads.Load() != 1 {
		t.Fatalf("callback ran %d times, want 1", uploads.Load())
	}
	waitLANUploadBudget(t, srv, hold.bytes)
}

// review9MultipartBody builds a multipart upload with a fixed boundary so the
// payload offset inside the body is deterministic.
func review9MultipartBody(token, content string) ([]byte, string) {
	var b bytes.Buffer
	writer := multipart.NewWriter(&b)
	if err := writer.SetBoundary("ReviewNineBoundary"); err != nil {
		panic(err)
	}
	_ = writer.WriteField("token", token)
	_ = writer.WriteField("content", content)
	_ = writer.Close()
	return b.Bytes(), writer.FormDataContentType()
}

type review10FinalByteErrBody struct {
	prefix     []byte
	off        int
	probeErr   error
	probeReads int
}

func (b *review10FinalByteErrBody) Read(p []byte) (int, error) {
	if b.off < len(b.prefix) {
		n := copy(p, b.prefix[b.off:])
		b.off += n
		return n, nil
	}
	b.probeReads++
	if b.probeReads == 1 {
		if len(p) == 0 {
			return 0, b.probeErr
		}
		p[0] = '\n'
		return 1, b.probeErr
	}
	return 0, io.EOF
}

func (b *review10FinalByteErrBody) Close() error { return nil }

// TestWave5Review10RawMediaIncompletePrefixNotCachedAsPlaylist verifies that
// raw-media MIME headers keep raw bytes for the media fallback, never classify
// an incomplete TXT line as a cached playlist, and leave an ambiguous #EXTM3U
// prefix uncacheable when HLS directives fall beyond the 64 KiB sniff cap.
func TestWave5Review10RawMediaIncompletePrefixNotCachedAsPlaylist(t *testing.T) {
	t.Run("206 incomplete TXT line under audio/mpeg", func(t *testing.T) {
		body := "Channel,https://"
		resp := &http.Response{
			StatusCode: http.StatusPartialContent,
			Header: http.Header{
				"Content-Type":  {"audio/mpeg"},
				"Content-Range": {fmt.Sprintf("bytes 0-%d/256", len(body)-1)},
			},
			ContentLength: int64(len(body)),
			Body:          io.NopCloser(strings.NewReader(body)),
		}
		out, retry := sniffResponseOutcome(resp)
		if out.Kind == SniffOutcomePlaylist || out.Cacheable || !retry {
			t.Fatalf("audio/mpeg 206 with incomplete TXT line = (%+v, retry=%v), want uncacheable retryable non-playlist", out, retry)
		}
	})

	t.Run("206 raw PCM bytes under audio/L16 stay single_stream", func(t *testing.T) {
		body := []byte{0x00, 0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70}
		resp := &http.Response{
			StatusCode: http.StatusPartialContent,
			Header: http.Header{
				"Content-Type":  {"audio/L16"},
				"Content-Range": {fmt.Sprintf("bytes 0-%d/256", len(body)-1)},
			},
			ContentLength: int64(len(body)),
			Body:          io.NopCloser(bytes.NewReader(body)),
		}
		out, _ := sniffResponseOutcome(resp)
		if out.Kind != SniffOutcomeSingleStream {
			t.Fatalf("audio/L16 206 fallback = %+v, want raw media single_stream", out)
		}
	})

	t.Run("200 capped ambiguous #EXTM3U comment under audio/mpeg", func(t *testing.T) {
		comment := "#EXTM3U\n#" + strings.Repeat("c", maxSniffPrefixBytes) + "\n#EXT-X-TARGETDURATION:6\n"
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = io.WriteString(w, comment)
		}))
		t.Cleanup(srv.Close)

		sniffer := NewPlaylistSniffer(srv.Client())
		for range 2 {
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind == SniffOutcomePlaylist || out.Cacheable {
				t.Fatalf("audio/mpeg ambiguous #EXTM3U prefix = %+v, want uncacheable non-playlist", out)
			}
		}
		if got := hits.Load(); got != 2 {
			t.Fatalf("ambiguous #EXTM3U under audio/mpeg made %d requests, want 2 (uncacheable)", got)
		}
	})
}

// TestWave5Review10Probe206FinalByteErrorNotDiscarded verifies that when a 206
// boundary probe returns (1, io.ErrUnexpectedEOF) on the final declared byte,
// the error is caught immediately rather than discarded by a subsequent EOF read.
func TestWave5Review10Probe206FinalByteErrorNotDiscarded(t *testing.T) {
	hls := "#EXTM3U\n#EXT-X-TARGETDURATION:6\n"
	prefix := make([]byte, maxSniffPrefixBytes)
	copy(prefix, hls)
	for i := len(hls); i < len(prefix); i++ {
		prefix[i] = '\n'
	}
	body := &review10FinalByteErrBody{
		prefix:   prefix,
		probeErr: io.ErrUnexpectedEOF,
	}
	declared := int64(maxSniffPrefixBytes + 1)
	resp := &http.Response{
		StatusCode: http.StatusPartialContent,
		Header: http.Header{
			"Content-Type":  {"application/vnd.apple.mpegurl"},
			"Content-Range": {fmt.Sprintf("bytes 0-%d/%d", declared-1, declared*2)},
		},
		ContentLength: declared,
		Body:          body,
	}
	out, retry := sniffResponseOutcome(resp)
	if out.Kind != SniffOutcomeRejected || out.Cacheable || !retry {
		t.Fatalf("206 final-byte error = (%+v, retry=%v), want uncacheable rejected with retry=true", out, retry)
	}
	if body.probeReads != 1 {
		t.Fatalf("probe performed %d reads after prefix, want 1 (stop on non-EOF error)", body.probeReads)
	}
}

// TestWave5Review11IncompletePlaylistsNeverCachedUnderHTMLOrJSONOrBracket verifies
// that incomplete responses with HTML/JSON MIME or leading '[' never turn an
// ambiguous #EXTM3U prefix or unterminated TXT line into a cached playlist.
func TestWave5Review11IncompletePlaylistsNeverCachedUnderHTMLOrJSONOrBracket(t *testing.T) {
	for _, ct := range []string{"text/html", "application/json"} {
		t.Run("206 ambiguous #EXTM3U retries to HLS under "+ct, func(t *testing.T) {
			var rangedHits, fullHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", ct)
				if r.Header.Get("Range") != "" {
					rangedHits.Add(1)
					part := "#EXTM3U\n#comment\n"
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/256", len(part)-1))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, part)
					return
				}
				fullHits.Add(1)
				_, _ = io.WriteString(w, "#EXTM3U\n#comment\n#EXT-X-TARGETDURATION:6\nseg0.ts\n")
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
				t.Fatalf("206 ambiguous #EXTM3U (%s) = %+v, want cacheable HLS single_stream after retry", ct, out)
			}
			if rangedHits.Load() != 1 || fullHits.Load() != 1 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
			}
		})

		t.Run("200 capped ambiguous #EXTM3U uncacheable under "+ct, func(t *testing.T) {
			body := "#EXTM3U\n#" + strings.Repeat("x", maxSniffPrefixBytes) + "\n#EXT-X-TARGETDURATION:6\n"
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", ct)
				_, _ = io.WriteString(w, body)
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			for range 2 {
				out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
				if out.Kind == SniffOutcomePlaylist || out.Cacheable {
					t.Fatalf("200 capped ambiguous #EXTM3U (%s) = %+v, want uncacheable non-playlist", ct, out)
				}
			}
			if hits.Load() != 2 {
				t.Fatalf("hits = %d, want 2 (never cached)", hits.Load())
			}
		})
	}

	t.Run("206 bracket-prefixed incomplete TXT line not cached as playlist", func(t *testing.T) {
		body := "[HD] Channel,https://"
		resp := &http.Response{
			StatusCode: http.StatusPartialContent,
			Header: http.Header{
				"Content-Type":  {"text/plain"},
				"Content-Range": {fmt.Sprintf("bytes 0-%d/256", len(body)-1)},
			},
			ContentLength: int64(len(body)),
			Body:          io.NopCloser(strings.NewReader(body)),
		}
		out, retry := sniffResponseOutcome(resp)
		if out.Kind == SniffOutcomePlaylist || out.Cacheable || !retry {
			t.Fatalf("206 '[HD] Channel,https://' = (%+v, retry=%v), want uncacheable rejected with retry=true", out, retry)
		}
	})
}

// TestWave5Review11LANUploadUnusedOverlongNameIgnoredWhenTitlePresent verifies
// that an authenticated URL-encoded upload with valid title + content succeeds
// even when the unused fallback field "name" exceeds lanTitleMaxBytes, while
// enforcing the limit when "name" actually supplies the title.
func TestWave5Review11LANUploadUnusedOverlongNameIgnoredWhenTitlePresent(t *testing.T) {
	var gotTitle string
	srv, err := StartLANUploadServer("", func(title string, _ []byte) error {
		gotTitle = title
		return nil
	})
	if err != nil {
		t.Fatalf("StartLANUploadServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	token := srv.Token()
	overlong := strings.Repeat("n", lanTitleMaxBytes+1)
	playlist := "#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n"

	t.Run("valid title overrides overlong name", func(t *testing.T) {
		gotTitle = ""
		form := url.Values{
			"token":   {token},
			"title":   {"Valid List"},
			"name":    {overlong},
			"content": {playlist},
		}
		req := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.server.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (%s), want 200", rec.Code, strings.TrimSpace(rec.Body.String()))
		}
		if gotTitle != "Valid List" {
			t.Fatalf("title = %q, want %q", gotTitle, "Valid List")
		}
	})

	t.Run("overlong name still rejected when title absent", func(t *testing.T) {
		form := url.Values{
			"token":   {token},
			"name":    {overlong},
			"content": {playlist},
		}
		req := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.server.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d (%s), want 400", rec.Code, strings.TrimSpace(rec.Body.String()))
		}
	})
}

// TestWave5Review12SnifferNumericBracketAndPartialEXTM3U verifies that:
//  1. A partial "[4K] Channel,https://" TXT playlist is never cached as JSON.
//  2. A 206 truncated inside "#EXTM3U" (e.g. "#EXTM3") retries full GET under
//     audio/mpeg, text/html, and application/json instead of caching early.
func TestWave5Review12SnifferNumericBracketAndPartialEXTM3U(t *testing.T) {
	t.Run("206 numeric bracket label retries to TXT playlist", func(t *testing.T) {
		var rangedHits, fullHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			if r.Header.Get("Range") != "" {
				rangedHits.Add(1)
				part := "[4K] Channel,https://"
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/256", len(part)-1))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, part)
				return
			}
			fullHits.Add(1)
			_, _ = io.WriteString(w, "[4K] Channel,https://example.test/live.m3u8\n")
		}))
		t.Cleanup(srv.Close)

		sniffer := NewPlaylistSniffer(srv.Client())
		out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
		if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
			t.Fatalf("206 '[4K] Channel,https://' = %+v, want cacheable playlist after retry", out)
		}
		if rangedHits.Load() != 1 || fullHits.Load() != 1 {
			t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
		}
	})

	t.Run("200 capped long [4K] TXT line is not cached as JSON", func(t *testing.T) {
		body := "[4K] " + strings.Repeat("A", maxSniffPrefixBytes) + ",https://example.test/live.m3u8\n"
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(srv.Close)

		sniffer := NewPlaylistSniffer(srv.Client())
		for range 2 {
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Cacheable {
				t.Fatalf("capped '[4K] ...' = %+v, want uncacheable outcome", out)
			}
		}
		if hits.Load() != 2 {
			t.Fatalf("hits = %d, want 2 (never cached)", hits.Load())
		}
	})

	for _, ct := range []string{"audio/mpeg", "text/html", "application/json"} {
		t.Run("206 truncated inside #EXTM3U retries under "+ct, func(t *testing.T) {
			var rangedHits, fullHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", ct)
				if r.Header.Get("Range") != "" {
					rangedHits.Add(1)
					part := "#EXTM3"
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/256", len(part)-1))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, part)
					return
				}
				fullHits.Add(1)
				_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n")
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
				t.Fatalf("206 '#EXTM3' (%s) = %+v, want cacheable M3U playlist after retry", ct, out)
			}
			if rangedHits.Load() != 1 || fullHits.Load() != 1 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
			}
		})
	}
}

// TestWave5Review12LANUploadURLEncoded64MiBWithTrailingSpace verifies that a
// 64 MiB TXT playlist with trailing (or leading) encoded whitespace fits within
// the trimmed playlist limit and pending-upload budget, while non-whitespace
// beyond 64 MiB still returns 413.
func TestWave5Review12LANUploadURLEncoded64MiBWithTrailingSpace(t *testing.T) {
	var gotLen int
	srv, err := StartLANUploadServer("", func(_ string, raw []byte) error {
		gotLen = len(raw)
		return nil
	})
	if err != nil {
		t.Fatalf("StartLANUploadServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	// Stream the exact 64 MiB body without duplicating it into a huge string.
	prefix := "token=" + srv.Token() + "&title=Big&content=%20"
	line := "CH,https://example.test/live.m3u8\n"
	// Build a reader that emits exactly maxPlaylistBytes of playlist bytes
	// (no leading/trailing space in the core) plus a trailing encoded space.
	makeBody := func(tail string) io.Reader {
		core := make([]byte, maxPlaylistBytes)
		copy(core, line)
		for i := len(line); i < len(core)-1; i++ {
			core[i] = 'a'
		}
		core[len(core)-1] = 'z'
		return io.MultiReader(
			strings.NewReader(prefix),
			bytes.NewReader(core),
			strings.NewReader(tail),
		)
	}

	t.Run("64MiB plus leading and trailing space succeeds", func(t *testing.T) {
		gotLen = 0
		req := httptest.NewRequest(http.MethodPost, "/upload", makeBody("+%20"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Upload-Token", srv.Token())
		rec := httptest.NewRecorder()
		srv.server.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (%s), want 200", rec.Code, strings.TrimSpace(rec.Body.String()))
		}
		if gotLen != maxPlaylistBytes {
			t.Fatalf("uploaded len = %d, want %d", gotLen, maxPlaylistBytes)
		}
	})

	t.Run("64MiB plus trailing non-whitespace still returns 413", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/upload", makeBody("+X"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Upload-Token", srv.Token())
		rec := httptest.NewRecorder()
		srv.server.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d (%s), want 413", rec.Code, strings.TrimSpace(rec.Body.String()))
		}
	})
}

// TestWave5Review13BracketLabelsAndUTF16PartialEXTM3U verifies that:
//  1. Bracketed TXT labels like "[4,8K] Channel,https://" and "[[HD]] Channel,https://"
//     are never cached as JSON (both 206 retry and capped 200).
//  2. A 15-byte UTF-16LE/BE BOM-prefixed 206 cut inside "#EXTM3U" ignores the
//     dangling odd byte and retries full GET under audio/mpeg, text/html, and
//     application/json.
func TestWave5Review13BracketLabelsAndUTF16PartialEXTM3U(t *testing.T) {
	for _, sample := range []string{"[4,8K] Channel,https://", "[[HD]] Channel,https://"} {
		t.Run("206 "+sample+" retries to TXT playlist", func(t *testing.T) {
			var rangedHits, fullHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				if r.Header.Get("Range") != "" {
					rangedHits.Add(1)
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/256", len(sample)-1))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, sample)
					return
				}
				fullHits.Add(1)
				_, _ = io.WriteString(w, sample+"example.test/live.m3u8\n")
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
				t.Fatalf("206 %q = %+v, want cacheable playlist after retry", sample, out)
			}
			if rangedHits.Load() != 1 || fullHits.Load() != 1 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
			}
		})

		t.Run("200 capped "+sample+" stays uncacheable", func(t *testing.T) {
			prefix := strings.TrimSuffix(sample, "https://")
			body := prefix + strings.Repeat("X", maxSniffPrefixBytes) + "https://example.test/live.m3u8\n"
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "text/plain")
				_, _ = io.WriteString(w, body)
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			for range 2 {
				out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
				if out.Cacheable {
					t.Fatalf("capped %q = %+v, want uncacheable", sample, out)
				}
			}
			if hits.Load() != 2 {
				t.Fatalf("hits = %d, want 2", hits.Load())
			}
		})
	}

	encodeUTF16 := func(s string, le bool) []byte {
		var out []byte
		if le {
			out = append(out, 0xFF, 0xFE)
		} else {
			out = append(out, 0xFE, 0xFF)
		}
		for _, r := range s {
			if le {
				out = append(out, byte(r), byte(r>>8))
			} else {
				out = append(out, byte(r>>8), byte(r))
			}
		}
		return out
	}

	fullM3U := "#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n"
	for _, enc := range []struct {
		name string
		le   bool
	}{{"UTF-16LE", true}, {"UTF-16BE", false}} {
		fullBytes := encodeUTF16(fullM3U, enc.le)
		partBytes := fullBytes[:15]
		for _, ct := range []string{"audio/mpeg", "text/html", "application/json"} {
			t.Run(enc.name+" 15B 206 retries under "+ct, func(t *testing.T) {
				var rangedHits, fullHits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", ct)
					if r.Header.Get("Range") != "" {
						rangedHits.Add(1)
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(partBytes)-1, len(fullBytes)))
						w.WriteHeader(http.StatusPartialContent)
						_, _ = w.Write(partBytes)
						return
					}
					fullHits.Add(1)
					_, _ = w.Write(fullBytes)
				}))
				t.Cleanup(srv.Close)

				sniffer := NewPlaylistSniffer(srv.Client())
				out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
				if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
					t.Fatalf("%s 15B 206 (%s) = %+v, want cacheable playlist after retry", enc.name, ct, out)
				}
				if rangedHits.Load() != 1 || fullHits.Load() != 1 {
					t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
				}
			})
		}
	}
}

// TestWave5Review14IncompleteJSONTrailingTokenUTF16AndLargeExponent verifies:
//  1. Incomplete JSON arrays like `[{"error":"denied"}, "det` classify as JSON
//     rejection even under audio/mpeg or text/plain (both 206 and 64 KiB cap).
//  2. Trailing partial token after closed array (`[{"tag":"HD"}] "East,https://`)
//     stays retryable instead of caching JSON rejection.
//  3. Single-byte BOM fragments and 15-byte BOM-less UTF-16LE `#EXTM3U` + half
//     newline retry full GET under audio/mpeg, text/html, and application/json.
//  4. Valid JSON numbers beyond float64 (`[1e400]`) under audio/mpeg classify
//     as JSON rejection rather than single_stream.
func TestWave5Review14IncompleteJSONTrailingTokenUTF16AndLargeExponent(t *testing.T) {
	for _, ct := range []string{"audio/mpeg", "text/plain"} {
		t.Run("206 incomplete json array keeps JSON rejection under "+ct, func(t *testing.T) {
			part := `[{"error":"denied"}, "det`
			resp := &http.Response{
				StatusCode: http.StatusPartialContent,
				Header: http.Header{
					"Content-Type":  {ct},
					"Content-Range": {fmt.Sprintf("bytes 0-%d/256", len(part)-1)},
				},
				ContentLength: int64(len(part)),
				Body:          io.NopCloser(strings.NewReader(part)),
			}
			out, retry := sniffResponseOutcome(resp)
			if out.Kind != SniffOutcomeRejected || !out.Cacheable || retry || !strings.Contains(out.Detail, "JSON") {
				t.Fatalf("incomplete JSON array (%s) = (%+v, retry=%v), want cacheable JSON rejection", ct, out, retry)
			}
		})
	}

	t.Run("206 trailing partial token after closed array retries to TXT", func(t *testing.T) {
		part := `[{"tag":"HD"}] "East,https://`
		var rangedHits, fullHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			if r.Header.Get("Range") != "" {
				rangedHits.Add(1)
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/256", len(part)-1))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, part)
				return
			}
			fullHits.Add(1)
			_, _ = io.WriteString(w, part+"example.test/live.m3u8\n")
		}))
		t.Cleanup(srv.Close)

		sniffer := NewPlaylistSniffer(srv.Client())
		out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
		if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
			t.Fatalf("206 trailing token = %+v, want cacheable playlist after retry", out)
		}
		if rangedHits.Load() != 1 || fullHits.Load() != 1 {
			t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
		}
	})

	bomlessUTF16LE := func(s string) []byte {
		out := make([]byte, 0, len(s)*2)
		for _, r := range s {
			out = append(out, byte(r), byte(r>>8))
		}
		return out
	}
	fullUTF16 := append([]byte{0xFF, 0xFE}, bomlessUTF16LE("#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n")...)
	fullBOMLess := bomlessUTF16LE("#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n")

	for _, tc := range []struct {
		name string
		part []byte
		full []byte
	}{
		{"single-byte FF BOM", fullUTF16[:1], fullUTF16},
		{"15B BOM-less UTF-16LE half newline", fullBOMLess[:15], fullBOMLess},
	} {
		for _, ct := range []string{"audio/mpeg", "text/html", "application/json"} {
			t.Run(tc.name+" retries under "+ct, func(t *testing.T) {
				var rangedHits, fullHits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", ct)
					if r.Header.Get("Range") != "" {
						rangedHits.Add(1)
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(tc.part)-1, len(tc.full)))
						w.WriteHeader(http.StatusPartialContent)
						_, _ = w.Write(tc.part)
						return
					}
					fullHits.Add(1)
					_, _ = w.Write(tc.full)
				}))
				t.Cleanup(srv.Close)

				sniffer := NewPlaylistSniffer(srv.Client())
				out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
				if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
					t.Fatalf("%s (%s) = %+v, want cacheable playlist after retry", tc.name, ct, out)
				}
				if rangedHits.Load() != 1 || fullHits.Load() != 1 {
					t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
				}
			})
		}
	}

	t.Run("huge JSON exponent [1e400] under audio/mpeg rejected as JSON", func(t *testing.T) {
		out := ClassifyPrefix("audio/mpeg", []byte("[1e400]"))
		if out.Kind != SniffOutcomeRejected || !out.Cacheable || !strings.Contains(out.Detail, "JSON") {
			t.Fatalf("ClassifyPrefix([1e400]) = %+v, want cacheable JSON rejection", out)
		}
	})
}

// TestWave5Review15SnifferIncompleteTXTTrailingSpaceUTF16AndJSONArray verifies:
//  1. A 206 audio/mpeg partial TXT playlist `[{"tag":"HD"}] "East,https://` retries
//     full GET and classifies as a cacheable TXT playlist instead of single_stream.
//  2. A 206 text/plain prefix with trailing non-JSON Unicode whitespace
//     (`[{"tag":"HD"}]\u00A0`) retries full GET instead of caching JSON rejection.
//  3. A 206 BOM-less 2-byte UTF-16LE/BE `#` prefix (`23 00` / `00 23`, and 3-byte
//     prefixes) retries full GET under audio/mpeg, text/html, and application/json.
//  4. A valid JSON string array containing a comma+URL (`["News,https://example.test/live"]`)
//     classifies as JSON rejection rather than a TXT playlist.
func TestWave5Review15SnifferIncompleteTXTTrailingSpaceUTF16AndJSONArray(t *testing.T) {
	t.Run("206 audio/mpeg partial TXT retries to playlist", func(t *testing.T) {
		part := `[{"tag":"HD"}] "East,https://`
		var rangedHits, fullHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/mpeg")
			if r.Header.Get("Range") != "" {
				rangedHits.Add(1)
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/256", len(part)-1))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, part)
				return
			}
			fullHits.Add(1)
			_, _ = io.WriteString(w, part+"example.test/live.m3u8\n")
		}))
		t.Cleanup(srv.Close)

		sniffer := NewPlaylistSniffer(srv.Client())
		out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
		if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
			t.Fatalf("206 audio/mpeg partial TXT = %+v, want cacheable playlist after retry", out)
		}
		if rangedHits.Load() != 1 || fullHits.Load() != 1 {
			t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
		}
	})

	t.Run("206 text/plain trailing NBSP after closed array retries to TXT", func(t *testing.T) {
		part := "[{\"tag\":\"HD\"}]\u00A0"
		var rangedHits, fullHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			if r.Header.Get("Range") != "" {
				rangedHits.Add(1)
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/256", len(part)-1))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, part)
				return
			}
			fullHits.Add(1)
			_, _ = io.WriteString(w, part+"East,https://example.test/live.m3u8\n")
		}))
		t.Cleanup(srv.Close)

		sniffer := NewPlaylistSniffer(srv.Client())
		out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
		if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
			t.Fatalf("206 trailing NBSP = %+v, want cacheable playlist after retry", out)
		}
		if rangedHits.Load() != 1 || fullHits.Load() != 1 {
			t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
		}
	})

	encodeBOMLess := func(s string, le bool) []byte {
		out := make([]byte, 0, len(s)*2)
		for _, r := range s {
			if le {
				out = append(out, byte(r), byte(r>>8))
			} else {
				out = append(out, byte(r>>8), byte(r))
			}
		}
		return out
	}
	fullLE := encodeBOMLess("#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n", true)
	fullBE := encodeBOMLess("#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n", false)
	for _, tc := range []struct {
		name string
		part []byte
		full []byte
	}{
		{"2B BOM-less UTF-16LE", fullLE[:2], fullLE},
		{"3B BOM-less UTF-16LE", fullLE[:3], fullLE},
		{"2B BOM-less UTF-16BE", fullBE[:2], fullBE},
		{"3B BOM-less UTF-16BE", fullBE[:3], fullBE},
	} {
		for _, ct := range []string{"audio/mpeg", "text/html", "application/json"} {
			t.Run(tc.name+" retries under "+ct, func(t *testing.T) {
				var rangedHits, fullHits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", ct)
					if r.Header.Get("Range") != "" {
						rangedHits.Add(1)
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(tc.part)-1, len(tc.full)))
						w.WriteHeader(http.StatusPartialContent)
						_, _ = w.Write(tc.part)
						return
					}
					fullHits.Add(1)
					_, _ = w.Write(tc.full)
				}))
				t.Cleanup(srv.Close)

				sniffer := NewPlaylistSniffer(srv.Client())
				out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
				if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
					t.Fatalf("%s (%s) = %+v, want cacheable playlist after retry", tc.name, ct, out)
				}
				if rangedHits.Load() != 1 || fullHits.Load() != 1 {
					t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
				}
			})
		}
	}

	t.Run("JSON string array with comma+URL classified as JSON rejection", func(t *testing.T) {
		out := ClassifyPrefix("text/plain", []byte(`["News,https://example.test/live"]`))
		if out.Kind != SniffOutcomeRejected || !out.Cacheable || !strings.Contains(out.Detail, "JSON") {
			t.Fatalf("ClassifyPrefix(JSON string array) = %+v, want cacheable JSON rejection", out)
		}
	})
}

// TestWave5Review16SnifferSchemeCutSplitUTF8JSONArrayAndSpacedUTF16 verifies:
//  1. A 206 audio/mpeg prefix cut inside a TXT URL scheme (`News,https:/`) retries
//     full GET and classifies as TXT playlist instead of caching single_stream.
//  2. A 206 text/plain prefix with a split UTF-8 trailing byte (`[{"tag":"HD"}]\xC2`,
//     with or without UTF-8 BOM) retries full GET instead of caching JSON rejection.
//  3. A valid JSON string array followed by newline + padding (`["News,https://example.test/live"]\n`)
//     under 206 (text/plain, audio/mpeg) or 200 padded to 65,537 bytes classifies
//     as JSON rejection rather than a TXT playlist.
//  4. BOM-less UTF-16LE (`20 00 23`) and UTF-16BE (`00 20 00`) 3-byte prefixes with
//     a leading space before `#EXTM3U` retry full GET under audio/mpeg and text/html.
func TestWave5Review16SnifferSchemeCutSplitUTF8JSONArrayAndSpacedUTF16(t *testing.T) {
	t.Run("206 audio/mpeg TXT cut inside scheme retries to playlist", func(t *testing.T) {
		part := "News,https:/"
		full := "News,https://example.test/live\n"
		var rangedHits, fullHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/mpeg")
			if r.Header.Get("Range") != "" {
				rangedHits.Add(1)
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part)-1, len(full)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, part)
				return
			}
			fullHits.Add(1)
			_, _ = io.WriteString(w, full)
		}))
		t.Cleanup(srv.Close)

		sniffer := NewPlaylistSniffer(srv.Client())
		out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
		if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
			t.Fatalf("206 audio/mpeg scheme cut = %+v, want cacheable playlist after retry", out)
		}
		if rangedHits.Load() != 1 || fullHits.Load() != 1 {
			t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
		}
	})

	for _, withBOM := range []bool{false, true} {
		name := "no_bom"
		if withBOM {
			name = "utf8_bom"
		}
		t.Run("206 text/plain split UTF-8 NBSP retries to TXT ("+name+")", func(t *testing.T) {
			var prefix []byte
			if withBOM {
				prefix = append(prefix, 0xEF, 0xBB, 0xBF)
			}
			prefix = append(prefix, []byte(`[{"tag":"HD"}]`)...)
			part := append(append([]byte(nil), prefix...), 0xC2)
			full := append(append([]byte(nil), prefix...), 0xC2, 0xA0)
			full = append(full, []byte("News,https://example.test/live\n")...)

			var rangedHits, fullHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				if r.Header.Get("Range") != "" {
					rangedHits.Add(1)
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part)-1, len(full)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(part)
					return
				}
				fullHits.Add(1)
				_, _ = w.Write(full)
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
				t.Fatalf("206 split UTF-8 (%s) = %+v, want cacheable playlist after retry", name, out)
			}
			if rangedHits.Load() != 1 || fullHits.Load() != 1 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
			}
		})
	}

	for _, ct := range []string{"text/plain", "audio/mpeg"} {
		t.Run("206 closed JSON string array with newline rejected as JSON under "+ct, func(t *testing.T) {
			part := "[\"News,https://example.test/live\"]\n"
			full := part + strings.Repeat(" ", 128)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", ct)
				if r.Header.Get("Range") != "" {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part)-1, len(full)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, part)
					return
				}
				_, _ = io.WriteString(w, full)
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomeRejected || !out.Cacheable || !strings.Contains(out.Detail, "JSON") {
				t.Fatalf("206 JSON string array (%s) = %+v, want cacheable JSON rejection", ct, out)
			}
		})
	}

	t.Run("200 padded 65537B closed JSON string array rejected as JSON", func(t *testing.T) {
		head := "[\"News,https://example.test/live\"]\n"
		body := head + strings.Repeat(" ", 65537-len(head))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(srv.Close)

		sniffer := NewPlaylistSniffer(srv.Client())
		out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
		if out.Kind != SniffOutcomeRejected || !out.Cacheable || !strings.Contains(out.Detail, "JSON") {
			t.Fatalf("200 padded JSON string array = %+v, want cacheable JSON rejection", out)
		}
	})

	encodeBOMLess := func(s string, le bool) []byte {
		out := make([]byte, 0, len(s)*2)
		for _, r := range s {
			if le {
				out = append(out, byte(r), byte(r>>8))
			} else {
				out = append(out, byte(r>>8), byte(r))
			}
		}
		return out
	}
	fullLE := encodeBOMLess(" #EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n", true)
	fullBE := encodeBOMLess(" #EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n", false)
	for _, tc := range []struct {
		name string
		ct   string
		part []byte
		full []byte
	}{
		{"UTF-16LE leading space 20 00 23 under audio/mpeg", "audio/mpeg", fullLE[:3], fullLE},
		{"UTF-16BE leading space 00 20 00 under text/html", "text/html", fullBE[:3], fullBE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rangedHits, fullHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ct)
				if r.Header.Get("Range") != "" {
					rangedHits.Add(1)
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(tc.part)-1, len(tc.full)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(tc.part)
					return
				}
				fullHits.Add(1)
				_, _ = w.Write(tc.full)
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
				t.Fatalf("%s = %+v, want cacheable playlist after retry", tc.name, out)
			}
			if rangedHits.Load() != 1 || fullHits.Load() != 1 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
			}
		})
	}
}

// TestWave5Review17SeparatorCutUnicodeSpaceUTF16AndRepeatedSpacePCM verifies:
//  1. A 206 audio/mpeg range ending at the TXT comma separator (`News,` or
//     `News,  `) retries full GET and classifies as a TXT playlist.
//  2. BOM-less UTF-16LE (`00 30 23`) and UTF-16BE (`30 00 00`) 3-byte prefixes
//     with leading U+3000 ideographic space before `#EXTM3U` retry full GET.
//  3. Repeated big-endian 0x0020 PCM samples under audio/L16 (both 206 16-byte
//     and 200 65,538-byte bodies) remain single_stream instead of rejecting.
func TestWave5Review17SeparatorCutUnicodeSpaceUTF16AndRepeatedSpacePCM(t *testing.T) {
	for _, part := range []string{"News,", "News, \t"} {
		t.Run("206 audio/mpeg TXT separator cut "+part, func(t *testing.T) {
			full := part + "https://example.test/live\n"
			var rangedHits, fullHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "audio/mpeg")
				if r.Header.Get("Range") != "" {
					rangedHits.Add(1)
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part)-1, len(full)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, part)
					return
				}
				fullHits.Add(1)
				_, _ = io.WriteString(w, full)
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
				t.Fatalf("206 audio/mpeg separator cut %q = %+v, want cacheable playlist after retry", part, out)
			}
			if rangedHits.Load() != 1 || fullHits.Load() != 1 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
			}
		})
	}

	encodeBOMLess := func(s string, le bool) []byte {
		out := make([]byte, 0, len(s)*2)
		for _, r := range s {
			if le {
				out = append(out, byte(r), byte(r>>8))
			} else {
				out = append(out, byte(r>>8), byte(r))
			}
		}
		return out
	}
	fullLE := encodeBOMLess("\u3000#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n", true)
	fullBE := encodeBOMLess("\u3000#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n", false)
	for _, tc := range []struct {
		name string
		ct   string
		part []byte
		full []byte
	}{
		{"UTF-16LE U+3000 00 30 23 under audio/mpeg", "audio/mpeg", fullLE[:3], fullLE},
		{"UTF-16BE U+3000 30 00 00 under text/html", "text/html", fullBE[:3], fullBE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rangedHits, fullHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ct)
				if r.Header.Get("Range") != "" {
					rangedHits.Add(1)
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(tc.part)-1, len(tc.full)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(tc.part)
					return
				}
				fullHits.Add(1)
				_, _ = w.Write(tc.full)
			}))
			t.Cleanup(srv.Close)

			sniffer := NewPlaylistSniffer(srv.Client())
			out := sniffer.Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
				t.Fatalf("%s = %+v, want cacheable playlist after retry", tc.name, out)
			}
			if rangedHits.Load() != 1 || fullHits.Load() != 1 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
			}
		})
	}

	t.Run("audio/L16 repeated 00 20 PCM 206 and 200 stay single_stream", func(t *testing.T) {
		pcm16 := bytes.Repeat([]byte{0x00, 0x20}, 8)
		pcmLong := bytes.Repeat([]byte{0x00, 0x20}, 32769)

		srv206 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/L16")
			w.Header().Set("Content-Range", "bytes 0-15/256")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(pcm16)
		}))
		t.Cleanup(srv206.Close)
		out206 := NewPlaylistSniffer(srv206.Client()).Sniff(t.Context(), srv206.URL, nil, "")
		if out206.Kind != SniffOutcomeSingleStream || !out206.Cacheable {
			t.Fatalf("206 audio/L16 00 20 = %+v, want cacheable single_stream", out206)
		}

		srv200 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/L16")
			_, _ = w.Write(pcmLong)
		}))
		t.Cleanup(srv200.Close)
		out200 := NewPlaylistSniffer(srv200.Client()).Sniff(t.Context(), srv200.URL, nil, "")
		if out200.Kind != SniffOutcomeSingleStream || !out200.Cacheable {
			t.Fatalf("200 audio/L16 00 20 = %+v, want cacheable single_stream", out200)
		}
	})
}

// TestWave5Review18WhitespaceUTF16HTMLAndBinaryPCMCommaCutoff verifies:
//  1. A 2-byte whitespace-only BOM-less UTF-16BE 206 (`00 20` or `30 00`) under
//     text/html retries full GET to classify as an M3U playlist instead of caching
//     an HTML rejection (while audio/L16 PCM keeps single_stream).
//  2. Raw audio/L16 PCM containing binary control bytes before an LF + `News, `
//     cutoff (both 64 KiB 200 and 8-byte 206) remains cacheable single_stream.
func TestWave5Review18WhitespaceUTF16HTMLAndBinaryPCMCommaCutoff(t *testing.T) {
	encodeBE := func(s string) []byte {
		out := make([]byte, 0, len(s)*2)
		for _, r := range s {
			out = append(out, byte(r>>8), byte(r))
		}
		return out
	}
	for _, tc := range []struct {
		name string
		lead string
	}{
		{"ASCII space 00 20", " "},
		{"U+3000 space 30 00", "\u3000"},
	} {
		t.Run("206 text/html 2B UTF-16BE "+tc.name+" retries to playlist", func(t *testing.T) {
			full := encodeBE(tc.lead + "#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n")
			part := full[:2]
			var rangedHits, fullHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				if r.Header.Get("Range") != "" {
					rangedHits.Add(1)
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part)-1, len(full)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(part)
					return
				}
				fullHits.Add(1)
				_, _ = w.Write(full)
			}))
			t.Cleanup(srv.Close)

			out := NewPlaylistSniffer(srv.Client()).Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
				t.Fatalf("%s = %+v, want cacheable playlist after retry", tc.name, out)
			}
			if rangedHits.Load() != 1 || fullHits.Load() != 1 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
			}
		})
	}

	t.Run("audio/L16 PCM with control bytes before LF+News, stays single_stream", func(t *testing.T) {
		tail := []byte{0x00, 0x0A, 'N', 'e', 'w', 's', ',', ' ', 0x00, 0x01}
		body200 := append(bytes.Repeat([]byte{0x05, 0x04}, 32764), tail...)
		srv200 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/L16")
			_, _ = w.Write(body200)
		}))
		t.Cleanup(srv200.Close)
		out200 := NewPlaylistSniffer(srv200.Client()).Sniff(t.Context(), srv200.URL, nil, "")
		if out200.Kind != SniffOutcomeSingleStream || !out200.Cacheable {
			t.Fatalf("200 audio/L16 comma cutoff = %+v, want cacheable single_stream", out200)
		}

		part206 := []byte{0x00, 0x0A, 'N', 'e', 'w', 's', ',', ' '}
		full206 := append(append([]byte(nil), part206...), bytes.Repeat([]byte{0x00, 0x01}, 8)...)
		srv206 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/L16")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part206)-1, len(full206)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(part206)
		}))
		t.Cleanup(srv206.Close)
		out206 := NewPlaylistSniffer(srv206.Client()).Sniff(t.Context(), srv206.URL, nil, "")
		if out206.Kind != SniffOutcomeSingleStream || !out206.Cacheable {
			t.Fatalf("206 audio/L16 comma cutoff = %+v, want cacheable single_stream", out206)
		}
	})
}

// TestWave5Review19SplitSpaceMalformedPCMNBSPTXTAndUnusedFormToken verifies:
//  1. 206 ranges splitting leading Unicode whitespace (UTF-16LE `20 00 20` under
//     text/html, UTF-16BE `30 00 30` under application/json, UTF-8 `E3 80` under
//     text/html) retry full GET instead of caching MIME-based rejections.
//  2. Invalid 0xFF at the sniff boundary (`N\nNews,\xff` in 206 or 64 KiB cap
//     200 under audio/L16) stays cacheable single_stream.
//  3. Unicode whitespace (U+00A0) after a TXT separator (`News,\u00A0https://...`)
//     retries on 206 and classifies as a TXT playlist.
//  4. An overlong 257-byte unused form `token` field does not override valid
//     `X-Upload-Token` header authentication, while still failing with 403 when
//     form authentication is relied upon.
func TestWave5Review19SplitSpaceMalformedPCMNBSPTXTAndUnusedFormToken(t *testing.T) {
	encodeUTF16 := func(s string, le bool) []byte {
		out := make([]byte, 0, len(s)*2)
		for _, r := range s {
			if le {
				out = append(out, byte(r), byte(r>>8))
			} else {
				out = append(out, byte(r>>8), byte(r))
			}
		}
		return out
	}
	fullLE := encodeUTF16("  #EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n", true)
	fullBE := encodeUTF16("\u3000\u3000#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n", false)
	fullUTF8 := []byte("\u3000#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n")

	for _, tc := range []struct {
		name string
		ct   string
		part []byte
		full []byte
	}{
		{"UTF-16LE 20 00 20 under text/html", "text/html", fullLE[:3], fullLE},
		{"UTF-16BE 30 00 30 under application/json", "application/json", fullBE[:3], fullBE},
		{"UTF-8 E3 80 under text/html", "text/html", fullUTF8[:2], fullUTF8},
	} {
		t.Run("206 split leading whitespace "+tc.name, func(t *testing.T) {
			var rangedHits, fullHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ct)
				if r.Header.Get("Range") != "" {
					rangedHits.Add(1)
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(tc.part)-1, len(tc.full)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(tc.part)
					return
				}
				fullHits.Add(1)
				_, _ = w.Write(tc.full)
			}))
			t.Cleanup(srv.Close)

			out := NewPlaylistSniffer(srv.Client()).Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
				t.Fatalf("%s = %+v, want cacheable playlist after retry", tc.name, out)
			}
			if rangedHits.Load() != 1 || fullHits.Load() != 1 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
			}
		})
	}

	t.Run("audio/L16 invalid 0xFF boundary stays single_stream", func(t *testing.T) {
		part := []byte("N\nNews,\xff")
		full206 := append(append([]byte(nil), part...), bytes.Repeat([]byte{0x00, 0x01}, 8)...)
		srv206 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/L16")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part)-1, len(full206)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(part)
		}))
		t.Cleanup(srv206.Close)
		out206 := NewPlaylistSniffer(srv206.Client()).Sniff(t.Context(), srv206.URL, nil, "")
		if out206.Kind != SniffOutcomeSingleStream || !out206.Cacheable {
			t.Fatalf("206 audio/L16 0xFF = %+v, want cacheable single_stream", out206)
		}

		body200 := append(bytes.Repeat([]byte("A"), maxSniffPrefixBytes-len(part)), part...)
		body200 = append(body200, 0x00, 0x01)
		srv200 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/L16")
			_, _ = w.Write(body200)
		}))
		t.Cleanup(srv200.Close)
		out200 := NewPlaylistSniffer(srv200.Client()).Sniff(t.Context(), srv200.URL, nil, "")
		if out200.Kind != SniffOutcomeSingleStream || !out200.Cacheable {
			t.Fatalf("200 audio/L16 0xFF = %+v, want cacheable single_stream", out200)
		}
	})

	t.Run("206 audio/L16 TXT NBSP after comma retries to playlist", func(t *testing.T) {
		part := "News,\u00A0"
		full := part + "https://example.test/live\n"
		var rangedHits, fullHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/L16")
			if r.Header.Get("Range") != "" {
				rangedHits.Add(1)
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(part)-1, len(full)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, part)
				return
			}
			fullHits.Add(1)
			_, _ = io.WriteString(w, full)
		}))
		t.Cleanup(srv.Close)

		out := NewPlaylistSniffer(srv.Client()).Sniff(t.Context(), srv.URL, nil, "")
		if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
			t.Fatalf("206 audio/L16 NBSP TXT = %+v, want cacheable playlist after retry", out)
		}
		if rangedHits.Load() != 1 || fullHits.Load() != 1 {
			t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
		}
	})

	t.Run("LAN upload ignores overlong unused form token when X-Upload-Token authenticates", func(t *testing.T) {
		var uploaded bool
		srv, err := StartLANUploadServer("", func(_ string, _ []byte) error {
			uploaded = true
			return nil
		})
		if err != nil {
			t.Fatalf("StartLANUploadServer: %v", err)
		}
		t.Cleanup(func() { _ = srv.Close() })

		overlongToken := strings.Repeat("t", 257)
		form := url.Values{
			"token":   {overlongToken},
			"title":   {"Valid"},
			"content": {"#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n"},
		}
		req := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Upload-Token", srv.Token())
		rec := httptest.NewRecorder()
		srv.server.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !uploaded {
			t.Fatalf("authenticated upload with overlong unused form token = (%d, uploaded=%v, body=%q), want 200",
				rec.Code, uploaded, strings.TrimSpace(rec.Body.String()))
		}

		// Without header/query auth, the overlong form token still returns 403.
		req2 := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(form.Encode()))
		req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec2 := httptest.NewRecorder()
		srv.server.Handler.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusForbidden {
			t.Fatalf("unauthenticated overlong form token = %d, want 403", rec2.Code)
		}
	})
}

// TestWave5Review20OneByteSpaceFormFeedUFFFDUTF16GBKLabelAndMultipartToken verifies:
//  1. 1-byte BOM-less UTF-16 whitespace prefixes (`A0` LE NBSP under text/html,
//     `00` BE ASCII space under application/json) retry full GET.
//  2. Form feed after a TXT separator (`News,\f`) under audio/L16 retries to TXT.
//  3. Literal U+FFFD in a valid UTF-8 TXT name (`News \uFFFD,`) retries to TXT.
//  4. BOM-prefixed UTF-16LE `News,\u00A0` and GBK `D0 C2 CE C5 2C` (`新闻,`) under
//     audio/L16 retry to TXT.
//  5. A closed JSON-shaped channel label `[{"tag":"HD"}]` on an unfinished line
//     under text/plain retries to TXT instead of caching JSON rejection.
//  6. Multipart upload with header or query auth ignores an overlong 257-byte
//     unused `token` part, while unauthenticated overlong multipart tokens return 403.
func TestWave5Review20OneByteSpaceFormFeedUFFFDUTF16GBKLabelAndMultipartToken(t *testing.T) {
	encodeUTF16 := func(s string, le bool, bom bool) []byte {
		var out []byte
		if bom {
			if le {
				out = append(out, 0xFF, 0xFE)
			} else {
				out = append(out, 0xFE, 0xFF)
			}
		}
		for _, r := range s {
			if le {
				out = append(out, byte(r), byte(r>>8))
			} else {
				out = append(out, byte(r>>8), byte(r))
			}
		}
		return out
	}

	fullLE := encodeUTF16("\u00A0#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n", true, false)
	fullBE := encodeUTF16(" #EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n", false, false)
	fullUTF16TXT := encodeUTF16("News,\u00A0https://example.test/live\n", true, true)
	gbkPrefix := []byte{0xD0, 0xC2, 0xCE, 0xC5, 0x2C} // GBK "新闻,"
	gbkFull := append(append([]byte(nil), gbkPrefix...), []byte("https://example.test/live\n")...)

	for _, tc := range []struct {
		name string
		ct   string
		part []byte
		full []byte
	}{
		{"1B UTF-16LE NBSP A0 under text/html", "text/html", fullLE[:1], fullLE},
		{"1B UTF-16BE space 00 under application/json", "application/json", fullBE[:1], fullBE},
		{"form feed after TXT comma under audio/L16", "audio/L16", []byte("News,\f"), []byte("News,\fhttps://example.test/live\n")},
		{"literal U+FFFD in UTF-8 TXT name under audio/L16", "audio/L16", []byte("News \uFFFD,"), []byte("News \uFFFD,https://example.test/live\n")},
		{"BOM UTF-16LE TXT under audio/L16", "audio/L16", encodeUTF16("News,\u00A0", true, true), fullUTF16TXT},
		{"GBK TXT prefix under audio/L16", "audio/L16", gbkPrefix, gbkFull},
		{"closed JSON-shaped label on unfinished line under text/plain", "text/plain", []byte(`[{"tag":"HD"}]`), []byte(`[{"tag":"HD"}],https://example.test/live` + "\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rangedHits, fullHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ct)
				if r.Header.Get("Range") != "" {
					rangedHits.Add(1)
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(tc.part)-1, len(tc.full)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(tc.part)
					return
				}
				fullHits.Add(1)
				_, _ = w.Write(tc.full)
			}))
			t.Cleanup(srv.Close)

			out := NewPlaylistSniffer(srv.Client()).Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
				t.Fatalf("%s = %+v, want cacheable playlist after retry", tc.name, out)
			}
			if rangedHits.Load() != 1 || fullHits.Load() != 1 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
			}
		})
	}

	t.Run("multipart upload ignores overlong unused token part when authenticated by header or query", func(t *testing.T) {
		var uploads atomic.Int32
		srv, err := StartLANUploadServer("", func(_ string, _ []byte) error {
			uploads.Add(1)
			return nil
		})
		if err != nil {
			t.Fatalf("StartLANUploadServer: %v", err)
		}
		t.Cleanup(func() { _ = srv.Close() })

		makeMultipart := func() ([]byte, string) {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			_ = mw.WriteField("token", strings.Repeat("x", 257))
			_ = mw.WriteField("title", "Multipart OK")
			_ = mw.WriteField("content", "#EXTM3U\n#EXTINF:-1,CCTV1\nhttps://example.test/live.m3u8\n")
			_ = mw.Close()
			return buf.Bytes(), mw.FormDataContentType()
		}

		// 1. Authenticated via X-Upload-Token header.
		body, ct := makeMultipart()
		req1 := httptest.NewRequest(http.MethodPost, "/upload", bytes.NewReader(body))
		req1.Header.Set("Content-Type", ct)
		req1.Header.Set("X-Upload-Token", srv.Token())
		rec1 := httptest.NewRecorder()
		srv.server.Handler.ServeHTTP(rec1, req1)
		if rec1.Code != http.StatusOK || uploads.Load() != 1 {
			t.Fatalf("header-auth multipart = (%d, uploads=%d, body=%q), want 200", rec1.Code, uploads.Load(), strings.TrimSpace(rec1.Body.String()))
		}

		// 2. Authenticated via query token.
		body2, ct2 := makeMultipart()
		req2 := httptest.NewRequest(http.MethodPost, "/upload?token="+url.QueryEscape(srv.Token()), bytes.NewReader(body2))
		req2.Header.Set("Content-Type", ct2)
		rec2 := httptest.NewRecorder()
		srv.server.Handler.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusOK || uploads.Load() != 2 {
			t.Fatalf("query-auth multipart = (%d, uploads=%d, body=%q), want 200", rec2.Code, uploads.Load(), strings.TrimSpace(rec2.Body.String()))
		}

		// 3. Unauthenticated overlong multipart token still returns 403.
		body3, ct3 := makeMultipart()
		req3 := httptest.NewRequest(http.MethodPost, "/upload", bytes.NewReader(body3))
		req3.Header.Set("Content-Type", ct3)
		rec3 := httptest.NewRecorder()
		srv.server.Handler.ServeHTTP(rec3, req3)
		if rec3.Code != http.StatusForbidden {
			t.Fatalf("unauthenticated overlong multipart token = %d, want 403", rec3.Code)
		}
	})
}

// TestWave5Review21SplitUTF16TXTBOMMalformedPCMAndUnclosedJSONLabel verifies:
//  1. 13-byte BOM-prefixed UTF-16LE/BE `News,\u00A0` cut inside the whitespace
//     character under 206 audio/L16 retries full GET and classifies as TXT.
//  2. BOM-like PCM `EF BB BF 4E 0A 4E 65 77 73 2C FF` under 206 audio/L16 stays
//     cacheable single_stream without retrying into a 503 full-GET error.
//  3. `[{"tag":"HD"}` cut just before `]` on an unfinished 206 text/plain line
//     retries full GET and classifies as a TXT playlist.
func TestWave5Review21SplitUTF16TXTBOMMalformedPCMAndUnclosedJSONLabel(t *testing.T) {
	encodeUTF16BOM := func(s string, le bool) []byte {
		var out []byte
		if le {
			out = append(out, 0xFF, 0xFE)
		} else {
			out = append(out, 0xFE, 0xFF)
		}
		for _, r := range s {
			if le {
				out = append(out, byte(r), byte(r>>8))
			} else {
				out = append(out, byte(r>>8), byte(r))
			}
		}
		return out
	}

	fullLE := encodeUTF16BOM("News,\u00A0https://example.test/live\n", true)
	fullBE := encodeUTF16BOM("News,\u00A0https://example.test/live\n", false)
	for _, tc := range []struct {
		name string
		ct   string
		part []byte
		full []byte
	}{
		{"13B BOM UTF-16LE split NBSP under audio/L16", "audio/L16", fullLE[:13], fullLE},
		{"13B BOM UTF-16BE split NBSP under audio/L16", "audio/L16", fullBE[:13], fullBE},
		{"unclosed JSON-shaped label before ] under text/plain", "text/plain", []byte(`[{"tag":"HD"}`), []byte(`[{"tag":"HD"}],https://example.test/live` + "\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rangedHits, fullHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ct)
				if r.Header.Get("Range") != "" {
					rangedHits.Add(1)
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(tc.part)-1, len(tc.full)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(tc.part)
					return
				}
				fullHits.Add(1)
				_, _ = w.Write(tc.full)
			}))
			t.Cleanup(srv.Close)

			out := NewPlaylistSniffer(srv.Client()).Sniff(t.Context(), srv.URL, nil, "")
			if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
				t.Fatalf("%s = %+v, want cacheable playlist after retry", tc.name, out)
			}
			if rangedHits.Load() != 1 || fullHits.Load() != 1 {
				t.Fatalf("hits = (ranged=%d, full=%d), want (1, 1)", rangedHits.Load(), fullHits.Load())
			}
		})
	}

	t.Run("BOM-like malformed PCM stays single_stream without retrying into 503", func(t *testing.T) {
		part := []byte{0xEF, 0xBB, 0xBF, 'N', '\n', 'N', 'e', 'w', 's', ',', 0xFF}
		var fullHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") != "" {
				w.Header().Set("Content-Type", "audio/L16")
				w.Header().Set("Content-Range", "bytes 0-10/100")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(part)
				return
			}
			fullHits.Add(1)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}))
		t.Cleanup(srv.Close)

		out := NewPlaylistSniffer(srv.Client()).Sniff(t.Context(), srv.URL, nil, "")
		if out.Kind != SniffOutcomeSingleStream || !out.Cacheable {
			t.Fatalf("BOM-like malformed PCM = %+v, want cacheable single_stream", out)
		}
		if fullHits.Load() != 0 {
			t.Fatalf("fullHits = %d, want 0 (no retry on malformed PCM)", fullHits.Load())
		}
	})
}
