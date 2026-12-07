package main

import (
	"math"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/store"
	"github.com/egoist/mygo/ui"
)

func zapTestChannel(chno, name string) model.Channel {
	ch := model.Channel{model.KeyName: name}
	if chno != "" {
		ch[model.KeyTvgChno] = chno
	}
	return ch
}

func TestPlayerChannelZapBufferLifecycle(t *testing.T) {
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var z playerChannelZapBuffer
	if z.Active() || z.Due(base) {
		t.Fatal("zero buffer must be idle")
	}
	if !z.AppendDigit('0', base) || !z.AppendDigit('2', base) || !z.AppendDigit('3', base) {
		t.Fatal("AppendDigit rejected ASCII digits")
	}
	if z.digits != "023" {
		t.Fatalf("digits = %q, want 023", z.digits)
	}
	if z.AppendDigit('x', base) {
		t.Fatal("AppendDigit accepted a non-digit")
	}
	if z.Due(base.Add(playerChannelZapCommitDelay - time.Millisecond)) {
		t.Fatal("buffer committed before the delay")
	}
	if !z.Due(base.Add(playerChannelZapCommitDelay)) {
		t.Fatal("buffer did not commit at the delay")
	}
	if ratio := z.CountdownRatio(base); ratio < 0.99 || ratio > 1 {
		t.Fatalf("CountdownRatio at the first digit = %v, want ~1", ratio)
	}
	if ratio := z.CountdownRatio(base.Add(playerChannelZapCommitDelay / 2)); math.Abs(ratio-0.5) > 0.01 {
		t.Fatalf("CountdownRatio halfway = %v, want ~0.5", ratio)
	}
	if !z.Backspace(base.Add(playerChannelZapCommitDelay-time.Millisecond)) || z.digits != "02" {
		t.Fatalf("Backspace left %q, want 02", z.digits)
	}
	if z.Due(base.Add(playerChannelZapCommitDelay)) {
		t.Fatal("editing the last digit did not extend the deadline")
	}
	if !z.Backspace(base.Add(playerChannelZapCommitDelay-time.Millisecond)) || z.digits != "0" {
		t.Fatalf("Backspace left %q, want 0", z.digits)
	}
	if z.Backspace(base.Add(playerChannelZapCommitDelay-time.Millisecond)) || z.Active() {
		t.Fatal("Backspace did not empty the buffer")
	}
	if z.Backspace(base.Add(playerChannelZapCommitDelay - time.Millisecond)) {
		t.Fatal("Backspace on an empty buffer reported content")
	}

	for _, d := range []byte("1234567") {
		z.AppendDigit(d, base)
	}
	if z.digits != "34567" {
		t.Fatalf("buffer = %q, want the newest 5 digits 34567", z.digits)
	}
	z.Reset()
	if z.Active() || !z.updatedAt.IsZero() {
		t.Fatal("Reset left state behind")
	}
}

func TestResolveChannelZapIndex(t *testing.T) {
	playlist := []model.Channel{
		zapTestChannel("", "index-one"),
		zapTestChannel("05", "five"),
		zapTestChannel("0", "zero"),
		zapTestChannel("123456", "too-big"),
	}
	tests := []struct {
		digits string
		want   int
		ok     bool
	}{
		{"05", 1, true}, // leading zero in tvg-chno
		{"5", 1, true},  // leading zero in the typed digits
		{"0", 2, true},  // exact chno 0 beats the 1-based index
		{"1", 0, true},  // fallback to playlist position 1
		{"3", 2, true},  // fallback position 3
		{"4", 3, true},  // fallback position 4 is the too-big chno entry
		{"9", 0, false}, // out of range, no chno match
		{"0123456", 3, true},
		{"", 0, false},
		{"x", 0, false},
	}
	for _, tc := range tests {
		idx, ok := resolveChannelZapIndex(playlist, tc.digits)
		if ok != tc.ok || (ok && idx != tc.want) {
			t.Fatalf("resolveChannelZapIndex(%q) = (%d, %v), want (%d, %v)", tc.digits, idx, ok, tc.want, tc.ok)
		}
	}
	if _, name, ok := resolveChannelZapTarget(playlist, "05"); !ok || name != "five" {
		t.Fatalf("resolveChannelZapTarget(05) = %q, %v", name, ok)
	}
	if _, ok := resolveChannelZapIndex(nil, "1"); ok {
		t.Fatal("empty playlist matched")
	}
}

