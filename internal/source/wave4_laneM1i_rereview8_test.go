package source

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"binggantv/internal/netx"
)

// m1iUpstreamHit records one request the proxy sent upstream.
type m1iUpstreamHit struct {
	rng      string
	encoding string
}

type m1iHitRecorder struct {
	mu   sync.Mutex
	hits []m1iUpstreamHit
}

func (r *m1iHitRecorder) record(req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hits = append(r.hits, m1iUpstreamHit{
		rng:      req.Header.Get("Range"),
		encoding: req.Header.Get("Accept-Encoding"),
	})
}

func (r *m1iHitRecorder) snapshot() []m1iUpstreamHit {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]m1iUpstreamHit(nil), r.hits...)
}

// m1iStartProxy starts the same-origin proxy for an upstream handler that is
// observed by recorder and returns the loopback URL the player would use.
func m1iStartProxy(t *testing.T, recorder *m1iHitRecorder, handle http.HandlerFunc) string {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		handle(w, r)
	}))
	t.Cleanup(upstream.Close)
	local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10/live", SameOriginProxyOptions{
		ProxyURL: upstream.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return local
}

func m1iGet(t *testing.T, local, rng string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, local, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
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
	return resp, body
}

// TestSameOriginProxyRetriesByteZeroRangeEndingInPrelude is the regression for
// a byte-zero 206 whose range ends inside the BOM/whitespace prelude of a
// playlist. The incomplete-prelude classification used to skip the unranged
// playlist retry, so the fragment was forwarded as 206 instead of the full body
// being fetched and verified. The retry must happen and the fetched manifest
// must be rewritten (public URI) or rejected (private URI), never forwarded raw.
func TestSameOriginProxyRetriesByteZeroRangeEndingInPrelude(t *testing.T) {
	const (
		publicPlaylist  = "\xef\xbb\xbf   #EXTM3U\n#EXTINF:4,\nsegment.ts\n"
		privatePlaylist = "\xef\xbb\xbf   #EXTM3U\n#EXTINF:4,\nhttp://127.0.0.1/secret.ts\n"
	)
	for _, tc := range []struct {
		name       string
		playlist   string
		wantStatus int
		rewritten  bool
	}{
		{name: "public playlist is rewritten", playlist: publicPlaylist, wantStatus: http.StatusOK, rewritten: true},
		{name: "private uri is rejected", playlist: privatePlaylist, wantStatus: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The requested window ends two bytes into the prelude: the BOM and
			// two spaces, before the signature.
			rangeBody := tc.playlist[:5]
			recorder := &m1iHitRecorder{}
			local := m1iStartProxy(t, recorder, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				if r.Header.Get("Range") != "" {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(rangeBody)-1, len(tc.playlist)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, rangeBody)
					return
				}
				_, _ = io.WriteString(w, tc.playlist)
			})
			resp, got := m1iGet(t, local, "bytes=0-4")
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("proxy response = HTTP %d %q, want %d", resp.StatusCode, got, tc.wantStatus)
			}
			if tc.rewritten {
				if !bytes.Contains(got, []byte("/p/")) || bytes.Contains(got, []byte("segment.ts")) {
					t.Fatalf("retried playlist was not rewritten: %q", got)
				}
			} else {
				for _, leaked := range []string{"#EXTM3U", "127.0.0.1"} {
					if bytes.Contains(got, []byte(leaked)) {
						t.Fatalf("502 body leaked %q: %q", leaked, got)
					}
				}
			}
			hits := recorder.snapshot()
			if len(hits) != 2 {
				t.Fatalf("upstream hits = %+v, want the ranged probe and one unranged retry", hits)
			}
			if hits[0].rng != "bytes=0-4" || hits[0].encoding != "identity" {
				t.Fatalf("ranged probe = %+v, want the client range with identity", hits[0])
			}
			if hits[1].rng != "" || hits[1].encoding != "identity" {
				t.Fatalf("unranged retry = %+v, want no range and identity", hits[1])
			}
		})
	}
}

// TestSameOriginProxyRetriesPreludeAndSignatureFragmentsAlike pins the retry
// contract for non-manifest bodies: a byte-zero 206 ending in a bare whitespace
// prelude behaves exactly like the long-standing "#E" signature fragment. Both
// select one unranged identity retry, and because the verified full body is not
// a manifest, both fail closed instead of forwarding the range fragment raw.
func TestSameOriginProxyRetriesPreludeAndSignatureFragmentsAlike(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rangeHdr  string
		rangeBody string
		fullBody  string
	}{
		{
			name:      "signature fragment",
			rangeHdr:  "bytes=0-1",
			rangeBody: "#E",
			fullBody:  "#E\x00\x01binary-payload",
		},
		{
			name:      "prelude fragment",
			rangeHdr:  "bytes=0-4",
			rangeBody: "     ",
			fullBody:  "     \x00\x01binary-payload",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &m1iHitRecorder{}
			local := m1iStartProxy(t, recorder, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				if r.Header.Get("Range") != "" {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(tc.rangeBody)-1, len(tc.fullBody)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, tc.rangeBody)
					return
				}
				_, _ = io.WriteString(w, tc.fullBody)
			})
			resp, got := m1iGet(t, local, tc.rangeHdr)
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("proxy response = HTTP %d %q, want 502 once the retried body is not a manifest", resp.StatusCode, got)
			}
			if bytes.Contains(got, []byte("binary-payload")) {
				t.Fatalf("502 body leaked the non-manifest payload: %q", got)
			}
			hits := recorder.snapshot()
			if len(hits) != 2 {
				t.Fatalf("upstream hits = %+v, want the ranged probe and one unranged retry", hits)
			}
			if hits[0].rng != tc.rangeHdr || hits[0].encoding != "identity" {
				t.Fatalf("ranged probe = %+v, want %q with identity", hits[0], tc.rangeHdr)
			}
			if hits[1].rng != "" || hits[1].encoding != "identity" {
				t.Fatalf("unranged retry = %+v, want no range and identity", hits[1])
			}
		})
	}
}

