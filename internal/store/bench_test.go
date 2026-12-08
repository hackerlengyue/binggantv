package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
)

func seedBenchStore20k(tb testing.TB) (*Store, string) {
	tb.Helper()
	st, err := Open(filepath.Join(tb.TempDir(), "bench20k.db"))
	if err != nil {
		tb.Fatalf("Open: %v", err)
	}
	tb.Cleanup(func() { _ = st.Close() })

	proxy, err := st.SaveUserProxy(model.UserProxy{
		ID:        "proxy-bench-1",
		Name:      "Bench Proxy",
		Type:      "HTTP",
		Host:      "127.0.0.1",
		Port:      "7890",
		CreatedAt: time.Unix(1700000000, 0),
	})
	if err != nil {
		tb.Fatalf("SaveUserProxy: %v", err)
	}

	const numChannels = 20_000
	channels := make([]model.Channel, numChannels)
	cats := []string{"央视", "卫视", "影视", "体育", "新闻", "少儿", "纪录", "国际"}
	for i := range numChannels {
		cat := cats[i%len(cats)]
		channels[i] = model.Channel{
			model.KeyName:       fmt.Sprintf("Channel HD %05d", i),
			model.KeyURL:        fmt.Sprintf("https://stream.example.test/live/%s/ch_%05d.m3u8?Quality=hd", cat, i),
			model.KeyTvgID:      fmt.Sprintf("epg-%05d", i),
			model.KeyTvgLogo:    fmt.Sprintf("https://cdn.example.test/logos/%05d.png", i%500),
			model.KeyGroupTitle: cat,
		}
	}

	cfg := &model.Config{
		ID:              "cfg-bench-20k",
		Title:           "Bench 20k Stalker/M3U Catalog",
		Type:            model.ConfigTypeStalker,
		RemoteURL:       "https://portal.example.test/stalker_portal/c/",
		EPGURL:          "https://epg.example.test/guide.xml",
		Headers:         map[string]string{"User-Agent": "BenchPlayer/1.0"},
		MetaData:        map[string]string{"mac": "00:1A:79:AA:BB:CC", "endpoint": "https://portal.example.test/portal.php", "token": "tok-initial"},
		Channels:        channels,
		CategoryList:    cats,
		CategoryMap:     model.BuildCategoryOrderMap(cats),
		ChannelCount:    numChannels,
		RefreshInterval: 480,
		ProxyID:         proxy.ID,
		LastPlay:        channels[0].Clone(),
		CreatedAt:       time.Unix(1700000000, 0),
		UpdatedAt:       time.Unix(1700000100, 0),
	}
	if err := st.SaveAndSelectConfig(cfg); err != nil {
		tb.Fatalf("SaveAndSelectConfig: %v", err)
	}
	for i := range 32 {
		if _, err := st.ToggleFavorite(channels[i].Clone()); err != nil {
			tb.Fatalf("ToggleFavorite: %v", err)
		}
	}
	for i := range 16 {
		if err := st.RecordRecentlyPlayed(cfg.ID, channels[100+i].Clone(), 50); err != nil {
			tb.Fatalf("RecordRecentlyPlayed: %v", err)
		}
		if err := st.SavePlaybackProgress(model.PlaybackProgress{
			ID:          fmt.Sprintf("net:https://stream.example.test/vod/%04d.mp4", i),
			Kind:        "network",
			PositionSec: float64(60 + i),
			DurationSec: 3600,
			UpdatedAt:   time.Unix(1700000200+int64(i), 0),
		}); err != nil {
			tb.Fatalf("SavePlaybackProgress: %v", err)
		}
	}
	if err := st.SetSetting("theme", "dark"); err != nil {
		tb.Fatalf("SetSetting: %v", err)
	}
	return st, cfg.ID
}

func BenchmarkBackupExportAndInspect_20k(b *testing.B) {
	st, _ := seedBenchStore20k(b)
	sample, err := st.ExportBackup()
	if err != nil {
		b.Fatalf("initial ExportBackup: %v", err)
	}

	b.Run("Export", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(sample)))
		b.ResetTimer()
		for range b.N {
			raw, err := st.ExportBackup()
			if err != nil || len(raw) == 0 {
				b.Fatalf("ExportBackup: %v", err)
			}
		}
	})

	b.Run("Inspect", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(sample)))
		b.ResetTimer()
		for range b.N {
			sum, err := InspectBackupSummary(sample)
			if err != nil || sum.Configs != 1 {
				b.Fatalf("InspectBackupSummary: sum=%+v err=%v", sum, err)
			}
		}
	})

	b.Run("ExportAndInspect", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(sample)))
		b.ResetTimer()
		for range b.N {
			raw, err := st.ExportBackup()
			if err != nil {
				b.Fatalf("ExportBackup: %v", err)
			}
			sum, err := InspectBackupSummary(raw)
			if err != nil || sum.Configs != 1 {
				b.Fatalf("InspectBackupSummary: sum=%+v err=%v", sum, err)
			}
		}
	})
}

