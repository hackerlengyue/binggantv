package player

import (
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// round55FusionPlayer is a deterministic, mutex-guarded FusionPlayable mock that records every
// control call so tests can assert exact engine behavior and run safely under -race.
type round55FusionPlayer struct {
	mu    sync.Mutex
	ready bool
	pos   time.Duration
	rate  float64

	plays    int
	pauses   int
	seeks    []time.Duration
	rateLog  []float64
	seekFail bool // when true, Seek records the request but does not move the position
}

func (p *round55FusionPlayer) Ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ready
}

func (p *round55FusionPlayer) Position() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pos
}

func (p *round55FusionPlayer) Play() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.plays++
}

func (p *round55FusionPlayer) Pause() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pauses++
}

func (p *round55FusionPlayer) Seek(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seeks = append(p.seeks, d)
	if !p.seekFail {
		p.pos = d
	}
}

func (p *round55FusionPlayer) SetRate(r float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rate = r
	p.rateLog = append(p.rateLog, r)
}

func (p *round55FusionPlayer) setReady(v bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ready = v
}

func (p *round55FusionPlayer) setPos(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pos = d
}

func (p *round55FusionPlayer) setSeekFail(v bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seekFail = v
}

func (p *round55FusionPlayer) curPos() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pos
}

func (p *round55FusionPlayer) curRate() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rate
}

func (p *round55FusionPlayer) rateCalls() []float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]float64(nil), p.rateLog...)
}

func (p *round55FusionPlayer) seekCalls() []time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]time.Duration(nil), p.seeks...)
}

// round55Clock is a fully deterministic fake wall clock.
type round55Clock struct {
	now time.Time
}

func (c *round55Clock) Now() time.Time { return c.now }

func (c *round55Clock) Advance(d time.Duration) { c.now = c.now.Add(d) }

// round55NewScheduledFusion builds an engine over two ready players, schedules playback, and
// advances past the 2.5s initial grace window. Both players start at 2s with no offsets.
func round55NewScheduledFusion() (video, audio *round55FusionPlayer, engine *FusionSyncEngine, clock *round55Clock) {
	video = &round55FusionPlayer{ready: true, pos: 2 * time.Second}
	audio = &round55FusionPlayer{ready: true, pos: 2 * time.Second}
	engine = NewFusionSyncEngine(video, audio)
	clock = &round55Clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	engine.nowFn = clock.Now
	if _, corrected := engine.Step(); !corrected {
		panic("round55: initial schedule failed")
	}
	clock.Advance(3 * time.Second)
	return
}

