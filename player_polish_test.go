package main

import (
	"math"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/epg"
)

// polishTestTime is a fixed wall clock for deterministic fade/OSD tests.
var polishTestTime = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

func polishTestNear(t *testing.T, label string, got, want, tolerance float64) {
	t.Helper()
	if math.Abs(got-want) > tolerance {
		t.Fatalf("%s = %v, want %v (±%v)", label, got, want, tolerance)
	}
}

func polishTestIdentity(s string) string { return s }

func TestPlayerPolishControlsFadeCurve(t *testing.T) {
	var st playerControlsFadeState

	op, animating := st.Opacity(polishTestTime, false)
	if op != 1 || animating {
		t.Fatalf("initial visible = (%v, %v), want (1, false)", op, animating)
	}

	// Toggling to hidden starts the fade at the current opacity (still 1).
	op, animating = st.Opacity(polishTestTime, true)
	if op != 1 || !animating {
		t.Fatalf("hide start = (%v, %v), want (1, true)", op, animating)
	}

	// Cubic ease-out: halfway through 180 ms the curve has already covered
	// 1-(1-0.5)^3 = 87.5% of the distance, leaving opacity 0.125.
	op, animating = st.Opacity(polishTestTime.Add(90*time.Millisecond), true)
	if !animating {
		t.Fatal("expected fade to still be animating at 90ms")
	}
	polishTestNear(t, "opacity at 90ms", float64(op), 0.125, 1e-6)

	// 75% of the way: 1-(0.25)^3 = 0.984375 -> opacity 0.015625.
	op, _ = st.Opacity(polishTestTime.Add(135*time.Millisecond), true)
	polishTestNear(t, "opacity at 135ms", float64(op), 1-0.984375, 1e-6)

	op, animating = st.Opacity(polishTestTime.Add(playerControlsFadeDuration), true)
	if op != 0 || animating {
		t.Fatalf("fade end = (%v, %v), want (0, false)", op, animating)
	}
	if !playerControlsFadeSkip(op, true) {
		t.Fatal("fully hidden controls should be skippable")
	}

	// It stays settled and does not keep asking for frames.
	op, animating = st.Opacity(polishTestTime.Add(5*time.Second), true)
	if op != 0 || animating {
		t.Fatalf("settled hidden = (%v, %v), want (0, false)", op, animating)
	}
}

func TestControlsFadeInterruptAndReveal(t *testing.T) {
	var st playerControlsFadeState

	if op, _ := st.Opacity(polishTestTime, false); op != 1 {
		t.Fatalf("initial opacity = %v, want 1", op)
	}
	st.Opacity(polishTestTime, true) // begin hiding

	// Interrupt halfway: the reveal must continue from the on-screen 0.125.
	op, animating := st.Opacity(polishTestTime.Add(90*time.Millisecond), false)
	if !animating {
		t.Fatal("interrupted reveal should animate")
	}
	polishTestNear(t, "interrupted reveal start", float64(op), 0.125, 1e-6)

	op, animating = st.Opacity(polishTestTime.Add(180*time.Millisecond), false)
	if !animating {
		t.Fatal("reveal should still animate at 90ms into it")
	}
	// 0.125 + 0.875*0.875 = 0.890625.
	polishTestNear(t, "reveal at 90ms", float64(op), 0.890625, 1e-6)

	op, animating = st.Opacity(polishTestTime.Add(270*time.Millisecond), false)
	if op != 1 || animating {
		t.Fatalf("reveal end = (%v, %v), want (1, false)", op, animating)
	}
	if playerControlsFadeSkip(op, false) {
		t.Fatal("visible controls must never be skipped")
	}

	// The fade threshold itself is the boundary for skipping.
	if playerControlsFadeSkip(0.02, true) {
		t.Fatal("opacity 0.02 above the threshold must still paint")
	}
	if !playerControlsFadeSkip(0.009, true) {
		t.Fatal("opacity 0.009 below the threshold should be skipped")
	}
}

