package netx

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode"
)

const hlsSignature = "#EXTM3U"

func hasGzipEncoding(resp *http.Response) bool {
	values := resp.Header.Values("Content-Encoding")
	return len(values) == 1 && strings.EqualFold(strings.TrimSpace(values[0]), "gzip")
}

// DecodeGzipResponse handles explicit Accept-Encoding, which bypasses net/http's
// automatic decompression. On failure the caller still owns the original body.
func DecodeGzipResponse(resp *http.Response) error {
	if !hasGzipEncoding(resp) {
		return nil
	}
	reader, err := gzip.NewReader(resp.Body)
	if err != nil {
		return err
	}
	resp.Body = &gzipResponseBody{Reader: reader, upstream: resp.Body}
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	resp.Uncompressed = true
	return nil
}

type gzipResponseBody struct {
	*gzip.Reader
	upstream io.ReadCloser
}

func (b *gzipResponseBody) Close() error {
	return errors.Join(b.Reader.Close(), b.upstream.Close())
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
	if !isInitialPartialResponse(resp) || !hasGzipEncoding(resp) {
		return PartialGzipNotHLS
	}
	const maxCompressedSample = 128 << 10
	compressed, wire := sampleResponseBody(resp, maxCompressedSample)
	reader, err := gzip.NewReader(compressed)
	if err != nil {
		if bytes.HasPrefix(wire.Bytes(), []byte{0x1f, 0x8b}) && isGzipPrefixEOF(err) {
			return PartialGzipTruncated
		}
		return PartialGzipNotHLS
	}
	defer reader.Close()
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

func inspectHLSPrefix(reader io.Reader) PartialGzipHLSState {
	var sample [512]byte
	for size := 0; size < len(sample); {
		n, err := reader.Read(sample[size:])
		size += n
		prefix := bytes.TrimLeftFunc(sample[:size], unicode.IsSpace)
		bomPending := len(prefix) < len(utf8BOM) && bytes.HasPrefix([]byte(utf8BOM), prefix)
		prefix = bytes.TrimLeftFunc(bytes.TrimPrefix(prefix, []byte(utf8BOM)), unicode.IsSpace)
		if bytes.HasPrefix(prefix, []byte(hlsSignature)) {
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
