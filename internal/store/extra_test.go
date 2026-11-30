package store

import (
	"testing"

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
