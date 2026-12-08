package i18n

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

func TestSupportedLanguagesAll13(t *testing.T) {
	opts := SupportedLanguages()
	wantCodes := []Lang{
		LangZhHans, LangZhHant, LangZhHK, LangEn, LangJa, LangDe, LangEs,
		LangPt, LangRu, LangAr, LangTh, LangTr, LangVi,
	}
	if len(opts) != len(wantCodes) {
		t.Fatalf("SupportedLanguages returned %d options, want %d", len(opts), len(wantCodes))
	}
	seenCode := map[Lang]bool{}
	seenSetting := map[string]bool{}
	for i, want := range wantCodes {
		opt := opts[i]
		if opt.Code != want {
			t.Errorf("SupportedLanguages()[%d].Code = %q, want %q", i, opt.Code, want)
		}
		if opt.SettingValue == "" || opt.NativeName == "" || opt.EnglishName == "" {
			t.Errorf("language %q has an empty picker field: %+v", opt.Code, opt)
		}
		if seenCode[opt.Code] || seenSetting[opt.SettingValue] {
			t.Errorf("duplicate language option: %+v", opt)
		}
		seenCode[opt.Code] = true
		seenSetting[opt.SettingValue] = true
	}

	follow := FollowSystemOption()
	if follow.SettingValue != "跟随系统" || follow.NativeName != "跟随系统" || follow.EnglishName == "" {
		t.Errorf("FollowSystemOption = %+v", follow)
	}

	// Every picker value, native name, tag and English name resolves to its language.
	for _, opt := range opts {
		for _, setting := range []string{opt.SettingValue, opt.NativeName, string(opt.Code), opt.EnglishName} {
			if got := ResolveLanguage(setting); got != opt.Code {
				t.Errorf("ResolveLanguage(%q) = %q, want %q", setting, got, opt.Code)
			}
		}
	}

	// Returned slice must be a copy.
	opts[0].Code = "mutated"
	if SupportedLanguages()[0].Code != LangZhHans {
		t.Error("SupportedLanguages exposes its internal slice")
	}
}

func TestPreviewUnavailableNoticeUsesCompactMenuLabel(t *testing.T) {
	for _, opt := range SupportedLanguages() {
		t.Run(string(opt.Code), func(t *testing.T) {
			label := T(opt.SettingValue, "简洁")
			notice := T(opt.SettingValue, "当前为简洁视图，未展示预览图")
			if !strings.Contains(strings.ToLower(notice), strings.ToLower(label)) {
				t.Errorf("preview notice %q does not refer to its view by the menu label %q", notice, label)
			}
		})
	}
}

func TestResolveLanguageExplicitSettings(t *testing.T) {
	cases := []struct {
		setting string
		want    Lang
	}{
		{"English", LangEn},
		{"en", LangEn},
		{" English ", LangEn},
		{"english", LangEn},
		{"Simplified Chinese", LangZhHans},
		{"Traditional Chinese", LangZhHant},
		{"Traditional Chinese (Hong Kong)", LangZhHK},
		{"繁體中文", LangZhHant},
		{"繁體中文（台灣）", LangZhHant},
		{"繁體中文（澳門）", LangZhHant},
		{"中文", LangZhHans},
		{"zh-Hant", LangZhHant},
		{"zh-TW", LangZhHant},
		{"繁體中文（香港）", LangZhHK},
		{"zh-HK", LangZhHK},
		{"简体中文", LangZhHans},
		{"zh-Hans", LangZhHans},
		{"zh-CN", LangZhHans},
		{"日本語", LangJa},
		{"ja", LangJa},
		{"Japanese", LangJa},
		{"Deutsch", LangDe},
		{"de-DE", LangDe},
		{"German", LangDe},
		{"Español", LangEs},
		{"es", LangEs},
		{"Spanish", LangEs},
		{"Português", LangPt},
		{"pt-BR", LangPt},
		{"Portuguese", LangPt},
		{"Русский", LangRu},
		{"ru", LangRu},
		{"Russian", LangRu},
		{"العربية", LangAr},
		{"ar", LangAr},
		{"Arabic", LangAr},
		{"ไทย", LangTh},
		{"th", LangTh},
		{"Thai", LangTh},
		{"Türkçe", LangTr},
		{"tr", LangTr},
		{"Turkish", LangTr},
		{"Tiếng Việt", LangVi},
		{"vi", LangVi},
		{"Vietnamese", LangVi},
	}
	for _, tc := range cases {
		if got := ResolveLanguage(tc.setting); got != tc.want {
			t.Errorf("ResolveLanguage(%q) = %q, want %q", tc.setting, got, tc.want)
		}
	}
}

func TestResolveLanguageFromEnvironmentAndPlatform(t *testing.T) {
	envCases := []struct {
		lcAll string
		lang  string
		want  Lang
	}{
		{"en_US.UTF-8", "", LangEn},
		{"", "zh_TW.UTF-8", LangZhHant},
		{"zh_HK.UTF-8", "", LangZhHK},
		{"", "zh_CN.UTF-8", LangZhHans},
		{"", "zh_MO.UTF-8", LangZhHant},
		{"", "ja_JP.UTF-8", LangJa},
		{"", "de_DE.UTF-8", LangDe},
		{"", "es_ES.UTF-8", LangEs},
		{"", "pt_BR.UTF-8", LangPt},
		{"", "ru_RU.UTF-8", LangRu},
		{"", "ar_SA.UTF-8", LangAr},
		{"", "th_TH.UTF-8", LangTh},
		{"", "tr_TR.UTF-8", LangTr},
		{"", "vi_VN.UTF-8", LangVi},
		{"de_DE:en_US", "", LangDe},
		{"C", "", LangZhHans},
	}
	for _, tc := range envCases {
		t.Run("system_"+tc.lcAll+"_"+tc.lang, func(t *testing.T) {
			oldPrefer := preferPlatformLocaleBeforeEnv
			preferPlatformLocaleBeforeEnv = func() bool { return false }
			t.Cleanup(func() { preferPlatformLocaleBeforeEnv = oldPrefer })
			t.Setenv("LC_ALL", tc.lcAll)
			t.Setenv("LC_MESSAGES", "")
			t.Setenv("LANGUAGE", "")
			t.Setenv("LANG", tc.lang)
			if got := ResolveLanguage(FollowSystem); got != tc.want {
				t.Errorf("ResolveLanguage(%q) with LC_ALL=%q LANG=%q = %q, want %q", FollowSystem, tc.lcAll, tc.lang, got, tc.want)
			}
		})
	}

	// Desktop launches without LC_ALL/LANG/LC_MESSAGES/LANGUAGE resolve via platform locale.
	for _, tc := range []struct {
		platform string
		want     Lang
	}{
		{"en-US", LangEn},
		{"en_GB", LangEn},
		{"zh-Hant-TW", LangZhHant},
		{"zh-CHT", LangZhHant},
		{"zh-CHS", LangZhHans},
		{"zh-HK", LangZhHK},
		{"zh-Hans-CN", LangZhHans},
		{"fr-FR,ja-JP,en-US", LangJa},
		{"ja-JP", LangJa},
		{"de-DE", LangDe},
		{"es-ES", LangEs},
		{"pt-BR", LangPt},
		{"ru-RU", LangRu},
		{"ar-SA", LangAr},
		{"th-TH", LangTh},
		{"tr-TR", LangTr},
		{"vi-VN", LangVi},
		{"", LangZhHans},
	} {
		t.Run("platform_"+tc.platform, func(t *testing.T) {
			t.Setenv("LC_ALL", "")
			t.Setenv("LC_MESSAGES", "")
			t.Setenv("LANGUAGE", "")
			t.Setenv("LANG", "")
			old := detectSystemLocale
			detectSystemLocale = func() string { return tc.platform }
			t.Cleanup(func() { detectSystemLocale = old })
			if got := ResolveLanguage(FollowSystem); got != tc.want {
				t.Errorf("ResolveLanguage(%q) with platform=%q = %q, want %q", FollowSystem, tc.platform, got, tc.want)
			}
		})
	}
}

