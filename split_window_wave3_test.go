package main

import (
	"reflect"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
)

func TestSplitStartsOnActiveBackupAndWrapsRoutesOnce(t *testing.T) {
	a := newTestAppWithStore(t)
	t.Cleanup(a.closeSplitRuntime)
	ch := model.Channel{model.KeyName: "Multi-route", model.KeyURL: "https://example.test/primary"}
	ch.SetSubChannels([]model.Channel{
		{model.KeyURL: "https://example.test/first-backup"},
		{model.KeyURL: "https://example.test/second-backup"},
	})
	a.player.channel, a.player.activeRoute = ch, 2
	a.seedSplitSlotFromCurrentPlayer()
	s := a.splitState()
	if s.slots[0].activeRoute != 2 {
		t.Fatal("seeded split tile lost the working backup route")
	}
	a.settings.defaultPlayer = "系统播放器"
	var urls []string
	original := splitSlotPlaybackFn
	t.Cleanup(func() { splitSlotPlaybackFn = original })
	splitSlotPlaybackFn = func(a *app, idx int, route model.Channel) {
		urls = append(urls, route.URL())
		a.handleSplitSlotFailure(idx, "native", "HTTP error 404")
	}
	a.playSplitSlotFromTile(0)
	want := []string{"https://example.test/second-backup", "https://example.test/primary", "https://example.test/first-backup"}
	if !reflect.DeepEqual(urls, want) || s.slots[0].errMsg == "" {
		t.Fatalf("split attempts = %v, error=%q, want %v and a terminal error", urls, s.slots[0].errMsg, want)
	}
}

func TestSplitEnhancedSystemRetriesDecodeBeforeAlternateRoute(t *testing.T) {
	a := newTestAppWithStore(t)
	t.Cleanup(a.closeSplitRuntime)
	a.settings.defaultPlayer = "系统播放器"
	a.settings.enhancedSystemPlayer = true
	ch := splitNativeTestChannel("Two routes", 41)
	backup := splitNativeTestChannel("Backup", 42)
	ch.SetSubChannels([]model.Channel{backup})
	type attempt struct {
		url      string
		enhanced bool
	}
	var got []attempt
	hook := splitSlotPlaybackFn
	t.Cleanup(func() { splitSlotPlaybackFn = hook })
	splitSlotPlaybackFn = func(a *app, idx int, route model.Channel) {
		slot := &a.splitState().slots[idx]
		got = append(got, attempt{route.URL(), a.splitEngineDecision(slot.triedAltEngine).ForceTransmux})
		switch len(got) {
		case 1:
			a.handleSplitSlotFailure(idx, "hls-proxy", "decoder failure")
		case 2:
			a.handleSplitSlotFailure(idx, "ffmpeg-hls", "decoder failure")
		}
	}
	a.assignSplitSlotChannel(0, "", ch)
	want := []attempt{{ch.URL(), false}, {ch.URL(), true}, {backup.URL(), false}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("split attempt order = %+v, want %+v", got, want)
	}
}

func TestSplitNativeDecodeFailureUsesEnabledEnhancedSystemFallback(t *testing.T) {
	a := splitNativeTestApp(t)
	a.settings.defaultPlayer = "系统播放器"
	a.settings.enhancedSystemPlayer = true
	surface := newFakeNativePlayerSurface("test-native")
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return surface, nil })
	ch := splitNativeTestChannel("Native decode failure", 89)
	a.assignSplitSlotChannel(0, "", ch)
	s := a.splitState()
	slot := &s.slots[0]
	if slot.nativeSurf != surface {
		t.Fatal("test channel did not open natively")
	}
	hook := splitSlotPlaybackFn
	t.Cleanup(func() { splitSlotPlaybackFn = hook })
	retried := false
	splitSlotPlaybackFn = func(a *app, idx int, route model.Channel) {
		tile := &s.slots[idx]
		retried = route.URL() == ch.URL() && a.splitEngineDecision(tile.triedAltEngine).ForceTransmux
	}
	a.applySplitNativeSnapshot(slot.startID, s.windowGen, surface, player.BackendSnapshot{State: "failed", Error: "decoder failure"})
	if !retried || slot.nativeSurf != nil {
		t.Fatal("native decode failure did not reload the same route on the enhanced relay")
	}
}

func TestSplitIneligibleChannelLeavesMainAudible(t *testing.T) {
	a := newTestAppWithStore(t)
	t.Cleanup(a.closeSplitRuntime)
	a.player.playing, a.player.loading = true, true
	s := a.splitState()
	s.activeSlot = 1
	a.assignSplitSlotChannel(3, "", model.Channel{
		model.KeyURL: "https://example.test/placeholder", model.KeyStalkerCmd: "ffmpeg stream",
	})
	if a.player.muted || s.mutedMainPlayerBySplit || s.activeSlot != 1 || s.slots[3].errMsg == "" {
		t.Fatalf("ineligible tile changed audio focus: main muted=%t slot=%d err=%q", a.player.muted, s.activeSlot, s.slots[3].errMsg)
	}
}

