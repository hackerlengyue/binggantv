package netx

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"testing"
)

// m1jGzip returns body compressed as a single gzip member.
func m1jGzip(t *testing.T, body string) []byte {
	t.Helper()
	var wire bytes.Buffer
	zw := gzip.NewWriter(&wire)
	if _, err := zw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return wire.Bytes()
}

// m1jRecordingBody records Close so the tests can assert a rejected retry
// closed the response body.
type m1jRecordingBody struct {
	io.Reader
	closed *bool
}

func (b *m1jRecordingBody) Close() error {
	*b.closed = true
	return nil
}

// m1jResponse builds the plaintext 200 response the retry helper scans.
func m1jResponse(body io.Reader, closed *bool) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       &m1jRecordingBody{Reader: body, closed: closed},
	}
}

// m1jEofOnFinalReadReader returns io.EOF together with the final bytes of its
// payload, so a consumer never needs a separate zero-byte read to observe EOF.
type m1jEofOnFinalReadReader struct {
	data []byte
	off  int
}

func (r *m1jEofOnFinalReadReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	if r.off >= len(r.data) {
		return n, io.EOF
	}
	return n, nil
}

// m1jShortFirstReadReader returns one byte fewer than requested on its first
// read and fills every later read, shifting every later chunk boundary off the
// payload's 4096-byte grid.
type m1jShortFirstReadReader struct {
	r    io.Reader
	once bool
}

func (r *m1jShortFirstReadReader) Read(p []byte) (int, error) {
	if !r.once && len(p) > 1 {
		r.once = true
		return r.r.Read(p[:len(p)-1])
	}
	return r.r.Read(p)
}

// TestFetchFullGzipHLSBudgetProbeRequiresConfirmedEOF is the regression for a
// signature line ending exactly at the playlist budget: the inspector treated
// the budget as EOF, so "#EXTM3U" followed by hidden bytes (for example "junk"
// starting one byte past the budget) was accepted as a verified manifest.
// Only an EOF confirmed one byte past the budget may accept the signature; a
// body that continues past the budget must be closed and dropped.
func TestFetchFullGzipHLSBudgetProbeRequiresConfirmedEOF(t *testing.T) {
	prelude := strings.Repeat(" ", maxGzipHLSPlaylistBytes-len(hlsSignature))
	signatureAtBudget := prelude + hlsSignature
	if len(signatureAtBudget) != maxGzipHLSPlaylistBytes {
		t.Fatalf("fixture length = %d, want exactly the playlist budget", len(signatureAtBudget))
	}
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"junk past the budget", signatureAtBudget + "junk\n", false},
		{"terminator past the budget", signatureAtBudget + "\n", false},
		{"signature at the budget with EOF on the next read", signatureAtBudget, true},
		{
			// The line terminator itself falls inside the budget, so the
			// signature is verified and the bytes that follow it must still be
			// replayed.
			"terminated signature ending at the budget",
			strings.Repeat(" ", maxGzipHLSPlaylistBytes-len(hlsSignature)-1) + hlsSignature + "\nsegment.ts\n",
			true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			closed := false
			resp := FetchFullGzipHLSOrBodyless(func() (*http.Response, error) {
				return m1jResponse(strings.NewReader(tc.body), &closed), nil
			})
			if !tc.want {
				if resp != nil {
					_ = resp.Body.Close()
					t.Fatal("unconfirmed signature at the budget was accepted as a manifest")
				}
				if !closed {
					t.Fatal("rejected body was not closed")
				}
				return
			}
			if resp == nil {
				t.Fatal("signature ending at the budget with a confirmed EOF was rejected")
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if string(got) != tc.body {
				t.Fatalf("replayed body = %d bytes, want the original %d bytes", len(got), len(tc.body))
			}
		})
	}
	t.Run("signature at the budget with EOF on the final read", func(t *testing.T) {
		closed := false
		resp := FetchFullGzipHLSOrBodyless(func() (*http.Response, error) {
			return m1jResponse(&m1jEofOnFinalReadReader{data: []byte(signatureAtBudget)}, &closed), nil
		})
		if resp == nil {
			t.Fatal("signature ending at the budget with EOF on the final read was rejected")
		}
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if string(got) != signatureAtBudget {
			t.Fatalf("replayed body = %d bytes, want the original %d bytes", len(got), len(signatureAtBudget))
		}
	})
	// The retry helper normally receives the body after a negotiated gzip layer
	// is decoded, so the same fixtures are exercised through DecodeGzipResponse.
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"gzip junk past the budget", signatureAtBudget + "junk\n", false},
		{"gzip signature at the budget", signatureAtBudget, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			closed := false
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Encoding": {"gzip"}},
				Body:       &m1jRecordingBody{Reader: bytes.NewReader(m1jGzip(t, tc.body)), closed: &closed},
			}
			if err := DecodeGzipResponse(resp); err != nil {
				t.Fatalf("DecodeGzipResponse: %v", err)
			}
			got := FetchFullGzipHLSOrBodyless(func() (*http.Response, error) { return resp, nil })
			if !tc.want {
				if got != nil {
					_ = got.Body.Close()
					t.Fatal("gzip body continuing past the budget was accepted as a manifest")
				}
				if !closed {
					t.Fatal("rejected gzip body was not closed")
				}
				return
			}
			if got == nil {
				t.Fatal("gzip signature ending at the budget was rejected")
			}
			replay, err := io.ReadAll(got.Body)
			if err != nil {
				t.Fatal(err)
			}
			_ = got.Body.Close()
			if string(replay) != tc.body {
				t.Fatalf("replayed body = %d bytes, want the original %d bytes", len(replay), len(tc.body))
			}
		})
	}
}

