package netx

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/klauspost/compress/gzip"
)

const hlsSignature = "#EXTM3U"

// HasGzipEncoding reports whether the response uses a single gzip or x-gzip content coding.
func HasGzipEncoding(resp *http.Response) bool {
	values := resp.Header.Values("Content-Encoding")
	if len(values) != 1 {
		return false
	}
	encoding := strings.TrimSpace(values[0])
	return strings.EqualFold(encoding, "gzip") || strings.EqualFold(encoding, "x-gzip")
}

type pooledGzipReader struct {
	gzip.Reader
	// detachInput is owned by this reader so releasing it needs no allocation.
	detachInput strings.Reader
}

// gzipReaderPool reuses the buffered reader and inflate state across relay responses.
var gzipReaderPool = sync.Pool{
	New: func() any { return new(pooledGzipReader) },
}

// acquireGzipReader borrows a pooled reader reset onto r. A reset failure has already
// consumed the payload's header bytes, so it is reported directly instead of retrying with
// a fresh reader on an advanced stream; the error matches gzip.NewReader's.
func acquireGzipReader(r io.Reader) (*pooledGzipReader, error) {
	reader := gzipReaderPool.Get().(*pooledGzipReader)
	if err := reader.Reset(r); err != nil {
		// Close requires an initialized decompressor. Reset onto an empty input
		// to detach the failed body and retain the reader for the next borrow.
		_ = reader.Reset(http.NoBody)
		gzipReaderPool.Put(reader)
		return nil, err
	}
	return reader, nil
}

// An empty gzip member lets Reset reach the inflater after reading the header.
const emptyGzipMember = "\x1f\x8b\x08\x00\x00\x00\x00\x00\x00\xff\x03\x00\x00\x00\x00\x00\x00\x00\x00\x00"

// releaseGzipReader closes a borrowed reader and detaches its input before pooling it.
func releaseGzipReader(reader *pooledGzipReader) {
	if reader == nil {
		return
	}
	_ = reader.Close()
	// Reset(http.NoBody) resets gzip's buffer but returns at header EOF before
	// resetting the inflater, which can still point directly at an io.ByteReader.
	reader.detachInput.Reset(emptyGzipMember)
	_ = reader.Reset(&reader.detachInput)
	_ = reader.Reset(http.NoBody)
	gzipReaderPool.Put(reader)
}

// DecodeGzipResponse handles explicit Accept-Encoding, which bypasses net/http's
// automatic decompression. On failure the caller still owns the original body.
func DecodeGzipResponse(resp *http.Response) error {
	if !HasGzipEncoding(resp) {
		return nil
	}
	reader, err := acquireGzipReader(resp.Body)
	if err != nil {
		return err
	}
	resp.Body = &gzipResponseBody{reader: reader, upstream: resp.Body}
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	resp.Uncompressed = true
	return nil
}

var errGzipBodyClosed = errors.New("netx: gzip response body closed")

// gzipResponseBody keeps the decompressor private so io.Copy uses the guarded Read.
type gzipResponseBody struct {
	upstream  io.ReadCloser
	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error

	mu     sync.Mutex // guards the inflater for the duration of Read
	reader *pooledGzipReader
}

