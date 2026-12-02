package dlna

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// wave4SOAPAction extracts the action name from a SOAP request.
func wave4SOAPAction(req *http.Request) string {
	_, action, _ := strings.Cut(strings.Trim(req.Header.Get("SOAPAction"), `"`), "#")
	return action
}

// wave4DelayedErrContext parks Err until release is closed once delay is set.
// A coalesced Stop consults ctx.Err() right after a canceled leader wakes it,
// so this gives the test a deterministic point to slip a replacement Cast in
// between the leader's restore and the waiter's retry.
type wave4DelayedErrContext struct {
	context.Context
	delay   atomic.Bool
	release chan struct{}
}

func (c *wave4DelayedErrContext) Err() error {
	if c.delay.Load() {
		<-c.release
	}
	return c.Context.Err()
}

// TestCoalescedStopLiveWaitersFinishRestoredCast is the P1 regression: a Stop
// leader canceled while the command gate is held must restore the still-live
// cast without failing the coalesced waiters that are still waiting for that
// cast to stop. Both a bound and an unbound live waiter have to complete the
// teardown themselves.
func TestCoalescedStopLiveWaitersFinishRestoredCast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopCalls atomic.Int32
		gateHeld := make(chan struct{})
		releaseGate := make(chan struct{})
		resumeGate := sync.OnceFunc(func() { close(releaseGate) })
		defer resumeGate()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "SetVolume":
				// Hold the command gate until the test releases it. The
				// transport ignores the canceled command context, like a SOAP
				// request already in flight on the wire.
				close(gateHeld)
				<-releaseGate
			case "Stop":
				stopCalls.Add(1)
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		dev := Device{
			ID:                  "uuid:wave4-coalesced",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		if err := c.Cast(t.Context(), dev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		// Hold the command gate so every coalesced Stop has to wait before it
		// can tear the cast down.
		volumeDone := make(chan error, 1)
		go func() { volumeDone <- c.SetVolume(t.Context(), 30) }()
		receive(t, gateHeld)

		// The first Stop becomes the leader and blocks on the gate.
		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		defer cancelLeader()
		leaderDone := make(chan error, 1)
		go func() { leaderDone <- c.Stop(leaderCtx) }()
		synctest.Wait()
		if status := c.Status(); status.State != CastStopping {
			t.Fatalf("leader left status %+v, want the coalesced stop in flight", status)
		}

		// A bound and an unbound waiter join the same in-flight stop.
		boundCtx, cancelBound := context.WithCancel(t.Context())
		defer cancelBound()
		boundDone := make(chan error, 1)
		go func() { boundDone <- c.Stop(WithExpectedCastID(boundCtx, castID)) }()
		unboundDone := make(chan error, 1)
		go func() { unboundDone <- c.Stop(t.Context()) }()
		synctest.Wait()

		// Cancel only the leader. The cast keeps playing, so the live waiters
		// must finish the teardown instead of inheriting its cancellation.
		cancelLeader()
		synctest.Wait()
		if err := receive(t, leaderDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled leader returned %v, want context.Canceled", err)
		}
		if status := c.Status(); status.State != CastStopping {
			t.Fatalf("after the leader was canceled the status is %+v, want the surviving stop in flight", status)
		}
		if id := c.ActiveCastID(); id == 0 {
			t.Fatal("a canceled leader tore down a cast its live waiters were still stopping")
		}
		for name, done := range map[string]chan error{"bound": boundDone, "unbound": unboundDone} {
			select {
			case err := <-done:
				t.Fatalf("%s waiter returned before the gate was released: %v", name, err)
			default:
			}
		}

		// Release the gate: the surviving leader stops the restored cast and the
		// other waiter shares that result.
		resumeGate()
		synctest.Wait()
		_ = receive(t, volumeDone) // its command context was canceled with the cast
		if err := receive(t, boundDone); err != nil {
			t.Fatalf("bound waiter returned %v, want nil", err)
		}
		if err := receive(t, unboundDone); err != nil {
			t.Fatalf("unbound waiter returned %v, want nil", err)
		}
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("renderer received %d Stop commands, want exactly 1", got)
		}
		if status := c.Status(); status.State != CastIdle {
			t.Fatalf("final status = %+v, want CastIdle", status)
		}
		if id := c.ActiveCastID(); id != 0 {
			t.Fatalf("active cast ID = %d after Stop, want 0", id)
		}
	})
}

// TestCoalescedStopBoundWaiterYieldsToReplacementCast proves a bound waiter
// that wakes from a restored stop re-checks the generation before retrying: a
// replacement cast that took over in between must be left alone and reported
// as ErrNoActiveCast instead of being stopped by the stale waiter.
func TestCoalescedStopBoundWaiterYieldsToReplacementCast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopCalls atomic.Int32
		gateHeld := make(chan struct{})
		releaseGate := make(chan struct{})
		resumeGate := sync.OnceFunc(func() { close(releaseGate) })
		defer resumeGate()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "SetVolume":
				close(gateHeld)
				<-releaseGate
			case "Stop":
				stopCalls.Add(1)
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		liveDev := Device{
			ID:                  "uuid:wave4-old",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		nextDev := Device{ID: "uuid:wave4-new", AVTransportURL: "http://192.0.2.11/control"}
		if err := c.Cast(t.Context(), liveDev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		// Hold the command gate with an in-flight SetVolume.
		volumeDone := make(chan error, 1)
		go func() { volumeDone <- c.SetVolume(t.Context(), 30) }()
		receive(t, gateHeld)

		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		defer cancelLeader()
		leaderDone := make(chan error, 1)
		go func() { leaderDone <- c.Stop(leaderCtx) }()
		synctest.Wait()

		gated := &wave4DelayedErrContext{Context: context.WithoutCancel(t.Context()), release: make(chan struct{})}
		boundDone := make(chan error, 1)
		go func() { boundDone <- c.Stop(WithExpectedCastID(gated, castID)) }()
		synctest.Wait()

		// Cancel the leader: it restores the cast, and the bound waiter wakes
		// and parks in Err before it retries the stop.
		gated.delay.Store(true)
		cancelLeader()
		synctest.Wait()
		if err := receive(t, leaderDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled leader returned %v, want context.Canceled", err)
		}
		select {
		case err := <-boundDone:
			t.Fatalf("bound waiter returned before retrying: %v", err)
		default:
		}

		// A replacement cast takes over the lifecycle before the bound waiter
		// retries. It waits on the held gate, but its generation bump means the
		// waiter's bound cast no longer exists.
		replacementDone := make(chan error, 1)
		go func() {
			replacementDone <- c.Cast(t.Context(), nextDev, "Next", "http://192.0.2.21/live", nil, false, nil)
		}()
		synctest.Wait()
		if status := c.Status(); status.State != CastPreparing {
			t.Fatalf("replacement cast status = %+v, want CastPreparing", status)
		}

		close(gated.release)
		synctest.Wait()
		if err := receive(t, boundDone); !errors.Is(err, ErrNoActiveCast) {
			t.Fatalf("bound waiter retried against a replacement cast: %v, want ErrNoActiveCast", err)
		}

		resumeGate()
		synctest.Wait()
		if err := receive(t, replacementDone); err != nil {
			t.Fatalf("replacement Cast: %v", err)
		}
		_ = receive(t, volumeDone) // its command context was canceled with the old cast
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("renderer received %d Stop commands, want the superseded session stopped once", got)
		}
		if status := c.Status(); status.State != CastCasting {
			t.Fatalf("final status = %+v, want the replacement cast to keep playing", status)
		}
		if id := c.ActiveCastID(); id == 0 || id == castID {
			t.Fatalf("active cast ID = %d, want the replacement session", id)
		}
	})
}

// TestWave4LaneJ1BoundStopFollowsTwoCanceledLeaders parks a bound waiter while
// two consecutive Stop leaders are canceled and restore the same session under
// new request IDs (1 -> 2 -> 3). The waiter must still target that session by
// its stable origin ID, finish the teardown with exactly one SOAP Stop, and
// report nil.
func TestWave4LaneJ1BoundStopFollowsTwoCanceledLeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopCalls atomic.Int32
		gateHeld := make(chan struct{})
		releaseGate := make(chan struct{})
		resumeGate := sync.OnceFunc(func() { close(releaseGate) })
		defer resumeGate()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "SetVolume":
				close(gateHeld)
				<-releaseGate
			case "Stop":
				stopCalls.Add(1)
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		dev := Device{
			ID:                  "uuid:wave4-two-leaders",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		if err := c.Cast(t.Context(), dev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		// Hold the command gate so every Stop has to wait before it can tear
		// the cast down.
		volumeDone := make(chan error, 1)
		go func() { volumeDone <- c.SetVolume(t.Context(), 30) }()
		receive(t, gateHeld)

		leader1Ctx, cancelLeader1 := context.WithCancel(t.Context())
		defer cancelLeader1()
		leader1Done := make(chan error, 1)
		go func() { leader1Done <- c.Stop(leader1Ctx) }()
		synctest.Wait()

		gated := &wave4DelayedErrContext{Context: context.WithoutCancel(t.Context()), release: make(chan struct{})}
		boundDone := make(chan error, 1)
		go func() { boundDone <- c.Stop(WithExpectedCastID(gated, castID)) }()
		synctest.Wait()

		// Cancel the first leader: it restores the cast under a new generation
		// and the bound waiter parks in Err before it retries.
		gated.delay.Store(true)
		cancelLeader1()
		synctest.Wait()
		if err := receive(t, leader1Done); !errors.Is(err, context.Canceled) {
			t.Fatalf("first leader returned %v, want context.Canceled", err)
		}
		if id := c.ActiveCastID(); id != castID {
			t.Fatalf("after the first restore ActiveCastID = %d, want the stable %d", id, castID)
		}
		select {
		case err := <-boundDone:
			t.Fatalf("bound waiter returned before the second leader: %v", err)
		default:
		}

		// The second leader is canceled and restores the same session again.
		// The parked bound waiter still has not run; its expected ID remains
		// the stable origin, so it must not be rejected as stale.
		leader2Ctx, cancelLeader2 := context.WithCancel(t.Context())
		defer cancelLeader2()
		leader2Done := make(chan error, 1)
		go func() { leader2Done <- c.Stop(leader2Ctx) }()
		synctest.Wait()
		cancelLeader2()
		synctest.Wait()
		if err := receive(t, leader2Done); !errors.Is(err, context.Canceled) {
			t.Fatalf("second leader returned %v, want context.Canceled", err)
		}
		if id := c.ActiveCastID(); id != castID {
			t.Fatalf("after the second restore ActiveCastID = %d, want the stable %d", id, castID)
		}

		// Resume the waiter: it becomes the next leader and finishes the
		// teardown of the same cast once the gate is released.
		close(gated.release)
		synctest.Wait()
		select {
		case err := <-boundDone:
			t.Fatalf("bound waiter returned while the gate was still held: %v", err)
		default:
		}
		if status := c.Status(); status.State != CastStopping {
			t.Fatalf("after the resumed waiter took over the status is %+v, want CastStopping", status)
		}
		resumeGate()
		synctest.Wait()
		_ = receive(t, volumeDone) // its command context was canceled with the cast
		if err := receive(t, boundDone); err != nil {
			t.Fatalf("bound waiter returned %v after two restores, want nil", err)
		}
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("renderer received %d Stop commands, want exactly 1", got)
		}
		if status := c.Status(); status.State != CastIdle {
			t.Fatalf("final status = %+v, want CastIdle", status)
		}
		if id := c.ActiveCastID(); id != 0 {
			t.Fatalf("active cast ID = %d after Stop, want 0", id)
		}
	})
}

