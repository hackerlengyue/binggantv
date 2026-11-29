package netx

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// SpeedSampler
// ---------------------------------------------------------------------------

func TestRound58SpeedSamplerDefaults(t *testing.T) {
	s := NewSpeedSampler(0, 0)
	if s.window != DefaultSpeedWindow {
		t.Fatalf("window = %v, want %v", s.window, DefaultSpeedWindow)
	}
	if s.maxSamples != DefaultSpeedMaxSamples {
		t.Fatalf("maxSamples = %d, want %d", s.maxSamples, DefaultSpeedMaxSamples)
	}

	negative := NewSpeedSampler(-time.Second, -4)
	if negative.window != DefaultSpeedWindow || negative.maxSamples != DefaultSpeedMaxSamples {
		t.Fatalf("negative config did not fall back: window=%v maxSamples=%d", negative.window, negative.maxSamples)
	}

	custom := NewSpeedSampler(2*time.Second, 7)
	if custom.window != 2*time.Second || custom.maxSamples != 7 {
		t.Fatalf("custom config lost: window=%v maxSamples=%d", custom.window, custom.maxSamples)
	}

	// The zero value must be usable without a constructor.
	var zero SpeedSampler
	if got := zero.BytesPerSecond(); got != 0 {
		t.Fatalf("zero-value BytesPerSecond() = %v, want 0", got)
	}
	zero.RecordTotal(10, time.Now())
	if got := zero.BytesPerSecond(); got != 0 {
		t.Fatalf("baseline-only BytesPerSecond() = %v, want 0", got)
	}
	if zero.window != DefaultSpeedWindow || zero.maxSamples != DefaultSpeedMaxSamples {
		t.Fatalf("zero value defaults not applied: window=%v maxSamples=%d", zero.window, zero.maxSamples)
	}
}

func TestRound58SpeedSamplerWeightedAverage(t *testing.T) {
	s := NewSpeedSampler(10*time.Second, 16)
	base := time.Now().Add(-2 * time.Second)

	s.RecordTotal(1000, base)
	if got := s.BytesPerSecond(); got != 0 {
		t.Fatalf("first RecordTotal should only set a baseline, got %v B/s", got)
	}

	s.RecordTotal(2000, base.Add(time.Second))   // 1000 B in 1 s
	s.RecordTotal(6000, base.Add(2*time.Second)) // 4000 B in 1 s
	// Duration-weighted, not the arithmetic mean of the two rates (2500 vs 2500
	// here is a coincidence; the next case distinguishes them).
	if got, want := s.BytesPerSecond(), 2500.0; math.Abs(got-want) > 1e-9 {
		t.Fatalf("BytesPerSecond() = %v, want %v", got, want)
	}

	uneven := NewSpeedSampler(time.Minute, 8)
	now := time.Now()
	uneven.RecordDelta(1000, time.Second, now)
	uneven.RecordDelta(9000, 3*time.Second, now.Add(time.Second))
	// 10000 bytes / 4 s = 2500 B/s; a per-sample arithmetic mean would be 2000.
	if got, want := uneven.BytesPerSecond(), 2500.0; math.Abs(got-want) > 1e-9 {
		t.Fatalf("duration-weighted BytesPerSecond() = %v, want %v", got, want)
	}
}

func TestRound58SpeedSamplerWindowExpiry(t *testing.T) {
	s := NewSpeedSampler(2*time.Second, 16)
	old := time.Now().Add(-10 * time.Second)
	s.RecordDelta(1<<20, time.Second, old)
	if got := s.BytesPerSecond(); got != 0 {
		t.Fatalf("expired sample contributed: %v B/s", got)
	}

	fresh := time.Now().Add(-500 * time.Millisecond)
	s.RecordDelta(2048, time.Second, fresh)
	if got, want := s.BytesPerSecond(), 2048.0; math.Abs(got-want) > 1e-9 {
		t.Fatalf("BytesPerSecond() = %v, want %v after expiry", got, want)
	}

	// Polling later with no new data must decay to zero once the window passes.
	s.Reset()
	s.RecordDelta(4096, time.Second, time.Now().Add(-3*time.Second))
	if got := s.BytesPerSecond(); got != 0 {
		t.Fatalf("BytesPerSecond() = %v after the stream went quiet, want 0", got)
	}
}

