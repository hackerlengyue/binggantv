package browser

import (
	"fmt"
	"testing"
)

// TestRound59PrimaryManifestEvictsOldestAd pins the Codex P2 fix: a full collector holding
// ad and segment URLs must still accept a primary `.m3u8` manifest by evicting the oldest
// lowest-priority entry (the ad), keeping the count at the cap.
func TestRound59PrimaryManifestEvictsOldestAd(t *testing.T) {
	c := NewStreamCollector()
	var oldestAd, oldestBackup string
	for i := 0; i < MaxStreamsPerTab; i++ {
		kind := StreamBackup
		prefix := "https://cdn.example.com/live"
		if i%2 == 1 {
			kind = StreamAd
			prefix = "https://ads.example.com/tracking"
		}
		u := fmt.Sprintf("%s/%02d/seg-%02d.ts", prefix, 0, i)
		if kind == StreamAd && oldestAd == "" {
			oldestAd = u
		}
		if kind == StreamBackup && oldestBackup == "" {
			oldestBackup = u
		}
		if !c.Add(SniffedStream{URL: u, Format: "ts", Kind: kind}) {
			t.Fatalf("stream %d should be collected", i)
		}
	}
	if got := c.Count(); got != MaxStreamsPerTab {
		t.Fatalf("collector count = %d, want %d", got, MaxStreamsPerTab)
	}

	manifest := "https://cdn.example.com/live/index.m3u8"
	if !c.Add(SniffedStream{URL: manifest, Format: "hls", Kind: StreamPrimary}) {
		t.Fatal("primary .m3u8 must evict the oldest ad entry instead of being dropped")
	}
	if got := c.Count(); got != MaxStreamsPerTab {
		t.Fatalf("count after eviction = %d, want it pinned at %d", got, MaxStreamsPerTab)
	}

	haveManifest, haveOldestAd, haveOldestBackup := false, false, false
	for _, s := range c.List() {
		switch s.URL {
		case manifest:
			haveManifest = true
			if s.Kind != StreamPrimary || s.Format != "hls" {
				t.Fatalf("manifest stored as kind=%q format=%q, want primary/hls", s.Kind, s.Format)
			}
		case oldestAd:
			haveOldestAd = true
		case oldestBackup:
			haveOldestBackup = true
		}
	}
	if !haveManifest {
		t.Fatal("primary manifest missing from the collector")
	}
	if haveOldestAd {
		t.Fatalf("oldest ad entry %q should have been the eviction victim", oldestAd)
	}
	if !haveOldestBackup {
		t.Fatalf("backup entry %q was evicted even though an ad outranked it for eviction", oldestBackup)
	}

	// The eviction shifted index positions; a duplicate of a shifted entry must still be
	// found and upgraded rather than appended a second time.
	if !c.Add(SniffedStream{URL: oldestBackup, Format: "ts", Kind: StreamPrimary}) {
		t.Fatalf("duplicate of a shifted entry should still be found and upgraded")
	}
	if got := c.Count(); got != MaxStreamsPerTab {
		t.Fatalf("count changed after upgrading a shifted entry: %d", got)
	}
	occurrences := 0
	for _, s := range c.List() {
		if s.URL == oldestBackup {
			occurrences++
			if s.Kind != StreamPrimary {
				t.Fatalf("shifted entry kind = %q, want primary", s.Kind)
			}
		}
	}
	if occurrences != 1 {
		t.Fatalf("shifted entry appears %d times, want 1", occurrences)
	}
}

// TestRound59DashManifestEvictsBackup covers a collector full of `.ts` backups (no ads).
func TestRound59DashManifestEvictsBackup(t *testing.T) {
	c := NewStreamCollector()
	for i := 0; i < MaxStreamsPerTab; i++ {
		u := fmt.Sprintf("https://cdn.example.com/seg/%03d.ts", i)
		if !c.Add(SniffedStream{URL: u, Format: "ts", Kind: StreamBackup}) {
			t.Fatalf("backup stream %d should be collected", i)
		}
	}
	mpd := "https://cdn.example.com/live/manifest.mpd"
	if !c.Add(SniffedStream{URL: mpd, Format: "dash", Kind: StreamPrimary}) {
		t.Fatal("primary .mpd must evict the oldest backup segment instead of being dropped")
	}
	if got := c.Count(); got != MaxStreamsPerTab {
		t.Fatalf("count after eviction = %d, want %d", got, MaxStreamsPerTab)
	}
	evicted := "https://cdn.example.com/seg/000.ts"
	for _, s := range c.List() {
		if s.URL == evicted {
			t.Fatalf("oldest backup %q should have been evicted", evicted)
		}
		if s.URL == mpd && (s.Kind != StreamPrimary || s.Format != "dash") {
			t.Fatalf("mpd stored as kind=%q format=%q, want primary/dash", s.Kind, s.Format)
		}
	}
}