// TestWave4LaneJ1BoundStopReceivesEventualTeardown parks a bound waiter after a
// canceled leader restored its cast, then lets a second coalesced leader finish
// the teardown. The parked waiter missed the attempt that actually stopped the
// cast, so it must receive that attempt's successful result instead of failing
// with ErrNoActiveCast.
func TestWave4LaneJ1BoundStopReceivesEventualTeardown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopCalls atomic.Int32
		gateHeld := make(chan struct{})
		releaseGate := make(chan struct{})
		resumeGate := sync.OnceFunc(func() { close(releaseGate) })
		defer resumeGate()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "SetVolume":
				close(gateHeld)
				<-releaseGate
			case "Stop":
				stopCalls.Add(1)
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		dev := Device{
			ID:                  "uuid:wave4-eventual-teardown",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		if err := c.Cast(t.Context(), dev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		volumeDone := make(chan error, 1)
		go func() { volumeDone <- c.SetVolume(t.Context(), 30) }()
		receive(t, gateHeld)

		leader1Ctx, cancelLeader1 := context.WithCancel(t.Context())
		defer cancelLeader1()
		leader1Done := make(chan error, 1)
		go func() { leader1Done <- c.Stop(leader1Ctx) }()
		synctest.Wait()

		gated := &wave4DelayedErrContext{Context: context.WithoutCancel(t.Context()), release: make(chan struct{})}
		boundDone := make(chan error, 1)
		go func() { boundDone <- c.Stop(WithExpectedCastID(gated, castID)) }()
		synctest.Wait()

		gated.delay.Store(true)
		cancelLeader1()
		synctest.Wait()
		if err := receive(t, leader1Done); !errors.Is(err, context.Canceled) {
			t.Fatalf("first leader returned %v, want context.Canceled", err)
		}

		// Free the command gate; the waiter stays parked on its own context.
		resumeGate()
		synctest.Wait()
		_ = receive(t, volumeDone)

		// A second leader now completes the teardown while the waiter is still
		// parked, so the waiter never observes that attempt directly.
		finalDone := make(chan error, 1)
		go func() { finalDone <- c.Stop(t.Context()) }()
		synctest.Wait()
		if err := receive(t, finalDone); err != nil {
			t.Fatalf("second leader returned %v, want nil", err)
		}
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("renderer received %d Stop commands, want exactly 1", got)
		}
		if status := c.Status(); status.State != CastIdle {
			t.Fatalf("status after the second leader = %+v, want CastIdle", status)
		}
		select {
		case err := <-boundDone:
			t.Fatalf("bound waiter returned before it was released: %v", err)
		default:
		}

		// Releasing the waiter must surface the completed teardown's result,
		// not ErrNoActiveCast for a cast that was in fact stopped.
		close(gated.release)
		synctest.Wait()
		if err := receive(t, boundDone); err != nil {
			t.Fatalf("bound waiter returned %v after the cast was stopped, want nil", err)
		}
		if status := c.Status(); status.State != CastIdle {
			t.Fatalf("final status = %+v, want CastIdle", status)
		}
		if id := c.ActiveCastID(); id != 0 {
			t.Fatalf("active cast ID = %d after Stop, want 0", id)
		}
	})
}

// TestWave4LaneJ1UnboundStopYieldsToReplacementCast parks an unbound waiter
// after a canceled leader restored the old cast, then lets a replacement Cast
// take over completely. The stale waiter must not start another Stop, must not
// cancel the replacement, and must report the old session's completed
// supersession as success.
func TestWave4LaneJ1UnboundStopYieldsToReplacementCast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopCalls atomic.Int32
		gateHeld := make(chan struct{})
		releaseGate := make(chan struct{})
		resumeGate := sync.OnceFunc(func() { close(releaseGate) })
		defer resumeGate()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "SetVolume":
				close(gateHeld)
				<-releaseGate
			case "Stop":
				stopCalls.Add(1)
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		liveDev := Device{
			ID:                  "uuid:wave4-old",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		nextDev := Device{ID: "uuid:wave4-new", AVTransportURL: "http://192.0.2.11/control"}
		if err := c.Cast(t.Context(), liveDev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		volumeDone := make(chan error, 1)
		go func() { volumeDone <- c.SetVolume(t.Context(), 30) }()
		receive(t, gateHeld)

		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		defer cancelLeader()
		leaderDone := make(chan error, 1)
		go func() { leaderDone <- c.Stop(leaderCtx) }()
		synctest.Wait()

		gated := &wave4DelayedErrContext{Context: context.WithoutCancel(t.Context()), release: make(chan struct{})}
		unboundDone := make(chan error, 1)
		go func() { unboundDone <- c.Stop(gated) }()
		synctest.Wait()

		// Cancel the leader: it restores the old cast, and the unbound waiter
		// parks in Err before retrying.
		gated.delay.Store(true)
		cancelLeader()
		synctest.Wait()
		if err := receive(t, leaderDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled leader returned %v, want context.Canceled", err)
		}
		select {
		case err := <-unboundDone:
			t.Fatalf("unbound waiter returned before retrying: %v", err)
		default:
		}

		// A replacement cast takes over the lifecycle while the waiter is
		// parked. It is blocked on the held gate and must proceed untouched.
		replacementDone := make(chan error, 1)
		go func() {
			replacementDone <- c.Cast(t.Context(), nextDev, "Next", "http://192.0.2.21/live", nil, false, nil)
		}()
		synctest.Wait()
		if status := c.Status(); status.State != CastPreparing {
			t.Fatalf("replacement cast status = %+v, want CastPreparing", status)
		}
		resumeGate()
		synctest.Wait()
		if err := receive(t, replacementDone); err != nil {
			t.Fatalf("replacement Cast: %v", err)
		}
		_ = receive(t, volumeDone) // its command context was canceled with the old cast
		replacementID := c.ActiveCastID()
		if replacementID == 0 || replacementID == castID {
			t.Fatalf("active cast ID = %d, want the replacement session", replacementID)
		}
		if status := c.Status(); status.State != CastCasting {
			t.Fatalf("status before the stale waiter resumes = %+v, want CastCasting", status)
		}

		// The stale unbound waiter must report success without touching the
		// replacement cast.
		close(gated.release)
		synctest.Wait()
		if err := receive(t, unboundDone); err != nil {
			t.Fatalf("stale unbound waiter returned %v, want nil", err)
		}
		if status := c.Status(); status.State != CastCasting {
			t.Fatalf("stale unbound waiter changed status to %+v, want the replacement CastCasting", status)
		}
		if id := c.ActiveCastID(); id != replacementID {
			t.Fatalf("stale unbound waiter changed the active cast ID to %d, want %d", id, replacementID)
		}
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("renderer received %d Stop commands, want only the superseded session's 1", got)
		}
	})
}

// TestWave4LaneJ1SSDPRejectsMalformedStartLineAndHeaderOWS proves the receiver
// only accepts an exact, case-sensitive M-SEARCH start line separated by ASCII
// SP/HTAB, and only treats SP/HTAB as OWS around MAN and ST. Unicode NBSP is
// not whitespace in HTTP and must not make a malformed search look valid.
func TestWave4LaneJ1SSDPRejectsMalformedStartLineAndHeaderOWS(t *testing.T) {
	receiver := &Receiver{FriendlyName: "OWS TV", ListenAddr: "127.0.0.1:0", DisableSSDP: true}
	if _, err := receiver.Start(t.Context()); err != nil {
		t.Fatalf("Receiver.Start: %v", err)
	}
	t.Cleanup(func() {
		if err := receiver.Stop(); err != nil {
			t.Errorf("Receiver.Stop: %v", err)
		}
	})
	run := round58aRun(t, receiver)

	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen SSDP socket: %v", err)
	}
	client, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		_ = server.Close()
		t.Fatalf("listen client socket: %v", err)
	}
	t.Cleanup(func() {
		_ = server.Close()
		_ = client.Close()
	})
	var workers sync.WaitGroup
	workers.Go(func() { run.serveSSDP(ssdpListener{conn: server}) })
	t.Cleanup(func() {
		_ = server.Close()
		workers.Wait()
	})
	serverAddr := server.LocalAddr().(*net.UDPAddr)

	const nbsp = string(rune(0x00A0))
	malformed := []string{
		// Unicode whitespace is not a start-line separator.
		"M-SEARCH" + nbsp + "* HTTP/1.1\r\nMAN: \"ssdp:discover\"\r\nST: " + avTransportType + "\r\n\r\n",
		// HTTP methods and version tokens are case-sensitive.
		"m-search * HTTP/1.1\r\nMAN: \"ssdp:discover\"\r\nST: " + avTransportType + "\r\n\r\n",
		"M-SEARCH * http/1.1\r\nMAN: \"ssdp:discover\"\r\nST: " + avTransportType + "\r\n\r\n",
		// NBSP is not OWS around MAN or ST.
		"M-SEARCH * HTTP/1.1\r\nMAN:" + nbsp + "\"ssdp:discover\"\r\nST: " + avTransportType + "\r\n\r\n",
		"M-SEARCH * HTTP/1.1\r\nMAN: \"ssdp:discover\"\r\nST: " + nbsp + avTransportType + "\r\n\r\n",
		"M-SEARCH * HTTP/1.1\r\nMAN: \"ssdp:discover\"\r\nST: " + avTransportType + nbsp + "\r\n\r\n",
	}
	for _, packet := range malformed {
		if _, err := client.WriteToUDP([]byte(packet), serverAddr); err != nil {
			t.Fatalf("send malformed M-SEARCH: %v", err)
		}
	}
	if err := client.SetReadDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 65535)
	if n, _, err := client.ReadFromUDP(buffer); err == nil {
		t.Fatalf("receiver answered a malformed M-SEARCH: %q", buffer[:n])
	}

	// ASCII SP and HTAB remain valid OWS in the start line and MAN/ST values.
	const trailing = " \t"
	valid := "M-SEARCH * HTTP/1.1" + trailing + "\r\n" +
		"HOST: 239.255.255.250:1900\r\n" +
		"MAN: \"ssdp:discover\"" + trailing + "\r\n" +
		"MX: 1\r\n" +
		"ST: " + avTransportType + trailing + "\r\n\r\n"
	if _, err := client.WriteToUDP([]byte(valid), serverAddr); err != nil {
		t.Fatalf("send M-SEARCH with ASCII OWS: %v", err)
	}
	if err := client.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	n, _, err := client.ReadFromUDP(buffer)
	if err != nil {
		t.Fatalf("read M-SEARCH reply: %v", err)
	}
	reply := string(buffer[:n])
	if !strings.HasPrefix(reply, "HTTP/1.1 200 OK\r\n") || !strings.Contains(reply, "\r\nST: "+avTransportType+"\r\n") {
		t.Fatalf("reply to an ASCII-OWS M-SEARCH = %q", reply)
	}
}

