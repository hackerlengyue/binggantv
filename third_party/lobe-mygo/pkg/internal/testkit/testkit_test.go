package testkit

import (
	"testing"

	"github.com/egoist/mygo/i18n"
	"github.com/egoist/mygo/ui"
)

func TestNewTesterResetsPriorLocaleOverride(t *testing.T) {
	i18n.SetLocaleFunc(func() string { return "en" })
	t.Cleanup(func() { i18n.SetLocaleFunc(nil) })

	prior := ui.NewTester(func() {}, 40, 40)
	prior.SetLocale("zh-Hans")

	var got string
	NewTester(t, func() {
		got = i18n.Locale()
	}, 40, 40)
	if got != "en" {
		t.Fatalf("NewTester app locale = %q, want %q", got, "en")
	}

	prior2 := ui.NewTester(func() {}, 40, 40)
	prior2.SetLocale("zh-Hans")

	var gotWith string
	NewTesterWith(t, func() {
		gotWith = i18n.Locale()
	}, 40, 40, ui.TesterOptions{Dark: true})
	if gotWith != "en" {
		t.Fatalf("NewTesterWith app locale = %q, want %q", gotWith, "en")
	}
}
