package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

func TestWave14LaneBB1BatchMoveValidatesCategory(t *testing.T) {
	cfg := &model.Config{ID: "local", Type: model.ConfigTypeBlank, CategoryList: []string{"News"}, Channels: []model.Channel{
		{model.KeyEntryID: "first", model.KeyName: "First", model.KeyGroupTitle: "News"},
	}}
	a := &app{}
	a.setConfigs([]*model.Config{cfg})
	ids := map[string]bool{"first": true}

	for _, tt := range []struct {
		name string
		err  error
	}{
		{"  " + model.FilterAllChannels + " ", ErrCategoryProtected},
		{"News,Sports", ErrCategoryInvalidSeparator},
		{"News;Sports", ErrCategoryInvalidSeparator},
		{`News "Live"`, ErrCategoryInvalidSeparator},
		{"News\rSports", ErrCategoryInvalidSeparator},
		{"News\n", ErrCategoryInvalidSeparator},
	} {
		if err := a.batchMoveChannelsGroup(cfg.ID, ids, tt.name); !errors.Is(err, tt.err) {
			t.Errorf("moving to %q returned %v, want %v", tt.name, err, tt.err)
		}
		if got := cfg.Channels[0].Group(); got != "News" || !slices.Equal(cfg.CategoryList, []string{"News"}) {
			t.Fatalf("rejected move changed group to %q and categories to %q", got, cfg.CategoryList)
		}
	}

	for _, tt := range []struct{ input, want string }{
		{"  Sports  ", "Sports"},
		{model.DefaultUncategorizedGroup, model.DefaultUncategorizedGroup},
		{"Sports", "Sports"},
		{"  ", model.DefaultUncategorizedGroup},
	} {
		if err := a.batchMoveChannelsGroup(cfg.ID, ids, tt.input); err != nil {
			t.Fatalf("moving to %q: %v", tt.input, err)
		}
		if got := cfg.Channels[0].Group(); got != tt.want {
			t.Fatalf("moving to %q produced group %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestWave14LaneBB2SearchRetriesFailedConfigAlongsideHits(t *testing.T) {
	st := openMemoryStore(t)
	a := &app{store: st, globalSearchQuery: "news"}
	a.settings.language = "English"
	healthy := &model.Config{ID: "good", Title: "Healthy", Type: model.ConfigTypeBlank, Channels: []model.Channel{
		{model.KeyName: "News One", model.KeyURL: "https://example.test/one"},
	}}
	missing := &model.Config{ID: "missing", Title: "Unavailable", Type: model.ConfigTypeBlank}
	a.setConfigs([]*model.Config{healthy, missing})
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })

	view := ui.NewTester(a.renderSearchPage, 900, 520)
	warning := a.locText("读取配置失败") + " · " + fmt.Sprintf(a.locText("共 %d 项配置"), 1)
	if !view.HasText("News One") || !view.HasText(warning) {
		t.Fatalf("partial results should show the hit and the failure: %q", view.Texts())
	}

	recovered := *missing
	recovered.Channels = []model.Channel{{model.KeyName: "News Two", model.KeyURL: "https://example.test/two"}}
	if err := st.SaveConfig(&recovered); err != nil {
		t.Fatal(err)
	}
	if err := view.Click(a.locText("重试")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if !view.HasText("News One") || !view.HasText("News Two") || view.HasText(warning) {
		t.Fatalf("retry should restore the missing result and clear the warning: %q", view.Texts())
	}
}

func TestWave14LaneBB3ConfigBatchEditKeepsSearchClear(t *testing.T) {
	a := &app{activeTab: "configs", cfgSearchQuery: "news"}
	a.settings.language = "English"
	a.settings.showConfigTab = true
	a.setConfigs([]*model.Config{
		{ID: "news", Title: "Morning News", Type: model.ConfigTypeBlank},
		{ID: "sports", Title: "Sports Live", Type: model.ConfigTypeBlank},
	})
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })

	view := ui.NewTester(a.view, minWindowWidth, minWindowHeight)
	label := a.locText("搜索配置")
	field, ok := view.AccessByRole(ui.RoleTextField, label)
	if !ok || field.Value != "news" {
		t.Fatalf("browse mode search: %+v, found %v", field, ok)
	}
	if err := view.Click(a.locText("编辑")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	field, ok = view.AccessByRole(ui.RoleTextField, label)
	if !a.configsEditMode || !ok || field.Value != "news" {
		t.Fatalf("batch mode search: %+v, found %v, editing %v", field, ok, a.configsEditMode)
	}
	if got := a.configsPageProjection().ids; !slices.Equal(got, []string{"news"}) {
		t.Fatalf("visible IDs before clearing: %v", got)
	}
	clearButton, ok := view.AccessByRole(ui.RoleButton, "Clear")
	if !ok {
		t.Fatal("clear button is missing in batch mode")
	}
	b := clearButton.Bounds
	view.ClickAt(b.X+b.W/2, b.Y+b.H/2)
	view.Frame()
	if !a.configsEditMode || a.cfgSearchQuery != "" || len(a.configsPageProjection().ids) != 2 {
		t.Fatalf("clear left editing=%v, query=%q, visible IDs=%v", a.configsEditMode, a.cfgSearchQuery, a.configsPageProjection().ids)
	}
	view.Type("sports")
	view.Frame()
	if got := a.configsPageProjection().ids; !slices.Equal(got, []string{"sports"}) {
		t.Fatalf("typing a new query in batch mode returned %v", got)
	}
}

func TestWave14LaneBB4DuplicateSearchEntryIDsRenderBothCards(t *testing.T) {
	a := &app{globalSearchQuery: "news"}
	a.setConfigs([]*model.Config{{ID: "one", Type: model.ConfigTypeBlank, Channels: []model.Channel{
		{model.KeyEntryID: "same", model.KeyName: "News One", model.KeyURL: "https://example.test/one"},
		{model.KeyEntryID: "same", model.KeyName: "News Two", model.KeyURL: "https://example.test/two"},
	}}})
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	view := ui.NewTester(a.renderSearchPage, 900, 520)
	view.Frame()
	for _, name := range []string{"News One", "News Two"} {
		if !view.HasText(name) {
			t.Errorf("missing result card %q: %q", name, view.Texts())
		}
		if _, ok := view.AccessByRole(ui.RoleButton, a.locText("播放")+" "+name); !ok {
			t.Errorf("missing play button for %q", name)
		}
	}
}

func TestWave14LaneBB5CategoryControlsRespectProtectionAndHaveLabels(t *testing.T) {
	const editable = "Sports"
	protected := model.DefaultUncategorizedGroup
	cfg := &model.Config{ID: "local", Type: model.ConfigTypeBlank, CategoryList: []string{protected, editable}}
	a := &app{}
	a.settings.language = "English"
	a.setConfigs([]*model.Config{cfg})
	a.openCategoryManageModal(cfg)
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })

	view := ui.NewTester(a.renderCategoryManageModal, 720, 560)
	actions := []string{a.locText("重命名分类"), a.locText("删除分类")}
	for _, tt := range []struct {
		category  string
		canChange bool
	}{{editable, true}, {protected, false}} {
		a.catSearchQuery = tt.category
		view.Frame()
		for _, label := range actions {
			if _, ok := view.AccessByRole(ui.RoleButton, label); ok != tt.canChange {
				t.Errorf("category %q action %q present=%v, want %v", tt.category, label, ok, tt.canChange)
			}
		}
		if toggle, ok := view.AccessByRole(ui.RoleSwitch, tt.category); !ok || !toggle.Checked {
			t.Errorf("category %q has no named, checked visibility switch: %+v", tt.category, toggle)
		}
	}
}

