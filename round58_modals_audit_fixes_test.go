package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"

	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/scan"
	"kankan/internal/source"
	"kankan/internal/store"
)

func round58ModalsApp(t *testing.T) *app {
	t.Helper()
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	return a
}

// TestRound58ModalsClosedAlertDialogKeepsSiblingKey verifies the delete-confirm dialog only
// claims its MyGo key while it is open: with the dialog closed, a sibling built afterwards
// must keep its own key and stay clickable. AlertDialog returns before building anything when
// closed, so calling c.Key outside the open guard would hand its key to the next sibling.
func TestRound58ModalsClosedAlertDialogKeepsSiblingKey(t *testing.T) {
	a := round58ModalsApp(t)
	a.deleteConfirmOpen = false
	a.deleteConfirmCfgID = ""

	clicks := 0
	view := func(c *ui.Context) {
		a.renderDeleteConfirmDialog(c)
		if action.Button(c.Key("alert-delete-cfg"), "sibling", action.ButtonProps{}).Clicked() {
			clicks++
		}
	}
	qt := ui.NewTester(view, 420, 320)
	qt.Frame()
	if err := qt.Click("sibling"); err != nil {
		t.Fatalf("sibling button was not reachable next to a closed AlertDialog: %v", err)
	}
	if clicks != 1 {
		t.Fatalf("sibling clicks = %d, want 1", clicks)
	}
	if a.deleteConfirmOpen {
		t.Fatalf("closed delete-confirm dialog set deleteConfirmOpen")
	}
}

// TestRound58ModalsRendersAllClosedModalsAtSmallWindow is a smoke guard for the keyed modal
// migration: every modal renderer runs with its flag closed at 720x480 without panicking,
// and a trailing sibling still receives input.
func TestRound58ModalsRendersAllClosedModalsAtSmallWindow(t *testing.T) {
	a := round58ModalsApp(t)
	clicks := 0
	view := func(c *ui.Context) {
		a.renderModals(c)
		if action.Button(c.Key("after-modals"), "after", action.ButtonProps{}).Clicked() {
			clicks++
		}
	}
	qt := ui.NewTester(view, 720, 480)
	qt.Frame()
	if err := qt.Click("after"); err != nil {
		t.Fatalf("sibling after renderModals not reachable: %v", err)
	}
	if clicks != 1 {
		t.Fatalf("after-modals clicks = %d, want 1", clicks)
	}
}

// TestRound58ModalsFavoriteEditRejectsConcurrentRestore verifies the favorite editor CASes
// the stored row against the snapshot it loaded: a backup restore that lands while the modal
// is open is reported and the restored row is kept, never overwritten by stale form fields.
func TestRound58ModalsFavoriteEditRejectsConcurrentRestore(t *testing.T) {
	a := round58ModalsApp(t)
	orig := model.Channel{
		model.KeyName:       "CCTV-1 收藏",
		model.KeyURL:        "http://fav.example/round58.m3u8",
		model.KeyGroupTitle: "央视",
	}
	if err := a.toggleFavorite(orig); err != nil {
		t.Fatalf("seed favorite: %v", err)
	}
	if len(a.favorites) != 1 {
		t.Fatalf("favorites = %d, want 1", len(a.favorites))
	}
	before := a.favorites[0]
	a.openEditChannelModal("", before.Channel, true)
	if _, ok := a.favoriteEditSnapshot(); !ok {
		t.Fatalf("edit favorite modal did not snapshot the row")
	}

	// A restore replaces the stored row's metadata while the editor is open. The restore keeps
	// the identity key (logo is not part of it), so the stale editor's save still targets an
	// existing row that no longer matches its snapshot.
	restored := before.Channel.Clone()
	restored[model.KeyTvgLogo] = "restored-logo.png"
	restoredFav := model.Favorite{Key: before.Key, Channel: restored, Seq: before.Seq, CreatedAt: before.CreatedAt}
	if _, err := a.store.UpdateFavoriteChecked(before.Key, before, restoredFav); err != nil {
		t.Fatalf("simulate restore: %v", err)
	}

	// The user saves their stale form on top.
	a.editChName = "用户改的名字"
	a.editChURL = orig.URL()
	a.saveEditedChannel()
	if !a.editChModalOpen {
		t.Fatalf("conflicting save closed the editor")
	}
	if a.editChError == "" {
		t.Fatalf("conflicting save surfaced no error")
	}
	if !strings.Contains(a.editChError, store.ErrFavoriteConflict.Error()) {
		t.Fatalf("conflict error = %q, want it to mention %q", a.editChError, store.ErrFavoriteConflict.Error())
	}
	rows, err := a.store.ListFavorites()
	if err != nil {
		t.Fatalf("list favorites: %v", err)
	}
	if len(rows) != 1 || rows[0].Channel[model.KeyTvgLogo] != "restored-logo.png" || rows[0].Channel.Name() == "用户改的名字" {
		t.Fatalf("restored favorite was clobbered: %+v", rows)
	}
	if len(a.favorites) != 1 || a.favorites[0].Channel[model.KeyTvgLogo] != "restored-logo.png" {
		t.Fatalf("in-memory favorites not reloaded after conflict: %+v", a.favorites)
	}
}

// TestRound58ModalsScanSaveOwnershipToken verifies a save completion only clears the busy
// flag while it still owns the slot: an older completion arriving after a newer save started
// cannot re-enable the buttons mid-write.
func TestRound58ModalsScanSaveOwnershipToken(t *testing.T) {
	a := round58ModalsApp(t)
	tok := a.beginScanSave()
	if tok == 0 {
		t.Fatalf("first save did not claim the slot")
	}
	if again := a.beginScanSave(); again != 0 {
		t.Fatalf("second save while busy got token %d, want 0", again)
	}
	if !a.isScanSaving() {
		t.Fatalf("save slot not busy")
	}
	a.endScanSave(tok + 1) // a stale completion
	if !a.isScanSaving() {
		t.Fatalf("stale completion cleared the newer save's busy flag")
	}
	a.endScanSave(tok)
	if a.isScanSaving() {
		t.Fatalf("owner completion did not clear the busy flag")
	}

	// A save that fails validation must release its slot, or the buttons stay disabled.
	a.scanResults = nil
	a.saveScanResultsAsConfig(0, "全部")
	if a.isScanSaving() {
		t.Fatalf("failed save left the busy flag set")
	}
	if a.scanErr == "" {
		t.Fatalf("failed save did not report an error")
	}
}

// TestRound58ModalsQuickPlayLocalSizeIsAsync verifies local video size labels never stat the
// file on the render thread: a parked stat must not block Frame, and the label appears only
// after the background probe finishes and a later frame picks it up.
func TestRound58ModalsQuickPlayLocalSizeIsAsync(t *testing.T) {
	a := round58ModalsApp(t)
	a.quickPlayTab = 1
	dir := t.TempDir()
	path := filepath.Join(dir, "round58-local.mp4")
	if err := os.WriteFile(path, make([]byte, 3072), 0o600); err != nil {
		t.Fatalf("write video: %v", err)
	}
	a.localVideoHistory = []localVideoRecord{{Name: "round58-local.mp4", Path: path}}

	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }
	var stats int32
	origStat := localVideoStatFn
	localVideoStatFn = func(name string) (fs.FileInfo, error) {
		atomic.AddInt32(&stats, 1)
		<-release
		return round58ModalsFakeInfo{size: 3072}, nil
	}
	t.Cleanup(func() {
		releaseProbe()
		localVideoStatFn = origStat
		resetLocalVideoSizeCache()
	})

	qt := ui.NewTester(a.quickPlayWindowView, 680, 560)
	done := make(chan struct{})
	go func() {
		qt.Frame()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		releaseProbe()
		t.Fatalf("render blocked on a synchronous os.Stat of a local video")
	}
	if qt.HasText("3.0 KB") {
		t.Fatalf("size label rendered before the background probe finished")
	}

	deadline := time.Now().Add(3 * time.Second)
	for atomic.LoadInt32(&stats) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("background size probe never started")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&stats); got != 1 {
		t.Fatalf("stat calls before release = %d, want exactly 1 background probe", got)
	}

	releaseProbe()
	for !qt.HasText("3.0 KB") {
		if time.Now().After(deadline) {
			t.Fatalf("size label never arrived from the background probe, texts=%q", qt.Texts())
		}
		qt.Frame()
		time.Sleep(2 * time.Millisecond)
	}
}

// TestRound58ModalsQuickPlaySizeCachePrunedOnOpen verifies the size cache is pruned when the
// Local tab opens, and not again on every render: a stale entry added after the first frame
// must survive subsequent rebuilds.
func TestRound58ModalsQuickPlaySizeCachePrunedOnOpen(t *testing.T) {
	a := round58ModalsApp(t)
	a.quickPlayTab = 1
	a.localVideoHistory = []localVideoRecord{{Name: "gone.mp4", Path: filepath.Join(t.TempDir(), "gone.mp4")}}
	resetLocalVideoSizeCache()
	t.Cleanup(resetLocalVideoSizeCache)

	stale := filepath.Join(t.TempDir(), "stale-round58.mp4")
	seed := func() {
		localVideoSizeMu.Lock()
		localVideoSizeCache[stale] = localVideoSizeEntry{label: "1 B", resolved: time.Now()}
		localVideoSizeMu.Unlock()
	}
	cached := func() bool {
		localVideoSizeMu.Lock()
		_, ok := localVideoSizeCache[stale]
		localVideoSizeMu.Unlock()
		return ok
	}

	seed()
	qt := ui.NewTester(a.quickPlayWindowView, 680, 560)
	qt.Frame()
	if cached() {
		t.Fatalf("open-time prune left a stale cache entry")
	}

	seed()
	qt.Frame()
	a.quickPlayTab = 0
	qt.Frame()
	a.quickPlayTab = 1
	qt.Frame()
	if !cached() {
		t.Fatalf("a later render pruned the cache again; pruning must only happen when the tab opens")
	}
}

