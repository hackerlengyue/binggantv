package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

func TestWave14LaneA1SplitUnmuteNeedsPlayback(t *testing.T) {
	actions := []struct {
		name string
		run  func(*app)
	}{
		{"focus", func(a *app) { a.focusSplitSlot(0) }},
		{"tile audio", func(a *app) { a.toggleSplitSlotAudio(0) }},
		{"audio readout", (*app).handleSplitAudioReadoutClick},
	}
	for _, action := range actions {
		t.Run(action.name, func(t *testing.T) {
			for _, state := range []string{"idle", "failed", "attached", "loading"} {
				t.Run(state, func(t *testing.T) {
					a := &app{}
					t.Cleanup(a.closeSplitRuntime)
					main := newFakeNativePlayerSurface("test-native")
					a.player.nativeSurf, a.player.nativeActive, a.player.playing = main, true, true
					s := a.splitState()
					s.globalMuted = true
					a.setSplitSlotChannel(&s.slots[0], "", splitNativeTestChannel("Tile", 1), 0)
					switch state {
					case "failed":
						s.slots[0].errMsg = "connection failed"
					case "attached":
						s.slots[0].nativeSurf = newFakeNativePlayerSurface("test-native")
					case "loading":
						s.slots[0].loading = true
					}

					action.run(a)

					if s.globalMuted || s.activeSlot != 0 {
						t.Fatalf("audio selection = slot %d, globally muted %t", s.activeSlot, s.globalMuted)
					}
					wantMuted := state == "attached" || state == "loading"
					if a.player.muted != wantMuted || s.mutedMainPlayerBySplit != wantMuted || splitNativeFakeMuted(main) != wantMuted {
						t.Fatalf("main player muted=%t, owned by split=%t, surface muted=%t, want %t",
							a.player.muted, s.mutedMainPlayerBySplit, splitNativeFakeMuted(main), wantMuted)
					}
				})
			}
		})
	}
}

func TestWave14LaneA2SplitCloseAndFailureReconcileAudio(t *testing.T) {
	actions := []struct {
		name string
		run  func(*app, int)
	}{
		{"close", (*app).closeSplitSlot},
		{"exhaust routes", func(a *app, idx int) { a.failSplitSlotRoute(idx, "HTTP error 404") }},
	}
	for _, action := range actions {
		t.Run(action.name, func(t *testing.T) {
			a := &app{}
			t.Cleanup(a.closeSplitRuntime)
			main := newFakeNativePlayerSurface("test-native")
			a.player.nativeSurf, a.player.nativeActive, a.player.playing = main, true, true
			s := a.splitState()
			for i := 0; i < 4; i++ {
				a.setSplitSlotChannel(&s.slots[i], "", splitNativeTestChannel(fmt.Sprintf("Tile %d", i), i), 0)
			}
			s.activeSlot = 1
			s.slots[0].errMsg = "previous connection failed"
			s.slots[1].nativeSurf = newFakeNativePlayerSurface("test-native")
			remaining := newFakeNativePlayerSurface("test-native")
			s.slots[2].nativeSurf = remaining
			s.slots[3].loading = true
			a.muteMainPlayerForSplit()
			a.applySplitAudioFocus()
			if !splitNativeFakeMuted(main) || !splitNativeFakeMuted(remaining) {
				t.Fatal("the original tile did not own audio before removal")
			}

			action.run(a, 1)
			if s.activeSlot != 2 || splitNativeFakeMuted(remaining) || !a.player.muted {
				t.Errorf("playing tile should take over: active=%d, tile muted=%t, main muted=%t",
					s.activeSlot, splitNativeFakeMuted(remaining), a.player.muted)
			}
			action.run(a, 2)
			if s.activeSlot != 3 || !a.player.muted {
				t.Errorf("loading tile should take over: active=%d, main muted=%t", s.activeSlot, a.player.muted)
			}
			action.run(a, 3)
			if s.activeSlot != 0 || a.player.muted || s.mutedMainPlayerBySplit || splitNativeFakeMuted(main) {
				t.Errorf("failed metadata should retain selection and release audio: active=%d, main muted=%t, split owns mute=%t, surface muted=%t",
					s.activeSlot, a.player.muted, s.mutedMainPlayerBySplit, splitNativeFakeMuted(main))
			}
		})
	}
}

