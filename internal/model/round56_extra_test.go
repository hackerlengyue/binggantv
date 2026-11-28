package model

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Dictionary keys (extra.go)
// ---------------------------------------------------------------------------

// TestRound56ExtraDictionaryKeys locks the exact wire values of every channel
// dictionary key constant. These strings are persisted in the store, exported
// into playlist files and cross-read by the parser, so a rename here would
// silently break compatibility with existing data.
func TestRound56ExtraDictionaryKeys(t *testing.T) {
	pairs := []struct {
		got, want string
	}{
		{KeyIsFusion, "is-fusion"},
		{KeyFusionVideo, "fusion-video"},
		{KeyFusionAudio, "fusion-audio"},
		{KeyVideoDelay, "video-delay"},
		{KeyAudioDelay, "audio-delay"},
		{KeyStalkerPortal, "stalker-portal"},
		{KeyStalkerMAC, "stalker-mac"},
		{KeyStalkerEndpt, "stalker-endpoint"},
		{KeySourceProxyID, "source-proxy-id"},
		{KeySourceDirectProxy, "source-direct-proxy"},
		{KeyMergeSourceID, "merge-source-id"},
		{KeyXtreamServer, "xtream-server"},
		{KeyXtreamUser, "xtream-user"},
		{KeyXtreamPass, "xtream-pass"},
		{KeySkipGlobalHeaders, "skip-global-headers"},
		{KeyForceBuiltinPlayer, "force-builtin-player"},
	}
	if len(pairs) != 16 {
		t.Fatalf("key table has %d entries, expected 16 — update this test when adding keys", len(pairs))
	}
	for _, p := range pairs {
		if p.got != p.want {
			t.Errorf("dictionary key = %q, want %q", p.got, p.want)
		}
	}
}

// ---------------------------------------------------------------------------
// UserProxy.URLString (extra.go)
// ---------------------------------------------------------------------------

