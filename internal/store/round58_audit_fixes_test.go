package store

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"kankan/internal/model"
)

// round58Payload builds a fully-populated version-1 backup payload so tests only have to
// describe the section they care about.
func round58Payload(mod func(*BackupPayload)) BackupPayload {
	p := BackupPayload{
		Version:            currentBackupVersion,
		ExportedAt:         time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
		Settings:           map[string]string{},
		Configs:            []*model.Config{},
		Favorites:          []model.Favorite{},
		UserProxies:        []model.UserProxy{},
		FusionCalibrations: []model.FusionCalibration{},
		RecentlyPlayed:     []model.RecentlyPlay{},
		PlaybackProgress:   []model.PlaybackProgress{},
	}
	if mod != nil {
		mod(&p)
	}
	return p
}

func round58Marshal(t *testing.T, p BackupPayload) []byte {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal backup payload: %v", err)
	}
	return raw
}

// round58SeedMutableState persists one config, one favorite and one user setting so every
// rejected import can be checked for "nothing was wiped".
func round58SeedMutableState(t *testing.T, st *Store) {
	t.Helper()
	if err := st.SaveAndSelectConfig(&model.Config{
		ID:        "cfg-keep",
		Title:     "保留配置",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://keep.example/list.m3u",
	}); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	favCh := model.Channel{
		model.KeyName: "保留收藏",
		model.KeyURL:  "http://keep.example/live.m3u8",
	}
	if err := st.UpdateFavorite("", model.Favorite{
		Key:       favCh.Clone().RecomputeKey(),
		Channel:   favCh,
		CreatedAt: time.Unix(1700000000, 0),
	}); err != nil {
		t.Fatalf("seed favorite: %v", err)
	}
	if err := st.SetSetting("user.theme", "dark"); err != nil {
		t.Fatalf("seed setting: %v", err)
	}
}

func round58AssertStateIntact(t *testing.T, st *Store) {
	t.Helper()
	if cfg, err := st.GetConfig("cfg-keep"); err != nil || cfg.Title != "保留配置" {
		t.Fatalf("config was lost after rejected import: cfg=%+v err=%v", cfg, err)
	}
	favs, err := st.ListFavorites()
	if err != nil || len(favs) != 1 {
		t.Fatalf("favorite was lost after rejected import: len=%d err=%v", len(favs), err)
	}
	if v, ok, err := st.GetSetting("user.theme"); err != nil || !ok || v != "dark" {
		t.Fatalf("setting was lost after rejected import: v=%q ok=%v err=%v", v, ok, err)
	}
}

func TestRound58BackupRejectsNullRequiredSections(t *testing.T) {
	const head = `{"version": 1, "exportedAt": "2026-02-01T00:00:00Z", `
	cases := []struct {
		name    string
		section string
		raw     string
	}{
		{
			name:    "configs",
			section: "configs",
			raw:     head + `"settings": {}, "configs": null, "favorites": [], "userProxies": []}`,
		},
		{
			name:    "favorites",
			section: "favorites",
			raw:     head + `"settings": {}, "configs": [], "favorites": null, "userProxies": []}`,
		},
		{
			name:    "settings",
			section: "settings",
			raw:     head + `"settings": null, "configs": [], "favorites": [], "userProxies": []}`,
		},
		{
			name:    "userProxies",
			section: "userProxies",
			raw:     head + `"settings": {}, "configs": [], "favorites": [], "userProxies": null}`,
		},
		{
			name:    "version",
			section: "version",
			raw:     `{"version": null, "exportedAt": "2026-02-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [], "userProxies": []}`,
		},
		{
			name:    "fusionCalibrations",
			section: "fusionCalibrations",
			raw:     head + `"settings": {}, "configs": [], "favorites": [], "userProxies": [], "fusionCalibrations": null}`,
		},
		{
			name:    "recentlyPlayed",
			section: "recentlyPlayed",
			raw:     head + `"settings": {}, "configs": [], "favorites": [], "userProxies": [], "recentlyPlayed": null}`,
		},
		{
			name:    "playbackProgress",
			section: "playbackProgress",
			raw:     head + `"settings": {}, "configs": [], "favorites": [], "userProxies": [], "playbackProgress": null}`,
		},
		{
			name:    "browserBookmarks",
			section: "browserBookmarks",
			raw:     head + `"settings": {}, "configs": [], "favorites": [], "userProxies": [], "browserBookmarks": null}`,
		},
	}
	for _, tc := range cases {
		t.Run("replace_"+tc.name, func(t *testing.T) {
			st, err := Open(":memory:")
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer st.Close()
			round58SeedMutableState(t, st)

			_, err = st.ImportBackup([]byte(tc.raw), BackupRestoreReplace)
			if err == nil {
				t.Fatalf("ImportBackup accepted null %q section", tc.section)
			}
			if !strings.Contains(err.Error(), tc.section) {
				t.Fatalf("error should name the section %q, got: %v", tc.section, err)
			}
			round58AssertStateIntact(t, st)
		})
	}

	// Merge mode must reject the same payloads; a null section is never a valid backup.
	for _, mode := range []BackupRestoreMode{BackupRestoreMerge} {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()
		round58SeedMutableState(t, st)
		raw := head + `"settings": {}, "configs": null, "favorites": [], "userProxies": []}`
		if _, err := st.ImportBackup([]byte(raw), mode); err == nil {
			t.Fatalf("ImportBackup(%s) accepted null configs", mode)
		}
		round58AssertStateIntact(t, st)
	}
}

