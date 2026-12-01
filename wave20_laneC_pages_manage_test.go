package main

import (
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
)

const wave20LaneCWait = 3 * time.Second

func wave20LaneCChannels() []model.Channel {
	return []model.Channel{
		{model.KeyEntryID: "news", model.KeyName: "News", model.KeyURL: "https://example.test/news"},
		{model.KeyEntryID: "music", model.KeyName: "Music", model.KeyURL: "https://example.test/music"},
	}
}

func wave20LaneCNextCallback(t *testing.T, callbacks <-chan func()) func() {
	t.Helper()
	select {
	case fn := <-callbacks:
		return fn
	case <-time.After(wave20LaneCWait):
		t.Fatal("store worker did not dispatch its completion")
		return nil
	}
}

func wave20LaneCSearchApp(t *testing.T) (*app, []*model.Config, <-chan func()) {
	t.Helper()
	st := openMemoryStore(t)
	for _, id := range []string{"first", "second"} {
		cfg := &model.Config{ID: id, Type: model.ConfigTypeBlank, Channels: wave20LaneCChannels()}
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
	}
	cfgs, err := st.ListConfigSummaries()
	if err != nil || len(cfgs) != 2 {
		t.Fatalf("config summaries = %v, error = %v", cfgs, err)
	}
	a := &app{store: st}
	a.setConfigs(cfgs)
	callbacks := make(chan func(), len(cfgs))
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { callbacks <- fn }})
	t.Cleanup(func() {
		if !a.waitStoreWrites(wave20LaneCWait) {
			t.Error("search worker did not drain")
		}
		pagesExtraByApp.Delete(a)
	})
	return a, cfgs, callbacks
}

func wave20LaneCCheckHydration(t *testing.T, a *app, cfgs []*model.Config, loaded bool) {
	t.Helper()
	if pending, failed := a.searchHydrationStatus(cfgs); pending != 0 || failed != 0 {
		t.Errorf("hydration status has %d pending and %d failed configs", pending, failed)
	}
	for _, cfg := range cfgs {
		if a.channelsLoaded[cfg.ID] != loaded || (len(cfg.Channels) > 0) != loaded {
			t.Errorf("config %q has loaded = %t and %d channels, want loaded = %t", cfg.ID, a.channelsLoaded[cfg.ID], len(cfg.Channels), loaded)
		}
	}
}

func TestWave20LaneCSearchHydration(t *testing.T) {
	t.Run("restore lock and shutdown drain", func(t *testing.T) {
		a, cfgs, callbacks := wave20LaneCSearchApp(t)
		a.storeRestoreMu.Lock()
		unlock := sync.OnceFunc(a.storeRestoreMu.Unlock)
		defer unlock()
		a.startSearchHydration(cfgs)
		if a.waitStoreWrites(40 * time.Millisecond) {
			t.Error("shutdown drained while hydration was waiting for restore")
		}
		if len(callbacks) != 0 {
			t.Error("hydration dispatched while restore held the lock")
		}
		unlock()
		for range cfgs {
			wave20LaneCNextCallback(t, callbacks)()
		}
		wave20LaneCCheckHydration(t, a, cfgs, true)
	})

	t.Run("shutdown rejects every pending job", func(t *testing.T) {
		a, cfgs, callbacks := wave20LaneCSearchApp(t)
		if !a.waitStoreWrites(wave20LaneCWait) {
			t.Fatal("idle store did not drain")
		}
		a.startSearchHydration(cfgs)
		wave20LaneCCheckHydration(t, a, cfgs, false)
		if len(callbacks) != 0 {
			t.Error("hydration dispatched after the store tracker closed")
		}
	})

	t.Run("epoch changes before the read", func(t *testing.T) {
		a, cfgs, callbacks := wave20LaneCSearchApp(t)
		a.storeRestoreMu.Lock()
		a.startSearchHydration(cfgs)
		a.storeEpoch.Add(1)
		a.storeRestoreMu.Unlock()
		if !a.waitStoreWrites(wave20LaneCWait) {
			t.Fatal("stale worker did not drain")
		}
		wave20LaneCCheckHydration(t, a, cfgs, false)
		if len(callbacks) != 0 {
			t.Error("obsolete hydration queued a completion")
		}
	})

	t.Run("epoch changes after the read", func(t *testing.T) {
		a, cfgs, callbacks := wave20LaneCSearchApp(t)
		a.startSearchHydration(cfgs)
		queued := make([]func(), 0, len(cfgs))
		for range cfgs {
			queued = append(queued, wave20LaneCNextCallback(t, callbacks))
		}
		a.storeEpoch.Add(1)
		for _, finish := range queued {
			finish()
		}
		wave20LaneCCheckHydration(t, a, cfgs, false)

		pending := a.pendingSearchConfigs(cfgs)
		if len(pending) != len(cfgs) {
			t.Fatalf("%d configs are eligible for hydration after restore, want %d", len(pending), len(cfgs))
		}
		a.startSearchHydration(pending)
		for range cfgs {
			wave20LaneCNextCallback(t, callbacks)()
		}
		wave20LaneCCheckHydration(t, a, cfgs, true)
	})
}