func TestRound56UserProxyURLString(t *testing.T) {
	cases := []struct {
		name string
		p    UserProxy
		want string
	}{
		{"empty proxy renders bare scheme", UserProxy{}, "http:"},
		{"http type explicit", UserProxy{Type: "HTTP", Host: "127.0.0.1", Port: "8080"}, "http://127.0.0.1:8080"},
		{"socks5", UserProxy{Type: "SOCKS5", Host: "127.0.0.1", Port: "1080"}, "socks5://127.0.0.1:1080"},
		{"socks5h maps to socks5", UserProxy{Type: "socks5h", Host: "h", Port: "1080"}, "socks5://h:1080"},
		{"type case and spaces ignored", UserProxy{Type: "  SoCkS5  ", Host: "h", Port: "1"}, "socks5://h:1"},
		{"https type stays http scheme", UserProxy{Type: "HTTPS", Host: "h", Port: "1"}, "http://h:1"},
		{"unknown type falls back to http", UserProxy{Type: "SS", Host: "h", Port: "1"}, "http://h:1"},
		{"host and port whitespace trimmed", UserProxy{Type: "http", Host: "  h.example  ", Port: " 8080 "}, "http://h.example:8080"},
		{"empty port renders host only", UserProxy{Host: "h.example"}, "http://h.example"},
		{"empty host keeps port", UserProxy{Port: "1080"}, "http://:1080"},
		{"ipv6 bare with port", UserProxy{Type: "socks5", Host: "::1", Port: "1080"}, "socks5://[::1]:1080"},
		{"ipv6 prebracketed with port", UserProxy{Host: "[2001:db8::1]", Port: "1080"}, "http://[2001:db8::1]:1080"},
		{"ipv6 bare without port gets brackets", UserProxy{Host: "::1"}, "http://[::1]"},
		{"ipv6 prebracketed without port stays", UserProxy{Host: "[::1]"}, "http://[::1]"},
		{"ipv6 with zone id keeps brackets", UserProxy{Type: "socks5", Host: "fe80::1%eth0", Port: "1080"}, "socks5://[fe80::1%25eth0]:1080"},
		// A "host:port" pasted into the Host field with no Port set is bracketed
		// verbatim; the settings form and ParseProxyURL reject such input, and
		// URLString keeps it round-trippable rather than silently reinterpreting.
		{"bracketed hostport kept verbatim", UserProxy{Host: "[::1]:1080"}, "http://[::1]:1080"},
		{"basic auth", UserProxy{Host: "h", Port: "80", Username: "u", Password: "p"}, "http://u:p@h:80"},
		{"username only keeps colon form", UserProxy{Host: "h", Port: "80", Username: "u"}, "http://u:@h:80"},
		{"password only keeps colon form", UserProxy{Host: "h", Port: "80", Password: "p"}, "http://:p@h:80"},
		{"garbage port passes through for caller validation", UserProxy{Host: "h", Port: "abc"}, "http://h:abc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.URLString(); got != tc.want {
				t.Errorf("URLString() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRound56UserProxyURLStringCredentialRoundtrip checks that credentials
// containing URL metacharacters are percent-encoded by URLString and survive a
// url.Parse roundtrip unchanged. Expected values are derived from the same
// variables, so the test never hard-codes two textual forms of one secret.
func TestRound56UserProxyURLStringCredentialRoundtrip(t *testing.T) {
	const user, pass = "user name", "p@ss:w/ord%2"
	p := UserProxy{Type: "socks5", Host: "h.example", Port: "8080", Username: user, Password: pass}
	raw := p.URLString()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("URLString() %q does not parse: %v", raw, err)
	}
	if u.Scheme != "socks5" {
		t.Errorf("scheme = %q, want socks5", u.Scheme)
	}
	if u.Hostname() != "h.example" || u.Port() != "8080" {
		t.Errorf("host/port = %q/%q, want h.example/8080", u.Hostname(), u.Port())
	}
	if u.User == nil {
		t.Fatalf("URLString() dropped userinfo: %q", raw)
	}
	if got := u.User.Username(); got != user {
		t.Errorf("username roundtrip = %q, want %q", got, user)
	}
	if got, ok := u.User.Password(); !ok || got != pass {
		t.Errorf("password roundtrip = %q (ok=%v), want %q", got, ok, pass)
	}
}

// ---------------------------------------------------------------------------
// UserProxy.PortInt (extra.go)
// ---------------------------------------------------------------------------

func TestRound56UserProxyPortInt(t *testing.T) {
	cases := []struct {
		name string
		port string
		want int
	}{
		{"valid", "8080", 8080},
		{"padded", "  8080  ", 8080},
		{"lowest", "1", 1},
		{"highest", "65535", 65535},
		{"leading zeros", "08080", 8080},
		{"plus sign", "+8080", 8080},
		{"empty", "", 0},
		{"zero", "0", 0},
		{"negative", "-1", 0},
		{"above range", "65536", 0},
		{"far above range", "99999999999999999999", 0},
		{"non numeric", "abc", 0},
		{"float", "80.5", 0},
		{"hex", "0x1f", 0},
		{"fullwidth digits", "６５", 0},
		{"newlines trimmed", "\n\t8080\r\n", 8080},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := UserProxy{Port: tc.port}
			if got := p.PortInt(); got != tc.want {
				t.Errorf("PortInt(%q) = %d, want %d", tc.port, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// UserProxy.DisplayName (extra.go)
// ---------------------------------------------------------------------------

func TestRound56UserProxyDisplayName(t *testing.T) {
	cases := []struct {
		name string
		p    UserProxy
		want string
	}{
		{"name wins over fallback", UserProxy{Name: "  Home Proxy  ", Type: "http", Host: "h", Port: "1"}, "Home Proxy"},
		{"type case and padding normalized", UserProxy{Type: " socks5 ", Host: "proxy1"}, "SOCKS5 proxy1:"},
		{"ipv6 host bracketed in fallback", UserProxy{Type: "socks5", Host: "::1", Port: "1080"}, "SOCKS5 [::1]:1080"},
		{"pre-bracketed ipv6 with port", UserProxy{Type: "socks5", Host: "[::1]", Port: "1080"}, "SOCKS5 [::1]:1080"},
		{"pre-bracketed ipv6 with zone and port", UserProxy{Type: "socks5", Host: "[fe80::1%eth0]", Port: "1080"}, "SOCKS5 [fe80::1%eth0]:1080"},
		{"ipv6 host without port", UserProxy{Type: "socks5", Host: "[::1]"}, "SOCKS5 [::1]:"},
		{"whitespace-only name falls back", UserProxy{Name: "   ", Type: "http", Host: "h", Port: "8080"}, "HTTP h:8080"},
		// Current quirk: an empty Type renders a leading space in the fallback
		// label. Locked here so any future fix is a conscious behavior change.
		{"empty type leaves leading space", UserProxy{Host: "h", Port: "1"}, " h:1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.DisplayName(); got != tc.want {
				t.Errorf("DisplayName() = %q, want %q", got, tc.want)
			}
		})
	}

	// Credentials must never surface in UI labels.
	p := UserProxy{Type: "http", Host: "h", Port: "1", Username: "u1", Password: "p1"}
	if label := p.DisplayName(); strings.Contains(label, "u1") || strings.Contains(label, "p1") {
		t.Errorf("DisplayName() = %q leaks credentials", label)
	}
}

// ---------------------------------------------------------------------------
// UserProxy JSON tags (extra.go)
// ---------------------------------------------------------------------------

func TestRound56UserProxyJSONTags(t *testing.T) {
	p := UserProxy{ID: "p1", Name: "N", Type: "HTTP", Host: "h", Port: "80", Seq: 7, CreatedAt: time.Unix(1700000000, 0).UTC()}
	out, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	s := string(out)
	for _, want := range []string{`"id":"p1"`, `"name":"N"`, `"type":"HTTP"`, `"host":"h"`, `"port":"80"`, `"seq":7`, `"createdAt":"2023-11-14T22:13:20Z"`} {
		if !strings.Contains(s, want) {
			t.Errorf("marshaled proxy missing %s: %s", want, s)
		}
	}
	if strings.Contains(s, "username") || strings.Contains(s, "password") {
		t.Errorf("empty credentials must be omitted: %s", s)
	}

	p.Username, p.Password = "u", "p"
	out, err = json.Marshal(p)
	if err != nil {
		t.Fatalf("Marshal with credentials: %v", err)
	}
	if s = string(out); !strings.Contains(s, `"username":"u"`) || !strings.Contains(s, `"password":"p"`) {
		t.Errorf("credentials must roundtrip through JSON: %s", s)
	}
	var back UserProxy
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if back.Username != "u" || back.Password != "p" || back.ID != "p1" || back.Port != "80" || back.Seq != 7 || !back.CreatedAt.Equal(p.CreatedAt) {
		t.Errorf("UserProxy JSON roundtrip lost fields: %+v", back)
	}
}

// ---------------------------------------------------------------------------
// Persistence struct JSON tags (extra.go)
// ---------------------------------------------------------------------------

func TestRound56ExtraStructJSONTags(t *testing.T) {
	// RecentlyPlay: configId is omitempty.
	rpOut, err := json.Marshal(RecentlyPlay{Key: "k", Channel: Channel{KeyName: "n"}, Seq: 3, PlayedAt: time.Unix(1700000000, 0).UTC()})
	if err != nil {
		t.Fatalf("Marshal RecentlyPlay: %v", err)
	}
	rp := string(rpOut)
	for _, want := range []string{`"key":"k"`, `"channel"`, `"seq":3`, `"playedAt"`} {
		if !strings.Contains(rp, want) {
			t.Errorf("RecentlyPlay JSON missing %s: %s", want, rp)
		}
	}
	if strings.Contains(rp, "configId") {
		t.Errorf("empty configId must be omitted: %s", rp)
	}
	rpOut, _ = json.Marshal(RecentlyPlay{ConfigID: "cfg-9"})
	if !strings.Contains(string(rpOut), `"configId":"cfg-9"`) {
		t.Errorf("set configId must persist: %s", rpOut)
	}

	// PlaybackProgress.
	ppOut, err := json.Marshal(PlaybackProgress{ID: "i", Kind: "local", PositionSec: 12.5, DurationSec: 90, UpdatedAt: time.Unix(1700000000, 0).UTC()})
	if err != nil {
		t.Fatalf("Marshal PlaybackProgress: %v", err)
	}
	pp := string(ppOut)
	for _, want := range []string{`"id":"i"`, `"kind":"local"`, `"positionSec":12.5`, `"durationSec":90`, `"updatedAt"`} {
		if !strings.Contains(pp, want) {
			t.Errorf("PlaybackProgress JSON missing %s: %s", want, pp)
		}
	}

	// FusionCalibration: negative delays are legitimate manual corrections.
	fcOut, err := json.Marshal(FusionCalibration{ChannelKey: "ck", VideoDelayMs: 10, AudioDelayMs: -5, UpdatedAt: time.Unix(1700000000, 0).UTC()})
	if err != nil {
		t.Fatalf("Marshal FusionCalibration: %v", err)
	}
	fc := string(fcOut)
	for _, want := range []string{`"channelKey":"ck"`, `"videoDelayMs":10`, `"audioDelayMs":-5`, `"updatedAt"`} {
		if !strings.Contains(fc, want) {
			t.Errorf("FusionCalibration JSON missing %s: %s", want, fc)
		}
	}
}

// ---------------------------------------------------------------------------
// ParseDeepLink (extra.go)
// ---------------------------------------------------------------------------

func TestRound56ParseDeepLinkActions(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		check func(t *testing.T, dl *ConfigDeepLink)
	}{
		{
			name: "add maps to remote",
			raw:  "aptv://add?url=https%3A%2F%2Fex.com%2Flist.m3u&title=My%20TV",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "remote" || dl.Type != ConfigTypeRemote {
					t.Errorf("action/type = %q/%q, want remote", dl.Action, dl.Type)
				}
				if dl.URL != "https://ex.com/list.m3u" || dl.Title != "My TV" {
					t.Errorf("url/title = %q/%q", dl.URL, dl.Title)
				}
			},
		},
		{
			name: "name alias fills title when title absent",
			raw:  "aptv://add?url=http%3A%2F%2Fx&name=Alias",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Title != "Alias" {
					t.Errorf("title = %q, want Alias", dl.Title)
				}
			},
		},
		{
			name: "title wins over name",
			raw:  "aptv://play?url=http%3A%2F%2Fx&title=Real&name=Alias",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Title != "Real" {
					t.Errorf("title = %q, want Real", dl.Title)
				}
			},
		},
		{
			name: "xtream by host with server and credential aliases",
			raw:  "aptv://xtream?server=http%3A%2F%2Fs.tv&user=bob&pass=pw",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "xtream" || dl.Type != ConfigTypeXtream {
					t.Errorf("action/type = %q/%q, want xtream", dl.Action, dl.Type)
				}
				if dl.URL != "http://s.tv" || dl.Username != "bob" || dl.Password != "pw" {
					t.Errorf("url/user/pass = %q/%q/%q", dl.URL, dl.Username, dl.Password)
				}
			},
		},
		{
			name: "credentials imply xtream on unknown host",
			raw:  "aptv://custom?url=http%3A%2F%2Fs.tv&username=a&password=b",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "xtream" || dl.Type != ConfigTypeXtream {
					t.Errorf("action/type = %q/%q, want xtream", dl.Action, dl.Type)
				}
			},
		},
		{
			name: "stalker by host with portal alias",
			raw:  "aptv://stalker?portal=http%3A%2F%2Fp.tv&mac=00%3A1A%3A79%3A03%3A56%3A7C",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "stalker" || dl.Type != ConfigTypeStalker {
					t.Errorf("action/type = %q/%q, want stalker", dl.Action, dl.Type)
				}
				if dl.URL != "http://p.tv" || dl.MAC != "00:1A:79:03:56:7C" {
					t.Errorf("url/mac = %q/%q", dl.URL, dl.MAC)
				}
			},
		},
		{
			name: "mac alone implies stalker",
			raw:  "aptv://remote?url=http%3A%2F%2Fx&mac=M",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "stalker" || dl.Type != ConfigTypeStalker || dl.MAC != "M" {
					t.Errorf("action/type/mac = %q/%q/%q, want stalker/M", dl.Action, dl.Type, dl.MAC)
				}
			},
		},
		{
			name: "type parameter selects stalker",
			raw:  "aptv://add?type=stalker&url=http%3A%2F%2Fp.tv",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "stalker" || dl.Type != ConfigTypeStalker {
					t.Errorf("action/type = %q/%q, want stalker", dl.Action, dl.Type)
				}
			},
		},
		{
			name: "type parameter selects xtream",
			raw:  "aptv://add?type=xtream&url=http%3A%2F%2Fs.tv",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "xtream" || dl.Type != ConfigTypeXtream {
					t.Errorf("action/type = %q/%q, want xtream", dl.Action, dl.Type)
				}
			},
		},
		{
			name: "play carries ua referer and headers",
			raw:  "aptv://play?url=http%3A%2F%2Fx%2Fs.m3u8&name=N&ua=TestAgent&referer=http%3A%2F%2Fr%2F&headers=X%3A%20v",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "play" {
					t.Errorf("action = %q, want play", dl.Action)
				}
				if dl.UserAgent != "TestAgent" || dl.Referer != "http://r/" || dl.Headers != "X: v" || dl.Title != "N" {
					t.Errorf("ua/referer/headers/name = %q/%q/%q/%q", dl.UserAgent, dl.Referer, dl.Headers, dl.Title)
				}
			},
		},
		{
			name: "referrer userAgent and header aliases",
			raw:  "aptv://play?url=http%3A%2F%2Fx&referrer=rr&userAgent=ua2&user-agent=ua3&header=H%3A%201",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Referer != "rr" {
					t.Errorf("referer alias = %q, want rr", dl.Referer)
				}
				if dl.UserAgent != "ua2" {
					t.Errorf("userAgent alias = %q, want ua2 (first alias wins)", dl.UserAgent)
				}
				if dl.Headers != "H: 1" {
					t.Errorf("header alias = %q, want H: 1", dl.Headers)
				}
			},
		},
		{
			name: "epg aliases",
			raw:  "aptv://add?url=http%3A%2F%2Fx&epgUrl=http%3A%2F%2Fe1",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.EPGURL != "http://e1" {
					t.Errorf("epgUrl alias = %q", dl.EPGURL)
				}
			},
		},
		{
			name: "type=play parameter overrides add host",
			raw:  "aptv://add?type=play&url=http%3A%2F%2Fx",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "play" {
					t.Errorf("action = %q, want play", dl.Action)
				}
			},
		},
		{
			name: "play beats xtream credentials",
			raw:  "aptv://play?url=http%3A%2F%2Fx&username=u&password=p",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "play" {
					t.Errorf("action = %q, want play (play has precedence)", dl.Action)
				}
			},
		},
		{
			name: "xtream beats stalker mac",
			raw:  "aptv://add?url=http%3A%2F%2Fx&username=u&password=p&mac=M",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "xtream" {
					t.Errorf("action = %q, want xtream (credentials beat mac)", dl.Action)
				}
			},
		},
		{
			name: "xtream host beats stalker mac",
			raw:  "aptv://xtream?url=http%3A%2F%2Fx&mac=M",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "xtream" || dl.Type != ConfigTypeXtream {
					t.Errorf("action/type = %q/%q, want xtream", dl.Action, dl.Type)
				}
			},
		},
		{
			name: "unknown action falls back to remote",
			raw:  "aptv://whatever?url=http%3A%2F%2Fx",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "remote" || dl.Type != ConfigTypeRemote {
					t.Errorf("action/type = %q/%q, want remote", dl.Action, dl.Type)
				}
			},
		},
		{
			name: "empty action with url defaults to remote",
			raw:  "aptv://?url=http%3A%2F%2Fx",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "remote" {
					t.Errorf("action = %q, want remote", dl.Action)
				}
			},
		},
		{
			name: "trailing slash on host action",
			raw:  "aptv://add/?url=http%3A%2F%2Fx",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "remote" || dl.URL != "http://x" {
					t.Errorf("action/url = %q/%q, want remote/http://x", dl.Action, dl.URL)
				}
			},
		},
		{
			name: "path form play (triple slash)",
			raw:  "kankan:///play?url=http%3A%2F%2Fx%2Fs.m3u8",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "play" {
					t.Errorf("action = %q, want play", dl.Action)
				}
			},
		},
		{
			name: "path form xtream (triple slash)",
			raw:  "aptv:///xtream?url=http%3A%2F%2Fs.tv&username=u&password=p",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "xtream" || dl.Type != ConfigTypeXtream {
					t.Errorf("action/type = %q/%q, want xtream", dl.Action, dl.Type)
				}
			},
		},
		{
			name: "opaque form still reads query",
			raw:  "aptv:add?url=http%3A%2F%2Fx",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "remote" || dl.URL != "http://x" {
					t.Errorf("action/url = %q/%q, want remote/http://x", dl.Action, dl.URL)
				}
			},
		},
		{
			name: "raw input padded with whitespace",
			raw:  "   aptv://add?url=http%3A%2F%2Fx   ",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "remote" || dl.URL != "http://x" {
					t.Errorf("action/url = %q/%q", dl.Action, dl.URL)
				}
			},
		},
		{
			name: "ipv6 stream url",
			raw:  "aptv://play?url=http%3A%2F%2F%5B%3A%3A1%5D%3A8080%2Fs.m3u8",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "play" || dl.URL != "http://[::1]:8080/s.m3u8" {
					t.Errorf("action/url = %q/%q", dl.Action, dl.URL)
				}
			},
		},
		{
			name: "encoded ampersand inside url survives",
			raw:  "aptv://add?url=https%3A%2F%2Fa%2Fb%3Fc%3Dd%26e%3Df",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.URL != "https://a/b?c=d&e=f" {
					t.Errorf("url = %q, want full encoded URL", dl.URL)
				}
			},
		},
		{
			name: "unencoded ampersand truncates url at first param",
			raw:  "aptv://add?url=https://a/b%3Fc=d&e=f",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.URL != "https://a/b?c=d" {
					t.Errorf("url = %q, want truncation at bare & (callers must percent-encode)", dl.URL)
				}
			},
		},
		{
			name: "double-encoded url stays single decoded",
			raw:  "aptv://add?url=http%253A%252F%252Fx",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.URL != "http%3A%2F%2Fx" {
					t.Errorf("url = %q, want one decode level only", dl.URL)
				}
			},
		},
		{
			name: "url fragment not part of value",
			raw:  "aptv://play?url=http%3A%2F%2Fx%2Fs.m3u8#frag",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.URL != "http://x/s.m3u8" {
					t.Errorf("url = %q, want fragment dropped", dl.URL)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dl, err := ParseDeepLink(tc.raw)
			if err != nil {
				t.Fatalf("ParseDeepLink(%q) unexpected error: %v", tc.raw, err)
			}
			tc.check(t, dl)
		})
	}
}

