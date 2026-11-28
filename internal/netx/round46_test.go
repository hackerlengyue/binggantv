package netx

import (
	"io"
	"strings"
	"testing"
)

func TestRound46HTMLSniffingSkipsXMLProcessingInstructions(t *testing.T) {
	const xml = `<?xml version="1.0" encoding="UTF-8"?>`
	const xhtml = `<html xmlns="http://www.w3.org/1999/xhtml"><body>demo-a</body></html>`
	for _, tc := range []struct {
		name   string
		chunks []string
		html   bool
	}{
		{"XHTML", []string{xml + xhtml}, true},
		{"doctype", []string{xml + "<!DOCTYPE html>" + xhtml}, true},
		{"trickled XHTML", []string{"<", `?xml version="1.0"`, "?", ">", "<ht", "ml xmlns="}, true},
		{"trickled doctype", []string{xml[:len(xml)-2], "?>", "<!DOC", "TYPE html>"}, true},
		{"mixed preamble", []string{" \xef", "\xbb", "\xbf<!--demo-a--> ", xml, "<?demo-b ", "?>", "<!--demo-b-->", xhtml}, true},
		{"XMLTV", []string{xml[:len(xml)-2], "?>", "<tv><channel id=\"demo-a\"/></tv>"}, false},
		{"unfinished instruction", []string{"<?demo-a ", "sample-header"}, false},
		{"sample limit", []string{"<?" + strings.Repeat("x", HTTPHTMLSampleSize) + "?>" + xhtml}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &round43ChunkReader{t: t, chunks: tc.chunks, endErr: io.EOF}
			if got, err := ReadLooksLikeHTML(reader); got != tc.html || err != nil {
				t.Fatalf("stream sniffer = %t, %v, want %t, nil", got, err, tc.html)
			}
			sample := []byte(strings.Join(tc.chunks, ""))
			if got := LooksLikeHTML(sample[:min(len(sample), HTTPHTMLSampleSize)]); got != tc.html {
				t.Fatalf("byte sniffer = %t, want %t", got, tc.html)
			}
		})
	}
}

func TestRound46HTMLSniffingReturnsOnFirstLiveMediaRead(t *testing.T) {
	// No EOF is available from a live stream. A second read fails the test.
	reader := &round43ChunkReader{t: t, chunks: []string{"\x47\x1f\xff\x10"}}
	if got, err := ReadLooksLikeHTML(reader); got || err != nil {
		t.Fatalf("live media sniffer = %t, %v, want false, nil", got, err)
	}
}
