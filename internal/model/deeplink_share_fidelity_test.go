package model

import (
	"slices"
	"strings"
	"testing"
)

func TestParseDeepLinkPlayQuarantinesSensitiveHeadersAndTracksProxy(t *testing.T) {
	raw := "binggantv://play?url=https%3A%2F%2Fstream.example.test%2Flive.m3u8" +
		"&title=Protected" +
		"&headers=" + urlQueryEscape(strings.Join([]string{
		"Authorization: Bearer tok-secret",
		"Cookie: sid=sess-secret",
		"X-App: demo",
		"Host: evil.example",
		"Proxy-Authorization: Basic c2VjcmV0",
	}, "\n")) +
		"&proxy=" + urlQueryEscape("http://puser:ppass@proxy.example.test:8080")

	dl, err := ParseDeepLink(raw)
	if err != nil {
		t.Fatalf("ParseDeepLink: %v", err)
	}
	if dl.Action != "play" || !dl.PlayRequiresConfirmation() {
		t.Fatalf("expected play link requiring confirmation: %+v", dl)
	}
	if dl.Headers != "X-App: demo" {
		t.Fatalf("dl.Headers = %q, want only %q", dl.Headers, "X-App: demo")
	}
	if strings.Contains(dl.Headers, "tok-secret") || strings.Contains(dl.Headers, "sess-secret") {
		t.Fatalf("sensitive headers leaked into dl.Headers: %q", dl.Headers)
	}
	if !strings.Contains(dl.SensitiveHeaders, "Authorization: Bearer tok-secret") ||
		!strings.Contains(dl.SensitiveHeaders, "Cookie: sid=sess-secret") {
		t.Fatalf("dl.SensitiveHeaders missing auth/cookie: %q", dl.SensitiveHeaders)
	}
	if strings.Contains(dl.SensitiveHeaders, "Host") || strings.Contains(dl.SensitiveHeaders, "Proxy-Authorization") {
		t.Fatalf("hard-forbidden headers leaked into dl.SensitiveHeaders: %q", dl.SensitiveHeaders)
	}
	if got := dl.SensitiveHeaderNames(); !slices.Equal(got, []string{"Authorization", "Cookie"}) {
		t.Fatalf("SensitiveHeaderNames = %v, want [Authorization Cookie]", got)
	}
	if !dl.HasProxy || dl.Proxy != "http://puser:ppass@proxy.example.test:8080" {
		t.Fatalf("proxy = %q (HasProxy=%v)", dl.Proxy, dl.HasProxy)
	}

	// Non-play add links must not populate SensitiveHeaders.
	addRaw := "binggantv://add?url=https%3A%2F%2Fsub.example.test%2Flist.m3u&headers=" +
		urlQueryEscape("Authorization: Bearer tok\nCookie: sid=1\nAccept: */*")
	addDL, err := ParseDeepLink(addRaw)
	if err != nil {
		t.Fatalf("ParseDeepLink(add): %v", err)
	}
	if addDL.Headers != "Accept: */*" || addDL.SensitiveHeaders != "" || addDL.PlayRequiresConfirmation() {
		t.Fatalf("unexpected add link sensitive headers: %+v", addDL)
	}

	// Invalid proxy on play link keeps HasProxy=true while clearing Proxy so the
	// receiver can refuse to silently fall back to the default route.
	badProxy, err := ParseDeepLink("binggantv://play?url=https%3A%2F%2Fstream.example.test%2Flive.m3u8&proxy=ftp%3A%2F%2Fbad.example%3A21")
	if err != nil {
		t.Fatalf("ParseDeepLink(bad proxy): %v", err)
	}
	if !badProxy.HasProxy || badProxy.Proxy != "" {
		t.Fatalf("bad proxy state = HasProxy:%v Proxy:%q, want true/empty", badProxy.HasProxy, badProxy.Proxy)
	}
}

