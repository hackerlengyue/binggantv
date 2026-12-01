package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/store"
)

func TestWave8LaneAEPGResetClearsInvalidDraft(t *testing.T) {
	for _, reset := range []string{"addresses", "all settings", "backup"} {
		t.Run(reset, func(t *testing.T) {
			st := openMemoryStore(t)
			a := newAppWithStore(st)
			a.settingsCategoryID = "epg"
			const label = "默认 EPG 地址"
			want := a.settings.epgDefaultURL
			tt := ui.NewTester(a.settingsWindowView, 940, 760)
			focusWave3Input(t, tt, label)
			tt.Key(ui.Cmd, ui.KeyA)
			tt.Type("bad")
			tt.Frame()
			invalid, ok := tt.AccessByRole(ui.RoleTextField, label)
			if !ok || invalid.Value != "bad" || !invalid.Invalid || a.settings.epgDefaultURL != want {
				t.Fatalf("invalid draft did not stay local: %+v, saved URL %q", invalid, a.settings.epgDefaultURL)
			}

			switch reset {
			case "addresses":
				wave8LaneAClick(t, tt, "恢复默认地址")
			case "all settings":
				a.resetConfirmOpen = true
				tt.Frame()
				wave8LaneAClick(t, tt, "恢复默认")
			case "backup":
				raw, err := st.ExportBackup()
				if err != nil {
					t.Fatal(err)
				}
				summary, err := a.restoreBackup(st, raw, store.BackupRestoreReplace)
				if err != nil {
					t.Fatal(err)
				}
				a.applyRestoredBackupState(store.BackupRestoreReplace, summary)
				tt.Frame()
			}
			field, ok := tt.AccessByRole(ui.RoleTextField, label)
			if !ok || field.Value != want || field.Invalid || a.settings.epgDefaultURL != want {
				t.Fatalf("reset left an invalid draft: %+v, saved URL %q, want %q", field, a.settings.epgDefaultURL, want)
			}
		})
	}
}

func wave8LaneAClick(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	if err := tt.Click(label); err != nil {
		t.Fatalf("%v, visible text %v", err, tt.Texts())
	}
}

func TestWave8LaneAProbeSettingsRepaintMainWindow(t *testing.T) {
	for name, change := range map[string]func(*uiSettings){
		"useSystemHTTPProxy": func(s *uiSettings) { s.useSystemHTTPProxy = !s.useSystemHTTPProxy },
		"useCustomProxy":     func(s *uiSettings) { s.useCustomProxy = !s.useCustomProxy },
		"customProxyType":    func(s *uiSettings) { s.customProxyType += "-changed" },
		"customProxyAddr":    func(s *uiSettings) { s.customProxyAddr = "127.0.0.1:8080" },
		"selectProxyID":      func(s *uiSettings) { s.selectProxyID = "named-proxy" },
		"customUserAgent":    func(s *uiSettings) { s.customUserAgent = "Changed UA" },
		"customHTTPHeaders":  func(s *uiSettings) { s.customHTTPHeaders = "X-Test: new" },
		"rtspOverTCP":        func(s *uiSettings) { s.rtspOverTCP = !s.rtspOverTCP },
	} {
		t.Run(name, func(t *testing.T) {
			prev := defaultUISettings()
			next := prev
			change(&next)
			if scope := settingsChangeWindowScope(prev, next, false, false, 0, 0); scope&winScopeMain == 0 {
				t.Fatalf("%s changed without invalidating main window (scope %v)", name, scope)
			}
		})
	}
}

