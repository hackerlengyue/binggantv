package epg

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/gzip"
)

const (
	maxXMLTVBytes = 256 << 20
	// xmltvBufferSize sizes the buffered readers around the XMLTV stream and
	// the gzip decoder. A larger buffer than bufio's 4 KiB default keeps the
	// tokenizer's read calls from dominating a large guide.
	xmltvBufferSize = 32 << 10
	// xmltvReplayMemoryLimit bounds how much of a non-seekable feed is kept in
	// RAM for the lenient fallback pass. Larger feeds spill to a temp file so a
	// 256 MiB guide is never duplicated in memory just to support a rescan.
	xmltvReplayMemoryLimit = 8 << 20
)

// ParseXMLTV parses an XMLTV feed, detecting gzip by its signature. Malformed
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
			return parseXMLTVSeekable(rs, startPos, maxXMLTVBytes, started)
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
	reader := bufio.NewReaderSize(r, xmltvBufferSize)
	magic, err := reader.Peek(2)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, err
	}
	if len(magic) != 2 || magic[0] != 0x1f || magic[1] != 0x8b {
		return reader, func() {}, nil
	}
	gz, err := gzip.NewReader(reader)
	if err != nil {
		return nil, nil, fmt.Errorf("open gzip EPG: %w", err)
	}
	return bufio.NewReaderSize(gz, xmltvBufferSize), func() { _ = gz.Close() }, nil
}

// parseXMLTVSeekable decodes a rewindable feed in one streaming pass. Only a
// malformed or empty guide is rewound and rescanned by the tolerant scanner.
// startPos is the reader's position before the feed, so the rewind is exact for
// readers that start at a non-zero offset.
func parseXMLTVSeekable(rs io.ReadSeeker, startPos, limit int64, started time.Time) (*Guide, error) {
	builder, strictErr, err := strictXMLTVPass(rs, limit)
	if err != nil {
		return nil, err
	}
	if strictErr == nil && len(builder.guide.ProgramsByChannel) > 0 {
		return builder.finish(started), nil
	}
	if errors.Is(strictErr, errTooManyProgrammes) {
		return nil, errTooManyProgrammes
	}
	if _, err := rs.Seek(startPos, io.SeekStart); err != nil {
		// The reader cannot replay; report what the strict pass established.
		if strictErr != nil {
			return nil, fmt.Errorf("parse XMLTV feed: %w", strictErr)
		}
		return builder.finish(started), nil
	}
	return parseXMLTVLenient(rs, limit, started, strictErr, builder)
}

// strictXMLTVPass streams the feed through the strict decoder under the size
// limit. It returns the builder, the decoder's error, or an error that must
// abort parsing entirely (read failure or oversized feed).
func strictXMLTVPass(r io.Reader, limit int64) (*xmltvBuilder, error, error) {
	if limit < 0 {
		return nil, nil, errXMLTVResponseTooLarge
	}
	reader, closeReader, err := openEPGReader(r)
	if err != nil {
		return nil, nil, err
	}
	limited := &io.LimitedReader{R: reader, N: limit + 1}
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
// strict pass failed or recovered no programmes.
func parseXMLTVLenient(r io.Reader, limit int64, started time.Time, strictErr error, strict *xmltvBuilder) (*Guide, error) {
	reader, closeReader, err := openEPGReader(r)
	if err != nil {
		return nil, err
	}
	defer closeReader()
	limited := &io.LimitedReader{R: reader, N: limit + 1}
	tracked := &xmltvReader{Reader: limited}
	data, err := io.ReadAll(tracked)
	if tracked.err != nil {
		return nil, fmt.Errorf("read XMLTV feed: %w", tracked.err)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read XMLTV feed: %w", err)
	}
	if limited.N == 0 {
		return nil, errXMLTVResponseTooLarge
	}
	return finishLenientXMLTV(data, started, strictErr, strict)
}

// parseXMLTVWithLimit parses an already-decompressed, non-seekable stream. The
// bytes are captured for the tolerant fallback pass up to
// xmltvReplayMemoryLimit, spilling the rest to a temp file.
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
		return builder.finish(started), nil
	}
	if errors.Is(strictErr, errTooManyProgrammes) {
		return nil, errTooManyProgrammes
	}
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return nil, fmt.Errorf("read XMLTV feed: %w", err)
	}
	if limited.N == 0 {
		return nil, errXMLTVResponseTooLarge
	}
	reader, err := replay.Reader()
	if err != nil {
		if strictErr != nil {
			return nil, fmt.Errorf("parse XMLTV feed: %w", strictErr)
		}
		return builder.finish(started), nil
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		if strictErr != nil {
			return nil, fmt.Errorf("parse XMLTV feed: %w", strictErr)
		}
		return builder.finish(started), nil
	}
	return finishLenientXMLTV(data, started, strictErr, builder)
}

