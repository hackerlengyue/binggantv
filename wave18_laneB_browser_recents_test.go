package main

import (
	"testing"
	"testing/synctest"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/store"
)

const (
	wave18LaneBOldBookmarkURL      = "https://example.test/old"
	wave18LaneBRestoredBookmarkURL = "https://example.test/restored"
)

func wave18LaneBDispatch(a *app) <-chan func() {
	jobs := make(chan func(), 4)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	return jobs
}

func wave18LaneBBookmarkCompletion(t *testing.T, jobs <-chan func()) func() {
	t.Helper()
	synctest.Wait()
	select {
	case fn := <-jobs:
		return fn
	default:
		t.Fatal("no bookmark completion was queued")
		return nil
	}
}

func TestWave18LaneBBookmarkMutationAbortedByRestore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &app{store: openMemoryStore(t)}
		st := &browserWindowState{}
		jobs := wave18LaneBDispatch(a)
		if _, err := a.store.UpsertBrowserBookmark(model.BrowserBookmark{URL: wave18LaneBRestoredBookmarkURL}); err != nil {
			t.Fatal(err)
		}
		backup, err := a.store.ExportBackup()
		if err != nil {
			t.Fatal(err)
		}
		if err := a.store.RemoveBrowserBookmarkByURL(wave18LaneBRestoredBookmarkURL); err != nil {
			t.Fatal(err)
		}

		mutated := false
		func() {
			a.storeRestoreMu.Lock()
			defer a.storeRestoreMu.Unlock()
			a.runBrowserBookmarkMutation(st, "failed", "saved", func(db *store.Store) error {
				mutated = true
				return db.RemoveBrowserBookmarkByURL(wave18LaneBRestoredBookmarkURL)
			})
			if !st.bookmarkWriting || mutated {
				t.Fatal("bookmark mutation did not wait behind restore")
			}
			if _, err := a.store.ImportBackup(backup, store.BackupRestoreReplace); err != nil {
				t.Fatal(err)
			}
			a.storeEpoch.Add(1)
			a.refreshBrowserBookmarks(st)
			if st.bookmarkWriting || !st.bookmarkLoading {
				t.Error("restored refresh was blocked by the obsolete write")
			}
		}()
		synctest.Wait()
		if mutated || len(jobs) != 1 {
			t.Fatal("expected only the restored refresh to queue a completion")
		}

		wave18LaneBBookmarkCompletion(t, jobs)()
		if st.bookmarkWriting || st.bookmarkLoading || !st.bookmarksLoaded ||
			!a.browserIsBookmarked(st, wave18LaneBRestoredBookmarkURL) {
			t.Fatal("bookmark refresh did not recover the restored bookmark")
		}
	})
}

func TestWave18LaneBBookmarkMutationUnavailableStore(t *testing.T) {
	for _, when := range []string{"no store", "before admission", "writes closed", "while queued", "before UI completion"} {
		t.Run(when, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &app{}
				if when != "no store" {
					a.store = openMemoryStore(t)
				}
				st := &browserWindowState{}
				jobs := wave18LaneBDispatch(a)
				if when == "before admission" {
					a.markShuttingDown()
				}
				if when == "writes closed" {
					a.waitStoreWrites(0)
				}
				mutated := false
				func() {
					if when == "while queued" {
						a.storeRestoreMu.Lock()
						defer a.storeRestoreMu.Unlock()
					}
					a.runBrowserBookmarkMutation(st, "failed", "saved", func(*store.Store) error {
						mutated = true
						return nil
					})
					if when == "while queued" {
						a.markShuttingDown()
					}
				}()
				synctest.Wait()
				if when == "before UI completion" {
					complete := wave18LaneBBookmarkCompletion(t, jobs)
					a.markShuttingDown()
					complete()
				}
				if mutated != (when == "before UI completion") {
					t.Errorf("mutation ran = %t during %s", mutated, when)
				}
				if st.bookmarkWriting || st.bookmarkLoading || len(jobs) != 0 {
					t.Error("aborted mutation left work pending")
				}
			})
		})
	}
}

