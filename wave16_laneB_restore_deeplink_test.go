package main

import (
	"sync"
	"testing"
	"time"

	"binggantv/internal/browser"
	"binggantv/internal/model"
	"binggantv/internal/store"
)

func wave16LaneBReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for asynchronous operation")
		var zero T
		return zero
	}
}

func TestWave16LaneBStoreMutationWaitsForRestore(t *testing.T) {
	for _, bumpEpoch := range []bool{false, true} {
		name := "same epoch"
		if bumpEpoch {
			name = "stale epoch"
		}
		t.Run(name, func(t *testing.T) {
			st := openMemoryStore(t)
			a := newAppWithStore(st)
			t.Cleanup(a.shutdown)
			jobs := make(chan func(), 1)
			a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
			started := make(chan struct{})
			completed := false
			a.storeRestoreMu.Lock()
			a.runStoreMutation(func(db *store.Store) func() {
				close(started)
				err := db.SaveConfig(&model.Config{ID: "mutation", Type: model.ConfigTypeBlank})
				return func() {
					completed = true
					if err != nil {
						t.Error(err)
					}
				}
			})
			select {
			case <-started:
				t.Error("mutation ran while restore held the write lock")
			case <-time.After(30 * time.Millisecond):
			}
			if bumpEpoch {
				a.storeEpoch.Add(1)
			}
			a.storeRestoreMu.Unlock()

			if bumpEpoch {
				if !a.waitStoreWrites(5 * time.Second) {
					t.Fatal("discarded mutation did not leave the shutdown write barrier")
				}
				select {
				case <-started:
					t.Error("stale mutation ran after restore")
					wave16LaneBReceive(t, jobs)()
				default:
				}
			} else {
				wave16LaneBReceive(t, jobs)()
			}
			configs, err := st.ListConfigSummaries()
			if err != nil {
				t.Fatal(err)
			}
			wantCount := 1
			if bumpEpoch {
				wantCount = 0
			}
			if completed != !bumpEpoch || len(configs) != wantCount {
				t.Errorf("completion = %t, config count = %d, epoch changed = %t", completed, len(configs), bumpEpoch)
			}
		})
	}
}