func (b *gzipResponseBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed.Load() {
		return 0, errGzipBodyClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	return b.reader.Read(p)
}

func (b *gzipResponseBody) Close() error {
	b.closeOnce.Do(func() {
		b.closed.Store(true)
		// Close the upstream first so a blocked Read can release mu.
		b.closeErr = b.upstream.Close()
		b.mu.Lock()
		releaseGzipReader(b.reader)
		b.reader = nil
		b.mu.Unlock()
	})
	return b.closeErr
}

type PartialGzipHLSState uint8

const (
	PartialGzipNotHLS PartialGzipHLSState = iota
	PartialGzipHLS
	PartialGzipTruncated
)

func isInitialPartialResponse(resp *http.Response) bool {
	return resp.StatusCode == http.StatusPartialContent &&
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Range"))), "bytes 0-")
}

// InspectPartialGzipHLS checks a compressed range starting at byte zero for
// a playlist. Sampled wire bytes remain available for partial passthrough.
func InspectPartialGzipHLS(resp *http.Response) PartialGzipHLSState {
	if !isInitialPartialResponse(resp) || !HasGzipEncoding(resp) {
		return PartialGzipNotHLS
	}
	const maxCompressedSample = 128 << 10
	compressed, wire := sampleResponseBody(resp, maxCompressedSample)
	reader, err := acquireGzipReader(compressed)
	if err != nil {
		if bytes.HasPrefix(wire.Bytes(), []byte{0x1f, 0x8b}) && isGzipPrefixEOF(err) {
			return PartialGzipTruncated
		}
		return PartialGzipNotHLS
	}
	defer releaseGzipReader(reader)
	return inspectHLSPrefix(reader)
}

// FetchFullGzipHLS checks an unranged retry for a playlist. fetch must decode
// HTTP gzip encoding. A returned response starts at the beginning of the manifest.
func FetchFullGzipHLS(fetch func() (*http.Response, error)) *http.Response {
	resp, err := fetch()
	if err != nil {
		return nil
	}
	if resp.StatusCode == http.StatusOK && len(resp.Header.Values("Content-Encoding")) == 0 {
		sample, _ := sampleResponseBody(resp, 512)
		if inspectHLSPrefix(sample) == PartialGzipHLS {
			return resp
		}
	}
	_ = resp.Body.Close()
	return nil
}

func sampleResponseBody(resp *http.Response, limit int64) (io.Reader, *bytes.Buffer) {
	sampled := new(bytes.Buffer)
	upstream := resp.Body
	resp.Body = &replayedResponseBody{Reader: io.MultiReader(sampled, upstream), Closer: upstream}
	return io.TeeReader(io.LimitReader(upstream, limit), sampled), sampled
}

// HasExtendedM3UHeader recognizes the complete #EXTM3U token at the
// start of a normalized prefix. At EOF the token needs no trailing delimiter.
func HasExtendedM3UHeader(prefix []byte, atEOF bool) bool {
	rest, ok := bytes.CutPrefix(prefix, []byte(hlsSignature))
	if !ok || len(rest) == 0 {
		return ok && atEOF
	}
	return rest[0] == '\n' || rest[0] == '\r' || rest[0] == ' ' || rest[0] == '\t'
}

func inspectHLSPrefix(reader io.Reader) PartialGzipHLSState {
	var sample [512]byte
	for size := 0; size < len(sample); {
		n, err := reader.Read(sample[size:])
		size += n
		prefix := bytes.TrimLeftFunc(sample[:size], unicode.IsSpace)
		bomPending := len(prefix) < len(utf8BOM) && bytes.HasPrefix([]byte(utf8BOM), prefix)
		prefix = bytes.TrimLeftFunc(bytes.TrimPrefix(prefix, []byte(utf8BOM)), unicode.IsSpace)
		if HasExtendedM3UHeader(prefix, errors.Is(err, io.EOF)) {
			return PartialGzipHLS
		}
		if !bytes.HasPrefix([]byte(hlsSignature), prefix) && !bomPending {
			return PartialGzipNotHLS
		}
		if isGzipPrefixEOF(err) {
			return PartialGzipTruncated
		}
		if err != nil {
			return PartialGzipNotHLS
		}
	}
	return PartialGzipNotHLS
}

func isGzipPrefixEOF(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// DoHTTPProbe decodes gzip bodies from which a probe can read a media prefix.
// It retries an automatically added range once when the server rejects it or
// a gzip range ends before a usable sample. The caller owns any returned body.
func DoHTTPProbe(client *http.Client, req *http.Request, addedRange bool) (*http.Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	decode := func(resp *http.Response) error {
		if resp.StatusCode == http.StatusOK || isInitialPartialResponse(resp) {
			return DecodeGzipResponse(resp)
		}
		return nil
	}
	decodeErr := decode(resp)
	truncated := false
	if decodeErr == nil && addedRange && resp.StatusCode == http.StatusPartialContent && resp.Uncompressed {
		sample, _ := sampleResponseBody(resp, HTTPHTMLSampleSize)
		n, peekErr := io.Copy(io.Discard, sample)
		// A cut-off range ends in ErrUnexpectedEOF; a complete member whose
		// trailer is damaged ends in ErrChecksum. Both are unusable as a sample
		// and recoverable by refetching without a Range header.
		truncated = n == 0 || (n < HTTPHTMLSampleSize &&
			(errors.Is(peekErr, io.ErrUnexpectedEOF) || errors.Is(peekErr, gzip.ErrChecksum)))
	}
	if addedRange && (resp.StatusCode == http.StatusRequestedRangeNotSatisfiable ||
		(resp.StatusCode == http.StatusPartialContent && (decodeErr != nil || truncated))) {
		_ = resp.Body.Close()
		req = req.Clone(req.Context())
		req.Header.Del("Range")
		resp, err = client.Do(req)
		if err != nil {
			return nil, err
		}
		decodeErr = decode(resp)
	}
	if resp.Request == nil {
		resp.Request = req
	}
	return resp, decodeErr
}

type replayedResponseBody struct {
	io.Reader
	io.Closer
}
