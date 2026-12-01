package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/source"
)

func TestPlaylistLogoWithAndWithoutBase(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:-1 tvg-logo=\"logos/news.png\",News\nhttps://example.com/news\n"
	cfg, err := source.ImportLocalBytes("Pasted", []byte(playlist))
	if err != nil || len(cfg.Channels) != 1 || cfg.Channels[0][model.KeyTvgLogo] != "" {
		t.Fatalf("paste = %+v, err = %v", cfg, err)
	}
	for _, base := range []string{"https://example.com/lists/", "file:///media/lists/"} {
		u, err := url.Parse(base + "news.m3u")
		if err != nil {
			t.Fatal(err)
		}
		result, err := m3u.ParseBytesWithBase([]byte(playlist), u)
		if err != nil || len(result.Channels) != 1 || result.Channels[0][model.KeyTvgLogo] != base+"logos/news.png" {
			t.Fatalf("parse with base %q = %+v, err = %v", u, result, err)
		}
	}
}

func TestBackupNormalizesLegacyPlaylistLogos(t *testing.T) {
	const logo = "logos/news.png"
	ch := model.Channel{model.KeyURL: "https://example.com/news", model.KeyTvgLogo: logo}
	ch.SetSubChannels([]model.Channel{
		{model.KeyURL: "https://example.com/one", model.KeyTvgLogo: "https://example.com/one.png"},
		{model.KeyURL: "https://example.com/two", model.KeyTvgLogo: logo},
	})
	cfg := &model.Config{ID: "paste", Title: "Pasted", Type: model.ConfigTypeLocal, Channels: []model.Channel{ch}, LastPlay: ch}
	src := openWave6Store(t)
	if err := src.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil || bytes.Contains(raw, []byte(logo)) {
		t.Fatalf("export still contains relative logo = %t, err = %v", bytes.Contains(raw, []byte(logo)), err)
	}
	legacy, err := json.Marshal(BackupPayload{Version: currentBackupVersion, ExportedAt: time.Now(), Configs: []*model.Config{cfg}})
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"export": raw, "legacy": legacy} {
		for _, mode := range []BackupRestoreMode{BackupRestoreMerge, BackupRestoreReplace} {
			t.Run(name+"/"+string(mode), func(t *testing.T) {
				dst := openWave6Store(t)
				if _, err := dst.ImportBackup(data, mode); err != nil {
					t.Fatal(err)
				}
				got, err := dst.GetConfig(cfg.ID)
				if err != nil || len(got.Channels) != 1 {
					t.Fatalf("config = %+v, err = %v", got, err)
				}
				for _, snapshot := range []model.Channel{got.Channels[0], got.LastPlay} {
					subs := snapshot.SubChannels()
					if snapshot[model.KeyTvgLogo] != "" || len(subs) != 2 || subs[0][model.KeyTvgLogo] != "https://example.com/one.png" || subs[1][model.KeyTvgLogo] != "" || subs[1].URL() != "https://example.com/two" {
						t.Fatalf("restored snapshot = %+v", snapshot)
					}
				}
			})
		}
	}
}

func TestBackupRejectsUnsafeLogoReferences(t *testing.T) {
	for _, logo := range []string{"javascript:alert(1)", "data:image/png,x", "file:///etc/passwd", "//127.0.0.1/logo", "../logos/news.png", "img/%2e%2e/news.png", "logo%00.png"} {
		ch := model.Channel{model.KeyURL: "https://example.com/news", model.KeyTvgLogo: logo}
		if err := normalizeBackupChannelLogo(ch, false); err == nil {
			t.Errorf("accepted logo %q", logo)
		}
	}
}

func TestBackupCapsMergedAndLegacyGuideLists(t *testing.T) {
	var guides, ids []string
	var members []*model.Config
	for i := range 260 {
		guide := fmt.Sprintf("https://example.com/%03d.xml", i)
		guides = append(guides, guide)
		if i%52 == 0 {
			id := fmt.Sprintf("src-%d", i)
			ids = append(ids, id)
			members = append(members, &model.Config{ID: id, Title: id, EPGURL: guide, Channels: []model.Channel{{model.KeyURL: "https://example.com/" + id, model.KeyName: id}}})
		}
		member := members[len(members)-1]
		member.URLTvgs = append(member.URLTvgs, guide)
	}
	merged, err := source.NewMergeConfig("Merged", ids, members)
	if err != nil {
		t.Fatal(err)
	}
	want := guides[:256]
	if !slices.Equal(merged.URLTvgs, want) {
		t.Fatalf("merged guide list differs, got %d entries", len(merged.URLTvgs))
	}
	src := openWave6Store(t)
	legacy := &model.Config{ID: "legacy", Title: "Legacy", Type: model.ConfigTypeMerge, URLTvgs: append([]string{"", "file:///invalid.xml", guides[0]}, guides...)}
	for _, cfg := range []*model.Config{merged, legacy} {
		if err := src.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []BackupRestoreMode{BackupRestoreMerge, BackupRestoreReplace} {
		t.Run(string(mode), func(t *testing.T) {
			dst := openWave6Store(t)
			if _, err := dst.ImportBackup(raw, mode); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{merged.ID, legacy.ID} {
				got, err := dst.GetConfig(id)
				if err != nil || !slices.Equal(got.URLTvgs, want) {
					t.Fatalf("restored configuration %q has unexpected guides, err = %v", id, err)
				}
			}
		})
	}
}