func TestPlayerPolishBufferingStatusLabel(t *testing.T) {
	cases := []struct {
		state string
		pct   float64
		want  string
	}{
		{"", 45.4, "正在缓冲 45%"},
		{"", 0.2, "正在缓冲 1%"},
		{"", 99.9, "正在缓冲 99%"},
		{"", 0, "正在缓冲"},
		{"", 100, "正在缓冲"},
		{"", -3, "正在缓冲"},
		{"正在解码首帧...", 0, "正在解码首帧..."},
		{"正在缓冲", 62, "正在缓冲 62%"},
		{"  ", 7, "正在缓冲 7%"},
		{"", math.NaN(), "正在缓冲"},
	}
	for _, tc := range cases {
		if got := playerBufferingStatusLabel(tc.state, tc.pct); got != tc.want {
			t.Errorf("playerBufferingStatusLabel(%q, %v) = %q, want %q", tc.state, tc.pct, got, tc.want)
		}
	}
}

func TestPlayerPolishEngineDisplayTag(t *testing.T) {
	cases := map[string]string{
		"ksplayer":         "KSPlayer",
		"KSPlayer":         "KSPlayer",
		"avplayer":         "AVPlayer",
		" mpv ":            "libmpv",
		"libmpv":           "libmpv",
		"media-foundation": "media-foundation",
		"":                 "",
	}
	for in, want := range cases {
		if got := playerEngineDisplayTag(in); got != want {
			t.Errorf("playerEngineDisplayTag(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPlayerPolishBufferingCapsuleRender(t *testing.T) {
	tt := ui.NewTester(func(c *ui.Context) {
		renderPlayerBufferingCapsule(c, 12, "CCTV-1 综合", "", 45, playerEngineDisplayTag("ksplayer"))
	}, 520, 220)
	for _, want := range []string{"CCTV-1 综合", "正在缓冲 45%", "KSPlayer"} {
		if !tt.HasText(want) {
			t.Fatalf("buffering capsule missing %q; texts=%q", want, tt.Texts())
		}
	}

	// Unknown progress and no engine tag still render the state on its own.
	ttPlain := ui.NewTester(func(c *ui.Context) {
		renderPlayerBufferingCapsule(c, 12, "", "正在解码首帧...", 0, "")
	}, 520, 220)
	if !ttPlain.HasText("正在解码首帧...") {
		t.Fatalf("plain capsule missing state; texts=%q", ttPlain.Texts())
	}
	if ttPlain.HasText("KSPlayer") {
		t.Fatalf("plain capsule should not show an engine badge; texts=%q", ttPlain.Texts())
	}
}

func TestPlayerPolishMeterDoesNotPanicOnEdgeRatios(t *testing.T) {
	for _, ratio := range []float64{-1, 0, 0.001, 0.5, 1, 2, math.NaN()} {
		tt := ui.NewTester(func(c *ui.Context) {
			renderPlayerPolishMeter(c, 96, 3, ratio, ui.Hex("#FF2D55"))
		}, 200, 60)
		if tt.Image() == nil {
			t.Fatalf("meter ratio %v rendered no image", ratio)
		}
	}
}

func TestPlayerPolishMeterFlexRendersInCapsule(t *testing.T) {
	// The 640 px EPG capsule layout: prev button, flexible meter, next button.
	// The flexible meter must not force the row wider than the window.
	render := func(ratio float64) {
		var handle *ui.Element
		tt := ui.NewTester(func(c *ui.Context) {
			ui.Row(c).Width(640).AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, "prev").Shrink(0)
				handle = renderPlayerPolishMeterFlex(c, ratio)
				ui.Text(c, "next").Shrink(0)
			})
		}, 640, 60)
		img := tt.Image() // forces the build pass, which sets handle
		if handle == nil {
			t.Fatalf("renderPlayerPolishMeterFlex(%v) returned nil", ratio)
		}
		if img == nil {
			t.Fatalf("renderPlayerPolishMeterFlex(%v) rendered no image", ratio)
		}
	}
	for _, ratio := range []float64{-1, 0, 0.001, 0.5, 1, 2, math.NaN()} {
		render(ratio)
	}
}

