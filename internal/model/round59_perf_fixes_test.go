package model

import "testing"

// TestRound59RequestHeaderIdentityExplicitClear pins the colon-syntax explicit clear: a
// "Name:" line with no value suppresses a header the channel would otherwise inherit, so it
// must fingerprint differently from a channel with no assignment at all. The "Name=" spelling
// stays noise when nothing was assigned before it (see the X-Empty assertions in the round 55
// and round 58 suites).
func TestRound59RequestHeaderIdentityExplicitClear(t *testing.T) {
	cleared := Channel{KeyHTTPHeader: "Cookie:"}
	absent := Channel{}
	equalsSpelling := Channel{KeyHTTPHeader: "Cookie="}
	withValue := Channel{KeyHTTPHeader: "Cookie: session=abc"}

	clearedID := cleared.RequestHeaderIdentity()
	if clearedID != "hdr:cookie: " {
		t.Fatalf("explicit Cookie clear identity = %q, want %q", clearedID, "hdr:cookie: ")
	}
	if got := absent.RequestHeaderIdentity(); got != "" {
		t.Fatalf("headerless identity = %q, want empty", got)
	}
	// "Cookie=" is not an explicit clear: no value and no earlier assignment means noise.
	if got := equalsSpelling.RequestHeaderIdentity(); got != "" {
		t.Fatalf("Cookie= identity = %q, want empty", got)
	}
	if clearedID == withValue.RequestHeaderIdentity() {
		t.Fatalf("explicit clear collides with a concrete value: %q", clearedID)
	}
	if clearedID == absent.RequestHeaderIdentity() {
		t.Fatalf("explicit clear collides with an absent header: %q", clearedID)
	}

	// Clears work for every header, not just Cookie/User-Agent, and survive next to values.
	if got, want := (Channel{KeyHTTPHeader: "X-Route: a\nAuthorization:"}).RequestHeaderIdentity(),
		"hdr:authorization: \nx-route: a"; got != want {
		t.Fatalf("mixed clear identity = %q, want %q", got, want)
	}
	// A later clear wins over an earlier value; a later value wins over a clear.
	if got := (Channel{KeyHTTPHeader: "Cookie: session=abc\nCookie:"}).RequestHeaderIdentity(); got != clearedID {
		t.Fatalf("clear after value identity = %q, want %q", got, clearedID)
	}
	if got := (Channel{KeyHTTPHeader: "Cookie:\nCookie: session=abc"}).RequestHeaderIdentity(); got != withValue.RequestHeaderIdentity() {
		t.Fatalf("value after clear identity = %q, want %q", got, withValue.RequestHeaderIdentity())
	}
}

// TestRound59RequestHeaderIdentityExplicitClearChangesKey proves the dedup key itself now
// separates a channel that inherits a source-level header from one that clears it — the
// collision that let favorites toggle and the startup migration merge distinct channels.
func TestRound59RequestHeaderIdentityExplicitClearChangesKey(t *testing.T) {
	base := Channel{KeyName: "新闻频道", KeyURL: "http://example.com/live.m3u8"}
	inherits := base.Clone()
	clears := base.Clone()
	clears[KeyHTTPHeader] = "Cookie:"
	clearsUA := base.Clone()
	clearsUA[KeyHTTPHeader] = "User-Agent:"
	clearsAuth := base.Clone()
	clearsAuth[KeyHTTPHeader] = "Authorization:"
	replaced := base.Clone()
	replaced[KeyHTTPHeader] = "Cookie: session=abc"

	keys := map[string]string{}
	for name, ch := range map[string]Channel{
		"inherits": inherits,
		"clears":   clears,
		"clearsUA": clearsUA,
		"clearsAu": clearsAuth,
		"replaced": replaced,
	} {
		key := ch.Key()
		if prev, dup := keys[key]; dup {
			t.Fatalf("%s and %s share dedup key %q", name, prev, key)
		}
		keys[key] = name
	}

	// The clear-bearing key is stable across RecomputeKey/EnsureKey round trips.
	cp := clears.Clone()
	if got := cp.RecomputeKey(); got != clears.Key() {
		t.Fatalf("RecomputeKey = %q, want %q", got, clears.Key())
	}
	if cp[KeyChannelKey] != clears.Key() {
		t.Fatalf("embedded key = %q, want %q", cp[KeyChannelKey], clears.Key())
	}
	if cp.Key() != clears.Key() {
		t.Fatalf("key changed after recompute: %q != %q", cp.Key(), clears.Key())
	}
}