func TestRound58SpeedSamplerCounterReset(t *testing.T) {
	s := NewSpeedSampler(10*time.Second, 16)
	base := time.Now().Add(-time.Second)

	s.RecordTotal(1_000_000, base)
	s.RecordTotal(1_002_000, base.Add(500*time.Millisecond))
	if got, want := s.BytesPerSecond(), 4000.0; math.Abs(got-want) > 1e-9 {
		t.Fatalf("BytesPerSecond() = %v, want %v", got, want)
	}

	// Reconnect or channel switch: the absolute counter restarts near zero and
	// the old channel's samples must not leak into the new estimate.
	s.RecordTotal(0, base.Add(time.Second))
	if got := s.BytesPerSecond(); got != 0 {
		t.Fatalf("BytesPerSecond() = %v after counter reset, want 0", got)
	}
	if len(s.samples) != 0 {
		t.Fatalf("samples after counter reset = %d, want 0", len(s.samples))
	}

	s.RecordTotal(1500, base.Add(2*time.Second))
	if got, want := s.BytesPerSecond(), 1500.0; math.Abs(got-want) > 1e-9 {
		t.Fatalf("BytesPerSecond() = %v after post-reset growth, want %v", got, want)
	}
}

func TestRound58SpeedSamplerElapsedGuards(t *testing.T) {
	s := NewSpeedSampler(time.Minute, 16)
	base := time.Now()

	s.RecordTotal(100, base)
	s.RecordTotal(200, base)                   // zero elapsed: ignored
	s.RecordTotal(300, base.Add(-time.Second)) // negative elapsed: ignored
	if len(s.samples) != 0 {
		t.Fatalf("zero/negative intervals produced %d samples, want 0", len(s.samples))
	}

	// The ignored calls must not move the baseline: the whole delta since the
	// last valid observation is measured by the next valid sample.
	s.RecordTotal(400, base.Add(time.Second))
	if got, want := s.BytesPerSecond(), 300.0; math.Abs(got-want) > 1e-9 {
		t.Fatalf("BytesPerSecond() = %v, want %v (delta folded into the next interval)", got, want)
	}

	delta := NewSpeedSampler(time.Minute, 16)
	delta.RecordDelta(0, time.Second, base)
	delta.RecordDelta(-5, time.Second, base)
	delta.RecordDelta(5, 0, base)
	delta.RecordDelta(5, -time.Second, base)
	if len(delta.samples) != 0 {
		t.Fatalf("invalid RecordDelta calls produced %d samples, want 0", len(delta.samples))
	}
	delta.RecordDelta(5, time.Second, base)
	if got, want := delta.BytesPerSecond(), 5.0; math.Abs(got-want) > 1e-9 {
		t.Fatalf("BytesPerSecond() = %v, want %v", got, want)
	}
}

func TestRound58SpeedSamplerMaxSamplesBound(t *testing.T) {
	s := NewSpeedSampler(time.Minute, 3)
	base := time.Now()
	for i := 0; i < 10; i++ {
		s.RecordDelta(int64(100*(i+1)), time.Second, base.Add(time.Duration(i)*time.Second))
	}
	if len(s.samples) != 3 {
		t.Fatalf("sample count = %d, want the 3-sample bound", len(s.samples))
	}
	// Only 800, 900 and 1000 B/s remain: (2700 bytes) / 3 s.
	if got, want := s.BytesPerSecond(), 900.0; math.Abs(got-want) > 1e-9 {
		t.Fatalf("BytesPerSecond() = %v, want %v after bounds trim", got, want)
	}
}

func TestRound58SpeedSamplerReset(t *testing.T) {
	s := NewSpeedSampler(time.Minute, 16)
	now := time.Now()
	s.RecordTotal(0, now)
	s.RecordTotal(4096, now.Add(time.Second))
	if got := s.BytesPerSecond(); got != 4096 {
		t.Fatalf("BytesPerSecond() = %v, want 4096", got)
	}

	s.Reset()
	if got := s.BytesPerSecond(); got != 0 {
		t.Fatalf("BytesPerSecond() = %v after Reset, want 0", got)
	}
	if s.hasBaseline || len(s.samples) != 0 {
		t.Fatalf("Reset left state behind: hasBaseline=%v samples=%d", s.hasBaseline, len(s.samples))
	}

	// The next RecordTotal is a fresh baseline, not a delta from the old counter.
	s.RecordTotal(9999, now.Add(2*time.Second))
	if got := s.BytesPerSecond(); got != 0 {
		t.Fatalf("BytesPerSecond() = %v after post-Reset baseline, want 0", got)
	}
}