// TestWave4LaneJ1SSDPLocationTrimsOnlyHTTPOWS pins that ssdpLocation trims SP
// and HTAB but leaves every other byte, including NBSP, in the LOCATION value.
func TestWave4LaneJ1SSDPLocationTrimsOnlyHTTPOWS(t *testing.T) {
	const nbsp = string(rune(0x00A0))
	location := "http://192.0.2.1:8080/description.xml"
	for name, suffix := range map[string]string{"space": " ", "tab": "\t", "mixed": " \t"} {
		t.Run(name, func(t *testing.T) {
			packet := "HTTP/1.1 200 OK\r\nLOCATION: " + location + suffix + "\r\nST: upnp:rootdevice\r\n\r\n"
			if got := ssdpLocation([]byte(packet)); got != location {
				t.Fatalf("ssdpLocation = %q, want the SP/HTAB-trimmed LOCATION", got)
			}
		})
	}
	t.Run("nbsp preserved", func(t *testing.T) {
		packet := "HTTP/1.1 200 OK\r\nLOCATION: " + location + nbsp + "\r\nST: upnp:rootdevice\r\n\r\n"
		if got, want := ssdpLocation([]byte(packet)), location+nbsp; got != want {
			t.Fatalf("ssdpLocation = %q, want %q (NBSP is not OWS)", got, want)
		}
	})
	t.Run("nbsp status line rejected", func(t *testing.T) {
		packet := "HTTP/1.1" + nbsp + "200 OK\r\nLOCATION: " + location + "\r\n\r\n"
		if got := ssdpLocation([]byte(packet)); got != "" {
			t.Fatalf("ssdpLocation = %q, want no LOCATION for a non-ASCII-OWS status line", got)
		}
	})
}

// TestSSDPLocationTrimsTrailingOWS pins that an M-SEARCH response LOCATION is
// trimmed before it is fetched. textproto keeps trailing OWS, and a trailing
// space turns the description URL into ".../description.xml%20".
func TestSSDPLocationTrimsTrailingOWS(t *testing.T) {
	for name, suffix := range map[string]string{"space": " ", "tab": "\t", "mixed": " \t"} {
		t.Run(name, func(t *testing.T) {
			packet := "HTTP/1.1 200 OK\r\n" +
				"LOCATION: http://192.0.2.1:8080/description.xml" + suffix + "\r\n" +
				"ST: upnp:rootdevice" + suffix + "\r\n\r\n"
			if got := ssdpLocation([]byte(packet)); got != "http://192.0.2.1:8080/description.xml" {
				t.Fatalf("ssdpLocation = %q, want the trimmed LOCATION", got)
			}
		})
	}
}

// TestDiscoverAtTrimsTrailingLocationOWS is the end-to-end discovery half: a
// renderer answering M-SEARCH with a trailing space in LOCATION must still be
// discovered, while the HTTP server rejects the escaped "/description.xml%20"
// path the untrimmed URL would produce.
func TestDiscoverAtTrimsTrailingLocationOWS(t *testing.T) {
	for name, suffix := range map[string]string{"space": " ", "tab": "\t"} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != descriptionPath {
					http.NotFound(w, r)
					return
				}
				fmt.Fprintf(w, "<root><device><UDN>uuid:wave4-ows</UDN><friendlyName>OWS TV</friendlyName><serviceList>"+
					"<service><serviceType>%s</serviceType><controlURL>/control</controlURL></service></serviceList></device></root>",
					avTransportType)
			}))
			defer server.Close()

			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				buffer := make([]byte, 2048)
				for {
					n, sender, err := conn.ReadFromUDP(buffer)
					if err != nil {
						return
					}
					_, header, err := readSSDPPacket(buffer[:n])
					if err != nil {
						return
					}
					response := "HTTP/1.1 200 OK\r\n" +
						"LOCATION: " + server.URL + descriptionPath + suffix + "\r\n" +
						"ST: " + header.Get("ST") + suffix + "\r\n" +
						"USN: uuid:wave4-ows::" + header.Get("ST") + "\r\n\r\n"
					_, _ = conn.WriteToUDP([]byte(response), sender)
				}
			}()

			devices, err := discoverAt(t.Context(), server.Client(), 2*time.Second, conn.LocalAddr().String(), nil)
			_ = conn.Close()
			receive(t, done)
			if err != nil || len(devices) != 1 || devices[0].ID != "uuid:wave4-ows" {
				t.Fatalf("discovery with a trailing LOCATION OWS = %+v, %v", devices, err)
			}
		})
	}
}

// TestReceiverSSDPAcceptsTrailingOWS proves the receiver answers an M-SEARCH
// whose request line, MAN and ST carry trailing OWS, and still ignores
// malformed request lines (extra tokens, HTTP/1.0).
func TestReceiverSSDPAcceptsTrailingOWS(t *testing.T) {
	receiver := &Receiver{FriendlyName: "OWS TV", ListenAddr: "127.0.0.1:0", DisableSSDP: true}
	if _, err := receiver.Start(t.Context()); err != nil {
		t.Fatalf("Receiver.Start: %v", err)
	}
	t.Cleanup(func() {
		if err := receiver.Stop(); err != nil {
			t.Errorf("Receiver.Stop: %v", err)
		}
	})
	run := round58aRun(t, receiver)

	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen SSDP socket: %v", err)
	}
	client, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		_ = server.Close()
		t.Fatalf("listen client socket: %v", err)
	}
	t.Cleanup(func() {
		_ = server.Close()
		_ = client.Close()
	})
	var workers sync.WaitGroup
	workers.Go(func() { run.serveSSDP(ssdpListener{conn: server}) })
	t.Cleanup(func() {
		_ = server.Close()
		workers.Wait()
	})
	serverAddr := server.LocalAddr().(*net.UDPAddr)

	// Malformed searches target a different service type, so a stale reply to
	// one of them cannot be mistaken for the reply to the valid search below.
	for _, packet := range []string{
		"M-SEARCH * HTTP/1.1 EXTRA TOKENS\r\nMAN: \"ssdp:discover\"\r\nST: " + renderingControlType + "\r\n\r\n",
		"M-SEARCH * HTTP/1.0\r\nMAN: \"ssdp:discover\"\r\nST: " + renderingControlType + "\r\n\r\n",
	} {
		if _, err := client.WriteToUDP([]byte(packet), serverAddr); err != nil {
			t.Fatalf("send malformed M-SEARCH: %v", err)
		}
	}
	if err := client.SetReadDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 65535)
	if n, _, err := client.ReadFromUDP(buffer); err == nil {
		t.Fatalf("receiver answered a malformed M-SEARCH: %q", buffer[:n])
	}

	const trailing = " \t"
	valid := "M-SEARCH * HTTP/1.1" + trailing + "\r\n" +
		"HOST: 239.255.255.250:1900\r\n" +
		"MAN: \"ssdp:discover\"" + trailing + "\r\n" +
		"MX: 1\r\n" +
		"ST: " + avTransportType + trailing + "\r\n\r\n"
	if _, err := client.WriteToUDP([]byte(valid), serverAddr); err != nil {
		t.Fatalf("send M-SEARCH with trailing OWS: %v", err)
	}
	if err := client.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	n, _, err := client.ReadFromUDP(buffer)
	if err != nil {
		t.Fatalf("read M-SEARCH reply: %v", err)
	}
	reply := string(buffer[:n])
	if !strings.HasPrefix(reply, "HTTP/1.1 200 OK\r\n") || !strings.Contains(reply, "\r\nST: "+avTransportType+"\r\n") {
		t.Fatalf("reply to a trailing-OWS M-SEARCH = %q", reply)
	}
}

// TestWave4LaneJ1CReplacementCastKeepsExplicitStopResult is the P1 regression
// for a replacement Cast clearing the in-flight Stop record: a bound waiter
// parked behind a canceled Stop must still join the explicit Stop that owns the
// old session's teardown, even after a replacement Cast clears
// Controller.stopping, and receive that Stop's wrapped renderer error.
func TestWave4LaneJ1CReplacementCastKeepsExplicitStopResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rendererErr := errors.New("wave4-j1c renderer stop failed")
		var stopCalls atomic.Int32
		gateHeld := make(chan struct{})
		releaseGate := make(chan struct{})
		resumeGate := sync.OnceFunc(func() { close(releaseGate) })
		defer resumeGate()
		stopStarted := make(chan struct{})
		releaseStop := make(chan struct{})
		resumeStop := sync.OnceFunc(func() { close(releaseStop) })
		defer resumeStop()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "SetVolume":
				close(gateHeld)
				<-releaseGate
			case "Stop":
				stopCalls.Add(1)
				close(stopStarted)
				<-releaseStop
				return nil, rendererErr
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		liveDev := Device{
			ID:                  "uuid:wave4-j1c-old",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		nextDev := Device{ID: "uuid:wave4-j1c-new", AVTransportURL: "http://192.0.2.11/control"}
		if err := c.Cast(t.Context(), liveDev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		// Hold the command gate so the first Stop has to wait before it can
		// tear the cast down.
		volumeDone := make(chan error, 1)
		go func() { volumeDone <- c.SetVolume(t.Context(), 30) }()
		receive(t, gateHeld)

		leader1Ctx, cancelLeader1 := context.WithCancel(t.Context())
		defer cancelLeader1()
		leader1Done := make(chan error, 1)
		go func() { leader1Done <- c.Stop(leader1Ctx) }()
		synctest.Wait()

		gated := &wave4DelayedErrContext{Context: context.WithoutCancel(t.Context()), release: make(chan struct{})}
		boundDone := make(chan error, 1)
		go func() { boundDone <- c.Stop(WithExpectedCastID(gated, castID)) }()
		synctest.Wait()

		// Cancel the first leader: it restores the cast and the bound waiter
		// parks in Err before it retries.
		gated.delay.Store(true)
		cancelLeader1()
		synctest.Wait()
		if err := receive(t, leader1Done); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled leader returned %v, want context.Canceled", err)
		}
		if id := c.ActiveCastID(); id != castID {
			t.Fatalf("after the restore ActiveCastID = %d, want the stable %d", id, castID)
		}

		// A second Stop takes over and blocks in its SOAP call once the gate
		// frees.
		secondDone := make(chan error, 1)
		go func() { secondDone <- c.Stop(t.Context()) }()
		synctest.Wait()
		resumeGate()
		synctest.Wait()
		receive(t, stopStarted)
		_ = receive(t, volumeDone) // its command context was canceled with the cast
		if status := c.Status(); status.State != CastStopping {
			t.Fatalf("status with the second stop in flight = %+v, want CastStopping", status)
		}

		// A replacement Cast takes over while the second Stop is still in its
		// SOAP call. It clears c.stopping so stops of the new cast start a
		// fresh attempt, and waits for the command gate.
		replacementDone := make(chan error, 1)
		go func() {
			replacementDone <- c.Cast(t.Context(), nextDev, "Next", "http://192.0.2.21/live", nil, false, nil)
		}()
		synctest.Wait()
		if status := c.Status(); status.State != CastPreparing {
			t.Fatalf("replacement cast status = %+v, want CastPreparing", status)
		}

		// Releasing the bound waiter must not make it fall back to
		// ErrNoActiveCast: the explicit Stop still owns the old session.
		close(gated.release)
		synctest.Wait()
		select {
		case err := <-boundDone:
			t.Fatalf("bound waiter returned before the second Stop finished: %v", err)
		default:
		}

		// The renderer rejects the stop. The waiter must report the second
		// Stop's wrapped error, not the raw transport error.
		resumeStop()
		synctest.Wait()
		leaderErr := receive(t, secondDone)
		if !errors.Is(leaderErr, rendererErr) || !strings.Contains(leaderErr.Error(), "停止投屏失败") {
			t.Fatalf("second Stop returned %v, want the wrapped renderer error", leaderErr)
		}
		waiterErr := receive(t, boundDone)
		if errors.Is(waiterErr, ErrNoActiveCast) {
			t.Fatal("bound waiter returned ErrNoActiveCast although the explicit Stop failed")
		}
		if !errors.Is(waiterErr, rendererErr) || !strings.Contains(waiterErr.Error(), "停止投屏失败") {
			t.Fatalf("bound waiter returned %v, want the same wrapped renderer error as the Stop leader", waiterErr)
		}
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("renderer received %d Stop commands, want exactly the second Stop's 1", got)
		}

		// The replacement cast proceeds untouched.
		if err := receive(t, replacementDone); err != nil {
			t.Fatalf("replacement Cast: %v", err)
		}
		if status := c.Status(); status.State != CastCasting {
			t.Fatalf("final status = %+v, want the replacement CastCasting", status)
		}
		if id := c.ActiveCastID(); id == 0 || id == castID {
			t.Fatalf("active cast ID = %d, want the replacement session", id)
		}
	})
}

