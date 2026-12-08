package i18n

import (
	"encoding/binary"
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"hash/fnv"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
			for _, key := range coreKeys {
				val, ok := dictLookup(opt.Code, key)
				if !ok || strings.TrimSpace(val) == "" {
					t.Errorf("missing core translation for %q", key)
					continue
				}
				if got := TForLang(opt.Code, key); got != val {
					t.Errorf("TForLang(%s, %q) = %q, want %q", opt.Code, key, got, val)
				}
			}
			// A language dictionary must not contain keys unknown to English.
			for key := range dictionaryForTest(opt.Code) {
				if _, ok := dictEn[key]; !ok {
					t.Errorf("key %q is absent from dictEn", key)
				}
			}
		})
	}
}

func TestTranslationIdentityForZhHans(t *testing.T) {
	for _, key := range coreKeys {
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

// TestAllCodebaseTranslationLiteralsCovered scans the repository for tr("..."),
// trHint("..."), i18n.T / i18n.Tf / i18n.TForLang, and method-receiver translator
// calls (a.trPlayer, a.locText, a.tr), requiring full en + zh-Hant coverage.
func TestAllCodebaseTranslationLiteralsCovered(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		t.Fatalf("expected go.mod at repo root %q: %v", repoRoot, err)
	}

	fset := token.NewFileSet()
	found := make(map[string][]string) // key -> []"relpath:line"
	totalCallSites := 0

	dirFiles := make(map[string][]parsedGoFile)
	var dirs []string

	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}

		file, parseErr := parser.ParseFile(fset, path, nil, parser.AllErrors|parser.ParseComments)
		if parseErr != nil {
			// Other packages are edited in parallel; a transient syntax error
			// must not hide translation coverage. Scan whatever AST we got,
			// and let `go build ./...` be the syntax gate.
			if file == nil {
				t.Logf("i18n scan: skipping unparsable file %s: %v", path, parseErr)
				return nil
			}
			t.Logf("i18n scan: %s parsed with errors: %v", path, parseErr)
		}
		dir := filepath.Dir(path)
		if _, exists := dirFiles[dir]; !exists {
			dirs = append(dirs, dir)
		}
		idents := collectFileIdents(file)
		if alias := fileI18nAlias(file); alias != "" {
			idents[alias] = struct{}{}
		}
		relPath, _ := filepath.Rel(repoRoot, path)
		dirFiles[dir] = append(dirFiles[dir], parsedGoFile{
			path:       path,
			relPath:    filepath.ToSlash(relPath),
			dir:        dir,
			file:       file,
			constraint: parseFileBuildConstraint(file, d.Name()),
			idents:     idents,
		})
		return nil
	})
	if err != nil {
		t.Fatalf("scan codebase for translation calls: %v", err)
	}

	sort.Strings(dirs)
	// Directory scans are independent once parsing is done, so fan them out
	// across the available cores; the race detector still runs over every
	// scan, and merging below stays deterministic by directory order.
	type dirScanResult struct {
		found map[string][]string
		calls int
		errs  []string
	}
	results := make([]dirScanResult, len(dirs))
	workers := runtime.GOMAXPROCS(0)
	if workers > len(dirs) {
		workers = len(dirs)
	}
	if workers < 1 {
		workers = 1
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, dir := range dirs {
		wg.Add(1)
		go func(i int, dir string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			f, calls, errs := scanTranslationKeysInPackageFiles(fset, dirFiles[dir])
			results[i] = dirScanResult{found: f, calls: calls, errs: errs}
		}(i, dir)
	}
	wg.Wait()
	for _, res := range results {
		for _, se := range res.errs {
			t.Error(se)
		}
		for k, locs := range res.found {
			for _, loc := range locs {
				if !slices.Contains(found[k], loc) {
					found[k] = append(found[k], loc)
				}
			}
		}
		totalCallSites += res.calls
	}

	if totalCallSites == 0 || len(found) == 0 {
		t.Fatalf("expected to discover translation literals across codebase, got %d call sites / %d unique keys", totalCallSites, len(found))
	}

	keys := make([]string, 0, len(found))
	for k := range found {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	dicts := []struct {
		lang Lang
		dict map[string]string
	}{
		{LangEn, dictEn},
		{LangZhHant, dictZhHant},
	}

	for _, key := range keys {
		locs := strings.Join(found[key], ", ")
		if strings.TrimSpace(key) == "" {
			t.Errorf("empty translation literal at %s", locs)
			continue
		}
		if got := T(string(LangZhHans), key); strings.TrimSpace(got) == "" {
			t.Errorf("key %q (%s) returned empty %s translation", key, locs, LangZhHans)
		}
		for _, entry := range dicts {
			val, ok := entry.dict[key]
			if !ok {
				t.Errorf("key %q (%s) missing from %s dictionary", key, locs, entry.lang)
				continue
			}
			if strings.TrimSpace(val) == "" {
				t.Errorf("key %q (%s) has empty %s translation", key, locs, entry.lang)
				continue
			}
			if got := T(string(entry.lang), key); got != val {
				t.Errorf("T(%s, %q) = %q, want %q (%s)", entry.lang, key, got, val, locs)
			}
		}
	}
}

type parsedGoFile struct {
	path       string
	relPath    string
	dir        string
	file       *ast.File
	constraint constraint.Expr
	// idents is every identifier appearing in the file plus the i18n import
	// alias: a superset of the package-level names the scan can look up. It
	// keys the per-file analysis cache across build-tag subsets.
	idents map[string]struct{}
}

// identifierSet returns the file's identifier names, computing them for
// fixtures built without the parse-phase precomputation.
func (pf parsedGoFile) identifierSet(alias string) map[string]struct{} {
	if pf.idents != nil {
		return pf.idents
	}
	idents := collectFileIdents(pf.file)
	if alias != "" {
		idents[alias] = struct{}{}
	}
	return idents
}

func collectFileIdents(file *ast.File) map[string]struct{} {
	idents := make(map[string]struct{})
	ast.Inspect(file, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			idents[id.Name] = struct{}{}
		}
		return true
	})
	return idents
}

var knownGOOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"js": true, "linux": true, "nacl": true, "netbsd": true,
	"openbsd": true, "plan9": true, "solaris": true, "wasip1": true,
	"windows": true, "zos": true,
}

var unixGOOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"linux": true, "netbsd": true, "openbsd": true, "solaris": true,
}

var knownGOARCH = map[string]bool{
	"386": true, "amd64": true, "amd64p32": true, "arm": true,
	"armbe": true, "arm64": true, "arm64be": true, "loong64": true,
	"mips": true, "mipsle": true, "mips64": true, "mips64le": true,
	"mips64p32": true, "mips64p32le": true, "ppc": true, "ppc64": true,
	"ppc64le": true, "riscv": true, "riscv64": true, "s390": true,
	"s390x": true, "sparc": true, "sparc64": true, "wasm": true,
}

func combineConstraintAnd(a, b constraint.Expr) constraint.Expr {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return &constraint.AndExpr{X: a, Y: b}
}

func parseFilenameBuildConstraint(filename string) constraint.Expr {
	base := filepath.Base(filename)
	base = strings.TrimSuffix(base, ".go")
	base = strings.TrimSuffix(base, "_test")
	parts := strings.Split(base, "_")
	if len(parts) < 2 {
		return nil
	}
	last := parts[len(parts)-1]
	if len(parts) >= 3 {
		prev := parts[len(parts)-2]
		if knownGOOS[prev] && knownGOARCH[last] {
			return &constraint.AndExpr{
				X: &constraint.TagExpr{Tag: prev},
				Y: &constraint.TagExpr{Tag: last},
			}
		}
	}
	if knownGOOS[last] || knownGOARCH[last] {
		return &constraint.TagExpr{Tag: last}
	}
	return nil
}

func parseFileBuildConstraint(file *ast.File, filename string) constraint.Expr {
	var goBuildExpr constraint.Expr
	var plusBuildExpr constraint.Expr
	if file != nil {
		for _, cg := range file.Comments {
			if cg.End() >= file.Package {
				continue
			}
			for _, c := range cg.List {
				text := strings.TrimSpace(c.Text)
				if constraint.IsGoBuild(text) {
					if expr, err := constraint.Parse(text); err == nil {
						goBuildExpr = expr
					}
				} else if constraint.IsPlusBuild(text) {
					if expr, err := constraint.Parse(text); err == nil {
						plusBuildExpr = combineConstraintAnd(plusBuildExpr, expr)
					}
				}
			}
		}
	}
	commentExpr := goBuildExpr
	if commentExpr == nil {
		commentExpr = plusBuildExpr
	}
	return combineConstraintAnd(commentExpr, parseFilenameBuildConstraint(filename))
}

func collectConstraintTags(expr constraint.Expr, goosSet, goarchSet, customSet map[string]bool, sawUnix *bool) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *constraint.TagExpr:
		switch {
		case e.Tag == "unix":
			*sawUnix = true
		case knownGOOS[e.Tag]:
			goosSet[e.Tag] = true
		case knownGOARCH[e.Tag]:
			goarchSet[e.Tag] = true
		default:
			customSet[e.Tag] = true
		}
	case *constraint.NotExpr:
		collectConstraintTags(e.X, goosSet, goarchSet, customSet, sawUnix)
	case *constraint.AndExpr:
		collectConstraintTags(e.X, goosSet, goarchSet, customSet, sawUnix)
		collectConstraintTags(e.Y, goosSet, goarchSet, customSet, sawUnix)
	case *constraint.OrExpr:
		collectConstraintTags(e.X, goosSet, goarchSet, customSet, sawUnix)
		collectConstraintTags(e.Y, goosSet, goarchSet, customSet, sawUnix)
	}
}

// goosSatisfiesTag mirrors Go's OS tag implications: android also satisfies
// linux, ios also satisfies darwin, and illumos also satisfies solaris.
func goosSatisfiesTag(goos, tag string) bool {
	if goos == tag {
		return true
	}
	switch goos {
	case "android":
		return tag == "linux"
	case "ios":
		return tag == "darwin"
	case "illumos":
		return tag == "solaris"
	}
	return false
}

// evalConstraintTri evaluates a build constraint with three-valued logic.
// known=false means the assignment does not yet decide the expression.
func evalConstraintTri(expr constraint.Expr, assign map[string]bool) (value, known bool) {
	switch e := expr.(type) {
	case *constraint.TagExpr:
		if v, ok := assign[e.Tag]; ok {
			return v, true
		}
		return false, false
	case *constraint.NotExpr:
		v, k := evalConstraintTri(e.X, assign)
		if !k {
			return false, false
		}
		return !v, true
	case *constraint.AndExpr:
		lv, lk := evalConstraintTri(e.X, assign)
		if lk && !lv {
			return false, true
		}
		rv, rk := evalConstraintTri(e.Y, assign)
		if rk && !rv {
			return false, true
		}
		if lk && rk {
			return true, true
		}
		return false, false
	case *constraint.OrExpr:
		lv, lk := evalConstraintTri(e.X, assign)
		if lk && lv {
			return true, true
		}
		rv, rk := evalConstraintTri(e.Y, assign)
		if rk && rv {
			return true, true
		}
		if lk && rk {
			return false, true
		}
		return false, false
	}
	return false, false
}

// maxCustomTagSearchNodes bounds the backtracking search used to find tag
// assignments that make several custom-tagged files active together. It is a
// variable so tests can exercise the diagnostic path cheaply.
var maxCustomTagSearchNodes = 20000

// maxCustomTagConstraintSets bounds how many jointly-satisfiable constraint
// subsets the large-tag-set closure walk may visit. Hitting it reports the
// same incomplete-grouping diagnostic instead of silently truncating.
const maxCustomTagConstraintSets = 512

// solveCustomTagAssignment searches for a boolean assignment to the custom
// build tags that satisfies every expression in exprs, given fixed GOOS/GOARCH
// facts. It reports (assignment, satisfiable, exhausted); exhausted means the
// node budget ran out before the search space was decided.
func solveCustomTagAssignment(exprs []constraint.Expr, fixed map[string]bool, tags []string, budget *int) (map[string]bool, bool, bool) {
	assign := make(map[string]bool, len(fixed)+len(tags))
	maps.Copy(assign, fixed)
	var dfs func(i int) (bool, bool)
	dfs = func(i int) (bool, bool) {
		if budget != nil {
			*budget--
			if *budget <= 0 {
				return false, true
			}
		}
		decidedTrue := true
		for _, e := range exprs {
			v, known := evalConstraintTri(e, assign)
			if known && !v {
				return false, false
			}
			if !known {
				decidedTrue = false
			}
		}
		if decidedTrue {
			for j := i; j < len(tags); j++ {
				assign[tags[j]] = false
			}
			out := make(map[string]bool, len(tags))
			for _, t := range tags {
				out[t] = assign[t]
			}
			return true, false
		}
		if i >= len(tags) {
			return false, false
		}
		assign[tags[i]] = false
		if sat, exh := dfs(i + 1); sat || exh {
			return sat, exh
		}
		assign[tags[i]] = true
		if sat, exh := dfs(i + 1); sat || exh {
			return sat, exh
		}
		delete(assign, tags[i])
		return false, false
	}
	sat, exhausted := dfs(0)
	if !sat {
		return nil, false, exhausted
	}
	out := make(map[string]bool, len(tags))
	for _, t := range tags {
		out[t] = assign[t]
	}
	return out, true, exhausted
}

// constraintSignature returns a canonical form for a build constraint. Files
// with equal signatures always evaluate together in every build context, so
// the subset closure walk only needs to visit one of them.
func constraintSignature(expr constraint.Expr) string {
	if expr == nil {
		return ""
	}
	return expr.String()
}

// customTagAssignments returns the custom-tag assignments worth evaluating for
// one GOOS/GOARCH combination. Small tag sets are enumerated exhaustively;
// larger sets walk the closure of jointly-satisfiable file-constraint subsets
// (singletons, pairs, and every extension that remains satisfiable). This
// groups 7+ tag conjunctions that only become visible when three or more files
// are active together, and the subset budget makes the walk finite.
// exhausted reports that a bound prevented a complete answer.
func customTagAssignments(goos, goarch string, files []parsedGoFile, customTags []string) (assignments []map[string]bool, exhausted bool) {
	if len(customTags) == 0 {
		return []map[string]bool{{}}, false
	}
	if len(customTags) <= 10 {
		for m := 0; m < (1 << len(customTags)); m++ {
			a := make(map[string]bool, len(customTags))
			for i, tag := range customTags {
				a[tag] = m&(1<<i) != 0
			}
			assignments = append(assignments, a)
		}
		return assignments, false
	}
	fixed := make(map[string]bool, len(knownGOOS)+len(knownGOARCH)+2)
	for tag := range knownGOOS {
		fixed[tag] = goosSatisfiesTag(goos, tag)
	}
	for tag := range knownGOARCH {
		fixed[tag] = tag == goarch
	}
	fixed["unix"] = unixGOOS[goos]
	fixed["ignore"] = false
	assignments = append(assignments, map[string]bool{})

	// Identical constraints always evaluate together, so one file per distinct
	// constraint is enough for the joint-satisfiability search. Without this
	// grouping, nine files sharing the same eleven-tag conjunction enumerate
	// 2^9 constraint subsets and hit the diagnostic budget even though there is
	// only one distinct constraint to satisfy.
	var walkFiles []int
	seenConstraintSig := make(map[string]bool)
	for i := range files {
		if files[i].constraint == nil {
			continue
		}
		sig := constraintSignature(files[i].constraint)
		if seenConstraintSig[sig] {
			continue
		}
		seenConstraintSig[sig] = true
		walkFiles = append(walkFiles, i)
	}

	type constraintSet struct {
		indices []int
		key     string
	}
	setKey := func(indices []int) string {
		var b strings.Builder
		for _, idx := range indices {
			b.WriteString(strconv.Itoa(idx))
			b.WriteByte(',')
		}
		return b.String()
	}
	// Start from the empty set (all files active) and extend by one tagged
	// file at a time while the combined constraints stay satisfiable. Any
	// combination of constraints that can be co-active is therefore visited,
	// not just single files and pairs.
	seenSets := map[string]bool{"": true}
	queue := []constraintSet{{}}
	for len(queue) > 0 && !exhausted {
		cur := queue[0]
		queue = queue[1:]
		var exprs []constraint.Expr
		for _, idx := range cur.indices {
			if files[idx].constraint != nil {
				exprs = append(exprs, files[idx].constraint)
			}
		}
		var witness map[string]bool
		if len(exprs) > 0 {
			budget := maxCustomTagSearchNodes
			var sat, exh bool
			witness, sat, exh = solveCustomTagAssignment(exprs, fixed, customTags, &budget)
			if exh {
				exhausted = true
				break
			}
			if !sat {
				continue
			}
			assignments = append(assignments, witness)
		}
		for _, i := range walkFiles {
			if slices.Contains(cur.indices, i) {
				continue
			}
			next := make([]int, 0, len(cur.indices)+1)
			next = append(next, cur.indices...)
			next = append(next, i)
			sort.Ints(next)
			key := setKey(next)
			if seenSets[key] {
				continue
			}
			if len(seenSets) >= maxCustomTagConstraintSets {
				exhausted = true
				break
			}
			seenSets[key] = true
			queue = append(queue, constraintSet{indices: next, key: key})
		}
	}
	return assignments, exhausted
}

// buildPlatform is one GOOS/GOARCH build context evaluated by the scanner.
type buildPlatform struct {
	goos   string
	goarch string
}

// supportedPlatformPairs mirrors `go tool dist list` for the toolchain in
// go.mod: every GOOS/GOARCH pair the compiler accepts, in deterministic order.
// Pairs absent here (darwin/386, windows/arm, ...) are not build contexts: no
// //go:build expression can ever be satisfied for them, so treating the cross
// product of independent GOOS and GOARCH representatives as real platforms
// invents contexts and records translation keys that can never compile.
var supportedPlatformPairs = []buildPlatform{
	{"aix", "ppc64"},
	{"android", "386"},
	{"android", "amd64"},
	{"android", "arm"},
	{"android", "arm64"},
	{"darwin", "amd64"},
	{"darwin", "arm64"},
	{"dragonfly", "amd64"},
	{"freebsd", "386"},
	{"freebsd", "amd64"},
	{"freebsd", "arm"},
	{"freebsd", "arm64"},
	{"illumos", "amd64"},
	{"ios", "amd64"},
	{"ios", "arm64"},
	{"js", "wasm"},
	{"linux", "386"},
	{"linux", "amd64"},
	{"linux", "arm"},
	{"linux", "arm64"},
	{"linux", "loong64"},
	{"linux", "mips"},
	{"linux", "mips64"},
	{"linux", "mips64le"},
	{"linux", "mipsle"},
	{"linux", "ppc64"},
	{"linux", "ppc64le"},
	{"linux", "riscv64"},
	{"linux", "s390x"},
	{"netbsd", "386"},
	{"netbsd", "amd64"},
	{"netbsd", "arm"},
	{"netbsd", "arm64"},
	{"openbsd", "386"},
	{"openbsd", "amd64"},
	{"openbsd", "arm"},
	{"openbsd", "arm64"},
	{"openbsd", "ppc64"},
	{"openbsd", "riscv64"},
	{"plan9", "386"},
	{"plan9", "amd64"},
	{"plan9", "arm"},
	{"solaris", "amd64"},
	{"wasip1", "wasm"},
	{"windows", "386"},
	{"windows", "amd64"},
	{"windows", "arm64"},
}

// platformRepresentatives returns one supported GOOS/GOARCH pair per distinct
// truth signature over the GOOS and GOARCH tags the package's constraints
// mention (unix included). Computing signatures over real pairs — not over
// independent OS and architecture lists — means a negated tag such as
// !freebsd && !plan9 still receives a context where it is true, while
// darwin/386 never becomes a phantom context that activates nothing in a real
// build. Every satisfiable combination of constraints is therefore covered by
// at least one representative pair.
func platformRepresentatives(goosMentioned, goarchMentioned map[string]bool, sawUnix bool) []buildPlatform {
	goosTags := make([]string, 0, len(goosMentioned))
	for tag := range goosMentioned {
		goosTags = append(goosTags, tag)
	}
	sort.Strings(goosTags)
	goarchTags := make([]string, 0, len(goarchMentioned))
	for tag := range goarchMentioned {
		goarchTags = append(goarchTags, tag)
	}
	sort.Strings(goarchTags)
	repsBySig := make(map[string]buildPlatform)
	var sigs []string
	for _, pair := range supportedPlatformPairs {
		var b strings.Builder
		for _, tag := range goosTags {
			if goosSatisfiesTag(pair.goos, tag) {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
		}
		for _, tag := range goarchTags {
			if pair.goarch == tag {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
		}
		if sawUnix {
			if unixGOOS[pair.goos] {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
		}
		sig := b.String()
		if _, ok := repsBySig[sig]; ok {
			continue
		}
		repsBySig[sig] = pair
		sigs = append(sigs, sig)
	}
	out := make([]buildPlatform, 0, len(sigs))
	for _, sig := range sigs {
		out = append(out, repsBySig[sig])
	}
	return out
}

func scanTranslationKeysInPackageFiles(
	fset *token.FileSet,
	files []parsedGoFile,
) (map[string][]string, int, []string) {
	found := make(map[string][]string)
	var scanErrs []string
	seenCallSites := make(map[string]struct{})

	// Group by package name first so files with different package declarations in
	// the same directory (e.g. //go:build ignore tools) never share bindings.
	byPkg := make(map[string][]parsedGoFile)
	var pkgNames []string
	for _, pf := range files {
		pkg := ""
		if pf.file != nil && pf.file.Name != nil {
			pkg = pf.file.Name.Name
		}
		if _, ok := byPkg[pkg]; !ok {
			pkgNames = append(pkgNames, pkg)
		}
		byPkg[pkg] = append(byPkg[pkg], pf)
	}
	sort.Strings(pkgNames)

	for _, pkgName := range pkgNames {
		group := byPkg[pkgName]
		goosSet := make(map[string]bool)
		goarchSet := make(map[string]bool)
		customSet := make(map[string]bool)
		sawUnix := false
		for _, pf := range group {
			collectConstraintTags(pf.constraint, goosSet, goarchSet, customSet, &sawUnix)
		}

		var platforms []buildPlatform
		if len(goosSet) > 0 || len(goarchSet) > 0 || sawUnix {
			// One representative per distinct truth signature over the GOOS and
			// GOARCH tags this package mentions, restricted to platform pairs the
			// toolchain actually supports.
			platforms = platformRepresentatives(goosSet, goarchSet, sawUnix)
		} else {
			platforms = []buildPlatform{{}}
		}

		var customTags []string
		for tag := range customSet {
			if tag == "ignore" {
				continue
			}
			customTags = append(customTags, tag)
		}
		sort.Strings(customTags)

		seenSubsets := make(map[string]bool)
		var subsets [][]int
		coveredFile := make([]bool, len(group))
		customGroupingExhausted := false

		for _, plat := range platforms {
			assignments, exhausted := customTagAssignments(plat.goos, plat.goarch, group, customTags)
			if exhausted {
				customGroupingExhausted = true
			}
			for _, asn := range assignments {
				tagActive := func(tag string) bool {
					if tag == "unix" {
						return unixGOOS[plat.goos]
					}
					if knownGOOS[tag] {
						return goosSatisfiesTag(plat.goos, tag)
					}
					if knownGOARCH[tag] {
						return tag == plat.goarch
					}
					if tag == "ignore" {
						return false
					}
					return asn[tag]
				}
				var active []int
				var keyBuilder strings.Builder
				for i, pf := range group {
					if pf.constraint == nil || pf.constraint.Eval(tagActive) {
						active = append(active, i)
						keyBuilder.WriteString(strconv.Itoa(i))
						keyBuilder.WriteByte(',')
					}
				}
				if len(active) == 0 {
					continue
				}
				subKey := keyBuilder.String()
				if !seenSubsets[subKey] {
					seenSubsets[subKey] = true
					subsets = append(subsets, active)
					for _, idx := range active {
						coveredFile[idx] = true
					}
				}
			}
		}
		if customGroupingExhausted {
			// Refuse to silently truncate 7+ tag combinations: report that a
			// search bound stopped us from evaluating every co-active set.
			scanErrs = append(scanErrs, fmt.Sprintf("package %s: build tag grouping incomplete: custom tag search exceeded its budget (%d nodes per solve, %d constraint subsets)", pkgName, maxCustomTagSearchNodes, maxCustomTagConstraintSets))
		}
		// Any file not matched by a normal build context (e.g. //go:build ignore)
		// is scanned on its own so it neither gets missed nor pollutes other files.
		for i := range group {
			if !coveredFile[i] {
				subsets = append(subsets, []int{i})
			}
		}

		type fileScanResult struct {
			found    map[string][]string
			callLocs map[string]struct{}
			errs     []string
		}
		// Build-tag subsets that resolve every name a file can look up
		// identically produce the same scan for that file; reuse it instead of
		// re-walking the AST. Subsets run sequentially, files within one run
		// concurrently, so the cache needs a mutex.
		type scanCacheKey struct {
			file *ast.File
			sig  uint64
		}
		scanCache := make(map[scanCacheKey]fileScanResult)
		var scanCacheMu sync.Mutex
		for _, active := range subsets {
			pkgBindings := make(map[string]pkgBindingDecl)
			for _, idx := range active {
				collectPkgFileBindings(group[idx].file, pkgBindings)
			}
			// Resolve the package bindings once per build-tag subset. Every file
			// scan in the subset would otherwise re-derive the same wrapper
			// closures, re-walking every package function body.
			pkgRoot := newLexicalScopeStack(pkgBindings)
			pkgRoot.markShared()
			env := newScanSubsetEnv(pkgBindings, pkgRoot)
			results := make([]fileScanResult, len(active))
			var wg sync.WaitGroup
			fileWorkers := runtime.GOMAXPROCS(0)
			if fileWorkers > len(active) {
				fileWorkers = len(active)
			}
			if fileWorkers < 1 {
				fileWorkers = 1
			}
			fileSem := make(chan struct{}, fileWorkers)
			for j, idx := range active {
				wg.Add(1)
				go func(j, idx int) {
					defer wg.Done()
					fileSem <- struct{}{}
					defer func() { <-fileSem }()
					pf := group[idx]
					key := scanCacheKey{file: pf.file, sig: env.signature(pf.identifierSet(fileI18nAlias(pf.file)))}
					scanCacheMu.Lock()
					res, ok := scanCache[key]
					scanCacheMu.Unlock()
					if ok {
						results[j] = res
						return
					}
					fileFound, fileCallLocs, errs := scanTranslationKeysInFileInternal(fset, pf.file, pf.relPath, pkgBindings, pkgRoot)
					res = fileScanResult{found: fileFound, callLocs: fileCallLocs, errs: errs}
					scanCacheMu.Lock()
					scanCache[key] = res
					scanCacheMu.Unlock()
					results[j] = res
				}(j, idx)
			}
			wg.Wait()
			for _, res := range results {
				for _, se := range res.errs {
					if !slices.Contains(scanErrs, se) {
						scanErrs = append(scanErrs, se)
					}
				}
				for k, locs := range res.found {
					for _, loc := range locs {
						if !slices.Contains(found[k], loc) {
							found[k] = append(found[k], loc)
						}
					}
				}
				for callLoc := range res.callLocs {
					seenCallSites[callLoc] = struct{}{}
				}
			}
		}
	}
	return found, len(seenCallSites), scanErrs
}

func isFallthroughStmt(stmt ast.Stmt) bool {
	for {
		switch s := stmt.(type) {
		case *ast.LabeledStmt:
			stmt = s.Stmt
		case *ast.BranchStmt:
			return s.Tok == token.FALLTHROUGH
		default:
			return false
		}
	}
}

func unwrapParenExpr(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

func fileI18nAlias(file *ast.File) string {
	if file == nil {
		return ""
	}
	for _, imp := range file.Imports {
		impPath, unqErr := strconv.Unquote(imp.Path.Value)
		if unqErr != nil {
			continue
		}
		if strings.HasSuffix(impPath, "/internal/i18n") || impPath == "internal/i18n" {
			if imp.Name != nil {
				if imp.Name.Name == "_" {
					return ""
				}
				return imp.Name.Name
			}
			return "i18n"
		}
	}
	return ""
}

type pkgBindingDecl struct {
	expr      ast.Expr
	i18nAlias string
	funcDecl  *ast.FuncDecl
	// fields maps struct field names to their declared type names.
	fields map[string]string
	// typeExpr is the declared type expression for `type X ...` declarations.
	// The scan cache signature walks it to reach every type the declaration
	// mentions, including embedded fields and pointer/slice/array/map/chan
	// element types that the string-valued fields map drops.
	typeExpr ast.Expr
	// recvType is the receiver type name for method declarations.
	recvType string
	// aliasOf records the underlying type name for `type alias = target`.
	aliasOf string
}

func collectPkgFileBindings(file *ast.File, out map[string]pkgBindingDecl) {
	if file == nil {
		return
	}
	alias := fileI18nAlias(file)
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil || d.Name.Name == "_" {
				continue
			}
			if d.Recv == nil {
				if d.Name.Name != "init" {
					if _, exists := out[d.Name.Name]; !exists {
						out[d.Name.Name] = pkgBindingDecl{i18nAlias: alias, funcDecl: d}
					}
				}
				continue
			}
			// Method declarations are recorded under a dotted key (impossible for
			// Go identifiers) so receiver/method resolution can find them across
			// package files.
			recv := receiverTypeName(d.Recv)
			if recv != "" {
				key := recv + "#" + d.Name.Name
				if _, exists := out[key]; !exists {
					out[key] = pkgBindingDecl{i18nAlias: alias, funcDecl: d, recvType: recv}
				}
			}
		case *ast.GenDecl:
			switch d.Tok {
			case token.CONST:
				var lastExprs []ast.Expr
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					exprs := vs.Values
					if len(exprs) > 0 {
						lastExprs = exprs
					} else {
						exprs = lastExprs
					}
					for i, name := range vs.Names {
						if name.Name == "_" || i >= len(exprs) {
							continue
						}
						out[name.Name] = pkgBindingDecl{expr: exprs[i], i18nAlias: alias}
					}
				}
			case token.VAR:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, name := range vs.Names {
						if name.Name == "_" {
							continue
						}
						var rhs ast.Expr
						if i < len(vs.Values) {
							rhs = vs.Values[i]
						}
						out[name.Name] = pkgBindingDecl{expr: rhs, i18nAlias: alias}
					}
				}
			case token.TYPE:
				for _, spec := range d.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil && ts.Name.Name != "_" {
						pd := out[ts.Name.Name]
						pd.i18nAlias = alias
						pd.typeExpr = ts.Type
						if ts.Assign.IsValid() {
							pd.aliasOf = resolvedTypeName(ts.Type)
						}
						if st, ok := ts.Type.(*ast.StructType); ok {
							pd.fields = structFieldTypeNames(st)
						}
						out[ts.Name.Name] = pd
					}
				}
			}
		}
	}
}

func collectPkgBindings(decls []ast.Decl, out map[string]pkgBindingDecl) {
	collectPkgFileBindings(&ast.File{Decls: decls}, out)
}

func bindFuncTypeParams(fnType *ast.FuncType, recv *ast.FieldList, bind func(string)) {
	if fnType != nil && fnType.TypeParams != nil {
		for _, f := range fnType.TypeParams.List {
			for _, nm := range f.Names {
				bind(nm.Name)
			}
		}
	}
	if recv != nil {
		for _, f := range recv.List {
			rt := unwrapParenExpr(f.Type)
			if star, ok := rt.(*ast.StarExpr); ok {
				rt = unwrapParenExpr(star.X)
			}
			switch idx := rt.(type) {
			case *ast.IndexExpr:
				if id, ok := unwrapParenExpr(idx.Index).(*ast.Ident); ok {
					bind(id.Name)
				}
			case *ast.IndexListExpr:
				for _, elem := range idx.Indices {
					if id, ok := unwrapParenExpr(elem).(*ast.Ident); ok {
						bind(id.Name)
					}
				}
			}
		}
	}
}

type dictFragmentEntry struct {
	key string
	loc string
	pos token.Pos
}

// deferredClosureUse records one `defer` registration: the closure bodies and
// call arguments (evaluated at registration time in argEnv / argVals) plus the
// lexical environment captured at the registration site. Records live on the
// path that executed the defer so a defer registered in one branch never runs
// on a disjoint branch's exit state and the exit state replays them in LIFO
// order. Several records may share one site when a loop registers the same
// defer with different argument values; deferredUseEqual keeps the replay set
// bounded.
type deferredClosureUse struct {
	siteID int64
	lits   []*ast.FuncLit
	args   []ast.Expr
	// argVals holds each argument's evaluated value at registration. Defer
	// replay binds parameters from these snapshots instead of re-evaluating a
	// stale environment, and a map argument keeps only its identity so replay
	// observes writes made through aliases after registration.
	argVals []deferredArgValue
	argEnv  *lexicalScopeStack
	// captured snapshots the bindings visible at registration by declaration
	// identity. Replay uses it to keep values from a branch that never executed
	// the defer out of this registration.
	captured map[int64]resolvedStringBinding
	defState *pathStateSet
}

// deferredArgValue is one defer argument's value evaluated at registration time.
type deferredArgValue struct {
	vals        []string
	funcLits    []*ast.FuncLit
	frags       []dictFragmentEntry
	dictTargets []string
	mapID       int64
	isWrapper   bool
	// argName records a plain identifier argument so fragment writes made by the
	// callee can be projected back onto that name when the callee still refers
	// to the original map value.
	argName string
}

func deferredArgEqual(a, b deferredArgValue) bool {
	return bindingEqual(
		resolvedStringBinding{
			vals: a.vals, funcLits: a.funcLits, frags: a.frags,
			dictTargets: a.dictTargets, isWrapper: a.isWrapper, mapID: a.mapID,
		},
		resolvedStringBinding{
			vals: b.vals, funcLits: b.funcLits, frags: b.frags,
			dictTargets: b.dictTargets, isWrapper: b.isWrapper, mapID: b.mapID,
		},
	) && a.mapID == b.mapID && a.argName == b.argName
}

func deferredUseEqual(a, b deferredClosureUse) bool {
	if a.siteID != b.siteID || len(a.lits) != len(b.lits) || len(a.argVals) != len(b.argVals) {
		return false
	}
	for _, lit := range a.lits {
		if !slices.Contains(b.lits, lit) {
			return false
		}
	}
	for i := range a.argVals {
		if !deferredArgEqual(a.argVals[i], b.argVals[i]) {
			return false
		}
	}
	return true
}

func cloneDeferredUses(in []deferredClosureUse) []deferredClosureUse {
	if len(in) == 0 {
		return nil
	}
	out := make([]deferredClosureUse, len(in))
	copy(out, in)
	return out
}

type resolvedStringBinding struct {
	vals        []string // empty => unknown / non-constant string
	isWrapper   bool
	isKeyParam  bool
	funcLits    []*ast.FuncLit
	frags       []dictFragmentEntry
	dictTargets []string

	// declID identifies the variable declaration (not the value) so closure
	// calls can read and write the exact captured variable even when the call
	// site shadows the same name in a narrower scope. Clones keep the ID;
	// shadowing declarations receive a fresh one.
	declID int64
	// typeName records the declared type name (e.g. "app") so receiver/method
	// resolution does not have to fall back to variable-name heuristics.
	typeName string
	// mapID identifies a shared map value: aliases of a fragment observe
	// writes made through any alias of the same map.
	mapID int64
}

// testBindingDeclSeq and testMapValueSeq give declarations and map values
// stable identities for the test scanners. Whole-directory scans run in
// parallel, so the counters are atomic.
var testBindingDeclSeq int64
var testMapValueSeq int64

func nextTestBindingDeclID() int64 {
	return atomic.AddInt64(&testBindingDeclSeq, 1)
}

func nextTestMapValueID() int64 {
	return atomic.AddInt64(&testMapValueSeq, 1)
}

func cloneFuncLitSlice(in []*ast.FuncLit) []*ast.FuncLit {
	if len(in) == 0 {
		return nil
	}
	out := make([]*ast.FuncLit, len(in))
	copy(out, in)
	return out
}

func unionFuncLits(a, b []*ast.FuncLit) []*ast.FuncLit {
	if len(a) == 0 {
		return cloneFuncLitSlice(b)
	}
	if len(b) == 0 {
		return cloneFuncLitSlice(a)
	}
	out := cloneFuncLitSlice(a)
	for _, fn := range b {
		if !slices.Contains(out, fn) {
			out = append(out, fn)
		}
	}
	return out
}

func cloneFragmentEntries(in []dictFragmentEntry) []dictFragmentEntry {
	if len(in) == 0 {
		return nil
	}
	out := make([]dictFragmentEntry, len(in))
	copy(out, in)
	return out
}

func unionFragmentEntries(a, b []dictFragmentEntry) []dictFragmentEntry {
	if len(a) == 0 {
		return cloneFragmentEntries(b)
	}
	if len(b) == 0 {
		return cloneFragmentEntries(a)
	}
	out := cloneFragmentEntries(a)
	// Dictionary literals hold thousands of entries, and scanning "out" for
	// every candidate makes the union quadratic (and far worse under -race).
	// An identity set keeps the same "first occurrence wins" result.
	seen := make(map[dictFragmentEntry]struct{}, len(out)+len(b))
	for _, e := range out {
		seen[e] = struct{}{}
	}
	for _, e := range b {
		if _, ok := seen[e]; ok {
			continue
		}
		seen[e] = struct{}{}
		out = append(out, e)
	}
	return out
}

func cloneStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

const maxTrackedStringValues = 256
const maxTrackedPathStates = 256

// maxDeferRegistrationsPerSite bounds how many distinct argument-value
// registrations one defer statement may accumulate on one path (a loop can
// register the same site once per iteration with different values). Exceeding
// it reports a diagnostic instead of growing without limit.
const maxDeferRegistrationsPerSite = 64

