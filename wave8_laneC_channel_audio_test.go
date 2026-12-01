package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/store"
)

func TestWave8LaneCAudioBibliographicLanguageNames(t *testing.T) {
	aliases := []struct{ code, canonical string }{
		{"alb", "sq"}, {"arm", "hy"}, {"baq", "eu"}, {"bur", "my"}, {"chi", "zh"},
		{"cze", "cs"}, {"dut", "nl"}, {"fre", "fr"}, {"geo", "ka"}, {"ger", "de"},
		{"gre", "el"}, {"ice", "is"}, {"mac", "mk"}, {"mao", "mi"}, {"may", "ms"},
		{"per", "fa"}, {"rum", "ro"}, {"slo", "sk"}, {"tib", "bo"}, {"wel", "cy"},
	}
	for _, locale := range i18n.SupportedLanguages() {
		t.Run(string(locale.Code), func(t *testing.T) {
			names := display.Languages(language.MustParse(string(locale.Code)))
			for _, alias := range aliases {
				input := strings.ToUpper(alias.code) + "_ZZ"
				got := formatAudioTrackLabel(player.BackendTrack{Language: input, Name: input}, 0, locale.Code)
				want := names.Name(language.MustParse(alias.canonical))
				if locale.Code == i18n.LangZhHans {
					want = audioLanguageDisplayName(alias.canonical, locale.Code)
				}
				if got != want || got == "" || strings.Contains(got, "Unknown") ||
					strings.Contains(got, "不明") || strings.Contains(got, "未知") {
					t.Errorf("language %q = %q, want %q", input, got, want)
				}
			}
			if got := audioLanguageDisplayName("zzz", locale.Code); got != "ZZZ" {
				t.Errorf("unknown code = %q, want ZZZ", got)
			}
			if got := audioLanguageDisplayName("und", locale.Code); got != "" {
				t.Errorf("undetermined language = %q, want empty", got)
			}
		})
	}
}

