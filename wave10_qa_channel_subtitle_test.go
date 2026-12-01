package main

import (
	"slices"
	"strings"
	"testing"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

func TestWave10QACategoryVisibilityPreservesActiveFilter(t *testing.T) {
	const category = "央视"
	for _, tc := range []struct {
		name string
		ban  func(*app, *model.Config)
		want []string
	}{
		{"hide category", func(a *app, cfg *model.Config) { a.toggleBanCategory(cfg, category) }, []string{category}},
		{"hide all", func(a *app, cfg *model.Config) { a.setAllCategoriesBanned(cfg, true) }, []string{category, "新闻"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openMemoryStore(t)
			active := &model.Config{ID: "active", Type: model.ConfigTypeLocal, CategoryList: []string{category}}
			other := &model.Config{ID: "other", Type: model.ConfigTypeLocal, CategoryList: []string{category, "新闻"}}
			for _, cfg := range []*model.Config{active, other} {
				if err := st.SaveConfig(cfg); err != nil {
					t.Fatal(err)
				}
			}
			a := &app{store: st, configs: []*model.Config{active, other}, activeConfigID: active.ID, selectedFilter: category}
			tc.ban(a, other)
			if a.selectedFilter != category || len(active.BanCategoryList) != 0 {
				t.Errorf("hiding categories in the inactive config changed the active filter or ban list: %q, %v",
					a.selectedFilter, active.BanCategoryList)
			}
			saved, err := st.GetConfig(other.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(other.BanCategoryList, tc.want) || !slices.Equal(saved.BanCategoryList, tc.want) {
				t.Errorf("inactive ban list = %v (saved %v), want %v", other.BanCategoryList, saved.BanCategoryList, tc.want)
			}

			a.selectedFilter = category
			tc.ban(a, active)
			if a.selectedFilter != "" || !slices.Equal(active.BanCategoryList, []string{category}) {
				t.Errorf("hiding the active category set filter to %q and ban list to %v", a.selectedFilter, active.BanCategoryList)
			}
		})
	}
}

func TestWave10QASubtitleBibliographicLanguageNames(t *testing.T) {
	aliases := []struct{ code, canonical, zhHans string }{
		{"alb", "sq", "阿尔巴尼亚语"}, {"arm", "hy", "亚美尼亚语"}, {"baq", "eu", "巴斯克语"},
		{"bur", "my", "缅甸语"}, {"chi", "zh", "中文"}, {"cze", "cs", "捷克语"}, {"dut", "nl", "荷兰语"},
		{"fre", "fr", "法语"}, {"geo", "ka", "格鲁吉亚语"}, {"ger", "de", "德语"}, {"gre", "el", "希腊语"},
		{"ice", "is", "冰岛语"}, {"mac", "mk", "马其顿语"}, {"mao", "mi", "毛利语"}, {"may", "ms", "马来语"},
		{"per", "fa", "波斯语"}, {"rum", "ro", "罗马尼亚语"}, {"slo", "sk", "斯洛伐克语"},
		{"tib", "bo", "藏语"}, {"wel", "cy", "威尔士语"},
	}
	for _, locale := range i18n.SupportedLanguages() {
		t.Run(string(locale.Code), func(t *testing.T) {
			names := display.Languages(language.MustParse(string(locale.Code)))
			for _, alias := range aliases {
				code := strings.ToUpper(alias.code)
				tracks := []player.TrackItem{{Title: " " + code + " ", Language: alias.code}}
				got := subtitleTrackMenuLabels(locale.Code, tracks, "Embedded subtitles")[0]
				want := names.Name(language.MustParse(alias.canonical))
				if locale.Code == i18n.LangZhHans {
					want = alias.zhHans
				}
				if got != want || got == "" || strings.Contains(got, "Unknown language") {
					t.Errorf("subtitle language %q = %q, want %q", code, got, want)
				}
			}
		})
	}
}

func TestWave10QASubtitleMenuPreservesMetadataAndDisambiguatesTracks(t *testing.T) {
	tracks := []player.TrackItem{
		{Index: 5, Title: " SDH ", Language: " GER_de ", Codec: " subrip "},
		{Index: 6, Language: "fre", Codec: "ass"},
		{Index: 7, Language: "fra", Codec: "ass"},
		{Index: 8, Language: " UND "},
		{Index: 9, Title: "ZZZ", Language: "zzz"},
	}
	want := []string{"SDH · German · SUBRIP", "French · ASS #2", "French · ASS #3", "Embedded subtitles #9", "ZZZ"}
	if got := subtitleTrackMenuLabels(i18n.LangEn, tracks, "Embedded subtitles"); !slices.Equal(got, want) {
		t.Errorf("subtitle menu labels = %q, want %q", got, want)
	}
}
