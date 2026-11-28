package netx

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestRound45ReadLooksLikeHTMLRejectsEmptyEOF(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reader io.Reader
		want   error
	}{
		{"empty body", strings.NewReader(""), io.ErrUnexpectedEOF},
		{"wrapped EOF", &round43ChunkReader{t: t, chunks: []string{""}, endErr: fmt.Errorf("demo-a: %w", io.EOF)}, io.ErrUnexpectedEOF},
		{"non-empty body before EOF", strings.NewReader("<!--demo-a-->"), nil},
		{"playlist with EOF", &round43ChunkReader{t: t, chunks: []string{"#EXTM3U\n"}, endErr: io.EOF}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if html, err := ReadLooksLikeHTML(tc.reader); html || !errors.Is(err, tc.want) {
				t.Fatalf("HTML=%t, error=%v, want false and %v", html, err, tc.want)
			}
		})
	}
}