func TestLiveCapsuleEPGProgress(t *testing.T) {
	start := polishTestTime
	stop := start.Add(59 * time.Minute)
	prog := &epg.Programme{Title: "新闻联播", Start: start, Stop: stop}

	title, progress, remaining, ok := liveCapsuleEPGProgress(prog, start.Add(31*time.Minute))
	if !ok || title != "新闻联播" {
		t.Fatalf("progress = (%q, %v, %q, %v)", title, progress, remaining, ok)
	}
	polishTestNear(t, "EPG progress", progress, 31.0/59.0, 1e-6)
	if remaining != "剩 28 分钟" {
		t.Fatalf("remaining = %q, want %q", remaining, "剩 28 分钟")
	}

	// Beginning, exact end and beyond.
	if _, progress, remaining, _ := liveCapsuleEPGProgress(prog, start); progress != 0 || remaining != "剩 59 分钟" {
		t.Fatalf("at start = (%v, %q), want (0, 剩 59 分钟)", progress, remaining)
	}
	if _, progress, remaining, _ := liveCapsuleEPGProgress(prog, stop); progress != 1 || remaining != "已结束" {
		t.Fatalf("at stop = (%v, %q), want (1, 已结束)", progress, remaining)
	}
	if _, progress, remaining, _ := liveCapsuleEPGProgress(prog, stop.Add(10*time.Minute)); progress != 1 || remaining != "已结束" {
		t.Fatalf("after stop = (%v, %q), want (1, 已结束)", progress, remaining)
	}

	// Before the programme starts the pill says "up next" instead of claiming
	// time is already running down.
	if _, progress, remaining, _ := liveCapsuleEPGProgress(prog, start.Add(-time.Minute)); progress != 0 || remaining != "即将播放" {
		t.Fatalf("before start = (%v, %q), want (0, 即将播放)", progress, remaining)
	}

	// Multi-hour remaining labels.
	long := &epg.Programme{Title: "春节联欢晚会", Start: start, Stop: start.Add(3 * time.Hour)}
	if _, _, remaining, _ := liveCapsuleEPGProgress(long, start.Add(30*time.Minute)); remaining != "剩 2 小时 30 分钟" {
		t.Fatalf("long remaining = %q, want %q", remaining, "剩 2 小时 30 分钟")
	}
	hour := &epg.Programme{Title: "午间新闻", Start: start, Stop: start.Add(2 * time.Hour)}
	if _, _, remaining, _ := liveCapsuleEPGProgress(hour, start.Add(30*time.Minute)); remaining != "剩 1 小时 30 分钟" {
		t.Fatalf("hour remaining = %q, want %q", remaining, "剩 1 小时 30 分钟")
	}

	// Sub-minute rounding never shows zero minutes.
	if _, _, remaining, _ := liveCapsuleEPGProgress(prog, stop.Add(-30*time.Second)); remaining != "剩 1 分钟" {
		t.Fatalf("sub-minute remaining = %q, want %q", remaining, "剩 1 分钟")
	}
}

func TestLiveCapsuleEPGProgressEdgeCases(t *testing.T) {
	if _, _, _, ok := liveCapsuleEPGProgress(nil, polishTestTime); ok {
		t.Fatal("nil programme must not be ok")
	}
	empty := &epg.Programme{Start: polishTestTime, Stop: polishTestTime.Add(time.Hour)}
	if _, _, _, ok := liveCapsuleEPGProgress(empty, polishTestTime); ok {
		t.Fatal("empty title must not be ok")
	}
	space := &epg.Programme{Title: "   ", Start: polishTestTime, Stop: polishTestTime.Add(time.Hour)}
	if _, _, _, ok := liveCapsuleEPGProgress(space, polishTestTime); ok {
		t.Fatal("whitespace title must not be ok")
	}

	// A title without a usable window still shows the title.
	noWindow := &epg.Programme{Title: "未定档节目"}
	title, progress, remaining, ok := liveCapsuleEPGProgress(noWindow, polishTestTime)
	if !ok || title != "未定档节目" || progress != 0 || remaining != "" {
		t.Fatalf("no-window programme = (%q, %v, %q, %v)", title, progress, remaining, ok)
	}
	badWindow := &epg.Programme{Title: "倒置节目", Start: polishTestTime, Stop: polishTestTime}
	if title, progress, remaining, ok := liveCapsuleEPGProgress(badWindow, polishTestTime); !ok || title != "倒置节目" || progress != 0 || remaining != "" {
		t.Fatalf("bad-window programme = (%q, %v, %q, %v)", title, progress, remaining, ok)
	}

	// Clock range helper.
	got := formatEPGClockRange(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC), time.Date(2026, 11, 29, 13, 0, 0, 0, time.UTC))
	if got != "12:00-13:00" {
		t.Fatalf("formatEPGClockRange = %q, want %q", got, "12:00-13:00")
	}
	if formatEPGClockRange(time.Time{}, time.Now()) != "" {
		t.Fatal("zero start must yield an empty range")
	}
}