func TestInspectChannelPlayDeepLinkReportsFidelityAccurately(t *testing.T) {
	ch := Channel{
		KeyName:       "VIP News",
		KeyURL:        "https://stream.example.test/vip.m3u8",
		KeyHTTPHeader: "Authorization: Bearer bearer-fixture\nCookie: sid=cookie-fixture\nAccept: */*\nHost: custom.example\nProxy-Authorization: Basic proxy-secret",
		KeyHTTPProxy:  "http://puser:ppass@proxy.example.test:8080",
	}

	// Default (includeSecrets=false): omits Authorization, Cookie, and proxy userinfo;
	// flags Host & Proxy-Authorization as unsupported; flags proxy as confirmation-gated.
	rep, err := InspectChannelPlayDeepLink(ch, false)
	if err != nil {
		t.Fatalf("InspectChannelPlayDeepLink(false): %v", err)
	}
	for _, secret := range []string{"bearer-fixture", "cookie-fixture", "ppass", "proxy-secret", "custom.example"} {
		if strings.Contains(rep.URL, secret) {
			t.Errorf("default share URL leaked %q: %q", secret, rep.URL)
		}
	}
	if !slices.Contains(rep.OmittedHeaders, "Authorization") || !slices.Contains(rep.OmittedHeaders, "Cookie") {
		t.Errorf("OmittedHeaders = %v, want Authorization and Cookie", rep.OmittedHeaders)
	}
	if !slices.Contains(rep.UnsupportedHeaders, "Host") || !slices.Contains(rep.UnsupportedHeaders, "Proxy-Authorization") {
		t.Errorf("UnsupportedHeaders = %v, want Host and Proxy-Authorization", rep.UnsupportedHeaders)
	}
	if !rep.OmittedProxyCredentials || !rep.ProxyConfirmation || len(rep.ConfirmationHeaders) != 0 {
		t.Errorf("unexpected report flags (false): %+v", rep)
	}

	// Opt-in (includeSecrets=true): emits Authorization, Cookie, and proxy with userinfo
	// and marks them confirmation-gated; still drops Host and Proxy-Authorization so
	// unused credentials are never leaked in the copied link.
	repSec, err := InspectChannelPlayDeepLink(ch, true)
	if err != nil {
		t.Fatalf("InspectChannelPlayDeepLink(true): %v", err)
	}
	if strings.Contains(repSec.URL, "proxy-secret") || strings.Contains(repSec.URL, "custom.example") {
		t.Errorf("opt-in play share URL leaked hard-forbidden headers: %q", repSec.URL)
	}
	if !slices.Contains(repSec.ConfirmationHeaders, "Authorization") || !slices.Contains(repSec.ConfirmationHeaders, "Cookie") {
		t.Errorf("ConfirmationHeaders = %v, want Authorization and Cookie", repSec.ConfirmationHeaders)
	}
	if !repSec.ProxyConfirmation || repSec.OmittedProxyCredentials {
		t.Errorf("unexpected proxy flags (true): %+v", repSec)
	}
	if !slices.Contains(repSec.UnsupportedHeaders, "Host") || !slices.Contains(repSec.UnsupportedHeaders, "Proxy-Authorization") {
		t.Errorf("UnsupportedHeaders (true) = %v, want Host and Proxy-Authorization", repSec.UnsupportedHeaders)
	}

	dl, err := ParseDeepLink(repSec.URL)
	if err != nil {
		t.Fatalf("ParseDeepLink(repSec.URL): %v", err)
	}
	if dl.Headers != "Accept: */*" {
		t.Errorf("round-trip dl.Headers = %q, want %q", dl.Headers, "Accept: */*")
	}
	if !strings.Contains(dl.SensitiveHeaders, "Authorization: Bearer bearer-fixture") ||
		!strings.Contains(dl.SensitiveHeaders, "Cookie: sid=cookie-fixture") {
		t.Errorf("round-trip dl.SensitiveHeaders = %q", dl.SensitiveHeaders)
	}
	if dl.Proxy != "http://puser:ppass@proxy.example.test:8080" {
		t.Errorf("round-trip dl.Proxy = %q", dl.Proxy)
	}
}

func TestInspectConfigDeepLinkReportsIgnoredProxyAndAuthHeaders(t *testing.T) {
	cfg := &Config{
		Title:     "Auth Sub",
		Type:      ConfigTypeRemote,
		RemoteURL: "https://sub.example.test/list.m3u",
		Headers: map[string]string{
			"Authorization": "Bearer cfg-tok",
			"Cookie":        "sid=cfg-cookie",
			"Accept":        "application/json",
		},
	}
	rep, err := InspectConfigDeepLinkWithProxy(cfg, "socks5://u:p@proxy.example.test:1080", true)
	if err != nil {
		t.Fatalf("InspectConfigDeepLinkWithProxy: %v", err)
	}
	if !rep.ProxyIgnoredOnOpen {
		t.Errorf("expected ProxyIgnoredOnOpen=true, got %+v", rep)
	}
	if !slices.Contains(rep.UnsupportedHeaders, "Authorization") || !slices.Contains(rep.UnsupportedHeaders, "Cookie") {
		t.Errorf("expected Authorization & Cookie in UnsupportedHeaders for config link, got %v", rep.UnsupportedHeaders)
	}
}

