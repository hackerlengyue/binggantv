package model

import (
	"net/url"
	"strings"
	"testing"
)

// TestSecParseDeepLinkErrorHidesCredentials pins P1-1: a malformed deep link must never
// echo itself back through the error. The link below fails url.Parse on the %zz escape and
// carries a password in its userinfo, so any wrapped *url.Error would repeat it verbatim into
// the notice the user sees.
func TestSecParseDeepLinkErrorHidesCredentials(t *testing.T) {
	const raw = "aptv://add/%zz?url=http://alice:TOPSECRET@h/x"
	dl, err := ParseDeepLink(raw)
	if err == nil {
		t.Fatalf("ParseDeepLink(%q) = %+v, want an error", raw, dl)
	}
	if dl != nil {
		t.Errorf("ParseDeepLink returned a result alongside its error: %+v", dl)
	}
	msg := err.Error()
	if strings.Contains(msg, "TOPSECRET") || strings.Contains(msg, "alice") {
		t.Errorf("error leaked deep link credentials: %q", msg)
	}
	if strings.Contains(msg, raw) || strings.Contains(msg, "%zz") {
		t.Errorf("error echoed the raw deep link: %q", msg)
	}
	if !strings.Contains(msg, "无效深链地址") {
		t.Errorf("error = %q, want it to still name the invalid deep link", msg)
	}
}

func TestSecParseDeepLinkErrorMessagesAreConstant(t *testing.T) {
	const query = "?token=private-test-value"
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"unknown scheme", "private-test-value://add" + query, "不支持的深链协议"},
		{"missing scheme", "/add" + query, "不支持的深链协议"},
		{"invalid host", "aptv://[example" + query, "无效深链地址：格式错误"},
		{"literal control", "aptv://add\n" + query, "无效深链地址：格式错误"},
		{"invalid query escape", "aptv://add" + query + "&url=%ZZ", "无效深链地址：参数格式错误"},
		{"invalid target path", "aptv://add" + query + "&url=" + url.QueryEscape("https://example.test/%ZZ"), "无效深链地址：目标地址格式错误"},
		{"invalid target query", "aptv://add" + query + "&url=" + url.QueryEscape("https://example.test/?lang=%ZZ"), "无效深链地址：目标地址格式错误"},
		{"missing play address", "aptv://play" + query, "深链缺少播放地址 url"},
		{"missing add address", "aptv://add" + query, "深链缺少目标地址 url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dl, err := ParseDeepLink(tt.raw)
			if dl != nil || err == nil || err.Error() != tt.want {
				t.Fatalf("expected only the constant error %q", tt.want)
			}
		})
	}
}

// TestSecParseDeepLinkDropsForbiddenHeaders pins P1-3: headers arriving from another app are
// filtered at the parser boundary, so a link can neither redirect the request (Host), supply
// its own credentials (Authorization, Cookie, Proxy-Authorization) nor smuggle a second line.
func TestSecParseDeepLinkDropsForbiddenHeaders(t *testing.T) {
	headerBlock := strings.Join([]string{
		"Host: evil.example",
		"AUTHORIZATION: Bearer TOPSECRET",
		"Cookie: sid=TOPSECRET",
		"Proxy-Authorization: Basic TOPSECRET",
		"Content-Length : 1",
		"Transfer-Encoding : chunked",
		"Connection : close",
		"Keep-Alive : timeout=60",
		"Proxy-Connection : close",
		"TE : trailers",
		"Trailer : X-Checksum",
		"Upgrade : websocket",
		"X-Custom: ok",
	}, "\r\n")
	raw := "aptv://play?url=http%3A%2F%2Fx%2Fs.m3u8&headers=" + urlQueryEscape(headerBlock)

	dl, err := ParseDeepLink(raw)
	if err != nil {
		t.Fatalf("ParseDeepLink: %v", err)
	}
	if dl.Headers != "X-Custom: ok" {
		t.Fatalf("headers = %q, want only %q", dl.Headers, "X-Custom: ok")
	}
	for _, leaked := range []string{"TOPSECRET", "evil.example"} {
		if strings.Contains(dl.Headers, leaked) {
			t.Errorf("headers kept forbidden value %q: %q", leaked, dl.Headers)
		}
	}
}

