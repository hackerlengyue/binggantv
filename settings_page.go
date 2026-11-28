package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/netimage"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"kankan/internal/epg"
	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/netx"
	"kankan/internal/preview"
	"kankan/internal/source"
	"kankan/internal/store"
	"kankan/internal/subtitle"
)

type settingsNavItem struct {
	id       string
	title    string
	subtitle string
	icon     *ui.SVG
	badgeHex string
	danger   bool
}

var aptvSettingsNav = []settingsNavItem{
	{"general", "通用", "外观与基础设置", iconSettings, "#3B82F6", false},
	{"language", "语言", "界面语言", iconGlobe, "#06B6D4", false},
	{"cache", "缓存", "缓存管理", iconDisk, "#F97316", false},
	{"video", "视频", "播放器与播放设置", iconQuickPlay, "#6366F1", false},
	{"channel", "频道", "频道列表显示", iconListIcon, "#10B981", false},
	{"epg", "EPG", "节目单配置", iconEPG, "#14B8A6", false},
	{"advanced", "高级", "高级选项", iconSliders, "#64748B", false},
	{"ai", "AI 字幕", "实时识别与翻译", iconSubtitle, "#8B5CF6", false},
	{"lab", "实验室", "实验性功能", iconFlask, "#F59E0B", false},
	{"about", "关于", "版本与信息", iconInfo, "#71717A", false},
	{"reset", "恢复所有设置", "重置为默认", iconRefresh, "#EF4444", true},
}

// pendingProxyDeletePrefix marks a pending named-proxy delete confirmation stored in
// a.settingsSubSheet. It lives with the app's Settings state, so closing the Settings
// window (which clears settingsSubSheet) or deleting the proxy discards it.
const pendingProxyDeletePrefix = "__delete_uproxy__:"

// settingsProbeTTL bounds how long the Settings view reuses filesystem/PATH probes
// (cache directory sizes, FFmpeg lookup). It is a variable so tests can shorten it.
var settingsProbeTTL = 5 * time.Second

// settingsProbeStats counts real (uncached) probes. Tests read it to prove
// memoization; production behavior never depends on the counters.
var settingsProbeStats struct {
	preview    atomic.Int64
	epg        atomic.Int64
	epgEntries atomic.Int64
	ffmpeg     atomic.Int64
}

func resetSettingsProbeStats() {
	settingsProbeStats.preview.Store(0)
	settingsProbeStats.epg.Store(0)
	settingsProbeStats.epgEntries.Store(0)
	settingsProbeStats.ffmpeg.Store(0)
}

func settingsProbeSnapshot() (previewN, epgN, ffmpegN int64) {
	return settingsProbeStats.preview.Load(), settingsProbeStats.epg.Load(), settingsProbeStats.ffmpeg.Load()
}

// settingsProbeEPGEntriesCount reports how many times the EPG cache directory has really
// been listed for the per-source rows (as opposed to served from the probe cache).
func settingsProbeEPGEntriesCount() int64 {
	return settingsProbeStats.epgEntries.Load()
}

// settingsProbeCache memoizes Settings' expensive disk/PATH probes. It lives in the
// window root element state (ui.Local), so it is scoped to one Settings window, resets
// when that window closes, and never leaks between app instances or testers.
type settingsProbeCache struct {
	previewMgr   *preview.Manager
	previewAt    time.Time
	previewFiles int
	previewBytes int64

	epgMgr   *epg.Manager
	epgAt    time.Time
	epgFiles int
	epgBytes int64
	// epgEntries is the per-source listing captured in the same pass as the stats above.
	epgEntries epgCacheEntries

	ffmpegChecked bool
	ffmpegAt      time.Time
	ffmpegPath    string

	asrLoaded bool
	asrAt     time.Time
	asrSpecs  []subtitle.ASRModelSpec
}

// epgCacheEntries is a read-only view of the memoized EPG cache listing. Elements are handed
// out as copies, so no frame can mutate what later frames reuse.
type epgCacheEntries struct {
	entries []epg.CacheEntry
}

// Len returns how many cached EPG sources the listing holds.
func (e epgCacheEntries) Len() int { return len(e.entries) }

// At returns the i-th cached EPG source.
func (e epgCacheEntries) At(i int) epg.CacheEntry { return e.entries[i] }

// cacheStats returns preview and EPG cache sizes, probing each manager at most once
// per settingsProbeTTL (or immediately after a manager swap or explicit invalidation).
func (p *settingsProbeCache) cacheStats(now time.Time, pm *preview.Manager, em *epg.Manager) (previewFiles int, previewBytes int64, epgFiles int, epgBytes int64) {
	if pm == nil {
		p.previewMgr, p.previewAt, p.previewFiles, p.previewBytes = nil, time.Time{}, 0, 0
	} else if p.previewMgr != pm || now.Sub(p.previewAt) >= settingsProbeTTL {
		settingsProbeStats.preview.Add(1)
		p.previewMgr = pm
		p.previewAt = now
		p.previewFiles, p.previewBytes = pm.CacheStats()
	}
	// The EPG stats are captured together with the per-source listing.
	p.epgCacheEntries(now, em)
	return p.previewFiles, p.previewBytes, p.epgFiles, p.epgBytes
}

// epgCacheEntries returns the per-source EPG cache listing. It re-reads the cache directory at
// most once per settingsProbeTTL, or right after a manager swap or invalidateEPGStats, instead
// of on every Settings frame (Round 56: a listing is a ReadDir plus one ReadFile per source).
// The totals epgFiles / epgBytes are refreshed in the same pass, so the header count and the
// rows under it always describe the same directory snapshot.
func (p *settingsProbeCache) epgCacheEntries(now time.Time, em *epg.Manager) epgCacheEntries {
	switch {
	case em == nil:
		p.epgMgr, p.epgAt, p.epgFiles, p.epgBytes, p.epgEntries = nil, time.Time{}, 0, 0, epgCacheEntries{}
	case p.epgMgr != em || now.Sub(p.epgAt) >= settingsProbeTTL:
		settingsProbeStats.epg.Add(1)
		settingsProbeStats.epgEntries.Add(1)
		p.epgMgr = em
		p.epgAt = now
		p.epgFiles, p.epgBytes = em.CacheStats()
		p.epgEntries = epgCacheEntries{entries: em.ListCacheEntries()}
	}
	return p.epgEntries
}

// hasFFmpeg reports FFmpeg availability, re-running the PATH/standard-folder lookup
// at most once per settingsProbeTTL.
func (p *settingsProbeCache) hasFFmpeg(now time.Time) bool {
	if !p.ffmpegChecked || now.Sub(p.ffmpegAt) >= settingsProbeTTL {
		settingsProbeStats.ffmpeg.Add(1)
		p.ffmpegChecked = true
		p.ffmpegAt = now
		p.ffmpegPath = preview.FindFFmpeg("")
	}
	return p.ffmpegPath != ""
}

// invalidatePreviewStats makes the next frame re-walk the preview cache directory.
func (p *settingsProbeCache) invalidatePreviewStats() {
	p.previewMgr, p.previewAt = nil, time.Time{}
}

// invalidateEPGStats makes the next frame re-walk the EPG cache directory: both the
// totals and the per-source listing.
func (p *settingsProbeCache) invalidateEPGStats() {
	p.epgMgr, p.epgAt, p.epgEntries = nil, time.Time{}, epgCacheEntries{}
}

// invalidateFFmpeg makes the next frame re-run the FFmpeg lookup.
func (p *settingsProbeCache) invalidateFFmpeg() {
	p.ffmpegChecked, p.ffmpegAt, p.ffmpegPath = false, time.Time{}, ""
}

// asrModels returns the memoized ASR model catalog, avoiding synchronous filesystem
// scans and temp-dir cleanup on every Settings UI build pass.
func (p *settingsProbeCache) asrModels(now time.Time) []subtitle.ASRModelSpec {
	if !p.asrLoaded || now.Sub(p.asrAt) >= settingsProbeTTL {
		p.asrLoaded = true
		p.asrAt = now
		p.asrSpecs = subtitle.BuiltinASRModels()
	}
	return p.asrSpecs
}

func (p *settingsProbeCache) invalidateASRModels() {
	p.asrLoaded, p.asrAt, p.asrSpecs = false, time.Time{}, nil
}

func (p *settingsProbeCache) invalidateAll() {
	p.invalidatePreviewStats()
	p.invalidateEPGStats()
	p.invalidateFFmpeg()
	p.invalidateASRModels()
}

// settingsProbeCacheFor returns the Settings window's probe cache, creating it on the
// window root element the first time. Callers that only invalidate may ignore the result.
func settingsProbeCacheFor(c *ui.Context) *settingsProbeCache {
	p := ui.Local(c.Root(), "settings-probes", func() settingsProbeCache { return settingsProbeCache{} })
	if p == nil {
		return &settingsProbeCache{}
	}
	return p
}

