package main

// Round 70 native-player synchronisation fixes (BUG-149, BUG-150, BUG-151).
//
// Every test here drives applyNativeSnapshot / applyPlayerSeek against the
// in-memory fakeNativePlayerSurface, so the fix is pinned on every platform
// this package builds for without a native engine, a window, or a display.

import (
	"sync"
	"testing"
	"time"

	"binggantv/internal/player"
	"binggantv/internal/store"
	"binggantv/internal/subtitle"
)

// round70TestApp builds a minimal app whose picture path is one fake native
// surface already attached to the current load. No dispatcher is bound, so
// dispatchTo runs inline and every applyNativeSnapshot call is synchronous.
func round70TestApp(t *testing.T, surf player.BackendSnapshot) (*app, *fakeNativePlayerSurface, uint64) {
	t.Helper()
	a := &app{settings: uiSettings{language: "简体中文"}}
	fake := newFakeNativePlayerSurface("round70-fake")
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	a.player.nativeSnap = surf
	a.player.loadReqID = 7
	a.player.sessionActive = true
	t.Cleanup(a.clearPlayerExtra)
	return a, fake, a.player.loadReqID
}

// round70FakeSeek returns the last seek position the surface recorded.
func round70FakeSeek(f *fakeNativePlayerSurface) float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seekPos
}

// round70FakeSubtitle returns the last embedded subtitle track id the surface
// was asked to select. The fake stores the id it was handed, so a test that
// expects no call asserts against the zero value it starts at.
func round70FakeSubtitle(f *fakeNativePlayerSurface) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subtitleTrack
}

func round70Snapshot(state string) player.BackendSnapshot {
	return player.BackendSnapshot{State: state, DurationSec: 3600}
}

// ---------------------------------------------------------------------------
// BUG-149: a seek queued before backend readiness must not be dropped.
// ---------------------------------------------------------------------------

// TestRound70SeekDeferredUntilBackendReady pins the core BUG-149 contract: a
// seek issued while the engine is still "loading" is NOT forwarded (both
// libmpv and KSPlayer/AVPlayer drop it) and stays pending, and the first ready
// snapshot applies it exactly once.
func TestRound70SeekDeferredUntilBackendReady(t *testing.T) {
	a, fake, reqID := round70TestApp(t, round70Snapshot("loading"))

	const target = 305 * time.Second
	a.seekPlayerTo(target, time.Hour)

	if got := round70FakeSeek(fake); got != 0 {
		t.Fatalf("seek forwarded to a not-ready engine: Seek(%v), want no call", got)
	}
	seek := a.player.pendingSeek
	if seek == nil {
		t.Fatal("pending seek was dropped instead of deferred")
	}
	if !seek.needsApply {
		t.Fatal("deferred seek cleared needsApply; applyNativeSnapshot can no longer land it")
	}
	if seek.target != target {
		t.Fatalf("deferred seek target = %v, want %v", seek.target, target)
	}
	if got := a.player.videoStartPos; got != target {
		t.Fatalf("videoStartPos = %v, want %v (the resume point is already known)", got, target)
	}

	// While loading, the seekbar must report the requested position rather than
	// the engine's stale 00:00 playhead — this was the frozen-seekbar half of
	// the bug.
	if pos := a.currentPlayerPosition(); pos != target {
		t.Fatalf("currentPlayerPosition() while loading = %v, want the pending target %v", pos, target)
	}

	// "ready" is the first snapshot the engine can honour it on.
	a.applyNativeSnapshot(fake, reqID, round70Snapshot("ready"))

	if got := round70FakeSeek(fake); got != target.Seconds() {
		t.Fatalf("Seek after ready = %v, want %v", got, target.Seconds())
	}
	if seek := a.player.pendingSeek; seek != nil && seek.needsApply {
		t.Fatal("pending seek still needsApply after the ready snapshot applied it")
	}

	// A second ready snapshot must not seek again.
	round70ResetFakeSeek(fake)
	a.applyNativeSnapshot(fake, reqID, player.BackendSnapshot{State: "playing", DurationSec: 3600, PositionSec: target.Seconds()})
	if got := round70FakeSeek(fake); got != 0 {
		t.Fatalf("already-applied seek was re-issued: Seek(%v)", got)
	}
	if pos := a.currentPlayerPosition(); pos != target || a.player.pendingSeek != nil {
		t.Fatalf("position = %v, pending seek = %+v, want completed seek at %v", pos, a.player.pendingSeek, target)
	}
	a.applyNativeSnapshot(fake, reqID, player.BackendSnapshot{State: "playing", DurationSec: 3600, PositionSec: target.Seconds() + 1})
	if pos := a.currentPlayerPosition(); pos != target+time.Second {
		t.Fatalf("position after seek = %v, want %v", pos, target+time.Second)
	}
}

