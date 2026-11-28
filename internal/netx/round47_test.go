package netx

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"kankan/internal/testmedia"
)

func TestRound47InspectPartialGzipHLS(t *testing.T) {
	flushGzip := func(payload string) []byte {
		t.Helper()
		var wire bytes.Buffer
		writer := gzip.NewWriter(&wire)
		if _, err := io.WriteString(writer, payload); err != nil {
			t.Fatal(err)
		}
		if err := writer.Flush(); err != nil {
			t.Fatal(err)
		}
		partial := slices.Clone(wire.Bytes())
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return partial
	}
	longHeader := testmedia.GzipPayload(t, []byte("#EXTM3U\n"), 300, strings.Repeat("a", 300))
	for _, tc := range []struct {
		name         string
		wire         []byte
		contentRange string
		want         PartialGzipHLSState
	}{
		{"extra field", longHeader[:200], "bytes 0-199/696", PartialGzipTruncated},
		{"comment field", longHeader[:512], "bytes 0-511/696", PartialGzipTruncated},
		{"only magic", []byte{0x1f, 0x8b}, "bytes 0-1/696", PartialGzipTruncated},
		{"split BOM", flushGzip(" \xef\xbb"), "bytes 0-20/696", PartialGzipTruncated},
		{"incomplete signature", flushGzip("\xef\xbb\xbf \r\n#EXT"), "bytes 0-25/696", PartialGzipTruncated},
		{"playlist signature", flushGzip("\xef\xbb\xbf" + strings.Repeat(" ", 24) + "#EXTM3U\n"), "bytes 0-35/696", PartialGzipHLS},
		{"binary with a different prefix", flushGzip("#EXTRA"), "bytes 0-25/696", PartialGzipNotHLS},
		{"invalid magic", []byte("demo-a"), "bytes 0-5/696", PartialGzipNotHLS},
		{"nonzero range", longHeader[:512], "bytes 20-531/696", PartialGzipNotHLS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: http.StatusPartialContent,
				Body:       io.NopCloser(bytes.NewReader(tc.wire)),
				Header:     http.Header{"Content-Encoding": {"GZip"}, "Content-Range": {tc.contentRange}},
			}
			if got := InspectPartialGzipHLS(resp); got != tc.want {
				t.Fatalf("inspection = %v, want %v", got, tc.want)
			}
			defer resp.Body.Close()
			wire, err := io.ReadAll(resp.Body)
			if err != nil || !bytes.Equal(wire, tc.wire) ||
				resp.Header.Get("Content-Encoding") != "GZip" || resp.Header.Get("Content-Range") != tc.contentRange {
				t.Fatalf("response changed after sniff: wire=%x headers=%v error=%v", wire, resp.Header, err)
			}
		})
	}
}
