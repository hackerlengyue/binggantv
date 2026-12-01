package main

import (
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo"

	"binggantv/internal/model"
	"binggantv/internal/store"
)

const (
	wave20LaneAWait  = 3 * time.Second
	wave20LaneAQuiet = 40 * time.Millisecond
)

type wave20LaneAReader string

const (
	wave20LaneAHydrate wave20LaneAReader = "A1 lazy hydration"
	wave20LaneAFavs    wave20LaneAReader = "A2 favorites refresh"
	wave20LaneAReload  wave20LaneAReader = "A3 config reload"
	wave20LaneAExport  wave20LaneAReader = "A4 M3U export"
)

type wave20LaneAReadFixture struct {
	a         *app
	st        *store.Store
	cfg       *model.Config
	reader    wave20LaneAReader
	callbacks chan func()
	dialogs   chan mygo.SaveDialogOptions
	backup    []byte
}

func newWave20LaneAReadFixture(t *testing.T, reader wave20LaneAReader) *wave20LaneAReadFixture {
	t.Helper()
	st := openMemoryStore(t)
	ch := model.Channel{model.KeyName: "News", model.KeyURL: "https://example.test/news.m3u8"}
	if err := st.SaveConfig(&model.Config{
		ID: "target", Title: "From SQLite", Type: model.ConfigTypeBlank, Channels: []model.Channel{ch},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ToggleFavorite(ch); err != nil {
		t.Fatal(err)
	}
	backup, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	summaries, err := st.ListConfigSummaries()
	if err != nil || len(summaries) != 1 {
		t.Fatalf("load config summary: %v, error %v", summaries, err)
	}
	cfg := summaries[0]
	a := &app{store: st, activeConfigID: cfg.ID}
	a.setConfigs(summaries)
	if reader == wave20LaneAReload {
		// The reload only publishes a revision newer than the live summary.
		cfg.Rev--
	}
	f := &wave20LaneAReadFixture{
		a: a, st: st, cfg: cfg, reader: reader, backup: backup,
		callbacks: make(chan func(), 4), dialogs: make(chan mygo.SaveDialogOptions, 2),
	}
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) { f.callbacks <- fn },
		dispatchSync: func(fn func()) bool {
			done := make(chan struct{})
			f.callbacks <- func() { defer close(done); fn() }
			select {
			case <-done:
				return true
			case <-t.Context().Done():
				return false
			}
		},
	})
	a.testSaveM3UDialog = func(opts mygo.SaveDialogOptions) (string, error) {
		f.dialogs <- opts
		return "", nil
	}
	return f
}

func (f *wave20LaneAReadFixture) start() {
	switch f.reader {
	case wave20LaneAHydrate:
		f.a.startupAutoPlayWaiting = true
		f.a.activeConfig()
	case wave20LaneAFavs:
		f.a.refreshFavoritesAsync()
	case wave20LaneAReload:
		f.a.reloadConfigFromStoreAsync(f.cfg.ID, f.cfg.Rev+1)
	case wave20LaneAExport:
		f.a.exportConfigM3UAsync(f.cfg)
	}
}

func (f *wave20LaneAReadFixture) nextCallback(t *testing.T) func() {
	t.Helper()
	select {
	case fn := <-f.callbacks:
		return fn
	case <-time.After(wave20LaneAWait):
		t.Fatal("reader did not queue its completion")
		return nil
	}
}

func (f *wave20LaneAReadFixture) expectNoCallback(t *testing.T) {
	t.Helper()
	select {
	case <-f.callbacks:
		t.Fatal("reader queued an unexpected completion")
	case <-time.After(wave20LaneAQuiet):
	}
}

func (f *wave20LaneAReadFixture) drain(t *testing.T) {
	t.Helper()
	if !f.a.waitStoreWrites(wave20LaneAWait) {
		t.Fatal("reader did not release the shutdown tracker")
	}
}

func (f *wave20LaneAReadFixture) expectSettled(t *testing.T) {
	t.Helper()
	if f.reader == wave20LaneAHydrate && (f.a.activeChannelLoad != nil || f.a.startupAutoPlayWaiting) {
		t.Error("lazy hydration left the active config or startup autoplay waiting")
	}
	if f.reader == wave20LaneAExport {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		deadline := time.After(wave20LaneAWait)
		for {
			if _, pending := f.a.configM3UExports.Load(f.cfg.ID); !pending {
				break
			}
			select {
			case <-ticker.C:
			case <-deadline:
				t.Fatal("M3U export left a dedup reservation")
			}
		}
	}
}

