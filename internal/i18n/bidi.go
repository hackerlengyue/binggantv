package i18n

import (
	"strings"
	"unicode/utf8"
)

// UAX #9 explicit bidi isolate controls. Arabic UI text embeds Latin paths,
// versions and timestamps, and the default bidi algorithm reorders digits and
// punctuation around RTL words inside one isolate.
const (
	bidiLRI = '⁦' // LEFT-TO-RIGHT ISOLATE
	bidiRLI = '⁧' // RIGHT-TO-LEFT ISOLATE
	bidiFSI = '⁨' // FIRST STRONG ISOLATE
	bidiPDI = '⁩' // POP DIRECTIONAL ISOLATE
)

// IsolateDisplayLTR keeps a signed value or timestamp in LTR order in RTL UI.
// Embedded UAX #9 explicit directional formatting, isolate controls, directional
// marks (ALM/LRM/RLM), and paragraph separators (Bidi_Class=B) are stripped so
// untrusted values cannot close, override, or escape the enclosing isolate.
func IsolateDisplayLTR(lang Lang, value string) string {
	if value == "" || !IsRTL(lang) {
		return value
	}
	var b strings.Builder
	b.Grow(len(value) + 6)
	b.WriteRune(bidiLRI)
	writeSanitizedBidiString(&b, value)
	b.WriteRune(bidiPDI)
	return b.String()
}

// IsolateDisplayPath isolates a filesystem path for display inside RTL text.
//
// The whole path is wrapped in an LTR isolate so it reads left to right, and
// every path component between '/' or '\' separators is additionally wrapped in
// a first-strong isolate. Isolating components keeps a name like "2026.json"
// together when a sibling directory name is Arabic: without it the bidi
// algorithm renders "/نسخ/2026.json" as "/2026/نسخ.json", visually separating
// 2026 from .json. Normal path bytes (including any non-UTF-8 bytes) are
// preserved unchanged, while embedded UAX #9 explicit directional formatting
// and isolate controls (U+202A..U+202E, U+2066..U+2069), directional marks
// (U+061C, U+200E, U+200F), and paragraph separators (Bidi_Class=B: U+000A,
// U+000D, U+001C..U+001E, U+0085, U+2029) are stripped so untrusted names
// cannot close, override, or escape the isolate.
//
// The helper composes with translation templates that already wrap the path
// placeholder in an LTR isolate (for example the Arabic backup-export notice):
// nested isolates are legal UAX #9 sequences.
func IsolateDisplayPath(path string) string {
	if path == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(path) + 8)
	b.WriteRune(bidiLRI)
	start := 0
	for i := 0; i < len(path); i++ {
		switch path[i] {
		case '/', '\\':
			if i > start {
				writeIsolatedPathComponent(&b, path[start:i])
			}
			b.WriteByte(path[i])
			start = i + 1
		}
	}
	if start < len(path) {
		writeIsolatedPathComponent(&b, path[start:])
	}
	b.WriteRune(bidiPDI)
	return b.String()
}

// IsolateDisplayPathForLocale isolates a filesystem path for display only when
// lang resolves to an RTL locale. In LTR locales it returns path unchanged so
// no invisible UAX #9 bidi control runes are injected into copyable UI strings.
func IsolateDisplayPathForLocale(lang, path string) string {
	if path == "" || !IsRTL(ResolveLanguage(lang)) {
		return path
	}
	return IsolateDisplayPath(path)
}

// isParagraphSeparator reports whether r has UAX #9 Bidi_Class=B (Paragraph
// Separator), which terminates open isolates under UAX #9 Rule X8.
func isParagraphSeparator(r rune) bool {
	switch r {
	case '\n', '\r', '\u001c', '\u001d', '\u001e', '\u0085', '\u2029':
		return true
	default:
		return false
	}
}

// isDirectionalMark reports whether r is a UAX #9 invisible directional mark
// (ALM, LRM, or RLM) that can override neutral punctuation inside an isolate.
func isDirectionalMark(r rune) bool {
	return r == '\u061c' || r == '\u200e' || r == '\u200f'
}

func isExplicitBidiEmbeddingOrOverride(r rune) bool {
	return r >= '\u202a' && r <= '\u202e'
}

func isExplicitBidiControl(r rune) bool {
	return isExplicitBidiEmbeddingOrOverride(r) || (r >= '\u2066' && r <= '\u2069')
}

func isDisallowedBidiControl(r rune) bool {
	return isExplicitBidiControl(r) || isDirectionalMark(r) || isParagraphSeparator(r)
}