func TestRound58BackupAcceptsExplicitlyEmptyRequiredSections(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	round58SeedMutableState(t, st)

	raw := []byte(`{"version": 1, "exportedAt": "2026-02-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [], "userProxies": []}`)
	summary, err := st.ImportBackup(raw, BackupRestoreReplace)
	if err != nil {
		t.Fatalf("empty sections must remain a valid restore: %v", err)
	}
	if summary.Configs != 0 || summary.Favorites != 0 || summary.Settings != 0 || summary.UserProxies != 0 {
		t.Fatalf("unexpected summary for empty backup: %+v", summary)
	}
	if cfgs, err := st.ListConfigs(); err != nil || len(cfgs) != 0 {
		t.Fatalf("replace restore with empty sections must clear configs, got %d err=%v", len(cfgs), err)
	}
	if favs, err := st.ListFavorites(); err != nil || len(favs) != 0 {
		t.Fatalf("replace restore with empty sections must clear favorites, got %d err=%v", len(favs), err)
	}
	if settings, err := st.ListSettings(); err != nil || len(settings) != 0 {
		t.Fatalf("replace restore with empty sections must clear settings, got %v err=%v", settings, err)
	}
}

func TestRound58BackupRejectsMissingOrInvalidExportedAt(t *testing.T) {
	const rest = `"settings": {}, "configs": [], "favorites": [], "userProxies": []}`
	cases := []struct {
		name string
		raw  string
	}{
		{name: "missing", raw: `{"version": 1, ` + rest},
		{name: "null", raw: `{"version": 1, "exportedAt": null, ` + rest},
		{name: "zero_time", raw: `{"version": 1, "exportedAt": "0001-01-01T00:00:00Z", ` + rest},
		{name: "empty_string", raw: `{"version": 1, "exportedAt": "", ` + rest},
		{name: "garbage", raw: `{"version": 1, "exportedAt": "not-a-timestamp", ` + rest},
		{name: "numeric", raw: `{"version": 1, "exportedAt": 1700000000, ` + rest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Open(":memory:")
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer st.Close()
			round58SeedMutableState(t, st)

			if _, err := st.ImportBackup([]byte(tc.raw), BackupRestoreReplace); err == nil {
				t.Fatalf("ImportBackup accepted %s exportedAt", tc.name)
			}
			round58AssertStateIntact(t, st)
		})
	}
}

