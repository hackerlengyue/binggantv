package epg

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/gzip"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"
)

const (
	maxXMLTVBytes = 256 << 20
	// xmltvBufferSize sizes the buffered readers around the XMLTV stream and
	// the gzip decoder. A larger buffer than bufio's 4 KiB default keeps the
	// tokenizer's read calls from dominating a large guide.
	xmltvBufferSize = 32 << 10
	// A structural token can contain an entire comment, tag or text node.
	maxXMLTVTokenBytes = 4 << 20
	maxXMLTVSkipDepth  = 256
	// xmltvReplayMemoryLimit bounds how much of a non-seekable feed is kept in
	// RAM for the lenient fallback pass. Larger feeds spill to a temp file so a
	// 256 MiB guide is never duplicated in memory just to support a rescan.
	xmltvReplayMemoryLimit = 8 << 20
	// maxLenientXMLTVBytes bounds the payload the tolerant scanner is allowed to
	// materialize in RAM or retain for replay. The strict XML decoder can
	// continue streaming up to maxXMLTVBytes after replay has been discarded.
	maxLenientXMLTVBytes = 16 << 20
	// maxHybridScanBytes bounds HybridScanner.Parse, which captures its whole
	// decompressed input before scanning. It is deliberately larger than the
	// fallback cap because the scanner is also invoked directly to salvage a
	// complete guide, but it still refuses to hold anything near maxXMLTVBytes.
	maxHybridScanBytes = 32 << 20

	// maxParsedChannels, maxParsedChannelAliases, and maxParsedChannelTextBytes
	// bound channel metadata accumulated by xmltvBuilder across both the strict
	// XML decoder and the tolerant HybridScanner so a malicious feed packed with
	// <channel>/<display-name> elements cannot exhaust memory.
	maxParsedChannels               = 100_000
	maxParsedChannelAliases         = 300_000
	maxParsedChannelTextBytes int64 = 32 << 20
	maxXMLTVChannelIDBytes          = 4 << 10

	maxXMLTVTimestampBytes = 64
	maxXMLTVFractionDigits = 9

	// maxProgrammeTitleBytes and maxProgrammeDescBytes bound the text retained
	// for one <title>/<sub-title> and one <desc>. A real guide never needs more;
	// a hostile one can otherwise turn a few KiB of gzip into hundreds of MiB of
	// retained strings, since gzip amplifies XML text roughly 500x. The
	// description cap is generous because streaming large feeds must still carry
	// their long descriptions through intact.
	maxProgrammeTitleBytes   = 4 << 10
	maxGuideDescriptionBytes = 32 << 20
	maxProgrammeDescBytes    = 12 << 20
	// maxProgrammeTextSkipBytes bounds both the total decoded character data
	// per <title>/<desc> and the raw input for any token inside the field.
	maxProgrammeTextSkipBytes = 18 << 20
	// maxXMLTVElementTextHeadroom is the raw-input allowance elementTextLimited
	// adds on top of the decoded text budget for entity references, CDATA
	// delimiters and skipped nested elements, so the token read stops as soon as
	// the field cannot possibly fit instead of buffering the rest of the stream.
	maxXMLTVElementTextHeadroom int64 = 64 << 10
)

var (
	errTooManyChannels         = errors.New("EPG response exceeds maximum channel count")
	errTooManyChannelAliases   = errors.New("EPG response exceeds maximum channel alias count")
	errChannelMetadataTooLarge = errors.New("EPG response exceeds maximum channel metadata size")
	errXMLTVTokenTooLarge      = errors.New("EPG response exceeds maximum XMLTV token size")
	errXMLTVElementTooDeep     = errors.New("EPG response exceeds maximum XMLTV element depth")
	// errProgrammeTextTooLarge aborts the feed without a tolerant fallback.
	errProgrammeTextTooLarge = errors.New("EPG response exceeds maximum programme text length")
	// errXMLTVLenientTooLarge reports a feed that the strict decoder could not
	// parse and that is too large to rescan tolerantly within a bounded amount of
	// memory. It is distinct from errXMLTVResponseTooLarge so a caller can tell
	// "too big" from "too big to recover from".
	errXMLTVLenientTooLarge = errors.New("malformed XMLTV feed exceeds 16 MiB lenient fallback limit")
)

func isXMLTVLimitError(err error) bool {
	return errors.Is(err, errTooManyProgrammes) ||
		errors.Is(err, errTooManyChannels) ||
		errors.Is(err, errTooManyChannelAliases) ||
		errors.Is(err, errChannelMetadataTooLarge) ||
		errors.Is(err, errXMLTVTokenTooLarge) ||
		errors.Is(err, errXMLTVElementTooDeep) ||
		errors.Is(err, errProgrammeTextTooLarge) ||
		errors.Is(err, errXMLTVResponseTooLarge) ||
		errors.Is(err, errXMLTVLenientTooLarge)
}

// ParseXMLTV parses an XMLTV feed, detecting gzip and XZ by signature. Malformed
// documents are replayed through the tolerant scanner. Seekable readers are
// rewound for the tolerant pass instead of copied, so valid guides stream
// through the strict parser without a second in-memory copy.
func ParseXMLTV(r io.Reader) (*Guide, error) {
	started := time.Now()
	if rs, ok := r.(io.ReadSeeker); ok {
		// *os.File also satisfies io.ReadSeeker when it wraps a pipe, where Seek
		// fails with ESPIPE. Probe the current position before taking the streaming
		// fast path; a reader that cannot report it must use the replay buffer so a
		// malformed feed on a pipe still gets its lenient pass.
		if startPos, err := rs.Seek(0, io.SeekCurrent); err == nil {
			return parseXMLTVSeekable(context.Background(), rs, startPos, maxXMLTVBytes, started)
		}
	}
	reader, closeReader, err := openEPGReader(r)
	if err != nil {
		return nil, err
	}
	defer closeReader()
	return parseXMLTVWithLimit(reader, maxXMLTVBytes, started)
}

