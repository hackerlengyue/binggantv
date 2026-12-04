package main

import (
	"fmt"
	"strings"
	"testing"

	"binggantv/internal/player"
)

// ============================================================================
// Model 4: Split-Screen Zoom / Mute / EOF / Audio Focus (K = 2 slots)
// Faithfully models split_zoom.go & split_window.go line-for-line AND verifies
// any discovered counterexample directly on the REAL app + splitWindowState!
// ============================================================================

type m4SlotPlayState uint8

const (
	m4SlotEmpty m4SlotPlayState = iota
	m4SlotPlaying
	m4SlotEnded
	m4SlotLoading
)

type m4Slot struct {
	state      m4SlotPlayState
	finite     bool
	zoomPaused bool
	mutedHW    bool // last mute value pushed by applySplitAudioFocus
}

type m4State struct {
	// Main player state
	mainPlaying            bool
	mainMuted              bool
	mutedMainPlayerBySplit bool

	// Split window state
	activeSlot              int8 // 0 or 1
	zoomedSlot              int8 // -1, 0, or 1
	globalMuted             bool
	pauseOthersOnZoom       bool
	deferredAudioHandoff    bool
	deferredAudioHandoffIdx int8
	slots                   [2]m4Slot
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
	for i, j := 0, len(steps)-1; i < j; i, j = i+1, j-1 {
		steps[i], steps[j] = steps[j], steps[i]
	}
	return strings.Join(steps, "\n  ")
}

// --- Helpers matching split_zoom.go and split_window.go line-for-line ---

func (s *m4State) slotActivelyPlaying(i int) bool {
	sl := s.slots[i]
	return sl.state == m4SlotPlaying && !sl.zoomPaused
}

func (s *m4State) anySlotPlayingOrLoading() bool {
	for i := range 2 {
		if s.slots[i].state == m4SlotLoading || s.slotActivelyPlaying(i) {
			return true
		}
	}
	return false
}

func (s *m4State) anySlotAttached() bool {
	for i := range 2 {
		if s.slots[i].state == m4SlotPlaying || s.slots[i].state == m4SlotEnded {
			return true
		}
	}
	return false
}

func (s *m4State) shouldHoldMainPlayerMute() bool {
	return s.anySlotPlayingOrLoading()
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
	for i := range 2 {
		if i != idx && s.slots[i].zoomPaused {
			return true
		}
	}
	return false
}

func (s *m4State) slotMuted(idx int) bool {
	return s.globalMuted || int(s.activeSlot) != idx || s.slotShouldPauseBehindZoom(idx) || s.slots[idx].zoomPaused
}

func (s *m4State) slotAudible(idx int) bool {
	return int(s.activeSlot) == idx && !s.globalMuted && s.slotActivelyPlaying(idx)
}