func TestWave14LaneBB6LocalizedConfigToastQuotes(t *testing.T) {
	for _, tt := range []struct {
		lang                     string
		archive, unarchive, edit string
	}{
		{"English", "Archived “Morning”", "Unarchived “Morning”", "Updated config “Evening”"},
		{"简体中文", "已归档「Morning」", "已移出归档「Morning」", "已更新配置「Evening」"},
	} {
		t.Run(tt.lang, func(t *testing.T) {
			a := &app{}
			a.settings.language = tt.lang
			cfg := &model.Config{ID: "test", Title: "Morning", Type: model.ConfigTypeBlank}
			a.setConfigs([]*model.Config{cfg})
			for _, want := range []string{tt.archive, tt.unarchive} {
				if err := a.toggleArchiveConfig(cfg); err != nil {
					t.Fatal(err)
				}
				wave14LaneBCheckToast(t, a, want)
			}
			a.openEditConfigModal(cfg)
			a.editCfgTitle = "Evening"
			a.saveEditedConfig()
			wave14LaneBCheckToast(t, a, tt.edit)
		})
	}

	t.Run("async Stalker edit", func(t *testing.T) {
		st := openMemoryStore(t)
		cfg := &model.Config{ID: "stalker", Title: "Previous", Type: model.ConfigTypeStalker, RemoteURL: "https://old.example.test", Password: "00:1A:79:00:00:01"}
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		a := &app{store: st}
		a.settings.language = "English"
		a.setConfigs([]*model.Config{cfg})
		t.Cleanup(func() { pagesExtraByApp.Delete(a) })
		queued := make(chan func(), 1)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { queued <- fn }})
		a.openEditConfigModal(cfg)
		meta := *cfg
		meta.Title = "Updated Portal"
		meta.RemoteURL = "https://new.example.test"
		a.saveEditedStalkerConnectionAsync(cfg, &meta, false)
		select {
		case fn := <-queued:
			fn()
		case <-time.After(3 * time.Second):
			t.Fatal("Stalker edit did not complete")
		}
		wave14LaneBCheckToast(t, a, "Updated config “Updated Portal”")
	})

	t.Run("merge edit", func(t *testing.T) {
		first := &model.Config{ID: "first", Type: model.ConfigTypeBlank}
		second := &model.Config{ID: "second", Type: model.ConfigTypeBlank, Channels: []model.Channel{
			{model.KeyName: "News Two", model.KeyURL: "https://example.test/two"},
		}}
		cfg := &model.Config{ID: "merge", Title: "Combined", Type: model.ConfigTypeMerge, MergeSourceIDs: []string{first.ID}}
		a := &app{}
		a.settings.language = "English"
		a.setConfigs([]*model.Config{first, second, cfg})
		a.openEditConfigModal(cfg)
		a.editCfgMergeSelectedIDs = []string{second.ID}
		a.saveEditedConfig()
		wave14LaneBCheckToast(t, a, "Updated aggregated config “Combined”")
	})
}

