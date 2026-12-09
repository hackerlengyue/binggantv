package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/store"
)

var benchSplitPresetSink int

func buildBenchSplit20kApp(tb testing.TB) (*app, *model.Config, splitPreset) {
	tb.Helper()
	a := newApp()
	a.disableVideoOpen = true
	a.settings.splitLayoutMode = splitLayout3x3
	tb.Cleanup(func() {
		a.closeSplitRuntime()
		a.shutdown()
	})
	prevPlay := splitSlotPlaybackFn
	splitSlotPlaybackFn = func(*app, int, model.Channel) {}
	tb.Cleanup(func() { splitSlotPlaybackFn = prevPlay })

	const nChannels = 20000
	channels := make([]model.Channel, nChannels)
	for i := 0; i < nChannels; i++ {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("Bench Channel %05d", i),
			model.KeyURL:        fmt.Sprintf("https://example.test/live/%05d.m3u8", i),
			model.KeyGroupTitle: fmt.Sprintf("Group %02d", i%32),
		}
		ch.EnsureEntryID(fmt.Sprintf("entry-%05d", i))
		ch.EnsureKey()
		channels[i] = ch
	}
	cfg := &model.Config{
		ID:           "cfg-bench-20k",
		Title:        "Bench 20k",
		Selected:     true,
		Channels:     channels,
		ChannelCount: nChannels,
	}
	a.configs = []*model.Config{cfg}
	a.configsByID = map[string]*model.Config{cfg.ID: cfg}
	a.activeConfigID = cfg.ID
	a.channelsLoaded = map[string]bool{cfg.ID: true}
	a.configRevs[cfg.ID] = 1

	const nFavs = 2000
	favs := make([]model.Favorite, nFavs)
	for i := 0; i < nFavs; i++ {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("Fav Channel %04d", i),
			model.KeyURL:        fmt.Sprintf("https://fav.example.test/live/%04d.m3u8", i),
			model.KeyGroupTitle: "Favs",
		}
		ch.EnsureEntryID(fmt.Sprintf("fav-entry-%04d", i))
		ch.EnsureKey()
		favs[i] = model.Favorite{
			Key:     ch.Key(),
			Channel: ch,
		}
	}
	a.favorites = favs
	a.favoritesRev = 1

	// 9 tiles: 5 matched by EntryID near end of 20k config, 2 matched by ChannelKey
	// fallback (simulating a refreshed playlist with new EntryIDs), and 2 from favorites.
	refs := make([]splitPresetSlotRef, 0, maxSplitSlots)
	entryTargets := []int{15000, 16500, 17500, 18500, 19990}
	for slotIdx, chIdx := range entryTargets {
		ch := channels[chIdx]
		refs = append(refs, splitPresetSlotRef{
			Slot:        slotIdx,
			ConfigID:    cfg.ID,
			EntryID:     ch.EntryID(),
			ChannelKey:  ch.Key(),
			DisplayName: ch.Name(),
		})
	}
	keyTargets := []int{19995, 19999}
	for offset, chIdx := range keyTargets {
		ch := channels[chIdx]
		refs = append(refs, splitPresetSlotRef{
			Slot:        5 + offset,
			ConfigID:    cfg.ID,
			EntryID:     fmt.Sprintf("stale-entry-%d", offset),
			ChannelKey:  ch.Key(),
			DisplayName: ch.Name(),
		})
	}
	favTargets := []int{1998, 1999}
	for offset, favIdx := range favTargets {
		fav := favs[favIdx]
		refs = append(refs, splitPresetSlotRef{
			Slot:        7 + offset,
			ConfigID:    "",
			EntryID:     fav.Channel.EntryID(),
			ChannelKey:  fav.Key,
			DisplayName: fav.Channel.Name(),
		})
	}

	preset := splitPreset{
		ID:         "preset-bench-9",
		Name:       "Bench 9 Tiles",
		LayoutMode: splitLayout3x3,
		ActiveSlot: 0,
		Slots:      refs,
	}
	return a, cfg, preset
}

func BenchmarkResolveSplitPreset_9Tiles_20k(b *testing.B) {
	a, _, preset := buildBenchSplit20kApp(b)
	s := a.splitState()
	s.layoutMode = splitLayout3x3
	epoch := a.storeEpoch.Load()

	// Warm one apply so layout/settings match before timing.
	loaded, missing, readFailed, aborted := a.applySplitPresetInMemory(s, preset, epoch, nil)
	if loaded != 9 || missing != 0 || readFailed != 0 || aborted {
		b.Fatalf("warmup applySplitPresetInMemory = (%d, %d, %d, %t), want (9, 0, 0, false)", loaded, missing, readFailed, aborted)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, _, _, _ := a.applySplitPresetInMemory(s, preset, epoch, nil)
		benchSplitPresetSink = got
	}
}

// ============================================================================
// BFS-4A: Exhaustive Bounded BFS for Split Preset Async Hydration & Audio/Zoom
// Proves CE-4.1, CE-4.2, and CE-4.3 invariants across EVERY reachable state!
// ============================================================================

type bfs4aTileKind uint8

const (
	bfs4aEmpty bfs4aTileKind = iota
	bfs4aRelayPlaying
	bfs4aRelayPaused
	bfs4aNativePlaying
	bfs4aNativePaused
)

type bfs4aTile struct {
	kind       bfs4aTileKind
	zoomPaused bool
	userPaused bool // true iff user explicitly paused this tile (must NEVER be unpaused by zoom exit!)
}

type bfs4aState struct {
	tiles               [2]bfs4aTile
	activeSlot          int8 // 0 or 1
	zoomedSlot          int8 // -1, 0, 1
	pauseOthersOnZoom   bool
	globalMuted         bool
	mainPlaying         bool
	mainMuted           bool
	mutedMainBySplit    bool
	presetApplyInFlight bool
	presetApplyGen      uint8 // 0 = matches in-flight job, 1 = superseded/canceled
	presetExists        bool
	displayWakeHeld     bool
}

func (t bfs4aTile) activelyPlaying() bool {
	if t.zoomPaused {
		return false
	}
	// Mirrors fixed splitSlotActivelyPlaying (CE-4.3): paused relay & native tiles return false.
	return t.kind == bfs4aRelayPlaying || t.kind == bfs4aNativePlaying
}

func (t bfs4aTile) attached() bool {
	return t.kind != bfs4aEmpty
}

func (s *bfs4aState) anyPlaying() bool {
	return s.tiles[0].activelyPlaying() || s.tiles[1].activelyPlaying()
}

func (s *bfs4aState) anyAttached() bool {
	return s.tiles[0].attached() || s.tiles[1].attached()
}

