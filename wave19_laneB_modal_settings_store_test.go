package main

import (
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/store"
)

var wave19LaneBStoreStates = []string{"idle", "restoring", "shutting down", "writes closed"}

func wave19LaneBSubmit(t *testing.T, a *app, state string, submit func()) {
	t.Helper()
	switch state {
	case "restoring":
		a.storeRestoreMu.Lock()
		defer a.storeRestoreMu.Unlock()
	case "shutting down":
		a.markShuttingDown()
	case "writes closed":
		if !a.waitStoreWrites(time.Second) {
			t.Fatal("could not close the store write gate")
		}
	}
	submit()
}

func wave19LaneBCheckStoreReleased(t *testing.T, a *app) {
	t.Helper()
	if !a.storeRestoreMu.TryLock() {
		t.Fatal("submission retained the restore read lock")
	}
	a.storeRestoreMu.Unlock()
	if !a.waitStoreWrites(time.Second) {
		t.Fatal("submission did not release its store write reservation")
	}
}

func newWave19LaneBConfig(t *testing.T) (*app, *model.Config) {
	t.Helper()
	st := openMemoryStore(t)
	const id = "test-config"
	if err := st.SaveConfig(&model.Config{
		ID:       id,
		Title:    "Original playlist",
		Type:     model.ConfigTypeBlank,
		Selected: true,
		MetaData: map[string]string{"fixture": "keep"},
		Channels: []model.Channel{{model.KeyName: "Live", model.KeyURL: "https://example.test/live.m3u8"}},
	}); err != nil {
		t.Fatal(err)
	}
	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	a.settings.language = "English"
	if !a.ensureConfigChannelsLoaded(id) {
		t.Fatal("could not load the fixture config")
	}
	return a, a.findConfigByID(id)
}

