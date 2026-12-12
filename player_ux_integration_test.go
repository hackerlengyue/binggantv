package main

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/layout"

	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

// playerNavRecorder records the typed navigation requests the player chrome
// sends to the native companion host.
type playerNavRecorder struct {
	mu     sync.Mutex
	reqs   []playerNavRequest
	answer bool
}

func (r *playerNavRecorder) hook(req playerNavRequest) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, req)
	return r.answer
}

func (r *playerNavRecorder) take() []playerNavRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := slices.Clone(r.reqs)
	r.reqs = nil
	return out
}

// newPlayerUXApp mounts a playing native-surface player with a current and a
// next programme, which is what the HUD EPG card shows.
func newPlayerUXApp(t *testing.T) (*app, *fakeNativePlayerSurface) {
	t.Helper()
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.showChannelInfo = true
	a.disableVideoOpen = true

	// The Tester's clock is playerTestClock; programme times must line up with
	// the frame clock the HUD reads.
	now := playerTestClock
	ch := model.Channel{
		model.KeyName:    "HUD 频道",
		model.KeyURL:     "https://example.test/live/hud.m3u8",
		model.KeyCatchup: "flussonic",
	}
	ch.EnsureKey()
	fake := newFakeNativePlayerSurface(backendKindAppleplayer)
	fake.snapshot = player.BackendSnapshot{
		State: "playing", PositionSec: 120, DurationSec: 0,
		Width: 1920, Height: 1080, FPS: 30, BitrateBps: 4_000_000,
		AudioChannels: 2, AudioSampleRate: 48000,
	}
	a.player.sessionActive = true
	a.player.playing = true
	a.player.loadReqID = 1
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	a.player.playlistIdx = 0
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	a.player.nativeSnap = fake.snapshot
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{
		{Title: "HUD 当前节目", Start: now.Add(-10 * time.Minute), Stop: now.Add(20 * time.Minute)},
		{Title: "HUD 下个节目", Start: now.Add(20 * time.Minute), Stop: now.Add(50 * time.Minute)},
	}}
	return a, fake
}

func findRect(t *testing.T, tt *ui.Tester, label string) ui.Rect {
	t.Helper()
	r, ok := tt.Find(label)
	if !ok {
		t.Fatalf("missing %q; texts=%q", label, tt.Texts())
	}
	return r
}

// TestPlayerHUDEPGClickOpensGuide proves the HUD EPG card is one click target:
// its title, next title, meter and padding all request the live EPG tab with
// ShowLiveDay and never leak into a canvas play/pause action.
func TestPlayerHUDEPGClickOpensGuide(t *testing.T) {
	a, _ := newPlayerUXApp(t)
	rec := &playerNavRecorder{answer: true}
	a.openPlayerNavFn = rec.hook
	a.isPlayerNavVisibleFn = func() (bool, playerNavTab) { return a.playerNavOpen, a.playerNavTab }

	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	tt.Frame()
	tt.Frame()

	card := findRect(t, tt, "查看节目单")
	cur := findRect(t, tt, "HUD 当前节目")
	next := findRect(t, tt, "HUD 下个节目")
	playing := a.player.playing
	points := []ui.Point{
		cur.Center(),
		next.Center(),
		{X: card.X + 5, Y: card.Y + card.H/2},
		{X: card.X + card.W - 5, Y: card.Y + card.H - 4},
	}
	for i, p := range points {
		tt.ClickAt(p)
		reqs := rec.take()
		if len(reqs) != 1 {
			t.Fatalf("click %d at %+v requested %d navigations, want 1", i, p, len(reqs))
		}
		if reqs[0].Tab != playerNavTabEPG || !reqs[0].ShowLiveDay || reqs[0].Toggle {
			t.Fatalf("click %d request = %+v, want EPG live-day without toggle", i, reqs[0])
		}
		if a.player.drawerOpen {
			t.Fatalf("click %d opened the in-player drawer despite a native host", i)
		}
		if a.player.playing != playing {
			t.Fatalf("click %d changed playback state", i)
		}
	}
}

// TestPlayerHUDEPGClickFallsBackToLiveEPGDrawer covers the in-player fallback:
// when the hook declines (or no native host is wired), the card opens the EPG
// drawer tab on today's live guide and clears a stale historical date/search.
func TestPlayerHUDEPGClickFallsBackToLiveEPGDrawer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		unset bool
	}{
		{"hook declines", false},
		{"host unwired", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newPlayerUXApp(t)
			rec := &playerNavRecorder{answer: false}
			if tc.unset {
				a.openPlayerNavFn = nil
			} else {
				a.openPlayerNavFn = rec.hook
			}
			ex := a.playerExtra()
			ex.epgSelectedDate = time.Now().AddDate(0, 0, -2)
			ex.epgSearchQuery = "stale"
			a.player.epgSelectedDay = time.Now().AddDate(0, 0, -2).Format("2006-01-02")

			tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
			tt.Frame()
			tt.Frame()
			card := findRect(t, tt, "查看节目单")
			tt.ClickAt(card.Center())
			tt.Frame()
			tt.Frame()

			if !a.player.drawerOpen || a.player.drawerTab != int(playerNavTabEPG) {
				t.Fatalf("fallback drawer = open %v tab %d, want open on EPG(1)", a.player.drawerOpen, a.player.drawerTab)
			}
			if !ex.epgSelectedDate.IsZero() || ex.epgSearchQuery != "" {
				t.Fatalf("stale EPG state survived: date=%v query=%q", ex.epgSelectedDate, ex.epgSearchQuery)
			}
			if want := time.Now().Format("2006-01-02"); a.player.epgSelectedDay != want {
				t.Fatalf("selected day = %q, want today %q", a.player.epgSelectedDay, want)
			}
			if !tc.unset && len(rec.take()) != 1 {
				t.Fatal("declining hook was not consulted exactly once")
			}
		})
	}
}