// TestRound70SeekAppliedOnPlayingWithoutReady pins the "ready" fast path: some
// engines (mpv with auto-play) skip straight to "playing" without ever
// publishing a "ready" snapshot.
func TestRound70SeekAppliedOnPlayingWithoutReady(t *testing.T) {
	a, fake, reqID := round70TestApp(t, round70Snapshot("loading"))

	a.seekPlayerTo(90*time.Second, time.Hour)
	if got := round70FakeSeek(fake); got != 0 {
		t.Fatalf("seek forwarded before readiness: %v", got)
	}

	a.applyNativeSnapshot(fake, reqID, player.BackendSnapshot{State: "playing", DurationSec: 3600})

	if got := round70FakeSeek(fake); got != 90 {
		t.Fatalf("Seek after playing = %v, want 90", got)
	}
}

// TestRound70SeekClampsToDurationOnDeferredApply pins that the deferred apply
// still clamps the target to the duration the engine reported only after it
// became ready (the open-time seek had no duration to clamp against).
func TestRound70SeekClampsToDurationOnDeferredApply(t *testing.T) {
	a, fake, reqID := round70TestApp(t, player.BackendSnapshot{State: "loading"})

	a.seekPlayerTo(2*time.Hour, 0)
	if a.player.pendingSeek == nil || a.player.pendingSeek.target != 2*time.Hour {
		t.Fatalf("pending seek = %+v, want an unclamped 2h target", a.player.pendingSeek)
	}

	a.applyNativeSnapshot(fake, reqID, player.BackendSnapshot{State: "paused", DurationSec: 600})

	if got := round70FakeSeek(fake); got != 600 {
		t.Fatalf("deferred Seek = %v, want the clamped 600 s", got)
	}
	if got := a.player.pendingSeek.target; got != 10*time.Minute {
		t.Fatalf("deferred seek target = %v, want it clamped to the duration", got)
	}
}

func TestRound70DeferredSeekDoesNotCrossLoads(t *testing.T) {
	a, fake, reqID := round70TestApp(t, round70Snapshot("loading"))
	a.seekPlayerTo(15*time.Second, time.Hour)
	a.seekPlayerTo(30*time.Second, time.Hour)

	a.enterTerminalPlaybackFailure("native failure")
	if seek := a.player.pendingSeek; seek == nil || !seek.needsApply || seek.target != 30*time.Second {
		t.Fatalf("failure checkpoint = %+v, want the latest seek of 30 s", seek)
	}
	a.stopPlayerPlaybackHandles(true)
	if a.player.pendingSeek != nil {
		t.Fatal("channel switch retained the previous load's seek")
	}
	a.applyNativeSnapshot(fake, reqID, round70Snapshot("ready"))
	if got := round70FakeSeek(fake); got != 0 {
		t.Fatalf("stale ready snapshot applied a seek to %v", got)
	}
}

// TestRound70SeekNotDeferredOnReadyEngine pins the other direction: on an
// engine that is already ready the seek is forwarded immediately, so an
// ordinary mid-playback scrub never waits for a snapshot.
func TestRound70SeekNotDeferredOnReadyEngine(t *testing.T) {
	a, fake, _ := round70TestApp(t, player.BackendSnapshot{State: "playing", DurationSec: 3600, PositionSec: 10})

	a.seekPlayerTo(120*time.Second, time.Hour)

	if got := round70FakeSeek(fake); got != 120 {
		t.Fatalf("Seek on a ready engine = %v, want 120", got)
	}
	if seek := a.player.pendingSeek; seek != nil && seek.needsApply {
		t.Fatal("immediate seek left needsApply set")
	}
}

