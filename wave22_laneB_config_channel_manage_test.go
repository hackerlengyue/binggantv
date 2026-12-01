package main

import (
	"maps"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
)

func newWave22LaneBApp(t *testing.T, configType model.ConfigType) (*app, *model.Config) {
	t.Helper()
	st := openMemoryStore(t)
	cfg := &model.Config{
		ID:       "target",
		Title:    "Original playlist",
		Type:     configType,
		Selected: true,
		Channels: []model.Channel{
			{model.KeyName: "First", model.KeyURL: "https://example.test/first", model.KeyGroupTitle: "News"},
			{model.KeyName: "Second", model.KeyURL: "https://example.test/second", model.KeyGroupTitle: "Sports"},
		},
	}
	if configType == model.ConfigTypeStalker {
		cfg.RemoteURL, cfg.Password = "https://original.example.test", "00:1A:79:00:00:01"
		cfg.Channels[0][model.KeyStalkerCmd] = "ffmpeg http://localhost/ch/1"
		cfg.Channels[0][model.KeyStalkerPortal] = cfg.RemoteURL
		cfg.Channels[0][model.KeyStalkerMAC] = cfg.Password
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for _, ch := range cfg.Channels {
		if _, err := st.ToggleFavorite(ch); err != nil {
			t.Fatal(err)
		}
	}
	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	a.settings.language = "English"
	if !a.ensureConfigChannelsLoaded(cfg.ID) {
		t.Fatal("could not load fixture config")
	}
	a.selectedFilter = "News"
	a.favSelectedID = a.favorites[0].Key
	return a, a.findConfigByID(cfg.ID)
}

type wave22LaneBCatalog struct {
	storedConfigs, liveConfigs      []*model.Config
	storedFavorites, liveFavorites  []model.Favorite
	configRevs                      map[string]uint64
	channelsLoaded, favoriteKeys    map[string]bool
	favoritesRev, selectionEpoch    uint64
	activeConfig, filter, favSelect string
}

func captureWave22LaneBCatalog(t *testing.T, a *app) wave22LaneBCatalog {
	t.Helper()
	configs, err := a.store.ListConfigs()
	if err != nil {
		t.Fatal(err)
	}
	favorites, err := a.store.ListFavorites()
	if err != nil {
		t.Fatal(err)
	}
	liveConfigs := make([]*model.Config, len(a.configs))
	for i, cfg := range a.configs {
		liveConfigs[i] = cloneConfig(cfg)
	}
	liveFavorites := slices.Clone(a.favorites)
	for i := range liveFavorites {
		liveFavorites[i].Channel = liveFavorites[i].Channel.Clone()
	}
	return wave22LaneBCatalog{
		storedConfigs:   configs,
		liveConfigs:     liveConfigs,
		storedFavorites: favorites,
		liveFavorites:   liveFavorites,
		configRevs:      maps.Clone(a.configRevs),
		channelsLoaded:  maps.Clone(a.channelsLoaded),
		favoriteKeys:    maps.Clone(a.favoriteKeys),
		favoritesRev:    a.favoritesRev,
		selectionEpoch:  a.selectionEpoch,
		activeConfig:    a.activeConfigID,
		filter:          a.selectedFilter,
		favSelect:       a.favSelectedID,
	}
}

func (before wave22LaneBCatalog) checkUnchanged(t *testing.T, a *app) {
	t.Helper()
	after := captureWave22LaneBCatalog(t, a)
	if !reflect.DeepEqual(after.storedConfigs, before.storedConfigs) ||
		!reflect.DeepEqual(after.storedFavorites, before.storedFavorites) {
		t.Error("rejected write changed persisted configs or favorites")
	}
	if !reflect.DeepEqual(after.liveConfigs, before.liveConfigs) ||
		!reflect.DeepEqual(after.liveFavorites, before.liveFavorites) ||
		!reflect.DeepEqual(after.configRevs, before.configRevs) ||
		!reflect.DeepEqual(after.channelsLoaded, before.channelsLoaded) ||
		!reflect.DeepEqual(after.favoriteKeys, before.favoriteKeys) ||
		after.favoritesRev != before.favoritesRev || after.selectionEpoch != before.selectionEpoch ||
		after.activeConfig != before.activeConfig || after.filter != before.filter || after.favSelect != before.favSelect {
		t.Error("rejected write changed the live catalog or selection")
	}
}

func waitForWave22LaneBRestoreRead(t *testing.T, worker string, jobs <-chan func()) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	stack := make([]byte, 32<<10)
	for {
		n := runtime.Stack(stack, true)
		if n == len(stack) {
			stack = make([]byte, len(stack)*2)
			continue
		}
		// Wait for the worker to reach RLock. A channel alone cannot distinguish
		// a worker blocked on the lock from one that has yet to run.
		for _, goroutine := range strings.Split(string(stack[:n]), "\n\n") {
			if strings.Contains(goroutine, "sync.(*RWMutex).RLock(") &&
				strings.Contains(goroutine, ".(*app)."+worker+".func") {
				return
			}
		}
		select {
		case <-jobs:
			t.Fatal("worker completed while restore held the write lock")
		case <-deadline.C:
			t.Fatalf("%s never reached the restore read lock", worker)
		case <-tick.C:
		}
	}
}

