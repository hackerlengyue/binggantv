package model

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestRound59ParseDeepLinkBlank pins the APTV Ch. 4.10 blank action: a blank config is
// created without a source, so the "missing url" guard that used to be dead for blank must
// now accept it while every other action still requires a target address.
func TestRound59ParseDeepLinkBlank(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		// wantErr is empty for a successful parse.
		wantErr string
		check   func(t *testing.T, dl *ConfigDeepLink)
	}{
		{
			name: "blank host needs no url",
			raw:  "aptv://blank",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "blank" || dl.Type != ConfigTypeBlank {
					t.Errorf("action/type = %q/%q, want blank/blank", dl.Action, dl.Type)
				}
				if dl.URL != "" {
					t.Errorf("url = %q, want empty", dl.URL)
				}
			},
		},
		{
			name: "type parameter selects blank",
			raw:  "aptv://add?type=blank&title=%E7%A9%BA%E7%99%BD%E9%85%8D%E7%BD%AE",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "blank" || dl.Type != ConfigTypeBlank {
					t.Errorf("action/type = %q/%q, want blank/blank", dl.Action, dl.Type)
				}
				if dl.Title != "空白配置" {
					t.Errorf("title = %q, want 空白配置", dl.Title)
				}
			},
		},
		{
			name: "explicit blank wins over credential inference",
			raw:  "aptv://blank?username=u&password=p",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "blank" || dl.Type != ConfigTypeBlank {
					t.Errorf("action/type = %q/%q, want blank/blank", dl.Action, dl.Type)
				}
			},
		},
		{
			name: "blank keeps a supplied url",
			raw:  "aptv://blank?url=http%3A%2F%2Fmanual.example%2F1.m3u8",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "blank" || dl.URL != "http://manual.example/1.m3u8" {
					t.Errorf("action/url = %q/%q", dl.Action, dl.URL)
				}
			},
		},
		{
			name: "play action keeps precedence over type blank",
			raw:  "aptv://play?type=blank&url=http%3A%2F%2Fx",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "play" {
					t.Errorf("action = %q, want play", dl.Action)
				}
			},
		},
		{
			name:    "add still requires a url",
			raw:     "aptv://add?type=remote",
			wantErr: "深链缺少目标地址 url",
		},
		{
			name:    "bare scheme still requires a url",
			raw:     "aptv://",
			wantErr: "深链缺少目标地址 url",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dl, err := ParseDeepLink(tc.raw)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ParseDeepLink(%q) err = %v, want containing %q", tc.raw, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseDeepLink(%q) unexpected error: %v", tc.raw, err)
			}
			tc.check(t, dl)
		})
	}
}

// TestRound59ParseDeepLinkOptionalParams covers the add-config prefill flags carried by the
// standard query parameter names (APTV Ch. 4.10).
func TestRound59ParseDeepLinkOptionalParams(t *testing.T) {
	dl, err := ParseDeepLink("aptv://add?url=https%3A%2F%2Fex.com%2Flist.m3u" +
		"&proxy=http%3A%2F%2F127.0.0.1%3A7890" +
		"&auto_refresh=1&refresh_interval=120&disable_preview=true&disable_delay=on")
	if err != nil {
		t.Fatalf("ParseDeepLink: %v", err)
	}
	if dl.Proxy != "http://127.0.0.1:7890" {
		t.Errorf("proxy = %q, want http://127.0.0.1:7890", dl.Proxy)
	}
	if !dl.AutoRefresh {
		t.Error("auto_refresh = false, want true")
	}
	if dl.RefreshInterval != 120 {
		t.Errorf("refresh_interval = %d, want 120", dl.RefreshInterval)
	}
	if !dl.DisablePreview {
		t.Error("disable_preview = false, want true")
	}
	if !dl.DisableDelay {
		t.Error("disable_delay = false, want true")
	}
}

