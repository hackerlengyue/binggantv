package scan

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// TestWave62ProbeHeaderScanLinearOnOneByteReads covers Review #4 finding 5: a
// 64 KiB attribute-bearing header delivered in 1-byte reads must advance the
// streaming scanners over new bytes only, not rescan the accumulated prefix on
// every read.
func TestWave62ProbeHeaderScanLinearOnOneByteReads(t *testing.T) {
	header := "#EXTM3U url-tvg=\"" + strings.Repeat("a", 60<<10)
	body := header + "\"\n#EXTINF:-1,Ch\nhttp://example.test/live.ts\n"
	start := time.Now()
	err := checkHTTPMedia(iotest.OneByteReader(strings.NewReader(body)), "video/mp2t")
	elapsed := time.Since(start)
	if !errors.Is(err, errUnsupportedContent) {
		t.Fatalf("one-byte channel list = %v, want unsupported content", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("1-byte 64 KiB header took %v, want linear-time completion", elapsed)
	}
}

// TestWave62ProbePendingHeaderAtRangeCutoff covers Review #4 finding 6: a
// mid-representation 206 ending in an incomplete "#EXTM3U " must not fall
// through to the video/mp2t MIME fallback just because the transport stopped.
func TestWave62ProbePendingHeaderAtRangeCutoff(t *testing.T) {
	err := checkHTTPMediaWithRange(strings.NewReader("#EXTM3U "), "video/mp2t",
		httpMediaSampleRange{bounded: true, length: 8, atEnd: false})
	if !errors.Is(err, errUnsupportedContent) {
		t.Fatalf("mid-representation pending header = %v, want unsupported content", err)
	}

	// The same bytes over a real mid-representation 206 response.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Content-Range", "bytes 0-7/100")
		w.Header().Set("Content-Length", "8")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "#EXTM3U ")
	}))
	t.Cleanup(srv.Close)
	if _, err := httpProbeWithClient(t.Context(), srv.Client(), srv.URL, "", nil); !errors.Is(err, errUnsupportedContent) {
		t.Fatalf("mid-representation 206 pending header = %v, want unsupported content", err)
	}
}

// TestWave62ProbeHTMLAfterWhitespacePreamble covers Review #4 finding 6: HTML
// preceded by a whitespace/BOM prelude longer than the 4 KiB HTML sample must
// still be sniffed from the normalized prefix instead of the raw first bytes.
func TestWave62ProbeHTMLAfterWhitespacePreamble(t *testing.T) {
	for _, preamble := range []string{
		strings.Repeat(" ", 5000),
		strings.Repeat(" ", 3000),
		strings.Repeat("\t", 5000) + "\xef\xbb\xbf",
	} {
		body := preamble + "<html><head><title>err</title></head><body>not media</body></html>"
		if err := checkHTTPMedia(strings.NewReader(body), "video/mp2t"); !errors.Is(err, errUnsupportedContent) {
			t.Fatalf("HTML after a %d-byte preamble = %v, want unsupported content", len(preamble), err)
		}
	}
}

// probeErrorReader returns all of data with a nil error, then err.
type probeErrorReader struct {
	data []byte
	err  error
}

func (r *probeErrorReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

// TestWave62ProbeCompleteDirectiveWinsOverProbeError covers Review #4 finding
// 7: the optional 1-byte EOF probe must not run (and its error must not
// override the result) when the already-read 64 KiB buffer holds a complete,
// newline-terminated HLS directive.
func TestWave62ProbeCompleteDirectiveWinsOverProbeError(t *testing.T) {
	const directive = "#EXTM3U\n#EXT-X-ENDLIST\n"
	body := directive + strings.Repeat("x", maxHTTPProbeBytes-len(directive))
	if len(body) != maxHTTPProbeBytes {
		t.Fatalf("body is %d bytes, want %d", len(body), maxHTTPProbeBytes)
	}
	reader := &probeErrorReader{data: []byte(body), err: errors.New("transport reset")}
	err := checkHTTPMediaWithRange(reader, "video/mp2t", httpMediaSampleRange{
		bounded: true,
		length:  maxHTTPProbeBytes,
		atEnd:   true,
	})
	if err != nil {
		t.Fatalf("complete directive followed by a probe error = %v, want accepted", err)
	}
}
