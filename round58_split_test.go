package main

import (
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/player"
)

// round58SplitDecoder is a one-frame decoder so tests can build real native players headlessly.
type round58SplitDecoder struct{ sent bool }

func (d *round58SplitDecoder) Next() (ui.VideoFrame, error) {
	if d.sent {
		return ui.VideoFrame{}, io.EOF
	}
	d.sent = true
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 0, G: 200, B: 255, A: 255})
	return ui.VideoFrame{Image: img, Duration: time.Hour}, nil
}

func (d *round58SplitDecoder) Rewind() error {
	d.sent = false
	return nil
}

func (d *round58SplitDecoder) Duration() time.Duration { return time.Hour }

// round58SplitApp builds an app whose active config holds four uniquely named split channels.
func round58SplitApp(t *testing.T) *app {
	t.Helper()
	a := newApp()
	t.Cleanup(a.shutdown)
	t.Cleanup(a.closeSplitRuntime)
	a.settings.language = "简体中文"
	a.settings.appearance = "深色"
	a.settings.splitLayoutMode = "grid"
	cfg := a.activeConfig()
	if cfg == nil {
		t.Fatal("demo app must have an active config")
	}
	channels := make([]model.Channel, 0, maxSplitSlots)
	for i := 0; i < maxSplitSlots; i++ {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("分屏频道%d", i+1),
			model.KeyURL:        fmt.Sprintf("http://example.test/split/%d.m3u8", i+1),
			model.KeyGroupTitle: "分屏测试",
		}
		ch.EnsureKey()
		channels = append(channels, ch)
	}
	cfg.Channels = channels
	a.configRevs[cfg.ID]++
	return a
}

// installRound58SplitPlayback replaces real relay/FFmpeg startup with a headless native player.
func installRound58SplitPlayback(t *testing.T) {
	t.Helper()
	prev := splitSlotPlaybackFn
	splitSlotPlaybackFn = func(a *app, idx int, ch model.Channel) {
		s, ok := a.lookupSplitState()
		if !ok {
			return
		}
		vp, err := ui.NewVideoPlayer(&round58SplitDecoder{})
		if err != nil {
			t.Errorf("NewVideoPlayer: %v", err)
			return
		}
		s.slots[idx].vp = vp
		s.slots[idx].loading = false
		s.slots[idx].errMsg = ""
	}
	t.Cleanup(func() { splitSlotPlaybackFn = prev })
}

// round58SplitPickLabel mirrors the empty tile's picker action label. Resolving it
// through i18n keeps the click target stable when dictionaries add translations.
func round58SplitPickLabel(lang string, idx int) string {
	return i18n.Tf(lang, "画面 %d 选择频道", idx+1)
}

// round58SplitChannel builds a uniquely keyed channel for picker-refresh scenarios.
func round58SplitChannel(name string, n int) model.Channel {
	ch := model.Channel{
		model.KeyName:       name,
		model.KeyURL:        fmt.Sprintf("http://example.test/round58/%d.m3u8", n),
		model.KeyGroupTitle: "分屏测试",
	}
	ch.EnsureKey()
	return ch
}

// round58AssignAllSlots assigns channel N to slot N through the picker modal.
func round58AssignAllSlots(t *testing.T, a *app, view *ui.Tester) {
	t.Helper()
	view.Frame()
	for i := 0; i < maxSplitSlots; i++ {
		if err := view.Click(round58SplitPickLabel(a.settings.language, i)); err != nil {
			t.Fatalf("open picker for slot %d: %v (texts=%q)", i+1, err, view.Texts())
		}
		view.Frame()
		if s := a.splitState(); s.pickerSlot != i {
			t.Fatalf("pickerSlot = %d, want %d", s.pickerSlot, i)
		}
		// Slot N always takes channel N, so no already-rendered tile shows this name yet.
		if err := view.Click(fmt.Sprintf("分屏频道%d", i+1)); err != nil {
			t.Fatalf("pick channel %d: %v (texts=%q)", i+1, err, view.Texts())
		}
		view.Frame()
		s := a.splitState()
		if s.pickerSlot != -1 {
			t.Fatalf("picker must close after assigning slot %d, pickerSlot=%d", i+1, s.pickerSlot)
		}
		if s.slots[i].channel == nil {
			t.Fatalf("slot %d channel was not assigned", i+1)
		}
		if got, want := s.slots[i].title, fmt.Sprintf("分屏频道%d", i+1); got != want {
			t.Fatalf("slot %d title = %q, want %q", i+1, got, want)
		}
		if s.slots[i].vp == nil {
			t.Fatalf("slot %d must hold a native player after assignment", i+1)
		}
	}
}

func TestRound58SplitLayoutSwitchPersists(t *testing.T) {
	a := round58SplitApp(t)
	view := ui.NewTester(a.splitWindowView, 960, 600)
	view.Frame()

	if !view.HasText("多画面分屏") || !view.HasText("四宫格") || !view.HasText("主副分屏") {
		t.Fatalf("split toolbar missing expected labels: %q", view.Texts())
	}
	if a.splitState().layoutMode != "grid" || a.settings.splitLayoutMode != "grid" {
		t.Fatalf("default layout = %q/%q, want grid", a.splitState().layoutMode, a.settings.splitLayoutMode)
	}

	if err := view.Click("主副分屏"); err != nil {
		t.Fatalf("click mainSub: %v (texts=%q)", err, view.Texts())
	}
	view.Frame()
	if a.settings.splitLayoutMode != "mainSub" {
		t.Fatalf("settings.splitLayoutMode = %q, want mainSub", a.settings.splitLayoutMode)
	}
	if a.splitState().layoutMode != "mainSub" {
		t.Fatalf("runtime layoutMode = %q, want mainSub", a.splitState().layoutMode)
	}
	// No slot plays in this window, so the audio readout reports silence instead
	// of claiming a sound source.
	if !view.HasText("当前发声：无") {
		t.Fatalf("audio readout missing after layout switch: %q", view.Texts())
	}

	// Closing and reopening the window keeps the persisted layout.
	a.closeSplitRuntime()
	reopened := ui.NewTester(a.splitWindowView, 960, 600)
	reopened.Frame()
	if a.splitState().layoutMode != "mainSub" {
		t.Fatalf("reopened runtime layoutMode = %q, want persisted mainSub", a.splitState().layoutMode)
	}

	if err := reopened.Click("四宫格"); err != nil {
		t.Fatalf("click grid: %v (texts=%q)", err, reopened.Texts())
	}
	reopened.Frame()
	if a.settings.splitLayoutMode != "grid" || a.splitState().layoutMode != "grid" {
		t.Fatalf("layout did not return to grid: settings=%q runtime=%q",
			a.settings.splitLayoutMode, a.splitState().layoutMode)
	}
}

