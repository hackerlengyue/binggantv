package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

// quickPlayWindowView renders the independent Quick Play window using Lobe MyGo components.
func (a *app) quickPlayWindowView() {
	a.mountWindowUI(windowQuick, a.mountQuick)()
}

// mountQuick builds the retained Quick Play window. Its window-local quick
// signals are projected from the canonical app fields while the window is
// visible. Each input writes its window signal first and commits to the model
// from its user-only change handler, so a projection can reset the form after
// programmatic fills (paste, fill-from-history) without fighting an edit.
func (a *app) mountQuick(w *windowSignals) {
	c := ui.Current()
	applyAPTVTheme(w, false)
	a.mountToastFor(w)
	q := a.mountQuickSignals(w)
	tr := trFunc(w)
	c.Root().Style(theme.Style(func(tk *theme.Tokens) s.Attr {
		return s.Background(tk.BgLayout)
	}))

	// confirm scopes the clear-history confirmation: 1 on the network tab, 2 on
	// the local tab, 0 when disarmed.
	confirm := ui.NewSignal(0)
	ui.Watch(q.tab.Get, func(tab, _ int) {
		a.quickPlayTab = tab
		if confirm.Peek() != tab+1 {
			confirm.Set(0)
		}
	})
	// A fresh Escape disarms the clear-history confirmation or closes the window.
	ui.Shortcut(0, ui.KeyEscape, func() {
		if ui.Current().ShortcutRepeated() {
			return
		}
		if confirm.Peek() != 0 {
			confirm.Set(0)
			return
		}
		a.closeQuickPlayWindow()
	})
	// Mod+Enter plays the typed address, Mod+1 / Mod+2 switch the playback tabs. The
	// shortcuts stay inert on the Local tab, which has no URL to submit.
	edits := &quickPlayFormEdits{}
	ui.Shortcut(ui.Cmd, ui.KeyEnter, func() {
		if q.tab.Peek() != 0 {
			return
		}
		a.submitQuickPlayForm(q, edits)
	})
	ui.Shortcut(ui.Cmd, ui.Key1, func() { q.tab.Set(0) })
	ui.Shortcut(ui.Cmd, ui.Key2, func() { q.tab.Set(1) })

	bar := func() ui.TitleBar { return w.titleBar.Get() }
	titlePad := func() s.Edges {
		tb := bar()
		dir := lobeLangDirection(string(w.appearance.resolvedLang.Get()))
		padL, padR := titleBarEdgeInsets(dir, tb, true)
		padL = max(max(padL, tb.Left)+8, 16)
		padR = max(max(padR, tb.Right)+8, 16)
		return s.Edges{Right: padR, Left: padL}
	}
	// didInitialURLFocus gates urlIn.AutoFocus() to the window's initial mount
	// on the Network tab, so switching tabs via keyboard (Local -> Left -> Right)
	// does not steal focus from the segmented tab selector.
	didInitialURLFocus := q.tab.Peek() != 0
	var rootEl ui.Element
	ui.Column().Key("qp-win-root").Ref(&rootEl).Style(
		s.Width(s.Fill),
		s.Height(s.Fill),
	).TabStop(false).FocusRing(false).Children(func() {
		ui.Row().Key("qp-win-titlebar").Style(
			s.Width(s.Fill),
			s.Height(func() float32 { return max(resolvedTitleBarHeight(bar()), 42) }),
			s.NoShrink(true),
			s.Align(s.Center),
			s.Gap(10),
			s.Padding(titlePad),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }),
		).DragWindow().Children(func() {
			ui.Text(tr("快速播放")).Style(
				s.FontSize(13.5),
				s.FontWeight(s.Semibold),
				s.SingleLine(true),
				s.Grow(1),
				s.MinWidth(0),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }),
			)
			action.Segmented(q.tab, []string{"网络播放", "本地播放"}, action.SegmentedProps{
				Variant: action.SegmentedFilled,
				Size:    theme.Small,
				LabelAt: func(i int) string {
					if i == 0 {
						return tr("网络播放")()
					}
					return tr("本地播放")()
				},
			}).Label(tr("快速播放模式")).Style(s.NoShrink(true))
		})
		layout.Divider(layout.DividerProps{}).Style(s.NoShrink(true))
		layout.ScrollArea(layout.ScrollAreaProps{}, func() {
			ui.Column().Style(s.Width(s.Fill), s.Padding(14, 20, 20, 20), s.Gap(12)).Children(func() {
				// The network tab is built once and stays mounted: its field labels
				// translate reactively, so a live locale change never unmounts an
				// input and never drops a typed draft or the keyboard focus.
				ui.Show(func() bool { return q.tab.Get() == 0 },
					func() { a.renderQuickPlayNetworkTab(w, q, confirm, edits, &rootEl, &didInitialURLFocus) },
					func() { a.renderQuickPlayLocalTab(w, q, confirm) },
				)
			})
		}).Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0))
	})
}

// mountQuickSignals allocates the Quick Play window's signal group and projects
// the canonical Quick Play state into it while the window is visible.
func (a *app) mountQuickSignals(w *windowSignals) *quickSignals {
	q := &w.quick
	if q.probeRev != nil {
		return q
	}
	q.tab = ui.NewSignal(a.quickPlayTab)
	q.url = ui.NewSignal(a.quickPlayURL)
	q.name = ui.NewSignal(a.quickPlayName)
	q.ua = ui.NewSignal(a.quickPlayUA)
	q.referer = ui.NewSignal(a.quickPlayReferer)
	q.headers = ui.NewSignal(a.quickPlayHeaders)
	q.httpProxy = ui.NewSignal(a.quickPlayHTTPProxy)
	q.socks5Proxy = ui.NewSignal(a.quickPlaySOCKS5Proxy)
	q.historyQuery = ui.NewSignal(a.quickPlayHistQuery)
	q.err = ui.NewSignal(a.quickPlayError)
	q.history = ui.NewSignalFunc(slices.Clone(a.quickPlayHistory), slices.Equal)
	q.localHistory = ui.NewSignalFunc(slices.Clone(a.localVideoHistory), slices.Equal)
	q.probeRev = ui.NewSignal[uint64](0)
	a.watchWindowUI(w, changeQuick|changeSettings|changeShortcuts, func() { a.projectQuickSignals(w) })
	return q
}

// projectQuickSignals copies the canonical Quick Play state into the window's
// signals and advances probeRev so bindings that read the shared link probe
// re-evaluate for the change that just committed it.
func (a *app) projectQuickSignals(w *windowSignals) {
	q := &w.quick
	q.tab.Set(a.quickPlayTab)
	q.url.Set(a.quickPlayURL)
	q.name.Set(a.quickPlayName)
	q.ua.Set(a.quickPlayUA)
	q.referer.Set(a.quickPlayReferer)
	q.headers.Set(a.quickPlayHeaders)
	q.httpProxy.Set(a.quickPlayHTTPProxy)
	q.socks5Proxy.Set(a.quickPlaySOCKS5Proxy)
	q.historyQuery.Set(a.quickPlayHistQuery)
	q.err.Set(a.quickPlayError)
	q.history.Set(slices.Clone(a.quickPlayHistory))
	q.localHistory.Set(slices.Clone(a.localVideoHistory))
	q.probeRev.Update(func(v uint64) uint64 { return v + 1 })
}

// cancelQuickPlayProbeOnEdit supersedes an in-flight link probe as soon as one
// of the routing/auth fields it was started with is edited: the probe would
// answer for the old proxy, header or agent, so it is cancelled and 立即播放
// becomes available again at once instead of staying disabled until the stale
// probe times out. The address field does the same through its own handler.
//
// The edit also drops the previous probe's verdict. quickPlayError carries the
// reason the last probe or play attempt failed, and it red-wraps the address
// field through `invalid`; leaving it set after the proxy, headers, UA or
// Referer changed would keep a verdict on screen that was never reached with
// the new routing, and keep the field red until the next submit (BUG-063).
// Clearing it needs no probe in flight: a stale banner outlives the probe that
// posted it.
func (a *app) cancelQuickPlayProbeOnEdit() {
	a.quickPlayError = ""
	if a.quickLinkProbeSnapshot().checking {
		a.nextQuickProbeSeq()
	}
	a.setQuickLinkProbe(modalLinkProbe{})
}

// commitQuickPlayForm writes every network-tab field back to the canonical
// model before a submit reads it.
func (a *app) commitQuickPlayForm(q *quickSignals) {
	a.quickPlayURL = q.url.Peek()
	a.quickPlayName = q.name.Peek()
	a.quickPlayUA = q.ua.Peek()
	a.quickPlayReferer = q.referer.Peek()
	a.quickPlayHeaders = q.headers.Peek()
	a.quickPlayHTTPProxy = q.httpProxy.Peek()
	a.quickPlaySOCKS5Proxy = q.socks5Proxy.Peek()
}

// quickPlayRecordRowID keys a rendered history row, falling back to the record's
// dedupe key for entries saved before IDs existed.
func quickPlayRecordRowID(rec quickPlayRecord) string {
	if rec.ID != "" {
		return rec.ID
	}
	return rec.dedupeKey()
}

