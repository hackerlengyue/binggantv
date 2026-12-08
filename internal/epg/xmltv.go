package epg

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"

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

// xmltvScanner is a fast, allocation-minimizing streaming XMLTV parser.
// It scans a reusable 32 KiB buffer directly with SIMD byte searches while
// enforcing XML 1.0 well-formedness, charset declarations, and every XMLTV
// token, depth, and text budget.
type xmltvScanner struct {
	r               io.Reader
	buf             []byte
	pos             int
	end             int
	eof             bool
	offset          int64
	charsetSwitched bool

	tokBuf     []byte
	textBuf    []byte
	decBuf     []byte
	entBuf     []byte
	startRaw   []byte
	stopRaw    []byte
	chanIDBuf  []byte
	tagNameBuf []byte
	tagOffs    []int
	arena      xmltvStringArena
}

// xmltvStringArena packs small write-once strings retained in a Guide into
// 64 KiB backing slabs, eliminating hundreds of thousands of per-field mallocgc
// calls during large XMLTV parses.
type xmltvStringArena struct {
	buf []byte
}

func (a *xmltvStringArena) intern(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	if len(b) > 1024 {
		return string(b)
	}
	if cap(a.buf)-len(a.buf) < len(b) {
		a.buf = make([]byte, 0, 64<<10)
	}
	off := len(a.buf)
	a.buf = append(a.buf, b...)
	return unsafe.String(&a.buf[off], len(b))
}

func newXMLTVScanner(r io.Reader) *xmltvScanner {
	return &xmltvScanner{
		r:       r,
		buf:     make([]byte, xmltvBufferSize),
		tagOffs: make([]int, 0, 16),
	}
}

func (s *xmltvScanner) fill() error {
	if s.eof {
		return io.EOF
	}
	if s.pos < s.end {
		n := copy(s.buf, s.buf[s.pos:s.end])
		s.pos = 0
		s.end = n
	} else {
		s.pos = 0
		s.end = 0
	}
	if s.end == len(s.buf) {
		return nil
	}
	for {
		n, err := s.r.Read(s.buf[s.end:])
		if n > 0 {
			s.end += n
			return nil
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.eof = true
			}
			return err
		}
	}
}

func (s *xmltvScanner) ensure(n int) error {
	for s.end-s.pos < n {
		if err := s.fill(); err != nil {
			return err
		}
	}
	return nil
}

func (s *xmltvScanner) peekByte() (byte, error) {
	if s.pos < s.end {
		return s.buf[s.pos], nil
	}
	if err := s.fill(); err != nil {
		return 0, err
	}
	return s.buf[s.pos], nil
}

func (s *xmltvScanner) advance(n int) {
	s.pos += n
	s.offset += int64(n)
}

func (s *xmltvScanner) switchCharset(label string) error {
	if s.charsetSwitched {
		return nil
	}
	s.charsetSwitched = true
	lower := strings.ToLower(strings.TrimSpace(label))
	if lower == "" || lower == "utf-8" || lower == "utf8" || lower == "us-ascii" || lower == "ascii" {
		return nil
	}
	var next io.Reader = s.r
	if s.pos < s.end {
		rem := bytes.Clone(s.buf[s.pos:s.end])
		next = io.MultiReader(bytes.NewReader(rem), s.r)
	}
	converted, err := xmltvCharsetReader(label, next)
	if err != nil {
		return err
	}
	s.r = converted
	s.pos = 0
	s.end = 0
	s.eof = false
	return nil
}

func (s *xmltvScanner) pushTag(name []byte) {
	s.tagOffs = append(s.tagOffs, len(s.tagNameBuf))
	s.tagNameBuf = append(s.tagNameBuf, name...)
}

func (s *xmltvScanner) popTag(name []byte) bool {
	if len(s.tagOffs) == 0 {
		return false
	}
	off := s.tagOffs[len(s.tagOffs)-1]
	if !bytes.Equal(s.tagNameBuf[off:], name) {
		return false
	}
	s.tagNameBuf = s.tagNameBuf[:off]
	s.tagOffs = s.tagOffs[:len(s.tagOffs)-1]
	return true
}

func isXMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func isValidXMLNameStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == ':' || b >= 0x80
}

func isValidXMLNameChar(b byte) bool {
	return isValidXMLNameStart(b) || (b >= '0' && b <= '9') || b == '-' || b == '.'
}

func isValidXMLName(name []byte) bool {
	if len(name) == 0 || !isValidXMLNameStart(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		if !isValidXMLNameChar(name[i]) {
			return false
		}
	}
	return true
}

func xmlLocalNameBytes(name []byte) []byte {
	if idx := bytes.LastIndexByte(name, ':'); idx >= 0 {
		return name[idx+1:]
	}
	return name
}

