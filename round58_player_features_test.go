package main

import (
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"

	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/subtitle"
)

// round58Decoder is a finite headless video decoder with a fixed duration.
type round58Decoder struct {
	dur  time.Duration
	sent bool
}

func (d *round58Decoder) Next() (ui.VideoFrame, error) {
	if d.sent {
		return ui.VideoFrame{}, io.EOF
	}
	d.sent = true
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	return ui.VideoFrame{Image: img, Duration: d.dur}, nil
}

func (d *round58Decoder) Rewind() error {
	d.sent = false
	return nil
}

func (d *round58Decoder) Duration() time.Duration { return d.dur }

func newRound58Video(t *testing.T, dur time.Duration) *ui.VideoPlayer {
	t.Helper()
	vp, err := ui.NewVideoPlayer(&round58Decoder{dur: dur})
	if err != nil {
		t.Fatalf("NewVideoPlayer: %v", err)
	}
	t.Cleanup(vp.Close)
	return vp
}

// TestRound58PlayerDLNAReceiverSwitchClick verifies the receiver toggle is a labeled
// switch whose click starts/stops the receiver and reflects the new state next frame.
func TestRound58PlayerDLNAReceiverSwitchClick(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }

	ch := model.Channel{model.KeyName: "Cast CH", model.KeyURL: "http://example.test/live.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	// Simulate a running receiver so the click exercises the stop path without
	// binding a real HTTP listener in the test process.
	a.dlnaRecvRunning = true
	a.dlnaRecvAddr = "127.0.0.1:49152"

	view := ui.NewTester(a.playerCastWindowView, 420, 540)
	view.Frame()
	if !view.HasText("本机作为 DLNA 接收端") {
		t.Fatalf("receiver switch row missing; texts=%q", view.Texts())
	}
	sw, ok := view.AccessByRole(ui.RoleSwitch, "本机作为 DLNA 接收端")
	if !ok {
		t.Fatalf("receiver toggle is not an accessible switch; texts=%q", view.Texts())
	}

	view.ClickAt(sw.Bounds.X+sw.Bounds.W/2, sw.Bounds.Y+sw.Bounds.H/2)
	view.Frame()
	if a.dlnaRecvRunning {
		t.Fatal("clicking the receiver switch did not stop the DLNA receiver")
	}
	if view.HasText("运行中：") {
		t.Fatalf("stopped receiver still shows a running address; texts=%q", view.Texts())
	}

	// A second frame after re-arming must render the running description and keep
	// the switch in place for the next interaction.
	a.dlnaRecvRunning = true
	a.dlnaRecvAddr = "127.0.0.1:54123"
	view.Frame()
	if !view.HasText("127.0.0.1:54123") {
		t.Fatalf("running receiver address missing after frame; texts=%q", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleSwitch, "本机作为 DLNA 接收端"); !ok {
		t.Fatalf("receiver switch disappeared after state change; texts=%q", view.Texts())
	}
	a.dlnaRecvRunning = false
}

// TestRound58PlayerFilterTypingBlocksHotkeys types single-key shortcuts into the
// focused drawer filter and requires none of them to act on the player.
func TestRound58PlayerFilterTypingBlocksHotkeys(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"

	playlist := []model.Channel{
		{model.KeyName: "CH-0", model.KeyURL: "http://example.test/0.m3u8"},
		{model.KeyName: "CH-1", model.KeyURL: "http://example.test/1.m3u8"},
		{model.KeyName: "CH-2", model.KeyURL: "http://example.test/2.m3u8"},
	}
	a.openChannelInPlayerFromConfig("", playlist[0], playlist, 0)
	a.player.volume = 0.4
	a.player.muted = false
	a.player.controlsHidden = false
	a.player.fullScreen = false

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 620)
	view.Frame()

	// Baseline: the M shortcut mutes while no text field owns the keyboard.
	view.Key(0, ui.KeyM)
	if !a.player.muted {
		t.Fatal("baseline KeyM did not mute; player shortcuts are not active")
	}
	a.player.muted = false

	a.player.drawerOpen = true
	a.player.drawerTab = 3
	view.Frame()
	if err := view.Click("筛选播放列表频道"); err != nil {
		t.Fatalf("focus drawer filter: %v", err)
	}
	view.Frame()
	if !a.playerExtra().filterFocused {
		t.Fatal("drawer filter input did not take focus")
	}
	playingBefore := a.player.playing

	// Real keystrokes: each key goes down (shortcut path) and types its text into
	// the focused filter input.
	for _, k := range []struct {
		key  ui.Key
		text string
	}{
		{ui.KeySpace, " "},
		{ui.KeyM, "m"},
		{ui.KeyH, "h"},
		{ui.KeyF, "f"},
		{ui.KeyEqual, "="},
		{ui.KeyMinus, "-"},
	} {
		view.TypeKey(0, k.key, k.text)
	}
	if !strings.Contains(a.player.channelFilter, "m") || !strings.Contains(a.player.channelFilter, "=") {
		t.Fatalf("typed keys did not reach the filter input: %q", a.player.channelFilter)
	}
	if a.player.muted {
		t.Fatal("KeyM muted the player while the drawer filter was focused")
	}
	if math.Abs(a.player.volume-0.4) > 1e-9 {
		t.Fatalf("volume changed to %v while the drawer filter was focused", a.player.volume)
	}
	if a.player.controlsHidden {
		t.Fatal("KeyH hid the controls while the drawer filter was focused")
	}
	if a.player.fullScreen {
		t.Fatal("KeyF toggled fullscreen while the drawer filter was focused")
	}
	if a.player.playing != playingBefore {
		t.Fatal("KeySpace toggled playback while the drawer filter was focused")
	}
	if a.player.playlistIdx != 0 {
		t.Fatalf("single-key shortcuts switched channels under the filter; playlistIdx=%d", a.player.playlistIdx)
	}

	// Escape clears the focused filter instead of closing the whole drawer.
	view.Key(0, ui.KeyEscape)
	if a.player.channelFilter != "" {
		t.Fatalf("Escape did not clear the focused filter: %q", a.player.channelFilter)
	}
	if !a.player.drawerOpen {
		t.Fatal("Escape closed the drawer while the filter was focused and non-empty")
	}

	// With the DLNA sheet open, Escape closes it and cancels discovery.
	a.player.dlnaModalOpen = true
	view.Frame()
	view.Key(0, ui.KeyEscape)
	if a.player.dlnaModalOpen {
		t.Fatal("Escape did not close the DLNA cast sheet")
	}
}

// TestRound58PlayerLateralHoverMuteToGearDismissesVolumePopover follows the pixel
// path from Mute sideways onto the gear menu, which must dismiss the capsule.
func TestRound58PlayerLateralHoverMuteToGearDismissesVolumePopover(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"

	ch := model.Channel{model.KeyName: "Dock CH", model.KeyURL: "http://example.test/live.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 620)
	view.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	view.Frame()

	muteRect, ok := view.Find("静音")
	if !ok {
		t.Fatalf("mute control missing; texts=%q", view.Texts())
	}
	view.Move(muteRect.X+muteRect.W/2, muteRect.Y+muteRect.H/2)
	view.Frame()
	if !a.player.volumePopoverOpen {
		t.Fatal("hovering Mute did not open the floating volume capsule")
	}

	gearRect, ok := view.Find("播放设置")
	if !ok {
		t.Fatalf("gear menu missing; texts=%q", view.Texts())
	}
	view.Move(gearRect.X+gearRect.W/2, gearRect.Y+gearRect.H/2)
	view.Frame()
	if a.player.volumePopoverOpen {
		t.Fatal("lateral hover onto the gear menu did not dismiss the volume popover")
	}
}

// TestRound58PlayerCompactGeometryAndVirtualizedChannelList renders the player at
// 640x400 with captions, HUD and a 2000-channel drawer, and requires virtualized,
// in-bounds rendering.
func TestRound58PlayerCompactGeometryAndVirtualizedChannelList(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	a.settings.showChannelInfo = true
	a.settings.subFloating = true

	playlist := make([]model.Channel, 2000)
	for i := range playlist {
		playlist[i] = model.Channel{
			model.KeyName: fmt.Sprintf("CH-%04d", i),
			model.KeyURL:  fmt.Sprintf("http://example.test/%d.m3u8", i),
		}
	}
	a.openChannelInPlayerFromConfig("", playlist[0], playlist, 0)
	a.player.metrics = &player.StreamMetrics{Width: 640, Height: 360}
	a.player.subtitleMode = 1
	// Captions and the HUD must sit inside the viewport while the drawer is closed.
	a.player.subCues = []subtitle.Cue{{Start: 0, End: time.Hour, Text: "Round58Caption"}}
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 640, 400)
	view.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	view.Frame()
	view.Frame()

	capRect, ok := view.Find("Round58Caption")
	if !ok {
		t.Fatalf("floating caption missing at 640x400; texts=%q", view.Texts())
	}
	assertRound58Inside(t, "caption", capRect, 640, 400)
	hudRect, ok := view.Find("640 × 360")
	if !ok {
		t.Fatalf("info HUD resolution missing at 640x400; texts=%q", view.Texts())
	}
	assertRound58Inside(t, "HUD", hudRect, 640, 400)
	if hudRect.W > 332 {
		t.Fatalf("HUD width %v exceeds its 332 DIP cap at 640px", hudRect.W)
	}

	// The drawer virtualizes the 2000-row playlist: only a window of rows renders.
	a.player.drawerOpen = true
	a.player.drawerTab = 3
	start := time.Now()
	view.Frame()
	view.Frame()
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Fatalf("2000-channel drawer took %v to render; expected virtualization", elapsed)
	}
	rows := 0
	for _, text := range view.Texts() {
		if strings.HasPrefix(text, "CH-") {
			rows++
		}
	}
	if rows == 0 {
		t.Fatalf("virtualized channel drawer rendered no rows; texts=%q", view.Texts())
	}
	if rows > 200 {
		t.Fatalf("virtualized drawer rendered %d rows; expected a small window", rows)
	}
	if view.HasText("CH-1999") {
		t.Fatal("virtualized drawer built the far end of the 2000-channel list")
	}
	header, ok := view.Find("频道详情")
	if !ok {
		t.Fatalf("drawer header missing; texts=%q", view.Texts())
	}
	assertRound58Inside(t, "drawer header", header, 640, 400)
	filterRect, ok := view.Find("筛选播放列表频道")
	if !ok {
		t.Fatalf("drawer filter missing; texts=%q", view.Texts())
	}
	assertRound58Inside(t, "drawer filter", filterRect, 640, 400)
	if filterRect.Y+filterRect.H > 400-68+1 {
		t.Fatalf("drawer filter %+v overflows the Bottom(68) drawer", filterRect)
	}
}

