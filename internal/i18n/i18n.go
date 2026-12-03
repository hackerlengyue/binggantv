package i18n

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"unicode/utf16"
)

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
	runtimeSystemLocale.Store(&runtimeLocaleOverride{
		tag:  tag,
		lang: lang,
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

// settingLookup indexes every accepted setting spelling so resolving a language is one map
// lookup instead of a linear scan over every language with strings.EqualFold.
var settingLookup map[string]Lang
var translators map[Lang]func(string) string

func init() {
	lookup := make(map[string]Lang, len(supportedLanguages)*4+len(settingAliases))
	translators = make(map[Lang]func(string) string, len(supportedLanguages))
	for _, opt := range supportedLanguages {
		lang := opt.Code
		translators[lang] = func(zhHans string) string { return TForLang(lang, zhHans) }
		for _, key := range [...]string{opt.SettingValue, opt.NativeName, string(opt.Code), strings.ToLower(opt.EnglishName)} {
			if key == "" {
				continue
			}
			if _, exists := lookup[key]; !exists {
				lookup[key] = opt.Code
			}
		}
	}
	for alias, lang := range settingAliases {
		lookup[alias] = lang
	}
	settingLookup = lookup
}

// langFromSetting matches a picker value, native name, English name or locale tag.
func langFromSetting(setting string) (Lang, bool) {
	s := strings.TrimSpace(setting)
	if s == "" || s == FollowSystem {
		return "", false
	}
	if lang, ok := settingLookup[s]; ok {
		return lang, true
	}
	// English names are indexed lowercased, mirroring the previous EqualFold match.
	if lower := strings.ToLower(s); lower != s {
		if lang, ok := settingLookup[lower]; ok {
			return lang, true
		}
	}
	return parseLocaleLang(s)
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
	lang                            Lang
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

// resolveEnvironmentLanguage resolves the Lang used when the setting is not a concrete
// language ("跟随系统" or unrecognized). It honors live runtime OS locale overrides first.
// On Windows, the OS display language API is checked before POSIX environment variables
// (falling back to env vars only when the platform locale is empty/unknown); on POSIX
// platforms, explicit LC_ALL/LC_MESSAGES/LANGUAGE/LANG overrides precede platformSystemLocale.
func resolveEnvironmentLanguage() Lang {
	if ov := runtimeSystemLocale.Load(); ov != nil {
		if ov.ok {
			return ov.lang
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
				return resolved
			}
		}
		return LangZhHans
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
			return cached.lang
		}
		if resolved, ok := parseLocaleLang(system); ok {
			envLocaleMemo.Store(&envLocaleMemoEntry{
				system: system, consultedSystem: true, preferPlatform: true,
				systemResolved: true, lang: resolved,
			})
			return resolved
		}
		lcAll := strings.TrimSpace(os.Getenv("LC_ALL"))
		lcMsg := strings.TrimSpace(os.Getenv("LC_MESSAGES"))
		language := strings.TrimSpace(os.Getenv("LANGUAGE"))
		langEnv := strings.TrimSpace(os.Getenv("LANG"))
		if cached != nil && cached.preferPlatform && cached.consultedSystem && !cached.systemResolved &&
			cached.system == system && cached.lcAll == lcAll && cached.lcMsg == lcMsg &&
			cached.language == language && cached.langEnv == langEnv {
			return cached.lang
		}
		lang := LangZhHans
		for _, val := range [...]string{lcAll, lcMsg, language, langEnv} {
			if val == "" {
				continue
			}
			if resolved, ok := parseLocaleLang(val); ok {
				lang = resolved
				break
			}
		}
		envLocaleMemo.Store(&envLocaleMemoEntry{
			lcAll: lcAll, lcMsg: lcMsg, language: language, langEnv: langEnv,
			system: system, consultedSystem: true, preferPlatform: true, lang: lang,
		})
		return lang
	}

	lcAll := strings.TrimSpace(os.Getenv("LC_ALL"))
	if lcAll != "" {
		if cached != nil && !cached.preferPlatform && cached.lcAll == lcAll {
			if cached.lcAllOverrides {
				return cached.lang
			}
		} else if lang, ok := parseLocaleLang(lcAll); ok {
			// LC_ALL wins on POSIX. Skip reading lower-priority variables on
			// every translation when this override resolves to a language.
			envLocaleMemo.Store(&envLocaleMemoEntry{lcAll: lcAll, lcAllOverrides: true, lang: lang})
			return lang
		}
	}

	lcMsg := strings.TrimSpace(os.Getenv("LC_MESSAGES"))
	language := strings.TrimSpace(os.Getenv("LANGUAGE"))
	langEnv := strings.TrimSpace(os.Getenv("LANG"))

	if cached != nil && !cached.preferPlatform && !cached.consultedSystem &&
		cached.lcAll == lcAll && cached.lcMsg == lcMsg &&
		cached.language == language && cached.langEnv == langEnv {
		return cached.lang
	}
	for _, val := range [...]string{lcMsg, language, langEnv} {
		if val == "" {
			continue
		}
		if lang, ok := parseLocaleLang(val); ok {
			envLocaleMemo.Store(&envLocaleMemoEntry{
				lcAll: lcAll, lcMsg: lcMsg, language: language, langEnv: langEnv, lang: lang,
			})
			return lang
		}
	}

	system := ""
	if detectSystemLocale != nil {
		system = detectSystemLocale()
	}
	if cached != nil && !cached.preferPlatform && cached.consultedSystem &&
		cached.lcAll == lcAll && cached.lcMsg == lcMsg &&
		cached.language == language && cached.langEnv == langEnv && cached.system == system {
		return cached.lang
	}
	lang := LangZhHans
	if resolved, ok := parseLocaleLang(system); ok {
		lang = resolved
	}
	envLocaleMemo.Store(&envLocaleMemoEntry{
		lcAll: lcAll, lcMsg: lcMsg, language: language, langEnv: langEnv,
		system: system, consultedSystem: true, lang: lang,
	})
	return lang
}

// ResolveLanguage resolves the UI setting to a concrete Lang, honoring the OS locale
// when the setting is "跟随系统" (or unrecognized).
func ResolveLanguage(setting string) Lang {
	if lang, ok := langFromSetting(setting); ok {
		return lang
	}
	return resolveEnvironmentLanguage()
}

// TForLang translates a zh-Hans UI phrase into lang without consulting the setting or the
// environment. Non-English languages fall back to English, then to the original zh-Hans text.
func TForLang(lang Lang, zhHans string) string {
	if v, ok := dictLookup(lang, zhHans); ok {
		return v
	}
	if lang != LangEn && lang != LangZhHans {
		if v, ok := dictLookup(LangEn, zhHans); ok {
			return v
		}
	}
	return zhHans
}

// Translator resolves setting once and returns a closure translating with that language, so
// per-frame UI code does not re-resolve the setting for every string it renders.
func Translator(setting string) func(string) string {
	return translators[ResolveLanguage(setting)]
}

// T translates a zh-Hans UI phrase into the requested language. Non-English
// languages fall back to English, then to the original zh-Hans text.
func T(setting, zhHans string) string {
	return TForLang(ResolveLanguage(setting), zhHans)
}

// Tf translates a zh-Hans format string, then applies fmt.Sprintf with args.
func Tf(setting, zhHansFormat string, args ...any) string {
	return fmt.Sprintf(T(setting, zhHansFormat), args...)
}

func dictLookup(lang Lang, key string) (string, bool) {
	lookup := func(dict map[string]string) (string, bool) {
		v, ok := dict[key]
		if !ok || strings.TrimSpace(v) == "" {
			return "", false
		}
		return v, true
	}
	switch lang {
	case LangZhHans:
		return key, true
	case LangZhHant:
		return lookup(dictZhHant)
	case LangZhHK:
		if v, ok := lookup(zhHKOverrides); ok {
			return v, true
		}
		return lookup(dictZhHant)
	case LangEn:
		return lookup(dictEn)
	case LangJa:
		return lookup(dictJa)
	case LangDe:
		return lookup(dictDe)
	case LangEs:
		return lookup(dictEs)
	case LangPt:
		return lookup(dictPt)
	case LangRu:
		return lookup(dictRu)
	case LangAr:
		return lookup(dictAr)
	case LangTh:
		return lookup(dictTh)
	case LangTr:
		return lookup(dictTr)
	case LangVi:
		return lookup(dictVi)
	}
	return "", false
}

var dictEn = map[string]string{
	"频道":              "Channels",
	"收藏":              "Favorites",
	"配置":              "Configs",
	"搜索":              "Search",
	"设置":              "Settings",
	"我的配置":            "My Configs",
	"频道列表":            "Channels",
	"配置中心":            "Configurations",
	"聚合搜索":            "Global Search",
	"快速播放":            "Quick Play",
	"扫源工具":            "Stream Scanner",
	"刷新":              "Refresh",
	"编辑":              "Edit",
	"应用":              "Apply",
	"导出":              "Export",
	"归档":              "Archive",
	"恢复":              "Restore",
	"删除":              "Delete",
	"取消":              "Cancel",
	"关闭":              "Close",
	"最小化":             "Minimize",
	"最大化":             "Maximize",
	"还原窗口":            "Restore Window",
	"关闭窗口":            "Close Window",
	"帮助":              "Help",
	"完成":              "Done",
	"保存修改":            "Save Changes",
	"通用":              "General",
	"语言":              "Language",
	"缓存":              "Cache",
	"视频":              "Video",
	"高级":              "Advanced",
	"AI 字幕":           "AI Subtitles",
	"实验室":             "Laboratory",
	"关于":              "About",
	"恢复所有设置":          "Reset Settings",
	"最近播放":            "Recently Played",
	"全部频道":            "All Channels",
	"播放":              "Play",
	"暂停":              "Pause",
	"上一频道":            "Previous Channel",
	"下一频道":            "Next Channel",
	"静音":              "Mute",
	"音量":              "Volume",
	"频道详情":            "Channel Details",
	"信息":              "Info",
	"节目单":             "Program Guide",
	"线路":              "Routes",
	"收起":              "Hide",
	"返回直播":            "Back to Live",
	"DLNA 投屏":         "DLNA Cast",
	"DLNA 投屏设备":       "DLNA Devices",
	"重新搜索":            "Rescan",
	"接收投屏":            "Cast Receiver",
	"宫格":              "Grid",
	"列表":              "List",
	"简洁":              "Compact",
	"外观":              "Appearance",
	"侧边栏":             "Sidebar",
	"缓存管理":            "Cache Management",
	"播放器设置":           "Player Settings",
	"字幕":              "Subtitles",
	"画面增强":            "Video Enhancement",
	"缓冲、换台与回看":        "Buffering, Zapping & Catchup",
	"频道列表显示":          "Channel List Display",
	"节目单配置":           "EPG Settings",
	"解码与画面处理":         "Decoding & Processing",
	"User-Agent 与请求头": "User-Agent & Headers",
	"预览图抓取":           "Preview Thumbnails",
	"网络、代理与传输协议":      "Network, Proxy & Protocols",
	"实时字幕与样式":         "Live Subtitles & Style",
	"实时字幕翻译（6 大引擎）":   "Live Subtitle Translation",
	"实验性功能":           "Experimental Features",
	"关于 饼干TV":         "About Cookie TV",
	"危险操作":            "Danger Zone",
	"开始扫描":            "Start Scan",
	"停止扫描":            "Stop Scan",
	"全部添加":            "Add All",
	"导出 M3U":          "Export M3U",
	"备扫链接地址模板":        "URL Range Template",
	"扫描模式":            "Scan Mode",
	"并发数":             "Concurrency",
	"超时（秒）":           "Timeout (s)",
	"音轨":              "Audio",
	"外播":              "External",
	"增强":              "Enhance",
	"界面语言":            "Interface Language",
	"界面样式":            "Theme",
	"标签栏":             "Default Tab",
	"诊断":              "Diagnostics",
	"回看":              "Catchup",
	"加日历":             "Add to Calendar",
	"添加到系统日历提醒":       "Add reminder to Calendar",
	"分类管理":            "Manage Categories",
	"清空":              "Clear",
	"单列表":             "List",
	"编辑分类":            "Edit Categories",
	"查看详情":            "Details",
	"简介":              "Info",
	"投电视":             "Cast to TV",
	"语音识别模型":          "ASR Models",
	"字幕样式":            "Subtitle Style",
	"翻译服务配置":          "Translation Providers",
	"播放与缓冲":           "Playback & Buffering",
	"其他选项":            "Other Options",
	"解码":              "Decoding",
	"网络":              "Network",
	"代理":              "Proxy",
	"预览图":             "Previews",
	"预览图缓存":           "Preview Cache",
	"台标缓存":            "Icon Cache",
	"EPG 缓存":          "EPG Cache",
	"查看节目单":           "Program Guide",
	"备选线路":            "Alternate Routes",
	"画面显示":            "Aspect Ratio",
	"音频":              "Audio",
	"播放速度":            "Playback Speed",
	"进度":              "Progress",
	"EPG":             "EPG",
	"取消收藏":            "Unfavorite",
	"数据备份与恢复":         "Backup & Restore",

	"网络播放":   "Network",
	"本地播放":   "Local",
	"快速播放模式": "Quick Play mode",
	"播放地址 *": "Stream URL *",
	"支持 http、rtp、rtsp、rtmp 等直播流地址": "Enter a live stream URL (http, rtp, rtsp, rtmp, etc.)",
	"频道名称":                       "Channel Name",
	"频道名称（可选）":                   "Channel name (optional)",
	"Mozilla/5.0（可选）":            "Mozilla/5.0 (optional)",
	"https://example.com（可选）":    "https://example.com (optional)",
	"HTTP 请求头":                   "HTTP Headers",
	"HTTP 请求头（可选，每行 Key: Value）": "HTTP headers (optional, one Key: Value per line)",
	"HTTP 代理":                    "HTTP Proxy",
	"SOCKS5 代理":                  "SOCKS5 Proxy",
	"host:port（可选）":              "host:port (optional)",
	"立即播放":                       "Play Now",
	"粘贴":                         "Paste",
	"播放历史":                       "Playback History",
	"搜索播放历史":                     "Search playback history",
	"暂无播放历史":                     "No playback history yet",
	"填入":                         "Load",
	"删除记录":                       "Delete record",
	"本地视频":                       "Local Videos",
	"所选视频只记录在此设备，不会同步到其他设备。": "Selected videos stay on this device only and never sync elsewhere.",
	"选择视频文件...":           "Choose Video File...",
	"已添加视频":               "Added Videos",
	"暂无已添加视频":             "No videos added yet",
	"移除视频":                "Remove video",
	"高级选项":                "Advanced Options",
	"留空使用全局默认 User-Agent": "Leave empty to use the global default User-Agent",
	"增强模式（支持组播/RTSP 探测与分辨率/编码识别）": "Enhanced mode (multicast/RTSP probing with resolution & codec detection)",
	"序号":  "No.",
	"名称":  "Name",
	"编码":  "Codec",
	"分辨率": "Resolution",
	"帧率":  "FPS",
	"延迟":  "Latency",
	"地址":  "URL",
	"输入包含区间表达式的地址并点击「开始扫描」": "Enter a URL with a range expression and click Start Scan",
	"正在探测候选地址...":           "Probing candidate URLs...",
	"未发现可用频道":               "No reachable channels found",
	"试播":                    "Preview",
	"仅 1080P+":              "1080P+ Only",
	"仅 4K+":                 "4K+ Only",

	"示例：http://192.168.1.1:8080/rtp/239.0.0.(1-254):5140 · 支持 (0-9)/(00-99)/(0-f)": "Example: http://192.168.1.1:8080/rtp/239.0.0.(1-254):5140 · supports (0-9)/(00-99)/(0-f)",
	"将展开 %d 个候选地址（上限 %d）":                                                          "Will expand %d candidate URLs (max %d)",
	"进度 %d / %d · 发现可用 %d 条 · 失败 %d":                                               "Progress %d / %d · %d reachable · %d failed",
	"（已完成）":               " (done)",
	"（已取消）":               " (cancelled)",
	"成功: %d  失败: 0  共: 0": "Success: %d  Failed: 0  Total: 0",

	"请输入以 http、rtp、rtsp、rtmp 等开头的有效直播流地址": "Enter a valid live stream URL starting with http, rtp, rtsp, rtmp, etc.",
	"请填写包含区间如 (0-9) 或 (0-f) 的备扫链接模板":      "Enter a URL template containing a range such as (0-9) or (0-f)",
	"没有符合条件（%s）的可用频道":                     "No reachable channels matching the filter (%s)",
	"准备配置失败：":    "Failed to prepare config: ",
	"保存配置失败：":    "Failed to save config: ",
	"暂无可导出的扫描结果": "No scan results to export yet",

	"直播中":                    "Live",
	"拷贝":                     "Copy",
	"拷贝回看链接":                 "Copy catchup URL",
	"已拷贝回看链接":                "Copied catchup URL",
	"已在日历中打开提醒":              "Opened reminder in Calendar",
	"生成日历提醒失败：":              "Failed to create calendar reminder: ",
	"打开系统日历失败：":              "Failed to open Calendar: ",
	"重新加载中":                  "Reloading",
	"已加载 · 成功 (%d 档 · %dms)": "Loaded successfully (programs: %d · %d ms)",
	"失败：":                    "Failed: ",
	"失败":                     "Failed",
	"跳过":                     "Skipped",
	"跳过：":                    "Skipped: ",
	"未尝试":                    "Not attempted",
	"EPG 加载诊断详情":             "EPG Diagnostics",
	"重新加载中...":               "Reloading...",
	"暂无 EPG 诊断记录":            "No EPG diagnostics yet",
	"命中字段：%s = %s":           "Matched: %s = %s",
	"排查建议":                   "Troubleshooting",
	"1. 核对频道 tvg-id / tvg-name 与 EPG 节目单是否一致": "1. Check that channel tvg-id / tvg-name matches the EPG guide",
	"2. 检查 EPG 地址可达性与网络代理配置":                  "2. Check EPG URL reachability and network proxy settings",
	"3. 核对系统时间与时区设置是否正确":                      "3. Verify system clock and time zone settings",
	"4. 点击「刷新」强制重建 EPG 缓存":                    "4. Click Refresh to rebuild the EPG cache",

	"外部播放器":                      "External Player",
	"使用 IINA 打开":                 "Open in IINA",
	"使用 VLC 打开":                  "Open in VLC",
	"停止投屏":                       "Stop Casting",
	"隐藏控制栏 (H)":                  "Hide Controls (H)",
	"显示控制栏 (H)":                  "Show Controls (H)",
	"迷你小窗 / 画中画":                 "Mini Window / PiP",
	"全屏 (F)":                     "Fullscreen (F)",
	"退出全屏 (F)":                   "Exit Fullscreen (F)",
	"窗口置顶":                       "Always on Top",
	"播放器窗口操作":                    "Player Window Actions",
	"播放控制":                       "Playback Controls",
	"字幕设置":                       "Subtitle Settings",
	"播放设置":                       "Playback Settings",
	"重新连接":                       "Reconnect",
	"用增强引擎重试":                    "Retry with Enhanced Engine",
	"用 IINA 打开":                  "Open in IINA",
	"正在投屏：":                      "Casting to: ",
	"直播":                         "LIVE",
	"字幕: 自动":                     "Subtitles: Auto",
	"字幕: 实时":                     "Subtitles: Live",
	"字幕: 双语":                     "Subtitles: Bilingual",
	"关闭字幕":                       "Subtitles Off",
	"内嵌字幕":                       "Embedded Subtitles",
	"自动内嵌字幕":                     "Auto Embedded Subtitles",
	"内嵌显示":                       "Embedded Style",
	"浮动显示":                       "Floating Style",
	"加载本地字幕 (.srt/.vtt/.ass)...": "Load Local Subtitles (.srt/.vtt/.ass)...",
	"AI 实时字幕":                    "AI Live Subtitles",
	"AI 双语翻译字幕":                  "AI Bilingual Subtitles",
	"开":                          "On",
	"画质增强 (反交错/硬件超分)":            "Video Quality Boost (Deinterlace / Upscale)",
	"帧率增强（2x 倍帧）":                "Frame Rate Boost (2x)",
	"自适应":                        "Fit",
	"铺满":                         "Fill",
	"默认音轨":                       "Default Track",
	"播放选项":                       "Playback Options",
	"正在播放":                       "Now Playing",
	"即将播放":                       "Up Next",
	"码率":                         "Bitrate",
	"网速":                         "Speed",
	"下载":                         "Download",
	"声道":                         "ch",
	"视频信息":                       "Video Info",
	"音频信息":                       "Audio Info",
	"编码格式":                       "Codec",
	"动态范围":                       "Dynamic Range",
	"声道数":                        "Channels",
	"采样率":                        "Sample Rate",
	"传输与线路":                      "Transport & Route",
	"查看节目单来源详情":                  "View EPG Source Details",
	"今天":                         "Today",
	"今日":                         "Today",
	"已播放":                        "Aired",
	"正在直播":                       "Live Now",
	"未播放":                        "Upcoming",
	"时长":                         "Duration",
	"硬解":                         "HW Decode",
	"当前线路":                       "Active Route",
	"实时网速":                       "Network Speed",
	"播放内核":                       "Playback Engine",
	"解码方式":                       "Decoder",
	"视频码率":                       "Video Bitrate",
	"音视频编码":                      "Codecs",
	"周日":                         "Sun",
	"周一":                         "Mon",
	"周二":                         "Tue",
	"周三":                         "Wed",
	"周四":                         "Thu",
	"周五":                         "Fri",
	"周六":                         "Sat",
	"播放进度":                       "Playback Progress",
	"拖动定位播放进度":                   "Drag to seek playback position",
	"频道信息":                       "Channel Info",
	"投屏":                         "Cast",
	"增强投屏（中继转封装）":                "Enhanced Cast (Relay Transmux)",
	"正在局域网搜索 UPnP / DLNA 投屏设备...": "Searching LAN for UPnP / DLNA devices...",
	"未发现局域网 DLNA 设备":              "No DLNA devices found on LAN",
	"本机作为 DLNA 接收端":               "Use This Device as DLNA Receiver",
	"提示：":                         "Notice: ",
	"运行中：":                        "Running: ",
	"增强投屏启动失败，已尝试使用原频道地址。":                                                         "Enhanced cast failed to start; trying the original channel URL instead.",
	"当前频道不是 http/https 地址，多数电视无法直接打开，可能投屏后没有画面。如无法播放请开启「增强投屏」":                     "This channel is not an http/https URL. Most TVs cannot open it directly and may show no video. Enable Enhanced Cast if playback fails.",
	"增强投屏启动失败，已尝试使用原频道地址。当前频道不是 http/https 地址，多数电视无法直接打开，可能投屏后没有画面。如无法播放请开启「增强投屏」": "Enhanced cast failed to start; trying the original channel URL instead. This channel is not an http/https URL. Most TVs cannot open it directly and may show no video. Enable Enhanced Cast if playback fails.",
	"增强投屏中继启动失败，当前频道已配置代理或凭据，禁止回退直连":                                               "Enhanced cast relay failed to start. Direct fallback is disabled because this channel uses a proxy or credentials.",
	"该设备正在被另一个投屏占用": "This device is currently in use by another cast session.",
	"当前没有正在进行的投屏":   "No active cast session.",
	"频道播放地址无效":      "Invalid channel stream URL.",
	"投屏失败。可能的原因：\n1. 当前频道需要特定的 header 才可以播放；\n2. 投屏设备所使用的播放器不支持解码该频道；\n3. 当前频道只能在特定的网络环境下播放，如 IPv6。\n请检查频道与投屏设备的网络连接，或尝试开启「增强投屏」。": "Cast failed. Possible reasons:\n1. This channel requires custom headers;\n2. The target device does not support this stream codec;\n3. This channel requires a specific network such as IPv6.\nCheck network connectivity or try enabling Enhanced Cast.",
}

var dictZhHant = map[string]string{
	"频道":              "頻道",
	"收藏":              "收藏",
	"配置":              "設定檔",
	"搜索":              "搜尋",
	"设置":              "設定",
	"我的配置":            "我的設定檔",
	"频道列表":            "頻道列表",
	"配置中心":            "設定檔中心",
	"聚合搜索":            "聚合搜尋",
	"快速播放":            "快速播放",
	"扫源工具":            "掃源工具",
	"刷新":              "重新整理",
	"编辑":              "編輯",
	"应用":              "套用",
	"导出":              "匯出",
	"归档":              "封存",
	"恢复":              "還原",
	"删除":              "刪除",
	"取消":              "取消",
	"关闭":              "關閉",
	"最小化":             "最小化",
	"最大化":             "最大化",
	"还原窗口":            "還原視窗",
	"关闭窗口":            "關閉視窗",
	"帮助":              "說明",
	"完成":              "完成",
	"保存修改":            "儲存變更",
	"通用":              "一般",
	"语言":              "語言",
	"缓存":              "快取",
	"视频":              "視訊",
	"高级":              "進階",
	"AI 字幕":           "AI 字幕",
	"实验室":             "實驗室",
	"关于":              "關於",
	"恢复所有设置":          "還原所有設定",
	"最近播放":            "最近播放",
	"全部频道":            "全部頻道",
	"播放":              "播放",
	"暂停":              "暫停",
	"上一频道":            "上一個頻道",
	"下一频道":            "下一個頻道",
	"静音":              "靜音",
	"音量":              "音量",
	"频道详情":            "頻道詳情",
	"信息":              "資訊",
	"节目单":             "節目單",
	"线路":              "線路",
	"收起":              "收起",
	"返回直播":            "返回直播",
	"DLNA 投屏":         "DLNA 投屏",
	"DLNA 投屏设备":       "DLNA 投屏裝置",
	"重新搜索":            "重新搜尋",
	"接收投屏":            "接收投屏",
	"宫格":              "宮格",
	"列表":              "列表",
	"简洁":              "簡潔",
	"外观":              "外觀",
	"侧边栏":             "側邊欄",
	"缓存管理":            "快取管理",
	"播放器设置":           "播放器設定",
	"字幕":              "字幕",
	"画面增强":            "畫面增強",
	"缓冲、换台与回看":        "緩衝、換台與回看",
	"频道列表显示":          "頻道列表顯示",
	"节目单配置":           "節目單設定",
	"解码与画面处理":         "解碼與畫面處理",
	"User-Agent 与请求头": "User-Agent 與請求標頭",
	"预览图抓取":           "預覽圖擷取",
	"网络、代理与传输协议":      "網路、代理與傳輸協定",
	"实时字幕与样式":         "即時字幕與樣式",
	"实时字幕翻译（6 大引擎）":   "即時字幕翻譯（6 大引擎）",
	"实验性功能":           "實驗性功能",
	"关于 饼干TV":         "關於 餅乾TV",
	"危险操作":            "危險操作",
	"开始扫描":            "開始掃描",
	"停止扫描":            "停止掃描",
	"全部添加":            "全部新增",
	"导出 M3U":          "匯出 M3U",
	"备扫链接地址模板":        "備掃連結位址範本",
	"扫描模式":            "掃描模式",
	"并发数":             "併發數",
	"超时（秒）":           "逾時（秒）",
	"音轨":              "音軌",
	"外播":              "外播",
	"增强":              "增強",
	"界面语言":            "介面語言",
	"界面样式":            "介面樣式",
	"标签栏":             "標籤列",
	"诊断":              "診斷",
	"回看":              "回看",
	"加日历":             "加入行事曆",
	"添加到系统日历提醒":       "新增提醒至系統行事曆",
	"分类管理":            "分類管理",
	"清空":              "清空",
	"单列表":             "單列表",
	"编辑分类":            "編輯分類",
	"查看详情":            "檢視詳情",
	"简介":              "簡介",
	"投电视":             "投射到電視",
	"语音识别模型":          "語音辨識模型",
	"字幕样式":            "字幕樣式",
	"翻译服务配置":          "翻譯服務設定",
	"播放与缓冲":           "播放與緩衝",
	"其他选项":            "其他選項",
	"解码":              "解碼",
	"网络":              "網路",
	"代理":              "代理",
	"预览图":             "預覽圖",
	"预览图缓存":           "預覽圖快取",
	"台标缓存":            "台標快取",
	"EPG 缓存":          "EPG 快取",
	"查看节目单":           "檢視節目單",
	"备选线路":            "備選線路",
	"画面显示":            "畫面顯示",
	"音频":              "音訊",
	"播放速度":            "播放速度",
	"进度":              "進度",
	"EPG":             "EPG",
	"取消收藏":            "取消收藏",
	"数据备份与恢复":         "資料備份與還原",

	"网络播放":   "網路播放",
	"本地播放":   "本機播放",
	"快速播放模式": "快速播放模式",
	"播放地址 *": "播放位址 *",
	"支持 http、rtp、rtsp、rtmp 等直播流地址": "支援 http、rtp、rtsp、rtmp 等直播串流位址",
	"频道名称":                       "頻道名稱",
	"频道名称（可选）":                   "頻道名稱（選填）",
	"Mozilla/5.0（可选）":            "Mozilla/5.0（選填）",
	"https://example.com（可选）":    "https://example.com（選填）",
	"HTTP 请求头":                   "HTTP 請求標頭",
	"HTTP 请求头（可选，每行 Key: Value）": "HTTP 請求標頭（選填，每行 Key: Value）",
	"HTTP 代理":                    "HTTP 代理",
	"SOCKS5 代理":                  "SOCKS5 代理",
	"host:port（可选）":              "host:port（選填）",
	"立即播放":                       "立即播放",
	"粘贴":                         "貼上",
	"播放历史":                       "播放歷史",
	"搜索播放历史":                     "搜尋播放歷史",
	"暂无播放历史":                     "暫無播放歷史",
	"填入":                         "填入",
	"删除记录":                       "刪除記錄",
	"本地视频":                       "本機影片",
	"所选视频只记录在此设备，不会同步到其他设备。": "所選影片僅記錄於此裝置，不會同步到其他裝置。",
	"选择视频文件...":           "選擇影片檔案…",
	"已添加视频":               "已新增影片",
	"暂无已添加视频":             "暫無已新增影片",
	"移除视频":                "移除影片",
	"高级选项":                "進階選項",
	"留空使用全局默认 User-Agent": "留空使用全域預設 User-Agent",
	"增强模式（支持组播/RTSP 探测与分辨率/编码识别）": "增強模式（支援組播/RTSP 探測與解析度/編碼識別）",
	"序号":  "序號",
	"名称":  "名稱",
	"编码":  "編碼",
	"分辨率": "解析度",
	"帧率":  "幀率",
	"延迟":  "延遲",
	"地址":  "位址",
	"输入包含区间表达式的地址并点击「开始扫描」": "輸入包含區間表達式的位址並點擊「開始掃描」",
	"正在探测候选地址...":           "正在探測候選位址…",
	"未发现可用频道":               "未發現可用頻道",
	"试播":                    "試播",
	"仅 1080P+":              "僅 1080P+",
	"仅 4K+":                 "僅 4K+",

	"示例：http://192.168.1.1:8080/rtp/239.0.0.(1-254):5140 · 支持 (0-9)/(00-99)/(0-f)": "範例：http://192.168.1.1:8080/rtp/239.0.0.(1-254):5140 · 支援 (0-9)/(00-99)/(0-f)",
	"将展开 %d 个候选地址（上限 %d）":                                                          "將展開 %d 個候選位址（上限 %d）",
	"进度 %d / %d · 发现可用 %d 条 · 失败 %d":                                               "進度 %d / %d · 發現可用 %d 條 · 失敗 %d",
	"（已完成）":               "（已完成）",
	"（已取消）":               "（已取消）",
	"成功: %d  失败: 0  共: 0": "成功: %d  失敗: 0  共: 0",

	"请输入以 http、rtp、rtsp、rtmp 等开头的有效直播流地址": "請輸入以 http、rtp、rtsp、rtmp 等開頭的有效直播串流位址",
	"请填写包含区间如 (0-9) 或 (0-f) 的备扫链接模板":      "請填寫包含區間如 (0-9) 或 (0-f) 的備掃連結範本",
	"没有符合条件（%s）的可用频道":                     "沒有符合條件（%s）的可用頻道",
	"准备配置失败：":    "準備設定檔失敗：",
	"保存配置失败：":    "儲存設定檔失敗：",
	"暂无可导出的扫描结果": "暫無可匯出的掃描結果",

	"直播中":                    "直播中",
	"拷贝":                     "複製",
	"拷贝回看链接":                 "複製回看連結",
	"已拷贝回看链接":                "已複製回看連結",
	"已在日历中打开提醒":              "已在行事曆中開啟提醒",
	"生成日历提醒失败：":              "建立行事曆提醒失敗：",
	"打开系统日历失败：":              "開啟系統行事曆失敗：",
	"重新加载中":                  "重新載入中",
	"已加载 · 成功 (%d 档 · %dms)": "已載入 · 成功 (%d 檔 · %dms)",
	"失败：":                    "失敗：",
	"失败":                     "失敗",
	"跳过":                     "略過",
	"跳过：":                    "略過：",
	"未尝试":                    "未嘗試",
	"EPG 加载诊断详情":             "EPG 載入診斷詳情",
	"重新加载中...":               "重新載入中...",
	"暂无 EPG 诊断记录":            "暫無 EPG 診斷記錄",
	"命中字段：%s = %s":           "命中欄位：%s = %s",
	"排查建议":                   "排查建議",
	"1. 核对频道 tvg-id / tvg-name 与 EPG 节目单是否一致": "1. 核對頻道 tvg-id / tvg-name 與 EPG 節目單是否一致",
	"2. 检查 EPG 地址可达性与网络代理配置":                  "2. 檢查 EPG 位址可達性與網路代理設定",
	"3. 核对系统时间与时区设置是否正确":                      "3. 核對系統時間與時區設定是否正確",
	"4. 点击「刷新」强制重建 EPG 缓存":                    "4. 點擊「重新整理」強制重建 EPG 快取",

	"外部播放器":                      "外部播放器",
	"使用 IINA 打开":                 "使用 IINA 開啟",
	"使用 VLC 打开":                  "使用 VLC 開啟",
	"停止投屏":                       "停止投屏",
	"隐藏控制栏 (H)":                  "隱藏控制列 (H)",
	"显示控制栏 (H)":                  "顯示控制列 (H)",
	"迷你小窗 / 画中画":                 "迷你小窗 / 畫中畫",
	"全屏 (F)":                     "全螢幕 (F)",
	"退出全屏 (F)":                   "離開全螢幕 (F)",
	"窗口置顶":                       "視窗置頂",
	"播放器窗口操作":                    "播放器視窗操作",
	"播放控制":                       "播放控制",
	"字幕设置":                       "字幕設定",
	"播放设置":                       "播放設定",
	"重新连接":                       "重新連線",
	"用增强引擎重试":                    "以增強引擎重試",
	"用 IINA 打开":                  "使用 IINA 開啟",
	"正在投屏：":                      "正在投屏：",
	"直播":                         "直播",
	"字幕: 自动":                     "字幕: 自動",
	"字幕: 实时":                     "字幕: 即時",
	"字幕: 双语":                     "字幕: 雙語",
	"关闭字幕":                       "關閉字幕",
	"内嵌字幕":                       "內嵌字幕",
	"自动内嵌字幕":                     "自動內嵌字幕",
	"内嵌显示":                       "內嵌顯示",
	"浮动显示":                       "浮動顯示",
	"加载本地字幕 (.srt/.vtt/.ass)...": "載入本機字幕 (.srt/.vtt/.ass)...",
	"AI 实时字幕":                    "AI 即時字幕",
	"AI 双语翻译字幕":                  "AI 雙語翻譯字幕",
	"开":                          "開",
	"画质增强 (反交错/硬件超分)":            "畫質增強 (去交錯/硬體超解析)",
	"帧率增强（2x 倍帧）":                "影格率增強（2x 倍影格）",
	"自适应":                        "自適應",
	"铺满":                         "填滿",
	"默认音轨":                       "預設音軌",
	"播放选项":                       "播放選項",
	"正在播放":                       "正在播放",
	"即将播放":                       "即將播放",
	"码率":                         "位元率",
	"网速":                         "網速",
	"下载":                         "下載",
	"声道":                         "聲道",
	"视频信息":                       "視訊資訊",
	"音频信息":                       "音訊資訊",
	"编码格式":                       "編碼格式",
	"动态范围":                       "動態範圍",
	"声道数":                        "聲道數",
	"采样率":                        "取樣率",
	"传输与线路":                      "傳輸與線路",
	"查看节目单来源详情":                  "檢視節目單來源詳情",
	"今天":                         "今天",
	"今日":                         "今日",
	"已播放":                        "已播放",
	"正在直播":                       "正在直播",
	"未播放":                        "未播放",
	"时长":                         "時長",
	"硬解":                         "硬解",
	"当前线路":                       "目前線路",
	"实时网速":                       "即時網速",
	"播放内核":                       "播放核心",
	"解码方式":                       "解碼方式",
	"视频码率":                       "視訊位元率",
	"音视频编码":                      "影音編碼",
	"周日":                         "週日",
	"周一":                         "週一",
	"周二":                         "週二",
	"周三":                         "週三",
	"周四":                         "週四",
	"周五":                         "週五",
	"周六":                         "週六",
	"播放进度":                       "播放進度",
	"拖动定位播放进度":                   "拖曳定位播放進度",
	"频道信息":                       "頻道資訊",
	"投屏":                         "投屏",
	"增强投屏（中继转封装）":                "增強投屏（中繼轉封裝）",
	"正在局域网搜索 UPnP / DLNA 投屏设备...": "正在區域網路搜尋 UPnP / DLNA 投屏裝置...",
	"未发现局域网 DLNA 设备":              "未發現區域網路 DLNA 裝置",
	"本机作为 DLNA 接收端":               "本機作為 DLNA 接收端",
	"提示：":                         "提示：",
	"运行中：":                        "執行中：",
	"增强投屏启动失败，已尝试使用原频道地址。":                                                         "增強投屏啟動失敗，已嘗試使用原頻道位址。",
	"当前频道不是 http/https 地址，多数电视无法直接打开，可能投屏后没有画面。如无法播放请开启「增强投屏」":                     "目前頻道不是 http/https 位址，多數電視無法直接開啟，可能投屏後沒有畫面。如無法播放請開啟「增強投屏」",
	"增强投屏启动失败，已尝试使用原频道地址。当前频道不是 http/https 地址，多数电视无法直接打开，可能投屏后没有画面。如无法播放请开启「增强投屏」": "增強投屏啟動失敗，已嘗試使用原頻道位址。目前頻道不是 http/https 位址，多數電視無法直接開啟，可能投屏後沒有畫面。如無法播放請開啟「增強投屏」",
	"增强投屏中继启动失败，当前频道已配置代理或凭据，禁止回退直连":                                               "增強投屏中繼啟動失敗，目前頻道已設定代理或憑證，禁止回退直連",
	"该设备正在被另一个投屏占用": "此裝置正被另一個投屏佔用",
	"当前没有正在进行的投屏":   "目前沒有正在進行的投屏",
	"频道播放地址无效":      "頻道播放位址無效",
	"投屏失败。可能的原因：\n1. 当前频道需要特定的 header 才可以播放；\n2. 投屏设备所使用的播放器不支持解码该频道；\n3. 当前频道只能在特定的网络环境下播放，如 IPv6。\n请检查频道与投屏设备的网络连接，或尝试开启「增强投屏」。": "投屏失敗。可能的原因：\n1. 目前頻道需要特定的 header 才可以播放；\n2. 投屏裝置使用的播放器不支援解碼該頻道；\n3. 目前頻道只能在特定的網路環境下播放，如 IPv6。\n請檢查頻道與投屏裝置的網路連線，或嘗試開啟「增強投屏」。",
}
