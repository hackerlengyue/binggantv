package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/store"
)

func wave17LaneBReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for refresh or mutation")
		var zero T
		return zero
	}
}

func wave17LaneBNoCompletion(t *testing.T, jobs <-chan func()) {
	t.Helper()
	select {
	case <-jobs:
		t.Error("worker queued a completion while SQLite access should be blocked or skipped")
	case <-time.After(50 * time.Millisecond):
	}
}

func wave17LaneBConfig(id string, kind model.ConfigType, name string) *model.Config {
	return &model.Config{ID: id, Title: id, Type: kind, Channels: []model.Channel{
		{model.KeyName: name, model.KeyURL: "https://example.test/" + id + ".m3u8"},
	}}
}

func wave17LaneBApp(t *testing.T, configs ...*model.Config) (*app, <-chan func()) {
	t.Helper()
	st := openMemoryStore(t)
	a := &app{store: st, settings: defaultUISettings()}
	a.settings.language = "English"
	a.settings.useSystemHTTPProxy = false
	a.settings.useCustomProxy = false
	t.Cleanup(func() {
		if !a.waitStoreWrites(5 * time.Second) {
			t.Error("worker did not leave the shutdown write barrier")
		}
		a.closePooledProxyClients(true)
	})
	jobs := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	live := make([]*model.Config, 0, len(configs))
	for i, cfg := range configs {
		cfg.Seq = i
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		live = append(live, wave17LaneBGet(t, st, cfg.ID))
		a.markConfigChannelsLoaded(cfg.ID)
	}
	a.setConfigs(live)
	return a, jobs
}

