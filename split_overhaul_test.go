package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/store"
)

func TestSplitLayoutModeCatalog(t *testing.T) {
	cases := []struct {
		mode  string
		count int
		index int
	}{
		{splitLayout2x1, 2, 0},
		{splitLayoutMainSub, 4, 1},
		{splitLayoutGrid, 4, 2},
		{splitLayout3x2, 6, 3},
		{splitLayout3x3, 9, 4},
		{"unknown", 0, 0},
	}
	for _, tc := range cases {
		if got := splitLayoutSlotCount(tc.mode); got != tc.count {
			t.Errorf("splitLayoutSlotCount(%q) = %d, want %d", tc.mode, got, tc.count)
		}
		if got := splitLayoutModeIndex(tc.mode); got != tc.index {
			t.Errorf("splitLayoutModeIndex(%q) = %d, want %d", tc.mode, got, tc.index)
		}
	}
	if len(splitDigitKeys) != maxSplitSlots || splitDigitKeys[maxSplitSlots-1] != ui.Key9 {
		t.Fatalf("splitDigitKeys = %v, want 1..9", splitDigitKeys)
	}
}

func TestSplitSlotCompactThresholds(t *testing.T) {
	cases := []struct {
		mode string
		idx  int
		winW float32
		want bool
	}{
		{splitLayout2x1, 0, 759, true},
		{splitLayout2x1, 0, 760, false},
		{splitLayoutMainSub, 0, 1000, false},
		{splitLayoutMainSub, 1, 1279, true},
		{splitLayoutMainSub, 1, 1280, false},
		{splitLayoutGrid, 0, 959, true},
		{splitLayoutGrid, 0, 960, false},
		{splitLayout3x2, 0, 1379, true},
		{splitLayout3x3, 5, 1380, false},
	}
	for _, tc := range cases {
		if got := splitSlotCompact(tc.mode, tc.idx, tc.winW); got != tc.want {
			t.Errorf("splitSlotCompact(%q,%d,%v) = %t, want %t", tc.mode, tc.idx, tc.winW, got, tc.want)
		}
	}
}

// TestSplitShrinkTearsDownHiddenSlots covers the shrink invariant: switching 3x3 -> 3x2 stops
// the three hidden tiles synchronously, clears their startup tokens, and reconciles picker,
// zoom, deferred handoff and audio owner.
func TestSplitShrinkTearsDownHiddenSlots(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayout3x3
	a.settings.splitLayoutMode = splitLayout3x3
	s.zoomedSlot = 7
	s.pickerSlot = 8
	s.activeSlot = 8
	s.deferredAudioHandoff = true
	s.deferredAudioHandoffIdx = 8
	fakes := make([]*fakeNativePlayerSurface, maxSplitSlots)
	for i := 0; i < maxSplitSlots; i++ {
		ch := splitNativeTestChannel(fmt.Sprintf("收缩分屏%d", i+1), i+1)
		fakes[i] = newFakeNativePlayerSurface("test-native")
		s.slots[i] = splitSlot{
			channel:    &ch,
			title:      ch.Name(),
			startID:    nextSplitStartID(),
			nativeSurf: fakes[i],
			nativeSnap: player.BackendSnapshot{State: "playing"},
		}
	}

	a.setSplitLayoutMode(splitLayout3x2)

	if s.layoutMode != splitLayout3x2 || a.settings.splitLayoutMode != splitLayout3x2 {
		t.Fatalf("layout mode = %q / setting %q, want grid6", s.layoutMode, a.settings.splitLayoutMode)
	}
	for i := 6; i < maxSplitSlots; i++ {
		slot := &s.slots[i]
		if slot.channel != nil || slot.startID != 0 || slot.nativeSurf != nil {
			t.Fatalf("hidden slot %d was not cleared: %+v", i, slot)
		}
		if closed, stopped := splitNativeFakeClosed(fakes[i]); !closed || !stopped {
			t.Fatalf("hidden slot %d surface = closed:%t stopped:%t, want both", i, closed, stopped)
		}
	}
	if s.zoomedSlot != -1 {
		t.Fatalf("zoomedSlot = %d, want -1 after a layout change", s.zoomedSlot)
	}
	if s.pickerSlot != -1 {
		t.Fatalf("pickerSlot = %d, want -1 after the picker target was hidden", s.pickerSlot)
	}
	if s.deferredAudioHandoff {
		t.Fatal("deferred handoff pointing at a hidden slot must be cleared")
	}
	if s.activeSlot != 0 {
		t.Fatalf("activeSlot = %d, want 0 after reconciling away from hidden slot 8", s.activeSlot)
	}
	if closed, stopped := splitNativeFakeClosed(fakes[0]); closed || stopped {
		t.Fatal("visible slot 0 must keep its surface playing")
	}
}

// TestSplitExpandKeepsVisibleSlots checks that growing the layout only adds empty capacity.
func TestSplitExpandKeepsVisibleSlots(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayout2x1
	a.settings.splitLayoutMode = splitLayout2x1
	ch := splitNativeTestChannel("扩展分屏", 1)
	fake := newFakeNativePlayerSurface("test-native")
	s.slots[0] = splitSlot{channel: &ch, startID: nextSplitStartID(), nativeSurf: fake, nativeSnap: player.BackendSnapshot{State: "playing"}}

	a.setSplitLayoutMode(splitLayout3x3)
	if s.slots[0].nativeSurf != fake || s.slots[0].startID == 0 {
		t.Fatal("expanding must not disturb an existing tile")
	}
	for i := 2; i < maxSplitSlots; i++ {
		if s.slots[i].channel != nil || s.slots[i].startID != 0 {
			t.Fatalf("new slot %d should start empty", i)
		}
	}
}

// TestSplitSwapSlotsMovesAudioAndHandoff covers drag-swap's zero-restart invariant: slot structs
// move wholesale, and both the audio owner and a deferred EOF handoff follow their tile.
func TestSplitSwapSlotsMovesAudioAndHandoff(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayout3x3
	ch2 := splitNativeTestChannel("交换二", 2)
	ch7 := splitNativeTestChannel("交换七", 7)
	s.slots[2] = splitSlot{channel: &ch2, startID: 22, nativeSurf: newFakeNativePlayerSurface("test-native")}
	s.slots[7] = splitSlot{channel: &ch7, startID: 77, nativeSurf: newFakeNativePlayerSurface("test-native")}
	s.activeSlot = 2
	s.deferredAudioHandoff = true
	s.deferredAudioHandoffIdx = 4
	s.pickerSlot = 2
	s.zoomedSlot = 7

	if !a.swapSplitSlots(2, 7) {
		t.Fatal("swapSplitSlots refused a valid visible pair")
	}
	if s.slots[2].channel != &ch7 || s.slots[2].startID != 77 {
		t.Fatalf("slot 2 = %+v, want the tile from slot 7", s.slots[2])
	}
	if s.slots[7].channel != &ch2 || s.slots[7].startID != 22 {
		t.Fatalf("slot 7 = %+v, want the tile from slot 2", s.slots[7])
	}
	if s.activeSlot != 7 {
		t.Fatalf("activeSlot = %d, want 7 (audio follows the tile)", s.activeSlot)
	}
	if !s.deferredAudioHandoff || s.deferredAudioHandoffIdx != 4 {
		t.Fatalf("unrelated deferred handoff moved: %+v", s)
	}
	if s.pickerSlot != 7 || s.zoomedSlot != 2 {
		t.Fatalf("picker = %d, zoom = %d, want 7/2 after swap", s.pickerSlot, s.zoomedSlot)
	}
	// Dropping onto an empty tile also swaps, leaving the source empty.
	if !a.swapSplitSlots(7, 8) || s.slots[8].channel != &ch2 || s.slots[7].channel != nil {
		t.Fatal("swap onto an empty visible tile must move the channel")
	}
	// Hidden capacity and self-swaps are refused.
	if a.swapSplitSlots(8, 8) || a.swapSplitSlots(0, 9) {
		t.Fatal("swap must refuse self and out-of-range targets")
	}
}

// TestSplitZoomPausesBackgroundAndRestores covers enter/exit zoom with the background-pause
// toggle: entering pauses playing siblings, exiting resumes them, and zoomPaused never touches
// powerPaused.
func TestSplitZoomPausesBackgroundAndRestores(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	s.pauseOthersOnZoom = true
	ch0 := splitNativeTestChannel("缩放一", 1)
	ch1 := splitNativeTestChannel("缩放二", 2)
	f0 := newFakeNativePlayerSurface("test-native")
	f1 := newFakeNativePlayerSurface("test-native")
	s.slots[0] = splitSlot{channel: &ch0, startID: 1, nativeSurf: f0, nativeSnap: player.BackendSnapshot{State: "playing"}}
	s.slots[1] = splitSlot{channel: &ch1, startID: 2, nativeSurf: f1, nativeSnap: player.BackendSnapshot{State: "playing"}}
	s.activeSlot = 1
	stale := splitLiveProgress{positionSec: 1, lastProgressAt: time.Now().Add(-time.Minute)}
	s.slots[1].liveProgress = stale

	if !a.enterSplitZoom(s, 0) {
		t.Fatal("enterSplitZoom refused a populated visible tile")
	}
	if s.zoomedSlot != 0 || s.activeSlot != 0 {
		t.Fatalf("zoom = %d active = %d, want 0/0", s.zoomedSlot, s.activeSlot)
	}
	if !s.slots[1].zoomPaused || s.slots[1].powerPaused {
		t.Fatalf("sibling zoomPaused/powerPaused = %t/%t, want true/false", s.slots[1].zoomPaused, s.slots[1].powerPaused)
	}
	if !f1.paused {
		t.Fatal("background sibling surface was not paused")
	}

	if s.slots[1].liveProgress != (splitLiveProgress{}) {
		t.Fatal("pause retained stale live progress")
	}

	// A zoom-paused tile must never look stalled to the runtime health poll.
	oldStart := s.slots[1].startID
	s.slots[1].nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 0}
	a.reapSplitSlotRuntimeFailures(s, time.Now().Add(2*nativeLiveStallTimeout), false)
	if s.slots[1].startID != oldStart || s.slots[1].errMsg != "" {
		t.Fatal("health poll acted on a deliberately zoom-paused tile")
	}

	s.slots[1].liveProgress = stale
	if !a.exitSplitZoom(s) {
		t.Fatal("exitSplitZoom reported no active zoom")
	}
	if s.zoomedSlot != -1 || s.slots[1].zoomPaused {
		t.Fatalf("after exit zoom = %d sibling zoomPaused = %t", s.zoomedSlot, s.slots[1].zoomPaused)
	}
	if s.slots[1].liveProgress != (splitLiveProgress{}) {
		t.Fatal("resume retained stale live progress")
	}
	if !f1.playing {
		t.Fatal("background sibling did not resume")
	}
	if a.exitSplitZoom(s) {
		t.Fatal("exitSplitZoom must report false with no active zoom")
	}

	// Closing the zoomed tile returns the grid and never leaves a giant empty tile.
	if !a.enterSplitZoom(s, 0) {
		t.Fatal("re-enter zoom failed")
	}
	a.closeSplitSlot(0)
	if s.zoomedSlot != -1 || s.slots[0].channel != nil {
		t.Fatalf("closing the zoomed tile left zoom=%d channel=%v", s.zoomedSlot, s.slots[0].channel)
	}
}