func assertRound58Inside(t *testing.T, name string, r ui.Rect, w, h float32) {
	t.Helper()
	if r.X < 0 || r.Y < 0 || r.X+r.W > w || r.Y+r.H > h {
		t.Fatalf("%s out of bounds at %gx%g: %+v", name, w, h, r)
	}
}

// TestRound58PlayerTerminalFailureCleanupKeepsError verifies terminal failure
// teardown releases playback handles while preserving the error and position.
func TestRound58PlayerTerminalFailureCleanupKeepsError(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }

	ch := model.Channel{model.KeyName: "Fail CH", model.KeyURL: "http://example.test/live.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	vp := newRound58Video(t, 2*time.Minute)
	a.player.video = vp
	a.player.videoReqID = a.player.loadReqID
	a.player.pendingSeek = &playbackSeek{target: 30 * time.Second, needsApply: true}
	a.player.metrics = &player.StreamMetrics{Width: 1280, Height: 720}

	cancelledLoad, cancelledProbe := false, false
	a.player.loadCancel = func() { cancelledLoad = true }
	a.player.probeCancel = func() { cancelledProbe = true }
	a.player.loadErr = "旧错误"
	reqBefore := a.player.loadReqID

	a.enterTerminalPlaybackFailure("")

	if a.player.loadErr != "旧错误" {
		t.Fatalf("loadErr = %q; want the preserved %q", a.player.loadErr, "旧错误")
	}
	if !cancelledLoad || !cancelledProbe {
		t.Fatalf("terminal failure left work running (load=%v probe=%v)", cancelledLoad, cancelledProbe)
	}
	if a.player.loadCancel != nil || a.player.probeCancel != nil {
		t.Fatal("terminal failure kept cancellation hooks after teardown")
	}
	if a.player.loadReqID != reqBefore+1 {
		t.Fatalf("loadReqID = %d; want %d", a.player.loadReqID, reqBefore+1)
	}
	if a.player.video != nil {
		t.Fatal("terminal failure left the video player attached")
	}
	if a.player.metrics != nil {
		t.Fatal("terminal failure left stale stream metrics")
	}
	if seek := a.player.pendingSeek; seek == nil || seek.target != 30*time.Second || seek.duration != 2*time.Minute {
		t.Fatalf("pendingSeek = %+v; want target 30s of a 2m media", a.player.pendingSeek)
	}

	a.enterTerminalPlaybackFailure("网络中断")
	if a.player.loadErr != "网络中断" {
		t.Fatalf("loadErr = %q after explicit terminal error; want 网络中断", a.player.loadErr)
	}
}

// newRound58CatchupApp builds a catchup-capable channel whose guide is progs.
func newRound58CatchupApp(t *testing.T, progs []epg.Programme) *app {
	t.Helper()
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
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

// TestRound58PlayerCatchupAdvanceAndLiveHandover covers continuous catchup and
// the near-end handover to the live edge.
func TestRound58PlayerCatchupAdvanceAndLiveHandover(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	prog1 := epg.Programme{Title: "节目一", Start: now.Add(-2 * time.Hour), Stop: now.Add(-90 * time.Minute)}
	prog2 := epg.Programme{Title: "节目二", Start: now.Add(-90 * time.Minute), Stop: now.Add(-60 * time.Minute)}
	prog3 := epg.Programme{Title: "节目三", Start: now.Add(-60 * time.Minute), Stop: now.Add(-30 * time.Minute)}

	t.Run("continues through following programmes", func(t *testing.T) {
		a := newRound58CatchupApp(t, []epg.Programme{prog1, prog2, prog3})
		if !a.startCatchupPlaybackWithEffectiveStop(prog1, prog1.Stop) {
			t.Fatal("initial catchup playback did not start")
		}
		if lb := a.player.lookback; lb == nil || len(lb.FollowingPrograms) != 2 {
			t.Fatalf("lookback = %+v; want two following programmes", a.player.lookback)
		}
		a.player.video = newRound56EndedVideoPlayer(t)
		a.player.videoReqID = a.player.loadReqID
		reqBefore := a.player.loadReqID

		view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 900, 560)
		view.Frame()
		lb := a.player.lookback
		if lb == nil || lb.ProgramTitle != prog2.Title {
			t.Fatalf("lookback after prog1 ended = %+v; want %q", a.player.lookback, prog2.Title)
		}
		if len(lb.FollowingPrograms) != 1 || lb.FollowingPrograms[0].Title != prog3.Title {
			t.Fatalf("following programmes = %+v; want only %q", lb.FollowingPrograms, prog3.Title)
		}
		if a.player.loadReqID <= reqBefore {
			t.Fatalf("continuation did not start a fresh load (reqID %d -> %d)", reqBefore, a.player.loadReqID)
		}
	})

	t.Run("hands over to live near the end of a followed programme", func(t *testing.T) {
		liveNow := time.Now()
		live := epg.Programme{Title: "直播节目", Start: liveNow.Add(-5 * time.Minute), Stop: liveNow.Add(8 * time.Second)}
		a := newRound58CatchupApp(t, []epg.Programme{live})
		if !a.startCatchupPlaybackWithEffectiveStop(live, live.Stop) {
			t.Fatal("live-following catchup playback did not start")
		}
		if lb := a.player.lookback; lb == nil || !lb.FollowsLiveTimeline {
			t.Fatalf("expected a live-following session, got %+v", a.player.lookback)
		}

		// A short finite media whose remaining time is within the 15s handover
		// window: position 0 of a 10s clip is already near its end.
		vp := newRound58Video(t, 10*time.Second)
		a.player.video = vp
		a.player.videoReqID = a.player.loadReqID

		view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 900, 560)
		view.Frame()
		if a.player.lookback != nil {
			t.Fatalf("near-end followed catchup did not hand over to live: %+v", a.player.lookback)
		}
	})

	t.Run("stays in catchup away from the end", func(t *testing.T) {
		liveNow := time.Now()
		live := epg.Programme{Title: "直播节目", Start: liveNow.Add(-5 * time.Minute), Stop: liveNow.Add(20 * time.Minute)}
		a := newRound58CatchupApp(t, []epg.Programme{live})
		if !a.startCatchupPlaybackWithEffectiveStop(live, live.Stop) {
			t.Fatal("live-following catchup playback did not start")
		}
		a.player.knownDuration = 2 * time.Minute
		if a.catchupShouldHandOverToLive(nil, 30*time.Second) {
			t.Fatal("handover fired far from the programme end")
		}
	})
}

