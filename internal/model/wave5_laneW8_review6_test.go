package model

import "testing"

// TestWave5Review6HeaderIdentityUsesASCIIHeaderTrim covers Review #6 finding 7. The request
// parser trims only ASCII space and tab from a header assignment, so a non-ASCII space such as
// NBSP survives into the value actually sent. The current fingerprint used
// strings.TrimSpace, which turned "X-Token= " into the same empty clear as "X-Token:"
// and collapsed two different requests onto one channel key. The legacy fingerprint must keep
// the historical TrimSpace behavior so the store's one-time key migration still finds keys
// written by older builds.
func TestWave5Review6HeaderIdentityUsesASCIIHeaderTrim(t *testing.T) {
	base := Channel{KeyName: "News", KeyURL: "https://review6.example/live.m3u8"}
	withHeader := func(raw string) Channel {
		ch := base.Clone()
		ch[KeyHTTPHeader] = raw
		return ch
	}
	colon := withHeader("X-Token:")
	nbspEquals := withHeader("X-Token= ")

	if got := nbspEquals.RequestHeaderIdentity(); got != "hdr:x-token:  " {
		t.Fatalf("NBSP value identity = %q, want the NBSP preserved", got)
	}
	if colon.RequestHeaderIdentity() == nbspEquals.RequestHeaderIdentity() {
		t.Fatalf("current fingerprint trimmed the NBSP: both routes = %q", colon.RequestHeaderIdentity())
	}
	if colon.Key() == nbspEquals.Key() {
		t.Fatal("channels with different request headers share a channel key")
	}
	// The legacy calculation deliberately keeps the pre-upgrade TrimSpace semantics, so the
	// migration can still recognize the identities older builds wrote.
	if colon.LegacyRequestHeaderIdentity() == nbspEquals.LegacyRequestHeaderIdentity() {
		t.Fatalf("legacy fingerprint changed: both routes = %q", colon.LegacyRequestHeaderIdentity())
	}

	// ASCII padding is still insignificant, exactly like the request parser.
	padded := withHeader(" \t X-Token = abc \t ")
	if got := padded.RequestHeaderIdentity(); got != "hdr:x-token: abc" {
		t.Fatalf("padded identity = %q, want ASCII padding trimmed", got)
	}
}
