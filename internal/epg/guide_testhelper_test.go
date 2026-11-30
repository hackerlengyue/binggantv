package epg

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func round56Guide(title string) string {
	return `<tv><channel id="c1"><display-name>C1</display-name></channel>
<programme start="20261128120000 +0000" stop="20261128130000 +0000" channel="c1"><title>` + title + `</title></programme></tv>`
}

func round58Guide(title string) string {
	return round56Guide(title)
}