func isValidXMLRune(r rune) bool {
	return r == 0x09 || r == 0x0A || r == 0x0D ||
		(r >= 0x20 && r <= 0xD7FF) ||
		(r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}

func decodeXMLEntity(src []byte, dst []byte) ([]byte, int, error) {
	// src[0] == '&'
	semi := bytes.IndexByte(src[1:], ';')
	if semi <= 0 {
		return nil, 0, errors.New("XML syntax error: invalid entity reference")
	}
	ent := src[1 : 1+semi]
	consumed := semi + 2
	switch {
	case bytes.Equal(ent, []byte("amp")):
		return append(dst, '&'), consumed, nil
	case bytes.Equal(ent, []byte("lt")):
		return append(dst, '<'), consumed, nil
	case bytes.Equal(ent, []byte("gt")):
		return append(dst, '>'), consumed, nil
	case bytes.Equal(ent, []byte("quot")):
		return append(dst, '"'), consumed, nil
	case bytes.Equal(ent, []byte("apos")):
		return append(dst, '\''), consumed, nil
	case ent[0] == '#':
		if len(ent) < 2 {
			return nil, 0, errors.New("XML syntax error: empty character reference")
		}
		var v rune
		if ent[1] == 'x' || ent[1] == 'X' {
			digits := ent[2:]
			if len(digits) == 0 {
				return nil, 0, errors.New("XML syntax error: empty hex character reference")
			}
			for _, c := range digits {
				var d rune
				switch {
				case c >= '0' && c <= '9':
					d = rune(c - '0')
				case c >= 'a' && c <= 'f':
					d = rune(c-'a') + 10
				case c >= 'A' && c <= 'F':
					d = rune(c-'A') + 10
				default:
					return nil, 0, errors.New("XML syntax error: invalid character reference")
				}
				if v <= utf8.MaxRune {
					v = v*16 + d
				}
			}
		} else {
			digits := ent[1:]
			for _, c := range digits {
				if c < '0' || c > '9' {
					return nil, 0, errors.New("XML syntax error: invalid character reference")
				}
				if v <= utf8.MaxRune {
					v = v*10 + rune(c-'0')
				}
			}
		}
		if !isValidXMLRune(v) {
			return nil, 0, errors.New("XML syntax error: invalid character reference")
		}
		return utf8.AppendRune(dst, v), consumed, nil
	default:
		return nil, 0, errors.New("XML syntax error: unknown entity")
	}
}

func (s *xmltvScanner) resetEntBuf() {
	if cap(s.entBuf) > 4096 {
		s.entBuf = nil
	} else {
		s.entBuf = s.entBuf[:0]
	}
}

// feedPendingEntity feeds chunk into an entity reference split across buffer
// boundaries (s.entBuf starts with '&'). It returns (decoded, adv, complete, err).
// When complete is false, the entire chunk was absorbed into s.entBuf and the
// caller should advance by len(chunk) and continue reading.
func (s *xmltvScanner) feedPendingEntity(chunk []byte) ([]byte, int, bool, error) {
	semi := bytes.IndexByte(chunk, ';')
	if semi < 0 {
		if bytes.IndexByte(chunk, '&') >= 0 {
			return nil, 0, false, errors.New("XML syntax error: invalid entity reference")
		}
		s.entBuf = append(s.entBuf, chunk...)
		return nil, len(chunk), false, nil
	}
	if bytes.IndexByte(chunk[:semi], '&') >= 0 {
		return nil, 0, false, errors.New("XML syntax error: invalid entity reference")
	}
	s.entBuf = append(s.entBuf, chunk[:semi+1]...)
	decoded, n, err := decodeXMLEntity(s.entBuf, s.decBuf[:0])
	if err != nil || n != len(s.entBuf) {
		s.resetEntBuf()
		if err != nil {
			return nil, 0, false, err
		}
		return nil, 0, false, errors.New("XML syntax error: invalid entity reference")
	}
	s.decBuf = decoded
	s.resetEntBuf()
	return decoded, semi + 1, true, nil
}

func decodeXMLBytes(src, dst []byte) ([]byte, error) {
	if bytes.IndexByte(src, '&') < 0 && bytes.IndexByte(src, '\r') < 0 {
		return append(dst, src...), nil
	}
	for i := 0; i < len(src); {
		b := src[i]
		if b == '&' {
			var n int
			var err error
			dst, n, err = decodeXMLEntity(src[i:], dst)
			if err != nil {
				return nil, err
			}
			i += n
			continue
		}
		if b == '\r' {
			dst = append(dst, '\n')
			if i+1 < len(src) && src[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
			continue
		}
		start := i
		i++
		for i < len(src) && src[i] != '&' && src[i] != '\r' {
			i++
		}
		dst = append(dst, src[start:i]...)
	}
	return dst, nil
}

// skipDelim consumes bytes until delim is matched and consumed, enforcing that
// total bytes (including alreadyConsumed) do not exceed limit.
func (s *xmltvScanner) skipDelim(delim []byte, alreadyConsumed, limit int, limitErr error) error {
	consumed := alreadyConsumed
	d0 := delim[0]
	dlen := len(delim)
	for {
		if consumed > limit {
			return limitErr
		}
		avail := s.buf[s.pos:s.end]
		if len(avail) < dlen {
			if err := s.ensure(dlen); err != nil {
				if errors.Is(err, io.EOF) {
					return errors.New("XML syntax error: unexpected EOF")
				}
				return err
			}
			avail = s.buf[s.pos:s.end]
		}
		idx := bytes.IndexByte(avail, d0)
		if idx < 0 {
			n := len(avail)
			if consumed+n > limit {
				return limitErr
			}
			s.advance(n)
			consumed += n
			continue
		}
		if idx+dlen > len(avail) {
			if idx > 0 {
				if consumed+idx > limit {
					return limitErr
				}
				s.advance(idx)
				consumed += idx
			}
			if err := s.ensure(dlen); err != nil {
				if errors.Is(err, io.EOF) {
					return errors.New("XML syntax error: unexpected EOF")
				}
				return err
			}
			continue
		}
		if bytes.Equal(avail[idx:idx+dlen], delim) {
			n := idx + dlen
			if consumed+n > limit {
				return limitErr
			}
			s.advance(n)
			return nil
		}
		n := idx + 1
		if consumed+n > limit {
			return limitErr
		}
		s.advance(n)
		consumed += n
	}
}

// readDelim reads bytes up to delim (consuming delim) into s.tokBuf and returns
// the slice before delim, enforcing total raw bytes <= limit.
func (s *xmltvScanner) readDelim(delim []byte, alreadyConsumed, limit int, limitErr error) ([]byte, error) {
	s.tokBuf = s.tokBuf[:0]
	consumed := alreadyConsumed
	d0 := delim[0]
	dlen := len(delim)
	for {
		if consumed > limit {
			return nil, limitErr
		}
		avail := s.buf[s.pos:s.end]
		if len(avail) < dlen {
			if err := s.ensure(dlen); err != nil {
				if errors.Is(err, io.EOF) {
					return nil, errors.New("XML syntax error: unexpected EOF")
				}
				return nil, err
			}
			avail = s.buf[s.pos:s.end]
		}
		idx := bytes.IndexByte(avail, d0)
		if idx < 0 {
			n := len(avail)
			if consumed+n > limit {
				return nil, limitErr
			}
			s.tokBuf = append(s.tokBuf, avail...)
			s.advance(n)
			consumed += n
			continue
		}
		if idx+dlen > len(avail) {
			if idx > 0 {
				if consumed+idx > limit {
					return nil, limitErr
				}
				s.tokBuf = append(s.tokBuf, avail[:idx]...)
				s.advance(idx)
				consumed += idx
			}
			if err := s.ensure(dlen); err != nil {
				if errors.Is(err, io.EOF) {
					return nil, errors.New("XML syntax error: unexpected EOF")
				}
				return nil, err
			}
			continue
		}
		if bytes.Equal(avail[idx:idx+dlen], delim) {
			n := idx + dlen
			if consumed+n > limit {
				return nil, limitErr
			}
			if len(s.tokBuf) == 0 {
				out := avail[:idx]
				s.advance(n)
				return out, nil
			}
			s.tokBuf = append(s.tokBuf, avail[:idx]...)
			s.advance(n)
			return s.tokBuf, nil
		}
		n := idx + 1
		if consumed+n > limit {
			return nil, limitErr
		}
		s.tokBuf = append(s.tokBuf, avail[:n]...)
		s.advance(n)
		consumed += n
	}
}

// skipDoctype consumes a <!DOCTYPE ...> or <!...> directive after "<!".
func (s *xmltvScanner) skipDoctype(limit int, limitErr error) error {
	consumed := 2
	var quote byte
	brackets := 0
	for {
		if consumed > limit {
			return limitErr
		}
		b, err := s.peekByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("XML syntax error: unclosed directive")
			}
			return err
		}
		s.advance(1)
		consumed++
		if quote != 0 {
			if b == quote {
				quote = 0
			}
			continue
		}
		switch b {
		case '"', '\'':
			quote = b
		case '<':
			next, pErr := s.peekByte()
			if pErr == nil {
				if next == '!' {
					if eErr := s.ensure(3); eErr == nil && s.end-s.pos >= 3 && bytes.HasPrefix(s.buf[s.pos:s.end], []byte("!--")) {
						s.advance(3)
						consumed += 3
						before := s.offset
						if dErr := s.skipDelim([]byte("-->"), consumed, limit, limitErr); dErr != nil {
							return dErr
						}
						consumed += int(s.offset - before)
						continue
					}
				} else if next == '?' {
					s.advance(1)
					consumed++
					before := s.offset
					if dErr := s.skipDelim([]byte("?>"), consumed, limit, limitErr); dErr != nil {
						return dErr
					}
					consumed += int(s.offset - before)
					continue
				}
			}
		case '[':
			brackets++
		case ']':
			if brackets > 0 {
				brackets--
			}
		case '>':
			if brackets == 0 {
				return nil
			}
		}
	}
}

