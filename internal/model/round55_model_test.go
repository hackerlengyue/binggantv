package model

import (
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// ConfigType
// ---------------------------------------------------------------------------

func TestConfigTypeDisplayName(t *testing.T) {
	cases := map[ConfigType]string{
		ConfigTypeRemote:    "订阅",
		ConfigTypeLocal:     "本地",
		ConfigTypeBlank:     "空白",
		ConfigTypeLike:      "收藏模板",
		ConfigTypeAll:       "全部",
		ConfigTypeXtream:    "Xtream",
		ConfigTypeStalker:   "Stalker",
		ConfigTypeMerge:     "聚合",
		ConfigType("bogus"): "bogus",
		ConfigType(""):      "",
	}
	for ct, want := range cases {
		if got := ct.DisplayName(); got != want {
			t.Errorf("DisplayName(%q) = %q, want %q", string(ct), got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// Channel basics: Clone, accessors, CatchupRule
// ---------------------------------------------------------------------------

func TestChannelClone(t *testing.T) {
	var nilCh Channel
	cp := nilCh.Clone()
	if cp == nil {
		t.Fatal("Clone(nil) returned nil map")
	}
	if len(cp) != 0 {
		t.Fatalf("Clone(nil) = %v, want empty", cp)
	}

	orig := Channel{KeyName: "CCTV", KeyURL: "http://u/live", KeyGroupTitle: "News"}
	clone := orig.Clone()
	clone[KeyName] = "Changed"
	clone["custom-extra"] = "x"
	if orig[KeyName] != "CCTV" || len(orig) != 3 {
		t.Fatalf("Clone is not independent: orig=%v", orig)
	}
	if !reflect.DeepEqual(orig, Channel{KeyName: "CCTV", KeyURL: "http://u/live", KeyGroupTitle: "News"}) {
		t.Fatalf("original mutated: %v", orig)
	}
	if clone[KeyName] != "Changed" {
		t.Fatalf("clone lost edit: %v", clone)
	}
}

func TestChannelAccessors(t *testing.T) {
	var nilCh Channel
	if nilCh.Name() != DefaultUntitledChannel {
		t.Errorf("nil Name() = %q, want %q", nilCh.Name(), DefaultUntitledChannel)
	}
	if nilCh.Group() != DefaultUncategorizedGroup {
		t.Errorf("nil Group() = %q, want %q", nilCh.Group(), DefaultUncategorizedGroup)
	}
	if nilCh.URL() != "" {
		t.Errorf("nil URL() = %q", nilCh.URL())
	}

	ch := Channel{
		KeyName:       "  CCTV-1  ",
		KeyTvgName:    "fallback",
		KeyURL:        "  http://u/live  ",
		KeyGroupTitle: "  News  ",
		KeyTvgID:      " id1 ",
		KeyTvgLogo:    " logo.png ",
	}
	if got := ch.Name(); got != "CCTV-1" {
		t.Errorf("Name() = %q, want trimmed name", got)
	}
	if got := ch.TvgID(); got != "id1" {
		t.Errorf("TvgID() = %q", got)
	}
	if got := ch.TvgName(); got != "fallback" {
		t.Errorf("TvgName() = %q", got)
	}
	if got := ch.TvgLogo(); got != "logo.png" {
		t.Errorf("TvgLogo() = %q", got)
	}
	delete(ch, KeyName)
	if got := ch.Name(); got != "fallback" {
		t.Errorf("Name() fallback = %q, want tvg-name", got)
	}
	delete(ch, KeyTvgName)
	if got := ch.Name(); got != DefaultUntitledChannel {
		t.Errorf("Name() fallback = %q, want %q", got, DefaultUntitledChannel)
	}
	if got := ch.URL(); got != "http://u/live" {
		t.Errorf("URL() = %q, want trimmed", got)
	}
	if got := ch.Group(); got != "News" {
		t.Errorf("Group() = %q, want trimmed", got)
	}
	delete(ch, KeyGroupTitle)
	if got := ch.Group(); got != DefaultUncategorizedGroup {
		t.Errorf("Group() fallback = %q, want %q", got, DefaultUncategorizedGroup)
	}

	ws := Channel{KeyName: "   "}
	if got := ws.Name(); got != DefaultUntitledChannel {
		t.Errorf("Name() whitespace-only = %q", got)
	}
	wsGroup := Channel{KeyGroupTitle: "  \t "}
	if got := wsGroup.Group(); got != DefaultUncategorizedGroup {
		t.Errorf("Group() whitespace-only = %q", got)
	}
}

func TestCatchupRule(t *testing.T) {
	cases := []struct {
		name         string
		ch           Channel
		defaultMode  string
		defaultTmpl  string
		wantMode     string
		wantTemplate string
	}{
		{
			name:         "explicit values win",
			ch:           Channel{KeyCatchup: "  Default ", KeyCatchupSource: " T1 "},
			defaultMode:  "append",
			defaultTmpl:  "DT",
			wantMode:     "default",
			wantTemplate: "T1",
		},
		{
			name:         "append mode inherits default template",
			ch:           Channel{KeyCatchup: "Append"},
			defaultMode:  "default",
			defaultTmpl:  "DT",
			wantMode:     "append",
			wantTemplate: "DT",
		},
		{
			name:         "vod mode inherits default template",
			ch:           Channel{KeyCatchup: "VOD"},
			wantMode:     "vod",
			defaultTmpl:  "DT",
			wantTemplate: "DT",
		},
		{
			name:         "unknown mode does not inherit default template",
			ch:           Channel{KeyCatchup: "Flussonic"},
			defaultMode:  "default",
			defaultTmpl:  "DT",
			wantMode:     "flussonic",
			wantTemplate: "",
		},
		{
			name:         "empty mode inherits default mode and template",
			ch:           Channel{},
			defaultMode:  " Default ",
			defaultTmpl:  "DT",
			wantMode:     "default",
			wantTemplate: "DT",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mode, tmpl := tc.ch.CatchupRule(tc.defaultMode, tc.defaultTmpl)
			if mode != tc.wantMode {
				t.Errorf("mode = %q, want %q", mode, tc.wantMode)
			}
			if tmpl != tc.wantTemplate {
				t.Errorf("template = %q, want %q", tmpl, tc.wantTemplate)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// normalizePortalKey (unexported helper, exercised via package-internal test)
// ---------------------------------------------------------------------------

func TestNormalizePortalKey(t *testing.T) {
	cases := map[string]string{
		"":                        "",
		"   ":                     "",
		"HTTP://Portal.EXAMPLE/x": "http://portal.example/x",
		"http://P.com:8080/A?Q=V": "http://p.com:8080/A?Q=V",
		"portal.example/x":        "portal.example/x", // no scheme/host -> passthrough
		"http://portal.example":   "http://portal.example",
	}
	for raw, want := range cases {
		if got := normalizePortalKey(raw); got != want {
			t.Errorf("normalizePortalKey(%q) = %q, want %q", raw, got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// FusionIdentity
// ---------------------------------------------------------------------------

func TestFusionIdentity(t *testing.T) {
	cases := []struct {
		name string
		ch   Channel
		want string
	}{
		{"empty", Channel{}, ""},
		{"audio only", Channel{KeyFusionAudio: "a"}, ""},
		{"video only", Channel{KeyFusionVideo: "v"}, ""},
		{"is-fusion without audio", Channel{KeyIsFusion: "1", KeyFusionVideo: "v"}, ""},
		{"video+audio", Channel{KeyFusionVideo: " v ", KeyFusionAudio: " a "}, "fusion:v\x00a"},
		{"is-fusion with audio falls back to URL", Channel{
			KeyIsFusion: "1", KeyFusionAudio: "a", KeyURL: " http://u/v ",
		}, "fusion:http://u/v\x00a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.ch.FusionIdentity(); got != tc.want {
				t.Errorf("FusionIdentity() = %q, want %q", got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// splitHeaderIdentityKV
// ---------------------------------------------------------------------------

func TestSplitHeaderIdentityKV(t *testing.T) {
	cases := []struct {
		seg       string
		wantK     string
		wantV     string
		wantDelim byte
		wantOK    bool
	}{
		{"Name=Value", "Name", "Value", '=', true},
		{"Name: Value", "Name", "Value", ':', true},
		{"a=b=c", "a", "b=c", '=', true},
		{"nodelim", "", "", 0, false},
		{" leading : v", "leading", "v", ':', true},
		{"Bad Key: v", "", "", 0, false},
		{":v", "", "", 0, false},
		{"k=", "k", "", '=', true},
		{"k:", "k", "", ':', true},
		{"k=a:b", "k", "a:b", '=', true},
		{"k:a=b", "k", "a=b", ':', true},
		{"\tk\t=\tv\t", "k", "v", '=', true},
	}
	for _, tc := range cases {
		k, v, delim, ok := splitHeaderIdentityKV(tc.seg)
		if k != tc.wantK || v != tc.wantV || delim != tc.wantDelim || ok != tc.wantOK {
			t.Errorf("splitHeaderIdentityKV(%q) = (%q,%q,%d,%v), want (%q,%q,%d,%v)",
				tc.seg, k, v, delim, ok, tc.wantK, tc.wantV, tc.wantDelim, tc.wantOK)
		}
	}
}

// ---------------------------------------------------------------------------
// RequestHeaderIdentity
// ---------------------------------------------------------------------------

func TestRequestHeaderIdentity(t *testing.T) {
	cases := []struct {
		name string
		ch   Channel
		want string
	}{
		{"nil channel", nil, ""},
		{"empty channel", Channel{}, ""},
		{"whitespace-only header", Channel{KeyHTTPHeader: "   "}, ""},
		{"empty value header dropped entirely", Channel{KeyHTTPHeader: "X-Empty="}, ""},
		{
			"colon line",
			Channel{KeyHTTPHeader: "User-Agent: A/1"},
			"hdr:user-agent: A/1",
		},
		{
			"equals notation",
			Channel{KeyHTTPHeader: "X-Auth=abc"},
			"hdr:x-auth: abc",
		},
		{
			"semicolon continuation joins previous header",
			Channel{KeyHTTPHeader: "X-Auth=abc; def"},
			"hdr:x-auth: abc; def",
		},
		{
			"cookie keeps pairs with '=' in value",
			Channel{KeyHTTPHeader: "Cookie=session=one; theme=dark"},
			"hdr:cookie: session=one; theme=dark",
		},
		{
			"colon cookie identical to equals cookie",
			Channel{KeyHTTPHeader: "Cookie: session=one; theme=dark"},
			"hdr:cookie: session=one; theme=dark",
		},
		{
			"content-type parameters preserved",
			Channel{KeyHTTPHeader: `Content-Type: application/ld+json; profile="x"`},
			`hdr:content-type: application/ld+json; profile="x"`,
		},
		{
			"value containing colon after KV split",
			Channel{KeyHTTPHeader: "X-Date=Expires: never"},
			"hdr:x-date: Expires: never",
		},
		{
			"standalone date-like line contributes nothing",
			Channel{KeyHTTPHeader: "Mon, 01 Jan 2024 00:00:00 GMT"},
			"",
		},
		{
			"newline and semicolon forms agree",
			Channel{KeyHTTPHeader: "X-A=1\nX-B=2"},
			"hdr:x-a: 1\nx-b: 2",
		},
		{
			"case-variant duplicate keys last wins",
			Channel{KeyHTTPHeader: "X-A=1\nx-a=2"},
			"hdr:x-a: 2",
		},
		{
			"accept consumes rest of line",
			Channel{KeyHTTPHeader: "Accept=text/html; q=1"},
			"hdr:accept: text/html; q=1",
		},
		{
			"CRLF and CR normalized to LF",
			Channel{KeyHTTPHeader: "X-A=1\r\nX-B=2\rX-C=3"},
			"hdr:x-a: 1\nx-b: 2\nx-c: 3",
		},
		{
			"user-agent field",
			Channel{KeyHTTPUserAgent: "FieldUA"},
			"hdr:user-agent: FieldUA",
		},
		{
			"user-agent field overrides in-header user-agent",
			Channel{KeyHTTPHeader: "User-Agent: HdrUA", KeyHTTPUserAgent: "FieldUA"},
			"hdr:user-agent: FieldUA",
		},
		{
			"referrer field maps to referer",
			Channel{KeyHTTPReferrer: "https://r.example/"},
			"hdr:referer: https://r.example/",
		},
		{
			"referrer field overrides in-header referer",
			Channel{KeyHTTPHeader: "Referer: https://hdr.example/", KeyHTTPReferrer: "https://field.example/"},
			"hdr:referer: https://field.example/",
		},
		{
			"user-agent plus referrer sorted by key",
			Channel{KeyHTTPUserAgent: "U", KeyHTTPReferrer: "https://r.example/"},
			"hdr:referer: https://r.example/\nuser-agent: U",
		},
		{
			"whitespace around keys and values trimmed",
			Channel{KeyHTTPHeader: "  X-A =  abc  "},
			"hdr:x-a: abc",
		},
		{
			"header only within other noise keys",
			Channel{KeyName: "n", KeyURL: "http://u", KeyHTTPReferrer: "https://r/"},
			"hdr:referer: https://r/",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.ch.RequestHeaderIdentity()
			if got != tc.want {
				t.Errorf("RequestHeaderIdentity() = %q, want %q", got, tc.want)
			}
			if again := tc.ch.RequestHeaderIdentity(); again != got {
				t.Errorf("RequestHeaderIdentity() not deterministic: %q vs %q", again, got)
			}
		})
	}

	// Every header in the semicolon-value list must consume the whole rest
	// of its line when written with '=' notation (mirrors source.ParseCustomHeaders).
	for name := range headerIdentitySemicolonValues {
		raw := name + "=v1; k2=v2"
		got := Channel{KeyHTTPHeader: raw}.RequestHeaderIdentity()
		want := "hdr:" + name + ": v1; k2=v2"
		if got != want {
			t.Errorf("semicolon-value header %q: got %q, want %q", name, got, want)
		}
	}

	// Semantically identical spellings must fingerprint identically.
	same := []Channel{
		{KeyHTTPHeader: "Cookie: session=one; theme=dark"},
		{KeyHTTPHeader: "Cookie=session=one; theme=dark"},
		{KeyHTTPHeader: "Cookie=session=one;theme=dark"},
	}
	for i := 1; i < len(same); i++ {
		if same[0].RequestHeaderIdentity() != same[i].RequestHeaderIdentity() {
			t.Errorf("equivalent cookie spellings differ: %q vs %q",
				same[0].RequestHeaderIdentity(), same[i].RequestHeaderIdentity())
		}
	}

	// Different header sets must never share a fingerprint.
	a := Channel{KeyHTTPHeader: "Cookie=session=one"}.RequestHeaderIdentity()
	b := Channel{KeyHTTPHeader: "Cookie=session=two"}.RequestHeaderIdentity()
	if a == b || a == "" || b == "" {
		t.Errorf("distinct cookies produced colliding identities: %q vs %q", a, b)
	}
}

// ---------------------------------------------------------------------------
// Key / EnsureKey / RecomputeKey
// ---------------------------------------------------------------------------

func TestChannelKeyPlain(t *testing.T) {
	// Stored key is authoritative for plain (non-fusion, non-header) channels.
	ch := Channel{KeyName: "N", KeyURL: "http://u/live", KeyChannelKey: "RAWKEY"}
	if got := ch.Key(); got != "RAWKEY" {
		t.Errorf("plain Key() = %q, want stored RAWKEY", got)
	}

	// Without a stored key the hash is deterministic and name-case-insensitive.
	base := Channel{KeyName: "CCTV", KeyURL: "http://u/live"}
	lower := Channel{KeyName: "cctv", KeyURL: "http://u/live"}
	if base.Key() != lower.Key() {
		t.Errorf("name case changed the key: %q vs %q", base.Key(), lower.Key())
	}
	if base.Key() != base.Key() {
		t.Error("Key() not deterministic")
	}
	otherURL := Channel{KeyName: "CCTV", KeyURL: "http://other/live"}
	if base.Key() == otherURL.Key() {
		t.Error("different URLs produced the same key")
	}

	// Whitespace-only stored key is treated as missing.
	ws := Channel{KeyName: "CCTV", KeyURL: "http://u/live", KeyChannelKey: "   "}
	if ws.Key() != base.Key() {
		t.Errorf("whitespace stored key not ignored: %q vs %q", ws.Key(), base.Key())
	}

	// nil channel must not panic and stays deterministic.
	var nilCh Channel
	if k1, k2 := nilCh.Key(), nilCh.Key(); k1 != k2 {
		t.Error("nil channel Key() not deterministic")
	}
}

func TestChannelKeyFusionIgnoresStoredKey(t *testing.T) {
	fusion := Channel{
		KeyName: "N", KeyFusionVideo: "http://v", KeyFusionAudio: "http://a",
		KeyChannelKey: "RAWKEY",
	}
	fresh := Channel{KeyName: "N", KeyFusionVideo: "http://v", KeyFusionAudio: "http://a"}
	if got := fusion.Key(); got != fresh.Key() {
		t.Errorf("fusion Key() = %q, want %q (stored key must be ignored)", got, fresh.Key())
	}
	if fusion.Key() == "RAWKEY" {
		t.Error("fusion Key() returned stored key")
	}
	otherAudio := Channel{KeyName: "N", KeyFusionVideo: "http://v", KeyFusionAudio: "http://b"}
	if fusion.Key() == otherAudio.Key() {
		t.Error("different fusion audio produced the same key")
	}
}

func TestChannelKeyHeaderScoped(t *testing.T) {
	h1 := Channel{KeyName: "N", KeyURL: "http://u/live", KeyHTTPUserAgent: "UA/1", KeyChannelKey: "RAWKEY"}
	h2 := Channel{KeyName: "N", KeyURL: "http://u/live", KeyHTTPUserAgent: "UA/2"}
	h3 := Channel{KeyName: "N", KeyURL: "http://u/live", KeyHTTPUserAgent: "UA/1"}
	if h1.Key() == h2.Key() {
		t.Error("same URL with different UA produced the same key")
	}
	if h1.Key() != h3.Key() {
		t.Errorf("same URL and UA produced different keys: %q vs %q", h1.Key(), h3.Key())
	}
	if h1.Key() == "RAWKEY" {
		t.Error("header-scoped Key() returned stored key")
	}
	// Headers also scope stalker identities.
	s1 := Channel{KeyName: "N", KeyStalkerCmd: "cmd", KeyStalkerMAC: "aa:bb", KeyHTTPUserAgent: "UA/1"}
	s2 := Channel{KeyName: "N", KeyStalkerCmd: "cmd", KeyStalkerMAC: "aa:bb", KeyHTTPUserAgent: "UA/2"}
	if s1.Key() == s2.Key() {
		t.Error("stalker channels with different UA produced the same key")
	}
	// A header-only channel (no URL) still gets a distinct, deterministic key.
	n1 := Channel{KeyName: "N", KeyHTTPReferrer: "https://r/"}
	if n1.Key() == "" || n1.Key() != (Channel{KeyName: "N", KeyHTTPReferrer: "https://r/"}).Key() {
		t.Errorf("header-only channel key unstable: %q", n1.Key())
	}
}

func TestChannelKeyStalkerScopes(t *testing.T) {
	macUpper := Channel{KeyName: "N", KeyStalkerCmd: "cmd",
		KeyStalkerPortal: "HTTP://Portal.EXAMPLE/x", KeyStalkerMAC: "AA:BB"}
	macLower := Channel{KeyName: "N", KeyStalkerCmd: "cmd",
		KeyStalkerPortal: "http://portal.example/x", KeyStalkerMAC: "aa:bb"}
	if macUpper.Key() != macLower.Key() {
		t.Errorf("portal/MAC case changed key: %q vs %q", macUpper.Key(), macLower.Key())
	}
	otherMAC := Channel{KeyName: "N", KeyStalkerCmd: "cmd",
		KeyStalkerPortal: "http://portal.example/x", KeyStalkerMAC: "cc:dd"}
	if macLower.Key() == otherMAC.Key() {
		t.Error("different MAC produced the same key")
	}

	portalOnly := Channel{KeyName: "N", KeyStalkerCmd: "cmd", KeyStalkerPortal: "http://p/x"}
	portalCase := Channel{KeyName: "N", KeyStalkerCmd: "cmd", KeyStalkerPortal: "HTTP://P.X"}
	if portalOnly.Key() == portalCase.Key() {
		t.Error("different portals produced the same key")
	}
	noScope := Channel{KeyName: "N", KeyStalkerCmd: "cmd"}
	if noScope.Key() == "" || noScope.Key() != (Channel{KeyName: "N", KeyStalkerCmd: "cmd"}).Key() {
		t.Error("cmd-only key unstable")
	}
	// With a URL but no portal/MAC, the URL identity wins over the raw cmd.
	withURL := Channel{KeyName: "N", KeyURL: "http://u/live", KeyStalkerCmd: "cmd"}
	if withURL.Key() == noScope.Key() {
		t.Error("URL-ful stalker channel collided with cmd-only channel")
	}
}

func TestChannelKeyStreamID(t *testing.T) {
	s1 := Channel{KeyName: "N", KeyStreamID: "5"}
	s2 := Channel{KeyName: "N", KeyStreamID: "6"}
	if s1.Key() == "" || s1.Key() == s2.Key() {
		t.Errorf("stream-id keys collide: %q vs %q", s1.Key(), s2.Key())
	}
}

func TestEnsureKey(t *testing.T) {
	// Missing key is populated.
	ch := Channel{KeyName: "N", KeyURL: "http://u"}
	ch.EnsureKey()
	if ch[KeyChannelKey] != ch.Key() || ch[KeyChannelKey] == "" {
		t.Errorf("EnsureKey did not populate key: %q", ch[KeyChannelKey])
	}
	// Plain channel keeps its stored key.
	stored := ch[KeyChannelKey]
	ch.EnsureKey()
	if ch[KeyChannelKey] != stored {
		t.Errorf("EnsureKey rewrote plain key: %q -> %q", stored, ch[KeyChannelKey])
	}
	// Fusion and header channels always refresh.
	fusion := Channel{KeyName: "N", KeyFusionVideo: "v", KeyFusionAudio: "a", KeyChannelKey: "OLD"}
	fusion.EnsureKey()
	if fusion[KeyChannelKey] == "OLD" || fusion[KeyChannelKey] != fusion.Key() {
		t.Errorf("EnsureKey did not refresh fusion key: %q", fusion[KeyChannelKey])
	}
	hdr := Channel{KeyName: "N", KeyURL: "http://u", KeyHTTPUserAgent: "UA", KeyChannelKey: "OLD"}
	hdr.EnsureKey()
	if hdr[KeyChannelKey] == "OLD" || hdr[KeyChannelKey] != hdr.Key() {
		t.Errorf("EnsureKey did not refresh header key: %q", hdr[KeyChannelKey])
	}
}

func TestRecomputeKey(t *testing.T) {
	ch := Channel{KeyName: "N", KeyURL: "http://u", KeyChannelKey: "STALE"}
	got := ch.RecomputeKey()
	if got == "STALE" {
		t.Fatal("RecomputeKey returned the stored key")
	}
	if ch[KeyChannelKey] != got {
		t.Errorf("RecomputeKey did not store the new key: %q", ch[KeyChannelKey])
	}
	if again := ch.RecomputeKey(); again != got {
		t.Errorf("RecomputeKey not deterministic: %q vs %q", again, got)
	}
}

// ---------------------------------------------------------------------------
// LegacyStalkerHistoryKeys
// ---------------------------------------------------------------------------

func TestLegacyStalkerHistoryKeys(t *testing.T) {
	if (Channel{KeyName: "N", KeyURL: "http://u"}).LegacyStalkerHistoryKeys() != nil {
		t.Error("non-stalker channel returned legacy keys")
	}
	if (Channel{KeyName: "N", KeyStalkerCmd: "cmd"}).LegacyStalkerHistoryKeys() != nil {
		t.Error("cmd-only channel returned legacy keys")
	}

	ch := Channel{KeyName: "N", KeyStalkerCmd: "cmd",
		KeyStalkerPortal: "http://p.example/x", KeyStalkerMAC: "AA:BB", KeyChannelKey: "ignored"}
	keys := ch.LegacyStalkerHistoryKeys()
	if len(keys) != 2 {
		t.Fatalf("portal+mac channel returned %d keys, want 2", len(keys))
	}
	portalOnly := ch.Clone()
	delete(portalOnly, KeyStalkerMAC)
	unscoped := ch.Clone()
	delete(unscoped, KeyStalkerMAC)
	delete(unscoped, KeyStalkerPortal)
	if keys[0] != portalOnly.RecomputeKey() {
		t.Errorf("legacy key[0] = %q, want portal-only key %q", keys[0], portalOnly.RecomputeKey())
	}
	if keys[1] != unscoped.RecomputeKey() {
		t.Errorf("legacy key[1] = %q, want unscoped key %q", keys[1], unscoped.RecomputeKey())
	}

	portalOnlyCh := Channel{KeyName: "N", KeyStalkerCmd: "cmd", KeyStalkerPortal: "http://p.example/x"}
	pKeys := portalOnlyCh.LegacyStalkerHistoryKeys()
	if len(pKeys) != 1 {
		t.Fatalf("portal-only channel returned %d keys, want 1", len(pKeys))
	}
	if pKeys[0] != unscoped.RecomputeKey() {
		t.Errorf("portal-only legacy key = %q, want unscoped key", pKeys[0])
	}

	macOnlyCh := Channel{KeyName: "N", KeyStalkerCmd: "cmd", KeyStalkerMAC: "AA:BB"}
	mKeys := macOnlyCh.LegacyStalkerHistoryKeys()
	if len(mKeys) != 1 {
		t.Fatalf("mac-only channel returned %d keys, want 1", len(mKeys))
	}
	cmdOnly := macOnlyCh.Clone()
	delete(cmdOnly, KeyStalkerMAC)
	delete(cmdOnly, KeyStalkerPortal)
	if mKeys[0] != cmdOnly.RecomputeKey() {
		t.Errorf("mac-only legacy key = %q, want cmd-only key", mKeys[0])
	}
}

// ---------------------------------------------------------------------------
// EntryID / EntryIdentitySeed / EnsureEntryID
// ---------------------------------------------------------------------------

func TestEntryIdentitySeedPrecedence(t *testing.T) {
	sid := Channel{KeyName: "N", KeyStreamID: "5", KeyStalkerCmd: "cmd", KeyURL: "http://u"}
	if got := sid.EntryIdentitySeed(); got != "sid:5" {
		t.Errorf("EntryIdentitySeed() = %q, want sid:5", got)
	}
	cmd := Channel{KeyName: "N", KeyStalkerCmd: "cmd"}
	if got := cmd.EntryIdentitySeed(); !strings.HasPrefix(got, "cmd:") || len(got) != len("cmd:")+16 {
		t.Errorf("EntryIdentitySeed() = %q, want cmd:+16hex", got)
	}
	if cmd.EntryID() != cmd.EntryIdentitySeed() {
		t.Errorf("EntryID() = %q, want seed %q", cmd.EntryID(), cmd.EntryIdentitySeed())
	}
	// Explicit entry-id wins.
	explicit := Channel{KeyName: "N", KeyURL: "http://u", KeyEntryID: "e-xyz"}
	if got := explicit.EntryID(); got != "e-xyz" {
		t.Errorf("EntryID() = %q, want explicit e-xyz", got)
	}
}

func TestEntryIdentitySeedFallbackFields(t *testing.T) {
	base := Channel{KeyName: "CCTV", KeyURL: "http://u", KeyGroupTitle: "News"}
	same := Channel{KeyName: "cctv", KeyURL: "http://u", KeyGroupTitle: "news"}
	if base.EntryIdentitySeed() != same.EntryIdentitySeed() {
		t.Errorf("name/group case changed seed: %q vs %q", base.EntryIdentitySeed(), same.EntryIdentitySeed())
	}
	otherGroup := Channel{KeyName: "CCTV", KeyURL: "http://u", KeyGroupTitle: "Sport"}
	if base.EntryIdentitySeed() == otherGroup.EntryIdentitySeed() {
		t.Error("different group produced the same seed")
	}
	otherTvg := Channel{KeyName: "CCTV", KeyURL: "http://u", KeyGroupTitle: "News", KeyTvgID: "x"}
	if base.EntryIdentitySeed() == otherTvg.EntryIdentitySeed() {
		t.Error("different tvg-id produced the same seed")
	}
	fusion := Channel{KeyName: "N", KeyFusionVideo: "v", KeyFusionAudio: "a"}
	otherFusion := Channel{KeyName: "N", KeyFusionVideo: "v", KeyFusionAudio: "b"}
	if fusion.EntryIdentitySeed() == otherFusion.EntryIdentitySeed() {
		t.Error("different fusion audio produced the same seed")
	}
}

func TestEnsureEntryID(t *testing.T) {
	ch := Channel{KeyName: "N", KeyURL: "http://u", KeyEntryID: "keep"}
	ch.EnsureEntryID("fallback")
	if ch[KeyEntryID] != "keep" {
		t.Errorf("EnsureEntryID overwrote existing id: %q", ch[KeyEntryID])
	}
	ch2 := Channel{KeyName: "N", KeyURL: "http://u"}
	ch2.EnsureEntryID("fb")
	if ch2[KeyEntryID] != "fb" {
		t.Errorf("EnsureEntryID ignored fallback: %q", ch2[KeyEntryID])
	}
	ch3 := Channel{KeyName: "N", KeyURL: "http://u"}
	ch3.EnsureEntryID("")
	if ch3[KeyEntryID] != ch3.EntryIdentitySeed() {
		t.Errorf("EnsureEntryID(\"\") = %q, want seed %q", ch3[KeyEntryID], ch3.EntryIdentitySeed())
	}
}

func TestNewFreshEntryID(t *testing.T) {
	seen := make(map[string]bool, 100)
	for i := 0; i < 100; i++ {
		id := newFreshEntryID()
		if !strings.HasPrefix(id, "e-") || len(id) != 18 {
			t.Fatalf("newFreshEntryID() = %q, want e- + 16 hex chars", id)
		}
		if seen[id] {
			t.Fatalf("newFreshEntryID() repeated %q (crypto/rand failure?)", id)
		}
		seen[id] = true
	}
}

// ---------------------------------------------------------------------------
// ReconcileRefreshedEntryIDs
// ---------------------------------------------------------------------------

func TestReconcileEntryIDsReusesUniqueMatch(t *testing.T) {
	prev := []Channel{{KeyName: "N", KeyURL: "http://u", KeyEntryID: "e-1"}}
	next := []Channel{{KeyName: "N", KeyURL: "http://u", KeyEntryID: "e-will-be-wiped"}}
	ReconcileRefreshedEntryIDs(prev, next)
	if next[0][KeyEntryID] != "e-1" {
		t.Errorf("unique match entry-id = %q, want reused e-1", next[0][KeyEntryID])
	}
	// prev entry-ids are never mutated.
	if prev[0][KeyEntryID] != "e-1" {
		t.Errorf("prev was mutated: %q", prev[0][KeyEntryID])
	}
}

func TestReconcileEntryIDsPrevWithoutExplicitID(t *testing.T) {
	prev := []Channel{{KeyName: "N", KeyURL: "http://u"}}
	next := []Channel{{KeyName: "N", KeyURL: "http://u"}}
	ReconcileRefreshedEntryIDs(prev, next)
	if next[0][KeyEntryID] != prev[0].EntryID() {
		t.Errorf("entry-id = %q, want prev EntryID() %q", next[0][KeyEntryID], prev[0].EntryID())
	}
}

func TestReconcileEntryIDsAmbiguousPrevGetsFresh(t *testing.T) {
	prev := []Channel{
		{KeyName: "N", KeyURL: "http://u", KeyEntryID: "e-1"},
		{KeyName: "N", KeyURL: "http://u", KeyEntryID: "e-2"},
	}
	next := []Channel{{KeyName: "N", KeyURL: "http://u"}}
	ReconcileRefreshedEntryIDs(prev, next)
	got := next[0][KeyEntryID]
	if got == "e-1" || got == "e-2" {
		t.Errorf("ambiguous seed reused prev id %q", got)
	}
	if !strings.HasPrefix(got, "e-") {
		t.Errorf("fresh id = %q, want e- prefix", got)
	}
}

func TestReconcileEntryIDsAmbiguousNextGetsFresh(t *testing.T) {
	prev := []Channel{{KeyName: "N", KeyURL: "http://u", KeyEntryID: "e-1"}}
	next := []Channel{
		{KeyName: "N", KeyURL: "http://u"},
		{KeyName: "N", KeyURL: "http://u"},
	}
	ReconcileRefreshedEntryIDs(prev, next)
	a, b := next[0][KeyEntryID], next[1][KeyEntryID]
	if a == "e-1" || b == "e-1" {
		t.Errorf("ambiguous next reused prev id: %q / %q", a, b)
	}
	if a == b {
		t.Errorf("ambiguous next duplicated fresh id: %q", a)
	}
	if !strings.HasPrefix(a, "e-") || !strings.HasPrefix(b, "e-") {
		t.Errorf("fresh ids missing e- prefix: %q / %q", a, b)
	}
}

func TestReconcileEntryIDsNewChannelFreshAndUnique(t *testing.T) {
	prev := []Channel{
		{KeyName: "Old", KeyURL: "http://old", KeyEntryID: "e-1"},
		{KeyName: "Old2", KeyURL: "http://old2", KeyEntryID: "e-2"},
	}
	next := []Channel{
		{KeyName: "A", KeyURL: "http://a"},
		{KeyName: "B", KeyURL: "http://b"},
	}
	ReconcileRefreshedEntryIDs(prev, next)
	seen := map[string]bool{"e-1": true, "e-2": true}
	for i, ch := range next {
		id := ch[KeyEntryID]
		if seen[id] {
			t.Errorf("next[%d] reused existing id %q", i, id)
		}
		if !strings.HasPrefix(id, "e-") {
			t.Errorf("next[%d] id %q lacks e- prefix", i, id)
		}
		seen[id] = true
	}
}

func TestReconcileEntryIDsEmptyNextNoop(t *testing.T) {
	prev := []Channel{{KeyName: "N", KeyURL: "http://u", KeyEntryID: "e-1"}}
	next := []Channel{}
	ReconcileRefreshedEntryIDs(prev, next)
	if len(next) != 0 {
		t.Fatalf("next mutated: %v", next)
	}
	if prev[0][KeyEntryID] != "e-1" {
		t.Errorf("prev mutated: %q", prev[0][KeyEntryID])
	}
}

func TestReconcileEntryIDsAllUniqueAcrossMixed(t *testing.T) {
	prev := []Channel{
		{KeyName: "A", KeyURL: "http://a", KeyEntryID: "e-a"},
		{KeyName: "B", KeyURL: "http://b"},
		{KeyName: "C", KeyURL: "http://c", KeyEntryID: "e-c"},
	}
	next := []Channel{
		{KeyName: "A", KeyURL: "http://a"},
		{KeyName: "B", KeyURL: "http://b"},
		{KeyName: "D", KeyURL: "http://d"},
	}
	ReconcileRefreshedEntryIDs(prev, next)
	seen := make(map[string]bool)
	for i, ch := range next {
		id := ch[KeyEntryID]
		if id == "" {
			t.Fatalf("next[%d] left without entry-id", i)
		}
		if seen[id] {
			t.Fatalf("next[%d] duplicated id %q", i, id)
		}
		seen[id] = true
	}
}

// ---------------------------------------------------------------------------
// IsIPv6
// ---------------------------------------------------------------------------

func TestIsIPv6(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"http://[2001:db8::1]:8080/x", true},
		{"http://[::1]/x", true},
		{"http://[fe80::1%25en0]/x", true},
		{"http://example.com/x", false},
		{"http://1.2.3.4/x", false},
		{"http://[::ffff:1.2.3.4]/x", false},
		{"http://[::1", false},
		{"", false},
	}
	for _, tc := range cases {
		ch := Channel{KeyURL: tc.url}
		if got := ch.IsIPv6(); got != tc.want {
			t.Errorf("IsIPv6(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// SubChannels
// ---------------------------------------------------------------------------

func TestSubChannelsRoundTrip(t *testing.T) {
	ch := Channel{}
	subs := []Channel{{KeyName: "A", KeyURL: "http://a"}, {KeyName: "B", KeyURL: "http://b"}}
	ch.SetSubChannels(subs)
	if got := ch.SubChannels(); len(got) != 2 || got[0][KeyName] != "A" || got[1][KeyName] != "B" {
		t.Fatalf("SubChannels() = %v, want roundtrip", got)
	}
	if got := ch.SubChannelCount(); got != 2 {
		t.Errorf("SubChannelCount() = %d, want 2", got)
	}

	ch.SetSubChannels(nil)
	if _, ok := ch[KeySubChannels]; ok {
		t.Error("SetSubChannels(nil) left sub-channels key")
	}
	if _, ok := ch[KeySubChannelsCount]; ok {
		t.Error("SetSubChannels(nil) left sub-channels-count key")
	}
	if got := ch.SubChannels(); got != nil {
		t.Errorf("SubChannels() after clear = %v, want nil", got)
	}
}

func TestSubChannelsInvalidJSON(t *testing.T) {
	ch := Channel{KeySubChannels: "{not json"}
	if got := ch.SubChannels(); got != nil {
		t.Errorf("SubChannels() on invalid JSON = %v, want nil", got)
	}
	if got := ch.SubChannelCount(); got != 0 {
		t.Errorf("SubChannelCount() on invalid JSON = %d, want 0", got)
	}
}

func TestSubChannelCountFallbacksAndCache(t *testing.T) {
	// Invalid count falls back to decoding the list.
	ch := Channel{KeySubChannelsCount: "abc", KeySubChannels: `[{"name":"A"}]`}
	if got := ch.SubChannelCount(); got != 1 {
		t.Errorf("SubChannelCount() invalid cache = %d, want 1", got)
	}
	// Negative count falls back too.
	ch = Channel{KeySubChannelsCount: "-1", KeySubChannels: `[{"name":"A"}]`}
	if got := ch.SubChannelCount(); got != 1 {
		t.Errorf("SubChannelCount() negative cache = %d, want 1", got)
	}
	// Valid cached count is trusted even without a decodable list.
	ch = Channel{KeySubChannelsCount: "3"}
	if got := ch.SubChannelCount(); got != 3 {
		t.Errorf("SubChannelCount() trusted cache = %d, want 3", got)
	}
}

// ---------------------------------------------------------------------------
// Config helpers: DisplayTitle, meta flags, PreserveUserMetaData
// ---------------------------------------------------------------------------

func TestConfigDisplayTitle(t *testing.T) {
	var nilCfg *Config
	if got := nilCfg.DisplayTitle(); got != DefaultUntitledChannel {
		t.Errorf("nil DisplayTitle() = %q", got)
	}
	if got := (&Config{}).DisplayTitle(); got != DefaultUntitledChannel {
		t.Errorf("empty DisplayTitle() = %q", got)
	}
	if got := (&Config{Title: "  My TV  "}).DisplayTitle(); got != "My TV" {
		t.Errorf("DisplayTitle() = %q, want trimmed", got)
	}
}

func TestConfigMetaFlags(t *testing.T) {
	var nilCfg *Config
	if nilCfg.HideBuiltinLogo() || nilCfg.HideGroup() || nilCfg.DirectProxy() {
		t.Error("nil config flags not false")
	}
	if !nilCfg.FetchWithHeaders() {
		t.Error("nil config FetchWithHeaders() should default true")
	}
	nilCfg.SetHideBuiltinLogo(true)   // must not panic
	nilCfg.SetFetchWithHeaders(false) // must not panic

	cfg := &Config{}
	if cfg.HideBuiltinLogo() || cfg.HideGroup() || cfg.DirectProxy() {
		t.Error("zero-value flags not false")
	}
	if !cfg.FetchWithHeaders() {
		t.Error("FetchWithHeaders() should default true")
	}

	cfg.SetHideBuiltinLogo(true)
	cfg.SetHideGroup(true)
	cfg.SetDirectProxy(true)
	if !cfg.HideBuiltinLogo() || !cfg.HideGroup() || !cfg.DirectProxy() {
		t.Error("set flags not true")
	}
	if _, ok := cfg.MetaData["hide_builtin_logo"]; !ok || cfg.MetaData["hide_builtin_logo"] != "1" {
		t.Errorf("MetaData = %v", cfg.MetaData)
	}

	cfg.SetHideBuiltinLogo(false)
	if cfg.HideBuiltinLogo() {
		t.Error("cleared flag still true")
	}
	if _, ok := cfg.MetaData["hide_builtin_logo"]; ok {
		t.Error("cleared flag left metadata key")
	}

	cfg.SetFetchWithHeaders(false)
	if cfg.FetchWithHeaders() {
		t.Error("FetchWithHeaders(false) still true")
	}
	if cfg.MetaData["fetch_with_headers"] != "0" {
		t.Errorf("fetch_with_headers = %q, want \"0\"", cfg.MetaData["fetch_with_headers"])
	}
	cfg.SetFetchWithHeaders(true)
	if !cfg.FetchWithHeaders() {
		t.Error("FetchWithHeaders(true) not true")
	}
	if _, ok := cfg.MetaData["fetch_with_headers"]; ok {
		t.Error("FetchWithHeaders(true) left metadata key")
	}
}

func TestPreserveUserMetaData(t *testing.T) {
	if out := PreserveUserMetaData(nil, nil); out != nil {
		t.Errorf("PreserveUserMetaData(nil,nil) = %v, want nil", out)
	}

	provider := map[string]string{"provider_key": "p", "fetch_with_headers": "1"}
	out := PreserveUserMetaData(provider, nil)
	if out["provider_key"] != "p" || out["fetch_with_headers"] != "1" || len(out) != 2 {
		t.Errorf("provider-only merge = %v", out)
	}
	out["provider_key"] = "mutated"
	if provider["provider_key"] != "p" {
		t.Error("result map aliases provider map")
	}

	// User-owned keys override provider values; other existing keys are dropped.
	existing := map[string]string{
		"fetch_with_headers": "0",
		"hide_group":         "1",
		"unrelated":          "dropped",
	}
	out = PreserveUserMetaData(provider, existing)
	if out["fetch_with_headers"] != "0" {
		t.Errorf("user flag lost: %v", out)
	}
	if out["hide_group"] != "1" {
		t.Errorf("user flag lost: %v", out)
	}
	if out["provider_key"] != "p" {
		t.Errorf("provider key lost: %v", out)
	}
	if _, ok := out["unrelated"]; ok {
		t.Errorf("non-user existing key kept: %v", out)
	}

	// Existing-only: only user keys survive.
	out = PreserveUserMetaData(nil, existing)
	if len(out) != 2 || out["fetch_with_headers"] != "0" || out["hide_group"] != "1" {
		t.Errorf("existing-only merge = %v", out)
	}

	// Empty user values are skipped.
	out = PreserveUserMetaData(nil, map[string]string{"hide_group": ""})
	if len(out) != 0 {
		t.Errorf("empty user value kept: %v", out)
	}
}

// ---------------------------------------------------------------------------
// NormalizeDefaults
// ---------------------------------------------------------------------------

func mapPtr(m Channel) uintptr { return reflect.ValueOf(m).Pointer() }

func TestNormalizeDefaultsBaseline(t *testing.T) {
	cfg := &Config{}
	cfg.NormalizeDefaults()
	if cfg.RefreshInterval != DefaultRefreshIntervalMinutes {
		t.Errorf("RefreshInterval = %d, want %d", cfg.RefreshInterval, DefaultRefreshIntervalMinutes)
	}
	if cfg.Type != ConfigTypeRemote {
		t.Errorf("Type = %q, want remote", cfg.Type)
	}
	if cfg.CreatedAt.IsZero() || cfg.UpdatedAt.IsZero() {
		t.Error("timestamps not populated")
	}

	stalker := &Config{Type: ConfigTypeStalker, RefreshInterval: 60}
	stalker.NormalizeDefaults()
	if !stalker.NoPreview {
		t.Error("stalker config did not get NoPreview")
	}
	if stalker.RefreshInterval != 60 {
		t.Errorf("RefreshInterval = %d, want kept 60", stalker.RefreshInterval)
	}
}

func TestNormalizeDefaultsAssignsMissingKeys(t *testing.T) {
	cfg := &Config{Channels: []Channel{
		{KeyName: "A", KeyURL: "http://a"},
		{KeyName: "B", KeyURL: "http://b"},
	}}
	cfg.NormalizeDefaults()
	for i, ch := range cfg.Channels {
		if strings.TrimSpace(ch[KeyChannelKey]) == "" {
			t.Errorf("channel %d left without key", i)
		}
		if ch[KeyChannelKey] != ch.Key() {
			t.Errorf("channel %d key = %q, want Key()", i, ch[KeyChannelKey])
		}
	}
	if cfg.Channels[0][KeyChannelKey] == cfg.Channels[1][KeyChannelKey] {
		t.Error("distinct channels got the same key")
	}
	if cfg.ChannelCount != 2 {
		t.Errorf("ChannelCount = %d, want 2", cfg.ChannelCount)
	}
}

func TestNormalizeDefaultsHealsStaleFusionKey(t *testing.T) {
	fresh := Channel{KeyName: "N", KeyFusionVideo: "http://v", KeyFusionAudio: "http://a", KeyEntryID: "e-1"}
	wantKey := fresh.Key()
	stale := Channel{KeyName: "N", KeyFusionVideo: "http://v", KeyFusionAudio: "http://a",
		KeyChannelKey: "STALE", KeyEntryID: "e-1"}
	cfg := &Config{Channels: []Channel{stale}}
	cfg.NormalizeDefaults()
	got := cfg.Channels[0][KeyChannelKey]
	if got != wantKey {
		t.Errorf("stale fusion key = %q, want healed %q", got, wantKey)
	}
}

func TestNormalizeDefaultsHealsStaleHeaderScopedKey(t *testing.T) {
	fresh := Channel{KeyName: "N", KeyURL: "http://u/live", KeyHTTPUserAgent: "UA/1", KeyEntryID: "e-1"}
	wantKey := fresh.Key()
	stale := Channel{KeyName: "N", KeyURL: "http://u/live", KeyHTTPUserAgent: "UA/1",
		KeyChannelKey: "STALE", KeyEntryID: "e-1"}
	cfg := &Config{Channels: []Channel{stale}}
	cfg.NormalizeDefaults()
	got := cfg.Channels[0][KeyChannelKey]
	if got != wantKey {
		t.Errorf("stale header-scoped key = %q, want healed %q", got, wantKey)
	}

	// Two header-differentiated variants of the same stream must no longer
	// share one legacy key after normalization.
	v1 := Channel{KeyName: "N", KeyURL: "http://u/live", KeyHTTPUserAgent: "UA/1", KeyChannelKey: "LEGACY"}
	v2 := Channel{KeyName: "N", KeyURL: "http://u/live", KeyHTTPUserAgent: "UA/2", KeyChannelKey: "LEGACY"}
	cfg = &Config{Channels: []Channel{v1, v2}}
	cfg.NormalizeDefaults()
	if cfg.Channels[0][KeyChannelKey] == cfg.Channels[1][KeyChannelKey] {
		t.Error("header-differentiated variants still share a key after normalization")
	}
}

func TestNormalizeDefaultsDoesNotRewriteFreshChannels(t *testing.T) {
	plain := Channel{KeyName: "A", KeyURL: "http://a"}
	plain.RecomputeKey()
	plain[KeyEntryID] = "e-plain"
	fusion := Channel{KeyName: "B", KeyFusionVideo: "http://v", KeyFusionAudio: "http://a"}
	fusion.RecomputeKey()
	fusion[KeyEntryID] = "e-fusion"
	hdr := Channel{KeyName: "C", KeyURL: "http://c", KeyHTTPUserAgent: "UA"}
	hdr.RecomputeKey()
	hdr[KeyEntryID] = "e-hdr"

	cfg := &Config{
		Channels:     []Channel{plain, fusion, hdr},
		CategoryList: []string{"Cat"},
	}
	cfg.Channels[0][KeyGroupTitle] = "Cat"
	cfg.Channels[1][KeyGroupTitle] = "Cat"
	cfg.Channels[2][KeyGroupTitle] = "Cat"

	ptrs := []uintptr{mapPtr(cfg.Channels[0]), mapPtr(cfg.Channels[1]), mapPtr(cfg.Channels[2])}
	keys := []string{plain[KeyChannelKey], fusion[KeyChannelKey], hdr[KeyChannelKey]}
	cfg.NormalizeDefaults()
	for i := range cfg.Channels {
		if mapPtr(cfg.Channels[i]) != ptrs[i] {
			t.Errorf("fresh channel %d was cloned despite correct key", i)
		}
		if cfg.Channels[i][KeyChannelKey] != keys[i] {
			t.Errorf("fresh channel %d key rewritten: %q -> %q", i, keys[i], cfg.Channels[i][KeyChannelKey])
		}
		if cfg.Channels[i][KeyEntryID] != "e-"+[]string{"plain", "fusion", "hdr"}[i] {
			t.Errorf("fresh channel %d entry-id rewritten: %q", i, cfg.Channels[i][KeyEntryID])
		}
	}
}

func TestNormalizeDefaultsEntryIDs(t *testing.T) {
	// Identical channels without entry-ids get seed then seed#1.
	cfg := &Config{Channels: []Channel{
		{KeyName: "Dup", KeyURL: "http://dup"},
		{KeyName: "Dup", KeyURL: "http://dup"},
	}}
	cfg.NormalizeDefaults()
	first := cfg.Channels[0][KeyEntryID]
	second := cfg.Channels[1][KeyEntryID]
	if first == "" || second == "" {
		t.Fatalf("entry-ids not assigned: %q / %q", first, second)
	}
	if first == second {
		t.Fatalf("identical channels share entry-id %q", first)
	}
	if second != first+"#1" {
		t.Errorf("second entry-id = %q, want %q", second, first+"#1")
	}

	// Duplicate explicit entry-ids: first kept, second reallocated.
	cfg = &Config{Channels: []Channel{
		{KeyName: "A", KeyURL: "http://a", KeyEntryID: "dup"},
		{KeyName: "B", KeyURL: "http://b", KeyEntryID: "dup"},
	}}
	cfg.NormalizeDefaults()
	if cfg.Channels[0][KeyEntryID] != "dup" {
		t.Errorf("first duplicate entry-id = %q, want kept dup", cfg.Channels[0][KeyEntryID])
	}
	wantSecond := cfg.Channels[1].EntryIdentitySeed()
	if cfg.Channels[1][KeyEntryID] != wantSecond {
		t.Errorf("second duplicate entry-id = %q, want seed %q", cfg.Channels[1][KeyEntryID], wantSecond)
	}

	// Whitespace-only entry-id counts as missing; padded entry-id is trimmed.
	cfg = &Config{Channels: []Channel{
		{KeyName: "A", KeyURL: "http://a", KeyEntryID: "   "},
		{KeyName: "B", KeyURL: "http://b", KeyEntryID: "  e-x  "},
	}}
	cfg.NormalizeDefaults()
	if strings.TrimSpace(cfg.Channels[0][KeyEntryID]) == "" {
		t.Errorf("whitespace entry-id not replaced: %q", cfg.Channels[0][KeyEntryID])
	}
	if cfg.Channels[1][KeyEntryID] != "e-x" {
		t.Errorf("padded entry-id not trimmed: %q", cfg.Channels[1][KeyEntryID])
	}
}

func TestNormalizeDefaultsCategoryList(t *testing.T) {
	// Empty list with channels -> extracted in first-seen order.
	cfg := &Config{Channels: []Channel{
		{KeyGroupTitle: "新闻"},
		{KeyGroupTitle: "体育"},
		{KeyGroupTitle: "新闻"},
	}}
	cfg.NormalizeDefaults()
	if got := cfg.CategoryList; len(got) != 2 || got[0] != "新闻" || got[1] != "体育" {
		t.Errorf("CategoryList = %v, want [新闻 体育]", got)
	}

	// Duplicated list entries are deduped preserving order.
	cfg = &Config{CategoryList: []string{"B", "A", "B", "C", "A"}}
	cfg.NormalizeDefaults()
	if got := cfg.CategoryList; len(got) != 3 || got[0] != "B" || got[1] != "A" || got[2] != "C" {
		t.Errorf("CategoryList = %v, want [B A C]", got)
	}

	// A single-entry list is left untouched.
	cfg = &Config{CategoryList: []string{"Only"}}
	cfg.NormalizeDefaults()
	if len(cfg.CategoryList) != 1 || cfg.CategoryList[0] != "Only" {
		t.Errorf("CategoryList = %v, want [Only]", cfg.CategoryList)
	}

	// No channels and no list stays empty.
	cfg = &Config{}
	cfg.NormalizeDefaults()
	if len(cfg.CategoryList) != 0 {
		t.Errorf("CategoryList = %v, want empty", cfg.CategoryList)
	}
}

// ---------------------------------------------------------------------------
// ExtractCategories / MergeCategoriesPreservingExisting
// ---------------------------------------------------------------------------

func TestExtractCategories(t *testing.T) {
	got := ExtractCategories([]Channel{
		{KeyGroupTitle: " 新闻 "},
		{KeyGroupTitle: "体育"},
		{},
		{KeyGroupTitle: "新闻"},
	})
	want := []string{"新闻", "体育", DefaultUncategorizedGroup}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ExtractCategories() = %v, want %v", got, want)
	}
	if got := ExtractCategories(nil); got != nil && len(got) != 0 {
		t.Errorf("ExtractCategories(nil) = %v", got)
	}
}

func TestMergeCategoriesPreservingExisting(t *testing.T) {
	existing := []string{" Sports ", "", "Movies", "Sports", "  "}
	channels := []Channel{
		{KeyGroupTitle: "Movies"},
		{KeyGroupTitle: "News"},
		{KeyGroupTitle: "News"},
	}
	got := MergeCategoriesPreservingExisting(existing, channels)
	want := []string{"Sports", "Movies", "News"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("MergeCategories = %v, want %v", got, want)
	}

	// Manual categories with no channels survive in order.
	got = MergeCategoriesPreservingExisting([]string{"Manual1", "Manual2"}, nil)
	if !reflect.DeepEqual(got, []string{"Manual1", "Manual2"}) {
		t.Errorf("manual-only merge = %v", got)
	}

	if got := MergeCategoriesPreservingExisting(nil, nil); len(got) != 0 {
		t.Errorf("empty merge = %v", got)
	}
}

// ---------------------------------------------------------------------------
// SourceError
// ---------------------------------------------------------------------------

func TestSourceErrorMessages(t *testing.T) {
	cases := []struct {
		name string
		err  *SourceError
		want string
	}{
		{"nil", nil, ""},
		{"network", &SourceError{Kind: ErrKindNetwork}, "网络不可达，请检查网络连接或代理设置"},
		{"http status", &SourceError{Kind: ErrKindHTTPStatus, StatusCode: 502}, "服务器返回异常状态码 HTTP 502"},
		{"http status with stage", &SourceError{Kind: ErrKindHTTPStatus, Stage: "fetch", StatusCode: 502},
			"[fetch] 服务器返回异常状态码 HTTP 502"},
		{"invalid content", &SourceError{Kind: ErrKindInvalidContent}, "该地址返回了无效的内容，请检查网络或地址内容"},
		{"zero channels", &SourceError{Kind: ErrKindZeroChannels},
			"播放列表已失效（0 个分组、0 个频道），请检查配置内容或联系直播源提供方"},
		{"auth", &SourceError{Kind: ErrKindAuth}, "认证失败，请检查账号、密码或 MAC 地址"},
		{"expired", &SourceError{Kind: ErrKindExpired}, "账号已过期，请检查订阅有效期"},
		{"disabled", &SourceError{Kind: ErrKindDisabled}, "账号已被禁用"},
		{"wrapped", &SourceError{Err: errors.New("wrapped-cause")}, "wrapped-cause"},
		{"unknown", &SourceError{Kind: "bogus"}, "未知错误"},
		{"detail wins", &SourceError{Kind: ErrKindNetwork, Detail: "boom"}, "boom"},
		{"detail with stage", &SourceError{Stage: "parse", Detail: "boom"}, "[parse] boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.Error(); got != tc.want {
				t.Errorf("Error() = %q, want %q", got, tc.want)
			}
		})
	}
	wrapped := &SourceError{Kind: "x", Err: errors.New("cause")}
	if wrapped.Unwrap().Error() != "cause" {
		t.Error("Unwrap() did not return wrapped cause")
	}
}

// ---------------------------------------------------------------------------
// UserProxy (extra.go)
// ---------------------------------------------------------------------------

func TestUserProxyURLString(t *testing.T) {
	cases := []struct {
		name string
		p    UserProxy
		want string
	}{
		{"http default type", UserProxy{Host: "127.0.0.1", Port: "8080"}, "http://127.0.0.1:8080"},
		{"socks5", UserProxy{Type: "SOCKS5", Host: "127.0.0.1", Port: "1080"}, "socks5://127.0.0.1:1080"},
		{"socks5h trimmed", UserProxy{Type: " socks5h ", Host: "127.0.0.1", Port: "1080"}, "socks5://127.0.0.1:1080"},
		{"type case-insensitive", UserProxy{Type: "Socks5", Host: "h", Port: "1"}, "socks5://h:1"},
		{"https stays http scheme", UserProxy{Type: "HTTPS", Host: "h", Port: "1"}, "http://h:1"},
		{"ipv6 with port", UserProxy{Type: "socks5", Host: "::1", Port: "1080"}, "socks5://[::1]:1080"},
		{"ipv6 prebracketed with port", UserProxy{Host: "[::1]", Port: "1080"}, "http://[::1]:1080"},
		{"ipv6 without port gets brackets", UserProxy{Host: "2001:db8::1"}, "http://[2001:db8::1]"},
		{"ipv6 prebracketed without port", UserProxy{Host: "[::1]"}, "http://[::1]"},
		{"basic auth", UserProxy{Type: "http", Host: "example.proxy", Port: "3128", Username: "bob", Password: "secret"},
			"http://bob:secret@example.proxy:3128"},
		{"username only keeps colon form", UserProxy{Host: "h", Port: "80", Username: "bob"}, "http://bob:@h:80"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.URLString(); got != tc.want {
				t.Errorf("URLString() = %q, want %q", got, tc.want)
			}
		})
	}

	// Special characters in credentials are percent-encoded and survive a parse roundtrip.
	p := UserProxy{Host: "h.example", Port: "8080", Username: "user name", Password: "p@ss:w/ord"}
	raw := p.URLString()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("URLString() %q does not parse: %v", raw, err)
	}
	if u.User.Username() != "user name" {
		t.Errorf("username roundtrip = %q", u.User.Username())
	}
	if pass, _ := u.User.Password(); pass != "p@ss:w/ord" {
		t.Errorf("password roundtrip = %q", pass)
	}

	// password-only credentials use the ":pass@host" form.
	p2 := UserProxy{Host: "h.example", Port: "80", Password: "pw"}
	raw2 := p2.URLString()
	if !strings.HasPrefix(raw2, "http://:pw@") {
		t.Errorf("password-only URLString() = %q, want http://:pw@... prefix", raw2)
	}
	if u2, err := url.Parse(raw2); err != nil || u2.User == nil {
		t.Errorf("password-only URLString() %q does not parse cleanly", raw2)
	}
}

func TestUserProxyPortInt(t *testing.T) {
	cases := []struct {
		port string
		want int
	}{
		{"8080", 8080},
		{" 8080 ", 8080},
		{"65535", 65535},
		{"", 0},
		{"abc", 0},
		{"0", 0},
		{"-1", 0},
		{"65536", 0},
	}
	for _, tc := range cases {
		p := UserProxy{Port: tc.port}
		if got := p.PortInt(); got != tc.want {
			t.Errorf("PortInt(%q) = %d, want %d", tc.port, got, tc.want)
		}
	}
}

func TestUserProxyDisplayName(t *testing.T) {
	if got := (UserProxy{Name: "  Home Proxy  "}).DisplayName(); got != "Home Proxy" {
		t.Errorf("DisplayName() = %q, want trimmed name", got)
	}
	if got := (UserProxy{Type: " socks5 ", Host: "proxy1"}).DisplayName(); got != "SOCKS5 proxy1:" {
		t.Errorf("DisplayName() = %q, want fallback", got)
	}
}

// ---------------------------------------------------------------------------
// ParseDeepLink (extra.go)
// ---------------------------------------------------------------------------

func TestParseDeepLink(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr string
		check   func(t *testing.T, dl *ConfigDeepLink)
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
			name: "xtream by host with server alias",
			raw:  "aptv://xtream?server=http%3A%2F%2Fs.tv&username=u&password=p",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "xtream" || dl.Type != ConfigTypeXtream {
					t.Errorf("action/type = %q/%q, want xtream", dl.Action, dl.Type)
				}
				if dl.URL != "http://s.tv" || dl.Username != "u" || dl.Password != "p" {
					t.Errorf("url/user/pass = %q/%q/%q", dl.URL, dl.Username, dl.Password)
				}
			},
		},
		{
			name: "credentials imply xtream",
			raw:  "aptv://custom?url=http%3A%2F%2Fs.tv&username=a&password=b",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "xtream" {
					t.Errorf("action = %q, want xtream", dl.Action)
				}
			},
		},
		{
			name: "stalker by host with portal and mac",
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
				if dl.Action != "stalker" || dl.MAC != "M" {
					t.Errorf("action/mac = %q/%q, want stalker/M", dl.Action, dl.MAC)
				}
			},
		},
		{
			name: "play with ua and referer",
			raw:  "aptv://play?url=http%3A%2F%2Fx%2Fs.m3u8&ua=TestAgent&referer=http%3A%2F%2Fr%2F",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "play" {
					t.Errorf("action = %q, want play", dl.Action)
				}
				if dl.UserAgent != "TestAgent" || dl.Referer != "http://r/" {
					t.Errorf("ua/referer = %q/%q", dl.UserAgent, dl.Referer)
				}
			},
		},
		{
			name: "type=play parameter",
			raw:  "aptv://add?type=play&url=http%3A%2F%2Fx",
			check: func(t *testing.T, dl *ConfigDeepLink) {
				if dl.Action != "play" {
					t.Errorf("action = %q, want play", dl.Action)
				}
			},
		},
		{
			name:    "play without url",
			raw:     "aptv://play?title=x",
			wantErr: "深链缺少播放地址 url",
		},
		{
			name:    "missing url",
			raw:     "aptv://add",
			wantErr: "深链缺少目标地址 url",
		},
		{
			name:    "unsupported scheme",
			raw:     "http://ex.com",
			wantErr: "不支持的深链协议：http",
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

	// kankan:// scheme is accepted too.
	if dl, err := ParseDeepLink("kankan://play?url=http%3A%2F%2Fx"); err != nil || dl.Action != "play" {
		t.Errorf("kankan deep link failed: %v", err)
	}
}