// m1iFinalEOFReader delivers its final data together with io.EOF, the other
// legal delivery pattern for the end of a body.
type m1iFinalEOFReader struct {
	data []byte
}

func (r *m1iFinalEOFReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, io.EOF
	}
	return n, nil
}

// TestReadPlaylistSniffPrefixExactBudgetMatchesEOFDelivery is the regression for
// classification at exactly maxProxyPlaylistBytes depending on whether the final
// data read carried io.EOF. A prefix that ends at the cap with a complete
// signature was accepted when EOF arrived with the last chunk, but reported
// inconclusive in the common (n, nil)-then-EOF delivery. The one-byte budget
// probe must make both deliveries classify identically.
func TestReadPlaylistSniffPrefixExactBudgetMatchesEOFDelivery(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want netx.HLSPrefixState
	}{
		{
			name: "signature at the cap",
			body: strings.Repeat(" ", maxProxyPlaylistBytes-len("#EXTM3U")) + "#EXTM3U",
			want: netx.HLSPrefixPlaylist,
		},
		{
			name: "prelude at the cap",
			body: strings.Repeat(" ", maxProxyPlaylistBytes),
			want: netx.HLSPrefixIncompletePrelude,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.body) != maxProxyPlaylistBytes {
				t.Fatalf("fixture length = %d, want exactly the playlist budget", len(tc.body))
			}
			type result struct {
				sniffed []byte
				atEOF   bool
				state   netx.HLSPrefixState
				err     error
			}
			read := func(r io.Reader) result {
				sniffed, atEOF, state, err := readPlaylistSniffPrefix(r, make([]byte, 512), 16)
				return result{sniffed: sniffed, atEOF: atEOF, state: state, err: err}
			}
			splitEOF := read(&fixedChunkReader{data: []byte(tc.body), size: 4096})
			dataEOF := read(&m1iFinalEOFReader{data: []byte(tc.body)})
			for name, got := range map[string]result{"split EOF": splitEOF, "data EOF": dataEOF} {
				if got.state != tc.want {
					t.Fatalf("%s: state = %v, want %v", name, got.state, tc.want)
				}
				if !got.atEOF {
					t.Fatalf("%s: atEOF = false, want a clean EOF exactly at the budget", name)
				}
				if !errors.Is(got.err, io.EOF) {
					t.Fatalf("%s: error = %v, want io.EOF", name, got.err)
				}
				if len(got.sniffed) != len(tc.body) {
					t.Fatalf("%s: sniffed %d bytes, want all %d", name, len(got.sniffed), len(tc.body))
				}
			}
			if dataEOF.state != splitEOF.state || dataEOF.atEOF != splitEOF.atEOF ||
				!bytes.Equal(dataEOF.sniffed, splitEOF.sniffed) {
				t.Fatalf("EOF delivery changed the classification: split=%+v data=%+v", splitEOF, dataEOF)
			}
		})
	}
}

// TestReadPlaylistSniffPrefixRejectsPastBudget pins the other side of the
// boundary: one byte past the playlist budget can never be buffered for
// validation, so the sniff must fail closed even when that byte would have been
// decisive.
func TestReadPlaylistSniffPrefixRejectsPastBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "one extra whitespace byte",
			body: strings.Repeat(" ", maxProxyPlaylistBytes+1),
		},
		{
			name: "signature terminator past the cap",
			body: strings.Repeat(" ", maxProxyPlaylistBytes-len("#EXTM3U")) + "#EXTM3U\n",
		},
		{
			name: "decisive byte past the cap",
			body: strings.Repeat(" ", maxProxyPlaylistBytes) + "X",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.body) <= maxProxyPlaylistBytes {
				t.Fatalf("fixture length = %d, want more than the playlist budget", len(tc.body))
			}
			for name, reader := range map[string]io.Reader{
				"split EOF": &fixedChunkReader{data: []byte(tc.body), size: 4096},
				"data EOF":  &m1iFinalEOFReader{data: []byte(tc.body)},
			} {
				_, atEOF, _, err := readPlaylistSniffPrefix(reader, make([]byte, 512), 16)
				if !errors.Is(err, errPlaylistSniffInconclusive) {
					t.Fatalf("%s: error = %v, want errPlaylistSniffInconclusive", name, err)
				}
				if atEOF {
					t.Fatalf("%s: atEOF = true for a body past the budget", name)
				}
			}
		})
	}
}