// readRawTag consumes a tag body after '<' through its closing '>' and returns
// the inner bytes (without '<' and '>'). Fast-paths tags within s.buf with zero copies.
func (s *xmltvScanner) readRawTag(limit int, limitErr error) ([]byte, error) {
	if limit < 2 {
		return nil, limitErr
	}
	// Fast path: scan within current buffer slice.
	avail := s.buf[s.pos:s.end]
	var quote byte
	for i := 0; i < len(avail); i++ {
		if i+2 > limit {
			return nil, limitErr
		}
		c := avail[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			} else if c == '<' {
				return nil, errors.New("XML syntax error: unexpected < in attribute")
			}
			continue
		}
		switch c {
		case '>':
			s.advance(i + 1)
			return avail[:i], nil
		case '"', '\'':
			quote = c
		case '<':
			return nil, errors.New("XML syntax error: unexpected < in tag")
		}
	}

	// Slow path: tag spans buffer boundary.
	s.tokBuf = append(s.tokBuf[:0], avail...)
	consumed := 1 + len(avail)
	s.advance(len(avail))
	for {
		if err := s.fill(); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, errors.New("XML syntax error: unclosed tag")
			}
			return nil, err
		}
		avail = s.buf[s.pos:s.end]
		for i := 0; i < len(avail); i++ {
			if consumed+i+1 > limit {
				return nil, limitErr
			}
			c := avail[i]
			if quote != 0 {
				if c == quote {
					quote = 0
				} else if c == '<' {
					return nil, errors.New("XML syntax error: unexpected < in attribute")
				}
				continue
			}
			switch c {
			case '>':
				s.tokBuf = append(s.tokBuf, avail[:i]...)
				s.advance(i + 1)
				return s.tokBuf, nil
			case '"', '\'':
				quote = c
			case '<':
				return nil, errors.New("XML syntax error: unexpected < in tag")
			}
		}
		if consumed+len(avail) > limit {
			return nil, limitErr
		}
		s.tokBuf = append(s.tokBuf, avail...)
		consumed += len(avail)
		s.advance(len(avail))
	}
}

type xmltvAttrMode uint8

const (
	xmltvAttrNone xmltvAttrMode = iota
	xmltvAttrChannel
	xmltvAttrProgramme
)

