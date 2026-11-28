package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"kankan/internal/dlna"
	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/preview"
)

func svgFillIcon(shapes string) *ui.SVG {
	return ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16" fill="currentColor">` + shapes + `</svg>`))
}

// App icons backed by Lobe MyGo's Lucide icon set (plus filled heart & IPv6 gradient badge).
var (
	iconSidebar      = lucide.PanelLeft()
	iconGlobe        = lucide.Globe()
	iconHeart        = svgFillIcon(`<path d="M8 13.8s-5.4-3.3-6.4-6.4C1 5.2 2.4 3 4.8 3c1.3 0 2.4.7 3.2 1.7C8.8 3.7 9.9 3 11.2 3c2.4 0 3.8 2.2 3.2 4.4-1 3.1-6.4 6.4-6.4 6.4z"/>`)
	iconHeartOutline = lucide.Heart()
	iconFolderGear   = lucide.FolderCog()
	iconSettings     = lucide.Settings()
	iconSearch       = lucide.Search()
	iconQuickPlay    = lucide.Tv()
	iconHelpCircle   = lucide.CircleHelp()
	iconChevronDown  = lucide.ChevronDown()
	iconRefresh      = lucide.RefreshCw()
	iconShare        = lucide.Share()
	iconDocSearch    = lucide.ScanSearch()
	iconLinkPlus     = lucide.Plus()
	iconClock        = lucide.Clock()
	iconFilm         = lucide.Film()
	iconFolder       = lucide.Folder()
	iconMedia        = lucide.Tv()
	iconPlaySolid    = lucide.Play()
	iconPauseSolid   = lucide.Pause()
	iconPrev         = lucide.SkipBack()
	iconNext         = lucide.SkipForward()
	iconVolume       = lucide.Volume2()
	iconMute         = lucide.VolumeX()
	iconPin          = lucide.Pin()
	iconInfo         = lucide.Info()
	iconEPG          = lucide.Calendar()
	iconRoutes       = lucide.Layers()
	iconCast         = lucide.Cast()
	iconPiP          = lucide.PictureInPicture()
	iconMore         = lucide.Ellipsis()
	iconDisk         = lucide.HardDrive()
	iconSliders      = lucide.Sliders()
	iconSubtitle     = lucide.Subtitles()
	iconFlask        = lucide.FlaskConical()
	iconListIcon     = lucide.List()
	ipv6BadgeSVG     = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="32" height="13" viewBox="0 0 32 13"><defs><linearGradient id="ipv6g" x1="0%" y1="100%" x2="100%" y2="0%"><stop offset="0%" stop-color="#2563eb"/><stop offset="28%" stop-color="#22d3ee"/><stop offset="56%" stop-color="#4ade80"/><stop offset="80%" stop-color="#facc15"/><stop offset="100%" stop-color="#f97316"/></linearGradient></defs><text x="0" y="10.5" font-family="sans-serif" font-size="10.5" font-weight="800" letter-spacing="0.3" fill="url(#ipv6g)">IPV6</text></svg>`))
)

func (a *app) renderTabBody(c *ui.Context) {
	switch a.activeTab {
	case "favorites":
		a.renderFavoritesPage(c)
	case "configs":
		a.renderConfigsPage(c)
	case "search":
		a.renderSearchPage(c)
	default:
		a.renderChannelsPage(c)
	}
}

func (a *app) renderEmptyCentered(c *ui.Context, body func()) {
	ui.Column(c).Grow(1).FillWidth().Center().Padding(24).Children(func() {
		ui.Column(c).Center().Gap(10).Margin(0, 0, 28, 0).Children(body)
	})
}

func itemSelectionID(ch model.Channel, isFavList bool) string {
	if isFavList {
		return ch.Key()
	}
	return ch.EntryID()
}

func findEntryIndex(items []model.Channel, entryID string, isFavList bool) int {
	if entryID == "" {
		return -1
	}
	for i, ch := range items {
		if itemSelectionID(ch, isFavList) == entryID {
			return i
		}
	}
	return -1
}

// renderChannelThumbnail renders FFmpeg preview, remote tvg-logo, built-in logo, or icon fallback.
func (a *app) renderChannelThumbnail(c *ui.Context, cfg *model.Config, ch model.Channel) {
	tk := lobeTokens(c)
	if a.isLiveUI() && !a.previewPaused {
		a.requestChannelPreviewAndLatency(cfg, ch, false)
	}
	// 1. FFmpeg live preview thumbnail if enabled & cached.
	if a.settings.showPreview && a.previewMgr != nil && (cfg == nil || !cfg.NoPreview) {
		cacheKey := a.channelProbeCacheKey(cfg, ch)
		if img, ok := a.previewMgr.GetThumbnail(cacheKey); ok {
			if bm := a.getThumbBitmap(cacheKey, img); bm != nil {
				ui.Image(c, bm).Fill().Fit(ui.Cover)
				return
			}
		}
	}
	// 2. Remote tvg-logo using the channel's effective HTTP route.
	if logoURL := strings.TrimSpace(ch[model.KeyTvgLogo]); a.isLiveUI() && (strings.HasPrefix(logoURL, "http://") || strings.HasPrefix(logoURL, "https://")) {
		if bm := a.getRemoteLogoBitmapWithContext(c, cfg, ch, logoURL); bm != nil {
			ui.Box(c).Fill().Center().Padding(10).Background(tk.FillQuaternary).Children(func() {
				ui.Image(c, bm).Fill().Fit(ui.Contain).Role(ui.RoleImage)
			})
			return
		}
	}
	// 3. Built-in channel logo library (respecting per-config HideBuiltinLogo).
	if bm := a.getLogoBitmapForConfig(cfg, ch.Name(), !tk.Dark); bm != nil {
		ui.Box(c).Fill().Center().Padding(10).Background(tk.FillQuaternary).Children(func() {
			ui.Image(c, bm).Fill().Fit(ui.Contain)
		})
		return
	}
	// 4. Clean subtle media icon fallback.
	ui.Box(c).Fill().Center().Background(tk.FillTertiary).Children(func() {
		ui.Icon(c, lucide.Tv()).FontSize(20).TextColor(tk.TextQuaternary)
	})
}

func (a *app) channelResolutionBadge(cfg *model.Config, ch model.Channel) string {
	if !a.settings.showResolution || ch == nil {
		return ""
	}
	if a.previewMgr != nil {
		if label, ok := a.previewMgr.GetResolution(a.channelProbeCacheKey(cfg, ch)); ok {
			if label = strings.TrimSpace(label); label != "" {
				return label
			}
		}
	}
	if dpi := strings.TrimSpace(ch["dpi"]); dpi != "" {
		return dpi
	}
	if hStr := strings.TrimSpace(ch["height"]); hStr != "" {
		if h, err := strconv.Atoi(hStr); err == nil && h > 0 {
			w := 0
			if wStr := strings.TrimSpace(ch["width"]); wStr != "" {
				if parsedW, wErr := strconv.Atoi(wStr); wErr == nil {
					w = parsedW
				} else {
					w = -1
				}
			}
			if label := preview.FormatResolutionLabel(w, h); label != "" {
				return label
			}
		}
	}
	return ""
}

func (a *app) renderResolutionBadge(c *ui.Context, cfg *model.Config, ch model.Channel, solid bool) {
	label := a.channelResolutionBadge(cfg, ch)
	if label == "" {
		return
	}
	variant := display.TagFilled
	if solid {
		variant = display.TagSolid
	}
	lobeTag(c, label, display.TagInfo, variant)
}

func (a *app) channelLatencyTagProps(cfg *model.Config, ch model.Channel) (string, display.TagColor, bool) {
	if !a.settings.showDelay || (cfg != nil && cfg.HideDelay) || a.previewMgr == nil {
		return "", "", false
	}
	entry, ok := a.previewMgr.GetLatency(a.channelProbeCacheKey(cfg, ch))
	if !ok || !entry.Reachable || entry.DelayMs <= 0 {
		return "", "", false
	}
	color := display.TagSuccess
	if entry.DelayMs > 800 {
		color = display.TagError
	} else if entry.DelayMs > 300 {
		color = display.TagWarning
	}
	return fmt.Sprintf("%d ms", entry.DelayMs), color, true
}

func (a *app) renderLatencyBadge(c *ui.Context, cfg *model.Config, ch model.Channel, absolute bool) {
	label, color, ok := a.channelLatencyTagProps(cfg, ch)
	if !ok {
		return
	}
	variant := display.TagFilled
	if absolute {
		variant = display.TagSolid
	}
	tag := display.Tag(c, label, display.TagProps{
		Color:   color,
		Variant: variant,
		Size:    theme.Small,
	})
	if absolute {
		tag.Absolute().Top(6).Right(6)
	}
}

func (a *app) renderCardTopRightBadges(c *ui.Context, cfg *model.Config, ch model.Channel) {
	res := a.channelResolutionBadge(cfg, ch)
	latLabel, latColor, hasLat := a.channelLatencyTagProps(cfg, ch)
	if res == "" && !hasLat {
		return
	}
	ui.Row(c).Absolute().Top(6).Right(6).AlignItems(ui.Center).Gap(4).Children(func() {
		if res != "" {
			lobeTag(c, res, display.TagInfo, display.TagSolid)
		}
		if hasLat {
			display.Tag(c, latLabel, display.TagProps{
				Color:   latColor,
				Variant: display.TagSolid,
				Size:    theme.Small,
			})
		}
	})
}

// renderChannelsPage renders real-APTV empty state, optional Recently Played strip,
// batch action bar, and virtualized Grid / 2-Column List / Compact views (group filtering lives in toolbar popover).
func (a *app) renderChannelsPage(c *ui.Context) {
	tk := lobeTokens(c)
	cfg := a.activeConfig()

	if cfg == nil {
		a.renderEmptyCentered(c, func() {
			ui.Text(c, "请先添加并应用一个配置").FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
			kc := c.Key("empty-how-to-start")
			helpBtn := action.StyleButton(kc, ui.ButtonBase(kc), "", action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Label("如何开始?")
			helpBtn.Children(func() {
				ui.Icon(c, lucide.CircleHelp()).FontSize(14).TextColor(tk.Info)
				ui.Text(c, "如何开始?").TextColor(tk.Info).SingleLine()
			})
			if helpBtn.Clicked() {
				a.guideModalTitle = "如何开始?"
				a.guideModalOpen = true
			}
		})
		return
	}

	// Ensure selectedFilter remains valid against non-banned categories.
	opts := a.filterOptionsForActive()
	validFilter := false
	for _, opt := range opts {
		if opt.value == a.selectedFilter {
			validFilter = true
			break
		}
	}
	if !validFilter {
		a.selectedFilter = ""
	}

	// Optional Recently Played horizontal bar (configured under 通用 -> 标签栏).
	if a.settings.showRecently && len(a.recentPlayed) > 0 {
		visibleRecent := a.recentPlayed
		if a.settings.recentlyMax > 0 {
			if limit := max(1, int(a.settings.recentlyMax)); len(visibleRecent) > limit {
				visibleRecent = visibleRecent[:limit]
			}
		}
		ui.Row(c.Key("recent-strip-bar")).FillWidth().Shrink(0).Padding(8, 16).AlignItems(ui.Center).Gap(8).
			Background(tk.BgContainer).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(5).Shrink(0).Children(func() {
				ui.Icon(c, lucide.Clock()).FontSize(13).TextColor(tk.TextTertiary)
				ui.Text(c, i18n.T(a.settings.language, "最近播放")).FontSize(12).FontWeight(500).TextColor(tk.TextSecondary).SingleLine()
			})
			ui.ScrollHorizontal(c.Key("recent-strip-scroll")).Grow(1).Children(func() {
				ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
					recentChs := make([]model.Channel, len(visibleRecent))
					recentCfgIDs := make([]string, len(visibleRecent))
					for i, r := range visibleRecent {
						recentChs[i] = r.Channel
						recentCfgIDs[i] = r.ConfigID
					}
					for i, rec := range visibleRecent {
						if action.Button(c.Key("recent-btn-"+rec.Key), rec.Channel.Name(), action.ButtonProps{
							Variant: action.Filled,
							Size:    theme.Small,
						}).Clicked() {
							a.openChannelInPlayerWithPlaylistConfigIDs(rec.ConfigID, rec.Channel, recentChs, recentCfgIDs, i)
						}
					}
				})
			})
			if action.Button(c.Key("recent-clear-btn"), "清空", action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Clicked() {
				if a.store != nil {
					if err := a.store.ClearRecentlyPlayed(); err != nil {
						a.setNotice("清空最近播放失败："+err.Error(), true)
						return
					}
				}
				a.recentPlayed = nil
				a.setNotice("已清空最近播放记录", false)
			}
		})
		layout.Divider(c, layout.DividerProps{})
	}

	banned := make(map[string]bool, len(cfg.BanCategoryList))
	for _, b := range cfg.BanCategoryList {
		banned[b] = true
	}

	q := strings.TrimSpace(strings.ToLower(a.searchQuery))
	var items []model.Channel
	for _, ch := range cfg.Channels {
		if banned[ch.Group()] {
			continue
		}
		if a.selectedFilter != "" && ch.Group() != a.selectedFilter {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(ch.Name()), q) && !strings.Contains(strings.ToLower(ch.Group()), q) {
			continue
		}
		items = append(items, ch)
	}

	// The batch actions take the selected channels that are listed right now. A search, the
	// category filter and banned categories hide channels, and a hidden channel stays untouched
	// even when it is selected: the badge, 导出 M3U, 删除选中 and 移动分组 all go by this one list.
	var selectedChs []model.Channel
	if a.batchSelectMode {
		for _, ch := range items {
			if a.batchSelected[ch.EntryID()] {
				selectedChs = append(selectedChs, ch)
			}
		}
	}

	// Batch selection action bar when active.
	if a.batchSelectMode {
		selectedCount := len(selectedChs)
		ui.Row(c.Key("home-batch-bar")).FillWidth().Shrink(0).Wrap().Padding(8, 16).AlignItems(ui.Center).Gap(8).
			Background(tk.BgContainer).Children(func() {
			ui.Text(c, fmt.Sprintf("已选 %d / %d 个频道", selectedCount, len(items))).FontSize(12.5).FontWeight(500).TextColor(tk.Text).SingleLine().Grow(1)
			if action.Button(c.Key("batch-sel-all"), "全选当前", action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}).Clicked() {
				if a.batchSelected == nil {
					a.batchSelected = make(map[string]bool)
				}
				for _, ch := range items {
					a.batchSelected[ch.EntryID()] = true
				}
			}
			if action.Button(c.Key("batch-export"), "导出 M3U", action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(selectedCount == 0).Clicked() {
				a.exportSelectedChannelsM3UAsync(cfg, selectedChs)
			}
			if isConfigWritable(cfg) {
				if action.Button(c.Key("batch-move"), "移动分组...", action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Disabled(selectedCount == 0).Clicked() {
					a.batchMoveGroup = ""
					a.batchMoveModalOpen = true
				}
				if action.Button(c.Key("batch-delete"), "删除选中", action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Disabled(selectedCount == 0).TextColor(tk.Error).Clicked() {
					ids := make(map[string]bool, selectedCount)
					for _, ch := range selectedChs {
						ids[ch.EntryID()] = true
					}
					if err := a.batchDeleteChannelsFromConfig(cfg.ID, ids); err != nil {
						a.setNotice(err.Error(), true)
					} else {
						clear(a.batchSelected)
					}
				}
			}
			if action.Button(c.Key("batch-exit"), "完成", action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).Clicked() {
				a.batchSelectMode = false
				clear(a.batchSelected)
			}
		})
		layout.Divider(c, layout.DividerProps{})
	}

	// Batch Move Group Modal.
	lobeModal(c.Key("modal-batch-move"), &a.batchMoveModalOpen, func() {
		ui.Column(c).Width(360).Gap(12).Children(func() {
			lobeModalHeader(c, "批量移动分组", false, "batch-move-cancel", "取消", func() {
				a.batchMoveModalOpen = false
			})
			ui.Field(c.Key("f-batch-move-grp"), "目标分组名称", func() {
				lobeInput(c.Key("batch-move-input"), &a.batchMoveGroup, "例如：央视频道", false, false)
			})
			ui.Row(c).Justify(ui.End).Gap(8).Children(func() {
				// 移动分组... opens the modal for a listed selection, which a refresh can empty before
				// 移动 is pressed. Nothing listed is selected then, so nothing may move.
				moveBtn := action.Button(c.Key("batch-move-ok"), "移动", action.ButtonProps{
					Variant: action.Primary,
				}).Disabled(len(selectedChs) == 0)
				if moveBtn.Clicked() {
					// The listed selection only, the channels 删除选中 acts on.
					ids := make(map[string]bool, len(selectedChs))
					for _, ch := range selectedChs {
						ids[ch.EntryID()] = true
					}
					if err := a.batchMoveChannelsGroup(cfg.ID, ids, a.batchMoveGroup); err != nil {
						a.setNotice(err.Error(), true)
					} else {
						a.batchMoveModalOpen = false
						clear(a.batchSelected)
					}
				}
			})
		})
	})

	if len(items) == 0 {
		syncBatchSession(c, a.batchSelectMode)
		if !a.batchSelectMode {
			clearChannelGridSelections(&a.homeGridState, &a.homeListGridState, &a.homeSimpleGridState)
		}
		a.homeSelectedID = ""
		msg := "暂无匹配频道"
		if len(cfg.Channels) == 0 {
			msg = "当前配置暂无频道"
		} else if a.selectedFilter != "" && q == "" {
			msg = "当前分类暂无频道"
		}
		a.renderEmptyCentered(c, func() {
			ui.Text(c, msg).FontSize(14.5).FontWeight(600).TextColor(tk.TextHeading)
			if len(cfg.Channels) == 0 && isConfigWritable(cfg) {
				ui.Row(c).Gap(8).Margin(4, 0, 0, 0).Children(func() {
					if action.Button(c.Key("empty-add-ch"), "添加单个频道", action.ButtonProps{
						Variant: action.Primary,
						Size:    theme.Small,
					}).Clicked() {
						a.openAddChannelModalTab(cfg.ID, 0)
					}
					if action.Button(c.Key("empty-add-multi"), "添加多个频道", action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Clicked() {
						a.openAddChannelModalTab(cfg.ID, 1)
					}
					if action.Button(c.Key("empty-add-fusion"), "添加融合频道", action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Clicked() {
						a.openAddChannelModalTab(cfg.ID, 2)
					}
				})
			}
		})
		return
	}

	a.renderChannelsByStyle(c, cfg.ID, items, "home", &a.homeGridState, &a.homeListGridState, &a.homeSimpleGridState, &a.homeSelectedID, false,
		isConfigWritable(cfg) && strings.TrimSpace(a.searchQuery) == "" && a.selectedFilter == "")
}

func (a *app) renderFavoritesPage(c *ui.Context) {
	tk := lobeTokens(c)
	if len(a.favorites) == 0 {
		if a.batchSelectMode {
			a.batchSelectMode = false
			clear(a.batchSelected)
		}
		clearChannelGridSelections(&a.favGridState, &a.favListGridState, &a.favSimpleGridState)
		syncBatchSession(c, a.batchSelectMode)
		a.favSelectedID = ""
		a.renderEmptyCentered(c, func() {
			ui.Text(c, "右键频道可收藏").FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
		})
		return
	}

	q := strings.TrimSpace(strings.ToLower(a.favSearchQuery))
	items := make([]model.Channel, 0, len(a.favorites))
	for _, fav := range a.favorites {
		ch := fav.Channel
		if q != "" && !strings.Contains(strings.ToLower(ch.Name()), q) && !strings.Contains(strings.ToLower(ch.Group()), q) {
			continue
		}
		items = append(items, ch)
	}

	// Batch selection action bar when active on Favorites (no 移动分组 since favorites span configs).
	var selectedFavs []model.Channel
	if a.batchSelectMode {
		for _, ch := range items {
			if a.batchSelected[ch.Key()] {
				selectedFavs = append(selectedFavs, ch)
			}
		}
		selectedCount := len(selectedFavs)
		ui.Row(c.Key("fav-batch-bar")).FillWidth().Shrink(0).Padding(8, 16).AlignItems(ui.Center).Gap(8).
			Background(tk.BgContainer).Children(func() {
			ui.Text(c, fmt.Sprintf("已选 %d / %d 个频道", selectedCount, len(items))).FontSize(12.5).FontWeight(500).TextColor(tk.Text).Grow(1)
			if action.Button(c.Key("fav-batch-sel-all"), "全选当前", action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}).Clicked() {
				if a.batchSelected == nil {
					a.batchSelected = make(map[string]bool)
				}
				for _, ch := range items {
					a.batchSelected[ch.Key()] = true
				}
			}
			if action.Button(c.Key("fav-batch-delete"), "删除选中", action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(selectedCount == 0).TextColor(tk.Error).Clicked() {
				keys := make([]string, len(selectedFavs))
				for i, ch := range selectedFavs {
					keys[i] = ch.Key()
				}
				_ = a.batchDeleteFavorites(keys)
			}
			if action.Button(c.Key("fav-batch-exit"), "完成", action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).Clicked() {
				a.batchSelectMode = false
				clear(a.batchSelected)
			}
		})
		layout.Divider(c, layout.DividerProps{})
	}

	if len(items) == 0 {
		syncBatchSession(c, a.batchSelectMode)
		if !a.batchSelectMode {
			clearChannelGridSelections(&a.favGridState, &a.favListGridState, &a.favSimpleGridState)
		}
		a.favSelectedID = ""
		a.renderEmptyCentered(c, func() {
			ui.Text(c, "暂无匹配的收藏频道").FontSize(14).TextColor(tk.TextDescription)
		})
		return
	}

	a.renderChannelsByStyle(c, "", items, "fav", &a.favGridState, &a.favListGridState, &a.favSimpleGridState, &a.favSelectedID, true,
		strings.TrimSpace(a.favSearchQuery) == "")
}

func (a *app) renderChannelsByStyle(
	c *ui.Context,
	cfgID string,
	items []model.Channel,
	prefix string,
	cardGS *ui.GridState,
	listGS *ui.GridState,
	simpleGS *ui.GridState,
	selectedID *string,
	isFavList bool,
	allowReorder bool,
) {
	switch a.settings.listStyle {
	case "单列表", "列表":
		a.renderChannelTwoColListView(c, cfgID, items, prefix, listGS, selectedID, isFavList, allowReorder)
	case "简洁":
		a.renderChannelSimpleGridView(c, cfgID, items, prefix, simpleGS, selectedID, isFavList, allowReorder)
	default:
		a.renderChannelCardGridView(c, cfgID, items, prefix, cardGS, selectedID, isFavList, allowReorder)
	}
}

func (a *app) openChannelForDLNACast(cfgID string, ch model.Channel, items []model.Channel, idx int) {
	castCh := ch
	if a.settings.defaultPlayer == "IINA" && ch != nil && strings.TrimSpace(ch[model.KeyForceBuiltinPlayer]) != "1" {
		castCh = ch.Clone()
		castCh[model.KeyForceBuiltinPlayer] = "1"
	}
	a.openChannelInPlayerFromConfig(cfgID, castCh, items, idx)
	if a.dlnaCtrl != nil && a.player.dlnaStatus.State != dlna.CastStopping {
		a.player.dlnaStatus = a.dlnaCtrl.Status()
	}
	a.startDLNADiscoveryAsync()
	if a.hasPlayerCompanionWindows() {
		a.openPlayerCastWindow()
	} else {
		a.player.dlnaModalOpen = true
	}
}

func (a *app) buildChannelMenu(m *ui.Menu, cfgID string, ch model.Channel, items []model.Channel, idx int, isFavList bool) {
	cfg := a.findConfigByID(cfgID)
	isFav := a.isChannelFavorited(cfg, ch)
	if m.Item("播放").Chosen() {
		a.openChannelInPlayerFromConfig(cfgID, ch, items, idx)
	}
	if m.Item("查看详情").Chosen() {
		a.openChannelDetailModal(cfgID, ch)
	}
	if m.Item("编辑频道").Chosen() {
		a.openEditChannelModal(cfgID, ch, isFavList)
	}
	if a.activeTab != "search" {
		batchLbl := "进入批量模式"
		if a.batchSelectMode {
			batchLbl = "退出批量模式"
		}
		if m.Item(batchLbl).Chosen() {
			a.batchSelectMode = !a.batchSelectMode
			clear(a.batchSelected)
		}
	}
	m.Separator()
	if m.Item("用 IINA 打开").Chosen() {
		a.launchChannelInExternal(cfgID, ch, player.ExternalIINA)
	}
	if m.Item("用 VLC 打开").Chosen() {
		a.launchChannelInExternal(cfgID, ch, player.ExternalVLC)
	}
	if m.Item("投电视").Chosen() {
		a.openChannelForDLNACast(cfgID, ch, items, idx)
	}
	m.Separator()
	favLabel := "收藏"
	if isFav {
		favLabel = "取消收藏"
	}
	if m.Item(favLabel).Chosen() {
		_ = a.toggleFavoriteFromConfig(cfg, ch)
	}
	if isFavList {
		favSearching := strings.TrimSpace(a.favSearchQuery) != ""
		favIdx := slices.IndexFunc(a.favorites, func(f model.Favorite) bool { return f.Key == ch.Key() })
		if m.Item("上移").Disabled(favSearching || favIdx <= 0).Chosen() {
			a.moveFavoriteOrder(ch.Key(), -1)
		}
		if m.Item("下移").Disabled(favSearching || favIdx < 0 || favIdx >= len(a.favorites)-1).Chosen() {
			a.moveFavoriteOrder(ch.Key(), 1)
		}
	} else if a.activeTab != "search" && isConfigWritable(cfg) &&
		strings.TrimSpace(a.searchQuery) == "" && a.selectedFilter == "" {
		if entryID := strings.TrimSpace(ch[model.KeyEntryID]); entryID != "" {
			chIdx := slices.IndexFunc(cfg.Channels, func(x model.Channel) bool { return x.EntryID() == entryID })
			if m.Item("上移").Disabled(channelMoveTarget(cfg, chIdx, -1) < 0).Chosen() {
				if err := a.moveChannelOrderInConfig(cfg.ID, entryID, -1); err != nil {
					a.setNotice("调整频道顺序失败："+err.Error(), true)
				}
			}
			if m.Item("下移").Disabled(channelMoveTarget(cfg, chIdx, 1) < 0).Chosen() {
				if err := a.moveChannelOrderInConfig(cfg.ID, entryID, 1); err != nil {
					a.setNotice("调整频道顺序失败："+err.Error(), true)
				}
			}
		}
	}
	if m.Item("刷新预览").Chosen() {
		a.requestChannelPreviewAndLatency(cfg, ch, true)
		a.setInfoNotice("正在刷新「" + ch.Name() + "」预览图与延迟...")
	}
	if m.Item("拷贝链接").Chosen() {
		mygo.Clipboard.WriteText(ch.URL())
		a.setNotice("已拷贝频道链接", false)
	}
	if !isFavList {
		if isConfigWritable(cfg) {
			m.Separator()
			if m.Item("删除频道").Chosen() {
				a.channelMenuOpenKey = ""
				if err := a.deleteChannelFromConfig(cfgID, ch.EntryID()); err != nil {
					a.setNotice("删除频道失败："+err.Error(), true)
				}
			}
		}
	}
}

func (a *app) renderChannelActionMenuButton(c *ui.Context, key, cfgID string, ch model.Channel, items []model.Channel, idx int, isFavList bool) {
	menuOpen := a.channelMenuOpenKey == key
	btn := action.ActionIcon(c.Key(key), lucide.Ellipsis(), action.ActionIconProps{
		Variant:   action.ActionIconBorderless,
		BlockSize: 22,
		GlyphSize: 13,
		Active:    menuOpen,
		Title:     "更多操作：" + ch.Name(),
	}).Shrink(0)
	if btn.Shortcut(0, ui.KeyEnter) || btn.Shortcut(0, ui.KeySpace) || btn.Shortcut(0, ui.KeyDown) {
		menuOpen = true
	}
	btn.PopoverMenuButton(func(m *ui.Menu) {
		a.buildChannelMenu(m, cfgID, ch, items, idx, isFavList)
	}, ui.PopoverMenuButtonOptions{
		At:   ui.AnchorBottomEnd,
		Self: ui.AnchorTopEnd,
		Open: &menuOpen,
	})
	if menuOpen {
		a.channelMenuOpenKey = key
	} else if a.channelMenuOpenKey == key {
		a.channelMenuOpenKey = ""
	}
}

// renderChannelCardGridView renders the APTV 宫格 layout (16:9 thumbnail + corner channel number/group/latency + clean title).
func (a *app) renderChannelCardGridView(c *ui.Context, cfgID string, items []model.Channel, prefix string, gs *ui.GridState, selectedID *string, isFavList, allowReorder bool) {
	tk := lobeTokens(c)
	cfg := a.findConfigByID(cfgID)
	showGroup := a.settings.showGroup && (cfg == nil || !cfg.HideGroup())
	selIdx := findEntryIndex(items, *selectedID, isFavList)
	if selIdx < 0 {
		*selectedID = ""
	}

	batchMode := a.batchSelectMode
	pivot := prepareChannelGridBatchPivot(c, "batch-pivot:"+prefix, gs, batchMode)
	itemIDs := channelSelectionIDs(items, isFavList)
	dragGuard := dragOrderGuardState(c, "drag-guard:"+prefix+":card")
	dragGuard.setRendered(itemIDs)

	gs.Key = func(i int) any { return prefix + ":" + itemSelectionID(items[i], isFavList) }
	gs.Label = func(i int) string { return items[i].Name() }
	gs.Selected = &selIdx
	sel := a.beginChannelGridSelection(gs, items, isFavList, batchMode)
	if allowReorder {
		gs.Reorder = func(from []int, to int) {
			if !dragGuard.acceptDrop(itemIDs) {
				return
			}
			a.reorderListedItems(cfgID, items, isFavList, from, to)
		}
	} else {
		gs.Reorder = nil
	}

	gv := ui.GridView(c.Key(prefix+"-gridview"), gs, len(items), 208, 162, func(i int) {
		ch := items[i]
		eid := itemSelectionID(ch, isFavList)
		isFav := a.isChannelFavorited(a.findConfigByID(cfgID), ch)
		subCount := ch.SubChannelCount()

		card := layout.Block(c, layout.BlockProps{
			Variant: layout.BlockOutlined,
		}).Fill().Radius(tk.BorderRadiusLG).Padding(6).Gap(6)
		if batchMode && a.batchSelected[eid] {
			card.Border(1.5, tk.Primary)
		}
		card.ContextMenu(func(m *ui.Menu) {
			a.buildChannelMenu(m, cfgID, ch, items, i, isFavList)
		})
		card.Children(func() {
			playBtn := ui.ButtonBase(c.Key(prefix + "-play-" + eid)).
				FillWidth().Grow(1).Padding(0).Radius(tk.BorderRadiusSM).Clip().
				Cursor(ui.CursorPointer).Label("播放 " + ch.Name())
			if playBtn.Hovered() {
				playBtn.Border(1, tk.Border)
			} else {
				playBtn.Border(1, tk.BorderSecondary)
			}
			playBtn.Children(func() {
				ui.Box(c).Fill().Children(func() {
					a.renderChannelThumbnail(c, cfg, ch)
					// Top-right: resolution + latency badges.
					a.renderCardTopRightBadges(c, cfg, ch)
					// Bottom-left: 3-digit channel number + optional IPv6 badge (matches real APTV).
					ui.Row(c).Absolute().Bottom(6).Left(6).AlignItems(ui.Center).Gap(4).Children(func() {
						ui.Box(c).Padding(1, 5).Radius(tk.BorderRadiusXS).
							Background(ui.Hex("#000000").Alpha(0.58)).Children(func() {
							ui.Text(c, fmt.Sprintf("%03d", i+1)).FontSize(10).Font("monospace").FontWeight(600).TextColor(ui.Hex("#FFFFFF")).SingleLine()
						})
						if a.settings.showIPv6Icon && ch.IsIPv6() {
							ui.Image(c, ipv6BadgeSVG).Size(28, 11).Background(ui.Transparent).Fit(ui.Contain)
						}
					})
					// Bottom-right: group pill and route badge.
					if showGroup || subCount > 0 {
						ui.Row(c).Absolute().Bottom(6).Right(6).AlignItems(ui.Center).Gap(4).Children(func() {
							if showGroup {
								ui.Box(c).MaxWidth(96).Clip().Padding(1, 6).Radius(tk.BorderRadiusXS).
									Background(tk.BgElevated.Alpha(0.88)).Border(1, tk.BorderSecondary).Children(func() {
									ui.Text(c, ch.Group()).FontSize(10).FontWeight(500).TextColor(tk.Text).SingleLine()
								})
							}
							if subCount > 0 {
								lobeTag(c, fmt.Sprintf("%d 线路", subCount+1), display.TagInfo, display.TagSolid)
							}
						})
					}
				})
			})
			if playBtn.Clicked() || playBtn.Shortcut(0, ui.KeyEnter) || playBtn.Shortcut(0, ui.KeySpace) {
				if batchMode {
					mods := playBtn.ClickModifiers()
					if mods == 0 {
						mods = c.Modifiers()
					}
					a.handleChannelBatchClick(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, mods)
				} else {
					*selectedID = eid
					a.openChannelInPlayerFromConfig(cfgID, ch, items, i)
				}
			}

			ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(0, 2).Gap(5).Shrink(0).Children(func() {
				if batchMode {
					checked := a.batchSelected[eid]
					cb := choice.Checkbox(c.Key(prefix+"-bsel-"+eid), &checked, "", choice.CheckboxProps{Size: 15}).
						Label("勾选 " + ch.Name())
					if cb.Changed() {
						mods := cb.ClickModifiers()
						if mods == 0 {
							mods = c.Modifiers()
						}
						a.handleChannelBatchCheckbox(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, checked, mods)
					}
				}
				ui.Text(c, ch.Name()).FontSize(13).FontWeight(500).TextColor(tk.Text).SingleLine().Grow(1)
				if isFav {
					ui.Icon(c, iconHeart).FontSize(12).TextColor(tk.Error)
				}
				a.renderChannelActionMenuButton(c, prefix+"-menu-"+eid, cfgID, ch, items, i, isFavList)
			})
		})
	}).Grow(1).FillWidth().Padding(14, 18, 20, 18)
	gv.ObserveInput(dragGuard.observe)

	if batchMode && sel != nil && gv.Shortcut(ui.Cmd, ui.KeyA) {
		channelGridSelectAll(sel, gs, len(items))
	}
	if gv.Changed() {
		if selIdx >= 0 && selIdx < len(items) {
			*selectedID = itemSelectionID(items[selIdx], isFavList)
		} else {
			*selectedID = ""
		}
		a.syncChannelBatchGridChange(c, sel, gs, pivot, items, isFavList, selIdx, batchMode)
	}
	if gv.Submitted() && selIdx >= 0 && selIdx < len(items) {
		if batchMode {
			eid := itemSelectionID(items[selIdx], isFavList)
			a.toggleChannelGridSelection(sel, gs, selIdx, eid)
			if pivot != nil {
				pivot.anchorID = eid
			}
		} else {
			a.openChannelInPlayerFromConfig(cfgID, items[selIdx], items, selIdx)
		}
	}
	if a.batchSelectMode {
		a.applyChannelGridSelection(sel, gs, items, isFavList)
	}
}

// renderChannelTwoColListView renders real APTV's 单列表 (2-column wide horizontal cards, thumbnail left,
// clean title + badges right, zero raw URL clutter, click card to play).
func (a *app) renderChannelTwoColListView(c *ui.Context, cfgID string, items []model.Channel, prefix string, gs *ui.GridState, selectedID *string, isFavList, allowReorder bool) {
	tk := lobeTokens(c)
	cfg := a.findConfigByID(cfgID)
	showGroup := a.settings.showGroup && (cfg == nil || !cfg.HideGroup())
	selIdx := findEntryIndex(items, *selectedID, isFavList)
	if selIdx < 0 {
		*selectedID = ""
	}
	batchMode := a.batchSelectMode
	pivot := prepareChannelGridBatchPivot(c, "batch-pivot:"+prefix, gs, batchMode)
	itemIDs := channelSelectionIDs(items, isFavList)
	dragGuard := dragOrderGuardState(c, "drag-guard:"+prefix+":list")
	dragGuard.setRendered(itemIDs)

	gs.Key = func(i int) any { return prefix + ":l:" + itemSelectionID(items[i], isFavList) }
	gs.Label = func(i int) string { return items[i].Name() }
	gs.Selected = &selIdx
	sel := a.beginChannelGridSelection(gs, items, isFavList, batchMode)
	if allowReorder {
		gs.Reorder = func(from []int, to int) {
			if !dragGuard.acceptDrop(itemIDs) {
				return
			}
			a.reorderListedItems(cfgID, items, isFavList, from, to)
		}
	} else {
		gs.Reorder = nil
	}

	gv := ui.GridView(c.Key(prefix+"-listview"), gs, len(items), 340, 74, func(i int) {
		ch := items[i]
		eid := itemSelectionID(ch, isFavList)
		isFav := a.isChannelFavorited(a.findConfigByID(cfgID), ch)

		card := ui.Row(c).Fill().Padding(8, 10).AlignItems(ui.Center).Gap(10).
			Radius(tk.BorderRadiusLG).Background(tk.BgContainer).Border(1, tk.BorderSecondary)
		if batchMode && a.batchSelected[eid] {
			card.Background(tk.InfoFillTertiary).Border(1.5, tk.Primary)
		}
		card.ContextMenu(func(m *ui.Menu) {
			a.buildChannelMenu(m, cfgID, ch, items, i, isFavList)
		})
		card.Children(func() {
			if batchMode {
				checked := a.batchSelected[eid]
				cb := choice.Checkbox(c.Key(prefix+"-lbsel-"+eid), &checked, "", choice.CheckboxProps{Size: 15}).
					Label("勾选 " + ch.Name())
				if cb.Changed() {
					mods := cb.ClickModifiers()
					if mods == 0 {
						mods = c.Modifiers()
					}
					a.handleChannelBatchCheckbox(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, checked, mods)
				}
			}
			playArea := ui.ButtonBase(c.Key(prefix + "-list-play-" + eid)).Row().Grow(1).MinWidth(0).
				AlignItems(ui.Center).Justify(ui.Start).Gap(10).Padding(0).Cursor(ui.CursorPointer).Label("播放 " + ch.Name())
			playArea.Children(func() {
				ui.Box(c).Size(94, 54).Radius(tk.BorderRadiusSM).Clip().Shrink(0).
					Background(tk.FillTertiary).Border(1, tk.BorderSecondary).Children(func() {
					a.renderChannelThumbnail(c, cfg, ch)
				})
				ui.Column(c).Grow(1).MinWidth(0).Gap(5).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Text(c, ch.Name()).FontSize(13.5).FontWeight(600).TextColor(tk.Text).SingleLine().Grow(1)
						if isFav {
							ui.Icon(c, iconHeart).FontSize(12).TextColor(tk.Error)
						}
					})
					ui.Row(c).AlignItems(ui.Center).Gap(5).Clip().Children(func() {
						ui.Text(c, fmt.Sprintf("%03d", i+1)).FontSize(10.5).Font("monospace").TextColor(tk.TextDescription).SingleLine()
						if showGroup {
							lobeTag(c, ch.Group(), "", display.TagFilled)
						}
						if a.settings.showIPv6Icon && ch.IsIPv6() {
							lobeTag(c, "IPv6", display.TagBlue, display.TagFilled)
						}
						a.renderResolutionBadge(c, cfg, ch, false)
						a.renderLatencyBadge(c, cfg, ch, false)
						if ch.SubChannelCount() > 0 {
							lobeTag(c, fmt.Sprintf("%d 线路", ch.SubChannelCount()+1), display.TagInfo, display.TagFilled)
						}
					})
				})
			})
			if playArea.Clicked() || playArea.Shortcut(0, ui.KeyEnter) || playArea.Shortcut(0, ui.KeySpace) {
				if batchMode {
					mods := playArea.ClickModifiers()
					if mods == 0 {
						mods = c.Modifiers()
					}
					a.handleChannelBatchClick(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, mods)
				} else {
					*selectedID = eid
					a.openChannelInPlayerFromConfig(cfgID, ch, items, i)
				}
			}
			a.renderChannelActionMenuButton(c, prefix+"-list-menu-"+eid, cfgID, ch, items, i, isFavList)
		})
	}).Grow(1).FillWidth().Padding(14, 18, 20, 18)
	gv.ObserveInput(dragGuard.observe)

	if batchMode && sel != nil && gv.Shortcut(ui.Cmd, ui.KeyA) {
		channelGridSelectAll(sel, gs, len(items))
	}
	if gv.Changed() {
		if selIdx >= 0 && selIdx < len(items) {
			*selectedID = itemSelectionID(items[selIdx], isFavList)
		} else {
			*selectedID = ""
		}
		a.syncChannelBatchGridChange(c, sel, gs, pivot, items, isFavList, selIdx, batchMode)
	}
	if gv.Submitted() && selIdx >= 0 && selIdx < len(items) {
		if batchMode {
			eid := itemSelectionID(items[selIdx], isFavList)
			a.toggleChannelGridSelection(sel, gs, selIdx, eid)
			if pivot != nil {
				pivot.anchorID = eid
			}
		} else {
			a.openChannelInPlayerFromConfig(cfgID, items[selIdx], items, selIdx)
		}
	}
	if a.batchSelectMode {
		a.applyChannelGridSelection(sel, gs, items, isFavList)
	}
}

func (a *app) renderChannelSimpleGridView(c *ui.Context, cfgID string, items []model.Channel, prefix string, gs *ui.GridState, selectedID *string, isFavList, allowReorder bool) {
	tk := lobeTokens(c)
	cfg := a.findConfigByID(cfgID)
	showGroup := a.settings.showGroup && (cfg == nil || !cfg.HideGroup())
	selIdx := findEntryIndex(items, *selectedID, isFavList)
	if selIdx < 0 {
		*selectedID = ""
	}
	batchMode := a.batchSelectMode
	pivot := prepareChannelGridBatchPivot(c, "batch-pivot:"+prefix, gs, batchMode)
	itemIDs := channelSelectionIDs(items, isFavList)
	dragGuard := dragOrderGuardState(c, "drag-guard:"+prefix+":simple")
	dragGuard.setRendered(itemIDs)

	gs.Key = func(i int) any { return prefix + ":s:" + itemSelectionID(items[i], isFavList) }
	gs.Label = func(i int) string { return items[i].Name() }
	gs.Selected = &selIdx
	sel := a.beginChannelGridSelection(gs, items, isFavList, batchMode)
	if allowReorder {
		gs.Reorder = func(from []int, to int) {
			if !dragGuard.acceptDrop(itemIDs) {
				return
			}
			a.reorderListedItems(cfgID, items, isFavList, from, to)
		}
	} else {
		gs.Reorder = nil
	}

	gv := ui.GridView(c.Key(prefix+"-simpleview"), gs, len(items), 236, 46, func(i int) {
		ch := items[i]
		eid := itemSelectionID(ch, isFavList)
		isFav := a.isChannelFavorited(a.findConfigByID(cfgID), ch)
		row := ui.Row(c).Fill().Padding(0, 8, 0, 10).AlignItems(ui.Center).Gap(6).
			Radius(tk.BorderRadius).Background(tk.BgContainer).Border(1, tk.BorderSecondary)
		if batchMode && a.batchSelected[eid] {
			row.Background(tk.InfoFillTertiary).Border(1.5, tk.Primary)
		}
		row.ContextMenu(func(m *ui.Menu) {
			a.buildChannelMenu(m, cfgID, ch, items, i, isFavList)
		})
		row.Children(func() {
			if batchMode {
				checked := a.batchSelected[eid]
				cb := choice.Checkbox(c.Key(prefix+"-sbsel-"+eid), &checked, "", choice.CheckboxProps{Size: 15}).
					Label("勾选 " + ch.Name())
				if cb.Changed() {
					mods := cb.ClickModifiers()
					if mods == 0 {
						mods = c.Modifiers()
					}
					a.handleChannelBatchCheckbox(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, checked, mods)
				}
			}
			playBtn := ui.ButtonBase(c.Key(prefix+"-s-play-"+eid)).Row().
				Grow(1).MinWidth(0).AlignItems(ui.Center).Justify(ui.Start).Gap(6).
				Padding(4, 2).Cursor(ui.CursorPointer).Label("播放 " + ch.Name())
			playBtn.Children(func() {
				ui.Text(c, ch.Name()).FontSize(13).FontWeight(500).TextColor(tk.Text).SingleLine().Grow(1)
				if showGroup {
					ui.Text(c, ch.Group()).FontSize(11).TextColor(tk.TextDescription).SingleLine()
				}
				if a.settings.showIPv6Icon && ch.IsIPv6() {
					lobeTag(c, "IPv6", display.TagBlue, display.TagFilled)
				}
				a.renderResolutionBadge(c, cfg, ch, false)
				a.renderLatencyBadge(c, cfg, ch, false)
				if isFav {
					ui.Icon(c, iconHeart).FontSize(12).TextColor(tk.Error)
				}
			})
			if playBtn.Clicked() || playBtn.Shortcut(0, ui.KeyEnter) || playBtn.Shortcut(0, ui.KeySpace) {
				if batchMode {
					mods := playBtn.ClickModifiers()
					if mods == 0 {
						mods = c.Modifiers()
					}
					a.handleChannelBatchClick(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, mods)
				} else {
					*selectedID = eid
					a.openChannelInPlayerFromConfig(cfgID, ch, items, i)
				}
			}
			a.renderChannelActionMenuButton(c, prefix+"-s-menu-"+eid, cfgID, ch, items, i, isFavList)
		})
	}).Grow(1).FillWidth().Padding(14, 18, 20, 18)
	gv.ObserveInput(dragGuard.observe)

	if batchMode && sel != nil && gv.Shortcut(ui.Cmd, ui.KeyA) {
		channelGridSelectAll(sel, gs, len(items))
	}
	if gv.Changed() {
		if selIdx >= 0 && selIdx < len(items) {
			*selectedID = itemSelectionID(items[selIdx], isFavList)
		} else {
			*selectedID = ""
		}
		a.syncChannelBatchGridChange(c, sel, gs, pivot, items, isFavList, selIdx, batchMode)
	}
	if gv.Submitted() && selIdx >= 0 && selIdx < len(items) {
		if batchMode {
			eid := itemSelectionID(items[selIdx], isFavList)
			a.toggleChannelGridSelection(sel, gs, selIdx, eid)
			if pivot != nil {
				pivot.anchorID = eid
			}
		} else {
			a.openChannelInPlayerFromConfig(cfgID, items[selIdx], items, selIdx)
		}
	}
	if a.batchSelectMode {
		a.applyChannelGridSelection(sel, gs, items, isFavList)
	}
}

func configDotColor(t model.ConfigType, tk *theme.Tokens) ui.Color {
	switch t {
	case model.ConfigTypeRemote:
		return tk.Info
	case model.ConfigTypeLocal:
		return tk.Success
	case model.ConfigTypeMerge:
		return tk.Warning
	case model.ConfigTypeXtream, model.ConfigTypeStalker:
		return ui.Hex("#8B5CF6")
	default:
		return tk.TextTertiary
	}
}

func (a *app) renderConfigsPage(c *ui.Context) {
	tk := lobeTokens(c)

	var visible []*model.Config
	archivedCount := 0
	for _, cfg := range a.configs {
		if cfg.Archive {
			archivedCount++
		}
		if !a.configShownOnConfigsPage(cfg) {
			continue
		}
		visible = append(visible, cfg)
	}

	// Safe confirmation dialog for batch delete in Edit mode: operates ONLY on the captured visible IDs.
	batchDeleteMsg := fmt.Sprintf("删除后无法恢复，确定删除选中的 %d 项配置吗？", len(a.configsBatchDeleteIDs))
	switch ui.AlertDialog(c.Key("alert-batch-delete-cfgs"), &a.configsBatchDeleteOpen,
		"批量删除配置",
		batchDeleteMsg,
		"确认删除", "取消") {
	case 0:
		idsToDelete := slices.Clone(a.configsBatchDeleteIDs)
		a.configsBatchDeleteIDs = nil
		for _, id := range idsToDelete {
			_ = a.deleteConfig(id)
			delete(a.configsEditSelected, id)
		}
		if len(a.configs) == 0 {
			a.configsEditMode = false
		}
	case 1, ui.AlertDismissed:
		a.configsBatchDeleteIDs = nil
	}

	if len(a.configs) == 0 {
		a.renderEmptyCentered(c, func() {
			ui.Text(c, "请点击右上角添加按钮添加配置").FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
			if action.Button(c.Key("cfg-sync-tutorial"), "查看配置同步教程", action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).TextColor(tk.Info).Clicked() {
				a.guideModalTitle = "配置导入与同步教程"
				a.guideModalOpen = true
			}
		})
		return
	}

	ui.Column(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
		if archivedCount > 0 {
			ui.Row(c).FillWidth().Padding(16, 20, 24, 0).Justify(ui.End).Children(func() {
				lbl := fmt.Sprintf("显示已归档 (%d)", archivedCount)
				if a.showArchivedConfigs {
					lbl = "隐藏已归档"
				}
				if action.Button(c.Key("toggle-archived"), lbl, action.ButtonProps{
					Variant: action.Filled,
					Size:    theme.Small,
				}).Clicked() {
					a.showArchivedConfigs = !a.showArchivedConfigs
					if !a.showArchivedConfigs && len(a.configsEditSelected) > 0 {
						for _, cfg := range a.configs {
							if cfg.Archive {
								delete(a.configsEditSelected, cfg.ID)
							}
						}
					}
				}
			})
		}

		if len(visible) == 0 {
			ui.Column(c).FillWidth().Padding(80, 20).Center().Children(func() {
				ui.Text(c, "未找到匹配的配置").FontSize(14).TextColor(tk.TextDescription)
			})
			return
		}

		// A List keeps the page's place and lets a config row be dragged to another place;
		// rows keep their state with the config id, so a drag or a refresh leaves them where
		// the page shows them.
		visibleIDs := make([]string, len(visible))
		for i, cfg := range visible {
			visibleIDs[i] = cfg.ID
		}
		dragGuard := dragOrderGuardState(c, "drag-guard:configs")
		dragGuard.setRendered(visibleIDs)
		ls := ui.Local(c.Root(), "configs-list-state", func() ui.ListState { return ui.ListState{} })
		ls.Key = func(i int) any { return visible[i].ID }
		ls.Reorder = func(from []int, to int) {
			if !dragGuard.acceptDrop(visibleIDs) {
				return
			}
			a.reorderListedConfigs(visible, from, to)
		}
		lv := ui.List(c.Key("configs-list"), ls, len(visible), func(i int) {
			cfg := visible[i]
			active := cfg.ID == a.activeConfigID && !cfg.Archive
			canRefresh := isConfigRefreshable(cfg)
			canWrite := isConfigWritable(cfg)
			hasEPG := strings.TrimSpace(cfg.EPGURL) != "" || len(cfg.URLTvgs) > 0 || cfg.Type == model.ConfigTypeXtream

			card := layout.Block(c.Key("cfg-manage-"+cfg.ID), layout.BlockProps{
				Variant: layout.BlockOutlined,
			}).FillWidth().Radius(tk.BorderRadiusLG).Padding(14, 16)
			if active && !a.configsEditMode {
				card.Border(1, tk.Primary)
			}
			buildCfgMenu := func(m *ui.Menu) {
				if !active && !cfg.Archive && m.Item("应用配置").Chosen() {
					_ = a.selectConfig(cfg.ID)
				}
				if m.Item("编辑配置").Chosen() {
					a.openEditConfigModal(cfg)
				}
				if canRefresh && m.Item("刷新配置").Chosen() {
					a.invalidateConfigThumbnails(cfg)
					a.refreshConfigAsync(cfg)
				}
				if m.Item("分类管理...").Chosen() {
					a.openCategoryManageModal(cfg)
				}
				if canWrite {
					m.Separator()
					if m.Item("添加单个频道").Chosen() {
						a.openAddChannelModalTab(cfg.ID, 0)
					}
					if m.Item("添加多个频道").Chosen() {
						a.openAddChannelModalTab(cfg.ID, 1)
					}
					if m.Item("添加融合频道").Chosen() {
						a.openAddChannelModalTab(cfg.ID, 2)
					}
				}
				m.Separator()
				if cfg.RemoteURL != "" && m.Item("拷贝链接").Chosen() {
					mygo.Clipboard.WriteText(cfg.RemoteURL)
					a.setNotice("已拷贝配置链接", false)
				}
				if m.Item("导出 M3U").Chosen() {
					a.exportConfigM3UAsync(cfg)
				}
				m.Separator()
				if m.Item("上移").Disabled(a.configMoveTarget(cfg.ID, -1) < 0).Chosen() {
					a.moveConfigOrder(cfg.ID, -1)
				}
				if m.Item("下移").Disabled(a.configMoveTarget(cfg.ID, 1) < 0).Chosen() {
					a.moveConfigOrder(cfg.ID, 1)
				}
				archLbl := "归档"
				if cfg.Archive {
					archLbl = "移出归档"
				}
				if m.Item(archLbl).Chosen() {
					_ = a.toggleArchiveConfig(cfg)
				}
				m.Separator()
				if m.Item("删除").Chosen() {
					a.requestDeleteConfig(cfg)
				}
			}
			card.ContextMenu(buildCfgMenu)

			card.Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
					if a.configsEditMode {
						if a.configsEditSelected == nil {
							a.configsEditSelected = make(map[string]bool)
						}
						sel := a.configsEditSelected[cfg.ID]
						cb := choice.Checkbox(c.Key("cfg-esel-"+cfg.ID), &sel, "", choice.CheckboxProps{Size: 16})
						if cb.Changed() {
							a.configsEditSelected[cfg.ID] = sel
						}
					}

					ui.Column(c).Grow(1).MinWidth(0).Gap(5).Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(7).Children(func() {
							ui.Box(c).Size(8, 8).Radius(999).Background(configDotColor(cfg.Type, tk)).Shrink(0)
							ui.Text(c, cfg.DisplayTitle()).FontSize(14.5).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
							ui.Text(c, fmt.Sprintf("#%d", i+1)).FontSize(11).Font("monospace").TextColor(tk.TextQuaternary).SingleLine()
							lobeTag(c, cfg.Type.DisplayName(), "", display.TagFilled)
							if hasEPG {
								lobeTag(c, "EPG", display.TagInfo, display.TagFilled)
							}
							if cfg.Invalid {
								lobeTag(c, "已失效", display.TagError, display.TagSolid)
							}
							if cfg.Archive {
								lobeTag(c, "已归档", display.TagGray, display.TagOutlined)
							}
						})

						meta := fmt.Sprintf("%d 个频道  ·  %d 个分组", cfg.ChannelCount, len(cfg.CategoryList))
						if len(cfg.BanCategoryList) > 0 {
							meta += fmt.Sprintf("（隐藏 %d）", len(cfg.BanCategoryList))
						}
						if cfg.ExpDate != "" {
							meta += "  ·  到期 " + cfg.ExpDate
						}
						if !cfg.UpdatedAt.IsZero() {
							meta += "  ·  " + cfg.UpdatedAt.Format("01-02 15:04")
						}
						ui.Text(c, meta).FontSize(12).TextColor(tk.TextSecondary).SingleLine()

						if cfg.RemoteURL != "" {
							ui.Text(c, cfg.RemoteURL).FontSize(11).TextColor(tk.TextDescription).SingleLine()
						}
					})

					// Right-side clean APTV controls (circular active check / compact actions).
					ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
						if a.configsEditMode {
							if lobeActionIcon(c.Key("up-"+cfg.ID), lucide.ChevronUp(), "上移", false, a.configMoveTarget(cfg.ID, -1) < 0) {
								a.moveConfigOrder(cfg.ID, -1)
							}
							if lobeActionIcon(c.Key("down-"+cfg.ID), lucide.ChevronDown(), "下移", false, a.configMoveTarget(cfg.ID, 1) < 0) {
								a.moveConfigOrder(cfg.ID, 1)
							}
							if action.Button(c.Key("edit-"+cfg.ID), "编辑", action.ButtonProps{
								Variant: action.Filled,
								Size:    theme.Small,
							}).Clicked() {
								a.openEditConfigModal(cfg)
							}
						} else {
							if !cfg.Archive {
								if active {
									ui.Box(c).Size(24, 24).Radius(999).Center().Background(tk.Primary).Children(func() {
										ui.Icon(c, lucide.Check()).FontSize(13).TextColor(tk.PrimaryForeground)
									})
								} else {
									applyBtn := ui.ButtonBase(c.Key("use-"+cfg.ID)).Size(24, 24).Radius(999).Center().
										Border(1.5, tk.Border).Cursor(ui.CursorPointer).Label("应用 " + cfg.DisplayTitle()).Tooltip("应用配置")
									if applyBtn.Hovered() {
										applyBtn.Border(1.5, tk.Primary)
									}
									if applyBtn.Clicked() {
										_ = a.selectConfig(cfg.ID)
									}
								}
							}
							moreBtn := action.ActionIcon(c.Key("cfg-more-"+cfg.ID), lucide.Ellipsis(), action.ActionIconProps{
								Variant:   action.ActionIconBorderless,
								BlockSize: 28,
								GlyphSize: 15,
								Title:     "配置操作：" + cfg.DisplayTitle(),
							})
							moreBtn.Menu(buildCfgMenu)
						}
					})
				})
			})
		}).Grow(1).FillWidth().Padding(16, 20, 24, 20).Gap(10)
		lv.ObserveInput(dragGuard.observe)
	})
}

// renderSearchPage renders real APTV's 聚合搜索: clean empty prompt + per-config headings
// with horizontally scrolling strips of playable channel cards (25-search-results.png).
func (a *app) renderSearchPage(c *ui.Context) {
	tk := lobeTokens(c)
	q := strings.TrimSpace(strings.ToLower(a.globalSearchQuery))

	if q == "" {
		a.renderEmptyCentered(c, func() {
			ui.Icon(c, lucide.Search()).FontSize(34).TextColor(tk.TextQuaternary)
			ui.Text(c, "请输入您想要搜索的频道名称").FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
			ui.Text(c, "不区分大小写").FontSize(12.5).TextColor(tk.TextDescription)
		})
		return
	}

	type searchGroup struct {
		cfg  *model.Config
		hits []model.Channel
	}
	var groups []searchGroup
	totalHits := 0
	for _, cfg := range a.configs {
		if cfg.Archive {
			continue
		}
		var hits []model.Channel
		for _, ch := range cfg.Channels {
			if strings.Contains(strings.ToLower(ch.Name()), q) || strings.Contains(strings.ToLower(ch.Group()), q) {
				hits = append(hits, ch)
			}
		}
		if len(hits) > 0 {
			groups = append(groups, searchGroup{cfg: cfg, hits: hits})
			totalHits += len(hits)
		}
	}

	if totalHits == 0 {
		a.renderEmptyCentered(c, func() {
			ui.Text(c, fmt.Sprintf("未找到「%s」", strings.TrimSpace(a.globalSearchQuery))).FontSize(14.5).FontWeight(600).TextColor(tk.TextHeading)
		})
		return
	}

	layout.ScrollArea(c.Key("search-results-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Padding(16, 20, 24, 20).Gap(18).Children(func() {
			for _, g := range groups {
				cfg := g.cfg
				showGroup := a.settings.showGroup && !cfg.HideGroup()
				stripLimit := 60
				if a.searchStripLimit != nil && a.searchStripLimit[cfg.ID] > stripLimit {
					stripLimit = a.searchStripLimit[cfg.ID]
				}
				limit := min(len(g.hits), stripLimit)
				remaining := len(g.hits) - limit
				ui.Column(c.Key("sg-" + cfg.ID)).FillWidth().Gap(10).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Box(c).Size(8, 8).Radius(999).Background(configDotColor(cfg.Type, tk)).Shrink(0)
						ui.Text(c, cfg.DisplayTitle()).FontSize(14).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
						ui.Text(c, fmt.Sprintf("共 %d 个频道", len(g.hits))).FontSize(12).TextColor(tk.TextDescription).SingleLine()
						ui.Spacer(c)
						if remaining > 0 {
							if action.Button(c.Key("sg-expand-"+cfg.ID), fmt.Sprintf("展开更多 (+%d)", remaining), action.ButtonProps{
								Variant: action.Text,
								Size:    theme.Small,
							}).Clicked() {
								if a.searchStripLimit == nil {
									a.searchStripLimit = make(map[string]int)
								}
								a.searchStripLimit[cfg.ID] = limit + 60
							}
						}
					})

					ui.ScrollHorizontal(c.Key("sg-strip-" + cfg.ID)).FillWidth().Children(func() {
						ui.Row(c).Gap(10).Padding(2, 0, 6, 0).Children(func() {
							for i := 0; i < limit; i++ {
								ch := g.hits[i]
								eid := ch.EntryID()
								isFav := a.isChannelFavorited(cfg, ch)
								card := layout.Block(c.Key("sr-"+cfg.ID+"-"+eid), layout.BlockProps{
									Variant: layout.BlockOutlined,
								}).Width(196).Height(150).Radius(tk.BorderRadiusLG).Padding(6).Gap(6).Shrink(0)
								card.ContextMenu(func(m *ui.Menu) {
									a.buildChannelMenu(m, cfg.ID, ch, g.hits, i, false)
								})
								card.Children(func() {
									playBtn := ui.ButtonBase(c.Key("sr-play-" + cfg.ID + "-" + eid)).
										FillWidth().Grow(1).Padding(0).Radius(tk.BorderRadiusSM).Clip().
										Cursor(ui.CursorPointer).Label("播放 " + ch.Name())
									playBtn.Border(1, tk.BorderSecondary)
									playBtn.Children(func() {
										ui.Box(c).Fill().Children(func() {
											a.renderChannelThumbnail(c, cfg, ch)
											a.renderCardTopRightBadges(c, cfg, ch)
											if showGroup {
												ui.Box(c).Absolute().Bottom(6).Right(6).Padding(1, 6).Radius(tk.BorderRadiusXS).
													Background(tk.BgElevated.Alpha(0.88)).Border(1, tk.BorderSecondary).Children(func() {
													ui.Text(c, ch.Group()).FontSize(10).TextColor(tk.Text).SingleLine()
												})
											}
										})
									})
									if playBtn.Clicked() {
										a.openChannelInPlayerFromConfig(cfg.ID, ch, g.hits, i)
									}
									ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(0, 2).Gap(4).Shrink(0).Children(func() {
										ui.Text(c, ch.Name()).FontSize(12.5).FontWeight(500).TextColor(tk.Text).SingleLine().Grow(1)
										if isFav {
											ui.Icon(c, iconHeart).FontSize(11).TextColor(tk.Error)
										}
										a.renderChannelActionMenuButton(c, "sr-menu-"+cfg.ID+"-"+eid, cfg.ID, ch, g.hits, i, false)
									})
								})
							}
							if remaining := len(g.hits) - limit; remaining > 0 {
								moreBtn := ui.ButtonBase(c.Key("sr-more-page-"+cfg.ID)).
									Column().Width(148).Height(150).Center().Gap(6).Radius(tk.BorderRadiusLG).
									Background(tk.FillQuaternary).Border(1, tk.BorderSecondary).Cursor(ui.CursorPointer).
									Label(fmt.Sprintf("展开更多 (+%d)", remaining))
								moreBtn.Children(func() {
									ui.Text(c, "展开更多").FontSize(13).FontWeight(600).TextColor(tk.TextHeading)
									ui.Text(c, fmt.Sprintf("剩余 %d 个频道", remaining)).FontSize(11.5).TextColor(tk.TextDescription)
								})
								if moreBtn.Clicked() {
									if a.searchStripLimit == nil {
										a.searchStripLimit = make(map[string]int)
									}
									a.searchStripLimit[cfg.ID] = limit + 60
								}
							}
						})
					})
				})
			}
		})
	}).Grow(1).FillWidth()
}