// quickPlayFormEdits records which network-tab fields the user edited in this
// window. A field the user has not taken over still follows the canonical model,
// so a programmatic fill that lands there (from a captured stream, a saved record
// or a restored session) is adopted at the next submission even when no publish
// projected it into the form.
type quickPlayFormEdits struct {
	url, name, ua, referer, headers, httpProxy, socks5Proxy bool
}

// adoptQuickPlayProgrammaticFills copies the canonical Quick Play fields into
// the window's form signals for every field the user has not edited.
func (a *app) adoptQuickPlayProgrammaticFills(q *quickSignals, edits *quickPlayFormEdits) {
	if q == nil {
		return
	}
	if edits == nil {
		edits = &quickPlayFormEdits{}
	}
	for _, f := range []struct {
		edited bool
		dst    *ui.Signal[string]
		src    string
	}{
		{edits.url, q.url, a.quickPlayURL},
		{edits.name, q.name, a.quickPlayName},
		{edits.ua, q.ua, a.quickPlayUA},
		{edits.referer, q.referer, a.quickPlayReferer},
		{edits.headers, q.headers, a.quickPlayHeaders},
		{edits.httpProxy, q.httpProxy, a.quickPlayHTTPProxy},
		{edits.socks5Proxy, q.socks5Proxy, a.quickPlaySOCKS5Proxy},
	} {
		if !f.edited {
			f.dst.Set(f.src)
		}
	}
}

// submitQuickPlayForm adopts programmatic fills, commits the window's form to
// the canonical model, and starts playback.
func (a *app) submitQuickPlayForm(q *quickSignals, edits *quickPlayFormEdits) {
	a.adoptQuickPlayProgrammaticFills(q, edits)
	a.commitQuickPlayForm(q)
	a.submitQuickPlayNetwork()
	a.publishUI(changeQuick)
}

func (a *app) renderQuickPlayNetworkTab(w *windowSignals, q *quickSignals, confirm *ui.Signal[int], edits *quickPlayFormEdits, rootEl *ui.Element, didInitialURLFocus *bool) {
	c := ui.Current()
	tr := trFunc(w)
	trText := func(key string) string { return i18n.T(a.settings.language, key) }
	probe := func() modalLinkProbe {
		q.probeRev.Get()
		return a.quickLinkProbeView()
	}
	checking := func() bool { return probe().checking }
	bannerURL := func() string {
		q.probeRev.Get()
		return a.quickPlayPlaylistBannerURL()
	}
	invalidURL := func() bool { return q.err.Get() != "" }
	commitRouting := func(commit func()) {
		commit()
		a.cancelQuickPlayProbeOnEdit()
		a.publishUI(changeQuick)
	}
	submit := func() {
		a.submitQuickPlayForm(q, edits)
	}
	// ui.Field takes its label as a plain string, and rebuilding a field on a
	// live locale change would unmount its input, dropping any uncommitted
	// draft and the keyboard focus. Keep each field mounted and translate only
	// its label text, in ui.Field's visual style; LabelledBy keeps the label
	// naming and focusing its control.
	quickField := func(labelKey string, input func() ui.Element) ui.Element {
		var label ui.Element
		return ui.Column().Style(s.Gap(6), s.MinWidth(0)).Children(func() {
			label = ui.Text(tr(labelKey)).Style(s.FontWeight(s.Medium))
			ui.Column().Style(s.Gap(6)).Children(func() {
				input().LabelledBy(label)
			})
		})
	}

	layout.Block(layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).Key("qp-net-card").Style(
		s.Width(s.Fill),
		s.Padding(14, 16),
		s.Gap(10),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusLG) }),
	).Children(func() {
		ui.Column().Style(s.Gap(6), s.MinWidth(0)).Children(func() {
			label := ui.Text(tr("播放地址 *")).Style(s.FontWeight(s.Medium))
			ui.Column().Style(s.Gap(6)).Children(func() {
				var urlIn *ui.TextInputElement
				ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
					ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
						urlIn = lobeInput(q.url, tr("支持 http、rtp、rtsp、rtmp 等直播流地址"), staticBool(false), invalidURL)
					})
					urlIn.OnChange(func() {
						// Editing the address supersedes (and cancels) an in-flight
						// probe of the previous one.
						edits.url = true
						a.quickPlayURL = q.url.Peek()
						a.quickPlayError = ""
						a.nextQuickProbeSeq()
						a.setQuickLinkProbe(modalLinkProbe{})
						a.publishUI(changeQuick)
					})
					urlIn.OnSubmit(submit)
					// The address is what the window is for: it takes the focus on the
					// window's initial mount when opened on the Network tab, so typing
					// or Cmd+V lands in it without a click. Subsequent tab switches must
					// not call AutoFocus() again, or keyboard navigation on the segmented
					// tab selector loses focus as soon as it lands on Network Playback.
					if didInitialURLFocus != nil && !*didInitialURLFocus {
						*didInitialURLFocus = true
						urlIn.AutoFocus()
					}
					action.Button(tr("粘贴"), action.ButtonProps{
						Variant: action.Default,
					}).Key("qp-paste").OnClick(func() {
						if clip := strings.TrimSpace(c.Clipboard().Text()); clip != "" {
							a.nextQuickProbeSeq()
							a.setQuickLinkProbe(modalLinkProbe{})
							a.quickPlayURL = clip
							a.quickPlayError = ""
							a.publishUI(changeQuick)
							// The button filled the address: hand it back to the
							// field so Enter plays what was pasted instead of
							// pressing Paste again.
							urlIn.Focus()
						}
					})
				})
				urlIn.LabelledBy(label)
				// As ui.Field.Error does: the message shows below the control in
				// the danger color while there is one, and describes the input.
				errText := ui.Text(q.err).Style(s.FontSize(12), a9ErrorTextStyle()).
					Hidden(func() bool { return q.err.Get() == "" })
				urlIn.ErrorMessage(errText)
			})
		})

		ui.Show(checking, func() {
			ui.Text(tr("正在检测链接...")).Style(
				s.FontSize(11.5),
				s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
			)
		})

		// A playlist cannot be played as one channel: offer to import it as a subscription
		// config instead of letting the player fail on it.
		ui.Show(func() bool { return bannerURL() != "" }, func() {
			layout.Block(layout.BlockProps{
				Variant: layout.BlockFilled,
			}).Style(s.Width(s.Fill), s.Padding(8, 10)).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
					ui.Icon(lucide.ListVideo()).Style(
						s.FontSize(14),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
					)
					ui.Text(tr("该地址是订阅播放列表，请导入为配置后播放")).Style(
						s.FontSize(12),
						s.Grow(1),
						s.MinWidth(0),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
					)
					action.Button(tr("导入为订阅配置"), action.ButtonProps{
						Variant: action.Primary,
						Size:    theme.Small,
					}).Key("qp-import-playlist").OnClick(func() {
						a.importQuickPlayPlaylist(bannerURL())
						a.publishUI(changeQuick)
					})
				})
			})
		})

		quickField("频道名称", func() ui.Element {
			in := lobeInput(q.name, tr("频道名称（可选）"), staticBool(false), staticBool(false))
			in.OnChange(func() {
				edits.name = true
				// Commit the name like the routing fields: a later publish (an
				// edited header, UA or proxy, or a probe) projects the canonical
				// state back into the form, and must not drop what was typed.
				a.quickPlayName = q.name.Peek()
			})
			in.OnSubmit(submit)
			return in.Element
		})

		ui.Row().Style(s.Width(s.Fill), s.Gap(12)).Children(func() {
			quickField("User-Agent", func() ui.Element {
				in := lobeInput(q.ua, tr("Mozilla/5.0（可选）"), staticBool(false), staticBool(false))
				in.OnChange(func() {
					edits.ua = true
					commitRouting(func() { a.quickPlayUA = q.ua.Peek() })
				})
				in.OnSubmit(submit)
				return in.Element
			}).Style(s.Grow(1), s.MinWidth(0))
			quickField("Referer", func() ui.Element {
				in := lobeInput(q.referer, tr("https://example.com（可选）"), staticBool(false), staticBool(false))
				in.OnChange(func() {
					edits.referer = true
					commitRouting(func() { a.quickPlayReferer = q.referer.Peek() })
				})
				in.OnSubmit(submit)
				return in.Element
			}).Style(s.Grow(1), s.MinWidth(0))
		})

		quickField("HTTP 请求头", func() ui.Element {
			in := lobeTextArea(q.headers, tr("HTTP 请求头（可选，每行 Key: Value）"), 2, 4, staticBool(false), staticBool(false))
			in.OnChange(func() {
				edits.headers = true
				commitRouting(func() { a.quickPlayHeaders = q.headers.Peek() })
			})
			return in.Element
		})

		ui.Row().Style(s.Width(s.Fill), s.Gap(12)).Children(func() {
			quickField("HTTP 代理", func() ui.Element {
				in := lobeInput(q.httpProxy, tr("host:port（可选）"), staticBool(false), staticBool(false))
				in.OnChange(func() {
					edits.httpProxy = true
					commitRouting(func() { a.quickPlayHTTPProxy = q.httpProxy.Peek() })
				})
				in.OnSubmit(submit)
				return in.Element
			}).Style(s.Grow(1), s.MinWidth(0))
			quickField("SOCKS5 代理", func() ui.Element {
				in := lobeInput(q.socks5Proxy, tr("host:port（可选）"), staticBool(false), staticBool(false))
				in.OnChange(func() {
					edits.socks5Proxy = true
					commitRouting(func() { a.quickPlaySOCKS5Proxy = q.socks5Proxy.Peek() })
				})
				in.OnSubmit(submit)
				return in.Element
			}).Style(s.Grow(1), s.MinWidth(0))
		})

		ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8), s.Margin(2, 0, 0, 0)).Children(func() {
			playBtn := action.StyleButton(ui.ButtonBase().Key("qp-play"), staticStr(""), action.ButtonProps{
				Variant: action.Primary,
			}).Label(tr("立即播放")).Disabled(checking)
			playBtn.Children(func() {
				ui.Show(checking, func() {
					feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil).Style(s.AlignSelf(s.Center))
				}, func() {
					ui.Icon(lucide.Play()).Style(s.FontSize(13))
				})
				ui.Text(tr("立即播放")).Style(s.SingleLine(true))
			})
			playBtn.OnClick(submit)
		})
	})

	filtered := ui.NewMemoFunc(func() []quickPlayRecord {
		query := strings.TrimSpace(strings.ToLower(q.historyQuery.Get()))
		records := q.history.Get()
		if query == "" {
			return records
		}
		out := make([]quickPlayRecord, 0, len(records))
		for _, rec := range records {
			if strings.Contains(strings.ToLower(rec.Name), query) || strings.Contains(strings.ToLower(rec.URL), query) {
				out = append(out, rec)
			}
		}
		return out
	}, nil)

	clearHistory := func() {
		prev := a.quickPlayHistory
		a.quickPlayHistory = nil
		failure := trText("清空播放历史失败：")
		if err := a.saveQuickPlayHistory(failure); err != nil {
			a.quickPlayHistory = prev
			a.setNotice(failure+err.Error(), true)
		}
		a.publishUI(changeQuick)
	}

	ui.Column().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
		ui.Row().Style(s.Align(s.Center)).Children(func() {
			ui.Text(tr("播放历史")).Style(
				s.FontSize(13.5),
				s.FontWeight(s.Semibold),
				s.Grow(1),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }),
			)
			ui.Show(func() bool { return len(q.history.Get()) > 0 }, func() {
				a.renderQuickPlayClearButton(w, confirm, "qp-clear-hist", 1, clearHistory)
			})
		})
		ui.Column().Style(s.Width(s.Fill)).Children(func() {
			in := field.SearchBar(q.historyQuery, field.SearchBarProps{
				PlaceholderText: tr("搜索播放历史"),
				Variant:         field.InputOutlined,
				Size:            theme.Middle,
			})
			in.Label(tr("搜索播放历史"))
			in.OnChange(func() { a.quickPlayHistQuery = q.historyQuery.Peek() })
			in.OnShortcut(0, ui.KeyEscape, func() {
				if c.ShortcutRepeated() {
					return
				}
				if q.historyQuery.Peek() != "" {
					q.historyQuery.Set("")
					a.quickPlayHistQuery = ""
					return
				}
				rootEl.Focus()
			})
		})
	})

	ui.Show(func() bool { return len(filtered.Get()) == 0 }, func() {
		ui.Column().Style(s.Width(s.Fill), s.Padding(28, 12), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
			ui.Text(func() string {
				if len(q.history.Get()) > 0 {
					return tr("暂无匹配频道")()
				}
				return tr("暂无播放历史")()
			}).Style(s.FontSize(13), theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
		})
	}, func() {
		layout.Block(layout.BlockProps{
			Variant: layout.BlockOutlined,
		}).Style(
			s.Width(s.Fill),
			s.Overflow(s.Clip),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusLG) }),
		).Children(func() {
			ui.For(filtered, quickPlayRecordRowID, func(rec quickPlayRecord) {
				a.renderQuickPlayHistoryRow(w, rec, filtered)
			})
		})
	})
}