// parseStartTag validates tag syntax and extracts requested attributes into the
// scanner's reusable buffers.
func (s *xmltvScanner) parseStartTag(tag []byte, mode xmltvAttrMode) (name []byte, selfClosing bool, err error) {
	if mode == xmltvAttrChannel {
		s.chanIDBuf = s.chanIDBuf[:0]
	} else if mode == xmltvAttrProgramme {
		s.startRaw = s.startRaw[:0]
		s.stopRaw = s.stopRaw[:0]
		s.chanIDBuf = s.chanIDBuf[:0]
	}
	n := len(tag)
	if n > 0 && tag[n-1] == '/' {
		selfClosing = true
		tag = tag[:n-1]
	}
	i := 0
	for i < len(tag) && !isXMLSpace(tag[i]) {
		i++
	}
	name = tag[:i]
	if !isValidXMLName(name) {
		return nil, false, errors.New("XML syntax error: invalid start tag name")
	}
	for i < len(tag) {
		wsStart := i
		for i < len(tag) && isXMLSpace(tag[i]) {
			i++
		}
		if i == len(tag) {
			break
		}
		if i == wsStart {
			return nil, false, errors.New("XML syntax error: missing whitespace between attributes")
		}
		attrStart := i
		for i < len(tag) && !isXMLSpace(tag[i]) && tag[i] != '=' {
			i++
		}
		attrName := tag[attrStart:i]
		if !isValidXMLName(attrName) {
			return nil, false, errors.New("XML syntax error: invalid attribute name")
		}
		for i < len(tag) && isXMLSpace(tag[i]) {
			i++
		}
		if i >= len(tag) || tag[i] != '=' {
			return nil, false, errors.New("XML syntax error: expected = after attribute name")
		}
		i++
		for i < len(tag) && isXMLSpace(tag[i]) {
			i++
		}
		if i >= len(tag) || (tag[i] != '"' && tag[i] != '\'') {
			return nil, false, errors.New("XML syntax error: expected quoted attribute value")
		}
		q := tag[i]
		i++
		valStart := i
		rel := bytes.IndexByte(tag[i:], q)
		if rel < 0 {
			return nil, false, errors.New("XML syntax error: unclosed attribute value")
		}
		rawVal := tag[valStart : i+rel]
		i += rel + 1

		var dst *[]byte
		switch mode {
		case xmltvAttrChannel:
			if bytes.Equal(xmlLocalNameBytes(attrName), []byte("id")) {
				dst = &s.chanIDBuf
			}
		case xmltvAttrProgramme:
			local := xmlLocalNameBytes(attrName)
			switch len(local) {
			case 4:
				if bytes.Equal(local, []byte("stop")) {
					dst = &s.stopRaw
				}
			case 5:
				if bytes.Equal(local, []byte("start")) {
					dst = &s.startRaw
				}
			case 7:
				if bytes.Equal(local, []byte("channel")) {
					dst = &s.chanIDBuf
				}
			}
		}
		if dst != nil {
			decoded, dErr := decodeXMLBytes(rawVal, (*dst)[:0])
			if dErr != nil {
				return nil, false, dErr
			}
			*dst = decoded
		} else if bytes.IndexByte(rawVal, '&') >= 0 {
			// Validate entities even in ignored attributes to match strict XML.
			if decoded, dErr := decodeXMLBytes(rawVal, s.decBuf[:0]); dErr != nil {
				return nil, false, dErr
			} else {
				s.decBuf = decoded
			}
		}
	}
	return name, selfClosing, nil
}

func parseEndTagName(tag []byte) ([]byte, error) {
	// tag starts after "</"
	i := 0
	for i < len(tag) && !isXMLSpace(tag[i]) {
		i++
	}
	name := tag[:i]
	if !isValidXMLName(name) {
		return nil, errors.New("XML syntax error: invalid end tag name")
	}
	for i < len(tag) {
		if !isXMLSpace(tag[i]) {
			return nil, errors.New("XML syntax error: unexpected text in end tag")
		}
		i++
	}
	return name, nil
}

// skipTextUntilLT consumes character data up to '<' (or EOF) while validating
// XML entities and enforcing raw token limit. If rejectNonSpace is true, any
// non-whitespace (after optional BOM) returns an error.
func (s *xmltvScanner) skipTextUntilLT(limit int, limitErr error, rejectNonSpace bool) error {
	consumed := 0
	bomAllowed := rejectNonSpace
	s.resetEntBuf()
	for {
		avail := s.buf[s.pos:s.end]
		if len(avail) == 0 {
			if err := s.fill(); err != nil {
				if errors.Is(err, io.EOF) {
					if len(s.entBuf) > 0 {
						s.resetEntBuf()
						return errors.New("XML syntax error: unterminated entity reference")
					}
					return nil
				}
				return err
			}
			avail = s.buf[s.pos:s.end]
		}
		lt := bytes.IndexByte(avail, '<')
		chunk := avail
		if lt >= 0 {
			chunk = avail[:lt]
		}
		if consumed+len(chunk) > limit {
			s.resetEntBuf()
			return limitErr
		}
		if len(chunk) > 0 {
			if len(s.entBuf) > 0 {
				_, adv, _, err := s.feedPendingEntity(chunk)
				if err != nil {
					s.resetEntBuf()
					return err
				}
				s.advance(adv)
				consumed += adv
				continue
			}
			if rejectNonSpace {
				check := chunk
				if bomAllowed {
					bomAllowed = false
					check = bytes.TrimPrefix(bytes.TrimLeftFunc(check, func(r rune) bool { return isXMLSpace(byte(r)) }), []byte("\xef\xbb\xbf"))
				}
				for _, b := range check {
					if !isXMLSpace(b) {
						return errors.New("character data outside XMLTV root")
					}
				}
			} else if bytes.IndexByte(chunk, '&') >= 0 {
				check := chunk
				if lt < 0 {
					if lastAmp := bytes.LastIndexByte(chunk, '&'); lastAmp >= 0 && bytes.IndexByte(chunk[lastAmp:], ';') < 0 {
						s.entBuf = append(s.entBuf[:0], chunk[lastAmp:]...)
						check = chunk[:lastAmp]
					}
				}
				if decoded, err := decodeXMLBytes(check, s.decBuf[:0]); err != nil {
					s.resetEntBuf()
					return err
				} else {
					s.decBuf = decoded
				}
			}
			s.advance(len(chunk))
			consumed += len(chunk)
		}
		if lt >= 0 {
			if len(s.entBuf) > 0 {
				s.resetEntBuf()
				return errors.New("XML syntax error: unterminated entity reference")
			}
			return nil
		}
	}
}

// skipMarkupAfterLT consumes one markup construct starting right after '<'.
// For start/end tags it updates depth and tag stack; returns (closedCurrent, err).
func (s *xmltvScanner) skipMarkupAfterLT(limit int, limitErr error) (isStart, isEnd, selfClosing bool, name []byte, err error) {
	b, err := s.peekByte()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return false, false, false, nil, errors.New("XML syntax error: unexpected EOF after <")
		}
		return false, false, false, nil, err
	}
	switch b {
	case '!':
		if err := s.ensure(2); err != nil && !errors.Is(err, io.EOF) {
			return false, false, false, nil, err
		}
		avail := s.buf[s.pos:s.end]
		if len(avail) >= 3 && avail[1] == '-' && avail[2] == '-' {
			s.advance(3)
			return false, false, false, nil, s.skipDelim([]byte("-->"), 4, limit, limitErr)
		}
		if len(avail) >= 2 && avail[1] == '-' {
			if err := s.ensure(3); err == nil {
				avail = s.buf[s.pos:s.end]
				if avail[1] == '-' && avail[2] == '-' {
					s.advance(3)
					return false, false, false, nil, s.skipDelim([]byte("-->"), 4, limit, limitErr)
				}
			}
		}
		if len(avail) >= 2 && avail[1] == '[' {
			if err := s.ensure(8); err == nil && bytes.HasPrefix(s.buf[s.pos:s.end], []byte("![CDATA[")) {
				s.advance(8)
				return false, false, false, nil, s.skipDelim([]byte("]]>"), 9, limit, limitErr)
			}
		}
		s.advance(1)
		return false, false, false, nil, s.skipDoctype(limit, limitErr)
	case '?':
		s.advance(1)
		return false, false, false, nil, s.skipDelim([]byte("?>"), 2, limit, limitErr)
	case '/':
		s.advance(1)
		raw, err := s.readRawTag(limit-1, limitErr)
		if err != nil {
			return false, false, false, nil, err
		}
		endName, err := parseEndTagName(raw)
		if err != nil {
			return false, false, false, nil, err
		}
		return false, true, false, endName, nil
	default:
		raw, err := s.readRawTag(limit, limitErr)
		if err != nil {
			return false, false, false, nil, err
		}
		startName, sc, err := s.parseStartTag(raw, xmltvAttrNone)
		if err != nil {
			return false, false, false, nil, err
		}
		return true, false, sc, startName, nil
	}
}

