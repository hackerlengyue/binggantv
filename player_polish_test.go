package main

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/source"
	"binggantv/internal/subtitle"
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

func TestStripStreamURLTokensRedactsCredentialForms(t *testing.T) {
	line := "Opening 'http://alice:s3cret@example.com:8080/live/alice/s3cret/1.ts?token=abc123' failed; Authorization: Bearer xyz.def; password=hunter2"
	got := stripStreamURLTokens(line)
	for _, secret := range []string{"alice", "s3cret", "abc123", "xyz.def", "hunter2"} {
		if strings.Contains(got, secret) {
			t.Fatalf("stripStreamURLTokens leaked %q in %q", secret, got)
		}
	}
	if !strings.Contains(got, "http://example.com:8080") {
		t.Fatalf("stripStreamURLTokens dropped the public origin: %q", got)
	}

	got = stripStreamURLTokens("login alice:s3cret@example.com failed")
	if strings.Contains(got, "alice") || strings.Contains(got, "s3cret") {
		t.Fatalf("stripStreamURLTokens leaked bare userinfo: %q", got)
	}
	if !strings.Contains(got, "example.com") {
		t.Fatalf("stripStreamURLTokens dropped the host: %q", got)
	}
}

func TestNativeHLSProbeDestinationAndRelayOriginPolicy(t *testing.T) {
	// 1. App-owned loopback relay must stay pinned to its own origin (variants/redirects off-origin rejected).
	var offOriginHits atomic.Int32
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offOriginHits.Add(1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n")
	}))
	t.Cleanup(otherSrv.Close)

	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/escape-variant.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\n"+otherSrv.URL+"/var.m3u8\n")
		case "/escape-redirect.m3u8":
			http.Redirect(w, r, otherSrv.URL+"/live.m3u8", http.StatusFound)
		case "/same-origin.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\n/media.m3u8\n")
		case "/media.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n")
		}
	}))
	t.Cleanup(relaySrv.Close)

	for _, path := range []string{"/escape-variant.m3u8", "/escape-redirect.m3u8"} {
		probe := nativeHLSProbe{client: relaySrv.Client(), url: relaySrv.URL + path, ownedRelay: true}
		if probe.isLive(t.Context()) {
			t.Fatalf("ownedRelay probe unexpectedly succeeded for off-origin %s", path)
		}
	}
	if offOriginHits.Load() != 0 {
		t.Fatalf("ownedRelay probe contacted off-origin server %d times", offOriginHits.Load())
	}
	okProbe := nativeHLSProbe{client: relaySrv.Client(), url: relaySrv.URL + "/same-origin.m3u8", ownedRelay: true}
	if !okProbe.isLive(t.Context()) {
		t.Fatal("ownedRelay probe rejected legitimate same-origin variant")
	}

	// 2. Public entry must block restricted redirects, restricted master variants, and metadata entries.
	var restrictedHits atomic.Int32
	rtClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() != "public.example.com" {
				restrictedHits.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
					Body:       io.NopCloser(strings.NewReader("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n")),
					Request:    req,
				}, nil
			}
			switch req.URL.Path {
			case "/redirect-loopback.m3u8":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"http://127.0.0.1:8080/live.m3u8"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			case "/variant-lan.m3u8":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
					Body:       io.NopCloser(strings.NewReader("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=500000\nhttp://192.168.1.50/var.m3u8\n")),
					Request:    req,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}
		}),
	}
	for _, u := range []string{
		"https://public.example.com/redirect-loopback.m3u8",
		"https://public.example.com/variant-lan.m3u8",
		"http://169.254.169.254/live.m3u8",
	} {
		p := nativeHLSProbe{client: rtClient, url: u}
		if p.isLive(t.Context()) {
			t.Fatalf("nativeHLSProbe allowed restricted target %q", u)
		}
	}
	if restrictedHits.Load() != 0 {
		t.Fatalf("nativeHLSProbe dialed restricted destination %d times", restrictedHits.Load())
	}
}

func TestCompanionAudioHeaderScopingAndSubtitleTarget(t *testing.T) {
	a := newApp()
	rawHdrs := map[string]string{
		"Authorization": "Bearer video-secret",
		"Cookie":        "sid=video-cookie",
		"Connection":    "X-Hop",
		"X-Hop":         "hop-secret",
		"Accept":        "*/*",
	}
	ch := model.Channel{
		model.KeyName:         "Fusion",
		model.KeyURL:          "https://video.example.com/v.m3u8",
		model.KeyIsFusion:     "1",
		model.KeyFusionVideo:  "https://video.example.com/v.m3u8",
		model.KeyFusionAudio:  "https://audio.other.example/a.m3u8",
		model.KeyHTTPReferrer: "https://video.example.com/watch",
		model.KeyHTTPHeader:   "Authorization: Bearer video-secret\nCookie: sid=video-cookie",
	}

	// Cross-origin companion audio must strip credentials, nominated headers, and Referer.
	videoOpts := player.StreamOptions{URL: ch[model.KeyFusionVideo], Referer: "https://video.example.com/watch", Headers: rawHdrs}
	aOpts := a.companionAudioStreamOptions(videoOpts, nil, nil, ch, ch[model.KeyFusionAudio], false, 0, false, "https://video.example.com/watch", rawHdrs)
	if aOpts.Referer != "" {
		t.Fatalf("cross-origin companion audio kept Referer %q", aOpts.Referer)
	}
	for _, stripped := range []string{"Authorization", "Cookie", "X-Hop", "Connection"} {
		if got := aOpts.Headers[stripped]; got != "" {
			t.Fatalf("cross-origin companion audio leaked %s=%q", stripped, got)
		}
	}

	// Same-origin companion audio retains headers and Referer.
	sameAudio := "https://video.example.com/a.m3u8"
	sameOpts := a.companionAudioStreamOptions(videoOpts, nil, nil, ch, sameAudio, false, 0, false, "https://video.example.com/watch", rawHdrs)
	if sameOpts.Referer != "https://video.example.com/watch" || sameOpts.Headers["Authorization"] != "Bearer video-secret" {
		t.Fatalf("same-origin companion audio dropped credentials/referer: ref=%q hdrs=%v", sameOpts.Referer, sameOpts.Headers)
	}

	// currentSubtitleStreamTarget for ASR on cross-origin FusionSync strips video credentials/Referer.
	a.player.channel = ch
	target, _, subHdrs, _, _ := a.currentSubtitleStreamTarget(ch[model.KeyFusionVideo], true)
	if target != ch[model.KeyFusionAudio] {
		t.Fatalf("currentSubtitleStreamTarget = %q, want %q", target, ch[model.KeyFusionAudio])
	}
	for _, stripped := range []string{"Authorization", "Cookie", "Referer"} {
		if got := subHdrs[stripped]; got != "" {
			t.Fatalf("currentSubtitleStreamTarget leaked %s=%q to cross-origin companion audio", stripped, got)
		}
	}
}

