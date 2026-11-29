package model

import (
	"testing"
)

// TestRound58RequestHeaderIdentityFastPathZeroAlloc ensures a channel without any header
// fields returns "" without allocating a map.
func TestRound58RequestHeaderIdentityFastPathZeroAlloc(t *testing.T) {
	plain := Channel{KeyName: "n", KeyURL: "http://u/live", KeyGroupTitle: "g"}
	if got := plain.RequestHeaderIdentity(); got != "" {
		t.Fatalf("headerless channel identity = %q, want empty", got)
	}
	var empty Channel
	if got := empty.RequestHeaderIdentity(); got != "" {
		t.Fatalf("empty channel identity = %q, want empty", got)
	}
	var nilChannel Channel
	if got := nilChannel.RequestHeaderIdentity(); got != "" {
		t.Fatalf("nil channel identity = %q, want empty", got)
	}
	allocs := testing.AllocsPerRun(100, func() {
		if plain.RequestHeaderIdentity() != "" {
			panic("headerless channel produced a non-empty identity")
		}
	})
	if allocs != 0 {
		t.Fatalf("headerless RequestHeaderIdentity allocated %v times per call, want 0", allocs)
	}
}

// TestRound58RequestHeaderIdentityExplicitEmptyOverride verifies that a later empty header
// assignment (which overrides the earlier value on the wire) fingerprints differently from
// the value alone and from an absent header, in both colon and semicolon syntaxes.
func TestRound58RequestHeaderIdentityExplicitEmptyOverride(t *testing.T) {
	overridden := Channel{KeyHTTPHeader: "X-Region: foo\nX-Region:"}.RequestHeaderIdentity()
	semicolon := Channel{KeyHTTPHeader: "X-Region=foo;X-Region="}.RequestHeaderIdentity()
	valueOnly := Channel{KeyHTTPHeader: "X-Region: foo"}.RequestHeaderIdentity()
	absent := Channel{KeyName: "n", KeyURL: "http://u"}.RequestHeaderIdentity()

	if overridden == "" {
		t.Fatal("explicit empty override produced an empty identity; the cleared header must be encoded")
	}
	if overridden == valueOnly {
		t.Fatalf("override identity %q collides with the original value identity", overridden)
	}
	if overridden == absent {
		t.Fatalf("override identity %q collides with an absent header", overridden)
	}
	if valueOnly == absent {
		t.Fatalf("value identity %q collides with an absent header", valueOnly)
	}
	if semicolon != overridden {
		t.Fatalf("semicolon override identity = %q, want %q (equivalent spellings)", semicolon, overridden)
	}

	// Repeating the same value is not a clearing override.
	if got := (Channel{KeyHTTPHeader: "X-Region: foo\nX-Region: foo"}).RequestHeaderIdentity(); got != valueOnly {
		t.Fatalf("repeated value identity = %q, want %q", got, valueOnly)
	}
	// An empty assignment with no earlier value still behaves as absent.
	if got := (Channel{KeyHTTPHeader: "X-Empty="}).RequestHeaderIdentity(); got != "" {
		t.Fatalf("lone empty assignment identity = %q, want empty", got)
	}

	// The deduplication keys themselves must stay distinct too.
	base := Channel{KeyName: "N", KeyURL: "http://u/live"}
	a := base.Clone()
	a[KeyHTTPHeader] = "X-Region: foo\nX-Region:"
	b := base.Clone()
	b[KeyHTTPHeader] = "X-Region: foo"
	c := base.Clone()
	keys := map[string]string{}
	for name, ch := range map[string]Channel{"override": a, "value": b, "absent": c} {
		k := ch.Key()
		if prev, dup := keys[k]; dup {
			t.Fatalf("%s and %s share dedup key %q", name, prev, k)
		}
		keys[k] = name
	}
}

