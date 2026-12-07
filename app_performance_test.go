package main

import (
	"strconv"
	"testing"
	"time"

	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/subtitle"
)

func performanceTestConfig(id string, channels int) *model.Config {
	cfg := &model.Config{ID: id, Channels: make([]model.Channel, channels)}
	for i := range cfg.Channels {
		key := strconv.Itoa(i)
		cfg.Channels[i] = model.Channel{
			model.KeyEntryID: key, model.KeyChannelKey: key,
			model.KeyName: "News Channel " + key, model.KeyGroupTitle: "Live TV",
			model.KeyTvgName: "EPG Channel " + key, model.KeyURL: "https://example.test/" + key,
		}
	}
	return cfg
}

func performanceTestApp(n int, channels int) *app {
	a := &app{configs: make([]*model.Config, n)}
	for i := range a.configs {
		a.configs[i] = performanceTestConfig(strconv.Itoa(i), 0)
	}
	cfg := performanceTestConfig("last", channels)
	a.configs[n-1] = cfg
	a.activeConfigID = cfg.ID
	a.setConfigs(a.configs)
	return a
}

func BenchmarkAppConfigLookup(b *testing.B) {
	a := performanceTestApp(1000, 0)
	b.ReportAllocs()
	for b.Loop() {
		if a.findConfigByID("last") == nil {
			b.Fatal("missing config")
		}
	}
}

func BenchmarkAppHomeProjection(b *testing.B) {
	a := performanceTestApp(1, 10000)
	b.Cleanup(func() { pagesExtraByApp.Delete(a) })
	cfg := a.activeConfig()
	b.ReportAllocs()
	for b.Loop() {
		a.pagesExtra().homeProjOK = false
		a.homeChannelsProjection(cfg)
	}
}

func BenchmarkAppCurrentSearchFrame(b *testing.B) {
	a := performanceTestApp(1000, 10000)
	b.Cleanup(func() { pagesExtraByApp.Delete(a) })
	a.pagesExtra().searchScope = pagesSearchScopeCurrent
	a.globalSearchProjection("channel 99")
	b.ReportAllocs()
	for b.Loop() {
		a.globalSearchProjection("channel 99")
	}
}

func BenchmarkAppSplitPicker(b *testing.B) {
	a := performanceTestApp(1, 10000)
	for _, name := range []string{"Frame", "Typing"} {
		b.Run(name, func(b *testing.B) {
			s := &splitWindowState{pickerQuery: "Channel 99"}
			a.filteredSplitPickerEntries(s)
			b.ReportAllocs()
			var next int
			queries := [...]string{"Channel 99", "EPG Channel 98"}
			for b.Loop() {
				if name == "Typing" {
					s.pickerQuery = queries[next]
					next ^= 1
				}
				a.filteredSplitPickerEntries(s)
			}
		})
	}
}

func BenchmarkAppPlayerRoutes(b *testing.B) {
	a := &app{}
	a.player.channel = model.Channel{model.KeyName: "News", model.KeyURL: "https://example.test/news"}
	a.player.channel.SetSubChannels([]model.Channel{{model.KeyURL: "https://example.test/backup"}})
	a.currentPlayerRoutes()
	b.ReportAllocs()
	for b.Loop() {
		a.currentPlayerRoutes()
	}
}

func BenchmarkAppSettingsLanguageFrame(b *testing.B) {
	b.Setenv("LC_ALL", "en_US.UTF-8")
	a := newApp()
	a.settings.language = i18n.FollowSystem
	a.settingsCategoryID = "language"
	tester := newUITester(b, a.settingsWindowView, 820, 660)
	tester.Frame()
	b.ReportAllocs()
	for b.Loop() {
		tester.Frame()
	}
}

func TestSplitPickerRefreshesOnSameLengthSourceEdit(t *testing.T) {
	a := performanceTestApp(1, 2)
	cfg := a.activeConfig()
	s := &splitWindowState{pickerQuery: "EPG Channel 1"}
	entries := a.filteredSplitPickerEntries(s)
	if len(entries) != 1 || entries[0].channel.Name() != "News Channel 1" {
		t.Fatalf("unexpected initial search results: %v", entries)
	}
	cfg.Channels[1] = model.Channel{model.KeyName: "New channel", model.KeyTvgName: "New programme"}
	cfg.Rev++
	if entries := a.filteredSplitPickerEntries(s); len(entries) != 0 {
		t.Fatalf("search retained the previous source: %v", entries)
	}
	s.pickerQuery = "new programme"
	if entries := a.filteredSplitPickerEntries(s); len(entries) != 1 || entries[0].channel.Name() != "New channel" {
		t.Fatalf("updated programme name was not indexed: %v", entries)
	}
}

