package store

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/source"
)

func TestBackupRoundTripPreservesWindowsLocalLogo(t *testing.T) {
	const logo = `C:\Users\viewer\logos\News.png`
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	cfg := &model.Config{ID: "windows-logo", Title: "Local", Type: model.ConfigTypeLocal, Channels: []model.Channel{
		{model.KeyName: "News", model.KeyURL: "https://example.test/news", model.KeyTvgLogo: logo},
	}}
	if err := src.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	got, err := dst.GetConfig(cfg.ID)
	if err != nil || len(got.Channels) != 1 || got.Channels[0][model.KeyTvgLogo] != logo {
		t.Fatalf("restored config = %+v, err = %v", got, err)
	}
	for _, bad := range []struct {
		raw        string
		allowLocal bool
	}{
		{logo, false},
		{`C:\logos\..\private\news.png`, true},
		{`https://example.test\news.png`, true},
	} {
		if err := validateBackupChannelLogo(bad.raw, bad.allowLocal); err == nil {
			t.Errorf("accepted invalid logo %q (allowLocal=%t)", bad.raw, bad.allowLocal)
		}
	}
}

func TestExportBackupRejectsSharedChannelBudgetOverflow(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := &model.Config{ID: "large", Title: "Large", Type: model.ConfigTypeLocal}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	const ch = `{"url":"https://example.test/live"}`
	raw := "[" + strings.Repeat(ch+",", maxBackupTotalChannels-3) + ch + "]"
	if _, err := st.db.Exec("UPDATE configs SET channels_json = ? WHERE id = ?", raw, cfg.ID); err != nil {
		t.Fatal(err)
	}
	lastPlay := model.Channel{
		model.KeyURL: "https://example.test/last", model.KeySubChannels: "[" + ch + "]",
	}
	if err := st.UpdateConfigLastPlay(cfg.ID, lastPlay); err != nil {
		t.Fatal(err)
	}
	if data, err := st.ExportBackup(); err != nil || len(data) == 0 {
		t.Fatalf("export at channel limit: %d bytes, %v", len(data), err)
	}
	if _, err := st.ToggleFavorite(model.Channel{model.KeyURL: "https://example.test/favorite"}); err != nil {
		t.Fatal(err)
	}
	if data, err := st.ExportBackup(); len(data) != 0 || err == nil || !strings.Contains(err.Error(), "备份频道数量超过上限") {
		t.Fatalf("export past channel limit: %d bytes, %v", len(data), err)
	}
}

func TestBackupSizeWriterEnforcesRestoreLimit(t *testing.T) {
	dst := &backupSizeWriter{dst: io.Discard, n: MaxBackupBytes - 1}
	if n, err := dst.Write([]byte("x")); n != 1 || err != nil {
		t.Fatalf("write reaching limit = %d, %v", n, err)
	}
	if n, err := dst.Write([]byte("x")); n != 0 || !errors.Is(err, ErrBackupTooLarge) {
		t.Fatalf("write past limit = %d, %v", n, err)
	}
	if err := jsonv2.MarshalWrite(dst, "backup"); !errors.Is(err, ErrBackupTooLarge) {
		t.Fatalf("backup encoder did not propagate the size limit: %v", err)
	}
}

func TestBackupRoundTripPreservesRelativePlaylistGuide(t *testing.T) {
	cfg, err := source.ImportLocalBytes("News playlist", []byte(`#EXTM3U x-tvg-url="guides/news.xml"
#EXTINF:-1,News
https://example.com/news.m3u8
`))
	if err != nil {
		t.Fatal(err)
	}
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := src.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	got, err := dst.GetConfig(cfg.ID)
	if err != nil || !reflect.DeepEqual(got.URLTvgs, []string{"guides/news.xml"}) {
		t.Fatalf("restored configuration = %+v, err = %v", got, err)
	}
}

func seedRichStore(t *testing.T, st *Store) {
	t.Helper()

	proxy1, err := st.SaveUserProxy(model.UserProxy{
		ID:        "proxy-1",
		Name:      "本地代理",
		Type:      "SOCKS5",
		Host:      "127.0.0.1",
		Port:      "7890",
		Username:  "alice",
		Password:  "secret",
		Seq:       0,
		CreatedAt: time.Unix(1700000100, 0),
	})
	if err != nil {
		t.Fatalf("SaveUserProxy proxy-1: %v", err)
	}
	if _, err := st.SaveUserProxy(model.UserProxy{
		ID:        "proxy-2",
		Name:      "HTTP 出口",
		Type:      "HTTP",
		Host:      "proxy.example.com",
		Port:      "8080",
		Seq:       1,
		CreatedAt: time.Unix(1700000200, 0),
	}); err != nil {
		t.Fatalf("SaveUserProxy proxy-2: %v", err)
	}

	ch1 := model.Channel{
		model.KeyName:          "CCTV-1 综合",
		model.KeyURL:           "https://live.example.com/cctv1.m3u8",
		model.KeyGroupTitle:    "央视",
		model.KeyTvgID:         "cctv1",
		model.KeyHTTPUserAgent: "KankanPlayer/1.0",
		model.KeyHTTPReferrer:  "https://ref.example.com/",
		model.KeyHTTPHeader:    "X-Token: abc123",
	}
	ch2 := model.Channel{
		model.KeyName:        "4K 音画融合",
		model.KeyURL:         "https://live.example.com/video.m3u8",
		model.KeyGroupTitle:  "超清",
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: "https://live.example.com/video.m3u8",
		model.KeyFusionAudio: "https://live.example.com/audio.aac",
	}
	cfg1 := &model.Config{
		ID:                 "cfg-remote-1",
		Title:              "主订阅源",
		Type:               model.ConfigTypeRemote,
		RemoteURL:          "https://sub.example.com/iptv.m3u",
		EPGURL:             "https://epg.example.com/guide.xml",
		URLTvgs:            []string{"https://epg.example.com/guide.xml", "https://epg.example.com/backup.xml"},
		Catchup:            "append",
		CatchupSource:      "?playseek=${(b)yyyyMMddHHmmss}-${(e)yyyyMMddHHmmss}",
		Headers:            map[string]string{"User-Agent": "CustomUA/2.0", "X-Env": "prod"},
		MetaData:           map[string]string{"hide_group": "1", "fetch_with_headers": "0"},
		ExtraInfo:          "到期 2099-12-31",
		Channels:           []model.Channel{ch1, ch2},
		CategoryList:       []string{"央视", "超清"},
		BanCategoryList:    []string{"购物"},
		SelectedCategory:   "央视",
		Seq:                0,
		RefreshInterval:    360,
		AutoRefresh:        true,
		AutoRefreshPreview: true,
		HideDelay:          true,
		ProxyID:            proxy1.ID,
		ExpDate:            "2099-12-31",
		CreatedAt:          time.Unix(1700001000, 0),
	}
	if err := st.SaveAndSelectConfig(cfg1); err != nil {
		t.Fatalf("SaveAndSelectConfig cfg1: %v", err)
	}

	cfg2 := &model.Config{
		ID:        "cfg-xtream-2",
		Title:     "Xtream 源",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "http://panel.example.com:8080",
		Username:  "bob",
		Password:  "pw123",
		Channels: []model.Channel{
			{
				model.KeyName:       "Sports HD",
				model.KeyURL:        "http://panel.example.com:8080/live/bob/pw123/42.ts",
				model.KeyStreamID:   "42",
				model.KeyGroupTitle: "体育",
			},
		},
		Seq:       1,
		Archive:   true,
		CreatedAt: time.Unix(1700002000, 0),
	}
	if err := st.SaveConfig(cfg2); err != nil {
		t.Fatalf("SaveConfig cfg2: %v", err)
	}

	fav1 := model.Favorite{
		Channel:   ch1.Clone(),
		Seq:       0,
		CreatedAt: time.Unix(1700003000, 0),
	}
	fav2 := model.Favorite{
		Channel:   ch2.Clone(),
		Seq:       1,
		CreatedAt: time.Unix(1700003100, 0),
	}
	if err := st.UpsertFavorite(fav1); err != nil {
		t.Fatalf("UpsertFavorite fav1: %v", err)
	}
	if err := st.UpsertFavorite(fav2); err != nil {
		t.Fatalf("UpsertFavorite fav2: %v", err)
	}

	for k, v := range map[string]string{
		"theme":          "dark",
		"player.engine":  "mpv",
		"epg.autoUpdate": "true",
	} {
		if err := st.SetSetting(k, v); err != nil {
			t.Fatalf("SetSetting %s: %v", k, err)
		}
	}

	if err := st.SaveFusionCalibration(model.FusionCalibration{
		ChannelKey:   ch2.Clone().RecomputeKey(),
		VideoDelayMs: 45,
		AudioDelayMs: -120,
		UpdatedAt:    time.Unix(1700004000, 0),
	}); err != nil {
		t.Fatalf("SaveFusionCalibration: %v", err)
	}

	if err := st.RecordRecentlyPlayed(cfg1.ID, ch1.Clone(), 20); err != nil {
		t.Fatalf("RecordRecentlyPlayed: %v", err)
	}

	if err := st.SavePlaybackProgress(model.PlaybackProgress{
		ID:          "catchup:cfg-remote-1:cctv1:ep1",
		Kind:        "catchup",
		PositionSec: 45,
		DurationSec: 1800,
		UpdatedAt:   time.Unix(1700004500, 0),
	}); err != nil {
		t.Fatalf("SavePlaybackProgress: %v", err)
	}
}

