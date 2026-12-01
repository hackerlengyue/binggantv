package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/store"
)

func TestWave15LaneDBatchRevision(t *testing.T) {
	for _, name := range []string{"publish", "reload after generation changes"} {
		t.Run(name, func(t *testing.T) {
			st := openMemoryStore(t)
			a := newAppWithStore(st)
			t.Cleanup(a.shutdown)
			cfg := &model.Config{ID: "batch", Title: "Batch", Type: model.ConfigTypeBlank}
			if err := a.saveAndActivateConfig(cfg, true); err != nil {
				t.Fatal(err)
			}
			live := a.findConfigByID(cfg.ID)
			beforeRev, beforeGen := live.Rev, a.configRevs[cfg.ID]
			jobs := make(chan func(), 4)
			a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
			nextJob := func(stage string) func() {
				t.Helper()
				select {
				case job := <-jobs:
					return job
				case <-time.After(3 * time.Second):
					t.Fatalf("timed out waiting for %s", stage)
					return nil
				}
			}

			a.openAddChannelModal(cfg.ID)
			a.channelModalTab = 1
			a.chFormBatchText = "New channel,https://example.test/new.m3u8\n"
			a.submitBatchChannelsAsync()
			nextJob("prepared batch")()
			publish := nextJob("committed batch")
			savedRev, err := st.GetConfigRev(cfg.ID)
			if err != nil || savedRev <= beforeRev {
				t.Fatalf("SQLite revision = %d, previous = %d, error = %v", savedRev, beforeRev, err)
			}
			if name == "reload after generation changes" {
				// Change the live generation after the commit but before it publishes.
				a.bumpConfigRev(cfg.ID)
				beforeGen++
			}
			publish()
			if name == "reload after generation changes" {
				nextJob("reload after generation change")()
			}

			if live.Rev != savedRev || a.configRevs[cfg.ID] != beforeGen+1 {
				t.Errorf("published revision = %d, generation = %d, want %d and %d",
					live.Rev, a.configRevs[cfg.ID], savedRev, beforeGen+1)
			}
			if len(live.Channels) != 1 || live.Channels[0].Name() != "New channel" {
				t.Errorf("batch is missing from live channels: %v", live.Channels)
			}
			a.requestDeleteConfig(live)
			if err := a.confirmConfigDelete(a.deleteConfirmTarget); err != nil {
				t.Fatalf("immediate delete after batch add: %v", err)
			}
			if _, err := st.GetConfigRev(cfg.ID); !errors.Is(err, sql.ErrNoRows) || a.findConfigByID(cfg.ID) != nil {
				t.Fatalf("deleted config still present: SQLite error = %v, live = %v", err, a.findConfigByID(cfg.ID))
			}
		})
	}
}

func TestWave15LaneDShutdownPersistsPlayerVolume(t *testing.T) {
	for _, name := range []string{"without staged settings", "with staged settings"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "volume.db")
			st, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			a := newAppWithStore(st)
			a.settings.playbackVolume = 0.8
			a.saveUIState()
			if name == "with staged settings" {
				a.scheduleUIStatePersist()
			}
			const wantVolume = 0.3
			a.player.volume = wantVolume
			a.applyPlayerAudio(true, false)
			if !a.playerExtra().volumePersistDirty || a.settings.playbackVolume != 0.8 {
				t.Fatal("volume change did not remain debounced")
			}
			a.shutdown()
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}

			reopened, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			raw, ok, err := reopened.GetSetting(kvKeyUIState)
			if err != nil || !ok {
				t.Fatalf("read saved settings: found = %t, error = %v", ok, err)
			}
			var saved persistedSettingsDTO
			if err := json.Unmarshal([]byte(raw), &saved); err != nil {
				t.Fatal(err)
			}
			if saved.PlaybackVolume == nil {
				t.Fatal("saved settings are missing playback volume")
			}
			if got := *saved.PlaybackVolume; got != wantVolume {
				t.Errorf("saved volume = %v, want %v", got, wantVolume)
			}
		})
	}
}

func TestWave15LaneDConfigFormDirection(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)
	a.settings.language = "ar"
	a.openAddConfigModal(0)
	var dir ui.Direction
	view := ui.NewTester(func(c *ui.Context) {
		a.configFormWindowView(c)
		dir = c.Direction()
	}, 800, 720)
	view.Frame()
	if dir != ui.RightToLeft {
		t.Errorf("Arabic config form direction = %v, want RTL", dir)
	}
	a.settings.language = "en"
	view.Frame()
	if dir != ui.LeftToRight {
		t.Errorf("English config form direction = %v, want LTR", dir)
	}
}

