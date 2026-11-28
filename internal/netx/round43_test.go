package netx

import (
	"errors"
	"io"
	"strings"
	"testing"
)

type round43ChunkReader struct {
	t      *testing.T
	chunks []string
	endErr error
}

func (r *round43ChunkReader) Read(p []byte) (int, error) {
	r.t.Helper()
	if len(r.chunks) == 0 {
		r.t.Fatal("sniffer read again after the final available chunk")
	}
	n := copy(p, r.chunks[0])
	if n < len(r.chunks[0]) {
		r.chunks[0] = r.chunks[0][n:]
		return n, nil
	}
	r.chunks = r.chunks[1:]
	if len(r.chunks) == 0 {
		return n, r.endErr
	}
	return n, nil
}

func TestRound43ReadLooksLikeHTMLStopsOnDecisivePrefix(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
		html   bool
	}{
		{"MPEG-TS", []string{"\x47\x1f\xff\x10"}, false},
		{"playlist", []string{"#EXTM3U"}, false},
		{"split BOM and comments", []string{"\t\xef", "\xbb", "\xbf\f", "<", "!", "-", "- demo-a --", ">\n", "<!--demo-b-->", "<!DOC", "TYPE html>"}, true},
		{"media after comment", []string{"<!-- demo-a ", "-->\t", "\x47\x1f\xff\x10"}, false},
		{"split standard HTML tag", []string{"<SC", "RIP", "T>demo-a"}, true},
		{"unknown tag", []string{"<demo-a-extended>"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &round43ChunkReader{t: t, chunks: tc.chunks}
			if got, err := ReadLooksLikeHTML(reader); got != tc.html || err != nil || len(reader.chunks) != 0 {
				t.Fatalf("HTML=%t, err=%v with %d chunks left, want HTML=%t after reading all available chunks", got, err, len(reader.chunks), tc.html)
			}
		})
	}
}

func TestRound43ReadLooksLikeHTMLHandlesReadErrorsAndLimits(t *testing.T) {
	for _, tc := range []struct {
		final string
		err   error
		html  bool
		fails bool
	}{
		{"<BoDy>", io.EOF, true, false},
		{"<!--demo-a-->", io.EOF, false, false},
		{"<TiTlE>", errors.New("sample read error"), true, false},
		{"<!-", errors.New("sample read error"), false, true},
	} {
		reader := &round43ChunkReader{t: t, chunks: []string{"\t", tc.final}, endErr: tc.err}
		var wantErr error
		if tc.fails {
			wantErr = tc.err
		}
		if got, err := ReadLooksLikeHTML(reader); got != tc.html || !errors.Is(err, wantErr) {
			t.Errorf("HTML=%t, err=%v for %q with %v, want %t and %v", got, err, tc.final, tc.err, tc.html, wantErr)
		}
	}
	const html = "<!DOCTYPE html>"
	reader := strings.NewReader(strings.Repeat(" ", HTTPHTMLSampleSize) + html)
	if got, err := ReadLooksLikeHTML(reader); got || err != nil || reader.Len() != len(html) {
		t.Fatalf("read past the HTML sample limit with %d bytes remaining", reader.Len())
	}
}