func TestPlayerWheelChannelAccumulator(t *testing.T) {
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var a playerWheelChannelAccumulator
	if dir := a.Apply(base, -20); dir != 0 {
		t.Fatalf("half-threshold travel stepped %d", dir)
	}
	if dir := a.Apply(base.Add(10*time.Millisecond), -21); dir != -1 {
		t.Fatalf("threshold travel stepped %d, want -1", dir)
	}
	// Immediate inertia is held by the cooldown even after another threshold.
	if dir := a.Apply(base.Add(20*time.Millisecond), -80); dir != 0 {
		t.Fatalf("cooldown let an inertial step through: %d", dir)
	}
	if dir := a.Apply(base.Add(playerWheelChannelCooldown+20*time.Millisecond), 0); dir != 0 {
		// A zero delta never steps; the banked travel remains.
		t.Log("zero delta is a no-op")
	}
	if dir := a.Apply(base.Add(playerWheelChannelCooldown+30*time.Millisecond), -40); dir != -1 {
		t.Fatalf("post-cooldown travel stepped %d, want -1", dir)
	}
	// Downward travel steps the opposite direction.
	a.Reset()
	if dir := a.Apply(base.Add(2*time.Second), 40); dir != 1 {
		t.Fatalf("downward travel stepped %d, want 1", dir)
	}
	// A direction reversal inside one gesture starts over; the cooldown still
	// holds the first step of the new direction.
	if dir := a.Apply(base.Add(2*time.Second+10*time.Millisecond), -40); dir != 0 {
		t.Fatalf("reversal ignored the cooldown: %d", dir)
	}
	if dir := a.Apply(base.Add(2*time.Second+playerWheelChannelCooldown+20*time.Millisecond), -40); dir != -1 {
		t.Fatalf("reversal after the cooldown stepped %d, want -1", dir)
	}
	if playerWheelChannelDirection(0) != 0 || playerWheelChannelDirection(-1) != -1 || playerWheelChannelDirection(1) != 1 {
		t.Fatal("playerWheelChannelDirection mapping is wrong")
	}
}

func TestBoostedWheelVolumeSoftDetent(t *testing.T) {
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var a playerWheelVolumeAccumulator

	// A fresh gesture can raise the volume normally.
	vol, _, changed := a.ApplyBoosted(base, 0.10, false, -40, 2)
	if !changed || math.Abs(vol-0.15) > 1e-9 {
		t.Fatalf("fresh gesture volume = %v (changed %v), want 0.15", vol, changed)
	}

	// Mid-gesture, the first event that reaches 100% stops there.
	vol, _, changed = a.ApplyBoosted(base.Add(20*time.Millisecond), 0.99, false, -8, 2)
	if !changed || math.Abs(vol-1.0) > 1e-9 {
		t.Fatalf("volume at 100%% = %v, want 1.0", vol)
	}
	// Continuing the same gesture does not cross until 80 DIPs of extra travel.
	crossed := false
	for i := 0; i < 9; i++ {
		vol, _, _ = a.ApplyBoosted(base.Add(30*time.Millisecond+time.Duration(i)*10*time.Millisecond), vol, false, -8, 2)
		if vol > 1+1e-9 {
			crossed = true
			break
		}
	}
	if crossed {
		t.Fatal("boost range was entered before 80 DIPs of extra travel")
	}
	vol, _, changed = a.ApplyBoosted(base.Add(10*time.Second), 1.0, false, -8, 2)
	if !changed || vol <= 1+1e-9 {
		t.Fatalf("a fresh gesture did not cross 100%%: vol=%v changed=%v", vol, changed)
	}

	// The boost ceiling still clamps at 200%.
	vol, _, _ = a.ApplyBoosted(base.Add(20*time.Second), 1.99, false, -40, 2)
	if math.Abs(vol-2.0) > 1e-9 {
		t.Fatalf("boost ceiling = %v, want 2.0", vol)
	}
	// Without the preference the ceiling stays at 100%.
	vol, _, _ = a.ApplyBoosted(base.Add(30*time.Second), 0.99, false, -40, 1)
	if math.Abs(vol-1.0) > 1e-9 {
		t.Fatalf("unboosted ceiling = %v, want 1.0", vol)
	}
	// Scrolling down leaves the boost range immediately.
	vol, _, _ = a.ApplyBoosted(base.Add(40*time.Second), 1.50, false, 40, 2)
	if math.Abs(vol-1.45) > 1e-9 {
		t.Fatalf("scroll down from boost = %v, want 1.45", vol)
	}
}

func TestPlayerVolumeOSDLabelShowsBoost(t *testing.T) {
	tr := func(s string) string { return s }
	if got := playerVolumeOSDLabel(tr, 1.45, false); got != "音量 145%" {
		t.Fatalf("boost label = %q", got)
	}
	if got := playerVolumeOSDLabel(tr, 0.5, false); got != "音量 50%" {
		t.Fatalf("normal label = %q", got)
	}
	if got := playerVolumeOSDLabel(tr, 1.5, true); got != "静音" {
		t.Fatalf("muted label = %q", got)
	}
}

