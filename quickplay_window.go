package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/parser/m3u"
	"kankan/internal/store"
)

// quickPlayWindowView renders the independent Quick Play window using Lobe MyGo components.
func (a *app) quickPlayWindowView(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	_ = applyAPTVTheme(c, false, a.settings.appearance)
	tk := lobeTokens(c)
	c.Root().Background(tk.BgLayout)

	layout.ScrollArea(c.Key("qp-win-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Padding(14, 20, 20, 20).Gap(12).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(8).Grow(1).Children(func() {
					ui.Icon(c, lucide.Tv()).FontSize(18).TextColor(tk.TextHeading)
					ui.Text(c, tr("快速播放")).FontSize(18).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
				})
				action.Segmented(c.Key("qp-win-seg"), &a.quickPlayTab, []string{tr("网络播放"), tr("本地播放")}, action.SegmentedProps{
					Variant: action.SegmentedFilled,
					Size:    theme.Small,
				}).Label(tr("快速播放模式"))
			})

			if a.quickPlayTab == 0 {
				a.renderQuickPlayNetworkTab(c)
			} else {
				a.renderQuickPlayLocalTab(c)
			}
		})
	}).Fill()

	a.flushToasts(c)
}

func (a *app) renderQuickPlayNetworkTab(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	tk := lobeTokens(c)

	layout.Block(c.Key("qp-net-card"), layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).FillWidth().Radius(tk.BorderRadiusLG).Padding(14, 16).Gap(10).Children(func() {
		ui.Field(c.Key("qp-url-field"), tr("播放地址 *"), func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				var urlIn ui.Element
				ui.Column(c).Grow(1).MinWidth(0).Children(func() {
					urlIn = lobeInput(c.Key("qp-url"), &a.quickPlayURL, tr("支持 http、rtp、rtsp、rtmp 等直播流地址"), false, a.quickPlayError != "")
				})
				if urlIn.Submitted() {
					a.submitQuickPlayNetwork()
				}
				if action.Button(c.Key("qp-paste"), tr("粘贴"), action.ButtonProps{
					Variant: action.Default,
				}).Clicked() {
					if clip := strings.TrimSpace(mygo.Clipboard.ReadText()); clip != "" {
						a.quickPlayURL = clip
						a.quickPlayError = ""
					}
				}
			})
		}).Error(a.quickPlayError)

		ui.Field(c.Key("qp-name-field"), tr("频道名称"), func() {
			lobeInput(c.Key("qp-name"), &a.quickPlayName, tr("频道名称（可选）"), false, false)
		})

		ui.Row(c).FillWidth().Gap(12).Children(func() {
			ui.Field(c.Key("qp-ua-field"), "User-Agent", func() {
				lobeInput(c.Key("qp-ua"), &a.quickPlayUA, tr("Mozilla/5.0（可选）"), false, false)
			}).Grow(1)
			ui.Field(c.Key("qp-ref-field"), "Referer", func() {
				lobeInput(c.Key("qp-ref"), &a.quickPlayReferer, tr("https://example.com（可选）"), false, false)
			}).Grow(1)
		})

		ui.Field(c.Key("qp-headers-field"), tr("HTTP 请求头"), func() {
			lobeTextArea(c.Key("qp-headers"), &a.quickPlayHeaders, tr("HTTP 请求头（可选，每行 Key: Value）"), 2, 4, false, false)
		})

		ui.Row(c).FillWidth().Gap(12).Children(func() {
			ui.Field(c.Key("qp-http-field"), tr("HTTP 代理"), func() {
				lobeInput(c.Key("qp-http-proxy"), &a.quickPlayHTTPProxy, tr("host:port（可选）"), false, false)
			}).Grow(1)
			ui.Field(c.Key("qp-socks5-field"), tr("SOCKS5 代理"), func() {
				lobeInput(c.Key("qp-socks5-proxy"), &a.quickPlaySOCKS5Proxy, tr("host:port（可选）"), false, false)
			}).Grow(1)
		})

		ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Margin(2, 0, 0, 0).Children(func() {
			if action.Button(c.Key("qp-cancel"), tr("取消"), action.ButtonProps{
				Variant: action.Default,
			}).Clicked() {
				a.closeQuickPlayWindow()
			}
			kc := c.Key("qp-play")
			playBtn := action.StyleButton(kc, ui.ButtonBase(kc), "", action.ButtonProps{
				Variant: action.Primary,
			}).Label(tr("立即播放"))
			playBtn.Children(func() {
				ui.Icon(c, lucide.Play()).FontSize(13)
				ui.Text(c, tr("立即播放")).SingleLine()
			})
			if playBtn.Clicked() {
				a.submitQuickPlayNetwork()
			}
		})
	})

	ui.Column(c).FillWidth().Gap(10).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			ui.Text(c, tr("播放历史")).FontSize(13.5).FontWeight(600).TextColor(tk.TextHeading).Grow(1)
			if len(a.quickPlayHistory) > 0 {
				if action.Button(c.Key("qp-clear-hist"), tr("清空"), action.ButtonProps{
					Variant: action.Text,
					Size:    theme.Small,
				}).Clicked() {
					prev := a.quickPlayHistory
					a.quickPlayHistory = nil
					if err := a.persistQuickPlayHistory(); err != nil {
						a.quickPlayHistory = prev
						a.setNotice("清空播放历史失败："+err.Error(), true)
					}
				}
			}
		})
		ui.Column(c).FillWidth().Children(func() {
			field.SearchBar(c.Key("qp-hist-search"), &a.quickPlayHistQuery, field.SearchBarProps{
				Placeholder: tr("搜索播放历史"),
				Variant:     field.InputOutlined,
				Size:        theme.Middle,
			}).Label(tr("搜索播放历史"))
		})
	})

	q := strings.TrimSpace(strings.ToLower(a.quickPlayHistQuery))
	var filtered []quickPlayRecord
	for _, rec := range a.quickPlayHistory {
		if q == "" || strings.Contains(strings.ToLower(rec.Name), q) || strings.Contains(strings.ToLower(rec.URL), q) {
			filtered = append(filtered, rec)
		}
	}

	if len(filtered) == 0 {
		ui.Column(c).FillWidth().Padding(28, 12).Center().Children(func() {
			ui.Text(c, tr("暂无播放历史")).FontSize(13).TextColor(tk.TextDescription)
		})
		return
	}

	layout.Block(c, layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).FillWidth().Radius(tk.BorderRadiusLG).Clip().Children(func() {
		for i, rec := range filtered {
			if i > 0 {
				layout.Divider(c, layout.DividerProps{})
			}
			rowID := rec.ID
			if rowID == "" {
				rowID = rec.dedupeKey()
			}
			row := ui.Row(c.Key("qp-hist-"+rowID)).Padding(10, 14).AlignItems(ui.Center).Gap(8)
			row.Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Text(c, rec.Name).FontSize(13).FontWeight(500).TextColor(tk.Text).SingleLine()
					ui.Text(c, rec.URL).FontSize(11).TextColor(tk.TextDescription).SingleLine()
				})
				if action.Button(c.Key("qp-hist-fill-"+rowID), tr("填入"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Clicked() {
					a.quickPlayURL = rec.URL
					a.quickPlayName = rec.Name
					a.quickPlayUA = rec.UA
					a.quickPlayReferer = rec.Referer
					a.quickPlayHeaders = rec.Headers
					a.quickPlayHTTPProxy = rec.HTTPProxy
					a.quickPlaySOCKS5Proxy = rec.SOCKS5Proxy
					a.quickPlayError = ""
				}
				if action.Button(c.Key("qp-hist-play-"+rowID), tr("播放"), action.ButtonProps{
					Variant: action.Filled,
					Size:    theme.Small,
				}).Clicked() {
					a.playQuickRecord(rec)
				}
				action.ActionIcon(c.Key("qp-hist-del-"+rowID), lucide.X(), action.ActionIconProps{
					Variant: action.ActionIconBorderless,
					Size:    theme.Small,
					Title:   tr("删除记录"),
				}).OnClick(func() {
					a.deleteQuickPlayRecord(rec)
				})
			})
		}
	})
}

