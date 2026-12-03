package model

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

func mustParseShare(t *testing.T, raw string) *ConfigDeepLink {
	t.Helper()
	dl, err := ParseDeepLink(raw)
	if err != nil {
		t.Fatalf("ParseDeepLink(%q): %v", raw, err)
	}
	return dl
}

func shareQueryValue(t *testing.T, raw, key string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u.Query().Get(key)
}

func TestFormatConfigDeepLinkRemoteDefaultsToNoSecrets(t *testing.T) {
	cfg := &Config{
		Title:           "我的订阅",
		Type:            ConfigTypeRemote,
		RemoteURL:       "https://user:pass@sub.example.com/list.m3u",
		EPGURL:          "https://epg.example.com/guide.xml",
		AutoRefresh:     true,
		RefreshInterval: 360,
		NoPreview:       true,
		HideDelay:       true,
		Headers: map[string]string{
			"User-Agent":    "Player/1.0",
			"Referer":       "https://ref.example.com/",
			"X-Token":       "tok",
			"Authorization": "Bearer abc",
			"Cookie":        "tok",
			"Accept":        "ok",
		},
	}
	raw, err := FormatConfigDeepLink(cfg, false)
	if err != nil {
		t.Fatalf("FormatConfigDeepLink: %v", err)
	}
	dl := mustParseShare(t, raw)
	if dl.Type != ConfigTypeRemote || dl.Title != "我的订阅" {
		t.Fatalf("unexpected parsed link: %+v", dl)
	}
	if strings.Contains(raw, "pass@") || strings.Contains(dl.URL, "pass@") {
		t.Fatalf("URL userinfo survived the default export: %q", raw)
	}
	if dl.UserAgent != "Player/1.0" || dl.Referer != "https://ref.example.com/" {
		t.Fatalf("UA/referer not carried: %+v", dl)
	}
	if strings.Contains(dl.Headers, "Token") || strings.Contains(dl.Headers, "Authorization") || strings.Contains(dl.Headers, "Cookie") {
		t.Fatalf("credential headers survived the default export: %q", dl.Headers)
	}
	if !strings.Contains(dl.Headers, "Accept: ok") {
		t.Fatalf("ordinary header missing: %q", dl.Headers)
	}
	if !dl.HasAutoRefresh || !dl.AutoRefresh || dl.RefreshInterval != 360 ||
		!dl.HasDisablePreview || !dl.DisablePreview || !dl.HasDisableDelay || !dl.DisableDelay {
		t.Fatalf("display prefill flags missing: %+v", dl)
	}
	if dl.EPGURL != "https://epg.example.com/guide.xml" {
		t.Fatalf("EPG missing: %q", dl.EPGURL)
	}

	raw, err = FormatConfigDeepLink(cfg, true)
	if err != nil {
		t.Fatalf("FormatConfigDeepLink(includeSecrets): %v", err)
	}
	dl = mustParseShare(t, raw)
	if !strings.Contains(raw, "Authorization") || !strings.Contains(raw, "Cookie") {
		t.Fatalf("credential headers were not emitted with includeSecrets: %q", raw)
	}
	if !strings.Contains(dl.URL, "user:pass@") {
		t.Fatalf("URL userinfo was not kept with includeSecrets: %q", dl.URL)
	}
}

func TestFormatConfigDeepLinkXtreamAndStalkerSecrets(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *Config
		typ  ConfigType
	}{
		{"xtream", &Config{Title: "X", Type: ConfigTypeXtream, RemoteURL: "http://panel.example.com:8080", Username: "alice", Password: "pw"}, ConfigTypeXtream},
		{"stalker", &Config{Title: "S", Type: ConfigTypeStalker, RemoteURL: "http://portal.example.com/stalker", Password: "00:1A:79:00:00:01"}, ConfigTypeStalker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := FormatConfigDeepLink(tc.cfg, false)
			if err != nil {
				t.Fatalf("default export: %v", err)
			}
			dl := mustParseShare(t, raw)
			if dl.Type != tc.typ {
				t.Fatalf("type = %s, want %s", dl.Type, tc.typ)
			}
			if dl.Username != "" || dl.Password != "" || dl.MAC != "" {
				t.Fatalf("credentials leaked by default: %+v", dl)
			}
			raw, err = FormatConfigDeepLink(tc.cfg, true)
			if err != nil {
				t.Fatalf("secret export: %v", err)
			}
			dl = mustParseShare(t, raw)
			switch tc.typ {
			case ConfigTypeXtream:
				if dl.Username != "alice" || dl.Password != "pw" {
					t.Fatalf("xtream credentials missing: %+v", dl)
				}
			case ConfigTypeStalker:
				if dl.MAC != "00:1A:79:00:00:01" {
					t.Fatalf("stalker MAC missing: %+v", dl)
				}
			}
		})
	}
}

