package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"weak"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
	"binggantv/internal/source"
	"binggantv/internal/updater"
)

const (
	// updateCheckCooldown is the anti-spam window after a completed manual check.
	updateCheckCooldown = 10 * time.Second
	// autoUpdateCheckInterval limits automatic startup checks to once per 24h.
	autoUpdateCheckInterval = 24 * time.Hour
	// lastUpdateCheckSettingKey is a device-local kv_settings key (not backed up).
	lastUpdateCheckSettingKey = "last_update_check_v1"
)

// startupUpdateCheckDelay is the wait after WhenReady before running the
// optional startup update check. Tests may override it.
var startupUpdateCheckDelay = 8 * time.Second

// updateCheckExtraState separates app-lifetime automatic startup checks from
// Settings-window-owned manual checks so closing Settings never aborts an
// in-flight startup check, while preserving result ordering across both tracks.
type updateCheckExtraState struct {
	manualBusy   bool
	autoBusy     bool
	autoGen      uint64
	autoSeq      uint64
	autoCancel   context.CancelFunc
	resultSeq    uint64
	publishedSeq uint64
	// lastErr keeps the structured manual-check failure so the status row can
	// re-translate it when the UI language changes instead of freezing the
	// language that happened to be active when the check failed.
	lastErr error
}

var (
	updateCheckExtraMu    sync.Mutex
	updateCheckExtraByApp = make(map[weak.Pointer[app]]*updateCheckExtraState)
)

func (a *app) updateCheckExtra() *updateCheckExtraState {
	if a == nil {
		return &updateCheckExtraState{}
	}
	wp := weak.Make(a)
	updateCheckExtraMu.Lock()
	defer updateCheckExtraMu.Unlock()
	st := updateCheckExtraByApp[wp]
	if st == nil {
		st = &updateCheckExtraState{}
		updateCheckExtraByApp[wp] = st
		runtime.AddCleanup(a, func(key weak.Pointer[app]) {
			updateCheckExtraMu.Lock()
			delete(updateCheckExtraByApp, key)
			updateCheckExtraMu.Unlock()
		}, wp)
	}
	return st
}

func (a *app) clearUpdateCheckExtra() {
	if a == nil {
		return
	}
	wp := weak.Make(a)
	updateCheckExtraMu.Lock()
	delete(updateCheckExtraByApp, wp)
	updateCheckExtraMu.Unlock()
}

func (a *app) syncUpdateCheckBusy(st *updateCheckExtraState) {
	if a == nil || st == nil {
		return
	}
	prev := a.updateCheckBusy
	a.updateCheckBusy = st.manualBusy || st.autoBusy
	if a.updateCheckBusy != prev {
		a.publishUI(changeSettings)
	}
}

// cancelSettingsUpdateCheck retires any Settings-window-owned manual update
// check and resets the manual cooldown so reopening Settings allows an
// immediate retry. App-lifetime automatic startup checks continue undisturbed.
func (a *app) cancelSettingsUpdateCheck() {
	if a == nil {
		return
	}
	st := a.updateCheckExtra()
	a.updateCheckGen++
	if a.updateCheckCancel != nil {
		a.updateCheckCancel()
		a.updateCheckCancel = nil
	}
	st.manualBusy = false
	a.updateCheckLastAt = time.Time{}
	a.syncUpdateCheckBusy(st)
}

// cancelStartupUpdateCheck cancels any pending startup timer and any in-flight
// automatic startup update check.
func (a *app) cancelStartupUpdateCheck() {
	if a == nil {
		return
	}
	st := a.updateCheckExtra()
	st.autoGen++
	if st.autoCancel != nil {
		st.autoCancel()
		st.autoCancel = nil
	}
	st.autoBusy = false
	st.autoSeq = 0
	if a.startupUpdateTimer != nil {
		a.startupUpdateTimer.Stop()
		a.startupUpdateTimer = nil
	}
	a.syncUpdateCheckBusy(st)
}

