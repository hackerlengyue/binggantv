package browser

import (
	"fmt"
	"testing"
)

func TestCollectorClearsDiscardedStreamSlots(t *testing.T) {
	t.Run("iframe retirement", func(t *testing.T) {
		c := NewStreamCollector()
		c.Add(SniffedStream{URL: "https://example.test/live.m3u8", frame: "iframe", frameEpoch: 1})
		c.RetireFrameEpochs(map[string]uint64{"iframe": 2})
		if c.Count() != 0 {
			t.Fatal("collector kept the retired stream")
		}
		if stream, key := c.streams[:cap(c.streams)][0], c.keys[:cap(c.keys)][0]; stream != (SniffedStream{}) || key != "" {
			t.Fatalf("backing slices still retain retired stream %q and key %q", stream.URL, key)
		}
	})
	t.Run("priority eviction", func(t *testing.T) {
		c := NewStreamCollector()
		for i := range MaxStreamsPerTab {
			c.Add(SniffedStream{URL: fmt.Sprintf("https://example.test/%d.ts", i), Kind: StreamBackup})
		}
		if !c.evictLowerPriority(SniffedStream{Kind: StreamPrimary}) {
			t.Fatal("collector did not evict a backup stream")
		}
		i := len(c.streams)
		if stream, key := c.streams[:i+1][i], c.keys[:i+1][i]; stream != (SniffedStream{}) || key != "" {
			t.Fatalf("backing slices still retain stream %q and key %q in the vacated slot", stream.URL, key)
		}
	})
}

func TestOlderFrameCannotUpgradeNewerObservation(t *testing.T) {
	c := NewStreamCollector()
	fresh := SniffedStream{URL: "https://cdn.example/stream", Kind: StreamBackup, Format: "ts", frame: "player", frameEpoch: 2}
	c.Add(fresh)
	stale := SniffedStream{URL: fresh.URL, Kind: StreamPrimary, Format: "hls", frame: "player", frameEpoch: 1, Referer: "https://old.example/"}
	if c.Add(stale) || c.List()[0] != fresh {
		t.Fatalf("stale frame changed fresh capture to %+v", c.List()[0])
	}
	stale.frameEpoch = fresh.frameEpoch
	if !c.Add(stale) || c.List()[0].Kind != StreamPrimary {
		t.Fatal("current frame could not upgrade capture")
	}
}