func TestWindowsLocalePrecedenceAndUTF16MultiSZ(t *testing.T) {
	t.Cleanup(func() { SetRuntimeSystemLocale("") })
	oldPrefer := preferPlatformLocaleBeforeEnv
	oldDetect := detectSystemLocale
	preferPlatformLocaleBeforeEnv = func() bool { return true }
	t.Cleanup(func() {
		preferPlatformLocaleBeforeEnv = oldPrefer
		detectSystemLocale = oldDetect
	})

	// On Windows, OS display language must beat POSIX shell vars (e.g. Git Bash LANG=C / en_US).
	t.Setenv("LC_ALL", "en_US.UTF-8")
	t.Setenv("LC_MESSAGES", "")
	t.Setenv("LANGUAGE", "")
	t.Setenv("LANG", "C")
	detectSystemLocale = func() string { return "zh-Hant-TW,en-US" }
	if got := ResolveLanguage(FollowSystem); got != LangZhHant {
		t.Fatalf("Windows display language zh-Hant-TW should beat LANG/LC_ALL, got %q", got)
	}
	// Legacy Windows Traditional Chinese tag zh-CHT resolves to Traditional Chinese.
	detectSystemLocale = func() string { return "zh-CHT" }
	if got := ResolveLanguage(FollowSystem); got != LangZhHant {
		t.Fatalf("Windows legacy zh-CHT = %q, want %q", got, LangZhHant)
	}
	// When OS display language is unsupported/empty, fall back to env vars cleanly.
	detectSystemLocale = func() string { return "fr-FR" }
	t.Setenv("LC_ALL", "")
	t.Setenv("LANG", "ja_JP.UTF-8")
	if got := ResolveLanguage(FollowSystem); got != LangJa {
		t.Fatalf("Windows unsupported OS locale fallback to LANG = %q, want %q", got, LangJa)
	}
	// Live runtime locale override always takes top priority.
	SetRuntimeSystemLocale("zh-Hant-HK")
	if got := ResolveLanguage(FollowSystem); got != LangZhHK {
		t.Fatalf("runtime override zh-Hant-HK = %q, want %q", got, LangZhHK)
	}

	// Multi-SZ UTF-16 parser handles empty, single, multi-tag, whitespace, and missing double-null.
	encode := func(items ...string) []uint16 {
		var buf []uint16
		for _, item := range items {
			for _, r := range item {
				buf = append(buf, uint16(r))
			}
			buf = append(buf, 0)
		}
		buf = append(buf, 0)
		return buf
	}
	if got := parseUTF16MultiSZ(nil); got != "" {
		t.Errorf("parseUTF16MultiSZ(nil) = %q, want empty", got)
	}
	if got := parseUTF16MultiSZ([]uint16{0}); got != "" {
		t.Errorf("parseUTF16MultiSZ([0]) = %q, want empty", got)
	}
	if got := parseUTF16MultiSZ(encode("zh-Hans-CN", " en-US ", "ja-JP")); got != "zh-Hans-CN,en-US,ja-JP" {
		t.Errorf("parseUTF16MultiSZ multi = %q, want zh-Hans-CN,en-US,ja-JP", got)
	}
	// Truncated buffer without trailing zero still parses safely without panic.
	truncated := []uint16{'e', 'n', '-', 'U', 'S'}
	if got := parseUTF16MultiSZ(truncated); got != "en-US" {
		t.Errorf("parseUTF16MultiSZ truncated = %q, want en-US", got)
	}
}

func TestSetRuntimeSystemLocaleOverride(t *testing.T) {
	t.Cleanup(func() { SetRuntimeSystemLocale("") })
	oldPrefer := preferPlatformLocaleBeforeEnv
	preferPlatformLocaleBeforeEnv = func() bool { return false }
	t.Cleanup(func() { preferPlatformLocaleBeforeEnv = oldPrefer })

	t.Setenv("LC_ALL", "")
	t.Setenv("LC_MESSAGES", "")
	t.Setenv("LANGUAGE", "")
	t.Setenv("LANG", "en_US.UTF-8")

	old := detectSystemLocale
	detectSystemLocale = func() string { return "de-DE" }
	t.Cleanup(func() { detectSystemLocale = old })

	// Without runtime override, LANG wins over platformSystemLocale.
	if got := ResolveLanguage(FollowSystem); got != LangEn {
		t.Fatalf("baseline ResolveLanguage(FollowSystem) = %q, want %q", got, LangEn)
	}

	// Runtime override takes precedence for FollowSystem (both over LANG and cached platform locale).
	SetRuntimeSystemLocale("ja-JP")
	if got := RuntimeSystemLocale(); got != "ja-JP" {
		t.Fatalf("RuntimeSystemLocale() = %q, want %q", got, "ja-JP")
	}
	if got := ResolveLanguage(FollowSystem); got != LangJa {
		t.Fatalf("ResolveLanguage(FollowSystem) after ja-JP = %q, want %q", got, LangJa)
	}
	if got := ResolveLanguage(""); got != LangJa {
		t.Fatalf("ResolveLanguage(\"\") after ja-JP = %q, want %q", got, LangJa)
	}
	// Explicit settings stay unaffected by the runtime system locale.
	if got := ResolveLanguage("Deutsch"); got != LangDe {
		t.Fatalf("ResolveLanguage(Deutsch) = %q, want %q", got, LangDe)
	}

	// Switching live override updates immediately.
	SetRuntimeSystemLocale("zh-HK")
	if got := ResolveLanguage(FollowSystem); got != LangZhHK {
		t.Fatalf("ResolveLanguage(FollowSystem) after zh-HK = %q, want %q", got, LangZhHK)
	}

	// Switching live override to an unsupported locale must not fall back to
	// stale LANG or a contradictory startup platform locale.
	SetRuntimeSystemLocale("fr-FR")
	if got := ResolveLanguage(FollowSystem); got != LangZhHans {
		t.Fatalf("ResolveLanguage(FollowSystem) after unsupported fr-FR = %q, want %q", got, LangZhHans)
	}

	// When the refreshed platform preferred-language list starts with the same
	// primary language as the live unsupported locale, honor its secondary fallback.
	detectSystemLocale = func() string { return "fr-FR,ja-JP,en-US" }
	SetRuntimeSystemLocale("fr-FR")
	if got := ResolveLanguage(FollowSystem); got != LangJa {
		t.Fatalf("ResolveLanguage(FollowSystem) with fr-FR secondary ja-JP = %q, want %q", got, LangJa)
	}
	detectSystemLocale = func() string { return "de-DE" }

	// Clearing the override falls back to normal resolution.
	SetRuntimeSystemLocale("")
	if got := RuntimeSystemLocale(); got != "" {
		t.Fatalf("RuntimeSystemLocale() after clear = %q, want empty", got)
	}
	if got := ResolveLanguage(FollowSystem); got != LangEn {
		t.Fatalf("ResolveLanguage(FollowSystem) after clear = %q, want %q", got, LangEn)
	}
}

func TestTranslationFallbacks(t *testing.T) {
	if got := T("English", "进度"); got != "Progress" {
		t.Errorf("T(English, 进度) = %q, want %q", got, "Progress")
	}
	if got := T("繁體中文", "进度"); got != "進度" {
		t.Errorf("T(繁體中文, 进度) = %q, want %q", got, "進度")
	}
	if got := T("繁體中文（香港）", "网络"); got != "網絡" {
		t.Errorf("T(zh-HK, 网络) = %q, want %q", got, "網絡")
	}
	if got := T("日本語", "设置"); got != "設定" {
		t.Errorf("T(日本語, 设置) = %q, want %q", got, "設定")
	}
	if got := T("English", "EPG"); got != "EPG" {
		t.Errorf("T(English, EPG) = %q, want %q", got, "EPG")
	}
	if got := T("繁體中文", "EPG"); got != "EPG" {
		t.Errorf("T(繁體中文, EPG) = %q, want %q", got, "EPG")
	}
	if got := T("English", "__unknown_key__"); got != "__unknown_key__" {
		t.Errorf("T English fallback = %q, want original key", got)
	}
	if got := T("日本語", "__unknown_key__"); got != "__unknown_key__" {
		t.Errorf("T Japanese fallback = %q, want original key", got)
	}

	// A locale without an entry uses the English catalog.
	if got := TForLang(Lang("und"), "设置"); got != "Settings" {
		t.Errorf("translation without a locale catalog = %q, want Settings", got)
	}
}

func TestTf(t *testing.T) {
	const key = "将展开 %d 个候选地址（上限 %d）"
	want := "Will expand 5 candidate URLs (max 200)"
	if got := Tf("English", key, 5, 200); got != want {
		t.Errorf("Tf(English, %q, 5, 200) = %q, want %q", key, got, want)
	}
	if got := Tf("简体中文", "进度 %d%%", 42); got != "进度 42%" {
		t.Errorf("Tf zh-Hans = %q, want %q", got, "进度 42%")
	}
}