func TestWave15LaneDLANUploadDismissal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dismiss func(*testing.T, *ui.Tester)
	}{
		{"escape", func(_ *testing.T, view *ui.Tester) { view.Key(0, ui.KeyEscape) }},
		{"backdrop", func(_ *testing.T, view *ui.Tester) { view.ClickAt(4, 4) }},
		{"close button", func(t *testing.T, view *ui.Tester) {
			if err := view.Click("停止并关闭"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			t.Cleanup(a.shutdown)
			a.settings.language = "简体中文"
			const session = 1
			a.lanSessionID, a.lanModalOpen, a.lanConfirmBusy = session, true, true
			prepared, err := store.PrepareConfigSave(&model.Config{ID: "pending", Type: model.ConfigTypeBlank})
			if err != nil {
				t.Fatal(err)
			}
			a.lanPendingQueue = []lanPendingUpload{{session: session, title: "Pending", prepared: prepared}}
			a.syncLANPendingHead()

			view := ui.NewTester(func(c *ui.Context) {
				if a.lanModalOpen {
					a.renderLANUploadModal(c)
				}
			}, 800, 600)
			view.Frame()
			tc.dismiss(t, view)
			view.Frame()
			if !a.lanModalOpen || !a.lanConfirmBusy || a.lanSessionID != session ||
				len(a.lanPendingQueue) != 1 || a.lanPendingPrepared != prepared || !view.HasText("局域网传源") {
				t.Fatalf("busy dismissal invalidated the upload: open = %t, busy = %t, session = %d, queued = %d",
					a.lanModalOpen, a.lanConfirmBusy, a.lanSessionID, len(a.lanPendingQueue))
			}

			a.lanConfirmBusy = false
			view.Frame()
			tc.dismiss(t, view)
			view.Frame()
			if a.lanModalOpen || a.lanSessionID != session+1 || len(a.lanPendingQueue) != 0 || a.lanPendingPrepared != nil {
				t.Fatalf("idle dismissal did not stop the upload: open = %t, session = %d, queued = %d",
					a.lanModalOpen, a.lanSessionID, len(a.lanPendingQueue))
			}
		})
	}
}

func TestWave15LaneDFavoriteWriteGuards(t *testing.T) {
	for _, name := range []string{"shutdown", "backup restore", "closed write barrier"} {
		t.Run(name, func(t *testing.T) {
			st := openMemoryStore(t)
			a := newAppWithStore(st)
			ch := model.Channel{model.KeyName: "Favorite", model.KeyURL: "https://example.test/favorite.m3u8"}
			if err := a.toggleFavoriteFromConfig(nil, ch); err != nil {
				t.Fatal(err)
			}
			startRev := a.favoritesRev
			switch name {
			case "shutdown":
				a.markShuttingDown()
			case "backup restore":
				a.storeRestoreMu.Lock()
				defer a.storeRestoreMu.Unlock()
			case "closed write barrier":
				a.waitStoreWrites(0)
			}
			if err := a.toggleFavoriteFromConfig(nil, ch); err == nil {
				t.Error("favorite toggle accepted while writes were blocked")
			}
			rows, err := st.ListFavorites()
			if err != nil || len(rows) != 1 || a.favoritesRev != startRev || len(a.favorites) != 1 {
				t.Fatalf("blocked toggle changed favorites: stored = %v, live = %v, error = %v", rows, a.favorites, err)
			}
		})
	}
}

func TestWave15LaneDOpenChannelResetsRouteControls(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)
	playlist := []model.Channel{
		{model.KeyName: "First", model.KeyURL: "https://example.test/first.m3u8"},
		{model.KeyName: "Second", model.KeyURL: "https://example.test/second.m3u8"},
	}
	a.openChannelInPlayer(playlist[0], playlist, 0)
	seedWave15LaneDRouteControls(a)
	a.playerExtra().seekDragging = true

	a.openChannelInPlayer(playlist[1], playlist, 1)
	if a.activePlayerURL() != playlist[1].URL() || a.player.playlistIdx != 1 {
		t.Fatal("opening the second channel did not change playback routes")
	}
	assertWave15LaneDRouteControlsReset(t, a)
	if a.playerExtra().seekDragging {
		t.Error("seek drag stayed active after opening another channel")
	}
}

func TestWave15LaneDAutoFailoverResetsRouteControls(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)
	primary := model.Channel{model.KeyName: "Primary", model.KeyURL: "https://example.test/primary.m3u8"}
	backup := model.Channel{model.KeyName: "Backup", model.KeyURL: "https://example.test/backup.m3u8"}
	primary.SetSubChannels([]model.Channel{backup})
	a.openChannelInPlayer(primary, []model.Channel{primary}, 0)
	seedWave15LaneDRouteControls(a)

	if !a.tryNextPlayerRoute() || a.player.activeRoute != 1 || a.activePlayerURL() != backup.URL() || a.player.loadErr != "" {
		t.Fatalf("backup did not become active: route = %d, URL = %q, error = %q",
			a.player.activeRoute, a.activePlayerURL(), a.player.loadErr)
	}
	assertWave15LaneDRouteControlsReset(t, a)
}

func seedWave15LaneDRouteControls(a *app) {
	ex := a.playerExtra()
	ex.fusionCalOpen, ex.subAdjustMode = true, true
	ex.fusionCalDraftMs, ex.fusionDriftMs = 80, 120
	a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.subTrackIdx = 2, true, 3
}

func assertWave15LaneDRouteControlsReset(t *testing.T, a *app) {
	t.Helper()
	ex := a.playerExtra()
	if ex.fusionCalOpen || ex.subAdjustMode || ex.fusionCalDraftMs != 0 || ex.fusionDriftMs != 0 {
		t.Errorf("route controls still active: calibration = %t, subtitle adjustment = %t, draft = %d, drift = %d",
			ex.fusionCalOpen, ex.subAdjustMode, ex.fusionCalDraftMs, ex.fusionDriftMs)
	}
	if a.player.audioTrackIdx != 0 || a.player.audioTrackExplicit || a.player.subTrackIdx != 0 {
		t.Errorf("stale tracks: audio index = %d, explicit = %t, subtitle index = %d",
			a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.subTrackIdx)
	}
}
