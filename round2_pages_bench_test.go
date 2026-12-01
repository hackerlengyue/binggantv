package main

import (
	"strconv"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/browser"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/preview"
	"binggantv/internal/scan"
)

func round2Catalog(id string, channels int) *model.Config {
	cfg := performanceTestConfig(id, channels)
	for i := range 125 {
		cfg.CategoryList = append(cfg.CategoryList, "Group "+strconv.Itoa(i))
	}
	for i, ch := range cfg.Channels {
		ch[model.KeyGroupTitle] = cfg.CategoryList[i%len(cfg.CategoryList)]
		ch[model.KeyHTTPReferrer] = "https://example.test"
	}
	return cfg
}

func BenchmarkRound2PagesHome(b *testing.B) {
	for _, layout := range []string{"宫格", "单列表", "简洁"} {
		b.Run(layout, func(b *testing.B) {
			cfg := round2Catalog("active", 10000)
			a := &app{activeConfigID: cfg.ID, selectedFilter: cfg.CategoryList[124]}
			a.setConfigs([]*model.Config{cfg})
			a.settings.language = "English"
			a.settings.listStyle = layout
			a.settings.showGroup = true
			a.settings.showResolution = true
			a.previewMgr = preview.NewManager("", "", 1, time.Second)
			b.Cleanup(func() { pagesExtraByApp.Delete(a) })
			tester := ui.NewTester(a.renderChannelsPage, 1080, 660)
			tester.Frame()
			b.ReportAllocs()
			for b.Loop() {
				tester.Frame()
			}
		})
	}
}

func BenchmarkRound2PagesSearch(b *testing.B) {
	a := &app{}
	cfgs := []*model.Config{round2Catalog("first", 10000), round2Catalog("second", 10000), round2Catalog("third", 10000)}
	for _, cfg := range cfgs {
		cfg.BanCategoryList = []string{"Group 3", "Group 5"}
	}
	a.setConfigs(cfgs)
	b.Cleanup(func() { pagesExtraByApp.Delete(a) })
	queries := []string{"n", "ne", "news", "news channel 1", "news channel 12", "news channel 123"}
	a.globalSearchProjection("warm")
	b.ReportAllocs()
	for b.Loop() {
		for _, query := range queries {
			a.globalSearchProjection(query)
		}
	}
}

func BenchmarkRound2PagesFavorites(b *testing.B) {
	cfg := round2Catalog("favorites", 10000)
	a := &app{}
	a.settings.language = "English"
	a.settings.showGroup = true
	a.favSearchQuery = "news"
	for _, ch := range cfg.Channels {
		a.favorites = append(a.favorites, model.Favorite{Channel: ch, Key: ch.Key()})
	}
	b.Cleanup(func() { pagesExtraByApp.Delete(a) })
	tester := ui.NewTester(a.renderFavoritesPage, 1080, 660)
	tester.Frame()
	b.ReportAllocs()
	for b.Loop() {
		tester.Frame()
	}
}

func BenchmarkRound2PagesRecent(b *testing.B) {
	cfg := round2Catalog("recent", 60)
	a := &app{}
	a.settings.language = "English"
	for _, ch := range cfg.Channels {
		a.recentPlayed = append(a.recentPlayed, model.RecentlyPlay{Channel: ch, Key: ch.Key(), ConfigID: cfg.ID})
	}
	tester := ui.NewTester(func(c *ui.Context) {
		a.renderRecentlyPlayedStrip(c, lobeTokens(c))
	}, 1080, 44)
	tester.Frame()
	b.ReportAllocs()
	for b.Loop() {
		tester.Frame()
	}
}

func BenchmarkRound2PagesScan(b *testing.B) {
	a := &app{scanResults: make([]scan.Result, 4000)}
	a.settings.language = "English"
	for i := range a.scanResults {
		a.scanResults[i] = scan.Result{
			Reachable: true,
			Candidate: scan.Candidate{Index: i, URL: "https://example.test/" + strconv.Itoa(i)},
			Meta:      scan.ProbeMetadata{Codec: "h264", Width: 1280, Height: 720, FPS: 59.94, Latency: 400 * time.Millisecond},
		}
	}
	tester := ui.NewTester(func(c *ui.Context) { a.renderScanToolBody(c, true) }, 960, 660)
	tester.Frame()
	b.ReportAllocs()
	for b.Loop() {
		tester.Frame()
	}
}

func BenchmarkRound2PagesSniffer(b *testing.B) {
	a := &app{}
	a.settings.language = "English"
	tab := &browserTab{url: "https://example.test", collector: browser.NewStreamCollector()}
	for i := range browser.MaxStreamsPerTab {
		tab.collector.Add(browser.SniffedStream{
			URL: "https://example.test/" + strconv.Itoa(i) + ".m3u8", Format: "hls",
			Kind: browser.StreamPrimary, DetectedAt: time.Now(),
		})
	}
	st := &browserWindowState{}
	tr := i18n.Translator(a.settings.language)
	tester := ui.NewTester(func(c *ui.Context) {
		a.renderBrowserSnifferDrawer(c, st, tab, lobeTokens(c), tr)
	}, 366, 660)
	tester.Frame()
	b.ReportAllocs()
	for b.Loop() {
		tester.Frame()
	}
}