func TestLiveCapsuleEPGProgressLocalized(t *testing.T) {
	start := polishTestTime
	prog := &epg.Programme{Title: "News", Start: start, Stop: start.Add(59 * time.Minute)}
	tr := func(s string) string {
		switch s {
		case "剩 %d 分钟":
			return "left %d min"
		case "即将播放":
			return "Up next"
		}
		return s
	}
	_, _, remaining, ok := liveCapsuleEPGProgressLocalized(prog, start.Add(31*time.Minute), tr)
	if !ok || remaining != "left 28 min" {
		t.Fatalf("localized remaining = %q, ok=%v", remaining, ok)
	}
	if _, _, remaining, _ := liveCapsuleEPGProgressLocalized(prog, start.Add(time.Hour), tr); remaining != "已结束" {
		t.Fatalf("localized ended = %q", remaining)
	}
	// A programme that has not started yet reads "Up next", never "left N min".
	if _, progress, remaining, _ := liveCapsuleEPGProgressLocalized(prog, start.Add(-time.Minute), tr); progress != 0 || remaining != "Up next" {
		t.Fatalf("localized before start = (%v, %q), want (0, Up next)", progress, remaining)
	}
	// A nil translator still yields the Simplified Chinese base label.
	if _, _, remaining, _ := liveCapsuleEPGProgressLocalized(prog, start.Add(-time.Minute), nil); remaining != "即将播放" {
		t.Fatalf("nil-tr before start = %q, want 即将播放", remaining)
	}
}

func TestWheelVolumeDeltaClampingAndUnmute(t *testing.T) {
	cases := []struct {
		name      string
		vol       float64
		muted     bool
		deltaY    float32
		wantVol   float64
		wantMuted bool
		wantChg   bool
	}{
		// Wheel up (negative dy) raises the volume by one 5% notch.
		{"wheel up", 0.50, false, -40, 0.55, false, true},
		{"wheel down", 0.50, false, 40, 0.45, false, true},
		{"two notches up", 0.50, false, -80, 0.60, false, true},
		// 0.5 + 2.5% = 0.525, quantized half away from zero to 0.53.
		{"half notch up", 0.50, false, -20, 0.53, false, true},
		{"clamp high", 0.98, false, -40, 1.00, false, true},
		{"at max", 1.00, false, -40, 1.00, false, false},
		{"clamp low", 0.02, false, 40, 0.00, false, true},
		{"at min", 0.00, false, 40, 0.00, false, false},
		// Only wheel-up can unmute.
		{"unmute up", 0.50, true, -40, 0.55, false, true},
		{"stay muted down", 0.50, true, 40, 0.45, true, true},
		{"unmute from zero", 0.00, true, -40, 0.05, false, true},
		{"muted at zero wheel down", 0.00, true, 40, 0.00, true, false},
		// Deadzone.
		{"deadzone zero", 0.50, false, 0, 0.50, false, false},
		{"deadzone tiny", 0.50, false, 1, 0.50, false, false},
		{"deadzone negative", 0.50, false, -2, 0.50, false, false},
		{"deadzone nan", 0.50, false, float32(math.NaN()), 0.50, false, false},
		// Out-of-range input is normalized even when the wheel is inside the deadzone.
		{"normalize high", 1.40, false, 0, 1.00, false, false},
		{"normalize low", -0.20, false, 0, 0.00, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vol, muted, changed := applyWheelVolumeDelta(tc.vol, tc.muted, tc.deltaY)
			polishTestNear(t, "volume", vol, tc.wantVol, 1e-9)
			if muted != tc.wantMuted || changed != tc.wantChg {
				t.Fatalf("applyWheelVolumeDelta(%v, %v, %v) = (%v, %v, %v), want (%v, %v, %v)",
					tc.vol, tc.muted, tc.deltaY, vol, muted, changed, tc.wantVol, tc.wantMuted, tc.wantChg)
			}
		})
	}
}