// TestRound58PlayerFloatingSubtitleNudgeAndFullscreenFonts covers the caption
// position adjust mode and the dedicated fullscreen font sizes.
func TestRound58PlayerFloatingSubtitleNudgeAndFullscreenFonts(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	a.settings.subFloating = true

	ch := model.Channel{model.KeyName: "Sub CH", model.KeyURL: "http://example.test/live.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 620)
	view.Frame()

	beforeX, beforeY := a.floatingSubtitleCenter()
	a.beginSubtitlePositionAdjust()
	if !a.playerExtra().subAdjustMode || !a.settings.subFloating {
		t.Fatal("beginSubtitlePositionAdjust did not enter adjust mode with floating captions on")
	}
	view.Frame()

	view.Key(0, ui.KeyLeft)
	view.Key(0, ui.KeyUp)
	x, y := a.floatingSubtitleCenter()
	if math.Abs(x-(beforeX-0.03)) > 1e-9 || math.Abs(y-(beforeY-0.03)) > 1e-9 {
		t.Fatalf("arrow nudge left/up = (%v,%v); want (%v,%v)", x, y, beforeX-0.03, beforeY-0.03)
	}

	// Escape restores the pre-adjust position and leaves the mode.
	view.Key(0, ui.KeyEscape)
	if a.playerExtra().subAdjustMode {
		t.Fatal("Escape did not leave subtitle position adjust mode")
	}
	x, y = a.floatingSubtitleCenter()
	if math.Abs(x-beforeX) > 1e-9 || math.Abs(y-beforeY) > 1e-9 {
		t.Fatalf("Escape did not restore caption center: got (%v,%v), want (%v,%v)", x, y, beforeX, beforeY)
	}

	// Enter saves the adjusted position.
	a.beginSubtitlePositionAdjust()
	view.Frame()
	view.Key(0, ui.KeyRight)
	view.Key(0, ui.KeyEnter)
	if a.playerExtra().subAdjustMode {
		t.Fatal("Enter did not save and leave subtitle position adjust mode")
	}
	savedX, _ := a.floatingSubtitleCenter()
	if math.Abs(savedX-(beforeX+0.03)) > 1e-9 {
		t.Fatalf("saved caption center X = %v; want %v", savedX, beforeX+0.03)
	}

	// Fullscreen uses its own font sizes and default caption anchor.
	a.settings.subMainFontSize = 30
	a.settings.subOrigFontSize = 20
	a.settings.subMainFontSizeFullscreen = 44
	a.settings.subOrigFontSizeFullscreen = 28
	a.player.fullScreen = false
	if main, orig := a.subtitleFontSizes(); main != 30 || orig != 20 {
		t.Fatalf("windowed font sizes = (%v,%v); want (30,20)", main, orig)
	}
	if _, dy := a.floatingSubtitleDefaultCenter(); math.Abs(dy-0.85) > 1e-9 {
		t.Fatalf("windowed default caption Y = %v; want 0.85", dy)
	}
	a.player.fullScreen = true
	if main, orig := a.subtitleFontSizes(); main != 44 || orig != 28 {
		t.Fatalf("fullscreen font sizes = (%v,%v); want (44,28)", main, orig)
	}
	if _, dy := a.floatingSubtitleDefaultCenter(); math.Abs(dy-0.88) > 1e-9 {
		t.Fatalf("fullscreen default caption Y = %v; want 0.88", dy)
	}
}

// round58SOAP posts one AVTransport action to a running receiver and returns the
// response body, so tests can observe the transport state the app publishes.
func round58SOAP(t *testing.T, endpoint, action string) string {
	t.Helper()
	return round28SOAP(t, endpoint, action)
}

// TestRound58PlayerTerminalProxyErrorTearsDownPreviousPlayer reproduces the P0
// defect: with clearVideoOnSwitch=false, a terminal pre-flight validation error
// (malformed proxy) during restart must tear the previous video down and publish
// STOPPED to an active DLNA receiver instead of leaving the old player attached.
func TestRound58PlayerTerminalProxyErrorTearsDownPreviousPlayer(t *testing.T) {
	a := newTestAppWithStore(t)
	a.enableAutoProbes = true
	a.disableVideoOpen = true
	a.settings.defaultPlayer = "系统播放器"
	a.settings.clearVideoOnSwitch = false
	a.dispatchFn = func(fn func()) { fn() }

	a.dlnaRecv = &dlna.Receiver{FriendlyName: "round58-p0", ListenAddr: "127.0.0.1:0", DisableSSDP: true}
	a.startDLNAReceiver()
	t.Cleanup(a.stopDLNAReceiver)
	if !a.dlnaRecvRunning || a.dlnaRecvAddr == "" {
		t.Fatalf("start receiver: %q", a.dlnaRecvErr)
	}
	control := "http://" + a.dlnaRecvAddr + "/AVTransport/control"

	client := dlna.NewClient(nil)
	const stream = "http://127.0.0.1:18080/round58-old.mp4"
	if err := client.SetAVTransportURI(t.Context(), control, stream, "旧投屏"); err != nil {
		t.Fatalf("SetAVTransportURI: %v", err)
	}
	if err := client.Play(t.Context(), control); err != nil {
		t.Fatalf("Play: %v", err)
	}
	if body := round58SOAP(t, control, "GetTransportInfo"); !strings.Contains(body, "PLAYING") {
		t.Fatalf("receiver transport before failure: %s", body)
	}
	if !a.isCurrentDLNAReceivedMedia() {
		t.Fatalf("received media not active: channel=%v last=%q", a.player.channel, a.dlnaLastReceivedURL)
	}

	// The viewer already has a player attached from before the restart.
	previous := newRound58Video(t, time.Hour)
	a.attachVideoPlayer(previous, nil, nil, nil, stream, "", nil, "", false, false, a.player.loadReqID)
	if !a.hasCurrentAttachedVideo() {
		t.Fatal("fixture: previous player not attached")
	}

	// Restart the same channel with a proxy that fails validation terminally.
	a.disableVideoOpen = false
	a.player.channel[model.KeyHTTPProxy] = "://malformed-proxy"
	a.loadPlayerPlayback(true)

	if a.player.video != nil {
		t.Fatal("terminal proxy error left the previous video player attached")
	}
	if a.player.loading {
		t.Fatal("terminal proxy error left the player loading")
	}
	if !strings.Contains(a.player.loadErr, "代理配置无效") {
		t.Fatalf("loadErr = %q; want a terminal proxy error", a.player.loadErr)
	}
	if a.player.loadCancel != nil || a.player.probeCancel != nil {
		t.Fatal("terminal proxy error left load/probe work running")
	}
	if body := round58SOAP(t, control, "GetTransportInfo"); !strings.Contains(body, "<CurrentTransportState>STOPPED</CurrentTransportState>") {
		t.Fatalf("receiver was not told STOPPED after terminal failure: %s", body)
	}
}

// TestRound58PlayerCatchupPausedFarBehindStaysInCatchup reproduces the scheduled
// stop passing while the viewer is paused far from the live edge: the render loop
// must not jump to live, while active near-end playback and genuine EOF still do.
func TestRound58PlayerCatchupPausedFarBehindStaysInCatchup(t *testing.T) {
	now := time.Now()
	prog := epg.Programme{Title: "长节目", Start: now.Add(-time.Hour), Stop: now.Add(-time.Minute)}
	a := newRound58CatchupApp(t, []epg.Programme{prog})
	if !a.startCatchupPlaybackWithEffectiveStop(prog, prog.Stop) {
		t.Fatal("catchup playback did not start")
	}
	// The session was live-following when it started; by now the scheduled stop
	// has passed while the viewer still sits at the beginning of an hour-long clip.
	lb := a.player.lookback
	lb.FollowsLiveTimeline = true
	lb.ProgramEnd = now.Add(-time.Minute)

	vp := newRound58Video(t, time.Hour)
	a.player.video = vp
	a.player.videoReqID = a.player.loadReqID
	a.player.playing = false

	if a.catchupShouldHandOverToLive(vp, 0) {
		t.Fatal("paused catchup far behind the live edge handed over to live")
	}
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 900, 560)
	view.Frame()
	if a.player.lookback == nil {
		t.Fatal("render loop jumped a paused far-behind viewer to live after the stop time")
	}

	// Even actively playing, far from the media end is not a handover.
	a.player.playing = true
	if a.catchupShouldHandOverToLive(vp, 0) {
		t.Fatal("playing catchup far from the live edge handed over to live")
	}
	if !a.catchupShouldHandOverToLive(vp, time.Hour-catchupLiveHandoverWindow) {
		t.Fatal("playing catchup at the live edge did not hand over")
	}

	// A genuine media EOF remains a separate handover trigger.
	ended := newRound56EndedVideoPlayer(t)
	a.player.video = ended
	a.player.videoReqID = a.player.loadReqID
	a.player.playing = false
	view.Frame()
	if a.player.lookback != nil {
		t.Fatalf("media EOF did not hand over to live: %+v", a.player.lookback)
	}
}

// TestRound58PlayerAuto2NativeLocalFallbackNotDeduplicated verifies the Auto 2
// planner shares the loader's native-decoder eligibility: local MP4/M4V/MOV
// retries are not skipped as identical FFmpeg replays, while MKV (always FFmpeg)
// and filter-forced MP4 retries still are.
func TestRound58PlayerAuto2NativeLocalFallbackNotDeduplicated(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.defaultPlayer = "自动 2"
	for _, name := range []string{"movie.mp4", "movie.m4v", "movie.mov"} {
		path := "/tmp/" + name
		a.player.channel = model.Channel{model.KeyName: "Local", model.KeyURL: path}
		a.player.isLocalFile = true
		a.player.localPath = path
		if !a.nativeDecodeEligible(path, false) {
			t.Fatalf("%s is not native-decode eligible", name)
		}
		if a.systemFallbackWouldRepeatFFmpeg() {
			t.Fatalf("Auto 2 classified the native %s fallback as an identical FFmpeg retry", name)
		}
	}

	a.player.channel = model.Channel{model.KeyName: "Local", model.KeyURL: "/tmp/movie.mkv"}
	a.player.localPath = "/tmp/movie.mkv"
	if a.nativeDecodeEligible("/tmp/movie.mkv", false) {
		t.Fatal("MKV must not be native-decode eligible")
	}
	if !a.systemFallbackWouldRepeatFFmpeg() {
		t.Fatal("Auto 2 did not deduplicate the identical FFmpeg MKV retry")
	}

	a.player.channel = model.Channel{model.KeyName: "Local", model.KeyURL: "/tmp/movie.mp4"}
	a.player.localPath = "/tmp/movie.mp4"
	a.player.qualityEnhance = true
	if a.nativeDecodeEligible("/tmp/movie.mp4", false) {
		t.Fatal("video filters must force the FFmpeg path for MP4")
	}
	if !a.systemFallbackWouldRepeatFFmpeg() {
		t.Fatal("Auto 2 did not deduplicate a filter-forced FFmpeg MP4 retry")
	}

	a.player.qualityEnhance = false
	if a.nativeDecodeEligible("/tmp/movie.mp4", true) {
		t.Fatal("forced transmux must disable native eligibility")
	}
}