// skipElement consumes the rest of an open element (whose tag was already pushed
// onto the stack) under the structural token and depth limits.
func (s *xmltvScanner) skipElement(limit int) error {
	for depth := 1; depth > 0; {
		b, err := s.peekByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("XML syntax error: unexpected EOF")
			}
			return err
		}
		if b != '<' {
			if err := s.skipTextUntilLT(limit, errXMLTVTokenTooLarge, false); err != nil {
				return err
			}
			continue
		}
		s.advance(1)
		isStart, isEnd, selfClosing, name, err := s.skipMarkupAfterLT(limit, errXMLTVTokenTooLarge)
		if err != nil {
			return err
		}
		if isStart && !selfClosing {
			depth++
			if depth > maxXMLTVSkipDepth {
				return errXMLTVElementTooDeep
			}
			s.pushTag(name)
		} else if isEnd {
			if !s.popTag(name) {
				return errors.New("XML syntax error: mismatched end tag")
			}
			depth--
		}
	}
	return nil
}

func decodeXMLTV(r io.Reader) (*xmltvBuilder, error) {
	builder := newXMLTVBuilder()
	s := newXMLTVScanner(r)
	var root, closed bool
	for {
		b, err := s.peekByte()
		if errors.Is(err, io.EOF) {
			if !closed {
				return nil, errors.New("missing or unclosed XMLTV root")
			}
			return builder, nil
		}
		if err != nil {
			return nil, err
		}
		if b != '<' {
			if err := s.skipTextUntilLT(maxXMLTVTokenBytes, errXMLTVTokenTooLarge, !root || closed); err != nil {
				return nil, err
			}
			continue
		}
		s.advance(1)
		next, err := s.peekByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, errors.New("XML syntax error: unexpected EOF after <")
			}
			return nil, err
		}
		switch next {
		case '?':
			s.advance(1)
			pi, err := s.readDelim([]byte("?>"), 2, maxXMLTVTokenBytes, errXMLTVTokenTooLarge)
			if err != nil {
				return nil, err
			}
			if !root && !s.charsetSwitched && len(pi) >= 4 &&
				bytes.EqualFold(pi[:3], []byte("xml")) && isXMLSpace(pi[3]) {
				decl := make([]byte, 0, len(pi)+4)
				decl = append(decl, '<', '?')
				decl = append(decl, pi...)
				decl = append(decl, '?', '>')
				if enc := declaredXMLCharset(decl); enc != "" {
					if err := s.switchCharset(enc); err != nil {
						return nil, err
					}
				}
			}
		case '!':
			if err := s.ensure(2); err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			avail := s.buf[s.pos:s.end]
			if len(avail) >= 2 && avail[1] == '-' {
				if err := s.ensure(3); err == nil && bytes.HasPrefix(s.buf[s.pos:s.end], []byte("!--")) {
					s.advance(3)
					if err := s.skipDelim([]byte("-->"), 4, maxXMLTVTokenBytes, errXMLTVTokenTooLarge); err != nil {
						return nil, err
					}
					continue
				}
			}
			if len(avail) >= 2 && avail[1] == '[' {
				if err := s.ensure(8); err == nil && bytes.HasPrefix(s.buf[s.pos:s.end], []byte("![CDATA[")) {
					if !root || closed {
						return nil, errors.New("character data outside XMLTV root")
					}
					s.advance(8)
					if err := s.skipDelim([]byte("]]>"), 9, maxXMLTVTokenBytes, errXMLTVTokenTooLarge); err != nil {
						return nil, err
					}
					continue
				}
			}
			s.advance(1)
			if err := s.skipDoctype(maxXMLTVTokenBytes, errXMLTVTokenTooLarge); err != nil {
				return nil, err
			}
		case '/':
			s.advance(1)
			raw, err := s.readRawTag(maxXMLTVTokenBytes-1, errXMLTVTokenTooLarge)
			if err != nil {
				return nil, err
			}
			endName, err := parseEndTagName(raw)
			if err != nil {
				return nil, err
			}
			if !s.popTag(endName) {
				return nil, errors.New("XML syntax error: mismatched end tag")
			}
			closed = true
		default:
			raw, err := s.readRawTag(maxXMLTVTokenBytes, errXMLTVTokenTooLarge)
			if err != nil {
				return nil, err
			}
			// Peek tag name to decide attribute extraction mode.
			tagEnd := 0
			for tagEnd < len(raw) && !isXMLSpace(raw[tagEnd]) && raw[tagEnd] != '/' {
				tagEnd++
			}
			local := xmlLocalNameBytes(raw[:tagEnd])
			if !root {
				name, selfClosing, err := s.parseStartTag(raw, xmltvAttrNone)
				if err != nil {
					return nil, err
				}
				if !bytes.Equal(xmlLocalNameBytes(name), []byte("tv")) {
					return nil, errors.New("expected XMLTV tv root")
				}
				root = true
				if selfClosing {
					closed = true
				} else {
					s.pushTag(name)
				}
				continue
			}
			if closed {
				return nil, errors.New("element after XMLTV root")
			}
			switch string(local) {
			case "programme":
				name, selfClosing, err := s.parseStartTag(raw, xmltvAttrProgramme)
				if err != nil {
					return nil, err
				}
				var title, desc string
				if !selfClosing {
					s.pushTag(name)
					title, desc, err = s.readProgrammeChildren(builder.descriptionLimit())
					if err != nil {
						return nil, err
					}
				}
				chanID := builder.resolveChannelIDBytes(s.chanIDBuf)
				if chanID != "" {
					startStr := s.arena.intern(bytes.TrimSpace(s.startRaw))
					stopStr := s.arena.intern(bytes.TrimSpace(s.stopRaw))
					if err := builder.addProgramme(startStr, stopStr, chanID, title, desc); err != nil {
						return nil, err
					}
				}
			case "channel":
				name, selfClosing, err := s.parseStartTag(raw, xmltvAttrChannel)
				if err != nil {
					return nil, err
				}
				id := string(s.chanIDBuf)
				if err := builder.addChannel(id, nil); err != nil {
					return nil, err
				}
				if !selfClosing {
					s.pushTag(name)
					if err := s.readChannelChildren(id, builder); err != nil {
						return nil, err
					}
				}
			default:
				name, selfClosing, err := s.parseStartTag(raw, xmltvAttrNone)
				if err != nil {
					return nil, err
				}
				if !selfClosing {
					s.pushTag(name)
					if err := s.skipElement(maxXMLTVTokenBytes); err != nil {
						return nil, err
					}
				}
			}
		}
	}
}

