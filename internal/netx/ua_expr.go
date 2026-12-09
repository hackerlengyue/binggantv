package netx

import (
	"errors"
	"fmt"
	"hash/maphash"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// UAExprErrorKind enumerates User-Agent random expression errors matching APTV Ch. 6.3 & 14.1.
type UAExprErrorKind string

const (
	ErrUAInvalidSyntax         UAExprErrorKind = "invalidSyntax"
	ErrUAEmptyAlternative      UAExprErrorKind = "emptyAlternative"
	ErrUAEmptyCharacterClass   UAExprErrorKind = "emptyCharacterClass"
	ErrUAInvalidCharacterRange UAExprErrorKind = "invalidCharacterRange"
	ErrUAInvalidRepetition     UAExprErrorKind = "invalidRepetition"
	ErrUAInputTooLong          UAExprErrorKind = "inputTooLong"
	ErrUAOutputTooLong         UAExprErrorKind = "outputTooLong"
	ErrUAEvalBudgetExceeded    UAExprErrorKind = "evalBudgetExceeded"
)

// UAExprError is a typed error returned when parsing or evaluating a UA random expression.
type UAExprError struct {
	Kind   UAExprErrorKind
	Detail string
}

func (e *UAExprError) Error() string {
	if e == nil {
		return ""
	}
	if e.Detail != "" {
		return fmt.Sprintf("UA 表达式错误 (%s): %s", e.Kind, e.Detail)
	}
	return fmt.Sprintf("UA 表达式错误 (%s)", e.Kind)
}

// DefaultMaxUAOutputLen bounds catastrophic expansion in User-Agent expressions.
const DefaultMaxUAOutputLen = 512

// maxUAExprInputBytes bounds parser work and allocations before building the AST.
const maxUAExprInputBytes = 4096

const maxUACharClassRunes = 64

// DefaultMaxUAEvalSteps bounds total AST evaluation steps across a single UA expression
// so nested repetitions of empty or low-output subexpressions cannot hang the caller.
const DefaultMaxUAEvalSteps = 4096

type uaEvalState struct {
	rng       *rand.Rand
	maxLen    int
	stepsLeft *int
}

func (st *uaEvalState) step() error {
	if st.stepsLeft == nil {
		return nil
	}
	if *st.stepsLeft <= 0 {
		return &UAExprError{Kind: ErrUAEvalBudgetExceeded, Detail: "UA 表达式求值步数超过上限"}
	}
	*st.stepsLeft--
	return nil
}

// UAExprNode is an AST node of APTV's User-Agent random expression language.
type UAExprNode interface {
	eval(st *uaEvalState, out *strings.Builder) error
	alwaysEmpty() bool
}

type literalNode struct{ text string }
type charClassNode struct{ chars []rune }
type seqNode struct{ items []UAExprNode }
type altNode struct{ branches []UAExprNode }
type repNode struct {
	inner UAExprNode
	min   int
	max   int
}
type randomTokenNode struct{ length int }
type shuffleNode struct{ inner UAExprNode }

func (n literalNode) alwaysEmpty() bool { return len(n.text) == 0 }

func (n literalNode) eval(st *uaEvalState, out *strings.Builder) error {
	if err := st.step(); err != nil {
		return err
	}
	if out.Len()+len(n.text) > st.maxLen {
		return &UAExprError{Kind: ErrUAOutputTooLong, Detail: fmt.Sprintf("展开结果超过上限 %d 字节", st.maxLen)}
	}
	out.WriteString(n.text)
	return nil
}

func (n charClassNode) alwaysEmpty() bool { return false }

func (n charClassNode) eval(st *uaEvalState, out *strings.Builder) error {
	if err := st.step(); err != nil {
		return err
	}
	if len(n.chars) == 0 {
		return &UAExprError{Kind: ErrUAEmptyCharacterClass, Detail: "空字符类 []"}
	}
	r := n.chars[st.rng.IntN(len(n.chars))]
	s := string(r)
	if out.Len()+len(s) > st.maxLen {
		return &UAExprError{Kind: ErrUAOutputTooLong, Detail: fmt.Sprintf("展开结果超过上限 %d 字节", st.maxLen)}
	}
	out.WriteString(s)
	return nil
}

func (n seqNode) alwaysEmpty() bool {
	for _, it := range n.items {
		if !it.alwaysEmpty() {
			return false
		}
	}
	return true
}

func (n seqNode) eval(st *uaEvalState, out *strings.Builder) error {
	if err := st.step(); err != nil {
		return err
	}
	for _, it := range n.items {
		if err := it.eval(st, out); err != nil {
			return err
		}
	}
	return nil
}

func (n altNode) alwaysEmpty() bool {
	if len(n.branches) == 0 {
		return false
	}
	for _, b := range n.branches {
		if !b.alwaysEmpty() {
			return false
		}
	}
	return true
}

func (n altNode) eval(st *uaEvalState, out *strings.Builder) error {
	if err := st.step(); err != nil {
		return err
	}
	if len(n.branches) == 0 {
		return &UAExprError{Kind: ErrUAEmptyAlternative, Detail: "空候选分支"}
	}
	pick := n.branches[st.rng.IntN(len(n.branches))]
	return pick.eval(st, out)
}

func (n repNode) alwaysEmpty() bool {
	return n.max <= 0 || n.inner.alwaysEmpty()
}

func (n repNode) eval(st *uaEvalState, out *strings.Builder) error {
	if err := st.step(); err != nil {
		return err
	}
	count := n.min
	if n.max > n.min {
		count += st.rng.IntN(n.max - n.min + 1)
	}
	if count <= 0 || n.inner.alwaysEmpty() {
		return nil
	}
	for range count {
		if err := st.step(); err != nil {
			return err
		}
		if err := n.inner.eval(st, out); err != nil {
			return err
		}
	}
	return nil
}

// randomTokenAlphabet is APTV's decimal RANDOM() charset (Ch. 6.3): RANDOM
// produces a field of random digits, not hexadecimal characters.
const randomTokenAlphabet = "0123456789"

func (n randomTokenNode) alwaysEmpty() bool { return n.length <= 0 }

func (n randomTokenNode) eval(st *uaEvalState, out *strings.Builder) error {
	if err := st.step(); err != nil {
		return err
	}
	if out.Len()+n.length > st.maxLen {
		return &UAExprError{Kind: ErrUAOutputTooLong, Detail: fmt.Sprintf("展开结果超过上限 %d 字节", st.maxLen)}
	}
	for range n.length {
		out.WriteByte(randomTokenAlphabet[st.rng.IntN(len(randomTokenAlphabet))])
	}
	return nil
}

func (n shuffleNode) alwaysEmpty() bool { return n.inner.alwaysEmpty() }

func (n shuffleNode) eval(st *uaEvalState, out *strings.Builder) error {
	if err := st.step(); err != nil {
		return err
	}
	remaining := st.maxLen - out.Len()
	if remaining < 0 {
		remaining = 0
	}
	subState := uaEvalState{
		rng:       st.rng,
		maxLen:    remaining,
		stepsLeft: st.stepsLeft,
	}
	var tmp strings.Builder
	if err := n.inner.eval(&subState, &tmp); err != nil {
		return err
	}
	runes := []rune(tmp.String())
	for i := len(runes) - 1; i > 0; i-- {
		j := st.rng.IntN(i + 1)
		runes[i], runes[j] = runes[j], runes[i]
	}
	s := string(runes)
	if out.Len()+len(s) > st.maxLen {
		return &UAExprError{Kind: ErrUAOutputTooLong, Detail: fmt.Sprintf("展开结果超过上限 %d 字节", st.maxLen)}
	}
	out.WriteString(s)
	return nil
}

// EscapeUATemplate escapes UA expression metacharacters and keywords so literal
// browser UAs and arbitrary text can be embedded safely.
func EscapeUATemplate(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "RANDOM") {
			b.WriteString(`\RANDOM`)
			i += len("RANDOM")
			continue
		}
		if strings.HasPrefix(s[i:], "SHUFFLE") {
			b.WriteString(`\SHUFFLE`)
			i += len("SHUFFLE")
			continue
		}
		r, width := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '\\', '(', ')', '[', ']', '{', '}', '|':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
		i += width
	}
	return b.String()
}