// TestRound58PlayerAutoAdvanceProgressKeyMatchesEPGDrawer requires continuous
// catchup auto-advance to build the exact same progress key the EPG drawer
// builds for the same guide programme, including its description and explicit
// stop (and the zero stop of an open-ended entry).
func TestRound58PlayerAutoAdvanceProgressKeyMatchesEPGDrawer(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	prog1 := epg.Programme{Title: "节目一", Start: now.Add(-3 * time.Hour), Stop: now.Add(-2 * time.Hour), Desc: "第一档简介"}
	prog2 := epg.Programme{Title: "节目二", Start: now.Add(-2 * time.Hour), Stop: now.Add(-time.Hour), Desc: "第二档简介"}
	a := newRound58CatchupApp(t, []epg.Programme{prog1, prog2})
	if !a.startCatchupPlaybackWithEffectiveStop(prog1, prog1.Stop) {
		t.Fatal("initial catchup playback did not start")
	}
	a.handleCatchupPlaybackEnded()
	if a.player.lookback == nil || a.player.lookback.ProgramTitle != prog2.Title {
		t.Fatalf("auto-advance did not join %q: %+v", prog2.Title, a.player.lookback)
	}
	advanceKey := a.player.lookback.ProgressID
	if !strings.Contains(advanceKey, prog2.Desc) {
		t.Fatalf("auto-advance key %q is missing the guide description", advanceKey)
	}
	if !a.startCatchupPlaybackWithEffectiveStop(prog2, prog2.Stop) {
		t.Fatal("drawer entry did not start")
	}
	if drawerKey := a.player.lookback.ProgressID; drawerKey != advanceKey {
		t.Fatalf("auto-advance key %q != EPG drawer key %q", advanceKey, drawerKey)
	}

	// Open-ended guide entry: the drawer keys off the explicit zero stop while
	// auto-advance sees an inferred end; both must resolve the same key.
	progA := epg.Programme{Title: "开放节目", Start: now.Add(-2 * time.Hour), Stop: now.Add(-time.Hour)}
	progB := epg.Programme{Title: "开放下一档", Start: now.Add(-time.Hour), Desc: "无显式结束"}
	b := newRound58CatchupApp(t, []epg.Programme{progA, progB})
	if !b.startCatchupPlaybackWithEffectiveStop(progA, progA.Stop) {
		t.Fatal("initial open-ended catchup playback did not start")
	}
	b.handleCatchupPlaybackEnded()
	if b.player.lookback == nil || b.player.lookback.ProgramTitle != progB.Title {
		t.Fatalf("open-ended auto-advance did not join %q: %+v", progB.Title, b.player.lookback)
	}
	openAdvanceKey := b.player.lookback.ProgressID
	if !b.startCatchupPlaybackWithEffectiveStop(progB, progB.Start.Add(time.Hour)) {
		t.Fatal("open-ended drawer entry did not start")
	}
	if openDrawerKey := b.player.lookback.ProgressID; openDrawerKey != openAdvanceKey {
		t.Fatalf("open-ended auto-advance key %q != drawer key %q", openAdvanceKey, openDrawerKey)
	}
}

// TestRound58PlayerDistantClicksNeverToggleFullscreen reproduces the P1 defect:
// two clicks hundreds of DIPs apart used to toggle fullscreen because only
// elapsed time was checked. MyGo's DoubleClicked now gates the toggle.
func TestRound58PlayerDistantClicksNeverToggleFullscreen(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	ch := model.Channel{model.KeyName: "Dbl CH", model.KeyURL: "http://example.test/live.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	a.player.fullScreen = false

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 620)
	view.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	view.Frame()

	view.ClickAt(100, 200)
	view.Frame()
	view.ClickAt(665, 200)
	view.Frame()
	if a.player.fullScreen {
		t.Fatal("two clicks 565 DIPs apart toggled fullscreen")
	}

	view.ClickAt(100, 200)
	view.Frame()
	view.ClickAt(100, 200)
	view.Frame()
	if !a.player.fullScreen {
		t.Fatal("a genuine double click on the video canvas did not toggle fullscreen")
	}
}

// TestRound58PlayerWindowTitleFollowsChannel verifies the native player window
// title hook runs on opening and on channel switches.
func TestRound58PlayerWindowTitleFollowsChannel(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	var titles []string
	a.setPlayerTitleFn = func(title string) { titles = append(titles, title) }

	chA := model.Channel{model.KeyName: "频道甲", model.KeyURL: "http://example.test/a.m3u8"}
	chB := model.Channel{model.KeyName: "频道乙", model.KeyURL: "http://example.test/b.m3u8"}
	a.openChannelInPlayerFromConfig("", chA, []model.Channel{chA, chB}, 0)
	if len(titles) == 0 || titles[len(titles)-1] != "频道甲 — kankan" {
		t.Fatalf("titles after open = %q; want 频道甲 — kankan", titles)
	}
	a.switchPlayerChannel(1, false)
	if len(titles) < 2 || titles[len(titles)-1] != "频道乙 — kankan" {
		t.Fatalf("titles after switch = %q; want 频道乙 — kankan", titles)
	}
	if got := playerChannelWindowTitle(nil); got != "" {
		t.Fatalf("nil channel title = %q; want empty", got)
	}
	if got := playerChannelWindowTitle(model.Channel{}); got != "" {
		t.Fatalf("unnamed channel title = %q; want empty", got)
	}
}

// TestRound58PlayerDLNAPreloadUsesNextChannelConfig verifies SetNext preload
// resolves the next playlist entry's own config, headers and proxy, and passes
// the shared relay options so proxy-only channels preload through the relay.
func TestRound58PlayerDLNAPreloadUsesNextChannelConfig(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }
	cfgA := &model.Config{ID: "cfg-a", Title: "A", Headers: map[string]string{"X-Source": "A"}}
	cfgB := &model.Config{ID: "cfg-b", Title: "B", Headers: map[string]string{"X-Source": "B"}}
	a.configs = []*model.Config{cfgA, cfgB}

	chA := model.Channel{model.KeyName: "CH-A", model.KeyURL: "http://example.test/a.m3u8"}
	chB := model.Channel{
		model.KeyName:      "CH-B",
		model.KeyURL:       "http://example.test/b.m3u8",
		model.KeyHTTPProxy: "http://127.0.0.1:18080",
	}
	a.openChannelInPlayerWithPlaylistConfigIDs("cfg-a", chA, []model.Channel{chA, chB}, []string{"cfg-a", "cfg-b"}, 0)
	a.player.dlnaEnhanced = true
	a.player.dlnaStatus.State = dlna.CastCasting

	target, err := a.resolveDLNANextPreload(1)
	if err != nil {
		t.Fatalf("resolveDLNANextPreload: %v", err)
	}
	if target.title != "CH-B" || target.rawURL != "http://example.test/b.m3u8" {
		t.Fatalf("target = %q %q; want CH-B and its own URL", target.title, target.rawURL)
	}
	if target.hdrs["X-Source"] != "B" {
		t.Fatalf("preload headers = %v; want the next entry's own config header", target.hdrs)
	}
	if target.relayOptions.ProxyURL != "http://127.0.0.1:18080" {
		t.Fatalf("relay proxy = %q; want the next channel's proxy", target.relayOptions.ProxyURL)
	}
	if target.relayOptions.Headers["X-Source"] != "B" {
		t.Fatalf("relay headers = %v; want the next entry's own config header", target.relayOptions.Headers)
	}
	if !target.relayOptions.ForceTransmux || !target.relayOptions.BindLAN {
		t.Fatalf("relay options = %+v; want the cast LAN relay settings", target.relayOptions)
	}
	if !target.requiresRelay || !target.enhanced {
		t.Fatalf("proxy-only preload requiresRelay=%v enhanced=%v; want both true", target.requiresRelay, target.enhanced)
	}
	if _, err := a.resolveDLNANextPreload(2); err == nil {
		t.Fatal("preloading an out-of-range playlist index did not fail")
	}
}

// TestRound58PlayerSubtitleAdjustDraftKeepsBothSurfaces reproduces the P2 defect:
// starting a windowed adjustment, entering fullscreen, then cancelling must leave
// both surfaces' saved coordinates untouched; Save writes only the starting one.
func TestRound58PlayerSubtitleAdjustDraftKeepsBothSurfaces(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.subFloating = true
	a.settings.subFloatCenterX, a.settings.subFloatCenterY = 0.4, 0.7
	a.settings.subFloatFullCenterX, a.settings.subFloatFullCenterY = 0.6, 0.9
	a.player.fullScreen = false

	a.beginSubtitlePositionAdjust()
	a.nudgeFloatingSubtitleCenter(0.1, -0.05)
	if a.settings.subFloatCenterX != 0.4 || a.settings.subFloatCenterY != 0.7 {
		t.Fatalf("adjustment mutated windowed coordinates: (%v,%v)", a.settings.subFloatCenterX, a.settings.subFloatCenterY)
	}
	if a.settings.subFloatFullCenterX != 0.6 || a.settings.subFloatFullCenterY != 0.9 {
		t.Fatalf("adjustment mutated fullscreen coordinates: (%v,%v)", a.settings.subFloatFullCenterX, a.settings.subFloatFullCenterY)
	}

	a.player.fullScreen = true
	if x, y := a.floatingSubtitleCenter(); math.Abs(x-0.5) > 1e-9 || math.Abs(y-0.65) > 1e-9 {
		t.Fatalf("fullscreen draft center = (%v,%v); want the adjusted (0.5,0.65)", x, y)
	}
	a.cancelSubtitlePositionAdjust()
	if a.settings.subFloatCenterX != 0.4 || a.settings.subFloatCenterY != 0.7 ||
		a.settings.subFloatFullCenterX != 0.6 || a.settings.subFloatFullCenterY != 0.9 {
		t.Fatalf("Cancel overwrote saved coordinates: windowed (%v,%v) fullscreen (%v,%v)",
			a.settings.subFloatCenterX, a.settings.subFloatCenterY,
			a.settings.subFloatFullCenterX, a.settings.subFloatFullCenterY)
	}

	// Save commits the draft to the surface the adjustment started on.
	a.player.fullScreen = false
	a.beginSubtitlePositionAdjust()
	a.nudgeFloatingSubtitleCenter(0.05, 0)
	a.player.fullScreen = true
	a.saveSubtitlePositionAdjust()
	if a.settings.subFloatCenterX != 0.45 || a.settings.subFloatCenterY != 0.7 {
		t.Fatalf("Save wrote windowed coordinates (%v,%v); want (0.45,0.7)", a.settings.subFloatCenterX, a.settings.subFloatCenterY)
	}
	if a.settings.subFloatFullCenterX != 0.6 || a.settings.subFloatFullCenterY != 0.9 {
		t.Fatalf("Save touched fullscreen coordinates: (%v,%v)", a.settings.subFloatFullCenterX, a.settings.subFloatFullCenterY)
	}
}

