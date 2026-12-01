package main

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
)

func TestWave22LaneAChannelActionMenuTargetsClickedCard(t *testing.T) {
	for _, tc := range []struct {
		name, style, otherStyle string
	}{
		{"two-column list", "单列表", "简洁"},
		{"compact grid", "简洁", "单列表"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := []model.Channel{
				{model.KeyEntryID: "news", model.KeyName: "News", model.KeyURL: "https://example.test/news.m3u8"},
				{model.KeyEntryID: "sports", model.KeyName: "Sports", model.KeyURL: "https://example.test/sports.m3u8"},
			}
			a := &app{favoriteKeys: map[string]bool{items[1].Key(): true}}
			a.settings.language = "简体中文"
			a.settings.listStyle = tc.style
			t.Cleanup(func() { pagesExtraByApp.Delete(a) })
			proj := buildChannelProjection(items, 1, false)
			var cardGS, listGS, simpleGS ui.GridState
			var selected string
			cfgID := "playlist"
			view := ui.NewTester(func(c *ui.Context) {
				a.renderChannelsByStyle(c, cfgID, &proj, "home", &cardGS, &listGS, &simpleGS, &selected, false, false)
			}, 900, 540)

			first, second := "更多操作：News", "更多操作：Sports"
			if _, ok := view.Find(second); !ok {
				t.Fatal("the sibling menu button is missing from the grid")
			}
			if err := view.Click(first); err != nil {
				t.Fatal(err)
			}
			view.Frame()
			firstKey := a.channelMenuOpenKey
			if firstKey == "" || !view.HasText("添加到收藏") || view.HasText("取消收藏") {
				t.Fatalf("first card menu key = %q, visible text = %q", firstKey, view.Texts())
			}
			view.Key(0, ui.KeyEscape)
			if a.channelMenuOpenKey != "" || view.HasText("查看详情") {
				t.Fatalf("Escape left the first menu open with key %q", a.channelMenuOpenKey)
			}
			if !view.Focused(first) {
				t.Fatal("Escape did not return focus to the first menu button")
			}
			view.Key(0, ui.KeyDown)
			if a.channelMenuOpenKey != firstKey || !view.HasText("添加到收藏") || view.HasText("取消收藏") {
				t.Fatalf("keyboard opened menu with key %q, visible text = %q", a.channelMenuOpenKey, view.Texts())
			}
			if err := view.Click("查看详情"); err != nil {
				t.Fatal(err)
			}
			if !a.detailChModalOpen || a.detailCh.EntryID() != items[0].EntryID() {
				t.Fatalf("first menu opened details for %v", a.detailCh)
			}
			if err := view.Click(second); err != nil {
				t.Fatal(err)
			}
			secondKey := a.channelMenuOpenKey
			if secondKey == "" || secondKey == firstKey || !view.HasText("取消收藏") || view.HasText("添加到收藏") {
				t.Fatalf("sibling menu key = %q, first key = %q, visible text = %q", secondKey, firstKey, view.Texts())
			}

			a.settings.listStyle = tc.otherStyle
			view.Frame()
			if a.channelMenuOpenKey != "" || view.HasText("查看详情") {
				t.Fatalf("changing layout left the old menu open with key %q", a.channelMenuOpenKey)
			}
			if err := view.Click(second); err != nil {
				t.Fatal(err)
			}
			otherStyleKey := a.channelMenuOpenKey
			if otherStyleKey == "" || otherStyleKey == secondKey || !view.HasText("取消收藏") {
				t.Fatalf("same card in another layout has menu key %q, previous key %q", otherStyleKey, secondKey)
			}
			cfgID = "another-playlist"
			view.Frame()
			if a.channelMenuOpenKey != "" || view.HasText("查看详情") {
				t.Fatalf("changing config left the old menu open with key %q", a.channelMenuOpenKey)
			}
			if err := view.Click(second); err != nil {
				t.Fatal(err)
			}
			if key := a.channelMenuOpenKey; key == "" || key == otherStyleKey || !view.HasText("取消收藏") {
				t.Fatalf("same card ID in another config has menu key %q, previous key %q", key, otherStyleKey)
			}
		})
	}
}

