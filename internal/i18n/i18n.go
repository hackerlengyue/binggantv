package i18n

import (
	_ "embed"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

//go:embed catalog.tsv
var catalogTSV string

const catalogTSVHeader = "# key\tzh-Hant\tzh-HK\ten\tja\tde\tes\tpt\tru\tar\tth\ttr\tvi"

// Lang identifies a supported UI display language.
type Lang string

// Every language offered by the APTV-compatible language picker.
const (
	LangZhHans Lang = "zh-Hans"
	LangZhHant Lang = "zh-Hant"
	LangZhHK   Lang = "zh-HK"
	LangEn     Lang = "en"
	LangJa     Lang = "ja"
	LangDe     Lang = "de"
	LangEs     Lang = "es"
	LangPt     Lang = "pt"
	LangRu     Lang = "ru"
	LangAr     Lang = "ar"
	LangTh     Lang = "th"
	LangTr     Lang = "tr"
	LangVi     Lang = "vi"
)

const (
	idxZhHans = iota
	idxZhHant
	idxZhHK
	idxEn
	idxJa
	idxDe
	idxEs
	idxPt
	idxRu
	idxAr
	idxTh
	idxTr
	idxVi
	numLangs
)

var indexToLang = [numLangs]Lang{
	idxZhHans: LangZhHans,
	idxZhHant: LangZhHant,
	idxZhHK:   LangZhHK,
	idxEn:     LangEn,
	idxJa:     LangJa,
	idxDe:     LangDe,
	idxEs:     LangEs,
	idxPt:     LangPt,
	idxRu:     LangRu,
	idxAr:     LangAr,
	idxTh:     LangTh,
	idxTr:     LangTr,
	idxVi:     LangVi,
}

// FollowSystem is the persisted settings value that means "follow the operating system locale".
const FollowSystem = "跟随系统"

// LanguageOption describes one selectable UI language for settings pickers.
type LanguageOption struct {
	Code         Lang   // canonical language tag
	SettingValue string // value persisted in settings.language
	NativeName   string // endonym shown to the user
	EnglishName  string // English name used for locale matching and fallbacks
}

// supportedLanguages lists every language in picker order; the first entry is the fallback.
var supportedLanguages = []LanguageOption{
	{LangZhHans, "简体中文", "简体中文", "Simplified Chinese"},
	{LangZhHant, "繁體中文", "繁體中文", "Traditional Chinese"},
	{LangZhHK, "繁體中文（香港）", "繁體中文（香港）", "Traditional Chinese (Hong Kong)"},
	{LangEn, "English", "English", "English"},
	{LangJa, "日本語", "日本語", "Japanese"},
	{LangDe, "Deutsch", "Deutsch", "German"},
	{LangEs, "Español", "Español", "Spanish"},
	{LangPt, "Português", "Português", "Portuguese"},
	{LangRu, "Русский", "Русский", "Russian"},
	{LangAr, "العربية", "العربية", "Arabic"},
	{LangTh, "ไทย", "ไทย", "Thai"},
	{LangTr, "Türkçe", "Türkçe", "Turkish"},
	{LangVi, "Tiếng Việt", "Tiếng Việt", "Vietnamese"},
}

// SupportedLanguages returns every selectable UI language in display order.
func SupportedLanguages() []LanguageOption {
	out := make([]LanguageOption, len(supportedLanguages))
	copy(out, supportedLanguages)
	return out
}

// FollowSystemOption returns the "follow system" pseudo-option for language pickers.
func FollowSystemOption() LanguageOption {
	return LanguageOption{SettingValue: FollowSystem, NativeName: FollowSystem, EnglishName: "Follow System"}
}

// IsRTL reports whether lang is written right-to-left.
func IsRTL(lang Lang) bool { return lang == LangAr }

// detectSystemLocale returns the desktop platform locale (overridable in unit tests).
var detectSystemLocale = platformSystemLocale

// preferPlatformLocaleBeforeEnv reports whether platformSystemLocale should be
// consulted before POSIX LC_ALL/LC_MESSAGES/LANGUAGE/LANG variables. On Windows,
// Git Bash / MSYS2 / Cygwin shells frequently export LANG=C or LANG=en_US.UTF-8
// that disagree with the Windows Display Language. Overridable in unit tests.
var preferPlatformLocaleBeforeEnv = func() bool {
	return runtime.GOOS == "windows"
}

type runtimeLocaleOverride struct {
	tag  string
	lang Lang
	idx  int
	ok   bool
}

// runtimeSystemLocale holds the latest live OS locale delivered by the native app
// runtime (for example MyGo's App.OnLocaleChanged), taking precedence over the
// startup-cached platformSystemLocale() when non-empty.
var runtimeSystemLocale atomic.Pointer[runtimeLocaleOverride]

// SetRuntimeSystemLocale updates the live OS locale override used when the UI
// language setting is "跟随系统". Pass an empty string to clear the override.
func SetRuntimeSystemLocale(tag string) {
	tag = strings.TrimSpace(tag)
	invalidatePlatformLocaleCache()
	envLocaleMemo.Store(nil)
	if tag == "" {
		runtimeSystemLocale.Store(nil)
		return
	}
	lang, ok := parseLocaleLang(tag)
	idx := idxZhHans
	if ok {
		idx = langIndex(lang)
	}
	runtimeSystemLocale.Store(&runtimeLocaleOverride{
		tag:  tag,
		lang: lang,
		idx:  idx,
		ok:   ok,
	})
}

// RuntimeSystemLocale returns the active live OS locale override tag, or "".
func RuntimeSystemLocale() string {
	if ov := runtimeSystemLocale.Load(); ov != nil {
		return ov.tag
	}
	return ""
}

type langSlot struct {
	lang Lang
	idx  int8
}

// langSlots maps (uint(lang[0])*12 + uint(lang[len(lang)-1])) & 31 to its language index
// without collisions across all 13 canonical Lang tags.
var langSlots = [32]langSlot{
	2:  {LangTr, idxTr},
	3:  {LangZhHK, idxZhHK},
	10: {LangEn, idxEn},
	11: {LangZhHans, idxZhHans},
	12: {LangZhHant, idxZhHant},
	13: {LangRu, idxRu},
	15: {LangEs, idxEs},
	17: {LangVi, idxVi},
	20: {LangPt, idxPt},
	21: {LangDe, idxDe},
	24: {LangTh, idxTh},
	25: {LangJa, idxJa},
	30: {LangAr, idxAr},
}

func langIndex(lang Lang) int {
	if len(lang) >= 2 {
		s := langSlots[(uint(lang[0])*12+uint(lang[len(lang)-1]))&31]
		if s.lang == lang {
			return int(s.idx)
		}
	}
	return -1
}

// cutLocaleSubtag accepts POSIX underscores and BCP-47 hyphens.
func cutLocaleSubtag(tag string) (head, tail string) {
	for i := 0; i < len(tag); i++ {
		if tag[i] == '_' || tag[i] == '-' {
			return tag[:i], tag[i+1:]
		}
	}
	return tag, ""
}

// parseLocaleToken resolves the primary language and, for Chinese, its opt-in
// script and region. Extension subtags have no effect on the result.
func parseLocaleToken(token string) (Lang, bool) {
	if suffix := strings.IndexAny(token, ".@"); suffix >= 0 {
		token = token[:suffix]
	}
	base, rest := cutLocaleSubtag(token)
	switch strings.ToLower(base) {
	case "c", "posix":
		if len(base) == len(token) {
			return LangZhHans, true
		}
	case "zh":
		first, tail := cutLocaleSubtag(rest)
		switch {
		case first == "", strings.EqualFold(first, "cn"), strings.EqualFold(first, "chs"), strings.EqualFold(first, "hans"):
			return LangZhHans, true
		case strings.EqualFold(first, "hant"):
			region, _ := cutLocaleSubtag(tail)
			if strings.EqualFold(region, "hk") {
				return LangZhHK, true
			}
			return LangZhHant, true
		case strings.EqualFold(first, "hk"):
			return LangZhHK, true
		case strings.EqualFold(first, "tw"), strings.EqualFold(first, "mo"), strings.EqualFold(first, "cht"):
			return LangZhHant, true
		default:
			return LangZhHans, true
		}
	case "en":
		return LangEn, true
	case "ja":
		return LangJa, true
	case "de":
		return LangDe, true
	case "es":
		return LangEs, true
	case "pt":
		return LangPt, true
	case "ru":
		return LangRu, true
	case "ar":
		return LangAr, true
	case "th":
		return LangTh, true
	case "tr":
		return LangTr, true
	case "vi":
		return LangVi, true
	}
	return "", false
}

// localeTokenSeparator reports whether b separates candidate locales in a POSIX
// environment value such as "de_DE:en_US".
func localeTokenSeparator(b byte) bool {
	switch b {
	case ' ', '\t', '\n', ':', ',', ';', '|':
		return true
	}
	return false
}

// parseLocaleLang resolves the first recognized candidate in a POSIX or BCP-47 locale value.
func parseLocaleLang(raw string) (Lang, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	for i := 0; i < len(s); {
		for i < len(s) && localeTokenSeparator(s[i]) {
			i++
		}
		start := i
		for i < len(s) && !localeTokenSeparator(s[i]) {
			i++
		}
		if start == i {
			continue
		}
		if lang, ok := parseLocaleToken(s[start:i]); ok {
			return lang, true
		}
	}
	return "", false
}

// settingAliases accepts regional display names that are not stored picker values.
var settingAliases = map[string]Lang{
	"繁體中文（台灣）": LangZhHant,
	"繁體中文(台灣)": LangZhHant,
	"繁體中文（澳門）": LangZhHant,
	"繁體中文(澳門)": LangZhHant,
	"中文":       LangZhHans,
}

var (
	langDicts          [numLangs]map[string]string
	settingIndexLookup map[string]int
	translatorsByIdx   [numLangs]func(string) string

	dictZhHant    map[string]string
	zhHKOverrides map[string]string
	dictEn        map[string]string
	dictJa        map[string]string
	dictDe        map[string]string
	dictEs        map[string]string
	dictPt        map[string]string
	dictRu        map[string]string
	dictAr        map[string]string
	dictTh        map[string]string
	dictTr        map[string]string
	dictVi        map[string]string
)

func init() {
	initCatalog()
}

func initCatalog() {
	langDicts = loadCatalog(catalogTSV)
	dictZhHant = langDicts[idxZhHant]
	zhHKOverrides = langDicts[idxZhHK]
	dictEn = langDicts[idxEn]
	dictJa = langDicts[idxJa]
	dictDe = langDicts[idxDe]
	dictEs = langDicts[idxEs]
	dictPt = langDicts[idxPt]
	dictRu = langDicts[idxRu]
	dictAr = langDicts[idxAr]
	dictTh = langDicts[idxTh]
	dictTr = langDicts[idxTr]
	dictVi = langDicts[idxVi]

	lookup := make(map[string]int, len(supportedLanguages)*5+len(settingAliases))
	for _, opt := range supportedLanguages {
		idx := langIndex(opt.Code)
		for _, key := range [...]string{opt.SettingValue, opt.NativeName, string(opt.Code), opt.EnglishName, strings.ToLower(opt.EnglishName)} {
			if key == "" {
				continue
			}
			if _, exists := lookup[key]; !exists {
				lookup[key] = idx
			}
		}
	}
	for alias, lang := range settingAliases {
		lookup[alias] = langIndex(lang)
	}
	settingIndexLookup = lookup

	translatorsByIdx[idxZhHans] = func(zhHans string) string { return zhHans }
	enDict := langDicts[idxEn]
	translatorsByIdx[idxEn] = func(zhHans string) string {
		if v, ok := enDict[zhHans]; ok {
			return v
		}
		return zhHans
	}
	hkDict := langDicts[idxZhHK]
	hantDict := langDicts[idxZhHant]
	translatorsByIdx[idxZhHK] = func(zhHans string) string {
		if v, ok := hkDict[zhHans]; ok {
			return v
		}
		if v, ok := hantDict[zhHans]; ok {
			return v
		}
		if v, ok := enDict[zhHans]; ok {
			return v
		}
		return zhHans
	}
	for idx := idxZhHant; idx < numLangs; idx++ {
		if idx == idxZhHK || idx == idxEn {
			continue
		}
		d := langDicts[idx]
		translatorsByIdx[idx] = func(zhHans string) string {
			if v, ok := d[zhHans]; ok {
				return v
			}
			if v, ok := enDict[zhHans]; ok {
				return v
			}
			return zhHans
		}
	}
}

func loadCatalog(raw string) [numLangs]map[string]string {
	body := raw
	if nl := strings.IndexByte(body, '\n'); nl >= 0 {
		first := body[:nl]
		if len(first) > 0 && first[len(first)-1] == '\r' {
			first = first[:len(first)-1]
		}
		if first == catalogTSVHeader {
			body = body[nl+1:]
		}
	}

	rows := strings.Count(body, "\n")
	if len(body) > 0 && body[len(body)-1] != '\n' {
		rows++
	}

	var dicts [numLangs]map[string]string
	for col := idxZhHant; col < numLangs; col++ {
		if col == idxZhHK {
			dicts[col] = make(map[string]string, max(rows/8, 16))
		} else {
			dicts[col] = make(map[string]string, rows)
		}
	}

	for len(body) > 0 {
		var line string
		if nl := strings.IndexByte(body, '\n'); nl >= 0 {
			line = body[:nl]
			body = body[nl+1:]
		} else {
			line = body
			body = ""
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if line == "" {
			continue
		}
		tab := strings.IndexByte(line, '\t')
		if tab < 0 {
			continue
		}
		key := unescapeTSV(line[:tab])
		if isBlankCell(key) {
			continue
		}
		rest := line[tab+1:]
		for col := idxZhHant; col < numLangs; col++ {
			var cell string
			if col < numLangs-1 {
				if t := strings.IndexByte(rest, '\t'); t >= 0 {
					cell = rest[:t]
					rest = rest[t+1:]
				} else {
					cell = rest
					rest = ""
				}
			} else {
				cell = rest
			}
			if cell == "" {
				continue
			}
			val := unescapeTSV(cell)
			if !isBlankCell(val) {
				dicts[col][key] = val
			}
		}
	}
	return dicts
}

func unescapeTSV(s string) string {
	first := strings.IndexByte(s, '\\')
	if first < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	b.WriteString(s[:first])
	for i := first; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case '\\':
			b.WriteByte('\\')
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func isBlankCell(s string) bool {
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			if b != ' ' && b != '\t' && b != '\n' && b != '\r' && b != '\v' && b != '\f' {
				return false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsSpace(r) {
			return false
		}
		i += size
	}
	return true
}

// langIndexFromSettingSlow handles trimmed, case-folded or BCP-47/POSIX setting strings.
func langIndexFromSettingSlow(setting string) (int, bool) {
	s := strings.TrimSpace(setting)
	if s == "" || s == FollowSystem {
		return -1, false
	}
	if idx, ok := settingIndexLookup[s]; ok {
		return idx, true
	}
	if lower := strings.ToLower(s); lower != s {
		if idx, ok := settingIndexLookup[lower]; ok {
			return idx, true
		}
	}
	if lang, ok := parseLocaleLang(s); ok {
		return langIndex(lang), true
	}
	return -1, false
}

// parseUTF16MultiSZ decodes a Windows double-null-terminated UTF-16 string list
// (such as the buffer returned by GetUserPreferredUILanguages) into a comma-separated
// list of trimmed BCP-47 locale tags.
func parseUTF16MultiSZ(buf []uint16) string {
	var out []string
	for i := 0; i < len(buf); {
		if buf[i] == 0 {
			break
		}
		start := i
		for i < len(buf) && buf[i] != 0 {
			i++
		}
		if tag := strings.TrimSpace(string(utf16.Decode(buf[start:i]))); tag != "" {
			out = append(out, tag)
		}
		i++
	}
	return strings.Join(out, ",")
}

// envLocaleMemoEntry memoizes one environment -> Lang resolution. consultedSystem records
// whether the desktop locale was consulted, so an env-derived result never masks a later
// platform query (and tests that override detectSystemLocale always miss the cache).
type envLocaleMemoEntry struct {
	lcAll, lcMsg, language, langEnv string
	system                          string
	consultedSystem                 bool
	preferPlatform                  bool
	systemResolved                  bool
	lcAllOverrides                  bool
	idx                             int
}

// envLocaleMemo caches the last environment-derived language. Translation happens many
// times per frame, so re-parsing LC_ALL/LANG and re-querying the OS locale each time is
// pure waste; the key includes every input so t.Setenv changes still take effect.
var envLocaleMemo atomic.Pointer[envLocaleMemoEntry]

// localePrimaryLanguage extracts the primary language subtag from the first
// non-separator token in a POSIX or BCP-47 locale value without allocating.
func localePrimaryLanguage(raw string) string {
	s := strings.TrimSpace(raw)
	for i := 0; i < len(s); {
		for i < len(s) && localeTokenSeparator(s[i]) {
			i++
		}
		start := i
		for i < len(s) && !localeTokenSeparator(s[i]) {
			i++
		}
		if start == i {
			continue
		}
		token := s[start:i]
		if suffix := strings.IndexAny(token, ".@"); suffix >= 0 {
			token = token[:suffix]
		}
		if base, _ := cutLocaleSubtag(token); base != "" {
			return base
		}
	}
	return ""
}

// resolveEnvironmentLanguageIndex resolves the language index used when the setting is not
// a concrete language ("跟随系统" or unrecognized). It honors live runtime OS locale overrides first.
// On Windows, the OS display language API is checked before POSIX environment variables
// (falling back to env vars only when the platform locale is empty/unknown); on POSIX
// platforms, explicit LC_ALL/LC_MESSAGES/LANGUAGE/LANG overrides precede platformSystemLocale.
func resolveEnvironmentLanguageIndex() int {
	if ov := runtimeSystemLocale.Load(); ov != nil {
		if ov.ok {
			return ov.idx
		}
		// Live OS locale is not itself a supported language (for example "fr-FR").
		// Consult the refreshed platform preferred-language list when its primary
		// language matches the live OS locale (preserving secondary preferred
		// languages such as "fr-FR,en-US"), but never fall back to a stale
		// startup locale or environment variable that disagrees with the live event.
		system := ""
		if detectSystemLocale != nil {
			system = detectSystemLocale()
		}
		if wantBase := localePrimaryLanguage(ov.tag); wantBase != "" &&
			strings.EqualFold(localePrimaryLanguage(system), wantBase) {
			if resolved, ok := parseLocaleLang(system); ok {
				return langIndex(resolved)
			}
		}
		return idxZhHans
	}

	preferPlatform := preferPlatformLocaleBeforeEnv != nil && preferPlatformLocaleBeforeEnv()
	cached := envLocaleMemo.Load()
	if preferPlatform {
		system := ""
		if detectSystemLocale != nil {
			system = detectSystemLocale()
		}
		if cached != nil && cached.preferPlatform && cached.consultedSystem &&
			cached.systemResolved && cached.system == system {
			return cached.idx
		}
		if resolved, ok := parseLocaleLang(system); ok {
			idx := langIndex(resolved)
			envLocaleMemo.Store(&envLocaleMemoEntry{
				system: system, consultedSystem: true, preferPlatform: true,
				systemResolved: true, idx: idx,
			})
			return idx
		}
		lcAll := os.Getenv("LC_ALL")
		lcMsg := os.Getenv("LC_MESSAGES")
		language := os.Getenv("LANGUAGE")
		langEnv := os.Getenv("LANG")
		if cached != nil && cached.preferPlatform && cached.consultedSystem && !cached.systemResolved &&
			cached.system == system && cached.lcAll == lcAll && cached.lcMsg == lcMsg &&
			cached.language == language && cached.langEnv == langEnv {
			return cached.idx
		}
		idx := idxZhHans
		for _, val := range [...]string{lcAll, lcMsg, language, langEnv} {
			if val == "" {
				continue
			}
			if resolved, ok := parseLocaleLang(val); ok {
				idx = langIndex(resolved)
				break
			}
		}
		envLocaleMemo.Store(&envLocaleMemoEntry{
			lcAll: lcAll, lcMsg: lcMsg, language: language, langEnv: langEnv,
			system: system, consultedSystem: true, preferPlatform: true, idx: idx,
		})
		return idx
	}

	lcAll := os.Getenv("LC_ALL")
	if lcAll != "" {
		if cached != nil && !cached.preferPlatform && cached.lcAll == lcAll {
			if cached.lcAllOverrides {
				return cached.idx
			}
		} else if lang, ok := parseLocaleLang(lcAll); ok {
			// LC_ALL wins on POSIX. Skip reading lower-priority variables on
			// every translation when this override resolves to a language.
			idx := langIndex(lang)
			envLocaleMemo.Store(&envLocaleMemoEntry{lcAll: lcAll, lcAllOverrides: true, idx: idx})
			return idx
		}
	}

	lcMsg := os.Getenv("LC_MESSAGES")
	language := os.Getenv("LANGUAGE")
	langEnv := os.Getenv("LANG")

	if cached != nil && !cached.preferPlatform && !cached.consultedSystem &&
		cached.lcAll == lcAll && cached.lcMsg == lcMsg &&
		cached.language == language && cached.langEnv == langEnv {
		return cached.idx
	}
	for _, val := range [...]string{lcMsg, language, langEnv} {
		if val == "" {
			continue
		}
		if lang, ok := parseLocaleLang(val); ok {
			idx := langIndex(lang)
			envLocaleMemo.Store(&envLocaleMemoEntry{
				lcAll: lcAll, lcMsg: lcMsg, language: language, langEnv: langEnv, idx: idx,
			})
			return idx
		}
	}

	system := ""
	if detectSystemLocale != nil {
		system = detectSystemLocale()
	}
	if cached != nil && !cached.preferPlatform && cached.consultedSystem &&
		cached.lcAll == lcAll && cached.lcMsg == lcMsg &&
		cached.language == language && cached.langEnv == langEnv && cached.system == system {
		return cached.idx
	}
	idx := idxZhHans
	if resolved, ok := parseLocaleLang(system); ok {
		idx = langIndex(resolved)
	}
	envLocaleMemo.Store(&envLocaleMemoEntry{
		lcAll: lcAll, lcMsg: lcMsg, language: language, langEnv: langEnv,
		system: system, consultedSystem: true, idx: idx,
	})
	return idx
}

func resolveExplicitSettingIndex(setting string) int {
	if idx, ok := settingIndexLookup[setting]; ok {
		return idx
	}
	if idx, ok := langIndexFromSettingSlow(setting); ok {
		return idx
	}
	return resolveEnvironmentLanguageIndex()
}

func resolveLanguageIndex(setting string) int {
	if setting == FollowSystem || setting == "" {
		if ov := runtimeSystemLocale.Load(); ov != nil && ov.ok {
			return ov.idx
		}
		return resolveEnvironmentLanguageIndex()
	}
	return resolveExplicitSettingIndex(setting)
}

// ResolveLanguage resolves the UI setting to a concrete Lang, honoring the OS locale
// when the setting is "跟随系统" (or unrecognized).
func ResolveLanguage(setting string) Lang {
	return indexToLang[resolveLanguageIndex(setting)]
}

func tForIndex(idx int, zhHans string) string {
	if idx == idxZhHans {
		return zhHans
	}
	if uint(idx) < numLangs {
		if v, ok := langDicts[idx][zhHans]; ok {
			return v
		}
		if idx == idxZhHK {
			if v, ok := langDicts[idxZhHant][zhHans]; ok {
				return v
			}
		}
	}
	if idx != idxEn {
		if v, ok := langDicts[idxEn][zhHans]; ok {
			return v
		}
	}
	return zhHans
}

// TForLang translates a zh-Hans UI phrase into lang without consulting the setting or the
// environment. Non-English languages fall back to English, then to the original zh-Hans text.
func TForLang(lang Lang, zhHans string) string {
	return tForIndex(langIndex(lang), zhHans)
}

// Translator resolves setting once and returns a closure translating with that language, so
// per-frame UI code does not re-resolve the setting for every string it renders.
func Translator(setting string) func(string) string {
	return translatorsByIdx[resolveLanguageIndex(setting)]
}

// T translates a zh-Hans UI phrase into the requested language. Non-English
// languages fall back to English, then to the original zh-Hans text.
func T(setting, zhHans string) string {
	return tForIndex(resolveLanguageIndex(setting), zhHans)
}

// Tf translates a zh-Hans format string, then applies fmt.Sprintf with args.
// When formatting into an RTL template that already uses explicit UAX #9 bidi
// isolates, string arguments are sanitized so untrusted values cannot close,
// override, or break out of the template's enclosing isolates while legitimate
// balanced isolates (such as IsolateDisplayPath) pass through intact.
func Tf(setting, zhHansFormat string, args ...any) string {
	idx := resolveLanguageIndex(setting)
	tmpl := tForIndex(idx, zhHansFormat)
	if IsRTL(indexToLang[idx]) && len(args) > 0 && containsBidiIsolateOpener(tmpl) {
		args = sanitizeIsolatedFormatArgs(args)
	}
	return fmt.Sprintf(tmpl, args...)
}

const sniffHTTPStatusDetailPrefix = "服务器返回异常状态码 HTTP "

// TranslateSniffDetail translates a SniffOutcome.Detail string into the
// requested language, handling dynamic HTTP status details emitted by the
// sniffer as "服务器返回异常状态码 HTTP <status>" alongside static detail keys.
func TranslateSniffDetail(setting, detail string) string {
	if rest, ok := strings.CutPrefix(detail, sniffHTTPStatusDetailPrefix); ok {
		if code, err := strconv.Atoi(rest); err == nil && code >= 100 && code <= 599 && strconv.Itoa(code) == rest {
			return Tf(setting, "服务器返回异常状态码 HTTP %d", code)
		}
	}
	return T(setting, detail)
}

func dictLookup(lang Lang, key string) (string, bool) {
	idx := langIndex(lang)
	if idx == idxZhHans {
		return key, true
	}
	if idx > 0 && idx < numLangs {
		if v, ok := langDicts[idx][key]; ok {
			return v, true
		}
		if idx == idxZhHK {
			v, ok := langDicts[idxZhHant][key]
			return v, ok
		}
	}
	return "", false
}