func TestSecParseDeepLinkRejectsHeaderControls(t *testing.T) {
	for _, control := range "\x00\x01\t\n\v\f\r\x1f\x7f" {
		bad := "value" + string(control) + "suffix"
		q := url.Values{
			"url":     {"https://example.test/list.m3u"},
			"ua":      {bad},
			"referer": {bad},
			"headers": {"X-Bad: " + bad + "\n X-Fold: continued\nX-Good: ok"},
		}
		dl, err := ParseDeepLink("aptv://play?" + q.Encode())
		if err != nil {
			t.Fatalf("control %U: %v", control, err)
		}
		// LF separates complete lines of the multiline headers parameter.
		wantHeaders := "X-Good: ok"
		if control == '\n' {
			wantHeaders = "X-Bad: value\n" + wantHeaders
		}
		if dl.UserAgent != "" || dl.Referer != "" || dl.Headers != wantHeaders {
			t.Errorf("control %U: ua=%q referer=%q headers=%q", control, dl.UserAgent, dl.Referer, dl.Headers)
		}
	}
}

func TestSecParseDeepLinkHeaderByteCapIncludesLineBreaks(t *testing.T) {
	const second = "X-B: ok"
	const first = "X-A: "
	fullLine := first + strings.Repeat("a", 4096-len(first)-len(second)-1)
	for _, tt := range []struct {
		name  string
		block string
		want  string
	}{
		{"exact budget", fullLine + "\r\n\r\n" + second, fullLine + "\n" + second},
		{"one byte over", fullLine + "a\n\n" + second, fullLine + "a"},
		{"oversized field", first + strings.Repeat("a", 8192), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dl, err := ParseDeepLink("aptv://play?url=https%3A%2F%2Fexample.test&headers=" + url.QueryEscape(tt.block))
			if err != nil {
				t.Fatal(err)
			}
			if dl.Headers != tt.want {
				t.Fatalf("headers differ from expected output: got %d bytes, want %d", len(dl.Headers), len(tt.want))
			}
		})
	}
}

// TestSecParseDeepLinkDropsInjectedAndOversizedHeaders covers the rest of the header filter:
// an injected second header line lands as its own line and is judged on its own, invalid names
// and values are dropped, and at most 16 lines survive.
func TestSecParseDeepLinkDropsInjectedAndOversizedHeaders(t *testing.T) {
	injected := strings.Join([]string{
		"X-A: 1",
		"Host: evil.example",
		"X B: bad-name",
		"X-C: ok",
	}, "\r\n")
	dl, err := ParseDeepLink("aptv://play?url=http%3A%2F%2Fx&headers=" + urlQueryEscape(injected))
	if err != nil {
		t.Fatalf("ParseDeepLink: %v", err)
	}
	if want := "X-A: 1\nX-C: ok"; dl.Headers != want {
		t.Fatalf("headers = %q, want %q", dl.Headers, want)
	}

	var many strings.Builder
	for i := 0; i < 40; i++ {
		many.WriteString("X-H")
		many.WriteByte(byte('A' + i%26))
		many.WriteString(": v\r\n")
	}
	dl, err = ParseDeepLink("aptv://play?url=http%3A%2F%2Fx&headers=" + urlQueryEscape(many.String()))
	if err != nil {
		t.Fatalf("ParseDeepLink: %v", err)
	}
	if got := len(strings.Split(dl.Headers, "\n")); got != 16 {
		t.Errorf("kept %d header lines, want at most 16: %q", got, dl.Headers)
	}

	// Folded continuation lines are dropped.
	folded := "X-A: 1\r\n Host: evil.example\r\n\tAuthorization: Bearer x"
	dl, err = ParseDeepLink("aptv://play?url=http%3A%2F%2Fx&headers=" + urlQueryEscape(folded))
	if err != nil {
		t.Fatalf("ParseDeepLink: %v", err)
	}
	if dl.Headers != "X-A: 1" {
		t.Errorf("folded headers = %q, want %q", dl.Headers, "X-A: 1")
	}

	// The value sanitizer used for User-Agent and Referer rejects CR/LF/NUL outright.
	for _, bad := range []string{"Agent\r\nHost: evil", "Agent\x00", "Agent\n"} {
		if got := sanitizeDeepLinkHeaderValue(bad); got != "" {
			t.Errorf("sanitizeDeepLinkHeaderValue(%q) = %q, want it cleared", bad, got)
		}
	}
	if got := sanitizeDeepLinkHeaderValue("Agent/1.0"); got != "Agent/1.0" {
		t.Errorf("sanitizeDeepLinkHeaderValue kept nothing from a clean agent: %q", got)
	}
}

