package main

import (
	"errors"
	"image"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/player"
)

type round56FiniteVideoDecoder struct {
	mu       sync.Mutex
	emitted  bool
	duration time.Duration
}

func (d *round56FiniteVideoDecoder) Next() (ui.VideoFrame, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.emitted {
		return ui.VideoFrame{}, io.EOF
	}
	d.emitted = true
	return ui.VideoFrame{
		Image:    image.NewRGBA(image.Rect(0, 0, 16, 16)),
		Duration: 10 * time.Millisecond,
	}, nil
}

func (d *round56FiniteVideoDecoder) Rewind() error {
	d.mu.Lock()
	d.emitted = false
	d.mu.Unlock()
	return nil
}

func (d *round56FiniteVideoDecoder) Duration() time.Duration {
	if d.duration > 0 {
		return d.duration
	}
	return 10 * time.Millisecond
}

func newRound56EndedVideoPlayer(t *testing.T) *ui.VideoPlayer {
	t.Helper()
	vp, err := ui.NewVideoPlayer(&round56FiniteVideoDecoder{duration: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewVideoPlayer: %v", err)
	}
	t.Cleanup(vp.Close)
	view := ui.NewTester(func(c *ui.Context) {
		ui.Video(c.Key("probe-ended-video"), vp).Fill()
	}, 120, 80)
	view.Frame()
	deadline := time.Now().Add(2 * time.Second)
	for !vp.Ended() && time.Now().Before(deadline) {
		view.Advance(25 * time.Millisecond)
		view.Frame()
		time.Sleep(5 * time.Millisecond)
	}
	if !vp.Ended() {
		t.Fatal("finite video player did not reach Ended state")
	}
	return vp
}

func TestRound56PlayerParityArrowShortcutsGuardedByFilterAndDLNAModal(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }

	playlist := []model.Channel{
		{model.KeyName: "CH-1", model.KeyURL: "http://example.test/1.m3u8"},
		{model.KeyName: "CH-2", model.KeyURL: "http://example.test/2.m3u8"},
		{model.KeyName: "CH-3", model.KeyURL: "http://example.test/3.m3u8"},
	}
	a.openChannelInPlayerFromConfig("", playlist[0], playlist, 0)

	view := ui.NewTester(func(c *ui.Context) {
		a.playerView(c, nil)
	}, 960, 620)
	view.Frame()

	// Baseline: Down arrow switches to CH-2.
	view.Key(0, ui.KeyDown)
	if a.player.playlistIdx != 1 {
		t.Fatalf("baseline KeyDown playlistIdx = %d; want 1", a.player.playlistIdx)
	}

	// Guard 1: When DLNA modal is open, Up/Down must not switch channels.
	a.player.dlnaModalOpen = true
	view.Frame()
	view.Key(0, ui.KeyDown)
	view.Key(0, ui.KeyUp)
	if a.player.playlistIdx != 1 {
		t.Fatalf("DLNA modal open allowed arrow switch: playlistIdx = %d; want 1", a.player.playlistIdx)
	}
	a.player.dlnaModalOpen = false
	view.Frame()

	// Guard 2: When channel-list drawer filter input is focused, Up/Down must not switch channels.
	a.player.drawerOpen = true
	a.player.drawerTab = 3
	view.Frame()
	if err := view.Click("筛选播放列表频道"); err != nil {
		t.Fatalf("focus drawer filter input: %v", err)
	}
	view.Frame()
	if !a.playerExtra().filterFocused {
		t.Fatal("expected drawer filter input to be marked focused after click")
	}
	view.Key(0, ui.KeyDown)
	view.Key(0, ui.KeyUp)
	if a.player.playlistIdx != 1 {
		t.Fatalf("focused drawer filter allowed arrow switch: playlistIdx = %d; want 1", a.player.playlistIdx)
	}

	// Regression R10 #3: Leaving focus while drawer stays open on tab 3 must NOT suppress the very next arrow shortcut.
	if err := view.Click("播放列表"); err != nil {
		// Fall back to clicking the video canvas area outside the drawer to blur the filter input.
		view.ClickAt(120, 260)
	}
	view.Frame()
	if a.playerExtra().filterFocused {
		t.Fatal("expected drawer filter input to lose focus after clicking outside")
	}
	view.Key(0, ui.KeyDown)
	if a.player.playlistIdx != 2 {
		t.Fatalf("first KeyDown after leaving filter focus was suppressed: playlistIdx = %d; want 2", a.player.playlistIdx)
	}

	// Closing drawer keeps arrow channel switching working.
	a.player.drawerOpen = false
	view.Frame()
	view.Key(0, ui.KeyUp)
	if a.player.playlistIdx != 1 {
		t.Fatalf("KeyUp after closing drawer playlistIdx = %d; want 1", a.player.playlistIdx)
	}
}

