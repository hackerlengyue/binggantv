package i18n

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode"
)

func TestWave12LaneBMyGoControlCatalogs(t *testing.T) {
	keys := []string{
		"undo", "redo", "cut", "copy", "paste", "delete", "selectAll",
		"search", "clear", "close", "find", "noResults", "more", "moreOptions",
	}
	for _, lang := range []string{"ar", "de", "es", "pt", "ru", "th", "tr", "vi"} {
		t.Run(lang, func(t *testing.T) {
			data, err := os.ReadFile("mygo/" + lang + ".json")
			if err != nil {
				t.Fatal(err)
			}
			var messages map[string]string
			if err := json.Unmarshal(data, &messages); err != nil {
				t.Fatal(err)
			}
			for _, name := range keys {
				key := "mygo." + name
				if strings.TrimSpace(messages[key]) == "" {
					t.Errorf("missing MyGo control message %q", key)
				}
			}
		})
	}
}

func TestWave12LaneBMediaCoreTranslations(t *testing.T) {
	for _, opt := range SupportedLanguages() {
		t.Run(string(opt.Code), func(t *testing.T) {
			for _, key := range coreKeys {
				value, ok := dictLookup(opt.Code, key)
				if !ok || strings.TrimSpace(value) == "" {
					t.Errorf("missing core translation for %q", key)
					continue
				}
				kv, kerr := parseFormatArgSpec(key)
				vv, verr := parseFormatArgSpec(value)
				if kerr != nil || verr != nil || !slices.Equal(kv, vv) {
					t.Errorf("format placeholders differ: %q (%v) -> %q (%v)", key, kerr, value, verr)
				}
				switch opt.Code {
				case LangZhHans, LangZhHant, LangZhHK, LangJa:
				default:
					if strings.ContainsFunc(value, func(r rune) bool { return unicode.Is(unicode.Han, r) }) {
						t.Errorf("unexpected Han characters: %q -> %q", key, value)
					}
				}
			}
		})
	}
}