func TestScopePlaybackHeadersForTargetNonHTTPAndCrossOrigin(t *testing.T) {
	a := newApp()
	cfg := &model.Config{
		ID:        "xt1",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "https://portal.example.com:8443/player_api.php",
	}
	ch := model.Channel{
		model.KeyName:         "Xtream",
		model.KeyXtreamServer: cfg.RemoteURL,
	}
	hdrs := map[string]string{
		"Authorization": "Bearer portal-secret",
		"Cookie":        "sid=portal",
		"Accept":        "*/*",
	}
	ref := "https://portal.example.com:8443/index"

	// Empty target skips stripping.
	gotRef, gotHdrs := a.scopePlaybackHeadersForTarget(cfg, ch, "   ", ref, hdrs)
	if gotRef != ref || gotHdrs["Authorization"] != "Bearer portal-secret" {
		t.Fatalf("empty target stripped headers: ref=%q hdrs=%v", gotRef, gotHdrs)
	}

	// Positive origin match keeps credentials and Referer.
	gotRef, gotHdrs = a.scopePlaybackHeadersForTarget(cfg, ch, "https://portal.example.com:8443/live/u/p/1.ts", ref, hdrs)
	if gotRef != ref || gotHdrs["Authorization"] != "Bearer portal-secret" {
		t.Fatalf("same-origin target stripped headers: ref=%q hdrs=%v", gotRef, gotHdrs)
	}

	// Cross-origin HTTP and non-HTTP schemes must strip credentials and Referer.
	for _, target := range []string{
		"https://cdn.other.example/live/1.ts",
		"rtsp://portal.example.com:8443/live/1",
		"rtmp://portal.example.com/live/1",
		"file:///tmp/video.mp4",
		"://bad-url",
	} {
		gotRef, gotHdrs = a.scopePlaybackHeadersForTarget(cfg, ch, target, ref, hdrs)
		if gotRef != "" || gotHdrs["Authorization"] != "" || gotHdrs["Cookie"] != "" {
			t.Fatalf("target %q retained portal credentials/referer: ref=%q hdrs=%v", target, gotRef, gotHdrs)
		}
	}
}