// TestRound58ModalsScanColumnsCollapseAndMinHeight covers the compact result table (编码 and
// 帧率 hidden below 620 DIP) and the allocation-free 1080P+/4K+ existence check.
func TestRound58ModalsScanColumnsCollapseAndMinHeight(t *testing.T) {
	a := round58ModalsApp(t)
	a.scanTemplate = "http://192.168.1.1:8080/rtp/239.0.0.(1-2):5140"
	a.scanResults = []scan.Result{{
		Candidate: scan.Candidate{Index: 1, Name: "Round58 HD", URL: "http://live.example/round58.m3u8"},
		Reachable: true,
		Meta:      scan.ProbeMetadata{Height: 2160},
	}}

	wide := ui.NewTester(a.scanWindowView, 900, 600)
	wide.Frame()
	if !wide.HasText("编码") || !wide.HasText("帧率") {
		t.Fatalf("wide scan table hid 编码/帧率: %q", wide.Texts())
	}
	narrow := ui.NewTester(a.scanWindowView, 600, 600)
	narrow.Frame()
	if narrow.HasText("编码") || narrow.HasText("帧率") {
		t.Fatalf("narrow scan table still shows 编码/帧率: %q", narrow.Texts())
	}
	if !narrow.HasText("分辨率") || !narrow.HasText("地址") {
		t.Fatalf("narrow scan table dropped a column that must stay: %q", narrow.Texts())
	}

	results := []scan.Result{
		{Reachable: true, Meta: scan.ProbeMetadata{Height: 1080}},
		{Reachable: true, Meta: scan.ProbeMetadata{Height: 720}},
	}
	if !hasScanMinHeight(results, 1080) || hasScanMinHeight(results, 2160) {
		t.Fatalf("hasScanMinHeight did not match scan.MinHeightFilter semantics")
	}
	if allocs := testing.AllocsPerRun(1000, func() {
		_ = hasScanMinHeight(results, 2160)
	}); allocs != 0 {
		t.Fatalf("hasScanMinHeight allocated %v times per run, want 0", allocs)
	}
}

// TestRound58ModalsValidationClearsOnInputAndFusionMapping verifies a submit error attaches
// to the fusion address that failed (never the optional name) and is cleared as soon as the
// offending input changes.
func TestRound58ModalsValidationClearsOnInputAndFusionMapping(t *testing.T) {
	a := round58ModalsApp(t)
	a.channelModalOpen = true
	a.channelModalTab = 2
	a.chFusionVideoURL = "not-a-stream-url"
	a.chFusionAudioURL = "http://audio.example/round58.m3u8"
	a.channelFormError = "请填写有效的视频流地址与音频流地址"

	if a.fusionURLFieldError(false) == "" {
		t.Fatalf("fusion submit error did not attach to the invalid video address")
	}
	if a.fusionURLFieldError(true) != "" {
		t.Fatalf("fusion submit error attached to the valid audio address")
	}
	a.chFusionVideoURL = "http://video.example/round58.m3u8"
	a.chFusionAudioURL = "not-a-stream-url"
	if a.fusionURLFieldError(false) != "" {
		t.Fatalf("fusion submit error stayed on the video address after it became valid")
	}
	if a.fusionURLFieldError(true) == "" {
		t.Fatalf("fusion submit error did not move to the now-invalid audio address")
	}

	// Render the fusion tab and clear the error by editing the video address.
	a.chFusionVideoURL = "not-a-stream-url"
	a.chFusionAudioURL = "http://audio.example/round58.m3u8"
	qt := ui.NewTester(func(c *ui.Context) { a.renderAddChannelModal(c) }, 700, 700)
	qt.Frame()
	if !qt.HasText(a.channelFormError) {
		t.Fatalf("fusion validation error not rendered: %q", qt.Texts())
	}
	if err := qt.Click("视频流地址 *"); err != nil {
		t.Fatalf("focus fusion video field: %v", err)
	}
	qt.Type("x")
	qt.Frame()
	if a.channelFormError != "" {
		t.Fatalf("channelFormError = %q after editing the video address, want cleared", a.channelFormError)
	}

	// Quick Play clears its inline URL error the same way.
	a.channelModalOpen = false
	a.quickPlayURL = "not a stream url"
	a.quickPlayError = "请输入以 http、rtp、rtsp、rtmp 等开头的有效直播流地址"
	pqt := ui.NewTester(a.quickPlayWindowView, 640, 760)
	pqt.Frame()
	if err := pqt.Click("播放地址 *"); err != nil {
		t.Fatalf("focus quick play URL field: %v", err)
	}
	pqt.Type("h")
	pqt.Frame()
	if a.quickPlayError != "" {
		t.Fatalf("quickPlayError = %q after editing the URL, want cleared", a.quickPlayError)
	}
}

type round58ModalsFakeInfo struct{ size int64 }

func (round58ModalsFakeInfo) Name() string       { return "round58.mp4" }
func (round58ModalsFakeInfo) Mode() fs.FileMode  { return 0o644 }
func (round58ModalsFakeInfo) ModTime() time.Time { return time.Time{} }
func (round58ModalsFakeInfo) IsDir() bool        { return false }
func (round58ModalsFakeInfo) Sys() any           { return nil }
func (f round58ModalsFakeInfo) Size() int64      { return f.size }

// r58maFavoriteByName returns the loaded favorite whose channel has name, failing the test when
// no such row exists.
func r58maFavoriteByName(t *testing.T, favs []model.Favorite, name string) model.Favorite {
	t.Helper()
	for _, f := range favs {
		if f.Channel.Name() == name {
			return f
		}
	}
	t.Fatalf("favorite %q not found in %d rows", name, len(favs))
	return model.Favorite{}
}

// r58maMutateLanguage flips a language setting continuously until the returned stop function is
// called. It is the race detector's probe for workers that read a.settings off the UI thread.
func r58maMutateLanguage(lang *string) func() {
	stop := make(chan struct{})
	var once sync.Once
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		langs := []string{"简体中文", "English", "繁體中文"}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				*lang = langs[i%len(langs)]
			}
		}
	}()
	return func() {
		once.Do(func() { close(stop) })
		wg.Wait()
	}
}

func r58maWait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// r58maPNG encodes a tiny valid PNG for logo imports.
func r58maPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{R: 200, G: 30, B: 30, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// TestRound58ModalsDeleteConfirmTitleClickThenEnterCancels covers audit D P0-1: clicking the
// confirmation's title must leave Cancel as the keyboard default, so a following Enter cancels
// instead of deleting; only a click on 确认删除 may delete.
func TestRound58ModalsDeleteConfirmTitleClickThenEnterCancels(t *testing.T) {
	a := round58ModalsApp(t)
	cfg := &model.Config{ID: "cfg-r58ma-del", Title: "待删配置", Type: model.ConfigTypeLocal}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, false); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	a.requestDeleteConfig(a.findConfigByID(cfg.ID))

	view := ui.NewTester(func(c *ui.Context) { a.renderDeleteConfirmDialog(c) }, 900, 700)
	view.Frame()
	if !view.HasText("删除配置「待删配置」") {
		t.Fatalf("confirmation title missing, texts=%q", view.Texts())
	}
	if err := view.Click("删除配置「待删配置」"); err != nil {
		t.Fatalf("click dialog title: %v", err)
	}
	view.Frame()
	view.Key(0, ui.KeyEnter)
	view.Frame()
	if a.deleteConfirmOpen {
		t.Fatal("Enter after a title click must cancel the delete confirmation")
	}
	if a.findConfigByID(cfg.ID) == nil {
		t.Fatal("Enter after a title click must not delete the config")
	}

	a.requestDeleteConfig(a.findConfigByID(cfg.ID))
	view.Frame()
	if err := view.Click("确认删除"); err != nil {
		t.Fatalf("click 确认删除: %v", err)
	}
	view.Frame()
	if a.deleteConfirmOpen {
		t.Fatal("an explicit 确认删除 click must close the dialog")
	}
	if a.findConfigByID(cfg.ID) != nil {
		t.Fatal("an explicit 确认删除 click must delete the config")
	}
}

