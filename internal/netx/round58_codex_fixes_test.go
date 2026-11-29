package netx

import (
	"context"
	"math"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// Round 58 Codex sign-off fixes: late throughput observations must not reset
// valid sample history, and DNS hostname normalization must preserve the FQDN
// root dot so lookups and cache entries stay distinct.

// TestRound58CodexLateObservationKeepsHistory reproduces the out-of-order
// observation defect: t=2s/1000 bytes is recorded, then a late t=1s/200 bytes
// reading arrives. The late reading is older than the baseline and carries a
// smaller counter, which used to be misread as a stream restart and wiped the
// valid history.
func TestRound58CodexLateObservationKeepsHistory(t *testing.T) {
	s := NewSpeedSampler(time.Minute, 16)
	base := time.Now().Add(-10 * time.Second)

	s.RecordTotal(0, base)                       // baseline at t=0
	s.RecordTotal(1000, base.Add(2*time.Second)) // 1000 B over 2 s
	if len(s.samples) != 1 {
		t.Fatalf("samples after first interval = %d, want 1", len(s.samples))
	}

	// Late observation with an older timestamp AND a smaller counter: it must
	// be dropped without touching the baseline or the history.
	s.RecordTotal(200, base.Add(time.Second))
	if len(s.samples) != 1 {
		t.Fatalf("late observation reset the history: samples = %d, want 1", len(s.samples))
	}
	s.mu.Lock()
	gotTotal, gotAt := s.lastTotal, s.lastAt
	s.mu.Unlock()
	if gotTotal != 1000 || !gotAt.Equal(base.Add(2*time.Second)) {
		t.Fatalf("late observation moved the baseline: total=%d at=%v, want 1000 at %v",
			gotTotal, gotAt, base.Add(2*time.Second))
	}

	// An observation with the same timestamp is equally stale, even with a
	// bigger counter.
	s.RecordTotal(5000, base.Add(2*time.Second))
	if len(s.samples) != 1 {
		t.Fatalf("duplicate-timestamp observation changed history: samples = %d, want 1", len(s.samples))
	}

	// The next in-order observation measures the delta from the last valid
	// baseline (1600-1000 over 1 s), not from the discarded late reading.
	s.RecordTotal(1600, base.Add(3*time.Second))
	if got, want := s.BytesPerSecond(), 1600.0/3.0; math.Abs(got-want) > 1e-9 {
		t.Fatalf("BytesPerSecond() = %v, want %v (1000+600 bytes over 3 s)", got, want)
	}

	// A late reading whose counter is larger must also be discarded rather than
	// folded into the next delta.
	s.RecordTotal(9000, base.Add(2500*time.Millisecond))
	s.RecordTotal(2000, base.Add(4*time.Second)) // 400 B over 1 s
	if got, want := s.BytesPerSecond(), 2000.0/4.0; math.Abs(got-want) > 1e-9 {
		t.Fatalf("BytesPerSecond() after large late reading = %v, want %v", got, want)
	}
	if len(s.samples) != 3 {
		t.Fatalf("samples = %d, want 3 (late readings must not append)", len(s.samples))
	}
}

// TestRound58CodexCounterResetStillWorks guards the behavior the reordering
// must preserve: a live timestamp with a smaller counter is still a restart.
func TestRound58CodexCounterResetStillWorks(t *testing.T) {
	s := NewSpeedSampler(time.Minute, 16)
	base := time.Now()
	s.RecordTotal(10_000, base)
	s.RecordTotal(11_000, base.Add(time.Second))
	if got := s.BytesPerSecond(); math.Abs(got-1000) > 1e-9 {
		t.Fatalf("BytesPerSecond() = %v, want 1000", got)
	}
	s.RecordTotal(5, base.Add(2*time.Second))
	if len(s.samples) != 0 {
		t.Fatalf("counter reset left %d samples behind, want 0", len(s.samples))
	}
	s.RecordTotal(505, base.Add(3*time.Second))
	if got := s.BytesPerSecond(); math.Abs(got-500) > 1e-9 {
		t.Fatalf("BytesPerSecond() after reset = %v, want 500", got)
	}
}

// TestRound58CodexIPv6TrailingDotPreserved verifies "example.com." keeps its
// root dot in the DNS query and in the cache key, staying distinct from the
// relative name "example.com".
func TestRound58CodexIPv6TrailingDotPreserved(t *testing.T) {
	var mu sync.Mutex
	var hosts []string
	d := NewIPv6Detector()
	d.lookupIPFn = func(_ context.Context, host string) ([]netip.Addr, error) {
		mu.Lock()
		hosts = append(hosts, host)
		mu.Unlock()
		return []netip.Addr{netip.MustParseAddr("2001:db8::7")}, nil
	}
	ctx := context.Background()

	if !d.HasIPv6(ctx, "https://Example.COM./live.m3u8") {
		t.Fatal("AAAA answer for the FQDN form was ignored")
	}
	mu.Lock()
	gotHost := hosts[len(hosts)-1]
	mu.Unlock()
	if gotHost != "example.com." {
		t.Fatalf("DNS query host = %q, want the root dot preserved as %q", gotHost, "example.com.")
	}

	// The FQDN entry must not answer for the relative spelling.
	if _, known := d.CachedHasIPv6("https://example.com/live.m3u8"); known {
		t.Fatal("relative example.com shared the FQDN cache entry")
	}
	if !d.HasIPv6(ctx, "https://EXAMPLE.com:8443/live.m3u8") {
		t.Fatal("relative host lookup failed")
	}
	mu.Lock()
	gotHost = hosts[len(hosts)-1]
	mu.Unlock()
	if gotHost != "example.com" {
		t.Fatalf("DNS query host = %q, want %q", gotHost, "example.com")
	}
	if got := len(hosts); got != 2 {
		t.Fatalf("lookup calls = %d, want 2 (distinct cache keys)", got)
	}

	// Both spellings are cached independently and hit on later reads.
	if has, known := d.CachedHasIPv6("https://Example.COM./other"); !has || !known {
		t.Fatalf("CachedHasIPv6(FQDN) = (%v,%v), want (true,true)", has, known)
	}
	if has, known := d.CachedHasIPv6("https://example.com/other"); !has || !known {
		t.Fatalf("CachedHasIPv6(relative) = (%v,%v), want (true,true)", has, known)
	}

	d.mu.Lock()
	cacheSize := len(d.cache)
	_, fqdnKey := d.cache["example.com."]
	_, relativeKey := d.cache["example.com"]
	d.mu.Unlock()
	if cacheSize != 2 || !fqdnKey || !relativeKey {
		t.Fatalf("cache = %d entries (fqdn=%v relative=%v), want 2 distinct keys", cacheSize, fqdnKey, relativeKey)
	}
}

// TestRound58CodexIPv6NormalizeHost pins the normalization contract directly.
func TestRound58CodexIPv6NormalizeHost(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Example.COM.", "example.com."},
		{"  Example.COM  ", "example.com"},
		{"[Example.COM.]", "example.com."},
		{"[::1]", "::1"},
		{"", ""},
		{"   ", ""},
	}
	for _, tc := range cases {
		if got := ipv6NormalizeHost(tc.in); got != tc.want {
			t.Errorf("ipv6NormalizeHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