func TestWave16LaneBStoreMutationDropsQueuedCompletionAfterRestore(t *testing.T) {
	st := openMemoryStore(t)
	raw, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	jobs := make(chan func(), 1)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	type writeResult struct {
		heldRestoreReadLock bool
		err                 error
	}
	wrote := make(chan writeResult, 1)
	completed := false
	a.runStoreMutation(func(db *store.Store) func() {
		exclusive := a.storeRestoreMu.TryLock()
		if exclusive {
			a.storeRestoreMu.Unlock()
		}
		wrote <- writeResult{!exclusive, db.SaveConfig(&model.Config{ID: "mutation", Type: model.ConfigTypeBlank})}
		return func() { completed = true }
	})
	if result := wave16LaneBReceive(t, wrote); result.err != nil || !result.heldRestoreReadLock {
		t.Errorf("mutation write result = %+v, want successful write under the restore read lock", result)
	}
	complete := wave16LaneBReceive(t, jobs)
	if _, err := a.restoreBackup(st, raw, store.BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	complete()
	configs, err := st.ListConfigSummaries()
	if err != nil || len(configs) != 0 || completed {
		t.Errorf("restore left configs %v or ran stale completion %t, error = %v", configs, completed, err)
	}
}

func TestWave16LaneBRestoreReconcilesSplitSlotsBeforeSettings(t *testing.T) {
	for _, mode := range []store.BackupRestoreMode{store.BackupRestoreReplace, store.BackupRestoreMerge} {
		t.Run(string(mode), func(t *testing.T) {
			st := openMemoryStore(t)
			kept := &model.Config{ID: "kept", Type: model.ConfigTypeBlank}
			gone := &model.Config{ID: "gone", Type: model.ConfigTypeBlank}
			for _, cfg := range []*model.Config{kept, gone} {
				if err := st.SaveConfig(cfg); err != nil {
					t.Fatal(err)
				}
			}
			a := newAppWithStore(st)
			t.Cleanup(a.shutdown)
			s := a.splitState()
			s.seeded = true
			var canceled [3]bool
			for i, id := range []string{kept.ID, gone.ID, ""} {
				ch := model.Channel{model.KeyName: "Tile", model.KeyURL: "https://example.test/tile.m3u8"}
				a.setSplitSlotChannel(&s.slots[i], id, ch, 0)
				s.slots[i].loading = true
				s.slots[i].cancel = func() { canceled[i] = true }
			}
			// The replace backup reuses "kept". All old tiles, including that ID
			// and Quick Play without a config ID, must stop before decoder changes.
			if mode == store.BackupRestoreReplace {
				a.settings.hardwareDecode = !a.settings.hardwareDecode
			}
			previous := splitSlotPlaybackFn
			t.Cleanup(func() { splitSlotPlaybackFn = previous })
			var restarted []int
			splitSlotPlaybackFn = func(_ *app, idx int, _ model.Channel) { restarted = append(restarted, idx) }
			// A delete committed before restore can still have a pending UI completion.
			if err := st.DeleteConfig(gone.ID); err != nil {
				t.Fatal(err)
			}
			raw, err := st.ExportBackup()
			if err != nil {
				t.Fatal(err)
			}
			summary, err := a.restoreBackup(st, raw, mode)
			if err != nil {
				t.Fatal(err)
			}
			a.applyRestoredBackupState(mode, summary)

			if !a.splitWindowOpen() || len(restarted) != 0 {
				t.Errorf("split window open = %t, restarted slots = %v", a.splitWindowOpen(), restarted)
			}
			for i, wasCanceled := range canceled {
				wantClosed := mode == store.BackupRestoreReplace || i == 1
				slot := &s.slots[i]
				if wasCanceled != wantClosed || (slot.channel == nil) != wantClosed || slot.loading == wantClosed {
					t.Errorf("slot %d canceled = %t, has channel = %t, loading = %t, want closed = %t",
						i, wasCanceled, slot.channel != nil, slot.loading, wantClosed)
				}
			}
		})
	}
}

func TestWave16LaneBRestoreRetiresBrowserConfigCreation(t *testing.T) {
	st := openMemoryStore(t)
	raw, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	jobs := make(chan func(), 2)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	a.testBeforeStoreWrite = func() { close(started); <-release }
	for _, path := range []string{"first", "queued"} {
		if err := a.browserAddStreamToConfig(browser.SniffedStream{URL: "https://example.test/" + path + ".m3u8"}); err != nil {
			t.Fatal(err)
		}
	}
	wave16LaneBReceive(t, started)
	if !a.browserCreatingConfig || len(a.browserPendingAdds) != 1 {
		t.Fatal("browser config creation and its queued add were not in flight")
	}
	summary, err := a.restoreBackup(st, raw, store.BackupRestoreReplace)
	if err != nil {
		t.Fatal(err)
	}
	a.applyRestoredBackupState(store.BackupRestoreReplace, summary)
	unblock()
	wave16LaneBReceive(t, jobs)()

	if a.browserCreatingConfig || a.browserPendingAdds != nil {
		t.Fatal("restore left the Browser Sniffer blocked on a discarded config creation")
	}
	a.testBeforeStoreWrite = nil
	const url = "https://example.test/retry.m3u8"
	if err := a.browserAddStreamToConfig(browser.SniffedStream{URL: url}); err != nil {
		t.Fatal(err)
	}
	wave16LaneBReceive(t, jobs)()
	if len(a.configs) != 1 || len(a.configs[0].Channels) != 1 || a.configs[0].Channels[0].URL() != url {
		t.Errorf("restored browser added the wrong channels: %v", a.configs)
	}
}

func TestWave16LaneBRestoreReleasesBookmarkWrite(t *testing.T) {
	st := openMemoryStore(t)
	raw, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	jobs := make(chan func(), 2)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	browserState := &browserWindowState{}
	browserStates.Store(a, browserState)
	a.runBrowserBookmarkMutation(browserState, "write failed", "write complete", func(db *store.Store) error {
		_, err := db.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://example.test/old"})
		return err
	})
	complete := wave16LaneBReceive(t, jobs)
	summary, err := a.restoreBackup(st, raw, store.BackupRestoreReplace)
	if err != nil {
		t.Fatal(err)
	}
	a.applyRestoredBackupState(store.BackupRestoreReplace, summary)
	complete()
	wave16LaneBReceive(t, jobs)()
	if browserState.bookmarkWriting || !browserState.bookmarksLoaded || len(browserState.bookmarks) != 0 {
		t.Error("browser did not release the stale write and load the restored bookmarks")
	}
}

func TestWave16LaneBDeepLinkIgnoredDuringShutdown(t *testing.T) {
	a := newApp()
	a.shutdown()
	a.handleDeepLink("aptv://add?url=https://example.test/list.m3u")
	a.handleDeepLink("aptv://play?url=https://example.test/live.m3u8")
	if a.addModalOpen || a.player.sessionActive {
		t.Errorf("deep link opened UI during shutdown: add form = %t, player = %t", a.addModalOpen, a.player.sessionActive)
	}
}

func TestWave16LaneBDeepLinkLocalizesPlaybackLabels(t *testing.T) {
	for _, tc := range []struct{ language, name, group string }{
		{"English", "Deep Link Playback", "Quick Play"},
		{"日本語", "Deep Link Playback", "クイック再生"},
	} {
		t.Run(tc.language, func(t *testing.T) {
			a := newApp()
			t.Cleanup(a.shutdown)
			a.settings.language = tc.language
			a.handleDeepLink("aptv://play?url=https://example.test/live.m3u8")
			ch := a.player.channel
			if ch.Name() != tc.name || ch[model.KeyGroupTitle] != tc.group {
				t.Errorf("playback name = %q, group = %q, want %q and %q", ch.Name(), ch[model.KeyGroupTitle], tc.name, tc.group)
			}
		})
	}
}

func TestWave16LaneBDeepLinkRetiresModalState(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)
	a.activeTab, a.settings.showConfigTab = "home", false
	a.editCfgModalOpen, a.editChModalOpen = true, true
	editChannelGen, editConfigGen := a.bumpEditChannelModalGen(), a.addModalGen
	if !a.beginModalWrite(modalWriteEditChannel, editChannelGen) || !a.beginModalWrite(modalWriteEditConfig, editConfigGen) {
		t.Fatal("could not seed modal writes")
	}
	t.Cleanup(func() {
		a.clearModalWrites(modalWriteEditChannel)
		a.clearModalWrites(modalWriteEditConfig)
	})
	a.snapshotFavoriteForEdit(a.favorites[0].Key)
	a.deleteConfirmOpen = true
	a.deleteConfirmTarget, a.deleteConfirmCfgTitle = configDeleteTarget{id: "old"}, "Old"
	a.configsBatchDeleteOpen = true
	a.configsBatchDeleteIDs = []string{"old"}
	a.configsBatchDeleteTargets = []configDeleteTarget{{id: "old"}}
	a.catModalOpen, a.batchMoveModalOpen = true, true
	a.catRenameOrig, a.catRenameNew, a.catModalError, a.batchMoveGroup = "Old", "New", "Error", "Group"
	extra := a.pagesExtra()
	extra.catDeleteConfirmName = "Old"
	extra.batchDeleteConfirmOpen, extra.batchDeleteFav = true, true
	extra.batchDeleteCfgID, extra.batchDeleteIDs, extra.batchDeleteCount = "old", []string{"channel"}, 1

	a.handleDeepLink("aptv://add?url=https://example.test/list.m3u")
	if !a.addModalOpen || a.formURL != "https://example.test/list.m3u" || a.activeTab != "home" {
		t.Errorf("prefilled form open = %t, URL = %q, active tab = %q", a.addModalOpen, a.formURL, a.activeTab)
	}
	if a.editCfgModalOpen || a.editChModalOpen || a.editChannelModalGen() == editChannelGen ||
		a.modalWriteInFlight(modalWriteEditChannel, editChannelGen) || a.modalWriteInFlight(modalWriteEditConfig, editConfigGen) {
		t.Error("deep link kept ownership of a former editor")
	}
	if _, ok := a.favoriteEditSnapshot(); ok {
		t.Error("deep link kept the old favorite edit snapshot")
	}
	if a.deleteConfirmOpen || a.deleteConfirmTarget != (configDeleteTarget{}) || a.deleteConfirmCfgTitle != "" ||
		a.configsBatchDeleteOpen || a.configsBatchDeleteIDs != nil || a.configsBatchDeleteTargets != nil {
		t.Error("deep link kept config delete targets")
	}
	if a.catModalOpen || a.batchMoveModalOpen || a.catRenameOrig != "" || a.catRenameNew != "" ||
		a.catModalError != "" || a.batchMoveGroup != "" || extra.catDeleteConfirmName != "" {
		t.Error("deep link kept a category rename/delete or batch move draft")
	}
	if extra.batchDeleteConfirmOpen || extra.batchDeleteFav || extra.batchDeleteCfgID != "" || extra.batchDeleteIDs != nil ||
		extra.batchDeleteCount != 0 {
		t.Error("deep link kept channel batch-delete confirmation state")
	}

	a.settings.showConfigTab = true
	a.handleDeepLink("aptv://add?url=https://example.test/second.m3u")
	if a.activeTab != "configs" {
		t.Errorf("active tab = %q, want visible Configs tab", a.activeTab)
	}
}