// TestRound58ModalsFavoriteRenameKeepsRestoredDestination covers audit D P0-2: renaming
// favorite A onto favorite B's identity while B was restored after the editor opened must be
// refused. The restored B row, not the stale form, is what remains.
func TestRound58ModalsFavoriteRenameKeepsRestoredDestination(t *testing.T) {
	a := round58ModalsApp(t)
	chA := model.Channel{model.KeyName: "收藏甲", model.KeyURL: "http://fav.example/r58ma-a.m3u8", model.KeyGroupTitle: "新闻"}
	chB := model.Channel{model.KeyName: "收藏乙", model.KeyURL: "http://fav.example/r58ma-b.m3u8", model.KeyGroupTitle: "体育"}
	for _, ch := range []model.Channel{chA, chB} {
		if err := a.toggleFavorite(ch); err != nil {
			t.Fatalf("seed favorite %q: %v", ch.Name(), err)
		}
	}
	favA := r58maFavoriteByName(t, a.favorites, "收藏甲")
	favB := r58maFavoriteByName(t, a.favorites, "收藏乙")
	a.openEditChannelModal("", favA.Channel, true)

	// A restore replaces B's stored row while A's editor is open.
	restoredB := favB
	restoredB.Channel = favB.Channel.Clone()
	restoredB.Channel[model.KeyTvgLogo] = "restored-b.png"
	if _, err := a.store.UpdateFavoriteChecked(favB.Key, favB, restoredB); err != nil {
		t.Fatalf("simulate destination restore: %v", err)
	}
	if err := a.reloadFavoritesFromStore(); err != nil {
		t.Fatalf("reload favorites: %v", err)
	}
	favB = r58maFavoriteByName(t, a.favorites, "收藏乙")

	// The stale form now renames A onto B's identity.
	a.editChName = favB.Channel.Name()
	a.editChURL = favB.Channel.URL()
	a.editChGroup = favB.Channel.Group()
	a.editChTvgID = ""
	a.editChTvgName = ""
	a.editChLogo = ""
	a.editChUA = ""
	a.editChReferer = ""
	a.editChHeaders = ""
	a.editChIsFusion = false
	a.saveEditedChannel()

	if !a.editChModalOpen {
		t.Fatal("a conflicting favorite rename closed the editor")
	}
	if !strings.Contains(a.editChError, store.ErrFavoriteConflict.Error()) {
		t.Fatalf("rename conflict error = %q, want it to mention %q", a.editChError, store.ErrFavoriteConflict.Error())
	}
	rows, err := a.store.ListFavorites()
	if err != nil {
		t.Fatalf("list favorites: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("favorites = %d, want both rows intact", len(rows))
	}
	gotB := r58maFavoriteByName(t, rows, "收藏乙")
	if gotB.Channel[model.KeyTvgLogo] != "restored-b.png" {
		t.Fatalf("restored destination was clobbered: %+v", gotB.Channel)
	}
	_ = r58maFavoriteByName(t, rows, "收藏甲")
}

// TestRound58ModalsEditConfigStaleSaveConflicts covers audit D P0-3: a restore that changes the
// config's title while the edit form is open must make the stale metadata save fail with a
// localized conflict, reload the configs, and leave the restored title in SQLite.
func TestRound58ModalsEditConfigStaleSaveConflicts(t *testing.T) {
	a := round58ModalsApp(t)
	cfg := &model.Config{ID: "cfg-r58ma-edit", Title: "原始标题", Type: model.ConfigTypeLocal}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, false); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	live := a.findConfigByID(cfg.ID)
	a.openEditConfigModal(live)
	if _, ok := a.editConfigOrigin(); !ok {
		t.Fatal("edit config form did not capture its metadata origin")
	}

	// A backup restore rewrites the title while the form stays open.
	restored := *live
	restored.Title = "恢复后的标题"
	if _, err := a.store.UpdateConfigMetadata(&restored); err != nil {
		t.Fatalf("simulate restore: %v", err)
	}
	a.reloadFromStore()

	// The user only edits the EPG URL and saves the still-open form.
	a.editCfgEPGURL = "http://epg.example/r58ma.xml"
	a.saveEditedConfigWithRefresh(false)

	if !a.editCfgModalOpen {
		t.Fatal("a conflicting edit-config save closed the form")
	}
	conflictMsg := i18n.T(a.settings.language, "配置已被其他操作修改，已重新载入最新内容，请确认后重试")
	if !strings.Contains(a.editCfgError, conflictMsg) {
		t.Fatalf("edit config conflict error = %q, want it to contain %q", a.editCfgError, conflictMsg)
	}
	row, err := a.store.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if row.Title != "恢复后的标题" {
		t.Fatalf("stale form reverted the restored title: %q", row.Title)
	}
	if row.EPGURL != "" {
		t.Fatalf("stale form persisted its EPG URL over the restored row: %q", row.EPGURL)
	}
}

// TestRound58ModalsEditLogoImportSnapshotsLanguage covers audit D P0-4 for the Edit Channel logo
// picker: every localized string is resolved on the UI thread before the worker starts, so a
// language change while the picker is up races nothing and keeps the dialog as it opened.
func TestRound58ModalsEditLogoImportSnapshotsLanguage(t *testing.T) {
	a := round58ModalsApp(t)
	dir := t.TempDir()
	prevDir := userConfigDir
	userConfigDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { userConfigDir = prevDir })
	src := filepath.Join(dir, "r58ma.png")
	if err := os.WriteFile(src, r58maPNG(t), 0o600); err != nil {
		t.Fatalf("write source png: %v", err)
	}
	prevPick := pickLogoFile
	t.Cleanup(func() { pickLogoFile = prevPick })
	entered := make(chan mygo.OpenDialogOptions, 1)
	release := make(chan []string, 1)
	pickLogoFile = func(opts mygo.OpenDialogOptions) ([]string, error) {
		entered <- opts
		return <-release, nil
	}

	a.openEditChannelModal("cfg-r58ma-lang", model.Channel{
		model.KeyName: "语言快照频道",
		model.KeyURL:  "http://live.example/r58ma-lang.m3u8",
	}, false)
	scope := a.captureEditChannelLogoImport()
	// Every localized string is already resolved above, on this goroutine. From here on the
	// language changes continuously while the worker runs: any read of a.settings by the
	// import path would be a data race under -race.
	stop := r58maMutateLanguage(&a.settings.language)
	defer stop()
	done := make(chan struct{})
	go func() {
		a.importEditChannelLogoFromFile(scope)
		close(done)
	}()
	opts := <-entered

	release <- []string{src}
	r58maWait(t, done, "the edit logo import under a language change")
	stop()

	if opts.Title != "选择本地台标图片" {
		t.Fatalf("picker title = %q, want the UI-thread snapshot", opts.Title)
	}
	if len(opts.Filters) != 1 || opts.Filters[0].Name != "台标图片" {
		t.Fatalf("picker filters = %+v, want the UI-thread snapshot", opts.Filters)
	}
	if a.editChLogo == "" {
		t.Fatal("the logo import must finish while the language changes")
	}
}

// TestRound58ModalsScanExportSnapshotsLanguage covers audit D P0-4 for the scan M3U export: the
// save dialog's localized strings are captured before the worker starts.
func TestRound58ModalsScanExportSnapshotsLanguage(t *testing.T) {
	a := round58ModalsApp(t)
	a.scanResults = []scan.Result{{
		Candidate: scan.Candidate{Index: 1, Name: "R58MA", URL: "http://live.example/r58ma.m3u8"},
		Reachable: true,
	}}
	entered := make(chan mygo.SaveDialogOptions, 1)
	release := make(chan struct{})
	done := make(chan struct{})
	prevSave := a.testSaveM3UDialog
	t.Cleanup(func() { a.testSaveM3UDialog = prevSave })
	a.testSaveM3UDialog = func(opts mygo.SaveDialogOptions) (string, error) {
		entered <- opts
		<-release
		close(done)
		return "", nil
	}

	a.exportScanResultsM3UAsync()
	opts := <-entered
	stop := r58maMutateLanguage(&a.settings.language)
	close(release)
	r58maWait(t, done, "the scan export worker")
	stop()

	if opts.Title != "导出扫源结果 M3U" {
		t.Fatalf("save dialog title = %q, want the UI-thread snapshot", opts.Title)
	}
	if opts.DefaultPath != "扫源结果.m3u" {
		t.Fatalf("save dialog default path = %q, want the UI-thread snapshot", opts.DefaultPath)
	}
	if len(opts.Filters) != 1 || opts.Filters[0].Name != "M3U 播放列表" {
		t.Fatalf("save dialog filters = %+v, want the UI-thread snapshot", opts.Filters)
	}
}

