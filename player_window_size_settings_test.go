package main

import (
	"encoding/json"
	"testing"

	"binggantv/internal/store"
)

func TestPlayerWindowSizeSettingsDefaultsAndRoundTrip(t *testing.T) {
	if defaultUISettings().autoFitPlayerWindow {
		t.Fatal("defaultUISettings must keep autoFitPlayerWindow off for a steady window size")
	}
	// Older DB rows and backups predate the key; decoding one must leave the default.
	var missing persistedSettingsDTO
	if err := json.Unmarshal([]byte(`{}`), &missing); err != nil {
		t.Fatal(err)
	}
	if missing.toSettings().autoFitPlayerWindow {
		t.Fatal("missing autoFitPlayerWindow key decoded as true")
	}

	for _, want := range []bool{false, true} {
		s := defaultUISettings()
		s.autoFitPlayerWindow = want
		raw, err := json.Marshal(s.toDTO(0, false))
		if err != nil {
			t.Fatalf("marshal autoFitPlayerWindow=%t: %v", want, err)
		}
		var decoded persistedSettingsDTO
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal autoFitPlayerWindow=%t: %v", want, err)
		}
		if got := decoded.toSettings().autoFitPlayerWindow; got != want {
			t.Fatalf("autoFitPlayerWindow round trip %t -> %t", want, got)
		}
	}

	// The same DTO conversion must survive a real ui_state_v1 write and reload.
	a := newTestAppWithStore(t)
	a.settings.autoFitPlayerWindow = true
	if _, _, _, err := a.persistSettingsDTOWithVersion(a.toPersistedSettings(), 0, false); err != nil {
		t.Fatalf("persist settings: %v", err)
	}
	loaded, ok := a.reloadPersistedSettingsDTO()
	if !ok {
		t.Fatal("reloadPersistedSettingsDTO found no committed settings")
	}
	if !loaded.toSettings().autoFitPlayerWindow {
		t.Fatal("ui_state_v1 round trip lost autoFitPlayerWindow=true")
	}
}

func TestPlayerWindowSizeSettingsBackupRestore(t *testing.T) {
	source := openMemoryStore(t)
	if err := source.SetSetting(kvKeyUIState, `{"autoFitPlayerWindow":true}`); err != nil {
		t.Fatal(err)
	}
	raw, err := source.ExportBackup()
	if err != nil {
		t.Fatalf("export backup: %v", err)
	}

	t.Run("settings selected restores", func(t *testing.T) {
		a := newTestAppWithStore(t)
		a.settings.autoFitPlayerWindow = false
		sel := store.AllBackupSections()
		summary, err := a.restoreBackupWithSelection(a.store, raw, store.BackupRestoreMerge, sel)
		if err != nil {
			t.Fatalf("restore backup: %v", err)
		}
		a.applyRestoredBackupStateWithSelection(store.BackupRestoreMerge, sel, summary)
		if !a.settings.autoFitPlayerWindow {
			t.Fatal("restore with Settings selected dropped autoFitPlayerWindow=true")
		}
	})

	t.Run("settings excluded preserves local value", func(t *testing.T) {
		a := newTestAppWithStore(t)
		a.settings.autoFitPlayerWindow = false
		sel := store.AllBackupSections()
		sel.Settings = false
		summary, err := a.restoreBackupWithSelection(a.store, raw, store.BackupRestoreMerge, sel)
		if err != nil {
			t.Fatalf("restore backup: %v", err)
		}
		a.applyRestoredBackupStateWithSelection(store.BackupRestoreMerge, sel, summary)
		if a.settings.autoFitPlayerWindow {
			t.Fatal("restore without the Settings section overwrote local autoFitPlayerWindow=false with backup true")
		}
	})

	t.Run("missing key restores the steady default", func(t *testing.T) {
		oldSource := openMemoryStore(t)
		if err := oldSource.SetSetting(kvKeyUIState, `{}`); err != nil {
			t.Fatal(err)
		}
		raw, err := oldSource.ExportBackup()
		if err != nil {
			t.Fatalf("export backup: %v", err)
		}
		a := newTestAppWithStore(t)
		a.settings.autoFitPlayerWindow = true
		sel := store.AllBackupSections()
		summary, err := a.restoreBackupWithSelection(a.store, raw, store.BackupRestoreMerge, sel)
		if err != nil {
			t.Fatalf("restore backup: %v", err)
		}
		a.applyRestoredBackupStateWithSelection(store.BackupRestoreMerge, sel, summary)
		if a.settings.autoFitPlayerWindow {
			t.Fatal("restore without autoFitPlayerWindow key kept a stale true")
		}
	})
}
