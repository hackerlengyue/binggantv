package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"kankan/internal/model"
	"kankan/internal/preview"
	"kankan/internal/store"
)

// round58Seed creates an app over an in-memory store holding one writable config with three
// channels and two favorites, so every page has something to list.
func round58Seed(t *testing.T) (*app, *store.Store, *model.Config) {
	t.Helper()
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	a.activeTab = "channels"
	a.settings.listStyle = "宫格"
	a.settings.showDelay = false
	a.settings.showResolution = false
	a.settings.showRecently = true

	cfg := &model.Config{
		ID:    "cfg-r58-pages",
		Title: "双语页面测试",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "央视一套", model.KeyURL: "http://live.example/r58-1.m3u8", model.KeyGroupTitle: "央视"},
			{model.KeyName: "卫视一套", model.KeyURL: "http://live.example/r58-2.m3u8", model.KeyGroupTitle: "卫视"},
			{model.KeyName: "影视一套", model.KeyURL: "http://live.example/r58-3.m3u8", model.KeyGroupTitle: "影视"},
		},
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save config: %v", err)
	}
	cur := a.findConfigByID(cfg.ID)

	for i, name := range []string{"收藏甲", "收藏乙"} {
		ch := model.Channel{
			model.KeyName:       name,
			model.KeyURL:        fmt.Sprintf("http://live.example/r58-fav-%d.m3u8", i),
			model.KeyGroupTitle: "默认",
		}
		ch.EnsureKey()
		if err := st.UpsertFavorite(model.Favorite{Key: ch.Key(), Seq: i, Channel: ch}); err != nil {
			t.Fatalf("UpsertFavorite %s: %v", name, err)
		}
	}
	a.reloadFromStore()
	cur = a.findConfigByID(cfg.ID)
	a.recentPlayed = []model.RecentlyPlay{{Key: cur.Channels[0].Key(), ConfigID: cur.ID, Channel: cur.Channels[0]}}
	return a, st, cur
}

// round58Require checks every want renders and every notWant is absent.
func round58Require(t *testing.T, view *ui.Tester, want, notWant []string) {
	t.Helper()
	view.Frame()
	for _, w := range want {
		if !view.HasText(w) {
			t.Fatalf("expected %q to render, texts=%q", w, view.Texts())
		}
	}
	for _, n := range notWant {
		if view.HasText(n) {
			t.Fatalf("expected %q to be localized away, texts=%q", n, view.Texts())
		}
	}
}