func TestWave14LaneA3SplitPickerResetsScroll(t *testing.T) {
	for _, change := range []string{"reopen", "source", "query"} {
		t.Run(change, func(t *testing.T) {
			cfg := &model.Config{ID: "source"}
			a := &app{configs: []*model.Config{cfg}, activeConfigID: cfg.ID}
			t.Cleanup(a.closeSplitRuntime)
			a.settings.language = "简体中文"
			for i := range 60 {
				name := fmt.Sprintf("Match %02d", i)
				if i%2 != 0 {
					name = fmt.Sprintf("Other %02d", i)
				}
				cfg.Channels = append(cfg.Channels, splitNativeTestChannel(name, i))
				favorite := splitNativeTestChannel(fmt.Sprintf("Favorite %02d", i), 100+i)
				a.favorites = append(a.favorites, model.Favorite{Key: favorite.Key(), Channel: favorite})
			}
			a.openSplitPicker(0)
			s := a.splitState()
			var list *ui.ListState
			view := ui.NewTester(func(c *ui.Context) {
				list = ui.Local(c.Root(), "sp-picker-list-state", func() ui.ListState { return ui.ListState{} })
				a.renderSplitPicker(c, s)
			}, 900, 600)
			list.ScrollTo(18, ui.Start)
			view.Frame()
			if first, _ := list.Visible(); first == 0 {
				t.Fatal("picker did not scroll away from the first row")
			}

			switch change {
			case "reopen":
				a.closeSplitPicker()
				view.Frame()
				a.openSplitPicker(1)
			case "source":
				if err := view.Click("收藏"); err != nil {
					t.Fatal(err)
				}
				if s.pickerSource != 1 {
					t.Fatal("favorites source was not selected")
				}
			case "query":
				if err := view.Click("搜索频道"); err != nil {
					t.Fatal(err)
				}
				view.Type("Match")
				if s.pickerQuery != "Match" {
					t.Fatalf("query = %q", s.pickerQuery)
				}
			}
			view.Frame()
			if first, last := list.Visible(); first != 0 || last < first {
				t.Fatalf("picker stayed scrolled after %s: visible rows %d–%d", change, first, last)
			}
		})
	}
}

func TestWave14LaneA4CanvasFavoriteKeepsBackupRoutes(t *testing.T) {
	a := &app{}
	a.settings.language = "简体中文"
	ch := splitNativeTestChannel("Primary", 1)
	backup := splitNativeTestChannel("Backup", 2)
	ch.SetSubChannels([]model.Channel{backup})
	a.player.channel, a.player.activeRoute = ch, 1
	a.player.sessionActive, a.player.playing = true, true
	if err := a.toggleFavoriteFromConfig(nil, ch); err != nil {
		t.Fatal(err)
	}
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)

	view.RightClickAt(320, 220)
	if err := view.ChooseMenuItem("取消收藏"); err != nil {
		t.Fatalf("active backup did not recognize the channel favorite: %v", err)
	}
	if len(a.favorites) != 0 {
		t.Fatalf("favorites after removal = %d", len(a.favorites))
	}
	view.RightClickAt(320, 220)
	if err := view.ChooseMenuItem("收藏"); err != nil {
		t.Fatal(err)
	}
	if len(a.favorites) != 1 || a.favorites[0].Channel.URL() != ch.URL() {
		t.Fatalf("canvas stored the wrong favorite: %+v", a.favorites)
	}
	if routes := a.favorites[0].Channel.SubChannels(); len(routes) != 1 || routes[0].URL() != backup.URL() {
		t.Fatalf("favorite backup routes = %+v", routes)
	}
}

func TestWave14LaneA5CanvasDoubleClickRespectsOverlays(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*app)
		x, y  float32
	}{
		{"plain canvas", nil, 320, 220},
		{"channel drawer", func(a *app) { a.player.drawerOpen, a.player.drawerTab = true, 3 }, 760, 370},
		{"DLNA modal", func(a *app) { a.player.dlnaModalOpen = true }, 480, 210},
		{"calibration card", func(a *app) { a.openFusionCalibration() }, 320, 220},
		{"subtitle adjustment", func(a *app) { a.beginSubtitlePositionAdjust() }, 320, 220},
		{"error page", func(a *app) { a.player.loadErr = "connection failed" }, 320, 220},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{}
			a.settings.language = "简体中文"
			a.player.channel = splitNativeTestChannel("Canvas", 1)
			a.player.channel[model.KeyFusionVideo] = "https://example.test/video"
			a.player.channel[model.KeyFusionAudio] = "https://example.test/audio"
			a.player.sessionActive, a.player.playing = true, true
			if tc.setup != nil {
				tc.setup(a)
			}
			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
			view.ClickAt(tc.x, tc.y)
			view.ClickAt(tc.x, tc.y)
			if want := tc.setup == nil; a.player.fullScreen != want {
				t.Fatalf("fullscreen after double click = %t, want %t", a.player.fullScreen, want)
			}
		})
	}
}

