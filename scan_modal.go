package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/parser/m3u"
	"kankan/internal/scan"
	"kankan/internal/source"
	"kankan/internal/store"
)

const defaultScanMaxCandidates = 2000

var (
	scanSavingMu   sync.Mutex
	scanSavingApps = map[*app]bool{}
)

func (a *app) isScanSaving() bool {
	scanSavingMu.Lock()
	v := scanSavingApps[a]
	scanSavingMu.Unlock()
	return v
}

func (a *app) setScanSaving(v bool) {
	scanSavingMu.Lock()
	if v {
		scanSavingApps[a] = true
	} else {
		delete(scanSavingApps, a)
	}
	scanSavingMu.Unlock()
}

func (a *app) stopScanTool() {
	if a.scanCancel != nil {
		a.scanCancel()
		a.scanCancel = nil
	}
	a.scanRunning = false
	a.setScanSaving(false)
}

func (a *app) startScanTool() {
	if a.scanRunning {
		return
	}
	tpl := strings.TrimSpace(a.scanTemplate)
	if tpl == "" {
		a.scanErr = i18n.T(a.settings.language, "请填写包含区间如 (0-9) 或 (0-f) 的备扫链接模板")
		return
	}
	client, err := a.effectiveHTTPClient()
	if err != nil {
		a.scanErr = err.Error()
		return
	}
	mode := scan.ModeHTTP
	if a.scanMode == 1 {
		mode = scan.ModeEnhanced
	}
	conc := int(a.scanConcurrency)
	if conc < 1 {
		conc = 8
	}
	if conc > 99 {
		conc = 99
	}
	toSec := int(a.scanTimeout)
	if toSec < 1 {
		toSec = 5
	}
	if toSec > 99 {
		toSec = 99
	}

	scanUA := strings.TrimSpace(a.scanCustomUA)
	hdrs := source.ParseCustomHeaders(a.settings.customHTTPHeaders)
	rawUA := scanUA
	if rawUA == "" {
		rawUA = strings.TrimSpace(a.settings.customUserAgent)
	}
	ua := ""
	if rawUA != "" {
		resolved := a.resolveUA(rawUA)
		if scanUA != "" || resolved != defaultPlatformUserAgent() {
			ua = resolved
		}
	}
	if scanUA != "" {
		for k := range hdrs {
			if strings.EqualFold(k, "User-Agent") {
				delete(hdrs, k)
			}
		}
	} else {
		for k, v := range hdrs {
			if strings.EqualFold(k, "User-Agent") {
				if resolved := strings.TrimSpace(a.resolveUA(v)); resolved != "" {
					hdrs[k] = resolved
				}
			}
		}
	}

	a.scanGen++
	myGen := a.scanGen
	ctx, cancel := context.WithCancel(a.baseContext())
	a.scanCancel = cancel
	a.scanRunning = true
	a.scanPhase = scan.PhaseRunning
	a.scanTotal = 0
	a.scanCompleted = 0
	a.scanFound = 0
	a.scanResults = nil
	a.scanErr = ""

	scanProxyURL, proxyErr := a.resolveProxyURLForChannel(nil, nil)
	if proxyErr != nil {
		cancel()
		a.scanRunning = false
		a.scanCancel = nil
		a.scanErr = proxyErr.Error()
		return
	}
	cfg := scan.Config{
		Template:           tpl,
		Mode:               mode,
		Concurrency:        conc,
		Timeout:            time.Duration(toSec) * time.Second,
		MaxCandidates:      defaultScanMaxCandidates,
		UserAgent:          ua,
		Headers:            hdrs,
		ProxyURL:           scanProxyURL,
		DisableSystemProxy: !a.settings.useSystemHTTPProxy,
		RTSPOverTCP:        a.settings.rtspOverTCP,
		Client:             client,
	}

	go func() {
		var lastDispatch time.Time
		var lastTotal int
		results, phase, runErr := scan.Run(ctx, cfg, func(p scan.Progress) {
			lastTotal = p.Total
			now := time.Now()
			isImportant := p.Phase != scan.PhaseRunning || (p.Latest != nil && p.Latest.Reachable) || now.Sub(lastDispatch) >= 80*time.Millisecond
			if !isImportant {
				return
			}
			lastDispatch = now
			snap := p
			var latestCopy *scan.Result
			if p.Latest != nil {
				cp := *p.Latest
				latestCopy = &cp
			}
			a.dispatch(func() {
				if a.scanGen != myGen || !a.scanRunning {
					return
				}
				a.scanPhase = snap.Phase
				a.scanTotal = snap.Total
				a.scanCompleted = snap.Completed
				a.scanFound = snap.Found
				if latestCopy != nil && latestCopy.Reachable {
					dup := false
					for _, existing := range a.scanResults {
						if existing.Candidate.Index == latestCopy.Candidate.Index {
							dup = true
							break
						}
					}
					if !dup {
						a.scanResults = append(a.scanResults, *latestCopy)
					}
				}
			})
		})
		cancel()

		reachable := make([]scan.Result, 0, len(results))
		for _, r := range results {
			if r.Reachable {
				reachable = append(reachable, r)
			}
		}
		a.dispatch(func() {
			if a.scanGen != myGen {
				return
			}
			a.scanCancel = nil
			a.scanRunning = false
			a.scanPhase = phase
			a.scanTotal = lastTotal
			a.scanCompleted = len(results)
			a.scanFound = len(reachable)
			if runErr != nil {
				a.scanErr = runErr.Error()
				return
			}
			a.scanResults = reachable
			if phase == scan.PhaseCancelled {
				a.setNotice(fmt.Sprintf("已取消扫描，保留 %d 个可用频道", len(reachable)), false)
			} else {
				a.setNotice(fmt.Sprintf("扫描完成，共发现 %d 个可用频道", len(reachable)), false)
			}
		})
	}()
}

