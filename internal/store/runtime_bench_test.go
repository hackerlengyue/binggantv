package store

import (
	"fmt"
	"path/filepath"
	"testing"

	"binggantv/internal/model"
)

func BenchmarkSQLitePlaylist10K(b *testing.B) {
	path := filepath.Join(b.TempDir(), "bench.db")
	s, err := Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	channels := make([]model.Channel, 10_000)
	for i := range channels {
		channels[i] = model.Channel{
			model.KeyName:       fmt.Sprintf("Station %d", i),
			model.KeyGroupTitle: "News",
			model.KeyURL:        fmt.Sprintf("https://provider.example/live/%d.m3u8", i),
		}
	}
	cfg := &model.Config{ID: "benchmark", Channels: channels}
	p, err := PrepareConfigSave(cfg)
	if err != nil {
		b.Fatal(err)
	}
	if err := s.SavePreparedConfig(p); err != nil {
		b.Fatal(err)
	}
	b.Run("GetConfig", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			cfg, err := s.GetConfig("benchmark")
			if err != nil || len(cfg.Channels) != len(channels) {
				b.Fatalf("read config: %v", err)
			}
		}
	})
	b.Run("ListConfigs", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			configs, err := s.ListConfigs()
			if err != nil || len(configs) != 1 || len(configs[0].Channels) != len(channels) {
				b.Fatalf("list configs: %v", err)
			}
		}
	})
	b.Run("ExportBackup", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if data, err := s.ExportBackup(); err != nil || len(data) == 0 {
				b.Fatalf("export backup: %v", err)
			}
		}
	})
	b.Run("PrepareConfigSaveNormalized", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := PrepareConfigSaveNormalized(cfg); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("SavePreparedConfig", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := s.SavePreparedConfig(p); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("OpenAndListSummaries", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			db, err := Open(path)
			if err != nil {
				b.Fatal(err)
			}
			configs, err := db.ListConfigSummaries()
			closeErr := db.Close()
			if err != nil || len(configs) != 1 || configs[0].ChannelCount != len(channels) {
				b.Fatalf("list summaries: %v", err)
			}
			if closeErr != nil {
				b.Fatal(closeErr)
			}
		}
	})
}
