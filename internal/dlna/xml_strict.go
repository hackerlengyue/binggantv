package dlna

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// This file implements the strict XML 1.0 (Fifth Edition) + Namespaces in
// XML 1.0 reader shared by DIDL-Lite metadata validation/title extraction and
// SOAP envelope validation. It exists because encoding/xml is noticeably more
// lenient than the specifications:
//
//   - its name tables stop at the XML 1.0 Fourth Edition repertoire, so valid
//     Fifth Edition names such as U+10400, U+0370, or U+200C are rejected;
//   - adjacent attributes with no separating whitespace are accepted;
//   - numeric character references to surrogates, #x0, #xFFFE, or #xFFFF are
//     accepted;
//   - invalid UTF-8 inside comments and processing instructions is accepted;
//   - namespace prefixes are never checked for declaration.
//
// The reader below validates the entire document before either caller uses it,
// so a document that survives it satisfies the XML 1.0 Char production, XML
// name productions (Fifth Edition), XML 1.0 §3.1 attribute separation, XML
// character reference restrictions, and XML Namespaces 1.0 prefix scoping.

const (
	// maxStrictXMLDepth bounds element nesting. DIDL/SOAP documents are a few
	// levels deep; the cap keeps hostile input from exhausting the stack.
	maxStrictXMLDepth = 1024
	// maxStrictXMLElements bounds the element count of one document.
	maxStrictXMLElements = 100000
)

// strictXMLNodeKind identifies one node of a parsed document.
type strictXMLNodeKind uint8

const (
	strictXMLNodeElement strictXMLNodeKind = iota
	strictXMLNodeText
	strictXMLNodeComment
	strictXMLNodeProcInst
)

// strictXMLNode is one child of an element. Exactly one of Element, Data, or
// Target is meaningful depending on Kind. Comment and processing-instruction
// nodes carry their decoded body in Data (and the PI target in Target).
type strictXMLNode struct {
	Kind    strictXMLNodeKind
	Element *strictXMLElement
	Data    string
	Target  string
}

// strictXMLAttr is one decoded attribute. Name.Space is the resolved namespace
// URI (empty for an unprefixed attribute); namespace declarations keep the
// same spelling encoding/xml uses: a prefixed declaration is Space "xmlns"
// with the prefix in Local, and a default declaration is the unprefixed
// attribute "xmlns".
type strictXMLAttr struct {
	Name   xml.Name
	Prefix string
	Local  string
	Value  string
}

// strictXMLRawAttr is one attribute as written, before namespace resolution.
type strictXMLRawAttr struct {
	name  string
	value string
}

// strictXMLElement is one parsed element. rawInner is the literal source text
// between the start and end tags, used to expose the SOAP action element's
// content. It is a subslice of the document bytes rather than a copy, so a
// deeply nested document costs no per-level copying.
type strictXMLElement struct {
	Name   xml.Name
	Prefix string
	Local  string
	Attrs  []strictXMLAttr
	Nodes  []strictXMLNode

	rawInner []byte
	// textNode indexes the Nodes entry that consecutive character data is
	// accumulating into; the node's Data is materialized once, when the
	// element closes, so an element with many text runs stays linear.
	textNode int
	textBuf  strings.Builder
}

// strictXMLDocument is one well-formed document with exactly one root.
type strictXMLDocument struct {
	Root *strictXMLElement
}

// strictXMLOptions carries the caller's extra content policy. forbidRune is
// applied to every decoded character-data run, attribute value, comment, and
// processing instruction of the document, which is where DIDL-Lite forbids
// control and bidi formatting runes (raw and numeric-reference alike).
// forbidProcInst rejects every processing instruction except a valid leading
// XML declaration, which SOAP 1.1 §3 requires. bom records that the caller
// stripped one UTF-8 BOM before parsing, so the encoding declaration can be
// validated against XML 1.0 §4.3.3. The rest are zero-valued when a caller only
// needs syntax and namespace validation.
type strictXMLOptions struct {
	forbidRune     func(string) bool
	forbidProcInst bool
	bom            bool
}

func (o strictXMLOptions) check(value string) error {
	if o.forbidRune != nil && o.forbidRune(value) {
		return errors.New("document contains a forbidden character")
	}
	return nil
}