// TestWave4LaneJ1CCloseKeepsCompletedStopResult is the P1 regression: a bound
// waiter that followed a session whose winning Stop already recorded a renderer
// error must receive that error even after Close() was called while the waiter
// was still parked.
func TestWave4LaneJ1CCloseKeepsCompletedStopResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rendererErr := errors.New("wave4-j1c renderer stop failed")
		gateHeld := make(chan struct{})
		releaseGate := make(chan struct{})
		resumeGate := sync.OnceFunc(func() { close(releaseGate) })
		defer resumeGate()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "SetVolume":
				close(gateHeld)
				<-releaseGate
			case "Stop":
				return nil, rendererErr
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		dev := Device{
			ID:                  "uuid:wave4-j1c-close",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		if err := c.Cast(t.Context(), dev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		volumeDone := make(chan error, 1)
		go func() { volumeDone <- c.SetVolume(t.Context(), 30) }()
		receive(t, gateHeld)

		leader1Ctx, cancelLeader1 := context.WithCancel(t.Context())
		defer cancelLeader1()
		leader1Done := make(chan error, 1)
		go func() { leader1Done <- c.Stop(leader1Ctx) }()
		synctest.Wait()

		gated := &wave4DelayedErrContext{Context: context.WithoutCancel(t.Context()), release: make(chan struct{})}
		boundDone := make(chan error, 1)
		go func() { boundDone <- c.Stop(WithExpectedCastID(gated, castID)) }()
		synctest.Wait()

		gated.delay.Store(true)
		cancelLeader1()
		synctest.Wait()
		if err := receive(t, leader1Done); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled leader returned %v, want context.Canceled", err)
		}

		// A winning Stop finishes the teardown with a renderer error while the
		// waiter is still parked.
		winnerDone := make(chan error, 1)
		go func() { winnerDone <- c.Stop(t.Context()) }()
		synctest.Wait()
		resumeGate()
		synctest.Wait()
		_ = receive(t, volumeDone) // its command context was canceled with the cast
		winnerErr := receive(t, winnerDone)
		if !errors.Is(winnerErr, rendererErr) || !strings.Contains(winnerErr.Error(), "停止投屏失败") {
			t.Fatalf("winning Stop returned %v, want the wrapped renderer error", winnerErr)
		}
		select {
		case err := <-boundDone:
			t.Fatalf("bound waiter returned before it was released: %v", err)
		default:
		}

		// Close must not erase the session's completed result.
		c.Close()
		close(gated.release)
		synctest.Wait()
		waiterErr := receive(t, boundDone)
		if waiterErr == nil {
			t.Fatal("bound waiter returned nil after Close, want the completed renderer error")
		}
		if !errors.Is(waiterErr, rendererErr) || !strings.Contains(waiterErr.Error(), "停止投屏失败") {
			t.Fatalf("bound waiter returned %v, want the completed wrapped renderer error", waiterErr)
		}
	})
}

// TestWave4LaneJ1CUnboundWaiterIgnoresReplacementStopError is the P1
// regression: when a replacement Cast retires the old session and its
// best-effort Stop fails, an unbound waiter parked on the old session must
// report success (the replacement keeps playing), never the old renderer's
// error.
func TestWave4LaneJ1CUnboundWaiterIgnoresReplacementStopError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rendererErr := errors.New("wave4-j1c renderer stop failed")
		var stopCalls atomic.Int32
		gateHeld := make(chan struct{})
		releaseGate := make(chan struct{})
		resumeGate := sync.OnceFunc(func() { close(releaseGate) })
		defer resumeGate()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "SetVolume":
				close(gateHeld)
				<-releaseGate
			case "Stop":
				stopCalls.Add(1)
				return nil, rendererErr
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		liveDev := Device{
			ID:                  "uuid:wave4-j1c-superseded",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		nextDev := Device{ID: "uuid:wave4-j1c-replacement", AVTransportURL: "http://192.0.2.11/control"}
		if err := c.Cast(t.Context(), liveDev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		volumeDone := make(chan error, 1)
		go func() { volumeDone <- c.SetVolume(t.Context(), 30) }()
		receive(t, gateHeld)

		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		defer cancelLeader()
		leaderDone := make(chan error, 1)
		go func() { leaderDone <- c.Stop(leaderCtx) }()
		synctest.Wait()

		gated := &wave4DelayedErrContext{Context: context.WithoutCancel(t.Context()), release: make(chan struct{})}
		unboundDone := make(chan error, 1)
		go func() { unboundDone <- c.Stop(gated) }()
		synctest.Wait()

		gated.delay.Store(true)
		cancelLeader()
		synctest.Wait()
		if err := receive(t, leaderDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled leader returned %v, want context.Canceled", err)
		}

		// The replacement Cast takes over while the waiter is parked. Its
		// best-effort Stop of the old renderer fails, but the replacement keeps
		// playing.
		replacementDone := make(chan error, 1)
		go func() {
			replacementDone <- c.Cast(t.Context(), nextDev, "Next", "http://192.0.2.21/live", nil, false, nil)
		}()
		synctest.Wait()
		resumeGate()
		synctest.Wait()
		_ = receive(t, volumeDone) // its command context was canceled with the old cast
		if err := receive(t, replacementDone); err != nil {
			t.Fatalf("replacement Cast: %v", err)
		}
		replacementID := c.ActiveCastID()
		if replacementID == 0 || replacementID == castID {
			t.Fatalf("active cast ID = %d, want the replacement session", replacementID)
		}
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("renderer received %d Stop commands, want the old session's failing 1", got)
		}

		// The parked unbound waiter must report success, not the replacement's
		// best-effort old-renderer error.
		close(gated.release)
		synctest.Wait()
		if err := receive(t, unboundDone); err != nil {
			t.Fatalf("parked unbound waiter returned %v, want nil", err)
		}
		if status := c.Status(); status.State != CastCasting {
			t.Fatalf("final status = %+v, want the replacement CastCasting", status)
		}
		if id := c.ActiveCastID(); id != replacementID {
			t.Fatalf("active cast ID = %d after the waiter returned, want %d", id, replacementID)
		}
	})
}

// TestWave4LaneJ1CStopAfterCloseKeepsBinding is the P2 regression: a fresh
// bound Stop after Close has no session to target and must report
// ErrNoActiveCast for both zero and stale IDs, while an unbound Stop is a
// best-effort shutdown and still reports success.
func TestWave4LaneJ1CStopAfterCloseKeepsBinding(t *testing.T) {
	client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
	})})
	c := NewController(client)
	t.Cleanup(c.Close)
	c.SetPollInterval(time.Hour)
	dev := Device{ID: "uuid:wave4-j1c-closed", AVTransportURL: "http://192.0.2.10/control"}
	if err := c.Cast(t.Context(), dev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	staleID := c.ActiveCastID()
	if staleID == 0 {
		t.Fatal("Cast left no active cast")
	}
	c.Close()

	if err := c.Stop(WithExpectedCastID(t.Context(), 0)); !errors.Is(err, ErrNoActiveCast) {
		t.Fatalf("Stop after Close with expected cast 0 = %v, want ErrNoActiveCast", err)
	}
	if err := c.Stop(WithExpectedCastID(t.Context(), staleID)); !errors.Is(err, ErrNoActiveCast) {
		t.Fatalf("Stop after Close with stale cast %d = %v, want ErrNoActiveCast", staleID, err)
	}
	if err := c.Stop(t.Context()); err != nil {
		t.Fatalf("unbound Stop after Close = %v, want nil", err)
	}
}

// TestWave4LaneJ1CStopWaitsForExternalCleanup is the P2 regression: a bound
// waiter parked on a session the restored monitor retired after its own
// STOPPED report must not return success until external cleanup releases the
// device claim, and must honor its own context cancellation while waiting.
func TestWave4LaneJ1CStopWaitsForExternalCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gateHeld := make(chan struct{})
		releaseGate := make(chan struct{})
		resumeGate := sync.OnceFunc(func() { close(releaseGate) })
		defer resumeGate()
		cleanupStarted := make(chan struct{})
		releaseCleanup := make(chan struct{})
		resumeCleanup := sync.OnceFunc(func() { close(releaseCleanup) })
		defer resumeCleanup()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "SetVolume":
				close(gateHeld)
				<-releaseGate
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
			case "GetTransportInfo":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body: io.NopCloser(bytes.NewReader(BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
						"<CurrentTransportState>STOPPED</CurrentTransportState>"))),
					Request: req,
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
			}
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Millisecond)
		dev := Device{
			ID:                  "uuid:wave4-j1c-cleanup",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		if err := c.Cast(t.Context(), dev, "Live", "http://192.0.2.20/live", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return "http://192.0.2.30/relay", func() {
					close(cleanupStarted)
					<-releaseCleanup
				}, nil
			}); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		volumeDone := make(chan error, 1)
		go func() { volumeDone <- c.SetVolume(t.Context(), 30) }()
		receive(t, gateHeld)

		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		defer cancelLeader()
		leaderDone := make(chan error, 1)
		go func() { leaderDone <- c.Stop(leaderCtx) }()
		synctest.Wait()

		gatedA := &wave4DelayedErrContext{Context: context.WithoutCancel(t.Context()), release: make(chan struct{})}
		waiterA := make(chan error, 1)
		go func() { waiterA <- c.Stop(WithExpectedCastID(gatedA, castID)) }()
		waiterBCtx, cancelWaiterB := context.WithCancel(t.Context())
		defer cancelWaiterB()
		gatedB := &wave4DelayedErrContext{Context: waiterBCtx, release: make(chan struct{})}
		waiterB := make(chan error, 1)
		go func() { waiterB <- c.Stop(WithExpectedCastID(gatedB, castID)) }()
		synctest.Wait()

		// Cancel the leader: both waiters park in Err while the cast keeps
		// playing under a restored monitor.
		gatedA.delay.Store(true)
		gatedB.delay.Store(true)
		cancelLeader()
		synctest.Wait()
		if err := receive(t, leaderDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled leader returned %v, want context.Canceled", err)
		}

		// Free the command gate; the restored monitor reports STOPPED twice and
		// retires the session, then blocks in relay cleanup while still holding
		// the device claim.
		resumeGate()
		synctest.Wait()
		_ = receive(t, volumeDone) // its command context was canceled with the cast
		receive(t, cleanupStarted)

		// Both waiters now join the external retirement, but must stay blocked
		// until cleanup releases the device claim.
		close(gatedA.release)
		close(gatedB.release)
		synctest.Wait()
		for name, done := range map[string]chan error{"A": waiterA, "B": waiterB} {
			select {
			case err := <-done:
				t.Fatalf("waiter %s returned before cleanup finished: %v", name, err)
			default:
			}
		}

		// Cancellation still interrupts the cleanup wait.
		cancelWaiterB()
		synctest.Wait()
		if err := receive(t, waiterB); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter returned %v, want context.Canceled", err)
		}
		select {
		case err := <-waiterA:
			t.Fatalf("waiter A returned while cleanup was blocked: %v", err)
		default:
		}

		// Cleanup releases the device claim before the waiter returns success.
		resumeCleanup()
		synctest.Wait()
		if err := receive(t, waiterA); err != nil {
			t.Fatalf("waiter returned %v after cleanup, want nil", err)
		}
		if !claimDevice(dev.ID) {
			t.Fatal("external cleanup did not release the device claim")
		}
		releaseDevice(dev.ID)
		if status := c.Status(); status.State != CastIdle {
			t.Fatalf("final status = %+v, want CastIdle", status)
		}
	})
}

