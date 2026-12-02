package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/lucide"

	"binggantv/internal/model"
)

func TestAgyInteractionLaneCConfigDeleteOwnership(t *testing.T) {
	for _, leave := range []string{"switch", "hide", "reset"} {
		t.Run(leave, func(t *testing.T) {
			a := newApp()
			a.activeTab, a.settings.showConfigTab = "configs", true
			a.configsBatchDeleteOpen = true
			a.configsBatchDeleteIDs = []string{"target"}
			a.configsBatchDeleteTargets = []configDeleteTarget{{}}
			if !a.pageModalOpen() {
				t.Fatal("visible dialog did not claim shortcuts")
			}
			switch leave {
			case "switch":
				a.activeTab = "favorites"
			case "hide":
				a.settings.showConfigTab = false
			case "reset":
				a.resetPrimaryTabSelection()
			}
			if a.pageModalOpen() || a.configsBatchDeleteIDs != nil || a.configsBatchDeleteTargets != nil {
				t.Fatal("orphaned confirmation still owns shortcuts or retains its targets")
			}
			a.activeTab, a.settings.showConfigTab = "configs", true
			if a.pageModalOpen() {
				t.Fatal("dialog resurfaced on return")
			}
		})
	}
}

func TestAgyInteractionLaneCChannelKeyboard(t *testing.T) {
	for _, style := range []string{"宫格", "单列表", "简洁"} {
		t.Run(style, func(t *testing.T) {
			a := newApp()
			a.settings.listStyle = style
			opened := 0
			a.setWindowHooks(windowHooks{openPlayer: func() { opened++ }})
			view := ui.NewTester(a.renderChannelsPage, 1000, 700)
			if err := view.Click("播放 示例项目 1"); err != nil {
				t.Fatal(err)
			}
			if opened != 1 {
				t.Fatalf("click played %d times", opened)
			}
			for i, key := range []ui.Key{ui.KeyEnter, ui.KeySpace} {
				view.Key(0, ui.KeyRight)
				cfg := a.findConfigByID(a.activeConfigID)
				if a.homeSelectedID != cfg.Channels[i+1].EntryID() {
					t.Fatalf("arrow did not select channel %d: %q", i+2, a.homeSelectedID)
				}
				view.Key(0, key)
				if opened != i+2 || a.player.channel.EntryID() != a.homeSelectedID {
					t.Fatalf("key %v opened %d times, playing %q, selected %q", key, opened, a.player.channel.EntryID(), a.homeSelectedID)
				}
			}
		})
	}
}

func TestAgyInteractionLaneCConfigKeyboard(t *testing.T) {
	a := newApp()
	a.configsEditMode = true
	configs := a.configsPageProjection().configs
	view := ui.NewTester(a.renderConfigsPage, 1000, 800)
	if err := view.Click("勾选 " + configs[0].DisplayTitle()); err != nil {
		t.Fatal(err)
	}
	for i, key := range []ui.Key{ui.KeyEnter, ui.KeySpace} {
		view.Key(0, ui.KeyDown)
		if a.pagesExtra().configsSelectedID != configs[i+1].ID {
			t.Fatalf("arrow selected %q", a.pagesExtra().configsSelectedID)
		}
		view.Key(0, key)
		if !a.configsEditSelected[configs[i+1].ID] || !a.configsEditSelected[configs[0].ID] {
			t.Fatalf("key %v changed wrong checkbox: %v", key, a.configsEditSelected)
		}
	}
}