func (s *bfs4aState) visibleActivelyPlaying() bool {
	if s.zoomedSlot >= 0 {
		return s.tiles[s.zoomedSlot].activelyPlaying()
	}
	return s.anyPlaying()
}

func (s *bfs4aState) syncDisplayWake() {
	s.displayWakeHeld = s.visibleActivelyPlaying()
}

func (s *bfs4aState) cancelPresetApply() {
	if s.presetApplyInFlight {
		s.presetApplyGen = 1
	}
}

func (s *bfs4aState) muteMainForSplit() {
	if s.mainMuted || !s.mainPlaying {
		return
	}
	s.mutedMainBySplit = true
	s.mainMuted = true
}

func (s *bfs4aState) restoreMainAudio() {
	if !s.mutedMainBySplit {
		return
	}
	s.mutedMainBySplit = false
	s.mainMuted = false
}

func (s *bfs4aState) pauseBackground(idx int) {
	for i := range 2 {
		if i == idx {
			continue
		}
		t := &s.tiles[i]
		if !t.attached() || t.zoomPaused || !t.activelyPlaying() {
			continue
		}
		switch t.kind {
		case bfs4aRelayPlaying:
			t.kind = bfs4aRelayPaused
		case bfs4aNativePlaying:
			t.kind = bfs4aNativePaused
		}
		t.zoomPaused = true
	}
	if !s.anyPlaying() {
		s.restoreMainAudio()
	}
	s.syncDisplayWake()
}

func (s *bfs4aState) resumeZoomPausedSlot(i int) {
	t := &s.tiles[i]
	if !t.zoomPaused {
		return
	}
	t.zoomPaused = false
	if !t.attached() {
		return
	}
	switch t.kind {
	case bfs4aRelayPaused:
		t.kind = bfs4aRelayPlaying
	case bfs4aNativePaused:
		t.kind = bfs4aNativePlaying
	}
	if !s.globalMuted {
		s.muteMainForSplit()
	}
}

func (s *bfs4aState) enterZoom(idx int) {
	if !s.tiles[idx].attached() || int(s.zoomedSlot) == idx {
		return
	}
	prev := s.zoomedSlot
	s.zoomedSlot = int8(idx)
	if prev >= 0 {
		if s.pauseOthersOnZoom {
			s.resumeZoomPausedSlot(idx)
		} else {
			for i := range 2 {
				s.resumeZoomPausedSlot(i)
			}
		}
	}
	s.globalMuted = false
	s.activeSlot = int8(idx)
	if s.pauseOthersOnZoom {
		s.pauseBackground(idx)
	}
	if !s.globalMuted && s.anyPlaying() {
		s.muteMainForSplit()
	}
	s.syncDisplayWake()
}

func (s *bfs4aState) exitZoom() {
	if s.zoomedSlot < 0 {
		return
	}
	s.zoomedSlot = -1
	for i := range 2 {
		s.resumeZoomPausedSlot(i)
	}
	if !s.globalMuted && s.anyPlaying() {
		s.muteMainForSplit()
	}
	s.syncDisplayWake()
}

func (s *bfs4aState) slotAudible(i int) bool {
	return int(s.activeSlot) == i && !s.globalMuted && s.tiles[i].activelyPlaying()
}

func (s *bfs4aState) commitPreset() {
	// CE-4.1: stale or deleted preset MUST NOT commit!
	if !s.presetApplyInFlight {
		return
	}
	staleOrDeleted := s.presetApplyGen != 0 || !s.presetExists
	s.presetApplyInFlight = false
	s.presetApplyGen = 0
	if staleOrDeleted {
		return
	}
	// Mirrors commitResolvedSplitPreset (CE-4.2): preserve globalMuted and gate muteMainForSplit on !globalMuted.
	s.zoomedSlot = -1
	s.restoreMainAudio()
	s.tiles[0] = bfs4aTile{kind: bfs4aRelayPlaying}
	s.tiles[1] = bfs4aTile{kind: bfs4aNativePlaying}
	s.activeSlot = 0
	if !s.globalMuted && s.anyAttached() {
		s.muteMainForSplit()
	}
	s.syncDisplayWake()
}

type bfs4aNode struct {
	parent int
	action string
	state  bfs4aState
}

