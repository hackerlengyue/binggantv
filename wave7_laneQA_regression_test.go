package main

import (
	"math"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/source"
)

func TestWave7LaneQADeepLinkSubscribe(t *testing.T) {
	const subscription = "https://lists.example.test/live.m3u"
	for _, scheme := range []string{"aptv", "kankan"} {
		t.Run(scheme, func(t *testing.T) {
			a := newApp()
			a.handleDeepLink(scheme + "://subscribe?url=" + subscription + "&title=Station")
			if !a.addModalOpen || a.addTabIndex != 0 || a.formURL != subscription || a.formTitle != "Station" {
				t.Fatalf("subscription form: open=%t tab=%d URL=%q title=%q", a.addModalOpen, a.addTabIndex, a.formURL, a.formTitle)
			}
		})
	}
	for _, action := range []string{"paly", "unknown"} {
		t.Run(action, func(t *testing.T) {
			a := newApp()
			a.handleDeepLink("aptv://" + action + "?url=" + subscription + "&type=play")
			if a.addModalOpen || a.player.channel != nil {
				t.Fatal("unknown action opened the subscription form or player")
			}
			want := strings.TrimRight(strings.TrimSpace(a.locText("深链解析失败：")), ":：")
			if len(a.pendingToasts) != 1 || a.pendingToasts[0].Title != want || a.pendingToasts[0].Type != "error" {
				t.Fatalf("rejection notices = %+v, want one error with title %q", a.pendingToasts, want)
			}
		})
	}
}

func wave7LaneQAFusionChannel() model.Channel {
	return model.Channel{
		model.KeyEntryID:     "fusion",
		model.KeyName:        "Fusion",
		model.KeyFusionVideo: "https://streams.example.test/video.m3u8",
		model.KeyFusionAudio: "https://streams.example.test/audio.m3u8",
		model.KeyAudioDelay:  "80",
	}
}

func wave7LaneQASaveCalibration(t *testing.T, a *app, key string, offset int) {
	t.Helper()
	if err := a.store.SaveFusionCalibration(model.FusionCalibration{ChannelKey: key, AudioDelayMs: offset}); err != nil {
		t.Fatal(err)
	}
}

func TestWave7LaneQASplitFusionCalibrationUsesSlotConfig(t *testing.T) {
	a := newTestAppWithStore(t)
	ch := wave7LaneQAFusionChannel()
	cfgB := &model.Config{ID: "cfgB", Type: model.ConfigTypeRemote}
	var slot splitSlot
	a.setSplitSlotChannel(&slot, cfgB.ID, ch, 0)
	wave7LaneQASaveCalibration(t, a, "entry:cfgA:fusion", 123)
	wave7LaneQASaveCalibration(t, a, "entry:cfgB:fusion", 456)
	wave7LaneQASaveCalibration(t, a, ch.Key(), 789)

	checkOffset := func(want int) {
		t.Helper()
		opts, err := a.splitSlotStreamOptionsForRoute(cfgB, slot.routeChannel(), splitSlotRawURL(&slot), &slot)
		if err != nil {
			t.Fatal(err)
		}
		if opts.FusionAudioURL != ch[model.KeyFusionAudio] || opts.FusionAudioOffsetMs != want {
			t.Fatalf("slot offset = %d, audio URL = %q, want %d and %q", opts.FusionAudioOffsetMs, opts.FusionAudioURL, want, ch[model.KeyFusionAudio])
		}
	}
	checkOffset(456)
	a.player.configID, a.player.channel, a.player.sessionActive = "cfgA", ch, true
	checkOffset(456)

	backup := ch.Clone()
	backup[model.KeyAudioDelay] = "250"
	ch.SetSubChannels([]model.Channel{backup})
	a.setSplitSlotChannel(&slot, cfgB.ID, ch, 1)
	a.player.configID = cfgB.ID // The same channel stays on the primary route in the main player.
	suffix := ":" + source.RouteFingerprint(backup)
	wave7LaneQASaveCalibration(t, a, backup.Key()+suffix, 555)
	checkOffset(555)
	wave7LaneQASaveCalibration(t, a, "entry:cfgB:fusion"+suffix, 654)
	checkOffset(654)
}