// Round 58: the Channels, Favorites, Configs and Search pages, the batch bars, and the category
// and channel detail modals render cleanly in zh-Hans and English. zh-Hans keeps every phrase the
// earlier rounds click by, and English localizes the phrases the dictionary already covers while
// still falling back cleanly to zh-Hans for the rest.
func TestRound58PagesRenderLocalized(t *testing.T) {
	a, _, cur := round58Seed(t)
	_ = cur
	a.batchSelected = make(map[string]bool)

	// zh-Hans: the literal source phrases stay clickable and visible.
	a.settings.language = "简体中文"
	a.batchSelectMode = false
	zhChannels := ui.NewTester(a.renderChannelsPage, 1000, 720)
	round58Require(t, zhChannels, []string{"最近播放", "清空", "央视一套"}, nil)
	if err := zhChannels.Click("播放 央视一套"); err != nil {
		t.Fatalf("zh-Hans play button label: %v", err)
	}

	a.batchSelectMode = true
	zhBatch := ui.NewTester(a.renderChannelsPage, 1000, 720)
	round58Require(t, zhBatch, []string{"已选 0 / 3 个频道", "全选当前", "取消全选", "反选", "导出 M3U", "移动分组...", "删除选中", "完成"}, nil)

	a.activeTab = "favorites"
	a.batchSelectMode = true
	clear(a.batchSelected)
	zhFav := ui.NewTester(a.renderFavoritesPage, 1000, 720)
	round58Require(t, zhFav, []string{"已选 0 / 2 个频道", "全选当前", "取消全选", "反选", "删除选中", "完成"}, []string{"移动分组..."})

	a.batchSelectMode = false
	zhConfigs := ui.NewTester(a.renderConfigsPage, 900, 700)
	round58Require(t, zhConfigs, []string{"双语页面测试"}, nil)
	a.configsEditMode = true
	zhConfigsEdit := ui.NewTester(a.renderConfigsPage, 900, 700)
	round58Require(t, zhConfigsEdit, []string{"编辑"}, nil)
	a.configsEditMode = false

	a.globalSearchQuery = ""
	zhSearch := ui.NewTester(a.renderSearchPage, 900, 600)
	round58Require(t, zhSearch, []string{"请输入您想要搜索的频道名称", "不区分大小写"}, nil)
	a.globalSearchQuery = "央视"
	zhSearchResults := ui.NewTester(a.renderSearchPage, 900, 600)
	round58Require(t, zhSearchResults, []string{"共 1 个频道", "央视一套"}, nil)

	// English: dictionary-backed chrome is translated, uncatalogued phrases fall back to zh-Hans
	// rather than rendering blank, and the pages keep working.
	a.settings.language = "English"
	a.activeTab = "channels"
	a.batchSelectMode = false
	a.globalSearchQuery = ""
	enChannels := ui.NewTester(a.renderChannelsPage, 1000, 720)
	round58Require(t, enChannels, []string{"Recently Played", "Clear", "央视一套"}, []string{"最近播放"})
	if _, ok := enChannels.Access("Play 央视一套"); !ok {
		t.Fatalf("English play button must be named %q, accesses=%+v", "Play 央视一套", enChannels.AccessAll())
	}

	a.batchSelectMode = true
	enBatch := ui.NewTester(a.renderChannelsPage, 1000, 720)
	round58Require(t, enBatch, []string{"Export M3U", "Done"}, []string{"导出 M3U", "完成"})

	a.activeTab = "favorites"
	clear(a.batchSelected)
	enFav := ui.NewTester(a.renderFavoritesPage, 1000, 720)
	round58Require(t, enFav, []string{"Done"}, []string{"完成"})

	a.batchSelectMode = false
	a.configsEditMode = true
	enConfigsEdit := ui.NewTester(a.renderConfigsPage, 900, 700)
	round58Require(t, enConfigsEdit, []string{"Edit", "双语页面测试"}, []string{"编辑"})
	a.configsEditMode = false

	a.globalSearchQuery = "央视"
	enSearch := ui.NewTester(a.renderSearchPage, 900, 600)
	if !enSearch.HasText("央视一套") {
		t.Fatalf("English search results must still list the channel, texts=%q", enSearch.Texts())
	}
	a.globalSearchQuery = ""
	enSearchEmpty := ui.NewTester(a.renderSearchPage, 900, 600)
	if len(enSearchEmpty.Texts()) == 0 {
		t.Fatal("English search empty state must render text")
	}

	// The category modal renders translated chrome, and the rename row's Cancel too.
	a.catModalCfgID = cur.ID
	a.catModalOpen = true
	a.catRenameOrig = cur.CategoryList[0]
	a.catRenameNew = cur.CategoryList[0]
	enCat := ui.NewTester(a.renderCategoryManageModal, 800, 700)
	round58Require(t, enCat, []string{"Done", "Cancel"}, []string{"完成"})
	a.settings.language = "简体中文"
	zhCat := ui.NewTester(a.renderCategoryManageModal, 800, 700)
	round58Require(t, zhCat, []string{"频道分类", "全部启用", "全部禁用", "取消", "保存"}, nil)
	a.catRenameOrig = ""
	a.catModalOpen = false

	// The channel detail modal keeps its row labels and copies the URL row.
	a.settings.language = "English"
	a.openChannelDetailModal(cur.ID, cur.Channels[0])
	enDetail := ui.NewTester(a.renderChannelDetailModal, 700, 700)
	round58Require(t, enDetail, []string{"Channel Details", "Close", "Channel Name"}, []string{"频道详情"})
	a.settings.language = "简体中文"
	zhDetail := ui.NewTester(a.renderChannelDetailModal, 700, 700)
	round58Require(t, zhDetail, []string{"频道详情", "关闭", "频道名称", "所属分类", "台标链接", "播放地址"}, nil)
	a.detailChModalOpen = false
}

