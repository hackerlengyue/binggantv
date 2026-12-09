package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"binggantv/internal/model"
	"binggantv/internal/player"
)

var benchSplitPickerKeySink int

func BenchmarkSplitPickerListKeys_20kEmptyQuery(b *testing.B) {
	a := newApp()
	a.disableVideoOpen = true
	b.Cleanup(func() {
		a.closeSplitRuntime()
		a.shutdown()
	})

	const nChannels = 20000
	channels := make([]model.Channel, nChannels)
	for i := 0; i < nChannels; i++ {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("Picker Channel %05d", i),
			model.KeyURL:        fmt.Sprintf("https://example.test/picker/%05d.m3u8", i),
			model.KeyGroupTitle: fmt.Sprintf("Group %02d", i%32),
		}
		ch.EnsureEntryID(fmt.Sprintf("pk-entry-%05d", i))
		ch.EnsureKey()
		channels[i] = ch
	}
	cfg := &model.Config{
		ID:           "cfg-picker-20k",
		Title:        "Picker 20k",
		Selected:     true,
		Channels:     channels,
		ChannelCount: nChannels,
	}
	a.configs = []*model.Config{cfg}
	a.configsByID = map[string]*model.Config{cfg.ID: cfg}
	a.activeConfigID = cfg.ID
	a.channelsLoaded = map[string]bool{cfg.ID: true}
	a.configRevs[cfg.ID] = 1

	s := a.splitState()
	s.pickerSlot = 0
	s.pickerSource = 0
	s.pickerQuery = ""
	entries := a.filteredSplitPickerEntries(s)
	if len(entries) != nChannels {
		b.Fatalf("filteredSplitPickerEntries len = %d, want %d", len(entries), nChannels)
	}

	// Mirrors the exact ui.List key callback signature (entry passed by value).
	keyFn := func(entry splitPickerEntry) string {
		return entry.listKey()
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		totalLen := 0
		for j := range entries {
			totalLen += len(keyFn(entries[j]))
		}
		benchSplitPickerKeySink = totalLen
	}
}

// ============================================================================
// Model 4 (R1): Restored & Upgraded Split-Screen Zoom / Mute / EOF / Fail /
// Suspend-Wake Failover / Layout Shrink / Close-Split BFS Model Checker +
// Real-App Production Verification.
// ============================================================================

type m4SlotPlayState uint8

const (
	m4SlotEmpty m4SlotPlayState = iota
	m4SlotPlaying
	m4SlotEnded
	m4SlotLoading
	m4SlotFailed
	m4SlotParked // populated, powerPaused after suspend retired an in-flight load
)

type m4Slot struct {
	state       m4SlotPlayState
	finite      bool
	zoomPaused  bool
	powerPaused bool
	mutedHW     bool // last hardware mute value pushed by applySplitAudioFocus
}

type m4State struct {
	// Main player state
	mainPlaying            bool
	mainMuted              bool
	mutedMainPlayerBySplit bool

	// Desktop power & window lifecycle
	suspended   bool
	closed      bool
	layoutSlots int8 // 2 (2x1) or 3 (grid with slot 2 hidden upon shrink)

	// Split window state
	activeSlot              int8
	zoomedSlot              int8 // -1 or visible slot index
	globalMuted             bool
	pauseOthersOnZoom       bool
	deferredAudioHandoff    bool
	deferredAudioHandoffIdx int8
	slots                   [3]m4Slot
}

type m4TraceNode struct {
	parent int
	action string
	state  m4State
}

func m4FormatTrace(nodes []m4TraceNode, idx int) string {
	var steps []string
	for cur := idx; cur >= 0; cur = nodes[cur].parent {
		if nodes[cur].action != "" {
			steps = append(steps, fmt.Sprintf("%s -> %+v", nodes[cur].action, nodes[cur].state))
		} else {
			steps = append(steps, fmt.Sprintf("INIT -> %+v", nodes[cur].state))
		}
	}
	slices.Reverse(steps)
	return strings.Join(steps, "\n  ")
}

func (s *m4State) visibleCount() int {
	return int(s.layoutSlots)
}

func (s *m4State) slotActivelyPlaying(i int) bool {
	if s.closed || i < 0 || i >= s.visibleCount() {
		return false
	}
	sl := s.slots[i]
	return sl.state == m4SlotPlaying && !sl.zoomPaused && !sl.powerPaused
}

func (s *m4State) anySlotPlayingOrLoading() bool {
	if s.closed {
		return false
	}
	for i := 0; i < s.visibleCount(); i++ {
		if s.slots[i].state == m4SlotLoading || s.slotActivelyPlaying(i) {
			return true
		}
	}
	return false
}

func (s *m4State) anySlotPowerPaused() bool {
	if s.closed {
		return false
	}
	for i := 0; i < s.visibleCount(); i++ {
		if s.slots[i].state != m4SlotEmpty && s.slots[i].powerPaused {
			return true
		}
	}
	return false
}

func (s *m4State) anySlotAttached() bool {
	if s.closed {
		return false
	}
	for i := 0; i < s.visibleCount(); i++ {
		st := s.slots[i].state
		if st == m4SlotPlaying || st == m4SlotEnded {
			return true
		}
	}
	return false
}

// shouldHoldMainPlayerMute mirrors split_window.go:splitShouldHoldMainPlayerMute.
func (s *m4State) shouldHoldMainPlayerMute() bool {
	if s.closed {
		return false
	}
	return s.anySlotPlayingOrLoading() || s.suspended || s.anySlotPowerPaused()
}

func (s *m4State) slotShouldPauseBehindZoom(idx int) bool {
	return s.pauseOthersOnZoom && s.zoomedSlot >= 0 && int(s.zoomedSlot) != idx
}

func (s *m4State) zoomBlocksDeferredAudioHandoff(idx int) bool {
	if int(s.zoomedSlot) != idx {
		return false
	}
	if s.pauseOthersOnZoom {
		return true
	}
	for i := 0; i < s.visibleCount(); i++ {
		if i != idx && s.slots[i].zoomPaused {
			return true
		}
	}
	return false
}

func (s *m4State) slotMuted(idx int) bool {
	if s.closed || idx < 0 || idx >= s.visibleCount() {
		return true
	}
	return s.globalMuted || int(s.activeSlot) != idx || s.slotShouldPauseBehindZoom(idx) || s.slots[idx].zoomPaused
}

func (s *m4State) slotAudible(idx int) bool {
	return int(s.activeSlot) == idx && !s.globalMuted && s.slotActivelyPlaying(idx)
}

func (s *m4State) applySplitAudioFocus() {
	for i := 0; i < len(s.slots); i++ {
		if s.closed || i >= s.visibleCount() || s.slots[i].state == m4SlotEmpty {
			s.slots[i].mutedHW = true
			continue
		}
		s.slots[i].mutedHW = s.slotMuted(i)
	}
}

func (s *m4State) muteMainPlayerForSplit() {
	if s.mainMuted || !s.mainPlaying {
		return
	}
	s.mutedMainPlayerBySplit = true
	s.mainMuted = true
}

