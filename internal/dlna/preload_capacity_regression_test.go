package dlna

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// roundNewProbe is one scripted GetPositionInfo answer.
type roundNewProbe struct {
	trackURI string
	failing  bool
}

// roundNewFakeRenderer is a minimal AVTransport renderer that answers
// GetPositionInfo from a swappable TrackURI and records the SOAP actions it
// received, so a test can assert both the probe verdict and whether
// SetNextAVTransportURI was reached. A script can give consecutive probes
// different answers, which isolates the pre-call probe from the post-call one.
type roundNewFakeRenderer struct {
	server *httptest.Server
	// trackURI is the TrackURI GetPositionInfo reports for the playing track.
	trackURI atomic.Value // string
	// failPosition makes GetPositionInfo answer a SOAP fault instead.
	failPosition atomic.Bool
	failSetNext  atomic.Bool
	setNext      atomic.Int32

	mu     sync.Mutex
	script []roundNewProbe
	probes int
}

func newRoundNewFakeRenderer(t *testing.T, trackURI string) *roundNewFakeRenderer {
	t.Helper()
	fake := &roundNewFakeRenderer{}
	fake.trackURI.Store(trackURI)
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
		switch action {
		case "GetPositionInfo":
			probe := fake.nextProbe()
			if probe.failing {
				writeSOAPFault(w, 701, "Transition not available")
				return
			}
			writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
				"<TrackDuration>00:01:00</TrackDuration><RelTime>00:00:10</RelTime>"+
					soapArgument("TrackURI", probe.trackURI)))
		case "SetNextAVTransportURI":
			fake.setNext.Add(1)
			if fake.failSetNext.Load() {
				writeSOAPFault(w, 701, "Transition not available")
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

// nextProbe consumes the next scripted answer, falling back to the current
// static settings once the script is exhausted.
func (f *roundNewFakeRenderer) nextProbe() roundNewProbe {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probes++
	if len(f.script) > 0 {
		probe := f.script[0]
		f.script = f.script[1:]
		return probe
	}
	return roundNewProbe{trackURI: f.currentTrackURI(), failing: f.failPosition.Load()}
}

// scriptProbes queues GetPositionInfo answers for the next probes.
func (f *roundNewFakeRenderer) scriptProbes(probes ...roundNewProbe) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script = append(f.script, probes...)
}

func (f *roundNewFakeRenderer) currentTrackURI() string {
	uri, _ := f.trackURI.Load().(string)
	return uri
}

func (f *roundNewFakeRenderer) device() Device {
	return Device{ID: "uuid:round-new-preload", AVTransportURL: f.server.URL}
}

// roundNewActiveSession returns the controller's current session without
// taking the command gate, so a test can inspect the relay bookkeeping.
func roundNewActiveSession(controller *Controller) *castSession {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	return controller.active
}

// roundNewQueuedURI reports the renderer URI the session's queued relay serves.
func roundNewQueuedURI(t *testing.T, controller *Controller) string {
	t.Helper()
	session := roundNewActiveSession(controller)
	if session == nil {
		t.Fatal("no active session")
	}
	_, uri := session.resources.queuedRelay()
	return uri
}

// roundNewRetainedCount reports how many unconfirmed relays the session keeps.
func roundNewRetainedCount(t *testing.T, controller *Controller) int {
	t.Helper()
	session := roundNewActiveSession(controller)
	if session == nil {
		t.Fatal("no active session")
	}
	return session.resources.retainedCount()
}

// roundNewQueueRelays installs the queued SetNext entries one by one through
// the public API. Each entry gets its own relay whose stop function is counted,
// so a test can tell a closed relay from a retained one.
func roundNewQueueRelays(t *testing.T, controller *Controller, host string, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := controller.SetNext(t.Context(), name, "rtsp://example.test/"+name, nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return "http://" + host + "/" + name + ".m3u8", func() {}, nil
			}); err != nil {
			t.Fatalf("SetNext %s: %v", name, err)
		}
	}
}

