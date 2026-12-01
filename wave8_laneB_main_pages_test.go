package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/store"
)

func wave8LaneBStoreApp(t *testing.T) *app {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	a.settings.language = "简体中文"
	a.settings.showChannelTab = true
	a.settings.useBuiltinLogo = false
	a.settings.showIPv6Icon = false
	a.activeTab = "home"
	return a
}

func wave8LaneBSaveConfig(t *testing.T, a *app, id string, channels int, active bool) *model.Config {
	t.Helper()
	cfg := performanceTestConfig(id, channels)
	cfg.Type = model.ConfigTypeBlank
	cfg.Title = id
	if err := a.saveAndActivateConfig(cfg, active); err != nil {
		t.Fatal(err)
	}
	return a.findConfigByID(id)
}

func wave8LaneBAwait[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("asynchronous operation did not complete")
		var zero T
		return zero
	}
}

func TestWave8LaneBConfigLifecycleClearsActiveView(t *testing.T) {
	for _, operation := range []string{"single-delete", "batch-delete", "archive"} {
		t.Run(operation, func(t *testing.T) {
			a := wave8LaneBStoreApp(t)
			first := wave8LaneBSaveConfig(t, a, "active", 1, true)
			next := wave8LaneBSaveConfig(t, a, "next", 1, false)
			a.previewPaused = true
			a.selectedFilter = "Live TV"
			a.homeSelectedID = first.Channels[0].EntryID()
			a.batchSelectMode = true
			a.setBatchSelected(a.homeSelectedID, true)
			a.batchMoveModalOpen = true
			a.batchMoveGroup = "destination"
			a.channelMenuOpenKey = "active-menu"

			closedForms := 0
			hooks := windowHooks{closeConfigForm: func() { closedForms++ }}
			if operation != "archive" {
				a.editCfgModalOpen, a.editCfgID = true, first.ID
				a.catModalOpen, a.catModalCfgID = true, first.ID
				a.channelModalOpen, a.channelModalCfgID = true, first.ID
				a.channelModalBusy = true
				a.editChModalOpen, a.editChCfgID = true, first.ID
				a.configsBatchDeleteOpen = true
				a.configsBatchDeleteIDs = []string{first.ID, next.ID}
				// A modal for a surviving config keeps its target when the active config changes.
				a.detailChModalOpen, a.detailChCfgID = true, next.ID
			}
			switch operation {
			case "single-delete":
				a.setWindowHooks(hooks)
				if err := a.deleteConfig(first.ID); err != nil {
					t.Fatal(err)
				}
			case "batch-delete":
				other := wave8LaneBSaveConfig(t, a, "other", 0, false)
				a.editChCfgID = other.ID
				callbacks := make(chan func(), 4)
				hooks.dispatch = func(fn func()) { callbacks <- fn }
				a.setWindowHooks(hooks)
				a.deleteListedConfigs([]string{first.ID, other.ID})
				wave8LaneBAwait(t, callbacks)()
			case "archive":
				if err := a.toggleArchiveConfig(first); err != nil {
					t.Fatal(err)
				}
			}

			if a.activeConfigID != next.ID || !a.findConfigByID(next.ID).Selected {
				t.Fatalf("replacement config = %q, want %q", a.activeConfigID, next.ID)
			}
			if a.previewPaused || a.selectedFilter != "" || a.homeSelectedID != "" ||
				a.batchSelectMode || len(a.batchSelected) != 0 || a.batchMoveModalOpen ||
				a.batchMoveGroup != "" || a.channelMenuOpenKey != "" {
				t.Errorf("stale channel view state after %s", operation)
			}
			if operation != "archive" {
				if a.editCfgModalOpen || a.catModalOpen || a.channelModalOpen || a.channelModalBusy ||
					a.editChModalOpen || a.configsBatchDeleteOpen || closedForms != 1 {
					t.Errorf("deleted config still owns an open modal after %s (form close calls = %d)", operation, closedForms)
				}
				if !a.detailChModalOpen || a.detailChCfgID != next.ID {
					t.Error("modal for surviving config was closed")
				}
			}
		})
	}
}

func TestWave8LaneBDeleteInactiveConfigClosesItsEditor(t *testing.T) {
	a := wave8LaneBStoreApp(t)
	active := wave8LaneBSaveConfig(t, a, "active", 1, true)
	inactive := wave8LaneBSaveConfig(t, a, "inactive", 1, false)
	a.openEditChannelModal(inactive.ID, inactive.Channels[0], false)
	a.batchSelectMode = true
	selected := active.Channels[0].EntryID()
	a.setBatchSelected(selected, true)

	if err := a.deleteConfig(inactive.ID); err != nil {
		t.Fatal(err)
	}
	if a.editChModalOpen || a.editChCfgID != "" {
		t.Error("deleted inactive config still owns the channel editor")
	}
	if a.activeConfigID != active.ID || !a.batchSelectMode || !a.batchSelected[selected] {
		t.Error("deleting an inactive config reset the active config's selection")
	}
}

