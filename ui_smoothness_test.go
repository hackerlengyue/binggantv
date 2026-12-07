package main

import (
	"binggantv/internal/browser"
	"binggantv/internal/epg"
	"binggantv/internal/store"
	"binggantv/internal/subtitle"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
	"github.com/egoist/mygo/ui"
)

func BenchmarkSearchPaint40Groups(b *testing.B) {
	a := &app{globalSearchQuery: "news"}
	var configs []*model.Config
	for i := range 40 {
		configs = append(configs, performanceTestConfig(strconv.Itoa(i), 32))
	}
	a.setConfigs(configs)
	b.Cleanup(func() { pagesExtraByApp.Delete(a) })
	t := newUITester(b, a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.mountSearchPage(w)
	}), 1080, 660)
	t.Frame()
	b.ReportAllocs()
	for b.Loop() {
		t.Frame()
	}
}

func BenchmarkBookmarkPaint100(b *testing.B) {
	a := newApp()
	a.settings.language = "English"
	b.Cleanup(a.closeBrowserRuntime)
	st := a.browserState()
	for i := range 100 {
		id := strconv.Itoa(i)
		st.bookmarks = append(st.bookmarks, model.BrowserBookmark{RecordID: id, Title: "Page " + id, URL: "https://example.org/" + id})
	}
	st.showBookmarks = true
	t := newUITester(b, a.browserWindowView, 400, 660)
	t.Frame()
	b.ReportAllocs()
	for b.Loop() {
		t.Frame()
	}
}

func BenchmarkBulkReorder10K(b *testing.B) {
	a := performanceTestApp(1, 10000)
	cfg := a.activeConfig()
	cfg.Type = model.ConfigTypeBlank
	from := make([]int, 5000)
	for i := range from {
		from[i] = 2 * i
	}
	b.ReportAllocs()
	for b.Loop() {
		if !a.reorderListedChannels(cfg.ID, cfg.Channels, from, 10000) {
			b.Fatal("drop rejected")
		}
	}
}

func TestSearchDiscardsSupersededQueryAndConfig(t *testing.T) {
	a := &app{}
	cfg := performanceTestConfig("one", 200)
	a.setConfigs([]*model.Config{cfg})
	defer pagesExtraByApp.Delete(a)
	jobs := make(chan func(), 4)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	completion := func() func() {
		t.Helper()
		select {
		case fn := <-jobs:
			return fn
		case <-time.After(3 * time.Second):
			t.Fatal("missing search completion")
			return nil
		}
	}
	a.searchProjection("channel 1", true)
	old := completion()
	a.searchProjection("channel 19", true)
	staleRevision := completion()
	old()
	if a.pagesExtra().searchProj.valid {
		t.Fatal("superseded query published")
	}
	a.bumpConfigRev(cfg.ID)
	staleRevision()
	if a.pagesExtra().searchProj.valid {
		t.Fatal("superseded catalog published")
	}
	a.searchProjection("channel 19", true)
	completion()()
	if got := a.pagesExtra().searchProj; !got.valid || got.totalHits != 11 {
		t.Fatalf("unexpected projection: %+v", got)
	}
}

func TestVirtualSearchPaintAndHorizontalScroll(t *testing.T) {
	a := &app{globalSearchQuery: "news"}
	var configs []*model.Config
	for i := range 40 {
		cfg := performanceTestConfig(strconv.Itoa(i), 40)
		cfg.Title = "Group " + cfg.ID
		configs = append(configs, cfg)
	}
	a.setConfigs(configs)
	defer pagesExtraByApp.Delete(a)
	tt := newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.mountSearchPage(w)
	}), 850, 550)
	tt.Frame()
	if _, ok := tt.Find("Group 39"); ok {
		t.Fatal("offscreen group was built")
	}
	if _, ok := tt.Find("News Channel 18"); ok {
		t.Fatal("offscreen card was built")
	}
	r, ok := tt.Find("News Channel 0")
	if !ok {
		t.Fatal("missing first card")
	}
	tt.Scroll(ui.Point{X: r.X + 5, Y: r.Y + 5}, 3700, 0)
	tt.Frame()
	if _, ok := tt.Find("News Channel 18"); !ok {
		t.Fatal("horizontal scroll did not reveal later cards")
	}
}