func (a *app) scanFallbackUserAgent() string {
	if raw := strings.TrimSpace(a.scanCustomUA); raw != "" {
		return strings.TrimSpace(a.resolveUA(raw))
	}
	return ""
}

func (a *app) scanResultChannel(r scan.Result) model.Channel {
	ch := model.Channel{
		model.KeyName:       r.Candidate.Name,
		model.KeyURL:        r.Candidate.URL,
		model.KeyGroupTitle: "扫源结果",
	}
	ua := strings.TrimSpace(r.UserAgent)
	if ua == "" {
		ua = a.scanFallbackUserAgent()
	}
	if ua != "" {
		ch[model.KeyHTTPUserAgent] = ua
	}
	ch.EnsureKey()
	return ch
}

func (a *app) scanResultChannels(minHeight int) []model.Channel {
	channels := scan.ResultsToChannels(a.scanResults, "扫源结果", minHeight)
	if fallbackUA := a.scanFallbackUserAgent(); fallbackUA != "" {
		for _, ch := range channels {
			if strings.TrimSpace(ch[model.KeyHTTPUserAgent]) == "" {
				ch[model.KeyHTTPUserAgent] = fallbackUA
			}
		}
	}
	return channels
}

func commonChannelUserAgent(channels []model.Channel) string {
	common := ""
	for _, ch := range channels {
		ua := strings.TrimSpace(ch[model.KeyHTTPUserAgent])
		if ua == "" {
			return ""
		}
		if common == "" {
			common = ua
		} else if common != ua {
			return ""
		}
	}
	return common
}

func (a *app) buildScanExportM3U() (string, bool) {
	channels := a.scanResultChannels(0)
	if len(channels) == 0 {
		return "", false
	}
	return m3u.ExportM3U(&model.PlaylistResult{Channels: channels}), true
}