func openEPGReader(r io.Reader) (*bufio.Reader, func(), error) {
	return openEPGReaderWithXZLimits(r, xzLimits{inputBytes: maxGuideBytes, dictBytes: xzMaxDictSize}, errXMLTVResponseTooLarge)
}

func openEPGReaderWithXZLimits(r io.Reader, limits xzLimits, tooLargeErr error) (*bufio.Reader, func(), error) {
	reader := bufio.NewReaderSize(r, xmltvBufferSize)
	magic, err := reader.Peek(len(xzMagic))
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, err
	}
	closeReader := func() {}
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		gz, err := gzip.NewReader(reader)
		if err != nil {
			return nil, nil, fmt.Errorf("open gzip EPG: %w", err)
		}
		closeReader = func() { _ = gz.Close() }
		reader = bufio.NewReaderSize(gz, xmltvBufferSize)
	case bytes.Equal(magic, []byte(xzMagic)):
		decoder, err := newXZReaderWithLimit(reader, limits.inputBytes, limits.dictBytes, tooLargeErr)
		if err != nil {
			return nil, nil, fmt.Errorf("open XZ EPG: %w", err)
		}
		reader = bufio.NewReaderSize(decoder, xmltvBufferSize)
	}

	// encoding/xml reads the declaration as UTF-8 before calling CharsetReader.
	// Normalize real UTF-16 streams first, including those without a BOM.
	prefix, err := reader.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) {
		closeReader()
		return nil, nil, err
	}
	endian, ok := utf16ByteOrder(prefix)
	if !ok {
		return reader, closeReader, nil
	}
	decoder := unicode.UTF16(endian, unicode.UseBOM).NewDecoder()
	return bufio.NewReaderSize(decoder.Reader(reader), xmltvBufferSize), closeReader, nil
}

func xmltvCharsetReader(label string, input io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "gbk", "gb2312":
		return simplifiedchinese.GBK.NewDecoder().Reader(input), nil
	case "gb18030":
		return simplifiedchinese.GB18030.NewDecoder().Reader(input), nil
	case "iso-8859-1":
		// HTML's label lookup maps ISO-8859-1 to Windows-1252.
		return charmap.ISO8859_1.NewDecoder().Reader(input), nil
	case "utf-16", "utf-16be", "utf-16le", "utf16":
		// openEPGReader has already converted the complete stream.
		return input, nil
	default:
		charset, err := htmlindex.Get(label)
		if err != nil {
			return nil, err
		}
		// Some labels resolve to a decoder that discards the input.
		if charset == encoding.Replacement {
			return nil, fmt.Errorf("unsupported XMLTV charset %q", label)
		}
		return charset.NewDecoder().Reader(input), nil
	}
}

// parseXMLTVSeekable decodes a rewindable feed in one streaming pass. Only a
// malformed or empty guide is rewound and rescanned by the tolerant scanner.
// startPos is the reader's position before the feed, so the rewind is exact for
// readers that start at a non-zero offset.
func parseXMLTVSeekable(ctx context.Context, rs io.ReadSeeker, startPos, limit int64, started time.Time) (*Guide, error) {
	builder, strictErr, err := strictXMLTVPass(ctx, rs, limit)
	if err != nil {
		return nil, err
	}
	if strictErr == nil && len(builder.guide.ProgramsByChannel) > 0 {
		return builder.finish(started), nil
	}
	if isXMLTVLimitError(strictErr) {
		return nil, strictErr
	}
	if _, err := rs.Seek(startPos, io.SeekStart); err != nil {
		// The reader cannot replay; report what the strict pass established.
		if strictErr != nil {
			return nil, fmt.Errorf("parse XMLTV feed: %w", strictErr)
		}
		return builder.finish(started), nil
	}
	return parseXMLTVLenient(ctx, rs, limit, started, strictErr, builder)
}

// Check after decompression so even a small, highly compressed feed yields
// the shared parse slot promptly when the last waiter leaves.
type cancelReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// strictXMLTVPass streams the feed through the strict decoder under the size
// limit. It returns the builder, the decoder's error, or an error that must
// abort parsing entirely (read failure or oversized feed).
func strictXMLTVPass(ctx context.Context, r io.Reader, limit int64) (*xmltvBuilder, error, error) {
	if limit < 0 {
		return nil, nil, errXMLTVResponseTooLarge
	}
	reader, closeReader, err := openEPGReader(r)
	if err != nil {
		return nil, nil, err
	}
	limited := &io.LimitedReader{R: cancelReader{ctx, reader}, N: limit + 1}
	tracked := &xmltvReader{Reader: limited}
	builder, strictErr := decodeXMLTV(tracked)
	closeReader()
	if tracked.err != nil {
		return nil, nil, fmt.Errorf("read XMLTV feed: %w", tracked.err)
	}
	if limited.N == 0 {
		return nil, nil, errXMLTVResponseTooLarge
	}
	return builder, strictErr, nil
}