// TestRound70AttachNativePlayerDefersResumeSeek covers the reported trigger: a
// load attaches a surface that is still "loading", and the resume seek queued
// for it must survive until the engine reports ready.
func TestRound70AttachNativePlayerDefersResumeSeek(t *testing.T) {
	a := &app{settings: uiSettings{language: "简体中文"}}
	t.Cleanup(a.clearPlayerExtra)
	fake := newFakeNativePlayerSurface("round70-attach")
	fake.snapshot = player.BackendSnapshot{State: "loading", DurationSec: 1800}

	a.player.loadReqID = 11
	a.queuePlayerSeek(700 * time.Second)
	a.attachNativePlayer(fake, a.player.loadReqID, "", "", nil, "", true, false)
	t.Cleanup(a.detachNativePlayback)

	if got := round70FakeSeek(fake); got != 0 {
		t.Fatalf("attach forwarded a seek to the loading engine: %v", got)
	}
	if seek := a.player.pendingSeek; seek == nil || !seek.needsApply || seek.target != 700*time.Second {
		t.Fatalf("resume seek after attach = %+v, want a deferred 700 s target", seek)
	}

	a.applyNativeSnapshot(fake, a.player.loadReqID, player.BackendSnapshot{State: "ready", DurationSec: 1800})

	if got := round70FakeSeek(fake); got != 700 {
		t.Fatalf("deferred resume Seek = %v, want 700", got)
	}
}

// ---------------------------------------------------------------------------
// BUG-150: engine-owned PiP transport must fold back into a.player.playing.
// ---------------------------------------------------------------------------

// TestRound70PiPPauseAndResumeSyncPlayIntent covers both directions of the PiP
// transport: a paused snapshot publishes the pause (and saves progress), and
// the following playing snapshot restores the play intent.
func TestRound70PiPPauseAndResumeSyncPlayIntent(t *testing.T) {
	a, fake, reqID := round70TestApp(t, player.BackendSnapshot{
		State: "playing", DurationSec: 3600, PositionSec: 42, PiPSupported: true, PiPActive: true,
	})
	a.player.playing = true
	a.settings.recordPlaybackProgress = false

	a.applyNativeSnapshot(fake, reqID, player.BackendSnapshot{
		State: "paused", DurationSec: 3600, PositionSec: 42, PiPSupported: true, PiPActive: true,
	})
	if a.player.playing {
		t.Fatal("PiP pause did not clear a.player.playing")
	}
	if !a.activePlayerReady() {
		t.Fatal("setup error: the surface should still be ready while paused")
	}

	a.applyNativeSnapshot(fake, reqID, player.BackendSnapshot{
		State: "playing", DurationSec: 3600, PositionSec: 42, PiPSupported: true, PiPActive: true,
	})
	if !a.player.playing {
		t.Fatal("PiP resume did not restore a.player.playing")
	}
}

// TestRound70EnginePauseUsesPreviousPlayingState pins the non-PiP path: a plain
// playing → paused transition (KSPlayer's floating window reports no PiP flag)
// is still engine-owned transport and must sync.
func TestRound70EnginePauseUsesPreviousPlayingState(t *testing.T) {
	a, fake, reqID := round70TestApp(t, player.BackendSnapshot{State: "playing", DurationSec: 3600, PositionSec: 12})
	a.player.playing = true

	a.applyNativeSnapshot(fake, reqID, player.BackendSnapshot{State: "paused", DurationSec: 3600, PositionSec: 12})

	if a.player.playing {
		t.Fatal("engine pause did not clear a.player.playing")
	}
}