func TestLateCaptionRetainsOrderAndBoundedHistory(t *testing.T) {
	a := &app{}
	for i := range 4 {
		a.applyLiveCaption(subtitle.LiveSubtitleLine{ID: uint64(i + 1), Original: "line"})
	}
	a.applyLiveCaption(subtitle.LiveSubtitleLine{ID: 2, Translated: "translation"})
	a.applyLiveCaption(subtitle.LiveSubtitleLine{ID: 1, Translated: "expired"})
	got := a.player.subLiveLines
	if len(got) != 3 || got[0].ID != 2 || got[0].Translated != "translation" || got[2].ID != 4 {
		t.Fatalf("late update changed history: %+v", got)
	}
	cues := make([]subtitle.Cue, 1500)
	for i := range cues {
		cues[i] = subtitle.Cue{Start: time.Duration(i) * time.Second}
	}
	a.applyEmbeddedCueBatch(0, 0, cues)
	if got := a.player.subCues; len(got) != 1024 || got[0].Start != 476*time.Second {
		t.Fatal("live cue limit lost its newest entries")
	}
	a.player.isLocalFile = true
	a.player.subCues = nil
	a.applyEmbeddedCueBatch(0, 0, cues)
	if len(a.player.subCues) != len(cues) {
		t.Fatal("finite media lost seekable cues")
	}
}

func TestFinalProgressVisibleBeforeWriterDrains(t *testing.T) {
	db := filepath.Join(t.TempDir(), "progress.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := &app{store: st}
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { fn() }})
	p := model.PlaybackProgress{ID: "local:test", Kind: "local", PositionSec: 50, DurationSec: 100, UpdatedAt: time.Now()}
	runUIWithStoreWriteLocked(t, db, func() {
		a.persistPlaybackProgress(p)
		if pending, ok := a.pendingPlaybackProgress(p.ID); !ok || pending.PositionSec != 50 {
			t.Fatal("missing pending checkpoint")
		}
		p.PositionSec = 64
		a.persistPlaybackProgress(p)
	})
	if !a.waitStoreWrites(5 * time.Second) {
		t.Fatal("writer did not drain on shutdown")
	}
	saved, ok, err := st.GetPlaybackProgress(p.ID)
	if err != nil || !ok || saved.PositionSec != 64 {
		t.Fatalf("saved progress = %+v, %t, %v", saved, ok, err)
	}
}

func TestSidecarImportCancellationAndSizeLimit(t *testing.T) {
	a := &app{}
	first, _ := a.beginSidecarImport()
	second, _ := a.beginSidecarImport()
	if first.Err() == nil || second.Err() != nil {
		t.Fatal("superseded reader still active")
	}
	defer a.cancelSidecarImport()
	file, err := os.CreateTemp(t.TempDir(), "large*.srt")
	if err != nil {
		t.Fatal(err)
	}
	if err = file.Truncate(maxSidecarFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	if data, err := readSidecarFile(second, file.Name()); err == nil || data != nil {
		t.Fatal("oversized sidecar accepted")
	}
}

func TestEPGVirtualRowsStartAtLiveProgramme(t *testing.T) {
	a := &app{}
	now := time.Now()
	start := now.Add(-75*time.Minute - 30*time.Second)
	programs := make([]epg.Programme, 96)
	for i := range programs {
		at := start.Add(time.Duration(i) * time.Minute)
		programs[i] = epg.Programme{Start: at, Stop: at.Add(time.Minute), Title: fmt.Sprintf("Show %02d", i)}
	}
	a.player.epgResult = &epg.LookupResult{Programs: programs}
	tt := newUITester(t, a.mountWindowUI(windowPlayerEPG, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.renderPlayerEPGDrawer(w)
	}), 480, 500)
	tt.Frame()
	if _, ok := tt.Find("Show 75"); !ok {
		t.Fatal("live programme was not materialized")
	}
	if _, ok := tt.Find("Show 00"); ok {
		t.Fatal("offscreen programme was materialized")
	}
	initial := a.playerExtra().epgRowTimes[75].key
	extra := epg.Programme{Start: start.Add(-time.Minute), Stop: start, Title: "Earlier"}
	a.player.epgResult = &epg.LookupResult{Programs: append([]epg.Programme{extra}, programs...)}
	a.publishUI(changePlayerGuide)
	tt.Frame()
	if a.playerExtra().epgRowTimes[76].key != initial {
		t.Fatal("inserting an earlier programme changed row identity")
	}
}

func TestFilteredChannelReorderPreservesHiddenPositions(t *testing.T) {
	cfg := performanceTestConfig("order", 8)
	cfg.Type = model.ConfigTypeBlank
	a := &app{}
	a.setConfigs([]*model.Config{cfg})
	listed := []model.Channel{cfg.Channels[1], cfg.Channels[3], cfg.Channels[5], cfg.Channels[6]}
	if !a.reorderListedChannels(cfg.ID, listed, []int{0, 2}, len(listed)) {
		t.Fatal("drop rejected")
	}
	var ids []string
	for _, ch := range cfg.Channels {
		ids = append(ids, ch.EntryID())
	}
	if !slices.Equal(ids, []string{"0", "2", "3", "4", "6", "1", "5", "7"}) {
		t.Fatalf("unexpected full order: %v", ids)
	}
}