// TestRound58NormalizeDefaultsExplicitEmptyHeaderScopedKeys proves NormalizeDefaults assigns
// distinct cached keys for channels differentiated only by an explicit empty override, and
// that the cached key matches a freshly recomputed Key.
func TestRound58NormalizeDefaultsExplicitEmptyHeaderScopedKeys(t *testing.T) {
	cfg := &Config{Channels: []Channel{
		{KeyName: "N", KeyURL: "http://u/live", KeyHTTPHeader: "X-Region: foo\nX-Region:"},
		{KeyName: "N", KeyURL: "http://u/live", KeyHTTPHeader: "X-Region: foo"},
		{KeyName: "N", KeyURL: "http://u/live"},
	}}
	cfg.NormalizeDefaults()

	seen := make(map[string]int, len(cfg.Channels))
	for i, ch := range cfg.Channels {
		stored := ch[KeyChannelKey]
		if stored == "" {
			t.Fatalf("channel %d has no cached key after NormalizeDefaults", i)
		}
		if want := ch.Key(); stored != want {
			t.Fatalf("channel %d cached key = %q, want recomputed %q", i, stored, want)
		}
		if prev, dup := seen[stored]; dup {
			t.Fatalf("channels %d and %d share key %q", prev, i, stored)
		}
		seen[stored] = i
	}
	if cfg.Channels[0].RequestHeaderIdentity() == "" {
		t.Fatal("explicit empty override lost its identity during normalization")
	}
	if len(seen) != 3 {
		t.Fatalf("distinct keys = %d, want 3", len(seen))
	}
}

// TestRound58RequestHeaderIdentityExplicitEmptyUserAgent pins the P2: a channel whose
// http-header contains only "User-Agent:" is not the same request as one with no
// User-Agent at all. The pipeline defaults an absent User-Agent to the configured or
// browser UA, while the explicit empty assignment suppresses the header on the wire, so
// the two must fingerprint (and deduplicate) differently. Every other lone empty
// assignment remains indistinguishable from an absent header, as before.
func TestRound58RequestHeaderIdentityExplicitEmptyUserAgent(t *testing.T) {
	const suppressed = "hdr:user-agent: "
	emptyUA := Channel{KeyHTTPHeader: "User-Agent:"}.RequestHeaderIdentity()
	if emptyUA != suppressed {
		t.Fatalf("explicit empty User-Agent identity = %q, want %q", emptyUA, suppressed)
	}
	absent := Channel{KeyName: "n", KeyURL: "http://u"}.RequestHeaderIdentity()
	if absent != "" {
		t.Fatalf("headerless identity = %q, want empty", absent)
	}

	// Semicolon and lowercase spellings describe the same wire request.
	if got := (Channel{KeyHTTPHeader: "User-Agent="}).RequestHeaderIdentity(); got != emptyUA {
		t.Fatalf("User-Agent= identity = %q, want %q", got, emptyUA)
	}
	if got := (Channel{KeyHTTPHeader: "user-agent:"}).RequestHeaderIdentity(); got != emptyUA {
		t.Fatalf("lowercase user-agent identity = %q, want %q", got, emptyUA)
	}

	// http-user-agent still overrides a non-empty in-header value, but not an
	// explicit empty one: the empty assignment wins on the wire.
	if got := (Channel{KeyHTTPHeader: "User-Agent: HdrUA", KeyHTTPUserAgent: "FieldUA"}).RequestHeaderIdentity(); got != "hdr:user-agent: FieldUA" {
		t.Fatalf("field UA override identity = %q, want %q", got, "hdr:user-agent: FieldUA")
	}
	if got := (Channel{KeyHTTPHeader: "User-Agent:", KeyHTTPUserAgent: "FieldUA"}).RequestHeaderIdentity(); got != suppressed {
		t.Fatalf("field UA over explicit empty identity = %q, want %q", got, suppressed)
	}

	// A lone empty assignment for any other header still means "absent".
	if got := (Channel{KeyHTTPHeader: "X-Empty="}).RequestHeaderIdentity(); got != "" {
		t.Fatalf("lone X-Empty identity = %q, want empty", got)
	}

	// The deduplication keys must stay distinct too.
	base := Channel{KeyName: "N", KeyURL: "http://u/live"}
	suppressedCh := base.Clone()
	suppressedCh[KeyHTTPHeader] = "User-Agent:"
	absentCh := base.Clone()
	if suppressedCh.Key() == absentCh.Key() {
		t.Fatalf("explicit empty and absent User-Agent share dedup key %q", suppressedCh.Key())
	}
	if want := suppressedCh.RequestHeaderIdentity(); want != suppressed {
		t.Fatalf("explicit empty identity before Key = %q, want %q", want, suppressed)
	}
}