// parseXMLTVLenient rescans a rewound feed with the tolerant scanner after the
// strict pass failed or recovered no programmes. The rescan works from one
// contiguous buffer, so the replayed payload is capped at maxLenientXMLTVBytes
// rather than the full streaming limit.
func parseXMLTVLenient(ctx context.Context, r io.Reader, limit int64, started time.Time, strictErr error, strict *xmltvBuilder) (*Guide, error) {
	// Remember whether the caller's own limit, rather than the tolerant rescan
	// cap, bounds this read. A feed that stops at the caller's limit is
	// genuinely oversized; one that only reaches the smaller lenient cap is a
	// feed too large to salvage tolerantly.
	cappedByLenient := limit > maxLenientXMLTVBytes
	if cappedByLenient {
		limit = maxLenientXMLTVBytes
	}
	reader, closeReader, err := openEPGReader(r)
	if err != nil {
		return nil, err
	}
	defer closeReader()
	limited := &io.LimitedReader{R: cancelReader{ctx, reader}, N: limit + 1}
	tracked := &xmltvReader{Reader: limited}
	data, err := io.ReadAll(tracked)
	if tracked.err != nil {
		return nil, fmt.Errorf("read XMLTV feed: %w", tracked.err)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read XMLTV feed: %w", err)
	}
	if limited.N == 0 {
		// The rescan only exists to salvage a failed or programme-less strict
		// pass. When the strict pass already succeeded within the caller's limit,
		// crossing the smaller lenient cap means the feed is valid but too large
		// to replay, not that it is malformed: the strict result (channels
		// included) stands.
		if strictErr == nil {
			if strict == nil {
				strict = newXMLTVBuilder()
			}
			return strict.finish(started), nil
		}
		if !cappedByLenient {
			// The cap that stopped the rescan is the caller's own limit, so the
			// feed exceeds the limit it was given regardless of how malformed the
			// strict pass found it. Reporting a lenient-scan failure here would
			// misclassify an oversized response.
			return nil, errXMLTVResponseTooLarge
		}
		return nil, lenientCaptureError(strictErr)
	}
	return finishLenientXMLTVContext(ctx, data, started, strictErr, strict)
}

// lenientCaptureError maps a failed strict pass whose feed is too large to
// rescan tolerantly. Callers only reach it with a non-nil strictErr: a valid
// guide that merely crossed the lenient cap is returned from its strict builder
// before this point.
func lenientCaptureError(strictErr error) error {
	if errors.Is(strictErr, errXMLTVResponseTooLarge) {
		return errXMLTVResponseTooLarge
	}
	return errXMLTVLenientTooLarge
}

// parseXMLTVWithLimit parses an already-decompressed, non-seekable stream. The
// replay may spill to disk after xmltvReplayMemoryLimit and is discarded after
// maxLenientXMLTVBytes. The strict decoder keeps its full streaming limit.
func parseXMLTVWithLimit(r io.Reader, limit int64, started time.Time) (*Guide, error) {
	if limit < 0 {
		return nil, errXMLTVResponseTooLarge
	}
	replay := &xmltvReplay{}
	defer replay.Close()

	limited := &io.LimitedReader{R: r, N: limit + 1}
	tracked := &xmltvReader{Reader: limited}
	stream := io.TeeReader(tracked, replay)
	builder, strictErr := decodeXMLTV(stream)
	if tracked.err != nil {
		return nil, fmt.Errorf("read XMLTV feed: %w", tracked.err)
	}
	if limited.N == 0 {
		return nil, errXMLTVResponseTooLarge
	}
	if strictErr == nil && len(builder.guide.ProgramsByChannel) > 0 {
		// The strict pass stood on its own: drop the replay capture before
		// returning so a successful guide never keeps a second copy alive.
		replay.Close()
		return builder.finish(started), nil
	}
	if isXMLTVLimitError(strictErr) {
		return nil, strictErr
	}
	if replay.tooLarge {
		// The strict decoder already consumed the whole stream within limit (the
		// limited reader above would have reported errXMLTVResponseTooLarge
		// otherwise). Only the replay capture gave up, so a valid guide that
		// crossed the lenient cap keeps its strict result.
		if strictErr == nil {
			return builder.finish(started), nil
		}
		return nil, errXMLTVLenientTooLarge
	}
	remaining := int64(maxLenientXMLTVBytes - replay.size + 1)
	if _, err := io.CopyN(io.Discard, stream, remaining); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read XMLTV feed: %w", err)
	}
	if tracked.err != nil {
		return nil, fmt.Errorf("read XMLTV feed: %w", tracked.err)
	}
	if limited.N == 0 {
		return nil, errXMLTVResponseTooLarge
	}
	reader, err := replay.Reader()
	if err != nil {
		if errors.Is(err, errXMLTVLenientTooLarge) {
			// Same rule as replay.tooLarge above: a successful strict pass is
			// authoritative, while a failed one is reported as too large to
			// salvage.
			if strictErr == nil {
				return builder.finish(started), nil
			}
			return nil, errXMLTVLenientTooLarge
		}
		if strictErr != nil {
			return nil, fmt.Errorf("parse XMLTV feed: %w", strictErr)
		}
		return builder.finish(started), nil
	}
	data, err := readLenientCapture(reader)
	if err != nil {
		if errors.Is(err, errXMLTVLenientTooLarge) {
			return nil, err
		}
		if strictErr != nil {
			return nil, fmt.Errorf("parse XMLTV feed: %w", strictErr)
		}
		return builder.finish(started), nil
	}
	// Release the spooled replay before the tolerant scanner walks the capture.
	replay.Close()
	return finishLenientXMLTV(data, started, strictErr, builder)
}

// readLenientCapture reads a replay into one buffer while refusing to hold more
// than maxLenientXMLTVBytes.
func readLenientCapture(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxLenientXMLTVBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxLenientXMLTVBytes {
		return nil, errXMLTVLenientTooLarge
	}
	return data, nil
}