func (s *m4State) restoreMainPlayerAudioAfterSplit() {
	if !s.mutedMainPlayerBySplit {
		return
	}
	s.mutedMainPlayerBySplit = false
	if s.mainMuted {
		s.mainMuted = false
	}
}

func (s *m4State) clearDeferredAudioHandoff() {
	s.deferredAudioHandoff = false
	s.deferredAudioHandoffIdx = 0
}

// pauseSplitSlotsForSuspend mirrors split_window.go:pauseSplitSlotsForSuspend.
func (s *m4State) pauseSplitSlotsForSuspend() {
	s.suspended = true
	for i := 0; i < s.visibleCount(); i++ {
		sl := &s.slots[i]
		zoomPaused := sl.zoomPaused
		connecting := sl.state == m4SlotLoading
		liveEnded := sl.state == m4SlotEnded && !sl.finite
		if sl.powerPaused || (!zoomPaused && !connecting && !s.slotActivelyPlaying(i) && !liveEnded) {
			continue
		}
		sl.powerPaused = true
		sl.zoomPaused = false
		if connecting {
			sl.state = m4SlotParked
		}
	}
}

// resumeSplitSlotsAfterSuspend mirrors split_window.go:resumeSplitSlotsAfterSuspend.
func (s *m4State) resumeSplitSlotsAfterSuspend() {
	if s.suspended || s.closed {
		return
	}
	resumed := false
	for i := 0; i < s.visibleCount(); i++ {
		sl := &s.slots[i]
		if !sl.powerPaused || (s.pauseOthersOnZoom && s.zoomedSlot >= 0 && i != int(s.zoomedSlot)) {
			continue
		}
		sl.powerPaused = false
		if sl.state == m4SlotEmpty {
			continue
		}
		sl.state = m4SlotLoading
		resumed = true
	}
	if resumed {
		if !s.globalMuted && s.anySlotPlayingOrLoading() {
			s.muteMainPlayerForSplit()
		}
		s.applySplitAudioFocus()
	}
}

// reconcileSplitAudioOwner mirrors split_window.go:reconcileSplitAudioOwner.
func (s *m4State) reconcileSplitAudioOwner() {
	isLive := func(i int) bool {
		return s.slots[i].state == m4SlotLoading || s.slotActivelyPlaying(i)
	}
	isResumable := func(i int) bool {
		sl := s.slots[i]
		return sl.state != m4SlotEmpty && sl.state != m4SlotFailed && (sl.powerPaused || sl.zoomPaused)
	}
	if s.activeSlot < 0 || int(s.activeSlot) >= s.visibleCount() || !isLive(int(s.activeSlot)) {
		next, bestResumable, bestAny := -1, -1, -1
		for i := 0; i < s.visibleCount(); i++ {
			if isLive(i) {
				next = i
				break
			}
			if bestResumable < 0 && isResumable(i) {
				bestResumable = i
			}
			if bestAny < 0 && s.slots[i].state != m4SlotEmpty {
				bestAny = i
			}
		}
		if next < 0 {
			next = bestResumable
		}
		if next < 0 {
			next = bestAny
		}
		if next < 0 {
			next = 0
		}
		if int8(next) != s.activeSlot {
			s.activeSlot = int8(next)
			if s.zoomedSlot >= 0 && int(s.zoomedSlot) != next && s.slots[next].state != m4SlotEmpty {
				s.zoomedSlot = int8(next)
				if s.slots[next].zoomPaused {
					s.resumeSplitZoomPausedSlot(next)
				}
			}
			if s.slots[next].powerPaused {
				s.resumeSplitSlotsAfterSuspend()
			}
		}
	}
	if !s.shouldHoldMainPlayerMute() {
		s.restoreMainPlayerAudioAfterSplit()
	}
}

func (s *m4State) reconcileSplitAudioPreservingDeferred(preserveDeferred bool) {
	if preserveDeferred && s.deferredAudioHandoff && (s.globalMuted || s.zoomBlocksDeferredAudioHandoff(int(s.deferredAudioHandoffIdx))) {
		if !s.shouldHoldMainPlayerMute() {
			s.restoreMainPlayerAudioAfterSplit()
		}
		return
	}
	s.reconcileSplitAudioOwner()
}

func (s *m4State) reconcileSplitAudioOwnerAfterEnd(idx int) {
	if int(s.activeSlot) != idx {
		return
	}
	if s.zoomBlocksDeferredAudioHandoff(idx) || s.globalMuted {
		s.deferredAudioHandoff = true
		s.deferredAudioHandoffIdx = int8(idx)
		if !s.shouldHoldMainPlayerMute() {
			s.restoreMainPlayerAudioAfterSplit()
		}
		return
	}
	prev := s.activeSlot
	s.reconcileSplitAudioOwner()
	if s.activeSlot != prev {
		s.applySplitAudioFocus()
	}
}

func (s *m4State) applyDeferredSplitAudioHandoff() bool {
	if !s.deferredAudioHandoff {
		return false
	}
	idx := int(s.deferredAudioHandoffIdx)
	if s.globalMuted || s.zoomBlocksDeferredAudioHandoff(idx) {
		return false
	}
	if idx < 0 || idx >= s.visibleCount() || int(s.activeSlot) != idx {
		s.clearDeferredAudioHandoff()
		return false
	}
	prev := s.activeSlot
	s.reconcileSplitAudioOwner()
	if s.activeSlot != prev {
		s.clearDeferredAudioHandoff()
		if !s.globalMuted && s.anySlotPlayingOrLoading() {
			s.muteMainPlayerForSplit()
		}
		return true
	}
	for i := 0; i < s.visibleCount(); i++ {
		if i != idx && s.slots[i].state == m4SlotLoading {
			return false
		}
	}
	s.clearDeferredAudioHandoff()
	return false
}

func (s *m4State) pauseSplitBackgroundSlots(idx int) {
	for i := 0; i < s.visibleCount(); i++ {
		if i == idx {
			continue
		}
		sl := &s.slots[i]
		if sl.state == m4SlotEmpty || sl.zoomPaused || sl.powerPaused || !s.slotActivelyPlaying(i) {
			continue
		}
		sl.zoomPaused = true
	}
	s.applySplitAudioFocus()
	if !s.shouldHoldMainPlayerMute() {
		s.restoreMainPlayerAudioAfterSplit()
	}
}

func (s *m4State) resumeSplitZoomPausedSlot(i int) bool {
	if i < 0 || i >= s.visibleCount() || !s.slots[i].zoomPaused {
		return false
	}
	s.slots[i].zoomPaused = false
	if s.slots[i].state == m4SlotEmpty || s.slots[i].powerPaused {
		return true
	}
	if s.slots[i].state == m4SlotEnded {
		if !s.slots[i].finite {
			s.slots[i].state = m4SlotLoading
			if s.deferredAudioHandoff && int(s.deferredAudioHandoffIdx) == i {
				s.clearDeferredAudioHandoff()
			}
			if !s.globalMuted {
				s.muteMainPlayerForSplit()
			}
			s.applySplitAudioFocus()
		}
		return true
	}
	if !s.globalMuted {
		s.muteMainPlayerForSplit()
	}
	return true
}

