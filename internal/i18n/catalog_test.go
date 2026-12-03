package i18n

import (
	"strings"
	"testing"
)

func TestUpdateRateLimitMessageInEveryLocale(t *testing.T) {
	const key = "检查更新过于频繁，请稍后重试"
	for _, opt := range SupportedLanguages() {
		t.Run(string(opt.Code), func(t *testing.T) {
			got, ok := dictLookup(opt.Code, key)
			if !ok || strings.TrimSpace(got) == "" || (opt.Code != LangZhHans && got == key) {
				t.Fatalf("missing update rate-limit message for %s", opt.Code)
			}
		})
	}
}