func (a *app) deleteQuickPlayRecord(target quickPlayRecord) {
	idx := -1
	for i, existing := range a.quickPlayHistory {
		if target.ID != "" && existing.ID == target.ID {
			idx = i
			break
		}
		if target.ID == "" && existing.dedupeKey() == target.dedupeKey() {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	prev := slices.Clone(a.quickPlayHistory)
	a.quickPlayHistory = slices.Delete(slices.Clone(a.quickPlayHistory), idx, idx+1)
	if err := a.persistQuickPlayHistory(); err != nil {
		a.quickPlayHistory = prev
		a.setNotice("删除播放历史失败："+err.Error(), true)
	}
}

func (a *app) playQuickRecord(rec quickPlayRecord) {
	ch := model.Channel{
		model.KeyName:          rec.Name,
		model.KeyURL:           rec.URL,
		model.KeyGroupTitle:    "快速播放",
		model.KeyHTTPUserAgent: rec.UA,
		model.KeyHTTPReferrer:  rec.Referer,
		model.KeyHTTPHeader:    rec.Headers,
		model.KeyHTTPProxy:     rec.HTTPProxy,
		model.KeySOCKS5Proxy:   rec.SOCKS5Proxy,
	}
	ch.EnsureKey()
	a.recordQuickPlayHistory(rec)
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
}

func (a *app) recordQuickPlayHistory(rec quickPlayRecord) {
	if rec.ID == "" {
		rec.ID = store.NewID("qp")
	}
	prev := slices.Clone(a.quickPlayHistory)
	dk := rec.dedupeKey()
	next := slices.DeleteFunc(slices.Clone(a.quickPlayHistory), func(existing quickPlayRecord) bool {
		return existing.dedupeKey() == dk
	})
	next = append([]quickPlayRecord{rec}, next...)
	if len(next) > maxQuickPlayHistory {
		next = next[:maxQuickPlayHistory]
	}
	a.quickPlayHistory = next
	if err := a.persistQuickPlayHistory(); err != nil {
		a.quickPlayHistory = prev
		a.setNotice("保存播放历史失败："+err.Error(), true)
	}
}

func (a *app) submitQuickPlayNetwork() {
	raw := strings.TrimSpace(a.quickPlayURL)
	if !m3u.IsSupportedStreamURL(raw) {
		a.quickPlayError = i18n.T(a.settings.language, "请输入以 http、rtp、rtsp、rtmp 等开头的有效直播流地址")
		return
	}
	name := strings.TrimSpace(a.quickPlayName)
	if name == "" {
		name = "快速播放"
	}
	rec := quickPlayRecord{
		ID:          store.NewID("qp"),
		Name:        name,
		URL:         raw,
		UA:          strings.TrimSpace(a.quickPlayUA),
		Referer:     strings.TrimSpace(a.quickPlayReferer),
		Headers:     strings.TrimSpace(a.quickPlayHeaders),
		HTTPProxy:   strings.TrimSpace(a.quickPlayHTTPProxy),
		SOCKS5Proxy: strings.TrimSpace(a.quickPlaySOCKS5Proxy),
	}
	a.quickPlayError = ""
	a.playQuickRecord(rec)
}

func (a *app) renderQuickPlayLocalTab(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	tk := lobeTokens(c)

	// Drop size labels for videos no longer in the history (covers removals
	// from every call site, not just the ones in this file).
	a.pruneLocalVideoSizeCache()

	lobeSectionCard(c.Key("qp-local-card"), "", func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
			ui.Column(c).Grow(1).Gap(4).Children(func() {
				ui.Text(c, tr("本地视频")).FontSize(14).FontWeight(600).TextColor(tk.TextHeading)
				ui.Text(c, tr("所选视频只记录在此设备，不会同步到其他设备。")).FontSize(12).TextColor(tk.TextDescription)
			})
			kc := c.Key("qp-choose-video")
			chooseBtn := action.StyleButton(kc, ui.ButtonBase(kc), "", action.ButtonProps{
				Variant: action.Primary,
			}).Label(tr("选择视频文件..."))
			chooseBtn.Children(func() {
				ui.Icon(c, lucide.FolderOpen()).FontSize(14)
				ui.Text(c, tr("选择视频文件...")).SingleLine()
			})
			if chooseBtn.Clicked() {
				a.pickLocalVideoFileAsync()
			}
		})
	})

	ui.Row(c).AlignItems(ui.Center).Children(func() {
		ui.Text(c, tr("已添加视频")).FontSize(13.5).FontWeight(600).TextColor(tk.TextHeading).Grow(1)
		if len(a.localVideoHistory) > 0 {
			if action.Button(c.Key("qp-clear-local"), tr("清空"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Clicked() {
				prev := a.localVideoHistory
				a.localVideoHistory = nil
				if err := a.persistLocalVideoHistory(); err != nil {
					a.localVideoHistory = prev
					a.setNotice("清空已添加视频失败："+err.Error(), true)
				} else {
					cleared := make([]string, len(prev))
					for i, v := range prev {
						cleared[i] = v.Path
					}
					evictLocalVideoSizeCache(cleared...)
				}
			}
		}
	})

	if len(a.localVideoHistory) == 0 {
		ui.Column(c).FillWidth().Padding(28, 12).Center().Children(func() {
			ui.Text(c, tr("暂无已添加视频")).FontSize(13).TextColor(tk.TextDescription)
		})
		return
	}

	layout.Block(c, layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).FillWidth().Radius(tk.BorderRadiusLG).Clip().Children(func() {
		for i, v := range a.localVideoHistory {
			if i > 0 {
				layout.Divider(c, layout.DividerProps{})
			}
			sizeLabel := a.localVideoFileSizeLabel(v.Path)
			ui.Row(c.Key("qp-local-"+v.Path)).Padding(10, 14).AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Icon(c, lucide.Film()).FontSize(15).TextColor(tk.TextTertiary)
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Text(c, v.Name).FontSize(13).FontWeight(500).TextColor(tk.Text).SingleLine()
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Text(c, v.Path).FontSize(11).TextColor(tk.TextDescription).SingleLine().Shrink(1).MinWidth(0)
						if sizeLabel != "" {
							ui.Text(c, "·").FontSize(11).TextColor(tk.TextTertiary).SingleLine().Shrink(0)
							ui.Text(c, sizeLabel).FontSize(11).TextColor(tk.TextDescription).SingleLine().Shrink(0)
						}
					})
				})
				if action.Button(c.Key("qp-local-play-"+v.Path), tr("播放"), action.ButtonProps{
					Variant: action.Filled,
					Size:    theme.Small,
				}).Clicked() {
					playlist := make([]model.Channel, len(a.localVideoHistory))
					for j, item := range a.localVideoHistory {
						ch := model.Channel{
							model.KeyName:       item.Name,
							model.KeyURL:        filePathToURL(item.Path),
							model.KeyGroupTitle: "本地视频",
						}
						ch.EnsureKey()
						playlist[j] = ch
					}
					a.openTrustedLocalVideo(playlist[i], playlist, i)
				}
				action.ActionIcon(c.Key("qp-local-del-"+v.Path), lucide.X(), action.ActionIconProps{
					Variant: action.ActionIconBorderless,
					Size:    theme.Small,
					Title:   tr("移除视频"),
				}).OnClick(func() {
					a.deleteLocalVideoRecord(v.Path)
				})
			})
		}
	})
}