// TestWave4LaneJ1DLaterStopJoinsExplicitTeardownOwner is the P1 regression: a
// first Stop paused between its ownership check and the detach still owns the
// session after a replacement Cast clears c.stopping. Later Stops must join
// that owner instead of overwriting outcome.activeStop and publishing a nil
// result that hides the owner's wrapped renderer error.
func TestWave4LaneJ1DLaterStopJoinsExplicitTeardownOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rendererErr := errors.New("wave4-j1d renderer stop failed")
		var stopCalls atomic.Int32
		stopStarted := make(chan struct{})
		releaseStop := make(chan struct{})
		resumeStop := sync.OnceFunc(func() { close(releaseStop) })
		defer resumeStop()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "Stop":
				stopCalls.Add(1)
				close(stopStarted)
				<-releaseStop
				return nil, rendererErr
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		liveDev := Device{
			ID:                  "uuid:wave4-j1d-owner",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		nextDev := Device{ID: "uuid:wave4-j1d-next", AVTransportURL: "http://192.0.2.11/control"}

		detachPaused := make(chan struct{})
		releaseDetach := make(chan struct{})
		resumeDetach := sync.OnceFunc(func() { close(releaseDetach) })
		defer resumeDetach()
		var paused sync.Once
		stopDetachHook = func() {
			paused.Do(func() {
				close(detachPaused)
				<-releaseDetach
			})
		}
		t.Cleanup(func() { stopDetachHook = nil })

		if err := c.Cast(t.Context(), liveDev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		// The owner acquires the gate and pauses immediately before the atomic
		// ownership check + detach.
		ownerDone := make(chan error, 1)
		go func() { ownerDone <- c.Stop(t.Context()) }()
		synctest.Wait()
		receive(t, detachPaused)
		if status := c.Status(); status.State != CastStopping {
			t.Fatalf("owner status = %+v, want CastStopping", status)
		}

		// A replacement Cast begins and clears c.stopping while it waits for the
		// gate the owner still holds.
		replacementDone := make(chan error, 1)
		go func() {
			replacementDone <- c.Cast(t.Context(), nextDev, "Next", "http://192.0.2.21/live", nil, false, nil)
		}()
		synctest.Wait()
		if status := c.Status(); status.State != CastPreparing {
			t.Fatalf("replacement status = %+v, want CastPreparing", status)
		}

		// Two later Stops arrive while the owner is paused. They must join the
		// paused owner instead of starting competing attempts.
		laterDone := make(chan error, 1)
		go func() { laterDone <- c.Stop(t.Context()) }()
		followerDone := make(chan error, 1)
		go func() { followerDone <- c.Stop(t.Context()) }()
		synctest.Wait()
		if status := c.Status(); status.State != CastPreparing {
			t.Fatalf("status with the later stops = %+v, want the replacement CastPreparing", status)
		}
		for name, done := range map[string]chan error{"later": laterDone, "follower": followerDone} {
			select {
			case err := <-done:
				t.Fatalf("%s Stop returned while the owner was paused: %v", name, err)
			default:
			}
		}

		// The owner detaches the old session and its renderer Stop fails.
		resumeDetach()
		synctest.Wait()
		receive(t, stopStarted)
		for name, done := range map[string]chan error{"later": laterDone, "follower": followerDone} {
			select {
			case err := <-done:
				t.Fatalf("%s Stop returned before the owner's renderer Stop finished: %v", name, err)
			default:
			}
		}
		resumeStop()
		synctest.Wait()

		ownerErr := receive(t, ownerDone)
		if !errors.Is(ownerErr, rendererErr) || !strings.Contains(ownerErr.Error(), "停止投屏失败") {
			t.Fatalf("owner Stop returned %v, want the wrapped renderer error", ownerErr)
		}
		for name, done := range map[string]chan error{"later": laterDone, "follower": followerDone} {
			err := receive(t, done)
			if err == nil {
				t.Fatalf("%s Stop returned nil, hiding the owner's renderer error", name)
			}
			if !errors.Is(err, rendererErr) || !strings.Contains(err.Error(), "停止投屏失败") {
				t.Fatalf("%s Stop returned %v, want the owner's wrapped renderer error", name, err)
			}
		}
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("renderer received %d Stop commands, want exactly the owner's 1", got)
		}

		// The replacement cast proceeds untouched.
		if err := receive(t, replacementDone); err != nil {
			t.Fatalf("replacement Cast: %v", err)
		}
		if status := c.Status(); status.State != CastCasting {
			t.Fatalf("final status = %+v, want the replacement CastCasting", status)
		}
		if id := c.ActiveCastID(); id == 0 || id == castID {
			t.Fatalf("active cast ID = %d, want the replacement session", id)
		}
	})
}

// TestWave4LaneJ1DReplacementSupersessionStaysProvisional is the P1 regression:
// a replacement Cast must not record the old session's supersession before it
// actually retires it. When the replacement is canceled and a coalesced Stop
// restores the old cast, the outcome must stay live so a parked follower still
// stops the playing cast instead of reporting success for it.
func TestWave4LaneJ1DReplacementSupersessionStaysProvisional(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopCalls atomic.Int32
		gateHeld := make(chan struct{})
		releaseGate := make(chan struct{})
		resumeGate := sync.OnceFunc(func() { close(releaseGate) })
		defer resumeGate()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "SetVolume":
				close(gateHeld)
				<-releaseGate
			case "Stop":
				stopCalls.Add(1)
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		liveDev := Device{
			ID:                  "uuid:wave4-j1d-provisional",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		nextDev := Device{ID: "uuid:wave4-j1d-provisional-next", AVTransportURL: "http://192.0.2.11/control"}
		if err := c.Cast(t.Context(), liveDev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		// Hold the command gate so every Stop has to wait before it can tear the
		// cast down.
		volumeDone := make(chan error, 1)
		go func() { volumeDone <- c.SetVolume(t.Context(), 30) }()
		receive(t, gateHeld)

		// One Stop leader parks on the gate and a follower joins it.
		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		defer cancelLeader()
		leaderDone := make(chan error, 1)
		go func() { leaderDone <- c.Stop(leaderCtx) }()
		synctest.Wait()

		gated := &wave4DelayedErrContext{Context: context.WithoutCancel(t.Context()), release: make(chan struct{})}
		resumeFollower := sync.OnceFunc(func() { close(gated.release) })
		defer resumeFollower()
		followerDone := make(chan error, 1)
		go func() { followerDone <- c.Stop(gated) }()
		synctest.Wait()

		// Cancel the leader: it restores the cast and the follower parks before
		// retrying the stop.
		gated.delay.Store(true)
		cancelLeader()
		synctest.Wait()
		if err := receive(t, leaderDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled leader returned %v, want context.Canceled", err)
		}
		select {
		case err := <-followerDone:
			t.Fatalf("follower returned before it was released: %v", err)
		default:
		}

		// The replacement Cast begins while the gate is still held, so the old
		// cast is still playing and has not actually been retired.
		replacementDone := make(chan error, 1)
		go func() {
			replacementDone <- c.Cast(t.Context(), nextDev, "Next", "http://192.0.2.21/live", nil, false, nil)
		}()
		synctest.Wait()
		if status := c.Status(); status.State != CastPreparing {
			t.Fatalf("replacement status = %+v, want CastPreparing", status)
		}

		// A fresh Stop cancels the replacement while it waits for the gate, then
		// restores the still-playing old cast.
		freshCtx, cancelFresh := context.WithCancel(t.Context())
		defer cancelFresh()
		freshDone := make(chan error, 1)
		go func() { freshDone <- c.Stop(freshCtx) }()
		synctest.Wait()
		if status := c.Status(); status.State != CastStopping {
			t.Fatalf("fresh Stop status = %+v, want CastStopping", status)
		}
		cancelFresh()
		synctest.Wait()
		if err := receive(t, freshDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled fresh Stop returned %v, want context.Canceled", err)
		}

		// The restored cast is still live: its outcome must not be terminal.
		c.mu.Lock()
		if c.active == nil {
			c.mu.Unlock()
			t.Fatal("no active session after the fresh Stop restored the cast")
		}
		outcome := c.active.stopOutcome
		if outcome == nil {
			c.mu.Unlock()
			t.Fatal("restored session has no stop outcome")
		}
		done, replaced := outcome.done, outcome.replaced
		c.mu.Unlock()
		if done || replaced {
			t.Fatalf("restored cast outcome is already terminal (done=%v replaced=%v) while the cast still plays", done, replaced)
		}
		if id := c.ActiveCastID(); id != castID {
			t.Fatalf("ActiveCastID = %d after the restore, want the stable %d", id, castID)
		}
		if status := c.Status(); status.State != CastCasting {
			t.Fatalf("status after the restore = %+v, want CastCasting", status)
		}

		// Releasing the parked follower makes it lead the teardown of the
		// restored cast; the held gate keeps it from running yet.
		resumeFollower()
		synctest.Wait()
		select {
		case err := <-followerDone:
			t.Fatalf("follower returned while the gate was held: %v", err)
		default:
		}
		if status := c.Status(); status.State != CastStopping {
			t.Fatalf("follower status = %+v, want CastStopping", status)
		}

		// Once the gate frees, the follower stops the cast for real.
		resumeGate()
		synctest.Wait()
		_ = receive(t, volumeDone) // its command context was canceled with the cast
		if err := receive(t, followerDone); err != nil {
			t.Fatalf("follower returned %v after stopping the restored cast, want nil", err)
		}
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("renderer received %d Stop commands, want exactly 1", got)
		}
		if status := c.Status(); status.State != CastIdle {
			t.Fatalf("final status = %+v, want CastIdle", status)
		}
		if id := c.ActiveCastID(); id != 0 {
			t.Fatalf("active cast ID = %d after Stop, want 0", id)
		}
		if err := receive(t, replacementDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("replacement Cast returned %v, want context.Canceled after the fresh Stop canceled it", err)
		}
	})
}