// TestRound58StaleCASRejectedAfterReplaceRestoreReintroducesConfig reproduces Codex #1 P1-1:
// a write prepared against rev 1 must stay stale when a replace restore deletes the config
// and a second replace restore reintroduces the same ID.
func TestRound58StaleCASRejectedAfterReplaceRestoreReintroducesConfig(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	orig := &model.Config{
		ID:        "cfg-rev",
		Title:     "原始配置",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://rev.example/original.m3u",
	}
	if err := st.SaveAndSelectConfig(orig); err != nil {
		t.Fatalf("SaveAndSelectConfig: %v", err)
	}
	staleRev, err := st.GetConfigRev("cfg-rev")
	if err != nil {
		t.Fatalf("GetConfigRev: %v", err)
	}
	if staleRev != 1 {
		t.Fatalf("seed rev = %d, want 1", staleRev)
	}

	// An in-flight refresh prepared before any restore: expected rev is 1.
	stalePrep, err := PrepareConfigSave(&model.Config{
		ID:        "cfg-rev",
		Title:     "过期刷新结果",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://rev.example/stale.m3u",
	})
	if err != nil {
		t.Fatalf("PrepareConfigSave stale: %v", err)
	}

	// Replace restore #1 omits cfg-rev entirely: the row is deleted.
	if _, err := st.ImportBackup(round58Marshal(t, round58Payload(nil)), BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup(empty replace): %v", err)
	}
	if _, err := st.GetConfig("cfg-rev"); err == nil {
		t.Fatal("cfg-rev should have been deleted by the empty replace restore")
	}

	// Replace restore #2 reintroduces the same ID from a backup that carries no rev (rev is
	// not serialized). It must receive a revision above every revision ever issued.
	if _, err := st.ImportBackup(round58Marshal(t, round58Payload(func(p *BackupPayload) {
		p.Configs = []*model.Config{{
			ID:        "cfg-rev",
			Title:     "备份恢复配置",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "https://rev.example/restored.m3u",
			Selected:  true,
		}}
	})), BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup(restore): %v", err)
	}

	restored, err := st.GetConfig("cfg-rev")
	if err != nil {
		t.Fatalf("GetConfig after restore: %v", err)
	}
	if restored.Rev <= staleRev {
		t.Fatalf("restored rev = %d, want strictly above stale rev %d", restored.Rev, staleRev)
	}
	if restored.RemoteURL != "https://rev.example/restored.m3u" {
		t.Fatalf("restored URL = %q", restored.RemoteURL)
	}

	if _, err := st.SavePreparedConfigCAS(stalePrep, staleRev); !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("stale CAS (rev=%d) err = %v, want ErrConfigConflict", staleRev, err)
	}
	still, err := st.GetConfig("cfg-rev")
	if err != nil || still.RemoteURL != "https://rev.example/restored.m3u" {
		t.Fatalf("stale CAS overwrote the restored config: cfg=%+v err=%v", still, err)
	}

	// The persistent sequence survived the replace (which clears kv_settings) and every
	// write kept it at or above the highest revision in use.
	seqRaw, ok, err := st.GetSetting(configRevSeqKey)
	if err != nil || !ok {
		t.Fatalf("persistent rev sequence missing after replace restores: ok=%v err=%v", ok, err)
	}
	if seqRaw != "" && !round58ParseIntGE(t, seqRaw, restored.Rev) {
		t.Fatalf("rev sequence %q is below restored rev %d", seqRaw, restored.Rev)
	}

	// The internal key is store bookkeeping and never leaks into an exported backup.
	exported, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	if strings.Contains(string(exported), configRevSeqKey) {
		t.Fatal("ExportBackup leaked the internal config rev sequence")
	}

	// A fresh CAS against the post-restore rev succeeds and advances it by exactly one.
	fresh := *restored
	fresh.Title = "恢复后刷新"
	freshPrep, err := PrepareConfigSave(&fresh)
	if err != nil {
		t.Fatalf("PrepareConfigSave fresh: %v", err)
	}
	nextRev, err := st.SavePreparedConfigCAS(freshPrep, restored.Rev)
	if err != nil {
		t.Fatalf("fresh CAS after restore: %v", err)
	}
	if nextRev != restored.Rev+1 {
		t.Fatalf("fresh CAS rev = %d, want %d", nextRev, restored.Rev+1)
	}

	// A backup cannot smuggle the internal key in to lower the sequence. Replace mode is the
	// most destructive import, so it also proves the sequence survives a full wipe.
	beforeSeq, _, err := st.GetSetting(configRevSeqKey)
	if err != nil {
		t.Fatalf("GetSetting before internal-key restore: %v", err)
	}
	if _, err := st.ImportBackup(round58Marshal(t, round58Payload(func(p *BackupPayload) {
		p.Settings = map[string]string{configRevSeqKey: "0"}
	})), BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup(internal key): %v", err)
	}
	afterSeq, _, err := st.GetSetting(configRevSeqKey)
	if err != nil {
		t.Fatalf("GetSetting after internal-key restore: %v", err)
	}
	if afterSeq != beforeSeq {
		t.Fatalf("restore lowered internal rev sequence: before=%q after=%q", beforeSeq, afterSeq)
	}
}

// round58ParseIntGE reports whether raw is a decimal integer at least want.
func round58ParseIntGE(t *testing.T, raw string, want int64) bool {
	t.Helper()
	got, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return false
	}
	return got >= want
}