func TestInspectChannelPlayDeepLinkNormalizesBareHostPortProxies(t *testing.T) {
	cases := []struct {
		name           string
		ch             Channel
		includeSecrets bool
		wantProxy      string
		wantOmitCreds  bool
		wantInvalid    bool
	}{
		{
			name: "bare_http_host_port",
			ch: Channel{
				KeyName:      "HTTP Proxy",
				KeyURL:       "https://stream.example.test/live.m3u8",
				KeyHTTPProxy: "proxy.example:8080",
			},
			wantProxy: "http://proxy.example:8080",
		},
		{
			name: "bare_socks5_host_port",
			ch: Channel{
				KeyName:        "SOCKS5 Proxy",
				KeyURL:         "https://stream.example.test/live.m3u8",
				KeySOCKS5Proxy: "socks.example:1080",
			},
			wantProxy: "socks5://socks.example:1080",
		},
		{
			name: "bare_ipv6_socks5_host_port",
			ch: Channel{
				KeyName:        "IPv6 SOCKS5",
				KeyURL:         "https://stream.example.test/live.m3u8",
				KeySOCKS5Proxy: "[::1]:1080",
			},
			wantProxy: "socks5://[::1]:1080",
		},
		{
			name: "bare_http_with_creds_omitted_by_default",
			ch: Channel{
				KeyName:      "Auth HTTP Proxy",
				KeyURL:       "https://stream.example.test/live.m3u8",
				KeyHTTPProxy: "puser:ppass@proxy.example:8080",
			},
			includeSecrets: false,
			wantProxy:      "http://proxy.example:8080",
			wantOmitCreds:  true,
		},
		{
			name: "bare_http_with_creds_included_on_opt_in",
			ch: Channel{
				KeyName:      "Auth HTTP Proxy OptIn",
				KeyURL:       "https://stream.example.test/live.m3u8",
				KeyHTTPProxy: "puser:ppass@proxy.example:8080",
			},
			includeSecrets: true,
			wantProxy:      "http://puser:ppass@proxy.example:8080",
		},
		{
			name: "bare_socks5_missing_port_rejected",
			ch: Channel{
				KeyName:        "Bad SOCKS5",
				KeyURL:         "https://stream.example.test/live.m3u8",
				KeySOCKS5Proxy: "socks.example",
			},
			wantInvalid: true,
		},
		{
			name: "mismatched_scheme_in_socks5_field_rejected",
			ch: Channel{
				KeyName:        "Mismatched SOCKS5",
				KeyURL:         "https://stream.example.test/live.m3u8",
				KeySOCKS5Proxy: "http://proxy.example:8080",
			},
			wantInvalid: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep, err := InspectChannelPlayDeepLink(tc.ch, tc.includeSecrets)
			if err != nil {
				t.Fatalf("InspectChannelPlayDeepLink: %v", err)
			}
			if rep.InvalidProxyOmitted != tc.wantInvalid {
				t.Fatalf("InvalidProxyOmitted = %v, want %v (report=%+v)", rep.InvalidProxyOmitted, tc.wantInvalid, rep)
			}
			if rep.OmittedProxyCredentials != tc.wantOmitCreds {
				t.Fatalf("OmittedProxyCredentials = %v, want %v (report=%+v)", rep.OmittedProxyCredentials, tc.wantOmitCreds, rep)
			}
			dl, err := ParseDeepLink(rep.URL)
			if err != nil {
				t.Fatalf("ParseDeepLink(%q): %v", rep.URL, err)
			}
			if tc.wantInvalid {
				if dl.Proxy != "" || rep.ProxyConfirmation {
					t.Fatalf("invalid proxy should be omitted: dl.Proxy=%q ProxyConfirmation=%v", dl.Proxy, rep.ProxyConfirmation)
				}
				return
			}
			if !rep.ProxyConfirmation || dl.Proxy != tc.wantProxy {
				t.Fatalf("proxy round-trip = %q (ProxyConfirmation=%v), want %q (true)", dl.Proxy, rep.ProxyConfirmation, tc.wantProxy)
			}
		})
	}

	if !ShareProxyHasEmbeddedSecrets("HTTP", "puser:ppass@proxy.example:8080") {
		t.Error("ShareProxyHasEmbeddedSecrets(HTTP, bare userinfo) = false, want true")
	}
	if !ShareProxyHasEmbeddedSecrets("SOCKS5", "puser:ppass@socks.example:1080") {
		t.Error("ShareProxyHasEmbeddedSecrets(SOCKS5, bare userinfo) = false, want true")
	}
	if ShareProxyHasEmbeddedSecrets("HTTP", "proxy.example:8080") {
		t.Error("ShareProxyHasEmbeddedSecrets(HTTP, no userinfo) = true, want false")
	}
}