func TestResolveDLNANextPreloadStalkerLocalAndVOD(t *testing.T) {
	a := newApp()
	stalkerCfg := &model.Config{
		ID:        "stk-1",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal.example.com/c/",
		Password:  "00:1A:79:11:22:33",
	}
	a.setConfigs([]*model.Config{stalkerCfg})

	localFile := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(localFile, []byte("mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	localFileURL := "file://" + filepath.ToSlash(localFile)

	stalkerCmdOnly := model.Channel{
		model.KeyName:       "Stalker Cmd Only",
		model.KeyURL:        "",
		model.KeyStalkerCmd: "ffrt http://portal.example.com/ch/1",
	}
	trustedLocalCh := model.Channel{
		model.KeyName: "Local Clip",
		model.KeyURL:  localFileURL,
	}
	untrustedLocalCh := model.Channel{
		model.KeyName: "Untrusted Local",
		model.KeyURL:  localFileURL,
	}
	vodCh := model.Channel{
		model.KeyName:      "Network VOD",
		model.KeyURL:       "https://cdn.example.com/movie.mp4",
		model.KeyMediaMode: "vod",
	}

	a.player.playlist = []model.Channel{stalkerCmdOnly, trustedLocalCh, untrustedLocalCh, vodCh}
	a.player.playlistConfigIDs = []string{stalkerCfg.ID, "", "", ""}
	a.playerExtra().playlistTrustedLocal = []bool{false, true, false, false}

	// 1. Command-only Stalker channel accepted with needStalkerResolve.
	tStk, err := a.resolveDLNANextPreload(0)
	if err != nil {
		t.Fatalf("resolveDLNANextPreload(stalker cmd-only): %v", err)
	}
	if !tStk.needStalkerResolve || tStk.stalkerCmd != stalkerCmdOnly[model.KeyStalkerCmd] {
		t.Fatalf("stalker preload missing resolve params: %+v", tStk)
	}

	// 2. Trusted local file propagates AllowLocalFile, IsFinite, and requiresRelay.
	tLoc, err := a.resolveDLNANextPreload(1)
	if err != nil {
		t.Fatalf("resolveDLNANextPreload(trusted local): %v", err)
	}
	if !tLoc.relayOptions.AllowLocalFile || !tLoc.relayOptions.IsFinite || !tLoc.requiresRelay {
		t.Fatalf("trusted local preload options = (allowLocal=%v isFinite=%v reqRelay=%v), want all true",
			tLoc.relayOptions.AllowLocalFile, tLoc.relayOptions.IsFinite, tLoc.requiresRelay)
	}

	// 3. Untrusted local file rejected.
	if _, err := a.resolveDLNANextPreload(2); err == nil {
		t.Fatal("untrusted local file preload succeeded, want error")
	}

	// 4. Network VOD sets IsFinite.
	tVOD, err := a.resolveDLNANextPreload(3)
	if err != nil {
		t.Fatalf("resolveDLNANextPreload(vod): %v", err)
	}
	if !tVOD.relayOptions.IsFinite || tVOD.relayOptions.AllowLocalFile {
		t.Fatalf("vod preload options = (isFinite=%v allowLocal=%v), want (true, false)",
			tVOD.relayOptions.IsFinite, tVOD.relayOptions.AllowLocalFile)
	}
}

func TestExternalSubtitleNoticeIsolatesBiDiPath(t *testing.T) {
	a := newApp()
	a.settings.language = "العربية"
	a.player.loadReqID = 1
	a.player.sidecarImportSeq = 1
	a.dispatchFn = func(fn func()) { fn() }

	srtPath := filepath.Join(t.TempDir(), "episode_01.srt")
	srtContent := "1\n00:00:01,000 --> 00:00:03,000\nHello world\n"
	if err := os.WriteFile(srtPath, []byte(srtContent), 0o600); err != nil {
		t.Fatal(err)
	}
	a.loadSidecarSubtitleFile(context.Background(), srtPath, 1, 1)
	wantIsolated := i18n.IsolateDisplayPath("episode_01.srt")
	if len(a.pendingToasts) == 0 || !strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, wantIsolated) {
		t.Fatalf("external subtitle notice %+v did not isolate basename with %q", a.pendingToasts, wantIsolated)
	}
}

func TestBrowserHandoffMixedOriginFusionDialGuard(t *testing.T) {
	jar := newBrowserPlaybackCookieJar([]mygo.Cookie{{Name: "sid", Value: "1", Domain: "example.com", Path: "/"}})
	base := &http.Client{Transport: &http.Transport{}}
	isWrappedGuarded := func(c *http.Client) bool {
		if c == nil {
			return false
		}
		bt, ok := c.Transport.(*browserHandoffCookieTransport)
		if !ok {
			return false
		}
		return source.IsRestrictedDialGuarded(&http.Client{Transport: bt.base})
	}

	// Case 1: LAN video + public audio -> video unguarded, audio guarded.
	a1 := newApp()
	ch1 := model.Channel{
		model.KeyName:        "LANVideoPublicAudio",
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: "http://192.168.1.50/video.mp4",
		model.KeyFusionAudio: "https://cdn.example.com/audio.m4s",
	}
	a1.setBrowserHandoffCookies(ch1, jar)
	vClient1 := a1.browserHandoffCookieTransportForClientTarget(base, ch1, ch1[model.KeyFusionVideo])
	aClient1 := a1.browserHandoffCookieTransportForClientTarget(base, ch1, ch1[model.KeyFusionAudio])
	if isWrappedGuarded(vClient1) {
		t.Fatal("LAN video leg unexpectedly installed restricted dial guard")
	}
	if !isWrappedGuarded(aClient1) {
		t.Fatal("public audio leg missing restricted dial guard when video is LAN")
	}

	// Case 2: Public video + LAN audio -> video guarded, audio unguarded.
	a2 := newApp()
	ch2 := model.Channel{
		model.KeyName:        "PublicVideoLANAudio",
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: "https://cdn.example.com/video.mp4",
		model.KeyFusionAudio: "http://192.168.1.50/audio.m4s",
	}
	a2.setBrowserHandoffCookies(ch2, jar)
	vClient2 := a2.browserHandoffCookieTransportForClientTarget(base, ch2, ch2[model.KeyFusionVideo])
	aClient2 := a2.browserHandoffCookieTransportForClientTarget(base, ch2, ch2[model.KeyFusionAudio])
	if !isWrappedGuarded(vClient2) {
		t.Fatal("public video leg missing restricted dial guard")
	}
	if isWrappedGuarded(aClient2) {
		t.Fatal("LAN audio leg unexpectedly blocked by video leg's restricted dial guard")
	}
}

func TestNativeProxyPolicyHonorsExplicitGOOSAndLinuxRelay(t *testing.T) {
	httpURL := "http://stream.example.com/live.m3u8"
	loopbackFake := "http://127.0.0.1:9999/hls/unowned.m3u8"

	// Linux libmpv routes non-owned HTTP(S) and unowned loopback relay-shaped URLs through native proxy.
	if !nativeProxyPolicyNeedsRelay("linux", backendKindLibmpv, player.EngineMPV, httpURL, "", false, nil, false, false) {
		t.Fatal("linux libmpv non-owned HTTP stream should require native proxy relay")
	}
	if !nativeProxyPolicyNeedsRelay("linux", backendKindLibmpv, player.EngineMPV, loopbackFake, "", false, nil, false, false) {
		t.Fatal("linux libmpv unowned loopback /hls/ URL should require native proxy relay")
	}
	if nativeProxyPolicyNeedsRelay("linux", backendKindLibmpv, player.EngineMPV, loopbackFake, "", false, nil, true, false) {
		t.Fatal("linux libmpv owned local relay URL should not double-relay")
	}
	// Explicit darwin goos must NOT inherit host Windows/Linux relay forcing for plain HTTP without proxy policy.
	if nativeProxyPolicyNeedsRelay("darwin", backendKindAppleplayer, player.EngineKSPlayer, httpURL, "", false, nil, false, false) {
		t.Fatal("darwin plain HTTP without proxy policy should stay direct")
	}
	if !nativeProxyPolicyNeedsRelay("darwin", backendKindAppleplayer, player.EngineKSPlayer, httpURL, "", false, nil, false, true) {
		t.Fatal("darwin plain HTTP with system proxy policy should require relay")
	}
	if !nativeProxyPolicyNeedsRelay("windows", backendKindLibmpv, player.EngineMPV, httpURL, "", false, nil, false, false) {
		t.Fatal("windows non-owned HTTP should require native proxy relay")
	}
}

func TestNormalizeWindowsLongLocalPathCollapsesDotsAndSlashes(t *testing.T) {
	// Path whose raw length >= 248 ONLY due to `.` and duplicate separators must NOT receive `\\?\`.
	padded := `C:\media` + strings.Repeat(`\.\`, 90) + `clip.mp4`
	if got := normalizeWindowsLongLocalPath(padded, "windows"); got != padded {
		t.Fatalf("padded short path unexpectedly prefixed: %q", got)
	}

	// Path containing `..` must stay untouched.
	traversal := `C:\` + strings.Repeat(`segment\`, 36) + `..\clip.mp4`
	if got := normalizeWindowsLongLocalPath(traversal, "windows"); got != traversal {
		t.Fatalf("traversal path unexpectedly prefixed: %q", got)
	}

	// Genuinely long path containing `.` and empty segments must collapse them before `\\?\`.
	longBase := strings.Repeat(`dir12345\`, 32)
	longDirty := `C:\` + longBase + `\.\sub\\movie.mp4`
	got := normalizeWindowsLongLocalPath(longDirty, "windows")
	want := `\\?\C:\` + longBase + `sub\movie.mp4`
	if got != want {
		t.Fatalf("normalizeWindowsLongLocalPath = %q, want %q", got, want)
	}
}

type fakeCueTranslatorWithSource struct {
	gotSource string
	gotText   string
}

func (f *fakeCueTranslatorWithSource) TranslateWithSource(_ context.Context, text string, _ []string, _ subtitle.MediaContext, sourceLang string) (string, error) {
	f.gotSource = sourceLang
	f.gotText = text
	return "translated:" + text, nil
}

func TestCueTranslationAutoSourceAndChannelSwitchSync(t *testing.T) {
	a := newApp()
	a.disableVideoOpen = true
	a.settings.asrModelName = "日语"
	a.player.subtitleMode = 1
	a.player.subCues = []subtitle.Cue{{Start: 0, End: 2 * time.Second, Text: "Hola mundo"}}

	// Sidecar/embedded cue mode must never inherit global ASR model language ("ja").
	if got := a.translatorSourceLang(); got != "auto" {
		t.Fatalf("translatorSourceLang with sidecar cues = %q, want auto", got)
	}
	if cfg := a.buildTranslatorConfig(); cfg.SourceLang != "auto" {
		t.Fatalf("buildTranslatorConfig SourceLang = %q, want auto", cfg.SourceLang)
	}

	// translateSubtitleCue supplies "auto" when translator exposes TranslateWithSource.
	fakeTr := &fakeCueTranslatorWithSource{}
	out, err := translateSubtitleCue(context.Background(), fakeTr, "Hola mundo", nil, subtitle.MediaContext{})
	if err != nil || out != "translated:Hola mundo" || fakeTr.gotSource != "auto" {
		t.Fatalf("translateSubtitleCue = (%q, %v, src=%q), want (translated:Hola mundo, nil, src=auto)", out, err, fakeTr.gotSource)
	}

	// Live ASR mode uses channel override or global ASR model language, and channel switch refreshes subTranslator.
	a.player.subCues = nil
	a.settings.subtitleSelection = "自动"
	a.settings.autoRealtimeSubtitle = true
	a.settings.enableSubTranslation = true
	a.player.subtitleMode = 3
	chEn := model.Channel{model.KeyName: "BBC", model.KeyURL: "http://example.com/bbc.m3u8"}
	chJa := model.Channel{model.KeyName: "NHK", model.KeyURL: "http://example.com/nhk.m3u8"}
	a.setChannelASRModel(chEn, "english")
	a.setChannelASRModel(chJa, "japanese")

	prevVer := a.subTranslator.ConfigVersion()
	a.openPlayerChannel("", chEn, []model.Channel{chEn, chJa}, nil, 0, false, nil)
	if a.subTranslator.ConfigVersion() == prevVer {
		t.Fatal("openPlayerChannel did not sync subTranslator on channel switch")
	}
	if got := a.translatorSourceLang(); got != "en" {
		t.Fatalf("live ASR translatorSourceLang on chEn = %q, want en", got)
	}
	verAfterEn := a.subTranslator.ConfigVersion()
	a.openPlayerChannel("", chJa, []model.Channel{chEn, chJa}, nil, 1, false, nil)
	if a.subTranslator.ConfigVersion() == verAfterEn {
		t.Fatal("switching to chJa did not refresh subTranslator")
	}
	if got := a.translatorSourceLang(); got != "ja" {
		t.Fatalf("live ASR translatorSourceLang on chJa = %q, want ja", got)
	}
}

func TestLiveStreamASRPausesAndRestartsOnceOnResume(t *testing.T) {
	a := newApp()
	a.dispatchFn = func(fn func()) { fn() }
	a.player.sessionActive = true
	a.player.subtitleMode = 2
	a.player.channel = model.Channel{model.KeyName: "LiveNews", model.KeyURL: "http://example.com/live.m3u8"}
	a.player.playing = false

	// Live stream must follow transport play/pause state.
	if !a.captionCaptureFollowsTransport() {
		t.Fatal("captionCaptureFollowsTransport = false for live stream, want true")
	}

	// Startup while paused must not spawn live ASR capture.
	a.startCurrentLiveSubtitleSession(0)
	if a.player.subSession != nil || a.player.subASRCancel != nil {
		t.Fatal("startCurrentLiveSubtitleSession started capture while live stream was paused")
	}

	// Simulate active live ASR capture on a native surface, pause, then resume twice.
	surf := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeActive = true
	a.player.nativeSurf = surf
	a.player.playing = true
	cancelled := 0
	oldSess := &subtitle.LiveASRSession{}
	a.player.subSession = oldSess
	a.player.subASRCancel = func() { cancelled++ }

	a.setPlayerPlaying(false)
	if cancelled != 1 || a.player.subSession != nil || a.player.subASRCancel != nil {
		t.Fatalf("pausing live stream did not stop ASR capture cleanly: cancelled=%d sess=%v", cancelled, a.player.subSession)
	}

	// Resume restarts ASR once; redundant setPlayerPlaying(true) does not restart again.
	a.settings.asrModelName = ""
	a.setPlayerPlaying(true)
	restartedSess := a.player.subSession
	if restartedSess == nil || restartedSess == oldSess {
		t.Fatal("resuming live stream did not restart ASR session")
	}
	a.setPlayerPlaying(true)
	if a.player.subSession != restartedSess {
		t.Fatal("redundant Play restarted live ASR session a second time")
	}
}

func TestDLNACastSeekWindowSurvivesClosePlayerSession(t *testing.T) {
	// 1. Live cast -> closePlayerSession -> open local VOD: seek window stays non-seekable (live TV cast).
	a1 := newApp()
	a1.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, DeviceName: "TV"}
	a1.dlnaCastSeek.pending = map[uint64]dlnaCastSeekMeta{
		1: {finite: false, duration: 0, sourceURL: "http://example.com/live.m3u8"},
	}
	a1.commitDLNACastPendingSeekMetadata(1, 10)
	a1.closePlayerSession()
	seekable, dur := a1.activeDLNACastSeekWindow(true, 10*time.Minute)
	if seekable || dur != 0 {
		t.Fatalf("live cast after close -> local VOD = (%v, %v), want (false, 0)", seekable, dur)
	}

	// 2. VOD cast -> closePlayerSession -> open live: seek window keeps VOD duration.
	a2 := newApp()
	a2.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, DeviceName: "TV"}
	a2.dlnaCastSeek.pending = map[uint64]dlnaCastSeekMeta{
		2: {finite: true, duration: 45 * time.Minute, sourceURL: "http://example.com/movie.mp4"},
	}
	a2.commitDLNACastPendingSeekMetadata(2, 20)
	a2.closePlayerSession()
	seekable, dur = a2.activeDLNACastSeekWindow(false, 0)
	if !seekable || dur != 45*time.Minute {
		t.Fatalf("VOD cast after close -> live = (%v, %v), want (true, 45m)", seekable, dur)
	}

	// 3. Close while preparing -> commit pending metadata succeeds and follows TV cast.
	a3 := newApp()
	a3.player.dlnaStatus = dlna.CastStatus{State: dlna.CastPreparing, DeviceName: "TV"}
	a3.dlnaCastSeek.pending = map[uint64]dlnaCastSeekMeta{
		3: {finite: true, duration: 30 * time.Minute, sourceURL: "http://example.com/ep.mp4"},
	}
	a3.closePlayerSession()
	a3.player.dlnaStatus.State = dlna.CastCasting
	a3.commitDLNACastPendingSeekMetadata(3, 30)
	seekable, dur = a3.activeDLNACastSeekWindow(false, 0)
	if !seekable || dur != 30*time.Minute {
		t.Fatalf("preparing cast committed after close = (%v, %v), want (true, 30m)", seekable, dur)
	}
}

func TestDLNAPowerAssertionLifecycleOnExternalStopAndRestoredStop(t *testing.T) {
	// Case 1: Failed replacement bumped dlnaCastReqID, then external stop observes CastIdle -> releases assertion once.
	a := newApp()
	a.dispatchFn = func(fn func()) { fn() }
	var releases atomic.Int32
	a.castSleepRelease = func() { releases.Add(1) }
	a.castSleepCastReqID = 1
	a.player.dlnaCastReqID = 2 // newer failed replacement request ID
	a.player.dlnaActiveCtrlID = 11
	a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, Enhanced: true}

	// Trigger the same idle-release path wired in initEngines' SetOnExternalStop callback.
	ctrl := a.dlnaCtrl
	if ctrl == nil {
		t.Fatal("dlnaCtrl nil")
	}
	// Simulate the guarded external-stop callback observing idle after cast 11 stops.
	if a.player.dlnaStatus.State != dlna.CastPreparing && a.player.dlnaActiveCtrlID == 11 {
		st := ctrl.Status()
		a.player.dlnaStatus = st
		if st.State == dlna.CastIdle {
			a.player.dlnaActiveCtrlID = 0
			a.clearDLNACastSeekMetadata()
			a.releaseCastSleepLock()
		}
	}
	if got := releases.Load(); got != 1 {
		t.Fatalf("external stop after failed replacement released assertion %d times, want 1", got)
	}

	// Case 2: Explicit Stop() canceled before detach restores active enhanced cast on controller:
	// dlnaActiveCtrlID is restored and sleep assertion is kept (0 releases).
	gateHeld := make(chan struct{})
	ctrlGateRelease := make(chan struct{})
	var releaseGateOnce atomic.Bool
	releaseGate := func() {
		if releaseGateOnce.CompareAndSwap(false, true) {
			close(ctrlGateRelease)
		}
	}
	t.Cleanup(releaseGate)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		soapAction := strings.Trim(r.Header.Get("SOAPACTION"), `"`)
		_, actionName, _ := strings.Cut(soapAction, "#")
		if actionName == "" {
			actionName = "Action"
		}
		w.WriteHeader(http.StatusOK)
		if actionName == "GetTransportInfo" {
			_, _ = io.WriteString(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><CurrentTransportState>PLAYING</CurrentTransportState></u:GetTransportInfoResponse></s:Body></s:Envelope>`)
			return
		}
		_, _ = io.WriteString(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:`+actionName+`Response xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/></s:Body></s:Envelope>`)
	}))
	defer srv.Close()

	baseRT := srv.Client().Transport
	gatedClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.Header.Get("SOAPACTION"), "#SetVolume") {
				close(gateHeld)
				<-ctrlGateRelease
			}
			return baseRT.RoundTrip(req)
		}),
	}

	a2 := newApp()
	dispatchCh := make(chan func(), 16)
	a2.dispatchFn = func(fn func()) { dispatchCh <- fn }
	c2 := dlna.NewController(dlna.NewClient(gatedClient))
	a2.dlnaCtrl = c2
	dev := dlna.Device{
		ID:                  "uuid:test-tv",
		FriendlyName:        "Test TV",
		AVTransportURL:      srv.URL + "/avt",
		RenderingControlURL: srv.URL + "/rc",
	}
	relayFn := func(ctx context.Context, rawURL string, headers map[string]string) (string, func(), error) {
		return "http://192.168.1.50:18080/lan/stream.ts", func() {}, nil
	}
	if err := c2.Cast(context.Background(), dev, "Live", "http://example.com/live.ts", nil, true, relayFn); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	t.Cleanup(c2.Close)

	origCtrlID := c2.ActiveCastID()
	if origCtrlID == 0 {
		t.Fatal("expected non-zero ActiveCastID after Cast")
	}
	var releases2 atomic.Int32
	a2.castSleepRelease = func() { releases2.Add(1) }
	a2.castSleepCastReqID = 1
	a2.player.dlnaStatus = c2.Status()
	a2.player.dlnaActiveCtrlID = origCtrlID

	// Hold the controller's command gate with an in-flight SetVolume, then cancel stopDLNACastAsync before detach.
	volDone := make(chan error, 1)
	go func() { volDone <- c2.SetVolume(context.Background(), 50) }()
	<-gateHeld

	a2.testBeforeDLNAStop = func(uint64) {
		go func() {
			time.Sleep(25 * time.Millisecond)
			if a2.player.dlnaCastCancel != nil {
				a2.player.dlnaCastCancel()
			}
		}()
	}
	a2.stopDLNACastAsync()
	drainDispatchUntil(t, dispatchCh, 3*time.Second, func() bool {
		return a2.player.dlnaStatus.State == dlna.CastCasting
	})
	releaseGate()
	<-volDone

	if a2.player.dlnaActiveCtrlID != origCtrlID {
		t.Fatalf("dlnaActiveCtrlID after restored stop = %d, want %d", a2.player.dlnaActiveCtrlID, origCtrlID)
	}
	if got := releases2.Load(); got != 0 {
		t.Fatalf("restored active enhanced cast released power assertion %d times, want 0", got)
	}
}