func TestWave18LaneBBookmarkRefreshAcrossRestore(t *testing.T) {
	for _, when := range []string{"before read", "before publication", "with newer refresh"} {
		t.Run(when, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &app{store: openMemoryStore(t)}
				st := &browserWindowState{}
				jobs := wave18LaneBDispatch(a)
				if _, err := a.store.UpsertBrowserBookmark(model.BrowserBookmark{URL: wave18LaneBRestoredBookmarkURL}); err != nil {
					t.Fatal(err)
				}
				backup, err := a.store.ExportBackup()
				if err != nil {
					t.Fatal(err)
				}
				if err := a.store.RemoveBrowserBookmarkByURL(wave18LaneBRestoredBookmarkURL); err != nil {
					t.Fatal(err)
				}
				if _, err := a.store.UpsertBrowserBookmark(model.BrowserBookmark{URL: wave18LaneBOldBookmarkURL}); err != nil {
					t.Fatal(err)
				}
				previousList := browserListBookmarks
				t.Cleanup(func() { browserListBookmarks = previousList })
				reads := 0
				browserListBookmarks = func(db *store.Store) ([]model.BrowserBookmark, error) {
					reads++
					if a.storeRestoreMu.TryLock() {
						a.storeRestoreMu.Unlock()
						t.Error("bookmark list read did not hold the restore read lock")
					}
					return db.ListBrowserBookmarks()
				}

				var stale func()
				if when != "before read" {
					a.refreshBrowserBookmarks(st)
					stale = wave18LaneBBookmarkCompletion(t, jobs)
				}
				func() {
					a.storeRestoreMu.Lock()
					defer a.storeRestoreMu.Unlock()
					if when == "before read" {
						a.refreshBrowserBookmarks(st)
					}
					if _, err := a.store.ImportBackup(backup, store.BackupRestoreReplace); err != nil {
						t.Fatal(err)
					}
					a.storeEpoch.Add(1)
				}()
				if when == "before read" {
					stale = wave18LaneBBookmarkCompletion(t, jobs)
					if reads != 0 {
						t.Errorf("obsolete refresh read the store %d times", reads)
					}
				}
				newer := when == "with newer refresh"
				if newer {
					a.refreshBrowserBookmarks(st)
				}
				stale()
				if st.bookmarkLoading != newer || st.bookmarksLoaded ||
					a.browserIsBookmarked(st, wave18LaneBOldBookmarkURL) {
					t.Fatal("obsolete refresh published rows or changed the wrong loading state")
				}
				if !newer {
					a.refreshBrowserBookmarks(st)
				}
				wave18LaneBBookmarkCompletion(t, jobs)()
				if st.bookmarkLoading || !st.bookmarksLoaded ||
					a.browserIsBookmarked(st, wave18LaneBOldBookmarkURL) ||
					!a.browserIsBookmarked(st, wave18LaneBRestoredBookmarkURL) {
					t.Fatal("latest refresh did not publish the restored bookmark list")
				}
			})
		})
	}
}

func TestWave18LaneBRecentlyPlayedStoreBarriers(t *testing.T) {
	for _, blocked := range []string{"restore", "shutdown", "writes closed", "available"} {
		t.Run(blocked, func(t *testing.T) {
			db := openMemoryStore(t)
			old := model.Channel{model.KeyName: "Previous", model.KeyURL: "https://example.test/previous.m3u8"}
			next := model.Channel{model.KeyName: "Next", model.KeyURL: "https://example.test/next.m3u8"}
			cfg := &model.Config{ID: "config", Title: "Config", Type: model.ConfigTypeBlank, LastPlay: old}
			if err := db.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			if err := db.RecordRecentlyPlayed(cfg.ID, old, 10); err != nil {
				t.Fatal(err)
			}
			a := &app{store: db, configs: []*model.Config{cfg}}
			switch blocked {
			case "restore":
				done := make(chan struct{})
				returned := func() bool {
					a.storeRestoreMu.Lock()
					defer a.storeRestoreMu.Unlock()
					go func() {
						a.recordRecentlyPlayed(cfg.ID, next)
						close(done)
					}()
					select {
					case <-done:
						return true
					case <-time.After(time.Second):
						return false
					}
				}()
				if !returned {
					<-done
					t.Fatal("recordRecentlyPlayed blocked behind the store barrier")
				}
			case "shutdown":
				a.markShuttingDown()
				a.recordRecentlyPlayed(cfg.ID, next)
			case "writes closed":
				a.waitStoreWrites(0)
				a.recordRecentlyPlayed(cfg.ID, next)
			default:
				a.recordRecentlyPlayed(cfg.ID, next)
			}
			if !a.storeRestoreMu.TryLock() {
				t.Fatal("recordRecentlyPlayed leaked the restore read lock")
			}
			a.storeRestoreMu.Unlock()

			wantURL, wantLen := old.URL(), 1
			if blocked == "available" {
				wantURL, wantLen = next.URL(), 2
			}
			saved, err := db.GetConfig(cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got := saved.LastPlay.URL(); got != wantURL {
				t.Errorf("persisted last play = %q, want %q", got, wantURL)
			}
			list, err := db.ListRecentlyPlayed(10)
			if err != nil || len(list) != wantLen || list[0].Channel.URL() != wantURL {
				t.Errorf("persisted recents = %v, error = %v, want %d entries led by %q", list, err, wantLen, wantURL)
			}
			if len(a.pendingToasts) != 0 {
				t.Error("recordRecentlyPlayed showed a toast")
			}
		})
	}
}