// TestRound58ModalsLateEditLogoPickerLeavesNewChannelAlone covers audit D P1-1: a picker that
// returns after the Edit Channel modal was switched to another channel writes neither a logo
// file nor the new form's logo state.
func TestRound58ModalsLateEditLogoPickerLeavesNewChannelAlone(t *testing.T) {
	a := round58ModalsApp(t)
	dir := t.TempDir()
	prevDir := userConfigDir
	userConfigDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { userConfigDir = prevDir })
	src := filepath.Join(dir, "r58ma-late.png")
	if err := os.WriteFile(src, r58maPNG(t), 0o600); err != nil {
		t.Fatalf("write source png: %v", err)
	}
	prevPick := pickLogoFile
	t.Cleanup(func() { pickLogoFile = prevPick })
	entered := make(chan mygo.OpenDialogOptions, 1)
	release := make(chan []string, 1)
	pickLogoFile = func(opts mygo.OpenDialogOptions) ([]string, error) {
		entered <- opts
		return <-release, nil
	}

	a.openEditChannelModal("cfg-r58ma-a", model.Channel{
		model.KeyName: "频道甲",
		model.KeyURL:  "http://live.example/r58ma-a.m3u8",
	}, false)
	a.pendingToasts = nil
	scope := a.captureEditChannelLogoImport()
	done := make(chan struct{})
	go func() {
		a.importEditChannelLogoFromFile(scope)
		close(done)
	}()
	<-entered

	// The user switches the still-open modal to channel B while the picker is up.
	a.openEditChannelModal("cfg-r58ma-b", model.Channel{
		model.KeyName: "频道乙",
		model.KeyURL:  "http://live.example/r58ma-b.m3u8",
	}, false)
	a.editChLogo = ""
	release <- []string{src}
	r58maWait(t, done, "the late edit logo import")

	if a.editChLogo != "" {
		t.Fatalf("a late picker must not set the new channel's logo, got %q", a.editChLogo)
	}
	if a.editChName != "频道乙" || a.editChCfgID != "cfg-r58ma-b" {
		t.Fatalf("a late picker touched the new form: name=%q cfg=%q", a.editChName, a.editChCfgID)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "kankan", "logos")); err == nil && len(entries) > 0 {
		t.Fatalf("a late picker must not store a logo, found %v", entries)
	}
	if len(a.pendingToasts) == 0 || !strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, "已取消台标导入") {
		t.Fatalf("expected a stale-import notice, toasts=%+v", a.pendingToasts)
	}

	// The picker belongs to the form it was opened from: B's own import succeeds.
	entered2 := make(chan mygo.OpenDialogOptions, 1)
	release2 := make(chan []string, 1)
	pickLogoFile = func(opts mygo.OpenDialogOptions) ([]string, error) {
		entered2 <- opts
		return <-release2, nil
	}
	scope2 := a.captureEditChannelLogoImport()
	done2 := make(chan struct{})
	go func() {
		a.importEditChannelLogoFromFile(scope2)
		close(done2)
	}()
	<-entered2
	release2 <- []string{src}
	r58maWait(t, done2, "the current edit logo import")
	if a.editChLogo == "" {
		t.Fatal("the picker started from the open form must import its logo")
	}
	if _, err := os.Stat(a.editChLogo); err != nil {
		t.Fatalf("the imported logo must be stored: %v", err)
	}
}

// TestRound58ModalsStopScanKeepsSaveOwnership covers audit D P1-2: Stop while a save is in
// flight neither releases the save slot nor lets the completion close the scanner window.
func TestRound58ModalsStopScanKeepsSaveOwnership(t *testing.T) {
	a := round58ModalsApp(t)
	a.scanModalOpen = true
	a.scanResults = []scan.Result{{
		Candidate: scan.Candidate{Index: 1, Name: "R58MA", URL: "http://live.example/r58ma-stop.m3u8"},
		Reachable: true,
	}}
	started := make(chan struct{})
	release := make(chan struct{})
	prevBefore := a.testBeforeStoreWrite
	t.Cleanup(func() { a.testBeforeStoreWrite = prevBefore })
	var startedOnce sync.Once
	a.testBeforeStoreWrite = func() {
		startedOnce.Do(func() { close(started) })
		<-release
	}

	a.saveScanResultsAsConfig(0, "全部")
	<-started
	if tok := a.beginScanSave(); tok != 0 {
		t.Fatalf("a second save got token %d while the first was in flight", tok)
	}
	a.stopScanTool()
	if !a.isScanSaving() {
		t.Fatal("stopScanTool released the in-flight save's ownership")
	}
	if tok := a.beginScanSave(); tok != 0 {
		t.Fatalf("stopScanTool let a second save start, token %d", tok)
	}
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for a.isScanSaving() {
		if time.Now().After(deadline) {
			t.Fatal("the in-flight save never released its slot")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !a.scanModalOpen {
		t.Fatal("a save completion that landed after Stop closed the scanner window")
	}
}

// TestRound58ModalsScanFallbackFooterVisibleAtSmallWindow covers audit D P1-3: at 720x480 with
// Advanced Options expanded and results present, the footer actions keep positive on-screen
// bounds instead of clipping away.
func TestRound58ModalsScanFallbackFooterVisibleAtSmallWindow(t *testing.T) {
	a := round58ModalsApp(t)
	a.scanModalOpen = true
	a.scanAdvancedOpen = true
	a.scanTotal, a.scanCompleted, a.scanFound = 3, 3, 1
	a.scanPhase = scan.PhaseCompleted
	a.scanResults = []scan.Result{{
		Candidate: scan.Candidate{Index: 1, Name: "R58MA 4K", URL: "http://live.example/r58ma-4k.m3u8"},
		Reachable: true,
		Meta:      scan.ProbeMetadata{Height: 2160},
	}}

	view := ui.NewTester(func(c *ui.Context) { a.renderScanModal(c) }, 720, 480)
	view.Frame()
	if !view.HasText("扫源工具") {
		t.Fatalf("fallback scanner modal did not render, texts=%q", view.Texts())
	}
	for _, label := range []string{"导出 M3U", "仅 1080P+", "仅 4K+", "全部添加"} {
		rect, ok := view.Find(label)
		if !ok {
			t.Fatalf("%q is not rendered at 720x480 with Advanced Options open; texts=%q", label, view.Texts())
		}
		if rect.W <= 0 || rect.H <= 0 || rect.Y < 0 || rect.Y+rect.H > 480 {
			t.Fatalf("%q has no visible on-screen bounds at 720x480: %+v", label, rect)
		}
	}
}

// r58maCachedSizeLabel returns the memoized quick-play size label for path.
func r58maCachedSizeLabel(path string) (string, bool) {
	localVideoSizeMu.Lock()
	defer localVideoSizeMu.Unlock()
	e, ok := localVideoSizeCache[path]
	return e.label, ok
}

// TestRound58ModalsQuickPlayStaleProbeKeepsNewerLabel covers audit D P2-1: an older size probe
// that finishes after the path was removed and re-added must not overwrite the newer probe's
// label (nor repaint for it).
func TestRound58ModalsQuickPlayStaleProbeKeepsNewerLabel(t *testing.T) {
	a := round58ModalsApp(t)
	resetLocalVideoSizeCache()
	t.Cleanup(resetLocalVideoSizeCache)
	path := filepath.Join(t.TempDir(), "r58ma-size.mp4")

	var calls int32
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(release)
	prevStat := localVideoStatFn
	t.Cleanup(func() { localVideoStatFn = prevStat })
	localVideoStatFn = func(name string) (fs.FileInfo, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			close(firstEntered)
			<-releaseFirst
			return round58ModalsFakeInfo{size: 100}, nil
		}
		return round58ModalsFakeInfo{size: 4096}, nil
	}
	dispatch := make(chan func(), 8)
	prevDispatch := a.dispatchFn
	t.Cleanup(func() { a.dispatchFn = prevDispatch })
	a.dispatchFn = func(fn func()) { dispatch <- fn }

	now := time.Now()
	if label := a.videoFileSizeLabelAsync(path, now); label != "" {
		t.Fatalf("first probe returned label %q before resolving", label)
	}
	// Make sure the first probe owns the parked stat call before re-adding the path.
	r58maWait(t, firstEntered, "the first size probe to start")
	// Remove and re-add the path while the first probe is parked.
	evictLocalVideoSizeCache(path)
	if label := a.videoFileSizeLabelAsync(path, now); label != "" {
		t.Fatalf("second probe returned label %q before resolving", label)
	}
	select {
	case fn := <-dispatch:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("the newer probe never published its result")
	}
	if label, ok := r58maCachedSizeLabel(path); !ok || label != "4.0 KB" {
		t.Fatalf("newer probe label = %q (present=%v), want 4.0 KB", label, ok)
	}

	release()
	select {
	case fn := <-dispatch:
		fn()
		t.Fatal("the stale probe published and repainted over the newer label")
	case <-time.After(750 * time.Millisecond):
	}
	if label, ok := r58maCachedSizeLabel(path); !ok || label != "4.0 KB" {
		t.Fatalf("stale probe overwrote the newer label: %q (present=%v)", label, ok)
	}
}

// TestRound58ModalsScanSummaryMatchesProgressCounters covers audit D P2-2: the summary strip
// and the progress line are derived from the same snapshot counters after a 10-candidate,
// 1-hit scan.
func TestRound58ModalsScanSummaryMatchesProgressCounters(t *testing.T) {
	a := round58ModalsApp(t)
	a.settings.language = "简体中文"
	a.scanTemplate = "http://192.168.1.1:8080/rtp/239.0.0.(1-10):5140"
	a.scanTotal, a.scanCompleted, a.scanFound = 10, 10, 1
	a.scanPhase = scan.PhaseCompleted
	a.scanResults = []scan.Result{{
		Candidate: scan.Candidate{Index: 1, Name: "R58MA HD", URL: "http://live.example/r58ma-sum.m3u8"},
		Reachable: true,
		Meta:      scan.ProbeMetadata{Height: 1080},
	}}

	view := ui.NewTester(a.scanWindowView, 900, 600)
	view.Frame()
	if !view.HasText("成功: 1  失败: 9  共: 10") {
		t.Fatalf("summary strip disagrees with the scan counters, texts=%q", view.Texts())
	}
	if !view.HasText("进度 10 / 10 · 发现可用 1 条 · 失败 9（已完成）") {
		t.Fatalf("progress line disagrees with the scan counters, texts=%q", view.Texts())
	}
}

// TestRound58ModalsStaleStalkerEditKeepsRestoredMetadata covers the Stalker connection-change
// save path: the rev-only full-row CAS retries with the fresh channel list after a concurrent
// write, and that retry must not re-apply the stale form metadata over a title a restore
// changed while the modal was open.
func TestRound58ModalsStaleStalkerEditKeepsRestoredMetadata(t *testing.T) {
	a := round58ModalsApp(t)
	const portal = "http://portal.example/stalker_portal/c/"
	cfg := &model.Config{
		ID:        "cfg-r58ma-stalker",
		Title:     "Stalker 原始标题",
		Type:      model.ConfigTypeStalker,
		RemoteURL: portal,
		Password:  "00:1A:79:00:00:01",
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, false); err != nil {
		t.Fatalf("seed stalker config: %v", err)
	}
	a.openEditConfigModal(a.findConfigByID(cfg.ID))

	// A restore rewrites the title while the form stays open. The in-memory row stays stale as
	// well, so the first CAS attempt fails on the rev and the save retries with the restored row.
	restored := *a.findConfigByID(cfg.ID)
	restored.Title = "恢复后的 Stalker 标题"
	if _, err := a.store.UpdateConfigMetadata(&restored); err != nil {
		t.Fatalf("simulate restore: %v", err)
	}

	a.editCfgURL = "http://new-portal.example/stalker_portal/c/"
	a.saveEditedConfigWithRefresh(false)

	if !a.editCfgModalOpen {
		t.Fatal("a conflicting Stalker edit closed the form")
	}
	conflictMsg := i18n.T(a.settings.language, "配置已被其他操作修改，已重新载入最新内容，请确认后重试")
	if !strings.Contains(a.editCfgError, conflictMsg) {
		t.Fatalf("stalker conflict error = %q, want it to contain %q", a.editCfgError, conflictMsg)
	}
	row, err := a.store.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if row.Title != "恢复后的 Stalker 标题" {
		t.Fatalf("stale Stalker edit reverted the restored title: %q", row.Title)
	}
	if row.RemoteURL != portal {
		t.Fatalf("stale Stalker edit persisted its portal over the restored row: %q", row.RemoteURL)
	}
	if row.Password != "00:1A:79:00:00:01" {
		t.Fatalf("stale Stalker edit moved the connection: MAC %q", row.Password)
	}
	if live := a.findConfigByID(cfg.ID); live == nil || live.Title != "恢复后的 Stalker 标题" {
		t.Fatalf("in-memory config not reloaded after the conflict: %+v", live)
	}
}

// TestRound58ModalsScanReopenKeepsInFlightSave covers reopening the Scanner while an
// "Add as Config" save is writing: the reopen must keep the save token owned so a second save
// cannot start, and only its generation bump discards the stale completion's UI effects.
func TestRound58ModalsScanReopenKeepsInFlightSave(t *testing.T) {
	a := round58ModalsApp(t)
	a.scanModalOpen = true
	a.scanResults = []scan.Result{{
		Candidate: scan.Candidate{Index: 1, Name: "R58MA", URL: "http://live.example/r58ma-reopen.m3u8"},
		Reachable: true,
	}}
	started := make(chan struct{})
	release := make(chan struct{})
	prevBefore := a.testBeforeStoreWrite
	t.Cleanup(func() { a.testBeforeStoreWrite = prevBefore })
	var startedOnce sync.Once
	a.testBeforeStoreWrite = func() {
		startedOnce.Do(func() { close(started) })
		<-release
	}

	a.saveScanResultsAsConfig(0, "全部")
	r58maWait(t, started, "the scan config save to reach the store write")
	genBefore := a.scanWinGeneration()

	// The user closes and reopens the scanner while the save is still writing.
	a.openScanModal()

	if !a.isScanSaving() {
		t.Fatal("reopening the scanner cleared the in-flight save's ownership")
	}
	if tok := a.beginScanSave(); tok != 0 {
		t.Fatalf("reopening the scanner let a duplicate save start, token %d", tok)
	}
	if a.scanWinGeneration() == genBefore {
		t.Fatal("reopening the scanner must invalidate the previous generation")
	}
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for a.isScanSaving() {
		if time.Now().After(deadline) {
			t.Fatal("the in-flight save never released its slot")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !a.scanModalOpen {
		t.Fatal("the stale save completion closed the reopened scanner")
	}
}

// TestRound58ModalsEditLogoImportRequiresChannelName covers the Edit Channel logo import after
// the name was cleared: it must refuse before opening the picker instead of falling back to a
// stale Add Channel draft name and storing the logo under that unrelated channel.
func TestRound58ModalsEditLogoImportRequiresChannelName(t *testing.T) {
	a := round58ModalsApp(t)
	dir := t.TempDir()
	prevDir := userConfigDir
	userConfigDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { userConfigDir = prevDir })
	prevPick := pickLogoFile
	t.Cleanup(func() { pickLogoFile = prevPick })
	var picked int32
	pickLogoFile = func(mygo.OpenDialogOptions) ([]string, error) {
		atomic.AddInt32(&picked, 1)
		return nil, nil
	}

	a.chFormName = "添加草稿频道" // a stale Add Channel draft keeps its name
	a.openEditChannelModal("cfg-r58ma-noname", model.Channel{
		model.KeyName: "编辑频道",
		model.KeyURL:  "http://live.example/r58ma-noname.m3u8",
	}, false)
	a.editChName = ""
	a.chFormLogo = ""
	a.pendingToasts = nil

	scope := a.captureEditChannelLogoImport()
	done := make(chan struct{})
	go func() {
		a.importEditChannelLogoFromFile(scope)
		close(done)
	}()
	r58maWait(t, done, "the blank-name edit logo import")

	if got := atomic.LoadInt32(&picked); got != 0 {
		t.Fatalf("the picker opened %d times for a blank edit channel name", got)
	}
	if a.editChLogo != "" {
		t.Fatalf("a blank name imported a logo: %q", a.editChLogo)
	}
	if a.chFormLogo != "" {
		t.Fatalf("a blank edit name wrote the Add Channel draft logo: %q", a.chFormLogo)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "kankan", "logos")); err == nil && len(entries) > 0 {
		t.Fatalf("a blank name stored a logo under another channel's name: %v", entries)
	}
	noName := i18n.T(a.settings.language, "频道名称不能为空")
	if len(a.pendingToasts) == 0 || !strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, noName) {
		t.Fatalf("expected the blank-name notice %q, toasts=%+v", noName, a.pendingToasts)
	}
}

