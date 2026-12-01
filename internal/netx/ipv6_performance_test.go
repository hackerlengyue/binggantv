package netx

import (
	"context"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestIPv6ConcurrentMissesShareLookupAndCancelIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const callers = 24
		const url = "https://Example.COM/live"
		started := make(chan string, callers+1)
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		var calls atomic.Int32
		d := NewIPv6Detector()
		d.lookupIPFn = func(ctx context.Context, host string) ([]netip.Addr, error) {
			calls.Add(1)
			started <- host
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return []netip.Addr{netip.MustParseAddr("2001:db8::1")}, nil
			}
		}

		owner, cancel := context.WithCancel(t.Context())
		defer cancel()
		ownerResult := make(chan bool, 1)
		go func() { ownerResult <- d.HasIPv6(owner, url) }()
		if host := <-started; host != "example.com" {
			t.Fatalf("resolver host = %q, want example.com", host)
		}

		results := make(chan bool, callers)
		for range callers {
			go func() { results <- d.HasIPv6(t.Context(), "https://example.com:8080/other") }()
		}
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("concurrent misses started %d lookups, want 1", got)
		}
		if has, known := d.CachedHasIPv6(url); has || known {
			t.Fatalf("in-flight answer was treated as cached: (%v, %v)", has, known)
		}

		cancel()
		if <-ownerResult {
			t.Fatal("cancelled owner received an answer from a blocked lookup")
		}
		synctest.Wait()
		if len(results) != 0 {
			t.Fatal("cancelling the owner released other callers")
		}
		unblock()
		for range callers {
			if !<-results {
				t.Fatal("waiting caller did not receive the shared IPv6 answer")
			}
		}
		if has, known := d.CachedHasIPv6(url); !has || !known || calls.Load() != 1 {
			t.Fatalf("cached answer = (%v, %v), resolver calls = %d", has, known, calls.Load())
		}
	})
}

func TestIPv6TransientFailureExpiresEarly(t *testing.T) {
	d := NewIPv6Detector()
	now := time.Now()
	d.now = func() time.Time { return now }
	calls := 0
	d.lookupIPFn = func(context.Context, string) ([]netip.Addr, error) {
		calls++
		if calls == 1 {
			return nil, context.DeadlineExceeded
		}
		return []netip.Addr{netip.MustParseAddr("2001:db8::1")}, nil
	}
	const raw = "http://example.test/live"
	if d.HasIPv6(t.Context(), raw) || d.HasIPv6(t.Context(), raw) || calls != 1 {
		t.Fatal("timeout should be cached briefly")
	}
	now = now.Add(time.Minute)
	if !d.HasIPv6(t.Context(), raw) || calls != 2 {
		t.Fatal("timeout suppressed retry")
	}
}