func TestAuto2FallbackEntersCompatTranscodeAndResetsStallBudget(t *testing.T) {
	a := newApp()
	a.disableVideoOpen = true
	a.settings.defaultPlayer = "自动 2"
	a.player.sessionActive = true
	a.player.playing = true
	a.player.channel = model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "http://example.com/live.m3u8"}
	a.player.playlist = []model.Channel{a.player.channel}

	// Stage 1: FFmpeg copy fails after exhausting same-engine stall budget (3 reconnects).
	a.player.loadReqID = 1
	a.player.relaySess = &player.Session{RelayMode: "ffmpeg-hls"}
	a.playerExtra().lastRelayMode = "ffmpeg-hls"
	a.playerExtra().liveStallReconnects = 3
	a.playerExtra().lastStallReconnectAt = polishTestTime

	a.handlePlaybackFailure(1)
	if !a.player.triedSystemFallback || a.player.triedCompatTranscode {
		t.Fatalf("after FFmpeg copy failure: triedSystem=%v triedCompat=%v, want (true, false)", a.player.triedSystemFallback, a.player.triedCompatTranscode)
	}
	if a.playerExtra().liveStallReconnects != 0 || !a.playerExtra().lastStallReconnectAt.IsZero() {
		t.Fatalf("engine-stage transition did not reset stall budget/cooldown: count=%d at=%v", a.playerExtra().liveStallReconnects, a.playerExtra().lastStallReconnectAt)
	}

	// Stage 2: System (hls-proxy) retry fails -> Auto 2 must escalate to H.264 compat transcode once!
	a.player.failoverHandled = false
	a.player.loadErr = "hls-proxy decode failed"
	a.player.relaySess = &player.Session{RelayMode: "hls-proxy"}
	a.playerExtra().lastRelayMode = "hls-proxy"
	a.playerExtra().liveStallReconnects = 3
	a.playerExtra().lastStallReconnectAt = polishTestTime

	req2 := a.player.loadReqID
	a.handlePlaybackFailure(req2)
	if !a.player.triedCompatTranscode || !a.player.triedEnhancedFallback {
		t.Fatalf("after Auto 2 System retry failure: triedCompat=%v triedEnhanced=%v, want (true, true)", a.player.triedCompatTranscode, a.player.triedEnhancedFallback)
	}
	if a.playerExtra().liveStallReconnects != 0 || !a.playerExtra().lastStallReconnectAt.IsZero() {
		t.Fatal("compat transcode transition did not reset stall budget/cooldown")
	}
	dec := a.playerEngineDecision()
	if !dec.ForceTransmux || !dec.TranscodeVideo {
		t.Fatalf("Auto 2 compat decision = %+v, want ForceTransmux=true TranscodeVideo=true", dec)
	}

	// Stage 3: Compat transcode fails -> must enter terminal failure without looping compat transcode again.
	a.player.failoverHandled = false
	a.player.loadErr = "compat transcode failed"
	a.player.relaySess = &player.Session{RelayMode: "ffmpeg-hls"}
	a.playerExtra().lastRelayMode = "ffmpeg-hls"
	req3 := a.player.loadReqID
	a.handlePlaybackFailure(req3)
	if a.player.loading || a.player.relaySess != nil || a.player.loadErr == "" {
		t.Fatalf("Auto 2 did not settle in terminal failure after compat transcode exhaustion: loading=%v sess=%v err=%q", a.player.loading, a.player.relaySess, a.player.loadErr)
	}
}