func unionStrings(a, b []string) []string {
	if len(a) == 0 {
		if len(b) > maxTrackedStringValues {
			return cloneStringSlice(b[:maxTrackedStringValues])
		}
		return cloneStringSlice(b)
	}
	if len(b) == 0 {
		if len(a) > maxTrackedStringValues {
			return cloneStringSlice(a[:maxTrackedStringValues])
		}
		return cloneStringSlice(a)
	}
	out := cloneStringSlice(a)
	if len(out) > maxTrackedStringValues {
		out = out[:maxTrackedStringValues]
	}
	for _, s := range b {
		if len(out) >= maxTrackedStringValues {
			break
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

type scopeFrame struct {
	bindings map[string]resolvedStringBinding
	id       int64
	// declIndex lazily indexes bindings by declaration identity. The package
	// scope holds every package-level declaration, so walking it for every
	// captured-declaration lookup is quadratic in package size.
	declIndex map[int64]declBindingEntry
}

// declBindingEntry keeps a binding's name next to its value so capture
// analysis can write the value back without re-scanning the frame.
type declBindingEntry struct {
	name    string
	binding resolvedStringBinding
}

// declBindingsByID returns the frame's declaration-identity index, building it
// on first use. ensureWritable drops it before any mutation, so a stale index
// can never be observed.
func (f *scopeFrame) declBindingsByID() map[int64]declBindingEntry {
	if f.declIndex == nil {
		idx := make(map[int64]declBindingEntry)
		for name, b := range f.bindings {
			if b.declID == 0 {
				continue
			}
			if _, exists := idx[b.declID]; !exists {
				idx[b.declID] = declBindingEntry{name: name, binding: b}
			}
		}
		f.declIndex = idx
	}
	return f.declIndex
}

type lexicalBindingScope struct {
	frame  *scopeFrame
	shared bool
}

var testScopeFrameSeq int64

func newLexicalBindingScope(bindings map[string]resolvedStringBinding) lexicalBindingScope {
	id := atomic.AddInt64(&testScopeFrameSeq, 1)
	return lexicalBindingScope{frame: &scopeFrame{bindings: bindings, id: id}}
}

// testFrameSite keys a lexical frame by the frame that encloses it and the
// source position of the block being entered. Re-walking the same block (loop
// fixed-point passes, repeated closure invocations, correlated path copies)
// must reuse the frame identity, or every declaration in the block receives a
// fresh declaration ID and the path set never converges.
type testFrameSite struct {
	parentID int64
	pos      token.Pos
}

var testFrameIDsBySite = make(map[testFrameSite]int64)

// testFrameIDsMu guards testFrameIDsBySite for the same reason
// testDeclIDsMu guards declaration identities: directory scans run in
// parallel over one global declaration namespace.
var testFrameIDsMu sync.Mutex

func stableScopeFrameID(parentID int64, pos token.Pos) int64 {
	key := testFrameSite{parentID: parentID, pos: pos}
	testFrameIDsMu.Lock()
	defer testFrameIDsMu.Unlock()
	if id, ok := testFrameIDsBySite[key]; ok {
		return id
	}
	id := atomic.AddInt64(&testScopeFrameSeq, 1)
	testFrameIDsBySite[key] = id
	return id
}

// testDeclSite keys a declaration by its lexical frame and name so the same
// source declaration receives the same identity on every correlated path
// (e.g. after branch merging) instead of one identity per path copy.
type testDeclSite struct {
	frameID int64
	name    string
}

var testDeclIDsBySite = make(map[testDeclSite]int64)

// testDeclIDsMu guards testDeclIDsBySite: parallel directory scans declare
// bindings concurrently and must still map one declaration site to one ID.
var testDeclIDsMu sync.Mutex

func declarationIDFor(frameID int64, name string) int64 {
	key := testDeclSite{frameID: frameID, name: name}
	testDeclIDsMu.Lock()
	defer testDeclIDsMu.Unlock()
	if id, ok := testDeclIDsBySite[key]; ok {
		return id
	}
	id := nextTestBindingDeclID()
	testDeclIDsBySite[key] = id
	return id
}

func bindingEqual(va, vb resolvedStringBinding) bool {
	if va.isWrapper != vb.isWrapper ||
		va.isKeyParam != vb.isKeyParam ||
		len(va.vals) != len(vb.vals) ||
		len(va.funcLits) != len(vb.funcLits) ||
		len(va.frags) != len(vb.frags) ||
		len(va.dictTargets) != len(vb.dictTargets) {
		return false
	}
	for _, v := range va.vals {
		if !slices.Contains(vb.vals, v) {
			return false
		}
	}
	for _, fn := range va.funcLits {
		if !slices.Contains(vb.funcLits, fn) {
			return false
		}
	}
	// Large fragment lists come from source dictionary literals; scan them via
	// an identity set instead of a nested Contains over every entry.
	var fragSet map[dictFragmentEntry]struct{}
	if len(vb.frags) > 8 {
		fragSet = make(map[dictFragmentEntry]struct{}, len(vb.frags))
		for _, fr := range vb.frags {
			fragSet[fr] = struct{}{}
		}
	}
	for _, fr := range va.frags {
		if fragSet != nil {
			if _, ok := fragSet[fr]; !ok {
				return false
			}
		} else if !slices.Contains(vb.frags, fr) {
			return false
		}
	}
	for _, dt := range va.dictTargets {
		if !slices.Contains(vb.dictTargets, dt) {
			return false
		}
	}
	return true
}

func (s *lexicalScopeStack) ensureWritable(idx int) map[string]resolvedStringBinding {
	sc := &s.scopes[idx]
	if !sc.shared {
		sc.frame.declIndex = nil
		return sc.frame.bindings
	}
	orig := sc.frame.bindings
	bm := make(map[string]resolvedStringBinding, len(orig))
	for k, v := range orig {
		bm[k] = resolvedStringBinding{
			vals:        cloneStringSlice(v.vals),
			isWrapper:   v.isWrapper,
			isKeyParam:  v.isKeyParam,
			funcLits:    cloneFuncLitSlice(v.funcLits),
			frags:       cloneFragmentEntries(v.frags),
			dictTargets: cloneStringSlice(v.dictTargets),
			declID:      v.declID,
			typeName:    v.typeName,
			mapID:       v.mapID,
		}
	}
	sc.frame = &scopeFrame{bindings: bm, id: sc.frame.id}
	sc.shared = false
	return bm
}

type lexicalScopeStack struct {
	scopes    []lexicalBindingScope
	reachable bool

	// defers is the per-path stack of defer registrations executed so far in
	// the current function body; exit replays it in LIFO order.
	defers []deferredClosureUse
	// escaped keeps captured binding values alive by declaration identity after
	// their lexical frame is popped, so an escaping closure reads the value the
	// variable had when its block exited.
	escaped map[int64]resolvedStringBinding
	// mapWrites holds runtime writes made to map values, keyed by the map's
	// allocation identity, so disjoint branches never observe each other's
	// writes while aliases of one map value still share them.
	mapWrites map[int64][]dictFragmentEntry
	// capturedDecls is shared by every clone and records which declarations a
	// closure captures, so scope exit only retains values that can escape.
	capturedDecls map[int64]bool
}

func resolvePkgBindings(raw map[string]pkgBindingDecl) map[string]resolvedStringBinding {
	out := make(map[string]resolvedStringBinding, len(raw))
	visiting := make(map[string]bool, len(raw))
	var eval func(expr ast.Expr) (string, bool)
	eval = func(expr ast.Expr) (string, bool) {
		if expr == nil {
			return "", false
		}
		switch e := expr.(type) {
		case *ast.BasicLit:
			if e.Kind != token.STRING {
				return "", false
			}
			s, err := strconv.Unquote(e.Value)
			if err != nil {
				return "", false
			}
			return s, true
		case *ast.ParenExpr:
			return eval(e.X)
		case *ast.Ident:
			if cached, done := out[e.Name]; done {
				if len(cached.vals) == 1 {
					return cached.vals[0], true
				}
				return "", false
			}
			if visiting[e.Name] {
				return "", false
			}
			target, exists := raw[e.Name]
			if !exists {
				return "", false
			}
			visiting[e.Name] = true
			v, ok := eval(target.expr)
			delete(visiting, e.Name)
			if ok {
				out[e.Name] = resolvedStringBinding{vals: []string{v}}
			} else {
				out[e.Name] = resolvedStringBinding{}
			}
			return v, ok
		case *ast.BinaryExpr:
			if e.Op != token.ADD {
				return "", false
			}
			lhs, okL := eval(e.X)
			if !okL {
				return "", false
			}
			rhs, okR := eval(e.Y)
			if !okR {
				return "", false
			}
			return lhs + rhs, true
		default:
			return "", false
		}
	}
	for name := range raw {
		if _, done := out[name]; !done {
			v, ok := eval(&ast.Ident{Name: name})
			if ok {
				out[name] = resolvedStringBinding{vals: []string{v}}
			} else {
				out[name] = resolvedStringBinding{}
			}
		}
	}

	// Build a temporary scope stack for checking package-level translator/wrapper decls.
	pkgStack := &lexicalScopeStack{
		scopes:    []lexicalBindingScope{newLexicalBindingScope(out)},
		reachable: true,
	}
	// Seed direct wrappers, then propagate wrapper status through package-local
	// calls and aliases (`var translate2 = translate`) to a fixed point. Sorted
	// iteration keeps the result independent of Go map iteration order, and
	// functions declared in files without an `internal/i18n` import can still
	// become wrappers when they forward the key to a sibling wrapper.
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	for changed := true; changed; {
		changed = false
		for _, name := range names {
			decl := raw[name]
			if out[name].isWrapper {
				continue
			}
			if decl.i18nAlias != "" {
				if _, shadowed := raw[decl.i18nAlias]; shadowed {
					continue
				}
			}
			wrapper := false
			switch {
			case decl.expr != nil:
				rhs := unwrapParenExpr(decl.expr)
				if call, ok := rhs.(*ast.CallExpr); ok && isI18nTranslatorCallInScope(call, pkgStack, decl.i18nAlias) {
					wrapper = true
				} else if id, ok := rhs.(*ast.Ident); ok && out[id.Name].isWrapper {
					wrapper = true
				} else if fnLit, ok := rhs.(*ast.FuncLit); ok && callsI18nTInScope(fnLit, pkgStack, decl.i18nAlias) {
					wrapper = true
				}
			case decl.funcDecl != nil && decl.funcDecl.Body != nil:
				synth := &ast.FuncLit{Type: decl.funcDecl.Type, Body: decl.funcDecl.Body}
				if callsI18nTInScope(synth, pkgStack, decl.i18nAlias) {
					wrapper = true
				}
			}
			if wrapper {
				b := out[name]
				b.isWrapper = true
				out[name] = b
				changed = true
			}
		}
	}
	return out
}

func newLexicalScopeStack(pkgBindings map[string]pkgBindingDecl) *lexicalScopeStack {
	root := resolvePkgBindings(pkgBindings)
	for _, w := range []string{"tr", "tLang", "trHint"} {
		b := root[w]
		b.isWrapper = true
		root[w] = b
	}
	return &lexicalScopeStack{
		scopes: []lexicalBindingScope{
			newLexicalBindingScope(root),
		},
		reachable:     true,
		capturedDecls: make(map[int64]bool),
	}
}

// markShared makes every frame of this stack copy-on-write up front, so it can
// be cloned from several goroutines at once without racing on the shared flag
// or lazily building a frame's declaration index.
func (s *lexicalScopeStack) markShared() {
	for i := range s.scopes {
		s.scopes[i].shared = true
		s.scopes[i].frame.declBindingsByID()
	}
}

func (s *lexicalScopeStack) cloneTrimmed(depth int) *lexicalScopeStack {
	if depth > len(s.scopes) {
		depth = len(s.scopes)
	}
	if depth < 0 {
		depth = 0
	}
	cp := &lexicalScopeStack{
		scopes:        make([]lexicalBindingScope, depth),
		reachable:     s.reachable,
		defers:        cloneDeferredUses(s.defers),
		capturedDecls: s.capturedDecls,
	}
	for i := 0; i < depth; i++ {
		if !s.scopes[i].shared {
			s.scopes[i].shared = true
		}
		cp.scopes[i] = lexicalBindingScope{frame: s.scopes[i].frame, shared: true}
	}
	if len(s.escaped) > 0 {
		cp.escaped = make(map[int64]resolvedStringBinding, len(s.escaped))
		for id, b := range s.escaped {
			cp.escaped[id] = b
		}
	}
	if len(s.mapWrites) > 0 {
		cp.mapWrites = make(map[int64][]dictFragmentEntry, len(s.mapWrites))
		for id, entries := range s.mapWrites {
			cp.mapWrites[id] = cloneFragmentEntries(entries)
		}
	}
	return cp
}

func (s *lexicalScopeStack) equal(other *lexicalScopeStack) bool {
	if s == other {
		return true
	}
	if s == nil || other == nil {
		return false
	}
	if s.reachable != other.reachable || len(s.scopes) != len(other.scopes) {
		return false
	}
	if len(s.defers) != len(other.defers) {
		return false
	}
	for i := range s.defers {
		if !deferredUseEqual(s.defers[i], other.defers[i]) {
			return false
		}
	}
	if len(s.escaped) != len(other.escaped) || len(s.mapWrites) != len(other.mapWrites) {
		return false
	}
	for id, b := range s.escaped {
		ob, ok := other.escaped[id]
		if !ok || !bindingEqual(b, ob) {
			return false
		}
	}
	for id, entries := range s.mapWrites {
		otherEntries, ok := other.mapWrites[id]
		if !ok || len(entries) != len(otherEntries) {
			return false
		}
		// Dictionary fragment lists can hold thousands of entries; comparing
		// them via nested Contains is quadratic.
		var entrySet map[dictFragmentEntry]struct{}
		if len(otherEntries) > 8 {
			entrySet = make(map[dictFragmentEntry]struct{}, len(otherEntries))
			for _, e := range otherEntries {
				entrySet[e] = struct{}{}
			}
		}
		for _, e := range entries {
			if entrySet != nil {
				if _, ok := entrySet[e]; !ok {
					return false
				}
			} else if !slices.Contains(otherEntries, e) {
				return false
			}
		}
	}
	for i := range s.scopes {
		if s.scopes[i].frame == other.scopes[i].frame {
			continue
		}
		a := s.scopes[i].frame.bindings
		b := other.scopes[i].frame.bindings
		if len(a) != len(b) {
			return false
		}
		for k, va := range a {
			vb, ok := b[k]
			if !ok || !bindingEqual(va, vb) {
				return false
			}
		}
	}
	return true
}

func (s *lexicalScopeStack) clone() *lexicalScopeStack {
	return s.cloneTrimmed(len(s.scopes))
}

// mergeBranches merges binding states from reachable mutually exclusive control-flow
// branches (all sharing the same scope depth as s) into s.
func (s *lexicalScopeStack) mergeBranches(branches []*lexicalScopeStack) {
	live := make([]*lexicalScopeStack, 0, len(branches))
	for _, br := range branches {
		if br != nil && br.reachable {
			live = append(live, br)
		}
	}
	if len(live) == 0 {
		s.reachable = false
		return
	}
	s.reachable = true
	for depth := range s.scopes {
		firstFrame := live[0].scopes[depth].frame
		allSame := true
		for _, br := range live[1:] {
			if depth >= len(br.scopes) || br.scopes[depth].frame != firstFrame {
				allSame = false
				break
			}
		}
		if allSame {
			for _, br := range live {
				br.scopes[depth].shared = true
			}
			s.scopes[depth] = lexicalBindingScope{frame: firstFrame, shared: true}
			continue
		}
		keys := make(map[string]struct{})
		for _, br := range live {
			if depth < len(br.scopes) {
				for k := range br.scopes[depth].frame.bindings {
					keys[k] = struct{}{}
				}
			}
		}
		merged := make(map[string]resolvedStringBinding, len(keys))
		for k := range keys {
			var vals []string
			var frags []dictFragmentEntry
			var dictTargets []string
			var funcLits []*ast.FuncLit
			wrapper := false
			keyParam := false
			var declID int64
			var mapID int64
			declKnown := true
			mapKnown := true
			distinctMapIDs := make(map[int64]bool)
			var typeName string
			typeKnown := true
			for _, br := range live {
				if depth >= len(br.scopes) {
					continue
				}
				if b, ok := br.scopes[depth].frame.bindings[k]; ok {
					vals = unionStrings(vals, b.vals)
					frags = unionFragmentEntries(frags, b.frags)
					dictTargets = unionStrings(dictTargets, b.dictTargets)
					funcLits = unionFuncLits(funcLits, b.funcLits)
					if b.isWrapper {
						wrapper = true
					}
					if b.isKeyParam {
						keyParam = true
					}
					if b.declID == 0 {
						declKnown = false
					} else if declID == 0 {
						declID = b.declID
					} else if declID != b.declID {
						declKnown = false
					}
					if b.mapID == 0 {
						mapKnown = false
					} else {
						distinctMapIDs[b.mapID] = true
						if mapID == 0 {
							mapID = b.mapID
						} else if mapID != b.mapID {
							mapKnown = false
						}
					}
					if b.typeName == "" {
						typeKnown = false
					} else if typeName == "" {
						typeName = b.typeName
					} else if typeName != b.typeName {
						typeKnown = false
					}
				}
			}
			if !declKnown {
				declID = 0
			}
			if !mapKnown {
				mapID = 0
			}
			if len(distinctMapIDs) > 1 {
				// The name pointed at two different map values on different
				// branches (e.g. `dst := dictEn`, then a branch redirects it to a
				// fresh map). Its dictionary-target identity is no longer
				// correlated with branch-local fragment writes, so a later merge
				// must not be attributed to the old dictionary through this name.
				// A single known identity plus an unknown/nil branch (loop
				// backedge) keeps the correlation.
				dictTargets = nil
			}
			if !typeKnown {
				typeName = ""
			}
			merged[k] = resolvedStringBinding{
				vals:        vals,
				isWrapper:   wrapper,
				isKeyParam:  keyParam,
				funcLits:    funcLits,
				frags:       frags,
				dictTargets: dictTargets,
				declID:      declID,
				typeName:    typeName,
				mapID:       mapID,
			}
		}
		s.scopes[depth] = newLexicalBindingScope(merged)
	}
	escapedIDs := make(map[int64]struct{})
	mapIDs := make(map[int64]struct{})
	for _, br := range live {
		for id := range br.escaped {
			escapedIDs[id] = struct{}{}
		}
		for id := range br.mapWrites {
			mapIDs[id] = struct{}{}
		}
	}
	if len(escapedIDs) > 0 {
		merged := make(map[int64]resolvedStringBinding, len(escapedIDs))
		for id := range escapedIDs {
			var acc resolvedStringBinding
			acc.declID = id
			for _, br := range live {
				b, ok := br.escaped[id]
				if !ok {
					continue
				}
				acc.vals = unionStrings(acc.vals, b.vals)
				acc.frags = unionFragmentEntries(acc.frags, b.frags)
				acc.dictTargets = unionStrings(acc.dictTargets, b.dictTargets)
				acc.funcLits = unionFuncLits(acc.funcLits, b.funcLits)
				if acc.typeName == "" {
					acc.typeName = b.typeName
				} else if b.typeName != "" && acc.typeName != b.typeName {
					acc.typeName = ""
				}
				if acc.mapID == 0 {
					acc.mapID = b.mapID
				} else if b.mapID != 0 && acc.mapID != b.mapID {
					acc.mapID = 0
				}
			}
			merged[id] = acc
		}
		s.escaped = merged
	}
	if len(mapIDs) > 0 {
		merged := make(map[int64][]dictFragmentEntry, len(mapIDs))
		for id := range mapIDs {
			var entries []dictFragmentEntry
			for _, br := range live {
				entries = unionFragmentEntries(entries, br.mapWrites[id])
			}
			merged[id] = entries
		}
		s.mapWrites = merged
	}
	// Defer registrations are per-branch state: a defer registered in one arm
	// of an if/switch may run at exit, and each registration keeps the values
	// it captured, so merging never crosses branch values. Records from
	// different branches stay distinct even at one site when their evaluated
	// arguments differ, and the per-site count is bounded.
	var mergedDefers []deferredClosureUse
	siteCounts := make(map[int64]int)
	for _, br := range live {
		for _, rec := range br.defers {
			duplicate := false
			for _, existing := range mergedDefers {
				if deferredUseEqual(existing, rec) {
					duplicate = true
					break
				}
			}
			if duplicate {
				continue
			}
			if siteCounts[rec.siteID] >= maxDeferRegistrationsPerSite {
				continue
			}
			siteCounts[rec.siteID]++
			mergedDefers = append(mergedDefers, rec)
		}
	}
	s.defers = mergedDefers
}

func (s *lexicalScopeStack) lookupDictTargets(name string) ([]string, bool) {
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if b, ok := s.scopes[i].frame.bindings[name]; ok {
			return b.dictTargets, len(b.dictTargets) > 0
		}
	}
	return nil, false
}

func (s *lexicalScopeStack) lookupFrags(name string) ([]dictFragmentEntry, bool) {
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if b, ok := s.scopes[i].frame.bindings[name]; ok {
			return b.frags, len(b.frags) > 0
		}
	}
	return nil, false
}

func (s *lexicalScopeStack) lookupFuncLits(name string) []*ast.FuncLit {
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if b, ok := s.scopes[i].frame.bindings[name]; ok {
			return b.funcLits
		}
	}
	return nil
}

func (s *lexicalScopeStack) appendFragEntries(name string, entries []dictFragmentEntry) {
	if name == "_" || len(entries) == 0 {
		return
	}
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if b, ok := s.scopes[i].frame.bindings[name]; ok {
			updated := unionFragmentEntries(b.frags, entries)
			if len(updated) == len(b.frags) {
				return
			}
			b.frags = updated
			s.ensureWritable(i)[name] = b
			return
		}
	}
}

func (s *lexicalScopeStack) isBoundAnyScope(name string) bool {
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if _, ok := s.scopes[i].frame.bindings[name]; ok {
			return true
		}
	}
	return false
}

func (s *lexicalScopeStack) push() {
	s.scopes = append(s.scopes, newLexicalBindingScope(make(map[string]resolvedStringBinding)))
}

// pushAt enters a source-level block whose position is stable across walks, so
// declarations inside it keep one identity instead of one per re-walk.
func (s *lexicalScopeStack) pushAt(pos token.Pos) {
	var parent int64
	if n := len(s.scopes); n > 0 {
		parent = s.scopes[n-1].frame.id
	}
	s.scopes = append(s.scopes, lexicalBindingScope{frame: &scopeFrame{
		bindings: make(map[string]resolvedStringBinding),
		id:       stableScopeFrameID(parent, pos),
	}})
}

func (s *lexicalScopeStack) pop() {
	if len(s.scopes) > 1 {
		idx := len(s.scopes) - 1
		// Keep captured declarations alive after their frame is popped: an
		// escaping closure must read the value the variable had at block exit,
		// not the value it had when the closure was defined.
		if s.capturedDecls != nil {
			for _, b := range s.scopes[idx].frame.bindings {
				if b.declID == 0 || !s.capturedDecls[b.declID] {
					continue
				}
				if s.escaped == nil {
					s.escaped = make(map[int64]resolvedStringBinding)
				}
				s.escaped[b.declID] = b
			}
		}
		s.scopes = s.scopes[:idx]
	}
}

// lookupByDeclID finds the innermost binding with the given declaration
// identity, ignoring lexical name shadowing.
func (s *lexicalScopeStack) lookupByDeclID(declID int64) (resolvedStringBinding, bool) {
	if declID == 0 {
		return resolvedStringBinding{}, false
	}
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if e, ok := s.scopes[i].frame.declBindingsByID()[declID]; ok {
			return e.binding, true
		}
	}
	return resolvedStringBinding{}, false
}

// appendMapWrite records a runtime write through any alias of the map value.
func (s *lexicalScopeStack) appendMapWrite(id int64, entries []dictFragmentEntry) {
	if id == 0 || len(entries) == 0 {
		return
	}
	if s.mapWrites == nil {
		s.mapWrites = make(map[int64][]dictFragmentEntry)
	}
	s.mapWrites[id] = unionFragmentEntries(s.mapWrites[id], entries)
}

// hasMapID reports whether any visible binding still refers to the map value.
func (s *lexicalScopeStack) hasMapID(id int64) bool {
	if id == 0 {
		return false
	}
	for _, sc := range s.scopes {
		for _, b := range sc.frame.bindings {
			if b.mapID == id {
				return true
			}
		}
	}
	return false
}

func bindingMetadataEqual(a, b resolvedStringBinding) bool {
	return a.declID == b.declID && a.typeName == b.typeName && a.mapID == b.mapID
}

func (s *lexicalScopeStack) defineResolved(name string, b resolvedStringBinding) {
	if name == "_" {
		return
	}
	idx := len(s.scopes) - 1
	existing, hadExisting := s.scopes[idx].frame.bindings[name]
	bm := s.ensureWritable(idx)
	if hadExisting {
		if bindingEqual(existing, b) && bindingMetadataEqual(existing, b) {
			return
		}
		// Re-declaring the same name in the same frame (a re-walk of the same
		// declaration, or a `:=` that only updates an existing variable) keeps
		// the declaration identity so closures captured earlier still match.
		if existing.declID != 0 {
			b.declID = existing.declID
		}
	}
	if b.declID == 0 {
		b.declID = declarationIDFor(s.scopes[idx].frame.id, name)
	}
	bm[name] = b
}

func (s *lexicalScopeStack) assignResolved(name string, b resolvedStringBinding) {
	if name == "_" {
		return
	}
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if existing, exists := s.scopes[i].frame.bindings[name]; exists {
			b.declID = existing.declID
			b.typeName = existing.typeName
			if bindingEqual(existing, b) && bindingMetadataEqual(existing, b) {
				return
			}
			s.ensureWritable(i)[name] = b
			return
		}
	}
	s.defineResolved(name, b)
}

func (s *lexicalScopeStack) defineConstSpecs(specs []ast.Spec) {
	var lastExprs []ast.Expr
	for _, spec := range specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		exprs := vs.Values
		if len(exprs) > 0 {
			lastExprs = exprs
		} else {
			exprs = lastExprs
		}
		// Evaluate all RHS expressions in the environment before updating bindings.
		resolved := make([]resolvedStringBinding, len(vs.Names))
		for i := range vs.Names {
			if i < len(exprs) {
				vals, err := evalConstStringScope(exprs[i], s, 0)
				if err == nil && len(vals) > 0 {
					resolved[i] = resolvedStringBinding{vals: vals}
				}
			}
		}
		for i, name := range vs.Names {
			s.defineResolved(name.Name, resolved[i])
		}
	}
}

func (s *lexicalScopeStack) isWrapper(name string) bool {
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if b, ok := s.scopes[i].frame.bindings[name]; ok {
			return b.isWrapper
		}
	}
	return false
}

func (s *lexicalScopeStack) isKeyParam(name string) bool {
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if b, ok := s.scopes[i].frame.bindings[name]; ok {
			return b.isKeyParam
		}
	}
	return false
}

// isLocalShadow reports whether name is bound in any scope narrower than the
// package-level scope (index 0) and file-level scope (index 1).
func (s *lexicalScopeStack) isLocalShadow(name string) bool {
	for i := len(s.scopes) - 1; i >= 2; i-- {
		if _, ok := s.scopes[i].frame.bindings[name]; ok {
			return true
		}
	}
	return false
}

func (s *lexicalScopeStack) lookupBinding(name string) ([]string, bool) {
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if b, ok := s.scopes[i].frame.bindings[name]; ok {
			if len(b.vals) == 0 {
				return nil, false
			}
			return b.vals, true
		}
	}
	return nil, false
}

// lookupBindingEntry returns the full binding for name from the innermost scope.
func (s *lexicalScopeStack) lookupBindingEntry(name string) (resolvedStringBinding, bool) {
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if b, ok := s.scopes[i].frame.bindings[name]; ok {
			return b, true
		}
	}
	return resolvedStringBinding{}, false
}

// lookupTypeName returns the declared type name recorded for name, if any.
func (s *lexicalScopeStack) lookupTypeName(name string) string {
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if b, ok := s.scopes[i].frame.bindings[name]; ok {
			return b.typeName
		}
	}
	return ""
}

// pathStateSet tracks a bounded set of correlated path environments so
// branch-local variables (e.g. `p, q = "c", "d"`) stay correlated without
// synthesizing impossible cross-products (`"ad"`, `"cb"`).
type pathStateSet struct {
	depth    int
	paths    []*lexicalScopeStack
	overflow bool
}

func newPathStateSet(initial *lexicalScopeStack) *pathStateSet {
	ps := &pathStateSet{depth: len(initial.scopes)}
	if initial.reachable {
		ps.paths = []*lexicalScopeStack{initial}
	}
	return ps
}

func (ps *pathStateSet) reachable() bool {
	return ps != nil && len(ps.paths) > 0
}

func (ps *pathStateSet) clear() {
	ps.paths = nil
}

func (ps *pathStateSet) clone() *pathStateSet {
	cp := &pathStateSet{
		depth:    ps.depth,
		paths:    make([]*lexicalScopeStack, len(ps.paths)),
		overflow: ps.overflow,
	}
	for i, p := range ps.paths {
		cp.paths[i] = p.clone()
	}
	return cp
}

func (ps *pathStateSet) addPath(p *lexicalScopeStack) bool {
	if p == nil || !p.reachable {
		return false
	}
	for _, existing := range ps.paths {
		if existing.equal(p) {
			return false
		}
	}
	if len(ps.paths) >= maxTrackedPathStates {
		ps.overflow = true
		return false
	}
	ps.paths = append(ps.paths, p.clone())
	return true
}

func (ps *pathStateSet) addAll(other *pathStateSet) bool {
	if other == nil {
		return false
	}
	if other.overflow {
		ps.overflow = true
	}
	changed := false
	for _, p := range other.paths {
		if ps.addPath(p) {
			changed = true
		}
	}
	return changed
}

func (ps *pathStateSet) dedup() {
	if len(ps.paths) <= 1 {
		return
	}
	out := make([]*lexicalScopeStack, 0, len(ps.paths))
	for _, p := range ps.paths {
		if p == nil || !p.reachable {
			continue
		}
		dup := false
		for _, ex := range out {
			if ex.equal(p) {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, p)
		}
	}
	ps.paths = out
}

func (ps *pathStateSet) push() {
	ps.depth++
	for _, p := range ps.paths {
		p.push()
	}
}

// pushAt enters an AST block at pos on every path, reusing one frame identity
// per source block across re-walks.
func (ps *pathStateSet) pushAt(pos token.Pos) {
	ps.depth++
	for _, p := range ps.paths {
		p.pushAt(pos)
	}
}

func (ps *pathStateSet) pop() {
	if ps.depth > 1 {
		ps.depth--
	}
	for _, p := range ps.paths {
		p.pop()
	}
	ps.dedup()
}

func (ps *pathStateSet) cloneTrimmedOrPadded(targetDepth int) *pathStateSet {
	out := &pathStateSet{depth: targetDepth, overflow: ps.overflow}
	for _, p := range ps.paths {
		cp := p.cloneTrimmed(targetDepth)
		for len(cp.scopes) < targetDepth {
			cp.push()
		}
		cp.reachable = true
		out.addPath(cp)
	}
	return out
}

func (ps *pathStateSet) mergeBranches(branches ...*pathStateSet) {
	merged := &pathStateSet{depth: ps.depth}
	for _, br := range branches {
		if br == nil {
			continue
		}
		if br.overflow {
			merged.overflow = true
		}
		for _, p := range br.paths {
			merged.addPath(p)
		}
	}
	ps.paths = merged.paths
	if merged.overflow {
		ps.overflow = true
	}
}

func (ps *pathStateSet) equal(other *pathStateSet) bool {
	if ps == other {
		return true
	}
	if ps == nil || other == nil {
		return false
	}
	if ps.depth != other.depth || len(ps.paths) != len(other.paths) {
		return false
	}
	for _, a := range ps.paths {
		found := false
		for _, b := range other.paths {
			if a.equal(b) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func collectExprIdents(expr ast.Expr, out map[string]bool) bool {
	if expr == nil {
		return false
	}
	added := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name != "_" {
			if !out[id.Name] {
				out[id.Name] = true
				added = true
			}
		}
		return true
	})
	return added
}

// collectRelevantStringVars finds the backward closure of local/package variable
// names in body whose string values can reach a translation call key argument.
// Restricting string-value tracking to relevant variables prevents unrelated
// non-translation string variables (e.g. display/metrics formatters) from
// multiplying correlated path states while preserving full shadowing and
// closure tracking for every identifier.
func collectRelevantStringVars(body *ast.BlockStmt, i18nAlias string) map[string]bool {
	relevant := make(map[string]bool)
	if body == nil {
		return relevant
	}
	type assignEdge struct {
		lhs string
		rhs ast.Expr
	}
	type litCallEdge struct {
		params []string
		args   []ast.Expr
	}
	var edges []assignEdge
	var namedLitParams = make(map[string][][]string)
	var namedCalls []struct {
		name string
		args []ast.Expr
	}
	var directLitCalls []litCallEdge

	extractParams := func(ft *ast.FuncType) []string {
		if ft == nil || ft.Params == nil {
			return nil
		}
		var ps []string
		for _, f := range ft.Params.List {
			for _, nm := range f.Names {
				ps = append(ps, nm.Name)
			}
		}
		return ps
	}

	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			funExpr := unwrapParenExpr(node.Fun)
			switch fn := funExpr.(type) {
			case *ast.SelectorExpr:
				if i18nAlias != "" {
					if pkgIdent, ok := unwrapParenExpr(fn.X).(*ast.Ident); ok && pkgIdent.Name == i18nAlias {
						if (fn.Sel.Name == "T" || fn.Sel.Name == "TForLang" || fn.Sel.Name == "Tf") && len(node.Args) >= 2 {
							collectExprIdents(node.Args[1], relevant)
						}
					}
				}
				if len(node.Args) == 1 && isKnownAppReceiver(fn.X) {
					switch fn.Sel.Name {
					case "trPlayer", "locText", "tr":
						collectExprIdents(node.Args[0], relevant)
					}
				}
			case *ast.CallExpr:
				if len(node.Args) == 1 {
					collectExprIdents(node.Args[0], relevant)
				}
			case *ast.Ident:
				if len(node.Args) == 1 {
					collectExprIdents(node.Args[0], relevant)
				}
				namedCalls = append(namedCalls, struct {
					name string
					args []ast.Expr
				}{name: fn.Name, args: node.Args})
			case *ast.FuncLit:
				directLitCalls = append(directLitCalls, litCallEdge{
					params: extractParams(fn.Type),
					args:   node.Args,
				})
			}
		case *ast.AssignStmt:
			if node.Tok == token.ADD_ASSIGN && len(node.Lhs) == 1 && len(node.Rhs) == 1 {
				if id, ok := unwrapParenExpr(node.Lhs[0]).(*ast.Ident); ok && id.Name != "_" {
					edges = append(edges, assignEdge{lhs: id.Name, rhs: node.Rhs[0]})
				}
			} else if len(node.Lhs) == len(node.Rhs) {
				for i, lhs := range node.Lhs {
					id, ok := unwrapParenExpr(lhs).(*ast.Ident)
					if !ok || id.Name == "_" {
						continue
					}
					edges = append(edges, assignEdge{lhs: id.Name, rhs: node.Rhs[i]})
					if lit, isLit := unwrapParenExpr(node.Rhs[i]).(*ast.FuncLit); isLit {
						namedLitParams[id.Name] = append(namedLitParams[id.Name], extractParams(lit.Type))
					}
				}
			}
		case *ast.GenDecl:
			if node.Tok == token.VAR || node.Tok == token.CONST {
				var lastExprs []ast.Expr
				for _, spec := range node.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					exprs := vs.Values
					if node.Tok == token.CONST {
						if len(exprs) > 0 {
							lastExprs = exprs
						} else {
							exprs = lastExprs
						}
					}
					for i, nm := range vs.Names {
						if nm.Name == "_" || i >= len(exprs) {
							continue
						}
						edges = append(edges, assignEdge{lhs: nm.Name, rhs: exprs[i]})
						if lit, isLit := unwrapParenExpr(exprs[i]).(*ast.FuncLit); isLit {
							namedLitParams[nm.Name] = append(namedLitParams[nm.Name], extractParams(lit.Type))
						}
					}
				}
			}
		}
		return true
	})

	for changed := true; changed; {
		changed = false
		for _, e := range edges {
			if relevant[e.lhs] {
				if collectExprIdents(e.rhs, relevant) {
					changed = true
				}
			}
		}
		for _, lc := range directLitCalls {
			for i, p := range lc.params {
				if relevant[p] && i < len(lc.args) {
					if collectExprIdents(lc.args[i], relevant) {
						changed = true
					}
				}
			}
		}
		for _, nc := range namedCalls {
			for _, params := range namedLitParams[nc.name] {
				for i, p := range params {
					if relevant[p] && i < len(nc.args) {
						if collectExprIdents(nc.args[i], relevant) {
							changed = true
						}
					}
				}
			}
		}
		// Follow function aliases (`alias := run`) so call arguments are mapped
		// to the parameters of the closure the alias ultimately names.
		for _, e := range edges {
			id, ok := unwrapParenExpr(e.rhs).(*ast.Ident)
			if !ok {
				continue
			}
			srcParams, ok := namedLitParams[id.Name]
			if !ok || len(srcParams) == 0 {
				continue
			}
			for _, params := range srcParams {
				dup := false
				for _, have := range namedLitParams[e.lhs] {
					if slices.Equal(have, params) {
						dup = true
						break
					}
				}
				if !dup {
					namedLitParams[e.lhs] = append(namedLitParams[e.lhs], params)
					changed = true
				}
			}
		}
	}
	return relevant
}

func isKnownAppReceiver(expr ast.Expr) bool {
	switch e := unwrapParenExpr(expr).(type) {
	case *ast.Ident:
		return e.Name == "a" || e.Name == "app"
	case *ast.SelectorExpr:
		return e.Sel != nil && (e.Sel.Name == "app" || e.Sel.Name == "a")
	default:
		return false
	}
}

// receiverTypeName returns the receiver's base type name from a method
// receiver field list, stripping pointers and generic type parameters.
func receiverTypeName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	return resolvedTypeName(recv.List[0].Type)
}