func TestRound58SpeedSamplerConcurrent(t *testing.T) {
	s := NewSpeedSampler(time.Second, 16)
	var total atomic.Int64

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				s.RecordTotal(total.Add(1024), time.Now())
			}
		}()
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				got := s.BytesPerSecond()
				if math.IsNaN(got) || math.IsInf(got, 0) || got < 0 {
					t.Errorf("concurrent BytesPerSecond() = %v, want a finite non-negative rate", got)
					return
				}
			}
		}()
	}
	wg.Wait()

	if got := s.BytesPerSecond(); math.IsNaN(got) || math.IsInf(got, 0) || got < 0 {
		t.Fatalf("final BytesPerSecond() = %v", got)
	}
}

// ---------------------------------------------------------------------------
// Formatting
// ---------------------------------------------------------------------------

func TestRound58FormatNetworkSpeed(t *testing.T) {
	cases := []struct {
		in   float64
		want string
	}{
		{0, "0 B/s"},
		{-1, "0 B/s"},
		{math.NaN(), "0 B/s"},
		{math.Inf(1), "0 B/s"},
		{math.Inf(-1), "0 B/s"},
		{1, "1 B/s"},
		{1.9, "1 B/s"},
		{512, "512 B/s"},
		{1023, "1023 B/s"},
		{1024, "1.0 KB/s"},
		{1536, "1.5 KB/s"},
		{1024*1024 - 1, "1024.0 KB/s"},
		{1024 * 1024, "1.00 MB/s"},
		{1.25 * 1024 * 1024, "1.25 MB/s"},
		{10 * 1024 * 1024, "10.00 MB/s"},
	}
	for _, tc := range cases {
		if got := FormatNetworkSpeed(tc.in); got != tc.want {
			t.Errorf("FormatNetworkSpeed(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRound58FormatVideoBitrate(t *testing.T) {
	cases := []struct {
		in   float64
		want string
	}{
		{0, "--"},
		{-1, "--"},
		{math.NaN(), "--"},
		{math.Inf(1), "--"},
		{math.Inf(-1), "--"},
		{1, "1 bps"},
		{999, "999 bps"},
		{999.9, "1000 bps"},
		{1000, "1 Kbps"},
		{1500, "2 Kbps"},
		{500_000, "500 Kbps"},
		{999_999, "1000 Kbps"},
		{1_000_000, "1.00 Mbps"},
		{1_500_000, "1.50 Mbps"},
		{20_000_000, "20.00 Mbps"},
	}
	for _, tc := range cases {
		if got := FormatVideoBitrate(tc.in); got != tc.want {
			t.Errorf("FormatVideoBitrate(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// IPv6Detector
// ---------------------------------------------------------------------------

func round58Detector(t *testing.T, lookup func(context.Context, string) ([]netip.Addr, error)) *IPv6Detector {
	t.Helper()
	d := NewIPv6Detector()
	d.lookupIPFn = lookup
	return d
}

func round58CacheSize(d *IPv6Detector) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.cache)
}

func TestRound58IPv6DetectorDefaults(t *testing.T) {
	d := NewIPv6Detector()
	if d.cache == nil || d.lookupIPFn == nil || d.now == nil {
		t.Fatal("NewIPv6Detector left a nil dependency")
	}
	if d.ttl != DefaultIPv6CacheTTL {
		t.Fatalf("ttl = %v, want %v", d.ttl, DefaultIPv6CacheTTL)
	}
	if d.maxEntries != DefaultIPv6CacheCapacity {
		t.Fatalf("maxEntries = %d, want %d", d.maxEntries, DefaultIPv6CacheCapacity)
	}
	if d.lookupTimeout != DefaultIPv6LookupTimeout {
		t.Fatalf("lookupTimeout = %v, want %v", d.lookupTimeout, DefaultIPv6LookupTimeout)
	}
	if DefaultIPv6CacheCapacity != 512 {
		t.Fatalf("DefaultIPv6CacheCapacity = %d, want 512", DefaultIPv6CacheCapacity)
	}
}

func TestRound58IsIPv6LiteralURL(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"http://[2001:db8::1]:8080/live.m3u8", true},
		{"https://[::1]/", true},
		{"http://[2001:db8::1]", true},
		{"[2001:db8::1]", true},
		{"[2001:db8::1]:8080", true},
		{"2001:db8::1", true},
		{"fe80::1%eth0", true},
		{"http://[fe80::1%25en0]/live", true},
		{"http://2001:db8::1/live", true},
		{"http://[::ffff:192.0.2.1]/", false},
		{"http://[::ffff:c000:201]:8080/", false},
		{"http://192.168.1.10:8080/live", false},
		{"https://example.com/live.m3u8", false},
		{"pbs.twimg.com", false},
		{"", false},
		{"not a url", false},
	}
	for _, tc := range cases {
		if got := IsIPv6LiteralURL(tc.raw); got != tc.want {
			t.Errorf("IsIPv6LiteralURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestRound58HasIPv6LiteralSkipsLookup(t *testing.T) {
	var calls atomic.Int64
	d := round58Detector(t, func(context.Context, string) ([]netip.Addr, error) {
		calls.Add(1)
		return nil, errors.New("lookup must not run for literals")
	})
	ctx := context.Background()

	if !d.HasIPv6(ctx, "http://[2001:db8::1]:8080/live.m3u8") {
		t.Fatal("IPv6 literal URL reported no IPv6")
	}
	if d.HasIPv6(ctx, "http://192.0.2.10:8080/live.m3u8") {
		t.Fatal("IPv4 literal URL reported IPv6")
	}
	if d.HasIPv6(ctx, "http://[::ffff:192.0.2.10]/live.m3u8") {
		t.Fatal("IPv4-mapped literal URL reported IPv6")
	}
	if d.HasIPv6(ctx, "") {
		t.Fatal("empty URL reported IPv6")
	}
	if d.HasIPv6(ctx, "not a url") {
		t.Fatal("garbage URL reported IPv6")
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("literal fast paths performed %d DNS lookups, want 0", got)
	}

	if has, known := d.CachedHasIPv6("https://[2001:db8::1]/x"); !has || !known {
		t.Fatalf("CachedHasIPv6(IPv6 literal) = (%v,%v), want (true,true)", has, known)
	}
	if has, known := d.CachedHasIPv6("http://198.51.100.4/x"); has || !known {
		t.Fatalf("CachedHasIPv6(IPv4 literal) = (%v,%v), want (false,true)", has, known)
	}
}

func TestRound58HasIPv6LookupAndCache(t *testing.T) {
	var calls atomic.Int64
	var hosts []string
	var mu sync.Mutex
	d := round58Detector(t, func(_ context.Context, host string) ([]netip.Addr, error) {
		calls.Add(1)
		mu.Lock()
		hosts = append(hosts, host)
		mu.Unlock()
		return []netip.Addr{netip.MustParseAddr("2001:db8::5")}, nil
	})
	ctx := context.Background()

	if !d.HasIPv6(ctx, "https://example.com/live.m3u8") {
		t.Fatal("AAAA answer was ignored")
	}
	// Same host, different path, different case and an explicit port: all hit
	// the same normalized cache key without another lookup.
	if !d.HasIPv6(ctx, "https://EXAMPLE.com:8443/other.m3u8") {
		t.Fatal("cached AAAA answer was ignored")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("lookup calls = %d, want 1 with caching", got)
	}

	mu.Lock()
	gotHost := ""
	if len(hosts) > 0 {
		gotHost = hosts[0]
	}
	mu.Unlock()
	if gotHost != "example.com" {
		t.Fatalf("lookup host = %q, want normalized %q", gotHost, "example.com")
	}

	if has, known := d.CachedHasIPv6("https://example.com/live.m3u8"); !has || !known {
		t.Fatalf("CachedHasIPv6 = (%v,%v), want (true,true)", has, known)
	}
}

func TestRound58HasIPv6NegativeAnswers(t *testing.T) {
	// A successful lookup without usable AAAA records is a negative answer.
	var calls atomic.Int64
	d := round58Detector(t, func(context.Context, string) ([]netip.Addr, error) {
		calls.Add(1)
		return []netip.Addr{
			netip.MustParseAddr("192.0.2.7"),
			netip.MustParseAddr("::ffff:198.51.100.7"),
		}, nil
	})
	ctx := context.Background()
	if d.HasIPv6(ctx, "https://v4only.example/live") {
		t.Fatal("IPv4-only resolver answer reported IPv6")
	}
	if has, known := d.CachedHasIPv6("https://v4only.example/live"); has || !known {
		t.Fatalf("CachedHasIPv6 = (%v,%v), want (false,true)", has, known)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("lookup calls = %d, want 1", got)
	}

	// Lookup failures are cached too, so a dead host is not retried every frame.
	var failingCalls atomic.Int64
	failing := round58Detector(t, func(context.Context, string) ([]netip.Addr, error) {
		failingCalls.Add(1)
		return nil, errors.New("dns unavailable")
	})
	if failing.HasIPv6(ctx, "https://dead.example/live") {
		t.Fatal("failed lookup reported IPv6")
	}
	if has, known := failing.CachedHasIPv6("https://dead.example/live"); has || !known {
		t.Fatalf("CachedHasIPv6 after error = (%v,%v), want (false,true)", has, known)
	}
	if failing.HasIPv6(ctx, "https://dead.example/live") {
		t.Fatal("failed lookup reported IPv6 on retry")
	}
	if got := failingCalls.Load(); got != 1 {
		t.Fatalf("failed lookup calls = %d, want 1 with negative caching", got)
	}
}

func TestRound58HasIPv6CancelledContextNotCached(t *testing.T) {
	var calls atomic.Int64
	d := round58Detector(t, func(ctx context.Context, _ string) ([]netip.Addr, error) {
		calls.Add(1)
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if d.HasIPv6(ctx, "https://cancelled.example/live") {
		t.Fatal("cancelled lookup reported IPv6")
	}
	if _, known := d.CachedHasIPv6("https://cancelled.example/live"); known {
		t.Fatal("caller-cancelled lookup was cached as a negative answer")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("lookup calls = %d, want 1", got)
	}
}

func TestRound58IPv6DetectorTTLExpiry(t *testing.T) {
	clock := time.Now()
	var calls atomic.Int64
	d := round58Detector(t, func(context.Context, string) ([]netip.Addr, error) {
		calls.Add(1)
		return []netip.Addr{netip.MustParseAddr("2001:db8::20")}, nil
	})
	d.now = func() time.Time { return clock }
	ctx := context.Background()

	if !d.HasIPv6(ctx, "https://ttl.example/live") {
		t.Fatal("initial lookup reported no IPv6")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("lookup calls = %d, want 1", got)
	}

	clock = clock.Add(DefaultIPv6CacheTTL - time.Second)
	if has, known := d.CachedHasIPv6("https://ttl.example/live"); !has || !known {
		t.Fatalf("entry expired one second early: (%v,%v)", has, known)
	}

	clock = clock.Add(2 * time.Second) // now past the TTL
	if _, known := d.CachedHasIPv6("https://ttl.example/live"); known {
		t.Fatal("expired cache entry still reported as known")
	}
	if !d.HasIPv6(ctx, "https://ttl.example/live") {
		t.Fatal("post-expiry lookup reported no IPv6")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("lookup calls = %d, want 2 after TTL expiry", got)
	}
}

func TestRound58IPv6DetectorBoundedCache(t *testing.T) {
	var calls atomic.Int64
	d := round58Detector(t, func(context.Context, string) ([]netip.Addr, error) {
		calls.Add(1)
		return []netip.Addr{netip.MustParseAddr("2001:db8::30")}, nil
	})
	d.maxEntries = 3
	ctx := context.Background()

	for i := 0; i < 10; i++ {
		if !d.HasIPv6(ctx, fmt.Sprintf("https://h%d.example/live", i)) {
			t.Fatalf("host %d reported no IPv6", i)
		}
	}
	if got := round58CacheSize(d); got != 3 {
		t.Fatalf("cache size = %d, want the 3-entry bound", got)
	}

	// The newest host is cached; the evicted oldest one is unknown again.
	if has, known := d.CachedHasIPv6("https://h9.example/live"); !has || !known {
		t.Fatalf("newest entry missing: (%v,%v)", has, known)
	}
	if _, known := d.CachedHasIPv6("https://h0.example/live"); known {
		t.Fatal("oldest entry was not evicted")
	}
	before := calls.Load()
	if !d.HasIPv6(ctx, "https://h9.example/live") {
		t.Fatal("cached newest host reported no IPv6")
	}
	if got := calls.Load(); got != before {
		t.Fatalf("cached host triggered a lookup (%d -> %d)", before, got)
	}
}

func TestRound58CachedHasIPv6DoesNotBlockOnLookup(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int64
	d := round58Detector(t, func(ctx context.Context, _ string) ([]netip.Addr, error) {
		calls.Add(1)
		close(started)
		select {
		case <-release:
			return []netip.Addr{netip.MustParseAddr("2001:db8::40")}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	lookupDone := make(chan bool, 1)
	go func() {
		lookupDone <- d.HasIPv6(context.Background(), "https://slow.example/live")
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("HasIPv6 never started its lookup")
	}

	cachedDone := make(chan struct{})
	go func() {
		defer close(cachedDone)
		if has, known := d.CachedHasIPv6("https://slow.example/live"); has || known {
			t.Errorf("CachedHasIPv6 during in-flight lookup = (%v,%v), want (false,false)", has, known)
		}
	}()
	select {
	case <-cachedDone:
	case <-time.After(2 * time.Second):
		t.Fatal("CachedHasIPv6 blocked behind the in-flight DNS lookup")
	}

	close(release)
	select {
	case has := <-lookupDone:
		if !has {
			t.Fatal("slow lookup eventually returned no IPv6")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HasIPv6 did not finish after the lookup was released")
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("lookup calls = %d, want 1", got)
	}
	if has, known := d.CachedHasIPv6("https://slow.example/live"); !has || !known {
		t.Fatalf("cache after completed lookup = (%v,%v), want (true,true)", has, known)
	}
}

func TestRound58IPv6DetectorZeroValueAndNil(t *testing.T) {
	var d IPv6Detector
	var calls atomic.Int64
	d.lookupIPFn = func(context.Context, string) ([]netip.Addr, error) {
		calls.Add(1)
		return []netip.Addr{netip.MustParseAddr("2001:db8::50")}, nil
	}
	if !d.HasIPv6(context.Background(), "https://zero.example/live") {
		t.Fatal("zero-value detector failed to detect IPv6")
	}
	if d.ttl != DefaultIPv6CacheTTL || d.maxEntries != DefaultIPv6CacheCapacity || d.lookupTimeout != DefaultIPv6LookupTimeout {
		t.Fatalf("zero-value defaults not applied: ttl=%v maxEntries=%d timeout=%v", d.ttl, d.maxEntries, d.lookupTimeout)
	}
	if has, known := d.CachedHasIPv6("https://zero.example/live"); !has || !known {
		t.Fatalf("zero-value cache = (%v,%v), want (true,true)", has, known)
	}

	var nilDetector *IPv6Detector
	if nilDetector.HasIPv6(context.Background(), "https://example.com") {
		t.Fatal("nil detector reported IPv6")
	}
	if _, known := nilDetector.CachedHasIPv6("https://example.com"); known {
		t.Fatal("nil detector reported a known answer")
	}
}

func TestRound58IPv6DetectorConcurrent(t *testing.T) {
	d := round58Detector(t, func(_ context.Context, host string) ([]netip.Addr, error) {
		if host == "v6.example" || host[0] == '6' {
			return []netip.Addr{netip.MustParseAddr("2001:db8::60")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("192.0.2.60")}, nil
	})
	ctx := context.Background()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				host := fmt.Sprintf("6ch%d.example", i%20)
				url := "https://" + host + "/live.m3u8"
				if !d.HasIPv6(ctx, url) {
					t.Errorf("HasIPv6(%s) = false, want true", host)
					return
				}
				if has, known := d.CachedHasIPv6(url); !known || !has {
					t.Errorf("CachedHasIPv6(%s) = (%v,%v), want (true,true)", host, has, known)
					return
				}
			}
		}()
	}
	wg.Wait()

	if got := round58CacheSize(d); got > DefaultIPv6CacheCapacity {
		t.Fatalf("cache size = %d exceeds capacity %d", got, DefaultIPv6CacheCapacity)
	}
}