func TestBackupExportAndReplaceRoundTrip(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer src.Close()
	seedRichStore(t, src)

	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	wantVersion := "\n  \"version\": " + strconv.Itoa(currentBackupVersion)
	if !strings.Contains(string(raw), wantVersion) {
		t.Fatalf("expected indented JSON with version %d, got:\n%s", currentBackupVersion, string(raw))
	}

	// Destination store starts with stale data that Replace must completely clear.
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	defer dst.Close()

	if err := dst.SaveAndSelectConfig(&model.Config{
		ID:    "stale-cfg",
		Title: "旧配置",
		Type:  model.ConfigTypeLocal,
	}); err != nil {
		t.Fatalf("seed stale config: %v", err)
	}
	if _, err := dst.ToggleFavorite(model.Channel{
		model.KeyName: "旧收藏",
		model.KeyURL:  "http://old.example/ch.m3u8",
	}); err != nil {
		t.Fatalf("seed stale favorite: %v", err)
	}
	if _, err := dst.SaveUserProxy(model.UserProxy{
		ID: "stale-proxy", Name: "旧代理", Type: "HTTP", Host: "10.0.0.1", Port: "3128",
	}); err != nil {
		t.Fatalf("seed stale proxy: %v", err)
	}
	if err := dst.SetSetting("stale.key", "old"); err != nil {
		t.Fatalf("seed stale setting: %v", err)
	}
	if err := dst.SaveFusionCalibration(model.FusionCalibration{
		ChannelKey: "stale-cal", VideoDelayMs: 999, AudioDelayMs: 111,
	}); err != nil {
		t.Fatalf("seed stale calibration: %v", err)
	}
	if err := dst.RecordRecentlyPlayed("stale-cfg", model.Channel{
		model.KeyName: "旧历史",
		model.KeyURL:  "http://old.example/hist.m3u8",
	}, 10); err != nil {
		t.Fatalf("seed stale history: %v", err)
	}
	if err := dst.SavePlaybackProgress(model.PlaybackProgress{
		ID:          "stale-prog",
		Kind:        "network",
		PositionSec: 999,
		DurationSec: 1200,
		UpdatedAt:   time.Unix(1700000001, 0),
	}); err != nil {
		t.Fatalf("seed stale progress: %v", err)
	}

	summary, err := dst.ImportBackup(raw, BackupRestoreReplace)
	if err != nil {
		t.Fatalf("ImportBackup(replace): %v", err)
	}
	wantSummary := BackupRestoreSummary{
		Configs:            2,
		Favorites:          2,
		UserProxies:        2,
		Settings:           3,
		FusionCalibrations: 1,
		RecentlyPlayed:     1,
		PlaybackProgress:   1,
	}
	if summary != wantSummary {
		t.Fatalf("summary mismatch: got %+v, want %+v", summary, wantSummary)
	}

	// Verify exact round-trip across all 7 tables.
	srcConfigs, _ := src.ListConfigs()
	dstConfigs, _ := dst.ListConfigs()
	if len(dstConfigs) != len(srcConfigs) {
		t.Fatalf("configs len mismatch: got %d, want %d", len(dstConfigs), len(srcConfigs))
	}
	for i := range srcConfigs {
		sCfg, dCfg := srcConfigs[i], dstConfigs[i]
		// Rev is internal (`json:"-"`) and resets to 1 on fresh insert.
		sCmp := *sCfg
		dCmp := *dCfg
		sCmp.Rev = 0
		dCmp.Rev = 0
		if !reflect.DeepEqual(dCmp, sCmp) {
			t.Fatalf("config[%d] mismatch:\ngot:  %+v\nwant: %+v", i, dCmp, sCmp)
		}
		for j, ch := range dCfg.Channels {
			if strings.TrimSpace(ch[model.KeyChannelKey]) == "" {
				t.Fatalf("config[%d].Channels[%d] missing key", i, j)
			}
			if strings.TrimSpace(ch[model.KeyEntryID]) == "" {
				t.Fatalf("config[%d].Channels[%d] missing entry-id", i, j)
			}
		}
	}

	srcFavs, _ := src.ListFavorites()
	dstFavs, _ := dst.ListFavorites()
	if !reflect.DeepEqual(dstFavs, srcFavs) {
		t.Fatalf("favorites mismatch:\ngot:  %+v\nwant: %+v", dstFavs, srcFavs)
	}

	srcProxies, _ := src.ListUserProxies()
	dstProxies, _ := dst.ListUserProxies()
	if !reflect.DeepEqual(dstProxies, srcProxies) {
		t.Fatalf("proxies mismatch:\ngot:  %+v\nwant: %+v", dstProxies, srcProxies)
	}

	srcSettings, _ := src.ListSettings()
	dstSettings, _ := dst.ListSettings()
	if !reflect.DeepEqual(dstSettings, srcSettings) {
		t.Fatalf("settings mismatch:\ngot:  %+v\nwant: %+v", dstSettings, srcSettings)
	}

	srcCals, _ := src.ListFusionCalibrations()
	dstCals, _ := dst.ListFusionCalibrations()
	if !reflect.DeepEqual(dstCals, srcCals) {
		t.Fatalf("fusion calibrations mismatch:\ngot:  %+v\nwant: %+v", dstCals, srcCals)
	}

	srcRecent, _ := src.ListRecentlyPlayed(50)
	dstRecent, _ := dst.ListRecentlyPlayed(50)
	if !reflect.DeepEqual(dstRecent, srcRecent) {
		t.Fatalf("recently played mismatch:\ngot:  %+v\nwant: %+v", dstRecent, srcRecent)
	}

	srcProg, _ := src.ListPlaybackProgress()
	dstProg, _ := dst.ListPlaybackProgress()
	if !reflect.DeepEqual(dstProg, srcProg) {
		t.Fatalf("playback progress mismatch:\ngot:  %+v\nwant: %+v", dstProg, srcProg)
	}
}

func TestBackupReplaceRecomputesChannelKeysAndCanonicalFavoriteKeys(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	payload := BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		Configs: []*model.Config{
			{
				ID:       "cfg-norm",
				Title:    "未规范化源",
				Type:     model.ConfigTypeRemote,
				Selected: true,
				Channels: []model.Channel{
					{
						model.KeyName:       "DupCh",
						model.KeyURL:        "http://example.com/1.m3u8",
						model.KeyGroupTitle: "A",
						// Intentionally missing key & entry-id.
					},
					{
						model.KeyName:       "DupCh",
						model.KeyURL:        "http://example.com/1.m3u8",
						model.KeyGroupTitle: "A",
						// Intentionally identical to verify unique EntryID allocation.
					},
					{
						model.KeyName:          "HeaderCh",
						model.KeyURL:           "http://example.com/2.m3u8",
						model.KeyChannelKey:    "stale-wrong-key",
						model.KeyHTTPUserAgent: "SpecialUA/9.0",
					},
				},
			},
		},
		Favorites: []model.Favorite{
			{
				Key: "legacy-wrong-fav-key",
				Channel: model.Channel{
					model.KeyName:          "FavWithHeader",
					model.KeyURL:           "http://example.com/fav.m3u8",
					model.KeyHTTPUserAgent: "FavUA/1.0",
					model.KeyChannelKey:    "legacy-wrong-fav-key",
					model.KeyEntryID:       "legacy-entry-id",
				},
				Seq:       3,
				CreatedAt: time.Unix(1700005000, 0),
			},
		},
		UserProxies: []model.UserProxy{},
		Settings:    map[string]string{},
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	summary, err := st.ImportBackup(raw, BackupRestoreReplace)
	if err != nil {
		t.Fatalf("ImportBackup: %v", err)
	}
	if summary.Configs != 1 || summary.Favorites != 1 {
		t.Fatalf("unexpected summary: %+v", summary)
	}

	cfg, err := st.GetConfig("cfg-norm")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if len(cfg.Channels) != 3 {
		t.Fatalf("expected 3 channels, got %d", len(cfg.Channels))
	}
	if cfg.Channels[0][model.KeyChannelKey] == "" || cfg.Channels[0][model.KeyEntryID] == "" {
		t.Fatalf("channel[0] missing key or entry-id: %+v", cfg.Channels[0])
	}
	if cfg.Channels[0][model.KeyEntryID] == cfg.Channels[1][model.KeyEntryID] {
		t.Fatalf("duplicate EntryIDs assigned: %q", cfg.Channels[0][model.KeyEntryID])
	}
	wantHdrKey := cfg.Channels[2].Clone().RecomputeKey()
	if cfg.Channels[2][model.KeyChannelKey] != wantHdrKey {
		t.Fatalf("header-scoped channel key not recomputed: got %q, want %q", cfg.Channels[2][model.KeyChannelKey], wantHdrKey)
	}

	favs, err := st.ListFavorites()
	if err != nil || len(favs) != 1 {
		t.Fatalf("ListFavorites: len=%d err=%v", len(favs), err)
	}
	wantFavKey := favs[0].Channel.Clone().RecomputeKey()
	if favs[0].Key != wantFavKey || favs[0].Channel[model.KeyChannelKey] != wantFavKey || favs[0].Channel[model.KeyEntryID] != wantFavKey {
		t.Fatalf("favorite canonical key/entry-id mismatch: fav=%+v wantKey=%q", favs[0], wantFavKey)
	}
}