func TestWheelVolumeAccumulatorStaysMutedWhenVolumeDrops(t *testing.T) {
	var wheel playerWheelVolumeAccumulator
	vol, muted, changed := wheel.Apply(polishTestTime, 0.7, true, 40)
	if vol != 0.65 || !muted || !changed {
		t.Fatalf("wheel-down = (%v, %t, %t), want (0.65, true, true)", vol, muted, changed)
	}
	vol, muted, changed = wheel.Apply(polishTestTime.Add(time.Millisecond), vol, muted, -40)
	if vol != 0.7 || muted || !changed {
		t.Fatalf("wheel-up = (%v, %t, %t), want (0.7, false, true)", vol, muted, changed)
	}
}

func TestGestureOSDRepaintsOnlyDuringFades(t *testing.T) {
	var osd playerGestureOSD
	builds := 0
	view := ui.NewTester(func(c *ui.Context) {
		builds++
		renderPlayerGestureOSD(c, 24, &osd, c.Now())
	}, 480, 280)
	osd.ShowMute(view.Now(), true, polishTestIdentity)
	view.Frame()

	beforeFadeIn := builds
	view.Advance(playerGestureOSDFadeIn)
	if builds <= beforeFadeIn {
		t.Fatal("no repaint during fade-in")
	}
	atPlateau := builds
	plateau := playerGestureOSDDuration - playerGestureOSDFadeOut - playerGestureOSDFadeIn
	view.Advance(plateau - time.Millisecond)
	if builds != atPlateau {
		t.Fatalf("plateau requested %d redraws before fade-out", builds-atPlateau)
	}
	view.Advance(time.Millisecond)
	if builds != atPlateau+1 {
		t.Fatalf("fade-out start requested %d redraws, want 1", builds-atPlateau)
	}
	view.Advance(playerGestureOSDFadeOut)
	if builds <= atPlateau+1 {
		t.Fatal("no repaint during fade-out")
	}
	if _, ok := view.Find("静音"); ok {
		t.Fatal("gesture OSD still visible after expiry")
	}
	afterExpiry := builds
	view.Advance(playerGestureOSDDuration)
	if builds != afterExpiry {
		t.Fatal("expired OSD still requested redraws")
	}
}

func TestGestureOSDLifecycle(t *testing.T) {
	var osd playerGestureOSD
	osd.ShowVolume(polishTestTime, 0.75, false, polishTestIdentity)

	if !osd.Active(polishTestTime) || !osd.Active(polishTestTime.Add(1099*time.Millisecond)) {
		t.Fatal("OSD should be active for its full 1.1s lifetime")
	}
	if osd.Active(polishTestTime.Add(playerGestureOSDDuration)) {
		t.Fatal("OSD must expire at 1.1s")
	}
	if osd.Active(polishTestTime.Add(2 * time.Second)) {
		t.Fatal("OSD must stay expired")
	}

	if op := osd.Opacity(polishTestTime); op != 0 {
		t.Fatalf("opacity at show time = %v, want 0 (fade-in starts)", op)
	}
	polishTestNear(t, "fade-in midpoint", float64(osd.Opacity(polishTestTime.Add(60*time.Millisecond))), 0.875, 1e-6)
	if op := osd.Opacity(polishTestTime.Add(playerGestureOSDFadeIn)); op != 1 {
		t.Fatalf("opacity after fade-in = %v, want 1", op)
	}
	if op := osd.Opacity(polishTestTime.Add(900 * time.Millisecond)); op != 1 {
		t.Fatalf("steady opacity = %v, want 1", op)
	}
	// 100 ms before expiry is halfway through the 200 ms fade-out.
	polishTestNear(t, "fade-out midpoint", float64(osd.Opacity(polishTestTime.Add(1000*time.Millisecond))), 0.5, 1e-6)
	if op := osd.Opacity(polishTestTime.Add(playerGestureOSDDuration)); op != 0 {
		t.Fatalf("expired opacity = %v, want 0", op)
	}

	// A new gesture refreshes the lifetime instead of letting it expire.
	osd.ShowVolume(polishTestTime.Add(800*time.Millisecond), 0.6, false, polishTestIdentity)
	if !osd.Active(polishTestTime.Add(1500 * time.Millisecond)) {
		t.Fatal("refreshed OSD should still be active")
	}
	if osd.Active(polishTestTime.Add(1900 * time.Millisecond)) {
		t.Fatal("refreshed OSD should expire 1.1s after the last change")
	}
}