func TestRound56PlayerParityCatchupEndedContinuationAndBackToLive(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	prog1 := epg.Programme{
		Title: "早间新闻",
		Start: now.Add(-2 * time.Hour),
		Stop:  now.Add(-1 * time.Hour),
	}
	prog2 := epg.Programme{
		Title: "午间剧场",
		Start: now.Add(-1 * time.Hour),
		Stop:  now.Add(-10 * time.Minute),
	}
	progFuture := epg.Programme{
		Title: "晚间预告",
		Start: now.Add(1 * time.Hour),
		Stop:  now.Add(2 * time.Hour),
	}
	progLive := epg.Programme{
		Title: "正在播出",
		Start: now.Add(-5 * time.Minute),
		Stop:  now.Add(30 * time.Minute),
	}

	setupApp := func(t *testing.T, progs []epg.Programme) *app {
		t.Helper()
		a := newTestAppWithStore(t)
		a.disableVideoOpen = true
		a.dispatchFn = func(fn func()) { fn() }
		ch := model.Channel{
			model.KeyName:          "CCTV-1",
			model.KeyURL:           "http://example.test/live.m3u8",
			model.KeyCatchup:       "default",
			model.KeyCatchupSource: "http://example.test/catchup.m3u8?start=${(b)yyyyMMddHHmmss}&end=${(e)yyyyMMddHHmmss}",
		}
		a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
		a.player.epgResult = &epg.LookupResult{Programs: progs}
		return a
	}

	t.Run("continues to next started programme when catchup ends", func(t *testing.T) {
		a := setupApp(t, []epg.Programme{prog1, prog2, progFuture})
		a.startCatchupPlaybackWithEffectiveStop(prog1, prog1.Stop)
		if a.player.lookback == nil || a.player.lookback.ProgramTitle != prog1.Title {
			t.Fatalf("initial lookback = %+v; want %q", a.player.lookback, prog1.Title)
		}
		vp := newRound56EndedVideoPlayer(t)
		a.player.video = vp
		a.player.videoReqID = a.player.loadReqID

		view := ui.NewTester(func(c *ui.Context) {
			a.playerView(c, nil)
		}, 900, 560)
		view.Frame()
		reqAfter := a.player.loadReqID
		if a.player.lookback == nil || a.player.lookback.ProgramTitle != prog2.Title {
			t.Fatalf("after prog1 ended, lookback = %+v; want %q", a.player.lookback, prog2.Title)
		}
		// Repeated frames must not loop or restart again for the same ended video.
		view.Frame()
		if a.player.loadReqID != reqAfter {
			t.Fatalf("loadReqID looped from %d to %d", reqAfter, a.player.loadReqID)
		}
	})

	t.Run("exits to live when no next started programme exists", func(t *testing.T) {
		a := setupApp(t, []epg.Programme{prog1, prog2, progFuture})
		a.startCatchupPlaybackWithEffectiveStop(prog2, prog2.Stop)
		vp := newRound56EndedVideoPlayer(t)
		a.player.video = vp
		a.player.videoReqID = a.player.loadReqID

		view := ui.NewTester(func(c *ui.Context) {
			a.playerView(c, nil)
		}, 900, 560)
		view.Frame()
		if a.player.lookback != nil {
			t.Fatalf("expected exitCatchupToLive when only future programme remains, got %+v", a.player.lookback)
		}
	})

	t.Run("exits to live when FollowsLiveTimeline is true", func(t *testing.T) {
		a := setupApp(t, []epg.Programme{prog1, progLive, progFuture})
		a.startCatchupPlaybackWithEffectiveStop(progLive, progLive.Stop)
		if a.player.lookback == nil || !a.player.lookback.FollowsLiveTimeline {
			t.Fatalf("expected FollowsLiveTimeline=true, got %+v", a.player.lookback)
		}
		vp := newRound56EndedVideoPlayer(t)
		a.player.video = vp
		a.player.videoReqID = a.player.loadReqID

		view := ui.NewTester(func(c *ui.Context) {
			a.playerView(c, nil)
		}, 900, 560)
		view.Frame()
		if a.player.lookback != nil {
			t.Fatalf("expected exitCatchupToLive for FollowsLiveTimeline catchup, got %+v", a.player.lookback)
		}
	})

	t.Run("falls back to live when next catchup URL cannot be built", func(t *testing.T) {
		a := setupApp(t, []epg.Programme{prog1, prog2, progFuture})
		if !a.startCatchupPlaybackWithEffectiveStop(prog1, prog1.Stop) {
			t.Fatal("expected initial catchup playback to start")
		}
		// Remove catchup rules so building the continuation URL for prog2 fails.
		delete(a.player.channel, model.KeyCatchup)
		delete(a.player.channel, model.KeyCatchupSource)
		vp := newRound56EndedVideoPlayer(t)
		a.player.video = vp
		a.player.videoReqID = a.player.loadReqID

		view := ui.NewTester(func(c *ui.Context) {
			a.playerView(c, nil)
		}, 900, 560)
		view.Frame()
		if a.player.lookback != nil {
			t.Fatalf("expected fallback to live when continuation catchup URL fails, got %+v", a.player.lookback)
		}
	})
}