func TestBFS_SplitPresetAsyncHydrationAndAudioZoom(t *testing.T) {
	seeds := []bfs4aState{
		{
			tiles:        [2]bfs4aTile{{kind: bfs4aRelayPlaying}, {kind: bfs4aNativePlaying}},
			activeSlot:   0,
			zoomedSlot:   -1,
			mainPlaying:  true,
			mainMuted:    true,
			mutedMainBySplit: true,
			presetExists: true,
			displayWakeHeld: true,
		},
		{
			tiles:        [2]bfs4aTile{{kind: bfs4aRelayPaused, userPaused: true}, {kind: bfs4aNativePlaying}},
			activeSlot:   1,
			zoomedSlot:   -1,
			globalMuted:  true,
			mainPlaying:  true,
			mainMuted:    false,
			presetExists: true,
			displayWakeHeld: true,
		},
		{
			tiles:        [2]bfs4aTile{{kind: bfs4aEmpty}, {kind: bfs4aEmpty}},
			activeSlot:   0,
			zoomedSlot:   -1,
			globalMuted:  true,
			mainPlaying:  true,
			mainMuted:    false,
			presetExists: true,
		},
		{
			tiles:        [2]bfs4aTile{{kind: bfs4aRelayPlaying}, {kind: bfs4aNativePaused, userPaused: true}},
			activeSlot:   0,
			zoomedSlot:   -1,
			globalMuted:  false,
			mainPlaying:  false,
			mainMuted:    false,
			presetExists: true,
			displayWakeHeld: true,
		},
	}

	visited := make(map[bfs4aState]int, 8192)
	queue := make([]bfs4aNode, 0, 8192)
	enqueue := func(parent int, action string, next bfs4aState) {
		if _, seen := visited[next]; seen {
			return
		}
		visited[next] = len(queue)
		queue = append(queue, bfs4aNode{parent: parent, action: action, state: next})
	}
	for i, seed := range seeds {
		seed.syncDisplayWake()
		enqueue(-1, fmt.Sprintf("INIT[%d]", i), seed)
	}

	traceOf := func(idx int) string {
		var parts []string
		for cur := idx; cur >= 0; cur = queue[cur].parent {
			parts = append(parts, fmt.Sprintf("%s => %+v", queue[cur].action, queue[cur].state))
		}
		slices.Reverse(parts)
		return strings.Join(parts, "\n  ")
	}

	transitions := 0
	for head := 0; head < len(queue); head++ {
		cur := queue[head].state

		// --- State invariants on EVERY reachable state ---
		// I-CE4.3a: displayWakeHeld MUST exactly match visibleActivelyPlaying (paused relay/native NEVER hold wake lock).
		if cur.displayWakeHeld != cur.visibleActivelyPlaying() {
			t.Fatalf("CE-4.3a violated (displayWakeHeld=%t != visibleActivelyPlaying=%t):\n  %s",
				cur.displayWakeHeld, cur.visibleActivelyPlaying(), traceOf(head))
		}
		// I-CE4.3b: a userPaused tile MUST NEVER be marked zoomPaused and MUST stay paused.
		for i, tl := range cur.tiles {
			if tl.userPaused && (tl.zoomPaused || tl.kind == bfs4aRelayPlaying || tl.kind == bfs4aNativePlaying) {
				t.Fatalf("CE-4.3b violated on tile %d (userPaused tile marked zoomPaused or unpaused):\n  %s", i, traceOf(head))
			}
			if tl.zoomPaused && (tl.kind == bfs4aRelayPlaying || tl.kind == bfs4aNativePlaying || !tl.attached()) {
				t.Fatalf("CE-4.3b violated on tile %d (zoomPaused inconsistent with kind):\n  %s", i, traceOf(head))
			}
		}
		// I-AudioExclusivity: <= 1 audible stream across main + split.
		audibleCount := 0
		if cur.mainPlaying && !cur.mainMuted {
			audibleCount++
		}
		for i := range 2 {
			if cur.slotAudible(i) {
				audibleCount++
			}
		}
		if audibleCount > 1 {
			t.Fatalf("Audio exclusivity violated (audibleCount=%d):\n  %s", audibleCount, traceOf(head))
		}
		// I-ZoomValid: zoomedSlot must refer to an attached tile when >= 0.
		if cur.zoomedSlot >= 0 && !cur.tiles[cur.zoomedSlot].attached() {
			t.Fatalf("Zoom invariant violated (zoomedSlot=%d is empty):\n  %s", cur.zoomedSlot, traceOf(head))
		}

		emit := func(action string, next bfs4aState) {
			transitions++
			enqueue(head, action, next)
		}

		// 1. Start off-thread preset apply.
		if cur.presetExists && !cur.presetApplyInFlight {
			ns := cur
			ns.presetApplyInFlight = true
			ns.presetApplyGen = 0
			emit("StartPresetApply", ns)
		}
		// 2. Complete off-thread preset apply (assert CE-4.1 & CE-4.2 transition properties!).
		if cur.presetApplyInFlight {
			ns := cur
			ns.commitPreset()
			// CE-4.1: if stale or deleted, tiles and zoomedSlot MUST be 100% unchanged!
			if (cur.presetApplyGen != 0 || !cur.presetExists) && (ns.tiles != cur.tiles || ns.zoomedSlot != cur.zoomedSlot || ns.activeSlot != cur.activeSlot) {
				t.Fatalf("CE-4.1 violated: stale/deleted preset mutated live tiles:\n  %s", traceOf(head))
			}
			// CE-4.2: if globalMuted was true before apply, main player MUST NOT become muted into double-silence!
			if cur.globalMuted && !cur.mainMuted && (ns.mainMuted || ns.mutedMainBySplit) {
				t.Fatalf("CE-4.2 violated: preset load while globalMuted muted main player into double-silence:\n  %s", traceOf(head))
			}
			emit("FinishPresetApply", ns)
		}
		// 3. Intervening mutations that cancel in-flight preset apply (CE-4.1).
		for i := range 2 {
			for _, kind := range []bfs4aTileKind{bfs4aRelayPlaying, bfs4aNativePlaying} {
				if cur.tiles[i].kind != kind || cur.tiles[i].zoomPaused {
					ns := cur
					ns.cancelPresetApply()
					ns.tiles[i] = bfs4aTile{kind: kind}
					if ns.zoomedSlot < 0 || int(ns.zoomedSlot) == i {
						ns.globalMuted = false
						ns.activeSlot = int8(i)
						ns.muteMainForSplit()
					} else if ns.pauseOthersOnZoom {
						ns.pauseBackground(int(ns.zoomedSlot))
					}
					ns.syncDisplayWake()
					emit(fmt.Sprintf("AssignTile(%d,%d)", i, kind), ns)
				}
			}
			if cur.tiles[i].attached() {
				ns := cur
				ns.cancelPresetApply()
				if int(ns.zoomedSlot) == i {
					ns.exitZoom()
				}
				ns.tiles[i] = bfs4aTile{}
				if !ns.anyPlaying() {
					ns.restoreMainAudio()
				}
				ns.syncDisplayWake()
				emit(fmt.Sprintf("ClearTile(%d)", i), ns)
			}
		}
		if cur.anyAttached() {
			ns := cur
			ns.cancelPresetApply()
			ns.zoomedSlot = -1
			ns.tiles = [2]bfs4aTile{}
			ns.activeSlot = 0
			ns.restoreMainAudio()
			ns.syncDisplayWake()
			emit("ClearAll", ns)
		}
		if cur.tiles[0] != cur.tiles[1] {
			ns := cur
			ns.cancelPresetApply()
			ns.tiles[0], ns.tiles[1] = ns.tiles[1], ns.tiles[0]
			ns.activeSlot = 1 - ns.activeSlot
			if ns.zoomedSlot >= 0 {
				ns.zoomedSlot = 1 - ns.zoomedSlot
			}
			ns.syncDisplayWake()
			emit("SwapSlots", ns)
		}
		if cur.presetExists {
			ns := cur
			ns.cancelPresetApply()
			ns.presetExists = false
			emit("DeletePreset", ns)
			if cur.presetApplyInFlight && cur.presetApplyGen == 0 {
				ov := cur
				ov.cancelPresetApply()
				emit("OverwriteOrRenamePreset", ov)
			}
		} else {
			ns := cur
			ns.presetExists = true
			emit("RecreatePreset", ns)
		}
		// 4. User pause/resume on tile (models user pausing relay or native tile).
		for i := range 2 {
			t0 := cur.tiles[i]
			if t0.activelyPlaying() {
				ns := cur
				if t0.kind == bfs4aRelayPlaying {
					ns.tiles[i].kind = bfs4aRelayPaused
				} else {
					ns.tiles[i].kind = bfs4aNativePaused
				}
				ns.tiles[i].userPaused = true
				if !ns.anyPlaying() {
					ns.restoreMainAudio()
				}
				ns.syncDisplayWake()
				emit(fmt.Sprintf("UserPause(%d)", i), ns)
			} else if t0.userPaused {
				ns := cur
				if t0.kind == bfs4aRelayPaused {
					ns.tiles[i].kind = bfs4aRelayPlaying
				} else {
					ns.tiles[i].kind = bfs4aNativePlaying
				}
				ns.tiles[i].userPaused = false
				if ns.zoomedSlot >= 0 && int(ns.zoomedSlot) != i && ns.pauseOthersOnZoom {
					ns.pauseBackground(int(ns.zoomedSlot))
				} else if !ns.globalMuted && int(ns.activeSlot) == i {
					ns.muteMainForSplit()
				}
				ns.syncDisplayWake()
				emit(fmt.Sprintf("UserResume(%d)", i), ns)
			}
		}
		// 5. Zoom & pause-others-on-zoom transitions.
		for i := range 2 {
			if cur.tiles[i].attached() && int(cur.zoomedSlot) != i {
				ns := cur
				ns.enterZoom(i)
				emit(fmt.Sprintf("EnterZoom(%d)", i), ns)
			}
		}
		if cur.zoomedSlot >= 0 {
			ns := cur
			ns.exitZoom()
			emit("ExitZoom", ns)
		}
		{
			ns := cur
			ns.pauseOthersOnZoom = !ns.pauseOthersOnZoom
			if ns.zoomedSlot >= 0 {
				if ns.pauseOthersOnZoom {
					ns.pauseBackground(int(ns.zoomedSlot))
				} else {
					for i := range 2 {
						ns.resumeZoomPausedSlot(i)
					}
					if !ns.globalMuted && ns.anyPlaying() {
						ns.muteMainForSplit()
					}
					ns.syncDisplayWake()
				}
			}
			emit("TogglePauseOthersOnZoom", ns)
		}
		// 6. Mute / Main unmute transitions.
		{
			ns := cur
			ns.globalMuted = !ns.globalMuted
			if !ns.globalMuted && ns.anyPlaying() {
				ns.muteMainForSplit()
			}
			emit("ToggleGlobalMute", ns)
		}
		if cur.mainPlaying && cur.mainMuted {
			ns := cur
			ns.mutedMainBySplit = false
			ns.mainMuted = false
			if ns.anyAttached() {
				ns.globalMuted = true
			}
			emit("MainUnmute", ns)
		}
	}

	if len(visited) < 2000 {
		t.Fatalf("BFS-4A explored unexpectedly small state space: %d states", len(visited))
	}
	t.Logf("BFS-4A verified %d reachable states and %d transitions (0 violations for CE-4.1, CE-4.2, CE-4.3)", len(visited), transitions)
}