// TestRound70SleepProtectedSnapshotLeavesPlayIntent pins that a load parked by
// system sleep is never rewritten: wake owns that transport.
func TestRound70SleepProtectedSnapshotLeavesPlayIntent(t *testing.T) {
	a, fake, reqID := round70TestApp(t, player.BackendSnapshot{State: "playing", DurationSec: 3600})
	a.player.playing = true

	// Model an in-flight wake reconnect for this exact load, which is what
	// playerSleepProtected reports just after resume.
	release := round70InstallSleepProtection(t, a)

	a.applyNativeSnapshot(fake, reqID, player.BackendSnapshot{State: "paused", DurationSec: 3600})
	if !a.player.playing {
		t.Fatal("a sleep-protected load was paused by a snapshot")
	}

	a.applyNativeSnapshot(fake, reqID, player.BackendSnapshot{State: "playing", DurationSec: 3600})
	if !a.player.playing {
		t.Fatal("a sleep-protected load changed state on a playing snapshot")
	}
	release()
}

// TestRound70PausedOpenLeavesPlayIntent pins the AutoPlay:false open: the
// engine walks loading → paused with no user intent involved, so the play
// intent must stay exactly as the caller set it.
func TestRound70PausedOpenLeavesPlayIntent(t *testing.T) {
	a, fake, reqID := round70TestApp(t, round70Snapshot("loading"))
	a.player.playing = false

	a.applyNativeSnapshot(fake, reqID, round70Snapshot("paused"))
	if a.player.playing {
		t.Fatal("a paused open set the play intent")
	}

	// The mirror case: a load that opened with playing intent stays playing
	// through a paused snapshot that is not a transport change (no PiP, prev
	// state was loading).
	a2, fake2, reqID2 := round70TestApp(t, round70Snapshot("loading"))
	a2.player.playing = true
	a2.applyNativeSnapshot(fake2, reqID2, round70Snapshot("paused"))
	if !a2.player.playing {
		t.Fatal("a paused open overrode the caller's play intent")
	}
}

func TestRound70BufferingAndFailureLeavePlayIntent(t *testing.T) {
	for _, state := range []string{"buffering", "failed"} {
		t.Run(state, func(t *testing.T) {
			a, fake, _ := round70TestApp(t, round70Snapshot("playing"))
			a.player.playing = true
			snap := round70Snapshot(state)
			snap.PiPActive = true
			a.syncNativePlaybackIntent(fake, round70Snapshot("playing"), snap)
			if !a.player.playing {
				t.Fatalf("%s snapshot cleared play intent", state)
			}
			a.player.playing = false
			a.syncNativePlaybackIntent(fake, round70Snapshot("paused"), snap)
			if a.player.playing {
				t.Fatalf("%s snapshot set play intent", state)
			}
		})
	}
}

// TestRound70PiPPauseDuringPausedOpenSyncsPlayIntent covers the one paused-open
// case that IS a transport change: PiP is active, so the pause really came from
// the engine's controls while a.player.playing was still true.
func TestRound70PiPPauseDuringPausedOpenSyncsPlayIntent(t *testing.T) {
	a, fake, reqID := round70TestApp(t, round70Snapshot("loading"))
	a.player.playing = true
	a.settings.recordPlaybackProgress = false

	a.applyNativeSnapshot(fake, reqID, player.BackendSnapshot{
		State: "paused", DurationSec: 3600, PiPSupported: true, PiPActive: true,
	})

	if a.player.playing {
		t.Fatal("a PiP pause during a paused open did not sync the play intent")
	}
}

// TestRound70PauseSavesPlaybackProgress pins the 10 s-checkpoint side effect:
// a PiP pause persists the current position immediately, the way the dock's
// pause button does.
func TestRound70PauseSavesPlaybackProgress(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a, fake, reqID := round70TestApp(t, player.BackendSnapshot{
		State: "playing", DurationSec: 3600, PositionSec: 500, PiPSupported: true, PiPActive: true,
	})
	a.store = st
	a.settings.recordPlaybackProgress = true
	a.player.isLocalFile = true
	a.player.localPath = "/tmp/round70-progress.mkv"
	a.player.playing = true

	a.applyNativeSnapshot(fake, reqID, player.BackendSnapshot{
		State: "paused", DurationSec: 3600, PositionSec: 500, PiPSupported: true, PiPActive: true,
	})
	if a.player.playing {
		t.Fatal("PiP pause did not clear a.player.playing")
	}

	prog, ok, err := st.GetPlaybackProgress("local:" + a.player.localPath)
	if err != nil {
		t.Fatalf("GetPlaybackProgress() err = %v", err)
	}
	if !ok {
		t.Fatal("PiP pause did not persist playback progress")
	}
	if got := prog.PositionSec; got < 499 || got > 501 {
		t.Fatalf("saved position = %v s, want ≈500 s", got)
	}
}

