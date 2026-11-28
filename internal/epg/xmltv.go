package epg

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

const maxXMLTVBytes = 256 << 20

// ParseXMLTV parses an XMLTV feed, detecting gzip by its signature. Malformed
// documents are replayed through the tolerant scanner.
func ParseXMLTV(r io.Reader) (*Guide, error) {
	started := time.Now()
	reader, closeReader, err := openEPGReader(r)
	if err != nil {
		return nil, err
	}
	defer closeReader()
	return parseXMLTV(reader, started)
}

func openEPGReader(r io.Reader) (*bufio.Reader, func(), error) {
	reader := bufio.NewReader(r)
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
	return bufio.NewReader(gz), func() { _ = gz.Close() }, nil
}

func parseXMLTV(r io.Reader, started time.Time) (*Guide, error) {
	return parseXMLTVWithLimit(r, maxXMLTVBytes, started)
}

func parseXMLTVWithLimit(r io.Reader, limit int64, started time.Time) (*Guide, error) {
	if limit < 0 {
		return nil, errXMLTVResponseTooLarge
	}
	limited := &io.LimitedReader{R: r, N: limit + 1}
	tracked := &xmltvReader{Reader: limited}
	var replay bytes.Buffer
	stream := io.TeeReader(tracked, &replay)
	builder, strictErr := decodeXMLTV(stream)
	if tracked.err != nil {
		return nil, fmt.Errorf("read XMLTV feed: %w", tracked.err)
	}
	if limited.N == 0 {
		return nil, errXMLTVResponseTooLarge
	}
	if strictErr != nil || len(builder.guide.ProgramsByChannel) == 0 {
		if errors.Is(strictErr, errTooManyProgrammes) {
			return nil, errTooManyProgrammes
		}
		if _, err := io.Copy(io.Discard, stream); err != nil {
			return nil, fmt.Errorf("read XMLTV feed: %w", err)
		}
		if limited.N == 0 {
			return nil, errXMLTVResponseTooLarge
		}
		if trimmed := jsonWithoutBOM(replay.Bytes()); len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
			if isJSONPayload(trimmed) {
				return nil, errDIYPResponse
			}
			if strictErr != nil {
				return nil, fmt.Errorf("parse XMLTV feed: %w", strictErr)
			}
			return nil, errDIYPResponse
		}
		hybrid, hybridErr := (HybridScanner{}).scan(replay.String())
		if hybridErr != nil {
			return nil, hybridErr
		}
		if len(hybrid.guide.ProgramsByChannel) > 0 {
			builder = hybrid
		} else if strictErr != nil {
			return nil, fmt.Errorf("parse XMLTV feed: %w", strictErr)
		}
	}
	return builder.finish(started), nil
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

type xmlChannel struct {
	ID    string   `xml:"id,attr"`
	Names []string `xml:"display-name"`
}

type xmlProgramme struct {
	Start     string   `xml:"start,attr"`
	Stop      string   `xml:"stop,attr"`
	ChannelID string   `xml:"channel,attr"`
	Titles    []string `xml:"title"`
	Descs     []string `xml:"desc"`
}

func decodeXMLTV(r io.Reader) (*xmltvBuilder, error) {
	builder := newXMLTVBuilder()
	d := xml.NewDecoder(r)
	var root, closed bool
	for {
		token, err := d.Token()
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
				var ch xmlChannel
				if err := d.DecodeElement(&ch, &token); err != nil {
					return nil, err
				}
				builder.addChannel(ch.ID, ch.Names)
			case "programme":
				var p xmlProgramme
				if err := d.DecodeElement(&p, &token); err != nil {
					return nil, err
				}
				if err := builder.addProgramme(p.Start, p.Stop, p.ChannelID, firstText(p.Titles), firstText(p.Descs)); err != nil {
					return nil, err
				}
			default:
				if err := d.Skip(); err != nil {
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

var xmltvNamedZoneOffsets = map[string]string{
	"UTC":  "+0000",
	"GMT":  "+0000",
	"Z":    "+0000",
	"BST":  "+0100",
	"CET":  "+0100",
	"CEST": "+0200",
	"EET":  "+0200",
	"EEST": "+0300",
	"MSK":  "+0300",
	"IST":  "+0530",
	"HKT":  "+0800",
	"SGT":  "+0800",
	"JST":  "+0900",
	"KST":  "+0900",
	"EST":  "-0500",
	"EDT":  "-0400",
	"CDT":  "-0500",
	"MST":  "-0700",
	"MDT":  "-0600",
	"PST":  "-0800",
	"PDT":  "-0700",
}

// xmltvOffsetLayout validates an XMLTV numeric offset (+HHMM, -HHMM, +HH:MM or
// -HH:MM) and returns the Go layout suffix with the value to parse. Hours must
// be 00..23 and minutes 00..59, so malformed offsets such as +2400 or +0060 are
// rejected instead of silently shifting the programme to another day.
func xmltvOffsetLayout(zone string) (layout, value string, ok bool) {
	if len(zone) < 2 {
		return "", "", false
	}
	sign := zone[0]
	if sign != '+' && sign != '-' {
		return "", "", false
	}
	digits := zone[1:]
	colon := false
	if len(digits) == 5 && digits[2] == ':' {
		colon = true
		digits = digits[:2] + digits[3:]
	}
	if len(digits) != 4 {
		return "", "", false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return "", "", false
		}
	}
	hour := int(digits[0]-'0')*10 + int(digits[1]-'0')
	minute := int(digits[2]-'0')*10 + int(digits[3]-'0')
	if hour > 23 || minute > 59 {
		return "", "", false
	}
	if colon {
		return "Z07:00", zone, true
	}
	return "Z0700", string(sign) + digits, true
}

func parseXMLTVTime(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	end := 0
	for end < len(value) && value[end] >= '0' && value[end] <= '9' {
		end++
	}
	var layout string
	switch end {
	case 12:
		layout = "200601021504"
	case 14:
		layout = "20060102150405"
	default:
		return time.Time{}, false
	}
	zone := strings.TrimSpace(value[end:])
	switch {
	case zone == "":
		value = value[:end]
	case zone[0] == '+' || zone[0] == '-':
		offsetLayout, normalized, ok := xmltvOffsetLayout(zone)
		if !ok {
			return time.Time{}, false
		}
		layout += offsetLayout
		value = value[:end] + normalized
	default:
		// Only known abbreviations resolve; arbitrary text must not silently
		// fall back to UTC.
		offset, known := xmltvNamedZoneOffsets[strings.ToUpper(zone)]
		if !known {
			return time.Time{}, false
		}
		layout += "Z0700"
		value = value[:end] + offset
	}
	t, err := time.Parse(layout, value)
	return t, err == nil
}
