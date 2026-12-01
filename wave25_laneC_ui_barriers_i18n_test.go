package main

import (
	"database/sql"
	"errors"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"binggantv/internal/browser"
	"binggantv/internal/model"
	"binggantv/internal/store"
)

func wave25LaneCApp(t *testing.T, configs ...*model.Config) *app {
	t.Helper()
	st := openMemoryStore(t)
	for _, cfg := range configs {
		save := st.SaveConfig
		if cfg.Selected {
			save = st.SaveAndSelectConfig
		}
		if err := save(cfg); err != nil {
			t.Fatal(err)
		}
	}
	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	a.settings.language = "English"
	return a
}

// Arm the existing write hook so the restore writer arrives after admission.
// TryRLock turns false as soon as the writer queues behind the admitted reader.
func wave25LaneCQueueRestore(t *testing.T, a *app) func() {
	t.Helper()
	acquired, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	started := false
	a.testBeforeStoreWrite = func() {
		if a.storeRestoreMu.TryLock() {
			a.storeRestoreMu.Unlock()
			t.Fatal("store write hook ran outside the restore read lock")
		}
		started = true
		go func() {
			a.storeRestoreMu.Lock()
			close(acquired)
			<-release
			a.storeRestoreMu.Unlock()
			close(done)
		}()
		deadline := time.Now().Add(5 * time.Second)
		for a.storeRestoreMu.TryRLock() {
			a.storeRestoreMu.RUnlock()
			if time.Now().After(deadline) {
				t.Fatal("restore writer did not queue")
			}
			runtime.Gosched()
		}
		select {
		case <-acquired:
			t.Fatal("restore acquired the lock before the UI write completed")
		default:
		}
	}
	finish := sync.OnceFunc(func() {
		if started {
			close(release)
			wave16LaneBReceive(t, done)
		}
	})
	t.Cleanup(finish)
	return func() {
		t.Helper()
		if !started {
			t.Fatal("store write hook was not reached")
		}
		finish()
	}
}

func TestWave25LaneCConfigDeleteHydratesReplacementWithQueuedRestore(t *testing.T) {
	const replacementURL = "https://example.test/replacement.m3u8"
	a := wave25LaneCApp(t,
		&model.Config{ID: "active", Type: model.ConfigTypeBlank, Selected: true},
		&model.Config{ID: "replacement", Type: model.ConfigTypeBlank, Channels: []model.Channel{
			{model.KeyName: "Replacement", model.KeyURL: replacementURL},
		}},
	)
	replacement := a.findConfigByID("replacement")
	if replacement == nil || a.channelsLoaded[replacement.ID] || len(replacement.Channels) != 0 || replacement.ChannelCount != 1 {
		t.Fatal("replacement must start as a lazy summary")
	}
	a.requestDeleteConfig(a.findConfigByID("active"))
	finishRestore := wave25LaneCQueueRestore(t, a)
	if err := a.confirmConfigDelete(a.deleteConfirmTarget); err != nil {
		t.Fatal(err)
	}
	if a.activeConfigID != replacement.ID || !replacement.Selected || !a.channelsLoaded[replacement.ID] ||
		len(replacement.Channels) != 1 || replacement.Channels[0].URL() != replacementURL {
		t.Errorf("replacement was not hydrated during deletion: active=%q loaded=%t channels=%v",
			a.activeConfigID, a.channelsLoaded[replacement.ID], replacement.Channels)
	}
	finishRestore()
	if _, err := a.store.GetConfig("active"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("deleted config lookup returned %v", err)
	}
	stored, err := a.store.GetConfig(replacement.ID)
	if err != nil || !stored.Selected || len(a.configs) != 1 || a.deleteConfirmOpen {
		t.Errorf("deletion did not reconcile the stored selection and close the confirmation: stored=%+v err=%v", stored, err)
	}
	wave19LaneBCheckStoreReleased(t, a)
}