func wave8LaneCOrderFixture(t *testing.T, st *store.Store) (*app, *model.Config) {
	t.Helper()
	cfg := &model.Config{
		ID: "channels", Type: model.ConfigTypeLocal,
		BanCategoryList: []string{"Hidden"},
		Channels: []model.Channel{
			{model.KeyEntryID: "first", model.KeyName: "First", model.KeyURL: "http://tv.example/first"},
			{model.KeyEntryID: "hidden", model.KeyName: "Hidden", model.KeyURL: "http://tv.example/hidden", model.KeyGroupTitle: "Hidden"},
			{model.KeyEntryID: "last", model.KeyName: "Last", model.KeyURL: "http://tv.example/last"},
		},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	summaries, err := st.ListConfigSummaries()
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || len(summaries[0].Channels) != 0 || summaries[0].ChannelCount != 3 {
		t.Fatalf("expected a lazy config summary, got %+v", summaries)
	}
	lazy := summaries[0]
	return &app{store: st, configs: summaries}, lazy
}

func wave8LaneCAssertOrder(t *testing.T, cfg *model.Config, want ...string) {
	t.Helper()
	got := make([]string, len(cfg.Channels))
	for i, ch := range cfg.Channels {
		got[i] = ch.EntryID()
	}
	if !slices.Equal(got, want) {
		t.Errorf("channel order = %v, want %v", got, want)
	}
}

func TestWave8LaneCMoveChannelHydratesLazyConfig(t *testing.T) {
	for _, tc := range []struct {
		name, entryID string
		delta         int
	}{
		{"up", "last", -1},
		{"down", "first", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openMemoryStore(t)
			a, cfg := wave8LaneCOrderFixture(t, st)
			cfg.Selected = true
			a.activeConfigID = cfg.ID
			invalidations := 0
			a.setWindowHooks(windowHooks{invalidateAll: func() { invalidations++ }})
			if err := a.moveChannelOrderInConfig(cfg.ID, tc.entryID, tc.delta); err != nil {
				t.Fatal(err)
			}
			saved, err := st.GetConfig(cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			wave8LaneCAssertOrder(t, saved, "last", "hidden", "first")
			wave8LaneCAssertOrder(t, cfg, "last", "hidden", "first")
			if !a.channelsLoaded[cfg.ID] || !cfg.Selected || cfg.Rev != saved.Rev || invalidations != 1 {
				t.Fatalf("move did not publish hydrated config: loaded=%t selected=%t rev=%d saved=%d repaints=%d",
					a.channelsLoaded[cfg.ID], cfg.Selected, cfg.Rev, saved.Rev, invalidations)
			}
			if err := a.moveChannelOrderInConfig(cfg.ID, tc.entryID, tc.delta); err != nil {
				t.Fatal(err)
			}
			if rev, err := st.GetConfigRev(cfg.ID); err != nil || rev != saved.Rev || invalidations != 1 {
				t.Fatalf("move past list boundary changed state: rev=%d, err=%v, repaints=%d", rev, err, invalidations)
			}
		})
	}
}

func TestWave8LaneCMoveChannelCommitsBeforeDispatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "channels.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	a, cfg := wave8LaneCOrderFixture(t, st)
	jobs := make(chan func(), 1)
	invalidations := 0
	a.setWindowHooks(windowHooks{
		dispatch:      func(fn func()) { jobs <- fn },
		invalidateAll: func() { invalidations++ },
	})
	runUIWithStoreWriteLocked(t, path, func() {
		if err := a.moveChannelOrderInConfig(cfg.ID, "last", -1); err != nil {
			t.Fatalf("move while SQLite writer is busy: %v", err)
		}
		if a.channelsLoaded[cfg.ID] || len(cfg.Channels) != 0 || invalidations != 0 {
			t.Fatal("move updated UI before the SQLite write could commit")
		}
	})
	select {
	case publish := <-jobs:
		saved, err := st.GetConfig(cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		wave8LaneCAssertOrder(t, saved, "last", "hidden", "first")
		if a.channelsLoaded[cfg.ID] || len(cfg.Channels) != 0 || invalidations != 0 || cfg.Rev >= saved.Rev {
			t.Fatal("worker updated UI before the dispatcher applied the result")
		}
		a.activeConfigID = cfg.ID
		cfg.Selected = true
		publish()
		wave8LaneCAssertOrder(t, cfg, "last", "hidden", "first")
		if !a.channelsLoaded[cfg.ID] || !cfg.Selected || cfg.Rev != saved.Rev || invalidations != 1 {
			t.Fatalf("dispatch did not publish hydrated config: loaded=%t selected=%t rev=%d saved=%d repaints=%d",
				a.channelsLoaded[cfg.ID], cfg.Selected, cfg.Rev, saved.Rev, invalidations)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("move did not dispatch its completion")
	}
}

func TestWave8LaneCCategoryFilterFollowsActiveConfig(t *testing.T) {
	const name = "央视"
	for _, tc := range []struct {
		name, wantFilter string
		mutate           func(*app, *model.Config) error
	}{
		{"rename", "新闻", func(a *app, cfg *model.Config) error { return a.renameCategoryInConfig(cfg, name, "新闻") }},
		{"delete", "", func(a *app, cfg *model.Config) error { return a.deleteCategoryInConfig(cfg, name) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active := &model.Config{ID: "active", Type: model.ConfigTypeBlank, CategoryList: []string{name}}
			other := &model.Config{ID: "other", Type: model.ConfigTypeLocal, CategoryList: []string{name}}
			a := &app{configs: []*model.Config{active, other}, activeConfigID: active.ID, selectedFilter: name}
			if err := tc.mutate(a, other); err != nil {
				t.Fatal(err)
			}
			if a.selectedFilter != name || !categoryConfigHas(active, name) || categoryConfigHas(other, name) {
				t.Fatalf("editing inactive config changed the wrong state: filter=%q, active=%v other=%v",
					a.selectedFilter, active.CategoryList, other.CategoryList)
			}
			if err := tc.mutate(a, active); err != nil {
				t.Fatal(err)
			}
			if a.selectedFilter != tc.wantFilter {
				t.Fatalf("editing active config set filter to %q, want %q", a.selectedFilter, tc.wantFilter)
			}
		})
	}
}

func TestWave8LaneCCategoryAddRejectsReadOnlyConfig(t *testing.T) {
	const name = "新闻"
	st := openMemoryStore(t)
	remote := &model.Config{ID: "remote", Type: model.ConfigTypeRemote, RemoteURL: "https://tv.example/playlist.m3u"}
	if err := st.SaveConfig(remote); err != nil {
		t.Fatal(err)
	}
	a := &app{store: st, configs: []*model.Config{remote}}
	if err := a.addCategoryToConfig(remote, name); err == nil || !strings.Contains(err.Error(), "仅本地配置和空白配置") {
		t.Fatalf("adding category to read-only config returned %v", err)
	}
	saved, err := st.GetConfig(remote.ID)
	if err != nil {
		t.Fatal(err)
	}
	if categoryConfigHas(remote, name) || categoryConfigHas(saved, name) || saved.Rev != remote.Rev {
		t.Fatalf("read-only config was changed: in memory=%v persisted=%v", remote.CategoryList, saved.CategoryList)
	}
}