func TestFormatConfigDeepLinkBlankWithProxy(t *testing.T) {
	cfg := &Config{Title: "空", Type: ConfigTypeBlank}
	raw, err := FormatConfigDeepLinkWithProxy(cfg, "socks5://user:pass@127.0.0.1:1080", false)
	if err != nil {
		t.Fatalf("blank export: %v", err)
	}
	dl := mustParseShare(t, raw)
	if dl.Type != ConfigTypeBlank || dl.Title != "空" {
		t.Fatalf("blank link mismatch: %+v", dl)
	}
	if got := shareQueryValue(t, raw, "proxy"); got != "socks5://127.0.0.1:1080" {
		t.Fatalf("proxy = %q, want userinfo stripped", got)
	}
	raw, err = FormatConfigDeepLinkWithProxy(cfg, "socks5://user:pass@127.0.0.1:1080", true)
	if err != nil {
		t.Fatalf("blank secret export: %v", err)
	}
	if got := shareQueryValue(t, raw, "proxy"); got != "socks5://user:pass@127.0.0.1:1080" {
		t.Fatalf("proxy = %q, want userinfo kept", got)
	}
	// blank links ignore proxy in the parser, so self-validation only checks
	// the type here.
	if dl := mustParseShare(t, raw); dl.Type != ConfigTypeBlank {
		t.Fatalf("type = %s", dl.Type)
	}
}

func TestFormatConfigDeepLinkRejectsUnsupportedTypes(t *testing.T) {
	for _, typ := range []ConfigType{ConfigTypeLocal, ConfigTypeMerge, ConfigTypeLike, ConfigTypeAll} {
		cfg := &Config{Title: "T", Type: typ, RemoteURL: "https://example.test/list.m3u"}
		if _, err := FormatConfigDeepLink(cfg, false); !errors.Is(err, ErrDeepLinkUnsupportedConfig) {
			t.Errorf("type %s error = %v, want ErrDeepLinkUnsupportedConfig", typ, err)
		}
	}
	if _, err := FormatConfigDeepLink(nil, false); !errors.Is(err, ErrDeepLinkUnsupportedConfig) {
		t.Fatalf("nil config error = %v", err)
	}
}

func TestFormatConfigDeepLinkRejectsControlCharacters(t *testing.T) {
	cfg := &Config{
		Title:     "bad\ntitle",
		Type:      ConfigTypeRemote,
		RemoteURL: "https://example.test/list.m3u",
	}
	if _, err := FormatConfigDeepLink(cfg, false); !errors.Is(err, ErrDeepLinkShareInvalid) {
		t.Fatalf("title control error = %v, want ErrDeepLinkShareInvalid", err)
	}
	cfg.Title = "ok"
	cfg.Headers = map[string]string{"X-Bad": "a\r\nb"}
	if _, err := FormatConfigDeepLink(cfg, false); !errors.Is(err, ErrDeepLinkShareInvalid) {
		t.Fatalf("header control error = %v, want ErrDeepLinkShareInvalid", err)
	}
}

