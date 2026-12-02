package source

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"binggantv/internal/netx"
)

// fixedChunkReader serves its data in fixed-size reads so a sniff sees every
// possible fragment boundary deterministically.
type fixedChunkReader struct {
	data []byte
	size int
}

func (r *fixedChunkReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := min(r.size, len(r.data), len(p))
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

// m1hSplitPreludeBody places the first byte of a three-byte whitespace rune at
// offset 16, the boundary of the proxy's initial sniff sample. A classifier
// that decodes that fragment as a decisive byte streams the manifest raw.
func m1hSplitPreludeBody(tail string) string {
	return strings.Repeat(" ", 15) + "　 \xEF\xBB\xBF#EXTM3U\n" + tail
}

// TestReadPlaylistSniffPrefixBoundaryIndependentClassification is the regression
// for the playlist sniff depending on read boundaries: a multi-byte UTF-8
// whitespace rune split across reads used to be misread as a decisive
// non-playlist byte, so the same manifest was rewritten when delivered whole
// and streamed raw without URI validation when fragmented.
func TestReadPlaylistSniffPrefixBoundaryIndependentClassification(t *testing.T) {
	bodies := []string{
		m1hSplitPreludeBody("http://127.0.0.1/secret.ts\n"),
		m1hSplitPreludeBody("https://cdn.example.org/segment.ts\n"),
		"　 \xEF\xBB\xBF#EXTM3U \t\n#EXTINF:4,\nsegment.ts\n",
	}
	for _, body := range bodies {
		for name, reader := range map[string]io.Reader{
			"one chunk": strings.NewReader(body),
			"one byte":  iotest.OneByteReader(strings.NewReader(body)),
			"three byte": &fixedChunkReader{
				data: []byte(body),
				size: 3,
			},
		} {
			sniffed, _, state, err := readPlaylistSniffPrefix(reader, make([]byte, 512), 16)
			if err != nil && err != io.EOF {
				t.Fatalf("%s: readPlaylistSniffPrefix(%q) error = %v", name, body, err)
			}
			if state != netx.HLSPrefixPlaylist {
				t.Fatalf("%s: state for %q = %v, want Playlist", name, body, state)
			}
			if !bytes.HasPrefix([]byte(body), sniffed) {
				t.Fatalf("%s: sniffed bytes %q are not a prefix of %q", name, sniffed, body)
			}
		}
	}
}

// TestReadPlaylistSniffPrefixLinearOnFragmentedPrelude is the regression for
// the quadratic sniff: every short read used to rescan the whole accumulated
// buffer, so a fragmented prelude cost O(N^2). Feeding the playlist budget in
// 64-byte reads must stay linear and keep every byte.
func TestReadPlaylistSniffPrefixLinearOnFragmentedPrelude(t *testing.T) {
	const chunkSize = 64
	body := strings.Repeat(" ", maxProxyPlaylistBytes-len("#EXTM3U\n")) + "#EXTM3U\n"
	reader := &fixedChunkReader{data: []byte(body), size: chunkSize}
	start := time.Now()
	sniffed, _, state, err := readPlaylistSniffPrefix(reader, make([]byte, 512), 16)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("readPlaylistSniffPrefix error = %v", err)
	}
	if state != netx.HLSPrefixPlaylist {
		t.Fatalf("state = %v, want Playlist", state)
	}
	if len(sniffed) != len(body) {
		t.Fatalf("sniffed %d bytes, want all %d", len(sniffed), len(body))
	}
	if elapsed > 5*time.Second {
		t.Fatalf("sniffing %d fragmented prelude bytes took %v; the scan is not linear", len(body), elapsed)
	}
}