func BenchmarkRound2PagesLatency(b *testing.B) {
	var label string
	i := 0
	b.ReportAllocs()
	for b.Loop() {
		label = formatChannelLatency(i%850 + 15)
		i++
	}
	if label == "" {
		b.Fatal("empty latency")
	}
}

func BenchmarkRound2PagesGroupDropdown(b *testing.B) {
	cfg := round2Catalog("active", 10000)
	a := &app{activeConfigID: cfg.ID, selectedFilter: cfg.CategoryList[124]}
	a.setConfigs([]*model.Config{cfg})
	a.settings.language = "English"
	pop := &homeGroupPopoverState{open: true}
	tester := ui.NewTester(func(c *ui.Context) {
		a.renderHomeGroupPopover(c, cfg, pop, false)
	}, 1080, 660)
	tester.Frame()
	b.ReportAllocs()
	for b.Loop() {
		tester.Frame()
	}
}

func TestRound2SearchRebuildPreservesPublishedHits(t *testing.T) {
	cfg := round2Catalog("search", 125)
	a := &app{}
	a.setConfigs([]*model.Config{cfg})
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })

	broad := a.globalSearchProjection("news").groups[0].hits
	narrow := a.globalSearchProjection("news channel 12").groups[0].hits
	if len(broad) != 125 || len(narrow) != 6 || narrow[0].EntryID() != "12" {
		t.Fatalf("unexpected broad or narrow result sizes: %d, %d", len(broad), len(narrow))
	}
	cfg.BanCategoryList = []string{"Group 12"}
	updated := a.globalSearchProjection("news channel 12").groups[0].hits
	if len(updated) != 5 || updated[0].EntryID() != "120" || narrow[0].EntryID() != "12" {
		t.Fatal("category filter failed to update results or modified an earlier playlist")
	}
	cfg.Channels[12] = model.Channel{model.KeyEntryID: "new", model.KeyName: "News Channel 12"}
	a.bumpConfigRev(cfg.ID)
	if got := a.globalSearchProjection("news channel 12").groups[0].hits[0].EntryID(); got != "new" || broad[12].EntryID() != "12" {
		t.Fatalf("channel revision produced %q and replaced an earlier playlist entry", got)
	}
	replacement := round2Catalog(cfg.ID, 125)
	replacement.Channels[12][model.KeyName] = "Weather Channel 12"
	a.setConfigs([]*model.Config{replacement})
	if got := a.globalSearchProjection("news channel 12").groups[0].hits; len(got) != 5 || got[0].EntryID() != "120" {
		t.Fatal("replacement config retained earlier normalized names")
	}
}

func TestRound2ScanPresentationFollowsPublishedRows(t *testing.T) {
	var view scanResultPresentation
	results := make([]scan.Result, 1, 2)
	results[0] = scan.Result{Candidate: scan.Candidate{Index: 7}, Meta: scan.ProbeMetadata{Codec: "h264", FPS: 59.94, Latency: 400 * time.Millisecond}}
	view.update(results)
	if row := view.row(0, results[0]); row.rowKey != "scan-hit-7" || row.number != "01" || row.codec != "H264" || row.fps != "60" || row.lat != "400ms" {
		t.Fatalf("unexpected labels: %+v", row)
	}
	results = append(results, scan.Result{Meta: scan.ProbeMetadata{AudioLayout: " stereo ", Height: 2160}})
	view.update(results)
	if !view.hasAudio || view.maxHeight != 2160 || view.row(1, results[1]).audio != "stereo" {
		t.Fatalf("scan append did not refresh summary or row: %+v", view)
	}
	results = []scan.Result{{Candidate: scan.Candidate{Index: 0}, Meta: scan.ProbeMetadata{Height: 720}}}
	view.update(results)
	if view.hasAudio || view.maxHeight != 720 || view.row(0, results[0]).rowKey != "scan-hit-0" {
		t.Fatalf("new scan retained previous presentation: %+v", view)
	}
}

func TestRound2SnifferCardRefreshesOnClassificationUpgrade(t *testing.T) {
	tab := &browserTab{}
	stream := browser.SniffedStream{URL: "https://example.test/live", Format: "ts", Kind: browser.StreamBackup, DetectedAt: time.Date(2026, 12, 1, 17, 2, 3, 0, time.UTC)}
	browserAddSniffedStreamsLocked(tab, []browser.SniffedStream{stream})
	original := tab.snifferDrawerEntries("all")
	if len(original) != 1 || original[0].format != "TS" || original[0].time != "17:02:03" {
		t.Fatalf("unexpected backup cards: %+v", original)
	}
	stream.Format, stream.Kind = "hls", browser.StreamPrimary
	browserAddSniffedStreamsLocked(tab, []browser.SniffedStream{stream})
	upgraded := tab.snifferDrawerEntries("all")
	if len(upgraded) != 1 || upgraded[0].format != "HLS" || upgraded[0].key == original[0].key {
		t.Fatalf("unchanged collector count kept stale card: %+v", upgraded)
	}
	if backup := tab.snifferDrawerEntries("backup"); len(backup) != 0 {
		t.Fatalf("backup filter kept upgraded card: %+v", backup)
	}
}