// finishLenientXMLTV classifies a fully captured feed and falls back to the
// tolerant scanner, preserving the strict builder when it succeeded but held no
// programmes.
func finishLenientXMLTV(data []byte, started time.Time, strictErr error, strict *xmltvBuilder) (*Guide, error) {
	return finishLenientXMLTVContext(context.Background(), data, started, strictErr, strict)
}
func finishLenientXMLTVContext(ctx context.Context, data []byte, started time.Time, strictErr error, strict *xmltvBuilder) (*Guide, error) {
	if trimmed := jsonWithoutBOM(data); len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		if isJSONPayload(trimmed) {
			return nil, errDIYPResponse
		}
		if strictErr != nil {
			return nil, fmt.Errorf("parse XMLTV feed: %w", strictErr)
		}
		return nil, errDIYPResponse
	}
	hybridData, err := decodeHybridCharset(data)
	if err != nil {
		return nil, err
	}
	hybrid, hybridErr := (HybridScanner{}).scanContext(ctx, hybridData)
	if hybridErr != nil {
		return nil, hybridErr
	}
	if len(hybrid.guide.ProgramsByChannel) > 0 {
		return hybrid.finish(started), nil
	}
	if strictErr != nil {
		return nil, fmt.Errorf("parse XMLTV feed: %w", strictErr)
	}
	if strict == nil {
		strict = newXMLTVBuilder()
	}
	return strict.finish(started), nil
}

// xmltvReplay captures the decompressed feed for the lenient fallback pass.
// Larger captures spill to a temp file when possible. The replay is discarded
// when the input crosses the lenient limit. Write never interrupts strict parsing.
type xmltvReplay struct {
	mem        bytes.Buffer
	file       *os.File
	size       int
	spillTried bool
	broken     bool
	tooLarge   bool
}

func (r *xmltvReplay) Write(p []byte) (int, error) {
	if r.tooLarge {
		return len(p), nil
	}
	if len(p) > maxLenientXMLTVBytes-r.size {
		r.tooLarge = true
		r.Close()
		return len(p), nil
	}
	r.size += len(p)
	if r.broken {
		return len(p), nil
	}
	if r.file == nil && !r.spillTried && r.mem.Len()+len(p) > xmltvReplayMemoryLimit {
		r.spillTried = true
		if file, err := os.CreateTemp("", "kankan-xmltv-*"); err == nil {
			if _, err := file.Write(r.mem.Bytes()); err == nil {
				r.file = file
				r.mem = bytes.Buffer{}
			} else {
				_ = file.Close()
				_ = os.Remove(file.Name())
			}
		}
	}
	if r.file != nil {
		if _, err := r.file.Write(p); err != nil {
			// The capture is incomplete; the strict parser result still stands.
			r.broken = true
			r.Close()
		}
		return len(p), nil
	}
	// Spilling is unavailable or unnecessary: keep the replay in memory so the
	// tolerant fallback still works.
	_, _ = r.mem.Write(p)
	return len(p), nil
}

func (r *xmltvReplay) Reader() (io.Reader, error) {
	if r.tooLarge {
		return nil, errXMLTVLenientTooLarge
	}
	if r.broken {
		return nil, errors.New("XMLTV replay is incomplete")
	}
	if r.file != nil {
		if _, err := r.file.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		return r.file, nil
	}
	return bytes.NewReader(r.mem.Bytes()), nil
}

func (r *xmltvReplay) Close() {
	r.mem = bytes.Buffer{}
	if r.file != nil {
		name := r.file.Name()
		_ = r.file.Close()
		_ = os.Remove(name)
		r.file = nil
	}
}

func skipLeadingSpaceAndBOM(r *bufio.Reader, maxSkip int64) (byte, int64, bool, error) {
	limitErr := errXMLTVResponseTooLarge
	if maxSkip > maxXMLTVTokenBytes {
		maxSkip = maxXMLTVTokenBytes
		limitErr = errXMLTVTokenTooLarge
	}
	var skipped int64
	bomSkipped := false
	for {
		if skipped > maxSkip {
			return 0, skipped, false, limitErr
		}
		b, err := r.Peek(1)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0, skipped, false, nil
			}
			return 0, skipped, false, err
		}
		if isASCIISpace(b[0]) {
			_, _ = r.ReadByte()
			skipped++
			continue
		}
		if !bomSkipped && b[0] == 0xef {
			if bom, bErr := r.Peek(3); bErr == nil && bom[0] == 0xef && bom[1] == 0xbb && bom[2] == 0xbf {
				if skipped+3 > maxSkip {
					return 0, skipped + 3, false, limitErr
				}
				_, _ = r.Discard(3)
				skipped += 3
				bomSkipped = true
				continue
			}
		}
		return b[0], skipped, true, nil
	}
}

type xmltvReader struct {
	io.Reader
	err error
}