func (a *app) deleteLocalVideoRecord(path string) {
	idx := slices.IndexFunc(a.localVideoHistory, func(v localVideoRecord) bool {
		return v.Path == path
	})
	if idx < 0 {
		return
	}
	prev := slices.Clone(a.localVideoHistory)
	a.localVideoHistory = slices.Delete(slices.Clone(a.localVideoHistory), idx, idx+1)
	if err := a.persistLocalVideoHistory(); err != nil {
		a.localVideoHistory = prev
		a.setNotice("移除视频失败："+err.Error(), true)
		return
	}
	// Drop the cached size label so a re-added video is re-probed instead of
	// showing a stale size.
	evictLocalVideoSizeCache(path)
}

func formatQuickPlayFileSize(size int64) string {
	if size < 0 {
		return ""
	}
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case size >= gb:
		return fmt.Sprintf("%.2f GB", float64(size)/float64(gb))
	case size >= mb:
		return fmt.Sprintf("%.1f MB", float64(size)/float64(mb))
	case size >= kb:
		return fmt.Sprintf("%.1f KB", float64(size)/float64(kb))
	default:
		return fmt.Sprintf("%d B", size)
	}
}

// Local video size-label memoization.
//
// renderQuickPlayLocalTab runs on every UI build pass (hover, mouse move,
// timer ticks), so each row must not re-stat its file per frame: on offline
// network shares a single os.Stat can freeze the UI thread for seconds.
// Labels are cached for localVideoSizeCacheTTL; UNC / network-share paths are
// never probed synchronously — a background goroutine resolves them once and
// requests a repaint via a.dispatch when the value lands.
const (
	localVideoSizeCacheMaxEntries = 256
	localVideoSizeCacheTTL        = 30 * time.Second
)