func TestCatchupRelayFinitenessAuthoritativeAcrossRestart(t *testing.T) {
	now := time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC)
	dvrDur := 15 * time.Minute

	// 1. Live-following catchup (FollowsLiveTimeline) stays rolling even with positive prior DVR duration on restart.
	liveFollowing := &player.LookBackSession{
		ProgramStart:        now.Add(-20 * time.Minute),
		ProgramEnd:          now.Add(10 * time.Minute),
		FollowsLiveTimeline: true,
	}
	if resolvePlaybackStreamFinite(liveFollowing, now, false, false, false, true, dvrDur) {
		t.Fatal("live-following catchup flipped to finite on restart with positive DVR duration")
	}

	// 2. Template-less shift catchup (IsShift with zero ProgramEnd) stays rolling on restart.
	shiftNoStop := &player.LookBackSession{
		ProgramStart: now.Add(-30 * time.Minute),
		IsShift:      true,
	}
	if resolvePlaybackStreamFinite(shiftNoStop, now, false, false, false, true, dvrDur) {
		t.Fatal("template-less shift catchup flipped to finite on restart with positive DVR duration")
	}

	// 3. Completed bounded archive stays finite.
	completedArchive := &player.LookBackSession{
		ProgramStart: now.Add(-2 * time.Hour),
		ProgramEnd:   now.Add(-1 * time.Hour),
	}
	if !resolvePlaybackStreamFinite(completedArchive, now, false, false, false, true, dvrDur) {
		t.Fatal("completed bounded catchup archive should be finite")
	}

	// 4. Unmarked non-catchup VOD restart still preserves positive duration finiteness.
	if !resolvePlaybackStreamFinite(nil, now, false, false, false, true, dvrDur) {
		t.Fatal("non-catchup restart with positive duration should stay finite")
	}
}

