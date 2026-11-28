package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/preview"
	"kankan/internal/source"
)

func TestRound54PagesChannelResolutionBadge(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.previewMgr = preview.NewManager(t.TempDir(), "", 0, time.Second)
	a.settings.showDelay = false

	chCached := model.Channel{
		model.KeyName:       "央视超清",
		model.KeyURL:        "http://live.example/4k.m3u8",
		model.KeyGroupTitle: "央视",
		"dpi":               "720P", // should be overridden by previewMgr cached resolution
	}
	chDPI := model.Channel{
		model.KeyName:       "卫视高清",
		model.KeyURL:        "http://live.example/dpi.m3u8",
		model.KeyGroupTitle: "卫视",
		"dpi":               "1080P",
	}
	chDims := model.Channel{
		model.KeyName:       "影视频道",
		model.KeyURL:        "http://live.example/dims.m3u8",
		model.KeyGroupTitle: "影视",
		"width":             "1280",
		"height":            "720",
	}
	chNone := model.Channel{
		model.KeyName:       "普通频道",
		model.KeyURL:        "http://live.example/none.m3u8",
		model.KeyGroupTitle: "综合",
	}

	cfg := &model.Config{
		ID:       "cfg-r54-res",
		Title:    "分辨率测试源",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{chCached, chDPI, chDims, chNone},
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("saveAndActivateConfig: %v", err)
	}
	curCfg := a.findConfigByID(cfg.ID)
	a.previewMgr.SetResolution(a.channelProbeCacheKey(curCfg, curCfg.Channels[0]), 3840, 2160)

	// Disabled setting must hide all resolution badges.
	a.settings.showResolution = false
	for i, ch := range curCfg.Channels {
		if got := a.channelResolutionBadge(curCfg, ch); got != "" {
			t.Fatalf("showResolution=false channel[%d] badge = %q, want empty", i, got)
		}
	}

	// Enabled setting resolves previewMgr > dpi > width/height.
	a.settings.showResolution = true
	wantBadges := []string{"4K", "1080P", "720P", ""}
	for i, want := range wantBadges {
		if got := a.channelResolutionBadge(curCfg, curCfg.Channels[i]); got != want {
			t.Fatalf("channel[%d] badge = %q, want %q", i, got, want)
		}
	}

	// Verify rendered across Card Grid (宫格), 2-Col List (单列表), and Compact Grid (简洁).
	for _, style := range []string{"宫格", "单列表", "简洁"} {
		a.settings.listStyle = style
		a.settings.showResolution = true
		view := ui.NewTester(a.renderChannelsPage, 960, 640)
		for _, want := range []string{"4K", "1080P", "720P"} {
			if !slices.Contains(view.Texts(), want) {
				t.Fatalf("style=%q expected resolution badge %q in texts=%q", style, want, view.Texts())
			}
		}
		a.settings.showResolution = false
		view.Frame()
		for _, hidden := range []string{"4K", "1080P", "720P"} {
			if slices.Contains(view.Texts(), hidden) {
				t.Fatalf("style=%q showResolution=false should hide badge %q, texts=%q", style, hidden, view.Texts())
			}
		}
	}

	// Verify rendered in Global Search results.
	a.settings.showResolution = true
	a.globalSearchQuery = "央视"
	searchView := ui.NewTester(a.renderSearchPage, 960, 640)
	if !slices.Contains(searchView.Texts(), "4K") {
		t.Fatalf("global search expected 4K resolution badge, texts=%q", searchView.Texts())
	}
	a.settings.showResolution = false
	searchView.Frame()
	if slices.Contains(searchView.Texts(), "4K") {
		t.Fatalf("global search with showResolution=false should hide 4K badge, texts=%q", searchView.Texts())
	}
}