func TestBackupMergePreservesExistingAndDeduplicates(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Seed existing data in target store.
	if _, err := st.SaveUserProxy(model.UserProxy{
		ID: "proxy-keep", Name: "保留代理", Type: "HTTP", Host: "10.0.0.2", Port: "8080", Seq: 0,
	}); err != nil {
		t.Fatalf("SaveUserProxy keep: %v", err)
	}
	if _, err := st.SaveUserProxy(model.UserProxy{
		ID: "proxy-update", Name: "旧名称", Type: "HTTP", Host: "10.0.0.3", Port: "8080", Seq: 1,
	}); err != nil {
		t.Fatalf("SaveUserProxy update: %v", err)
	}

	if err := st.SaveAndSelectConfig(&model.Config{
		ID:    "cfg-keep",
		Title: "保留配置",
		Type:  model.ConfigTypeLocal,
		Seq:   0,
	}); err != nil {
		t.Fatalf("SaveAndSelectConfig cfg-keep: %v", err)
	}
	if err := st.SaveConfig(&model.Config{
		ID:        "cfg-update",
		Title:     "更新前标题",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://old.example/m3u",
		Seq:       1,
	}); err != nil {
		t.Fatalf("SaveConfig cfg-update: %v", err)
	}

	sharedFavCh := model.Channel{
		model.KeyName:       "共享频道",
		model.KeyURL:        "http://live.example/shared.m3u8",
		model.KeyGroupTitle: "旧分组",
	}
	keepFavCh := model.Channel{
		model.KeyName: "本地独有收藏",
		model.KeyURL:  "http://live.example/local.m3u8",
	}
	if err := st.UpsertFavorite(model.Favorite{Channel: sharedFavCh.Clone(), Seq: 0}); err != nil {
		t.Fatalf("UpsertFavorite shared: %v", err)
	}
	if err := st.UpsertFavorite(model.Favorite{Channel: keepFavCh.Clone(), Seq: 1}); err != nil {
		t.Fatalf("UpsertFavorite keep: %v", err)
	}

	_ = st.SetSetting("keep.only", "yes")
	_ = st.SetSetting("theme", "dark")

	_ = st.SaveFusionCalibration(model.FusionCalibration{
		ChannelKey: "cal-keep", VideoDelayMs: 10, AudioDelayMs: 20,
	})
	_ = st.SaveFusionCalibration(model.FusionCalibration{
		ChannelKey: "cal-update", VideoDelayMs: 5, AudioDelayMs: 5,
	})

	// Build backup payload that updates existing entries and adds new ones.
	updatedSharedFav := sharedFavCh.Clone()
	updatedSharedFav[model.KeyGroupTitle] = "新分组"
	updatedSharedFav[model.KeyChannelKey] = "stale-key-should-canonicalize"
	newFavCh := model.Channel{
		model.KeyName: "备份新增收藏",
		model.KeyURL:  "http://live.example/backup-new.m3u8",
	}

	payload := BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		Settings: map[string]string{
			"theme":          "light",
			"epg.autoUpdate": "true",
		},
		Configs: []*model.Config{
			{
				ID:        "cfg-update",
				Title:     "更新后标题",
				Type:      model.ConfigTypeRemote,
				RemoteURL: "https://new.example/m3u",
				Seq:       1,
			},
			{
				ID:       "cfg-new",
				Title:    "备份新增配置",
				Type:     model.ConfigTypeBlank,
				Selected: true, // Must NOT steal selection from existing selected cfg-keep!
				Seq:      2,
			},
		},
		Favorites: []model.Favorite{
			{Key: "stale-key-should-canonicalize", Channel: updatedSharedFav, Seq: 5},
			// Duplicate canonical key within the same backup payload must also collapse cleanly.
			{Key: "another-stale-key", Channel: updatedSharedFav.Clone(), Seq: 6},
			{Channel: newFavCh, Seq: 7},
		},
		UserProxies: []model.UserProxy{
			{ID: "proxy-update", Name: "新名称", Type: "SOCKS5", Host: "10.0.0.99", Port: "1080", Seq: 1},
			{ID: "proxy-new", Name: "新增代理", Type: "HTTP", Host: "10.0.0.100", Port: "8888", Seq: 2},
		},
		FusionCalibrations: []model.FusionCalibration{
			{ChannelKey: "cal-update", VideoDelayMs: -50, AudioDelayMs: 75},
			{ChannelKey: "cal-new", VideoDelayMs: 100, AudioDelayMs: -100},
		},
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal merge payload: %v", err)
	}

	summary, err := st.ImportBackup(raw, BackupRestoreMerge)
	if err != nil {
		t.Fatalf("ImportBackup(merge): %v", err)
	}
	wantSummary := BackupRestoreSummary{
		Configs:            2,
		Favorites:          2, // 3 input favorites collapsed to 2 unique canonical keys
		UserProxies:        2,
		Settings:           2,
		FusionCalibrations: 2,
	}
	if summary != wantSummary {
		t.Fatalf("merge summary mismatch: got %+v, want %+v", summary, wantSummary)
	}

	// Configs: 3 total, cfg-keep preserved & still sole selected, cfg-update updated, cfg-new added.
	cfgs, err := st.ListConfigs()
	if err != nil || len(cfgs) != 3 {
		t.Fatalf("expected 3 configs after merge, got len=%d err=%v", len(cfgs), err)
	}
	selID, err := st.SelectedConfigID()
	if err != nil || selID != "cfg-keep" {
		t.Fatalf("expected existing selected cfg-keep preserved, got %q (err=%v)", selID, err)
	}
	selectedCount := 0
	for _, c := range cfgs {
		if c.Selected {
			selectedCount++
		}
	}
	if selectedCount != 1 {
		t.Fatalf("expected exactly 1 selected config, got %d", selectedCount)
	}
	gotUpdated, _ := st.GetConfig("cfg-update")
	if gotUpdated.Title != "更新后标题" || gotUpdated.RemoteURL != "https://new.example/m3u" {
		t.Fatalf("cfg-update not updated: %+v", gotUpdated)
	}
	if _, err := st.GetConfig("cfg-new"); err != nil {
		t.Fatalf("cfg-new missing: %v", err)
	}

	// Favorites: 3 total (local keep + merged shared without duplicate + backup new).
	favs, err := st.ListFavorites()
	if err != nil || len(favs) != 3 {
		t.Fatalf("expected 3 deduplicated favorites, got len=%d err=%v favs=%+v", len(favs), err, favs)
	}
	foundUpdatedShared := false
	for _, f := range favs {
		if f.Key == sharedFavCh.Clone().RecomputeKey() {
			foundUpdatedShared = true
			if f.Channel.Group() != "新分组" || f.Seq != 0 {
				t.Fatalf("shared favorite not updated cleanly: %+v", f)
			}
		}
	}
	if !foundUpdatedShared {
		t.Fatalf("shared favorite missing after merge")
	}

	// Proxies: 3 total.
	proxies, err := st.ListUserProxies()
	if err != nil || len(proxies) != 3 {
		t.Fatalf("expected 3 proxies after merge, got len=%d err=%v", len(proxies), err)
	}
	proxyMap := make(map[string]model.UserProxy, len(proxies))
	for _, p := range proxies {
		proxyMap[p.ID] = p
	}
	if proxyMap["proxy-keep"].Name != "保留代理" {
		t.Fatalf("proxy-keep altered: %+v", proxyMap["proxy-keep"])
	}
	if proxyMap["proxy-update"].Name != "新名称" || proxyMap["proxy-update"].Type != "SOCKS5" || proxyMap["proxy-update"].Port != "1080" {
		t.Fatalf("proxy-update not updated: %+v", proxyMap["proxy-update"])
	}
	if proxyMap["proxy-new"].Host != "10.0.0.100" {
		t.Fatalf("proxy-new missing: %+v", proxyMap["proxy-new"])
	}

	// Settings: 3 total.
	settings, err := st.ListSettings()
	if err != nil {
		t.Fatalf("ListSettings: %v", err)
	}
	wantSettings := map[string]string{
		"keep.only":      "yes",
		"theme":          "light",
		"epg.autoUpdate": "true",
	}
	if !reflect.DeepEqual(settings, wantSettings) {
		t.Fatalf("settings mismatch: got %+v, want %+v", settings, wantSettings)
	}

	// Fusion calibrations: 3 total.
	cals, err := st.ListFusionCalibrations()
	if err != nil || len(cals) != 3 {
		t.Fatalf("expected 3 calibrations, got len=%d err=%v", len(cals), err)
	}
	calUpd, ok, _ := st.GetFusionCalibration("cal-update")
	if !ok || calUpd.VideoDelayMs != -50 || calUpd.AudioDelayMs != 75 {
		t.Fatalf("cal-update mismatch: %+v ok=%v", calUpd, ok)
	}
	if _, ok, _ := st.GetFusionCalibration("cal-keep"); !ok {
		t.Fatalf("cal-keep was lost during merge")
	}
	if _, ok, _ := st.GetFusionCalibration("cal-new"); !ok {
		t.Fatalf("cal-new was not inserted during merge")
	}
}

func TestBackupInvalidPayloadsLeaveStoreUntouched(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	seedRichStore(t, st)

	snapshotBefore, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup before: %v", err)
	}
	var beforePayload BackupPayload
	if err := json.Unmarshal(snapshotBefore, &beforePayload); err != nil {
		t.Fatalf("unmarshal before snapshot: %v", err)
	}

	const baseReq = `"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [], "userProxies": []`
	cases := []struct {
		name string
		mode BackupRestoreMode
		raw  string
	}{
		{name: "empty", mode: BackupRestoreReplace, raw: ""},
		{name: "whitespace", mode: BackupRestoreReplace, raw: "   \n\t  "},
		{name: "corrupted_json", mode: BackupRestoreReplace, raw: `{"version": 1, "configs": [`},
		{name: "null_json", mode: BackupRestoreReplace, raw: `null`},
		{name: "array_json", mode: BackupRestoreReplace, raw: `[]`},
		{name: "empty_object", mode: BackupRestoreReplace, raw: `{}`},
		{name: "version_only_replace", mode: BackupRestoreReplace, raw: `{"version":1}`},
		{name: "unrelated_json_replace", mode: BackupRestoreReplace, raw: `{"version":1,"unrelated":true}`},
		{name: "unrelated_json_merge", mode: BackupRestoreMerge, raw: `{"version":1,"unrelated":true}`},
		{name: "unknown_top_level_key", mode: BackupRestoreReplace, raw: `{` + baseReq + `, "unrelated": true}`},
		{name: "missing_version", mode: BackupRestoreReplace, raw: `{"exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [], "userProxies": []}`},
		{name: "missing_exportedAt", mode: BackupRestoreReplace, raw: `{"version": 1, "settings": {}, "configs": [], "favorites": [], "userProxies": []}`},
		{name: "missing_settings", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "configs": [], "favorites": [], "userProxies": []}`},
		{name: "missing_configs", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "favorites": [], "userProxies": []}`},
		{name: "missing_favorites", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "userProxies": []}`},
		{name: "missing_userProxies", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": []}`},
		{name: "version_zero", mode: BackupRestoreReplace, raw: `{"version": 0, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [], "userProxies": []}`},
		{name: "version_negative", mode: BackupRestoreReplace, raw: `{"version": -1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [], "userProxies": []}`},
		{name: "version_future", mode: BackupRestoreReplace, raw: `{"version": 99, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [], "userProxies": []}`},
		{name: "invalid_mode", mode: BackupRestoreMode("overwrite"), raw: `{` + baseReq + `}`},
		{name: "nil_config_element", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [null], "favorites": [], "userProxies": []}`},
		{name: "config_empty_title", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [{"id": "c1", "title": "   ", "configType": "remote"}], "favorites": [], "userProxies": []}`},
		{name: "config_invalid_type", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [{"id": "c1", "title": "Bad", "configType": "ftp"}], "favorites": [], "userProxies": []}`},
		{name: "config_duplicate_id", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [{"id": "dup", "title": "A", "configType": "remote"}, {"id": "dup", "title": "B", "configType": "local"}], "favorites": [], "userProxies": []}`},
		{name: "proxy_invalid_type", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [], "userProxies": [{"id": "p1", "type": "FTP", "host": "127.0.0.1", "port": "8080"}]}`},
		{name: "proxy_empty_host", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [], "userProxies": [{"id": "p1", "type": "HTTP", "host": "", "port": "8080"}]}`},
		{name: "proxy_invalid_port", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [], "userProxies": [{"id": "p1", "type": "HTTP", "host": "127.0.0.1", "port": "70000"}]}`},
		{name: "proxy_non_numeric_port", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [], "userProxies": [{"id": "p1", "type": "SOCKS5", "host": "127.0.0.1", "port": "abc"}]}`},
		{name: "proxy_duplicate_id", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [], "userProxies": [{"id": "p1", "type": "HTTP", "host": "127.0.0.1", "port": "8080"}, {"id": "p1", "type": "SOCKS5", "host": "127.0.0.1", "port": "1080"}]}`},
		{name: "favorite_empty_channel", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [{"key": "k1", "channel": {}}], "userProxies": []}`},
		{name: "favorite_missing_identity", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [{"key": "k1", "channel": {"name": "NoURL"}}], "userProxies": []}`},
		{name: "setting_empty_key", mode: BackupRestoreReplace, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {"   ": "val"}, "configs": [], "favorites": [], "userProxies": []}`},
		{name: "calibration_empty_key", mode: BackupRestoreReplace, raw: `{` + baseReq + `, "fusionCalibrations": [{"channelKey": "  ", "videoDelayMs": 10}]}`},
		{name: "recently_played_empty_channel", mode: BackupRestoreReplace, raw: `{` + baseReq + `, "recentlyPlayed": [{"key": "r1", "channel": {}}]}`},
		{name: "recently_played_missing_identity", mode: BackupRestoreReplace, raw: `{` + baseReq + `, "recentlyPlayed": [{"key": "r1", "channel": {"name": "NoURL"}}]}`},
		{name: "playback_progress_empty_id", mode: BackupRestoreReplace, raw: `{` + baseReq + `, "playbackProgress": [{"id": "   ", "kind": "network", "positionSec": 10}]}`},
		{name: "playback_progress_negative_position", mode: BackupRestoreReplace, raw: `{` + baseReq + `, "playbackProgress": [{"id": "p1", "kind": "network", "positionSec": -1}]}`},
		{name: "playback_progress_negative_duration", mode: BackupRestoreReplace, raw: `{` + baseReq + `, "playbackProgress": [{"id": "p1", "kind": "network", "positionSec": 5, "durationSec": -10}]}`},
		{name: "merge_invalid_payload", mode: BackupRestoreMerge, raw: `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [{"id": "c1", "title": "OK", "configType": "remote"}], "favorites": [], "userProxies": [{"type": "HTTP", "host": "127.0.0.1", "port": "0"}]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := st.ImportBackup([]byte(tc.raw), tc.mode); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}

	// Verify 100% of original data is untouched across every table.
	snapshotAfter, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup after: %v", err)
	}
	var afterPayload BackupPayload
	if err := json.Unmarshal(snapshotAfter, &afterPayload); err != nil {
		t.Fatalf("unmarshal after snapshot: %v", err)
	}
	beforePayload.ExportedAt = time.Time{}
	afterPayload.ExportedAt = time.Time{}
	if !reflect.DeepEqual(afterPayload, beforePayload) {
		t.Fatalf("store mutated after rejected imports!\nbefore: %+v\nafter:  %+v", beforePayload, afterPayload)
	}
}

func TestBackupImportMidTransactionRollback(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	seedRichStore(t, st)

	beforeRaw, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup before: %v", err)
	}
	var beforePayload BackupPayload
	if err := json.Unmarshal(beforeRaw, &beforePayload); err != nil {
		t.Fatalf("unmarshal before: %v", err)
	}

	// Inject a mid-transaction failure right when inserting into kv_settings (after DELETE FROM configs/favorites/user_proxies/kv_settings/fusion_calibration and inserts into proxies/configs/favorites have already run inside the tx!).
	if _, err := st.db.Exec(`
		CREATE TRIGGER fail_settings_insert BEFORE INSERT ON kv_settings
		BEGIN
			SELECT RAISE(ABORT, 'injected mid-tx failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	replacement := BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		Configs: []*model.Config{
			{ID: "cfg-new", Title: "新配置", Type: model.ConfigTypeRemote},
		},
		UserProxies: []model.UserProxy{
			{ID: "proxy-new", Name: "新代理", Type: "HTTP", Host: "127.0.0.1", Port: "8080"},
		},
		Favorites: []model.Favorite{
			{Channel: model.Channel{model.KeyName: "新收藏", model.KeyURL: "http://new.example/live.m3u8"}},
		},
		Settings: map[string]string{"theme": "light"},
	}
	raw, err := json.Marshal(replacement)
	if err != nil {
		t.Fatalf("marshal replacement: %v", err)
	}

	if _, err := st.ImportBackup(raw, BackupRestoreReplace); err == nil {
		t.Fatalf("expected error from injected mid-tx failure, got nil")
	}

	// Remove trigger and verify entire previous database state was atomically rolled back!
	if _, err := st.db.Exec(`DROP TRIGGER fail_settings_insert`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	afterRaw, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup after rollback: %v", err)
	}
	var afterPayload BackupPayload
	if err := json.Unmarshal(afterRaw, &afterPayload); err != nil {
		t.Fatalf("unmarshal after: %v", err)
	}
	beforePayload.ExportedAt = time.Time{}
	afterPayload.ExportedAt = time.Time{}
	if !reflect.DeepEqual(afterPayload, beforePayload) {
		t.Fatalf("mid-transaction rollback did not restore exact prior state!\nbefore: %+v\nafter:  %+v", beforePayload, afterPayload)
	}
}

