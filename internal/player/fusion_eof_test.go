package player

import (
	"testing"
	"time"
)

type fusionEOFPlayable struct {
	ready, playing, ended bool
	pos                   time.Duration
	rate                  float64
	playCalls             int
	pauseCalls            int
	seekCalls             int
}

func (p *fusionEOFPlayable) Ready() bool             { return p.ready }
func (p *fusionEOFPlayable) Playing() bool           { return p.playing && !p.ended }
func (p *fusionEOFPlayable) Ended() bool             { return p.ended }
func (p *fusionEOFPlayable) Position() time.Duration { return p.pos }
func (p *fusionEOFPlayable) Play() {
	p.playCalls++
	if p.ended {
		p.ended = false
		p.pos = 0
	}
	p.playing = true
}
func (p *fusionEOFPlayable) Pause() {
	p.pauseCalls++
	p.playing = false
}
func (p *fusionEOFPlayable) Seek(d time.Duration) {
	p.seekCalls++
	p.pos = d
	p.ended = false
}
func (p *fusionEOFPlayable) SetRate(r float64) { p.rate = r }

func newScheduledFusionEOFTest() (video, audio *fusionEOFPlayable, engine *FusionSyncEngine, clock *fusionStatusClock) {
	video = &fusionEOFPlayable{ready: true, pos: 10 * time.Second, rate: 1.0}
	audio = &fusionEOFPlayable{ready: true, pos: 10 * time.Second, rate: 1.0}
	engine = NewFusionSyncEngine(video, audio)
	clock = &fusionStatusClock{now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	engine.nowFn = clock.Now
	if _, corrected := engine.Step(); !corrected {
		panic("initial schedule did not run")
	}
	clock.Advance(3 * time.Second)
	return video, audio, engine, clock
}

func TestFusionSyncEnginePausesCompanionAudioAtVideoEOFAndNeverResumesHeldAudio(t *testing.T) {
	t.Run("running companion audio pauses at video EOF and restores rate", func(t *testing.T) {
		video, audio, engine, _ := newScheduledFusionEOFTest()
		// Start an active micro-rate nudge on audio before video reaches EOF.
		audio.pos = video.pos + 300*time.Millisecond
		if _, corrected := engine.Step(); !corrected || audio.rate == 1.0 {
			t.Fatalf("expected active audio rate correction, rate=%v", audio.rate)
		}

		// Video reaches terminal EOF while longer companion audio is still playing.
		video.ended = true
		video.playing = false
		playCallsBefore := audio.playCalls

		drift, corrected := engine.Step()
		if drift != 0 || corrected {
			t.Fatalf("Step at video EOF = (%v, %v), want (0, false)", drift, corrected)
		}
		if audio.Playing() || audio.playing {
			t.Fatal("companion audio kept playing after video EOF")
		}
		if audio.playCalls != playCallsBefore {
			t.Fatalf("Step called audio.Play() during video EOF: before=%d after=%d", playCallsBefore, audio.playCalls)
		}
		if audio.rate != 1.0 || video.rate != 1.0 {
			t.Fatalf("rates were not restored to base at video EOF: video=%v audio=%v", video.rate, audio.rate)
		}

		// Repeated Step ticks while parked at video EOF must keep audio paused
		// and avoid redundant Play/Pause thrashing.
		pauseCallsAfterEOF := audio.pauseCalls
		if drift, corrected := engine.Step(); drift != 0 || corrected || audio.Playing() {
			t.Fatalf("second Step at EOF = (%v, %v, audioPlaying=%v), want (0, false, false)", drift, corrected, audio.Playing())
		}
		if audio.playCalls != playCallsBefore || audio.pauseCalls != pauseCallsAfterEOF {
			t.Fatalf("unexpected control calls while parked at EOF: play=%d (want %d), pause=%d (want %d)",
				audio.playCalls, playCallsBefore, audio.pauseCalls, pauseCallsAfterEOF)
		}
	})

	t.Run("held companion audio is cleared without resuming at video EOF", func(t *testing.T) {
		video, audio, engine, clock := newScheduledFusionEOFTest()
		engine.mu.Lock()
		engine.heldRole = RoleAudio
		engine.holdEndsAt = clock.Now().Add(fusionHoldDuration)
		engine.mu.Unlock()
		audio.Pause()
		playCallsBefore := audio.playCalls

		video.ended = true
		video.playing = false

		if drift, corrected := engine.Step(); drift != 0 || corrected {
			t.Fatalf("Step at video EOF with held audio = (%v, %v), want (0, false)", drift, corrected)
		}
		if engine.Holding() {
			t.Fatal("hold flag was not cleared at video EOF")
		}
		if audio.Playing() || audio.playCalls != playCallsBefore {
			t.Fatalf("held companion audio was resumed at video EOF: playing=%v playCalls=%d (want %d)",
				audio.Playing(), audio.playCalls, playCallsBefore)
		}
	})

	t.Run("SetBaseRate at video EOF never resumes held companion audio", func(t *testing.T) {
		video, audio, engine, clock := newScheduledFusionEOFTest()
		engine.mu.Lock()
		engine.heldRole = RoleAudio
		engine.holdEndsAt = clock.Now().Add(fusionHoldDuration)
		engine.mu.Unlock()
		audio.Pause()
		playCallsBefore := audio.playCalls

		video.ended = true
		video.playing = false

		engine.SetBaseRate(1.5)
		if engine.Holding() {
			t.Fatal("SetBaseRate did not clear hold at video EOF")
		}
		if audio.Playing() || audio.playCalls != playCallsBefore {
			t.Fatalf("SetBaseRate resumed held companion audio at video EOF: playing=%v playCalls=%d (want %d)",
				audio.Playing(), audio.playCalls, playCallsBefore)
		}
	})

	t.Run("companion already ended before video EOF is not paused again and resumes video hold", func(t *testing.T) {
		video, audio, engine, clock := newScheduledFusionEOFTest()
		engine.mu.Lock()
		engine.heldRole = RoleVideo
		engine.holdEndsAt = clock.Now().Add(fusionHoldDuration)
		engine.mu.Unlock()
		video.Pause()

		audio.ended = true
		audio.playing = false
		audioPauseBefore := audio.pauseCalls

		// Audio ended before video: held video resumes so it can finish playing.
		if _, corrected := engine.Step(); corrected {
			t.Fatal("Step reported correction after audio ended")
		}
		if !video.Playing() {
			t.Fatal("held video did not resume after shorter companion audio ended")
		}

		// Later video reaches EOF too: ended companion audio is left alone.
		video.ended = true
		video.playing = false
		if _, corrected := engine.Step(); corrected {
			t.Fatal("Step reported correction when both tracks ended")
		}
		if audio.pauseCalls != audioPauseBefore || audio.Playing() {
			t.Fatalf("ended companion audio got unexpected pause/play: pauseCalls=%d (want %d) playing=%v",
				audio.pauseCalls, audioPauseBefore, audio.Playing())
		}
	})

	t.Run("replay after video EOF restores normal drift synchronization", func(t *testing.T) {
		video, audio, engine, _ := newScheduledFusionEOFTest()
		video.ended = true
		video.playing = false
		engine.Step()
		if audio.Playing() {
			t.Fatal("audio did not pause at video EOF")
		}

		// Simulate Replay restarting both tracks from 0.
		video.Seek(0)
		audio.Seek(engine.TargetAudioPosition(0))
		video.Play()
		audio.Play()

		if drift, corrected := engine.Step(); drift != 0 || corrected {
			t.Fatalf("aligned replay Step = (%v, %v), want (0, false)", drift, corrected)
		}
		// Inject drift after replay and confirm sync engine is active again.
		audio.pos = 300 * time.Millisecond
		if drift, corrected := engine.Step(); !corrected || drift != 300 || audio.rate >= 1.0 {
			t.Fatalf("post-replay drift correction failed: drift=%v corrected=%v rate=%v", drift, corrected, audio.rate)
		}
	})

	t.Run("video already ended before initial schedule never starts companion audio", func(t *testing.T) {
		video := &fusionEOFPlayable{ready: true, ended: true, pos: 10 * time.Second, rate: 1.0}
		audio := &fusionEOFPlayable{ready: true, playing: true, pos: 10 * time.Second, rate: 1.0}
		engine := NewFusionSyncEngine(video, audio)
		if drift, corrected := engine.Step(); drift != 0 || corrected {
			t.Fatalf("Step before schedule at video EOF = (%v, %v), want (0, false)", drift, corrected)
		}
		if video.playCalls != 0 || audio.playCalls != 0 || audio.Playing() {
			t.Fatalf("unexpected play state: video.playCalls=%d audio.playCalls=%d audio.Playing=%v",
				video.playCalls, audio.playCalls, audio.Playing())
		}
	})

	t.Run("HandleVideoEOF pauses audio and clears hold even before video.Ended refreshes", func(t *testing.T) {
		video, audio, engine, clock := newScheduledFusionEOFTest()
		// Active rate correction + audio drift hold while cached video.Ended() is still false.
		audio.pos = video.pos + 300*time.Millisecond
		if _, corrected := engine.Step(); !corrected || audio.rate == 1.0 {
			t.Fatalf("expected active rate correction, rate=%v", audio.rate)
		}
		engine.mu.Lock()
		engine.heldRole = RoleAudio
		engine.holdEndsAt = clock.Now().Add(fusionHoldDuration)
		engine.mu.Unlock()
		playCallsBefore := audio.playCalls

		// Hidden-window EOF: video.Ended() has not flipped yet.
		video.ended = false
		engine.HandleVideoEOF()

		if engine.Holding() {
			t.Fatal("HandleVideoEOF did not clear drift hold")
		}
		if audio.Playing() || audio.playing {
			t.Fatal("HandleVideoEOF left companion audio playing")
		}
		if audio.playCalls != playCallsBefore {
			t.Fatalf("HandleVideoEOF called audio.Play(): before=%d after=%d", playCallsBefore, audio.playCalls)
		}
		if audio.rate != 1.0 || video.rate != 1.0 {
			t.Fatalf("HandleVideoEOF did not restore base rates: video=%v audio=%v", video.rate, audio.rate)
		}
	})
}