func TestWave22LaneBPrepareWorkersRejectRestoredEpoch(t *testing.T) {
	for _, worker := range []string{"submitMergeConfigAsync", "submitBatchChannelsAsync"} {
		t.Run(worker, func(t *testing.T) {
			a, cfg := newWave22LaneBApp(t, model.ConfigTypeBlank)
			jobs := make(chan func(), 4)
			a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})

			const title = "Merged playlist draft"
			const batch = "Batch,https://example.test/batch\n"
			submit := a.submitMergeConfigAsync
			if worker == "submitMergeConfigAsync" {
				a.openAddConfigModal(3)
				a.formTitle, a.mergeSelectedIDs = title, []string{cfg.ID}
			} else {
				submit = a.submitBatchChannelsAsync
				a.openAddChannelModalTab(cfg.ID, 1)
				a.chFormBatchText = batch
			}

			before := captureWave22LaneBCatalog(t, a)
			func() {
				a.storeRestoreMu.Lock()
				defer a.storeRestoreMu.Unlock()
				submit()
				waitForWave22LaneBRestoreRead(t, worker, jobs)
				// A restore can leave all relevant row revisions unchanged.
				a.storeEpoch.Add(1)
			}()

			select {
			case complete := <-jobs:
				complete()
			case <-time.After(5 * time.Second):
				t.Fatal("no completion after unlocking restore")
			}
			wave19LaneBCheckStoreReleased(t, a)
			select {
			case <-jobs:
				t.Fatal("obsolete prepare queued a save")
			default:
			}
			before.checkUnchanged(t, a)
			if worker == "submitMergeConfigAsync" {
				_, submitting := a.addLinkProbeOwner()
				const wantError = "The selected sources changed, were archived or deleted during aggregation; retry"
				if !a.addModalOpen || a.addModalBusy || submitting || a.formError != wantError ||
					a.formTitle != title || !slices.Equal(a.mergeSelectedIDs, []string{cfg.ID}) {
					t.Errorf("epoch conflict did not leave the merge draft ready to retry: error=%q busy=%v", a.formError, a.addModalBusy)
				}
			} else {
				const wantError = "Target config changed or was deleted while saving; retry"
				if !a.channelModalOpen || a.channelModalBusy || a.addChannelModalWriteInFlight() ||
					a.channelFormError != wantError || a.channelModalCfgID != cfg.ID || a.chFormBatchText != batch {
					t.Errorf("epoch conflict did not leave the batch draft ready to retry: error=%q busy=%v", a.channelFormError, a.channelModalBusy)
				}
			}
		})
	}
}

