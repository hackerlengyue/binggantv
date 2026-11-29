package netx

import (
	"bytes"
	stdgzip "compress/gzip"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// round59GzipResponse builds an HTTP response whose body is the gzip encoding of payload.
func round59GzipResponse(t *testing.T, payload []byte) *http.Response {
	t.Helper()
	var wire bytes.Buffer
	zw := stdgzip.NewWriter(&wire)
	if _, err := zw.Write(payload); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	header := http.Header{}
	header.Set("Content-Encoding", "gzip")
	header.Set("Content-Type", "application/vnd.apple.mpegurl")
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     header,
		Body:       io.NopCloser(bytes.NewReader(wire.Bytes())),
	}
}

// TestRound59DecodeGzipResponsePooledRoundtrip decodes many sequential bodies so every
// iteration after the first borrows a pooled reader instead of allocating a new one.
func TestRound59DecodeGzipResponsePooledRoundtrip(t *testing.T) {
	payload := []byte(strings.Repeat("#EXTM3U\n#EXTINF:6.0,\nsegment.ts\n", 512))
	for i := 0; i < 16; i++ {
		resp := round59GzipResponse(t, payload)
		if err := DecodeGzipResponse(resp); err != nil {
			t.Fatalf("decode %d: %v", i, err)
		}
		if !resp.Uncompressed {
			t.Fatalf("decode %d: Uncompressed = false", i)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("decode %d: Content-Encoding = %q, want removed", i, got)
		}
		if resp.ContentLength != -1 {
			t.Fatalf("decode %d: ContentLength = %d, want -1", i, resp.ContentLength)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("decode %d: read: %v", i, err)
		}
		if !bytes.Equal(body, payload) {
			t.Fatalf("decode %d: body length %d, want %d", i, len(body), len(payload))
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatalf("decode %d: close: %v", i, err)
		}
	}
}

// TestRound59DecodeGzipResponseCorruptKeepsPoolHealthy proves a failed decode leaves the
// caller's body untouched and does not poison the pooled readers.
func TestRound59DecodeGzipResponseCorruptKeepsPoolHealthy(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Encoding": {"gzip"}},
		Body:       io.NopCloser(strings.NewReader("this is not gzip")),
	}
	original := resp.Body
	if err := DecodeGzipResponse(resp); err == nil {
		t.Fatal("expected a gzip header error for a corrupt body")
	}
	// gzip.NewReader read-ahead may consume bytes before rejecting the payload; what the
	// caller keeps is ownership of the original body object.
	if resp.Body != original {
		t.Fatal("failed decode replaced the caller-owned body")
	}

	good := round59GzipResponse(t, []byte("#EXTM3U\n#EXTINF:1,\na.ts\n"))
	if err := DecodeGzipResponse(good); err != nil {
		t.Fatalf("decode after corrupt payload: %v", err)
	}
	got, err := io.ReadAll(good.Body)
	if err != nil || !strings.HasPrefix(string(got), "#EXTM3U") {
		t.Fatalf("decode after corrupt payload returned %q, err=%v", got, err)
	}
	_ = good.Body.Close()
}

// TestRound59GzipBodyCloseReturnsReaderToPool ensures Close is idempotent, that a closed
// body refuses further reads instead of reading a recycled stream, and that the pooled
// reader still works for the next body.
func TestRound59GzipBodyCloseReturnsReaderToPool(t *testing.T) {
	resp := round59GzipResponse(t, []byte("#EXTM3U\n"))
	if err := DecodeGzipResponse(resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	body := resp.Body
	if _, ok := body.(*gzipResponseBody); !ok {
		t.Fatalf("decoded body type = %T, want *gzipResponseBody", body)
	}
	if err := body.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := body.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if _, err := body.Read(make([]byte, 8)); err == nil {
		t.Fatal("Read after Close must fail instead of using a recycled reader")
	}

	next := round59GzipResponse(t, []byte("#EXTM3U\n#EXTINF:1,\nb.ts\n"))
	if err := DecodeGzipResponse(next); err != nil {
		t.Fatalf("decode after close: %v", err)
	}
	got, err := io.ReadAll(next.Body)
	if err != nil || !strings.HasPrefix(string(got), "#EXTM3U\n#EXTINF:1,\nb.ts") {
		t.Fatalf("decode after close returned %q, err=%v", got, err)
	}
	_ = next.Body.Close()
}

// TestRound59GzipReaderPoolServesResettableReader checks the pool contract: a reader taken
// from the pool can be reset onto a new stream and closed again.
func TestRound59GzipReaderPoolServesResettableReader(t *testing.T) {
	first := round59GzipResponse(t, []byte("#EXTM3U\nfirst\n"))
	reader, err := acquireGzipReader(first.Body)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatalf("read first: %v", err)
	}
	_ = first.Body.Close()
	releaseGzipReader(reader)

	payload := []byte("#EXTM3U\nsecond\n")
	var wire bytes.Buffer
	zw := stdgzip.NewWriter(&wire)
	_, _ = zw.Write(payload)
	_ = zw.Close()

	reused, err := acquireGzipReader(bytes.NewReader(wire.Bytes()))
	if err != nil {
		t.Fatalf("acquire from pool: %v", err)
	}
	got, err := io.ReadAll(reused)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("pooled reader returned %q, err=%v; want %q", got, err, payload)
	}
	releaseGzipReader(reused)

	// The pool always stores 32 KiB buffers, matching io.Copy's default.
	buf, ok := netxCopyBufPool.Get().(*[]byte)
	if !ok || buf == nil || len(*buf) != netxCopyBufferSize {
		got := 0
		if buf != nil {
			got = len(*buf)
		}
		t.Fatalf("copy buffer pool returned %d bytes, want %d", got, netxCopyBufferSize)
	}
	netxCopyBufPool.Put(buf)
}