// TestSameOriginProxySniffsSplitMultibytePrelude drives the whole proxy with an
// upstream that flushes one body byte at a time, so the manifest prelude is
// split across reads exactly as a slow origin delivers it. The manifest must be
// rewritten, and its internal URI rejected, just like the single-read case.
func TestSameOriginProxySniffsSplitMultibytePrelude(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		wantStatus int
		rewritten  bool
	}{
		{
			name:       "public playlist is rewritten",
			body:       m1hSplitPreludeBody("#EXTINF:4,\nsegment.ts\n"),
			wantStatus: http.StatusOK,
			rewritten:  true,
		},
		{
			name:       "private uri is rejected",
			body:       m1hSplitPreludeBody("#EXTINF:4,\nhttp://127.0.0.1/secret.ts\n"),
			wantStatus: http.StatusBadGateway,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := review6Proxy(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				for i := 0; i < len(tc.body); i++ {
					if _, err := io.WriteString(w, tc.body[i:i+1]); err != nil {
						return
					}
					w.(http.Flusher).Flush()
					time.Sleep(2 * time.Millisecond)
				}
			}, "http://203.0.113.10/live")
			resp, got := review6Get(t, local, "")
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("proxy response = HTTP %d %q, want %d", resp.StatusCode, got, tc.wantStatus)
			}
			if tc.rewritten {
				if !bytes.Contains(got, []byte("/p/")) || bytes.Contains(got, []byte("segment.ts")) {
					t.Fatalf("split playlist was not rewritten: %q", got)
				}
				return
			}
			for _, leaked := range []string{"#EXTM3U", "127.0.0.1"} {
				if bytes.Contains(got, []byte(leaked)) {
					t.Fatalf("502 body leaked %q: %q", leaked, got)
				}
			}
		})
	}
}

// TestSameOriginProxyStreamsIncompleteSignatureMidStream is the regression for
// a legitimate non-zero-offset 206 whose binary slice happens to begin with an
// incomplete "#EXTM3U" prefix ("#" or "#EX"). EOF used to promote the fragment
// to a truncated playlist and the mid-stream guard rejected the slice with 502.
// A complete signature on a genuine mid-stream slice still fails closed.
func TestSameOriginProxyStreamsIncompleteSignatureMidStream(t *testing.T) {
	const privatePlaylist = "#EXTM3U\n#EXTINF:4,\nhttp://127.0.0.1/secret.ts\n"
	for _, tc := range []struct {
		name         string
		rangeHeader  string
		contentRange string
		body         string
		wantStatus   int
	}{
		{"hash byte", "bytes=100-100", "bytes 100-100/101", "#", http.StatusPartialContent},
		{"short token", "bytes=100-102", "bytes 100-102/500", "#EX", http.StatusPartialContent},
		{"whitespace only", "bytes=100-100", "bytes 100-100/101", " ", http.StatusPartialContent},
		{"junk token fails closed", "bytes=100-108", "bytes 100-108/500", "#EXTM3Ujunk\n", http.StatusBadGateway},
		{"complete playlist fails closed", "bytes=100-140", "bytes 100-140/500", privatePlaylist, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := review6Proxy(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				w.Header().Set("Content-Range", tc.contentRange)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, tc.body)
			}, "http://203.0.113.10/live")
			resp, got := review6Get(t, local, tc.rangeHeader)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("proxy response = HTTP %d %q, want %d", resp.StatusCode, got, tc.wantStatus)
			}
			if tc.wantStatus != http.StatusPartialContent {
				for _, leaked := range []string{"#EXTM3U", "127.0.0.1"} {
					if bytes.Contains(got, []byte(leaked)) {
						t.Fatalf("502 body leaked %q: %q", leaked, got)
					}
				}
				return
			}
			if string(got) != tc.body {
				t.Fatalf("streamed body = %q, want %q", got, tc.body)
			}
			if value := resp.Header.Get("Content-Range"); value != tc.contentRange {
				t.Fatalf("Content-Range = %q, want %q preserved", value, tc.contentRange)
			}
		})
	}
}

// TestSameOriginProxyRewritesGzipRetryWithLongPrelude is the end-to-end
// regression for the fixed 512-byte plaintext retry sample: a truncated gzip
// 206 selects an identity retry whose manifest carries a whitespace prelude
// longer than 512 bytes. The retry must be recognized and rewritten instead of
// being dropped as non-HLS and answered with 502.
func TestSameOriginProxyRewritesGzipRetryWithLongPrelude(t *testing.T) {
	playlist := strings.Repeat(" ", 600) + "　 \xEF\xBB\xBF#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Range", "bytes 0-1/100")
			w.WriteHeader(http.StatusPartialContent)
			// A gzip header cut off after its magic bytes: the proxy cannot
			// sample it and must retry without Range.
			_, _ = w.Write([]byte{0x1f, 0x8b})
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.WriteString(w, playlist)
	}))
	defer upstream.Close()

	local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10/live", SameOriginProxyOptions{
		ProxyURL: upstream.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, local, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-1")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy response = HTTP %d %q, want 200 from the rewritten retry", resp.StatusCode, body)
	}
	if !bytes.Contains(body, []byte("/p/")) || bytes.Contains(body, []byte("segment.ts")) {
		t.Fatalf("retried playlist with a long prelude was not rewritten: %q", body)
	}
}