func (r *xmltvReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

// xmltvDecoder reads XMLTV records token by token. It replaces the reflective
// DecodeElement path: records are matched by local name and their text fields
// are accumulated in one reused builder, so decoding a guide with hundreds of
// thousands of programmes no longer pays per-element reflection costs.
type xmltvDecoder struct {
	dec   *xml.Decoder
	input *xmltvTokenReader
	buf   bytes.Buffer
}

// xmltvTokenReader bounds token input before encoding/xml can buffer it.
// A negative remaining count means there is no active token limit.
//
// limitErr is the error reported when the arming limit is reached. encoding/xml keeps
// buffering a text token until it sees the closing tag, so a limit reached by running out of
// input bytes must surface as that byte-count error even though ReadByte's own error is
// further decorated by the decoder: the caller checks exhausted rather than the wrapped error.
type xmltvTokenReader struct {
	*bufio.Reader
	remaining int
	exhausted bool
	limitErr  error
}

func (r *xmltvTokenReader) ReadByte() (byte, error) {
	if r.remaining == 0 {
		r.exhausted = true
		return 0, r.limitErr
	}
	if r.remaining > 0 {
		r.remaining--
	}
	return r.Reader.ReadByte()
}

func (dec *xmltvDecoder) nextToken(limit int, limitErr error) (xml.Token, error) {
	input := dec.input
	input.remaining = limit
	input.limitErr = limitErr
	token, err := dec.dec.Token()
	if dec.input != input {
		// The converter may still read from the previous input. The new
		// wrapper now owns the token budget.
		input.remaining = -1
	}
	// encoding/xml can return partial text or a syntax error at the limit.
	if input.exhausted {
		return nil, limitErr
	}
	return token, err
}

// skipElement consumes the rest of an open element under the structural limits.
func (dec *xmltvDecoder) skipElement(limit int) error {
	for depth := 1; depth > 0; {
		token, err := dec.nextToken(limit, errXMLTVTokenTooLarge)
		if err != nil {
			return err
		}
		switch token.(type) {
		case xml.StartElement:
			depth++
			if depth > maxXMLTVSkipDepth {
				return errXMLTVElementTooDeep
			}
		case xml.EndElement:
			depth--
		}
	}
	return nil
}

func decodeXMLTV(r io.Reader) (*xmltvBuilder, error) {
	builder := newXMLTVBuilder()
	dec := xmltvDecoder{input: &xmltvTokenReader{Reader: bufio.NewReader(r)}}
	dec.dec = xml.NewDecoder(dec.input)
	dec.dec.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		converted, err := xmltvCharsetReader(label, input)
		if err != nil {
			return nil, err
		}
		// The converter may still read from the original wrapper, so install
		// a new wrapper around it instead of replacing the original reader.
		dec.input = &xmltvTokenReader{Reader: bufio.NewReader(converted)}
		dec.dec.CharsetReader = nil
		return dec.input, nil
	}
	var root, closed bool
	for {
		token, err := dec.nextToken(maxXMLTVTokenBytes, errXMLTVTokenTooLarge)
		if errors.Is(err, io.EOF) {
			if !closed {
				return nil, errors.New("missing or unclosed XMLTV root")
			}
			return builder, nil
		}
		if err != nil {
			return nil, err
		}
		switch token := token.(type) {
		case xml.StartElement:
			if !root {
				if token.Name.Local != "tv" {
					return nil, errors.New("expected XMLTV tv root")
				}
				root = true
				continue
			}
			if closed {
				return nil, errors.New("element after XMLTV root")
			}
			switch token.Name.Local {
			case "channel":
				if err := dec.channel(&token, builder); err != nil {
					return nil, err
				}
			case "programme":
				start, stop, channelID, title, desc, err := dec.programme(&token, builder.descriptionLimit())
				if err != nil {
					return nil, err
				}
				if err := builder.addProgramme(start, stop, channelID, title, desc); err != nil {
					return nil, err
				}
			default:
				if err := dec.skipElement(maxXMLTVTokenBytes); err != nil {
					return nil, err
				}
			}
		case xml.EndElement:
			closed = true
		case xml.CharData:
			if !root || closed {
				text := bytes.TrimPrefix(bytes.TrimSpace(token), []byte("\ufeff"))
				if len(bytes.TrimSpace(text)) != 0 {
					return nil, errors.New("character data outside XMLTV root")
				}
			}
		}
	}
}

// channel consumes one <channel> element and incrementally registers its id and
// direct <display-name> children on builder so oversized channels fail before
// unbounded slice or text buffering.
func (dec *xmltvDecoder) channel(start *xml.StartElement, builder *xmltvBuilder) error {
	id := xmltvAttr(start, "id")
	if err := builder.addChannel(id, nil); err != nil {
		return err
	}
	var singleName [1]string
	for {
		token, err := dec.nextToken(maxXMLTVTokenBytes, errXMLTVTokenTooLarge)
		if err != nil {
			return err
		}
		switch token := token.(type) {
		case xml.StartElement:
			if token.Name.Local != "display-name" {
				if err := dec.skipElement(maxXMLTVTokenBytes); err != nil {
					return err
				}
				continue
			}
			remaining := builder.remainingChannelTextBytes()
			value, err := dec.elementTextLimited(remaining)
			if err != nil {
				return err
			}
			if id != "" {
				singleName[0] = value
				if err := builder.addChannel(id, singleName[:]); err != nil {
					return err
				}
			}
		case xml.EndElement:
			return nil
		}
	}
}

// programme consumes one <programme> element and returns its timing attributes
// plus the first non-empty trimmed <title> and <desc> texts.
func (dec *xmltvDecoder) programme(start *xml.StartElement, descLimit int) (startRaw, stopRaw, channelID, title, desc string, err error) {
	for _, attr := range start.Attr {
		switch attr.Name.Local {
		case "start":
			startRaw = attr.Value
		case "stop":
			stopRaw = attr.Value
		case "channel":
			channelID = attr.Value
		}
	}
	titleLimit := maxProgrammeTitleBytes
	for {
		token, err := dec.nextToken(maxXMLTVTokenBytes, errXMLTVTokenTooLarge)
		if err != nil {
			return "", "", "", "", "", err
		}
		switch token := token.(type) {
		case xml.StartElement:
			switch token.Name.Local {
			case "title":
				value, err := dec.elementText(titleLimit)
				if err != nil {
					return "", "", "", "", "", err
				}
				if value != "" {
					title, titleLimit = value, 0
				}
			case "desc":
				value, err := dec.elementText(descLimit)
				if err != nil {
					return "", "", "", "", "", err
				}
				if value != "" {
					desc, descLimit = value, 0
				}
			default:
				if err := dec.skipElement(maxXMLTVTokenBytes); err != nil {
					return "", "", "", "", "", err
				}
			}
		case xml.EndElement:
			return startRaw, stopRaw, channelID, title, desc, nil
		}
	}
}

