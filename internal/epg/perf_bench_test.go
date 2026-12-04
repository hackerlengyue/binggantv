package epg

import (
	"fmt"
	"testing"
	"time"

	"binggantv/internal/model"
)

func makeBenchXMLTVGuide(count int, now time.Time) (*Manager, SourceSpec, string, model.Channel, []Programme, time.Time) {
	loc := time.FixedZone("CST", 8*3600)
	now = now.In(loc)
	// Start count/2 slots before now so now falls right in the middle of the 5,000 programmes.
	start0 := now.Truncate(30 * time.Minute).Add(-time.Duration(count/2) * 30 * time.Minute)
	progs := make([]Programme, count)
	for i := range count {
		s := start0.Add(time.Duration(i) * 30 * time.Minute)
		progs[i] = Programme{
			Start:       s,
			Stop:        s.Add(30 * time.Minute),
			ChannelID:   "cctv1",
			ChannelName: "CCTV-1",
			Title:       fmt.Sprintf("Programme %d", i),
		}
	}
	spec := SourceSpec{URL: "https://epg.example.com/guide.xml"}
	key := guideCacheKey(spec)
	guide := &Guide{
		SourceURL: spec.URL,
		Format:    formatXMLTV,
		Channels:  []Channel{{ID: "cctv1", Names: []string{"CCTV-1"}}},
		ProgramsByChannel: map[string][]Programme{
			"cctv1": progs,
		},
		LoadedAt: now,
	}
	mgr := NewManager("", 6*time.Hour)
	mgr.entries[key] = indexGuide(guide)
	ch := model.Channel{
		model.KeyName:     "CCTV-1",
		model.KeyTvgID:    "cctv1",
		model.KeyTvgShift: "+2",
	}
	day := civilDayStart(now, loc)
	return mgr, spec, key, ch, progs, day
}

func BenchmarkEPGHasFreshMemoryGuide(b *testing.B) {
	now := time.Date(2026, 4, 15, 14, 15, 0, 0, time.FixedZone("CST", 8*3600))
	mgr, spec, key, ch, _, day := makeBenchXMLTVGuide(5000, now)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		inMem, fresh := mgr.hasFreshMemoryGuide(spec, ch, key, day, false, now, time.Hour, 6*time.Hour)
		if !inMem || !fresh {
			b.Fatal("expected fresh memory guide")
		}
	}
}

func BenchmarkEPGHasProgrammeOnDay(b *testing.B) {
	now := time.Date(2026, 4, 15, 14, 15, 0, 0, time.FixedZone("CST", 8*3600))
	_, _, _, _, progs, day := makeBenchXMLTVGuide(5000, now)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if !hasProgrammeOnDay(progs, day) {
			b.Fatal("expected programme on day")
		}
	}
}

func BenchmarkEPGProgrammesOnDayShifted(b *testing.B) {
	now := time.Date(2026, 4, 15, 14, 15, 0, 0, time.FixedZone("CST", 8*3600))
	_, _, _, _, progs, day := makeBenchXMLTVGuide(5000, now)
	offset := 2 * time.Hour
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		got := programmesOnDayShifted(progs, day, offset)
		if len(got) == 0 {
			b.Fatal("expected programmes on day")
		}
	}
}
