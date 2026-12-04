package main

import (
	"image"
	"image/color"
	"io"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
)

// finiteFusionTestDecoder is a deterministic seekable decoder with a fixed
// duration. Seeking to or past dur puts ui.VideoPlayer into Ended() == true;
// seeking strictly before dur leaves Ended() == false at the exact position.
type finiteFusionTestDecoder struct {
	dur  time.Duration
	pos  time.Duration
	sent bool
}

func (d *finiteFusionTestDecoder) Duration() time.Duration { return d.dur }

func (d *finiteFusionTestDecoder) Rewind() error {
	d.pos = 0
	d.sent = false
	return nil
}

func (d *finiteFusionTestDecoder) Seek(pos time.Duration) (time.Duration, error) {
	if pos < 0 {
		pos = 0
	}
	d.sent = false
	if pos >= d.dur {
		if d.dur > time.Second {
			d.pos = d.dur - time.Second
		} else {
			d.pos = 0
		}
		return d.pos, nil
	}
	d.pos = pos
	return d.pos, nil
}

func (d *finiteFusionTestDecoder) Next() (ui.VideoFrame, error) {
	if d.sent {
		return ui.VideoFrame{}, io.EOF
	}
	d.sent = true
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 255, G: 120, B: 80, A: 255})
	rem := d.dur - d.pos
	if rem <= 0 {
		rem = time.Second
	}
	return ui.VideoFrame{Image: img, Duration: rem}, nil
}

func newFusionEOFTestApp(t *testing.T, videoDur, audioDur time.Duration, loopMode string) (*app, *ui.VideoPlayer, *ui.VideoPlayer) {
	t.Helper()
	a := newTierTwoZapTestApp()
	a.settings.loopMode = loopMode
	a.player.channel = model.Channel{
		model.KeyName:        "Fusion Film",
		model.KeyURL:         "https://example.test/video.m3u8",
		model.KeyFusionAudio: "https://example.test/audio.m3u8",
		model.KeyIsFusion:    "1",
		model.KeyMediaMode:   "vod",
	}
	a.player.playlist = []model.Channel{a.player.channel}
	a.player.loadReqID = 7
	a.player.videoReqID = 7
	a.player.playing = true
	a.player.knownDuration = videoDur

	vp, err := ui.NewVideoPlayer(&finiteFusionTestDecoder{dur: videoDur})
	if err != nil {
		t.Fatalf("NewVideoPlayer video: %v", err)
	}
	t.Cleanup(vp.Close)
	ap, err := ui.NewVideoPlayer(&finiteFusionTestDecoder{dur: audioDur})
	if err != nil {
		t.Fatalf("NewVideoPlayer audio: %v", err)
	}
	t.Cleanup(ap.Close)

	a.player.video = vp
	a.player.fusionAudioVideo = ap
	a.player.fusionAudioMounted = true
	fe := player.NewFusionSyncEngine(
		videoPlayerFusionAdapter{VideoPlayer: vp},
		videoPlayerFusionAdapter{VideoPlayer: ap, audioOnly: true, mounted: &a.player.fusionAudioMounted},
	)
	fe.SetTransportPlaying(true)
	a.player.fusionEngine = fe

	// Start both tracks in sync at t=0.
	vp.Play()
	ap.Play()
	fe.Step()
	return a, vp, ap
}