func TestRound58UpdateFavoriteChecked(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	baseCh := model.Channel{
		model.KeyName:       "频道甲",
		model.KeyURL:        "http://fav.example/a.m3u8",
		model.KeyTvgLogo:    "https://logo.example/a.png",
		model.KeyGroupTitle: "新闻",
	}
	seed := model.Favorite{
		Key:       baseCh.Clone().RecomputeKey(),
		Channel:   baseCh,
		CreatedAt: time.Unix(1700000100, 0),
	}
	if err := st.UpdateFavorite("", seed); err != nil {
		t.Fatalf("seed favorite: %v", err)
	}
	loaded := round58OnlyFavorite(t, st)

	// 1. Matching snapshot succeeds and persists the edit.
	updated := loaded
	updated.Channel = loaded.Channel.Clone()
	updated.Channel[model.KeyTvgLogo] = "https://logo.example/a-new.png"
	got, err := st.UpdateFavoriteChecked(loaded.Key, loaded, updated)
	if err != nil {
		t.Fatalf("UpdateFavoriteChecked(matching snapshot): %v", err)
	}
	if got.Key != loaded.Key || got.Channel[model.KeyTvgLogo] != "https://logo.example/a-new.png" {
		t.Fatalf("unexpected returned favorite: %+v", got)
	}
	afterEdit := round58OnlyFavorite(t, st)
	if afterEdit.Channel[model.KeyTvgLogo] != "https://logo.example/a-new.png" {
		t.Fatalf("edit not persisted: %+v", afterEdit.Channel)
	}

	// 2. A concurrent backup restore that changes the logo must make the open editor stale.
	expected := round58OnlyFavorite(t, st)
	restoredCh := expected.Channel.Clone()
	delete(restoredCh, model.KeyEntryID)
	delete(restoredCh, model.KeyChannelKey)
	restoredCh[model.KeyTvgLogo] = "https://logo.example/restored.png"
	if _, err := st.ImportBackup(round58Marshal(t, round58Payload(func(p *BackupPayload) {
		p.Favorites = []model.Favorite{{
			Key:       restoredCh.Clone().RecomputeKey(),
			Channel:   restoredCh,
			Seq:       expected.Seq,
			CreatedAt: expected.CreatedAt,
		}}
	})), BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup(favorite restore): %v", err)
	}
	stale := expected
	stale.Channel = expected.Channel.Clone()
	stale.Channel[model.KeyName] = "频道甲-编辑"
	if _, err := st.UpdateFavoriteChecked(expected.Key, expected, stale); !errors.Is(err, ErrFavoriteConflict) {
		t.Fatalf("UpdateFavoriteChecked(stale) err = %v, want ErrFavoriteConflict", err)
	}
	afterConflict := round58OnlyFavorite(t, st)
	if afterConflict.Channel[model.KeyTvgLogo] != "https://logo.example/restored.png" {
		t.Fatalf("conflicting edit overwrote the restored favorite: %+v", afterConflict.Channel)
	}

	// 3. A deleted row reports ErrFavoriteNotFound.
	expected = round58OnlyFavorite(t, st)
	if _, err := st.DeleteFavorites([]string{expected.Key}); err != nil {
		t.Fatalf("DeleteFavorites: %v", err)
	}
	if _, err := st.UpdateFavoriteChecked(expected.Key, expected, stale); !errors.Is(err, ErrFavoriteNotFound) {
		t.Fatalf("UpdateFavoriteChecked(deleted) err = %v, want ErrFavoriteNotFound", err)
	}
}

func TestRound58UpdateFavoriteCheckedRenameNeverClobbers(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	chA := model.Channel{
		model.KeyName: "频道甲",
		model.KeyURL:  "http://fav.example/a.m3u8",
	}
	chB := model.Channel{
		model.KeyName: "频道乙",
		model.KeyURL:  "http://fav.example/b.m3u8",
	}
	for _, ch := range []model.Channel{chA, chB} {
		if err := st.UpdateFavorite("", model.Favorite{
			Key:       ch.Clone().RecomputeKey(),
			Channel:   ch,
			CreatedAt: time.Unix(1700000200, 0),
		}); err != nil {
			t.Fatalf("seed favorite %s: %v", ch.Name(), err)
		}
	}
	favs, err := st.ListFavorites()
	if err != nil || len(favs) != 2 {
		t.Fatalf("expected 2 favorites, got %d err=%v", len(favs), err)
	}
	var a, b model.Favorite
	for _, f := range favs {
		switch f.Channel[model.KeyURL] {
		case chA[model.KeyURL]:
			a = f
		case chB[model.KeyURL]:
			b = f
		}
	}
	if a.Key == "" || b.Key == "" {
		t.Fatalf("failed to locate seeded favorites: %+v", favs)
	}

	// Renaming A onto B's identity must be refused, leaving both rows untouched.
	clobber := a
	clobber.Channel = b.Channel.Clone()
	clobber.Key = ""
	if _, err := st.UpdateFavoriteChecked(a.Key, a, clobber); !errors.Is(err, ErrFavoriteConflict) {
		t.Fatalf("rename onto an existing favorite err = %v, want ErrFavoriteConflict", err)
	}
	if got, err := st.ListFavorites(); err != nil || len(got) != 2 {
		t.Fatalf("clobbering rename changed favorite count: %d err=%v", len(got), err)
	}

	// Renaming A to a free identity works and moves the row.
	renamed := a
	renamed.Channel = a.Channel.Clone()
	renamed.Channel[model.KeyName] = "频道甲改名"
	got, err := st.UpdateFavoriteChecked(a.Key, a, renamed)
	if err != nil {
		t.Fatalf("rename to a free identity: %v", err)
	}
	if got.Key == a.Key {
		t.Fatalf("rename did not change the canonical key: %q", got.Key)
	}
	list, err := st.ListFavorites()
	if err != nil || len(list) != 2 {
		t.Fatalf("favorites after rename = %d err=%v", len(list), err)
	}
	found := false
	for _, f := range list {
		if f.Key == a.Key {
			t.Fatalf("old favorite row still present after rename: %+v", f)
		}
		if f.Key == got.Key && f.Channel[model.KeyName] == "频道甲改名" {
			found = true
		}
	}
	if !found {
		t.Fatalf("renamed favorite missing: %+v", list)
	}
}