// TestSecParseDeepLinkKeepsPlainHeaders guards against over-filtering: ordinary prefill
// headers must still reach the add-config form unchanged.
func TestSecParseDeepLinkKeepsPlainHeaders(t *testing.T) {
	dl, err := ParseDeepLink("aptv://add?url=http%3A%2F%2Fx&ua=Agent%2F1.0&referer=http%3A%2F%2Fr%2F" +
		"&headers=" + urlQueryEscape("X-Custom: ok\r\nAccept-Language: en-US"))
	if err != nil {
		t.Fatalf("ParseDeepLink: %v", err)
	}
	if dl.UserAgent != "Agent/1.0" || dl.Referer != "http://r/" {
		t.Errorf("ua/referer = %q/%q", dl.UserAgent, dl.Referer)
	}
	if want := "X-Custom: ok\nAccept-Language: en-US"; dl.Headers != want {
		t.Errorf("headers = %q, want %q", dl.Headers, want)
	}
}

func TestSecParseDeepLinkRejectsMalformedEndpoints(t *testing.T) {
	badEndpoints := []struct {
		name string
		raw  string
	}{
		{"backslash_authority", `https://trusted.example\@evil.example/list.m3u`},
		{"backslash_path", `https://trusted.example/a\b.m3u`},
		{"unicode_nbsp", "https://example.test/list\u00a0.m3u"},
		{"unicode_ideographic_space", "https://example.test/list\u3000.m3u"},
		{"bracketed_non_ip", "http://[not-an-ip]/list.m3u"},
		{"bracketed_ipv4", "http://[127.0.0.1]:8080/list.m3u"},
		{"encoded_space_ipv6_zone", "http://[fe80::1%25en0%20bad]:8080/list.m3u"},
		{"encoded_nbsp_host", "http://%c2%a0/list.m3u"},
		{"encoded_nel_host", "http://foo%c2%85bar/list.m3u"},
		{"encoded_ideographic_space_host", "http://foo%e3%80%80bar/list.m3u"},
		{"non_ascii_ipv6_zone", "http://[fe80::1%25日本語]:8080/list.m3u"},
	}
	for _, tc := range badEndpoints {
		t.Run("url/"+tc.name, func(t *testing.T) {
			dl, err := ParseDeepLink("aptv://add?url=" + url.QueryEscape(tc.raw))
			if err == nil || dl != nil {
				t.Fatalf("ParseDeepLink accepted bad target url %q: %+v", tc.raw, dl)
			}
		})
		t.Run("optional_epg_and_proxy/"+tc.name, func(t *testing.T) {
			q := url.Values{
				"url":   {"https://example.test/list.m3u"},
				"epg":   {tc.raw},
				"proxy": {tc.raw},
			}
			dl, err := ParseDeepLink("aptv://add?" + q.Encode())
			if err != nil {
				t.Fatalf("ParseDeepLink valid url with bad optional fields: %v", err)
			}
			if dl.EPGURL != "" {
				t.Errorf("bad EPGURL %q was kept as %q", tc.raw, dl.EPGURL)
			}
			if dl.Proxy != "" {
				t.Errorf("bad Proxy %q was kept as %q", tc.raw, dl.Proxy)
			}
		})
	}

	// Valid IPv6 endpoints remain accepted, including uppercase hex and explicit default ports,
	// while preserving the caller's original URL string verbatim.
	q := url.Values{
		"url":   {"https://[2001:DB8::1]:443/list.m3u"},
		"epg":   {"http://[2001:DB8::1]:80/epg.xml"},
		"proxy": {"socks5h://[::1]:1080"},
	}
	dl, err := ParseDeepLink("aptv://add?" + q.Encode())
	if err != nil {
		t.Fatalf("ParseDeepLink valid IPv6 endpoints: %v", err)
	}
	if dl.URL != "https://[2001:DB8::1]:443/list.m3u" || dl.EPGURL != "http://[2001:DB8::1]:80/epg.xml" || dl.Proxy != "socks5h://[::1]:1080" {
		t.Fatalf("valid IPv6 endpoints altered: %+v", dl)
	}
	// Plain lowercase IPv6 with non-default port and default-omitted port also stay accepted.
	q2 := url.Values{
		"url": {"http://[2001:db8::1]:8080/list.m3u"},
		"epg": {"https://[::1]/epg.xml"},
	}
	dl2, err := ParseDeepLink("aptv://add?" + q2.Encode())
	if err != nil {
		t.Fatalf("ParseDeepLink lowercase IPv6 endpoints: %v", err)
	}
	if dl2.URL != "http://[2001:db8::1]:8080/list.m3u" || dl2.EPGURL != "https://[::1]/epg.xml" {
		t.Fatalf("lowercase IPv6 endpoints altered: %+v", dl2)
	}
}

// urlQueryEscape escapes a header block for the headers query parameter the same way a
// browser or another app would percent-encode it.
func urlQueryEscape(s string) string {
	var b strings.Builder
	b.Grow(len(s) * 3)
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			const hex = "0123456789ABCDEF"
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0x0f])
		}
	}
	return b.String()
}
