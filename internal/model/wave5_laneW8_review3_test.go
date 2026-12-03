package model

import "testing"

// TestWave5LegacyRequestHeaderIdentityMatches3625505e covers Review #3 finding 3. The literal
// expected fingerprints below were produced by running the identity function from commit
// 3625505e (git show 3625505e:internal/model/model.go) against the same channels, so the
// one-time store migration can address keys written by that revision.
func TestWave5LegacyRequestHeaderIdentityMatches3625505e(t *testing.T) {
	base := Channel{KeyName: "News", KeyURL: "https://example.com/live.m3u8"}
	with := func(header string) Channel {
		ch := base.Clone()
		ch[KeyHTTPHeader] = header
		return ch
	}
	for _, tc := range []struct {
		name   string
		ch     Channel
		legacy string
	}{
		// 3625505e dropped "X-Token=" (no earlier value), then appended the continuation
		// segment without its "; " separator because the previous value was empty.
		{"empty assignment then continuation", with("X-Token=;flag"), "hdr:x-token: flag"},
		// The empty assignment alone was dropped entirely.
		{"empty assignment only", with("X-Token="), ""},
		// An overriding empty assignment kept the key but emptied it, so the continuation
		// again has no separator.
		{"override then empty continuation", with("X-Token=abc\nX-Token=;flag"), "hdr:x-token: flag"},
		// A non-empty previous value keeps the "; " separator.
		{"value then continuation", with("X-Token=abc;flag"), "hdr:x-token: abc; flag"},
		// A whole-line colon assignment records its value, including a leading semicolon.
		{"colon assignment", with("X-Token:;flag"), "hdr:x-token: ;flag"},
	} {
		if got := tc.ch.LegacyRequestHeaderIdentity(); got != tc.legacy {
			t.Fatalf("%s: LegacyRequestHeaderIdentity() = %q, want %q (3625505e)", tc.name, got, tc.legacy)
		}
	}

	ua := base.Clone()
	ua[KeyHTTPHeader] = "User-Agent="
	ua[KeyHTTPUserAgent] = "Browser/1"
	if got := ua.LegacyRequestHeaderIdentity(); got != "hdr:user-agent: " {
		t.Fatalf("legacy User-Agent clear = %q, want %q", got, "hdr:user-agent: ")
	}
}

// TestWave5LegacyRequestHeaderIdentityDistinguishesPreUpgradeKeys proves the migration
// fingerprint is not equal to the current one for the keys written by 3625505e: if the two
// fingerprints matched, migratePlaybackProgressHeaderKeys would treat the old ID as a live
// current ID and skip the actual pre-upgrade row.
func TestWave5LegacyRequestHeaderIdentityDistinguishesPreUpgradeKeys(t *testing.T) {
	for _, tc := range []struct {
		header string
		legacy string
	}{
		{"X-Token=;flag", "hdr:x-token: flag"},
		{"X-Token=", ""},
		{"X-Token=abc\nX-Token=;flag", "hdr:x-token: flag"},
	} {
		ch := Channel{KeyName: "News", KeyURL: "https://example.com/live.m3u8", KeyHTTPHeader: tc.header}
		legacy := ch.LegacyRequestHeaderIdentity()
		current := ch.RequestHeaderIdentity()
		if legacy != tc.legacy {
			t.Fatalf("header %q: legacy = %q, want %q", tc.header, legacy, tc.legacy)
		}
		if legacy == current {
			t.Fatalf("header %q: legacy %q equals current %q; migration would skip the old key", tc.header, legacy, current)
		}
	}
}