func TestDLNAVolumeIsStrictlyPercent(t *testing.T) {
	tests := []struct {
		in   float64
		want int
	}{
		{0, 0},
		{0.5, 50},
		{1, 100},
		{1.45, 100},
		{2, 100},
		{-1, 0},
		{math.NaN(), 0},
		{math.Inf(1), 0},
	}
	for _, tc := range tests {
		if got := dlnaVolumePercent(tc.in); got != tc.want {
			t.Fatalf("dlnaVolumePercent(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestClampPlayerVolumePreference(t *testing.T) {
	tests := []struct {
		in    float64
		boost bool
		want  float64
	}{
		{0.5, false, 0.5},
		{1.5, false, 1},
		{1.5, true, 1.5},
		{2.5, true, 2},
		{-1, true, 0},
		{math.NaN(), true, 1},
	}
	for _, tc := range tests {
		if got := clampPlayerVolume(tc.in, tc.boost); got != tc.want {
			t.Fatalf("clampPlayerVolume(%v, %v) = %v, want %v", tc.in, tc.boost, got, tc.want)
		}
	}
}

func TestPlayerLoopModeHelpers(t *testing.T) {
	for _, mode := range []string{"off", "single", "list"} {
		if got := playerLoopMode(mode); got != mode {
			t.Fatalf("playerLoopMode(%q) = %q", mode, got)
		}
	}
	if got := playerLoopMode("bogus"); got != "off" {
		t.Fatalf("playerLoopMode(bogus) = %q, want off", got)
	}
	if !playerLoopFileEnabled("single", true, false) {
		t.Fatal("single finite media should loop the file")
	}
	for _, tc := range []struct {
		mode     string
		finite   bool
		lookback bool
	}{
		{"single", false, false}, // live
		{"single", true, true},   // catch-up
		{"list", true, false},    // list loop is Go-driven
		{"off", true, false},
	} {
		if playerLoopFileEnabled(tc.mode, tc.finite, tc.lookback) {
			t.Fatalf("playerLoopFileEnabled(%q, %v, %v) armed the engine file loop", tc.mode, tc.finite, tc.lookback)
		}
	}
}

func TestPlayerABLoopHelpers(t *testing.T) {
	if !playerABLoopArmed(12, 45) {
		t.Fatal("valid range not armed")
	}
	for _, pair := range [][2]float64{{-1, 10}, {10, 10}, {10, 5}, {math.NaN(), 10}, {0, math.Inf(1)}} {
		if playerABLoopArmed(pair[0], pair[1]) {
			t.Fatalf("playerABLoopArmed(%v, %v) armed an invalid range", pair[0], pair[1])
		}
	}
	if got := playerABLoopRange(72, 105); got != "01:12 – 01:45" {
		t.Fatalf("playerABLoopRange = %q", got)
	}
	if got := playerABLoopRange(-1, 10); got != "" {
		t.Fatalf("unarmed range rendered %q", got)
	}
}

func TestKeyboardVolumeStepSoftStop(t *testing.T) {
	// Without a boost ceiling the key stops at 100%.
	if got, stop := keyboardVolumeStep(0.99, 1, false); got != 1 || stop {
		t.Fatalf("no-boost step = (%v, %v), want (1, false)", got, stop)
	}
	// Crossing 100% needs a second discrete press.
	if got, stop := keyboardVolumeStep(0.98, 2, false); got != 1 || !stop {
		t.Fatalf("crossing step = (%v, %v), want (1, true)", got, stop)
	}
	if got, stop := keyboardVolumeStep(1, 2, true); math.Abs(got-1.05) > 1e-9 || stop {
		t.Fatalf("armed crossing = (%v, %v), want (1.05, false)", got, stop)
	}
	// The ceiling still holds at 200%.
	if got, _ := keyboardVolumeStep(1.98, 2, false); math.Abs(got-2) > 1e-9 {
		t.Fatalf("ceiling step = %v, want 2", got)
	}
}

func TestPlayerPersistedPlaybackVolumeRespectsBoostPreference(t *testing.T) {
	high := 1.75
	withoutBoost := persistedSettingsDTO{PlaybackVolume: &high}
	if got := withoutBoost.toSettings().playbackVolume; got != 1 {
		t.Fatalf("restored volume without boost = %v, want 1.0", got)
	}
	withBoost := persistedSettingsDTO{PlaybackVolume: &high, AllowVolumeBoost: true}
	if got := withBoost.toSettings().playbackVolume; got != high {
		t.Fatalf("restored volume with boost = %v, want %v", got, high)
	}
	s := defaultUISettings()
	s.playbackVolume = high
	s.allowVolumeBoost = true
	dto := s.toDTO(220, false)
	if dto.PlaybackVolume == nil || *dto.PlaybackVolume != high {
		t.Fatalf("exported volume = %v, want %v", dto.PlaybackVolume, high)
	}
	s.allowVolumeBoost = false
	if saved := s.toDTO(220, false).PlaybackVolume; saved == nil || *saved != 1 {
		t.Fatalf("serialized unboosted volume = %v, want 1", saved)
	}
	if dto.MouseWheelMode != "volume" || dto.LoopMode != "off" {
		t.Fatalf("exported player-mode defaults = %q/%q", dto.MouseWheelMode, dto.LoopMode)
	}
}

func TestSessionVideoControlsReset(t *testing.T) {
	a := &app{}
	a.player.videoTransform = player.VideoTransform{RotateDeg: 90, FlipH: true, Zoom: 2}
	a.player.videoColor = player.VideoColor{Brightness: 20, Saturation: -30}
	ex := a.playerExtra()
	ex.abLoopA, ex.abLoopB = 10, 20
	ex.channelZap.AppendDigit('7', time.Now())
	ex.videoAdjustOpen = true
	a.resetPlayerSessionVideoControls()
	if a.player.videoTransform != neutralPlayerVideoTransform() {
		t.Fatalf("transform = %+v, want neutral", a.player.videoTransform)
	}
	if !a.player.videoColor.IsNeutral() {
		t.Fatalf("color = %+v, want neutral", a.player.videoColor)
	}
	if ex.abLoopA != -1 || ex.abLoopB != -1 {
		t.Fatalf("A-B loop = (%v, %v), want cleared", ex.abLoopA, ex.abLoopB)
	}
	if ex.channelZap.Active() || ex.videoAdjustOpen {
		t.Fatal("session UI state was not reset")
	}
	a.applyPlayerVideoTransform(player.VideoTransform{RotateDeg: -90, Zoom: 1.5})
	if a.player.videoTransform.RotateDeg != 270 || a.player.videoTransform.Zoom != 1.5 {
		t.Fatalf("applied transform = %+v, want 270/1.5", a.player.videoTransform)
	}
	a.applyPlayerVideoColor(player.VideoColor{Contrast: 500})
	if a.player.videoColor.Contrast != 100 {
		t.Fatalf("applied color = %+v, want contrast clamped", a.player.videoColor)
	}
}

func TestABLoopDraftArmsOnlyAfterBAndStaysOffCatchup(t *testing.T) {
	surf := &fakeNativePlayerSurface{}
	a := &app{}
	a.player.nativeActive, a.player.nativeSurf = true, surf
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 90, PositionSec: 12}
	ex := a.playerExtra()
	if ex.abLoopA != -1 || ex.abLoopB != -1 || a.setPlayerABLoopB() {
		t.Fatal("a clean session already has an A point")
	}
	a.setPlayerABLoopA()
	if ex.abLoopA != 12 || ex.abLoopB != -1 || surf.abLoopA != -1 || surf.abLoopB != -1 {
		t.Fatalf("draft state (%v, %v), native (%v, %v)", ex.abLoopA, ex.abLoopB, surf.abLoopA, surf.abLoopB)
	}
	a.player.nativeSnap.PositionSec = 39
	if !a.setPlayerABLoopB() || surf.abLoopA != 12 || surf.abLoopB != 39 || surf.seekPos != 12 {
		t.Fatalf("armed state (%v, %v), seek %v", surf.abLoopA, surf.abLoopB, surf.seekPos)
	}
	if start, end := a.playerABLoopForOpen(false); start != -1 || end != -1 {
		t.Fatalf("live native open inherited range (%v, %v)", start, end)
	}
	a.player.lookback = &player.LookBackSession{}
	if start, end := a.playerABLoopForOpen(true); start != -1 || end != -1 || a.playerABLoopAvailable() {
		t.Fatalf("catch-up exposes range (%v, %v)", start, end)
	}
	a.player.lookback = nil
	a.seekPlayerTo(65*time.Second, 90*time.Second)
	if surf.abLoopA != -1 || surf.abLoopB != -1 {
		t.Fatal("out-of-range seek did not clear the native range")
	}
}

func TestMouseWheelPreservesCooldownAcrossChannelSwitch(t *testing.T) {
	a := newTierTwoZapTestApp()
	now := time.Now()
	a.applyPlayerWheelChannel(now, 40)
	if a.player.playlistIdx != 1 {
		t.Fatalf("first wheel step selected %d", a.player.playlistIdx)
	}
	a.applyPlayerWheelChannel(now.Add(30*time.Millisecond), 40)
	if a.player.playlistIdx != 1 {
		t.Fatal("cooldown was lost during the first switch")
	}
	a.applyPlayerWheelChannel(now.Add(230*time.Millisecond), 40)
	if a.player.playlistIdx != 2 {
		t.Fatal("wheel did not switch after cooldown")
	}
}

func newTierTwoZapTestApp() *app {
	a := &app{settings: defaultUISettings(), disableVideoOpen: true}
	for _, name := range []string{"First", "Second", "Third"} {
		a.player.playlist = append(a.player.playlist, model.Channel{model.KeyName: name, model.KeyURL: "https://example.test/" + name + ".ts"})
	}
	a.player.channel = a.player.playlist[0]
	a.player.sessionActive = true
	return a
}

func TestPlayerChannelZapOnlyAllowedDuringLivePlayback(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*app)
	}{
		{name: "live"},
		{name: "movie", setup: func(a *app) {
			a.player.channel[model.KeyMediaMode] = "vod"
		}},
		{name: "series episode on active route", setup: func(a *app) {
			a.player.channel.SetSubChannels([]model.Channel{{
				model.KeyURL: "https://example.test/series/user/pass/18.mp4", model.KeyMediaMode: "vod",
			}})
			a.player.activeRoute = 1
		}},
		{name: "local file", setup: func(a *app) {
			a.player.isLocalFile = true
		}},
		{name: "catch-up", setup: func(a *app) {
			a.player.lookback = &player.LookBackSession{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTierTwoZapTestApp()
			if tc.setup != nil {
				tc.setup(a)
			}
			if got, want := a.channelZapAllowed(), tc.setup == nil; got != want {
				t.Fatalf("channelZapAllowed() = %t, want %t", got, want)
			}
		})
	}
}

func TestChannelZapTimeoutRespectsGuardsAndReportsSwitch(t *testing.T) {
	base := time.Now()
	for _, allowed := range []bool{false, true} {
		a := newTierTwoZapTestApp()
		ex := a.playerExtra()
		ex.channelZap.AppendDigit('2', base)
		var switched bool
		tester := newUITester(t, func() {
			switched = a.stepPlayerSessionControls(ex, base.Add(playerChannelZapCommitDelay), allowed) || switched
		}, 100, 100)
		tester.Frame()
		if switched != allowed || ex.channelZap.Active() || ((a.player.playlistIdx == 1) != allowed) {
			t.Fatalf("allowed %v: switched %v, pending %v, channel %d", allowed, switched, ex.channelZap.Active(), a.player.playlistIdx)
		}
	}
}

func TestPlayerWheelDetentAcrossFastAndFragmentedGestures(t *testing.T) {
	var wheel playerWheelVolumeAccumulator
	now := time.Now()
	if vol, _, _ := wheel.ApplyBoosted(now, 0.90, false, -120, 2); vol != 1 {
		t.Fatalf("fast flick crossed unity to %v", vol)
	}
	wheel.Reset()
	if vol, _, changed := wheel.ApplyBoosted(now, 1, false, -4, 2); vol != 1 || changed {
		t.Fatalf("sub-step scroll changed volume to %v", vol)
	}
	if vol, _, _ := wheel.ApplyBoosted(now.Add(10*time.Millisecond), 1, false, -4, 2); vol != 1.01 {
		t.Fatalf("fragmented fresh gesture reached %v, want 1.01", vol)
	}
}

func TestLoopSingleHandlesOneTerminalEOFAndEnablesWhenDurationArrives(t *testing.T) {
	a := newTierTwoZapTestApp()
	a.settings.loopMode = "single"
	a.player.playing = true
	a.player.loadReqID = 4
	surf := &fakeNativePlayerSurface{kind: backendKindLibmpv}
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.applyPlayerLoopMode()
	if surf.loopFile {
		t.Fatal("stream with unknown duration was armed")
	}
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 60}
	a.applyPlayerLoopMode()
	if !surf.loopFile {
		t.Fatal("finite stream did not become eligible for native loop")
	}

	ex := a.playerExtra()
	a.player.nativeSnap.State = "ended"
	now := time.Now()
	tester := newUITester(t, func() {
		a.stepPlayerSessionControls(ex, now, false)
	}, 100, 100)
	tester.Frame()
	if !surf.playing || ex.libmpvReplayPendingReqID != a.player.loadReqID {
		t.Fatal("terminal mpv EOF did not arm the reload fallback")
	}
	surf.playing = false
	now = now.Add(3 * time.Second)
	tester.Frame()
	if surf.playing {
		t.Fatal("the same terminal EOF replayed a second time")
	}
}