func TestRound55FusionInitialSchedule(t *testing.T) {
	t.Run("seeks audio to calibrated target and starts both", func(t *testing.T) {
		video := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
		audio := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
		engine := NewFusionSyncEngine(video, audio)
		engine.SetOffsetMs(1000)
		clock := &round55Clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
		engine.nowFn = clock.Now

		drift, corrected := engine.Step()
		if !corrected || drift != 0 {
			t.Fatalf("schedule step: drift=%g corrected=%t, want 0/true", drift, corrected)
		}
		if got := audio.curPos(); got != 1*time.Second {
			t.Fatalf("audio not seeked to calibrated target: %s, want 1s", got)
		}
		if got := video.curPos(); got != 2*time.Second {
			t.Fatalf("video position moved during schedule: %s, want 2s", got)
		}
		if len(audio.seekCalls()) != 1 || audio.seekCalls()[0] != 1*time.Second {
			t.Fatalf("audio seeks = %v, want exactly one seek to 1s", audio.seekCalls())
		}
		if audio.curRate() != 1.0 || video.curRate() != 1.0 {
			t.Fatalf("schedule rates: video=%g audio=%g, want 1.0/1.0", video.curRate(), audio.curRate())
		}
		if video.plays != 1 || audio.plays != 1 {
			t.Fatalf("plays: video=%d audio=%d, want 1/1", video.plays, audio.plays)
		}
	})

	t.Run("waits for both players to become ready", func(t *testing.T) {
		video := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
		audio := &round55FusionPlayer{ready: false, pos: 2 * time.Second}
		engine := NewFusionSyncEngine(video, audio)
		clock := &round55Clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
		engine.nowFn = clock.Now

		if drift, corrected := engine.Step(); corrected || drift != 0 {
			t.Fatalf("step before ready: drift=%g corrected=%t, want 0/false", drift, corrected)
		}
		if len(audio.seekCalls()) != 0 || len(audio.rateCalls()) != 0 || audio.plays != 0 {
			t.Fatalf("audio touched before ready: seeks=%v rates=%v plays=%d", audio.seekCalls(), audio.rateCalls(), audio.plays)
		}

		audio.setReady(true)
		if _, corrected := engine.Step(); !corrected {
			t.Fatal("expected schedule once both players are ready")
		}
		if audio.curPos() != 2*time.Second || audio.plays != 1 {
			t.Fatalf("audio after schedule: pos=%s plays=%d", audio.curPos(), audio.plays)
		}
	})

	t.Run("nil players are safe no-ops", func(t *testing.T) {
		engine := NewFusionSyncEngine(nil, nil)
		if drift, corrected := engine.Step(); corrected || drift != 0 {
			t.Fatalf("nil-player step: drift=%g corrected=%t, want 0/false", drift, corrected)
		}
		engine.SetBaseRate(2.0) // must not panic even with nil players
		engine.SetOffsetMs(500)
		if got := engine.AdjustOffsetMs(100); got != 600 {
			t.Fatalf("AdjustOffsetMs = %d, want 600", got)
		}
		engine.SetHomePodMode(true)
		if got := engine.EffectiveOffsetMs(); got != 400 {
			t.Fatalf("EffectiveOffsetMs = %d, want 400", got)
		}
		if got := engine.TargetAudioPosition(1 * time.Second); got != 600*time.Millisecond {
			t.Fatalf("TargetAudioPosition = %s, want 600ms", got)
		}
	})
}

func TestRound55FusionGraceWindowSuppressesCorrection(t *testing.T) {
	video := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
	audio := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
	engine := NewFusionSyncEngine(video, audio)
	clock := &round55Clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	engine.nowFn = clock.Now
	if _, corrected := engine.Step(); !corrected {
		t.Fatal("expected schedule step")
	}
	target := engine.TargetAudioPosition(video.curPos())

	// Still inside the 2.5s grace window: a 400ms drift must not trigger any correction.
	clock.Advance(1 * time.Second)
	audio.setPos(target + 400*time.Millisecond)
	drift, corrected := engine.Step()
	if corrected || drift != 0 {
		t.Fatalf("in-grace step: drift=%g corrected=%t, want 0/false", drift, corrected)
	}
	if got := audio.rateCalls(); len(got) != 1 || got[0] != 1.0 {
		t.Fatalf("in-grace rate calls = %v, want only the schedule call [1]", got)
	}
	if len(audio.seekCalls()) != 1 {
		t.Fatalf("in-grace seeks = %d, want only the schedule seek", len(audio.seekCalls()))
	}

	// The grace window ends exactly 2.5s after scheduling: at +2499ms still suppressed,
	// at +2500ms the engine must correct.
	clock.Advance(1499 * time.Millisecond)
	if drift, corrected := engine.Step(); corrected || drift != 0 {
		t.Fatalf("step at grace-1ms: drift=%g corrected=%t, want 0/false", drift, corrected)
	}
	clock.Advance(1 * time.Millisecond)
	drift, corrected = engine.Step()
	if !corrected || drift != 400 {
		t.Fatalf("step at grace end: drift=%g corrected=%t, want 400/true", drift, corrected)
	}
	if audio.curRate() != 0.95 {
		t.Fatalf("post-grace audio rate = %g, want 0.95 (audio ahead, slow down)", audio.curRate())
	}
}