func (a *app) saveScanResultsAsConfig(minHeight int, label string) {
	if a.isScanSaving() {
		return
	}
	channels := a.scanResultChannels(minHeight)
	if len(channels) == 0 {
		a.scanErr = fmt.Sprintf(i18n.T(a.settings.language, "没有符合条件（%s）的可用频道"), label)
		return
	}
	var headers map[string]string
	if ua := commonChannelUserAgent(channels); ua != "" {
		headers = map[string]string{"User-Agent": ua}
	}
	title := fmt.Sprintf("扫源结果 (%s · %s)", label, time.Now().Format("01-02 15:04"))
	cfg := &model.Config{
		ID:           store.NewID("cfg"),
		Title:        title,
		Type:         model.ConfigTypeLocal,
		Channels:     channels,
		CategoryList: model.ExtractCategories(channels),
		Headers:      headers,
		Seq:          a.nextConfigSeq(),
		Selected:     false,
	}
	cfg.NormalizeDefaults()
	prepared, err := store.PrepareConfigSaveNormalized(cfg)
	if err != nil {
		a.scanErr = i18n.T(a.settings.language, "准备配置失败：") + err.Error()
		return
	}
	a.setScanSaving(true)
	myWinGen := a.scanWinGen
	a.commitPreparedNewConfigAsync(prepared, func(saved *model.Config) {
		a.setScanSaving(false)
		if a.scanWinGen == myWinGen {
			a.scanModalOpen = false
			a.closeScanWindow()
		}
		a.setNotice(fmt.Sprintf("已添加配置「%s」（%d 个频道）", saved.DisplayTitle(), saved.ChannelCount), false)
	}, func(saveErr error) {
		a.setScanSaving(false)
		if a.scanWinGen == myWinGen {
			a.scanErr = i18n.T(a.settings.language, "保存配置失败：") + saveErr.Error()
		}
	})
}

// writeFileAtomic writes data to a temp file in the same directory, syncs it,
// and renames it into place so partial/failed writes never truncate an existing file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".kankan-export-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = os.Remove(tmpPath)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

func (a *app) exportScanResultsM3UAsync() {
	content, ok := a.buildScanExportM3U()
	if !ok {
		a.scanErr = i18n.T(a.settings.language, "暂无可导出的扫描结果")
		return
	}
	win := a.mainWindow()
	go func() {
		outPath, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent:      win,
			Title:       "导出扫源结果 M3U",
			DefaultPath: "扫源结果.m3u",
			Filters:     []mygo.FileFilter{{Name: "M3U 播放列表", Extensions: []string{"m3u"}}},
		})
		if err != nil || strings.TrimSpace(outPath) == "" {
			return
		}
		writeErr := writeFileAtomic(outPath, []byte(content), 0o644)
		a.dispatch(func() {
			if writeErr != nil {
				a.setNotice("导出失败："+writeErr.Error(), true)
				return
			}
			a.setNotice("已导出扫源结果到 "+outPath, false)
		})
	}()
}

// scanWindowView renders the independent APTV-style Scanner window (900x600).
func (a *app) scanWindowView(c *ui.Context) {
	_ = applyAPTVTheme(c, false, a.settings.appearance)
	tk := lobeTokens(c)
	c.Root().Background(tk.BgLayout)

	ui.Column(c.Key("scan-win-root")).Fill().Padding(18, 22, 18, 22).Gap(12).Children(func() {
		a.renderScanToolBody(c, true)
	})
	a.flushToasts(c)
}

// renderScanModal renders a fallback modal only when no independent scan window hook is wired (e.g. headless tests).
func (a *app) renderScanModal(c *ui.Context) {
	if a.hasScanWindow() {
		return
	}
	winW, winH := c.Size()
	modalW := float32(740)
	if winW > 0 {
		modalW = min(modalW, max(float32(360), winW-48))
	}
	modalH := float32(520)
	if winH > 0 {
		modalH = min(modalH, max(float32(280), winH-48))
	}
	m := lobeModal(c.Key("modal-scan-tool"), &a.scanModalOpen, func() {
		ui.Column(c).Width(modalW).Height(modalH).Gap(12).Children(func() {
			lobeModalHeader(c, i18n.T(a.settings.language, "扫源工具"), a.scanRunning, "scan-close", i18n.T(a.settings.language, "关闭"), func() {
				a.scanWinGen++
				a.stopScanTool()
				a.scanModalOpen = false
			})
			a.renderScanToolBody(c, false)
		})
	})
	if m.Dismissed() {
		a.scanWinGen++
		a.stopScanTool()
	}
}

