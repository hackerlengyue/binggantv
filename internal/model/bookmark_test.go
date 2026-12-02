package model

import (
	"errors"
	"strings"
	"testing"
)

// A failed parse must not echo the input: *url.Error quotes the raw URL, which
// can contain plaintext user:password credentials.
func TestValidateBookmarkURLErrorDoesNotLeakCredentials(t *testing.T) {
	const password = "s3cr3t-pass"
	_, err := ValidateBookmarkURL("https://alice:" + password + "@example.com/%zz")
	if err == nil {
		t.Fatal("ValidateBookmarkURL accepted a URL with an invalid escape")
	}
	for _, leak := range []string{password, "alice", "%zz"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("error %q leaks input fragment %q", err.Error(), leak)
		}
	}
}

func TestValidateBookmarkURLRejectsInvalidPorts(t *testing.T) {
	for _, raw := range []string{
		"https://example.com:0/",
		"https://example.com:00000/",
		"https://example.com:65536/",
		"https://example.com:99999/",
		"https://example.com:/",
	} {
		if _, err := ValidateBookmarkURL(raw); err == nil {
			t.Errorf("ValidateBookmarkURL(%q) accepted an invalid port", raw)
		} else if !strings.Contains(err.Error(), "端口") {
			t.Errorf("ValidateBookmarkURL(%q) failed for the wrong reason: %v", raw, err)
		}
	}
}

func TestValidateBookmarkURLAcceptsValidPortsAndIPv6ZoneCase(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{"https://example.com:8443/live", "https://example.com:8443/live"},
		{"https://example.com:1/", "https://example.com:1/"},
		{"https://example.com:65535/", "https://example.com:65535/"},
		{"https://example.com:443/live", "https://example.com/live"},
		{"http://example.com:80/live", "http://example.com/live"},
		// RFC 6874 zone identifiers are interface names and must keep their case.
		{"HTTPS://[FE80::1%25En0]:443/live", "https://[fe80::1%25En0]/live"},
		{"HTTPS://[FE80::1%25En0]:8443/live", "https://[fe80::1%25En0]:8443/live"},
	}
	for _, tt := range tests {
		got, err := ValidateBookmarkURL(tt.raw)
		if err != nil {
			t.Errorf("ValidateBookmarkURL(%q) returned error: %v", tt.raw, err)
			continue
		}
		if got != tt.want {
			t.Errorf("ValidateBookmarkURL(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

// Go accepts raw non-ASCII bytes in an IPv6 zone identifier, but u.String()
// escapes them into a form its own zone decoder rejects. Such a URL must be
// refused up front instead of being stored and failing to load later.
func TestValidateBookmarkURLRejectsNonASCIIIPv6Zone(t *testing.T) {
	for _, raw := range []string{
		"https://[FE80::1%25Ä]/",
		"https://[FE80::1%25Ä]:8443/live",
		"https://[FE80::1%25En0Ä]/",
		"https://[fe80::1%25%C3%84]/",
	} {
		_, err := ValidateBookmarkURL(raw)
		if err == nil {
			t.Errorf("ValidateBookmarkURL(%q) accepted a non-ASCII IPv6 zone", raw)
			continue
		}
		if !errors.Is(err, errBookmarkURLMalformed) {
			t.Errorf("ValidateBookmarkURL(%q) = %v, want %v", raw, err, errBookmarkURLMalformed)
		}
	}
}

// Every accepted canonical URL must survive a second validation unchanged, or
// the next load from storage or a backup would fail or rewrite it.
func TestValidateBookmarkURLCanonicalFormRoundTrips(t *testing.T) {
	for _, raw := range []string{
		"https://example.com/live?x=1#frag",
		"HTTPS://Example.COM:443/live",
		"https://[FE80::1%25En0]:443/live",
		"https://[FE80::1%25En0]:8443/live",
		"https://[FE80::1%25En0]/",
		"https://ABC%25DEF.Example/",
		"https://例子.测试/直播",
		"http://Example.COM:80/a/b?c=d#e",
	} {
		first, err := ValidateBookmarkURL(raw)
		if err != nil {
			t.Errorf("ValidateBookmarkURL(%q) returned error: %v", raw, err)
			continue
		}
		second, err := ValidateBookmarkURL(first)
		if err != nil {
			t.Errorf("canonical URL %q (from %q) failed revalidation: %v", first, raw, err)
			continue
		}
		if second != first {
			t.Errorf("canonical form of %q is unstable: first %q, second %q", raw, first, second)
		}
	}
}

// A percent sign in a regular hostname is an ordinary host byte, not an IPv6
// zone separator, so the whole host must be lowercased.
func TestValidateBookmarkURLLowercasesPercentInRegularHost(t *testing.T) {
	got, err := ValidateBookmarkURL("https://ABC%25DEF.Example/")
	if err != nil {
		t.Fatalf("ValidateBookmarkURL returned error: %v", err)
	}
	if want := "https://abc%25def.example/"; got != want {
		t.Errorf("ValidateBookmarkURL = %q, want %q", got, want)
	}
}

// Dropping an empty fragment must not leave trailing whitespace that a second
// ValidateBookmarkURL call would trim and silently rewrite.
func TestValidateBookmarkURLRejectsNonIdempotentTrailingSpace(t *testing.T) {
	for _, raw := range []string{
		"https://example.com/?q=a #",
		"https://example.com/?q=a\u00a0#",
	} {
		_, err := ValidateBookmarkURL(raw)
		if !errors.Is(err, errBookmarkURLMalformed) {
			t.Errorf("ValidateBookmarkURL(%q) = %v, want %v", raw, err, errBookmarkURLMalformed)
		}
	}
	got, err := ValidateBookmarkURL("https://example.com/?q=a%20#")
	if err != nil {
		t.Fatalf("percent-encoded trailing space rejected: %v", err)
	}
	if second, err := ValidateBookmarkURL(got); err != nil || second != got {
		t.Fatalf("percent-encoded canonical URL failed idempotence: first=%q second=%q err=%v", got, second, err)
	}
}
