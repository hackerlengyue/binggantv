package source

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReview7SniffCompleteCappedLines(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"CR-only", "#EXTM3U\r#EXTINF:-1,Channel\rhttps://media.example/live.ts\r#" + strings.Repeat("p", maxSniffPrefixBytes)},
		{"relative", "#EXTM3U\n#EXTINF:-1,Channel\n/live.ts\n#" + strings.Repeat("p", maxSniffPrefixBytes)},
		{"cut HLS tag", func() string {
			entry := "#EXTM3U\r\n#EXTINF:-1,Channel\r\nhttps://media.example/live.ts\r\n"
			tag := "#EXT-X-ENDLIST"
			return entry + "#" + strings.Repeat("p", maxSniffPrefixBytes-len(entry)-len(tag)-3) + "\r\n" + tag + "-OTHER\r\n"
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirect" {
					http.Redirect(w, r, "/lists/channels.m3u", http.StatusFound)
					return
				}
				hits.Add(1)
				http.ServeContent(w, r, "channels.m3u", time.Time{}, strings.NewReader(tc.body))
			}))
			defer srv.Close()
			sniffer := NewPlaylistSniffer(srv.Client())
			for range 2 {
				out := sniffer.Sniff(t.Context(), srv.URL+"/redirect", nil, "")
				if out.Kind != SniffOutcomePlaylist || !out.Cacheable {
					t.Fatalf("sniff = %+v, want cacheable playlist", out)
				}
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("origin requests = %d, want 1", got)
			}
		})
	}
}

func TestReview7SniffRejectsOversizeChunkedRangeAtCap(t *testing.T) {
	entry := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n"
	body := entry + strings.Repeat("\n", maxSniffPrefixBytes+1-len(entry))
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Range", "bytes 0-65535/70000")
		w.WriteHeader(http.StatusPartialContent)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	sniffer := NewPlaylistSniffer(srv.Client())
	for range 2 {
		out := sniffer.Sniff(t.Context(), srv.URL, map[string]string{"Range": "bytes=0-65535"}, "")
		if out.Kind != SniffOutcomeRejected || out.Cacheable {
			t.Fatalf("sniff = %+v, want uncacheable rejection", out)
		}
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("origin requests = %d, want 2", got)
	}
}

func TestReview7HLSRestartFetchOrder(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps []struct{ seq, fetch, want uint64 }
	}{
		{"nonoverlapping", []struct{ seq, fetch, want uint64 }{{0, 4, 10000}, {5, 5, 5}, {10, 6, 10}}},
		{"delayed pre-reset", []struct{ seq, fetch, want uint64 }{{0, 4, 10000}, {1, 5, 1}, {10001, 3, 1}, {2, 6, 2}}},
		{"delayed reset candidate", []struct{ seq, fetch, want uint64 }{{0, 5, 10000}, {1, 4, 10000}, {2, 6, 2}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, base, _, owner := review6HLSFixture(t)
			commit := func(seq, fetch uint64) {
				t.Helper()
				if _, err := rewriteSameOriginProxyPlaylistWithFetchSeq(review6VariantPlaylist(seq, 2), base, HLSVariables{}, reg, true, owner, fetch); err != nil {
					t.Fatal(err)
				}
			}
			commit(10000, 2)
			for _, step := range tc.steps {
				commit(step.seq, step.fetch)
				if got := reg.generations[owner].windowStart; got != step.want {
					t.Fatalf("fetch %d, media seq %d: retained seq %d, want %d", step.fetch, step.seq, got, step.want)
				}
			}
		})
	}
}