// round59ReaderOnly hides WriterTo so the copy must use the caller's buffer.
type round59ReaderOnly struct{ r io.Reader }

func (r round59ReaderOnly) Read(p []byte) (int, error) { return r.r.Read(p) }

// round59WriterOnly hides ReaderFrom so the copy must use the caller's buffer.
type round59WriterOnly struct{ w io.Writer }

func (w round59WriterOnly) Write(p []byte) (int, error) { return w.w.Write(p) }

// round59CopySource/Dest are interface-typed package variables so the per-call alloc
// measurement is not polluted by boxing the concrete wrappers at the call site.
var (
	round59CopySource io.Reader
	round59CopyDest   io.Writer = round59WriterOnly{io.Discard}
)

// TestRound59CopyBufferCopiesPayload verifies the pooled copy helper moves a multi-buffer
// payload intact and that recycling the 32 KiB buffer allocates nothing per call.
func TestRound59CopyBufferCopiesPayload(t *testing.T) {
	payload := bytes.Repeat([]byte("kankan-segment-payload|"), 1<<14)
	var dst bytes.Buffer
	written, err := netxCopyBuffer(&dst, round59ReaderOnly{bytes.NewReader(payload)})
	if err != nil || written != int64(len(payload)) || !bytes.Equal(dst.Bytes(), payload) {
		t.Fatalf("copy = %d bytes, err=%v, equal=%v; want %d bytes", written, err, bytes.Equal(dst.Bytes(), payload), len(payload))
	}

	reader := bytes.NewReader(payload)
	round59CopySource = round59ReaderOnly{reader}
	_, _ = netxCopyBuffer(round59CopyDest, round59CopySource) // warm the pool
	allocs := testing.AllocsPerRun(50, func() {
		if _, seekErr := reader.Seek(0, io.SeekStart); seekErr != nil {
			t.Fatalf("seek: %v", seekErr)
		}
		if _, copyErr := netxCopyBuffer(round59CopyDest, round59CopySource); copyErr != nil {
			t.Fatalf("copy: %v", copyErr)
		}
	})
	if allocs != 0 {
		t.Errorf("netxCopyBuffer allocated %.2f times per call, want 0", allocs)
	}
}

// TestRound59RelayTunnelUsesPooledCopy drives a real CONNECT tunnel relay across net.Pipe in
// both directions with a payload larger than one pooled buffer.
func TestRound59RelayTunnelUsesPooledCopy(t *testing.T) {
	clientLocal, clientPeer := net.Pipe()
	upstreamLocal, upstreamPeer := net.Pipe()
	t.Cleanup(func() {
		_ = clientLocal.Close()
		_ = clientPeer.Close()
		_ = upstreamLocal.Close()
		_ = upstreamPeer.Close()
	})

	done := make(chan struct{})
	go func() {
		proxyBridgeRelayTunnel(clientLocal, clientLocal, upstreamLocal, upstreamLocal)
		close(done)
	}()

	payload := bytes.Repeat([]byte("0123456789abcdef"), 1<<14) // 256 KiB, 8 pooled buffers
	writeErr := make(chan error, 1)
	go func() {
		_, err := clientPeer.Write(payload)
		writeErr <- err
	}()
	_ = upstreamPeer.SetReadDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(upstreamPeer, got); err != nil {
		t.Fatalf("read relayed payload: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("relayed payload differs from the source")
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("write payload: %v", err)
	}

	// The reverse direction shares the same tunnel.
	reverse := bytes.Repeat([]byte("fedcba9876543210"), 1<<12)
	go func() {
		_, err := upstreamPeer.Write(reverse)
		writeErr <- err
	}()
	_ = clientPeer.SetReadDeadline(time.Now().Add(5 * time.Second))
	gotReverse := make([]byte, len(reverse))
	if _, err := io.ReadFull(clientPeer, gotReverse); err != nil {
		t.Fatalf("read reversed payload: %v", err)
	}
	if !bytes.Equal(gotReverse, reverse) {
		t.Fatal("reversed payload differs from the source")
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("write reversed payload: %v", err)
	}

	_ = clientPeer.Close()
	_ = upstreamPeer.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("relay tunnel did not stop after both peers closed")
	}
}