func TestRound54BackupRestoreReplaceClearsRecentlyPlayAndPlaybackProgress(t *testing.T) {
	payload := BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		Configs: []*model.Config{
			{
				ID:       "cfg-restored",
				Title:    "恢复配置",
				Type:     model.ConfigTypeRemote,
				Selected: true,
			},
		},
		Settings: map[string]string{"theme": "light"},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	seedHistoryAndProgress := func(t *testing.T, st *Store) {
		t.Helper()
		if err := st.SaveAndSelectConfig(&model.Config{
			ID:    "cfg-stale",
			Title: "旧配置",
			Type:  model.ConfigTypeLocal,
		}); err != nil {
			t.Fatalf("SaveAndSelectConfig: %v", err)
		}
		if err := st.RecordRecentlyPlayed("cfg-stale", model.Channel{
			model.KeyName: "旧历史频道",
			model.KeyURL:  "http://old.example/live.m3u8",
		}, 10); err != nil {
			t.Fatalf("RecordRecentlyPlayed: %v", err)
		}
		if err := st.SavePlaybackProgress(model.PlaybackProgress{
			ID:          "catchup:cfg-stale:prog-1",
			Kind:        "catchup",
			PositionSec: 123.5,
			DurationSec: 3600,
			UpdatedAt:   time.Unix(1700006000, 0),
		}); err != nil {
			t.Fatalf("SavePlaybackProgress: %v", err)
		}
	}

	t.Run("replace_clears_history_and_progress", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()
		seedHistoryAndProgress(t, st)

		if _, err := st.ImportBackup(raw, BackupRestoreReplace); err != nil {
			t.Fatalf("ImportBackup(replace): %v", err)
		}

		recent, err := st.ListRecentlyPlayed(20)
		if err != nil {
			t.Fatalf("ListRecentlyPlayed: %v", err)
		}
		if len(recent) != 0 {
			t.Fatalf("expected recently_play cleared on replace, got %d rows: %+v", len(recent), recent)
		}

		if prog, ok, err := st.GetPlaybackProgress("catchup:cfg-stale:prog-1"); err != nil || ok {
			t.Fatalf("expected playback_progress cleared on replace, got ok=%v prog=%+v err=%v", ok, prog, err)
		}
	})

	t.Run("merge_preserves_history_and_progress", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()
		seedHistoryAndProgress(t, st)

		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("ImportBackup(merge): %v", err)
		}

		recent, err := st.ListRecentlyPlayed(20)
		if err != nil {
			t.Fatalf("ListRecentlyPlayed: %v", err)
		}
		if len(recent) != 1 || recent[0].ConfigID != "cfg-stale" {
			t.Fatalf("expected recently_play preserved on merge, got %+v", recent)
		}

		prog, ok, err := st.GetPlaybackProgress("catchup:cfg-stale:prog-1")
		if err != nil || !ok || prog.PositionSec != 123.5 {
			t.Fatalf("expected playback_progress preserved on merge, got ok=%v prog=%+v err=%v", ok, prog, err)
		}
	})

	t.Run("replace_with_legacy_v1_omitting_optional_sections_clears_history_and_progress", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()
		seedHistoryAndProgress(t, st)

		// Older v1 backup omitting optional fusionCalibrations, recentlyPlayed, and playbackProgress keys.
		legacyRaw := []byte(`{
			"version": 1,
			"exportedAt": "2026-01-01T00:00:00Z",
			"settings": {"theme": "light"},
			"configs": [{"id": "cfg-legacy", "title": "旧版备份配置", "configType": "remote", "selected": true}],
			"favorites": [],
			"userProxies": []
		}`)

		if _, err := st.ImportBackup(legacyRaw, BackupRestoreReplace); err != nil {
			t.Fatalf("ImportBackup(legacy replace): %v", err)
		}

		recent, err := st.ListRecentlyPlayed(20)
		if err != nil || len(recent) != 0 {
			t.Fatalf("expected recently_play cleared on legacy replace, got len=%d err=%v", len(recent), err)
		}
		if prog, ok, err := st.GetPlaybackProgress("catchup:cfg-stale:prog-1"); err != nil || ok {
			t.Fatalf("expected playback_progress cleared on legacy replace, got ok=%v prog=%+v err=%v", ok, prog, err)
		}
		if _, err := st.GetConfig("cfg-legacy"); err != nil {
			t.Fatalf("expected cfg-legacy restored: %v", err)
		}
	})
}

