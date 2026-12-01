package main

import (
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
)

func laneCDispatchQueue(a *app) <-chan func() {
	jobs := make(chan func(), 16)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	return jobs
}

func laneCNextDispatch(t *testing.T, jobs <-chan func()) func() {
	t.Helper()
	select {
	case fn := <-jobs:
		return fn
	case <-time.After(5 * time.Second):
		t.Fatal("missing UI completion")
		return nil
	}
}

func TestLaneCSelectConfigHydratesOnlyCurrentSelection(t *testing.T) {
	st := openMemoryStore(t)
	for _, id := range []string{"a", "b"} {
		cfg := performanceTestConfig(id, 4)
		cfg.Type = model.ConfigTypeLocal
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
	}
	a := newAppWithStore(st)
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	jobs := laneCDispatchQueue(a)
	if err := a.selectConfig("a"); err != nil {
		t.Fatal(err)
	}
	old := laneCNextDispatch(t, jobs)
	if a.activeConfigID != "a" || len(a.activeConfig().Channels) != 0 {
		t.Fatal("selection was not applied with a lazy channel summary")
	}
	if err := a.selectConfig("b"); err != nil {
		t.Fatal(err)
	}
	current := laneCNextDispatch(t, jobs)
	old()
	if a.channelsLoaded["a"] || a.activeConfigID != "b" {
		t.Fatal("the superseded selection published its channels")
	}
	current()
	if active := a.activeConfig(); active == nil || len(active.Channels) != 4 || !active.Selected {
		t.Fatalf("current config did not load: %+v", active)
	}
}

func TestLaneCRefreshLocalConfigHydrationHonorsRevision(t *testing.T) {
	cfg := performanceTestConfig("local", 4)
	cfg.Type = model.ConfigTypeLocal
	a := round70LocalConfigApp(t, cfg)
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	jobs := laneCDispatchQueue(a)
	cur := a.findConfigByID(cfg.ID)
	a.settings.showPreview, a.settings.showDelay = false, false
	a.refreshLocalConfigAssets(cur)
	stale := laneCNextDispatch(t, jobs)
	if len(cur.Channels) != 0 {
		t.Fatal("refresh hydrated synchronously")
	}
	cur.Rev++ // Simulate newer in-memory metadata committed while the result was queued.
	stale()
	if len(cur.Channels) != 0 || a.channelsLoaded[cfg.ID] {
		t.Fatal("superseded refresh installed its old channels")
	}
	cur.Rev--
	a.refreshLocalConfigAssets(cur)
	laneCNextDispatch(t, jobs)()
	if len(cur.Channels) != 4 || !a.channelsLoaded[cfg.ID] {
		t.Fatalf("valid refresh did not load channels: %+v", cur)
	}
}

func TestLaneCRefreshRemoteConfigDropsSupersededHydration(t *testing.T) {
	st := openMemoryStore(t)
	cfg := performanceTestConfig("remote", 4)
	cfg.Type = model.ConfigTypeRemote
	cfg.RemoteURL = "https://example.test/playlist"
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	a := newAppWithStore(st)
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	jobs := laneCDispatchQueue(a)
	cur := a.findConfigByID(cfg.ID)
	a.refreshConfigAsync(cur)
	completion := laneCNextDispatch(t, jobs)
	if a.busyMessage == "" || len(cur.Channels) != 0 {
		t.Fatal("refresh did not wait on background channel loading")
	}
	if err := a.selectConfig(""); err != nil {
		t.Fatal(err)
	}
	completion()
	if a.busyMessage != "" || len(cur.Channels) != 0 || a.channelsLoaded[cfg.ID] {
		t.Fatal("superseded refresh changed the channel list or left the busy state active")
	}
}

func TestLaneCChannelMutationsPersistBeforePublishing(t *testing.T) {
	cfg := performanceTestConfig("local", 4)
	cfg.Type = model.ConfigTypeLocal
	a := round70LocalConfigApp(t, cfg)
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	if err := a.ensureConfigChannelsLoadedErr(cfg.ID); err != nil {
		t.Fatal(err)
	}
	cur := a.findConfigByID(cfg.ID)
	jobs := laneCDispatchQueue(a)
	if err := a.deleteChannelFromConfig(cfg.ID, cur.Channels[0].EntryID()); err != nil {
		t.Fatal(err)
	}
	deleted := laneCNextDispatch(t, jobs)
	persisted, err := a.store.GetConfig(cfg.ID)
	if err != nil || len(persisted.Channels) != 3 || len(cur.Channels) != 4 {
		t.Fatalf("delete publication order: persisted %+v, UI size %d, error %v", persisted, len(cur.Channels), err)
	}
	deleted()
	entryID := cur.Channels[0].EntryID()
	if err := a.batchMoveChannelsGroup(cfg.ID, map[string]bool{entryID: true}, "Archive"); err != nil {
		t.Fatal(err)
	}
	moved := laneCNextDispatch(t, jobs)
	persisted, err = a.store.GetConfig(cfg.ID)
	if err != nil || persisted.Channels[0].Group() != "Archive" || cur.Channels[0].Group() == "Archive" {
		t.Fatalf("move publication order: persisted %+v, UI group %q, error %v", persisted, cur.Channels[0].Group(), err)
	}
	// A new selection made during the write must survive its completion.
	a.setBatchSelected(cur.Channels[1].EntryID(), true)
	moved()
	if cur.Channels[0].Group() != "Archive" || !a.batchSelected[cur.Channels[1].EntryID()] {
		t.Fatal("move completion lost the new selection or did not apply the move")
	}
}