func TestWave8LaneASubtitleAutoUsesPlayingStream(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the FFmpeg argument recorder uses a POSIX shell")
	}
	dir := t.TempDir()
	shim := filepath.Join(dir, "ffmpeg")
	const script = `#!/bin/sh
while [ "$#" -gt 0 ]; do
  case "$1" in
    -i) input="$2"; shift ;;
    -map) track="$2"; shift ;;
  esac
  shift
done
printf 'WEBVTT\n\n00:00:00.000 --> 00:00:01.000\n%s %s\n\n' "$input" "$track"
`
	if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if got := player.FindFFmpeg(""); got != shim {
		t.Fatalf("FFmpeg recorder path = %q, want %q", got, shim)
	}

	const liveURL, catchupURL = "rtsp://example.test/live", "rtsp://example.test/catchup"
	const fusionVideo, fusionAudio = "rtsp://example.test/video", "rtsp://example.test/audio"
	for _, tc := range []struct {
		name, wantURL string
		ch            model.Channel
		lookback      *player.LookBackSession
		badIdx        int
	}{
		{"catchup", catchupURL, model.Channel{model.KeyURL: liveURL}, &player.LookBackSession{CatchupURL: catchupURL}, 42},
		{"fusion", fusionVideo, model.Channel{model.KeyIsFusion: "1", model.KeyFusionVideo: fusionVideo, model.KeyFusionAudio: fusionAudio}, nil, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			jobs := make(chan func(), 16)
			a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
			a.settingsCategoryID = "video"
			a.settings.subtitleSelection = "关闭"
			a.settings.useSystemHTTPProxy = false
			a.player.sessionActive = true
			a.player.subtitleMode = 0
			a.player.channel, a.player.lookback = tc.ch, tc.lookback
			a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{}}}
			a.player.subTrackIdx = tc.badIdx
			t.Cleanup(a.stopPlayerSubtitles)
			tt := ui.NewTester(a.settingsWindowView, 1000, 1100)
			wave8LaneAClick(t, tt, "关闭")
			wave8LaneAClick(t, tt, "自动")
			if a.settings.subtitleSelection != "自动" || a.player.subtitleMode != 1 {
				t.Fatalf("auto subtitles did not activate: setting %q, mode %d", a.settings.subtitleSelection, a.player.subtitleMode)
			}
			if a.player.subTrackIdx != 0 {
				t.Errorf("selected track = %d, want 0", a.player.subTrackIdx)
			}
			deadline := time.After(4 * time.Second)
			for len(a.player.subCues) == 0 {
				select {
				case fn := <-jobs:
					fn()
				case <-deadline:
					t.Fatalf("no subtitle cue extracted; status = %q", a.player.subStatus)
				}
			}
			if got := a.player.subCues[0].Text; got != tc.wantURL+" 0:s:0" {
				t.Fatalf("extraction input and track = %q, want %q track 0", got, tc.wantURL)
			}
		})
	}
}

func TestWave8LaneARestoreReconcilesMainWindow(t *testing.T) {
	for _, mode := range []store.BackupRestoreMode{store.BackupRestoreReplace, store.BackupRestoreMerge} {
		t.Run(string(mode), func(t *testing.T) {
			st := openMemoryStore(t)
			kept := model.Channel{model.KeyName: "Kept", model.KeyURL: "https://example.test/kept"}
			gone := model.Channel{model.KeyName: "Gone", model.KeyURL: "https://example.test/gone"}
			cfg := &model.Config{ID: "cfg", Type: model.ConfigTypeBlank, Selected: true, Channels: []model.Channel{kept, gone}}
			stale := &model.Config{ID: "stale", Type: model.ConfigTypeBlank}
			for _, c := range []*model.Config{cfg, stale} {
				if err := st.SaveConfig(c); err != nil {
					t.Fatal(err)
				}
			}
			a := newAppWithStore(st)
			a.activeTab = "home"
			a.activeConfigID = cfg.ID
			live, staleLive := a.findConfigByID(cfg.ID), a.findConfigByID(stale.ID)
			a.batchSelectMode, a.batchMoveModalOpen = true, true
			a.batchMoveGroup = "New group"
			a.setBatchSelected(kept.EntryID(), true)
			a.setBatchSelected(gone.EntryID(), true)
			a.configsEditMode, a.configsBatchDeleteOpen = true, true
			a.configsEditSelected = map[string]bool{cfg.ID: true, stale.ID: true}
			a.configsBatchDeleteIDs = []string{cfg.ID, stale.ID}
			a.configsBatchDeleteTargets = a.captureConfigDeleteTargets(a.configsBatchDeleteIDs)
			a.channelMenuOpenKey = "old menu"
			modalConfigID := stale.ID
			if mode == store.BackupRestoreReplace {
				modalConfigID = cfg.ID
			}
			a.catModalOpen, a.catModalCfgID = true, modalConfigID
			a.openAddChannelModal(modalConfigID)
			a.openEditChannelModal(cfg.ID, gone, false)
			a.openChannelDetailModal(cfg.ID, gone)
			a.openEditConfigModal(live)
			a.requestDeleteConfig(staleLive)
			extra := a.pagesExtra()
			extra.batchDeleteConfirmOpen, extra.batchDeleteCfgID = true, cfg.ID
			extra.batchDeleteIDs = []string{gone.EntryID()}

			// Simulate a deletion already committed in SQLite whose UI completion
			// has not reached the main window by the time restore is applied.
			if err := st.DeleteConfig(stale.ID); err != nil {
				t.Fatal(err)
			}
			backup := openMemoryStore(t)
			if err := backup.SaveConfig(&model.Config{ID: cfg.ID, Type: cfg.Type, Selected: true, Channels: []model.Channel{kept}}); err != nil {
				t.Fatal(err)
			}
			raw, err := backup.ExportBackup()
			if err != nil {
				t.Fatal(err)
			}
			summary, err := a.restoreBackup(st, raw, mode)
			if err != nil {
				t.Fatal(err)
			}
			a.applyRestoredBackupState(mode, summary)
			if a.batchMoveModalOpen || a.batchMoveGroup != "" || a.configsBatchDeleteOpen || a.deleteConfirmOpen ||
				a.catModalOpen || a.channelModalOpen || a.editChModalOpen || a.detailChModalOpen ||
				extra.batchDeleteConfirmOpen || a.channelMenuOpenKey != "" || len(a.configsBatchDeleteIDs) != 0 {
				t.Error("a modal, menu or delete target from the old catalog survived")
			}
			if mode == store.BackupRestoreReplace {
				if a.batchSelectMode || a.configsEditMode || a.editCfgModalOpen || len(a.batchSelected) != 0 || len(a.configsEditSelected) != 0 {
					t.Error("replace kept an old selection or editor, even though the ID was reused")
				}
			} else if !a.batchSelectMode || !a.configsEditMode || !a.editCfgModalOpen ||
				len(a.batchSelected) != 1 || !a.batchSelected[kept.EntryID()] ||
				len(a.configsEditSelected) != 1 || !a.configsEditSelected[cfg.ID] {
				t.Errorf("merge did not retain only valid selections and editor: channels=%v configs=%v edit=%v",
					a.batchSelected, a.configsEditSelected, a.editCfgModalOpen)
			}
		})
	}
}

