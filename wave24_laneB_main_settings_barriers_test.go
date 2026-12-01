package main

import (
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
)

const wave24LaneBTimeout = 3 * time.Second

func wave24LaneBLazyConfig(t *testing.T) (*app, *model.Config) {
	t.Helper()
	st := openMemoryStore(t)
	if err := st.SaveConfig(&model.Config{
		ID: "lazy", Title: "Lazy playlist", Type: model.ConfigTypeBlank,
		Channels: []model.Channel{{model.KeyName: "News", model.KeyURL: "https://example.test/news.m3u8"}},
	}); err != nil {
		t.Fatal(err)
	}
	summaries, err := st.ListConfigSummaries()
	if err != nil || len(summaries) != 1 || len(summaries[0].Channels) != 0 || summaries[0].ChannelCount != 1 {
		t.Fatalf("expected a lazy config summary with one saved channel, got %v (error %v)", summaries, err)
	}
	a := &app{store: st}
	a.settings.language = "en"
	a.setConfigs(summaries)
	return a, summaries[0]
}

func TestWave24LaneBLazyConfigReadBarriers(t *testing.T) {
	for _, barrier := range wave19LaneAStoreBarriers {
		t.Run(barrier.name, func(t *testing.T) {
			a, cfg := wave24LaneBLazyConfig(t)
			before := *cfg
			barrier.block(t, a)
			want := "The app is quitting"
			if barrier.name == "restore" {
				want = "Importing..."
			}
			if err := a.ensureConfigChannelsLoadedErr(cfg.ID); err == nil || err.Error() != want {
				t.Errorf("hydrate error = %v, want %q", err, want)
			}
			if !reflect.DeepEqual(*cfg, before) || a.channelsLoaded != nil {
				t.Error("refused hydration changed the config or initialized the loaded-channel map")
			}
			if len(a.pendingToasts) != 0 {
				t.Errorf("refused hydration queued a toast: %v", a.pendingToasts)
			}
		})
	}

	t.Run("after restore unlocks", func(t *testing.T) {
		a, cfg := wave24LaneBLazyConfig(t)
		a.storeRestoreMu.Lock()
		err := a.ensureConfigChannelsLoadedErr(cfg.ID)
		a.storeRestoreMu.Unlock()
		if err == nil {
			t.Error("hydration was accepted while the restore lock was held")
		}
		if err := a.ensureConfigChannelsLoadedErr(cfg.ID); err != nil {
			t.Fatal(err)
		}
		if !a.channelsLoaded[cfg.ID] || len(cfg.Channels) != 1 || cfg.Channels[0].Name() != "News" {
			t.Errorf("hydration missed the saved channel: %v", cfg.Channels)
		}
	})
}

func TestWave24LaneBNestedHydrationWithQueuedRestore(t *testing.T) {
	a, cfg := wave24LaneBLazyConfig(t)
	finish, err := a.beginUIStoreWrite("保存失败：")
	if err != nil {
		t.Fatal(err)
	}
	defer finish()

	acquired := make(chan struct{})
	go func() {
		a.storeRestoreMu.Lock()
		a.storeRestoreMu.Unlock()
		close(acquired)
	}()
	// The outer read lock is still held. A rejected probe proves the writer
	// has queued, so the nested read would fail if it tried to relock.
	deadline := time.Now().Add(wave24LaneBTimeout)
	for a.storeRestoreMu.TryRLock() {
		a.storeRestoreMu.RUnlock()
		if time.Now().After(deadline) {
			t.Fatal("restore writer did not queue")
		}
		runtime.Gosched()
	}
	if err := a.ensureConfigChannelsLoadedErr(cfg.ID); err != nil {
		t.Fatalf("hydrate inside the admitted write: %v", err)
	}
	if !a.channelsLoaded[cfg.ID] || len(cfg.Channels) != 1 {
		t.Fatal("nested hydration missed the saved channel")
	}
	select {
	case <-acquired:
		t.Fatal("nested hydration released the restore lock held by the write")
	default:
	}
	finish()
	select {
	case <-acquired:
	case <-time.After(wave24LaneBTimeout):
		t.Fatal("the restore writer could not acquire its lock after the write finished")
	}
	if !a.waitStoreWrites(wave24LaneBTimeout) {
		t.Fatal("shutdown could not drain the completed write")
	}
}

func TestWave24LaneBNestedHydrationDuringShutdown(t *testing.T) {
	a, cfg := wave24LaneBLazyConfig(t)
	finish, err := a.beginUIStoreWrite("保存失败：")
	if err != nil {
		t.Fatal(err)
	}
	defer finish()

	a.markShuttingDown()
	if a.waitStoreWrites(time.Millisecond) {
		t.Fatal("shutdown drained while the outer write was active")
	}
	if err := a.ensureConfigChannelsLoadedErr(cfg.ID); err != nil {
		t.Fatalf("hydrate inside the write already admitted before shutdown: %v", err)
	}
	if !a.channelsLoaded[cfg.ID] || len(cfg.Channels) != 1 {
		t.Fatal("nested hydration missed the saved channel")
	}
	finish()
	if !a.waitStoreWrites(wave24LaneBTimeout) {
		t.Fatal("shutdown could not drain after the outer write finished")
	}
}

func TestWave24LaneBSettingsRecentHistoryReadBarriers(t *testing.T) {
	for _, state := range []string{"ready", "restore", "shutdown", "closed write gate"} {
		t.Run(state, func(t *testing.T) {
			st := openMemoryStore(t)
			for _, name := range []string{"News", "Sports", "Music"} {
				ch := model.Channel{model.KeyName: name, model.KeyURL: "https://example.test/" + name + ".m3u8"}
				if err := st.RecordRecentlyPlayed("playlist", ch, 3); err != nil {
					t.Fatal(err)
				}
			}
			history, err := st.ListRecentlyPlayed(3)
			if err != nil || len(history) != 3 {
				t.Fatalf("recent history fixture has %d rows (error %v)", len(history), err)
			}
			a := &app{store: st, settings: defaultUISettings()}
			a.settings.language = "en"
			a.settings.showRecently = true
			a.settings.recentlyMax = 1
			a.settingsSubSheet = "tabbar"
			a.recentPlayed = append([]model.RecentlyPlay(nil), history[:1]...)
			view := ui.NewTester(a.settingsWindowView, 960, 900)

			var unlockRestore func()
			switch state {
			case "restore":
				a.suspendUIStatePersist()
				defer a.resumeUIStatePersist(true)
				a.storeRestoreMu.Lock()
				unlockRestore = sync.OnceFunc(a.storeRestoreMu.Unlock)
				defer unlockRestore()
			case "shutdown":
				a.markShuttingDown()
			case "closed write gate":
				a.waitStoreWrites(0)
			}
			increaseLimit := func(want int) {
				t.Helper()
				if err := view.Click("Increase"); err != nil {
					t.Fatal(err)
				}
				view.Frame()
				if a.settings.recentlyMax != float64(want) {
					t.Fatalf("recent history limit = %v, want %d", a.settings.recentlyMax, want)
				}
			}
			increaseLimit(2)
			wantCount := 1
			if state == "ready" {
				wantCount = 2
			}
			if !reflect.DeepEqual(a.recentPlayed, history[:wantCount]) {
				t.Errorf("recent history has %d rows, want the newest %d saved rows", len(a.recentPlayed), wantCount)
			}
			if unlockRestore != nil {
				unlockRestore()
				increaseLimit(3)
				if !reflect.DeepEqual(a.recentPlayed, history) {
					t.Errorf("recent history did not expand after restore: %v", a.recentPlayed)
				}
			}
		})
	}
}