func TestAgyInteractionLaneCDisabledButtons(t *testing.T) {
	a := newApp()
	for _, kind := range []string{"toolbar", "button", "arrow"} {
		t.Run(kind, func(t *testing.T) {
			disabled, clicks := true, 0
			view := ui.NewTester(func(c *ui.Context) {
				ui.Column(c).Padding(12).Children(func() {
					clicked := false
					switch kind {
					case "toolbar":
						clicked = a.renderToolbarToggleButton(c, "toggle", "Control", "", "", lucide.Plus(), false, disabled)
					case "button":
						clicked = lobeButton(c, "Control", action.ButtonProps{Variant: action.Primary}, disabled).Clicked()
					case "arrow":
						clicked = lobeStyledActionIcon(c, lucide.ArrowUp(), action.ActionIconProps{Title: "Control"}, disabled).Clicked()
					}
					if clicked {
						clicks++
					}
				})
			}, 200, 100)
			view.Advance(200 * time.Millisecond)
			r, ok := view.Find("Control")
			if !ok {
				t.Fatal("button missing")
			}
			x, y := r.X+r.W/2, r.Y+r.H/2
			rest := view.Image()
			view.Move(x, y)
			view.ClickAt(x, y)
			view.Advance(200 * time.Millisecond)
			if clicks != 0 || view.Cursor() != ui.CursorDefault || !lobeUIImageEqual(rest, view.Image()) {
				t.Fatal("disabled control reacted to pointer")
			}
			disabled = false
			view.Frame()
			view.ClickAt(x, y)
			if clicks != 1 || view.Cursor() != ui.CursorPointer {
				t.Fatal("enabled control did not respond")
			}
		})
	}
	a.lanModalOpen, a.lanConfirmBusy = true, true
	view := ui.NewTester(a.renderLANUploadModal, 800, 600)
	info, ok := view.AccessByRole(ui.RoleButton, "停止并关闭")
	if !ok || !info.Disabled {
		t.Fatalf("busy LAN close = %+v", info)
	}
	r := info.Bounds
	view.Move(r.X+r.W/2, r.Y+r.H/2)
	if view.Cursor() != ui.CursorDefault {
		t.Fatal("busy LAN close shows pointer")
	}
	view.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	if !a.lanModalOpen {
		t.Fatal("busy upload dismissed")
	}
	a.lanConfirmBusy = false
	view.Frame()
	if err := view.Click("停止并关闭"); err != nil || a.lanModalOpen {
		t.Fatalf("unlocked close: %v", err)
	}
}

func TestAgyInteractionLaneCFormErrors(t *testing.T) {
	for _, tab := range []int{2, 4, 5} {
		for _, issue := range []string{"epg", "header", "network", "missing", "url", "mac"} {
			if tab == 2 && (issue == "missing" || issue == "url") || issue == "mac" && tab != 5 {
				continue
			}
			t.Run(fmt.Sprintf("%d/%s", tab, issue), func(t *testing.T) {
				a := newApp()
				a.openAddConfigModal(tab)
				a.formURL, a.formMAC, a.formUsername, a.formPassword = "https://example.test", "00:1A:79:00:00:01", "user", "pass"
				field := ""
				switch issue {
				case "epg":
					a.formEPGURL = "invalid"
					field = "专属 EPG 地址"
				case "header":
					a.formHeaders = "invalid"
					field = "自定义 Header"
				case "network":
					a.formError = "simulated connection failure"
				case "missing":
					a.formUsername, a.formMAC = "", ""
					field = "用户名 *"
					if tab == 5 {
						field = "MAC 地址 *"
					}
				case "url":
					a.formURL = "invalid"
					field = "服务地址 *"
					if tab == 5 {
						field = "Portal 地址 *"
					}
				case "mac":
					a.formMAC = "not-a-mac"
					field = "MAC 地址 *"
				}
				if issue != "network" {
					switch tab {
					case 2:
						a.submitBlankConfig()
					case 4:
						a.submitXtreamConfig()
					case 5:
						a.submitStalkerConfig()
					}
				}
				if a.formError == "" {
					t.Fatal("submit did not produce an error")
				}
				view := ui.NewTester(a.configFormWindowView, 900, 1000)
				n := 0
				for _, s := range view.Texts() {
					if s == a.formError {
						n++
					}
				}
				if n != 1 {
					t.Fatalf("found %d copies of %q", n, a.formError)
				}
				for _, item := range view.AccessAll() {
					if item.Role == ui.RoleTextField && item.Invalid && item.Name != field {
						t.Errorf("unrelated field %q marked invalid", item.Name)
					}
				}
				if field != "" {
					item, ok := view.AccessByRole(ui.RoleTextField, field)
					if !ok || !item.Invalid {
						t.Errorf("field %q did not own %q", field, a.formError)
					}
				}
			})
		}
	}
}