func TestRound56PlayerParityIdleAutoHideAndWake(t *testing.T) {
	// Headless fixture that renders playerView directly without starting interactive playback keeps zero lastInteraction visible.
	headless := newTestAppWithStore(t)
	headless.settings.language = "简体中文"
	headless.player.channel = model.Channel{model.KeyName: "Headless", model.KeyURL: "http://example.test/live.m3u8"}
	headless.player.playing = true
	headlessView := ui.NewTester(func(c *ui.Context) {
		headless.playerView(c, nil)
	}, 900, 560)
	headlessView.Frame()
	if !headless.playerExtra().lastInteraction.IsZero() || headless.playerControlsHidden() || !headlessView.HasText("直播") {
		t.Fatalf("direct headless fixture should keep zero lastInteraction and visible controls (last=%v hidden=%v)",
			headless.playerExtra().lastInteraction, headless.playerControlsHidden())
	}

	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }

	ch := model.Channel{model.KeyName: "IdleTest", model.KeyURL: "http://example.test/live.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	// Starting playback arms auto-hide immediately even if the user never moves the mouse.
	if a.playerExtra().lastInteraction.IsZero() {
		t.Fatal("expected startPlayerPlayback to arm lastInteraction for idle auto-hide")
	}

	view := ui.NewTester(func(c *ui.Context) {
		a.playerView(c, nil)
	}, 900, 560)
	view.Frame()

	// Freshly launched playback keeps controls visible before 3s timeout.
	if a.playerControlsHidden() || !view.HasText("直播") {
		t.Fatalf("controls should remain visible immediately after launch (texts=%v)", view.Texts())
	}

	// Simulate idle >= 3s while playing -> controls auto-hide.
	a.setPlayerLastInteractionForTest(time.Now().Add(-4 * time.Second))
	view.Frame()
	if !a.playerControlsAutoHidden() || !a.playerControlsHidden() || view.HasText("直播") {
		t.Fatalf("expected controls to auto-hide after 3s idle (texts=%v)", view.Texts())
	}

	// Never auto-hide while paused; resuming re-arms lastInteraction.
	a.setPlayerPlaying(false)
	view.Frame()
	if a.playerControlsHidden() || !view.HasText("直播") {
		t.Fatal("controls should remain visible while paused")
	}
	a.setPlayerLastInteractionForTest(time.Now().Add(-4 * time.Second))
	a.setPlayerPlaying(true)
	if time.Since(a.playerExtra().lastInteraction) >= playerControlsIdleTimeout {
		t.Fatal("resuming playback should re-arm lastInteraction")
	}
	a.setPlayerLastInteractionForTest(time.Now().Add(-4 * time.Second))

	// Never auto-hide while drawer, miniMode, or DLNA modal is open.
	a.player.drawerOpen = true
	view.Frame()
	if a.playerControlsHidden() {
		t.Fatal("controls should remain visible while drawer is open")
	}
	a.player.drawerOpen = false

	// Mini mode also auto-hides controls after 3s idle so the dock doesn't cover 21% of a compact window.
	a.player.miniMode = true
	view.Frame()
	if !a.playerControlsHidden() {
		t.Fatal("controls should auto-hide in mini mode after 3s idle")
	}
	a.player.miniMode = false

	a.player.dlnaModalOpen = true
	view.Frame()
	if a.playerControlsHidden() {
		t.Fatal("controls should remain visible while DLNA modal is open")
	}
	a.player.dlnaModalOpen = false

	// Confirm auto-hidden again, then wake on FIRST pointer observation.
	view.Frame()
	if !a.playerControlsHidden() {
		t.Fatal("expected controls to re-hide when overlays close and idle >= 3s")
	}
	view.Move(320, 240)
	view.Frame()
	if a.playerControlsHidden() || !view.HasText("直播") {
		t.Fatalf("first pointer move should wake auto-hidden controls (texts=%v)", view.Texts())
	}

	// Age idle again, then wake on an ARBITRARY non-shortcut key press (ui.KeyA).
	a.setPlayerLastInteractionForTest(time.Now().Add(-4 * time.Second))
	view.Frame()
	if !a.playerControlsHidden() {
		t.Fatal("expected controls to auto-hide before arbitrary key wake")
	}
	view.Key(0, ui.KeyA)
	view.Frame()
	if a.playerControlsHidden() || !view.HasText("直播") {
		t.Fatalf("arbitrary key event should wake auto-hidden controls (texts=%v)", view.Texts())
	}

	// Hovering over bottom transport controls suspends auto-hiding even after idle >= 3s.
	playBtn, ok := view.AccessByRole(ui.RoleButton, "暂停")
	if !ok {
		t.Fatal("expected 暂停 transport button in bottom overlay dock")
	}
	cx := playBtn.Bounds.X + playBtn.Bounds.W/2
	cy := playBtn.Bounds.Y + playBtn.Bounds.H/2
	view.Move(cx, cy)
	view.Frame()
	if !a.playerExtra().controlsHovered {
		t.Fatalf("expected controlsHovered=true while hovering transport button at (%.1f, %.1f)", cx, cy)
	}
	a.setPlayerLastInteractionForTest(time.Now().Add(-4 * time.Second))
	view.Frame()
	if a.playerControlsHidden() || !view.HasText("直播") {
		t.Fatal("controls must NOT auto-hide while pointer rests over transport controls")
	}

	// Moving pointer off controls re-arms the 3s countdown (stays visible immediately, then hides after 3s).
	view.Move(320, 220)
	view.Frame()
	if a.playerExtra().controlsHovered {
		t.Fatal("expected controlsHovered=false after pointer leaves controls")
	}
	if a.playerControlsHidden() || !view.HasText("直播") {
		t.Fatal("controls should remain visible immediately after pointer leaves (re-armed 3s countdown)")
	}
	a.setPlayerLastInteractionForTest(time.Now().Add(-4 * time.Second))
	view.Frame()
	if !a.playerControlsHidden() {
		t.Fatal("expected controls to auto-hide 3s after pointer leaves controls")
	}
}

