package main

import (
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"

	"binggantv/internal/i18n"
	mygoi18n "github.com/egoist/mygo/i18n"
)

func TestMyGoMenuCatalogOverrides(t *testing.T) {
	// A library with MyGo's namespace exercises the same lookup as native
	// roles without starting the app or modifying its persisted locale.
	lib, err := mygoi18n.NewLibraryCatalog(fstest.MapFS{
		"en.json": {Data: []byte(`{"menuEdit":"Edit","menuQuitApp":"Quit {app}"}`)},
	}, "en", "mygo")
	if err != nil {
		t.Fatal(err)
	}

	roles := strings.Fields(`
		Undo Redo Cut Copy Paste PasteAndMatchStyle Delete SelectAll Reload ForceReload
		ToggleDevTools ActualSize ZoomIn ZoomOut ToggleFullScreen Minimize Zoom BringAllToFront
		Close CloseWindow New Open OpenRecent Save SaveAs Duplicate Rename MoveTo Revert
		RevertToSaved QuitApp About Hide Quit Exit HideOthers ShowAll Services StartSpeaking
		StopSpeaking File Edit View Format Window Help Bold Italic Underline Strikethrough
		AlignLeft Center AlignRight Speech ClearRecent
	`)
	for _, opt := range i18n.SupportedLanguages() {
		locale := string(opt.Code)
		switch opt.Code {
		case i18n.LangEn, i18n.LangZhHans, i18n.LangZhHant, i18n.LangZhHK, i18n.LangJa:
			continue // supplied by the built-in catalogs, including zh-Hant for zh-HK
		}
		t.Run(locale, func(t *testing.T) {
			data, err := mygoMenuMessages.ReadFile("internal/i18n/mygo/" + locale + ".json")
			if err != nil {
				t.Fatal(err)
			}
			var messages map[string]string
			if err := json.Unmarshal(data, &messages); err != nil {
				t.Fatal(err)
			}
			if len(messages) != len(roles) {
				t.Errorf("menu catalog has %d entries, want %d", len(messages), len(roles))
			}
			for _, role := range roles {
				key := "menu" + role
				want := messages["mygo."+key]
				if strings.TrimSpace(want) == "" {
					t.Errorf("missing text for %s", key)
					continue
				}
				want = strings.ReplaceAll(want, "{app}", "Cookie TV")
				got := lib.Format(locale, key, map[string]any{"app": "Cookie TV"})
				if got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
		})
	}
}
