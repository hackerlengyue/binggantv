package main

import (
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/store"
)

var wave17LaneAWriterKinds = []string{"favorite", "merge", "stalker", "add channel", "edit channel"}

type wave17LaneAWriter struct {
	app        *app
	store      *store.Store
	jobs       chan func()
	submit     func()
	inFlight   func() bool
	formOpen   *bool
	formError  *string
	configName func(*model.Config) string
}

func newWave17LaneAWriter(t *testing.T, kind, lang string, async bool) wave17LaneAWriter {
	t.Helper()
	st := openMemoryStore(t)
	ch := model.Channel{model.KeyName: "Before", model.KeyURL: "https://example.test/before.m3u8"}
	cfg := &model.Config{ID: "target", Title: "Before", Type: model.ConfigTypeBlank, Channels: []model.Channel{ch}}
	switch kind {
	case "favorite":
		if _, err := st.ToggleFavorite(ch); err != nil {
			t.Fatal(err)
		}
	case "merge":
		for _, id := range []string{"original", "replacement"} {
			member := &model.Config{ID: id, Type: model.ConfigTypeBlank, Channels: []model.Channel{{
				model.KeyName: id, model.KeyURL: "https://example.test/" + id + ".m3u8",
			}}}
			if err := st.SaveConfig(member); err != nil {
				t.Fatal(err)
			}
		}
		cfg.Type, cfg.MergeSourceIDs = model.ConfigTypeMerge, []string{"original"}
	case "stalker":
		cfg.Type = model.ConfigTypeStalker
		cfg.RemoteURL, cfg.Password = "https://before.example.test", "00:1A:79:00:00:01"
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	a.settings.language = lang
	if !a.ensureConfigChannelsLoaded(cfg.ID) {
		t.Fatal("could not load saved test config")
	}
	cfg = a.findConfigByID(cfg.ID)
	w := wave17LaneAWriter{app: a, store: st}
	if async {
		w.jobs = make(chan func(), 8)
		a.setWindowHooks(windowHooks{
			dispatch: func(fn func()) { w.jobs <- fn },
			mainWin:  func() *mygo.Window { return nil },
		})
	}
	switch kind {
	case "favorite", "edit channel":
		if kind == "favorite" {
			a.openEditChannelModal("", a.favorites[0].Channel, true)
		} else {
			a.openEditChannelModal(cfg.ID, cfg.Channels[0], false)
			w.configName = func(c *model.Config) string { return c.Channels[0].Name() }
		}
		a.editChName = "After"
		// A stale completion must leave the legacy ASR preference on the old key.
		a.channelASRModelMap = map[string]string{a.editChOrigSnap.Key(): "model"}
		w.submit, w.inFlight = a.saveEditedChannel, a.editChannelModalWriteInFlight
		w.formOpen, w.formError = &a.editChModalOpen, &a.editChError
	case "merge", "stalker":
		a.openEditConfigModal(cfg)
		a.editCfgTitle = "After"
		if kind == "merge" {
			a.editCfgMergeSelectedIDs = []string{"replacement"}
		} else {
			a.editCfgURL = "https://after.example.test"
		}
		gen := a.addModalGen
		w.submit = a.saveEditedConfig
		w.inFlight = func() bool { return a.editConfigSaveOwnedBy(gen) }
		w.formOpen, w.formError = &a.editCfgModalOpen, &a.editCfgError
		w.configName = (*model.Config).DisplayTitle
	case "add channel":
		a.openAddChannelModal(cfg.ID)
		a.chFormName, a.chFormURL = "After", "https://example.test/after.m3u8"
		w.submit, w.inFlight = a.submitSingleChannel, a.addChannelModalWriteInFlight
		w.formOpen, w.formError = &a.channelModalOpen, &a.channelFormError
		w.configName = func(c *model.Config) string { return c.Channels[len(c.Channels)-1].Name() }
	}
	return w
}

func (w wave17LaneAWriter) completion(t *testing.T) func() {
	t.Helper()
	select {
	case fn := <-w.jobs:
		return fn
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for UI completion")
		return nil
	}
}

func (w wave17LaneAWriter) persistedName(t *testing.T) string {
	t.Helper()
	if w.configName == nil {
		favs, err := w.store.ListFavorites()
		if err != nil || len(favs) != 1 {
			t.Fatalf("expected one persisted favorite, got %v, error %v", favs, err)
		}
		return favs[0].Channel.Name()
	}
	cfg, err := w.store.GetConfig("target")
	if err != nil {
		t.Fatal(err)
	}
	return w.configName(cfg)
}

func (w wave17LaneAWriter) liveName() string {
	if w.configName == nil {
		return w.app.favorites[0].Channel.Name()
	}
	return w.configName(w.app.findConfigByID("target"))
}

func (w wave17LaneAWriter) checkDiscarded(t *testing.T, complete func()) {
	t.Helper()
	favoritesRev := w.app.favoritesRev
	if !w.inFlight() {
		t.Fatal("write lost its form reservation before the callback")
	}
	complete()
	if w.inFlight() || !*w.formOpen || *w.formError != "" {
		t.Errorf("stale callback changed the form: in flight=%t, open=%t, error=%q",
			w.inFlight(), *w.formOpen, *w.formError)
	}
	if got := w.liveName(); got != "Before" {
		t.Errorf("stale callback published %q, want Before", got)
	}
	if toasts := w.app.pendingToasts; len(toasts) != 0 {
		t.Errorf("stale callback queued toasts: %v", toasts)
	}
	if w.app.favoritesRev != favoritesRev {
		t.Error("stale callback reloaded favorites")
	}
	if len(w.app.channelASRModelMap) > 1 {
		t.Errorf("stale callback copied the ASR preference: %v", w.app.channelASRModelMap)
	}
}

func TestWave17LaneAAsyncWritersSerializeWithRestore(t *testing.T) {
	for _, kind := range wave17LaneAWriterKinds {
		t.Run(kind, func(t *testing.T) {
			t.Run("current epoch", func(t *testing.T) {
				w := newWave17LaneAWriter(t, kind, "English", true)
				held := make(chan bool, 1)
				w.app.testBeforeStoreWrite = func() {
					exclusive := w.app.storeRestoreMu.TryLock()
					if exclusive {
						w.app.storeRestoreMu.Unlock()
					}
					held <- !exclusive
				}
				w.submit()
				complete := w.completion(t)
				select {
				case locked := <-held:
					if !locked {
						t.Error("SQLite write did not hold the restore read lock")
					}
				default:
					t.Error("worker did not reach the SQLite write")
				}
				if !w.app.storeRestoreMu.TryLock() {
					t.Error("worker held the restore lock after queuing completion")
				} else {
					w.app.storeRestoreMu.Unlock()
				}
				if got := w.persistedName(t); got != "After" {
					t.Errorf("persisted name = %q, want After (form error %q)", got, *w.formError)
				}
				complete()
				if w.inFlight() || *w.formOpen || *w.formError != "" || w.liveName() != "After" {
					t.Errorf("successful callback did not publish and release the form: in flight=%t, open=%t, error=%q, name=%q",
						w.inFlight(), *w.formOpen, *w.formError, w.liveName())
				}
			})
			t.Run("restore before write", func(t *testing.T) {
				w := newWave17LaneAWriter(t, kind, "English", true)
				reachedWrite := make(chan struct{}, 1)
				w.app.testBeforeStoreWrite = func() { reachedWrite <- struct{}{} }
				// An empty merge backup advances the epoch while leaving the target rows
				// and their revisions intact, so the usual CAS would still succeed.
				raw, err := openMemoryStore(t).ExportBackup()
				if err != nil {
					t.Fatal(err)
				}
				func() {
					w.app.storeRestoreMu.Lock()
					defer w.app.storeRestoreMu.Unlock()
					w.submit()
					// Commit a restore while the worker is waiting for the restore lock.
					if _, err := w.store.ImportBackup(raw, store.BackupRestoreMerge); err != nil {
						t.Fatal(err)
					}
					w.app.storeEpoch.Add(1)
				}()
				w.checkDiscarded(t, w.completion(t))
				select {
				case <-reachedWrite:
					t.Error("obsolete worker reached the SQLite write")
				default:
				}
				if got := w.persistedName(t); got != "Before" {
					t.Errorf("obsolete worker persisted %q, want Before", got)
				}
			})
		})
	}
}

func TestWave17LaneAAsyncWritersDiscardQueuedCompletion(t *testing.T) {
	for _, kind := range wave17LaneAWriterKinds {
		t.Run(kind, func(t *testing.T) {
			w := newWave17LaneAWriter(t, kind, "English", true)
			raw, err := w.store.ExportBackup()
			if err != nil {
				t.Fatal(err)
			}
			w.submit()
			complete := w.completion(t)
			if got := w.persistedName(t); got != "After" {
				t.Fatalf("write did not commit before restore: got %q, want After", got)
			}
			if _, err := w.app.restoreBackup(w.store, raw, store.BackupRestoreReplace); err != nil {
				t.Fatal(err)
			}
			// Leave the form in place to exercise a callback arriving before restore UI cleanup.
			w.checkDiscarded(t, complete)
			if got := w.persistedName(t); got != "Before" {
				t.Errorf("restored store contains %q, want Before", got)
			}
		})
	}
}

func TestWave17LaneAMergeSaveFromPreviousFormSkipsRefresh(t *testing.T) {
	w := newWave17LaneAWriter(t, "merge", "English", true)
	a := w.app
	a.saveEditedConfigWithRefresh(true)
	complete := w.completion(t)
	a.openEditConfigModal(a.findConfigByID("original"))
	complete()
	if a.busyMessage != "" {
		t.Errorf("completion from the previous form started a refresh: %q", a.busyMessage)
	}
	if !a.editCfgModalOpen || a.editCfgID != "original" {
		t.Fatal("completion changed the reopened form")
	}
	cfg := a.findConfigByID("target")
	if cfg.Title != "After" || !slices.Equal(cfg.MergeSourceIDs, []string{"replacement"}) {
		t.Errorf("completed merge edit did not update the catalog: %q, members=%v", cfg.Title, cfg.MergeSourceIDs)
	}
}

func TestWave17LaneALocalizedModalQuotes(t *testing.T) {
	for _, locale := range []struct {
		language      string
		deleteDialog  string
		blankConfig   string
		singleChannel string
		wantToasts    map[string]string
	}{
		{
			language:      "English",
			deleteDialog:  "Delete config “After”",
			blankConfig:   "Created blank config “Before”",
			singleChannel: "Added single-channel config “After”",
			wantToasts: map[string]string{
				"add channel":  "Added channel “After”",
				"edit channel": "Updated channel “After”",
				"favorite":     "Updated favorite channel “After”",
			},
		},
		{
			language:      "Deutsch",
			deleteDialog:  "Konfiguration löschen: „After“",
			blankConfig:   "Leere Konfiguration erstellt: „Before“",
			singleChannel: "Einzelkanal-Konfiguration „After“",
			wantToasts: map[string]string{
				"add channel":  "Sender hinzugefügt: „After“",
				"edit channel": "Sender aktualisiert: „After“",
				"favorite":     "Favoritensender aktualisiert: „After“",
			},
		},
	} {
		t.Run(locale.language, func(t *testing.T) {
			t.Run("delete dialog", func(t *testing.T) {
				a := &app{}
				a.settings.language = locale.language
				a.requestDeleteConfig(&model.Config{ID: "delete", Title: "After"})
				view := ui.NewTester(a.renderDeleteConfirmDialog, 640, 480)
				view.Frame()
				if got := view.Texts(); !slices.Contains(got, locale.deleteDialog) {
					t.Errorf("delete dialog has no correctly quoted title: %q, want %q", got, locale.deleteDialog)
				}
			})
			t.Run("create config", func(t *testing.T) {
				a := newApp()
				t.Cleanup(a.shutdown)
				a.settings.language = locale.language
				a.formTitle = "Before"
				a.submitBlankConfig()
				wave17LaneACheckToast(t, a, locale.blankConfig)
				a.formTitle, a.formURL = "After", "https://example.test/single.m3u8"
				a.saveSmartSingleStreamConfig()
				wave17LaneACheckToast(t, a, locale.singleChannel)
			})
			for _, kind := range []string{"add channel", "edit channel", "favorite"} {
				t.Run(kind, func(t *testing.T) {
					for _, async := range []bool{false, true} {
						name := "synchronous"
						if async {
							name = "asynchronous"
						}
						t.Run(name, func(t *testing.T) {
							w := newWave17LaneAWriter(t, kind, locale.language, async)
							w.submit()
							if async {
								w.completion(t)()
							}
							wave17LaneACheckToast(t, w.app, locale.wantToasts[kind])
						})
					}
				})
			}
		})
	}
}

func wave17LaneACheckToast(t *testing.T, a *app, want string) {
	t.Helper()
	if last := len(a.pendingToasts) - 1; last < 0 || a.pendingToasts[last].Title != want {
		t.Errorf("latest toast = %v, want %q", a.pendingToasts, want)
	}
}