func TestRound56ParseDeepLinkSchemeCase(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string // expected action
	}{
		{"uppercase scheme and host", "KANKAN://PLAY?url=http%3A%2F%2Fx", "play"},
		{"mixed case scheme", "ApTv://XtReAm?url=http%3A%2F%2Fs.tv&username=u&password=p", "xtream"},
		{"uppercase aptv play", "APTV://play?url=http%3A%2F%2Fx", "play"},
		{"type value uppercase", "aptv://add?type=PLAY&url=http%3A%2F%2Fx", "play"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dl, err := ParseDeepLink(tc.raw)
			if err != nil {
				t.Fatalf("ParseDeepLink(%q) unexpected error: %v", tc.raw, err)
			}
			if dl.Action != tc.want {
				t.Errorf("action = %q, want %q", dl.Action, tc.want)
			}
		})
	}
}

// TestRound56ParseDeepLinkControlChars verifies the hardening added for the
// deep-link injection gap: percent-decoded C0 control bytes and DEL must never
// reach ConfigDeepLink fields, whether interior or at the edges of a value.
func TestRound56ParseDeepLinkControlChars(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		check func(t *testing.T, dl *ConfigDeepLink)
	}{
		{
			name: "nul cr lf stripped from title and ua",
			raw:  "aptv://play?url=http%3A%2F%2Fx%2Fs.m3u8&name=A%00B%0D%0AC&ua=X%0AY",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Title != "ABC" {
					t.Errorf("title = %q, want ABC with controls stripped", dl.Title)
				}
				if dl.UserAgent != "XY" {
					t.Errorf("ua = %q, want XY", dl.UserAgent)
				}
			},
		},
		{
			name: "multiline headers preserved while nul/c0/del stripped",
			raw:  "aptv://play?url=http%3A%2F%2Fx&headers=X-A%3A%201%0D%0AX-B%3A%00%01%202%0AX-C%3A%203%7F",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				want := "X-A: 1\nX-B: 2\nX-C: 3"
				if dl.Headers != want {
					t.Errorf("headers = %q, want %q", dl.Headers, want)
				}
				if strings.ContainsAny(dl.Headers, "\r\x00\x01\x7f") {
					t.Errorf("headers still contain unsafe control bytes: %q", dl.Headers)
				}
			},
		},
		{
			name: "interior newline stripped from url",
			raw:  "aptv://play?url=http%3A%2F%2Fx%0Ay%2Fs.m3u8",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.URL != "http://xy/s.m3u8" {
					t.Errorf("url = %q, want http://xy/s.m3u8", dl.URL)
				}
			},
		},
		{
			name: "del byte stripped from referer",
			raw:  "aptv://play?url=http%3A%2F%2Fx&referer=http%3A%2F%2Fr%7F%2F",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Referer != "http://r/" {
					t.Errorf("referer = %q, want http://r/", dl.Referer)
				}
			},
		},
		{
			name: "control-only value treated as absent",
			raw:  "aptv://play?url=http%3A%2F%2Fx%2Fs.m3u8&title=%00%0D%0A",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Title != "" {
					t.Errorf("title = %q, want empty for control-only value", dl.Title)
				}
			},
		},
		{
			name: "control-only play url is an error",
			raw:  "aptv://play?url=%00",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				t.Fatal("control-only url must not parse")
			},
		},
		{
			name: "control bytes in type are stripped before matching",
			raw:  "aptv://add?type=pl%00ay&url=http%3A%2F%2Fx",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "play" {
					t.Errorf("action = %q, want play", dl.Action)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dl, err := ParseDeepLink(tc.raw)
			if tc.name == "control-only play url is an error" {
				if err == nil {
					tc.check(t, dl)
				}
				if err == nil || !strings.Contains(err.Error(), "深链缺少播放地址") {
					t.Fatalf("ParseDeepLink(%q) err = %v, want missing play url error", tc.raw, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseDeepLink(%q) unexpected error: %v", tc.raw, err)
			}
			tc.check(t, dl)
		})
	}

	// Raw (unescaped) control characters in the URL string itself are rejected
	// by net/url and surfaced as an invalid deep link.
	if _, err := ParseDeepLink("aptv://play?url=a\nb"); err == nil || !strings.Contains(err.Error(), "无效深链地址") {
		t.Errorf("raw newline in deep link: err = %v, want 无效深链地址 error", err)
	}

	// UTF-8 values must pass through byte-identical.
	dl, err := ParseDeepLink("aptv://add?url=http%3A%2F%2Fx&title=%E7%9B%B4%E6%92%AD")
	if err != nil {
		t.Fatalf("utf-8 title link failed: %v", err)
	}
	if dl.Title != "直播" {
		t.Errorf("utf-8 title = %q, want 直播", dl.Title)
	}
}

