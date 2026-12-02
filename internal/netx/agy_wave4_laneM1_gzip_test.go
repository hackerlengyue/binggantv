package netx

import (
	"net/http"
	"testing"
)

// TestContentEncodingHelpers pins the multi-line and multi-token inspection the
// same-origin proxy relies on: an empty first header must not hide a real coding,
// and only a pure identity chain may be normalized away.
func TestContentEncodingHelpers(t *testing.T) {
	for _, tc := range []struct {
		name       string
		header     http.Header
		has        bool
		normalized bool
	}{
		{"absent", http.Header{}, false, false},
		{"single identity", http.Header{"Content-Encoding": {"identity"}}, true, true},
		{"identity with whitespace and case", http.Header{"Content-Encoding": {" Identity "}}, true, true},
		{"identity chain", http.Header{"Content-Encoding": {"identity, identity"}}, true, true},
		{"whitespace only", http.Header{"Content-Encoding": {"  "}}, false, true},
		{"empty first line before deflate", http.Header{"Content-Encoding": {"", "deflate"}}, true, false},
		{"empty first line before identity", http.Header{"Content-Encoding": {"", "identity"}}, true, true},
		{"identity then gzip lines", http.Header{"Content-Encoding": {"identity", "gzip"}}, true, false},
		{"gzip then identity tokens", http.Header{"Content-Encoding": {"gzip, identity"}}, true, false},
		{"gzip", http.Header{"Content-Encoding": {"gzip"}}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{Header: tc.header.Clone()}
			if got := HasContentEncoding(resp); got != tc.has {
				t.Fatalf("HasContentEncoding = %t, want %t (header %v)", got, tc.has, tc.header)
			}
			NormalizeIdentityContentEncoding(resp)
			if got, want := HasContentEncoding(resp), tc.has && !tc.normalized; got != want {
				t.Fatalf("HasContentEncoding after normalize = %t, want %t (header %v)", got, want, resp.Header)
			}
			if tc.normalized && resp.Header.Get("Content-Encoding") != "" {
				t.Fatalf("identity coding was not removed: %v", resp.Header)
			}
		})
	}

	hasNilHeader := &http.Response{}
	if HasContentEncoding(hasNilHeader) {
		t.Fatal("a response without headers must not report a content coding")
	}
	NormalizeIdentityContentEncoding(hasNilHeader)
	NormalizeIdentityContentEncoding(nil)
	if HasContentEncoding(nil) {
		t.Fatal("a nil response must not report a content coding")
	}
}
