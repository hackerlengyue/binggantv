package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
	"binggantv/internal/source"
	"binggantv/internal/updater"
)

// updateCheckCooldown is the anti-spam window for manual checks. The button
// stays clickable but a second click inside the window is ignored.
const updateCheckCooldown = 10 * time.Second

// cancelUpdateCheck retires the in-flight check (if any). The generation bump
// makes a late worker result a no-op even when its HTTP request cannot be
// canceled quickly.
func (a *app) cancelUpdateCheck() {
	a.updateCheckGen++
	if a.updateCheckCancel != nil {
		a.updateCheckCancel()
		a.updateCheckCancel = nil
	}
	a.updateCheckBusy = false
}

// startUpdateCheck runs one read-only GitHub Releases check. All values read
// from Settings are captured on the UI thread; the worker only touches the
// checker and its own context.
func (a *app) startUpdateCheck() {
	if a == nil || a.isShuttingDown() || a.updateCheckBusy {
		return
	}
	now := time.Now()
	if !a.updateCheckLastAt.IsZero() && now.Sub(a.updateCheckLastAt) < updateCheckCooldown {
		return
	}
	a.updateCheckLastAt = now

	current := settingsAppVersion()
	proxyCfg := a.currentProxyConfig()
	endpoint := strings.TrimSpace(a.updateCheckEndpoint)

	a.updateCheckGen++
	gen := a.updateCheckGen
	ctx, cancel := context.WithCancel(a.baseContext())
	a.updateCheckCancel = cancel
	a.updateCheckBusy = true
	a.updateCheckErr = ""
	a.updateCheckResult = nil

	go func() {
		defer cancel()
		client, err := source.NewHTTPClient(10*time.Second, proxyCfg)
		var result *updater.Result
		if err == nil {
			checker := updater.New(client, current)
			if endpoint != "" {
				checker.Endpoint = endpoint
			}
			result, err = checker.Check(ctx)
		}
		a.dispatchTo(winScopeSettings, func() {
			if gen != a.updateCheckGen {
				return
			}
			a.updateCheckBusy = false
			a.updateCheckCancel = nil
			if err != nil {
				a.updateCheckErr = err.Error()
				a.updateCheckResult = nil
				return
			}
			a.updateCheckErr = ""
			a.updateCheckResult = result
		})
	}()
}

// renderUpdateCheckStatus paints the inline result card below the 版本更新 row.
func (a *app) renderUpdateCheckStatus(c *ui.Context) {
	tr := i18n.Translator(a.settings.language)
	tk := lobeTokens(c)
	switch {
	case a.updateCheckBusy:
		layout.Divider(c, layout.DividerProps{})
		ui.Row(c.Key("about-update-busy")).FillWidth().Padding(11, 14).AlignItems(ui.Center).Gap(10).Children(func() {
			feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil).Shrink(0)
			ui.Text(c, tr("正在检查更新…")).FontSize(12.5).TextColor(tk.TextSecondary)
		})
	case a.updateCheckErr != "":
		layout.Divider(c, layout.DividerProps{})
		ui.Column(c.Key("about-update-error")).FillWidth().Padding(11, 14).Gap(6).Children(func() {
			ui.Text(c, tr("检查更新失败：")+a.updateCheckErr).FontSize(12).TextColor(tk.Error)
			if action.Button(c.Key("about-update-retry"), tr("检查更新"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				a.startUpdateCheck()
			}
		})
	case a.updateCheckResult != nil:
		res := a.updateCheckResult
		layout.Divider(c, layout.DividerProps{})
		ui.Column(c.Key("about-update-result")).FillWidth().Padding(11, 14).Gap(8).Children(func() {
			if !res.HasUpdate {
				ui.Text(c, fmt.Sprintf(tr("已是最新版本（v%s）"), displayVersion(res.Current))).
					FontSize(12.5).TextColor(tk.TextSecondary)
				return
			}
			ui.Text(c, fmt.Sprintf(tr("发现新版本 v%s（当前 v%s）"),
				displayVersion(res.Release.Version), displayVersion(res.Current))).
				FontSize(13).FontWeight(600).TextColor(tk.TextHeading)
			if name := strings.TrimSpace(res.Release.Name); name != "" && name != res.Release.Version {
				ui.Text(c, name).FontSize(12).TextColor(tk.TextSecondary)
			}
			if body := strings.TrimSpace(res.Release.Body); body != "" {
				ui.Text(c, tr("更新说明")).FontSize(12).FontWeight(600).TextColor(tk.TextHeading)
				layout.ScrollArea(c.Key("about-update-notes"), layout.ScrollAreaProps{}, func() {
					ui.Text(c, body).FontSize(12).TextColor(tk.TextSecondary)
				}).FillWidth().MaxHeight(160)
			}
			if action.Button(c.Key("about-update-download"), tr("前往下载"), action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}).Clicked() {
				// Re-check the URL at the click boundary: the checker already
				// validated it, but the browser launch is the last place a
				// javascript:/file: pivot could still happen.
				if updater.IsAllowedReleaseURL(res.Release.HTMLURL) {
					c.Services().OpenURL(res.Release.HTMLURL)
				} else {
					a.setNoticeFor(winScopeSettings, tr("检查更新失败：")+updater.ErrInvalidRelease.Error(), true)
				}
			}
		})
	}
}

func displayVersion(raw string) string {
	return strings.TrimPrefix(strings.TrimSpace(raw), "v")
}