func wave8LaneAReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for background work")
		var zero T
		return zero
	}
}

func TestWave8LaneABatchReadsAuthoritativeRowAndBlocksReentry(t *testing.T) {
	st := openMemoryStore(t)
	cfg := &model.Config{ID: "lazy", Type: model.ConfigTypeBlank, Channels: []model.Channel{
		{model.KeyName: "Persisted", model.KeyURL: "https://example.test/persisted"},
	}}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	a := newAppWithStore(st)
	jobs := make(chan func(), 8)
	var invalidations int
	a.setWindowHooks(windowHooks{
		dispatch:      func(fn func()) { jobs <- fn },
		invalidateAll: func() { invalidations++ },
	})
	started, release := make(chan struct{}, 4), make(chan struct{})
	releaseWorker := func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}
	t.Cleanup(func() {
		releaseWorker()
		a.waitStoreWrites(0)
	})
	a.testBeforeStoreWrite = func() {
		started <- struct{}{}
		<-release
	}
	a.openAddChannelModalTab(cfg.ID, 1)
	a.chFormBatchText = "Batch,https://example.test/batch\n"
	a.submitBatchChannelsAsync()
	if a.channelsLoaded[cfg.ID] || len(a.findConfigByID(cfg.ID).Channels) != 0 {
		t.Fatal("UI synchronously hydrated the config before the worker read")
	}
	if !a.channelModalBusy || !a.addChannelModalWriteInFlight() {
		t.Fatal("batch did not reserve the add-channel modal")
	}
	wave8LaneAReceive(t, started)
	a.submitBatchChannelsAsync()
	a.chFormURL = "https://example.test/single"
	a.submitSingleChannel()
	a.chFusionVideoURL = "https://example.test/video"
	a.chFusionAudioURL = "https://example.test/audio"
	a.submitFusionChannel()
	releaseWorker()
	wave8LaneAReceive(t, jobs)()
	wave8LaneAReceive(t, jobs)()
	row, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := wave8LaneAChannelNames(row); !slices.Equal(got, []string{"Persisted", "Batch"}) {
		t.Fatalf("persisted channels = %v, want one batch append to the authoritative row", got)
	}
	if a.channelModalOpen || a.channelModalBusy || a.addChannelModalWriteInFlight() || invalidations != 1 {
		t.Fatalf("batch completion did not close, release and invalidate: open=%v busy=%v invalidations=%d", a.channelModalOpen, a.channelModalBusy, invalidations)
	}
	select {
	case <-started:
		t.Fatal("duplicate submit admitted a second worker")
	default:
	}
}