// settingsWindowView renders the independent Settings window matching real APTV's icon-badge rail,
// compact settings rows, and dedicated subpage sheets, styled with Lobe MyGo tokens.
func (a *app) settingsWindowView(c *ui.Context) {
	prevSettings := a.settings
	prevCollapsed := a.collapsed
	prevSideW := a.sidebarWidth
	prevScan := a.scanModalOpen

	_ = applyAPTVTheme(c, false, a.settings.appearance)
	tk := lobeTokens(c)
	vibrant := c.Vibrancy() && a.settings.appearance == "跟随系统"
	if vibrant {
		c.Root().Background(ui.Transparent)
	} else {
		c.Root().Background(tk.BgLayout)
	}

	c.OnShortcut(ui.Cmd, ui.KeyBackslash, a.toggleSidebarCollapsed)
	c.OnShortcut(ui.Cmd|ui.Alt, ui.KeyS, a.toggleSidebarCollapsed)

	bar := c.TitleBar()
	barH := resolvedTitleBarHeight(bar)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }

	ui.Row(c.Key("settings-win-root")).Fill().Children(func() {
		// Left sidebar rail with rich icon-badge cards (no harsh dividers over vibrancy).
		rail := ui.Column(c.Key("settings-rail-col")).Width(214).FillHeight().Shrink(0)
		if !vibrant {
			rail.Background(tk.BgContainer)
		}
		rail.Children(func() {
			ui.Row(c).Height(barH).Shrink(0).AlignItems(ui.Center).
				Padding(0, 12, 0, max(bar.Left+8, 14)).DragWindow().Children(func() {
				if bar.Left == 0 {
					ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Icon(c, lucide.Settings()).FontSize(14).TextColor(tk.TextSecondary)
						ui.Text(c, tr("设置")).FontSize(13.5).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
					})
				}
			})

			layout.ScrollArea(c.Key("settings-rail-scroll"), layout.ScrollAreaProps{}, func() {
				ui.Column(c).FillWidth().Padding(4, 10, 14, 10).Gap(3).Children(func() {
					for _, item := range aptvSettingsNav {
						active := a.settingsCategoryID == item.id && !item.danger
						if lobeSettingsNavRow(c, "set-nav-"+item.id, item.icon, ui.Hex(item.badgeHex),
							tr(item.title), item.subtitle, active, item.danger) {
							if item.id == "reset" {
								// Real APTV behavior: clicking 恢复所有设置 directly opens confirmation dialog.
								a.resetConfirmOpen = true
							} else {
								a.settingsCategoryID = item.id
								a.settingsSubSheet = ""
							}
						}
					}
				})
			}).Grow(1).FillWidth()
		})

		ui.Box(c).Width(1).FillHeight().Shrink(0).Background(tk.BorderSecondary)

		// Right detail pane.
		ui.Column(c.Key("settings-detail-col")).Grow(1).FillHeight().MinWidth(0).Background(tk.BgLayout).Children(func() {
			ui.Row(c).Height(barH).Shrink(0).AlignItems(ui.Center).Padding(0, 24).
				Background(tk.BgContainer).DragWindow().Children(func() {
				ui.Text(c, tr(settingsTitleForID(a.settingsCategoryID))).FontSize(15).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
			})
			layout.Divider(c, layout.DividerProps{})

			layout.ScrollArea(c.Key("settings-win-detail-"+a.settingsCategoryID), layout.ScrollAreaProps{}, func() {
				ui.Column(c.Key("settings-form-"+a.settingsCategoryID)).FillWidth().Padding(18, 22, 28, 22).Gap(18).Children(func() {
					switch a.settingsCategoryID {
					case "language":
						a.renderAPTVSettingsLanguage(c)
					case "cache":
						a.renderAPTVSettingsCache(c)
					case "video":
						a.renderAPTVSettingsVideo(c)
					case "channel":
						a.renderAPTVSettingsChannel(c)
					case "epg":
						a.renderAPTVSettingsEPG(c)
					case "advanced":
						a.renderAPTVSettingsAdvanced(c)
					case "ai":
						a.renderAPTVSettingsAI(c)
					case "lab":
						a.renderAPTVSettingsLab(c)
					case "about":
						a.renderAPTVSettingsAbout(c)
					default:
						a.renderAPTVSettingsGeneral(c)
					}
				})
			}).Grow(1).FillWidth()
		})
	})

	// Dedicated Settings subpage sheets (标签栏 / 语音识别模型 / 字幕样式 / 翻译服务配置 / 命名代理).
	a.renderSettingsSubSheets(c)

	// Safe confirmation dialog for Settings Reset: "取消" is last so Enter cancels safely.
	resetPerformed := false
	switch ui.AlertDialog(c.Key("alert-reset-settings"), &a.resetConfirmOpen,
		"恢复所有设置",
		"仅重置应用偏好设置与侧边栏布局，不会删除配置源、收藏和播放历史。确定恢复默认吗？",
		"恢复默认", "取消") {
	case 0:
		a.performResetSettings()
		settingsProbeCacheFor(c).invalidateAll()
		resetPerformed = true
	}

	// Safe confirmation dialog for Replace-mode backup restore ("取消" last).
	switch ui.AlertDialog(c.Key("alert-backup-replace"), &a.backupReplaceConfirmOpen,
		"覆盖还原备份",
		"覆盖还原将清空当前所有配置源、收藏、命名代理、播放进度与偏好设置，且无法撤销。确定继续吗？",
		"选择备份并覆盖", "取消") {
	case 0:
		a.importBackupDialogAsync(store.BackupRestoreReplace)
	}

	// Safe confirmation dialog for deleting a downloaded local ASR model ("取消" last).
	if a.asrDeleteConfirmOpen {
		delTitle := "删除语音识别模型「" + a.asrDeleteConfirmName + "」"
		switch ui.AlertDialog(c.Key("alert-asr-delete"), &a.asrDeleteConfirmOpen,
			delTitle,
			"删除后需要重新下载该模型文件，确定删除吗？",
			"确认删除", "取消") {
		case 0:
			mdl := a.asrDeleteConfirmSpec
			dispName := a.asrDeleteConfirmName
			if err := subtitle.DeleteASRModel(mdl); err != nil {
				a.asrDownloadMsg = "删除失败：" + err.Error()
				a.setNotice("删除 ASR 模型失败："+err.Error(), true)
			} else {
				if a.settings.asrModelName == dispName {
					a.settings.asrModelName = "未选择"
				}
				settingsProbeCacheFor(c).invalidateASRModels()
				a.asrDownloadMsg = "已删除模型：" + dispName
				a.setNotice("已删除语音识别模型「"+dispName+"」", false)
				a.invalidateOtherWindows()
			}
		}
	}

	if !resetPerformed && (a.settings != prevSettings || a.collapsed != prevCollapsed || a.sidebarWidth != prevSideW) {
		if !a.settings.videoEnhanceEnabled {
			a.player.qualityEnhance = false
			a.player.frameInterp = false
		}
		if a.settings.defaultAspect != prevSettings.defaultAspect {
			a.player.applyAspectPreference(a.settings.defaultAspect)
		}
		if a.settings.subtitleSelection != prevSettings.subtitleSelection {
			if a.settings.subtitleSelection == "关闭" {
				a.player.subtitleMode = 0
				a.stopPlayerSubtitles()
			} else if a.player.subtitleMode == 0 {
				a.player.subtitleMode = 1
			}
		}
		if a.settings.asrModelName != prevSettings.asrModelName &&
			a.player.sessionActive && (a.player.subSession != nil || a.player.subtitleMode >= 2) {
			a.startCurrentLiveSubtitleSession(a.currentPlayerPosition())
		}
		if a.settings.homePodMode != prevSettings.homePodMode {
			if a.player.fusionEngine != nil {
				a.player.fusionEngine.SetHomePodMode(a.settings.homePodMode)
			} else if a.player.sessionActive && a.player.channel != nil {
				a.restartPlayerPlayback()
			}
		}
		if a.settings.recentlyMax != prevSettings.recentlyMax {
			limit := max(1, int(a.settings.recentlyMax))
			if a.settings.recentlyMax > prevSettings.recentlyMax && a.store != nil {
				if rec, err := a.store.ListRecentlyPlayed(limit); err == nil {
					a.recentPlayed = rec
				}
			} else if len(a.recentPlayed) > limit {
				a.recentPlayed = a.recentPlayed[:limit]
			}
		}
		if a.previewMgr != nil && (a.settings.previewConcurrency != prevSettings.previewConcurrency || a.settings.previewTimeout != prevSettings.previewTimeout) {
			a.previewMgr.Configure(int(a.settings.previewConcurrency), time.Duration(max(1, int(a.settings.previewTimeout)))*time.Second)
		}
		if a.epgMgr != nil && a.settings.refreshInterval != prevSettings.refreshInterval {
			a.epgMgr.SetTTL(time.Duration(max(30, int(a.settings.refreshInterval))) * time.Minute)
		}
		if (a.settings.customUserAgent != prevSettings.customUserAgent || a.settings.customHTTPHeaders != prevSettings.customHTTPHeaders) && a.uaSession != nil {
			a.uaSession.Reset()
		}
		a.syncSubtitleTranslator()
		a.syncManagedHTTPClient()
		if err := a.persistUIState(); err != nil {
			a.setNotice("保存设置失败："+err.Error(), true)
		}
		a.invalidateOtherWindows()
	} else if !resetPerformed && a.scanModalOpen != prevScan {
		a.invalidateOtherWindows()
	}

	a.flushToasts(c)
}

func (a *app) performResetSettings() {
	if a.store != nil {
		if err := a.store.DeleteSetting(kvKeyUIState); err != nil {
			a.setNotice("恢复默认设置失败："+err.Error(), true)
			return
		}
	}
	prevHomePod := a.settings.homePodMode
	prevRecentlyMax := a.settings.recentlyMax
	a.settings = defaultUISettings()
	if a.uaSession != nil {
		a.uaSession.Reset()
	}
	if a.previewMgr != nil {
		a.previewMgr.Configure(int(a.settings.previewConcurrency), time.Duration(max(1, int(a.settings.previewTimeout)))*time.Second)
	}
	if a.epgMgr != nil {
		a.epgMgr.SetTTL(time.Duration(max(30, int(a.settings.refreshInterval))) * time.Minute)
	}
	if a.player.fusionEngine != nil {
		a.player.fusionEngine.SetHomePodMode(a.settings.homePodMode)
	} else if a.settings.homePodMode != prevHomePod && a.player.sessionActive && a.player.channel != nil {
		a.restartPlayerPlayback()
	}
	if limit := max(1, int(a.settings.recentlyMax)); a.store != nil && a.settings.recentlyMax > prevRecentlyMax {
		if rec, err := a.store.ListRecentlyPlayed(limit); err == nil {
			a.recentPlayed = rec
		}
	} else if len(a.recentPlayed) > limit {
		a.recentPlayed = a.recentPlayed[:limit]
	}
	a.syncSubtitleTranslator()
	a.syncManagedHTTPClient()
	a.sidebarWidth = a.resetWidth()
	a.collapsed = false
	a.notifyCollapsedChange()
	a.player.applyPreferences(a.settings)
	a.setNotice("已恢复全部默认设置", false)
	a.invalidateOtherWindows()
}

func (a *app) exportBackupToPath(path string) error {
	if a.store == nil {
		return errors.New("数据存储未初始化")
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("备份文件路径不能为空")
	}
	data, err := a.store.ExportBackup()
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

func (a *app) applyRestoredBackupState(mode store.BackupRestoreMode, summary store.BackupRestoreSummary) {
	if mode == store.BackupRestoreReplace {
		a.settings = defaultUISettings()
		a.sidebarWidth = a.resetWidth()
		a.collapsed = false
		a.quickPlayHistory = nil
		a.localVideoHistory = nil
		a.activeConfigID = ""
		a.selectedFilter = ""
	}
	a.loadPersistedStateFromStore()
	a.reloadFromStore()
	a.favoritesRev++
	a.selectionEpoch++
	if a.proxyTestResults != nil {
		clear(a.proxyTestResults)
	}
	if a.proxyTesting != nil {
		clear(a.proxyTesting)
	}
	for id := range a.proxyTestGen {
		a.proxyTestGen[id]++
	}
	if (a.activeTab == "home" && !a.settings.showChannelTab) ||
		(a.activeTab == "favorites" && !a.settings.showFavoriteTab) ||
		(a.activeTab == "configs" && !a.settings.showConfigTab) ||
		(a.activeTab == "search" && !a.settings.showSearchTab) ||
		a.activeTab == "" {
		a.activeTab = a.resolveStartupTab()
	}
	if a.uaSession != nil {
		a.uaSession.Reset()
	}
	if a.previewMgr != nil {
		a.previewMgr.Configure(int(a.settings.previewConcurrency), time.Duration(max(1, int(a.settings.previewTimeout)))*time.Second)
	}
	if a.epgMgr != nil {
		a.epgMgr.SetTTL(time.Duration(max(30, int(a.settings.refreshInterval))) * time.Minute)
	}
	if a.player.fusionEngine != nil {
		a.player.fusionEngine.SetHomePodMode(a.settings.homePodMode)
	}
	if limit := max(1, int(a.settings.recentlyMax)); len(a.recentPlayed) > limit {
		a.recentPlayed = a.recentPlayed[:limit]
	}
	a.player.applyPreferences(a.settings)
	a.syncSubtitleTranslator()
	a.syncManagedHTTPClient()
	a.notifyCollapsedChange()
	a.setNotice(fmt.Sprintf("已恢复备份：%d 个配置、%d 个收藏、%d 个代理", summary.Configs, summary.Favorites, summary.UserProxies), false)
	a.invalidateOtherWindows()
}

func (a *app) importBackupFromPath(path string, mode store.BackupRestoreMode) error {
	if a.store == nil {
		return errors.New("数据存储未初始化")
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("备份文件路径不能为空")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	summary, err := a.store.ImportBackup(raw, mode)
	if err != nil {
		return err
	}
	a.applyRestoredBackupState(mode, summary)
	return nil
}

func (a *app) exportBackupDialogAsync() {
	if a.backupBusy {
		return
	}
	st := a.store
	if st == nil {
		a.setNotice("导出备份失败：数据存储未初始化", true)
		return
	}
	a.backupBusy = true
	win := a.mainWindow()
	defaultName := fmt.Sprintf("kankan-backup-%s.json", time.Now().Format("20060102-150405"))
	go func() {
		outPath, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent:      win,
			Title:       "导出数据备份",
			DefaultPath: defaultName,
			Filters:     []mygo.FileFilter{{Name: "JSON 备份文件", Extensions: []string{"json"}}},
		})
		if err != nil {
			a.dispatch(func() {
				a.backupBusy = false
				a.setNotice("打开保存对话框失败："+err.Error(), true)
			})
			return
		}
		outPath = strings.TrimSpace(outPath)
		if outPath == "" {
			a.dispatch(func() { a.backupBusy = false })
			return
		}
		accepted, writeErr := a.runTrackedBackupExport(st, outPath)
		if !accepted {
			a.dispatch(func() { a.backupBusy = false })
			return
		}
		a.dispatch(func() {
			a.backupBusy = false
			if writeErr != nil {
				a.setNotice("导出备份失败："+writeErr.Error(), true)
				return
			}
			a.setNotice("已导出备份到 "+outPath, false)
		})
	}()
}