func TestIsRTL(t *testing.T) {
	for _, lang := range []Lang{LangZhHans, LangZhHant, LangZhHK, LangEn, LangJa, LangDe, LangEs, LangPt, LangRu, LangTh, LangTr, LangVi} {
		if IsRTL(lang) {
			t.Errorf("IsRTL(%s) = true, want false", lang)
		}
	}
	if !IsRTL(LangAr) {
		t.Error("IsRTL(ar) = false, want true")
	}
	if IsRTL("xx") {
		t.Error("IsRTL(unknown) = true, want false")
	}
}

func TestDictionariesNonEmptyAndComplete(t *testing.T) {
	dicts := map[Lang]map[string]string{
		LangEn:     dictEn,
		LangZhHant: dictZhHant,
		LangZhHK:   zhHKOverrides,
		LangJa:     dictJa,
		LangDe:     dictDe,
		LangEs:     dictEs,
		LangPt:     dictPt,
		LangRu:     dictRu,
		LangAr:     dictAr,
		LangTh:     dictTh,
		LangTr:     dictTr,
		LangVi:     dictVi,
	}
	for lang, dict := range dicts {
		if len(dict) == 0 {
			t.Fatalf("dictionary %s is empty", lang)
		}
		for k, v := range dict {
			if strings.TrimSpace(k) == "" {
				t.Errorf("language %s has an empty key", lang)
			}
			if strings.TrimSpace(v) == "" {
				t.Errorf("language %s has an empty translation for key %q", lang, k)
			}
			kv, kerr := parseFormatArgSpec(k)
			vv, verr := parseFormatArgSpec(v)
			if kerr != nil || verr != nil || !slices.Equal(kv, vv) {
				t.Errorf("language %s key %q has format spec %v (%v) but translation %q has %v (%v)", lang, k, kv, kerr, v, vv, verr)
			}
		}
	}

	// English and Traditional Chinese must cover exactly the same key set.
	if missing, extra := diffKeys(dictEn, dictZhHant); len(missing) > 0 || len(extra) > 0 {
		t.Errorf("dictZhHant key set diverges from dictEn: missing %v, extra %v", missing, extra)
	}

	// zh-HK covers every zh-Hant phrase (with Hong Kong overrides).
	for k, want := range dictZhHant {
		if v, ok := zhHKOverrides[k]; ok {
			want = v
		}
		if got := TForLang(LangZhHK, k); got != want {
			t.Errorf("zh-HK %q = %q, want %q", k, got, want)
		}
	}
}

func TestNoDuplicateSourceDictionaryKeys(t *testing.T) {
	normalized := strings.ReplaceAll(catalogTSV, "\r\n", "\n")
	lines := strings.Split(strings.TrimSuffix(normalized, "\n"), "\n")
	if len(lines) < 2 || lines[0] != catalogTSVHeader {
		t.Fatalf("catalog.tsv missing expected header %q", catalogTSVHeader)
	}
	seen := make(map[string]int, len(lines))
	for i, line := range lines[1:] {
		lineNo := i + 2
		if strings.ContainsRune(line, '\r') {
			t.Fatalf("catalog.tsv:%d contains CR character", lineNo)
		}
		cols := strings.Split(line, "\t")
		if len(cols) != numLangs {
			t.Fatalf("catalog.tsv:%d has %d columns, want %d", lineNo, len(cols), numLangs)
		}
		key := unescapeTSV(cols[0])
		if isBlankCell(key) {
			t.Fatalf("catalog.tsv:%d has empty key", lineNo)
		}
		if prev, dup := seen[key]; dup {
			t.Errorf("duplicate key %q at catalog.tsv:%d (first at line %d)", key, lineNo, prev)
		}
		seen[key] = lineNo
		for col := idxZhHant; col < numLangs; col++ {
			val := unescapeTSV(cols[col])
			if col == idxZhHK {
				if cols[col] != "" && (isBlankCell(val) || val == unescapeTSV(cols[idxZhHant])) {
					t.Errorf("catalog.tsv:%d key %q has blank or redundant zh-HK override %q", lineNo, key, val)
				}
			} else if isBlankCell(val) {
				t.Errorf("catalog.tsv:%d key %q missing %s translation", lineNo, key, indexToLang[col])
			}
		}
	}
	if len(seen) != len(dictEn) {
		t.Fatalf("catalog.tsv unique row count %d != dictEn size %d", len(seen), len(dictEn))
	}
}

func TestLoadCatalogCRLFEquivalence(t *testing.T) {
	lf := strings.ReplaceAll(catalogTSV, "\r\n", "\n")
	crlf := strings.ReplaceAll(lf, "\n", "\r\n")
	want := loadCatalog(lf)
	got := loadCatalog(crlf)
	for col := idxZhHant; col < numLangs; col++ {
		if len(got[col]) != len(want[col]) {
			t.Fatalf("col %d (%s): CRLF len=%d != LF len=%d", col, indexToLang[col], len(got[col]), len(want[col]))
		}
		for k, wantVal := range want[col] {
			if gotVal, ok := got[col][k]; !ok || gotVal != wantVal {
				t.Fatalf("col %d (%s) key %q: CRLF=%q (ok=%v), want %q", col, indexToLang[col], k, gotVal, ok, wantVal)
			}
		}
	}
}

func TestRefreshAndFilePickerTranslationsAllLocales(t *testing.T) {
	keys := []string{
		"已刷新全部 %d 个配置",
		"已跳过 %d 个已变更的配置",
		"已刷新 %d 个配置，%d 个跳过",
		"已刷新 %d 个配置，%d 个失败，%d 个跳过",
		"已刷新 %d 个配置，%d 个失败",
		"%d 个配置刷新失败，%d 个跳过",
		"%d 个配置刷新失败",
		"刷新中",
		"正在刷新 %d 个配置...",
		"正在自动刷新 %d 个配置...",
		"选择直播源文件",
		"直播源列表",
		"选择本地视频文件",
		"视频文件",
		"打开文件对话框失败：",
		"保存失败：",
		"选择视频文件失败：",
		"导入本地文件失败：",
	}
	for _, opt := range SupportedLanguages() {
		t.Run(string(opt.Code), func(t *testing.T) {
			for _, key := range keys {
				value, ok := dictLookup(opt.Code, key)
				if !ok || value == "" {
					t.Errorf("missing locale entry for %q", key)
				}
			}
		})
	}
}

func TestAllLanguagesTranslateCoreUI(t *testing.T) {
	for _, opt := range SupportedLanguages() {
		t.Run(string(opt.Code), func(t *testing.T) {
			for key := range dictEn {
				val, ok := dictLookup(opt.Code, key)
				if !ok || strings.TrimSpace(val) == "" {
					t.Errorf("missing translation for %q", key)
					continue
				}
				if got := TForLang(opt.Code, key); got != val {
					t.Errorf("TForLang(%s, %q) = %q, want %q", opt.Code, key, got, val)
				}
			}
			for key := range dictionaryForTest(opt.Code) {
				if _, ok := dictEn[key]; !ok {
					t.Errorf("key %q is absent from dictEn", key)
				}
			}
		})
	}
}

func TestTranslationIdentityForZhHans(t *testing.T) {
	for key := range dictEn {
		if got := T("简体中文", key); got != key {
			t.Errorf("T(zh-Hans, %q) = %q, want identity", key, got)
		}
		if got := T(string(LangZhHans), key); got != key {
			t.Errorf("T(%s, %q) = %q, want identity", LangZhHans, key, got)
		}
	}
}

func TestSettingsProgressAndExternalSubtitleTranslations(t *testing.T) {
	keys := []string{
		"正在删除模型：",
		"正在切换投屏接收状态…",
		"正在读取本地模型…",
		"首次打开需要扫描模型目录，请稍候",
		"外挂字幕",
	}
	for _, lang := range SupportedLanguages() {
		t.Run(string(lang.Code), func(t *testing.T) {
			for _, key := range keys {
				value, ok := dictLookup(lang.Code, key)
				if !ok {
					t.Errorf("missing translation for %q", key)
					continue
				}
				if got := T(lang.SettingValue, key); got != value {
					t.Errorf("T(%q, %q) = %q, want %q", lang.SettingValue, key, got, value)
				}
			}
		})
	}
}