func TestWave22LaneBSynchronousModalWriteRefusals(t *testing.T) {
	const draftName = "Updated name"
	const draftURL = "https://updated.example.test/live"
	const draftGroup = "Updated group"
	for _, action := range []string{"Stalker connection", "add channel", "edit favorite", "edit config channel"} {
		for _, state := range []string{"restoring", "shutting down", "writes closed"} {
			t.Run(action+"/"+state, func(t *testing.T) {
				configType := model.ConfigTypeBlank
				if action == "Stalker connection" {
					configType = model.ConfigTypeStalker
				}
				a, cfg := newWave22LaneBApp(t, configType)
				var submit func()
				var open *bool
				var formError *string
				var draft func() []string
				switch action {
				case "Stalker connection":
					a.openEditConfigModal(cfg)
					a.editCfgTitle, a.editCfgURL, a.editCfgPassword = draftName, draftURL, "00:1A:79:00:00:02"
					submit, open, formError = a.saveEditedConfig, &a.editCfgModalOpen, &a.editCfgError
					draft = func() []string { return []string{a.editCfgID, a.editCfgTitle, a.editCfgURL, a.editCfgPassword} }
				case "add channel":
					a.openAddChannelModal(cfg.ID)
					a.chFormName, a.chFormURL, a.chFormGroup = draftName, draftURL, draftGroup
					submit, open, formError = a.submitSingleChannel, &a.channelModalOpen, &a.channelFormError
					draft = func() []string { return []string{a.channelModalCfgID, a.chFormName, a.chFormURL, a.chFormGroup} }
				default:
					if action == "edit favorite" {
						a.openEditChannelModal("", a.favorites[0].Channel, true)
					} else {
						a.openEditChannelModal(cfg.ID, cfg.Channels[0], false)
					}
					a.editChName, a.editChURL, a.editChGroup = draftName, draftURL, draftGroup
					submit, open, formError = a.saveEditedChannel, &a.editChModalOpen, &a.editChError
					draft = func() []string {
						return []string{a.editChCfgID, a.editChOrigKey, a.editChName, a.editChURL, a.editChGroup}
					}
				}
				before, beforeDraft := captureWave22LaneBCatalog(t, a), draft()
				wave19LaneBSubmit(t, a, state, submit)
				wave19LaneBCheckStoreReleased(t, a)
				before.checkUnchanged(t, a)
				wantError := "The app is quitting"
				if state == "restoring" {
					wantError = "Failed to save: Importing..."
				}
				if !*open || *formError != wantError || !slices.Equal(draft(), beforeDraft) {
					t.Errorf("refusal changed the modal draft: open=%v error=%q draft=%q", *open, *formError, draft())
				}
			})
		}
	}
}

