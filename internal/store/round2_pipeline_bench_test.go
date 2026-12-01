package store

import (
	"fmt"
	"testing"

	"binggantv/internal/model"
)

func BenchmarkRestoreBackup10K(b *testing.B) {
	db, err := Open(":memory:")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	channels := make([]model.Channel, 10_000)
	for i := range channels {
		channels[i] = model.Channel{
			model.KeyName:       fmt.Sprintf("Station %d", i),
			model.KeyURL:        fmt.Sprintf("https://provider.example/live/%d.m3u8", i),
			model.KeyGroupTitle: "News",
		}
	}
	if err := db.SaveConfig(&model.Config{ID: "benchmark", Channels: channels}); err != nil {
		b.Fatal(err)
	}
	raw, err := db.ExportBackup()
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := db.ImportBackup(raw, BackupRestoreReplace); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStoreChannelSnapshot(b *testing.B) {
	ch := model.Channel{model.KeyName: "News", model.KeyURL: "https://provider.example/news.m3u8"}
	for _, test := range []struct {
		name string
		run  func(*Store) error
	}{
		{"ToggleFavorite", func(db *Store) error { _, err := db.ToggleFavorite(ch); return err }},
		{"RecordRecentlyPlayed", func(db *Store) error { return db.RecordRecentlyPlayed("source", ch, 10) }},
	} {
		b.Run(test.name, func(b *testing.B) {
			db, err := Open(":memory:")
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { db.Close() })
			b.ReportAllocs()
			for b.Loop() {
				if err := test.run(db); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