func TestRound58SplitPickerAssignAudioFocusAndMute(t *testing.T) {
	a := round58SplitApp(t)
	installRound58SplitPlayback(t)
	view := ui.NewTester(a.splitWindowView, 960, 600)
	round58AssignAllSlots(t, a, view)

	s := a.splitState()
	if s.activeSlot != 3 {
		t.Fatalf("activeSlot after assigning slot 4 = %d, want 3", s.activeSlot)
	}
	if !view.HasText("当前发声：画面 4") {
		t.Fatalf("audio readout must follow the newest slot: %q", view.Texts())
	}
	for i := 0; i < maxSplitSlots; i++ {
		wantMuted := i != s.activeSlot
		if got := a.slotMuted(i); got != wantMuted {
			t.Fatalf("slotMuted(%d) = %v, want %v", i, got, wantMuted)
		}
		if vp := s.slots[i].vp; vp != nil && vp.Muted() != wantMuted {
			t.Fatalf("slot %d native muted = %v, want %v", i+1, vp.Muted(), wantMuted)
		}
	}

	// Clicking a tile's audio focus control moves the sound there.
	if err := view.Click("画面 1 音频"); err != nil {
		t.Fatalf("click audio focus: %v (texts=%q)", err, view.Texts())
	}
	view.Frame()
	s = a.splitState()
	if s.activeSlot != 0 {
		t.Fatalf("activeSlot after audio click = %d, want 0", s.activeSlot)
	}
	if s.slots[0].vp == nil || s.slots[0].vp.Muted() {
		t.Fatal("audio-focus slot must be unmuted")
	}
	for i := 1; i < maxSplitSlots; i++ {
		if s.slots[i].vp == nil || !s.slots[i].vp.Muted() {
			t.Fatalf("slot %d must be muted while slot 1 has audio focus", i+1)
		}
	}

	// Number keys 1-4 switch audio focus.
	view.Key(0, ui.Key3)
	view.Frame()
	if got := a.splitState().activeSlot; got != 2 {
		t.Fatalf("Key3 activeSlot = %d, want 2", got)
	}
	view.Key(0, ui.Key4)
	view.Frame()
	if got := a.splitState().activeSlot; got != 3 {
		t.Fatalf("Key4 activeSlot = %d, want 3", got)
	}

	// Global mute silences every slot and unmuting restores only the focus slot.
	if err := view.Click("静音全部"); err != nil {
		t.Fatalf("click mute all: %v (texts=%q)", err, view.Texts())
	}
	view.Frame()
	s = a.splitState()
	if !s.globalMuted {
		t.Fatal("静音全部 must set global mute")
	}
	for i := 0; i < maxSplitSlots; i++ {
		if !a.slotMuted(i) || !s.slots[i].vp.Muted() {
			t.Fatalf("slot %d must be muted under global mute", i+1)
		}
	}
	if err := view.Click("静音全部"); err != nil {
		t.Fatalf("click unmute all: %v", err)
	}
	view.Frame()
	s = a.splitState()
	if s.globalMuted {
		t.Fatal("second 静音全部 click must clear global mute")
	}
	if s.slots[s.activeSlot].vp.Muted() {
		t.Fatal("audio-focus slot must be audible again")
	}
	for i := 0; i < maxSplitSlots; i++ {
		if i == s.activeSlot {
			continue
		}
		if !s.slots[i].vp.Muted() {
			t.Fatalf("slot %d must stay muted", i+1)
		}
	}
}

func TestRound58SplitSwapCloseAndTeardown(t *testing.T) {
	a := round58SplitApp(t)
	installRound58SplitPlayback(t)
	view := ui.NewTester(a.splitWindowView, 960, 600)
	round58AssignAllSlots(t, a, view)

	// Swap slot 2 (index 1) with the primary tile.
	if err := view.Click("将画面 2 换到主画面"); err != nil {
		t.Fatalf("click swap: %v (texts=%q)", err, view.Texts())
	}
	view.Frame()
	s := a.splitState()
	if s.slots[0].title != "分屏频道2" || s.slots[1].title != "分屏频道1" {
		t.Fatalf("swap titles = %q / %q, want 分屏频道2 / 分屏频道1", s.slots[0].title, s.slots[1].title)
	}
	if s.slots[0].vp == nil || s.slots[1].vp == nil {
		t.Fatal("swap must move the native players with their channels")
	}
	if s.activeSlot != 0 {
		t.Fatalf("activeSlot after swap = %d, want 0", s.activeSlot)
	}
	if a.slotMuted(0) || !a.slotMuted(1) {
		t.Fatal("audio focus must follow the swap to the primary view")
	}
	if s.slots[0].vp.Muted() || !s.slots[1].vp.Muted() {
		t.Fatal("native mute states must follow the swap")
	}

	// Close an inactive slot.
	if err := view.Click("关闭画面 3"); err != nil {
		t.Fatalf("click close slot 3: %v (texts=%q)", err, view.Texts())
	}
	view.Frame()
	s = a.splitState()
	if s.slots[2].channel != nil || s.slots[2].vp != nil || s.slots[2].relaySess != nil {
		t.Fatal("closed slot 3 must release its channel, native player, and relay")
	}
	if s.activeSlot != 0 {
		t.Fatalf("closing an inactive slot must keep audio focus, got %d", s.activeSlot)
	}

	// Closing the audio-focus slot hands focus to the next live slot.
	if err := view.Click("关闭画面 1"); err != nil {
		t.Fatalf("click close primary: %v", err)
	}
	view.Frame()
	s = a.splitState()
	if s.slots[0].channel != nil || s.slots[0].vp != nil {
		t.Fatal("closed primary slot must be cleared")
	}
	if s.activeSlot != 1 {
		t.Fatalf("activeSlot after closing primary = %d, want 1", s.activeSlot)
	}
	if a.slotMuted(1) || s.slots[1].vp.Muted() {
		t.Fatal("the next live slot must become audible")
	}

	// closeSplitRuntime tears down every remaining slot and drops the runtime.
	a.closeSplitRuntime()
	if a.splitWindowOpen() {
		t.Fatal("closeSplitRuntime must remove the split runtime")
	}
	if _, ok := splitStates.Load(a); ok {
		t.Fatal("closeSplitRuntime must delete the splitStates entry")
	}
}

func TestRound58SplitSeedsCurrentPlayerWithoutPlayback(t *testing.T) {
	a := round58SplitApp(t)
	ch := model.Channel{
		model.KeyName:       "当前播放频道",
		model.KeyURL:        "http://example.test/current.m3u8",
		model.KeyGroupTitle: "分屏测试",
	}
	ch.EnsureKey()
	a.player.channel = ch
	a.player.configID = "cfg-3"

	a.seedSplitSlotFromCurrentPlayer()
	s := a.splitState()
	if s.slots[0].channel == nil || s.slots[0].title != "当前播放频道" {
		t.Fatalf("seed slot 0 title = %q", s.slots[0].title)
	}
	if s.slots[0].configID != "cfg-3" || s.slots[0].streamURL != ch.URL() {
		t.Fatalf("seed metadata = %q / %q", s.slots[0].configID, s.slots[0].streamURL)
	}
	if s.slots[0].vp != nil || s.slots[0].relaySess != nil {
		t.Fatal("seeding must not start playback")
	}
	if s.activeSlot != 0 || a.slotMuted(1) != true || a.slotMuted(0) != false {
		t.Fatal("seeded slot must take audio focus")
	}

	other := model.Channel{model.KeyName: "另一个频道", model.KeyURL: "http://example.test/other.m3u8"}
	other.EnsureKey()
	a.player.channel = other
	a.seedSplitSlotFromCurrentPlayer()
	if got := a.splitState().slots[0].title; got != "当前播放频道" {
		t.Fatalf("seed ran twice and overwrote slot 0: %q", got)
	}
}