func TestSplitPickerHonorsEmptyConfigTabAndBannedGroups(t *testing.T) {
	cfg := &model.Config{ID: "test", BanCategoryList: []string{"Hidden"}}
	a := &app{
		configs:        []*model.Config{cfg},
		activeConfigID: cfg.ID,
		favorites:      []model.Favorite{{Channel: splitNativeTestChannel("Favorite", 3)}},
	}
	t.Cleanup(a.closeSplitRuntime)
	a.openSplitPicker(0)
	s := a.splitState()
	if entries := a.filteredSplitPickerEntries(s); s.pickerSource != 1 || len(entries) != 1 {
		t.Fatalf("initial empty config should suggest Favorites: %+v", entries)
	}
	s.pickerSource = 0
	if entries := a.filteredSplitPickerEntries(s); len(entries) != 0 {
		t.Fatalf("explicit empty config tab got entries: %+v", entries)
	}

	cfg.Channels = []model.Channel{
		{model.KeyName: "Hide", model.KeyGroupTitle: "Hidden"},
		{model.KeyName: "Show", model.KeyGroupTitle: "Visible"},
	}
	if entries := a.filteredSplitPickerEntries(s); len(entries) != 1 || entries[0].channel.Name() != "Show" {
		t.Fatalf("config picker did not filter its banned group: %+v", entries)
	}
}

func TestSplitRelayFixedAspectFitsPortraitAndLandscapeTiles(t *testing.T) {
	for _, tc := range []struct {
		mode         string
		tileW, tileH float32
		wantW, wantH float32
	}{
		{"16:9", 320, 400, 320, 180},
		{"4:3", 440, 240, 320, 240},
	} {
		ratio := fixedPlayerAspectRatio(splitAspectIndex(tc.mode))
		w, h := fitPlayerAspect(tc.tileW, tc.tileH, ratio)
		if w != tc.wantW || h != tc.wantH {
			t.Fatalf("%s in %gx%g = %gx%g, want %gx%g", tc.mode, tc.tileW, tc.tileH, w, h, tc.wantW, tc.wantH)
		}
	}
}

func TestSplitVODHandoffKeepsBackupAndPlayhead(t *testing.T) {
	a := newTestAppWithStore(t)
	t.Cleanup(a.closeSplitRuntime)
	ch := splitNativeTestChannel("VOD", 4)
	ch[model.KeyMediaMode] = "vod"
	backup := ch.Clone()
	backup[model.KeyURL] = "https://example.test/vod-backup.mp4"
	ch.SetSubChannels([]model.Channel{backup})
	s := a.splitState()
	slot := &s.slots[0]
	a.setSplitSlotChannel(slot, "", ch, 1)
	slot.nativeSurf = newFakeNativePlayerSurface("test-native")
	slot.nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 36.25, DurationSec: 100}
	a.openSplitSlotInPlayer(0)
	seek := a.player.pendingSeek
	if a.player.activeRoute != 1 || seek == nil || seek.target != 36250*time.Millisecond ||
		a.effectivePlayerDuration() != 100*time.Second || !a.player.appliedResume {
		t.Fatalf("handoff route=%d seek=%+v duration=%v", a.player.activeRoute, seek, a.effectivePlayerDuration())
	}
}

func TestSplitEndedVODShowsReplayAndEmptyDigitKeepsFocus(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	t.Cleanup(a.closeSplitRuntime)
	s := a.splitState()
	s.activeSlot = 1
	ch := splitNativeTestChannel("Completed VOD", 5)
	ch[model.KeyMediaMode] = "vod"
	slot := &s.slots[1]
	a.setSplitSlotChannel(slot, "", ch, 0)
	slot.nativeSurf = newFakeNativePlayerSurface("test-native")
	slot.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 100}
	view := ui.NewTester(a.splitWindowView, 960, 600)
	view.Key(0, splitDigitKeys[2])
	if s.activeSlot != 1 || !splitSlotAudible(s, 1) {
		t.Fatal("empty slot shortcut silenced the playing tile")
	}
	slot.nativeSnap.State = "ended"
	view.Frame()
	if s.activeSlot != 1 || splitSlotAudible(s, 1) || !view.HasText("当前发声：无") || !view.HasText("立即播放") {
		t.Fatalf("unexpected replay state or focus: slot=%d texts=%v", s.activeSlot, view.Texts())
	}
}

func TestSplitAudioReceivesMainVolumeWithoutTakingFocus(t *testing.T) {
	a := newTestAppWithStore(t)
	t.Cleanup(a.closeSplitRuntime)
	s := a.splitState()
	s.activeSlot, s.mutedMainPlayerBySplit = 1, true
	ch := splitNativeTestChannel("Audible split tile", 6)
	s.slots[1].channel = &ch
	surf := newFakeNativePlayerSurface("test-native")
	s.slots[1].nativeSurf = surf
	a.player.volume, a.player.sessionActive, a.player.muted = 0.5, true, true
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	view.Key(0, ui.KeyEqual)
	if got := splitNativeFakeVolume(surf); got != 0.55 || !a.player.muted || s.globalMuted || splitNativeFakeMuted(surf) {
		t.Fatalf("volume=%v main muted=%t split muted=%t", got, a.player.muted, splitNativeFakeMuted(surf))
	}
}