func TestRound54PagesCompactBatchSelectionClick(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.listStyle = "简洁"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)

	cfg := &model.Config{
		ID:    "cfg-r54-compact-batch",
		Title: "简洁批量测试",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "CCTV-1", model.KeyURL: "http://live.example/1.m3u8", model.KeyGroupTitle: "央视"},
			{model.KeyName: "CCTV-2", model.KeyURL: "http://live.example/2.m3u8", model.KeyGroupTitle: "央视"},
		},
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("saveAndActivateConfig: %v", err)
	}
	eid1 := a.findConfigByID(cfg.ID).Channels[0].EntryID()

	view := ui.NewTester(a.renderChannelsPage, 900, 600)
	if !view.HasText("已选 0 / 2 个频道") {
		t.Fatalf("expected initial batch count 0 / 2, texts=%q", view.Texts())
	}

	// Clicking compact channel card in batchSelectMode must toggle selection, NOT start playback.
	if err := view.Click("播放 CCTV-1"); err != nil {
		t.Fatalf("click compact channel in batch mode: %v", err)
	}
	if a.player.sessionActive {
		t.Fatal("compact view click in batchSelectMode must NOT play the channel")
	}
	if !a.batchSelected[eid1] {
		t.Fatalf("expected channel %q selected after click, batchSelected=%v", eid1, a.batchSelected)
	}
	if !view.HasText("已选 1 / 2 个频道") {
		t.Fatalf("expected updated batch count 1 / 2, texts=%q", view.Texts())
	}

	// Clicking again must deselect it.
	if err := view.Click("播放 CCTV-1"); err != nil {
		t.Fatalf("second click compact channel in batch mode: %v", err)
	}
	if a.player.sessionActive {
		t.Fatal("second compact view click in batchSelectMode must NOT play the channel")
	}
	if a.batchSelected[eid1] {
		t.Fatalf("expected channel %q deselected after second click, batchSelected=%v", eid1, a.batchSelected)
	}
	if !view.HasText("已选 0 / 2 个频道") {
		t.Fatalf("expected batch count back to 0 / 2, texts=%q", view.Texts())
	}

	// Exiting batch mode restores normal click-to-play behavior.
	a.batchSelectMode = false
	view.Frame()
	if err := view.Click("播放 CCTV-1"); err != nil {
		t.Fatalf("click compact channel outside batch mode: %v", err)
	}
	if !a.player.sessionActive || a.player.channel == nil || a.player.channel.Name() != "CCTV-1" {
		t.Fatalf("expected normal click to play CCTV-1, active=%v ch=%+v", a.player.sessionActive, a.player.channel)
	}
}

func TestRound54PagesFavoritesReorderDisabledUnderSearch(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.activeTab = "favorites"
	a.settings.listStyle = "宫格"

	favNames := []string{"收藏甲", "收藏乙", "收藏丙"}
	for i, name := range favNames {
		ch := model.Channel{
			model.KeyName:       name,
			model.KeyURL:        fmt.Sprintf("http://live.example/fav-%d.m3u8", i),
			model.KeyGroupTitle: "默认",
		}
		ch.EnsureKey()
		if err := st.UpsertFavorite(model.Favorite{Key: ch.Key(), Seq: i, Channel: ch}); err != nil {
			t.Fatalf("UpsertFavorite %s: %v", name, err)
		}
	}
	a.reloadFromStore()
	if len(a.favorites) != 3 {
		t.Fatalf("expected 3 favorites, got %d", len(a.favorites))
	}

	// Active search matching the middle favorite: BOTH 上移 and 下移 must be disabled.
	a.favSearchQuery = "收藏乙"
	view := ui.NewTester(a.renderFavoritesPage, 900, 600)
	if err := view.Click("更多操作：收藏乙"); err != nil {
		t.Fatalf("open fav menu under search: %v", err)
	}
	if !slices.Contains(view.Menu(), "上移") || !slices.Contains(view.Menu(), "下移") {
		t.Fatalf("expected 上移 and 下移 in favorite menu, menu=%q", view.Menu())
	}
	if err := view.ChooseMenuItem("上移"); err == nil {
		t.Fatal("expected 上移 to be disabled when favSearchQuery is non-empty")
	}
	if err := view.ChooseMenuItem("下移"); err == nil {
		t.Fatal("expected 下移 to be disabled when favSearchQuery is non-empty")
	}
	if a.favorites[0].Channel.Name() != "收藏甲" || a.favorites[1].Channel.Name() != "收藏乙" || a.favorites[2].Channel.Name() != "收藏丙" {
		t.Fatalf("favorites order must remain unchanged under search, got %v", []string{
			a.favorites[0].Channel.Name(), a.favorites[1].Channel.Name(), a.favorites[2].Channel.Name(),
		})
	}

	// Clearing search restores unfiltered index checks: 收藏甲 has 上移 disabled, 下移 enabled.
	a.channelMenuOpenKey = ""
	a.favSearchQuery = ""
	view.Frame()
	if err := view.Click("更多操作：收藏甲"); err != nil {
		t.Fatalf("open first fav menu: %v", err)
	}
	if err := view.ChooseMenuItem("上移"); err == nil {
		t.Fatal("expected 上移 disabled for first favorite")
	}
	if err := view.ChooseMenuItem("下移"); err != nil {
		t.Fatalf("expected 下移 enabled for first favorite: %v", err)
	}
	if a.favorites[0].Channel.Name() != "收藏乙" || a.favorites[1].Channel.Name() != "收藏甲" {
		t.Fatalf("expected 收藏甲 moved down past 收藏乙, got [%s, %s, %s]",
			a.favorites[0].Channel.Name(), a.favorites[1].Channel.Name(), a.favorites[2].Channel.Name())
	}
}