func TestRound55FusionMicroRateDirectionAndConvergence(t *testing.T) {
	video, audio, engine, _ := round55NewScheduledFusion()
	target := engine.TargetAudioPosition(video.curPos())

	// Audio 300ms ahead of target: slow audio down to 0.95x, leave video untouched.
	audio.setPos(target + 300*time.Millisecond)
	drift, corrected := engine.Step()
	if !corrected || drift != 300 {
		t.Fatalf("ahead step: drift=%g corrected=%t, want 300/true", drift, corrected)
	}
	if audio.curRate() != 0.95 {
		t.Fatalf("audio rate after ahead drift = %g, want 0.95", audio.curRate())
	}
	if video.curRate() != 1.0 {
		t.Fatalf("video rate changed during audio correction: %g, want 1.0", video.curRate())
	}
	if audio.curPos() != target+300*time.Millisecond {
		t.Fatalf("micro-correction must not seek: audio=%s", audio.curPos())
	}
	if engine.correctingRole != RoleAudio {
		t.Fatalf("correctingRole = %q, want %q", engine.correctingRole, RoleAudio)
	}

	// Audio 250ms behind target: speed audio up to 1.05x.
	audio.setPos(target - 250*time.Millisecond)
	drift, corrected = engine.Step()
	if !corrected || drift != -250 {
		t.Fatalf("behind step: drift=%g corrected=%t, want -250/true", drift, corrected)
	}
	if audio.curRate() != 1.05 {
		t.Fatalf("audio rate after behind drift = %g, want 1.05", audio.curRate())
	}

	// Aligned: restore both players to base rate.
	audio.setPos(target)
	drift, corrected = engine.Step()
	if corrected || drift != 0 {
		t.Fatalf("aligned step: drift=%g corrected=%t, want 0/false", drift, corrected)
	}
	if audio.curRate() != 1.0 || video.curRate() != 1.0 {
		t.Fatalf("rates after convergence: video=%g audio=%g, want 1.0/1.0", video.curRate(), audio.curRate())
	}
	if engine.correctingRole != "" {
		t.Fatalf("correctingRole after convergence = %q, want empty", engine.correctingRole)
	}
}

func TestRound55FusionMicroRateScalesWithBaseRate(t *testing.T) {
	video := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
	audio := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
	engine := NewFusionSyncEngine(video, audio)
	clock := &round55Clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	engine.nowFn = clock.Now

	engine.SetBaseRate(2.0)
	if len(video.rateCalls()) != 0 || len(audio.rateCalls()) != 0 {
		t.Fatalf("pre-schedule SetBaseRate touched players: video=%v audio=%v", video.rateCalls(), audio.rateCalls())
	}

	if _, corrected := engine.Step(); !corrected {
		t.Fatal("expected schedule step")
	}
	if video.curRate() != 2.0 || audio.curRate() != 2.0 {
		t.Fatalf("schedule rates: video=%g audio=%g, want 2.0/2.0", video.curRate(), audio.curRate())
	}

	clock.Advance(3 * time.Second)
	audio.setPos(engine.TargetAudioPosition(video.curPos()) + 300*time.Millisecond)
	if drift, corrected := engine.Step(); !corrected || drift != 300 {
		t.Fatalf("2x drift step: drift=%g corrected=%t, want 300/true", drift, corrected)
	}
	if audio.curRate() != 1.9 {
		t.Fatalf("2x nudge rate = %g, want 1.9 (2.0*(1-0.05))", audio.curRate())
	}
	if video.curRate() != 2.0 {
		t.Fatalf("video rate during 2x correction = %g, want 2.0", video.curRate())
	}
}