// structFieldTypeNames maps each declared struct field to its type name.
func structFieldTypeNames(st *ast.StructType) map[string]string {
	if st == nil || st.Fields == nil {
		return nil
	}
	out := make(map[string]string)
	for _, f := range st.Fields.List {
		tn := resolvedTypeName(f.Type)
		if tn == "" {
			continue
		}
		for _, nm := range f.Names {
			if nm.Name != "_" {
				out[nm.Name] = tn
			}
		}
	}
	return out
}

// resolvedTypeName reduces a type expression to its base type name, dropping
// pointers, parentheses, package qualifiers and generic type arguments.
func resolvedTypeName(expr ast.Expr) string {
	switch t := unwrapParenExpr(expr).(type) {
	case *ast.Ident:
		switch t.Name {
		case "", "any", "interface", "struct", "func", "map", "chan":
			return ""
		}
		return t.Name
	case *ast.StarExpr:
		return resolvedTypeName(t.X)
	case *ast.SelectorExpr:
		return t.Sel.Name
	case *ast.IndexExpr:
		return resolvedTypeName(t.X)
	case *ast.IndexListExpr:
		return resolvedTypeName(t.X)
	case *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.InterfaceType:
		return ""
	}
	return ""
}

// goTypeResolver resolves function/method signatures and struct field types so
// receiver and return types can be inferred syntactically within one package.
type goTypeResolver struct {
	funcs      map[string]*ast.FuncType
	methods    map[string]map[string]*ast.FuncType // receiver type -> method -> signature
	typeFields map[string]map[string]string        // struct type -> field -> type name
	aliases    map[string]string                   // type alias -> underlying declared type
}

// resolveAlias follows `type alias = target` declarations so a value declared
// with an alias keeps the translating methods of its underlying type.
func (r *goTypeResolver) resolveAlias(name string) string {
	if r == nil || name == "" {
		return name
	}
	seen := make(map[string]bool)
	for i := 0; i < 16; i++ {
		next, ok := r.aliases[name]
		if !ok || next == "" || next == name || seen[next] {
			return name
		}
		seen[name] = true
		name = next
	}
	return name
}

func (r *goTypeResolver) addFuncDecl(fd *ast.FuncDecl) {
	if r == nil || fd == nil || fd.Name == nil || fd.Type == nil {
		return
	}
	if recv := receiverTypeName(fd.Recv); recv != "" {
		m := r.methods[recv]
		if m == nil {
			m = make(map[string]*ast.FuncType)
			r.methods[recv] = m
		}
		if _, exists := m[fd.Name.Name]; !exists {
			m[fd.Name.Name] = fd.Type
		}
		return
	}
	if _, exists := r.funcs[fd.Name.Name]; !exists {
		r.funcs[fd.Name.Name] = fd.Type
	}
}

func newGoTypeResolver(file *ast.File, pkgBindings map[string]pkgBindingDecl, typeFields map[string]map[string]string) *goTypeResolver {
	r := &goTypeResolver{
		funcs:      make(map[string]*ast.FuncType),
		methods:    make(map[string]map[string]*ast.FuncType),
		typeFields: typeFields,
		aliases:    make(map[string]string),
	}
	if r.typeFields == nil {
		r.typeFields = make(map[string]map[string]string)
	}
	if file != nil {
		for _, decl := range file.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok {
				r.addFuncDecl(fd)
			}
			if gd, ok := decl.(*ast.GenDecl); ok && gd.Tok == token.TYPE {
				for _, spec := range gd.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil && ts.Assign.IsValid() {
						if target := resolvedTypeName(ts.Type); target != "" {
							r.aliases[ts.Name.Name] = target
						}
					}
				}
			}
		}
	}
	for name, decl := range pkgBindings {
		if decl.funcDecl != nil {
			r.addFuncDecl(decl.funcDecl)
		}
		if decl.aliasOf != "" {
			r.aliases[name] = decl.aliasOf
		}
	}
	return r
}

// callFuncType resolves the declared function type of a call expression. Local
// function bindings shadow package declarations, so a local factory returning a
// passthrough type never inherits the package factory's result type.
func (r *goTypeResolver) callFuncType(call *ast.CallExpr, st *lexicalScopeStack) *ast.FuncType {
	if r == nil || call == nil {
		return nil
	}
	identFuncType := func(name string) *ast.FuncType {
		if st != nil {
			if lits := st.lookupFuncLits(name); len(lits) == 1 {
				return lits[0].Type
			}
			if st.isLocalShadow(name) {
				return nil
			}
		}
		return r.funcs[name]
	}
	switch f := unwrapParenExpr(call.Fun).(type) {
	case *ast.Ident:
		return identFuncType(f.Name)
	case *ast.SelectorExpr:
		if base := exprTypeName(f.X, st, r); base != "" {
			return r.methods[r.resolveAlias(base)][f.Sel.Name]
		}
	case *ast.FuncLit:
		return f.Type
	case *ast.IndexExpr:
		switch g := unwrapParenExpr(f.X).(type) {
		case *ast.Ident:
			return identFuncType(g.Name)
		case *ast.SelectorExpr:
			if base := exprTypeName(g.X, st, r); base != "" {
				return r.methods[r.resolveAlias(base)][g.Sel.Name]
			}
		}
	}
	return nil
}

// resultTypeNames returns the declared result type names of a call in order, so
// tuple assignments such as `w, _ := makeWidget()` can resolve each position.
func (r *goTypeResolver) resultTypeNames(call *ast.CallExpr, st *lexicalScopeStack) []string {
	ft := r.callFuncType(call, st)
	if ft == nil || ft.Results == nil {
		return nil
	}
	var out []string
	for _, fld := range ft.Results.List {
		n := len(fld.Names)
		if n == 0 {
			n = 1
		}
		tn := resolvedTypeName(fld.Type)
		for i := 0; i < n; i++ {
			out = append(out, tn)
		}
	}
	return out
}

// resultTypeName returns the single result type of a call, matching the
// function or method declaration syntactically.
func (r *goTypeResolver) resultTypeName(call *ast.CallExpr, st *lexicalScopeStack) string {
	names := r.resultTypeNames(call, st)
	if len(names) != 1 {
		return ""
	}
	return names[0]
}

// typeNameFromValueSpec resolves the declared type of one value in a var spec.
func typeNameFromValueSpec(vs *ast.ValueSpec, i int, st *lexicalScopeStack, r *goTypeResolver) string {
	if vs == nil {
		return ""
	}
	if vs.Type != nil {
		return resolvedTypeName(vs.Type)
	}
	if i < len(vs.Values) {
		return typeNameFromExpr(vs.Values[i], st, r)
	}
	if len(vs.Values) == 1 && i < len(vs.Names) {
		if call, ok := unwrapParenExpr(vs.Values[0]).(*ast.CallExpr); ok {
			types := r.resultTypeNames(call, st)
			if i < len(types) {
				return types[i]
			}
		}
	}
	return ""
}

// typeNameFromExpr resolves a value expression to the type name of the value it
// produces when that is knowable from local syntax or bindings.
func typeNameFromExpr(expr ast.Expr, st *lexicalScopeStack, r *goTypeResolver) string {
	switch e := unwrapParenExpr(expr).(type) {
	case *ast.CompositeLit:
		return resolvedTypeName(e.Type)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return typeNameFromExpr(e.X, st, r)
		}
	case *ast.Ident:
		if st != nil {
			return st.lookupTypeName(e.Name)
		}
	case *ast.StarExpr:
		return typeNameFromExpr(e.X, st, r)
	case *ast.CallExpr:
		// v := makeWidget() must resolve v to the returned widget type so
		// v.tr(...) is matched even though the declaration is indirect.
		return r.resultTypeName(e, st)
	}
	return ""
}

// exprTypeName resolves the static type name of an expression from local
// declarations, struct field declarations and package-level type information.
func exprTypeName(expr ast.Expr, st *lexicalScopeStack, r *goTypeResolver) string {
	switch e := unwrapParenExpr(expr).(type) {
	case *ast.Ident:
		if st == nil {
			return ""
		}
		return st.lookupTypeName(e.Name)
	case *ast.SelectorExpr:
		base := exprTypeName(e.X, st, r)
		if base == "" || r == nil {
			return ""
		}
		if fields, ok := r.typeFields[r.resolveAlias(base)]; ok {
			return fields[e.Sel.Name]
		}
		return ""
	case *ast.CompositeLit:
		return resolvedTypeName(e.Type)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return exprTypeName(e.X, st, r)
		}
	case *ast.StarExpr:
		return exprTypeName(e.X, st, r)
	case *ast.CallExpr:
		return r.resultTypeName(e, st)
	}
	return ""
}

// receiverMethodTranslates reports whether method on expr's static receiver
// type forwards its argument to i18n. Resolving the exact (type, method) pair
// keeps a translating tr from making an unrelated locText look translating.
func receiverMethodTranslates(expr ast.Expr, method string, st *lexicalScopeStack, r *goTypeResolver, translating map[string]map[string]bool) bool {
	tn := exprTypeName(expr, st, r)
	if tn == "" {
		// Fall back to the literal receiver shape for values whose declaration
		// is not visible (e.g. globals declared in an excluded build context).
		switch e := unwrapParenExpr(expr).(type) {
		case *ast.Ident:
			return e.Name == "a" || e.Name == "app"
		}
		return false
	}
	if r != nil {
		tn = r.resolveAlias(tn)
	}
	if methods, ok := translating[tn]; ok {
		if v, ok := methods[method]; ok {
			return v
		}
	}
	return false
}

// collectTranslatingMethods maps each receiver type to the tr/trPlayer/locText
// method names whose bodies forward to i18n.T.
func collectTranslatingMethods(file *ast.File, pkgBindings map[string]pkgBindingDecl, pkgStack *lexicalScopeStack) map[string]map[string]bool {
	out := map[string]map[string]bool{
		"app": {"tr": true, "trPlayer": true, "locText": true},
	}
	addDecl := func(decl *ast.FuncDecl, alias string) {
		if decl == nil || decl.Name == nil || decl.Recv == nil || decl.Body == nil {
			return
		}
		switch decl.Name.Name {
		case "tr", "trPlayer", "locText":
		default:
			return
		}
		tn := receiverTypeName(decl.Recv)
		if tn == "" {
			return
		}
		methods := out[tn]
		if methods == nil {
			methods = make(map[string]bool)
			out[tn] = methods
		}
		synth := &ast.FuncLit{Type: decl.Type, Body: decl.Body}
		translates := callsI18nTInScope(synth, pkgStack, alias)
		if tn == "app" {
			// The conventional app receiver's tr/trPlayer/locText contract is
			// translation even when a synthetic fixture defines a passthrough
			// method, matching the long-standing app-type fallback.
			translates = true
		}
		methods[decl.Name.Name] = translates
	}
	if file != nil {
		for _, decl := range file.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok {
				addDecl(fd, fileI18nAlias(file))
			}
		}
	}
	for _, decl := range pkgBindings {
		if decl.funcDecl != nil && decl.funcDecl.Recv != nil {
			addDecl(decl.funcDecl, decl.i18nAlias)
		}
	}
	return out
}

// collectPackageTypeFields gathers struct field type names from package
// bindings and the current file.
func collectPackageTypeFields(file *ast.File, pkgBindings map[string]pkgBindingDecl) map[string]map[string]string {
	out := make(map[string]map[string]string)
	for name, decl := range pkgBindings {
		if len(decl.fields) > 0 {
			cp := make(map[string]string, len(decl.fields))
			for k, v := range decl.fields {
				cp[k] = v
			}
			out[name] = cp
		}
	}
	if file != nil {
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name == nil {
					continue
				}
				if st, ok := ts.Type.(*ast.StructType); ok {
					if fields := structFieldTypeNames(st); len(fields) > 0 {
						out[ts.Name.Name] = fields
					}
				}
			}
		}
	}
	return out
}

// scanSubsetEnv is everything a file scan reads from a build-tag subset's
// package scope: resolved package bindings, package types, and the translating
// method table. Two subsets whose environment resolves every name a file can
// look up identically produce identical scan results, so the expensive
// symbolic walk can be reused across them.
type scanSubsetEnv struct {
	resolved    map[string]resolvedStringBinding
	typeFields  map[string]map[string]string
	funcs       map[string]*ast.FuncType
	methods     map[string]map[string]*ast.FuncType
	aliases     map[string]string
	translating map[string]map[string]bool
	// methodIdents covers every name a package tr/trPlayer/locText method body
	// references: collectTranslatingMethods analyzes those bodies per file, so
	// their package-scope lookups are subset-dependent too.
	methodIdents map[string]struct{}
	// typeRefs maps a reachable name to every type name its declaration can
	// lead selector and method resolution to: struct fields (named, embedded,
	// and through pointers/slices/arrays/maps/channels), function and method
	// signatures, and alias targets. The per-file cache signature closes over
	// these edges so facts about types reached transitively through fields are
	// part of the key, not just facts about names the file spells out.
	typeRefs map[string][]string
	// factDigest holds one precomputed digest of the package facts above per
	// name, so each file's signature only hashes the names in its closure.
	factDigest map[string]uint64
}

func newScanSubsetEnv(pkgBindings map[string]pkgBindingDecl, pkgRoot *lexicalScopeStack) *scanSubsetEnv {
	typeFields := collectPackageTypeFields(nil, pkgBindings)
	resolver := newGoTypeResolver(nil, pkgBindings, typeFields)
	env := &scanSubsetEnv{
		resolved:     pkgRoot.scopes[0].frame.bindings,
		typeFields:   typeFields,
		funcs:        resolver.funcs,
		methods:      resolver.methods,
		aliases:      resolver.aliases,
		translating:  collectTranslatingMethods(nil, pkgBindings, pkgRoot),
		methodIdents: make(map[string]struct{}),
	}
	for _, decl := range pkgBindings {
		fd := decl.funcDecl
		if fd == nil || fd.Recv == nil || fd.Body == nil || fd.Name == nil || receiverTypeName(fd.Recv) == "" {
			continue
		}
		switch fd.Name.Name {
		case "tr", "trPlayer", "locText":
		default:
			continue
		}
		if decl.i18nAlias != "" {
			env.methodIdents[decl.i18nAlias] = struct{}{}
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				env.methodIdents[id.Name] = struct{}{}
			}
			return true
		})
	}
	env.buildSignatureIndex(pkgBindings)
	return env
}

// buildSignatureIndex precomputes, once per build subset, the type-reference
// edges and per-name fact digests the per-file cache signature hashes.
func (e *scanSubsetEnv) buildSignatureIndex(pkgBindings map[string]pkgBindingDecl) {
	e.typeRefs = make(map[string][]string, len(pkgBindings))
	addRefs := func(name string, expr ast.Expr) {
		if name == "" || expr == nil {
			return
		}
		seen := make(map[string]struct{})
		ast.Inspect(expr, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok || id.Name == "" || id.Name == "_" {
				return true
			}
			if _, dup := seen[id.Name]; dup {
				return true
			}
			seen[id.Name] = struct{}{}
			e.typeRefs[name] = append(e.typeRefs[name], id.Name)
			return true
		})
	}
	// Declared types and struct fields. A struct's type expression carries its
	// embedded field types and the element types of pointer, slice, array, map
	// and channel fields, which the scan's string-valued field map drops.
	for name, decl := range pkgBindings {
		addRefs(name, decl.typeExpr)
	}
	// Function and method signatures: a call result's type decides how
	// `makeWidget().tr(...)` resolves, so its declaration is reachable too.
	for name, ft := range e.funcs {
		addRefs(name, ft)
	}
	for recv, methods := range e.methods {
		for _, ft := range methods {
			addRefs(recv, ft)
		}
	}
	for name, fields := range e.typeFields {
		for _, tn := range fields {
			if tn != "" {
				e.typeRefs[name] = append(e.typeRefs[name], tn)
			}
		}
	}
	for name, target := range e.aliases {
		if target != "" {
			e.typeRefs[name] = append(e.typeRefs[name], target)
		}
	}

	names := make(map[string]struct{}, len(e.resolved))
	for name := range e.resolved {
		names[name] = struct{}{}
	}
	for name := range e.typeFields {
		names[name] = struct{}{}
	}
	for name := range e.funcs {
		names[name] = struct{}{}
	}
	for name := range e.methods {
		names[name] = struct{}{}
	}
	for name := range e.translating {
		names[name] = struct{}{}
	}
	for name := range e.aliases {
		names[name] = struct{}{}
	}
	e.factDigest = make(map[string]uint64, len(names))
	for name := range names {
		e.factDigest[name] = e.nameFactDigest(name)
	}
}