func TestRound54PagesChannelReorderAndDLNACastMenu(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.activeTab = "channels"
	a.settings.listStyle = "简洁"
	a.settings.defaultPlayer = "IINA" // 投电视 must still open built-in player + DLNA cast modal

	localCfg := source.NewBlankConfig("本地可写源", nil)
	localCfg.ID = "cfg-r54-writable"
	localCfg.Channels = []model.Channel{
		{model.KeyName: "频道一", model.KeyURL: "http://live.example/c1.m3u8", model.KeyGroupTitle: "央视"},
		{model.KeyName: "频道二", model.KeyURL: "http://live.example/c2.m3u8", model.KeyGroupTitle: "卫视"},
	}
	localCfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(localCfg, true); err != nil {
		t.Fatalf("saveAndActivateConfig local: %v", err)
	}

	view := ui.NewTester(a.renderChannelsPage, 900, 600)
	if err := view.Click("更多操作：频道一"); err != nil {
		t.Fatalf("open channel menu: %v", err)
	}
	menu := view.Menu()
	if !slices.Contains(menu, "上移") || !slices.Contains(menu, "下移") || !slices.Contains(menu, "投电视") {
		t.Fatalf("expected 上移, 下移, 投电视 in writable channel menu, got %q", menu)
	}
	// First channel: 上移 disabled, 下移 swaps channels.
	if err := view.ChooseMenuItem("上移"); err == nil {
		t.Fatal("expected 上移 disabled for first channel")
	}
	if err := view.ChooseMenuItem("下移"); err != nil {
		t.Fatalf("choose 下移 on first channel: %v", err)
	}
	cur := a.findConfigByID(localCfg.ID)
	if cur.Channels[0].Name() != "频道二" || cur.Channels[1].Name() != "频道一" {
		t.Fatalf("expected channels reordered to [频道二, 频道一], got [%s, %s]",
			cur.Channels[0].Name(), cur.Channels[1].Name())
	}

	// Search or filter hides 上移/下移.
	a.channelMenuOpenKey = ""
	a.searchQuery = "频道"
	view.Frame()
	if err := view.Click("更多操作：频道一"); err != nil {
		t.Fatalf("open channel menu under search: %v", err)
	}
	if slices.Contains(view.Menu(), "上移") || slices.Contains(view.Menu(), "下移") {
		t.Fatalf("did not expect 上移/下移 while searchQuery is active, menu=%q", view.Menu())
	}

	a.channelMenuOpenKey = ""
	a.searchQuery = ""
	a.selectedFilter = "央视"
	view.Frame()
	if err := view.Click("更多操作：频道一"); err != nil {
		t.Fatalf("open channel menu under filter: %v", err)
	}
	if slices.Contains(view.Menu(), "上移") || slices.Contains(view.Menu(), "下移") {
		t.Fatalf("did not expect 上移/下移 while selectedFilter is active, menu=%q", view.Menu())
	}

	// Choosing "投电视" opens built-in player for that channel and opens DLNA cast modal.
	if err := view.ChooseMenuItem("投电视"); err != nil {
		t.Fatalf("choose 投电视: %v", err)
	}
	if !a.player.sessionActive || a.player.channel == nil || a.player.channel.Name() != "频道一" {
		t.Fatalf("expected 投电视 to open player for 频道一, active=%v ch=%+v", a.player.sessionActive, a.player.channel)
	}
	if !a.player.dlnaModalOpen {
		t.Fatal("expected 投电视 to open DLNA cast modal")
	}
	a.cancelDLNADiscovery()

	// Non-writable remote config must NOT show 上移/下移.
	remoteCfg := &model.Config{
		ID:        "cfg-r54-remote-ro",
		Title:     "远程只读源",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.com/list.m3u",
		Channels: []model.Channel{
			{model.KeyName: "远程频道", model.KeyURL: "http://live.example/r1.m3u8", model.KeyGroupTitle: "默认"},
		},
	}
	remoteCfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(remoteCfg, true); err != nil {
		t.Fatalf("saveAndActivateConfig remote: %v", err)
	}
	a.channelMenuOpenKey = ""
	a.selectedFilter = ""
	view.Frame()
	if err := view.Click("更多操作：远程频道"); err != nil {
		t.Fatalf("open remote channel menu: %v", err)
	}
	if slices.Contains(view.Menu(), "上移") || slices.Contains(view.Menu(), "下移") {
		t.Fatalf("non-writable remote config must not expose 上移/下移, menu=%q", view.Menu())
	}
	if !slices.Contains(view.Menu(), "投电视") {
		t.Fatalf("remote config channel menu should still expose 投电视, menu=%q", view.Menu())
	}
}