// TestRound59ParseDeepLinkOptionalParamAliases accepts the camelCase, dashed and legacy
// (no_preview / hide_delay) spellings other apps already emit.
func TestRound59ParseDeepLinkOptionalParamAliases(t *testing.T) {
	dl, err := ParseDeepLink("aptv://add?url=http%3A%2F%2Fx" +
		"&socks5=socks5%3A%2F%2Fp.example%3A1080" +
		"&autoRefresh=yes&refreshInterval=30&no_preview=TRUE&hideDelay=1")
	if err != nil {
		t.Fatalf("ParseDeepLink: %v", err)
	}
	if dl.Proxy != "socks5://p.example:1080" {
		t.Errorf("proxy = %q, want socks5://p.example:1080", dl.Proxy)
	}
	if !dl.AutoRefresh || dl.RefreshInterval != 30 || !dl.DisablePreview || !dl.DisableDelay {
		t.Errorf("autoRefresh=%v interval=%d preview=%v delay=%v, want true/30/true/true",
			dl.AutoRefresh, dl.RefreshInterval, dl.DisablePreview, dl.DisableDelay)
	}
}

// TestRound59ParseDeepLinkOptionalParamInvalidValues ignores malformed flags so a hand-typed
// link can never persist an absurd refresh interval or a truthy-looking bogus boolean.
func TestRound59ParseDeepLinkOptionalParamInvalidValues(t *testing.T) {
	dl, err := ParseDeepLink("aptv://add?url=http%3A%2F%2Fx" +
		"&auto_refresh=0&refresh_interval=abc&disable_preview=bogus&disable_delay=off")
	if err != nil {
		t.Fatalf("ParseDeepLink: %v", err)
	}
	if dl.AutoRefresh || dl.DisablePreview || dl.DisableDelay {
		t.Errorf("flags = %v/%v/%v, want all false", dl.AutoRefresh, dl.DisablePreview, dl.DisableDelay)
	}
	if dl.RefreshInterval != 0 {
		t.Errorf("refresh_interval = %d, want 0 (ignored)", dl.RefreshInterval)
	}

	for _, raw := range []string{
		"aptv://add?url=http%3A%2F%2Fx&refresh_interval=0",
		"aptv://add?url=http%3A%2F%2Fx&refresh_interval=-5",
		"aptv://add?url=http%3A%2F%2Fx&refresh_interval=99999999",
	} {
		got, err := ParseDeepLink(raw)
		if err != nil {
			t.Fatalf("ParseDeepLink(%q): %v", raw, err)
		}
		if got.RefreshInterval != 0 {
			t.Errorf("ParseDeepLink(%q) refresh_interval = %d, want 0", raw, got.RefreshInterval)
		}
	}
}

// TestRound59ConfigJSONCarriesPlaybackState pins the backup wire format: LastPlay and
// CategoryMap must survive a JSON round trip and stay absent (omitempty) when empty.
func TestRound59ConfigJSONCarriesPlaybackState(t *testing.T) {
	cfg := Config{
		ID:          "cfg-json",
		Title:       "T",
		LastPlay:    Channel{KeyName: "体育台", KeyURL: "http://live.example/sport.m3u8"},
		CategoryMap: map[string]int{"新闻": 0, "体育": 1},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, key := range []string{`"lastPlay"`, `"categoryMap"`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("config JSON %s is missing %s", raw, key)
		}
	}
	var back Config
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if back.LastPlay[KeyName] != "体育台" || back.LastPlay[KeyURL] != "http://live.example/sport.m3u8" {
		t.Errorf("lastPlay round trip = %+v", back.LastPlay)
	}
	if back.CategoryMap["新闻"] != 0 || back.CategoryMap["体育"] != 1 {
		t.Errorf("categoryMap round trip = %+v", back.CategoryMap)
	}

	empty, err := json.Marshal(Config{ID: "cfg-empty", Title: "E"})
	if err != nil {
		t.Fatalf("Marshal empty: %v", err)
	}
	for _, key := range []string{"lastPlay", "categoryMap"} {
		if strings.Contains(string(empty), `"`+key+`"`) {
			t.Errorf("empty config JSON %s must omit %s", empty, key)
		}
	}
}