func round58OnlyFavorite(t *testing.T, st *Store) model.Favorite {
	t.Helper()
	favs, err := st.ListFavorites()
	if err != nil {
		t.Fatalf("ListFavorites: %v", err)
	}
	if len(favs) != 1 {
		t.Fatalf("expected exactly 1 favorite, got %d: %+v", len(favs), favs)
	}
	return favs[0]
}

func TestRound58ListConfigSummariesSkipsChannelJSON(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	channels := []model.Channel{
		{model.KeyName: "一", model.KeyURL: "http://sum.example/1.m3u8", model.KeyGroupTitle: "新闻"},
		{model.KeyName: "二", model.KeyURL: "http://sum.example/2.m3u8", model.KeyGroupTitle: "体育"},
		{model.KeyName: "三", model.KeyURL: "http://sum.example/3.m3u8", model.KeyGroupTitle: "新闻"},
	}
	cfg := &model.Config{
		ID:              "cfg-summary",
		Title:           "汇总配置",
		Type:            model.ConfigTypeRemote,
		RemoteURL:       "https://sum.example/list.m3u",
		Channels:        channels,
		CategoryList:    []string{"新闻", "体育"},
		BanCategoryList: []string{"体育"},
		Seq:             3,
		RefreshInterval: 120,
	}
	if err := st.SaveAndSelectConfig(cfg); err != nil {
		t.Fatalf("SaveAndSelectConfig: %v", err)
	}
	full, err := st.GetConfig("cfg-summary")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}

	summaries, err := st.ListConfigSummaries()
	if err != nil {
		t.Fatalf("ListConfigSummaries: %v", err)
	}
	if len(summaries) != 1 {
		t.Fatalf("summary count = %d, want 1", len(summaries))
	}
	got := summaries[0]
	if got.Channels != nil {
		t.Fatalf("summary decoded %d channels, want nil", len(got.Channels))
	}
	if got.ChannelCount != 3 {
		t.Fatalf("summary ChannelCount = %d, want 3", got.ChannelCount)
	}
	if len(got.CategoryList) != 2 || got.CategoryList[0] != "新闻" || got.CategoryList[1] != "体育" {
		t.Fatalf("summary CategoryList = %+v", got.CategoryList)
	}
	if len(got.BanCategoryList) != 1 || got.BanCategoryList[0] != "体育" {
		t.Fatalf("summary BanCategoryList = %+v", got.BanCategoryList)
	}
	if !got.Selected || got.Archive || got.Invalid {
		t.Fatalf("summary flags mismatch: selected=%v archive=%v invalid=%v", got.Selected, got.Archive, got.Invalid)
	}
	if got.Rev != full.Rev || got.Seq != full.Seq || got.RefreshInterval != full.RefreshInterval {
		t.Fatalf("summary metadata drift: summary rev=%d seq=%d interval=%d, full rev=%d seq=%d interval=%d",
			got.Rev, got.Seq, got.RefreshInterval, full.Rev, full.Seq, full.RefreshInterval)
	}
	if got.Title != "汇总配置" || got.RemoteURL != "https://sum.example/list.m3u" || got.Type != model.ConfigTypeRemote {
		t.Fatalf("summary identity fields mismatch: %+v", got)
	}

	// ListConfigs keeps returning channels for existing callers.
	all, err := st.ListConfigs()
	if err != nil || len(all) != 1 || len(all[0].Channels) != 3 {
		t.Fatalf("ListConfigs regression: len=%d err=%v", len(all), err)
	}
}