// nameFactDigest hashes every package-scope fact the file scan can observe for
// one name: its resolved constant/wrapper binding, struct fields, function and
// method signatures, translating methods, and alias target.
func (e *scanSubsetEnv) nameFactDigest(name string) uint64 {
	h := fnv.New64a()
	var scratch [8]byte
	writeStr := func(s string) {
		_, _ = h.Write([]byte(s))
		scratch[0] = 0x1f
		_, _ = h.Write(scratch[:1])
	}
	writeBool := func(b bool) {
		if b {
			scratch[0] = 1
		} else {
			scratch[0] = 0
		}
		_, _ = h.Write(scratch[:1])
	}
	writeFuncType := func(ft *ast.FuncType) {
		writeStr(fmt.Sprintf("%p", ft))
	}
	if b, ok := e.resolved[name]; ok {
		writeBool(true)
		for _, v := range b.vals {
			writeStr(v)
		}
		writeBool(b.isWrapper)
	}
	if fields, ok := e.typeFields[name]; ok {
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		writeStr("fields")
		for _, k := range keys {
			writeStr(k)
			writeStr(fields[k])
		}
	}
	if ft, ok := e.funcs[name]; ok {
		writeStr("func")
		writeFuncType(ft)
	}
	if methods, ok := e.methods[name]; ok {
		keys := make([]string, 0, len(methods))
		for k := range methods {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		writeStr("methods")
		for _, k := range keys {
			writeStr(k)
			writeFuncType(methods[k])
		}
	}
	if m, ok := e.translating[name]; ok {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		writeStr("translating")
		for _, k := range keys {
			writeStr(k)
			writeBool(m[k])
		}
	}
	if target, ok := e.aliases[name]; ok {
		writeStr("alias")
		writeStr(target)
	}
	return h.Sum64()
}

// signature hashes every package-scope fact the file scan can observe. Names
// are the file's identifiers (a superset of the names its walk looks up) plus
// the translator helpers, then everything reachable from them through struct
// fields, method/function result types and alias chains. Facts about a type
// reached only through a struct field therefore key the cache too, so a build
// subset where that field's type translates cannot reuse another subset's scan.
func (e *scanSubsetEnv) signature(idents map[string]struct{}) uint64 {
	nameSet := make(map[string]struct{}, len(idents)+len(e.methodIdents)+4)
	for name := range idents {
		nameSet[name] = struct{}{}
	}
	for name := range e.methodIdents {
		nameSet[name] = struct{}{}
	}
	for _, name := range [...]string{"tr", "tLang", "trHint"} {
		nameSet[name] = struct{}{}
	}
	pending := make([]string, 0, len(nameSet))
	for name := range nameSet {
		pending = append(pending, name)
	}
	for len(pending) > 0 {
		name := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, ref := range e.typeRefs[name] {
			if _, seen := nameSet[ref]; seen {
				continue
			}
			nameSet[ref] = struct{}{}
			pending = append(pending, ref)
		}
	}
	names := make([]string, 0, len(nameSet))
	for name := range nameSet {
		names = append(names, name)
	}
	sort.Strings(names)

	h := fnv.New64a()
	var scratch [16]byte
	for _, name := range names {
		_, _ = h.Write([]byte(name))
		scratch[0] = 0x1f
		_, _ = h.Write(scratch[:1])
		binary.LittleEndian.PutUint64(scratch[:8], e.factDigest[name])
		_, _ = h.Write(scratch[:8])
	}
	return h.Sum64()
}

func scanTranslationKeysInFile(
	fset *token.FileSet,
	file *ast.File,
	relPath string,
	pkgBindings map[string]pkgBindingDecl,
) (map[string][]string, int, []string) {
	found, callLocs, errs := scanTranslationKeysInFileInternal(fset, file, relPath, pkgBindings, nil)
	return found, len(callLocs), errs
}

// pkgRoot carries package bindings already resolved by an enclosing package
// scan, so each file does not re-run resolvePkgBindings over the whole package.
func scanTranslationKeysInFileInternal(
	fset *token.FileSet,
	file *ast.File,
	relPath string,
	pkgBindings map[string]pkgBindingDecl,
	pkgRoot *lexicalScopeStack,
) (map[string][]string, map[string]struct{}, []string) {
	i18nAlias := fileI18nAlias(file)
	conventionalOnly := i18nAlias == ""

	found := make(map[string][]string)
	seenCallLocs := make(map[string]struct{})
	var scanErrs []string
	recordScanErr := func(pos token.Pos, msg string) {
		full := fmt.Sprintf("%s:%d: %s", relPath, fset.Position(pos).Line, msg)
		if !slices.Contains(scanErrs, full) {
			scanErrs = append(scanErrs, full)
		}
	}

	var baseStack *lexicalScopeStack
	if pkgRoot != nil {
		// Clone the resolved package scope so this file's writes never leak
		// into a sibling file's analysis. Captured declarations are tracked per
		// file scan; sharing pkgRoot's map would let concurrent file scans write
		// it.
		baseStack = pkgRoot.clone()
		baseStack.capturedDecls = make(map[int64]bool)
	} else {
		baseStack = newLexicalScopeStack(pkgBindings)
	}
	typeResolver := newGoTypeResolver(file, pkgBindings, collectPackageTypeFields(file, pkgBindings))
	// Record file-level var/const/func/type declarations into the file scope before walking bodies.
	baseStack.push()
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name != nil && d.Name.Name != "_" && d.Name.Name != "init" {
				b := resolvedStringBinding{}
				if baseStack.isWrapper(d.Name.Name) {
					b.isWrapper = true
				}
				baseStack.defineResolved(d.Name.Name, b)
			}
		case *ast.GenDecl:
			switch d.Tok {
			case token.CONST:
				baseStack.defineConstSpecs(d.Specs)
			case token.TYPE:
				for _, spec := range d.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil {
						baseStack.defineResolved(ts.Name.Name, resolvedStringBinding{})
					}
				}
			case token.VAR:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					resolved := make([]resolvedStringBinding, len(vs.Names))
					for i := range vs.Names {
						resolved[i].typeName = typeNameFromValueSpec(vs, i, baseStack, typeResolver)
						if i < len(vs.Values) {
							rhs := unwrapParenExpr(vs.Values[i])
							vals, errVal := evalConstStringScope(rhs, baseStack, 0)
							if errVal == nil && len(vals) > 0 {
								resolved[i].vals = vals
							}
							if lit, ok := rhs.(*ast.FuncLit); ok {
								resolved[i].funcLits = []*ast.FuncLit{lit}
							} else if id, ok := rhs.(*ast.Ident); ok {
								if lits := baseStack.lookupFuncLits(id.Name); len(lits) > 0 {
									resolved[i].funcLits = cloneFuncLitSlice(lits)
								}
							}
							if isTranslatorExprInScope(rhs, baseStack, i18nAlias, conventionalOnly) {
								resolved[i].isWrapper = true
							}
						}
					}
					for i, name := range vs.Names {
						baseStack.defineResolved(name.Name, resolved[i])
					}
				}
			}
		}
	}

	translatingMethods := collectTranslatingMethods(file, pkgBindings, baseStack)

	type cfTarget struct {
		label      string
		isLoop     bool
		scopeDepth int
		breakExits []*pathStateSet
		contExits  []*pathStateSet
	}
	var cfTargets []*cfTarget
	var pendingLabel string
	var labelEntries map[string]*pathStateSet
	var labelDepth map[string]int
	var visitedLabels map[string]bool
	var backwardGotoChanged bool
	var relevantVars map[string]bool
	callingFuncLits := make(map[*ast.FuncLit]bool)
	funcLitDefs := make(map[*ast.FuncLit]*pathStateSet)
	deferSiteIDs := make(map[*ast.DeferStmt]int64)
	var deferSiteSeq int64
	deferSiteIDFor := func(n *ast.DeferStmt) int64 {
		if id, ok := deferSiteIDs[n]; ok {
			return id
		}
		deferSiteSeq++
		deferSiteIDs[n] = deferSiteSeq
		return deferSiteSeq
	}
	var labelPos map[string]token.Pos
	propagateSync := true
	shouldTrackVal := func(name string) bool {
		return relevantVars == nil || relevantVars[name]
	}
	// deferArgBinding snapshots one deferred call argument's value on a path at
	// registration time. String/function values are frozen; a map argument keeps
	// its identity so the exit replay observes writes made through aliases after
	// registration.
	deferArgBinding := func(expr ast.Expr, p *lexicalScopeStack) deferredArgValue {
		expr = unwrapParenExpr(expr)
		var ev deferredArgValue
		if vals, err := evalConstStringScope(expr, p, 0); err == nil {
			ev.vals = cloneStringSlice(vals)
		}
		switch e := expr.(type) {
		case *ast.FuncLit:
			ev.funcLits = []*ast.FuncLit{e}
		case *ast.Ident:
			ev.argName = e.Name
			if lits := p.lookupFuncLits(e.Name); len(lits) > 0 {
				ev.funcLits = cloneFuncLitSlice(lits)
			}
			if entry, ok := p.lookupBindingEntry(e.Name); ok {
				ev.mapID = entry.mapID
				ev.frags = cloneFragmentEntries(entry.frags)
				ev.dictTargets = cloneStringSlice(entry.dictTargets)
				ev.isWrapper = entry.isWrapper
			}
		}
		if isTranslatorExprInScope(expr, p, i18nAlias, conventionalOnly) {
			ev.isWrapper = true
		}
		return ev
	}
	var walkNode func(n ast.Node, st *pathStateSet)
	var walkFuncBody func(body *ast.BlockStmt, entry *pathStateSet) *pathStateSet
	var walkFuncLitCall func(fnLit *ast.FuncLit, args []ast.Expr, callState *pathStateSet, propagate bool) *pathStateSet
	var walkFuncLitCallFrom func(fnLit *ast.FuncLit, args []ast.Expr, argVals []deferredArgValue, argEnv *lexicalScopeStack, callState *pathStateSet, propagate bool, defStateOverride *pathStateSet) *pathStateSet
	// funcReturns accumulates the exit states of explicit `return` statements
	// in the function body currently being walked, so a returned closure still
	// reports its captured writes to the caller.
	var funcReturns *pathStateSet
	recordFuncLitDef := func(fnLit *ast.FuncLit, st *pathStateSet) {
		if fnLit == nil || st == nil || !st.reachable() {
			return
		}
		// Capture the lexical environment at the definition site (frames are
		// shared copy-on-write) so a call from a block that shadows a captured
		// name still resolves the captured declaration.
		funcLitDefs[fnLit] = st.clone()
		// Only declarations the closure actually mentions need to survive their
		// lexical frame; register them so scope exit retains their final value.
		if len(st.paths) == 0 {
			return
		}
		captured := st.paths[0].capturedDecls
		if captured == nil {
			return
		}
		used := make(map[string]bool)
		ast.Inspect(fnLit.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name != "_" {
				used[id.Name] = true
			}
			return true
		})
		for _, p := range st.paths {
			for _, sc := range p.scopes {
				for declID, e := range sc.frame.declBindingsByID() {
					if used[e.name] {
						captured[declID] = true
					}
				}
			}
		}
	}
	// refreshCapturedValues carries the caller's current values into a
	// closure's saved definition environment, matching bindings by declaration
	// identity rather than by name. propagatable collects the captured
	// declaration identities for projectCapturedState; it is a slice because
	// declaration IDs are unique per frame and a map per closure call dwarfed
	// the analysis itself.
	refreshCapturedValues := func(defPath, callPath *lexicalScopeStack, propagatable *[]int64) {
		// Resolve the caller's value for each captured declaration on demand.
		// Materializing every visible declaration first would build a map of the
		// whole file scope (hundreds of entries) for every closure call.
		callerValue := func(declID int64) (resolvedStringBinding, bool) {
			if b, ok := callPath.lookupByDeclID(declID); ok {
				return b, true
			}
			b, ok := callPath.escaped[declID]
			return b, ok
		}
		for i := range defPath.scopes {
			for declID, e := range defPath.scopes[i].frame.declBindingsByID() {
				cur, ok := callerValue(declID)
				if !ok {
					continue
				}
				cur.typeName = e.binding.typeName
				*propagatable = append(*propagatable, declID)
				// The definition frame is copy-on-write. Writing an unchanged
				// value would copy the whole frame (the file scope holds every
				// file-level declaration) for nothing.
				if bindingEqual(e.binding, cur) && bindingMetadataEqual(e.binding, cur) {
					continue
				}
				defPath.ensureWritable(i)[e.name] = cur
			}
		}
	}
	// bestMatchingDefPath picks the definition-site path that belongs to the
	// same caller path. Correlated caller paths must never be crossed with
	// unrelated definition paths, which would synthesize impossible values.
	bestMatchingDefPath := func(candidates []*lexicalScopeStack, callPath *lexicalScopeStack) *lexicalScopeStack {
		if len(candidates) == 0 {
			return nil
		}
		if len(candidates) == 1 {
			return candidates[0]
		}
		callVals := make(map[int64][]string)
		for i := len(callPath.scopes) - 1; i >= 0; i-- {
			for declID, e := range callPath.scopes[i].frame.declBindingsByID() {
				if _, exists := callVals[declID]; !exists {
					callVals[declID] = e.binding.vals
				}
			}
		}
		for id, b := range callPath.escaped {
			if _, exists := callVals[id]; !exists {
				callVals[id] = b.vals
			}
		}
		best := candidates[0]
		bestScore := -1
		for _, cand := range candidates {
			score := 0
			for _, sc := range cand.scopes {
				for declID, e := range sc.frame.declBindingsByID() {
					cv, ok := callVals[declID]
					if !ok || len(cv) != len(e.binding.vals) {
						continue
					}
					equalSet := true
					for _, v := range e.binding.vals {
						if !slices.Contains(cv, v) {
							equalSet = false
							break
						}
					}
					if equalSet {
						score++
					}
				}
			}
			if score > bestScore {
				bestScore = score
				best = cand
			}
		}
		return best
	}
	// projectCapturedState writes the values observed at one closure exit path
	// back into the single matching caller path, preserving the caller's
	// branch correlation instead of unioning values across unrelated paths.
	projectCapturedState := func(callPath, exitPath *lexicalScopeStack, propagatable []int64) {
		if exitPath == nil || !exitPath.reachable || len(propagatable) == 0 {
			return
		}
		for _, declID := range propagatable {
			eb, ok := exitPath.lookupByDeclID(declID)
			if !ok {
				continue
			}
			placed := false
			for i := len(callPath.scopes) - 1; i >= 0; i-- {
				e, ok := callPath.scopes[i].frame.declBindingsByID()[declID]
				if !ok {
					continue
				}
				placed = true
				nb := eb
				nb.declID = declID
				nb.typeName = e.binding.typeName
				if bindingEqual(e.binding, nb) && bindingMetadataEqual(e.binding, nb) {
					break
				}
				callPath.ensureWritable(i)[e.name] = nb
				break
			}
			if placed {
				continue
			}
			// Captured declarations no longer visible in the caller keep their
			// latest value for closures that escape the block.
			if callPath.escaped == nil {
				callPath.escaped = make(map[int64]resolvedStringBinding)
			}
			eb.declID = declID
			callPath.escaped[declID] = eb
		}
		// Writes through an alias of a shared map are visible to the caller.
		for id, entries := range exitPath.mapWrites {
			if callPath.hasMapID(id) || callPath.mapWrites[id] != nil {
				callPath.appendMapWrite(id, entries)
			}
		}
	}
	var runDeferredAtExit func(exit *pathStateSet)
	runDeferredAtExit = func(exit *pathStateSet) {
		if exit == nil || !exit.reachable() {
			return
		}
		var out []*lexicalScopeStack
		for _, p := range exit.paths {
			if p == nil || !p.reachable {
				continue
			}
			defers := cloneDeferredUses(p.defers)
			p.defers = nil
			variants := []*lexicalScopeStack{p}
			// Deferred calls execute last-in-first-out, and a write made by a
			// later-registered defer is visible to the earlier-registered ones
			// that run after it.
			for i := len(defers) - 1; i >= 0 && len(variants) > 0; i-- {
				rec := defers[i]
				var next []*lexicalScopeStack
				for _, v := range variants {
					v.defers = nil
					cs := &pathStateSet{depth: len(v.scopes), paths: []*lexicalScopeStack{v}, overflow: exit.overflow}
					for _, lit := range rec.lits {
						ds := rec.defState
						if ds == nil {
							ds = funcLitDefs[lit]
						}
						walkFuncLitCallFrom(lit, rec.args, rec.argVals, rec.argEnv, cs, true, ds)
					}
					next = append(next, cs.paths...)
				}
				variants = next
			}
			out = append(out, variants...)
		}
		exit.paths = nil
		for _, p := range out {
			exit.addPath(p)
		}
	}

	consumeLabel := func() string {
		lbl := pendingLabel
		pendingLabel = ""
		return lbl
	}
	containsPendingGotoLabel := func(node ast.Node) bool {
		if len(labelEntries) == 0 || node == nil {
			return false
		}
		foundLabel := false
		ast.Inspect(node, func(n ast.Node) bool {
			if foundLabel {
				return false
			}
			if _, isLit := n.(*ast.FuncLit); isLit {
				return false
			}
			if ls, ok := n.(*ast.LabeledStmt); ok {
				if inc := labelEntries[ls.Label.Name]; inc != nil && inc.reachable() {
					foundLabel = true
					return false
				}
			}
			return true
		})
		return foundLabel
	}
	findTarget := func(label string, loopsOnly bool) *cfTarget {
		for i := len(cfTargets) - 1; i >= 0; i-- {
			t := cfTargets[i]
			if loopsOnly && !t.isLoop {
				continue
			}
			if label != "" {
				if t.label == label {
					return t
				}
				continue
			}
			return t
		}
		return nil
	}
	checkOverflow := func(pos token.Pos, ps *pathStateSet) {
		if ps != nil && ps.overflow {
			recordScanErr(pos, fmt.Sprintf("translation value tracking exceeded %d path states", maxTrackedPathStates))
		}
	}

	const maxLoopPasses = 32
	const maxGotoPasses = 16

	walkFuncBody = func(body *ast.BlockStmt, entry *pathStateSet) *pathStateSet {
		if body == nil || !entry.reachable() {
			return nil
		}
		savedTargets := cfTargets
		savedLabel := pendingLabel
		savedEntries := labelEntries
		savedDepth := labelDepth
		savedVisited := visitedLabels
		savedChanged := backwardGotoChanged
		savedPos := labelPos
		savedReturns := funcReturns

		cfTargets = nil
		pendingLabel = ""
		labelEntries = make(map[string]*pathStateSet)
		labelDepth = make(map[string]int)
		funcReturns = &pathStateSet{depth: entry.depth}
		// Pre-collect label positions so a backward goto can force another pass
		// even when Pass 0 skipped the label as unreachable.
		labelPos = make(map[string]token.Pos)
		ast.Inspect(body, func(n ast.Node) bool {
			if _, isLit := n.(*ast.FuncLit); isLit {
				return false
			}
			if ls, ok := n.(*ast.LabeledStmt); ok {
				labelPos[ls.Label.Name] = ls.Label.Pos()
			}
			return true
		})

		var final *pathStateSet
		for pass := 0; pass < maxGotoPasses; pass++ {
			visitedLabels = make(map[string]bool)
			backwardGotoChanged = false
			passState := entry.clone()
			// A function invocation starts with an empty defer stack: defers
			// registered by the caller run in the caller, never inside a nested
			// function literal called from this body.
			for _, p := range passState.paths {
				p.defers = nil
			}
			// Walk the statements in the function frame (parameters and
			// top-level body declarations share one Go scope) so deferred
			// closures evaluated at exit can still see body locals.
			for _, stmt := range body.List {
				if !passState.reachable() && !containsPendingGotoLabel(stmt) {
					continue
				}
				walkNode(stmt, passState)
			}
			checkOverflow(body.Pos(), passState)
			final = passState
			if !backwardGotoChanged {
				break
			}
			if pass == maxGotoPasses-1 {
				recordScanErr(body.Pos(), fmt.Sprintf("goto fixed-point exceeded %d passes", maxGotoPasses))
			}
		}
		// Deferred closures run at function exit, so evaluate their bodies
		// against the exit state rather than the registration-time values.
		runDeferredAtExit(final)

		exitState := final
		if funcReturns != nil && funcReturns.reachable() {
			// Explicit returns join fallthrough as function exits so their
			// captured writes reach the caller and their defers already ran.
			merged := &pathStateSet{depth: final.depth}
			merged.mergeBranches(final, funcReturns)
			exitState = merged
		}

		cfTargets = savedTargets
		pendingLabel = savedLabel
		labelEntries = savedEntries
		labelDepth = savedDepth
		visitedLabels = savedVisited
		backwardGotoChanged = savedChanged
		labelPos = savedPos
		funcReturns = savedReturns
		return exitState
	}

	walkFuncLitCallFrom = func(fnLit *ast.FuncLit, args []ast.Expr, argVals []deferredArgValue, argEnv *lexicalScopeStack, callState *pathStateSet, propagate bool, defStateOverride *pathStateSet) *pathStateSet {
		if fnLit == nil || fnLit.Body == nil || callState == nil || !callState.reachable() {
			return nil
		}
		if callingFuncLits[fnLit] {
			return nil
		}
		callingFuncLits[fnLit] = true
		defer delete(callingFuncLits, fnLit)

		var paramNames []string
		paramWrapperType := make(map[string]bool)
		paramTypeNames := make(map[string]string)
		if fnLit.Type != nil && fnLit.Type.Params != nil {
			for _, f := range fnLit.Type.Params.List {
				_, isFuncType := f.Type.(*ast.FuncType)
				for _, nm := range f.Names {
					paramNames = append(paramNames, nm.Name)
					if isFuncType && (nm.Name == "tr" || nm.Name == "tLang" || nm.Name == "trHint") {
						paramWrapperType[nm.Name] = true
					}
					if tn := resolvedTypeName(f.Type); tn != "" {
						paramTypeNames[nm.Name] = tn
					}
				}
			}
		}
		var resultNames []string
		if fnLit.Type != nil && fnLit.Type.Results != nil {
			for _, f := range fnLit.Type.Results.List {
				for _, nm := range f.Names {
					resultNames = append(resultNames, nm.Name)
				}
			}
		}

		bindParams := func(path, argBase *lexicalScopeStack) {
			for i, nm := range paramNames {
				b := resolvedStringBinding{typeName: paramTypeNames[nm]}
				if i < len(argVals) {
					// Defer replay binds the values saved at registration: the
					// argument expressions may have seen later mutations, but a
					// deferred call receives the values evaluated when it was
					// registered. Maps keep only their identity here; the
					// duplicate scanner re-reads their contents from the exit
					// state through mapWrites.
					ev := argVals[i]
					if shouldTrackVal(nm) {
						b.vals = cloneStringSlice(ev.vals)
					}
					b.funcLits = cloneFuncLitSlice(ev.funcLits)
					b.mapID = ev.mapID
					b.frags = cloneFragmentEntries(ev.frags)
					b.dictTargets = cloneStringSlice(ev.dictTargets)
					b.isWrapper = ev.isWrapper
				} else if i < len(args) {
					argExpr := unwrapParenExpr(args[i])
					if shouldTrackVal(nm) {
						vals, errVal := evalConstStringScope(argExpr, argBase, 0)
						if errVal == nil && len(vals) > 0 {
							b.vals = vals
						}
					}
					if lit, ok := argExpr.(*ast.FuncLit); ok {
						b.funcLits = []*ast.FuncLit{lit}
					} else if id, ok := argExpr.(*ast.Ident); ok {
						if lits := argBase.lookupFuncLits(id.Name); len(lits) > 0 {
							b.funcLits = cloneFuncLitSlice(lits)
						}
						if entry, ok := argBase.lookupBindingEntry(id.Name); ok {
							b.mapID = entry.mapID
							b.frags = cloneFragmentEntries(entry.frags)
							b.dictTargets = cloneStringSlice(entry.dictTargets)
						}
					}
					if isTranslatorExprInScope(argExpr, argBase, i18nAlias, conventionalOnly) {
						b.isWrapper = true
					}
				}
				if paramWrapperType[nm] {
					b.isWrapper = true
				}
				path.defineResolved(nm, b)
			}
			for _, nm := range resultNames {
				path.defineResolved(nm, resolvedStringBinding{})
			}
		}

		defState := defStateOverride
		if defState == nil {
			defState = funcLitDefs[fnLit]
		}
		out := &pathStateSet{depth: callState.depth, overflow: callState.overflow}
		var exits []*pathStateSet
		// Invoke the closure once per caller path, paired with the definition
		// path that belongs to it, so correlated caller paths never form
		// cross-products with unrelated definition paths.
		for _, cp := range callState.paths {
			if cp == nil || !cp.reachable {
				continue
			}
			propagatable := make([]int64, 0, 8)
			var np *lexicalScopeStack
			if defState != nil && defState.reachable() {
				if dp := bestMatchingDefPath(defState.paths, cp); dp != nil {
					np = dp.clone()
				}
			}
			if np == nil {
				np = cp.clone()
			}
			refreshCapturedValues(np, cp, &propagatable)
			np.pushAt(fnLit.Body.Pos())
			argBase := argEnv
			if argBase == nil {
				argBase = cp
			}
			bindParams(np, argBase)
			entry := &pathStateSet{depth: callState.depth, overflow: callState.overflow}
			entry.addPath(np)
			if !entry.reachable() {
				continue
			}
			entry.depth = len(entry.paths[0].scopes)
			checkOverflow(fnLit.Pos(), entry)
			exit := walkFuncBody(fnLit.Body, entry)
			if exit != nil {
				exits = append(exits, exit)
			}
			if !propagate {
				continue
			}
			variants := 0
			if exit != nil && exit.reachable() {
				for _, ep := range exit.paths {
					if ep == nil || !ep.reachable {
						continue
					}
					nc := cp.clone()
					projectCapturedState(nc, ep, propagatable)
					out.addPath(nc)
					variants++
				}
			}
			if variants == 0 {
				// A closure whose exit was not observable still returns to the
				// caller in this may-analysis.
				out.addPath(cp.clone())
			}
		}
		if propagate {
			callState.paths = out.paths
			if out.overflow {
				callState.overflow = true
			}
		}
		merged := &pathStateSet{depth: callState.depth, overflow: callState.overflow}
		merged.mergeBranches(exits...)
		return merged
	}

	walkFuncLitCall = func(fnLit *ast.FuncLit, args []ast.Expr, callState *pathStateSet, propagate bool) *pathStateSet {
		return walkFuncLitCallFrom(fnLit, args, nil, nil, callState, propagate, nil)
	}

	walkNode = func(n ast.Node, st *pathStateSet) {
		if n == nil {
			return
		}
		if !st.reachable() {
			if !containsPendingGotoLabel(n) {
				return
			}
		}
		switch node := n.(type) {
		case *ast.File:
			for _, decl := range node.Decls {
				declState := st.clone()
				walkNode(decl, declState)
			}
		case *ast.LabeledStmt:
			lbl := node.Label.Name
			if visitedLabels != nil {
				visitedLabels[lbl] = true
			}
			if labelDepth != nil {
				labelDepth[lbl] = st.depth
				// A goto may have seeded this label before its lexical position
				// was known; normalize the recorded entry to the label's depth.
				if inc := labelEntries[lbl]; inc != nil && inc.depth != st.depth {
					labelEntries[lbl] = inc.cloneTrimmedOrPadded(st.depth)
				}
			}
			if labelEntries != nil {
				if inc := labelEntries[lbl]; inc != nil && inc.reachable() {
					adjusted := inc.cloneTrimmedOrPadded(st.depth)
					st.mergeBranches(st.clone(), adjusted)
					checkOverflow(node.Pos(), st)
				}
			}
			if !st.reachable() && !containsPendingGotoLabel(node.Stmt) {
				return
			}
			prevLabel := pendingLabel
			pendingLabel = lbl
			walkNode(node.Stmt, st)
			pendingLabel = prevLabel
		case *ast.FuncDecl:
			if node.Body == nil {
				return
			}
			fnState := st.clone()
			fnState.pushAt(node.Body.Pos())
			for _, p := range fnState.paths {
				bindFuncTypeParams(node.Type, node.Recv, func(nm string) {
					p.defineResolved(nm, resolvedStringBinding{})
				})
				if node.Recv != nil {
					for _, f := range node.Recv.List {
						tn := resolvedTypeName(f.Type)
						for _, nm := range f.Names {
							p.defineResolved(nm.Name, resolvedStringBinding{typeName: tn})
						}
					}
				}
				if node.Type != nil && node.Type.Params != nil {
					for _, f := range node.Type.Params.List {
						tn := resolvedTypeName(f.Type)
						for _, nm := range f.Names {
							b := resolvedStringBinding{typeName: tn}
							if _, isFuncType := f.Type.(*ast.FuncType); isFuncType && (nm.Name == "tr" || nm.Name == "tLang" || nm.Name == "trHint") {
								b.isWrapper = true
							}
							p.defineResolved(nm.Name, b)
						}
					}
				}
				if node.Type != nil && node.Type.Results != nil {
					for _, f := range node.Type.Results.List {
						for _, nm := range f.Names {
							p.defineResolved(nm.Name, resolvedStringBinding{})
						}
					}
				}
			}
			savedRelevant := relevantVars
			relevantVars = collectRelevantStringVars(node.Body, i18nAlias)
			walkFuncBody(node.Body, fnState)
			relevantVars = savedRelevant
		case *ast.FuncLit:
			// Anonymous uncalled FuncLit (e.g. callback passed inline, stored in a
			// struct/slice/map literal, or assigned to a package-level var) is
			// walked with live outer bindings.
			recordFuncLitDef(node, st)
			walkFuncLitCall(node, nil, st, false)
		case *ast.ReturnStmt:
			for _, r := range node.Results {
				walkNode(r, st)
				// If returning a locally bound closure variable (`return w`), walk it
				// with live bindings at the return point as a fallback.
				if id, ok := unwrapParenExpr(r).(*ast.Ident); ok {
					for _, p := range st.paths {
						for _, lit := range p.lookupFuncLits(id.Name) {
							walkFuncLitCall(lit, nil, newPathStateSet(p.clone()), false)
						}
					}
				}
			}
			// Deferred closures run on the return path with the values in scope
			// at the return statement.
			runDeferredAtExit(st)
			if funcReturns != nil && st.reachable() {
				funcReturns.mergeBranches(st.cloneTrimmedOrPadded(funcReturns.depth))
			}
			st.clear()
		case *ast.BranchStmt:
			if node.Tok == token.FALLTHROUGH {
				return
			}
			lbl := ""
			if node.Label != nil {
				lbl = node.Label.Name
			}
			switch node.Tok {
			case token.BREAK:
				if target := findTarget(lbl, false); target != nil && st.reachable() {
					target.breakExits = append(target.breakExits, st.cloneTrimmedOrPadded(target.scopeDepth))
				}
			case token.CONTINUE:
				if target := findTarget(lbl, true); target != nil && st.reachable() {
					target.contExits = append(target.contExits, st.cloneTrimmedOrPadded(target.scopeDepth))
				}
			case token.GOTO:
				if lbl != "" && labelEntries != nil && st.reachable() {
					incoming := st.clone()
					if d, known := labelDepth[lbl]; known {
						incoming = incoming.cloneTrimmedOrPadded(d)
					}
					existing := labelEntries[lbl]
					if existing == nil {
						existing = &pathStateSet{depth: incoming.depth}
						labelEntries[lbl] = existing
					}
					changed := existing.addAll(incoming)
					checkOverflow(node.Pos(), existing)
					backward := false
					if labelAt, known := labelPos[lbl]; known && labelAt.IsValid() && labelAt < node.Pos() {
						backward = true
					}
					if changed && (visitedLabels[lbl] || backward) {
						backwardGotoChanged = true
					}
				}
			}
			st.clear()
		case *ast.BlockStmt:
			st.pushAt(node.Pos())
			for _, stmt := range node.List {
				if !st.reachable() && !containsPendingGotoLabel(stmt) {
					continue
				}
				walkNode(stmt, st)
			}
			st.pop()
		case *ast.IfStmt:
			st.pushAt(node.Pos())
			if node.Init != nil {
				walkNode(node.Init, st)
			}
			if node.Cond != nil {
				walkNode(node.Cond, st)
			}
			thenState := st.clone()
			if node.Body != nil {
				walkNode(node.Body, thenState)
			}
			elseState := st.clone()
			if node.Else != nil {
				walkNode(node.Else, elseState)
			}
			st.mergeBranches(thenState, elseState)
			checkOverflow(node.Pos(), st)
			st.pop()
		case *ast.ForStmt:
			lbl := consumeLabel()
			st.pushAt(node.Pos())
			if node.Init != nil {
				walkNode(node.Init, st)
			}
			target := &cfTarget{label: lbl, isLoop: true, scopeDepth: st.depth}
			cfTargets = append(cfTargets, target)
			loopEntry := st.clone()
			for pass := 0; pass < maxLoopPasses; pass++ {
				prevEntry := loopEntry.clone()
				if node.Cond != nil {
					walkNode(node.Cond, loopEntry)
				}
				target.contExits = nil
				bodyState := loopEntry.clone()
				if node.Body != nil {
					walkNode(node.Body, bodyState)
				}
				backedges := make([]*pathStateSet, 0, 1+len(target.contExits))
				if bodyState.reachable() {
					backedges = append(backedges, bodyState)
				}
				backedges = append(backedges, target.contExits...)
				if len(backedges) > 0 {
					postState := &pathStateSet{depth: loopEntry.depth}
					postState.mergeBranches(backedges...)
					if node.Post != nil && postState.reachable() {
						walkNode(node.Post, postState)
					}
					if postState.reachable() {
						loopEntry.mergeBranches(loopEntry.clone(), postState)
						checkOverflow(node.Pos(), loopEntry)
					}
				}
				if loopEntry.equal(prevEntry) || loopEntry.overflow {
					break
				}
				if pass == maxLoopPasses-1 {
					recordScanErr(node.Pos(), fmt.Sprintf("loop fixed-point exceeded %d passes", maxLoopPasses))
				}
			}
			cfTargets = cfTargets[:len(cfTargets)-1]
			exits := make([]*pathStateSet, 0, 1+len(target.breakExits))
			if node.Cond != nil {
				exits = append(exits, loopEntry.clone())
			}
			exits = append(exits, target.breakExits...)
			st.mergeBranches(exits...)
			checkOverflow(node.Pos(), st)
			st.pop()
		case *ast.RangeStmt:
			lbl := consumeLabel()
			st.pushAt(node.Pos())
			if node.X != nil {
				walkNode(node.X, st)
			}
			target := &cfTarget{label: lbl, isLoop: true, scopeDepth: st.depth}
			cfTargets = append(cfTargets, target)
			loopEntry := st.clone()
			for pass := 0; pass < maxLoopPasses; pass++ {
				prevEntry := loopEntry.clone()
				target.contExits = nil
				bodyState := loopEntry.clone()
				keyTarget := unwrapParenExpr(node.Key)
				valTarget := unwrapParenExpr(node.Value)
				if node.Key != nil {
					if _, isIdent := keyTarget.(*ast.Ident); !isIdent {
						walkNode(node.Key, bodyState)
					}
				}
				if node.Value != nil {
					if _, isIdent := valTarget.(*ast.Ident); !isIdent {
						walkNode(node.Value, bodyState)
					}
				}
				if node.Tok == token.DEFINE {
					for _, p := range bodyState.paths {
						if id, ok := keyTarget.(*ast.Ident); ok {
							p.defineResolved(id.Name, resolvedStringBinding{})
						}
						if id, ok := valTarget.(*ast.Ident); ok {
							p.defineResolved(id.Name, resolvedStringBinding{})
						}
					}
					bodyState.dedup()
				} else if node.Tok == token.ASSIGN {
					for _, p := range bodyState.paths {
						if id, ok := keyTarget.(*ast.Ident); ok {
							p.assignResolved(id.Name, resolvedStringBinding{})
						}
						if id, ok := valTarget.(*ast.Ident); ok {
							p.assignResolved(id.Name, resolvedStringBinding{})
						}
					}
					bodyState.dedup()
				}
				if node.Body != nil {
					walkNode(node.Body, bodyState)
				}
				backedges := make([]*pathStateSet, 0, 1+len(target.contExits))
				if bodyState.reachable() {
					backedges = append(backedges, bodyState)
				}
				backedges = append(backedges, target.contExits...)
				if len(backedges) > 0 {
					mergedBack := &pathStateSet{depth: loopEntry.depth}
					mergedBack.mergeBranches(backedges...)
					if mergedBack.reachable() {
						loopEntry.mergeBranches(loopEntry.clone(), mergedBack)
						checkOverflow(node.Pos(), loopEntry)
					}
				}
				if loopEntry.equal(prevEntry) || loopEntry.overflow {
					break
				}
				if pass == maxLoopPasses-1 {
					recordScanErr(node.Pos(), fmt.Sprintf("range loop fixed-point exceeded %d passes", maxLoopPasses))
				}
			}
			cfTargets = cfTargets[:len(cfTargets)-1]
			exits := make([]*pathStateSet, 0, 1+len(target.breakExits))
			exits = append(exits, loopEntry.clone())
			exits = append(exits, target.breakExits...)
			st.mergeBranches(exits...)
			checkOverflow(node.Pos(), st)
			st.pop()
		case *ast.SwitchStmt:
			lbl := consumeLabel()
			st.pushAt(node.Pos())
			if node.Init != nil {
				walkNode(node.Init, st)
			}
			if node.Tag != nil {
				walkNode(node.Tag, st)
			}
			target := &cfTarget{label: lbl, isLoop: false, scopeDepth: st.depth}
			cfTargets = append(cfTargets, target)
			if node.Body != nil {
				var branches []*pathStateSet
				hasDefault := false
				var fallthroughState *pathStateSet
				for _, stmt := range node.Body.List {
					cc, ok := stmt.(*ast.CaseClause)
					if !ok {
						continue
					}
					if cc.List == nil {
						hasDefault = true
					}
					// Walk case expressions in switch-entry state only; fallthrough
					// enters the next case body directly without evaluating its List.
					br := st.clone()
					if br.reachable() {
						for _, e := range cc.List {
							walkNode(e, br)
						}
					}
					if fallthroughState != nil {
						br.mergeBranches(br.clone(), fallthroughState)
						checkOverflow(cc.Pos(), br)
						fallthroughState = nil
					}
					br.pushAt(cc.Pos())
					endsFallthrough := false
					for _, bstmt := range cc.Body {
						if !br.reachable() && !containsPendingGotoLabel(bstmt) {
							continue
						}
						walkNode(bstmt, br)
						if isFallthroughStmt(bstmt) {
							if br.reachable() {
								endsFallthrough = true
							}
							break
						}
					}
					br.pop()
					if endsFallthrough {
						fallthroughState = br
					} else {
						branches = append(branches, br)
					}
				}
				if fallthroughState != nil {
					branches = append(branches, fallthroughState)
				}
				if !hasDefault {
					branches = append(branches, st.clone())
				}
				branches = append(branches, target.breakExits...)
				st.mergeBranches(branches...)
				checkOverflow(node.Pos(), st)
			}
			cfTargets = cfTargets[:len(cfTargets)-1]
			st.pop()
		case *ast.TypeSwitchStmt:
			lbl := consumeLabel()
			st.pushAt(node.Pos())
			if node.Init != nil {
				walkNode(node.Init, st)
			}
			if node.Assign != nil {
				walkNode(node.Assign, st)
			}
			target := &cfTarget{label: lbl, isLoop: false, scopeDepth: st.depth}
			cfTargets = append(cfTargets, target)
			if node.Body != nil {
				var branches []*pathStateSet
				hasDefault := false
				for _, stmt := range node.Body.List {
					cc, ok := stmt.(*ast.CaseClause)
					if !ok {
						continue
					}
					if cc.List == nil {
						hasDefault = true
					}
					br := st.clone()
					walkNode(cc, br)
					branches = append(branches, br)
				}
				if !hasDefault {
					branches = append(branches, st.clone())
				}
				branches = append(branches, target.breakExits...)
				st.mergeBranches(branches...)
				checkOverflow(node.Pos(), st)
			}
			cfTargets = cfTargets[:len(cfTargets)-1]
			st.pop()
		case *ast.SelectStmt:
			lbl := consumeLabel()
			st.pushAt(node.Pos())
			target := &cfTarget{label: lbl, isLoop: false, scopeDepth: st.depth}
			cfTargets = append(cfTargets, target)
			if node.Body != nil {
				var branches []*pathStateSet
				for _, stmt := range node.Body.List {
					cc, ok := stmt.(*ast.CommClause)
					if !ok {
						continue
					}
					br := st.clone()
					walkNode(cc, br)
					branches = append(branches, br)
				}
				branches = append(branches, target.breakExits...)
				if len(branches) > 0 {
					st.mergeBranches(branches...)
					checkOverflow(node.Pos(), st)
				} else {
					// `select {}` with no cases blocks forever: nothing after it
					// can be reached.
					st.clear()
				}
			}
			cfTargets = cfTargets[:len(cfTargets)-1]
			st.pop()
		case *ast.CaseClause:
			st.pushAt(node.Pos())
			if st.reachable() {
				for _, e := range node.List {
					walkNode(e, st)
				}
			}
			for _, stmt := range node.Body {
				if !st.reachable() && !containsPendingGotoLabel(stmt) {
					continue
				}
				walkNode(stmt, st)
			}
			st.pop()
		case *ast.CommClause:
			st.pushAt(node.Pos())
			if node.Comm != nil && st.reachable() {
				walkNode(node.Comm, st)
			}
			for _, stmt := range node.Body {
				if !st.reachable() && !containsPendingGotoLabel(stmt) {
					continue
				}
				walkNode(stmt, st)
			}
			st.pop()
		case *ast.CompositeLit:
			for _, elt := range node.Elts {
				var val ast.Expr
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					if kv.Key != nil {
						walkNode(kv.Key, st)
					}
					val = kv.Value
				} else {
					val = elt
				}
				if val == nil {
					continue
				}
				walkNode(val, st)
				// A closure stored in a slice/map/struct literal escapes this
				// expression and may be invoked later; walk its body now.
				if id, ok := unwrapParenExpr(val).(*ast.Ident); ok {
					for _, p := range st.paths {
						for _, lit := range p.lookupFuncLits(id.Name) {
							walkFuncLitCall(lit, nil, newPathStateSet(p.clone()), false)
						}
					}
				}
			}
		case *ast.DeclStmt:
			walkNode(node.Decl, st)
		case *ast.GenDecl:
			if node.Tok == token.CONST {
				for _, p := range st.paths {
					p.defineConstSpecs(node.Specs)
				}
				st.dedup()
			} else if node.Tok == token.TYPE {
				for _, p := range st.paths {
					for _, spec := range node.Specs {
						if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil {
							p.defineResolved(ts.Name.Name, resolvedStringBinding{})
							if structType, ok := ts.Type.(*ast.StructType); ok {
								if fields := structFieldTypeNames(structType); len(fields) > 0 {
									typeResolver.typeFields[ts.Name.Name] = fields
								}
							}
						}
					}
				}
				st.dedup()
			} else if node.Tok == token.VAR {
				pkgLevel := true
				for _, p := range st.paths {
					if len(p.scopes) > 2 {
						pkgLevel = false
						break
					}
				}
				for _, spec := range node.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, rhs := range vs.Values {
						if lit, isLit := unwrapParenExpr(rhs).(*ast.FuncLit); isLit {
							// Remember the closure's environment even though its body
							// runs only when the variable is called or escapes.
							recordFuncLitDef(lit, st)
						} else {
							walkNode(rhs, st)
						}
					}
					for _, p := range st.paths {
						resolved := make([]resolvedStringBinding, len(vs.Names))
						for i := range vs.Names {
							resolved[i].typeName = typeNameFromValueSpec(vs, i, p, typeResolver)
							if i < len(vs.Values) {
								rhs := unwrapParenExpr(vs.Values[i])
								if shouldTrackVal(vs.Names[i].Name) {
									vals, errVal := evalConstStringScope(rhs, p, 0)
									if errVal == nil && len(vals) > 0 {
										resolved[i].vals = vals
									}
								}
								if lit, ok := rhs.(*ast.FuncLit); ok {
									resolved[i].funcLits = []*ast.FuncLit{lit}
								} else if id, ok := rhs.(*ast.Ident); ok {
									if lits := p.lookupFuncLits(id.Name); len(lits) > 0 {
										resolved[i].funcLits = cloneFuncLitSlice(lits)
									}
								}
								if isTranslatorExprInScope(rhs, p, i18nAlias, conventionalOnly) {
									resolved[i].isWrapper = true
								}
							}
						}
						for i, name := range vs.Names {
							p.defineResolved(name.Name, resolved[i])
						}
					}
					st.dedup()
					// A package-level closure stored in a var can be invoked later
					// from anywhere; walk its body as an escaping callback.
					if pkgLevel {
						for _, p := range st.paths {
							for _, rhs := range vs.Values {
								if lit, isLit := unwrapParenExpr(rhs).(*ast.FuncLit); isLit {
									walkFuncLitCall(lit, nil, newPathStateSet(p.clone()), false)
								}
							}
						}
					}
				}
			}
		case *ast.AssignStmt:
			// Per Go evaluation order, walk all LHS non-ident subexpressions (e.g. m[i18n.T(lang, key)])
			// and all RHS expressions BEFORE updating any LHS bindings.
			for _, lhs := range node.Lhs {
				if _, isIdent := unwrapParenExpr(lhs).(*ast.Ident); !isIdent {
					walkNode(lhs, st)
				}
			}
			for i, rhs := range node.Rhs {
				if lit, isLit := unwrapParenExpr(rhs).(*ast.FuncLit); isLit {
					// Non-invoked FuncLit assigned to a local/package variable is
					// deferred until invoked at its call site (or escaped).
					// If assigned to a non-ident target (e.g. s.onClick = func(){...}),
					// walk it immediately as a callback.
					recordFuncLitDef(lit, st)
					if i < len(node.Lhs) {
						if _, isIdent := unwrapParenExpr(node.Lhs[i]).(*ast.Ident); !isIdent {
							walkNode(rhs, st)
						}
					}
					continue
				}
				walkNode(rhs, st)
				// A closure escaping through a field, index or map entry
				// (`b.onClick = cb`, `m["x"] = cb`) is invoked without a direct
				// call expression in this function; walk it with live bindings.
				if i < len(node.Lhs) {
					if _, isIdent := unwrapParenExpr(node.Lhs[i]).(*ast.Ident); !isIdent {
						if id, ok := unwrapParenExpr(rhs).(*ast.Ident); ok {
							for _, p := range st.paths {
								for _, lit := range p.lookupFuncLits(id.Name) {
									walkFuncLitCall(lit, nil, newPathStateSet(p.clone()), false)
								}
							}
						}
					}
				}
			}
			for _, p := range st.paths {
				resolved := make([]resolvedStringBinding, len(node.Lhs))
				// A single call on the right of a tuple assignment returns one value
				// per LHS position; resolve each position from the declared results.
				if len(node.Rhs) == 1 && len(node.Lhs) > 1 && node.Tok != token.ADD_ASSIGN {
					if call, isCall := unwrapParenExpr(node.Rhs[0]).(*ast.CallExpr); isCall {
						multiTypes := typeResolver.resultTypeNames(call, p)
						for i := range node.Lhs {
							if i >= len(multiTypes) {
								break
							}
							if _, isIdent := unwrapParenExpr(node.Lhs[i]).(*ast.Ident); isIdent {
								resolved[i].typeName = multiTypes[i]
							}
						}
					}
				}
				for i := range node.Lhs {
					lhsIdent, lhsIsIdent := unwrapParenExpr(node.Lhs[i]).(*ast.Ident)
					if len(node.Rhs) == len(node.Lhs) && node.Tok != token.ADD_ASSIGN {
						rhs := unwrapParenExpr(node.Rhs[i])
						if lhsIsIdent {
							resolved[i].typeName = typeNameFromExpr(rhs, p, typeResolver)
							if shouldTrackVal(lhsIdent.Name) {
								vals, errVal := evalConstStringScope(rhs, p, 0)
								if errVal == nil && len(vals) > 0 {
									resolved[i].vals = vals
								}
							}
						}
						if lit, ok := rhs.(*ast.FuncLit); ok {
							resolved[i].funcLits = []*ast.FuncLit{lit}
						} else if id, ok := rhs.(*ast.Ident); ok {
							if lits := p.lookupFuncLits(id.Name); len(lits) > 0 {
								resolved[i].funcLits = cloneFuncLitSlice(lits)
							}
						}
						if isTranslatorExprInScope(rhs, p, i18nAlias, conventionalOnly) {
							resolved[i].isWrapper = true
						}
					} else if node.Tok == token.ADD_ASSIGN && len(node.Rhs) == 1 && len(node.Lhs) == 1 {
						if lhsIsIdent && shouldTrackVal(lhsIdent.Name) {
							if prevVals, okPrev := p.lookupBinding(lhsIdent.Name); okPrev {
								if addVals, errAdd := evalConstStringScope(node.Rhs[0], p, 0); errAdd == nil && len(addVals) > 0 {
									var joined []string
									for _, pv := range prevVals {
										for _, av := range addVals {
											joined = unionStrings(joined, []string{pv + av})
										}
									}
									resolved[0].vals = joined
								}
							}
						}
					}
				}
				for i, lhs := range node.Lhs {
					ident, ok := unwrapParenExpr(lhs).(*ast.Ident)
					if !ok {
						continue
					}
					if node.Tok == token.DEFINE {
						p.defineResolved(ident.Name, resolved[i])
					} else {
						p.assignResolved(ident.Name, resolved[i])
					}
				}
			}
			st.dedup()
		case *ast.DeferStmt:
			if node.Call == nil || !st.reachable() {
				return
			}
			funExpr := unwrapParenExpr(node.Call.Fun)
			site := deferSiteIDFor(node)
			appendDefer := func(p *lexicalScopeStack, rec deferredClosureUse) {
				sameSite := 0
				for _, existing := range p.defers {
					if existing.siteID != rec.siteID {
						continue
					}
					sameSite++
					if deferredUseEqual(existing, rec) {
						return
					}
				}
				if sameSite >= maxDeferRegistrationsPerSite {
					recordScanErr(node.Pos(), fmt.Sprintf("defer site exceeded %d distinct registrations", maxDeferRegistrationsPerSite))
					return
				}
				p.defers = append(cloneDeferredUses(p.defers), rec)
			}
			calleeLitsFor := func(p *lexicalScopeStack) []*ast.FuncLit {
				switch fn := funExpr.(type) {
				case *ast.FuncLit:
					return []*ast.FuncLit{fn}
				case *ast.Ident:
					return p.lookupFuncLits(fn.Name)
				}
				return nil
			}
			if fn, ok := funExpr.(*ast.FuncLit); ok {
				recordFuncLitDef(fn, st)
			}
			// The callee and arguments evaluate now, in order, on the live path:
			// argument side effects apply immediately, and each path keeps its own
			// callee plus the argument values saved for replay at function exit.
			for _, arg := range node.Call.Args {
				walkNode(arg, st)
			}
			registered := false
			for _, p := range st.paths {
				if p == nil || !p.reachable {
					continue
				}
				lits := calleeLitsFor(p)
				if len(lits) == 0 {
					continue
				}
				vals := make([]deferredArgValue, len(node.Call.Args))
				for i, arg := range node.Call.Args {
					vals[i] = deferArgBinding(arg, p)
				}
				rec := deferredClosureUse{
					siteID:  site,
					lits:    lits,
					args:    node.Call.Args,
					argVals: vals,
					argEnv:  p.clone(),
				}
				if _, isLit := funExpr.(*ast.FuncLit); isLit {
					rec.defState = newPathStateSet(p.clone())
				}
				appendDefer(p, rec)
				registered = true
			}
			if !registered {
				// A deferred call to a wrapper or method still evaluates its key
				// arguments at registration; scan the call with a snapshot so the
				// key is recorded without replaying the call's side effects twice.
				saved := st.clone()
				walkNode(node.Call, saved)
			}
		case *ast.GoStmt:
			if node.Call != nil {
				saved := st.clone()
				oldPropagate := propagateSync
				// A goroutine's writes race with the caller; never carry them back.
				propagateSync = false
				walkNode(node.Call, saved)
				propagateSync = oldPropagate
			}
		case *ast.CallExpr:
			funExpr := unwrapParenExpr(node.Fun)
			directLit, isDirectLit := funExpr.(*ast.FuncLit)

			// Walk call target (unless it is a direct IIFE FuncLit, which we invoke
			// with its arguments below) and arguments.
			if !isDirectLit {
				walkNode(node.Fun, st)
			}
			for _, arg := range node.Args {
				walkNode(arg, st)
			}

			// Evaluate translation key calls and local closure invocations per path
			// so correlated variables across branches never form cross-products.
			handledAsLocalLitCall := false
			var localCalls []*ast.FuncLit
			if isDirectLit {
				handledAsLocalLitCall = true
				recordFuncLitDef(directLit, st)
				walkFuncLitCall(directLit, node.Args, st, propagateSync)
			} else {
				var recordedAny bool
				for _, p := range st.paths {
					var keyExpr ast.Expr
					switch fn := funExpr.(type) {
					case *ast.Ident:
						if lits := p.lookupFuncLits(fn.Name); len(lits) > 0 {
							handledAsLocalLitCall = true
							for _, lit := range lits {
								if !slices.Contains(localCalls, lit) {
									localCalls = append(localCalls, lit)
								}
							}
						} else if p.isWrapper(fn.Name) && len(node.Args) == 1 {
							keyExpr = node.Args[0]
						}
					case *ast.CallExpr:
						if !conventionalOnly && isI18nTranslatorCallInScope(fn, p, i18nAlias) && len(node.Args) == 1 {
							keyExpr = node.Args[0]
						}
					case *ast.SelectorExpr:
						if !conventionalOnly {
							if pkgIdent, ok := unwrapParenExpr(fn.X).(*ast.Ident); ok && pkgIdent.Name == i18nAlias && !p.isBoundAnyScope(i18nAlias) {
								switch fn.Sel.Name {
								case "T", "TForLang":
									if len(node.Args) == 2 {
										keyExpr = node.Args[1]
									}
								case "Tf":
									if len(node.Args) >= 2 {
										keyExpr = node.Args[1]
									}
								}
							}
						}
						if keyExpr == nil && len(node.Args) == 1 && receiverMethodTranslates(fn.X, fn.Sel.Name, p, typeResolver, translatingMethods) {
							switch fn.Sel.Name {
							case "trPlayer", "locText", "tr":
								keyExpr = node.Args[0]
							}
						}
					}
					if keyExpr != nil {
						keys, unqErr := evalConstStringScope(keyExpr, p, 0)
						if unqErr != nil {
							recordScanErr(keyExpr.Pos(), fmt.Sprintf("unquote string expression: %v", unqErr))
						} else if len(keys) > 0 {
							loc := fmt.Sprintf("%s:%d", relPath, fset.Position(node.Pos()).Line)
							for _, key := range keys {
								if !slices.Contains(found[key], loc) {
									found[key] = append(found[key], loc)
								}
							}
							recordedAny = true
						}
					}
				}
				if recordedAny {
					callLoc := fmt.Sprintf("%s:%d:%d", relPath, fset.Position(node.Pos()).Line, fset.Position(node.Pos()).Column)
					seenCallLocs[callLoc] = struct{}{}
				}
			}
			// Invoke locally bound closures after the per-path key scan so their
			// synchronous writes can flow back into the caller state.
			for _, lit := range localCalls {
				walkFuncLitCall(lit, node.Args, st, propagateSync)
			}

			// If a locally bound closure variable is passed as a callback argument
			// to an external function (e.g. `onClick(cb)`), walk it with live bindings.
			if !handledAsLocalLitCall {
				for _, arg := range node.Args {
					if id, ok := unwrapParenExpr(arg).(*ast.Ident); ok {
						for _, p := range st.paths {
							for _, lit := range p.lookupFuncLits(id.Name) {
								walkFuncLitCall(lit, nil, newPathStateSet(p.clone()), false)
							}
						}
					}
				}
			}

			if id, ok := funExpr.(*ast.Ident); ok && id.Name == "panic" {
				// Filter out paths where `panic` is the unshadowed builtin.
				surviving := make([]*lexicalScopeStack, 0, len(st.paths))
				for _, p := range st.paths {
					if p.isBoundAnyScope("panic") {
						surviving = append(surviving, p)
					}
				}
				st.paths = surviving
			}
		default:
			ast.Inspect(node, func(child ast.Node) bool {
				if child == nil || child == node {
					return true
				}
				walkNode(child, st)
				return false
			})
		}
	}

	rootState := newPathStateSet(baseStack)
	walkNode(file, rootState)
	return found, seenCallLocs, scanErrs
}

func evalConstStringScope(expr ast.Expr, stack *lexicalScopeStack, depth int) ([]string, error) {
	if expr == nil || depth > 64 {
		return nil, nil
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return nil, nil
		}
		s, err := strconv.Unquote(e.Value)
		if err != nil {
			return nil, err
		}
		return []string{s}, nil
	case *ast.ParenExpr:
		return evalConstStringScope(e.X, stack, depth+1)
	case *ast.Ident:
		if vals, ok := stack.lookupBinding(e.Name); ok {
			return cloneStringSlice(vals), nil
		}
		return nil, nil
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return nil, nil
		}
		lhs, errL := evalConstStringScope(e.X, stack, depth+1)
		if errL != nil || len(lhs) == 0 {
			return nil, errL
		}
		rhs, errR := evalConstStringScope(e.Y, stack, depth+1)
		if errR != nil || len(rhs) == 0 {
			return nil, errR
		}
		var out []string
		for _, l := range lhs {
			for _, r := range rhs {
				if len(out) >= maxTrackedStringValues {
					return out, nil
				}
				out = unionStrings(out, []string{l + r})
			}
		}
		return out, nil
	default:
		return nil, nil
	}
}

func isI18nTranslatorCallInScope(call *ast.CallExpr, st *lexicalScopeStack, i18nAlias string) bool {
	if call == nil || i18nAlias == "" || (st != nil && st.isBoundAnyScope(i18nAlias)) {
		return false
	}
	sel, ok := unwrapParenExpr(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Translator" {
		return false
	}
	pkgIdent, ok := unwrapParenExpr(sel.X).(*ast.Ident)
	return ok && pkgIdent.Name == i18nAlias
}

func isTranslatorExprInScope(rhs ast.Expr, st *lexicalScopeStack, i18nAlias string, conventionalOnly bool) bool {
	rhs = unwrapParenExpr(rhs)
	if id, ok := rhs.(*ast.Ident); ok && st != nil && st.isWrapper(id.Name) {
		return true
	}
	if fnLit, ok := rhs.(*ast.FuncLit); ok && !conventionalOnly && callsI18nTInScope(fnLit, st, i18nAlias) {
		return true
	}
	if !conventionalOnly {
		if call, ok := rhs.(*ast.CallExpr); ok && isI18nTranslatorCallInScope(call, st, i18nAlias) {
			return true
		}
	}
	return false
}