// elementText consumes the element after its start tag and returns the text
// directly inside it, truncated to maxBytes at a UTF-8 boundary and trimmed.
// A zero maxBytes validates the field without retaining its text. Nested
// elements are skipped, matching how encoding/xml fills a string field.
//
// The raw token limit bounds decoder allocations. The decoded text limit
// also covers fields whose text is spread across multiple tokens.
func (dec *xmltvDecoder) elementText(maxBytes int) (string, error) {
	dec.buf.Reset()
	total := 0
	for {
		// Allow the CDATA delimiters in addition to a full text token.
		token, err := dec.nextToken(maxProgrammeTextSkipBytes+len("<![CDATA[]]>"), errProgrammeTextTooLarge)
		if err != nil {
			return "", err
		}
		switch token := token.(type) {
		case xml.CharData:
			if len(token) > maxProgrammeTextSkipBytes-total {
				return "", errProgrammeTextTooLarge
			}
			total += len(token)
			if room := maxBytes - dec.buf.Len(); room > 0 {
				// Keep enough lookahead to find the boundary at the cap.
				if limit := room + utf8.UTFMax - 1; len(token) > limit {
					token = token[:limit]
				}
				dec.buf.Write(token)
			}
		case xml.StartElement:
			if err := dec.skipElement(maxXMLTVTokenBytes); err != nil {
				return "", err
			}
		case xml.EndElement:
			return dec.takeText(cutUTF8(dec.buf.Bytes(), maxBytes)), nil
		}
	}
}

// cutUTF8 returns the longest prefix of s that is at most max bytes and ends on
// a UTF-8 rune boundary. The byte at max is available when a cut is needed.
func cutUTF8(s []byte, max int) []byte {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func (dec *xmltvDecoder) takeText(text []byte) string {
	value := string(bytes.TrimSpace(text))
	if dec.buf.Cap() > 64<<10 {
		// A large description or alias should not pin scratch space for the
		// rest of the feed.
		dec.buf = bytes.Buffer{}
	}
	return value
}

// elementTextLimited consumes the element after its start tag while rejecting
// text payloads whose total buffered size exceeds maxBytes.
//
// The raw input is armed for the same budget: gzip amplifies XML text hundreds of
// times, so an unbounded token read would let a few KiB of compressed
// <display-name> grow encoding/xml's token buffer to hundreds of MiB before the
// decoded-size check below ever runs. The headroom covers entity references,
// CDATA delimiters and the nested elements skipped inside the field; it is
// capped so a caller asking for the whole remaining channel budget still stops
// well before the decoder can buffer the stream's documented maximum.
func (dec *xmltvDecoder) elementTextLimited(maxBytes int64) (string, error) {
	dec.buf.Reset()
	endOffset := dec.dec.InputOffset() + min(maxBytes, maxParsedChannelTextBytes) + maxXMLTVElementTextHeadroom
	depth := 0
	for {
		remaining := endOffset - dec.dec.InputOffset()
		if remaining < 0 {
			return "", errChannelMetadataTooLarge
		}
		limitErr := errChannelMetadataTooLarge
		if depth > 0 && remaining > maxXMLTVTokenBytes {
			remaining = maxXMLTVTokenBytes
			limitErr = errXMLTVTokenTooLarge
		}
		token, err := dec.nextToken(int(remaining), limitErr)
		if err != nil {
			return "", err
		}
		switch token := token.(type) {
		case xml.CharData:
			if depth > 0 {
				continue
			}
			if int64(len(token)) > maxBytes-int64(dec.buf.Len()) {
				return "", errChannelMetadataTooLarge
			}
			dec.buf.Write(token)
		case xml.StartElement:
			depth++
			if depth > maxXMLTVSkipDepth {
				return "", errXMLTVElementTooDeep
			}
		case xml.EndElement:
			if depth == 0 {
				return dec.takeText(dec.buf.Bytes()), nil
			}
			depth--
		}
	}
}

// xmltvAttr returns the value of the attribute named name. XMLTV timestamps and
// channel ids appear as attributes on every record.
func xmltvAttr(start *xml.StartElement, name string) string {
	value := ""
	for _, attr := range start.Attr {
		if attr.Name.Local == name {
			value = attr.Value
		}
	}
	return value
}

type xmltvBuilder struct {
	guide            Guide
	channels         map[string]int
	implicitChannels int
	descriptionBytes int
	programmeCount   int
	aliasCount       int
	channelTextBytes int64
	channelErr       error
	maxChannels      int
	maxAliases       int
	maxChannelBytes  int64
}

func newXMLTVBuilder() *xmltvBuilder {
	return &xmltvBuilder{
		guide: Guide{
			Format: formatXMLTV, ProgramsByChannel: make(map[string][]Programme),
		},
		channels:        make(map[string]int),
		maxChannels:     maxParsedChannels,
		maxAliases:      maxParsedChannelAliases,
		maxChannelBytes: maxParsedChannelTextBytes,
	}
}

func (b *xmltvBuilder) remainingChannelTextBytes() int64 {
	limit := b.maxChannelBytes
	if limit <= 0 {
		limit = maxParsedChannelTextBytes
	}
	rem := limit - b.channelTextBytes
	if rem < 0 {
		return 0
	}
	return rem
}

// reserveChannelID charges each distinct ID once, across declarations and programmes.
func (b *xmltvBuilder) reserveChannelID(id string) error {
	limit := b.maxChannels
	if limit <= 0 {
		limit = maxParsedChannels
	}
	switch {
	case len(b.channels)+b.implicitChannels >= limit:
		b.channelErr = errTooManyChannels
	case len(id) > maxXMLTVChannelIDBytes || int64(len(id)) > b.remainingChannelTextBytes():
		b.channelErr = errChannelMetadataTooLarge
	default:
		b.channelTextBytes += int64(len(id))
	}
	return b.channelErr
}

func (b *xmltvBuilder) addChannel(id string, names []string) error {
	if b.channelErr != nil {
		return b.channelErr
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	maxAl := b.maxAliases
	if maxAl <= 0 {
		maxAl = maxParsedChannelAliases
	}
	i, ok := b.channels[id]
	if !ok {
		if programmes := b.guide.ProgramsByChannel[id]; len(programmes) > 0 {
			id = programmes[0].ChannelID
			b.implicitChannels--
		} else {
			if err := b.reserveChannelID(id); err != nil {
				return err
			}
			id = strings.Clone(id)
		}
		i = len(b.guide.Channels)
		b.channels[id] = i
		b.guide.Channels = append(b.guide.Channels, Channel{ID: id})
	}
	channel := &b.guide.Channels[i]
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			if b.aliasCount >= maxAl {
				b.channelErr = errTooManyChannelAliases
				return b.channelErr
			}
			if int64(len(name)) > b.remainingChannelTextBytes() {
				b.channelErr = errChannelMetadataTooLarge
				return b.channelErr
			}
			b.aliasCount++
			b.channelTextBytes += int64(len(name))
			channel.Names = append(channel.Names, name)
		}
	}
	return nil
}

