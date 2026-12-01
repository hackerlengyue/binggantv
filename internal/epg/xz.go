package epg

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/ulikunitz/xz"
	"github.com/ulikunitz/xz/lzma"
)

const (
	xzMagic       = "\xfd7zXZ\x00"
	xzMaxDictSize = 64 << 20 // the dictionary used by the standard xz -9 preset
)

var errMultipleXZLayers = errors.New("EPG response uses multiple XZ layers")

type xzLimits struct {
	inputBytes int64
	dictBytes  int
}

func newXZReaderWithLimit(r io.Reader, maxInputBytes int64, maxDictBytes int, tooLargeErr error) (io.Reader, error) {
	// xz.ReaderConfig.DictCap is a minimum. In v0.5.15 a block can request
	// a larger dictionary, including nearly 4 GiB, before producing any data.
	// Inspect block framing on the way in so the output size limit cannot be
	// bypassed by an oversized dictionary allocation.
	limited := &cappedReader{r: r, remaining: maxInputBytes, err: tooLargeErr}
	source := &xzDictionaryGuard{r: bufio.NewReaderSize(limited, xmltvBufferSize), maxDictBytes: maxDictBytes}
	return (xz.ReaderConfig{DictCap: lzma.MinDictCap}).NewReader(source)
}

type xzPhase uint8

const (
	xzStreamHeader xzPhase = iota
	xzBlockHeader
	xzChunkHeader
	xzIndex
)

// xzDictionaryGuard forwards the encoded bytes unchanged. It uses the XZ and
// LZMA2 framing to find every dictionary property, including in concatenated
// streams. The xz decoder checks CRCs, contents, padding and the index.
type xzDictionaryGuard struct {
	r            *bufio.Reader
	maxDictBytes int
	phase        xzPhase
	pending      int
	checkBytes   int
	blockBytes   int
	blocks       int
	indexFields  int
	indexBytes   int
}

func (r *xzDictionaryGuard) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.pending == 0 {
		atStreamBoundary := r.phase == xzStreamHeader && r.r.Buffered() == 0
		if err := r.advance(); err != nil {
			if errors.Is(err, io.EOF) && (!atStreamBoundary || r.r.Buffered() != 0) {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
	}
	n, err := r.r.Read(p[:min(len(p), r.pending)])
	r.pending -= n
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (r *xzDictionaryGuard) advance() error {
	prefix, err := r.r.Peek(1)
	if err != nil {
		return err
	}
	first := prefix[0]
	switch r.phase {
	case xzStreamHeader:
		if first == 0 {
			padding, err := r.r.Peek(4)
			if err != nil {
				return err
			}
			if binary.LittleEndian.Uint32(padding) != 0 {
				return errors.New("xz: invalid stream padding")
			}
			r.pending = len(padding)
			return nil
		}
		header, err := r.r.Peek(xz.HeaderLen)
		if err != nil {
			return err
		}
		switch header[7] {
		case xz.None:
			r.checkBytes = 0
		case xz.CRC32:
			r.checkBytes = 4
		case xz.CRC64:
			r.checkBytes = 8
		case xz.SHA256:
			r.checkBytes = 32
		default:
			return errors.New("xz: unsupported stream check")
		}
		r.pending, r.blocks, r.phase = len(header), 0, xzBlockHeader
	case xzBlockHeader:
		if first == 0 {
			r.indexFields, r.indexBytes = 1+2*r.blocks, 1 // record count and two sizes per block
			r.pending, r.phase = 1, xzIndex
			return nil
		}
		header, err := r.r.Peek((int(first) + 1) * 4)
		if err != nil {
			return err
		}
		if err := checkXZDictionary(header, r.maxDictBytes); err != nil {
			return err
		}
		r.pending, r.blockBytes, r.phase = len(header), 0, xzChunkHeader
		r.blocks++
	case xzChunkHeader:
		if first == 0 {
			r.blockBytes++ // end-of-stream byte also counts as compressed data
			r.pending, r.phase = 1+(-r.blockBytes&3)+r.checkBytes, xzBlockHeader
			return nil
		}
		headerLen, sizeOffset := 3, 1
		switch {
		case first >= 0xc0:
			headerLen, sizeOffset = 6, 3
		case first >= 0x80:
			headerLen, sizeOffset = 5, 3
		case first > 2:
			return errors.New("xz: invalid LZMA2 chunk")
		}
		header, err := r.r.Peek(headerLen)
		if err != nil {
			return err
		}
		r.pending = headerLen + 1 + int(binary.BigEndian.Uint16(header[sizeOffset:]))
		r.blockBytes += r.pending
	case xzIndex:
		r.pending = 1
		r.indexBytes++
		if first&0x80 == 0 {
			r.indexFields--
			if r.indexFields == 0 {
				// Index padding, index CRC and 12-byte stream footer.
				r.pending += (-r.indexBytes & 3) + 4 + 12
				r.phase = xzStreamHeader
			}
		}
	}
	return nil
}

func checkXZDictionary(header []byte, maxDictBytes int) error {
	flags := header[1]
	// The installed decoder supports a single LZMA2 filter. The block header
	// optionally starts with compressed and uncompressed VLIs.
	fields := header[2 : len(header)-4]
	for _, flag := range [...]byte{0x40, 0x80} {
		if flags&flag != 0 {
			_, n := binary.Uvarint(fields)
			if n <= 0 || n > 9 {
				return errors.New("xz: invalid block size")
			}
			fields = fields[n:]
		}
	}
	if flags&0x3f != 0 || len(fields) < 3 || fields[0] != 0x21 || fields[1] != 1 {
		return errors.New("xz: unsupported block filters")
	}
	size, err := lzma.DecodeDictCap(fields[2])
	if err != nil {
		return err
	}
	if size > int64(maxDictBytes) {
		return fmt.Errorf("xz: dictionary exceeds %d MiB", maxDictBytes>>20)
	}
	return nil
}