// callsI18nTInScope reports whether fnLit is a single-argument translator
// wrapper whose parameter flows directly to the key argument of i18n.{T,Tf,TForLang},
// i18n.Translator(...)(param), or a local translator binding.
func callsI18nTInScope(fnLit *ast.FuncLit, outer *lexicalScopeStack, i18nAlias string) bool {
	if fnLit == nil || fnLit.Body == nil {
		return false
	}
	if i18nAlias != "" && outer != nil && outer.isBoundAnyScope(i18nAlias) {
		return false
	}
	var paramNames []string
	if fnLit.Type != nil && fnLit.Type.Params != nil {
		for _, f := range fnLit.Type.Params.List {
			for _, nm := range f.Names {
				paramNames = append(paramNames, nm.Name)
			}
		}
	}
	if len(paramNames) != 1 || paramNames[0] == "_" {
		return false
	}
	paramName := paramNames[0]

	var st *lexicalScopeStack
	if outer != nil {
		st = outer.clone()
	} else {
		st = newLexicalScopeStack(nil)
	}
	st.push()
	bindFuncTypeParams(fnLit.Type, nil, func(nm string) {
		st.defineResolved(nm, resolvedStringBinding{})
	})
	st.defineResolved(paramName, resolvedStringBinding{isKeyParam: true})
	if fnLit.Type != nil && fnLit.Type.Results != nil {
		for _, f := range fnLit.Type.Results.List {
			for _, nm := range f.Names {
				st.defineResolved(nm.Name, resolvedStringBinding{})
			}
		}
	}

	exprIsKeyParam := func(e ast.Expr, s *lexicalScopeStack) bool {
		id, ok := unwrapParenExpr(e).(*ast.Ident)
		return ok && s.isKeyParam(id.Name)
	}

	matched := false
	var walk func(n ast.Node, s *lexicalScopeStack)
	walk = func(n ast.Node, s *lexicalScopeStack) {
		if n == nil || matched {
			return
		}
		switch node := n.(type) {
		case *ast.FuncLit:
			inner := s.clone()
			inner.push()
			if node.Type != nil && node.Type.Params != nil {
				for _, f := range node.Type.Params.List {
					for _, nm := range f.Names {
						inner.defineResolved(nm.Name, resolvedStringBinding{})
					}
				}
			}
			if node.Type != nil && node.Type.Results != nil {
				for _, f := range node.Type.Results.List {
					for _, nm := range f.Names {
						inner.defineResolved(nm.Name, resolvedStringBinding{})
					}
				}
			}
			if node.Body != nil {
				walk(node.Body, inner)
			}
			inner.pop()
		case *ast.BlockStmt:
			s.push()
			for _, stmt := range node.List {
				walk(stmt, s)
			}
			s.pop()
		case *ast.IfStmt:
			s.push()
			walk(node.Init, s)
			walk(node.Cond, s)
			// Branches are mutually exclusive: walk each with its own copy so an
			// assignment in one branch never hides a translator binding on the
			// other path.
			thenState := s.clone()
			walk(node.Body, thenState)
			elseState := s.clone()
			walk(node.Else, elseState)
			s.pop()
		case *ast.ForStmt:
			s.push()
			walk(node.Init, s)
			walk(node.Cond, s)
			walk(node.Post, s)
			walk(node.Body, s)
			s.pop()
		case *ast.RangeStmt:
			s.push()
			walk(node.X, s)
			keyTarget := unwrapParenExpr(node.Key)
			valTarget := unwrapParenExpr(node.Value)
			if node.Key != nil {
				if _, isIdent := keyTarget.(*ast.Ident); !isIdent {
					walk(node.Key, s)
				}
			}
			if node.Value != nil {
				if _, isIdent := valTarget.(*ast.Ident); !isIdent {
					walk(node.Value, s)
				}
			}
			if node.Tok == token.DEFINE {
				if id, ok := keyTarget.(*ast.Ident); ok {
					s.defineResolved(id.Name, resolvedStringBinding{})
				}
				if id, ok := valTarget.(*ast.Ident); ok {
					s.defineResolved(id.Name, resolvedStringBinding{})
				}
			} else if node.Tok == token.ASSIGN {
				if id, ok := keyTarget.(*ast.Ident); ok {
					s.assignResolved(id.Name, resolvedStringBinding{})
				}
				if id, ok := valTarget.(*ast.Ident); ok {
					s.assignResolved(id.Name, resolvedStringBinding{})
				}
			}
			walk(node.Body, s)
			s.pop()
		case *ast.SwitchStmt:
			s.push()
			walk(node.Init, s)
			walk(node.Tag, s)
			if node.Body != nil {
				for _, stmt := range node.Body.List {
					cc, ok := stmt.(*ast.CaseClause)
					if !ok {
						walk(stmt, s)
						continue
					}
					// Each case is a mutually exclusive branch.
					br := s.clone()
					for _, e := range cc.List {
						walk(e, br)
					}
					br.push()
					for _, bstmt := range cc.Body {
						walk(bstmt, br)
					}
					br.pop()
				}
			}
			s.pop()
		case *ast.TypeSwitchStmt:
			s.push()
			walk(node.Init, s)
			walk(node.Assign, s)
			if node.Body != nil {
				for _, stmt := range node.Body.List {
					cc, ok := stmt.(*ast.CaseClause)
					if !ok {
						walk(stmt, s)
						continue
					}
					br := s.clone()
					br.push()
					for _, bstmt := range cc.Body {
						walk(bstmt, br)
					}
					br.pop()
				}
			}
			s.pop()
		case *ast.SelectStmt:
			s.push()
			if node.Body != nil {
				for _, stmt := range node.Body.List {
					cc, ok := stmt.(*ast.CommClause)
					if !ok {
						walk(stmt, s)
						continue
					}
					br := s.clone()
					br.push()
					walk(cc.Comm, br)
					for _, bstmt := range cc.Body {
						walk(bstmt, br)
					}
					br.pop()
				}
			}
			s.pop()
		case *ast.CaseClause:
			s.push()
			for _, e := range node.List {
				walk(e, s)
			}
			for _, stmt := range node.Body {
				walk(stmt, s)
			}
			s.pop()
		case *ast.CommClause:
			s.push()
			walk(node.Comm, s)
			for _, stmt := range node.Body {
				walk(stmt, s)
			}
			s.pop()
		case *ast.DeclStmt:
			walk(node.Decl, s)
		case *ast.GenDecl:
			if node.Tok == token.TYPE {
				for _, spec := range node.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil {
						s.defineResolved(ts.Name.Name, resolvedStringBinding{})
					}
				}
			} else if node.Tok == token.CONST || node.Tok == token.VAR {
				for _, spec := range node.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, v := range vs.Values {
						walk(v, s)
					}
					for i, nm := range vs.Names {
						b := resolvedStringBinding{}
						if i < len(vs.Values) {
							if exprIsKeyParam(vs.Values[i], s) {
								b.isKeyParam = true
							}
							if call, ok := unwrapParenExpr(vs.Values[i]).(*ast.CallExpr); ok && isI18nTranslatorCallInScope(call, s, i18nAlias) {
								b.isWrapper = true
							} else if id, ok := unwrapParenExpr(vs.Values[i]).(*ast.Ident); ok && s.isWrapper(id.Name) {
								// var tr2 = tr1
								b.isWrapper = true
							}
						}
						s.defineResolved(nm.Name, b)
					}
				}
			}
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				if _, isIdent := unwrapParenExpr(lhs).(*ast.Ident); !isIdent {
					walk(lhs, s)
				}
			}
			for _, rhs := range node.Rhs {
				walk(rhs, s)
			}
			resolved := make([]resolvedStringBinding, len(node.Lhs))
			for i := range node.Lhs {
				if len(node.Rhs) == len(node.Lhs) && node.Tok != token.ADD_ASSIGN {
					if exprIsKeyParam(node.Rhs[i], s) {
						resolved[i].isKeyParam = true
					}
					if call, ok := unwrapParenExpr(node.Rhs[i]).(*ast.CallExpr); ok && isI18nTranslatorCallInScope(call, s, i18nAlias) {
						resolved[i].isWrapper = true
					} else if id, ok := unwrapParenExpr(node.Rhs[i]).(*ast.Ident); ok && s.isWrapper(id.Name) {
						resolved[i].isWrapper = true
					}
				}
			}
			for i, lhs := range node.Lhs {
				id, ok := unwrapParenExpr(lhs).(*ast.Ident)
				if !ok {
					continue
				}
				if node.Tok == token.DEFINE {
					s.defineResolved(id.Name, resolved[i])
				} else {
					s.assignResolved(id.Name, resolved[i])
				}
			}
		case *ast.CallExpr:
			switch fn := unwrapParenExpr(node.Fun).(type) {
			case *ast.SelectorExpr:
				if pkgIdent, ok := unwrapParenExpr(fn.X).(*ast.Ident); ok && pkgIdent.Name == i18nAlias && !s.isBoundAnyScope(i18nAlias) {
					switch fn.Sel.Name {
					case "T", "TForLang":
						if len(node.Args) == 2 && exprIsKeyParam(node.Args[1], s) {
							matched = true
							return
						}
					case "Tf":
						if len(node.Args) >= 2 && exprIsKeyParam(node.Args[1], s) {
							matched = true
							return
						}
					}
				}
			case *ast.CallExpr:
				if isI18nTranslatorCallInScope(fn, s, i18nAlias) && len(node.Args) == 1 && exprIsKeyParam(node.Args[0], s) {
					matched = true
					return
				}
			case *ast.Ident:
				if s.isWrapper(fn.Name) && len(node.Args) == 1 && exprIsKeyParam(node.Args[0], s) {
					matched = true
					return
				}
			}
			walk(node.Fun, s)
			for _, arg := range node.Args {
				walk(arg, s)
			}
		default:
			ast.Inspect(node, func(child ast.Node) bool {
				if child == nil || child == node || matched {
					return !matched
				}
				walk(child, s)
				return false
			})
		}
	}
	walk(fnLit.Body, st)
	st.pop()
	return matched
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
// the consumed 1-based argument signatures (e.g. "1:int", "2:s") ordered by
// argument index, rejecting malformed directives, stray trailing '%', or
// invalid positional indices. Handles '%%', '*' width/precision (which consume
// an int argument), and explicit '[n]' argument indexing.
func parseFormatArgSpec(s string) ([]string, error) {
	type fmtArgCat uint16
	const (
		catInt        fmtArgCat = 1 << iota // int/int64/uint (+ * width/precision)
		catFloat                            // float/complex
		catString                           // string
		catByteSlice                        // []byte (slice pointer %p, string %s/%q/%x/%X, element int %b/%c/%d/%o/%O/%U)
		catFloatSlice                       // []float64 (slice pointer %p, element float %b/%e/%E/%f/%F/%g/%G/%x/%X)
		catBool                             // bool
		catBoolSlice                        // []bool (slice pointer %p, element bool %t)
		catPointer                          // *T / chan / func / map / unsafe.Pointer (%p, %b, %o, %d, %x, %X)
		catError                            // error (%w, %s, %q, %x, %X)
		catAny                              // any (%v, %T)
		catAll        = catInt | catFloat | catString | catByteSlice | catFloatSlice | catBool | catBoolSlice | catPointer | catError | catAny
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
			// Named integer types can implement fmt.Stringer (e.g.
			// time.Duration), so %s is legal for some int arguments.
			return catString | catByteSlice | catError | catInt
		case "p":
			// An error's dynamic type may be a pointer (errors.New).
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
	// A '*' width/precision belongs to the conversion it modifies. Without this
	// ownership record, "%[1]*[3]s %[2]*[4]s" and "%[1]*[4]s %[2]*[3]s" collapse
	// to the same signature even though they render differently (the value and
	// width arguments are swapped).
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
	// Width and precision are distinct argument roles: %*s and %.*s consume the
	// same category (int) but must not collapse to the same format signature.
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

	// Mirror Go's src/fmt/print.go tooLarge + parsenum exactly.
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
		// Flags: +, -, #, space, 0
		for j < len(s) && strings.ContainsRune("+-# 0", rune(s[j])) {
			j++
		}
		// Optional argument index before '*' width or directly before the verb.
		verbIdx, afterIdx, hasVerbIdx, err := parseIndex(s, j)
		if err != nil {
			return nil, err
		}
		if hasVerbIdx {
			j = afterIdx
		}
		// Width: '*' (consumes int arg) or digits (per Go fmt parsenum).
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
			if hasVerbIdx && widPresent { // e.g. "%[1]2d" -> BADINDEX in Go fmt
				return nil, fmt.Errorf("positional index [%d] cannot precede numeric width at %d", verbIdx, i)
			}
			j = nextJ
		}
		// Precision: '.' followed by optional [n] and then '*' or numeric precision digits.
		// Per Go fmt (src/fmt/print.go): "%[1].2d" is BADINDEX, whereas "%.[1]s" and
		// "%.[1]2s" are valid (applying [1] to the verb with precision 0 or 2).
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
		// Optional argument index directly before the verb.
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
			// Literal '%%' (including flag/width/precision/index forms such as "%5%")
			// consumes no verb argument; any explicit [n] sets nextArg per Go fmt.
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
	// Literal %% markers make "%d%%" differ from "%d" during key/translation
	// parity checks: the former renders a trailing percent sign, the latter
	// does not.
	for n := 0; n < literalPercents; n++ {
		out = append(out, "%%")
	}
	return out, nil
}

// concreteFormatTypeKind classifies a concrete Go type name for the format
// verb check performed when call-site types are known. Unrecognized names
// return known=false so only the category-level parser check applies.
func concreteFormatTypeKind(name string) (kind string, known bool) {
	n := strings.TrimSpace(name)
	switch n {
	case "error":
		return "error", true
	case "string":
		return "string", true
	case "bool":
		return "bool", true
	case "[]byte":
		return "bytes", true
	case "int", "int8", "int16", "int32", "int64",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr", "byte", "rune":
		return "int", true
	// time.Duration is a named int64 that implements fmt.Stringer.
	case "time.Duration":
		return "duration", true
	case "float32", "float64":
		return "float", true
	case "complex64", "complex128":
		return "complex", true
	}
	if strings.HasPrefix(n, "*") {
		return "pointer", true
	}
	return "", false
}

// concreteFormatVerbAllowed reports whether fmt accepts verb for a value of
// the classified concrete type. The parser's category model deliberately
// accepts the superset possible for named types; this check narrows it when
// the real type is known (e.g. %s is legal for time.Duration but not int).
func concreteFormatVerbAllowed(kind, verb string) bool {
	switch kind {
	case "int":
		return strings.ContainsRune("vTbcdoOqxXU", rune(verb[0]))
	case "duration":
		return concreteFormatVerbAllowed("int", verb) || verb == "s"
	case "float":
		return strings.ContainsRune("vTbeEfFgGxX", rune(verb[0]))
	case "complex":
		// Go's fmt accepts the same floating-point verbs for complex values:
		// %b, %e/%E, %f/%F, %g/%G and %x/%X all format the real and imaginary
		// parts. %d/%s/%t etc. are rejected.
		return strings.ContainsRune("vTbeEfFgGxX", rune(verb[0]))
	case "string":
		return strings.ContainsRune("vTsqxX", rune(verb[0]))
	case "bool":
		return verb == "v" || verb == "T" || verb == "t"
	case "bytes":
		return strings.ContainsRune("vTsqbcdoxXOpU", rune(verb[0]))
	case "error":
		return strings.ContainsRune("vTsqwxXp", rune(verb[0]))
	case "pointer":
		return strings.ContainsRune("vTpbdoxX", rune(verb[0]))
	}
	return false
}