func (f *wave20LaneAReadFixture) expectUnchanged(t *testing.T) {
	t.Helper()
	f.expectSettled(t)
	if len(f.cfg.Channels) != 0 || f.a.channelsLoaded[f.cfg.ID] || len(f.a.favorites) != 0 || f.a.favoritesRev != 0 {
		t.Error("discarded reader published channels or favorites")
	}
	if len(f.a.pendingToasts) != 0 {
		t.Errorf("discarded reader queued notices: %v", f.a.pendingToasts)
	}
	select {
	case <-f.dialogs:
		t.Error("discarded reader opened a save dialog")
	default:
	}
}

func TestWave20LaneAMainReaders(t *testing.T) {
	for _, reader := range []wave20LaneAReader{wave20LaneAHydrate, wave20LaneAFavs, wave20LaneAReload, wave20LaneAExport} {
		t.Run(string(reader), func(t *testing.T) {
			t.Run("restore lock and shutdown drain", func(t *testing.T) {
				f := newWave20LaneAReadFixture(t, reader)
				f.a.storeRestoreMu.Lock()
				unlock := sync.OnceFunc(f.a.storeRestoreMu.Unlock)
				defer unlock()
				f.start()
				f.expectNoCallback(t)
				if f.a.waitStoreWrites(wave20LaneAQuiet) {
					t.Fatal("shutdown drained while a reader was waiting for restore")
				}
				unlock()
				complete := f.nextCallback(t)
				// A deferred UI callback (including export's synchronous UI check)
				// cannot keep SQLite open after the read has completed.
				f.drain(t)
				if err := f.st.Close(); err != nil {
					t.Fatal(err)
				}
				complete()
				switch reader {
				case wave20LaneAHydrate, wave20LaneAReload:
					if !f.a.channelsLoaded[f.cfg.ID] || len(f.cfg.Channels) != 1 {
						t.Error("reader did not install the saved channel")
					}
				case wave20LaneAFavs:
					if len(f.a.favorites) != 1 || f.a.favoritesRev != 1 {
						t.Error("reader did not install the saved favorite")
					}
				case wave20LaneAExport:
					select {
					case opts := <-f.dialogs:
						if opts.DefaultPath != "From SQLite.m3u" {
							t.Errorf("export filename = %q", opts.DefaultPath)
						}
					case <-time.After(wave20LaneAWait):
						t.Fatal("validated export did not open the save dialog")
					}
				}
				f.expectSettled(t)
			})

			t.Run("restore before read", func(t *testing.T) {
				f := newWave20LaneAReadFixture(t, reader)
				func() {
					f.a.storeRestoreMu.Lock()
					defer f.a.storeRestoreMu.Unlock()
					f.start()
					if _, err := f.st.ImportBackup(f.backup, store.BackupRestoreReplace); err != nil {
						t.Fatal(err)
					}
					f.a.storeEpoch.Add(1)
				}()
				f.drain(t)
				if reader == wave20LaneAHydrate {
					f.nextCallback(t)()
				}
				f.expectNoCallback(t)
				f.expectUnchanged(t)
			})

			t.Run("restore before UI publication", func(t *testing.T) {
				f := newWave20LaneAReadFixture(t, reader)
				f.start()
				complete := f.nextCallback(t)
				if _, err := f.a.restoreBackup(f.st, f.backup, store.BackupRestoreReplace); err != nil {
					t.Fatal(err)
				}
				complete()
				f.drain(t)
				f.expectUnchanged(t)
			})

			for _, shutdown := range []struct {
				name  string
				block func(*app)
			}{
				{"shutdown started", func(a *app) { a.markShuttingDown() }},
				{"shutdown tracker closed", func(a *app) { a.waitStoreWrites(0) }},
			} {
				t.Run(shutdown.name, func(t *testing.T) {
					f := newWave20LaneAReadFixture(t, reader)
					shutdown.block(f.a)
					f.start()
					f.expectNoCallback(t)
					f.expectUnchanged(t)
					f.drain(t)
					if reader == wave20LaneAHydrate && f.a.ensureConfigChannelsLoadedErr(f.cfg.ID) == nil {
						t.Error("synchronous fallback loaded channels during shutdown")
					}
				})
			}
		})
	}
}
