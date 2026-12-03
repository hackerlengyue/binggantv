package store

import (
	"math"
	"testing"
	"time"

	"binggantv/internal/model"
)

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