func TestBrowserDrawersOnlyBuildVisibleRows(t *testing.T) {
	checks := []struct {
		name   string
		app    func(t *testing.T) *app
		prefix string
	}{
		{"bookmarks", func(t *testing.T) *app {
			a := newApp()
			a.settings.language = "English"
			t.Cleanup(a.closeBrowserRuntime)
			st := a.browserState()
			for i := range 100 {
				id := strconv.Itoa(i)
				u := "https://example.test/" + id + ".m3u8"
				st.bookmarks = append(st.bookmarks, model.BrowserBookmark{Title: "Page " + id, URL: u, RecordID: id})
			}
			st.showBookmarks = true
			return a
		}, "Page "},
		{"sniffer", func(t *testing.T) *app {
			a := newApp()
			a.settings.language = "English"
			t.Cleanup(a.closeBrowserRuntime)
			st := a.browserState()
			tab := st.activeTab()
			for i := range 100 {
				u := "https://example.test/" + strconv.Itoa(i) + ".m3u8"
				if i < browser.MaxStreamsPerTab {
					tab.collector.Add(browser.SniffedStream{URL: u, Format: "hls", Kind: browser.StreamPrimary})
				}
			}
			st.showSniffer = true
			return a
		}, "https://example.test/"},
	}
	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			a := tc.app(t)
			tt := newUITester(t, a.browserWindowView, 400, 500)
			tt.Frame()
			labels := func() []string {
				var rows []string
				for _, label := range tt.Texts() {
					if strings.HasPrefix(label, tc.prefix) {
						rows = append(rows, label)
					}
				}
				return rows
			}
			initial := labels()
			if len(initial) == 0 || len(initial) > 30 {
				t.Fatalf("unexpected visible rows: %v", initial)
			}
			tt.Scroll(ui.Point{X: 160, Y: 350}, 0, 4000)
			tt.Frame()
			if next := labels(); len(next) == 0 || slices.Equal(initial, next) {
				t.Fatalf("scroll did not change visible rows: %v", next)
			}
		})
	}
}

func TestBatchConfigDeletionPublishesOneCommittedSelection(t *testing.T) {
	db := filepath.Join(t.TempDir(), "delete.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := newAppWithStore(st)
	for _, id := range []string{"a", "b", "c"} {
		cfg := performanceTestConfig(id, 2)
		cfg.Type = model.ConfigTypeBlank
		if err := a.saveAndActivateConfig(cfg, id == "a"); err != nil {
			t.Fatal(err)
		}
	}
	completed := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { completed <- fn }})
	runUIWithStoreWriteLocked(t, db, func() {
		a.deleteListedConfigs([]string{"a", "b"})
		if len(a.configs) != 3 || a.activeConfigID != "a" {
			t.Fatal("pending delete changed UI before commit")
		}
	})
	select {
	case fn := <-completed:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("missing delete completion")
	}
	if len(a.configs) != 1 || a.activeConfigID != "c" || !a.configs[0].Selected {
		t.Fatalf("bad selection after delete: %v, %s", a.configs, a.activeConfigID)
	}
	saved, err := st.ListConfigSummaries()
	if err != nil || len(saved) != 1 || saved[0].ID != "c" || !saved[0].Selected {
		t.Fatalf("persisted selection: %+v, %v", saved, err)
	}
}

func TestBrowserAddsStreamWhileSQLiteWriterIsBusy(t *testing.T) {
	db := filepath.Join(t.TempDir(), "stream.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := newAppWithStore(st)
	cfg := performanceTestConfig("dest", 3)
	cfg.Type = model.ConfigTypeLocal
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatal(err)
	}
	completed := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { completed <- fn }})
	stream := browser.SniffedStream{URL: "https://example.org/new.m3u8", Kind: browser.StreamPrimary}
	runUIWithStoreWriteLocked(t, db, func() {
		if err := a.browserAddStreamToConfig(stream); err != nil {
			t.Fatal(err)
		}
	})
	select {
	case fn := <-completed:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("missing channel append completion")
	}
	stored, err := st.GetConfig(cfg.ID)
	if err != nil || len(stored.Channels) != 4 || len(a.activeConfig().Channels) != 4 {
		t.Fatalf("append did not preserve channels: %v, %v", stored, err)
	}
}