// ============================================================================
// Direct Real-App Verification of CE-4.1, CE-4.2, and CE-4.3
// ============================================================================

func TestSplitCE41_InterveningMutationsCancelInFlightPresetApply(t *testing.T) {
	mutations := []string{
		"assign", "closeSlot", "clearAll", "layout", "swap",
		"deletePreset", "overwritePreset", "renamePreset",
	}
	for _, mut := range mutations {
		t.Run(mut, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "binggantv.db")
			st, err := store.Open(dbPath)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })

			chA := model.Channel{model.KeyName: "Live A", model.KeyURL: "https://example.test/a.m3u8"}
			chA.EnsureEntryID("a1")
			chA2 := model.Channel{model.KeyName: "Live A2", model.KeyURL: "https://example.test/a2.m3u8"}
			chA2.EnsureEntryID("a2")
			chB := model.Channel{model.KeyName: "Preset B", model.KeyURL: "https://example.test/b.m3u8"}
			chB.EnsureEntryID("b1")

			cfgA := &model.Config{ID: "cfg-a", Title: "Cfg A", Selected: true, Channels: []model.Channel{chA, chA2}}
			cfgB := &model.Config{ID: "cfg-b", Title: "Cfg B", Selected: false, Channels: []model.Channel{chB}}
			if err := st.SaveConfig(cfgA); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveConfig(cfgB); err != nil {
				t.Fatal(err)
			}
			if err := st.SelectConfig(cfgA.ID); err != nil {
				t.Fatal(err)
			}

			a := newAppWithStore(st)
			t.Cleanup(func() {
				a.closeSplitRuntime()
				a.shutdown()
			})
			prevPlay := splitSlotPlaybackFn
			splitSlotPlaybackFn = func(*app, int, model.Channel) {}
			t.Cleanup(func() { splitSlotPlaybackFn = prevPlay })
			disp := installSplitQueuedDispatcher(t, a)

			s := a.splitState()
			s.layoutMode = splitLayoutGrid
			a.settings.splitLayoutMode = splitLayoutGrid
			s.slots[0] = splitPresetTestSlot(chB, cfgB.ID, chB.Name(), false)
			preset, _, err := a.saveSplitPresetCurrent(s, "Target Preset")
			if err != nil {
				t.Fatalf("saveSplitPresetCurrent: %v", err)
			}

			// Reset cfgB back to unhydrated and populate live tiles with cfgA channels.
			a.channelsLoaded[cfgB.ID] = false
			if reloadedB := a.findConfigByID(cfgB.ID); reloadedB != nil {
				reloadedB.Channels = nil
			}
			s.layoutMode = splitLayout2x1
			a.settings.splitLayoutMode = splitLayout2x1
			s.slots[0] = splitPresetTestSlot(chA, cfgA.ID, chA.Name(), false)
			s.slots[1] = splitPresetTestSlot(chA2, cfgA.ID, chA2.Name(), false)

			entered := make(chan struct{})
			release := make(chan struct{})
			prevHook := splitReadConfigForEpochHook
			t.Cleanup(func() { splitReadConfigForEpochHook = prevHook })
			splitReadConfigForEpochHook = func(app *app, st *store.Store, epoch uint64, id string) (*model.Config, error) {
				if id == cfgB.ID {
					close(entered)
					<-release
				}
				return app.readConfigForEpoch(st, epoch, id)
			}

			a.loadSplitPresetByID(s, preset.ID)
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("loadSplitPresetByID did not start off-thread hydration")
			}

			// Perform intervening user mutation while preset hydration is in flight.
			switch mut {
			case "assign":
				a.assignSplitSlotChannel(0, cfgA.ID, chA2)
			case "closeSlot":
				a.closeSplitSlot(1)
			case "clearAll":
				a.clearSplitSlots()
			case "layout":
				a.setSplitLayoutMode(splitLayout3x2)
			case "swap":
				a.swapSplitSlots(0, 1)
			case "deletePreset":
				if err := a.deleteSplitPreset(s, preset.ID); err != nil {
					t.Fatal(err)
				}
			case "overwritePreset":
				if _, err := a.overwriteSplitPreset(s, preset.ID); err != nil {
					t.Fatal(err)
				}
			case "renamePreset":
				if err := a.renameSplitPreset(s, preset.ID, "Renamed Preset"); err != nil {
					t.Fatal(err)
				}
			}

			// Let stale hydration finish and drain all UI dispatches.
			close(release)
			time.Sleep(15 * time.Millisecond)
			disp.drainOnce()

			// Preset B's channel MUST NOT have clobbered slot 0!
			if s.slots[0].channel != nil && s.slots[0].channel.Name() == chB.Name() {
				t.Fatalf("CE-4.1: stale preset apply clobbered slot 0 after intervening %s", mut)
			}
		})
	}
}