func TestWave8LaneBSidebarConfigKeepsVisiblePageSelection(t *testing.T) {
	for _, tc := range []struct {
		name, startTab, wantTab string
		showChannel             bool
	}{
		{name: "configs", startTab: "configs", wantTab: "configs"},
		{name: "favorites", startTab: "favorites", wantTab: "favorites"},
		{name: "visible-channel", startTab: "configs", wantTab: "home", showChannel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			t.Cleanup(a.shutdown)
			a.settings.language = "简体中文"
			a.settings.showChannelTab = tc.showChannel
			a.settings.showConfigTab = true
			a.settings.showFavoriteTab = true
			a.settings.useBuiltinLogo = false
			a.activeTab, a.sidebarSel = tc.startTab, tc.startTab
			target := a.findConfigByID("cfg-1")
			var favoriteID string
			switch tc.startTab {
			case "configs":
				a.configsEditMode = true
				a.configsEditSelected[a.activeConfigID] = true
			case "favorites":
				a.batchSelectMode = true
				favoriteID = itemSelectionID(a.favoritesChannelsProjection().items[0], true)
				a.setBatchSelected(favoriteID, true)
			}
			originalConfig := a.activeConfigID
			sawHome := false
			tt := ui.NewTester(func(c *ui.Context) {
				a.view(c)
				sawHome = sawHome || a.activeTab == "home"
			}, fallbackWindowWidth, fallbackWindowHeight)
			if err := tt.Click(target.DisplayTitle()); err != nil {
				t.Fatal(err)
			}
			tt.Frame()
			if a.activeConfigID != target.ID || a.activeTab != tc.wantTab || sawHome != tc.showChannel {
				t.Errorf("click resulted in config %q, tab %q, rendered home = %v", a.activeConfigID, a.activeTab, sawHome)
			}
			if tc.wantTab == "configs" && (!a.configsEditMode || !a.configsEditSelected[originalConfig]) {
				t.Error("config edit selection was lost")
			}
			if tc.wantTab == "favorites" && (!a.batchSelectMode || !a.batchSelected[favoriteID]) {
				t.Error("favorites selection was lost")
			}
			if tc.showChannel && (a.configsEditMode || len(a.configsEditSelected) != 0) {
				t.Error("leaving the configs page did not clear its edit selection")
			}
		})
	}
}

func TestWave8LaneBLocalFileDialogOwnsSubmitAndParent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "local.m3u")
	if err := os.WriteFile(path, []byte("#EXTM3U\n#EXTINF:-1,Local Channel\nhttps://example.test/live.m3u8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	originalPicker := localPlaylistOpenDialog
	t.Cleanup(func() { localPlaylistOpenDialog = originalPicker })

	for _, tc := range []struct {
		name       string
		formWindow bool
		path       string
		pickerErr  error
		saveErr    bool
		wantError  string
	}{
		{name: "cancel", formWindow: true},
		{name: "picker-error-fallback", pickerErr: errors.New("picker unavailable"), wantError: "picker unavailable"},
		{name: "import-error", formWindow: true, path: path + ".missing", wantError: "导入本地文件失败"},
		{name: "save-error", formWindow: true, path: path, saveErr: true, wantError: "保存失败"},
		{name: "save-success", formWindow: true, path: path},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := wave8LaneBStoreApp(t)
			a.addModalOpen = true
			a.formTitle = "Imported Playlist"
			a.formEPGURL = "https://example.test/epg.xml"
			mainWin, formWin := new(mygo.Window), new(mygo.Window)
			callbacks := make(chan func(), 8)
			a.setWindowHooks(windowHooks{
				mainWin:        func() *mygo.Window { return mainWin },
				openConfigForm: func(string) {},
				dispatch:       func(fn func()) { callbacks <- fn },
			})
			wantParent := mainWin
			if tc.formWindow {
				registerWindowManager(a, &windowManager{app: a, configFormWin: formWin})
				wantParent = formWin
			}
			a.storeWriteClosed = tc.saveErr
			opened := make(chan mygo.OpenDialogOptions, 8)
			localPlaylistOpenDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
				opened <- opts
				if tc.path == "" {
					return nil, tc.pickerErr
				}
				return []string{tc.path}, nil
			}

			a.importLocalFileDialogAsync(true)
			opts := wave8LaneBAwait(t, opened)
			if opts.Parent != wantParent {
				t.Error("unexpected file dialog parent")
			}
			seq, submitting := a.addLinkProbeOwner()
			if !submitting || !a.addModalBusy {
				t.Error("file picker did not claim the Add Config submit slot")
			}

			duplicates := make(chan struct{}, 8)
			localPlaylistOpenDialog = func(mygo.OpenDialogOptions) ([]string, error) {
				duplicates <- struct{}{}
				return nil, nil
			}
			a.importLocalFileDialogAsync(true)
			if gotSeq, stillSubmitting := a.addLinkProbeOwner(); gotSeq != seq || !stillSubmitting {
				t.Error("duplicate request changed submit ownership")
			}
			wave8LaneBAwait(t, callbacks)()
			if tc.name == "save-success" {
				if _, submitting := a.addLinkProbeOwner(); !a.addModalBusy || !submitting {
					t.Error("submit slot was released before SQLite completion")
				}
				a.importLocalFileDialogAsync(true)
				wave8LaneBAwait(t, callbacks)()
				if a.addModalOpen || len(a.configs) != 1 || a.configs[0].Title != "Imported Playlist" ||
					a.configs[0].EPGURL != "https://example.test/epg.xml" {
					t.Fatalf("unexpected imported result (form open = %v, configs = %v)", a.addModalOpen, a.configs)
				}
			} else if !a.addModalOpen || len(a.configs) != 0 {
				t.Error("cancel or failure changed the config list or closed the form")
			}
			if _, submitting := a.addLinkProbeOwner(); submitting || a.addModalBusy {
				t.Error("submit slot was not released")
			}
			if (tc.wantError == "" && a.formError != "") || !strings.Contains(a.formError, tc.wantError) {
				t.Errorf("form error = %q, want %q", a.formError, tc.wantError)
			}
			select {
			case <-duplicates:
				t.Error("a second click opened another picker during the submit")
			default:
			}
		})
	}
}