func TestWave22LaneAAsyncHistoryGateErrorIsLocalized(t *testing.T) {
	for _, tc := range []struct{ language, want string }{
		{"简体中文", "应用正在退出"},
		{"en", "The app is quitting"},
	} {
		t.Run(tc.language, func(t *testing.T) {
			a := &app{store: openMemoryStore(t)}
			a.settings.language = tc.language
			a.setWindowHooks(windowHooks{dispatch: func(func()) {}})
			a.waitStoreWrites(0)
			for _, save := range []func(string) error{a.saveQuickPlayHistory, a.saveLocalVideoHistory} {
				if err := save(""); err == nil || err.Error() != tc.want {
					t.Errorf("closed async gate error = %v, want %q", err, tc.want)
				}
			}
			for _, key := range []string{kvKeyQuickPlayHist, kvKeyLocalVideoHist} {
				if got, found, err := a.store.GetSetting(key); found || err != nil {
					t.Errorf("refused async write for %s left value %q, found = %t, err = %v", key, got, found, err)
				}
			}
		})
	}
}

func TestWave22LaneASyncHistoryStoreBarriers(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
		seal func(*app)
	}{
		{"restore", "Importing...", func(a *app) { a.storeRestoreMu.Lock() }},
		{"shutdown started", "The app is quitting", func(a *app) { a.markShuttingDown() }},
		{"write gate closed", "The app is quitting", func(a *app) { a.waitStoreWrites(0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{store: openMemoryStore(t)}
			a.settings.language = "en"
			a.quickPlayHistory = []quickPlayRecord{{ID: "network", URL: "https://example.test/live.m3u8"}}
			a.localVideoHistory = []localVideoRecord{{Name: "local", Path: filepath.Join(t.TempDir(), "clip.mp4")}}
			writes := []struct {
				key  string
				save func(string) error
			}{
				{kvKeyQuickPlayHist, a.saveQuickPlayHistory},
				{kvKeyLocalVideoHist, a.saveLocalVideoHistory},
			}
			before := make(map[string]string, len(writes))
			for _, w := range writes {
				if err := w.save(""); err != nil {
					t.Fatalf("initial sync write for %s: %v", w.key, err)
				}
				value, found, err := a.store.GetSetting(w.key)
				if !found || err != nil {
					t.Fatalf("initial sync write for %s left found = %t, err = %v", w.key, found, err)
				}
				before[w.key] = value
			}
			a.quickPlayHistory = nil
			a.localVideoHistory = nil
			tc.seal(a)
			restoreLocked := tc.name == "restore"
			if restoreLocked {
				defer a.storeRestoreMu.Unlock()
			}
			// Exercise both independent saves while the other side holds the barrier.
			results := make(chan error, len(writes))
			for _, w := range writes {
				go func() { results <- w.save("History write failed: ") }()
			}
			for range writes {
				select {
				case err := <-results:
					if err == nil || err.Error() != tc.want {
						t.Errorf("blocked sync write error = %v, want %q", err, tc.want)
					}
				case <-time.After(time.Second):
					t.Fatal("sync history write waited on the store barrier")
				}
			}
			for _, w := range writes {
				if got, found, err := a.store.GetSetting(w.key); got != before[w.key] || !found || err != nil {
					t.Errorf("refused sync write for %s changed value to %q, found = %t, err = %v", w.key, got, found, err)
				}
			}
			if !restoreLocked {
				if !a.storeRestoreMu.TryLock() {
					t.Fatal("sync write refusal leaked a restore read lock")
				}
				a.storeRestoreMu.Unlock()
			}
		})
	}
}

func TestWave22LaneAHistoryActionsRollBackOnStoreRefusal(t *testing.T) {
	a := &app{store: openMemoryStore(t)}
	a.settings.language = "en"
	network := []quickPlayRecord{{ID: "saved", URL: "https://example.test/saved.m3u8"}}
	local := []localVideoRecord{{Path: filepath.Join(t.TempDir(), "saved.mp4"), LastPlaybackPosition: 12}}
	a.quickPlayHistory = slices.Clone(network)
	a.localVideoHistory = slices.Clone(local)
	a.markShuttingDown()

	a.recordQuickPlayHistory(quickPlayRecord{URL: "https://example.test/new.m3u8"})
	a.deleteQuickPlayRecord(network[0])
	a.deleteLocalVideoRecord(local[0].Path)
	a.updateLocalVideoPlaybackPosition(local[0].Path, 18)
	if !slices.Equal(a.quickPlayHistory, network) || !slices.Equal(a.localVideoHistory, local) {
		t.Fatalf("refused writes changed live history to %v / %v", a.quickPlayHistory, a.localVideoHistory)
	}
	var titles []string
	for _, toast := range a.pendingToasts {
		titles = append(titles, toast.Title)
	}
	want := []string{
		"Failed to save playback history: The app is quitting",
		"Failed to delete playback history: The app is quitting",
		"Failed to remove the video: The app is quitting",
	}
	if !slices.Equal(titles, want) {
		t.Errorf("refused write toasts = %q, want %q", titles, want)
	}
}