func TestRound58ToggleFavoriteFastPathRoundTripAndLegacyFallback(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ch := model.Channel{
		model.KeyName: "快速收藏",
		model.KeyURL:  "http://fav.example/quick.m3u8",
	}
	added, err := st.ToggleFavorite(ch)
	if err != nil || !added {
		t.Fatalf("ToggleFavorite add: added=%v err=%v", added, err)
	}
	if favs, err := st.ListFavorites(); err != nil || len(favs) != 1 {
		t.Fatalf("favorites after add = %d err=%v", len(favs), err)
	}
	added, err = st.ToggleFavorite(ch)
	if err != nil || added {
		t.Fatalf("ToggleFavorite remove: added=%v err=%v", added, err)
	}
	if favs, err := st.ListFavorites(); err != nil || len(favs) != 0 {
		t.Fatalf("favorites after remove = %d err=%v", len(favs), err)
	}

	// A legacy row whose SQL key is not canonical is canonicalized by the startup migration
	// (a store already at storeSchemaVersion deliberately skips that pass on Open), after which
	// the primary-key fast path removes it.
	legacyCh := model.Channel{
		model.KeyName: "旧行频道",
		model.KeyURL:  "http://legacy.example/9.m3u8",
	}
	legacyJSON, err := json.Marshal(legacyCh)
	if err != nil {
		t.Fatalf("marshal legacy channel: %v", err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES ('legacy-row-key', ?, 0, 100)`,
		string(legacyJSON),
	); err != nil {
		t.Fatalf("insert legacy favorite: %v", err)
	}
	canonical, err := st.migrateFavoriteKeys()
	if err != nil {
		t.Fatalf("migrateFavoriteKeys: %v", err)
	}
	st.favKeysCanonical = canonical
	added, err = st.ToggleFavorite(legacyCh)
	if err != nil || added {
		t.Fatalf("ToggleFavorite legacy removal: added=%v err=%v", added, err)
	}
	if favs, err := st.ListFavorites(); err != nil || len(favs) != 0 {
		t.Fatalf("legacy favorite not removed: %d err=%v", len(favs), err)
	}

	// The caller's raw key is a primary-key match when it differs from the recomputed key.
	rawCh := model.Channel{
		model.KeyName:       "原始键频道",
		model.KeyURL:        "http://legacy.example/raw.m3u8",
		model.KeyChannelKey: "raw-stored-key",
	}
	rawJSON, err := json.Marshal(rawCh)
	if err != nil {
		t.Fatalf("marshal raw channel: %v", err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 0, 200)`,
		"raw-stored-key", string(rawJSON),
	); err != nil {
		t.Fatalf("insert raw-key favorite: %v", err)
	}
	added, err = st.ToggleFavorite(rawCh)
	if err != nil || added {
		t.Fatalf("ToggleFavorite raw-key removal: added=%v err=%v", added, err)
	}
	if favs, err := st.ListFavorites(); err != nil || len(favs) != 0 {
		t.Fatalf("raw-key favorite not removed: %d err=%v", len(favs), err)
	}
}

func TestRound58DeleteUserProxyWithRevsEscapesLikeMetacharacters(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// The ID contains every LIKE metacharacter: backslash needs escaping once ESCAPE is
	// declared, '_' and '%' would otherwise match unrelated rows.
	proxyID := `p\_x%`
	if _, err := st.SaveUserProxy(model.UserProxy{
		ID: proxyID, Name: "特殊代理", Type: "HTTP", Host: "127.0.0.1", Port: "8080",
	}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}

	embedded := model.Channel{
		model.KeyName:          "内嵌代理",
		model.KeyURL:           "http://proxy.example/embed.m3u8",
		model.KeySourceProxyID: proxyID,
	}
	embedded.SetSubChannels([]model.Channel{{
		model.KeyName:          "子线路",
		model.KeyURL:           "http://proxy.example/sub.m3u8",
		model.KeySourceProxyID: proxyID,
	}})
	decoy := model.Channel{
		model.KeyName:          "干扰频道",
		model.KeyURL:           "http://proxy.example/decoy.m3u8",
		model.KeySourceProxyID: "p_x%",
	}

	mustSave := func(cfg *model.Config) {
		t.Helper()
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatalf("SaveConfig %s: %v", cfg.ID, err)
		}
	}
	mustSave(&model.Config{ID: "cfg-bound", Title: "绑定代理", Type: model.ConfigTypeRemote, ProxyID: proxyID,
		Channels: []model.Channel{{model.KeyName: "普通", model.KeyURL: "http://proxy.example/plain.m3u8"}}})
	mustSave(&model.Config{ID: "cfg-embed", Title: "内嵌引用", Type: model.ConfigTypeRemote,
		Channels: []model.Channel{embedded}})
	mustSave(&model.Config{ID: "cfg-decoy", Title: "干扰", Type: model.ConfigTypeRemote,
		Channels: []model.Channel{decoy}})

	decoyBefore, err := st.GetConfig("cfg-decoy")
	if err != nil {
		t.Fatalf("GetConfig decoy: %v", err)
	}

	// Favorites and recently played snapshots that embed the proxy ID are scrubbed too.
	if err := st.UpdateFavorite("", model.Favorite{
		Key:       embedded.Clone().RecomputeKey(),
		Channel:   embedded.Clone(),
		CreatedAt: time.Unix(1700000300, 0),
	}); err != nil {
		t.Fatalf("seed favorite: %v", err)
	}
	if err := st.RecordRecentlyPlayed("cfg-embed", embedded.Clone(), 10); err != nil {
		t.Fatalf("RecordRecentlyPlayed: %v", err)
	}

	updatedRevs, err := st.DeleteUserProxyWithRevs(proxyID)
	if err != nil {
		t.Fatalf("DeleteUserProxyWithRevs: %v", err)
	}
	if _, ok := updatedRevs["cfg-bound"]; !ok {
		t.Fatalf("binding-only config was not updated: %+v", updatedRevs)
	}
	if _, ok := updatedRevs["cfg-embed"]; !ok {
		t.Fatalf("embedding config was not updated: %+v", updatedRevs)
	}
	if _, ok := updatedRevs["cfg-decoy"]; ok {
		t.Fatalf("decoy config must not be touched: %+v", updatedRevs)
	}

	bound, err := st.GetConfig("cfg-bound")
	if err != nil {
		t.Fatalf("GetConfig bound: %v", err)
	}
	if bound.ProxyID != "" {
		t.Fatalf("binding-only config kept proxy ID %q", bound.ProxyID)
	}
	if len(bound.Channels) != 1 || bound.Channels[0].URL() != "http://proxy.example/plain.m3u8" {
		t.Fatalf("binding-only config lost its channels: %+v", bound.Channels)
	}

	emb, err := st.GetConfig("cfg-embed")
	if err != nil {
		t.Fatalf("GetConfig embed: %v", err)
	}
	if len(emb.Channels) != 1 {
		t.Fatalf("embedding config channel count = %d", len(emb.Channels))
	}
	if emb.Channels[0][model.KeySourceProxyID] != "" {
		t.Fatalf("primary channel still references the deleted proxy: %+v", emb.Channels[0])
	}
	for _, sub := range emb.Channels[0].SubChannels() {
		if sub[model.KeySourceProxyID] != "" {
			t.Fatalf("sub-channel still references the deleted proxy: %+v", sub)
		}
	}

	decoyAfter, err := st.GetConfig("cfg-decoy")
	if err != nil {
		t.Fatalf("GetConfig decoy after: %v", err)
	}
	if decoyAfter.Rev != decoyBefore.Rev {
		t.Fatalf("decoy config rev changed: %d -> %d", decoyBefore.Rev, decoyAfter.Rev)
	}
	if decoyAfter.Channels[0][model.KeySourceProxyID] != "p_x%" {
		t.Fatalf("decoy channel was modified: %+v", decoyAfter.Channels[0])
	}

	favs, err := st.ListFavorites()
	if err != nil || len(favs) != 1 {
		t.Fatalf("favorites = %d err=%v", len(favs), err)
	}
	if favs[0].Channel[model.KeySourceProxyID] != "" {
		t.Fatalf("favorite still references the deleted proxy: %+v", favs[0].Channel)
	}
	recent, err := st.ListRecentlyPlayed(10)
	if err != nil || len(recent) != 1 {
		t.Fatalf("recent = %d err=%v", len(recent), err)
	}
	if recent[0].Channel[model.KeySourceProxyID] != "" {
		t.Fatalf("recently played still references the deleted proxy: %+v", recent[0].Channel)
	}
}

