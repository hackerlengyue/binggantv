package netx

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"testing"
)

// m1iGzip returns body compressed as a single gzip member.
func m1iGzip(t *testing.T, body string) []byte {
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

// TestInspectHLSPrefixBudgetExhaustionIsNotHLS is the regression for a
// whitespace prelude that fills the whole sample budget: the inspector used to
// report PartialGzipHLS without ever seeing "#EXTM3U", so an unverified prefix
// was treated as a manifest candidate. Only a complete signature may be
// reported as HLS.
func TestInspectHLSPrefixBudgetExhaustionIsNotHLS(t *testing.T) {
	whitespace := strings.Repeat(" ", maxGzipHLSPlaylistBytes)
	for _, body := range []string{
		whitespace + "   ",
		whitespace + "\n#EXTM3U\n#EXTINF:4,\nsegment.ts\n",
	} {
		if got := inspectHLSPrefix(strings.NewReader(body)); got != PartialGzipNotHLS {
			t.Fatalf("inspectHLSPrefix(%d-byte whitespace prelude) = %v, want NotHLS", len(body), got)
		}
	}
}

// TestInspectPartialGzipHLSBudgetExhaustionIsNotHLS pins the same contract on
// the compressed-range entry point: a gzip prelude of pure whitespace that
// decompresses past the playlist budget must not select the playlist path.
func TestInspectPartialGzipHLSBudgetExhaustionIsNotHLS(t *testing.T) {
	wire := m1iGzip(t, strings.Repeat(" ", maxGzipHLSPlaylistBytes+1))
	resp := &http.Response{
		StatusCode: http.StatusPartialContent,
		Header: http.Header{
			"Content-Type":     {"video/mp2t"},
			"Content-Encoding": {"gzip"},
			"Content-Range":    {"bytes 0-99/1000"},
		},
		Body: io.NopCloser(bytes.NewReader(wire)),
	}
	if got := InspectPartialGzipHLS(resp); got != PartialGzipNotHLS {
		t.Fatalf("InspectPartialGzipHLS(over-budget whitespace prelude) = %v, want NotHLS", got)
	}
}

// TestFetchFullGzipHLSRejectsBudgetExhaustedPrelude pins the consequence at the
// retry helper: a body whose playlist budget is consumed by whitespace without a
// complete signature must be closed and dropped instead of being returned as a
// verified manifest.
func TestFetchFullGzipHLSRejectsBudgetExhaustedPrelude(t *testing.T) {
	body := strings.Repeat(" ", maxGzipHLSPlaylistBytes+1)
	closed := false
	resp := FetchFullGzipHLSOrBodyless(func() (*http.Response, error) {
		return netxResponse(http.StatusOK, strings.NewReader(body), &closed), nil
	})
	if resp != nil {
		_ = resp.Body.Close()
		t.Fatal("whitespace-only over-budget body was returned as a verified manifest")
	}
	if !closed {
		t.Fatal("rejected over-budget body was not closed")
	}
}

// TestFetchFullGzipHLSStillAcceptsSignatureAtSampleBudget guards the fix from
// over-correcting: a complete "#EXTM3U" signature ending exactly at the sample
// budget is a verified header line and must still be accepted.
func TestFetchFullGzipHLSStillAcceptsSignatureAtSampleBudget(t *testing.T) {
	body := strings.Repeat(" ", maxGzipHLSPlaylistBytes-len("#EXTM3U")) + "#EXTM3U"
	if len(body) != maxGzipHLSPlaylistBytes {
		t.Fatalf("fixture length = %d, want exactly the sample budget", len(body))
	}
	resp := FetchFullGzipHLSOrBodyless(func() (*http.Response, error) {
		return netxResponse(http.StatusOK, strings.NewReader(body), new(bool)), nil
	})
	if resp == nil {
		t.Fatal("complete signature at the sample budget was rejected as non-HLS")
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if string(got) != body {
		t.Fatalf("replayed body = %d bytes, want the original %d bytes", len(got), len(body))
	}
}
