package scan

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestReview5ProbeUnfinishedLineLinear(t *testing.T) {
	const limit = 100 * time.Millisecond
	body := "#EXTM3U\n" + strings.Repeat(" ", 32<<10)
	start := time.Now()
	err := checkHTTPMedia(iotest.OneByteReader(strings.NewReader(body)), "application/vnd.apple.mpegurl")
	if !errors.Is(err, errUnsupportedContent) {
		t.Fatalf("blank playlist = %v, want unsupported content", err)
	}
	elapsed := time.Since(start)
	t.Logf("32 KiB unfinished line in one-byte reads took %s", elapsed)
	if elapsed > limit {
		t.Fatalf("32 KiB unfinished line in one-byte reads took %s, want at most %s", elapsed, limit)
	}
}

func review5BoundaryPlaylist() string {
	const header, directive = "#EXTM3U\n", "#EXT-X-ENDLIST"
	return header + strings.Repeat(" ", maxHTTPProbeBytes-len(header)-len(directive)) + directive
}

func TestReview5ProbeBoundaryTransportError(t *testing.T) {
	reset := errors.New("transport reset")
	for _, extra := range []string{"", "x"} {
		reader := io.Reader(&probeErrorReader{data: []byte(review5BoundaryPlaylist() + extra), err: reset})
		if extra != "" {
			reader = iotest.DataErrReader(reader)
		}
		err := checkHTTPMediaWithRange(reader, "application/vnd.apple.mpegurl", httpMediaSampleRange{
			bounded: true,
			length:  maxHTTPProbeBytes,
			atEnd:   true,
		})
		if !errors.Is(err, reset) {
			t.Errorf("extra %q: boundary probe = %v, want transport reset", extra, err)
		}
	}
}

func TestReview5ProbeUnrangedBoundaryEOF(t *testing.T) {
	body := review5BoundaryPlaylist()
	for _, tc := range []struct {
		name   string
		reader io.Reader
		length int64
		want   error
	}{
		{"separate EOF", strings.NewReader(body), int64(len(body)), nil},
		{"unknown length", strings.NewReader(body), -1, nil},
		{"EOF with data", iotest.DataErrReader(strings.NewReader(body)), int64(len(body)), nil},
		{"continues", strings.NewReader(body + "x"), -1, errUnsupportedContent},
		{"known longer", &probeErrorReader{data: []byte(body), err: errors.New("must not read")}, int64(len(body)) + 1, errUnsupportedContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: http.StatusOK, ContentLength: tc.length}
			err := checkHTTPMediaWithRange(tc.reader, "application/vnd.apple.mpegurl", probeMediaRange(resp))
			if !errors.Is(err, tc.want) {
				t.Fatalf("boundary probe = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestHTTPProbeSampleBoundaryConsumesAtMostOneExtraByte(t *testing.T) {
	const extra = "more"
	for _, contentType := range []string{"application/vnd.apple.mpegurl", "text/plain"} {
		t.Run(contentType, func(t *testing.T) {
			body := review5BoundaryPlaylist()
			wantRemaining := len(extra) - 1
			if contentType == "text/plain" {
				body = strings.Repeat("-", maxHTTPProbeBytes)
				wantRemaining = len(extra)
			}
			reader := strings.NewReader(body + extra)
			client := &http.Client{Transport: secProbeTransport(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Content-Type": {contentType}},
					Body:          io.NopCloser(reader),
					ContentLength: -1,
					Request:       req,
				}, nil
			})}
			_, err := HTTPProbe(t.Context(), client, "http://127.0.0.1/live", "", nil)
			if !errors.Is(err, errUnsupportedContent) || reader.Len() != wantRemaining {
				t.Fatalf("probe = %v, %d bytes unread, want unsupported content and %d bytes unread",
					err, reader.Len(), wantRemaining)
			}
		})
	}
}