func (b *xmltvBuilder) descriptionLimit() int {
	return min(maxProgrammeDescBytes, maxGuideDescriptionBytes-b.descriptionBytes)
}

func (b *xmltvBuilder) addProgramme(startRaw, stopRaw, channelID, title, desc string) error {
	if b.channelErr != nil {
		return b.channelErr
	}
	channelID = strings.TrimSpace(channelID)
	if channelID == "" {
		return nil
	}
	startValue := strings.TrimSpace(startRaw)
	stopValue := strings.TrimSpace(stopRaw)
	start, ok := parseXMLTVTime(startValue)
	if !ok {
		return nil
	}
	var stop time.Time
	if stopValue != "" {
		stop, ok = parseXMLTVTimestamp(stopValue, true)
		if !ok || stop.Before(start) {
			return nil
		}
	}
	if b.programmeCount >= maxParsedProgrammes {
		return errTooManyProgrammes
	}
	programmes := b.guide.ProgramsByChannel[channelID]
	switch i, declared := b.channels[channelID]; {
	case declared:
		channelID = b.guide.Channels[i].ID
	case len(programmes) > 0:
		channelID = programmes[0].ChannelID
	default:
		if err := b.reserveChannelID(channelID); err != nil {
			return err
		}
		channelID = strings.Clone(channelID)
		b.implicitChannels++
	}
	// A trimmed substring could otherwise retain all of the attribute's padding.
	if len(startValue) != len(startRaw) {
		startValue = strings.Clone(startValue)
	}
	if len(stopValue) != len(stopRaw) {
		stopValue = strings.Clone(stopValue)
	}
	if limit := b.descriptionLimit(); len(desc) > limit {
		end := limit
		for end > 0 && !utf8.RuneStart(desc[end]) {
			end--
		}
		desc = strings.Clone(desc[:end])
	}
	b.descriptionBytes += len(desc)
	b.programmeCount++
	b.guide.ProgramsByChannel[channelID] = append(programmes, Programme{
		StartRaw: startValue, StopRaw: stopValue, Start: start, Stop: stop, ChannelID: channelID,
		Title: title, Desc: desc,
	})
	return nil
}

func (b *xmltvBuilder) finish(started time.Time) *Guide {
	for id, programs := range b.guide.ProgramsByChannel {
		sortProgrammes(programs)
		if i, ok := b.channels[id]; ok && len(b.guide.Channels[i].Names) > 0 {
			name := b.guide.Channels[i].Names[0]
			for j := range programs {
				programs[j].ChannelName = name
			}
		}
	}
	b.guide.descriptionBytes = b.descriptionBytes
	b.guide.LoadedAt = time.Now()
	b.guide.LoadDuration = b.guide.LoadedAt.Sub(started)
	return &b.guide
}

// xmltvNamedZoneOffsets maps the abbreviations seen in XMLTV feeds to their
// fixed UTC offset in seconds.
var xmltvNamedZoneOffsets = map[string]int{
	"UTC":  0,
	"GMT":  0,
	"Z":    0,
	"BST":  1 * 3600,
	"CET":  1 * 3600,
	"CEST": 2 * 3600,
	"EET":  2 * 3600,
	"EEST": 3 * 3600,
	"MSK":  3 * 3600,
	"IST":  5*3600 + 30*60,
	"CST":  8 * 3600, // China Standard Time
	"ICT":  7 * 3600,
	"WIB":  7 * 3600,
	"AEST": 10 * 3600,
	"HKT":  8 * 3600,
	"SGT":  8 * 3600,
	"JST":  9 * 3600,
	"KST":  9 * 3600,
	"EST":  -5 * 3600,
	"EDT":  -4 * 3600,
	"CDT":  -5 * 3600,
	"MST":  -7 * 3600,
	"MDT":  -6 * 3600,
	"PST":  -8 * 3600,
	"PDT":  -7 * 3600,
}