func TestRound58SchemaIndexesAndPragmas(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "round58.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	wantIndexes := map[string]string{
		"idx_recently_play_order":      "recently_play",
		"idx_playback_progress_lookup": "playback_progress",
		"idx_favorites_order":          "favorites",
		"idx_browser_bookmarks_active": "browser_bookmarks",
	}
	for name, table := range wantIndexes {
		var gotTable string
		if err := st.db.QueryRow(
			`SELECT tbl_name FROM sqlite_master WHERE type = 'index' AND name = ?`, name,
		).Scan(&gotTable); err != nil {
			t.Fatalf("index %s missing: %v", name, err)
		}
		if gotTable != table {
			t.Fatalf("index %s is on %q, want %q", name, gotTable, table)
		}
	}

	var journalMode string
	if err := st.db.QueryRow(`PRAGMA journal_mode`).Scan(&journalMode); err != nil || strings.ToLower(journalMode) != "wal" {
		t.Fatalf("journal_mode = %q err=%v, want wal", journalMode, err)
	}
	var synchronous int
	if err := st.db.QueryRow(`PRAGMA synchronous`).Scan(&synchronous); err != nil || synchronous != 1 {
		t.Fatalf("synchronous = %d err=%v, want 1 (NORMAL)", synchronous, err)
	}
	var tempStore int
	if err := st.db.QueryRow(`PRAGMA temp_store`).Scan(&tempStore); err != nil || tempStore != 2 {
		t.Fatalf("temp_store = %d err=%v, want 2 (MEMORY)", tempStore, err)
	}

	if err := st.SaveConfig(&model.Config{ID: "cfg-pragma", Title: "P", Type: model.ConfigTypeLocal}); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close checkpoints with TRUNCATE, so no large WAL is left behind.
	if info, err := os.Stat(dbPath + "-wal"); err == nil && info.Size() != 0 {
		t.Fatalf("WAL not truncated on Close: %d bytes", info.Size())
	}

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if got, err := reopened.GetConfig("cfg-pragma"); err != nil || got.Title != "P" {
		t.Fatalf("reopen lost config: %+v err=%v", got, err)
	}
}

