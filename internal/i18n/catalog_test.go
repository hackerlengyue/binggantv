package i18n

import (
	"slices"
	"strings"
	"testing"
)

func TestCatalogMessagesInEveryLocale(t *testing.T) {
	keys := []string{
		"检查更新过于频繁，请稍后重试",
		"无法写入剪贴板",
		"无法创建系统托盘图标",
		"当前系统环境不支持托盘图标",
		"打开保存对话框失败",
		"打开文件对话框失败",
		"系统操作失败",
		"翻译服务检测失败",
		"无法连接到服务器",
		"连接超时",
		"服务器返回 HTTP %d",
		"服务器返回了无效的 HTTP 响应",
		"更新信息无效",
		"本地存储不可用",
		"导出本地备份失败",
	}
	for _, opt := range SupportedLanguages() {
		t.Run(string(opt.Code), func(t *testing.T) {
			for _, key := range keys {
				got, ok := dictLookup(opt.Code, key)
				if !ok || strings.TrimSpace(got) == "" || (opt.Code != LangZhHans && got == key) {
					t.Errorf("missing message for %q", key)
				}
			}
		})
	}
}

func TestArabicCatalogIsolatesPlayerShortcutsAndSplitDimensions(t *testing.T) {
	for key, tokens := range map[string][]string{
		"已设置 A-B 起点 A":                {"A-B", "A"},
		"已设置 A-B 终点 B":                {"A-B", "B"},
		"已清除 A-B 循环":                  {"A-B"},
		"A-B 循环":                      {"A-B"},
		"设为起点 A ([)":                  {"["},
		"设为终点 B (])":                  {"]"},
		"清除 A-B 循环 (\\)":              {"A-B", "\\"},
		"旋转 90° (Shift+R)":            {"Shift+R"},
		"水平翻转 (Shift+H)":              {"Shift+H"},
		"垂直翻转 (Shift+V)":              {"Shift+V"},
		"画面与色彩调节… (Shift+C)":          {"Shift+C"},
		"6分屏 (3×2)":                              {"3×2"},
		"（含 HomePod -200ms，合计 %d ms）":            {"−200", "HomePod", "%d"},
		"9分屏 (3×3)":                              {"3×3"},
		"HomePod 模式会补偿 -200ms 无线延迟，切换时需要重新连接播放。确定开启吗？": {"HomePod", "-200ms"},
		"分屏预设 (%d/%d)":                           {"%d/%d"},
		"四宫格":                                    {"2×2"},
		"四宫格 (2×2)":                              {"2×2"},
	} {
		got := T("ar", key)
		for _, token := range tokens {
			if !strings.Contains(got, "\u2066"+token+"\u2069") {
				t.Errorf("%q does not isolate %q: %q", key, token, got)
			}
		}
	}
}

