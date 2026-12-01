package main

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
)

func TestWave28LaneCMergeSearchEscape(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fallback bool
		edit     bool
	}{
		{name: "add window"},
		{name: "edit window", edit: true},
		{name: "add modal", fallback: true},
		{name: "edit modal", fallback: true, edit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &model.Config{ID: "source", Title: "News source", Type: model.ConfigTypeBlank}
			merge := &model.Config{ID: "merge", Title: "Merged", Type: model.ConfigTypeMerge, MergeSourceIDs: []string{source.ID}}
			a := &app{configs: []*model.Config{source, merge}}
			a.settings.language = "简体中文"
			t.Cleanup(func() { duplicateConfigPrompts.Delete(a) })
			closes := 0
			render := a.configFormWindowView
			if tc.fallback {
				render = a.renderAddConfigModal
				if tc.edit {
					render = a.renderEditConfigModal
				}
			} else {
				a.setWindowHooks(windowHooks{
					openConfigForm:  func(string) {},
					closeConfigForm: func() { closes++ },
				})
			}
			isOpen := func() bool { return a.addModalOpen }
			if tc.edit {
				a.openEditConfigModal(merge)
				isOpen = func() bool { return a.editCfgModalOpen }
			} else {
				a.openAddConfigModal(3)
			}
			view := ui.NewTester(render, 900, 650)
			const label = "搜索来源配置"
			if err := view.Click(label); err != nil {
				t.Fatal(err)
			}
			view.Type("unmatched")
			if !view.HasText("未找到匹配的配置") {
				t.Fatal("typing did not filter out the merge source")
			}
			checkSearch := func(step, want string) {
				t.Helper()
				field, ok := view.AccessByRole(ui.RoleTextField, label)
				if !isOpen() || closes != 0 || !ok || !field.Focused || field.Value != want || a.mergeSearchQuery != want {
					t.Fatalf("%s: open = %t, window closes = %d, query = %q, field present = %t, focused = %t, value = %q; want an open form with focused query %q",
						step, isOpen(), closes, a.mergeSearchQuery, ok, field.Focused, field.Value, want)
				}
			}
			checkSearch("typing", "unmatched")
			view.KeyRepeat(0, ui.KeyEscape)
			checkSearch("repeat while filtering", "unmatched")
			view.KeyDown(ui.KeyEscape)
			checkSearch("first Escape", "")
			if view.HasText("未找到匹配的配置") {
				t.Fatal("clearing the search did not restore the merge source")
			}
			view.KeyRepeat(0, ui.KeyEscape)
			view.KeyRepeat(0, ui.KeyEscape)
			checkSearch("held Escape", "")
			view.KeyUp(ui.KeyEscape)
			view.Key(0, ui.KeyEscape)
			wantCloses := 1
			if tc.fallback {
				wantCloses = 0
			}
			if isOpen() || closes != wantCloses {
				t.Fatalf("fresh Escape: open = %t, window closes = %d; want closed and %d window closes", isOpen(), closes, wantCloses)
			}
		})
	}
}

func TestWave28LaneCDuplicateConfigEscapeRepeat(t *testing.T) {
	for _, name := range []string{"window", "fallback modal"} {
		t.Run(name, func(t *testing.T) {
			a := &app{}
			a.settings.language = "简体中文"
			t.Cleanup(func() {
				appLinkProbesByApp.Delete(a)
				duplicateConfigPrompts.Delete(a)
			})
			a.openAddConfigModal(0)
			a.formTitle = "Draft"
			a.promptDuplicateConfig("remote", "fingerprint", "Existing")
			closes := 0
			render := a.renderAddConfigModal
			if name == "window" {
				a.setWindowHooks(windowHooks{closeConfigForm: func() { closes++ }})
				render = a.configFormWindowView
			}
			view := ui.NewTester(render, 900, 650)
			const promptTitle = "已存在相同的配置"
			if !a.duplicateConfigPromptOpen() || !view.HasText(promptTitle) {
				t.Fatal("duplicate confirmation did not open")
			}
			view.KeyDown(ui.KeyEscape)
			if a.duplicateConfigPromptOpen() || view.HasText(promptTitle) || !a.addModalOpen {
				t.Fatal("first Escape should close only the duplicate confirmation")
			}
			view.KeyRepeat(0, ui.KeyEscape)
			view.KeyRepeat(0, ui.KeyEscape)
			view.KeyUp(ui.KeyEscape)
			if a.duplicateConfigPromptOpen() || !a.addModalOpen || a.formTitle != "Draft" || closes != 0 {
				t.Fatalf("held Escape: prompt open = %t, form open = %t, draft = %q, window closes = %d",
					a.duplicateConfigPromptOpen(), a.addModalOpen, a.formTitle, closes)
			}
			view.Key(0, ui.KeyEscape)
			if a.addModalOpen {
				t.Fatal("fresh Escape should close the Add Config form")
			}
		})
	}
}