func TestLaneCGridScrollResetsOnScopeChanges(t *testing.T) {
	first := performanceTestConfig("first", 120)
	second := performanceTestConfig("second", 120)
	for _, cfg := range []*model.Config{first, second} {
		cfg.Type = model.ConfigTypeBlank
		cfg.CategoryList = []string{"Live TV"}
	}
	a := &app{activeConfigID: first.ID}
	a.setConfigs([]*model.Config{first, second})
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	view := ui.NewTester(a.renderChannelsPage, 850, 500)
	isTop := func() bool {
		bounds, ok := view.Find("News Channel 0")
		return ok && bounds.Y >= 0 && bounds.Y < 400
	}
	view.Frame()
	if !isTop() {
		t.Fatal("first channel is not visible at the top")
	}
	a.searchQuery = "news"
	view.Frame()
	deepScroll := func() {
		t.Helper()
		a.homeGridState.ScrollTo(90, ui.Start)
		view.Frame()
		if isTop() {
			t.Fatal("fixture did not scroll away from the first channel")
		}
	}
	deepScroll()
	a.searchQuery = " NEWS "
	view.Frame()
	if isTop() {
		t.Fatal("redraw with an equivalent query reset the scroll")
	}
	for _, change := range []struct {
		label string
		apply func()
	}{
		{"query", func() { a.searchQuery = "channel" }},
		{"category", func() { a.selectedFilter = "Live TV" }},
		{"config", func() { a.activeConfigID = second.ID }},
	} {
		deepScroll()
		change.apply()
		view.Frame()
		if !isTop() {
			t.Errorf("changing %s did not restore the first channel to view", change.label)
		}
	}
}

func TestLaneCSearchShowsScopedLoadFailuresAndRetries(t *testing.T) {
	st := openMemoryStore(t)
	a := &app{store: st, activeConfigID: "healthy", globalSearchQuery: "target"}
	a.settings.language = "简体中文"
	healthy := performanceTestConfig("healthy", 1)
	failed := &model.Config{ID: "missing", Title: "Missing", Type: model.ConfigTypeBlank}
	a.setConfigs([]*model.Config{healthy, failed})
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	view := ui.NewTester(a.renderSearchPage, 850, 500)
	wantFailure := a.locText("读取配置失败") + " · " + fmt.Sprintf(a.locText("共 %d 项配置"), 1)
	view.Frame()
	if !view.HasText(wantFailure) || view.HasText("未找到") {
		t.Fatalf("search did not display the partial failure: %q", view.Texts())
	}
	a.pagesExtra().searchScope = pagesSearchScopeCurrent
	view.Frame()
	if view.HasText(wantFailure) || !view.HasText("未找到") {
		t.Fatalf("out-of-scope failure affected results: %q", view.Texts())
	}
	a.pagesExtra().searchScope = ""
	fixed := *failed
	fixed.Channels = []model.Channel{{model.KeyName: "Target Channel", model.KeyURL: "https://example.test/target"}}
	if err := st.SaveConfig(&fixed); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if !view.HasText(wantFailure) {
		t.Fatal("fixture did not enter retry backoff")
	}
	if err := view.Click(a.locText("重试")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if !view.HasText("Target Channel") || view.HasText(wantFailure) {
		t.Fatalf("retry did not load the recovered config: %q", view.Texts())
	}
}

func TestLaneCManualLogoEditSupersedesPendingImports(t *testing.T) {
	dir := t.TempDir()
	imagePath := filepath.Join(dir, "picked.png")
	f, err := os.Create(imagePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	originalPicker, originalDir := pickLogoFile, userConfigDir
	t.Cleanup(func() { pickLogoFile, userConfigDir = originalPicker, originalDir })
	pickLogoFile = func(mygo.OpenDialogOptions) ([]string, error) { return []string{imagePath}, nil }
	userConfigDir = func() (string, error) { return dir, nil }

	a := &app{channelModalOpen: true, chFormName: "Added", editChModalOpen: true, editChName: "Edited"}
	startAdd := func() func() {
		scope := a.captureChannelLogoImport()
		return func() { a.runChannelLogoImport(scope) }
	}
	startEdit := func() func() {
		scope := a.captureEditChannelLogoImport()
		return func() { a.importEditChannelLogoFromFile(scope) }
	}
	const manual = "https://example.test/manual.png"
	for _, tc := range []struct {
		name  string
		value *string
		rev   *uint64
		start func() func()
	}{
		{"add", &a.chFormLogo, &a.chFormLogoRev, startAdd},
		{"edit", &a.editChLogo, &a.editChLogoRev, startEdit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			older, newer := tc.start(), tc.start()
			older()
			if *tc.value != "" {
				t.Fatal("superseded import wrote back before the newer import completed")
			}
			view := ui.NewTester(func(c *ui.Context) {
				ui.Field(c, "Logo URL", func() {
					channelLogoFormInput(c, tc.value, tc.rev, "", nil, func() {})
				})
			}, 420, 180)
			view.Frame()
			if err := view.Click("Logo URL"); err != nil {
				t.Fatal(err)
			}
			view.Type(manual)
			view.Frame()
			if *tc.value != manual {
				t.Fatalf("manual input = %q", *tc.value)
			}
			newer()
			if *tc.value != manual {
				t.Fatalf("slow import replaced manual input: %q", *tc.value)
			}
			logos, err := os.ReadDir(filepath.Join(dir, "kankan", "logos"))
			if err != nil || len(logos) != 0 {
				t.Fatalf("stale import published logo files: %v, %v", logos, err)
			}
		})
	}
}