// TestPlayerHUDEPGPressSurvivesUpdates proves the pressed EPG card survives a
// guide revision and a HUD telemetry update, and that a press cancelled by
// focus loss (or the system) never becomes a navigation request.
func TestPlayerHUDEPGPressSurvivesUpdates(t *testing.T) {
	a, _ := newPlayerUXApp(t)
	rec := &playerNavRecorder{answer: true}
	a.openPlayerNavFn = rec.hook
	a.isPlayerNavVisibleFn = func() (bool, playerNavTab) { return a.playerNavOpen, a.playerNavTab }
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	tt.Frame()
	tt.Frame()
	p := findRect(t, tt, "查看节目单").Center()
	ex := a.playerExtra()

	tt.PressButton(p, 0, 1)
	ex.guideRev++
	a.publishUI(changePlayerGuide)
	a.player.metrics = &player.StreamMetrics{
		Width: 1280, Height: 720, FPS: 50, VideoBitrate: 9_000_000,
		AudioCodec: "AAC", AudioChannels: 6, AudioSampleRate: 48000, DynamicRange: "HDR10",
	}
	ex.displayBitrateBps = 9_500_000
	a.publishUI(changePlayerChrome)
	tt.Frame()
	tt.ReleaseButton(p, 0)
	reqs := rec.take()
	if len(reqs) != 1 || reqs[0].Tab != playerNavTabEPG || !reqs[0].ShowLiveDay {
		t.Fatalf("press across updates produced %+v, want one live-day EPG request", reqs)
	}

	// Window deactivation mid-press cancels the pending click.
	tt.PressButton(p, 0, 1)
	tt.SetWindowActive(false)
	tt.SetWindowActive(true)
	tt.ReleaseButton(p, 0)
	if reqs := rec.take(); len(reqs) != 0 {
		t.Fatalf("deactivation mid-press produced %+v, want none", reqs)
	}

	// A system pointer cancel likewise clicks nothing, and the next click works.
	tt.PressButton(p, 0, 1)
	tt.CancelPress()
	tt.Frame()
	if reqs := rec.take(); len(reqs) != 0 {
		t.Fatalf("CancelPress produced %+v, want none", reqs)
	}
	tt.ClickAt(p)
	if reqs := rec.take(); len(reqs) != 1 {
		t.Fatalf("click after CancelPress produced %d requests, want 1", len(reqs))
	}
}

// thirteenDayStrip returns fourteen date entries (today plus thirteen before)
// so the strip overflows the 340-DIP viewport.
func thirteenDayStrip(now time.Time) ([]epgDayMeta, string) {
	loc := now.Location()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	var days []epgDayMeta
	for i := 13; i >= 0; i-- {
		day := today.AddDate(0, 0, -i)
		weekday := day.Format("Mon")
		if i == 0 {
			weekday = "今日"
		}
		days = append(days, epgDayMeta{key: day.Format("2006-01-02"), dayNum: day.Format("02"), weekday: weekday})
	}
	return days, today.Format("2006-01-02")
}

func mountEPGDateStrip(t *testing.T, a *app, days []epgDayMeta, todayKey string, rtl bool) *ui.Tester {
	t.Helper()
	buckets := make(map[string][]int, len(days))
	for _, day := range days {
		buckets[day.key] = []int{0}
	}
	tt := newUITester(t, func() {
		ui.Column().Style(s.Width(s.Fill), s.Padding(0, 8, 0, 8)).Children(func() {
			a.renderPlayerEPGDays(days, buckets, todayKey, true)
		})
	}, 340, 120)
	if rtl {
		tt.SetDirection(ui.RightToLeft)
	}
	tt.Frame()
	tt.Frame()
	return tt
}

// TestPlayerEPGDateStripMouseNavigation proves a mouse reaches every date:
// the notched wheel scrolls the strip sideways, a precise horizontal wheel
// scrolls it natively, both clamp at the ends, and neither selects a day or
// touches playback. The seven-day fit layout is unchanged (covered by
// TestEPGDayPillsFitNarrowViews).
func TestPlayerEPGDateStripMouseNavigation(t *testing.T) {
	now := time.Now()
	days, todayKey := thirteenDayStrip(now)
	for _, rtl := range []bool{false, true} {
		t.Run(fmt.Sprintf("rtl=%v", rtl), func(t *testing.T) {
			a := &app{}
			a.player.playing = true
			a.player.epgSelectedDay = todayKey
			tt := mountEPGDateStrip(t, a, days, todayKey, rtl)
			state := a.playerExtra().navScrollState("epg-days")
			if state.MaxX() <= 0 {
				t.Fatalf("14-day strip at 340 DIPs did not overflow (MaxX=%v)", state.MaxX())
			}
			first := findRect(t, tt, days[0].dayNum+" "+days[0].weekday)
			p := first.Center()

			tt.Wheel(p, 0, 120, false, 0)
			if x := state.X(); x < 119.5 || x > 120.5 {
				t.Fatalf("notched wheel scrolled to %v, want 120", x)
			}
			tt.Scroll(p, 120, 0)
			// A precise wheel turned right scrolls toward the logical end left
			// to right, and back toward the start right to left.
			wantX := float32(240)
			if rtl {
				wantX = 0
			}
			if x := state.X(); x < wantX-0.5 || x > wantX+0.5 {
				t.Fatalf("precise horizontal wheel scrolled to %v, want %v", x, wantX)
			}
			tt.Wheel(p, 0, 5000, false, 0)
			tt.Frame()
			if x, maxX := state.X(), state.MaxX(); x < maxX-0.5 {
				t.Fatalf("wheel did not reach the strip end: X=%v MaxX=%v", x, maxX)
			}
			last := days[len(days)-1]
			lastRect := findRect(t, tt, last.dayNum+" "+last.weekday)
			if lastRect.X+lastRect.W <= 0 || lastRect.X >= 340 {
				t.Fatalf("last date %q not reachable: %+v (X=%v MaxX=%v)", last.key, lastRect, state.X(), state.MaxX())
			}
			// Clamp at the start again.
			tt.Wheel(p, 0, -5000, false, 0)
			tt.Frame()
			if state.X() != 0 {
				t.Fatalf("wheel did not clamp at the strip start: X=%v", state.X())
			}
			if a.player.epgSelectedDay != todayKey || !a.player.playing {
				t.Fatalf("wheel changed selection/playback: day=%q playing=%v", a.player.epgSelectedDay, a.player.playing)
			}
		})
	}
}

// mountEPGDrawerForPan mounts the real EPG drawer body used by both the
// companion window and the in-player drawer.
func mountEPGDrawerForPan(t *testing.T, a *app) *ui.Tester {
	t.Helper()
	w := companionTestSignals(a)
	tt := newUITester(t, func() {
		applyAPTVTheme(w, true)
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			// Build the retained drawer once, as the production dynamic does:
			// a per-frame rebuild would replace the DragPan mid-press.
			ui.DynamicOn(func() uint64 { return a.player.loadReqID }, func(_ uint64) {
				a.renderPlayerEPGDrawerPadded(w, &a.playerExtra().epgCompanionSearchEl, 8, 12, 12, 12)
			})
		})
	}, 380, 640)
	tt.Frame()
	tt.Frame()
	return tt
}