func TestRound56ParseDeepLinkErrors(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{"play without url", "aptv://play?title=x", "深链缺少播放地址 url"},
		{"play with empty url value", "aptv://play?url=", "深链缺少播放地址 url"},
		{"play with whitespace-only url", "aptv://play?url=%20%09", "深链缺少播放地址 url"},
		{"add without url", "aptv://add", "深链缺少目标地址 url"},
		{"blank action still requires url (guard is inert)", "aptv://blank", "深链缺少目标地址 url"},
		{"type blank still requires url", "aptv://add?type=blank", "深链缺少目标地址 url"},
		{"bare scheme", "aptv://", "深链缺少目标地址 url"},
		{"empty input", "", "不支持的深链协议"},
		{"whitespace-only input", "   ", "不支持的深链协议"},
		{"http scheme rejected", "http://ex.com", "不支持的深链协议：http"},
		{"uppercase http scheme rejected", "HTTP://ex.com", "不支持的深链协议：http"},
		{"mailto scheme rejected", "mailto:x@y.z", "不支持的深链协议：mailto"},
		{"case-sensitive query keys", "kankan://play?URL=x", "深链缺少播放地址 url"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dl, err := ParseDeepLink(tc.raw)
			if err == nil {
				t.Fatalf("ParseDeepLink(%q) = %+v, want error containing %q", tc.raw, dl, tc.wantErr)
			}
			if dl != nil {
				t.Errorf("ParseDeepLink(%q) returned non-nil result alongside error", tc.raw)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("ParseDeepLink(%q) err = %q, want containing %q", tc.raw, err.Error(), tc.wantErr)
			}
		})
	}
}