func TestRound55FusionCorrectionWindowRestoresBaseRate(t *testing.T) {
	video, audio, engine, clock := round55NewScheduledFusion()
	target := engine.TargetAudioPosition(video.curPos())

	// Start a micro-rate correction; its window ends 2s from now.
	audio.setPos(target + 300*time.Millisecond)
	if _, corrected := engine.Step(); !corrected {
		t.Fatal("expected micro-rate correction")
	}

	// Let the window lapse with drift still above threshold: the completion path must restore
	// both players to base before the fresh correction re-nudges the audio.
	clock.Advance(2500 * time.Millisecond)
	drift, corrected := engine.Step()
	if !corrected || drift != 300 {
		t.Fatalf("post-window step: drift=%g corrected=%t, want 300/true", drift, corrected)
	}
	if got := audio.rateCalls(); len(got) != 4 || got[0] != 1.0 || got[1] != 0.95 || got[2] != 1.0 || got[3] != 0.95 {
		t.Fatalf("audio rate log = %v, want [1 (schedule) 0.95 (nudge) 1 (window restore) 0.95 (re-nudge)]", got)
	}
	if got := video.rateCalls(); len(got) != 2 || got[0] != 1.0 || got[1] != 1.0 {
		t.Fatalf("video rate log = %v, want [1 (schedule) 1 (window restore)]", got)
	}

	// Converge after the next window completes: rates settle at base with no seek.
	clock.Advance(2500 * time.Millisecond)
	audio.setPos(target)
	drift, corrected = engine.Step()
	if corrected || drift != 0 {
		t.Fatalf("converged post-window step: drift=%g corrected=%t, want 0/false", drift, corrected)
	}
	if audio.curRate() != 1.0 || video.curRate() != 1.0 {
		t.Fatalf("rates after window converge: video=%g audio=%g, want 1.0/1.0", video.curRate(), audio.curRate())
	}
	if len(audio.seekCalls()) != 1 {
		t.Fatalf("seeks = %d, want only the schedule seek (no hard seek expected)", len(audio.seekCalls()))
	}
}

func TestRound55FusionHardSeekOnExtremeDrift(t *testing.T) {
	video, audio, engine, _ := round55NewScheduledFusion()
	target := engine.TargetAudioPosition(video.curPos())

	// Nudge first so the hard seek must also restore the audio rate.
	audio.setPos(target + 300*time.Millisecond)
	if _, corrected := engine.Step(); !corrected || audio.curRate() != 0.95 {
		t.Fatalf("nudge step: corrected=%t rate=%g", corrected, audio.curRate())
	}

	// Extreme drift (1600ms) triggers an immediate hard seek to the calibrated target.
	audio.setPos(target + 1600*time.Millisecond)
	drift, corrected := engine.Step()
	if !corrected || drift != 1600 {
		t.Fatalf("extreme drift step: drift=%g corrected=%t, want 1600/true", drift, corrected)
	}
	if audio.curPos() != target {
		t.Fatalf("hard seek landed at %s, want %s", audio.curPos(), target)
	}
	if audio.curRate() != 1.0 {
		t.Fatalf("hard seek left audio rate at %g, want 1.0 (base restored)", audio.curRate())
	}
	if engine.correctingRole != "" || engine.ineffectiveCorrectionCount != 0 {
		t.Fatalf("post-seek state: role=%q count=%d, want empty/0", engine.correctingRole, engine.ineffectiveCorrectionCount)
	}
	if got := audio.seekCalls(); len(got) != 2 || got[1] != target {
		t.Fatalf("seeks = %v, want schedule + hard seek to %s", got, target)
	}

	// Aligned after the seek: quiet tick.
	if drift, corrected := engine.Step(); corrected || drift != 0 {
		t.Fatalf("post-seek aligned step: drift=%g corrected=%t, want 0/false", drift, corrected)
	}

	// A wildly negative audio position (broken player state) also resolves via hard seek.
	audio.setPos(-2 * time.Second)
	drift, corrected = engine.Step()
	if !corrected || drift != -4000 {
		t.Fatalf("negative position step: drift=%g corrected=%t, want -4000/true", drift, corrected)
	}
	if audio.curPos() != target {
		t.Fatalf("negative position not hard-seeked: audio=%s, want %s", audio.curPos(), target)
	}
}

