package i18n

import "strings"

// UAX #9 explicit bidi isolate controls. Arabic UI text embeds Latin paths,
// versions and timestamps, and the default bidi algorithm reorders digits and
// punctuation around RTL words inside one isolate.
const (
	bidiLRI = '⁦' // LEFT-TO-RIGHT ISOLATE
	bidiFSI = '⁨' // FIRST STRONG ISOLATE
	bidiPDI = '⁩' // POP DIRECTIONAL ISOLATE
)

// IsolateDisplayLTR keeps a signed value or timestamp in LTR order in RTL UI.
func IsolateDisplayLTR(lang Lang, value string) string {
	if value == "" || !IsRTL(lang) {
		return value
	}
	return string(bidiLRI) + value + string(bidiPDI)
}

// IsolateDisplayPath isolates a filesystem path for display inside RTL text.
//
// The whole path is wrapped in an LTR isolate so it reads left to right, and
// every path component between '/' or '\' separators is additionally wrapped in
// a first-strong isolate. Isolating components keeps a name like "2026.json"
// together when a sibling directory name is Arabic: without it the bidi
// algorithm renders "/نسخ/2026.json" as "/2026/نسخ.json", visually separating
// 2026 from .json. The path itself is not modified; removing the isolate marks
// from the result yields the original path byte for byte.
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

func writeIsolatedPathComponent(b *strings.Builder, component string) {
	b.WriteRune(bidiFSI)
	b.WriteString(component)
	b.WriteRune(bidiPDI)
}