func TestWave20LaneCBatchShortcuts(t *testing.T) {
	a := &app{activeTab: "home", batchSelectMode: true}
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	items := wave20LaneCChannels()
	a.setBatchSelected(items[0].EntryID(), true)
	open := true
	view := ui.NewTester(func(c *ui.Context) {
		homeGroupPopover(c).open = open
		a.bindChannelBatchShortcuts(c, items, false)
	}, 500, 320)

	view.Key(ui.Cmd, ui.KeyA)
	if len(a.batchSelected) != 1 || !a.batchSelected[items[0].EntryID()] {
		t.Errorf("Cmd+A changed selection with the popover open: %v", a.batchSelected)
	}
	view.Key(0, ui.KeyEscape)
	if !a.batchSelectMode || len(a.batchSelected) != 1 || !a.batchSelected[items[0].EntryID()] {
		t.Errorf("Escape changed batch mode or selection with the popover open: mode = %t, selected = %v", a.batchSelectMode, a.batchSelected)
	}

	open = false
	view.Frame()
	view.Key(ui.Cmd, ui.KeyA)
	if len(a.batchSelected) != 2 || !a.batchSelected[items[1].EntryID()] {
		t.Errorf("Cmd+A selected %v after the popover closed, want both channels", a.batchSelected)
	}
	view.Key(0, ui.KeyEscape)
	if a.batchSelectMode || len(a.batchSelected) != 0 {
		t.Errorf("Escape after the popover closed left batch mode = %t, selected = %v", a.batchSelectMode, a.batchSelected)
	}
}

func TestWave20LaneCBatchPopoverDismissal(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)
	a.settings.language = "简体中文"
	a.previewPaused = true
	a.batchSelectMode = true
	id := a.activeConfig().Channels[0].EntryID()
	a.setBatchSelected(id, true)
	view := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	if err := view.Click("频道分类筛选"); err != nil {
		t.Fatal(err)
	}
	if !view.Focused("搜索分类") {
		t.Fatal("the category popover did not take focus")
	}
	view.Key(ui.Cmd, ui.KeyA)
	view.Key(0, ui.KeyEscape)
	if view.HasText("编辑分类") {
		t.Error("Escape left the category popover open")
	}
	if !a.batchSelectMode || len(a.batchSelected) != 1 || !a.batchSelected[id] {
		t.Errorf("closing the popover changed batch mode or selection: mode = %t, selected = %v", a.batchSelectMode, a.batchSelected)
	}
}

func TestWave20LaneCAsyncReorderNotice(t *testing.T) {
	for _, tc := range []struct {
		name          string
		persistedType model.ConfigType
		mutationError error
		want          string
	}{
		{name: "missing SQLite row", want: "Failed to reorder channels: " + sql.ErrNoRows.Error()},
		{
			name:          "read-only SQLite row",
			persistedType: model.ConfigTypeRemote,
			want:          "Failed to reorder channels: Only local and blank configs support reordering channels",
		},
		{
			name:          "translated mutation error",
			persistedType: model.ConfigTypeBlank,
			mutationError: errors.New("目标配置不存在"),
			want:          "Target config does not exist",
		},
		{
			name:          "channel addition to read-only row",
			persistedType: model.ConfigTypeRemote,
			mutationError: errors.New("mutation must not run for a read-only config"),
			want:          "Only local and blank configs support manually adding channels",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openMemoryStore(t)
			cfg := &model.Config{ID: "test", Type: model.ConfigTypeBlank, Channels: wave20LaneCChannels()}
			a := &app{store: st}
			a.setConfigs([]*model.Config{cfg})
			a.settings.language = "English"
			callbacks := make(chan func(), 1)
			a.setWindowHooks(windowHooks{dispatch: func(fn func()) { callbacks <- fn }})
			if tc.persistedType != "" {
				// The cached row may still be writable when the drag ends even if SQLite has changed.
				persisted := *cfg
				persisted.Type = tc.persistedType
				if err := st.SaveConfig(&persisted); err != nil {
					t.Fatal(err)
				}
			}
			if tc.mutationError != nil {
				a.mutateStoredChannels(cfg.ID, func(*model.Config) error { return tc.mutationError }, nil)
			} else if !a.reorderListedChannels(cfg.ID, cfg.Channels, []int{1}, 0) {
				t.Fatal("drag did not queue a reorder")
			}
			wave20LaneCNextCallback(t, callbacks)()
			if len(a.pendingToasts) != 1 || a.pendingToasts[0].Type != "error" || a.pendingToasts[0].Title != tc.want {
				t.Errorf("toasts = %v, want one error %q", a.pendingToasts, tc.want)
			}
			if cfg.Channels[0].Name() != "News" {
				t.Error("failed reorder changed the cached channel order")
			}
		})
	}
}
