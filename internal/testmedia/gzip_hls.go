package testmedia

import (
	"bytes"
	"compress/gzip"
	"testing"
)

// GzipPayload encodes a fixture with optional padding in the gzip header.
func GzipPayload(t *testing.T, data []byte, extraBytes int, comment string) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := gzip.NewWriterLevel(&b, gzip.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	if extraBytes > 0 {
		w.Extra = bytes.Repeat([]byte("a"), extraBytes)
	}
	w.Comment = comment
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
