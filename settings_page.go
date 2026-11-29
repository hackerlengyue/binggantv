package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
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
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"kankan/internal/epg"
	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/netx"
	"kankan/internal/player"
	"kankan/internal/preview"
	"kankan/internal/source"
	"kankan/internal/store"
	"kankan/internal/subtitle"
)

// defaultMTranServerIndicator mirrors internal/subtitle's built-in MTranServer address so the
// Settings sheet can show it while subMTranCustom is off (APTV Ch. 9.3).
const defaultMTranServerIndicator = "https://mt.aptv.app"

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

// backupSaveDialog and backupOpenDialog are the native pickers behind the backup
// rows. They are variables so tests can observe the window each sheet attaches to;
// production always uses mygo's dialogs.
var (
	backupSaveDialog = mygo.Dialog.Save
	backupOpenDialog = mygo.Dialog.Open
)

// settingsHomePodRestart restarts single-stream playback so a HomePod mode change
// takes effect. Tests replace it to observe that only a confirmed change restarts
// playback, never a pending confirmation.
var settingsHomePodRestart = func(a *app) { a.restartPlayerPlayback() }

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

// asrCatalogRev advances whenever the local ASR model files change: a model finished
// downloading, or a model was deleted from disk. Unlike a plain invalidation it reaches
// every open Settings probe cache, so the model shows as installed (or gone) on the very
// next frame instead of after settingsProbeTTL (Agy #2 P0-7).
var asrCatalogRev atomic.Uint64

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
	asrRev    uint64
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
// scans and temp-dir cleanup on every Settings UI build pass. A catalog revision bump
// (a download completed or a model was deleted) re-scans immediately, whatever the TTL.
func (p *settingsProbeCache) asrModels(now time.Time, rev uint64) []subtitle.ASRModelSpec {
	if !p.asrLoaded || p.asrRev != rev || now.Sub(p.asrAt) >= settingsProbeTTL {
		p.asrLoaded = true
		p.asrAt = now
		p.asrRev = rev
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
	// Arabic reads right to left: apply the language's direction before any child
	// is built, so the whole Settings window (and its sheets) mirror together.
	lobeApplyLangDirection(c, a.settings.language)
	// Escape first dismisses the topmost sheet or About modal, and only with
	// nothing open closes the Settings window; confirmation dialogs above it own
	// the key themselves (settingsHandleEscape stands down while one is armed).
	c.OnWindowShortcut(0, ui.KeyEscape, a.settingsHandleEscape)
	tk := lobeTokens(c)
	vibrant := c.Vibrancy() && a.settings.appearance == "跟随系统"
	if vibrant {
		c.Root().Background(ui.Transparent)
	} else {
		c.Root().Background(tk.BgLayout)
	}

	// Sidebar collapse shortcuts belong to the Main window (Agy #2 P2-8): the Settings
	// window has no sidebar of its own, so pressing them here did something invisible.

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
						if item.id == "reset" {
							// Keep the destructive action apart from the navigation items
							// (Agy #2 P1-7) instead of letting it read as one more tab.
							layout.Divider(c, layout.DividerProps{}).Margin(6, 4)
						}
						active := a.settingsCategoryID == item.id && !item.danger
						// The rail is icon + title only: the second-line subtitles were
						// redundant at this width (Agy #2 P1-6).
						if lobeSettingsNavRow(c, "set-nav-"+item.id, item.icon, ui.Hex(item.badgeHex),
							tr(item.title), "", active, item.danger) {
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

	// About → 更新日志 / 常见问题 sheets.
	a.renderAboutInfoModals(c)

	// Safe confirmation dialog for Settings Reset: 取消 takes the focus and is the
	// dialog's Enter default, so Enter cancels safely even after a click on the body.
	resetPerformed := false
	switch settingsAlertDialog(c, "alert-reset-settings", &a.resetConfirmOpen,
		tr("恢复所有设置"),
		tr("仅重置应用偏好设置与侧边栏布局，不会删除配置源、收藏、最近播放。部分设置需要重启 App 后生效。确定恢复默认吗？"),
		tr("恢复默认"), tr("取消")) {
	case 0:
		a.performResetSettings()
		settingsProbeCacheFor(c).invalidateAll()
		resetPerformed = true
	}

	// Safe confirmation dialog for Replace-mode backup restore (取消 is the Enter default).
	switch settingsAlertDialog(c, "alert-backup-replace", &a.backupReplaceConfirmOpen,
		tr("覆盖还原备份"),
		tr("覆盖还原将清空当前所有配置源、收藏、命名代理、播放进度与偏好设置，且无法撤销。确定继续吗？"),
		tr("选择备份并覆盖"), tr("取消")) {
	case 0:
		a.importBackupDialogAsync(store.BackupRestoreReplace)
	}

	// Safe confirmation dialog for deleting a downloaded local ASR model (取消 is the
	// Enter default).
	if a.asrDeleteConfirmOpen {
		delTitle := fmt.Sprintf(tr("删除语音识别模型「%s」"), a.asrDeleteConfirmName)
		switch settingsAlertDialog(c, "alert-asr-delete", &a.asrDeleteConfirmOpen,
			delTitle,
			tr("删除后需要重新下载该模型文件，确定删除吗？"),
			tr("确认删除"), tr("取消")) {
		case 0:
			mdl := a.asrDeleteConfirmSpec
			dispName := a.asrDeleteConfirmName
			if err := subtitle.DeleteASRModel(mdl); err != nil {
				a.asrDownloadMsg = tr("删除失败：") + err.Error()
				a.setNotice(tr("删除 ASR 模型失败：")+err.Error(), true)
			} else {
				if a.settings.asrModelName == dispName {
					a.settings.asrModelName = "未选择"
				}
				settingsProbeCacheFor(c).invalidateASRModels()
				// Reach every other open Settings window, not just this one (Agy #2 P0-7).
				asrCatalogRev.Add(1)
				a.asrDownloadMsg = tr("已删除模型：") + dispName
				a.setNotice(fmt.Sprintf(tr("已删除语音识别模型「%s」"), dispName), false)
				// Only the Settings window lists ASR models: repaint just it (Perf #11).
				a.invalidateWindowScope(winScopeSettings)
			}
		}
	}

	if !resetPerformed && (a.settings != prevSettings || a.collapsed != prevCollapsed || a.sidebarWidth != prevSideW) {
		// A guarded toggle turned on is a request, not a change: the stored value goes back
		// to off before anything below persists it or acts on it, and the confirmation is
		// queued instead. The warning fires whether or not a stream is playing (APTV Ch. 1.5:
		// the consequences of 反交错 / 帧率翻倍 / HomePod 模式 always need confirmation).
		// 确认开启 commits it through applyDangerToggle; 取消 then has nothing to undo
		// (Codex sign-off P1).
		if a.dangerConfirmKind == "" {
			switch {
			case !prevSettings.autoDeinterlace && a.settings.autoDeinterlace:
				a.requestDangerToggle("deinterlace")
			case !prevSettings.deinterlaceDoubleRate && a.settings.deinterlaceDoubleRate:
				a.requestDangerToggle("doubleRate")
			case !prevSettings.homePodMode && a.settings.homePodMode:
				a.requestDangerToggle("homePod")
			}
		}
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
				// Stopping the Go overlay is not enough: the native engine may be
				// painting an embedded track of its own. Select the "off" track so
				// Settings has the same effect as the player's 关闭字幕 menu item.
				applyLiveSubtitleTrack(a.activeNativeSurface(), subtitleTrackOffID)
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
				settingsHomePodRestart(a)
			}
		}
		// 帧率翻倍 needs 反交错: turning the base filter off drops the dependent option
		// instead of leaving a disabled switch reading "on" (Agy #2 P1-8).
		if prevSettings.autoDeinterlace && !a.settings.autoDeinterlace {
			a.settings.deinterlaceDoubleRate = false
		}
		// Caption pipeline settings are read when a session starts: restart the live
		// pipeline so display mode / punctuation / auto-start take effect immediately,
		// and cancel any in-flight translation or embedded-subtitle extraction.
		if a.settings.subDisplayMode != prevSettings.subDisplayMode ||
			a.settings.autoRealtimeSubtitle != prevSettings.autoRealtimeSubtitle ||
			a.settings.enableSubPunctuation != prevSettings.enableSubPunctuation {
			a.stopLiveASRCapture(true)
			a.player.subTransGen++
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
		if a.settings.language != prevSettings.language {
			// Rebuild the OS menu bar and retitle every open window in the new
			// language right away, without restarting the app.
			notifyLanguageChanged(a)
		}
		if err := a.persistUIState(); err != nil {
			a.setNotice(tr("保存设置失败：")+err.Error(), true)
		}
		a.invalidateOtherWindows()
	} else if !resetPerformed && a.scanModalOpen != prevScan {
		a.invalidateOtherWindows()
	}

	// Guarded confirmation for 反交错 / 帧率翻倍 / HomePod 模式: the stored value stays
	// off until 确认开启 commits it (and persists, with the restart HomePod needs);
	// 取消 or Esc drops the request without touching disk or live playback, because
	// nothing was ever applied. 取消 is the Enter default, so Enter cancels safely
	// (Agy #2 P1-8).
	if kind := a.dangerConfirmKind; kind != "" {
		title, message := dangerToggleCopy(tr, kind)
		open := true
		switch settingsAlertDialog(c, "alert-danger-"+kind, &open, title, message, tr("确认开启"), tr("取消")) {
		case 0:
			a.applyDangerToggle(kind)
			a.dangerConfirmKind = ""
		case 1, ui.AlertDismissed:
			a.dangerConfirmKind = ""
		}
	}

	a.flushToasts(c)
}

// settingsWindowCloser closes the Settings window from its Escape handler. It is
// a variable so tests can observe that Escape reaches the window only when no
// sheet, modal or confirmation dialog is open.
var settingsWindowCloser = func(win *mygo.Window) {
	if win != nil && !win.IsDestroyed() {
		win.Close()
	}
}

// settingsConfirmationOpen reports whether a Settings confirmation dialog is
// armed. Such a dialog owns Escape itself (it cancels safely), so the window-level
// handler must not also dismiss a sheet or close the window.
func (a *app) settingsConfirmationOpen() bool {
	return a.resetConfirmOpen || a.backupReplaceConfirmOpen || a.asrDeleteConfirmOpen ||
		a.dangerConfirmKind != "" || strings.HasPrefix(a.settingsSubSheet, pendingProxyDeletePrefix)
}

// dismissTopSettingsSheet closes the topmost Settings sub-sheet or About modal,
// dropping the transient work it owns, and reports whether anything was open.
func (a *app) dismissTopSettingsSheet() bool {
	switch {
	case a.updateLogModalOpen:
		a.updateLogModalOpen = false
		return true
	case a.faqModalOpen:
		a.faqModalOpen = false
		return true
	case a.settingsSubSheet != "":
		a.closeSettingsSubSheetState(a.settingsSubSheet)
		return true
	}
	return false
}

// closeSettingsSubSheetState clears one Settings sub-sheet together with the
// in-flight work and drafts it holds, then closes it.
func (a *app) closeSettingsSubSheetState(id string) {
	switch id {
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

// settingsHandleEscape is the Settings window's Escape: with a confirmation open
// the dialog answers it; otherwise the first press dismisses an open sub-sheet or
// About modal, and a press with nothing open closes the Settings window.
func (a *app) settingsHandleEscape() {
	if a.settingsConfirmationOpen() {
		return
	}
	if a.dismissTopSettingsSheet() {
		a.invalidateWindowScope(winScopeSettings)
		return
	}
	win := a.settingsWindow()
	if win == nil || win == a.mainWindow() {
		return
	}
	settingsWindowCloser(win)
}

// dangerToggleCopy returns the localized title and consequence message for a guarded
// Settings toggle.
func dangerToggleCopy(tr func(string) string, kind string) (title, message string) {
	switch kind {
	case "deinterlace":
		return tr("开启反交错？"),
			tr("反交错会强制软件解码并升高 CPU 占用，低性能设备可能掉帧或卡顿。确定开启吗？")
	case "doubleRate":
		return tr("开启帧率翻倍？"),
			tr("帧率翻倍会以 50/60fps 输出，CPU 占用约翻倍，可能影响其他应用。确定开启吗？")
	case "homePod":
		return tr("开启 HomePod 模式？"),
			tr("HomePod 模式会补偿 -200ms 无线延迟，切换时需要重新连接播放。确定开启吗？")
	default:
		return "", ""
	}
}

// settingsAlertDialog shows a Settings confirmation only while *open. It builds the
// dialog on lobeModalKeyed instead of ui.AlertDialog: MyGo moves the focus onto the
// dialog's first button when a click on the alert's title or body loses it, so with the
// confirm button first a following Enter could reset every preference the user never
// chose (Codex UI sign-off #2 P1). Here 取消 is built first, takes the focus and is the
// dialog's Enter default, while the confirm button ignores the keyboard: only an
// explicit click on it confirms. Escape and a click outside the panel cancel too.
// buttons[0] is the confirm label and buttons[1] the cancel label, as every caller
// passes them. Returns the confirm index 0, the cancel index 1 (clicked, Enter, Esc or
// a backdrop click), and -1 while the user has not answered; a closed alert builds no
// element, so its key never stays pending for whatever unkeyed widget is built next.
func settingsAlertDialog(c *ui.Context, key string, open *bool, title, message string, buttons ...string) int {
	if open == nil || !*open || len(buttons) < 2 {
		return -1
	}
	confirmLabel, cancelLabel := buttons[0], buttons[1]
	tk := lobeTokens(c)
	chosen := -1
	m := lobeModalKeyed(c, key, open, func() {
		ui.Column(c).Width(420).Gap(12).Children(func() {
			ui.Text(c, title).FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
			ui.Text(c, message).FontSize(13).TextColor(tk.TextSecondary).Width(0).MinWidthPercent(100)
			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
				// 取消 first: a click on the title or body drops the focus, and the
				// dialog's focus fallback then lands on this, its first button.
				cancel := action.Button(c.Key(key+"-cancel"), cancelLabel, action.ButtonProps{
					Variant: action.Filled,
				}).AutoFocus()
				if cancel.Clicked() {
					*open = false
					chosen = 1
				}
				confirm := action.Button(c.Key(key+"-confirm"), confirmLabel, action.ButtonProps{
					Variant: action.Default,
				}).TextColor(tk.Error)
				confirm.HandleInput(func(ev ui.InputEvent) bool {
					if ev.Kind != ui.InputKeyDown || ev.Mods != 0 {
						return false
					}
					switch ev.Key {
					case ui.KeyEnter:
						// The keyboard default of a confirmation is always 取消,
						// wherever the focus is.
						*open = false
						chosen = 1
						return true
					case ui.KeySpace:
						// Space activates a focused button as Enter does; this one
						// asks for a click.
						return true
					}
					return false
				})
				if confirm.Clicked() {
					*open = false
					chosen = 0
				}
			})
		})
	})
	if chosen >= 0 {
		return chosen
	}
	if m.Dismissed() {
		// Escape or a click outside the panel is the same safe cancel.
		return 1
	}
	return -1
}

// requestDangerToggle puts a guarded setting back to off and records the pending
// confirmation. The switch's own input already ran by the time the guard sees it,
// so this revert lands before the end of the build pass can compare settings,
// write them to SQLite, or restart playback.
func (a *app) requestDangerToggle(kind string) {
	switch kind {
	case "deinterlace":
		a.settings.autoDeinterlace = false
	case "doubleRate":
		a.settings.deinterlaceDoubleRate = false
	case "homePod":
		a.settings.homePodMode = false
		// The engine never saw the unconfirmed value, but clearing it keeps a stale
		// engine state from an earlier confirmation from outliving the request.
		if a.player.fusionEngine != nil {
			a.player.fusionEngine.SetHomePodMode(false)
		}
	default:
		return
	}
	a.dangerConfirmKind = kind
}

// guardDangerToggle turns a just-flipped guarded switch back off and queues its
// confirmation instead, whether or not a stream is playing: APTV warns about the
// consequences of 反交错 / 帧率翻倍 / HomePod 模式 at the moment they are enabled.
// prev and now bracket the switch constructor, whose input runs as it returns: without
// this, the value would reach the end-of-frame settings diff and be persisted (and
// HomePod would restart playback) before the user answered the dialog (Codex sign-off P1).
func (a *app) guardDangerToggle(kind string, prev, now bool) {
	if !now || prev {
		return
	}
	a.requestDangerToggle(kind)
}

// applyDangerToggle commits a guarded setting once the user confirms it. The
// confirmation runs after this pass's settings diff, so the store and the live
// stream are updated here instead of waiting for a diff the next pass would
// snapshot as its baseline.
func (a *app) applyDangerToggle(kind string) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	switch kind {
	case "deinterlace":
		a.settings.autoDeinterlace = true
	case "doubleRate":
		a.settings.deinterlaceDoubleRate = true
	case "homePod":
		a.settings.homePodMode = true
		if a.player.fusionEngine != nil {
			a.player.fusionEngine.SetHomePodMode(true)
		} else if a.player.sessionActive && a.player.channel != nil {
			settingsHomePodRestart(a)
		}
	default:
		return
	}
	if err := a.persistUIState(); err != nil {
		a.setNotice(tr("保存设置失败：")+err.Error(), true)
	}
	a.invalidateOtherWindows()
}