func TestRound58SplitPickerSearchEscapeAndClearAll(t *testing.T) {
	a := round58SplitApp(t)
	installRound58SplitPlayback(t)
	view := ui.NewTester(a.splitWindowView, 960, 600)
	view.Frame()

	// The picker search filters the virtualized channel list.
	if err := view.Click(round58SplitPickLabel(a.settings.language, 1)); err != nil {
		t.Fatalf("open picker: %v (texts=%q)", err, view.Texts())
	}
	view.Frame()
	if err := view.Click("搜索频道"); err != nil {
		t.Fatalf("focus picker search: %v", err)
	}
	view.Type("分屏频道3")
	view.Frame()
	if !view.HasText("分屏频道3") || view.HasText("分屏频道1") {
		t.Fatalf("search must narrow the picker: %q", view.Texts())
	}
	if err := view.Click("分屏频道3"); err != nil {
		t.Fatalf("pick filtered channel: %v (texts=%q)", err, view.Texts())
	}
	view.Frame()
	s := a.splitState()
	if s.slots[1].title != "分屏频道3" || s.activeSlot != 1 {
		t.Fatalf("filtered pick assigned %q active=%d", s.slots[1].title, s.activeSlot)
	}

	// Esc closes only the picker first.
	if err := view.Click(round58SplitPickLabel(a.settings.language, 2)); err != nil {
		t.Fatalf("open picker again: %v", err)
	}
	view.Frame()
	if a.splitState().pickerSlot != 2 {
		t.Fatalf("pickerSlot = %d, want 2", a.splitState().pickerSlot)
	}
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if a.splitState().pickerSlot != -1 {
		t.Fatal("Esc must close the picker")
	}
	if !a.splitWindowOpen() {
		t.Fatal("the first Esc must not close the window")
	}

	// 清空全部 empties the slots but keeps the window runtime.
	if err := view.Click("清空全部"); err != nil {
		t.Fatalf("click clear all: %v (texts=%q)", err, view.Texts())
	}
	view.Frame()
	s = a.splitState()
	for i := 0; i < maxSplitSlots; i++ {
		if s.slots[i].channel != nil || s.slots[i].vp != nil || s.slots[i].relaySess != nil {
			t.Fatalf("clear all left slot %d alive", i+1)
		}
	}
	if s.activeSlot != 0 || s.pickerSlot != -1 {
		t.Fatalf("clear all state = active %d picker %d", s.activeSlot, s.pickerSlot)
	}
	if !a.splitWindowOpen() {
		t.Fatal("clear all must not close the window")
	}

	// With no picker open, Esc asks the window manager to close the window and tears the
	// runtime down even when the native close hook is absent or does not do it itself.
	if err := view.Click(round58SplitPickLabel(a.settings.language, 0)); err != nil {
		t.Fatalf("open picker before Esc: %v", err)
	}
	view.Frame()
	if err := view.Click("分屏频道4"); err != nil {
		t.Fatalf("assign before Esc: %v (texts=%q)", err, view.Texts())
	}
	view.Frame()
	live := a.splitState()
	if live.slots[0].channel == nil || live.slots[0].vp == nil {
		t.Fatal("expected a live slot before Esc")
	}
	closeCalled := false
	a.dispatchMu.Lock()
	a.closeSplitFn = func() { closeCalled = true }
	a.dispatchMu.Unlock()
	view.Key(0, ui.KeyEscape)
	if !closeCalled {
		t.Fatal("Esc with the picker closed must ask window.go to close the split window")
	}
	if live.slots[0].channel != nil || live.slots[0].vp != nil || live.slots[0].relaySess != nil {
		t.Fatal("Esc must tear down every live slot")
	}
}

// TestRound58SplitLateStartupAttachesToSwappedOwner reproduces the P0 race: a startup in flight
// on slot 2 must attach to wherever that slot moved after a swap, never to the index it started
// at (which now holds a live player), and must not stop its own relay.
func TestRound58SplitLateStartupAttachesToSwappedOwner(t *testing.T) {
	a := round58SplitApp(t)
	installRound58SplitPlayback(t)
	cfg := a.activeConfig()

	// Slot 1 is live before the race begins.
	a.assignSplitSlotChannel(0, cfg.ID, cfg.Channels[0])
	s := a.splitState()
	liveVP := s.slots[0].vp
	primaryTitle := s.slots[0].title
	if liveVP == nil {
		t.Fatal("slot 1 must be live before the swap race")
	}

	// Start slot 2 asynchronously: the hook leaves it loading with no player attached yet.
	prevPlayback := splitSlotPlaybackFn
	splitSlotPlaybackFn = func(a *app, idx int, ch model.Channel) {}
	a.assignSplitSlotChannel(1, cfg.ID, cfg.Channels[1])
	splitSlotPlaybackFn = prevPlayback

	s = a.splitState()
	startID := s.slots[1].startID
	winGen := s.windowGen
	inflightTitle := s.slots[1].title
	if startID == 0 {
		t.Fatal("an in-flight startup must own a unique start token")
	}
	if !s.slots[1].loading || s.slots[1].vp != nil {
		t.Fatal("the test hook must leave slot 2 in flight")
	}

	// Swap the in-flight slot with the live primary: the token moves to index 0.
	a.swapSplitSlotWithMain(1)
	s = a.splitState()
	if s.slots[0].startID != startID || s.slots[0].title != inflightTitle {
		t.Fatalf("swap did not move the in-flight slot to the primary position: startID=%d title=%q",
			s.slots[0].startID, s.slots[0].title)
	}
	if s.slots[1].vp != liveVP || s.slots[1].title != primaryTitle {
		t.Fatal("the live player must move to slot 2 on swap")
	}

	stopped := 0
	prevStop := splitStopSessionFn
	splitStopSessionFn = func(sess *player.Session) {
		stopped++
		sess.Stop()
	}
	t.Cleanup(func() { splitStopSessionFn = prevStop })

	opened := 0
	prevOpen := a.testOpenVideoURL
	a.testOpenVideoURL = func(string) (*ui.VideoPlayer, error) {
		opened++
		return ui.NewVideoPlayer(&round58SplitDecoder{})
	}
	t.Cleanup(func() { a.testOpenVideoURL = prevOpen })

	sess := &player.Session{ID: "late-swap", LocalURL: "http://127.0.0.1:9/late-swap.m3u8"}
	a.finishSplitStartup(startID, winGen, sess, nil)

	s = a.splitState()
	if stopped != 0 {
		t.Fatalf("an owned startup must not stop its relay, stopped=%d", stopped)
	}
	if opened != 1 {
		t.Fatalf("native player opens = %d, want 1", opened)
	}
	if s.slots[1].vp != liveVP || s.slots[1].title != primaryTitle {
		t.Fatal("the live view swapped into slot 2 was overwritten by the late startup")
	}
	if s.slots[0].vp == nil || s.slots[0].vp == liveVP {
		t.Fatal("the completed startup must attach a fresh player to slot 1")
	}
	if s.slots[0].relaySess != sess {
		t.Fatal("the completed startup must attach its relay to slot 1")
	}
	if s.slots[0].loading || s.slots[0].errMsg != "" {
		t.Fatalf("attached slot still loading=%v err=%q", s.slots[0].loading, s.slots[0].errMsg)
	}
	if s.activeSlot != 0 || s.slots[0].vp.Muted() || !liveVP.Muted() {
		t.Fatal("audio focus must stay on the primary view after the late attach")
	}
}

