package main

import (
	"context"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/store"
)

func wave24LaneAFusionApp(t *testing.T, st *store.Store) *app {
	t.Helper()
	a := &app{store: st}
	a.player.configID = "playlist"
	a.player.channel = model.Channel{
		model.KeyName:       "Fusion",
		model.KeyURL:        "https://example.test/live.m3u8",
		model.KeyEntryID:    "stable-entry",
		model.KeyAudioDelay: "24000",
		model.KeyVideoDelay: "4000",
	}
	t.Cleanup(a.clearPlayerExtra)
	return a
}

func TestWave24LaneAFusionCalibrationReads(t *testing.T) {
	st := openMemoryStore(t)
	a := wave24LaneAFusionApp(t, st)
	key := a.activeRouteFusionCalibrationKey(a.player.channel)
	legacy := a.activeRouteFusionCalibrationLegacyKey(a.player.channel)
	if key == "" || legacy == "" || key == legacy {
		t.Fatalf("expected distinct stable and legacy keys, got %q and %q", key, legacy)
	}
	readOffsets := func() [2]int {
		direct := a.savedFusionAudioOffsetMs(key, legacy, 20000)
		a.syncActiveRouteFusionOffset()
		return [2]int{direct, a.player.audioOffsetM}
	}
	check := func(got [2]int, want int) {
		t.Helper()
		if got != [2]int{want, want} {
			t.Errorf("direct and active route offsets = %v, want %d for both", got, want)
		}
	}
	save := func(key string, delay int) {
		t.Helper()
		if err := st.SaveFusionCalibration(model.FusionCalibration{ChannelKey: key, AudioDelayMs: delay}); err != nil {
			t.Fatal(err)
		}
	}

	check(readOffsets(), 15000)
	save(legacy, -72)
	check(readOffsets(), -72)
	save(key, 125)
	check(readOffsets(), 125)

	t.Run("during restore", func(t *testing.T) {
		a.storeRestoreMu.Lock()
		result := make(chan [2]int, 1)
		go func() { result <- readOffsets() }()
		select {
		case got := <-result:
			a.storeRestoreMu.Unlock()
			check(got, 15000)
		case <-time.After(5 * time.Second):
			a.storeRestoreMu.Unlock()
			<-result
			t.Fatal("calibration lookup waited on the restore lock")
		}
	})
	check(readOffsets(), 125)

	a.player.channel = nil
	a.syncActiveRouteFusionOffset()
	if got := a.player.audioOffsetM; got != 0 {
		t.Errorf("active route offset with no channel = %d, want 0", got)
	}
	if !a.waitStoreWrites(time.Second) {
		t.Error("calibration lookup left tracked store work behind")
	}
}

func TestWave24LaneAFusionCalibrationShutdownFallback(t *testing.T) {
	for _, tc := range []struct {
		name  string
		block func(*app) bool
	}{
		{"shutting down", (*app).markShuttingDown},
		{"store gate closed", func(a *app) bool { return a.waitStoreWrites(time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// This store has no SQLite handle. A query through it fails the test.
			a := wave24LaneAFusionApp(t, new(store.Store))
			if !tc.block(a) {
				t.Fatal("could not block store access")
			}
			key := a.activeRouteFusionCalibrationKey(a.player.channel)
			legacy := a.activeRouteFusionCalibrationLegacyKey(a.player.channel)
			if got := a.savedFusionAudioOffsetMs(key, legacy, -20000); got != -15000 {
				t.Errorf("direct offset = %d, want -15000", got)
			}
			a.syncActiveRouteFusionOffset()
			if got := a.player.audioOffsetM; got != 15000 {
				t.Errorf("active route offset = %d, want 15000", got)
			}
			if !a.storeRestoreMu.TryLock() {
				t.Fatal("calibration lookup retained the restore lock")
			}
			a.storeRestoreMu.Unlock()
		})
	}
}

func TestWave24LaneANativePiPUpdatesDLNATransport(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	played := make(chan dlna.ReceivedMedia, 1)
	receiver := &dlna.Receiver{
		ListenAddr:  "127.0.0.1:0",
		DisableSSDP: true,
		OnReceive: func(media dlna.ReceivedMedia) {
			if media.Action == "Play" {
				played <- media
			}
		},
	}
	addr, err := receiver.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := receiver.Stop(); err != nil {
			t.Error(err)
		}
	})
	client := dlna.NewClient(nil)
	control := "http://" + addr + "/AVTransport/control"
	const stream = "https://example.test/live.m3u8"
	if err := client.SetAVTransportURI(ctx, control, stream, "Live"); err != nil {
		t.Fatal(err)
	}
	if err := client.Play(ctx, control); err != nil {
		t.Fatal(err)
	}
	var media dlna.ReceivedMedia
	select {
	case media = <-played:
	case <-ctx.Done():
		t.Fatal("receiver did not report Play", ctx.Err())
	}
	if media.MediaGen == 0 || media.URL != stream {
		t.Fatalf("unexpected received media: %+v", media)
	}
	assertTransport := func(want string) {
		t.Helper()
		info, err := client.GetTransportInfo(ctx, control)
		if err != nil {
			t.Fatal(err)
		}
		if info.CurrentTransportState != want {
			t.Errorf("GetTransportInfo state = %q, want %q", info.CurrentTransportState, want)
		}
	}

	playing := player.BackendSnapshot{State: "playing", PiPActive: true}
	paused := player.BackendSnapshot{State: "paused", PiPActive: true}
	a, surf, reqID := round70TestApp(t, playing)
	a.player.channel = model.Channel{model.KeyName: "Live", model.KeyURL: media.URL}
	a.player.playing = true
	a.player.isDLNAReceived = true
	a.player.dlnaMediaGen = media.MediaGen
	a.dlnaLastReceivedURL = media.URL
	a.dlnaRecv = receiver

	assertTransport("PLAYING")
	a.applyNativeSnapshot(surf, reqID, paused)
	assertTransport("PAUSED_PLAYBACK")
	a.applyNativeSnapshot(surf, reqID, playing)
	assertTransport("PLAYING")

	a.player.isDLNAReceived = false
	a.applyNativeSnapshot(surf, reqID, paused)
	assertTransport("PLAYING")
}

func TestWave24LaneACompanionWindowDirection(t *testing.T) {
	a := &app{}
	t.Cleanup(a.clearPlayerExtra)
	for _, tc := range []struct {
		name, title string
		view        func(*ui.Context)
	}{
		{"Info", "频道信息", a.playerInfoWindowView},
		{"EPG", "节目单", a.playerEPGWindowView},
		{"Cast", "投电视", a.playerCastWindowView},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a.settings.language = "العربية"
			var direction ui.Direction
			view := ui.NewTester(func(c *ui.Context) {
				tc.view(c)
				direction = c.Direction()
			}, 460, 540)
			if direction != ui.RightToLeft {
				t.Errorf("Arabic window direction = %v, want right to left", direction)
			}
			if _, ok := view.Find(i18n.T(a.settings.language, tc.title)); !ok {
				t.Error("Arabic companion title was not rendered")
			}

			a.settings.language = "English"
			// The companion must use the app setting even with an RTL host window.
			view.SetDirection(ui.RightToLeft)
			if direction != ui.LeftToRight {
				t.Errorf("English window direction = %v, want left to right", direction)
			}
			if _, ok := view.Find(i18n.T(a.settings.language, tc.title)); !ok {
				t.Error("English companion title was not rendered")
			}
		})
	}
}
