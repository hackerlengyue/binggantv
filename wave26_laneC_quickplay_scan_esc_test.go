package main

import (
	"context"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/scan"
)

func TestWave26LaneCQuickPlayHistorySearchEscape(t *testing.T) {
	a := &app{
		quickPlayHistory: []quickPlayRecord{{Name: "News", URL: "https://example.test/news.m3u8"}},
	}
	a.settings.language = "简体中文"
	closes := 0
	a.setWindowHooks(windowHooks{closeQuick: func() { closes++ }})
	view := ui.NewTester(a.quickPlayWindowView, 640, 900)

	const searchLabel = "搜索播放历史"
	checkSearch := func(step, wantQuery string, wantFocus bool) {
		t.Helper()
		field, ok := view.AccessByRole(ui.RoleTextField, searchLabel)
		if !ok {
			t.Fatalf("%s: history search field is missing", step)
		}
		if a.quickPlayHistQuery != wantQuery || field.Value != wantQuery || field.Focused != wantFocus || closes != 0 {
			t.Fatalf("%s: query = %q, field value = %q, focused = %t, closes = %d; want query and value %q, focused = %t, closes = 0",
				step, a.quickPlayHistQuery, field.Value, field.Focused, closes, wantQuery, wantFocus)
		}
	}
	if err := view.Click(searchLabel); err != nil {
		t.Fatal(err)
	}
	view.Type("unmatched")
	checkSearch("after typing", "unmatched", true)
	if !view.HasText("暂无匹配频道") {
		t.Fatal("query did not filter the history")
	}

	view.KeyDown(ui.KeyEscape)
	checkSearch("first Escape", "", true)
	if !view.HasText("News") {
		t.Fatal("clearing search did not restore the history row")
	}
	view.KeyRepeat(0, ui.KeyEscape)
	checkSearch("repeat after clearing", "", true)
	view.KeyUp(ui.KeyEscape)

	view.KeyDown(ui.KeyEscape)
	checkSearch("second Escape", "", false)
	view.KeyRepeat(0, ui.KeyEscape)
	checkSearch("repeat after blurring", "", false)
	view.KeyUp(ui.KeyEscape)

	view.Key(0, ui.KeyEscape)
	if closes != 1 {
		t.Fatalf("third Escape requested %d window closes, want 1", closes)
	}
}

func TestWave26LaneCQuickPlayConfirmationEscapeRepeat(t *testing.T) {
	record := quickPlayRecord{Name: "News", URL: "https://example.test/news.m3u8"}
	a := &app{quickPlayHistory: []quickPlayRecord{record}}
	a.settings.language = "简体中文"
	closes := 0
	a.setWindowHooks(windowHooks{closeQuick: func() { closes++ }})
	view := ui.NewTester(a.quickPlayWindowView, 640, 900)
	if err := view.Click("清空"); err != nil {
		t.Fatal(err)
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "清空全部"); !ok {
		t.Fatal("clear-history confirmation did not open")
	}

	view.KeyDown(ui.KeyEscape)
	if _, ok := view.AccessByRole(ui.RoleButton, "清空"); !ok {
		t.Fatal("the first Escape did not disarm the confirmation")
	}
	if closes != 0 {
		t.Fatal("the first Escape closed Quick Play")
	}
	view.KeyRepeat(0, ui.KeyEscape)
	view.KeyUp(ui.KeyEscape)
	if closes != 0 {
		t.Fatalf("repeated Escape requested %d window closes, want 0", closes)
	}
	if len(a.quickPlayHistory) != 1 || a.quickPlayHistory[0] != record {
		t.Fatalf("dismissing confirmation changed the history: %+v", a.quickPlayHistory)
	}

	view.Key(0, ui.KeyEscape)
	if closes != 1 {
		t.Fatalf("fresh Escape requested %d window closes, want 1", closes)
	}
}

func TestWave26LaneCScanWindowEscapeRepeat(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	result := scan.Result{
		Candidate: scan.Candidate{Index: 1, Name: "News", URL: "https://example.test/news.m3u8"},
		Reachable: true,
	}
	a := &app{
		scanModalOpen: true,
		scanRunning:   true,
		scanCancel:    cancel,
		scanResults:   []scan.Result{result},
	}
	a.settings.language = "简体中文"
	closes := 0
	a.setWindowHooks(windowHooks{closeScan: func() { closes++ }})
	view := ui.NewTester(a.scanWindowView, 900, 600)
	gen := a.scanWinGeneration()
	if _, ok := view.AccessByRole(ui.RoleButton, "停止扫描"); !ok {
		t.Fatal("Scan Tool did not show an active scan")
	}

	checkOpenWithResult := func(step string) {
		t.Helper()
		if closes != 0 || !a.scanModalOpen || a.scanWinGeneration() != gen {
			t.Fatalf("%s: scan open = %t, generation = %d, window closes = %d; want open, generation %d, closes = 0",
				step, a.scanModalOpen, a.scanWinGeneration(), closes, gen)
		}
		results := a.snapshotScanState().results
		if len(results) != 1 || results[0] != result || !view.HasText(result.Candidate.URL) {
			t.Fatalf("%s: results = %+v, visible text = %q", step, results, view.Texts())
		}
	}
	view.KeyDown(ui.KeyEscape)
	if a.snapshotScanState().running || ctx.Err() != context.Canceled {
		t.Fatalf("first Escape did not cancel the running scan, context error = %v", ctx.Err())
	}
	checkOpenWithResult("first Escape")
	view.KeyRepeat(0, ui.KeyEscape)
	view.KeyUp(ui.KeyEscape)
	checkOpenWithResult("repeated Escape")

	token := a.beginScanSave()
	if token == 0 {
		t.Fatal("could not start a scan save")
	}
	t.Cleanup(func() { a.endScanSave(token) })
	view.Frame()
	view.Key(0, ui.KeyEscape)
	checkOpenWithResult("fresh Escape during save")
	if !a.isCurrentScanSave(token) {
		t.Fatal("Escape interrupted the scan save")
	}

	a.endScanSave(token)
	view.Frame()
	view.Key(0, ui.KeyEscape)
	if closes != 1 || a.scanModalOpen || a.scanWinGeneration() != gen+1 {
		t.Fatalf("fresh Escape after save: scan open = %t, generation = %d, window closes = %d; want closed, generation %d, closes = 1",
			a.scanModalOpen, a.scanWinGeneration(), closes, gen+1)
	}
}