func TestPlayerGearLoopMenuVisibility(t *testing.T) {
	for _, tc := range []struct {
		name        string
		local       bool
		catchup     bool
		durationSec float64
		wantLoop    bool
	}{
		{name: "local file before duration arrives", local: true, wantLoop: true},
		{name: "finite media", durationSec: 60, wantLoop: true},
		{name: "live stream"},
		{name: "catch-up with duration", catchup: true, durationSec: 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAppWithStore(t)
			a.enableAutoProbes, a.disableVideoOpen = true, true
			a.player.nativeActive, a.player.sessionActive = true, true
			a.player.nativeSurf = newFakeNativePlayerSurface(backendKindLibmpv)
			a.player.loadReqID = 1
			a.player.nativeSnap = player.BackendSnapshot{State: "paused", DurationSec: tc.durationSec}
			a.player.isLocalFile = tc.local
			if tc.catchup {
				a.player.lookback = &player.LookBackSession{}
			}
			tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
			if err := tt.Click("播放设置"); err != nil {
				t.Fatal(err)
			}
			// The player draws its menus in the window, so the gear menu's
			// rows are labeled elements in the scene.
			menu := tt.Texts()
			if len(menu) == 0 {
				t.Fatal("gear menu did not open")
			}
			opened := false
			for _, label := range menu {
				opened = opened || strings.HasPrefix(label, "播放速度")
			}
			if !opened {
				t.Fatalf("gear menu did not open: %v", menu)
			}
			for _, prefix := range []string{"循环模式", "A-B 循环"} {
				found := false
				for _, label := range menu {
					found = found || strings.HasPrefix(label, prefix)
				}
				if found != tc.wantLoop {
					t.Errorf("gear menu shows %q = %t, want %t: %v", prefix, found, tc.wantLoop, menu)
				}
			}
		})
	}
}

