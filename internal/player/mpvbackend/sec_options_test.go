package mpvbackend

import (
	"strconv"
	"strings"
	"testing"

	"binggantv/internal/player"
)

// TestSecHeaderFieldsDropsHTTPStackOwnedHeaders pins the SecAudit-21 P2
// defense-in-depth rule: headerFields is the last gate before mpv receives
// http-header-fields, so it must drop the headers the HTTP stack owns even when
// it is called directly, without PlanNativeOpenRequest having sanitized the map
// first. A request-framing header such as Content-Length or Host smuggled here
// would let a remote catalog describe the relay's request instead of mpv's, and
// Proxy-Authorization would leak proxy credentials to the origin. Benign
// provider headers must survive untouched.
func TestSecHeaderFieldsDropsHTTPStackOwnedHeaders(t *testing.T) {
	blocked := []string{
		"Host",
		"Proxy-Authorization",
		"Content-Length",
		"Transfer-Encoding",
		"Connection",
		"Upgrade",
		"Keep-Alive",
		"Proxy-Connection",
		"TE",
		"Trailer",
	}
	headers := map[string]string{"X-Token": "keep-me"}
	for _, name := range blocked {
		headers[name] = "leak"
		// The gate is case-insensitive; a lower-cased copy must be dropped too.
		headers[strings.ToLower(name)] = "leak"
	}

	got := headerFields(headers)
	if got != "X-Token: keep-me" {
		t.Fatalf("headerFields() = %q, want only %q", got, "X-Token: keep-me")
	}
	for _, name := range blocked {
		if strings.Contains(strings.ToLower(got), strings.ToLower(name)+":") {
			t.Fatalf("headerFields() leaked %s: %q", name, got)
		}
	}
}

// TestSecHeaderFieldsKeepsDedicatedAndBenignHeaders guards the rule's blast
// radius: User-Agent/Referer stay owned by their dedicated mpv properties, and
// ordinary custom headers are still forwarded.
func TestSecHeaderFieldsKeepsDedicatedAndBenignHeaders(t *testing.T) {
	got := headerFields(map[string]string{
		"User-Agent":    "KankanNative/1.0",
		"Referer":       "https://portal.example/",
		"X-Api-Key":     "provider-key",
		"Authorization": "Bearer demo",
	})
	want := "Authorization: Bearer demo,X-Api-Key: provider-key"
	if got != want {
		t.Fatalf("headerFields() = %q, want %q", got, want)
	}
}

func TestSecHeaderFieldsDropsInvalidValues(t *testing.T) {
	got := headerFields(map[string]string{
		"X-CRLF": "first\r\nsecond",
		"X-NUL":  "first\x00second",
		"X-Keep": "keep-me",
	})
	if got != "X-Keep: keep-me" {
		t.Fatalf("headerFields() = %q, want %q", got, "X-Keep: keep-me")
	}
}

// TestSecMediaOptionsRejectsUnsafeHeaderValues pins the BUG-036 defense in depth:
// User-Agent and Referer travel as dedicated mpv properties, not through
// headerFields, so they had no value check of their own. A provider-scripted UA
// or referrer carrying CR, LF or NUL would inject extra header lines into
// libmpv's request builder. An unusable UA falls back to the neutral default and
// an unusable referrer is omitted (mpv's "no referrer"), matching what
// PlanNativeOpenRequest already refuses upstream.
func TestSecMediaOptionsRejectsUnsafeHeaderValues(t *testing.T) {
	unsafe := []string{
		"VLC/3.0\r\nX-Injected: 1",
		"Mozilla/5.0\nCookie: sid=42",
		"VLC/3.0\x00trailing",
		"\r\nVLC/3.0",
		"VLC/3.0\n",
		"VLC/3.0\v",
		"\fVLC/3.0",
		"VLC/3.0\x7f",
		"\r\n",
		"\x00",
	}
	for _, value := range unsafe {
		t.Run(strconv.Quote(value), func(t *testing.T) {
			values := optionValues(t, mediaOptions(player.BackendOpenRequest{
				URL:       "http://example.test/a.ts",
				UserAgent: value,
				Referer:   value,
			}))
			if got := values["user-agent"]; got != defaultUserAgent {
				t.Errorf("user-agent = %q, want the %q fallback", got, defaultUserAgent)
			}
			if got := values["referrer"]; got != "" {
				t.Errorf("referrer = %q, want it omitted", got)
			}
			for name, got := range values {
				if strings.ContainsAny(got, "\r\n\x00") {
					t.Errorf("option %q = %q still carries a control character", name, got)
				}
			}
		})
	}
}

// TestSecMediaOptionsKeepsValidHeaderValues keeps the rule's blast radius in
// check: ordinary provider UAs and referrers still reach mpv verbatim, trimmed.
func TestSecMediaOptionsKeepsValidHeaderValues(t *testing.T) {
	values := optionValues(t, mediaOptions(player.BackendOpenRequest{
		URL:       "http://example.test/a.ts",
		UserAgent: " KankanNative/1.0 (Windows NT 10.0; Win64; x64) ",
		Referer:   " https://portal.example/live?ch=1 ",
	}))
	if got, want := values["user-agent"], "KankanNative/1.0 (Windows NT 10.0; Win64; x64)"; got != want {
		t.Errorf("user-agent = %q, want %q", got, want)
	}
	if got, want := values["referrer"], "https://portal.example/live?ch=1"; got != want {
		t.Errorf("referrer = %q, want %q", got, want)
	}
}
