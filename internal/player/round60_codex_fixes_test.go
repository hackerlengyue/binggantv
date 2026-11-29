package player

import (
	"testing"
	"time"
)

// TestRound60RelayCloseWaitsForStoppingSessionCleanup is the regression test
// for the shutdown gap: a session whose stop transition was already claimed but
// whose teardown is still running must keep RelayServer.Close blocked, whether
// the stop came from StopAsync or a synchronous Stop on another goroutine.
func TestRound60RelayCloseWaitsForStoppingSessionCleanup(t *testing.T) {
	for _, mode := range []string{"async", "sync"} {
		t.Run(mode, func(t *testing.T) {
			srv := NewRelayServer(false)
			_, epoch, srvCtx, err := srv.ensureStarted()
			if err != nil {
				t.Fatalf("ensureStarted: %v", err)
			}
			release := make(chan struct{})
			sess := &Session{ID: "round60-stopping", cmdDone: release}
			if err := srv.registerSession(srvCtx, epoch, sess); err != nil {
				t.Fatalf("registerSession: %v", err)
			}

			var stopReturned chan struct{}
			switch mode {
			case "async":
				sess.StopAsync()
			case "sync":
				stopReturned = make(chan struct{})
				go func() {
					defer close(stopReturned)
					sess.Stop()
				}()
			}

			// The stop is claimed synchronously, so this only waits for the
			// state to become observable; the cleanup itself is blocked on
			// release (cmdDone). Repeated stops must stay safe no-ops.
			waitForSessionStopClaim(t, sess)
			sess.StopAsync()
			sess.Stop()

			closed := make(chan error, 1)
			go func() { closed <- srv.Close() }()
			select {
			case err := <-closed:
				t.Fatalf("Close returned (%v) while the session teardown was still blocked", err)
			case <-time.After(100 * time.Millisecond):
			}

			close(release)
			select {
			case err := <-closed:
				if err != nil {
					t.Fatalf("Close after the teardown finished: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Close did not return after the session teardown finished")
			}
			if stopReturned != nil {
				select {
				case <-stopReturned:
				case <-time.After(5 * time.Second):
					t.Fatal("synchronous Stop did not return after the teardown finished")
				}
			}
		})
	}
}

// waitForSessionStopClaim blocks until the session's stop transition (and thus
// its pending-teardown registration) is visible.
func waitForSessionStopClaim(t *testing.T, sess *Session) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		sess.mu.Lock()
		claimed := sess.stopped
		sess.mu.Unlock()
		if claimed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("session stop was never claimed")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestRound60FusionHardSeekWaitsForSettlingWindow proves that extreme drift
// ticks arriving before the previous hard seek landed do not stack seeks, reset
// the video correction, or escalate to a hold; the failed seek is only judged
// and retried once the settling window elapsed.
func TestRound60FusionHardSeekWaitsForSettlingWindow(t *testing.T) {
	video, audio, engine, clock := round55NewScheduledFusion()
	target := engine.TargetAudioPosition(video.curPos())

	// A player that ignores seeks keeps the drift extreme, like an asynchronous
	// seek that has not completed yet.
	audio.setSeekFail(true)
	audio.setPos(target + 1600*time.Millisecond)

	if drift, corrected := engine.Step(); !corrected || drift != 1600 {
		t.Fatalf("first extreme-drift tick: drift=%g corrected=%t, want 1600/true", drift, corrected)
	}
	if got := len(audio.seekCalls()); got != 2 { // schedule + one hard seek
		t.Fatalf("seeks after the first extreme tick = %d, want 2", got)
	}
	if engine.seekEscalations != 1 {
		t.Fatalf("seekEscalations after the first seek = %d, want 1", engine.seekEscalations)
	}

	// Consecutive ticks inside the settling window must leave the seek alone.
	step := fusionHardSeekSettleWindow / 8
	for tick := 0; tick < 4; tick++ {
		clock.Advance(step)
		drift, corrected := engine.Step()
		if drift != 1600 || corrected {
			t.Fatalf("settling tick %d: drift=%g corrected=%t, want 1600/false", tick, drift, corrected)
		}
	}
	if got := len(audio.seekCalls()); got != 2 {
		t.Fatalf("seeks during the settling window = %d, want 2", got)
	}
	if engine.seekEscalations != 1 {
		t.Fatalf("seekEscalations during the settling window = %d, want 1", engine.seekEscalations)
	}
	if engine.heldRole != "" || audio.pauses != 0 {
		t.Fatalf("settling window escalated to a hold: held=%q pauses=%d", engine.heldRole, audio.pauses)
	}
	if engine.videoCorrectionTried {
		t.Fatal("settling window escalated to the dual-role fallback")
	}

	// After the window elapses the failed seek is judged and escalation resumes.
	clock.Advance(fusionHardSeekSettleWindow)
	if _, corrected := engine.Step(); !corrected {
		t.Fatal("expected the post-settling tick to retry the failed hard seek")
	}
	if got := len(audio.seekCalls()); got != 3 {
		t.Fatalf("seeks after the settling window = %d, want 3", got)
	}
	if engine.seekEscalations != 2 {
		t.Fatalf("seekEscalations after the retry = %d, want 2", engine.seekEscalations)
	}
}