func TestRound54PagesRecentlyPlayedCap(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.showRecently = true
	a.settings.recentlyMax = 5

	cfg := source.NewBlankConfig("最近播放测试", &model.Channel{
		model.KeyName: "占位频道", model.KeyURL: "http://live.example/placeholder.m3u8", model.KeyGroupTitle: "默认",
	})
	cfg.ID = "cfg-r54-recent"
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("saveAndActivateConfig: %v", err)
	}

	for i := 1; i <= 5; i++ {
		ch := model.Channel{
			model.KeyName: fmt.Sprintf("最近频道-%d", i),
			model.KeyURL:  fmt.Sprintf("http://live.example/recent-%d.m3u8", i),
		}
		ch.EnsureKey()
		a.recentPlayed = append(a.recentPlayed, model.RecentlyPlay{
			Key:      ch.Key(),
			ConfigID: cfg.ID,
			Channel:  ch,
		})
	}

	view := ui.NewTester(a.renderChannelsPage, 960, 600)
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("最近频道-%d", i)
		if !view.HasText(name) {
			t.Fatalf("expected %q visible when recentlyMax=5, texts=%q", name, view.Texts())
		}
	}

	// Lowering recentlyMax in Settings must immediately cap the rendered strip without a new play event.
	a.settings.recentlyMax = 2
	view.Frame()
	if !view.HasText("最近频道-1") || !view.HasText("最近频道-2") {
		t.Fatalf("expected top 2 recent channels visible, texts=%q", view.Texts())
	}
	for i := 3; i <= 5; i++ {
		name := fmt.Sprintf("最近频道-%d", i)
		if view.HasText(name) {
			t.Fatalf("expected %q hidden when recentlyMax=2, texts=%q", name, view.Texts())
		}
	}
}