// TestAllCodebaseTranslationLiteralsCovered scans non-test Go files across the
// repository via go/ast for i18n.T / i18n.Tf / i18n.TForLang and translator
// helper/closure calls, verifying every literal UI string exists in catalog.tsv.
func TestAllCodebaseTranslationLiteralsCovered(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		t.Fatalf("expected go.mod at repo root %q: %v", repoRoot, err)
	}

	fset := token.NewFileSet()
	found := make(map[string][]string)
	totalCallSites := 0

	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules", "third_party":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		relPath, _ := filepath.Rel(repoRoot, path)
		relSlash := filepath.ToSlash(relPath)
		if strings.HasPrefix(relSlash, "internal/i18n/") {
			return nil
		}

		src, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if !bytes.Contains(src, []byte("i18n")) &&
			!bytes.Contains(src, []byte("tr")) &&
			!bytes.Contains(src, []byte("locText")) &&
			!bytes.Contains(src, []byte("tLang")) {
			return nil
		}

		file, parseErr := parser.ParseFile(fset, path, src, 0)
		if parseErr != nil && file == nil {
			t.Logf("i18n scan: skipping unparsable file %s: %v", relSlash, parseErr)
			return nil
		}
		alias := fileI18nImportAlias(file)
		scanFileTranslationLiterals(fset, file, relSlash, alias, found, &totalCallSites)
		return nil
	})
	if err != nil {
		t.Fatalf("scan codebase for translation calls: %v", err)
	}

	if totalCallSites == 0 || len(found) == 0 {
		t.Fatalf("expected to discover translation literals across codebase, got %d call sites / %d unique keys", totalCallSites, len(found))
	}

	keys := make([]string, 0, len(found))
	for k := range found {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		locs := strings.Join(found[key], ", ")
		if strings.TrimSpace(key) == "" {
			t.Errorf("empty translation literal at %s", locs)
			continue
		}
		for _, lang := range []Lang{LangEn, LangZhHant} {
			val, ok := dictLookup(lang, key)
			if !ok || strings.TrimSpace(val) == "" {
				t.Errorf("key %q (%s) missing from %s dictionary", key, locs, lang)
				continue
			}
			if got := TForLang(lang, key); got != val {
				t.Errorf("TForLang(%s, %q) = %q, want %q (%s)", lang, key, got, val, locs)
			}
		}
	}
}

func fileI18nImportAlias(file *ast.File) string {
	for _, imp := range file.Imports {
		if imp.Path == nil {
			continue
		}
		impPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if strings.HasSuffix(impPath, "/internal/i18n") || impPath == "internal/i18n" {
			if imp.Name != nil && imp.Name.Name != "" && imp.Name.Name != "." && imp.Name.Name != "_" {
				return imp.Name.Name
			}
			return "i18n"
		}
	}
	return ""
}

func stringLiteralAt(expr ast.Expr) (string, bool) {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			break
		}
		expr = paren.X
	}
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	val, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	return val, true
}

func isTranslatorClosureExpr(expr ast.Expr, i18nAlias string) bool {
	switch e := expr.(type) {
	case *ast.CallExpr:
		switch fn := e.Fun.(type) {
		case *ast.SelectorExpr:
			if id, ok := fn.X.(*ast.Ident); ok && i18nAlias != "" && id.Name == i18nAlias && fn.Sel.Name == "Translator" {
				return true
			}
		case *ast.Ident:
			if fn.Name == "trFunc" {
				return true
			}
		}
	case *ast.FuncLit:
		if e.Type == nil || e.Type.Params == nil || len(e.Type.Params.List) == 0 || e.Body == nil {
			return false
		}
		firstField := e.Type.Params.List[0]
		if len(firstField.Names) == 0 {
			return false
		}
		paramName := firstField.Names[0].Name
		wrapsI18n := false
		ast.Inspect(e.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if pkg, ok := sel.X.(*ast.Ident); ok && i18nAlias != "" && pkg.Name == i18nAlias {
					switch sel.Sel.Name {
					case "T", "Tf", "TForLang":
						if len(call.Args) >= 2 {
							if argID, ok := call.Args[1].(*ast.Ident); ok && argID.Name == paramName {
								wrapsI18n = true
								return false
							}
						}
					}
				}
			}
			return true
		})
		return wrapsI18n
	}
	return false
}

func containsHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func scanFileTranslationLiterals(
	fset *token.FileSet,
	file *ast.File,
	relPath string,
	i18nAlias string,
	found map[string][]string,
	totalCallSites *int,
) {
	record := func(pos token.Pos, key string, direct bool) {
		if !direct && !containsHan(key) {
			if _, cataloged := dictEn[key]; !cataloged {
				return
			}
		}
		*totalCallSites++
		loc := fmt.Sprintf("%s:%d", relPath, fset.Position(pos).Line)
		if !slices.Contains(found[key], loc) {
			found[key] = append(found[key], loc)
		}
	}

	defaultHelpers := map[string]bool{
		"tr":     true,
		"trf":    true,
		"tLang":  true,
		"trHint": true,
		"trUI":   true,
	}
	methodHelpers := map[string]bool{
		"tr":       true,
		"trf":      true,
		"trPlayer": true,
		"locText":  true,
	}

	scanScope := func(root ast.Node) {
		localTranslators := make(map[string]bool)
		maps.Copy(localTranslators, defaultHelpers)

		ast.Inspect(root, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, lhs := range assign.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok || i >= len(assign.Rhs) {
					continue
				}
				if isTranslatorClosureExpr(assign.Rhs[i], i18nAlias) {
					localTranslators[id.Name] = true
				}
			}
			return true
		})

		ast.Inspect(root, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				if pkg, ok := fn.X.(*ast.Ident); ok && i18nAlias != "" && pkg.Name == i18nAlias {
					switch fn.Sel.Name {
					case "T", "Tf", "TForLang":
						if len(call.Args) >= 2 {
							if key, ok := stringLiteralAt(call.Args[1]); ok {
								record(call.Args[1].Pos(), key, true)
							}
						}
						return true
					}
				}
				if methodHelpers[fn.Sel.Name] {
					if key, ok := stringLiteralAt(call.Args[0]); ok {
						record(call.Args[0].Pos(), key, false)
					}
				}
			case *ast.Ident:
				if localTranslators[fn.Name] {
					if key, ok := stringLiteralAt(call.Args[0]); ok {
						record(call.Args[0].Pos(), key, false)
					}
				}
			}
			return true
		})
	}

	for _, decl := range file.Decls {
		scanScope(decl)
	}
}

func dictionaryForTest(lang Lang) map[string]string {
	switch lang {
	case LangEn:
		return dictEn
	case LangZhHant:
		return dictZhHant
	case LangZhHK:
		effective := maps.Clone(dictZhHant)
		maps.Copy(effective, zhHKOverrides)
		return effective
	case LangJa:
		return dictJa
	case LangDe:
		return dictDe
	case LangEs:
		return dictEs
	case LangPt:
		return dictPt
	case LangRu:
		return dictRu
	case LangAr:
		return dictAr
	case LangTh:
		return dictTh
	case LangTr:
		return dictTr
	case LangVi:
		return dictVi
	}
	return nil
}