// HasUAExpressionSyntax reports whether raw appears to intentionally use UA random expression
// operators ([...], a|b, {n}, RANDOM, SHUFFLE, or backslash escapes), avoiding misinterpreting
// plain browser UAs that merely contain literal parentheses like "Mozilla/5.0 (Macintosh; ...)"
// or literal bracketed app metadata like "[FBAN/FBIOS;FBAV/430.0.0.36.117;...]".
func HasUAExpressionSyntax(raw string) bool {
	if strings.Contains(raw, "RANDOM") || strings.Contains(raw, "SHUFFLE") {
		return true
	}
	if !strings.ContainsAny(raw, `[{|\`) {
		return false
	}
	escaped, inBracket := false, false
	var bodyLen int
	var metadata, operatorInBracket bool
	for _, r := range raw {
		if inBracket && !escaped && r == ']' {
			if !metadata && bodyLen <= maxUACharClassRunes {
				return true
			}
			inBracket = false
			continue
		}
		if inBracket {
			bodyLen++
		}
		if escaped {
			escaped = false
			if !inBracket {
				return true
			}
			operatorInBracket = true
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		switch {
		case inBracket:
			metadata = metadata || uaMetadataSeparator(r)
			operatorInBracket = operatorInBracket || r == '{' || r == '|'
		case r == '[':
			inBracket = true
			bodyLen, metadata, operatorInBracket = 0, false, false
		case r == '{' || r == '|':
			return true
		}
	}
	// Without a closing bracket, '[' is literal and the remaining operators
	// still count. Closed metadata brackets hide their contents.
	return inBracket && operatorInBracket
}

func uaMetadataSeparator(r rune) bool {
	switch r {
	case '/', ';', ':', '=', ',', ' ', '\t', '\r', '\n', '[', '(', ')':
		return true
	}
	return false
}

// looksLikeUACharClass reports whether the bracketed segment starting at openIdx ('[')
// resembles a UA character-class expression (e.g. [0-9], [a-f0-9], [A-Za-z], [abc]) rather
// than literal UA metadata (e.g. [FBAN/FBIOS;FBAV/430.0.0.36.117;...], [2001:db8::1]).
func looksLikeUACharClass(runes []rune, openIdx int) (bool, int) {
	escaped := false
	hasMetadataSep := false
	closeIdx := -1
	for j := openIdx + 1; j < len(runes); j++ {
		r := runes[j]
		if escaped {
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		if r == ']' {
			closeIdx = j
			break
		}
		hasMetadataSep = hasMetadataSep || uaMetadataSeparator(r)
	}
	if closeIdx < 0 {
		return false, openIdx
	}
	bodyLen := closeIdx - openIdx - 1
	return !hasMetadataSep && bodyLen <= maxUACharClassRunes, closeIdx
}

type uaParser struct {
	runes []rune
	pos   int
	depth int
	// literalParenDepth counts '(' characters preserved as UA text (rather than
	// parsed as expression groups) whose matching ')' has not been emitted yet.
	literalParenDepth int
	noClosingBracket  bool
}

const maxUAParseDepth = 32

func isUAControlRune(r rune) bool {
	return r < 0x20 || r == 0x7f
}

func validateUAControlRunes(value string) error {
	if strings.ContainsFunc(value, isUAControlRune) {
		return &UAExprError{Kind: ErrUAInvalidSyntax, Detail: "User-Agent 包含 ASCII 控制字符"}
	}
	return nil
}

// ParseUAExpr parses an APTV User-Agent random expression into an AST.
func ParseUAExpr(expr string) (UAExprNode, error) {
	if len(expr) > maxUAExprInputBytes {
		return nil, &UAExprError{Kind: ErrUAInputTooLong, Detail: fmt.Sprintf("输入超过上限 %d 字节", maxUAExprInputBytes)}
	}
	if err := validateUAControlRunes(expr); err != nil {
		return nil, err
	}
	p := &uaParser{runes: []rune(expr)}
	node, err := p.parseAlternation(false)
	if err != nil {
		return nil, err
	}
	if p.pos < len(p.runes) {
		return nil, &UAExprError{Kind: ErrUAInvalidSyntax, Detail: fmt.Sprintf("多余字符 %q", string(p.runes[p.pos]))}
	}
	return node, nil
}

func (p *uaParser) parseAlternation(inGroup bool) (UAExprNode, error) {
	var branches []UAExprNode
	hasPipe := false
	for {
		seq, err := p.parseSequence(inGroup)
		if err != nil {
			return nil, err
		}
		branches = append(branches, seq)
		if p.pos < len(p.runes) && p.runes[p.pos] == '|' {
			hasPipe = true
			p.pos++
			continue
		}
		break
	}
	if hasPipe {
		for _, b := range branches {
			if sn, ok := b.(seqNode); ok && len(sn.items) == 0 {
				return nil, &UAExprError{Kind: ErrUAEmptyAlternative, Detail: "多选分支不能为空"}
			}
		}
		return altNode{branches: branches}, nil
	}
	return branches[0], nil
}

func (p *uaParser) parseSequence(inGroup bool) (UAExprNode, error) {
	var items []UAExprNode
	for p.pos < len(p.runes) {
		ch := p.runes[p.pos]
		if ch == '|' {
			break
		}
		if ch == ')' {
			// A ')' that closes a preserved literal '(' is part of the UA text.
			// Only a ')' with no literal partner keeps the historical error.
			if p.literalParenDepth > 0 {
				p.literalParenDepth--
				p.pos++
				items = append(items, literalNode{text: ")"})
				continue
			}
			if inGroup {
				break
			}
			return nil, &UAExprError{Kind: ErrUAInvalidSyntax, Detail: "未匹配的 ')'"}
		}
		atom, err := p.parseAtom()
		if err != nil {
			return nil, err
		}
		if p.pos < len(p.runes) && p.runes[p.pos] == '{' {
			rep, err := p.parseRepetition(atom)
			if err != nil {
				return nil, err
			}
			atom = rep
		}
		items = append(items, atom)
	}
	if len(items) == 1 {
		return items[0], nil
	}
	return seqNode{items: items}, nil
}

// parseGroupBody parses the alternation inside a grouping '(' or 'SHUFFLE('.
//
// Literal parentheses belong to the enclosing literal span only: an expression
// group opened before that span was closed must not let its own ')' be consumed
// as literal UA text. For example "Mozilla/5.0 (iPhone; CPU iPhone OS
// (16_0|17_0) like Mac OS X)" preserves the outer span as text and still reads
// the inner "(16_0|17_0)" as an expression group, so the counter is parked for
// the duration of the nested parse and restored on both the success and error
// paths. Without the reset the inner ')' is emitted as a character and the
// generated User-Agent is truncated mid-token.
func (p *uaParser) parseGroupBody() (UAExprNode, error) {
	savedLit := p.literalParenDepth
	if p.depth+savedLit >= maxUAParseDepth {
		return nil, &UAExprError{Kind: ErrUAInvalidSyntax, Detail: "括号嵌套层级过深"}
	}
	// Keep the enclosing literal spans in the nesting budget while their
	// closing parentheses belong to the outer parse.
	p.depth += savedLit + 1
	p.literalParenDepth = 0
	inner, err := p.parseAlternation(true)
	p.literalParenDepth = savedLit
	p.depth -= savedLit + 1
	return inner, err
}

// literalParenSpan reports whether the parenthesised span starting at openIdx
// ('(') must be preserved as literal UA text instead of parsed as an expression
// group. APTV Ch. 6.3 treats "(...)" as grouping only when the span carries a
// top-level '|' alternative or is immediately followed by a repetition
// ({n,m}); otherwise a browser UA such as
// "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome" keeps its literal
// parentheses. '?', '+' and '*' are never parsed as quantifiers, so a span
// followed by one of them (e.g. "App (beta)? [0-9]") is literal text too and
// those characters are emitted as themselves. A span without a matching ')' is
// never literal, so an unbalanced '(' keeps reporting the historical
// missing-')' syntax error.
func literalParenSpan(runes []rune, openIdx int) bool {
	depth := 0
	escaped := false
	hasTopLevelPipe := false
	noClosingBracket := false
	closeIdx := -1
	for i := openIdx; i < len(runes) && closeIdx < 0; i++ {
		r := runes[i]
		if escaped {
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		switch r {
		case '[':
			if !noClosingBracket {
				// The parser consumes a closed bracket span as a single atom.
				if _, end := looksLikeUACharClass(runes, i); end > i {
					i = end
				} else {
					noClosingBracket = true
				}
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				closeIdx = i
			}
		case '|':
			if depth == 1 {
				hasTopLevelPipe = true
			}
		}
	}
	if closeIdx < 0 || hasTopLevelPipe {
		return false
	}
	if closeIdx+1 < len(runes) && runes[closeIdx+1] == '{' {
		// '{' is the only repetition syntax parseSequence attaches to an atom.
		return false
	}
	return true
}

func (p *uaParser) parseAtom() (UAExprNode, error) {
	ch := p.runes[p.pos]
	switch ch {
	case '\\':
		p.pos++
		if p.pos >= len(p.runes) {
			return nil, &UAExprError{Kind: ErrUAInvalidSyntax, Detail: "末尾悬空的反斜杠"}
		}
		lit := string(p.runes[p.pos])
		p.pos++
		return literalNode{text: lit}, nil
	case '(':
		if p.depth+p.literalParenDepth >= maxUAParseDepth {
			return nil, &UAExprError{Kind: ErrUAInvalidSyntax, Detail: "括号嵌套层级过深"}
		}
		if literalParenSpan(p.runes, p.pos) {
			// Standard browser UAs are full of literal parentheses, for example
			// "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)". APTV only gives
			// "(...)" grouping semantics to spans with a top-level alternative or
			// a trailing quantifier, so every other span is copied through as text.
			p.pos++
			p.literalParenDepth++
			return literalNode{text: "("}, nil
		}
		p.pos++
		inner, err := p.parseGroupBody()
		if err != nil {
			return nil, err
		}
		if p.pos >= len(p.runes) || p.runes[p.pos] != ')' {
			return nil, &UAExprError{Kind: ErrUAInvalidSyntax, Detail: "缺少闭合 ')'"}
		}
		p.pos++
		return inner, nil
	case '[':
		if !p.noClosingBracket {
			isClass, closeIdx := looksLikeUACharClass(p.runes, p.pos)
			if isClass {
				return p.parseCharClass()
			}
			if closeIdx > p.pos {
				lit := string(p.runes[p.pos : closeIdx+1])
				p.pos = closeIdx + 1
				return literalNode{text: lit}, nil
			}
			p.noClosingBracket = true
		}
		p.pos++
		return literalNode{text: "["}, nil
	case '{':
		return nil, &UAExprError{Kind: ErrUAInvalidRepetition, Detail: "重复量词缺少前置元素"}
	default:
		if node, ok, err := p.tryParseKeyword(); ok || err != nil {
			return node, err
		}
		p.pos++
		return literalNode{text: string(ch)}, nil
	}
}

// matchKeyword reports whether the remaining input starts with the ASCII keyword. It compares
// runes in place and never builds a string, so probing every character of a long literal UA
// allocates nothing (the previous strings.HasPrefix over string(p.runes[pos:]) copied the whole
// remainder on every character, which was quadratic).
func (p *uaParser) matchKeyword(keyword string) bool {
	if p.pos < 0 || p.pos+len(keyword) > len(p.runes) {
		return false
	}
	for i := 0; i < len(keyword); i++ {
		if p.runes[p.pos+i] != rune(keyword[i]) {
			return false
		}
	}
	return true
}

func (p *uaParser) tryParseKeyword() (UAExprNode, bool, error) {
	if p.matchKeyword("RANDOM") {
		after := p.pos + len("RANDOM")
		if after < len(p.runes) && p.runes[after] == '(' {
			end := after + 1
			for end < len(p.runes) && p.runes[end] != ')' {
				end++
			}
			if end >= len(p.runes) {
				return nil, true, &UAExprError{Kind: ErrUAInvalidSyntax, Detail: "RANDOM(...) 缺少闭合 ')'"}
			}
			n, err := strconv.Atoi(strings.TrimSpace(string(p.runes[after+1 : end])))
			if err != nil || n <= 0 || n > DefaultMaxUAOutputLen {
				return nil, true, &UAExprError{Kind: ErrUAInvalidRepetition, Detail: "RANDOM 长度参数无效"}
			}
			p.pos = end + 1
			return randomTokenNode{length: n}, true, nil
		}
		// Standalone RANDOM generates an 8-char random digit token when not immediately inside a word.
		if (p.pos == 0 || !isASCIIAlpha(p.runes[p.pos-1])) && (after >= len(p.runes) || !isASCIIAlpha(p.runes[after])) {
			p.pos = after
			return randomTokenNode{length: 8}, true, nil
		}
	}
	if p.matchKeyword("SHUFFLE(") {
		p.pos += len("SHUFFLE(")
		inner, err := p.parseGroupBody()
		if err != nil {
			return nil, true, err
		}
		if p.pos >= len(p.runes) || p.runes[p.pos] != ')' {
			return nil, true, &UAExprError{Kind: ErrUAInvalidSyntax, Detail: "SHUFFLE(...) 缺少闭合 ')'"}
		}
		p.pos++
		return shuffleNode{inner: inner}, true, nil
	}
	return nil, false, nil
}

func isASCIIAlpha(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func (p *uaParser) parseCharClass() (UAExprNode, error) {
	p.pos++ // skip '['
	if p.pos >= len(p.runes) {
		return nil, &UAExprError{Kind: ErrUAInvalidSyntax, Detail: "缺少闭合 ']'"}
	}
	if p.runes[p.pos] == ']' {
		p.pos++
		return nil, &UAExprError{Kind: ErrUAEmptyCharacterClass, Detail: "空字符类 []"}
	}
	var chars []rune
	for p.pos < len(p.runes) && p.runes[p.pos] != ']' {
		start, err := p.readClassRune()
		if err != nil {
			return nil, err
		}
		if p.pos+1 < len(p.runes) && p.runes[p.pos] == '-' && p.runes[p.pos+1] != ']' {
			p.pos++ // skip '-'
			end, err := p.readClassRune()
			if err != nil {
				return nil, err
			}
			if end < start {
				return nil, &UAExprError{
					Kind:   ErrUAInvalidCharacterRange,
					Detail: fmt.Sprintf("字符范围倒置 %q-%q", start, end),
				}
			}
			if end-start > 256 {
				return nil, &UAExprError{Kind: ErrUAInvalidCharacterRange, Detail: "字符范围过大"}
			}
			for r := start; r <= end; r++ {
				if isUAControlRune(r) {
					return nil, &UAExprError{Kind: ErrUAInvalidCharacterRange, Detail: "字符范围包含 ASCII 控制字符"}
				}
				chars = append(chars, r)
			}
		} else {
			chars = append(chars, start)
		}
	}
	if p.pos >= len(p.runes) || p.runes[p.pos] != ']' {
		return nil, &UAExprError{Kind: ErrUAInvalidSyntax, Detail: "缺少闭合 ']'"}
	}
	p.pos++ // skip ']'
	if len(chars) == 0 {
		return nil, &UAExprError{Kind: ErrUAEmptyCharacterClass, Detail: "空字符类 []"}
	}
	return charClassNode{chars: chars}, nil
}

func (p *uaParser) readClassRune() (rune, error) {
	if p.pos >= len(p.runes) {
		return 0, &UAExprError{Kind: ErrUAInvalidSyntax, Detail: "字符类未闭合"}
	}
	if p.runes[p.pos] == '\\' {
		p.pos++
		if p.pos >= len(p.runes) {
			return 0, &UAExprError{Kind: ErrUAInvalidSyntax, Detail: "字符类末尾悬空反斜杠"}
		}
	}
	r := p.runes[p.pos]
	p.pos++
	if isUAControlRune(r) {
		return 0, &UAExprError{Kind: ErrUAInvalidSyntax, Detail: "字符类包含 ASCII 控制字符"}
	}
	return r, nil
}

func (p *uaParser) parseRepetition(inner UAExprNode) (UAExprNode, error) {
	p.pos++ // skip '{'
	start := p.pos
	for p.pos < len(p.runes) && p.runes[p.pos] != '}' {
		p.pos++
	}
	if p.pos >= len(p.runes) {
		return nil, &UAExprError{Kind: ErrUAInvalidRepetition, Detail: "重复量词缺少 '}'"}
	}
	body := strings.TrimSpace(string(p.runes[start:p.pos]))
	p.pos++ // skip '}'
	if body == "" {
		return nil, &UAExprError{Kind: ErrUAInvalidRepetition, Detail: "空重复量词 {}"}
	}
	if left, right, hasComma := strings.Cut(body, ","); hasComma {
		minN, err1 := strconv.Atoi(strings.TrimSpace(left))
		maxN, err2 := strconv.Atoi(strings.TrimSpace(right))
		if err1 != nil || err2 != nil || minN < 0 || maxN < minN || maxN > DefaultMaxUAOutputLen {
			return nil, &UAExprError{Kind: ErrUAInvalidRepetition, Detail: fmt.Sprintf("无效重复区间 {%s}", body)}
		}
		return repNode{inner: inner, min: minN, max: maxN}, nil
	}
	n, err := strconv.Atoi(body)
	if err != nil || n < 0 || n > DefaultMaxUAOutputLen {
		return nil, &UAExprError{Kind: ErrUAInvalidRepetition, Detail: fmt.Sprintf("无效重复次数 {%s}", body)}
	}
	return repNode{inner: inner, min: n, max: n}, nil
}

// EvaluateUAExpr parses and evaluates expr with an optional RNG and output length cap.
func EvaluateUAExpr(expr string, rng *rand.Rand, maxLen int) (string, error) {
	if maxLen <= 0 {
		maxLen = DefaultMaxUAOutputLen
	}
	node, err := ParseUAExpr(expr)
	if err != nil {
		return "", err
	}
	if rng == nil {
		rng = rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	}
	var out strings.Builder
	stepsLeft := DefaultMaxUAEvalSteps
	st := &uaEvalState{
		rng:       rng,
		maxLen:    maxLen,
		stepsLeft: &stepsLeft,
	}
	if err := node.eval(st, &out); err != nil {
		return "", err
	}
	result := out.String()
	if err := validateUAControlRunes(result); err != nil {
		return "", err
	}
	return result, nil
}

// UASession caches resolved User-Agent expressions for the lifetime of a session
// so a subscription/channel keeps a stable UA during playback (APTV Ch. 6.3).
type UASession struct {
	mu       sync.Mutex
	resolved map[string]string
	seed     maphash.Seed
}

// maxUASessionResolved bounds the per-session resolution cache so a long-running session fed
// many distinct expressions (e.g. a malicious subscription rotating UA strings) cannot grow
// the map without limit. Once full, new expressions use the same seeded
// resolution without being retained.
const maxUASessionResolved = 1024

// NewUASession returns a new User-Agent resolution session.
func NewUASession() *UASession {
	return &UASession{
		resolved: make(map[string]string),
		seed:     maphash.MakeSeed(),
	}
}

// Resolve resolves raw once per session. Plain browser UAs without expression syntax
// are returned verbatim after validation; valid expressions are evaluated once and cached.
func (s *UASession) Resolve(raw string) string {
	if validateUAControlRunes(raw) != nil {
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !HasUAExpressionSyntax(trimmed) {
		return trimmed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cached, ok := s.resolved[trimmed]; ok {
		return cached
	}
	if s.resolved == nil {
		s.resolved = make(map[string]string)
		s.seed = maphash.MakeSeed()
	}
	hash := maphash.String(s.seed, trimmed)
	val, err := EvaluateUAExpr(trimmed, rand.New(rand.NewPCG(hash, 0)), DefaultMaxUAOutputLen)
	if err != nil {
		// Fall back to raw text on invalid user-typed UA so requests are never silently emptied.
		return trimmed
	}
	if len(s.resolved) < maxUASessionResolved {
		s.resolved[trimmed] = val
	}
	return val
}

// ValidateUAExpr checks whether raw is either a plain UA or a valid random expression.
func ValidateUAExpr(raw string) error {
	if err := validateUAControlRunes(raw); err != nil {
		return err
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !HasUAExpressionSyntax(trimmed) {
		return nil
	}
	_, err := EvaluateUAExpr(trimmed, rand.New(rand.NewPCG(1, 2)), DefaultMaxUAOutputLen)
	var ue *UAExprError
	if errors.As(err, &ue) {
		return ue
	}
	return err
}

// Reset clears the session cache so subsequent calls generate fresh random UAs.
func (s *UASession) Reset() {
	s.mu.Lock()
	clear(s.resolved)
	s.seed = maphash.MakeSeed()
	s.mu.Unlock()
}