func wave28LaneCCategoryModal(t *testing.T) (*app, *model.Config, *ui.Tester) {
	t.Helper()
	cfg := &model.Config{ID: "categories", Type: model.ConfigTypeBlank, CategoryList: []string{"News"}}
	a := &app{configs: []*model.Config{cfg}, catModalCfgID: cfg.ID, catModalOpen: true}
	a.settings.language = "简体中文"
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	return a, cfg, ui.NewTester(a.renderCategoryManageModal, 720, 480)
}

func TestWave28LaneCCategorySearchEscape(t *testing.T) {
	a, _, view := wave28LaneCCategoryModal(t)
	const label = "搜索分类"
	if err := view.Click(label); err != nil {
		t.Fatal(err)
	}
	view.Type("unmatched")
	if a.catSearchQuery != "unmatched" || !view.Focused(label) || !view.HasText("暂无匹配分类") {
		t.Fatal("typing in the category search did not filter the list")
	}
	view.KeyRepeat(0, ui.KeyEscape)
	if !a.catModalOpen || a.catSearchQuery != "unmatched" {
		t.Fatal("repeat Escape should preserve the category filter")
	}
	view.KeyDown(ui.KeyEscape)
	field, ok := view.AccessByRole(ui.RoleTextField, label)
	if !a.catModalOpen || a.catSearchQuery != "" || !ok || field.Value != "" || !field.Focused || !view.HasText("News") {
		t.Fatalf("first Escape: open = %t, query = %q, search field = %+v, visible text = %q",
			a.catModalOpen, a.catSearchQuery, field, view.Texts())
	}
	view.KeyRepeat(0, ui.KeyEscape)
	view.KeyRepeat(0, ui.KeyEscape)
	view.KeyUp(ui.KeyEscape)
	if !a.catModalOpen || a.catSearchQuery != "" || !view.Focused(label) {
		t.Fatal("held Escape should keep the cleared category modal open")
	}
	view.Key(0, ui.KeyEscape)
	if a.catModalOpen {
		t.Fatal("fresh Escape should close the category modal")
	}
}

func TestWave28LaneCCategoryRenameEscapeRepeat(t *testing.T) {
	for _, name := range []string{"rename input focused", "save button focused"} {
		t.Run(name, func(t *testing.T) {
			a, cfg, view := wave28LaneCCategoryModal(t)
			if err := view.Click("重命名分类"); err != nil {
				t.Fatal(err)
			}
			renameFocused := false
			for _, field := range view.AccessAll() {
				if field.Role == ui.RoleTextField && field.Placeholder == "分类名称" {
					renameFocused = field.Focused
				}
			}
			if a.catRenameOrig != "News" || !renameFocused {
				t.Fatal("rename did not open with its input focused")
			}
			view.Type("draft")
			if name == "save button focused" {
				view.Key(0, ui.KeyTab)
				if !view.Focused("保存") {
					t.Fatal("Tab did not focus the inline Save button")
				}
			}
			view.KeyRepeat(0, ui.KeyEscape)
			if !a.catModalOpen || a.catRenameOrig != "News" || a.catRenameNew == "News" {
				t.Fatal("repeat Escape should preserve the inline rename and draft")
			}
			view.KeyDown(ui.KeyEscape)
			if !a.catModalOpen || a.catRenameOrig != "" || a.catRenameNew != "" {
				t.Fatal("first Escape should cancel only the inline rename")
			}
			view.KeyRepeat(0, ui.KeyEscape)
			view.KeyRepeat(0, ui.KeyEscape)
			view.KeyUp(ui.KeyEscape)
			if !a.catModalOpen || !view.HasText("News") || len(cfg.CategoryList) != 1 || cfg.CategoryList[0] != "News" {
				t.Fatalf("held Escape: open = %t, categories = %q, visible text = %q", a.catModalOpen, cfg.CategoryList, view.Texts())
			}
			view.Key(0, ui.KeyEscape)
			if a.catModalOpen {
				t.Fatal("fresh Escape should close the category modal")
			}
		})
	}
}