func (a *app) importBackupDialogAsync(mode store.BackupRestoreMode) {
	if a.backupBusy {
		return
	}
	st := a.store
	if st == nil {
		a.setNotice("恢复备份失败：数据存储未初始化", true)
		return
	}
	a.backupBusy = true
	win := a.mainWindow()
	title := "选择备份文件（合并导入）"
	if mode == store.BackupRestoreReplace {
		title = "选择备份文件（覆盖还原）"
	}
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent: win,
			Title:  title,
			Filters: []mygo.FileFilter{
				{Name: "JSON 备份文件", Extensions: []string{"json"}},
			},
		})
		if err != nil {
			a.dispatch(func() {
				a.backupBusy = false
				a.setNotice("打开文件对话框失败："+err.Error(), true)
			})
			return
		}
		if len(paths) == 0 || strings.TrimSpace(paths[0]) == "" {
			a.dispatch(func() { a.backupBusy = false })
			return
		}
		accepted, summary, readErr, importErr := a.runTrackedBackupImport(st, paths[0], mode)
		if !accepted {
			a.dispatch(func() { a.backupBusy = false })
			return
		}
		if readErr != nil {
			a.dispatch(func() {
				a.backupBusy = false
				a.setNotice("读取备份文件失败："+readErr.Error(), true)
			})
			return
		}
		a.dispatch(func() {
			a.backupBusy = false
			if importErr != nil {
				a.setNotice("恢复备份失败："+importErr.Error(), true)
				return
			}
			a.applyRestoredBackupState(mode, summary)
		})
	}()
}

func (a *app) runTrackedBackupExport(st *store.Store, outPath string) (accepted bool, writeErr error) {
	if !a.beginStoreWrite() {
		return false, nil
	}
	defer a.endStoreWrite()
	if a.testBeforeStoreWrite != nil {
		a.testBeforeStoreWrite()
	}
	data, expErr := st.ExportBackup()
	if expErr != nil {
		return true, expErr
	}
	return true, writeFileAtomic(outPath, data, 0o600)
}

func (a *app) runTrackedBackupImport(st *store.Store, inPath string, mode store.BackupRestoreMode) (accepted bool, summary store.BackupRestoreSummary, readErr error, importErr error) {
	if !a.beginStoreWrite() {
		return false, store.BackupRestoreSummary{}, nil, nil
	}
	defer a.endStoreWrite()
	if a.testBeforeStoreWrite != nil {
		a.testBeforeStoreWrite()
	}
	raw, rErr := os.ReadFile(inPath)
	if rErr != nil {
		return true, store.BackupRestoreSummary{}, rErr, nil
	}
	sum, iErr := st.ImportBackup(raw, mode)
	return true, sum, nil, iErr
}

func settingsTitleForID(id string) string {
	for _, item := range aptvSettingsNav {
		if item.id == id {
			return item.title
		}
	}
	return "通用"
}

func formatByteSize(b int64) string {
	switch {
	case b >= 1024*1024:
		return fmt.Sprintf("%.2f MB", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.1f KB", float64(b)/1024)
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func (a *app) renderAPTVSettingsGeneral(c *ui.Context) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	resetW := a.resetWidth()

	lobeSettingsGroup(c.Key("fs-appearance"), tr("外观"), func() {
		lobeSettingsRow(c, tr("界面样式"), "", false, func() {
			lobeSelectString(c.Key("set-appearance"), &a.settings.appearance, []string{"跟随系统", "浅色", "深色"}, 156, false)
		})
		if lobeSettingsLinkRow(c, "set-open-tabbar", tr("标签栏"), "默认启动页、最近播放与侧边栏可见项", a.settings.defaultTab, true) {
			a.settingsSubSheet = "tabbar"
		}
	})

	lobeSettingsGroup(c.Key("fs-sidebar"), tr("侧边栏"), func() {
		lobeSettingsRow(c, "收起左侧菜单", toggleShortcutHint(), false, func() {
			sw := choice.Switch(c.Key("settings-collapse"), &a.collapsed, choice.SwitchProps{})
			if sw.Changed() {
				a.notifyCollapsedChange()
			}
		})
		lobeSettingsRow(c, "侧边栏宽度", "", true, func() {
			widthVal := float64(a.sidebarWidth)
			if lobeNumberInput(c.Key("settings-side-width"), &widthVal, float64(minSidebarWidth), float64(maxSidebarWidth), 2, false) {
				a.sidebarWidth = clampSidebarWidth(float32(widthVal))
			}
			if action.Button(c.Key("reset-sidebar-width"), "恢复默认", action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(a.sidebarWidth == resetW).Clicked() {
				a.sidebarWidth = resetW
			}
		})
	})

	lobeSettingsGroup(c.Key("fs-backup"), tr("数据备份与恢复"), func() {
		lobeSettingsRow(c, "导出备份", "备份配置源、收藏、命名代理与偏好设置", false, func() {
			if action.Button(c.Key("set-backup-export"), "导出备份 (.json)", action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(a.store == nil || a.backupBusy).Clicked() {
				a.exportBackupDialogAsync()
			}
		})
		lobeSettingsRow(c, "恢复备份", "合并保留现有条目；覆盖将清空现有数据后还原", true, func() {
			if action.Button(c.Key("set-backup-import-merge"), "导入备份 (合并)", action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(a.store == nil || a.backupBusy).Clicked() {
				a.importBackupDialogAsync(store.BackupRestoreMerge)
			}
			if action.Button(c.Key("set-backup-import-replace"), "导入备份 (覆盖)", action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).TextColor(tk.Error).Disabled(a.store == nil || a.backupBusy).Clicked() {
				a.backupReplaceConfirmOpen = true
			}
		})
	})
}

func (a *app) renderAPTVSettingsLanguage(c *ui.Context) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	langs := []struct {
		value string
		sub   string
	}{
		{"跟随系统", string(i18n.ResolveLanguage("跟随系统"))},
		{"简体中文", "Simplified Chinese"},
		{"繁體中文", "Traditional Chinese"},
		{"English", "English"},
	}

	lobeSettingsGroup(c.Key("fs-lang"), tr("界面语言"), func() {
		for i, l := range langs {
			if i > 0 {
				layout.Divider(c, layout.DividerProps{})
			}
			selected := a.settings.language == l.value
			btn := ui.ButtonBase(c.Key("set-lang-"+l.value)).Row().FillWidth().Padding(11, 14).AlignItems(ui.Center).
				Justify(ui.Start).Gap(10).Cursor(ui.CursorPointer).Label(l.value)
			if btn.Hovered() {
				btn.Background(tk.FillQuaternary)
			}
			btn.Children(func() {
				ui.Column(c).Grow(1).Gap(1).Children(func() {
					ui.Text(c, l.value).FontSize(13.5).FontWeight(500).TextColor(tk.Text)
					ui.Text(c, l.sub).FontSize(11.5).TextColor(tk.TextDescription)
				})
				if selected {
					ui.Icon(c, lucide.Check()).FontSize(15).TextColor(tk.Primary)
				}
			})
			if btn.Clicked() {
				a.settings.language = l.value
			}
		}
	})
}

func (a *app) renderAPTVSettingsCache(c *ui.Context) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	probes := settingsProbeCacheFor(c)
	thumbFiles, thumbBytes, epgFiles, epgBytes := probes.cacheStats(time.Now(), a.previewMgr, a.epgMgr)

	// Separate Preview Cache & Icon Cache cards matching real APTV (13-cache.png).
	lobeSettingsGroup(c.Key("fs-cache-media"), tr("缓存管理"), func() {
		lobeSettingsRow(c, tr("预览图缓存"), fmt.Sprintf("%d 张 · %s", thumbFiles, formatByteSize(thumbBytes)), false, func() {
			if action.Button(c.Key("set-clear-prev-cache"), "清除预览图缓存", action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				var err error
				if a.previewMgr != nil {
					err = a.previewMgr.ClearCache()
				}
				clear(a.thumbBitmaps)
				probes.invalidatePreviewStats()
				if err != nil {
					a.setNotice("清除预览图缓存失败："+err.Error(), true)
				} else {
					a.setNotice("已清除预览图与测速缓存", false)
				}
			}
		})
		lobeSettingsRow(c, tr("台标缓存"), "清除远程台标与内存图标缓存", true, func() {
			if action.Button(c.Key("set-clear-icon-cache"), "清除台标缓存", action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				netimage.Clear()
				clear(a.logoBitmaps)
				a.remoteLogoMu.Lock()
				a.remoteLogoEpoch++
				clear(a.remoteLogoBitmaps)
				clear(a.remoteLogoLastUsed)
				a.remoteLogoAccessSeq = 0
				clear(a.remoteLogoInFlight)
				clear(a.remoteLogoFailCount)
				clear(a.remoteLogoRetryAfter)
				a.remoteLogoMu.Unlock()
				probes.invalidateAll()
				a.setNotice("已清除台标缓存", false)
			}
		})
	})

	// Per-source EPG Cache listing with individual delete + Clear All (APTV 13-cache.png).
	lobeSettingsGroup(c.Key("fs-cache-epg"), tr("EPG 缓存"), func() {
		lobeSettingsRow(c, "全部 EPG 缓存", fmt.Sprintf("%d 份 · %s", epgFiles, formatByteSize(epgBytes)), false, func() {
			if action.Button(c.Key("set-clear-epg-cache"), "清除 EPG 缓存", action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				if a.epgMgr != nil {
					if err := a.epgMgr.ClearCache(); err != nil {
						a.setNotice("清除 EPG 缓存失败："+err.Error(), true)
					} else {
						a.setNotice("已清除 EPG 节目单内存与磁盘缓存", false)
					}
				}
				probes.invalidateEPGStats()
			}
		})
		if a.epgMgr != nil {
			// Served from the probe cache: the directory is re-listed at most once per
			// settingsProbeTTL, and right after a delete or clear invalidates it.
			entries := probes.epgCacheEntries(time.Now(), a.epgMgr)
			for i := 0; i < entries.Len(); i++ {
				ent := entries.At(i)
				layout.Divider(c, layout.DividerProps{})
				sub := formatByteSize(ent.Size)
				if !ent.UpdatedAt.IsZero() {
					sub += " · " + ent.UpdatedAt.Format("01-02 15:04")
				}
				ui.Row(c.Key("epg-cache-row-"+ent.Key)).FillWidth().Padding(9, 14).AlignItems(ui.Center).Gap(10).Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Text(c, epg.RedactURL(ent.SourceURL)).FontSize(12.5).TextColor(tk.Text).SingleLine()
						ui.Text(c, sub).FontSize(11).TextColor(tk.TextDescription).SingleLine()
					})
					if action.Button(c.Key("epg-cache-del-"+ent.Key), "删除", action.ButtonProps{
						Variant: action.Text,
						Size:    theme.Small,
					}).TextColor(tk.Error).Clicked() {
						if err := a.epgMgr.DeleteCacheEntry(ent.Key); err != nil {
							a.setNotice("删除 EPG 缓存失败："+err.Error(), true)
						} else {
							a.setNotice("已删除该 EPG 缓存", false)
						}
						probes.invalidateEPGStats()
					}
				})
			}
		}
	})
}