// Round 58: Channels batch mode selects the listed channels with Cmd+A, flips them with 反选,
// clears them with 取消全选, and leaves the mode cleanly with Esc.
func TestRound58PagesBatchSelectAllInvertEscape(t *testing.T) {
	a, _, cur := round58Seed(t)
	a.settings.language = "简体中文"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)
	idOf := func(name string) string {
		return cur.Channels[slices.IndexFunc(cur.Channels, func(ch model.Channel) bool { return ch.Name() == name })].EntryID()
	}

	view := ui.NewTester(a.renderChannelsPage, 1000, 720)
	if !view.HasText("已选 0 / 3 个频道") {
		t.Fatalf("expected 0 / 3 selected, texts=%q", view.Texts())
	}

	// Cmd+A with no cell focused still selects every listed channel through the page shortcut.
	view.Key(ui.Cmd, ui.KeyA)
	view.Frame()
	if !view.HasText("已选 3 / 3 个频道") {
		t.Fatalf("Cmd+A must select all listed channels, texts=%q", view.Texts())
	}
	if !a.batchSelected[idOf("央视一套")] || !a.batchSelected[idOf("卫视一套")] || !a.batchSelected[idOf("影视一套")] {
		t.Fatalf("Cmd+A selection = %v, want all three", a.batchSelected)
	}

	// 反选 flips every listed channel back to none, then to all again.
	if err := view.Click("反选"); err != nil {
		t.Fatalf("click 反选: %v", err)
	}
	if !view.HasText("已选 0 / 3 个频道") || len(a.batchSelected) != 0 {
		t.Fatalf("反选 must deselect all when all were selected: texts=%q selected=%v", view.Texts(), a.batchSelected)
	}
	if err := view.Click("反选"); err != nil {
		t.Fatalf("second click 反选: %v", err)
	}
	if !view.HasText("已选 3 / 3 个频道") || !a.batchSelected[idOf("卫视一套")] {
		t.Fatalf("反选 must select all when none were selected: texts=%q selected=%v", view.Texts(), a.batchSelected)
	}

	// 取消全选 clears the listed selection.
	if err := view.Click("取消全选"); err != nil {
		t.Fatalf("click 取消全选: %v", err)
	}
	if !view.HasText("已选 0 / 3 个频道") || len(a.batchSelected) != 0 {
		t.Fatalf("取消全选 must clear the selection: texts=%q selected=%v", view.Texts(), a.batchSelected)
	}

	// 全选当前 still selects everything, as the earlier rounds rely on.
	if err := view.Click("全选当前"); err != nil {
		t.Fatalf("click 全选当前: %v", err)
	}
	if !view.HasText("已选 3 / 3 个频道") {
		t.Fatalf("全选当前 must select all, texts=%q", view.Texts())
	}

	// Esc leaves batch mode and clears the selection, and the bar is gone next frame.
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if a.batchSelectMode {
		t.Fatal("Esc must leave batch mode")
	}
	if len(a.batchSelected) != 0 {
		t.Fatalf("Esc must clear the selection, selected=%v", a.batchSelected)
	}
	if a.homeGridState.Selection != nil || a.homeListGridState.Selection != nil || a.homeSimpleGridState.Selection != nil {
		t.Fatal("Esc must drop the grids' batch Selections")
	}
	if view.HasText("已选 0 / 3 个频道") {
		t.Fatalf("the batch bar must be gone after Esc, texts=%q", view.Texts())
	}
}