func TestPlayerRoutesRefreshOnPayloadAndChannelReplacement(t *testing.T) {
	a := &app{}
	a.player.channel = model.Channel{model.KeyURL: "https://example.test/main"}
	a.player.channel.SetSubChannels([]model.Channel{{model.KeyURL: "https://example.test/first"}})
	a.currentPlayerRoutes()

	a.player.channel.SetSubChannels([]model.Channel{{model.KeyURL: "https://example.test/second"}})
	routes := a.currentPlayerRoutes()
	if len(routes) != 2 || routes[1].URL() != "https://example.test/second" {
		t.Fatalf("route cache retained the old payload: %v", routes)
	}

	previous := a.player.channel
	a.player.channel = previous.Clone()
	a.currentPlayerRoutes()[0][model.KeyName] = "Replacement"
	if previous.Name() == "Replacement" {
		t.Fatal("route cache retained the previous primary channel")
	}
}

func TestCurrentSearchTracksAppliedConfig(t *testing.T) {
	a := &app{}
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	first := performanceTestConfig("first", 1)
	second := performanceTestConfig("second", 1)
	a.setConfigs([]*model.Config{first, second})
	a.pagesExtra().searchScope = pagesSearchScopeCurrent

	for _, cfg := range a.configs {
		a.activeConfigID = cfg.ID
		proj := a.globalSearchProjection("news")
		if len(proj.groups) != 1 || proj.groups[0].cfg != cfg {
			t.Fatalf("search used the wrong source for %q: %v", cfg.ID, proj.groups)
		}
	}

	a.activeConfigID = ""
	if proj := a.globalSearchProjection("news"); len(proj.groups) != 2 {
		t.Fatalf("search without an applied config returned %d groups, want 2", len(proj.groups))
	}
}

func BenchmarkAppRound2ConfigCenter(b *testing.B) {
	b.Setenv("LC_ALL", "en_US.UTF-8")
	a := performanceTestApp(1000, 0)
	b.Cleanup(func() { pagesExtraByApp.Delete(a) })
	for i, cfg := range a.configs {
		cfg.Title = "Regional Channels " + strconv.Itoa(i)
	}
	a.cfgSearchQuery = "CHANNELS 99"
	tester := newUITester(b, a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.mountConfigsPage(w)
	}), 820, 660)
	tester.Frame()
	b.ReportAllocs()
	for b.Loop() {
		tester.Frame()
	}
}

func BenchmarkAppRound2PlaylistDrawer(b *testing.B) {
	for _, name := range []string{"Frame", "Typing"} {
		b.Run(name, func(b *testing.B) {
			a := &app{}
			a.player.playlist = performanceTestConfig("large", 10000).Channels
			a.player.channelFilter = "Channel 99"
			a.playerChannelListVisible()
			queries := [...]string{"Channel 99", "Channel 98"}
			var next int
			b.ReportAllocs()
			for b.Loop() {
				if name == "Typing" {
					a.player.channelFilter = queries[next]
					next ^= 1
				}
				a.playerChannelListVisible()
			}
		})
	}
}

func BenchmarkAppRound2EPGDrawer(b *testing.B) {
	a := &app{}
	a.settings.language = "English"
	now := time.Now()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	result := &epg.LookupResult{Programs: make([]epg.Programme, 96)}
	for i := range result.Programs {
		begin := start.Add(time.Duration(i) * 15 * time.Minute)
		result.Programs[i] = epg.Programme{Start: begin, Stop: begin.Add(15 * time.Minute), Title: "Programme " + strconv.Itoa(i)}
	}
	a.player.epgResult = result
	tester := newUITester(b, a.mountWindowUI(windowPlayerEPG, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.renderPlayerEPGDrawer(w)
	}), 480, 660)
	tester.Frame()
	b.ReportAllocs()
	for b.Loop() {
		tester.Frame()
	}
}