func wave8LaneAChannelNames(cfg *model.Config) []string {
	names := make([]string, len(cfg.Channels))
	for i, ch := range cfg.Channels {
		names[i] = ch.Name()
	}
	return names
}

func TestWave8LaneABatchCASAndMemoryGuard(t *testing.T) {
	for _, withStore := range []bool{false, true} {
		t.Run(map[bool]string{false: "memory", true: "SQLite"}[withStore], func(t *testing.T) {
			cfg := &model.Config{ID: "cfg", Type: model.ConfigTypeBlank}
			a := newApp()
			var st *store.Store
			if withStore {
				st = openMemoryStore(t)
				if err := st.SaveConfig(cfg); err != nil {
					t.Fatal(err)
				}
				a = newAppWithStore(st)
			} else {
				a.setConfigs([]*model.Config{cfg})
			}
			jobs := make(chan func(), 8)
			a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
			a.openAddChannelModalTab(cfg.ID, 1)
			a.chFormBatchText = "Batch,https://example.test/batch\n"
			a.submitBatchChannelsAsync()
			finishPrepare := wave8LaneAReceive(t, jobs)
			// Race the save with a committed change after the worker read its base row.
			if withStore {
				row, err := st.GetConfig(cfg.ID)
				if err != nil {
					t.Fatal(err)
				}
				row.Title = "Concurrent title"
				if _, err := st.UpdateConfigMetadata(row); err != nil {
					t.Fatal(err)
				}
			} else {
				cfg.Title = "Concurrent title"
				a.bumpConfigRev(cfg.ID)
			}
			finishPrepare()
			if withStore {
				wave8LaneAReceive(t, jobs)()
				row, err := st.GetConfig(cfg.ID)
				if err != nil || row.Title != "Concurrent title" || len(row.Channels) != 0 {
					t.Fatalf("CAS overwrote a concurrent edit: row=%+v err=%v", row, err)
				}
			} else if cfg.Title != "Concurrent title" || len(cfg.Channels) != 0 {
				t.Fatal("memory publication overwrote a newer config")
			}
			if !a.channelModalOpen || a.channelModalBusy || a.addChannelModalWriteInFlight() || a.channelFormError == "" {
				t.Fatalf("CAS conflict did not return an editable form: %q", a.channelFormError)
			}
			a.submitBatchChannelsAsync()
			wave8LaneAReceive(t, jobs)()
			if withStore {
				wave8LaneAReceive(t, jobs)()
			}
			if live := a.findConfigByID(cfg.ID); live.Title != "Concurrent title" || !slices.Equal(wave8LaneAChannelNames(live), []string{"Batch"}) {
				t.Fatalf("retry missed the newer row: %+v", live)
			}
		})
	}
}

func TestWave8LaneABatchWaitsForSingleChannelWrite(t *testing.T) {
	a := newApp()
	cfg := &model.Config{ID: "cfg", Type: model.ConfigTypeBlank}
	a.setConfigs([]*model.Config{cfg})
	a.openAddChannelModalTab(cfg.ID, 1)
	a.chFormBatchText = "Batch,https://example.test/batch\n"
	gen := a.channelModalGen
	if !a.beginModalWrite(modalWriteAddChannel, gen) {
		t.Fatal("could not reserve single-channel write")
	}
	defer a.endModalWrite(modalWriteAddChannel, gen)
	a.submitBatchChannelsAsync()
	if a.channelModalBusy || !a.channelModalOpen || len(cfg.Channels) != 0 {
		t.Fatal("batch started while another add-channel write owned the modal")
	}
	a.endModalWrite(modalWriteAddChannel, gen)
	a.submitBatchChannelsAsync()
	if a.channelModalOpen || !slices.Equal(wave8LaneAChannelNames(cfg), []string{"Batch"}) {
		t.Fatal("batch could not run after the previous write released the slot")
	}
}