// TestRound58SplitLateStartupAfterReopenStopsRelay reproduces the P0 reopen race: a startup that
// began before closeSplitRuntime must stop its own relay and never touch a reopened window.
func TestRound58SplitLateStartupAfterReopenStopsRelay(t *testing.T) {
	a := round58SplitApp(t)
	cfg := a.activeConfig()

	prevPlayback := splitSlotPlaybackFn
	splitSlotPlaybackFn = func(a *app, idx int, ch model.Channel) {}
	a.assignSplitSlotChannel(2, cfg.ID, cfg.Channels[2])
	splitSlotPlaybackFn = prevPlayback

	s := a.splitState()
	startID, winGen := s.slots[2].startID, s.windowGen
	if startID == 0 {
		t.Fatal("in-flight startup token missing")
	}

	a.closeSplitRuntime()
	if a.splitWindowOpen() {
		t.Fatal("closeSplitRuntime must drop the runtime")
	}
	reopened := a.splitState()
	if reopened.windowGen == winGen {
		t.Fatalf("reopened window reused window generation %d", winGen)
	}

	stopped := 0
	prevStop := splitStopSessionFn
	splitStopSessionFn = func(sess *player.Session) {
		stopped++
		sess.Stop()
	}
	t.Cleanup(func() { splitStopSessionFn = prevStop })
	prevOpen := a.testOpenVideoURL
	a.testOpenVideoURL = func(string) (*ui.VideoPlayer, error) {
		t.Error("a startup from a closed window must not open a native player")
		return nil, nil
	}
	t.Cleanup(func() { a.testOpenVideoURL = prevOpen })

	sess := &player.Session{ID: "late-reopen", LocalURL: "http://127.0.0.1:9/late-reopen.m3u8"}
	a.finishSplitStartup(startID, winGen, sess, nil)

	if stopped != 1 {
		t.Fatalf("late relay stopped %d times, want 1", stopped)
	}
	reopened = a.splitState()
	for i := range reopened.slots {
		if reopened.slots[i].vp != nil || reopened.slots[i].relaySess != nil || reopened.slots[i].startID != 0 {
			t.Fatalf("slot %d must stay untouched after the reopen", i+1)
		}
	}
}

// TestRound58SplitSupersededStartupStopsRelay covers the same-window variant: a retry replaces
// the in-flight token, so the older completion owns no slot and must stop its relay.
func TestRound58SplitSupersededStartupStopsRelay(t *testing.T) {
	a := round58SplitApp(t)
	installRound58SplitPlayback(t)
	cfg := a.activeConfig()

	prevPlayback := splitSlotPlaybackFn
	splitSlotPlaybackFn = func(a *app, idx int, ch model.Channel) {}
	a.assignSplitSlotChannel(3, cfg.ID, cfg.Channels[3])
	splitSlotPlaybackFn = prevPlayback

	s := a.splitState()
	oldStartID, winGen := s.slots[3].startID, s.windowGen
	if oldStartID == 0 {
		t.Fatal("in-flight startup token missing")
	}

	// A retry supersedes the in-flight startup and attaches a player synchronously.
	a.startSlotPlayback(3)
	s = a.splitState()
	retryVP := s.slots[3].vp
	if retryVP == nil || s.slots[3].startID == oldStartID {
		t.Fatal("retry must attach a player under a fresh startup token")
	}

	stopped := 0
	prevStop := splitStopSessionFn
	splitStopSessionFn = func(sess *player.Session) {
		stopped++
		sess.Stop()
	}
	t.Cleanup(func() { splitStopSessionFn = prevStop })

	sess := &player.Session{ID: "superseded", LocalURL: "http://127.0.0.1:9/superseded.m3u8"}
	a.finishSplitStartup(oldStartID, winGen, sess, nil)

	if stopped != 1 {
		t.Fatalf("superseded relay stopped %d times, want 1", stopped)
	}
	s = a.splitState()
	if s.slots[3].vp != retryVP {
		t.Fatal("the superseded completion must not replace the retry's player")
	}
	if s.slots[3].relaySess != nil {
		t.Fatal("the superseded relay must not attach")
	}
}

// TestRound58SplitPickerRefreshWithEmptyQuery reproduces the P1 staleness: reopening the picker
// with an empty query must rebuild the filtered list when the config or favorites changed.
func TestRound58SplitPickerRefreshWithEmptyQuery(t *testing.T) {
	a := round58SplitApp(t)
	installRound58SplitPlayback(t)
	view := ui.NewTester(a.splitWindowView, 960, 600)
	view.Frame()

	// First open caches the source with an empty query.
	a.openSplitPicker(0)
	view.Frame()
	if !view.HasText("分屏频道1") {
		t.Fatalf("picker must list the active config channels: %q", view.Texts())
	}
	a.closeSplitPicker()

	// Replace the active config's channels while the picker is closed.
	cfg := a.activeConfig()
	cfg.Channels = []model.Channel{
		round58SplitChannel("改版频道A", 101),
		round58SplitChannel("改版频道B", 102),
	}
	a.configRevs[cfg.ID]++
	a.openSplitPicker(0)
	view.Frame()
	if !view.HasText("改版频道A") || !view.HasText("改版频道B") {
		t.Fatalf("reopened picker must show the new channels: %q", view.Texts())
	}
	if view.HasText("分屏频道1") {
		t.Fatalf("reopened picker must not show stale channels: %q", view.Texts())
	}

	// Emptying the config falls back to favorites, and favorites edits must refresh too.
	cfg.Channels = nil
	a.configRevs[cfg.ID]++
	a.favorites = []model.Favorite{{Channel: round58SplitChannel("收藏一台", 201), Seq: 1}}
	a.favoritesRev++
	a.closeSplitPicker()
	a.openSplitPicker(1)
	view.Frame()
	if !view.HasText("收藏一台") {
		t.Fatalf("favorites fallback must be shown for an empty config: %q", view.Texts())
	}

	a.closeSplitPicker()
	a.favorites = append(a.favorites, model.Favorite{Channel: round58SplitChannel("收藏二台", 202), Seq: 2})
	a.favoritesRev++
	a.openSplitPicker(1)
	view.Frame()
	if !view.HasText("收藏二台") {
		t.Fatalf("favorites edits must refresh the picker immediately: %q", view.Texts())
	}
}

func TestRound58SplitRendersInChineseAndEnglish(t *testing.T) {
	for _, lang := range []string{"简体中文", "English"} {
		for _, size := range [][2]int{{960, 600}, {640, 400}} {
			a := round58SplitApp(t)
			installRound58SplitPlayback(t)
			a.settings.language = lang
			view := ui.NewTester(a.splitWindowView, size[0], size[1])
			view.Frame()

			wantTitle := "多画面分屏"
			if lang == "English" {
				wantTitle = "Multi-view Split Screen"
			}
			if !view.HasText(wantTitle) {
				t.Fatalf("%s %dx%d: missing title %q: %q", lang, size[0], size[1], wantTitle, view.Texts())
			}
			gridLabel, mainSubLabel := i18n.T(lang, "四宫格"), i18n.T(lang, "主副分屏")
			if !view.HasText(gridLabel) || !view.HasText(mainSubLabel) {
				t.Fatalf("%s %dx%d: layout options missing: %q", lang, size[0], size[1], view.Texts())
			}

			// Switch layout and open the picker at both sizes and languages.
			if err := view.Click(mainSubLabel); err != nil {
				t.Fatalf("%s %dx%d: click mainSub: %v", lang, size[0], size[1], err)
			}
			view.Frame()
			if a.settings.splitLayoutMode != "mainSub" {
				t.Fatalf("%s %dx%d: layout mode not applied", lang, size[0], size[1])
			}
			if err := view.Click(round58SplitPickLabel(lang, 0)); err != nil {
				t.Fatalf("%s %dx%d: open picker: %v (texts=%q)", lang, size[0], size[1], err, view.Texts())
			}
			view.Frame()
			wantPicker := "选择分屏频道"
			if lang == "English" {
				wantPicker = "Choose Split Channel"
			}
			if !view.HasText(wantPicker) {
				t.Fatalf("%s %dx%d: picker title %q missing: %q", lang, size[0], size[1], wantPicker, view.Texts())
			}
			if err := view.Click("分屏频道1"); err != nil {
				t.Fatalf("%s %dx%d: pick channel: %v (texts=%q)", lang, size[0], size[1], err, view.Texts())
			}
			view.Frame()
			if a.splitState().slots[0].channel == nil {
				t.Fatalf("%s %dx%d: channel not assigned", lang, size[0], size[1])
			}
		}
	}
}