// quickPlayRowTextEls, when a test sets it, receives each network-tab history
// row's name and address text elements, so the test can read their Truncated
// state; production leaves it nil.
var quickPlayRowTextEls func(name string, nameEl, urlEl ui.Element)

// renderQuickPlayHistoryRow renders one network-tab history row, with a divider
// above every row but the first of the filtered list.
func (a *app) renderQuickPlayHistoryRow(w *windowSignals, rec quickPlayRecord, rows *ui.Memo[[]quickPlayRecord]) {
	tr := trFunc(w)
	rowID := quickPlayRecordRowID(rec)
	ui.Show(func() bool {
		list := rows.Get()
		return len(list) > 0 && quickPlayRecordRowID(list[0]) != rowID
	}, func() {
		layout.Divider(layout.DividerProps{})
	})
	ui.Row().Key("qp-hist-"+rowID).Style(
		s.Width(s.Fill),
		s.Padding(4, 14, 4, 8),
		s.Align(s.Center),
		s.Gap(8),
	).Children(func() {
		fill := func() {
			a.fillQuickPlayRecord(rec)
			a.publishUI(changeQuick)
		}
		quickPlayHistoryRowButton(rec.Name, fill, func() {
			nameText := ui.Text(rec.Name).Style(
				s.FontSize(13),
				s.FontWeight(s.Medium),
				s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
			)
			nameText.TooltipTruncated()
			urlText := ui.Text(redactDisplayURL(rec.URL)).Style(
				s.FontSize(11),
				s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
			)
			urlText.TooltipTruncated()
			if quickPlayRowTextEls != nil {
				quickPlayRowTextEls(rec.Name, nameText, urlText)
			}
		})
		action.Button(tr("填入"), action.ButtonProps{
			Variant: action.Default,
			Size:    theme.Small,
		}).Key("qp-hist-fill-" + rowID).OnClick(fill)
		action.Button(tr("播放"), action.ButtonProps{
			Variant: action.Filled,
			Size:    theme.Small,
		}).Key("qp-hist-play-" + rowID).OnClick(func() {
			a.submitQuickPlayRecord(rec)
			a.publishUI(changeQuick)
		})
		action.ActionIcon(lucide.X(), action.ActionIconProps{
			Variant:   action.ActionIconBorderless,
			Size:      theme.Small,
			TitleText: tr("删除记录"),
		}).Key("qp-hist-del-" + rowID).OnClick(func() {
			a.deleteQuickPlayRecord(rec)
			a.publishUI(changeQuick)
		})
	})
}

// quickPlayHistoryRowButton renders the name/address block of a history row as a
// filling button.
func quickPlayHistoryRowButton(label string, onClick, content func()) {
	row := ui.ButtonBase().Style(
		s.Direction(s.Vertical),
		s.Grow(1),
		s.Shrink(1),
		s.MinWidth(0),
		s.Align(s.Stretch),
		s.Padding(6),
		s.Gap(2),
		s.Cursor(s.CursorPointer),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.Radius(tk.BorderRadiusXS),
				s.Hover(s.Background(tk.FillQuaternary)),
				s.Pressed(s.Background(tk.FillSecondary)),
			)
		}),
	).Label(label)
	row.Children(content)
	row.OnClick(onClick)
}

func (a *app) renderQuickPlayClearButton(w *windowSignals, confirm *ui.Signal[int], key string, scope int, clear func()) {
	tr := trFunc(w)
	ui.Show(func() bool { return confirm.Get() == scope }, func() {
		action.Button(tr("取消"), action.ButtonProps{
			Variant: action.Text,
			Size:    theme.Small,
		}).Key(key + "-cancel").OnClick(func() { confirm.Set(0) })
		action.Button(tr("清空全部"), action.ButtonProps{
			Variant: action.Default,
			Size:    theme.Small,
		}).Key(key + "-confirm").Style(
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Error) }),
		).OnClick(func() {
			confirm.Set(0)
			clear()
		})
	}, func() {
		action.Button(tr("清空"), action.ButtonProps{
			Variant: action.Text,
			Size:    theme.Small,
		}).Key(key).OnClick(func() { confirm.Set(scope) })
	})
}