func TestRound56PlayerParityEPGAddCalendarButton(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.disableVideoOpen = true
	dispatched := make(chan func(), 4)
	a.dispatchFn = func(fn func()) {
		dispatched <- fn
	}

	origOpen := openEPGCalendarFile
	t.Cleanup(func() { openEPGCalendarFile = origOpen })

	openedCh := make(chan string, 2)
	var openErr error
	var openErrMu sync.Mutex
	openEPGCalendarFile = func(path string) error {
		openedCh <- path
		openErrMu.Lock()
		defer openErrMu.Unlock()
		return openErr
	}

	ch := model.Channel{model.KeyName: "新闻频道", model.KeyURL: "http://example.test/news.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	now := time.Now().Truncate(time.Minute)
	futureProg := epg.Programme{
		Title: "晚间焦点访谈",
		Desc:  "深度报道",
		Start: now.Add(2 * time.Hour),
		Stop:  now.Add(3 * time.Hour),
	}
	a.player.epgResult = &epg.LookupResult{
		Programs: []epg.Programme{futureProg},
	}
	a.player.drawerOpen = true
	a.player.drawerTab = 1

	view := ui.NewTester(func(c *ui.Context) {
		a.playerView(c, nil)
	}, 960, 620)
	view.Frame()

	if !view.HasText("加日历") {
		t.Fatalf("expected 加日历 button for upcoming EPG programme, texts=%v", view.Texts())
	}
	if err := view.Click("加日历"); err != nil {
		t.Fatalf("click 加日历: %v", err)
	}

	var icsPath string
	select {
	case icsPath = <-openedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for openEPGCalendarFile hook")
	}
	t.Cleanup(func() { _ = os.Remove(icsPath) })

	raw, err := os.ReadFile(icsPath)
	if err != nil {
		t.Fatalf("read generated .ics file %q: %v", icsPath, err)
	}
	ics := string(raw)
	for _, want := range []string{"BEGIN:VCALENDAR", "BEGIN:VEVENT", "晚间焦点访谈"} {
		if !strings.Contains(ics, want) {
			t.Fatalf("generated .ics missing %q:\n%s", want, ics)
		}
	}

	select {
	case fn := <-dispatched:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for dispatched calendar success toast")
	}
	if len(a.pendingToasts) == 0 || !strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, "已在日历中打开提醒：晚间焦点访谈") || a.pendingToasts[len(a.pendingToasts)-1].Type == "error" {
		t.Fatalf("pendingToasts = %+v; want honest opened-in-calendar toast", a.pendingToasts)
	}
	a.pendingToasts = nil

	// Error path when OS calendar opener fails.
	openErrMu.Lock()
	openErr = errors.New("calendar unavailable")
	openErrMu.Unlock()
	if err := view.Click("加日历"); err != nil {
		t.Fatalf("second click 加日历: %v", err)
	}
	select {
	case p := <-openedCh:
		t.Cleanup(func() { _ = os.Remove(p) })
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second openEPGCalendarFile call")
	}
	select {
	case fn := <-dispatched:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for dispatched calendar error toast")
	}
	if len(a.pendingToasts) == 0 || !strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, "打开系统日历失败") || a.pendingToasts[len(a.pendingToasts)-1].Type != "error" {
		t.Fatalf("error pendingToasts = %+v; want calendar error toast", a.pendingToasts)
	}

	// Regression R10 #6: English 340-DIP drawer with live + catchup + copy + Add to Calendar must NOT clip and must translate toasts.
	openErrMu.Lock()
	openErr = nil
	openErrMu.Unlock()
	a.settings.language = "English"
	a.player.channel[model.KeyCatchup] = "default"
	a.player.channel[model.KeyCatchupSource] = "http://example.test/c.m3u8?start=${(b)yyyyMMddHHmmss}&end=${(e)yyyyMMddHHmmss}"
	a.player.epgResult = &epg.LookupResult{
		Programs: []epg.Programme{{
			Title: "Evening Live News",
			Start: now.Add(-10 * time.Minute),
			Stop:  now.Add(20 * time.Minute),
		}},
	}
	a.pendingToasts = nil
	view.Frame()

	calBtn, ok := view.AccessByRole(ui.RoleButton, "Add to Calendar")
	if !ok {
		t.Fatalf("expected Add to Calendar button in English EPG drawer, texts=%v", view.Texts())
	}
	if calBtn.Bounds.W <= 0 || calBtn.Bounds.X+calBtn.Bounds.W > 960 {
		t.Fatalf("Add to Calendar button clipped outside viewport: bounds=%+v", calBtn.Bounds)
	}
	if err := view.Click("Add to Calendar"); err != nil {
		t.Fatalf("click Add to Calendar: %v", err)
	}
	select {
	case p := <-openedCh:
		t.Cleanup(func() { _ = os.Remove(p) })
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for English calendar opener")
	}
	select {
	case fn := <-dispatched:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for English calendar toast")
	}
	if len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Title != "Opened reminder in Calendar: Evening Live News" {
		t.Fatalf("English calendar toast = %+v; want Opened reminder in Calendar: Evening Live News", a.pendingToasts)
	}
}