func TestPlayerLoopListHandlesEOF(t *testing.T) {
	for _, tc := range []struct {
		name       string
		size       int
		start      int
		want       int
		handledEOF bool
	}{
		{name: "advance", size: 3, start: 0, want: 1},
		{name: "wrap", size: 3, start: 2, want: 0},
		{name: "duplicate EOF", size: 3, start: 1, want: 1, handledEOF: true},
		{name: "one item", size: 1, start: 0, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTierTwoZapTestApp()
			a.settings.loopMode = "list"
			a.player.playlist = a.player.playlist[:tc.size]
			a.player.playlistIdx = tc.start
			a.player.channel = a.player.playlist[tc.start]
			const reqID = 4
			a.player.loadReqID = reqID
			a.player.playing = true
			a.player.nativeSurf, a.player.nativeActive = &fakeNativePlayerSurface{}, true
			a.player.nativeSnap = player.BackendSnapshot{State: "ended", DurationSec: 60}
			ex := a.playerExtra()
			if tc.handledEOF {
				// A terminal snapshot can be sampled again while its request is current.
				ex.listLoopReqID = reqID
			}
			now := time.Unix(100, 0)
			switches := 0
			tester := newUITester(t, func() {
				if a.stepPlayerSessionControls(ex, now, false) {
					switches++
				}
			}, 100, 100)
			tester.Frame()
			now = now.Add(time.Second)
			tester.Frame()

			if got := a.player.playlistIdx; got != tc.want || a.player.channel[model.KeyURL] != a.player.playlist[tc.want][model.KeyURL] {
				t.Fatalf("playlist index = %d, channel = %v, want index %d", got, a.player.channel, tc.want)
			}
			wantSwitches, wantReqID := 0, uint64(reqID)
			if tc.start != tc.want {
				wantSwitches, wantReqID = 1, reqID+1
			}
			if switches != wantSwitches || a.player.loadReqID != wantReqID {
				t.Fatalf("switches = %d, load request = %d, want %d and %d", switches, a.player.loadReqID, wantSwitches, wantReqID)
			}
		})
	}
}