// TestInspectHLSPrefixBudgetClampIsChunkAlignmentIndependent is the regression
// for a read crossing the playlist budget: the inspector handed the full
// scratch buffer to Read, so a short first read shifted every later chunk
// boundary and let the scanner examine "#EXTM3U" past the 8 MiB cap and report
// an HLS manifest. The same body must classify as NotHLS whatever the chunking.
func TestInspectHLSPrefixBudgetClampIsChunkAlignmentIndependent(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "signature past the budget",
			body: strings.Repeat(" ", maxGzipHLSPlaylistBytes) + hlsSignature,
		},
		{
			name: "signature straddling the budget",
			body: strings.Repeat(" ", maxGzipHLSPlaylistBytes-3) + hlsSignature,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, alignment := range []struct {
				name   string
				reader func() io.Reader
			}{
				{"aligned reads", func() io.Reader { return strings.NewReader(tc.body) }},
				{"short first read", func() io.Reader {
					return &m1jShortFirstReadReader{r: strings.NewReader(tc.body)}
				}},
			} {
				if got := inspectHLSPrefix(alignment.reader()); got != PartialGzipNotHLS {
					t.Fatalf("inspectHLSPrefix with %s = %v, want NotHLS", alignment.name, got)
				}
			}
		})
	}
}

// TestInspectHLSPrefixExactBudgetWhitespaceEOFDelivery is the regression for
// the budget exit disagreeing with the EOF exit: a whitespace prelude filling
// exactly the playlist budget returned Truncated when the final data read
// delivered io.EOF, but NotHLS when the EOF arrived on the probe read. Both
// deliveries must classify the same body identically.
func TestInspectHLSPrefixExactBudgetWhitespaceEOFDelivery(t *testing.T) {
	body := strings.Repeat(" ", maxGzipHLSPlaylistBytes)
	onFinalRead := inspectHLSPrefix(&m1jEofOnFinalReadReader{data: []byte(body)})
	onNextRead := inspectHLSPrefix(strings.NewReader(body))
	if onFinalRead != onNextRead {
		t.Fatalf("EOF with the final chunk = %v, EOF on the next read = %v; want identical", onFinalRead, onNextRead)
	}
	if onFinalRead != PartialGzipTruncated {
		t.Fatalf("exact-budget whitespace prelude = %v, want Truncated", onFinalRead)
	}
}

// TestInspectPartialGzipHLSExactBudgetWhitespaceAtEOF pins the same contract on
// the compressed-range entry point: a member decompressing to exactly the
// playlist budget of whitespace ends inside an undecided prelude, so it is
// reported as a truncated sample rather than as an over-budget non-playlist.
func TestInspectPartialGzipHLSExactBudgetWhitespaceAtEOF(t *testing.T) {
	wire := m1jGzip(t, strings.Repeat(" ", maxGzipHLSPlaylistBytes))
	resp := &http.Response{
		StatusCode: http.StatusPartialContent,
		Header: http.Header{
			"Content-Type":     {"video/mp2t"},
			"Content-Encoding": {"gzip"},
			"Content-Range":    {"bytes 0-99/1000"},
		},
		Body: io.NopCloser(bytes.NewReader(wire)),
	}
	if got := InspectPartialGzipHLS(resp); got != PartialGzipTruncated {
		t.Fatalf("InspectPartialGzipHLS(exact-budget whitespace prelude) = %v, want Truncated", got)
	}
}

