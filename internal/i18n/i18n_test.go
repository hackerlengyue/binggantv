package i18n

import (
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
			kv, vv := formatVerbs(k), formatVerbs(v)
			if !slices.Equal(kv, vv) {
				t.Errorf("language %s key %q has format verbs %v but translation %q has %v", lang, k, kv, v, vv)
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

// TestAllCodebaseTranslationLiteralsCovered scans the repository for tr("...")
// and i18n.T(setting, "...") literals and requires full en + zh-Hant coverage.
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

		file, parseErr := parser.ParseFile(fset, path, nil, parser.AllErrors)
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

		i18nAlias := ""
		for _, imp := range file.Imports {
			impPath, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil {
				continue
			}
			if strings.HasSuffix(impPath, "/internal/i18n") || impPath == "internal/i18n" {
				if imp.Name != nil {
					i18nAlias = imp.Name.Name
				} else {
					i18nAlias = "i18n"
				}
				break
			}
		}
		// A file without a direct kankan/internal/i18n import can still translate: the
		// package-wide convention is to inject a `tr func(string) string` helper (or a
		// parameter of that name) from the caller, which player_polish.go and
		// player_subtitles_native.go do for the player HUD and subtitle menu. Those
		// literals used to escape every coverage check, so an untranslated
		// tr("外挂字幕") reached the UI. Scan such files with the conventional helper
		// names only; without the import there is no i18n.T form to match.
		conventionalOnly := i18nAlias == ""

		// Collect local helper identifiers that delegate to i18n.T (e.g. tr, tLang).
		wrappers := map[string]bool{
			"tr":    true,
			"tLang": true,
		}
		ast.Inspect(file, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, rhs := range assign.Rhs {
				if i >= len(assign.Lhs) {
					break
				}
				ident, ok := assign.Lhs[i].(*ast.Ident)
				if !ok {
					continue
				}
				fnLit, ok := rhs.(*ast.FuncLit)
				if !ok {
					continue
				}
				if callsI18nT(fnLit.Body, i18nAlias) {
					wrappers[ident.Name] = true
				}
			}
			return true
		})

		relPath, _ := filepath.Rel(repoRoot, path)
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var litArg ast.Expr
			switch fn := call.Fun.(type) {
			case *ast.Ident:
				if wrappers[fn.Name] && len(call.Args) == 1 {
					litArg = call.Args[0]
				}
			case *ast.SelectorExpr:
				if !conventionalOnly && fn.Sel.Name == "T" && len(call.Args) == 2 {
					if pkgIdent, ok := fn.X.(*ast.Ident); ok && pkgIdent.Name == i18nAlias {
						litArg = call.Args[1]
					}
				}
			}
			basicLit, ok := litArg.(*ast.BasicLit)
			if !ok || basicLit.Kind != token.STRING {
				return true
			}
			key, unqErr := strconv.Unquote(basicLit.Value)
			if unqErr != nil {
				t.Errorf("%s:%d: unquote %s: %v", relPath, fset.Position(basicLit.Pos()).Line, basicLit.Value, unqErr)
				return true
			}
			loc := fmt.Sprintf("%s:%d", filepath.ToSlash(relPath), fset.Position(call.Pos()).Line)
			found[key] = append(found[key], loc)
			totalCallSites++
			return true
		})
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

func callsI18nT(body *ast.BlockStmt, i18nAlias string) bool {
	if body == nil {
		return false
	}
	matched := false
	ast.Inspect(body, func(n ast.Node) bool {
		if matched {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if pkgIdent, ok := sel.X.(*ast.Ident); ok && pkgIdent.Name == i18nAlias && sel.Sel.Name == "T" {
			matched = true
			return false
		}
		return true
	})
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

// formatVerbs extracts the ordering-significant conversion verbs from a format
// string: "%d", "%.0f", "%s", "%q", "%w"... "%%" is treated as a literal.
func formatVerbs(s string) []string {
	var verbs []string
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			continue
		}
		j := i + 1
		if j < len(s) && s[j] == '%' {
			i = j
			continue
		}
		for j < len(s) && strings.ContainsRune("+-# 0", rune(s[j])) {
			j++
		}
		for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == '*') {
			j++
		}
		if j < len(s) && s[j] == '.' {
			j++
			for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == '*') {
				j++
			}
		}
		if j >= len(s) {
			break
		}
		verbs = append(verbs, string(s[j]))
		i = j
	}
	return verbs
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