// --- Round 59: PlaylistSniffer wiring + scan performium ------------------------------

// round58HLSManifest is a minimal HLS media playlist: a single live stream, never an
// IPTV channel list.
const round58HLSManifest = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\ndemo.ts\n#EXT-X-ENDLIST\n"

// round58M3UList is a one-channel subscription list.
const round58M3UList = "#EXTM3U\n#EXTINF:-1 group-title=\"新闻\",R59 频道\nhttp://live.example/r59.m3u8\n"

// TestRound58ModalsSmartAddSniffsExtensionlessStream covers the Add Subscription smart
// detect: an extensionless URL is classified before import, and a direct HLS stream is
// surfaced with one-click play / save-as-single-channel actions instead of being saved as
// an empty subscription.
func TestRound58ModalsSmartAddSniffsExtensionlessStream(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, round58HLSManifest)
	}))
	defer srv.Close()

	a := round58ModalsApp(t)
	a.httpClient = srv.Client()
	work := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { work <- fn }

	a.openAddConfigModal(0)
	a.formURL = srv.URL + "/live"
	a.submitRemoteConfig()
	drainDispatchUntil(t, work, 10*time.Second, func() bool {
		return !a.addModalBusy && a.addLinkProbeView().kind == source.SniffOutcomeSingleStream
	})

	if got := atomic.LoadInt32(&requests); got != 1 {
		t.Fatalf("smart-add sniffed %d times, want exactly 1 preflight GET", got)
	}
	if a.formError != "" {
		t.Fatalf("single-stream URL surfaced an error: %q", a.formError)
	}
	if probe := a.addLinkProbeView(); !strings.Contains(probe.detail, "HLS") {
		t.Fatalf("sniff detail = %q, want the HLS stream description", probe.detail)
	}
	if len(a.configs) != 0 {
		t.Fatalf("smart detect imported a config before the user chose an action: %d", len(a.configs))
	}

	view := ui.NewTester(func(c *ui.Context) { a.renderAddConfigModal(c) }, 760, 720)
	view.Frame()
	if !view.HasText("该链接是单个直播流，不是订阅播放列表") {
		t.Fatalf("single-stream notice missing, texts=%q", view.Texts())
	}
	if err := view.Click("存为单频道配置"); err != nil {
		t.Fatalf("click 存为单频道配置: %v", err)
	}
	view.Frame()
	if len(a.configs) != 1 {
		t.Fatalf("configs = %d, want the single-channel config", len(a.configs))
	}
	cfg := a.configs[0]
	if cfg.Type != model.ConfigTypeBlank || len(cfg.Channels) != 1 || cfg.Channels[0].URL() != srv.URL+"/live" {
		t.Fatalf("single-channel config = type %q channels %+v", cfg.Type, cfg.Channels)
	}
	if a.addModalOpen {
		t.Fatal("saving the single-channel config left the Add Subscription form open")
	}
}