func TestRound56PlayerParityASRUnselectedNoMandarinFallback(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }

	if a.settings.asrModelName != "未选择" {
		t.Fatalf("default asrModelName = %q; want 未选择", a.settings.asrModelName)
	}
	if got := a.selectedASRModelID(); got != "" {
		t.Fatalf("selectedASRModelID() for 未选择 = %q; want empty", got)
	}

	a.settings.asrModelName = "不存在的模型"
	if got := a.selectedASRModelID(); got != "" {
		t.Fatalf("selectedASRModelID() for unknown model = %q; want empty", got)
	}

	a.settings.asrModelName = "中文流式"
	if got := a.selectedASRModelID(); got != "mandarin" {
		t.Fatalf("selectedASRModelID() for 中文流式 = %q; want mandarin", got)
	}
	a.settings.asrModelName = ""
	if got := a.selectedASRModelID(); got != "mandarin" {
		t.Fatalf("selectedASRModelID() for legacy empty = %q; want mandarin", got)
	}

	// Explicit "未选择" surfaces clear error status & toast and does not start capture goroutine.
	a.settings.asrModelName = "未选择"
	a.player.channel = model.Channel{model.KeyName: "LiveASR", model.KeyURL: "http://example.test/live.m3u8"}
	a.player.subtitleMode = 2
	a.pendingToasts = nil
	a.startLiveSubtitleSession("http://127.0.0.1:1/live.m3u8", "", nil, 0, a.player.loadReqID)

	if a.player.subASRCancel != nil {
		t.Fatal("unselected ASR model should not spawn background capture goroutine")
	}
	if a.player.subSession == nil {
		t.Fatal("expected subSession handle to be created for session lifecycle compatibility")
	}
	if !strings.Contains(a.player.subStatus, "未选择模型或模型未安装") {
		t.Fatalf("subStatus = %q; want 未选择模型或模型未安装", a.player.subStatus)
	}
	if len(a.pendingToasts) == 0 || !strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, "未选择模型或模型未安装") || a.pendingToasts[len(a.pendingToasts)-1].Type != "error" {
		t.Fatalf("pendingToasts = %+v; want error notice 未选择模型或模型未安装", a.pendingToasts)
	}
}

