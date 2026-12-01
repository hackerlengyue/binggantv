package netx

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/klauspost/compress/gzip"
)

func BenchmarkRound2GzipReuse(b *testing.B) {
	payload := strings.Repeat("#EXTINF:10,\nsegment.ts\n", 10)
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write([]byte(payload)); err != nil {
		b.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		b.Fatal(err)
	}
	var input bytes.Reader
	var dst [256]byte
	for b.Loop() {
		input.Reset(compressed.Bytes())
		reader, err := acquireGzipReader(&input)
		if err != nil {
			b.Fatal(err)
		}
		_, readErr := io.ReadFull(reader, dst[:len(payload)])
		releaseGzipReader(reader)
		if readErr != nil {
			b.Fatal(readErr)
		}
	}
}

type round2CopyReader struct{ input *bytes.Reader }

func (r round2CopyReader) Read(p []byte) (int, error) { return r.input.Read(p) }

type round2CopyWriter struct{}

func (round2CopyWriter) Write(p []byte) (int, error) { return len(p), nil }

func BenchmarkRound2TunnelCopy(b *testing.B) {
	const size = 128 << 10
	payload := make([]byte, size)
	for _, path := range []string{"WriterTo", "ReaderFrom", "Buffered"} {
		b.Run(path, func(b *testing.B) {
			b.SetBytes(size)
			var input bytes.Reader
			var src io.Reader = round2CopyReader{&input}
			var dst io.Writer = round2CopyWriter{}
			switch path {
			case "WriterTo":
				src = &input
			case "ReaderFrom":
				dst = io.Discard
			}
			for b.Loop() {
				input.Reset(payload)
				if n, err := netxCopyBuffer(dst, src); err != nil || n != size {
					b.Fatalf("copied %d bytes: %v", n, err)
				}
			}
		})
	}
}

func BenchmarkRound2ResponseHead(b *testing.B) {
	raw := []byte("HTTP/1.1 200 OK\r\nContent-Type: video/mp2t\r\nContent-Length: 524288\r\nConnection: close, X-Internal\r\nX-Internal: private\r\n\r\n")
	var captured bytes.Buffer
	resp := http.Response{Close: true, Header: make(http.Header)}
	for b.Loop() {
		captured.Reset()
		captured.Write(raw)
		delete(resp.Header, "Connection")
		header := socksBridgeResponseHeader{captured: &captured}
		if err := header.restoreConnection(&resp, 0); err != nil || resp.Header.Get("Connection") != "close, X-Internal" {
			b.Fatalf("restore connection: %v", err)
		}
	}
}
