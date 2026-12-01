package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func TestWave31SelectedProxyBackup(t *testing.T) {
	for _, credentials := range []bool{false, true} {
		t.Run(fmt.Sprintf("authenticated=%t", credentials), func(t *testing.T) {
			src := openWave6Store(t)
			p := model.UserProxy{ID: "selected", Type: "SOCKS5", Host: "::1", Port: "1080"}
			if credentials {
				p.Username, p.Password = "user@example", "p:/@ss"
			}
			p, err := src.SaveUserProxy(p)
			if err != nil {
				t.Fatal(err)
			}
			state := func(id, addr string) string {
				return fmt.Sprintf(`{"selectProxyID":%q,"customProxyAddr":%q,"useCustomProxy":true}`, id, addr)
			}
			original := state(p.ID, p.URLString())
			if err := src.SetSetting(uiStateSettingKey, original); err != nil {
				t.Fatal(err)
			}
			raw, err := src.ExportBackup()
			if err != nil {
				t.Fatal(err)
			}
			var payload BackupPayload
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatal(err)
			}
			checkState := func(t *testing.T, raw string) {
				t.Helper()
				var s struct {
					SelectProxyID   string
					CustomProxyAddr string
					UseCustomProxy  bool
				}
				if err := json.Unmarshal([]byte(raw), &s); err != nil || s.SelectProxyID != p.ID || s.CustomProxyAddr != "" || !s.UseCustomProxy {
					t.Fatalf("incorrect selected proxy state: %v", err)
				}
			}
			checkState(t, payload.Settings[uiStateSettingKey])
			if got, _, err := src.GetSetting(uiStateSettingKey); err != nil || got != original {
				t.Fatalf("export changed source settings: %v", err)
			}
			payload.Settings[uiStateSettingKey] = original
			legacy := secMarshal(t, payload)
			for _, mode := range []BackupRestoreMode{BackupRestoreMerge, BackupRestoreReplace} {
				for name, data := range map[string][]byte{"export": raw, "legacy": legacy} {
					t.Run(string(mode)+"/"+name, func(t *testing.T) {
						dst := openWave6Store(t)
						if _, err := dst.ImportBackup(data, mode); err != nil {
							t.Fatal(err)
						}
						got, _, err := dst.GetSetting(uiStateSettingKey)
						if err != nil {
							t.Fatal(err)
						}
						checkState(t, got)
						proxies, err := dst.ListUserProxies()
						if err != nil || len(proxies) != 1 || proxies[0].ID != p.ID || proxies[0].URLString() != p.URLString() {
							t.Fatalf("restored proxy did not match: %v", err)
						}
					})
				}
				if credentials {
					for _, invalid := range []string{state("other", p.URLString()), state(p.ID, "socks5://user:wrong@[::1]:1080")} {
						payload.Settings[uiStateSettingKey] = invalid
						dst := openWave6Store(t)
						if _, err := dst.ImportBackup(secMarshal(t, payload), mode); err == nil || !strings.Contains(err.Error(), "customProxyAddr") {
							t.Fatalf("unmatched credentialed proxy: %v", err)
						}
					}
				}
			}
		})
	}
}

func TestWave31DeletedPlaylistHistoryBackup(t *testing.T) {
	for _, path := range []string{"batch", "single", "existing orphan"} {
		t.Run(path, func(t *testing.T) {
			src := openWave6Store(t)
			cfg := &model.Config{ID: "local", Title: "Playlist", Type: model.ConfigTypeLocal}
			ch := model.Channel{model.KeyURL: "file:///media/example.mp4", model.KeyGroupTitle: "Films"}
			if err := src.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			if err := src.RecordRecentlyPlayed(cfg.ID, ch, 20); err != nil {
				t.Fatal(err)
			}
			var err error
			switch path {
			case "batch":
				_, err = src.DeleteConfigsAndReconcile([]string{cfg.ID})
			case "single":
				err = src.DeleteConfig(cfg.ID)
			case "existing orphan":
				_, err = src.db.Exec(`DELETE FROM configs WHERE id=?`, cfg.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			check := func(st *Store, id string) {
				t.Helper()
				rows, err := st.ListRecentlyPlayed(20)
				if err != nil || len(rows) != 1 || rows[0].ConfigID != id || rows[0].Channel.URL() != ch.URL() || rows[0].Channel[model.KeyGroupTitle] != "Films" {
					t.Fatalf("unexpected history: %+v, %v", rows, err)
				}
			}
			wantID := ""
			if path == "existing orphan" {
				wantID = cfg.ID
			}
			check(src, wantID)
			raw, err := src.ExportBackup()
			if err != nil {
				t.Fatal(err)
			}
			check(src, wantID)
			for _, mode := range []BackupRestoreMode{BackupRestoreReplace, BackupRestoreMerge} {
				dst := openWave6Store(t)
				if _, err := dst.ImportBackup(raw, mode); err != nil {
					t.Fatal(err)
				}
				check(dst, "")
			}
		})
	}
}

func TestWave31BackupConfigCountBoundary(t *testing.T) {
	src := openWave6Store(t)
	_, err := src.db.Exec(`WITH RECURSIVE numbers(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM numbers WHERE i < ?)
		INSERT INTO configs(id,title,config_type,created_at,updated_at)
		SELECT 'cfg-' || i, 'Playlist ' || i, ?, 1, 1 FROM numbers`, maxBackupConfigs, model.ConfigTypeLocal)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	dst := openWave6Store(t)
	summary, err := dst.ImportBackup(raw, BackupRestoreReplace)
	if err != nil || summary.Configs != maxBackupConfigs {
		t.Fatalf("boundary restore: configs=%d err=%v", summary.Configs, err)
	}
	if err := src.SaveConfig(&model.Config{ID: "overflow", Title: "Too many", Type: model.ConfigTypeLocal}); err != nil {
		t.Fatal(err)
	}
	if data, err := src.ExportBackup(); data != nil || err == nil || !strings.Contains(err.Error(), "备份配置数量超过上限") {
		t.Fatalf("overflow export: bytes=%d err=%v", len(data), err)
	}
}