func TestRound56PlayerParityEPGDiagnosticsStatesAndHints(t *testing.T) {
	// Verify all 5 named per-source attempt states.
	if got := epgAttemptStateLabel(true, epg.AttemptResult{}, false); got != "重新加载中" {
		t.Fatalf("loading label = %q; want 重新加载中", got)
	}
	if got := epgAttemptStateLabel(false, epg.AttemptResult{}, false); got != "未尝试" {
		t.Fatalf("unattempted label = %q; want 未尝试", got)
	}
	if got := epgAttemptStateLabel(false, epg.AttemptResult{}, true); got != "跳过" {
		t.Fatalf("skipped label = %q; want 跳过", got)
	}
	if got := epgAttemptStateLabel(false, epg.AttemptResult{Attempted: true, Success: true, ProgramCount: 12, Duration: 80 * time.Millisecond}, false); !strings.Contains(got, "已加载") || !strings.Contains(got, "成功") {
		t.Fatalf("success label = %q; want 已加载/成功", got)
	}
	if got := epgAttemptStateLabel(false, epg.AttemptResult{Attempted: true, Success: false, Error: "HTTP 502"}, false); !strings.Contains(got, "失败") || !strings.Contains(got, "HTTP 502") {
		t.Fatalf("failure label = %q; want 失败：HTTP 502", got)
	}

	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.disableVideoOpen = true
	ch := model.Channel{model.KeyName: "EPGDiag", model.KeyURL: "http://example.test/live.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	a.player.drawerOpen = true
	a.player.drawerTab = 1
	a.player.epgDiagOpen = true

	view := ui.NewTester(func(c *ui.Context) {
		a.playerView(c, nil)
	}, 960, 680)

	// Case 1: Reloading shows 重新加载中 and does not show failure hints.
	a.player.epgLoading = true
	a.player.epgResult = &epg.LookupResult{
		Attempts: []epg.AttemptResult{
			{SourceURL: "http://epg.example.test/1.xml", Attempted: true, Success: false, Error: "timeout"},
		},
	}
	view.Frame()
	if !view.HasText("重新加载中") {
		t.Fatalf("expected 重新加载中 while loading, texts=%v", view.Texts())
	}
	if view.HasText("排查建议") {
		t.Fatal("should not display failure hints while reloading")
	}

	// Case 2: Finished with 0 programmes and a failed attempt + unattempted backup -> shows states + 4 hints.
	a.player.epgLoading = false
	a.player.epgResult = &epg.LookupResult{
		Attempts: []epg.AttemptResult{
			{SourceURL: "http://epg.example.test/1.xml", Attempted: true, Success: false, Error: "timeout"},
			{SourceURL: "http://epg.example.test/2.xml", Attempted: false},
		},
	}
	view.Frame()
	joined := strings.Join(view.Texts(), "\n")
	for _, want := range []string{"失败：timeout", "未尝试", "排查建议", "tvg-id", "可达性", "时区", "缓存"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("diagnostics view missing %q; texts=%v", want, view.Texts())
		}
	}

	// Case 3: Succeeded on first source, skipped second -> shows 已加载/成功 and 跳过, hides hints.
	now := time.Now()
	a.player.epgResult = &epg.LookupResult{
		Programs: []epg.Programme{{Title: "新闻", Start: now.Add(-10 * time.Minute), Stop: now.Add(20 * time.Minute)}},
		Attempts: []epg.AttemptResult{
			{SourceURL: "http://epg.example.test/1.xml", Attempted: true, Success: true, ProgramCount: 1, Duration: 25 * time.Millisecond},
			{SourceURL: "http://epg.example.test/2.xml", Attempted: false},
		},
	}
	view.Frame()
	joined = strings.Join(view.Texts(), "\n")
	if !strings.Contains(joined, "已加载") || !strings.Contains(joined, "跳过") {
		t.Fatalf("expected 已加载 and 跳过 on matched EPG, texts=%v", view.Texts())
	}
	if strings.Contains(joined, "排查建议") {
		t.Fatal("should not show failure hints when programmes loaded")
	}

	// Case 4 (R10 #7): When every attempt was skipped or unattempted (none failed), hide failure hints.
	a.player.epgResult = &epg.LookupResult{
		Attempts: []epg.AttemptResult{
			{SourceURL: "http://epg.example.test/1.xml", Attempted: false, Error: "disabled"},
			{SourceURL: "http://epg.example.test/2.xml", Attempted: false},
		},
	}
	view.Frame()
	joined = strings.Join(view.Texts(), "\n")
	if strings.Contains(joined, "排查建议") {
		t.Fatalf("should NOT display failure hints when every source was skipped/unattempted; texts=%v", view.Texts())
	}

	// Case 5 (R10 #7): English language translates all 5 state labels and 4 hints.
	a.settings.language = "English"
	if got := epgAttemptStateLabelForLang("English", true, epg.AttemptResult{}, false); got != "Reloading" {
		t.Fatalf("English loading label = %q; want Reloading", got)
	}
	if got := epgAttemptStateLabelForLang("English", false, epg.AttemptResult{}, false); got != "Not attempted" {
		t.Fatalf("English unattempted label = %q; want Not attempted", got)
	}
	if got := epgAttemptStateLabelForLang("English", false, epg.AttemptResult{}, true); got != "Skipped" {
		t.Fatalf("English skipped label = %q; want Skipped", got)
	}
	if got := epgAttemptStateLabelForLang("English", false, epg.AttemptResult{Attempted: true, Success: true, ProgramCount: 5, Duration: 40 * time.Millisecond, FromCache: true}, false); !strings.Contains(got, "Loaded · OK") || !strings.Contains(got, "Cache") {
		t.Fatalf("English success label = %q; want Loaded · OK ... Cache", got)
	}
	a.player.epgResult = &epg.LookupResult{
		Attempts: []epg.AttemptResult{
			{SourceURL: "http://epg.example.test/1.xml", Attempted: true, Success: false, Error: "timeout"},
			{SourceURL: "http://epg.example.test/2.xml", Attempted: false},
		},
	}
	view.Frame()
	joined = strings.Join(view.Texts(), "\n")
	for _, want := range []string{"EPG Diagnostics", "Failed: timeout", "Not attempted", "Troubleshooting", "tvg-id", "reachability", "time zone", "Refresh"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("English diagnostics view missing %q; texts=%v", want, view.Texts())
		}
	}
}