// finishLenientXMLTV classifies a fully captured feed and falls back to the
// tolerant scanner, preserving the strict builder when it succeeded but held no
// programmes.
func finishLenientXMLTV(data []byte, started time.Time, strictErr error, strict *xmltvBuilder) (*Guide, error) {
	if trimmed := jsonWithoutBOM(data); len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		if isJSONPayload(trimmed) {
			return nil, errDIYPResponse
		}
		if strictErr != nil {
			return nil, fmt.Errorf("parse XMLTV feed: %w", strictErr)
		}
		return nil, errDIYPResponse
	}
	hybrid, hybridErr := (HybridScanner{}).scan(string(data))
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
// Up to xmltvReplayMemoryLimit bytes stay in memory; larger feeds spill to a
// temp file that is removed when parsing ends. Write never fails, so a replay
// problem only disables the fallback pass instead of breaking a valid feed.
type xmltvReplay struct {
	mem        bytes.Buffer
	file       *os.File
	spillTried bool
	broken     bool
}

func (r *xmltvReplay) Write(p []byte) (int, error) {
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
			name := r.file.Name()
			_ = r.file.Close()
			_ = os.Remove(name)
			r.file = nil
			return len(p), nil
		}
		return len(p), nil
	}
	// Spilling is unavailable or unnecessary: keep the replay in memory so the
	// tolerant fallback still works.
	_, _ = r.mem.Write(p)
	return len(p), nil
}

func (r *xmltvReplay) Reader() (io.Reader, error) {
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
	if r.file != nil {
		name := r.file.Name()
		_ = r.file.Close()
		_ = os.Remove(name)
		r.file = nil
	}
}

func skipLeadingSpaceAndBOM(r *bufio.Reader, maxSkip int64) (byte, int64, bool, error) {
	var skipped int64
	bomSkipped := false
	for {
		if skipped > maxSkip {
			return 0, skipped, false, errXMLTVResponseTooLarge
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
					return 0, skipped + 3, false, errXMLTVResponseTooLarge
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
	dec    *xml.Decoder
	buf    strings.Builder
	values []string
	titles []string
	descs  []string
}

func decodeXMLTV(r io.Reader) (*xmltvBuilder, error) {
	builder := newXMLTVBuilder()
	dec := xmltvDecoder{dec: xml.NewDecoder(r)}
	var root, closed bool
	for {
		token, err := dec.dec.Token()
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
				id, names, err := dec.channel(&token)
				if err != nil {
					return nil, err
				}
				builder.addChannel(id, names)
			case "programme":
				start, stop, channelID, title, desc, err := dec.programme(&token)
				if err != nil {
					return nil, err
				}
				if err := builder.addProgramme(start, stop, channelID, title, desc); err != nil {
					return nil, err
				}
			default:
				if err := dec.dec.Skip(); err != nil {
					return nil, err
				}
			}
		case xml.EndElement:
			closed = true
		case xml.CharData:
			if (!root || closed) && strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(token)), "\ufeff")) != "" {
				return nil, errors.New("character data outside XMLTV root")
			}
		}
	}
}

// channel consumes one <channel> element and returns its id attribute and the
// text of its direct <display-name> children, in document order.
func (dec *xmltvDecoder) channel(start *xml.StartElement) (string, []string, error) {
	id := xmltvAttr(start, "id")
	dec.values = dec.values[:0]
	for {
		token, err := dec.dec.Token()
		if err != nil {
			return "", nil, err
		}
		switch token := token.(type) {
		case xml.StartElement:
			if token.Name.Local != "display-name" {
				if err := dec.dec.Skip(); err != nil {
					return "", nil, err
				}
				continue
			}
			value, err := dec.elementText()
			if err != nil {
				return "", nil, err
			}
			dec.values = append(dec.values, value)
		case xml.EndElement:
			return id, dec.values, nil
		}
	}
}

// programme consumes one <programme> element and returns its timing attributes
// plus the first non-empty trimmed <title> and <desc> texts.
func (dec *xmltvDecoder) programme(start *xml.StartElement) (startRaw, stopRaw, channelID, title, desc string, err error) {
	startRaw = xmltvAttr(start, "start")
	stopRaw = xmltvAttr(start, "stop")
	channelID = xmltvAttr(start, "channel")
	dec.titles = dec.titles[:0]
	dec.descs = dec.descs[:0]
	for {
		token, err := dec.dec.Token()
		if err != nil {
			return "", "", "", "", "", err
		}
		switch token := token.(type) {
		case xml.StartElement:
			switch token.Name.Local {
			case "title":
				value, err := dec.elementText()
				if err != nil {
					return "", "", "", "", "", err
				}
				dec.titles = append(dec.titles, value)
			case "desc":
				value, err := dec.elementText()
				if err != nil {
					return "", "", "", "", "", err
				}
				dec.descs = append(dec.descs, value)
			default:
				if err := dec.dec.Skip(); err != nil {
					return "", "", "", "", "", err
				}
			}
		case xml.EndElement:
			return startRaw, stopRaw, channelID, firstText(dec.titles), firstText(dec.descs), nil
		}
	}
}