func TestRound55FusionIneffectiveCorrectionsEscalateToHardSeek(t *testing.T) {
	video, audio, engine, clock := round55NewScheduledFusion()
	target := engine.TargetAudioPosition(video.curPos())

	// Constant 300ms drift: the first tick nudges, three ineffective follow-ups escalate to a
	// hard seek on the fourth consecutive above-threshold tick. Each attempt completes a full
	// 2s correction window; ticks inside one window are not failures.
	for attempt := 1; attempt <= 4; attempt++ {
		clock.Advance(2 * time.Second)
		audio.setPos(target + 300*time.Millisecond)
		drift, corrected := engine.Step()
		if !corrected || drift != 300 {
			t.Fatalf("attempt %d: drift=%g corrected=%t, want 300/true", attempt, drift, corrected)
		}
		if attempt < 4 {
			if audio.curPos() != target+300*time.Millisecond {
				t.Fatalf("attempt %d unexpectedly sought: audio=%s", attempt, audio.curPos())
			}
			if audio.curRate() != 0.95 {
				t.Fatalf("attempt %d nudge rate = %g, want 0.95", attempt, audio.curRate())
			}
		}
	}
	if audio.curPos() != target || audio.curRate() != 1.0 {
		t.Fatalf("after escalation: audio=%s rate=%g, want %s at 1.0", audio.curPos(), audio.curRate(), target)
	}
	if got := audio.seekCalls(); len(got) != 2 || got[1] != target {
		t.Fatalf("seeks = %v, want schedule + one escalation seek to %s", got, target)
	}
}

func TestRound55FusionFailedHardSeekRetries(t *testing.T) {
	video, audio, engine, clock := round55NewScheduledFusion()
	target := engine.TargetAudioPosition(video.curPos())

	// A player that ignores seeks must be retried while extreme drift persists,
	// but only after each seek's settling window elapsed: a seek still in
	// flight must not be stacked on or counted as failed.
	audio.setSeekFail(true)
	audio.setPos(target + 1600*time.Millisecond)
	for want := 1; want <= 3; want++ {
		if drift, corrected := engine.Step(); !corrected || drift != 1600 {
			t.Fatalf("failed-seek tick %d: drift=%g corrected=%t, want 1600/true", want, drift, corrected)
		}
		if got := len(audio.seekCalls()); got != want+1 { // +1 for the schedule seek
			t.Fatalf("after tick %d seeks = %d, want %d", want, got, want+1)
		}
		clock.Advance(fusionHardSeekSettleWindow)
	}

	// Once the player accepts seeks again the engine recovers on the next tick.
	audio.setSeekFail(false)
	if _, corrected := engine.Step(); !corrected {
		t.Fatal("expected recovery seek once player accepts seeks")
	}
	if audio.curPos() != target {
		t.Fatalf("recovered audio=%s, want %s", audio.curPos(), target)
	}
	if drift, corrected := engine.Step(); corrected || drift != 0 {
		t.Fatalf("post-recovery step: drift=%g corrected=%t, want 0/false", drift, corrected)
	}
}

func TestRound55FusionSetBaseRateAppliesToRunningPlayback(t *testing.T) {
	t.Run("steady playback adopts the new rate immediately", func(t *testing.T) {
		video, audio, engine, _ := round55NewScheduledFusion()
		target := engine.TargetAudioPosition(video.curPos())
		audio.setPos(target)

		// No active correction: the engine itself must push the new rate to both players.
		engine.SetBaseRate(1.5)
		if video.curRate() != 1.5 || audio.curRate() != 1.5 {
			t.Fatalf("rates after SetBaseRate: video=%g audio=%g, want 1.5/1.5", video.curRate(), audio.curRate())
		}

		// A quiet step with aligned players must not churn rates.
		beforeV, beforeA := len(video.rateCalls()), len(audio.rateCalls())
		if drift, corrected := engine.Step(); corrected || drift != 0 {
			t.Fatalf("quiet step after rate change: drift=%g corrected=%t, want 0/false", drift, corrected)
		}
		if len(video.rateCalls()) != beforeV || len(audio.rateCalls()) != beforeA {
			t.Fatalf("quiet step churned rates: video=%v audio=%v", video.rateCalls(), audio.rateCalls())
		}

		// Corrections now nudge around the new base.
		audio.setPos(target + 300*time.Millisecond)
		if _, corrected := engine.Step(); !corrected {
			t.Fatal("expected correction at 1.5x")
		}
		if math.Abs(audio.curRate()-1.5*0.95) > 1e-9 {
			t.Fatalf("nudge at 1.5x = %g, want %g", audio.curRate(), 1.5*0.95)
		}
	})

	t.Run("rate change ends an active correction consistently", func(t *testing.T) {
		video, audio, engine, _ := round55NewScheduledFusion()
		target := engine.TargetAudioPosition(video.curPos())

		audio.setPos(target + 300*time.Millisecond)
		if _, corrected := engine.Step(); !corrected || audio.curRate() != 0.95 {
			t.Fatalf("nudge step: corrected=%t rate=%g", corrected, audio.curRate())
		}

		// Changing base mid-correction snaps both players to the new base and ends the correction.
		engine.SetBaseRate(2.0)
		if video.curRate() != 2.0 || audio.curRate() != 2.0 {
			t.Fatalf("rates after mid-correction SetBaseRate: video=%g audio=%g, want 2.0/2.0", video.curRate(), audio.curRate())
		}
		if engine.correctingRole != "" {
			t.Fatalf("correctingRole after SetBaseRate = %q, want empty", engine.correctingRole)
		}

		// The next correction nudges around the new base, not the old one.
		audio.setPos(target + 300*time.Millisecond)
		if drift, corrected := engine.Step(); !corrected || drift != 300 {
			t.Fatalf("post-change correction: drift=%g corrected=%t, want 300/true", drift, corrected)
		}
		if audio.curRate() != 1.9 {
			t.Fatalf("nudge after base change = %g, want 1.9", audio.curRate())
		}
		if video.curRate() != 2.0 {
			t.Fatalf("video rate after base change = %g, want 2.0", video.curRate())
		}
	})
}