func (s *m4State) resumeSplitZoomPausedSlots() {
	for i := 0; i < s.visibleCount(); i++ {
		s.resumeSplitZoomPausedSlot(i)
	}
}

func (s *m4State) focusSplitSlot(idx int) {
	if idx < 0 || idx >= s.visibleCount() || s.slots[idx].state == m4SlotEmpty {
		return
	}
	if s.zoomedSlot >= 0 && int(s.zoomedSlot) != idx {
		s.enterSplitZoom(idx)
		return
	}
	s.clearDeferredAudioHandoff()
	unmuted := false
	if s.globalMuted {
		s.globalMuted = false
		unmuted = true
	}
	if int(s.activeSlot) == idx && !unmuted {
		if s.anySlotPlayingOrLoading() {
			s.muteMainPlayerForSplit()
		}
		return
	}
	s.activeSlot = int8(idx)
	if s.anySlotPlayingOrLoading() {
		s.muteMainPlayerForSplit()
	}
	s.applySplitAudioFocus()
}

func (s *m4State) enterSplitZoom(idx int) {
	if idx < 0 || idx >= s.visibleCount() || s.slots[idx].state == m4SlotEmpty || int(s.zoomedSlot) == idx {
		return
	}
	prevZoom := s.zoomedSlot
	s.zoomedSlot = int8(idx)
	if prevZoom >= 0 {
		if s.pauseOthersOnZoom {
			s.resumeSplitZoomPausedSlot(idx)
		} else {
			s.resumeSplitZoomPausedSlots()
		}
	}
	s.focusSplitSlot(idx)
	if s.pauseOthersOnZoom {
		s.pauseSplitBackgroundSlots(idx)
	}
	if !s.globalMuted && s.anySlotPlayingOrLoading() {
		s.muteMainPlayerForSplit()
	}
	s.applySplitAudioFocus()
	s.resumeSplitSlotsAfterSuspend()
}

func (s *m4State) exitSplitZoom() {
	if s.zoomedSlot < 0 {
		return
	}
	s.zoomedSlot = -1
	s.resumeSplitZoomPausedSlots()
	s.resumeSplitSlotsAfterSuspend()
	s.applyDeferredSplitAudioHandoff()
	if !s.globalMuted && s.anySlotPlayingOrLoading() {
		s.muteMainPlayerForSplit()
	}
	s.applySplitAudioFocus()
}

func (s *m4State) toggleSplitPauseOthersOnZoom() {
	s.pauseOthersOnZoom = !s.pauseOthersOnZoom
	if s.zoomedSlot < 0 {
		return
	}
	if s.pauseOthersOnZoom {
		s.pauseSplitBackgroundSlots(int(s.zoomedSlot))
		return
	}
	s.resumeSplitZoomPausedSlots()
	s.resumeSplitSlotsAfterSuspend()
	s.applyDeferredSplitAudioHandoff()
	if !s.globalMuted && s.anySlotPlayingOrLoading() {
		s.muteMainPlayerForSplit()
	}
	s.applySplitAudioFocus()
}

func (s *m4State) toggleSplitGlobalMute() {
	s.globalMuted = !s.globalMuted
	if !s.globalMuted {
		s.applyDeferredSplitAudioHandoff()
		if s.anySlotPlayingOrLoading() {
			s.muteMainPlayerForSplit()
		}
	}
	s.applySplitAudioFocus()
}

func (s *m4State) handleSplitAudioReadoutClick() {
	anyPop := false
	for i := 0; i < s.visibleCount(); i++ {
		if s.slots[i].state != m4SlotEmpty {
			anyPop = true
			break
		}
	}
	if !anyPop {
		return
	}
	if s.globalMuted {
		s.globalMuted = false
		s.applyDeferredSplitAudioHandoff()
		target := int(s.activeSlot)
		if target < 0 || target >= s.visibleCount() || s.slots[target].state == m4SlotEmpty {
			for i := 0; i < s.visibleCount(); i++ {
				if s.slots[i].state != m4SlotEmpty {
					target = i
					break
				}
			}
		}
		if target >= 0 && target < s.visibleCount() && s.slots[target].state != m4SlotEmpty {
			s.activeSlot = int8(target)
			if s.zoomedSlot >= 0 && int(s.zoomedSlot) != target {
				s.enterSplitZoom(target)
			}
		}
		if s.anySlotPlayingOrLoading() {
			s.muteMainPlayerForSplit()
		}
		s.applySplitAudioFocus()
		return
	}
	n := s.visibleCount()
	for step := 1; step <= n; step++ {
		cand := (int(s.activeSlot) + step) % n
		if s.slots[cand].state != m4SlotEmpty {
			s.focusSplitSlot(cand)
			return
		}
	}
}

func (s *m4State) notifyMainPlayerUnmuted() {
	s.mutedMainPlayerBySplit = false
	hasLoading := false
	for i := 0; i < s.visibleCount(); i++ {
		if s.slots[i].state == m4SlotLoading {
			hasLoading = true
			break
		}
	}
	if s.anySlotAttached() || hasLoading {
		if !s.globalMuted {
			s.globalMuted = true
			s.applySplitAudioFocus()
		}
	}
}

func (s *m4State) toggleSplitSlotAudio(idx int) {
	if idx < 0 || idx >= s.visibleCount() || s.slots[idx].state == m4SlotEmpty {
		return
	}
	s.clearDeferredAudioHandoff()
	if int(s.activeSlot) == idx && !s.globalMuted {
		s.globalMuted = true
		s.applySplitAudioFocus()
		return
	}
	if s.zoomedSlot >= 0 && int(s.zoomedSlot) != idx {
		s.enterSplitZoom(idx)
		return
	}
	s.globalMuted = false
	s.activeSlot = int8(idx)
	if s.anySlotPlayingOrLoading() {
		s.muteMainPlayerForSplit()
	}
	s.applySplitAudioFocus()
}

func (s *m4State) swapSplitSlotWithMain(idx int) {
	if idx <= 0 || idx >= s.visibleCount() {
		return
	}
	if s.slots[0].state == m4SlotEmpty && s.slots[idx].state == m4SlotEmpty {
		return
	}
	s.slots[0], s.slots[idx] = s.slots[idx], s.slots[0]
	remap := func(v int8) int8 {
		switch int(v) {
		case idx:
			return 0
		case 0:
			return int8(idx)
		default:
			return v
		}
	}
	s.activeSlot = remap(s.activeSlot)
	s.zoomedSlot = remap(s.zoomedSlot)
	if s.deferredAudioHandoff {
		s.deferredAudioHandoffIdx = remap(s.deferredAudioHandoffIdx)
	}
	s.applySplitAudioFocus()

	if s.slots[0].state != m4SlotEmpty {
		s.activeSlot = 0
	}
	s.clearDeferredAudioHandoff()
	if s.zoomedSlot >= 0 && s.zoomedSlot != 0 && s.slots[0].state != m4SlotEmpty {
		s.zoomedSlot = 0
		if s.pauseOthersOnZoom {
			s.resumeSplitZoomPausedSlot(0)
			s.pauseSplitBackgroundSlots(0)
		} else {
			s.resumeSplitZoomPausedSlots()
		}
		if !s.globalMuted && s.anySlotPlayingOrLoading() {
			s.muteMainPlayerForSplit()
		}
		s.applySplitAudioFocus()
		s.resumeSplitSlotsAfterSuspend()
		return
	}
	s.applySplitAudioFocus()
}

