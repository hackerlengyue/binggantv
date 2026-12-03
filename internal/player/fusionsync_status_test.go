package player

import (
	"math"
	"testing"
	"time"
)

// fusionStatusPlayable is a minimal deterministic FusionPlayable for the
// drift-status tests. The helpers under test are pure, so no locking is needed;
// every test drives the engine from a single goroutine.
type fusionStatusPlayable struct {
	ready, playing bool
	pos            time.Duration
	rate           float64
}

func (p *fusionStatusPlayable) Ready() bool             { return p.ready }
func (p *fusionStatusPlayable) Playing() bool           { return p.playing }
func (p *fusionStatusPlayable) Position() time.Duration { return p.pos }
func (p *fusionStatusPlayable) Play()                   { p.playing = true }
func (p *fusionStatusPlayable) Pause()                  { p.playing = false }
func (p *fusionStatusPlayable) Seek(d time.Duration)    { p.pos = d }
func (p *fusionStatusPlayable) SetRate(r float64)       { p.rate = r }

// fusionStatusClock is a deterministic wall clock for the engine integration
// tests.
type fusionStatusClock struct {
	now time.Time
}

func (c *fusionStatusClock) Now() time.Time          { return c.now }
func (c *fusionStatusClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

// fusionStatusScheduledEngine builds a fusion engine over ready players at a
// fixed 10s position, runs the initial schedule, and advances past the 2.5s
// grace window so Step reports measured drift instead of scheduling playback.
func fusionStatusScheduledEngine() (video, audio *fusionStatusPlayable, engine *FusionSyncEngine, clock *fusionStatusClock) {
	video = &fusionStatusPlayable{ready: true, pos: 10 * time.Second}
	audio = &fusionStatusPlayable{ready: true, pos: 10 * time.Second}
	engine = NewFusionSyncEngine(video, audio)
	clock = &fusionStatusClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	engine.nowFn = clock.Now
	if _, corrected := engine.Step(); !corrected {
		panic("fusionStatus: initial schedule did not run")
	}
	clock.Advance(3 * time.Second)
	return video, audio, engine, clock
}

func TestFusionEscalatesAfterConsecutiveFailedCorrections(t *testing.T) {
	for _, reset := range []string{"successful correction", "base rate change"} {
		t.Run(reset, func(t *testing.T) {
			video, audio, engine, clock := fusionStatusScheduledEngine()
			drift := 500 * time.Millisecond
			audio.pos = video.pos + drift
			engine.Step()
			for range 2 {
				clock.Advance(fusionCorrectionWindow)
				engine.Step()
			}
			switch reset {
			case "successful correction":
				drift -= 100 * time.Millisecond
				audio.pos = video.pos + drift
				clock.Advance(fusionCorrectionWindow)
				engine.Step()
			case "base rate change":
				engine.SetBaseRate(1.25)
				engine.Step()
			}

			for failures := 1; failures <= 3; failures++ {
				clock.Advance(fusionCorrectionWindow)
				engine.Step()
				want := video.pos + drift
				if failures == 3 {
					want = video.pos
				}
				if audio.pos != want {
					t.Fatalf("audio position after %d failed windows = %v, want %v", failures, audio.pos, want)
				}
			}
		})
	}
}

func TestFusionDriftClassifyStates(t *testing.T) {
	const zone = 50 * time.Millisecond

	cases := []struct {
		name      string
		holding   bool
		drift     time.Duration
		saved     int
		threshold time.Duration
		want      FusionDriftKind
	}{
		{"uncalibrated aligned", false, 0, 0, zone, FusionDriftUncalibrated},
		{"uncalibrated inside deadzone ahead", false, 49 * time.Millisecond, 0, zone, FusionDriftUncalibrated},
		{"uncalibrated inside deadzone behind", false, -49 * time.Millisecond, 0, zone, FusionDriftUncalibrated},
		{"deadzone boundary ahead is out of sync", false, 50 * time.Millisecond, 0, zone, FusionDriftAudioAhead},
		{"deadzone boundary behind is out of sync", false, -50 * time.Millisecond, 0, zone, FusionDriftAudioBehind},
		{"audio ahead", false, 120 * time.Millisecond, 0, zone, FusionDriftAudioAhead},
		{"audio behind", false, -80 * time.Millisecond, 0, zone, FusionDriftAudioBehind},
		{"saved offset in sync", false, 10 * time.Millisecond, 100, zone, FusionDriftSynced},
		{"saved offset does not mask measured drift ahead", false, 90 * time.Millisecond, 100, zone, FusionDriftAudioAhead},
		{"saved offset does not mask measured drift behind", false, -90 * time.Millisecond, -200, zone, FusionDriftAudioBehind},
		{"holding wins over large drift", true, 2 * time.Second, 100, zone, FusionDriftSyncing},
		{"holding wins over alignment", true, 0, 0, zone, FusionDriftSyncing},
		{"zero threshold aligned uncalibrated", false, 0, 0, 0, FusionDriftUncalibrated},
		{"zero threshold aligned synced", false, 0, 100, 0, FusionDriftSynced},
		{"zero threshold any drift ahead", false, time.Millisecond, 0, 0, FusionDriftAudioAhead},
		{"zero threshold any drift behind", false, -time.Millisecond, 0, 0, FusionDriftAudioBehind},
		{"negative threshold clamps to zero", false, 0, 0, -time.Second, FusionDriftUncalibrated},
		{"negative threshold still reports drift", false, -time.Millisecond, 0, -time.Second, FusionDriftAudioBehind},
		{"positive saved offset alone is not ahead", false, 0, 250, zone, FusionDriftSynced},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyFusionDrift(tc.holding, tc.drift, tc.saved, tc.threshold)
			if got != tc.want {
				t.Fatalf("ClassifyFusionDrift(holding=%t, drift=%s, saved=%d, threshold=%s) = %d, want %d",
					tc.holding, tc.drift, tc.saved, tc.threshold, got, tc.want)
			}
		})
	}
}