// TestRound58PlayerVolumeCapsuleClosesWhenPointerLeavesWindow reproduces the P2
// defect: the capsule used to stay open because dismissal required the pointer
// to remain inside the window.
func TestRound58PlayerVolumeCapsuleClosesWhenPointerLeavesWindow(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	ch := model.Channel{model.KeyName: "Volume CH", model.KeyURL: "http://example.test/live.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 620)
	view.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	view.Frame()

	muteRect, ok := view.Find("静音")
	if !ok {
		t.Fatalf("mute control missing; texts=%q", view.Texts())
	}
	view.Move(muteRect.X+muteRect.W/2, muteRect.Y+muteRect.H/2)
	view.Frame()
	if !a.player.volumePopoverOpen {
		t.Fatal("hovering Mute did not open the volume capsule")
	}

	// Pointer leaves the window entirely: nothing in the window owns hover.
	view.Move(-20, -20)
	view.Frame()
	if a.player.volumePopoverOpen {
		t.Fatal("volume capsule stayed open after the pointer left the window")
	}
}

// TestRound58PlayerClosedDLNAModalLeavesSiblingKey verifies the DLNA modal claims
// its MyGo key only while open, so a closed modal never hands it to a sibling.
func TestRound58PlayerClosedDLNAModalLeavesSiblingKey(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.player.dlnaModalOpen = false

	clicks := 0
	view := func(c *ui.Context) {
		a.renderPlayerDLNAModal(c, false, 0)
		if action.Button(c.Key("pw-dlna-modal"), "sibling", action.ButtonProps{}).Clicked() {
			clicks++
		}
	}
	qt := ui.NewTester(view, 420, 320)
	qt.Frame()
	if err := qt.Click("sibling"); err != nil {
		t.Fatalf("sibling next to a closed DLNA modal was not reachable: %v", err)
	}
	if clicks != 1 {
		t.Fatalf("sibling clicks = %d; want 1", clicks)
	}
}

// TestRound58PlayerMalformedCatchupWindowIsNotFinite requires malformed historical
// windows (start == stop) to report IsFinite false, matching the canonical
// session method both local and DLNA catchup relays now consult.
func TestRound58PlayerMalformedCatchupWindowIsNotFinite(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	if (&player.LookBackSession{ProgramStart: now.Add(-time.Hour), ProgramEnd: now.Add(-time.Hour)}).IsFinite(now) {
		t.Fatal("malformed catchup window (start == stop) reported finite")
	}
	if !(&player.LookBackSession{ProgramStart: now.Add(-2 * time.Hour), ProgramEnd: now.Add(-time.Hour)}).IsFinite(now) {
		t.Fatal("completed bounded catchup window did not report finite")
	}
	if (&player.LookBackSession{ProgramStart: now.Add(-time.Hour), ProgramEnd: now.Add(time.Hour), FollowsLiveTimeline: true}).IsFinite(now) {
		t.Fatal("live-following catchup window reported finite")
	}

	// The app stores the guide fields verbatim, so the canonical judgment applies.
	prog := epg.Programme{Title: "坏窗口", Start: now.Add(-time.Hour), Stop: now.Add(-time.Hour)}
	a := newRound58CatchupApp(t, []epg.Programme{prog})
	if !a.startCatchupPlaybackWithEffectiveStop(prog, prog.Stop) {
		t.Fatal("malformed catchup playback did not start")
	}
	if a.player.lookback.IsFinite(time.Now()) {
		t.Fatalf("app catchup session %+v reported finite for a malformed window", a.player.lookback)
	}
}

// TestRound58PlayerEPGDayBucketsCacheAndRenderOnlySelectedDay verifies the drawer
// caches programme indices by day and renders only the selected day's bucket
// instead of scanning and formatting the whole guide on every redraw.
func TestRound58PlayerEPGDayBucketsCacheAndRenderOnlySelectedDay(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	ch := model.Channel{model.KeyName: "EPG CH", model.KeyURL: "http://example.test/live.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	y, m, d := time.Now().Date()
	day1 := time.Date(y, m, d, 0, 0, 0, 0, time.Local).AddDate(0, 0, -1)
	day2 := day1.AddDate(0, 0, 1)
	progs := []epg.Programme{
		{Title: "昨日节目一", Start: day1.Add(8 * time.Hour), Stop: day1.Add(9 * time.Hour)},
		{Title: "今日节目一", Start: day2.Add(9 * time.Hour), Stop: day2.Add(10 * time.Hour)},
		{Title: "昨日节目二", Start: day1.Add(10 * time.Hour), Stop: day1.Add(11 * time.Hour)},
		{Title: "今日节目二", Start: day2.Add(11 * time.Hour), Stop: day2.Add(12 * time.Hour)},
	}
	a.player.epgResult = &epg.LookupResult{Programs: progs}
	a.player.epgSelectedDay = day2.Format("2006-01-02")

	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	now := time.Now()
	days1, stops1, buckets1 := a.cachedEPGDays(now, tr)
	days2, stops2, buckets2 := a.cachedEPGDays(now, tr)
	if len(days1) != 2 || len(days2) != 2 {
		t.Fatalf("day strip = %d/%d entries; want 2", len(days1), len(days2))
	}
	if &days1[0] != &days2[0] || &stops1[0] != &stops2[0] {
		t.Fatal("second cachedEPGDays call rebuilt the cached day strip / effective stops")
	}
	key := day2.Format("2006-01-02")
	if len(buckets1[key]) != 2 || buckets1[key][0] != 1 || buckets1[key][1] != 3 {
		t.Fatalf("day bucket %q = %v; want [1 3]", key, buckets1[key])
	}
	if &buckets1[key][0] != &buckets2[key][0] {
		t.Fatal("second cachedEPGDays call rebuilt the cached day buckets")
	}

	view := ui.NewTester(func(c *ui.Context) { a.renderPlayerEPGDrawer(c) }, 700, 900)
	view.Frame()
	joined := strings.Join(view.Texts(), "\n")
	if !strings.Contains(joined, "今日节目一") || !strings.Contains(joined, "今日节目二") {
		t.Fatalf("selected day's programmes missing; texts=%q", view.Texts())
	}
	if strings.Contains(joined, "昨日节目") {
		t.Fatalf("drawer rendered another day's programmes; texts=%q", view.Texts())
	}
}

// TestRound58PlayerDLNAPreloadStandaloneEntryKeepsEmptyConfig reproduces the P1
// defect: preloading a standalone recent entry inherited the currently playing
// channel's config headers, leaking its credentials/proxy onto that entry. An
// explicitly stored empty config ID must resolve exactly like a channel switch.
func TestRound58PlayerDLNAPreloadStandaloneEntryKeepsEmptyConfig(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }
	cfgMain := &model.Config{ID: "cfg-main", Title: "Main", Headers: map[string]string{"X-Source": "MAIN"}}
	a.configs = []*model.Config{cfgMain}

	cur := model.Channel{model.KeyName: "CH-CUR", model.KeyURL: "http://example.test/cur.m3u8"}
	standalone := model.Channel{model.KeyName: "CH-RECENT", model.KeyURL: "http://example.test/recent.m3u8"}
	a.openChannelInPlayerWithPlaylistConfigIDs("cfg-main", cur, []model.Channel{cur, standalone}, []string{"cfg-main", ""}, 0)
	a.player.dlnaEnhanced = true
	a.player.dlnaStatus.State = dlna.CastCasting

	target, err := a.resolveDLNANextPreload(1)
	if err != nil {
		t.Fatalf("resolveDLNANextPreload: %v", err)
	}
	if got := target.hdrs["X-Source"]; got != "" {
		t.Fatalf("standalone entry inherited current config header X-Source=%q", got)
	}
	if got := target.relayOptions.Headers["X-Source"]; got != "" {
		t.Fatalf("standalone entry relay inherited X-Source=%q", got)
	}
	if target.relayOptions.ProxyURL != "" {
		t.Fatalf("standalone entry inherited proxy %q", target.relayOptions.ProxyURL)
	}

	// A playlist with no per-entry config slice still resolves through the
	// current config, matching how such playlists are opened.
	a.openChannelInPlayerFromConfig("cfg-main", cur, []model.Channel{cur, standalone}, 0)
	fallback, err := a.resolveDLNANextPreload(1)
	if err != nil {
		t.Fatalf("resolveDLNANextPreload (no ID slice): %v", err)
	}
	if fallback.hdrs["X-Source"] != "MAIN" {
		t.Fatalf("config fallback headers = %v; want the current config header", fallback.hdrs)
	}
}

// TestRound58PlayerDLNAPreloadCarriesFusionAudioTrack reproduces the P2 defect:
// a queued fusion channel dropped its independent audio URL and offset, so it
// could preload as a direct video-only cast. Preload must carry the same fused
// video/audio pair and per-channel offset as the live cast.
func TestRound58PlayerDLNAPreloadCarriesFusionAudioTrack(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }
	chA := model.Channel{model.KeyName: "CH-A", model.KeyURL: "http://example.test/a.m3u8"}
	chB := model.Channel{
		model.KeyName:        "CH-FUSION",
		model.KeyURL:         "http://example.test/fusion-video.m3u8",
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: "http://example.test/fusion-video.m3u8",
		model.KeyFusionAudio: "http://example.test/fusion-audio.m3u8",
		model.KeyAudioDelay:  "120",
		model.KeyVideoDelay:  "20",
	}
	a.openChannelInPlayerFromConfig("", chA, []model.Channel{chA, chB}, 0)
	a.player.dlnaEnhanced = true

	if video, audio, ok := fusionCastStreamURLs(chB); !ok || video != chB[model.KeyFusionVideo] || audio != chB[model.KeyFusionAudio] {
		t.Fatalf("fusionCastStreamURLs = (%q,%q,%v); want the channel's fused pair", video, audio, ok)
	}

	target, err := a.resolveDLNANextPreload(1)
	if err != nil {
		t.Fatalf("resolveDLNANextPreload: %v", err)
	}
	if target.rawURL != "http://example.test/fusion-video.m3u8" {
		t.Fatalf("preload URL = %q; want the fusion video stream", target.rawURL)
	}
	if target.relayOptions.FusionAudioURL != "http://example.test/fusion-audio.m3u8" {
		t.Fatalf("preload fusion audio = %q; want the independent audio stream", target.relayOptions.FusionAudioURL)
	}
	if target.relayOptions.FusionAudioOffsetMs != 100 {
		t.Fatalf("preload fusion offset = %d; want the channel's 120-20ms offset", target.relayOptions.FusionAudioOffsetMs)
	}
	if !target.requiresRelay || !target.enhanced {
		t.Fatalf("fusion preload requiresRelay=%v enhanced=%v; want both true", target.requiresRelay, target.enhanced)
	}
}