// cancelUpdateCheck retires the Settings-owned manual check (if any) and resets
// the manual cooldown. During app shutdown it also cancels any pending or
// in-flight automatic startup check.
func (a *app) cancelUpdateCheck() {
	if a == nil {
		return
	}
	a.cancelSettingsUpdateCheck()
	if a.isShuttingDown() {
		a.cancelStartupUpdateCheck()
		a.clearUpdateCheckExtra()
	}
}

// scheduleStartupUpdateCheck schedules a single delayed startup check (8s after
// WhenReady) when the user enabled "启动时自动检查更新".
func (a *app) scheduleStartupUpdateCheck() {
	if a == nil || !a.settings.checkUpdatesOnLaunch || a.startupUpdateCheckScheduled || !a.hasDispatcher() || a.isShuttingDown() {
		return
	}
	a.startupUpdateCheckScheduled = true
	a.startupUpdateTimer = time.AfterFunc(startupUpdateCheckDelay, func() {
		a.dispatch(func() {
			a.startupUpdateTimer = nil
			a.maybeStartStartupUpdateCheck(time.Now())
		})
	})
}

// maybeStartStartupUpdateCheck starts an automatic update check if enabled and
// at least 24 hours have elapsed since last_update_check_v1.
func (a *app) maybeStartStartupUpdateCheck(now time.Time) bool {
	if a == nil || a.isShuttingDown() || !a.settings.checkUpdatesOnLaunch || a.updateCheckExtra().autoBusy {
		return false
	}
	if a.store != nil {
		if raw, ok, err := a.store.GetSetting(lastUpdateCheckSettingKey); err == nil && ok {
			if ts, ok := parseLastUpdateCheckTime(raw); ok {
				if elapsed := now.Sub(ts); elapsed >= 0 && elapsed < autoUpdateCheckInterval {
					return false
				}
			}
		}
	}
	return a.startUpdateCheckInternal(true)
}

func parseLastUpdateCheckTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if unixSec, err := strconv.ParseInt(raw, 10, 64); err == nil && unixSec > 0 {
		return time.Unix(unixSec, 0).UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// startUpdateCheck runs one manual read-only GitHub Releases check. All values
// read from Settings are captured on the UI thread; the worker only touches the
// checker and its own context.
func (a *app) startUpdateCheck() {
	_ = a.startUpdateCheckInternal(false)
}

func (a *app) startUpdateCheckInternal(isAuto bool) bool {
	if a == nil || a.isShuttingDown() {
		return false
	}
	state := a.updateCheckExtra()
	if isAuto {
		if state.autoBusy {
			return false
		}
	} else {
		if state.manualBusy {
			return false
		}
		now := time.Now()
		if !a.updateCheckLastAt.IsZero() && now.Sub(a.updateCheckLastAt) < updateCheckCooldown {
			a.setInfoNoticeNowFor(winScopeSettings, a.locText("检查更新过于频繁，请稍后重试"))
			return false
		}
	}

	current := settingsAppVersion()
	proxyCfg := a.currentProxyConfig()
	endpoint := strings.TrimSpace(a.updateCheckEndpoint)
	st := a.store

	state.resultSeq++
	seq := state.resultSeq
	ctx, cancel := context.WithCancel(a.baseContext())
	var gen uint64
	if isAuto {
		state.autoGen++
		gen = state.autoGen
		state.autoSeq = seq
		state.autoCancel = cancel
		state.autoBusy = true
	} else {
		a.updateCheckGen++
		gen = a.updateCheckGen
		a.updateCheckCancel = cancel
		state.manualBusy = true
	}
	a.syncUpdateCheckBusy(state)

	go func() {
		defer cancel()
		client, err := source.NewHTTPClient(10*time.Second, proxyCfg)
		var result *updater.Result
		if err == nil {
			defer client.CloseIdleConnections()
			checker := updater.New(client, current)
			if endpoint != "" {
				err = checker.SetLoopbackTestEndpoint(endpoint)
			}
			if err == nil {
				result, err = checker.Check(ctx)
			}
		}
		if err == nil && ctx.Err() == nil && !a.isShuttingDown() && st != nil && a.beginStoreWrite() {
			// Persist device-local timestamp outside the UI thread; ignored on error.
			a.storeRestoreMu.RLock()
			_ = st.SaveDeviceLocalSetting(lastUpdateCheckSettingKey, strconv.FormatInt(time.Now().UTC().Unix(), 10))
			a.storeRestoreMu.RUnlock()
			a.endStoreWrite()
		}
		a.dispatchUI(changeSettings, func() {
			if a.isShuttingDown() {
				return
			}
			cur := a.updateCheckExtra()
			if isAuto {
				if gen != cur.autoGen {
					return
				}
				cur.autoBusy = false
				cur.autoSeq = 0
				cur.autoCancel = nil
				a.syncUpdateCheckBusy(cur)
				if err != nil {
					return
				}
				if seq < cur.publishedSeq {
					return
				}
				cur.publishedSeq = seq
				cur.lastErr = nil
				a.updateCheckErr = ""
				a.updateCheckResult = result
				return
			}
			if gen != a.updateCheckGen {
				return
			}
			cur.manualBusy = false
			a.updateCheckCancel = nil
			if err != nil {
				// Clear cooldown on error so the Retry button works immediately.
				a.updateCheckLastAt = time.Time{}
				if seq >= cur.publishedSeq {
					cur.publishedSeq = seq
					cur.lastErr = err
					a.updateCheckErr = updaterErrorText(a.settings.language, err)
					a.updateCheckResult = nil
					if cur.autoBusy && cur.autoSeq < seq {
						cur.autoGen++
						if cur.autoCancel != nil {
							cur.autoCancel()
							cur.autoCancel = nil
						}
						cur.autoBusy = false
						cur.autoSeq = 0
					}
				}
				a.syncUpdateCheckBusy(cur)
				return
			}
			a.updateCheckLastAt = time.Now()
			if seq >= cur.publishedSeq {
				cur.publishedSeq = seq
				cur.lastErr = nil
				a.updateCheckErr = ""
				a.updateCheckResult = result
				if cur.autoBusy && cur.autoSeq < seq {
					cur.autoGen++
					if cur.autoCancel != nil {
						cur.autoCancel()
						cur.autoCancel = nil
					}
					cur.autoBusy = false
					cur.autoSeq = 0
				}
			}
			a.syncUpdateCheckBusy(cur)
		})
	}()
	return true
}

func updaterErrorText(lang string, err error) string {
	if err == nil {
		return ""
	}
	var statusErr *updater.HTTPStatusError
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return i18n.T(lang, "连接超时")
	case errors.Is(err, updater.ErrNoStableRelease):
		return i18n.T(lang, "暂无可用的正式版本")
	case errors.Is(err, updater.ErrRateLimited):
		return i18n.T(lang, "检查更新过于频繁，请稍后重试")
	case errors.Is(err, updater.ErrResponseTooLarge):
		return i18n.T(lang, "更新信息体积过大")
	case errors.Is(err, updater.ErrInvalidRelease):
		return i18n.T(lang, "更新信息无效")
	case errors.As(err, &statusErr):
		return i18n.Tf(lang, "服务器返回 HTTP %d", statusErr.StatusCode)
	case errors.As(err, &netErr) && netErr.Timeout():
		return i18n.T(lang, "连接超时")
	case errors.Is(err, updater.ErrTransport), errors.As(err, &netErr):
		return i18n.T(lang, "无法连接到服务器")
	default:
		return i18n.T(lang, "更新信息无效")
	}
}