func TestPlayerABLoopRelaySeeksBackAtBoundary(t *testing.T) {
	a := newTierTwoZapTestApp()
	a.player.loadReqID = 4
	a.player.playing = true
	video, err := ui.NewVideoPlayer(&zeroDurationVODDecoder{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(video.Close)
	a.player.video, a.player.videoReqID = video, a.player.loadReqID
	a.player.knownDuration = time.Minute
	const start, end = 12*time.Second + 250*time.Millisecond, 20 * time.Second
	ex := a.playerExtra()
	a.applyPlayerABLoop(start.Seconds(), end.Seconds())
	now := time.Unix(100, 0)
	beforeEnd := end - time.Millisecond
	video.Seek(beforeEnd)
	step := func() {
		if a.stepPlayerSessionControls(ex, now, false) {
			t.Error("an A-B loop tick switched channels")
		}
	}
	step()
	if got := video.Position(); got != beforeEnd || a.player.pendingSeek != nil {
		t.Fatalf("before B: position = %v, pending seek = %+v", got, a.player.pendingSeek)
	}

	now = now.Add(100 * time.Millisecond)
	video.Seek(end)
	step()
	first := a.player.pendingSeek
	if got := video.Position(); got != start || first == nil || first.target != start || first.needsApply {
		t.Fatalf("at B: position = %v, pending seek = %+v, want an applied seek to %v", got, first, start)
	}

	// The decoder can still report a stale position while a seek is pending.
	now = now.Add(100 * time.Millisecond)
	afterEnd := end + time.Millisecond
	video.Seek(afterEnd)
	step()
	if got := video.Position(); got != afterEnd || a.player.pendingSeek != first {
		t.Fatalf("pending seek was repeated: position = %v, pending seek = %+v", got, a.player.pendingSeek)
	}

	// Complete the first seek at its target before simulating another pass.
	video.Seek(start)
	if got := a.currentPlayerPosition(); got != start || a.player.pendingSeek != nil {
		t.Fatalf("settled seek: position = %v, pending seek = %+v", got, a.player.pendingSeek)
	}
	now = now.Add(time.Second)
	video.Seek(afterEnd)
	step()
	if got := video.Position(); got != start || a.player.pendingSeek == nil || a.player.pendingSeek == first {
		t.Fatalf("past B after settling: position = %v, pending seek = %+v, want another seek to %v", got, a.player.pendingSeek, start)
	}
}

func TestVolumeBoostCapsDLNAAndShowsEffectiveVolume(t *testing.T) {
	a := &app{}
	surf := &fakeNativePlayerSurface{}
	a.settings.allowVolumeBoost = true
	a.player.volume = 1.6
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.nativeSnap.VolumeBoostSupported = true
	a.player.isDLNAReceived = true
	a.applyPlayerEngineAudio(true, false)
	if surf.volume != 1 || a.playerVolumeCeiling() != 1 {
		t.Fatalf("DLNA engine volume = %v, control ceiling = %v", surf.volume, a.playerVolumeCeiling())
	}
	a.player.isDLNAReceived = false
	a.player.nativeSnap.VolumeBoostSupported = false
	if got := clampPlaybackVolume(a.player.volume, a.playerVolumeCeiling() > 1); got != 1 {
		t.Fatalf("unboostable path displays %v", got)
	}
}

func TestBackupMergeAppliesTierTwoSettingsToCurrentEngine(t *testing.T) {
	a := newTestAppWithStore(t)
	surf := &fakeNativePlayerSurface{volume: 1.5, loopFile: true}
	a.settings.allowVolumeBoost, a.settings.loopMode = true, "single"
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.sessionActive, a.player.volume, a.player.loadReqID = true, 1.5, 8
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 90, VolumeBoostSupported: true}
	a.player.channel = zapTestChannel("1", "Test")
	a.playerExtra().nativeLoopReqID, a.playerExtra().nativeLoopFile = a.player.loadReqID, true
	if err := a.store.SetSetting(kvKeyUIState, `{"allowVolumeBoost":false,"loopMode":"off","playbackVolume":1.5}`); err != nil {
		t.Fatal(err)
	}
	a.applyRestoredBackupState(store.BackupRestoreMerge, store.BackupRestoreSummary{})
	if surf.volume != 1 || surf.loopFile || a.playerExtra().volumePersistDirty {
		t.Fatalf("running engine after restore: volume %v, loop %v, pending write %v", surf.volume, surf.loopFile, a.playerExtra().volumePersistDirty)
	}
}

func TestPlayerVideoControlsOnlyExplainMissingNativeEngine(t *testing.T) {
	a := &app{}
	tr := func(key string) string { return key }
	if enabled, tooltip := a.playerVideoControlsMenuState(tr); enabled || tooltip == "" {
		t.Fatalf("relay menu state = %v, %q", enabled, tooltip)
	}
	a.player.nativeActive, a.player.nativeSurf = true, &fakeNativePlayerSurface{}
	if enabled, tooltip := a.playerVideoControlsMenuState(tr); !enabled || tooltip != "" {
		t.Fatalf("native menu state = %v, %q", enabled, tooltip)
	}
}

func TestChannelZapMissUsesFrameClock(t *testing.T) {
	a := newTierTwoZapTestApp()
	ex := a.playerExtra()
	now := time.Unix(0, 0)
	ex.channelZap.AppendDigit('9', now)
	if a.commitPlayerChannelZap(now, true) || ex.channelZapErrorUntil != now.Add(1200*time.Millisecond) {
		t.Fatalf("unexpected zap miss deadline %v", ex.channelZapErrorUntil)
	}
}

func TestPlayerEnterShortcutOnlyClaimsActiveModes(t *testing.T) {
	a := newTierTwoZapTestApp()
	defer a.shutdown()
	a.store = openMemoryStore(t)
	a.player.channel.EnsureKey()
	ex := a.playerExtra()
	fallback := 0
	tt := newUITester(t, func() {
		a.playerView(nil)
		ui.Shortcut(0, ui.KeyEnter, func() { fallback++ })
	}, 960, 540)
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	if fallback != 1 {
		t.Fatal("idle player swallowed Enter")
	}

	ex.channelZap.AppendDigit('9', playerTestClock)
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	if ex.channelZap.Active() || ex.channelZapError == "" || fallback != 1 {
		t.Fatal("Enter did not commit the buffered channel number")
	}

	ex.fusionCalOpen = true
	ex.fusionCalDraftMs = 125
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	if ex.fusionCalOpen || a.player.audioOffsetM != 125 || fallback != 1 {
		t.Fatalf("Enter did not save Fusion calibration: %s", ex.fusionCalSaveErr)
	}

	ex.subAdjustMode = true
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	if ex.subAdjustMode || !a.settings.subFloating || fallback != 1 {
		t.Fatal("Enter did not save the subtitle position")
	}
}

func TestPlayerChannelZapCachesHitsAndMissesForPlaylistRevision(t *testing.T) {
	ex := &playerExtraState{}
	playlist := []model.Channel{
		{model.KeyTvgChno: "42", model.KeyName: "Original"},
		{model.KeyName: "Second"},
	}
	check := func(digits string, wantIdx int, wantName string, wantOK bool) {
		t.Helper()
		idx, name, ok := ex.resolveChannelZapTarget(playlist, digits)
		if idx != wantIdx || name != wantName || ok != wantOK {
			t.Fatalf("zap %s = (%d, %q, %t), want (%d, %q, %t)", digits, idx, name, ok, wantIdx, wantName, wantOK)
		}
	}
	check("42", 0, "Original", true)
	playlist[0][model.KeyName] = "Renamed"
	check("42", 0, "Original", true)
	ex.invalidateChannelList()
	check("42", 0, "Renamed", true)
	check("57", 0, "", false)
	playlist[1][model.KeyTvgChno] = "57"
	check("57", 0, "", false)
	playlist = append([]model.Channel(nil), playlist...)
	check("57", 1, "Second", true)
	playlist = playlist[:1]
	check("57", 0, "", false)
}

func TestPlayerVideoAdjustShieldsCanvasAndDismissesOnOutsideDoubleClick(t *testing.T) {
	a := newTierTwoZapTestApp()
	defer a.shutdown()
	a.player.nativeActive = true
	a.player.nativeSurf = &fakeNativePlayerSurface{}
	a.player.drawerOpen = true
	ex := a.playerExtra()
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 600)
	tt.Key(ui.Shift, ui.KeyC)
	if !ex.videoAdjustOpen || a.player.drawerOpen {
		t.Fatal("Shift+C did not open video adjustment and close the drawer")
	}

	title, ok := tt.Find("画面与色彩调节")
	if !ok {
		t.Fatal("video adjustment card did not render")
	}
	x, y := title.X+4, title.Y-3
	tt.RightClickAt(ui.Point{X: x, Y: y})
	if tt.HasText("复制播放地址") {
		t.Fatal("secondary press on video adjustment opened the canvas menu")
	}
	tt.ClickAt(ui.Point{X: x, Y: y})
	if !ex.videoAdjustOpen || a.player.fullScreen {
		t.Fatal("press on video adjustment reached the canvas")
	}

	tt.ClickAt(ui.Point{X: 100, Y: 200})
	if ex.videoAdjustOpen {
		t.Fatal("outside click did not dismiss video adjustment")
	}
	tt.ClickAt(ui.Point{X: 100, Y: 200})
	if a.player.fullScreen {
		t.Fatal("the double click that dismissed video adjustment toggled fullscreen")
	}
}

func TestPlayerArabicAudioDelayKeepsSignedValueLTR(t *testing.T) {
	for _, tc := range []struct {
		ms    int
		value string
	}{{50, "+50ms"}, {-50, "-50ms"}, {0, "0ms"}} {
		if got := playerAudioDelayOSDLabel("ar", tc.ms); !strings.HasSuffix(got, " \u2066"+tc.value+"\u2069") {
			t.Errorf("Arabic audio delay was not isolated: %q", got)
		}
	}
}
