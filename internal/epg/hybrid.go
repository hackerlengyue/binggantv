package epg

import (
	"bytes"
	"errors"
	"html"
	"io"
	"strings"
	"time"
	"unicode/utf8"
)

// HybridScanner extracts XMLTV records from feeds with damaged XML structure.
// Tag and attribute names can be overridden independently. Empty fields use
// the standard XMLTV names.
type HybridScanner struct {
	ChannelOpenTag, ChannelCloseTag          string
	ProgrammeOpenTag, ProgrammeCloseTag      string
	TitleOpenTag, TitleCloseTag              string
	DisplayNameOpenTag, DisplayNameCloseTag  string
	IDAttr, StartAttr, StopAttr, ChannelAttr string
}

// Parse scans a plain or gzip-compressed feed using this scanner's tag names.
// The whole decompressed feed is captured before scanning, so the capture is
// capped at maxHybridScanBytes: a hostile gzip bomb is rejected instead of
// being expanded into hundreds of MiB of heap.
func (s HybridScanner) Parse(r io.Reader) (*Guide, error) {
	if r == nil {
		return nil, errors.New("empty XMLTV reader")
	}
	started := time.Now()
	limit := int64(maxHybridScanBytes)
	rawLimited := &cappedReader{
		r:         r,
		remaining: limit + maxCompressedOverheadBytes,
		err:       errXMLTVResponseTooLarge,
	}
	reader, closeReader, err := openEPGReader(rawLimited)
	if err != nil {
		if errors.Is(err, errXMLTVResponseTooLarge) {
			return nil, errXMLTVResponseTooLarge
		}
		return nil, err
	}
	defer closeReader()
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		if errors.Is(err, errXMLTVResponseTooLarge) {
			return nil, errXMLTVResponseTooLarge
		}
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errXMLTVResponseTooLarge
	}
	if isJSONPayload(data) {
		return nil, errors.New("no XMLTV records recovered")
	}
	builder, err := s.scan(data)
	if err != nil {
		return nil, err
	}
	if len(builder.guide.Channels) == 0 && len(builder.guide.ProgramsByChannel) == 0 {
		return nil, errors.New("no XMLTV records recovered")
	}
	return builder.finish(started), nil
}

func scannerName(name, fallback string) string {
	name = strings.Trim(name, " \t\r\n</>=")
	if name == "" {
		return fallback
	}
	return xmlLocalName(name)
}

type hybridRecord struct {
	kind, id, start, stop string
	names, titles, descs  []string
}

func (s HybridScanner) scan(data []byte) (*xmltvBuilder, error) {
	channelOpen := scannerName(s.ChannelOpenTag, "channel")
	channelClose := scannerName(s.ChannelCloseTag, channelOpen)
	programmeOpen := scannerName(s.ProgrammeOpenTag, "programme")
	programmeClose := scannerName(s.ProgrammeCloseTag, programmeOpen)
	titleOpen := scannerName(s.TitleOpenTag, "title")
	titleClose := scannerName(s.TitleCloseTag, titleOpen)
	nameOpen := scannerName(s.DisplayNameOpenTag, "display-name")
	nameClose := scannerName(s.DisplayNameCloseTag, nameOpen)
	idAttr := scannerName(s.IDAttr, "id")
	startAttr := scannerName(s.StartAttr, "start")
	stopAttr := scannerName(s.StopAttr, "stop")
	channelAttr := scannerName(s.ChannelAttr, "channel")

	builder := newXMLTVBuilder()
	var record hybridRecord
	var field, fieldClose string
	var content strings.Builder
	finishField := func() {
		value := strings.TrimSpace(content.String())
		if len(value) != content.Len() {
			value = strings.Clone(value)
		}
		switch field {
		case "name":
			record.names = append(record.names, value)
		case "title":
			record.titles = append(record.titles, value)
		case "desc":
			record.descs = append(record.descs, value)
		}
		content.Reset()
		field, fieldClose = "", ""
	}
	finishRecord := func() error {
		finishField()
		var err error
		switch record.kind {
		case channelOpen:
			err = builder.addChannel(record.id, record.names)
		case programmeOpen:
			err = builder.addProgramme(record.start, record.stop, record.id, firstText(record.titles), firstText(record.descs))
		}
		record = hybridRecord{}
		return err
	}
	appendText := func(value []byte, literal bool) {
		if field == "" || len(value) == 0 {
			return
		}
		if (literal || bytes.IndexByte(value, '&') < 0) && utf8.Valid(value) {
			content.Write(value)
			return
		}
		decoded := string(value)
		if !literal {
			decoded = html.UnescapeString(decoded)
		}
		content.WriteString(strings.ToValidUTF8(decoded, "\uFFFD"))
	}
	for len(data) > 0 {
		i := bytes.IndexByte(data, '<')
		if i < 0 {
			appendText(data, false)
			break
		}
		appendText(data[:i], false)
		data = data[i:]
		if bytes.HasPrefix(data, []byte("<![CDATA[")) {
			value, rest, _ := bytes.Cut(data[len("<![CDATA["):], []byte("]]>"))
			appendText(value, true)
			data = rest
			continue
		}
		if bytes.HasPrefix(data, []byte("<!--")) {
			_, data, _ = bytes.Cut(data[len("<!--"):], []byte("-->"))
			continue
		}
		if bytes.HasPrefix(data, []byte("<?")) {
			_, data, _ = bytes.Cut(data[2:], []byte("?>"))
			continue
		}
		tag, consumed := readHybridTag(data)
		data = data[consumed:]
		if len(tag.name) == 0 {
			if consumed == 1 {
				appendText([]byte("<"), true)
			}
			continue
		}
		if tag.closing {
			switch {
			case record.kind == channelOpen && bytes.EqualFold(tag.name, []byte(channelClose)),
				record.kind == programmeOpen && bytes.EqualFold(tag.name, []byte(programmeClose)):
				if err := finishRecord(); err != nil {
					return nil, err
				}
			case field != "" && bytes.EqualFold(tag.name, []byte(fieldClose)):
				finishField()
			}
			continue
		}
		switch {
		case bytes.EqualFold(tag.name, []byte(channelOpen)):
			if err := finishRecord(); err != nil {
				return nil, err
			}
			record = hybridRecord{kind: channelOpen, id: hybridAttr(tag.attrs, idAttr)}
			if tag.selfClosing {
				if err := finishRecord(); err != nil {
					return nil, err
				}
			}
		case bytes.EqualFold(tag.name, []byte(programmeOpen)):
			if err := finishRecord(); err != nil {
				return nil, err
			}
			record = hybridRecord{
				kind: programmeOpen, id: hybridAttr(tag.attrs, channelAttr),
				start: hybridAttr(tag.attrs, startAttr), stop: hybridAttr(tag.attrs, stopAttr),
			}
			if tag.selfClosing {
				if err := finishRecord(); err != nil {
					return nil, err
				}
			}
		case record.kind == channelOpen && bytes.EqualFold(tag.name, []byte(nameOpen)):
			finishField()
			field, fieldClose = "name", nameClose
		case record.kind == programmeOpen && bytes.EqualFold(tag.name, []byte(titleOpen)):
			finishField()
			field, fieldClose = "title", titleClose
		case record.kind == programmeOpen && bytes.EqualFold(tag.name, []byte("desc")):
			finishField()
			field, fieldClose = "desc", "desc"
		default:
			continue
		}
		if tag.selfClosing {
			finishField()
		}
	}
	if err := finishRecord(); err != nil {
		return nil, err
	}
	return builder, nil
}