// TestRound58ModalsSmartAddPlaysSniffedStream covers the "立即播放" action: the sniffed
// direct stream opens in the player without creating a subscription.
func TestRound58ModalsSmartAddPlaysSniffedStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, round58HLSManifest)
	}))
	defer srv.Close()

	a := round58ModalsApp(t)
	a.httpClient = srv.Client()
	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }
	opened := 0
	a.setWindowHooks(windowHooks{
		dispatch:   func(fn func()) { work <- fn },
		openPlayer: func() { opened++ },
	})

	a.openAddConfigModal(0)
	a.formURL = srv.URL + "/direct"
	a.submitRemoteConfig()
	drainDispatchUntil(t, work, 10*time.Second, func() bool {
		return !a.addModalBusy && a.addLinkProbeView().kind == source.SniffOutcomeSingleStream
	})

	view := ui.NewTester(func(c *ui.Context) { a.renderAddConfigModal(c) }, 760, 720)
	view.Frame()
	if err := view.Click("立即播放"); err != nil {
		t.Fatalf("click 立即播放: %v", err)
	}
	view.Frame()
	if opened != 1 {
		t.Fatalf("player opens = %d, want 1", opened)
	}
	if len(a.configs) != 0 {
		t.Fatalf("playing the sniffer result created %d configs", len(a.configs))
	}
}

// TestRound58ModalsSmartAddReportsHtmlLoginPage covers the rejected outcome: an HTML
// login page must surface the sniffer's sanitized detail, not a cryptic parse error.
func TestRound58ModalsSmartAddReportsHtmlLoginPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<!DOCTYPE html><html><head><title>Login</title></head><body><form></form></body></html>")
	}))
	defer srv.Close()

	a := round58ModalsApp(t)
	a.httpClient = srv.Client()
	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }

	a.openAddConfigModal(0)
	a.formURL = srv.URL + "/portal"
	a.submitRemoteConfig()
	drainDispatchUntil(t, work, 10*time.Second, func() bool { return !a.addModalBusy && a.formError != "" })

	if !strings.Contains(a.formError, "链接检测失败：") || !strings.Contains(a.formError, "HTML") {
		t.Fatalf("formError = %q, want the sanitized HTML rejection", a.formError)
	}
	if strings.Contains(a.formError, srv.URL) || strings.Contains(a.formError, "0 个") {
		t.Fatalf("formError leaked the address or kept the cryptic zero-channel wording: %q", a.formError)
	}
	if len(a.configs) != 0 {
		t.Fatalf("an HTML login page imported %d configs", len(a.configs))
	}
	if probe := a.addLinkProbeView(); probe.kind != "" {
		t.Fatalf("rejected link left a single-stream/playlist probe: %+v", probe)
	}
}

// TestRound58ModalsSmartAddFallbackSniffOnUnparsableList covers the second trigger: an
// HTTP(S) address that fails to parse as a list is sniffed and a single stream is reported
// with the play / save actions instead of the parser error.
func TestRound58ModalsSmartAddFallbackSniffOnUnparsableList(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, round58HLSManifest)
	}))
	defer srv.Close()

	a := round58ModalsApp(t)
	a.httpClient = srv.Client()
	work := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { work <- fn }

	a.openAddConfigModal(0)
	a.formURL = srv.URL + "/stream.php" // has an extension: no preflight, sniff on failure
	a.submitRemoteConfig()
	drainDispatchUntil(t, work, 10*time.Second, func() bool {
		return !a.addModalBusy && a.addLinkProbeView().kind == source.SniffOutcomeSingleStream
	})

	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Fatalf("requests = %d, want fetch + fallback sniff", got)
	}
	if a.formError != "" {
		t.Fatalf("unparsable single stream kept a parse error: %q", a.formError)
	}
	if len(a.configs) != 0 {
		t.Fatalf("fallback sniff imported %d configs", len(a.configs))
	}
}

// TestRound58ModalsQuickPlayPlaylistBannerOffersImport covers the Quick Play banner for
// .m3u / .txt addresses and the one-click handoff to the prefilled Add Subscription form.
func TestRound58ModalsQuickPlayPlaylistBannerOffersImport(t *testing.T) {
	a := round58ModalsApp(t)
	opened := 0
	a.setWindowHooks(windowHooks{openPlayer: func() { opened++ }})
	a.quickPlayURL = "http://live.example/r59-list.m3u"

	qt := ui.NewTester(a.quickPlayWindowView, 680, 760)
	qt.Frame()
	if !qt.HasText("该地址是订阅播放列表，请导入为配置后播放") {
		t.Fatalf("playlist banner missing, texts=%q", qt.Texts())
	}
	a.submitQuickPlayNetwork()
	if opened != 0 || len(a.quickPlayHistory) != 0 {
		t.Fatalf("a playlist address reached the player: opened=%d history=%d", opened, len(a.quickPlayHistory))
	}
	if a.quickPlayError != "" {
		t.Fatalf("playlist banner replaced by an inline error: %q", a.quickPlayError)
	}
	qt.Frame()
	if err := qt.Click("导入为订阅配置"); err != nil {
		t.Fatalf("click 导入为订阅配置: %v", err)
	}
	if !a.addModalOpen || a.addTabIndex != 0 {
		t.Fatalf("import action did not open the Add Subscription form (open=%v tab=%d)", a.addModalOpen, a.addTabIndex)
	}
	if a.formURL != "http://live.example/r59-list.m3u" {
		t.Fatalf("prefilled URL = %q", a.formURL)
	}
	if a.formTitle == "" {
		t.Fatal("prefilled form has no title guess")
	}
}

// TestRound58ModalsQuickPlaySniffsExtensionlessPlaylist covers the sniffed banner: an
// extensionless address serving an M3U list must offer the import instead of failing in
// the player.
func TestRound58ModalsQuickPlaySniffsExtensionlessPlaylist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, round58M3UList)
	}))
	defer srv.Close()

	a := round58ModalsApp(t)
	a.httpClient = srv.Client()
	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }
	opened := 0
	a.setWindowHooks(windowHooks{
		dispatch:   func(fn func()) { work <- fn },
		openPlayer: func() { opened++ },
	})
	a.quickPlayURL = srv.URL + "/list"
	a.submitQuickPlayNetwork()
	drainDispatchUntil(t, work, 10*time.Second, func() bool {
		return a.quickLinkProbeView().kind == source.SniffOutcomePlaylist
	})

	if opened != 0 || len(a.quickPlayHistory) != 0 {
		t.Fatalf("sniffed playlist reached the player: opened=%d history=%d", opened, len(a.quickPlayHistory))
	}
	qt := ui.NewTester(a.quickPlayWindowView, 680, 760)
	qt.Frame()
	if !qt.HasText("该地址是订阅播放列表，请导入为配置后播放") {
		t.Fatalf("sniffed playlist banner missing, texts=%q", qt.Texts())
	}
}

// TestRound58ModalsQuickPlayModShortcuts covers Mod+Enter / Mod+1 / Mod+2.
func TestRound58ModalsQuickPlayModShortcuts(t *testing.T) {
	a := round58ModalsApp(t)
	opened := 0
	a.setWindowHooks(windowHooks{openPlayer: func() { opened++ }})
	a.quickPlayURL = "http://live.example/r59.m3u8"

	qt := ui.NewTester(a.quickPlayWindowView, 680, 760)
	qt.Frame()
	qt.Key(ui.Cmd, ui.KeyEnter)
	qt.Frame()
	if opened != 1 {
		t.Fatalf("Mod+Enter opened the player %d times, want 1", opened)
	}

	qt.Key(ui.Cmd, ui.Key2)
	qt.Frame()
	if a.quickPlayTab != 1 {
		t.Fatalf("Mod+2 selected tab %d, want the local tab", a.quickPlayTab)
	}
	qt.Key(ui.Cmd, ui.Key1)
	qt.Frame()
	if a.quickPlayTab != 0 {
		t.Fatalf("Mod+1 selected tab %d, want the network tab", a.quickPlayTab)
	}

	// Mod+Enter on the Local tab has no network URL to submit.
	a.quickPlayTab = 1
	qt.Frame()
	qt.Key(ui.Cmd, ui.KeyEnter)
	if opened != 1 {
		t.Fatalf("Mod+Enter on the Local tab played a URL (opens=%d)", opened)
	}
}

// round58ScanDispatch is one scoped scan dispatch delivered through a test hook.
type round58ScanDispatch struct {
	scope windowScope
	fn    func()
}

// TestRound58ModalsScanDispatchesScoped covers Perf #11 for the scanner: progress and
// completion repaint only the scanner surface (plus the main window for the fallback
// modal), never every open window.
func TestRound58ModalsScanDispatchesScoped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ch1.m3u8" {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, round58HLSManifest)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cases := []struct {
		name  string
		hooks windowHooks
		want  windowScope
	}{
		{"fallback modal", windowHooks{}, winScopeScan | winScopeMain},
		{"dedicated window", windowHooks{openScan: func() {}}, winScopeScan},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := round58ModalsApp(t)
			a.httpClient = srv.Client()
			ch := make(chan round58ScanDispatch, 128)
			hooks := tc.hooks
			hooks.dispatchScoped = func(scope windowScope, fn func()) {
				ch <- round58ScanDispatch{scope: scope, fn: fn}
			}
			a.setWindowHooks(hooks)
			t.Cleanup(a.stopScanTool)

			a.openScanModal()
			a.scanTemplate = srv.URL + "/ch(1-2).m3u8"
			a.scanMode = 0
			a.scanConcurrency = 1
			a.scanTimeout = 5
			a.startScanTool()

			var scopes []windowScope
			deadline := time.After(10 * time.Second)
			for a.scanRunning {
				select {
				case d := <-ch:
					scopes = append(scopes, d.scope)
					d.fn()
				case <-deadline:
					t.Fatalf("scan did not finish (phase=%v running=%v)", a.scanPhase, a.scanRunning)
				}
			}
			if len(scopes) == 0 {
				t.Fatalf("scan dispatched no UI update")
			}
			for _, scope := range scopes {
				if scope != tc.want {
					t.Fatalf("scan dispatch scope = %#x, want %#x (all: %v)", scope, tc.want, scopes)
				}
			}
			if len(a.scanResults) != 1 {
				t.Fatalf("scan results = %d, want 1", len(a.scanResults))
			}
		})
	}
}