func TestRound54BackupRestoreBlocksPreRestoreInFlightCAS(t *testing.T) {
	modes := []struct {
		name string
		mode BackupRestoreMode
	}{
		{name: "replace", mode: BackupRestoreReplace},
		{name: "merge", mode: BackupRestoreMerge},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Open(":memory:")
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer st.Close()

			// Seed target config at rev = 1.
			orig := &model.Config{
				ID:        "cfg-race",
				Title:     "原始源",
				Type:      model.ConfigTypeRemote,
				RemoteURL: "https://old.example.com/live.m3u",
				Selected:  true,
			}
			if err := st.SaveAndSelectConfig(orig); err != nil {
				t.Fatalf("SaveAndSelectConfig orig: %v", err)
			}
			expectedRev, err := st.GetConfigRev("cfg-race")
			if err != nil {
				t.Fatalf("GetConfigRev: %v", err)
			}
			if expectedRev != 1 {
				t.Fatalf("expected initial rev 1, got %d", expectedRev)
			}

			// Also seed another config with a higher rev to verify restored rev exceeds maxExistingRev too.
			other := &model.Config{
				ID:        "cfg-high-rev",
				Title:     "高版本源",
				Type:      model.ConfigTypeRemote,
				RemoteURL: "https://other.example.com/v1.m3u",
			}
			if err := st.SaveConfig(other); err != nil {
				t.Fatalf("SaveConfig other: %v", err)
			}
			for range 4 {
				if _, err := st.UpdateConfigMetadata(other); err != nil {
					t.Fatalf("UpdateConfigMetadata other: %v", err)
				}
			}
			otherRev, err := st.GetConfigRev("cfg-high-rev")
			if err != nil || otherRev < 5 {
				t.Fatalf("expected otherRev >= 5, got %d (err=%v)", otherRev, err)
			}

			// Simulate an in-flight refresh that captured expectedRev = 1 before restore.
			staleRefreshed := &model.Config{
				ID:        "cfg-race",
				Title:     "过期刷新结果",
				Type:      model.ConfigTypeRemote,
				RemoteURL: "https://stale-refresh.example.com/old.m3u",
			}
			stalePrep, err := PrepareConfigSave(staleRefreshed)
			if err != nil {
				t.Fatalf("PrepareConfigSave stale: %v", err)
			}

			// Restore backup containing the same ID with a different URL.
			backupPayload := BackupPayload{
				Version:    currentBackupVersion,
				ExportedAt: time.Now().UTC(),
				Settings:   map[string]string{},
				Configs: []*model.Config{
					{
						ID:        "cfg-race",
						Title:     "备份恢复源",
						Type:      model.ConfigTypeRemote,
						RemoteURL: "https://restored.example.com/new.m3u",
						Selected:  true,
					},
				},
				Favorites:          []model.Favorite{},
				UserProxies:        []model.UserProxy{},
				FusionCalibrations: []model.FusionCalibration{},
				RecentlyPlayed:     []model.RecentlyPlay{},
				PlaybackProgress:   []model.PlaybackProgress{},
			}
			raw, err := json.Marshal(backupPayload)
			if err != nil {
				t.Fatalf("marshal backup: %v", err)
			}
			if _, err := st.ImportBackup(raw, tc.mode); err != nil {
				t.Fatalf("ImportBackup(%s): %v", tc.name, err)
			}

			// Stale in-flight CAS write with pre-restore expectedRev = 1 MUST fail with ErrConfigConflict.
			if _, err := st.SavePreparedConfigCAS(stalePrep, expectedRev); !errors.Is(err, ErrConfigConflict) {
				t.Fatalf("SavePreparedConfigCAS(stale, rev=%d) err = %v, want ErrConfigConflict", expectedRev, err)
			}

			// Restored config URL and strictly bumped rev (> otherRev) must remain intact.
			got, err := st.GetConfig("cfg-race")
			if err != nil {
				t.Fatalf("GetConfig after stale CAS: %v", err)
			}
			if got.RemoteURL != "https://restored.example.com/new.m3u" {
				t.Fatalf("restored RemoteURL overwritten: got %q, want %q", got.RemoteURL, "https://restored.example.com/new.m3u")
			}
			if got.Rev <= otherRev {
				t.Fatalf("restored rev = %d, want strictly > maxExistingRev (%d)", got.Rev, otherRev)
			}

			// A fresh CAS using the post-restore rev must succeed cleanly.
			freshCfg := *got
			freshCfg.Title = "恢复后新刷新"
			freshPrep, err := PrepareConfigSave(&freshCfg)
			if err != nil {
				t.Fatalf("PrepareConfigSave fresh: %v", err)
			}
			nextRev, err := st.SavePreparedConfigCAS(freshPrep, got.Rev)
			if err != nil {
				t.Fatalf("SavePreparedConfigCAS(fresh, rev=%d) failed: %v", got.Rev, err)
			}
			if nextRev != got.Rev+1 {
				t.Fatalf("nextRev = %d, want %d", nextRev, got.Rev+1)
			}
		})
	}
}

func TestRound54BackupExportAndRestoreRecentlyPlayedAndPlaybackProgress(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer src.Close()

	if err := src.SaveConfig(&model.Config{ID: "cfg-sports", Title: "Sports", Type: model.ConfigTypeLocal}); err != nil {
		t.Fatal(err)
	}
	histCh := model.Channel{
		model.KeyName:          "CCTV-5 体育",
		model.KeyURL:           "https://live.example.com/cctv5.m3u8",
		model.KeyGroupTitle:    "体育",
		model.KeyHTTPUserAgent: "KankanSports/2.0",
	}
	if err := src.RecordRecentlyPlayed("cfg-sports", histCh.Clone(), 20); err != nil {
		t.Fatalf("RecordRecentlyPlayed: %v", err)
	}
	wantProg := model.PlaybackProgress{
		ID:          "net:https://live.example.com/vod/match.mp4",
		Kind:        "network",
		PositionSec: 45,
		DurationSec: 3600,
		UpdatedAt:   time.Unix(1700010000, 0),
	}
	if err := src.SavePlaybackProgress(wantProg); err != nil {
		t.Fatalf("SavePlaybackProgress: %v", err)
	}

	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	if !strings.Contains(string(raw), `"recentlyPlayed"`) || !strings.Contains(string(raw), `"playbackProgress"`) {
		t.Fatalf("exported backup missing recentlyPlayed or playbackProgress keys:\n%s", string(raw))
	}

	for _, tc := range []struct {
		name string
		mode BackupRestoreMode
	}{
		{name: "replace_into_empty", mode: BackupRestoreReplace},
		{name: "merge_into_empty", mode: BackupRestoreMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst, err := Open(":memory:")
			if err != nil {
				t.Fatalf("Open dst: %v", err)
			}
			defer dst.Close()

			summary, err := dst.ImportBackup(raw, tc.mode)
			if err != nil {
				t.Fatalf("ImportBackup(%s): %v", tc.name, err)
			}
			if summary.RecentlyPlayed != 1 || summary.PlaybackProgress != 1 {
				t.Fatalf("summary mismatch: got %+v, want RecentlyPlayed=1 PlaybackProgress=1", summary)
			}

			recent, err := dst.ListRecentlyPlayed(20)
			if err != nil {
				t.Fatalf("ListRecentlyPlayed: %v", err)
			}
			wantKey := histCh.Clone().RecomputeKey()
			if len(recent) != 1 || recent[0].Key != wantKey || recent[0].ConfigID != "cfg-sports" || recent[0].Channel.Name() != "CCTV-5 体育" {
				t.Fatalf("restored recently_play mismatch: got %+v, want key=%q", recent, wantKey)
			}

			gotProg, ok, err := dst.GetPlaybackProgress(wantProg.ID)
			if err != nil || !ok {
				t.Fatalf("GetPlaybackProgress: ok=%v err=%v", ok, err)
			}
			if gotProg.PositionSec != 45 || gotProg.DurationSec != 3600 || gotProg.Kind != "network" || gotProg.UpdatedAt.Unix() != wantProg.UpdatedAt.Unix() {
				t.Fatalf("restored playback_progress mismatch: got %+v, want %+v", gotProg, wantProg)
			}
		})
	}

	t.Run("merge_preserves_existing_and_canonicalizes_header_distinct_history", func(t *testing.T) {
		dst, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open dst: %v", err)
		}
		defer dst.Close()

		// Seed local history with the SAME URL & name as histCh, but DIFFERENT User-Agent header.
		localCh := model.Channel{
			model.KeyName:          "CCTV-5 体育",
			model.KeyURL:           "https://live.example.com/cctv5.m3u8",
			model.KeyGroupTitle:    "体育",
			model.KeyHTTPUserAgent: "LocalUA/1.0",
		}
		if err := dst.RecordRecentlyPlayed("cfg-local", localCh.Clone(), 20); err != nil {
			t.Fatalf("RecordRecentlyPlayed local: %v", err)
		}
		if err := dst.SavePlaybackProgress(model.PlaybackProgress{
			ID:          "local:keep-me",
			Kind:        "local",
			PositionSec: 90,
			DurationSec: 600,
			UpdatedAt:   time.Unix(1700009000, 0),
		}); err != nil {
			t.Fatalf("SavePlaybackProgress local: %v", err)
		}

		// Tamper exported backup history key to a stale non-canonical key to verify Merge recomputes canonical key.
		var payload BackupPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("unmarshal backup: %v", err)
		}
		payload.RecentlyPlayed[0].Key = "stale-wrong-history-key"
		payload.RecentlyPlayed[0].Channel[model.KeyChannelKey] = "stale-wrong-history-key"
		tamperedRaw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal tampered backup: %v", err)
		}

		if _, err := dst.ImportBackup(tamperedRaw, BackupRestoreMerge); err != nil {
			t.Fatalf("ImportBackup(merge): %v", err)
		}

		// Both header-distinct channels must coexist without colliding!
		recent, err := dst.ListRecentlyPlayed(20)
		if err != nil {
			t.Fatalf("ListRecentlyPlayed: %v", err)
		}
		if len(recent) != 2 {
			t.Fatalf("expected 2 header-distinct history rows after merge, got %d: %+v", len(recent), recent)
		}
		keys := map[string]bool{}
		for _, r := range recent {
			keys[r.Key] = true
		}
		if !keys[localCh.Clone().RecomputeKey()] || !keys[histCh.Clone().RecomputeKey()] {
			t.Fatalf("missing expected canonical keys after merge: got=%v", keys)
		}

		// Both local and backed-up playback progress rows must exist.
		if p, ok, err := dst.GetPlaybackProgress("local:keep-me"); err != nil || !ok || p.PositionSec != 90 {
			t.Fatalf("local playback progress lost on merge: ok=%v p=%+v err=%v", ok, p, err)
		}
		if p, ok, err := dst.GetPlaybackProgress(wantProg.ID); err != nil || !ok || p.PositionSec != 45 {
			t.Fatalf("backed-up playback progress missing on merge: ok=%v p=%+v err=%v", ok, p, err)
		}
	})
}

func TestScanBackupJSONCapturesTopLevelValues(t *testing.T) {
	const configs = `[ { "channels" : [{"name":"A\"}],:{\\B"}] } ]`
	raw := []byte(`{
 "ver\u0073ion" : 1,
 "configs" : ` + configs + `,
 "settings" : { "theme" : "dark" },
 "exportedAt" : "2026-12-01T00:00:00Z"
}`)
	sections := make(map[string][]byte)
	if err := scanBackupJSON(raw, sections); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"version":    "1",
		"configs":    configs,
		"settings":   `{ "theme" : "dark" }`,
		"exportedAt": `"2026-12-01T00:00:00Z"`,
	} {
		if got := string(sections[key]); got != want {
			t.Errorf("section %q = %q, want %q", key, got, want)
		}
	}
	for _, malformed := range []string{`{"configs":[{"channels":[`, `{"version":1,"ver\u0073ion":2}`, string(raw) + ` {}`} {
		if err := scanBackupJSON([]byte(malformed), make(map[string][]byte)); err == nil {
			t.Errorf("accepted invalid backup JSON %q", malformed)
		}
	}
}