func (a *app) renderScanToolBody(c *ui.Context, standalone bool) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }

	// Top URL template bar + Start/Stop button on one clean row (matches APTV Scanner).
	ui.Column(c).FillWidth().Gap(6).Shrink(0).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Children(func() {
				in := lobeInput(c.Key("scan-tpl"), &a.scanTemplate, "http://ip:port/000000001000(0-9)/index.m3u8", a.scanRunning, a.scanErr != "")
				if in.Submitted() && !a.scanRunning {
					a.startScanTool()
				}
			})
			if a.scanRunning {
				if action.Button(c.Key("scan-cancel"), tr("停止扫描"), action.ButtonProps{
					Variant: action.Default,
				}).Clicked() {
					a.stopScanTool()
				}
			} else {
				if action.Button(c.Key("scan-start"), tr("开始扫描"), action.ButtonProps{
					Variant: action.Primary,
				}).Clicked() {
					a.startScanTool()
				}
			}
		})

		previewHint := tr("示例：http://192.168.1.1:8080/rtp/239.0.0.(1-254):5140 · 支持 (0-9)/(00-99)/(0-f)")
		if cnt, err := scan.CountCandidates(a.scanTemplate, defaultScanMaxCandidates); err == nil {
			previewHint = fmt.Sprintf(tr("将展开 %d 个候选地址（上限 %d）"), cnt, defaultScanMaxCandidates)
		}
		if a.scanErr != "" {
			ui.Text(c, a.scanErr).FontSize(11.5).TextColor(tk.Error)
		} else {
			ui.Text(c, previewHint).FontSize(11.5).TextColor(tk.TextDescription).SingleLine()
		}
	})

	// Collapsible Advanced Options disclosure (APTV 09-scan-advanced.png).
	ui.Column(c).FillWidth().Gap(8).Shrink(0).Children(func() {
		advBtn := ui.ButtonBase(c.Key("scan-adv-toggle")).Row().AlignItems(ui.Center).Gap(5).
			Padding(2, 4).Radius(tk.BorderRadiusXS).Cursor(ui.CursorPointer).Label(tr("高级选项"))
		advBtn.Children(func() {
			chev := lucide.ChevronRight()
			if a.scanAdvancedOpen {
				chev = lucide.ChevronDown()
			}
			ui.Icon(c, chev).FontSize(13).TextColor(tk.TextSecondary)
			ui.Text(c, tr("高级选项")).FontSize(12.5).FontWeight(500).TextColor(tk.TextSecondary)
		})
		if advBtn.Clicked() {
			a.scanAdvancedOpen = !a.scanAdvancedOpen
		}

		if a.scanAdvancedOpen {
			layout.Block(c, layout.BlockProps{
				Variant: layout.BlockOutlined,
			}).FillWidth().Radius(tk.BorderRadius).Padding(12, 14).Gap(10).Children(func() {
				ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Center).Children(func() {
					ui.Field(c.Key("f-scan-ua"), "User-Agent", func() {
						lobeInput(c.Key("scan-ua"), &a.scanCustomUA, tr("留空使用全局默认 User-Agent"), a.scanRunning, false)
					}).Grow(2)
					ui.Field(c.Key("f-scan-conc"), tr("并发数"), func() {
						lobeNumberInput(c.Key("scan-conc"), &a.scanConcurrency, 1, 99, 1, a.scanRunning)
					}).Shrink(0)
					ui.Field(c.Key("f-scan-to"), tr("超时（秒）"), func() {
						lobeNumberInput(c.Key("scan-to"), &a.scanTimeout, 1, 99, 1, a.scanRunning)
					}).Shrink(0)
				})
				enh := a.scanMode == 1
				cb := choice.Checkbox(c.Key("scan-enhanced-cb"), &enh, tr("增强模式（支持组播/RTSP 探测与分辨率/编码识别）"), choice.CheckboxProps{}).Disabled(a.scanRunning)
				if cb.Changed() && !a.scanRunning {
					if enh {
						a.scanMode = 1
					} else {
						a.scanMode = 0
					}
				}
			})
		}
	})

	// Multi-column results table (primary visible region).
	layout.Block(c, layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).FillWidth().Grow(1).MinHeight(140).Radius(tk.BorderRadiusLG).Clip().Children(func() {
		// Table header row.
		ui.Row(c).FillWidth().Padding(8, 12).Gap(8).AlignItems(ui.Center).Background(tk.FillQuaternary).Shrink(0).Children(func() {
			ui.Text(c, tr("序号")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Width(32).SingleLine().Shrink(0)
			ui.Text(c, tr("名称")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Width(96).SingleLine().Shrink(0)
			ui.Text(c, tr("编码")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Width(56).SingleLine().Shrink(0)
			ui.Text(c, tr("分辨率")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Width(76).SingleLine().Shrink(0)
			ui.Text(c, tr("帧率")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Width(46).SingleLine().Shrink(0)
			ui.Text(c, tr("延迟")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Width(56).SingleLine().Shrink(0)
			ui.Text(c, tr("地址")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Grow(1).MinWidth(0).SingleLine()
			ui.Box(c).Width(72).Shrink(0)
		})
		layout.Divider(c, layout.DividerProps{})

		if len(a.scanResults) == 0 {
			ui.Column(c).FillWidth().Grow(1).Center().Padding(24).Children(func() {
				msg := tr("输入包含区间表达式的地址并点击「开始扫描」")
				if a.scanRunning {
					msg = tr("正在探测候选地址...")
				} else if a.scanTotal > 0 {
					msg = tr("未发现可用频道")
				}
				ui.Text(c, msg).FontSize(13).TextColor(tk.TextDescription)
			})
		} else {
			layout.ScrollArea(c.Key("scan-results-scroll"), layout.ScrollAreaProps{}, func() {
				ui.Column(c).FillWidth().Children(func() {
					for i, r := range a.scanResults {
						if i > 0 {
							layout.Divider(c, layout.DividerProps{})
						}
						codec := "--"
						if r.Meta.Codec != "" {
							codec = strings.ToUpper(r.Meta.Codec)
						}
						res := "--"
						if r.Meta.DPI != "" {
							res = r.Meta.DPI
						} else if r.Meta.Width > 0 && r.Meta.Height > 0 {
							res = fmt.Sprintf("%dx%d", r.Meta.Width, r.Meta.Height)
						}
						fps := "--"
						if r.Meta.FPS > 0 {
							fps = fmt.Sprintf("%.0f", r.Meta.FPS)
						}
						lat := "--"
						if r.Meta.Latency > 0 {
							lat = fmt.Sprintf("%dms", r.Meta.Latency.Milliseconds())
						}
						ui.Row(c.Key(fmt.Sprintf("scan-hit-%d", r.Candidate.Index))).FillWidth().
							AlignItems(ui.Center).Gap(8).Padding(7, 12).Children(func() {
							ui.Text(c, fmt.Sprintf("%02d", i+1)).FontSize(12).Font("monospace").TextColor(tk.TextDescription).Width(32).SingleLine().Shrink(0)
							ui.Text(c, r.Candidate.Name).FontSize(12.5).FontWeight(500).TextColor(tk.Text).Width(96).SingleLine().Shrink(0)
							ui.Text(c, codec).FontSize(11.5).TextColor(tk.TextSecondary).Width(56).SingleLine().Shrink(0)
							ui.Box(c).Width(76).Shrink(0).Children(func() {
								if r.Meta.DPI != "" {
									lobeTag(c, r.Meta.DPI, display.TagInfo, display.TagFilled)
								} else {
									ui.Text(c, res).FontSize(11.5).TextColor(tk.TextSecondary).SingleLine()
								}
							})
							ui.Text(c, fps).FontSize(11.5).TextColor(tk.TextSecondary).Width(46).SingleLine().Shrink(0)
							ui.Text(c, lat).FontSize(11.5).TextColor(tk.TextSecondary).Width(56).SingleLine().Shrink(0)
							ui.Text(c, r.Candidate.URL).FontSize(11.5).TextColor(tk.TextDescription).Grow(1).MinWidth(0).SingleLine()
							if action.Button(c.Key(fmt.Sprintf("scan-play-%d", r.Candidate.Index)), tr("试播"), action.ButtonProps{
								Variant: action.Filled,
								Size:    theme.Small,
							}).Width(72).Shrink(0).Clicked() {
								ch := a.scanResultChannel(r)
								a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
							}
						})
					}
				})
			}).FillWidth().Grow(1)
		}
	})

	// Footer: progress + counters + Export + Add as Config (All / 1080P+ / 4K+).
	ui.Column(c).FillWidth().Gap(8).Shrink(0).Children(func() {
		if a.scanRunning || a.scanTotal > 0 {
			pct := float32(0)
			if a.scanTotal > 0 {
				pct = float32(a.scanCompleted) * 100 / float32(a.scanTotal)
			}
			status := feedback.ProgressActive
			if a.scanPhase == scan.PhaseCompleted {
				status = feedback.ProgressSuccess
			} else if a.scanPhase == scan.PhaseCancelled {
				status = feedback.ProgressNormal
			}
			failed := max(0, a.scanCompleted-a.scanFound)
			statusStr := fmt.Sprintf(tr("进度 %d / %d · 发现可用 %d 条 · 失败 %d"), a.scanCompleted, a.scanTotal, a.scanFound, failed)
			if a.scanPhase == scan.PhaseCompleted {
				statusStr += tr("（已完成）")
			} else if a.scanPhase == scan.PhaseCancelled {
				statusStr += tr("（已取消）")
			}
			feedback.Progress(c.Key("scan-progress"), pct, feedback.ProgressProps{
				Status:   status,
				Size:     theme.Small,
				Label:    statusStr,
				ShowInfo: true,
			})
		}

		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			if standalone && a.scanTotal == 0 {
				ui.Text(c, fmt.Sprintf(tr("成功: %d  失败: 0  共: 0"), len(a.scanResults))).FontSize(12).TextColor(tk.TextDescription)
			}
			ui.Spacer(c)
			if len(a.scanResults) > 0 && !a.scanRunning {
				saving := a.isScanSaving()
				if action.Button(c.Key("scan-export"), tr("导出 M3U"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Clicked() {
					a.exportScanResultsM3UAsync()
				}
				if len(scan.MinHeightFilter(a.scanResults, 1080)) > 0 {
					if action.Button(c.Key("scan-add-1080"), tr("仅 1080P+"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Disabled(saving).Clicked() {
						a.saveScanResultsAsConfig(1080, "1080P+")
					}
				}
				if len(scan.MinHeightFilter(a.scanResults, 2160)) > 0 {
					if action.Button(c.Key("scan-add-4k"), tr("仅 4K+"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Disabled(saving).Clicked() {
						a.saveScanResultsAsConfig(2160, "4K+")
					}
				}
				if action.Button(c.Key("scan-add-all"), tr("全部添加"), action.ButtonProps{
					Variant: action.Primary,
					Size:    theme.Small,
				}).Disabled(saving).Clicked() {
					a.saveScanResultsAsConfig(0, "全部")
				}
			}
		})
	})
}