// TestWave4LaneJ1DRestoredMonitorKeepsExternalResult is the P2 regression: a
// canceled Stop leader that restores its cast must release its teardown
// ownership before the restarted monitor runs. An external STOPPED that then
// retires the session publishes its terminal result, so parked bound and
// unbound followers wait for the external cleanup's device release instead of
// returning success early or ErrNoActiveCast.
func TestWave4LaneJ1DRestoredMonitorKeepsExternalResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopCalls atomic.Int32
		gateHeld := make(chan struct{})
		releaseGate := make(chan struct{})
		resumeGate := sync.OnceFunc(func() { close(releaseGate) })
		defer resumeGate()
		cleanupStarted := make(chan struct{})
		releaseCleanup := make(chan struct{})
		resumeCleanup := sync.OnceFunc(func() { close(releaseCleanup) })
		defer resumeCleanup()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "SetVolume":
				close(gateHeld)
				<-releaseGate
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
			case "GetTransportInfo":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body: io.NopCloser(bytes.NewReader(BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
						"<CurrentTransportState>STOPPED</CurrentTransportState>"))),
					Request: req,
				}, nil
			case "Stop":
				stopCalls.Add(1)
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Millisecond)
		dev := Device{
			ID:                  "uuid:wave4-j1d-restored-monitor",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}

		restored := make(chan struct{})
		releaseRestore := make(chan struct{})
		resumeRestore := sync.OnceFunc(func() { close(releaseRestore) })
		defer resumeRestore()
		var pauseOnce sync.Once
		stopRestoreHook = func() {
			pauseOnce.Do(func() {
				close(restored)
				<-releaseRestore
			})
		}
		t.Cleanup(func() { stopRestoreHook = nil })

		if err := c.Cast(t.Context(), dev, "Live", "http://192.0.2.20/live", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return "http://192.0.2.30/relay", func() {
					close(cleanupStarted)
					<-releaseCleanup
				}, nil
			}); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		volumeDone := make(chan error, 1)
		go func() { volumeDone <- c.SetVolume(t.Context(), 30) }()
		receive(t, gateHeld)

		// The leader blocks on the gate with a bound and an unbound follower.
		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		defer cancelLeader()
		leaderDone := make(chan error, 1)
		go func() { leaderDone <- c.Stop(leaderCtx) }()
		synctest.Wait()
		boundDone := make(chan error, 1)
		go func() { boundDone <- c.Stop(WithExpectedCastID(t.Context(), castID)) }()
		unboundDone := make(chan error, 1)
		go func() { unboundDone <- c.Stop(t.Context()) }()
		synctest.Wait()

		// Canceling the leader restores the cast and restarts the monitor, then
		// pauses the leader before it publishes its own result.
		cancelLeader()
		synctest.Wait()
		receive(t, restored)
		select {
		case err := <-leaderDone:
			t.Fatalf("canceled leader returned while paused after restore: %v", err)
		default:
		}

		// The restarted monitor reports STOPPED twice and retires the session;
		// its relay cleanup blocks while still holding the device claim.
		resumeGate()
		synctest.Wait()
		_ = receive(t, volumeDone) // its command context was canceled with the cast
		receive(t, cleanupStarted)

		// Releasing the leader must not let the followers report the retired
		// session before cleanup releases the device claim.
		resumeRestore()
		synctest.Wait()
		for name, done := range map[string]chan error{"bound": boundDone, "unbound": unboundDone} {
			select {
			case err := <-done:
				t.Fatalf("%s follower returned before cleanup finished: %v", name, err)
			default:
			}
		}

		resumeCleanup()
		synctest.Wait()
		if err := receive(t, boundDone); err != nil {
			t.Fatalf("bound follower returned %v, want nil after cleanup", err)
		}
		if err := receive(t, unboundDone); err != nil {
			t.Fatalf("unbound follower returned %v, want nil after cleanup", err)
		}
		if err := receive(t, leaderDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled leader returned %v, want context.Canceled", err)
		}
		if got := stopCalls.Load(); got != 0 {
			t.Fatalf("renderer received %d Stop commands, want none (external STOPPED)", got)
		}
		if !claimDevice(dev.ID) {
			t.Fatal("external cleanup did not release the device claim")
		}
		releaseDevice(dev.ID)
		if status := c.Status(); status.State != CastIdle {
			t.Fatalf("final status = %+v, want CastIdle", status)
		}
		if id := c.ActiveCastID(); id != 0 {
			t.Fatalf("active cast ID = %d after the external stop, want 0", id)
		}
	})
}

// TestWave4LaneJ1ELaterBoundStopJoinsDetachedOwner is the P1 regression: an
// explicit Stop that detached cast A and is still running A's renderer Stop
// stays the owner of A's result after a replacement Cast clears c.stopping. A
// later Stop bound to A must join that detached owner and receive its wrapped
// renderer error instead of ErrNoActiveCast, and the replacement cast must
// proceed untouched.
func TestWave4LaneJ1ELaterBoundStopJoinsDetachedOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rendererErr := errors.New("wave4-j1e renderer stop failed")
		var stopCalls atomic.Int32
		stopStarted := make(chan struct{})
		releaseStop := make(chan struct{})
		resumeStop := sync.OnceFunc(func() { close(releaseStop) })
		defer resumeStop()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "Stop":
				stopCalls.Add(1)
				close(stopStarted)
				<-releaseStop
				return nil, rendererErr
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		liveDev := Device{
			ID:                  "uuid:wave4-j1e-detached",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		nextDev := Device{ID: "uuid:wave4-j1e-detached-next", AVTransportURL: "http://192.0.2.11/control"}
		if err := c.Cast(t.Context(), liveDev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		// The explicit Stop detaches A and blocks inside A's renderer Stop
		// while holding the command gate.
		ownerDone := make(chan error, 1)
		go func() { ownerDone <- c.Stop(t.Context()) }()
		synctest.Wait()
		receive(t, stopStarted)

		// A replacement Cast begins and clears c.stopping while it waits for
		// the gate the detached owner still holds.
		replacementDone := make(chan error, 1)
		go func() {
			replacementDone <- c.Cast(t.Context(), nextDev, "Next", "http://192.0.2.21/live", nil, false, nil)
		}()
		synctest.Wait()
		if status := c.Status(); status.State != CastPreparing {
			t.Fatalf("replacement status = %+v, want CastPreparing", status)
		}

		// A fresh Stop bound to A must join the detached owner even though
		// c.stopping was cleared and A is no longer c.active.
		boundDone := make(chan error, 1)
		go func() { boundDone <- c.Stop(WithExpectedCastID(t.Context(), castID)) }()
		synctest.Wait()
		select {
		case err := <-boundDone:
			t.Fatalf("bound Stop returned while the detached owner was still tearing down: %v", err)
		default:
		}

		// The renderer rejects the owner's Stop; both callers see its wrapped
		// result.
		resumeStop()
		synctest.Wait()
		ownerErr := receive(t, ownerDone)
		if !errors.Is(ownerErr, rendererErr) || !strings.Contains(ownerErr.Error(), "停止投屏失败") {
			t.Fatalf("owner Stop returned %v, want the wrapped renderer error", ownerErr)
		}
		boundErr := receive(t, boundDone)
		if errors.Is(boundErr, ErrNoActiveCast) {
			t.Fatal("bound Stop returned ErrNoActiveCast although its detached owner was still running")
		}
		if !errors.Is(boundErr, rendererErr) || !strings.Contains(boundErr.Error(), "停止投屏失败") {
			t.Fatalf("bound Stop returned %v, want the owner's wrapped renderer error", boundErr)
		}

		// The replacement cast proceeds untouched.
		if err := receive(t, replacementDone); err != nil {
			t.Fatalf("replacement Cast: %v", err)
		}
		if status := c.Status(); status.State != CastCasting {
			t.Fatalf("final status = %+v, want the replacement CastCasting", status)
		}
		if id := c.ActiveCastID(); id == 0 || id == castID {
			t.Fatalf("active cast ID = %d, want the replacement session", id)
		}
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("renderer received %d Stop commands, want the detached owner's 1", got)
		}
	})
}

// TestWave4LaneJ1ECanceledReplacementKeepsRestoredCast is the P1 regression: a
// canceled replacement Cast pauses after its final stale-session check, a
// canceled Stop restores the previous cast under a newer generation, and the
// resumed cleanup must not detach that restored cast or send a renderer Stop.
func TestWave4LaneJ1ECanceledReplacementKeepsRestoredCast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopCalls atomic.Int32
		gateHeld := make(chan struct{})
		releaseGate := make(chan struct{})
		resumeGate := sync.OnceFunc(func() { close(releaseGate) })
		defer resumeGate()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "SetVolume":
				close(gateHeld)
				<-releaseGate
			case "Stop":
				stopCalls.Add(1)
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})

		retirePaused := make(chan struct{})
		releaseRetire := make(chan struct{})
		resumeRetire := sync.OnceFunc(func() { close(releaseRetire) })
		defer resumeRetire()
		var pauseOnce sync.Once
		retireStaleHook = func() {
			pauseOnce.Do(func() {
				close(retirePaused)
				<-releaseRetire
			})
		}
		t.Cleanup(func() { retireStaleHook = nil })

		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		liveDev := Device{
			ID:                  "uuid:wave4-j1e-restored",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		nextDev := Device{ID: "uuid:wave4-j1e-restored-next", AVTransportURL: "http://192.0.2.11/control"}
		if err := c.Cast(t.Context(), liveDev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		// Hold the command gate so the replacement cast cannot retire the live
		// cast yet.
		volumeDone := make(chan error, 1)
		go func() { volumeDone <- c.SetVolume(t.Context(), 30) }()
		receive(t, gateHeld)

		// The replacement cast is canceled before it can retire the live cast,
		// so its deferred stale-session cleanup waits for the gate.
		castCtx, cancelCast := context.WithCancel(t.Context())
		replacementDone := make(chan error, 1)
		go func() {
			replacementDone <- c.Cast(castCtx, nextDev, "Next", "http://192.0.2.21/live", nil, false, nil)
		}()
		synctest.Wait()
		cancelCast()
		synctest.Wait()

		// Free the gate; the cleanup takes it and pauses right after its final
		// stale-session check, before it can detach the live cast.
		resumeGate()
		synctest.Wait()
		receive(t, retirePaused)
		_ = receive(t, volumeDone) // its command completed despite the canceled cast context

		// A canceled Stop restores the live cast under a newer generation while
		// the cleanup still holds the gate.
		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		defer cancelLeader()
		leaderDone := make(chan error, 1)
		go func() { leaderDone <- c.Stop(leaderCtx) }()
		synctest.Wait()
		cancelLeader()
		synctest.Wait()
		if err := receive(t, leaderDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Stop returned %v, want context.Canceled", err)
		}
		if id := c.ActiveCastID(); id != castID {
			t.Fatalf("after the restore ActiveCastID = %d, want the stable %d", id, castID)
		}
		if status := c.Status(); status.State != CastCasting {
			t.Fatalf("status after the restore = %+v, want CastCasting", status)
		}

		// Resuming the stale cleanup must leave the restored cast alone and
		// send no renderer Stop.
		resumeRetire()
		synctest.Wait()
		if err := receive(t, replacementDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("replacement Cast returned %v, want context.Canceled", err)
		}
		if got := stopCalls.Load(); got != 0 {
			t.Fatalf("renderer received %d Stop commands, want none", got)
		}
		if id := c.ActiveCastID(); id != castID {
			t.Fatalf("ActiveCastID = %d after the stale cleanup, want the restored %d", id, castID)
		}
		if status := c.Status(); status.State != CastCasting {
			t.Fatalf("final status = %+v, want the restored cast still CastCasting", status)
		}
	})
}

