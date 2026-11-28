package scan

import (
	"errors"
	"net/http"
	"slices"
	"testing"

	"kankan/internal/testmedia"
)

func TestRound47HTTPScannerDecodesExplicitGzip(t *testing.T) {
	const hls = "#EXTM3U\n#EXT-X-TARGETDURATION:3\n#EXTINF:3,\ndemo-b.ts\n#EXT-X-ENDLIST\n"
	const xhtml = `<?xml version="1.0"?><html xmlns="http://www.w3.org/1999/xhtml"><body>demo-a</body></html>`
	for _, tc := range []struct {
		name, body, customRange string
		extra, status           int
		partial, playable       bool
		wantRanges              []string
	}{
		{name: "full HLS", body: hls, playable: true, status: http.StatusOK, wantRanges: []string{"bytes=0-65535"}},
		{name: "full XHTML", body: xhtml, status: http.StatusOK, wantRanges: []string{"bytes=0-65535"}},
		{name: "truncated header before HLS", body: hls, extra: 65535, partial: true, playable: true, status: http.StatusOK, wantRanges: []string{"bytes=0-65535", ""}},
		{name: "truncated header before XHTML", body: xhtml, extra: 65535, partial: true, status: http.StatusOK, wantRanges: []string{"bytes=0-65535", ""}},
		{name: "caller zero range", body: hls, partial: true, customRange: "bytes=0-", playable: true, status: http.StatusPartialContent, wantRanges: []string{"bytes=0-"}},
		{name: "caller nonzero range", body: hls, partial: true, customRange: "bytes=20-49", status: http.StatusPartialContent, wantRanges: []string{"bytes=20-49"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := testmedia.GzipPayload(t, []byte(tc.body), tc.extra, "")
			origin, ranges := testmedia.GzipProbeOrigin(t, payload, tc.partial)
			headers := map[string]string{"Accept-Encoding": "gzip"}
			if tc.customRange != "" {
				headers["Range"] = tc.customRange
			}
			meta, err := HTTPProbe(t.Context(), origin.Client(), origin.URL, "", headers)
			if meta.StatusCode != tc.status || meta.ContentType != "application/octet-stream" ||
				(tc.playable && err != nil) || (!tc.playable && !errors.Is(err, errUnsupportedContent)) {
				t.Fatalf("HTTPProbe = %+v, %v, want HTTP %d playable=%t", meta, err, tc.status, tc.playable)
			}
			if got := ranges(); !slices.Equal(got, tc.wantRanges) {
				t.Fatalf("Range requests = %q, want %q", got, tc.wantRanges)
			}
		})
	}
}
