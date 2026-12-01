package netx

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestWave14C4IPv6FlightClosesAfterLookupPanic(t *testing.T) {
	d := NewIPv6Detector()
	const host = "example.test"
	flight := &ipv6Flight{done: make(chan struct{})}
	d.flights = map[string]*ipv6Flight{host: flight}
	lookup := func(context.Context, string) ([]netip.Addr, error) {
		panic("lookup fixture")
	}
	func() {
		defer func() {
			if p := recover(); p != "lookup fixture" {
				t.Errorf("lookup panic = %v, want lookup fixture", p)
			}
		}()
		d.resolveIPv6(t.Context(), host, flight, lookup, time.Second)
	}()
	select {
	case <-flight.done:
	default:
		t.Error("waiters remained blocked after the panic")
	}
	if _, found := d.flights[host]; found {
		t.Error("panicking flight remained registered")
	}
}

func TestWave14C4IPv6BoundsProbesAndCancelsQueuedFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 16
		const queued = "https://queued.example.test/live"
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		started := make(chan string, limit+2)
		d := &IPv6Detector{lookupIPFn: func(_ context.Context, host string) ([]netip.Addr, error) {
			started <- host
			<-release
			return []netip.Addr{netip.MustParseAddr("2001:db8::1")}, nil
		}}
		results := make(chan bool, limit+1)
		for i := range limit {
			go func() { results <- d.HasIPv6(t.Context(), fmt.Sprintf("https://host%d.example.test/live", i)) }()
		}
		synctest.Wait()
		if got := len(started); got != limit {
			t.Fatalf("%d probes started, want %d", got, limit)
		}
		owner, cancel := context.WithCancel(t.Context())
		defer cancel()
		ownerResult := make(chan bool, 1)
		go func() { ownerResult <- d.HasIPv6(owner, queued) }()
		synctest.Wait()
		if got := len(started); got != limit {
			t.Fatalf("queued flight started a probe with %d probes already running", limit)
		}
		go func() { results <- d.HasIPv6(t.Context(), queued) }()
		synctest.Wait()
		cancel()
		if <-ownerResult {
			t.Fatal("cancelled queued owner received an IPv6 result")
		}
		synctest.Wait()
		if got := len(started); got != limit {
			t.Fatalf("%d probes started while all slots were occupied", got)
		}
		unblock()
		for range limit + 1 {
			if !<-results {
				t.Fatal("active or retried probe lost its result")
			}
		}
		if got := len(started); got != limit+1 {
			t.Errorf("%d probes started, want %d including the retried flight", got, limit+1)
		}
	})
}