// resetSubtitlePipelines stops the live ASR capture, any in-flight subtitle translation
// and embedded-subtitle extraction. Settings reset and backup restore replace subtitle
// preferences underneath a running session, so the old pipeline must not keep feeding
// captions with stale options (Codex #2 P0-5).
func (a *app) resetSubtitlePipelines() {
	a.stopLiveASRCapture(true)
	a.player.subTransGen++
	if a.player.subEmbedCancel != nil {
		a.player.subEmbedCancel()
		a.player.subEmbedCancel = nil
	}
	a.player.subGen++
}

func (a *app) performResetSettings() {
	if a.store != nil {
		if err := a.store.DeleteSetting(kvKeyUIState); err != nil {
			a.setNotice(i18n.T(a.settings.language, "恢复默认设置失败：")+err.Error(), true)
			return
		}
	}
	prevHomePod := a.settings.homePodMode
	prevRecentlyMax := a.settings.recentlyMax
	a.settings = defaultUISettings()
	// A reset can change the UI language: refresh the OS menu bar and every open
	// window title in the restored default language.
	notifyLanguageChanged(a)
	// The reset can change the ASR model, language, display mode and punctuation under a
	// running live subtitle session: stop it instead of letting it run stale (Codex #2 P0-5).
	a.resetSubtitlePipelines()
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
	a.setNotice(i18n.T(a.settings.language, "已恢复全部默认设置"), false)
	a.invalidateOtherWindows()
}

