package main

import (
	"math"
	"testing"
	"time"

	"binggantv/internal/player"
	"binggantv/internal/subtitle"
)

func nativeSubtitleTestCues() []subtitle.Cue {
	return []subtitle.Cue{
		{Start: 0, End: time.Second, Text: "one"},
		{Start: time.Second, End: 2 * time.Second, Text: "two"},
		{Start: 4 * time.Second, End: 6 * time.Second, Text: "four"},
	}
}

func TestSubtitleLiveEmbeddedCuesKeepRenderingAfterTrim(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.subtitleMode = 1
	a.player.subFromEmbedded = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeActive = true

	const limit = 1024
	a.player.subCues = make([]subtitle.Cue, 0, limit+1)
	batch := make([]subtitle.Cue, limit)
	for i := range batch {
		start := time.Duration(i) * time.Second
		batch[i] = subtitle.Cue{Start: start, End: start + time.Second, Text: "initial cue"}
	}
	publish := func(batch []subtitle.Cue) {
		a.applyEmbeddedCueBatch(a.player.loadReqID, a.player.subGen, batch)
	}
	publish(batch)
	first := &a.player.subCues[0]
	pos := batch[limit-1].Start
	view := newSubtitleOverlayHarness(t, func() { a.renderPlayerSubtitleOverlay(pos) }, 640, 420)
	if _, ok := view.Find("initial cue"); !ok {
		t.Fatal("initial cue did not render")
	}

	for _, label := range []string{"cue 1025", "cue 1026"} {
		pos += time.Second
		gen := a.playerExtra().subCuesGen
		publish([]subtitle.Cue{{Start: pos, End: pos + time.Second, Text: label}})
		if len(a.player.subCues) != limit || &a.player.subCues[0] != first {
			t.Fatal("test did not reuse the same backing array and length")
		}
		if got := a.playerExtra().subCuesGen; got != gen+1 {
			t.Fatalf("cue generation = %d, want %d", got, gen+1)
		}
		view.rebuild()
		if _, ok := view.Find(label); !ok {
			t.Fatalf("%q missing after trim. Overlay texts: %v", label, view.Texts())
		}
	}
}

func TestSubtitleBridgeRebindsOnGenerationChange(t *testing.T) {
	cues := []subtitle.Cue{{Start: 0, End: time.Second, Text: "initial cue"}}
	var bridge nativeSubtitleBridge
	if idxs, _, _ := bridge.ActiveCues(cues, 1, 0, 0); len(idxs) != 1 {
		t.Fatal("initial cue not found")
	}
	cues[0] = subtitle.Cue{Start: time.Second, End: 3 * time.Second, Text: "updated cue"}
	if idxs, _, _ := bridge.ActiveCues(cues, 2, 2*time.Second, 0); len(idxs) != 1 || cues[idxs[0]] != cues[0] {
		t.Fatalf("cues after generation change = %v", idxs)
	}
}

func TestNativeSubtitleBridgeActiveCuesAndNoAllocs(t *testing.T) {
	cues := nativeSubtitleTestCues()
	var b nativeSubtitleBridge

	if idxs, next, has := b.ActiveCues(cues, 0, 500*time.Millisecond, 0); len(idxs) != 1 || cues[idxs[0]].Text != "one" || !has || next != time.Second {
		t.Fatalf("first cue = (%v, %v, %v)", idxs, next, has)
	}
	firstIdx := b.sortedIdx
	if firstIdx == nil {
		t.Fatal("bridge did not cache SortedCueIndex")
	}
	if idxs, next, has := b.ActiveCues(cues, 0, 4500*time.Millisecond, 500); len(idxs) != 1 || cues[idxs[0]].Text != "four" || !has || next != 6500*time.Millisecond {
		t.Fatalf("delayed cue = (%v, %v, %v)", idxs, next, has)
	}
	if b.sortedIdx != firstIdx {
		t.Fatal("SortedCueIndex rebuilt for unchanged slice")
	}
	if idxs, _, _ := b.ActiveCues(cues, 0, 0, math.MaxInt64); len(idxs) != 0 {
		t.Fatal("huge positive offset wrapped back into cue range")
	}
	if idxs, _, _ := b.ActiveCues(cues, 0, 0, math.MinInt64); len(idxs) != 0 {
		t.Fatal("huge negative offset wrapped back into cue range")
	}

	if allocs := testing.AllocsPerRun(100, func() {
		if idxs, _, _ := b.ActiveCues(cues, 0, 500*time.Millisecond, 0); len(idxs) != 1 || cues[idxs[0]].Text != "one" {
			t.Fatal("unexpected ActiveCues result")
		}
	}); allocs != 0 {
		t.Fatalf("warm ActiveCues allocated %v times per call, want 0", allocs)
	}

	b.Reset()
	if b.sortedIdx != nil || b.first != nil || b.length != 0 {
		t.Fatal("Reset did not clear cached index")
	}
}

func TestSubtitleStreamTargetReusesActiveNativeProxy(t *testing.T) {
	a, _, _ := round70TestApp(t, player.BackendSnapshot{State: "playing"})
	a.player.audioTrackIdx = 2
	const upstream = "https://example.test/watch.m3u8"
	const proxy = "http://127.0.0.1:8765/proxy/watch.m3u8"
	a.player.relaySess = &player.Session{RelayMode: "native-proxy", LocalURL: proxy}

	for _, forASR := range []bool{true, false} {
		target, ua, hdrs, proxyURL, track := a.currentSubtitleStreamTarget(upstream, forASR)
		if target != proxy || ua != "" || hdrs != nil || proxyURL != "" || track != 2 {
			t.Fatalf("ASR=%v target=%q UA=%q headers=%v proxy=%q track=%d", forASR, target, ua, hdrs, proxyURL, track)
		}
	}
	a.player.nativeActive = false
	if target, _, _, _, _ := a.currentSubtitleStreamTarget(upstream, true); target != upstream {
		t.Fatalf("inactive native proxy routed subtitles to %q", target)
	}
}
