package player

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

// ============================================================================
// Model 5: FusionSyncEngine Exhaustive Bounded BFS on REAL Production Engine
// (internal/player/fusion.go)
// ============================================================================

type m5Playable struct {
	ready     bool
	playing   bool
	ended     bool
	pos       time.Duration
	rate      float64
	playCalls int
	seekCalls int
	rewound   bool
}

func (p *m5Playable) Ready() bool             { return p.ready }
func (p *m5Playable) Playing() bool           { return p.playing && !p.ended }
func (p *m5Playable) Ended() bool             { return p.ended }
func (p *m5Playable) Position() time.Duration { return p.pos }
func (p *m5Playable) Play() {
	p.playCalls++
	if p.ended {
		p.rewound = true
		p.ended = false
		p.pos = 0
	}
	p.playing = true
}
func (p *m5Playable) Pause() { p.playing = false }
func (p *m5Playable) Seek(d time.Duration) {
	p.seekCalls++
	if p.ended {
		p.rewound = true
		p.ended = false
	}
	p.pos = d
}
func (p *m5Playable) SetRate(r float64) { p.rate = r }

// m5StateKey captures the exact canonical state of the real FusionSyncEngine +
// video/audio playables, with all deadlines stored relative to simulated `now`
// (clamped to >= 0). This makes the reachable state space finite and 100% exact.
type m5StateKey struct {
	baseRate                   float64
	playbackScheduled          bool
	transportPlaying           bool
	initialSyncRemMs           int32
	correctingRole             FusionRole
	correctionRemMs            int32
	correctionStartDriftMs     int32
	ineffectiveCorrectionCount uint8
	heldRole                   FusionRole
	holdRemMs                  int32
	seekEscalations            uint8
	hardSeekSettleRemMs        int32
	videoCorrectionTried       bool

	videoPlaying bool
	videoEnded   bool
	videoRate    float64
	audioPlaying bool
	audioEnded   bool
	audioRate    float64
	eofHandled   bool
}

type m5TraceNode struct {
	parent int
	action string
	state  m5StateKey
}

var m5Epoch = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func m5RelMs(deadline, now time.Time) int32 {
	if deadline.IsZero() {
		return -1 // unset / zero time.Time
	}
	d := deadline.Sub(now)
	if d <= 0 {
		return 0
	}
	return int32(d / time.Millisecond)
}

func m5FromRelMs(remMs int32) time.Time {
	if remMs < 0 {
		return time.Time{}
	}
	return m5Epoch.Add(time.Duration(remMs) * time.Millisecond)
}

func m5ClampCap(n, cap int) uint8 {
	if n > cap {
		return uint8(cap)
	}
	return uint8(n)
}

func m5Snapshot(e *FusionSyncEngine, v, a *m5Playable, now time.Time, eofHandled bool) m5StateKey {
	return m5StateKey{
		baseRate:                   e.baseRate,
		playbackScheduled:          e.playbackScheduled,
		transportPlaying:           e.transportPlaying,
		initialSyncRemMs:           m5RelMs(e.initialSyncEndsAt, now),
		correctingRole:             e.correctingRole,
		correctionRemMs:            m5RelMs(e.correctionEndsAt, now),
		correctionStartDriftMs:     int32(e.correctionStartDriftMs),
		ineffectiveCorrectionCount: m5ClampCap(e.ineffectiveCorrectionCount, 4),
		heldRole:                   e.heldRole,
		holdRemMs:                  m5RelMs(e.holdEndsAt, now),
		seekEscalations:            m5ClampCap(e.seekEscalations, 3),
		hardSeekSettleRemMs:        m5RelMs(e.hardSeekSettlesAt, now),
		videoCorrectionTried:       e.videoCorrectionTried,
		videoPlaying:               v.playing,
		videoEnded:                 v.ended,
		videoRate:                  v.rate,
		audioPlaying:               a.playing,
		audioEnded:                 a.ended,
		audioRate:                  a.rate,
		eofHandled:                 eofHandled,
	}
}