func TestRound55FusionSetBaseRateSanitizesInvalidRates(t *testing.T) {
	video, audio, engine, _ := round55NewScheduledFusion()

	for _, tc := range []struct {
		name string
		rate float64
		want float64
	}{
		{"NaN falls back to 1.0", math.NaN(), 1.0},
		{"positive Inf falls back to 1.0", math.Inf(1), 1.0},
		{"negative Inf falls back to 1.0", math.Inf(-1), 1.0},
		{"zero falls back to 1.0", 0, 1.0},
		{"negative falls back to 1.0", -0.5, 1.0},
		{"valid slow rate is preserved", 0.25, 0.25},
		{"valid fast rate is preserved", 2.0, 2.0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine.SetBaseRate(tc.rate)
			if engine.baseRate != tc.want {
				t.Fatalf("baseRate = %g, want %g", engine.baseRate, tc.want)
			}
			if math.IsNaN(engine.baseRate) || math.IsInf(engine.baseRate, 0) {
				t.Fatalf("baseRate is not finite: %g", engine.baseRate)
			}
			// On running playback the sanitized base is what actually reaches the players.
			if video.curRate() != tc.want || audio.curRate() != tc.want {
				t.Fatalf("player rates: video=%g audio=%g, want %g", video.curRate(), audio.curRate(), tc.want)
			}
			for _, r := range append(video.rateCalls(), audio.rateCalls()...) {
				if math.IsNaN(r) || math.IsInf(r, 0) {
					t.Fatalf("non-finite rate %g reached a player", r)
				}
			}
		})
	}

	t.Run("Step guard neutralizes a poisoned base field", func(t *testing.T) {
		for _, poison := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 0, -1} {
			video := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
			audio := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
			engine := NewFusionSyncEngine(video, audio)
			clock := &round55Clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
			engine.nowFn = clock.Now
			engine.baseRate = poison

			if _, corrected := engine.Step(); !corrected {
				t.Fatalf("poison=%g: expected schedule step", poison)
			}
			if video.curRate() != 1.0 || audio.curRate() != 1.0 {
				t.Fatalf("poison=%g: player rates video=%g audio=%g, want 1.0/1.0", poison, video.curRate(), audio.curRate())
			}
		}
	})
}