func (s *xmltvScanner) readChannelChildren(id string, builder *xmltvBuilder) error {
	var singleName [1]string
	for {
		b, err := s.peekByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("XML syntax error: unexpected EOF")
			}
			return err
		}
		if b != '<' {
			if err := s.skipTextUntilLT(maxXMLTVTokenBytes, errXMLTVTokenTooLarge, false); err != nil {
				return err
			}
			continue
		}
		s.advance(1)
		isStart, isEnd, selfClosing, name, err := s.skipMarkupAfterLT(maxXMLTVTokenBytes, errXMLTVTokenTooLarge)
		if err != nil {
			return err
		}
		if isEnd {
			if !s.popTag(name) {
				return errors.New("XML syntax error: mismatched end tag")
			}
			return nil
		}
		if !isStart || selfClosing {
			continue
		}
		s.pushTag(name)
		if !bytes.Equal(xmlLocalNameBytes(name), []byte("display-name")) {
			if err := s.skipElement(maxXMLTVTokenBytes); err != nil {
				return err
			}
			continue
		}
		remaining := builder.remainingChannelTextBytes()
		value, err := s.readElementTextLimited(remaining)
		if err != nil {
			return err
		}
		if id != "" {
			singleName[0] = value
			if err := builder.addChannel(id, singleName[:]); err != nil {
				return err
			}
		}
	}
}

func (s *xmltvScanner) readProgrammeChildren(descLimit int) (title, desc string, err error) {
	titleLimit := maxProgrammeTitleBytes
	for {
		b, err := s.peekByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", "", errors.New("XML syntax error: unexpected EOF")
			}
			return "", "", err
		}
		if b != '<' {
			if err := s.skipTextUntilLT(maxXMLTVTokenBytes, errXMLTVTokenTooLarge, false); err != nil {
				return "", "", err
			}
			continue
		}
		s.advance(1)
		isStart, isEnd, selfClosing, name, err := s.skipMarkupAfterLT(maxXMLTVTokenBytes, errXMLTVTokenTooLarge)
		if err != nil {
			return "", "", err
		}
		if isEnd {
			if !s.popTag(name) {
				return "", "", errors.New("XML syntax error: mismatched end tag")
			}
			return title, desc, nil
		}
		if !isStart || selfClosing {
			continue
		}
		s.pushTag(name)
		switch string(xmlLocalNameBytes(name)) {
		case "title":
			value, err := s.readElementText(titleLimit)
			if err != nil {
				return "", "", err
			}
			if value != "" {
				title, titleLimit = value, 0
			}
		case "desc":
			value, err := s.readElementText(descLimit)
			if err != nil {
				return "", "", err
			}
			if value != "" {
				desc, descLimit = value, 0
			}
		default:
			if err := s.skipElement(maxXMLTVTokenBytes); err != nil {
				return "", "", err
			}
		}
	}
}

// appendTextCapped appends decoded text to s.textBuf while enforcing total <= maxProgrammeTextSkipBytes
// and retaining at most maxBytes + utf8.UTFMax - 1 bytes.
func (s *xmltvScanner) appendTextCapped(chunk []byte, total *int, maxBytes int) error {
	if len(chunk) > maxProgrammeTextSkipBytes-*total {
		return errProgrammeTextTooLarge
	}
	*total += len(chunk)
	if room := maxBytes - len(s.textBuf); room > 0 {
		if limit := room + utf8.UTFMax - 1; len(chunk) > limit {
			chunk = chunk[:limit]
		}
		s.textBuf = append(s.textBuf, chunk...)
	}
	return nil
}