// xmltvOffsetSeconds validates an XMLTV numeric offset (±HH, ±HHMM or
// ±HH:MM) and returns its offset in seconds. Hours must be 00..23 and minutes
// 00..59, so malformed offsets such as +2400 or +0060 are rejected instead of
// silently shifting the programme to another day.
func xmltvOffsetSeconds(zone string) (int, bool) {
	if len(zone) < 2 {
		return 0, false
	}
	sign := zone[0]
	if sign != '+' && sign != '-' {
		return 0, false
	}
	digits := zone[1:]
	if len(digits) == 5 && digits[2] == ':' {
		digits = digits[:2] + digits[3:]
	}
	if len(digits) != 2 && len(digits) != 4 {
		return 0, false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, false
		}
	}
	hour := int(digits[0]-'0')*10 + int(digits[1]-'0')
	minute := 0
	if len(digits) == 4 {
		minute = int(digits[2]-'0')*10 + int(digits[3]-'0')
	}
	if hour > 23 || minute > 59 {
		return 0, false
	}
	offset := hour*3600 + minute*60
	if sign == '-' {
		offset = -offset
	}
	return offset, true
}

// xmltvZoneCache is indexed by offset minutes + 24h and hands out one cached
// *time.Location per numeric offset, so parsing a guide does not allocate a
// location for every programme.
const xmltvZoneCacheSize = 2 * 24 * 60

var xmltvZoneCache [xmltvZoneCacheSize]atomic.Pointer[time.Location]

func xmltvFixedZone(offsetSeconds int) *time.Location {
	index := offsetSeconds/60 + 24*60
	if offsetSeconds%60 != 0 || index < 0 || index >= len(xmltvZoneCache) {
		return time.FixedZone("", offsetSeconds)
	}
	if loc := xmltvZoneCache[index].Load(); loc != nil {
		return loc
	}
	loc := time.FixedZone("", offsetSeconds)
	xmltvZoneCache[index].Store(loc)
	return loc
}

// xmltvIsLeap mirrors time.isLeap so day validation matches time.Parse for
// years such as 0000, 1900 and 2000.
func xmltvIsLeap(year int) bool {
	return year%4 == 0 && (year%100 != 0 || year%400 == 0)
}

func xmltvDaysIn(month int, year int) int {
	switch month {
	case 4, 6, 9, 11:
		return 30
	case 2:
		if xmltvIsLeap(year) {
			return 29
		}
		return 28
	default:
		return 31
	}
}

// parseXMLTVTime parses compact XMLTV timestamps and RFC3339. The compact form
// accepts optional minutes, seconds, fractions and numeric or named zones.
func parseXMLTVTime(value string) (time.Time, bool) {
	return parseXMLTVTimestamp(value, false)
}

func parseXMLTVTimestamp(value string, allowMidnightRollover bool) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if len(value) > maxXMLTVTimestampBytes {
		return time.Time{}, false
	}
	if len(value) >= len("2006-01-02T15:04:05Z") && value[4] == '-' {
		if point := strings.IndexAny(value, ".,"); point >= 0 {
			if digits := strings.IndexAny(value[point+1:], "Z+-"); digits > maxXMLTVFractionDigits {
				return time.Time{}, false
			}
		}
		t, err := time.Parse(time.RFC3339Nano, value)
		return t, err == nil
	}
	end := 0
	for end < len(value) && value[end] >= '0' && value[end] <= '9' {
		end++
	}
	if end != 10 && end != 12 && end != 14 {
		return time.Time{}, false
	}
	year := int(value[0]-'0')*1000 + int(value[1]-'0')*100 + int(value[2]-'0')*10 + int(value[3]-'0')
	month := int(value[4]-'0')*10 + int(value[5]-'0')
	day := int(value[6]-'0')*10 + int(value[7]-'0')
	hour := int(value[8]-'0')*10 + int(value[9]-'0')
	minute, second, nanos := 0, 0, 0
	if end >= 12 {
		minute = int(value[10]-'0')*10 + int(value[11]-'0')
	}
	if end == 14 {
		second = int(value[12]-'0')*10 + int(value[13]-'0')
		if end < len(value) && value[end] == '.' {
			end++
			digits := end
			scale := 100_000_000
			for end < len(value) && value[end] >= '0' && value[end] <= '9' {
				if end-digits == maxXMLTVFractionDigits {
					return time.Time{}, false
				}
				nanos += int(value[end]-'0') * scale
				scale /= 10
				end++
			}
			if end == digits {
				return time.Time{}, false
			}
		}
	}
	midnight := allowMidnightRollover && hour == 24 && minute == 0 && second == 0 && nanos == 0
	if month < 1 || month > 12 || day < 1 || day > xmltvDaysIn(month, year) ||
		(hour > 23 && !midnight) || minute > 59 || second > 59 {
		return time.Time{}, false
	}
	zone := strings.TrimSpace(value[end:])
	if zone == "" {
		return time.Date(year, time.Month(month), day, hour, minute, second, nanos, time.UTC), true
	}
	offset := 0
	if zone[0] == '+' || zone[0] == '-' {
		var ok bool
		offset, ok = xmltvOffsetSeconds(zone)
		if !ok {
			return time.Time{}, false
		}
	} else {
		// Only known abbreviations resolve; arbitrary text must not silently
		// fall back to UTC.
		seconds, known := xmltvNamedZoneOffsets[strings.ToUpper(zone)]
		if !known {
			return time.Time{}, false
		}
		offset = seconds
	}
	t := time.Date(year, time.Month(month), day, hour, minute, second, nanos, xmltvFixedZone(offset))
	// time.Parse prefers time.Local when the numeric offset matches the local
	// zone at that instant; mirror it so Location and zone names stay identical.
	if _, localOffset := t.In(time.Local).Zone(); localOffset == offset {
		t = t.In(time.Local)
	}
	return t, true
}