func TestGestureOSDKindAndLabels(t *testing.T) {
	var osd playerGestureOSD

	osd.ShowVolume(polishTestTime, 0.75, false, polishTestIdentity)
	if osd.kind != playerGestureOSDVolume || osd.label != "音量 75%" || osd.progress != 0.75 {
		t.Fatalf("volume OSD = %+v", osd)
	}

	osd.ShowVolume(polishTestTime, 0.75, true, polishTestIdentity)
	if osd.kind != playerGestureOSDMute || osd.label != "静音" || osd.progress != 0 {
		t.Fatalf("muted volume OSD = %+v", osd)
	}

	osd.ShowMute(polishTestTime, false, polishTestIdentity)
	if osd.kind != playerGestureOSDMute || osd.label != "取消静音" {
		t.Fatalf("unmute OSD = %+v", osd)
	}

	osd.ShowSpeed(polishTestTime, 1.5, polishTestIdentity)
	if osd.kind != playerGestureOSDSpeed || osd.label != "播放速度 1.5x" {
		t.Fatalf("speed OSD = %+v", osd)
	}

	osd.ShowAudioDelay(polishTestTime, 100, polishTestIdentity)
	if osd.kind != playerGestureOSDAudioDelay || osd.label != "音画偏移 +100ms" {
		t.Fatalf("audio-delay OSD = %+v", osd)
	}

	if got := playerSpeedOSDLabel(polishTestIdentity, 2); got != "播放速度 2.0x" {
		t.Fatalf("integral rate label = %q", got)
	}
	if got := playerSpeedOSDLabel(polishTestIdentity, 1.25); got != "播放速度 1.25x" {
		t.Fatalf("quarter rate label = %q", got)
	}
	if got := playerAudioDelayOSDLabel(polishTestIdentity, -50); got != "音画偏移 -50ms" {
		t.Fatalf("negative delay label = %q", got)
	}
	if got := playerAudioDelayOSDLabel(polishTestIdentity, 0); got != "音画偏移 0ms" {
		t.Fatalf("zero delay label = %q", got)
	}
	if got := playerVolumeOSDLabel(polishTestIdentity, 1, false); got != "音量 100%" {
		t.Fatalf("full volume label = %q", got)
	}
	if got := playerVolumeOSDLabel(polishTestIdentity, 0, false); got != "静音" {
		t.Fatalf("zero volume label = %q", got)
	}
}

func TestGestureOSDRender(t *testing.T) {
	var osd playerGestureOSD
	osd.ShowVolume(polishTestTime, 0.75, false, polishTestIdentity)

	tt := ui.NewTester(func(c *ui.Context) {
		renderPlayerGestureOSD(c, 24, &osd, polishTestTime.Add(200*time.Millisecond))
	}, 480, 220)
	if !tt.HasText("音量 75%") {
		t.Fatalf("gesture OSD missing volume label; texts=%q", tt.Texts())
	}

	expired := ui.NewTester(func(c *ui.Context) {
		renderPlayerGestureOSD(c, 24, &osd, polishTestTime.Add(2*time.Second))
	}, 480, 220)
	if expired.HasText("音量 75%") {
		t.Fatalf("expired gesture OSD must not paint; texts=%q", expired.Texts())
	}

	muted := playerGestureOSD{}
	muted.ShowMute(polishTestTime, true, polishTestIdentity)
	ttMute := ui.NewTester(func(c *ui.Context) {
		renderPlayerGestureOSD(c, 24, &muted, polishTestTime.Add(200*time.Millisecond))
	}, 480, 220)
	if !ttMute.HasText("静音") {
		t.Fatalf("mute OSD missing label; texts=%q", ttMute.Texts())
	}

	// A nil OSD is a cheap no-op.
	ui.NewTester(func(c *ui.Context) {
		renderPlayerGestureOSD(c, 24, nil, polishTestTime)
	}, 480, 220)
}

