package epg

import (
	"errors"
	"html"
	"io"
	"strings"
	"time"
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
func (s HybridScanner) Parse(r io.Reader) (*Guide, error) {
	if r == nil {
		return nil, errors.New("empty XMLTV reader")
	}
	started := time.Now()
	rawLimited := &cappedReader{
		r:         r,
		remaining: maxXMLTVBytes + maxCompressedOverheadBytes,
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
	data, err := io.ReadAll(io.LimitReader(reader, maxXMLTVBytes+1))
	if err != nil {
		if errors.Is(err, errXMLTVResponseTooLarge) {
			return nil, errXMLTVResponseTooLarge
		}
		return nil, err
	}
	if len(data) > maxXMLTVBytes {
		return nil, errXMLTVResponseTooLarge
	}
	if isJSONPayload(data) {
		return nil, errors.New("no XMLTV records recovered")
	}
	builder, err := s.scan(string(data))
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

func (s HybridScanner) scan(data string) (*xmltvBuilder, error) {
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
			builder.addChannel(record.id, record.names)
		case programmeOpen:
			err = builder.addProgramme(record.start, record.stop, record.id, firstText(record.titles), firstText(record.descs))
		}
		record = hybridRecord{}
		return err
	}
	appendText := func(value string, literal bool) {
		if field == "" {
			return
		}
		if !literal {
			value = html.UnescapeString(value)
		}
		content.WriteString(strings.ToValidUTF8(value, "\uFFFD"))
	}
	for len(data) > 0 {
		i := strings.IndexByte(data, '<')
		if i < 0 {
			appendText(data, false)
			break
		}
		appendText(data[:i], false)
		data = data[i:]
		if strings.HasPrefix(data, "<![CDATA[") {
			value, rest, _ := strings.Cut(data[len("<![CDATA["):], "]]>")
			appendText(value, true)
			data = rest
			continue
		}
		if strings.HasPrefix(data, "<!--") {
			_, data, _ = strings.Cut(data[len("<!--"):], "-->")
			continue
		}
		if strings.HasPrefix(data, "<?") {
			_, data, _ = strings.Cut(data[2:], "?>")
			continue
		}
		tag, consumed := readHybridTag(data)
		data = data[consumed:]
		if tag.name == "" {
			if consumed == 1 {
				appendText("<", true)
			}
			continue
		}
		if tag.closing {
			switch {
			case record.kind == channelOpen && strings.EqualFold(tag.name, channelClose),
				record.kind == programmeOpen && strings.EqualFold(tag.name, programmeClose):
				if err := finishRecord(); err != nil {
					return nil, err
				}
			case field != "" && strings.EqualFold(tag.name, fieldClose):
				finishField()
			}
			continue
		}
		switch {
		case strings.EqualFold(tag.name, channelOpen):
			if err := finishRecord(); err != nil {
				return nil, err
			}
			record = hybridRecord{kind: channelOpen, id: hybridAttr(tag.attrs, idAttr)}
			if tag.selfClosing {
				if err := finishRecord(); err != nil {
					return nil, err
				}
			}
		case strings.EqualFold(tag.name, programmeOpen):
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
		case record.kind == channelOpen && strings.EqualFold(tag.name, nameOpen):
			finishField()
			field, fieldClose = "name", nameClose
		case record.kind == programmeOpen && strings.EqualFold(tag.name, titleOpen):
			finishField()
			field, fieldClose = "title", titleClose
		case record.kind == programmeOpen && strings.EqualFold(tag.name, "desc"):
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
	name, attrs          string
	closing, selfClosing bool
}

// readHybridTag consumes a tag or advances to the next possible tag boundary.
func readHybridTag(data string) (hybridTag, int) {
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
			tag.name = xmlLocalName(data[start:end])
			tag.attrs = strings.TrimSpace(data[end:i])
			tag.attrs, tag.selfClosing = strings.CutSuffix(tag.attrs, "/")
			return tag, i + 1
		}
	}
	return hybridTag{}, len(data)
}

func skipXMLDirective(data string) int {
	var quote byte
	depth := 0
	for i := 2; i < len(data); i++ {
		c := data[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case strings.HasPrefix(data[i:], "<!--"):
			end := strings.Index(data[i+4:], "-->")
			if end < 0 {
				return len(data)
			}
			i += 4 + end + 2
		case strings.HasPrefix(data[i:], "<?"):
			end := strings.Index(data[i+2:], "?>")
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

func hybridAttr(attrs, name string) string {
	for attrs = strings.TrimSpace(attrs); len(attrs) > 0; attrs = strings.TrimSpace(attrs) {
		n := 0
		for n < len(attrs) && xmlNameByte(attrs[n]) {
			n++
		}
		if n == 0 {
			attrs = attrs[1:]
			continue
		}
		key := xmlLocalName(attrs[:n])
		attrs = strings.TrimLeft(attrs[n:], " \t\r\n")
		remainder, ok := strings.CutPrefix(attrs, "=")
		if !ok {
			continue
		}
		attrs = strings.TrimLeft(remainder, " \t\r\n")
		if attrs == "" {
			return ""
		}
		var value string
		if attrs[0] == '"' || attrs[0] == '\'' {
			value, attrs, _ = strings.Cut(attrs[1:], attrs[:1])
		} else {
			end := strings.IndexAny(attrs, " \t\r\n")
			if end < 0 {
				end = len(attrs)
			}
			value, attrs = attrs[:end], attrs[end:]
		}
		if strings.EqualFold(key, name) {
			return strings.ToValidUTF8(html.UnescapeString(value), "\uFFFD")
		}
	}
	return ""
}