func (a *app) renderAPTVSettingsVideo(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	hasFFmpeg := settingsProbeCacheFor(c).hasFFmpeg(time.Now())
	qualLabel, qualColor := "画质增强: 可用", display.TagSuccess
	fpsLabel, fpsColor := "帧率增强: 可用", display.TagSuccess
	if !hasFFmpeg {
		qualLabel, qualColor = "画质增强: 需 FFmpeg", display.TagWarning
		fpsLabel, fpsColor = "帧率增强: 需 FFmpeg", display.TagWarning
	}

	lobeSettingsGroup(c.Key("fs-player"), tr("播放器设置"), func() {
		lobeSettingsRow(c, "首选播放器", "", false, func() {
			lobeSelectString(c.Key("set-player"), &a.settings.defaultPlayer, []string{"自动 1", "自动 2", "增强播放器", "系统播放器", "IINA"}, 164, false)
		})
		lobeSettingsRow(c, "首选清晰度", "", true, func() {
			lobeSelectString(c.Key("set-dpi"), &a.settings.preferredDPI, []string{"默认", "高清优先", "流畅优先"}, 164, false)
		})
		lobeSettingsRow(c, "默认画面比例", "", true, func() {
			lobeSelectString(c.Key("set-aspect"), &a.settings.defaultAspect, []string{"自动", "16:9", "铺满", "4:3"}, 164, false)
		})
	})

	lobeSettingsGroup(c.Key("fs-sub"), tr("字幕"), func() {
		lobeSettingsRow(c, "字幕选择", "", false, func() {
			lobeSelectString(c.Key("set-sub-sel"), &a.settings.subtitleSelection, []string{"自动", "关闭"}, 156, false)
		})
	})

	lobeSettingsGroup(c.Key("fs-enhance"), tr("画面增强"), func() {
		if lobeSettingsSwitchRow(c, "set-enhance", "启用画面增强", "开启后将强制软件解码并升高 CPU 占用", &a.settings.videoEnhanceEnabled, false) {
			if !a.settings.videoEnhanceEnabled {
				a.player.qualityEnhance = false
				a.player.frameInterp = false
			}
		}
		lobeSettingsSwitchRow(c, "set-enhance-keep", "功能保持", "切换频道时保留增强开关状态", &a.settings.videoEnhanceKeep, true)
		lobeSettingsRow(c, "设备支持", "", true, func() {
			ui.Row(c).Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
				lobeTag(c, "GPU 硬解: 可用", display.TagSuccess, display.TagFilled)
				lobeTag(c, qualLabel, qualColor, display.TagFilled)
				lobeTag(c, fpsLabel, fpsColor, display.TagFilled)
			})
		})
	})

	lobeSettingsGroup(c.Key("fs-buffer"), tr("播放与缓冲"), func() {
		lobeSettingsRow(c, "播放超时（秒）", "", false, func() {
			lobeNumberInput(c.Key("set-play-timeout"), &a.settings.playTimeout, 0, 99, 1, false)
		})
		lobeSettingsRow(c, "最小缓冲（秒）", "", true, func() {
			lobeNumberInput(c.Key("set-min-buf"), &a.settings.miniBufferTime, 0, 30, 1, false)
		})
		lobeSettingsRow(c, "起播秒开", "", true, func() {
			choice.Switch(c.Key("set-second-open"), &a.settings.secondOpen, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "换台黑屏", "切换频道时先清空上一帧画面", true, func() {
			choice.Switch(c.Key("set-clear-switch"), &a.settings.clearVideoOnSwitch, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "自动下一频道", "当前频道播放失败时自动切台", true, func() {
			choice.Switch(c.Key("set-auto-next"), &a.settings.autoPlayNext, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "显示频道信息卡", "", true, func() {
			choice.Switch(c.Key("set-show-info"), &a.settings.showChannelInfo, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "HomePod 模式", "音频偏移 -200ms 补偿无线延迟", true, func() {
			choice.Switch(c.Key("set-homepod"), &a.settings.homePodMode, choice.SwitchProps{}).Label("切换 HomePod 模式")
		})
		lobeSettingsRow(c, "记录播放进度", "回看与本地视频自动续播", true, func() {
			choice.Switch(c.Key("set-rec-prog"), &a.settings.recordPlaybackProgress, choice.SwitchProps{})
		})
	})
}

func (a *app) renderAPTVSettingsChannel(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	logoDesc := "未找到内置台标资源（可将台标放入 resources/logos 目录）"
	if a.logoResolver != nil && a.logoResolver.Count() > 0 {
		logoDesc = fmt.Sprintf("已加载 %d 个内置台标", a.logoResolver.Count())
	}

	lobeSettingsGroup(c.Key("fs-ch"), tr("频道列表显示"), func() {
		lobeSettingsRow(c, "显示测速延迟", "", false, func() {
			choice.Switch(c.Key("set-show-delay"), &a.settings.showDelay, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "显示分辨率", "", true, func() {
			choice.Switch(c.Key("set-show-res"), &a.settings.showResolution, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "显示预览图", "", true, func() {
			choice.Switch(c.Key("set-show-preview"), &a.settings.showPreview, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "显示分组标签", "", true, func() {
			choice.Switch(c.Key("set-show-group"), &a.settings.showGroup, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "显示 IPv6 标识", "", true, func() {
			choice.Switch(c.Key("set-show-ipv6"), &a.settings.showIPv6Icon, choice.SwitchProps{})
		})
	})

	lobeSettingsGroup(c.Key("fs-ch-other"), tr("其他选项"), func() {
		lobeSettingsRow(c, "使用内置台标", logoDesc, false, func() {
			choice.Switch(c.Key("set-builtin-logo"), &a.settings.useBuiltinLogo, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "反转上下键换台", "", true, func() {
			choice.Switch(c.Key("set-switch-rev"), &a.settings.switchReversal, choice.SwitchProps{})
		})
	})
}

func (a *app) renderAPTVSettingsEPG(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	lobeSettingsGroup(c.Key("fs-epg"), tr("节目单配置"), func() {
		lobeSettingsRow(c, "自动加载 EPG", "", false, func() {
			choice.Switch(c.Key("set-epg-on"), &a.settings.enableEPG, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "缓存刷新间隔（分钟）", "", true, func() {
			lobeNumberInput(c.Key("set-epg-int"), &a.settings.refreshInterval, 30, 1440, 30, false)
		})
		layout.Divider(c, layout.DividerProps{})
		ui.Column(c).FillWidth().Padding(12, 14).Gap(10).Children(func() {
			ui.Field(c.Key("f-epg-def"), "默认 EPG 地址", func() {
				lobeInput(c.Key("set-epg-def"), &a.settings.epgDefaultURL, "https://...", false, false)
			})
			ui.Field(c.Key("f-epg-b1"), "备用地址 1", func() {
				lobeInput(c.Key("set-epg-b1"), &a.settings.epgBackupURL1, "https://...", false, false)
			})
			ui.Field(c.Key("f-epg-b2"), "备用地址 2", func() {
				lobeInput(c.Key("set-epg-b2"), &a.settings.epgBackupURL2, "https://...", false, false)
			})
			ui.Field(c.Key("f-epg-b3"), "备用地址 3", func() {
				lobeInput(c.Key("set-epg-b3"), &a.settings.epgBackupURL3, "https://...", false, false)
			})
			ui.Row(c).Justify(ui.End).Children(func() {
				if action.Button(c.Key("set-epg-reset"), "恢复默认地址", action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Clicked() {
					def := defaultUISettings()
					a.settings.epgDefaultURL = def.epgDefaultURL
					a.settings.epgBackupURL1 = def.epgBackupURL1
					a.settings.epgBackupURL2 = def.epgBackupURL2
					a.settings.epgBackupURL3 = def.epgBackupURL3
				}
			})
		})
	})
}

// validateUserProxyHost strictly validates a named proxy host (hostname, IPv4, or bare/bracketed IPv6)
// and returns the normalized unwrapped host string.
func validateUserProxyHost(raw string) (string, error) {
	host := strings.TrimSpace(raw)
	if host == "" {
		return "", errors.New("请填写有效的主机地址（仅填主机或 IP，不要包含协议、端口或路径）")
	}
	hasOpen := strings.HasPrefix(host, "[")
	hasClose := strings.HasSuffix(host, "]")
	if hasOpen != hasClose {
		return "", errors.New("代理主机地址方括号不匹配")
	}
	bracketed := hasOpen && hasClose
	unwrapped := host
	if bracketed {
		unwrapped = host[1 : len(host)-1]
	}
	if unwrapped == "" || strings.ContainsAny(unwrapped, "[]") {
		return "", errors.New("代理主机地址格式无效")
	}
	for _, r := range unwrapped {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", errors.New("代理主机地址不能包含空白或控制字符")
		}
	}
	if strings.Contains(unwrapped, "://") || strings.ContainsAny(unwrapped, `/\?#@`) {
		return "", errors.New("代理主机地址格式无效（仅填写主机名或 IP，不要包含协议、认证信息或路径）")
	}
	if bracketed {
		addr, err := netip.ParseAddr(unwrapped)
		if err != nil || !addr.Is6() {
			return "", errors.New("方括号内仅支持有效的 IPv6 地址")
		}
	} else if strings.Contains(unwrapped, ":") {
		addr, err := netip.ParseAddr(unwrapped)
		if err != nil || !addr.Is6() {
			return "", errors.New("代理主机地址不能包含端口，请将端口填写到端口栏")
		}
	}
	return unwrapped, nil
}

func (a *app) saveUserProxyForm() {
	rawHost := strings.TrimSpace(a.proxyFormHost)
	port := strings.TrimSpace(a.proxyFormPort)
	pNum, err := strconv.Atoi(port)
	if rawHost == "" || err != nil || pNum <= 0 || pNum > 65535 {
		a.proxyFormErr = "请填写有效的主机地址和端口（1-65535）"
		return
	}
	host, hostErr := validateUserProxyHost(rawHost)
	if hostErr != nil {
		a.proxyFormErr = hostErr.Error()
		return
	}
	pType := strings.ToUpper(strings.TrimSpace(a.proxyFormType))
	if pType != "SOCKS5" {
		pType = "HTTP"
	}
	seq := int64(len(a.userProxies))
	if a.proxyEditID != "" {
		if idx := slices.IndexFunc(a.userProxies, func(x model.UserProxy) bool { return x.ID == a.proxyEditID }); idx >= 0 {
			seq = a.userProxies[idx].Seq
		}
	}
	p := model.UserProxy{
		ID:       a.proxyEditID,
		Name:     strings.TrimSpace(a.proxyFormName),
		Type:     pType,
		Host:     host,
		Port:     port,
		Username: a.proxyFormUser,
		Password: a.proxyFormPass,
		Seq:      seq,
	}
	if _, parseErr := source.ParseProxyURL(p.Type, p.URLString()); parseErr != nil {
		a.proxyFormErr = "代理地址无效：" + parseErr.Error()
		return
	}
	if a.store != nil {
		var (
			saved   model.UserProxy
			saveErr error
		)
		if a.proxyEditCanonical {
			saved, saveErr = a.store.SaveUserProxyCanonical(p)
		} else {
			saved, saveErr = a.store.SaveUserProxy(p)
		}
		if saveErr != nil {
			a.proxyFormErr = "保存代理失败：" + saveErr.Error()
			return
		}
		p = saved
		if list, lErr := a.store.ListUserProxies(); lErr == nil {
			a.userProxies = list
		}
	} else {
		if p.ID == "" {
			p.ID = store.NewID("proxy")
		}
		idx := slices.IndexFunc(a.userProxies, func(x model.UserProxy) bool { return x.ID == p.ID })
		if idx >= 0 {
			a.userProxies[idx] = p
		} else {
			a.userProxies = append(a.userProxies, p)
		}
	}
	if a.proxyTestGen == nil {
		a.proxyTestGen = make(map[string]uint64)
	}
	a.proxyTestGen[p.ID]++
	delete(a.proxyTesting, p.ID)
	delete(a.proxyTestResults, p.ID)
	a.proxyEditID = ""
	a.proxyEditCanonical = false
	a.proxyFormName = ""
	a.proxyFormHost = ""
	a.proxyFormPort = ""
	a.proxyFormUser = ""
	a.proxyFormPass = ""
	a.proxyFormErr = ""
	if a.settingsSubSheet == "proxy" {
		a.settingsSubSheet = ""
	}
	// Round 56: refresh any open Config Form / Main / Player window so its proxy picker
	// immediately reflects the saved named proxy instead of a stale list.
	a.setNotice("已保存命名代理「"+p.DisplayName()+"」", false)
	a.invalidateOtherWindows()
}

// userProxyByID returns the named proxy with id, if it still exists.
func (a *app) userProxyByID(id string) (model.UserProxy, bool) {
	idx := slices.IndexFunc(a.userProxies, func(p model.UserProxy) bool { return p.ID == id })
	if idx < 0 {
		return model.UserProxy{}, false
	}
	return a.userProxies[idx], true
}

// requestDeleteUserProxy opens the safe confirmation dialog instead of deleting at
// once. The pending ID rides in settingsSubSheet, an app-owned Settings field that is
// cleared when the Settings window closes, so it cannot leak between app instances.
func (a *app) requestDeleteUserProxy(id string) {
	if _, ok := a.userProxyByID(id); !ok {
		return
	}
	a.settingsSubSheet = pendingProxyDeletePrefix + id
}

func (a *app) deleteUserProxy(id string) {
	if a.settingsSubSheet == pendingProxyDeletePrefix+id {
		a.settingsSubSheet = ""
	}
	var updatedRevs map[string]int64
	if a.store != nil {
		revs, err := a.store.DeleteUserProxyWithRevs(id)
		if err != nil {
			a.setNotice("删除代理失败："+err.Error(), true)
			return
		}
		updatedRevs = revs
	}
	a.userProxies = slices.DeleteFunc(a.userProxies, func(p model.UserProxy) bool { return p.ID == id })
	for _, cfg := range a.configs {
		changed := false
		if cfg.ProxyID == id {
			cfg.ProxyID = ""
			changed = true
		}
		if len(cfg.Channels) > 0 {
			var nextChs []model.Channel
			for i, ch := range cfg.Channels {
				cp := ch.Clone()
				if store.StripChannelProxyID(cp, id) {
					if nextChs == nil {
						nextChs = make([]model.Channel, len(cfg.Channels))
						copy(nextChs, cfg.Channels)
					}
					nextChs[i] = cp
					changed = true
				}
			}
			if nextChs != nil {
				cfg.Channels = nextChs
			}
		}
		if newRev, ok := updatedRevs[cfg.ID]; ok {
			if a.store != nil {
				// Reload full row from SQLite so any concurrently committed refresh channels match newRev (Round 16 P2-1).
				if fresh, getErr := a.store.GetConfig(cfg.ID); getErr == nil {
					fresh.NormalizeDefaults()
					fresh.Selected = cfg.Selected
					fresh.Seq = cfg.Seq
					*cfg = *fresh
				} else {
					cfg.Rev = newRev
				}
			} else {
				cfg.Rev = newRev
			}
			changed = true
		}
		if changed {
			a.bumpConfigRev(cfg.ID)
		}
	}
	// Round 15 P2-2: scrub deleted proxy ID from in-memory Favorites and Recently Played snapshots too.
	favChanged := false
	for i := range a.favorites {
		cp := a.favorites[i].Channel.Clone()
		if store.StripChannelProxyID(cp, id) {
			a.favorites[i].Channel = cp
			favChanged = true
		}
	}
	if favChanged {
		a.favoritesRev++
	}
	for i := range a.recentPlayed {
		cp := a.recentPlayed[i].Channel.Clone()
		if store.StripChannelProxyID(cp, id) {
			a.recentPlayed[i].Channel = cp
		}
	}
	if a.proxyTestGen == nil {
		a.proxyTestGen = make(map[string]uint64)
	}
	a.proxyTestGen[id]++
	delete(a.proxyTesting, id)
	delete(a.proxyTestResults, id)
	a.setNotice("已删除代理", false)
	// Round 56: an open Add / Edit Config form that still has this proxy selected must not
	// keep a dangling choice, or its picker would come back blank. Fall it back to the global
	// proxy before the other windows are invalidated and rebuilt.
	a.dropDeletedProxyChoice(id)
	// Round 56: drop the deleted proxy from every other open window (Config Form / Main /
	// Player) right away, so no stale choice can be picked and saved back.
	a.invalidateOtherWindows()
}

// dropDeletedProxyChoice resets any open Add / Edit Config form selection bound to the named
// proxy id. The picker rebuilt after the delete shows "跟随全局代理" instead of a blank
// trigger for a value that is no longer among its options (Round 56).
func (a *app) dropDeletedProxyChoice(id string) {
	if strings.TrimSpace(a.formProxyChoice) == id {
		a.formProxyChoice = ""
	}
	if strings.TrimSpace(a.editCfgProxyID) == id {
		a.editCfgProxyID = ""
	}
}

func (a *app) testUserProxyAsync(p model.UserProxy) {
	if a.proxyTestResults == nil {
		a.proxyTestResults = make(map[string]string)
	}
	if a.proxyTestGen == nil {
		a.proxyTestGen = make(map[string]uint64)
	}
	if a.proxyTesting == nil {
		a.proxyTesting = make(map[string]bool)
	}
	if a.proxyTesting[p.ID] {
		return
	}
	host, hostErr := validateUserProxyHost(p.Host)
	if hostErr != nil || p.PortInt() <= 0 {
		a.proxyTestResults[p.ID] = "失败: 代理地址或端口无效"
		return
	}
	if _, parseErr := source.ParseProxyURL(p.Type, p.URLString()); parseErr != nil {
		a.proxyTestResults[p.ID] = "失败: " + parseErr.Error()
		return
	}
	a.proxyTestGen[p.ID]++
	gen := a.proxyTestGen[p.ID]
	a.proxyTestResults[p.ID] = "测速中..."
	if !a.hasDispatcher() {
		return
	}
	a.proxyTesting[p.ID] = true
	go func() {
		ctx, cancel := context.WithTimeout(a.baseContext(), 8*time.Second)
		defer cancel()
		dur, err := netx.TestProxyConnectivity(ctx, p.Type, host, p.PortInt(), p.Username, p.Password, "www.apple.com:443")
		a.dispatch(func() {
			if a.proxyTestGen[p.ID] != gen {
				return
			}
			delete(a.proxyTesting, p.ID)
			if _, ok := a.userProxyByID(p.ID); !ok {
				delete(a.proxyTestResults, p.ID)
				return
			}
			if a.proxyTestResults == nil {
				a.proxyTestResults = make(map[string]string)
			}
			if err != nil {
				a.proxyTestResults[p.ID] = "失败: " + err.Error()
			} else {
				a.proxyTestResults[p.ID] = fmt.Sprintf("连通 %dms", dur.Milliseconds())
			}
		})
	}()
}

func (a *app) openNewProxySheet() {
	a.resetConfirmOpen = false
	a.proxyEditID = ""
	a.proxyEditCanonical = false
	a.proxyFormName = ""
	a.proxyFormType = "HTTP"
	a.proxyFormHost = ""
	a.proxyFormPort = ""
	a.proxyFormUser = ""
	a.proxyFormPass = ""
	a.proxyFormErr = ""
	a.settingsCategoryID = "advanced"
	a.settingsSubSheet = "proxy"
}

func (a *app) clearProxySheetState() {
	a.proxyEditID = ""
	a.proxyEditCanonical = false
	a.proxyFormErr = ""
}

func (a *app) renderAPTVSettingsAdvanced(c *ui.Context) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }

	lobeSettingsGroup(c.Key("fs-decode"), tr("解码"), func() {
		lobeSettingsRow(c, "硬件解码", "", false, func() {
			choice.Switch(c.Key("set-hwdecode"), &a.settings.hardwareDecode, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "反交错", "开启后将强制软件解码并升高 CPU 占用", true, func() {
			choice.Switch(c.Key("set-deint"), &a.settings.autoDeinterlace, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "帧率翻倍", "开启后将强制软件解码并升高 CPU 占用", true, func() {
			choice.Switch(c.Key("set-deint-2x"), &a.settings.deinterlaceDoubleRate, choice.SwitchProps{})
		})
	})

	uaErr := ""
	if err := netx.ValidateUAExpr(a.settings.customUserAgent); err != nil {
		uaErr = err.Error()
	}
	lobeSettingsGroup(c.Key("fs-ua"), "User-Agent", func() {
		ui.Column(c).FillWidth().Padding(12, 14).Gap(10).Children(func() {
			ui.Field(c.Key("f-ua"), "全局默认 User-Agent", func() {
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Column(c).Grow(1).MinWidth(0).Children(func() {
							lobeInput(c.Key("set-ua-input"), &a.settings.customUserAgent, "", false, uaErr != "")
						})
						if action.Button(c.Key("set-ua-preview"), "预览随机", action.ButtonProps{
							Variant: action.Default,
							Size:    theme.Small,
						}).Clicked() {
							if out, err := netx.EvaluateUAExpr(a.settings.customUserAgent, nil, netx.DefaultMaxUAOutputLen); err == nil {
								a.uaPreviewResult = out
							} else {
								a.uaPreviewResult = "表达式错误：" + err.Error()
							}
						}
						if action.Button(c.Key("set-ua-reset"), "重置", action.ButtonProps{
							Variant: action.Text,
							Size:    theme.Small,
						}).Clicked() {
							a.settings.customUserAgent = defaultPlatformUserAgent()
							a.uaPreviewResult = ""
						}
					})
					if a.uaPreviewResult != "" {
						ui.Text(c, a.uaPreviewResult).FontSize(11.5).TextColor(tk.TextDescription)
					}
				})
			}).Description("支持 (a|b)、[0-9]{4}、RANDOM(8)").Error(uaErr)

			ui.Field(c.Key("f-cast-ua"), "增强投屏 User-Agent", func() {
				lobeInput(c.Key("set-cast-ua"), &a.settings.castUserAgent, defaultCastUserAgent, false, false)
			})
			ui.Field(c.Key("f-hdr"), "自定义全局 Header", func() {
				lobeTextArea(c.Key("set-hdr-input"), &a.settings.customHTTPHeaders, "每行一条 Name=Value", 2, 5, false, false)
			})
		})
	})

	lobeSettingsGroup(c.Key("fs-preview"), tr("预览图"), func() {
		lobeSettingsRow(c, "并发数量", "", false, func() {
			lobeNumberInput(c.Key("set-prev-conc"), &a.settings.previewConcurrency, 0, 99, 1, false)
		})
		lobeSettingsRow(c, "超时时间（秒）", "", true, func() {
			lobeNumberInput(c.Key("set-prev-to"), &a.settings.previewTimeout, 1, 99, 1, false)
		})
	})

	lobeSettingsGroup(c.Key("fs-net"), tr("网络"), func() {
		lobeSettingsRow(c, "当前网络类型", "", false, func() {
			lobeTag(c, a.netStatus.DisplayName(), display.TagInfo, display.TagFilled)
			if action.Button(c.Key("set-net-recheck"), "重新检测", action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				a.netStatus = netx.DetectNetworkStatus()
			}
		})
		if lobeSettingsSwitchRow(c, "set-sys-proxy", "系统 HTTP 代理", "", &a.settings.useSystemHTTPProxy, true) {
			a.syncManagedHTTPClient()
			a.syncSubtitleTranslator()
		}
		lobeSettingsRow(c, "RTSP 重定向检测", "", true, func() {
			choice.Switch(c.Key("set-rtsp-redir"), &a.settings.rtspRedirect, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "RTSP over TCP", "", true, func() {
			choice.Switch(c.Key("set-rtsp-tcp"), &a.settings.rtspOverTCP, choice.SwitchProps{})
		})
	})

	// Consolidated Proxy management section matching real APTV (17-advanced-bottom.png).
	customProxyErr := ""
	if a.settings.useCustomProxy {
		if _, err := source.ParseProxyURL(a.settings.customProxyType, a.settings.customProxyAddr); err != nil {
			customProxyErr = err.Error()
		}
	}
	lobeSettingsGroup(c.Key("fs-user-proxies"), tr("代理"), func() {
		if lobeSettingsSwitchRow(c, "set-custom-proxy", "使用全局自定义代理", "", &a.settings.useCustomProxy, false) {
			a.syncManagedHTTPClient()
			a.syncSubtitleTranslator()
		}
		if a.settings.useCustomProxy {
			prevType := a.settings.customProxyType
			prevAddr := a.settings.customProxyAddr
			ui.Column(c).FillWidth().Padding(0, 14, 12, 14).Gap(6).Children(func() {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					lobeSelectString(c.Key("set-proxy-type"), &a.settings.customProxyType, []string{"HTTP", "SOCKS5"}, 110, false)
					ui.Column(c).Grow(1).MinWidth(0).Children(func() {
						lobeInput(c.Key("set-proxy-addr"), &a.settings.customProxyAddr, "host:port", false, customProxyErr != "")
					})
				})
				if customProxyErr != "" {
					ui.Text(c, customProxyErr).FontSize(11.5).TextColor(tk.Error)
				}
			})
			if prevType != a.settings.customProxyType || prevAddr != a.settings.customProxyAddr {
				a.syncManagedHTTPClient()
				a.syncSubtitleTranslator()
			}
		}

		lobeSettingsRow(c, "命名代理服务器", "可供单个配置单独绑定", true, func() {
			if action.Button(c.Key("uproxy-open-add"), "+ 添加代理", action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).Clicked() {
				a.openNewProxySheet()
			}
		})

		for _, p := range a.userProxies {
			layout.Divider(c, layout.DividerProps{})
			ui.Row(c.Key("uproxy-row-"+p.ID)).FillWidth().Padding(9, 14).AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Text(c, p.DisplayName()).FontSize(13).FontWeight(500).TextColor(tk.Text).SingleLine()
						lobeTag(c, p.Type, display.TagInfo, display.TagFilled)
						if res := a.proxyTestResults[p.ID]; res != "" {
							ui.Text(c, res).FontSize(11).TextColor(tk.TextDescription).SingleLine()
						}
					})
					ui.Text(c, net.JoinHostPort(strings.Trim(strings.TrimSpace(p.Host), "[]"), strings.TrimSpace(p.Port))).FontSize(11).TextColor(tk.TextDescription).SingleLine()
				})
				if action.Button(c.Key("uproxy-test-"+p.ID), "测速", action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Disabled(a.proxyTesting[p.ID]).Clicked() {
					a.testUserProxyAsync(p)
				}
				if action.Button(c.Key("uproxy-edit-"+p.ID), "编辑", action.ButtonProps{
					Variant: action.Filled,
					Size:    theme.Small,
				}).Clicked() {
					a.proxyEditID = p.ID
					a.proxyEditCanonical = true
					a.proxyFormName = p.Name
					a.proxyFormType = p.Type
					a.proxyFormHost = p.Host
					a.proxyFormPort = p.Port
					a.proxyFormUser = p.Username
					a.proxyFormPass = p.Password
					a.proxyFormErr = ""
					a.settingsSubSheet = "proxy"
				}
				if action.Button(c.Key("uproxy-del-"+p.ID), "删除", action.ButtonProps{
					Variant: action.Text,
					Size:    theme.Small,
				}).TextColor(tk.Error).Clicked() {
					a.requestDeleteUserProxy(p.ID)
				}
			})
		}
	})

	lobeSettingsGroup(c.Key("fs-dlna-recv"), "DLNA 投屏接收端", func() {
		lobeSettingsRow(c, "开启本机投屏接收", a.dlnaRecvErr, false, func() {
			if a.dlnaRecvRunning {
				lobeTag(c, "监听 "+a.dlnaRecvAddr, display.TagSuccess, display.TagFilled)
			}
			recvOn := a.dlnaRecvRunning
			sw := choice.Switch(c.Key("set-dlna-recv"), &recvOn, choice.SwitchProps{})
			if sw.Changed() {
				if recvOn {
					a.startDLNAReceiver()
				} else {
					a.stopDLNAReceiver()
				}
			}
		})
	})
}

func (a *app) testSubtitleTranslationAsync() {
	if a.subTestBusy {
		return
	}
	a.syncSubtitleTranslator()
	a.subTestGen++
	gen := a.subTestGen
	a.subTestBusy = true
	a.subTestErr = ""
	a.subTestResult = ""
	if !a.hasDispatcher() {
		a.subTestBusy = false
		return
	}
	tr := a.subTranslator
	go func() {
		ctx, cancel := context.WithTimeout(a.baseContext(), 12*time.Second)
		defer cancel()
		lat, sample, err := tr.TestConnection(ctx)
		a.dispatch(func() {
			if a.subTestGen != gen {
				return
			}
			a.subTestBusy = false
			if err != nil {
				a.subTestErr = err.Error()
				a.setNotice("翻译服务检测失败："+err.Error(), true)
			} else {
				a.subTestResult = fmt.Sprintf("连通正常 (%dms) · 示例译文：%s", lat.Milliseconds(), sample)
				a.setNotice("翻译服务检测通过", false)
			}
		})
	}()
}

func (a *app) asrDownloadHTTPClient() (*http.Client, error) {
	baseClient, err := a.effectiveHTTPClient()
	if err != nil {
		return nil, err
	}
	// Clone client with Timeout=0 so the 10-minute download context governs large ASR archives
	// instead of the 15-second metadata client timeout.
	dlClient := *baseClient
	dlClient.Timeout = 0
	return &dlClient, nil
}

func (a *app) downloadASRModelAsync(target subtitle.ASRModelSpec, force bool) {
	if a.asrDownloading || !a.hasDispatcher() {
		return
	}
	if target.Installed && !force {
		a.asrDownloadMsg = "模型已安装：" + target.LocalPath
		return
	}
	dlClient, err := a.asrDownloadHTTPClient()
	if err != nil {
		a.asrDownloadMsg = "代理配置错误：" + err.Error()
		return
	}
	a.asrDownloading = true
	a.asrDownloadMsg = "正在下载并校验模型 " + target.Name + "..."
	go func() {
		ctx, cancel := context.WithTimeout(a.baseContext(), 10*time.Minute)
		defer cancel()
		dir, dlErr := subtitle.DownloadASRModel(ctx, dlClient, target, "")
		a.dispatch(func() {
			a.asrDownloading = false
			if dlErr != nil {
				a.asrDownloadMsg = "下载失败：" + dlErr.Error()
				a.setNotice("ASR 模型下载失败："+dlErr.Error(), true)
			} else {
				a.asrDownloadMsg = "模型已安装至：" + dir
				a.setNotice("ASR 语音模型下载完成", false)
			}
		})
	}()
}

func asrDisplayNameForID(id string) string {
	switch id {
	case "mandarin":
		return "中文流式"
	case "english":
		return "英语流式"
	case "cantonese":
		return "粤语"
	case "japanese":
		return "日语"
	case "korean":
		return "韩语"
	case "spanish":
		return "西班牙语"
	case "german":
		return "德语"
	case "french":
		return "法语"
	default:
		return id
	}
}

func (a *app) renderAPTVSettingsAI(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	asrModels := settingsProbeCacheFor(c).asrModels(time.Now())
	installedCount := 0
	for _, m := range asrModels {
		if m.Installed {
			installedCount++
		}
	}

	lobeSettingsGroup(c.Key("fs-asr"), tr("AI 字幕"), func() {
		if lobeSettingsLinkRow(c, "ai-open-models", tr("语音识别模型"),
			fmt.Sprintf("已安装 %d / %d 个本地模型", installedCount, len(asrModels)), a.settings.asrModelName, false) {
			a.settingsSubSheet = "asr"
		}
		if lobeSettingsLinkRow(c, "ai-open-style", tr("字幕样式"),
			fmt.Sprintf("主字号 %.0f · 原文 %.0f", a.settings.subMainFontSize, a.settings.subOrigFontSize), "", true) {
			a.settingsSubSheet = "substyle"
		}
		lobeSettingsRow(c, "起播自动开启实时字幕", "", true, func() {
			choice.Switch(c.Key("set-ai-auto"), &a.settings.autoRealtimeSubtitle, choice.SwitchProps{})
		})
	})

	lobeSettingsGroup(c.Key("fs-trans"), "实时翻译", func() {
		lobeSettingsRow(c, "启用字幕翻译", "", false, func() {
			choice.Switch(c.Key("set-ai-trans"), &a.settings.enableSubTranslation, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "有效性自动检测", "翻译异常时在字幕区域提示", true, func() {
			choice.Switch(c.Key("set-ai-valid"), &a.settings.validateTranslation, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "目标语言", "", true, func() {
			selectedLang := a.settings.subTargetLang
			if selectedLang == "繁體中文" {
				selectedLang = "繁體中文（台灣）"
			}
			prevLang := selectedLang
			lobeSelectString(c.Key("set-ai-lang"), &selectedLang, subtitleTargetLanguageOptions, 176, !a.settings.enableSubTranslation)
			if selectedLang != prevLang {
				a.settings.subTargetLang = selectedLang
			}
		})
		lobeSettingsRow(c, "翻译模式", "", true, func() {
			lobeSelectString(c.Key("set-ai-mode"), &a.settings.subTranslationMode, []string{"双语", "仅译文"}, 156, !a.settings.enableSubTranslation)
		})
		if lobeSettingsLinkRow(c, "ai-open-translator", tr("翻译服务配置"), "配置服务商凭据并检测连通性", a.settings.subProvider, true) {
			a.settingsSubSheet = "translator"
		}
	})
}

func (a *app) renderAPTVSettingsLab(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	// Matches real APTV 19-lab.png: FCC, HLS preselection, PLTV->TVOD, Enhanced System Player.
	lobeSettingsGroup(c.Key("fs-lab"), tr("实验性功能"), func() {
		lobeSettingsRow(c, "组播 FCC 优化", "加速 RTP/UDP 组播流起播", false, func() {
			choice.Switch(c.Key("set-fcc"), &a.settings.optimizeMulticast, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "多码率 HLS 起播预选", "根据首选清晰度预先挑选 HLS 码流", true, func() {
			choice.Switch(c.Key("set-hls-pre"), &a.settings.hlsVariantPreselect, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "回看地址 PLTV 替换为 TVOD", "", true, func() {
			choice.Switch(c.Key("set-pltv-tvod"), &a.settings.lookBackReplacePLTV, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "增强版系统播放器", "系统引擎播流异常时自动回退 FFmpeg 增强转封装", true, func() {
			choice.Switch(c.Key("set-enh-sys"), &a.settings.enhancedSystemPlayer, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "悬浮播放样式", "打开播放器时默认窗口置顶", true, func() {
			choice.Switch(c.Key("set-lab-float"), &a.settings.floatPlayer, choice.SwitchProps{})
		})
		lobeSettingsRow(c, "扫源工具", "", true, func() {
			if action.Button(c.Key("set-lab-scan"), "打开扫源", action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				if !a.hasScanWindow() {
					a.focusMainWindow()
				}
				a.openScanModal()
			}
		})
	})
}

func (a *app) renderAPTVSettingsAbout(c *ui.Context) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	lobeSettingsGroup(c.Key("fs-about"), tr("关于 kankan"), func() {
		ui.Row(c).FillWidth().Padding(16, 18).AlignItems(ui.Center).Gap(14).Children(func() {
			ui.Box(c).Size(44, 44).Radius(12).Center().Background(tk.Primary).Children(func() {
				ui.Icon(c, lucide.Tv()).FontSize(22).TextColor(tk.PrimaryForeground)
			})
			ui.Column(c).Grow(1).Gap(2).Children(func() {
				ui.Text(c, "kankan").FontSize(16).FontWeight(700).TextColor(tk.TextHeading)
				ui.Text(c, "版本 1.0.0 · 跨平台原生桌面 IPTV 播放器").FontSize(12).TextColor(tk.TextDescription)
			})
		})
		lobeSettingsRow(c, "核心组件", "MyGo GPU · Lobe MyGo · MoeForge/moego · SQLite · FFmpeg · DLNA/UPnP", true, nil)
	})
}

// renderDeleteUserProxyConfirm asks before removing a named proxy, since deletion also
// unbinds every config, channel, and favorite pointing at it. "取消" is last, so it is
// the default button and Enter cancels safely.
func (a *app) renderDeleteUserProxyConfirm(c *ui.Context, id string) {
	p, ok := a.userProxyByID(id)
	if !ok {
		a.settingsSubSheet = ""
		return
	}
	title := "删除命名代理「" + p.DisplayName() + "」"
	message := "删除后，已绑定该代理的配置、频道与收藏将恢复使用全局代理，且无法恢复。确定删除吗？"
	open := true
	switch ui.AlertDialog(c.Key("alert-delete-uproxy"), &open, title, message, "确认删除", "取消") {
	case 0:
		a.deleteUserProxy(p.ID)
		a.settingsSubSheet = ""
	case 1, ui.AlertDismissed:
		a.settingsSubSheet = ""
	}
}

// renderSettingsSubSheets renders APTV-style dedicated modal sheets for 标签栏, 语音识别模型,
// 字幕样式 (with live bilingual preview), 翻译服务配置, and 添加/编辑代理.
func (a *app) renderSettingsSubSheets(c *ui.Context) {
	// A pending named-proxy delete is stored in settingsSubSheet; show its safe
	// confirmation instead of a subpage sheet.
	if id, ok := strings.CutPrefix(a.settingsSubSheet, pendingProxyDeletePrefix); ok && id != "" {
		a.renderDeleteUserProxyConfirm(c, id)
		return
	}
	open := a.settingsSubSheet != ""
	if !open {
		return
	}
	tk := lobeTokens(c)
	_, winH := c.Size()
	tabScrollMaxH := float32(420)
	asrScrollMaxH := float32(360)
	subStyleMaxH := float32(340)
	transScrollMaxH := float32(340)
	if winH > 0 {
		tabScrollMaxH = max(180, min(420, winH-160))
		asrScrollMaxH = max(160, min(360, winH-180))
		subStyleMaxH = max(120, min(340, winH-290))
		transScrollMaxH = max(160, min(340, winH-220))
	}
	m := lobeModal(c.Key("modal-settings-sub-"+a.settingsSubSheet), &open, func() {
		switch a.settingsSubSheet {
		case "tabbar":
			ui.Column(c).Width(460).Gap(12).Children(func() {
				lobeModalHeader(c, "标签栏", false, "sub-tab-close", "完成", func() {
					a.settingsSubSheet = ""
				})
				layout.ScrollArea(c.Key("sub-tab-scroll"), layout.ScrollAreaProps{}, func() {
					lobeSettingsGroup(c.Key("sub-tab-grp"), "", func() {
						lobeSettingsRow(c, "默认启动标签页", "", false, func() {
							lobeSelectString(c.Key("set-default-tab"), &a.settings.defaultTab, []string{"频道", "收藏", "配置", "搜索"}, 144, false)
						})
						lobeSettingsRow(c, "显示最近播放", "", true, func() {
							choice.Switch(c.Key("set-show-recent"), &a.settings.showRecently, choice.SwitchProps{})
						})
						if a.settings.showRecently {
							lobeSettingsRow(c, "最近播放上限", "", true, func() {
								lobeNumberInput(c.Key("set-recent-max"), &a.settings.recentlyMax, 1, 50, 1, false)
							})
						}
						visibleTabs := 0
						for _, on := range []bool{
							a.settings.showChannelTab,
							a.settings.showFavoriteTab,
							a.settings.showConfigTab,
							a.settings.showSearchTab,
						} {
							if on {
								visibleTabs++
							}
						}
						lastTabDesc := func(on bool) string {
							if on && visibleTabs <= 1 {
								return "至少保留一个可见标签页"
							}
							return ""
						}
						lobeSettingsRow(c, "显示「频道」", lastTabDesc(a.settings.showChannelTab), true, func() {
							choice.Switch(c.Key("set-show-ch-tab"), &a.settings.showChannelTab, choice.SwitchProps{}).
								Label("切换「频道」标签页").
								Disabled(a.settings.showChannelTab && visibleTabs <= 1)
						})
						lobeSettingsRow(c, "显示「收藏」", lastTabDesc(a.settings.showFavoriteTab), true, func() {
							choice.Switch(c.Key("set-show-fav-tab"), &a.settings.showFavoriteTab, choice.SwitchProps{}).
								Label("切换「收藏」标签页").
								Disabled(a.settings.showFavoriteTab && visibleTabs <= 1)
						})
						lobeSettingsRow(c, "显示「配置」", lastTabDesc(a.settings.showConfigTab), true, func() {
							choice.Switch(c.Key("set-show-cfg-tab"), &a.settings.showConfigTab, choice.SwitchProps{}).
								Label("切换「配置」标签页").
								Disabled(a.settings.showConfigTab && visibleTabs <= 1)
						})
						lobeSettingsRow(c, "显示「设置」", "始终保留以便随时调整偏好", true, func() {
							locked := true
							choice.Switch(c.Key("set-show-set-tab"), &locked, choice.SwitchProps{}).Disabled(true)
						})
						lobeSettingsRow(c, "显示「搜索」", lastTabDesc(a.settings.showSearchTab), true, func() {
							choice.Switch(c.Key("set-show-search-tab"), &a.settings.showSearchTab, choice.SwitchProps{}).
								Label("切换「搜索」标签页").
								Disabled(a.settings.showSearchTab && visibleTabs <= 1)
						})
					})
				}).FillWidth().MaxHeight(tabScrollMaxH)
			})

		case "asr":
			models := settingsProbeCacheFor(c).asrModels(time.Now())
			ui.Column(c).Width(540).Gap(12).Children(func() {
				lobeModalHeader(c, "语音识别模型", a.asrDownloading, "sub-asr-close", "完成", func() {
					if !a.asrDownloading {
						a.asrDownloadMsg = ""
					}
					a.settingsSubSheet = ""
				})
				if a.asrDownloadMsg != "" {
					ui.Text(c, a.asrDownloadMsg).FontSize(12).TextColor(tk.TextDescription)
				}
				layout.ScrollArea(c.Key("sub-asr-scroll"), layout.ScrollAreaProps{}, func() {
					lobeSettingsGroup(c.Key("sub-asr-list"), "", func() {
						for i, mdl := range models {
							if i > 0 {
								layout.Divider(c, layout.DividerProps{})
							}
							dispName := asrDisplayNameForID(mdl.ID)
							chosen := a.settings.asrModelName == dispName
							ui.Row(c.Key("asr-row-"+mdl.ID)).FillWidth().Padding(10, 14).AlignItems(ui.Center).Gap(10).Children(func() {
								ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
									ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
										ui.Text(c, dispName).FontSize(13.5).FontWeight(500).TextColor(tk.Text)
										lobeTag(c, mdl.Runtime, "", display.TagFilled)
										if mdl.Installed {
											lobeTag(c, "已安装", display.TagSuccess, display.TagFilled)
										}
									})
									ui.Text(c, mdl.Name+" · "+mdl.Language).FontSize(11).TextColor(tk.TextDescription)
								})
								if subtitle.SupportsAutoDownload(mdl) {
									dlLabel := "下载"
									if mdl.Installed {
										dlLabel = "重新下载"
									}
									if action.Button(c.Key("asr-dl-"+mdl.ID), dlLabel, action.ButtonProps{
										Variant: action.Default,
										Size:    theme.Small,
									}).Disabled(a.asrDownloading).Clicked() {
										a.downloadASRModelAsync(mdl, mdl.Installed)
									}
								} else if action.Button(c.Key("asr-open-"+mdl.ID), "手动下载", action.ButtonProps{
									Variant: action.Default,
									Size:    theme.Small,
								}).Clicked() {
									if a.isLiveUI() && strings.TrimSpace(mdl.DownloadURL) != "" {
										_ = mygo.Shell.OpenExternal(mdl.DownloadURL)
									}
									a.asrDownloadMsg = "请在浏览器中下载模型文件并放入：" + mdl.LocalPath
									if mdl.LocalPath == "" {
										a.asrDownloadMsg = "已打开模型下载页：" + mdl.DownloadURL
									}
								}
								if mdl.Installed {
									if action.Button(c.Key("asr-del-"+mdl.ID), "删除", action.ButtonProps{
										Variant: action.Text,
										Size:    theme.Small,
									}).TextColor(tk.Error).Disabled(a.asrDownloading).Clicked() {
										a.asrDeleteConfirmSpec = mdl
										a.asrDeleteConfirmName = dispName
										a.asrDeleteConfirmOpen = true
									}
								}
								selLbl := "选用"
								selVar := action.Filled
								if chosen {
									selLbl = "使用中"
									selVar = action.Primary
								}
								if action.Button(c.Key("asr-pick-"+mdl.ID), selLbl, action.ButtonProps{
									Variant: selVar,
									Size:    theme.Small,
								}).Clicked() {
									a.settings.asrModelName = dispName
								}
							})
						}
					})
				}).FillWidth().MaxHeight(asrScrollMaxH)
			})

		case "substyle":
			a.settings.subTextColor = sanitizeSettingsHexColor(a.settings.subTextColor, defaultUISettings().subTextColor)
			ui.Column(c).Width(520).Gap(12).Children(func() {
				lobeModalHeader(c, "字幕样式", false, "sub-style-close", "完成", func() {
					a.settingsSubSheet = ""
				})
				// Live bilingual subtitle preview sharing the exact playback styling function!
				ui.Box(c).FillWidth().Height(96).Radius(tk.BorderRadiusLG).Center().Clip().Background(ui.Hex("#141418")).Border(1, tk.Border).Children(func() {
					a.renderSubtitleBubble(c, "Breaking news live tonight", "今晚直播突发新闻")
				})
				layout.ScrollArea(c.Key("sub-style-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Padding(0, 0, 2, 0).Children(func() {
						lobeSettingsGroup(c.Key("sub-style-grp"), "", func() {
							lobeSettingsRow(c, "文字颜色", "", false, func() {
								colors := [][2]string{{"白色", "#FFFFFF"}, {"黄色", "#FDE047"}, {"浅蓝", "#7DD3FC"}, {"浅绿", "#86EFAC"}}
								for _, clr := range colors {
									v := action.Default
									if strings.EqualFold(a.settings.subTextColor, clr[1]) {
										v = action.Primary
									}
									if action.Button(c.Key("sub-clr-"+clr[1]), clr[0], action.ButtonProps{
										Variant: v,
										Size:    theme.Small,
									}).Clicked() {
										a.settings.subTextColor = clr[1]
									}
								}
							})
							lobeSettingsRow(c, "主字幕字号", "", true, func() {
								lobeNumberInput(c.Key("set-ai-mainsz"), &a.settings.subMainFontSize, 10, 150, 2, false)
							})
							lobeSettingsRow(c, "原文字号", "", true, func() {
								lobeNumberInput(c.Key("set-ai-origsz"), &a.settings.subOrigFontSize, 10, 150, 2, false)
							})
							lobeSettingsRow(c, "背景不透明度", "", true, func() {
								lobeNumberInput(c.Key("set-ai-bgop"), &a.settings.subBgOpacity, 0, 1, 0.1, false)
							})
							lobeSettingsRow(c, "描边 / 阴影强度", "", true, func() {
								lobeNumberInput(c.Key("set-ai-outline"), &a.settings.subOutlineWidth, 0, 5, 0.5, false)
							})
							lobeSettingsSwitchRow(c, "set-ai-swap", "双语轨道上下交换", "", &a.settings.subBilingualSwap, true)
							lobeSettingsSwitchRow(c, "set-ai-float", "悬浮样式", "", &a.settings.subFloating, true)
						})
					})
				}).FillWidth().MaxHeight(subStyleMaxH)
				ui.Row(c).Justify(ui.End).Shrink(0).Children(func() {
					if action.Button(c.Key("sub-style-reset"), "恢复默认样式", action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Clicked() {
						def := defaultUISettings()
						a.settings.subTextColor = def.subTextColor
						a.settings.subBgOpacity = def.subBgOpacity
						a.settings.subMainFontSize = def.subMainFontSize
						a.settings.subOrigFontSize = def.subOrigFontSize
						a.settings.subOutlineWidth = def.subOutlineWidth
						a.settings.subBilingualSwap = def.subBilingualSwap
						a.settings.subFloating = def.subFloating
					}
				})
			})

		case "translator":
			prevProv, prevMSCustom, prevMSKey, prevMSRegion := a.settings.subProvider, a.settings.subMSCustom, a.settings.subMSKey, a.settings.subMSRegion
			prevGGCustom, prevGGKey, prevDLKey, prevDLEP := a.settings.subGoogleCustom, a.settings.subGoogleKey, a.settings.subDeepLKey, a.settings.subDeepLEndpoint
			prevTCID, prevTCKey, prevTCRegion := a.settings.subTencentID, a.settings.subTencentKey, a.settings.subTencentRegion
			prevMTURL, prevMTKey := a.settings.subMTranURL, a.settings.subMTranKey
			prevLLMURL, prevLLMKey, prevLLMModel := a.settings.subLLMBaseURL, a.settings.subLLMKey, a.settings.subLLMModel
			ui.Column(c).Width(520).Gap(12).Children(func() {
				lobeModalHeader(c, "翻译服务配置", a.subTestBusy, "sub-tr-close", "完成", func() {
					a.subTestGen++
					a.subTestBusy = false
					a.subTestResult = ""
					a.subTestErr = ""
					a.settingsSubSheet = ""
				})
				layout.ScrollArea(c.Key("sub-tr-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Gap(10).Padding(0, 4, 4, 0).Children(func() {
						ui.Field(c.Key("f-ai-provider"), "翻译服务商", func() {
							lobeSelectString(c.Key("set-ai-provider"), &a.settings.subProvider, []string{"免费翻译（Edge 通道）", "微软", "谷歌", "DeepL", "腾讯", "MTranServer", "LLM"}, 220, false)
						})

						switch a.settings.subProvider {
						case "微软":
							ui.Field(c.Key("f-ms-custom"), "使用自定义 Azure Key", func() {
								choice.Switch(c.Key("set-ms-custom"), &a.settings.subMSCustom, choice.SwitchProps{})
							})
							if a.settings.subMSCustom {
								ui.Field(c.Key("f-ms-key"), "Azure API Key", func() {
									lobePasswordInput(c.Key("set-ms-key"), &a.settings.subMSKey, "", false, false)
								})
								ui.Field(c.Key("f-ms-region"), "区域 (Region)", func() {
									lobeInput(c.Key("set-ms-region"), &a.settings.subMSRegion, "global / eastasia", false, false)
								})
							}
						case "谷歌":
							ui.Field(c.Key("f-gg-custom"), "使用自定义 Cloud API Key", func() {
								choice.Switch(c.Key("set-gg-custom"), &a.settings.subGoogleCustom, choice.SwitchProps{})
							})
							if a.settings.subGoogleCustom {
								ui.Field(c.Key("f-gg-key"), "Google Translate API Key", func() {
									lobePasswordInput(c.Key("set-gg-key"), &a.settings.subGoogleKey, "", false, false)
								})
							}
						case "DeepL":
							ui.Field(c.Key("f-dl-key"), "DeepL Auth Key", func() {
								lobePasswordInput(c.Key("set-dl-key"), &a.settings.subDeepLKey, "xxxx:fx", false, false)
							})
							ui.Field(c.Key("f-dl-ep"), "自定义端点（可选）", func() {
								lobeInput(c.Key("set-dl-ep"), &a.settings.subDeepLEndpoint, "留空自动选择", false, false)
							})
						case "腾讯":
							ui.Field(c.Key("f-tc-id"), "SecretId", func() {
								lobeInput(c.Key("set-tc-id"), &a.settings.subTencentID, "", false, false)
							})
							ui.Field(c.Key("f-tc-key"), "SecretKey", func() {
								lobePasswordInput(c.Key("set-tc-key"), &a.settings.subTencentKey, "", false, false)
							})
							ui.Field(c.Key("f-tc-region"), "地域", func() {
								lobeInput(c.Key("set-tc-region"), &a.settings.subTencentRegion, "ap-guangzhou", false, false)
							})
						case "MTranServer":
							ui.Field(c.Key("f-mt-url"), "服务器地址", func() {
								lobeInput(c.Key("set-mt-url"), &a.settings.subMTranURL, "http://127.0.0.1:8989", false, false)
							})
							ui.Field(c.Key("f-mt-key"), "API Token（可选）", func() {
								lobePasswordInput(c.Key("set-mt-key"), &a.settings.subMTranKey, "", false, false)
							})
						case "LLM":
							ui.Field(c.Key("f-llm-url"), "OpenAI 兼容 Base URL", func() {
								lobeInput(c.Key("set-llm-url"), &a.settings.subLLMBaseURL, "https://api.openai.com/v1", false, false)
							})
							ui.Field(c.Key("f-llm-key"), "API Key", func() {
								lobePasswordInput(c.Key("set-llm-key"), &a.settings.subLLMKey, "", false, false)
							})
							ui.Field(c.Key("f-llm-model"), "模型名称", func() {
								lobeInput(c.Key("set-llm-model"), &a.settings.subLLMModel, "gpt-4o-mini / qwen-turbo", false, false)
							})
							ui.Field(c.Key("f-llm-ctx"), "携带上下文语境", func() {
								ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
									choice.Switch(c.Key("set-llm-ctx"), &a.settings.subLLMEnableCtx, choice.SwitchProps{})
									if a.settings.subLLMEnableCtx {
										ui.Text(c, "历史行数").FontSize(12).TextColor(tk.TextSecondary)
										lobeNumberInput(c.Key("set-llm-ctx-n"), &a.settings.subLLMMaxCtx, 1, 20, 1, false)
									}
								})
							})
							ui.Field(c.Key("f-ai-llm"), "关闭思考模式", func() {
								choice.Switch(c.Key("set-ai-llm-nothink"), &a.settings.subLLMDisableThink, choice.SwitchProps{})
							})
						}

						if a.subTestResult != "" {
							feedback.Alert(c, a.subTestResult, feedback.AlertProps{Type: feedback.Success})
						}
						if a.subTestErr != "" {
							feedback.Alert(c, a.subTestErr, feedback.AlertProps{Type: feedback.Error})
						}
					})
				}).FillWidth().MaxHeight(transScrollMaxH)

				ui.Row(c).Justify(ui.End).Gap(8).Shrink(0).Children(func() {
					if action.Button(c.Key("set-ai-test-btn"), "检测翻译服务", action.ButtonProps{
						Variant: action.Primary,
					}).Disabled(a.subTestBusy).Clicked() {
						a.testSubtitleTranslationAsync()
					}
				})
			})
			if a.settings.subProvider != prevProv || a.settings.subMSCustom != prevMSCustom || a.settings.subMSKey != prevMSKey || a.settings.subMSRegion != prevMSRegion ||
				a.settings.subGoogleCustom != prevGGCustom || a.settings.subGoogleKey != prevGGKey || a.settings.subDeepLKey != prevDLKey || a.settings.subDeepLEndpoint != prevDLEP ||
				a.settings.subTencentID != prevTCID || a.settings.subTencentKey != prevTCKey || a.settings.subTencentRegion != prevTCRegion ||
				a.settings.subMTranURL != prevMTURL || a.settings.subMTranKey != prevMTKey ||
				a.settings.subLLMBaseURL != prevLLMURL || a.settings.subLLMKey != prevLLMKey || a.settings.subLLMModel != prevLLMModel {
				a.subTestGen++
				a.subTestBusy = false
				a.subTestResult = ""
				a.subTestErr = ""
			}

		case "proxy":
			title := "添加代理"
			btnLbl := "添加代理"
			if a.proxyEditID != "" {
				title = "编辑代理"
				btnLbl = "更新代理"
			}
			ui.Column(c).Width(460).Gap(12).Children(func() {
				lobeModalHeader(c, title, false, "sub-proxy-close", "取消", func() {
					a.clearProxySheetState()
					a.settingsSubSheet = ""
				})
				ui.Row(c).FillWidth().Gap(10).Children(func() {
					ui.Field(c.Key("f-uproxy-name"), "名称", func() {
						lobeInput(c.Key("uproxy-name"), &a.proxyFormName, "例如：香港线路（可选）", false, false)
					}).Grow(1)
					ui.Field(c.Key("f-uproxy-type"), "类型", func() {
						lobeSelectString(c.Key("uproxy-type"), &a.proxyFormType, []string{"HTTP", "SOCKS5"}, 110, false)
					}).Shrink(0)
				})
				ui.Row(c).FillWidth().Gap(10).Children(func() {
					ui.Field(c.Key("f-uproxy-host"), "服务器地址 *", func() {
						lobeInput(c.Key("uproxy-host"), &a.proxyFormHost, "127.0.0.1", false, a.proxyFormErr != "")
					}).Grow(2)
					ui.Field(c.Key("f-uproxy-port"), "端口 *", func() {
						lobeInput(c.Key("uproxy-port"), &a.proxyFormPort, "7890", false, a.proxyFormErr != "")
					}).Grow(1)
				})
				ui.Row(c).FillWidth().Gap(10).Children(func() {
					ui.Field(c.Key("f-uproxy-user"), "用户名", func() {
						lobeInput(c.Key("uproxy-user"), &a.proxyFormUser, "可选", false, false)
					}).Grow(1)
					ui.Field(c.Key("f-uproxy-pass"), "密码", func() {
						lobePasswordInput(c.Key("uproxy-pass"), &a.proxyFormPass, "可选", false, false)
					}).Grow(1)
				})
				if a.proxyFormErr != "" {
					feedback.Alert(c, a.proxyFormErr, feedback.AlertProps{Type: feedback.Error})
				}
				ui.Row(c).Justify(ui.End).Gap(8).Children(func() {
					if action.Button(c.Key("uproxy-save"), btnLbl, action.ButtonProps{
						Variant: action.Primary,
					}).Clicked() {
						a.saveUserProxyForm()
					}
				})
			})
		}
	})
	if m.Dismissed() || !open {
		switch a.settingsSubSheet {
		case "proxy":
			a.clearProxySheetState()
		case "translator":
			a.subTestGen++
			a.subTestBusy = false
			a.subTestResult = ""
			a.subTestErr = ""
		case "asr":
			if !a.asrDownloading {
				a.asrDownloadMsg = ""
			}
		}
		a.settingsSubSheet = ""
	}
}