func TestWave19LaneBConfigMetadataStoreBarriers(t *testing.T) {
	for _, state := range wave19LaneBStoreStates {
		t.Run(state, func(t *testing.T) {
			a, cfg := newWave19LaneBConfig(t)
			beforeStored, err := a.store.GetConfig(cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			beforeLive := shallowCloneConfig(cfg)
			beforeRev := a.configRevs[cfg.ID]
			a.openEditConfigModal(cfg)
			t.Cleanup(a.closeEditConfigModal)
			const draftTitle = "Updated playlist"
			a.editCfgTitle = draftTitle
			a.editCfgHideGroup = true

			wave19LaneBSubmit(t, a, state, a.submitEditConfigPrimary)
			wave19LaneBCheckStoreReleased(t, a)

			stored, err := a.store.GetConfig(cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			live := a.findConfigByID(cfg.ID)
			if state == "idle" {
				if a.editCfgModalOpen || a.editCfgError != "" || a.configRevs[cfg.ID] == beforeRev {
					t.Errorf("successful save did not complete the edit: open=%t error=%q", a.editCfgModalOpen, a.editCfgError)
				}
				for _, got := range []*model.Config{stored, live} {
					if got == nil || got.Title != draftTitle || !got.HideGroup() || got.Rev != beforeStored.Rev+1 ||
						!reflect.DeepEqual(got.Channels, beforeStored.Channels) {
						t.Errorf("successful save did not publish only the metadata change: %+v", got)
					}
				}
				return
			}
			wantError := "The app is quitting"
			if state == "restoring" {
				wantError = "Failed to save: Importing..."
			}
			if a.editCfgError != wantError || !a.editCfgModalOpen || a.editCfgTitle != draftTitle || !a.editCfgHideGroup {
				t.Errorf("rejected save did not preserve the draft: open=%t title=%q error=%q", a.editCfgModalOpen, a.editCfgTitle, a.editCfgError)
			}
			if !reflect.DeepEqual(stored, beforeStored) || !reflect.DeepEqual(live, beforeLive) || a.configRevs[cfg.ID] != beforeRev {
				t.Error("rejected save changed the stored or live configuration")
			}
		})
	}
}

func TestWave19LaneBSingleConfigDeleteStoreBarriers(t *testing.T) {
	for _, state := range wave19LaneBStoreStates {
		t.Run(state, func(t *testing.T) {
			a, cfg := newWave19LaneBConfig(t)
			beforeStored, err := a.store.GetConfig(cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			beforeLive := shallowCloneConfig(cfg)
			beforeActive, beforeSelection := a.activeConfigID, a.selectionEpoch
			a.requestDeleteConfig(cfg)
			target := a.deleteConfirmTarget

			var deleteErr error
			wave19LaneBSubmit(t, a, state, func() { deleteErr = a.confirmConfigDelete(target) })
			wave19LaneBCheckStoreReleased(t, a)

			stored, err := a.store.GetConfig(cfg.ID)
			if state == "idle" {
				if deleteErr != nil || !errors.Is(err, sql.ErrNoRows) || a.findConfigByID(cfg.ID) != nil ||
					len(a.configs) != 0 || a.activeConfigID != "" || a.deleteConfirmOpen {
					t.Fatalf("idle delete did not remove the config and close the dialog: delete=%v read=%v", deleteErr, err)
				}
				return
			}
			if state == "restoring" {
				if !errors.Is(deleteErr, store.ErrConfigConflict) {
					t.Errorf("delete during restore returned %v, want %v", deleteErr, store.ErrConfigConflict)
				}
			} else if deleteErr == nil || deleteErr.Error() != "The app is quitting" {
				t.Errorf("delete during shutdown returned %v, want a localized shutdown error", deleteErr)
			}
			if err != nil || !reflect.DeepEqual(stored, beforeStored) || !reflect.DeepEqual(a.findConfigByID(cfg.ID), beforeLive) ||
				len(a.configs) != 1 || a.activeConfigID != beforeActive || a.selectionEpoch != beforeSelection ||
				!a.deleteConfirmOpen || a.deleteConfirmTarget != target || !a.configDeleteTargetCurrent(target) {
				t.Errorf("rejected delete changed the stored or live config, selection, or confirmation: read=%v", err)
			}
		})
	}
}

func TestWave19LaneBUserProxyStoreBarriers(t *testing.T) {
	for _, action := range []string{"add", "edit"} {
		for _, state := range wave19LaneBStoreStates {
			t.Run(action+"/"+state, func(t *testing.T) {
				st := openMemoryStore(t)
				original, err := st.SaveUserProxy(model.UserProxy{Name: "Original proxy", Type: "HTTP", Host: "proxy.example.test", Port: "8080"})
				if err != nil {
					t.Fatal(err)
				}
				a := newAppWithStore(st)
				t.Cleanup(a.shutdown)
				a.settings.language = "English"
				a.openNewProxySheet()
				if action == "edit" {
					a.proxyEditID = original.ID
					a.proxyEditCanonical = true
				}
				editID, canonical := a.proxyEditID, a.proxyEditCanonical
				const draftName, draftHost, draftPort = "Updated proxy", "updated.example.test", "1080"
				a.proxyFormName, a.proxyFormHost, a.proxyFormPort = draftName, draftHost, draftPort
				a.proxyFormType = "SOCKS5"

				wave19LaneBSubmit(t, a, state, a.saveUserProxyForm)
				wave19LaneBCheckStoreReleased(t, a)

				stored, err := st.ListUserProxies()
				if err != nil {
					t.Fatal(err)
				}
				if state == "idle" {
					wantCount := 2
					if action == "edit" {
						wantCount = 1
					}
					if len(stored) != wantCount || !slices.Equal(stored, a.userProxies) {
						t.Fatalf("idle save left %d stored and %d live proxies, want %d in both", len(stored), len(a.userProxies), wantCount)
					}
					saved := stored[wantCount-1]
					if saved.Name != draftName || saved.Host != draftHost || saved.Port != draftPort || saved.Type != "SOCKS5" ||
						(saved.ID == original.ID) != canonical || a.settingsSubSheet != "" || a.proxyFormErr != "" || a.proxyEditID != "" {
						t.Error("idle save did not publish the proxy and close the sheet")
					}
					return
				}
				wantError := "The app is quitting"
				if state == "restoring" {
					wantError = "Failed to save proxy: Importing..."
				}
				if a.proxyFormErr != wantError || a.settingsSubSheet != "proxy" || a.proxyEditID != editID || a.proxyEditCanonical != canonical ||
					a.proxyFormName != draftName || a.proxyFormHost != draftHost || a.proxyFormPort != draftPort || a.proxyFormType != "SOCKS5" {
					t.Errorf("rejected save did not preserve the proxy sheet and draft: sheet=%q error=%q", a.settingsSubSheet, a.proxyFormErr)
				}
				wantProxies := []model.UserProxy{original}
				if !slices.Equal(stored, wantProxies) || !slices.Equal(a.userProxies, wantProxies) {
					t.Error("rejected save changed the stored or live proxy list")
				}
			})
		}
	}
}