// TestRound58ModalsScanReachAppendIsAmortized covers the O(N²) fix: 500 reachable hits are
// published with amortized appends and O(1) dedup, so the total allocation stays far below
// the per-hit full-slice copies the old code performed.
func TestRound58ModalsScanReachAppendIsAmortized(t *testing.T) {
	a := round58ModalsApp(t)
	scanStateMu.Lock()
	a.scanResults = nil
	a.resetScanSeenLocked()
	scanStateMu.Unlock()

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 1; i <= 500; i++ {
		r := scan.Result{
			Candidate: scan.Candidate{Index: i, Name: "r59", URL: "http://live.example/r59.m3u8"},
			Reachable: true,
		}
		scanStateMu.Lock()
		a.appendScanReachLocked(r)
		scanStateMu.Unlock()
	}
	runtime.ReadMemStats(&after)

	scanStateMu.Lock()
	got := len(a.scanResults)
	scanStateMu.Unlock()
	if got != 500 {
		t.Fatalf("published results = %d, want 500", got)
	}
	// The quadratic writer allocated one fresh slice per hit (~tens of MiB for 500 rows);
	// the amortized writer copies only on growth.
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 8<<20 {
		t.Fatalf("500 appends allocated %d bytes; want amortized growth well under 8 MiB", alloc)
	}

	// Duplicate candidate indexes are ignored in O(1), including after the index was reset
	// and reseeded from the published rows.
	scanStateMu.Lock()
	a.resetScanSeenLocked()
	a.appendScanReachLocked(scan.Result{Candidate: scan.Candidate{Index: 1}, Reachable: true})
	a.appendScanReachLocked(scan.Result{Candidate: scan.Candidate{Index: 501}, Reachable: true})
	got = len(a.scanResults)
	a.resetScanSeenLocked()
	scanStateMu.Unlock()
	if got != 501 {
		t.Fatalf("dedup published %d rows, want 501", got)
	}
}

// TestRound58ModalsScanSnapshotIsImmutableDuringAppend verifies a render snapshot is a
// capped view of the amortized backing slice: later appends never change what an in-flight
// frame iterates, and concurrent snapshots stay -race clean.
func TestRound58ModalsScanSnapshotIsImmutableDuringAppend(t *testing.T) {
	a := round58ModalsApp(t)
	scanStateMu.Lock()
	a.scanResults = nil
	a.resetScanSeenLocked()
	scanStateMu.Unlock()
	appendHit := func(i int) {
		scanStateMu.Lock()
		a.appendScanReachLocked(scan.Result{
			Candidate: scan.Candidate{Index: i, Name: "r59", URL: "http://live.example/r59.m3u8"},
			Reachable: true,
		})
		scanStateMu.Unlock()
	}

	for i := 1; i <= 10; i++ {
		appendHit(i)
	}
	snap := a.snapshotScanState()
	if len(snap.results) != 10 {
		t.Fatalf("snapshot holds %d rows, want 10", len(snap.results))
	}
	for i := 11; i <= 30; i++ {
		appendHit(i)
	}
	if len(snap.results) != 10 {
		t.Fatalf("snapshot grew to %d rows after later appends", len(snap.results))
	}
	if snap.results[0].Candidate.Index != 1 || snap.results[9].Candidate.Index != 10 {
		t.Fatalf("snapshot rows changed: first=%d last=%d", snap.results[0].Candidate.Index, snap.results[9].Candidate.Index)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				s := a.snapshotScanState()
				for i := range s.results {
					_ = s.results[i].Candidate.Index
				}
			}
		}
	}()
	for i := 31; i <= 520; i++ {
		appendHit(i)
	}
	close(stop)
	wg.Wait()

	scanStateMu.Lock()
	got := len(a.scanResults)
	a.resetScanSeenLocked()
	scanStateMu.Unlock()
	if got != 520 {
		t.Fatalf("published results = %d, want 520", got)
	}
}

// TestRound58ModalsSmartAddDetectLinkAction covers the explicit "检测链接" action: it
// classifies the typed address without importing anything.
func TestRound58ModalsSmartAddDetectLinkAction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, round58HLSManifest)
	}))
	defer srv.Close()

	a := round58ModalsApp(t)
	a.httpClient = srv.Client()
	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.openAddConfigModal(0)
	a.formURL = srv.URL + "/live"

	view := ui.NewTester(func(c *ui.Context) { a.renderAddConfigModal(c) }, 760, 720)
	view.Frame()
	if err := view.Click("检测链接"); err != nil {
		t.Fatalf("click 检测链接: %v", err)
	}
	drainDispatchUntil(t, work, 10*time.Second, func() bool {
		return a.addLinkProbeView().kind == source.SniffOutcomeSingleStream
	})
	if len(a.configs) != 0 {
		t.Fatalf("the detect action imported %d configs", len(a.configs))
	}
	view.Frame()
	if !view.HasText("该链接是单个直播流，不是订阅播放列表") {
		t.Fatalf("detect result not rendered, texts=%q", view.Texts())
	}
}

// TestRound58ModalsSmartAddPlaylistContinuesImport covers the sniffed playlist outcome:
// an extensionless M3U list still imports seamlessly as a subscription.
func TestRound58ModalsSmartAddPlaylistContinuesImport(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, round58M3UList)
	}))
	defer srv.Close()

	a := round58ModalsApp(t)
	a.httpClient = srv.Client()
	work := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { work <- fn }

	a.openAddConfigModal(0)
	a.formURL = srv.URL + "/list"
	a.submitRemoteConfig()
	drainDispatchUntil(t, work, 10*time.Second, func() bool {
		return len(a.configs) == 1 && !a.addModalOpen
	})

	if a.formError != "" {
		t.Fatalf("playlist import surfaced an error: %q", a.formError)
	}
	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Fatalf("requests = %d, want preflight sniff + import fetch", got)
	}
	cfg := a.configs[0]
	if cfg.Type != model.ConfigTypeRemote || len(cfg.Channels) != 1 {
		t.Fatalf("imported config = type %q channels %+v", cfg.Type, cfg.Channels)
	}
	if !strings.Contains(cfg.Channels[0].Name(), "R59") {
		t.Fatalf("imported channel = %q, want the playlist entry", cfg.Channels[0].Name())
	}
}

// TestRound58ModalsQuickPlayEmptyVsUnsupportedURL covers APTV Ch. 14.2: an empty address and
// an unsupported protocol surface distinct inline messages instead of one generic error.
func TestRound58ModalsQuickPlayEmptyVsUnsupportedURL(t *testing.T) {
	a := round58ModalsApp(t)
	a.quickPlayURL = ""

	qt := ui.NewTester(a.quickPlayWindowView, 640, 760)
	qt.Frame()
	if err := qt.Click("立即播放"); err != nil {
		t.Fatalf("submit empty quick play URL: %v", err)
	}
	qt.Frame()
	if a.quickPlayError != "请输入播放地址" {
		t.Fatalf("empty URL error = %q, want 请输入播放地址", a.quickPlayError)
	}

	a.quickPlayURL = "ftp://example.test/live"
	qt.Frame()
	if err := qt.Click("立即播放"); err != nil {
		t.Fatalf("submit unsupported quick play URL: %v", err)
	}
	qt.Frame()
	if !strings.Contains(a.quickPlayError, "不支持的播放地址协议") {
		t.Fatalf("unsupported URL error = %q, want 不支持的播放地址协议", a.quickPlayError)
	}
	if strings.Contains(a.quickPlayError, "请输入播放地址") {
		t.Fatalf("unsupported URL reused the empty-address message: %q", a.quickPlayError)
	}
}