// parseStrictXML parses and validates one complete XML document. A UTF-8 BOM
// is not part of the XML grammar: callers that accept one must strip exactly
// one before parsing, so a doubled or misplaced BOM is rejected here.
func parseStrictXML(src []byte) (*strictXMLDocument, error) {
	return parseStrictXMLWithOptions(src, strictXMLOptions{})
}

func parseStrictXMLWithOptions(src []byte, opts strictXMLOptions) (*strictXMLDocument, error) {
	if !utf8.Valid(src) {
		return nil, errors.New("document is not valid UTF-8")
	}
	for offset := 0; offset < len(src); {
		r, size := utf8.DecodeRune(src[offset:])
		if !isXMLChar(r) {
			return nil, fmt.Errorf("document contains invalid XML character U+%04X", r)
		}
		offset += size
	}
	p := &strictXMLParser{
		src:  src,
		opts: opts,
		ns:   map[string]string{"xml": xmlNamespaceURI},
	}
	return p.parseDocument()
}

// isXMLChar reports whether r belongs to the XML 1.0 Char production:
//
//	#x9 | #xA | #xD | [#x20-#xD7FF] | [#xE000-#xFFFD] | [#x10000-#x10FFFF]
//
// The surrogate range, #x0, and the two noncharacters #xFFFE/#xFFFF are
// deliberately excluded.
func isXMLChar(r rune) bool {
	return r == 0x9 || r == 0xA || r == 0xD ||
		(0x20 <= r && r <= 0xD7FF) ||
		(0xE000 <= r && r <= 0xFFFD) ||
		(0x10000 <= r && r <= 0x10FFFF)
}

// isXMLNameStartChar reports whether r may start an XML 1.0 Fifth Edition Name
// (the NCName production plus the namespace separator).
func isXMLNameStartChar(r rune) bool {
	return r == ':' || isXMLNCNameStartChar(r)
}

// isXMLNameChar reports whether r may continue an XML 1.0 Fifth Edition Name.
func isXMLNameChar(r rune) bool {
	return r == ':' || isXMLNCNameChar(r)
}

// splitXMLQName splits a raw element or attribute name into an optional prefix
// and a local part, enforcing the Namespaces in XML 1.0 QName production: at
// most one colon and an NCName on both sides.
func splitXMLQName(raw string) (prefix, local string, err error) {
	if colon := strings.IndexByte(raw, ':'); colon >= 0 {
		prefix, local = raw[:colon], raw[colon+1:]
		if prefix == "" || local == "" || strings.IndexByte(local, ':') >= 0 ||
			!isXMLNCName(prefix) || !isXMLNCName(local) {
			return "", "", fmt.Errorf("invalid qualified name %q", raw)
		}
		return prefix, local, nil
	}
	if !isXMLNCName(raw) {
		return "", "", fmt.Errorf("invalid qualified name %q", raw)
	}
	return "", raw, nil
}

// namespaceScope records one prefix binding that an element declared, so the
// binding can be restored when the element ends.
type strictXMNSScope struct {
	prefix string
	prev   string
	had    bool
}

type strictXMLParser struct {
	src      []byte
	pos      int
	depth    int
	elements int
	opts     strictXMLOptions
	ns       map[string]string
}

func (p *strictXMLParser) eof() bool { return p.pos >= len(p.src) }

func (p *strictXMLParser) hasPrefix(prefix string) bool {
	return bytes.HasPrefix(p.src[p.pos:], []byte(prefix))
}

// skipSpace consumes the XML S production (space, tab, CR, LF) and reports
// whether at least one such character was present.
func (p *strictXMLParser) skipSpace() bool {
	start := p.pos
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\t', '\r', '\n':
			p.pos++
		default:
			return p.pos > start
		}
	}
	return p.pos > start
}

func (p *strictXMLParser) parseDocument() (*strictXMLDocument, error) {
	if err := p.parseProlog(); err != nil {
		return nil, err
	}
	if p.eof() {
		return nil, errors.New("document has no root element")
	}
	if p.src[p.pos] != '<' {
		return nil, errors.New("unexpected character data before the root element")
	}
	root, err := p.parseElement()
	if err != nil {
		return nil, err
	}
	if err := p.parseEpilog(); err != nil {
		return nil, err
	}
	return &strictXMLDocument{Root: root}, nil
}

