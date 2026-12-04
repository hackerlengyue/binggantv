package main

import (
	"testing"
	"time"

	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

// TestCatchupAutoAdvancePreservesOwnProgressCheckpoint is the Defect 5
// regression: when an XMLTV guide contains two past programmes with the same
// title and start time (different stop time / description), auto-advancing
// from the preceding programme must load and save the selected programme's own
// canonical progress checkpoint without touching its sibling's checkpoint.
func TestCatchupAutoAdvancePreservesOwnProgressCheckpoint(t *testing.T) {
	a := newTestAppWithStore(t)
	ch := model.Channel{
		model.KeyName:          "News HD",
		model.KeyURL:           "https://example.test/news.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?start=${start}&end=${end}",
	}
	ch.EnsureKey()
	a.player.channel = ch
	a.player.sessionActive = true
	a.player.playing = true

	base := time.Now().Add(-4 * time.Hour).Truncate(time.Minute)
	progLead := epg.Programme{
		Title: "Lead-In",
		Desc:  "Opening bulletin",
		Start: base,
		Stop:  base.Add(30 * time.Minute),
	}
	progSiblingA := epg.Programme{
		Title: "Daily News",
		Desc:  "Standard edition",
		Start: base.Add(30 * time.Minute),
		Stop:  base.Add(60 * time.Minute),
	}
	progSiblingB := epg.Programme{
		Title: "Daily News",
		Desc:  "Extended special",
		Start: base.Add(30 * time.Minute),
		Stop:  base.Add(75 * time.Minute),
	}

	a.player.epgResult = &epg.LookupResult{
		Programs: []epg.Programme{progLead, progSiblingA, progSiblingB},
	}

	mode, template := ch.CatchupRule("", "")
	idA := catchupProgressID(ch, progSiblingA, mode, template)
	idB := catchupProgressID(ch, progSiblingB, mode, template)
	if idA == "" || idB == "" || idA == idB {
		t.Fatalf("expected distinct canonical progress IDs, got idA=%q idB=%q", idA, idB)
	}

	// Seed distinct checkpoints for the two sibling programmes.
	if err := a.store.SavePlaybackProgress(model.PlaybackProgress{
		ID:          idA,
		Kind:        "catchup",
		PositionSec: 420,
		DurationSec: 1800,
	}); err != nil {
		t.Fatalf("seed sibling A checkpoint: %v", err)
	}
	if err := a.store.SavePlaybackProgress(model.PlaybackProgress{
		ID:          idB,
		Kind:        "catchup",
		PositionSec: 1500,
		DurationSec: 2700,
	}); err != nil {
		t.Fatalf("seed sibling B checkpoint: %v", err)
	}

	if !a.startCatchupPlaybackWithEffectiveStop(progLead, progLead.Stop) {
		t.Fatal("startCatchupPlaybackWithEffectiveStop(progLead) returned false")
	}
	// Drop the live guide snapshot before auto-advancing to verify the queue
	// entry itself carries its canonical ProgressID across guide refreshes.
	a.player.epgResult = nil

	a.handleCatchupPlaybackEnded()
	lb := a.player.lookback
	if lb == nil {
		t.Fatal("expected lookback session after auto-advance")
	}
	if lb.ProgressID != idA {
		t.Fatalf("auto-advanced ProgressID = %q, want sibling A %q (sibling B = %q)", lb.ProgressID, idA, idB)
	}
	if !lb.ProgramEnd.Equal(progSiblingA.Stop) {
		t.Fatalf("auto-advanced ProgramEnd = %v, want %v", lb.ProgramEnd, progSiblingA.Stop)
	}

	// Verify the active playback-progress lookup loads sibling A's checkpoint (420s),
	// NOT sibling B's checkpoint (1500s).
	activeID, kind := a.currentPlaybackProgressID()
	if activeID != idA || kind != "catchup" {
		t.Fatalf("currentPlaybackProgressID = (%q, %q), want (%q, catchup)", activeID, kind, idA)
	}
	loaded, ok := readPlaybackProgress(a.store, activeID, "", lb)
	if !ok || loaded.PositionSec != 420 {
		t.Fatalf("loaded checkpoint = %+v (found=%v), want PositionSec=420", loaded, ok)
	}

	// Simulate playback progressing on sibling A and saving its checkpoint;
	// sibling B's checkpoint must remain completely untouched.
	a.settings.recordPlaybackProgress = true
	surf := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSurf = surf
	a.player.nativeActive = true
	a.player.appliedResume = true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 615, DurationSec: 1800}
	a.player.knownDuration = 30 * time.Minute
	a.saveActivePlaybackProgress()

	savedA, okA := readPlaybackProgress(a.store, idA, "", nil)
	if !okA || savedA.PositionSec != 615 {
		t.Fatalf("sibling A saved checkpoint = %+v (found=%v), want PositionSec=615", savedA, okA)
	}
	savedB, okB := readPlaybackProgress(a.store, idB, "", nil)
	if !okB || savedB.PositionSec != 1500 || savedB.DurationSec != 2700 {
		t.Fatalf("sibling B checkpoint was modified: %+v (found=%v), want PositionSec=1500 DurationSec=2700", savedB, okB)
	}
}
