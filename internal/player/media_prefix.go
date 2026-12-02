package player

import (
	"bytes"
	"encoding/binary"
	"io"
	"slices"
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
	return p.readToLimit(size, maxContainerProbeBytes)
}

// readToLimit grows the buffered prefix up to size bytes, refusing to buffer
// more than limit. Containers with a larger probe window (FLV inspects up to
// maxFLVProbeBytes) pass their own limit; every other caller keeps the default
// maxContainerProbeBytes ceiling through readTo.
func (p *mediaPrefix) readToLimit(size, limit int) bool {
	if size < 0 || size > limit {
		return false
	}
	if size <= len(p.data) {
		return true
	}
	if p.err != nil {
		return false
	}
	start := len(p.data)
	p.data = slices.Grow(p.data, size-start)[:size]
	n, err := readPrefix(p.rest, p.data[start:], size-start)
	p.data = p.data[:start+n]
	if err == io.EOF && len(p.data) == size {
		err = nil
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
	if size == 0 {
		p.err = nil
		return true
	}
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
		for _, b := range kind {
			if b < ' ' {
				return mp4Media{layout: mp4Unrecognized}
			}
		}
		switch string(kind[:]) {
		case "styp", "moof":
			return mp4Media{layout: mp4Fragmented}
		case "mdat":
			return mp4Media{layout: mp4TailMoov}
		}
		if size < header {
			return mp4Media{layout: mp4Incomplete}
		}
		payload := size - header
		switch string(kind[:]) {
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
			if payload > 0 {
				_, p.err = io.CopyN(io.Discard, p.input.R, int64(payload))
				if p.err != nil {
					return mp4Media{layout: mp4Incomplete}
				}
			}
		default:
			if !p.discard(payload) {
				return mp4Media{layout: mp4Incomplete}
			}
		}
	}
}

