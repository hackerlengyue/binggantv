package i18n

import (
	"strings"
	"testing"
)

// TestRound59TForLangParity pins TForLang (no setting or environment lookup) to T's output
// for every language and every fallback path.
func TestRound59TForLangParity(t *testing.T) {
	langs := []Lang{
		LangZhHans, LangZhHant, LangZhHK, LangEn, LangJa, LangDe, LangEs,
		LangPt, LangRu, LangAr, LangTh, LangTr, LangVi,
	}
	keys := []string{"播放", "设置", "进度", "EPG", "+ 添加代理", "__round59_missing_key__"}
	for _, lang := range langs {
		for _, key := range keys {
			want := T(string(lang), key)
			if got := TForLang(lang, key); got != want {
				t.Errorf("TForLang(%s, %q) = %q, want T parity %q", lang, key, got, want)
			}
		}
	}
}

// TestRound59SettingLookupCoversEverySpelling ensures the prebuilt map still resolves every
// accepted setting spelling, including case-insensitive English names and aliases.
func TestRound59SettingLookupCoversEverySpelling(t *testing.T) {
	for _, opt := range SupportedLanguages() {
		spellings := []string{
			opt.SettingValue, opt.NativeName, string(opt.Code), opt.EnglishName,
			strings.ToUpper(opt.EnglishName), strings.ToLower(opt.EnglishName),
			" " + opt.SettingValue + " ",
		}
		for _, spelling := range spellings {
			got, ok := langFromSetting(spelling)
			if !ok || got != opt.Code {
				t.Errorf("langFromSetting(%q) = (%q, %v), want (%q, true)", spelling, got, ok, opt.Code)
			}
		}
	}
	for alias, want := range settingAliases {
		if got, ok := langFromSetting(alias); !ok || got != want {
			t.Errorf("langFromSetting(alias %q) = (%q, %v), want (%q, true)", alias, got, ok, want)
		}
	}
	for _, unknown := range []string{"", "   ", "Klingon", "xx_YY", FollowSystem} {
		if got, ok := langFromSetting(unknown); ok {
			t.Errorf("langFromSetting(%q) = (%q, true), want no match", unknown, got)
		}
	}
}

// TestRound59ParseLocaleCorrectness pins the in-place locale scanner to the previous
// FieldsFunc/ToLower behavior.
func TestRound59ParseLocaleCorrectness(t *testing.T) {
	cases := []struct {
		raw  string
		want Lang
	}{
		{"zh_CN.UTF-8", LangZhHans},
		{"ZH_CN.UTF-8", LangZhHans},
		{"zh-Hant-TW", LangZhHant},
		{"zh_HK", LangZhHK},
		{"zh_hant_hk", LangZhHK},
		{"en_US.UTF-8", LangEn},
		{"de_DE:en_US", LangDe},
		{"de_DE@euro", LangDe},
		{"C", LangZhHans},
		{"POSIX", LangZhHans},
		{"vi_VN.UTF-8", LangVi},
	}
	for _, tc := range cases {
		got, ok := parseLocaleLang(tc.raw)
		if !ok || got != tc.want {
			t.Errorf("parseLocaleLang(%q) = (%q, %v), want (%q, true)", tc.raw, got, ok, tc.want)
		}
	}
	if got, ok := parseLocaleLang("  "); ok {
		t.Errorf("parseLocaleLang(blank) = (%q, true), want no match", got)
	}
	if got, ok := parseLocaleLang("fr_FR.UTF-8"); ok {
		t.Errorf("parseLocaleLang(fr_FR.UTF-8) = (%q, true), want no match", got)
	}
}

// TestRound59ParseLocaleFastPathNoAlloc covers the single-token fast path: the common
// lowercase "xx_YY.UTF-8" form must not allocate.
func TestRound59ParseLocaleFastPathNoAlloc(t *testing.T) {
	for _, raw := range []string{"zh_cn.utf-8", "en_us.utf-8", "c", "de_de:en_us", "zh_hant_tw.utf-8"} {
		raw := raw
		if allocs := testing.AllocsPerRun(100, func() {
			_, _ = parseLocaleLang(raw)
		}); allocs != 0 {
			t.Errorf("parseLocaleLang(%q) allocated %.2f times per call, want 0", raw, allocs)
		}
	}
}