func (s *m4State) finishSplitSlotRouteFailure(idx int) {
	if idx < 0 || idx >= s.visibleCount() || s.slots[idx].state == m4SlotEmpty {
		return
	}
	s.slots[idx].state = m4SlotFailed
	s.slots[idx].zoomPaused = false
	s.slots[idx].powerPaused = false
	s.reconcileSplitAudioPreservingDeferred(idx != int(s.deferredAudioHandoffIdx))
	s.applySplitAudioFocus()
}

func (s *m4State) closeSplitSlot(idx int) {
	if idx < 0 || idx >= s.visibleCount() || s.slots[idx].state == m4SlotEmpty {
		return
	}
	if int(s.zoomedSlot) == idx {
		s.exitSplitZoom()
	}
	if s.deferredAudioHandoff && int(s.deferredAudioHandoffIdx) == idx {
		s.clearDeferredAudioHandoff()
	}
	s.slots[idx] = m4Slot{mutedHW: true}
	s.reconcileSplitAudioPreservingDeferred(true)
	s.applySplitAudioFocus()
}

// shrinkLayoutToTwo mirrors split_window.go:applySplitLayoutModeLocked(s, splitLayout2x1).
func (s *m4State) shrinkLayoutToTwo() {
	if s.layoutSlots <= 2 {
		return
	}
	const newCount = 2
	for i := newCount; i < len(s.slots); i++ {
		s.slots[i] = m4Slot{mutedHW: true}
	}
	if s.deferredAudioHandoff && int(s.deferredAudioHandoffIdx) >= newCount {
		s.clearDeferredAudioHandoff()
	}
	s.layoutSlots = newCount
	s.exitSplitZoom()
	if int(s.activeSlot) >= newCount {
		s.reconcileSplitAudioOwner()
		s.applySplitAudioFocus()
	} else if !s.shouldHoldMainPlayerMute() {
		s.restoreMainPlayerAudioAfterSplit()
	}
}

// closeSplit mirrors split_window.go:closeSplitRuntime.
func (s *m4State) closeSplit() {
	for i := range s.slots {
		s.slots[i] = m4Slot{mutedHW: true}
	}
	s.zoomedSlot = -1
	s.pauseOthersOnZoom = false
	s.clearDeferredAudioHandoff()
	s.closed = true
	s.restoreMainPlayerAudioAfterSplit()
}

func m4CheckInvariants(s m4State) string {
	audibleCount := 0
	hwAudibleCount := 0
	audibleIdx := -1
	hwAudibleIdx := -1
	for i := 0; i < len(s.slots); i++ {
		if s.slotAudible(i) {
			audibleCount++
			audibleIdx = i
		}
		if s.slotActivelyPlaying(i) && !s.slots[i].mutedHW {
			hwAudibleCount++
			hwAudibleIdx = i
		}
	}
	mainAudible := s.mainPlaying && !s.mainMuted

	// (a) <= 1 audible stream across main + split (logical and hardware).
	totalAudible := audibleCount
	if mainAudible {
		totalAudible++
	}
	if totalAudible > 1 || hwAudibleCount > 1 || (mainAudible && hwAudibleCount > 0) {
		return fmt.Sprintf("(a) <=1 audible stream violated: mainAudible=%t splitAudible=%d hwAudible=%d",
			mainAudible, audibleCount, hwAudibleCount)
	}

	// (b) Zoomed slot is audible when playable, and hidden slots never play sound behind zoom.
	if s.zoomedSlot >= 0 {
		z := int(s.zoomedSlot)
		if s.closed || z >= s.visibleCount() || s.slots[z].state == m4SlotEmpty {
			return fmt.Sprintf("(b) zoomedSlot=%d invalid (closed=%t visible=%d)", z, s.closed, s.visibleCount())
		}
		if audibleIdx >= 0 && audibleIdx != z {
			return fmt.Sprintf("(b) hidden slot %d audible behind zoomedSlot=%d (activeSlot=%d)", audibleIdx, z, s.activeSlot)
		}
		if hwAudibleIdx >= 0 && hwAudibleIdx != z {
			return fmt.Sprintf("(b) hidden slot %d HW-audible behind zoomedSlot=%d", hwAudibleIdx, z)
		}
		if !s.globalMuted && s.slotActivelyPlaying(z) {
			if !s.slotAudible(z) || s.slots[z].mutedHW || int(s.activeSlot) != z {
				return fmt.Sprintf("(b) playable zoomedSlot=%d is NOT audible (activeSlot=%d mutedHW=%t)", z, s.activeSlot, s.slots[z].mutedHW)
			}
		}
	}

	// (d) Closing split or all-EOF (no slot holding mute) restores main player audio.
	if (s.closed || !s.shouldHoldMainPlayerMute()) && s.mutedMainPlayerBySplit {
		return fmt.Sprintf("(d) main player audio not restored (closed=%t shouldHold=%t mainMuted=%t)",
			s.closed, s.shouldHoldMainPlayerMute(), s.mainMuted)
	}

	// (e) Hidden slots beyond layoutSlots are completely detached.
	for i := s.visibleCount(); i < len(s.slots); i++ {
		sl := s.slots[i]
		if sl.state != m4SlotEmpty || sl.zoomPaused || sl.powerPaused || !sl.mutedHW {
			return fmt.Sprintf("(e) hidden slot %d not cleanly detached: %+v", i, sl)
		}
	}
	if !s.closed && int(s.activeSlot) >= s.visibleCount() {
		return fmt.Sprintf("(e) activeSlot=%d >= visibleCount=%d", s.activeSlot, s.visibleCount())
	}
	if s.deferredAudioHandoff && int(s.deferredAudioHandoffIdx) >= s.visibleCount() {
		return fmt.Sprintf("(e) deferredAudioHandoffIdx=%d >= visibleCount=%d", s.deferredAudioHandoffIdx, s.visibleCount())
	}
	return ""
}