var renderBenchmarkText string

func BenchmarkAppRound2PlayerReadouts(b *testing.B) {
	b.Run("Elapsed", func(b *testing.B) {
		const duration = 2*time.Hour + 50*time.Minute + 37*time.Second
		b.ReportAllocs()
		for b.Loop() {
			renderBenchmarkText = formatMediaTimeReadout(duration/2, duration)
		}
	})
	b.Run("Bitrate", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			renderBenchmarkText = formatAPTVCompactBitrate(8_432_100)
		}
	})
	b.Run("Resolution", func(b *testing.B) {
		width, height, fps := 1920, 1080, 59.94
		b.ReportAllocs()
		for b.Loop() {
			renderBenchmarkText = formatHUDResolution(width, height, fps)
		}
	})
}

func BenchmarkAppRound2ChannelNumber(b *testing.B) {
	for _, n := range []int{53, 1053} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				renderBenchmarkText = channelOrdinalLabel(n)
			}
		})
	}
}

func BenchmarkAppRound2NetworkSpeed(b *testing.B) {
	var ex playerExtraState
	b.ReportAllocs()
	for b.Loop() {
		renderBenchmarkText = ex.networkSpeedReadout(840_000)
	}
}

func BenchmarkAppRound2SubtitleOverlay(b *testing.B) {
	a := &app{}
	a.player.subtitleMode = 1
	a.player.subCues = make([]subtitle.Cue, 10000)
	for i := range a.player.subCues {
		start := time.Duration(i) * time.Second
		a.player.subCues[i] = subtitle.Cue{Start: start, End: start + time.Second/2, Text: "Caption"}
	}
	tester := newUITester(b, func() {
		a.renderPlayerSubtitleOverlay(5000*time.Second, false)
	}, 820, 660)
	tester.Frame()
	b.ReportAllocs()
	for b.Loop() {
		tester.Frame()
	}
}

func BenchmarkAppRound2BrowserTabBar(b *testing.B) {
	a := newApp()
	a.settings.language = "English"
	b.Cleanup(a.closeBrowserRuntime)
	st := a.browserState()
	for i := range 8 {
		st.tabs = append(st.tabs, &browserTab{id: strconv.Itoa(i), title: "Browser Tab " + strconv.Itoa(i)})
	}
	st.activeTabID = "0"
	tester := newUITester(b, a.browserWindowView, 1024, 660)
	tester.Frame()
	b.ReportAllocs()
	for b.Loop() {
		tester.Frame()
	}
}

func BenchmarkAppRound2ConfigSwitches(b *testing.B) {
	b.Setenv("LC_ALL", "en_US.UTF-8")
	a := &app{}
	a.settings.language = i18n.FollowSystem
	f := newModalFormSignals()
	f.autoRefresh.Set(true)
	f.refreshMins.Set(60)
	f.noPreview.Set(false)
	f.autoPreviewView.Set(true)
	tester := newUITester(b, a.mountWindowUI(windowConfigForm, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.renderConfigDisplaySwitches(w, f, "bench", true, true, true, staticBool(false))
	}), 820, 660)
	tester.Frame()
	b.ReportAllocs()
	for b.Loop() {
		tester.Frame()
	}
}

func BenchmarkAppRound2SplitTiles(b *testing.B) {
	b.Setenv("LC_ALL", "en_US.UTF-8")
	a := newApp()
	a.settings.language = "English"
	st := a.splitState()
	st.layoutMode = splitLayoutGrid
	st.slots[1].channel = &model.Channel{model.KeyName: "Ready"}
	st.slots[1].title = "Ready"
	st.slots[2].channel = &model.Channel{model.KeyName: "Failed"}
	st.slots[2].errMsg = "Connection lost"
	tester := newUITester(b, a.splitWindowView, 960, 660)
	tester.Frame()
	b.ReportAllocs()
	for b.Loop() {
		tester.Frame()
	}
}

