package player

import (
	"bytes"
	"encoding/binary"
	"io"
)

const (
	maxContainerProbeBytes = 16 << 10
	maxMP4ProbeBytes       = 4 << 20
	maxMP4PaddingBytes     = 32 << 20
)

var ebmlMagic = []byte{0x1a, 0x45, 0xdf, 0xa3}

type mediaPrefix struct {
	data []byte
	rest io.Reader
	err  error
}

func (p *mediaPrefix) readTo(size int) bool {
	if size > maxContainerProbeBytes {
		return false
	}
	if size <= len(p.data) {
		return true
	}
	if p.err != nil {
		return false
	}
	extra, err := io.ReadAll(io.LimitReader(p.rest, int64(size-len(p.data))))
	p.data = append(p.data, extra...)
	if err == nil && len(p.data) < size {
		err = io.EOF
	}
	p.err = err
	return len(p.data) >= size
}

type mp4Layout uint8

const (
	mp4Unrecognized mp4Layout = iota
	mp4Incomplete
	mp4Fragmented
	mp4FastStart
	mp4TailMoov
)

type mp4Media struct {
	layout          mp4Layout
	videoCodecKnown bool
	transcodeVideo  bool
	isHEVC          bool
	hasVideo        bool
	hasAudio        bool
}

func probeMP4Layout(p *mediaPrefix) mp4Layout {
	return probeMP4Media(p).layout
}

func probeMP4Media(p *mediaPrefix) mp4Media {
	probe := mp4Probe{
		input: io.LimitedReader{R: io.MultiReader(bytes.NewReader(p.data), p.rest), N: maxMP4ProbeBytes},
	}
	media := probe.layout()
	p.err = probe.err
	return media
}

type mp4Probe struct {
	input io.LimitedReader
	err   error
	buf   [36]byte
}

func (p *mp4Probe) read(dst []byte) bool {
	_, p.err = io.ReadFull(&p.input, dst)
	return p.err == nil
}

func (p *mp4Probe) discard(size uint64) bool {
	n := min(size, uint64(p.input.N))
	_, p.err = io.CopyN(io.Discard, &p.input, int64(n))
	return p.err == nil && n == size
}

func (p *mp4Probe) layout() mp4Media {
	paddingLeft := uint64(maxMP4PaddingBytes)
	for {
		kind, header, size := p.boxHeader(maxMP4ProbeBytes)
		if header == 0 {
			return mp4Media{layout: mp4Incomplete}
		}
		for _, b := range []byte(kind) {
			if b < ' ' {
				return mp4Media{layout: mp4Unrecognized}
			}
		}
		switch kind {
		case "styp", "moof":
			return mp4Media{layout: mp4Fragmented}
		case "mdat":
			return mp4Media{layout: mp4TailMoov}
		}
		if size < header {
			return mp4Media{layout: mp4Incomplete}
		}
		payload := size - header
		switch kind {
		case "ftyp":
			// A file type box is a brand and a short list of compatible brands.
			if payload > maxContainerProbeBytes || !p.discard(payload) {
				return mp4Media{layout: mp4Unrecognized}
			}
		case "moov":
			return p.movie(payload)
		case "free", "skip", "wide":
			// Top-level padding has its own budget and carries no probe information.
			if payload > paddingLeft {
				return mp4Media{layout: mp4Incomplete}
			}
			paddingLeft -= payload
			_, p.err = io.CopyN(io.Discard, p.input.R, int64(payload))
			if p.err != nil {
				return mp4Media{layout: mp4Incomplete}
			}
		default:
			if !p.discard(payload) {
				return mp4Media{layout: mp4Incomplete}
			}
		}
	}
}

func (p *mp4Probe) boxHeader(remaining uint64) (kind string, header, size uint64) {
	if remaining < 8 || !p.read(p.buf[:8]) {
		return "", 0, 0
	}
	size = uint64(binary.BigEndian.Uint32(p.buf[:4]))
	if size != 1 {
		return string(p.buf[4:8]), 8, size
	}
	if remaining < 16 || !p.read(p.buf[8:16]) {
		return "", 0, 0
	}
	return string(p.buf[4:8]), 16, binary.BigEndian.Uint64(p.buf[8:16])
}