func TestSplitCE41_LiveSlotMutationMidHydrationDoesNotDropTile(t *testing.T) {
	for _, mode := range []string{"saveModal", "overwrite"} {
		t.Run(mode, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "binggantv.db")
			st, err := store.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })

			chA := model.Channel{model.KeyName: "Ch A", model.KeyURL: "https://example.test/a.m3u8"}
			chA.EnsureEntryID("a1")
			chB := model.Channel{model.KeyName: "Ch B", model.KeyURL: "https://example.test/b.m3u8"}
			chB.EnsureEntryID("b1")
			chC := model.Channel{model.KeyName: "Ch C", model.KeyURL: "https://example.test/c.m3u8"}
			chC.EnsureEntryID("c1")

			cfgA := &model.Config{ID: "cfg-a", Title: "Cfg A", Selected: true, Channels: []model.Channel{chA}}
			cfgB := &model.Config{ID: "cfg-b", Title: "Cfg B", Selected: false, Channels: []model.Channel{chB}}
			cfgC := &model.Config{ID: "cfg-c", Title: "Cfg C", Selected: false, Channels: []model.Channel{chC}}
			for _, cfg := range []*model.Config{cfgA, cfgB, cfgC} {
				if err := st.SaveConfig(cfg); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.SelectConfig(cfgA.ID); err != nil {
				t.Fatal(err)
			}

			a := newAppWithStore(st)
			t.Cleanup(func() {
				a.closeSplitRuntime()
				a.shutdown()
			})
			prevPlay := splitSlotPlaybackFn
			splitSlotPlaybackFn = func(*app, int, model.Channel) {}
			t.Cleanup(func() { splitSlotPlaybackFn = prevPlay })
			disp := installSplitQueuedDispatcher(t, a)

			s := a.splitState()
			s.layoutMode = splitLayoutGrid
			a.settings.splitLayoutMode = splitLayoutGrid
			s.slots[0] = splitPresetTestSlot(chA, cfgA.ID, chA.Name(), false)
			var existingID string
			if mode == "overwrite" {
				saved, _, err := a.saveSplitPresetCurrent(s, "Existing")
				if err != nil {
					t.Fatal(err)
				}
				existingID = saved.ID
			}

			// Put unhydrated cfgB in slot 1, leaving cfgC also unhydrated.
			a.channelsLoaded[cfgB.ID] = false
			a.findConfigByID(cfgB.ID).Channels = nil
			a.channelsLoaded[cfgC.ID] = false
			a.findConfigByID(cfgC.ID).Channels = nil
			s.slots[1] = splitPresetTestSlot(chB, cfgB.ID, chB.Name(), false)

			entered := make(chan struct{})
			release := make(chan struct{})
			prevHook := splitReadConfigForEpochHook
			t.Cleanup(func() { splitReadConfigForEpochHook = prevHook })
			splitReadConfigForEpochHook = func(app *app, st *store.Store, epoch uint64, id string) (*model.Config, error) {
				if id == cfgB.ID {
					close(entered)
					<-release
				}
				return app.readConfigForEpoch(st, epoch, id)
			}

			a.scopedNotices = nil
			if mode == "saveModal" {
				a.openSplitPresetSaveModal(s)
				s.presetModalName = "Snapshot Save"
				a.submitSplitPresetModal(s)
			} else {
				a.requestOverwriteSplitPreset(s, existingID, "")
			}

			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("mutation did not enter off-thread cfgB hydration")
			}

			// Mid-hydration: user assigns unhydrated cfgC to slot 2 and changes layout!
			a.assignSplitSlotChannel(2, cfgC.ID, chC)
			s.layoutMode = splitLayout3x3

			close(release)
			disp.waitAndDrain(t, 2*time.Second)

			if len(s.presets) != 1 {
				t.Fatalf("expected 1 saved preset, got %+v", s.presets)
			}
			got := s.presets[0]
			// Atomic snapshot at click time: layout=grid, 2 slots (chA + chB), ZERO silent drops!
			if got.LayoutMode != splitLayoutGrid || len(got.Slots) != 2 {
				t.Fatalf("CE-4.1 snapshot corrupted: layout=%q slots=%+v, want grid with 2 slots", got.LayoutMode, got.Slots)
			}
			for _, n := range a.scopedNotices {
				if strings.Contains(n.toast.Title, "已跳过") {
					t.Fatalf("CE-4.1: newly assigned unhydrated tile was falsely skipped as ephemeral: %q", n.toast.Title)
				}
			}
		})
	}
}

func TestSplitCE42_PresetLoadWhileGlobalMutedPreservesMainAudio(t *testing.T) {
	a, cfg, ch, favCh := splitPresetTestApp(t)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return newFakeNativePlayerSurface("test-native"), nil
	})
	mainVP, err := ui.NewVideoPlayer(&round58SplitDecoder{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mainVP.Close() })
	a.player.video = mainVP
	a.player.playing = true
	a.player.muted = false
	mainVP.SetMuted(false)

	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	a.settings.splitLayoutMode = splitLayoutGrid
	s.slots[0] = splitPresetTestSlot(ch, cfg.ID, ch.Name(), false)
	s.slots[1] = splitPresetTestSlot(favCh, "", favCh.Name(), false)
	preset, _, err := a.saveSplitPresetCurrent(s, "Muted Load Preset")
	if err != nil {
		t.Fatal(err)
	}

	// Globally mute Split while main player plays audibly.
	s.globalMuted = true
	s.mutedMainPlayerBySplit = false
	a.player.muted = false
	mainVP.SetMuted(false)

	loaded, missing, readFailed := a.loadSplitPreset(s, preset)
	if loaded != 2 || missing != 0 || readFailed != 0 {
		t.Fatalf("loadSplitPreset = (%d,%d,%d), want (2,0,0)", loaded, missing, readFailed)
	}
	if !s.globalMuted {
		t.Fatal("CE-4.2: loading preset while globally muted unexpectedly unmuted Split")
	}
	if a.player.muted || s.mutedMainPlayerBySplit || mainVP.Muted() {
		t.Fatalf("CE-4.2 double-silence: player.muted=%t mutedMainBySplit=%t mainVP.Muted=%t",
			a.player.muted, s.mutedMainPlayerBySplit, mainVP.Muted())
	}
	for i := 0; i < 2; i++ {
		if surf, ok := s.slots[i].nativeSurf.(*fakeNativePlayerSurface); ok && !splitNativeFakeMuted(surf) {
			t.Fatalf("CE-4.2: split slot %d unmuted while globalMuted=true", i)
		}
	}
}

