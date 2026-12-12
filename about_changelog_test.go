package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
)

func TestAboutChangelogReleasesCoverShippedHistory(t *testing.T) {
	want := []string{"0.1.12", "0.1.11", "0.1.10", "0.1.9", "0.1.8", "0.1.7", "0.1.6", "0.1.5", "0.1.4", "0.1.3", "0.1.2", "0.1.1", "0.1.0"}
	if aboutReleases[0].Version != desktopAppVersion {
		t.Fatalf("newest changelog release %q != desktopAppVersion %q: add release notes when bumping the version", aboutReleases[0].Version, desktopAppVersion)
	}
	if len(aboutReleases) != len(want) {
		t.Fatalf("aboutReleases has %d releases, want %d", len(aboutReleases), len(want))
	}
	for i, r := range aboutReleases {
		if r.Version != want[i] {
			t.Fatalf("aboutReleases[%d] = %q, want %q (newest first)", i, r.Version, want[i])
		}
		if r.Date == "" {
			t.Errorf("%s has no release date", r.Version)
		}
		if len(r.NotesZH) == 0 || len(r.NotesZHHant) != len(r.NotesZH) || len(r.NotesEN) != len(r.NotesZH) {
			t.Fatalf("%s note lengths ZH/ZHHant/EN = %d/%d/%d, want non-empty and equal", r.Version, len(r.NotesZH), len(r.NotesZHHant), len(r.NotesEN))
		}
		for j := range r.NotesZH {
			for lang, note := range map[string]string{"ZH": r.NotesZH[j], "ZHHant": r.NotesZHHant[j], "EN": r.NotesEN[j]} {
				if strings.TrimSpace(note) == "" {
					t.Errorf("%s %s note %d is empty", r.Version, lang, j)
				}
			}
		}
	}
}

func TestAboutChangelogNotesResolveForEveryLanguage(t *testing.T) {
	newest := aboutReleases[0]
	if got := aboutReleaseNotesForLanguage(newest, "简体中文"); !slices.Equal(got, newest.NotesZH) {
		t.Errorf("zh-Hans notes = %q, want NotesZH", got)
	}
	if got := aboutReleaseNotesForLanguage(newest, "繁體中文（香港）"); !slices.Equal(got, newest.NotesZHHant) {
		t.Errorf("zh-HK notes = %q, want NotesZHHant", got)
	}
	if got := aboutReleaseNotesForLanguage(newest, "English"); !slices.Equal(got, newest.NotesEN) {
		t.Errorf("English notes = %q, want NotesEN", got)
	}
	if got := aboutReleaseNotesForLanguage(newest, "日本語"); !slices.Equal(got, newest.NotesEN) {
		t.Errorf("non-Chinese locale notes = %q, want NotesEN", got)
	}
	for _, opt := range i18n.SupportedLanguages() {
		for _, r := range aboutReleases {
			notes := aboutReleaseNotesForLanguage(r, opt.SettingValue)
			if len(notes) != len(r.NotesZH) || strings.TrimSpace(strings.Join(notes, "")) == "" {
				t.Fatalf("%s %s resolved notes = %q", opt.Code, r.Version, notes)
			}
		}
	}
}

func TestAboutChangelogModalRendersReleasesAndCloses(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settingsCategoryID = "about"
	a.updateLogModalOpen = true
	tt := newUITester(t, a.settingsWindowView, 1000, 700)
	tt.Frame()
	for _, want := range []string{"更新日志", "完成", "v0.1.12", "当前版本", "v0.1.11", "v0.1.0", "统一播放器伴随导航窗口"} {
		if !tt.HasText(want) {
			t.Fatalf("changelog modal missing %q", want)
		}
	}
	headerRect, ok := tt.Find("更新日志")
	if !ok {
		t.Fatal("changelog header missing")
	}
	doneRect, ok := tt.Find("完成")
	if !ok {
		t.Fatal("changelog Done button missing")
	}
	v0112Rect, ok := tt.Find("v0.1.12")
	if !ok {
		t.Fatal("v0.1.12 heading missing")
	}
	v010Before, ok := tt.Find("v0.1.0")
	if !ok {
		t.Fatal("v0.1.0 heading missing before scroll")
	}
	// Scroll inside the changelog body until v0.1.0 moves upward into view while
	// the modal header stays pinned above the scroll area.
	scrollX := v0112Rect.X + v0112Rect.W/2
	scrollY := v0112Rect.Y + 40
	for range 25 {
		tt.Scroll(ui.Point{X: scrollX, Y: scrollY}, 0, 180)
		tt.Frame()
	}
	v010After, ok := tt.Find("v0.1.0")
	if !ok {
		t.Fatal("v0.1.0 heading missing after scroll")
	}
	if v010After.Y >= v010Before.Y {
		t.Fatalf("scrolling changelog did not move v0.1.0 upward: before Y=%.1f after Y=%.1f", v010Before.Y, v010After.Y)
	}
	if v010After.Y <= headerRect.Y+headerRect.H || v010After.Y+v010After.H > 700 {
		t.Fatalf("v0.1.0 not visible inside modal viewport after scroll: rect=%+v headerBottom=%.1f", v010After, headerRect.Y+headerRect.H)
	}
	headerAfter, ok := tt.Find("更新日志")
	if !ok || headerAfter.Y != headerRect.Y {
		t.Fatalf("changelog header moved during scroll: before Y=%.1f after=%+v", headerRect.Y, headerAfter)
	}
	doneAfter, ok := tt.Find("完成")
	if !ok || doneAfter.Y != doneRect.Y {
		t.Fatalf("changelog Done button moved during scroll: before Y=%.1f after=%+v", doneRect.Y, doneAfter)
	}
	if err := tt.Click("完成"); err != nil {
		t.Fatalf("click 完成: %v", err)
	}
	tt.Frame()
	if a.updateLogModalOpen {
		t.Fatal("完成 did not close the changelog modal")
	}

	a.updateLogModalOpen = true
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.updateLogModalOpen {
		t.Fatal("Escape did not close the changelog modal")
	}
}