// readDecodedTextCapped reads character data up to '<', decoding entities and
// normalizing CR/CRLF, appending directly into s.textBuf with zero closure allocations.
func (s *xmltvScanner) readDecodedTextCapped(limit int, limitErr error, total *int, maxBytes int) error {
	consumed := 0
	s.resetEntBuf()
	pendingCR := false
	for {
		avail := s.buf[s.pos:s.end]
		if len(avail) == 0 {
			if err := s.fill(); err != nil {
				s.resetEntBuf()
				if errors.Is(err, io.EOF) {
					return errors.New("XML syntax error: unexpected EOF")
				}
				return err
			}
			avail = s.buf[s.pos:s.end]
		}
		lt := bytes.IndexByte(avail, '<')
		chunk := avail
		if lt >= 0 {
			chunk = avail[:lt]
		}
		if consumed+len(chunk) > limit {
			s.resetEntBuf()
			return limitErr
		}
		if len(chunk) > 0 {
			if pendingCR {
				pendingCR = false
				if chunk[0] == '\n' {
					s.advance(1)
					consumed++
					chunk = chunk[1:]
					if len(chunk) == 0 {
						if lt >= 0 {
							return nil
						}
						continue
					}
				}
			}
			if len(s.entBuf) > 0 {
				decoded, adv, complete, err := s.feedPendingEntity(chunk)
				if err != nil {
					s.resetEntBuf()
					return err
				}
				if complete {
					if err := s.appendTextCapped(decoded, total, maxBytes); err != nil {
						return err
					}
				}
				s.advance(adv)
				consumed += adv
				continue
			}
			work := chunk
			if lt < 0 {
				if lastAmp := bytes.LastIndexByte(work, '&'); lastAmp >= 0 && bytes.IndexByte(work[lastAmp:], ';') < 0 {
					s.entBuf = append(s.entBuf[:0], work[lastAmp:]...)
					work = work[:lastAmp]
				}
			}
			if len(work) > 0 && lt < 0 && len(s.entBuf) == 0 && work[len(work)-1] == '\r' {
				pendingCR = true
			}
			if bytes.IndexByte(work, '&') < 0 && bytes.IndexByte(work, '\r') < 0 {
				if err := s.appendTextCapped(work, total, maxBytes); err != nil {
					s.resetEntBuf()
					return err
				}
			} else {
				decoded, err := decodeXMLBytes(work, s.decBuf[:0])
				if err != nil {
					s.resetEntBuf()
					return err
				}
				s.decBuf = decoded
				if err := s.appendTextCapped(decoded, total, maxBytes); err != nil {
					s.resetEntBuf()
					return err
				}
			}
			s.advance(len(chunk))
			consumed += len(chunk)
		}
		if lt >= 0 {
			if len(s.entBuf) > 0 {
				s.resetEntBuf()
				return errors.New("XML syntax error: unterminated entity reference")
			}
			return nil
		}
	}
}

// readDecodedTextChunks reads character data up to '<', decoding entities and
// normalizing CR/CRLF, invoking cb on each decoded slice while bounding raw bytes by limit.
func (s *xmltvScanner) readDecodedTextChunks(limit int, limitErr error, cb func([]byte) error) error {
	consumed := 0
	s.resetEntBuf()
	pendingCR := false
	for {
		avail := s.buf[s.pos:s.end]
		if len(avail) == 0 {
			if err := s.fill(); err != nil {
				s.resetEntBuf()
				if errors.Is(err, io.EOF) {
					return errors.New("XML syntax error: unexpected EOF")
				}
				return err
			}
			avail = s.buf[s.pos:s.end]
		}
		lt := bytes.IndexByte(avail, '<')
		chunk := avail
		if lt >= 0 {
			chunk = avail[:lt]
		}
		if consumed+len(chunk) > limit {
			s.resetEntBuf()
			return limitErr
		}
		if len(chunk) > 0 {
			if pendingCR {
				pendingCR = false
				if chunk[0] == '\n' {
					s.advance(1)
					consumed++
					chunk = chunk[1:]
					if len(chunk) == 0 {
						if lt >= 0 {
							return nil
						}
						continue
					}
				}
			}
			if len(s.entBuf) > 0 {
				decoded, adv, complete, err := s.feedPendingEntity(chunk)
				if err != nil {
					s.resetEntBuf()
					return err
				}
				if complete {
					if err := cb(decoded); err != nil {
						return err
					}
				}
				s.advance(adv)
				consumed += adv
				continue
			}
			work := chunk
			if lt < 0 {
				if lastAmp := bytes.LastIndexByte(work, '&'); lastAmp >= 0 && bytes.IndexByte(work[lastAmp:], ';') < 0 {
					s.entBuf = append(s.entBuf[:0], work[lastAmp:]...)
					work = work[:lastAmp]
				}
			}
			if len(work) > 0 && lt < 0 && len(s.entBuf) == 0 && work[len(work)-1] == '\r' {
				pendingCR = true
			}
			if bytes.IndexByte(work, '&') < 0 && bytes.IndexByte(work, '\r') < 0 {
				if err := cb(work); err != nil {
					s.resetEntBuf()
					return err
				}
			} else {
				decoded, err := decodeXMLBytes(work, s.decBuf[:0])
				if err != nil {
					s.resetEntBuf()
					return err
				}
				s.decBuf = decoded
				if err := cb(decoded); err != nil {
					s.resetEntBuf()
					return err
				}
			}
			s.advance(len(chunk))
			consumed += len(chunk)
		}
		if lt >= 0 {
			if len(s.entBuf) > 0 {
				s.resetEntBuf()
				return errors.New("XML syntax error: unterminated entity reference")
			}
			return nil
		}
	}
}

// readCDATAChunks reads CDATA content after "<![CDATA[" through "]]>", normalizing
// CR/CRLF and invoking cb on each chunk while bounding raw bytes by limit.
func (s *xmltvScanner) readCDATAChunks(alreadyConsumed, limit int, limitErr error, cb func([]byte) error) error {
	consumed := alreadyConsumed
	pendingCR := false
	emit := func(b []byte) error {
		if len(b) == 0 {
			return nil
		}
		if pendingCR {
			pendingCR = false
			if b[0] == '\n' {
				b = b[1:]
				if len(b) == 0 {
					return nil
				}
			}
		}
		if bytes.IndexByte(b, '\r') < 0 {
			return cb(b)
		}
		out := s.decBuf[:0]
		for i := 0; i < len(b); i++ {
			if b[i] == '\r' {
				out = append(out, '\n')
				if i+1 < len(b) && b[i+1] == '\n' {
					i++
				} else if i+1 == len(b) {
					pendingCR = true
				}
				continue
			}
			out = append(out, b[i])
		}
		s.decBuf = out
		return cb(out)
	}
	for {
		if consumed > limit {
			return limitErr
		}
		avail := s.buf[s.pos:s.end]
		if len(avail) < 3 {
			if err := s.ensure(3); err != nil {
				if errors.Is(err, io.EOF) {
					return errors.New("XML syntax error: unclosed CDATA")
				}
				return err
			}
			avail = s.buf[s.pos:s.end]
		}
		idx := bytes.IndexByte(avail, ']')
		if idx < 0 {
			n := len(avail)
			if consumed+n > limit {
				return limitErr
			}
			if err := emit(avail); err != nil {
				return err
			}
			s.advance(n)
			consumed += n
			continue
		}
		if idx+3 > len(avail) {
			if idx > 0 {
				if consumed+idx > limit {
					return limitErr
				}
				if err := emit(avail[:idx]); err != nil {
					return err
				}
				s.advance(idx)
				consumed += idx
			}
			if err := s.ensure(3); err != nil {
				if errors.Is(err, io.EOF) {
					return errors.New("XML syntax error: unclosed CDATA")
				}
				return err
			}
			continue
		}
		if avail[idx+1] == ']' && avail[idx+2] == '>' {
			n := idx + 3
			if consumed+n > limit {
				return limitErr
			}
			if idx > 0 {
				if err := emit(avail[:idx]); err != nil {
					return err
				}
			}
			s.advance(n)
			return nil
		}
		n := idx + 1
		if consumed+n > limit {
			return limitErr
		}
		if err := emit(avail[:n]); err != nil {
			return err
		}
		s.advance(n)
		consumed += n
	}
}