func TestPlayerFusionEOFPausesCompanionAudioAndReplayRestartsBoth(t *testing.T) {
	const (
		videoDur = 10 * time.Second
		audioDur = 25 * time.Second
	)
	a, vp, ap := newFusionEOFTestApp(t, videoDur, audioDur, "off")
	a.player.audioOffsetM = -200 // negative offset => TargetAudioPosition(0) = 200ms
	a.player.fusionEngine.SetOffsetMs(-200)
	ex := a.playerExtra()

	// Drive video to terminal EOF while companion audio is still running mid-track.
	vp.Seek(videoDur)
	ap.Seek(12 * time.Second)
	if !vp.Ended() {
		t.Fatal("video did not reach Ended state")
	}
	if !ap.Playing() || ap.Ended() {
		t.Fatalf("expected companion audio still playing before EOF handling: playing=%v ended=%v", ap.Playing(), ap.Ended())
	}

	now := time.Unix(1000, 0)
	tester := ui.NewTester(func(c *ui.Context) {
		a.stepPlayerSessionControls(c, ex, now, false)
		if a.player.fusionEngine != nil && a.player.playing {
			a.player.fusionEngine.Step()
		}
	}, 120, 120)
	tester.Frame()

	// UI offers Replay, and companion audio must be paused (never left running).
	tr := func(s string) string { return s }
	if state := a.playerTransportState(tr); state.action != playerTransportReplay {
		t.Fatalf("transport action at video EOF = %v, want Replay", state.action)
	}
	if ap.Playing() {
		t.Fatal("companion audio kept playing after video EOF with loop off")
	}

	// Extra frames at EOF must keep companion audio paused.
	now = now.Add(time.Second)
	tester.Frame()
	if ap.Playing() {
		t.Fatal("companion audio resumed during repeated frames at video EOF")
	}

	// Clicking Replay restarts both tracks together at their expected positions.
	a.performPlayerTransportAction(playerTransportReplay)
	if vp.Ended() || !vp.Playing() || vp.Position() != 0 {
		t.Fatalf("video after Replay: ended=%v playing=%v pos=%v", vp.Ended(), vp.Playing(), vp.Position())
	}
	wantAudioPos := a.fusionAudioPosition(0)
	if ap.Ended() || !ap.Playing() || ap.Position() != wantAudioPos {
		t.Fatalf("companion audio after Replay: ended=%v playing=%v pos=%v (want %v)",
			ap.Ended(), ap.Playing(), ap.Position(), wantAudioPos)
	}

	// Subsequent sync steps keep both tracks playing cleanly.
	now = now.Add(time.Second)
	tester.Frame()
	if !vp.Playing() || !ap.Playing() {
		t.Fatalf("tracks did not stay playing after Replay: video=%v audio=%v", vp.Playing(), ap.Playing())
	}
}

func TestPlayerFusionSeekBackFromEOFResumesCompanionAudioWhenPlaying(t *testing.T) {
	const (
		videoDur = 10 * time.Second
		audioDur = 25 * time.Second
	)
	a, vp, ap := newFusionEOFTestApp(t, videoDur, audioDur, "off")
	ex := a.playerExtra()

	vp.Seek(videoDur)
	ap.Seek(11 * time.Second)
	tester := ui.NewTester(func(c *ui.Context) {
		a.stepPlayerSessionControls(c, ex, time.Unix(2000, 0), false)
	}, 120, 120)
	tester.Frame()
	if ap.Playing() {
		t.Fatal("companion audio was not paused at video EOF")
	}

	// Seeking back from EOF while transport intent is playing resumes both tracks.
	target := 4 * time.Second
	a.seekPlayerTo(target, videoDur)
	if vp.Ended() || !vp.Playing() || vp.Position() != target {
		t.Fatalf("video after seek-from-EOF: ended=%v playing=%v pos=%v", vp.Ended(), vp.Playing(), vp.Position())
	}
	if !ap.Playing() || ap.Position() != target {
		t.Fatalf("companion audio stuck paused or unsynced after seek-from-EOF: playing=%v pos=%v (want %v)",
			ap.Playing(), ap.Position(), target)
	}
}

func TestPlayerFusionPausedBeforeEOFStaysPausedOnSeekBack(t *testing.T) {
	const (
		videoDur = 10 * time.Second
		audioDur = 25 * time.Second
	)
	a, vp, ap := newFusionEOFTestApp(t, videoDur, audioDur, "off")

	// Pause before reaching EOF, then scrub to the end and back.
	a.setPlayerPlaying(false)
	vp.Seek(videoDur)
	if ap.Playing() || vp.Playing() {
		t.Fatal("paused players resumed at EOF")
	}

	a.seekPlayerTo(3*time.Second, videoDur)
	if vp.Playing() || ap.Playing() {
		t.Fatalf("seeking back while paused unexpectedly started playback: video=%v audio=%v", vp.Playing(), ap.Playing())
	}
}