func BenchmarkImportBackupMerge_LegacyFavorites(b *testing.B) {
	st, err := Open(filepath.Join(b.TempDir(), "legacy_favs.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	const (
		existingExtra = 1600
		colliding     = 400
	)
	tx, err := st.db.Begin()
	if err != nil {
		b.Fatalf("Begin: %v", err)
	}
	for i := range existingExtra {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("Extra Favorite %04d", i),
			model.KeyURL:        fmt.Sprintf("https://extra.example.test/stream/%04d.m3u8", i),
			model.KeyGroupTitle: "常看频道",
			model.KeyTvgLogo:    fmt.Sprintf("https://cdn.example.test/extra/%04d.png", i),
		}
		key := ch.RecomputeKey()
		ch[model.KeyEntryID] = key
		rawCh, _ := json.Marshal(ch)
		if _, err := tx.Exec(
			`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)`,
			key, string(rawCh), i, 1700000000+int64(i),
		); err != nil {
			b.Fatalf("insert extra favorite: %v", err)
		}
	}

	incoming := make([]model.Favorite, 0, colliding*2)
	for i := range colliding {
		// Destination already holds a canonical plain favorite at plainKey.
		plain := model.Channel{
			model.KeyName:       fmt.Sprintf("Colliding Base %04d", i),
			model.KeyURL:        fmt.Sprintf("https://collide.example.test/live/%04d.m3u8", i),
			model.KeyGroupTitle: "直播",
		}
		plainKey := plain.RecomputeKey()
		plain[model.KeyEntryID] = plainKey
		rawPlain, _ := json.Marshal(plain)
		if _, err := tx.Exec(
			`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)`,
			plainKey, string(rawPlain), existingExtra+i, 1700010000+int64(i),
		); err != nil {
			b.Fatalf("insert colliding base favorite: %v", err)
		}

		// Canonical owner for the headered route claims headeredKey in incoming, so the
		// distinct second snapshot keeps its legacy key (= plainKey) and collides with
		// destination's canonical occupant at plainKey, invoking freshLegacyFavoriteKeyTx.
		headerOwner := model.Channel{
			model.KeyName:       fmt.Sprintf("Colliding Headered %04d", i),
			model.KeyURL:        fmt.Sprintf("https://collide.example.test/live/%04d.m3u8", i),
			model.KeyHTTPHeader: fmt.Sprintf("X-Auth-Token: token-%04d", i),
			model.KeyGroupTitle: "专线A",
		}
		headerKey := headerOwner.RecomputeKey()
		incoming = append(incoming, model.Favorite{
			Key:       headerKey,
			Channel:   headerOwner,
			Seq:       i * 2,
			CreatedAt: time.Unix(1700020000+int64(i), 0),
		})

		legacyCh := model.Channel{
			model.KeyName:       fmt.Sprintf("Colliding Headered %04d", i),
			model.KeyURL:        fmt.Sprintf("https://collide.example.test/live/%04d.m3u8", i),
			model.KeyHTTPHeader: fmt.Sprintf("X-Auth-Token: token-%04d", i),
			model.KeyGroupTitle: "专线B",
		}
		incoming = append(incoming, model.Favorite{
			Key:       plainKey,
			Channel:   legacyCh,
			Seq:       i*2 + 1,
			CreatedAt: time.Unix(1700025000+int64(i), 0),
		})
	}
	if err := tx.Commit(); err != nil {
		b.Fatalf("Commit seed favorites: %v", err)
	}

	payload := BackupPayload{
		Version:                   currentBackupVersion,
		CheckpointIdentityVersion: checkpointIdentityVersion,
		ExportedAt:                time.Unix(1700030000, 0).UTC(),
		Settings:                  map[string]string{},
		Configs:                   []*model.Config{},
		Favorites:                 incoming,
		UserProxies:               []model.UserProxy{},
	}
	rawBackup, err := json.Marshal(payload)
	if err != nil {
		b.Fatalf("Marshal backup: %v", err)
	}

	// Prime once so steady-state colliding legacy slot lookup (#legacy:0 reuse & scan) is measured deterministically,
	// and verify all 400 #legacy:0 rows were created (proving freshLegacyFavoriteKeyTx ran 400 times).
	if _, err := st.ImportBackupSelected(rawBackup, BackupRestoreMerge, BackupSelection{Favorites: true}); err != nil {
		b.Fatalf("prime ImportBackupSelected: %v", err)
	}
	var legacyCount int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM favorites WHERE instr(key, '#legacy:') > 0`).Scan(&legacyCount); err != nil || legacyCount != colliding {
		b.Fatalf("expected %d #legacy: rows after prime, got %d (err=%v)", colliding, legacyCount, err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		sum, err := st.ImportBackupSelected(rawBackup, BackupRestoreMerge, BackupSelection{Favorites: true})
		if err != nil || sum.Favorites != colliding*2 {
			b.Fatalf("ImportBackupSelected: sum=%+v err=%v", sum, err)
		}
	}
}

func BenchmarkGetConfigMetadata_vs_GetConfig(b *testing.B) {
	st, cfgID := seedBenchStore20k(b)

	b.Run("GetConfig", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			cfg, err := st.GetConfig(cfgID)
			if err != nil || cfg == nil || cfg.ChannelCount != 20_000 {
				b.Fatalf("GetConfig: cfg=%v err=%v", cfg, err)
			}
		}
	})

	b.Run("GetConfigMetadata", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			cfg, err := st.GetConfigMetadata(cfgID)
			if err != nil || cfg == nil || cfg.ChannelCount != 20_000 || cfg.Channels != nil {
				b.Fatalf("GetConfigMetadata: cfg=%v err=%v", cfg, err)
			}
		}
	})
}
