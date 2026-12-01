package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/source"
)

func restoreWave36Backup(t *testing.T, raw []byte, check func(*testing.T, *Store)) {
	t.Helper()
	for _, mode := range []BackupRestoreMode{BackupRestoreReplace, BackupRestoreMerge} {
		t.Run(string(mode), func(t *testing.T) {
			dst := openWave6Store(t)
			if _, err := dst.ImportBackup(raw, mode); err != nil {
				t.Fatal(err)
			}
			check(t, dst)
		})
	}
}

func TestWave36QuickPlayProxyHistory(t *testing.T) {
	const history = `[{"url":"https://example.com/a","httpProxy":"http://user:p%40ss@proxy.example:8080"},{"url":"https://example.com/b","socks5Proxy":"socks5://user:pass@proxy.example:1080"}]`
	src := openWave6Store(t)
	if err := src.SetSetting(quickPlaySettingKey, history); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	restoreWave36Backup(t, raw, func(t *testing.T, dst *Store) {
		got, ok, err := dst.GetSetting(quickPlaySettingKey)
		if err != nil || !ok || got != history {
			t.Fatalf("restored history differs, present=%v err=%v", ok, err)
		}
	})
	for _, field := range []string{"httpProxy", "socks5Proxy"} {
		for _, invalid := range []string{"http://user:pass@:8080", "ftp://user:pass@host:21", "http://host:99999", "http://host:80/path", "http://user:p%00@host:80", "socks5://host:1080\n"} {
			history, err := json.Marshal([]map[string]string{{field: invalid}})
			if err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(BackupPayload{Version: currentBackupVersion, ExportedAt: time.Now(), Settings: map[string]string{quickPlaySettingKey: string(history)}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := src.ImportBackup(payload, BackupRestoreMerge); err == nil || !strings.Contains(err.Error(), field) {
				t.Errorf("expected %s validation error for %q, got %v", field, invalid, err)
			}
		}
	}
}

func TestWave36BackupChannelStringLimit(t *testing.T) {
	src := openWave6Store(t)
	title := strings.Repeat("é", maxBackupStringLen/2)
	for _, name := range []string{title, title + "a"} {
		cfg, err := source.ImportLocalBytes("Playlist", []byte("#EXTM3U\n#EXTINF:-1,"+name+"\nhttps://example.com/news\n"))
		if err != nil {
			t.Fatal(err)
		}
		if err := src.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		raw, err := src.ExportBackup()
		if len(name) > maxBackupStringLen {
			if err == nil || raw != nil {
				t.Fatalf("oversized title: returned %d bytes, err=%v", len(raw), err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		restoreWave36Backup(t, raw, func(t *testing.T, dst *Store) {
			got, err := dst.GetConfig(cfg.ID)
			if err != nil || len(got.Channels) != 1 || got.Channels[0].Name() != name {
				t.Fatalf("title failed to round-trip, err=%v", err)
			}
		})
	}
}

func TestWave36OversizedSnapshotFields(t *testing.T) {
	oversize := strings.Repeat("x", maxBackupStringLen+1)
	for _, place := range []string{"key", "sub-route", "last-play", "favorite", "recent"} {
		t.Run(place, func(t *testing.T) {
			src := openWave6Store(t)
			ch := model.Channel{model.KeyURL: "https://example.com/news"}
			cfg := &model.Config{ID: "local", Title: "Local", Type: model.ConfigTypeLocal}
			var err error
			switch place {
			case "key":
				ch[oversize] = "value"
				cfg.Channels = []model.Channel{ch}
				err = src.SaveConfig(cfg)
			case "sub-route":
				ch.SetSubChannels([]model.Channel{{model.KeyURL: "https://example.com/alt", "custom": oversize}})
				cfg.Channels = []model.Channel{ch}
				err = src.SaveConfig(cfg)
			case "last-play":
				ch["custom"] = oversize
				cfg.LastPlay = ch
				err = src.SaveConfig(cfg)
			case "favorite":
				ch["custom"] = oversize
				_, err = src.ToggleFavorite(ch)
			case "recent":
				ch["custom"] = oversize
				err = src.RecordRecentlyPlayed("", ch, 10)
			}
			if err != nil {
				t.Fatal(err)
			}
			if raw, err := src.ExportBackup(); err == nil || raw != nil {
				t.Fatalf("returned %d bytes, err=%v", len(raw), err)
			}
		})
	}
}

func TestWave36BackupMergedLocalArtwork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "list.m3u")
	if err := os.WriteFile(path, []byte("#EXTM3U\n#EXTINF:-1 tvg-logo=\"logos/news.png\",News\nhttps://example.com/news\n"), 0600); err != nil {
		t.Fatal(err)
	}
	local, err := source.ImportLocalFile(path, "Local")
	if err != nil {
		t.Fatal(err)
	}
	ch := local.Channels[0]
	logo := ch[model.KeyTvgLogo]
	if !strings.HasPrefix(logo, "file:") {
		t.Fatalf("expected local artwork, got %q", logo)
	}
	const networkLogo = "https://example.com/art.png"
	ch.SetSubChannels([]model.Channel{
		{model.KeyURL: "https://example.com/alt", model.KeyTvgLogo: logo},
		{model.KeyURL: "https://example.com/net", model.KeyTvgLogo: networkLogo},
	})
	merged, err := source.BuildMergeResult([]*model.Config{local})
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, ch model.Channel, want string) {
		t.Helper()
		subs := ch.SubChannels()
		if ch[model.KeyTvgLogo] != want || len(subs) != 2 || subs[0][model.KeyTvgLogo] != want || subs[1][model.KeyTvgLogo] != networkLogo {
			t.Fatalf("unexpected primary or alternate artwork: %+v", ch)
		}
	}
	check(t, ch, logo)
	check(t, merged.Channels[0], "")
	src := openWave6Store(t)
	for _, cfg := range []*model.Config{local,
		{ID: "merged", Title: "Merged", Type: model.ConfigTypeMerge, MergeSourceIDs: []string{local.ID}, Channels: merged.Channels},
		{ID: "legacy", Title: "Legacy", Type: model.ConfigTypeMerge, MergeSourceIDs: []string{local.ID}, Channels: []model.Channel{ch}, LastPlay: ch},
	} {
		if err := src.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
	}
	detached := ch.Clone()
	detached[model.KeyMergeSourceID] = local.ID
	if _, err := src.ToggleFavorite(detached); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	restoreWave36Backup(t, raw, func(t *testing.T, dst *Store) {
		for id, want := range map[string]string{local.ID: logo, "merged": "", "legacy": ""} {
			got, err := dst.GetConfig(id)
			if err != nil || len(got.Channels) != 1 {
				t.Fatalf("config %s: %v", id, err)
			}
			check(t, got.Channels[0], want)
			if id == "legacy" {
				check(t, got.LastPlay, want)
			}
		}
		favs, err := dst.ListFavorites()
		if err != nil || len(favs) != 1 {
			t.Fatalf("favorites: %v", err)
		}
		check(t, favs[0].Channel, "")
	})
	if err := src.SaveConfig(&model.Config{ID: "remote", Title: "Remote", Type: model.ConfigTypeRemote, Channels: []model.Channel{ch}}); err != nil {
		t.Fatal(err)
	}
	if raw, err := src.ExportBackup(); err == nil || raw != nil {
		t.Fatalf("remote file artwork: returned %d bytes, err=%v", len(raw), err)
	}
}