// TestRound59TranslatorResolvesOnce ensures Translator resolves the setting once and its
// closure ignores later environment changes, while new translators observe them.
func TestRound59TranslatorResolvesOnce(t *testing.T) {
	t.Setenv("LC_ALL", "")
	t.Setenv("LC_MESSAGES", "")
	t.Setenv("LANGUAGE", "")
	t.Setenv("LANG", "ja_JP.UTF-8")

	tr := Translator(FollowSystem)
	if got := tr("设置"); got != "設定" {
		t.Fatalf("Translator(FollowSystem)(设置) = %q, want 設定", got)
	}

	t.Setenv("LANG", "de_DE.UTF-8")
	if got := tr("设置"); got != "設定" {
		t.Errorf("Translator closure re-resolved the language after LANG changed: got %q, want 設定", got)
	}
	if got := Translator(FollowSystem)("设置"); got != "Einstellungen" {
		t.Errorf("a new Translator did not see the LANG change: got %q, want Einstellungen", got)
	}
	if got := Translator("English")("设置"); got != "Settings" {
		t.Errorf("Translator(English)(设置) = %q, want Settings", got)
	}
	if got := ResolveLanguage(FollowSystem); got != LangDe {
		t.Errorf("ResolveLanguage(FollowSystem) = %q, want %q after LANG change", got, LangDe)
	}
}

// TestRound59FollowSystemHonorsLiveEnvironment drives LC_ALL/LANG changes through the
// memoized FollowSystem path, proving t.Setenv still takes effect on every switch.
func TestRound59FollowSystemHonorsLiveEnvironment(t *testing.T) {
	t.Setenv("LC_ALL", "")
	t.Setenv("LC_MESSAGES", "")
	t.Setenv("LANGUAGE", "")
	t.Setenv("LANG", "zh_CN.UTF-8")

	steps := []struct {
		key, value string
		want       Lang
	}{
		{"LANG", "zh_TW.UTF-8", LangZhHant},
		{"LANG", "ja_JP.UTF-8", LangJa},
		{"LC_ALL", "ru_RU.UTF-8", LangRu},
		{"LC_ALL", "", LangJa},
		{"LANG", "zh_HK.UTF-8", LangZhHK},
		{"LANG", "en_US.UTF-8", LangEn},
	}
	for _, step := range steps {
		t.Setenv(step.key, step.value)
		if got := ResolveLanguage(FollowSystem); got != step.want {
			t.Fatalf("ResolveLanguage(%q) with %s=%q = %q, want %q", FollowSystem, step.key, step.value, got, step.want)
		}
	}
}

// TestRound59PlatformLocaleMemoInvalidates proves the cached FollowSystem resolution is
// invalidated when detectSystemLocale returns a different locale.
func TestRound59PlatformLocaleMemoInvalidates(t *testing.T) {
	t.Setenv("LC_ALL", "")
	t.Setenv("LC_MESSAGES", "")
	t.Setenv("LANGUAGE", "")
	t.Setenv("LANG", "")
	old := detectSystemLocale
	t.Cleanup(func() { detectSystemLocale = old })

	for _, tc := range []struct {
		platform string
		want     Lang
	}{
		{"en-US", LangEn},
		{"zh-Hant-TW", LangZhHant},
		{"fr-FR", LangZhHans},
		{"tr-TR", LangTr},
		{"en-US", LangEn},
	} {
		platform := tc.platform
		detectSystemLocale = func() string { return platform }
		if got := ResolveLanguage(FollowSystem); got != tc.want {
			t.Fatalf("ResolveLanguage(%q) with platform %q = %q, want %q", FollowSystem, platform, got, tc.want)
		}
	}
}

// TestRound59TranslationAllocations pins the per-frame paths to zero allocations.
func TestRound59TranslationAllocations(t *testing.T) {
	_ = T("English", "播放")

	if allocs := testing.AllocsPerRun(100, func() { _ = T("English", "播放") }); allocs != 0 {
		t.Errorf("T(setting, phrase) allocated %.2f times per call, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = TForLang(LangEn, "播放") }); allocs != 0 {
		t.Errorf("TForLang(LangEn, phrase) allocated %.2f times per call, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = TForLang(LangZhHant, "播放") }); allocs != 0 {
		t.Errorf("TForLang(LangZhHant, phrase) allocated %.2f times per call, want 0", allocs)
	}

	t.Setenv("LC_ALL", "")
	t.Setenv("LC_MESSAGES", "")
	t.Setenv("LANGUAGE", "")
	t.Setenv("LANG", "zh_CN.UTF-8")
	_ = ResolveLanguage(FollowSystem) // prime the environment memo
	if allocs := testing.AllocsPerRun(100, func() { _ = ResolveLanguage(FollowSystem) }); allocs != 0 {
		t.Errorf("ResolveLanguage(FollowSystem) allocated %.2f times per call after warm-up, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = T(FollowSystem, "播放") }); allocs != 0 {
		t.Errorf("T(FollowSystem, phrase) allocated %.2f times per call after warm-up, want 0", allocs)
	}
}