// parseProlog validates the prolog: XML whitespace, comments, processing
// instructions, and at most one XML declaration at the very start.
func (p *strictXMLParser) parseProlog() error {
	for {
		p.skipSpace()
		if p.eof() {
			return nil
		}
		switch {
		case p.hasPrefix("<!--"):
			if err := p.parseComment(); err != nil {
				return err
			}
		case p.hasPrefix("<?"):
			target, data, err := p.parseProcInst(true)
			if err != nil {
				return err
			}
			if target != "" {
				if err := p.opts.check(target); err != nil {
					return err
				}
				if err := p.opts.check(data); err != nil {
					return err
				}
			}
		case p.hasPrefix("<![CDATA["):
			return errors.New("CDATA section is not allowed before the root element")
		case p.hasPrefix("<!"):
			return errors.New("XML directive is not allowed")
		case p.src[p.pos] == '<':
			return nil
		default:
			return errors.New("unexpected character data before the root element")
		}
	}
}

// parseEpilog validates the epilog: XML whitespace, comments, and non-xml
// processing instructions only.
func (p *strictXMLParser) parseEpilog() error {
	for {
		p.skipSpace()
		if p.eof() {
			return nil
		}
		switch {
		case p.hasPrefix("<!--"):
			if err := p.parseComment(); err != nil {
				return err
			}
		case p.hasPrefix("<?"):
			target, data, err := p.parseProcInst(false)
			if err != nil {
				return err
			}
			if err := p.opts.check(target); err != nil {
				return err
			}
			if err := p.opts.check(data); err != nil {
				return err
			}
		case p.hasPrefix("<![CDATA["):
			return errors.New("CDATA section is not allowed after the root element")
		default:
			return errors.New("unexpected content after the root element")
		}
	}
}

// parseComment consumes one comment and validates its body. p.pos must point
// at "<!--".
func (p *strictXMLParser) parseComment() error {
	start := p.pos + len("<!--")
	p.pos = start
	for {
		index := bytes.Index(p.src[p.pos:], []byte("--"))
		if index < 0 {
			return errors.New("unterminated XML comment")
		}
		p.pos += index
		if p.pos+2 < len(p.src) && p.src[p.pos+2] == '>' {
			body := string(p.src[start:p.pos])
			p.pos += 3
			return p.opts.check(body)
		}
		return errors.New("XML comment contains a double hyphen")
	}
}

// parseCDATA consumes one CDATA section and returns its content with XML 1.0
// §2.11 line-end normalization applied. p.pos must point at "<![CDATA[".
func (p *strictXMLParser) parseCDATA() (string, error) {
	p.pos += len("<![CDATA[")
	start := p.pos
	index := bytes.Index(p.src[p.pos:], []byte("]]>"))
	if index < 0 {
		return "", errors.New("unterminated CDATA section")
	}
	p.pos += index
	data := normalizeXMLLineEnds(string(p.src[start:p.pos]))
	p.pos += len("]]>")
	return data, p.opts.check(data)
}

// normalizeXMLLineEnds applies XML 1.0 §2.11 end-of-line handling to literal
// character data: every CRLF pair and every standalone CR becomes one LF.
// Character references are decoded separately and keep their referenced value
// (so &#13; still produces CR).
func normalizeXMLLineEnds(text string) string {
	index := strings.IndexByte(text, '\r')
	if index < 0 {
		return text
	}
	var normalized strings.Builder
	normalized.Grow(len(text))
	normalized.WriteString(text[:index])
	for i := index; i < len(text); i++ {
		if text[i] != '\r' {
			normalized.WriteByte(text[i])
			continue
		}
		normalized.WriteByte('\n')
		if i+1 < len(text) && text[i+1] == '\n' {
			i++
		}
	}
	return normalized.String()
}

