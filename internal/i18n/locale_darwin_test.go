//go:build darwin

package i18n

import "testing"

func TestParseDarwinDefaultsLocaleFullList(t *testing.T) {
	raw := "(\n    \"fr-FR\",\n    \"ja-JP\",\n    \"en-US\"\n)\n"
	got := parseDarwinDefaultsLocale(raw)
	want := "fr-FR,ja-JP,en-US"
	if got != want {
		t.Fatalf("parseDarwinDefaultsLocale() = %q, want %q", got, want)
	}
	if lang, ok := parseLocaleLang(got); !ok || lang != LangJa {
		t.Fatalf("parseLocaleLang(%q) = (%q, %v), want (%q, true)", got, lang, ok, LangJa)
	}
}