func TestSeekHoverTimestamp(t *testing.T) {
	const left, width = float32(100), float32(200)

	pos, label, ratio, ok := seekHoverTimestamp(200, left, width, 10*time.Minute)
	if !ok {
		t.Fatal("center hover should be valid")
	}
	polishTestNear(t, "center ratio", float64(ratio), 0.5, 1e-6)
	if pos != 5*time.Minute || label != "05:00" {
		t.Fatalf("center hover = (%v, %q), want (5m, 05:00)", pos, label)
	}

	// Left edge, three-quarter point and right edge.
	if pos, label, _, ok := seekHoverTimestamp(left, left, width, 10*time.Minute); !ok || pos != 0 || label != "00:00" {
		t.Fatalf("left edge = (%v, %q, %v)", pos, label, ok)
	}
	if pos, label, ratio, ok := seekHoverTimestamp(250, left, width, 10*time.Minute); !ok || pos != 7*time.Minute+30*time.Second || label != "07:30" || ratio != 0.75 {
		t.Fatalf("three-quarter hover = (%v, %q, %v, %v)", pos, label, ratio, ok)
	}
	if pos, label, ratio, ok := seekHoverTimestamp(left+width, left, width, 10*time.Minute); !ok || pos != 10*time.Minute || label != "10:00" || ratio != 1 {
		t.Fatalf("right edge = (%v, %q, %v, %v)", pos, label, ratio, ok)
	}

	// HH:MM:SS formatting past one hour.
	if pos, label, _, ok := seekHoverTimestamp(200, left, width, 2*time.Hour); !ok || pos != time.Hour || label != "1:00:00" {
		t.Fatalf("long duration = (%v, %q, %v), want (1h, 1:00:00, true)", pos, label, ok)
	}
	if _, label, _, ok := seekHoverTimestamp(left+width, left, width, time.Hour+time.Minute+time.Second); !ok || label != "1:01:01" {
		t.Fatalf("odd duration label = %q, ok=%v", label, ok)
	}
}

func TestSeekHoverTimestampInvalid(t *testing.T) {
	const left, width = float32(100), float32(200)
	cases := []struct {
		name     string
		x, l, w  float32
		duration time.Duration
	}{
		{"zero width", 150, left, 0, time.Minute},
		{"negative width", 150, left, -10, time.Minute},
		{"zero duration", 150, left, width, 0},
		{"negative duration", 150, left, width, -time.Minute},
		{"left of bar", 99, left, width, time.Minute},
		{"right of bar", 301, left, width, time.Minute},
		{"nan x", float32(math.NaN()), left, width, time.Minute},
		{"nan left", 150, float32(math.NaN()), width, time.Minute},
		{"nan width", 150, left, float32(math.NaN()), time.Minute},
		{"inf x", float32(math.Inf(1)), left, width, time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pos, label, ratio, ok := seekHoverTimestamp(tc.x, tc.l, tc.w, tc.duration)
			if ok || pos != 0 || label != "" || ratio != 0 {
				t.Fatalf("seekHoverTimestamp(%v, %v, %v, %v) = (%v, %q, %v, %v), want zero values",
					tc.x, tc.l, tc.w, tc.duration, pos, label, ratio, ok)
			}
		})
	}
}

func TestSeekHoverTimestampSecondsRound(t *testing.T) {
	// 10 minutes across 3 equal thirds: 01/3 is 3m20s, 2/3 is 6m40s.
	if _, label, _, ok := seekHoverTimestamp(100+200.0/3, 100, 200, 10*time.Minute); !ok || label != "03:20" {
		t.Fatalf("one-third label = %q, ok=%v", label, ok)
	}
	if _, label, _, ok := seekHoverTimestamp(100+400.0/3, 100, 200, 10*time.Minute); !ok || label != "06:40" {
		t.Fatalf("two-thirds label = %q, ok=%v", label, ok)
	}
}