// TestRound59AdStreamCannotEvictPrimaryManifests keeps the cap intent: once the collector is
// full of primaries, ads and equal-priority manifests are dropped.
func TestRound59AdStreamCannotEvictPrimaryManifests(t *testing.T) {
	c := NewStreamCollector()
	for i := 0; i < MaxStreamsPerTab; i++ {
		u := fmt.Sprintf("https://cdn.example.com/live/%03d.m3u8", i)
		if !c.Add(SniffedStream{URL: u, Format: "hls", Kind: StreamPrimary}) {
			t.Fatalf("manifest %d should be collected", i)
		}
	}
	if c.Add(SniffedStream{URL: "https://ads.example.com/vast/roll.ts", Format: "ts", Kind: StreamAd}) {
		t.Fatal("an ad stream must not evict a primary manifest")
	}
	if c.Add(SniffedStream{URL: "https://cdn.example.com/live/extra.m3u8", Format: "hls", Kind: StreamPrimary}) {
		t.Fatal("an equal-priority manifest must not evict another manifest")
	}
	if c.Add(SniffedStream{URL: "https://cdn.example.com/live/extra.flv", Format: "flv", Kind: StreamPrimary}) {
		t.Fatal("a lower-priority primary must not evict a manifest")
	}
	if got := c.Count(); got != MaxStreamsPerTab {
		t.Fatalf("count = %d, want %d", got, MaxStreamsPerTab)
	}
}

// TestRound59BackupEvictsOnlyLowerPriority walks the priority ladder: backups displace ads,
// never manifests, and stop being accepted once only equal-or-higher entries remain.
func TestRound59BackupEvictsOnlyLowerPriority(t *testing.T) {
	c := NewStreamCollector()
	const half = MaxStreamsPerTab / 2
	for i := 0; i < half; i++ {
		ad := fmt.Sprintf("https://ads.example.com/roll-%03d.ts", i)
		if !c.Add(SniffedStream{URL: ad, Format: "ts", Kind: StreamAd}) {
			t.Fatalf("ad %d should be collected", i)
		}
		m := fmt.Sprintf("https://cdn.example.com/live/%03d.m3u8", i)
		if !c.Add(SniffedStream{URL: m, Format: "hls", Kind: StreamPrimary}) {
			t.Fatalf("manifest %d should be collected", i)
		}
	}
	if got := c.Count(); got != MaxStreamsPerTab {
		t.Fatalf("count = %d, want %d", got, MaxStreamsPerTab)
	}

	// Every ad slot is a legitimate victim for a backup segment.
	for i := 0; i < half; i++ {
		u := fmt.Sprintf("https://cdn.example.com/live/seg-%03d.ts", i)
		if !c.Add(SniffedStream{URL: u, Format: "ts", Kind: StreamBackup}) {
			t.Fatalf("backup %d should evict an ad entry", i)
		}
	}
	if got := c.Count(); got != MaxStreamsPerTab {
		t.Fatalf("count after ad evictions = %d, want %d", got, MaxStreamsPerTab)
	}

	// No ads remain: a backup may not displace a manifest, and count stays pinned.
	if c.Add(SniffedStream{URL: "https://cdn.example.com/live/seg-extra.ts", Format: "ts", Kind: StreamBackup}) {
		t.Fatal("a backup segment must not evict a primary manifest")
	}
	primaries := 0
	for _, s := range c.List() {
		if s.Kind == StreamPrimary {
			primaries++
		}
	}
	if primaries != half {
		t.Fatalf("primary manifests remaining = %d, want %d", primaries, half)
	}
	if got := c.Count(); got != MaxStreamsPerTab {
		t.Fatalf("count = %d, want %d", got, MaxStreamsPerTab)
	}
}