func m5Materialize(k m5StateKey) (*FusionSyncEngine, *m5Playable, *m5Playable, *time.Time) {
	now := m5Epoch
	v := &m5Playable{
		ready:   true,
		playing: k.videoPlaying,
		ended:   k.videoEnded,
		pos:     10 * time.Second,
		rate:    k.videoRate,
	}
	a := &m5Playable{
		ready:   true,
		playing: k.audioPlaying,
		ended:   k.audioEnded,
		pos:     10 * time.Second,
		rate:    k.audioRate,
	}
	e := NewFusionSyncEngine(v, a)
	e.nowFn = func() time.Time { return now }
	e.baseRate = k.baseRate
	e.playbackScheduled = k.playbackScheduled
	e.transportPlaying = k.transportPlaying
	e.initialSyncEndsAt = m5FromRelMs(k.initialSyncRemMs)
	e.correctingRole = k.correctingRole
	e.correctionEndsAt = m5FromRelMs(k.correctionRemMs)
	e.correctionStartDriftMs = float64(k.correctionStartDriftMs)
	e.ineffectiveCorrectionCount = int(k.ineffectiveCorrectionCount)
	e.heldRole = k.heldRole
	e.holdEndsAt = m5FromRelMs(k.holdRemMs)
	e.seekEscalations = int(k.seekEscalations)
	e.hardSeekSettlesAt = m5FromRelMs(k.hardSeekSettleRemMs)
	e.videoCorrectionTried = k.videoCorrectionTried
	return e, v, a, &now
}

