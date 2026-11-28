package netx

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"kankan/internal/testmedia"
)

func TestRound48HTTPProbeRetriesTruncatedGzipRanges(t *testing.T) {
	const hls = "#EXTM3U\n#EXT-X-ENDLIST\n"
	stored := testmedia.StoredGzipPayload(t, []byte(hls))
	empty := testmedia.GzipPayload(t, nil, 0, "")
	html := "<!--demo-a--><html><body>demo-b</body></html>"
	encodedHTML := testmedia.GzipPayload(t, []byte(html), 0, "")
	limitBody := strings.Repeat("a", HTTPHTMLSampleSize)
	atLimit := testmedia.GzipPayload(t, []byte(limitBody), 0, "")
	largeBody := limitBody + strings.Repeat("b", 500)
	large := testmedia.GzipPayload(t, []byte(largeBody), 0, "")
	badCRC := slices.Clone(stored)
	badCRC[len(badCRC)-8] ^= 1

	for _, tc := range []struct {
		name        string
		full        []byte
		partial     []byte
		callerRange bool
		retry       bool
		want        string
		readErr     error
	}{
		{name: "header only", full: stored, partial: stored[:10], retry: true, want: hls},
		{name: "one deflate byte", full: stored, partial: stored[:11], retry: true, want: hls},
		{name: "two deflate bytes", full: stored, partial: stored[:12], retry: true, want: hls},
		{name: "complete empty member", full: stored, partial: empty, retry: true, want: hls},
		{name: "truncated HTML with decoded bytes", full: encodedHTML, partial: encodedHTML[:len(encodedHTML)-8], retry: true, want: html},
		{name: "complete tiny partial", full: stored, partial: stored, want: hls},
		{name: "truncated at peek limit", full: atLimit, partial: atLimit[:len(atLimit)-8], want: limitBody, readErr: io.ErrUnexpectedEOF},
		{name: "bytes replayed beyond limit", full: large, partial: large, want: largeBody},
		{name: "caller range", full: stored, partial: stored[:10], callerRange: true, readErr: io.ErrUnexpectedEOF},
		{name: "truncated full response", full: stored[:len(stored)-8], want: hls, readErr: io.ErrUnexpectedEOF},
		{name: "corrupt full response", full: badCRC, want: hls, readErr: gzip.ErrChecksum},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, ranges := testmedia.GzipPartialProbeOrigin(t, tc.full, tc.partial)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin.URL+"/demo-a", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept-Encoding", "gzip")
			req.Header.Set("Range", "bytes=0-1023")
			resp, err := DoHTTPProbe(origin.Client(), req, !tc.callerRange)
			if resp != nil {
				defer resp.Body.Close()
			}
			if err != nil || resp == nil {
				t.Fatalf("probe = %v, %v", resp, err)
			}
			wantRanges := []string{"bytes=0-1023"}
			wantStatus := http.StatusOK
			if tc.retry {
				wantRanges = append(wantRanges, "")
			} else if tc.partial != nil {
				wantStatus = http.StatusPartialContent
			}
			if got := ranges(); !slices.Equal(got, wantRanges) {
				t.Fatalf("ranges = %q, want %q", got, wantRanges)
			}
			if resp.StatusCode != wantStatus || !resp.Uncompressed || req.Header.Get("Range") != wantRanges[0] {
				t.Fatalf("response status=%d, decoded=%t, original range=%q", resp.StatusCode, resp.Uncompressed, req.Header.Get("Range"))
			}
			body, err := io.ReadAll(resp.Body)
			if string(body) != tc.want || !errors.Is(err, tc.readErr) {
				t.Fatalf("body matched=%t (%d bytes), error=%v, want %d bytes and %v", string(body) == tc.want, len(body), err, len(tc.want), tc.readErr)
			}
		})
	}
}