func wave17LaneBGet(t *testing.T, st *store.Store, id string) *model.Config {
	t.Helper()
	cfg, err := st.GetConfig(id)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func wave17LaneBPlaylist(t *testing.T) (string, <-chan struct{}, func()) {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	markStarted := sync.OnceFunc(func() { close(started) })
	unblock := sync.OnceFunc(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		markStarted()
		select {
		case <-release:
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,Refreshed\nhttps://example.test/refreshed.m3u8\n")
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		unblock()
		srv.Close()
	})
	return srv.URL + "/playlist.m3u", started, unblock
}

func wave17LaneBAssertStaleRefreshCleared(t *testing.T, a *app) {
	t.Helper()
	if a.busyMessage != "" || len(a.pendingToasts) != 0 || len(a.scopedNotices) != 0 {
		t.Errorf("stale refresh left busy = %q, global notices = %v, scoped notices = %v",
			a.busyMessage, a.pendingToasts, a.scopedNotices)
	}
}

func TestWave17LaneBRefreshCommitsWaitForRestore(t *testing.T) {
	for _, path := range []string{"manual source", "manual merge member", "manual merge target", "auto source", "auto merge target"} {
		t.Run(path, func(t *testing.T) {
			for _, stale := range []bool{false, true} {
				name := "current epoch"
				if stale {
					name = "restore advanced epoch"
				}
				t.Run(name, func(t *testing.T) {
					member := wave17LaneBConfig("member", model.ConfigTypeBlank, "Original member")
					merge := wave17LaneBConfig("merge", model.ConfigTypeMerge, "Original merge")
					merge.MergeSourceIDs = []string{member.ID}
					mergeOnly := strings.HasSuffix(path, "merge target")
					var started <-chan struct{}
					release := func() {}
					if !mergeOnly {
						member.Type = model.ConfigTypeRemote
						member.RemoteURL, started, release = wave17LaneBPlaylist(t)
					}
					a, jobs := wave17LaneBApp(t, member, merge)
					defer release()
					memberBefore := wave17LaneBGet(t, a.store, member.ID)
					mergeBefore := wave17LaneBGet(t, a.store, merge.ID)

					target := a.findConfigByID(member.ID)
					if strings.Contains(path, "merge") {
						target = a.findConfigByID(merge.ID)
					}
					start := func() {
						if strings.HasPrefix(path, "auto") {
							a.refreshConfigIDsWithContextAsync(context.Background(), []string{target.ID}, true)
						} else {
							a.refreshConfigAsync(target)
						}
					}

					if !mergeOnly {
						start()
						wave17LaneBReceive(t, started)
						if !a.storeRestoreMu.TryLock() {
							t.Fatal("refresh held the restore lock during HTTP")
						}
					} else {
						a.storeRestoreMu.Lock()
					}
					func() {
						defer a.storeRestoreMu.Unlock()
						if mergeOnly {
							start()
						}
						release()
						wave17LaneBNoCompletion(t, jobs)
						for _, before := range []*model.Config{memberBefore, mergeBefore} {
							if got := wave17LaneBGet(t, a.store, before.ID); !reflect.DeepEqual(got, before) {
								t.Errorf("%s was written while restore held the lock", before.ID)
							}
						}
						if stale {
							// A restore can preserve these rows and their CAS revisions
							// while advancing the global store epoch.
							a.storeEpoch.Add(1)
						}
					}()
					// A broken worker may already have dispatched while the lock was
					// held. Its early dispatch is reported above.
					if t.Failed() {
						return
					}
					wave17LaneBReceive(t, jobs)()
					if a.busyMessage != "" {
						t.Errorf("refresh left busy = %q", a.busyMessage)
					}
					if stale {
						wave17LaneBAssertStaleRefreshCleared(t, a)
						for _, before := range []*model.Config{memberBefore, mergeBefore} {
							got := wave17LaneBGet(t, a.store, before.ID)
							live := a.findConfigByID(before.ID)
							if !reflect.DeepEqual(got, before) || live.Rev != before.Rev || live.Channels[0].Name() != before.Channels[0].Name() {
								t.Errorf("stale refresh changed %s in SQLite or memory", before.ID)
							}
						}
						return
					}
					wantName := "Refreshed"
					if mergeOnly {
						wantName = "Original member"
					}
					got := wave17LaneBGet(t, a.store, target.ID)
					if got.Rev != target.Rev || got.Channels[0].Name() != wantName || target.Channels[0].Name() != wantName {
						t.Errorf("refresh of %s did not land in SQLite and memory", target.ID)
					}
				})
			}
		})
	}
}

func TestWave17LaneBQueuedRefreshDoesNotPublishOrStartMergeAfterRestore(t *testing.T) {
	for _, path := range []string{"manual", "auto stage 1", "auto stage 2"} {
		t.Run(path, func(t *testing.T) {
			member := wave17LaneBConfig("member", model.ConfigTypeBlank, "Original member")
			merge := wave17LaneBConfig("merge", model.ConfigTypeMerge, "Original merge")
			merge.MergeSourceIDs = []string{member.ID}
			target := merge
			wantRefresh := "Original member"
			if path != "auto stage 2" {
				url, _, release := wave17LaneBPlaylist(t)
				release()
				member.Type, member.RemoteURL = model.ConfigTypeRemote, url
				target, wantRefresh = member, "Refreshed"
			}
			a, jobs := wave17LaneBApp(t, member, merge)
			backup, err := a.store.ExportBackup()
			if err != nil {
				t.Fatal(err)
			}
			live := a.findConfigByID(target.ID)
			switch path {
			case "manual":
				a.refreshConfigAsync(live)
			case "auto stage 1":
				a.refreshConfigIDsWithContextAsync(context.Background(), []string{member.ID, merge.ID}, true)
			case "auto stage 2":
				a.refreshConfigIDsWithContextAsync(context.Background(), []string{merge.ID}, true)
			}
			complete := wave17LaneBReceive(t, jobs)
			if got := wave17LaneBGet(t, a.store, target.ID); got.Channels[0].Name() != wantRefresh {
				t.Fatal("refresh did not commit before its UI completion was queued")
			}
			if _, err := a.restoreBackup(a.store, backup, store.BackupRestoreReplace); err != nil {
				t.Fatal(err)
			}
			mergeRev := wave17LaneBGet(t, a.store, merge.ID).Rev
			complete() // Deliver the old completion before the restore UI applies its snapshot.
			wave17LaneBAssertStaleRefreshCleared(t, a)
			if live.Channels[0].Name() != target.Channels[0].Name() {
				t.Error("old refresh completed into memory after restore")
			}
			if !a.waitStoreWrites(5 * time.Second) {
				t.Fatal("refresh did not leave the shutdown write barrier")
			}
			select {
			case <-jobs:
				t.Error("stale completion queued another worker result")
			default:
			}
			if got := wave17LaneBGet(t, a.store, merge.ID); got.Rev != mergeRev || got.Channels[0].Name() != "Original merge" {
				t.Error("stale stage 1 completion changed the restored merge")
			}
		})
	}
}

func TestWave17LaneBReloadSerializesAndDropsStaleSnapshot(t *testing.T) {
	for _, mode := range []string{"current", "restore before read", "restore before callback"} {
		t.Run(mode, func(t *testing.T) {
			cfg := wave17LaneBConfig("reload", model.ConfigTypeBlank, "Original")
			a, jobs := wave17LaneBApp(t, cfg)
			current := a.findConfigByID(cfg.ID)
			newer := cloneConfig(current)
			newer.Channels[0][model.KeyName] = "Newer"
			if err := a.store.SaveConfig(newer); err != nil {
				t.Fatal(err)
			}
			func() {
				a.storeRestoreMu.Lock()
				defer a.storeRestoreMu.Unlock()
				a.reloadConfigFromStoreAsync(cfg.ID, current.Rev+1)
				wave17LaneBNoCompletion(t, jobs)
				if mode == "restore before read" {
					a.storeEpoch.Add(1)
				}
			}()
			if t.Failed() {
				return
			}
			if mode == "restore before read" {
				wave17LaneBNoCompletion(t, jobs)
			} else {
				complete := wave17LaneBReceive(t, jobs)
				if mode == "restore before callback" {
					a.storeRestoreMu.Lock()
					a.storeEpoch.Add(1)
					a.storeRestoreMu.Unlock()
				}
				complete()
			}
			want := "Original"
			if mode == "current" {
				want = "Newer"
			}
			if got := current.Channels[0].Name(); got != want {
				t.Errorf("live channel = %q, want %q", got, want)
			}
		})
	}
}

func TestWave17LaneBSyncMutationsRejectUnavailableStore(t *testing.T) {
	for _, blocked := range []string{"shutdown", "restore", "writes closed"} {
		t.Run(blocked, func(t *testing.T) {
			for _, operation := range []string{"move config", "delete favorites", "drag favorites", "drag configs", "config CAS"} {
				t.Run(operation, func(t *testing.T) {
					first := wave17LaneBConfig("first", model.ConfigTypeBlank, "First")
					second := wave17LaneBConfig("second", model.ConfigTypeBlank, "Second")
					a, _ := wave17LaneBApp(t, first, second)
					for _, cfg := range a.configs {
						if err := a.toggleFavoriteFromConfig(cfg, cfg.Channels[0]); err != nil {
							t.Fatal(err)
						}
					}
					a.pendingToasts = nil
					cfg := a.findConfigByID(first.ID)
					favsBefore, err := a.store.ListFavorites()
					if err != nil {
						t.Fatal(err)
					}
					cfgsBefore, err := a.store.ListConfigs()
					if err != nil {
						t.Fatal(err)
					}
					favRev, viewRev := a.favoritesRev, a.configsViewRev
					switch blocked {
					case "shutdown":
						a.markShuttingDown()
					case "restore":
						a.storeRestoreMu.Lock()
						defer a.storeRestoreMu.Unlock()
					case "writes closed":
						a.waitStoreWrites(0)
					}
					var writeErr error
					switch operation {
					case "move config":
						a.moveConfigOrder(first.ID, 1)
					case "delete favorites":
						writeErr = a.batchDeleteFavorites([]string{favsBefore[0].Key})
					case "drag favorites":
						listed := []model.Channel{a.favorites[0].Channel, a.favorites[1].Channel}
						if a.reorderListedFavorites(listed, []int{0}, 2) {
							t.Error("favorite drag accepted a blocked write")
						}
					case "drag configs":
						if a.reorderListedConfigs(a.configs, []int{0}, 2) {
							t.Error("config drag accepted a blocked write")
						}
					case "config CAS":
						delete(a.channelsLoaded, cfg.ID)
						writeErr = a.commitConfigMutationCAS(cfg, func(cp *model.Config) error {
							t.Error("blocked CAS invoked its mutation")
							cp.Title = "Unexpected write"
							return nil
						})
						if a.channelsLoaded[cfg.ID] {
							t.Error("blocked CAS hydrated the live config")
						}
					}
					want := "The app is quitting"
					if blocked == "restore" {
						want = "Importing..."
						if len(a.pendingToasts) != 1 || a.pendingToasts[0].Type != "error" || !strings.Contains(a.pendingToasts[0].Title, want) {
							t.Errorf("restore busy notice = %v, want a localized error", a.pendingToasts)
						}
					}
					if operation == "delete favorites" || operation == "config CAS" {
						if writeErr == nil || !strings.Contains(writeErr.Error(), want) {
							t.Errorf("write error = %v, want %q", writeErr, want)
						}
					}
					if blocked == "writes closed" {
						if !a.storeRestoreMu.TryLock() {
							t.Error("rejected write leaked the restore read lock")
						} else {
							a.storeRestoreMu.Unlock()
						}
					}
					if a.configs[0] != cfg || cfg.Title != first.Title || cfg.Seq != 0 || a.configsViewRev != viewRev ||
						!reflect.DeepEqual(a.favorites, favsBefore) || a.favoritesRev != favRev {
						t.Error("blocked write changed the config or favorite state in memory")
					}
					cfgs, err := a.store.ListConfigs()
					if err != nil || !reflect.DeepEqual(cfgs, cfgsBefore) {
						t.Errorf("blocked write changed SQLite configs, error = %v", err)
					}
					favs, err := a.store.ListFavorites()
					if err != nil || !reflect.DeepEqual(favs, favsBefore) {
						t.Errorf("blocked write changed SQLite favorites, error = %v", err)
					}
				})
			}
		})
	}
}

func TestWave17LaneBAsyncChannelMutationFinishesWithRestoreWaiting(t *testing.T) {
	cfg := wave17LaneBConfig("async", model.ConfigTypeBlank, "Original")
	a, jobs := wave17LaneBApp(t, cfg)
	entered, release, restored := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	a.mutateStoredChannels(cfg.ID, func(cp *model.Config) error {
		close(entered)
		<-release
		cp.Channels[0][model.KeyName] = "Edited"
		return nil
	}, nil)
	wave17LaneBReceive(t, entered)
	go func() {
		a.storeRestoreMu.Lock()
		a.storeRestoreMu.Unlock()
		close(restored)
	}()
	deadline := time.After(5 * time.Second)
	for a.storeRestoreMu.TryRLock() {
		a.storeRestoreMu.RUnlock()
		select {
		case <-deadline:
			t.Fatal("restore did not queue behind the async writer")
		case <-time.After(time.Millisecond):
		}
	}
	unblock()
	wave17LaneBReceive(t, restored)
	wave17LaneBReceive(t, jobs)()
	if live := a.findConfigByID(cfg.ID); live.Channels[0].Name() != "Edited" ||
		wave17LaneBGet(t, a.store, cfg.ID).Channels[0].Name() != "Edited" {
		t.Error("async channel edit did not commit and publish with a waiting restore")
	}
}

func TestWave17LaneBFavoriteNoticesMatchLocaleQuotes(t *testing.T) {
	for _, tc := range []struct{ language, added, removed string }{
		{"English", "Favorited “Channel”", "Unfavorited “Channel”"},
		{"Deutsch", "Als Favorit gespeichert «Channel»", "Aus Favoriten entfernt «Channel»"},
		{"简体中文", "已收藏「Channel」", "已取消收藏「Channel」"},
	} {
		t.Run(tc.language, func(t *testing.T) {
			a, _ := wave17LaneBApp(t)
			a.settings.language = tc.language
			ch := model.Channel{model.KeyName: "Channel", model.KeyURL: "https://example.test/live.m3u8"}
			for _, want := range []string{tc.added, tc.removed} {
				a.pendingToasts = nil
				if err := a.toggleFavoriteFromConfig(nil, ch); err != nil {
					t.Fatal(err)
				}
				if len(a.pendingToasts) != 1 || a.pendingToasts[0].Title != want {
					t.Errorf("notice = %v, want %q", a.pendingToasts, want)
				}
			}
		})
	}
}