func (p *mp4Probe) boxHeader(remaining uint64) (kind [4]byte, header, size uint64) {
	if remaining < 8 || !p.read(p.buf[:8]) {
		return kind, 0, 0
	}
	size = uint64(binary.BigEndian.Uint32(p.buf[:4]))
	if size != 1 {
		return [4]byte(p.buf[4:8]), 8, size
	}
	if remaining < 16 {
		// Only eight bytes of a 64-bit box header fit. Report the bytes that
		// were actually consumed so callers discard the remaining part of the
		// header instead of reading past the truncated box.
		return [4]byte(p.buf[4:8]), 8, 1
	}
	if !p.read(p.buf[8:16]) {
		return kind, 0, 0
	}
	return [4]byte(p.buf[4:8]), 16, binary.BigEndian.Uint64(p.buf[8:16])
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
		switch string(kind[:]) {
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
		box, header, size := p.boxHeader(remaining)
		if p.err != nil {
			return false
		}
		if header == 0 || size < header || size > remaining {
			// An opaque or malformed child cannot be used as probe evidence.
			return p.discard(remaining - header)
		}
		payload := size - header
		kind := string(box[:])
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
		switch string(codec[:]) {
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

const maxFLVProbeBytes = 64 << 10

type flvMedia struct {
	recognized     bool
	expectsVideo   bool // FLV header declares video, even if its first tag is outside the probe window
	hasVideo       bool
	hasAudio       bool
	videoCodec     string // "h264" or "hevc" when copy-eligible
	audioCodec     string // "aac" when copy-eligible
	h264EightBit   bool   // AVC profile restricted to 8-bit samples
	transcodeVideo bool
}

// probeFLVMedia inspects the FLV header and initial tags from the already-open
// probe response so live FLV relays (Huya/Douyu/etc.) can determine H.264/HEVC
// and AAC codecs directly without spawning a separate ffprobe connection.
func probeFLVMedia(p *mediaPrefix) flvMedia {
	var out flvMedia
	if !p.readTo(9) || string(p.data[:3]) != "FLV" || p.data[3] != 1 {
		return out
	}
	flags := p.data[4]
	dataOffset := binary.BigEndian.Uint32(p.data[5:9])
	if dataOffset < 9 || dataOffset > maxFLVProbeBytes {
		return out
	}
	out.recognized = true
	out.expectsVideo = (flags & 0x01) != 0
	expectAudio := (flags & 0x04) != 0

	offset := int(dataOffset)
	for tags := 0; tags < 16 && offset+15 <= maxFLVProbeBytes; tags++ {
		if !p.readToLimit(offset+15, maxFLVProbeBytes) {
			break
		}
		// 4 bytes PreviousTagSize + 11 bytes FLV tag header.
		tagStart := offset + 4
		tagType := p.data[tagStart] & 0x1F
		dataSize := int(p.data[tagStart+1])<<16 | int(p.data[tagStart+2])<<8 | int(p.data[tagStart+3])
		payloadStart := tagStart + 11
		next := payloadStart + dataSize
		if next > maxFLVProbeBytes {
			// Inspect the first few payload bytes if available even when a large
			// video keyframe exceeds maxFLVProbeBytes.
			switch tagType {
			case 9:
				peekEnd := min(maxFLVProbeBytes, payloadStart+16)
				p.readToLimit(peekEnd, maxFLVProbeBytes)
				inspectFLVVideoPayload(p.data[payloadStart:min(len(p.data), peekEnd)], &out)
			case 8:
				if p.readToLimit(payloadStart+1, maxFLVProbeBytes) {
					inspectFLVAudioPayload(p.data[payloadStart:payloadStart+1], &out)
				}
			}
			break
		}
		// FLV tags between the container probe cap and maxFLVProbeBytes (e.g. a
		// 24 KiB onMetaData script tag) must be streamed through here, not
		// silently truncated at maxContainerProbeBytes.
		if !p.readToLimit(next, maxFLVProbeBytes) {
			break
		}
		payload := p.data[payloadStart:next]
		switch tagType {
		case 9:
			inspectFLVVideoPayload(payload, &out)
		case 8:
			inspectFLVAudioPayload(payload, &out)
		}
		videoDone := !out.expectsVideo || out.videoCodec != "" || out.transcodeVideo
		audioDone := !expectAudio || out.audioCodec != ""
		if videoDone && audioDone && (out.hasVideo || out.hasAudio) {
			break
		}
		offset = next
	}
	return out
}

func inspectFLVVideoPayload(payload []byte, out *flvMedia) {
	if len(payload) < 1 {
		return
	}
	out.hasVideo = true
	b0 := payload[0]
	if (b0 & 0x80) != 0 {
		// Enhanced FLV/RTMP: 4-byte FourCC follows byte 0.
		if len(payload) < 5 {
			return
		}
		switch string(payload[1:5]) {
		case "avc1":
			out.videoCodec = "h264"
			if b0&0x0f == 0 { // SequenceStart carries AVCDecoderConfigurationRecord.
				out.h264EightBit = flvEightBitAVCConfig(payload[5:])
			}
		case "hvc1":
			out.videoCodec = "hevc"
		default:
			out.transcodeVideo = true
		}
		return
	}
	codecID := b0 & 0x0F
	switch codecID {
	case 7: // AVC / H.264
		out.videoCodec = "h264"
		// AVCPacketType == 0 carries AVCDecoderConfigurationRecord starting at payload[5]:
		// [0]=configurationVersion(1), [1]=AVCProfileIndication.
		if len(payload) >= 5 && payload[1] == 0 {
			out.h264EightBit = flvEightBitAVCConfig(payload[5:])
		}
	case 12: // Legacy Chinese-CDN HEVC-in-FLV
		out.videoCodec = "hevc"
	default:
		out.transcodeVideo = true
	}
}

func flvEightBitAVCConfig(config []byte) bool {
	if len(config) < 2 || config[0] != 1 {
		return false
	}
	switch config[1] {
	case 66, 77, 88, 100: // Baseline, Main, Extended, High
		return true
	}
	return false
}

func inspectFLVAudioPayload(payload []byte, out *flvMedia) {
	if len(payload) < 1 {
		return
	}
	out.hasAudio = true
	if (payload[0] >> 4) == 10 {
		out.audioCodec = "aac"
	}
}