// ---------------------------------------------------------------------------
// BUG-151: embedded subtitle selection must survive readiness and handover.
// ---------------------------------------------------------------------------

// round70SubtitleSnapshot builds a ready snapshot that reports n subtitle
// tracks with ids 0x1000+i, the way KSPlayer/AVPlayer report real stream ids.
func round70SubtitleSnapshot(state, engine string, ids ...int) player.BackendSnapshot {
	snap := player.BackendSnapshot{State: state, DurationSec: 3600, ActiveEngine: engine}
	for i, id := range ids {
		snap.SubtitleTracks = append(snap.SubtitleTracks, player.BackendTrack{
			ID: id, Name: "轨道", Language: "zh", Codec: "subrip",
		})
		_ = i
	}
	return snap
}

// TestRound70SubtitleReappliedWhenTracksArrive pins the reported race: ffprobe
// finished first and selected the track while the engine could not honour it,
// and the track list itself only shows up on a later snapshot.
func TestRound70SubtitleReappliedWhenTracksArrive(t *testing.T) {
	a, fake, reqID := round70TestApp(t, round70Snapshot("ready"))
	a.player.subtitleMode = 1
	a.player.subTrackIdx = 0

	a.applyNativeSnapshot(fake, reqID, round70SubtitleSnapshot("ready", player.EngineKSPlayer, 0x1000, 0x1001))

	if got := round70FakeSubtitle(fake); got != 0x1000 {
		t.Fatalf("SelectSubtitleTrack = %d, want the engine's own track id 0x1000", got)
	}
}

// TestRound70SubtitleReappliedOnReadinessTransition pins the other half of the
// race: the track list is already known, but the engine only becomes ready on a
// later snapshot (the call issued during "loading" was dropped by Swift).
func TestRound70SubtitleReappliedOnReadinessTransition(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{from: "loading", to: "ready"},
		{from: "loading", to: "paused"},
		{from: "buffering", to: "playing"},
	} {
		t.Run(tc.from+"_"+tc.to, func(t *testing.T) {
			prev := round70SubtitleSnapshot(tc.from, player.EngineKSPlayer, 0x2000)
			a, fake, reqID := round70TestApp(t, prev)
			a.player.subtitleMode = 1

			a.applyNativeSnapshot(fake, reqID, round70SubtitleSnapshot(tc.to, player.EngineKSPlayer, 0x2000))

			if got := round70FakeSubtitle(fake); got != 0x2000 {
				t.Fatalf("SelectSubtitleTrack = %d, want 0x2000 after readiness", got)
			}
		})
	}
}

func TestRound70AttachSelectsTrackFromReadySnapshot(t *testing.T) {
	a := &app{}
	t.Cleanup(a.clearPlayerExtra)
	fake := newFakeNativePlayerSurface("round70-ready-attach")
	fake.snapshot = round70SubtitleSnapshot("paused", player.EngineKSPlayer, 0x2000)
	a.player.subtitleMode = 1
	a.player.loadReqID = 11

	a.attachNativePlayer(fake, a.player.loadReqID, "", "", nil, "", true, false)
	t.Cleanup(a.detachNativePlayback)

	if got := round70FakeSubtitle(fake); got != 0x2000 {
		t.Fatalf("SelectSubtitleTrack = %d, want 0x2000 on ready attach", got)
	}
}