// TestWave4LaneJ1ERetirementPublishesWhileStopWaits is the P2 regression: an
// explicit Stop registers itself as a session's teardown owner before it
// acquires the command gate. A replacement Cast that actually detaches the
// session first must publish the retirement anyway, and the Stop that never
// detached the session must report that retirement to its coalesced waiters
// instead of context.Canceled.
func TestWave4LaneJ1ERetirementPublishesWhileStopWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopCalls atomic.Int32
		stopGatePaused := make(chan struct{})
		releaseStopGate := make(chan struct{})
		resumeStopGate := sync.OnceFunc(func() { close(releaseStopGate) })
		defer resumeStopGate()
		var pauseOnce sync.Once
		stopGateHook = func() {
			pauseOnce.Do(func() {
				close(stopGatePaused)
				<-releaseStopGate
			})
		}
		t.Cleanup(func() { stopGateHook = nil })

		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			if wave4SOAPAction(req) == "Stop" {
				stopCalls.Add(1)
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		liveDev := Device{
			ID:                  "uuid:wave4-j1e-published",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		nextDev := Device{ID: "uuid:wave4-j1e-published-next", AVTransportURL: "http://192.0.2.11/control"}
		if err := c.Cast(t.Context(), liveDev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}
		c.mu.Lock()
		outcome := c.active.stopOutcome
		c.mu.Unlock()
		if outcome == nil {
			t.Fatal("active session has no stop outcome")
		}

		// The explicit Stop registers itself as the session's teardown owner
		// and pauses before it can acquire the command gate.
		ownerDone := make(chan error, 1)
		go func() { ownerDone <- c.Stop(t.Context()) }()
		synctest.Wait()
		receive(t, stopGatePaused)

		// A coalesced unbound follower parks on the same attempt.
		followerDone := make(chan error, 1)
		go func() { followerDone <- c.Stop(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-followerDone:
			t.Fatalf("follower returned while the owner was paused: %v", err)
		default:
		}

		// The replacement Cast finds the gate free, retires the old session and
		// starts playing before the paused owner ever runs.
		replacementDone := make(chan error, 1)
		go func() {
			replacementDone <- c.Cast(t.Context(), nextDev, "Next", "http://192.0.2.21/live", nil, false, nil)
		}()
		synctest.Wait()
		if err := receive(t, replacementDone); err != nil {
			t.Fatalf("replacement Cast: %v", err)
		}
		replacementID := c.ActiveCastID()
		if replacementID == 0 || replacementID == castID {
			t.Fatalf("active cast ID = %d, want the replacement session", replacementID)
		}
		if status := c.Status(); status.State != CastCasting {
			t.Fatalf("replacement status = %+v, want CastCasting", status)
		}

		// The path that actually detached the session published its terminal
		// retirement even though the explicit Stop had registered first.
		c.mu.Lock()
		done, replaced := outcome.done, outcome.replaced
		c.mu.Unlock()
		if !done || !replaced {
			t.Fatalf("retired session outcome done=%v replaced=%v, want both true", done, replaced)
		}

		// The stopped owner never detached the session; it must report the
		// published retirement and its coalesced follower must see it too.
		resumeStopGate()
		synctest.Wait()
		if err := receive(t, ownerDone); err != nil {
			t.Fatalf("owner Stop returned %v, want the published retirement result nil", err)
		}
		if err := receive(t, followerDone); err != nil {
			t.Fatalf("coalesced follower returned %v, want nil", err)
		}
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("renderer received %d Stop commands, want only the replacement's retirement 1", got)
		}
		if status := c.Status(); status.State != CastCasting {
			t.Fatalf("final status = %+v, want the replacement still CastCasting", status)
		}
		if id := c.ActiveCastID(); id != replacementID {
			t.Fatalf("active cast ID = %d after the owner returned, want %d", id, replacementID)
		}
	})
}

// wave4LaneJ1FReplacementRetiresWhileStopWaits builds the shared scenario for
// the binding regressions: an explicit Stop registers and pauses before the
// command gate, a coalesced waiter joins it, and a replacement Cast then
// retires the old session before the paused attempt can detach it. Exactly one
// of the leader and the waiter is bound to the old session.
func wave4LaneJ1FReplacementRetiresWhileStopWaits(t *testing.T, boundLeader bool) (leaderErr, waiterErr error, stopCalls int32) {
	t.Helper()
	var calls atomic.Int32
	stopGatePaused := make(chan struct{})
	releaseStopGate := make(chan struct{})
	resumeStopGate := sync.OnceFunc(func() { close(releaseStopGate) })
	defer resumeStopGate()
	var pauseOnce sync.Once
	stopGateHook = func() {
		pauseOnce.Do(func() {
			close(stopGatePaused)
			<-releaseStopGate
		})
	}
	t.Cleanup(func() { stopGateHook = nil })

	client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		if wave4SOAPAction(req) == "Stop" {
			calls.Add(1)
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
	})})
	c := NewController(client)
	t.Cleanup(c.Close)
	c.SetPollInterval(time.Hour)
	liveDev := Device{
		ID:                  "uuid:wave4-j1f-binding",
		AVTransportURL:      "http://192.0.2.10/control",
		RenderingControlURL: "http://192.0.2.10/control",
	}
	nextDev := Device{ID: "uuid:wave4-j1f-binding-next", AVTransportURL: "http://192.0.2.11/control"}
	if err := c.Cast(t.Context(), liveDev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	castID := c.ActiveCastID()
	if castID == 0 {
		t.Fatal("Cast left no active cast")
	}
	leaderCtx, waiterCtx := t.Context(), t.Context()
	if boundLeader {
		leaderCtx = WithExpectedCastID(leaderCtx, castID)
	} else {
		waiterCtx = WithExpectedCastID(waiterCtx, castID)
	}

	// The leader registers itself as the session's teardown owner and pauses
	// before it can acquire the command gate.
	leaderDone := make(chan error, 1)
	go func() { leaderDone <- c.Stop(leaderCtx) }()
	synctest.Wait()
	receive(t, stopGatePaused)

	// The waiter joins the same in-flight attempt and parks on its result.
	waiterDone := make(chan error, 1)
	go func() { waiterDone <- c.Stop(waiterCtx) }()
	synctest.Wait()

	// The replacement Cast finds the gate free, retires the old session and
	// starts playing before the paused attempt ever runs.
	replacementDone := make(chan error, 1)
	go func() {
		replacementDone <- c.Cast(t.Context(), nextDev, "Next", "http://192.0.2.21/live", nil, false, nil)
	}()
	synctest.Wait()
	if err := receive(t, replacementDone); err != nil {
		t.Fatalf("replacement Cast: %v", err)
	}
	replacementID := c.ActiveCastID()
	if replacementID == 0 || replacementID == castID {
		t.Fatalf("active cast ID = %d, want the replacement session", replacementID)
	}

	// Resume the stale attempt: it never detaches the old session, which the
	// replacement already retired.
	resumeStopGate()
	synctest.Wait()
	leaderErr = receive(t, leaderDone)
	waiterErr = receive(t, waiterDone)
	if status := c.Status(); status.State != CastCasting {
		t.Fatalf("final status = %+v, want the replacement CastCasting", status)
	}
	if id := c.ActiveCastID(); id != replacementID {
		t.Fatalf("active cast ID = %d after the stale Stop returned, want %d", id, replacementID)
	}
	return leaderErr, waiterErr, calls.Load()
}

// TestWave4LaneJ1FUnboundLeaderKeepsWaiterBinding is the P2 regression: a bound
// waiter behind an unbound Stop leader must apply its own binding when a
// replacement Cast retired the session. The unbound leader reports success, but
// the bound waiter asked to stop that exact session and must report
// ErrNoActiveCast instead of inheriting the leader's nil.
func TestWave4LaneJ1FUnboundLeaderKeepsWaiterBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		leaderErr, waiterErr, stopCalls := wave4LaneJ1FReplacementRetiresWhileStopWaits(t, false)
		if leaderErr != nil {
			t.Fatalf("unbound leader returned %v, want nil", leaderErr)
		}
		if !errors.Is(waiterErr, ErrNoActiveCast) {
			t.Fatalf("bound waiter returned %v, want ErrNoActiveCast", waiterErr)
		}
		if stopCalls != 1 {
			t.Fatalf("renderer received %d Stop commands, want only the replacement's retirement 1", stopCalls)
		}
	})
}

// TestWave4LaneJ1FBoundLeaderKeepsWaiterBinding is the P2 regression in the
// other direction: an unbound waiter behind a bound Stop leader must apply its
// own binding. The bound leader reports ErrNoActiveCast for the session a
// replacement retired, but the unbound waiter only asked that nothing keep
// playing and must report success instead of inheriting ErrNoActiveCast.
func TestWave4LaneJ1FBoundLeaderKeepsWaiterBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		leaderErr, waiterErr, stopCalls := wave4LaneJ1FReplacementRetiresWhileStopWaits(t, true)
		if !errors.Is(leaderErr, ErrNoActiveCast) {
			t.Fatalf("bound leader returned %v, want ErrNoActiveCast", leaderErr)
		}
		if waiterErr != nil {
			t.Fatalf("unbound waiter returned %v, want nil", waiterErr)
		}
		if stopCalls != 1 {
			t.Fatalf("renderer received %d Stop commands, want only the replacement's retirement 1", stopCalls)
		}
	})
}

// TestWave4LaneJ1FBoundStopJoinsDetachedOwnerAfterClose is the P2 regression for
// Close hiding an in-flight detached Stop: while an explicit Stop that already
// detached the session is still blocked in the renderer Stop, Close marks the
// controller closed, yet a fresh Stop bound to that session must join the live
// owner and receive its wrapped renderer result instead of ErrNoActiveCast.
func TestWave4LaneJ1FBoundStopJoinsDetachedOwnerAfterClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rendererErr := errors.New("wave4-j1f renderer stop failed")
		var stopCalls atomic.Int32
		stopStarted := make(chan struct{})
		releaseStop := make(chan struct{})
		resumeStop := sync.OnceFunc(func() { close(releaseStop) })
		defer resumeStop()
		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			switch wave4SOAPAction(req) {
			case "Stop":
				stopCalls.Add(1)
				close(stopStarted)
				<-releaseStop
				return nil, rendererErr
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		dev := Device{
			ID:                  "uuid:wave4-j1f-close-detached",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		if err := c.Cast(t.Context(), dev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		// The explicit Stop detaches the session and blocks inside its renderer
		// Stop while holding the command gate.
		ownerDone := make(chan error, 1)
		go func() { ownerDone <- c.Stop(t.Context()) }()
		synctest.Wait()
		receive(t, stopStarted)

		// Close ends the cast lifecycle while the detached owner still runs the
		// renderer teardown.
		closed := make(chan struct{})
		go func() {
			c.Close()
			close(closed)
		}()
		receive(t, closed)

		// A fresh Stop bound to the detached session must join the live owner
		// instead of reporting that no cast is active.
		boundDone := make(chan error, 1)
		go func() { boundDone <- c.Stop(WithExpectedCastID(t.Context(), castID)) }()
		synctest.Wait()
		select {
		case err := <-boundDone:
			t.Fatalf("bound Stop returned while its detached owner was still tearing down: %v", err)
		default:
		}

		// The renderer rejects the owner's Stop; both callers see its wrapped
		// result.
		resumeStop()
		synctest.Wait()
		ownerErr := receive(t, ownerDone)
		if !errors.Is(ownerErr, rendererErr) || !strings.Contains(ownerErr.Error(), "停止投屏失败") {
			t.Fatalf("owner Stop returned %v, want the wrapped renderer error", ownerErr)
		}
		boundErr := receive(t, boundDone)
		if errors.Is(boundErr, ErrNoActiveCast) {
			t.Fatal("bound Stop returned ErrNoActiveCast although its detached owner was still running")
		}
		if !errors.Is(boundErr, rendererErr) || !strings.Contains(boundErr.Error(), "停止投屏失败") {
			t.Fatalf("bound Stop returned %v, want the owner's wrapped renderer error", boundErr)
		}
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("renderer received %d Stop commands, want only the detached owner's 1", got)
		}
	})
}