func TestSplitZoomBackgroundPauseSurvivesSleepHandoff(t *testing.T) {
	for _, action := range []string{"exit", "unpause", "switch tile"} {
		t.Run(action, func(t *testing.T) {
			a := splitNativeTestApp(t)
			s := a.splitState()
			s.zoomedSlot = 0
			s.pauseOthersOnZoom = true
			var fakes [3]*fakeNativePlayerSurface
			for i := range fakes {
				ch := splitNativeTestChannel("Sleep and zoom", i)
				ch[model.KeyMediaMode] = "vod"
				fakes[i] = newFakeNativePlayerSurface("test-native")
				s.slots[i] = splitSlot{
					channel: &ch, startID: nextSplitStartID(), nativeSurf: fakes[i],
					nativeSnap: player.BackendSnapshot{State: "playing", PositionSec: 38.5},
					zoomPaused: i != 0,
				}
			}

			frontID, backgroundID, otherID := s.slots[0].startID, s.slots[1].startID, s.slots[2].startID
			if !a.pauseSplitSlotsForSuspend() || !s.slots[1].powerPaused || s.slots[1].zoomPaused {
				t.Fatal("suspend did not take ownership of the zoom-paused slot")
			}
			a.resumeSplitSlotsAfterSuspend()
			if s.slots[0].startID == frontID || s.slots[1].startID != backgroundID || s.slots[2].startID != otherID {
				t.Errorf("wake must reconnect the zoomed slot and defer the background")
			}
			const wantPosition = 38500 * time.Millisecond
			if got := s.slots[1].wakePosition; got != wantPosition {
				t.Errorf("background wake position = %v, want %v", got, wantPosition)
			}
			switch action {
			case "exit":
				a.exitSplitZoom(s)
			case "unpause":
				a.toggleSplitPauseOthersOnZoom(s)
			case "switch tile":
				a.enterSplitZoom(s, 1)
				if s.slots[2].startID != otherID {
					t.Error("switching zoom targets also reconnected a hidden tile")
				}
			}
			if s.slots[1].startID == backgroundID || s.slots[1].powerPaused {
				t.Fatal("releasing the zoom pause must reconnect the VOD")
			}
			a.applySplitNativeSnapshot(s.slots[1].startID, s.windowGen, fakes[1], player.BackendSnapshot{State: "ready"})
			if fakes[1].seekPos != wantPosition.Seconds() || s.slots[1].wakePosition != 0 {
				t.Fatalf("reconnected VOD seek = %v, pending = %v", fakes[1].seekPos, s.slots[1].wakePosition)
			}
		})
	}
}

func TestSplitPresetNameValidation(t *testing.T) {
	for _, name := range []string{"", "   ", strings.Repeat("a", maxSplitPresetNameLen+1), "bad\x00name", "\u200b", "name\u202e"} {
		if _, err := splitPresetValidateName(name); err == nil {
			t.Fatalf("splitPresetValidateName(%q) accepted an invalid name", name)
		}
	}
	got, err := splitPresetValidateName("  我的预设  ")
	if err != nil || got != "我的预设" {
		t.Fatalf("valid name normalized to %q (%v), want 我的预设", got, err)
	}
	if _, err := splitPresetValidateName(strings.Repeat("界", maxSplitPresetNameLen)); err != nil {
		t.Fatalf("64-rune name rejected: %v", err)
	}
}

// splitPresetTestApp builds an app with one config-backed channel and one favorite channel.
func splitPresetTestApp(t *testing.T) (*app, *model.Config, model.Channel, model.Channel) {
	t.Helper()
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	cfgCh := model.Channel{model.KeyName: "配置频道", model.KeyURL: "https://example.test/config.m3u8"}
	cfgCh.EnsureKey()
	cfgCh.EnsureEntryID("entry-config")
	favCh := model.Channel{model.KeyName: "收藏频道", model.KeyURL: "https://example.test/fav.m3u8"}
	favCh.EnsureKey()
	favCh.EnsureEntryID("entry-fav")
	cfg := &model.Config{ID: "cfg-preset", Title: "预设测试配置", Channels: []model.Channel{cfgCh}}
	a.configs = []*model.Config{cfg}
	a.configsByID = map[string]*model.Config{cfg.ID: cfg}
	a.activeConfigID = cfg.ID
	a.favorites = []model.Favorite{{Key: favCh.Key(), Channel: favCh}}
	return a, cfg, cfgCh, favCh
}

func splitPresetTestSlot(ch model.Channel, cfgID, title string, trustedLocal bool) splitSlot {
	return splitSlot{
		channel:          &ch,
		configID:         cfgID,
		title:            title,
		streamURL:        ch.URL(),
		routes:           []model.Channel{ch},
		trustedLocalFile: trustedLocal,
	}
}

// TestSplitPresetSaveStoresOnlyReferences verifies the zero-credential invariant and the skip of
// ephemeral/local tiles.
func TestSplitPresetSaveStoresOnlyReferences(t *testing.T) {
	a, cfg, cfgCh, favCh := splitPresetTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	eph := model.Channel{model.KeyName: "临时频道", model.KeyURL: "https://example.test/ephemeral.m3u8"}
	eph.EnsureKey()
	local := model.Channel{model.KeyName: "本地频道", model.KeyURL: "file:///tmp/local.mkv"}
	s.slots[0] = splitPresetTestSlot(cfgCh, cfg.ID, "配置频道", false)
	s.slots[1] = splitPresetTestSlot(favCh, "", "收藏频道", false)
	s.slots[2] = splitPresetTestSlot(eph, "", "临时频道", false)
	s.slots[3] = splitPresetTestSlot(local, "", "本地频道", true)
	s.activeSlot = 1

	rev := a.store.SettingsVersion()
	preset, skipped, err := a.saveSplitPresetCurrent(s, "  我的预设  ")
	if err != nil {
		t.Fatalf("saveSplitPresetCurrent: %v", err)
	}
	if got := a.store.SettingsVersion(); got != rev {
		t.Fatalf("split presets advanced the UI settings revision: %d -> %d", rev, got)
	}
	if preset.Name != "我的预设" || preset.LayoutMode != splitLayoutGrid || preset.ActiveSlot != 1 {
		t.Fatalf("saved preset = %+v", preset)
	}
	if len(preset.Slots) != 2 || skipped != 2 {
		t.Fatalf("saved %d refs / skipped %d, want 2/2", len(preset.Slots), skipped)
	}
	if preset.Slots[0].ConfigID != cfg.ID || preset.Slots[0].EntryID != cfgCh.EntryID() {
		t.Fatalf("config ref = %+v", preset.Slots[0])
	}
	if preset.Slots[1].ConfigID != "" || preset.Slots[1].ChannelKey != favCh.Key() {
		t.Fatalf("favorite ref = %+v", preset.Slots[1])
	}
	raw, ok, err := a.store.GetSetting(store.SplitPresetsSettingKey)
	if err != nil || !ok {
		t.Fatalf("preset setting missing: ok=%t err=%v", ok, err)
	}
	for _, secret := range []string{"http://", "https://", "file://", "example.test", "config.m3u8", "fav.m3u8"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("stored preset leaked %q: %s", secret, raw)
		}
	}
	var env splitPresetsEnvelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil || env.Version != 1 || len(env.Presets) != 1 {
		t.Fatalf("stored envelope = %+v (%v)", env, err)
	}
}

// TestSplitPresetLoadResolvesLiveChannels covers live resolution, partial loads and layout
// restoration.
func TestSplitPresetLoadResolvesLiveChannels(t *testing.T) {
	a, cfg, cfgCh, favCh := splitPresetTestApp(t)
	prev := splitSlotPlaybackFn
	t.Cleanup(func() { splitSlotPlaybackFn = prev })
	splitSlotPlaybackFn = func(a *app, idx int, ch model.Channel) {}
	a.settings.language = "简体中文"
	s := a.splitState()
	s.layoutMode = splitLayout3x2
	s.slots[0] = splitPresetTestSlot(cfgCh, cfg.ID, "配置频道", false)
	s.slots[1] = splitPresetTestSlot(favCh, "", "收藏频道", false)
	preset, _, err := a.saveSplitPresetCurrent(s, "直播预设")
	if err != nil {
		t.Fatal(err)
	}

	// The subscription refreshed: the channel name and URL changed in place.
	refreshed := model.Channel{model.KeyName: "配置频道（新）", model.KeyURL: "https://example.test/config-v2.m3u8"}
	refreshed.EnsureKey()
	if id := cfgCh.EntryID(); id != "" {
		refreshed[model.KeyEntryID] = id
	}
	cfg.Channels[0] = refreshed

	s = a.splitState()
	s.layoutMode = splitLayout2x1
	loaded, missing, readFailed := a.loadSplitPreset(s, preset)
	if loaded != 2 || missing != 0 || readFailed != 0 {
		t.Fatalf("load = %d loaded / %d missing / %d readFailed, want 2/0/0", loaded, missing, readFailed)
	}
	if s.layoutMode != splitLayout3x2 {
		t.Fatalf("layout = %q, want the preset's grid6", s.layoutMode)
	}
	if s.slots[0].channel == nil || s.slots[0].channel.Name() != "配置频道（新）" {
		t.Fatalf("slot 0 did not resolve live channel: %+v", s.slots[0].channel)
	}
	if s.slots[1].channel == nil || s.slots[1].channel.Name() != "收藏频道" {
		t.Fatalf("slot 1 favorite did not resolve: %+v", s.slots[1].channel)
	}
	if s.activeSlot != preset.ActiveSlot {
		t.Fatalf("activeSlot = %d, want preset's %d", s.activeSlot, preset.ActiveSlot)
	}

	// A deleted channel no longer resolves; the rest of the preset still loads.
	cfg.Channels = nil
	loaded, missing, readFailed = a.loadSplitPreset(s, preset)
	if loaded != 1 || missing != 1 || readFailed != 0 {
		t.Fatalf("partial load = %d loaded / %d missing / %d readFailed, want 1/1/0", loaded, missing, readFailed)
	}
	if s.slots[0].channel != nil {
		t.Fatal("missing config channel must leave its slot empty")
	}
	if s.slots[1].channel == nil {
		t.Fatal("favorite channel must still load")
	}
}