func (s *m4State) applySplitAudioFocus() {
	for i := range 2 {
		if s.slots[i].state != m4SlotEmpty {
			s.slots[i].mutedHW = s.slotMuted(i)
		}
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

// reconcileSplitAudioOwner mirrors split_window.go:4426-4453.
func (s *m4State) reconcileSplitAudioOwner() {
	isLive := func(i int) bool {
		return s.slots[i].state == m4SlotLoading || s.slotActivelyPlaying(i)
	}
	if s.activeSlot < 0 || s.activeSlot >= 2 || !isLive(int(s.activeSlot)) {
		next := -1
		for i := range 2 {
			if isLive(i) {
				next = i
				break
			}
			if next < 0 && s.slots[i].state != m4SlotEmpty {
				next = i
			}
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
		}
	}
	if !s.shouldHoldMainPlayerMute() {
		s.restoreMainPlayerAudioAfterSplit()
	}
}

// reconcileSplitAudioOwnerAfterEnd mirrors split_window.go:4466-4489.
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

// applyDeferredSplitAudioHandoff mirrors split_window.go:4097-4132.
func (s *m4State) applyDeferredSplitAudioHandoff() bool {
	if !s.deferredAudioHandoff {
		return false
	}
	idx := int(s.deferredAudioHandoffIdx)
	if s.globalMuted || s.zoomBlocksDeferredAudioHandoff(idx) {
		return false
	}
	if idx < 0 || idx >= 2 || int(s.activeSlot) != idx {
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
	for i := range 2 {
		if i != idx && s.slots[i].state == m4SlotLoading {
			return false
		}
	}
	s.clearDeferredAudioHandoff()
	return false
}

// pauseSplitBackgroundSlots mirrors split_zoom.go:113-140.
func (s *m4State) pauseSplitBackgroundSlots(idx int) {
	for i := range 2 {
		if i == idx {
			continue
		}
		if s.slots[i].state == m4SlotEmpty || s.slots[i].zoomPaused || !s.slotActivelyPlaying(i) {
			continue
		}
		s.slots[i].zoomPaused = true
	}
	s.applySplitAudioFocus()
	if !s.shouldHoldMainPlayerMute() {
		s.restoreMainPlayerAudioAfterSplit()
	}
}

// resumeSplitZoomPausedSlot mirrors split_zoom.go:139-180.
func (s *m4State) resumeSplitZoomPausedSlot(i int) bool {
	if !s.slots[i].zoomPaused {
		return false
	}
	s.slots[i].zoomPaused = false
	if s.slots[i].state == m4SlotEmpty {
		return true
	}
	if s.slots[i].state == m4SlotEnded {
		if !s.slots[i].finite {
			// Live stream that ended while paused reconnects (startSlotPlayback)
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
	for i := range 2 {
		s.resumeSplitZoomPausedSlot(i)
	}
}

// focusSplitSlot mirrors split_window.go:3834-3865.
func (s *m4State) focusSplitSlot(idx int) {
	if s.slots[idx].state == m4SlotEmpty {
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

// enterSplitZoom mirrors split_zoom.go:35-68.
func (s *m4State) enterSplitZoom(idx int) {
	if s.slots[idx].state == m4SlotEmpty || int(s.zoomedSlot) == idx {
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
}

// exitSplitZoom mirrors split_zoom.go:96-109.
func (s *m4State) exitSplitZoom() {
	if s.zoomedSlot < 0 {
		return
	}
	s.zoomedSlot = -1
	s.resumeSplitZoomPausedSlots()
	s.applyDeferredSplitAudioHandoff()
	if !s.globalMuted && s.anySlotPlayingOrLoading() {
		s.muteMainPlayerForSplit()
	}
	s.applySplitAudioFocus()
}

// toggleSplitPauseOthersOnZoom mirrors split_zoom.go:202-221.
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
	s.applyDeferredSplitAudioHandoff()
	if !s.globalMuted && s.anySlotPlayingOrLoading() {
		s.muteMainPlayerForSplit()
	}
	s.applySplitAudioFocus()
}

// toggleSplitGlobalMute mirrors split_window.go:4061-4079.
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

// handleSplitAudioReadoutClick mirrors split_window.go:3893-3936.
func (s *m4State) handleSplitAudioReadoutClick() {
	if s.slots[0].state == m4SlotEmpty && s.slots[1].state == m4SlotEmpty {
		return
	}
	if s.globalMuted {
		s.globalMuted = false
		s.applyDeferredSplitAudioHandoff()
		target := int(s.activeSlot)
		if target < 0 || target >= 2 || s.slots[target].state == m4SlotEmpty {
			for i := range 2 {
				if s.slots[i].state != m4SlotEmpty {
					target = i
					break
				}
			}
		}
		if target >= 0 && target < 2 && s.slots[target].state != m4SlotEmpty {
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
	for step := 1; step <= 2; step++ {
		cand := (int(s.activeSlot) + step) % 2
		if s.slots[cand].state != m4SlotEmpty {
			s.focusSplitSlot(cand)
			return
		}
	}
}

// notifyMainPlayerUnmuted mirrors split_window.go:3994-4007.
func (s *m4State) notifyMainPlayerUnmuted() {
	s.mutedMainPlayerBySplit = false
	if s.anySlotAttached() || s.slots[0].state == m4SlotLoading || s.slots[1].state == m4SlotLoading {
		if !s.globalMuted {
			s.globalMuted = true
			s.applySplitAudioFocus()
		}
	}
}

// toggleSplitSlotAudio mirrors split_window.go:3853-3879.
func (s *m4State) toggleSplitSlotAudio(idx int) {
	if s.slots[idx].state == m4SlotEmpty {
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

// swapSplitSlotWithMain mirrors split_window.go:4371-4402.
func (s *m4State) swapSplitSlotWithMain(idx int) {
	if idx <= 0 || idx >= 2 {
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

	s.activeSlot = 0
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
		return
	}
	s.applySplitAudioFocus()
}

// closeSplitSlot mirrors split_window.go:4397-4422.
func (s *m4State) closeSplitSlot(idx int) {
	if s.slots[idx].state == m4SlotEmpty {
		return
	}
	if int(s.zoomedSlot) == idx {
		s.exitSplitZoom()
	}
	if s.deferredAudioHandoff && int(s.deferredAudioHandoffIdx) == idx {
		s.clearDeferredAudioHandoff()
	}
	s.slots[idx] = m4Slot{}
	if s.deferredAudioHandoff && (s.globalMuted || s.zoomBlocksDeferredAudioHandoff(int(s.deferredAudioHandoffIdx))) {
		if !s.shouldHoldMainPlayerMute() {
			s.restoreMainPlayerAudioAfterSplit()
		}
	} else {
		s.reconcileSplitAudioOwner()
	}
	s.applySplitAudioFocus()
}

func m4Step(s m4State, emit func(action string, next m4State)) {
	for i := range 2 {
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
	for i := range 2 {
		if s.slots[i].state != m4SlotEmpty {
			ns := s
			ns.focusSplitSlot(i)
			emit(fmt.Sprintf("FocusSlot(%d)", i), ns)
		}
	}
	for i := range 2 {
		if s.slots[i].state != m4SlotEmpty {
			ns := s
			ns.toggleSplitSlotAudio(i)
			emit(fmt.Sprintf("ToggleSlotAudio(%d)", i), ns)
		}
	}
	if s.slots[0].state != m4SlotEmpty || s.slots[1].state != m4SlotEmpty {
		ns := s
		ns.swapSplitSlotWithMain(1)
		emit("SwapSlotWithMain(1)", ns)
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
	// VOD EOF on active finite slot 0 (split_window.go:2880, 2896, 3693-3696)
	for i := range 2 {
		if s.slots[i].finite && s.slots[i].state == m4SlotPlaying && !s.slots[i].zoomPaused {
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
	// Live stream reaching EOF while zoomPaused (re-triggers reconnect on resume)
	for i := range 2 {
		if !s.slots[i].finite && s.slots[i].state == m4SlotPlaying && s.slots[i].zoomPaused {
			ns := s
			ns.slots[i].state = m4SlotEnded
			emit(fmt.Sprintf("LiveEOFWhileZoomPaused(%d)", i), ns)
		}
	}
	// Loading slot finishes startup (split_window.go:2756, 3321; split_zoom_test.go:279)
	for i := range 2 {
		if s.slots[i].state == m4SlotLoading {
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
	// Replay ended VOD slot
	for i := range 2 {
		if s.slots[i].finite && s.slots[i].state == m4SlotEnded {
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
	// Main player manual unmute by user
	if s.mainPlaying && s.mainMuted {
		ns := s
		ns.mainMuted = false
		ns.notifyMainPlayerUnmuted()
		emit("MainPlayerManualUnmute", ns)
	}
	// Close slot
	for i := range 2 {
		if s.slots[i].state != m4SlotEmpty {
			ns := s
			ns.closeSplitSlot(i)
			emit(fmt.Sprintf("CloseSlot(%d)", i), ns)
		}
	}
}

type m4Violations struct {
	i1 string
	i2 string
	i3 string
	i4 string
}

func m4CheckInvariants(s m4State) (v m4Violations) {
	audibleCount := 0
	hwAudibleCount := 0
	audibleIdx := -1
	for i := range 2 {
		if s.slotAudible(i) {
			audibleCount++
			audibleIdx = i
		}
		if s.slotActivelyPlaying(i) && !s.slots[i].mutedHW {
			hwAudibleCount++
		}
	}
	mainAudible := s.mainPlaying && !s.mainMuted

	// I1: No Double Audio (main + split)
	if mainAudible && (audibleCount > 0 || hwAudibleCount > 0) {
		v.i1 = fmt.Sprintf("I1 No Double Audio violated: mainAudible=true splitAudible=%d hwAudible=%d", audibleCount, hwAudibleCount)
	}
	// I2: At Most One Audible Split Slot (and HW mute matches logical mute)
	if audibleCount > 1 || hwAudibleCount > 1 {
		v.i2 = fmt.Sprintf("I2 At Most One Audible Split Slot violated: audible=%d hwAudible=%d", audibleCount, hwAudibleCount)
	}
	// I3: Main Player Unmute Recovery
	if !s.shouldHoldMainPlayerMute() && s.mutedMainPlayerBySplit {
		v.i3 = fmt.Sprintf("I3 Main Player Unmute Recovery violated: shouldHoldMainPlayerMute=false yet mutedMainPlayerBySplit=true (mainMuted=%t)", s.mainMuted)
	}
	// I4: Zoom/Audio Picture Alignment
	if s.zoomedSlot >= 0 && audibleIdx >= 0 && audibleIdx != int(s.zoomedSlot) {
		v.i4 = fmt.Sprintf("I4 Zoom/Audio Picture Alignment violated: zoomedSlot=%d yet hidden background slot %d is audible (activeSlot=%d, pauseOthersOnZoom=%t)",
			s.zoomedSlot, audibleIdx, s.activeSlot, s.pauseOthersOnZoom)
	}
	return v
}

func TestModel4_SplitZoomMuteEOFAudioFocus(t *testing.T) {
	init := m4State{
		mainPlaying:            true,
		mainMuted:              true,
		mutedMainPlayerBySplit: true,
		activeSlot:             0,
		zoomedSlot:             -1,
		slots: [2]m4Slot{
			{state: m4SlotPlaying, finite: true, mutedHW: false},  // Slot 0: finite VOD (focused)
			{state: m4SlotPlaying, finite: false, mutedHW: true},  // Slot 1: live sibling (muted)
		},
	}

	visited := map[m4State]int{init: 0}
	nodes := []m4TraceNode{{parent: -1, state: init}}
	transitions := 0

	var firstI3Trace, firstI4Trace, firstI4ToggleTrace string
	var firstI3Msg, firstI4Msg, firstI4ToggleMsg string

	for head := 0; head < len(nodes); head++ {
		cur := nodes[head].state
		v := m4CheckInvariants(cur)
		if v.i1 != "" {
			t.Fatalf("Model 4 hard invariant failed:\n  %s\nShortest trace:\n  %s", v.i1, m4FormatTrace(nodes, head))
		}
		if v.i2 != "" {
			t.Fatalf("Model 4 hard invariant failed:\n  %s\nShortest trace:\n  %s", v.i2, m4FormatTrace(nodes, head))
		}
		if v.i3 != "" && firstI3Msg == "" {
			firstI3Msg = v.i3
			firstI3Trace = m4FormatTrace(nodes, head)
		}
		if v.i4 != "" {
			if firstI4Msg == "" {
				firstI4Msg = v.i4
				firstI4Trace = m4FormatTrace(nodes, head)
			}
			if nodes[head].action == "TogglePauseOthersOnZoom" && firstI4ToggleMsg == "" {
				firstI4ToggleMsg = v.i4
				firstI4ToggleTrace = m4FormatTrace(nodes, head)
			}
		}

		m4Step(cur, func(action string, next m4State) {
			transitions++
			if action == "TogglePauseOthersOnZoom" && firstI4ToggleMsg == "" {
				nv := m4CheckInvariants(next)
				if nv.i4 != "" {
					firstI4ToggleMsg = nv.i4
					firstI4ToggleTrace = m4FormatTrace(nodes, head) + "\n  " + fmt.Sprintf("%s -> %+v", action, next)
				}
			}
			if _, seen := visited[next]; !seen {
				visited[next] = len(nodes)
				nodes = append(nodes, m4TraceNode{parent: head, action: action, state: next})
			}
		})
	}

	t.Logf("Model 4 (Split-Screen Zoom/Mute/EOF/Audio Focus, K=2): states=%d transitions=%d | PROVED I1(No-Double-Audio), I2(At-Most-One-Audible-Split-Slot)",
		len(nodes), transitions)

	if firstI3Msg != "" {
		t.Fatalf("Model 4 hard invariant failed [I3]: %s\n  Shortest trace:\n  %s", firstI3Msg, firstI3Trace)
	}
	t.Logf("PROVED I3(Main-Player-Unmute-Recovery) across all %d reachable states", len(nodes))
	verifyRealSplitZoomI3Fixed(t)
	if firstI4Msg != "" {
		t.Fatalf("Model 4 hard invariant failed [I4]: %s\n  Shortest trace:\n  %s", firstI4Msg, firstI4Trace)
	}
	if firstI4ToggleMsg != "" {
		t.Fatalf("Model 4 hard invariant failed [I4 toggle]: %s\n  Shortest trace:\n  %s", firstI4ToggleMsg, firstI4ToggleTrace)
	}
	t.Logf("PROVED I4(Zoom/Audio-Picture-Alignment) across all %d reachable states", len(nodes))
	verifyRealSplitZoomI4Fixed(t)
}

// verifyRealSplitZoomI4Fixed verifies that the formal counterexample in
// split_zoom.go:202-221 / split_window.go:reconcileSplitAudioOwner is fixed on
// the real production app + splitWindowState (zoomedSlot stays aligned with the
// newly audible slot 1 instead of staying on ended slot 0).
func verifyRealSplitZoomI4Fixed(t *testing.T) {
	t.Helper()
	a := splitNativeTestApp(t)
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
	// Step 1: pauseOthersOnZoom = true, EnterZoom(0)
	s.pauseOthersOnZoom = true
	a.enterSplitZoom(s, 0)
	fakes[1].emit(player.BackendSnapshot{State: "paused", PositionSec: 12})
	// Step 2: VOD EOF on zoomed slot 0
	fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120})
	// Step 3: TogglePauseOthersOnZoom (turn OFF background pause while zoomed on ended slot 0)
	a.toggleSplitPauseOthersOnZoom(s)

	if s.activeSlot != 1 || s.zoomedSlot != 1 || !splitSlotAudible(s, 1) || splitNativeFakeMuted(fakes[1]) {
		t.Fatalf("expected zoomed picture aligned with audible slot 1, got zoomedSlot=%d activeSlot=%d audible=%t muted=%t",
			s.zoomedSlot, s.activeSlot, splitSlotAudible(s, 1), splitNativeFakeMuted(fakes[1]))
	}

	// Also verify toggleSplitSlotAudio and swapSplitSlotWithMain while zoomed.
	a2 := splitNativeTestApp(t)
	var fakes2 []*fakeNativePlayerSurface
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		f := newFakeNativePlayerSurface("test-native")
		fakes2 = append(fakes2, f)
		return f, nil
	})
	cfg2 := a2.activeConfig()
	a2.assignSplitSlotChannel(0, cfg2.ID, splitNativeTestChannel("直播一号", 1))
	a2.assignSplitSlotChannel(1, cfg2.ID, splitNativeTestChannel("直播二号", 2))
	fakes2[0].emit(player.BackendSnapshot{State: "playing", PositionSec: 10})
	fakes2[1].emit(player.BackendSnapshot{State: "playing", PositionSec: 12})
	s2 := a2.splitState()
	a2.enterSplitZoom(s2, 0)
	a2.toggleSplitSlotAudio(1)
	if s2.activeSlot != 1 || s2.zoomedSlot != 1 || !splitSlotAudible(s2, 1) || splitNativeFakeMuted(fakes2[1]) {
		t.Fatalf("toggleSplitSlotAudio(1) while zoomed on 0: got zoomedSlot=%d activeSlot=%d audible=%t muted=%t",
			s2.zoomedSlot, s2.activeSlot, splitSlotAudible(s2, 1), splitNativeFakeMuted(fakes2[1]))
	}

	// Swapping slot 1 with main (slot 0) while zoomed keeps zoomedSlot == 0 == activeSlot.
	s2.pauseOthersOnZoom = true
	a2.enterSplitZoom(s2, 0)
	fakes2[1].emit(player.BackendSnapshot{State: "paused", PositionSec: 12})
	a2.swapSplitSlotWithMain(1)
	if s2.activeSlot != 0 || s2.zoomedSlot != 0 || s2.slots[0].zoomPaused || !splitSlotAudible(s2, 0) {
		t.Fatalf("swapSplitSlotWithMain(1) while zoomed: got zoomedSlot=%d activeSlot=%d zoomPaused=%t audible=%t",
			s2.zoomedSlot, s2.activeSlot, s2.slots[0].zoomPaused, splitSlotAudible(s2, 0))
	}

	// Swapping while globally muted preserves globalMuted AND aligns zoomedSlot == 0.
	s2.globalMuted = true
	a2.applySplitAudioFocus()
	a2.swapSplitSlotWithMain(1)
	if !s2.globalMuted || s2.activeSlot != 0 || s2.zoomedSlot != 0 {
		t.Fatalf("swapSplitSlotWithMain(1) while zoomed & muted: got globalMuted=%t zoomedSlot=%d activeSlot=%d",
			s2.globalMuted, s2.zoomedSlot, s2.activeSlot)
	}
}

// verifyRealSplitZoomI3Fixed verifies the formal counterexample discovered in
// split_zoom.go:pauseSplitBackgroundSlots is fixed on the real production code.
func verifyRealSplitZoomI3Fixed(t *testing.T) {
	t.Helper()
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
	a.muteMainPlayerForSplit()
	// Slot 0 finishes VOD -> activeSlot moves to 1, main stays muted by split.
	fakes[0].emit(player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120})
	// User turns on pauseOthersOnZoom and zooms finished VOD slot 0 -> slot 1 is zoomPaused!
	s.pauseOthersOnZoom = true
	a.enterSplitZoom(s, 0)
	fakes[1].emit(player.BackendSnapshot{State: "paused", PositionSec: 12})

	if a.splitShouldHoldMainPlayerMute(s) {
		t.Fatalf("expected splitShouldHoldMainPlayerMute=false when slot 0 ended and slot 1 zoomPaused")
	}
	if s.mutedMainPlayerBySplit || a.player.muted {
		t.Fatalf("main player stranded muted after pauseSplitBackgroundSlots: mutedMainPlayerBySplit=%t a.player.muted=%t",
			s.mutedMainPlayerBySplit, a.player.muted)
	}
}