// TestWave4LaneJ1FClosePublishesSameResultToLeaderAndWaiters is the P2
// regression for Close splitting a Stop attempt's result: while the Stop leader
// waits for the command gate with a live caller context, Close retires the
// session and cancels the attempt's stop context. The leader and its coalesced
// waiters must all report the same published terminal result (nil), never
// context.Canceled.
func TestWave4LaneJ1FClosePublishesSameResultToLeaderAndWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopCalls atomic.Int32
		stopGatePaused := make(chan struct{})
		releaseStopGate := make(chan struct{})
		resumeStopGate := sync.OnceFunc(func() { close(releaseStopGate) })
		defer resumeStopGate()
		var pauseOnce sync.Once
		stopGateHook = func() {
			pauseOnce.Do(func() {
				close(stopGatePaused)
				<-releaseStopGate
			})
		}
		t.Cleanup(func() { stopGateHook = nil })

		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			if wave4SOAPAction(req) == "Stop" {
				stopCalls.Add(1)
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)
		dev := Device{
			ID:                  "uuid:wave4-j1f-close-published",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		if err := c.Cast(t.Context(), dev, "Live", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast: %v", err)
		}
		castID := c.ActiveCastID()
		if castID == 0 {
			t.Fatal("Cast left no active cast")
		}

		// The leader registers and pauses before the command gate; a bound and
		// an unbound waiter join it.
		leaderDone := make(chan error, 1)
		go func() { leaderDone <- c.Stop(t.Context()) }()
		synctest.Wait()
		receive(t, stopGatePaused)
		boundDone := make(chan error, 1)
		go func() { boundDone <- c.Stop(WithExpectedCastID(t.Context(), castID)) }()
		unboundDone := make(chan error, 1)
		go func() { unboundDone <- c.Stop(t.Context()) }()
		synctest.Wait()

		// Close retires the session and cancels the attempt's stop context while
		// the leader's own context stays live. Wait for the asynchronous
		// cancellation AfterFunc to run so the leader deterministically observes
		// the canceled stop context when it resumes.
		c.Close()
		synctest.Wait()

		// The leader must report the published retirement, not the cancellation
		// Close injected, and every waiter must observe the same result.
		resumeStopGate()
		synctest.Wait()
		leaderErr := receive(t, leaderDone)
		if errors.Is(leaderErr, context.Canceled) {
			t.Fatalf("leader returned context.Canceled although its caller context was live")
		}
		if leaderErr != nil {
			t.Fatalf("leader returned %v, want the published retirement result nil", leaderErr)
		}
		if err := receive(t, boundDone); err != nil {
			t.Fatalf("bound waiter returned %v, want the leader's published result nil", err)
		}
		if err := receive(t, unboundDone); err != nil {
			t.Fatalf("unbound waiter returned %v, want the leader's published result nil", err)
		}
		if got := stopCalls.Load(); got != 0 {
			t.Fatalf("renderer received %d Stop commands, want none for Close", got)
		}
		if status := c.Status(); status.State != CastIdle {
			t.Fatalf("final status = %+v, want CastIdle", status)
		}
		if id := c.ActiveCastID(); id != 0 {
			t.Fatalf("active cast ID = %d after Close, want 0", id)
		}
	})
}

// TestWave4LaneJ1FLiveWaitersDoNotInheritCanceledLeaderDuringPendingReplacement
// is the Codex Re-Review #6 P2 regression: when a replacement Cast advances the
// request generation while still waiting on the command gate, canceling the
// Stop leader prevents restoreCanceledStop, yet live coalesced waiters must not
// inherit the leader's context.Canceled. The bound waiter must receive
// ErrNoActiveCast, the unbound waiter must receive nil, and the replacement
// Cast must succeed cleanly.
func TestWave4LaneJ1FLiveWaitersDoNotInheritCanceledLeaderDuringPendingReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gateStarted := make(chan struct{})
		releaseGate := make(chan struct{})
		resumeGate := sync.OnceFunc(func() { close(releaseGate) })
		defer resumeGate()

		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			if wave4SOAPAction(req) == "Pause" {
				close(gateStarted)
				<-releaseGate
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Hour)

		devA := Device{
			ID:                  "uuid:wave4-j1f-pending-repl-a",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		devB := Device{
			ID:                  "uuid:wave4-j1f-pending-repl-b",
			AVTransportURL:      "http://192.0.2.11/control",
			RenderingControlURL: "http://192.0.2.11/control",
		}
		if err := c.Cast(t.Context(), devA, "Live A", "http://192.0.2.20/live", nil, false, nil); err != nil {
			t.Fatalf("Cast A: %v", err)
		}
		castA := c.ActiveCastID()
		if castA == 0 {
			t.Fatal("Cast A left no active cast")
		}

		// Hold the command gate with an in-flight Pause on A so both the Stop
		// leader and the subsequent replacement Cast block waiting on the gate.
		pauseDone := make(chan error, 1)
		go func() { pauseDone <- c.Pause(t.Context()) }()
		synctest.Wait()
		receive(t, gateStarted)

		// Start Stop leader (with a cancelable context) and coalesce both a
		// live bound waiter and a live unbound waiter behind it.
		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		defer cancelLeader()
		leaderDone := make(chan error, 1)
		go func() { leaderDone <- c.Stop(leaderCtx) }()
		synctest.Wait()

		boundDone := make(chan error, 1)
		go func() { boundDone <- c.Stop(WithExpectedCastID(t.Context(), castA)) }()
		unboundDone := make(chan error, 1)
		go func() { unboundDone <- c.Stop(t.Context()) }()
		synctest.Wait()

		// Start replacement Cast B: it advances c.castRequestID and clears
		// c.stopping, then blocks waiting for the command gate held by Pause.
		castBDone := make(chan error, 1)
		go func() {
			castBDone <- c.Cast(t.Context(), devB, "Live B", "http://192.0.2.21/live", nil, false, nil)
		}()
		synctest.Wait()

		// Cancel only the Stop leader while Cast B is still waiting for the
		// gate. Leader reports context.Canceled, while both live waiters must
		// report their own binding results instead of context.Canceled.
		cancelLeader()
		synctest.Wait()

		if err := receive(t, leaderDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled leader returned %v, want context.Canceled", err)
		}
		if err := receive(t, boundDone); !errors.Is(err, ErrNoActiveCast) {
			t.Fatalf("live bound waiter returned %v, want ErrNoActiveCast", err)
		}
		if err := receive(t, unboundDone); err != nil {
			t.Fatalf("live unbound waiter returned %v, want nil", err)
		}

		// Release the command gate and confirm replacement Cast B succeeds.
		resumeGate()
		synctest.Wait()
		_ = receive(t, pauseDone)
		if err := receive(t, castBDone); err != nil {
			t.Fatalf("replacement Cast B failed: %v", err)
		}
		if status := c.Status(); status.State != CastCasting {
			t.Fatalf("final status = %+v, want CastCasting", status)
		}
		if id := c.ActiveCastID(); id == 0 || id == castA {
			t.Fatalf("active cast ID = %d, want replacement Cast B (not %d)", id, castA)
		}
	})
}

// TestWave4LaneJ1FUnboundFollowerWaitsForExternalTeardownAfterLeaderCancel is
// the Codex Re-Review #7 P2 regression: when two unbound Stop callers enter
// after an external STOPPED already detached the session (while cleanup still
// holds the device claim) and the leader is canceled, the live follower must
// still wait for externalTeardownDone before returning nil.
func TestWave4LaneJ1FUnboundFollowerWaitsForExternalTeardownAfterLeaderCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cleanupStarted := make(chan struct{})
		releaseCleanup := make(chan struct{})
		resumeCleanup := sync.OnceFunc(func() { close(releaseCleanup) })
		defer resumeCleanup()

		client := NewClient(&http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
			if wave4SOAPAction(req) == "GetTransportInfo" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body: io.NopCloser(bytes.NewReader(BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
						"<CurrentTransportState>STOPPED</CurrentTransportState>"))),
					Request: req,
				}, nil
			}
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
		})})
		c := NewController(client)
		t.Cleanup(c.Close)
		c.SetPollInterval(time.Millisecond)

		dev := Device{
			ID:                  "uuid:wave4-j1f-ext-teardown-follower",
			AVTransportURL:      "http://192.0.2.10/control",
			RenderingControlURL: "http://192.0.2.10/control",
		}
		if err := c.Cast(t.Context(), dev, "Live", "http://192.0.2.20/live", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return "http://192.0.2.30/relay", func() {
					close(cleanupStarted)
					<-releaseCleanup
				}, nil
			}); err != nil {
			t.Fatalf("Cast: %v", err)
		}

		// Let the monitor observe external STOPPED twice, detach the session,
		// and pause inside external relay cleanup (holding externalTeardownDone).
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		receive(t, cleanupStarted)
		if id := c.ActiveCastID(); id != 0 {
			t.Fatalf("active cast ID = %d, want 0 after external STOPPED detach", id)
		}

		// Two unbound Stop callers enter after detachment: leader waits on
		// externalTeardownDone and follower coalesces behind it.
		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		defer cancelLeader()
		leaderDone := make(chan error, 1)
		go func() { leaderDone <- c.Stop(leaderCtx) }()
		synctest.Wait()

		waiterDone := make(chan error, 1)
		go func() { waiterDone <- c.Stop(t.Context()) }()
		synctest.Wait()

		// Cancel the leader while external cleanup is still running: leader
		// reports context.Canceled, and the live unbound follower MUST remain
		// blocked waiting on externalTeardownDone (never returning nil early).
		cancelLeader()
		synctest.Wait()
		if err := receive(t, leaderDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled leader returned %v, want context.Canceled", err)
		}
		select {
		case err := <-waiterDone:
			t.Fatalf("live unbound follower returned %v while external cleanup still held device claim", err)
		default:
		}

		// Once external cleanup releases the device claim, the follower returns nil.
		resumeCleanup()
		synctest.Wait()
		if err := receive(t, waiterDone); err != nil {
			t.Fatalf("live unbound follower returned %v after external cleanup finished, want nil", err)
		}
	})
}