// Round 58: 反选 flips the listed channels only; a selection hidden by a category filter keeps
// its mark, as 删除选中 and 移动分组 only act on the listed channels.
func TestRound58PagesBatchInvertKeepsFilteredSelection(t *testing.T) {
	a, _, cur := round58Seed(t)
	a.settings.language = "简体中文"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)
	hiddenID := cur.Channels[0].EntryID() // 央视一套, hidden by the 卫视 filter
	a.batchSelected[hiddenID] = true
	a.selectedFilter = "卫视"

	view := ui.NewTester(a.renderChannelsPage, 1000, 720)
	if !view.HasText("已选 0 / 1 个频道") {
		t.Fatalf("expected the badge to count the listed selection, texts=%q", view.Texts())
	}
	if err := view.Click("反选"); err != nil {
		t.Fatalf("click 反选: %v", err)
	}
	if !view.HasText("已选 1 / 1 个频道") {
		t.Fatalf("反选 must select the listed channel, texts=%q", view.Texts())
	}
	if !a.batchSelected[hiddenID] {
		t.Fatalf("反选 must keep the selection the filter hides, selected=%v", a.batchSelected)
	}
	if err := view.Click("取消全选"); err != nil {
		t.Fatalf("click 取消全选: %v", err)
	}
	if !a.batchSelected[hiddenID] {
		t.Fatalf("取消全选 must keep the selection the filter hides, selected=%v", a.batchSelected)
	}
	if !view.HasText("已选 0 / 1 个频道") {
		t.Fatalf("取消全选 must clear the listed channel only, texts=%q", view.Texts())
	}
}

// Round 58: Favorites gets the same Cmd+A and Esc keys; Cmd+A selects the listed favorites and
// Esc leaves batch mode.
func TestRound58PagesFavoritesBatchKeys(t *testing.T) {
	a, _, _ := round58Seed(t)
	a.settings.language = "简体中文"
	a.activeTab = "favorites"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)

	view := ui.NewTester(a.renderFavoritesPage, 1000, 720)
	view.Key(ui.Cmd, ui.KeyA)
	view.Frame()
	if !view.HasText("已选 2 / 2 个频道") {
		t.Fatalf("Cmd+A must select both favorites, texts=%q", view.Texts())
	}
	if err := view.Click("反选"); err != nil {
		t.Fatalf("click 反选 on favorites: %v", err)
	}
	if !view.HasText("已选 0 / 2 个频道") {
		t.Fatalf("反选 must clear both favorites, texts=%q", view.Texts())
	}

	view.Key(ui.Cmd, ui.KeyA)
	view.Frame()
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if a.batchSelectMode || len(a.batchSelected) != 0 {
		t.Fatalf("Esc must leave favorites batch mode cleanly: mode=%v selected=%v", a.batchSelectMode, a.batchSelected)
	}
	if a.favGridState.Selection != nil || a.favListGridState.Selection != nil || a.favSimpleGridState.Selection != nil {
		t.Fatal("Esc must drop the favorites grids' batch Selections")
	}
}

// Round 58: in Configs edit mode, Cmd+A chooses exactly the listed configs (archived ones only
// while they are shown) and Esc leaves edit mode with an empty selection.
func TestRound58PagesConfigsEditKeys(t *testing.T) {
	a, _, _ := round58Seed(t)
	a.settings.language = "简体中文"
	a.activeTab = "configs"
	a.configsEditMode = true
	a.configsEditSelected = make(map[string]bool)

	archived := &model.Config{ID: "cfg-r58-archived", Title: "已归档配置", Type: model.ConfigTypeLocal, Archive: true}
	archived.NormalizeDefaults()
	if err := a.saveAndActivateConfig(archived, false); err != nil {
		t.Fatalf("save archived config: %v", err)
	}

	view := ui.NewTester(a.renderConfigsPage, 900, 700)
	view.Key(ui.Cmd, ui.KeyA)
	view.Frame()
	if len(a.configsEditSelected) != 1 || !a.configsEditSelected["cfg-r58-pages"] {
		t.Fatalf("Cmd+A must choose the one listed config, selected=%v", a.configsEditSelected)
	}

	a.showArchivedConfigs = true
	view.Frame()
	view.Key(ui.Cmd, ui.KeyA)
	view.Frame()
	if !a.configsEditSelected["cfg-r58-pages"] || !a.configsEditSelected["cfg-r58-archived"] {
		t.Fatalf("with archived configs shown, Cmd+A must choose both, selected=%v", a.configsEditSelected)
	}

	a.configsBatchDeleteIDs = []string{"cfg-r58-pages"}
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if a.configsEditMode {
		t.Fatal("Esc must leave configs edit mode")
	}
	if len(a.configsEditSelected) != 0 || len(a.configsBatchDeleteIDs) != 0 {
		t.Fatalf("Esc must clear the edit selection and pending deletes: selected=%v deletes=%v",
			a.configsEditSelected, a.configsBatchDeleteIDs)
	}
}