// roundNewFillRetentionBudget drives SetNext until the session retains the
// maximum number of unconfirmed relays, which is what repeated inconclusive
// probes do on a renderer that cannot report its current track.
func roundNewFillRetentionBudget(t *testing.T, controller *Controller, host string) {
	t.Helper()
	for i := 0; roundNewRetainedCount(t, controller) < maxRetainedRelays; i++ {
		if i > maxRetainedRelays*2 {
			t.Fatalf("retained relays stuck at %d, want %d", roundNewRetainedCount(t, controller), maxRetainedRelays)
		}
		roundNewQueueRelays(t, controller, host, fmt.Sprintf("fill%d", i))
	}
}

// TestSetNextPreloadAllowedWhenProbeConfirmsQueuedRelayIdle is the BUG-167
// regression: with the retention cap already reached, a GetPositionInfo reply
// that names a track other than the queued entry proves that entry is idle, so
// replacing it retains nothing and the preload must be accepted instead of
// failing with ErrPreloadQueueFull.
func TestSetNextPreloadAllowedWhenProbeConfirmsQueuedRelayIdle(t *testing.T) {
	const host = "192.0.2.10:9001"
	castURI := "http://192.0.2.10:9000/cast.m3u8"
	fake := newRoundNewFakeRenderer(t, castURI)
	controller := NewController(nil)
	t.Cleanup(func() { _ = controller.Stop(context.Background()) })
	if err := controller.Cast(t.Context(), fake.device(), "First", castURI, nil, false, nil); err != nil {
		t.Fatalf("Cast: %v", err)
	}

	// The renderer cannot report its track, so every preload retains the relay
	// it supersedes until the session holds the maximum number.
	fake.failPosition.Store(true)
	roundNewFillRetentionBudget(t, controller, host)
	queuedBefore := roundNewQueuedURI(t, controller)
	if queuedBefore == "" {
		t.Fatal("no queued relay before the capacity check")
	}
	if got := roundNewRetainedCount(t, controller); got != maxRetainedRelays {
		t.Fatalf("retained relays = %d, want %d", got, maxRetainedRelays)
	}

	// Now the renderer answers and reports the cast entry, never the queued one:
	// the superseded relay is closed with the queue entry it backs, so no
	// retained slot is consumed and the preload must go through.
	fake.failPosition.Store(false)
	fake.trackURI.Store(castURI)
	before := fake.setNext.Load()
	err := controller.SetNext(t.Context(), "next", "rtsp://example.test/next", nil, true,
		func(context.Context, string, map[string]string) (string, func(), error) {
			return "http://" + host + "/next.m3u8", func() {}, nil
		})
	if errors.Is(err, ErrPreloadQueueFull) {
		t.Fatal("an idle-proving probe must not be rejected by the retention cap")
	}
	if err != nil {
		t.Fatalf("SetNext after an idle-proving probe = %v, want nil", err)
	}
	if got := fake.setNext.Load(); got != before+1 {
		t.Fatalf("SetNextAVTransportURI calls = %d, want %d", got, before+1)
	}
	if got := roundNewRetainedCount(t, controller); got != maxRetainedRelays {
		t.Fatalf("retained relays = %d, want the untouched cap %d", got, maxRetainedRelays)
	}
	if queued := roundNewQueuedURI(t, controller); !strings.HasSuffix(queued, "/next.m3u8") {
		t.Fatalf("queued relay URI = %q, want the new entry", queued)
	}
}

// TestSetNextPreloadRejectedForInconclusiveProbe is the other half of BUG-167:
// when the probe cannot identify the current track and the retention budget is
// spent, keeping the superseded relay would evict one that may be playing, so
// the preload is refused before the renderer is told about it.
func TestSetNextPreloadRejectedForInconclusiveProbe(t *testing.T) {
	const host = "192.0.2.11:9001"
	castURI := "http://192.0.2.11:9000/cast.m3u8"
	fake := newRoundNewFakeRenderer(t, castURI)
	controller := NewController(nil)
	t.Cleanup(func() { _ = controller.Stop(context.Background()) })
	if err := controller.Cast(t.Context(), fake.device(), "First", castURI, nil, false, nil); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	fake.failPosition.Store(true)
	roundNewFillRetentionBudget(t, controller, host)
	queuedBefore := roundNewQueuedURI(t, controller)
	if queuedBefore == "" {
		t.Fatal("no queued relay before the capacity check")
	}

	before := fake.setNext.Load()
	err := controller.SetNext(t.Context(), "rejected", "rtsp://example.test/rejected", nil, true,
		func(context.Context, string, map[string]string) (string, func(), error) {
			return "http://" + host + "/rejected.m3u8", func() {}, nil
		})
	if !errors.Is(err, ErrPreloadQueueFull) {
		t.Fatalf("SetNext = %v, want ErrPreloadQueueFull", err)
	}
	if got := fake.setNext.Load(); got != before {
		t.Fatalf("SetNextAVTransportURI calls = %d, want the preload refused before the SOAP call (%d)", got, before)
	}
	if queued := roundNewQueuedURI(t, controller); queued != queuedBefore {
		t.Fatalf("queued relay URI = %q, want the untouched %q", queued, queuedBefore)
	}
	if got := roundNewRetainedCount(t, controller); got != maxRetainedRelays {
		t.Fatalf("retained relays = %d, want %d", got, maxRetainedRelays)
	}
}