// TestFetchFullGzipHLSExactBudgetWhitespaceEOFDelivery pins the full-response
// counterpart: a whitespace-only body of exactly the playlist budget ends
// inside an undecided prelude, so the retry helper drops it whichever read
// delivers the EOF.
func TestFetchFullGzipHLSExactBudgetWhitespaceEOFDelivery(t *testing.T) {
	body := strings.Repeat(" ", maxGzipHLSPlaylistBytes)
	for _, tc := range []struct {
		name string
		make func() io.Reader
	}{
		{"EOF with the final chunk", func() io.Reader { return &m1jEofOnFinalReadReader{data: []byte(body)} }},
		{"EOF on the next read", func() io.Reader { return strings.NewReader(body) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			closed := false
			resp := FetchFullGzipHLSOrBodyless(func() (*http.Response, error) {
				return m1jResponse(tc.make(), &closed), nil
			})
			if resp != nil {
				_ = resp.Body.Close()
				t.Fatal("whitespace-only exact-budget body was returned as a manifest")
			}
			if !closed {
				t.Fatal("rejected body was not closed")
			}
		})
	}
}

// m1jTruncatedReader returns all bytes of data and then returns io.ErrUnexpectedEOF
// instead of io.EOF, simulating a cut-short HTTP body or a truncated gzip stream.
type m1jTruncatedReader struct {
	data []byte
	pos  int
}

func (r *m1jTruncatedReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.ErrUnexpectedEOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

// Codex Re-Review #10 Finding 1: io.ErrUnexpectedEOF (cut-short HTTP body or
// gzip body missing its trailer, both before and at the 8 MiB budget) must NOT
// confirm an unterminated "#EXTM3U" as PartialGzipHLS.
func TestWave4LaneM1JUnexpectedEOFRejectsUnterminatedSignature(t *testing.T) {
	t.Run("short body cut off before newline", func(t *testing.T) {
		closed := false
		resp := FetchFullGzipHLSOrBodyless(func() (*http.Response, error) {
			return m1jResponse(&m1jTruncatedReader{data: []byte("#EXTM3U")}, &closed), nil
		})
		if resp != nil {
			_ = resp.Body.Close()
			t.Fatal("FetchFullGzipHLSOrBodyless accepted unterminated #EXTM3U ended by ErrUnexpectedEOF")
		}
		if !closed {
			t.Fatal("rejected response body was not closed")
		}
	})

	t.Run("exact 8 MiB body probe hits ErrUnexpectedEOF", func(t *testing.T) {
		closed := false
		payload := append(bytes.Repeat([]byte(" "), maxGzipHLSPlaylistBytes-len("#EXTM3U")), []byte("#EXTM3U")...)
		resp := FetchFullGzipHLSOrBodyless(func() (*http.Response, error) {
			return m1jResponse(&m1jTruncatedReader{data: payload}, &closed), nil
		})
		if resp != nil {
			_ = resp.Body.Close()
			t.Fatal("FetchFullGzipHLSOrBodyless accepted exact-budget #EXTM3U ended by ErrUnexpectedEOF")
		}
		if !closed {
			t.Fatal("rejected response body was not closed")
		}
	})

	t.Run("gzip stream missing trailer", func(t *testing.T) {
		full := m1jGzip(t, "#EXTM3U")
		truncated := full[:len(full)-4] // drop ISIZE trailer bytes
		closed := false
		resp := FetchFullGzipHLSOrBodyless(func() (*http.Response, error) {
			r := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Encoding": []string{"gzip"}},
				Body:       &m1jRecordingBody{Reader: bytes.NewReader(truncated), closed: &closed},
			}
			if err := DecodeGzipResponse(r); err != nil {
				return nil, err
			}
			return r, nil
		})
		if resp != nil {
			_ = resp.Body.Close()
			t.Fatal("FetchFullGzipHLSOrBodyless accepted gzip stream missing trailer")
		}
		if !closed {
			t.Fatal("rejected gzip response body was not closed")
		}
	})
}

