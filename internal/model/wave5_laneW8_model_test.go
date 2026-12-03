package model

import "testing"

// TestWave5UserProxyURLStringKeepsScheme covers Audit D #5: URLString used to collapse
// SOCKS5H to socks5, HTTPS to http, and emit a scheme-only "http://" for an empty host.
func TestWave5UserProxyURLStringKeepsScheme(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    UserProxy
		want string
	}{
		{"http", UserProxy{Type: "HTTP", Host: "127.0.0.1", Port: "8080"}, "http://127.0.0.1:8080"},
		{"https", UserProxy{Type: "HTTPS", Host: "secure.example", Port: "443"}, "https://secure.example:443"},
		{"socks5", UserProxy{Type: "SOCKS5", Host: "proxy.example", Port: "1080"}, "socks5://proxy.example:1080"},
		{"socks5h", UserProxy{Type: "SOCKS5H", Host: "proxy.example", Port: "1080"}, "socks5h://proxy.example:1080"},
		{"lower-case type", UserProxy{Type: "socks5h", Host: "proxy.example", Port: "1080"}, "socks5h://proxy.example:1080"},
		{"credentials", UserProxy{Type: "HTTPS", Host: "proxy.example", Port: "8443", Username: "u", Password: "p"}, "https://u:p@proxy.example:8443"},
		{"empty host", UserProxy{Type: "HTTP"}, ""},
		{"empty host keeps no credentials", UserProxy{Type: "SOCKS5", Username: "u", Password: "p"}, ""},
		// A stored canonical zone is escaped exactly once by url.URL.String().
		{"canonical ipv6 zone", UserProxy{Type: "HTTP", Host: "fe80::1%251", Port: "8080"}, "http://[fe80::1%25251]:8080"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.URLString(); got != tc.want {
				t.Fatalf("URLString() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestWave5UserProxyDisplayNameOmitsEmptyPort covers the trailing colon DisplayName added when
// a proxy had no port: net.JoinHostPort always emits the separator.
func TestWave5UserProxyDisplayNameOmitsEmptyPort(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    UserProxy
		want string
	}{
		{"name wins", UserProxy{Name: " 家庭代理 ", Type: "HTTP", Host: "127.0.0.1", Port: "1"}, "家庭代理"},
		{"host only", UserProxy{Type: "HTTP", Host: "127.0.0.1"}, "HTTP 127.0.0.1"},
		{"host and port", UserProxy{Type: "socks5", Host: "127.0.0.1", Port: "7890"}, "SOCKS5 127.0.0.1:7890"},
		{"bracketed ipv6 no port", UserProxy{Type: "HTTP", Host: "[::1]"}, "HTTP ::1"},
		{"bracketed ipv6 with port", UserProxy{Type: "HTTP", Host: "[::1]", Port: "8080"}, "HTTP [::1]:8080"},
		{"empty", UserProxy{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.DisplayName(); got != tc.want {
				t.Fatalf("DisplayName() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestWave5RequestHeaderIdentityKeepsExplicitEmptyAssignment covers Audit O #7: both spellings
// of an empty header assignment are explicit clears in source.ParseCustomHeaders, so a channel
// that clears an inherited header must not share its identity with one that inherits it.
func TestWave5RequestHeaderIdentityKeepsExplicitEmptyAssignment(t *testing.T) {
	base := Channel{KeyName: "News", KeyURL: "https://example.com/news"}
	withHeader := func(raw string) Channel {
		ch := base.Clone()
		ch[KeyHTTPHeader] = raw
		return ch
	}
	absent := base.Clone()
	emptyColon := withHeader("X-Token:")
	emptyEquals := withHeader("X-Token=")
	withValue := withHeader("X-Token=abc")

	if got := absent.RequestHeaderIdentity(); got != "" {
		t.Fatalf("absent identity = %q, want empty", got)
	}
	if got := emptyColon.RequestHeaderIdentity(); got != "hdr:x-token: " {
		t.Fatalf("colon clear identity = %q", got)
	}
	if got := emptyEquals.RequestHeaderIdentity(); got != "hdr:x-token: " {
		t.Fatalf("equals clear identity = %q", got)
	}
	if got := withValue.RequestHeaderIdentity(); got != "hdr:x-token: abc" {
		t.Fatalf("value identity = %q", got)
	}
	identities := map[string]string{
		"absent": absent.RequestHeaderIdentity(),
		"colon":  emptyColon.RequestHeaderIdentity(),
		"equals": emptyEquals.RequestHeaderIdentity(),
		"value":  withValue.RequestHeaderIdentity(),
	}
	if identities["absent"] == identities["equals"] {
		t.Fatal("an explicit empty assignment collides with an absent header")
	}
	if identities["equals"] != identities["colon"] {
		t.Fatal("the two explicit-clear spellings fingerprint differently")
	}
	if identities["value"] == identities["equals"] {
		t.Fatal("an empty assignment collides with a real header value")
	}
	if absent.Key() == emptyEquals.Key() || emptyEquals.Key() == withValue.Key() {
		t.Fatal("channels with different effective headers share a channel key")
	}
}

// TestWave5RequestHeaderIdentityPreservesEmptyContinuationDelimiter verifies that a
// continuation after an empty assignment ("X-Token=;flag") keeps its leading "; "
// delimiter just like m3u.ParseCustomHeaders, instead of collapsing into "X-Token=flag".
func TestWave5RequestHeaderIdentityPreservesEmptyContinuationDelimiter(t *testing.T) {
	base := Channel{KeyName: "News", KeyURL: "https://example.com/news"}
	withHeader := func(raw string) Channel {
		ch := base.Clone()
		ch[KeyHTTPHeader] = raw
		return ch
	}
	emptyCont := withHeader("X-Token=;flag")
	plainVal := withHeader("X-Token=flag")
	multiCont := withHeader("X-Token=;flag1;flag2")
	nonEmptyCont := withHeader("X-Token=a;flag")
	wholeLineEmpty := withHeader("Cookie=;a=1")
	wholeLinePlain := withHeader("Cookie=a=1")

	if got := emptyCont.RequestHeaderIdentity(); got != "hdr:x-token: ; flag" {
		t.Fatalf("X-Token=;flag identity = %q, want %q", got, "hdr:x-token: ; flag")
	}
	if got := plainVal.RequestHeaderIdentity(); got != "hdr:x-token: flag" {
		t.Fatalf("X-Token=flag identity = %q, want %q", got, "hdr:x-token: flag")
	}
	if got := multiCont.RequestHeaderIdentity(); got != "hdr:x-token: ; flag1; flag2" {
		t.Fatalf("X-Token=;flag1;flag2 identity = %q, want %q", got, "hdr:x-token: ; flag1; flag2")
	}
	if got := nonEmptyCont.RequestHeaderIdentity(); got != "hdr:x-token: a; flag" {
		t.Fatalf("X-Token=a;flag identity = %q, want %q", got, "hdr:x-token: a; flag")
	}
	if emptyCont.RequestHeaderIdentity() == plainVal.RequestHeaderIdentity() {
		t.Fatal("X-Token=;flag collapsed with X-Token=flag")
	}
	if emptyCont.Key() == plainVal.Key() {
		t.Fatal("X-Token=;flag and X-Token=flag produced the same channel key")
	}
	// Whole-line semicolon headers (Cookie) drop an empty prefix before rest in ParseCustomHeaders.
	if wholeLineEmpty.RequestHeaderIdentity() != wholeLinePlain.RequestHeaderIdentity() {
		t.Fatalf("Cookie=;a=1 (%q) != Cookie=a=1 (%q)", wholeLineEmpty.RequestHeaderIdentity(), wholeLinePlain.RequestHeaderIdentity())
	}
}
