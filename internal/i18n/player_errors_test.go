package i18n

import (
	"strings"
	"testing"
	"unicode"
)

func TestWave19LaneCPlayerErrorCatalogs(t *testing.T) {
	keys := []string{
		"缺少频道信息",
		"该频道已配置专用代理，外部播放器无法强制经代理访问，请使用内置播放器",
		"当前频道需要特定的 header 才可以播放",
		"增强投屏中继未启动",
		"播放列表中没有可预载的下一频道",
		"下一频道没有可用的播放地址",
	}
	for _, opt := range SupportedLanguages() {
		t.Run(string(opt.Code), func(t *testing.T) {
			for _, key := range keys {
				value, ok := dictLookup(opt.Code, key)
				if !ok || strings.TrimSpace(value) == "" {
					t.Errorf("missing locale entry for %q", key)
					continue
				}
				if opt.Code != LangZhHans && value == key {
					t.Errorf("locale entry for %q uses the Simplified Chinese source", key)
				}
				switch opt.Code {
				case LangZhHans, LangZhHant, LangZhHK:
				case LangJa:
					if !strings.ContainsFunc(value, func(r rune) bool { return unicode.In(r, unicode.Hiragana, unicode.Katakana) }) {
						t.Errorf("locale entry for %q has no Japanese kana: %q", key, value)
					}
				default:
					if strings.ContainsFunc(value, func(r rune) bool { return unicode.Is(unicode.Han, r) }) {
						t.Errorf("locale entry for %q has unexpected Han characters: %q", key, value)
					}
				}
			}
		})
	}
}