// Codex Re-Review #10 Finding 2: when a 128 KiB compressed gzip member ends
// cleanly right at the sample boundary with an unterminated "#EXTM3U" while a
// second member ("junk\n") follows outside the 128 KiB sample, InspectPartialGzipHLS
// must return PartialGzipTruncated rather than falsely accepting PartialGzipHLS.
func TestWave4LaneM1JInspectPartialGzipMemberBoundaryAtSampleCap(t *testing.T) {
	const sampleCap = 128 << 10
	// Build member 1 with gzip Extra header padding so member 1 is EXACTLY 128 KiB
	// compressed and decompresses to unterminated "#EXTM3U".
	var member1 bytes.Buffer
	zw1 := gzip.NewWriter(&member1)
	if _, err := zw1.Write([]byte("#EXTM3U")); err != nil {
		t.Fatal(err)
	}
	if err := zw1.Close(); err != nil {
		t.Fatal(err)
	}
	// Pad member 1 using FCOMMENT/Extra bytes: simpler, use two-step Extra padding
	// or a single gzip member with Extra header sized to hit sampleCap exactly.
	baseLen := member1.Len()
	// Add gzip Extra field (adds 2-byte XLEN + extra bytes, max 65535 per member;
	// concatenate two small empty members + final "#EXTM3U" member to hit 128 KiB exactly).
	var stream bytes.Buffer
	writeExtraMember := func(extraLen int, payload string) {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		zw.Extra = bytes.Repeat([]byte{'x'}, extraLen)
		if _, err := zw.Write([]byte(payload)); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		stream.Write(buf.Bytes())
	}
	// Each empty member with Extra(60000) is ~60022 bytes; two of them take ~120044 bytes,
	// leaving < 12 KiB for the third member carrying "#EXTM3U".
	writeExtraMember(60000, "")
	writeExtraMember(60000, "")
	// Exact remaining bytes needed so the 3rd member ends at exactly sampleCap:
	// Overhead of Extra field is 2 bytes (XLEN) on top of baseLen.
	rem := sampleCap - stream.Len() - baseLen - 2
	if rem < 0 || rem > 65535 {
		t.Fatalf("unexpected remaining extra bytes %d", rem)
	}
	writeExtraMember(rem, "#EXTM3U")
	if stream.Len() != sampleCap {
		t.Fatalf("member 1..3 len = %d, want exact sampleCap %d", stream.Len(), sampleCap)
	}
	// Append member 4 OUTSIDE the 128 KiB sample containing "junk\n".
	stream.Write(m1jGzip(t, "junk\n"))

	resp := &http.Response{
		StatusCode: http.StatusPartialContent,
		Header: http.Header{
			"Content-Encoding": []string{"gzip"},
			"Content-Range":    []string{"bytes 0-200000/200001"},
		},
		Body: io.NopCloser(bytes.NewReader(stream.Bytes())),
	}
	if got := InspectPartialGzipHLS(resp); got != PartialGzipTruncated {
		t.Fatalf("InspectPartialGzipHLS at 128 KiB member boundary = %v, want PartialGzipTruncated", got)
	}
}

// Codex Re-Review #11 Finding 1: a sub-128 KiB 206 range ending at a clean gzip
// member boundary with unterminated "#EXTM3U" while Content-Range shows more
// representation bytes remain (or unknown "*") must return PartialGzipTruncated
// because a subsequent gzip member can continue the same header line.
func TestWave4LaneM1JInspectPartialGzipSubCapMemberBoundaryWithMoreRangeBytes(t *testing.T) {
	member := m1jGzip(t, "#EXTM3U")
	lastByte := len(member) - 1

	for _, tc := range []struct {
		name         string
		contentRange string
		want         PartialGzipHLSState
	}{
		{
			name:         "more representation bytes remain",
			contentRange: "bytes 0-" + m1jUint(lastByte) + "/" + m1jUint(len(member)+20),
			want:         PartialGzipTruncated,
		},
		{
			name:         "unknown total length",
			contentRange: "bytes 0-" + m1jUint(lastByte) + "/*",
			want:         PartialGzipTruncated,
		},
		{
			name:         "declared full range exceeds observed compressed bytes",
			contentRange: "bytes 0-" + m1jUint(len(member)+99) + "/" + m1jUint(len(member)+100),
			want:         PartialGzipTruncated,
		},
		{
			name:         "full representation covered by 206",
			contentRange: "bytes 0-" + m1jUint(lastByte) + "/" + m1jUint(len(member)),
			want:         PartialGzipHLS,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: http.StatusPartialContent,
				Header: http.Header{
					"Content-Encoding": []string{"gzip"},
					"Content-Range":    []string{tc.contentRange},
				},
				Body: io.NopCloser(bytes.NewReader(member)),
			}
			if got := InspectPartialGzipHLS(resp); got != tc.want {
				t.Fatalf("InspectPartialGzipHLS(%s) = %v, want %v", tc.contentRange, got, tc.want)
			}
		})
	}
}

func m1jUint(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}