// TestFusionDriftSignMatchesEngineStep pins the sign convention to the engine:
// Step reports audio.Position()-target, so a positive drift is audio ahead.
func TestFusionDriftSignMatchesEngineStep(t *testing.T) {
	_, audio, engine, _ := fusionStatusScheduledEngine()
	const threshold = 20 * time.Millisecond

	cases := []struct {
		name      string
		audioPos  time.Duration
		wantDrift time.Duration
		wantKind  FusionDriftKind
	}{
		{"audio ahead of video", 10*time.Second + 120*time.Millisecond, 120 * time.Millisecond, FusionDriftAudioAhead},
		{"audio behind video", 10*time.Second - 80*time.Millisecond, -80 * time.Millisecond, FusionDriftAudioBehind},
		{"audio aligned with video", 10 * time.Second, 0, FusionDriftUncalibrated},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			audio.pos = tc.audioPos
			driftMs, _ := engine.Step()
			if got := time.Duration(driftMs) * time.Millisecond; got != tc.wantDrift {
				t.Fatalf("Step drift = %s, want %s", got, tc.wantDrift)
			}
			if got := ClassifyFusionDrift(false, tc.wantDrift, 0, threshold); got != tc.wantKind {
				t.Fatalf("ClassifyFusionDrift(%s) = %d, want %d", tc.wantDrift, got, tc.wantKind)
			}
		})
	}
}

// TestFusionDriftDeadzoneMatchesEngineThreshold pins the deadzone boundary to
// the engine's tolerance rule: strictly below the threshold is in sync, and the
// threshold itself starts a correction.
func TestFusionDriftDeadzoneMatchesEngineThreshold(t *testing.T) {
	_, audio, engine, _ := fusionStatusScheduledEngine()
	const threshold = 150 * time.Millisecond
	target := engine.TargetAudioPosition(10 * time.Second)

	audio.pos = target + 149*time.Millisecond
	driftMs, corrected := engine.Step()
	if corrected {
		t.Fatalf("149ms drift was corrected, want inside the deadzone")
	}
	if kind := ClassifyFusionDrift(false, time.Duration(driftMs)*time.Millisecond, 0, threshold); kind != FusionDriftUncalibrated {
		t.Fatalf("149ms classified as %d, want uncalibrated", kind)
	}

	audio.pos = target + 150*time.Millisecond
	driftMs, corrected = engine.Step()
	if !corrected {
		t.Fatalf("150ms drift was not corrected, want outside the deadzone")
	}
	if kind := ClassifyFusionDrift(false, time.Duration(driftMs)*time.Millisecond, 0, threshold); kind != FusionDriftAudioAhead {
		t.Fatalf("150ms classified as %d, want audio ahead", kind)
	}
}