// declaredXMLEncoding returns the encoding name of a valid XML declaration, if
// one is declared. The caller must have accepted the declaration with
// validXMLDecl first.
func declaredXMLEncoding(raw []byte) (string, bool) {
	rest := raw[len("<?xml") : len(raw)-len("?>")]
	rest, _ = consumeXMLSpace(rest)
	if !bytes.HasPrefix(rest, []byte("version")) {
		return "", false
	}
	_, rest, ok := parseXMLDeclAttrValue(rest[len("version"):])
	if !ok {
		return "", false
	}
	rest, hasSpace := consumeXMLSpace(rest)
	if !hasSpace || !bytes.HasPrefix(rest, []byte("encoding")) {
		return "", false
	}
	enc, _, ok := parseXMLDeclAttrValue(rest[len("encoding"):])
	if !ok {
		return "", false
	}
	return string(enc), true
}

// validateXMLDeclEncoding rejects a declared encoding that cannot describe the
// byte stream this reader validated as UTF-8. An XML 1.0 processor must treat a
// declared encoding the entity is not encoded in as a fatal error. Only UTF-8
// (with or without its BOM) and the ASCII-compatible single-byte encodings the
// reader can prove byte-identical over pure ASCII are accepted; every other
// name, including IBM037 and every UTF-16/UTF-32 form, is rejected. XML 1.0
// §4.3.3 also makes the UTF-8 BOM authoritative, so an ASCII declaration
// contradicts a BOM even though the stripped bytes are pure ASCII.
func validateXMLDeclEncoding(decl, src []byte, bom bool) error {
	enc, declared := declaredXMLEncoding(decl)
	if !declared {
		return nil
	}
	switch strings.ToLower(enc) {
	case "utf-8", "utf8":
		return nil
	case "us-ascii", "ascii", "iso-8859-1", "latin1":
		if bom {
			return fmt.Errorf("declared XML encoding %q contradicts the UTF-8 byte order mark", enc)
		}
		if !isASCIIBytes(src) {
			return fmt.Errorf("declared XML encoding %q does not match the UTF-8 document", enc)
		}
		return nil
	default:
		return fmt.Errorf("declared XML encoding %q is not supported for a UTF-8 document", enc)
	}
}