func TestSplitCE43_PausedRelayTileReleasesWakeLockAndSurvivesZoomExit(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayout2x1
	a.settings.splitLayoutMode = splitLayout2x1

	vpPaused, err := ui.NewVideoPlayer(&round58SplitDecoder{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vpPaused.Close() })
	vpPaused.Pause()

	ch0 := splitNativeTestChannel("Paused Relay", 1)
	ch1 := splitNativeTestChannel("Playing Native", 2)
	f1 := newFakeNativePlayerSurface("test-native")

	s.slots[0] = splitSlot{
		channel:   &ch0,
		title:     ch0.Name(),
		startID:   nextSplitStartID(),
		vp:        vpPaused,
		relaySess: &player.Session{RelayMode: "ffmpeg-hls"},
	}
	if splitSlotActivelyPlaying(&s.slots[0]) {
		t.Fatal("CE-4.3: paused relay tile reported splitSlotActivelyPlaying=true")
	}
	if a.splitSlotsActivelyPlaying() || a.splitVisibleSlotsActivelyPlaying() {
		t.Fatal("CE-4.3: paused relay tile held display wake lock")
	}

	s.slots[1] = splitSlot{
		channel:    &ch1,
		title:      ch1.Name(),
		startID:    nextSplitStartID(),
		nativeSurf: f1,
		nativeSnap: player.BackendSnapshot{State: "playing"},
	}
	s.pauseOthersOnZoom = true
	if !a.enterSplitZoom(s, 1) {
		t.Fatal("enterSplitZoom(1) failed")
	}
	if s.slots[0].zoomPaused {
		t.Fatal("CE-4.3: zoom background pause marked user-paused relay tile zoomPaused=true")
	}
	if !a.exitSplitZoom(s) {
		t.Fatal("exitSplitZoom failed")
	}
	if vpPaused.Playing() {
		t.Fatal("CE-4.3: exitSplitZoom unexpectedly unpaused user-paused relay tile")
	}
}

// ============================================================================
// R2: Randomized Stateful Command-Sequence PBT for Split Presets CoW Hydration
// & Picker Revalidation
// ============================================================================