func TestRound58SetAllCategoriesBannedSkipsChannelJSON(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Persist a config whose channels_json is not even valid JSON: Hide All must rely on the
	// persisted category list and never need to decode the channel payload.
	if _, err := st.db.Exec(`
		INSERT INTO configs (id, title, config_type, channels_json, category_list_json, created_at, updated_at)
		VALUES ('cfg-banned', '禁用分类', 'remote', 'not-json-at-all', '["新闻","体育"]', 1, 1)
	`); err != nil {
		t.Fatalf("insert config fixture: %v", err)
	}

	newRev, next, err := st.SetAllCategoriesBanned("cfg-banned", true)
	if err != nil {
		t.Fatalf("SetAllCategoriesBanned(true): %v", err)
	}
	if len(next) != 2 || next[0] != "新闻" || next[1] != "体育" {
		t.Fatalf("ban list = %+v", next)
	}
	// GetConfig would reject the intentionally undecodable channels_json, so read the row raw.
	var storedRev int64
	var storedBan, storedChannels string
	if err := st.db.QueryRow(
		`SELECT rev, ban_category_list_json, channels_json FROM configs WHERE id = 'cfg-banned'`,
	).Scan(&storedRev, &storedBan, &storedChannels); err != nil {
		t.Fatalf("read banned config row: %v", err)
	}
	var banList []string
	if err := json.Unmarshal([]byte(storedBan), &banList); err != nil {
		t.Fatalf("decode persisted ban list: %v", err)
	}
	if storedRev != newRev || len(banList) != 2 || banList[0] != "新闻" || banList[1] != "体育" {
		t.Fatalf("ban list not persisted: rev=%d want=%d list=%+v", storedRev, newRev, banList)
	}
	if storedChannels != "not-json-at-all" {
		t.Fatalf("SetAllCategoriesBanned rewrote channels_json: %q", storedChannels)
	}

	// Show All needs no channels_json either and clears the list.
	newRev, next, err = st.SetAllCategoriesBanned("cfg-banned", false)
	if err != nil {
		t.Fatalf("SetAllCategoriesBanned(false): %v", err)
	}
	if len(next) != 0 {
		t.Fatalf("show-all returned categories: %+v", next)
	}
	var showAllRev int64
	var showAllBan string
	if err := st.db.QueryRow(
		`SELECT rev, ban_category_list_json FROM configs WHERE id = 'cfg-banned'`,
	).Scan(&showAllRev, &showAllBan); err != nil {
		t.Fatalf("read show-all config row: %v", err)
	}
	if showAllRev != newRev || showAllBan != "[]" {
		t.Fatalf("show-all not persisted: rev=%d want=%d ban=%q", showAllRev, newRev, showAllBan)
	}
}

func TestRound58ResetSettingsPreservesRevisionSequence(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if err := st.SaveAndSelectConfig(&model.Config{ID: "cfg-reset", Title: "重置", Type: model.ConfigTypeLocal}); err != nil {
		t.Fatalf("SaveAndSelectConfig: %v", err)
	}
	seqBefore, ok, err := st.GetSetting(configRevSeqKey)
	if err != nil || !ok {
		t.Fatalf("rev sequence missing: ok=%v err=%v", ok, err)
	}
	if err := st.SetSetting("user.theme", "light"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}

	if err := st.ResetSettings(); err != nil {
		t.Fatalf("ResetSettings: %v", err)
	}
	settings, err := st.ListSettings()
	if err != nil {
		t.Fatalf("ListSettings: %v", err)
	}
	if len(settings) != 0 {
		t.Fatalf("ResetSettings left user settings: %+v", settings)
	}
	seqAfter, ok, err := st.GetSetting(configRevSeqKey)
	if err != nil || !ok || seqAfter != seqBefore {
		t.Fatalf("ResetSettings changed rev sequence: before=%q after=%q ok=%v err=%v", seqBefore, seqAfter, ok, err)
	}
}