type mp4Track struct {
	hasDuration, hasSamples         bool
	handlerKnown, video, audio      bool
	videoCodecKnown, transcodeVideo bool
	isH264, isHEVC                  bool
}

func (p *mp4Probe) movie(remaining uint64) mp4Media {
	media := mp4Media{layout: mp4Incomplete}
	hasDuration, hasSamples, unknownVideo, fragmented := false, false, false, false
	hasH264 := false
	for remaining > 0 {
		kind, header, size := p.boxHeader(remaining)
		if header == 0 || size < header || size > remaining {
			break
		}
		payload := size - header
		complete := true
		switch kind {
		case "mvex":
			fragmented = true
			if size == remaining {
				remaining = 0
				continue
			}
		case "mvhd":
			read, positive := p.duration(payload, 16, 24)
			hasDuration = hasDuration || positive
			payload -= read
		case "trak":
			var track mp4Track
			complete = p.trackChildren(payload, "trak", &track)
			hasDuration = hasDuration || track.hasDuration
			hasSamples = hasSamples || track.hasSamples
			unknownVideo = unknownVideo || !track.handlerKnown
			media.hasAudio = media.hasAudio || track.audio
			if track.video {
				media.hasVideo = true
				unknownVideo = unknownVideo || !track.videoCodecKnown
				media.transcodeVideo = media.transcodeVideo || track.transcodeVideo
				media.isHEVC = media.isHEVC || track.isHEVC
				hasH264 = hasH264 || track.isH264
			}
			payload = 0
		}
		if p.err != nil || !complete || !p.discard(payload) {
			break
		}
		remaining -= size
	}
	// A single output tag cannot describe both codecs if FFmpeg selects either track.
	media.transcodeVideo = media.transcodeVideo || (hasH264 && media.isHEVC)
	if remaining == 0 {
		media.videoCodecKnown = !unknownVideo
		media.layout = mp4Fragmented
	} else {
		media.videoCodecKnown = false
		if p.input.N != 0 && !fragmented {
			return media
		}
	}
	if fragmented {
		media.layout = mp4Fragmented
	} else if hasDuration || hasSamples {
		media.layout = mp4FastStart
	}
	return media
}

// trackChildren streams box headers and the few fixed-width fields the probe needs.
func (p *mp4Probe) trackChildren(remaining uint64, parent string, track *mp4Track) bool {
	for remaining > 0 {
		kind, header, size := p.boxHeader(remaining)
		if p.err != nil {
			return false
		}
		if header == 0 || size < header || size > remaining {
			// An opaque or malformed child cannot be used as probe evidence.
			return p.discard(remaining - header)
		}
		payload := size - header
		var read uint64
		switch {
		case parent == "trak" && kind == "tkhd":
			var positive bool
			read, positive = p.duration(payload, 20, 28)
			track.hasDuration = track.hasDuration || positive
		case parent == "mdia" && kind == "mdhd":
			var positive bool
			read, positive = p.duration(payload, 16, 24)
			track.hasDuration = track.hasDuration || positive
		case parent == "mdia" && kind == "hdlr" && payload >= 12:
			if !p.read(p.buf[:12]) {
				return false
			}
			track.video = string(p.buf[8:12]) == "vide"
			track.audio = string(p.buf[8:12]) == "soun"
			track.handlerKnown = true
			read = 12
		case (parent == "trak" && kind == "mdia") || (parent == "mdia" && kind == "minf") || (parent == "minf" && kind == "stbl"):
			if !p.trackChildren(payload, kind, track) {
				return false
			}
			read = payload
		case parent == "stbl":
			switch kind {
			case "stsd":
				if !p.sampleDescriptions(payload, track) {
					return false
				}
				read = payload
			case "stsz", "stts", "stco", "co64":
				offset := 4
				if kind == "stsz" {
					offset = 8
				}
				if payload >= uint64(offset+4) {
					if !p.read(p.buf[:offset+4]) {
						return false
					}
					track.hasSamples = track.hasSamples || binary.BigEndian.Uint32(p.buf[offset:offset+4]) > 0
					read = uint64(offset + 4)
				}
			}
		}
		if p.err != nil || !p.discard(payload-read) {
			return false
		}
		remaining -= size
	}
	return true
}