func TestE04CatalogCompletenessAllLocales(t *testing.T) {
	keys := []string{
		// Explicit E-04 UI keys
		"代理地址",
		"再次点击确认覆盖",
		"再次点击确认删除",
		"仅展示前 %d 项（服务器返回内容过多，已截断）",
		"输入内容为单个 HLS 流而非频道列表",
		"本地路径是文件夹，不是视频文件",
		"DASH 清单",
		// internal/source/sniffer.go SniffOutcome.Detail strings
		"请先输入直播源地址",
		"直播源地址格式不正确",
		"仅支持 HTTP/HTTPS 地址嗅探",
		"服务器返回异常状态码 HTTP %d",
		"响应范围未从起始位置开始，无法识别直播源",
		"响应范围长度与响应体长度不一致，无法识别直播源",
		"响应内容解压失败",
		"未能读取足够的响应内容以识别直播源",
		"读取响应内容失败",
		"网络请求超时",
		"网络请求已取消",
		"无法解析直播源服务器地址",
		"直播源服务器 TLS 证书校验失败",
		"网络请求失败",
		"响应内容为空",
		"HLS 播放列表",
		"M3U 频道列表",
		"返回内容为 HTML 网页而非直播源列表",
		"返回内容为 JSON 数据而非直播源列表",
		"TXT 频道列表",
		"媒体流",
		"单个流地址",
		"无法识别的响应内容",
		"MPEG-TS 媒体流",
		"FLV 媒体流",
		"MP4 媒体流",
		"Matroska 媒体流",
		"Ogg 媒体流",
		"RIFF 媒体流",
		"MP3 媒体流",
		"MPEG-PS 媒体流",
		"MPEG 音频流",
		// internal/browser/presets.go preset site names and categories
		"哔哩哔哩",
		"腾讯视频",
		"爱奇艺",
		"优酷",
		"芒果 TV",
		"央视网",
		"西瓜视频",
		"抖音",
		"小红书",
		"长视频",
		"短视频",
		"社区",
	}

	// Verify every key is unique in this list and present in every supported locale
	// with matching format verbs.
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if _, dup := seen[key]; dup {
			t.Fatalf("duplicate test key %q", key)
		}
		seen[key] = struct{}{}
	}

	for _, opt := range SupportedLanguages() {
		t.Run(string(opt.Code), func(t *testing.T) {
			for _, key := range keys {
				got, ok := dictLookup(opt.Code, key)
				if !ok || strings.TrimSpace(got) == "" {
					t.Errorf("missing or empty translation for %q", key)
					continue
				}
				kv, kerr := parseFormatArgSpec(key)
				vv, verr := parseFormatArgSpec(got)
				if kerr != nil || verr != nil || !slices.Equal(kv, vv) {
					t.Errorf("format spec mismatch for %q: key=%v (%v), got=%q %v (%v)", key, kv, kerr, got, vv, verr)
				}
			}
		})
	}

	// Verify Arabic UAX #9 LRI/PDI isolates around embedded Latin/numeric/protocol tokens.
	arabicIsolates := map[string][]string{
		"仅展示前 %d 项（服务器返回内容过多，已截断）": {"%d"},
		"输入内容为单个 HLS 流而非频道列表":      {"HLS"},
		"DASH 清单":                  {"DASH"},
		"仅支持 HTTP/HTTPS 地址嗅探":      {"HTTP/HTTPS"},
		"服务器返回异常状态码 HTTP %d":       {"HTTP %d"},
		"直播源服务器 TLS 证书校验失败":        {"TLS"},
		"HLS 播放列表":                 {"HLS"},
		"M3U 频道列表":                 {"M3U"},
		"返回内容为 HTML 网页而非直播源列表":     {"HTML"},
		"返回内容为 JSON 数据而非直播源列表":     {"JSON"},
		"TXT 频道列表":                 {"TXT"},
		"MPEG-TS 媒体流":              {"MPEG-TS"},
		"FLV 媒体流":                  {"FLV"},
		"MP4 媒体流":                  {"MP4"},
		"Matroska 媒体流":             {"Matroska"},
		"Ogg 媒体流":                  {"Ogg"},
		"RIFF 媒体流":                 {"RIFF"},
		"MP3 媒体流":                  {"MP3"},
		"MPEG-PS 媒体流":              {"MPEG-PS"},
		"MPEG 音频流":                 {"MPEG"},
		"哔哩哔哩":                     {"Bilibili"},
		"腾讯视频":                     {"Tencent Video"},
		"爱奇艺":                      {"iQIYI"},
		"优酷":                       {"Youku"},
		"芒果 TV":                    {"Mango TV"},
		"央视网":                      {"CCTV"},
		"西瓜视频":                     {"Xigua Video"},
		"抖音":                       {"Douyin"},
		"小红书":                      {"Xiaohongshu"},
	}
	for key, tokens := range arabicIsolates {
		got := TForLang(LangAr, key)
		for _, token := range tokens {
			if !strings.Contains(got, "\u2066"+token+"\u2069") {
				t.Errorf("Arabic %q does not isolate %q: %q", key, token, got)
			}
		}
	}

	// Verify zero duplicate keys across the entire catalog.tsv.
	lines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(catalogTSV, "\r\n", "\n"), "\n"), "\n")
	catalogSeen := make(map[string]int, len(lines))
	for i, line := range lines[1:] {
		key := strings.SplitN(line, "\t", 2)[0]
		if prev, dup := catalogSeen[key]; dup {
			t.Errorf("duplicate catalog.tsv key %q on lines %d and %d", key, prev, i+2)
		}
		catalogSeen[key] = i + 2
	}
}