// Round 58: a config row applies on a double click, and the quick 应用 control still applies on
// a single click.
func TestRound58PagesConfigDoubleClickApplies(t *testing.T) {
	a, _, _ := round58Seed(t)
	a.settings.language = "简体中文"
	a.activeTab = "configs"

	second := &model.Config{ID: "cfg-r58-second", Title: "第二配置", Type: model.ConfigTypeLocal}
	second.NormalizeDefaults()
	if err := a.saveAndActivateConfig(second, false); err != nil {
		t.Fatalf("save second config: %v", err)
	}
	if a.activeConfigID != "cfg-r58-pages" {
		t.Fatalf("expected the first config active, got %q", a.activeConfigID)
	}

	view := ui.NewTester(a.renderConfigsPage, 900, 700)
	title, ok := view.Find("第二配置")
	if !ok {
		t.Fatalf("config title not found, texts=%q", view.Texts())
	}
	// A double click away from the row's own controls lands on the card.
	x, y := title.X+6, title.Y+title.H/2
	view.ClickAt(x, y)
	view.ClickAt(x, y)
	view.Frame()
	if a.activeConfigID != "cfg-r58-second" {
		t.Fatalf("double-clicking a config row must apply it, active=%q", a.activeConfigID)
	}

	// The quick 应用 control still applies on one click.
	if err := view.Click("应用 双语页面测试"); err != nil {
		t.Fatalf("click 应用 control: %v", err)
	}
	if a.activeConfigID != "cfg-r58-pages" {
		t.Fatalf("the 应用 control must apply the config, active=%q", a.activeConfigID)
	}
}

// round58PNG returns a valid w×h PNG.
func round58PNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{R: uint8(x * 8), G: uint8(y * 8), B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// round58HugeHeaderPNG returns a PNG whose valid header declares w×h pixels and carries no
// pixel data, as a decompression bomb does.
func round58HugeHeaderPNG(t *testing.T, w, h uint32) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // color type: RGBA
	writePNGChunk := func(typ string, data []byte) {
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(data)))
		buf.Write(length[:])
		buf.WriteString(typ)
		buf.Write(data)
		crc := crc32.NewIEEE()
		_, _ = crc.Write([]byte(typ))
		_, _ = crc.Write(data)
		var sum [4]byte
		binary.BigEndian.PutUint32(sum[:], crc.Sum32())
		buf.Write(sum[:])
	}
	writePNGChunk("IHDR", ihdr)
	writePNGChunk("IEND", nil)
	return buf.Bytes()
}

