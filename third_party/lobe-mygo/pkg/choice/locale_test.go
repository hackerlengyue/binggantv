package choice

import (
	"slices"
	"testing"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestColorSwatchesSpeakChinese(t *testing.T) {
	red := s.Hex("#f5222d")
	v := ui.NewSignal(red)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ColorSwatches(v, ColorSwatchesProps{Colors: []ColorSwatch{{Color: red, Title: "Red"}}, EnableColorPicker: true})
		})
	}, 300, 100)
	tt.SetLocale("zh-Hans")
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleButton, "自定义颜色"); !ok {
		t.Errorf("no 自定义颜色 button in %+v", tt.AccessAll())
	}
}

func TestToggleGroupLabelTextFollowsLocale(t *testing.T) {
	sel := ui.NewSignalFunc([]string{}, slices.Equal)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ToggleGroup(sel, ToggleGroupProps{Items: []ToggleItem{{Value: "menu", LabelText: l10n.Bind("menuOpen")}}})
		})
	}, 300, 100)
	if !tt.HasText("Open menu") {
		t.Fatalf("texts %q, want Open menu", tt.Texts())
	}
	tt.SetLocale("zh-Hans")
	tt.Frame()
	if !tt.HasText("打开菜单") {
		t.Errorf("texts %q after switching to Chinese", tt.Texts())
	}
}