// TestRound58ModalsXtreamDetectionCopyAndConvert covers APTV Ch. 4.2: get.php?username=...
// is a whole panel (配置), /live/user/pass/id.ts is one channel (频道地址), and each offers
// converting to an Xtream config plus a secondary "keep as subscription" action.
func TestRound58ModalsXtreamDetectionCopyAndConvert(t *testing.T) {
	a := round58ModalsApp(t)
	a.openAddConfigModal(0)
	listURL := "http://panel.test:8080/get.php?username=alice&password=secret"
	det := source.DetectURL(listURL)
	if det.Kind != source.URLKindXtreamList {
		t.Fatalf("fixture URL detected as %v, want URLKindXtreamList", det.Kind)
	}
	a.formURL = listURL

	view := ui.NewTester(func(c *ui.Context) { a.renderAddConfigModal(c) }, 760, 720)
	view.Frame()
	if !view.HasText("检测到 Xtream Codes 配置") || !view.HasText("仍按订阅添加") {
		t.Fatalf("Xtream list notice missing, texts=%q", view.Texts())
	}
	if view.HasText("检测到 Xtream Codes 频道地址") {
		t.Fatalf("Xtream list used the single-channel copy, texts=%q", view.Texts())
	}
	if err := view.Click("转换为 Xtream（获取全部频道）"); err != nil {
		t.Fatalf("convert Xtream list: %v", err)
	}
	view.Frame()
	if a.addTabIndex != 4 || a.formURL != det.ServerURL || a.formUsername != "alice" || a.formPassword != "secret" {
		t.Fatalf("convert left tab=%d url=%q user=%q pass=%q", a.addTabIndex, a.formURL, a.formUsername, a.formPassword)
	}

	b := round58ModalsApp(t)
	b.openAddConfigModal(0)
	chURL := "http://panel.test:8080/live/alice/secret/42.ts"
	chDet := source.DetectURL(chURL)
	if chDet.Kind != source.URLKindXtreamChannel {
		t.Fatalf("fixture URL detected as %v, want URLKindXtreamChannel", chDet.Kind)
	}
	b.formURL = chURL
	chView := ui.NewTester(func(c *ui.Context) { b.renderAddConfigModal(c) }, 760, 720)
	chView.Frame()
	if !chView.HasText("检测到 Xtream Codes 频道地址") || !chView.HasText("不转换") {
		t.Fatalf("Xtream channel notice missing, texts=%q", chView.Texts())
	}
	if chView.HasText("检测到 Xtream Codes 配置") {
		t.Fatalf("Xtream channel used the whole-panel copy, texts=%q", chView.Texts())
	}
	if err := chView.Click("不转换"); err != nil {
		t.Fatalf("dismiss Xtream channel notice: %v", err)
	}
	chView.Frame()
	if chView.HasText("检测到 Xtream Codes 频道地址") {
		t.Fatalf("不转换 did not dismiss the notice, texts=%q", chView.Texts())
	}
}

// TestRound58ModalsSingleStreamContinueAsSubscription covers the third action on the
// single-stream notice: the user may ignore the sniffer and import the address as a
// subscription anyway (APTV Ch. 4.2).
func TestRound58ModalsSingleStreamContinueAsSubscription(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, round58M3UList)
	}))
	defer srv.Close()

	a := round58ModalsApp(t)
	a.httpClient = srv.Client()
	work := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { work <- fn }

	a.openAddConfigModal(0)
	a.formURL = srv.URL + "/single"
	a.setAddLinkProbe(modalLinkProbe{url: a.formURL, kind: source.SniffOutcomeSingleStream, detail: "HLS"})
	view := ui.NewTester(func(c *ui.Context) { a.renderAddConfigModal(c) }, 760, 720)
	view.Frame()
	if !view.HasText("继续按订阅添加") {
		t.Fatalf("single-stream notice lacks 继续按订阅添加, texts=%q", view.Texts())
	}
	if err := view.Click("继续按订阅添加"); err != nil {
		t.Fatalf("continue as subscription: %v", err)
	}
	drainDispatchUntil(t, work, 10*time.Second, func() bool {
		return len(a.configs) == 1 && !a.addModalOpen && !a.addModalBusy
	})
	if len(a.configs) != 1 {
		t.Fatalf("继续按订阅添加 added %d configs, want 1", len(a.configs))
	}
}

// TestRound58ModalsDuplicateConfigPrompt covers APTV Ch. 14.1 duplicateConfig: adding a second
// config for an address already present asks first, and 取消 leaves the list untouched.
func TestRound58ModalsDuplicateConfigPrompt(t *testing.T) {
	a := round58ModalsApp(t)
	a.configs = []*model.Config{{ID: "cfg-dup", Title: "已有配置", Type: model.ConfigTypeRemote, RemoteURL: "http://dup.test/list.m3u"}}
	a.openAddConfigModal(0)
	a.formURL = "http://dup.test/list.m3u"
	a.submitRemoteConfig()

	p := a.duplicateConfigPromptForApp()
	p.mu.Lock()
	open, kind, title := p.open, p.kind, p.title
	p.mu.Unlock()
	if !open || kind != "remote" || title != "已有配置" {
		t.Fatalf("duplicate prompt = open %v kind %q title %q", open, kind, title)
	}
	if a.addModalBusy {
		t.Fatal("duplicate prompt left the add form busy")
	}

	view := ui.NewTester(func(c *ui.Context) { a.renderAddConfigModal(c) }, 760, 720)
	view.Frame()
	if !view.HasText("已存在相同的配置") || !view.HasText("仍然添加") || !view.HasText("已有配置") {
		t.Fatalf("duplicate dialog missing, texts=%q", view.Texts())
	}
	if len(a.configs) != 1 {
		t.Fatalf("duplicate prompt saved without confirmation: %d configs", len(a.configs))
	}
	if err := view.Click("取消"); err != nil {
		t.Fatalf("cancel duplicate prompt: %v", err)
	}
	view.Frame()
	p.mu.Lock()
	open = p.open
	p.mu.Unlock()
	if open {
		t.Fatal("取消 did not close the duplicate prompt")
	}
	if len(a.configs) != 1 {
		t.Fatalf("cancelling the duplicate prompt changed configs: %d", len(a.configs))
	}
}

// TestRound58ModalsScanAudioLayoutColumn covers APTV Ch. 5.9.1 / 8.4.3: the probed audio
// layout is shown beside codec/DPI/FPS when available and the column disappears otherwise.
func TestRound58ModalsScanAudioLayoutColumn(t *testing.T) {
	a := round58ModalsApp(t)
	a.scanResults = []scan.Result{{
		Candidate: scan.Candidate{Index: 1, Name: "Round58 Audio", URL: "http://live.example/a.m3u8"},
		Reachable: true,
		Meta:      scan.ProbeMetadata{Height: 1080, AudioLayout: "5.1"},
	}}

	wide := ui.NewTester(a.scanWindowView, 900, 600)
	wide.Frame()
	if !wide.HasText("音频") || !wide.HasText("5.1") {
		t.Fatalf("audio layout column missing, texts=%q", wide.Texts())
	}

	a.scanResults = []scan.Result{{
		Candidate: scan.Candidate{Index: 2, Name: "Round58 No Audio", URL: "http://live.example/b.m3u8"},
		Reachable: true,
		Meta:      scan.ProbeMetadata{Height: 720},
	}}
	wide.Frame()
	if wide.HasText("音频") {
		t.Fatalf("audio column must hide when no result carries a layout, texts=%q", wide.Texts())
	}
}

// TestRound58ModalsScanTemplateErrorCopy covers 备扫链接格式有误: a descending range or a
// candidate-cap breach is reported by the tool itself before any probe starts (APTV Ch. 5.9.1).
func TestRound58ModalsScanTemplateErrorCopy(t *testing.T) {
	a := round58ModalsApp(t)
	a.scanTemplate = "http://example.test/(9-0)/x.ts"
	a.startScanTool()
	if !strings.Contains(a.scanErr, "备扫链接格式有误") || !strings.Contains(a.scanErr, "扫描区间的起止顺序有误") {
		t.Fatalf("descending range error = %q", a.scanErr)
	}

	a.scanTemplate = "http://example.test/(0-9999)/x.ts"
	a.startScanTool()
	if !strings.Contains(a.scanErr, "备扫链接格式有误") || !strings.Contains(a.scanErr, "候选地址数量超过上限") {
		t.Fatalf("candidate cap error = %q", a.scanErr)
	}
}

// TestRound58ModalsAddConfigAdvancedExpansionPersists covers APTV Ch. 6.4.1: 高级设置 is
// opened per the saved preference and toggling it in the Add Config form persists the choice.
func TestRound58ModalsAddConfigAdvancedExpansionPersists(t *testing.T) {
	a := round58ModalsApp(t)
	a.settings.addConfigAdvancedExpanded = true
	a.openAddConfigModal(0)
	if !a.formAdvancedOpen {
		t.Fatal("openAddConfigModal ignored the saved addConfigAdvancedExpanded preference")
	}

	a.settings.addConfigAdvancedExpanded = false
	a.formAdvancedOpen = false
	view := ui.NewTester(func(c *ui.Context) { a.renderAddConfigModal(c) }, 760, 720)
	view.Frame()
	if err := view.Click("高级设置"); err != nil {
		t.Fatalf("expand 高级设置: %v", err)
	}
	view.Frame()
	if !a.formAdvancedOpen || !a.settings.addConfigAdvancedExpanded {
		t.Fatalf("advanced toggle = open %v saved %v", a.formAdvancedOpen, a.settings.addConfigAdvancedExpanded)
	}
	raw, ok, err := a.store.GetSetting(kvKeyUIState)
	if err != nil || !ok {
		t.Fatalf("read ui state: ok=%v err=%v", ok, err)
	}
	var dto persistedSettingsDTO
	if err := json.Unmarshal([]byte(raw), &dto); err != nil {
		t.Fatalf("decode ui state: %v", err)
	}
	if !dto.AddConfigAdvancedExpanded {
		t.Fatal("expanded 高级设置 was not persisted")
	}

	a.closeAddConfigModal()
	a.openAddConfigModal(0)
	if !a.formAdvancedOpen {
		t.Fatal("reopening the Add Config form forgot the expanded 高级设置 preference")
	}
}