// parseFormatArgSpec parses Go fmt conversion directives from s and returns
// the consumed 1-based argument signatures (e.g. "1:d", "2:s") ordered by
// argument index, rejecting malformed directives, stray trailing '%', or
// invalid positional indices. Handles '%%', '*' width/precision (which consume
// an int argument), and explicit '[n]' argument indexing.
func parseFormatArgSpec(s string) ([]string, error) {
	type fmtArgCat uint16
	const (
		catInt fmtArgCat = 1 << iota
		catFloat
		catString
		catByteSlice
		catFloatSlice
		catBool
		catBoolSlice
		catPointer
		catError
		catAny
		catAll = catInt | catFloat | catString | catByteSlice | catFloatSlice | catBool | catBoolSlice | catPointer | catError | catAny
	)
	verbCategories := func(verb string) fmtArgCat {
		switch verb {
		case "v", "T":
			return catAll
		case "t":
			return catBool | catBoolSlice
		case "b":
			return catInt | catFloat | catByteSlice | catFloatSlice | catPointer
		case "c", "O", "U":
			return catInt | catByteSlice
		case "d", "o":
			return catInt | catByteSlice | catPointer
		case "q":
			return catInt | catString | catByteSlice | catError
		case "x", "X":
			return catInt | catFloat | catString | catByteSlice | catFloatSlice | catPointer | catError
		case "e", "E", "f", "F", "g", "G":
			return catFloat | catFloatSlice
		case "s":
			return catString | catByteSlice | catError | catInt
		case "p":
			return catPointer | catByteSlice | catFloatSlice | catBoolSlice | catError
		case "w":
			return catError
		default:
			return 0
		}
	}

	verbSets := make(map[int][]string)
	starWidth := make(map[int]bool)
	starPrec := make(map[int]bool)
	verbStarWidth := make(map[int]map[int]bool)
	verbStarPrec := make(map[int]map[int]bool)
	allowedCats := make(map[int]fmtArgCat)
	intersectCat := func(idx int, mask fmtArgCat, desc string) error {
		cur, ok := allowedCats[idx]
		if !ok {
			cur = catAll
		}
		next := cur & mask
		if next == 0 {
			return fmt.Errorf("incompatible format directive %s for argument %d (prior verbs %v, width=%v prec=%v)", desc, idx, verbSets[idx], starWidth[idx], starPrec[idx])
		}
		allowedCats[idx] = next
		return nil
	}
	recordStar := func(idx int, role string) error {
		if idx <= 0 {
			return fmt.Errorf("invalid positional argument index %d", idx)
		}
		if err := intersectCat(idx, catInt, "*"+role); err != nil {
			return err
		}
		if role == "width" {
			starWidth[idx] = true
		} else {
			starPrec[idx] = true
		}
		return nil
	}
	recordVerb := func(idx int, typ string, widthOwner, precOwner int) error {
		if idx <= 0 {
			return fmt.Errorf("invalid positional argument index %d", idx)
		}
		mask := verbCategories(typ)
		if mask == 0 {
			return fmt.Errorf("unsupported conversion verb %%%s for argument %d", typ, idx)
		}
		if err := intersectCat(idx, mask, "%"+typ); err != nil {
			return err
		}
		if !slices.Contains(verbSets[idx], typ) {
			verbSets[idx] = append(verbSets[idx], typ)
		}
		if widthOwner > 0 && widthOwner != idx {
			if verbStarWidth[idx] == nil {
				verbStarWidth[idx] = make(map[int]bool)
			}
			verbStarWidth[idx][widthOwner] = true
		}
		if precOwner > 0 && precOwner != idx {
			if verbStarPrec[idx] == nil {
				verbStarPrec[idx] = make(map[int]bool)
			}
			verbStarPrec[idx][precOwner] = true
		}
		return nil
	}

	tooLarge := func(x int) bool {
		const max int = 1_000_000
		return x > max || x < -max
	}
	parseFmtNum := func(s string, pos int) (num int, isNum bool, next int, overflow bool) {
		for next = pos; next < len(s) && s[next] >= '0' && s[next] <= '9'; next++ {
			if tooLarge(num) {
				return 0, false, len(s), true
			}
			num = num*10 + int(s[next]-'0')
			isNum = true
		}
		return num, isNum, next, false
	}
	parseIndex := func(s string, pos int) (idx int, next int, hasIdx bool, err error) {
		if pos >= len(s) || s[pos] != '[' {
			return 0, pos, false, nil
		}
		end := strings.IndexByte(s[pos+1:], ']')
		if end < 0 {
			return 0, pos, false, fmt.Errorf("unterminated argument index at %d", pos)
		}
		numStr := s[pos+1 : pos+1+end]
		if len(numStr) == 0 {
			return 0, pos, false, fmt.Errorf("empty argument index []")
		}
		n, isNum, parsedEnd, overflow := parseFmtNum(numStr, 0)
		if overflow || !isNum || parsedEnd != len(numStr) || n <= 0 {
			return 0, pos, false, fmt.Errorf("invalid argument index [%s]", numStr)
		}
		return n, pos + 2 + end, true, nil
	}

	nextArg := 1
	literalPercents := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			continue
		}
		j := i + 1
		if j >= len(s) {
			return nil, fmt.Errorf("trailing bare %% at index %d", i)
		}
		widthOwner, precOwner := 0, 0
		for j < len(s) && strings.ContainsRune("+-# 0", rune(s[j])) {
			j++
		}
		verbIdx, afterIdx, hasVerbIdx, err := parseIndex(s, j)
		if err != nil {
			return nil, err
		}
		if hasVerbIdx {
			j = afterIdx
		}
		if j < len(s) && s[j] == '*' {
			wIdx := nextArg
			if hasVerbIdx {
				wIdx = verbIdx
				hasVerbIdx = false
			}
			if err := recordStar(wIdx, "width"); err != nil {
				return nil, err
			}
			widthOwner = wIdx
			nextArg = wIdx + 1
			j++
		} else {
			_, widPresent, nextJ, overflow := parseFmtNum(s, j)
			if overflow {
				return nil, fmt.Errorf("width exceeds fmt limit at %d", i)
			}
			if hasVerbIdx && widPresent {
				return nil, fmt.Errorf("positional index [%d] cannot precede numeric width at %d", verbIdx, i)
			}
			j = nextJ
		}
		if j < len(s) && s[j] == '.' {
			if hasVerbIdx {
				return nil, fmt.Errorf("positional index [%d] cannot precede precision at %d", verbIdx, i)
			}
			j++
			pIdx, afterPIdx, hasPIdx, err := parseIndex(s, j)
			if err != nil {
				return nil, err
			}
			if hasPIdx {
				j = afterPIdx
			}
			if j < len(s) && s[j] == '*' {
				idx := nextArg
				if hasPIdx {
					idx = pIdx
				}
				if err := recordStar(idx, "precision"); err != nil {
					return nil, err
				}
				precOwner = idx
				nextArg = idx + 1
				j++
			} else {
				_, _, nextJ, overflow := parseFmtNum(s, j)
				if overflow {
					return nil, fmt.Errorf("precision exceeds fmt limit at %d", i)
				}
				j = nextJ
				if hasPIdx {
					verbIdx = pIdx
					hasVerbIdx = true
				}
			}
		}
		if !hasVerbIdx {
			idx2, afterIdx2, hasIdx2, err := parseIndex(s, j)
			if err != nil {
				return nil, err
			}
			if hasIdx2 {
				verbIdx = idx2
				hasVerbIdx = true
				j = afterIdx2
			}
		}
		if j >= len(s) {
			return nil, fmt.Errorf("missing conversion verb for %% at index %d", i)
		}
		verb := s[j]
		if verb == '%' {
			if hasVerbIdx {
				nextArg = verbIdx
			}
			literalPercents++
			i = j
			continue
		}
		if !strings.ContainsRune("vTtbcdoOqxXUbeEfFgGspw", rune(verb)) {
			return nil, fmt.Errorf("unsupported conversion verb %%%c at index %d", verb, i)
		}
		idx := nextArg
		if hasVerbIdx {
			idx = verbIdx
		}
		if err := recordVerb(idx, string(verb), widthOwner, precOwner); err != nil {
			return nil, err
		}
		nextArg = idx + 1
		i = j
	}
	allIndices := make(map[int]struct{}, len(verbSets)+len(starWidth)+len(starPrec))
	for idx := range verbSets {
		allIndices[idx] = struct{}{}
	}
	for idx := range starWidth {
		allIndices[idx] = struct{}{}
	}
	for idx := range starPrec {
		allIndices[idx] = struct{}{}
	}
	if len(allIndices) == 0 && literalPercents == 0 {
		return nil, nil
	}
	indices := make([]int, 0, len(allIndices))
	for idx := range allIndices {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	renderOwners := func(owners map[int]bool) string {
		nums := make([]int, 0, len(owners))
		for owner := range owners {
			nums = append(nums, owner)
		}
		sort.Ints(nums)
		parts := make([]string, len(nums))
		for i, n := range nums {
			parts[i] = strconv.Itoa(n)
		}
		return strings.Join(parts, ",")
	}
	out := make([]string, 0, len(indices))
	for _, idx := range indices {
		vs := verbSets[idx]
		hasV := len(vs) > 0
		if hasV {
			sort.Strings(vs)
		}
		var roles []string
		if starWidth[idx] {
			roles = append(roles, "*width")
		}
		if starPrec[idx] {
			roles = append(roles, "*prec")
		}
		if hasV {
			verbToken := strings.Join(vs, "+")
			if len(verbStarWidth[idx]) > 0 {
				verbToken += "@w" + renderOwners(verbStarWidth[idx])
			}
			if len(verbStarPrec[idx]) > 0 {
				verbToken += "@p" + renderOwners(verbStarPrec[idx])
			}
			roles = append(roles, verbToken)
		}
		out = append(out, fmt.Sprintf("%d:%s", idx, strings.Join(roles, "+")))
	}
	for n := 0; n < literalPercents; n++ {
		out = append(out, "%%")
	}
	return out, nil
}

