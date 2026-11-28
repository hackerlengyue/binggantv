package netx

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestRound44HTMLSnifferReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
		err    error
		html   bool
		fails  bool
	}{
		{"no body", []string{""}, context.DeadlineExceeded, false, true},
		{"split BOM", []string{" \xef", "\xbb"}, context.Canceled, false, true},
		{"partial comment", []string{"<!--", "demo-a"}, io.ErrUnexpectedEOF, false, true},
		{"complete comment", []string{"<!--demo-a--> "}, context.DeadlineExceeded, false, true},
		{"partial tag", []string{"<me", "ta"}, context.DeadlineExceeded, false, true},
		{"decisive HTML", []string{"<!--demo-a-->", "<MeTa\t"}, io.ErrUnexpectedEOF, true, false},
		{"decisive media", []string{"<!--demo-a-->", "\x47\x1f\xff\x10"}, context.DeadlineExceeded, false, false},
		{"clean EOF", []string{"<!--demo-a-->"}, io.EOF, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &round43ChunkReader{t: t, chunks: tc.chunks, endErr: tc.err}
			var wantErr error
			if tc.fails {
				wantErr = tc.err
			}
			if got, err := ReadLooksLikeHTML(reader); got != tc.html || !errors.Is(err, wantErr) {
				t.Fatalf("HTML=%t, error=%v, want %t and %v", got, err, tc.html, wantErr)
			}
		})
	}
}

func TestRound44HTMLSnifferRecognizesDelimitedFragmentTags(t *testing.T) {
	for _, tag := range strings.Fields("!doctype html head body title meta link style script noscript base h1 h2 h3 h4 h5 h6 div p span a section main header footer nav article form table ul ol iframe center pre br img") {
		t.Run(tag, func(t *testing.T) {
			for _, suffix := range []string{" ", "\t", "\r", "\n", ">", "/>"} {
				fragment := "\xef\xbb\xbf<!--demo-a--> <" + strings.ToUpper(tag) + suffix
				if !LooksLikeHTML([]byte(fragment)) {
					t.Errorf("byte sniffer missed %q", fragment)
				}
				if html, err := ReadLooksLikeHTML(strings.NewReader(fragment)); !html || err != nil {
					t.Errorf("stream sniffer for %q returned HTML=%t, error=%v", fragment, html, err)
				}
			}
			for _, suffix := range []string{"", "-demo-a>"} {
				if LooksLikeHTML([]byte("<" + tag + suffix)) {
					t.Errorf("accepted %q without a tag delimiter", "<"+tag+suffix)
				}
			}
		})
	}
}