// TestRound70SubtitleReappliedAfterEngineHandover pins the KSPlayer → AVPlayer
// handover: the new backend starts on its default track, so the user's choice
// must be pushed again.
func TestRound70SubtitleReappliedAfterEngineHandover(t *testing.T) {
	a, fake, reqID := round70TestApp(t, round70SubtitleSnapshot("playing", player.EngineKSPlayer, 0x3000))
	a.player.subtitleMode = 1
	fake.subtitleTrack = subtitleTrackOffID

	a.applyNativeSnapshot(fake, reqID, round70SubtitleSnapshot("playing", player.EngineAVPlayer, 0x3000))

	if got := round70FakeSubtitle(fake); got != 0x3000 {
		t.Fatalf("SelectSubtitleTrack after handover = %d, want 0x3000", got)
	}
}

// TestRound70SubtitleNotReappliedWhenTranslationOwnsCaptions pins that AI
// caption / bilingual modes are left alone: the Go overlay draws those, and
// selecting an engine track would double every line.
func TestRound70SubtitleNotReappliedWhenTranslationOwnsCaptions(t *testing.T) {
	cases := []struct {
		name         string
		mode         int
		translation  bool
		wantSelected int
	}{
		{name: "off", mode: 0, wantSelected: 0},
		{name: "realtime ASR", mode: 2, wantSelected: 0},
		{name: "bilingual ASR", mode: 3, wantSelected: 0},
		{name: "embedded with Go translation", mode: 1, translation: true, wantSelected: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, fake, reqID := round70TestApp(t, round70Snapshot("ready"))
			a.player.subtitleMode = tc.mode
			a.settings.enableSubTranslation = tc.translation

			a.applyNativeSnapshot(fake, reqID, round70SubtitleSnapshot("ready", player.EngineKSPlayer, 0x4000))

			if got := round70FakeSubtitle(fake); got != tc.wantSelected {
				t.Fatalf("SelectSubtitleTrack = %d, want no selection (%d)", got, tc.wantSelected)
			}
		})
	}
}

// TestRound70SubtitleSkippedWhileNotReady pins that the re-apply never calls
// into a surface that cannot honour the call yet: Swift would just drop it and
// the next ready snapshot has to do the work.
func TestRound70SubtitleSkippedWhileNotReady(t *testing.T) {
	a, fake, reqID := round70TestApp(t, round70Snapshot("loading"))
	a.player.subtitleMode = 1

	a.applyNativeSnapshot(fake, reqID, round70SubtitleSnapshot("loading", player.EngineKSPlayer, 0x5000))
	if got := round70FakeSubtitle(fake); got != 0 {
		t.Fatalf("SelectSubtitleTrack(%d) issued while loading, want none", got)
	}

	// Also confirm the "ready" state applies it, so the skip above is not a
	// one-way loss.
	a.applyNativeSnapshot(fake, reqID, round70SubtitleSnapshot("ready", player.EngineKSPlayer, 0x5000))
	if got := round70FakeSubtitle(fake); got != 0x5000 {
		t.Fatalf("SelectSubtitleTrack after ready = %d, want 0x5000", got)
	}
}

// TestRound70SubtitleIndexClampedToSnapshot pins the bounds handling: a menu
// index left over from a longer track list maps to track 0 instead of panicking
// or handing Swift an id it cannot match.
func TestRound70SubtitleIndexClampedToSnapshot(t *testing.T) {
	a, fake, reqID := round70TestApp(t, round70Snapshot("ready"))
	a.player.subtitleMode = 1
	a.player.subTrackIdx = 5

	a.applyNativeSnapshot(fake, reqID, round70SubtitleSnapshot("ready", player.EngineKSPlayer, 0x6000, 0x6001))

	if got := round70FakeSubtitle(fake); got != 0x6000 {
		t.Fatalf("SelectSubtitleTrack = %d, want the clamped first track 0x6000", got)
	}
}