// validateFormatWithConcreteTypes tightens parseFormatArgSpec's category-level
// result using the concrete argument types, when the caller knows them.
// argTypes maps 1-based positional indices to Go type expressions.
func validateFormatWithConcreteTypes(format string, argTypes map[int]string) error {
	spec, err := parseFormatArgSpec(format)
	if err != nil {
		return err
	}
	for _, entry := range spec {
		if entry == "%%" {
			continue
		}
		colon := strings.IndexByte(entry, ':')
		if colon < 0 {
			continue
		}
		idx, convErr := strconv.Atoi(entry[:colon])
		if convErr != nil {
			continue
		}
		typeName, ok := argTypes[idx]
		if !ok {
			continue
		}
		kind, known := concreteFormatTypeKind(typeName)
		if !known {
			continue
		}
		for _, token := range strings.Split(entry[colon+1:], "+") {
			// A verb token may carry star-ownership annotations such as
			// "s@w1" or "s@w1@p2"; the verb itself is the text before '@'.
			if at := strings.IndexByte(token, '@'); at >= 0 {
				token = token[:at]
			}
			if token == "*width" || token == "*prec" || token == "*int" {
				// A '*' width/precision argument must be integer-like.
				if kind != "int" && kind != "duration" {
					return fmt.Errorf("format %q: argument %d has type %s, which cannot supply '*' width/precision", format, idx, typeName)
				}
				continue
			}
			if token == "" {
				continue
			}
			if !concreteFormatVerbAllowed(kind, token) {
				return fmt.Errorf("format %q: verb %%%s is invalid for argument %d of type %s", format, token, idx, typeName)
			}
		}
	}
	return nil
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

	// The database-recovery notice is one complete template: the backup file
	// name sits inside it, and the sentence must say the database was rebuilt
	// (not the backup file) in every language.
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

	// scanSummaryText replaces the dictionary's two literal zeros with format
	// verbs, so every locale must keep exactly two " 0" tokens and one %d.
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
		// Audit D #2 / Audit P #3
		"媒体地址不可用",
		// Audit P #4 FusionSync 5 status labels
		"正在同步音画",
		"已同步",
		"未微调",
		"音频提前 %dms",
		"音频延后 %dms",
		// Audit P #5 DLNA casting & relay warnings/errors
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
		// Audit P #8 EPG URL validation
		"请输入有效的 http:// 或 https:// 地址",
		// Audit P #6 Bookmark limit
		"网页书签数量已达上限（100 个）",
		// Audit P #2 Browser address-bar & bookmark validation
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
		// Audit P #9 Category Manager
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
	// %*d consumes two args (width int + value d), unlike %d.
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
	// Positional reordering must compare equal by argument index.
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
	// Escaped percent is valid and consumes zero args; bare trailing % fails.
	// The literal marker keeps "%d%%" (prints "75%") distinguishable from "%d"
	// (prints "75") so key/translation parity catches a dropped percent sign.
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

func TestScanTranslationKeysLexicalScopesAndVars(t *testing.T) {
	const src = `package sample

import "binggantv/internal/i18n"

const outerKey = "外层常量键"
const outerAlias = outerKey

const (
	c01 = "链底键"
	c02 = c01
	c03 = c02
	c04 = c03
	c05 = c04
	c06 = c05
	c07 = c06
	c08 = c07
	c09 = c08
	c10 = c09
	c11 = c10
	c12 = c11
	c13 = c12
	c14 = c13
	c15 = c14
	c16 = c15
	c17 = c16
	c18 = c17
	c19 = c18
	c20 = c19
)

var pkgKey = "包级变量键"

func first(lang string) string {
	const message = "函数一常量"
	var dynKey = "局部变量键"
	shortKey := "短声明键"
	return i18n.T(lang, message) + i18n.T(lang, dynKey) + i18n.T(lang, shortKey) + i18n.T(lang, pkgKey) + i18n.T(lang, c20)
}

func second(lang string) string {
	const message = "函数二常量"
	{
		const message = "块内遮蔽常量"
		_ = i18n.T(lang, message)
	}
	return i18n.T(lang, message)
}

func shadowAndReassign(lang string) string {
	outerKey := "内层遮蔽键"
	snapshot := outerKey
	outerKey = "改写后键"
	return i18n.T(lang, outerAlias) + i18n.T(lang, snapshot) + i18n.T(lang, outerKey)
}

func closureAndBranches(lang string, cond bool, mode int) string {
	k := "闭包前键"
	_ = func() {
		k = "未调用闭包键"
	}
	_ = i18n.T(lang, k)

	b := "分支初始"
	if cond {
		b = "分支一"
	} else {
		_ = i18n.T(lang, b)
		b = "分支二"
	}
	_ = i18n.T(lang, b)

	retKey := "返回后存活键"
	if cond {
		retKey = "早退分支死键"
		return ""
	}
	_ = i18n.T(lang, retKey)

	loopKey := "循环首轮键"
	for i := 0; i < 2; i++ {
		_ = i18n.T(lang, loopKey)
		loopKey = "循环次轮键"
	}

	ftKey := "贯穿初键"
	switch mode {
	case 1:
		ftKey = "贯穿带入键"
		fallthrough
	case 2:
		_ = i18n.T(lang, ftKey)
	}

	m := map[string]string{}
	parKey := "并行索引旧键"
	parKey, m[i18n.T(lang, parKey)] = "并行索引新键", "v"
	_ = parKey
	return ""
}

func shadowedTranslatorAndImport(lang string) string {
	loc := i18n.Translator(lang)
	aliasLoc := loc
	_ = loc("外层译者键")
	_ = aliasLoc("译者别名键")
	{
		loc := func(s string) string { return s }
		_ = loc("非译者阴影键")
	}
	{
		type fakePkg struct{ T func(string, string) string }
		i18n := fakePkg{T: func(_, s string) string { return s }}
		_ = i18n.T(lang, "遮蔽导入键")
	}
	return loc("外层译者恢复键")
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", src, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	typeCheckTestFixture(t, fset, "sample", []*ast.File{file}, false)
	pkgBindings := make(map[string]pkgBindingDecl)
	collectPkgFileBindings(file, pkgBindings)
	found, _, scanErrs := scanTranslationKeysInFile(fset, file, "sample.go", pkgBindings)
	if len(scanErrs) != 0 {
		t.Fatalf("unexpected scan errors: %v", scanErrs)
	}
	for _, want := range []string{
		"函数一常量", "函数二常量", "块内遮蔽常量", "局部变量键", "短声明键", "包级变量键",
		"链底键", "外层常量键", "内层遮蔽键", "改写后键",
		"闭包前键", "分支初始", "分支一", "分支二",
		"返回后存活键", "循环首轮键", "循环次轮键", "贯穿带入键", "并行索引旧键",
		"外层译者键", "译者别名键", "外层译者恢复键",
	} {
		if len(found[want]) == 0 {
			t.Errorf("scanner missed expected key %q; found=%v", want, found)
		}
	}
	for _, forbidden := range []string{"未调用闭包键", "非译者阴影键", "早退分支死键", "并行索引新键", "遮蔽导入键"} {
		if len(found[forbidden]) != 0 {
			t.Errorf("scanner unexpectedly recorded %q at %v", forbidden, found[forbidden])
		}
	}
}

func scanDuplicateSourceDictionaryKeys(fset *token.FileSet, files []struct {
	name string
	file *ast.File
}) (map[string]map[string]string, []string) {
	primaryLocaleDict := func(name string) string {
		switch name {
		case "zhHKOverrides", "dictZhHant", "dictEn",
			"dictJa", "dictDe", "dictEs", "dictPt",
			"dictRu", "dictAr", "dictTh", "dictTr", "dictVi":
			return name
		default:
			return ""
		}
	}

	pkgBindings := make(map[string]pkgBindingDecl)
	for _, f := range files {
		collectPkgFileBindings(f.file, pkgBindings)
	}
	pkgStack := newLexicalScopeStack(pkgBindings)
	pkgFuncs := make(map[string]*ast.FuncDecl)
	for _, f := range files {
		for _, decl := range f.file.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Body != nil {
				pkgFuncs[fd.Name.Name] = fd
			}
		}
	}
	// Named map types declared at package level (`type fragment map[string]string`)
	// make `make(fragment)` allocate a map; without this the call gets no
	// allocation identity and writes through aliases are invisible.
	namedMapTypes := make(map[string]bool)
	for _, f := range files {
		for _, decl := range f.file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name == nil {
					continue
				}
				if _, isMap := unwrapParenExpr(ts.Type).(*ast.MapType); isMap {
					namedMapTypes[ts.Name.Name] = true
				}
			}
		}
	}

	var dups []string
	recordDup := func(msg string) {
		if !slices.Contains(dups, msg) {
			dups = append(dups, msg)
		}
	}
	extractFragmentEntries := func(lit *ast.CompositeLit, fname string, st *lexicalScopeStack) []dictFragmentEntry {
		var entries []dictFragmentEntry
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			keys, unqErr := evalConstStringScope(kv.Key, st, 0)
			if unqErr != nil {
				recordDup(fmt.Sprintf("%s:%d: unquote key: %v", fname, fset.Position(kv.Key.Pos()).Line, unqErr))
				continue
			}
			pos := kv.Key.Pos()
			locStr := fmt.Sprintf("%s:%d", fname, fset.Position(pos).Line)
			for _, k := range keys {
				entries = append(entries, dictFragmentEntry{key: k, loc: locStr, pos: pos})
			}
		}
		return entries
	}

	// Map values receive one allocation identity per allocation site (composite
	// literal or make call). Runtime writes live on the lexical state keyed by
	// that identity, so `alias := frag; alias["k"] = "v"` is visible through
	// `frag` while disjoint branches never observe each other's writes.
	mapLitIDs := make(map[*ast.CompositeLit]int64)
	mapCallIDs := make(map[*ast.CallExpr]int64)
	mapIDForLit := func(lit *ast.CompositeLit) int64 {
		if id, ok := mapLitIDs[lit]; ok {
			return id
		}
		id := nextTestMapValueID()
		mapLitIDs[lit] = id
		return id
	}
	mapIDForCall := func(call *ast.CallExpr) int64 {
		if id, ok := mapCallIDs[call]; ok {
			return id
		}
		id := nextTestMapValueID()
		mapCallIDs[call] = id
		return id
	}
	// makeMapAlloc reports the map identity allocated by `make(map[...]...)`.
	makeMapAlloc := func(call *ast.CallExpr, st *lexicalScopeStack) (int64, bool) {
		if call == nil || len(call.Args) == 0 {
			return 0, false
		}
		ident, ok := unwrapParenExpr(call.Fun).(*ast.Ident)
		if !ok || ident.Name != "make" {
			return 0, false
		}
		if st != nil && st.isBoundAnyScope("make") {
			return 0, false
		}
		switch t := unwrapParenExpr(call.Args[0]).(type) {
		case *ast.MapType:
			// Direct map type literal.
		case *ast.Ident:
			// A package-level named map type such as `type fragment map[string]string`
			// allocates a map too, unless a local binding shadows the type name.
			if !namedMapTypes[t.Name] || st.isLocalShadow(t.Name) {
				return 0, false
			}
		default:
			return 0, false
		}
		return mapIDForCall(call), true
	}
	// resolveMapFrag resolves an expression to its fragment entries and, when
	// it is a map value, the shared map identity so writes through aliases are
	// observed by every name bound to that map.
	resolveMapFrag := func(expr ast.Expr, fname string, st *lexicalScopeStack) ([]dictFragmentEntry, int64) {
		switch e := unwrapParenExpr(expr).(type) {
		case *ast.CompositeLit:
			entries := extractFragmentEntries(e, fname, st)
			id := int64(0)
			if mt, isMap := e.Type.(*ast.MapType); isMap && mt != nil {
				id = mapIDForLit(e)
				st.appendMapWrite(id, entries)
			}
			return entries, id
		case *ast.CallExpr:
			if id, ok := makeMapAlloc(e, st); ok {
				return nil, id
			}
		case *ast.Ident:
			if b, ok := st.lookupBindingEntry(e.Name); ok {
				entries := cloneFragmentEntries(b.frags)
				if b.mapID != 0 {
					entries = unionFragmentEntries(entries, cloneFragmentEntries(st.mapWrites[b.mapID]))
				}
				return entries, b.mapID
			}
		}
		return nil, 0
	}

	// Pre-populate package-level fragment entries, closures, and dictionary aliases
	// (both composite literals and forward/cross-file aliases) on pkgStack's root
	// bindings so every file inherits them with their true declaration file:line.
	type pkgVarAlias struct {
		name string
		rhs  string
	}
	var pkgAliases []pkgVarAlias
	for _, f := range files {
		for _, decl := range f.file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, val := range vs.Values {
					if i >= len(vs.Names) {
						break
					}
					nm := vs.Names[i].Name
					switch rhs := unwrapParenExpr(val).(type) {
					case *ast.CompositeLit:
						b := pkgStack.scopes[0].frame.bindings[nm]
						b.frags = extractFragmentEntries(rhs, f.name, pkgStack)
						if _, isMap := rhs.Type.(*ast.MapType); isMap {
							b.mapID = mapIDForLit(rhs)
							pkgStack.appendMapWrite(b.mapID, b.frags)
						}
						pkgStack.ensureWritable(0)[nm] = b
					case *ast.FuncLit:
						b := pkgStack.scopes[0].frame.bindings[nm]
						b.funcLits = []*ast.FuncLit{rhs}
						pkgStack.ensureWritable(0)[nm] = b
					case *ast.Ident:
						pkgAliases = append(pkgAliases, pkgVarAlias{name: nm, rhs: rhs.Name})
					}
				}
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, a := range pkgAliases {
			b := pkgStack.scopes[0].frame.bindings[a.name]
			src, hasSrc := pkgStack.scopes[0].frame.bindings[a.rhs]
			if len(b.frags) == 0 && hasSrc && len(src.frags) > 0 {
				b.frags = cloneFragmentEntries(src.frags)
				pkgStack.ensureWritable(0)[a.name] = b
				changed = true
			}
			if hasSrc && b.mapID == 0 && src.mapID != 0 {
				b.mapID = src.mapID
				pkgStack.ensureWritable(0)[a.name] = b
				changed = true
			}
			if len(b.funcLits) == 0 {
				if src, ok := pkgStack.scopes[0].frame.bindings[a.rhs]; ok && len(src.funcLits) > 0 {
					b.funcLits = cloneFuncLitSlice(src.funcLits)
					pkgStack.ensureWritable(0)[a.name] = b
					changed = true
				}
			}
			if len(b.dictTargets) == 0 {
				var targets []string
				if src, ok := pkgStack.scopes[0].frame.bindings[a.rhs]; ok && len(src.dictTargets) > 0 {
					targets = cloneStringSlice(src.dictTargets)
				} else if loc := primaryLocaleDict(a.rhs); loc != "" {
					targets = []string{loc}
				}
				if len(targets) > 0 {
					b.dictTargets = targets
					pkgStack.ensureWritable(0)[a.name] = b
					changed = true
				}
			}
		}
	}

	seen := make(map[string]map[string]string)       // primaryDict -> key -> "file:line"
	seenPos := make(map[string]map[string]token.Pos) // primaryDict -> key -> AST token.Pos
	recordKeyAt := func(loc, key, locStr string, pos token.Pos) {
		if seen[loc] == nil {
			seen[loc] = make(map[string]string)
			seenPos[loc] = make(map[string]token.Pos)
		}
		if prev, dup := seen[loc][key]; dup {
			if pos != token.NoPos && seenPos[loc][key] == pos {
				return
			}
			recordDup(fmt.Sprintf("duplicate source key %q in %s: %s and %s", key, loc, prev, locStr))
		} else {
			seen[loc][key] = locStr
			seenPos[loc][key] = pos
		}
	}
	recordEntries := func(loc string, entries []dictFragmentEntry) {
		for _, e := range entries {
			recordKeyAt(loc, e.key, e.loc, e.pos)
		}
	}

	for _, f := range files {
		fname := f.name
		stack := pkgStack.clone()
		stack.push() // file scope (index 1)

		resolveFragExpr := func(expr ast.Expr, st *lexicalScopeStack) []dictFragmentEntry {
			entries, _ := resolveMapFrag(expr, fname, st)
			return entries
		}
		resolveDictTargets := func(expr ast.Expr, st *lexicalScopeStack) []string {
			id, ok := unwrapParenExpr(expr).(*ast.Ident)
			if !ok {
				return nil
			}
			if targets, ok := st.lookupDictTargets(id.Name); ok {
				return cloneStringSlice(targets)
			}
			if loc := primaryLocaleDict(id.Name); loc != "" && !st.isLocalShadow(id.Name) {
				return []string{loc}
			}
			return nil
		}

		type pendingIdxWrite struct {
			locs     []string
			fragName string
			keys     []string
			locStr   string
			pos      token.Pos
		}
		collectIndexedWrite := func(lhs ast.Expr, st *lexicalScopeStack) (pendingIdxWrite, bool) {
			idxExpr, ok := unwrapParenExpr(lhs).(*ast.IndexExpr)
			if !ok {
				return pendingIdxWrite{}, false
			}
			locs := resolveDictTargets(idxExpr.X, st)
			var fragName string
			if len(locs) == 0 {
				if id, ok := unwrapParenExpr(idxExpr.X).(*ast.Ident); ok && st.isBoundAnyScope(id.Name) {
					fragName = id.Name
				} else {
					return pendingIdxWrite{}, false
				}
			}
			keys, unqErr := evalConstStringScope(idxExpr.Index, st, 0)
			if unqErr != nil {
				recordDup(fmt.Sprintf("%s:%d: unquote indexed key: %v", fname, fset.Position(idxExpr.Index.Pos()).Line, unqErr))
				return pendingIdxWrite{}, false
			}
			if len(keys) == 0 {
				return pendingIdxWrite{}, false
			}
			pos := idxExpr.Index.Pos()
			return pendingIdxWrite{
				locs:     locs,
				fragName: fragName,
				keys:     keys,
				locStr:   fmt.Sprintf("%s:%d", fname, fset.Position(pos).Line),
				pos:      pos,
			}, true
		}
		applyIndexedWrite := func(w pendingIdxWrite, st *lexicalScopeStack) {
			if len(w.locs) > 0 {
				for _, loc := range w.locs {
					for _, k := range w.keys {
						recordKeyAt(loc, k, w.locStr, w.pos)
					}
				}
			} else if w.fragName != "" {
				entries := make([]dictFragmentEntry, 0, len(w.keys))
				for _, k := range w.keys {
					entries = append(entries, dictFragmentEntry{key: k, loc: w.locStr, pos: w.pos})
				}
				st.appendFragEntries(w.fragName, entries)
				// Writes through an alias are visible to every name bound to
				// the same map value on this branch.
				if b, ok := st.lookupBindingEntry(w.fragName); ok && b.mapID != 0 {
					st.appendMapWrite(b.mapID, entries)
				}
			}
		}

		// deferArgBinding snapshots one deferred call argument at registration
		// time. Plain values freeze as registered; a map argument keeps its
		// allocation identity so replay can read the map's contents at exit.
		deferArgBinding := func(expr ast.Expr, env *lexicalScopeStack) deferredArgValue {
			expr = unwrapParenExpr(expr)
			var ev deferredArgValue
			if vals, err := evalConstStringScope(expr, env, 0); err == nil {
				ev.vals = cloneStringSlice(vals)
			}
			switch e := expr.(type) {
			case *ast.FuncLit:
				ev.funcLits = []*ast.FuncLit{e}
			case *ast.Ident:
				ev.argName = e.Name
				if lits := env.lookupFuncLits(e.Name); len(lits) > 0 {
					ev.funcLits = cloneFuncLitSlice(lits)
				}
				if b, ok := env.lookupBindingEntry(e.Name); ok {
					ev.mapID = b.mapID
					ev.frags = cloneFragmentEntries(b.frags)
					ev.dictTargets = cloneStringSlice(b.dictTargets)
					ev.isWrapper = b.isWrapper
				}
			}
			return ev
		}
		// captureDeferBindings snapshots every named binding visible at the
		// registration site by declaration identity, innermost binding first.
		captureDeferBindings := func(st *lexicalScopeStack) map[int64]resolvedStringBinding {
			if st == nil {
				return nil
			}
			var out map[int64]resolvedStringBinding
			for i := len(st.scopes) - 1; i >= 0; i-- {
				for _, b := range st.scopes[i].frame.bindings {
					if b.declID == 0 {
						continue
					}
					if _, exists := out[b.declID]; exists {
						continue
					}
					if out == nil {
						out = make(map[int64]resolvedStringBinding)
					}
					out[b.declID] = b
				}
			}
			return out
		}
		// applyDeferCaptures narrows a branch-merged value back to what the
		// registering path saw. A defer registered in one arm of an if must not
		// read an assignment made only in the other arm; a single-path
		// reassignment after registration is still visible, as in Go.
		applyDeferCaptures := func(st *lexicalScopeStack, captured map[int64]resolvedStringBinding) {
			if st == nil || len(captured) == 0 {
				return
			}
			for declID, snap := range captured {
				if len(snap.vals) == 0 {
					continue
				}
				for i := len(st.scopes) - 1; i >= 0; i-- {
					replaced := false
					for name, b := range st.scopes[i].frame.bindings {
						if b.declID != declID {
							continue
						}
						if len(b.vals) > 1 && !slices.Equal(b.vals, snap.vals) {
							nb := b
							nb.vals = cloneStringSlice(snap.vals)
							st.ensureWritable(i)[name] = nb
						}
						replaced = true
						break
					}
					if replaced {
						break
					}
				}
			}
		}

		type cfTarget struct {
			label      string
			isLoop     bool
			scopeDepth int
			breakExits []*lexicalScopeStack
			contExits  []*lexicalScopeStack
		}
		var cfTargets []*cfTarget
		var pendingLabel string
		var labelEntries map[string]*lexicalScopeStack
		var labelDepth map[string]int
		var visitedLabels map[string]bool
		var backwardGotoChanged bool
		var labelPos map[string]token.Pos
		callingFuncLits := make(map[*ast.FuncLit]bool)
		callingFuncDecls := make(map[*ast.FuncDecl]bool)
		funcLitDefs := make(map[*ast.FuncLit]*lexicalScopeStack)
		// funcReturns collects the exit state of every explicit return in the
		// body being walked, so writes made by a returning closure still reach
		// its caller (and its deferred calls already ran on that path).
		var funcReturns []*lexicalScopeStack
		var runDeferredAtExit func(exit *lexicalScopeStack)
		// A defer site gets one identity so re-walking a body (goto/loop fixed
		// points) doesn't register the same defer twice on one state.
		deferSiteIDs := make(map[*ast.DeferStmt]int64)
		var deferSiteSeq int64
		deferSiteID := func(node *ast.DeferStmt) int64 {
			if id, ok := deferSiteIDs[node]; ok {
				return id
			}
			deferSiteSeq++
			deferSiteIDs[node] = deferSiteSeq
			return deferSiteSeq
		}
		appendDefer := func(st *lexicalScopeStack, rec deferredClosureUse) {
			if st == nil || !st.reachable {
				return
			}
			sameSite := 0
			for _, existing := range st.defers {
				if existing.siteID != rec.siteID {
					continue
				}
				sameSite++
				if deferredUseEqual(existing, rec) {
					return
				}
			}
			if sameSite >= maxDeferRegistrationsPerSite {
				return
			}
			st.defers = append(cloneDeferredUses(st.defers), rec)
		}
		recordFuncLitDef := func(lit *ast.FuncLit, st *lexicalScopeStack) {
			if lit == nil || st == nil || !st.reachable {
				return
			}
			funcLitDefs[lit] = st.clone()
		}
		// refreshCapturedValues carries the caller's current values into a
		// closure's saved definition environment, matching bindings by
		// declaration identity rather than by name.
		refreshCapturedValues := func(defSt, callSt *lexicalScopeStack, captured map[int64]bool) {
			current := make(map[int64]resolvedStringBinding)
			for i := len(callSt.scopes) - 1; i >= 0; i-- {
				for _, b := range callSt.scopes[i].frame.bindings {
					if b.declID == 0 {
						continue
					}
					if _, exists := current[b.declID]; !exists {
						current[b.declID] = b
					}
				}
			}
			for i := range defSt.scopes {
				for name, b := range defSt.scopes[i].frame.bindings {
					if b.declID == 0 {
						continue
					}
					cur, ok := current[b.declID]
					if !ok {
						continue
					}
					cur.typeName = b.typeName
					defSt.ensureWritable(i)[name] = cur
					captured[b.declID] = true
				}
			}
		}
		// propagateCapturedState writes the values of captured variables observed
		// at a synchronous closure's exit back into the caller's state.
		propagateCapturedState := func(callSt, exit *lexicalScopeStack, captured map[int64]bool) {
			if exit == nil || !exit.reachable || len(captured) == 0 {
				return
			}
			agg := make(map[int64]resolvedStringBinding)
			for _, sc := range exit.scopes {
				for _, b := range sc.frame.bindings {
					if b.declID == 0 || !captured[b.declID] {
						continue
					}
					cur := agg[b.declID]
					cur.declID = b.declID
					cur.typeName = b.typeName
					cur.vals = unionStrings(cur.vals, b.vals)
					cur.funcLits = unionFuncLits(cur.funcLits, b.funcLits)
					if b.isWrapper {
						cur.isWrapper = true
					}
					cur.frags = unionFragmentEntries(cur.frags, b.frags)
					cur.dictTargets = unionStrings(cur.dictTargets, b.dictTargets)
					if cur.mapID == 0 {
						cur.mapID = b.mapID
					} else if b.mapID != 0 && cur.mapID != b.mapID {
						cur.mapID = 0
					}
					agg[b.declID] = cur
				}
			}
			if len(agg) == 0 {
				return
			}
			for i := len(callSt.scopes) - 1; i >= 0; i-- {
				for name, b := range callSt.scopes[i].frame.bindings {
					if b.declID == 0 {
						continue
					}
					nb, ok := agg[b.declID]
					if !ok {
						continue
					}
					nb.declID = b.declID
					nb.typeName = b.typeName
					if bindingEqual(b, nb) && bindingMetadataEqual(b, nb) {
						continue
					}
					callSt.ensureWritable(i)[name] = nb
				}
			}
		}
		// propagateParamFrags carries fragment writes made through a map
		// parameter back to the caller's argument binding (maps are shared).
		propagateParamFrags := func(exit *lexicalScopeStack, argNames map[string]string, callSt *lexicalScopeStack) {
			if exit == nil || !exit.reachable {
				return
			}
			for param, argName := range argNames {
				if argName == "" || argName == "_" {
					continue
				}
				pb, ok := exit.lookupBindingEntry(param)
				if !ok || len(pb.frags) == 0 {
					continue
				}
				// A parameter rebound to a fresh map (`m = make(...)`) no longer
				// aliases the caller's map value; writes through the new value
				// must not be projected onto the original argument.
				if argB, okArg := callSt.lookupBindingEntry(argName); okArg && pb.mapID != argB.mapID {
					continue
				}
				if pb.mapID != 0 {
					callSt.appendMapWrite(pb.mapID, pb.frags)
				}
				callSt.appendFragEntries(argName, pb.frags)
			}
			// Maps are reference values: writes the callee made through any
			// alias of a map the caller can still see must reach the caller.
			// This runs even without map parameters: an immediately invoked
			// closure can write through an alias of a captured map.
			for id, entries := range exit.mapWrites {
				if callSt.hasMapID(id) || callSt.mapWrites[id] != nil {
					callSt.appendMapWrite(id, entries)
				}
			}
		}

		consumeLabel := func() string {
			lbl := pendingLabel
			pendingLabel = ""
			return lbl
		}
		containsPendingGotoLabel := func(node ast.Node) bool {
			if len(labelEntries) == 0 || node == nil {
				return false
			}
			foundLabel := false
			ast.Inspect(node, func(n ast.Node) bool {
				if foundLabel {
					return false
				}
				if _, isLit := n.(*ast.FuncLit); isLit {
					return false
				}
				if ls, ok := n.(*ast.LabeledStmt); ok {
					if inc := labelEntries[ls.Label.Name]; inc != nil && inc.reachable {
						foundLabel = true
						return false
					}
				}
				return true
			})
			return foundLabel
		}
		findTarget := func(label string, loopsOnly bool) *cfTarget {
			for i := len(cfTargets) - 1; i >= 0; i-- {
				t := cfTargets[i]
				if loopsOnly && !t.isLoop {
					continue
				}
				if label != "" {
					if t.label == label {
						return t
					}
					continue
				}
				return t
			}
			return nil
		}

		const maxLoopPasses = 16
		const maxGotoPasses = 16

		var walk func(n ast.Node, st *lexicalScopeStack)
		var walkFuncBody func(body *ast.BlockStmt, entry *lexicalScopeStack) *lexicalScopeStack
		var walkFuncLitCall func(fnLit *ast.FuncLit, args []ast.Expr, argVals []deferredArgValue, argEnv, st, mapSource *lexicalScopeStack)
		var walkPkgFuncCall func(fd *ast.FuncDecl, args []ast.Expr, st *lexicalScopeStack)

		walkFuncBody = func(body *ast.BlockStmt, entry *lexicalScopeStack) *lexicalScopeStack {
			if body == nil || !entry.reachable {
				return nil
			}
			savedTargets := cfTargets
			savedLabel := pendingLabel
			savedEntries := labelEntries
			savedDepth := labelDepth
			savedVisited := visitedLabels
			savedChanged := backwardGotoChanged
			savedPos := labelPos
			savedFuncReturns := funcReturns

			cfTargets = nil
			pendingLabel = ""
			labelEntries = make(map[string]*lexicalScopeStack)
			labelDepth = make(map[string]int)
			funcReturns = nil
			// Pre-collect label positions so a backward goto can force another
			// pass even when Pass 0 skipped the label as unreachable.
			labelPos = make(map[string]token.Pos)
			ast.Inspect(body, func(n ast.Node) bool {
				if _, isLit := n.(*ast.FuncLit); isLit {
					return false
				}
				if ls, ok := n.(*ast.LabeledStmt); ok {
					labelPos[ls.Label.Name] = ls.Label.Pos()
				}
				return true
			})

			var final *lexicalScopeStack
			for pass := 0; pass < maxGotoPasses; pass++ {
				visitedLabels = make(map[string]bool)
				backwardGotoChanged = false
				passState := entry.clone()
				// A function body starts with an empty defer stack: defers
				// registered by the caller run in the caller, never here.
				passState.defers = nil
				// Walk the statements in the function frame (parameters and
				// top-level body declarations share one Go scope) so deferred
				// closures evaluated at exit can still see body locals.
				for _, stmt := range body.List {
					if !passState.reachable && !containsPendingGotoLabel(stmt) {
						continue
					}
					walk(stmt, passState)
				}
				final = passState
				if !backwardGotoChanged {
					break
				}
			}
			// Deferred closures run at function exit, so evaluate their bodies
			// against the exit state rather than the registration-time values.
			runDeferredAtExit(final)

			// Explicit returns are function exits too: merge their states with
			// the fallthrough state so captured writes reach the caller. A
			// return inside a nested block carries that block's scope; trim it
			// back to the function-body frame, since the block is left on return.
			targetDepth := len(entry.scopes)
			exitStates := make([]*lexicalScopeStack, 0, 1+len(funcReturns))
			if final != nil && final.reachable {
				exitStates = append(exitStates, final)
			}
			for _, r := range funcReturns {
				if r == nil || !r.reachable {
					continue
				}
				adj := r.cloneTrimmed(targetDepth)
				for len(adj.scopes) < targetDepth {
					adj.push()
				}
				adj.reachable = true
				exitStates = append(exitStates, adj)
			}
			var exit *lexicalScopeStack
			switch {
			case final != nil:
				exit = final.clone()
				if len(exitStates) > 0 {
					exit.mergeBranches(exitStates)
				}
			case len(exitStates) > 0:
				exit = exitStates[0].clone()
				exit.mergeBranches(exitStates)
			}

			cfTargets = savedTargets
			pendingLabel = savedLabel
			labelEntries = savedEntries
			labelDepth = savedDepth
			visitedLabels = savedVisited
			backwardGotoChanged = savedChanged
			labelPos = savedPos
			funcReturns = savedFuncReturns
			return exit
		}

		bindCallParams := func(fnType *ast.FuncType, args []ast.Expr, argVals []deferredArgValue, argEnv, mapSource, entry *lexicalScopeStack) map[string]string {
			argNames := make(map[string]string)
			argIdx := 0
			if fnType != nil && fnType.Params != nil {
				for _, fld := range fnType.Params.List {
					for _, nm := range fld.Names {
						b := resolvedStringBinding{}
						if argVals != nil && argIdx < len(argVals) {
							// Deferred replay binds what registration evaluated, except
							// that map arguments read their contents from mapSource (the
							// exit state) so writes made through aliases after
							// registration are visible.
							snap := argVals[argIdx]
							b.vals = cloneStringSlice(snap.vals)
							b.funcLits = cloneFuncLitSlice(snap.funcLits)
							b.dictTargets = cloneStringSlice(snap.dictTargets)
							b.isWrapper = snap.isWrapper
							b.mapID = snap.mapID
							b.frags = cloneFragmentEntries(snap.frags)
							if snap.mapID != 0 && mapSource != nil {
								b.frags = unionFragmentEntries(b.frags, cloneFragmentEntries(mapSource.mapWrites[snap.mapID]))
							}
							if snap.argName != "" {
								argNames[nm.Name] = snap.argName
							}
						} else if argIdx < len(args) {
							argExpr := unwrapParenExpr(args[argIdx])
							vals, errVal := evalConstStringScope(argExpr, argEnv, 0)
							if errVal == nil && len(vals) > 0 {
								b.vals = vals
							}
							b.frags, b.mapID = resolveMapFrag(argExpr, fname, argEnv)
							b.dictTargets = resolveDictTargets(argExpr, argEnv)
							if lit, ok := argExpr.(*ast.FuncLit); ok {
								b.funcLits = []*ast.FuncLit{lit}
							} else if id, ok := argExpr.(*ast.Ident); ok {
								b.funcLits = cloneFuncLitSlice(argEnv.lookupFuncLits(id.Name))
								argNames[nm.Name] = id.Name
							}
						}
						entry.defineResolved(nm.Name, b)
						argIdx++
					}
				}
			}
			if fnType != nil && fnType.Results != nil {
				for _, fld := range fnType.Results.List {
					for _, nm := range fld.Names {
						entry.defineResolved(nm.Name, resolvedStringBinding{})
					}
				}
			}
			return argNames
		}

		walkFuncLitCall = func(fnLit *ast.FuncLit, args []ast.Expr, argVals []deferredArgValue, argEnv, st, mapSource *lexicalScopeStack) {
			if fnLit == nil || fnLit.Body == nil || !st.reachable {
				return
			}
			if callingFuncLits[fnLit] {
				return
			}
			callingFuncLits[fnLit] = true
			defer delete(callingFuncLits, fnLit)

			if argEnv == nil {
				argEnv = st
			}
			if mapSource == nil {
				mapSource = st
			}
			captured := make(map[int64]bool)
			var entry *lexicalScopeStack
			if defSt := funcLitDefs[fnLit]; defSt != nil && defSt.reachable {
				// Evaluate the body against the lexical environment captured at
				// the definition site, refreshed with the caller's current
				// values for every captured declaration. Arguments were already
				// evaluated at registration/call time via argEnv.
				entry = defSt.clone()
				refreshCapturedValues(entry, st, captured)
			} else {
				entry = st.clone()
				for _, sc := range entry.scopes {
					for _, b := range sc.frame.bindings {
						if b.declID != 0 {
							captured[b.declID] = true
						}
					}
				}
			}
			entry.reachable = true
			// Shared maps carry their contents from the call/exit state: writes
			// made through aliases after the closure was defined (or its defer
			// registered) are observable at call time.
			if mapSource != nil {
				for id, entries := range mapSource.mapWrites {
					entry.appendMapWrite(id, entries)
				}
			}
			entry.push()
			argNames := bindCallParams(fnLit.Type, args, argVals, argEnv, mapSource, entry)
			exit := walkFuncBody(fnLit.Body, entry)
			propagateCapturedState(st, exit, captured)
			propagateParamFrags(exit, argNames, st)
		}

		walkPkgFuncCall = func(fd *ast.FuncDecl, args []ast.Expr, st *lexicalScopeStack) {
			if fd == nil || fd.Body == nil || !st.reachable {
				return
			}
			if callingFuncDecls[fd] {
				return
			}
			callingFuncDecls[fd] = true
			defer delete(callingFuncDecls, fd)

			captured := make(map[int64]bool)
			entry := st.clone()
			for _, sc := range entry.scopes {
				for _, b := range sc.frame.bindings {
					if b.declID != 0 {
						captured[b.declID] = true
					}
				}
			}
			entry.reachable = true
			entry.push()
			argNames := bindCallParams(fd.Type, args, nil, st, st, entry)
			exit := walkFuncBody(fd.Body, entry)
			propagateCapturedState(st, exit, captured)
			propagateParamFrags(exit, argNames, st)
		}

		runDeferredAtExit = func(exit *lexicalScopeStack) {
			if exit == nil || !exit.reachable || len(exit.defers) == 0 {
				return
			}
			// Deferred calls run last-in-first-out. Each record keeps the
			// callee, the argument values evaluated at registration, and the
			// lexical environment from its site; replaying on the exit state lets
			// a later-registered defer's writes be visible to the earlier ones,
			// while map arguments read the map's exit contents.
			pending := cloneDeferredUses(exit.defers)
			exit.defers = nil
			for i := len(pending) - 1; i >= 0; i-- {
				use := pending[i]
				// Narrow branch-merged values to what this registration's path
				// saw; a later-registered defer's mutations still reach the
				// earlier ones because replay continues on the same state.
				applyDeferCaptures(exit, use.captured)
				for _, lit := range use.lits {
					walkFuncLitCall(lit, use.args, use.argVals, use.argEnv, exit, exit)
				}
			}
		}

		pkgFuncAcceptsMapParam := func(fd *ast.FuncDecl) bool {
			if fd == nil || fd.Type == nil || fd.Type.Params == nil {
				return false
			}
			for _, fld := range fd.Type.Params.List {
				if _, isMap := fld.Type.(*ast.MapType); isMap {
					return true
				}
			}
			return false
		}
		callBindsDictionary := func(args []ast.Expr, st *lexicalScopeStack) bool {
			for _, arg := range args {
				expr := unwrapParenExpr(arg)
				if len(resolveDictTargets(expr, st)) > 0 {
					return true
				}
				switch e := expr.(type) {
				case *ast.Ident:
					if b, ok := st.lookupBindingEntry(e.Name); ok && (b.mapID != 0 || len(b.frags) > 0 || len(b.dictTargets) > 0) {
						return true
					}
				case *ast.CompositeLit:
					if _, isMap := e.Type.(*ast.MapType); isMap {
						return true
					}
				}
			}
			return false
		}

		walk = func(n ast.Node, st *lexicalScopeStack) {
			if n == nil {
				return
			}
			if !st.reachable && !containsPendingGotoLabel(n) {
				return
			}
			switch node := n.(type) {
			case *ast.File:
				for _, decl := range node.Decls {
					st.reachable = true
					walk(decl, st)
				}
			case *ast.LabeledStmt:
				lbl := node.Label.Name
				if visitedLabels != nil {
					visitedLabels[lbl] = true
				}
				if labelDepth != nil {
					labelDepth[lbl] = len(st.scopes)
					// A goto may have seeded this label before its lexical
					// position was known; normalize the recorded entry depth.
					if inc := labelEntries[lbl]; inc != nil && len(inc.scopes) != len(st.scopes) {
						snap := inc.cloneTrimmed(len(st.scopes))
						for len(snap.scopes) < len(st.scopes) {
							snap.push()
						}
						snap.reachable = inc.reachable
						labelEntries[lbl] = snap
					}
				}
				if labelEntries != nil {
					if inc := labelEntries[lbl]; inc != nil && inc.reachable {
						snap := inc.cloneTrimmed(len(st.scopes))
						for len(snap.scopes) < len(st.scopes) {
							snap.push()
						}
						snap.reachable = true
						branches := make([]*lexicalScopeStack, 0, 2)
						if st.reachable {
							branches = append(branches, st.clone())
						}
						branches = append(branches, snap)
						st.mergeBranches(branches)
					}
				}
				if !st.reachable && !containsPendingGotoLabel(node.Stmt) {
					return
				}
				prevLabel := pendingLabel
				pendingLabel = lbl
				walk(node.Stmt, st)
				pendingLabel = prevLabel
			case *ast.FuncDecl:
				if node.Body == nil {
					return
				}
				fnSt := st.clone()
				fnSt.reachable = true
				fnSt.push()
				bindFuncTypeParams(node.Type, node.Recv, func(nm string) {
					fnSt.defineResolved(nm, resolvedStringBinding{})
				})
				if node.Recv != nil {
					for _, fld := range node.Recv.List {
						for _, nm := range fld.Names {
							fnSt.defineResolved(nm.Name, resolvedStringBinding{})
						}
					}
				}
				if node.Type != nil && node.Type.Params != nil {
					for _, fld := range node.Type.Params.List {
						for _, nm := range fld.Names {
							fnSt.defineResolved(nm.Name, resolvedStringBinding{})
						}
					}
				}
				if node.Type != nil && node.Type.Results != nil {
					for _, fld := range node.Type.Results.List {
						for _, nm := range fld.Names {
							fnSt.defineResolved(nm.Name, resolvedStringBinding{})
						}
					}
				}
				walkFuncBody(node.Body, fnSt)
			case *ast.FuncLit:
				// Uninvoked FuncLit reached directly outside CallExpr/Assign/Var is skipped
				// so non-invoked callbacks don't fabricate dictionary writes.
			case *ast.ReturnStmt:
				for _, r := range node.Results {
					if _, isLit := unwrapParenExpr(r).(*ast.FuncLit); !isLit {
						walk(r, st)
					}
				}
				// Deferred calls run on the returning path with the values in
				// scope at the return statement, and the resulting state is a
				// function exit: captured writes must reach the caller.
				runDeferredAtExit(st)
				if st.reachable {
					dup := false
					for _, prev := range funcReturns {
						if prev.equal(st) {
							dup = true
							break
						}
					}
					if !dup && len(funcReturns) < maxTrackedPathStates {
						funcReturns = append(funcReturns, st.clone())
					}
				}
				st.reachable = false
			case *ast.BranchStmt:
				if node.Tok == token.FALLTHROUGH {
					return
				}
				lbl := ""
				if node.Label != nil {
					lbl = node.Label.Name
				}
				switch node.Tok {
				case token.BREAK:
					if target := findTarget(lbl, false); target != nil && st.reachable {
						snap := st.cloneTrimmed(target.scopeDepth)
						snap.reachable = true
						target.breakExits = append(target.breakExits, snap)
					}
				case token.CONTINUE:
					if target := findTarget(lbl, true); target != nil && st.reachable {
						snap := st.cloneTrimmed(target.scopeDepth)
						snap.reachable = true
						target.contExits = append(target.contExits, snap)
					}
				case token.GOTO:
					if lbl != "" && labelEntries != nil && st.reachable {
						snap := st.clone()
						if d, known := labelDepth[lbl]; known {
							snap = snap.cloneTrimmed(d)
							for len(snap.scopes) < d {
								snap.push()
							}
						}
						snap.reachable = true
						backward := false
						if labelAt, known := labelPos[lbl]; known && labelAt.IsValid() && labelAt < node.Pos() {
							backward = true
						}
						prev := labelEntries[lbl]
						if prev == nil {
							labelEntries[lbl] = snap
							if visitedLabels[lbl] || backward {
								backwardGotoChanged = true
							}
						} else {
							before := prev.clone()
							adj := snap.cloneTrimmed(len(prev.scopes))
							for len(adj.scopes) < len(prev.scopes) {
								adj.push()
							}
							adj.reachable = true
							prev.mergeBranches([]*lexicalScopeStack{prev.clone(), adj})
							if !prev.equal(before) && (visitedLabels[lbl] || backward) {
								backwardGotoChanged = true
							}
						}
					}
				}
				st.reachable = false
			case *ast.BlockStmt:
				st.push()
				for _, stmt := range node.List {
					if !st.reachable && !containsPendingGotoLabel(stmt) {
						continue
					}
					walk(stmt, st)
				}
				st.pop()
			case *ast.IfStmt:
				st.push()
				if node.Init != nil {
					walk(node.Init, st)
				}
				if node.Cond != nil {
					walk(node.Cond, st)
				}
				thenSt := st.clone()
				if node.Body != nil {
					walk(node.Body, thenSt)
				}
				elseSt := st.clone()
				if node.Else != nil {
					walk(node.Else, elseSt)
				}
				st.mergeBranches([]*lexicalScopeStack{thenSt, elseSt})
				st.pop()
			case *ast.ForStmt:
				lbl := consumeLabel()
				st.push()
				if node.Init != nil {
					walk(node.Init, st)
				}
				target := &cfTarget{label: lbl, isLoop: true, scopeDepth: len(st.scopes)}
				cfTargets = append(cfTargets, target)
				loopEntry := st.clone()
				for pass := 0; pass < maxLoopPasses; pass++ {
					prevEntry := loopEntry.clone()
					if node.Cond != nil {
						walk(node.Cond, loopEntry)
					}
					target.contExits = nil
					bodySt := loopEntry.clone()
					if node.Body != nil {
						walk(node.Body, bodySt)
					}
					backedges := make([]*lexicalScopeStack, 0, 1+len(target.contExits))
					if bodySt.reachable {
						backedges = append(backedges, bodySt)
					}
					backedges = append(backedges, target.contExits...)
					if len(backedges) > 0 {
						postSt := loopEntry.clone()
						postSt.mergeBranches(backedges)
						if node.Post != nil && postSt.reachable {
							walk(node.Post, postSt)
						}
						if postSt.reachable {
							loopEntry.mergeBranches([]*lexicalScopeStack{loopEntry.clone(), postSt})
						}
					}
					if loopEntry.equal(prevEntry) {
						break
					}
				}
				cfTargets = cfTargets[:len(cfTargets)-1]
				exits := make([]*lexicalScopeStack, 0, 1+len(target.breakExits))
				if node.Cond != nil {
					exits = append(exits, loopEntry.clone())
				}
				exits = append(exits, target.breakExits...)
				st.mergeBranches(exits)
				st.pop()
			case *ast.RangeStmt:
				lbl := consumeLabel()
				st.push()
				if node.X != nil {
					walk(node.X, st)
				}
				target := &cfTarget{label: lbl, isLoop: true, scopeDepth: len(st.scopes)}
				cfTargets = append(cfTargets, target)
				loopEntry := st.clone()
				for pass := 0; pass < maxLoopPasses; pass++ {
					prevEntry := loopEntry.clone()
					target.contExits = nil
					bodySt := loopEntry.clone()
					var rangeWrites []pendingIdxWrite
					for _, lhs := range []ast.Expr{node.Key, node.Value} {
						if lhs == nil {
							continue
						}
						targetExpr := unwrapParenExpr(lhs)
						if _, isIdent := targetExpr.(*ast.Ident); !isIdent {
							walk(lhs, bodySt)
							if w, ok := collectIndexedWrite(lhs, bodySt); ok {
								rangeWrites = append(rangeWrites, w)
							}
						}
					}
					for _, w := range rangeWrites {
						applyIndexedWrite(w, bodySt)
					}
					for _, lhs := range []ast.Expr{node.Key, node.Value} {
						if lhs == nil {
							continue
						}
						if id, ok := unwrapParenExpr(lhs).(*ast.Ident); ok {
							if node.Tok == token.DEFINE {
								bodySt.defineResolved(id.Name, resolvedStringBinding{})
							} else if node.Tok == token.ASSIGN {
								bodySt.assignResolved(id.Name, resolvedStringBinding{})
							}
						}
					}
					if node.Body != nil {
						walk(node.Body, bodySt)
					}
					backedges := make([]*lexicalScopeStack, 0, 1+len(target.contExits))
					if bodySt.reachable {
						backedges = append(backedges, bodySt)
					}
					backedges = append(backedges, target.contExits...)
					if len(backedges) > 0 {
						mergedBack := loopEntry.clone()
						mergedBack.mergeBranches(backedges)
						if mergedBack.reachable {
							loopEntry.mergeBranches([]*lexicalScopeStack{loopEntry.clone(), mergedBack})
						}
					}
					if loopEntry.equal(prevEntry) {
						break
					}
				}
				cfTargets = cfTargets[:len(cfTargets)-1]
				exits := make([]*lexicalScopeStack, 0, 1+len(target.breakExits))
				exits = append(exits, loopEntry.clone())
				exits = append(exits, target.breakExits...)
				st.mergeBranches(exits)
				st.pop()
			case *ast.SwitchStmt:
				lbl := consumeLabel()
				st.push()
				if node.Init != nil {
					walk(node.Init, st)
				}
				if node.Tag != nil {
					walk(node.Tag, st)
				}
				target := &cfTarget{label: lbl, isLoop: false, scopeDepth: len(st.scopes)}
				cfTargets = append(cfTargets, target)
				if node.Body != nil {
					var branches []*lexicalScopeStack
					hasDefault := false
					var fallthroughSt *lexicalScopeStack
					for _, stmt := range node.Body.List {
						cc, ok := stmt.(*ast.CaseClause)
						if !ok {
							continue
						}
						if cc.List == nil {
							hasDefault = true
						}
						br := st.clone()
						if br.reachable {
							for _, e := range cc.List {
								walk(e, br)
							}
						}
						if fallthroughSt != nil {
							br.mergeBranches([]*lexicalScopeStack{br.clone(), fallthroughSt})
							fallthroughSt = nil
						}
						br.push()
						endsFallthrough := false
						for _, bstmt := range cc.Body {
							if !br.reachable && !containsPendingGotoLabel(bstmt) {
								continue
							}
							walk(bstmt, br)
							if isFallthroughStmt(bstmt) {
								if br.reachable {
									endsFallthrough = true
								}
								break
							}
						}
						br.pop()
						if endsFallthrough {
							fallthroughSt = br
						} else {
							branches = append(branches, br)
						}
					}
					if fallthroughSt != nil {
						branches = append(branches, fallthroughSt)
					}
					if !hasDefault {
						branches = append(branches, st.clone())
					}
					branches = append(branches, target.breakExits...)
					st.mergeBranches(branches)
				}
				cfTargets = cfTargets[:len(cfTargets)-1]
				st.pop()
			case *ast.TypeSwitchStmt:
				lbl := consumeLabel()
				st.push()
				if node.Init != nil {
					walk(node.Init, st)
				}
				if node.Assign != nil {
					walk(node.Assign, st)
				}
				target := &cfTarget{label: lbl, isLoop: false, scopeDepth: len(st.scopes)}
				cfTargets = append(cfTargets, target)
				if node.Body != nil {
					var branches []*lexicalScopeStack
					hasDefault := false
					for _, stmt := range node.Body.List {
						cc, ok := stmt.(*ast.CaseClause)
						if !ok {
							continue
						}
						if cc.List == nil {
							hasDefault = true
						}
						br := st.clone()
						walk(cc, br)
						branches = append(branches, br)
					}
					if !hasDefault {
						branches = append(branches, st.clone())
					}
					branches = append(branches, target.breakExits...)
					st.mergeBranches(branches)
				}
				cfTargets = cfTargets[:len(cfTargets)-1]
				st.pop()
			case *ast.SelectStmt:
				lbl := consumeLabel()
				st.push()
				target := &cfTarget{label: lbl, isLoop: false, scopeDepth: len(st.scopes)}
				cfTargets = append(cfTargets, target)
				if node.Body == nil || len(node.Body.List) == 0 {
					// `select {}` blocks forever: the continuation is unreachable.
					st.reachable = false
				} else if node.Body != nil {
					var branches []*lexicalScopeStack
					for _, stmt := range node.Body.List {
						cc, ok := stmt.(*ast.CommClause)
						if !ok {
							continue
						}
						br := st.clone()
						walk(cc, br)
						branches = append(branches, br)
					}
					branches = append(branches, target.breakExits...)
					if len(branches) > 0 {
						st.mergeBranches(branches)
					}
				}
				cfTargets = cfTargets[:len(cfTargets)-1]
				st.pop()
			case *ast.CaseClause:
				st.push()
				if st.reachable {
					for _, e := range node.List {
						walk(e, st)
					}
				}
				for _, stmt := range node.Body {
					if !st.reachable && !containsPendingGotoLabel(stmt) {
						continue
					}
					walk(stmt, st)
				}
				st.pop()
			case *ast.CommClause:
				st.push()
				if node.Comm != nil && st.reachable {
					walk(node.Comm, st)
				}
				for _, stmt := range node.Body {
					if !st.reachable && !containsPendingGotoLabel(stmt) {
						continue
					}
					walk(stmt, st)
				}
				st.pop()
			case *ast.DeclStmt:
				walk(node.Decl, st)
			case *ast.GenDecl:
				if node.Tok == token.CONST {
					st.defineConstSpecs(node.Specs)
				} else if node.Tok == token.TYPE {
					for _, spec := range node.Specs {
						if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil {
							st.defineResolved(ts.Name.Name, resolvedStringBinding{})
						}
					}
				} else if node.Tok == token.VAR {
					for _, spec := range node.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						resolved := make([]resolvedStringBinding, len(vs.Names))
						for i := range vs.Names {
							if i < len(vs.Values) {
								rhs := unwrapParenExpr(vs.Values[i])
								vals, errVal := evalConstStringScope(rhs, st, 0)
								if errVal == nil && len(vals) > 0 {
									resolved[i].vals = vals
								}
								resolved[i].frags, resolved[i].mapID = resolveMapFrag(rhs, fname, st)
								resolved[i].dictTargets = resolveDictTargets(rhs, st)
								if lit, ok := rhs.(*ast.FuncLit); ok {
									resolved[i].funcLits = []*ast.FuncLit{lit}
									recordFuncLitDef(lit, st)
								} else if id, ok := rhs.(*ast.Ident); ok {
									resolved[i].funcLits = cloneFuncLitSlice(st.lookupFuncLits(id.Name))
								}
							}
						}
						for _, rhs := range vs.Values {
							if _, isLit := unwrapParenExpr(rhs).(*ast.FuncLit); !isLit {
								walk(rhs, st)
							}
						}
						for i, name := range vs.Names {
							nm := name.Name
							st.defineResolved(nm, resolved[i])
							if i < len(vs.Values) && len(resolved[i].frags) > 0 {
								if loc := primaryLocaleDict(nm); loc != "" && !st.isLocalShadow(nm) {
									recordEntries(loc, resolved[i].frags)
								}
							}
						}
					}
				}
			case *ast.AssignStmt:
				// Per Go evaluation order, evaluate all index expressions on the LHS
				// and all RHS expressions BEFORE applying any LHS variable updates.
				var idxWrites []pendingIdxWrite
				for _, lhs := range node.Lhs {
					if _, isIdent := unwrapParenExpr(lhs).(*ast.Ident); !isIdent {
						walk(lhs, st)
					}
					if w, ok := collectIndexedWrite(lhs, st); ok {
						idxWrites = append(idxWrites, w)
					}
				}

				resolved := make([]resolvedStringBinding, len(node.Lhs))
				for i := range node.Lhs {
					if len(node.Rhs) == len(node.Lhs) && node.Tok != token.ADD_ASSIGN {
						rhs := unwrapParenExpr(node.Rhs[i])
						vals, errVal := evalConstStringScope(rhs, st, 0)
						if errVal == nil && len(vals) > 0 {
							resolved[i].vals = vals
						}
						resolved[i].frags, resolved[i].mapID = resolveMapFrag(rhs, fname, st)
						resolved[i].dictTargets = resolveDictTargets(rhs, st)
						if lit, ok := rhs.(*ast.FuncLit); ok {
							resolved[i].funcLits = []*ast.FuncLit{lit}
							recordFuncLitDef(lit, st)
						} else if id, ok := rhs.(*ast.Ident); ok {
							resolved[i].funcLits = cloneFuncLitSlice(st.lookupFuncLits(id.Name))
						}
					}
				}
				for _, rhs := range node.Rhs {
					if _, isLit := unwrapParenExpr(rhs).(*ast.FuncLit); !isLit {
						walk(rhs, st)
					}
				}

				for _, w := range idxWrites {
					applyIndexedWrite(w, st)
				}
				// Bind ALL LHS identifiers (even when len(Rhs) < len(Lhs), e.g. `_, dictEn := makePair()`).
				for i, lhs := range node.Lhs {
					id, ok := unwrapParenExpr(lhs).(*ast.Ident)
					if !ok {
						continue
					}
					if node.Tok == token.DEFINE {
						st.defineResolved(id.Name, resolved[i])
					} else {
						b := resolved[i]
						if loc := primaryLocaleDict(id.Name); loc != "" && !st.isLocalShadow(id.Name) {
							if len(b.frags) > 0 {
								recordEntries(loc, b.frags)
							}
							b.dictTargets = unionStrings(b.dictTargets, []string{loc})
						}
						st.assignResolved(id.Name, b)
					}
				}
			case *ast.DeferStmt:
				if node.Call == nil {
					return
				}
				funExpr := unwrapParenExpr(node.Call.Fun)
				// The callee and arguments evaluate now, on the live path:
				// argument side effects apply immediately and each path keeps its
				// own registration. The closure body runs at function exit.
				for _, arg := range node.Call.Args {
					walk(arg, st)
				}
				var deferLits []*ast.FuncLit
				if fnLit, ok := funExpr.(*ast.FuncLit); ok {
					recordFuncLitDef(fnLit, st)
					deferLits = []*ast.FuncLit{fnLit}
				} else if id, ok := funExpr.(*ast.Ident); ok {
					deferLits = st.lookupFuncLits(id.Name)
				}
				if len(deferLits) > 0 {
					vals := make([]deferredArgValue, len(node.Call.Args))
					for i, arg := range node.Call.Args {
						vals[i] = deferArgBinding(arg, st)
					}
					appendDefer(st, deferredClosureUse{
						siteID:   deferSiteID(node),
						lits:     deferLits,
						args:     node.Call.Args,
						argVals:  vals,
						argEnv:   st.clone(),
						captured: captureDeferBindings(st),
					})
					return
				}
				savedReachable := st.reachable
				walk(node.Call, st)
				st.reachable = savedReachable
			case *ast.GoStmt:
				if node.Call != nil {
					savedReachable := st.reachable
					walk(node.Call, st)
					st.reachable = savedReachable
				}
			case *ast.CallExpr:
				funExpr := unwrapParenExpr(node.Fun)
				if ident, ok := funExpr.(*ast.Ident); ok && ident.Name == "mergeInto" && !st.isLocalShadow("mergeInto") && len(node.Args) >= 2 {
					if locs := resolveDictTargets(node.Args[0], st); len(locs) > 0 {
						for _, arg := range node.Args[1:] {
							if entries := resolveFragExpr(arg, st); len(entries) > 0 {
								for _, loc := range locs {
									recordEntries(loc, entries)
								}
							}
						}
					} else if tid, ok := unwrapParenExpr(node.Args[0]).(*ast.Ident); ok && st.isBoundAnyScope(tid.Name) {
						// The target is a named map fragment, not a known
						// dictionary: the merged keys become part of it.
						for _, arg := range node.Args[1:] {
							if entries := resolveFragExpr(arg, st); len(entries) > 0 {
								st.appendFragEntries(tid.Name, entries)
								if b, ok := st.lookupBindingEntry(tid.Name); ok && b.mapID != 0 {
									st.appendMapWrite(b.mapID, entries)
								}
							}
						}
					}
				}
				// Walk non-FuncLit arguments (do NOT walk bare FuncLit arguments passed
				// to unknown functions such as `discard(func(){ dictEn["dup"] = "x" })`).
				for _, arg := range node.Args {
					if _, isLit := unwrapParenExpr(arg).(*ast.FuncLit); !isLit {
						walk(arg, st)
					}
				}
				// Visit immediately invoked closures (`func(){ ... }()`) and calls to
				// locally bound closures (`run()`).
				if fnLit, ok := funExpr.(*ast.FuncLit); ok {
					walkFuncLitCall(fnLit, node.Args, nil, st, st, st)
				} else if id, ok := funExpr.(*ast.Ident); ok {
					if lits := st.lookupFuncLits(id.Name); len(lits) > 0 {
						for _, lit := range lits {
							walkFuncLitCall(lit, node.Args, nil, st, st, st)
						}
					} else if fd, ok := pkgFuncs[id.Name]; ok && !st.isLocalShadow(id.Name) && pkgFuncAcceptsMapParam(fd) && callBindsDictionary(node.Args, st) {
						// A package helper taking a map parameter is followed
						// with the dictionary/fragment target bound to it.
						walkPkgFuncCall(fd, node.Args, st)
					} else {
						walk(node.Fun, st)
					}
				} else {
					walk(node.Fun, st)
				}
				if id, ok := funExpr.(*ast.Ident); ok && id.Name == "panic" && !st.isBoundAnyScope("panic") {
					// Panicking unwinds the stack, running deferred calls first.
					runDeferredAtExit(st)
					st.reachable = false
				}
			default:
				ast.Inspect(node, func(child ast.Node) bool {
					if child == nil || child == node {
						return true
					}
					walk(child, st)
					return false
				})
			}
		}
		walk(f.file, stack)
		stack.pop()
	}
	return seen, dups
}

// TestScanCacheSignatureCoversReachableTypes pins the per-file scan cache key:
// facts about every type reachable from the file through struct fields
// (including embedded fields and slice/pointer element types) and through call
// results must key the cache too. A build subset where only such a reached
// type changes must not reuse another subset's cached scan.
func TestScanCacheSignatureCoversReachableTypes(t *testing.T) {
	parseFixtureFiles := func(t *testing.T, srcs map[string]string) (map[string]*ast.File, *token.FileSet) {
		t.Helper()
		fset := token.NewFileSet()
		files := make(map[string]*ast.File, len(srcs))
		names := make([]string, 0, len(srcs))
		for name := range srcs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			f, err := parser.ParseFile(fset, name, srcs[name], parser.ParseComments)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}
			files[name] = f
		}
		return files, fset
	}
	leafSources := func(common, caller string) map[string]string {
		return map[string]string{
			"common.go": common,
			"caller.go": caller,
			"leaf_off.go": `//go:build !tagon

package sample

type leaf = passthrough
`,
			"leaf_on.go": `//go:build tagon

package sample

type leaf = translator
`,
		}
	}
	// A fixture package whose two custom-tag subsets differ only in facts
	// reached through a field/return type: passthrough.tr does not translate,
	// translator.tr forwards its argument to i18n.T.
	const sharedLeafTypes = `
type passthrough struct{}

type translator struct{}

func (p passthrough) tr(s string) string { return s }

func (v translator) tr(s string) string { return i18n.T("en", s) }
`

	t.Run("NestedStructReceiverAcrossBuildTags", func(t *testing.T) {
		common := `package sample

import "binggantv/internal/i18n"

type widget struct{ Nested nested }

type nested struct{ Leaf leaf }
` + sharedLeafTypes
		caller := `package sample

func useNested() string {
	w := widget{}
	return w.Nested.Leaf.tr("t1_missing_tagged_nested_receiver")
}
`
		files, fset := parseFixtureFiles(t, leafSources(common, caller))
		typeCheckTestFixture(t, fset, "sample", []*ast.File{files["common.go"], files["caller.go"], files["leaf_off.go"]}, false)
		typeCheckTestFixture(t, fset, "sample", []*ast.File{files["common.go"], files["caller.go"], files["leaf_on.go"]}, false)
		found, _, errs := scanTranslationKeysInPackageFiles(fset, []parsedGoFile{
			{relPath: "common.go", file: files["common.go"], constraint: parseFileBuildConstraint(files["common.go"], "common.go")},
			{relPath: "caller.go", file: files["caller.go"], constraint: parseFileBuildConstraint(files["caller.go"], "caller.go")},
			{relPath: "leaf_off.go", file: files["leaf_off.go"], constraint: parseFileBuildConstraint(files["leaf_off.go"], "leaf_off.go")},
			{relPath: "leaf_on.go", file: files["leaf_on.go"], constraint: parseFileBuildConstraint(files["leaf_on.go"], "leaf_on.go")},
		})
		if len(errs) > 0 {
			t.Fatalf("unexpected scan errors: %v", errs)
		}
		if len(found["t1_missing_tagged_nested_receiver"]) == 0 {
			t.Fatalf("tag-on subset reused the tag-off cached scan and lost the nested receiver key: %v", found)
		}
	})

	t.Run("FieldElementAndResultTypeEdgesChangeSignature", func(t *testing.T) {
		common := `package sample

import "binggantv/internal/i18n"

type widget struct {
	ByField   viaField
	ByEmbed   viaEmbed
	BySlice   viaSlice
	ByPointer viaPointer
}

type viaField struct{ Leaf leaf }

type viaEmbed struct{ leaf }

type viaSlice struct{ Leaves []leaf }

type viaPointer struct{ Ptr *leaf }

func makeLeaf() leaf { var zero leaf; return zero }
` + sharedLeafTypes
		caller := `package sample

func useLeaf() string {
	w := widget{}
	v := makeLeaf()
	return w.ByField.Leaf.tr("field-edge") + v.tr("result-edge")
}
`
		files, _ := parseFixtureFiles(t, leafSources(common, caller))
		signatureFor := func(tagOn bool) uint64 {
			active := map[string]bool{
				"common.go":   true,
				"caller.go":   true,
				"leaf_off.go": !tagOn,
				"leaf_on.go":  tagOn,
			}
			pkgBindings := make(map[string]pkgBindingDecl)
			for name, file := range files {
				if active[name] {
					collectPkgFileBindings(file, pkgBindings)
				}
			}
			pkgRoot := newLexicalScopeStack(pkgBindings)
			env := newScanSubsetEnv(pkgBindings, pkgRoot)
			return env.signature(collectFileIdents(files["caller.go"]))
		}
		if got, want := signatureFor(true), signatureFor(false); got == want {
			t.Fatalf("cache signature ignored types reached only through fields/return types: both subsets hashed to %d", got)
		}
	})
}

func TestNoDuplicateSourceDictionaryKeys(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []struct {
		name string
		file *ast.File
	}
	for _, de := range entries {
		name := de.Name()
		if de.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", name, parseErr)
		}
		files = append(files, struct {
			name string
			file *ast.File
		}{name: name, file: file})
	}
	seen, dups := scanDuplicateSourceDictionaryKeys(fset, files)
	for _, d := range dups {
		t.Error(d)
	}
	if len(seen["dictEn"]) == 0 || len(seen["dictZhHant"]) == 0 {
		t.Fatalf("expected source dictionaries to be scanned, got dictEn=%d dictZhHant=%d", len(seen["dictEn"]), len(seen["dictZhHant"]))
	}
	// Verify indexed writes from catalog.go are tracked too.
	if _, ok := seen["dictEn"]["展开后的链接总长度超过上限（%d 字节）"]; !ok {
		t.Fatalf("expected indexed write from catalog.go to be recorded in seen[dictEn]")
	}
}

func TestDuplicateSourceDictionaryKeysDetectsIndexedWriteAndNamedFragment(t *testing.T) {
	const srcMain = `package i18n

var dictEn = map[string]string{
	"重复键": "first",
	"片段重复键": "orig",
	"别名片段键": "orig-alias",
	"外层赋值片段键": "orig-outer",
	"闭包写入键": "orig-iife",
	"并行旧键": "orig-par",
	"跨文件键": "orig-cross",
}

func makePair() (int, map[string]string) { return 0, nil }

func helperWithParam(dictEn map[string]string) {
	dictEn["重复键"] = "param-only"
}

func init() {
	const k = "重复键"
	dictEn[k] = "second"

	fk := "片段重复键"
	more := map[string]string{
		fk: "replacement",
	}
	fk = "不相关键"
	mergeInto(dictEn, more)

	srcFrag := map[string]string{"别名片段键": "alias-replacement"}
	aliasFrag := srcFrag
	mergeInto(dictEn, aliasFrag)

	var outerFrag map[string]string
	{
		outerFrag = map[string]string{"外层赋值片段键": "outer-replacement"}
	}
	mergeInto(dictEn, outerFrag)

	func() {
		dictEn["闭包写入键"] = "iife-replacement"
	}()

	pk := "并行旧键"
	pk, dictEn[pk] = "并行新键", "replacement-par"
	_ = pk

	// Local maps named dictEn (var, param, multi-return LHS) must NOT collide with package dictEn.
	func() {
		dictEn := map[string]string{"重复键": "local-only"}
		dictEn["重复键"] = "local-update"
		_ = dictEn
	}()
	func() {
		_, dictEn := makePair()
		dictEn["重复键"] = "multi-return-local"
	}()

	mergeInto(dictEn, crossFrag)
}
`
	const srcOther = `package i18n

var crossFrag = map[string]string{
	"跨文件键": "cross-replacement",
}
`
	fset := token.NewFileSet()
	fMain, err := parser.ParseFile(fset, "main.go", srcMain, 0)
	if err != nil {
		t.Fatalf("parse main fixture: %v", err)
	}
	fOther, err := parser.ParseFile(fset, "other.go", srcOther, 0)
	if err != nil {
		t.Fatalf("parse other fixture: %v", err)
	}
	typeCheckTestFixture(t, fset, "i18n", []*ast.File{fMain, fOther}, true)
	_, dups := scanDuplicateSourceDictionaryKeys(fset, []struct {
		name string
		file *ast.File
	}{
		{name: "main.go", file: fMain},
		{name: "other.go", file: fOther},
	})
	if len(dups) != 7 {
		t.Fatalf("expected 7 duplicates (indexed, init-time fragment, alias fragment, outer-assign fragment, IIFE write, parallel-assign, cross-file), got %v", dups)
	}
	joined := strings.Join(dups, "\n")
	if !strings.Contains(joined, "other.go:") {
		t.Fatalf("expected cross-file duplicate to cite other.go, got %v", dups)
	}
}

type fixtureImporter struct {
	base    types.Importer
	i18nPkg *types.Package
}

func newFixtureImporter(t *testing.T) types.Importer {
	t.Helper()
	const i18nStub = `package i18n

type Lang string

func T(setting, zhHans string) string { return zhHans }
func Tf(setting, zhHansFormat string, args ...any) string { return zhHansFormat }
func TForLang(lang Lang, zhHans string) string { return zhHans }
func Translator(setting string) func(string) string { return func(s string) string { return s } }
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "i18n_stub.go", i18nStub, 0)
	if err != nil {
		t.Fatalf("parse i18n stub: %v", err)
	}
	var conf types.Config
	pkg, err := conf.Check("binggantv/internal/i18n", fset, []*ast.File{f}, nil)
	if err != nil {
		t.Fatalf("typecheck i18n stub: %v", err)
	}
	return &fixtureImporter{base: importer.Default(), i18nPkg: pkg}
}