func TestPlayerFusionSingleLoopWrapsBothTracks(t *testing.T) {
	const (
		videoDur = 10 * time.Second
		audioDur = 25 * time.Second
	)
	a, vp, ap := newFusionEOFTestApp(t, videoDur, audioDur, "single")
	ex := a.playerExtra()

	vp.Seek(videoDur)
	ap.Seek(12 * time.Second)

	tester := ui.NewTester(func(c *ui.Context) {
		a.stepPlayerSessionControls(c, ex, time.Unix(3000, 0), false)
		if a.player.fusionEngine != nil && a.player.playing {
			a.player.fusionEngine.Step()
		}
	}, 120, 120)
	tester.Frame()

	if vp.Ended() || !vp.Playing() || vp.Position() != 0 {
		t.Fatalf("video did not loop from 0: ended=%v playing=%v pos=%v", vp.Ended(), vp.Playing(), vp.Position())
	}
	if ap.Ended() || !ap.Playing() || ap.Position() != 0 {
		t.Fatalf("companion audio did not wrap with single loop: ended=%v playing=%v pos=%v", ap.Ended(), ap.Playing(), ap.Position())
	}
}

func TestPlayerFusionHiddenEOFPausesCompanionAudio(t *testing.T) {
	const (
		videoDur = 10 * time.Second
		audioDur = 25 * time.Second
	)
	a, vp, ap := newFusionEOFTestApp(t, videoDur, audioDur, "off")
	vp.Seek(videoDur)
	ap.Seek(11 * time.Second)

	a.pollHiddenPlayerRelayTerminal()
	if ap.Playing() {
		t.Fatal("hidden terminal poll left companion audio playing after video EOF")
	}
}

func TestPlayerFusionShorterCompanionEndedDoesNotRewindOnResume(t *testing.T) {
	const (
		videoDur = 20 * time.Second
		audioDur = 5 * time.Second
	)
	a, vp, ap := newFusionEOFTestApp(t, videoDur, audioDur, "off")
	vp.Seek(8 * time.Second)
	ap.Seek(audioDur) // companion audio ended earlier at 5s
	if !ap.Ended() {
		t.Fatal("companion audio did not reach Ended")
	}

	// Pause and resume video mid-way: shorter ended audio must stay ended instead of rewinding to 0.
	a.setPlayerPlaying(false)
	a.setPlayerPlaying(true)
	if !vp.Playing() {
		t.Fatal("video did not resume")
	}
	if !ap.Ended() || ap.Playing() {
		t.Fatalf("already-ended companion audio rewound mid-playback: ended=%v playing=%v pos=%v",
			ap.Ended(), ap.Playing(), ap.Position())
	}

	// Now video reaches EOF and user replays from start: both tracks restart cleanly.
	vp.Seek(videoDur)
	a.performPlayerTransportAction(playerTransportReplay)
	if !vp.Playing() || vp.Position() != 0 || !ap.Playing() || ap.Position() != 0 {
		t.Fatalf("Replay did not restart shorter companion audio: video=(%v,%v) audio=(%v,%v)",
			vp.Playing(), vp.Position(), ap.Playing(), ap.Position())
	}
}

// staleEndedFusionTestDecoder reproduces MyGo's hidden-window VideoPlayer state:
// seeking to dur reports Position() == Duration() while keeping Ended() == false,
// matching an AVPlayer that finished off-frame before advance() refreshed state.
type staleEndedFusionTestDecoder struct {
	dur  time.Duration
	pos  time.Duration
	sent bool
}

func (d *staleEndedFusionTestDecoder) Duration() time.Duration { return d.dur }

func (d *staleEndedFusionTestDecoder) Rewind() error {
	d.pos = 0
	d.sent = false
	return nil
}

func (d *staleEndedFusionTestDecoder) Seek(pos time.Duration) (time.Duration, error) {
	if pos < 0 {
		pos = 0
	}
	if pos > d.dur {
		pos = d.dur
	}
	d.pos = pos
	d.sent = false
	return d.pos, nil
}

func (d *staleEndedFusionTestDecoder) Next() (ui.VideoFrame, error) {
	if d.sent {
		return ui.VideoFrame{}, io.EOF
	}
	d.sent = true
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 80, G: 180, B: 255, A: 255})
	return ui.VideoFrame{Image: img, Duration: time.Second}, nil
}

func spyResumeVideoPlayer(t *testing.T) map[*ui.VideoPlayer]int {
	t.Helper()
	orig := resumeVideoPlayer
	calls := make(map[*ui.VideoPlayer]int)
	resumeVideoPlayer = func(vp *ui.VideoPlayer) {
		calls[vp]++
		orig(vp)
	}
	t.Cleanup(func() { resumeVideoPlayer = orig })
	return calls
}

