package main

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"binggantv/internal/model"
	"binggantv/internal/store"
)

var wave19LaneAStoreBarriers = []struct {
	name  string
	block func(*testing.T, *app)
}{
	{"shutdown", func(t *testing.T, a *app) { a.markShuttingDown() }},
	{"restore", func(t *testing.T, a *app) {
		a.storeRestoreMu.Lock()
		t.Cleanup(a.storeRestoreMu.Unlock)
	}},
	{"closed write tracker", func(t *testing.T, a *app) { a.waitStoreWrites(0) }},
}

func wave19LaneAPlaylistApp(t *testing.T, st *store.Store) *app {
	t.Helper()
	active := &model.Config{ID: "active", Title: "Active", Type: model.ConfigTypeBlank}
	if err := st.SaveAndSelectConfig(active); err != nil {
		t.Fatal(err)
	}
	target := &model.Config{
		ID: "target", Title: "Target", Type: model.ConfigTypeBlank,
		Channels: []model.Channel{
			{model.KeyName: "News", model.KeyURL: "https://example.test/news.m3u8"},
		},
	}
	if err := st.SaveConfig(target); err != nil {
		t.Fatal(err)
	}
	summaries, err := st.ListConfigSummaries()
	if err != nil {
		t.Fatal(err)
	}
	a := &app{store: st, activeConfigID: active.ID}
	a.settings.language = "en"
	a.setConfigs(summaries)
	return a
}

func TestWave19LaneAConfigWriteBarriers(t *testing.T) {
	for _, operation := range []struct {
		name         string
		restoreError string
		write        func(*app, *model.Config) error
	}{
		{"A1 save", "Importing...", func(a *app, target *model.Config) error {
			edit := *target
			edit.Title = "Edited target"
			return a.saveAndActivateConfig(&edit, false)
		}},
		{"A1 save and activate", "Importing...", func(a *app, target *model.Config) error {
			edit := *target
			edit.Title = "Edited target"
			return a.saveAndActivateConfig(&edit, true)
		}},
		{"A2 select", "Failed to switch config: Importing...", func(a *app, target *model.Config) error {
			return a.selectConfigWithPageSelection(target.ID, true)
		}},
		{"A3 archive", "Failed to update the archive state: Importing...", (*app).toggleArchiveConfig},
	} {
		t.Run(operation.name, func(t *testing.T) {
			for _, barrier := range wave19LaneAStoreBarriers {
				t.Run(barrier.name, func(t *testing.T) {
					st := openMemoryStore(t)
					a := wave19LaneAPlaylistApp(t, st)
					beforeRows, err := st.ListConfigs()
					if err != nil {
						t.Fatal(err)
					}
					beforeSummaries, err := st.ListConfigSummaries()
					if err != nil {
						t.Fatal(err)
					}

					barrier.block(t, a)
					want := "The app is quitting"
					if barrier.name == "restore" {
						want = operation.restoreError
					}
					if err := operation.write(a, a.findConfigByID("target")); err == nil || err.Error() != want {
						t.Errorf("write error = %v, want %q", err, want)
					}
					if a.activeConfigID != "active" || a.selectionEpoch != 0 || !reflect.DeepEqual(a.configs, beforeSummaries) {
						t.Errorf("blocked write changed live configs or selection (active ID %q, epoch %d)", a.activeConfigID, a.selectionEpoch)
					}
					afterRows, err := st.ListConfigs()
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(afterRows, beforeRows) {
						t.Error("blocked write changed persisted configs or selection")
					}
				})
			}
		})
	}
}

func TestWave19LaneAA1LazyReadErrorPreservesPlaylist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "playlist.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := wave19LaneAPlaylistApp(t, st)
	target := a.findConfigByID("target")
	if target.ChannelCount != 1 || len(target.Channels) != 0 || a.channelsLoaded[target.ID] {
		t.Fatalf("expected a lazy summary with one persisted channel, got %+v", target)
	}
	before, err := st.GetConfig(target.ID)
	if err != nil {
		t.Fatal(err)
	}
	summary := *target
	// SQLite accepts text in the integer column. This fails the full row scan
	// while leaving the saved channel JSON valid and the row writable.
	if _, err := db.Exec("UPDATE configs SET refresh_interval = ? WHERE id = ?", "invalid", target.ID); err != nil {
		t.Fatal(err)
	}
	_, readErr := st.GetConfig(target.ID)
	if readErr == nil || errors.Is(readErr, sql.ErrNoRows) {
		t.Fatalf("expected a scan error for an existing config, got %v", readErr)
	}

	edit := summary
	edit.Title = "Edited target"
	if err := a.saveAndActivateConfig(&edit, false); err == nil || err.Error() != readErr.Error() {
		t.Errorf("save error = %v, want original read error %v", err, readErr)
	}
	if !reflect.DeepEqual(*target, summary) || a.channelsLoaded[target.ID] {
		t.Error("failed lazy read changed the live summary")
	}

	if _, err := db.Exec("UPDATE configs SET refresh_interval = ? WHERE id = ?", before.RefreshInterval, target.ID); err != nil {
		t.Fatal(err)
	}
	after, err := st.GetConfig(target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatal("failed lazy read changed the persisted playlist")
	}
	if err := a.saveAndActivateConfig(&edit, false); err != nil {
		t.Fatalf("retry after read recovery: %v", err)
	}
	after, err = st.GetConfig(target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Title != edit.Title || !reflect.DeepEqual(after.Channels, before.Channels) {
		t.Fatal("metadata save did not preserve channels")
	}
}