// TestRound58PlayerCatchupUnknownDurationWaitsForEOF reproduces the P2 defect:
// with an unknown media duration, a viewer seconds into the recording was
// handed to live because the wall-clock programme end was near. Early handover
// now needs a reliable playback-end signal; real EOF still hands over.
func TestRound58PlayerCatchupUnknownDurationWaitsForEOF(t *testing.T) {
	now := time.Now()
	live := epg.Programme{Title: "直播节目", Start: now.Add(-5 * time.Minute), Stop: now.Add(8 * time.Second)}
	a := newRound58CatchupApp(t, []epg.Programme{live})
	if !a.startCatchupPlaybackWithEffectiveStop(live, live.Stop) {
		t.Fatal("live-following catchup playback did not start")
	}
	a.player.playing = true
	if a.effectivePlayerDuration() != 0 {
		t.Fatalf("test setup: duration = %v; want unknown (0)", a.effectivePlayerDuration())
	}
	if a.catchupShouldHandOverToLive(nil, 2*time.Second) {
		t.Fatal("unknown-duration catchup handed over from a wall-clock programme end while only 2s in")
	}

	// A genuine media EOF is still the handover signal.
	vp := newRound56EndedVideoPlayer(t)
	a.player.video = vp
	a.player.videoReqID = a.player.loadReqID
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 900, 560)
	view.Frame()
	if a.player.lookback != nil {
		t.Fatalf("EOF of a live-following catchup did not hand over to live: %+v", a.player.lookback)
	}
}

// TestRound58PlayerCatchupAutoAdvanceKeepsProgressIDAfterEPGRefresh reproduces
// the P2 defect: if the guide refresh dropped the queued programme, auto-advance
// rebuilt the progress ID from an inferred stop without the description and
// lost the saved resume point. The canonical ID captured at queue time wins.
func TestRound58PlayerCatchupAutoAdvanceKeepsProgressIDAfterEPGRefresh(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	prog1 := epg.Programme{Title: "节目一", Start: now.Add(-3 * time.Hour), Stop: now.Add(-2 * time.Hour), Desc: "第一档简介"}
	prog2 := epg.Programme{Title: "节目二", Start: now.Add(-2 * time.Hour), Desc: "第二档简介"} // open-ended: inferred stop is prog3.Start
	prog3 := epg.Programme{Title: "节目三", Start: now.Add(-time.Hour), Stop: now.Add(-30 * time.Minute)}
	a := newRound58CatchupApp(t, []epg.Programme{prog1, prog2, prog3})
	if !a.startCatchupPlaybackWithEffectiveStop(prog1, prog1.Stop) {
		t.Fatal("initial catchup playback did not start")
	}
	ch := a.activeRouteChannel()
	mode, template := ch.CatchupRule("", "")
	canonical := catchupProgressID(ch, prog2, mode, template)
	if canonical == "" {
		t.Fatal("test setup: canonical progress ID is empty")
	}
	inferred := catchupProgressID(ch, epg.Programme{Title: prog2.Title, Start: prog2.Start, Stop: prog3.Start}, mode, template)
	if canonical == inferred {
		t.Fatal("test setup: inferred-stop key already equals the canonical key")
	}
	if a.playerExtra().catchupQueueProgressIDs[catchupQueueProgrammeKey(prog2.Title, prog2.Start)] != canonical {
		t.Fatal("queue snapshot did not capture the queued programme's canonical progress ID")
	}

	// The refreshed guide drops the queued programme entirely.
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{prog1}}
	a.handleCatchupPlaybackEnded()
	if a.player.lookback == nil || a.player.lookback.ProgramTitle != prog2.Title {
		t.Fatalf("auto-advance did not join %q after the refresh: %+v", prog2.Title, a.player.lookback)
	}
	if got := a.player.lookback.ProgressID; got != canonical {
		t.Fatalf("auto-advance progress ID = %q; want the queued canonical ID %q (inferred fallback would be %q)", got, canonical, inferred)
	}
}

// TestRound58PlayerSubtitleAdjustKeepsFloatingPreference reproduces the P2
// defect: starting a position adjustment flipped the saved floating preference
// immediately, so closing the player before Save changed it permanently. The
// preference is now previewed from adjust mode and committed only by Save.
func TestRound58PlayerSubtitleAdjustKeepsFloatingPreference(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.subFloating = false
	a.settings.subFloatCenterX, a.settings.subFloatCenterY = 0.4, 0.7

	a.beginSubtitlePositionAdjust()
	if a.settings.subFloating {
		t.Fatal("starting the adjustment committed the floating preference")
	}
	if !a.floatingSubtitlesActive() {
		t.Fatal("adjust mode did not preview the floating caption surface")
	}
	a.nudgeFloatingSubtitleCenter(0.05, 0)
	if a.settings.subFloating {
		t.Fatal("nudging the adjustment committed the floating preference")
	}

	// Closing the player mid-adjust tears down the extra state; the preference
	// must survive untouched.
	a.closePlayerSession()
	if a.settings.subFloating {
		t.Fatal("closing the player mid-adjust committed the floating preference")
	}
	if a.floatingSubtitlesActive() {
		t.Fatal("closed player still previews the floating caption surface")
	}

	// Save is the explicit commit point for floating captions.
	a.beginSubtitlePositionAdjust()
	a.nudgeFloatingSubtitleCenter(0.05, 0)
	a.saveSubtitlePositionAdjust()
	if !a.settings.subFloating {
		t.Fatal("Save did not commit the floating caption preference")
	}
	if a.settings.subFloatCenterX != 0.45 || a.settings.subFloatCenterY != 0.7 {
		t.Fatalf("saved center = (%v,%v); want (0.45,0.7)", a.settings.subFloatCenterX, a.settings.subFloatCenterY)
	}
}