// isASCIIBytes reports whether every byte belongs to the ASCII range.
func isASCIIBytes(src []byte) bool {
	for _, b := range src {
		if b >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// parseProcInst consumes one processing instruction. It returns the target and
// data, or empty strings for a valid XML declaration. A target matching "xml"
// in any case is only accepted as a leading XML declaration.
func (p *strictXMLParser) parseProcInst(allowDeclaration bool) (target, data string, err error) {
	start := p.pos
	p.pos += len("<?")
	target, err = p.readXMLName()
	if err != nil || target == "" {
		return "", "", errors.New("XML processing instruction has no target")
	}
	// Namespaces in XML 1.0 §6 makes the PI target an NCName, so a colon can
	// never appear in it; encoding/xml accepted such targets.
	if strings.IndexByte(target, ':') >= 0 {
		return "", "", fmt.Errorf("XML processing instruction target %q must not contain a colon", target)
	}
	if strings.EqualFold(target, "xml") {
		if !allowDeclaration || start != 0 {
			return "", "", errors.New("misplaced XML declaration")
		}
		end := bytes.Index(p.src[p.pos:], []byte("?>"))
		if end < 0 {
			return "", "", errors.New("unterminated XML declaration")
		}
		p.pos += end + len("?>")
		if !validXMLDecl(p.src[start:p.pos]) {
			return "", "", errors.New("invalid XML declaration")
		}
		if err := validateXMLDeclEncoding(p.src[start:p.pos], p.src, p.opts.bom); err != nil {
			return "", "", err
		}
		return "", "", nil
	}
	if p.opts.forbidProcInst {
		return "", "", errors.New("XML processing instruction is not allowed")
	}
	if p.hasPrefix("?>") {
		p.pos += len("?>")
		return target, "", nil
	}
	if !p.skipSpace() {
		return "", "", errors.New("XML processing instruction data must be separated by whitespace")
	}
	end := bytes.Index(p.src[p.pos:], []byte("?>"))
	if end < 0 {
		return "", "", errors.New("unterminated XML processing instruction")
	}
	data = string(p.src[p.pos : p.pos+end])
	p.pos += end + len("?>")
	return target, data, nil
}

// readXMLName reads one XML Name (which may contain a namespace separator).
func (p *strictXMLParser) readXMLName() (string, error) {
	start := p.pos
	if p.eof() {
		return "", errors.New("unexpected end of document")
	}
	r, size := utf8.DecodeRune(p.src[p.pos:])
	if !isXMLNameStartChar(r) {
		return "", fmt.Errorf("expected an XML name, found %q", r)
	}
	p.pos += size
	for !p.eof() {
		r, size = utf8.DecodeRune(p.src[p.pos:])
		if !isXMLNameChar(r) {
			break
		}
		p.pos += size
	}
	return string(p.src[start:p.pos]), nil
}

// parseElement parses one element, including its namespace declarations and
// its entire content. p.pos must point at '<'.
func (p *strictXMLParser) parseElement() (*strictXMLElement, error) {
	if p.depth >= maxStrictXMLDepth {
		return nil, errors.New("XML document nesting is too deep")
	}
	p.elements++
	if p.elements > maxStrictXMLElements {
		return nil, errors.New("XML document has too many elements")
	}
	p.pos++ // '<'
	rawName, err := p.readXMLName()
	if err != nil {
		return nil, err
	}
	prefix, local, err := splitXMLQName(rawName)
	if err != nil {
		return nil, err
	}

	var rawAttrs []strictXMLRawAttr
	selfClosing := false
	for {
		hadSpace := p.skipSpace()
		if p.eof() {
			return nil, fmt.Errorf("unterminated start tag %q", rawName)
		}
		if p.src[p.pos] == '>' {
			p.pos++
			break
		}
		if p.src[p.pos] == '/' {
			if p.pos+1 >= len(p.src) || p.src[p.pos+1] != '>' {
				return nil, fmt.Errorf("malformed empty-element tag %q", rawName)
			}
			p.pos += 2
			selfClosing = true
			break
		}
		if !hadSpace {
			return nil, fmt.Errorf("XML attribute in %q is not separated by whitespace", rawName)
		}
		name, err := p.readXMLName()
		if err != nil {
			return nil, err
		}
		p.skipSpace()
		if p.eof() || p.src[p.pos] != '=' {
			return nil, fmt.Errorf("XML attribute %q has no value", name)
		}
		p.pos++
		p.skipSpace()
		value, err := p.parseAttributeValue()
		if err != nil {
			return nil, err
		}
		rawAttrs = append(rawAttrs, strictXMLRawAttr{name: name, value: value})
	}

	element := &strictXMLElement{Prefix: prefix, Local: local, textNode: -1}
	scopes, err := p.resolveStartTag(element, prefix, rawAttrs)
	if err != nil {
		return nil, err
	}
	if !selfClosing {
		p.depth++
		err := p.parseElementContent(element)
		p.depth--
		if err != nil {
			p.restoreNamespaces(scopes)
			return nil, err
		}
	}
	p.restoreNamespaces(scopes)
	return element, nil
}

// parseAttributeValue decodes one quoted attribute value. p.pos must point at
// the opening quote. XML 1.0 §3.3.3 attribute-value normalization replaces
// literal whitespace (#x9, #xA, #xD, and a CRLF pair) with a single space
// before the value is used for namespace resolution, while character
// references to the same characters are appended unchanged.
func (p *strictXMLParser) parseAttributeValue() (string, error) {
	if p.eof() || (p.src[p.pos] != '"' && p.src[p.pos] != '\'') {
		return "", errors.New("XML attribute value is missing its opening quote")
	}
	quote := p.src[p.pos]
	p.pos++
	var value strings.Builder
	for {
		if p.eof() {
			return "", errors.New("unterminated XML attribute value")
		}
		switch p.src[p.pos] {
		case quote:
			p.pos++
			decoded := value.String()
			if err := p.opts.check(decoded); err != nil {
				return "", err
			}
			return decoded, nil
		case '<':
			return "", errors.New("XML attribute value contains '<'")
		case '&':
			ref, err := p.parseReference()
			if err != nil {
				return "", err
			}
			value.WriteString(ref)
		default:
			r, size := utf8.DecodeRune(p.src[p.pos:])
			p.pos += size
			switch r {
			case '\r':
				// A CRLF pair is one line end and normalizes to one space.
				if p.pos < len(p.src) && p.src[p.pos] == '\n' {
					p.pos++
				}
				value.WriteByte(' ')
			case '\t', '\n':
				value.WriteByte(' ')
			default:
				value.WriteRune(r)
			}
		}
	}
}

// parseReference decodes one entity or character reference. p.pos must point
// at '&'.
func (p *strictXMLParser) parseReference() (string, error) {
	start := p.pos
	p.pos++
	index := bytes.IndexByte(p.src[p.pos:], ';')
	if index < 0 {
		return "", errors.New("unterminated entity reference")
	}
	body := string(p.src[p.pos : p.pos+index])
	p.pos += index + 1
	switch body {
	case "amp":
		return "&", nil
	case "lt":
		return "<", nil
	case "gt":
		return ">", nil
	case "quot":
		return `"`, nil
	case "apos":
		return "'", nil
	}
	if len(body) > 1 && body[0] == '#' {
		base, digits := 10, body[1:]
		if len(digits) > 1 && digits[0] == 'x' {
			base, digits = 16, digits[1:]
		}
		value, err := strconv.ParseUint(digits, base, 32)
		if err != nil {
			return "", fmt.Errorf("invalid character reference %q", string(p.src[start:p.pos]))
		}
		r := rune(value)
		if !isXMLChar(r) {
			return "", fmt.Errorf("character reference to invalid XML character U+%X", value)
		}
		return string(r), nil
	}
	return "", fmt.Errorf("undeclared entity reference &%s;", body)
}

// resolveStartTag applies the element's namespace declarations, verifies that
// its prefix and every attribute prefix are declared, rejects duplicate
// attributes by expanded name, and records the element's decoded attributes.
func (p *strictXMLParser) resolveStartTag(element *strictXMLElement, prefix string, rawAttrs []strictXMLRawAttr) ([]strictXMNSScope, error) {
	var scopes []strictXMNSScope
	// Namespace declarations apply to the element and all of its attributes,
	// regardless of their order inside the start tag.
	for _, attr := range rawAttrs {
		var declPrefix string
		switch {
		case attr.name == "xmlns":
			declPrefix = ""
		case strings.HasPrefix(attr.name, "xmlns:"):
			declPrefix = strings.TrimPrefix(attr.name, "xmlns:")
			if declPrefix == "" || strings.IndexByte(declPrefix, ':') >= 0 || !isXMLNCName(declPrefix) {
				p.restoreNamespaces(scopes)
				return nil, fmt.Errorf("invalid namespace declaration %q", attr.name)
			}
		default:
			continue
		}
		if declPrefix == "" {
			if attr.value == xmlNamespaceURI || attr.value == xmlnsNamespaceURI {
				p.restoreNamespaces(scopes)
				return nil, errors.New("default namespace cannot be bound to the reserved namespace URI")
			}
		} else {
			if attr.value == "" || declPrefix == "xmlns" || attr.value == xmlnsNamespaceURI ||
				(declPrefix == "xml") != (attr.value == xmlNamespaceURI) {
				p.restoreNamespaces(scopes)
				return nil, fmt.Errorf("invalid namespace binding for prefix %q", declPrefix)
			}
		}
		scopes = append(scopes, p.declareNamespace(declPrefix, attr.value))
	}

	uri, ok := p.lookupNamespace(prefix)
	if prefix == "xmlns" || !ok {
		p.restoreNamespaces(scopes)
		return nil, fmt.Errorf("element %q has undeclared namespace prefix", prefix+":"+element.Local)
	}
	element.Name = xml.Name{Space: uri, Local: element.Local}

	seen := make(map[string]struct{}, len(rawAttrs))
	for _, attr := range rawAttrs {
		attrPrefix, attrLocal, err := splitXMLQName(attr.name)
		if err != nil {
			p.restoreNamespaces(scopes)
			return nil, err
		}
		var key string
		resolved := strictXMLAttr{Prefix: attrPrefix, Local: attrLocal, Value: attr.value}
		switch {
		case attr.name == "xmlns":
			key = xmlnsNamespaceURI + "\x00"
			resolved.Name = xml.Name{Space: "", Local: "xmlns"}
		case attrPrefix == "xmlns":
			key = xmlnsNamespaceURI + "\x00" + attrLocal
			resolved.Name = xml.Name{Space: "xmlns", Local: attrLocal}
		case attrPrefix == "":
			key = "\x00" + attrLocal
			resolved.Name = xml.Name{Space: "", Local: attrLocal}
		default:
			attrURI, declared := p.lookupNamespace(attrPrefix)
			if !declared || attrPrefix == "xmlns" {
				p.restoreNamespaces(scopes)
				return nil, fmt.Errorf("attribute %q has undeclared namespace prefix", attr.name)
			}
			key = attrURI + "\x00" + attrLocal
			resolved.Name = xml.Name{Space: attrURI, Local: attrLocal}
		}
		if _, duplicate := seen[key]; duplicate {
			p.restoreNamespaces(scopes)
			return nil, fmt.Errorf("duplicate XML attribute %q", attr.name)
		}
		seen[key] = struct{}{}
		element.Attrs = append(element.Attrs, resolved)
	}
	return scopes, nil
}

func (p *strictXMLParser) declareNamespace(prefix, uri string) strictXMNSScope {
	prev, had := p.ns[prefix]
	p.ns[prefix] = uri
	return strictXMNSScope{prefix: prefix, prev: prev, had: had}
}

func (p *strictXMLParser) restoreNamespaces(scopes []strictXMNSScope) {
	for i := len(scopes) - 1; i >= 0; i-- {
		scope := scopes[i]
		if scope.had {
			p.ns[scope.prefix] = scope.prev
		} else {
			delete(p.ns, scope.prefix)
		}
	}
}

// lookupNamespace resolves prefix against the in-scope bindings. The default
// namespace (empty prefix) is always resolvable, to "" when unbound.
func (p *strictXMLParser) lookupNamespace(prefix string) (string, bool) {
	if prefix == "" {
		return p.ns[""], true
	}
	if prefix == "xml" {
		return xmlNamespaceURI, true
	}
	uri, ok := p.ns[prefix]
	return uri, ok
}

// parseElementContent parses the content of a non-empty element through its
// matching end tag and records the raw inner source.
func (p *strictXMLParser) parseElementContent(element *strictXMLElement) error {
	contentStart := p.pos
	for {
		if p.eof() {
			return fmt.Errorf("element %q is not closed", element.Local)
		}
		if p.src[p.pos] == '&' {
			ref, err := p.parseReference()
			if err != nil {
				return err
			}
			if err := p.opts.check(ref); err != nil {
				return err
			}
			p.appendText(element, ref)
			continue
		}
		if p.src[p.pos] != '<' {
			start := p.pos
			for p.pos < len(p.src) && p.src[p.pos] != '<' && p.src[p.pos] != '&' {
				p.pos++
			}
			text := p.src[start:p.pos]
			if bytes.Contains(text, []byte("]]>")) {
				return errors.New(`XML character data contains "]]>"`)
			}
			decoded := normalizeXMLLineEnds(string(text))
			if err := p.opts.check(decoded); err != nil {
				return err
			}
			p.appendText(element, decoded)
			continue
		}
		switch {
		case p.hasPrefix("</"):
			endTagStart := p.pos
			p.pos += len("</")
			rawName, err := p.readXMLName()
			if err != nil {
				return err
			}
			if rawName != element.rawName() {
				return fmt.Errorf("mismatched XML end tag %q for %q", rawName, element.rawName())
			}
			p.skipSpace()
			if p.eof() || p.src[p.pos] != '>' {
				return fmt.Errorf("malformed XML end tag %q", rawName)
			}
			p.pos++
			element.rawInner = p.src[contentStart:endTagStart]
			element.flushText()
			return nil
		case p.hasPrefix("<!--"):
			commentStart := p.pos + len("<!--")
			if err := p.parseComment(); err != nil {
				return err
			}
			element.Nodes = append(element.Nodes, strictXMLNode{
				Kind: strictXMLNodeComment,
				Data: string(p.src[commentStart : p.pos-len("-->")]),
			})
		case p.hasPrefix("<![CDATA["):
			cdata, err := p.parseCDATA()
			if err != nil {
				return err
			}
			p.appendText(element, cdata)
		case p.hasPrefix("<!"):
			return errors.New("XML directive is not allowed")
		case p.hasPrefix("<?"):
			target, data, err := p.parseProcInst(false)
			if err != nil {
				return err
			}
			if err := p.opts.check(target); err != nil {
				return err
			}
			if err := p.opts.check(data); err != nil {
				return err
			}
			element.Nodes = append(element.Nodes, strictXMLNode{
				Kind:   strictXMLNodeProcInst,
				Target: target,
				Data:   data,
			})
		default:
			child, err := p.parseElement()
			if err != nil {
				return err
			}
			element.Nodes = append(element.Nodes, strictXMLNode{Kind: strictXMLNodeElement, Element: child})
		}
	}
}

// rawName reconstructs the element's raw qualified name.
func (e *strictXMLElement) rawName() string {
	if e.Prefix != "" {
		return e.Prefix + ":" + e.Local
	}
	return e.Local
}

// rawInnerXML materializes the literal source text between the element's start
// and end tags. The parser itself keeps only a subslice, so callers that need
// the text pay for one copy.
func (e *strictXMLElement) rawInnerXML() string {
	return string(e.rawInner)
}

// appendText appends decoded character data, coalescing adjacent text runs in a
// builder. Concatenating straight into Data would copy the accumulated prefix
// on every run and turn an entity-heavy element quadratic.
func (p *strictXMLParser) appendText(element *strictXMLElement, text string) {
	if text == "" {
		return
	}
	if n := len(element.Nodes); n > 0 && element.textNode == n-1 && element.Nodes[n-1].Kind == strictXMLNodeText {
		element.textBuf.WriteString(text)
		return
	}
	// A comment, PI, or child element ended the previous text run; materialize
	// it before the builder is reused for the next one.
	element.flushText()
	element.Nodes = append(element.Nodes, strictXMLNode{Kind: strictXMLNodeText})
	element.textNode = len(element.Nodes) - 1
	element.textBuf.Reset()
	element.textBuf.WriteString(text)
}

// flushText materializes the accumulated text into its node. It runs once when
// the element closes, so the tree is complete before any caller reads it.
func (e *strictXMLElement) flushText() {
	if e.textNode >= 0 && e.textNode < len(e.Nodes) && e.Nodes[e.textNode].Kind == strictXMLNodeText {
		e.Nodes[e.textNode].Data = e.textBuf.String()
	}
	e.textNode = -1
}

// textContent returns the direct character data of an element.
func (e *strictXMLElement) textContent() string {
	var text strings.Builder
	for _, node := range e.Nodes {
		if node.Kind == strictXMLNodeText {
			text.WriteString(node.Data)
		}
	}
	return text.String()
}

// childElement returns the first direct child element with the given local
// name, regardless of namespace, or nil.
func (e *strictXMLElement) childElement(local string) *strictXMLElement {
	if e == nil {
		return nil
	}
	for _, node := range e.Nodes {
		if node.Kind == strictXMLNodeElement && node.Element.Local == local {
			return node.Element
		}
	}
	return nil
}

// childText returns the direct character data of the first direct child element
// with the given local name, or "" when it is absent.
func (e *strictXMLElement) childText(local string) string {
	child := e.childElement(local)
	if child == nil {
		return ""
	}
	return child.textContent()
}

// singleScalarChildText returns the character data of exactly one direct child
// element with the given local name. A missing child, repeated children, or a
// child that nests further elements is an error, because none of those forms is
// a single scalar value. Callers that authorize an action from the value (such
// as OpenHome track IDs) use this instead of childText's first-match rule.
func (e *strictXMLElement) singleScalarChildText(local string) (string, error) {
	if e == nil {
		return "", fmt.Errorf("element is missing")
	}
	var found *strictXMLElement
	for _, node := range e.Nodes {
		if node.Kind != strictXMLNodeElement || node.Element.Local != local {
			continue
		}
		if found != nil {
			return "", fmt.Errorf("element has multiple <%s> children", local)
		}
		found = node.Element
	}
	if found == nil {
		return "", fmt.Errorf("element has no <%s> child", local)
	}
	if hasElementNode(found) {
		return "", fmt.Errorf("<%s> must contain only character data", local)
	}
	return found.textContent(), nil
}

// isXMLWhitespaceString reports whether s consists solely of XML 1.0
// whitespace.
func isXMLWhitespaceString(s string) bool {
	for _, r := range s {
		switch r {
		case ' ', '\t', '\r', '\n':
		default:
			return false
		}
	}
	return true
}
