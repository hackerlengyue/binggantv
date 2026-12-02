package netx

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"testing"
)

// TestDecodeGzipResponseRejectsMultiCodingChains pins that automatic gzip
// decoding only ever removes one single-gzip layer. A multi-line chain
// (gzip + deflate), a second gzip line, or a comma-separated multi-token value
// must stay undecoded, leaving HasContentEncoding true so the same-origin proxy
// keeps the body away from the player instead of forwarding a hidden playlist.
func TestDecodeGzipResponseRejectsMultiCodingChains(t *testing.T) {
	payload := []byte("#EXTM3U\n#EXTINF:10,\nsegment.ts\n")
	var wire bytes.Buffer
	zw := gzip.NewWriter(&wire)
	if _, err := zw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		header http.Header
	}{
		{"gzip then deflate lines", http.Header{"Content-Encoding": {"gzip", "deflate"}}},
		{"deflate then gzip lines", http.Header{"Content-Encoding": {"deflate", "gzip"}}},
		{"gzip then identity lines", http.Header{"Content-Encoding": {"gzip", "identity"}}},
		{"two gzip lines", http.Header{"Content-Encoding": {"gzip", "gzip"}}},
		{"gzip, identity tokens", http.Header{"Content-Encoding": {"gzip, identity"}}},
		{"x-gzip, gzip tokens", http.Header{"Content-Encoding": {"x-gzip, gzip"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				Body:   io.NopCloser(bytes.NewReader(wire.Bytes())),
				Header: tc.header.Clone(),
			}
			if err := DecodeGzipResponse(resp); err != nil {
				t.Fatalf("DecodeGzipResponse(%v) = %v, want the chain left undecoded", tc.header, err)
			}
			if !HasContentEncoding(resp) {
				t.Fatalf("HasContentEncoding = false after decoding %v, want the chain preserved", tc.header)
			}
			if resp.Uncompressed {
				t.Fatalf("Uncompressed = true for a multi-coding chain %v", tc.header)
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, wire.Bytes()) {
				t.Fatalf("body was modified for %v", tc.header)
			}
		})
	}

	for _, header := range []http.Header{
		{"Content-Encoding": {"gzip"}},
		{"Content-Encoding": {"x-gzip"}},
		{"Content-Encoding": {" gzip "}},
	} {
		resp := &http.Response{
			Body:   io.NopCloser(bytes.NewReader(wire.Bytes())),
			Header: header.Clone(),
		}
		if err := DecodeGzipResponse(resp); err != nil {
			t.Fatalf("DecodeGzipResponse(%v) = %v", header, err)
		}
		if HasContentEncoding(resp) || !resp.Uncompressed {
			t.Fatalf("a single gzip layer was not decoded: %v (headers %v)", header, resp.Header)
		}
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("decoded body = %q, want %q", got, payload)
		}
	}
}