func review7SharedSnapshotBatch() (*HLSProxyTargets, *HLSProxyBatch, string) {
	reg := &HLSProxyTargets{}
	root := reg.RegisterRoot("https://origin.example/index.m3u8", HLSVariables{})
	batch := reg.NewBatch()
	batch.owner = root
	batch.fetchSeq = 1
	for i := range 8188 {
		key := fmt.Sprintf("https://origin.example/key/%04d", i)
		batch.window.beginActiveKey(key)
		_, err := batch.registerReference(key, HLSVariables{}, hlsResourceKey, hlsReferenceActiveKey)
		if err != nil {
			panic(err)
		}
	}
	for i := range 16384 {
		uri := fmt.Sprintf("https://origin.example/segment/%d.ts", i%2)
		if _, err := batch.registerReference(uri, HLSVariables{}, hlsResourceSegment, hlsReferenceFullSegment); err != nil {
			panic(err)
		}
	}
	return reg, batch, root
}

func TestReview7HLSSharedSnapshotCommit(t *testing.T) {
	reg, batch, root := review7SharedSnapshotBatch()
	input := &batch.window.segments[0].keyTokens[0]
	start := time.Now()
	if err := batch.Commit(); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 750*time.Millisecond {
		t.Fatalf("shared snapshot commit took %v", elapsed)
	}
	runs := reg.generations[root].segments
	if len(runs) != 16384 || reg.keyRefs != 8188 {
		t.Fatalf("runs = %d, retained key refs = %d", len(runs), reg.keyRefs)
	}
	canonical := &runs[0].keyTokens[0]
	if canonical == input {
		t.Fatal("commit retained the staged snapshot")
	}
	for i, run := range runs {
		if len(run.keyTokens) != 8188 || &run.keyTokens[0] != canonical {
			t.Fatalf("run %d has a separate key snapshot", i)
		}
	}
}

func BenchmarkReview7HLSSharedSnapshotCommit(b *testing.B) {
	for b.Loop() {
		b.StopTimer()
		_, batch, _ := review7SharedSnapshotBatch()
		b.StartTimer()
		if err := batch.Commit(); err != nil {
			b.Fatal(err)
		}
	}
}

func TestReview7HLSDeltaSnapshotOverflowPreservesGeneration(t *testing.T) {
	reg, base, _, owner := review6HLSFixture(t)
	prior, err := rewriteSameOriginProxyPlaylistWithFetchSeq(review6VariantPlaylist(10, 2), base, HLSVariables{}, reg, true, owner, 2)
	if err != nil {
		t.Fatal(err)
	}
	skippedToken := review6PlainTokens(prior)[0]
	var delta strings.Builder
	delta.WriteString("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:10\n#EXT-X-SKIP:SKIPPED-SEGMENTS=1\n")
	for i := range 181 {
		fmt.Fprintf(&delta, "#EXT-X-KEY:METHOD=SAMPLE-AES,KEYFORMAT=\"format-%d\",URI=\"/key/%d\"\n#EXTINF:2,\n/new/%d.ts\n", i, i, i)
	}
	_, err = rewriteSameOriginProxyPlaylistWithFetchSeq(delta.String(), base, HLSVariables{}, reg, true, owner, 3)
	if !errors.Is(err, ErrHLSProxyBudgetExceeded) {
		t.Fatalf("delta rewrite = %v, want budget error", err)
	}
	if _, protected := reg.protected[skippedToken]; !protected || reg.generations[owner].fetchSeq != 2 {
		t.Fatal("failed delta changed the prior generation or unprotected its skipped segment")
	}
}

type review7RepeatByte byte

func (c review7RepeatByte) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(c)
	}
	return len(p), nil
}