func TestRound55FusionHomePodOffsetDirection(t *testing.T) {
	video := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
	audio := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
	engine := NewFusionSyncEngine(video, audio)
	clock := &round55Clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	engine.nowFn = clock.Now

	if got := engine.EffectiveOffsetMs(); got != 0 {
		t.Fatalf("initial EffectiveOffsetMs = %d, want 0", got)
	}

	// Enabling HomePod mode compensates ~200ms of AirPlay latency by holding the audio
	// clock AHEAD of the video clock (audio is heard ~200ms late).
	engine.SetHomePodMode(true)
	if got := engine.EffectiveOffsetMs(); got != -200 {
		t.Fatalf("HomePod EffectiveOffsetMs = %d, want -200", got)
	}
	if _, corrected := engine.Step(); !corrected {
		t.Fatal("expected schedule step with HomePod mode on")
	}
	if audio.curPos() != 2200*time.Millisecond {
		t.Fatalf("HomePod schedule seek = %s, want 2.2s (2s + 200ms latency)", audio.curPos())
	}
	clock.Advance(3 * time.Second)

	// Toggling HomePod mode off shifts the target back: audio now runs 200ms ahead of the
	// (uncompensated) target, so the engine slows it down.
	engine.SetHomePodMode(false)
	drift, corrected := engine.Step()
	if !corrected || drift != 200 {
		t.Fatalf("post-disable step: drift=%g corrected=%t, want 200/true", drift, corrected)
	}
	if audio.curRate() != 0.95 {
		t.Fatalf("post-disable audio rate = %g, want 0.95 (audio ahead, slow down)", audio.curRate())
	}

	// Re-enabling realigns the target with the audio clock and restores base rate.
	engine.SetHomePodMode(true)
	if drift, corrected := engine.Step(); corrected || drift != 0 {
		t.Fatalf("re-enable step: drift=%g corrected=%t, want 0/false", drift, corrected)
	}
	if audio.curRate() != 1.0 || video.curRate() != 1.0 {
		t.Fatalf("re-enable rates: video=%g audio=%g, want 1.0/1.0", video.curRate(), audio.curRate())
	}

	// HomePod compensation composes with a manual advance offset.
	engine.SetOffsetMs(-500)
	if got := engine.TargetAudioPosition(video.curPos()); got != 2700*time.Millisecond {
		t.Fatalf("combined target = %s, want 2.7s (2s + 500ms advance + 200ms latency)", got)
	}
	if got := engine.EffectiveOffsetMs(); got != -700 {
		t.Fatalf("combined EffectiveOffsetMs = %d, want -700", got)
	}
}

func TestRound55FusionManualOffsetClampsTargetAtStart(t *testing.T) {
	video := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
	audio := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
	engine := NewFusionSyncEngine(video, audio)
	clock := &round55Clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	engine.nowFn = clock.Now

	// A manual delay larger than the video position clamps the audio target at zero.
	engine.SetOffsetMs(3000)
	if got := engine.TargetAudioPosition(video.curPos()); got != 0 {
		t.Fatalf("clamped target = %s, want 0", got)
	}
	if got := engine.TargetAudioPosition(-5 * time.Second); got != 0 {
		t.Fatalf("negative video position target = %s, want 0", got)
	}
	if _, corrected := engine.Step(); !corrected {
		t.Fatal("expected schedule step")
	}
	if audio.curPos() != 0 {
		t.Fatalf("schedule with clamp seeked audio to %s, want 0", audio.curPos())
	}

	// Manual + HomePod offsets compose; adjustments accumulate and report the manual offset.
	engine.SetHomePodMode(true)
	if got := engine.EffectiveOffsetMs(); got != 3000-200 {
		t.Fatalf("combined offset = %d, want 2800", got)
	}
	if got := engine.AdjustOffsetMs(100); got != 3100 {
		t.Fatalf("AdjustOffsetMs = %d, want 3100 (manual offset only)", got)
	}
	if got := engine.AdjustOffsetMs(-200); got != 2900 {
		t.Fatalf("AdjustOffsetMs = %d, want 2900 (manual offset only)", got)
	}
	if got := engine.EffectiveOffsetMs(); got != 2900-200 {
		t.Fatalf("combined EffectiveOffsetMs = %d, want 2700", got)
	}
	if got := engine.TargetAudioPosition(video.curPos()); got != 0 {
		t.Fatalf("still-clamped target = %s, want 0", got)
	}

	// A negative (advance) offset pushes the target past the video position.
	engine.SetHomePodMode(false)
	engine.SetOffsetMs(-500)
	if got := engine.TargetAudioPosition(2 * time.Second); got != 2500*time.Millisecond {
		t.Fatalf("advance target = %s, want 2.5s", got)
	}
}