func TestWave19LaneAA1MissingLazyRowIsNotRecreated(t *testing.T) {
	st := openMemoryStore(t)
	a := wave19LaneAPlaylistApp(t, st)
	edit := *a.findConfigByID("target")
	if err := st.DeleteConfig(edit.ID); err != nil {
		t.Fatal(err)
	}
	if err := a.saveAndActivateConfig(&edit, false); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("save error for missing lazy row = %v, want sql.ErrNoRows", err)
	}
	if _, err := st.GetConfig(edit.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("lazy save recreated the deleted row, read error = %v", err)
	}

	blank := &model.Config{ID: "new", Title: "New", Type: model.ConfigTypeBlank}
	if err := a.saveAndActivateConfig(blank, false); err != nil {
		t.Fatalf("save new empty config with a preset ID: %v", err)
	}
	if _, err := st.GetConfig(blank.ID); err != nil {
		t.Fatalf("new empty config was not persisted: %v", err)
	}
}

func TestWave19LaneAConfigValidationEnglish(t *testing.T) {
	archived := &model.Config{ID: "archived", Archive: true}
	a := &app{configs: []*model.Config{archived}}
	a.settings.language = "en"
	for _, tc := range []struct {
		want   string
		notice string
		call   func() error
	}{
		{"Config is empty", "", func() error { return a.saveAndActivateConfig(nil, false) }},
		{"Archived configs cannot be set as the active config", "", func() error { return a.saveAndActivateConfig(archived, true) }},
		{"Config does not exist", "Failed to switch config: Config does not exist", func() error { return a.selectConfigWithPageSelection("missing", false) }},
		{"Archived configs cannot be applied", "Failed to switch config: Archived configs cannot be applied", func() error { return a.selectConfigWithPageSelection(archived.ID, false) }},
	} {
		a.pendingToasts = nil
		if err := tc.call(); err == nil || err.Error() != tc.want {
			t.Errorf("validation error = %v, want %q", err, tc.want)
		}
		if tc.notice != "" && (len(a.pendingToasts) != 1 || a.pendingToasts[0].Title != tc.notice) {
			t.Errorf("validation toasts = %v, want %q", a.pendingToasts, tc.notice)
		}
	}
}

func TestWave19LaneASelectAndArchiveWithoutStore(t *testing.T) {
	cfg := &model.Config{ID: "local"}
	a := &app{configs: []*model.Config{cfg}}
	if err := a.selectConfigWithPageSelection(cfg.ID, true); err != nil || a.activeConfigID != cfg.ID || !cfg.Selected {
		t.Fatalf("in-memory selection: active ID %q, selected=%v, error=%v", a.activeConfigID, cfg.Selected, err)
	}
	if err := a.toggleArchiveConfig(cfg); err != nil || a.activeConfigID != "" || !cfg.Archive || cfg.Selected {
		t.Fatalf("in-memory archive: active ID %q, archive=%v, selected=%v, error=%v", a.activeConfigID, cfg.Archive, cfg.Selected, err)
	}
}

func TestWave19LaneAA4PreferenceWritesSkipStoreBarriers(t *testing.T) {
	const channel = "channel"
	for _, barrier := range wave19LaneAStoreBarriers {
		t.Run(barrier.name, func(t *testing.T) {
			a := &app{store: openMemoryStore(t)}
			a.persistChannelPreferenceMap(kvKeyChannelASRModels, map[string]string{channel: "before"})
			a.persistChannelPreferenceMap(kvKeyChannelAudioTrks, map[string]int{channel: 1})
			barrier.block(t, a)
			a.persistChannelPreferenceMap(kvKeyChannelASRModels, map[string]string{channel: "after"})
			a.persistChannelPreferenceMap(kvKeyChannelAudioTrks, map[string]int{channel: 2})
			for key, want := range map[string]string{
				kvKeyChannelASRModels: `{"channel":"before"}`,
				kvKeyChannelAudioTrks: `{"channel":1}`,
			} {
				got, ok, err := a.store.GetSetting(key)
				if err != nil || !ok || got != want {
					t.Errorf("setting %q = %q, found=%v, error=%v, want %q", key, got, ok, err, want)
				}
			}
			if len(a.pendingToasts) != 0 {
				t.Errorf("blocked preference writes queued toasts: %v", a.pendingToasts)
			}
		})
	}
}
