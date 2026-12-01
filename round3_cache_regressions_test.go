package main

import (
	"testing"
	"time"

	"binggantv/internal/browser"
	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/store"
)

func TestRound3CatalogReloadInvalidatesDerivedState(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &model.Config{ID: "live", Title: "Old title", Type: model.ConfigTypeLocal, Selected: true, CategoryList: []string{"Old group"},
		Channels: []model.Channel{{model.KeyName: "News", model.KeyGroupTitle: "Old group", model.KeyURL: "https://example.test/live"}}}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	fav := model.Favorite{Channel: model.Channel{model.KeyName: "Favorite", model.KeyGroupTitle: "Old group", model.KeyURL: "https://example.test/favorite"}}
	fav.Key = fav.Channel.RecomputeKey()
	if err := st.UpsertFavorite(fav); err != nil {
		t.Fatal(err)
	}
	a := &app{store: st, activeConfigID: cfg.ID, favSearchQuery: "old group"}
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	a.reloadFromStore()
	a.player.configID = cfg.ID
	desktop := &desktopMediaPowerState{}
	picker := &splitWindowState{pickerSource: 1, pickerQuery: "old group"}

	live := a.activeConfig()
	if got := desktop.nowPlayingAlbum(a); got != "Old title" {
		t.Fatalf("initial album = %q", got)
	}
	if got := a.toolbarFilterStatsFor(live).groupCounts["Old group"]; got != "1" {
		t.Fatalf("initial toolbar count = %q (config %+v)", got, live)
	}
	if len(a.favoritesChannelsProjection().items) != 1 || len(a.filteredSplitPickerEntries(picker)) != 1 {
		t.Fatal("initial favorite missing")
	}
	cfg.Title = "New title"
	cfg.Channels[0][model.KeyGroupTitle] = "New group"
	cfg.CategoryList = []string{"New group"}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	fav.Channel[model.KeyGroupTitle] = "New group"
	if err := st.UpsertFavorite(fav); err != nil {
		t.Fatal(err)
	}
	a.reloadAfterEditConfigConflict()
	if got := desktop.nowPlayingAlbum(a); got != "New title" {
		t.Errorf("album after reload = %q", got)
	}
	if got := a.toolbarFilterStatsFor(a.activeConfig()).groupCounts["New group"]; got != "1" {
		t.Errorf("toolbar count after reload = %q", got)
	}
	if len(a.favoritesChannelsProjection().items) != 0 {
		t.Error("Favorites retained the old group")
	}
	if len(a.filteredSplitPickerEntries(picker)) != 0 {
		t.Error("Split picker retained the old favorite group")
	}
}

func TestRound3ProbeKeyFollowsFavoriteAndSystemProxy(t *testing.T) {
	a := &app{}
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	ch := model.Channel{model.KeyName: "News", model.KeyURL: "https://example.test/live", model.KeyEntryID: "entry"}
	cached := func(ch model.Channel) string {
		a.pagesExtra().probeNetSig = a.pagesProbeNetSignature()
		return a.channelProbeCacheKeyCached(nil, ch, ch.EntryID())
	}
	t.Run("favorite edit", func(t *testing.T) {
		original := cached(ch)
		edited := ch.Clone()
		edited[model.KeyHTTPProxy] = "127.0.0.1:8888"
		a.favoritesRev++
		if got, want := cached(edited), a.channelProbeCacheKey(nil, edited); got != want || got == original {
			t.Fatalf("probe key after favorite edit = %q, want %q (was %q)", got, want, original)
		}
	})
	t.Run("system proxy", func(t *testing.T) {
		a.settings.useSystemHTTPProxy = true
		t.Setenv("HTTPS_PROXY", "http://127.0.0.1:8888")
		original := cached(ch)
		t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9999")
		if got, want := cached(ch), a.channelProbeCacheKey(nil, ch); got != want || got == original {
			t.Fatalf("probe key after environment change = %q, want %q (was %q)", got, want, original)
		}
	})
	t.Run("random user agent", func(t *testing.T) {
		a.uaSession = netx.NewUASession()
		randomized := ch.Clone()
		randomized[model.KeyHTTPUserAgent] = "UA-[0-9]{32}"
		original := cached(randomized)
		a.uaSession.Reset()
		if got, want := cached(randomized), a.channelProbeCacheKey(nil, randomized); got != want || got == original {
			t.Fatalf("probe key after user-agent reset = %q, want %q (was %q)", got, want, original)
		}
	})
}