func TestRound55FusionFormatCalibrationOffset(t *testing.T) {
	for _, tc := range []struct {
		offsetMs int
		want     string
	}{
		{100, "音频延后 +100 ms"},
		{1, "音频延后 +1 ms"},
		{-100, "音频提前 -100 ms"},
		{0, "未微调 (0 ms)"},
	} {
		if got := FormatCalibrationOffset(tc.offsetMs); got != tc.want {
			t.Fatalf("FormatCalibrationOffset(%d) = %q, want %q", tc.offsetMs, got, tc.want)
		}
	}
}

func TestRound55FusionThresholdBoundary(t *testing.T) {
	video, audio, engine, _ := round55NewScheduledFusion()
	target := engine.TargetAudioPosition(video.curPos())

	// 149ms is within tolerance: no correction, no rate churn.
	audio.setPos(target + 149*time.Millisecond)
	drift, corrected := engine.Step()
	if corrected || drift != 149 {
		t.Fatalf("149ms step: drift=%g corrected=%t, want 149/false", drift, corrected)
	}
	if got := len(audio.rateCalls()); got != 1 {
		t.Fatalf("149ms step rate calls = %d, want 1 (schedule only)", got)
	}

	// Exactly at the 150ms threshold the engine starts correcting.
	audio.setPos(target + 150*time.Millisecond)
	drift, corrected = engine.Step()
	if !corrected || drift != 150 {
		t.Fatalf("150ms step: drift=%g corrected=%t, want 150/true", drift, corrected)
	}
	if audio.curRate() != 0.95 {
		t.Fatalf("150ms nudge rate = %g, want 0.95", audio.curRate())
	}
}

func TestRound55FusionConcurrentAccessIsRaceSafe(t *testing.T) {
	video := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
	audio := &round55FusionPlayer{ready: true, pos: 2 * time.Second}
	engine := NewFusionSyncEngine(video, audio)
	clock := &round55AtomicClock{base: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	engine.nowFn = clock.Now

	var wg sync.WaitGroup
	run := func(n int, fn func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < n; i++ {
				fn(i)
			}
		}()
	}

	const iters = 200
	run(iters, func(int) { _, _ = engine.Step() })
	run(iters, func(i int) {
		rates := []float64{0.5, 1.0, 1.5, 2.0, math.NaN(), math.Inf(1), 0, -1}
		engine.SetBaseRate(rates[i%len(rates)])
	})
	run(iters, func(i int) { engine.SetOffsetMs(i%2000 - 1000) })
	run(iters, func(i int) { engine.AdjustOffsetMs(100 - 200*(i%2)) })
	run(iters, func(i int) { engine.SetHomePodMode(i%2 == 0) })
	run(iters, func(i int) {
		_ = engine.TargetAudioPosition(time.Duration(i%10) * time.Second)
		_ = engine.EffectiveOffsetMs()
	})
	run(iters, func(i int) { clock.Advance(time.Duration(i%7) * time.Second) })

	wg.Wait()

	// The engine must remain in a sane state: a final valid rate lands on both players.
	engine.SetBaseRate(2.0)
	if engine.baseRate != 2.0 {
		t.Fatalf("final baseRate = %g, want 2.0", engine.baseRate)
	}
	if video.curRate() != 2.0 || audio.curRate() != 2.0 {
		t.Fatalf("final rates: video=%g audio=%g, want 2.0/2.0", video.curRate(), audio.curRate())
	}
	// Sanitization must have kept every non-finite rate away from the players.
	for _, r := range append(video.rateCalls(), audio.rateCalls()...) {
		if math.IsNaN(r) || math.IsInf(r, 0) || r <= 0 {
			t.Fatalf("invalid rate %g reached a player", r)
		}
	}
}

// round55AtomicClock is a race-safe fake clock for the concurrency test.
type round55AtomicClock struct {
	base  time.Time
	nanos atomic.Int64
}

func (c *round55AtomicClock) Now() time.Time { return c.base.Add(time.Duration(c.nanos.Load())) }

func (c *round55AtomicClock) Advance(d time.Duration) { c.nanos.Add(int64(d)) }