// TestSplitPresetLimitOverwriteAndRename covers the 24-preset cap, duplicate-name overwrite and
// rename/delete behavior.
func TestSplitPresetLimitOverwriteAndRename(t *testing.T) {
	a, cfg, cfgCh, _ := splitPresetTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	s.slots[0] = splitPresetTestSlot(cfgCh, cfg.ID, "配置频道", false)
	for i := 0; i < maxSplitPresets; i++ {
		if _, _, err := a.saveSplitPresetCurrent(s, fmt.Sprintf("预设 %d", i)); err != nil {
			t.Fatalf("save %d: %v", i, err)
		}
	}
	if len(s.presets) != maxSplitPresets {
		t.Fatalf("preset count = %d, want %d", len(s.presets), maxSplitPresets)
	}
	if _, _, err := a.saveSplitPresetCurrent(s, "超出上限"); err == nil {
		t.Fatal("saving past the cap must fail")
	}
	firstID := s.presets[0].ID
	if _, _, err := a.saveSplitPresetCurrent(s, "预设 0"); err != nil {
		t.Fatalf("duplicate name must overwrite: %v", err)
	}
	if len(s.presets) != maxSplitPresets || s.presets[0].ID != firstID {
		t.Fatalf("overwrite changed the list: len=%d firstID=%q want %q", len(s.presets), s.presets[0].ID, firstID)
	}
	if err := a.renameSplitPreset(s, firstID, "预设 1"); err == nil {
		t.Fatal("renaming onto another preset's name must fail")
	}
	if err := a.renameSplitPreset(s, firstID, "重命名后的预设"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := a.deleteSplitPreset(s, firstID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(s.presets) != maxSplitPresets-1 || splitPresetIndex(s, firstID) >= 0 {
		t.Fatal("delete did not remove the preset")
	}
}

// TestSplitPresetsReloadOnStoreEpoch covers the device-local cache refresh after a backup restore
// or settings reset bumps the store epoch.
func TestSplitPresetsReloadOnStoreEpoch(t *testing.T) {
	a, _, _, _ := splitPresetTestApp(t)
	s := a.splitState()
	a.reloadSplitPresetsIfNeeded(s)
	s.presets = []splitPreset{{ID: "stale", Name: "旧预设", LayoutMode: splitLayoutGrid}}

	env := splitPresetsEnvelope{Version: 1, Presets: []splitPreset{{
		ID: "fresh", Name: "恢复后预设", LayoutMode: splitLayout3x2,
		Slots: []splitPresetSlotRef{{Slot: 0, ChannelKey: "k"}},
	}}}
	data, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.store.SetSetting(store.SplitPresetsSettingKey, string(data)); err != nil {
		t.Fatal(err)
	}
	a.storeEpoch.Add(1)
	a.reloadSplitPresetsIfNeeded(s)
	if len(s.presets) != 1 || s.presets[0].ID != "fresh" {
		t.Fatalf("presets after epoch bump = %+v, want the store's fresh preset", s.presets)
	}
}

// TestSplitNativeOpenConfigLowMemoryProfile covers the dense-grid open request: enhancement is
// off, the buffer is capped, and the unset DPI preference drops to the fluent variant.
func TestSplitNativeOpenConfigLowMemoryProfile(t *testing.T) {
	a := splitNativeTestApp(t)
	a.settings.preferredDPI = "默认"
	a.settings.miniBufferTime = 10
	a.player.qualityEnhance = true
	a.player.frameInterp = true
	surf := newFakeNativePlayerSurface("test-native")
	const rawURL = "http://example.test/live.m3u8"
	ch := model.Channel{model.KeyURL: rawURL}
	opts, err := a.splitSlotStreamOptions(nil, ch, rawURL)
	if err != nil {
		t.Fatal(err)
	}

	s := a.splitState()
	s.layoutMode = splitLayout3x3
	cfg := a.splitNativeOpenConfig(s, 0, surf, rawURL, opts)
	if !cfg.LowMemoryProfile || cfg.QualityEnhance || cfg.FrameInterp {
		t.Fatalf("dense grid config = %+v, want low-memory with enhancement off", cfg)
	}
	if cfg.MiniBufferSec != 3 {
		t.Fatalf("dense grid MiniBufferSec = %v, want capped at 3", cfg.MiniBufferSec)
	}
	if cfg.PreferredDPI != string(player.DPILow) {
		t.Fatalf("dense grid PreferredDPI = %q, want low", cfg.PreferredDPI)
	}

	s.layoutMode = splitLayoutGrid
	cfg = a.splitNativeOpenConfig(s, 0, surf, rawURL, opts)
	if cfg.LowMemoryProfile || !cfg.QualityEnhance || !cfg.FrameInterp {
		t.Fatalf("2x2 config = %+v, want full quality", cfg)
	}
	if cfg.MiniBufferSec != 10 {
		t.Fatalf("2x2 MiniBufferSec = %v, want the user's 10", cfg.MiniBufferSec)
	}
	if cfg.PreferredDPI != string(player.DPIMain) {
		t.Fatalf("2x2 PreferredDPI = %q, want main", cfg.PreferredDPI)
	}

	// An explicit HD preference is never overridden by the low-memory profile.
	s.layoutMode = splitLayout3x3
	a.settings.preferredDPI = "高清优先"
	if cfg := a.splitNativeOpenConfig(s, 0, surf, rawURL, opts); cfg.PreferredDPI != string(player.DPIHigh) {
		t.Fatalf("explicit HD preference = %q, want high", cfg.PreferredDPI)
	}
}

// TestSplitDoubleClickZoomsAndEscapeRestores drives the real window: a double click on a populated
// tile zooms it, and Escape returns to the grid before it could close the window.
func TestSplitDoubleClickZoomsAndEscapeRestores(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	a.settings.splitLayoutMode = splitLayoutGrid
	ch := splitNativeTestChannel("双击缩放", 1)
	s.slots[0] = splitSlot{channel: &ch, title: ch.Name(), configID: "", streamURL: ch.URL(), routes: []model.Channel{ch}}

	view := newUITester(t, a.splitWindowView, 960, 600)
	view.Frame()
	rect, ok := view.Find("画面 1")
	if !ok {
		t.Fatalf("tile 1 not found: %q", view.Texts())
	}
	// Click the quiet top-left corner: the idle card's centered Play button owns
	// the tile's geometric center, and a double click there is a Play click.
	point := ui.Point{X: rect.X + 16, Y: rect.Y + 16}
	view.ClickCount(point, 2)
	view.Frame()
	if s.zoomedSlot != 0 {
		t.Fatalf("double click did not zoom slot 0 (zoomedSlot=%d, texts=%q)", s.zoomedSlot, view.Texts())
	}
	if !view.HasText("返回分屏 (Esc)") || view.HasText("← 返回分屏 (Esc)") {
		t.Fatalf("zoom bar has incorrect back text: %q", view.Texts())
	}
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if s.zoomedSlot != -1 {
		t.Fatalf("Escape did not leave zoom (zoomedSlot=%d)", s.zoomedSlot)
	}
}

// TestSplitApplySettingsShrinksHiddenSlots covers the Settings path: changing the default
// layout while Split is open routes through the shrink-safe helper instead of assigning the
// mode silently and leaving hidden decoders running.
func TestSplitApplySettingsShrinksHiddenSlots(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayout3x3
	a.settings.splitLayoutMode = splitLayout3x3
	for i := 6; i < 9; i++ {
		ch := splitNativeTestChannel(fmt.Sprintf("设置收缩%d", i+1), i+1)
		fake := newFakeNativePlayerSurface("test-native")
		s.slots[i] = splitSlot{channel: &ch, startID: nextSplitStartID(), nativeSurf: fake, nativeSnap: player.BackendSnapshot{State: "playing"}}
		s.activeSlot = i
	}
	prev := a.settings
	prev.splitLayoutMode = splitLayout3x3
	cur := a.settings
	cur.splitLayoutMode = splitLayout3x2
	a.settings = cur

	a.splitApplySettings(prev, cur)

	if s.layoutMode != splitLayout3x2 {
		t.Fatalf("layout = %q, want grid6", s.layoutMode)
	}
	for i := 6; i < 9; i++ {
		if s.slots[i].channel != nil || s.slots[i].nativeSurf != nil || s.slots[i].startID != 0 {
			t.Fatalf("Settings shrink left hidden slot %d running: %+v", i, s.slots[i])
		}
	}
}

// TestSplitPresetPopoverAndModalRender exercises the presets UI wiring so a malformed popover
// or modal cannot ship silently.
func TestSplitPresetPopoverAndModalRender(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayout3x3
	a.settings.splitLayoutMode = splitLayout3x3
	ch := splitNativeTestChannel("预设界面", 1)
	s.slots[0] = splitSlot{channel: &ch, title: ch.Name()}
	s.presets = []splitPreset{{
		ID: "ui-preset", Name: "界面预设", LayoutMode: splitLayout3x2, ActiveSlot: 0,
		Slots: []splitPresetSlotRef{{Slot: 0, ChannelKey: ch.Key(), DisplayName: ch.Name()}},
	}}
	s.presetsLoaded = true
	s.presetsEpoch = a.storeEpoch.Load()
	s.presetMenuOpen = true

	view := newUITester(t, a.splitWindowView, 900, 600)
	view.Frame()
	if !view.HasText("界面预设") || !view.HasText("保存当前布局…") {
		t.Fatalf("presets popover missing rows: %q", view.Texts())
	}

	s.presetMenuOpen = false
	s.presetModalOpen = true
	s.presetModalMode = splitPresetModalSave
	s.presetModalName = "界面预设"
	a.publishUI(changeSplitLayout)
	view.Frame()
	if !view.HasText("保存预设") || !view.HasText("将覆盖同名预设「界面预设」") {
		t.Fatalf("save modal missing validation hint: %q", view.Texts())
	}
}

func TestSplitZoomTeardownDoesNotPlayRemovedTiles(t *testing.T) {
	for _, action := range []string{"clear", "load preset", "shrink"} {
		t.Run(action, func(t *testing.T) {
			a := splitNativeTestApp(t)
			s := a.splitState()
			s.layoutMode = splitLayout3x3
			s.zoomedSlot = 0
			s.pauseOthersOnZoom = true
			fake := newFakeNativePlayerSurface("test-native")
			fake.Pause()
			ch := splitNativeTestChannel("Hidden tile", 7)
			s.slots[6] = splitSlot{channel: &ch, nativeSurf: fake, zoomPaused: true}
			visible := newFakeNativePlayerSurface("test-native")
			visible.Pause()
			s.slots[1] = splitSlot{channel: &ch, nativeSurf: visible, zoomPaused: true}
			switch action {
			case "clear":
				a.clearSplitSlots()
			case "load preset":
				a.loadSplitPreset(s, splitPreset{LayoutMode: splitLayout3x2})
			case "shrink":
				a.setSplitLayoutMode(splitLayout3x2)
			}
			if s.zoomedSlot != -1 || fake.playing {
				t.Fatalf("zoom = %d, Play called on removed background = %t, want -1/false", s.zoomedSlot, fake.playing)
			}
			if action == "shrink" && !visible.playing {
				t.Fatal("shrinking must resume a background tile that stays visible")
			}
			if action != "shrink" && visible.playing {
				t.Fatal("clear and preset load must not resume any removed tile")
			}
		})
	}
}

func TestSplitShrinkRestoresMainAudioWithIdleActiveSlot(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayout3x3
	ch := splitNativeTestChannel("Idle seed", 1)
	s.slots[0] = splitSlot{channel: &ch}
	s.slots[6] = splitSlot{channel: &ch, nativeSurf: newFakeNativePlayerSurface("test-native")}
	s.activeSlot = 0
	s.mutedMainPlayerBySplit = true
	a.player.muted = true
	a.setSplitLayoutMode(splitLayout3x2)
	if a.player.muted || s.mutedMainPlayerBySplit {
		t.Fatal("removing the last playing split slot must restore main-player audio")
	}
}

func TestSplitPresetMutationsRollBackOnPersistenceFailure(t *testing.T) {
	a, cfg, ch, _ := splitPresetTestApp(t)
	s := a.splitState()
	s.slots[0] = splitPresetTestSlot(ch, cfg.ID, ch.Name(), false)
	for _, name := range []string{"First", "Second", "Third"} {
		if _, _, err := a.saveSplitPresetCurrent(s, name); err != nil {
			t.Fatal(err)
		}
	}
	before := append([]splitPreset(nil), s.presets...)
	id := before[1].ID
	for _, failure := range []string{"restore pending", "restore lock busy"} {
		t.Run(failure, func(t *testing.T) {
			if failure == "restore pending" {
				a.storeRestorePending.Store(true)
				defer a.storeRestorePending.Store(false)
			} else {
				a.storeRestoreMu.Lock()
				defer a.storeRestoreMu.Unlock()
			}
			for _, tc := range []struct {
				name   string
				mutate func() error
			}{
				{"rename", func() error { return a.renameSplitPreset(s, id, "Changed") }},
				{"delete", func() error { return a.deleteSplitPreset(s, id) }},
				{"overwrite", func() error { _, err := a.overwriteSplitPreset(s, id); return err }},
				{"save", func() error { _, _, err := a.saveSplitPresetCurrent(s, "New"); return err }},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if err := tc.mutate(); err == nil {
						t.Error("preset mutation reported success while a restore blocked the write")
					}
					if !reflect.DeepEqual(s.presets, before) {
						t.Errorf("failed mutation modified the preset cache: %+v", s.presets)
						s.presets = append([]splitPreset(nil), before...)
					}
				})
			}
		})
	}
}