func TestWave25LaneCConfigEditHydratesWithQueuedRestore(t *testing.T) {
	for _, mode := range []string{"live EPG", "headless refresh"} {
		t.Run(mode, func(t *testing.T) {
			const liveURL = "https://example.test/member.m3u8"
			ch := model.Channel{model.KeyName: "Member channel", model.KeyURL: liveURL}
			a := wave25LaneCApp(t,
				&model.Config{ID: "merge", Title: "Original", Type: model.ConfigTypeMerge, Selected: true,
					EPGURL: "https://example.test/old.xml", MergeSourceIDs: []string{"member"},
					Channels: []model.Channel{{model.KeyName: "Old route", model.KeyURL: "https://example.test/old.m3u8"}}},
				&model.Config{ID: "member", Type: model.ConfigTypeBlank, Channels: []model.Channel{ch}},
			)
			cfg, member := a.findConfigByID("merge"), a.findConfigByID("member")
			if !a.channelsLoaded[cfg.ID] || a.channelsLoaded[member.ID] || len(member.Channels) != 0 || member.ChannelCount != 1 {
				t.Fatal("merge must be loaded with an unloaded member")
			}

			jobs := make(chan func(), 1)
			dispatch := windowHooks{dispatch: func(fn func()) { jobs <- fn }}
			andRefresh := mode == "headless refresh"
			if !andRefresh {
				a.setWindowHooks(dispatch)
				a.settings.enableEPG = true
				a.settings.epgDefaultURL = ""
				a.settings.epgBackupURL1, a.settings.epgBackupURL2, a.settings.epgBackupURL3 = "", "", ""
				a.player.configID, a.player.sessionActive = cfg.ID, true
				// A legacy route without member provenance makes EPG lookup hydrate the member.
				a.player.channel = ch.Clone()
			}
			a.openEditConfigModal(cfg)
			t.Cleanup(a.closeEditConfigModal)
			a.editCfgTitle = "Edited merge"
			a.editCfgEPGURL = ""

			finishRestore := wave25LaneCQueueRestore(t, a)
			a.saveEditedConfigWithRefresh(andRefresh)
			if a.editCfgModalOpen || a.editCfgError != "" || cfg.Title != "Edited merge" || cfg.EPGURL != "" {
				t.Errorf("metadata save did not finish: open=%t error=%q title=%q EPG=%q",
					a.editCfgModalOpen, a.editCfgError, cfg.Title, cfg.EPGURL)
			}
			if !a.channelsLoaded[member.ID] || len(member.Channels) != 1 || member.Channels[0].URL() != liveURL {
				t.Errorf("%s did not hydrate the member while restore was queued: %v", mode, member.Channels)
			}
			if andRefresh {
				if a.busyMessage == "" {
					t.Fatal("refresh did not start")
				}
				// Keep submission headless. The refresh worker cannot publish until
				// it saves under the restore lock, so route its completion to this test.
				a.setWindowHooks(dispatch)
			} else if a.player.epgResult == nil {
				t.Error("the cleared EPG did not reload to an empty result")
			}
			finishRestore()
			if andRefresh {
				wave16LaneBReceive(t, jobs)()
				if a.busyMessage != "" || len(cfg.Channels) != 1 || cfg.Channels[0].URL() != liveURL {
					t.Errorf("refresh did not publish the hydrated member: busy=%q channels=%v", a.busyMessage, cfg.Channels)
				}
			}
			stored, err := a.store.GetConfig(cfg.ID)
			if err != nil || stored.Title != "Edited merge" || stored.EPGURL != "" {
				t.Errorf("edit was not persisted: stored=%+v err=%v", stored, err)
			} else if andRefresh && (len(stored.Channels) != 1 || stored.Channels[0].URL() != liveURL) {
				t.Errorf("refresh did not persist the hydrated member: %v", stored.Channels)
			}
			wave19LaneBCheckStoreReleased(t, a)
		})
	}
}

