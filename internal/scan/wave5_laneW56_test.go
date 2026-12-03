package scan

import (
	"errors"
	"io"
	"strings"
	"testing"
)

// TestWave5HTTPProbeM3UHeaderChunkBoundary covers HTTP classification that
// changed with the response chunk boundaries: a playlist whose "#EXTM3U" header
// was followed by trailing whitespace in the first read fell through to the
// Content-Type because the signature check only allowed a partial "#EXTM3U"
// token. Read whole, the same body is rejected (or accepted for HLS).
func TestWave5HTTPProbeM3UHeaderChunkBoundary(t *testing.T) {
	const (
		channelList = "\n#EXTINF:-1,Ch\nhttp://example.test/live.ts\n"
		hlsList     = "\n#EXT-X-TARGETDURATION:4\n#EXTINF:1,\nsegment.ts\n"
	)
	tests := []struct {
		name        string
		first       string
		rest        string
		contentType string
		wantReject  bool
	}{
		{"channel list split after header space", "#EXTM3U ", channelList, "video/mp2t", true},
		{"channel list split after header tab", "#EXTM3U\t", channelList, "video/mp2t", true},
		{"channel list split inside signature", "#EXTM3", "U " + channelList, "video/mp2t", true},
		{"channel list in one read", "#EXTM3U " + channelList, "", "video/mp2t", true},
		{"hls playlist split after header space", "#EXTM3U ", hlsList, "video/mp2t", false},
		{"hls playlist split inside signature", "#EXTM3", "U " + hlsList, "video/mp2t", false},
		{"junk after signature falls back to mime", "#EXTM3Ux", channelList, "video/mp2t", false},
		{"media bytes start immediately", "\x47\x40\x11\x10", strings.Repeat("\x00", 400), "video/mp2t", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader
			if tc.rest == "" {
				body = strings.NewReader(tc.first)
			} else {
				// io.MultiReader returns each reader's content in its own Read call,
				// so the first chunk boundary is exactly len(tc.first).
				body = io.MultiReader(strings.NewReader(tc.first), strings.NewReader(tc.rest))
			}
			err := checkHTTPMedia(body, tc.contentType)
			if got := errors.Is(err, errUnsupportedContent); got != tc.wantReject {
				t.Fatalf("checkHTTPMedia(%q + %q) = %v, want rejected=%v", tc.first, tc.rest, err, tc.wantReject)
			}
		})
	}
}

// eofReader returns all of data together with io.EOF in one Read, which is how
// a fully buffered body legitimately reports a real end of stream.
type eofReader struct{ data []byte }

func (r *eofReader) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, io.EOF
	}
	return n, nil
}

// TestWave5HTTPProbeSplitLeadingUnicodeWhitespace covers a leading multi-byte
// UTF-8 rune cut by the read boundary: decoding "\xC2" alone as U+FFFD must not
// let the Content-Type fallback accept a channel list served as video/mp2t.
func TestWave5HTTPProbeSplitLeadingUnicodeWhitespace(t *testing.T) {
	const channelList = "#EXTM3U\n#EXTINF:-1,Ch\nhttp://example.test/live.ts\n"
	tests := []struct {
		name        string
		first       string
		rest        string
		contentType string
		wantReject  bool
	}{
		{"NBSP split before channel list", "\xc2", "\xa0" + channelList, "video/mp2t", true},
		{"BOM split before channel list", "\xef", "\xbb\xbf" + channelList, "video/mp2t", true},
		{"NBSP split before MPEG-TS", "\xc2", "\xa0\x47\x40\x11\x10" + strings.Repeat("\x00", 400), "video/mp2t", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := io.MultiReader(strings.NewReader(tc.first), strings.NewReader(tc.rest))
			err := checkHTTPMedia(body, tc.contentType)
			if got := errors.Is(err, errUnsupportedContent); got != tc.wantReject {
				t.Fatalf("checkHTTPMedia(%q + %q) = %v, want rejected=%v", tc.first, tc.rest, err, tc.wantReject)
			}
		})
	}
}

// TestWave5HTTPProbeSampleCutoffIsNotEOF covers a pending header line and a
// pending #EXT-X-ENDLIST cut off right at the 64 KiB sample boundary: neither
// may be classified as complete until a terminator or a real EOF confirms it.
func TestWave5HTTPProbeSampleCutoffIsNotEOF(t *testing.T) {
	// The entire 64 KiB sample holds "#EXTM3U" plus padding with no terminator
	// and additional bytes beyond the cutoff.
	headerBody := "#EXTM3U" + strings.Repeat(" ", maxHTTPProbeBytes-len("#EXTM3U"))
	if len(headerBody) != maxHTTPProbeBytes {
		t.Fatalf("header body is %d bytes, want %d", len(headerBody), maxHTTPProbeBytes)
	}
	if err := checkHTTPMedia(strings.NewReader(headerBody+"more"), "video/mp2t"); !errors.Is(err, errUnsupportedContent) {
		t.Fatalf("sample-cutoff header classified as %v, want rejection", err)
	}

	const endList = "#EXT-X-ENDLIST"
	filler := "#EXTM3U\n" + strings.Repeat("x\n", 4)
	padding := maxHTTPProbeBytes - len(filler) - 1 - len(endList)
	body := filler + strings.Repeat("y", padding) + "\n" + endList
	if len(body) != maxHTTPProbeBytes {
		t.Fatalf("directive body is %d bytes, want %d", len(body), maxHTTPProbeBytes)
	}
	if err := checkHTTPMedia(strings.NewReader(body+"-continued"), "video/mp2t"); !errors.Is(err, errUnsupportedContent) {
		t.Fatalf("sample-cutoff directive classified as %v, want rejection", err)
	}

	// The same bytes really ending at EOF confirm the pending directive.
	if err := checkHTTPMedia(&eofReader{data: []byte(body)}, "video/mp2t"); err != nil {
		t.Fatalf("directive at real EOF = %v, want accepted", err)
	}
}