func TestReview7LANUploadLargeAndChunkedForms(t *testing.T) {
	var length int
	var title string
	srv, err := StartLANUploadServer("127.0.0.1:0", func(name string, raw []byte) error {
		length, title = len(raw), name
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	for _, size := range []int64{128 << 10, maxPlaylistBytes} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			prefix := "name=Local+%26+Remote&content="
			body := io.MultiReader(strings.NewReader(prefix), io.LimitReader(review7RepeatByte('a'), size))
			req := httptest.NewRequest(http.MethodPost, "/upload", body)
			req.ContentLength = -1
			if size == maxPlaylistBytes {
				req.ContentLength = int64(len(prefix)) + size
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
			req.Header.Set("X-Upload-Token", srv.Token())
			rec := httptest.NewRecorder()
			srv.server.Handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || int64(length) != size || title != "Local & Remote" {
				t.Fatalf("upload = HTTP %d, length %d, title %q; %s", rec.Code, length, title, rec.Body.String())
			}
		})
	}
}

func TestReview7LANUploadLeadingTrimReleasesBackingArray(t *testing.T) {
	var envelope bytes.Buffer
	mw := multipart.NewWriter(&envelope)
	if _, err := mw.CreateFormField("content"); err != nil {
		t.Fatal(err)
	}
	header := bytes.Clone(envelope.Bytes())
	envelope.Reset()
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	const content = "channel,https://example.test/live"
	body := io.MultiReader(bytes.NewReader(header), io.LimitReader(review7RepeatByte(' '), maxPlaylistBytes-int64(len(content))), strings.NewReader(content), bytes.NewReader(envelope.Bytes()))
	var retained []byte
	srv, err := StartLANUploadServerWithRelease("127.0.0.1:0", func(_ string, raw []byte, _ func()) error {
		retained = raw
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	req := httptest.NewRequest(http.MethodPost, "/upload", body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Upload-Token", srv.Token())
	rec := httptest.NewRecorder()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	srv.server.Handler.ServeHTTP(rec, req)
	runtime.GC()
	runtime.ReadMemStats(&after)
	if rec.Code != http.StatusOK || string(retained) != content {
		t.Fatalf("upload = HTTP %d, payload %q", rec.Code, retained)
	}
	if after.HeapAlloc > before.HeapAlloc+maxPlaylistBytes/2 {
		t.Fatalf("a %d-byte payload retained at least %d heap bytes", len(retained), after.HeapAlloc-before.HeapAlloc)
	}
	runtime.KeepAlive(retained)
}

func TestReview7LANUploadDiscardsRepeatedUnknownFields(t *testing.T) {
	const body = "content=channel%2Chttps%3A%2F%2Fexample.test%2Flive"
	var payload string
	srv, err := StartLANUploadServer("127.0.0.1:0", func(_ string, raw []byte) error {
		payload = string(raw)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	req := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(strings.Repeat("a=1&", 9998)+body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Upload-Token", srv.Token())
	rec := httptest.NewRecorder()
	srv.pending.limit = 8 << 10
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	srv.server.Handler.ServeHTTP(rec, req)
	runtime.ReadMemStats(&after)
	if rec.Code != http.StatusOK || payload != "channel,https://example.test/live" {
		t.Fatalf("upload = HTTP %d, payload %q; %s", rec.Code, payload, rec.Body.String())
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 128<<10 {
		t.Fatalf("ignored fields allocated %d bytes", n)
	}
}

func TestReview7LANUploadFormDecodesAcrossChunks(t *testing.T) {
	for _, n := range []int{8190, 8191} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			const key = "c%6Fntent="
			padding := strings.Repeat("x", n-len(key))
			body := key + padding + "%26%2B=%E4%B8%AD&content=ignored&name=My+List"
			budget := &lanUploadBudget{limit: 1 << 20}
			var form lanUploadForm
			if err := form.read(strings.NewReader(body), budget.reserve(0)); err != nil {
				t.Fatal(err)
			}
			if got := string(form.values[lanFormContent]); got != padding+"&+=中" {
				t.Fatalf("decoded content length = %d, expected escaped suffix and first value", len(got))
			}
			titleBytes, err := form.title()
			if err != nil {
				t.Fatalf("title err = %v", err)
			}
			if title := string(titleBytes); title != "My List" {
				t.Fatalf("title = %q", title)
			}
		})
	}
}
