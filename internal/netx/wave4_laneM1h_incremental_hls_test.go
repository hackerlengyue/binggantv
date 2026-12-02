package netx

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// scanHLSPrefix feeds chunks to a fresh scanner and finalizes it at the end of
// the input.
func scanHLSPrefix(chunks ...[]byte) HLSPrefixState {
	var scanner HLSPrefixScanner
	state := HLSPrefixNeedMore
	for _, chunk := range chunks {
		if state = scanner.Feed(chunk); state != HLSPrefixNeedMore {
			return state
		}
	}
	return scanner.Finish()
}

// TestHLSPrefixScannerBoundaryIndependence is the regression for classification
// that depended on read boundaries: a multi-byte UTF-8 whitespace rune split
// across two chunks used to decode as RuneError and be mistaken for a decisive
// non-playlist byte. Every body must classify identically however it is
// fragmented, including one byte per chunk.
func TestHLSPrefixScannerBoundaryIndependence(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want HLSPrefixState
	}{
		{"multibyte prelude playlist", "　 \xEF\xBB\xBF#EXTM3U\nhttp://127.0.0.1/secret.ts\n", HLSPrefixPlaylist},
		{"multibyte prelude public playlist", "　 \xEF\xBB\xBF#EXTM3U\nsegment.ts\n", HLSPrefixPlaylist},
		{"signature then lf", "#EXTM3U\nsegment.ts\n", HLSPrefixPlaylist},
		{"signature at eof", "#EXTM3U", HLSPrefixPlaylist},
		{"signature ows at eof", "#EXTM3U \t ", HLSPrefixPlaylist},
		{"signature crlf", "#EXTM3U\r\n", HLSPrefixPlaylist},
		{"junk token", "#EXTM3Ujunk\n", HLSPrefixMalformed},
		{"junk after ows", "#EXTM3U junk\n", HLSPrefixMalformed},
		{"non-ascii junk after signature", "#EXTM3U x", HLSPrefixMalformed},
		{"partial token", "#EXTM3", HLSPrefixIncompleteSignature},
		{"only hash", "#", HLSPrefixIncompleteSignature},
		{"prelude only", "　 \xEF\xBB\xBF", HLSPrefixIncompletePrelude},
		{"partial whitespace rune at eof", "\xE3\x80", HLSPrefixIncompletePrelude},
		{"partial bom at eof", "\xEF\xBB", HLSPrefixIncompletePrelude},
		{"binary media", "\x00\x01binary", HLSPrefixNotPlaylist},
		{"html", "<html>", HLSPrefixNotPlaylist},
		{"emoji before signature", "\U0001F600#EXTM3U\n", HLSPrefixNotPlaylist},
		{"invalid utf8 lead", "\xFF#EXTM3U\n", HLSPrefixNotPlaylist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := scanHLSPrefix([]byte(tc.body)); got != tc.want {
				t.Fatalf("single chunk = %v, want %v", got, tc.want)
			}
			for split := 1; split < len(tc.body); split++ {
				if got := scanHLSPrefix([]byte(tc.body[:split]), []byte(tc.body[split:])); got != tc.want {
					t.Fatalf("split at %d = %v, want %v", split, got, tc.want)
				}
			}
			chunks := make([][]byte, 0, len(tc.body))
			for i := 0; i < len(tc.body); i++ {
				chunks = append(chunks, []byte(tc.body[i:i+1]))
			}
			if got := scanHLSPrefix(chunks...); got != tc.want {
				t.Fatalf("one byte per chunk = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestHLSPrefixScannerFragmentRuneStraddlesInitialSample pins the exact split
// the proxy's 16-byte initial read produces: 15 ASCII spaces put the first byte
// of a three-byte whitespace rune at the sample boundary. The scanner must wait
// for the rest of the rune instead of treating it as decisive.
func TestHLSPrefixScannerFragmentRuneStraddlesInitialSample(t *testing.T) {
	body := strings.Repeat(" ", 15) + "　 \xEF\xBB\xBF#EXTM3U\nsegment.ts\n"
	if len(body) <= 16 {
		t.Fatal("fixture no longer straddles the sample boundary")
	}
	var scanner HLSPrefixScanner
	if got := scanner.Feed([]byte(body[:16])); got != HLSPrefixNeedMore {
		t.Fatalf("state after the initial 16-byte sample = %v, want NeedMore", got)
	}
	if got := scanner.Feed([]byte(body[16:])); got != HLSPrefixPlaylist {
		t.Fatalf("state after the rest of the body = %v, want Playlist", got)
	}
}

// TestHLSPrefixScannerLinearTimeOnFragmentedPrelude feeds a long whitespace
// prelude in small fragments. The scanner must only examine each byte once, so
// the whole classification stays linear instead of rescanning the accumulated
// buffer per read.
func TestHLSPrefixScannerLinearTimeOnFragmentedPrelude(t *testing.T) {
	const preludeBytes = 1 << 20
	const chunkSize = 64
	body := strings.Repeat(" ", preludeBytes) + "#EXTM3U\n"
	start := time.Now()
	var scanner HLSPrefixScanner
	state := HLSPrefixNeedMore
	for offset := 0; offset < len(body) && state == HLSPrefixNeedMore; offset += chunkSize {
		end := min(offset+chunkSize, len(body))
		state = scanner.Feed([]byte(body[offset:end]))
	}
	if state == HLSPrefixNeedMore {
		state = scanner.Finish()
	}
	elapsed := time.Since(start)
	if state != HLSPrefixPlaylist {
		t.Fatalf("state = %v, want Playlist after the fragmented prelude", state)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("classifying %d fragmented bytes took %v; the scanner is not linear", len(body), elapsed)
	}
}

// TestInspectHLSPrefixSplitMultibyteWhitespace is the regression for the gzip
// HLS inspector misclassifying a compressed playlist whose leading whitespace
// is delivered one byte at a time.
func TestInspectHLSPrefixSplitMultibyteWhitespace(t *testing.T) {
	for _, body := range []string{
		"　 \xEF\xBB\xBF#EXTM3U\n",
		"  　#EXTM3U\r\nsegment.ts\n",
	} {
		if got := inspectHLSPrefix(strings.NewReader(body)); got != PartialGzipHLS {
			t.Fatalf("inspectHLSPrefix(%q) = %v, want HLS", body, got)
		}
		if got := inspectHLSPrefix(iotest.OneByteReader(strings.NewReader(body))); got != PartialGzipHLS {
			t.Fatalf("inspectHLSPrefix(%q, one byte per read) = %v, want HLS", body, got)
		}
	}
	if got := inspectHLSPrefix(iotest.OneByteReader(strings.NewReader("#EXTM3Ujunk\n"))); got != PartialGzipNotHLS {
		t.Fatalf("inspectHLSPrefix(junk token) = %v, want NotHLS", got)
	}
	if got := inspectHLSPrefix(iotest.OneByteReader(strings.NewReader("\x00binary"))); got != PartialGzipNotHLS {
		t.Fatalf("inspectHLSPrefix(binary) = %v, want NotHLS", got)
	}
	if got := inspectHLSPrefix(iotest.OneByteReader(strings.NewReader("#EX"))); got != PartialGzipTruncated {
		t.Fatalf("inspectHLSPrefix(partial signature at EOF) = %v, want Truncated", got)
	}
}

// countingReader records how many bytes a consumer pulled from it.
type countingReader struct {
	reader io.Reader
	read   int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.read += int64(n)
	return n, err
}

// TestFetchFullGzipHLSAcceptsLongPlaylistPrelude is the regression for the
// fixed 512-byte plaintext sample: a manifest whose leading whitespace pushes
// "#EXTM3U" past that sample was dropped as non-HLS even though the plaintext
// proxy path accepts the same prelude. The replayed body must still contain
// every consumed byte.
func TestFetchFullGzipHLSAcceptsLongPlaylistPrelude(t *testing.T) {
	bodies := []struct {
		name   string
		body   string
		reader func(string) io.Reader
	}{
		{
			name:   "long ascii prelude",
			body:   strings.Repeat(" ", 600) + "#EXTM3U\n#EXTINF:4,\nsegment.ts\n",
			reader: func(body string) io.Reader { return strings.NewReader(body) },
		},
		{
			name:   "multibyte prelude one byte per read",
			body:   "　 \xEF\xBB\xBF#EXTM3U\n#EXTINF:4,\nsegment.ts\n",
			reader: func(body string) io.Reader { return iotest.OneByteReader(strings.NewReader(body)) },
		},
	}
	for _, tc := range bodies {
		t.Run(tc.name, func(t *testing.T) {
			closed := false
			resp := FetchFullGzipHLSOrBodyless(func() (*http.Response, error) {
				return netxResponse(http.StatusOK, tc.reader(tc.body), &closed), nil
			})
			if resp == nil {
				t.Fatal("manifest with a long prelude was classified as non-HLS")
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if string(got) != tc.body {
				t.Fatalf("replayed body = %q, want %q", got, tc.body)
			}
		})
	}
}

// TestFetchFullGzipHLSRejectsNonPlaylistWithoutDraining pins the early exit:
// a decisive non-playlist byte ends the scan immediately, so an ordinary media
// body is never read to its end.
func TestFetchFullGzipHLSRejectsNonPlaylistWithoutDraining(t *testing.T) {
	body := "\x89PNG\r\n\x1a\n" + strings.Repeat("x", 4<<20)
	counter := &countingReader{reader: strings.NewReader(body)}
	closed := false
	resp := FetchFullGzipHLSOrBodyless(func() (*http.Response, error) {
		return netxResponse(http.StatusOK, counter, &closed), nil
	})
	if resp != nil {
		_ = resp.Body.Close()
		t.Fatal("binary body was accepted as a manifest")
	}
	if !closed {
		t.Fatal("rejected body was not closed")
	}
	if counter.read > 4096 {
		t.Fatalf("read %d bytes of a non-playlist body, want at most one read buffer", counter.read)
	}
}