// trailingDisallowedBidiLen reports the UTF-8 byte length (1, 2, or 3) of any
// disallowed bidi control, directional mark, or UAX #9 paragraph separator
// sitting at the end of out. If includeIsolates is true, U+2066..U+2069 are
// also treated as disallowed. Because UTF-8 is prefix-free and lead bytes never
// appear as continuation bytes, checking the last 1..3 bytes on each pushed
// byte achieves exact fixed-point sanitization against raw-byte splicing in
// strictly O(N) time and one working buffer allocation.
func trailingDisallowedBidiLen(out []byte, includeIsolates bool) int {
	n := len(out)
	if n == 0 {
		return 0
	}
	b0 := out[n-1]
	if b0 == '\n' || b0 == '\r' || (b0 >= 0x1c && b0 <= 0x1e) {
		return 1
	}
	if n >= 2 {
		b1 := out[n-2]
		// U+0085 NEL (C2 85) and U+061C ALM (D8 9C).
		if (b1 == 0xc2 && b0 == 0x85) || (b1 == 0xd8 && b0 == 0x9c) {
			return 2
		}
	}
	if n >= 3 && out[n-3] == 0xe2 {
		b1 := out[n-2]
		if b1 == 0x80 {
			// U+200E LRM, U+200F RLM, U+2029 PS, U+202A..U+202E embeddings/overrides.
			if b0 == 0x8e || b0 == 0x8f || (b0 >= 0xa9 && b0 <= 0xae) {
				return 3
			}
		} else if includeIsolates && b1 == 0x81 {
			// U+2066..U+2069 LRI/RLI/FSI/PDI.
			if b0 >= 0xa6 && b0 <= 0xa9 {
				return 3
			}
		}
	}
	return 0
}

func writeSanitizedBidiString(b *strings.Builder, s string) {
	// Fast path: single O(N) scan with zero allocations when s has no
	// disallowed bytes/controls.
	dirty := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if isDisallowedBidiControl(r) {
			dirty = true
			break
		}
		i += size
	}
	if !dirty {
		b.WriteString(s)
		return
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		out = append(out, s[i])
		if drop := trailingDisallowedBidiLen(out, true); drop > 0 {
			out = out[:len(out)-drop]
		}
	}
	b.Write(out)
}

func writeIsolatedPathComponent(b *strings.Builder, component string) {
	b.WriteRune(bidiFSI)
	writeSanitizedBidiString(b, component)
	b.WriteRune(bidiPDI)
}

func containsBidiIsolateOpener(s string) bool {
	return strings.ContainsRune(s, bidiLRI) ||
		strings.ContainsRune(s, bidiRLI) ||
		strings.ContainsRune(s, bidiFSI)
}

// sanitizeBidiArgForIsolatedTemplate sanitizes a string argument interpolated
// into an RTL template that already contains explicit UAX #9 isolates. It
// runs in strictly O(N) time and O(N) space with zero buffer reallocations (at
// most one working buffer plus one exact-sized result string, or a single
// allocation when only closing unclosed openers), preserves invalid UTF-8 bytes
// verbatim, strips explicit embeddings/overrides, directional marks, and
// paragraph separators (including any formed by raw-byte splicing such as
// "\xc2\u200e\x85" -> U+0085 or repeated "\xe2...\u200e...\x80\xa9"), and
// preserves legitimate balanced isolates while dropping unmatched PDIs and
// closing any unclosed openers.
func sanitizeBidiArgForIsolatedTemplate(s string) string {
	// Fast path: zero allocations when s is already clean and balanced,
	// or a single exact-sized allocation when only closing unclosed openers.
	depth := 0
	dirty := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		switch {
		case isExplicitBidiEmbeddingOrOverride(r) || isDirectionalMark(r) || isParagraphSeparator(r):
			dirty = true
		case r == bidiLRI || r == bidiRLI || r == bidiFSI:
			depth++
		case r == bidiPDI:
			if depth > 0 {
				depth--
			} else {
				dirty = true
			}
		}
		if dirty {
			break
		}
		i += size
	}
	if !dirty {
		if depth == 0 {
			return s
		}
		var b strings.Builder
		b.Grow(len(s) + depth*utf8.RuneLen(bidiPDI))
		b.WriteString(s)
		for ; depth > 0; depth-- {
			b.WriteRune(bidiPDI)
		}
		return b.String()
	}

	out := make([]byte, 0, len(s))
	depth = 0
	for i := 0; i < len(s); i++ {
		out = append(out, s[i])
		if drop := trailingDisallowedBidiLen(out, false); drop > 0 {
			out = out[:len(out)-drop]
			continue
		}
		n := len(out)
		if n >= 3 && out[n-3] == 0xe2 && out[n-2] == 0x81 {
			switch out[n-1] {
			case 0xa6, 0xa7, 0xa8: // U+2066 LRI, U+2067 RLI, U+2068 FSI
				depth++
			case 0xa9: // U+2069 PDI
				if depth > 0 {
					depth--
				} else {
					out = out[:n-3]
				}
			}
		}
	}
	if depth == 0 {
		return string(out)
	}
	var b strings.Builder
	b.Grow(len(out) + depth*utf8.RuneLen(bidiPDI))
	b.Write(out)
	for ; depth > 0; depth-- {
		b.WriteRune(bidiPDI)
	}
	return b.String()
}

func sanitizeIsolatedFormatArgs(args []any) []any {
	var out []any
	for i, arg := range args {
		s, ok := arg.(string)
		if !ok {
			continue
		}
		sanitized := sanitizeBidiArgForIsolatedTemplate(s)
		if sanitized == s {
			continue
		}
		if out == nil {
			out = make([]any, len(args))
			copy(out, args)
		}
		out[i] = sanitized
	}
	if out != nil {
		return out
	}
	return args
}