func TestWave14LaneA6CatchupTransitionsClaimAudioAndClearControls(t *testing.T) {
	for _, entering := range []bool{true, false} {
		name := "return to live"
		if entering {
			name = "start catchup"
		}
		t.Run(name, func(t *testing.T) {
			a := &app{disableVideoOpen: true}
			t.Cleanup(a.closeSplitRuntime)
			a.player.channel = model.Channel{
				model.KeyURL:           "https://example.test/live",
				model.KeyCatchup:       "default",
				model.KeyCatchupSource: "https://example.test/replay?start={utc}",
			}
			a.player.sessionActive, a.player.playing, a.player.muted = true, true, true
			s := a.splitState()
			s.mutedMainPlayerBySplit = true
			a.setSplitSlotChannel(&s.slots[0], "", splitNativeTestChannel("Split audio owner", 1), 0)
			tile := newFakeNativePlayerSurface("test-native")
			s.slots[0].nativeSurf = tile
			ex := a.playerExtra()
			ex.fusionCalOpen, ex.subAdjustMode = true, true
			ex.fusionCalDraftMs, ex.fusionDriftMs = 150, -120
			a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.subTrackIdx = 2, true, 3
			before := a.player.loadReqID

			if entering {
				prog := epg.Programme{Title: "Replay", Start: time.Now().Add(-2 * time.Hour), Stop: time.Now().Add(-time.Hour)}
				if !a.startCatchupPlaybackWithEffectiveStop(prog, prog.Stop) {
					t.Fatal("catchup stream was rejected")
				}
			} else {
				a.player.lookback = &player.LookBackSession{CatchupURL: "https://example.test/replay"}
				a.exitCatchupToLive()
			}
			if (a.player.lookback != nil) != entering || a.player.loadReqID == before || !a.player.playing {
				t.Fatal("playback did not transition")
			}
			if a.player.muted || s.mutedMainPlayerBySplit || !s.globalMuted || !splitNativeFakeMuted(tile) {
				t.Errorf("main player did not take audio focus: main muted=%t, split owns mute=%t, split muted=%t, tile muted=%t",
					a.player.muted, s.mutedMainPlayerBySplit, s.globalMuted, splitNativeFakeMuted(tile))
			}
			if ex.fusionCalOpen || ex.fusionCalDraftMs != 0 || ex.fusionDriftMs != 0 || ex.subAdjustMode {
				t.Errorf("stale adjustment state: calibration=%t, draft=%d, drift=%d, subtitle adjustment=%t",
					ex.fusionCalOpen, ex.fusionCalDraftMs, ex.fusionDriftMs, ex.subAdjustMode)
			}
			if a.player.audioTrackIdx != 0 || a.player.audioTrackExplicit || a.player.subTrackIdx != 0 {
				t.Errorf("stale track selection: audio=%d (explicit=%t), subtitles=%d",
					a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.subTrackIdx)
			}
		})
	}
}