func TestProp_SplitPresetsCoWHydrationAndPickerRevalidation(t *testing.T) {
	const numSeeds = 6
	const opsPerSeed = 45

	for seed := int64(1); seed <= numSeeds; seed++ {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed * 7919))
			dbPath := filepath.Join(t.TempDir(), "pbt.db")
			st, err := store.Open(dbPath)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })

			// Seed 5 configs: cfg-0 active, cfg-1..cfg-4 inactive.
			const nConfigs = 5
			chans := make([]model.Channel, nConfigs)
			for i := 0; i < nConfigs; i++ {
				ch := model.Channel{
					model.KeyName:       fmt.Sprintf("PBT-Ch-%d", i),
					model.KeyURL:        fmt.Sprintf("https://pbt.example.test/ch%d.m3u8", i),
					model.KeyGroupTitle: fmt.Sprintf("Grp-%d", i),
				}
				ch.EnsureEntryID(fmt.Sprintf("pbt-e-%d", i))
				ch.EnsureKey()
				chans[i] = ch
				cfg := &model.Config{
					ID:       fmt.Sprintf("cfg-%d", i),
					Title:    fmt.Sprintf("Config %d", i),
					Selected: i == 0,
					Channels: []model.Channel{ch},
				}
				if err := st.SaveConfig(cfg); err != nil {
					t.Fatalf("SaveConfig(%d): %v", i, err)
				}
			}
			if err := st.SelectConfig("cfg-0"); err != nil {
				t.Fatal(err)
			}

			a := newAppWithStore(st)
			t.Cleanup(func() {
				a.storeRestorePending.Store(false)
				a.closeSplitRuntime()
				a.shutdown()
			})
			prevPlay := splitSlotPlaybackFn
			splitSlotPlaybackFn = func(*app, int, model.Channel) {}
			t.Cleanup(func() { splitSlotPlaybackFn = prevPlay })
			disp := installSplitQueuedDispatcher(t, a)

			// Controllable off-thread SQLite read failure / delay hook.
			var hookMu sync.Mutex
			failIDs := make(map[string]error)
			var holdCh chan struct{}
			var holdOnce sync.Once
			var holdEntered chan struct{}
			prevHook := splitReadConfigForEpochHook
			t.Cleanup(func() { splitReadConfigForEpochHook = prevHook })
			splitReadConfigForEpochHook = func(app *app, s *store.Store, epoch uint64, id string) (*model.Config, error) {
				hookMu.Lock()
				fErr := failIDs[id]
				hc, he := holdCh, holdEntered
				hookMu.Unlock()
				if hc != nil {
					if he != nil {
						holdOnce.Do(func() { close(he) })
					}
					<-hc
				}
				if fErr != nil {
					return nil, fErr
				}
				return app.readConfigForEpoch(s, epoch, id)
			}

			releaseHold := func() {
				hookMu.Lock()
				hc := holdCh
				holdCh = nil
				holdEntered = nil
				hookMu.Unlock()
				if hc != nil {
					close(hc)
				}
			}
			t.Cleanup(releaseHold)

			s := a.splitState()
			s.layoutMode = splitLayoutGrid
			a.settings.splitLayoutMode = splitLayoutGrid
			s.slots[0] = splitPresetTestSlot(chans[0], "cfg-0", chans[0].Name(), false)
			a.reloadSplitPresetsIfNeeded(s)

			liveConfigIDs := func() []string {
				var out []string
				for _, cfg := range a.configs {
					if cfg != nil && !cfg.Archive {
						out = append(out, cfg.ID)
					}
				}
				return out
			}
			deadConfigSet := func() map[string]bool {
				dead := make(map[string]bool)
				for i := 0; i < nConfigs; i++ {
					id := fmt.Sprintf("cfg-%d", i)
					cfg := a.findConfigByID(id)
					if cfg == nil || cfg.Archive {
						dead[id] = true
					}
				}
				return dead
			}

			assertInvariants := func(step int, op string) {
				t.Helper()
				// 1. Preset cap <= maxSplitPresets (24) and unique IDs & trimmed names.
				if len(s.presets) > maxSplitPresets {
					t.Fatalf("step %d (%s): preset count %d exceeds cap %d", step, op, len(s.presets), maxSplitPresets)
				}
				seenID := make(map[string]bool, len(s.presets))
				seenName := make(map[string]bool, len(s.presets))
				for _, p := range s.presets {
					if seenID[p.ID] {
						t.Fatalf("step %d (%s): duplicate preset ID %q", step, op, p.ID)
					}
					seenID[p.ID] = true
					tn := strings.TrimSpace(p.Name)
					if seenName[tn] {
						t.Fatalf("step %d (%s): duplicate preset name %q", step, op, tn)
					}
					seenName[tn] = true
				}
				// 2. In-memory presets match SQLite when epoch matches and no restore pending.
				if s.presetsLoaded && !a.storeRestorePending.Load() && a.storeEpoch.Load() == s.presetsEpoch {
					persisted := a.loadSplitPresetsFromStore()
					if !splitPresetsEqual(s.presets, persisted) {
						t.Fatalf("step %d (%s): CoW divergence between memory (%d) and SQLite (%d)", step, op, len(s.presets), len(persisted))
					}
				}
				// 3. When picker is settled, ZERO archived/deleted configs appear in pickerAll or pickerFiltered.
				if s.pickerSlot >= 0 && s.pickerSource == 0 && s.pickerFilterValid && !s.pickerHydrateActive && s.pickerSearchCancel == nil {
					dead := deadConfigSet()
					for _, e := range s.pickerAll {
						if dead[e.configID] {
							t.Fatalf("step %d (%s): archived/deleted config %q leaked into pickerAll", step, op, e.configID)
						}
					}
					for _, e := range s.pickerFiltered {
						if dead[e.configID] {
							t.Fatalf("step %d (%s): archived/deleted config %q leaked into pickerFiltered", step, op, e.configID)
						}
					}
				}
			}

			nameSeq := 0
			for step := 0; step < opsPerSeed; step++ {
				op := rng.Intn(11)
				switch op {
				case 0: // Save current preset (sometimes up to cap)
					nameSeq++
					live := liveConfigIDs()
					if len(live) == 0 {
						continue
					}
					cid := live[rng.Intn(len(live))]
					var idx int
					_, _ = fmt.Sscanf(cid, "cfg-%d", &idx)
					s.slots[0] = splitPresetTestSlot(chans[idx], cid, chans[idx].Name(), false)
					_, _, _ = a.saveSplitPresetCurrent(s, fmt.Sprintf("P-%d-%d", seed, nameSeq))
					assertInvariants(step, "save")

				case 1: // Fill to cap+2 to exercise cap <= 24 enforcement
					live := liveConfigIDs()
					if len(live) == 0 {
						continue
					}
					cid := live[0]
					var idx int
					_, _ = fmt.Sscanf(cid, "cfg-%d", &idx)
					s.slots[0] = splitPresetTestSlot(chans[idx], cid, chans[idx].Name(), false)
					for k := 0; k < 3; k++ {
						nameSeq++
						_, _, err := a.saveSplitPresetCurrent(s, fmt.Sprintf("Cap-%d", nameSeq))
						if len(s.presets) >= maxSplitPresets && err == nil {
							// Overwrite only possible on duplicate name, which Cap-%d is not.
							t.Fatalf("step %d: save succeeded past cap %d", step, maxSplitPresets)
						}
					}
					assertInvariants(step, "cap-save")

				case 2: // Fail-closed read error on unhydrated config during overwrite/save
					live := liveConfigIDs()
					if len(live) == 0 || len(s.presets) == 0 {
						continue
					}
					cid := live[rng.Intn(len(live))]
					var idx int
					_, _ = fmt.Sscanf(cid, "cfg-%d", &idx)
					cfg := a.findConfigByID(cid)
					a.channelsLoaded[cid] = false
					cfg.Channels = nil
					s.slots[0] = splitPresetTestSlot(chans[idx], cid, chans[idx].Name(), false)
					before := slices.Clone(s.presets)
					// Inject SQLite error on sync read by temporarily unsetting store or testing async read err.
					hookMu.Lock()
					failIDs[cid] = errors.New("injected sqlite io error")
					hookMu.Unlock()
					targetID := s.presets[rng.Intn(len(s.presets))].ID
					a.requestOverwriteSplitPreset(s, targetID, "")
					disp.waitAndDrain(t, 2*time.Second)
					hookMu.Lock()
					delete(failIDs, cid)
					hookMu.Unlock()
					if !splitPresetsEqual(s.presets, before) {
						t.Fatalf("step %d: async overwrite mutated presets despite injected SQLite read error", step)
					}
					assertInvariants(step, "fail-closed-read")

				case 3: // Delayed async overwrite superseded by newer sync overwrite -> mutateGen rejects stale!
					live := liveConfigIDs()
					if len(live) < 2 || len(s.presets) == 0 {
						continue
					}
					cidSlow, cidFast := live[0], live[1]
					var idxSlow, idxFast int
					_, _ = fmt.Sscanf(cidSlow, "cfg-%d", &idxSlow)
					_, _ = fmt.Sscanf(cidFast, "cfg-%d", &idxFast)
					a.channelsLoaded[cidSlow] = false
					a.findConfigByID(cidSlow).Channels = nil
					targetID := s.presets[rng.Intn(len(s.presets))].ID

					hookMu.Lock()
					holdCh = make(chan struct{})
					holdEntered = make(chan struct{})
					holdOnce = sync.Once{}
					hookMu.Unlock()

					s.layoutMode = splitLayoutGrid
					s.slots[0] = splitPresetTestSlot(chans[idxSlow], cidSlow, chans[idxSlow].Name(), false)
					a.requestOverwriteSplitPreset(s, targetID, "")
					genStart := s.presetMutateGen
					select {
					case <-holdEntered:
					case <-time.After(2 * time.Second):
						t.Fatalf("step %d: async overwrite did not enter hydration", step)
					}
					// Supersede with sync overwrite using cached cidFast.
					_ = a.hydrateSplitConfigChannels(a.findConfigByID(cidFast))
					s.layoutMode = splitLayout3x2
					s.slots[0] = splitPresetTestSlot(chans[idxFast], cidFast, chans[idxFast].Name(), false)
					if _, err := a.overwriteSplitPreset(s, targetID); err != nil {
						releaseHold()
						t.Fatalf("step %d: sync overwrite failed: %v", step, err)
					}
					if s.presetMutateGen <= genStart {
						releaseHold()
						t.Fatalf("step %d: mutateGen did not advance (%d -> %d)", step, genStart, s.presetMutateGen)
					}
					wantSnap := slices.Clone(s.presets)
					releaseHold()
					time.Sleep(10 * time.Millisecond)
					disp.drainOnce()
					if !splitPresetsEqual(s.presets, wantSnap) {
						t.Fatalf("step %d: delayed async overwrite clobbered newer preset despite mutateGen", step)
					}
					assertInvariants(step, "delayed-overwrite-rejected")

				case 4: // Rename or delete an existing preset
					if len(s.presets) == 0 {
						continue
					}
					target := s.presets[rng.Intn(len(s.presets))]
					if rng.Intn(2) == 0 {
						nameSeq++
						_ = a.renameSplitPreset(s, target.ID, fmt.Sprintf("Ren-%d-%d", seed, nameSeq))
					} else {
						_ = a.deleteSplitPreset(s, target.ID)
					}
					assertInvariants(step, "rename-or-delete")

				case 5: // Restore-epoch abort during off-thread preset apply -> live tiles untouched!
					live := liveConfigIDs()
					if len(live) == 0 || len(s.presets) == 0 {
						continue
					}
					p := s.presets[rng.Intn(len(s.presets))]
					if len(p.Slots) == 0 || p.Slots[0].ConfigID == "" {
						continue
					}
					cid := p.Slots[0].ConfigID
					cfg := a.findConfigByID(cid)
					if cfg == nil || cfg.Archive {
						continue
					}
					a.channelsLoaded[cid] = false
					cfg.Channels = nil

					liveCh := model.Channel{model.KeyName: "LiveGuard", model.KeyURL: "https://example.test/guard.m3u8"}
					s.layoutMode = splitLayout2x1
					s.slots[0] = splitPresetTestSlot(liveCh, "", liveCh.Name(), false)

					hookMu.Lock()
					holdCh = make(chan struct{})
					holdEntered = make(chan struct{})
					holdOnce = sync.Once{}
					hookMu.Unlock()

					a.loadSplitPresetByID(s, p.ID)
					select {
					case <-holdEntered:
					case <-time.After(2 * time.Second):
						releaseHold()
						continue
					}
					// Simulate BackupReplaceRestore advancing storeEpoch mid-flight.
					a.storeEpoch.Add(1)
					releaseHold()
					disp.waitAndDrain(t, 2*time.Second)
					if s.layoutMode != splitLayout2x1 || s.slots[0].channel == nil || s.slots[0].channel.Name() != "LiveGuard" {
						t.Fatalf("step %d: restore-epoch advance did not abort preset apply non-destructively", step)
					}
					// Reload presets under new epoch.
					a.reloadSplitPresetsIfNeeded(s)
					assertInvariants(step, "restore-epoch-abort")

				case 6: // Picker async hydration with mid-flight ArchiveConfig or DeleteConfig
					live := liveConfigIDs()
					if len(live) < 2 {
						continue
					}
					victimID := live[len(live)-1]
					// Unhydrate all non-active live configs so picker hydrates off-thread.
					for _, id := range live {
						if id != a.activeConfigID {
							a.channelsLoaded[id] = false
							a.findConfigByID(id).Channels = nil
						}
					}
					hookMu.Lock()
					holdCh = make(chan struct{})
					holdEntered = make(chan struct{})
					holdOnce = sync.Once{}
					hookMu.Unlock()

					a.openSplitPicker(0)
					a.startSplitPickerAsyncJob(s)
					select {
					case <-holdEntered:
					case <-time.After(1 * time.Second):
						releaseHold()
						a.closeSplitPicker()
						continue
					}
					// Mid-flight archive or delete victimID!
					if rng.Intn(2) == 0 {
						if vc := a.findConfigByID(victimID); vc != nil {
							vc.Archive = true
							a.bumpConfigRev(victimID)
						}
					} else {
						for i := range a.configs {
							if a.configs[i] != nil && a.configs[i].ID == victimID {
								a.configs = append(a.configs[:i], a.configs[i+1:]...)
								break
							}
						}
						delete(a.configsByID, victimID)
						delete(a.channelsLoaded, victimID)
					}
					releaseHold()
					deadline := time.Now().Add(2 * time.Second)
					for !s.pickerFilterValid || s.pickerHydrateActive || s.pickerSearchCancel != nil {
						if time.Now().After(deadline) {
							t.Fatalf("step %d: picker revalidation timed out", step)
						}
						disp.waitAndDrain(t, 2*time.Second)
					}
					assertInvariants(step, "picker-revalidate")
					a.closeSplitPicker()

				case 7: // BackupReplaceRestore replacing presets envelope in SQLite + advancing epoch
					env := splitPresetsEnvelope{Version: 1, Presets: []splitPreset{{
						ID:         fmt.Sprintf("restored-%d-%d", seed, step),
						Name:       fmt.Sprintf("Restored %d", step),
						LayoutMode: splitLayout2x1,
						ActiveSlot: 0,
						Slots:      []splitPresetSlotRef{{Slot: 0, ConfigID: "cfg-0", EntryID: chans[0].EntryID()}},
					}}}
					raw, _ := json.Marshal(env)
					if err := a.store.SaveDeviceLocalSetting(store.SplitPresetsSettingKey, string(raw)); err != nil {
						t.Fatal(err)
					}
					a.storeEpoch.Add(1)
					a.reloadSplitPresetsIfNeeded(s)
					assertInvariants(step, "backup-replace-restore")

				case 8: // Toggle storeRestorePending -> writes MUST refuse without mutating memory!
					before := slices.Clone(s.presets)
					a.storeRestorePending.Store(true)
					_, _, saveErr := a.saveSplitPresetCurrent(s, "BlockedSave")
					if !errors.Is(saveErr, errSplitPresetRestorePending) {
						a.storeRestorePending.Store(false)
						t.Fatalf("step %d: save during restorePending returned %v, want %v", step, saveErr, errSplitPresetRestorePending)
					}
					if !splitPresetsEqual(s.presets, before) {
						a.storeRestorePending.Store(false)
						t.Fatalf("step %d: blocked save mutated s.presets", step)
					}
					a.storeRestorePending.Store(false)
					assertInvariants(step, "restore-pending-refuse")

				case 9: // Inject sql.ErrNoRows during async load -> missing count, not crash
					if len(s.presets) == 0 {
						continue
					}
					p := s.presets[rng.Intn(len(s.presets))]
					if len(p.Slots) > 0 && p.Slots[0].ConfigID != "" {
						cid := p.Slots[0].ConfigID
						if cfg := a.findConfigByID(cid); cfg != nil && !cfg.Archive {
							a.channelsLoaded[cid] = false
							cfg.Channels = nil
							hookMu.Lock()
							failIDs[cid] = sql.ErrNoRows
							hookMu.Unlock()
							a.loadSplitPresetByID(s, p.ID)
							disp.waitAndDrain(t, 2*time.Second)
							hookMu.Lock()
							delete(failIDs, cid)
							hookMu.Unlock()
						}
					}
					assertInvariants(step, "err-no-rows")

				case 10: // Unarchive / restore a dead config so remaining steps have live sources
					for i := 0; i < nConfigs; i++ {
						id := fmt.Sprintf("cfg-%d", i)
						if cfg := a.findConfigByID(id); cfg != nil && cfg.Archive {
							cfg.Archive = false
							a.bumpConfigRev(id)
							break
						}
					}
					assertInvariants(step, "unarchive")
				}
			}
		})
	}
}