func epgPanTestApp(t *testing.T) *app {
	t.Helper()
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.disableVideoOpen = true
	now := time.Now()
	// The live programme is row 0, so the list starts at its top and the real
	// row buttons the test presses are visible; the rows after it make the
	// list tall enough to scroll.
	var progs []epg.Programme
	for i := range 31 {
		start := now.Add(-10*time.Minute + time.Duration(i)*30*time.Minute)
		progs = append(progs, epg.Programme{
			Title: fmt.Sprintf("导航节目 %02d", i),
			Start: start,
			Stop:  start.Add(30 * time.Minute),
		})
	}
	ch := model.Channel{
		model.KeyName:    "导航频道",
		model.KeyURL:     "https://example.test/live/nav.m3u8",
		model.KeyCatchup: "flussonic",
	}
	ch.EnsureKey()
	a.player.sessionActive = true
	a.player.playing = true
	a.player.loadReqID = 1
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	a.player.epgResult = &epg.LookupResult{Programs: progs, UsedDIYP: true}
	a.player.epgSelectedDay = now.Format("2006-01-02")
	return a
}

// TestPlayerNavigationDragPreservesClick covers the drag-versus-click rule on
// the date strip, programme rows, channel rows and route rows: a small move
// still clicks, a 40-DIP drag returning to its start scrolls without a click,
// CancelPress clicks nothing, and the next click works. It also proves a wheel
// over the picture-adjust card never changes volume or channel.
func TestPlayerNavigationDragPreservesClick(t *testing.T) {
	t.Run("date pill", func(t *testing.T) {
		now := time.Now()
		days, todayKey := thirteenDayStrip(now)
		a := &app{}
		a.player.playing = true
		a.player.epgSelectedDay = todayKey
		ex := a.playerExtra()
		target := days[1]
		ex.epgFetchedDay = target.key
		tt := mountEPGDateStrip(t, a, days, todayKey, false)
		p := findRect(t, tt, target.dayNum+" "+target.weekday).Center()

		// Three DIPs is below the drag threshold: the pill still clicks.
		tt.PressButton(p, 0, 1)
		tt.MoveTo(ui.Point{X: p.X + 3, Y: p.Y})
		tt.ReleaseButton(p, 0)
		if a.player.epgSelectedDay != target.key {
			t.Fatalf("3-DIP move did not click: day=%q want %q", a.player.epgSelectedDay, target.key)
		}
		state := ex.navScrollState("epg-days")
		before := state.X()
		other := findRect(t, tt, days[0].dayNum+" "+days[0].weekday).Center()
		tt.PressButton(other, 0, 1)
		tt.MoveTo(ui.Point{X: other.X - 40, Y: other.Y})
		if state.X() <= before {
			t.Fatalf("40-DIP drag did not pan the strip: before=%v after=%v", before, state.X())
		}
		tt.MoveTo(other)
		tt.ReleaseButton(other, 0)
		if a.player.epgSelectedDay != target.key {
			t.Fatalf("drag fired a date click: day=%q", a.player.epgSelectedDay)
		}
		if x := state.X(); x != before {
			t.Fatalf("drag returning to start left X=%v, want %v", x, before)
		}
		tt.PressButton(other, 0, 1)
		tt.CancelPress()
		tt.Frame()
		tt.ClickAt(findRect(t, tt, days[0].dayNum+" "+days[0].weekday).Center())
		if a.player.epgSelectedDay != days[0].key {
			t.Fatalf("click after CancelPress did not select: day=%q", a.player.epgSelectedDay)
		}
	})

	t.Run("programme row", func(t *testing.T) {
		a := epgPanTestApp(t)
		tt := mountEPGDrawerForPan(t, a)
		replay := findRect(t, tt, "回看")
		p := replay.Center()
		// 3 DIPs is a click: the live programme starts catch-up playback.
		tt.PressButton(p, 0, 1)
		tt.MoveTo(ui.Point{X: p.X + 3, Y: p.Y})
		tt.ReleaseButton(p, 0)
		if a.player.lookback == nil {
			t.Fatalf("3-DIP move on 回看 did not click; hint=%q err=%q rect=%+v", a.player.statusHint, a.player.loadErr, replay)
		}
		a.player.lookback = nil
		// A 40-DIP drag on the row pans the virtualized list and clicks nothing.
		rowTitle := findRect(t, tt, "导航节目 02")
		start := rowTitle.Center()
		ex := a.playerExtra()
		state := ex.navScrollState("epg-programmes")
		base := state.Y()
		tt.PressButton(start, 0, 1)
		tt.MoveTo(ui.Point{X: start.X, Y: start.Y - 40})
		if state.Y() <= base {
			t.Fatalf("vertical drag did not scroll the list: before=%v after=%v", base, state.Y())
		}
		tt.MoveTo(start)
		tt.ReleaseButton(start, 0)
		if a.player.lookback != nil {
			t.Fatal("drag on the programme row started catch-up playback")
		}
		if y := state.Y(); y != base {
			t.Fatalf("drag back left list at %v, want %v", y, base)
		}
		// CancelPress leaves the next click working.
		tt.PressButton(p, 0, 1)
		tt.CancelPress()
		tt.Frame()
		tt.ClickAt(findRect(t, tt, "回看").Center())
		if a.player.lookback == nil {
			t.Fatal("click after CancelPress on 回看 did not work")
		}
	})

	t.Run("channel row", func(t *testing.T) {
		a := newTestAppWithStore(t)
		a.settings.language = "简体中文"
		a.disableVideoOpen = true
		a.player.sessionActive = true
		a.player.playing = true
		a.player.loadReqID = 1
		for i := range 30 {
			ch := model.Channel{model.KeyName: fmt.Sprintf("导航台 %02d", i), model.KeyURL: fmt.Sprintf("https://example.test/live/%d.m3u8", i)}
			ch.EnsureKey()
			a.player.playlist = append(a.player.playlist, ch)
		}
		a.player.channel = a.player.playlist[0]
		a.player.playlistIdx = 0
		w := companionTestSignals(a)
		tt := newUITester(t, func() {
			ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
				ui.DynamicOn(func() uint64 { return a.player.loadReqID }, func(_ uint64) {
					a.renderPlayerChannelListDrawer(w)
				})
			})
		}, 380, 640)
		tt.Frame()
		tt.Frame()
		target := findRect(t, tt, "导航台 05")
		p := target.Center()
		tt.PressButton(p, 0, 1)
		tt.MoveTo(ui.Point{X: p.X + 3, Y: p.Y})
		tt.ReleaseButton(p, 0)
		if a.player.playlistIdx != 5 {
			t.Fatalf("3-DIP move on channel row did not switch: idx=%d", a.player.playlistIdx)
		}
		// Drag a row: the virtualized list scrolls, no channel switches.
		another := findRect(t, tt, "导航台 03")
		start := another.Center()
		ex := a.playerExtra()
		state := ex.navScrollState("pw-ch-list")
		base := state.Y()
		tt.PressButton(start, 0, 1)
		tt.MoveTo(ui.Point{X: start.X, Y: start.Y - 40})
		if state.Y() <= base {
			t.Fatalf("channel drag did not scroll: before=%v after=%v", base, state.Y())
		}
		tt.MoveTo(start)
		tt.ReleaseButton(start, 0)
		if a.player.playlistIdx != 5 {
			t.Fatalf("channel drag switched channel: idx=%d", a.player.playlistIdx)
		}
		tt.PressButton(p, 0, 1)
		tt.CancelPress()
		tt.Frame()
		tt.ClickAt(findRect(t, tt, "导航台 09").Center())
		if a.player.playlistIdx != 9 {
			t.Fatalf("click after CancelPress on channel row failed: idx=%d", a.player.playlistIdx)
		}
	})

	t.Run("route row", func(t *testing.T) {
		a := epgPanTestApp(t)
		main := a.player.channel
		a.player.channel = main.Clone()
		a.player.channel[model.KeySubChannels] = `[{"name":"线路二","url":"https://example.test/route2.m3u8"},{"name":"线路三","url":"https://example.test/route3.m3u8"}]`
		routes := a.currentPlayerRoutes()
		if len(routes) < 2 {
			t.Fatalf("expected multiple routes, got %d", len(routes))
		}
		state := a.playerExtra().navScrollState("routes-pan")
		pan := newDragPanForTest(state)
		tt := newUITester(t, func() {
			ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Padding(8)).Children(func() {
				ui.ScrollView().Style(s.Width(s.Fill), s.Height(s.Fill), s.Overflow(s.Scroll)).TrackScroll(state).Children(func() {
					a.renderPlayerRoutesDrawer(routes, pan)
				})
			})
		}, 380, 200)
		tt.Frame()
		tt.Frame()
		second := findRect(t, tt, "线路 2")
		p := second.Center()
		tt.PressButton(p, 0, 1)
		tt.MoveTo(ui.Point{X: p.X, Y: p.Y + 3})
		tt.ReleaseButton(p, 0)
		if a.player.activeRoute != 1 {
			t.Fatalf("3-DIP move on route row did not switch: route=%d", a.player.activeRoute)
		}
	})

	t.Run("wheel over picture adjustment", func(t *testing.T) {
		a, _ := newPlayerUXApp(t)
		a.player.volume = 0.5
		a.player.playlist = append(a.player.playlist, model.Channel{model.KeyName: "第二台", model.KeyURL: "https://example.test/live/2.m3u8"})
		a.player.playlist[1].EnsureKey()
		a.player.playlistIdx = 0
		a.player.channel = a.player.playlist[0]
		tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
		tt.Frame()
		tt.Frame()
		a.setPlayerVideoAdjustOpen(true)
		tt.Frame()
		tt.Frame()
		card := findRect(t, tt, "画面与色彩调节")
		volume, idx := a.player.volume, a.player.playlistIdx
		tt.Wheel(card.Center(), 0, 120, false, 0)
		tt.Scroll(card.Center(), 0, 120)
		tt.Frame()
		if a.player.volume != volume || a.player.playlistIdx != idx {
			t.Fatalf("wheel over picture adjustment changed volume/channel: volume %v->%v idx %d->%d",
				volume, a.player.volume, idx, a.player.playlistIdx)
		}
		if a.playerExtra().chrome.hidden {
			t.Fatal("picture-adjust wheel let the chrome fade")
		}
	})
}