func (a *app) exportBackupToPath(path string) error {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if a.store == nil {
		return errors.New(tr("数据存储未初始化"))
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New(tr("备份文件路径不能为空"))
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
	// A restored backup can replace the UI language: rebuild the localized OS
	// chrome at once instead of leaving the menu bar and titles in the old one.
	notifyLanguageChanged(a)
	// A restore can replace the subtitle preferences under a live session: stop the
	// running ASR capture and cancel in-flight translation/extraction (Codex #2 P0-5).
	a.resetSubtitlePipelines()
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
	a.setNotice(fmt.Sprintf(i18n.T(a.settings.language, "已恢复备份：%d 个配置、%d 个收藏、%d 个代理"), summary.Configs, summary.Favorites, summary.UserProxies), false)
	a.invalidateOtherWindows()
}

func (a *app) importBackupFromPath(path string, mode store.BackupRestoreMode) error {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if a.store == nil {
		return errors.New(tr("数据存储未初始化"))
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New(tr("备份文件路径不能为空"))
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
	lang := a.settings.language
	tr := func(s string) string { return i18n.T(lang, s) }
	if a.backupBusy {
		return
	}
	st := a.store
	if st == nil {
		a.setNotice(tr("导出备份失败：数据存储未初始化"), true)
		return
	}
	a.backupBusy = true
	// Attach the sheet to the Settings window the button lives in (settingsWindow
	// falls back to Main when none is open), captured on the UI thread before the
	// goroutine runs (Codex sign-off P1).
	win := a.settingsWindow()
	defaultName := fmt.Sprintf("kankan-backup-%s.json", time.Now().Format("20060102-150405"))
	dialogTitle := tr("导出数据备份")
	filterName := tr("JSON 备份文件")
	go func() {
		outPath, err := backupSaveDialog(mygo.SaveDialogOptions{
			Parent:      win,
			Title:       dialogTitle,
			DefaultPath: defaultName,
			Filters:     []mygo.FileFilter{{Name: filterName, Extensions: []string{"json"}}},
		})
		if err != nil {
			a.dispatchTo(winScopeSettings, func() {
				a.backupBusy = false
				a.setNotice(tr("打开保存对话框失败：")+err.Error(), true)
			})
			return
		}
		outPath = strings.TrimSpace(outPath)
		if outPath == "" {
			a.dispatchTo(winScopeSettings, func() { a.backupBusy = false })
			return
		}
		accepted, writeErr := a.runTrackedBackupExport(st, outPath)
		if !accepted {
			a.dispatchTo(winScopeSettings, func() { a.backupBusy = false })
			return
		}
		a.dispatchTo(winScopeSettings, func() {
			a.backupBusy = false
			if writeErr != nil {
				a.setNotice(tr("导出备份失败：")+writeErr.Error(), true)
				return
			}
			a.setNotice(tr("已导出备份到 ")+outPath, false)
		})
	}()
}

func (a *app) importBackupDialogAsync(mode store.BackupRestoreMode) {
	lang := a.settings.language
	tr := func(s string) string { return i18n.T(lang, s) }
	if a.backupBusy {
		return
	}
	st := a.store
	if st == nil {
		a.setNotice(tr("恢复备份失败：数据存储未初始化"), true)
		return
	}
	a.backupBusy = true
	// Same parent rule as the export sheet: the Settings window, not Main
	// (Codex sign-off P1).
	win := a.settingsWindow()
	title := tr("选择备份文件（合并导入）")
	if mode == store.BackupRestoreReplace {
		title = tr("选择备份文件（覆盖还原）")
	}
	filterName := tr("JSON 备份文件")
	go func() {
		paths, err := backupOpenDialog(mygo.OpenDialogOptions{
			Parent: win,
			Title:  title,
			Filters: []mygo.FileFilter{
				{Name: filterName, Extensions: []string{"json"}},
			},
		})
		if err != nil {
			a.dispatchTo(winScopeSettings, func() {
				a.backupBusy = false
				a.setNotice(tr("打开文件对话框失败：")+err.Error(), true)
			})
			return
		}
		if len(paths) == 0 || strings.TrimSpace(paths[0]) == "" {
			a.dispatchTo(winScopeSettings, func() { a.backupBusy = false })
			return
		}
		accepted, summary, readErr, importErr := a.runTrackedBackupImport(st, paths[0], mode)
		if !accepted {
			a.dispatchTo(winScopeSettings, func() { a.backupBusy = false })
			return
		}
		if readErr != nil {
			a.dispatchTo(winScopeSettings, func() {
				a.backupBusy = false
				a.setNotice(tr("读取备份文件失败：")+readErr.Error(), true)
			})
			return
		}
		a.dispatchTo(winScopeSettings, func() {
			a.backupBusy = false
			if importErr != nil {
				a.setNotice(tr("恢复备份失败：")+importErr.Error(), true)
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

// playerEngineSettingHint explains what the selected 首选播放器 mode actually runs on the
// current OS. It is display copy only: the persisted value keeps its APTV Ch. 7.1 spelling,
// and macOS users can tell the built-in KSPlayer (FFmpeg/VideoToolbox) apart from the system
// AVPlayer, while Linux/Windows users learn that libmpv is the only engine there.
func playerEngineSettingHint(defaultPlayer, goos string) string {
	switch goos {
	case "darwin":
		switch defaultPlayer {
		case "自动 1":
			return "优先使用 KSPlayer（内置 FFmpeg 硬解），失败时自动回退系统 AVPlayer"
		case "自动 2":
			return "优先使用系统 AVPlayer（支持原生隔空播放），失败时自动回退 KSPlayer"
		case "增强播放器":
			return "固定使用 KSPlayer（内置 FFmpeg + VideoToolbox 硬解，兼容 FLV/HEVC/RTSP/MKV）"
		case "系统播放器":
			return "固定使用系统 AVPlayer（原生低功耗播放与隔空播放）"
		}
	case "linux", "windows":
		return "Linux / Windows 统一使用内置 libmpv 引擎（未安装时自动回退兼容中继）"
	}
	return ""
}

// lobeSelectTranslated renders a select over persisted enum values: the option labels are
// translated, while the original value is what gets written back, so saved settings and the
// switch cases that read them keep working in every UI language.
func lobeSelectTranslated(c *ui.Context, key string, selected *string, values []string, tr func(string) string, width float32, disabled bool) bool {
	opts := make([]field.SelectOption, len(values))
	for i, v := range values {
		opts[i] = field.SelectOption{Value: v, Label: tr(v)}
	}
	return lobeSelectOptions(c.Key(key), selected, opts, width, disabled)
}

func (a *app) renderAPTVSettingsGeneral(c *ui.Context) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	resetW := a.resetWidth()

	lobeSettingsGroup(c.Key("fs-appearance"), tr("外观"), func() {
		lobeSettingsRow(c, tr("界面样式"), "", false, func() {
			// Options are persisted enum values: their display text must stay identical.
			lobeSelectTranslated(c, "set-appearance", &a.settings.appearance, []string{"跟随系统", "浅色", "深色"}, tr, 156, false)
		})
		if lobeSettingsLinkRow(c, "set-open-tabbar", tr("标签栏"), tr("默认启动页、最近播放与侧边栏可见项"), tr(a.settings.defaultTab), true) {
			a.settingsSubSheet = "tabbar"
		}
	})

	// Startup auto-play (APTV Ch. 13.1): open the last used channel right after launch.
	lobeSettingsGroup(c.Key("fs-launch"), tr("启动"), func() {
		if lobeSettingsSwitchRow(c, "set-play-on-launch", tr("启动时自动播放"), tr("启动应用后自动播放上次的频道"), &a.settings.playOnLaunch, false) {
			if a.settings.playOnLaunch && a.settings.launchPlaySource == "" {
				a.settings.launchPlaySource = "recently"
			}
		}
		if a.settings.playOnLaunch {
			lobeSettingsRow(c, tr("启动播放来源"), "", true, func() {
				labels := []string{tr("最近播放"), tr("当前配置"), tr("收藏")}
				values := []string{"recently", "config", "favorite"}
				cur := labels[0]
				for i, v := range values {
					if a.settings.launchPlaySource == v {
						cur = labels[i]
						break
					}
				}
				if lobeSelectString(c.Key("set-launch-source"), &cur, labels, 156, false) {
					if idx := slices.Index(labels, cur); idx >= 0 {
						a.settings.launchPlaySource = values[idx]
					}
				}
			})
		}
	})

	lobeSettingsGroup(c.Key("fs-sidebar"), tr("侧边栏"), func() {
		lobeSettingsRow(c, tr("收起左侧菜单"), toggleShortcutHint(), false, func() {
			sw := choice.Switch(c.Key("settings-collapse"), &a.collapsed, choice.SwitchProps{})
			if sw.Changed() {
				a.notifyCollapsedChange()
			}
		})
		lobeSettingsRow(c, tr("侧边栏宽度"), "", true, func() {
			widthVal := float64(a.sidebarWidth)
			if lobeNumberInput(c.Key("settings-side-width"), &widthVal, float64(minSidebarWidth), float64(maxSidebarWidth), 2, false) {
				a.sidebarWidth = clampSidebarWidth(float32(widthVal))
			}
			if action.Button(c.Key("reset-sidebar-width"), tr("恢复默认"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(a.sidebarWidth == resetW).Clicked() {
				a.sidebarWidth = resetW
			}
		})
	})

	lobeSettingsGroup(c.Key("fs-backup"), tr("数据备份与恢复"), func() {
		lobeSettingsRow(c, tr("导出备份"), tr("备份配置源、收藏、命名代理与偏好设置"), false, func() {
			if action.Button(c.Key("set-backup-export"), tr("导出备份 (.json)"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(a.store == nil || a.backupBusy).Clicked() {
				a.exportBackupDialogAsync()
			}
		})
		lobeSettingsRow(c, tr("恢复备份"), tr("合并保留现有条目；覆盖将清空现有数据后还原"), true, func() {
			if action.Button(c.Key("set-backup-import-merge"), tr("导入备份 (合并)"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(a.store == nil || a.backupBusy).Clicked() {
				a.importBackupDialogAsync(store.BackupRestoreMerge)
			}
			if action.Button(c.Key("set-backup-import-replace"), tr("导入备份 (覆盖)"), action.ButtonProps{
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
	// Every APTV language, in picker order, plus the follow-system pseudo-option. Values are
	// the persisted settings.language strings (never translated); subs are endonyms/English
	// names shown next to them.
	langs := []struct {
		value string
		sub   string
	}{
		{"跟随系统", string(i18n.ResolveLanguage("跟随系统"))},
		{"简体中文", "Simplified Chinese"},
		{"繁體中文", "Traditional Chinese"},
		{"繁體中文（香港）", "Traditional Chinese (Hong Kong)"},
		{"English", "English"},
		{"日本語", "Japanese"},
		{"Deutsch", "German"},
		{"Español", "Spanish"},
		{"Português", "Portuguese"},
		{"Русский", "Russian"},
		{"العربية", "Arabic"},
		{"ไทย", "Thai"},
		{"Türkçe", "Turkish"},
		{"Tiếng Việt", "Vietnamese"},
	}

	lobeSettingsGroup(c.Key("fs-lang"), tr("界面语言"), func() {
		for i, l := range langs {
			if i > 0 {
				layout.Divider(c, layout.DividerProps{})
			}
			selected := a.settings.language == l.value
			// The stored follow-system value stays "跟随系统" in every language;
			// only its display label follows the current UI language (P0-5).
			label := l.value
			if l.value == i18n.FollowSystem {
				label = tr(i18n.FollowSystem)
			}
			btn := ui.ButtonBase(c.Key("set-lang-"+l.value)).Row().FillWidth().Padding(11, 14).AlignItems(ui.Center).
				Justify(ui.Start).Gap(10).Cursor(ui.CursorPointer).Label(label)
			if btn.Hovered() {
				btn.Background(tk.FillQuaternary)
			}
			btn.Children(func() {
				ui.Column(c).Grow(1).Gap(1).AlignItems(ui.Start).Children(func() {
					ui.Text(c, label).FontSize(13.5).FontWeight(500).TextColor(tk.Text)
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
		lobeSettingsRow(c, tr("预览图缓存"), fmt.Sprintf(tr("%d 张 · %s"), thumbFiles, formatByteSize(thumbBytes)), false, func() {
			if action.Button(c.Key("set-clear-prev-cache"), tr("清除预览图缓存"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				var err error
				if a.previewMgr != nil {
					err = a.previewMgr.ClearCache()
				}
				a.clearThumbBitmaps()
				probes.invalidatePreviewStats()
				if err != nil {
					a.setNotice(tr("清除预览图缓存失败：")+err.Error(), true)
				} else {
					a.setNotice(tr("已清除预览图与测速缓存"), false)
				}
			}
		})
		lobeSettingsRow(c, tr("台标缓存"), tr("清除远程台标与内存图标缓存"), true, func() {
			if action.Button(c.Key("set-clear-icon-cache"), tr("清除台标缓存"), action.ButtonProps{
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
				a.setNotice(tr("已清除台标缓存"), false)
			}
		})
	})

	// Per-source EPG Cache listing with individual delete + Clear All (APTV 13-cache.png).
	lobeSettingsGroup(c.Key("fs-cache-epg"), tr("EPG 缓存"), func() {
		lobeSettingsRow(c, tr("全部 EPG 缓存"), fmt.Sprintf(tr("%d 份 · %s"), epgFiles, formatByteSize(epgBytes)), false, func() {
			if action.Button(c.Key("set-clear-epg-cache"), tr("清除 EPG 缓存"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				if a.epgMgr != nil {
					if err := a.epgMgr.ClearCache(); err != nil {
						a.setNotice(tr("清除 EPG 缓存失败：")+err.Error(), true)
					} else {
						a.setNotice(tr("已清除 EPG 节目单内存与磁盘缓存"), false)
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
					if action.Button(c.Key("epg-cache-del-"+ent.Key), tr("删除"), action.ButtonProps{
						Variant: action.Text,
						Size:    theme.Small,
					}).TextColor(tk.Error).Clicked() {
						if err := a.epgMgr.DeleteCacheEntry(ent.Key); err != nil {
							a.setNotice(tr("删除 EPG 缓存失败：")+err.Error(), true)
						} else {
							a.setNotice(tr("已删除该 EPG 缓存"), false)
						}
						probes.invalidateEPGStats()
					}
				})
			}
		}
	})
}

// settingsEnhanceBackendRelay is the EnhanceCapabilityInput.BackendKind token
// for the FFmpeg relay + ui/video pipeline (matches internal/player).
const settingsEnhanceBackendRelay = "relay"

// settingsEnhanceCapabilityInput describes the playback pipeline the persisted
// player preference will start on goos, enriched with the live session's
// telemetry when one is running. Both filters are evaluated as enabled: the
// 设备支持 tags describe what the device can run, not the current toggle.
func (a *app) settingsEnhanceCapabilityInput(goos string) player.EnhanceCapabilityInput {
	in := player.EnhanceCapabilityInput{Enabled: true}
	if a.hasNativePlayer() {
		in.BackendKind = a.player.nativeSurf.BackendKind()
		snap := a.player.nativeSnap
		in.ActiveEngine = snap.ActiveEngine
		in.HardwareDecode = snap.HardwareDecode
		in.Width, in.Height, in.FPS = snap.Width, snap.Height, snap.FPS
		a.fillSettingsEnhanceStreamFacts(&in)
		return in
	}
	if a.player.video != nil || a.player.relaySess != nil {
		in.BackendKind = settingsEnhanceBackendRelay
		a.fillSettingsEnhanceStreamFacts(&in)
		return in
	}
	// No session yet: describe the engine the saved preference starts on this
	// platform (mirrors playerEngineSettingHint). The last probe still supplies
	// the stream facts the evaluator needs to turn Detecting into a verdict.
	a.fillSettingsEnhanceStreamFacts(&in)
	switch goos {
	case "linux", "windows":
		in.BackendKind = backendKindLibmpv
		in.ActiveEngine = player.EngineMPV
		in.HardwareDecode = true
	case "darwin":
		in.BackendKind = backendKindAppleplayer
		switch a.settings.defaultPlayer {
		case "系统播放器", "自动 2":
			in.ActiveEngine = player.EngineAVPlayer
		case "增强播放器", "自动 1":
			in.ActiveEngine = player.EngineKSPlayer
			in.HardwareDecode = true
		}
	}
	return in
}

// fillSettingsEnhanceStreamFacts copies the probed video description into in,
// without overwriting dimensions or frame rate the live snapshot already
// reported. HardwareDecode is deliberately not filled: the snapshot is the
// authority for whether the engine actually decodes on the GPU.
func (a *app) fillSettingsEnhanceStreamFacts(in *player.EnhanceCapabilityInput) {
	m := a.player.metrics
	if m == nil {
		return
	}
	if in.Width <= 0 {
		in.Width = m.Width
	}
	if in.Height <= 0 {
		in.Height = m.Height
	}
	if in.FPS <= 0 {
		in.FPS = m.FPS
	}
}

// settingsEnhanceStatusTag maps an evaluated capability status onto the
// existing 设备支持 tag wording. internal/i18n has no keys for the
// intermediate statuses, so they fold into 可用 (runs, possibly on the software
// path) or 需 FFmpeg (needs the FFmpeg relay) instead of introducing new
// untranslated literals.
func settingsEnhanceStatusTag(filter player.EnhanceFilter, status player.EnhanceStatus, tr func(string) string) (string, display.TagColor) {
	available, requiresFFmpeg := "画质增强: 可用", "画质增强: 需 FFmpeg"
	if filter == player.EnhanceFilterFrameInterp {
		available, requiresFFmpeg = "帧率增强: 可用", "帧率增强: 需 FFmpeg"
	}
	switch status {
	case player.EnhanceStatusUnsupported, player.EnhanceStatusNeedsNewerOS:
		return tr(requiresFFmpeg), display.TagWarning
	case player.EnhanceStatusFallback:
		// Runs on the software path: available, but warn about the CPU cost.
		return tr(available), display.TagWarning
	default: // Off, Detecting, Active
		return tr(available), display.TagSuccess
	}
}

func (a *app) renderAPTVSettingsVideo(c *ui.Context) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	hasFFmpeg := settingsProbeCacheFor(c).hasFFmpeg(time.Now())
	// APTV Ch. 7.6: the support tags must follow the engine that will really run
	// the filters. The old static "可用" told users 帧率增强 was available on
	// AVPlayer / libmpv, where no 2x interpolator exists at all.
	enhIn := a.settingsEnhanceCapabilityInput(runtime.GOOS)
	qualStatus := player.EvaluateQualityEnhanceStatus(enhIn)
	fpsStatus := player.EvaluateFrameInterpStatus(enhIn)
	if !hasFFmpeg && enhIn.BackendKind == settingsEnhanceBackendRelay {
		// The relay pipeline needs an FFmpeg binary for both filters.
		qualStatus, fpsStatus = player.EnhanceStatusUnsupported, player.EnhanceStatusUnsupported
	}
	qualLabel, qualColor := settingsEnhanceStatusTag(player.EnhanceFilterQuality, qualStatus, tr)
	fpsLabel, fpsColor := settingsEnhanceStatusTag(player.EnhanceFilterFrameInterp, fpsStatus, tr)
	// IINA is a macOS-only external player (Agy #3 P2-1). Keep a legacy value selectable
	// where it was persisted, so the picker never shows a blank trigger.
	playerOptions := []string{"自动 1", "自动 2", "增强播放器", "系统播放器"}
	if runtime.GOOS == "darwin" || a.settings.defaultPlayer == "IINA" {
		playerOptions = append(playerOptions, "IINA")
	}

	lobeSettingsGroup(c.Key("fs-player"), tr("播放器设置"), func() {
		lobeSettingsRow(c, tr("首选播放器"), "", false, func() {
			lobeSelectTranslated(c, "set-player", &a.settings.defaultPlayer, playerOptions, tr, 164, false)
		})
		// DS-14: the four APTV Ch. 7.1 option names are opaque on their own, so spell out
		// which engine the current selection really runs on this OS. Display-only: the
		// persisted defaultPlayer value is untouched.
		if hint := playerEngineSettingHint(a.settings.defaultPlayer, runtime.GOOS); hint != "" {
			ui.Column(c.Key("fs-player-engine-hint")).FillWidth().Padding(0, 14, 11, 14).Children(func() {
				ui.Text(c, tr(hint)).FontSize(11.5).TextColor(tk.TextDescription)
			})
		}
		lobeSettingsRow(c, tr("首选清晰度"), "", true, func() {
			lobeSelectTranslated(c, "set-dpi", &a.settings.preferredDPI, []string{"默认", "高清优先", "流畅优先"}, tr, 164, false)
		})
		lobeSettingsRow(c, tr("默认画面比例"), "", true, func() {
			lobeSelectTranslated(c, "set-aspect", &a.settings.defaultAspect, []string{"自动", "16:9", "铺满", "4:3"}, tr, 164, false)
		})
	})

	lobeSettingsGroup(c.Key("fs-sub"), tr("字幕"), func() {
		lobeSettingsRow(c, tr("字幕选择"), "", false, func() {
			lobeSelectTranslated(c, "set-sub-sel", &a.settings.subtitleSelection, []string{"自动", "关闭"}, tr, 156, false)
		})
	})

	lobeSettingsGroup(c.Key("fs-enhance"), tr("画面增强"), func() {
		if lobeSettingsSwitchRow(c, "set-enhance", tr("启用画面增强"), tr("开启后将强制软件解码并升高 CPU 占用"), &a.settings.videoEnhanceEnabled, false) {
			if !a.settings.videoEnhanceEnabled {
				a.player.qualityEnhance = false
				a.player.frameInterp = false
			}
		}
		lobeSettingsSwitchRow(c, "set-enhance-keep", tr("功能保持"), tr("切换频道时保留增强开关状态"), &a.settings.videoEnhanceKeep, true)
		// Label on its own line with the tags wrapping underneath: three tags squeezed into
		// a Shrink(0) trailing row overflowed narrow windows (Agy #2 P2-7).
		ui.Column(c.Key("fs-enhance-support")).FillWidth().Padding(11, 14).Gap(8).Children(func() {
			ui.Text(c, tr("设备支持")).FontSize(13.5).FontWeight(500).TextColor(tk.Text)
			ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
				lobeTag(c, tr("GPU 硬解: 可用"), display.TagSuccess, display.TagFilled)
				lobeTag(c, qualLabel, qualColor, display.TagFilled)
				lobeTag(c, fpsLabel, fpsColor, display.TagFilled)
			})
		})
	})

	lobeSettingsGroup(c.Key("fs-buffer"), tr("播放与缓冲"), func() {
		lobeSettingsRow(c, tr("播放超时（秒）"), "", false, func() {
			lobeNumberInput(c.Key("set-play-timeout"), &a.settings.playTimeout, 1, 99, 1, false)
		})
		lobeSettingsRow(c, tr("最小缓冲（秒）"), "", true, func() {
			lobeNumberInput(c.Key("set-min-buf"), &a.settings.miniBufferTime, 0, 30, 1, false)
		})
		// APTV Ch. 5.9.2 强制音画同步: adds +genpts and a resample/async audio filter in FFmpeg.
		lobeSettingsRow(c, tr("强制音画同步"), tr("强制以音频为基准对齐时间戳，改善音画不同步"), true, func() {
			choice.Switch(c.Key("set-force-avsync"), &a.settings.forceAVSync, choice.SwitchProps{}).Label(tr("切换强制音画同步"))
		})
		lobeSettingsRow(c, tr("起播秒开"), "", true, func() {
			choice.Switch(c.Key("set-second-open"), &a.settings.secondOpen, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("换台黑屏"), tr("切换频道时先清空上一帧画面"), true, func() {
			choice.Switch(c.Key("set-clear-switch"), &a.settings.clearVideoOnSwitch, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("自动下一频道"), tr("当前频道播放失败时自动切台"), true, func() {
			choice.Switch(c.Key("set-auto-next"), &a.settings.autoPlayNext, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("显示频道信息卡"), "", true, func() {
			choice.Switch(c.Key("set-show-info"), &a.settings.showChannelInfo, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("记录播放进度"), tr("回看与本地视频自动续播"), true, func() {
			choice.Switch(c.Key("set-rec-prog"), &a.settings.recordPlaybackProgress, choice.SwitchProps{})
		})
	})
}

func (a *app) renderAPTVSettingsChannel(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	// With no logo assets on disk the channel list still shows a badge for every
	// station: the app draws this placeholder itself, so say so after the existing
	// resources-folder hint instead of only reporting that the folder is empty (P0-1).
	logoDesc := tr("未找到内置台标资源（可将台标放入 resources/logos 目录）") + " · " +
		tr("频道将使用自动生成的台标占位，无需额外配置")
	if a.logoResolver != nil && a.logoResolver.Count() > 0 {
		logoDesc = fmt.Sprintf(tr("已加载 %d 个内置台标"), a.logoResolver.Count())
	}

	lobeSettingsGroup(c.Key("fs-ch"), tr("频道列表显示"), func() {
		lobeSettingsRow(c, tr("显示测速延迟"), "", false, func() {
			choice.Switch(c.Key("set-show-delay"), &a.settings.showDelay, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("显示分辨率"), "", true, func() {
			choice.Switch(c.Key("set-show-res"), &a.settings.showResolution, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("显示预览图"), "", true, func() {
			choice.Switch(c.Key("set-show-preview"), &a.settings.showPreview, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("显示分组标签"), "", true, func() {
			choice.Switch(c.Key("set-show-group"), &a.settings.showGroup, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("显示 IPv6 标识"), "", true, func() {
			choice.Switch(c.Key("set-show-ipv6"), &a.settings.showIPv6Icon, choice.SwitchProps{})
		})
	})

	lobeSettingsGroup(c.Key("fs-ch-other"), tr("其他选项"), func() {
		lobeSettingsRow(c, tr("使用内置台标"), logoDesc, false, func() {
			choice.Switch(c.Key("set-builtin-logo"), &a.settings.useBuiltinLogo, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("反转上下键换台"), "", true, func() {
			choice.Switch(c.Key("set-switch-rev"), &a.settings.switchReversal, choice.SwitchProps{})
		})
	})
}

func (a *app) renderAPTVSettingsEPG(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	lobeSettingsGroup(c.Key("fs-epg"), tr("节目单配置"), func() {
		lobeSettingsRow(c, tr("自动加载 EPG"), "", false, func() {
			choice.Switch(c.Key("set-epg-on"), &a.settings.enableEPG, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("缓存刷新间隔（分钟）"), "", true, func() {
			lobeNumberInput(c.Key("set-epg-int"), &a.settings.refreshInterval, 30, 1440, 30, false)
		})
		layout.Divider(c, layout.DividerProps{})
		ui.Column(c).FillWidth().Padding(12, 14).Gap(10).Children(func() {
			ui.Field(c.Key("f-epg-def"), tr("默认 EPG 地址"), func() {
				lobeInput(c.Key("set-epg-def"), &a.settings.epgDefaultURL, "https://...", false, false)
			})
			ui.Field(c.Key("f-epg-b1"), tr("备用地址 1"), func() {
				lobeInput(c.Key("set-epg-b1"), &a.settings.epgBackupURL1, "https://...", false, false)
			})
			ui.Field(c.Key("f-epg-b2"), tr("备用地址 2"), func() {
				lobeInput(c.Key("set-epg-b2"), &a.settings.epgBackupURL2, "https://...", false, false)
			})
			ui.Field(c.Key("f-epg-b3"), tr("备用地址 3"), func() {
				lobeInput(c.Key("set-epg-b3"), &a.settings.epgBackupURL3, "https://...", false, false)
			})
			ui.Row(c).Justify(ui.End).Children(func() {
				if action.Button(c.Key("set-epg-reset"), tr("恢复默认地址"), action.ButtonProps{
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
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	rawHost := strings.TrimSpace(a.proxyFormHost)
	port := strings.TrimSpace(a.proxyFormPort)
	pNum, err := strconv.Atoi(port)
	if rawHost == "" || err != nil || pNum <= 0 || pNum > 65535 {
		a.proxyFormErr = tr("请填写有效的主机地址和端口（1-65535）")
		return
	}
	host, hostErr := validateUserProxyHost(rawHost)
	if hostErr != nil {
		a.proxyFormErr = tr(hostErr.Error())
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
		a.proxyFormErr = tr("代理地址无效：") + parseErr.Error()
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
			a.proxyFormErr = tr("保存代理失败：") + saveErr.Error()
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
	a.setNotice(fmt.Sprintf(tr("已保存命名代理「%s」"), p.DisplayName()), false)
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
			a.setNotice(i18n.T(a.settings.language, "删除代理失败：")+err.Error(), true)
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
	a.setNotice(i18n.T(a.settings.language, "已删除代理"), false)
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
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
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
		a.proxyTestResults[p.ID] = tr("失败: ") + tr("代理地址或端口无效")
		return
	}
	if _, parseErr := source.ParseProxyURL(p.Type, p.URLString()); parseErr != nil {
		a.proxyTestResults[p.ID] = tr("失败: ") + parseErr.Error()
		return
	}
	a.proxyTestGen[p.ID]++
	gen := a.proxyTestGen[p.ID]
	a.proxyTestResults[p.ID] = tr("测速中...")
	if !a.hasDispatcher() {
		return
	}
	a.proxyTesting[p.ID] = true
	lang := a.settings.language
	go func() {
		ctx, cancel := context.WithTimeout(a.baseContext(), 8*time.Second)
		defer cancel()
		dur, err := netx.TestProxyConnectivity(ctx, p.Type, host, p.PortInt(), p.Username, p.Password, "www.apple.com:443")
		a.dispatchTo(winScopeSettings, func() {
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
				// APTV Ch. 6.4.1: a timed-out probe reads as 连接超时, not as a raw
				// transport error the user cannot interpret.
				if errors.Is(err, context.DeadlineExceeded) {
					a.proxyTestResults[p.ID] = i18n.T(lang, "连接超时")
				} else {
					a.proxyTestResults[p.ID] = i18n.T(lang, "失败: ") + err.Error()
				}
			} else {
				a.proxyTestResults[p.ID] = fmt.Sprintf(i18n.T(lang, "连接成功，耗时 %.2f 秒"), dur.Seconds())
			}
		})
	}()
}

// proxyTestFailed reports whether a named-proxy test result line is an error, in any UI
// language, so the row can paint it in the error color.
func proxyTestFailed(res string, tr func(string) string) bool {
	if strings.HasPrefix(res, "失败") || strings.HasPrefix(res, "Failed") ||
		strings.Contains(res, "超时") || strings.Contains(strings.ToLower(res), "timed out") {
		return true
	}
	// The result keeps whatever language produced it; match the localized prefix too so a
	// failed probe stays red in every UI language.
	return tr != nil && strings.HasPrefix(res, tr("失败: "))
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

// clearProxySheetState drops every credential and draft the Add / Edit proxy sheet holds,
// so a passphrase typed for one proxy cannot resurface in the next sheet (Agy #2 P2-4).
func (a *app) clearProxySheetState() {
	a.proxyEditID = ""
	a.proxyEditCanonical = false
	a.proxyFormName = ""
	a.proxyFormHost = ""
	a.proxyFormPort = ""
	a.proxyFormUser = ""
	a.proxyFormPass = ""
	a.proxyFormErr = ""
}

// dlnaReceiverPort extracts the listening port from the receiver's reported address
// (e.g. "0.0.0.0:53421" or "[::]:53421") so the Settings row can advertise the LAN URL.
func dlnaReceiverPort(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if _, port, err := net.SplitHostPort(addr); err == nil {
		return port
	}
	return ""
}

// applySelectProxySetting resolves settings.selectProxyID against the loaded named proxies
// (APTV Ch. 13.1 selectProxyId): the chosen UserProxy becomes the effective global custom
// proxy, so every currentProxyConfig consumer honors it. A selection that no longer
// resolves is cleared and the legacy customProxyAddr remains the fallback. While the global
// custom proxy switch is off the selection is kept but not applied, so turning the switch
// back on restores the named line instead of an empty address.
func (a *app) applySelectProxySetting() {
	id := strings.TrimSpace(a.settings.selectProxyID)
	if id == "" {
		return
	}
	p, ok := a.userProxyByID(id)
	if !ok {
		a.settings.selectProxyID = ""
		return
	}
	if !a.settings.useCustomProxy {
		return
	}
	typ, addr := p.Type, p.URLString()
	if a.settings.customProxyType == typ && a.settings.customProxyAddr == addr {
		return
	}
	a.settings.customProxyType = typ
	a.settings.customProxyAddr = addr
	a.syncManagedHTTPClient()
	a.syncSubtitleTranslator()
}

// lobeSubtitleColorRow renders a preset color picker for one subtitle track. An empty *val means
// "keep the track default" (fallback is shown as selected); picking another swatch stores an
// explicit per-track color, and 默认 clears it again (APTV Ch. 13.1 independent track styling).
func lobeSubtitleColorRow(c *ui.Context, key, label string, val *string, fallback string, colors [][2]string, tr func(string) string) {
	tk := lobeTokens(c)
	effective := strings.TrimSpace(*val)
	if effective == "" {
		effective = fallback
	}
	lobeSettingsRow(c, label, "", false, func() {
		for _, clr := range colors {
			v := action.Default
			if strings.EqualFold(effective, clr[1]) {
				v = action.Primary
			}
			b := action.StyleButton(c, ui.ButtonBase(c.Key(key+"-clr-"+clr[1])), "", action.ButtonProps{
				Variant: v,
				Size:    theme.Small,
			})
			if b.Label(tr(clr[0])).Clicked() {
				if strings.TrimSpace(*val) == "" && strings.EqualFold(clr[1], fallback) {
					*val = ""
				} else {
					*val = clr[1]
				}
			}
			b.Children(func() {
				ui.Box(c).Size(10, 10).Radius(5).Shrink(0).Background(ui.Hex(clr[1])).Border(1, tk.Border)
				ui.Text(c, tr(clr[0])).SingleLine()
			})
		}
		if strings.TrimSpace(*val) != "" {
			if action.Button(c.Key(key+"-default"), tr("默认"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				*val = ""
			}
		}
	})
}

func (a *app) renderAPTVSettingsAdvanced(c *ui.Context) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }

	lobeSettingsGroup(c.Key("fs-decode"), tr("解码"), func() {
		lobeSettingsRow(c, tr("硬件解码"), "", false, func() {
			choice.Switch(c.Key("set-hwdecode"), &a.settings.hardwareDecode, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("反交错"), tr("开启后将强制软件解码并升高 CPU 占用"), true, func() {
			prev := a.settings.autoDeinterlace
			choice.Switch(c.Key("set-deint"), &a.settings.autoDeinterlace, choice.SwitchProps{}).
				Label(tr("切换反交错"))
			a.guardDangerToggle("deinterlace", prev, a.settings.autoDeinterlace)
		})
		// 帧率翻倍 depends on 反交错: keep its switch disabled until the base filter is on.
		// The row keeps the shared consequence line and adds the dependency / frame-rate note
		// in a second muted line (Agy #2 P1-8).
		ui.Row(c.Key("set-deint-2x-row")).FillWidth().Padding(11, 14).AlignItems(ui.Center).Gap(12).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, tr("帧率翻倍")).FontSize(13.5).FontWeight(500).TextColor(tk.Text).SingleLine()
				ui.Text(c, tr("开启后将强制软件解码并升高 CPU 占用")).FontSize(11.5).TextColor(tk.TextDescription)
				ui.Text(c, tr("需先开启反交错；输出倍帧 50/60fps 并显著升高 CPU 占用")).FontSize(11.5).TextColor(tk.TextDescription)
			})
			prev := a.settings.deinterlaceDoubleRate
			choice.Switch(c.Key("set-deint-2x"), &a.settings.deinterlaceDoubleRate, choice.SwitchProps{}).
				Label(tr("切换帧率翻倍")).
				Disabled(!a.settings.autoDeinterlace)
			a.guardDangerToggle("doubleRate", prev, a.settings.deinterlaceDoubleRate)
		})
		// APTV Ch. 1.5 lists 增强版系统播放器 under 高级 (增强模式), not 实验室.
		lobeSettingsRow(c, tr("增强版系统播放器"), tr("系统引擎播流异常时自动回退 FFmpeg 增强转封装"), true, func() {
			choice.Switch(c.Key("set-enh-sys"), &a.settings.enhancedSystemPlayer, choice.SwitchProps{})
		})
	})

	uaErr := ""
	if err := netx.ValidateUAExpr(a.settings.customUserAgent); err != nil {
		uaErr = err.Error()
	}
	lobeSettingsGroup(c.Key("fs-ua"), "User-Agent", func() {
		ui.Column(c).FillWidth().Padding(12, 14).Gap(10).Children(func() {
			ui.Field(c.Key("f-ua"), tr("全局默认 User-Agent"), func() {
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Column(c).Grow(1).MinWidth(0).Children(func() {
							lobeInput(c.Key("set-ua-input"), &a.settings.customUserAgent, "", false, uaErr != "")
						})
						if action.Button(c.Key("set-ua-preview"), tr("预览随机"), action.ButtonProps{
							Variant: action.Default,
							Size:    theme.Small,
						}).Clicked() {
							if out, err := netx.EvaluateUAExpr(a.settings.customUserAgent, nil, netx.DefaultMaxUAOutputLen); err == nil {
								a.uaPreviewResult = out
							} else {
								a.uaPreviewResult = tr("表达式错误：") + err.Error()
							}
						}
						if action.Button(c.Key("set-ua-reset"), tr("重置"), action.ButtonProps{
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
			}).Description(tr("支持 (a|b)、[0-9]{4}、RANDOM(8)")).Error(uaErr)

			ui.Field(c.Key("f-cast-ua"), tr("增强投屏 User-Agent"), func() {
				lobeInput(c.Key("set-cast-ua"), &a.settings.castUserAgent, defaultCastUserAgent, false, false)
			})
			ui.Field(c.Key("f-hdr"), tr("自定义全局 Header"), func() {
				lobeTextArea(c.Key("set-hdr-input"), &a.settings.customHTTPHeaders, tr("每行一条 Name=Value"), 2, 5, false, false)
			})
		})
	})

	lobeSettingsGroup(c.Key("fs-preview"), tr("预览图"), func() {
		lobeSettingsRow(c, tr("并发数量"), tr("-1 表示不限"), false, func() {
			lobeNumberInput(c.Key("set-prev-conc"), &a.settings.previewConcurrency, -1, 99, 1, false)
		})
		lobeSettingsRow(c, tr("超时时间（秒）"), "", true, func() {
			lobeNumberInput(c.Key("set-prev-to"), &a.settings.previewTimeout, 1, 99, 1, false)
		})
	})

	lobeSettingsGroup(c.Key("fs-net"), tr("网络"), func() {
		lobeSettingsRow(c, tr("当前网络类型"), "", false, func() {
			lobeTag(c, a.netStatus.DisplayName(), display.TagInfo, display.TagFilled)
			if action.Button(c.Key("set-net-recheck"), tr("重新检测"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				a.netStatus = netx.DetectNetworkStatus()
			}
		})
		if lobeSettingsSwitchRow(c, "set-sys-proxy", tr("系统 HTTP 代理"), "", &a.settings.useSystemHTTPProxy, true) {
			a.syncManagedHTTPClient()
			a.syncSubtitleTranslator()
		}
		lobeSettingsRow(c, tr("RTSP 重定向检测"), "", true, func() {
			choice.Switch(c.Key("set-rtsp-redir"), &a.settings.rtspRedirect, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("RTSP over TCP"), "", true, func() {
			choice.Switch(c.Key("set-rtsp-tcp"), &a.settings.rtspOverTCP, choice.SwitchProps{})
		})
		// APTV Ch. 1.5 puts 组播 FCC 优化 under 高级 rather than 实验室.
		lobeSettingsRow(c, tr("组播 FCC 优化"), tr("加速 RTP/UDP 组播流起播"), true, func() {
			choice.Switch(c.Key("set-fcc"), &a.settings.optimizeMulticast, choice.SwitchProps{})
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
		// APTV Ch. 13.1 selectProxyId: pick a saved named proxy as the global proxy.
		// Selecting one arms 使用全局自定义代理 and resolves its type/address below.
		lobeSettingsRow(c, tr("全局代理线路"), tr("从命名代理中选择全局代理"), false, func() {
			opts := make([]field.SelectOption, 0, len(a.userProxies)+1)
			opts = append(opts, field.SelectOption{Value: "", Label: tr("不使用命名代理")})
			for _, p := range a.userProxies {
				opts = append(opts, field.SelectOption{Value: p.ID, Label: p.DisplayName()})
			}
			cur := a.settings.selectProxyID
			if lobeSelectOptions(c.Key("set-select-proxy"), &cur, opts, 164, false) {
				a.settings.selectProxyID = cur
				if cur != "" {
					a.settings.useCustomProxy = true
					a.applySelectProxySetting()
				}
				a.syncManagedHTTPClient()
				a.syncSubtitleTranslator()
			}
		})
		if lobeSettingsSwitchRow(c, "set-custom-proxy", tr("使用全局自定义代理"), "", &a.settings.useCustomProxy, true) {
			if a.settings.useCustomProxy {
				a.applySelectProxySetting()
			}
			a.syncManagedHTTPClient()
			a.syncSubtitleTranslator()
		}
		switch {
		case a.settings.selectProxyID != "":
			// A named line owns the address: show it read-only instead of an editor that
			// would silently diverge from the selection resolved at load time.
			if p, ok := a.userProxyByID(a.settings.selectProxyID); ok {
				ui.Column(c).FillWidth().Padding(0, 14, 12, 14).Gap(6).Children(func() {
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						lobeTag(c, p.Type, display.TagInfo, display.TagFilled)
						ui.Text(c, p.URLString()).FontSize(12).TextColor(tk.TextSecondary).MinWidth(0).Shrink(1).SingleLine()
					})
				})
			}
		case a.settings.useCustomProxy:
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

		lobeSettingsRow(c, tr("命名代理服务器"), tr("可供单个配置单独绑定"), true, func() {
			if action.Button(c.Key("uproxy-open-add"), tr("+ 添加代理"), action.ButtonProps{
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
					ui.Row(c).FillWidth().MinWidth(0).AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Text(c, p.DisplayName()).FontSize(13).FontWeight(500).TextColor(tk.Text).
							MinWidth(0).Shrink(1).SingleLine()
						lobeTag(c, p.Type, display.TagInfo, display.TagFilled)
					})
					// The test result rides beside host:port on the metadata line, shrinking
					// and eliding instead of pushing the row past a narrow window (Agy #2 P2-7).
					ui.Row(c).FillWidth().MinWidth(0).AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Text(c, net.JoinHostPort(strings.Trim(strings.TrimSpace(p.Host), "[]"), strings.TrimSpace(p.Port))).
							FontSize(11).TextColor(tk.TextDescription).MinWidth(0).Shrink(1).SingleLine()
						if res := a.proxyTestResults[p.ID]; res != "" {
							resColor := tk.TextDescription
							if proxyTestFailed(res, tr) {
								resColor = tk.Error
							}
							ui.Text(c, res).FontSize(11).TextColor(resColor).MinWidth(0).Shrink(1).SingleLine()
						}
					})
				})
				if action.Button(c.Key("uproxy-test-"+p.ID), tr("测速"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Disabled(a.proxyTesting[p.ID]).Clicked() {
					a.testUserProxyAsync(p)
				}
				if action.Button(c.Key("uproxy-edit-"+p.ID), tr("编辑"), action.ButtonProps{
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
				if action.Button(c.Key("uproxy-del-"+p.ID), tr("删除"), action.ButtonProps{
					Variant: action.Text,
					Size:    theme.Small,
				}).TextColor(tk.Error).Clicked() {
					a.requestDeleteUserProxy(p.ID)
				}
			})
		}
	})

	lobeSettingsGroup(c.Key("fs-dlna-recv"), tr("DLNA 投屏接收端"), func() {
		lobeSettingsRow(c, tr("本机投屏接收"), a.dlnaRecvErr, false, func() {
			if a.dlnaRecvRunning {
				lobeTag(c, tr("监听 ")+a.dlnaRecvAddr, display.TagSuccess, display.TagFilled)
			}
			// Bind a snapshot of the running state and act on the click only: without
			// Changed(), the switch no longer re-fires from a stale local (Agy #2 P0-1).
			recvOn := a.dlnaRecvRunning
			choice.Switch(c.Key("set-dlna-recv"), &recvOn, choice.SwitchProps{}).
				Label(tr("开启本机投屏接收")).
				OnClick(func() {
					if recvOn {
						a.startDLNAReceiver()
					} else {
						a.stopDLNAReceiver()
					}
				})
		})
		// APTV Ch. 9.3: the receiver page names the advertised renderer, its LAN address,
		// and tells the sender to join the same LAN.
		recvName := "kankan 桌面播放器"
		if a.dlnaRecv != nil {
			if n := strings.TrimSpace(a.dlnaRecv.FriendlyName); n != "" {
				recvName = n
			}
		}
		lobeSettingsRow(c, tr("投屏设备名称"), tr("手机或电脑在投屏列表里看到的名称"), true, func() {
			lobeTag(c, recvName, display.TagInfo, display.TagFilled)
		})
		lanAddr := "--"
		if port := dlnaReceiverPort(a.dlnaRecvAddr); port != "" {
			if ip := netx.LocalLANIPv4(); ip != "" {
				lanAddr = net.JoinHostPort(ip, port)
			}
		}
		lobeSettingsRow(c, tr("局域网地址"), tr("将手机或电脑与本机连接到同一局域网"), true, func() {
			ui.Text(c, lanAddr).FontSize(12).TextColor(tk.TextSecondary).SingleLine()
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
	trc := a.subTranslator
	lang := a.settings.language
	go func() {
		ctx, cancel := context.WithTimeout(a.baseContext(), 12*time.Second)
		defer cancel()
		lat, sample, err := trc.TestConnection(ctx)
		a.dispatchTo(winScopeSettings, func() {
			if a.subTestGen != gen {
				return
			}
			a.subTestBusy = false
			if err != nil {
				// APTV Ch. 8.4.3: a timed-out translator probe reads as 连接超时.
				if errors.Is(err, context.DeadlineExceeded) {
					a.subTestErr = i18n.T(lang, "连接超时")
				} else {
					a.subTestErr = err.Error()
				}
				a.setNotice(i18n.T(lang, "翻译服务检测失败：")+err.Error(), true)
			} else {
				a.subTestResult = fmt.Sprintf(i18n.T(lang, "连接成功，耗时 %.2f 秒"), lat.Seconds())
				if strings.TrimSpace(sample) != "" {
					a.subTestResult += " · " + fmt.Sprintf(i18n.T(lang, "示例译文：%s"), sample)
				}
				a.setNotice(i18n.T(lang, "翻译服务检测通过"), false)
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
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if a.asrDownloading || !a.hasDispatcher() {
		return
	}
	if target.Installed && !force {
		a.asrDownloadMsg = tr("模型已安装：") + target.LocalPath
		return
	}
	dlClient, err := a.asrDownloadHTTPClient()
	if err != nil {
		a.asrDownloadMsg = tr("代理配置错误：") + err.Error()
		return
	}
	a.asrDownloading = true
	a.asrDownloadMsg = tr("正在下载并校验模型 ") + target.Name + "..."
	lang := a.settings.language
	go func() {
		ctx, cancel := context.WithTimeout(a.baseContext(), 10*time.Minute)
		defer cancel()
		dir, dlErr := subtitle.DownloadASRModel(ctx, dlClient, target, "")
		a.dispatchTo(winScopeSettings, func() {
			a.asrDownloading = false
			if dlErr != nil {
				a.asrDownloadMsg = i18n.T(lang, "下载失败：") + dlErr.Error()
				a.setNotice(i18n.T(lang, "ASR 模型下载失败：")+dlErr.Error(), true)
			} else {
				// A finished download changes the local catalog: every open Settings window
				// must show the model installed on its next frame, not in five seconds (Agy #2 P0-7).
				asrCatalogRev.Add(1)
				a.asrDownloadMsg = i18n.T(lang, "模型已安装至：") + dir
				a.setNotice(i18n.T(lang, "ASR 语音模型下载完成"), false)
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
	case "punctuation":
		return "标点恢复"
	default:
		return id
	}
}

func (a *app) renderAPTVSettingsAI(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	asrModels := settingsProbeCacheFor(c).asrModels(time.Now(), asrCatalogRev.Load())
	installedCount := 0
	for _, m := range asrModels {
		if m.Installed {
			installedCount++
		}
	}

	lobeSettingsGroup(c.Key("fs-asr"), tr("AI 字幕"), func() {
		if lobeSettingsLinkRow(c, "ai-open-models", tr("语音识别模型"),
			fmt.Sprintf(tr("已安装 %d / %d 个本地模型"), installedCount, len(asrModels)), tr(a.settings.asrModelName), false) {
			a.settingsSubSheet = "asr"
		}
		if lobeSettingsLinkRow(c, "ai-open-style", tr("字幕样式"),
			fmt.Sprintf(tr("主字号 %.0f · 原文 %.0f"), a.settings.subMainFontSize, a.settings.subOrigFontSize), "", true) {
			a.settingsSubSheet = "substyle"
		}
		lobeSettingsRow(c, tr("字幕显示模式"), tr("实时逐字 / 平滑补全 / 稳定整句"), true, func() {
			// Persisted values: 实时模式 / 平滑模式 / 稳定模式.
			lobeSelectTranslated(c, "set-sub-display-mode", &a.settings.subDisplayMode, []string{"实时模式", "平滑模式", "稳定模式"}, tr, 156, false)
		})
		lobeSettingsRow(c, tr("标点恢复"), tr("为识别结果自动补全标点，需下载标点模型"), true, func() {
			choice.Switch(c.Key("set-sub-punct"), &a.settings.enableSubPunctuation, choice.SwitchProps{}).
				Label(tr("切换标点恢复"))
		})
		lobeSettingsRow(c, tr("起播自动开启实时字幕"), "", true, func() {
			choice.Switch(c.Key("set-ai-auto"), &a.settings.autoRealtimeSubtitle, choice.SwitchProps{})
		})
	})

	lobeSettingsGroup(c.Key("fs-trans"), tr("实时翻译"), func() {
		lobeSettingsRow(c, tr("启用字幕翻译"), "", false, func() {
			choice.Switch(c.Key("set-ai-trans"), &a.settings.enableSubTranslation, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("有效性自动检测"), tr("翻译异常时在字幕区域提示"), true, func() {
			choice.Switch(c.Key("set-ai-valid"), &a.settings.validateTranslation, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("目标语言"), "", true, func() {
			// Normalize the legacy 繁體中文 value in place, then bind the setting directly so
			// the picker never shows a value it cannot hold (Agy #2 P2-5).
			if a.settings.subTargetLang == "繁體中文" {
				a.settings.subTargetLang = "繁體中文（台灣）"
			}
			lobeSelectString(c.Key("set-ai-lang"), &a.settings.subTargetLang, subtitleTargetLanguageOptions, 176, !a.settings.enableSubTranslation)
		})
		lobeSettingsRow(c, tr("翻译模式"), "", true, func() {
			lobeSelectTranslated(c, "set-ai-mode", &a.settings.subTranslationMode, []string{"双语", "仅译文"}, tr, 156, !a.settings.enableSubTranslation)
		})
		if lobeSettingsLinkRow(c, "ai-open-translator", tr("翻译服务配置"), tr("配置服务商凭据并检测连通性"), tr(a.settings.subProvider), true) {
			a.settingsSubSheet = "translator"
		}
	})
}

func (a *app) renderAPTVSettingsLab(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	// APTV Ch. 10.5: the Laboratory category is explicitly labelled as unfinished
	// features offered only for early testing.
	feedback.Alert(c, tr("暂未完成的新功能，仅为尝鲜使用"), feedback.AlertProps{Type: feedback.Warning})
	// Matches real APTV 19-lab.png: HLS preselection, PLTV->TVOD, HomePod, floating player, scanner.
	lobeSettingsGroup(c.Key("fs-lab"), tr("实验性功能"), func() {
		lobeSettingsRow(c, tr("多码率 HLS 起播预选"), tr("根据首选清晰度预先挑选 HLS 码流"), false, func() {
			choice.Switch(c.Key("set-hls-pre"), &a.settings.hlsVariantPreselect, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("回看地址 PLTV 替换为 TVOD"), "", true, func() {
			choice.Switch(c.Key("set-pltv-tvod"), &a.settings.lookBackReplacePLTV, choice.SwitchProps{})
		})
		// APTV Ch. 1.5 keeps HomePod 模式 in 实验室.
		lobeSettingsRow(c, tr("HomePod 模式"), tr("音频偏移 -200ms 补偿无线延迟"), true, func() {
			prev := a.settings.homePodMode
			choice.Switch(c.Key("set-homepod"), &a.settings.homePodMode, choice.SwitchProps{}).Label(tr("切换 HomePod 模式"))
			a.guardDangerToggle("homePod", prev, a.settings.homePodMode)
		})
		lobeSettingsRow(c, tr("悬浮播放样式"), tr("打开播放器时默认窗口置顶"), true, func() {
			choice.Switch(c.Key("set-lab-float"), &a.settings.floatPlayer, choice.SwitchProps{})
		})
		lobeSettingsRow(c, tr("扫源工具"), "", true, func() {
			if action.Button(c.Key("set-lab-scan"), tr("打开扫源"), action.ButtonProps{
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

	// Multi-view split screen (APTV Ch. 13.2): default layout and the split window entry.
	lobeSettingsGroup(c.Key("fs-multiview"), tr("多画面分屏"), func() {
		lobeSettingsRow(c, tr("分屏默认布局"), "", false, func() {
			// APTV Ch. 14.1 SplitLayoutMode declares mainSub before grid: keep the picker
			// order identical to the app's enum so the default reads first.
			labels := []string{tr("主副分屏"), tr("四宫格 (2×2)")}
			values := []string{"mainSub", "grid"}
			cur := labels[0]
			for i, v := range values {
				if a.settings.splitLayoutMode == v {
					cur = labels[i]
					break
				}
			}
			if lobeSelectString(c.Key("set-split-layout"), &cur, labels, 176, false) {
				if idx := slices.Index(labels, cur); idx >= 0 {
					a.settings.splitLayoutMode = values[idx]
				}
			}
		})
		lobeSettingsRow(c, tr("多屏分屏"), tr("同时观看多个频道"), true, func() {
			if action.Button(c.Key("set-lab-split"), tr("打开多屏分屏"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				a.openSplitWindow()
			}
		})
		lobeSettingsRow(c, tr("内置嗅探浏览器"), tr("打开内置浏览器抓取可播放地址"), true, func() {
			if action.Button(c.Key("set-lab-browser"), tr("打开内置嗅探浏览器"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				a.openBrowserWindow()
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
				ui.Text(c, tr("版本 0.1.0 · 跨平台原生桌面 IPTV 播放器")).FontSize(12).TextColor(tk.TextDescription)
			})
		})
		lobeSettingsRow(c, tr("核心组件"), "MyGo GPU · Lobe MyGo · MoeForge/moego · SQLite · FFmpeg · DLNA/UPnP", true, nil)
		lobeSettingsRow(c, tr("版本更新"), tr("查看 kankan 的版本更新记录"), true, func() {
			if action.Button(c.Key("about-update-log"), tr("更新日志"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				a.updateLogModalOpen = true
			}
		})
		lobeSettingsRow(c, tr("帮助与支持"), tr("首次使用、EPG、投屏与代理问题排查"), true, func() {
			if action.Button(c.Key("about-faq"), tr("常见问题 (FAQ)"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				a.faqModalOpen = true
			}
		})
	})
}

// renderAboutInfoModals shows the About page's release notes and self-help FAQ sheets.
// Widths are clamped to the window so they never clip on a narrow Settings window.
func (a *app) renderAboutInfoModals(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	winW, winH := c.Size()
	sheetW := func(want float32) float32 {
		if winW <= 0 {
			return want
		}
		return max(340, min(want, winW-48))
	}
	scrollMaxH := float32(420)
	if winH > 0 {
		scrollMaxH = max(160, min(420, winH-200))
	}

	if a.updateLogModalOpen {
		open := a.updateLogModalOpen
		m := lobeModalKeyed(c, "modal-update-log", &open, func() {
			ui.Column(c).Width(sheetW(560)).Gap(12).Children(func() {
				lobeModalHeader(c, tr("更新日志"), false, "updatelog-close", tr("完成"), func() {
					a.updateLogModalOpen = false
				})
				layout.ScrollArea(c.Key("updatelog-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Gap(8).Padding(0, 2, 4, 2).Children(func() {
						ui.Text(c, "kankan 0.1.0").FontSize(14).FontWeight(600).TextColor(lobeTokens(c).TextHeading)
						for _, line := range []string{
							"• 全新 APTV 风格界面，支持 13 种语言",
							"• AI 实时字幕：语音识别、翻译与标点恢复",
							"• 增强投屏、回看与多画面分屏",
							"• DLNA 投屏接收与内置嗅探浏览器",
							"• 启动自动播放与全屏字幕样式",
						} {
							ui.Text(c, tr(line)).FontSize(12.5).TextColor(lobeTokens(c).Text)
						}
					})
				}).FillWidth().MaxHeight(scrollMaxH)
				ui.Row(c).Justify(ui.End).Shrink(0).Children(func() {
					if action.Button(c.Key("updatelog-done"), tr("完成"), action.ButtonProps{
						Variant: action.Primary,
					}).Clicked() {
						a.updateLogModalOpen = false
					}
				})
			})
		})
		if m.Dismissed() || !open {
			a.updateLogModalOpen = false
		}
	}

	if a.faqModalOpen {
		open := a.faqModalOpen
		m := lobeModalKeyed(c, "modal-faq", &open, func() {
			ui.Column(c).Width(sheetW(600)).Gap(12).Children(func() {
				lobeModalHeader(c, tr("常见问题 (FAQ)"), false, "faq-close", tr("完成"), func() {
					a.faqModalOpen = false
				})
				layout.ScrollArea(c.Key("faq-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Gap(12).Padding(0, 2, 4, 2).Children(func() {
						for _, qa := range [][2]string{
							{"播放列表显示 0 个频道？", "检查订阅地址是否可访问，确认 UA / Referer 与源站要求一致，然后在「配置中心」重新刷新。"},
							{"EPG 节目单为空？", "确认默认 EPG 地址可用；部分频道需要在频道设置中单独绑定节目单，刷新间隔过短也会被缓存限制。"},
							{"DLNA 投屏找不到设备？", "确保电视与电脑在同一局域网，防火墙放行投屏端口；仍无法发现时改用「增强投屏」重试。"},
							{"代理不生效？", "在「高级 › 代理」中填写 host:port 并先测速；系统代理与自定义代理只会生效一个。"},
						} {
							ui.Column(c).FillWidth().Gap(3).Children(func() {
								ui.Text(c, tr(qa[0])).FontSize(13).FontWeight(600).TextColor(lobeTokens(c).TextHeading)
								ui.Text(c, tr(qa[1])).FontSize(12).TextColor(lobeTokens(c).TextDescription)
							})
						}
					})
				}).FillWidth().MaxHeight(scrollMaxH)
				ui.Row(c).Justify(ui.End).Shrink(0).Children(func() {
					if action.Button(c.Key("faq-done"), tr("完成"), action.ButtonProps{
						Variant: action.Primary,
					}).Clicked() {
						a.faqModalOpen = false
					}
				})
			})
		})
		if m.Dismissed() || !open {
			a.faqModalOpen = false
		}
	}
}

// renderDeleteUserProxyConfirm asks before removing a named proxy, since deletion also
// unbinds every config, channel, and favorite pointing at it. 取消 is the dialog's
// Enter default, so Enter cancels safely.
func (a *app) renderDeleteUserProxyConfirm(c *ui.Context, id string) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	p, ok := a.userProxyByID(id)
	if !ok {
		a.settingsSubSheet = ""
		return
	}
	title := fmt.Sprintf(tr("删除命名代理「%s」"), p.DisplayName())
	message := tr("删除后，已绑定该代理的配置、频道与收藏将恢复使用全局代理，且无法恢复。确定删除吗？")
	open := true
	switch settingsAlertDialog(c, "alert-delete-uproxy", &open, title, message, tr("确认删除"), tr("取消")) {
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
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	tk := lobeTokens(c)
	winW, winH := c.Size()
	// Every sheet clamps to the window instead of keeping a fixed width that clips the
	// trailing controls on a narrow Settings window (Agy #2 P2-4).
	sheetW := func(want float32) float32 {
		if winW <= 0 {
			return want
		}
		return max(340, min(want, winW-48))
	}
	tabScrollMaxH := float32(420)
	asrScrollMaxH := float32(360)
	subStyleMaxH := float32(340)
	transScrollMaxH := float32(340)
	proxyScrollMaxH := float32(360)
	if winH > 0 {
		tabScrollMaxH = max(180, min(420, winH-160))
		asrScrollMaxH = max(160, min(360, winH-180))
		subStyleMaxH = max(120, min(340, winH-290))
		transScrollMaxH = max(160, min(340, winH-220))
		proxyScrollMaxH = max(160, min(360, winH-210))
	}
	m := lobeModal(c.Key("modal-settings-sub-"+a.settingsSubSheet), &open, func() {
		switch a.settingsSubSheet {
		case "tabbar":
			ui.Column(c).Width(sheetW(460)).Gap(12).Children(func() {
				lobeModalHeader(c, tr("标签栏"), false, "sub-tab-close", tr("完成"), func() {
					a.settingsSubSheet = ""
				})
				layout.ScrollArea(c.Key("sub-tab-scroll"), layout.ScrollAreaProps{}, func() {
					lobeSettingsGroup(c.Key("sub-tab-grp"), "", func() {
						lobeSettingsRow(c, tr("默认启动标签页"), "", false, func() {
							lobeSelectTranslated(c, "set-default-tab", &a.settings.defaultTab, []string{"频道", "收藏", "配置", "搜索"}, tr, 144, false)
						})
						lobeSettingsRow(c, tr("显示最近播放"), "", true, func() {
							choice.Switch(c.Key("set-show-recent"), &a.settings.showRecently, choice.SwitchProps{})
						})
						if a.settings.showRecently {
							lobeSettingsRow(c, tr("最近播放上限"), "", true, func() {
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
								return tr("至少保留一个可见标签页")
							}
							return ""
						}
						lobeSettingsRow(c, tr("显示「频道」"), lastTabDesc(a.settings.showChannelTab), true, func() {
							choice.Switch(c.Key("set-show-ch-tab"), &a.settings.showChannelTab, choice.SwitchProps{}).
								Label(tr("切换「频道」标签页")).
								Disabled(a.settings.showChannelTab && visibleTabs <= 1)
						})
						lobeSettingsRow(c, tr("显示「收藏」"), lastTabDesc(a.settings.showFavoriteTab), true, func() {
							choice.Switch(c.Key("set-show-fav-tab"), &a.settings.showFavoriteTab, choice.SwitchProps{}).
								Label(tr("切换「收藏」标签页")).
								Disabled(a.settings.showFavoriteTab && visibleTabs <= 1)
						})
						lobeSettingsRow(c, tr("显示「配置」"), lastTabDesc(a.settings.showConfigTab), true, func() {
							choice.Switch(c.Key("set-show-cfg-tab"), &a.settings.showConfigTab, choice.SwitchProps{}).
								Label(tr("切换「配置」标签页")).
								Disabled(a.settings.showConfigTab && visibleTabs <= 1)
						})
						lobeSettingsRow(c, tr("显示「设置」"), tr("始终保留以便随时调整偏好"), true, func() {
							locked := true
							choice.Switch(c.Key("set-show-set-tab"), &locked, choice.SwitchProps{}).Disabled(true)
						})
						lobeSettingsRow(c, tr("显示「搜索」"), lastTabDesc(a.settings.showSearchTab), true, func() {
							choice.Switch(c.Key("set-show-search-tab"), &a.settings.showSearchTab, choice.SwitchProps{}).
								Label(tr("切换「搜索」标签页")).
								Disabled(a.settings.showSearchTab && visibleTabs <= 1)
						})
					})
				}).FillWidth().MaxHeight(tabScrollMaxH)
			})

		case "asr":
			models := settingsProbeCacheFor(c).asrModels(time.Now(), asrCatalogRev.Load())
			punct := subtitle.PunctuationModelSpec()
			ui.Column(c).Width(sheetW(540)).Gap(12).Children(func() {
				lobeModalHeader(c, tr("语音识别模型"), a.asrDownloading, "sub-asr-close", tr("完成"), func() {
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
									ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(6).Children(func() {
										ui.Text(c, tr(dispName)).FontSize(13.5).FontWeight(500).TextColor(tk.Text)
										lobeTag(c, mdl.Runtime, "", display.TagFilled)
										if mdl.Installed {
											lobeTag(c, tr("已安装"), display.TagSuccess, display.TagFilled)
										}
									})
									ui.Text(c, mdl.Name+" · "+mdl.Language).FontSize(11).TextColor(tk.TextDescription)
								})
								if subtitle.SupportsAutoDownload(mdl) {
									dlLabel := tr("下载")
									if mdl.Installed {
										dlLabel = tr("重新下载")
									}
									if action.Button(c.Key("asr-dl-"+mdl.ID), dlLabel, action.ButtonProps{
										Variant: action.Default,
										Size:    theme.Small,
									}).Disabled(a.asrDownloading).Clicked() {
										a.downloadASRModelAsync(mdl, mdl.Installed)
									}
								} else if action.Button(c.Key("asr-open-"+mdl.ID), tr("手动下载"), action.ButtonProps{
									Variant: action.Default,
									Size:    theme.Small,
								}).Clicked() {
									manualMsg := tr("请在浏览器中下载模型文件并放入：") + mdl.LocalPath
									if mdl.LocalPath == "" {
										manualMsg = tr("已打开模型下载页：") + mdl.DownloadURL
									}
									if a.isLiveUI() && strings.TrimSpace(mdl.DownloadURL) != "" {
										// Surface a failed browser launch instead of silently writing
										// the "download page opened" hint (Agy #3 P2-2).
										if err := mygo.Shell.OpenExternal(mdl.DownloadURL); err != nil {
											manualMsg = tr("打开下载页失败：") + err.Error()
										}
									}
									a.asrDownloadMsg = manualMsg
								}
								if mdl.Installed {
									if action.Button(c.Key("asr-del-"+mdl.ID), tr("删除"), action.ButtonProps{
										Variant: action.Text,
										Size:    theme.Small,
									}).TextColor(tk.Error).Disabled(a.asrDownloading).Clicked() {
										a.asrDeleteConfirmSpec = mdl
										a.asrDeleteConfirmName = dispName
										a.asrDeleteConfirmOpen = true
									}
								}
								selLbl := tr("选用")
								selVar := action.Filled
								if chosen {
									selLbl = tr("使用中")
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
						// Optional punctuation-restoration model, listed with the ASR models
						// because it downloads and installs the same way (APTV Ch. 8.2).
						layout.Divider(c, layout.DividerProps{})
						punctName := asrDisplayNameForID(punct.ID)
						ui.Row(c.Key("asr-row-"+punct.ID)).FillWidth().Padding(10, 14).AlignItems(ui.Center).Gap(10).Children(func() {
							ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
								ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(6).Children(func() {
									ui.Text(c, tr(punctName)).FontSize(13.5).FontWeight(500).TextColor(tk.Text)
									lobeTag(c, punct.Runtime, "", display.TagFilled)
									if punct.Installed {
										lobeTag(c, tr("已安装"), display.TagSuccess, display.TagFilled)
									}
								})
								ui.Text(c, punct.Name+" · "+punct.Language).FontSize(11).TextColor(tk.TextDescription)
							})
							dlLabel := tr("下载")
							if punct.Installed {
								dlLabel = tr("重新下载")
							}
							if action.Button(c.Key("asr-dl-"+punct.ID), dlLabel, action.ButtonProps{
								Variant: action.Default,
								Size:    theme.Small,
							}).Disabled(a.asrDownloading).Clicked() {
								a.downloadASRModelAsync(punct, punct.Installed)
							}
							if punct.Installed {
								if action.Button(c.Key("asr-del-"+punct.ID), tr("删除"), action.ButtonProps{
									Variant: action.Text,
									Size:    theme.Small,
								}).TextColor(tk.Error).Disabled(a.asrDownloading).Clicked() {
									a.asrDeleteConfirmSpec = punct
									a.asrDeleteConfirmName = punctName
									a.asrDeleteConfirmOpen = true
								}
							}
						})
					})
				}).FillWidth().MaxHeight(asrScrollMaxH)
			})

		case "substyle":
			// APTV Ch. 13.1 / Ch. 8.5.2: 译文 and 原文 tracks carry independent color,
			// bold, background and outline styling. Empty hex values mean "track default".
			defStyle := defaultUISettings()
			a.settings.subTextColor = sanitizeSettingsHexColor(a.settings.subTextColor, defStyle.subTextColor)
			a.settings.subBgColor = sanitizeSettingsHexColor(a.settings.subBgColor, defStyle.subBgColor)
			a.settings.subOutlineColor = sanitizeSettingsHexColor(a.settings.subOutlineColor, defStyle.subOutlineColor)
			a.settings.subOrigTextColor = sanitizeSettingsHexColor(a.settings.subOrigTextColor, defStyle.subOrigTextColor)
			a.settings.subOrigBgColor = sanitizeSettingsHexColor(a.settings.subOrigBgColor, defStyle.subOrigBgColor)
			a.settings.subOrigOutlineColor = sanitizeSettingsHexColor(a.settings.subOrigOutlineColor, defStyle.subOrigOutlineColor)
			switch a.settings.subBgMode {
			case "transparent", "color", "blur":
			default:
				a.settings.subBgMode = defStyle.subBgMode
			}
			track := ui.Local(c.Root(), "substyle-track", func() string { return "translated" })
			textColors := [][2]string{{"白色", "#FFFFFF"}, {"黄色", "#FDE047"}, {"浅蓝", "#7DD3FC"}, {"浅绿", "#86EFAC"}}
			origTextColors := [][2]string{{"白色", "#FFFFFF"}, {"浅灰", "#D4D4D8"}, {"黄色", "#FDE047"}}
			bgColors := [][2]string{{"黑色", "#000000"}, {"深灰", "#1F2937"}, {"深蓝", "#0F172A"}}
			outlineColors := [][2]string{{"黑色", "#000000"}, {"白色", "#FFFFFF"}, {"深灰", "#374151"}}
			// The preview is a window-sized mock, so its type stays legible at 44pt even when the
			// real fullscreen size is larger; the note below says so (APTV Ch. 8.2).
			const previewMaxFont float64 = 44
			mainSz, origSz := a.settings.subMainFontSize, a.settings.subOrigFontSize
			clampedPreview := mainSz > previewMaxFont || origSz > previewMaxFont
			ui.Column(c).Width(sheetW(520)).Gap(12).Children(func() {
				lobeModalHeader(c, tr("字幕样式"), false, "sub-style-close", tr("完成"), func() {
					a.settingsSubSheet = ""
				})
				// Live bilingual subtitle preview sharing the exact playback styling function!
				ui.Box(c).FillWidth().MinHeight(96).MaxHeight(168).Padding(10, 12).Radius(tk.BorderRadiusLG).Center().Clip().Background(ui.Hex("#141418")).Border(1, tk.Border).Children(func() {
					// Clamp only for the bubble itself so the size inputs below still show
					// the real values.
					a.settings.subMainFontSize = min(mainSz, previewMaxFont)
					a.settings.subOrigFontSize = min(origSz, previewMaxFont)
					a.renderSubtitleBubble(c, "Breaking news live tonight", "今晚直播突发新闻")
					a.settings.subMainFontSize = mainSz
					a.settings.subOrigFontSize = origSz
				})
				if clampedPreview {
					ui.Text(c, tr("预览字号上限 44pt，全屏播放时按实际字号渲染")).FontSize(11).TextColor(tk.TextDescription)
				}
				layout.ScrollArea(c.Key("sub-style-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Padding(0, 0, 2, 0).Children(func() {
						lobeSettingsGroup(c.Key("sub-style-grp"), "", func() {
							lobeSettingsRow(c, tr("字幕轨道"), tr("译文与原文可分别设置样式"), false, func() {
								ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
									for _, opt := range []struct{ value, label string }{
										{"translated", "译文"},
										{"original", "原文"},
									} {
										variant := action.Default
										if *track == opt.value {
											variant = action.Primary
										}
										if action.Button(c.Key("sub-track-"+opt.value), tr(opt.label), action.ButtonProps{
											Variant: variant,
											Size:    theme.Small,
										}).Clicked() {
											*track = opt.value
										}
									}
								})
							})
							if *track == "original" {
								lobeSubtitleColorRow(c, "sub-ocr", tr("文字颜色"), &a.settings.subOrigTextColor, "#D4D4D8", origTextColors, tr)
								lobeSettingsSwitchRow(c, "set-ai-orig-bold", tr("加粗"), "", &a.settings.subOrigBold, true)
								lobeSubtitleColorRow(c, "sub-obg", tr("背景颜色"), &a.settings.subOrigBgColor, "#000000", bgColors, tr)
								lobeSettingsRow(c, tr("背景不透明度"), "", true, func() {
									lobeNumberInput(c.Key("set-ai-orig-bgop"), &a.settings.subOrigBgOpacity, 0, 1, 0.1, false)
								})
								lobeSettingsRow(c, tr("描边宽度"), "", true, func() {
									lobeNumberInput(c.Key("set-ai-orig-outline"), &a.settings.subOrigOutlineWidth, 0, 5, 0.5, false)
								})
								lobeSubtitleColorRow(c, "sub-ooc", tr("描边颜色"), &a.settings.subOrigOutlineColor, "#000000", outlineColors, tr)
							} else {
								lobeSubtitleColorRow(c, "sub-tcr", tr("文字颜色"), &a.settings.subTextColor, "#FFFFFF", textColors, tr)
								lobeSettingsSwitchRow(c, "set-ai-main-bold", tr("加粗"), "", &a.settings.subMainBold, true)
								lobeSettingsRow(c, tr("背景样式"), "", true, func() {
									opts := []field.SelectOption{
										{Value: "transparent", Label: tr("透明")},
										{Value: "color", Label: tr("纯色")},
										{Value: "blur", Label: tr("模糊")},
									}
									lobeSelectOptions(c.Key("set-sub-bg-mode"), &a.settings.subBgMode, opts, 140, false)
								})
								if a.settings.subBgMode != "transparent" {
									lobeSubtitleColorRow(c, "sub-tbg", tr("背景颜色"), &a.settings.subBgColor, "#000000", bgColors, tr)
								}
								lobeSettingsRow(c, tr("背景不透明度"), "", true, func() {
									lobeNumberInput(c.Key("set-ai-bgop"), &a.settings.subBgOpacity, 0, 1, 0.1, false)
								})
								lobeSettingsRow(c, tr("描边 / 阴影强度"), "", true, func() {
									lobeNumberInput(c.Key("set-ai-outline"), &a.settings.subOutlineWidth, 0, 5, 0.5, false)
								})
								lobeSubtitleColorRow(c, "sub-toc", tr("描边颜色"), &a.settings.subOutlineColor, "#000000", outlineColors, tr)
							}
							// Sizes apply to both tracks and stay visible whichever one is selected.
							lobeSettingsRow(c, tr("主字幕字号"), "", true, func() {
								lobeNumberInput(c.Key("set-ai-mainsz"), &a.settings.subMainFontSize, 10, 150, 2, false)
							})
							lobeSettingsRow(c, tr("原文字号"), "", true, func() {
								lobeNumberInput(c.Key("set-ai-origsz"), &a.settings.subOrigFontSize, 10, 150, 2, false)
							})
							lobeSettingsRow(c, tr("全屏主字号"), tr("全屏播放时主字幕的字号"), true, func() {
								lobeNumberInput(c.Key("set-ai-mainsz-fs"), &a.settings.subMainFontSizeFullscreen, 10, 150, 2, false)
							})
							lobeSettingsRow(c, tr("全屏原文字号"), tr("全屏播放时原文字幕的字号"), true, func() {
								lobeNumberInput(c.Key("set-ai-origsz-fs"), &a.settings.subOrigFontSizeFullscreen, 10, 150, 2, false)
							})
							lobeSettingsSwitchRow(c, "set-ai-swap", tr("双语轨道上下交换"), "", &a.settings.subBilingualSwap, true)
							lobeSettingsSwitchRow(c, "set-ai-float", tr("悬浮样式"), "", &a.settings.subFloating, true)
						})
					})
				}).FillWidth().MaxHeight(subStyleMaxH)
				ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Shrink(0).Wrap().Children(func() {
					if action.Button(c.Key("sub-style-floatreset"), tr("重置浮动字幕位置"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Clicked() {
						def := defaultUISettings()
						a.settings.subFloatCenterX = def.subFloatCenterX
						a.settings.subFloatCenterY = def.subFloatCenterY
						a.settings.subFloatFullCenterX = def.subFloatFullCenterX
						a.settings.subFloatFullCenterY = def.subFloatFullCenterY
					}
					if action.Button(c.Key("sub-style-reset"), tr("恢复默认样式"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Clicked() {
						def := defaultUISettings()
						a.settings.subTextColor = def.subTextColor
						a.settings.subBgMode = def.subBgMode
						a.settings.subBgColor = def.subBgColor
						a.settings.subBgOpacity = def.subBgOpacity
						a.settings.subOutlineWidth = def.subOutlineWidth
						a.settings.subOutlineColor = def.subOutlineColor
						a.settings.subMainBold = def.subMainBold
						a.settings.subOrigTextColor = def.subOrigTextColor
						a.settings.subOrigBold = def.subOrigBold
						a.settings.subOrigBgColor = def.subOrigBgColor
						a.settings.subOrigBgOpacity = def.subOrigBgOpacity
						a.settings.subOrigOutlineWidth = def.subOrigOutlineWidth
						a.settings.subOrigOutlineColor = def.subOrigOutlineColor
						a.settings.subMainFontSize = def.subMainFontSize
						a.settings.subOrigFontSize = def.subOrigFontSize
						a.settings.subMainFontSizeFullscreen = def.subMainFontSizeFullscreen
						a.settings.subOrigFontSizeFullscreen = def.subOrigFontSizeFullscreen
						a.settings.subBilingualSwap = def.subBilingualSwap
						a.settings.subFloating = def.subFloating
					}
				})
			})

		case "translator":
			prevProv, prevMSCustom, prevMSKey, prevMSRegion := a.settings.subProvider, a.settings.subMSCustom, a.settings.subMSKey, a.settings.subMSRegion
			prevGGCustom, prevGGKey, prevDLKey, prevDLEP := a.settings.subGoogleCustom, a.settings.subGoogleKey, a.settings.subDeepLKey, a.settings.subDeepLEndpoint
			prevDLCustom, prevMTCustom := a.settings.subDeepLCustom, a.settings.subMTranCustom
			prevTCID, prevTCKey, prevTCRegion := a.settings.subTencentID, a.settings.subTencentKey, a.settings.subTencentRegion
			prevMTURL, prevMTKey := a.settings.subMTranURL, a.settings.subMTranKey
			prevLLMURL, prevLLMKey, prevLLMModel := a.settings.subLLMBaseURL, a.settings.subLLMKey, a.settings.subLLMModel
			ui.Column(c).Width(sheetW(520)).Gap(12).Children(func() {
				lobeModalHeader(c, tr("翻译服务配置"), a.subTestBusy, "sub-tr-close", tr("完成"), func() {
					a.subTestGen++
					a.subTestBusy = false
					a.subTestResult = ""
					a.subTestErr = ""
					a.settingsSubSheet = ""
				})
				layout.ScrollArea(c.Key("sub-tr-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Gap(10).Padding(0, 4, 4, 0).Children(func() {
						// Provider values stay in their persisted Chinese spelling so saved
						// settings keep matching; only the display label is translated.
						providerOpts := make([]field.SelectOption, 0, 7)
						for _, pv := range []string{"免费翻译（Edge 通道）", "微软", "谷歌", "DeepL", "腾讯", "MTranServer", "LLM"} {
							providerOpts = append(providerOpts, field.SelectOption{Value: pv, Label: tr(pv)})
						}
						ui.Field(c.Key("f-ai-provider"), tr("翻译服务商"), func() {
							lobeSelectOptions(c.Key("set-ai-provider"), &a.settings.subProvider, providerOpts, 220, false)
						})

						switch a.settings.subProvider {
						case "微软":
							ui.Field(c.Key("f-ms-custom"), tr("使用自定义 Azure Key"), func() {
								choice.Switch(c.Key("set-ms-custom"), &a.settings.subMSCustom, choice.SwitchProps{})
							})
							if a.settings.subMSCustom {
								ui.Field(c.Key("f-ms-key"), "Azure API Key", func() {
									lobePasswordInput(c.Key("set-ms-key"), &a.settings.subMSKey, "", false, false)
								})
								ui.Field(c.Key("f-ms-region"), tr("区域 (Region)"), func() {
									lobeInput(c.Key("set-ms-region"), &a.settings.subMSRegion, "global / eastasia", false, false)
								})
							}
						case "谷歌":
							ui.Field(c.Key("f-gg-custom"), tr("使用自定义 Cloud API Key"), func() {
								choice.Switch(c.Key("set-gg-custom"), &a.settings.subGoogleCustom, choice.SwitchProps{})
							})
							if a.settings.subGoogleCustom {
								ui.Field(c.Key("f-gg-key"), "Google Translate API Key", func() {
									lobePasswordInput(c.Key("set-gg-key"), &a.settings.subGoogleKey, "", false, false)
								})
							}
						case "DeepL":
							// APTV Ch. 9.3: DeepL ships a built-in credential; the key fields only
							// appear after the user opts into their own key (subDeepLCustom).
							ui.Field(c.Key("f-dl-custom"), tr("使用自定义 DeepL Key"), func() {
								choice.Switch(c.Key("set-dl-custom"), &a.settings.subDeepLCustom, choice.SwitchProps{}).Label(tr("切换自定义 DeepL Key"))
							})
							if a.settings.subDeepLCustom {
								ui.Field(c.Key("f-dl-key"), "DeepL Auth Key", func() {
									lobePasswordInput(c.Key("set-dl-key"), &a.settings.subDeepLKey, "xxxx:fx", false, false)
								})
								ui.Field(c.Key("f-dl-ep"), tr("自定义端点（可选）"), func() {
									lobeInput(c.Key("set-dl-ep"), &a.settings.subDeepLEndpoint, tr("留空自动选择"), false, false)
								})
							} else {
								ui.Field(c.Key("f-dl-builtin"), tr("内置翻译服务"), func() {
									ui.Text(c, tr("使用内置 DeepL 凭据，无需填写 Key")).FontSize(12).TextColor(tk.TextDescription)
								})
							}
						case "腾讯":
							ui.Field(c.Key("f-tc-id"), "SecretId", func() {
								lobeInput(c.Key("set-tc-id"), &a.settings.subTencentID, "", false, false)
							})
							ui.Field(c.Key("f-tc-key"), "SecretKey", func() {
								lobePasswordInput(c.Key("set-tc-key"), &a.settings.subTencentKey, "", false, false)
							})
							ui.Field(c.Key("f-tc-region"), tr("地域"), func() {
								lobeInput(c.Key("set-tc-region"), &a.settings.subTencentRegion, "ap-guangzhou", false, false)
							})
						case "MTranServer":
							// APTV Ch. 9.3: without a custom server the built-in https://mt.aptv.app
							// is used, so the URL/Token fields stay hidden and the address is shown.
							ui.Field(c.Key("f-mt-custom"), tr("使用自定义 MTranServer"), func() {
								choice.Switch(c.Key("set-mt-custom"), &a.settings.subMTranCustom, choice.SwitchProps{}).Label(tr("切换自定义 MTranServer"))
							})
							if a.settings.subMTranCustom {
								ui.Field(c.Key("f-mt-url"), tr("服务器地址"), func() {
									lobeInput(c.Key("set-mt-url"), &a.settings.subMTranURL, "http://127.0.0.1:8989", false, false)
								})
								ui.Field(c.Key("f-mt-key"), tr("API Token（可选）"), func() {
									lobePasswordInput(c.Key("set-mt-key"), &a.settings.subMTranKey, "", false, false)
								})
							} else {
								ui.Field(c.Key("f-mt-builtin"), tr("内置服务地址"), func() {
									lobeTag(c, defaultMTranServerIndicator, display.TagInfo, display.TagFilled)
								})
							}
						case "LLM":
							ui.Field(c.Key("f-llm-url"), tr("OpenAI 兼容 Base URL"), func() {
								lobeInput(c.Key("set-llm-url"), &a.settings.subLLMBaseURL, "https://api.openai.com/v1", false, false)
							})
							ui.Field(c.Key("f-llm-key"), "API Key", func() {
								lobePasswordInput(c.Key("set-llm-key"), &a.settings.subLLMKey, "", false, false)
							})
							ui.Field(c.Key("f-llm-model"), tr("模型名称"), func() {
								lobeInput(c.Key("set-llm-model"), &a.settings.subLLMModel, "gpt-4o-mini / qwen-turbo", false, false)
							})
							ui.Field(c.Key("f-llm-ctx"), tr("携带上下文语境"), func() {
								ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
									choice.Switch(c.Key("set-llm-ctx"), &a.settings.subLLMEnableCtx, choice.SwitchProps{})
									if a.settings.subLLMEnableCtx {
										ui.Text(c, tr("历史行数")).FontSize(12).TextColor(tk.TextSecondary)
										lobeNumberInput(c.Key("set-llm-ctx-n"), &a.settings.subLLMMaxCtx, 1, 20, 1, false)
									}
								})
							})
							ui.Field(c.Key("f-ai-llm"), tr("关闭思考模式"), func() {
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
					if action.Button(c.Key("set-ai-test-btn"), tr("检测翻译服务"), action.ButtonProps{
						Variant: action.Primary,
					}).Disabled(a.subTestBusy).Clicked() {
						a.testSubtitleTranslationAsync()
					}
				})
			})
			if a.settings.subProvider != prevProv || a.settings.subMSCustom != prevMSCustom || a.settings.subMSKey != prevMSKey || a.settings.subMSRegion != prevMSRegion ||
				a.settings.subGoogleCustom != prevGGCustom || a.settings.subGoogleKey != prevGGKey || a.settings.subDeepLKey != prevDLKey || a.settings.subDeepLEndpoint != prevDLEP ||
				a.settings.subDeepLCustom != prevDLCustom || a.settings.subMTranCustom != prevMTCustom ||
				a.settings.subTencentID != prevTCID || a.settings.subTencentKey != prevTCKey || a.settings.subTencentRegion != prevTCRegion ||
				a.settings.subMTranURL != prevMTURL || a.settings.subMTranKey != prevMTKey ||
				a.settings.subLLMBaseURL != prevLLMURL || a.settings.subLLMKey != prevLLMKey || a.settings.subLLMModel != prevLLMModel {
				a.subTestGen++
				a.subTestBusy = false
				a.subTestResult = ""
				a.subTestErr = ""
			}

		case "proxy":
			title := tr("添加代理")
			btnLbl := tr("添加代理")
			if a.proxyEditID != "" {
				title = tr("编辑代理")
				btnLbl = tr("更新代理")
			}
			ui.Column(c).Width(sheetW(460)).Gap(12).Children(func() {
				lobeModalHeader(c, title, false, "sub-proxy-close", tr("取消"), func() {
					a.clearProxySheetState()
					a.settingsSubSheet = ""
				})
				// The form scrolls inside a bounded height so a short window never pushes the
				// save button out of reach (Agy #2 P2-4).
				layout.ScrollArea(c.Key("sub-proxy-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Gap(10).Padding(0, 4, 4, 0).Children(func() {
						ui.Row(c).FillWidth().Gap(10).Children(func() {
							ui.Field(c.Key("f-uproxy-name"), tr("名称"), func() {
								lobeInput(c.Key("uproxy-name"), &a.proxyFormName, tr("例如：香港线路（可选）"), false, false)
							}).Grow(1)
							ui.Field(c.Key("f-uproxy-type"), tr("类型"), func() {
								lobeSelectString(c.Key("uproxy-type"), &a.proxyFormType, []string{"HTTP", "SOCKS5"}, 110, false)
							}).Shrink(0)
						})
						ui.Row(c).FillWidth().Gap(10).Children(func() {
							ui.Field(c.Key("f-uproxy-host"), tr("服务器地址 *"), func() {
								lobeInput(c.Key("uproxy-host"), &a.proxyFormHost, "127.0.0.1", false, a.proxyFormErr != "")
							}).Grow(2)
							ui.Field(c.Key("f-uproxy-port"), tr("端口 *"), func() {
								lobeInput(c.Key("uproxy-port"), &a.proxyFormPort, "7890", false, a.proxyFormErr != "")
							}).Grow(1)
						})
						ui.Row(c).FillWidth().Gap(10).Children(func() {
							ui.Field(c.Key("f-uproxy-user"), tr("用户名"), func() {
								lobeInput(c.Key("uproxy-user"), &a.proxyFormUser, tr("可选"), false, false)
							}).Grow(1)
							ui.Field(c.Key("f-uproxy-pass"), tr("密码"), func() {
								lobePasswordInput(c.Key("uproxy-pass"), &a.proxyFormPass, tr("可选"), false, false)
							}).Grow(1)
						})
						if a.proxyFormErr != "" {
							feedback.Alert(c, a.proxyFormErr, feedback.AlertProps{Type: feedback.Error})
						}
					})
				}).FillWidth().MaxHeight(proxyScrollMaxH)
				ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Shrink(0).Children(func() {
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
		a.closeSettingsSubSheetState(a.settingsSubSheet)
	}
}
