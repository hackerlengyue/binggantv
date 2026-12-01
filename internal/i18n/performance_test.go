package i18n

import "testing"

func BenchmarkLocaleParser(b *testing.B) {
	for _, tag := range []string{"en_US.UTF-8", "zh-Hant-HK-u-rg-twzzzz", "zh_cn.utf-8"} {
		b.Run(tag, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, ok := parseLocaleLang(tag); !ok {
					b.Fatal("locale was not recognized")
				}
			}
		})
	}
}

func BenchmarkResolveLanguageEnvironment(b *testing.B) {
	for _, all := range []string{"en_US.UTF-8", "unknown", ""} {
		b.Run("LC_ALL="+all, func(b *testing.B) {
			b.Setenv("LC_ALL", all)
			b.Setenv("LC_MESSAGES", "de_DE.UTF-8")
			b.Setenv("LANGUAGE", "")
			b.Setenv("LANG", "zh_CN.UTF-8")
			b.ReportAllocs()
			for b.Loop() {
				ResolveLanguage(FollowSystem)
			}
		})
	}
}

func TestPOSIXLocaleMemoTracksPriorityChanges(t *testing.T) {
	old := preferPlatformLocaleBeforeEnv
	preferPlatformLocaleBeforeEnv = func() bool { return false }
	t.Cleanup(func() { preferPlatformLocaleBeforeEnv = old })
	t.Setenv("LC_MESSAGES", "ja_JP")
	t.Setenv("LANGUAGE", "")
	t.Setenv("LANG", "zh_CN")

	for _, tc := range []struct {
		all, messages string
		want          Lang
	}{
		{"en_US", "ja_JP", LangEn},
		{"en_US", "de_DE", LangEn},
		{"unknown", "de_DE", LangDe},
		{"unknown", "ja_JP", LangJa},
		{"", "", LangZhHans},
		{"en_US", "de_DE", LangEn},
	} {
		t.Setenv("LC_ALL", tc.all)
		t.Setenv("LC_MESSAGES", tc.messages)
		if got := ResolveLanguage(FollowSystem); got != tc.want {
			t.Fatalf("LC_ALL=%q, LC_MESSAGES=%q resolved to %q, want %q", tc.all, tc.messages, got, tc.want)
		}
	}
}