func TestAgyInteractionLaneCFavoriteScroll(t *testing.T) {
	for _, style := range []string{"宫格", "单列表", "简洁"} {
		t.Run(style, func(t *testing.T) {
			a := &app{}
			a.settings.listStyle = style
			for _, ch := range performanceTestConfig("favorite", 120).Channels {
				a.favorites = append(a.favorites, model.Favorite{Key: ch.EntryID(), Channel: ch})
			}
			view := ui.NewTester(a.renderFavoritesPage, 850, 500)
			state := map[string]*ui.GridState{"宫格": &a.favGridState, "单列表": &a.favListGridState, "简洁": &a.favSimpleGridState}[style]
			state.ScrollTo(90, ui.Start)
			view.Frame()
			firstVisible := func() bool { r, ok := view.Find("News Channel 0"); return ok && r.Y >= 0 && r.Y < 500 }
			if firstVisible() {
				t.Fatal("fixture did not scroll")
			}
			a.favSearchQuery = "news"
			view.Frame()
			if !firstVisible() {
				t.Fatal("new favorites query retained old offset")
			}
		})
	}
}

func TestAgyInteractionLaneCSearchScroll(t *testing.T) {
	a := &app{globalSearchQuery: "news"}
	var configs []*model.Config
	for i := range 36 {
		cfg := performanceTestConfig(fmt.Sprintf("group-%02d", i), 40)
		cfg.Title = cfg.ID
		configs = append(configs, cfg)
	}
	a.setConfigs(configs)
	view := ui.NewTester(a.renderSearchPage, 850, 550)
	r, ok := view.Find("News Channel 0")
	if !ok {
		t.Fatal("first result missing")
	}
	view.Scroll(r.X+5, r.Y+5, 3700, 0)
	view.Frame()
	if !view.HasText("News Channel 18") {
		t.Fatal("fixture did not scroll horizontally")
	}
	a.globalSearchQuery = "channel"
	view.Frame()
	if view.HasText("News Channel 18") {
		t.Fatal("strip kept old offset")
	}
	view.Scroll(400, 240, 0, 3600)
	view.Frame()
	if r, ok := view.Find("group-00"); ok && r.Y >= 0 {
		t.Fatal("fixture did not scroll vertically")
	}
	a.globalSearchQuery = "news"
	view.Frame()
	if r, ok := view.Find("group-00"); !ok || r.Y < 0 || r.Y >= 550 {
		t.Fatal("groups kept old offset")
	}
}

func TestAgyInteractionLaneCLogoPicker(t *testing.T) {
	old := pickLogoFile
	t.Cleanup(func() { pickLogoFile = old })
	calls := 0
	pickLogoFile = func(mygo.OpenDialogOptions) ([]string, error) { calls++; return nil, nil }
	a := newApp()
	a.runChannelLogoImport(channelLogoImportScope{chName: "  ", noNameNotice: "name required"})
	if calls != 0 || len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Title != "name required" {
		t.Fatal("empty name did not stop before opening picker")
	}
	a.runChannelLogoImport(channelLogoImportScope{chName: "Station"})
	if calls != 1 {
		t.Fatalf("picker opened %d times", calls)
	}
}

func TestAgyInteractionLaneCDeepLinkRedraw(t *testing.T) {
	a := newApp()
	focused, redrawn, prefilled := false, false, false
	a.setWindowHooks(windowHooks{
		focusMain:     func() { focused = true },
		invalidateAll: func() { redrawn = focused && len(a.pendingToasts) > 0 },
		invalidateScope: func(s windowScope) {
			if s == (winScopeMain|winScopeSettings) && a.addModalOpen && a.formTitle == "station" && a.formURL == "https://example.test/list" {
				prefilled = true
			}
		},
	})
	a.handleDeepLink("aptv://unknown-action")
	if !redrawn {
		t.Fatal("parse error did not focus and repaint the notice")
	}
	a.handleDeepLink("aptv://add?title=station&url=https://example.test/list")
	if !prefilled {
		t.Fatal("completed form prefill did not repaint both windows")
	}
}
