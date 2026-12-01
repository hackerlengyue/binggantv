package main

import (
	"reflect"
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestWave29LaneBLobeModalStylesHeldEscape(t *testing.T) {
	open := true
	repeatDismissals := 0
	view := ui.NewTester(func(c *ui.Context) {
		applyAPTVTheme(c, true, "")
		panel := lobeModal(c, &open, func() {
			ui.Text(c, "Modal body")
		})
		if !panel.Dismissed() {
			return
		}
		if open || !c.ShortcutRepeated() || !panel.Valid() {
			t.Fatal("expected MyGo to return a live panel and clear open on held Escape")
		}
		repeatDismissals++
		assertWave29LaneBModalStyle(t, c, panel)
		if dismissedByFreshInput(c, panel, &open) || !open {
			t.Fatal("held Escape should leave the modal open")
		}
	}, 320, 240)

	view.KeyRepeat(0, ui.KeyEscape)
	if repeatDismissals != 1 || !open || !view.HasText("Modal body") {
		t.Fatalf("held Escape: dismissal attempts = %d, open = %t, texts = %q", repeatDismissals, open, view.Texts())
	}
}

func TestWave29LaneBLobeModalClosedIsNoOp(t *testing.T) {
	open := false
	view := ui.NewTester(func(c *ui.Context) {
		panel := lobeModal(c, &open, func() { t.Fatal("closed modal built its body") })
		if panel != (ui.Element{}) || panel.Dismissed() || open {
			t.Fatal("closed modal should return an absent element without reporting dismissal")
		}
	}, 320, 240)
	view.KeyRepeat(0, ui.KeyEscape)
}

func assertWave29LaneBModalStyle(t *testing.T, c *ui.Context, panel ui.Element) {
	t.Helper()
	// MyGo rebuilds after consuming Escape, so the Tester's image only shows
	// the later pass. Read the live node's style during the dismissal pass.
	element := reflect.ValueOf(panel)
	slot := int(element.FieldByName("slot").Uint())
	engine := element.FieldByName("owner").Elem().FieldByName("rt").Elem()
	chunks := engine.FieldByName("c").FieldByName("chunks")
	chunkSize := chunks.Index(0).Len()
	node := chunks.Index(slot / chunkSize).Index(slot % chunkSize)

	tokens := lobeTokens(c)
	radius := tokens.BorderRadiusLG
	for _, check := range []struct {
		name string
		want any
	}{
		{"bg", tokens.BgElevated},
		{"borderC", tokens.Border},
		{"border", [4]float32{1, 1, 1, 1}},
		{"pad", [4]float32{18, 20, 18, 20}},
		{"radius", [4]float32{radius, radius, radius, radius}},
	} {
		if got := node.FieldByName(check.name); !got.Equal(reflect.ValueOf(check.want)) {
			t.Errorf("held Escape panel %s = %v, want %v", check.name, got, check.want)
		}
	}
}