func TestTranslateSniffDetail(t *testing.T) {
	if got, want := TranslateSniffDetail("en", "服务器返回异常状态码 HTTP 404"), "Server returned unexpected status code HTTP 404"; got != want {
		t.Errorf("TranslateSniffDetail(\"en\", 404) = %q, want %q", got, want)
	}

	for _, opt := range SupportedLanguages() {
		lang := string(opt.Code)
		for _, status := range []string{"403", "404", "502"} {
			got := TranslateSniffDetail(lang, "服务器返回异常状态码 HTTP "+status)
			if !strings.Contains(got, "HTTP "+status) {
				t.Errorf("TranslateSniffDetail(%q, HTTP %s) = %q, want substring %q", lang, status, got, "HTTP "+status)
			}
			if opt.Code != LangZhHans && got == "服务器返回异常状态码 HTTP "+status {
				t.Errorf("TranslateSniffDetail(%q, HTTP %s) was not translated: %q", lang, status, got)
			}
		}
	}

	if got := TranslateSniffDetail("ar", "服务器返回异常状态码 HTTP 404"); !strings.Contains(got, "\u2066HTTP 404\u2069") {
		t.Errorf("TranslateSniffDetail(\"ar\", HTTP 404) = %q, want isolated HTTP 404", got)
	}

	staticKeys := []string{
		"请先输入直播源地址",
		"仅支持 HTTP/HTTPS 地址嗅探",
		"HLS 播放列表",
		"响应内容为空",
		"网络请求超时",
	}
	for _, key := range staticKeys {
		for _, opt := range SupportedLanguages() {
			lang := string(opt.Code)
			if got, want := TranslateSniffDetail(lang, key), T(lang, key); got != want {
				t.Errorf("TranslateSniffDetail(%q, %q) = %q, want %q", lang, key, got, want)
			}
		}
	}

	for _, invalid := range []string{
		"服务器返回异常状态码 HTTP abc",
		"服务器返回异常状态码 HTTP 999",
		"服务器返回异常状态码 HTTP +404",
	} {
		if got := TranslateSniffDetail("en", invalid); got != invalid {
			t.Errorf("TranslateSniffDetail(\"en\", %q) = %q, want unchanged fallback", invalid, got)
		}
	}
}

func TestArabicCatalogBalancedIsolatesAndTokens(t *testing.T) {
	// Verify split-preset notices wrap %s in FSI..PDI so signed/numeric preset
	// names like "-200" are not reordered in RTL rendering.
	splitPresetKeys := []string{
		"已加载预设「%s」（%d 个频道已失效）",
		"已加载预设「%s」（%d 个频道读取失败）",
		"已加载预设「%s」（%d 个频道读取失败，%d 个频道已失效）",
	}
	for _, key := range splitPresetKeys {
		got := TForLang(LangAr, key)
		if !strings.Contains(got, "\u2068%s\u2069") {
			t.Errorf("Arabic %q does not wrap %%s in FSI..PDI: %q", key, got)
		}
		if !strings.Contains(got, "\u2066%d\u2069") {
			t.Errorf("Arabic %q does not wrap %%d in LRI..PDI: %q", key, got)
		}
	}

	// Verify RTSP, HTTP, and JSON backup rows isolate their Latin/numeric tokens.
	for key, tokens := range map[string][]string{
		"JSON 备份文件":                      {"JSON"},
		"RTSP over TCP":                  {"RTSP over TCP"},
		"RTSP 重定向检测":                     {"RTSP"},
		"自动读取并使用操作系统配置的 HTTP 代理":        {"HTTP"},
		"自动跟随 RTSP 301/302 重定向目标地址":     {"RTSP 301/302"},
		"服务器返回了无效的 HTTP 响应":             {"HTTP"},
		"音轨中继返回 HTTP %d":                 {"HTTP %d"},
		"WebDAV 云同步":                     {"WebDAV"},
	} {
		got := TForLang(LangAr, key)
		for _, token := range tokens {
			if !strings.Contains(got, "\u2066"+token+"\u2069") {
				t.Errorf("Arabic %q does not isolate %q: %q", key, token, got)
			}
		}
	}

	// Verify balanced UAX #9 isolates across ALL Arabic rows in catalog.tsv.
	lines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(catalogTSV, "\r\n", "\n"), "\n"), "\n")
	for i, line := range lines[1:] {
		cols := strings.Split(line, "\t")
		if len(cols) <= idxAr {
			t.Errorf("catalog.tsv line %d has only %d columns", i+2, len(cols))
			continue
		}
		ar := unescapeTSV(cols[idxAr])
		depth := 0
		for pos, r := range ar {
			switch r {
			case bidiLRI, '\u2067', bidiFSI:
				depth++
			case bidiPDI:
				depth--
				if depth < 0 {
					t.Errorf("catalog.tsv line %d (%q): Arabic isolate depth dropped below 0 at byte %d in %q", i+2, cols[0], pos, ar)
				}
			}
		}
		if depth != 0 {
			t.Errorf("catalog.tsv line %d (%q): unbalanced Arabic isolates (depth=%d) in %q", i+2, cols[0], depth, ar)
		}
	}
}