func (a *app) renderQuickPlayLocalTab(w *windowSignals, q *quickSignals, confirm *ui.Signal[int]) {
	c := ui.Current()
	tr := trFunc(w)
	trText := func(key string) string { return i18n.T(a.settings.language, key) }
	post := func(fn func()) { a.postWindowUI(w, c, fn) }

	// Prune once when the tab mounts: drops size labels for videos that left the
	// history from any call site. Delete / clear handlers evict their own paths
	// immediately.
	a.pruneLocalVideoSizeCache()

	layout.Block(layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).Key("qp-local-card").Style(
		s.Width(s.Fill),
		s.Padding(14, 16),
		s.Gap(10),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusLG) }),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
			ui.Column().Style(s.Grow(1), s.Gap(4)).Children(func() {
				ui.Text(tr("本地视频")).Style(
					s.FontSize(14),
					s.FontWeight(s.Semibold),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }),
				)
				ui.Text(tr("所选视频只记录在此设备，不会同步到其他设备。")).Style(
					s.FontSize(12),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
				)
			})
			chooseBtn := action.StyleButton(ui.ButtonBase().Key("qp-choose-video"), staticStr(""), action.ButtonProps{
				Variant: action.Primary,
			}).Label(tr("选择视频文件..."))
			chooseBtn.Children(func() {
				ui.Icon(lucide.FolderOpen()).Style(s.FontSize(14))
				ui.Text(tr("选择视频文件...")).Style(s.SingleLine(true))
			})
			chooseBtn.OnClick(a.pickLocalVideoFileAsync)
		})
	})

	clearLocal := func() {
		prev := a.localVideoHistory
		a.localVideoHistory = nil
		failure := trText("清空已添加视频失败：")
		if err := a.saveLocalVideoHistory(failure); err != nil {
			a.localVideoHistory = prev
			a.setNotice(failure+err.Error(), true)
		} else {
			cleared := make([]string, len(prev))
			for i, v := range prev {
				cleared[i] = v.Path
			}
			evictLocalVideoSizeCache(cleared...)
		}
		a.publishUI(changeQuick)
	}

	ui.Row().Style(s.Align(s.Center)).Children(func() {
		ui.Text(tr("已添加视频")).Style(
			s.FontSize(13.5),
			s.FontWeight(s.Semibold),
			s.Grow(1),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }),
		)
		ui.Show(func() bool { return len(q.localHistory.Get()) > 0 }, func() {
			a.renderQuickPlayClearButton(w, confirm, "qp-clear-local", 2, clearLocal)
		})
	})

	ui.Show(func() bool { return len(q.localHistory.Get()) == 0 }, func() {
		ui.Column().Style(s.Width(s.Fill), s.Padding(28, 12), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
			ui.Text(tr("暂无已添加视频")).Style(s.FontSize(13), theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
		})
	}, func() {
		layout.Block(layout.BlockProps{
			Variant: layout.BlockOutlined,
		}).Style(
			s.Width(s.Fill),
			s.Overflow(s.Clip),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusLG) }),
		).Children(func() {
			ui.For(q.localHistory, func(v localVideoRecord) string { return v.Path }, func(v localVideoRecord) {
				a.renderQuickPlayLocalRow(w, q, v, post)
			})
		})
	})
}

// renderQuickPlayLocalRow renders one local-video row: the size label follows
// the background stat through the window's probe revision, and play/remove
// capture the path rather than the row index.
func (a *app) renderQuickPlayLocalRow(w *windowSignals, q *quickSignals, v localVideoRecord, post func(func())) {
	tr := trFunc(w)
	path := v.Path
	sizeLabel := ui.NewMemo(func() string {
		q.probeRev.Get()
		return a.localVideoFileSizeLabel(path, post)
	})
	ui.Show(func() bool {
		list := q.localHistory.Get()
		return len(list) > 0 && list[0].Path != path
	}, func() {
		layout.Divider(layout.DividerProps{})
	})
	ui.Row().Key("qp-local-"+path).Style(
		s.Width(s.Fill),
		s.Padding(4, 14, 4, 8),
		s.Align(s.Center),
		s.Gap(8),
	).Children(func() {
		play := func() {
			a.playQuickLocalVideoPath(path)
			a.publishUI(changeQuick)
		}
		quickPlayHistoryRowButton(v.Name, play, func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(10)).Children(func() {
				ui.Icon(lucide.Film()).Style(
					s.FontSize(15),
					s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
				)
				ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
					nameText := ui.Text(v.Name).Style(
						s.FontSize(13),
						s.FontWeight(s.Medium),
						s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
					)
					nameText.TooltipTruncated()
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
						pathText := ui.Text(v.Path).Style(
							s.FontSize(11),
							s.SingleLine(true),
							s.Shrink(1),
							s.MinWidth(0),
							theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
						)
						pathText.TooltipTruncated()
						ui.Show(func() bool { return sizeLabel.Get() != "" }, func() {
							ui.Text("·").Style(
								s.FontSize(11),
								s.SingleLine(true),
								s.NoShrink(true),
								theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
							)
							ui.Text(sizeLabel).Style(
								s.FontSize(11),
								s.SingleLine(true),
								s.NoShrink(true),
								theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
							)
						})
					})
				})
			})
		})
		action.Button(tr("播放"), action.ButtonProps{
			Variant: action.Filled,
			Size:    theme.Small,
		}).Key("qp-local-play-" + path).OnClick(play)
		action.ActionIcon(lucide.X(), action.ActionIconProps{
			Variant:   action.ActionIconBorderless,
			Size:      theme.Small,
			TitleText: tr("移除视频"),
		}).Key("qp-local-del-" + path).OnClick(func() {
			a.deleteLocalVideoRecord(path)
			a.publishUI(changeQuick)
		})
	})
}

func (a *app) fillQuickPlayRecord(rec quickPlayRecord) {
	a.nextQuickProbeSeq()
	a.setQuickLinkProbe(modalLinkProbe{})
	a.quickPlayURL = rec.URL
	a.quickPlayName = rec.Name
	a.quickPlayUA = rec.UA
	a.quickPlayReferer = rec.Referer
	a.quickPlayHeaders = rec.Headers
	a.quickPlayHTTPProxy = rec.HTTPProxy
	a.quickPlaySOCKS5Proxy = rec.SOCKS5Proxy
	a.quickPlayError = ""
}

func (a *app) deleteQuickPlayRecord(target quickPlayRecord) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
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
	prev := a.quickPlayHistory
	a.quickPlayHistory = slices.Delete(slices.Clone(a.quickPlayHistory), idx, idx+1)
	failure := tr("删除播放历史失败：")
	if err := a.saveQuickPlayHistory(failure); err != nil {
		a.quickPlayHistory = prev
		a.setNotice(failure+err.Error(), true)
	}
}