func TestRound2ConfigProjectionFollowsMetadataAndOrder(t *testing.T) {
	a := performanceTestApp(2, 0)
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	first, last := a.configs[0], a.configs[1]
	first.Title, last.Title = "Local News", "Global News"
	a.cfgSearchQuery = " NEWS "
	initial := a.configsPageProjection()
	oldIDs, oldRev := initial.ids, initial.rev
	if len(oldIDs) != 2 || oldIDs[0] != first.ID || oldIDs[1] != last.ID {
		t.Fatalf("unexpected initial config order %v", oldIDs)
	}

	first.Title = "Local Weather"
	a.bumpConfigRev(first.ID)
	renamed := a.configsPageProjection()
	if len(renamed.ids) != 1 || renamed.ids[0] != last.ID || renamed.rev == oldRev {
		t.Fatalf("renamed config still listed: %v", renamed.ids)
	}
	last.Archive = true
	a.bumpConfigRev(last.ID)
	if hidden := a.configsPageProjection(); len(hidden.ids) != 0 || hidden.archivedCount != 1 {
		t.Fatalf("unexpected collapsed archives: %v, count %d", hidden.ids, hidden.archivedCount)
	}
	a.cfgSearchQuery = ""
	a.showArchivedConfigs = true
	a.setConfigs([]*model.Config{last, first})
	if reordered := a.configsPageProjection(); reordered.index[last.ID] != 0 || reordered.index[first.ID] != 1 {
		t.Fatalf("unexpected reordered indices: %v", reordered.index)
	}
	if oldIDs[0] != first.ID {
		t.Fatalf("rebuild changed a drag snapshot: %v", oldIDs)
	}
}

func TestRound2PlayerDrawerRefreshesOnPlaylistRevision(t *testing.T) {
	a := &app{}
	a.player.playlist = performanceTestConfig("large", 4).Channels
	a.player.channelFilter = "news channel 2"
	before := a.playerChannelListVisible()
	if len(before) != 1 || before[0] != 2 {
		t.Fatalf("unexpected initial playlist indices %v", before)
	}
	a.player.playlist[2][model.KeyName] = "New programme"
	a.playerExtra().invalidateChannelList()
	if oldName := a.playerChannelListVisible(); len(oldName) != 0 {
		t.Fatalf("playlist retained an old name: %v", oldName)
	}
	a.player.channelFilter = " LIVE TV "
	if byGroup := a.playerChannelListVisible(); len(byGroup) != 4 || byGroup[2] != 2 {
		t.Fatalf("unexpected group matches %v", byGroup)
	}
	if len(before) != 1 || before[0] != 2 {
		t.Fatalf("filter rebuild changed an existing row snapshot: %v", before)
	}
}

func TestRound2PlayerReadoutBoundaries(t *testing.T) {
	if got := formatMediaTimeReadout(-time.Second, 100*time.Hour+time.Second); got != "00:00 / 100:00:01" {
		t.Fatalf("elapsed readout = %q", got)
	}
	for bps, want := range map[int64]string{0: "--", 999: "999bps", 1000: "1K", 1500: "2K", 999499: "999K", 999500: "1.00M"} {
		if got := formatAPTVCompactBitrate(bps); got != want {
			t.Errorf("bitrate %d = %s, want %s", bps, got, want)
		}
	}
	if got := formatHUDResolution(1920, 1080, 59.94); got != "1920 × 1080 · 60 FPS" {
		t.Fatalf("resolution readout = %q", got)
	}
}

func TestRound2EPGLabelsFollowLiveLocale(t *testing.T) {
	prior := i18n.RuntimeSystemLocale()
	t.Cleanup(func() { i18n.SetRuntimeSystemLocale(prior) })
	a := &app{}
	a.settings.language = i18n.FollowSystem
	now := time.Now().Local()
	start := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location())
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{
		{Title: "Midday", Start: start, Stop: start.Add(time.Hour)},
	}}
	tester := newUITester(t, a.mountWindowUI(windowPlayerEPG, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.renderPlayerEPGDrawer(w)
	}), 480, 660)
	for _, tc := range []struct {
		locale string
		lang   i18n.Lang
	}{{"zh-CN", i18n.LangZhHans}, {"en-US", i18n.LangEn}} {
		i18n.SetRuntimeSystemLocale(tc.locale)
		a.publishUI(changeAppearance)
		tester.Frame()
		want := "→ 13:00 · " + i18n.TForLang(tc.lang, "时长") + "：1h"
		if _, ok := tester.Find(want); !ok {
			t.Fatalf("guide for %s did not display %q: %q", tc.locale, want, tester.Texts())
		}
	}
}