func TestRound56PlayerParityExternalPlayerLocalFileOriginGuard(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }

	var launched []string
	a.testLaunchExternalPlayer = func(kind player.ExternalPlayerKind, target string) error {
		launched = append(launched, string(kind)+":"+target)
		return nil
	}

	remoteConfigs := []*model.Config{
		{ID: "cfg-remote", Title: "Remote", Type: model.ConfigTypeRemote, RemoteURL: "http://example.test/list.m3u"},
		{ID: "cfg-xtream", Title: "Xtream", Type: model.ConfigTypeXtream, RemoteURL: "http://xtream.example.test"},
		{ID: "cfg-stalker", Title: "Stalker", Type: model.ConfigTypeStalker, RemoteURL: "http://stalker.example.test"},
		{ID: "cfg-merge", Title: "Merge", Type: model.ConfigTypeMerge},
	}
	localCfg := &model.Config{ID: "cfg-local", Title: "Local", Type: model.ConfigTypeLocal}
	blankCfg := &model.Config{ID: "cfg-blank", Title: "Blank", Type: model.ConfigTypeBlank}
	a.configs = append(append([]*model.Config{}, remoteConfigs...), localCfg, blankCfg)

	localPayloads := []string{
		"file:///tmp/secret-video.mp4",
		"/etc/passwd",
		`C:\secret.mp4`,
		"-foo",
	}

	// Path 1: launchChannelInExternalWithTarget rejects file:// AND bare local paths for remote/Xtream/Stalker/Merge and lookback.
	for _, payload := range localPayloads {
		ch := model.Channel{model.KeyName: "LocalEscape", model.KeyURL: payload}
		for _, cfg := range remoteConfigs {
			a.pendingToasts = nil
			a.launchChannelInExternal(cfg.ID, ch, player.ExternalIINA)
			if len(launched) != 0 {
				t.Fatalf("config type %q launched external player for %q: %v", cfg.Type, payload, launched)
			}
			if len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Title != "远程直播源不允许访问本地文件路径" || a.pendingToasts[len(a.pendingToasts)-1].Type != "error" {
				t.Fatalf("config type %q payload %q toasts = %+v; want local-file origin refusal", cfg.Type, payload, a.pendingToasts)
			}
		}
		a.pendingToasts = nil
		a.launchChannelInExternalWithTarget(localCfg.ID, ch, payload, true, player.ExternalVLC)
		if len(launched) != 0 || len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Title != "远程直播源不允许访问本地文件路径" || a.pendingToasts[len(a.pendingToasts)-1].Type != "error" {
			t.Fatalf("lookback %q should be rejected, launched=%v toasts=%+v", payload, launched, a.pendingToasts)
		}
	}

	// Path 2: Favorites (cfgID == "") and deleted-config Recents (cfgID != "", cfg == nil) must NOT bypass the guard.
	fileCh := model.Channel{model.KeyName: "LocalEscape", model.KeyURL: "file:///tmp/secret-video.mp4"}
	bareCh := model.Channel{model.KeyName: "BareEscape", model.KeyURL: "/etc/passwd"}
	if err := a.toggleFavoriteFromConfig(remoteConfigs[0], fileCh); err != nil {
		t.Fatalf("toggleFavoriteFromConfig: %v", err)
	}
	favCh := a.favorites[0].Channel

	a.settings.defaultPlayer = "IINA"
	for _, tc := range []struct {
		name  string
		cfgID string
		ch    model.Channel
	}{
		{"favorite file:// (cfgID empty)", "", favCh},
		{"unowned nil-cfg file://", "", fileCh},
		{"unowned nil-cfg bare path", "", bareCh},
		{"deleted-config recent file://", "cfg-deleted-remote", fileCh},
		{"deleted-config recent bare path", "cfg-deleted-remote", bareCh},
	} {
		a.pendingToasts = nil
		a.launchChannelInExternal(tc.cfgID, tc.ch, player.ExternalIINA)
		if len(launched) != 0 {
			t.Fatalf("%s: launchChannelInExternal launched %v", tc.name, launched)
		}
		if len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Title != "远程直播源不允许访问本地文件路径" {
			t.Fatalf("%s: launchChannelInExternal toasts = %+v", tc.name, a.pendingToasts)
		}

		a.pendingToasts = nil
		a.openPlayerChannel(tc.cfgID, tc.ch, []model.Channel{tc.ch}, nil, 0, true, nil)
		if len(launched) != 0 {
			t.Fatalf("%s: openPlayerChannel(IINA) launched %v", tc.name, launched)
		}
		if len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Title != "远程直播源不允许访问本地文件路径" {
			t.Fatalf("%s: openPlayerChannel(IINA) toasts = %+v", tc.name, a.pendingToasts)
		}
	}

	// Built-in player also blocks remote/nil-cfg bare local paths and favorites.
	a.settings.defaultPlayer = "系统播放器"
	a.openPlayerChannel(remoteConfigs[1].ID, bareCh, []model.Channel{bareCh}, nil, 0, true, nil)
	if a.player.isLocalFile || a.player.loadErr != "远程直播源不允许访问本地文件路径" {
		t.Fatalf("built-in remote bare path: isLocal=%v loadErr=%q", a.player.isLocalFile, a.player.loadErr)
	}
	a.openPlayerChannel("", favCh, []model.Channel{favCh}, nil, 0, true, nil)
	if a.player.isLocalFile || a.player.loadErr != "远程直播源不允许访问本地文件路径" {
		t.Fatalf("built-in favorite file://: isLocal=%v loadErr=%q", a.player.isLocalFile, a.player.loadErr)
	}

	// Path 3: Quick Play local video picker remains explicitly allowed even when remote configs exist.
	qpFile := filepath.Join(t.TempDir(), "quickplay-clip.mp4")
	if err := os.WriteFile(qpFile, []byte("stub"), 0o600); err != nil {
		t.Fatalf("write qpFile: %v", err)
	}
	a.localVideoHistory = []localVideoRecord{{Name: "quickplay-clip.mp4", Path: qpFile}}
	qpCh := model.Channel{
		model.KeyName:       "quickplay-clip.mp4",
		model.KeyURL:        filePathToURL(qpFile),
		model.KeyGroupTitle: "本地视频",
	}
	a.openPlayerChannel("", qpCh, []model.Channel{qpCh}, nil, 0, true, nil)
	if !a.player.isLocalFile || a.player.loadErr != "" {
		t.Fatalf("Quick Play local video should stay allowed: isLocal=%v loadErr=%q", a.player.isLocalFile, a.player.loadErr)
	}

	// Local and Blank configs remain allowed to launch external player with converted local path.
	a.settings.defaultPlayer = "IINA"
	a.launchChannelInExternal(localCfg.ID, fileCh, player.ExternalIINA)
	a.openPlayerChannel(blankCfg.ID, fileCh, []model.Channel{fileCh}, nil, 0, true, nil)
	if len(launched) != 2 {
		t.Fatalf("expected Local and Blank configs to launch external player, got %v", launched)
	}
	for _, call := range launched {
		if !strings.HasSuffix(call, "/tmp/secret-video.mp4") {
			t.Fatalf("expected converted local path, got %q", call)
		}
	}
}