func (a *app) playQuickRecord(rec quickPlayRecord) {
	// Any direct playback action supersedes an older pending link probe and
	// clears its checking banner so the old probe cannot replace this stream.
	a.nextQuickProbeSeq()
	a.setQuickLinkProbe(modalLinkProbe{})
	// History entries predate today's validation and the form fields can be
	// edited freely: never hand a malformed proxy or header line to playback.
	if msg := a.quickPlayRecordInputError(rec); msg != "" {
		a.quickPlayError = msg
		a.setNotice(msg, true)
		return
	}
	ch := model.Channel{
		model.KeyName:          rec.Name,
		model.KeyURL:           rec.URL,
		model.KeyGroupTitle:    i18n.T(a.settings.language, "快速播放"),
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

func (a *app) updateLocalVideoPlaybackPosition(localPath string, posSec float64) {
	cleanPath := normalizeLocalVideoPath(localPath)
	if cleanPath == "" {
		return
	}
	if posSec < 0 || math.IsNaN(posSec) || math.IsInf(posSec, 0) {
		posSec = 0
	}
	idx := slices.IndexFunc(a.localVideoHistory, func(v localVideoRecord) bool {
		return normalizeLocalVideoPath(v.Path) == cleanPath
	})
	if idx < 0 {
		return
	}
	prev := a.localVideoHistory[idx].LastPlaybackPosition
	if prev == posSec {
		return
	}
	a.localVideoHistory[idx].LastPlaybackPosition = posSec
	if err := a.saveLocalVideoHistory(""); err != nil {
		a.localVideoHistory[idx].LastPlaybackPosition = prev
	}
}

func (a *app) recordQuickPlayHistory(rec quickPlayRecord) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if rec.ID == "" {
		rec.ID = store.NewID("qp")
	}
	// Every play — including a replay from history — moves the entry to the
	// top as the most recent; keeping the stored timestamp misdated replays.
	rec.LastPlayedAt = time.Now()
	prev := a.quickPlayHistory
	dk := rec.dedupeKey()
	rec.Fingerprint = dk
	next := slices.DeleteFunc(slices.Clone(a.quickPlayHistory), func(existing quickPlayRecord) bool {
		return existing.dedupeKey() == dk
	})
	next = append([]quickPlayRecord{rec}, next...)
	if len(next) > maxQuickPlayHistory {
		next = next[:maxQuickPlayHistory]
	}
	a.quickPlayHistory = next
	failure := tr("保存播放历史失败：")
	if err := a.saveQuickPlayHistory(failure); err != nil {
		a.quickPlayHistory = prev
		a.setNotice(failure+err.Error(), true)
	}
	// The window's history list is a projection of this slice: a record made
	// without the form (a direct play or a replay of a row) reaches it through
	// this publish.
	a.publishUI(changeQuick)
}

type quickPlayHistoryWrite struct {
	key     string
	value   string
	failure string
	epoch   uint64
}

type quickPlayHistoryQueue struct {
	pending []*quickPlayHistoryWrite
	// A failed write stays current until its UI callback runs or a newer
	// snapshot of the same history replaces it.
	latest  map[string]*quickPlayHistoryWrite
	running bool
}

var (
	quickPlayHistoryMu     sync.Mutex
	quickPlayHistoryWrites = make(map[*app]*quickPlayHistoryQueue)
)

func (a *app) saveQuickPlayHistory(failure string) error {
	if a.store == nil || !a.hasDispatcher() {
		return a.saveHistorySynchronously(a.persistQuickPlayHistory)
	}
	return a.queueQuickPlayHistory(kvKeyQuickPlayHist, a.quickPlayHistory, failure)
}

func (a *app) saveLocalVideoHistory(failure string) error {
	if a.store == nil || !a.hasDispatcher() {
		return a.saveHistorySynchronously(a.persistLocalVideoHistory)
	}
	return a.queueQuickPlayHistory(kvKeyLocalVideoHist, a.localVideoHistory, failure)
}

func (a *app) saveHistorySynchronously(persist func() error) error {
	if a.store == nil {
		return nil
	}
	if a.isShuttingDown() {
		return errors.New(a.locText("应用正在退出"))
	}
	if !a.storeRestoreMu.TryRLock() {
		return errors.New(a.locText("正在导入..."))
	}
	defer a.storeRestoreMu.RUnlock()
	if !a.beginStoreWrite() {
		return errors.New(a.locText("应用正在退出"))
	}
	defer a.endStoreWrite()
	return persist()
}

// Snapshot on the UI thread. One worker per app serializes the writes, with
// at most one pending snapshot per key so newer actions supersede queued saves.
func (a *app) queueQuickPlayHistory(key string, history any, failure string) error {
	st := a.store
	epoch := a.storeEpoch.Load()
	data, err := json.Marshal(history)
	if err != nil {
		return err
	}
	if !a.beginStoreWrite() {
		return errors.New(i18n.T(a.settings.language, "应用正在退出"))
	}
	write := &quickPlayHistoryWrite{key: key, value: string(data), failure: failure, epoch: epoch}
	quickPlayHistoryMu.Lock()
	queue := quickPlayHistoryWrites[a]
	if queue == nil {
		queue = &quickPlayHistoryQueue{latest: make(map[string]*quickPlayHistoryWrite)}
		quickPlayHistoryWrites[a] = queue
	}
	idx := slices.IndexFunc(queue.pending, func(w *quickPlayHistoryWrite) bool { return w.key == key })
	if idx >= 0 {
		queue.pending = slices.Delete(queue.pending, idx, idx+1)
	}
	queue.pending = append(queue.pending, write)
	queue.latest[key] = write
	start := !queue.running
	queue.running = true
	quickPlayHistoryMu.Unlock()
	if idx >= 0 {
		a.endStoreWrite()
	}
	if start {
		go a.drainQuickPlayHistory(st, queue)
	}
	return nil
}

func (a *app) drainQuickPlayHistory(st *store.Store, queue *quickPlayHistoryQueue) {
	for {
		quickPlayHistoryMu.Lock()
		if len(queue.pending) == 0 {
			queue.running = false
			if len(queue.latest) == 0 {
				delete(quickPlayHistoryWrites, a)
			}
			quickPlayHistoryMu.Unlock()
			return
		}
		write := queue.pending[0]
		queue.pending[0] = nil
		queue.pending = queue.pending[1:]
		quickPlayHistoryMu.Unlock()

		reconcile := a.writeQuickPlayHistory(st, write)
		if reconcile == nil {
			a.finishQuickPlayHistoryWrite(queue, write)
		} else {
			a.dispatchUI(changeQuick, func() {
				if a.finishQuickPlayHistoryWrite(queue, write) && a.storeEpoch.Load() == write.epoch && !a.isShuttingDown() {
					reconcile()
				}
			})
		}
		a.endStoreWrite()
	}
}

func (a *app) finishQuickPlayHistoryWrite(queue *quickPlayHistoryQueue, write *quickPlayHistoryWrite) bool {
	quickPlayHistoryMu.Lock()
	defer quickPlayHistoryMu.Unlock()
	if queue.latest[write.key] != write {
		return false
	}
	delete(queue.latest, write.key)
	if !queue.running && len(queue.latest) == 0 {
		delete(quickPlayHistoryWrites, a)
	}
	return true
}

func (a *app) writeQuickPlayHistory(st *store.Store, write *quickPlayHistoryWrite) func() {
	a.storeRestoreMu.RLock()
	defer a.storeRestoreMu.RUnlock()
	if a.storeEpoch.Load() != write.epoch {
		return nil
	}
	err := st.SetSetting(write.key, write.value)
	if err == nil || a.isShuttingDown() {
		return nil
	}
	raw, _, readErr := st.GetSetting(write.key)
	if strings.TrimSpace(raw) == "" {
		raw = "null" // Missing and blank history settings both load as empty.
	}
	return func() {
		if readErr == nil {
			switch write.key {
			case kvKeyQuickPlayHist:
				var history []quickPlayRecord
				if json.Unmarshal([]byte(raw), &history) == nil {
					a.quickPlayHistory = history
				}
			case kvKeyLocalVideoHist:
				var history []localVideoRecord
				if json.Unmarshal([]byte(raw), &history) == nil {
					a.localVideoHistory = history
					a.pruneLocalVideoSizeCache()
				}
			}
		}
		if write.failure != "" {
			a.setNotice(write.failure+err.Error(), true)
		}
	}
}

// quickPlayPlaylistBannerURL returns the URL the import banner should offer,
// based only on a completed probe matching the current trimmed input. An .m3u
// path alone is no proof: HLS media and master playlists use the same
// extension and must play as one stream.
func (a *app) quickPlayPlaylistBannerURL() string {
	current := strings.TrimSpace(a.quickPlayURL)
	if current == "" {
		return ""
	}
	if probe := a.quickLinkProbeView(); probe.kind == source.SniffOutcomePlaylist && probe.url == current {
		return probe.url
	}
	return ""
}

// quickPlaySniffAsync runs the pre-play classification probe. Tests replace it
// to observe the routing decision without performing network I/O.
var quickPlaySniffAsync = func(a *app, raw string) { a.sniffQuickPlayURLAsync(raw) }

// quickPlayURLNeedsSniff reports whether the address alone cannot decide
// between one playable stream and an IPTV subscription list, so Quick Play must
// probe the response before handing it to the player.
//
//   - Extensionless HTTP(S) endpoints were always ambiguous.
//   - .m3u and .m3u8 are ambiguous too: an HLS media/master playlist is a single
//     stream (the sniffer recognizes #EXT-X-* directives), while IPTV providers
//     frequently serve multi-channel M3U lists under either extension.
//   - .txt lists stay a subscription format but are still classified by the
//     sniffer, which also recognizes a single stream URL in the file.
//   - Dynamic script endpoints (.php/.asp/...) select their output from query
//     parameters. Xtream's get.php serves a multi-channel M3U playlist, so the
//     path cannot be played blindly as one stream.
func quickPlayURLNeedsSniff(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return false
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case "", ".m3u", ".m3u8", ".txt", ".php", ".asp", ".aspx", ".cgi", ".jsp":
		return true
	}
	return false
}