func TestPlayerIdleRedrawTimersParkWhenPausedEndedOrSleep(t *testing.T) {
	a := newApp()
	a.player.sessionActive = true
	a.player.relaySess = &player.Session{RelayMode: "ffmpeg-hls"}
	a.player.drawerOpen = true

	// Native 1 Hz timer: stops when paused, sleep-protected, ended, or errored.
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.playing = true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing"}
	if !a.shouldScheduleNativePlayerTick() {
		t.Fatal("active playing native session should schedule 1 Hz tick")
	}
	a.player.playing = false
	if a.shouldScheduleNativePlayerTick() {
		t.Fatal("paused native session should not schedule 1 Hz tick")
	}
	a.player.playing = true
	a.player.nativeSnap = player.BackendSnapshot{State: "ended"}
	if a.shouldScheduleNativePlayerTick() {
		t.Fatal("ended native finite session should not schedule 1 Hz tick")
	}
	a.player.nativeSnap = player.BackendSnapshot{State: "playing"}
	powerState := &desktopMediaPowerState{suspended: true}
	desktopMediaPowerByApp.Store(a, powerState)
	t.Cleanup(func() { desktopMediaPowerByApp.Delete(a) })
	if a.shouldScheduleNativePlayerTick() {
		t.Fatal("sleep-protected native session should not schedule 1 Hz tick")
	}
	powerState.suspended = false

	// Relay 2 Hz timer: stops when paused or sleep-protected, runs when playing or FusionSync holding.
	vp := &ui.VideoPlayer{}
	a.player.playing = false
	if a.shouldScheduleRelayPlayerTick(vp, 0) {
		t.Fatal("paused relay session should not schedule 500ms redraw timer")
	}
	a.playerExtra().fusionSyncHoldActive = true
	if !a.shouldScheduleRelayPlayerTick(vp, 0) {
		t.Fatal("FusionSync hold should keep relay timer alive")
	}
	a.playerExtra().fusionSyncHoldActive = false
	a.player.playing = true
	if !a.shouldScheduleRelayPlayerTick(vp, 0) {
		t.Fatal("playing relay session should schedule 500ms redraw timer")
	}
	powerState.suspended = true
	if a.shouldScheduleRelayPlayerTick(vp, 0) {
		t.Fatal("sleep-protected relay session should not schedule 500ms redraw timer")
	}
}

func TestAudioOnlyStreamSuppressesPermanentBufferingSpinner(t *testing.T) {
	a := newApp()
	a.player.sessionActive = true
	a.player.playing = true
	a.player.loadReqID = 1
	a.player.relaySess = &player.Session{RelayMode: "ffmpeg-hls", AudioOnly: true}
	a.player.video = &ui.VideoPlayer{}
	a.player.videoReqID = 1

	// Healthy audio-only playback has no video first frame, yet must NOT show permanent buffering spinner.
	if a.shouldShowPlayerBufferingOverlay() {
		t.Fatal("confirmed audio-only relay playback should not mount permanent buffering spinner")
	}

	// Real buffering underrun on native audio-only stream MUST still show buffering indicator.
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap = player.BackendSnapshot{State: "buffering", AudioCodec: "aac"}
	if !a.shouldShowPlayerBufferingOverlay() {
		t.Fatal("real audio buffering underrun should show buffering overlay")
	}

	// Paused or ended state suppresses buffering overlay even if buffering flag was last seen.
	a.player.playing = false
	if a.shouldShowPlayerBufferingOverlay() {
		t.Fatal("paused playback should suppress buffering overlay")
	}
	a.player.playing = true
	a.player.nativeSnap = player.BackendSnapshot{State: "ended"}
	if a.shouldShowPlayerBufferingOverlay() {
		t.Fatal("ended playback should suppress buffering overlay")
	}

	// Normal video stream before first frame MUST still show loader while playing.
	a.player.relaySess = &player.Session{RelayMode: "ffmpeg-hls", AudioOnly: false}
	a.player.nativeSnap = player.BackendSnapshot{State: "loading", VideoCodec: "h264", Width: 0, Height: 0}
	if !a.shouldShowPlayerBufferingOverlay() {
		t.Fatal("initial video load before first frame should show buffering overlay")
	}
}

type fakePlayerCaptionWin struct {
	minClicks, maxClicks, closeClicks int
	maximized                         bool
}

func (f *fakePlayerCaptionWin) Minimize()         { f.minClicks++ }
func (f *fakePlayerCaptionWin) IsMaximized() bool { return f.maximized }
func (f *fakePlayerCaptionWin) ToggleMaximize()   { f.maxClicks++; f.maximized = !f.maximized }
func (f *fakePlayerCaptionWin) Close()            { f.closeClicks++ }

func TestPlayerCaptionButtonsStayRightLTRInArabicRTL(t *testing.T) {
	origHook := playerCaptionSourceHook
	t.Cleanup(func() { playerCaptionSourceHook = origHook })

	for _, lang := range []string{"English", "العربية"} {
		a := newApp()
		a.settings.language = lang
		a.player.sessionActive = true
		a.player.channel = model.Channel{model.KeyName: "Al Jazeera", model.KeyURL: "http://example.com/aj.m3u8"}
		a.player.loadErr = "offline" // keeps top bar visible without needing pointer hover

		win := &fakePlayerCaptionWin{}
		playerCaptionSourceHook = func(*app) (mygo.WindowButtons, playerCaptionWindow) {
			return mygo.WindowButtons{End: []string{"minimize", "maximize", "close"}}, win
		}

		tt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 900, 520)
		tt.Frame()

		minLbl := i18n.T(lang, "最小化")
		maxLbl := i18n.T(lang, "最大化")
		closeLbl := i18n.T(lang, "关闭窗口")
		minB, okMin := tt.Find(minLbl)
		maxB, okMax := tt.Find(maxLbl)
		closeB, okClose := tt.Find(closeLbl)
		if !okMin || !okMax || !okClose {
			t.Fatalf("lang=%s: caption buttons missing: min=%v max=%v close=%v", lang, okMin, okMax, okClose)
		}
		if !(minB.X > 450 && minB.X < maxB.X && maxB.X < closeB.X) {
			t.Fatalf("lang=%s: caption buttons not on physical right edge in LTR order: min=%v max=%v close=%v", lang, minB.X, maxB.X, closeB.X)
		}

		// Verify clicking each button hits the right action in Arabic RTL as well as English.
		tt.ClickAt(minB.X+minB.W/2, minB.Y+minB.H/2)
		tt.Frame()
		tt.ClickAt(maxB.X+maxB.W/2, maxB.Y+maxB.H/2)
		tt.Frame()
		tt.ClickAt(closeB.X+closeB.W/2, closeB.Y+closeB.H/2)
		tt.Frame()
		if win.minClicks != 1 || win.maxClicks != 1 || win.closeClicks != 1 {
			t.Fatalf("lang=%s: caption click counts = (min=%d, max=%d, close=%d), want (1, 1, 1)", lang, win.minClicks, win.maxClicks, win.closeClicks)
		}
	}
}

