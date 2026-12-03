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

func TestDarwinPlatformLocaleRefreshesOnRuntimeLocaleChange(t *testing.T) {
	t.Cleanup(func() { SetRuntimeSystemLocale("") })
	origRead := readDarwinSystemLocaleFn
	origDetect := detectSystemLocale
	origPrefer := preferPlatformLocaleBeforeEnv
	t.Cleanup(func() {
		readDarwinSystemLocaleFn = origRead
		detectSystemLocale = origDetect
		preferPlatformLocaleBeforeEnv = origPrefer
		invalidatePlatformLocaleCache()
		envLocaleMemo.Store(nil)
	})
	t.Setenv("LC_ALL", "")
	t.Setenv("LC_MESSAGES", "")
	t.Setenv("LANGUAGE", "")
	t.Setenv("LANG", "")
	preferPlatformLocaleBeforeEnv = func() bool { return false }
	detectSystemLocale = platformSystemLocale

	current := "ja-JP"
	readDarwinSystemLocaleFn = func() string { return current }
	invalidatePlatformLocaleCache()
	envLocaleMemo.Store(nil)

	if got := ResolveLanguage(FollowSystem); got != LangJa {
		t.Fatalf("startup ResolveLanguage(FollowSystem) = %q, want %q", got, LangJa)
	}

	// Simulate switching macOS system language to an unsupported locale while running.
	current = "fr-FR"
	SetRuntimeSystemLocale("fr-FR")
	if got := ResolveLanguage(FollowSystem); got != LangZhHans {
		t.Fatalf("ResolveLanguage(FollowSystem) after live switch to fr-FR = %q, want %q", got, LangZhHans)
	}

	// Simulate macOS preferred languages with an unsupported primary and supported secondary.
	current = "fr-FR,en-US"
	SetRuntimeSystemLocale("fr-FR")
	if got := ResolveLanguage(FollowSystem); got != LangEn {
		t.Fatalf("ResolveLanguage(FollowSystem) with fr-FR,en-US = %q, want %q", got, LangEn)
	}
}