type hybridTag struct {
	name, attrs          []byte
	closing, selfClosing bool
}

// readHybridTag consumes a tag or advances to the next possible tag boundary.
func readHybridTag(data []byte) (hybridTag, int) {
	var tag hybridTag
	start := 1
	if len(data) > start && data[start] == '/' {
		tag.closing = true
		start++
	}
	if len(data) > start && data[start] == '!' {
		return hybridTag{}, skipXMLDirective(data)
	}
	if len(data) <= start || !xmlNameStart(data[start]) {
		return hybridTag{}, 1
	}
	end := start + 1
	for end < len(data) && xmlNameByte(data[end]) {
		end++
	}
	var quote byte
	for i := end; i < len(data); i++ {
		c := data[i]
		switch {
		case c == '<':
			return hybridTag{}, i
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '>':
			name := data[start:end]
			tag.name = name[bytes.LastIndexByte(name, ':')+1:]
			tag.attrs = bytes.TrimSpace(data[end:i])
			tag.attrs, tag.selfClosing = bytes.CutSuffix(tag.attrs, []byte("/"))
			return tag, i + 1
		}
	}
	return hybridTag{}, len(data)
}

func skipXMLDirective(data []byte) int {
	var quote byte
	depth := 0
	for i := 2; i < len(data); i++ {
		c := data[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case bytes.HasPrefix(data[i:], []byte("<!--")):
			end := bytes.Index(data[i+4:], []byte("-->"))
			if end < 0 {
				return len(data)
			}
			i += 4 + end + 2
		case bytes.HasPrefix(data[i:], []byte("<?")):
			end := bytes.Index(data[i+2:], []byte("?>"))
			if end < 0 {
				return len(data)
			}
			i += 2 + end + 1
		case c == '"' || c == '\'':
			quote = c
		case c == '[':
			depth++
		case c == ']':
			depth = max(0, depth-1)
		case c == '>' && depth == 0:
			return i + 1
		}
	}
	return len(data)
}

func xmlLocalName(name string) string {
	return name[strings.LastIndexByte(name, ':')+1:]
}

func xmlNameStart(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80 || b == '_' || b == ':'
}

func xmlNameByte(b byte) bool {
	return xmlNameStart(b) || b >= '0' && b <= '9' || b == '-' || b == '.'
}

func hybridAttr(attrs []byte, name string) string {
	for attrs = bytes.TrimSpace(attrs); len(attrs) > 0; attrs = bytes.TrimSpace(attrs) {
		n := 0
		for n < len(attrs) && xmlNameByte(attrs[n]) {
			n++
		}
		if n == 0 {
			attrs = attrs[1:]
			continue
		}
		key := attrs[bytes.LastIndexByte(attrs[:n], ':')+1 : n]
		attrs = bytes.TrimLeft(attrs[n:], " \t\r\n")
		remainder, ok := bytes.CutPrefix(attrs, []byte("="))
		if !ok {
			continue
		}
		attrs = bytes.TrimLeft(remainder, " \t\r\n")
		if len(attrs) == 0 {
			return ""
		}
		var value []byte
		if attrs[0] == '"' || attrs[0] == '\'' {
			value, attrs, _ = bytes.Cut(attrs[1:], attrs[:1])
		} else {
			end := bytes.IndexAny(attrs, " \t\r\n")
			if end < 0 {
				end = len(attrs)
			}
			value, attrs = attrs[:end], attrs[end:]
		}
		if bytes.EqualFold(key, []byte(name)) {
			// Attribute values can outlive the input as IDs or raw timestamps.
			return strings.ToValidUTF8(html.UnescapeString(string(value)), "\uFFFD")
		}
	}
	return ""
}