// TestSetNextInconclusivePreCallProbeRetainsQueuedRelay covers the
// positionProbeInconclusive branch settleQueuedRelay used to omit: a reply that
// succeeds but carries no usable TrackURI (empty or NOT_IMPLEMENTED) must
// retain the superseded relay instead of letting replaceNextRelay close it
// while the renderer may still be playing it.
func TestSetNextInconclusivePreCallProbeRetainsQueuedRelay(t *testing.T) {
	for _, track := range []string{"", "NOT_IMPLEMENTED"} {
		t.Run(fmt.Sprintf("TrackURI=%q", track), func(t *testing.T) {
			const host = "192.0.2.12:9001"
			castURI := "http://192.0.2.12:9000/cast.m3u8"
			fake := newRoundNewFakeRenderer(t, castURI)
			controller := NewController(nil)
			t.Cleanup(func() { _ = controller.Stop(context.Background()) })
			if err := controller.Cast(t.Context(), fake.device(), "First", castURI, nil, false, nil); err != nil {
				t.Fatalf("Cast: %v", err)
			}

			var queuedStops atomic.Int32
			if err := controller.SetNext(t.Context(), "one", "rtsp://example.test/one", nil, true,
				func(context.Context, string, map[string]string) (string, func(), error) {
					return "http://" + host + "/one.m3u8", func() { queuedStops.Add(1) }, nil
				}); err != nil {
				t.Fatalf("SetNext one: %v", err)
			}
			// First probe (the pre-call one) is inconclusive; the post-call probe
			// reports the cast entry, so only the pre-call verdict can retain the
			// superseded relay.
			fake.scriptProbes(
				roundNewProbe{trackURI: track},
				roundNewProbe{trackURI: castURI},
			)
			roundNewQueueRelays(t, controller, host, "two")
			if got := queuedStops.Load(); got != 0 {
				t.Fatalf("superseded relay closed %d time(s); an inconclusive probe must retain it", got)
			}
			if got := roundNewRetainedCount(t, controller); got != 1 {
				t.Fatalf("retained relays = %d, want 1", got)
			}
			// Teardown closes the retained relay exactly once.
			if err := controller.Stop(t.Context()); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if got := queuedStops.Load(); got != 1 {
				t.Fatalf("retained relay closed %d time(s) at teardown, want 1", got)
			}
		})
	}
}

func TestSetNextFailedReplacementKeepsQueuedRelay(t *testing.T) {
	const host = "192.0.2.13:9001"
	castURI := "http://" + host + "/cast.m3u8"
	fake := newRoundNewFakeRenderer(t, castURI)
	controller := NewController(nil)
	t.Cleanup(func() { _ = controller.Stop(context.Background()) })
	if err := controller.Cast(t.Context(), fake.device(), "First", castURI, nil, false, nil); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	roundNewQueueRelays(t, controller, host, "one")
	queued := roundNewQueuedURI(t, controller)
	fake.failPosition.Store(true)
	fake.failSetNext.Store(true)
	err := controller.SetNext(t.Context(), "rejected", "http://example.test/rejected", nil, false, nil)
	if err == nil {
		t.Fatal("renderer accepted the replacement")
	}
	if got := roundNewQueuedURI(t, controller); got != queued {
		t.Errorf("queued URI after rejected replacement = %q, want %q", got, queued)
	}
	if got := roundNewRetainedCount(t, controller); got != 0 {
		t.Errorf("rejected replacement consumed %d retained slots", got)
	}
}

