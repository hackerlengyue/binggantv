package dlna

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// round59Resources returns the active session's relay resources under the
// controller lock, so the test never races the monitor goroutine on c.active.
func round59Resources(t *testing.T, c *Controller) *sessionResources {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		t.Fatal("no active cast session")
	}
	return c.active.resources
}

// TestRound59RetentionCapRejectsPreload proves that a renderer which cannot
// report its current track (NOT_IMPLEMENTED) eventually hits the retention
// cap, and that the next SetNext is rejected without closing the relay the
// renderer may still be playing — the preload never even reaches the renderer.
func TestRound59RetentionCapRejectsPreload(t *testing.T) {
	renderer := round58cNewAVRenderer(t)
	ctrl := NewController(NewClient(renderer.server.Client()))
	ctrl.SetPollInterval(time.Hour)
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	const overflowRelay = 6
	var stops [overflowRelay + 1]atomic.Int32
	relay := func(index int) RelayFunc {
		return func(context.Context, string, map[string]string) (string, func(), error) {
			return fmt.Sprintf("http://192.0.2.%d:9000/relay.m3u8", 60+index), func() { stops[index].Add(1) }, nil
		}
	}
	relayURL := func(index int) string {
		return fmt.Sprintf("http://192.0.2.%d:9000/relay.m3u8", 60+index)
	}

	if err := ctrl.Cast(t.Context(), renderer.device(), "One", "http://example.test/one.m3u8", nil, true, relay(1)); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	// From now on the renderer answers every GetPositionInfo with
	// NOT_IMPLEMENTED, so no queued relay's transition can be confirmed.
	renderer.setPositionURI("NOT_IMPLEMENTED")

	// Each SetNext retains the relay it supersedes, until the cap is reached.
	for index := 2; index <= maxRetainedRelays+2; index++ {
		if err := ctrl.SetNext(t.Context(), fmt.Sprintf("Entry %d", index),
			fmt.Sprintf("http://example.test/%d.m3u8", index), nil, true, relay(index)); err != nil {
			t.Fatalf("SetNext #%d: %v", index, err)
		}
	}
	if got := round59Resources(t, ctrl).retainedCount(); got != maxRetainedRelays {
		t.Fatalf("retained relays = %d, want the cap %d", got, maxRetainedRelays)
	}
	for index := 1; index <= maxRetainedRelays+2; index++ {
		if got := stops[index].Load(); got != 0 {
			t.Fatalf("relay #%d was closed while active, queued, or retained (%d stops)", index, got)
		}
	}

	// The cap is full and the renderer still cannot name its track: the
	// preload must fail before the renderer is told about a new entry.
	renderer.takeCalls()
	err := ctrl.SetNext(t.Context(), "Overflow", "http://example.test/overflow.m3u8", nil, true, relay(overflowRelay))
	if !errors.Is(err, ErrPreloadQueueFull) {
		t.Fatalf("SetNext past the retention cap = %v, want ErrPreloadQueueFull", err)
	}
	for _, call := range renderer.takeCalls() {
		if call.action == "SetNextAVTransportURI" {
			t.Fatal("rejected preload still sent SetNextAVTransportURI to the renderer")
		}
	}
	for index := 1; index <= maxRetainedRelays+2; index++ {
		if got := stops[index].Load(); got != 0 {
			t.Fatalf("rejected preload closed relay #%d (%d stops)", index, got)
		}
	}
	if got := stops[overflowRelay].Load(); got != 1 {
		t.Fatalf("rejected preload released its own relay %d times, want 1", got)
	}

	// Repeating the rejected preload changes nothing.
	if err := ctrl.SetNext(t.Context(), "Overflow again", "http://example.test/overflow2.m3u8", nil, true, relay(overflowRelay)); !errors.Is(err, ErrPreloadQueueFull) {
		t.Fatalf("repeated SetNext past the cap = %v, want ErrPreloadQueueFull", err)
	}
	for index := 1; index <= maxRetainedRelays+2; index++ {
		if got := stops[index].Load(); got != 0 {
			t.Fatalf("repeated rejected preload closed relay #%d (%d stops)", index, got)
		}
	}

	// The renderer URI still advertised for the queued entry never changed.
	if _, uri := round59Resources(t, ctrl).queuedRelay(); uri != relayURL(maxRetainedRelays+2) {
		t.Fatalf("queued URI after rejected preloads = %q, want %q", uri, relayURL(maxRetainedRelays+2))
	}

	// Ending the cast releases every relay exactly once, retained ones included.
	if err := ctrl.Stop(t.Context()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	for index := 1; index <= maxRetainedRelays+2; index++ {
		if got := stops[index].Load(); got != 1 {
			t.Fatalf("relay #%d stops after Stop = %d, want 1", index, got)
		}
	}
}
