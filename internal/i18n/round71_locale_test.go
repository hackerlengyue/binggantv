package i18n

import "testing"

func TestRound71ChineseLocaleExtensionsPreserveRegion(t *testing.T) {
	t.Cleanup(func() { SetRuntimeSystemLocale("") })
	for tag, want := range map[string]Lang{
		"zh-TW-u-nu-hanidec":      LangZhHant,
		"zh-MO-x-local":           LangZhHant,
		"zh-Hant-HK-u-ca-chinese": LangZhHK,
		"zh-Hans-CN-x-hant":       LangZhHans,
	} {
		SetRuntimeSystemLocale(tag)
		if got := ResolveLanguage(FollowSystemOption().SettingValue); got != want {
			t.Errorf("follow system with %q = %q, want %q", tag, got, want)
		}
	}
}
