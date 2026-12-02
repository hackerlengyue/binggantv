package netx

import (
	"io"
	"strings"
	"testing"
)

// TestHasExtendedM3UHeaderStrictSignatureLine is the regression for the
// signature-line check: only the first byte after "#EXTM3U" was inspected, so
// "#EXTM3U junk" passed as a manifest and a full-body retry could return a
// malformed header line as 200. Only optional horizontal whitespace may follow
// the token before the line terminator (or EOF).
func TestHasExtendedM3UHeaderStrictSignatureLine(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix string
		atEOF  bool
		want   bool
	}{
		{"bare at eof", "#EXTM3U", true, true},
		{"bare without eof", "#EXTM3U", false, false},
		{"lf", "#EXTM3U\n", false, true},
		{"crlf", "#EXTM3U\r\n", false, true},
		{"lone cr", "#EXTM3U\r", false, true},
		{"trailing spaces at eof", "#EXTM3U   ", true, true},
		{"trailing spaces without eof", "#EXTM3U   ", false, false},
		{"trailing spaces crlf", "#EXTM3U   \r\n", false, true},
		{"trailing tab lf", "#EXTM3U\t\n", false, true},
		{"junk after space", "#EXTM3U junk\n", true, false},
		{"junk after tab", "#EXTM3U\tfoo", true, false},
		{"junk at eof", "#EXTM3U junk", true, false},
		{"extended token", "#EXTM3Ujunk\n", false, false},
		{"incomplete signature", "#EXTM3", true, false},
		{"empty", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasExtendedM3UHeader([]byte(tc.prefix), tc.atEOF); got != tc.want {
				t.Fatalf("HasExtendedM3UHeader(%q, %t) = %t, want %t", tc.prefix, tc.atEOF, got, tc.want)
			}
		})
	}
}

// TestHasPendingExtendedM3UHeader pins the mid-line state the gzip inspector
// relies on: a signature followed only by horizontal whitespace has not decided
// yet, while any other byte (or a line terminator) has.
func TestHasPendingExtendedM3UHeader(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		want   bool
	}{
		{"#EXTM3U", true},
		{"#EXTM3U ", true},
		{"#EXTM3U \t ", true},
		{"#EXTM3U\n", false},
		{"#EXTM3U\r\n", false},
		{"#EXTM3U junk", false},
		{"#EXTM3Ujunk", false},
		{"#EXT", false},
		{"", false},
	} {
		if got := hasPendingExtendedM3UHeader([]byte(tc.prefix)); got != tc.want {
			t.Errorf("hasPendingExtendedM3UHeader(%q) = %t, want %t", tc.prefix, got, tc.want)
		}
	}
}

// TestInspectHLSPrefixFragmentedSignatureLine is the regression for a fragment
// boundary between the signature and its line terminator: the inspector used to
// classify "#EXTM3U " as non-HLS before the newline arrived, rejecting a valid
// compressed playlist.
func TestInspectHLSPrefixFragmentedSignatureLine(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
		want   PartialGzipHLSState
	}{
		{
			name:   "fragment after signature",
			chunks: []string{"#EXTM3U", " ", "\n#EXTINF:1,\nseg.ts\n"},
			want:   PartialGzipHLS,
		},
		{
			name:   "fragment after trailing whitespace",
			chunks: []string{"#EXTM3U  \t", "\r\n#EXTINF:1,\nseg.ts\n"},
			want:   PartialGzipHLS,
		},
		{
			name:   "junk after signature",
			chunks: []string{"#EXTM3U", " junk\n#EXTINF:1,\nseg.ts\n"},
			want:   PartialGzipNotHLS,
		},
		{
			name:   "ordinary media",
			chunks: []string{"\x47\x40\x11\x10", "binary"},
			want:   PartialGzipNotHLS,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readers := make([]io.Reader, 0, len(tc.chunks))
			for _, chunk := range tc.chunks {
				readers = append(readers, strings.NewReader(chunk))
			}
			if got := inspectHLSPrefix(io.MultiReader(readers...)); got != tc.want {
				t.Fatalf("inspectHLSPrefix(%q) = %v, want %v", tc.chunks, got, tc.want)
			}
		})
	}
}