func TestSetNextPostCallProbeFailureAtCapKeepsAcceptedRelay(t *testing.T) {
	const host = "192.0.2.14:9001"
	castURI := "http://" + host + "/cast.m3u8"
	fake := newRoundNewFakeRenderer(t, castURI)
	controller := NewController(nil)
	t.Cleanup(func() { _ = controller.Stop(context.Background()) })
	if err := controller.Cast(t.Context(), fake.device(), "First", castURI, nil, false, nil); err != nil {
		t.Fatalf("Cast: %v", err)
	}

	fake.failPosition.Store(true)
	roundNewFillRetentionBudget(t, controller, host)
	if got := roundNewRetainedCount(t, controller); got != maxRetainedRelays {
		t.Fatalf("retained relays = %d, want %d", got, maxRetainedRelays)
	}

	// Pre-call probe confirms the renderer is still on castURI (queued relay is
	// idle), SetNextAVTransportURI succeeds, then the post-call probe fails.
	// The newly accepted relay must remain open and tracked instead of being
	// closed while returning ErrPreloadQueueFull.
	fake.failPosition.Store(false)
	fake.scriptProbes(
		roundNewProbe{trackURI: castURI},
		roundNewProbe{failing: true},
	)
	var acceptedStops atomic.Int32
	nextURI := "http://" + host + "/accepted.m3u8"
	err := controller.SetNext(t.Context(), "accepted", "rtsp://example.test/accepted", nil, true,
		func(context.Context, string, map[string]string) (string, func(), error) {
			return nextURI, func() { acceptedStops.Add(1) }, nil
		})
	if err != nil {
		t.Fatalf("SetNext with post-call probe failure at cap = %v, want nil", err)
	}
	if got := acceptedStops.Load(); got != 0 {
		t.Fatalf("accepted relay was closed %d time(s); renderer is queued to it", got)
	}
	if got := roundNewQueuedURI(t, controller); got != nextURI {
		t.Fatalf("queued URI = %q, want %q", got, nextURI)
	}
	if got := roundNewRetainedCount(t, controller); got != maxRetainedRelays {
		t.Fatalf("retained relays = %d, want %d", got, maxRetainedRelays)
	}
	if err := controller.Stop(t.Context()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := acceptedStops.Load(); got != 1 {
		t.Fatalf("accepted relay closed %d time(s) at teardown, want 1", got)
	}
}

func TestSetNextSurvivesCanceledStopWhileReplacingRelay(t *testing.T) {
	const host = "192.0.2.17:9001"
	castURI := "http://" + host + "/cast.m3u8"
	fake := newRoundNewFakeRenderer(t, castURI)
	c := NewController(nil)
	t.Cleanup(c.Close)
	if err := c.Cast(t.Context(), fake.device(), "current", castURI, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	oldCommands := roundNewActiveSession(c).commandsCtx
	closing, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	if err := c.SetNext(t.Context(), "first", castURI, nil, true, func(context.Context, string, map[string]string) (string, func(), error) {
		return "http://" + host + "/first", func() { close(closing); <-release }, nil
	}); err != nil {
		t.Fatal(err)
	}
	acceptedStops := new(atomic.Int32)
	next := make(chan error, 1)
	go func() {
		next <- c.SetNext(t.Context(), "second", castURI, nil, true, func(context.Context, string, map[string]string) (string, func(), error) {
			return "http://" + host + "/second", func() { acceptedStops.Add(1) }, nil
		})
	}()
	receive(t, closing)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- c.Stop(ctx) }()
	receive(t, oldCommands.Done())
	cancel()
	if err := receive(t, stopped); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stop = %v", err)
	}
	unblock()
	if err := receive(t, next); err != nil {
		t.Fatal(err)
	}
	if c.Status().State != CastCasting || acceptedStops.Load() != 0 {
		t.Fatalf("after canceled Stop: status %v, accepted relay closed %d times", c.Status().State, acceptedStops.Load())
	}
	c.Close()
	if got := acceptedStops.Load(); got != 1 {
		t.Fatalf("closed accepted relay %d times", got)
	}
}