func wave14LaneBCheckToast(t *testing.T, a *app, want string) {
	t.Helper()
	if i := len(a.pendingToasts) - 1; i < 0 || a.pendingToasts[i].Title != want {
		t.Errorf("expected latest toast %q, got %+v", want, a.pendingToasts)
	}
}

func TestWave14LaneBB6ColdArchivedM3UExportRunsOnWorker(t *testing.T) {
	st := openMemoryStore(t)
	cfg := &model.Config{ID: "saved", Title: "Archived News", Type: model.ConfigTypeBlank, Archive: true, Channels: []model.Channel{
		{model.KeyName: "News One", model.KeyURL: "https://example.test/one"},
	}}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	summary := *cfg
	summary.Channels = nil
	a := &app{store: st}
	a.setConfigs([]*model.Config{&summary})
	checks := make(chan func(), 3)
	dialogs := make(chan mygo.SaveDialogOptions, 2)
	queued := make(chan func(), 2)
	canceled := make(chan struct{})
	defer close(canceled)
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) { queued <- fn },
		dispatchSync: func(fn func()) bool {
			applied := make(chan struct{})
			checks <- func() {
				fn()
				close(applied)
			}
			select {
			case <-applied:
				return true
			case <-canceled:
				return false
			}
		},
	})
	out := filepath.Join(t.TempDir(), "news.m3u")
	releaseDialog := make(chan struct{})
	a.testSaveM3UDialog = func(opts mygo.SaveDialogOptions) (string, error) {
		dialogs <- opts
		select {
		case <-releaseDialog:
			return out, nil
		case <-canceled:
			return "", nil
		}
	}
	nextCheck := func() func() {
		t.Helper()
		select {
		case fn := <-checks:
			return fn
		case <-dialogs:
			t.Fatal("save dialog opened before validating the loaded snapshot on the UI")
		case <-time.After(3 * time.Second):
			t.Fatal("missing export load completion")
		}
		return nil
	}
	waitForIdle := func() {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			if _, pending := a.configM3UExports.Load(summary.ID); !pending {
				return
			}
			select {
			case <-dialogs:
				t.Fatal("unexpected second or stale export dialog")
			default:
			}
			if time.Now().After(deadline) {
				t.Fatal("export stayed in flight")
			}
			time.Sleep(time.Millisecond)
		}
	}

	a.exportConfigM3UAsync(&summary)
	if len(summary.Channels) != 0 || a.channelsLoaded[summary.ID] {
		t.Error("export hydrated the live config before returning to the UI")
	}
	staleCheck := nextCheck()
	a.bumpConfigRev(summary.ID)
	staleCheck()
	waitForIdle()

	a.exportConfigM3UAsync(&summary)
	nextCheck()()
	select {
	case opts := <-dialogs:
		if opts.DefaultPath != "Archived News.m3u" {
			t.Errorf("default export path: %q", opts.DefaultPath)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cold archived export did not open the save dialog")
	}
	a.exportConfigM3UAsync(&summary)
	select {
	case <-checks:
		t.Fatal("a second export started while the save dialog was open")
	case <-time.After(40 * time.Millisecond):
	}
	close(releaseDialog)
	select {
	case fn := <-queued:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("export did not finish")
	}
	data, err := os.ReadFile(out)
	if err != nil || !strings.Contains(string(data), "https://example.test/one") {
		t.Fatalf("export data %q, error %v", data, err)
	}
	waitForIdle()
}