func TestBufferingOverlayContrastOverWhiteAndBlackFrames(t *testing.T) {
	compositeOver := func(fg, bg ui.Color) (r, g, b float64) {
		a := float64(fg.A) / 255.0
		r = (float64(fg.R)/255.0)*a + (float64(bg.R)/255.0)*(1-a)
		g = (float64(fg.G)/255.0)*a + (float64(bg.G)/255.0)*(1-a)
		b = (float64(fg.B)/255.0)*a + (float64(bg.B)/255.0)*(1-a)
		return r, g, b
	}
	lin := func(v float64) float64 {
		if v <= 0.03928 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	lum := func(r, g, b float64) float64 {
		return 0.2126*lin(r) + 0.7152*lin(g) + 0.0722*lin(b)
	}
	contrast := func(fg ui.Color, backdrop ui.Color) float64 {
		sr, sg, sb := compositeOver(playerBufferingScrimBg, backdrop)
		scrimCol := ui.RGBA(uint8(math.Round(sr*255)), uint8(math.Round(sg*255)), uint8(math.Round(sb*255)), 1)
		fr, fgC, fb := compositeOver(fg, scrimCol)
		l1 := lum(fr, fgC, fb)
		l2 := lum(sr, sg, sb)
		if l1 < l2 {
			l1, l2 = l2, l1
		}
		return (l1 + 0.05) / (l2 + 0.05)
	}

	for name, bg := range map[string]ui.Color{
		"white": ui.Hex("#FFFFFF"),
		"black": ui.Hex("#000000"),
	} {
		if cr := contrast(playerBufferingStatusColor, bg); cr < 4.5 {
			t.Fatalf("status label contrast over %s frame = %.2f, want >= 4.5", name, cr)
		}
		if cr := contrast(playerBufferingSpeedColor, bg); cr < 4.5 {
			t.Fatalf("speed readout contrast over %s frame = %.2f, want >= 4.5", name, cr)
		}
	}

	// Render a live buffering native state and confirm the centered loader mounts.
	a := newApp()
	a.player.sessionActive = true
	a.player.playing = true
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap = player.BackendSnapshot{State: "buffering", BufferingProgress: 42}
	a.player.channel = model.Channel{model.KeyName: "Live", model.KeyURL: "http://example.com/live.m3u8"}
	tt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 800, 480)
	tt.Frame()
	if !tt.HasText("正在缓冲 42%") {
		t.Fatalf("centered buffering loader missing during mid-playback buffering; texts=%v", tt.Texts())
	}
}

func TestRollingCatchupASRUsesLiveCaptureOnResume(t *testing.T) {
	for _, rolling := range []bool{true, false} {
		name := "bounded archive"
		if rolling {
			name = "rolling catchup"
		}
		t.Run(name, func(t *testing.T) {
			a := newApp()
			a.dispatchFn = func(fn func()) { fn() }
			a.settings.asrModelName = ""
			a.player.playing = true
			a.player.subtitleMode = 2
			a.player.knownDuration = 30 * time.Minute
			a.player.lookback = &player.LookBackSession{
				ProgramStart:        time.Now().Add(-2 * time.Hour),
				ProgramEnd:          time.Now().Add(-time.Hour),
				CatchupURL:          "https://example.com/catchup.m3u8",
				FollowsLiveTimeline: rolling,
			}
			pos := 10 * time.Minute
			a.startCurrentLiveSubtitleSession(pos)
			if a.player.subSession == nil || a.player.subSessionFinite == rolling {
				t.Fatalf("ASR session exists = %v, finite = %v", a.player.subSession != nil, a.player.subSessionFinite)
			}
			seek, offset := a.liveASRPlaybackOffsets(pos, a.player.subSessionFinite)
			wantSeek := pos
			if rolling {
				wantSeek = 0
			}
			if seek != wantSeek || offset != 0 {
				t.Fatalf("ASR seek = %v, caption offset = %v, want (%v, 0)", seek, offset, wantSeek)
			}
		})
	}
}

func TestDLNAStopKeepsStagedSeekUntilControllerDetaches(t *testing.T) {
	tv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, actionName, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPACTION"), `"`), "#")
		body := ""
		if actionName == "GetTransportInfo" {
			body = "<CurrentTransportState>PLAYING</CurrentTransportState>"
		}
		_, _ = io.WriteString(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:`+actionName+`Response xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">`+body+`</u:`+actionName+`Response></s:Body></s:Envelope>`)
	}))
	defer tv.Close()
	a := newApp()
	a.dlnaCtrl = dlna.NewController(dlna.NewClient(tv.Client()))
	defer a.dlnaCtrl.Close()
	jobs := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { jobs <- fn }

	a.player.channel = model.Channel{
		model.KeyName:              "Clip",
		model.KeyURL:               "https://example.com/clip.mp4",
		model.KeyMediaMode:         "vod",
		model.KeySourceDirectProxy: "1",
	}
	const duration = 24 * time.Minute
	a.player.knownDuration = duration
	a.castToDLNADeviceAsync(dlna.Device{ID: "uuid:seek-stop", FriendlyName: "TV", AVTransportURL: tv.URL})
	publishCast := takeUICompletion(t, jobs)
	castID := a.dlnaCtrl.ActiveCastID()
	if castID == 0 || a.player.dlnaStatus.State != dlna.CastPreparing {
		t.Fatalf("expected a controller cast waiting to publish to the UI, controller = %+v, UI = %+v", a.dlnaCtrl.Status(), a.player.dlnaStatus)
	}

	allowStop := make(chan struct{})
	a.testBeforeDLNAStop = func(uint64) { <-allowStop }
	a.stopDLNACastAsync()
	a.player.dlnaCastCancel()
	close(allowStop)
	publishStop := takeUICompletion(t, jobs)
	publishCast()
	publishStop()

	seekable, dur := a.activeDLNACastSeekWindow(false, 0)
	if a.player.dlnaStatus.State != dlna.CastCasting || a.dlnaCastSeek.ctrlID != castID || !seekable || dur != duration {
		t.Fatalf("cast after canceled Stop = %v, controller ID = %d, seek window = (%v, %v)", a.player.dlnaStatus.State, a.dlnaCastSeek.ctrlID, seekable, dur)
	}
}