func diffKeys(a, b map[string]string) (missing, extra []string) {
	for k := range a {
		if _, ok := b[k]; !ok {
			missing = append(missing, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return missing, extra
}

func TestPlayerErrorAndRecoveryTranslationsAllLocales(t *testing.T) {
	playerKeys := []string{
		"直播流已中断 (EOF)",
		"直播流持续卡顿，自动重连失败",
		"直播流卡顿，正在自动重连...",
		"直播流已结束，正在重新连接...",
		"原生引擎异常，自动切换至增强引擎重试...",
		"音画同步超时，已强制起播",
	}
	recoveryKeys := []string{"检测到本地数据库损坏，已隔离备份至 %s 并重建数据库", "成功: %d  失败: 0  共: 0"}
	nine := []Lang{LangJa, LangDe, LangEs, LangPt, LangRu, LangAr, LangTh, LangTr, LangVi}

	check := func(t *testing.T, lang Lang, key string) {
		t.Helper()
		got := TForLang(lang, key)
		if strings.TrimSpace(got) == "" {
			t.Errorf("%s: empty translation for %q", lang, key)
			return
		}
		if lang != LangZhHans && got == key {
			t.Errorf("%s: raw zh-Hans leaked for %q", lang, key)
		}
		if slices.Contains(nine, lang) {
			if en, ok := dictEn[key]; ok && got == en {
				t.Errorf("%s: fell back to English for %q", lang, key)
			}
		}
	}

	for _, opt := range SupportedLanguages() {
		for _, key := range playerKeys {
			check(t, opt.Code, key)
		}
		for _, key := range recoveryKeys {
			check(t, opt.Code, key)
		}
	}

	const recoveryNotice = "检测到本地数据库损坏，已隔离备份至 %s 并重建数据库"
	for _, opt := range SupportedLanguages() {
		tmpl := TForLang(opt.Code, recoveryNotice)
		if got := strings.Count(tmpl, "%s"); got != 1 {
			t.Errorf("%s: recovery template %q has %d %%s verbs, want 1", opt.Code, tmpl, got)
			continue
		}
		line := fmt.Sprintf(tmpl, "binggantv-corrupt.db")
		if !strings.Contains(line, "binggantv-corrupt.db") || strings.Contains(line, "%!") {
			t.Errorf("%s: formatted recovery notice %q is missing the file name or has a format error", opt.Code, line)
		}
	}

	for _, opt := range SupportedLanguages() {
		tmpl := TForLang(opt.Code, "成功: %d  失败: 0  共: 0")
		if got := strings.Count(tmpl, " 0"); got != 2 {
			t.Errorf("%s: summary template %q has %d literal-zero tokens, want 2", opt.Code, tmpl, got)
			continue
		}
		if got := strings.Count(tmpl, "%d"); got != 1 {
			t.Errorf("%s: summary template %q has %d format verbs, want 1", opt.Code, tmpl, got)
			continue
		}
		line := fmt.Sprintf(strings.Replace(tmpl, " 0", " %d", 2), 5, 2, 9)
		for _, want := range []string{"5", "2", "9"} {
			if !strings.Contains(line, want) {
				t.Errorf("%s: formatted summary %q is missing %s", opt.Code, line, want)
			}
		}
		if strings.Contains(line, "%!") {
			t.Errorf("%s: formatted summary %q has a format error", opt.Code, line)
		}
	}
}

func TestAllNonZhHansLocalesFullKeyParity(t *testing.T) {
	nonZhHans := []Lang{
		LangEn, LangZhHant, LangZhHK, LangJa, LangDe, LangEs,
		LangPt, LangRu, LangAr, LangTh, LangTr, LangVi,
	}
	if len(dictEn) == 0 {
		t.Fatal("dictEn is empty")
	}

	for _, lang := range nonZhHans {
		t.Run(string(lang), func(t *testing.T) {
			dict := dictionaryForTest(lang)
			if len(dict) == 0 {
				t.Fatalf("dictionary for %s is empty", lang)
			}
			missing, extra := diffKeys(dictEn, dict)
			if len(missing) > 0 {
				limit := min(len(missing), 20)
				t.Errorf("%s is missing %d keys from dictEn (first %d: %q)", lang, len(missing), limit, missing[:limit])
			}
			if len(extra) > 0 {
				limit := min(len(extra), 20)
				t.Errorf("%s has %d extra keys absent from dictEn (first %d: %q)", lang, len(extra), limit, extra[:limit])
			}
			for key := range dictEn {
				val, ok := dictLookup(lang, key)
				if !ok || strings.TrimSpace(val) == "" {
					t.Errorf("%s: missing or empty translation for %q", lang, key)
					continue
				}
				kv, kerr := parseFormatArgSpec(key)
				vv, verr := parseFormatArgSpec(val)
				if kerr != nil {
					t.Errorf("%s: key %q has malformed format spec: %v", lang, key, kerr)
				} else if verr != nil {
					t.Errorf("%s: translation %q for key %q has malformed format spec: %v", lang, val, key, verr)
				} else if !slices.Equal(kv, vv) {
					t.Errorf("%s: key %q has format spec %v, translation %q has %v", lang, key, kv, val, vv)
				}
			}
		})
	}
}

func TestWave5AuditKeysAllLocales(t *testing.T) {
	wave5Keys := []string{
		"媒体地址不可用",
		"正在同步音画",
		"已同步",
		"未微调",
		"音频提前 %dms",
		"音频延后 %dms",
		"增强投屏启动失败，已尝试使用原频道地址。",
		"当前频道不是 http/https 地址，多数电视无法直接打开，可能投屏后没有画面。如无法播放请开启「增强投屏」",
		"增强投屏启动失败，已尝试使用原频道地址。当前频道不是 http/https 地址，多数电视无法直接打开，可能投屏后没有画面。如无法播放请开启「增强投屏」",
		"增强投屏中继启动失败，当前频道已配置代理或凭据，禁止回退直连",
		"增强投屏中继未提供电视可访问的局域网地址",
		"设备暂不支持查询当前曲目，已达到预加载保留上限",
		"该设备正在被另一个投屏占用",
		"该设备正在被另一个投屏占用，请先结束当前投屏。",
		"当前没有正在进行的投屏",
		"频道播放地址无效",
		"投屏失败。可能的原因：\n1. 当前频道需要特定的 header 才可以播放；\n2. 投屏设备所使用的播放器不支持解码该频道；\n3. 当前频道只能在特定的网络环境下播放，如 IPv6。\n请检查频道与投屏设备的网络连接，或尝试开启「增强投屏」。",
		"停止投屏失败。请检查设备网络连接，或在投屏设备上停止播放。",
		"投屏设备控制地址无效",
		"投屏设备未提供音量控制",
		"投屏设备不支持设置下一集",
		"请输入有效的 http:// 或 https:// 地址",
		"网页书签数量已达上限（100 个）",
		"不支持本地文件地址",
		"不支持 %s: 网页地址",
		"不支持直接打开 %s: 协议的地址",
		"网页地址无效：格式错误",
		"仅支持 http/https 网页地址：%q",
		"网页地址缺少主机名",
		"网页地址端口无效",
		"网页地址不能为空",
		"网页地址不能包含反斜杠",
		"不支持 javascript: 网页地址",
		"不支持 data: 网页地址",
		"不支持 file: 本地文件地址",
		"请输入分类名称",
		"分类已存在",
		"错误",
	}

	nine := []Lang{LangJa, LangDe, LangEs, LangPt, LangRu, LangAr, LangTh, LangTr, LangVi}
	for _, opt := range SupportedLanguages() {
		t.Run(string(opt.Code), func(t *testing.T) {
			for _, key := range wave5Keys {
				val, ok := dictLookup(opt.Code, key)
				if !ok || strings.TrimSpace(val) == "" {
					t.Errorf("%s: missing or empty translation for %q", opt.Code, key)
					continue
				}
				if got := TForLang(opt.Code, key); got != val {
					t.Errorf("TForLang(%s, %q) = %q, want %q", opt.Code, key, got, val)
				}
				kv, kerr := parseFormatArgSpec(key)
				vv, verr := parseFormatArgSpec(val)
				if kerr != nil || verr != nil || !slices.Equal(kv, vv) {
					t.Errorf("%s: key %q format spec %v (%v) != translation %q spec %v (%v)", opt.Code, key, kv, kerr, val, vv, verr)
				}
				if slices.Contains(nine, opt.Code) {
					if en, ok := dictEn[key]; ok && val == en && key != "错误" {
						t.Errorf("%s: key %q appears untranslated (equals English %q)", opt.Code, key, en)
					}
				}
			}
		})
	}
}

func TestFormatArgSpecValidation(t *testing.T) {
	plain, err := parseFormatArgSpec("音频提前 %dms")
	if err != nil {
		t.Fatalf("plain %%d failed: %v", err)
	}
	starred, err := parseFormatArgSpec("Audio early %*dms")
	if err != nil {
		t.Fatalf("starred %%*d failed: %v", err)
	}
	if slices.Equal(plain, starred) {
		t.Fatalf("expected %%d (%v) and %%*d (%v) specs to differ", plain, starred)
	}
	a, err := parseFormatArgSpec("%s (%d)")
	if err != nil {
		t.Fatal(err)
	}
	b, err := parseFormatArgSpec("(%[2]d) %[1]s")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a, b) {
		t.Fatalf("reordered positional spec mismatch: %v vs %v", a, b)
	}
	if spec, err := parseFormatArgSpec("100%% ok"); err != nil || !slices.Equal(spec, []string{"%%"}) {
		t.Fatalf("escaped percent = (%v, %v), want ([%%], nil)", spec, err)
	}
	withPercent, errPercent := parseFormatArgSpec("%d%%")
	withoutPercent, errPlain := parseFormatArgSpec("%d")
	if errPercent != nil || errPlain != nil {
		t.Fatalf("parse %%d%%%%/%%d failed: %v / %v", errPercent, errPlain)
	}
	if slices.Equal(withPercent, withoutPercent) {
		t.Fatalf("expected escaped-percent formats to differ: %v vs %v", withPercent, withoutPercent)
	}
	if _, err := parseFormatArgSpec("100%"); err == nil {
		t.Fatal("expected error for bare trailing %%")
	}
	if _, err := parseFormatArgSpec("%[0]s"); err == nil {
		t.Fatal("expected error for invalid positional index [0]")
	}
	for _, invalid := range []string{"%[1]2d", "%[1].2d", "%[+1]d", "%[-1]d", "%[]d", "%100000000d", "%.100000000s", "%[9223372036854775807]d"} {
		if spec, err := parseFormatArgSpec(invalid); err == nil {
			t.Fatalf("parseFormatArgSpec(%q) = %v, want error", invalid, spec)
		}
	}
	for _, valid := range []struct {
		format string
		want   []string
	}{
		{"%[1]*d", []string{"1:*width", "2:d@w1"}},
		{"%[1]*[2]d", []string{"1:*width", "2:d@w1"}},
		{"%[1]*[1]d", []string{"1:*width+d"}},
		{"%[1]*[1]T", []string{"1:*width+T"}},
		{"%[1]*[1]s", []string{"1:*width+s"}},
		{"%[1]p %[1]w", []string{"1:p+w"}},
		{"%5% %d", []string{"1:d", "%%"}},
		{"%2.[1]*d", []string{"1:*prec", "2:d@p1"}},
		{"%.[1]s", []string{"1:s"}},
		{"%.[1]2s", []string{"1:s"}},
		{"%.1000001s", []string{"1:s"}},
	} {
		got, err := parseFormatArgSpec(valid.format)
		if err != nil {
			t.Fatalf("parseFormatArgSpec(%q) unexpected error: %v", valid.format, err)
		}
		if !slices.Equal(got, valid.want) {
			t.Fatalf("parseFormatArgSpec(%q) = %v, want %v", valid.format, got, valid.want)
		}
	}
}

func TestArabicTechnicalTokensIsolated(t *testing.T) {
	checks := []struct {
		key  string
		want string
	}{
		{
			"增强投屏启动失败，已尝试使用原频道地址。当前频道不是 http/https 地址，多数电视无法直接打开，可能投屏后没有画面。如无法播放请开启「增强投屏」",
			"⁦http/https⁩",
		},
		{
			"当前频道不是 http/https 地址，多数电视无法直接打开，可能投屏后没有画面。如无法播放请开启「增强投屏」",
			"⁦http/https⁩",
		},
		{"渠道绑定的代理 %q 不存在或已被删除", "⁦%q⁩"},
		{"配置绑定的代理 %q 不存在或已被删除", "⁦%q⁩"},
		{"频道绑定的代理 %q 不存在或已被删除", "⁦%q⁩"},
	}
	for _, tc := range checks {
		got := TForLang(LangAr, tc.key)
		if !strings.Contains(got, tc.want) {
			t.Errorf("Arabic translation for %q = %q, missing bidi isolate %q", tc.key, got, tc.want)
		}
	}
	formatted := fmt.Sprintf(TForLang(LangAr, "渠道绑定的代理 %q 不存在或已被删除"), "office")
	if !strings.Contains(formatted, "⁦\"office\"⁩") {
		t.Errorf("formatted Arabic proxy notice = %q, want the quoted name inside LRI/PDI", formatted)
	}
}

func TestSubtitlePreviewSamplesLocalized(t *testing.T) {
	const sourceSample = "今晚直播突发新闻"
	const originalSample = "Breaking news live tonight"

	nonZhHans := []Lang{
		LangEn, LangZhHant, LangJa, LangDe, LangEs,
		LangPt, LangRu, LangAr, LangTh, LangTr, LangVi,
	}
	for _, lang := range nonZhHans {
		translated := TForLang(lang, sourceSample)
		if strings.TrimSpace(translated) == "" || translated == sourceSample {
			t.Errorf("%s source sample = %q, want a localized translation", lang, translated)
		}
		original := TForLang(lang, originalSample)
		if strings.TrimSpace(original) == "" {
			t.Errorf("%s English sample has no translation", lang)
		}
		if lang != LangEn && original == originalSample {
			t.Errorf("%s English sample = %q, want a localized translation", lang, original)
		}
	}

	englishMain := TForLang(LangEn, sourceSample)
	englishOriginal := TForLang(LangEn, originalSample)
	if englishOriginal != originalSample {
		t.Errorf("English original sample = %q, want %q", englishOriginal, originalSample)
	}
	if englishMain == englishOriginal {
		t.Errorf("English preview lines are identical (%q); want a distinct original", englishMain)
	}
	if strings.ContainsFunc(englishMain, func(r rune) bool { return r >= 0x4E00 && r <= 0x9FFF }) {
		t.Errorf("English translation sample = %q, still contains CJK text", englishMain)
	}
	if got := TForLang(LangAr, sourceSample); !strings.Contains(got, "أخبار") {
		t.Errorf("Arabic source sample = %q, want an Arabic translation", got)
	}
	if got := TForLang(LangZhHans, sourceSample); got != sourceSample {
		t.Errorf("zh-Hans source sample = %q, want the source line", got)
	}
}

func TestPlayerUXBatchATranslationsAllLocales(t *testing.T) {
	keys := []string{
		"此播放器不支持内嵌字幕偏移",
		"有 %d 条线路未能加入测速队列",
		"字幕偏移",
		"字幕偏移 (%s)",
		"字幕偏移 %s",
		"字幕偏移已重置",
		"重置 (0s)",
		"定时关闭",
		"定时",
		"关闭定时",
		"15 分钟",
		"30 分钟",
		"60 分钟",
		"90 分钟",
		"当前节目结束后",
		"定时关闭 %s",
		"已取消定时关闭",
		"定时关闭已生效，已停止播放",
		"全部测速",
		"共 %d 条线路",
		"超时",
	}
	for _, opt := range SupportedLanguages() {
		for _, k := range keys {
			got := T(string(opt.Code), k)
			if strings.TrimSpace(got) == "" {
				t.Errorf("lang %s: key %q translated to empty string", opt.Code, k)
			}
			if opt.Code != LangZhHans && opt.Code != LangZhHant && opt.Code != LangZhHK && got == k {
				t.Errorf("lang %s: key %q fell back untranslated", opt.Code, k)
			}
		}
	}
	for _, k := range []string{"字幕偏移 (%s)", "字幕偏移 %s", "重置 (0s)", "共 %d 条线路", "有 %d 条线路未能加入测速队列"} {
		got := T(string(LangAr), k)
		if !strings.ContainsRune(got, bidiLRI) || !strings.ContainsRune(got, bidiPDI) {
			t.Errorf("lang ar: key %q = %q missing LTR bidi isolate controls", k, got)
		}
	}
}

func TestIsolateDisplayLTR(t *testing.T) {
	for _, value := range []string{"+0.5s", "-0.1s", "1:05:09"} {
		if got, want := IsolateDisplayLTR(LangAr, value), "\u2066"+value+"\u2069"; got != want {
			t.Errorf("Arabic %q = %q, want %q", value, got, want)
		}
		if got := IsolateDisplayLTR(LangEn, value); got != value {
			t.Errorf("English %q = %q", value, got)
		}
	}
	if got := IsolateDisplayLTR(LangAr, ""); got != "" {
		t.Errorf("empty value = %q", got)
	}
}

func TestChannelSortSearchEPGTranslationsAndArabicBidi(t *testing.T) {
	keys := []string{
		"排序与筛选",
		"默认排序",
		"按名称排序",
		"延迟优先",
		"按分组排序",
		"仅看可用",
		"仅看 IPv6",
		"仅看支持回看",
		"仅看高清/4K",
		"重置筛选与排序",
		"暂无符合筛选条件的频道",
		"部分频道可能尚未完成测速或预览探测",
		"清除筛选",
		"全部配置",
		"在当前配置中搜索频道",
		"搜索范围",
		"切换搜索范围",
		"最近搜索",
		"清空历史",
		"移除此记录",
		"EPG 时区偏移 (tvg-shift)",
		"EPG 时区偏移必须为 -168 至 +168 之间的数字（小时）",
		"搜索节目",
		"搜索节目...",
		"找到 %d / %d 档节目",
		"未找到包含「%s」的节目",
		"清除搜索",
	}
	for _, opt := range SupportedLanguages() {
		for _, key := range keys {
			got := TForLang(opt.Code, key)
			if got == "" {
				t.Errorf("empty translation for lang=%s key=%q", opt.Code, key)
			}
			if opt.Code == LangZhHant || opt.Code == LangZhHK {
				if _, ok := dictZhHant[key]; !ok {
					t.Errorf("missing dictZhHant entry for key=%q", key)
				}
				continue
			}
			if opt.Code != LangZhHans && got == key {
				t.Errorf("untranslated fallback for lang=%s key=%q", opt.Code, key)
			}
		}
	}
	for _, bidiKey := range []string{
		"找到 %d / %d 档节目",
		"未找到包含「%s」的节目",
		"EPG 时区偏移 (tvg-shift)",
		"EPG 时区偏移必须为 -168 至 +168 之间的数字（小时）",
		"仅看 IPv6",
		"仅看高清/4K",
	} {
		got := TForLang(LangAr, bidiKey)
		if !strings.ContainsRune(got, bidiLRI) || !strings.ContainsRune(got, bidiPDI) {
			t.Errorf("Arabic translation for %q missing LRI/PDI bidi isolation: %q", bidiKey, got)
		}
	}
}

func TestChannelOrgTranslationsAllLocales(t *testing.T) {
	keys := []string{
		"置顶",
		"置顶分类",
		"保存分类排序失败：",
		"移除此条",
		"移除最近播放失败：",
		"已移除最近播放记录",
		"全部分组",
		"未分组",
		"收藏分组筛选",
		"切换收藏分组",
		"搜索分组",
		"无匹配分组",
		"分组：",
		"修改分组...",
		"修改收藏分组",
		"输入分组名称（留空为未分组）",
		"已有分组",
		"更新收藏分组失败：",
		"已更新收藏分组",
		"分组名称过长（最大 %d 字节）",
	}
	for _, opt := range SupportedLanguages() {
		if opt.Code == LangZhHans {
			continue
		}
		for _, k := range keys {
			got := TForLang(opt.Code, k)
			if strings.TrimSpace(got) == "" {
				t.Errorf("lang %s key %q translated to empty string", opt.Code, k)
			}
			if opt.Code != LangZhHant && opt.Code != LangZhHK && got == k {
				t.Errorf("lang %s key %q fell back to zh-Hans source", opt.Code, k)
			}
		}
	}
}

func TestScreenshotArabicTechnicalLabelsAreIsolated(t *testing.T) {
	for _, tc := range []struct{ key, token string }{
		{"画面截图 (S)", "(S)"},
		{"未找到 FFmpeg，无法回退截图", "FFmpeg"},
		{"截图文件不是有效的 PNG 图片", "PNG"},
	} {
		got, ok := dictLookup(LangAr, tc.key)
		if !ok || !strings.Contains(got, "\u2066"+tc.token+"\u2069") {
			t.Errorf("Arabic text for %q does not isolate %q: %q", tc.key, tc.token, got)
		}
	}
}

func TestIntegrationCopyAndArabicIsolateBoundaries(t *testing.T) {
	for key, want := range map[string]string{
		"搜索节目":           "Search Programs",
		"搜索节目...":        "Search programs...",
		"找到 %d / %d 档节目": "Found %d / %d programs",
		"未找到包含「%s」的节目":   "No programs matching \"%s\"",
		"当前节目结束后":        "When current program ends",
	} {
		if got := TForLang(LangEn, key); got != want {
			t.Errorf("English %q = %q, want %q", key, got, want)
		}
	}
	for key, tokens := range map[string][]string{
		"WebDAV 云同步":           {"WebDAV"},
		"服务器返回 HTTP %d":        {"HTTP %d"},
		"EPG 时区偏移 (tvg-shift)": {"EPG", "tvg-shift"},
		"分组名称过长（最大 %d 字节）":     {"%d"},
		"共 %d 部":               {"%d"},
		"第 %d 季":               {"%d"},
		"第 %d 集":               {"%d"},
	} {
		got := TForLang(LangAr, key)
		for _, token := range tokens {
			if !strings.Contains(got, "\u2066"+token+"\u2069") {
				t.Errorf("Arabic %q = %q, missing isolated %q", key, got, token)
			}
		}
	}
	for _, key := range []string{"当前配置暂无点播内容", "当前配置暂无剧集内容"} {
		if got := TForLang(LangAr, key); !strings.HasSuffix(got, "هذا التكوين") {
			t.Errorf("Arabic empty state = %q", got)
		}
	}
	template := TForLang(LangAr, "定时关闭 %s")
	for _, payload := range []string{TForLang(LangAr, "15 分钟"), "\u206615:00\u2069"} {
		if got := fmt.Sprintf(template, payload); got != "مؤقّت النوم: \u2068"+payload+"\u2069" {
			t.Errorf("Arabic OSD = %q", got)
		}
	}
	for _, opt := range SupportedLanguages() {
		if opt.Code == LangZhHans {
			continue
		}
		for _, key := range []string{
			"代理配置无效", "播放列表为空", "认证失败，请检查账号、密码或 MAC 地址",
			"账号已过期", "账号已被禁用", "直播源设置无效", "无法加载内容",
			"收藏已被其他操作修改或恢复，请重新打开编辑", "历史记录 ID 不能为空",
			"翻译服务地址过长（最大 %d 字节）",
			"翻译服务地址不能包含用户名或口令",
			"代理地址过长（最大 %d 字节）",
			"代理地址包含控制字符",
			"代理地址不能包含空白字符",
			"代理地址使用了不支持的 URL 协议",
			"代理地址使用了不支持的代理协议",
			"代理地址只能包含主机与端口",
			"代理地址不能包含用户名或口令",
			"代理端口无效",
			"代理主机无效",
			"已启用自定义代理，但代理地址为空（请填写 host:port）",
			"当前已选择 %s 代理，地址协议与所选类型冲突：%s",
			"SOCKS5 代理地址必须包含端口号（格式 host:port）",
		} {
			got := TForLang(opt.Code, key)
			if strings.TrimSpace(got) == "" || (got == key && opt.Code != LangZhHant && opt.Code != LangZhHK) {
				t.Errorf("no %s translation for %q", opt.Code, key)
			}
		}
	}
	for key, tokens := range map[string][]string{
		"翻译服务地址过长（最大 %d 字节）":               {"%d"},
		"代理地址过长（最大 %d 字节）":                 {"%d"},
		"代理地址使用了不支持的 URL 协议":               {"URL"},
		"已启用自定义代理，但代理地址为空（请填写 host:port）":  {"host:port"},
		"当前已选择 %s 代理，地址协议与所选类型冲突：%s":       {"%s"},
		"SOCKS5 代理地址必须包含端口号（格式 host:port）": {"SOCKS5", "host:port"},
	} {
		got := TForLang(LangAr, key)
		for _, token := range tokens {
			if !strings.Contains(got, "\u2066"+token+"\u2069") {
				t.Errorf("Arabic %q = %q, missing isolated %q", key, got, token)
			}
		}
	}
}

var benchResultSink string

func BenchmarkI18nT_RuntimeLocale(b *testing.B) {
	SetRuntimeSystemLocale("ja-JP")
	b.Cleanup(func() { SetRuntimeSystemLocale("") })
	keys := []string{"播放", "设置", "频道列表", "增强投屏（中继转封装）", "将展开 %d 个候选地址（上限 %d）", "网络"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchResultSink = T(FollowSystem, keys[i%len(keys)])
	}
}

func BenchmarkI18nTForLang(b *testing.B) {
	langs := []Lang{LangEn, LangZhHant, LangZhHK, LangJa, LangAr, LangZhHans}
	keys := []string{"播放", "设置", "频道列表", "增强投屏（中继转封装）", "将展开 %d 个候选地址（上限 %d）", "网络"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchResultSink = TForLang(langs[i%len(langs)], keys[i%len(keys)])
	}
}

func BenchmarkI18nInit(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		initCatalog()
	}
}