// TestRound58PlayerVolumeCapsuleDismissesWithDrawerOpen reproduces the P2
// defect: with the companion drawer open, the volume capsule never dismissed
// because the drawer state suppressed the hover-exit check. Dismissal now
// depends only on the trigger, capsule and active drag.
func TestRound58PlayerVolumeCapsuleDismissesWithDrawerOpen(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	ch := model.Channel{model.KeyName: "Drawer CH", model.KeyURL: "http://example.test/live.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 620)
	view.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	view.Frame()

	muteRect, ok := view.Find("静音")
	if !ok {
		t.Fatalf("mute control missing; texts=%q", view.Texts())
	}
	view.Move(muteRect.X+muteRect.W/2, muteRect.Y+muteRect.H/2)
	view.Frame()
	if !a.player.volumePopoverOpen {
		t.Fatal("hovering Mute did not open the volume capsule")
	}

	a.player.drawerOpen = true
	view.Move(-20, -20)
	view.Frame()
	if a.player.volumePopoverOpen {
		t.Fatal("volume capsule stayed open after the pointer left while the companion drawer was open")
	}
}

// TestRound58PlayerAutoEngineOrderMatchesAPTV pins the corrected APTV Ch. 7.1
// dual-engine order: 自动 1 starts the Enhanced engine (FFmpeg transmux) and
// falls back to the system player, while 自动 2 starts the system player and
// falls back to the Enhanced engine.
func TestRound58PlayerAutoEngineOrderMatchesAPTV(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	a.settings.enhancedSystemPlayer = true
	ch := model.Channel{model.KeyName: "Auto", model.KeyURL: "http://example.test/auto.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	// 自动 2 → Enhanced first; an Enhanced failure falls back to the system player.
	a.settings.defaultPlayer = "自动 2"
	a.resetPlaybackFallbackState()
	if force, _, _ := a.playerEnginePlan(); !force {
		t.Fatal("自动 2 must start the Enhanced engine first")
	}
	a.player.relaySess = &player.Session{RelayMode: "ffmpeg-hls"}
	a.player.failoverHandled = false
	a.handlePlaybackFailure(a.player.loadReqID)
	if !a.player.triedSystemFallback || a.player.triedEnhancedFallback || a.player.triedCompatTranscode {
		t.Fatalf("自动 2 enhanced failure did not fall back to the system player: sys=%t enh=%t compat=%t",
			a.player.triedSystemFallback, a.player.triedEnhancedFallback, a.player.triedCompatTranscode)
	}
	if force, transcode, _ := a.playerEnginePlan(); force || transcode {
		t.Fatalf("自动 2 system fallback still planned FFmpeg: force=%t transcode=%t", force, transcode)
	}
	// The system retry must not bounce back to the engine that just failed.
	a.player.failoverHandled = false
	a.handlePlaybackFailure(a.player.loadReqID)
	if a.player.triedEnhancedFallback {
		t.Fatal("自动 2 system retry escalated back to the Enhanced engine")
	}

	// 自动 1 → fast native system player first; a system failure falls back to the Enhanced engine.
	a.settings.defaultPlayer = "自动 1"
	a.resetPlaybackFallbackState()
	a.player.relaySess = nil
	if force, _, _ := a.playerEnginePlan(); force {
		t.Fatal("自动 1 must start the system player first")
	}
	a.player.relaySess = &player.Session{RelayMode: "hls-proxy"}
	a.player.failoverHandled = false
	a.handlePlaybackFailure(a.player.loadReqID)
	if !a.player.triedEnhancedFallback || a.player.triedSystemFallback {
		t.Fatalf("自动 1 system failure did not fall back to the Enhanced engine: sys=%t enh=%t",
			a.player.triedSystemFallback, a.player.triedEnhancedFallback)
	}
	if force, _, _ := a.playerEnginePlan(); !force {
		t.Fatal("自动 1 enhanced fallback did not plan the Enhanced engine")
	}

	// 自动 1 falls back to the Enhanced engine even with the experimental
	// "enhanced system player" switch off; that switch only tunes system-engine
	// streaming and is not a blocker on the automatic failover.
	a.settings.enhancedSystemPlayer = false
	a.resetPlaybackFallbackState()
	a.player.relaySess = &player.Session{RelayMode: "hls-proxy"}
	a.player.failoverHandled = false
	a.handlePlaybackFailure(a.player.loadReqID)
	if !a.player.triedEnhancedFallback {
		t.Fatal("自动 1 did not fall back to the Enhanced engine with the experimental switch off")
	}
}

// TestRound58PlayerChannelSwitchStopsRelayAsynchronously proves the UI-thread
// teardown path (channel switch) detaches the old relay through the async stop
// hook instead of the blocking Stop that used to freeze the window for seconds.
func TestRound58PlayerChannelSwitchStopsRelayAsynchronously(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	ch1 := model.Channel{model.KeyName: "CH-1", model.KeyURL: "http://example.test/1.m3u8"}
	ch2 := model.Channel{model.KeyName: "CH-2", model.KeyURL: "http://example.test/2.m3u8"}
	a.openChannelInPlayerFromConfig("", ch1, []model.Channel{ch1, ch2}, 0)
	sess := &player.Session{RelayMode: "ffmpeg-hls"}
	a.player.relaySess = sess
	a.player.videoReqID = a.player.loadReqID

	orig := stopPlayerRelaySession
	var stopped []*player.Session
	stopPlayerRelaySession = func(s *player.Session) {
		stopped = append(stopped, s)
		if s != nil {
			// The real hook is non-blocking; the test keeps that behaviour so
			// the session is not leaked while observing the call.
			s.StopAsync()
		}
	}
	t.Cleanup(func() { stopPlayerRelaySession = orig })

	start := time.Now()
	a.switchPlayerChannel(1, false)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("channel switch blocked for %s on relay teardown", elapsed)
	}
	if a.player.relaySess != nil {
		t.Fatal("channel switch kept the previous relay session attached")
	}
	if len(stopped) == 0 || stopped[0] != sess {
		t.Fatalf("UI teardown did not stop the old relay through the async hook: %v", stopped)
	}
}

// TestRound58PlayerFusionSyncCalibrationOverlayKeyboard covers the floating
// FusionSync card: ← / → step the draft with hold acceleration, Enter persists
// both delay columns, and Esc restores the stored offset.
func TestRound58PlayerFusionSyncCalibrationOverlayKeyboard(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	videoURL := "http://example.test/fusion-video.m3u8"
	audioURL := "http://example.test/fusion-audio.m3u8"
	ch := model.Channel{
		model.KeyName:        "Fusion",
		model.KeyURL:         videoURL,
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: videoURL,
		model.KeyFusionAudio: audioURL,
		model.KeyVideoDelay:  "200",
		model.KeyAudioDelay:  "500",
	}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 1280, 760)
	view.Frame()

	a.openFusionCalibration()
	view.Frame()
	if !view.HasText("音画同步校准 (FusionSync)") {
		t.Fatalf("calibration card not rendered; texts=%q", view.Texts())
	}
	base := a.player.audioOffsetM
	if base != 300 {
		t.Fatalf("channel default audio offset = %d ms, want audDelay-vidDelay = 300", base)
	}

	view.Key(0, ui.KeyRight)
	if got := a.player.audioOffsetM; got != base+100 {
		t.Fatalf("→ step = %d ms, want %d", got, base+100)
	}
	view.Key(0, ui.KeyLeft)
	view.Key(0, ui.KeyLeft)
	if got := a.player.audioOffsetM; got != base-100 {
		t.Fatalf("← ← step = %d ms, want %d", got, base-100)
	}

	// Hold acceleration: a repeat arriving inside the hold gap but more than
	// fusionCalAccelAfter into the hold steps 500ms instead of 100ms.
	ex := a.playerExtra()
	now := time.Now()
	ex.fusionCalHoldDir = 1
	ex.fusionCalHoldAt = now.Add(-fusionCalAccelAfter - 100*time.Millisecond)
	ex.fusionCalHoldLast = now.Add(-50 * time.Millisecond)
	before := a.player.audioOffsetM
	a.fusionCalibrationStep(1)
	if got := a.player.audioOffsetM; got != before+fusionCalAccelStepMs {
		t.Fatalf("held → step = %d ms, want +%d", got, fusionCalAccelStepMs)
	}

	view.Key(0, ui.KeyEnter)
	if a.playerExtra().fusionCalOpen {
		t.Fatal("Enter did not close the calibration card")
	}
	key := a.activeRouteFusionCalibrationKey(a.activeRouteChannel())
	cal, ok, err := a.store.GetFusionCalibration(key)
	if err != nil || !ok {
		t.Fatalf("calibration row missing for %q: ok=%t err=%v", key, ok, err)
	}
	if cal.AudioDelayMs != a.player.audioOffsetM {
		t.Fatalf("stored audio delay = %d, want %d", cal.AudioDelayMs, a.player.audioOffsetM)
	}
	if cal.VideoDelayMs != 200 {
		t.Fatalf("stored video delay = %d, want the channel's 200ms", cal.VideoDelayMs)
	}

	// Esc discards the draft and restores the persisted offset.
	saved := a.player.audioOffsetM
	a.openFusionCalibration()
	view.Frame()
	view.Key(0, ui.KeyRight)
	if a.player.audioOffsetM == saved {
		t.Fatal("→ did not preview the draft offset")
	}
	view.Key(0, ui.KeyEscape)
	if a.playerExtra().fusionCalOpen {
		t.Fatal("Esc did not close the calibration card")
	}
	if a.player.audioOffsetM != saved {
		t.Fatalf("Esc left offset %d ms, want the saved %d ms", a.player.audioOffsetM, saved)
	}
	if cal2, _, _ := a.store.GetFusionCalibration(key); cal2.AudioDelayMs != saved {
		t.Fatalf("Esc overwrote the saved row: %d, want %d", cal2.AudioDelayMs, saved)
	}
}