func TestDLNAStalkerRelayRefusalReleasesStoppedCastAssertion(t *testing.T) {
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "create_link":
			_, _ = io.WriteString(w, `{"js":{"cmd":"ffmpeg https://example.com/news.m3u8"}}`)
		default:
			http.Error(w, "unexpected Stalker request", http.StatusBadRequest)
		}
	}))
	defer portal.Close()
	a := newApp()
	defer a.dlnaCtrl.Close()
	jobs := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { jobs <- fn }
	cfg := &model.Config{
		ID: "portal", Type: model.ConfigTypeStalker, RemoteURL: portal.URL + "/c/",
		Password: "00:1A:79:11:22:33",
		MetaData: map[string]string{"endpoint": portal.URL + "/portal.php", "token": "fixture-token"},
	}
	a.setConfigs([]*model.Config{cfg})
	a.player.configID = cfg.ID
	a.player.channel = model.Channel{
		model.KeyName:              "Portal",
		model.KeyStalkerCmd:        "ffrt /ch/1",
		model.KeyHTTPUserAgent:     "Required-Renderer-UA",
		model.KeySourceDirectProxy: "1",
	}
	// The controller has already stopped the previous enhanced cast. Its UI
	// completion was ignored while a replacement was preparing.
	a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, Enhanced: true}
	a.dlnaCastSeek = dlnaCastSeekState{session: 1, finite: true, duration: time.Hour}
	a.player.dlnaSeekPos = 0.5
	releases := 0
	a.castSleepRelease = func() { releases++ }
	a.castSleepCastReqID = 1
	a.dlnaCastGen.Store(1)

	a.castToDLNADeviceAsync(dlna.Device{ID: "uuid:replacement", FriendlyName: "TV"})
	if a.player.dlnaStatus.State != dlna.CastPreparing {
		t.Fatal("expected Stalker preflight to reach async preparation")
	}
	takeUICompletion(t, jobs)()
	if a.player.dlnaStatus.State != dlna.CastIdle || !strings.Contains(a.player.dlnaStatus.Error, "当前频道需要经代理访问") {
		t.Fatalf("expected direct Stalker relay refusal with idle controller, got %+v", a.player.dlnaStatus)
	}
	if releases != 1 || a.castSleepRelease != nil || a.dlnaCastSeek.session != 0 || a.player.dlnaSeekPos != 0 {
		t.Fatalf("refusal released assertion %d times, seek session = %d, position = %v", releases, a.dlnaCastSeek.session, a.player.dlnaSeekPos)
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

func TestPlayerSleepTimerStopsDLNACast(t *testing.T) {
	for _, preparing := range []bool{true, false} {
		name := "active"
		if preparing {
			name = "preparing"
		}
		t.Run(name, func(t *testing.T) {
			var stops atomic.Int32
			tv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPACTION"), `"`), "#")
				body := ""
				switch action {
				case "Stop":
					stops.Add(1)
				case "GetTransportInfo":
					body = "<CurrentTransportState>PLAYING</CurrentTransportState>"
				}
				_, _ = io.WriteString(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:`+action+`Response xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">`+body+`</u:`+action+`Response></s:Body></s:Envelope>`)
			}))
			defer tv.Close()
			a := newApp()
			ctrl := dlna.NewController(dlna.NewClient(tv.Client()))
			defer ctrl.Close()
			a.dlnaCtrl = ctrl
			jobs := make(chan func(), 8)
			a.dispatchFn = func(fn func()) { jobs <- fn }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			a.player.dlnaCastCancel = cancel
			releases := 0
			if preparing {
				a.player.dlnaStatus.State = dlna.CastPreparing
			} else {
				dev := dlna.Device{ID: "uuid:sleep-timer", AVTransportURL: tv.URL}
				relay := func(context.Context, string, map[string]string) (string, func(), error) {
					return "http://192.168.1.50:18080/lan/stream.ts", func() {}, nil
				}
				if err := ctrl.Cast(ctx, dev, "Live", "http://example.test/live.ts", nil, true, relay); err != nil {
					t.Fatal(err)
				}
				a.player.dlnaStatus = ctrl.Status()
				a.player.dlnaActiveCtrlID = ctrl.ActiveCastID()
				a.castSleepRelease = func() { releases++ }
			}
			now := time.Now()
			a.playerExtra().sleepTimerDeadline = now
			if !a.checkPlayerSleepTimer(now) || a.player.dlnaStatus.State != dlna.CastStopping || ctx.Err() == nil {
				t.Fatalf("expiry did not begin cast stop: state=%v context=%v", a.player.dlnaStatus.State, ctx.Err())
			}
			drainDispatchUntil(t, jobs, 3*time.Second, func() bool { return a.player.dlnaStatus.State == dlna.CastIdle })
			var want int32
			if !preparing {
				want = 1
			}
			if got := stops.Load(); got != want || releases != int(want) || a.castSleepRelease != nil {
				t.Fatalf("cast stops=%d releases=%d, want %d each", got, releases, want)
			}
		})
	}
}

func TestPlayerOSDsRespectReducedMotionAndAvoidHUD(t *testing.T) {
	a := newApp()
	ex := a.playerExtra()
	builds := 0
	view := ui.NewTester(func(c *ui.Context) {
		builds++
		now := c.Now()
		a.stepPlayerSessionControls(c, ex, now, true)
		occupied := playerGestureOSDOverlays{hudWidth: 260, buffering: true}
		renderPlayerGestureOSD(c, 32, &ex.gestureOSD, now, occupied)
		a.renderPlayerChannelZapOSD(c, 32, polishTestIdentity, occupied)
	}, 540, 300)
	view.SetPreferences(ui.Preferences{ReduceMotion: true})
	ex.gestureOSD.ShowMute(view.Now(), true, polishTestIdentity)
	ex.channelZap.digits, ex.channelZap.updatedAt = "99", view.Now()
	view.Frame()
	for _, label := range []string{"静音", "99"} {
		r, ok := view.Find(label)
		if !ok || r.X+r.W > 540-260 || r.Y < 32+54 {
			t.Errorf("OSD %q draws over HUD or buffering: %v, found %t", label, r, ok)
		}
	}
	before := builds
	view.Advance(playerGestureOSDDuration - time.Millisecond)
	if builds != before {
		t.Fatalf("reduced-motion overlays requested %d intermediate frames", builds-before)
	}
	view.Advance(time.Millisecond)
	if builds != before+1 || view.HasText("静音") {
		t.Fatal("gesture OSD did not expire on its scheduled frame")
	}
	view.Advance(playerChannelZapCommitDelay - playerGestureOSDDuration)
	if ex.channelZap.Active() || builds != before+2 {
		t.Fatal("countdown did not commit on its scheduled frame")
	}
}

func TestPlayerVideoAdjustClampsToShortWindow(t *testing.T) {
	a := newApp()
	view := ui.NewTester(func(c *ui.Context) {
		a.renderPlayerVideoAdjustCard(c, 16, 34, polishTestIdentity)
	}, 360, 280)
	view.Frame()
	title, ok := view.Find("画面与色彩调节")
	if !ok || title.Y < 34 {
		t.Fatalf("picture controls title is clipped above the title bar: %v, found %t", title, ok)
	}
}

func TestPlayerGesturesRejectInvalidNumbersAndBoundTravel(t *testing.T) {
	var none *playerWheelVolumeAccumulator
	if vol, muted, changed := none.Apply(time.Now(), math.Inf(1), true, -100); vol != 0 || !muted || changed {
		t.Fatalf("nil accumulator returned (%v, %t, %t)", vol, muted, changed)
	}
	var acc playerWheelVolumeAccumulator
	if vol, _, _ := acc.ApplyBoosted(time.Now(), math.NaN(), false, -math.MaxFloat32, math.Inf(1)); vol != 1 {
		t.Errorf("invalid boost inputs produced volume %v, want 1", vol)
	}
	acc.Reset()
	if vol, _, _ := acc.ApplyBoosted(time.Now(), 0, false, -math.MaxFloat32, 2); vol != 2 {
		t.Errorf("extreme wheel delta produced volume %v, want 2", vol)
	}
	if next, _ := keyboardVolumeStep(math.Inf(-1), math.NaN(), false); next != 0.05 {
		t.Errorf("invalid keyboard volume inputs produced %v, want 0.05", next)
	}
	if got := playerVolumeOSDLabel(nil, math.Inf(1), false); got != "静音" {
		t.Errorf("infinite volume label = %q", got)
	}
	maxSeconds := float64(math.MaxInt64 / int64(time.Second))
	if !playerABLoopArmed(1, maxSeconds) || playerABLoopArmed(1, maxSeconds+1) {
		t.Fatal("A–B loop range mishandled duration boundary")
	}
}