func TestRound56PlayerParityPlayerExtraWeakCleanup(t *testing.T) {
	playerExtraMu.Lock()
	before := len(playerExtraByApp)
	playerExtraMu.Unlock()

	func() {
		ephemeral := &app{}
		_ = ephemeral.playerExtra()
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		runtime.Gosched()
		playerExtraMu.Lock()
		cur := len(playerExtraByApp)
		playerExtraMu.Unlock()
		if cur <= before {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	playerExtraMu.Lock()
	after := len(playerExtraByApp)
	playerExtraMu.Unlock()
	t.Fatalf("playerExtraByApp retained unclosed *app entry after GC: before=%d after=%d", before, after)
}

func TestRound56PlayerParityAudit1Hardening(t *testing.T) {
	t.Run("non-hex subTextColor does not panic renderSubtitleBubble", func(t *testing.T) {
		a := newTestAppWithStore(t)
		for _, bad := range []string{"", "not-a-color", "#12", "#GGGGGG", "rgb(255,0,0)", "#12345"} {
			a.settings.subTextColor = bad
			view := ui.NewTester(func(c *ui.Context) {
				a.renderSubtitleBubble(c, "Original line", "Translated line")
			}, 480, 120)
			view.Frame()
			if !view.HasText("Translated line") {
				t.Fatalf("subTextColor=%q failed to render subtitle bubble, texts=%v", bad, view.Texts())
			}
		}
		if got := sanitizeHexColor("#abc", "#FFFFFF"); got != "#abc" {
			t.Fatalf("sanitizeHexColor(#abc) = %q; want #abc", got)
		}
		if got := sanitizeHexColor("#112233AA", "#FFFFFF"); got != "#112233AA" {
			t.Fatalf("sanitizeHexColor(#112233AA) = %q; want #112233AA", got)
		}
	})

	t.Run("validateTranslation toggles live without restarting ASR", func(t *testing.T) {
		a := newTestAppWithStore(t)
		a.dispatchFn = func(fn func()) { fn() }
		a.settings.validateTranslation = false
		reqID := a.player.loadReqID
		subGen := a.player.subGen

		a.handleLiveTranslationError(reqID, subGen, errors.New("provider 503"))
		if a.player.subStatus != "" {
			t.Fatalf("expected subStatus empty when validateTranslation=false, got %q", a.player.subStatus)
		}

		// Flip toggle ON live: subsequent error surfaces immediately.
		a.settings.validateTranslation = true
		a.handleLiveTranslationError(reqID, subGen, errors.New("provider 503"))
		if !strings.Contains(a.player.subStatus, "字幕翻译异常：provider 503") {
			t.Fatalf("expected live validateTranslation=true to report error, got %q", a.player.subStatus)
		}

		// Flip toggle OFF live: new error does not overwrite cleared status.
		a.player.subStatus = ""
		a.settings.validateTranslation = false
		a.handleLiveTranslationError(reqID, subGen, errors.New("provider 504"))
		if a.player.subStatus != "" {
			t.Fatalf("expected live validateTranslation=false to suppress error, got %q", a.player.subStatus)
		}
	})

	t.Run("syncActiveRouteFusionOffset clamps AudioDelayMs to [-15000, 15000]", func(t *testing.T) {
		a := newTestAppWithStore(t)
		ch := model.Channel{model.KeyName: "FusionClamp", model.KeyURL: "http://example.test/v.m3u8"}
		ch.EnsureKey()
		a.player.channel = ch
		key := a.activeRouteFusionCalibrationKey(ch)

		if err := a.store.SaveFusionCalibration(model.FusionCalibration{ChannelKey: key, AudioDelayMs: 99999}); err != nil {
			t.Fatalf("SaveFusionCalibration high: %v", err)
		}
		a.syncActiveRouteFusionOffset()
		if a.player.audioOffsetM != 15000 {
			t.Fatalf("high audioOffsetM = %d; want 15000", a.player.audioOffsetM)
		}

		if err := a.store.SaveFusionCalibration(model.FusionCalibration{ChannelKey: key, AudioDelayMs: -99999}); err != nil {
			t.Fatalf("SaveFusionCalibration low: %v", err)
		}
		a.syncActiveRouteFusionOffset()
		if a.player.audioOffsetM != -15000 {
			t.Fatalf("low audioOffsetM = %d; want -15000", a.player.audioOffsetM)
		}
	})

	t.Run("isLocalRelayTarget identifies loopback relay LocalURLs", func(t *testing.T) {
		a := newTestAppWithStore(t)
		a.player.relaySess = &player.Session{LocalURL: "http://127.0.0.1:41234/proxy/s1/mini.m3u8"}
		if !a.isLocalRelayTarget("http://127.0.0.1:41234/proxy/s1/mini.m3u8") {
			t.Fatal("expected active relaySess LocalURL to be recognized")
		}
		if !a.isLocalRelayTarget("http://127.0.0.1:49999/hls/s2/index.m3u8") {
			t.Fatal("expected loopback /hls/ relay URL to be recognized")
		}
		if a.isLocalRelayTarget("http://example.com/proxy/s1/mini.m3u8") {
			t.Fatal("remote host must NOT be classified as local relay")
		}
	})
}