// TestRound70SubtitlePrefersMatchingMenuIndex pins the non-zero index path: the
// user picked the second embedded track, so the second backend id is applied.
func TestRound70SubtitlePrefersMatchingMenuIndex(t *testing.T) {
	a, fake, reqID := round70TestApp(t, round70Snapshot("ready"))
	a.player.subtitleMode = 1
	a.player.subTrackIdx = 1

	a.applyNativeSnapshot(fake, reqID, round70SubtitleSnapshot("ready", player.EngineKSPlayer, 0x7000, 0x7001))

	if got := round70FakeSubtitle(fake); got != 0x7001 {
		t.Fatalf("SelectSubtitleTrack = %d, want the selected second track 0x7001", got)
	}
}

// TestRound70SubtitleIgnoresFFprobeStreamIndex pins the "FFmpeg stream index
// instead of the native track id" half of the bug: metrics carry the probe's
// stream index, which is not a backend track id, so the snapshot's own id wins.
func TestRound70SubtitleIgnoresFFprobeStreamIndex(t *testing.T) {
	a, fake, reqID := round70TestApp(t, round70Snapshot("ready"))
	a.player.subtitleMode = 1
	a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{Index: 3, Language: "zh"}}}

	a.extractEmbeddedSubtitlesAsync("", "", nil, "", 0, reqID, a.player.subGen)
	if got := round70FakeSubtitle(fake); got != 0 {
		t.Fatalf("probe selected track %d before native track IDs arrived", got)
	}

	a.applyNativeSnapshot(fake, reqID, round70SubtitleSnapshot("ready", player.EngineKSPlayer, 0x8000))

	if got := round70FakeSubtitle(fake); got != 0x8000 {
		t.Fatalf("SelectSubtitleTrack = %d, want the backend id 0x8000 rather than the ffprobe stream index", got)
	}
	// The merge that runs before the re-apply replaces the probe list with the
	// snapshot's own, so the menu index can only ever address a backend track.
	if a.player.metrics == nil || len(a.player.metrics.SubtitleTracks) != 1 ||
		a.player.metrics.SubtitleTracks[0].Index != 0x8000 {
		t.Fatalf("metrics subtitle tracks = %+v, want the engine's own 0x8000", a.player.metrics)
	}
}

// TestRound70SubtitleSkippedForSidecarCues pins that a loaded sidecar file
// keeps the engine's own captions hidden: the Go overlay draws the sidecar, and
// re-selecting an embedded track would double the lines.
func TestRound70SubtitleSkippedForSidecarCues(t *testing.T) {
	a, fake, reqID := round70TestApp(t, round70Snapshot("ready"))
	a.player.subtitleMode = 1
	a.player.subCues = []subtitle.Cue{{Start: 0, End: time.Second, Text: "sidecar"}}

	a.applyNativeSnapshot(fake, reqID, round70SubtitleSnapshot("ready", player.EngineKSPlayer, 0xA000))

	if got := round70FakeSubtitle(fake); got != 0 {
		t.Fatalf("SelectSubtitleTrack = %d, want none while a sidecar file renders", got)
	}
}

// round70ResetFakeSeek clears the recorded seek position without touching the
// mutex the surface owns, so a test can assert a call did NOT happen.
func round70ResetFakeSeek(f *fakeNativePlayerSurface) {
	f.mu.Lock()
	f.seekPos = 0
	f.mu.Unlock()
}

// round70InstallSleepProtection parks the player under a wake reconnect for the
// current load, which is exactly what playerSleepProtected reports just after
// the machine resumes. It returns the cleanup that restores the state.
var round70SleepMu sync.Mutex

func round70InstallSleepProtection(t *testing.T, a *app) func() {
	t.Helper()
	round70SleepMu.Lock()
	defer round70SleepMu.Unlock()

	system := &desktopMediaPowerTestSystem{t: t}
	release := a.initDesktopMediaAndPowerWithHooks(system.hooks(), func(fn func()) { fn() })
	state := a.desktopMediaPower()
	if state == nil {
		release()
		t.Fatal("desktop media state was not installed")
	}
	state.resume = &desktopPlaybackResume{loadReqID: a.player.loadReqID}
	if !a.playerSleepProtected() {
		release()
		t.Fatal("setup error: the load is not sleep-protected")
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if s := a.desktopMediaPower(); s != nil {
				s.resume = nil
			}
			release()
		})
	}
}