// mountUpdateCheckStatus paints the inline result card below the 版本更新 row.
// It follows the window's update-check signals, so a check started by the
// startup timer or by another window lands here without a rebuild.
func (a *app) mountUpdateCheckStatus(w *windowSignals) {
	c := ui.Current()
	tr := trFunc(w)
	extra := a.updateCheckExtra()
	// Re-translate the structured failure for the window's current resolved
	// language; the pre-translated a.updateCheckErr string is the fallback for a
	// state that arrived without one (and still drives hasErr's reactivity).
	errText := func() string {
		// Always track the published string so a later failure still repaints;
		// its pre-translated text is the fallback when no structured error is held.
		tracked := w.settings.updateCheckErr.Get()
		if extra.lastErr != nil {
			return updaterErrorText(string(w.appearance.resolvedLang.Peek()), extra.lastErr)
		}
		return tracked
	}
	tkText := func(pick func(*theme.Tokens) s.Color) s.Attr {
		return theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(pick(tk)) })
	}
	busy := func() bool { return w.settings.updateCheckBusy.Get() }
	hasErr := func() bool {
		return !busy() && w.settings.updateCheckErr.Get() != ""
	}
	hasResult := func() bool {
		return !busy() && w.settings.updateCheckErr.Get() == "" && w.settings.updateCheckResult.Get() != nil
	}

	ui.Show(busy, func() {
		layout.Divider(layout.DividerProps{})
		ui.Row().Key("about-update-busy").Style(s.Width(s.Fill), s.Padding(11, 14), s.Align(s.Center), s.Gap(10)).Children(func() {
			feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil).Style(s.NoShrink(true))
			ui.Text(tr("正在检查更新…")).Style(s.FontSize(12.5), tkText(func(tk *theme.Tokens) s.Color { return tk.TextSecondary }))
		})
	})
	ui.Show(hasErr, func() {
		layout.Divider(layout.DividerProps{})
		ui.Column().Key("about-update-error").Style(s.Width(s.Fill), s.Padding(11, 14), s.Gap(6)).Children(func() {
			ui.Text(func() string {
				return tr("检查更新失败：")() + errText()
			}).Style(s.FontSize(12), tkText(func(tk *theme.Tokens) s.Color { return tk.Error }))
			action.Button(tr("检查更新"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).OnClick(func() {
				a.startUpdateCheck()
			})
		})
	})
	ui.Show(hasResult, func() {
		ui.DynamicOn(w.settings.updateCheckResult.Get, func(res *updater.Result) {
			if res == nil {
				return
			}
			layout.Divider(layout.DividerProps{})
			ui.Column().Key("about-update-result").Style(s.Width(s.Fill), s.Padding(11, 14), s.Gap(8)).Children(func() {
				if !res.HasUpdate {
					ui.Text(func() string {
						return fmt.Sprintf(tr("已是最新版本（v%s）")(), displayVersion(res.Current))
					}).Style(s.FontSize(12.5), tkText(func(tk *theme.Tokens) s.Color { return tk.TextSecondary }))
					return
				}
				ui.Text(func() string {
					return fmt.Sprintf(tr("发现新版本 v%s（当前 v%s）")(),
						displayVersion(res.Release.Version), displayVersion(res.Current))
				}).Style(s.FontSize(13), s.FontWeight(s.Semibold), tkText(func(tk *theme.Tokens) s.Color { return tk.TextHeading }))
				if name := strings.TrimSpace(res.Release.Name); name != "" && name != res.Release.Version {
					ui.Text(name).Style(s.FontSize(12), tkText(func(tk *theme.Tokens) s.Color { return tk.TextSecondary }))
				}
				if body := strings.TrimSpace(res.Release.Body); body != "" {
					ui.Text(tr("更新说明")).Style(s.FontSize(12), s.FontWeight(s.Semibold), tkText(func(tk *theme.Tokens) s.Color { return tk.TextHeading }))
					layout.ScrollArea(layout.ScrollAreaProps{}, func() {
						ui.Text(body).Style(s.FontSize(12), tkText(func(tk *theme.Tokens) s.Color { return tk.TextSecondary }))
					}).Key("about-update-notes").Style(s.Width(s.Fill), s.MaxHeight(160))
				}
				action.Button(tr("前往下载"), action.ButtonProps{
					Variant: action.Filled,
					Size:    theme.Small,
				}).OnClick(func() {
					// Re-check the URL at the click boundary: the checker already
					// validated it, but the browser launch is the last place a
					// javascript:/file: pivot could still happen.
					if updater.IsAllowedReleaseURL(res.Release.HTMLURL) {
						c.OpenURL(res.Release.HTMLURL)
					} else {
						a.setNoticeFor(winScopeSettings, tr("检查更新失败：")()+updaterErrorText(a.settings.language, updater.ErrInvalidRelease), true)
					}
				})
			})
		})
	})
}

func displayVersion(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "v") || strings.HasPrefix(s, "V") {
		return s[1:]
	}
	return s
}
