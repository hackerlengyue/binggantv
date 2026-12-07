package field

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestDatePickerSpeaksChinese(t *testing.T) {
	v := ui.NewSignal(time.Time{})
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() { DatePicker(v, DatePickerProps{}) })
	}, 400, 200)
	tt.SetLocale("zh-Hans")
	tt.Frame()
	if !tt.HasText("选择日期") {
		t.Errorf("no 选择日期 in %q", tt.Texts())
	}
}

func TestCalendarSpeaksChinese(t *testing.T) {
	v := ui.NewSignal(day(2026, time.November, 8))
	tt := calendarTester(t, v, CalendarProps{})
	tt.SetLocale("zh-Hans")
	tt.Frame()
	for _, s := range []string{"2026年", "11月", "日", "六", "今天"} {
		if !tt.HasText(s) {
			t.Errorf("no %q in %q", s, tt.Texts())
		}
	}
	year, _ := tt.Find("2026年")
	month, _ := tt.Find("11月")
	if year.X >= month.X {
		t.Errorf("year %+v after month %+v, want 2026年 11月", year, month)
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "上个月"); !ok {
		t.Error("no 上个月 button")
	}
}
