package epg

import (
	"fmt"
	"testing"
	"time"
)

var benchSinkInt int

func BenchmarkIndexGuide_10kChannels(b *testing.B) {
	const numChannels = 10_000
	g := &Guide{
		Channels:          make([]Channel, numChannels),
		ProgramsByChannel: make(map[string][]Programme, numChannels),
	}
	t0 := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	for i := range numChannels {
		id := fmt.Sprintf("ch-%05d.tv", i)
		g.Channels[i] = Channel{
			ID:    id,
			Names: []string{fmt.Sprintf("Channel %05d HD", i), fmt.Sprintf("CH%05d", i)},
		}
		g.ProgramsByChannel[id] = []Programme{
			{ChannelID: id, Title: "Show A", Start: t0, Stop: t0.Add(time.Hour)},
			{ChannelID: id, Title: "Show B", Start: t0.Add(time.Hour), Stop: t0.Add(2 * time.Hour)},
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		entry := indexGuide(g)
		benchSinkInt = entry.programmes
	}
}

func BenchmarkStoreDIYPSchedule_Evict(b *testing.B) {
	m := NewManager("", time.Hour)
	spec := SourceSpec{URL: "https://diyp.example.test/api"}
	loc := time.UTC
	date := time.Date(2026, 4, 1, 0, 0, 0, 0, loc)
	progs := []Programme{
		{ChannelID: "ch", ChannelName: "Channel", Title: "News", Start: date.Add(12 * time.Hour), Stop: date.Add(13 * time.Hour)},
	}
	// Pre-fill to maxDIYPCacheEntries so every subsequent store triggers eviction.
	for i := range maxDIYPCacheEntries {
		key := diypCacheKey(spec, fmt.Sprintf("pre-%04d", i), date)
		ver := m.beginDIYPLookup()
		m.storeDIYPSchedule(key, spec, date, progs, ver)
	}
	const batch = 256
	keys := make([]diypScheduleKey, batch)
	for i := range batch {
		keys[i] = diypCacheKey(spec, fmt.Sprintf("evict-%04d", i), date)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range batch {
			ver := m.beginDIYPLookup()
			m.storeDIYPSchedule(keys[j], spec, date, progs, ver)
		}
	}
}