// localVideoStatFn is injectable so tests can count and fake stat calls.
var localVideoStatFn = os.Stat

type localVideoSizeEntry struct {
	label    string
	resolved time.Time
	inflight bool // a background probe for a network-share path is running
}

var (
	localVideoSizeMu    sync.Mutex
	localVideoSizeCache = map[string]localVideoSizeEntry{}
)

// isNetworkSharePath reports whether p points at a UNC / network share
// (\\server\share or //server/share) whose stat may block for seconds when
// the host is offline.
func isNetworkSharePath(p string) bool {
	return strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//")
}

func statLocalVideoLabel(p string) string {
	fi, err := localVideoStatFn(p)
	if err != nil || fi.IsDir() {
		return ""
	}
	return formatQuickPlayFileSize(fi.Size())
}

// storeLocalVideoSizeLocked adds a resolved entry while keeping the cache
// bounded: expired entries are dropped first, then arbitrary non-in-flight
// ones once the hard cap is still exceeded.
func storeLocalVideoSizeLocked(p, label string, now time.Time) {
	if len(localVideoSizeCache) >= localVideoSizeCacheMaxEntries {
		for k, e := range localVideoSizeCache {
			if !e.inflight && now.Sub(e.resolved) >= localVideoSizeCacheTTL {
				delete(localVideoSizeCache, k)
			}
		}
		for k, e := range localVideoSizeCache {
			if len(localVideoSizeCache) < localVideoSizeCacheMaxEntries {
				break
			}
			if e.inflight {
				continue
			}
			delete(localVideoSizeCache, k)
		}
	}
	localVideoSizeCache[p] = localVideoSizeEntry{label: label, resolved: now}
}