// elementText consumes the element after its start tag and returns the text
// directly inside it. Nested elements are skipped, matching how encoding/xml
// fills a string field.
func (dec *xmltvDecoder) elementText() (string, error) {
	dec.buf.Reset()
	for {
		token, err := dec.dec.Token()
		if err != nil {
			return "", err
		}
		switch token := token.(type) {
		case xml.CharData:
			dec.buf.Write(token)
		case xml.StartElement:
			if err := dec.dec.Skip(); err != nil {
				return "", err
			}
		case xml.EndElement:
			// Builder.String aliases its buffer, which the next record reuses.
			return strings.Clone(dec.buf.String()), nil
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

func firstText(values []string) string {
	for _, value := range values {
		if text := strings.TrimSpace(value); text != "" {
			return text
		}
	}
	return ""
}

type xmltvBuilder struct {
	guide          Guide
	channels       map[string]int
	programmeCount int
}

func newXMLTVBuilder() *xmltvBuilder {
	return &xmltvBuilder{
		guide: Guide{
			Format: formatXMLTV, ProgramsByChannel: make(map[string][]Programme),
		},
		channels: make(map[string]int),
	}
}

func (b *xmltvBuilder) addChannel(id string, names []string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	i, ok := b.channels[id]
	if !ok {
		i = len(b.guide.Channels)
		b.channels[id] = i
		b.guide.Channels = append(b.guide.Channels, Channel{ID: id})
	}
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			channel := &b.guide.Channels[i]
			channel.Names = append(channel.Names, name)
		}
	}
}

func (b *xmltvBuilder) addProgramme(startRaw, stopRaw, channelID, title, desc string) error {
	channelID = strings.TrimSpace(channelID)
	if channelID == "" {
		return nil
	}
	start, ok := parseXMLTVTime(startRaw)
	if !ok {
		return nil
	}
	var stop time.Time
	if strings.TrimSpace(stopRaw) != "" {
		stop, ok = parseXMLTVTime(stopRaw)
		if !ok || stop.Before(start) {
			return nil
		}
	}
	if b.programmeCount >= maxParsedProgrammes {
		return errTooManyProgrammes
	}
	b.programmeCount++
	b.guide.ProgramsByChannel[channelID] = append(b.guide.ProgramsByChannel[channelID], Programme{
		StartRaw: startRaw, StopRaw: stopRaw, Start: start, Stop: stop, ChannelID: channelID,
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

// xmltvOffsetSeconds validates an XMLTV numeric offset (+HHMM, -HHMM, +HH:MM or
// -HH:MM) and returns its offset in seconds. Hours must be 00..23 and minutes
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
	if len(digits) != 4 {
		return 0, false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, false
		}
	}
	hour := int(digits[0]-'0')*10 + int(digits[1]-'0')
	minute := int(digits[2]-'0')*10 + int(digits[3]-'0')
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

// parseXMLTVTime parses the XMLTV timestamps accepted by the guide importer:
// YYYYMMDDhhmm or YYYYMMDDhhmmss with an optional numeric or named zone. The
// fast path reads ASCII digits directly and caches fixed-zone locations, while
// offending values are rejected with exactly the same rules as time.Parse.
func parseXMLTVTime(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	end := 0
	for end < len(value) && value[end] >= '0' && value[end] <= '9' {
		end++
	}
	if end != 12 && end != 14 {
		return time.Time{}, false
	}
	year := int(value[0]-'0')*1000 + int(value[1]-'0')*100 + int(value[2]-'0')*10 + int(value[3]-'0')
	month := int(value[4]-'0')*10 + int(value[5]-'0')
	day := int(value[6]-'0')*10 + int(value[7]-'0')
	hour := int(value[8]-'0')*10 + int(value[9]-'0')
	minute := int(value[10]-'0')*10 + int(value[11]-'0')
	second := 0
	if end == 14 {
		second = int(value[12]-'0')*10 + int(value[13]-'0')
	}
	if month < 1 || month > 12 || day < 1 || day > xmltvDaysIn(month, year) ||
		hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, false
	}
	zone := strings.TrimSpace(value[end:])
	if zone == "" {
		return time.Date(year, time.Month(month), day, hour, minute, second, 0, time.UTC), true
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
	t := time.Date(year, time.Month(month), day, hour, minute, second, 0, xmltvFixedZone(offset))
	// time.Parse prefers time.Local when the numeric offset matches the local
	// zone at that instant; mirror it so Location and zone names stay identical.
	if _, localOffset := t.In(time.Local).Zone(); localOffset == offset {
		t = t.In(time.Local)
	}
	return t, true
}