func TestWave22LaneBFavoriteFusionLocalURLs(t *testing.T) {
	const video = "file:///media/original-video.mp4"
	const audio = "file:///media/original-audio.aac"
	for _, path := range []string{"unchanged", "new video path", "new audio path"} {
		t.Run(path, func(t *testing.T) {
			st := openMemoryStore(t)
			ch := model.Channel{
				model.KeyName: "Original name", model.KeyGroupTitle: "Original group",
				model.KeyURL: video, model.KeyIsFusion: "1", model.KeyFusionVideo: video, model.KeyFusionAudio: audio,
				model.KeyVideoDelay: "10", model.KeyAudioDelay: "20",
			}
			if _, err := st.ToggleFavorite(ch); err != nil {
				t.Fatal(err)
			}
			a := newAppWithStore(st)
			t.Cleanup(a.shutdown)
			a.settings.language = "English"
			a.openEditChannelModal("", a.favorites[0].Channel, true)
			const name, group = "Updated name", "Updated group"
			a.editChName, a.editChGroup = name, group
			a.editChVideoDelay, a.editChAudioDelay = "-125", "350"
			switch path {
			case "new video path":
				a.editChFusionVideo = "file:///media/replacement.mp4"
			case "new audio path":
				a.editChFusionAudio = "file:///media/replacement.aac"
			}
			before := captureWave22LaneBCatalog(t, a)
			view := ui.NewTester(a.renderEditChannelModal, 900, 680)
			button, found := view.AccessByRole(ui.RoleButton, "Save Changes")
			if !found || button.Disabled != (path != "unchanged") {
				t.Fatalf("Save Changes: found=%v disabled=%v for %s", found, button.Disabled, path)
			}
			if path != "unchanged" {
				// The save handler also covers keyboard submission.
				a.saveEditedChannel()
				before.checkUnchanged(t, a)
				if !a.editChModalOpen || a.editChError != "Enter valid video and audio stream URLs" {
					t.Errorf("new local path was not rejected: open=%v error=%q", a.editChModalOpen, a.editChError)
				}
				return
			}
			if err := view.Click("Save Changes"); err != nil {
				t.Fatal(err)
			}
			stored, err := st.ListFavorites()
			if err != nil {
				t.Fatal(err)
			}
			if a.editChModalOpen || a.editChError != "" || len(stored) != 1 || !reflect.DeepEqual(stored, a.favorites) {
				t.Fatalf("save did not publish the favorite and close the form: open=%v error=%q stored=%v", a.editChModalOpen, a.editChError, stored)
			}
			got := stored[0].Channel
			if got.Name() != name || got.Group() != group || got.URL() != video ||
				got[model.KeyFusionVideo] != video || got[model.KeyFusionAudio] != audio ||
				got[model.KeyVideoDelay] != "-125" || got[model.KeyAudioDelay] != "350" {
				t.Errorf("saved favorite has incorrect fields: %+v", got)
			}
		})
	}
}

func TestWave22LaneBChannelManagerWriteRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, restoreNotice string
		submit              func(*testing.T, *app, *model.Config)
	}{
		{"favorite order", "Failed to save favorite order: Importing...", func(_ *testing.T, a *app, _ *model.Config) {
			a.moveFavoriteOrder(a.favorites[0].Key, 1)
		}},
		{"channel order", "Failed to reorder channels: Importing...", func(t *testing.T, a *app, cfg *model.Config) {
			if a.reorderListedChannels(cfg.ID, cfg.Channels, []int{0}, len(cfg.Channels)) {
				t.Error("reorder reported a change despite store refusal")
			}
		}},
		{"toggle category", "Failed to update category visibility: Importing...", func(_ *testing.T, a *app, cfg *model.Config) {
			a.toggleBanCategory(cfg, "News")
		}},
		{"hide all categories", "Failed to update category visibility: Importing...", func(_ *testing.T, a *app, cfg *model.Config) {
			a.setAllCategoriesBanned(cfg, true)
		}},
	} {
		for _, state := range []string{"restoring", "shutting down", "writes closed"} {
			t.Run(tc.name+"/"+state, func(t *testing.T) {
				a, cfg := newWave22LaneBApp(t, model.ConfigTypeBlank)
				before := captureWave22LaneBCatalog(t, a)
				invalidations := 0
				a.setWindowHooks(windowHooks{invalidateAll: func() { invalidations++ }})
				wave19LaneBSubmit(t, a, state, func() { tc.submit(t, a, cfg) })
				wave19LaneBCheckStoreReleased(t, a)
				before.checkUnchanged(t, a)

				wantNotice := "The app is quitting"
				if state == "restoring" {
					wantNotice = tc.restoreNotice
				}
				if len(a.pendingToasts) != 1 || a.pendingToasts[0].Title != wantNotice || a.pendingToasts[0].Type != "error" {
					t.Errorf("wanted one error notice %q, got %v", wantNotice, a.pendingToasts)
				}
				if invalidations != 0 {
					t.Errorf("refused mutation invalidated other windows %d times", invalidations)
				}
			})
		}
	}
}