func TestPlayerFusionHiddenEOFSystemMediaSeekRestartsVideoAndAudio(t *testing.T) {
	const (
		videoDur = 10 * time.Second
		audioDur = 25 * time.Second
	)
	a := newTierTwoZapTestApp()
	a.settings.loopMode = "off"
	a.player.channel = model.Channel{
		model.KeyName:        "Fusion Hidden Film",
		model.KeyURL:         "https://example.test/video.m3u8",
		model.KeyFusionAudio: "https://example.test/audio.m3u8",
		model.KeyIsFusion:    "1",
		model.KeyMediaMode:   "vod",
	}
	a.player.playlist = []model.Channel{a.player.channel}
	a.player.loadReqID = 9
	a.player.videoReqID = 9
	a.player.playing = true
	a.player.knownDuration = videoDur

	// Wire desktopMediaPower with a hidden player window so the real hidden-poll
	// timer lifecycle (arm -> EOF disarm -> MediaSeek re-arm -> second EOF) is tested.
	system := &systemOnlyTestPower{desktopMediaPowerTestSystem: desktopMediaPowerTestSystem{t: t}}
	hooks := system.hooks()
	hooks.power = system
	hooks.playerHidden = func() bool { return true }
	t.Cleanup(a.initDesktopMediaAndPowerWithHooks(hooks, func(start func()) { start() }))

	vp, err := ui.NewVideoPlayer(&staleEndedFusionTestDecoder{dur: videoDur})
	if err != nil {
		t.Fatalf("NewVideoPlayer video: %v", err)
	}
	t.Cleanup(vp.Close)
	ap, err := ui.NewVideoPlayer(&finiteFusionTestDecoder{dur: audioDur})
	if err != nil {
		t.Fatalf("NewVideoPlayer audio: %v", err)
	}
	t.Cleanup(ap.Close)

	a.player.video = vp
	a.player.fusionAudioVideo = ap
	a.player.fusionAudioMounted = true
	fe := player.NewFusionSyncEngine(
		videoPlayerFusionAdapter{VideoPlayer: vp},
		videoPlayerFusionAdapter{VideoPlayer: ap, audioOnly: true, mounted: &a.player.fusionAudioMounted},
	)
	fe.SetTransportPlaying(true)
	a.player.fusionEngine = fe

	vp.Play()
	ap.Play()
	fe.Step()
	a.syncDesktopPlaybackState()

	tick1 := system.resumeTimer
	if tick1 == nil || a.desktopMediaPower().hiddenRelayPoll == nil {
		t.Fatal("hidden playback did not arm the off-frame EOF poll timer")
	}

	// Reach video EOF 1 ms before duration (matching macOS AVFoundation's EOF
	// pause threshold) while MyGo's cached vp.Ended() is still false.
	vp.Seek(videoDur - time.Millisecond)
	ap.Seek(12 * time.Second)
	if vp.Ended() {
		t.Fatal("expected cached vp.Ended() == false for hidden-window EOF simulation")
	}
	if !a.desktopPlayerEnded() {
		t.Fatal("desktopPlayerEnded() did not detect hidden-window EOF 1 ms before duration")
	}

	// Fire the scheduled hidden poll timer: must pause companion audio and disarm the poll.
	tick1()
	if ap.Playing() {
		t.Fatal("hidden poll timer did not pause companion audio at video EOF")
	}
	if !a.playerExtra().fusionAudioPausedAtVideoEOF {
		t.Fatal("fusionAudioPausedAtVideoEOF was not recorded when hidden poll paused audio")
	}
	if a.desktopMediaPower().hiddenRelayPoll != nil || system.awake != 0 {
		t.Fatalf("first hidden EOF did not disarm poll or release wake lock: poll=%v awake=%d",
			a.desktopMediaPower().hiddenRelayPoll != nil, system.awake)
	}

	// System Media Seek seeks back while cached vp.Ended() is still false:
	// must restart both tracks AND re-arm the hidden poll timer and wake lock.
	playCalls := spyResumeVideoPlayer(t)
	target := 4 * time.Second
	system.command(mygo.MediaSeek, target)

	if vp.Position() != target || playCalls[vp] != 1 {
		t.Fatalf("video after hidden-EOF MediaSeek: pos=%v playCalls=%d (want %v, 1)", vp.Position(), playCalls[vp], target)
	}
	if !ap.Playing() || ap.Position() != target || playCalls[ap] != 1 {
		t.Fatalf("companion audio stayed paused after hidden-EOF MediaSeek: playing=%v pos=%v playCalls=%d (want true, %v, 1)",
			ap.Playing(), ap.Position(), playCalls[ap], target)
	}
	if a.playerExtra().fusionAudioPausedAtVideoEOF {
		t.Fatal("fusionAudioPausedAtVideoEOF was not cleared after seeking back from EOF")
	}
	tick2 := system.resumeTimer
	if tick2 == nil || a.desktopMediaPower().hiddenRelayPoll == nil || system.awake != 1 {
		t.Fatalf("hidden-EOF MediaSeek did not re-arm hidden poll timer and wake lock: timer=%v poll=%v awake=%d",
			tick2 != nil, a.desktopMediaPower().hiddenRelayPoll != nil, system.awake)
	}

	// Video reaches hidden EOF a second time (1 ms before duration) while window
	// stays hidden: firing the re-armed timer alone must pause companion audio.
	vp.Seek(videoDur - time.Millisecond)
	ap.Seek(12 * time.Second)
	tick2()
	if ap.Playing() {
		t.Fatal("re-armed hidden poll timer did not pause companion audio on second EOF")
	}
	if a.desktopMediaPower().hiddenRelayPoll != nil || system.awake != 0 {
		t.Fatalf("second hidden EOF did not disarm poll or release wake lock: poll=%v awake=%d",
			a.desktopMediaPower().hiddenRelayPoll != nil, system.awake)
	}

	// System MediaPlay after hidden EOF replays both tracks from 0 and re-arms the poll.
	system.command(mygo.MediaPlay, 0)
	if !vp.Playing() || vp.Position() != 0 || !ap.Playing() || ap.Position() != 0 {
		t.Fatalf("MediaPlay after hidden EOF did not replay both tracks: video=(%v,%v) audio=(%v,%v)",
			vp.Playing(), vp.Position(), ap.Playing(), ap.Position())
	}
	if a.desktopMediaPower().hiddenRelayPoll == nil || system.resumeTimer == nil {
		t.Fatal("MediaPlay after hidden EOF did not re-arm hidden poll timer")
	}

	// Seeking directly to EOF (duration - 1ms) while hidden must immediately
	// pause the longer companion audio before syncDesktopDisplayAwake disarms
	// the hidden poll timer.
	system.command(mygo.MediaSeek, videoDur-time.Millisecond)
	if ap.Playing() {
		t.Fatal("direct hidden MediaSeek to EOF (duration - 1ms) left longer companion audio playing")
	}
	if !a.playerExtra().fusionAudioPausedAtVideoEOF {
		t.Fatal("direct hidden MediaSeek to EOF did not record fusionAudioPausedAtVideoEOF")
	}
	if a.desktopMediaPower().hiddenRelayPoll != nil || system.awake != 0 {
		t.Fatalf("direct hidden MediaSeek to EOF did not disarm poll or release wake lock: poll=%v awake=%d",
			a.desktopMediaPower().hiddenRelayPoll != nil, system.awake)
	}
}