func m4Step(s m4State, allowSuspend, allowShrink bool, emit func(action string, next m4State)) {
	if s.closed {
		return
	}
	n := s.visibleCount()
	for i := 0; i < n; i++ {
		if s.slots[i].state != m4SlotEmpty && int(s.zoomedSlot) != i {
			ns := s
			ns.enterSplitZoom(i)
			emit(fmt.Sprintf("EnterZoom(%d)", i), ns)
		}
	}
	if s.zoomedSlot >= 0 {
		ns := s
		ns.exitSplitZoom()
		emit("ExitZoom", ns)
	}
	{
		ns := s
		ns.toggleSplitPauseOthersOnZoom()
		emit("TogglePauseOthersOnZoom", ns)
	}
	for i := 0; i < n; i++ {
		if s.slots[i].state != m4SlotEmpty {
			ns := s
			ns.focusSplitSlot(i)
			emit(fmt.Sprintf("FocusSlot(%d)", i), ns)
		}
	}
	for i := 0; i < n; i++ {
		if s.slots[i].state != m4SlotEmpty {
			ns := s
			ns.toggleSplitSlotAudio(i)
			emit(fmt.Sprintf("ToggleSlotAudio(%d)", i), ns)
		}
	}
	for i := 1; i < n; i++ {
		if s.slots[0].state != m4SlotEmpty || s.slots[i].state != m4SlotEmpty {
			ns := s
			ns.swapSplitSlotWithMain(i)
			emit(fmt.Sprintf("SwapSlotWithMain(%d)", i), ns)
		}
	}
	{
		ns := s
		ns.toggleSplitGlobalMute()
		emit("ToggleGlobalMute", ns)
	}
	{
		ns := s
		ns.handleSplitAudioReadoutClick()
		emit("ClickAudioReadout", ns)
	}
	// VOD EOF on actively playing finite slot.
	for i := 0; i < n; i++ {
		if s.slots[i].finite && s.slotActivelyPlaying(i) {
			ns := s
			ns.slots[i].state = m4SlotEnded
			ns.reconcileSplitAudioOwnerAfterEnd(i)
			if !ns.shouldHoldMainPlayerMute() {
				ns.restoreMainPlayerAudioAfterSplit()
			}
			ns.applySplitAudioFocus()
			emit(fmt.Sprintf("VOD_EOF(%d)", i), ns)
		}
	}
	// Live stream reaching EOF while zoomPaused.
	for i := 0; i < n; i++ {
		if !s.slots[i].finite && s.slots[i].state == m4SlotPlaying && s.slots[i].zoomPaused && !s.slots[i].powerPaused {
			ns := s
			ns.slots[i].state = m4SlotEnded
			emit(fmt.Sprintf("LiveEOFWhileZoomPaused(%d)", i), ns)
		}
	}
	// Loading slot finishes startup.
	for i := 0; i < n; i++ {
		if s.slots[i].state == m4SlotLoading && !s.suspended {
			ns := s
			ns.slots[i].state = m4SlotPlaying
			if ns.slotShouldPauseBehindZoom(i) {
				ns.slots[i].zoomPaused = true
				if !ns.shouldHoldMainPlayerMute() {
					ns.restoreMainPlayerAudioAfterSplit()
				}
			} else {
				ns.applyDeferredSplitAudioHandoff()
				if !ns.globalMuted {
					ns.muteMainPlayerForSplit()
				}
			}
			ns.applySplitAudioFocus()
			emit(fmt.Sprintf("LoadingFinish(%d)", i), ns)
		}
	}
	// Route/playback failure on loading or actively playing slot (triggers wake failover when sibling is powerPaused!).
	for i := 0; i < n; i++ {
		if !s.suspended && !s.slots[i].powerPaused && (s.slots[i].state == m4SlotLoading || s.slotActivelyPlaying(i)) {
			ns := s
			ns.finishSplitSlotRouteFailure(i)
			emit(fmt.Sprintf("FailSlot(%d)", i), ns)
		}
	}
	// Replay ended finite slot.
	for i := 0; i < n; i++ {
		if s.slots[i].finite && s.slots[i].state == m4SlotEnded && !s.slots[i].powerPaused && !s.suspended {
			ns := s
			ns.slots[i].state = m4SlotPlaying
			ns.slots[i].zoomPaused = false
			if ns.deferredAudioHandoff && int(ns.deferredAudioHandoffIdx) == i {
				ns.clearDeferredAudioHandoff()
			}
			if ns.slotShouldPauseBehindZoom(i) {
				ns.slots[i].zoomPaused = true
				if !ns.shouldHoldMainPlayerMute() {
					ns.restoreMainPlayerAudioAfterSplit()
				}
			} else if !ns.globalMuted {
				ns.muteMainPlayerForSplit()
			}
			ns.applySplitAudioFocus()
			emit(fmt.Sprintf("ReplaySlot(%d)", i), ns)
		}
	}
	// System suspend & wake.
	if allowSuspend {
		if !s.suspended && (s.anySlotPlayingOrLoading() || func() bool {
			for i := 0; i < n; i++ {
				if s.slots[i].zoomPaused || (!s.slots[i].finite && s.slots[i].state == m4SlotEnded) {
					return true
				}
			}
			return false
		}()) {
			ns := s
			ns.pauseSplitSlotsForSuspend()
			emit("Suspend", ns)
		} else if s.suspended {
			ns := s
			ns.suspended = false
			ns.resumeSplitSlotsAfterSuspend()
			if !ns.shouldHoldMainPlayerMute() {
				ns.restoreMainPlayerAudioAfterSplit()
			}
			emit("Wake", ns)
		}
	}
	// Layout shrink (grid 3-slot -> 2x1 2-slot).
	if allowShrink && s.layoutSlots > 2 {
		ns := s
		ns.shrinkLayoutToTwo()
		emit("LayoutShrink(3->2)", ns)
	}
	// Main player manual unmute by user.
	if s.mainPlaying && s.mainMuted {
		ns := s
		ns.mainMuted = false
		ns.notifyMainPlayerUnmuted()
		emit("MainPlayerManualUnmute", ns)
	}
	// Close individual slot.
	for i := 0; i < n; i++ {
		if s.slots[i].state != m4SlotEmpty {
			ns := s
			ns.closeSplitSlot(i)
			emit(fmt.Sprintf("CloseSlot(%d)", i), ns)
		}
	}
	// Close whole split window.
	{
		ns := s
		ns.closeSplit()
		emit("CloseSplit", ns)
	}
}