func TestFavoriteRestoreVisibleAcrossOpenHandles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.db")
	reader, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	writer, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	a := model.Channel{model.KeyName: "News", model.KeyURL: "https://example.com/live"}
	b := a.Clone()
	b[model.KeyGroupTitle] = "Regional"
	key := a.RecomputeKey()
	raw, err := json.Marshal(BackupPayload{Version: currentBackupVersion, ExportedAt: time.Now(), Favorites: []model.Favorite{
		{Key: key, Channel: a}, {Key: "older-row", Channel: b, Seq: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ImportBackup(raw, BackupRestoreMerge); err != nil {
		t.Fatal(err)
	}
	rows, err := reader.ListFavorites()
	if err != nil || len(rows) != 2 {
		t.Fatalf("favorites = %v, %v", rows, err)
	}
	if rows[1].Key != "older-row" || rows[1].Channel.EntryID() != "older-row" {
		t.Errorf("second snapshot lost its stored row identity: %v", rows[1])
	}
	if n, err := reader.DeleteFavorites([]string{key}); err != nil || n != 1 {
		t.Fatalf("delete = %d, %v", n, err)
	}
	if added, err := reader.ToggleFavorite(b); err != nil || added {
		t.Errorf("toggle of remaining snapshot added = %v, err = %v", added, err)
	}
	if rows, err := reader.ListFavorites(); err != nil || len(rows) != 0 {
		t.Fatalf("remaining favorites = %v, %v", rows, err)
	}
}

func TestExportRejectsDamagedChannelSnapshots(t *testing.T) {
	for _, tc := range []struct{ table, column string }{
		{"configs", "headers_json"}, {"config_last_play", "last_play_json"}, {"favorites", "channel_json"}, {"recently_play", "channel_json"},
	} {
		t.Run(tc.table+"/"+tc.column, func(t *testing.T) {
			st, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			ch := model.Channel{model.KeyURL: "https://example.com/news"}
			cfg := &model.Config{Title: "News", Channels: []model.Channel{ch}, LastPlay: ch}
			if err := st.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			if _, err := st.ToggleFavorite(ch); err != nil {
				t.Fatal(err)
			}
			if err := st.RecordRecentlyPlayed(cfg.ID, ch, 2); err != nil {
				t.Fatal(err)
			}
			if _, err := st.db.Exec("UPDATE "+tc.table+" SET "+tc.column+" = ?", `{"url":"https://example.com","unreadable":{}}`); err != nil {
				t.Fatal(err)
			}
			if data, err := st.ExportBackup(); err == nil || len(data) != 0 {
				t.Fatalf("damaged snapshot exported %d bytes, err = %v", len(data), err)
			}
		})
	}
}

func TestBackupRestoreKeepsNewestLegacyHistorySnapshot(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	// Pre-canonical keys can identify different snapshots of the same channel.
	for _, rec := range []struct {
		key, group    string
		playedAt, seq int
	}{
		{"old", "Old", 10, 100}, {"recent", "Recent", 20, 1}, {"newest", "Newest", 20, 2},
	} {
		raw, err := json.Marshal(model.Channel{model.KeyURL: "https://example.com/news", model.KeyGroupTitle: rec.group})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := src.db.Exec(`INSERT INTO recently_play (key,channel_json,played_at,seq) VALUES (?,?,?,?)`, rec.key, string(raw), rec.playedAt, rec.seq); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	items, err := dst.ListRecentlyPlayed(5)
	if err != nil || len(items) != 1 || items[0].Channel.Group() != "Newest" {
		t.Fatalf("restored history = %v, err = %v", items, err)
	}
}

func TestBackupRoundTripLargeAlternateRoutes(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	ch := model.Channel{model.KeyName: "Station", model.KeyURL: "https://example.test/live"}
	routes := make([]model.Channel, 8192)
	for i := range routes {
		routes[i] = model.Channel{model.KeyURL: "https://example.test/alternate", model.KeyName: strings.Repeat("a", 140)}
	}
	ch.SetSubChannels(routes)
	cfg := &model.Config{ID: "large-routes", Title: "Large routes", Type: model.ConfigTypeRemote,
		RemoteURL: "https://example.test/list.m3u", Channels: []model.Channel{ch}}
	if err := src.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := src.UpdateConfigLastPlay(cfg.ID, ch); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	got, err := dst.GetConfig(cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range []model.Channel{got.Channels[0], got.LastPlay} {
		if count := len(snapshot.SubChannels()); count != len(routes) {
			t.Fatalf("restored %d routes, want %d", count, len(routes))
		}
	}

	cfg.Channels[0].SetSubChannels(append(routes, routes[0]))
	if err := src.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := src.ExportBackup(); err == nil || !strings.Contains(err.Error(), "备用线路数量超过上限") {
		t.Fatalf("export beyond route limit = %v", err)
	}
}

func TestBackupPlaybackProgressRespectsMergeTimestamp(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	incoming := model.PlaybackProgress{ID: "net:https://example.test/movie", Kind: "network",
		PositionSec: 20, DurationSec: 300, UpdatedAt: time.Unix(1_700_000_000, 0)}
	if err := src.SavePlaybackProgress(incoming); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		mode   BackupRestoreMode
		offset time.Duration
		want   float64
	}{
		{"newer local", BackupRestoreMerge, time.Second, 90},
		{"equal timestamp", BackupRestoreMerge, 0, 90},
		{"newer backup", BackupRestoreMerge, -time.Second, 20},
		{"replace", BackupRestoreReplace, time.Second, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			local := incoming
			local.PositionSec = 90
			local.UpdatedAt = local.UpdatedAt.Add(tc.offset)
			if err := dst.SavePlaybackProgress(local); err != nil {
				t.Fatal(err)
			}
			if _, err := dst.ImportBackup(raw, tc.mode); err != nil {
				t.Fatal(err)
			}
			got, ok, err := dst.GetPlaybackProgress(incoming.ID)
			if err != nil || !ok || got.PositionSec != tc.want {
				t.Fatalf("progress = %+v, present = %t, error = %v, want position %v", got, ok, err, tc.want)
			}
		})
	}
}

func TestBackupMergeClearsStaleCachedSelectedProxyAddress(t *testing.T) {
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	proxy := model.UserProxy{
		ID: "merge-proxy", Name: "出口", Type: "HTTP",
		Host: "127.0.0.1", Port: "7890", Username: "alice", Password: "old-pw",
		CreatedAt: time.Unix(1700000300, 0),
	}
	saved, err := dst.SaveUserProxy(proxy)
	if err != nil {
		t.Fatal(err)
	}
	blob := `{"selectProxyID":"` + saved.ID + `","useCustomProxy":true,"customProxyAddr":"` + saved.URLString() + `"}`
	// Seed a legacy cache directly to exercise the rotation repair.
	if _, err := dst.db.Exec("INSERT INTO kv_settings (k, v) VALUES (?, ?)", uiStateSettingKey, blob); err != nil {
		t.Fatal(err)
	}

	payload := secPayload(nil)
	rotated := saved
	rotated.Password = "new-pw"
	payload.UserProxies = []model.UserProxy{rotated}
	if _, err := dst.ImportBackup(secMarshal(t, payload), BackupRestoreMerge); err != nil {
		t.Fatalf("merge import: %v", err)
	}

	raw, ok, err := dst.GetSetting(uiStateSettingKey)
	if err != nil || !ok {
		t.Fatalf("ui_state_v1 = (%q, %t, %v)", raw, ok, err)
	}
	if strings.Contains(raw, "old-pw") {
		t.Fatalf("merge kept the target's stale cached credentials: %s", raw)
	}
	if !strings.Contains(raw, `"customProxyAddr":""`) {
		t.Fatalf("merge did not clear the cached address: %s", raw)
	}
	if _, err := dst.ExportBackup(); err != nil {
		t.Fatalf("export after merge: %v", err)
	}
}

func TestBackupRejectsNonHTTPRemoteURLForMergeConfig(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	payload := secPayload(nil)
	payload.Configs = []*model.Config{{
		ID:        "merge-1",
		Title:     "合并源",
		Type:      model.ConfigTypeMerge,
		RemoteURL: "file:///etc/passwd",
	}}
	if _, err := st.ImportBackup(secMarshal(t, payload), BackupRestoreMerge); err == nil ||
		!strings.Contains(err.Error(), "备份配置 configs[0] 的订阅地址无效") {
		t.Fatalf("ImportBackup error = %v, want the merge remote URL rejection", err)
	}
}

// TestBackupImportPreservesSupportedProxyTypes covers the backup half of the Wave-6
// TLS-to-plaintext downgrade: an export carrying HTTPS/SOCKS5H proxies must import intact
// instead of failing the type check or being rewritten to HTTP.
func TestBackupImportPreservesSupportedProxyTypes(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	payload := secPayload(nil)
	payload.UserProxies = []model.UserProxy{
		{ID: "p-http", Name: "http", Type: "http", Host: "proxy.example.com", Port: "8080"},
		{ID: "p-https", Name: "https", Type: "https", Host: "proxy.example.com", Port: "443"},
		{ID: "p-socks5", Name: "socks5", Type: "SOCKS5", Host: "proxy.example.com", Port: "1080"},
		{ID: "p-socks5h", Name: "socks5h", Type: "SOCKS5H", Host: "proxy.example.com", Port: "1080"},
	}
	if _, err := st.ImportBackup(secMarshal(t, payload), BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup: %v", err)
	}

	wantScheme := map[string]string{
		"p-http":    "http",
		"p-https":   "https",
		"p-socks5":  "socks5",
		"p-socks5h": "socks5h",
	}
	proxies, err := st.ListUserProxies()
	if err != nil {
		t.Fatal(err)
	}
	if len(proxies) != len(wantScheme) {
		t.Fatalf("imported proxies = %d, want %d: %+v", len(proxies), len(wantScheme), proxies)
	}
	for _, p := range proxies {
		scheme, ok := wantScheme[p.ID]
		if !ok {
			t.Errorf("unexpected imported proxy %+v", p)
			continue
		}
		if p.Type != strings.ToUpper(scheme) {
			t.Errorf("proxy %s type = %q, want %q", p.ID, p.Type, strings.ToUpper(scheme))
		}
		if url := p.URLString(); !strings.HasPrefix(url, scheme+"://") {
			t.Errorf("proxy %s URLString = %q, want a %s:// scheme", p.ID, url, scheme)
		}
	}
}

func TestBackupOmitsInvalidAggregateRemoteURLs(t *testing.T) {
	const legacyURL = "file:///tmp/old-list.m3u"
	st := openBookmarkTestStore(t)
	for _, typ := range []model.ConfigType{model.ConfigTypeMerge, model.ConfigTypeLike, model.ConfigTypeAll} {
		id := string(typ)
		if err := st.SaveConfig(&model.Config{ID: id, Type: typ, RemoteURL: legacyURL}); err != nil {
			t.Fatal(err)
		}
		t.Run("save "+id, func(t *testing.T) {
			cfg, err := st.GetConfig(id)
			if err != nil || cfg == nil || cfg.RemoteURL != "" {
				t.Fatalf("saved aggregate config = %+v, %v, want empty RemoteURL", cfg, err)
			}
		})
		// Simulate a database written by an earlier version.
		if _, err := st.db.Exec("UPDATE configs SET remote_url = ? WHERE id = ?", legacyURL, id); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	var payload BackupPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Configs) != 3 {
		t.Fatalf("exported %d configs, want 3", len(payload.Configs))
	}
	for _, cfg := range payload.Configs {
		if cfg.RemoteURL != "" {
			t.Errorf("exported %s RemoteURL = %q, want empty", cfg.Type, cfg.RemoteURL)
		}
		cfg.RemoteURL = legacyURL
	}
	if _, err := st.ImportBackup(secMarshal(t, payload), BackupRestoreReplace); err == nil ||
		!strings.Contains(err.Error(), "订阅地址无效") {
		t.Fatalf("import with legacy URL = %v, want invalid subscription URL", err)
	}
}

func TestBackupReplaceClearsStaleCachedSelectedProxyAddress(t *testing.T) {
	st := openBookmarkTestStore(t)
	// An older backup can contain a valid address that no longer matches the named row.
	const raw = `{"selectProxyID":"named","useCustomProxy":true,"customProxyAddr":"127.0.0.1:7890"}`
	payload := secPayload(map[string]string{uiStateSettingKey: raw})
	payload.UserProxies = []model.UserProxy{{
		ID: "named", Name: "Named", Type: "HTTP", Host: "127.0.0.1", Port: "8080",
	}}
	if _, err := st.ImportBackup(secMarshal(t, payload), BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	const want = `{"selectProxyID":"named","useCustomProxy":true,"customProxyAddr":""}`
	if got, _, err := st.GetSetting(uiStateSettingKey); err != nil || got != want {
		t.Fatalf("restored UI state = %q, %v, want %q", got, err, want)
	}
}

// TestBackupExportOmitsAppManagedCustomLogo pins Wave-7 R1-5: a provider
// snapshot carrying a logo imported into this machine's own logo directory
// exports cleanly without the artwork, while an arbitrary local path still
// fails validation.
func TestBackupExportOmitsAppManagedCustomLogo(t *testing.T) {
	managedLogo := filepath.Join(t.TempDir(), "kankan", "logos", "news.png")
	for _, tc := range []struct {
		name string
		kind model.ConfigType
	}{
		{"remote", model.ConfigTypeRemote},
		{"xtream", model.ConfigTypeXtream},
		{"stalker", model.ConfigTypeStalker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			cfg := &model.Config{
				ID: "provider-" + tc.name, Title: "Provider", Type: tc.kind, RemoteURL: "https://portal.example/list",
				Channels: []model.Channel{{
					model.KeyName: "News", model.KeyURL: "https://cdn.example/live.m3u8", model.KeyTvgLogo: managedLogo,
				}},
			}
			if err := st.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			raw, err := st.ExportBackup()
			if err != nil {
				t.Fatalf("export with imported custom logo: %v", err)
			}
			dst, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
				t.Fatal(err)
			}
			got, err := dst.GetConfig(cfg.ID)
			if err != nil || len(got.Channels) != 1 || got.Channels[0][model.KeyTvgLogo] != "" {
				t.Fatalf("restored config = %+v, err = %v", got, err)
			}

			cfg.Channels[0][model.KeyTvgLogo] = filepath.Join(t.TempDir(), "pictures", "news.png")
			if err := st.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			if data, err := st.ExportBackup(); err == nil || len(data) != 0 {
				t.Fatalf("arbitrary local logo exported %d bytes, err = %v", len(data), err)
			}
		})
	}

	for _, raw := range []string{
		"/home/viewer/.config/kankan/logos/news.png",
		`C:\Users\viewer\AppData\Roaming\kankan\logos\news.png`,
		`\\nas\share\kankan\logos\h~0123456789abcdef.png`,
	} {
		if !isAppManagedCustomLogoPath(raw) {
			t.Errorf("isAppManagedCustomLogoPath(%q) = false", raw)
		}
	}
	for _, raw := range []string{
		"/home/viewer/pictures/news.png",
		"/home/viewer/kankan/other/news.png",
		"kankan/logos/news.png",
		"/home/viewer/kankan/logos/news.jpg",
		"/home/viewer/kankan/logos/.png",
	} {
		if isAppManagedCustomLogoPath(raw) {
			t.Errorf("isAppManagedCustomLogoPath(%q) = true", raw)
		}
	}
}

func TestBackupV2ExcludesLegacyAndLocalSearchHistory(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const history = `["local query"]`
	if err := st.SetSetting(uiStateSettingKey, `{"searchHistory":"[\"local query\"]"}`); err != nil {
		t.Fatal(err)
	}
	data, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	for _, excluded := range []string{"searchHistory", searchHistorySettingKey, "local query"} {
		if strings.Contains(string(data), excluded) {
			t.Fatalf("v2 export contains %q", excluded)
		}
	}
	if _, err := st.ImportBackup(data, BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	if got, err := st.SearchHistory(); err != nil || got != history {
		t.Fatalf("replace lost local history: %q, %v", got, err)
	}
	version := st.SettingsVersion()
	if err := st.SetSearchHistory(""); err != nil {
		t.Fatal(err)
	}
	if st.SettingsVersion() != version {
		t.Fatal("a device-local history write changed the UI-state revision")
	}
}

// TestBackupWebDAVConfigStaysDeviceLocal pins the split introduced after the Batch C
// review: the WebDAV connection lives in its own kv_settings row, is never exported, and
// survives both merge and replace restores.
func TestBackupWebDAVConfigStaysDeviceLocal(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := src.SaveConfig(&model.Config{ID: "backup-src", Title: "Source", Type: model.ConfigTypeBlank}); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	const deviceSecret = "device-test-secret-a"
	localFields := map[string]string{
		"endpointURL": "https://dav.example.test/dav/",
		"username":    "alice",
		"Password":    deviceSecret,
		"remotePath":  "backup.json",
	}
	localJSON, err := jsonv2.Marshal(localFields)
	if err != nil {
		t.Fatal(err)
	}
	local := string(localJSON)
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err := dst.SaveDeviceLocalSetting(WebDAVLocalSettingKey, local); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []BackupRestoreMode{BackupRestoreMerge, BackupRestoreReplace} {
		t.Run(string(mode), func(t *testing.T) {
			if _, err := dst.ImportBackup(raw, mode); err != nil {
				t.Fatalf("ImportBackup(%s): %v", mode, err)
			}
			got, ok, err := dst.GetSetting(WebDAVLocalSettingKey)
			if err != nil || !ok || got != local {
				t.Fatalf("device-local WebDAV settings after %s = %q, present=%t, err=%v", mode, got, ok, err)
			}
			exported, err := dst.ExportBackup()
			if err != nil {
				t.Fatalf("ExportBackup after %s: %v", mode, err)
			}
			for _, secret := range []string{WebDAVLocalSettingKey, deviceSecret, "dav.example.test"} {
				if strings.Contains(string(exported), secret) {
					t.Fatalf("export after %s leaked %q: %s", mode, secret, exported)
				}
			}
		})
	}
}

// TestBackupCannotImportDeviceLocalWebDAVKey makes sure a hand-edited or hostile payload
// cannot overwrite the local connection.
func TestBackupCannotImportDeviceLocalWebDAVKey(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := src.SaveConfig(&model.Config{ID: "backup-src", Title: "Source", Type: model.ConfigTypeBlank}); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := jsonv2.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	settings, ok := top["settings"].(map[string]any)
	if !ok {
		t.Fatalf("settings section = %T", top["settings"])
	}
	settings[WebDAVLocalSettingKey] = `{"endpointURL":"https://attacker.example/"}`
	mutated, err := jsonv2.Marshal(top)
	if err != nil {
		t.Fatal(err)
	}

	const local = `{"endpointURL":"https://dav.example.test/dav/","username":"alice"}`
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err := dst.SaveDeviceLocalSetting(WebDAVLocalSettingKey, local); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.ImportBackup(mutated, BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup: %v", err)
	}
	got, ok, err := dst.GetSetting(WebDAVLocalSettingKey)
	if err != nil || !ok || got != local {
		t.Fatalf("imported payload overwrote device-local WebDAV settings: %q, present=%t, err=%v", got, ok, err)
	}
}

// TestBackupScrubsLegacyWebDAVUIState accepts a backup written by the first WebDAV build
// and strips its plaintext credentials from the restored ui_state_v1.
func TestBackupScrubsLegacyWebDAVUIState(t *testing.T) {
	const legacySecret = "legacy-test-secret-b"
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := src.SaveConfig(&model.Config{ID: "backup-src", Title: "Source", Type: model.ConfigTypeBlank}); err != nil {
		t.Fatal(err)
	}
	if err := src.SetSetting(uiStateSettingKey, `{"appearance":"跟随系统"}`); err != nil {
		t.Fatal(err)
	}

	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := jsonv2.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	settings := top["settings"].(map[string]any)
	var uiState map[string]any
	if err := jsonv2.Unmarshal([]byte(settings[uiStateSettingKey].(string)), &uiState); err != nil {
		t.Fatal(err)
	}
	uiState["webdavEndpointURL"] = "https://dav.example.test/dav/"
	uiState["webdavUsername"] = "alice"
	uiState["webdavPassword"] = legacySecret
	uiState["webdavRemotePath"] = "/nested/backup.json"
	encoded, err := jsonv2.Marshal(uiState)
	if err != nil {
		t.Fatal(err)
	}
	settings[uiStateSettingKey] = string(encoded)
	mutated, err := jsonv2.Marshal(top)
	if err != nil {
		t.Fatal(err)
	}

	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(mutated, BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup rejected a legacy WebDAV ui_state: %v", err)
	}
	restored, _, err := dst.GetSetting(uiStateSettingKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range legacyWebDAVUIStateFields {
		if strings.Contains(restored, `"`+field+`"`) {
			t.Fatalf("restored ui_state_v1 kept %s: %s", field, restored)
		}
	}
	if strings.Contains(restored, legacySecret) {
		t.Fatalf("restored ui_state_v1 kept the plaintext credential: %s", restored)
	}
	exported, err := dst.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	if strings.Contains(string(exported), legacySecret) {
		t.Fatalf("export leaked the legacy WebDAV credential")
	}
}

// TestExportScrubsLegacyWebDAVFieldsFromLocalUIState covers an upgraded local store that
// still carries the old fields in ui_state_v1: export must succeed and drop them, even
// when the draft value would previously have failed backup validation.
func TestExportScrubsLegacyWebDAVFieldsFromLocalUIState(t *testing.T) {
	const draftSecret = "draft-test-secret-c"
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SaveConfig(&model.Config{ID: "cfg", Title: "Config", Type: model.ConfigTypeBlank}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(uiStateSettingKey, `{"appearance":"跟随系统"}`); err != nil {
		t.Fatal(err)
	}

	raw, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := jsonv2.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	uiState := top["settings"].(map[string]any)[uiStateSettingKey].(string)
	err = st.SetSetting(uiStateSettingKey, strings.TrimSuffix(strings.TrimSpace(uiState), "}")+
		`,"webdavEndpointURL":"dav.example.test/dav","webdavRemotePath":"/backup.json","webdavPassword":"`+draftSecret+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	exported, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup rejected a legacy draft: %v", err)
	}
	for _, secret := range []string{"webdavRemotePath", draftSecret, "dav.example.test"} {
		if strings.Contains(string(exported), secret) {
			t.Fatalf("export kept %q: %s", secret, exported)
		}
	}
}

func TestBackupExportsLegacyOversizedVODMetadata(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	long := "x" + strings.Repeat("界", 24<<10)
	want := long[:(8<<10)-1]
	route := model.Channel{model.KeyURL: "https://example.test/alternate.mp4", model.KeyVODPlot: long}
	routes, err := json.Marshal([]model.Channel{route})
	if err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{model.KeyName: "Legacy movie", model.KeyURL: "https://example.test/movie.mp4",
		model.KeyMediaMode: "vod", model.KeyVODPlot: long, model.KeyVODRating: long,
		model.KeyVODAdded: long, model.KeySubChannels: string(routes)}
	if _, err := src.ToggleFavorite(ch); err != nil {
		t.Fatal(err)
	}
	if err := src.RecordRecentlyPlayed("", ch, 10); err != nil {
		t.Fatal(err)
	}
	check := func(st *Store, expected string) {
		t.Helper()
		favs, err := st.ListFavorites()
		if err != nil || len(favs) != 1 {
			t.Fatalf("favorites: %d, %v", len(favs), err)
		}
		recents, err := st.ListRecentlyPlayed(10)
		if err != nil || len(recents) != 1 {
			t.Fatalf("recents: %d, %v", len(recents), err)
		}
		for _, ch := range []model.Channel{favs[0].Channel, recents[0].Channel} {
			for _, key := range []string{model.KeyVODPlot, model.KeyVODRating, model.KeyVODAdded} {
				if got := ch[key]; got != expected {
					t.Errorf("%s: got %d bytes, want %d", key, len(got), len(expected))
				}
			}
			var routes []model.Channel
			if err := json.Unmarshal([]byte(ch[model.KeySubChannels]), &routes); err != nil || len(routes) != 1 ||
				routes[0][model.KeyVODPlot] != expected {
				t.Errorf("alternate route was not preserved with expected metadata: %v", err)
			}
		}
	}
	for _, sel := range []BackupSelection{AllBackupSections(), {Favorites: true, RecentlyPlayed: true}} {
		raw, err := src.ExportBackupSelected(sel)
		if err != nil {
			t.Fatal(err)
		}
		dst, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Close()
		if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
			t.Fatal(err)
		}
		check(dst, want)
	}
	check(src, long)
}

func TestBackupRestoreClampsPlaybackVolumeBeforePersisting(t *testing.T) {
	for _, mode := range []BackupRestoreMode{BackupRestoreMerge, BackupRestoreReplace} {
		for _, test := range []struct {
			name, settings string
			want           float64
			invalid        bool
		}{
			{"legacy", `{"playbackVolume":1.75}`, 1, false},
			{"off", `{"allowVolumeBoost":false,"playbackVolume":1.75}`, 1, false},
			{"enabled", `{"allowVolumeBoost":true,"playbackVolume":1.75}`, 1.75, false},
			{"upper", `{"allowVolumeBoost":true,"playbackVolume":3}`, 2, false},
			{"lower", `{"allowVolumeBoost":true,"playbackVolume":-1}`, 0, false},
			{"nonfinite", `{"allowVolumeBoost":true,"playbackVolume":1e999}`, 0, true},
		} {
			t.Run(string(mode)+"/"+test.name, func(t *testing.T) {
				st, err := Open(":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				raw, err := json.Marshal(BackupPayload{
					Version: currentBackupVersion, ExportedAt: time.Now(),
					Settings: map[string]string{uiStateSettingKey: test.settings},
				})
				if err != nil {
					t.Fatal(err)
				}
				_, err = st.ImportBackup(raw, mode)
				if test.invalid {
					if err == nil {
						t.Fatal("nonfinite playback volume was accepted")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				saved, ok, err := st.GetSetting(uiStateSettingKey)
				if err != nil || !ok {
					t.Fatalf("restored setting unavailable: %v", err)
				}
				var settings struct {
					PlaybackVolume float64 `json:"playbackVolume"`
				}
				if err := json.Unmarshal([]byte(saved), &settings); err != nil || settings.PlaybackVolume != test.want {
					t.Fatalf("saved %s, want playbackVolume %v (%v)", saved, test.want, err)
				}
			})
		}
	}
}

func TestValidateBackupShortcutsSettingCrossPlatformCmdCtrlAliasing(t *testing.T) {
	// Reject simultaneous cmd+ctrl modifiers.
	if err := ValidateBackupShortcutsSetting(`{"main.refresh":"cmd+ctrl+k"}`); err == nil {
		t.Fatal("expected cmd+ctrl+k to be rejected")
	}

	// Reject ctrl+f when main.focus_search keeps default cmd+f (collides on Windows/Linux).
	if err := ValidateBackupShortcutsSetting(`{"main.refresh":"ctrl+f"}`); err == nil {
		t.Fatal("expected ctrl+f colliding with default cmd+f to be rejected")
	}

	// Reject cmd+k and ctrl+k assigned to two actions in the same scope.
	if err := ValidateBackupShortcutsSetting(`{"main.refresh":"cmd+k","main.add_config":"ctrl+k"}`); err == nil {
		t.Fatal("expected same-scope cmd+k and ctrl+k collision to be rejected")
	}

	// Accept ctrl+f on main.refresh once main.focus_search is explicitly unbound.
	if err := ValidateBackupShortcutsSetting(`{"main.focus_search":"","main.refresh":"ctrl+f"}`); err != nil {
		t.Fatalf("expected ctrl+f with main.focus_search unbound to succeed, got: %v", err)
	}

	// Accept cmd+k in ScopeMain and ctrl+k in ScopePlayer (distinct scopes).
	if err := ValidateBackupShortcutsSetting(`{"main.refresh":"cmd+k","player.reconnect":"ctrl+k"}`); err != nil {
		t.Fatalf("expected cross-scope cmd+k / ctrl+k to succeed, got: %v", err)
	}
}

func TestBackupRoundTripCatchupTemplateWithSpaceInPlaceholder(t *testing.T) {
	const (
		channelTpl = "https://tv.example.com/archive?start={utc:%Y-%m-%d %H:%M:%S}"
		legacyTpl  = "https://tv.example.com/archive?start=${(b)yyyy-MM-dd HH:mm:ss}&end=${(e)yyyy-MM-dd HH:mm:ss}"
		protoRel   = "//tv.example.com/archive?start={utc:%Y-%m-%d %H:%M:%S}"
	)
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	cfg := &model.Config{
		ID:            "cfg-catchup-space",
		Title:         "Catchup Templates",
		Type:          model.ConfigTypeRemote,
		RemoteURL:     "https://tv.example.com/list.m3u",
		Catchup:       "default",
		CatchupSource: channelTpl,
		Channels: []model.Channel{
			{
				model.KeyName:          "CCTV-1",
				model.KeyURL:           "https://tv.example.com/live/1.m3u8",
				model.KeyCatchup:       "default",
				model.KeyCatchupSource: channelTpl,
			},
			{
				model.KeyName:          "CCTV-2",
				model.KeyURL:           "https://tv.example.com/live/2.m3u8",
				model.KeyCatchup:       "default",
				model.KeyCatchupSource: legacyTpl,
			},
			{
				model.KeyName:          "CCTV-3",
				model.KeyURL:           "https://tv.example.com/live/3.m3u8",
				model.KeyCatchup:       "default",
				model.KeyCatchupSource: protoRel,
			},
		},
	}
	if err := src.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup failed on valid catch-up template with placeholder space: %v", err)
	}

	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup: %v", err)
	}
	restored, err := dst.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if restored.CatchupSource != channelTpl {
		t.Fatalf("config CatchupSource = %q, want %q", restored.CatchupSource, channelTpl)
	}
	wantTpls := []string{channelTpl, legacyTpl, protoRel}
	if len(restored.Channels) != len(wantTpls) {
		t.Fatalf("restored channels = %d, want %d", len(restored.Channels), len(wantTpls))
	}
	for i, want := range wantTpls {
		if got := restored.Channels[i][model.KeyCatchupSource]; got != want {
			t.Errorf("channel[%d] catchup-source = %q, want %q", i, got, want)
		}
	}
	start := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	if got := m3u.ExpandCatchupURL(restored.Channels[0][model.KeyCatchupSource], start, end); got != "https://tv.example.com/archive?start=2026-12-04%2020:00:00" {
		t.Fatalf("expanded archive URL = %q, want %q", got, "https://tv.example.com/archive?start=2026-12-04%2020:00:00")
	}

	invalidTemplates := []struct {
		name string
		raw  string
	}{
		{"space_outside_placeholder", "https://tv.example.com/archive?start={utc:%Y-%m-%d %H:%M:%S} extra"},
		{"space_in_unrecognized_placeholder", "https://tv.example.com/archive?start={unknown:foo bar}"},
		{"unclosed_placeholder_with_space", "https://tv.example.com/archive?start={utc:%Y-%m-%d %H:%M:%S"},
		{"protocol_relative_space_outside", "//tv.example.com/archive?start={utc:%Y-%m-%d %H:%M:%S} extra"},
		{"placeholder_in_port", "https://tv.example.com:{duration}/archive"},
		{"protocol_relative_placeholder_in_host", "//{utc}.example.com/archive"},
		{"relative_space_outside_placeholder", "?start=hello world"},
		{"relative_malformed_query_escape", "?start=%ZZ"},
		{"relative_path_space_outside_placeholder", "archive /play.m3u8?start={utc:%Y-%m-%d %H:%M:%S}"},
		{"forbidden_file_scheme", "file:///tmp/archive?start={utc:%Y-%m-%d %H:%M:%S}"},
		{"unsupported_ftp_scheme", "ftp://tv.example.com/archive?start={utc:%Y-%m-%d %H:%M:%S}"},
	}
	for _, tc := range invalidTemplates {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if err := validateBackupChannelCatchupSource(tc.raw, false); err == nil {
				t.Errorf("validateBackupChannelCatchupSource(%q) accepted invalid template", tc.raw)
			}
		})
	}
	for _, validRel := range []string{
		"?start={utc:%Y-%m-%d %H:%M:%S}",
		"&start={utc:%Y-%m-%d %H:%M:%S}&duration={duration}",
		"?token=a;b&start={utc}",
		"/archive-{utc:%Y-%m-%d %H:%M:%S}.m3u8",
	} {
		if err := validateBackupChannelCatchupSource(validRel, false); err != nil {
			t.Errorf("validateBackupChannelCatchupSource(%q) rejected valid relative template: %v", validRel, err)
		}
	}
}