func TestRound54PagesAutoRefreshPreviewStaleThumbnail(t *testing.T) {
	dir := t.TempDir()
	sampleJPG := filepath.Join(dir, "sample.jpg")
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, color.RGBA{R: 32, G: 128, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("encode sample jpeg: %v", err)
	}
	if err := os.WriteFile(sampleJPG, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write sample jpeg: %v", err)
	}

	logFile := filepath.Join(dir, "ffmpeg-calls.log")
	fakeFFmpeg := filepath.Join(dir, "fake-ffmpeg.sh")
	script := fmt.Sprintf(`#!/bin/sh
out=""
for arg in "$@"; do
  out="$arg"
done
echo "call" >> %q
echo "  Stream #0:0: Video: h264, yuv420p, 1920x1080" >&2
cp %q "$out"
`, logFile, sampleJPG)
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}

	countCalls := func() int {
		raw, err := os.ReadFile(logFile)
		if err != nil {
			return 0
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) == 1 && lines[0] == "" {
			return 0
		}
		return len(lines)
	}

	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.showPreview = true
	a.settings.showDelay = false
	a.previewMgr = preview.NewManager(filepath.Join(dir, "cache"), fakeFFmpeg, 2, 3*time.Second)

	var dispatchCount atomic.Int32
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) {
			dispatchCount.Add(1)
			fn()
		},
	})

	ch := model.Channel{
		model.KeyName:       "测试台",
		model.KeyURL:        "file:///tmp/demo-stream.ts",
		model.KeyGroupTitle: "默认",
	}
	cfg := &model.Config{
		ID:                 "cfg-r54-autorefresh",
		Title:              "自动刷新预览源",
		Type:               model.ConfigTypeRemote,
		RemoteURL:          "https://example.com/auto.m3u",
		AutoRefreshPreview: true,
		Channels:           []model.Channel{ch},
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("saveAndActivateConfig: %v", err)
	}
	curCfg := a.findConfigByID(cfg.ID)
	curCh := curCfg.Channels[0]
	cacheKey := a.channelProbeCacheKey(curCfg, curCh)

	// 1. Initial capture populates cache (1 call).
	initialDone := make(chan preview.ThumbnailResult, 1)
	a.previewMgr.RequestThumbnail(context.Background(), preview.ThumbnailRequest{
		Key:       cacheKey,
		StreamURL: curCh.URL(),
	}, func(res preview.ThumbnailResult) {
		initialDone <- res
	})
	select {
	case res := <-initialDone:
		if res.Err != nil || res.Image == nil {
			t.Fatalf("initial thumbnail grab failed: err=%v img=%v", res.Err, res.Image)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial thumbnail grab")
	}
	if got := countCalls(); got != 1 {
		t.Fatalf("expected 1 ffmpeg call after initial grab, got %d", got)
	}
	if a.previewMgr.IsThumbnailStale(cacheKey, autoRefreshPreviewMaxAge) {
		t.Fatal("freshly captured thumbnail must not be stale")
	}

	// 2. Fresh thumbnail must NOT trigger RequestRefresh.
	a.requestChannelPreviewAndLatency(curCfg, curCh, false)
	time.Sleep(100 * time.Millisecond)
	if got := countCalls(); got != 1 {
		t.Fatalf("fresh thumbnail should not trigger refresh, calls=%d", got)
	}

	// 3. invalidateConfigThumbnails marks thumbnail stale WITHOUT blanking existing preview.
	a.invalidateConfigThumbnails(curCfg)
	if !a.previewMgr.IsThumbnailStale(cacheKey, autoRefreshPreviewMaxAge) {
		t.Fatal("expected thumbnail marked stale after invalidateConfigThumbnails")
	}
	if cachedImg, ok := a.previewMgr.GetThumbnail(cacheKey); !ok || cachedImg == nil {
		t.Fatal("invalidateConfigThumbnails must keep existing cached preview image")
	}

	// 4. AutoRefreshPreview=false or previewPaused=true must NOT call RequestRefresh.
	curCfg.AutoRefreshPreview = false
	a.requestChannelPreviewAndLatency(curCfg, curCh, false)
	time.Sleep(100 * time.Millisecond)
	if got := countCalls(); got != 1 {
		t.Fatalf("AutoRefreshPreview=false must not refresh stale thumbnail, calls=%d", got)
	}

	curCfg.AutoRefreshPreview = true
	a.previewPaused = true
	a.requestChannelPreviewAndLatency(curCfg, curCh, false)
	time.Sleep(100 * time.Millisecond)
	if got := countCalls(); got != 1 {
		t.Fatalf("previewPaused=true must not refresh stale thumbnail, calls=%d", got)
	}

	// 5. AutoRefreshPreview=true + !previewPaused + stale cached thumbnail triggers RequestRefresh.
	a.previewPaused = false
	a.requestChannelPreviewAndLatency(curCfg, curCh, false)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if countCalls() >= 2 && !a.previewMgr.IsThumbnailStale(cacheKey, autoRefreshPreviewMaxAge) && dispatchCount.Load() >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := countCalls(); got != 2 {
		t.Fatalf("expected stale thumbnail to trigger RequestRefresh (2 calls), got %d", got)
	}
	if a.previewMgr.IsThumbnailStale(cacheKey, autoRefreshPreviewMaxAge) {
		t.Fatal("expected thumbnail to become fresh after background RequestRefresh")
	}
	if dispatchCount.Load() < 1 {
		t.Fatal("expected RequestRefresh completion to dispatch UI repaint/bitmap refresh")
	}
	if res, ok := a.previewMgr.GetResolution(cacheKey); !ok || res != "1080P" {
		t.Fatalf("expected refreshed resolution 1080P, got (%q, %v)", res, ok)
	}
}