func TestWave8LaneBBatchDeleteReconcilesSelection(t *testing.T) {
	for _, changeSelection := range []bool{false, true} {
		name := "unchanged"
		if changeSelection {
			name = "changed-before-publication"
		}
		t.Run(name, func(t *testing.T) {
			a := wave8LaneBStoreApp(t)
			cfg := wave8LaneBSaveConfig(t, a, "channels", 2, true)
			deletedID, keptID := cfg.Channels[0].EntryID(), cfg.Channels[1].EntryID()
			callbacks := make(chan func(), 8)
			a.setWindowHooks(windowHooks{dispatch: func(fn func()) { callbacks <- fn }})
			a.batchSelectMode = true
			a.setBatchSelected(deletedID, true)
			extra := a.pagesExtra()
			extra.batchDeleteConfirmOpen = true
			extra.batchDeleteCfgID = cfg.ID
			extra.batchDeleteIDs = []string{deletedID}
			extra.batchDeleteCount = 1

			tt := ui.NewTester(a.renderChannelsPage, 760, 590)
			if err := tt.Click("确认删除"); err != nil {
				t.Fatal(err)
			}
			if changeSelection {
				a.setBatchSelected(keptID, true)
			}
			rev := a.batchSelectionRev
			wave8LaneBAwait(t, callbacks)()
			tt.Frame()
			if a.batchSelected[deletedID] || a.batchSelected[keptID] != changeSelection ||
				a.batchSelectionRev <= rev {
				t.Fatalf("selection after delete = %v, rev = %d (was %d), channels = %d, notices = %+v",
					a.batchSelected, a.batchSelectionRev, rev, len(cfg.Channels), a.pendingToasts)
			}
			if channels := a.activeConfig().Channels; len(channels) != 1 || channels[0].EntryID() != keptID {
				t.Fatalf("channels after delete = %v", channels)
			}
		})
	}
}

func TestWave8LaneBMarqueeReleaseDoesNotConsumeNextActivation(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  ui.Key
	}{
		{name: "on-card"},
		{name: "blank-then-enter", key: ui.KeyEnter},
		{name: "blank-then-space", key: ui.KeySpace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := wave8LaneBStoreApp(t)
			cfg := wave8LaneBSaveConfig(t, a, "grid", 1, true)
			a.settings.listStyle = "卡片"
			a.batchSelectMode = true
			eid := cfg.Channels[0].EntryID()
			label := "播放 " + cfg.Channels[0].Name()
			tt := ui.NewTester(a.renderChannelsPage, 760, 590)
			btn, found := tt.Find(label)
			if !found {
				t.Fatalf("missing card button %q", label)
			}
			x, y := btn.X+btn.W/2, btn.Y+btn.H/2
			tt.Move(x, y)
			tt.Press(x, y)
			endY := y + 16
			if tc.key != 0 {
				card := marqueeRegistryForInput(a.pagesExtra(), "home")[eid].card
				endY = card.Y + card.H + 32
			}
			tt.Move(x+12, endY)
			tt.Release(x+12, endY)
			if !a.batchSelected[eid] {
				t.Fatal("marquee release toggled the selected card off")
			}
			if a.pagesExtra().marqueeClickSuppress {
				t.Error("marquee suppression leaked after the release frame")
			}
			if tc.key != 0 {
				tt.Key(0, tc.key)
			} else {
				tt.ClickAt(x, y)
			}
			if a.batchSelected[eid] {
				t.Fatal("the activation after marquee release did not toggle the card")
			}
		})
	}
}
