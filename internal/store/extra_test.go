package store

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestPlaybackProgressPrunesOldestCheckpoints(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Seed an oversized database as an older build could leave it.
	if _, err := st.db.Exec(`WITH RECURSIVE seq(n) AS (
		VALUES (1) UNION ALL SELECT n+1 FROM seq WHERE n < ?
	)
	INSERT INTO playback_progress (id, position_sec, updated_at)
	SELECT 'saved-' || n, 1, n FROM seq`, maxPlaybackProgressEntries+1); err != nil {
		t.Fatal(err)
	}
	newest := model.PlaybackProgress{ID: "newest", Kind: "local", PositionSec: 30, UpdatedAt: time.Unix(maxPlaybackProgressEntries+2, 0)}
	if err := st.SavePlaybackProgress(newest); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM playback_progress`).Scan(&count); err != nil || count != maxPlaybackProgressEntries {
		t.Fatalf("checkpoint count = %d, err=%v", count, err)
	}
	for id, want := range map[string]bool{"saved-1": false, "saved-2": false, "saved-3": true, newest.ID: true} {
		if _, present, err := st.GetPlaybackProgress(id); err != nil || present != want {
			t.Errorf("checkpoint %q present=%t, want %t, err=%v", id, present, want, err)
		}
	}
}

func TestPlaybackProgressPruneRetainsNewestSameSecondInsert(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var column string
	if err := st.db.QueryRow(`SELECT name FROM pragma_index_info('idx_playback_progress_updated')`).Scan(&column); err != nil || column != "updated_at" {
		t.Fatalf("playback progress pruning index column = %q, err = %v", column, err)
	}

	const updatedAt = 1_800_000_000
	if _, err := st.db.Exec(`WITH RECURSIVE seq(n) AS (
		VALUES (1) UNION ALL SELECT n+1 FROM seq WHERE n < ?
	)
	INSERT INTO playback_progress (id, position_sec, updated_at)
	SELECT 'saved-' || n, 1, ? FROM seq`, maxPlaybackProgressEntries, updatedAt); err != nil {
		t.Fatal(err)
	}
	newest := model.PlaybackProgress{ID: "a-newest", Kind: "local", PositionSec: 30, UpdatedAt: time.Unix(updatedAt, 0)}
	if err := st.SavePlaybackProgress(newest); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM playback_progress`).Scan(&count); err != nil || count != maxPlaybackProgressEntries {
		t.Fatalf("checkpoint count = %d, want %d, err = %v", count, maxPlaybackProgressEntries, err)
	}
	for id, want := range map[string]bool{"saved-1": false, "saved-2": true, newest.ID: true} {
		if _, present, err := st.GetPlaybackProgress(id); err != nil || present != want {
			t.Errorf("checkpoint %q present = %t, want %t, err = %v", id, present, want, err)
		}
	}
}