// TestPlayerTransientSurfaceTransitions covers the click-only single-owner
// chrome: first click opens, second closes, A→B switches in one click, hover
// never opens or closes anything, an outside video click dismisses without a
// canvas action, Escape closes the surface before fullscreen, and blur
// releases transient menus.
func TestPlayerTransientSurfaceTransitions(t *testing.T) {
	a, _ := newPlayerUXApp(t)
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	tt.Frame()
	tt.Frame()
	ex := a.playerExtra()
	volBtn := findRect(t, tt, "静音").Center()

	tt.ClickAt(volBtn)
	tt.Frame()
	if !ex.surfaceCtl.IsOpen(playerSurfaceVolume) || !a.player.volumePopoverOpen {
		t.Fatal("first volume click did not open the card")
	}
	if !tt.HasText("取消静音") && !tt.HasText("静音") {
		t.Fatal("volume card has no mute button")
	}
	tt.ClickAt(volBtn)
	tt.Frame()
	if ex.surfaceCtl.HasActiveSurface() || a.player.volumePopoverOpen {
		t.Fatal("second volume click did not close the card")
	}

	// Opening a menu also closes the picture-adjust card in the same action.
	a.setPlayerVideoAdjustOpen(true)
	tt.Frame()
	tt.Frame()
	if !ex.surfaceCtl.IsOpen(playerSurfaceVideoAdjust) {
		t.Fatalf("picture adjustment did not open: %v", ex.surfaceCtl.Active())
	}
	gear := findRect(t, tt, "播放设置").Center()
	tt.ClickAt(gear)
	tt.Frame()
	if ex.surfaceCtl.IsOpen(playerSurfaceVideoAdjust) || ex.videoAdjustOpen {
		t.Fatal("opening gear left the picture-adjust card open")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()

	// A→B in one click: the open volume card closes when the gear menu opens.
	tt.ClickAt(volBtn)
	tt.Frame()
	tt.ClickAt(gear)
	tt.Frame()
	if ex.surfaceCtl.IsOpen(playerSurfaceVolume) || a.player.volumePopoverOpen {
		t.Fatal("opening gear left the volume card open")
	}
	if !ex.surfaceCtl.IsOpen(playerSurfaceGear) {
		t.Fatalf("gear menu did not become the active surface: %v", ex.surfaceCtl.Active())
	}

	// Hovering neighboring dock buttons never closes the open menu, and with
	// nothing open it never opens any surface.
	sub := findRect(t, tt, "字幕设置").Center()
	tt.MoveTo(sub)
	tt.Frame()
	if !ex.surfaceCtl.IsOpen(playerSurfaceGear) {
		t.Fatal("hovering a neighboring dock button closed the gear menu")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if ex.surfaceCtl.HasActiveSurface() {
		t.Fatal("Escape did not close the gear menu")
	}
	tt.MoveTo(sub)
	tt.Advance(2 * playerControlsIdleTimeout)
	if ex.surfaceCtl.HasActiveSurface() {
		t.Fatal("hover opened a transient surface")
	}

	// Outside click on the video dismisses and never toggles playback.
	tt.ClickAt(volBtn)
	tt.Frame()
	playing := a.player.playing
	tt.ClickAt(ui.Point{X: 480, Y: 280})
	tt.Frame()
	if ex.surfaceCtl.HasActiveSurface() || a.player.volumePopoverOpen {
		t.Fatal("outside video click did not dismiss the volume card")
	}
	if a.player.playing != playing {
		t.Fatal("outside click on the video toggled playback")
	}

	// Escape closes the surface; only the next Escape reaches the window's
	// fullscreen handler, which leaves fullscreen.
	a.player.fullScreen = true
	tt.Frame()
	tt.ClickAt(volBtn)
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if ex.surfaceCtl.HasActiveSurface() || !a.player.fullScreen {
		t.Fatalf("first Escape surface=%v fullscreen=%v, want closed/still fullscreen", ex.surfaceCtl.Active(), a.player.fullScreen)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.player.fullScreen {
		t.Fatal("second Escape did not leave fullscreen")
	}
	a.player.fullScreen = false
	tt.Frame()

	// Blur releases a transient menu without touching a Save/Cancel mode.
	tt.ClickAt(gear)
	tt.Frame()
	if !ex.surfaceCtl.IsOpen(playerSurfaceGear) {
		t.Fatal("gear menu did not open")
	}
	tt.SetWindowActive(false)
	tt.Frame()
	if ex.surfaceCtl.HasActiveSurface() || ex.openMenuActive {
		t.Fatalf("blur left surfaces open: %v menu=%v", ex.surfaceCtl.Active(), ex.openMenuActive)
	}
	tt.SetWindowActive(true)
	tt.Frame()
}

// TestPlayerOverlayAndSliderSurviveChromeUpdates keeps a menu and then a
// captured slider alive across guide, telemetry and cast updates and past the
// idle timeout, commits exactly one action, and proves the chrome fades again
// after dismissal.
func TestPlayerOverlayAndSliderSurviveChromeUpdates(t *testing.T) {
	a, _ := newPlayerUXApp(t)
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	tt.Frame()
	tt.Frame()
	ex := a.playerExtra()

	tt.ClickAt(findRect(t, tt, "播放设置").Center())
	tt.Frame()
	tt.Advance(2 * playerControlsIdleTimeout)
	if !ex.surfaceCtl.IsOpen(playerSurfaceGear) || ex.chrome.hidden {
		t.Fatalf("menu did not hold the chrome: surface=%v hidden=%v", ex.surfaceCtl.Active(), ex.chrome.hidden)
	}
	// Guide, telemetry and cast updates must not remount the open menu.
	ex.guideRev++
	a.publishUI(changePlayerGuide)
	a.player.metrics = &player.StreamMetrics{Width: 1280, Height: 720, FPS: 50, VideoBitrate: 8_000_000}
	a.publishUI(changePlayerChrome)
	a.player.dlnaScanning = true
	a.publishUI(changePlayerChrome)
	tt.Advance(playerControlsIdleTimeout)
	if !ex.surfaceCtl.IsOpen(playerSurfaceGear) || !ex.openMenuActive {
		t.Fatalf("chrome updates closed the menu: surface=%v menu=%v", ex.surfaceCtl.Active(), ex.openMenuActive)
	}
	if err := tt.Click("隐藏控制栏 (H)"); err != nil {
		if err2 := tt.Click("隐藏控制栏"); err2 != nil {
			t.Fatalf("click 隐藏控制栏: %v", err)
		}
	}
	tt.Frame()
	if !a.player.controlsHidden {
		t.Fatal("menu action was not committed exactly once")
	}
	if ex.surfaceCtl.HasActiveSurface() || ex.openMenuActive {
		t.Fatal("menu stayed open after its action")
	}
	tt.Advance(playerControlsIdleTimeout + playerControlsFadeDuration)
	if !ex.chrome.hidden {
		t.Fatal("chrome did not fade after the menu was dismissed")
	}

	// A captured slider holds the chrome through the same updates.
	a.player.controlsHidden = false
	ex.chrome.hidden = false
	tt.Frame()
	tt.ClickAt(findRect(t, tt, "静音").Center())
	tt.Frame()
	slider := findRect(t, tt, "音量")
	p := slider.Center()
	tt.PressButton(p, 0, 1)
	tt.Frame()
	if !ex.surfaceCtl.ShouldHoldChrome() {
		t.Fatal("pressed slider did not hold the chrome")
	}
	ex.guideRev++
	a.publishUI(changePlayerGuide)
	a.player.metrics = &player.StreamMetrics{Width: 640, Height: 360, FPS: 25, VideoBitrate: 1_000_000}
	a.publishUI(changePlayerChrome)
	tt.Advance(2 * playerControlsIdleTimeout)
	if ex.chrome.hidden || !ex.surfaceCtl.IsOpen(playerSurfaceVolume) {
		t.Fatalf("slider capture did not survive updates: hidden=%v surface=%v", ex.chrome.hidden, ex.surfaceCtl.Active())
	}
	tt.ReleaseButton(p, 0)
	tt.Frame()
	tt.ClickAt(ui.Point{X: 480, Y: 280})
	tt.Frame()
	tt.Advance(2 * playerControlsIdleTimeout)
	if !ex.chrome.hidden {
		t.Fatal("chrome did not fade after the slider card was dismissed")
	}
}

// TestPlayerNavShellFiveTabsAndDetachedDock mounts the unified companion body
// and proves the five-tab shell, the detached redock button and the tab bodies
// share one window.
func TestPlayerNavShellFiveTabsAndDetachedDock(t *testing.T) {
	a, _ := newPlayerUXApp(t)
	a.playerNavOpen = true
	a.playerNavDetached = true
	redocked, closed := false, 0
	a.redockPlayerNavFn = func() { redocked = true }
	w := companionTestSignals(a)
	tt := newUITester(t, func() {
		applyAPTVTheme(w, true)
		ui.DynamicOn(func() bool { return true }, func(bool) {
			a.playerNavShellView(w, func() { closed++ })
		})
	}, 420, 640)
	tt.Frame()
	tt.Frame()

	for _, label := range []string{"频道信息", "节目单", "线路", "频道", "投电视"} {
		findRect(t, tt, label)
	}
	tt.ClickAt(findRect(t, tt, "停靠在播放器旁").Center())
	if !redocked {
		t.Fatal("detached companion did not redock")
	}

	tt.ClickAt(findRect(t, tt, "节目单").Center())
	tt.Frame()
	tt.Frame()
	if a.playerNavTab != playerNavTabEPG {
		t.Fatalf("EPG tab click left tab=%v", a.playerNavTab)
	}
	if _, ok := tt.Find("搜索节目"); !ok {
		t.Fatalf("EPG tab body did not render; texts=%q", tt.Texts())
	}

	tt.ClickAt(findRect(t, tt, "频道").Center())
	tt.Frame()
	tt.Frame()
	if a.playerNavTab != playerNavTabChannels {
		t.Fatalf("Channels tab click left tab=%v", a.playerNavTab)
	}
	if _, ok := tt.Find("筛选播放列表频道"); !ok {
		t.Fatalf("Channels tab body did not render; texts=%q", tt.Texts())
	}

	tt.ClickAt(findRect(t, tt, "投电视").Center())
	tt.Frame()
	if a.playerNavTab != playerNavTabCast {
		t.Fatalf("Cast tab click left tab=%v", a.playerNavTab)
	}
	// Leaving Cast stops discovery without ending a cast session.
	a.player.dlnaScanning = true
	tt.ClickAt(findRect(t, tt, "节目单").Center())
	tt.Frame()
	if a.player.dlnaScanning {
		t.Fatal("leaving the Cast tab left DLNA discovery running")
	}

	tt.Key(0, ui.KeyEscape)
	if closed != 1 {
		t.Fatalf("Escape closed the companion %d times, want 1", closed)
	}
}

func newDragPanForTest(state *ui.ScrollState) *layout.DragPan {
	return layout.NewDragPan(layout.DragPanOptions{Axis: layout.PanAxisVertical, ScrollState: state})
}

// TestPlayerCastFallbackToggleClosesPicker covers a native host that declines
// every typed request (fullscreen, no docking room): the first Cast toggle
// opens the in-player DLNA picker, and the second toggle closes it again
// instead of leaving the picker — and its discovery — running.
func TestPlayerCastFallbackToggleClosesPicker(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	rec := &playerNavRecorder{answer: false}
	a.openPlayerNavFn = rec.hook

	a.openPlayerNavOrDrawer(playerNavRequest{Tab: playerNavTabCast, Toggle: true})
	if !a.player.dlnaModalOpen {
		t.Fatal("first declined Cast toggle did not open the picker")
	}
	a.player.dlnaScanning = true
	scanReq := a.player.dlnaScanReqID

	a.openPlayerNavOrDrawer(playerNavRequest{Tab: playerNavTabCast, Toggle: true})
	if a.player.dlnaModalOpen {
		t.Fatal("second declined Cast toggle left the picker open")
	}
	if a.player.dlnaScanning {
		t.Fatal("closing the picker left DLNA discovery running")
	}
	if a.player.dlnaScanReqID <= scanReq {
		t.Fatalf("closing the picker did not cancel discovery: req %d -> %d", scanReq, a.player.dlnaScanReqID)
	}
	if reqs := rec.take(); len(reqs) != 2 || reqs[1].Tab != playerNavTabCast || !reqs[1].Toggle {
		t.Fatalf("native requests = %+v, want two toggled Cast requests", reqs)
	}
}

// checkMenuRowChecked asserts whether the open menu's row with the given label
// is checked. MyGo records the check state on the row itself, so this reads the
// entry rather than a glyph that several rows may show.
func checkMenuRowChecked(t *testing.T, tt *ui.Tester, label string, want bool) {
	t.Helper()
	if got := tt.Checked(label); got != want {
		t.Fatalf("%q checked=%v, want %v; texts=%q", label, got, want, tt.Texts())
	}
}

// TestPlayerMenuTabIndicatorsFollowNativeCompanionAndDrawer proves the gear and
// canvas menus check a tab entry while that tab is open in either
// presentation: the native companion (including one parked for space) or the
// in-player drawer.
func TestPlayerMenuTabIndicatorsFollowNativeCompanionAndDrawer(t *testing.T) {
	a, _ := newPlayerUXApp(t)
	second := model.Channel{model.KeyName: "第二台", model.KeyURL: "https://example.test/live/second.m3u8"}
	second.EnsureKey()
	a.player.playlist = append(a.player.playlist, second)
	a.isPlayerNavVisibleFn = func() (bool, playerNavTab) {
		return a.playerNavOpen, a.playerNavTab
	}
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	tt.Frame()
	tt.Frame()

	// Open the gear menu from its keyboard path (Focus then Enter on the menu
	// button); this is the same trigger route the Escape finding uses.
	openGear := func() {
		if err := tt.Focus("播放设置"); err != nil {
			t.Fatal(err)
		}
		tt.Key(0, ui.KeyEnter)
		tt.Frame()
		if !a.playerExtra().surfaceCtl.IsOpen(playerSurfaceGear) {
			t.Fatalf("gear menu did not open; texts=%q", tt.Texts())
		}
	}
	closeMenu := func() {
		tt.Key(0, ui.KeyEscape)
		tt.Frame()
		if a.playerExtra().surfaceCtl.HasActiveSurface() || a.playerExtra().openMenuActive {
			t.Fatalf("Escape left a menu open: %v", a.playerExtra().surfaceCtl.Active())
		}
	}

	// Channels in the native companion: the gear entry is checked.
	a.playerNavOpen, a.playerNavTab = true, playerNavTabChannels
	a.publishUI(changePlayerChrome)
	tt.Frame()
	openGear()
	checkMenuRowChecked(t, tt, "频道列表", true)
	closeMenu()

	// The in-player drawer is a modal presentation: tickChrome dismisses every
	// overlay while it is open, so the menus cannot be shown over it. The
	// shared indicator helper still reports the drawer's tab, which is what the
	// menu entries read when they can show.
	a.playerNavOpen = false
	a.player.drawerOpen = true
	a.player.drawerTab = int(playerNavTabChannels)
	a.publishUI(changePlayerChrome)
	tt.Frame()
	if !a.playerNavTabPresented(playerNavTabChannels) {
		t.Fatal("an active drawer tab was not reported as presented")
	}
	if a.playerNavTabPresented(playerNavTabEPG) || a.playerNavTabPresented(playerNavTabInfo) {
		t.Fatal("an inactive drawer tab was reported as presented")
	}

	// With neither presentation on that tab nothing is presented or checked.
	a.player.drawerOpen = false
	a.publishUI(changePlayerChrome)
	tt.Frame()
	if a.playerNavTabPresented(playerNavTabChannels) {
		t.Fatal("no presentation is on Channels, but it reported presented")
	}
	openGear()
	checkMenuRowChecked(t, tt, "频道列表", false)
	closeMenu()

	// The canvas menu's 简介 entry follows the native Info tab too.
	a.playerNavTab = playerNavTabInfo
	a.playerNavOpen = true
	a.publishUI(changePlayerChrome)
	tt.Frame()
	tt.RightClickAt(ui.Point{X: 480, Y: 280})
	tt.Frame()
	checkMenuRowChecked(t, tt, "简介", true)
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
}

// TestPlayerNavShellCastTabUpdatesOnScanCompletion proves the unified
// companion's Cast tab repaints its own body when a discovery completes: the
// spinner goes and the discovered device shows without a tab switch.
func TestPlayerNavShellCastTabUpdatesOnScanCompletion(t *testing.T) {
	a, _ := newPlayerUXApp(t)
	a.playerNavOpen, a.playerNavTab = true, playerNavTabCast
	a.isPlayerNavVisibleFn = func() (bool, playerNavTab) { return a.playerNavOpen, a.playerNavTab }
	a.player.dlnaScanning = true
	w := companionTestSignals(a)
	tt := newUITester(t, func() {
		applyAPTVTheme(w, true)
		ui.DynamicOn(func() bool { return true }, func(bool) {
			a.playerNavShellView(w, func() {})
		})
	}, 420, 640)
	tt.Frame()
	tt.Frame()
	if !tt.HasText("正在局域网搜索 UPnP / DLNA 投屏设备...") {
		t.Fatalf("Cast tab did not show the scanning spinner; texts=%q", tt.Texts())
	}

	// The scan finishes while the tab stays open.
	a.player.dlnaScanning = false
	a.player.dlnaDevices = []dlna.Device{{ID: "cast-dev-1", FriendlyName: "客厅电视"}}
	a.publishUI(changePlayerChrome)
	tt.Frame()

	if tt.HasText("正在局域网搜索 UPnP / DLNA 投屏设备...") {
		t.Fatal("Cast tab kept the spinner after the scan completed")
	}
	findRect(t, tt, "客厅电视")
}

// TestPlayerNavShellInfoTabUpdatesOnTelemetry proves the unified companion's
// Info tab repaints the codec and metadata it prints when a new playback
// telemetry snapshot arrives while the tab stays open.
func TestPlayerNavShellInfoTabUpdatesOnTelemetry(t *testing.T) {
	a, _ := newPlayerUXApp(t)
	a.playerNavOpen, a.playerNavTab = true, playerNavTabInfo
	a.isPlayerNavVisibleFn = func() (bool, playerNavTab) { return a.playerNavOpen, a.playerNavTab }
	a.player.metrics = &player.StreamMetrics{
		Width: 1280, Height: 720, FPS: 30, VideoBitrate: 4_000_000,
		VideoCodec: "h264", AudioCodec: "aac", AudioChannels: 2, AudioSampleRate: 48000,
	}
	w := companionTestSignals(a)
	tt := newUITester(t, func() {
		applyAPTVTheme(w, true)
		ui.DynamicOn(func() bool { return true }, func(bool) {
			a.playerNavShellView(w, func() {})
		})
	}, 420, 640)
	tt.Frame()
	tt.Frame()
	findRect(t, tt, "H.264")

	// A probe upgrade while the tab stays open must repaint the codec.
	a.player.metrics = &player.StreamMetrics{
		Width: 1920, Height: 1080, FPS: 50, VideoBitrate: 9_000_000,
		VideoCodec: "hevc", AudioCodec: "eac3", AudioChannels: 6, AudioSampleRate: 48000,
	}
	a.publishUI(changePlayerChrome)
	tt.Frame()

	if tt.HasText("H.264") {
		t.Fatal("Info tab kept the old codec after the telemetry update")
	}
	findRect(t, tt, "HEVC")
}

// TestPlayerCastPaneDragPansInsteadOfRescan covers the Cast pane's interactive
// buttons: a drag that starts on 重新搜索 (or a device's 投屏) pans the pane and
// never fires the button, while a press under the drag threshold still clicks.
func TestPlayerCastPaneDragPansInsteadOfRescan(t *testing.T) {
	a, _ := newPlayerUXApp(t)
	// Six devices make the standalone Cast pane overflow a 300-DIP viewport,
	// so the drag has somewhere to pan.
	for i := range 6 {
		a.player.dlnaDevices = append(a.player.dlnaDevices, dlna.Device{
			ID: fmt.Sprintf("cast-dev-%d", i), FriendlyName: fmt.Sprintf("电视 %02d", i),
		})
	}
	state := a.playerExtra().navScrollState("pw-cast-pan-test")
	pan := layout.NewDragPan(layout.DragPanOptions{Axis: layout.PanAxisVertical, ScrollState: state})
	tt := newUITester(t, func() {
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			layout.ScrollArea(layout.ScrollAreaProps{State: state}, func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(12, 14, 18, 14), s.Gap(10)).Children(func() {
					a.renderPlayerDLNABodyLang(false, 0, true, i18n.ResolveLanguage(a.settings.language), pan)
				})
			}, layout.WithDragPan(true)).Style(s.Grow(1), s.Width(s.Fill), s.MinHeight(0))
		})
	}, 380, 300)
	tt.Frame()
	tt.Frame()
	if state.MaxY() <= 0 {
		t.Fatalf("Cast pane did not overflow at 300 DIPs (MaxY=%v)", state.MaxY())
	}
	rescan := findRect(t, tt, "重新搜索")
	p := rescan.Center()
	before := state.Y()
	reqBefore := a.player.dlnaScanReqID

	// Press on 重新搜索, drag 45 DIPs up and back, release: the pane pans
	// with the pointer and returns, and no rescan starts.
	tt.PressButton(p, 0, 1)
	tt.MoveTo(ui.Point{X: p.X, Y: p.Y - 45})
	if state.Y() <= before {
		t.Fatalf("45-DIP drag did not pan the Cast pane: before=%v after=%v", before, state.Y())
	}
	tt.MoveTo(p)
	tt.ReleaseButton(p, 0)
	if y := state.Y(); y != before {
		t.Fatalf("drag returning to its start left Y=%v, want %v", y, before)
	}
	if got := a.player.dlnaScanReqID; got != reqBefore {
		t.Fatalf("drag on 重新搜索 started a scan: req %d -> %d", reqBefore, got)
	}

	// A press that moves less than the threshold still clicks.
	p = findRect(t, tt, "重新搜索").Center()
	tt.PressButton(p, 0, 1)
	tt.MoveTo(ui.Point{X: p.X, Y: p.Y - 3})
	tt.ReleaseButton(p, 0)
	if got := a.player.dlnaScanReqID; got <= reqBefore {
		t.Fatalf("sub-threshold press did not rescan: req %d -> %d", reqBefore, got)
	}

	// A drag that starts on a device's 投屏 button pans the same pane too.
	cast := findRect(t, tt, "投屏").Center()
	before = state.Y()
	castState := a.player.dlnaStatus.State
	tt.PressButton(cast, 0, 1)
	tt.MoveTo(ui.Point{X: cast.X, Y: cast.Y - 45})
	if state.Y() <= before {
		t.Fatalf("45-DIP drag on 投屏 did not pan the Cast pane: before=%v after=%v", before, state.Y())
	}
	tt.MoveTo(cast)
	tt.ReleaseButton(cast, 0)
	if y := state.Y(); y != before {
		t.Fatalf("投屏 drag returning to its start left Y=%v, want %v", y, before)
	}
	if got := a.player.dlnaStatus.State; got != castState {
		t.Fatalf("drag on 投屏 started a cast: state %q -> %q", castState, got)
	}
}