func (p *mp4Probe) sampleDescriptions(remaining uint64, track *mp4Track) bool {
	if remaining < 8 {
		return p.discard(remaining)
	}
	if !p.read(p.buf[:8]) {
		return false
	}
	count := binary.BigEndian.Uint32(p.buf[4:8])
	remaining -= 8
	for i := uint32(0); i < count; i++ {
		codec, header, size := p.boxHeader(remaining)
		if p.err != nil {
			return false
		}
		if header == 0 || size < header || size > remaining {
			return p.discard(remaining - header)
		}
		switch codec {
		case "avc1", "avc3":
			track.isH264 = true
		case "hvc1", "hev1":
			track.isHEVC = true
		default:
			track.transcodeVideo = true
		}
		if !p.discard(size - header) {
			return false
		}
		remaining -= size
	}
	track.videoCodecKnown = count > 0
	return p.discard(remaining)
}

func (p *mp4Probe) duration(size uint64, offsetV0, offsetV1 int) (uint64, bool) {
	if size < 4 || !p.read(p.buf[:4]) {
		return 0, false
	}
	switch p.buf[0] {
	case 0:
		end := offsetV0 + 4
		if size >= uint64(end) {
			return uint64(end), p.read(p.buf[4:end]) && binary.BigEndian.Uint32(p.buf[offsetV0:end]) > 0
		}
	case 1:
		end := offsetV1 + 8
		if size >= uint64(end) {
			return uint64(end), p.read(p.buf[4:end]) && binary.BigEndian.Uint64(p.buf[offsetV1:end]) > 0
		}
	}
	return 4, false
}

// The EBML header and track list describe the codecs before any frame data.
func probeEBMLVideo(p *mediaPrefix, start, end, depth int) bool {
	if depth > 3 {
		return false
	}
	for offset := start; offset < end; {
		id, idBytes := ebmlVInt(p, offset, false)
		size, sizeBytes := ebmlVInt(p, offset+idBytes, true)
		start := offset + idBytes + sizeBytes
		if idBytes == 0 || sizeBytes == 0 || start > end {
			return false
		}
		unknownSize := size == (uint64(1)<<(7*sizeBytes))-1
		next := end
		if !unknownSize && size <= uint64(end-start) {
			next = start + int(size)
		}
		switch id {
		case 0x1a45dfa3, 0x18538067, 0x1654ae6b, 0xae: // EBML, Segment, Tracks, TrackEntry
			if probeEBMLVideo(p, start, next, depth+1) {
				return true
			}
			if id == 0x1654ae6b {
				return false // The track list is the only place that describes codecs.
			}
		case 0x4282, 0x86: // DocType, CodecID
			if !unknownSize && size <= 64 && size <= uint64(next-start) && p.readTo(next) {
				value := p.data[start:next]
				if id == 0x4282 && bytes.Equal(value, []byte("webm")) {
					return true
				}
				if id == 0x86 && bytes.HasPrefix(value, []byte("V_")) &&
					!bytes.Equal(value, []byte("V_MPEG4/ISO/AVC")) && !bytes.Equal(value, []byte("V_MPEGH/ISO/HEVC")) {
					return true
				}
			}
		case 0x1f43b675: // Cluster
			return false
		}
		offset = next
	}
	return false
}

func ebmlVInt(p *mediaPrefix, offset int, stripMarker bool) (uint64, int) {
	if !p.readTo(offset+1) || p.data[offset] == 0 {
		return 0, 0
	}
	width, marker := 1, byte(0x80)
	for p.data[offset]&marker == 0 {
		width++
		marker >>= 1
	}
	if !p.readTo(offset + width) {
		return 0, 0
	}
	value := uint64(p.data[offset])
	if stripMarker {
		value &= uint64(marker - 1)
	}
	for _, b := range p.data[offset+1 : offset+width] {
		value = value<<8 | uint64(b)
	}
	return value, width
}