func TestRound3SnifferChannelKeyFollowsResolvedLocale(t *testing.T) {
	previous := i18n.RuntimeSystemLocale()
	t.Cleanup(func() { i18n.SetRuntimeSystemLocale(previous) })
	a := &app{}
	a.settings.language = "跟随系统"
	tab := &browserTab{collector: browser.NewStreamCollector()}
	stream := browser.SniffedStream{URL: "file:///guide.m3u8", Kind: browser.StreamPrimary}
	browserAddSniffedStreamsLocked(tab, []browser.SniffedStream{stream})
	if got := len(tab.snifferDrawerEntries("")); got != 1 {
		t.Fatalf("card count = %d", got)
	}
	i18n.SetRuntimeSystemLocale("en-US")
	first := tab.snifferDrawerChannelKey(0, i18n.ResolveLanguage(a.settings.language))
	if want := a.browserChannelFromStream(stream).Key(); first != want {
		t.Fatalf("initial stream key = %q, want %q", first, want)
	}
	i18n.SetRuntimeSystemLocale("zh-CN")
	if got, want := tab.snifferDrawerChannelKey(0, i18n.ResolveLanguage(a.settings.language)), a.browserChannelFromStream(stream).Key(); got != want || got == first {
		t.Fatalf("localized stream key = %q, want %q (was %q)", got, want, first)
	}
}

func TestRound3NowPlayingProgrammeFollowsOverlapsAndClock(t *testing.T) {
	now := time.Now()
	boundary := now.Add(time.Minute)
	a := &app{}
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{
		{Title: "First", Start: now.Add(-time.Hour), Stop: now.Add(time.Hour)},
		{Title: "Second", Start: boundary, Stop: now.Add(2 * time.Hour)},
	}}
	state := &desktopMediaPowerState{}
	for _, tc := range []struct {
		at   time.Time
		want string
	}{{now, "First"}, {boundary, "Second"}, {now, "First"}} {
		if got := state.nowPlayingProgrammeTitle(a, tc.at); got != tc.want {
			t.Errorf("programme at %s = %q, want %q", tc.at.Format(time.RFC3339), got, tc.want)
		}
	}
}

func TestRound3QuickPlaySizeCacheUsesExactPaths(t *testing.T) {
	resetLocalVideoSizeCache()
	t.Cleanup(resetLocalVideoSizeCache)
	now := time.Now()
	plain := "video.mp4"
	spaced := plain + " "
	localVideoSizeMu.Lock()
	storeLocalVideoSizeLocked(plain, "1 MB", now, 1)
	storeLocalVideoSizeLocked(spaced, "2 MB", now, 2)
	localVideoSizeMu.Unlock()
	a := &app{localVideoHistory: []localVideoRecord{{Path: plain}}}
	if got := a.localVideoFileSizeLabel(spaced); got != "2 MB" {
		t.Errorf("size for the filename with a trailing space = %q, want 2 MB", got)
	}

	localVideoSizeMu.Lock()
	localVideoSizeCache[spaced] = localVideoSizeEntry{inflight: true, probeGen: 2}
	localVideoSizeMu.Unlock()
	a.pruneLocalVideoSizeCache()
	localVideoSizeMu.Lock()
	published := publishLocalVideoSizeLocked(spaced, "3 MB", now, 2)
	localVideoSizeMu.Unlock()
	if published {
		t.Error("an in-flight size probe was allowed to publish after its history entry was pruned")
	}
	if got := a.localVideoFileSizeLabel(plain); got != "1 MB" {
		t.Errorf("neighboring file lost its size label: %q", got)
	}
}

func TestRound3QueuedConfigReloadRejectsReplacedRow(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	initial := &model.Config{ID: "playlist", Title: "Initial", Type: model.ConfigTypeLocal}
	if err := st.SaveConfig(initial); err != nil {
		t.Fatal(err)
	}
	newer := cloneConfig(initial)
	newer.Title = "Queued"
	if err := st.SaveConfig(newer); err != nil {
		t.Fatal(err)
	}
	dispatch := make(chan func(), 1)
	a := &app{store: st, dispatchFn: func(fn func()) { dispatch <- fn }}
	a.setConfigs([]*model.Config{initial})
	a.reloadConfigFromStoreAsync(initial.ID, 0)
	var publish func()
	select {
	case publish = <-dispatch:
	case <-time.After(5 * time.Second):
		t.Fatal("config reload did not queue its result")
	}

	replacement := &model.Config{ID: initial.ID, Title: "Restored", Type: initial.Type}
	a.setConfigs([]*model.Config{replacement})
	publish()
	if got := a.findConfigByID(initial.ID); got != replacement || got.Title != "Restored" {
		t.Fatalf("queued reload replaced a newer catalog entry: %+v", got)
	}
}