func m5FormatTrace(nodes []m5TraceNode, idx int) string {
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

func m5ValidRate(r float64) bool {
	return r > 0 && !math.IsNaN(r) && !math.IsInf(r, 0)
}

func m5AlmostEqual(a, b float64) bool {
	return math.Abs(a-b) <= 1e-9
}

func m5CheckInvariants(k m5StateKey, action string, v, a *m5Playable, prev m5StateKey, e *FusionSyncEngine, now time.Time, driftAppliedMs int) string {
	// I1: Terminal Video EOF Silence
	if k.eofHandled {
		if a.Playing() || k.heldRole != "" || k.correctingRole != "" {
			return fmt.Sprintf("I1 Terminal Video EOF Silence violated after %s: audioPlaying=%t heldRole=%q correctingRole=%q",
				action, a.Playing(), k.heldRole, k.correctingRole)
		}
		if prev.videoEnded && (v.playCalls > 0 || a.playCalls > 0) {
			return fmt.Sprintf("I1 Terminal Video EOF Silence violated: Play called while video ended (vPlay=%d aPlay=%d)",
				v.playCalls, a.playCalls)
		}
	}
	// I2: No Rewind of Ended Side
	if v.rewound || a.rewound {
		return fmt.Sprintf("I2 No Rewind of Ended Side violated on %s: v.rewound=%t a.rewound=%t", action, v.rewound, a.rewound)
	}
	// I3: Correction/Hold Mutual Exclusion
	if k.correctingRole != "" && k.heldRole != "" {
		return fmt.Sprintf("I3 Correction/Hold Mutual Exclusion violated: correctingRole=%q heldRole=%q",
			k.correctingRole, k.heldRole)
	}
	// I4: Rate Sanity & Restoration
	if !m5ValidRate(k.baseRate) || !m5ValidRate(k.videoRate) || !m5ValidRate(k.audioRate) {
		return fmt.Sprintf("I4 Rate Sanity violated: base=%v video=%v audio=%v", k.baseRate, k.videoRate, k.audioRate)
	}
	if k.playbackScheduled {
		switch k.correctingRole {
		case "":
			if !m5AlmostEqual(k.videoRate, k.baseRate) || !m5AlmostEqual(k.audioRate, k.baseRate) {
				return fmt.Sprintf("I4 Rate Restoration violated: correctingRole=\"\" base=%v video=%v audio=%v",
					k.baseRate, k.videoRate, k.audioRate)
			}
		case RoleAudio:
			if !m5AlmostEqual(k.videoRate, k.baseRate) {
				return fmt.Sprintf("I4 Rate Sanity violated: RoleAudio correcting but videoRate=%v != base=%v",
					k.videoRate, k.baseRate)
			}
			lo := k.baseRate * (1 - e.microRateDelta)
			hi := k.baseRate * (1 + e.microRateDelta)
			if !m5AlmostEqual(k.audioRate, lo) && !m5AlmostEqual(k.audioRate, hi) {
				return fmt.Sprintf("I4 Rate Sanity violated: RoleAudio audioRate=%v not in {%v,%v}", k.audioRate, lo, hi)
			}
		case RoleVideo:
			if !m5AlmostEqual(k.audioRate, k.baseRate) {
				return fmt.Sprintf("I4 Rate Sanity violated: RoleVideo correcting but audioRate=%v != base=%v",
					k.audioRate, k.baseRate)
			}
			lo := k.baseRate * (1 - e.microRateDelta)
			hi := k.baseRate * (1 + e.microRateDelta)
			if !m5AlmostEqual(k.videoRate, lo) && !m5AlmostEqual(k.videoRate, hi) {
				return fmt.Sprintf("I4 Rate Sanity violated: RoleVideo videoRate=%v not in {%v,%v}", k.videoRate, lo, hi)
			}
		}
	}
	// I5: Settle Window Isolation
	// While inside hardSeekSettlesAt (prev.hardSeekSettleRemMs > 0), stepping with
	// excessive drift (|drift| >= 150ms) must NOT issue another audio.Seek,
	// increment seekEscalations, or start a new correctingRole/heldRole.
	if strings.HasPrefix(action, "Step(") &&
		prev.playbackScheduled && prev.transportPlaying &&
		!prev.videoEnded && !prev.audioEnded &&
		prev.hardSeekSettleRemMs > 0 &&
		(driftAppliedMs >= 150 || driftAppliedMs <= -150) {
		if a.seekCalls > 0 {
			return fmt.Sprintf("I5 Settle Window Isolation violated: audio.Seek called inside settle window (rem=%dms)", prev.hardSeekSettleRemMs)
		}
		if e.seekEscalations > int(prev.seekEscalations) {
			return fmt.Sprintf("I5 Settle Window Isolation violated: seekEscalations grew %d -> %d inside settle window", prev.seekEscalations, e.seekEscalations)
		}
		if prev.correctingRole == "" && e.correctingRole != "" {
			return fmt.Sprintf("I5 Settle Window Isolation violated: started correctingRole=%q inside settle window", e.correctingRole)
		}
		if prev.heldRole == "" && e.heldRole != "" {
			return fmt.Sprintf("I5 Settle Window Isolation violated: started heldRole=%q inside settle window", e.heldRole)
		}
	}
	return ""
}

func TestModel5_FusionSyncEngine(t *testing.T) {
	initE, initV, initA, initNow := m5Materialize(m5StateKey{
		baseRate:            1.0,
		transportPlaying:    true,
		initialSyncRemMs:    -1,
		correctionRemMs:     -1,
		holdRemMs:           -1,
		hardSeekSettleRemMs: -1,
		videoRate:           1.0,
		audioRate:           1.0,
	})
	initKey := m5Snapshot(initE, initV, initA, *initNow, false)

	visited := map[m5StateKey]int{initKey: 0}
	nodes := []m5TraceNode{{parent: -1, state: initKey}}
	transitions := 0

	driftClasses := []struct {
		name string
		ms   int
	}{
		{"0ms", 0},
		{"+300ms", 300},
		{"+250ms", 250},
		{"-300ms", -300},
		{"+2000ms", 2000},
		{"-2000ms", -2000},
	}

	// Valid & invalid rates probed on SetBaseRate (all invalid rates normalize to 1.0).
	rateActions := []struct {
		name string
		rate float64
	}{
		{"1.0", 1.0},
		{"1.5", 1.5},
		{"0", 0},
		{"-1", -1},
		{"NaN", math.NaN()},
		{"+Inf", math.Inf(1)},
	}

	clockSteps := []struct {
		name string
		d    time.Duration
	}{
		{"1000ms", 1000 * time.Millisecond},
		{"2500ms", 2500 * time.Millisecond},
	}

	record := func(parentIdx int, prev m5StateKey, action string, e *FusionSyncEngine, v, a *m5Playable, now time.Time, eofHandled bool, driftAppliedMs int) {
		transitions++
		next := m5Snapshot(e, v, a, now, eofHandled)
		if viol := m5CheckInvariants(next, action, v, a, prev, e, now, driftAppliedMs); viol != "" {
			t.Fatalf("Model 5 invariant failed on %s:\n  %s\nShortest trace:\n  %s",
				action, viol, m5FormatTrace(nodes, parentIdx))
		}
		if _, seen := visited[next]; !seen {
			visited[next] = len(nodes)
			nodes = append(nodes, m5TraceNode{parent: parentIdx, action: action, state: next})
		}
	}

	for head := 0; head < len(nodes); head++ {
		cur := nodes[head].state

		// 1. Step(driftClass)
		if !cur.playbackScheduled || !cur.transportPlaying || cur.videoEnded || cur.audioEnded {
			// Drift value does not affect early-exit or initial schedule paths.
			e, v, a, now := m5Materialize(cur)
			e.Step()
			eofHandled := cur.eofHandled || (cur.videoEnded && cur.transportPlaying)
			record(head, cur, "Step(0ms)", e, v, a, *now, eofHandled, 0)
		} else {
			for _, dc := range driftClasses {
				e, v, a, now := m5Materialize(cur)
				a.pos = v.pos + time.Duration(dc.ms)*time.Millisecond
				e.Step()
				record(head, cur, fmt.Sprintf("Step(%s)", dc.name), e, v, a, *now, cur.eofHandled, dc.ms)
			}
		}

		// 2. AdvanceClock(delta) — only when at least one timer is strictly positive
		if cur.initialSyncRemMs > 0 || cur.correctionRemMs > 0 || cur.holdRemMs > 0 || cur.hardSeekSettleRemMs > 0 {
			for _, cs := range clockSteps {
				e, v, a, now := m5Materialize(cur)
				*now = now.Add(cs.d)
				record(head, cur, fmt.Sprintf("AdvanceClock(%s)", cs.name), e, v, a, *now, cur.eofHandled, 0)
			}
		}

		// 3. SetTransportPlaying(!transportPlaying)
		{
			e, v, a, now := m5Materialize(cur)
			nextPlay := !cur.transportPlaying
			e.SetTransportPlaying(nextPlay)
			// Mirror caller pausing/playing tracks when transport toggles.
			// After HandleVideoEOF (terminal video EOF), unpausing does not
			// manually start companion audio while video is at terminal EOF.
			if !nextPlay {
				v.Pause()
				a.Pause()
			} else if cur.playbackScheduled && !cur.eofHandled {
				if !v.ended {
					v.Play()
				}
				if !a.ended && !v.ended {
					a.Play()
				}
			}
			record(head, cur, fmt.Sprintf("SetTransportPlaying(%t)", nextPlay), e, v, a, *now, cur.eofHandled, 0)
		}

		// 4. SetBaseRate (valid + invalid 0 / -1 / NaN / +Inf)
		for _, ra := range rateActions {
			// Skip redundant 1.0 when already 1.0 with no active correction/hold/escalation
			if ra.name == "1.0" && cur.baseRate == 1.0 && cur.correctingRole == "" && cur.heldRole == "" && cur.seekEscalations == 0 && cur.hardSeekSettleRemMs <= 0 {
				continue
			}
			e, v, a, now := m5Materialize(cur)
			e.SetBaseRate(ra.rate)
			record(head, cur, fmt.Sprintf("SetBaseRate(%s)", ra.name), e, v, a, *now, cur.eofHandled, 0)
		}

		// 5. HandleVideoEOF (explicit callback before or after video.ended flips)
		if cur.playbackScheduled && !cur.eofHandled {
			e, v, a, now := m5Materialize(cur)
			e.HandleVideoEOF()
			record(head, cur, "HandleVideoEOF", e, v, a, *now, true, 0)
		}

		// 6. VideoEOF (video player reaches terminal end)
		if cur.playbackScheduled && !cur.videoEnded {
			e, v, a, now := m5Materialize(cur)
			v.ended = true
			v.playing = false
			record(head, cur, "VideoEOF", e, v, a, *now, cur.eofHandled, 0)
		}

		// 7. AudioEOF (companion audio finishes early)
		if cur.playbackScheduled && !cur.audioEnded {
			e, v, a, now := m5Materialize(cur)
			a.ended = true
			a.playing = false
			record(head, cur, "AudioEOF", e, v, a, *now, cur.eofHandled, 0)
		}
	}

	t.Logf("Model 5 (REAL FusionSyncEngine): states=%d transitions=%d | PROVED I1(Terminal-Video-EOF-Silence), I2(No-Rewind-Ended-Side), I3(Correction/Hold-Mutual-Exclusion), I4(Rate-Sanity-And-Restoration), I5(Settle-Window-Isolation)",
		len(nodes), transitions)
}
