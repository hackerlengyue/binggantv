package main

import (
	"testing"

	"binggantv/internal/scan"
)

func TestWave31ScanTemplateByteLimitText(t *testing.T) {
	err := &scan.ExpansionError{Kind: scan.ExpansionByteLimit, Limit: 1024}
	for _, tc := range []struct{ language, want string }{
		{"zh-Hans", "备扫链接格式有误：展开后的链接总长度超过上限（1024 字节）"},
		{"en", "Backup scan link format is invalid: Total length of expanded URLs exceeds the limit (1024 bytes)"},
	} {
		if got := scanTemplateErrorText(tc.language, err); got != tc.want {
			t.Errorf("scanTemplateErrorText(%q) = %q, want %q", tc.language, got, tc.want)
		}
	}
}
