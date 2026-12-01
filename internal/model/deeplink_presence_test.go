package model

import "testing"

// TestParseDeepLinkBooleanPresenceFlags pins BUG-165: a deep link that carries
// `auto_refresh=0` must be distinguishable from one that omits the parameter,
// so a prefill flow can apply an explicit "off" without overwriting the target
// config's stored value when the link said nothing at all.
func TestParseDeepLinkBooleanPresenceFlags(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		auto     bool
		hasAuto  bool
		preview  bool
		hasPrev  bool
		delay    bool
		hasDelay bool
	}{
		{
			name: "all omitted",
			raw:  "aptv://add?url=https://example.test/list.m3u",
		},
		{
			name:     "explicit zero",
			raw:      "aptv://add?url=https://example.test/list.m3u&auto_refresh=0&disable_preview=0&disable_delay=0",
			hasAuto:  true,
			hasPrev:  true,
			hasDelay: true,
		},
		{
			name:     "explicit one",
			raw:      "aptv://add?url=https://example.test/list.m3u&auto_refresh=1&disable_preview=yes&disable_delay=on",
			auto:     true,
			hasAuto:  true,
			preview:  true,
			hasPrev:  true,
			delay:    true,
			hasDelay: true,
		},
		{
			name:     "empty value still counts as present",
			raw:      "aptv://add?url=https://example.test/list.m3u&auto_refresh=&disable_preview=",
			hasAuto:  true,
			hasPrev:  true,
			hasDelay: false,
		},
		{
			name:    "camelCase alias",
			raw:     "aptv://add?url=https://example.test/list.m3u&autoRefresh=true&noPreview=1",
			auto:    true,
			hasAuto: true,
			preview: true,
			hasPrev: true,
		},
		{
			name:     "hyphenated and hide aliases",
			raw:      "aptv://add?url=https://example.test/list.m3u&auto-refresh=true&no_preview=0&hideDelay=1",
			auto:     true,
			hasAuto:  true,
			hasPrev:  true,
			delay:    true,
			hasDelay: true,
		},
		{
			name:     "unrelated query keys do not set presence",
			raw:      "aptv://add?url=https://example.test/list.m3u&refresh_interval=30",
			hasAuto:  false,
			hasPrev:  false,
			hasDelay: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dl, err := ParseDeepLink(tc.raw)
			if err != nil {
				t.Fatalf("ParseDeepLink(%q) error: %v", tc.raw, err)
			}
			if dl.AutoRefresh != tc.auto {
				t.Errorf("AutoRefresh = %v, want %v", dl.AutoRefresh, tc.auto)
			}
			if dl.HasAutoRefresh != tc.hasAuto {
				t.Errorf("HasAutoRefresh = %v, want %v", dl.HasAutoRefresh, tc.hasAuto)
			}
			if dl.DisablePreview != tc.preview {
				t.Errorf("DisablePreview = %v, want %v", dl.DisablePreview, tc.preview)
			}
			if dl.HasDisablePreview != tc.hasPrev {
				t.Errorf("HasDisablePreview = %v, want %v", dl.HasDisablePreview, tc.hasPrev)
			}
			if dl.DisableDelay != tc.delay {
				t.Errorf("DisableDelay = %v, want %v", dl.DisableDelay, tc.delay)
			}
			if dl.HasDisableDelay != tc.hasDelay {
				t.Errorf("HasDisableDelay = %v, want %v", dl.HasDisableDelay, tc.hasDelay)
			}
		})
	}
}

// TestParseDeepLinkPresenceFlagsForPlayAndBlank keeps the presence flags working
// for the two non-add shapes, whose parsing walks the same query block.
func TestParseDeepLinkPresenceFlagsForPlayAndBlank(t *testing.T) {
	play, err := ParseDeepLink("aptv://play?url=https://example.test/live.m3u8&auto_refresh=0")
	if err != nil {
		t.Fatalf("play link: %v", err)
	}
	if play.Action != "play" || !play.HasAutoRefresh || play.AutoRefresh {
		t.Errorf("play link = action %q hasAuto=%v auto=%v, want play/true/false",
			play.Action, play.HasAutoRefresh, play.AutoRefresh)
	}
	blank, err := ParseDeepLink("kankan://blank?title=Demo&disable_delay=1")
	if err != nil {
		t.Fatalf("blank link: %v", err)
	}
	if blank.Action != "blank" || !blank.HasDisableDelay || !blank.DisableDelay {
		t.Errorf("blank link = action %q hasDelay=%v delay=%v, want blank/true/true",
			blank.Action, blank.HasDisableDelay, blank.DisableDelay)
	}
	if blank.HasAutoRefresh || blank.HasDisablePreview {
		t.Errorf("blank link reported absent flags as present: auto=%v preview=%v",
			blank.HasAutoRefresh, blank.HasDisablePreview)
	}
}

// TestDeepLinkQueryPresent checks the helper directly, including an empty value
// and a key that only differs by case (url.Values is case-sensitive).
func TestDeepLinkQueryPresent(t *testing.T) {
	q := map[string][]string{
		"auto_refresh":    {""},
		"disable_preview": {"1"},
	}
	if !deepLinkQueryPresent(q, "auto_refresh", "autoRefresh") {
		t.Error("empty-valued key must report present")
	}
	if deepLinkQueryPresent(q, "autoRefresh") {
		t.Error("camelCase alias alone must report absent")
	}
	if deepLinkQueryPresent(q, "disable_delay", "hide_delay") {
		t.Error("unrelated key must report absent")
	}
}