func TestModel4_SplitZoomMuteEOFAudioFocus(t *testing.T) {
	t.Run("BFS_ZoomMuteEOFFailSuspendWakeClose", func(t *testing.T) {
		init := m4State{
			mainPlaying:            true,
			mainMuted:              true,
			mutedMainPlayerBySplit: true,
			layoutSlots:            2,
			activeSlot:             0,
			zoomedSlot:             -1,
			slots: [3]m4Slot{
				{state: m4SlotPlaying, finite: true, mutedHW: false},
				{state: m4SlotPlaying, finite: false, mutedHW: true},
				{state: m4SlotEmpty, mutedHW: true},
			},
		}

		visited := map[m4State]int{init: 0}
		nodes := []m4TraceNode{{parent: -1, state: init}}
		transitions := 0
		wakeFailoverObserved := 0
		closeSplitRestoreObserved := 0
		allEOFRestoreObserved := 0

		for head := 0; head < len(nodes); head++ {
			cur := nodes[head].state
			if msg := m4CheckInvariants(cur); msg != "" {
				t.Fatalf("Model 4 invariant failed:\n  %s\nShortest trace:\n  %s", msg, m4FormatTrace(nodes, head))
			}

			m4Step(cur, true, false, func(action string, next m4State) {
				transitions++
				// (c) Verify suspend->wake failover resumes an error-free powerPaused sibling when active fails!
				if strings.HasPrefix(action, "FailSlot(") && !cur.suspended {
					var failedIdx int
					_, _ = fmt.Sscanf(action, "FailSlot(%d)", &failedIdx)
					other := 1 - failedIdx
					preservedDeferred := cur.deferredAudioHandoff &&
						failedIdx != int(cur.deferredAudioHandoffIdx) &&
						(cur.globalMuted || cur.zoomBlocksDeferredAudioHandoff(int(cur.deferredAudioHandoffIdx)))
					if int(cur.activeSlot) == failedIdx && !preservedDeferred &&
						cur.slots[other].state != m4SlotEmpty &&
						cur.slots[other].state != m4SlotFailed &&
						cur.slots[other].powerPaused {
						wakeFailoverObserved++
						if next.slots[other].powerPaused || next.slots[other].state != m4SlotLoading || int(next.activeSlot) != other {
							t.Fatalf("(c) suspend->wake failover failed to resume error-free sibling %d after %s:\n  prev=%+v\n  next=%+v\n  trace:\n  %s",
								other, action, cur, next, m4FormatTrace(nodes, head))
						}
						if cur.zoomedSlot >= 0 && int(next.zoomedSlot) != other {
							t.Fatalf("(c) suspend->wake failover did not move zoom to resumed sibling %d: next=%+v\n  trace:\n  %s",
								other, next, m4FormatTrace(nodes, head))
						}
					}
				}
				// (d) Track CloseSplit & all-EOF main-audio restoration witnesses.
				if action == "CloseSplit" && cur.mutedMainPlayerBySplit {
					if next.mutedMainPlayerBySplit || next.mainMuted {
						t.Fatalf("(d) CloseSplit did not restore main player audio:\n  trace:\n  %s", m4FormatTrace(nodes, head))
					}
					closeSplitRestoreObserved++
				}
				if strings.HasPrefix(action, "VOD_EOF(") && cur.mutedMainPlayerBySplit && !next.shouldHoldMainPlayerMute() {
					if next.mutedMainPlayerBySplit || next.mainMuted {
						t.Fatalf("(d) all-EOF did not restore main player audio:\n  trace:\n  %s", m4FormatTrace(nodes, head))
					}
					allEOFRestoreObserved++
				}
				if _, seen := visited[next]; !seen {
					visited[next] = len(nodes)
					nodes = append(nodes, m4TraceNode{parent: head, action: action, state: next})
				}
			})
		}

		if wakeFailoverObserved == 0 {
			t.Fatal("BFS did not reach any suspend->wake failover transition")
		}
		if closeSplitRestoreObserved == 0 || allEOFRestoreObserved == 0 {
			t.Fatalf("BFS missing restoration witnesses: closeSplit=%d allEOF=%d", closeSplitRestoreObserved, allEOFRestoreObserved)
		}
		t.Logf("Model 4 Core BFS (K=2 + Fail + Suspend/Wake + CloseSplit): states=%d transitions=%d wakeFailovers=%d closeRestores=%d eofRestores=%d | PROVED (a)(b)(c)(d)",
			len(nodes), transitions, wakeFailoverObserved, closeSplitRestoreObserved, allEOFRestoreObserved)
	})

	t.Run("BFS_LayoutShrinkDetachesHiddenSlots", func(t *testing.T) {
		init := m4State{
			mainPlaying:            true,
			mainMuted:              true,
			mutedMainPlayerBySplit: true,
			layoutSlots:            3,
			activeSlot:             2, // hidden slot initially owns audio
			zoomedSlot:             -1,
			slots: [3]m4Slot{
				{state: m4SlotPlaying, finite: true, mutedHW: true},
				{state: m4SlotPlaying, finite: false, mutedHW: true},
				{state: m4SlotPlaying, finite: true, mutedHW: false},
			},
		}

		visited := map[m4State]int{init: 0}
		nodes := []m4TraceNode{{parent: -1, state: init}}
		transitions := 0
		shrinkObserved := 0
		shrinkFromZoomHiddenObserved := 0
		shrinkFromDeferredHiddenObserved := 0

		for head := 0; head < len(nodes); head++ {
			cur := nodes[head].state
			if msg := m4CheckInvariants(cur); msg != "" {
				t.Fatalf("Model 4 Shrink BFS invariant failed:\n  %s\nShortest trace:\n  %s", msg, m4FormatTrace(nodes, head))
			}

			// Bounded shrink exploration: keep K=3 state space crisp by disallowing suspend here
			// (covered exhaustively in BFS_ZoomMuteEOFFailSuspendWakeClose) while allowing all
			// zoom/focus/swap/EOF/fail/close/shrink/close-split interactions across 3 slots.
			m4Step(cur, false, true, func(action string, next m4State) {
				transitions++
				if action == "LayoutShrink(3->2)" {
					shrinkObserved++
					if cur.zoomedSlot == 2 {
						shrinkFromZoomHiddenObserved++
					}
					if cur.deferredAudioHandoff && cur.deferredAudioHandoffIdx == 2 {
						shrinkFromDeferredHiddenObserved++
					}
					if next.slots[2].state != m4SlotEmpty || next.zoomedSlot >= 2 || next.activeSlot >= 2 ||
						(next.deferredAudioHandoff && next.deferredAudioHandoffIdx >= 2) {
						t.Fatalf("(e) LayoutShrink left hidden slot 2 attached or referenced: next=%+v\n  trace:\n  %s",
							next, m4FormatTrace(nodes, head))
					}
				}
				if _, seen := visited[next]; !seen {
					visited[next] = len(nodes)
					nodes = append(nodes, m4TraceNode{parent: head, action: action, state: next})
				}
			})
		}

		if shrinkObserved == 0 || shrinkFromZoomHiddenObserved == 0 || shrinkFromDeferredHiddenObserved == 0 {
			t.Fatalf("Shrink BFS missing witnesses: total=%d zoomedHidden=%d deferredHidden=%d",
				shrinkObserved, shrinkFromZoomHiddenObserved, shrinkFromDeferredHiddenObserved)
		}
		t.Logf("Model 4 Shrink BFS (K=3 -> K=2): states=%d transitions=%d shrinks=%d zoomedHiddenShrinks=%d deferredHiddenShrinks=%d | PROVED (a)(b)(d)(e)",
			len(nodes), transitions, shrinkObserved, shrinkFromZoomHiddenObserved, shrinkFromDeferredHiddenObserved)
	})

	t.Run("RealApp_TransitionsAndInvariants", func(t *testing.T) {
		assertRealInvariants := func(t *testing.T, label string, a *app, s *splitWindowState, fakes []*fakeNativePlayerSurface) {
			t.Helper()
			visible := splitLayoutSlotCount(s.layoutMode)
			audibleCount := 0
			hwAudibleCount := 0
			audibleIdx := -1
			hwAudibleIdx := -1
			for i := 0; i < visible; i++ {
				if splitSlotAudible(s, i) {
					audibleCount++
					audibleIdx = i
				}
				if splitSlotActivelyPlaying(&s.slots[i]) && s.slots[i].nativeSurf != nil {
					if f, ok := s.slots[i].nativeSurf.(*fakeNativePlayerSurface); ok && !splitNativeFakeMuted(f) {
						hwAudibleCount++
						hwAudibleIdx = i
					}
				}
			}
			mainAudible := a.player.playing && !a.player.muted
			totalAudible := audibleCount
			if mainAudible {
				totalAudible++
			}
			if totalAudible > 1 || hwAudibleCount > 1 || (mainAudible && hwAudibleCount > 0) {
				t.Fatalf("[%s] (a) <=1 audible stream violated: mainAudible=%t splitAudible=%d hwAudible=%d",
					label, mainAudible, audibleCount, hwAudibleCount)
			}
			if s.zoomedSlot >= 0 {
				z := s.zoomedSlot
				if z >= visible || s.slots[z].channel == nil {
					t.Fatalf("[%s] (b) invalid zoomedSlot=%d (visible=%d)", label, z, visible)
				}
				if audibleIdx >= 0 && audibleIdx != z {
					t.Fatalf("[%s] (b) hidden slot %d audible while zoomedSlot=%d", label, audibleIdx, z)
				}
				if hwAudibleIdx >= 0 && hwAudibleIdx != z {
					t.Fatalf("[%s] (b) hidden slot %d HW-audible while zoomedSlot=%d", label, hwAudibleIdx, z)
				}
				if !s.globalMuted && splitSlotActivelyPlaying(&s.slots[z]) {
					if !splitSlotAudible(s, z) || s.activeSlot != z {
						t.Fatalf("[%s] (b) playable zoomedSlot=%d not audible (activeSlot=%d)", label, z, s.activeSlot)
					}
					if f, ok := s.slots[z].nativeSurf.(*fakeNativePlayerSurface); ok && splitNativeFakeMuted(f) {
						t.Fatalf("[%s] (b) playable zoomedSlot=%d HW-muted", label, z)
					}
				}
			}
			if !a.splitShouldHoldMainPlayerMute(s) && s.mutedMainPlayerBySplit {
				t.Fatalf("[%s] (d) main player left muted when split does not hold mute (a.player.muted=%t)", label, a.player.muted)
			}
			for i := visible; i < maxSplitSlots; i++ {
				sl := &s.slots[i]
				if sl.channel != nil || sl.nativeSurf != nil || sl.vp != nil || sl.startID != 0 || sl.loading || sl.zoomPaused || sl.powerPaused {
					t.Fatalf("[%s] (e) hidden slot %d not cleanly detached: channel=%v surf=%v loading=%t startID=%d",
						label, i, sl.channel != nil, sl.nativeSurf != nil, sl.loading, sl.startID)
				}
			}
			_ = fakes
		}

		// --- Scenario 1: Real (a) & (b) — Zoom, PauseOthersOnZoom, VOD EOF, Toggle, Swap (incl. empty slot), Mute, Readout ---
		{
			a := splitNativeTestApp(t)
			a.player.playing = true
			a.player.loading = true
			a.player.muted = false
			var fakes []*fakeNativePlayerSurface
			installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
				f := newFakeNativePlayerSurface("test-native")
				fakes = append(fakes, f)
				return f, nil
			})
			cfg := a.activeConfig()
			a.assignSplitSlotChannel(0, cfg.ID, splitZoomVODChannel("点播一号", 1))
			a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("直播二号", 2))
			fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 30, DurationSec: 120})
			fakes[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 12})
			s := a.splitState()
			assertRealInvariants(t, "s1:initial", a, s, fakes)

			s.pauseOthersOnZoom = true
			a.enterSplitZoom(s, 0)
			fakes[1].emit(player.BackendSnapshot{State: "paused", PositionSec: 12})
			assertRealInvariants(t, "s1:zoom0", a, s, fakes)

			// VOD EOF on zoomed slot 0, then toggle off pauseOthersOnZoom -> hands audio & zoom to slot 1!
			fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120})
			assertRealInvariants(t, "s1:zoom0-eof", a, s, fakes)
			a.toggleSplitPauseOthersOnZoom(s)
			fakes[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 13})
			if s.activeSlot != 1 || s.zoomedSlot != 1 || !splitSlotAudible(s, 1) || splitNativeFakeMuted(fakes[1]) {
				t.Fatalf("s1: expected zoom+audio handoff to slot 1, got zoomed=%d active=%d audible=%t muted=%t",
					s.zoomedSlot, s.activeSlot, splitSlotAudible(s, 1), splitNativeFakeMuted(fakes[1]))
			}
			assertRealInvariants(t, "s1:unpause-handoff", a, s, fakes)

			// ToggleSlotAudio, SwapSlotWithMain, GlobalMute, AudioReadoutClick, MainPlayerManualUnmute.
			a.exitSplitZoom(s)
			a.toggleSplitSlotAudio(1)
			assertRealInvariants(t, "s1:toggle-mute", a, s, fakes)
			a.handleSplitAudioReadoutClick()
			assertRealInvariants(t, "s1:readout-unmute", a, s, fakes)
			a.enterSplitZoom(s, 1)
			a.swapSplitSlotWithMain(1)
			assertRealInvariants(t, "s1:swap-with-main-zoomed", a, s, fakes)
			if s.zoomedSlot != 0 || s.activeSlot != 0 || !splitSlotAudible(s, 0) {
				t.Fatalf("s1: expected slot 0 zoomed & audible after swap, got zoomed=%d active=%d", s.zoomedSlot, s.activeSlot)
			}

			// Edge case: close slot 1 so slot 1 is empty, keep zoomed on slot 0, then swap with empty slot 1!
			a.closeSplitSlot(1)
			a.swapSplitSlotWithMain(1)
			assertRealInvariants(t, "s1:swap-with-empty-slot-while-zoomed", a, s, fakes)

			// Manual main player unmute silences split so <= 1 audible stream holds.
			a.player.muted = false
			a.notifyMainPlayerUnmuted()
			assertRealInvariants(t, "s1:main-manual-unmute", a, s, fakes)
		}

		// --- Scenario 2: Real (c) — Suspend -> Wake -> Active Wake Failure -> Auto-Resume Error-Free Sibling ---
		{
			a := splitNativeTestApp(t)
			a.player.playing = true
			a.player.loading = true
			a.player.muted = false
			var fakes []*fakeNativePlayerSurface
			installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
				f := newFakeNativePlayerSurface("test-native")
				fakes = append(fakes, f)
				return f, nil
			})
			cfg := a.activeConfig()
			a.assignSplitSlotChannel(0, cfg.ID, splitNativeTestChannel("直播一号", 1))
			a.assignSplitSlotChannel(1, cfg.ID, splitNativeTestChannel("直播二号", 2))
			fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 10})
			fakes[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 20})

			s := a.splitState()
			s.pauseOthersOnZoom = true
			a.enterSplitZoom(s, 0)
			fakes[1].emit(player.BackendSnapshot{State: "paused", PositionSec: 20})
			assertRealInvariants(t, "s2:pre-suspend", a, s, fakes)

			// Suspend desktop -> both slots become powerPaused.
			if !a.pauseSplitSlotsForSuspend() {
				t.Fatal("s2: expected pauseSplitSlotsForSuspend to mark active/zoomPaused slots")
			}
			if !s.slots[0].powerPaused || !s.slots[1].powerPaused {
				t.Fatalf("s2: expected both slots powerPaused, got [0]=%t [1]=%t", s.slots[0].powerPaused, s.slots[1].powerPaused)
			}

			// Wake desktop -> only zoomed slot 0 resumes; background slot 1 stays powerPaused.
			a.resumeSplitSlotsAfterSuspend()
			if s.slots[0].powerPaused || !s.slots[1].powerPaused {
				t.Fatalf("s2: expected slot 0 resumed and slot 1 parked behind zoom, got [0].powerPaused=%t [1].powerPaused=%t",
					s.slots[0].powerPaused, s.slots[1].powerPaused)
			}

			// Zoomed slot 0 fails its wake reconnect -> failover MUST resume error-free powerPaused sibling slot 1!
			a.finishSplitSlotRouteFailure(s, 0, "wake reconnect failed")
			if s.slots[1].powerPaused {
				t.Fatal("s2: (c) wake failover left error-free sibling slot 1 powerPaused")
			}
			if s.activeSlot != 1 || s.zoomedSlot != 1 {
				t.Fatalf("s2: (c) expected wake failover activeSlot=1 zoomedSlot=1, got active=%d zoomed=%d",
					s.activeSlot, s.zoomedSlot)
			}
			if s.slots[1].nativeSurf == nil {
				t.Fatal("s2: (c) expected failover to open fresh native surface on sibling slot 1")
			}
			surf1 := s.slots[1].nativeSurf.(*fakeNativePlayerSurface)
			surf1.emit(player.BackendSnapshot{State: "playing", PositionSec: 21})
			if !splitSlotAudible(s, 1) || splitNativeFakeMuted(surf1) {
				t.Fatalf("s2: (c) resumed failover sibling 1 not audible: audible=%t hwMuted=%t",
					splitSlotAudible(s, 1), splitNativeFakeMuted(surf1))
			}
			assertRealInvariants(t, "s2:post-wake-failover", a, s, fakes)
		}

		// --- Scenario 3: Real (d) — CloseSplit, All-EOF, and PauseBackground Over Ended Zoom Restore Main Audio ---
		{
			// 3a: All-EOF restores main audio.
			a := splitNativeTestApp(t)
			a.player.playing = true
			a.player.loading = true
			a.player.muted = false
			var fakes []*fakeNativePlayerSurface
			installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
				f := newFakeNativePlayerSurface("test-native")
				fakes = append(fakes, f)
				return f, nil
			})
			cfg := a.activeConfig()
			a.assignSplitSlotChannel(0, cfg.ID, splitZoomVODChannel("点播一号", 1))
			a.assignSplitSlotChannel(1, cfg.ID, splitZoomVODChannel("点播二号", 2))
			fakes[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 10, DurationSec: 60})
			fakes[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 10, DurationSec: 60})
			s := a.splitState()
			if !s.mutedMainPlayerBySplit || !a.player.muted {
				t.Fatalf("s3a: expected split to mute main player initially, got mutedBySplit=%t mainMuted=%t",
					s.mutedMainPlayerBySplit, a.player.muted)
			}
			fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 60, DurationSec: 60})
			fakes[1].emit(player.BackendSnapshot{State: "ended", PositionSec: 60, DurationSec: 60})
			if s.mutedMainPlayerBySplit || a.player.muted {
				t.Fatalf("s3a: (d) all-EOF left main player muted: mutedBySplit=%t mainMuted=%t",
					s.mutedMainPlayerBySplit, a.player.muted)
			}
			assertRealInvariants(t, "s3a:all-eof", a, s, fakes)

			// 3b: CloseSplit restores main audio even while slots are actively playing.
			a2 := splitNativeTestApp(t)
			a2.player.playing = true
			a2.player.loading = true
			a2.player.muted = false
			var fakes2 []*fakeNativePlayerSurface
			installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
				f := newFakeNativePlayerSurface("test-native")
				fakes2 = append(fakes2, f)
				return f, nil
			})
			cfg2 := a2.activeConfig()
			a2.assignSplitSlotChannel(0, cfg2.ID, splitNativeTestChannel("直播一号", 1))
			fakes2[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 10})
			if !a2.player.muted {
				t.Fatal("s3b: expected main player muted while split tile plays")
			}
			a2.closeSplitRuntime()
			if a2.player.muted {
				t.Fatal("s3b: (d) closeSplitRuntime left main player muted")
			}
		}

		// --- Scenario 4: Real (e) — Layout Shrink (grid -> 2x1) Cleanly Detaches Hidden Slots ---
		{
			a := splitNativeTestApp(t)
			a.player.playing = true
			a.player.loading = true
			a.player.muted = false
			var fakes []*fakeNativePlayerSurface
			installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
				f := newFakeNativePlayerSurface("test-native")
				fakes = append(fakes, f)
				return f, nil
			})
			s := a.splitState()
			s.layoutMode = splitLayoutGrid
			cfg := a.activeConfig()
			for i := 0; i < 4; i++ {
				a.assignSplitSlotChannel(i, cfg.ID, splitNativeTestChannel(fmt.Sprintf("直播%d", i+1), i+1))
				fakes[i].emit(player.BackendSnapshot{State: "playing", PositionSec: float64(10 + i)})
			}
			// Put zoom, active audio, picker, and deferred handoff on the soon-to-be-hidden slots 2 & 3!
			a.enterSplitZoom(s, 2)
			s.pickerSlot = 3
			s.deferredAudioHandoff = true
			s.deferredAudioHandoffIdx = 3
			assertRealInvariants(t, "s4:pre-shrink", a, s, fakes)

			a.setSplitLayoutMode(splitLayout2x1)
			if s.zoomedSlot != -1 {
				t.Fatalf("s4: (e) expected zoom cleared on layout shrink, got zoomedSlot=%d", s.zoomedSlot)
			}
			if s.pickerSlot != -1 {
				t.Fatalf("s4: (e) expected hidden picker closed on layout shrink, got pickerSlot=%d", s.pickerSlot)
			}
			if s.deferredAudioHandoff {
				t.Fatal("s4: (e) expected deferred handoff on hidden slot 3 cleared on layout shrink")
			}
			if s.activeSlot < 0 || s.activeSlot >= 2 {
				t.Fatalf("s4: (e) expected activeSlot reconciled to visible range [0,2), got %d", s.activeSlot)
			}
			for _, hidden := range []int{2, 3} {
				closed, stopped := splitNativeFakeClosed(fakes[hidden])
				if !closed || !stopped || splitNativeFakeListeners(fakes[hidden]) != 0 {
					t.Fatalf("s4: (e) hidden slot %d native surface leaked: closed=%t stopped=%t listeners=%d",
						hidden, closed, stopped, splitNativeFakeListeners(fakes[hidden]))
				}
			}
			assertRealInvariants(t, "s4:post-shrink", a, s, fakes)

			// If remaining visible slots are closed/idle when shrinking from active hidden slot, main audio restores.
			a.closeSplitSlot(0)
			a.closeSplitSlot(1)
			if s.mutedMainPlayerBySplit || a.player.muted {
				t.Fatalf("s4: (d) main player audio not restored after emptying remaining visible slots: mutedBySplit=%t mainMuted=%t",
					s.mutedMainPlayerBySplit, a.player.muted)
			}
			assertRealInvariants(t, "s4:post-empty", a, s, fakes)
		}
	})
}
