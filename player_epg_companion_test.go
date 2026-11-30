package main

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
)

func TestEPGDayPillsFitNarrowViews(t *testing.T) {
	now := time.Date(2026, time.November, 29, 12, 0, 0, 0, time.Local)
	todayKey := now.Format(time.DateOnly)
	tr := func(s string) string { return i18n.T("简体中文", s) }
	days := mergePlayerEPGDIYPDateStrip(nil, now, tr)
	if len(days) != 7 {
		t.Fatalf("got %d days, want 7", len(days))
	}
	for _, width := range []int{340, 360, 380, 440, 460} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			a := &app{}
			view := ui.NewTester(func(c *ui.Context) {
				ui.Scroll(c).Fill().Children(func() {
					ui.Column(c).FillWidth().PaddingX(16).Children(func() {
						a.renderPlayerEPGDays(c, lobeTokens(c), days, nil, todayKey, true)
					})
				})
			}, width, 150)
			view.Frame()
			if a.player.epgSelectedDay != todayKey {
				t.Fatalf("selected day = %q, want %q", a.player.epgSelectedDay, todayKey)
			}
			var prevRight, firstWidth float32
			for i, day := range days {
				label := day.dayNum + " " + day.weekday
				bounds, ok := view.Find(label)
				if !ok || bounds.W <= 0 || bounds.X < 0 || bounds.X+bounds.W > float32(width) {
					t.Fatalf("day %q outside %dpx viewport: %+v (found %t)", label, width, bounds, ok)
				}
				if i == 0 {
					firstWidth = bounds.W
				} else if math.Abs(float64(bounds.W-firstWidth)) > 1 || bounds.X < prevRight {
					t.Fatalf("day %q is clipped or uneven: %+v, first width %v, previous right %v", label, bounds, firstWidth, prevRight)
				}
				prevRight = bounds.X + bounds.W
			}
		})
	}
}

func TestEPGPlayerCompanionTitleBarInsets(t *testing.T) {
	a := &app{}
	a.settings.language = "简体中文"
	a.player.channel = model.Channel{model.KeyName: "CCTV-1 综合"}

	for _, tc := range []struct {
		title string
		view  func(*ui.Context)
	}{
		{"频道信息", a.playerInfoWindowView},
		{"节目单", a.playerEPGWindowView},
		{"投电视", a.playerCastWindowView},
	} {
		t.Run(tc.title, func(t *testing.T) {
			const width = 380
			bar := ui.TitleBar{Height: 48, Left: 78, Right: 96, Bottom: 32}
			view := ui.NewTester(tc.view, width, 540)
			view.SetTitleBar(bar)
			bounds, ok := view.Find(tc.title + " · CCTV-1 综合")
			if !ok || bounds.X < bar.Left || bounds.X+bounds.W > width-bar.Right ||
				bounds.Y < 0 || bounds.Y+bounds.H > bar.Height {
				t.Fatalf("title outside title bar's safe area: %+v, texts=%q", bounds, view.Texts())
			}
			if _, duplicate := view.Find(tc.title); duplicate {
				t.Fatalf("duplicate body title %q", tc.title)
			}
		})
	}
}