// TestPlayerCanvasMenuOwnsSurfaceAndWindowLifecycle proves the picture's
// right-click menu takes part in the single-owner surface state: opening it
// closes the picture-adjust card, and window blur, window hide and a route
// source change all dismiss it.
func TestPlayerCanvasMenuOwnsSurfaceAndWindowLifecycle(t *testing.T) {
	a, _ := newPlayerUXApp(t)
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	tt.Frame()
	tt.Frame()
	ex := a.playerExtra()
	video := ui.Point{X: 480, Y: 280}

	a.setPlayerVideoAdjustOpen(true)
	tt.Frame()
	tt.Frame()
	if !ex.surfaceCtl.IsOpen(playerSurfaceVideoAdjust) {
		t.Fatal("picture adjustment did not open")
	}
	tt.RightClickAt(video)
	tt.Frame()
	if ex.surfaceCtl.IsOpen(playerSurfaceVideoAdjust) || ex.videoAdjustOpen {
		t.Fatal("opening the canvas menu left picture adjustment open")
	}
	if !tt.HasText("定时关闭") || !ex.surfaceCtl.IsOpen(playerSurfaceCanvas) {
		t.Fatalf("canvas menu did not open as the active surface: %v", ex.surfaceCtl.Active())
	}

	// Window blur dismisses it.
	tt.SetWindowActive(false)
	tt.Frame()
	if tt.HasText("定时关闭") || ex.surfaceCtl.HasActiveSurface() {
		t.Fatalf("blur left the canvas menu open: %v", ex.surfaceCtl.Active())
	}
	tt.SetWindowActive(true)
	tt.Frame()

	// A route (source) change dismisses it.
	tt.RightClickAt(video)
	tt.Frame()
	if !tt.HasText("定时关闭") {
		t.Fatal("canvas menu did not reopen")
	}
	a.resetPlayerRouteControls()
	a.publishUI(changePlayerChrome)
	tt.Frame()
	if tt.HasText("定时关闭") || ex.surfaceCtl.HasActiveSurface() {
		t.Fatalf("route change left the canvas menu open: %v", ex.surfaceCtl.Active())
	}

	// Hiding the window dismisses it.
	tt.RightClickAt(video)
	tt.Frame()
	if !tt.HasText("定时关闭") {
		t.Fatal("canvas menu did not reopen before hide")
	}
	tt.SetWindowHidden(true)
	tt.Frame()
	if tt.HasText("定时关闭") || ex.surfaceCtl.HasActiveSurface() {
		t.Fatalf("hide left the canvas menu open: %v", ex.surfaceCtl.Active())
	}
	tt.SetWindowHidden(false)
	tt.Frame()
}

