package main

import (
	"slices"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/subtitle"
)

func TestRollingCatchupOverlayRendersFreshWallClockCaptions(t *testing.T) {
	cases := []struct {
		name     string
		lookback func(now time.Time) *player.LookBackSession
	}{
		{
			name: "still airing programme",
			lookback: func(now time.Time) *player.LookBackSession {
				return &player.LookBackSession{
					ProgramStart: now.Add(-20 * time.Minute),
					ProgramEnd:   now.Add(40 * time.Minute),
					CatchupURL:   "https://example.test/catchup-live.m3u8",
				}
			},
		},
		{
			name: "live timeline catchup",
			lookback: func(now time.Time) *player.LookBackSession {
				return &player.LookBackSession{
					ProgramStart:        now.Add(-2 * time.Hour),
					ProgramEnd:          now.Add(-1 * time.Hour),
					CatchupURL:          "https://example.test/catchup-rolling.m3u8",
					FollowsLiveTimeline: true,
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			a.dispatchFn = func(fn func()) { fn() }
			a.settings.asrModelName = "未选择"
			a.player.playing = true
			a.player.subtitleMode = 2
			a.player.knownDuration = 30 * time.Minute
			a.player.lookback = tc.lookback(time.Now())

			pos := 10 * time.Minute
			a.startCurrentLiveSubtitleSession(pos)
			if a.player.subSession == nil {
				t.Fatal("expected rolling catch-up ASR session to be created")
			}
			if a.player.subSession.IsFinite() {
				t.Fatal("rolling catch-up ASR session should run in live/wall-clock mode, not finite")
			}

			tt := newSubtitleOverlayHarness(t, func() {
				a.renderPlayerSubtitleOverlay(pos, true)
			}, 640, 360)

			// Inject a fresh wall-clock caption with zero MediaEnd (the exact shape
			// LiveASRSession emits when isFinite() is false).
			a.applyLiveCaption(subtitle.LiveSubtitleLine{
				ID:        1,
				Original:  "Rolling catch-up live caption",
				Final:     true,
				Timestamp: playerTestClock,
				MediaEnd:  0,
			})

			tt.rebuild()
			if !tt.HasText("Rolling catch-up live caption") {
				t.Fatalf("rolling catch-up wall-clock caption did not render in overlay; texts=%v", tt.Texts())
			}

			// Verify wall-clock expiry still removes stale captions after captionHold (12s).
			tt.Advance(13 * time.Second)
			if tt.HasText("Rolling catch-up live caption") {
				t.Fatalf("stale rolling catch-up caption remained after 12s hold; texts=%v", tt.Texts())
			}
		})
	}
}

func TestBoundedCatchupArchiveOverlaySelectsStrictlyByMediaPlayhead(t *testing.T) {
	a := newApp()
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.asrModelName = "未选择"
	a.player.playing = true
	a.player.subtitleMode = 2
	a.player.knownDuration = 60 * time.Minute
	a.player.lookback = &player.LookBackSession{
		ProgramStart:        time.Now().Add(-2 * time.Hour),
		ProgramEnd:          time.Now().Add(-1 * time.Hour),
		CatchupURL:          "https://example.test/catchup-archive.m3u8",
		FollowsLiveTimeline: false,
	}

	a.startCurrentLiveSubtitleSession(10 * time.Second)
	if a.player.subSession == nil || !a.player.subSession.IsFinite() {
		t.Fatalf("bounded catch-up archive should use finite ASR timing mode; session=%v", a.player.subSession)
	}

	pos := 5 * time.Second
	tt := newSubtitleOverlayHarness(t, func() {
		a.renderPlayerSubtitleOverlay(pos, true)
	}, 640, 360)

	// Inject a finite caption for [8s, 12s] plus a zero-MediaEnd caption that
	// must be ignored in finite mode.
	a.player.subLiveLines = []subtitle.LiveSubtitleLine{
		{
			ID:         1,
			Original:   "Bounded archive caption",
			Final:      true,
			Timestamp:  playerTestClock,
			MediaStart: 8 * time.Second,
			MediaEnd:   12 * time.Second,
		},
		{
			ID:        2,
			Original:  "Unexpected zero MediaEnd line",
			Final:     true,
			Timestamp: playerTestClock,
			MediaEnd:  0,
		},
	}

	// Before MediaStart (5s < 8s): neither line should render.
	tt.rebuild()
	if tt.HasText("Bounded archive caption") || tt.HasText("Unexpected zero MediaEnd line") {
		t.Fatalf("caption rendered before MediaStart at pos=%v; texts=%v", pos, tt.Texts())
	}

	// Inside active media window (10s): bounded caption renders, zero-MediaEnd stays filtered out.
	pos = 10 * time.Second
	tt.rebuild()
	if !tt.HasText("Bounded archive caption") {
		t.Fatalf("bounded archive caption missing at active playhead pos=%v; texts=%v", pos, tt.Texts())
	}
	if tt.HasText("Unexpected zero MediaEnd line") {
		t.Fatalf("zero-MediaEnd line should not render in finite archive mode; texts=%v", tt.Texts())
	}

	// Past MediaEnd + 12s hold (25s): caption clears.
	pos = 25 * time.Second
	tt.rebuild()
	if tt.HasText("Bounded archive caption") {
		t.Fatalf("bounded archive caption lingered past hold at pos=%v; texts=%v", pos, tt.Texts())
	}
}

func TestFiniteASRUsesPlaybackRateAndRestartsOnSpeedChange(t *testing.T) {
	a := newApp()
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.asrModelName = "未选择"
	a.player.isLocalFile = true
	a.player.localPath = "/tmp/movie.mp4"
	a.player.channel = model.Channel{model.KeyName: "Movie", model.KeyURL: "/tmp/movie.mp4"}
	a.player.playing = true
	a.player.subtitleMode = 2
	a.player.knownDuration = 10 * time.Minute

	idx2x := slices.Index(rateValues, 2.0)
	idxHalf := slices.Index(rateValues, 0.5)
	if idx2x < 0 || idxHalf < 0 {
		t.Fatalf("rateValues missing 2.0 or 0.5: %v", rateValues)
	}

	// Start finite playback with AI subtitles at 2.0x.
	a.player.rateIdx = idx2x
	a.startCurrentLiveSubtitleSession(0)
	first := a.player.subSession
	if first == nil {
		t.Fatal("expected finite ASR session at 2.0x")
	}
	if !first.IsFinite() {
		t.Fatal("expected finite ASR session")
	}
	if got := first.PlaybackRate(); got != 2.0 {
		t.Fatalf("initial ASR PlaybackRate = %v, want 2.0", got)
	}
	args2x, err := first.AudioCaptureArgs()
	if err != nil {
		t.Fatalf("AudioCaptureArgs at 2.0x: %v", err)
	}
	rrIdx := slices.Index(args2x, "-readrate")
	if rrIdx < 0 || rrIdx+1 >= len(args2x) || args2x[rrIdx+1] != "2" {
		t.Fatalf("2.0x capture args missing -readrate 2: %q", args2x)
	}

	// Simulate an active capture cancellation handle and stale line from 2.0x.
	firstCancelled := false
	a.player.subASRCancel = func() { firstCancelled = true }
	a.applyLiveCaption(subtitle.LiveSubtitleLine{
		ID:         1,
		Original:   "old 2x line",
		MediaStart: 10 * time.Second,
		MediaEnd:   14 * time.Second,
	})

	// Switch playback speed to 0.5x at a non-zero playhead (42s).
	playhead := 42 * time.Second
	a.applyPlayerPlaybackRate(idxHalf, time.Now(), playhead, false, nil, func(s string) string { return s })

	if !firstCancelled {
		t.Fatal("switching playback speed did not cancel previous finite ASR capture")
	}
	second := a.player.subSession
	if second == nil || second == first {
		t.Fatal("switching playback speed did not create a fresh finite ASR session")
	}
	if len(a.player.subLiveLines) != 0 {
		t.Fatalf("stale captions were not cleared on speed-change restart: %+v", a.player.subLiveLines)
	}
	if got := second.PlaybackRate(); got != 0.5 {
		t.Fatalf("restarted ASR PlaybackRate = %v, want 0.5", got)
	}
	if got := second.StartOffset(); got != playhead {
		t.Fatalf("restarted ASR StartOffset = %v, want %v", got, playhead)
	}
	argsHalf, err := second.AudioCaptureArgs()
	if err != nil {
		t.Fatalf("AudioCaptureArgs at 0.5x: %v", err)
	}
	rrIdx = slices.Index(argsHalf, "-readrate")
	if rrIdx < 0 || rrIdx+1 >= len(argsHalf) || argsHalf[rrIdx+1] != "0.5" {
		t.Fatalf("0.5x capture args missing -readrate 0.5: %q", argsHalf)
	}
	ssIdx := slices.Index(argsHalf, "-ss")
	if ssIdx < 0 || ssIdx+1 >= len(argsHalf) || argsHalf[ssIdx+1] != "42.000" {
		t.Fatalf("0.5x capture args missing -ss 42.000: %q", argsHalf)
	}
}

func TestSpeedChangeSkipsRestartForLiveOrPausedAndResumeUsesUpdatedRate(t *testing.T) {
	idx2x := slices.Index(rateValues, 2.0)
	idx15x := slices.Index(rateValues, 1.5)
	if idx2x < 0 || idx15x < 0 {
		t.Fatalf("rateValues missing expected speeds: %v", rateValues)
	}

	t.Run("live stream does not restart ASR", func(t *testing.T) {
		a := newApp()
		a.dispatchFn = func(fn func()) { fn() }
		a.settings.asrModelName = "未选择"
		a.player.channel = model.Channel{model.KeyName: "Live TV", model.KeyURL: "https://example.test/live.m3u8"}
		a.player.playing = true
		a.player.subtitleMode = 2
		a.player.rateIdx = playerDefaultRateIdx

		a.startCurrentLiveSubtitleSession(0)
		liveSess := a.player.subSession
		if liveSess == nil || liveSess.IsFinite() {
			t.Fatalf("expected non-finite live ASR session, got %v", liveSess)
		}
		cancelled := false
		a.player.subASRCancel = func() { cancelled = true }

		a.applyPlayerPlaybackRate(idx2x, time.Now(), 30*time.Second, false, nil, func(s string) string { return s })
		if cancelled || a.player.subSession != liveSess {
			t.Fatalf("live ASR session should not restart on speed change: cancelled=%v replaced=%v", cancelled, a.player.subSession != liveSess)
		}
	})

	t.Run("paused finite playback defers new rate until resume", func(t *testing.T) {
		a := newApp()
		a.dispatchFn = func(fn func()) { fn() }
		a.settings.asrModelName = "未选择"
		a.player.isLocalFile = true
		a.player.localPath = "/tmp/paused.mp4"
		a.player.channel = model.Channel{model.KeyName: "Paused", model.KeyURL: "/tmp/paused.mp4"}
		a.player.playing = false
		a.player.subtitleMode = 2
		a.player.knownDuration = 5 * time.Minute
		a.player.rateIdx = playerDefaultRateIdx

		a.applyPlayerPlaybackRate(idx15x, time.Now(), 15*time.Second, false, nil, func(s string) string { return s })
		if a.player.subSession != nil {
			t.Fatal("speed change while paused must not start ASR capture")
		}

		// Resuming playback must pick up the updated 1.5x rate.
		a.player.playing = true
		a.startCurrentLiveSubtitleSession(15 * time.Second)
		if a.player.subSession == nil {
			t.Fatal("expected ASR session on resume")
		}
		if got := a.player.subSession.PlaybackRate(); got != 1.5 {
			t.Fatalf("resumed ASR PlaybackRate = %v, want 1.5", got)
		}
		if got := a.player.subSession.StartOffset(); got != 15*time.Second {
			t.Fatalf("resumed ASR StartOffset = %v, want 15s", got)
		}
	})
}

func TestFiniteASRLocalFileBeforeDurationLoadsUsesRateAndRestarts(t *testing.T) {
	idx2x := slices.Index(rateValues, 2.0)
	idx15x := slices.Index(rateValues, 1.5)
	if idx2x < 0 || idx15x < 0 {
		t.Fatalf("rateValues missing 2.0 or 1.5: %v", rateValues)
	}

	cases := []struct {
		name string
		url  string
	}{
		{name: "local path", url: "/tmp/unloaded-local.mp4"},
		{name: "file url", url: "file:///tmp/unloaded-local.mp4"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			a.dispatchFn = func(fn func()) { fn() }
			a.settings.asrModelName = "未选择"
			a.player.isLocalFile = false
			a.player.knownDuration = 0
			a.player.channel = model.Channel{model.KeyName: "Local Clip", model.KeyURL: tc.url}
			a.player.playing = true
			a.player.subtitleMode = 2
			a.player.rateIdx = idx2x

			// Precondition: before duration metadata loads, liveASRInputFinite()
			// is still false while the local stream target is inherently finite.
			if a.liveASRInputFinite() {
				t.Fatal("test precondition failed: expected liveASRInputFinite() == false before duration loads")
			}

			initialPos := 12 * time.Second
			a.startCurrentLiveSubtitleSession(initialPos)
			first := a.player.subSession
			if first == nil {
				t.Fatal("expected finite ASR session for local file before duration loads")
			}
			if !first.IsFinite() || !a.player.subSessionFinite {
				t.Fatalf("expected finite local ASR session; sess.IsFinite=%v subSessionFinite=%v", first.IsFinite(), a.player.subSessionFinite)
			}
			if got := first.PlaybackRate(); got != 2.0 {
				t.Fatalf("initial local ASR PlaybackRate = %v, want 2.0", got)
			}
			if got := first.StartOffset(); got != initialPos {
				t.Fatalf("initial local ASR StartOffset = %v, want %v", got, initialPos)
			}
			args2x, err := first.AudioCaptureArgs()
			if err != nil {
				t.Fatalf("AudioCaptureArgs at 2.0x: %v", err)
			}
			rrIdx := slices.Index(args2x, "-readrate")
			if rrIdx < 0 || rrIdx+1 >= len(args2x) || args2x[rrIdx+1] != "2" {
				t.Fatalf("2.0x capture args missing -readrate 2: %q", args2x)
			}
			ssIdx := slices.Index(args2x, "-ss")
			if ssIdx < 0 || ssIdx+1 >= len(args2x) || args2x[ssIdx+1] != "12.000" {
				t.Fatalf("2.0x capture args missing -ss 12.000: %q", args2x)
			}

			firstCancelled := false
			a.player.subASRCancel = func() { firstCancelled = true }

			// Change speed to 1.5x while duration is still unloaded (0).
			playhead := 30 * time.Second
			a.applyPlayerPlaybackRate(idx15x, time.Now(), playhead, false, nil, func(s string) string { return s })

			if !firstCancelled {
				t.Fatal("speed change before duration loads did not cancel previous local finite ASR session")
			}
			second := a.player.subSession
			if second == nil || second == first {
				t.Fatal("speed change before duration loads did not restart local finite ASR session")
			}
			if !second.IsFinite() || !a.player.subSessionFinite {
				t.Fatalf("restarted local ASR session lost finite mode; sess.IsFinite=%v subSessionFinite=%v", second.IsFinite(), a.player.subSessionFinite)
			}
			if got := second.PlaybackRate(); got != 1.5 {
				t.Fatalf("restarted local ASR PlaybackRate = %v, want 1.5", got)
			}
			if got := second.StartOffset(); got != playhead {
				t.Fatalf("restarted local ASR StartOffset = %v, want %v", got, playhead)
			}
			args15x, err := second.AudioCaptureArgs()
			if err != nil {
				t.Fatalf("AudioCaptureArgs at 1.5x: %v", err)
			}
			rrIdx = slices.Index(args15x, "-readrate")
			if rrIdx < 0 || rrIdx+1 >= len(args15x) || args15x[rrIdx+1] != "1.5" {
				t.Fatalf("1.5x capture args missing -readrate 1.5: %q", args15x)
			}
			ssIdx = slices.Index(args15x, "-ss")
			if ssIdx < 0 || ssIdx+1 >= len(args15x) || args15x[ssIdx+1] != "30.000" {
				t.Fatalf("1.5x capture args missing -ss 30.000: %q", args15x)
			}
		})
	}
}