func TestWave25LaneCConfigDeleteAndSaveRefusal(t *testing.T) {
	for _, state := range wave19LaneBStoreStates[1:] {
		t.Run(state, func(t *testing.T) {
			a, cfg := newWave19LaneBConfig(t)
			before, err := a.store.GetConfig(cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			a.requestDeleteConfig(cfg)
			a.openEditConfigModal(cfg)
			t.Cleanup(a.closeEditConfigModal)
			a.editCfgTitle = "Uncommitted title"
			var deleteErr error
			wave19LaneBSubmit(t, a, state, func() {
				deleteErr = a.confirmConfigDelete(a.deleteConfirmTarget)
				a.saveEditedConfigWithRefresh(true)
			})
			if state == "restoring" {
				if !errors.Is(deleteErr, store.ErrConfigConflict) || len(a.pendingToasts) != 0 ||
					a.editCfgError != "Failed to save: Importing..." {
					t.Errorf("restore refusal: delete=%v save=%q toasts=%v", deleteErr, a.editCfgError, a.pendingToasts)
				}
			} else {
				if deleteErr == nil || deleteErr.Error() != "The app is quitting" || a.editCfgError != "The app is quitting" {
					t.Errorf("shutdown refusal: delete=%v save=%q", deleteErr, a.editCfgError)
				}
				wave25LaneCCheckErrorToast(t, a, "Failed to delete config: The app is quitting")
			}
			after, err := a.store.GetConfig(cfg.ID)
			if err != nil || !reflect.DeepEqual(after, before) || cfg.Title != before.Title ||
				a.findConfigByID(cfg.ID) != cfg || !a.deleteConfirmOpen || !a.editCfgModalOpen ||
				a.editCfgTitle != "Uncommitted title" || a.busyMessage != "" {
				t.Errorf("refusal did not preserve the config and both dialogs: read=%v", err)
			}
			wave19LaneBCheckStoreReleased(t, a)
		})
	}
}

func TestWave25LaneCHeadlessLANUploadStoreBarriers(t *testing.T) {
	for _, state := range wave19LaneBStoreStates {
		t.Run(state, func(t *testing.T) {
			a := wave25LaneCApp(t, &model.Config{ID: "active", Type: model.ConfigTypeBlank, Selected: true})
			original := a.findConfigByID("active")
			beforeLive := shallowCloneConfig(original)
			beforeStored, err := a.store.ListConfigs()
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := store.PrepareConfigSave(&model.Config{
				ID: "pending", Title: "Upload", Type: model.ConfigTypeBlank, Selected: true,
				Channels: []model.Channel{{model.KeyName: "LAN", model.KeyURL: "https://example.test/lan.m3u8"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			a.lanModalOpen, a.lanSessionID, a.lanStatus = true, 1, "Waiting"
			pending := lanPendingUpload{session: 1, title: "Upload", count: 1, prepared: prepared}
			a.lanPendingQueue = []lanPendingUpload{pending}
			a.syncLANPendingHead()

			wave19LaneBSubmit(t, a, state, a.confirmPendingLANUpload)
			saved, err := a.store.GetConfig(prepared.Config.ID)
			if state == "idle" {
				if err != nil || saved.Selected || len(saved.Channels) != 1 ||
					a.findConfigByID(saved.ID) != prepared.Config || a.lanConfirmBusy ||
					len(a.lanPendingQueue) != 0 || a.lanPendingPrepared != nil || a.lanError != "" {
					t.Errorf("idle upload did not commit and drain the pending item: stored=%+v err=%v", saved, err)
				}
			} else {
				want := "Failed to save import: The app is quitting"
				if state == "restoring" {
					want = "Failed to save import: Importing..."
				}
				if a.lanError != want {
					t.Errorf("LAN error = %q, want %q", a.lanError, want)
				}
				wave25LaneCCheckErrorToast(t, a, want)
				stored, listErr := a.store.ListConfigs()
				if !errors.Is(err, sql.ErrNoRows) || len(a.configs) != 1 || a.configs[0] != original ||
					a.activeConfigID != original.ID || a.findConfigByID(prepared.Config.ID) != nil ||
					listErr != nil || !reflect.DeepEqual(stored, beforeStored) || !reflect.DeepEqual(original, beforeLive) {
					t.Errorf("rejected upload changed SQLite or live configs: read=%v list=%v", err, listErr)
				}
				if a.lanConfirmBusy || !a.lanModalOpen || a.lanSessionID != pending.session ||
					a.lanStatus != "Waiting" || len(a.lanPendingQueue) != 1 || a.lanPendingQueue[0] != pending ||
					a.lanPendingPrepared != prepared || !prepared.Config.Selected || prepared.AutoAssignSeq {
					t.Error("rejected upload did not leave the pending item ready to retry")
				}
			}
			wave19LaneBCheckStoreReleased(t, a)
		})
	}
}

func TestWave25LaneCHeadlessBrowserAddStreamStoreBarriers(t *testing.T) {
	for _, state := range wave19LaneBStoreStates {
		t.Run(state, func(t *testing.T) {
			a := wave25LaneCApp(t, &model.Config{ID: "remote", Type: model.ConfigTypeRemote, Selected: true,
				RemoteURL: "https://example.test/playlist.m3u"})
			original := a.findConfigByID("remote")
			beforeStored, err := a.store.ListConfigs()
			if err != nil {
				t.Fatal(err)
			}
			beforeLive := shallowCloneConfig(original)
			const streamURL = "https://example.test/sniffed.m3u8"
			var addErr error
			wave19LaneBSubmit(t, a, state, func() {
				addErr = a.browserAddStreamToConfig(browser.SniffedStream{URL: streamURL})
			})
			stored, err := a.store.ListConfigs()
			if err != nil {
				t.Fatal(err)
			}
			if state == "idle" {
				if addErr != nil || len(stored) != 2 || len(a.configs) != 2 {
					t.Fatalf("idle browser addition did not create a config: add=%v stored=%d live=%d", addErr, len(stored), len(a.configs))
				}
				added := stored[1]
				live := a.findConfigByID(added.ID)
				if added.ID == original.ID || added.Type != model.ConfigTypeBlank || len(added.Channels) != 1 ||
					added.Channels[0].URL() != streamURL || live == nil || !reflect.DeepEqual(live.Channels, added.Channels) {
					t.Errorf("idle browser addition saved the wrong stream: stored=%+v live=%+v", added, live)
				}
			} else {
				want := "The app is quitting"
				if state == "restoring" {
					want = "Importing..."
				}
				if addErr == nil || addErr.Error() != want {
					t.Errorf("browser addition error = %v, want %q", addErr, want)
				}
				if !reflect.DeepEqual(stored, beforeStored) || !reflect.DeepEqual(original, beforeLive) ||
					len(a.configs) != 1 || a.configs[0] != original || a.activeConfigID != original.ID ||
					a.browserCreatingConfig || len(a.browserPendingAdds) != 0 || len(a.pendingToasts) != 0 {
					t.Error("rejected browser addition changed SQLite or live state")
				}
			}
			wave19LaneBCheckStoreReleased(t, a)
		})
	}
}

func TestWave25LaneCDeepLinkPlayRejectionLocalizesNotice(t *testing.T) {
	for _, tc := range []struct{ language, want string }{
		{"English", "Deep link rejected: only network streams (http, https, rtsp, rtmp, udp, rtp) are supported; local files cannot be opened"},
		{"繁體中文", "深層連結播放已拒絕：僅支援 http、https、rtsp、rtmp、udp、rtp 等網路直播流位址，不能開啟本機檔案"},
		{"简体中文", deepLinkPlayUnsupportedURLNotice},
	} {
		t.Run(tc.language, func(t *testing.T) {
			a := newApp()
			t.Cleanup(a.shutdown)
			a.settings.language = tc.language
			a.handleDeepLink("kankan://play?url=file%3A%2F%2F%2Ftmp%2Flocal.mp4")
			wave25LaneCCheckErrorToast(t, a, tc.want)
			if a.player.sessionActive {
				t.Error("rejected deep link opened a player session")
			}
		})
	}
}

func wave25LaneCCheckErrorToast(t *testing.T, a *app, want string) {
	t.Helper()
	if len(a.pendingToasts) != 1 || a.pendingToasts[0].Type != "error" || a.pendingToasts[0].Title != want {
		t.Errorf("toasts = %v, want one error toast with title %q", a.pendingToasts, want)
	}
}