func TestSplitPresetPersistenceRefusesStaleEpoch(t *testing.T) {
	a, _, _, _ := splitPresetTestApp(t)
	s := a.splitState()
	a.reloadSplitPresetsIfNeeded(s)
	a.storeEpoch.Add(1)
	if err := a.persistSplitPresets(s); err == nil {
		t.Fatal("persist accepted a cache from before a store epoch change")
	}
	if _, ok, err := a.store.GetSetting(store.SplitPresetsSettingKey); ok || err != nil {
		t.Fatalf("store read = present:%t err:%v after stale write", ok, err)
	}
}

func TestSplitPresetSaveAtCapacityThroughPopover(t *testing.T) {
	a, cfg, ch, _ := splitPresetTestApp(t)
	a.settings.language = string(i18n.LangEn)
	s := a.splitState()
	s.slots[0] = splitPresetTestSlot(ch, cfg.ID, ch.Name(), false)
	for i := 1; i <= maxSplitPresets; i++ {
		if _, _, err := a.saveSplitPresetCurrent(s, fmt.Sprintf("Preset %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	firstID := s.presets[0].ID
	s.presetMenuOpen = true
	view := newUITester(t, a.splitWindowView, 960, 600)
	view.Frame()
	if view.Click(i18n.T(string(i18n.LangEn), "保存当前布局…")) != nil || !s.presetModalOpen {
		t.Error("Save Current Layout must open the modal at capacity")
		a.openSplitPresetSaveModal(s)
	}
	s.presetModalName = "Over the limit"
	a.submitSplitPresetModal(s)
	want := i18n.Tf(string(i18n.LangEn), "预设数量已达上限（%d）", maxSplitPresets)
	if s.presetModalErr != want || !s.presetModalOpen {
		t.Errorf("capacity error = %q, modal open = %t, want %q and open", s.presetModalErr, s.presetModalOpen, want)
	}
	s.presetModalName = "Preset 1"
	a.submitSplitPresetModal(s)
	if s.presetModalOpen || len(s.presets) != maxSplitPresets || s.presets[0].ID != firstID {
		t.Fatal("submitting the existing name at capacity must overwrite the same preset")
	}
}

func TestSplitDeletePresetReportsDeletedName(t *testing.T) {
	a, cfg, ch, _ := splitPresetTestApp(t)
	s := a.splitState()
	s.slots[0] = splitPresetTestSlot(ch, cfg.ID, ch.Name(), false)
	for _, name := range []string{"首个预设", "下个预设"} {
		if _, _, err := a.saveSplitPresetCurrent(s, name); err != nil {
			t.Fatal(err)
		}
	}
	s.presetMenuOpen = true
	view := newUITester(t, a.splitWindowView, 960, 600)
	view.Frame()
	if view.Click("删除 首个预设") != nil {
		t.Fatalf("first delete click failed")
	}
	view.Frame()
	if len(s.presets) != 2 {
		t.Fatalf("first delete click must only arm confirmation, got %+v", s.presets)
	}
	if view.Click("再次点击确认删除 首个预设") != nil || len(s.presets) != 1 || s.presets[0].Name != "下个预设" {
		t.Fatalf("second delete click did not remove the first preset: %+v", s.presets)
	}
	// The notice may still wait in the scoped queue or already show as a toast
	// through the window's toast host, so accept either.
	named := view.HasText("已删除预设「首个预设」")
	for _, n := range a.scopedNotices {
		if n.scope == winScopeSplit && n.toast.Title == "已删除预设「首个预设」" {
			named = true
		}
	}
	if !named {
		t.Fatalf("delete notice did not name the deleted preset: %+v", a.scopedNotices)
	}
}

func TestSplitPresetPopoverEscapeAndMutualExclusion(t *testing.T) {
	for _, action := range []string{"escape", "clear", "picker", "digit", "mute", "layout"} {
		t.Run(action, func(t *testing.T) {
			a := splitNativeTestApp(t)
			s := a.splitState()
			ch := splitNativeTestChannel("Channel", 1)
			s.slots[1] = splitPresetTestSlot(ch, "", ch.Name(), false)
			s.presetMenuOpen = true
			s.clearConfirmOpen = action == "escape"
			view := newUITester(t, a.splitWindowView, 960, 600)
			view.Frame()
			switch action {
			case "escape":
				view.Key(0, ui.KeyEscape)
				if !s.clearConfirmOpen {
					t.Error("Escape must dismiss Presets before Clear All")
				}
			case "clear":
				if view.Click("清空全部") != nil || !s.clearConfirmOpen {
					t.Fatal("Clear All did not open its confirmation")
				}
			case "picker":
				a.openSplitPicker(0)
			case "digit":
				view.Key(0, ui.Key2)
			case "mute":
				view.Key(0, ui.KeyM)
			case "layout":
				view.Key(0, ui.KeyL)
			}
			if s.presetMenuOpen {
				t.Fatal("Presets should be closed")
			}
		})
	}
}

type splitRenderRecorder struct {
	*fakeNativePlayerSurface
	record func(string)
}

func (f *splitRenderRecorder) Render(key string, _ func() int) {
	f.record(key)
}

// TestSplitDragSwapPreservesSurfaces covers the tile surface lifetime: mounting
// the window renders each tile's native surface once, an unrelated tile's
// health tick never remounts a sibling's surface, and a drag-swap moves the
// live slot structs (and their load-keyed surfaces) without restarting them.
func TestSplitDragSwapPreservesSurfaces(t *testing.T) {
	for _, mode := range []string{splitLayoutGrid, splitLayoutMainSub} {
		t.Run(mode, func(t *testing.T) {
			a := splitNativeTestApp(t)
			s := a.splitState()
			s.layoutMode = mode
			a.settings.splitLayoutMode = mode
			var renders [2][]string
			var startIDs [2]uint64
			for i := range renders {
				i := i
				ch := splitNativeTestChannel("Draggable", i)
				startIDs[i] = nextSplitStartID()
				s.slots[i] = splitSlot{
					channel: &ch,
					title:   ch.Name(),
					startID: startIDs[i],
					nativeSurf: &splitRenderRecorder{
						fakeNativePlayerSurface: newFakeNativePlayerSurface("test-native"),
						record:                  func(key string) { renders[i] = append(renders[i], key) },
					},
				}
			}
			first := s.slots[0].nativeSurf
			firstKey := "sp-native-" + strconv.FormatUint(startIDs[0], 10)
			view := newUITester(t, a.splitWindowView, 1100, 650)
			view.Frame()
			if len(renders[0]) != 1 || len(renders[1]) != 1 {
				t.Fatalf("mount should render each surface once: %v", renders)
			}
			if renders[0][0] != firstKey {
				t.Fatalf("slot 0 render key = %q, want its load identity %q", renders[0][0], firstKey)
			}

			// A health tick on slot 0 must not remount slot 1's surface.
			s.slots[0].nativeSnap = player.BackendSnapshot{State: "playing"}
			a.publishUI(changeSplitTiles | changeSplitLayout)
			view.Frame()
			if len(renders[0]) != 1 || len(renders[1]) != 1 {
				t.Fatalf("a slot-0 health tick remounted a surface: %v", renders)
			}

			from, ok1 := view.Find("画面 1")
			to, ok2 := view.Find("画面 2")
			if !ok1 || !ok2 {
				t.Fatalf("drag tiles are missing: %q", view.Texts())
			}
			view.Press(ui.Point{X: from.X + 16, Y: from.Y + 16}, 0)
			view.MoveTo(ui.Point{X: from.X + 40, Y: from.Y + 16})
			view.MoveTo(ui.Point{X: to.X + 16, Y: to.Y + 16})
			view.Release(ui.Point{X: to.X + 16, Y: to.Y + 16})
			view.Frame()
			if s.slots[1].nativeSurf != first {
				t.Fatal("drop did not swap the surfaces")
			}
			// The swap moved both load identities to new slots, so each surface
			// mounts once more under its own tab, never the other's.
			if len(renders[0]) != 2 || len(renders[1]) != 2 {
				t.Fatalf("swap should remount each moved surface once: %v", renders)
			}
		})
	}
}

func TestSplitZoomShortcutsIgnoreInvalidActiveSlot(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	view := newUITester(t, a.splitWindowView, 960, 600)
	for _, active := range []int{-1, maxSplitSlots} {
		s.activeSlot = active
		view.Frame()
		view.Key(0, ui.KeySpace)
		view.Key(0, ui.KeyF)
		if s.zoomedSlot != -1 {
			t.Fatalf("invalid active slot %d triggered zoom", active)
		}
	}
}

func TestSplitDenseGridPlaybackAndFallbackAvoidEnhancementRelay(t *testing.T) {
	for _, mode := range []string{splitLayoutGrid, splitLayout3x2, splitLayout3x3} {
		t.Run(mode, func(t *testing.T) {
			a := splitNativeTestApp(t)
			a.settings.defaultPlayer = "系统播放器"
			a.player.frameInterp = true
			a.player.qualityEnhance = true
			s := a.splitState()
			s.layoutMode = mode
			fake := newFakeNativePlayerSurface("test-native")
			installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })
			ch := model.Channel{model.KeyName: "Live", model.KeyURL: "https://example.test/live.m3u8"}
			s.slots[0] = splitPresetTestSlot(ch, "", "Live", false)
			dense := mode != splitLayoutGrid
			if repeats := a.splitSlotSystemWouldRepeatFFmpeg(&s.slots[0]); repeats == dense {
				t.Fatalf("System fallback repeats FFmpeg = %v for %s", repeats, mode)
			}
			if !dense {
				return
			}
			if failure := a.prepareSplitSlotPlayback(s, 0); failure != "" {
				t.Fatal(failure)
			}
			if s.slots[0].nativeSurf != fake {
				t.Fatal("dense tile did not use the native player")
			}
			req := splitNativeFakeOpen(fake)
			if !req.LowMemoryProfile || req.QualityEnhance || req.FrameInterp {
				t.Fatalf("dense tile opened with %+v", req)
			}
		})
	}
}

func TestSplitShrinkStopsRemovedDLNAReplayGuard(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayout3x3
	stops := 0
	guard := &dlnaGuardProxy{stopFn: func() { stops++ }}
	s.slots[6].dlnaReplayGuard = guard
	a.setSplitLayoutMode(splitLayout3x2)
	if guard.live() || stops != 1 || s.slots[6].dlnaReplayGuard != nil {
		t.Fatalf("shrink left replay guard live=%t after %d stops", guard.live(), stops)
	}
}

func TestSplitPresetReferencesBaseChannelAndFavoritedMedia(t *testing.T) {
	a, cfg, base, favorite := splitPresetTestApp(t)
	route := model.Channel{model.KeyName: "Alternate", model.KeyURL: "https://example.test/alternate"}
	route.EnsureEntryID("alternate")
	slot := splitPresetTestSlot(base, cfg.ID, route.Name(), false)
	slot.routes = append(slot.routes, route)
	slot.activeRoute = 1
	slot.streamURL = route.URL()
	ref, ok, err := a.splitPresetRefForSlot(&slot, 0)
	if err != nil || !ok || ref.ConfigID != cfg.ID || ref.EntryID != base.EntryID() || ref.ChannelKey != base.Key() ||
		ref.DisplayName != base.Name() || ref.Route != 1 {
		t.Fatalf("alternate-route ref = %+v, ok=%t, err=%v", ref, ok, err)
	}
	for _, media := range []string{"vod", "series"} {
		t.Run(media, func(t *testing.T) {
			ch := favorite.Clone()
			ch[model.KeyMediaMode] = "vod"
			ch[model.KeyStalkerMediaType] = media
			slot := splitPresetTestSlot(ch, cfg.ID, ch.Name(), false)
			a.favorites = []model.Favorite{{Key: favorite.Key(), Channel: ch}}
			ref, ok, err := a.splitPresetRefForSlot(&slot, 0)
			got, configID, resolved, resolveErr := a.resolveSplitPresetSlot(ref)
			if err != nil || !ok || ref.ConfigID != "" || resolveErr != nil || !resolved || configID != "" || got.Name() != ch.Name() {
				t.Fatalf("favorite media ref = %+v, ok=%t, err=%v, resolved=%t, resolveErr=%v", ref, ok, err, resolved, resolveErr)
			}
			a.favorites = nil
			if _, ok, err := a.splitPresetRefForSlot(&slot, 0); err != nil || ok {
				t.Fatalf("unfavorited media became a preset reference: ok=%t err=%v", ok, err)
			}
		})
	}
}

func TestSplitPresetPopoverActionsShareTheirPresetRow(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.presetsLoaded = true
	s.presetsEpoch = a.storeEpoch.Load()
	s.presets = []splitPreset{{ID: "a", Name: "Layout A"}, {ID: "b", Name: "Layout B"}}
	s.presetMenuOpen = true
	tester := newUITester(t, a.splitWindowView, 800, 600)
	tester.Frame()
	for _, p := range s.presets {
		load, ok := tester.Find(p.Name)
		if !ok || load.H == 0 {
			t.Fatalf("preset %s load button is missing: %+v", p.ID, load)
		}
		lastX := load.X
		for _, action := range []string{"覆盖", "重命名", "删除"} {
			label := action + " " + p.Name
			rect, found := tester.Find(label)
			if !found || rect.H == 0 || rect.X <= lastX || rect.Y >= load.Y+load.H || rect.Y+rect.H <= load.Y {
				t.Fatalf("%s bounds %+v are not beside the load button %+v", label, rect, load)
			}
			lastX = rect.X
		}
	}
	if err := tester.Click("重命名 Layout B"); err != nil {
		t.Fatal(err)
	}
	if !s.presetModalOpen || s.presetModalID != "b" {
		t.Fatal("second preset's rename button targeted the wrong row")
	}
}

func TestSplitPresetLoadDeduplicatesIDsNamesAndSlots(t *testing.T) {
	a := newTestAppWithStore(t)
	mode := splitLayoutGrid
	data, err := json.Marshal(splitPresetsEnvelope{
		Version: 1,
		Presets: []splitPreset{
			{ID: " first ", Name: " News ", LayoutMode: mode, Slots: []splitPresetSlotRef{
				{Slot: 0, EntryID: "keep", Route: -1}, {Slot: 0, EntryID: "duplicate"}, {Slot: 99},
			}},
			{ID: "first", Name: "Other", LayoutMode: mode},
			{ID: "second", Name: "News ", LayoutMode: mode},
			{ID: "bad\u2066", Name: "Invalid ID", LayoutMode: mode},
			{ID: " ", Name: "Empty ID", LayoutMode: mode},
			{ID: "second", Name: "Sports", LayoutMode: mode},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.store.SetSetting(store.SplitPresetsSettingKey, string(data)); err != nil {
		t.Fatal(err)
	}
	presets := a.loadSplitPresetsFromStore()
	if len(presets) != 2 || presets[0].ID != "first" || presets[0].Name != "News" || presets[1].Name != "Sports" {
		t.Fatalf("loaded presets = %+v", presets)
	}
	if slots := presets[0].Slots; len(slots) != 1 || slots[0].EntryID != "keep" || slots[0].Route != 0 {
		t.Fatalf("loaded slots = %+v", slots)
	}
	if _, err := splitPresetValidateName("name\xff"); err != errSplitPresetNameInvalid {
		t.Fatalf("invalid UTF-8 returned %v", err)
	}
}

func TestSplitStalkerNativeTilesAndOriginCredentialScoping(t *testing.T) {
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n"))
	}))
	t.Cleanup(cdnSrv.Close)

	var portalSrv *httptest.Server
	portalSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/same.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n"))
			return
		}
		action := r.URL.Query().Get("action")
		w.Header().Set("Content-Type", "application/json")
		switch action {
		case "handshake":
			_, _ = w.Write([]byte(`{"js":{"token":"tok-split-1"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "create_link":
			cmd := r.URL.Query().Get("cmd")
			switch {
			case strings.Contains(cmd, "cross"):
				_, _ = fmt.Fprintf(w, `{"js":{"cmd":"ffrt %s/live/cross.m3u8"}}`, cdnSrv.URL)
			case strings.Contains(cmd, "local"):
				_, _ = w.Write([]byte(`{"js":{"cmd":"ffrt file:///etc/passwd"}}`))
			default:
				_, _ = fmt.Fprintf(w, `{"js":{"cmd":"ffrt %s/live/same.m3u8"}}`, portalSrv.URL)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(portalSrv.Close)

	a := splitNativeTestApp(t)
	a.relaySrv = player.NewRelayServer(false)
	t.Cleanup(func() { _ = a.relaySrv.Close() })

	disp := installSplitQueuedDispatcher(t, a)
	fake := newFakeNativePlayerSurface("test-native")
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })

	cfg := &model.Config{
		ID:        "cfg-stalker",
		Title:     "Stalker Portal",
		Type:      model.ConfigTypeStalker,
		RemoteURL: portalSrv.URL + "/portal.php",
		Password:  "00:1A:79:AA:BB:CC",
		Headers: map[string]string{
			"Authorization":   "Bearer secret-portal-token",
			"Cookie":          "sid=portal-secret",
			"Referer":         portalSrv.URL + "/portal.php",
			"Connection":      "X-Portal-Secret",
			"X-Portal-Secret": "do-not-leak",
			"X-Safe-Header":   "allowed",
		},
	}
	a.configs = []*model.Config{cfg}
	a.configsByID = map[string]*model.Config{cfg.ID: cfg}

	// 1. Cross-origin resolved Stalker target plays via native surface and strips portal credentials.
	crossCh := model.Channel{
		model.KeyName:       "Cross CDN Stalker",
		model.KeyStalkerCmd: "ffrt /ch/cross",
		model.KeyMediaMode:  "live",
	}
	crossCh.EnsureKey()
	a.assignSplitSlotChannel(0, cfg.ID, crossCh)
	disp.waitAndDrain(t, 2*time.Second)

	s := a.splitState()
	if s.slots[0].errMsg != "" || s.slots[0].nativeSurf != fake {
		t.Fatalf("cross-origin Stalker slot did not open natively: err=%q surf=%v", s.slots[0].errMsg, s.slots[0].nativeSurf)
	}
	opts, err := a.splitSlotStreamOptionsForResolvedStalker(cfg, crossCh, cdnSrv.URL+"/live/cross.m3u8", cfg.RemoteURL, &s.slots[0])
	if err != nil {
		t.Fatalf("splitSlotStreamOptionsForResolvedStalker: %v", err)
	}
	for _, forbidden := range []string{"Authorization", "Cookie", "X-Portal-Secret", "Connection"} {
		for k := range opts.Headers {
			if strings.EqualFold(k, forbidden) {
				t.Fatalf("cross-origin Stalker options leaked header %q: %+v", k, opts.Headers)
			}
		}
	}
	if opts.Referer != "" {
		t.Fatalf("cross-origin Stalker options leaked Referer %q", opts.Referer)
	}

	// 2. Same-origin resolved Stalker target keeps same-origin headers.
	sameCh := model.Channel{
		model.KeyName:       "Same Origin Stalker",
		model.KeyStalkerCmd: "ffrt /ch/same",
		model.KeyMediaMode:  "live",
	}
	sameCh.EnsureKey()
	sameOpts, err := a.splitSlotStreamOptionsForResolvedStalker(cfg, sameCh, portalSrv.URL+"/live/same.m3u8", cfg.RemoteURL, &s.slots[0])
	if err != nil {
		t.Fatalf("same-origin splitSlotStreamOptionsForResolvedStalker: %v", err)
	}
	if sameOpts.Headers["Authorization"] != "Bearer secret-portal-token" {
		t.Fatalf("same-origin Stalker options lost portal Authorization: %+v", sameOpts.Headers)
	}

	// 3. Malicious Stalker portal returning local file URL is refused cleanly
	// (both at StalkerClient response validation and in finishSplitStalkerResolvedOnUI).
	evilCh := model.Channel{
		model.KeyName:       "Evil Local Stalker",
		model.KeyStalkerCmd: "ffrt /ch/local",
	}
	evilCh.EnsureKey()
	a.assignSplitSlotChannel(1, cfg.ID, evilCh)
	disp.waitAndDrain(t, 2*time.Second)
	if s.slots[1].nativeSurf != nil || s.slots[1].errMsg == "" {
		t.Fatalf("malicious local Stalker URL was not refused: err=%q surf=%v", s.slots[1].errMsg, s.slots[1].nativeSurf)
	}
	s.slots[1].errMsg = ""
	_ = a.finishSplitStalkerResolvedOnUI(s, 1, cfg, evilCh, cfg.RemoteURL, "file:///etc/passwd", nil, true)
	if s.slots[1].nativeSurf != nil || !strings.Contains(s.slots[1].errMsg, i18n.T(a.settings.language, remoteLocalPlaybackError)) {
		t.Fatalf("finishSplitStalkerResolvedOnUI accepted local file URL: err=%q surf=%v", s.slots[1].errMsg, s.slots[1].nativeSurf)
	}
}

func TestSplitLoopbackRelayNoProxyClientAndProbe(t *testing.T) {
	// Point environment HTTP_PROXY at a closed loopback port so any probe or
	// client that accidentally honors ProxyFromEnvironment fails immediately.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	localRelay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n"))
	}))
	t.Cleanup(localRelay.Close)

	client := splitLoopbackNoProxyHTTPClient()
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr == nil || tr.Proxy != nil {
		t.Fatalf("splitLoopbackNoProxyHTTPClient transport = %#v, want non-nil *http.Transport with Proxy == nil", client.Transport)
	}

	probe := nativeHLSProbe{
		client:     client,
		url:        localRelay.URL + "/proxy/index.m3u8",
		mediaURL:   "http://upstream.example/live/index.m3u8",
		ownedRelay: true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if got := probe.classify(ctx); got != nativeHLSProbeFinite {
		t.Fatalf("loopback probe classify with dead HTTP_PROXY = %v, want %v", got, nativeHLSProbeFinite)
	}

	a := splitNativeTestApp(t)
	s := a.splitState()
	localURL := localRelay.URL + "/proxy/index.m3u8"
	s.slots[0].relaySess = &player.Session{LocalURL: localURL}
	if !a.splitOwnsLocalRelayURL(localURL) {
		t.Fatalf("splitOwnsLocalRelayURL(%q) = false, want true", localURL)
	}

	// Even when the channel carries a custom SOCKS5 proxy, options for an owned
	// local loopback relay URL must force direct no-proxy access.
	ch := model.Channel{
		model.KeyName:        "Guarded Loopback",
		model.KeyURL:         localURL,
		model.KeySOCKS5Proxy: "socks5://127.0.0.1:1",
	}
	opts, err := a.splitSlotStreamOptions(nil, ch, localURL)
	if err != nil {
		t.Fatalf("splitSlotStreamOptions(owned loopback): %v", err)
	}
	if opts.ProxyURL != "" || !opts.DisableSystemProxy || opts.HTTPClient != client {
		t.Fatalf("owned loopback StreamOptions routed via proxy: ProxyURL=%q DisableSystemProxy=%t client=%p wantClient=%p",
			opts.ProxyURL, opts.DisableSystemProxy, opts.HTTPClient, client)
	}
}

func TestSplitToolbarRTLShortcutIsolates(t *testing.T) {
	a := splitNativeTestApp(t)
	a.settings.language = "العربية"
	s := a.splitState()
	ch := splitNativeTestChannel("Arabic Tile", 1)
	s.slots[0] = splitPresetTestSlot(ch, "", ch.Name(), false)

	view := newUITester(t, a.splitWindowView, 1120, 640)
	view.Frame()

	for _, badge := range []string{"(L)", "(P)", "(1–9)", "(M)", "(1)"} {
		want := i18n.IsolateDisplayLTR(i18n.LangAr, badge)
		if !strings.HasPrefix(want, "\u2066") || !strings.HasSuffix(want, "\u2069") {
			t.Fatalf("IsolateDisplayLTR(LangAr, %q) = %q, expected LRI..PDI", badge, want)
		}
	}
	// Switching to English emits zero bidi isolates.
	if got := i18n.IsolateDisplayLTR(i18n.LangEn, "(M)"); got != "(M)" {
		t.Fatalf("IsolateDisplayLTR(LangEn, \"(M)\") = %q, want \"(M)\"", got)
	}
}

func TestShareLinkLocalePathIsolation(t *testing.T) {
	containsBidiIsolates := func(text string) bool {
		return strings.ContainsAny(text, "\u2066\u2067\u2068\u2069")
	}

	a := newApp()
	t.Cleanup(a.shutdown)
	ch := model.Channel{
		model.KeyName: "Locale Share",
		model.KeyURL:  "https://stream.example.test/live/2026.m3u8",
	}

	// 1. LTR (English): share link & deep-link confirmation paths carry zero UAX #9 isolate runes.
	a.settings.language = "English"
	a.openShareChannelDeepLink(ch)
	a.deepLinkPlayConfirmOpen = true
	a.deepLinkPlayPending = &pendingDeepLinkPlay{
		title: "Locale Share",
		url:   "https://stream.example.test/live/2026.m3u8",
		proxy: "socks5://127.0.0.1:1080",
	}
	a.publishUI(changeModal | changeAppearance)

	ltrView := newUITester(t, a.renderShareLinkModal, 720, 620)
	ltrView.Frame()
	ltrJoined := strings.Join(ltrView.Texts(), "\n")
	if containsBidiIsolates(ltrJoined) {
		t.Fatalf("LTR share/deep-link UI injected invisible bidi isolate runes:\n%q", ltrJoined)
	}

	// 2. RTL (Arabic): share link & deep-link confirmation paths are isolated with LRI/FSI/PDI.
	a.settings.language = "العربية"
	a.publishUI(changeAppearance | changeSettings | changeModal)
	rtlView := newUITester(t, a.renderShareLinkModal, 720, 620)
	rtlView.Frame()
	rtlJoined := strings.Join(rtlView.Texts(), "\n")
	wantIsolatedURL := i18n.IsolateDisplayPathForLocale("ar", a.shareLinkURL)
	if !containsBidiIsolates(wantIsolatedURL) || !strings.Contains(rtlJoined, wantIsolatedURL) {
		t.Fatalf("RTL share dialog missing locale-isolated URL %q in:\n%q", wantIsolatedURL, rtlJoined)
	}
	wantIsolatedProxy := i18n.IsolateDisplayPathForLocale("ar", "socks5://127.0.0.1:1080")
	if !strings.Contains(rtlJoined, wantIsolatedProxy) {
		t.Fatalf("RTL deep-link confirmation missing locale-isolated proxy %q in:\n%q", wantIsolatedProxy, rtlJoined)
	}
}

func TestSplit2DArrowKeyTileNavigationAndZoomMode(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	populate := func(mode string, indices ...int) {
		s.layoutMode = mode
		a.settings.splitLayoutMode = mode
		s.zoomedSlot = -1
		for i := 0; i < maxSplitSlots; i++ {
			s.slots[i] = splitSlot{}
		}
		for _, idx := range indices {
			ch := splitNativeTestChannel(fmt.Sprintf("Nav-%d", idx+1), idx+1)
			s.slots[idx] = splitSlot{
				channel:    &ch,
				title:      ch.Name(),
				startID:    nextSplitStartID(),
				nativeSurf: newFakeNativePlayerSurface("test-native"),
				nativeSnap: player.BackendSnapshot{State: "playing"},
			}
		}
		if len(indices) > 0 {
			s.activeSlot = indices[0]
		}
		a.publishUI(changeSplitLayout | changeSplitTiles)
	}

	view := newUITester(t, a.splitWindowView, 1100, 700)

	// 1. 2x1: Left/Right navigate; Up/Down clamp on single row.
	populate(splitLayout2x1, 0, 1)
	view.Frame()
	view.Key(0, ui.KeyDown)
	if s.activeSlot != 0 {
		t.Fatalf("2x1 Down moved activeSlot to %d, want 0", s.activeSlot)
	}
	view.Key(0, ui.KeyRight)
	if s.activeSlot != 1 {
		t.Fatalf("2x1 Right activeSlot = %d, want 1", s.activeSlot)
	}
	view.Key(0, ui.KeyRight)
	if s.activeSlot != 1 {
		t.Fatalf("2x1 Right at edge wrapped to %d, want 1", s.activeSlot)
	}
	view.Key(0, ui.KeyLeft)
	if s.activeSlot != 0 {
		t.Fatalf("2x1 Left activeSlot = %d, want 0", s.activeSlot)
	}

	// 2. 2x2: true 2D movement + zoom mode switches zoomed tile alongside audio focus.
	populate(splitLayoutGrid, 0, 1, 2, 3)
	view.Frame()
	view.Key(0, ui.KeyDown)
	if s.activeSlot != 2 {
		t.Fatalf("2x2 Down from 0 = %d, want 2", s.activeSlot)
	}
	view.Key(0, ui.KeyRight)
	if s.activeSlot != 3 {
		t.Fatalf("2x2 Right from 2 = %d, want 3", s.activeSlot)
	}
	view.Key(0, ui.KeyUp)
	if s.activeSlot != 1 {
		t.Fatalf("2x2 Up from 3 = %d, want 1", s.activeSlot)
	}
	if !a.enterSplitZoom(s, 0) {
		t.Fatal("enterSplitZoom(0) failed")
	}
	view.Frame()
	view.Key(0, ui.KeyRight)
	if s.zoomedSlot != 1 || s.activeSlot != 1 {
		t.Fatalf("zoom Right -> zoomed=%d active=%d, want 1/1", s.zoomedSlot, s.activeSlot)
	}
	view.Key(0, ui.KeyDown)
	if s.zoomedSlot != 3 || s.activeSlot != 3 {
		t.Fatalf("zoom Down -> zoomed=%d active=%d, want 3/3", s.zoomedSlot, s.activeSlot)
	}
	a.exitSplitZoom(s)

	// 3. 3x3: skips empty middle slots along ray (0 -> Right -> 2 when 1 is empty;
	// 2 -> Down -> 8 when 5 is empty; 8 -> Left -> 7 -> Up -> 4).
	populate(splitLayout3x3, 0, 2, 4, 6, 7, 8)
	view.Frame()
	view.Key(0, ui.KeyRight)
	if s.activeSlot != 2 {
		t.Fatalf("3x3 Right across empty slot 1 = %d, want 2", s.activeSlot)
	}
	view.Key(0, ui.KeyDown)
	if s.activeSlot != 8 {
		t.Fatalf("3x3 Down from 2 across empty slot 5 = %d, want 8", s.activeSlot)
	}
	view.Key(0, ui.KeyLeft)
	if s.activeSlot != 7 {
		t.Fatalf("3x3 Left from 8 = %d, want 7", s.activeSlot)
	}
	view.Key(0, ui.KeyUp)
	if s.activeSlot != 4 {
		t.Fatalf("3x3 Up from 7 = %d, want 4", s.activeSlot)
	}

	// 4. 1+3 (mainSub): 0 <-> right sub-column [1, 2, 3], Up/Down inside right stack.
	populate(splitLayoutMainSub, 0, 1, 2, 3)
	view.Frame()
	view.Key(0, ui.KeyRight)
	if s.activeSlot != 1 {
		t.Fatalf("1+3 Right from main 0 = %d, want 1", s.activeSlot)
	}
	view.Key(0, ui.KeyDown)
	if s.activeSlot != 2 {
		t.Fatalf("1+3 Down in sub stack = %d, want 2", s.activeSlot)
	}
	view.Key(0, ui.KeyDown)
	if s.activeSlot != 3 {
		t.Fatalf("1+3 Down in sub stack = %d, want 3", s.activeSlot)
	}
	view.Key(0, ui.KeyLeft)
	if s.activeSlot != 0 {
		t.Fatalf("1+3 Left from sub 3 = %d, want main 0", s.activeSlot)
	}

	// 5. Open picker suppresses background tile arrow navigation.
	a.openSplitPicker(0)
	view.Frame()
	view.Key(0, ui.KeyRight)
	if s.activeSlot != 0 {
		t.Fatalf("arrow key moved background tile while picker was open: activeSlot=%d", s.activeSlot)
	}
	a.closeSplitPicker()
}

func TestSplitWindowsLinuxLocalF11Fallback(t *testing.T) {
	prevGOOS := splitWindowGOOS
	prevToggle := splitWindowFullScreenToggle
	t.Cleanup(func() {
		splitWindowGOOS = prevGOOS
		splitWindowFullScreenToggle = prevToggle
	})

	for _, goos := range []string{"windows", "linux"} {
		t.Run(goos, func(t *testing.T) {
			a := splitNativeTestApp(t)
			wm := &windowManager{app: a}
			registerWindowManager(a, wm)
			t.Cleanup(func() { unregisterWindowManager(a) })

			splitWindowGOOS = func() string { return goos }
			toggles := 0
			splitWindowFullScreenToggle = func(_ *app) bool {
				toggles++
				return true
			}

			view := newUITester(t, a.splitWindowView, 960, 600)
			view.Frame()

			// While the global View menu owns F11, local Split shortcut stands down so F11 never double-toggles.
			view.Key(0, ui.KeyF11)
			if toggles != 0 {
				t.Fatalf("%s local F11 fired while native menu owned F11 (toggles=%d)", goos, toggles)
			}

			// Rebinding F11 in Main drops F11 from the global menu; Split local F11 immediately takes over!
			if !a.applyCapturedShortcut("main.toggle_sidebar", ShortcutBinding{Key: ui.KeyF11}) {
				t.Fatal("rebinding main.toggle_sidebar to F11 failed")
			}
			view.Frame()
			view.Key(0, ui.KeyF11)
			if toggles != 1 {
				t.Fatalf("%s local F11 did not toggle Split fullscreen after menu yielded F11 (toggles=%d)", goos, toggles)
			}

			// Open picker suppresses F11 toggle.
			a.openSplitPicker(0)
			view.Frame()
			view.Key(0, ui.KeyF11)
			if toggles != 1 {
				t.Fatalf("%s local F11 fired while picker modal was open (toggles=%d)", goos, toggles)
			}
			a.closeSplitPicker()
		})
	}

	// macOS never uses F11 for fullscreen.
	t.Run("darwin", func(t *testing.T) {
		a := splitNativeTestApp(t)
		splitWindowGOOS = func() string { return "darwin" }
		toggles := 0
		splitWindowFullScreenToggle = func(_ *app) bool {
			toggles++
			return true
		}
		view := newUITester(t, a.splitWindowView, 960, 600)
		view.Frame()
		view.Key(0, ui.KeyF11)
		if toggles != 0 {
			t.Fatalf("darwin unexpectedly handled F11 (toggles=%d)", toggles)
		}
	})
}

func TestWindowPlayerMenuIsolationNonDarwin(t *testing.T) {
	prevWinMenu := windowMenuApplier
	prevAppMenu := appMenuApplier
	t.Cleanup(func() {
		windowMenuApplier = prevWinMenu
		appMenuApplier = prevAppMenu
	})

	for _, goos := range []string{"windows", "linux"} {
		t.Run(goos, func(t *testing.T) {
			a := newApp()
			t.Cleanup(a.shutdown)
			mainWin := new(mygo.Window)
			playerWin := new(mygo.Window)
			wm := &windowManager{
				app:       a,
				mainWin:   mainWin,
				playerWin: playerWin,
			}

			var appMenuCalls int
			var winMenus []*mygo.Window
			appMenuApplier = func(_ *mygo.Menu) { appMenuCalls++ }
			windowMenuApplier = func(w *mygo.Window, _ *mygo.Menu) { winMenus = append(winMenus, w) }

			// Build main application menu first (as setupMenu does on startup).
			mainMenu := wm.buildApplicationMenu("English", goos)
			applyApplicationMenu(mainMenu)
			mainSidebar := wm.sidebarItem
			if mainSidebar == nil || appMenuCalls != 1 {
				t.Fatalf("main menu did not initialize sidebarItem (%v) or appMenuCalls (%d)", mainSidebar, appMenuCalls)
			}

			// Applying the player window menu sets ONLY playerWin's per-window menu,
			// never calls App.SetMenu, and keeps mainWin's sidebarItem pointer isolated!
			wm.applyPlayerWindowMenu(playerWin, "English", goos)
			if appMenuCalls != 1 {
				t.Fatalf("applyPlayerWindowMenu clobbered App.SetMenu (appMenuCalls=%d, want 1)", appMenuCalls)
			}
			if len(winMenus) != 1 || winMenus[0] != playerWin {
				t.Fatalf("applyPlayerWindowMenu targeted %v, want [playerWin]", winMenus)
			}
			if wm.sidebarItem != mainSidebar {
				t.Fatal("applyPlayerWindowMenu overwrote main window's wm.sidebarItem")
			}
			if wm.playerSidebarItem == nil || wm.playerSidebarItem == mainSidebar {
				t.Fatalf("playerSidebarItem = %v, want distinct non-nil MenuItem", wm.playerSidebarItem)
			}

			// Sidebar toggle syncs both menus while playerWin is open.
			wm.syncSidebarMenu(true)
			if mainSidebar.Checked || wm.playerSidebarItem.Checked {
				t.Fatal("syncSidebarMenu(true) did not uncheck both main and player sidebar items")
			}

			// Closing playerWin clears playerSidebarItem without clobbering mainWin's menu or App.SetMenu.
			wm.handlePlayerWindowClosed(playerWin)
			if appMenuCalls != 1 {
				t.Fatalf("closing playerWin clobbered App.SetMenu (appMenuCalls=%d, want 1)", appMenuCalls)
			}
			if wm.playerSidebarItem != nil {
				t.Fatal("closing playerWin did not clear playerSidebarItem")
			}
			if wm.sidebarItem != mainSidebar {
				t.Fatal("closing playerWin lost main window's sidebarItem")
			}
			wm.syncSidebarMenu(false)
			if !mainSidebar.Checked {
				t.Fatal("main window sidebarItem stopped receiving updates after playerWin closed")
			}
		})
	}
}

func TestWindowSplitMenuIsolationAndF11FallbackWhenPlayerFullscreenUnbound(t *testing.T) {
	prevWinMenu := windowMenuApplier
	prevAppMenu := appMenuApplier
	prevRebuild := rebuildOSMenuBar
	prevGOOS := splitWindowGOOS
	prevToggle := splitWindowFullScreenToggle
	t.Cleanup(func() {
		windowMenuApplier = prevWinMenu
		appMenuApplier = prevAppMenu
		rebuildOSMenuBar = prevRebuild
		splitWindowGOOS = prevGOOS
		splitWindowFullScreenToggle = prevToggle
	})

	findMenuItem := func(menu *mygo.Menu, id string) *mygo.MenuItem {
		if menu == nil {
			return nil
		}
		var found *mygo.MenuItem
		walkMenuItems(menu.Items(), false, func(item *mygo.MenuItem) {
			if found == nil && item.ID == id {
				found = item
			}
		})
		return found
	}

	for _, goos := range []string{"windows", "linux"} {
		t.Run(goos, func(t *testing.T) {
			a := splitNativeTestApp(t)
			mainWin := new(mygo.Window)
			splitWin := new(mygo.Window)
			wm := &windowManager{
				app:      a,
				mainWin:  mainWin,
				splitWin: splitWin,
			}
			registerWindowManager(a, wm)
			t.Cleanup(func() { unregisterWindowManager(a) })

			var lastAppMenu *mygo.Menu
			winMenus := make(map[*mygo.Window]*mygo.Menu)
			appMenuApplier = func(menu *mygo.Menu) { lastAppMenu = menu }
			windowMenuApplier = func(w *mygo.Window, menu *mygo.Menu) { winMenus[w] = menu }
			rebuildOSMenuBar = func(m *windowManager) { m.setupMenuForOS(goos) }

			splitWindowGOOS = func() string { return goos }
			toggles := 0
			splitWindowFullScreenToggle = func(_ *app) bool {
				toggles++
				return true
			}

			// Initial menu build before rebinding.
			wm.setupMenuForOS(goos)
			if winMenus[splitWin] == nil {
				t.Fatalf("%s setupMenuForOS did not apply isolated per-window menu to splitWin", goos)
			}

			// Unbind Player fullscreen and bind Show Sidebar to F11.
			if !a.applyCapturedShortcut("player.toggle_fullscreen", ShortcutBinding{}) {
				t.Fatal("unbinding player.toggle_fullscreen failed")
			}
			if !a.applyCapturedShortcut("main.toggle_sidebar", ShortcutBinding{Key: ui.KeyF11}) {
				t.Fatal("binding main.toggle_sidebar to F11 failed")
			}

			// Main application menu keeps F11 on Show Sidebar, while Split's isolated
			// per-window menu omits Show Sidebar's F11 accelerator and carries zero F11 items!
			mainSidebar := findMenuItem(lastAppMenu, "toggle-sidebar")
			if mainSidebar == nil || mainSidebar.Accelerator != "F11" {
				t.Fatalf("%s main menu toggle-sidebar = %+v, want Accelerator=\"F11\"", goos, mainSidebar)
			}
			splitMenu := winMenus[splitWin]
			if splitMenu == nil {
				t.Fatalf("%s splitWin menu missing after shortcut update", goos)
			}
			splitSidebar := findMenuItem(splitMenu, "toggle-sidebar")
			if splitSidebar == nil || splitSidebar == mainSidebar {
				t.Fatalf("%s splitWin toggle-sidebar = %v, want distinct MenuItem from mainSidebar", goos, splitSidebar)
			}
			if splitSidebar.Accelerator != "" {
				t.Fatalf("%s splitWin toggle-sidebar leaked accelerator %q, want empty", goos, splitSidebar.Accelerator)
			}
			walkMenuItems(splitMenu.Items(), false, func(item *mygo.MenuItem) {
				if canonicalMenuAccelerator(item.Accelerator, goos) == "f11" {
					t.Fatalf("%s splitWin menu item %q (%q) unexpectedly carries F11 accelerator %q",
						goos, item.ID, item.Label, item.Accelerator)
				}
			})

			// Language change refreshes splitWin's isolated menu too without re-introducing F11.
			a.settings.language = "English"
			wm.setupMenuForOS(goos)
			splitSidebarEn := findMenuItem(winMenus[splitWin], "toggle-sidebar")
			if splitSidebarEn == nil || splitSidebarEn.Label != "Show Sidebar" || splitSidebarEn.Accelerator != "" {
				t.Fatalf("%s splitWin English toggle-sidebar = %+v, want Label=\"Show Sidebar\" Accel=\"\"", goos, splitSidebarEn)
			}
			wm.syncSidebarMenu(true)
			if splitSidebarEn.Checked {
				t.Fatalf("%s syncSidebarMenu(true) did not update splitSidebarItem", goos)
			}

			// Split's local F11 handler runs cleanly without native menu interception!
			view := newUITester(t, a.splitWindowView, 960, 600)
			view.Frame()
			view.Key(0, ui.KeyF11)
			if toggles != 1 {
				t.Fatalf("%s Split local F11 handler did not run (toggles=%d, want 1)", goos, toggles)
			}
		})
	}
}

func TestSplitArabicZoomedTileMenuIsolatesEscHint(t *testing.T) {
	a := splitNativeTestApp(t)
	a.settings.language = "العربية"
	s := a.splitState()
	ch := splitNativeTestChannel("Arabic Zoom Tile", 1)
	s.slots[0] = splitSlot{
		channel:    &ch,
		title:      ch.Name(),
		startID:    nextSplitStartID(),
		nativeSurf: newFakeNativePlayerSurface("test-native"),
		nativeSnap: player.BackendSnapshot{State: "playing"},
	}
	if !a.enterSplitZoom(s, 0) {
		t.Fatal("enterSplitZoom(0) failed")
	}
	a.publishUI(changeAppearance | changeSplitLayout | changeSplitTiles)

	view := newUITester(t, a.splitWindowView, 960, 600)
	view.Frame()

	if err := view.RightClick("Arabic Zoom Tile"); err != nil {
		// Fallback to center of zoomed tile if title text isn't the right-click target.
		view.RightClickAt(ui.Point{X: 480, Y: 300})
	}
	items := view.Menu()
	wantEsc := "\u2066(Esc)\u2069"
	wantLabel := "استعادة شبكة العرض المقسّم " + wantEsc
	found := false
	for _, item := range items {
		if strings.Contains(item, "(Esc)") {
			if item != wantLabel {
				t.Fatalf("Arabic zoomed-tile context menu item = %q, want %q", item, wantLabel)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("Arabic zoomed-tile context menu %q missing %q", items, wantLabel)
	}

	// LTR English emits zero invisible bidi isolate runes on the same menu item.
	a.settings.language = "English"
	a.publishUI(changeAppearance | changeSplitLayout)
	view.Frame()
	view.RightClickAt(ui.Point{X: 480, Y: 300})
	enItems := view.Menu()
	foundEn := false
	for _, item := range enItems {
		if item == "Restore split grid (Esc)" {
			foundEn = true
		}
		if strings.ContainsAny(item, "\u2066\u2067\u2068\u2069") {
			t.Fatalf("English zoomed-tile context menu injected bidi isolate in %q", item)
		}
	}
	if !foundEn {
		t.Fatalf("English zoomed-tile context menu %q missing \"Restore split grid (Esc)\"", enItems)
	}
}

func TestSplitPickerRowRendersHorizontallyWithTrailingUsedTag(t *testing.T) {
	a := splitNativeTestApp(t)
	a.settings.language = "简体中文"
	ch1 := model.Channel{
		model.KeyName:       "测试直播 1",
		model.KeyURL:        "http://127.0.0.1/live/1.ts",
		model.KeyGroupTitle: "新闻频道",
	}
	ch1.EnsureKey()
	ch2 := model.Channel{
		model.KeyName:       "测试直播 2",
		model.KeyURL:        "http://127.0.0.1/live/2.ts",
		model.KeyGroupTitle: "体育频道",
	}
	ch2.EnsureKey()
	cfg := &model.Config{
		ID:       "split-picker-layout-cfg",
		Title:    "TestCfg",
		Type:     model.ConfigTypeBlank,
		Channels: []model.Channel{ch1, ch2},
	}
	a.configs = []*model.Config{cfg}
	a.activeConfigID = cfg.ID

	s := a.splitState()
	s.slots[0] = splitSlot{
		configID:   cfg.ID,
		channel:    &ch1,
		title:      ch1.Name(),
		startID:    nextSplitStartID(),
		nativeSurf: newFakeNativePlayerSurface("test-native"),
		nativeSnap: player.BackendSnapshot{State: "playing"},
	}
	s.pickerSlot = 1
	a.publishUI(changeAppearance | changeSplitLayout | changeSplitTiles)

	view := newUITester(t, a.splitWindowView, 960, 620)
	view.Frame()

	row1, ok := view.AccessByRole(ui.RoleListItem, "测试直播 1")
	if !ok {
		t.Fatal("missing split picker row 测试直播 1")
	}
	row2, ok := view.AccessByRole(ui.RoleListItem, "测试直播 2")
	if !ok {
		t.Fatal("missing split picker row 测试直播 2")
	}
	// Compact horizontal rows stay ~42-56px tall instead of stacking vertically (~76-107px).
	if row1.Bounds.H > 62 || row2.Bounds.H > 62 {
		t.Fatalf("split picker rows stacked vertically: row1H=%.1f row2H=%.1f, want <= 62", row1.Bounds.H, row2.Bounds.H)
	}
	usedTag, ok := view.AccessByRole(ui.RoleText, "使用中")
	if !ok {
		t.Fatal("missing 使用中 tag on active channel row")
	}
	groupText, ok := view.AccessByRole(ui.RoleText, "新闻频道")
	if !ok {
		t.Fatal("missing 新闻频道 subtitle in active channel row")
	}
	// The trailing 使用中 tag must sit to the right of the text column inside row 1, not below it.
	if usedTag.Bounds.X <= groupText.Bounds.X+groupText.Bounds.W {
		t.Fatalf("使用中 tag (X=%.1f) is not to the right of text column (right=%.1f)", usedTag.Bounds.X, groupText.Bounds.X+groupText.Bounds.W)
	}
	tagCenterY := usedTag.Bounds.Y + usedTag.Bounds.H/2
	rowCenterY := row1.Bounds.Y + row1.Bounds.H/2
	dy := tagCenterY - rowCenterY
	if dy < -10 || dy > 10 {
		t.Fatalf("使用中 tag centerY=%.1f not vertically centered in row (centerY=%.1f)", tagCenterY, rowCenterY)
	}
}