// round58Luminance is the WCAG relative luminance of c, so tests can hold overlay controls to
// light-on-dark contrast instead of guessing from theme tokens.
func round58Luminance(c ui.Color) float64 {
	channel := func(v uint8) float64 {
		s := float64(v) / 255
		if s <= 0.04045 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*channel(c.R) + 0.7152*channel(c.G) + 0.0722*channel(c.B)
}

// round58MaxLuminance reports the brightest pixel in rect, inset by 2 DIPs so a neighbor's edge
// never counts.
func round58MaxLuminance(img *image.RGBA, rect ui.Rect) float64 {
	best := 0.0
	b := img.Bounds()
	x0, y0 := int(rect.X)+2, int(rect.Y)+2
	x1, y1 := int(rect.X+rect.W)-2, int(rect.Y+rect.H)-2
	for y := max(y0, b.Min.Y); y < min(y1, b.Max.Y); y++ {
		for x := max(x0, b.Min.X); x < min(x1, b.Max.X); x++ {
			px := img.RGBAAt(x, y)
			best = max(best, round58Luminance(ui.RGB(px.R, px.G, px.B)))
		}
	}
	return best
}

// round58AverageLuminance reports the mean luminance in rect, inset by 2 DIPs. A dark-glass pill
// stays low even with bright ink on it, while a Light-theme white button would be near 1.
func round58AverageLuminance(img *image.RGBA, rect ui.Rect) float64 {
	var sum float64
	var n int
	b := img.Bounds()
	x0, y0 := int(rect.X)+2, int(rect.Y)+2
	x1, y1 := int(rect.X+rect.W)-2, int(rect.Y+rect.H)-2
	for y := max(y0, b.Min.Y); y < min(y1, b.Max.Y); y++ {
		for x := max(x0, b.Min.X); x < min(x1, b.Max.X); x++ {
			px := img.RGBAAt(x, y)
			sum += round58Luminance(ui.RGB(px.R, px.G, px.B))
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

// round58Contrast is the WCAG contrast ratio of two opaque colors.
func round58Contrast(a, b ui.Color) float64 {
	la, lb := round58Luminance(a), round58Luminance(b)
	hi, lo := max(la, lb), min(la, lb)
	return (hi + 0.05) / (lo + 0.05)
}

// round58BlendOver composites an alpha color over an opaque background, as a painter would.
func round58BlendOver(fg, bg ui.Color) ui.Color {
	fa := float64(fg.A) / 255
	channel := func(f, b uint8) uint8 {
		return uint8(math.Round(fa*float64(f) + (1-fa)*float64(b)))
	}
	return ui.RGB(channel(fg.R, bg.R), channel(fg.G, bg.G), channel(fg.B, bg.B))
}

// round58CoralEdge reports whether rect's frame shows the fixed coral border, which proves the
// Light theme's dark primary never paints the active tile.
func round58CoralEdge(img *image.RGBA, rect ui.Rect) bool {
	b := img.Bounds()
	points := [][2]int{
		{int(rect.X) + 1, int(rect.Y + rect.H/2)},
		{int(rect.X+rect.W) - 2, int(rect.Y + rect.H/2)},
		{int(rect.X + rect.W/2), int(rect.Y) + 1},
		{int(rect.X + rect.W/2), int(rect.Y+rect.H) - 2},
	}
	for _, p := range points {
		if p[0] < b.Min.X || p[0] >= b.Max.X || p[1] < b.Min.Y || p[1] >= b.Max.Y {
			continue
		}
		px := img.RGBAAt(p[0], p[1])
		if px.R > 150 && int(px.R) > int(px.G)+80 && int(px.R) > int(px.B)+60 {
			return true
		}
	}
	return false
}

// TestRound58SplitOpenChannelInSplit covers the cross-window entrypoint: it fills the first empty
// slot, replaces the audible slot once every slot is live, keeps config provenance, and asks the
// window manager to open or refocus the split window.
func TestRound58SplitOpenChannelInSplit(t *testing.T) {
	a := round58SplitApp(t)
	installRound58SplitPlayback(t)
	opens := 0
	a.dispatchMu.Lock()
	a.openSplitFn = func() { opens++ }
	a.dispatchMu.Unlock()
	t.Cleanup(func() {
		a.dispatchMu.Lock()
		a.openSplitFn = nil
		a.dispatchMu.Unlock()
	})
	cfg := a.activeConfig()

	a.openChannelInSplit(cfg.Channels[0], cfg.ID)
	if opens != 1 {
		t.Fatalf("openChannelInSplit opened the split window %d times, want 1", opens)
	}
	s := a.splitState()
	if s.slots[0].channel == nil || s.slots[0].title != "分屏频道1" || s.slots[0].configID != cfg.ID {
		t.Fatalf("slot 1 = title %q config %q, want 分屏频道1 from %q",
			s.slots[0].title, s.slots[0].configID, cfg.ID)
	}
	if s.activeSlot != 0 || a.slotMuted(0) || !a.slotMuted(1) {
		t.Fatalf("handed channel must take audio focus: active=%d muted(0)=%v muted(1)=%v",
			s.activeSlot, a.slotMuted(0), a.slotMuted(1))
	}
	if s.slots[0].vp == nil {
		t.Fatal("handed channel must start its own playback")
	}

	for i := 1; i < maxSplitSlots; i++ {
		a.openChannelInSplit(cfg.Channels[i], cfg.ID)
	}
	s = a.splitState()
	for i := 0; i < maxSplitSlots; i++ {
		if want := fmt.Sprintf("分屏频道%d", i+1); s.slots[i].title != want {
			t.Fatalf("slot %d title = %q, want %q", i+1, s.slots[i].title, want)
		}
	}
	if opens != maxSplitSlots {
		t.Fatalf("open calls = %d, want %d", opens, maxSplitSlots)
	}

	// With every slot live the handed channel replaces the audible slot alone.
	a.focusSplitSlot(1)
	a.openChannelInSplit(round58SplitChannel("第五频道", 501), "cfg-extra")
	s = a.splitState()
	if s.slots[1].title != "第五频道" || s.slots[1].configID != "cfg-extra" {
		t.Fatalf("full window must replace the focus slot: title=%q config=%q",
			s.slots[1].title, s.slots[1].configID)
	}
	if s.slots[0].title != "分屏频道1" || s.slots[2].title != "分屏频道3" || s.slots[3].title != "分屏频道4" {
		t.Fatalf("replacing must leave other slots alone: %q / %q / %q",
			s.slots[0].title, s.slots[2].title, s.slots[3].title)
	}
	if s.activeSlot != 1 || a.slotMuted(1) || !a.slotMuted(0) {
		t.Fatalf("replacement must take audio focus: active=%d muted(1)=%v", s.activeSlot, a.slotMuted(1))
	}
	if opens != maxSplitSlots+1 {
		t.Fatalf("open calls = %d, want %d", opens, maxSplitSlots+1)
	}
}

// TestRound58SplitOverlayContrastAndVideoFit covers the light-mode regression: the tile overlay
// controls draw fixed light ink over a dark bar in every theme, tile CTAs are dark-glass pills
// rather than white theme buttons, the audio-focus frame is the fixed coral (never the Light
// theme's dark primary) at a constant 2px width, and video defaults to ui.Contain so non-16:9
// streams are letterboxed instead of stretched.
func TestRound58SplitOverlayContrastAndVideoFit(t *testing.T) {
	a := round58SplitApp(t)
	installRound58SplitPlayback(t)
	a.settings.appearance = "浅色"
	view := ui.NewTester(a.splitWindowView, 1160, 700)
	view.Frame()

	// Before any channel is assigned, the empty tile's CTA renders. In Light mode a theme
	// button here would be a white box; the dark-glass pill keeps the fixed bright ink.
	ctaLabel := round58SplitPickLabel(a.settings.language, 0)
	ctaRect, ok := view.Find(ctaLabel)
	if !ok {
		t.Fatalf("empty tile CTA %q not found: %q", ctaLabel, view.Texts())
	}
	img := view.Image()
	if avg := round58AverageLuminance(img, ctaRect); avg > 0.45 {
		t.Fatalf("light-mode CTA average luminance = %.3f at %+v, want a dark-glass pill", avg, ctaRect)
	}
	if maxL := round58MaxLuminance(img, ctaRect); maxL < 0.6 {
		t.Fatalf("light-mode CTA ink luminance = %.3f at %+v, want bright light-on-dark ink", maxL, ctaRect)
	}

	round58AssignAllSlots(t, a, view)
	view.Frame()

	if got := round58Luminance(splitOverlayIconInk(false, false)); got < 0.85 {
		t.Fatalf("overlay icon ink luminance = %.3f, want light-on-dark", got)
	}
	if got := round58Luminance(splitGlassBarFill); got > 0.05 {
		t.Fatalf("overlay bar luminance = %.3f, want a dark bar", got)
	}

	// Tile frames keep one 2px width in both focus states, so switching audio focus never
	// resizes the picture; the active frame is the fixed coral with non-text contrast >= 3.
	activeW, activeColor := splitTileBorder(true)
	idleW, idleColor := splitTileBorder(false)
	if activeW != 2 || idleW != 2 {
		t.Fatalf("tile border widths = %v/%v, want a constant 2px", activeW, idleW)
	}
	tileBG := ui.Hex("#0B0D10")
	if got := round58Contrast(activeColor, tileBG); got < 3 {
		t.Fatalf("active tile border contrast = %.2f, want >= 3", got)
	}
	if got := round58Luminance(activeColor); got < 0.1 {
		t.Fatalf("active tile border luminance = %.3f, want the bright coral", got)
	}
	idleOverTile := round58BlendOver(idleColor, tileBG)
	if got := round58Contrast(idleOverTile, tileBG); got < 1.1 || got > 2.2 {
		t.Fatalf("idle tile border contrast = %.2f, want a subtle but visible frame", got)
	}

	// The active tile's rendered edge is the coral, not the Light theme's dark primary.
	activeLabel := i18n.Tf(a.settings.language, "画面 %d", a.splitState().activeSlot+1)
	tileRect, ok := view.Find(activeLabel)
	if !ok {
		t.Fatalf("active tile %q not found: %q", activeLabel, view.Texts())
	}
	if !round58CoralEdge(view.Image(), tileRect) {
		t.Fatalf("active tile %q has no coral frame at %+v", activeLabel, tileRect)
	}

	// The glass pills keep readable ink over their own fill in both themes.
	pillFill := round58BlendOver(splitGlassFill, tileBG)
	if got := round58Contrast(splitGlassInk, pillFill); got < 4.5 {
		t.Fatalf("glass pill ink contrast = %.2f, want >= 4.5", got)
	}
	if got := round58Contrast(ui.Hex("#FFFFFF"), splitGlassPrimaryFill); got < 4.5 {
		t.Fatalf("coral CTA white ink contrast = %.2f, want >= 4.5", got)
	}

	// Slot 1 is muted (slot 4 has the audio), so its audio icon is bright white over the bar.
	audioLabel := i18n.Tf(a.settings.language, "画面 %d 音频", 1)
	rect, ok := view.Find(audioLabel)
	if !ok {
		t.Fatalf("audio icon %q not found: %q", audioLabel, view.Texts())
	}
	if got := round58MaxLuminance(view.Image(), rect); got < 0.6 {
		t.Fatalf("light-mode audio icon luminance = %.3f at %+v, want a bright icon on the dark bar", got, rect)
	}

	// The default aspect letterboxes; only 铺满 crops to cover.
	for _, aspect := range []string{"自动", "16:9", "4:3", ""} {
		if got := splitVideoFit(aspect); got != ui.Contain {
			t.Fatalf("splitVideoFit(%q) = %v, want ui.Contain", aspect, got)
		}
	}
	if got := splitVideoFit("铺满"); got != ui.Cover {
		t.Fatalf("splitVideoFit(铺满) = %v, want ui.Cover", got)
	}
}

// TestRound58SplitAudibleReadoutAndPickerIsolation covers P2-8: the toolbar readout and the tile
// audio badge follow the tile that actually sounds, and M / 1-4 stand down while the channel
// picker is open so its search field and list own the keyboard.
func TestRound58SplitAudibleReadoutAndPickerIsolation(t *testing.T) {
	a := round58SplitApp(t)
	installRound58SplitPlayback(t)
	view := ui.NewTester(a.splitWindowView, 1160, 700)
	round58AssignAllSlots(t, a, view)
	view.Frame()

	if !view.HasText("当前发声：画面 4") {
		t.Fatalf("audible readout missing: %q", view.Texts())
	}
	if _, ok := view.Find("发声"); !ok {
		t.Fatalf("the audible tile must carry its badge: %q", view.Texts())
	}

	// Global mute silences the badge and the readout.
	if err := view.Click("静音全部"); err != nil {
		t.Fatalf("click mute all: %v (texts=%q)", err, view.Texts())
	}
	view.Frame()
	if view.HasText("当前发声：画面 4") || !view.HasText("当前发声：无") {
		t.Fatalf("muted readout = %q, want 当前发声：无", view.Texts())
	}
	if _, ok := view.Find("发声"); ok {
		t.Fatalf("a muted window must not show the audio badge: %q", view.Texts())
	}
	if err := view.Click("静音全部"); err != nil {
		t.Fatalf("click unmute all: %v", err)
	}
	view.Frame()
	if !view.HasText("当前发声：画面 4") {
		t.Fatalf("readout did not return after unmute: %q", view.Texts())
	}

	// Opening the picker isolates every background hotkey; Esc still closes it.
	a.openSplitPicker(0)
	view.Frame()
	view.Key(0, ui.Key2)
	view.Frame()
	if got := a.splitState().activeSlot; got != 3 {
		t.Fatalf("2 changed the audio focus while the picker was open: activeSlot=%d", got)
	}
	view.Key(0, ui.KeyM)
	view.Frame()
	if a.splitState().globalMuted {
		t.Fatal("M toggled mute while the picker was open")
	}
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if a.splitState().pickerSlot != -1 {
		t.Fatal("Esc must still close the picker")
	}
}

// TestRound58SplitTileErrorSummaryHidesInternals covers P2-6: the tile renders the shared clean
// error summary with its retry action even when the raw failure is a verbose FFmpeg/loopback
// dump, and the raw internals never reach the picture.
func TestRound58SplitTileErrorSummaryHidesInternals(t *testing.T) {
	a := round58SplitApp(t)
	installRound58SplitPlayback(t)
	cfg := a.activeConfig()
	a.assignSplitSlotChannel(0, cfg.ID, cfg.Channels[0])

	s := a.splitState()
	s.slots[0].vp.Close()
	s.slots[0].vp = nil
	s.slots[0].errMsg = "[hls @ 0x7ff812345678] Failed to open segment 12: " +
		"http://127.0.0.1:54123/seg12.ts\n404 Not Found"

	view := ui.NewTester(a.splitWindowView, 960, 600)
	view.Frame()

	if view.HasText("127.0.0.1") || view.HasText("0x7ff8") {
		t.Fatalf("tile leaked raw internals: %q", view.Texts())
	}
	want := i18n.T(a.settings.language, "直播源返回 404，频道可能已下线或链接已失效")
	if !view.HasText(want) {
		t.Fatalf("tile summary = %q, want %q", view.Texts(), want)
	}
	if _, ok := view.Find(i18n.T(a.settings.language, "重试")); !ok {
		t.Fatalf("retry action missing from the error tile: %q", view.Texts())
	}
}

// TestRound58SplitKeyboardLayoutAndEnter covers L and Enter: L toggles the layout, Enter opens the
// audible slot in the single player, and both stand down while the picker is open.
func TestRound58SplitKeyboardLayoutAndEnter(t *testing.T) {
	a := round58SplitApp(t)
	installRound58SplitPlayback(t)
	view := ui.NewTester(a.splitWindowView, 1160, 700)
	view.Frame()

	view.Key(0, ui.KeyL)
	view.Frame()
	if a.splitState().layoutMode != splitLayoutMainSub || a.settings.splitLayoutMode != splitLayoutMainSub {
		t.Fatalf("L did not switch to mainSub: runtime=%q settings=%q",
			a.splitState().layoutMode, a.settings.splitLayoutMode)
	}
	view.Key(0, ui.KeyL)
	view.Frame()
	if a.splitState().layoutMode != splitLayoutGrid || a.settings.splitLayoutMode != splitLayoutGrid {
		t.Fatalf("second L did not switch back to grid: runtime=%q", a.splitState().layoutMode)
	}

	// L stands down while the picker is open.
	a.openSplitPicker(0)
	view.Frame()
	view.Key(0, ui.KeyL)
	view.Frame()
	if a.splitState().layoutMode != splitLayoutGrid || a.splitState().pickerSlot != 0 {
		t.Fatalf("L must not act while the picker is open: layout=%q picker=%d",
			a.splitState().layoutMode, a.splitState().pickerSlot)
	}
	a.closeSplitPicker()
	view.Frame()

	openPlayer := 0
	a.openPlayerFn = func() { openPlayer++ }
	t.Cleanup(func() { a.openPlayerFn = nil })
	// An empty stream URL opens the single player without reaching the network.
	ch := round58SplitChannel("回车单屏频道", 601)
	ch[model.KeyURL] = ""
	a.assignSplitSlotChannel(0, "", ch)
	view.Frame()
	view.Key(0, ui.KeyEnter)
	view.Frame()
	if openPlayer != 1 {
		t.Fatalf("Enter opened the single player %d times, want 1", openPlayer)
	}
	if a.player.channel == nil || a.player.channel.Name() != "回车单屏频道" {
		t.Fatalf("Enter opened %v, want 回车单屏频道", a.player.channel)
	}

	// Enter stands down while the picker is open: it never opens the single player and never
	// assigns the picker's channel. The modal's own focused control may still take the key.
	a.openSplitPicker(1)
	view.Frame()
	view.Key(0, ui.KeyEnter)
	view.Frame()
	if openPlayer != 1 {
		t.Fatalf("Enter opened the single player while the picker was open: opens=%d", openPlayer)
	}
	if a.splitState().slots[1].channel != nil {
		t.Fatal("Enter must not assign a channel from the open picker")
	}
}

// TestRound58SplitMainSubNarrowTilesCollapse covers the narrow mainSub layout: secondary tiles
// collapse swap, single and change into one overflow menu, keep audio and close direct, and stay
// on screen at the window's 760x460 minimum with every title readable.
func TestRound58SplitMainSubNarrowTilesCollapse(t *testing.T) {
	a := round58SplitApp(t)
	installRound58SplitPlayback(t)
	a.settings.splitLayoutMode = "mainSub"
	view := ui.NewTester(a.splitWindowView, 760, 460)
	round58AssignAllSlots(t, a, view)
	view.Frame()

	for i := 0; i < maxSplitSlots; i++ {
		if want := fmt.Sprintf("分屏频道%d", i+1); !view.HasText(want) {
			t.Fatalf("narrow mainSub lost title %q: %q", want, view.Texts())
		}
		if _, ok := view.Find(i18n.Tf(a.settings.language, "画面 %d 音频", i+1)); !ok {
			t.Fatalf("narrow mainSub lost the audio control of view %d", i+1)
		}
		if _, ok := view.Find(i18n.Tf(a.settings.language, "关闭画面 %d", i+1)); !ok {
			t.Fatalf("narrow mainSub lost the close control of view %d", i+1)
		}
	}

	// Secondary tiles fold their three actions into the overflow menu.
	moreLabel := i18n.Tf(a.settings.language, "画面 %d 更多操作", 2)
	if _, ok := view.Access(moreLabel); !ok {
		t.Fatalf("narrow secondary tile is missing %q", moreLabel)
	}
	for _, collapsed := range []string{
		i18n.Tf(a.settings.language, "将画面 %d 换到主画面", 2),
		i18n.Tf(a.settings.language, "在单屏播放画面 %d", 2),
		i18n.Tf(a.settings.language, "更换画面 %d 的频道", 2),
	} {
		if _, ok := view.Access(collapsed); ok {
			t.Fatalf("narrow secondary tile still shows %q", collapsed)
		}
	}
	if err := view.Click(moreLabel); err != nil {
		t.Fatalf("open overflow menu: %v (texts=%q)", err, view.Texts())
	}
	menu := view.Menu()
	for _, want := range []string{
		i18n.Tf(a.settings.language, "将画面 %d 换到主画面", 2),
		i18n.Tf(a.settings.language, "在单屏播放画面 %d", 2),
		i18n.Tf(a.settings.language, "更换画面 %d 的频道", 2),
	} {
		if !containsString(menu, want) {
			t.Fatalf("overflow menu %q is missing %q", menu, want)
		}
	}
	view.CloseMenu()

	// A wide window keeps all three controls on every secondary tile.
	wide := ui.NewTester(a.splitWindowView, 1160, 700)
	wide.Frame()
	if _, ok := wide.Access(moreLabel); ok {
		t.Fatalf("wide secondary tile must not collapse into %q", moreLabel)
	}
	if _, ok := wide.Access(i18n.Tf(a.settings.language, "将画面 %d 换到主画面", 2)); !ok {
		t.Fatal("wide secondary tile must keep its swap control")
	}
}

// TestRound58SplitTileContextMenu covers the tile right-click menu: it offers the slot's actions,
// leaves out what an empty slot cannot do, and its items act on the slot.
func TestRound58SplitTileContextMenu(t *testing.T) {
	a := round58SplitApp(t)
	installRound58SplitPlayback(t)
	view := ui.NewTester(a.splitWindowView, 1160, 700)
	round58AssignAllSlots(t, a, view)
	view.Frame()

	if err := view.RightClick(i18n.Tf(a.settings.language, "画面 %d", 2)); err != nil {
		t.Fatalf("right-click view 2: %v", err)
	}
	menu := view.Menu()
	for _, want := range []string{
		i18n.T(a.settings.language, "聚焦音频"),
		i18n.T(a.settings.language, "与主画面交换"),
		i18n.T(a.settings.language, "在单屏播放"),
		i18n.T(a.settings.language, "更换频道"),
		i18n.T(a.settings.language, "关闭画面"),
	} {
		if !containsString(menu, want) {
			t.Fatalf("tile menu %q is missing %q", menu, want)
		}
	}

	// Swap keeps the primary view's counterparts and moves the chosen view to the main slot.
	if err := view.ChooseMenuItem(i18n.T(a.settings.language, "与主画面交换")); err != nil {
		t.Fatalf("choose swap: %v", err)
	}
	view.Frame()
	s := a.splitState()
	if s.slots[0].title != "分屏频道2" || s.slots[1].title != "分屏频道1" {
		t.Fatalf("menu swap left %q / %q", s.slots[0].title, s.slots[1].title)
	}

	// Close releases the slot.
	if err := view.RightClick(i18n.Tf(a.settings.language, "画面 %d", 2)); err != nil {
		t.Fatalf("right-click view 2 again: %v", err)
	}
	if err := view.ChooseMenuItem(i18n.T(a.settings.language, "关闭画面")); err != nil {
		t.Fatalf("choose close: %v", err)
	}
	view.Frame()
	s = a.splitState()
	if s.slots[1].channel != nil || s.slots[1].vp != nil {
		t.Fatal("menu close must release the slot")
	}

	// An empty slot offers only the channel picker.
	if err := view.RightClick(i18n.Tf(a.settings.language, "画面 %d", 2)); err != nil {
		t.Fatalf("right-click empty view 2: %v", err)
	}
	menu = view.Menu()
	if !containsString(menu, i18n.T(a.settings.language, "更换频道")) {
		t.Fatalf("empty tile menu %q is missing 更换频道", menu)
	}
	for _, absent := range []string{
		i18n.T(a.settings.language, "聚焦音频"),
		i18n.T(a.settings.language, "关闭画面"),
		i18n.T(a.settings.language, "在单屏播放"),
	} {
		if containsString(menu, absent) {
			t.Fatalf("empty tile menu %q must not offer %q", menu, absent)
		}
	}
	view.CloseMenu()

	// A failed slot adds Retry.
	a.splitState().slots[3].errMsg = "测试失败"
	view.Frame()
	if err := view.RightClick(i18n.Tf(a.settings.language, "画面 %d", 4)); err != nil {
		t.Fatalf("right-click failed view 4: %v", err)
	}
	if menu := view.Menu(); !containsString(menu, i18n.T(a.settings.language, "重试")) {
		t.Fatalf("failed tile menu %q is missing 重试", menu)
	}
	view.CloseMenu()
}

// TestRound58SplitStreamOptionsAutoEngineOrder pins APTV Ch. 7.1's engine order in the split
// slot relay options: "自动 1" starts the enhanced (transmux) engine and falls back to the
// system player, "自动 2" starts the system player, and the RTSP/deinterlace transport switches
// reach the relay in every mode.
func TestRound58SplitStreamOptionsAutoEngineOrder(t *testing.T) {
	a := round58SplitApp(t)
	cfg := a.activeConfig()
	ch := cfg.Channels[0]
	a.settings.rtspOverTCP = true
	a.settings.rtspRedirect = true
	a.settings.autoDeinterlace = true
	a.settings.deinterlaceDoubleRate = true

	cases := []struct {
		player string
		want   bool
	}{
		{"自动 1", false},
		{"自动 2", true},
		{"增强播放器", true},
		{"系统播放器", false},
	}
	for _, tc := range cases {
		a.settings.defaultPlayer = tc.player
		opts, err := a.splitSlotStreamOptions(cfg, ch, ch.URL())
		if err != nil {
			t.Fatalf("%s: splitSlotStreamOptions: %v", tc.player, err)
		}
		if opts.ForceTransmux != tc.want {
			t.Fatalf("%s: ForceTransmux = %t, want %t", tc.player, opts.ForceTransmux, tc.want)
		}
		if opts.URL != ch.URL() {
			t.Fatalf("%s: URL = %q, want %q", tc.player, opts.URL, ch.URL())
		}
		if !opts.RTSPOverTCP || !opts.RTSPRedirect || !opts.AutoDeinterlace || !opts.DeinterlaceDoubleRate {
			t.Fatalf("%s: transport options not forwarded: %+v", tc.player, opts)
		}
		if opts.IsFinite || opts.AllowLocalFile {
			t.Fatalf("%s: a live split slot must stay non-finite and refuse local files: %+v", tc.player, opts)
		}
	}
}

// TestRound58SplitLayoutOrderMatchesAPTV pins APTV Ch. 14.1's SplitLayoutMode declaration order:
// mainSub (1+3) is the first toolbar option and grid (2x2) the second, at runtime and on screen.
func TestRound58SplitLayoutOrderMatchesAPTV(t *testing.T) {
	if splitLayoutModes[0] != splitLayoutMainSub || splitLayoutModes[1] != splitLayoutGrid {
		t.Fatalf("layout segment order = %v, want [mainSub grid]", splitLayoutModes)
	}
	if splitLayoutModeIndex(splitLayoutMainSub) != 0 || splitLayoutModeIndex(splitLayoutGrid) != 1 {
		t.Fatalf("layout index mapping wrong: mainSub=%d grid=%d",
			splitLayoutModeIndex(splitLayoutMainSub), splitLayoutModeIndex(splitLayoutGrid))
	}
	wantLabel := map[string]string{splitLayoutMainSub: "主副分屏", splitLayoutGrid: "四宫格"}
	for _, mode := range splitLayoutModes {
		if got := splitLayoutLabels[splitLayoutModeIndex(mode)]; got != wantLabel[mode] {
			t.Fatalf("mode %q maps to label %q, want %q", mode, got, wantLabel[mode])
		}
	}

	for _, lang := range []string{"简体中文", "English"} {
		a := round58SplitApp(t)
		a.settings.language = lang
		view := ui.NewTester(a.splitWindowView, 960, 600)
		view.Frame()
		mainSubRect, okMain := view.Find(i18n.T(lang, "主副分屏"))
		gridRect, okGrid := view.Find(i18n.T(lang, "四宫格"))
		if !okMain || !okGrid {
			t.Fatalf("%s: layout segment labels missing: %q", lang, view.Texts())
		}
		if mainSubRect.X >= gridRect.X {
			t.Fatalf("%s: mainSub must render left of grid: mainSub.X=%.1f grid.X=%.1f",
				lang, mainSubRect.X, gridRect.X)
		}
	}
}

// containsString reports whether s holds want, keeping the menu assertions above readable.
func containsString(s []string, want string) bool {
	for _, v := range s {
		if v == want {
			return true
		}
	}
	return false
}