func TestWave14LaneA6StalkerCastRejectionKeepsActiveController(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("action") == "create_link":
			_, _ = io.WriteString(w, `{"js":{"cmd":"rtsp://example.test/needs-relay"}}`)
		case r.Header.Get("SOAPAction") != "":
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected test endpoint", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	ctrl := dlna.NewController(dlna.NewClient(srv.Client()))
	defer ctrl.Close()
	ctrl.SetPollInterval(time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	oldDevice := dlna.Device{ID: srv.URL, FriendlyName: "Old renderer", AVTransportURL: srv.URL}
	if err := ctrl.Cast(ctx, oldDevice, "Old show", "http://example.test/live", nil, false, nil); err != nil {
		t.Fatalf("start existing cast: %v", err)
	}
	oldID := ctrl.ActiveCastID()
	if oldID == 0 {
		t.Fatal("existing cast has no controller ID")
	}

	cfg := &model.Config{
		ID: "stalker", Type: model.ConfigTypeStalker, RemoteURL: srv.URL, Password: "{{SECRET_mldnipk5}}",
		MetaData: map[string]string{"endpoint": srv.URL + "/portal.php", "token": "test-session"},
	}
	callbacks := make(chan func(), 1)
	a := &app{dlnaCtrl: ctrl, configs: []*model.Config{cfg}, dispatchFn: func(fn func()) { callbacks <- fn }}
	a.settings.language = "English"
	a.player.configID = cfg.ID
	a.player.channel = model.Channel{
		model.KeyName:       "Stalker",
		model.KeyURL:        "http://example.test/unresolved",
		model.KeyStalkerCmd: "ffmpeg http://example.test/unresolved",
	}
	a.player.dlnaStatus, a.player.dlnaActiveCtrlID = ctrl.Status(), oldID
	a.castToDLNADeviceAsync(dlna.Device{ID: "new-renderer", FriendlyName: "New renderer"})
	if a.player.dlnaStatus.State != dlna.CastPreparing {
		t.Fatalf("new cast did not enter asynchronous Stalker resolution: %+v", a.player.dlnaStatus)
	}
	defer a.player.dlnaCastCancel()
	select {
	case apply := <-callbacks:
		apply()
	case <-ctx.Done():
		t.Fatal("timed out waiting for cast rejection")
	}
	if st := a.player.dlnaStatus; st.State != dlna.CastCasting || st.DeviceID != oldDevice.ID || a.player.dlnaActiveCtrlID != oldID {
		t.Errorf("existing cast was not restored: status=%+v, ID=%d, want ID=%d", st, a.player.dlnaActiveCtrlID, oldID)
	}
	wantToast := "This channel requires a proxy or custom headers. Enable Enhanced Cast before casting"
	if !slices.ContainsFunc(a.pendingToasts, func(toast ui.Toast) bool { return toast.Title == wantToast && toast.Type == "error" }) {
		t.Errorf("missing translated rejection toast: %+v", a.pendingToasts)
	}
}

func TestWave14LaneA7EPGTodayScrollsAfterDIYPLoad(t *testing.T) {
	now := time.Now()
	today := playerEPGDayFromKey(now.Format(time.DateOnly))
	yesterday := today.AddDate(0, 0, -1)
	a := &app{}
	a.settings.language = "简体中文"
	a.player.epgSelectedDay = yesterday.Format(time.DateOnly)
	a.setPlayerEPGSelectedDate(yesterday)
	a.player.epgResult = &epg.LookupResult{UsedDIYP: true, Programs: []epg.Programme{
		{Title: "Yesterday show", Start: yesterday, Stop: yesterday.Add(time.Hour)},
	}}
	view := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.renderPlayerEPGDrawer(c) })
	}, 540, 360)
	if err := view.Click(today.Format("02") + " 今日"); err != nil {
		t.Fatal(err)
	}
	a.player.epgLoading = true
	view.Frame()
	if a.player.epgSelectedDay != today.Format(time.DateOnly) {
		t.Fatalf("selected day = %q", a.player.epgSelectedDay)
	}

	// Undated programmes precede the live row in today's bucket, so the
	// live row starts outside the viewport even just after midnight.
	progs := make([]epg.Programme, 32)
	for i := range progs[:31] {
		progs[i].Title = fmt.Sprintf("Undated show %02d", i)
	}
	progs[31] = epg.Programme{Title: "Live show after load", Start: today, Stop: today.AddDate(0, 0, 1)}
	a.player.epgResult = &epg.LookupResult{UsedDIYP: true, Programs: progs}
	a.player.epgLoading = false
	view.Frame()
	if item, ok := view.Access("Live show after load"); !ok || item.Offscreen {
		t.Fatalf("today's live row stayed out of view: %v", view.Texts())
	}
}

func TestWave14LaneA7DLNAControlLabelsAndReceiverFallback(t *testing.T) {
	a := &app{dlnaCtrl: dlna.NewController(nil)}
	a.settings.language = "English"
	a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, DeviceName: "Test renderer"}
	a.dlnaRecvRunning, a.dlnaRecvAddr = true, "127.0.0.1:43210"
	view := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { a.renderPlayerDLNABody(c, false, 0, false) })
	}, 640, 800)
	if _, ok := view.AccessByRole(ui.RoleSwitch, "Enhanced Cast (Relay Transmux)"); !ok {
		t.Error("enhanced cast switch has no accessible name")
	}
	if _, ok := view.AccessByRole(ui.RoleSlider, "Volume"); !ok {
		t.Error("cast volume slider has no accessible name")
	}
	want := a.trPlayer("接收端名称：") + "Cookie TV"
	if !view.HasText(want) {
		t.Errorf("receiver name fallback %q missing from %v", want, view.Texts())
	}
}