func TestWave28LaneCChannelBatchEscapeRepeat(t *testing.T) {
	items := wave20LaneCChannels()
	cfg := &model.Config{ID: "channels", Type: model.ConfigTypeBlank, Channels: items}
	a := &app{configs: []*model.Config{cfg}, activeTab: "home", batchSelectMode: true}
	a.settings.language = "简体中文"
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	for _, ch := range items {
		a.setBatchSelected(ch.EntryID(), true)
	}
	view := ui.NewTester(func(c *ui.Context) {
		a.bindChannelBatchShortcuts(c, items, false)
		a.renderHomeGroupPopover(c, cfg, homeGroupPopover(c), false)
	}, 600, 480)
	if err := view.Click("频道分类筛选"); err != nil {
		t.Fatal(err)
	}
	if !view.Focused("搜索分类") || !view.HasText("编辑分类") {
		t.Fatal("the category popover did not open")
	}
	view.KeyDown(ui.KeyEscape)
	if view.HasText("编辑分类") || !a.batchSelectMode || len(a.batchSelected) != len(items) {
		t.Fatal("first Escape should close only the category popover")
	}
	view.KeyRepeat(0, ui.KeyEscape)
	view.KeyRepeat(0, ui.KeyEscape)
	view.KeyUp(ui.KeyEscape)
	if !a.batchSelectMode || len(a.batchSelected) != len(items) {
		t.Fatalf("held Escape: batch mode = %t, selection = %v", a.batchSelectMode, a.batchSelected)
	}
	for _, ch := range items {
		if !a.batchSelected[ch.EntryID()] {
			t.Errorf("held Escape deselected channel %q", ch.EntryID())
		}
	}
	view.Key(0, ui.KeyEscape)
	if a.batchSelectMode || len(a.batchSelected) != 0 {
		t.Fatalf("fresh Escape: batch mode = %t, selection = %v; want mode off and empty selection", a.batchSelectMode, a.batchSelected)
	}
}

func TestWave28LaneCConfigsEditEscapeRepeat(t *testing.T) {
	a := &app{
		configs: []*model.Config{
			{ID: "first", Title: "First", Type: model.ConfigTypeBlank},
			{ID: "second", Title: "Second", Type: model.ConfigTypeBlank},
		},
		activeTab:              "configs",
		configsEditMode:        true,
		configsEditSelected:    map[string]bool{"first": true, "second": true},
		configsBatchDeleteOpen: true,
		configsBatchDeleteIDs:  []string{"first", "second"},
	}
	a.settings.language = "简体中文"
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	view := ui.NewTester(a.renderConfigsPage, 900, 650)
	if !view.HasText("删除选中配置？") {
		t.Fatal("batch delete confirmation did not open")
	}
	checkSelection := func(step string) {
		t.Helper()
		if !a.configsEditMode || len(a.configsEditSelected) != 2 || !a.configsEditSelected["first"] || !a.configsEditSelected["second"] {
			t.Fatalf("%s: edit mode = %t, selection = %v; want edit mode and both configs selected", step, a.configsEditMode, a.configsEditSelected)
		}
	}
	view.KeyDown(ui.KeyEscape)
	if a.configsBatchDeleteOpen || view.HasText("删除选中配置？") || len(a.configsBatchDeleteIDs) != 0 {
		t.Fatal("first Escape should dismiss the batch delete confirmation and clear its pending IDs")
	}
	checkSelection("first Escape")
	view.KeyRepeat(0, ui.KeyEscape)
	view.KeyRepeat(0, ui.KeyEscape)
	view.KeyUp(ui.KeyEscape)
	checkSelection("held Escape")
	view.Key(0, ui.KeyEscape)
	if a.configsEditMode || len(a.configsEditSelected) != 0 {
		t.Fatalf("fresh Escape: edit mode = %t, selection = %v; want mode off and empty selection", a.configsEditMode, a.configsEditSelected)
	}
}