func (fi *fixtureImporter) Import(path string) (*types.Package, error) {
	if path == "binggantv/internal/i18n" {
		return fi.i18nPkg, nil
	}
	return fi.base.Import(path)
}

func typeCheckTestFixture(t *testing.T, fset *token.FileSet, pkgPath string, files []*ast.File, includeMergeIntoStub bool) {
	t.Helper()
	all := make([]*ast.File, 0, len(files)+1)
	all = append(all, files...)
	if includeMergeIntoStub {
		const stub = "package i18n\nfunc mergeInto(dst map[string]string, parts ...map[string]string) {}\n"
		sf, err := parser.ParseFile(fset, "merge_into_stub.go", stub, 0)
		if err != nil {
			t.Fatalf("parse mergeInto stub: %v", err)
		}
		all = append(all, sf)
	}
	conf := types.Config{Importer: newFixtureImporter(t)}
	if _, err := conf.Check(pkgPath, fset, all, nil); err != nil {
		t.Fatalf("fixture failed go/types check: %v", err)
	}
}

func TestReview6Regressions(t *testing.T) {
	t.Run("ArabicBidiIsolationRangesAndCounts", func(t *testing.T) {
		checks := []struct {
			key  string
			want []string
		}{
			{"请填写包含区间如 (0-9) 或 (0-f) 的备扫链接模板", []string{"\u2066(0-9)\u2069", "\u2066(0-f)\u2069"}},
			{"请填写有效的主机地址和端口（1-65535）", []string{"\u2066(1-65535)\u2069"}},
			{"已安装 %d / %d 个本地模型", []string{"\u2066%d / %d\u2069"}},
			{"已选 %d / %d 个频道", []string{"\u2066%d / %d\u2069"}},
			{"进度 %d / %d · 发现可用 %d 条 · 失败 %d", []string{"\u2066%d / %d\u2069"}},
			{"当前线路异常，自动切换至线路 %d/%d...", []string{"\u2066%d/%d\u2069"}},
		}
		for _, tc := range checks {
			got := TForLang(LangAr, tc.key)
			for _, sub := range tc.want {
				if !strings.Contains(got, sub) {
					t.Errorf("Arabic translation for %q = %q, missing bidi-isolated %q", tc.key, got, sub)
				}
			}
		}
	})

	t.Run("CCTVPreservedAcrossAllNonChineseLocales", func(t *testing.T) {
		const key = "例如：央视频道"
		for _, lang := range []Lang{LangEn, LangJa, LangDe, LangEs, LangPt, LangRu, LangAr, LangTh, LangTr, LangVi} {
			got := TForLang(lang, key)
			if !strings.Contains(got, "CCTV") {
				t.Errorf("%s translation for %q = %q, want CCTV preserved", lang, key, got)
			}
		}
	})

	t.Run("BreakContinueFixedPointFallthroughDeferAndShadowing", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

func breakAndContinue(lang string, cond bool, items []int) {
	k := "loop-init"
	for i := 0; i < 3; i++ {
		_ = i18n.T(lang, k)
		if cond {
			k = "loop-via-continue"
			continue
		}
	}

	sw := "sw-init"
	switch {
	case cond:
		sw = "sw-via-break"
		break
	default:
		sw = "sw-default"
	}
	_ = i18n.T(lang, sw)

	a, b, c := "rot-1", "rot-2", "rot-3"
	for _, x := range items {
		_ = x
		_ = i18n.T(lang, a)
		a, b = b, c
	}

	ft := "ft-entry"
	switch ft {
	case "ft-entry":
		ft = "ft-leaked"
		fallthrough
	case i18n.T(lang, ft):
		_ = i18n.T(lang, ft)
	}

	defer panic("boom")
	_ = i18n.T(lang, "after-defer-panic")
}

func shadowedNamedResult(lang string) (i18n struct{ T func(string, string) string }) {
	_ = i18n.T(lang, "false-named-result")
	return i18n
}

func shadowedWrapperBody(lang string) {
	w := func(i18n struct{ T func(string, string) string }) string {
		return i18n.T(lang, "false-wrapper-param")
	}
	_ = w
	trLocal := func(k string) string {
		i18n := struct{ T func(string, string) string }{}
		return i18n.T(lang, k)
	}
	_ = trLocal("false-wrapper-local")
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "sample.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{f}, false)
		found, _, scanErrs := scanTranslationKeysInFile(fset, f, "sample.go", nil)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		wantPresent := []string{
			"loop-init",
			"loop-via-continue",
			"sw-via-break",
			"sw-default",
			"rot-1",
			"rot-2",
			"rot-3",
			"ft-entry",
			"ft-leaked",
			"after-defer-panic",
		}
		for _, k := range wantPresent {
			if len(found[k]) == 0 {
				t.Errorf("expected key %q to be found, got keys=%v", k, found)
			}
		}
		// ft-leaked must only be recorded at the case body call, NOT at the case expression!
		if locs := found["ft-leaked"]; len(locs) != 1 {
			t.Errorf("expected ft-leaked at 1 location (case body only, not case expression), got %v", locs)
		}
		wantAbsent := []string{
			"false-named-result",
			"false-wrapper-param",
			"false-wrapper-local",
		}
		for _, k := range wantAbsent {
			if len(found[k]) > 0 {
				t.Errorf("expected shadowed key %q NOT to be recorded, got %v", k, found[k])
			}
		}
	})

	t.Run("DuplicateScannerInitializerClosureAndForwardAlias", func(t *testing.T) {
		const src = `package i18n

var dictEn = map[string]string{
	"init-closure-key": "orig1",
	"forward-alias-key": "orig2",
}

var _ = func() int {
	dictEn["init-closure-key"] = "dup1"
	return 0
}()

var aliasBefore = laterFrag

func init() {
	mergeInto(dictEn, aliasBefore)
}

var laterFrag = map[string]string{
	"forward-alias-key": "dup2",
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "dup.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "i18n", []*ast.File{f}, true)
		_, dups := scanDuplicateSourceDictionaryKeys(fset, []struct {
			name string
			file *ast.File
		}{{name: "dup.go", file: f}})
		if len(dups) != 2 {
			t.Fatalf("expected 2 duplicates (initializer closure + forward alias), got %v", dups)
		}
	})

	t.Run("FormatArgSpecWidthArgReuse", func(t *testing.T) {
		spec, err := parseFormatArgSpec("%[1]*[1]T %[1]d")
		if err != nil {
			t.Fatalf("expected %%[1]*[1]T %%[1]d to be valid, got err: %v", err)
		}
		want := []string{"1:*width+T+d"}
		if !slices.Equal(spec, want) {
			t.Fatalf("spec = %v, want %v", spec, want)
		}
		// Ensure Go fmt itself agrees this format string is valid with 1 int arg.
		if rendered := fmt.Sprintf("%[1]*[1]T %[1]d", 4); strings.Contains(rendered, "%!") {
			t.Fatalf("fmt.Sprintf unexpectedly failed: %q", rendered)
		}
		// Review #9: with no call-site types the parser must accept %s for an
		// integer-compatible argument because named integer types can implement
		// fmt.Stringer. Concrete types narrow that acceptance when known.
		if _, err := parseFormatArgSpec("%[1]*[1]T %[1]s"); err != nil {
			t.Fatalf("expected category-level acceptance for %q, got: %v", "%[1]*[1]T %[1]s", err)
		}
		if rendered := fmt.Sprintf("%[1]*[1]T %[1]s", time.Duration(4)); strings.Contains(rendered, "%!") {
			t.Fatalf("fmt.Sprintf unexpectedly failed for Duration: %q", rendered)
		}
		var plainInt any = 4
		if rendered := fmt.Sprintf("%[1]*[1]T %[1]s", plainInt); !strings.Contains(rendered, "%!") {
			t.Fatalf("expected plain int to be rejected by fmt, got: %q", rendered)
		}
		if err := validateFormatWithConcreteTypes("%[1]*[1]T %[1]s", map[int]string{1: "int"}); err == nil {
			t.Fatalf("expected concrete plain-int validation to fail")
		}
		if err := validateFormatWithConcreteTypes("%[1]*[1]T %[1]s", map[int]string{1: "time.Duration"}); err != nil {
			t.Fatalf("expected concrete Duration validation to succeed: %v", err)
		}
	})
}

func TestReview7Regressions(t *testing.T) {
	t.Run("ArabicBidiExtensionsAndShortcuts", func(t *testing.T) {
		checks := []struct {
			key  string
			want []string
		}{
			{"在同一局域网下的浏览器打开以下带临时令牌的地址上传 .m3u / .txt：", []string{"\u2066.m3u\u2069", "\u2066.txt\u2069"}},
			{"导出备份 (.json)", []string{"\u2066.json\u2069"}},
			{"快速播放 (⌘L)", []string{"\u2066⌘L\u2069"}},
			{"打开设置 (⌘,)", []string{"\u2066⌘,\u2069"}},
			{"加载本地字幕 (.srt/.vtt/.ass)...", []string{"\u2066.srt/.vtt/.ass\u2069"}},
		}
		for _, tc := range checks {
			got := TForLang(LangAr, tc.key)
			for _, sub := range tc.want {
				if !strings.Contains(got, sub) {
					t.Errorf("Arabic translation for %q = %q, missing bidi-isolated %q", tc.key, got, sub)
				}
			}
		}
	})

	t.Run("LiveCaptionListeningExplicitSpeechObject", func(t *testing.T) {
		const key = "AI 实时字幕监听中..."
		if got := TForLang(LangAr, key); !strings.Contains(got, "للكلام") {
			t.Errorf("ar live-caption status = %q, want explicit speech object", got)
		}
		if got := TForLang(LangTr, key); !strings.Contains(got, "ses") {
			t.Errorf("tr live-caption status = %q, want explicit speech/audio object", got)
		}
		if got := TForLang(LangVi, key); !strings.Contains(got, "giọng nói") {
			t.Errorf("vi live-caption status = %q, want explicit speech object", got)
		}
	})

	t.Run("GotoShadowedPanicRangeTypeShadowAndParens", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

func panic(string) {}

type fakePkg struct{}

func (fakePkg) T(string, string) string { return "" }

func sample(lang string, m map[string]int) {
	goto done
	_ = i18n.T(lang, "dead-between-goto-and-label")
done:
	_ = i18n.T(lang, "goto-key")

	panic("not-builtin")
	_ = i18n.T(lang, "after-shadowed-panic")

	k := "stale-range"
	for _, k = range []string{"actual"} {
		_ = i18n.T(lang, k)
	}
	for m[i18n.T(lang, "range-index")] = range []string{"x"} {
	}

	w := func(s string) string {
		type i18n = fakePkg
		return i18n.T(fakePkg{}, lang, s)
	}
	_ = w("fake-type-shadow-wrapper")

	_ = (i18n.T)(lang, "parenthesized-call")
	_ = (i18n.Translator(lang))("parenthesized-translator")
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "sample7.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{f}, false)
		pkgBindings := make(map[string]pkgBindingDecl)
		collectPkgFileBindings(f, pkgBindings)
		found, _, scanErrs := scanTranslationKeysInFile(fset, f, "sample7.go", pkgBindings)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		for _, want := range []string{"goto-key", "after-shadowed-panic", "range-index", "parenthesized-call", "parenthesized-translator"} {
			if len(found[want]) == 0 {
				t.Errorf("expected key %q to be recorded, got %v", want, found)
			}
		}
		for _, bad := range []string{"dead-between-goto-and-label", "stale-range", "fake-type-shadow-wrapper"} {
			if len(found[bad]) > 0 {
				t.Errorf("expected key %q NOT to be recorded, got %v", bad, found[bad])
			}
		}
	})

	t.Run("DuplicateScannerParensBranchesAliasesLHSAndShadowedMerge", func(t *testing.T) {
		const src = `package i18n

var dictEn = (map[string]string{
	"paren-dup": "orig1",
	"branch-dup": "orig2",
	"after-if-init-dup": "orig3",
	"alias-write-dup": "orig4",
	"lhs-iife-dup": "orig5",
	"shadow-merge-key": "orig6",
})

func init() {
	frag := map[string]string{"paren-dup": "dup1"}
	mergeInto(dictEn, (frag))

	var f map[string]string
	if true {
		f = map[string]string{"branch-dup": "dup2"}
	} else {
		f = map[string]string{"unique-else-key": "ok"}
	}
	mergeInto(dictEn, f)

	if dictEn := map[string]string{}; len(dictEn) == 0 {
		dictEn["after-if-init-dup"] = "local-only"
	}
	mergeInto(dictEn, map[string]string{"after-if-init-dup": "dup3"})

	d := dictEn
	d["alias-write-dup"] = "dup4"

	m := map[string]int{}
	m[func() string {
		dictEn["lhs-iife-dup"] = "dup5"
		return "x"
	}()] = 1

	mergeInto := func(dst map[string]string, src map[string]string) {}
	mergeInto(dictEn, map[string]string{"shadow-merge-key": "not-real"})
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "dup7.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "i18n", []*ast.File{f}, true)
		_, dups := scanDuplicateSourceDictionaryKeys(fset, []struct {
			name string
			file *ast.File
		}{{name: "dup7.go", file: f}})
		if len(dups) != 5 {
			t.Fatalf("expected 5 duplicates (paren, branch, after-if-init, alias-write, lhs-iife; excluding shadowed mergeInto), got %v", dups)
		}
	})

	t.Run("FormatArgSpecPointerAndSliceCompatibility", func(t *testing.T) {
		if _, err := parseFormatArgSpec("%[1]p %[1]x"); err != nil {
			t.Fatalf("expected %%[1]p %%[1]x to succeed, got: %v", err)
		}
		if _, err := parseFormatArgSpec("%[1]p %[1]s"); err != nil {
			t.Fatalf("expected %%[1]p %%[1]s to succeed, got: %v", err)
		}
		n := 42
		if s := fmt.Sprintf("%[1]p %[1]x", &n); strings.Contains(s, "%!") {
			t.Fatalf("Go fmt failed for pointer p+x: %q", s)
		}
		if s := fmt.Sprintf("%[1]p %[1]s", []byte("text")); strings.Contains(s, "%!") {
			t.Fatalf("Go fmt failed for slice p+s: %q", s)
		}
		// Width/precision * still requires integer-compatible verbs.
		if _, err := parseFormatArgSpec("%[1]*[1]p"); err == nil {
			t.Fatalf("expected %q to fail", "%[1]*[1]p")
		}
	})
}

func TestReview8Regressions(t *testing.T) {
	t.Run("ArabicExportFilenamesPureASCIIWithLiteralExtension", func(t *testing.T) {
		for _, key := range []string{"我的收藏.m3u", "扫源结果.m3u", "选中频道.m3u"} {
			got := TForLang(LangAr, key)
			if !strings.HasSuffix(got, ".m3u") {
				t.Errorf("ar filename for %q = %q, must end in literal .m3u", key, got)
			}
			for _, r := range got {
				if r > 0x7f {
					t.Errorf("ar filename for %q = %q contains non-ASCII rune %U (risks RTL extension reordering or bidi controls in OS filename)", key, got, r)
				}
			}
		}
	})

	t.Run("LiveCaptionListeningExplicitSpeechAcrossAllLocales", func(t *testing.T) {
		const key = "AI 实时字幕监听中..."
		checks := []struct {
			lang Lang
			want string
		}{
			{LangEn, "speech"},
			{LangDe, "Sprache"},
			{LangJa, "音声"},
			{LangPt, "Ouvindo fala"},
			{LangEs, "voz"},
			{LangTh, "เสียงพูด"},
			{LangRu, "речи"},
			{LangAr, "للكلام"},
			{LangTr, "ses"},
			{LangVi, "giọng nói"},
		}
		for _, tc := range checks {
			got := TForLang(tc.lang, key)
			if !strings.Contains(got, tc.want) {
				t.Errorf("%s live-caption status = %q, want substring %q", tc.lang, got, tc.want)
			}
		}
	})

	t.Run("GotoBackwardAndSwitchTypeSwitchSelectForward", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

func gotoCases(lang string, cond bool, x any, ch chan int) {
	k := "backward-first"
again:
	_ = i18n.T(lang, k)
	if cond {
		k = "backward-second"
		goto again
	}

	switch {
	case cond:
		goto swDone
		_ = i18n.T(lang, "dead-switch")
	swDone:
		_ = i18n.T(lang, "alive-switch")
	}

	switch x.(type) {
	case int:
		goto tsDone
		_ = i18n.T(lang, "dead-typeswitch")
	tsDone:
		_ = i18n.T(lang, "alive-typeswitch")
	}

	select {
	case <-ch:
		goto selDone
		_ = i18n.T(lang, "dead-select")
	selDone:
		_ = i18n.T(lang, "alive-select")
	}
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "goto8.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{f}, false)
		found, _, scanErrs := scanTranslationKeysInFile(fset, f, "goto8.go", nil)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		for _, want := range []string{"backward-first", "backward-second", "alive-switch", "alive-typeswitch", "alive-select"} {
			if len(found[want]) == 0 {
				t.Errorf("expected key %q to be recorded, got %v", want, found)
			}
		}
		for _, bad := range []string{"dead-switch", "dead-typeswitch", "dead-select"} {
			if len(found[bad]) > 0 {
				t.Errorf("expected dead key %q NOT to be recorded, got %v", bad, found[bad])
			}
		}
	})

	t.Run("ParenLHSWrappersReceiversClosuresTypeParamsAndCorrelatedBranches", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

type widget struct{}

func (widget) tr(s string) string { return s }

type app struct{}

func (*app) tr(s string) string { return s }

type box[T interface{ T(string, string) string }] struct{}

func (b *box[i18n]) recvTypeParam(v i18n, lang string) {
	_ = i18n.T(v, lang, "recv-type-param-shadow")
}

func fnTypeParam[i18n interface{ T(string, string) string }](v i18n, lang string) {
	_ = i18n.T(v, lang, "fn-type-param-shadow")
}

func scannerChecks(lang string, cond bool, a *app, m map[string]int) {
	// Parenthesized assignment & range LHS targets.
	k := "stale-paren-assign"
	(k) = "paren-assign-new"
	_ = i18n.T(lang, k)

	rk := "stale-paren-range"
	for _, (rk) = range []string{"x"} {
		_ = i18n.T(lang, rk)
	}

	// Wrapper using i18n.Translator(...) and range LHS, plus non-passthrough fixed wrapper.
	tw := func(s string) string { return i18n.Translator(lang)(s) }
	_ = tw("translator-wrapper-key")

	rw := func(s string) string {
		for m[i18n.T(lang, s)] = range []string{"x"} {
		}
		return ""
	}
	_ = rw("range-lhs-wrapper-key")

	fixed := func(s string) string { return i18n.T(lang, "fixed-wrapper-literal") }
	_ = fixed("ignored-fixed-arg")

	// Unrelated widget{}.tr(...) must NOT match; known app receiver a.tr(...) MUST match.
	_ = widget{}.tr("ignored-widget-literal")
	var w widget
	_ = w.tr("ignored-widget-var")
	_ = a.tr("app-receiver-tr-key")

	// Correlated branches: p+q must produce ONLY "ab" and "cd", never "ad" or "cb".
	p, q := "a", "b"
	if cond {
		p, q = "c", "d"
	}
	_ = i18n.T(lang, p+q)

	// Locally bound closure evaluates captured variable at call time, not declaration time.
	ck := "old-closure-val"
	run := func() {
		_ = i18n.T(lang, ck)
	}
	ck = "new-closure-val"
	run()
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "sample8.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{f}, false)
		found, _, scanErrs := scanTranslationKeysInFile(fset, f, "sample8.go", nil)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		for _, want := range []string{
			"paren-assign-new",
			"translator-wrapper-key",
			"range-lhs-wrapper-key",
			"fixed-wrapper-literal",
			"app-receiver-tr-key",
			"ab",
			"cd",
			"new-closure-val",
		} {
			if len(found[want]) == 0 {
				t.Errorf("expected key %q to be recorded, got %v", want, found)
			}
		}
		for _, bad := range []string{
			"stale-paren-assign",
			"stale-paren-range",
			"ignored-fixed-arg",
			"ignored-widget-literal",
			"ignored-widget-var",
			"recv-type-param-shadow",
			"fn-type-param-shadow",
			"ad",
			"cb",
			"old-closure-val",
		} {
			if len(found[bad]) > 0 {
				t.Errorf("expected key %q NOT to be recorded, got %v", bad, found[bad])
			}
		}
	})

	t.Run("CrossFileTranslatorAndBuildConstraintIsolation", func(t *testing.T) {
		const srcCommon = `package sample

import "binggantv/internal/i18n"

var pkgTranslate = i18n.Translator("en")
`
		const srcUse = `package sample

func useCrossFile() {
	_ = pkgTranslate("cross-file-translator-key")
}
`
		const srcWin = `//go:build windows

package sample

func panic(string) {}
`
		const srcLinux = `//go:build linux

package sample

import "binggantv/internal/i18n"

func linuxOnly(lang string) {
	panic("boom")
	_ = i18n.T(lang, "dead-after-linux-panic")
}
`
		fset := token.NewFileSet()
		fCommon, err := parser.ParseFile(fset, "common.go", srcCommon, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse common: %v", err)
		}
		fUse, err := parser.ParseFile(fset, "use.go", srcUse, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse use: %v", err)
		}
		fWin, err := parser.ParseFile(fset, "helper_windows.go", srcWin, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse win: %v", err)
		}
		fLinux, err := parser.ParseFile(fset, "helper_linux.go", srcLinux, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse linux: %v", err)
		}
		// Type-check both build configurations independently.
		typeCheckTestFixture(t, fset, "sample", []*ast.File{fCommon, fUse, fWin}, false)
		typeCheckTestFixture(t, fset, "sample", []*ast.File{fCommon, fUse, fLinux}, false)

		found, _, scanErrs := scanTranslationKeysInPackageFiles(fset, []parsedGoFile{
			{relPath: "common.go", file: fCommon, constraint: parseFileBuildConstraint(fCommon, "common.go")},
			{relPath: "use.go", file: fUse, constraint: parseFileBuildConstraint(fUse, "use.go")},
			{relPath: "helper_windows.go", file: fWin, constraint: parseFileBuildConstraint(fWin, "helper_windows.go")},
			{relPath: "helper_linux.go", file: fLinux, constraint: parseFileBuildConstraint(fLinux, "helper_linux.go")},
		})
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		if len(found["cross-file-translator-key"]) == 0 {
			t.Errorf("expected cross-file-translator-key to be recorded, got %v", found)
		}
		if len(found["dead-after-linux-panic"]) > 0 {
			t.Errorf("windows func panic(string) polluted linux build context: %v", found["dead-after-linux-panic"])
		}
	})

	t.Run("SwitchOver33KeysAndOverflowDiagnostic", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("package sample\nimport \"binggantv/internal/i18n\"\nfunc bigSwitch(lang string, n int) {\n\tvar k string\n\tswitch n {\n")
		for i := 1; i <= 35; i++ {
			fmt.Fprintf(&sb, "\tcase %d:\n\t\tk = \"sw-key-%02d\"\n", i, i)
		}
		sb.WriteString("\t}\n\t_ = i18n.T(lang, k)\n}\n")

		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "switch35.go", sb.String(), 0)
		if err != nil {
			t.Fatalf("parse switch35: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{f}, false)
		found, _, scanErrs := scanTranslationKeysInFile(fset, f, "switch35.go", nil)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors on 35-case switch: %v", scanErrs)
		}
		for i := 1; i <= 35; i++ {
			want := fmt.Sprintf("sw-key-%02d", i)
			if len(found[want]) == 0 {
				t.Errorf("35-case switch dropped key %q", want)
			}
		}

		// Exceeding maxTrackedPathStates (2^9 = 512 > 256) must emit a diagnostic in scanErrs.
		var ov strings.Builder
		ov.WriteString("package sample\nimport \"binggantv/internal/i18n\"\nfunc explode(lang string, cond bool) {\n")
		for i := 0; i < 9; i++ {
			fmt.Fprintf(&ov, "\tv%d := \"a%d\"\n\tif cond {\n\t\tv%d = \"b%d\"\n\t}\n", i, i, i, i)
		}
		ov.WriteString("\t_ = i18n.T(lang, v0+v1+v2+v3+v4+v5+v6+v7+v8)\n}\n")
		fOv, err := parser.ParseFile(fset, "overflow.go", ov.String(), 0)
		if err != nil {
			t.Fatalf("parse overflow: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{fOv}, false)
		_, _, ovErrs := scanTranslationKeysInFile(fset, fOv, "overflow.go", nil)
		if len(ovErrs) == 0 {
			t.Fatalf("expected scan error diagnostic when tracked path state cap is exceeded, got none")
		}
	})

	t.Run("DuplicateScannerControlFlowMapWriteFormsParensAndFuncLits", func(t *testing.T) {
		const src = `package i18n

var dictEn = map[string]string{
	"fallthrough-dup": "orig1",
	"loop-backedge-dup": "orig2",
	"range-paren-dup": "orig3",
	"frag-write-dup": "orig4",
	"replace-map-dup": "orig5",
	"paren-alias-dup": "orig6",
	"called-lit-dup": "orig7",
	"discarded-lit-key": "orig8",
	"after-break-dead": "orig9",
}

func discard(fn func()) {}

func init() {
	// Switch fallthrough carries alias state into next case.
	var ftTarget map[string]string
	switch 1 {
	case 1:
		ftTarget = dictEn
		fallthrough
	case 2:
		ftTarget["fallthrough-dup"] = "dup1"
	}

	// Loop backedge carries alias state across iterations.
	var loopTarget map[string]string
	for i := 0; i < 2; i++ {
		if loopTarget != nil {
			loopTarget["loop-backedge-dup"] = "dup2"
		}
		loopTarget = dictEn
	}

	// Dead statement after unconditional break must not fabricate a duplicate.
	for i := 0; i < 1; i++ {
		break
		dictEn["after-break-dead"] = "dead"
	}

	// Parenthesized indexed write in range statement.
	for _, (dictEn["range-paren-dup"]) = range []string{"dup3"} {
	}

	// Indexed write to tracked fragment variable before mergeInto.
	frag := map[string]string{}
	frag["frag-write-dup"] = "dup4"
	mergeInto(dictEn, frag)

	// Parenthesized alias assignment + parenthesized indexed write.
	var m map[string]string
	(m) = dictEn
	(m)["paren-alias-dup"] = "dup6"

	// Replacing primary dictionary map registers its literal keys.
	dictEn = map[string]string{"replace-map-dup": "dup5"}

	// Locally bound FuncLit called vs bare FuncLit argument passed to unknown function.
	run := func() {
		dictEn["called-lit-dup"] = "dup7"
	}
	run()
	discard(func() {
		dictEn["discarded-lit-key"] = "not-called"
	})
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "dup8.go", src, 0)
		if err != nil {
			t.Fatalf("parse dup8: %v", err)
		}
		typeCheckTestFixture(t, fset, "i18n", []*ast.File{f}, true)
		_, dups := scanDuplicateSourceDictionaryKeys(fset, []struct {
			name string
			file *ast.File
		}{{name: "dup8.go", file: f}})
		joined := strings.Join(dups, "\n")
		for _, want := range []string{
			"fallthrough-dup",
			"loop-backedge-dup",
			"range-paren-dup",
			"frag-write-dup",
			"replace-map-dup",
			"paren-alias-dup",
			"called-lit-dup",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("expected duplicate %q to be detected; dups=%v", want, dups)
			}
		}
		for _, bad := range []string{"discarded-lit-key", "after-break-dead"} {
			if strings.Contains(joined, bad) {
				t.Errorf("expected %q NOT to be reported as duplicate; dups=%v", bad, dups)
			}
		}
		if len(dups) != 7 {
			t.Fatalf("expected exactly 7 duplicates, got %d: %v", len(dups), dups)
		}
	})

	t.Run("FormatArgSpecSliceVerbIntersection", func(t *testing.T) {
		for _, valid := range []string{
			"%[1]s %[1]d",
			"%[1]p %[1]s %[1]d",
			"%[1]*[1]T %[1]d",
			// Review #9: a named integer type such as time.Duration implements
			// fmt.Stringer, so the same argument may serve as *width and %s.
			"%[1]*[1]s",
		} {
			if _, err := parseFormatArgSpec(valid); err != nil {
				t.Fatalf("expected %q to succeed, got: %v", valid, err)
			}
		}
		// Verify Go fmt agrees on []byte("abc") for slice verb combinations.
		if s := fmt.Sprintf("%[1]s %[1]d", []byte("abc")); s != "abc [97 98 99]" {
			t.Fatalf("unexpected fmt.Sprintf result: %q", s)
		}
		if s := fmt.Sprintf("%[1]p %[1]s %[1]d", []byte("abc")); strings.Contains(s, "%!") {
			t.Fatalf("unexpected fmt.Sprintf error: %q", s)
		}
		if s := fmt.Sprintf("%[1]*[1]s", time.Duration(3)); strings.Contains(s, "%!") {
			t.Fatalf("unexpected fmt.Sprintf error for Duration: %q", s)
		}
		for _, invalid := range []string{
			"%[1]*[1]p",
			"%[1]t %[1]d",
			"%[1]f %[1]s",
			"%[1]p %[1]t %[1]s",
		} {
			if spec, err := parseFormatArgSpec(invalid); err == nil {
				t.Fatalf("expected %q to fail, got spec=%v", invalid, spec)
			}
		}
	})
}

func TestReview9Regressions(t *testing.T) {
	t.Run("ArabicExportNoticesIsolateAbsolutePath", func(t *testing.T) {
		for _, key := range []string{
			"已导出 %d 个频道到 %s",
			"已导出 %d 个频道到 %s，已跳过 %d 个无法解析的频道",
			"已导出扫源结果到 %s",
			"已导出备份到 %s",
		} {
			got := TForLang(LangAr, key)
			if !strings.Contains(got, "⁦%s⁩") {
				t.Errorf("ar export notice %q = %q, want the path placeholder wrapped in LRI/PDI", key, got)
			}
		}
	})

	t.Run("ArabicScanResultsTitleIsolatesTimestamp", func(t *testing.T) {
		const key = "扫源结果 (%s · %s)"
		got := TForLang(LangAr, key)
		if !strings.Contains(got, "(⁨%s⁩ · ⁦%s⁩)") {
			t.Errorf("ar scan-results title = %q, want the label isolated with FSI/PDI and the timestamp with LRI/PDI", got)
		}
	})

	t.Run("GermanLiveCaptionWording", func(t *testing.T) {
		const key = "AI 实时字幕监听中..."
		got := TForLang(LangDe, key)
		if !strings.Contains(got, "Sprache wird für KI-Live-Untertitel") {
			t.Errorf("de live-caption status = %q, want the language-as-subject wording", got)
		}
		if strings.Contains(got, "Hört auf Sprache") {
			t.Errorf("de live-caption status = %q, still uses the old listening wording", got)
		}
	})

	t.Run("TranslationClosureCaptureIdentitySyncWritesAndDefer", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

func closureIdentity(lang string) {
	key := "外层捕获键"
	run := func() {
		_ = i18n.T(lang, key)
	}
	{
		key := "内层遮蔽键"
		_ = key
		run()
	}
	_ = i18n.T(lang, key)
}

func syncWrites(lang string) {
	k := "同步旧键"
	func() {
		k = "同步新键"
	}()
	_ = i18n.T(lang, k)

	named := func() {
		k = "命名闭包写入键"
	}
	named()
	_ = i18n.T(lang, k)
}

func deferredExit(lang string) {
	k := "延迟注册键"
	defer func() {
		_ = i18n.T(lang, k)
	}()
	k = "延迟退出键"
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "closure9.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{f}, false)
		found, _, scanErrs := scanTranslationKeysInFile(fset, f, "closure9.go", nil)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		for _, want := range []string{"外层捕获键", "同步新键", "命名闭包写入键", "延迟退出键"} {
			if len(found[want]) == 0 {
				t.Errorf("expected key %q to be recorded, got %v", want, found)
			}
		}
		for _, bad := range []string{"内层遮蔽键", "同步旧键", "延迟注册键"} {
			if len(found[bad]) > 0 {
				t.Errorf("expected key %q NOT to be recorded, got %v", bad, found[bad])
			}
		}
	})

	t.Run("AliasedWrapperParameters", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

func aliasedWrapper(lang string) {
	message := "别名参数键"
	run := func(trLang, s string) string {
		return i18n.T(trLang, s)
	}
	alias := run
	_ = alias("en", message)
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "alias9.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{f}, false)
		found, _, scanErrs := scanTranslationKeysInFile(fset, f, "alias9.go", nil)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		if len(found["别名参数键"]) == 0 {
			t.Errorf("expected aliased wrapper argument to be recorded, got %v", found)
		}
	})

	t.Run("ReceiverTypeAndMethodResolution", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

type widget struct{}

func (widget) tr(s string) string { return s }

type appSettings struct{ language string }

type app struct{ settings appSettings }

func (a *app) tr(s string) string { return i18n.T(a.settings.language, s) }

type host struct{ inner *app }

func receivers(w widget, actual *app, h host) {
	var local app
	_ = w.tr("伪接收键")
	_ = actual.tr("真接收键")
	_ = h.inner.tr("字段接收键")
	_ = local.tr("局部接收键")
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "recv9.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{f}, false)
		found, _, scanErrs := scanTranslationKeysInFile(fset, f, "recv9.go", nil)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		for _, want := range []string{"真接收键", "字段接收键", "局部接收键"} {
			if len(found[want]) == 0 {
				t.Errorf("expected receiver key %q to be recorded, got %v", want, found)
			}
		}
		if len(found["伪接收键"]) > 0 {
			t.Errorf("expected non-forwarding receiver key NOT to be recorded, got %v", found["伪接收键"])
		}
	})

	t.Run("CrossFileWrapperChainAliasAndBranchCloning", func(t *testing.T) {
		const srcDirect = `package sample

import "binggantv/internal/i18n"

func directWrap(s string) string { return i18n.T("en", s) }

var wrapAlias = directWrap
`
		const srcChain1 = `package sample

func chain1(s string) string { return directWrap(s) }
`
		const srcChain2 = `package sample

func chain2(s string) string { return chain1(s) }
`
		const srcBranch = `package sample

import "binggantv/internal/i18n"

var branchFlag bool

func branchWrap(s string) string {
	if branchFlag {
		return s
	} else {
		return i18n.T("en", s)
	}
}

var switchMode int

func switchWrap(s string) string {
	switch switchMode {
	case 0:
		return s
	case 1:
		return i18n.T("en", s)
	}
	return s
}

var selectCh chan int

func selectWrap(s string) string {
	select {
	case <-selectCh:
		return s
	case selectCh <- 1:
		return i18n.T("en", s)
	}
}

func genDeclWrap(s string) string {
	tr1 := i18n.Translator("en")
	var tr2 = tr1
	return tr2(s)
}

func branchAliasWrap(s string) string {
	w := i18n.Translator("en")
	if branchFlag {
		w = func(k string) string { return k }
	} else {
		return w(s)
	}
	return s
}

func switchAliasWrap(s string) string {
	w := i18n.Translator("en")
	switch switchMode {
	case 0:
		w = func(k string) string { return k }
	case 1:
		return w(s)
	}
	return s
}

func selectAliasWrap(s string) string {
	w := i18n.Translator("en")
	select {
	case <-selectCh:
		w = func(k string) string { return k }
	case selectCh <- 1:
		return w(s)
	}
	return s
}
`
		const srcUse = `package sample

func useWrappers() {
	_ = chain2("跨文件链式包装键")
	_ = wrapAlias("变量别名包装键")
	_ = branchWrap("分支包装键")
	_ = switchWrap("开关包装键")
	_ = selectWrap("选择包装键")
	_ = genDeclWrap("包装变量别名键")
	_ = branchAliasWrap("分支别名包装键")
	_ = switchAliasWrap("开关别名包装键")
	_ = selectAliasWrap("选择别名包装键")
}
`
		fset := token.NewFileSet()
		parseFixture := func(name, src string) *ast.File {
			f, err := parser.ParseFile(fset, name, src, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}
			return f
		}
		fDirect := parseFixture("direct9.go", srcDirect)
		fChain1 := parseFixture("chain1_9.go", srcChain1)
		fChain2 := parseFixture("chain2_9.go", srcChain2)
		fBranch := parseFixture("branch9.go", srcBranch)
		fUse := parseFixture("use9.go", srcUse)
		typeCheckTestFixture(t, fset, "sample", []*ast.File{fDirect, fChain1, fChain2, fBranch, fUse}, false)

		pkgBindings := make(map[string]pkgBindingDecl)
		for _, f := range []*ast.File{fDirect, fChain1, fChain2, fBranch, fUse} {
			collectPkgFileBindings(f, pkgBindings)
		}
		found, _, scanErrs := scanTranslationKeysInFile(fset, fUse, "use9.go", pkgBindings)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		for _, want := range []string{"跨文件链式包装键", "变量别名包装键", "分支包装键", "开关包装键", "选择包装键", "包装变量别名键", "分支别名包装键", "开关别名包装键", "选择别名包装键"} {
			if len(found[want]) == 0 {
				t.Errorf("expected wrapper key %q to be recorded, got %v", want, found)
			}
		}
	})

	t.Run("OSBuildTagImplicationsAndCustomTagGrouping", func(t *testing.T) {
		if !goosSatisfiesTag("android", "linux") {
			t.Error("android must satisfy the linux build tag")
		}
		if !goosSatisfiesTag("ios", "darwin") {
			t.Error("ios must satisfy the darwin build tag")
		}
		if !goosSatisfiesTag("illumos", "solaris") {
			t.Error("illumos must satisfy the solaris build tag")
		}

		const srcLinuxKey = `//go:build linux

package sample

import "binggantv/internal/i18n"

func linuxTranslate(s string) string { return i18n.T("en", s) }
`
		const srcAndroidCall = `//go:build android

package sample

func androidCall() string {
	return linuxTranslate("android-linux-cross-tag-key")
}
`
		fset := token.NewFileSet()
		fLinux, err := parser.ParseFile(fset, "key_linux.go", srcLinuxKey, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse linux fixture: %v", err)
		}
		fAndroid, err := parser.ParseFile(fset, "call_android.go", srcAndroidCall, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse android fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{fLinux, fAndroid}, false)
		found, _, scanErrs := scanTranslationKeysInPackageFiles(fset, []parsedGoFile{
			{relPath: "key_linux.go", file: fLinux, constraint: parseFileBuildConstraint(fLinux, "key_linux.go")},
			{relPath: "call_android.go", file: fAndroid, constraint: parseFileBuildConstraint(fAndroid, "call_android.go")},
		})
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		if len(found["android-linux-cross-tag-key"]) == 0 {
			t.Errorf("expected android build to activate the linux-tagged wrapper, got %v", found)
		}

		// 11 custom tags force the witness-based grouping path; the two files
		// below are co-active only when truth assignments satisfy both.
		const srcCustomWrapper = `//go:build ct1 && ct2 && ct3 && ct4 && ct5 && ct6

package sample

import "binggantv/internal/i18n"

func customTranslate(s string) string { return i18n.T("en", s) }
`
		const srcCustomCall = `//go:build ct1 && ct2 && ct3 && ct4 && ct5 && ct6 && ct7 && ct8 && ct9 && ct10 && ct11

package sample

func customCall() string {
	return customTranslate("custom-tag-witness-key")
}
`
		fWrapper, err := parser.ParseFile(fset, "wrap_custom.go", srcCustomWrapper, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse custom wrapper: %v", err)
		}
		fCall, err := parser.ParseFile(fset, "call_custom.go", srcCustomCall, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse custom call: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{fWrapper, fCall}, false)
		foundCustom, _, customErrs := scanTranslationKeysInPackageFiles(fset, []parsedGoFile{
			{relPath: "wrap_custom.go", file: fWrapper, constraint: parseFileBuildConstraint(fWrapper, "wrap_custom.go")},
			{relPath: "call_custom.go", file: fCall, constraint: parseFileBuildConstraint(fCall, "call_custom.go")},
		})
		if len(customErrs) > 0 {
			t.Fatalf("unexpected custom tag scan errors: %v", customErrs)
		}
		if len(foundCustom["custom-tag-witness-key"]) == 0 {
			t.Errorf("expected 11-tag witness grouping to co-activate the wrapper and call, got %v", foundCustom)
		}

		// A search bound that prevents completeness must surface an explicit
		// diagnostic instead of silently truncating the tag combination space.
		savedBudget := maxCustomTagSearchNodes
		maxCustomTagSearchNodes = 1
		defer func() { maxCustomTagSearchNodes = savedBudget }()
		_, _, boundErrs := scanTranslationKeysInPackageFiles(fset, []parsedGoFile{
			{relPath: "wrap_custom.go", file: fWrapper, constraint: parseFileBuildConstraint(fWrapper, "wrap_custom.go")},
			{relPath: "call_custom.go", file: fCall, constraint: parseFileBuildConstraint(fCall, "call_custom.go")},
		})
		foundDiagnostic := false
		for _, msg := range boundErrs {
			if strings.Contains(msg, "build tag grouping incomplete") {
				foundDiagnostic = true
			}
		}
		if !foundDiagnostic {
			t.Errorf("expected an explicit incomplete-grouping diagnostic, got %v", boundErrs)
		}
	})

	t.Run("DuplicateScannerEmptySelectAndBackwardGoto", func(t *testing.T) {
		const src = `package i18n

var dictEn = map[string]string{
	"跳过标签键": "orig1",
	"活跃选择键": "orig2",
}

var ch = make(chan int)

func init() {
	k := "跳过标签键"
	goto later
mid:
	dictEn[k] = "mid-write"
later:
	if k != "" {
		k = "跳过标签键"
		goto mid
	}

	select {
	case <-ch:
		dictEn["活跃选择键"] = "alive"
	}

	select {}
	dictEn["死选择键"] = "dead"
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "dup9.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "i18n", []*ast.File{f}, true)
		seen, dups := scanDuplicateSourceDictionaryKeys(fset, []struct {
			name string
			file *ast.File
		}{{name: "dup9.go", file: f}})
		if len(seen["dictEn"]["活跃选择键"]) == 0 {
			t.Errorf("expected the live select case write to be scanned, got %v", seen["dictEn"])
		}
		if _, ok := seen["dictEn"]["死选择键"]; ok {
			t.Errorf("expected the empty select to make the continuation unreachable, got %v", seen["dictEn"]["死选择键"])
		}
		joined := strings.Join(dups, "\n")
		if !strings.Contains(joined, "跳过标签键") {
			t.Errorf("expected the backward goto to re-scan the lexically earlier label, got %v", dups)
		}
	})

	t.Run("DuplicateScannerClosureIdentitySharedMapsAndHelpers", func(t *testing.T) {
		const src = `package i18n

var dictEn = map[string]string{
	"写入传播键": "orig1",
	"别名共享键": "orig2",
	"合并目标片段键": "orig3",
	"命名助手键": "orig4",
	"闭包捕获身份键": "orig5",
	"延迟写入新键": "orig6",
}

func addKey(dst map[string]string) {
	dst["命名助手键"] = "helper-dup"
}

func init() {
	frag := map[string]string{}
	func() {
		frag["写入传播键"] = "iife-dup"
	}()
	mergeInto(dictEn, frag)

	base := map[string]string{}
	alias := base
	alias["别名共享键"] = "alias-dup"
	mergeInto(dictEn, base)

	target := map[string]string{}
	mergeInto(target, map[string]string{"合并目标片段键": "merged-dup"})
	mergeInto(dictEn, target)

	addKey(dictEn)

	k := "闭包捕获身份键"
	run := func() {
		dictEn[k] = "capture-dup"
	}
	{
		k := "内层不相关键"
		_ = k
		run()
	}

	dk := "延迟写入旧键"
	defer func() {
		dictEn[dk] = "deferred-dup"
	}()
	dk = "延迟写入新键"
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "dup9b.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "i18n", []*ast.File{f}, true)
		_, dups := scanDuplicateSourceDictionaryKeys(fset, []struct {
			name string
			file *ast.File
		}{{name: "dup9b.go", file: f}})
		joined := strings.Join(dups, "\n")
		for _, want := range []string{"写入传播键", "别名共享键", "合并目标片段键", "命名助手键", "闭包捕获身份键", "延迟写入新键"} {
			if !strings.Contains(joined, want) {
				t.Errorf("expected duplicate for %q, got %v", want, dups)
			}
		}
		for _, bad := range []string{"内层不相关键", "延迟写入旧键"} {
			if strings.Contains(joined, bad) {
				t.Errorf("expected NO duplicate for %q, got %v", bad, dups)
			}
		}
	})

	t.Run("BackwardGotoToSkippedLabelAndEscapingClosures", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

type btn struct{ onClick func() }

var Handler = func() {
	_ = i18n.T("en", "package-handler-key")
}

func skippedBackward(lang string, cond bool) {
	k := "skipped-label-init"
	goto later
mid:
	_ = i18n.T(lang, k)
later:
	if cond {
		k = "skipped-label-updated"
		goto mid
	}
}

func escapes(lang string) {
	cb := func() { _ = i18n.T(lang, "field-escaping-closure-key") }
	b := btn{}
	b.onClick = cb
	_ = []func(){cb}
	_ = btn{onClick: cb}
	c := func() { _ = i18n.T(lang, "composite-literal-closure-key") }
	_ = []func(){c}
	e := func() { _ = i18n.T(lang, "slice-ident-closure-key") }
	_ = []func(){e}
	f := func() { _ = i18n.T(lang, "struct-literal-closure-key") }
	_ = btn{onClick: f}
	g := func() { _ = i18n.T(lang, "map-literal-closure-key") }
	_ = map[string]func(){"g": g}
}

func emptySelectDead(lang string) {
	select {}
	_ = i18n.T(lang, "translation-dead-select-key")
}

func liveSelect(lang string, ch chan int) {
	select {
	case <-ch:
		_ = i18n.T(lang, "translation-live-select-key")
	}
	_ = i18n.T(lang, "translation-after-select-key")
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "escape9.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{f}, false)
		found, _, scanErrs := scanTranslationKeysInFile(fset, f, "escape9.go", nil)
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		for _, want := range []string{
			"skipped-label-updated",
			"package-handler-key",
			"field-escaping-closure-key",
			"composite-literal-closure-key",
			"slice-ident-closure-key",
			"struct-literal-closure-key",
			"map-literal-closure-key",
			"translation-live-select-key",
			"translation-after-select-key",
		} {
			if len(found[want]) == 0 {
				t.Errorf("expected key %q to be recorded, got %v", want, found)
			}
		}
		for _, bad := range []string{"skipped-label-init", "translation-dead-select-key"} {
			if len(found[bad]) > 0 {
				t.Errorf("expected key %q NOT to be recorded, got %v", bad, found[bad])
			}
		}
	})

	t.Run("FormatVerbsWithConcreteTypesAndLiteralPercent", func(t *testing.T) {
		// %p on an error value is legal because errors.New returns a pointer
		// type implementing error; %w is only valid for fmt.Errorf.
		if _, err := parseFormatArgSpec("%[1]p %[1]w"); err != nil {
			t.Fatalf("expected %%[1]p %%[1]w to pass the category check, got: %v", err)
		}
		errf := fmt.Errorf("%[1]p %[1]w", errors.New("boom"))
		if strings.Contains(errf.Error(), "%!") {
			t.Fatalf("fmt.Errorf rejected %%[1]p %%[1]w for an error: %q", errf.Error())
		}
		if err := validateFormatWithConcreteTypes("%[1]p %[1]w", map[int]string{1: "error"}); err != nil {
			t.Fatalf("expected concrete error validation to succeed: %v", err)
		}
		if err := validateFormatWithConcreteTypes("%[1]p %[1]w", map[int]string{1: "[]byte"}); err == nil {
			t.Fatalf("expected concrete []byte validation to reject %%w")
		}

		// time.Duration is a named int64 implementing fmt.Stringer.
		if _, err := parseFormatArgSpec("%[1]*[1]s"); err != nil {
			t.Fatalf("expected %%[1]*[1]s to pass the category check, got: %v", err)
		}
		if s := fmt.Sprintf("%[1]*[1]s", time.Duration(3)); strings.Contains(s, "%!") {
			t.Fatalf("fmt rejected %%[1]*[1]s for time.Duration: %q", s)
		}
		if err := validateFormatWithConcreteTypes("%[1]*[1]s", map[int]string{1: "time.Duration"}); err != nil {
			t.Fatalf("expected concrete Duration validation to succeed: %v", err)
		}
		if err := validateFormatWithConcreteTypes("%[1]*[1]s", map[int]string{1: "int"}); err == nil {
			t.Fatalf("expected concrete plain-int validation to reject %%s")
		}

		// Truly invalid primitive pairs stay rejected.
		for _, invalid := range []string{"%[1]t %[1]d", "%[1]f %[1]s", "%[1]*[1]p", "%[1]p %[1]t %[1]s"} {
			if spec, err := parseFormatArgSpec(invalid); err == nil {
				t.Fatalf("expected %q to fail, got spec=%v", invalid, spec)
			}
		}
		if err := validateFormatWithConcreteTypes("%[1]t %[1]d", map[int]string{1: "bool"}); err == nil {
			t.Fatalf("expected concrete bool validation to reject %%d")
		}
		if err := validateFormatWithConcreteTypes("%[1]f %[1]s", map[int]string{1: "float64"}); err == nil {
			t.Fatalf("expected concrete float64 validation to reject %%s")
		}

		// Literal %% parity: 75%% renders differently from 75.
		withPercent, errWith := parseFormatArgSpec("%d%%")
		withoutPercent, errWithout := parseFormatArgSpec("%d")
		if errWith != nil || errWithout != nil {
			t.Fatalf("parse failed: %v / %v", errWith, errWithout)
		}
		if slices.Equal(withPercent, withoutPercent) {
			t.Fatalf("expected %q and %q specs to differ: %v vs %v", "%d%%", "%d", withPercent, withoutPercent)
		}
	})
}

// TestReview10Regressions pins the Review #10 findings: bidi isolation for the
// scan-title count and backup path, format width vs precision, complex concrete
// verbs, per-registration defer semantics, explicit-return closure writes,
// closure/branch path correlation, receiver method pairs, build-tag context
// coverage, and map-allocation aliasing.
func TestReview10Regressions(t *testing.T) {
	t.Run("ArabicScanTitleAndBackupPathIsolation", func(t *testing.T) {
		titleTL := TForLang(LangAr, "扫源结果 (%s · %s)")
		// The first placeholder carries a quality tag such as "1080P+"; it must
		// be isolated so the trailing "+" does not jump to the timestamp side.
		for _, want := range []string{"⁨%s⁩", "⁦%s⁩"} {
			if !strings.Contains(titleTL, want) {
				t.Fatalf("Arabic scan title %q is missing isolation marker %q", titleTL, want)
			}
		}
		formatted := fmt.Sprintf(titleTL, "1080P+", "12-03 15:04")
		if !strings.Contains(formatted, "⁨1080P+⁩") {
			t.Errorf("Arabic scan title did not isolate the quality tag: %q", formatted)
		}
		if !strings.Contains(formatted, "⁦12-03 15:04⁩") {
			t.Errorf("Arabic scan title did not isolate the timestamp: %q", formatted)
		}

		backupTL := TForLang(LangAr, "已导出备份到 %s")
		path := "/Users/test/备份 2026.zip"
		if !strings.Contains(backupTL, "⁦%s⁩") {
			t.Fatalf("Arabic backup notice %q must isolate the path with LRI/PDI", backupTL)
		}
		for _, tc := range []struct {
			key  string
			want string
		}{
			{"检测到本地数据库损坏，已隔离备份至 %s 并重建数据库", "\u2066%s\u2069"},
			{"仅支持 http/https 网页地址：%q", "\u2066%q\u2069"},
			{"已导入台标：%s", "\u2066%s\u2069"},
		} {
			if got := TForLang(LangAr, tc.key); !strings.Contains(got, tc.want) {
				t.Errorf("Arabic translation for %q = %q, want LRI/PDI-isolated placeholder %q", tc.key, got, tc.want)
			}
		}
		formattedBackup := fmt.Sprintf(backupTL, path)
		if !strings.Contains(formattedBackup, "⁦"+path+"⁩") {
			t.Errorf("Arabic backup notice did not isolate the path: %q", formattedBackup)
		}
		if got := fmt.Sprintf(TForLang(LangZhHans, "已导出备份到 %s"), path); got != "已导出备份到 "+path {
			t.Errorf("zh-Hans backup notice = %q, want the templated path", got)
		}

		// The old concatenation key must be gone from every dictionary, and every
		// locale must define the templated replacement.
		for _, lang := range []Lang{
			LangEn, LangZhHant, LangZhHK, LangJa, LangDe, LangEs,
			LangPt, LangRu, LangAr, LangTh, LangTr, LangVi,
		} {
			dict := dictionaryForTest(lang)
			if _, ok := dict["已导出备份到 %s"]; !ok {
				t.Errorf("%s dictionary is missing the templated backup notice", lang)
			}
			if _, ok := dict["已导出备份到 "]; ok {
				t.Errorf("%s dictionary still contains the concatenation-only backup key", lang)
			}
		}
	})

	t.Run("FormatWidthAndPrecisionAreDistinct", func(t *testing.T) {
		for _, tc := range []struct {
			format string
			want   []string
		}{
			{"%*s", []string{"1:*width", "2:s@w1"}},
			{"%.*s", []string{"1:*prec", "2:s@p1"}},
			{"%[2]*[1]s", []string{"1:s@w2", "2:*width"}},
			{"%.[1]*s", []string{"1:*prec", "2:s@p1"}},
			{"%[3]*.[2]*[1]s", []string{"1:s@w3@p2", "2:*prec", "3:*width"}},
		} {
			got, err := parseFormatArgSpec(tc.format)
			if err != nil {
				t.Fatalf("parseFormatArgSpec(%q) unexpected error: %v", tc.format, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("parseFormatArgSpec(%q) = %v, want %v", tc.format, got, tc.want)
			}
		}
		widthSpec, errW := parseFormatArgSpec("%*s")
		precSpec, errP := parseFormatArgSpec("%.*s")
		if errW != nil || errP != nil {
			t.Fatalf("parse failed: %v / %v", errW, errP)
		}
		if slices.Equal(widthSpec, precSpec) {
			t.Fatalf("%q and %q collapsed to the same signature %v", "%*s", "%.*s", widthSpec)
		}
	})

	t.Run("ConcreteComplexVerbsMatchFmt", func(t *testing.T) {
		complexTypes := map[int]string{1: "complex128"}
		for _, verb := range []string{"%v", "%T", "%b", "%e", "%E", "%f", "%F", "%g", "%G", "%x", "%X"} {
			if err := validateFormatWithConcreteTypes(verb, complexTypes); err != nil {
				t.Errorf("validateFormatWithConcreteTypes(%q, complex128) rejected a valid verb: %v", verb, err)
			}
			if rendered := fmt.Sprintf(verb, complex(1, 2)); strings.Contains(rendered, "%!") {
				t.Errorf("fmt itself rejected %q for complex128: %q", verb, rendered)
			}
		}
		if err := validateFormatWithConcreteTypes("%d", complexTypes); err == nil {
			t.Errorf("expected %%d to be rejected for complex128")
		}
		if err := validateFormatWithConcreteTypes("%s", map[int]string{1: "complex64"}); err == nil {
			t.Errorf("expected %%s to be rejected for complex64")
		}
	})

	t.Run("TranslationScannerDeferRegistrationValuesAndOrder", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

func deferredArg(lang string) string {
	k := "延迟注册旧键"
	defer func(s string) { _ = i18n.T(lang, s) }(k)
	k = "延迟注册新键"
	return ""
}

func deferredOrder(lang string) string {
	k := "延迟顺序初始键"
	defer func() { _ = i18n.T(lang, k) }()
	defer func() { k = "延迟顺序更新键" }()
	return ""
}

func deferredBranch(lang string, cond bool) string {
	k := "分支外键"
	if cond {
		k = "分支内键"
		defer func() { _ = i18n.T(lang, k) }()
	} else {
		k = "另一分支键"
	}
	return ""
}
`
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "defer_sample.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{file}, false)
		pkgBindings := make(map[string]pkgBindingDecl)
		collectPkgFileBindings(file, pkgBindings)
		found, _, scanErrs := scanTranslationKeysInFile(fset, file, "defer_sample.go", pkgBindings)
		if len(scanErrs) != 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		for _, want := range []string{"延迟注册旧键", "延迟顺序更新键", "分支内键"} {
			if len(found[want]) == 0 {
				t.Errorf("expected deferred key %q to be reported, got %v", want, found)
			}
		}
		for _, unwanted := range []string{"延迟注册新键", "延迟顺序初始键", "另一分支键", "分支外键"} {
			if len(found[unwanted]) != 0 {
				t.Errorf("defer handling must not report %q, got %v", unwanted, found[unwanted])
			}
		}
	})

	t.Run("TranslationScannerExplicitReturnAndCapturedPaths", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

func explicitReturn(lang string) string {
	k := "返回前旧键"
	func() {
		k = "返回后新键"
		return
	}()
	return i18n.T(lang, k)
}

func closureCrossProduct(lang string, cond bool) string {
	a := "L"
	n := "1"
	if cond {
		a = "R"
		n = "2"
	}
	func() {}()
	return i18n.T(lang, a+n)
}

func escapingCapture(lang string) string {
	var fn func() string
	{
		k := "块内初始键"
		fn = func() string { return i18n.T(lang, k) }
		k = "块内更新键"
	}
	return fn()
}
`
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "return_sample.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{file}, false)
		pkgBindings := make(map[string]pkgBindingDecl)
		collectPkgFileBindings(file, pkgBindings)
		found, _, scanErrs := scanTranslationKeysInFile(fset, file, "return_sample.go", pkgBindings)
		if len(scanErrs) != 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		for _, want := range []string{"返回后新键", "L1", "R2", "块内更新键"} {
			if len(found[want]) == 0 {
				t.Errorf("expected key %q to be reported, got %v", want, found)
			}
		}
		for _, unwanted := range []string{"返回前旧键", "L2", "R1", "块内初始键"} {
			if len(found[unwanted]) != 0 {
				t.Errorf("closure path correlation must not report %q, got %v", unwanted, found[unwanted])
			}
		}
	})

	t.Run("TranslationScannerReceiverMethodPairs", func(t *testing.T) {
		const src = `package sample

import "binggantv/internal/i18n"

type widget struct{}

func (w widget) tr(s string) string { return i18n.T("en", s) }
func (w widget) locText(s string) string { return s }

func makeWidget() widget { return widget{} }

func useWidget() string {
	var w widget
	a := w.tr("方法译者键")
	b := w.locText("非译者方法键")
	v := makeWidget()
	c := v.tr("推断接收者键")
	return a + b + c
}
`
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "receiver_sample.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{file}, false)
		pkgBindings := make(map[string]pkgBindingDecl)
		collectPkgFileBindings(file, pkgBindings)
		found, _, scanErrs := scanTranslationKeysInFile(fset, file, "receiver_sample.go", pkgBindings)
		if len(scanErrs) != 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		for _, want := range []string{"方法译者键", "推断接收者键"} {
			if len(found[want]) == 0 {
				t.Errorf("expected receiver call key %q to be reported, got %v", want, found)
			}
		}
		if len(found["非译者方法键"]) != 0 {
			t.Errorf("locText must not inherit tr's translating status: %v", found["非译者方法键"])
		}
	})

	t.Run("BuildGroupingNegatedOSAndThreeFileCustomTagChain", func(t *testing.T) {
		fset := token.NewFileSet()
		const srcWrapper = `package sample

import "binggantv/internal/i18n"

func negatedOSWrap(s string) string { return i18n.T("en", s) }
`
		const srcCaller = `//go:build !freebsd && !plan9

package sample

func negatedOSCall() string { return negatedOSWrap("negated-os-key") }
`
		fWrapper, err := parser.ParseFile(fset, "negated_wrap.go", srcWrapper, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse wrapper: %v", err)
		}
		fCaller, err := parser.ParseFile(fset, "negated_call.go", srcCaller, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse caller: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{fWrapper, fCaller}, false)
		found, _, scanErrs := scanTranslationKeysInPackageFiles(fset, []parsedGoFile{
			{relPath: "negated_wrap.go", file: fWrapper, constraint: parseFileBuildConstraint(fWrapper, "negated_wrap.go")},
			{relPath: "negated_call.go", file: fCaller, constraint: parseFileBuildConstraint(fCaller, "negated_call.go")},
		})
		if len(scanErrs) > 0 {
			t.Fatalf("unexpected scan errors: %v", scanErrs)
		}
		if len(found["negated-os-key"]) == 0 {
			t.Errorf("expected a non-freebsd/non-plan9 context to activate the untagged wrapper and caller, got %v", found)
		}

		// Three files that are co-active only when a combination of custom tags
		// is true: the translator (t01...), a forwarding wrapper (t02...), and
		// the caller (t03...). Single-file and pair witnesses never activate all
		// three, so a complete subset walk is required.
		const srcTranslator = `//go:build t01 && ct1 && ct2 && ct3 && ct4

package sample

import "binggantv/internal/i18n"

func translate(s string) string { return i18n.T("en", s) }
`
		const srcForward = `//go:build t02 && ct5 && ct6 && ct7 && ct8

package sample

func forward(s string) string { return translate(s) }
`
		const srcChainCall = `//go:build t03 && ct9 && ct10 && ct11

package sample

func chainCall() string { return forward("custom-tag-chain-key") }
`
		fTranslator, err := parser.ParseFile(fset, "tag_translator.go", srcTranslator, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse translator: %v", err)
		}
		fForward, err := parser.ParseFile(fset, "tag_forward.go", srcForward, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse forwarder: %v", err)
		}
		fChainCall, err := parser.ParseFile(fset, "tag_call.go", srcChainCall, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse chain caller: %v", err)
		}
		typeCheckTestFixture(t, fset, "sample", []*ast.File{fTranslator, fForward, fChainCall}, false)
		foundChain, _, chainErrs := scanTranslationKeysInPackageFiles(fset, []parsedGoFile{
			{relPath: "tag_translator.go", file: fTranslator, constraint: parseFileBuildConstraint(fTranslator, "tag_translator.go")},
			{relPath: "tag_forward.go", file: fForward, constraint: parseFileBuildConstraint(fForward, "tag_forward.go")},
			{relPath: "tag_call.go", file: fChainCall, constraint: parseFileBuildConstraint(fChainCall, "tag_call.go")},
		})
		if len(chainErrs) > 0 {
			t.Fatalf("unexpected custom tag scan errors: %v", chainErrs)
		}
		if len(foundChain["custom-tag-chain-key"]) == 0 {
			t.Errorf("expected the 3-file custom tag chain to co-activate translator, wrapper and caller, got %v", foundChain)
		}
	})

	t.Run("DuplicateScannerDeferAndReturnWrites", func(t *testing.T) {
		const src = `package i18n

var dictEn = map[string]string{
	"延迟注册键":  "orig",
	"延迟顺序键":  "orig-order",
	"延迟返回键":  "orig-return",
	"别名返回键":  "orig-alias-return",
}

func pick() bool { return false }

func init() {
	k := "延迟注册键"
	defer func(s string) { dictEn[s] = "deferred" }(k)
	k = "延迟未使用键"
}

func deferredOrder() {
	k := "延迟顺序初始键"
	defer func() { dictEn[k] = "deferred-order" }()
	defer func() { k = "延迟顺序键" }()
}

func deferredReturn() {
	defer func() { dictEn["延迟返回键"] = "deferred-return" }()
	return
}

func aliasReturn() {
	var dst map[string]string
	func() {
		dst = dictEn
		return
	}()
	dst["别名返回键"] = "alias-return"
}
`
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "dup_defer.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "i18n", []*ast.File{file}, true)
		_, dups := scanDuplicateSourceDictionaryKeys(fset, []struct {
			name string
			file *ast.File
		}{{name: "dup_defer.go", file: file}})
		joined := strings.Join(dups, "\n")
		for _, want := range []string{"延迟注册键", "延迟顺序键", "延迟返回键", "别名返回键"} {
			if !strings.Contains(joined, want) {
				t.Errorf("expected duplicate %q, got %v", want, dups)
			}
		}
		for _, unwanted := range []string{"延迟未使用键", "延迟顺序初始键"} {
			if strings.Contains(joined, unwanted) {
				t.Errorf("defer replay reported impossible key %q: %v", unwanted, dups)
			}
		}
		if len(dups) != 4 {
			t.Errorf("expected 4 deferred/return duplicates, got %d: %v", len(dups), dups)
		}
	})

	t.Run("DuplicateScannerMapAllocAliasesAndBranchIsolation", func(t *testing.T) {
		const src = `package i18n

var dictEn = map[string]string{
	"构造别名键": "orig-make",
	"分支隔离键": "orig-branch",
}

func pick() bool { return false }

func init() {
	frag := make(map[string]string)
	alias := frag
	alias["构造别名键"] = "make-alias"
	mergeInto(dictEn, frag)
}

func branchIsolation() {
	frag := make(map[string]string)
	if pick() {
		frag["分支隔离键"] = "branch-write"
	} else {
		mergeInto(dictEn, frag)
	}
	_ = frag
}
`
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "dup_make.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		typeCheckTestFixture(t, fset, "i18n", []*ast.File{file}, true)
		_, dups := scanDuplicateSourceDictionaryKeys(fset, []struct {
			name string
			file *ast.File
		}{{name: "dup_make.go", file: file}})
		joined := strings.Join(dups, "\n")
		if !strings.Contains(joined, "构造别名键") {
			t.Errorf("expected a make-alias duplicate for 构造别名键, got %v", dups)
		}
		if strings.Contains(joined, "分支隔离键") {
			t.Errorf("a write from the then-branch leaked into the else-branch merge: %v", dups)
		}
		if len(dups) != 1 {
			t.Errorf("expected exactly 1 make-alias duplicate, got %d: %v", len(dups), dups)
		}
	})
}

// TestArabicTechnicalTokensIsolated pins the Wave-7 UX fixes for mixed-
// direction Arabic text: Latin/technical tokens in otherwise RTL sentences are
// wrapped in LRI/PDI isolates so schemes and %q names render left to right
// without reordering the surrounding Arabic.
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
	// The isolated placeholder still formats with the proxy name intact.
	formatted := fmt.Sprintf(TForLang(LangAr, "渠道绑定的代理 %q 不存在或已被删除"), "office")
	if !strings.Contains(formatted, "⁦\"office\"⁩") {
		t.Errorf("formatted Arabic proxy notice = %q, want the quoted name inside LRI/PDI", formatted)
	}
}

// TestSubtitlePreviewSamplesLocalized pins the Wave-7 UX fix for the Subtitle
// Style live preview: every non-Simplified-Chinese locale translates the
// source sample, and the English preview pairs it with a distinct English
// original so its two lines are genuinely bilingual instead of both Chinese.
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
	// Arabic templates with signed/numeric placeholders must isolate LTR runs.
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
		"翻译服务地址过长（最大 %d 字节）":             {"%d"},
		"代理地址过长（最大 %d 字节）":                {"%d"},
		"代理地址使用了不支持的 URL 协议":              {"URL"},
		"已启用自定义代理，但代理地址为空（请填写 host:port）": {"host:port"},
		"当前已选择 %s 代理，地址协议与所选类型冲突：%s":      {"%s"},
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