// TestPlayerGearSubmenuEscapeClosesOneLevel reproduces the fullscreen gear
// submenu walk: with no selectable audio track, Escape closes only the Audio
// submenu, the next Escape closes the gear menu and returns focus to its
// trigger, and only the third Escape leaves fullscreen.
func TestPlayerGearSubmenuEscapeClosesOneLevel(t *testing.T) {
	a, _ := newPlayerUXApp(t)
	// No audio tracks: the Audio submenu shows the implicit default.
	a.player.metrics = nil
	a.player.fullScreen = true
	tt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	tt.Frame()
	tt.Frame()
	ex := a.playerExtra()

	if err := tt.Focus("播放设置"); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if !ex.surfaceCtl.IsOpen(playerSurfaceGear) {
		t.Fatal("Enter on the gear trigger did not open the gear menu")
	}
	tt.Key(0, ui.KeyDown)
	tt.Frame()
	tt.Key(0, ui.KeyRight)
	tt.Frame()
	if !tt.HasText("当前媒体没有可切换的音轨") && !tt.HasText("默认音轨") {
		t.Fatalf("Audio submenu did not open; texts=%q", tt.Texts())
	}

	// First Escape: only the Audio submenu closes; the gear menu stays.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !ex.surfaceCtl.IsOpen(playerSurfaceGear) || !ex.openMenuActive {
		t.Fatalf("first Escape closed the whole gear menu (surface=%v menu=%v)", ex.surfaceCtl.Active(), ex.openMenuActive)
	}

	// Second Escape: the gear menu closes and focus returns to its trigger.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if ex.surfaceCtl.HasActiveSurface() || ex.openMenuActive {
		t.Fatalf("second Escape left the gear menu open: %v", ex.surfaceCtl.Active())
	}
	if !tt.Focused("播放设置") {
		t.Fatal("closing the gear menu did not restore focus to its trigger")
	}

	// Third Escape: with nothing open, fullscreen is the last to go.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.player.fullScreen {
		t.Fatal("third Escape did not leave fullscreen")
	}
}
