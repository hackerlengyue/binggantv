package browser

import (
	"fmt"
	"testing"
)

// TestFrameEpochsDropsNonCanonicalOwners pins Wave-6 BY #1: a frame ID Go would
// reject as an epoch owner must not survive as an unregistered plain key, and a
// canonical registered key must replace its plain entry.
func TestFrameEpochsDropsNonCanonicalOwners(t *testing.T) {
	epochs := frameEpochs(
		map[string]uint64{" f1 ": 3, "f2": 4, "f3‮": 5, "": 6},
		map[string]uint64{" f1 ": 7, "f2": 8},
	)
	for _, rejected := range []string{" f1 ", "f3‮", ""} {
		if _, ok := epochs[rejected]; ok {
			t.Fatalf("non-canonical frame ID %q kept as a plain key: %v", rejected, epochs)
		}
	}
	if got := epochs[frameEpochKey("f2", 8)]; got != 4 {
		t.Fatalf("registered epoch = %d, want 4 (%v)", got, epochs)
	}
	if _, ok := epochs["f2"]; ok {
		t.Fatalf("registered frame kept its plain key too: %v", epochs)
	}
	if len(epochs) != 1 {
		t.Fatalf("epoch table = %v, want only the registered key", epochs)
	}
}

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

func TestCollectorKeepsStreamUntilLastFrameNavigates(t *testing.T) {
	const url = "https://cdn.example/live.m3u8"
	drain := ParseSnifferDrain(`[
		{"url":"https://cdn.example/live.m3u8","frame":"first","epoch":1,"href":"https://first.example/"},
		{"url":"https://cdn.example/live.m3u8","frame":"second","epoch":4,"href":"https://second.example/"},
		{"__kankanPage":{"href":"https://top.example/"},"__kankanFrameOrigins":{"first":"https://first.example","second":"https://second.example"}}
	]`)
	c := NewStreamCollector()
	for _, stream := range drain.Streams("https://top.example/", "", "") {
		c.Add(stream)
	}
	if got := c.Count(); got != 1 {
		t.Fatalf("duplicate stream count = %d, want 1", got)
	}
	c.RetireFrameEpochs(map[string]uint64{"first": 2, "second": 4})
	if got := c.List(); len(got) != 1 || got[0].Referer != "https://second.example/" {
		t.Fatalf("after first frame navigated: %+v", got)
	}
	c.Add(SniffedStream{URL: url, Format: "hls", Kind: StreamPrimary, frame: "second", frameEpoch: 5})
	c.RetireFrameEpochs(map[string]uint64{"second": 5})
	if c.Count() != 1 {
		t.Fatal("the current epoch was retired with the previous capture")
	}
	c.RetireFrameEpochs(map[string]uint64{"second": 6})
	if c.Count() != 0 {
		t.Fatal("the stream remained after both frames navigated")
	}
}

func TestCollectorSuppressionKeepsOtherFrameCapture(t *testing.T) {
	const url = "https://cdn.example/live.m3u8"
	c := NewStreamCollector()
	c.Add(SniffedStream{URL: url, frame: "first", frameEpoch: 1})
	c.Add(SniffedStream{URL: url, frame: "second", frameEpoch: 1})
	c.Add(SniffedStream{URL: url, frame: "first", frameEpoch: 1, suppressed: true})
	c.Add(SniffedStream{URL: url, frame: "first", frameEpoch: 1})
	if got := c.List(); len(got) != 1 || got[0].frame != "second" {
		t.Fatalf("frame-scoped suppression left %+v", got)
	}
	c.RetireFrameEpochs(map[string]uint64{"second": 2})
	if c.Count() != 0 {
		t.Fatal("suppressed frame reclaimed the stream")
	}
}
