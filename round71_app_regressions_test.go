package main

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/store"
	"github.com/egoist/mygo/ui"
)

func TestRound71QuickPlayHistoryKeepsRequestProfiles(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	base := quickPlayRecord{ID: "base", Name: "Stream", URL: "https://example.com/live.m3u8", UA: "Player A", Referer: "https://a.example/"}
	ua, referer := base, base
	ua.ID, ua.UA = "other-ua", "Player B"
	referer.ID, referer.Referer = "other-ref", "https://b.example/"
	credentials := base
	credentials.ID, credentials.URL = "other-account", "https://test@example.com/live.m3u8"
	for _, rec := range []quickPlayRecord{base, ua, referer, credentials, base} {
		a.recordQuickPlayHistory(rec)
	}
	if got := len(a.quickPlayHistory); got != 4 || a.quickPlayHistory[0].ID != base.ID {
		t.Errorf("quick play saved %d profiles, want 4 with the reused profile first", got)
	}

	// A persisted pre-fix fingerprint is identical for all three entries.
	legacy := "https://example.com/live.m3u8\x00\x00\x00"
	base.Fingerprint, ua.Fingerprint, referer.Fingerprint = legacy, legacy, legacy
	a.quickPlayHistory = []quickPlayRecord{base, ua, referer}
	if err := a.persistQuickPlayHistory(); err != nil {
		t.Fatal(err)
	}
	a.loadPersistedStateFromStore()
	if got := len(a.quickPlayHistory); got != 3 {
		t.Errorf("quick play loaded %d legacy profiles, want 3", got)
	}
}

func TestRound71ManualZapTakesAudioFromSplit(t *testing.T) {
	a, _, _ := round70TestApp(t, player.BackendSnapshot{State: "playing"})
	t.Cleanup(a.closeSplitRuntime)
	a.disableVideoOpen = true
	first := model.Channel{model.KeyName: "First", model.KeyURL: "https://example.com/first.m3u8"}
	second := model.Channel{model.KeyName: "Second", model.KeyURL: "https://example.com/second.m3u8"}
	a.player.channel = first
	a.player.playlist = []model.Channel{first, second}
	a.player.playing = true
	s := a.splitState()
	tile := newFakeNativePlayerSurface("split")
	s.slots[0] = splitSlot{channel: &first, nativeSurf: tile}
	a.muteMainPlayerForSplit()
	if !a.player.muted || splitNativeFakeMuted(tile) {
		t.Fatal("failed to give the split tile initial audio ownership")
	}

	a.switchPlayerChannel(1, true)
	if a.player.channel.Name() != "Second" || a.player.muted || !splitNativeFakeMuted(tile) {
		t.Fatalf("manual zap: channel=%q main muted=%v tile muted=%v", a.player.channel.Name(), a.player.muted, splitNativeFakeMuted(tile))
	}
}

func TestRound71MutedSplitRetryLeavesMainAudioPlaying(t *testing.T) {
	a, _, _ := round70TestApp(t, player.BackendSnapshot{State: "playing"})
	t.Cleanup(a.closeSplitRuntime)
	a.player.playing = true
	s := a.splitState()
	s.globalMuted = true
	ch := model.Channel{model.KeyURL: "https://example.com/stream.m3u8"}
	s.slots[0] = splitSlot{channel: &ch, errMsg: "failed"}
	old := splitSlotPlaybackFn
	t.Cleanup(func() { splitSlotPlaybackFn = old })
	started := false
	splitSlotPlaybackFn = func(_ *app, _ int, _ model.Channel) { started = true }

	a.retrySplitSlotPlayback(0)
	if !started || !s.globalMuted || a.player.muted || s.mutedMainPlayerBySplit {
		t.Fatalf("muted retry: started=%v split muted=%v main muted=%v auto-muted=%v", started, s.globalMuted, a.player.muted, s.mutedMainPlayerBySplit)
	}
}

func TestRound71BrowserBookmarkReadDoesNotBlockOrRetryEveryFrame(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "English"
	t.Cleanup(a.closeBrowserRuntime)
	updates := make(chan func(), 4)
	a.dispatchFn = func(fn func()) { updates <- fn }
	old := browserListBookmarks
	t.Cleanup(func() { browserListBookmarks = old })
	frameReturned := make(chan struct{})
	var calls atomic.Int32
	browserListBookmarks = func(*store.Store) ([]model.BrowserBookmark, error) {
		if calls.Add(1) == 1 {
			select {
			case <-frameReturned:
			case <-time.After(2 * time.Second):
				t.Error("the browser frame waited for the bookmark read")
			}
			return nil, errors.New("test database read failure")
		}
		return []model.BrowserBookmark{{RecordID: "test", Title: "Saved page", URL: "https://example.com/"}}, nil
	}
	applyUpdate := func() {
		t.Helper()
		select {
		case fn := <-updates:
			fn()
		case <-time.After(time.Second):
			t.Fatal("bookmark read did not publish a UI update")
		}
	}

	view := ui.NewTester(a.browserWindowView, 1050, 760)
	view.Frame()
	close(frameReturned)
	applyUpdate()
	view.Frame()
	view.Frame()
	if err := view.Click("Retry"); err != nil {
		t.Fatal(err)
	}
	applyUpdate()
	st := a.browserState()
	if !a.browserIsBookmarked(st, "https://example.com/") || calls.Load() != 2 {
		t.Fatalf("explicit retry did not load the bookmark after exactly two reads, reads=%d", calls.Load())
	}
}
