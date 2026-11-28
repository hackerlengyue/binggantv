package scan

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"kankan/internal/netx"
	"kankan/internal/testmedia"
)

func TestRound48HTTPScannerRetriesTruncatedGzipSamples(t *testing.T) {
	const automaticRange = "bytes=0-65535"
	hls := testmedia.StoredGzipPayload(t, []byte("#EXTM3U\n#EXT-X-ENDLIST\n"))
	html := testmedia.GzipPayload(t, []byte("<!--demo-a--><html>demo-b</html>"), 0, "")
	unidentified := testmedia.GzipPayload(t, []byte(strings.Repeat("a", netx.HTTPHTMLSampleSize+512)), 0, "")
	for _, tc := range []struct {
		name, callerRange string
		full, partial     []byte
		retry             bool
		wantErr           error
	}{
		{name: "header only", full: hls, partial: hls[:10], retry: true},
		{name: "two deflate bytes", full: hls, partial: hls[:12], retry: true},
		{name: "truncated HTML", full: html, partial: html[:len(html)-8], retry: true, wantErr: errUnsupportedContent},
		{name: "complete tiny 206", full: hls, partial: hls},
		{name: "caller range", full: hls, partial: hls[:10], callerRange: "bytes=0-9", wantErr: io.ErrUnexpectedEOF},
		{name: "full response with truncated trailer", full: hls[:len(hls)-8], wantErr: io.ErrUnexpectedEOF},
		{name: "unexpected EOF past the shared sample", full: hls, partial: unidentified[:len(unidentified)-8], retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, ranges := testmedia.GzipPartialProbeOrigin(t, tc.full, tc.partial)
			headers := map[string]string{"Accept-Encoding": "gzip"}
			wantRanges := []string{automaticRange}
			if tc.callerRange != "" {
				headers["Range"] = tc.callerRange
				wantRanges[0] = tc.callerRange
			}
			wantStatus := http.StatusOK
			if tc.retry {
				wantRanges = append(wantRanges, "")
			} else if tc.partial != nil {
				wantStatus = http.StatusPartialContent
			}
			meta, err := HTTPProbe(t.Context(), origin.Client(), origin.URL+"/demo-a", "", headers)
			if meta.StatusCode != wantStatus || meta.ContentType != "application/octet-stream" || !errors.Is(err, tc.wantErr) {
				t.Fatalf("scan = %+v, %v, want HTTP %d, error %v", meta, err, wantStatus, tc.wantErr)
			}
			if got := ranges(); !slices.Equal(got, wantRanges) {
				t.Fatalf("ranges = %q, want %q", got, wantRanges)
			}
		})
	}
}
