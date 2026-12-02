package store

import (
	"testing"

	"binggantv/internal/model"
)

func TestMergedLegacyLocalArtworkExports(t *testing.T) {
	const networkLogo = "https://img.example/ok.png"
	src := openWave6Store(t)
	cfg := &model.Config{
		ID:    "legacy",
		Title: "Legacy",
		Type:  model.ConfigTypeMerge,
		Channels: []model.Channel{
			{model.KeyName: "posix", model.KeyURL: "https://example.com/posix", model.KeyTvgLogo: "/media/logo.png"},
			{model.KeyName: "windows", model.KeyURL: "https://example.com/windows", model.KeyTvgLogo: `C:\logo.png`},
			{model.KeyName: "unc", model.KeyURL: "https://example.com/unc", model.KeyTvgLogo: `\\nas\share\logo.png`},
			{model.KeyName: "network", model.KeyURL: "https://example.com/network", model.KeyTvgLogo: networkLogo},
			{
				model.KeyName: "stalker", model.KeyURL: "https://example.com/stalker",
				model.KeyTvgLogo:    "file:///media/stalker.png",
				model.KeyStalkerCmd: "ffmpeg http://portal.example/1", model.KeyStalkerPortal: "http://portal.example",
				model.KeyStalkerMAC: "00:1A:79:11:22:33",
			},
		},
	}
	if err := src.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	want := []string{"", "", "", networkLogo, ""}
	for _, mode := range []BackupRestoreMode{BackupRestoreMerge, BackupRestoreReplace} {
		t.Run(string(mode), func(t *testing.T) {
			dst := openWave6Store(t)
			if _, err := dst.ImportBackup(raw, mode); err != nil {
				t.Fatalf("ImportBackup: %v", err)
			}
			got, err := dst.GetConfig(cfg.ID)
			if err != nil || len(got.Channels) != len(want) {
				t.Fatalf("restored config = %+v, err = %v", got, err)
			}
			for i, logo := range want {
				if got.Channels[i][model.KeyTvgLogo] != logo {
					t.Errorf("channel %d logo = %q, want %q", i, got.Channels[i][model.KeyTvgLogo], logo)
				}
			}
		})
	}
}