func TestFormatChannelPlayDeepLink(t *testing.T) {
	ch := Channel{
		KeyName:          "新闻台",
		KeyURL:           "https://user:pass@live.example.com/news.m3u8",
		KeyHTTPUserAgent: "Player/2.0",
		KeyHTTPReferrer:  "https://ref.example.com/",
		KeyHTTPHeader:    "X-Token: abc\nAccept: ok",
		KeyHTTPProxy:     "http://puser:ppass@proxy.example.com:8080",
	}
	raw, err := FormatChannelPlayDeepLink(ch, false)
	if err != nil {
		t.Fatalf("FormatChannelPlayDeepLink: %v", err)
	}
	dl := mustParseShare(t, raw)
	if dl.Action != "play" || dl.Title != "新闻台" {
		t.Fatalf("play link mismatch: %+v", dl)
	}
	if strings.Contains(dl.URL, "user:pass@") {
		t.Fatalf("URL userinfo leaked: %q", dl.URL)
	}
	if strings.Contains(dl.Headers, "Token") {
		t.Fatalf("credential header leaked: %q", dl.Headers)
	}
	if !strings.Contains(dl.Headers, "Accept: ok") {
		t.Fatalf("ordinary header missing: %q", dl.Headers)
	}
	if dl.Proxy == "" || strings.Contains(dl.Proxy, "ppass") {
		t.Fatalf("proxy = %q, want userinfo stripped", dl.Proxy)
	}

	raw, err = FormatChannelPlayDeepLink(ch, true)
	if err != nil {
		t.Fatalf("secret channel export: %v", err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse emitted link: %v", err)
	}
	q := u.Query()
	if !strings.Contains(q.Get("url"), "user:pass@") ||
		!strings.Contains(q.Get("headers"), "Token") ||
		!strings.Contains(q.Get("proxy"), "puser:ppass@") {
		t.Fatalf("channel secrets missing with includeSecrets: url=%q headers=%q proxy=%q",
			q.Get("url"), q.Get("headers"), q.Get("proxy"))
	}
}

func TestFormatChannelPlayDeepLinkRejectsLocalAndInternal(t *testing.T) {
	for _, tc := range []struct {
		name string
		ch   Channel
		want error
	}{
		{"empty", Channel{KeyName: "x"}, ErrDeepLinkNoChannelURL},
		{"file", Channel{KeyName: "x", KeyURL: "file:///tmp/movie.mp4"}, ErrDeepLinkLocalMedia},
		{"posix", Channel{KeyName: "x", KeyURL: "/tmp/movie.mp4"}, ErrDeepLinkLocalMedia},
		{"windows", Channel{KeyName: "x", KeyURL: `C:\Movies\movie.mp4`}, ErrDeepLinkLocalMedia},
		{"fusion", Channel{KeyName: "x", KeyURL: "https://example.test/a.m3u8", KeyIsFusion: "1"}, ErrDeepLinkUnsupportedChannel},
		{"stalker cmd", Channel{KeyName: "x", KeyURL: "https://example.test/a.m3u8", KeyStalkerCmd: "create_link"}, ErrDeepLinkUnsupportedChannel},
		{"stalker portal", Channel{KeyName: "x", KeyURL: "https://example.test/a.m3u8", KeyStalkerPortal: "http://portal"}, ErrDeepLinkUnsupportedChannel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := FormatChannelPlayDeepLink(tc.ch, false); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestFormatChannelPlayDeepLinkControlCharacters(t *testing.T) {
	ch := Channel{KeyName: "bad\x00name", KeyURL: "https://example.test/a.m3u8"}
	if _, err := FormatChannelPlayDeepLink(ch, false); !errors.Is(err, ErrDeepLinkShareInvalid) {
		t.Fatalf("error = %v, want ErrDeepLinkShareInvalid", err)
	}
	ch = Channel{KeyName: "ok", KeyURL: "https://example.test/a.m3u8", KeyHTTPHeader: "X-Bad: a\rb"}
	if _, err := FormatChannelPlayDeepLink(ch, false); !errors.Is(err, ErrDeepLinkShareInvalid) {
		t.Fatalf("header error = %v, want ErrDeepLinkShareInvalid", err)
	}
}

func TestFormattedLinksAlwaysParse(t *testing.T) {
	links := []string{}
	configs := []*Config{
		{Title: "R", Type: ConfigTypeRemote, RemoteURL: "https://example.test/a.m3u"},
		{Title: "X", Type: ConfigTypeXtream, RemoteURL: "http://example.test:8080", Username: "u", Password: "p"},
		{Title: "S", Type: ConfigTypeStalker, RemoteURL: "http://example.test/portal", Password: "00:1A:79:00:00:01"},
		{Title: "B", Type: ConfigTypeBlank},
	}
	for _, cfg := range configs {
		for _, secrets := range []bool{false, true} {
			raw, err := FormatConfigDeepLink(cfg, secrets)
			if err != nil {
				t.Fatalf("config %s secrets=%t: %v", cfg.Type, secrets, err)
			}
			links = append(links, raw)
		}
	}
	for _, secrets := range []bool{false, true} {
		raw, err := FormatChannelPlayDeepLink(Channel{
			KeyName: "Ch", KeyURL: "rtsp://user:pw@example.test/live",
			KeyHTTPHeader: "Accept: ok",
		}, secrets)
		if err != nil {
			t.Fatalf("channel secrets=%t: %v", secrets, err)
		}
		links = append(links, raw)
	}
	for _, raw := range links {
		if _, err := ParseDeepLink(raw); err != nil {
			t.Errorf("emitted link does not parse: %q: %v", raw, err)
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "aptv" {
			t.Errorf("emitted link has bad scheme: %q", raw)
		}
	}
}

func TestIsSensitiveShareHeaderAndEPGUserinfo(t *testing.T) {
	sensitive := []string{
		"Authorization", "Proxy-Authorization", "Cookie", "Set-Cookie",
		"X-Api-Key", "Api-Key", "Apikey", "X-Access-Key",
		"X-Auth", "X-Auth-Key", "X-Auth-User", "X-Auth-Signature",
		"X-Session-Id", "X-Password", "X-Passwd", "X-Credential",
		"X-Custom-Token", "X-Client-Secret", "X-Sign", "X-Device-ID", "X-Normal", "Origin",
	}
	for _, h := range sensitive {
		if !IsSensitiveShareHeader(h) {
			t.Errorf("IsSensitiveShareHeader(%q) = false, want true", h)
		}
	}
	for _, h := range []string{"", "User-Agent", "Accept", "If-None-Match"} {
		if IsSensitiveShareHeader(h) {
			t.Errorf("IsSensitiveShareHeader(%q) = true, want false", h)
		}
	}

	headers := map[string]string{"Accept": "ok"}
	for _, h := range sensitive {
		headers[h] = "super-secret"
	}
	cfg := &Config{
		Title:     "Secrets",
		Type:      ConfigTypeRemote,
		RemoteURL: "https://example.test/list.m3u",
		EPGURL:    "https://epguser:epgpass@epg.example.test/guide.xml",
		URLTvgs:   []string{"https://epg.example.test/public.xml"},
		Headers:   headers,
	}
	raw, err := FormatConfigDeepLink(cfg, false)
	if err != nil {
		t.Fatalf("FormatConfigDeepLink(false): %v", err)
	}
	if strings.Contains(raw, "super-secret") || strings.Contains(raw, "epgpass") {
		t.Fatalf("sensitive headers or EPG userinfo leaked: %q", raw)
	}
	dl := mustParseShare(t, raw)
	if dl.EPGURL != "https://epg.example.test/public.xml" {
		t.Fatalf("EPGURL = %q, want the public fallback guide", dl.EPGURL)
	}
	if !strings.Contains(dl.Headers, "Accept: ok") {
		t.Fatalf("ordinary header dropped: %q", dl.Headers)
	}

	rawWithSecrets, err := FormatConfigDeepLink(cfg, true)
	if err != nil {
		t.Fatalf("FormatConfigDeepLink(true): %v", err)
	}
	if got := shareQueryValue(t, rawWithSecrets, "epg"); !strings.Contains(got, "epguser:epgpass@") {
		t.Fatalf("EPG userinfo not kept with includeSecrets: %q", got)
	}
}

func TestShareLinksRedactEmbeddedURLSecrets(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"live", "/live/panel/live/%61lice/p%2Fword/42.ts", "/live/panel/live/REDACTED/REDACTED/42.ts"},
		{"movie", "/panel/%6dovie/alice/p%2Fword/42.mp4", "/panel/%6dovie/REDACTED/REDACTED/42.mp4"},
		{"series", "/panel/series/alice/p%2Fword/42.mkv", "/panel/series/REDACTED/REDACTED/42.mkv"},
		{"timeshift", "/panel/timeshift/alice/p%2Fword/120/2026-12-04:04-00/42.ts", "/panel/timeshift/REDACTED/REDACTED/120/2026-12-04:04-00/42.ts"},
		{"legacy suffix", "/series/alice/p%2Fword/extra/path/42.mkv", "/series/REDACTED/REDACTED/extra/path/42.mkv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const params = "?keep=a%20b&Username=alice&PASS=abc&%74oken=fixture-token&auth=abc&key=abc&password=abc"
			endpoint := "https://example.test" + tc.input + params
			if !ShareURLHasEmbeddedSecrets(endpoint) {
				t.Fatal("embedded credentials were not recognized")
			}
			for _, include := range []bool{false, true} {
				raw, err := FormatChannelPlayDeepLink(Channel{KeyURL: endpoint, KeyHTTPUserAgent: "Fixture [A-Z]", KeyHTTPUserAgentLiteral: "1"}, include)
				if err != nil {
					t.Fatal(err)
				}
				want := "https://example.test" + tc.want + "?keep=a%20b"
				if include {
					want = endpoint
				}
				dl := mustParseShare(t, raw)
				if dl.URL != want || !dl.UserAgentLiteral || dl.UserAgent != "Fixture [A-Z]" {
					t.Fatalf("include=%v got %+v, want URL %q and literal UA", include, dl, want)
				}
			}
		})
	}
	const remote = "https://example.test/list.m3u?token=fixture-token&profile=public"
	raw, err := FormatConfigDeepLink(&Config{Type: ConfigTypeRemote, RemoteURL: remote}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := mustParseShare(t, raw).URL; got != "https://example.test/list.m3u?profile=public" || ShareURLHasEmbeddedSecrets(got) {
		t.Fatalf("remote share URL = %q", got)
	}
}

func TestSharePlayLinkRejectsStalkerMediaSnapshots(t *testing.T) {
	for _, key := range []string{KeyStalkerMediaType, KeyStalkerMAC, KeyStalkerSeries} {
		ch := Channel{KeyURL: "https://example.test/live.m3u8", key: "fixture"}
		if _, err := FormatChannelPlayDeepLink(ch, true); !errors.Is(err, ErrDeepLinkUnsupportedChannel) {
			t.Errorf("%s: got %v, want unsupported channel", key, err)
		}
	}
}

func TestShareLinksSanitizeRefererAndProviderEndpoints(t *testing.T) {
	const referer = "https://ref-user:fixture-pass@ref.example.test/series/account/pw/9?profile=public&v=1;%61uth_token=fixture-token"
	const cleanReferer = "https://ref.example.test/series/REDACTED/REDACTED/9?profile=public"
	const endpoint = "https://panel.example.test/live/account/pw/9?profile=public&mac=fixture-mac&API-KEY=fixture-key"
	const cleanEndpoint = "https://panel.example.test/live/REDACTED/REDACTED/9?profile=public"

	for _, typ := range []ConfigType{ConfigTypeRemote, ConfigTypeXtream, ConfigTypeStalker} {
		cfg := &Config{Type: typ, RemoteURL: endpoint, Headers: map[string]string{" rEfErEr ": referer}}
		for _, include := range []bool{false, true} {
			raw, err := FormatConfigDeepLink(cfg, include)
			if err != nil {
				t.Fatal(err)
			}
			wantURL, wantRef := cleanEndpoint, cleanReferer
			if include {
				wantURL, wantRef = endpoint, referer
			}
			if got := shareQueryValue(t, raw, "url"); got != wantURL {
				t.Errorf("%v, include=%t: endpoint = %q, want %q", typ, include, got, wantURL)
			}
			if got := shareQueryValue(t, raw, "referer"); got != wantRef {
				t.Errorf("%v, include=%t: config Referer = %q, want %q", typ, include, got, wantRef)
			}
		}
	}

	for _, include := range []bool{false, true} {
		raw, err := FormatChannelPlayDeepLink(Channel{KeyURL: endpoint, KeyHTTPReferrer: referer}, include)
		if err != nil {
			t.Fatal(err)
		}
		want := cleanReferer
		if include {
			want = referer
		}
		if got := mustParseShare(t, raw).Referer; got != want {
			t.Errorf("include=%t: channel Referer = %q, want %q", include, got, want)
		}
	}
}

func TestDeepLinkRFC3986AndLegacyText(t *testing.T) {
	const stream = "https://cdn.example.test/a+b.m3u8"
	const epg = "https://epg.example.test/a+b.xml"
	const proxy = "http://first+last@proxy.example.test:8080"
	const title = "News + Weather"
	const ua = "Player + TV"
	const referer = "https://example.test/a+b"

	for _, link := range []string{
		"aptv://add?URL=&uRL=" + stream + "&TITLE=&Title=News%20%2B%20Weather&EPG=" + epg + "&PROXY=" + proxy +
			"&UA=&ua=Player%20%2B%20TV&Referer=https%3A%2F%2Fexample.test%2Fa%2Bb",
		"aptv://add?url=" + stream + "&title=News%20%2B%20Weather&epg=" + epg + "&proxy=" + proxy +
			"&ua=Player%20%2B%20TV&referrer=" + referer,
		"aptv://add?" + url.Values{
			"url": {stream}, "title": {title}, "epg": {epg}, "proxy": {proxy}, "ua": {ua}, "referer": {referer},
		}.Encode(),
	} {
		dl := mustParseShare(t, link)
		if dl.URL != stream || dl.Title != title || dl.EPGURL != epg || dl.Proxy != proxy || dl.UserAgent != ua || dl.Referer != referer {
			t.Fatalf("unexpected parsed link: %+v", dl)
		}
	}

	link, err := FormatChannelPlayDeepLink(Channel{KeyURL: stream, KeyName: title, KeyHTTPUserAgent: ua}, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(link, "+") || !strings.Contains(link, "title=News%20%2B%20Weather") {
		t.Fatalf("play link query is not RFC 3986 encoded: %s", link)
	}
	dl := mustParseShare(t, link)
	if dl.Action != "play" || dl.URL != stream || dl.Title != title || dl.UserAgent != ua {
		t.Fatalf("unexpected play link round trip: %+v", dl)
	}
}

func TestDeepLinkRepeatedHeadersAndIngressLimits(t *testing.T) {
	dl := mustParseShare(t, "aptv://add?URL=https://portal.example.test&Type=&TYPE=stalker&MAC=00:1A:79:00:00:01"+
		"&header=X-First%3A+one&HEADERS=X-Second%3A+two%0AAuthorization%3A+blocked&HEADER=X-Third%3A+three")
	if dl.Type != ConfigTypeStalker || dl.MAC != "00:1A:79:00:00:01" ||
		dl.Headers != "X-First: one\nX-Second: two\nX-Third: three" {
		t.Fatalf("unexpected repeated query handling: %+v", dl)
	}
	for _, tc := range []struct {
		field string
		limit int
	}{
		{"padding", maxDeepLinkURLBytes - len("aptv://blank?padding=")},
		{"title", maxDeepLinkTitleBytes},
		{"ua", maxDeepLinkUABytes},
		{"referer", maxDeepLinkRefererBytes},
	} {
		t.Run(tc.field, func(t *testing.T) {
			link := "aptv://blank?" + tc.field + "=" + strings.Repeat("a", tc.limit)
			mustParseShare(t, link)
			if _, err := ParseDeepLink(link + "a"); err == nil {
				t.Fatal("accepted a value over the length limit")
			}
		})
	}
	if _, err := ParseDeepLink("aptv://blank?TITLE=%XX"); err == nil {
		t.Fatal("accepted a malformed query escape")
	}
}

func TestDeepLinkProviderAdvancedSettingsRoundTrip(t *testing.T) {
	for _, typ := range []ConfigType{ConfigTypeXtream, ConfigTypeStalker} {
		t.Run(string(typ), func(t *testing.T) {
			cfg := &Config{
				Type: typ, Title: "My + Provider", RemoteURL: "https://panel.example.test/line+up",
				EPGURL:  "https://epg.example.test/guide.xml?token=private",
				URLTvgs: []string{"https://epg.example.test/public.xml"},
				Headers: map[string]string{
					"User-Agent": "Cookie TV + iOS",
					"Referer":    "https://player.example.test/a+b",
					"Accept":     "application/json",
					"X-Api-Key":  "private",
				},
				AutoRefresh: true, RefreshInterval: 90, NoPreview: true, HideDelay: false,
			}
			for _, includeSecrets := range []bool{false, true} {
				link, err := FormatConfigDeepLink(cfg, includeSecrets)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(link, "+") || !strings.Contains(link, "title=My%20%2B%20Provider") {
					t.Fatalf("config link query is not RFC 3986 encoded: %s", link)
				}
				dl := mustParseShare(t, link)
				epg, headers := cfg.URLTvgs[0], "Accept: application/json"
				if includeSecrets {
					epg, headers = cfg.EPGURL, headers+"\nX-Api-Key: private"
				}
				if dl.Type != typ || dl.Title != cfg.Title || dl.URL != cfg.RemoteURL || dl.EPGURL != epg ||
					dl.UserAgent != cfg.Headers["User-Agent"] || dl.Referer != cfg.Headers["Referer"] || dl.Headers != headers {
					t.Fatalf("includeSecrets = %t, unexpected provider link: %+v", includeSecrets, dl)
				}
				if !dl.HasAutoRefresh || !dl.AutoRefresh || dl.RefreshInterval != 90 ||
					!dl.HasDisablePreview || !dl.DisablePreview || !dl.HasDisableDelay || dl.DisableDelay {
					t.Fatalf("provider display or refresh settings were lost: %+v", dl)
				}
			}
		})
	}
}