func TestWave7LaneQADLNANextFusionCalibrationUsesPlaylistConfig(t *testing.T) {
	a := newTestAppWithStore(t)
	primary := wave7LaneQAFusionChannel()
	backup := primary.Clone()
	backup[model.KeyAudioDelay] = "250"
	primary.SetSubChannels([]model.Channel{backup})
	a.setConfigs([]*model.Config{
		{ID: "cfgA", Type: model.ConfigTypeRemote},
		{ID: "cfgB", Type: model.ConfigTypeRemote},
	})
	a.player.channel, a.player.configID, a.player.activeRoute = primary, "cfgA", 1
	a.player.playlist = []model.Channel{primary, primary.Clone(), primary.Clone(), backup, primary.Clone()}
	a.player.playlistConfigIDs = []string{"cfgA", "cfgB", "cfgA", "cfgA", ""}
	a.player.dlnaEnhanced = true
	wave7LaneQASaveCalibration(t, a, "entry:cfgA:fusion", 123)
	wave7LaneQASaveCalibration(t, a, "entry:cfgB:fusion", 456)
	wave7LaneQASaveCalibration(t, a, primary.Key(), 789)
	wave7LaneQASaveCalibration(t, a, backup.Key()+":"+source.RouteFingerprint(backup), 654)

	for _, tc := range []struct {
		name string
		idx  int
		want int
	}{
		{"next-config", 1, 456},
		{"same-config-primary-route", 2, 123},
		{"current-backup-legacy-key", 3, 654},
		{"standalone-legacy-key", 4, 789},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := a.resolveDLNANextPreload(tc.idx)
			if err != nil {
				t.Fatal(err)
			}
			url, _, relay, opts, err := a.resolveDLNAPreloadLink(t.Context(), &target)
			if err != nil {
				t.Fatal(err)
			}
			if !relay || url != primary[model.KeyFusionVideo] || opts.FusionAudioURL != primary[model.KeyFusionAudio] ||
				opts.FusionAudioOffsetMs != tc.want {
				t.Fatalf("SetNext target: relay=%t URL=%q audio URL=%q offset=%d, want relay with offset %d",
					relay, url, opts.FusionAudioURL, opts.FusionAudioOffsetMs, tc.want)
			}
		})
	}
}

func TestWave7LaneQAStartupSelectsSplitFusionLastPlay(t *testing.T) {
	a := newApp()
	fusion := wave7LaneQAFusionChannel()
	last := fusion.Clone()
	last[model.KeyName] = "Old title"
	regular := model.Channel{model.KeyEntryID: "regular", model.KeyURL: "https://streams.example.test/live.m3u8"}
	empty := model.Channel{model.KeyEntryID: "empty", model.KeyFusionVideo: " "}
	cfg := &model.Config{
		ID: "startup", Type: model.ConfigTypeBlank,
		LastPlay: last, Channels: []model.Channel{regular, empty, fusion},
	}
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.settings.playOnLaunch, a.settings.launchPlaySource = true, "config"

	if !a.maybePlayOnLaunch() {
		t.Fatal("startup did not select a channel")
	}
	if a.player.channel.Name() != fusion.Name() || a.player.channel.URL() != "" || a.player.configID != cfg.ID ||
		a.player.playlistIdx != 1 || len(a.player.playlist) != 2 || a.player.playlist[1].EntryID() != fusion.EntryID() {
		t.Fatalf("startup channel = %v, playlist = %v, index = %d", a.player.channel, a.player.playlist, a.player.playlistIdx)
	}
}

func TestWave7LaneQANativeDurationIsFiniteAndSafe(t *testing.T) {
	a := newApp()
	ch := model.Channel{model.KeyURL: "https://streams.example.test/watch"}
	surface := newFakeNativePlayerSurface("test-native")
	a.player.nativeActive, a.player.nativeSurf = true, surface
	slot := splitSlot{channel: &ch, nativeSurf: surface}
	for _, tc := range []struct {
		name string
		sec  float64
		want time.Duration
	}{
		{"positive-infinity", math.Inf(1), 0},
		{"negative-infinity", math.Inf(-1), 0},
		{"nan", math.NaN(), 0},
		{"negative", -15, 0},
		{"zero", 0, 0},
		{"overflow-at-rounding-boundary", float64(math.MaxInt64) / float64(time.Second), math.MaxInt64},
		{"overflow-in-multiplication", math.MaxFloat64, math.MaxInt64},
		{"valid-fractional", 24.5, 24500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := player.BackendSnapshot{State: "playing", DurationSec: tc.sec}
			a.player.nativeSnap, slot.nativeSnap = snapshot, snapshot
			if got := a.activePlayerDuration(); got != tc.want {
				t.Errorf("main duration = %v, want %v", got, tc.want)
			}
			finite := tc.want > 0
			if got := splitSlotFinite(&slot); got != finite {
				t.Errorf("split finite = %t, want %t", got, finite)
			}
			if got := splitSlotPlayerStartPoint(&slot); got.finite != finite || got.duration != tc.want {
				t.Errorf("split handoff = %+v, want finite=%t duration=%v", got, finite, tc.want)
			}
		})
	}

	ch[model.KeyMediaMode], ch[model.KeyMediaDurationSec] = "vod", "120"
	slot.nativeSnap.DurationSec = math.Inf(1)
	if got := splitSlotPlayerStartPoint(&slot); !got.finite || got.duration != 120*time.Second {
		t.Fatalf("split handoff = %+v, want known VOD duration of 2m", got)
	}
}
