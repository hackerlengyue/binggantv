package i18n

import (
	"testing"

	"binggantv/internal/netx"
)

// round70NetworkStatusDisplayNames lists every label netx.NetworkStatus.DisplayName
// can return. Settings renders it through tr(), so each one must exist in every
// dictionary that has a translation of its own. BUG-176.
var round70NetworkStatusDisplayNames = []string{
	"检测中",
	"仅 IPv4",
	"仅 IPv6",
	"IPv4 / IPv6 双栈",
	"网络不可用",
	"等待网络连接",
	"未知",
}

// TestNetworkStatusTranslationsAllLocales pins BUG-176: the detected network stack
// label used to reach the Settings window as raw Simplified Chinese in every
// language. Each locale (including English and Traditional Chinese) must now carry
// all seven status labels, and Simplified Chinese must stay the identity mapping.
func TestNetworkStatusTranslationsAllLocales(t *testing.T) {
	for _, key := range round70NetworkStatusDisplayNames {
		if got := TForLang(LangZhHans, key); got != key {
			t.Errorf("TForLang(zh-Hans, %q) = %q, want identity", key, got)
		}
	}
	for _, opt := range SupportedLanguages() {
		if opt.Code == LangZhHans {
			continue
		}
		t.Run(string(opt.Code), func(t *testing.T) {
			for _, key := range round70NetworkStatusDisplayNames {
				value, ok := dictLookup(opt.Code, key)
				if !ok {
					t.Errorf("language %s is missing network status label %q", opt.Code, key)
					continue
				}
				if value == "" || (value == key && opt.Code != LangZhHant && opt.Code != LangZhHK) {
					t.Errorf("language %s leaves %q untranslated", opt.Code, key)
				}
				if got := T(opt.SettingValue, key); got != value {
					t.Errorf("T(%q, %q) = %q, want %q", opt.SettingValue, key, got, value)
				}
			}
		})
	}
}

// TestNetworkStatusDisplayNameCoversEveryStatus keeps the dictionary list in step
// with the netx enum, so a new status cannot ship without its translations.
func TestNetworkStatusDisplayNameCoversEveryStatus(t *testing.T) {
	statuses := []netx.NetworkStatus{
		netx.StatusChecking,
		netx.StatusOffline,
		netx.StatusWaitingForConnection,
		netx.StatusIPv4Only,
		netx.StatusIPv6Only,
		netx.StatusDualStack,
		netx.StatusUnknown,
	}
	if len(statuses) != len(round70NetworkStatusDisplayNames) {
		t.Fatalf("status list has %d entries but the translation list has %d",
			len(statuses), len(round70NetworkStatusDisplayNames))
	}
	for _, st := range statuses {
		name := st.DisplayName()
		if !containsString(round70NetworkStatusDisplayNames, name) {
			t.Errorf("netx status %q renders %q, which has no translated label", st, name)
		}
	}
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}