func TestFusionDriftFormatLabels(t *testing.T) {
	cases := []struct {
		name  string
		kind  FusionDriftKind
		drift time.Duration
		saved int
		want  string
	}{
		{"syncing", FusionDriftSyncing, 250 * time.Millisecond, 0, "正在同步音画"},
		{"synced", FusionDriftSynced, 10 * time.Millisecond, 100, "已同步"},
		{"uncalibrated", FusionDriftUncalibrated, 0, 0, "未微调"},
		{"audio ahead", FusionDriftAudioAhead, 120 * time.Millisecond, 0, "音频提前 120ms"},
		{"audio behind", FusionDriftAudioBehind, -80 * time.Millisecond, 0, "音频延后 80ms"},
		{"ahead uses magnitude of negative drift", FusionDriftAudioAhead, -120 * time.Millisecond, 0, "音频提前 120ms"},
		{"behind uses magnitude of positive drift", FusionDriftAudioBehind, 80 * time.Millisecond, 0, "音频延后 80ms"},
		{"sub-millisecond truncates", FusionDriftAudioAhead, 120*time.Millisecond + 600*time.Microsecond, 0, "音频提前 120ms"},
		{"saved offset does not alter synced label", FusionDriftSynced, 0, 250, "已同步"},
		{"unknown kind falls back to uncalibrated", FusionDriftKind(99), 500 * time.Millisecond, 0, "未微调"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatFusionDriftLabel(tc.kind, tc.drift, tc.saved, nil); got != tc.want {
				t.Fatalf("FormatFusionDriftLabel(%d, %s, %d, nil) = %q, want %q",
					tc.kind, tc.drift, tc.saved, got, tc.want)
			}
		})
	}
}

func TestFusionDriftFormatLocalization(t *testing.T) {
	dict := map[string]string{
		"正在同步音画":    "Syncing audio and video",
		"已同步":       "In sync",
		"未微调":       "Not adjusted",
		"音频提前 %dms": "Audio ahead by %dms",
		"音频延后 %dms": "Audio behind by %dms",
	}
	var seen []string
	tr := func(s string) string {
		seen = append(seen, s)
		if v, ok := dict[s]; ok {
			return v
		}
		return s
	}

	cases := []struct {
		name  string
		kind  FusionDriftKind
		drift time.Duration
		want  string
	}{
		{"syncing", FusionDriftSyncing, 0, "Syncing audio and video"},
		{"synced", FusionDriftSynced, 0, "In sync"},
		{"uncalibrated", FusionDriftUncalibrated, 0, "Not adjusted"},
		{"audio ahead", FusionDriftAudioAhead, 120 * time.Millisecond, "Audio ahead by 120ms"},
		{"audio behind", FusionDriftAudioBehind, -80 * time.Millisecond, "Audio behind by 80ms"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seen = seen[:0]
			if got := FormatFusionDriftLabel(tc.kind, tc.drift, 0, tr); got != tc.want {
				t.Fatalf("FormatFusionDriftLabel(%d, %s, tr) = %q, want %q", tc.kind, tc.drift, got, tc.want)
			}
			if len(seen) != 1 {
				t.Fatalf("translator calls = %d, want 1", len(seen))
			}
		})
	}

	// The translator receives the whole format string, so dictionaries can move
	// the numeric placeholder for their own word order.
	seen = seen[:0]
	_ = FormatFusionDriftLabel(FusionDriftAudioAhead, 120*time.Millisecond, 0, tr)
	if len(seen) != 1 || seen[0] != "音频提前 %dms" {
		t.Fatalf("translator key = %q, want %q", seen, "音频提前 %dms")
	}
}

func TestFusionKeepsTimeAndRateInRange(t *testing.T) {
	video, audio, engine, clock := fusionStatusScheduledEngine()
	t.Run("unavailable-clock", func(t *testing.T) {
		audio.pos = -time.Nanosecond
		if drift, corrected := engine.Step(); drift != 0 || corrected || audio.pos >= 0 {
			t.Errorf("negative audio clock produced drift %v, correction %v, position %v", drift, corrected, audio.pos)
		}
	})
	t.Run("rate", func(t *testing.T) {
		engine.SetBaseRate(math.MaxFloat64)
		audio.pos = video.pos - time.Second
		clock.Advance(3 * time.Second)
		if _, ok := engine.Step(); !ok || math.IsInf(audio.rate, 0) {
			t.Errorf("micro-correction at largest finite rate produced %v", audio.rate)
		}
	})
	t.Run("seek-target", func(t *testing.T) {
		engine.SetOffsetMs(-200)
		if got := engine.TargetAudioPosition(math.MaxInt64 - time.Millisecond); got != math.MaxInt64 {
			t.Errorf("target wrapped to %v", got)
		}
		engine.SetOffsetMs(math.MaxInt)
		if got := engine.TargetAudioPosition(time.Second); got != 0 {
			t.Errorf("large delay sought to %v", got)
		}
	})
	t.Run("overlay", func(t *testing.T) {
		kind := ClassifyFusionDrift(false, time.Duration(math.MinInt64), 0, time.Millisecond)
		if got := FormatFusionDriftLabel(kind, time.Duration(math.MinInt64), 0, nil); got != "音频延后 9223372036854ms" {
			t.Errorf("minimum clock delta label = %q", got)
		}
	})
}