func (a *app) submitQuickPlayNetwork() {
	if a.quickLinkProbeView().checking {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	raw := strings.TrimSpace(a.quickPlayURL)
	// APTV Ch. 14.2 QuickPlayInputError: an empty address and an unsupported protocol
	// are different user mistakes, so they get different guidance instead of one
	// generic "enter a valid URL" line.
	if raw == "" {
		a.quickPlayError = tr("请输入播放地址")
		return
	}
	if !m3u.IsSupportedStreamURL(raw) {
		a.quickPlayError = tr("不支持的播放地址协议") + localeColon(a.settings.language) + tr("请输入以 http、rtp、rtsp、rtmp 等开头的有效直播流地址")
		return
	}
	a.quickPlayError = ""
	rec := quickPlayRecord{
		URL:         raw,
		Headers:     strings.TrimSpace(a.quickPlayHeaders),
		HTTPProxy:   strings.TrimSpace(a.quickPlayHTTPProxy),
		SOCKS5Proxy: strings.TrimSpace(a.quickPlaySOCKS5Proxy),
	}
	if msg := a.quickPlayRecordInputError(rec); msg != "" {
		a.quickPlayError = msg
		return
	}
	// An address whose path cannot decide between a single stream and a
	// subscription must be classified before playing: an HLS .m3u/.m3u8 playlist
	// plays directly, an IPTV .m3u/.m3u8/.txt list raises the import banner, and a
	// dynamic endpoint such as Xtream's get.php is checked for a channel list
	// instead of being handed to the player as one stream.
	if quickPlayURLNeedsSniff(raw) {
		quickPlaySniffAsync(a, raw)
		return
	}
	a.playQuickPlayURL(raw)
}

// playQuickPlayURL records and starts one network address in the player.
func (a *app) playQuickPlayURL(raw string) {
	name := strings.TrimSpace(a.quickPlayName)
	if name == "" {
		name = i18n.T(a.settings.language, "快速播放")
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

func (a *app) nextQuickProbeSeq() uint64 {
	p := a.linkProbes()
	p.mu.Lock()
	p.quickSeq++
	seq := p.quickSeq
	p.mu.Unlock()
	// A newer submission, an edit or the window closing supersedes the old
	// probe: cancel its network request instead of letting it run to timeout.
	cancelQuickProbe(a)
	return seq
}

// quickProbeCancels holds the cancel func of each app's in-flight Quick Play
// link probe, keyed by the probe sequence that owns it.
var (
	quickProbeCancelMu sync.Mutex
	quickProbeCancels  = map[*app]quickProbeCancel{}
)

type quickProbeCancel struct {
	seq    uint64
	cancel context.CancelFunc
}

func cancelQuickProbe(a *app) {
	quickProbeCancelMu.Lock()
	entry, ok := quickProbeCancels[a]
	delete(quickProbeCancels, a)
	quickProbeCancelMu.Unlock()
	if ok && entry.cancel != nil {
		entry.cancel()
	}
}

func registerQuickProbe(a *app, seq uint64, cancel context.CancelFunc) {
	quickProbeCancelMu.Lock()
	prev, ok := quickProbeCancels[a]
	quickProbeCancels[a] = quickProbeCancel{seq: seq, cancel: cancel}
	quickProbeCancelMu.Unlock()
	if ok && prev.cancel != nil {
		prev.cancel()
	}
}

func releaseQuickProbe(a *app, seq uint64) {
	quickProbeCancelMu.Lock()
	if entry, ok := quickProbeCancels[a]; ok && entry.seq == seq {
		delete(quickProbeCancels, a)
	}
	quickProbeCancelMu.Unlock()
}

// quickPlayRecordInputError validates the optional fields of a Quick Play
// submission: every non-empty header line must be "Key: Value", and a
// configured HTTP or SOCKS5 proxy must parse. It returns the user-facing error
// or "".
func (a *app) quickPlayRecordInputError(rec quickPlayRecord) string {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if !validCustomHeaderLines(rec.Headers, false) {
		return tr("自定义请求头 (每行 Key: Value)")
	}
	if s5 := strings.TrimSpace(rec.SOCKS5Proxy); s5 != "" {
		if _, err := source.ParseProxyURL("SOCKS5", s5); err != nil {
			return tr("代理配置无效：") + err.Error()
		}
	}
	if hp := strings.TrimSpace(rec.HTTPProxy); hp != "" {
		if _, err := source.ParseProxyURL("HTTP", hp); err != nil {
			return tr("代理配置无效：") + err.Error()
		}
	}
	return ""
}

func (a *app) currentQuickProbeSeq() uint64 {
	p := a.linkProbes()
	p.mu.Lock()
	seq := p.quickSeq
	p.mu.Unlock()
	return seq
}

// quickPlayAutoSniffDeniedHosts are the well-known instance-metadata names. They resolve to a
// link-local address on the platform that defines them, so an automatic sniff must never reach one.
var quickPlayAutoSniffDeniedHosts = map[string]struct{}{
	"metadata":                   {},
	"metadata.google.internal":   {},
	"metadata.goog":              {},
	"metadata.azure.internal":    {},
	"instance-data":              {},
	"instance-data.ec2.internal": {},
}

// quickPlayMetadataAddrs are the metadata endpoints that are neither link-local nor unspecified:
// Alibaba Cloud answers on a carrier-grade-NAT address and AWS IMDS on an IPv6 ULA. An automatic
// sniff is a blind probe for instance credentials, so both are refused by literal value.
var quickPlayMetadataAddrs = []netip.Addr{
	netip.MustParseAddr("100.100.100.200"), // Alibaba Cloud metadata
	netip.MustParseAddr("fd00:ec2::254"),   // AWS IMDS over IPv6
}

// quickPlayAutoSniffAllowed reports whether Quick Play may probe raw on its own initiative.
// Automatic sniffing needs no user confirmation: the address is followed the moment it is pasted,
// so known metadata names and restricted IP literals are refused before creating a request.
func quickPlayAutoSniffAllowed(raw string) bool {
	if strings.ContainsRune(raw, '\\') {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return false
	}
	host := source.NormalizeMediaHost(u.Hostname())
	if host == "" {
		return false
	}
	if _, denied := quickPlayAutoSniffDeniedHosts[host]; denied {
		return false
	}
	return !quickPlayAutoSniffDeniedAddr(parseLogoIP(host))
}

// quickPlayAutoSniffDeniedAddr classifies a literal address that automatic sniffing must not touch.
// Loopback is deliberately allowed: a user who types their own machine's staging server expects it
// to work, and the metadata, link-local and multicast ranges below are the destinations an
// untrusted paste can turn into a blind probe.
func quickPlayAutoSniffDeniedAddr(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	if quickPlayDeniedProbeAddr(addr) {
		return true
	}
	if logoLocalNAT64.Contains(addr) {
		if addr == logoLocalNAT64.Addr() {
			return true
		}
		for _, inner := range logoLocalNAT64IPv4s(addr) {
			if quickPlayDeniedProbeAddr(inner) {
				return true
			}
		}
	}
	for _, inner := range unwrapLogoEmbeddedIPv4s(addr) {
		if quickPlayDeniedProbeAddr(inner) {
			return true
		}
	}
	return false
}

// quickPlayDeniedProbeAddr is the single destination test shared by a literal host and the IPv4
// address an IPv6 transition wrapper carries.
func quickPlayDeniedProbeAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	if addr.IsUnspecified() || addr.IsLinkLocalUnicast() || addr.IsMulticast() || teredoPrefix.Contains(addr) ||
		(addr.Is4() && addr.As4()[0] == 0) || addr == ipv4LimitedBroadcast {
		return true
	}
	for _, meta := range quickPlayMetadataAddrs {
		if addr == meta {
			return true
		}
	}
	return false
}

// sniffQuickPlayURLAsync classifies an extensionless address before playback: a playlist
// raises the import banner, a direct stream plays, and rejected content reports the
// submitQuickPlayRecord routes a saved Quick Play history entry through the
// same URL validation and subscription classifier as form submissions while
// preserving the record's saved UA, Referer, headers, and proxy settings.
func (a *app) submitQuickPlayRecord(rec quickPlayRecord) {
	if a.quickLinkProbeView().checking {
		return
	}
	raw := strings.TrimSpace(rec.URL)
	if raw == "" {
		return
	}
	rec.URL = raw
	if quickPlayURLNeedsSniff(raw) {
		if msg := a.quickPlayRecordInputError(rec); msg != "" {
			a.quickPlayError = msg
			a.setNotice(msg, true)
			return
		}
		// Load the saved record into the Quick Play form so quickLinkProbeView
		// and the "Import as subscription" banner stay bound to this URL/headers.
		a.fillQuickPlayRecord(rec)
		a.quickPlayError = ""
		a.sniffQuickPlayRecordAsync(rec, true)
		return
	}
	a.playQuickRecord(rec)
}

// sniffQuickPlayURLAsync classifies an ambiguous Quick Play URL from the form
// before playback: an IPTV playlist switches the banner to "Import as subscription"
// while a single stream plays directly. When no UI dispatcher is attached,
// classification runs synchronously instead of bypassing the sniffer.
func (a *app) sniffQuickPlayURLAsync(raw string) {
	name := strings.TrimSpace(a.quickPlayName)
	if name == "" {
		name = i18n.T(a.settings.language, "快速播放")
	}
	submittedRec := quickPlayRecord{
		ID:          store.NewID("qp"),
		Name:        name,
		URL:         raw,
		UA:          strings.TrimSpace(a.quickPlayUA),
		Referer:     strings.TrimSpace(a.quickPlayReferer),
		Headers:     strings.TrimSpace(a.quickPlayHeaders),
		HTTPProxy:   strings.TrimSpace(a.quickPlayHTTPProxy),
		SOCKS5Proxy: strings.TrimSpace(a.quickPlaySOCKS5Proxy),
	}
	a.sniffQuickPlayRecordAsync(submittedRec, true)
}

func (a *app) sniffQuickPlayRecordAsync(submittedRec quickPlayRecord, fromForm bool) {
	raw := strings.TrimSpace(submittedRec.URL)
	failurePrefix := i18n.T(a.settings.language, "链接检测失败：")
	if !quickPlayAutoSniffAllowed(raw) {
		// No request is issued: automatic sniffing follows the address without asking, so a
		// link-local, metadata or local-file destination is refused before the socket opens.
		a.quickPlayError = failurePrefix + i18n.T(a.settings.language, "不支持自动检测该地址")
		return
	}
	qGen := a.currentQuickWinGen()
	probeSeq := a.nextQuickProbeSeq()
	handoffSeq := a.playerExtra().externalHandoffSeq
	submittedRec.URL = raw
	if strings.TrimSpace(submittedRec.Name) == "" {
		submittedRec.Name = i18n.T(a.settings.language, "快速播放")
	}
	submittedRec.UA = strings.TrimSpace(submittedRec.UA)
	submittedRec.Referer = strings.TrimSpace(submittedRec.Referer)
	submittedRec.Headers = strings.TrimSpace(submittedRec.Headers)
	submittedRec.HTTPProxy = strings.TrimSpace(submittedRec.HTTPProxy)
	submittedRec.SOCKS5Proxy = strings.TrimSpace(submittedRec.SOCKS5Proxy)
	probeCh := model.Channel{
		model.KeyURL:           raw,
		model.KeyHTTPProxy:     submittedRec.HTTPProxy,
		model.KeySOCKS5Proxy:   submittedRec.SOCKS5Proxy,
		model.KeyHTTPUserAgent: submittedRec.UA,
		model.KeyHTTPReferrer:  submittedRec.Referer,
		model.KeyHTTPHeader:    submittedRec.Headers,
	}
	client, clientErr := a.httpClientForChannel(nil, probeCh)
	if clientErr != nil {
		a.setQuickLinkProbe(modalLinkProbe{})
		a.quickPlayError = failurePrefix + scrubModalErrorCredentials(clientErr.Error())
		return
	}
	// Snapshot the current playback intent instead of claiming one up front:
	// an extensionless URL that classifies as a playlist or fails probing must
	// not cancel an in-flight local-file open. A confirmed single stream claims
	// the new intent through playQuickRecord -> openPlayerChannelWithProvenance.
	intentGen := a.playbackIntentGen.Load()
	sniffer := a.playlistSnifferForChannelRequest(probeCh, raw, client)
	ctx, cancel := context.WithCancel(a.baseContext())
	registerQuickProbe(a, probeSeq, cancel)
	// Keep the import draft independent of the defaults used by this request.
	explicitHeaders := combineStandardHeaders(submittedRec.UA, submittedRec.Referer, submittedRec.Headers)
	ua, ref, probeHeaders := a.resolveChannelHeaders(nil, probeCh)
	probeHeaders["User-Agent"] = ua
	if ref != "" {
		probeHeaders["Referer"] = ref
	}
	a.setQuickLinkProbe(modalLinkProbe{checking: true, url: raw})

	applyVerdict := func(out source.SniffOutcome) {
		if a.currentQuickWinGen() != qGen || a.currentQuickProbeSeq() != probeSeq {
			// Window closed/cancelled or a newer Quick Play submission owns the UI.
			return
		}
		if fromForm && (strings.TrimSpace(a.quickPlayURL) != raw ||
			strings.TrimSpace(a.quickPlayHTTPProxy) != submittedRec.HTTPProxy ||
			strings.TrimSpace(a.quickPlaySOCKS5Proxy) != submittedRec.SOCKS5Proxy ||
			strings.TrimSpace(a.quickPlayUA) != submittedRec.UA ||
			strings.TrimSpace(a.quickPlayReferer) != submittedRec.Referer ||
			strings.TrimSpace(a.quickPlayHeaders) != submittedRec.Headers) {
			// Any routing/auth/URL field changed while probing: drop the stale probe.
			if p := a.quickLinkProbeSnapshot(); p.url == raw {
				a.setQuickLinkProbe(modalLinkProbe{})
			}
			return
		}
		switch out.Kind {
		case source.SniffOutcomePlaylist:
			a.quickPlayError = ""
			a.setQuickLinkProbe(modalLinkProbe{kind: out.Kind, detail: out.Detail, url: raw, headers: explicitHeaders,
				httpProxy: submittedRec.HTTPProxy, socks5Proxy: submittedRec.SOCKS5Proxy})
		case source.SniffOutcomeSingleStream:
			a.setQuickLinkProbe(modalLinkProbe{})
			a.quickPlayError = ""
			if a.playbackIntentGen.Load() != intentGen || a.playerExtra().externalHandoffSeq != handoffSeq {
				return // A newer request, such as a dropped video, owns playback.
			}
			a.playQuickRecord(submittedRec)
		default:
			a.setQuickLinkProbe(modalLinkProbe{})
			a.quickPlayError = failurePrefix + i18n.TranslateSniffDetail(a.settings.language, out.Detail)
		}
	}

	runProbe := func() source.SniffOutcome {
		defer releaseQuickProbe(a, probeSeq)
		defer cancel()
		out := sniffer.Sniff(ctx, raw, probeHeaders, "")
		if out.Kind == source.SniffOutcomeRejected {
			out = a.refineQuickPlayDASHOutcome(ctx, client, raw, probeHeaders, out)
		}
		return out
	}

	if !a.hasDispatcher() {
		applyVerdict(runProbe())
		return
	}
	go func() {
		out := runProbe()
		a.dispatchUI(changeQuick, func() {
			applyVerdict(out)
		})
	}()
}

// quickPlayDASHManifestLimit bounds the manifest confirmation read. An MPD
// manifest is a small XML document; 64 KiB is far beyond any real opening
// section while keeping one confirmation request cheap.
const quickPlayDASHManifestLimit = 64 << 10

// quickPlayDASHConfirmTimeout bounds a manifest confirmation request so a
// stalled script endpoint cannot keep the probe (and its "checking" banner)
// alive.
const quickPlayDASHConfirmTimeout = 10 * time.Second

// quickPlayDASHContentType reports whether ct names a DASH manifest. The
// parameter suffix and case are ignored, matching the sniffer's MIME handling.
func quickPlayDASHContentType(ct string) bool {
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	return strings.EqualFold(strings.TrimSpace(ct), "application/dash+xml")
}

// quickPlayLooksLikeDASHManifest reports whether body begins with an MPD
// document. XML declarations, comments and a DOCTYPE — including one with an
// internal subset — may precede the root element, and the root may carry a
// namespace prefix (<mpd:MPD>); only the local name decides. Only whitespace
// may otherwise precede the root: encoding/xml reports both raw text and a
// CDATA section as CharData, so a server warning in either form is rejected
// instead of being sent to DASH playback. The XML decoder validates the start
// element, so a truncated "<MPD" can never pass, and the name is compared
// case-sensitively because the DASH schema spells the root exactly "MPD".
func quickPlayLooksLikeDASHManifest(body []byte) bool {
	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))
	dec := xml.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			return t.Name.Local == "MPD"
		case xml.CharData:
			if len(bytes.TrimSpace(t)) != 0 {
				return false
			}
		}
	}
}