func TestBoundStopKeepsReplacementCast(t *testing.T) {
	const uri = "http://192.0.2.17/live"
	fake := newRoundNewFakeRenderer(t, uri)
	c := NewController(nil)
	defer c.Close()
	cast := func() uint64 {
		if err := c.Cast(t.Context(), fake.device(), "Live", uri, nil, false, nil); err != nil {
			t.Fatal(err)
		}
		return c.ActiveCastID()
	}
	old, active := cast(), cast()
	for _, stale := range []uint64{old, 0} {
		if err := c.Stop(WithExpectedCastID(t.Context(), stale)); !errors.Is(err, ErrNoActiveCast) || c.ActiveCastID() != active {
			t.Fatalf("Stop for %d returned %v and left active cast %d, want %d", stale, err, c.ActiveCastID(), active)
		}
	}
	if err := c.Stop(WithExpectedCastID(t.Context(), active)); err != nil || c.ActiveCastID() != 0 {
		t.Fatalf("Stop current cast = %v", err)
	}
}

func TestOpenHomeCastRequiresAssignedTrack(t *testing.T) {
	var followups atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("SOAPAction"), `#Insert"`) {
			writeXML(w, http.StatusOK, BuildSOAPEnvelope(OpenHomePlaylistServiceType, "InsertResponse", "<NewId>0</NewId>"))
		} else {
			followups.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	c := NewController(nil)
	defer c.Close()
	err := c.Cast(t.Context(), Device{ID: "uuid:openhome", OpenHomePlaylistControlURL: srv.URL}, "Live", "http://192.0.2.17/live", nil, false, nil)
	if err == nil || followups.Load() != 0 || c.ActiveCastID() != 0 {
		t.Fatalf("cast error %v, subsequent commands %d, active cast %d", err, followups.Load(), c.ActiveCastID())
	}
}

// TestPromoteQueuedRelayClosesRetainedRelays is the BUG-2 regression: once the
// renderer is confirmed on the queued entry, every retained relay from earlier
// unconfirmed transitions is closed and the retention budget is released.
func TestPromoteQueuedRelayClosesRetainedRelays(t *testing.T) {
	const host = "192.0.2.10:9011"
	castURI := "http://192.0.2.10:9010/cast.m3u8"
	fake := newRoundNewFakeRenderer(t, castURI)
	controller := NewController(nil)
	t.Cleanup(func() { _ = controller.Stop(context.Background()) })
	if err := controller.Cast(t.Context(), fake.device(), "First", castURI, nil, false, nil); err != nil {
		t.Fatalf("Cast: %v", err)
	}

	var mu sync.Mutex
	closed := make(map[string]int)
	relay := func(name string) RelayFunc {
		return func(context.Context, string, map[string]string) (string, func(), error) {
			return "http://" + host + "/" + name + ".m3u8", func() {
				mu.Lock()
				closed[name]++
				mu.Unlock()
			}, nil
		}
	}

	// The renderer cannot report its track, so each preload retains the relay
	// it supersedes until the session holds the maximum number.
	fake.failPosition.Store(true)
	for i := 0; roundNewRetainedCount(t, controller) < maxRetainedRelays; i++ {
		if i > maxRetainedRelays*2 {
			t.Fatalf("retained relays stuck at %d, want %d", roundNewRetainedCount(t, controller), maxRetainedRelays)
		}
		name := fmt.Sprintf("fill%d", i)
		if err := controller.SetNext(t.Context(), name, "rtsp://example.test/"+name, nil, true, relay(name)); err != nil {
			t.Fatalf("SetNext %s: %v", name, err)
		}
	}
	queued := roundNewQueuedURI(t, controller)
	if queued == "" {
		t.Fatal("no queued relay before the promotion")
	}
	if got := roundNewRetainedCount(t, controller); got != maxRetainedRelays {
		t.Fatalf("retained relays = %d, want %d", got, maxRetainedRelays)
	}

	// The renderer now reports the queued entry as playing.
	fake.failPosition.Store(false)
	fake.trackURI.Store(queued)
	if err := controller.SetNext(t.Context(), "after", "rtsp://example.test/after", nil, true, relay("after")); err != nil {
		t.Fatalf("SetNext after promotion: %v", err)
	}
	if got := roundNewRetainedCount(t, controller); got != 0 {
		t.Fatalf("retained relays after promotion = %d, want 0", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for i := 0; i < maxRetainedRelays; i++ {
		name := fmt.Sprintf("fill%d", i)
		if closed[name] != 1 {
			t.Errorf("retained relay %s closed %d times, want 1", name, closed[name])
		}
	}
}