func TestPlayerFusionShorterCompanionAudioResumesOnABWrapAndBackwardSeek(t *testing.T) {
	const (
		videoDur = 20 * time.Second
		audioDur = 5 * time.Second
	)

	t.Run("A-B wrap resumes shorter ended companion audio when A is within audio duration", func(t *testing.T) {
		a, vp, ap := newFusionEOFTestApp(t, videoDur, audioDur, "off")
		ex := a.playerExtra()
		ex.abLoopA = 2
		ex.abLoopB = 10

		// Video is still playing at B=10s while shorter companion audio already ended at 5s.
		vp.Seek(10 * time.Second)
		ap.Seek(audioDur)
		if vp.Ended() || !ap.Ended() {
			t.Fatalf("unexpected pre-wrap state: videoEnded=%v audioEnded=%v", vp.Ended(), ap.Ended())
		}

		playCalls := spyResumeVideoPlayer(t)
		tester := ui.NewTester(func(c *ui.Context) {
			a.stepPlayerSessionControls(c, ex, time.Unix(4000, 0), false)
		}, 120, 120)
		tester.Frame()

		if vp.Position() != 2*time.Second {
			t.Fatalf("video did not wrap to A=2s: pos=%v", vp.Position())
		}
		if ap.Position() != 2*time.Second || ap.Ended() || !ap.Playing() {
			t.Fatalf("audio state after A-B wrap: pos=%v ended=%v playing=%v", ap.Position(), ap.Ended(), ap.Playing())
		}
		if playCalls[ap] != 1 {
			t.Fatalf("A-B wrap did not call Play() on shorter ended companion audio: playCalls=%d (want 1)", playCalls[ap])
		}
		if playCalls[vp] != 0 {
			t.Fatalf("A-B wrap unexpectedly called Play() on still-playing video: playCalls=%d", playCalls[vp])
		}
	})

	t.Run("A-B wrap does not call Play on shorter companion audio when A is past audio duration", func(t *testing.T) {
		a, vp, ap := newFusionEOFTestApp(t, videoDur, audioDur, "off")
		ex := a.playerExtra()
		ex.abLoopA = 6
		ex.abLoopB = 10

		vp.Seek(10 * time.Second)
		ap.Seek(audioDur)

		playCalls := spyResumeVideoPlayer(t)
		tester := ui.NewTester(func(c *ui.Context) {
			a.stepPlayerSessionControls(c, ex, time.Unix(4100, 0), false)
		}, 120, 120)
		tester.Frame()

		if vp.Position() != 6*time.Second {
			t.Fatalf("video did not wrap to A=6s: pos=%v", vp.Position())
		}
		if playCalls[ap] != 0 {
			t.Fatalf("A-B wrap called Play() for target beyond shorter audio duration: playCalls=%d", playCalls[ap])
		}
	})

	t.Run("manual backward seek resumes shorter ended companion audio only when target is in range", func(t *testing.T) {
		a, vp, ap := newFusionEOFTestApp(t, videoDur, audioDur, "off")

		// Video playing at 12s, shorter audio ended at 5s.
		vp.Seek(12 * time.Second)
		ap.Seek(audioDur)
		if vp.Ended() || !ap.Ended() {
			t.Fatalf("unexpected setup state: videoEnded=%v audioEnded=%v", vp.Ended(), ap.Ended())
		}

		playCalls := spyResumeVideoPlayer(t)

		// Seeking back to 8s is still past the 5s audio track: must NOT call audio.Play().
		a.seekPlayerTo(8*time.Second, videoDur)
		if playCalls[ap] != 0 {
			t.Fatalf("seek to 8s (>= 5s audio) unexpectedly called audio.Play(): %d", playCalls[ap])
		}
		if !a.playerExtra().fusionAudioStoppedAtEOF {
			t.Fatal("expected fusionAudioStoppedAtEOF to stay set when target is past audio duration")
		}

		// Seeking back to 2s is within the 5s audio track: MUST call audio.Play().
		a.seekPlayerTo(2*time.Second, videoDur)
		if playCalls[ap] != 1 {
			t.Fatalf("seek to 2s (< 5s audio) did not call audio.Play(): %d", playCalls[ap])
		}
		if ap.Position() != 2*time.Second || ap.Ended() || !ap.Playing() {
			t.Fatalf("audio state after backward seek into range: pos=%v ended=%v playing=%v",
				ap.Position(), ap.Ended(), ap.Playing())
		}
		if a.playerExtra().fusionAudioStoppedAtEOF {
			t.Fatal("fusionAudioStoppedAtEOF was not cleared after resuming audio in range")
		}
	})

	t.Run("paused backward seek does not start shorter companion audio or video", func(t *testing.T) {
		a, vp, ap := newFusionEOFTestApp(t, videoDur, audioDur, "off")
		vp.Seek(12 * time.Second)
		ap.Seek(audioDur)
		a.setPlayerPlaying(false)

		playCalls := spyResumeVideoPlayer(t)
		a.seekPlayerTo(2*time.Second, videoDur)

		if playCalls[vp] != 0 || playCalls[ap] != 0 || vp.Playing() || ap.Playing() {
			t.Fatalf("paused backward seek started playback: videoCalls=%d audioCalls=%d videoPlaying=%v audioPlaying=%v",
				playCalls[vp], playCalls[ap], vp.Playing(), ap.Playing())
		}
	})

	t.Run("macOS 1ms pre-EOF margin with stale Ended and Playing still resumes on backward seek and A-B wrap", func(t *testing.T) {
		a := newTierTwoZapTestApp()
		a.settings.loopMode = "off"
		a.player.channel = model.Channel{
			model.KeyName:        "Fusion AVF 1ms Margin",
			model.KeyURL:         "https://example.test/video.m3u8",
			model.KeyFusionAudio: "https://example.test/audio.m3u8",
			model.KeyIsFusion:    "1",
			model.KeyMediaMode:   "vod",
		}
		a.player.playlist = []model.Channel{a.player.channel}
		a.player.loadReqID = 11
		a.player.videoReqID = 11
		a.player.playing = true
		a.player.knownDuration = videoDur

		vp, err := ui.NewVideoPlayer(&staleEndedFusionTestDecoder{dur: videoDur})
		if err != nil {
			t.Fatalf("NewVideoPlayer video: %v", err)
		}
		t.Cleanup(vp.Close)
		ap, err := ui.NewVideoPlayer(&staleEndedFusionTestDecoder{dur: audioDur})
		if err != nil {
			t.Fatalf("NewVideoPlayer audio: %v", err)
		}
		t.Cleanup(ap.Close)

		a.player.video = vp
		a.player.fusionAudioVideo = ap
		a.player.fusionAudioMounted = true
		fe := player.NewFusionSyncEngine(
			videoPlayerFusionAdapter{VideoPlayer: vp},
			videoPlayerFusionAdapter{VideoPlayer: ap, audioOnly: true, mounted: &a.player.fusionAudioMounted},
		)
		fe.SetTransportPlaying(true)
		a.player.fusionEngine = fe
		vp.Play()
		ap.Play()
		fe.Step()

		// 1. Shorter companion audio paused by AVFoundation 1 ms before duration
		// while MyGo's cached Ended()==false and Playing()==true; video still playing.
		vp.Seek(12 * time.Second)
		ap.Seek(audioDur - time.Millisecond)
		if ap.Ended() || !ap.Playing() {
			t.Fatalf("expected stale audio cache (Ended=false, Playing=true), got ended=%v playing=%v", ap.Ended(), ap.Playing())
		}

		playCalls := spyResumeVideoPlayer(t)
		a.seekPlayerTo(2*time.Second, videoDur)
		if playCalls[ap] != 1 {
			t.Fatalf("backward seek from audioDur-1ms did not call audio.Play(): %d", playCalls[ap])
		}
		if playCalls[vp] != 0 {
			t.Fatalf("backward seek while video was mid-track unexpectedly called video.Play(): %d", playCalls[vp])
		}

		// 2. A-B wrap when shorter companion audio is at audioDur-1ms with stale Ended()==false.
		ex := a.playerExtra()
		ex.abLoopA = 1
		ex.abLoopB = 10
		a.player.pendingSeek = nil
		vp.Seek(10 * time.Second)
		ap.Seek(audioDur - time.Millisecond)
		tester := ui.NewTester(func(c *ui.Context) {
			a.stepPlayerSessionControls(c, ex, time.Unix(4200, 0), false)
		}, 120, 120)
		tester.Frame()
		if playCalls[ap] != 2 {
			t.Fatalf("A-B wrap from audioDur-1ms did not call audio.Play(): %d (want 2)", playCalls[ap])
		}

		// 3. Video itself paused by AVFoundation 1 ms before duration with stale Ended()==false
		// (without a prior hidden poll): backward seek must call Play() on video too.
		a.applyPlayerABLoop(-1, -1)
		a.player.pendingSeek = nil
		vp.Seek(videoDur - time.Millisecond)
		ap.Seek(audioDur - time.Millisecond)
		if vp.Ended() || !vp.Playing() {
			t.Fatalf("expected stale video cache (Ended=false, Playing=true), got ended=%v playing=%v", vp.Ended(), vp.Playing())
		}
		a.seekPlayerTo(3*time.Second, videoDur)
		if playCalls[vp] != 1 {
			t.Fatalf("backward seek from videoDur-1ms did not call video.Play(): %d", playCalls[vp])
		}
		if playCalls[ap] != 3 {
			t.Fatalf("backward seek from videoDur-1ms did not call audio.Play(): %d (want 3)", playCalls[ap])
		}
	})
}