func TestPlayerPolishSeekHoverTooltipRender(t *testing.T) {
	tt := ui.NewTester(func(c *ui.Context) {
		renderSeekHoverTooltip(c, 120, "01:30")
	}, 400, 200)
	if !tt.HasText("01:30") {
		t.Fatalf("seek tooltip missing label; texts=%q", tt.Texts())
	}

	empty := ui.NewTester(func(c *ui.Context) {
		renderSeekHoverTooltip(c, 120, "   ")
	}, 400, 200)
	if empty.HasText("01:30") {
		t.Fatalf("empty tooltip should paint nothing; texts=%q", empty.Texts())
	}
}

func TestPlayerPolishSubtitleOffsetAndSleepTimerOSD(t *testing.T) {
	for _, tc := range []struct {
		ms   int
		want string
	}{
		{0, "0s"},
		{100, "+0.1s"},
		{500, "+0.5s"},
		{-100, "-0.1s"},
		{-500, "-0.5s"},
		{30000, "+30.0s"},
		{-30000, "-30.0s"},
	} {
		if got := formatPlayerSubOffsetSeconds(tc.ms); got != tc.want {
			t.Fatalf("formatPlayerSubOffsetSeconds(%d) = %q, want %q", tc.ms, got, tc.want)
		}
	}

	if got := playerSubtitleOffsetOSDLabel(polishTestIdentity, 500); got != "字幕偏移 +0.5s" {
		t.Fatalf("offset +500 label = %q, want %q", got, "字幕偏移 +0.5s")
	}
	if got := playerSubtitleOffsetOSDLabel(polishTestIdentity, -100); got != "字幕偏移 -0.1s" {
		t.Fatalf("offset -100 label = %q, want %q", got, "字幕偏移 -0.1s")
	}
	if got := playerSubtitleOffsetOSDLabel(polishTestIdentity, 0); got != "字幕偏移已重置" {
		t.Fatalf("offset 0 label = %q, want %q", got, "字幕偏移已重置")
	}

	var osd playerGestureOSD
	osd.ShowSubtitleOffset(polishTestTime, 500, polishTestIdentity)
	if osd.kind != playerGestureOSDSubtitleOffset || osd.label != "字幕偏移 +0.5s" {
		t.Fatalf("ShowSubtitleOffset = (%v, %q)", osd.kind, osd.label)
	}
	tt := ui.NewTester(func(c *ui.Context) {
		renderPlayerGestureOSD(c, 32, &osd, polishTestTime.Add(playerGestureOSDFadeIn))
	}, 640, 360)
	if !tt.HasText("字幕偏移 +0.5s") {
		t.Fatalf("subtitle offset OSD did not render; texts=%q", tt.Texts())
	}

	osd.ShowSleepTimer(polishTestTime, "定时关闭 15 分钟")
	if osd.kind != playerGestureOSDSleepTimer || osd.label != "定时关闭 15 分钟" {
		t.Fatalf("ShowSleepTimer = (%v, %q)", osd.kind, osd.label)
	}
	tt2 := ui.NewTester(func(c *ui.Context) {
		renderPlayerGestureOSD(c, 32, &osd, polishTestTime.Add(playerGestureOSDFadeIn))
	}, 640, 360)
	if !tt2.HasText("定时关闭 15 分钟") {
		t.Fatalf("sleep timer OSD did not render; texts=%q", tt2.Texts())
	}

	for _, tc := range []struct {
		rem  time.Duration
		want string
	}{
		{-time.Second, "00:00"},
		{0, "00:00"},
		{300 * time.Millisecond, "00:01"},
		{14*time.Minute + 31*time.Second + 200*time.Millisecond, "14:32"},
		{90 * time.Minute, "1:30:00"},
	} {
		if got := formatPlayerSleepCountdown(tc.rem); got != tc.want {
			t.Fatalf("formatPlayerSleepCountdown(%v) = %q, want %q", tc.rem, got, tc.want)
		}
	}
}