// Round 58: 导入本地台标 validates the picked file, stores it as a PNG named by the channel's
// normalized name in the user logo folder, and points chFormLogo at it. A text file, a huge
// header and a missing channel name are refused with an error notice.
func TestRound58PagesImportCustomLogo(t *testing.T) {
	a, _, _ := round58Seed(t)
	a.settings.language = "简体中文"
	dir := t.TempDir()
	prevDir := userConfigDir
	userConfigDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { userConfigDir = prevDir })

	src := filepath.Join(dir, "pick.png")
	if err := os.WriteFile(src, round58PNG(t, 80, 40), 0o600); err != nil {
		t.Fatalf("write source png: %v", err)
	}
	a.chFormName = "测试频道"
	a.chFormLogo = ""

	a.pendingToasts = nil
	dest, err := a.applyCustomLogoFile(src, "测试频道")
	if err != nil {
		t.Fatalf("applyCustomLogoFile: %v", err)
	}
	// Round 58 stores non-ASCII channel names under a collision-free hashed stem
	// (h~<sha256>.png): macOS compares filenames normalization-insensitively, so
	// "测试频道" may not be embedded verbatim. The file must still live in the
	// custom logos folder and resolve by the channel's own name.
	logosDir := filepath.Join(dir, "kankan", "logos")
	if got := filepath.Dir(dest); got != logosDir {
		t.Fatalf("stored logo = %q, want a file inside %q", dest, logosDir)
	}
	if !strings.HasSuffix(dest, ".png") || strings.Contains(filepath.Base(dest), "测试频道") {
		t.Fatalf("stored logo = %q, want a hashed .png filename", dest)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("stored logo file missing: %v", err)
	}
	resolver := preview.NewLogoResolver(logosDir)
	if got := resolver.ResolvePath("测试频道", false); got != dest {
		t.Fatalf("LogoResolver.ResolvePath(测试频道) = %q, want %q", got, dest)
	}
	if a.chFormLogo != dest {
		t.Fatalf("chFormLogo = %q, want %q", a.chFormLogo, dest)
	}
	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read stored logo: %v", err)
	}
	if _, format, err := image.DecodeConfig(bytes.NewReader(raw)); err != nil || format != "png" {
		t.Fatalf("stored logo is not a PNG: format=%q err=%v", format, err)
	}

	// 导入本地台标... goes through the picker stub and sets chFormLogo with a success notice.
	other := filepath.Join(dir, "other.jpg")
	if err := os.WriteFile(other, round58PNG(t, 32, 32), 0o600); err != nil {
		t.Fatalf("write other png: %v", err)
	}
	prevPick := pickLogoFile
	pickLogoFile = func(mygo.OpenDialogOptions) ([]string, error) { return []string{other}, nil }
	t.Cleanup(func() { pickLogoFile = prevPick })
	a.chFormLogo = ""
	a.pendingToasts = nil
	a.importCustomLogoFromFile()
	if a.chFormLogo == "" {
		t.Fatal("importCustomLogoFromFile must set chFormLogo")
	}
	if len(a.pendingToasts) == 0 || !strings.HasPrefix(a.pendingToasts[len(a.pendingToasts)-1].Title, "已导入台标：") {
		t.Fatalf("expected an import success notice, toasts=%+v", a.pendingToasts)
	}

	// A text file is refused as an unrecognised image.
	txt := filepath.Join(dir, "notes.png")
	if err := os.WriteFile(txt, []byte("not an image"), 0o600); err != nil {
		t.Fatalf("write text file: %v", err)
	}
	if _, err := a.applyCustomLogoFile(txt, "测试频道"); err == nil {
		t.Fatal("a text file must not import as a logo")
	}

	// A PNG header declaring far too many pixels is refused before it is decoded.
	huge := filepath.Join(dir, "huge.png")
	if err := os.WriteFile(huge, round58HugeHeaderPNG(t, 20000, 20000), 0o600); err != nil {
		t.Fatalf("write huge png: %v", err)
	}
	if _, err := a.applyCustomLogoFile(huge, "测试频道"); err == nil {
		t.Fatal("an oversized logo must be refused")
	}

	// Without a channel name the file cannot be matched to a channel.
	a.chFormName = ""
	if _, err := a.applyCustomLogoFile(src, ""); err == nil {
		t.Fatal("a logo import without a channel name must be refused")
	}

	// The modal's button renders its label.
	btn := ui.NewTester(a.renderChannelLogoImportButton, 420, 120)
	if !btn.HasText("导入本地台标...") {
		t.Fatalf("expected the import button label, texts=%q", btn.Texts())
	}
}

// Round 58: Cmd+A over a text field keeps its text-selecting meaning instead of choosing every
// channel behind it.
func TestRound58PagesCmdAKeepsTextSelection(t *testing.T) {
	a, _, _ := round58Seed(t)
	a.settings.language = "简体中文"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)

	var query string
	view := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Grow(1).Children(func() {
			field.SearchBar(c.Key("r58-query"), &query, field.SearchBarProps{
				Placeholder: "搜索",
				Variant:     field.InputOutlined,
				Size:        theme.Small,
			}).Label("r58-query")
			a.renderChannelsPage(c)
		})
	}, 1000, 760)
	if err := view.Click("r58-query"); err != nil {
		t.Fatalf("focus the search field: %v", err)
	}
	view.Frame()
	view.Key(ui.Cmd, ui.KeyA)
	view.Frame()
	if len(a.batchSelected) != 0 {
		t.Fatalf("Cmd+A in a focused text field must not select channels, selected=%v", a.batchSelected)
	}
}