func TestWave8LaneAEditConfigReloadsActiveEPG(t *testing.T) {
	for _, tc := range []struct {
		name, playingConfigID, nextURL string
		wantReload                     bool
	}{
		{"active URL change", "cfg", "https://example.test/new.xml", true},
		{"active URL cleared", "cfg", "", true},
		{"active URL unchanged", "cfg", "https://example.test/old.xml", false},
		{"other config", "other", "https://example.test/new.xml", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openMemoryStore(t)
			cfg := &model.Config{ID: "cfg", Type: model.ConfigTypeBlank, EPGURL: "https://example.test/old.xml"}
			if err := st.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			a := newAppWithStore(st)
			a.player.configID, a.player.sessionActive = tc.playingConfigID, true
			a.player.channel = model.Channel{model.KeyName: "Live", model.KeyURL: "https://example.test/stream"}
			a.player.epgReqID = 10
			a.openEditConfigModal(a.findConfigByID(cfg.ID))
			a.editCfgEPGURL = tc.nextURL
			a.saveEditedConfigWithRefresh(false)
			if a.editCfgError != "" || a.findConfigByID(cfg.ID).EPGURL != tc.nextURL {
				t.Fatalf("config EPG save failed: %q", a.editCfgError)
			}
			if reloaded := a.player.epgReqID > 10; reloaded != tc.wantReload {
				t.Fatalf("live EPG invalidation = %v, want %v", reloaded, tc.wantReload)
			}
		})
	}
}

func TestWave8LaneALocalPasteEPGShowsOneFieldError(t *testing.T) {
	a := newApp()
	initialConfigs := len(a.configs)
	a.openAddConfigModal(1)
	a.formPasteText = "Channel,https://example.test/live"
	a.formEPGURL = "bad"
	tt := ui.NewTester(a.configFormWindowView, 720, 850)
	wave8LaneAClick(t, tt, "导入")
	tt.Frame()
	errCount := 0
	for _, s := range tt.Texts() {
		if strings.Contains(s, "http:// 或 https:// 地址") {
			errCount++
		}
	}
	if a.addModalBusy || len(a.configs) != initialConfigs || a.formError != "" || errCount != 1 {
		t.Fatalf("invalid EPG should block import with one field-level error, got form error %q and %d validation messages", a.formError, errCount)
	}
	epg, ok := tt.AccessByRole(ui.RoleTextField, "专属 EPG 地址")
	if !ok || !epg.Invalid {
		t.Fatalf("EPG field did not report invalid: %+v", epg)
	}
}

func TestWave8LaneAAdvancedDisclosuresMirrorInArabic(t *testing.T) {
	for _, tc := range []struct {
		name, label string
		fromRight   bool
		padding     int
		render      func(*app, *ui.Context)
	}{
		{"config", "高级设置", false, 16, func(a *app, c *ui.Context) {
			a.renderConfigAdvancedSection(c, "test", &a.formAdvancedOpen, nil, nil, nil, nil, nil, false, nil, false, false, nil)
		}},
		{"scan", "高级选项", true, 4, func(a *app, c *ui.Context) {
			a.renderScanToolBody(c, true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			a.settings.language = "العربية"
			tt := ui.NewTester(func(c *ui.Context) {
				applyLanguageDirection(c, a.settings.language)
				ui.Column(c).Fill().Children(func() { tc.render(a, c) })
			}, 800, 750)
			label := i18n.T(a.settings.language, tc.label)
			tt.Frame()
			button, ok := tt.AccessByRole(ui.RoleButton, label)
			if !ok {
				t.Fatalf("could not find Arabic disclosure button %q", label)
			}
			bounds := button.Bounds
			x := int(bounds.X) + tc.padding
			if tc.fromRight {
				x = int(bounds.X+bounds.W) - tc.padding - 13
			}
			// At the vertical midpoint, the chevron should point left of its ends.
			img := tt.Image()
			y := int(bounds.Y + bounds.H/2)
			var left, right int
			for row := y - 1; row <= y+1; row++ {
				bg := img.RGBAAt(x-1, row)
				for col := x; col < x+14; col++ {
					p := img.RGBAAt(col, row)
					if p == bg {
						continue
					}
					if col < x+7 {
						left++
					} else {
						right++
					}
				}
			}
			if left <= right {
				t.Fatalf("RTL chevron midpoint did not point left (left %d, right %d; bounds %+v)", left, right, bounds)
			}
		})
	}
}
