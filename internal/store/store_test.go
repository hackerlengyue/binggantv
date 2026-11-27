package store

import (
	"testing"

	"kankan/internal/model"
)

func TestStoreConfigsFavoritesAndSettings(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	ch1 := model.Channel{
		model.KeyName:       "CCTV-1",
		model.KeyURL:        "http://example.com/cctv1.m3u8",
		model.KeyGroupTitle: "央视",
		model.KeyTvgID:      "cctv1",
	}
	ch1.SetSubChannels([]model.Channel{
		{model.KeyName: "CCTV-1", model.KeyURL: "http://backup.example.com/cctv1.m3u8"},
	})

	cfg := &model.Config{
		Title:     "测试订阅",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.com/live.m3u",
		URLTvgs:   []string{"https://epg.aptv.app/"},
		Headers:   map[string]string{"User-Agent": "TestUA"},
		Channels:  []model.Channel{ch1},
		Selected:  true,
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	if cfg.ID == "" || cfg.RefreshInterval != model.DefaultRefreshIntervalMinutes {
		t.Fatalf("unexpected defaults: id=%q interval=%d", cfg.ID, cfg.RefreshInterval)
	}

	got, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if got.Title != "测试订阅" || got.ChannelCount != 1 || len(got.Channels) != 1 {
		t.Fatalf("unexpected config round-trip: %+v", got)
	}
	if got.Channels[0].SubChannelCount() != 1 || got.Channels[0].SubChannels()[0].URL() != "http://backup.example.com/cctv1.m3u8" {
		t.Fatalf("sub-channels lost on round-trip: %+v", got.Channels[0])
	}

	// Favorites are standalone snapshots.
	favAdded, err := st.ToggleFavorite(got.Channels[0])
	if err != nil || !favAdded {
		t.Fatalf("expected favorite added, got added=%v err=%v", favAdded, err)
	}
	if err := st.DeleteConfig(cfg.ID); err != nil {
		t.Fatalf("delete config: %v", err)
	}
	favs, err := st.ListFavorites()
	if err != nil || len(favs) != 1 || favs[0].Channel.Name() != "CCTV-1" {
		t.Fatalf("favorite should survive config deletion: favs=%+v err=%v", favs, err)
	}

	// Settings reset does not touch favorites.
	if err := st.SetSetting("theme", "dark"); err != nil {
		t.Fatalf("set setting: %v", err)
	}
	val, ok, err := st.GetSetting("theme")
	if err != nil || !ok || val != "dark" {
		t.Fatalf("get setting failed: val=%q ok=%v err=%v", val, ok, err)
	}
	if err := st.ResetSettings(); err != nil {
		t.Fatalf("reset settings: %v", err)
	}
	_, ok, _ = st.GetSetting("theme")
	if ok {
		t.Fatal("expected setting cleared after ResetSettings")
	}
	favs, _ = st.ListFavorites()
	if len(favs) != 1 {
		t.Fatalf("ResetSettings must not affect favorites, got %d", len(favs))
	}
}