// TestRound58PlayerSubtitleMenuSwitchesTranslation proves the in-player subtitle
// menu can change translation mode, target language, provider and the
// per-channel ASR model without visiting Settings.
func TestRound58PlayerSubtitleMenuSwitchesTranslation(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	a.settings.enableSubTranslation = false
	ch := model.Channel{model.KeyName: "Sub", model.KeyURL: "http://example.test/sub.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 1280, 760)
	view.Frame()
	choose := func(path ...string) {
		t.Helper()
		view.Frame()
		if err := view.Click("字幕设置"); err != nil {
			t.Fatalf("open subtitle menu: %v", err)
		}
		if err := view.ChooseMenuItem(path...); err != nil {
			t.Fatalf("choose %v: %v", path, err)
		}
	}

	// 翻译模式: 关闭 → 仅译文 re-enables translation and selects the mode.
	choose("翻译模式：关闭", "仅译文")
	if !a.settings.enableSubTranslation || a.settings.subTranslationMode != "仅译文" {
		t.Fatalf("translation mode = %q enabled=%t; want 仅译文/true",
			a.settings.subTranslationMode, a.settings.enableSubTranslation)
	}

	// 目标语言: switch to Japanese.
	a.settings.subTargetLang = "简体中文"
	choose("目标语言：简体中文", "日本語")
	if a.settings.subTargetLang != "日本語" {
		t.Fatalf("target language = %q, want 日本語", a.settings.subTargetLang)
	}

	// 翻译服务商: switch to Google.
	a.settings.subProvider = "免费翻译（Edge 通道）"
	choose("翻译服务商：免费翻译（Edge 通道）", "谷歌")
	if a.settings.subProvider != "谷歌" {
		t.Fatalf("provider = %q, want 谷歌", a.settings.subProvider)
	}

	// 识别模型: scope 粤语 to this channel only.
	if got := a.channelASRModel(a.player.channel); got != "" {
		t.Fatalf("channel ASR model started as %q, want the global default", got)
	}
	choose("识别模型：未选择", "粤语")
	if got := a.channelASRModel(a.player.channel); got != "cantonese" {
		t.Fatalf("per-channel ASR model = %q, want cantonese", got)
	}
	if a.settings.asrModelName != "未选择" {
		t.Fatalf("per-channel pick leaked into the global setting: %q", a.settings.asrModelName)
	}
}

// TestRound58PlayerTranslationErrorStaysVisibleNextToOriginal covers APTV Ch.
// 14.3: a failed translation shows a non-blocking warning beside the untouched
// original caption and survives the per-line ASR status reset.
func TestRound58PlayerTranslationErrorStaysVisibleNextToOriginal(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	a.settings.subFloating = false
	ch := model.Channel{model.KeyName: "Sub", model.KeyURL: "http://example.test/sub.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	a.player.subtitleMode = 3
	a.player.subLiveLines = []subtitle.LiveSubtitleLine{{
		ID:        1,
		Original:  "原始字幕内容",
		Timestamp: time.Now(),
	}}
	a.playerExtra().subTransError = "字幕翻译失败：服务不可用"

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 1280, 760)
	view.Frame()
	if !view.HasText("原始字幕内容") {
		t.Fatalf("original caption missing; texts=%q", view.Texts())
	}
	if !view.HasText("字幕翻译失败：服务不可用") {
		t.Fatalf("translation warning missing next to the original; texts=%q", view.Texts())
	}

	// A new raw ASR line resets subStatus; the warning must stay on screen.
	a.player.subStatus = ""
	a.player.subLiveLines = append(a.player.subLiveLines, subtitle.LiveSubtitleLine{
		ID:        2,
		Original:  "下一句字幕",
		Timestamp: time.Now(),
	})
	view.Frame()
	if !view.HasText("下一句字幕") {
		t.Fatal("new caption line did not render")
	}
	if !view.HasText("字幕翻译失败：服务不可用") {
		t.Fatal("translation warning was wiped by the raw ASR line tick")
	}
}

// TestRound58PlayerDLNACastUISurfacesNonHTTPAndOpenHome covers the cast sheet
// guidance: a non-HTTP source warns before casting, OpenHome renderers are
// labelled and cannot preload, enhanced casts carry a keep-running hint, and a
// running receiver exposes its upload endpoint with a copy action.
func TestRound58PlayerDLNACastUISurfacesNonHTTPAndOpenHome(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	ch := model.Channel{model.KeyName: "UDP", model.KeyURL: "udp://239.0.0.1:1234"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	a.player.dlnaEnhanced = false
	a.player.dlnaModalOpen = true
	a.player.dlnaDevices = []dlna.Device{{
		ID:                         "dev-oh",
		FriendlyName:               "Linn Living Room",
		OpenHomePlaylistControlURL: "http://192.0.2.4/openhome/control",
	}}
	a.player.dlnaStatus = dlna.CastStatus{
		State:      dlna.CastCasting,
		DeviceID:   "dev-oh",
		DeviceName: "Linn Living Room",
		Enhanced:   true,
	}
	a.dlnaRecvRunning = true
	a.dlnaRecvAddr = "0.0.0.0:8899"

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 1280, 820)
	view.Frame()
	if !view.HasText("该频道不是 HTTP/HTTPS 流，投屏设备无法直接拉流，请开启「增强投屏」后重试") {
		t.Fatalf("non-HTTP cast warning missing; texts=%q", view.Texts())
	}
	if !view.HasText("OpenHome") {
		t.Fatalf("OpenHome device tag missing; texts=%q", view.Texts())
	}
	if !view.HasText("OpenHome 播放列表设备") {
		t.Fatalf("OpenHome device subtitle missing; texts=%q", view.Texts())
	}
	if !view.HasText("增强投屏由本机中继转发，请保持应用运行；关闭应用会中断投屏") {
		t.Fatalf("enhanced cast keep-running hint missing; texts=%q", view.Texts())
	}
	if !view.HasText("http://0.0.0.0:8899/media/upload") {
		t.Fatalf("receiver upload endpoint missing; texts=%q", view.Texts())
	}
	if !a.activeCastDeviceIsOpenHome("dev-oh") {
		t.Fatal("OpenHome device not recognised as preload-incapable")
	}
	if a.activeCastDeviceIsOpenHome("dev-other") {
		t.Fatal("an unknown device must not be treated as OpenHome")
	}
}

// TestRound58PlayerDLNAPreloadResolvesStalkerLinks requires the SetNext preload
// to resolve a Stalker channel's playback command through CreateLink (like a
// live cast) instead of sending the portal placeholder to the renderer.
func TestRound58PlayerDLNAPreloadResolvesStalkerLinks(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	portal := "http://portal.example.test/stalker_portal/c/"
	stalker := model.Channel{
		model.KeyName:          "Stalker CH",
		model.KeyURL:           portal,
		model.KeyStalkerCmd:    "/media/12345.mpg",
		model.KeyStalkerPortal: portal,
		model.KeyStalkerMAC:    "00:1A:79:00:00:01",
	}
	next := stalker.Clone()
	next[model.KeyName] = "Stalker Next"
	plain := model.Channel{model.KeyName: "Plain", model.KeyURL: "http://example.test/plain.m3u8"}
	a.openChannelInPlayerFromConfig("", plain, []model.Channel{plain, next}, 0)
	a.player.dlnaEnhanced = true
	a.player.dlnaStatus.State = dlna.CastCasting

	target, err := a.resolveDLNANextPreload(1)
	if err != nil {
		t.Fatalf("resolveDLNANextPreload: %v", err)
	}
	if !target.needStalkerResolve {
		t.Fatal("Stalker preload did not request CreateLink resolution")
	}
	if target.stalkerCmd != "/media/12345.mpg" || target.stalkerMAC != "00:1A:79:00:00:01" || target.stalkerPortal != portal {
		t.Fatalf("Stalker preload params = %q/%q/%q", target.stalkerPortal, target.stalkerMAC, target.stalkerCmd)
	}

	// A non-Stalker entry keeps its direct URL and never implies a CreateLink.
	plainTarget, err := a.resolveDLNANextPreload(0)
	if err != nil {
		t.Fatalf("resolveDLNANextPreload(0): %v", err)
	}
	if plainTarget.needStalkerResolve {
		t.Fatal("plain entry was treated as a Stalker command")
	}
}

// TestRound58PlayerCanvasMenuAndSingleKeyShortcuts covers the canvas right-click
// menu and the I/E/C/P/T/R desktop shortcuts, including their text-entry guard.
func TestRound58PlayerCanvasMenuAndSingleKeyShortcuts(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.language = "简体中文"
	ch1 := model.Channel{model.KeyName: "CH-1", model.KeyURL: "http://example.test/1.m3u8"}
	ch2 := model.Channel{model.KeyName: "CH-2", model.KeyURL: "http://example.test/2.m3u8"}
	a.openChannelInPlayerFromConfig("", ch1, []model.Channel{ch1, ch2}, 0)
	a.player.playing = false

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 1280, 780)
	view.SetTitleBar(ui.TitleBar{Height: 42, Left: 70})
	view.Frame()

	// Right-click the middle of the video canvas.
	view.RightClickAt(640, 330)
	menu := view.Menu()
	for _, want := range []string{"播放", "静音", "全屏 (F)", "迷你小窗 / 画中画", "在分屏中打开", "投屏", "查看节目单", "简介", "收藏", "复制播放地址", "外部播放器"} {
		if !round58PlayerMenuContains(menu, want) {
			t.Fatalf("canvas menu %q missing %q", menu, want)
		}
	}
	if err := view.ChooseMenuItem("静音"); err != nil {
		t.Fatalf("choose 静音: %v", err)
	}
	if !a.player.muted {
		t.Fatal("canvas menu did not mute the player")
	}
	a.player.muted = false

	// Channel list (C) toggles the drawer, EPG (E) selects the guide tab.
	view.Key(0, ui.KeyC)
	if !a.player.drawerOpen || a.player.drawerTab != 3 {
		t.Fatalf("C opened drawer=%t tab=%d, want the channel list", a.player.drawerOpen, a.player.drawerTab)
	}
	view.Key(0, ui.KeyC)
	if a.player.drawerOpen {
		t.Fatal("C did not close the channel list")
	}
	view.Key(0, ui.KeyE)
	if !a.player.drawerOpen || a.player.drawerTab != 1 {
		t.Fatalf("E opened drawer=%t tab=%d, want the guide", a.player.drawerOpen, a.player.drawerTab)
	}
	a.player.drawerOpen = false
	view.Frame()

	// Info (I) opens the first drawer tab.
	view.Key(0, ui.KeyI)
	if !a.player.drawerOpen || a.player.drawerTab != 0 {
		t.Fatalf("I opened drawer=%t tab=%d, want the info tab", a.player.drawerOpen, a.player.drawerTab)
	}
	a.player.drawerOpen = false
	view.Frame()

	// Minimise (P) and pin (T) act on window state.
	view.Key(0, ui.KeyP)
	if !a.player.miniMode {
		t.Fatal("P did not enter mini mode")
	}
	a.player.miniMode = false
	view.Frame()
	pinnedBefore := a.player.pinned
	view.Key(0, ui.KeyT)
	if a.player.pinned == pinnedBefore {
		t.Fatal("T did not toggle window pinning")
	}

	// Reconnect (R) restarts the load generation.
	reqBefore := a.player.loadReqID
	view.Key(0, ui.KeyR)
	if a.player.loadReqID == reqBefore {
		t.Fatal("R did not restart playback")
	}

	// Typing in the drawer filter must keep every single-key shortcut inert.
	a.player.drawerOpen = true
	a.player.drawerTab = 3
	a.player.miniMode = false
	view.Frame()
	if err := view.Click("筛选播放列表频道"); err != nil {
		t.Fatalf("focus drawer filter: %v", err)
	}
	view.Frame()
	if !a.playerExtra().filterFocused {
		t.Fatal("drawer filter did not take focus")
	}
	tabBefore := a.player.drawerTab
	miniBefore := a.player.miniMode
	view.TypeKey(0, ui.KeyE, "e")
	view.TypeKey(0, ui.KeyP, "p")
	if a.player.drawerTab != tabBefore || a.player.miniMode != miniBefore {
		t.Fatalf("single-key shortcuts fired while typing: tab=%d mini=%t", a.player.drawerTab, a.player.miniMode)
	}
}

// round58PlayerMenuContains reports whether a rendered menu lists want.
func round58PlayerMenuContains(all []string, want string) bool {
	for _, s := range all {
		if s == want {
			return true
		}
	}
	return false
}
