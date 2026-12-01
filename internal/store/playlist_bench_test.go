package store

import (
	"fmt"
	"slices"
	"testing"

	"binggantv/internal/model"
)

func BenchmarkPrepareConfigSave10K(b *testing.B) {
	channels := make([]model.Channel, 10_000)
	for i := range channels {
		channels[i] = model.Channel{
			model.KeyName:       fmt.Sprintf("Station %d", i),
			model.KeyGroupTitle: "News",
			model.KeyURL:        fmt.Sprintf("https://example.com/live/%d.m3u8", i),
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		cfg := &model.Config{ID: "benchmark", Channels: slices.Clone(channels)}
		if _, err := PrepareConfigSave(cfg); err != nil {
			b.Fatal(err)
		}
	}
}