func TestInspectChannelPlayDeepLinkAcceptsEqualsHeaderAssignments(t *testing.T) {
	ch := Channel{
		KeyName: "Equals Auth Stream",
		KeyURL:  "https://stream.example.test/live.m3u8",
		KeyHTTPHeader: strings.Join([]string{
			"Authorization=Bearer secret-token",
			"Cookie=sid=123; theme=dark",
			"Accept=*/*",
		}, "\n"),
	}

	if !ShareHeaderBlockHasSensitiveHeaders(ch[KeyHTTPHeader]) {
		t.Fatal("ShareHeaderBlockHasSensitiveHeaders = false, want true for Authorization=/Cookie=")
	}

	// Default (includeSecrets=false): omits Authorization & Cookie without failing.
	rep, err := InspectChannelPlayDeepLink(ch, false)
	if err != nil {
		t.Fatalf("InspectChannelPlayDeepLink(false): %v", err)
	}
	for _, secret := range []string{"secret-token", "sid=123", "theme=dark"} {
		if strings.Contains(rep.URL, secret) {
			t.Errorf("default share URL leaked %q: %q", secret, rep.URL)
		}
	}
	if !slices.Contains(rep.OmittedHeaders, "Authorization") || !slices.Contains(rep.OmittedHeaders, "Cookie") {
		t.Errorf("OmittedHeaders = %v, want Authorization and Cookie", rep.OmittedHeaders)
	}

	// Opt-in (includeSecrets=true): normalizes "=" assignments into canonical
	// "Name: Value" headers, preserves "=" and ";" inside Cookie, and surfaces
	// recipient confirmation.
	repSec, err := InspectChannelPlayDeepLink(ch, true)
	if err != nil {
		t.Fatalf("InspectChannelPlayDeepLink(true): %v", err)
	}
	if !slices.Contains(repSec.ConfirmationHeaders, "Authorization") || !slices.Contains(repSec.ConfirmationHeaders, "Cookie") {
		t.Errorf("ConfirmationHeaders = %v, want Authorization and Cookie", repSec.ConfirmationHeaders)
	}
	dl, err := ParseDeepLink(repSec.URL)
	if err != nil {
		t.Fatalf("ParseDeepLink(repSec.URL): %v", err)
	}
	if dl.Headers != "Accept: */*" {
		t.Errorf("dl.Headers = %q, want %q", dl.Headers, "Accept: */*")
	}
	if !strings.Contains(dl.SensitiveHeaders, "Authorization: Bearer secret-token") {
		t.Errorf("dl.SensitiveHeaders missing canonical Authorization: %q", dl.SensitiveHeaders)
	}
	if !strings.Contains(dl.SensitiveHeaders, "Cookie: sid=123; theme=dark") {
		t.Errorf("dl.SensitiveHeaders mangled Cookie value: %q", dl.SensitiveHeaders)
	}
}

func TestInspectChannelPlayDeepLinkAcceptsTabAfterEqualsHeader(t *testing.T) {
	ch := Channel{
		KeyName: "Tab Equals Auth Stream",
		KeyURL:  "https://stream.example.test/live.m3u8",
		KeyHTTPHeader: strings.Join([]string{
			"Authorization=\tBearer tok",
			"Cookie=\tsid=1",
		}, "\n"),
	}
	if !ShareHeaderBlockHasSensitiveHeaders(ch[KeyHTTPHeader]) {
		t.Fatal("ShareHeaderBlockHasSensitiveHeaders = false, want true")
	}
	rep, err := InspectChannelPlayDeepLink(ch, true)
	if err != nil {
		t.Fatalf("InspectChannelPlayDeepLink(true): %v", err)
	}
	if !slices.Contains(rep.ConfirmationHeaders, "Authorization") || !slices.Contains(rep.ConfirmationHeaders, "Cookie") {
		t.Fatalf("ConfirmationHeaders = %v, want Authorization and Cookie", rep.ConfirmationHeaders)
	}
	dl, err := ParseDeepLink(rep.URL)
	if err != nil {
		t.Fatalf("ParseDeepLink(%q): %v", rep.URL, err)
	}
	if !strings.Contains(dl.SensitiveHeaders, "Authorization: Bearer tok") {
		t.Errorf("dl.SensitiveHeaders missing trimmed Authorization: %q", dl.SensitiveHeaders)
	}
	if !strings.Contains(dl.SensitiveHeaders, "Cookie: sid=1") {
		t.Errorf("dl.SensitiveHeaders missing trimmed Cookie: %q", dl.SensitiveHeaders)
	}

	// Control bytes other than separator tabs/newlines (and internal tabs) remain rejected.
	for _, bad := range []string{"Authorization=\tBearer\rtok", "Authorization=\tBearer\x00tok", "Authorization=\tBearer\ttok"} {
		badCh := Channel{KeyName: "Bad", KeyURL: "https://stream.example.test/live.m3u8", KeyHTTPHeader: bad}
		if _, err := InspectChannelPlayDeepLink(badCh, true); err == nil {
			t.Errorf("expected error for disallowed control byte in %q", bad)
		}
	}
}