// refineQuickPlayDASHOutcome rescues a rejected probe when the endpoint really
// serves a DASH manifest. Script endpoints such as /manifest.php or Xtream's
// get.php select their output from query parameters, and a valid MPD is plain
// XML: the playlist sniffer classifies it as unknown content and Quick Play
// would refuse a stream the player can play. A manifest MIME type settles it
// without another request; otherwise one bounded request inspects the payload.
// Only a 2xx rejection can be a served manifest, so terminal HTTP errors keep
// their original verdict.
func (a *app) refineQuickPlayDASHOutcome(ctx context.Context, client *http.Client, raw string, headers map[string]string, out source.SniffOutcome) source.SniffOutcome {
	if out.Kind != source.SniffOutcomeRejected || out.StatusCode < 200 || out.StatusCode >= 300 {
		return out
	}
	dash := source.SniffOutcome{
		Kind:        source.SniffOutcomeSingleStream,
		Cacheable:   out.Cacheable,
		ContentType: out.ContentType,
		StatusCode:  out.StatusCode,
		Detail:      "DASH 清单",
	}
	if quickPlayDASHContentType(out.ContentType) {
		return dash
	}
	if !quickPlayDASHManifestPayload(ctx, client, raw, headers) {
		return out
	}
	return dash
}

// errQuickPlayRestrictedRedirect signals that a Quick Play probe redirect tried
// to reach a restricted or non-HTTP destination.
var errQuickPlayRestrictedRedirect = errors.New("quick play redirect to restricted destination")

// quickPlayGuardedSourceClient wraps base with the same-origin credential strip,
// destination redirect checks, and (for public entry hosts) post-DNS restricted
// dial guard used by source fetches.
func quickPlayGuardedSourceClient(base *http.Client, entryURL *url.URL) (*http.Client, func()) {
	client := source.SameOriginClient(base)
	cleanup := func() {}
	entryHost := ""
	if entryURL != nil {
		entryHost = entryURL.Hostname()
	}
	initialRestricted := entryHost == "" || source.IsRestrictedMediaHost(entryHost)
	redirectDenied := func(next *http.Request) bool {
		if next == nil || next.URL == nil || next.URL.Opaque != "" {
			return true
		}
		scheme := strings.ToLower(strings.TrimSpace(next.URL.Scheme))
		if scheme != "http" && scheme != "https" {
			return true
		}
		host := next.URL.Hostname()
		if source.NormalizeMediaHost(host) == "" {
			return true
		}
		if !initialRestricted {
			return source.IsRestrictedMediaHost(host)
		}
		return !quickPlayAutoSniffAllowed(next.URL.String())
	}
	prevCheck := client.CheckRedirect
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if redirectDenied(next) {
			return errQuickPlayRestrictedRedirect
		}
		if prevCheck != nil {
			if err := prevCheck(next, via); err != nil {
				return err
			}
		}
		if redirectDenied(next) {
			return errQuickPlayRestrictedRedirect
		}
		return nil
	}
	if !initialRestricted && !source.IsRestrictedDialGuarded(client) {
		client = source.WithRestrictedDialGuard(client)
		if source.IsRestrictedDialGuarded(client) {
			cleanup = client.CloseIdleConnections
		}
	}
	return client, cleanup
}

// quickPlayDASHManifestPayload performs the bounded confirmation request for a
// manifest served under a generic XML or binary MIME type.
func quickPlayDASHManifestPayload(ctx context.Context, client *http.Client, raw string, headers map[string]string) bool {
	if !quickPlayAutoSniffAllowed(raw) {
		return false
	}
	if client == nil {
		client = http.DefaultClient
	}
	reqCtx, cancel := context.WithTimeout(ctx, quickPlayDASHConfirmTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, raw, nil)
	if err != nil {
		return false
	}
	guardedClient, cleanup := quickPlayGuardedSourceClient(client, req.URL)
	defer cleanup()
	source.ApplyHeaders(req, headers, "")
	req.Header.Set("Accept", "application/dash+xml, application/xml;q=0.9, text/xml;q=0.8, */*;q=0.1")
	resp, err := guardedClient.Do(req)
	if err != nil || resp == nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	if quickPlayDASHContentType(resp.Header.Get("Content-Type")) {
		return true
	}
	if err := netx.DecodeGzipResponse(resp); err != nil {
		return false
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, quickPlayDASHManifestLimit))
	return quickPlayLooksLikeDASHManifest(body)
}