// evictLocalVideoSizeCache drops cached size labels for the given paths so a
// removed or re-added video is re-probed instead of showing a stale label.
func evictLocalVideoSizeCache(paths ...string) {
	localVideoSizeMu.Lock()
	defer localVideoSizeMu.Unlock()
	for _, p := range paths {
		delete(localVideoSizeCache, strings.TrimSpace(p))
	}
}

// resetLocalVideoSizeCache clears every memoized label (used by tests).
func resetLocalVideoSizeCache() {
	localVideoSizeMu.Lock()
	defer localVideoSizeMu.Unlock()
	localVideoSizeCache = map[string]localVideoSizeEntry{}
}

// pruneLocalVideoSizeCache drops entries for paths that are no longer in the
// local video history. In-flight probes are left alone: the finishing
// goroutine re-stores its result unconditionally and the next prune removes
// it. Runs on the UI thread only.
func (a *app) pruneLocalVideoSizeCache() {
	localVideoSizeMu.Lock()
	defer localVideoSizeMu.Unlock()
	if len(localVideoSizeCache) == 0 {
		return
	}
	for k, e := range localVideoSizeCache {
		if e.inflight {
			continue
		}
		found := false
		for _, v := range a.localVideoHistory {
			if strings.TrimSpace(v.Path) == k {
				found = true
				break
			}
		}
		if !found {
			delete(localVideoSizeCache, k)
		}
	}
}

// localVideoFileSizeLabel returns the memoized human-readable size label for a
// local video path, or "" while a network-share probe is pending. Local
// filesystem paths are probed synchronously once per TTL window (a cold miss
// pays one stat; rebuilds pay zero syscalls); UNC paths are probed only in
// the background so an offline share never stalls a frame.
func (a *app) localVideoFileSizeLabel(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return ""
	}
	now := time.Now()
	if isNetworkSharePath(p) {
		return a.networkVideoFileSizeLabel(p, now)
	}
	localVideoSizeMu.Lock()
	if e, ok := localVideoSizeCache[p]; ok && now.Sub(e.resolved) < localVideoSizeCacheTTL {
		localVideoSizeMu.Unlock()
		return e.label
	}
	localVideoSizeMu.Unlock()
	label := statLocalVideoLabel(p)
	localVideoSizeMu.Lock()
	storeLocalVideoSizeLocked(p, label, now)
	localVideoSizeMu.Unlock()
	return label
}

// networkVideoFileSizeLabel never stats synchronously: a cache miss (or an
// expired entry) schedules exactly one background probe, keeps any stale
// label visible in the meantime, and repaints via a.dispatch once resolved.
func (a *app) networkVideoFileSizeLabel(p string, now time.Time) string {
	localVideoSizeMu.Lock()
	e, has := localVideoSizeCache[p]
	if has {
		if !e.inflight && now.Sub(e.resolved) < localVideoSizeCacheTTL {
			localVideoSizeMu.Unlock()
			return e.label // fresh hit: zero syscalls
		}
		if e.inflight {
			localVideoSizeMu.Unlock()
			return e.label // a background probe is already running
		}
		// Expired: fall through and schedule one refresh probe below.
	}
	// Capture the (test-injectable) stat fn on the UI thread, then mark the
	// entry in-flight so rebuilds never spawn a second probe.
	statFn := localVideoStatFn
	localVideoSizeCache[p] = localVideoSizeEntry{label: e.label, inflight: true}
	localVideoSizeMu.Unlock()
	go func() {
		label := ""
		if fi, err := statFn(p); err == nil && !fi.IsDir() {
			label = formatQuickPlayFileSize(fi.Size())
		}
		resolved := time.Now()
		localVideoSizeMu.Lock()
		storeLocalVideoSizeLocked(p, label, resolved)
		localVideoSizeMu.Unlock()
		a.dispatch(func() { a.invalidateOtherWindows() })
	}()
	// e.label is the stale label while refreshing, "" on a true miss.
	return e.label
}
