package i18n

import (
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
		"6分屏 (3×2)":                   {"3×2"},
		"（含 HomePod -200ms，合计 %d ms）": {"−200", "HomePod", "%d"},
		"9分屏 (3×3)":                   {"3×3"},
	} {
		got := T("ar", key)
		for _, token := range tokens {
			if !strings.Contains(got, "\u2066"+token+"\u2069") {
				t.Errorf("%q does not isolate %q: %q", key, token, got)
			}
		}
	}
}