func TestExtraTablesCRUDAndReordering(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// 1. Recently played with maxCount eviction.
	for i := 0; i < 4; i++ {
		ch := model.Channel{
			model.KeyName: "Ch-" + string(rune('A'+i)),
			model.KeyURL:  "http://live.example/" + string(rune('a'+i)) + ".m3u8",
		}
		if err := st.RecordRecentlyPlayed("cfg-1", ch, 3); err != nil {
			t.Fatalf("RecordRecentlyPlayed %d: %v", i, err)
		}
	}
	recents, err := st.ListRecentlyPlayed(10)
	if err != nil || len(recents) != 3 {
		t.Fatalf("expected 3 recent items after trim, got len=%d err=%v", len(recents), err)
	}
	if recents[0].Channel.Name() != "Ch-D" {
		t.Fatalf("expected newest Ch-D first, got %q", recents[0].Channel.Name())
	}
	if err := st.ClearRecentlyPlayed(); err != nil {
		t.Fatalf("ClearRecentlyPlayed: %v", err)
	}
	if after, _ := st.ListRecentlyPlayed(10); len(after) != 0 {
		t.Fatalf("expected 0 recents after clear, got %d", len(after))
	}

	// 2. UserProxy CRUD + Config.ProxyID cleanup on delete.
	savedProxy, err := st.SaveUserProxy(model.UserProxy{
		Name:     "本地 Clash",
		Type:     "SOCKS5",
		Host:     "127.0.0.1",
		Port:     "7890",
		Username: "u",
		Password: "p",
	})
	if err != nil || savedProxy.ID == "" {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	if savedProxy.URLString() != "socks5://u:p@127.0.0.1:7890" {
		t.Fatalf("unexpected proxy URL: %q", savedProxy.URLString())
	}
	cfg := &model.Config{ID: "c-proxy", Title: "P", Type: model.ConfigTypeRemote, ProxyID: savedProxy.ID}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if err := st.DeleteUserProxy(savedProxy.ID); err != nil {
		t.Fatalf("DeleteUserProxy: %v", err)
	}
	gotCfg, _ := st.GetConfig("c-proxy")
	if gotCfg.ProxyID != "" {
		t.Fatalf("expected ProxyID cleared when proxy deleted, got %q", gotCfg.ProxyID)
	}

	// 3. PlaybackProgress & FusionCalibration.
	if err := st.SavePlaybackProgress(model.PlaybackProgress{
		ID: "file:///movie.mp4", Kind: "local", PositionSec: 123.5, DurationSec: 3600,
	}); err != nil {
		t.Fatalf("SavePlaybackProgress: %v", err)
	}
	prog, ok, err := st.GetPlaybackProgress("file:///movie.mp4")
	if err != nil || !ok || prog.PositionSec != 123.5 {
		t.Fatalf("GetPlaybackProgress mismatch: prog=%+v ok=%v err=%v", prog, ok, err)
	}
	if err := st.SaveFusionCalibration(model.FusionCalibration{
		ChannelKey: "ch-key-1", VideoDelayMs: 0, AudioDelayMs: -200,
	}); err != nil {
		t.Fatalf("SaveFusionCalibration: %v", err)
	}
	cal, ok, err := st.GetFusionCalibration("ch-key-1")
	if err != nil || !ok || cal.AudioDelayMs != -200 {
		t.Fatalf("GetFusionCalibration mismatch: cal=%+v ok=%v err=%v", cal, ok, err)
	}

	// 4. Config ban categories + ReorderConfigs + ReorderFavorites.
	newRev, err := st.UpdateConfigBanCategories("c-proxy", []string{"购物", "测试"})
	if err != nil || newRev <= gotCfg.Rev {
		t.Fatalf("UpdateConfigBanCategories failed: rev=%d err=%v", newRev, err)
	}
	gotCfg2, _ := st.GetConfig("c-proxy")
	if len(gotCfg2.BanCategoryList) != 2 || gotCfg2.BanCategoryList[0] != "购物" {
		t.Fatalf("ban category list not persisted: %+v", gotCfg2.BanCategoryList)
	}

	cfgB := &model.Config{ID: "c-second", Title: "B", Type: model.ConfigTypeLocal, Seq: 1}
	_ = st.SaveConfig(cfgB)
	if err := st.ReorderConfigs([]string{"c-second", "c-proxy"}); err != nil {
		t.Fatalf("ReorderConfigs: %v", err)
	}
	list, _ := st.ListConfigs()
	if len(list) != 2 || list[0].ID != "c-second" || list[1].ID != "c-proxy" {
		t.Fatalf("unexpected config order: %+v", list)
	}

	// 5. Deep link parsing smoke check.
	dl, err := model.ParseDeepLink("aptv://xtream?url=http://panel.example:8080&username=alice&password=pw&title=MyXtream")
	if err != nil || dl.Type != model.ConfigTypeXtream || dl.Username != "alice" || dl.Title != "MyXtream" {
		t.Fatalf("ParseDeepLink xtream failed: dl=%+v err=%v", dl, err)
	}
}

func TestRecordRecentlyPlayedLegacySequence(t *testing.T) {
	for _, test := range []struct {
		name string
		seq  any
		want int64
	}{
		{"max integer wraps", int64(math.MaxInt64), math.MinInt64},
		{"fractional value rolls back", 1.5, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			st, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if _, err := st.db.Exec(`INSERT INTO recently_play (key, channel_json, seq, played_at) VALUES ('legacy', '{}', ?, 0)`, test.seq); err != nil {
				t.Fatal(err)
			}
			ch := model.Channel{model.KeyName: "News", model.KeyURL: "https://example.com/news"}
			err = st.RecordRecentlyPlayed("source", ch, 10)
			if test.want == 0 {
				if err == nil {
					t.Fatal("recording with a fractional sequence succeeded")
				}
				var count int
				if err := st.db.QueryRow(`SELECT COUNT(*) FROM recently_play`).Scan(&count); err != nil || count != 1 {
					t.Fatalf("history after failed recording: count = %d, err = %v", count, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var seq int64
			if err := st.db.QueryRow(`SELECT seq FROM recently_play WHERE key = ?`, ch.Key()).Scan(&seq); err != nil || seq != test.want {
				t.Fatalf("sequence = %d, err = %v, want %d", seq, err, test.want)
			}
		})
	}
}

func TestDeleteProxyFromNestedSnapshots(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const id = "代理-\"office\""
	if _, err := st.SaveUserProxy(model.UserProxy{ID: id, Host: "proxy.example", Port: "8080"}); err != nil {
		t.Fatal(err)
	}
	leaf := model.Channel{model.KeyURL: "https://example.com/leaf", model.KeySourceProxyID: id}
	middle := model.Channel{model.KeyURL: "https://example.com/middle"}
	middle.SetSubChannels([]model.Channel{leaf})
	root := model.Channel{model.KeyURL: "https://example.com/main"}
	root.SetSubChannels([]model.Channel{middle})
	cfg := &model.Config{Title: "News", Channels: []model.Channel{root}, LastPlay: root}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ToggleFavorite(root); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordRecentlyPlayed(cfg.ID, root, 5); err != nil {
		t.Fatal(err)
	}
	revs, err := st.DeleteUserProxyWithRevs(id)
	if err != nil {
		t.Fatal(err)
	}
	if revs[cfg.ID] <= cfg.Rev {
		t.Errorf("config revision did not advance: %v", revs)
	}
	got, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	favs, err := st.ListFavorites()
	if err != nil || len(favs) != 1 {
		t.Fatalf("favorites: %v, %v", favs, err)
	}
	history, err := st.ListRecentlyPlayed(5)
	if err != nil || len(history) != 1 {
		t.Fatalf("history: %v, %v", history, err)
	}
	for name, ch := range map[string]model.Channel{"channel": got.Channels[0], "last play": got.LastPlay, "favorite": favs[0].Channel, "history": history[0].Channel} {
		gotLeaf := ch.SubChannels()[0].SubChannels()[0]
		if gotLeaf.URL() != leaf.URL() || gotLeaf[model.KeySourceProxyID] != "" {
			t.Errorf("%s nested route = %v", name, gotLeaf)
		}
	}
}

func TestSaveUserProxyUpdateReturnsOriginalCreationTime(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := model.UserProxy{ID: "proxy", Name: "News", Host: "proxy.example", Port: "8080", CreatedAt: time.Unix(100, 1234)}
	inserted, err := st.SaveUserProxy(p)
	if err != nil {
		t.Fatal(err)
	}
	if !inserted.CreatedAt.Equal(time.Unix(100, 0)) {
		t.Errorf("insert returned timestamp finer than storage precision: %v", inserted.CreatedAt)
	}
	p.Name = "Sports"
	p.CreatedAt = time.Time{}
	updated, err := st.SaveUserProxy(p)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := st.ListUserProxies()
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored proxies = %v, err = %v", stored, err)
	}
	if !updated.CreatedAt.Equal(stored[0].CreatedAt) || updated.Name != stored[0].Name {
		t.Fatalf("saved proxy = %v, stored = %v", updated, stored[0])
	}
}

func TestSaveUserProxyClearsStaleCachedSelectedAddress(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	saved, err := st.SaveUserProxy(model.UserProxy{
		ID: "proxy-rotate", Name: "出口", Type: "HTTP",
		Host: "127.0.0.1", Port: "7890", Username: "alice", Password: "old-pw",
	})
	if err != nil {
		t.Fatal(err)
	}
	blob := `{"appearance":"深色","selectProxyID":"` + saved.ID + `","useCustomProxy":true,"customProxyAddr":"` + saved.URLString() + `"}`
	// Seed a legacy cache directly to exercise the rotation repair.
	if _, err := st.db.Exec("INSERT INTO kv_settings (k, v) VALUES (?, ?)", uiStateSettingKey, blob); err != nil {
		t.Fatal(err)
	}
	// While the cache matches the row, export folds it away and succeeds.
	if _, err := st.ExportBackup(); err != nil {
		t.Fatalf("export before rotation: %v", err)
	}

	rotated := saved
	rotated.Password = "new-pw"
	if _, err := st.SaveUserProxy(rotated); err != nil {
		t.Fatal(err)
	}
	raw, ok, err := st.GetSetting(uiStateSettingKey)
	if err != nil || !ok {
		t.Fatalf("ui_state_v1 = (%q, %t, %v)", raw, ok, err)
	}
	if strings.Contains(raw, "old-pw") {
		t.Fatalf("rotated-out credential stayed in the cached address: %s", raw)
	}
	if !strings.Contains(raw, `"customProxyAddr":""`) {
		t.Fatalf("cached address was not cleared: %s", raw)
	}
	if !strings.Contains(raw, `"selectProxyID":"proxy-rotate"`) || !strings.Contains(raw, `"appearance":"深色"`) {
		t.Fatalf("clearing the address changed other members: %s", raw)
	}
	if _, err := st.ExportBackup(); err != nil {
		t.Fatalf("export after rotation: %v", err)
	}
}

// TestSaveUserProxyPreservesSupportedTypes covers the TLS-to-plaintext downgrade found in the
// Wave-6 store audit: every supported proxy type must be stored verbatim (so URLString keeps
// https off plaintext http and preserves socks5h's remote-DNS semantics), while an unknown
// non-empty type is rejected instead of being silently rewritten to HTTP.
func TestSaveUserProxyPreservesSupportedTypes(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cases := []struct {
		input, wantType, wantScheme string
	}{
		{"HTTP", "HTTP", "http"},
		{"HTTPS", "HTTPS", "https"},
		{"SOCKS5", "SOCKS5", "socks5"},
		{"SOCKS5H", "SOCKS5H", "socks5h"},
		{" https ", "HTTPS", "https"},
		{"", "HTTP", "http"},
	}
	wantTypes := make(map[string]string, len(cases))
	for i, tc := range cases {
		id := "proxy-" + strconv.Itoa(i)
		wantTypes[id] = tc.wantType
		saved, err := st.SaveUserProxy(model.UserProxy{
			ID: id, Name: tc.wantType, Type: tc.input,
			Host: "proxy.example.com", Port: "8443", Username: "alice", Password: "secret",
		})
		if err != nil {
			t.Fatalf("SaveUserProxy type %q: %v", tc.input, err)
		}
		if saved.Type != tc.wantType {
			t.Errorf("saved type for %q = %q, want %q", tc.input, saved.Type, tc.wantType)
		}
		if url := saved.URLString(); !strings.HasPrefix(url, tc.wantScheme+"://alice:") {
			t.Errorf("URLString for type %q = %q, want a %s:// scheme", tc.input, url, tc.wantScheme)
		}
	}

	stored, err := st.ListUserProxies()
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != len(cases) {
		t.Fatalf("stored proxies = %d, want %d", len(stored), len(cases))
	}
	for _, p := range stored {
		want, ok := wantTypes[p.ID]
		if !ok {
			t.Errorf("unexpected stored proxy %s", p.ID)
			continue
		}
		if p.Type != want {
			t.Errorf("stored proxy %s type = %q, want %q (downgraded?)", p.ID, p.Type, want)
		}
	}

	// Unknown non-empty types must not be coerced to plaintext HTTP.
	if _, err := st.SaveUserProxy(model.UserProxy{
		ID: "proxy-ftp", Type: "FTP", Host: "proxy.example.com", Port: "21",
	}); err == nil {
		t.Fatal("SaveUserProxy accepted an unsupported proxy type")
	}
	if list, err := st.ListUserProxies(); err != nil {
		t.Fatal(err)
	} else if len(list) != len(cases) {
		t.Fatalf("rejected proxy was persisted: %+v", list)
	}
}

func TestUIStateWritesDropRotatedNamedProxyAddress(t *testing.T) {
	st := openBookmarkTestStore(t)
	saved, err := st.SaveUserProxy(model.UserProxy{
		ID: "rotated", Name: "Named", Type: "HTTP", Host: "127.0.0.1",
		Port: "7890", Username: "alice", Password: "old-pw",
	})
	if err != nil {
		t.Fatal(err)
	}
	pending := `{"selectProxyID":"rotated","useCustomProxy":true,"customProxyAddr":"` + saved.URLString() + `"}`
	saved.Password = "new-pw"
	if _, err := st.SaveUserProxy(saved); err != nil {
		t.Fatal(err)
	}
	for _, write := range []struct {
		name string
		save func(string) error
	}{
		{"unconditional", func(raw string) error { return st.SetSetting(uiStateSettingKey, raw) }},
		{"revision checked", func(raw string) error {
			_, err := st.SaveUIStateIfCurrent(st.SettingsVersion(), raw)
			return err
		}},
	} {
		t.Run(write.name, func(t *testing.T) {
			if err := write.save(pending); err != nil {
				t.Fatal(err)
			}
			raw, _, err := st.GetSetting(uiStateSettingKey)
			const want = `{"selectProxyID":"rotated","useCustomProxy":true,"customProxyAddr":""}`
			if err != nil || raw != want {
				t.Fatalf("persisted UI state = %q, %v, want %q", raw, err, want)
			}
			if _, err := st.ExportBackup(); err != nil {
				t.Fatalf("export after saving a pending UI snapshot: %v", err)
			}
			const adHoc = `{"useCustomProxy":true,"customProxyAddr":"http://127.0.0.1:8888"}`
			if err := write.save(adHoc); err != nil {
				t.Fatal(err)
			}
			if raw, _, err := st.GetSetting(uiStateSettingKey); err != nil || raw != adHoc {
				t.Fatalf("ad hoc proxy state = %q, %v, want %q", raw, err, adHoc)
			}
		})
	}
}

func TestDeleteUserProxyClearsUnicodeFoldedUIStateKeys(t *testing.T) {
	st := openBookmarkTestStore(t)
	proxy, err := st.SaveUserProxy(model.UserProxy{
		ID: "named", Name: "Named", Type: "HTTP", Host: "127.0.0.1", Port: "7890",
	})
	if err != nil {
		t.Fatal(err)
	}
	const raw = `{"ſelectProxyID":"named","uſeCustomProxy":true,"cuſtomProxyAddr":"127.0.0.1:7890","theme":"dark"}`
	if id, ok := effectiveSelectedProxyID(raw); !ok || id != proxy.ID {
		t.Fatalf("fixture selects %q (valid %t), want %q", id, ok, proxy.ID)
	}
	if _, err := st.db.Exec("INSERT INTO kv_settings (k, v) VALUES (?, ?)", uiStateSettingKey, raw); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteUserProxy(proxy.ID); err != nil {
		t.Fatal(err)
	}
	const want = `{"ſelectProxyID":"","uſeCustomProxy":false,"cuſtomProxyAddr":"","theme":"dark"}`
	if got, _, err := st.GetSetting(uiStateSettingKey); err != nil || got != want {
		t.Fatalf("UI state after deletion = %q, %v, want %q", got, err, want)
	}
}

// TestDeleteUserProxyStreamsRowsAndSkipsUnchangedChannelsJSON covers the
// streamed scrub: a metadata-only proxy binding must bump its revision without
// rewriting channels_json, a real channel binding must rewrite it, and a
// false-positive text match (the ID inside an unrelated URL) must leave the
// config untouched.
func TestDeleteUserProxyStreamsRowsAndSkipsUnchangedChannelsJSON(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const proxyID = "px1"
	if _, err := st.SaveUserProxy(model.UserProxy{ID: proxyID, Host: "proxy.example", Port: "8080"}); err != nil {
		t.Fatal(err)
	}

	metadataOnly := &model.Config{
		ID: "cfg-metadata", Title: "Metadata", Type: model.ConfigTypeLocal,
		ProxyID:  proxyID,
		Channels: []model.Channel{{model.KeyName: "Plain", model.KeyURL: "https://example.com/plain"}},
	}
	boundChannel := &model.Config{
		ID: "cfg-bound", Title: "Bound", Type: model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyName: "Proxied", model.KeyURL: "https://example.com/proxied", model.KeySourceProxyID: proxyID}},
	}
	falsePositive := &model.Config{
		ID: "cfg-substring", Title: "Substring", Type: model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyName: "Other", model.KeyURL: "https://example.com/px1/live"}},
	}
	for _, cfg := range []*model.Config{metadataOnly, boundChannel, falsePositive} {
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
	}
	var metadataRawBefore string
	if err := st.db.QueryRow(`SELECT channels_json FROM configs WHERE id = 'cfg-metadata'`).Scan(&metadataRawBefore); err != nil {
		t.Fatal(err)
	}

	for _, ddl := range []string{
		`CREATE TABLE channels_writes (id TEXT)`,
		`CREATE TABLE rev_writes (id TEXT)`,
		`CREATE TRIGGER record_channels_writes AFTER UPDATE OF channels_json ON configs
		 BEGIN INSERT INTO channels_writes VALUES (NEW.id); END`,
		`CREATE TRIGGER record_rev_writes AFTER UPDATE OF rev ON configs
		 BEGIN INSERT INTO rev_writes VALUES (NEW.id); END`,
	} {
		if _, err := st.db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	changedIDs := func(table string) []string {
		t.Helper()
		rows, err := st.db.Query(`SELECT id FROM ` + table + ` ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}

	revs, err := st.DeleteUserProxyWithRevs(proxyID)
	if err != nil {
		t.Fatal(err)
	}
	if len(revs) != 2 || revs["cfg-metadata"] == 0 || revs["cfg-bound"] == 0 {
		t.Fatalf("updated revs = %v, want metadata and bound configs only", revs)
	}
	if _, unexpected := revs["cfg-substring"]; unexpected {
		t.Fatalf("false-positive text match bumped a revision: %v", revs)
	}
	if got := changedIDs("channels_writes"); !slices.Equal(got, []string{"cfg-bound"}) {
		t.Fatalf("channels_json rewrites = %v, want [cfg-bound]", got)
	}
	if got := changedIDs("rev_writes"); !slices.Equal(got, []string{"cfg-metadata", "cfg-bound"}) {
		t.Fatalf("revision writes = %v, want [cfg-metadata cfg-bound]", got)
	}
	var metadataRawAfter string
	if err := st.db.QueryRow(`SELECT channels_json FROM configs WHERE id = 'cfg-metadata'`).Scan(&metadataRawAfter); err != nil {
		t.Fatal(err)
	}
	if metadataRawAfter != metadataRawBefore {
		t.Fatalf("metadata-only scrub rewrote channels_json:\nbefore %s\nafter  %s", metadataRawBefore, metadataRawAfter)
	}
}

func TestDeleteRecentlyPlayedSingleItem(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	chs := []model.Channel{
		{model.KeyName: "Ch-1", model.KeyURL: "https://example.test/1.m3u8"},
		{model.KeyName: "Ch-2", model.KeyURL: "https://example.test/2.m3u8"},
		{model.KeyName: "Ch-3", model.KeyURL: "https://example.test/3.m3u8"},
	}
	for _, ch := range chs {
		if err := st.RecordRecentlyPlayed("cfg-1", ch, 10); err != nil {
			t.Fatalf("RecordRecentlyPlayed: %v", err)
		}
	}
	list, err := st.ListRecentlyPlayed(10)
	if err != nil || len(list) != 3 {
		t.Fatalf("expected 3 items, got len=%d err=%v", len(list), err)
	}
	middleKey := list[1].Key
	if err := st.DeleteRecentlyPlayed(middleKey); err != nil {
		t.Fatalf("DeleteRecentlyPlayed: %v", err)
	}
	// Idempotent for blank and missing keys.
	if err := st.DeleteRecentlyPlayed(""); err != nil {
		t.Fatalf("DeleteRecentlyPlayed blank: %v", err)
	}
	if err := st.DeleteRecentlyPlayed("nonexistent"); err != nil {
		t.Fatalf("DeleteRecentlyPlayed missing: %v", err)
	}

	remaining, err := st.ListRecentlyPlayed(10)
	if err != nil || len(remaining) != 2 {
		t.Fatalf("expected 2 remaining items, got len=%d err=%v", len(remaining), err)
	}
	if remaining[0].Key != list[0].Key || remaining[1].Key != list[2].Key {
		t.Fatalf("unexpected remaining order: %+v", remaining)
	}
}

func TestUpdateConfigCategoryOrderAndFavoriteGroupBackupRoundTrip(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer src.Close()

	cfg := &model.Config{
		ID:    "cfg-order",
		Title: "Order Config",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "CCTV-1", model.KeyURL: "https://example.test/1.m3u8", model.KeyGroupTitle: "央视"},
			{model.KeyName: "HNTV", model.KeyURL: "https://example.test/2.m3u8", model.KeyGroupTitle: "卫视"},
			{model.KeyName: "ESPN", model.KeyURL: "https://example.test/3.m3u8", model.KeyGroupTitle: "体育"},
		},
		CategoryList: []string{"央视", "卫视", "体育"},
	}
	if err := src.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	wantOrder := []string{"体育", "央视", "卫视"}
	wantMap := model.BuildCategoryOrderMap(wantOrder)
	newRev, err := src.UpdateConfigCategoryOrder(cfg.ID, wantOrder, wantMap)
	if err != nil || newRev <= cfg.Rev {
		t.Fatalf("UpdateConfigCategoryOrder: rev=%d err=%v", newRev, err)
	}

	gotCfg, err := src.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if len(gotCfg.CategoryList) != 3 || gotCfg.CategoryList[0] != "体育" || gotCfg.CategoryList[1] != "央视" || gotCfg.CategoryList[2] != "卫视" {
		t.Fatalf("unexpected CategoryList: %+v", gotCfg.CategoryList)
	}
	if gotCfg.CategoryMap["体育"] != 0 || gotCfg.CategoryMap["央视"] != 1 || gotCfg.CategoryMap["卫视"] != 2 {
		t.Fatalf("unexpected CategoryMap: %+v", gotCfg.CategoryMap)
	}

	// Favorites grouping persistence.
	fav1Ch := model.Channel{model.KeyName: "Fav 1", model.KeyURL: "https://example.test/f1.m3u8", model.KeyGroupTitle: "旧分组"}
	fav2Ch := model.Channel{model.KeyName: "Fav 2", model.KeyURL: "https://example.test/f2.m3u8", model.KeyGroupTitle: "电影"}
	if _, err := src.ToggleFavorite(fav1Ch); err != nil {
		t.Fatalf("ToggleFavorite 1: %v", err)
	}
	if _, err := src.ToggleFavorite(fav2Ch); err != nil {
		t.Fatalf("ToggleFavorite 2: %v", err)
	}
	favs, err := src.ListFavorites()
	if err != nil || len(favs) != 2 {
		t.Fatalf("ListFavorites: len=%d err=%v", len(favs), err)
	}
	if _, err := src.UpdateFavoriteGroup(favs[0].Key, "精选"); err != nil {
		t.Fatalf("UpdateFavoriteGroup assign: %v", err)
	}
	if _, err := src.UpdateFavoriteGroup(favs[1].Key, ""); err != nil {
		t.Fatalf("UpdateFavoriteGroup clear: %v", err)
	}
	if _, err := src.UpdateFavoriteGroup("missing-key", "体育"); err != ErrFavoriteNotFound {
		t.Fatalf("expected ErrFavoriteNotFound for missing key, got %v", err)
	}

	// Full backup export/import round-trip.
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup: %v", err)
	}

	restoredCfg, err := dst.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("dst GetConfig: %v", err)
	}
	if len(restoredCfg.CategoryList) != 3 || restoredCfg.CategoryList[0] != "体育" || restoredCfg.CategoryMap["体育"] != 0 {
		t.Fatalf("backup did not preserve category order: list=%+v map=%+v", restoredCfg.CategoryList, restoredCfg.CategoryMap)
	}
	restoredFavs, err := dst.ListFavorites()
	if err != nil || len(restoredFavs) != 2 {
		t.Fatalf("dst ListFavorites: len=%d err=%v", len(restoredFavs), err)
	}
	byKey := make(map[string]model.Favorite, len(restoredFavs))
	for _, f := range restoredFavs {
		byKey[f.Key] = f
	}
	if byKey[favs[0].Key].Channel[model.KeyGroupTitle] != "精选" {
		t.Fatalf("expected restored favorite 0 group 精选, got %q", byKey[favs[0].Key].Channel[model.KeyGroupTitle])
	}
	if byKey[favs[1].Key].Channel[model.KeyGroupTitle] != "" {
		t.Fatalf("expected restored favorite 1 ungrouped, got %q", byKey[favs[1].Key].Channel[model.KeyGroupTitle])
	}
}

func TestUpdateConfigCategoryOrderCASConflictAndSuccess(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	cfg := &model.Config{
		ID:    "cfg-cas",
		Title: "CAS Config",
		Type:  model.ConfigTypeRemote,
		Channels: []model.Channel{
			{model.KeyName: "ChA", model.KeyURL: "https://example.test/a.m3u8", model.KeyGroupTitle: "A"},
			{model.KeyName: "ChB", model.KeyURL: "https://example.test/b.m3u8", model.KeyGroupTitle: "B"},
		},
		CategoryList: []string{"A", "B"},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	initialRev := cfg.Rev

	// Simulate a concurrent remote refresh adding category C and advancing rev.
	refreshed := &model.Config{
		ID:    cfg.ID,
		Title: cfg.Title,
		Type:  cfg.Type,
		Channels: []model.Channel{
			{model.KeyName: "ChA", model.KeyURL: "https://example.test/a.m3u8", model.KeyGroupTitle: "A"},
			{model.KeyName: "ChB", model.KeyURL: "https://example.test/b.m3u8", model.KeyGroupTitle: "B"},
			{model.KeyName: "ChC", model.KeyURL: "https://example.test/c.m3u8", model.KeyGroupTitle: "C"},
		},
		CategoryList: []string{"A", "B", "C"},
	}
	if err := st.SaveConfig(refreshed); err != nil {
		t.Fatalf("SaveConfig refreshed: %v", err)
	}
	refreshedRev := refreshed.Rev
	if refreshedRev <= initialRev {
		t.Fatalf("expected refreshed rev > initialRev, got %d <= %d", refreshedRev, initialRev)
	}

	// Stale CAS attempt must fail with ErrConfigConflict and leave ["A", "B", "C"] intact.
	if _, err := st.UpdateConfigCategoryOrderCAS(cfg.ID, initialRev, []string{"B", "A"}, model.BuildCategoryOrderMap([]string{"B", "A"})); !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("expected ErrConfigConflict for stale rev %d, got %v", initialRev, err)
	}
	got, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig after conflict: %v", err)
	}
	if !slices.Equal(got.CategoryList, []string{"A", "B", "C"}) {
		t.Fatalf("stale CAS overwrote category list: got %+v", got.CategoryList)
	}

	// Recomputed CAS attempt against latest rev must succeed and preserve category C.
	nextOrder := []string{"B", "A", "C"}
	newRev, err := st.UpdateConfigCategoryOrderCAS(cfg.ID, got.Rev, nextOrder, model.BuildCategoryOrderMap(nextOrder))
	if err != nil || newRev != got.Rev+1 {
		t.Fatalf("UpdateConfigCategoryOrderCAS fresh: rev=%d err=%v", newRev, err)
	}
	got, err = st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig after success: %v", err)
	}
	if !slices.Equal(got.CategoryList, nextOrder) || got.CategoryMap["B"] != 0 || got.CategoryMap["C"] != 2 {
		t.Fatalf("unexpected persisted order: list=%+v map=%+v", got.CategoryList, got.CategoryMap)
	}

	// Missing config must return a not-found error rather than ErrConfigConflict.
	if _, err := st.UpdateConfigCategoryOrderCAS("missing-cfg", 1, []string{"A"}, nil); err == nil || errors.Is(err, ErrConfigConflict) {
		t.Fatalf("expected missing config error (not ErrConfigConflict), got %v", err)
	}
}

func TestUpdateFavoriteGroupLimitAndCheckedSnapshot(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ch := model.Channel{
		model.KeyName:       "Limit Ch",
		model.KeyURL:        "https://example.test/limit.m3u8",
		model.KeyGroupTitle: "原始组",
	}
	if _, err := st.ToggleFavorite(ch); err != nil {
		t.Fatalf("ToggleFavorite: %v", err)
	}
	favs, err := st.ListFavorites()
	if err != nil || len(favs) != 1 {
		t.Fatalf("ListFavorites: len=%d err=%v", len(favs), err)
	}
	orig := favs[0]

	// Oversized group (> 65,536 bytes) must be rejected before persistence so ExportBackup never breaks.
	tooLong := strings.Repeat("g", MaxBackupStringLen+1)
	if _, err := st.UpdateFavoriteGroup(orig.Key, tooLong); !errors.Is(err, ErrFavoriteGroupTooLong) {
		t.Fatalf("expected ErrFavoriteGroupTooLong, got %v", err)
	}
	if _, err := st.UpdateFavoriteGroupChecked(orig.Key, orig, tooLong); !errors.Is(err, ErrFavoriteGroupTooLong) {
		t.Fatalf("expected ErrFavoriteGroupTooLong from checked update, got %v", err)
	}

	// Exact backup limit (65,536 bytes) is accepted and exports cleanly.
	maxOK := strings.Repeat("g", MaxBackupStringLen)
	updated, err := st.UpdateFavoriteGroupChecked(orig.Key, orig, maxOK)
	if err != nil {
		t.Fatalf("UpdateFavoriteGroupChecked at exact limit: %v", err)
	}
	if updated.Channel[model.KeyGroupTitle] != maxOK {
		t.Fatalf("expected group len=%d, got %d", len(maxOK), len(updated.Channel[model.KeyGroupTitle]))
	}
	if _, err := st.ExportBackup(); err != nil {
		t.Fatalf("ExportBackup failed after max-length group save: %v", err)
	}

	// Using the pre-update snapshot must now fail with ErrFavoriteConflict instead of overwriting.
	if _, err := st.UpdateFavoriteGroupChecked(orig.Key, orig, "陈旧写入"); !errors.Is(err, ErrFavoriteConflict) {
		t.Fatalf("expected ErrFavoriteConflict for stale snapshot, got %v", err)
	}
	after, err := st.ListFavorites()
	if err != nil || len(after) != 1 || after[0].Channel[model.KeyGroupTitle] != maxOK {
		t.Fatalf("stale UpdateFavoriteGroupChecked modified stored row: %+v err=%v", after, err)
	}

	// Missing favorite key returns ErrFavoriteNotFound.
	if _, err := st.UpdateFavoriteGroupChecked("missing-fav", orig, "新组"); !errors.Is(err, ErrFavoriteNotFound) {
		t.Fatalf("expected ErrFavoriteNotFound, got %v", err)
	}
}
