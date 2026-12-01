package epg

import (
	"bytes"
	"context"
	"errors"
	"html"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/unicode"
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
	data, err = decodeHybridCharset(data)
	if err != nil {
		return nil, err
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

// decodeHybridCharset transcodes a captured feed according to its XML
// declaration. The tolerant scanner walks raw bytes, so without this step a
// GBK, GB18030, Big5 or Windows-1252 XMLTV feed would have every non-ASCII rune
// replaced by U+FFFD. The strict decoder never needs this: encoding/xml hands
// non-UTF-8 input to xmltvCharsetReader itself.
//
// The decoded output is bounded by maxHybridScanBytes so a hostile declaration
// cannot expand a captured feed past the size the scanner already agreed to
// hold; that error is reported as the ordinary size-limit failure. A label this
// package cannot decode leaves the feed as captured, so the scanner still
// recovers the ASCII structure of a damaged declaration.
func decodeHybridCharset(data []byte) ([]byte, error) {
	if endian, ok := utf16ByteOrder(data); ok {
		// A feed that reaches the scanner still UTF-16 encoded was never run
		// through openEPGReader, which normally normalizes it.
		decoder := unicode.UTF16(endian, unicode.UseBOM).NewDecoder()
		return boundedHybridTranscode(decoder.Reader(bytes.NewReader(data)), data)
	}
	label := declaredXMLCharset(data)
	if label == "" || isUTF8Charset(label) {
		return data, nil
	}
	reader, err := xmltvCharsetReader(label, bytes.NewReader(data))
	if err != nil {
		return data, nil
	}
	return boundedHybridTranscode(reader, data)
}

// boundedHybridTranscode drains a charset decoder, reporting the size-limit
// error when its output would pass maxHybridScanBytes and falling back to the
// captured bytes when the decoder itself fails.
func boundedHybridTranscode(reader io.Reader, original []byte) ([]byte, error) {
	decoded, err := io.ReadAll(io.LimitReader(reader, maxHybridScanBytes+1))
	if len(decoded) > maxHybridScanBytes {
		return nil, errXMLTVResponseTooLarge
	}
	if err != nil {
		return original, nil
	}
	return decoded, nil
}

// utf16ByteOrder reports whether data starts with a UTF-16 byte order mark or
// with the '<' of an XML declaration in either UTF-16 byte order.
func utf16ByteOrder(data []byte) (unicode.Endianness, bool) {
	prefix := data[:min(4, len(data))]
	switch {
	case bytes.HasPrefix(prefix, []byte{0xfe, 0xff}), bytes.HasPrefix(prefix, []byte{0, '<'}):
		return unicode.BigEndian, true
	case bytes.HasPrefix(prefix, []byte{0xff, 0xfe}), bytes.HasPrefix(prefix, []byte{'<', 0}):
		return unicode.LittleEndian, true
	}
	return unicode.BigEndian, false
}

// declaredXMLCharset extracts the encoding pseudo-attribute from a leading
// <?xml ...?> declaration. It accepts both quoting styles and tolerates case
// differences in the declaration and its pseudo-attributes.
func declaredXMLCharset(data []byte) string {
	const space = " \t\r\n"
	trimmed := bytes.TrimLeft(data, space)
	trimmed = bytes.TrimLeft(bytes.TrimPrefix(trimmed, []byte("\xef\xbb\xbf")), space)
	rest, ok := bytes.CutPrefix(trimmed, []byte("<?"))
	if !ok || len(rest) < 4 || !bytes.EqualFold(rest[:3], []byte("xml")) ||
		!strings.ContainsRune(space, rune(rest[3])) {
		return ""
	}
	decl, _, ok := bytes.Cut(rest[3:], []byte("?>"))
	if !ok {
		return ""
	}
	for decl = bytes.TrimLeft(decl, space); len(decl) > 0; decl = bytes.TrimLeft(decl, space) {
		end := bytes.IndexAny(decl, space+"=")
		if end <= 0 {
			return ""
		}
		key := decl[:end]
		rest, ok := bytes.CutPrefix(bytes.TrimLeft(decl[end:], space), []byte("="))
		if !ok {
			return ""
		}
		rest = bytes.TrimLeft(rest, space)
		if len(rest) == 0 || (rest[0] != '"' && rest[0] != '\'') {
			return ""
		}
		value, remainder, ok := bytes.Cut(rest[1:], rest[:1])
		if !ok {
			return ""
		}
		if bytes.EqualFold(key, []byte("encoding")) {
			return strings.ToLower(string(bytes.Trim(value, space)))
		}
		decl = remainder
	}
	return ""
}

func isUTF8Charset(label string) bool {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "utf-8", "utf8", "us-ascii", "ascii":
		return true
	}
	return false
}

type hybridRecord struct {
	kind, id, start, stop string
	names                 []string
	title, desc           string
}

func (s HybridScanner) scan(data []byte) (*xmltvBuilder, error) {
	return s.scanContext(context.Background(), data)
}
func (s HybridScanner) scanContext(ctx context.Context, data []byte) (*xmltvBuilder, error) {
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
	var content bytes.Buffer
	var textLimit int
	finishField := func() {
		value := string(bytes.TrimSpace(cutUTF8(content.Bytes(), textLimit)))
		switch field {
		case "name":
			record.names = append(record.names, value)
		case "title":
			if record.title == "" {
				record.title = value
			}
		case "desc":
			if record.desc == "" {
				record.desc = value
			}
		}
		if content.Cap() > 64<<10 {
			content = bytes.Buffer{}
		} else {
			content.Reset()
		}
		field, fieldClose = "", ""
	}
	finishRecord := func() error {
		finishField()
		var err error
		switch record.kind {
		case channelOpen:
			err = builder.addChannel(record.id, record.names)
		case programmeOpen:
			err = builder.addProgramme(record.start, record.stop, record.id, record.title, record.desc)
		}
		record = hybridRecord{}
		return err
	}
	appendText := func(value []byte, literal bool) {
		if field == "" || len(value) == 0 ||
			field == "title" && record.title != "" || field == "desc" && record.desc != "" {
			return
		}
		room := textLimit + utf8.UTFMax - 1 - content.Len()
		if room <= 0 {
			return
		}
		if (literal || bytes.IndexByte(value, '&') < 0) && utf8.Valid(value) {
			content.Write(value[:min(len(value), room)])
			return
		}
		decoded := string(value)
		if !literal {
			decoded = html.UnescapeString(decoded)
		}
		decoded = strings.ToValidUTF8(decoded, "\uFFFD")
		content.WriteString(decoded[:min(len(decoded), room)])
	}
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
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
			attrs := hybridAttrs(tag.attrs, idAttr)
			record = hybridRecord{kind: channelOpen, id: attrs[0]}
			if tag.selfClosing {
				if err := finishRecord(); err != nil {
					return nil, err
				}
			}
		case bytes.EqualFold(tag.name, []byte(programmeOpen)):
			if err := finishRecord(); err != nil {
				return nil, err
			}
			attrs := hybridAttrs(tag.attrs, channelAttr, startAttr, stopAttr)
			record = hybridRecord{kind: programmeOpen, id: attrs[0], start: attrs[1], stop: attrs[2]}
			if tag.selfClosing {
				if err := finishRecord(); err != nil {
					return nil, err
				}
			}
		case record.kind == channelOpen && bytes.EqualFold(tag.name, []byte(nameOpen)):
			finishField()
			field, fieldClose, textLimit = "name", nameClose, maxHybridScanBytes
		case record.kind == programmeOpen && bytes.EqualFold(tag.name, []byte(titleOpen)):
			finishField()
			field, fieldClose, textLimit = "title", titleClose, maxProgrammeTitleBytes
		case record.kind == programmeOpen && bytes.EqualFold(tag.name, []byte("desc")):
			finishField()
			field, fieldClose, textLimit = "desc", "desc", builder.descriptionLimit()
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

// hybridAttrs reads the first occurrence of each requested name in one pass.
// A record needs at most three attributes.
func hybridAttrs(attrs []byte, names ...string) (values [3]string) {
	var found [3]bool
	remaining := len(names)
	for attrs = bytes.TrimSpace(attrs); len(attrs) > 0 && remaining > 0; attrs = bytes.TrimSpace(attrs) {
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
			break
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
		for i, name := range names {
			if !found[i] && bytes.EqualFold(key, []byte(name)) {
				// Attribute values can outlive the input as IDs or raw timestamps.
				values[i] = strings.ToValidUTF8(html.UnescapeString(string(value)), "\uFFFD")
				found[i] = true
				remaining--
			}
		}
	}
	return values
}