// readElementText consumes an open element's children and returns its trimmed
// direct text truncated to maxBytes at a UTF-8 boundary.
func (s *xmltvScanner) readElementText(maxBytes int) (string, error) {
	s.textBuf = s.textBuf[:0]
	total := 0
	const rawLimit = maxProgrammeTextSkipBytes + len("<![CDATA[]]>")
	for {
		b, err := s.peekByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", errors.New("XML syntax error: unexpected EOF")
			}
			return "", err
		}
		if b != '<' {
			if err := s.readDecodedTextCapped(rawLimit, errProgrammeTextTooLarge, &total, maxBytes); err != nil {
				return "", err
			}
			continue
		}
		s.advance(1)
		next, err := s.peekByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", errors.New("XML syntax error: unexpected EOF")
			}
			return "", err
		}
		if next == '!' {
			if err := s.ensure(2); err != nil && !errors.Is(err, io.EOF) {
				return "", err
			}
			if s.end-s.pos >= 2 && s.buf[s.pos+1] == '[' {
				if err := s.ensure(8); err == nil && bytes.HasPrefix(s.buf[s.pos:s.end], []byte("![CDATA[")) {
					s.advance(8)
					err := s.readCDATAChunks(9, rawLimit, errProgrammeTextTooLarge, func(chunk []byte) error {
						return s.appendTextCapped(chunk, &total, maxBytes)
					})
					if err != nil {
						return "", err
					}
					continue
				}
			}
		}
		isStart, isEnd, selfClosing, name, err := s.skipMarkupAfterLT(rawLimit, errProgrammeTextTooLarge)
		if err != nil {
			return "", err
		}
		if isEnd {
			if !s.popTag(name) {
				return "", errors.New("XML syntax error: mismatched end tag")
			}
			return s.takeText(cutUTF8(s.textBuf, maxBytes)), nil
		}
		if isStart && !selfClosing {
			s.pushTag(name)
			if err := s.skipElement(maxXMLTVTokenBytes); err != nil {
				return "", err
			}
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

func (s *xmltvScanner) takeText(text []byte) string {
	trimmed := bytes.TrimSpace(text)
	var value string
	if len(trimmed) > 0 {
		value = s.arena.intern(trimmed)
	}
	if cap(s.textBuf) > 64<<10 {
		s.textBuf = nil
	}
	return value
}

// readElementTextLimited consumes an open <display-name> element while rejecting
// text payloads whose total buffered size exceeds maxBytes.
func (s *xmltvScanner) readElementTextLimited(maxBytes int64) (string, error) {
	s.textBuf = s.textBuf[:0]
	endOffset := s.offset + min(maxBytes, maxParsedChannelTextBytes) + maxXMLTVElementTextHeadroom
	depth := 0
	for {
		remaining := endOffset - s.offset
		if remaining < 0 {
			return "", errChannelMetadataTooLarge
		}
		limitErr := errChannelMetadataTooLarge
		if depth > 0 && remaining > maxXMLTVTokenBytes {
			remaining = maxXMLTVTokenBytes
			limitErr = errXMLTVTokenTooLarge
		}
		lim := int(remaining)
		b, err := s.peekByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", errors.New("XML syntax error: unexpected EOF")
			}
			return "", err
		}
		if b != '<' {
			if depth > 0 {
				if err := s.skipTextUntilLT(lim, limitErr, false); err != nil {
					return "", err
				}
				continue
			}
			err := s.readDecodedTextChunks(lim, limitErr, func(chunk []byte) error {
				if int64(len(chunk)) > maxBytes-int64(len(s.textBuf)) {
					return errChannelMetadataTooLarge
				}
				s.textBuf = append(s.textBuf, chunk...)
				return nil
			})
			if err != nil {
				return "", err
			}
			continue
		}
		s.advance(1)
		next, err := s.peekByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", errors.New("XML syntax error: unexpected EOF")
			}
			return "", err
		}
		if next == '!' && depth == 0 {
			if err := s.ensure(2); err != nil && !errors.Is(err, io.EOF) {
				return "", err
			}
			if s.end-s.pos >= 2 && s.buf[s.pos+1] == '[' {
				if err := s.ensure(8); err == nil && bytes.HasPrefix(s.buf[s.pos:s.end], []byte("![CDATA[")) {
					s.advance(8)
					err := s.readCDATAChunks(9, lim, limitErr, func(chunk []byte) error {
						if int64(len(chunk)) > maxBytes-int64(len(s.textBuf)) {
							return errChannelMetadataTooLarge
						}
						s.textBuf = append(s.textBuf, chunk...)
						return nil
					})
					if err != nil {
						return "", err
					}
					continue
				}
			}
		}
		isStart, isEnd, selfClosing, name, err := s.skipMarkupAfterLT(lim, limitErr)
		if err != nil {
			return "", err
		}
		if isStart && !selfClosing {
			depth++
			if depth > maxXMLTVSkipDepth {
				return "", errXMLTVElementTooDeep
			}
			s.pushTag(name)
		} else if isEnd {
			if !s.popTag(name) {
				return "", errors.New("XML syntax error: mismatched end tag")
			}
			if depth == 0 {
				return s.takeText(s.textBuf), nil
			}
			depth--
		}
	}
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

func (b *xmltvBuilder) resolveChannelIDBytes(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	if i, ok := b.channels[string(trimmed)]; ok {
		return b.guide.Channels[i].ID
	}
	if progs := b.guide.ProgramsByChannel[string(trimmed)]; len(progs) > 0 {
		return progs[0].ChannelID
	}
	return string(trimmed)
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