// quickPlayProxyChoice maps the effective probe route to a subscription proxy ID.
func (a *app) quickPlayProxyChoice(httpProxy, socks5Proxy string) (string, bool) {
	kind, addr := "HTTP", strings.TrimSpace(httpProxy)
	if s := strings.TrimSpace(socks5Proxy); s != "" {
		kind, addr = "SOCKS5", s
	}
	if addr == "" {
		return "", true
	}
	endpoint, err := source.ParseProxyURL(kind, addr)
	if err != nil {
		return "", false
	}
	key := quickPlayProxyEndpoint(endpoint)
	for _, p := range a.userProxies {
		named, err := source.ParseProxyURL(p.Type, p.URLString())
		if err == nil && p.ID != "" && quickPlayProxyEndpoint(named) == key {
			return p.ID, true
		}
	}
	return "", false
}

func quickPlayProxyEndpoint(u *url.URL) string {
	endpoint := *u
	endpoint.Path = ""
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.String()
	} else {
		host = strings.ToLower(host)
	}
	port := u.Port()
	switch endpoint.Scheme {
	case "http":
		if port == "" {
			port = "80"
		}
	case "https":
		if port == "" {
			port = "443"
		}
	case "socks5h":
		endpoint.Scheme = "socks5"
	}
	endpoint.Host = net.JoinHostPort(host, port)
	return endpoint.String()
}

// importQuickPlayPlaylist opens the Add Subscription form prefilled with the address Quick
// Play recognized as a playlist.
func (a *app) importQuickPlayPlaylist(rawURL string) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return
	}
	if a.focusExistingConfigForm() {
		return
	}
	probe := a.quickLinkProbeSnapshot()
	httpProxy, socks5Proxy := a.quickPlayHTTPProxy, a.quickPlaySOCKS5Proxy
	if probe.url == rawURL && probe.kind == source.SniffOutcomePlaylist {
		httpProxy, socks5Proxy = probe.httpProxy, probe.socks5Proxy
	}
	proxyID, ok := a.quickPlayProxyChoice(httpProxy, socks5Proxy)
	if !ok {
		a.quickPlayError = a.locText("请先在设置中添加与快速播放相同的代理，再导入订阅。")
		return
	}
	headers := probe.headers
	if probe.url != rawURL || headers == nil {
		if !validCustomHeaderLines(a.quickPlayHeaders, false) {
			a.quickPlayError = a.locText("自定义请求头 (每行 Key: Value)")
			return
		}
		headers = combineStandardHeaders(a.quickPlayUA, a.quickPlayReferer, a.quickPlayHeaders)
	}
	a.openAddConfigModal(0)
	a.formProxyChoice = proxyID
	a.formURL = rawURL
	a.formUA, a.formReferer, a.formHeaders = splitStandardHeaders(headers)
	a.formFetchWithHeaders = len(headers) != 0
	a.formAdvancedOpen = a.formAdvancedOpen || a.formFetchWithHeaders || proxyID != ""
	a.quickPlayError = ""
	if strings.TrimSpace(a.formTitle) == "" {
		if det := source.DetectURL(rawURL); det.Title != "" {
			a.formTitle = det.Title
		}
	}
	// The config form was filled programmatically: advance its revision and
	// publish so the prefilled URL, UA, headers, proxy and advanced state show
	// at once instead of only after the next unrelated publish.
	a.bumpConfigFormRev()
	a.publishUI(changeModal)
}

// playQuickLocalVideoPath plays the history entry for path, or does nothing
// when it has left the list since the row was built.
func (a *app) playQuickLocalVideoPath(path string) {
	idx := slices.IndexFunc(a.localVideoHistory, func(v localVideoRecord) bool { return v.Path == path })
	if idx < 0 {
		return
	}
	a.playQuickLocalVideo(idx)
}

func (a *app) playQuickLocalVideo(index int) {
	if index < 0 || index >= len(a.localVideoHistory) {
		return
	}
	a.nextQuickProbeSeq()
	a.setQuickLinkProbe(modalLinkProbe{})
	group := i18n.T(a.settings.language, "本地视频")
	playlist := make([]model.Channel, len(a.localVideoHistory))
	for i, item := range a.localVideoHistory {
		ch := model.Channel{
			model.KeyName:       item.Name,
			model.KeyURL:        filePathToURL(item.Path),
			model.KeyGroupTitle: group,
		}
		ch.EnsureKey()
		playlist[i] = ch
	}
	a.openTrustedLocalVideo(playlist[index], playlist, index)
}

func (a *app) deleteLocalVideoRecord(path string) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	idx := slices.IndexFunc(a.localVideoHistory, func(v localVideoRecord) bool {
		return v.Path == path
	})
	if idx < 0 {
		return
	}
	prev := a.localVideoHistory
	a.localVideoHistory = slices.Delete(slices.Clone(a.localVideoHistory), idx, idx+1)
	failure := tr("移除视频失败：")
	if err := a.saveLocalVideoHistory(failure); err != nil {
		a.localVideoHistory = prev
		a.setNotice(failure+err.Error(), true)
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
	inflight bool // a background stat is running
	// probeGen identifies the probe that owns an in-flight entry. A probe publishes its
	// result only while the entry still carries the generation it started with, so a slow
	// probe for a path that was removed and re-added can never overwrite the newer result.
	probeGen uint64
}

var (
	localVideoSizeMu       sync.Mutex
	localVideoSizeCache    = map[string]localVideoSizeEntry{}
	localVideoSizeProbeSeq uint64
)

// storeLocalVideoSizeLocked adds a resolved entry while keeping the cache
// bounded: expired entries are dropped first, then arbitrary non-in-flight
// ones once the hard cap is still exceeded.
func storeLocalVideoSizeLocked(p, label string, now time.Time, probeGen uint64) {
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
	localVideoSizeCache[p] = localVideoSizeEntry{label: label, resolved: now, probeGen: probeGen}
}

// publishLocalVideoSizeLocked stores a finished probe's label only while the entry still
// belongs to that probe. A path removed while its probe ran (the entry is gone, or a newer
// probe for the re-added path replaced it) is left alone.
func publishLocalVideoSizeLocked(p, label string, now time.Time, probeGen uint64) bool {
	e, ok := localVideoSizeCache[p]
	if !ok || !e.inflight || e.probeGen != probeGen {
		return false
	}
	storeLocalVideoSizeLocked(p, label, now, probeGen)
	return true
}

// evictLocalVideoSizeCache drops cached size labels for the given paths so a
// removed or re-added video is re-probed instead of showing a stale label.
func evictLocalVideoSizeCache(paths ...string) {
	localVideoSizeMu.Lock()
	defer localVideoSizeMu.Unlock()
	for _, p := range paths {
		delete(localVideoSizeCache, p)
	}
}

// pruneLocalVideoSizeCache drops entries for paths that left the local video
// history. An in-flight probe loses ownership when its entry is removed.
func (a *app) pruneLocalVideoSizeCache() {
	localVideoSizeMu.Lock()
	defer localVideoSizeMu.Unlock()
	if len(localVideoSizeCache) == 0 {
		return
	}
	for k := range localVideoSizeCache {
		if !slices.ContainsFunc(a.localVideoHistory, func(v localVideoRecord) bool { return v.Path == k }) {
			delete(localVideoSizeCache, k)
		}
	}
}

// localVideoFileSizeLabel returns the memoized human-readable size label for a
// local video path, or "" while its background probe is pending. Render passes
// never stat the file: a cold or expired entry schedules exactly one goroutine
// probe and the finished probe repaints via a.dispatch. Local files and network
// shares are treated the same way — even a mounted share can take seconds to
// answer, so no render frame may wait on it.
func (a *app) localVideoFileSizeLabel(path string, post func(func())) string {
	if path == "" {
		return ""
	}
	return a.videoFileSizeLabelAsync(path, time.Now(), post)
}

// videoFileSizeLabelAsync never stats synchronously: a cache miss (or an
// expired entry) schedules exactly one background probe, keeps any stale
// label visible in the meantime, and publishes changeQuick once resolved, on
// the owning window's main loop when post is given.
func (a *app) videoFileSizeLabelAsync(p string, now time.Time, post func(func())) string {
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
	// entry in-flight, with a new probe generation, so rebuilds never spawn a
	// second probe and a result from an older probe can be recognised as stale.
	statFn := localVideoStatFn
	localVideoSizeProbeSeq++
	myGen := localVideoSizeProbeSeq
	localVideoSizeCache[p] = localVideoSizeEntry{label: e.label, inflight: true, probeGen: myGen}
	localVideoSizeMu.Unlock()
	go func() {
		label := ""
		if fi, err := statFn(p); err == nil && !fi.IsDir() {
			label = formatQuickPlayFileSize(fi.Size())
		}
		resolved := time.Now()
		localVideoSizeMu.Lock()
		published := publishLocalVideoSizeLocked(p, label, resolved, myGen)
		localVideoSizeMu.Unlock()
		if published {
			// Only the Quick Play window shows size labels: republish just its quick
			// state, from the window's main loop while it is still alive.
			if post != nil {
				post(func() { a.publishUI(changeQuick) })
			} else {
				a.dispatchUI(changeQuick, func() {})
			}
		}
	}()
	// e.label is the stale label while refreshing, "" on a true miss.
	return e.label
}
