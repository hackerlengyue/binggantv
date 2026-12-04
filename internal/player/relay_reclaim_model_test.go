package player

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ============================================================================
// Model 1: startupHLSReclaim Coordinator (internal/player/relay_reclaim.go:1007-1136)
// ============================================================================

type m1CallerState uint8

const (
	m1CallerIdle m1CallerState = iota
	m1CallerAttached
	m1CallerWaitingCurRun // detached last relay; blocked on <-waitCh where waitCh == runDone (still open)
	m1CallerReadyResume   // waitCh was closed by WorkerFinish; DetachResume can now return
)

type m1ChanState uint8

const (
	m1ChanNil m1ChanState = iota
	m1ChanOpen
	m1ChanClosed
)

type m1State struct {
	activeRelays        uint8
	done                bool
	cleanFinishObserved bool
	inFlight            bool
	stopping            bool
	ctxCanceled         bool
	workerCount         uint8
	runDone             m1ChanState
	nextRunDone         m1ChanState
	callers             [3]m1CallerState
}

type m1TraceNode struct {
	parent int
	action string
	state  m1State
}

func m1FormatTrace(nodes []m1TraceNode, idx int) string {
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

// m1Step models every atomic transition of startupHLSReclaim line-for-line
// against internal/player/relay_reclaim.go:1032-1136.
func m1Step(s m1State, emit func(action string, next m1State, violation string)) {
	// 1. Caller Attach (attachStartupReclaimFFmpegHLSDirs lines 1078-1102)
	for i := range 3 {
		if s.callers[i] != m1CallerIdle {
			continue
		}
		ns := s
		ns.callers[i] = m1CallerAttached
		ns.activeRelays++
		if !ns.done {
			switch {
			case !ns.inFlight:
				// launchStartupReclaimRunLocked (lines 1032-1038)
				ns.inFlight = true
				ns.stopping = false
				ns.ctxCanceled = false
				ns.runDone = m1ChanOpen
				ns.workerCount++
			case ns.stopping:
				if ns.nextRunDone == m1ChanNil {
					ns.nextRunDone = m1ChanOpen
				}
			default:
				// attaches to existing ns.runDone
			}
		}
		emit(fmt.Sprintf("Attach(%d)", i), ns, "")
	}

	// 2. Caller DetachStart (attachStartupReclaimFFmpegHLSDirs lines 1106-1129)
	for i := range 3 {
		if s.callers[i] != m1CallerAttached {
			continue
		}
		ns := s
		var viol string
		if ns.activeRelays > 0 {
			ns.activeRelays--
		}
		if ns.activeRelays > 0 {
			ns.callers[i] = m1CallerIdle
			emit(fmt.Sprintf("DetachStart(%d,nonLast)", i), ns, "")
			continue
		}
		// activeRelays dropped to 0
		if ns.nextRunDone != m1ChanNil {
			if ns.nextRunDone != m1ChanOpen {
				viol = "I2 No Double-Close violated: DetachStart closed non-open nextRunDone"
			}
			ns.nextRunDone = m1ChanNil
		}
		waits := false
		if ns.inFlight {
			ns.stopping = true
			ns.ctxCanceled = true
			if ns.runDone != m1ChanNil {
				waits = true
			}
		}
		if waits {
			if ns.runDone == m1ChanClosed {
				ns.callers[i] = m1CallerReadyResume
			} else {
				ns.callers[i] = m1CallerWaitingCurRun
			}
		} else {
			ns.callers[i] = m1CallerIdle
		}
		emit(fmt.Sprintf("DetachStart(%d,last)", i), ns, viol)
	}

	// 3. Caller DetachResume (line 1131: <-waitCh completes after channel closed)
	for i := range 3 {
		if s.callers[i] != m1CallerReadyResume {
			continue
		}
		ns := s
		ns.callers[i] = m1CallerIdle
		emit(fmt.Sprintf("DetachResume(%d)", i), ns, "")
	}

	// 4. WorkerFinish(completed=true/false) (launchStartupReclaimRunLocked lines 1041-1069)
	if s.workerCount > 0 {
		for _, completed := range []bool{false, true} {
			ns := s
			var viol string
			ns.workerCount--
			finishedCleanly := completed && !ns.ctxCanceled && !ns.stopping
			if finishedCleanly {
				ns.done = true
				ns.cleanFinishObserved = true
			}
			// close(myDone) (line 1048)
			if ns.runDone != m1ChanOpen {
				viol = fmt.Sprintf("I2 No Double-Close violated: WorkerFinish(%t) closed runDone in state %d", completed, ns.runDone)
			}
			ns.runDone = m1ChanClosed
			for c := range 3 {
				if ns.callers[c] == m1CallerWaitingCurRun {
					ns.callers[c] = m1CallerReadyResume
				}
			}

			// Check nextRunDone handoff (lines 1050-1063)
			if ns.nextRunDone != m1ChanNil {
				nextState := ns.nextRunDone
				ns.nextRunDone = m1ChanNil
				if !ns.done && ns.activeRelays > 0 {
					// launchStartupReclaimRunLocked(nextDone, ...)
					ns.inFlight = true
					ns.stopping = false
					ns.ctxCanceled = false
					ns.runDone = nextState
					ns.workerCount++
					emit(fmt.Sprintf("WorkerFinish(completed=%t,handoff)", completed), ns, viol)
					continue
				}
				// close(nextDone) (line 1062)
				if nextState != m1ChanOpen && viol == "" {
					viol = fmt.Sprintf("I2 No Double-Close violated: WorkerFinish(%t) closed nextRunDone in state %d", completed, nextState)
				}
			}

			// Lines 1065-1068
			ns.inFlight = false
			ns.stopping = false
			ns.ctxCanceled = false
			ns.runDone = m1ChanNil
			emit(fmt.Sprintf("WorkerFinish(completed=%t)", completed), ns, viol)
		}
	}
}

func m1CheckStateInvariants(s m1State) string {
	// I1: Single-Flight
	if s.workerCount > 1 {
		return fmt.Sprintf("I1 Single-Flight violated: workerCount=%d", s.workerCount)
	}
	if s.inFlight != (s.workerCount == 1) {
		return fmt.Sprintf("I1 Single-Flight violated: inFlight=%t != (workerCount==1, %d)", s.inFlight, s.workerCount)
	}
	// I4: Clean-Done Soundness
	if s.done != s.cleanFinishObserved {
		return fmt.Sprintf("I4 Clean-Done Soundness violated: done=%t cleanFinishObserved=%t", s.done, s.cleanFinishObserved)
	}
	if s.done && s.workerCount > 0 {
		return fmt.Sprintf("I4 Clean-Done Soundness violated: done=true yet workerCount=%d", s.workerCount)
	}
	// I5: No Orphaned Run when activeRelays == 0
	if s.activeRelays == 0 {
		if s.nextRunDone != m1ChanNil {
			return "I5 No Orphaned Run violated: activeRelays==0 yet nextRunDone!=nil"
		}
		if s.inFlight && (!s.stopping || !s.ctxCanceled) {
			return fmt.Sprintf("I5 No Orphaned Run violated: activeRelays==0 inFlight=true stopping=%t ctxCanceled=%t", s.stopping, s.ctxCanceled)
		}
	}
	// Waiting caller liveness precondition
	for i, c := range s.callers {
		if c == m1CallerWaitingCurRun && (s.workerCount == 0 || s.runDone != m1ChanOpen) {
			return fmt.Sprintf("I3 Deadlock violated: caller %d waiting on curRun with workerCount=%d runDone=%d", i, s.workerCount, s.runDone)
		}
	}
	return ""
}

func TestModel1_StartupHLSReclaimCoordinator(t *testing.T) {
	init := m1State{}
	visited := map[m1State]int{init: 0}
	nodes := []m1TraceNode{{parent: -1, state: init}}

	// Track reverse edges for shutdown-only actions (DetachStart, DetachResume, WorkerFinish)
	// to prove global I3 Deadlock/Termination Freedom from EVERY reachable state.
	var drainRevEdges [][]int
	drainRevEdges = append(drainRevEdges, nil)
	transitions := 0

	for head := 0; head < len(nodes); head++ {
		cur := nodes[head].state
		if viol := m1CheckStateInvariants(cur); viol != "" {
			t.Fatalf("Model 1 invariant failed:\n  %s\nShortest trace:\n  %s", viol, m1FormatTrace(nodes, head))
		}
		m1Step(cur, func(action string, next m1State, transViol string) {
			transitions++
			if transViol != "" {
				t.Fatalf("Model 1 transition invariant failed on %s:\n  %s\nShortest trace:\n  %s",
					action, transViol, m1FormatTrace(nodes, head))
			}
			nextIdx, seen := visited[next]
			if !seen {
				nextIdx = len(nodes)
				visited[next] = nextIdx
				nodes = append(nodes, m1TraceNode{parent: head, action: action, state: next})
				drainRevEdges = append(drainRevEdges, nil)
			}
			if !strings.HasPrefix(action, "Attach(") {
				drainRevEdges[nextIdx] = append(drainRevEdges[nextIdx], head)
			}
		})
	}

	// Prove I3 Deadlock/Termination Freedom via backward BFS from all quiescent states:
	// every reachable state MUST be able to drain to quiescence (activeRelays==0,
	// workerCount==0, inFlight==false, nextRunDone==nil, all callers idle) using
	// ONLY DetachStart/DetachResume/WorkerFinish.
	canDrain := make([]bool, len(nodes))
	var queue []int
	for idx, n := range nodes {
		s := n.state
		if s.activeRelays == 0 && s.workerCount == 0 && !s.inFlight && s.nextRunDone == m1ChanNil &&
			s.callers == [3]m1CallerState{m1CallerIdle, m1CallerIdle, m1CallerIdle} {
			canDrain[idx] = true
			queue = append(queue, idx)
		}
	}
	for head := 0; head < len(queue); head++ {
		dst := queue[head]
		for _, src := range drainRevEdges[dst] {
			if !canDrain[src] {
				canDrain[src] = true
				queue = append(queue, src)
			}
		}
	}
	for idx, ok := range canDrain {
		if !ok {
			t.Fatalf("I3 Deadlock/Termination Freedom violated: state cannot drain to quiescence:\n  %s",
				m1FormatTrace(nodes, idx))
		}
	}

	t.Logf("Model 1 (startupHLSReclaim Coordinator): states=%d transitions=%d | PROVED I1(Single-Flight), I2(No-Double-Close), I3(Deadlock/Termination-Freedom), I4(Clean-Done-Soundness), I5(No-Orphaned-Run)",
		len(nodes), transitions)
}

// ============================================================================
// Model 2: hlsLockState Crash-Recovery Protocol (internal/player/relay_reclaim.go)
// ============================================================================

type m2LockFormat uint8

const (
	m2LockAbsent m2LockFormat = iota
	m2LockEmpty               // 0-byte lock created at Create1
	m2LockV3TornOnly          // first v3 append torn before newline (no prior valid record)
	m2LockV3Stage             // v3(nonce, stageTok)
	m2LockV3StageTorn         // v3(nonce, stageTok) + torn v3 trailing line
	m2LockV3DirID             // v3(nonce, stageTok, dirID=own)
	m2LockV3DirIDTorn         // v3(nonce, stageTok, dirID=own) + torn v3 trailing line
	m2LockV3Finalizing        // v3(nonce, stageTok, dirID=own, finalizing=own)
	m2LockV3FinalizingTorn    // v3(nonce, stageTok, dirID=own, finalizing=own) + torn v3 trailing line
	m2LockV1                  // legacy v1 single-line nonce
	m2LockV1Torn              // legacy v1 + torn v3 append
	m2LockV2                  // legacy v2 multi-line (legacyDirID=true)
	m2LockV2Torn              // legacy v2 + torn v3 append
)

type m2MarkerState uint8

const (
	m2MarkerAbsent m2MarkerState = iota
	m2MarkerOwnNonce
	m2MarkerForeign // foreign file or wrong nonce / symlink
)

type m2DirState uint8

const (
	m2DirAbsent m2DirState = iota
	m2DirOwnEmpty
	m2DirOwnMarkedOnly     // contains only .kankan-hls.id == ownNonce
	m2DirOwnMarkedWithHLS  // contains .kankan-hls.id == ownNonce + flat HLS file
	m2DirOwnMarkedWithEvil // contains .kankan-hls.id == ownNonce + foreign non-HLS child
	m2DirForeignEmpty      // foreign dirID (not own), no own marker
	m2DirForeignNonEmpty   // foreign dirID, foreign child
)

type m2Phase uint8

const (
	m2PhaseCreate0 m2Phase = iota // clean namespace
	m2PhaseCreate1                // lock file created (0-byte)
	m2PhaseCreate2                // v3(nonce, stageTok) appended (clean or torn)
	m2PhaseCreate3                // .marker-<stageTok> created
	m2PhaseCreate4                // .stage-<stageTok> created (empty)
	m2PhaseCreate5                // dir_id appended (if hasPersistentGen)
	m2PhaseCreate6                // .marker moved into .stage/.kankan-hls.id
	m2PhaseCreate7                // .stage published to dirName (may accumulate HLS files)
	m2PhaseCrashed                // crashed / idle, ready for Reclaim or foreign swap
	// In-progress Reclaim crashable sub-steps (removeLockedNamespaceSessionDir + drainAndRemovePinnedDir)
	m2PhaseRecStageDrainedHLS  // inside R1 (.stage): non-marker HLS removed, before finalizing/unlink-marker
	m2PhaseRecStageFinalizing  // inside R1 (.stage): finalizing appended (if hasGen), before unlink-marker
	m2PhaseRecStageUnlinkedID  // inside R1 (.stage): .kankan-hls.id unlinked, before DeleteSelf
	m2PhaseRecStageDeleted     // after R1 (.stage deleted), before R2 (.marker deleted)
	m2PhaseRecMarkerDeleted    // after R2 (.marker deleted), before R3 (.cleanup)
	m2PhaseRecCleanDrainedHLS  // inside R3/R6 (.cleanup): non-marker HLS removed, before finalizing/unlink-marker
	m2PhaseRecCleanFinalizing  // inside R3/R6 (.cleanup): finalizing appended (if hasGen), before unlink-marker
	m2PhaseRecCleanUnlinkedID  // inside R3/R6 (.cleanup): .kankan-hls.id unlinked, before DeleteSelf
	m2PhaseRecDirRenamed       // after R5 (dirName renamed -> .cleanup), before R6 drain
	m2PhaseRecAllGoneBeforeLck // after R1-R6 all gone, before R7 releaseAndRemoveLockFile
)

type m2State struct {
	hasPersistentGen bool
	phase            m2Phase
	lock             m2LockFormat
	marker           m2MarkerState
	stage            m2DirState
	dir              m2DirState
	cleanup          m2DirState
	foreignInjected  bool
}

type m2ParsedLock struct {
	valid       bool
	legacyDirID bool
	hasStageTok bool
	hasDirID    bool
	hasFinaliz  bool
}

// m2ParseLock mirrors readLockState (relay_reclaim.go:490-613) exactly.
func m2ParseLock(f m2LockFormat) m2ParsedLock {
	switch f {
	case m2LockV3Stage, m2LockV3StageTorn:
		return m2ParsedLock{valid: true, hasStageTok: true}
	case m2LockV3DirID, m2LockV3DirIDTorn:
		return m2ParsedLock{valid: true, hasStageTok: true, hasDirID: true}
	case m2LockV3Finalizing, m2LockV3FinalizingTorn:
		return m2ParsedLock{valid: true, hasStageTok: true, hasDirID: true, hasFinaliz: true}
	case m2LockV1, m2LockV1Torn:
		return m2ParsedLock{valid: true}
	case m2LockV2, m2LockV2Torn:
		return m2ParsedLock{valid: true, legacyDirID: true, hasDirID: true}
	default:
		// m2LockAbsent, m2LockEmpty, m2LockV3TornOnly
		return m2ParsedLock{}
	}
}

func m2DirIsForeign(d m2DirState) bool {
	return d == m2DirForeignEmpty || d == m2DirForeignNonEmpty
}

func m2DirHasOwnMarker(d m2DirState) bool {
	return d == m2DirOwnMarkedOnly || d == m2DirOwnMarkedWithHLS || d == m2DirOwnMarkedWithEvil
}

func m2DirHasForeignChild(d m2DirState) bool {
	return d == m2DirOwnMarkedWithEvil || d == m2DirForeignNonEmpty
}

func m2DirMatchesRecordedID(d m2DirState, st m2ParsedLock, hasGen bool, markerVerified bool) bool {
	if !st.hasDirID {
		return true
	}
	if m2DirIsForeign(d) || d == m2DirAbsent {
		return false
	}
	if !st.legacyDirID && hasGen {
		return true
	}
	if markerVerified {
		// Own dir always matches its own dirID or legacy unix:<dev>:<ino> ID.
		return true
	}
	return false
}

// m2CanAuthorizePinnedDir mirrors drainAndRemovePinnedDir (lines 1949-1982).
func m2CanAuthorizePinnedDir(d m2DirState, st m2ParsedLock, hasGen bool, isStage bool, markerVerifiedForStage bool) (ok bool, alreadyFinalizedEmpty bool) {
	if d == m2DirAbsent {
		return true, true
	}
	nonceMatch := m2DirHasOwnMarker(d)
	if nonceMatch {
		if !m2DirMatchesRecordedID(d, st, hasGen, true) {
			return false, false
		}
		return true, false
	}
	isOwn := d == m2DirOwnEmpty
	genOK := !st.legacyDirID && hasGen && isOwn
	idAuthorized := (genOK && st.hasFinaliz) ||
		(isStage && genOK && st.hasDirID) ||
		(isStage && !st.hasDirID && markerVerifiedForStage)
	if !idAuthorized {
		return false, false
	}
	isEmpty := d == m2DirOwnEmpty || d == m2DirForeignEmpty
	if !isEmpty {
		return false, false
	}
	return true, true
}

func m2AnyArtifactExists(s m2State) bool {
	return s.marker != m2MarkerAbsent || s.stage != m2DirAbsent || s.dir != m2DirAbsent || s.cleanup != m2DirAbsent
}

func m2AnyOwnArtifactExists(s m2State) bool {
	return s.marker == m2MarkerOwnNonce ||
		(s.stage != m2DirAbsent && !m2DirIsForeign(s.stage)) ||
		(s.dir != m2DirAbsent && !m2DirIsForeign(s.dir)) ||
		(s.cleanup != m2DirAbsent && !m2DirIsForeign(s.cleanup))
}

func m2AppendFinalizing(cur m2LockFormat, torn bool) m2LockFormat {
	if torn {
		// Appending a torn finalizing line leaves the previous valid record intact!
		switch cur {
		case m2LockV3Stage, m2LockV3StageTorn:
			return m2LockV3StageTorn
		case m2LockV3DirID, m2LockV3DirIDTorn:
			return m2LockV3DirIDTorn
		case m2LockV3Finalizing, m2LockV3FinalizingTorn:
			return m2LockV3FinalizingTorn
		case m2LockV1, m2LockV1Torn:
			return m2LockV1Torn
		case m2LockV2, m2LockV2Torn:
			return m2LockV2Torn
		default:
			return cur
		}
	}
	return m2LockV3Finalizing
}

// m2CheckTransitionInvariants checks I1 (Zero Foreign Deletion), I2 (Lock-Last
// Retention), and I3 (Stage-Before-Marker Ordering) on every single transition.
func m2CheckTransitionInvariants(prev, next m2State) string {
	// I1: Zero Foreign Deletion
	if prev.marker == m2MarkerForeign && next.marker != m2MarkerForeign {
		return "I1 Zero Foreign Deletion violated: foreign .marker-* deleted"
	}
	if m2DirIsForeign(prev.stage) && next.stage != prev.stage {
		return "I1 Zero Foreign Deletion violated: foreign .stage-* deleted"
	}
	if m2DirIsForeign(prev.dir) && next.dir != prev.dir {
		return "I1 Zero Foreign Deletion violated: foreign dirName deleted"
	}
	if m2DirIsForeign(prev.cleanup) && next.cleanup != prev.cleanup {
		return "I1 Zero Foreign Deletion violated: foreign .cleanup-* deleted"
	}
	if prev.stage == m2DirOwnMarkedWithEvil && next.stage != prev.stage {
		return "I1 Zero Foreign Deletion violated: dir with foreign child in .stage-* modified/deleted"
	}
	if prev.dir == m2DirOwnMarkedWithEvil && next.dir != prev.dir && next.cleanup != m2DirOwnMarkedWithEvil {
		return "I1 Zero Foreign Deletion violated: dir with foreign child in dirName drained/deleted"
	}
	if prev.cleanup == m2DirOwnMarkedWithEvil && next.cleanup != prev.cleanup {
		return "I1 Zero Foreign Deletion violated: dir with foreign child in .cleanup-* modified/deleted"
	}

	// I2: Lock-Last Retention — lock must NEVER be removed while any artifact exists
	if prev.lock != m2LockAbsent && next.lock == m2LockAbsent && m2AnyArtifactExists(next) {
		return fmt.Sprintf("I2 Lock-Last Retention violated: lock deleted while artifacts remain: %+v", next)
	}

	// I3: Stage-Before-Marker Ordering — during Reclaim, .marker-* must NEVER be
	// deleted while .stage-* still exists. (In Create6, .marker is atomically
	// renamed INTO .stage/.kankan-hls.id, not deleted.)
	if prev.phase >= m2PhaseCrashed && prev.marker != m2MarkerAbsent && next.marker == m2MarkerAbsent && prev.stage != m2DirAbsent {
		return fmt.Sprintf("I3 Stage-Before-Marker Ordering violated: .marker removed while .stage=%d exists", prev.stage)
	}
	return ""
}

func m2Step(s m2State, allowForeign bool, emit func(action string, next m2State, isReclaimStep bool)) {
	// --- Creation protocol steps Create[0..7] (relay_reclaim.go:724-868) ---
	switch s.phase {
	case m2PhaseCreate0:
		ns := s
		ns.phase = m2PhaseCreate1
		ns.lock = m2LockEmpty
		emit("Create1(open+lock)", ns, false)
	case m2PhaseCreate1:
		// Crash right after lock creation
		crashed := s
		crashed.phase = m2PhaseCrashed
		emit("Crash@Create1", crashed, false)
		// Clean v3(nonce, stageTok) append
		clean := s
		clean.phase = m2PhaseCreate2
		clean.lock = m2LockV3Stage
		emit("Create2(appendV3Stage)", clean, false)
		// Torn first v3 append -> immediate crash
		torn := s
		torn.phase = m2PhaseCrashed
		torn.lock = m2LockV3TornOnly
		emit("Crash@Create2(tornV3)", torn, false)
	case m2PhaseCreate2:
		crashed := s
		crashed.phase = m2PhaseCrashed
		emit("Crash@Create2", crashed, false)
		ns := s
		ns.phase = m2PhaseCreate3
		ns.marker = m2MarkerOwnNonce
		emit("Create3(createMarker)", ns, false)
	case m2PhaseCreate3:
		crashed := s
		crashed.phase = m2PhaseCrashed
		emit("Crash@Create3", crashed, false)
		ns := s
		ns.phase = m2PhaseCreate4
		ns.stage = m2DirOwnEmpty
		emit("Create4(createPinnedStage)", ns, false)
	case m2PhaseCreate4:
		crashed := s
		crashed.phase = m2PhaseCrashed
		emit("Crash@Create4", crashed, false)
		if s.hasPersistentGen {
			ns := s
			ns.phase = m2PhaseCreate5
			ns.lock = m2LockV3DirID
			emit("Create5(appendDirID)", ns, false)
			// Torn dir_id append -> crash (previous v3(nonce, stageTok) survives!)
			torn := s
			torn.phase = m2PhaseCrashed
			torn.lock = m2LockV3StageTorn
			emit("Crash@Create5(tornDirID)", torn, false)
		} else {
			ns := s
			ns.phase = m2PhaseCreate5
			emit("Create5(skipDirID_noGen)", ns, false)
		}
	case m2PhaseCreate5:
		crashed := s
		crashed.phase = m2PhaseCrashed
		emit("Crash@Create5", crashed, false)
		ns := s
		ns.phase = m2PhaseCreate6
		ns.marker = m2MarkerAbsent
		ns.stage = m2DirOwnMarkedOnly
		emit("Create6(renameMarkerIntoStage)", ns, false)
	case m2PhaseCreate6:
		crashed := s
		crashed.phase = m2PhaseCrashed
		emit("Crash@Create6", crashed, false)
		ns := s
		ns.phase = m2PhaseCreate7
		ns.stage = m2DirAbsent
		ns.dir = m2DirOwnMarkedOnly
		emit("Create7(publishStageToDir)", ns, false)
	case m2PhaseCreate7:
		crashedEmpty := s
		crashedEmpty.phase = m2PhaseCrashed
		emit("Crash@Create7(noHLS)", crashedEmpty, false)
		crashedHLS := s
		crashedHLS.phase = m2PhaseCrashed
		crashedHLS.dir = m2DirOwnMarkedWithHLS
		emit("Crash@Create7(withHLS)", crashedHLS, false)
	}

	// --- Crash from any mid-Reclaim phase ---
	if s.phase >= m2PhaseRecStageDrainedHLS && s.phase <= m2PhaseRecAllGoneBeforeLck {
		crashed := s
		crashed.phase = m2PhaseCrashed
		emit("Crash@Reclaim", crashed, false)
	}

	// --- Optional foreign swaps in crashed state (bounded to 1 injection to keep BFS finite & crisp) ---
	if allowForeign && s.phase == m2PhaseCrashed && !s.foreignInjected && s.lock != m2LockAbsent {
		if s.marker == m2MarkerAbsent {
			ns := s
			ns.marker = m2MarkerForeign
			ns.foreignInjected = true
			emit("InjectForeign(marker)", ns, false)
		}
		if s.stage == m2DirAbsent {
			// A foreign actor without the 128-bit secret stageTok cannot predict
			// .stage-<stageTok> during Create3..Create4; test BOTH:
			//  - foreign non-empty dir at .stage-* in ALL states (must NEVER be deleted), and
			//  - foreign empty dir at .stage-* whenever either dirID is recorded, or
			//    legacy non-secret stage name (no stageTok), or .marker-* is absent/foreign
			//    (must NEVER be deleted).
			stCur := m2ParseLock(s.lock)
			if !(stCur.valid && stCur.hasStageTok && !stCur.hasDirID && s.marker == m2MarkerOwnNonce) {
				ns := s
				ns.stage = m2DirForeignEmpty
				ns.foreignInjected = true
				emit("InjectForeign(stageEmpty)", ns, false)
			}
			nsNonEmpty := s
			nsNonEmpty.stage = m2DirForeignNonEmpty
			nsNonEmpty.foreignInjected = true
			emit("InjectForeign(stageNonEmpty)", nsNonEmpty, false)
		}
		if s.dir == m2DirAbsent {
			ns := s
			ns.dir = m2DirForeignEmpty
			ns.foreignInjected = true
			emit("InjectForeign(dirEmpty)", ns, false)
		}
		if s.cleanup == m2DirAbsent {
			ns := s
			ns.cleanup = m2DirForeignEmpty
			ns.foreignInjected = true
			emit("InjectForeign(cleanupEmpty)", ns, false)
		}
		if s.dir == m2DirOwnMarkedOnly || s.dir == m2DirOwnMarkedWithHLS {
			ns := s
			ns.dir = m2DirOwnMarkedWithEvil
			ns.foreignInjected = true
			emit("InjectForeign(childInDir)", ns, false)
		}
		if s.cleanup == m2DirOwnMarkedOnly || s.cleanup == m2DirOwnMarkedWithHLS {
			ns := s
			ns.cleanup = m2DirOwnMarkedWithEvil
			ns.foreignInjected = true
			emit("InjectForeign(childInCleanup)", ns, false)
		}
		if s.stage == m2DirOwnMarkedOnly {
			ns := s
			ns.stage = m2DirOwnMarkedWithEvil
			ns.foreignInjected = true
			emit("InjectForeign(childInStage)", ns, false)
		}
	}

	// --- Reclaim protocol steps (removeLockedNamespaceSessionDir lines 1605-2193) ---
	if s.lock == m2LockAbsent {
		return
	}
	st := m2ParseLock(s.lock)

	switch s.phase {
	case m2PhaseCrashed:
		// Line 1649: if no artifact exists, gone=true -> remove lock
		if !m2AnyArtifactExists(s) {
			ns := s
			ns.phase = m2PhaseRecAllGoneBeforeLck
			emit("Reclaim(noArtifacts->readyRemoveLock)", ns, true)
			return
		}
		// Line 1652: invalid/0-byte/torn-only lock refuses to delete anything
		if !st.valid {
			return
		}
		// Step R1: recover .stage-* FIRST (lines 1660-1680)
		if s.stage != m2DirAbsent {
			markerVerified := !st.hasDirID && st.hasStageTok && s.marker == m2MarkerOwnNonce
			ok, alreadyFinalizedEmpty := m2CanAuthorizePinnedDir(s.stage, st, s.hasPersistentGen, true, markerVerified)
			if !ok {
				return // refused -> gone=false, lock retained
			}
			if alreadyFinalizedEmpty {
				ns := s
				ns.stage = m2DirAbsent
				ns.phase = m2PhaseRecStageDeleted
				emit("Reclaim.R1(deleteFinalizedStage)", ns, true)
				return
			}
			// Pass 1: verify all flat HLS files (refuse foreign child!)
			if m2DirHasForeignChild(s.stage) {
				return
			}
			// Pass 2: drain non-marker HLS files
			ns := s
			if ns.stage == m2DirOwnMarkedWithHLS {
				ns.stage = m2DirOwnMarkedOnly
			}
			ns.phase = m2PhaseRecStageDrainedHLS
			emit("Reclaim.R1(stagePass1+2DrainHLS)", ns, true)
			return
		}
		// Stage absent -> advance to R2 (marker)
		ns := s
		ns.phase = m2PhaseRecStageDeleted
		emit("Reclaim(stageAbsent->R2)", ns, true)

	case m2PhaseRecStageDrainedHLS:
		// Pass 3a: append finalizing=<dirID> if hasPersistentGen (lines 2163-2172)
		if s.hasPersistentGen && (st.legacyDirID || !st.hasFinaliz) {
			ns := s
			ns.lock = m2AppendFinalizing(s.lock, false)
			ns.phase = m2PhaseRecStageFinalizing
			emit("Reclaim.R1(stageAppendFinalizing)", ns, true)
			// Torn finalizing append -> crash!
			torn := s
			torn.lock = m2AppendFinalizing(s.lock, true)
			torn.phase = m2PhaseCrashed
			emit("Crash@Reclaim.R1(stageTornFinalizing)", torn, false)
		} else {
			ns := s
			ns.phase = m2PhaseRecStageFinalizing
			emit("Reclaim.R1(stageSkipFinalizing)", ns, true)
		}

	case m2PhaseRecStageFinalizing:
		// Pass 3b: unlink .kankan-hls.id inside .stage (line 2177)
		ns := s
		ns.stage = m2DirOwnEmpty
		ns.phase = m2PhaseRecStageUnlinkedID
		emit("Reclaim.R1(stageUnlinkMarker)", ns, true)

	case m2PhaseRecStageUnlinkedID:
		// DeleteSelf(.stage) (line 2017)
		ns := s
		ns.stage = m2DirAbsent
		ns.phase = m2PhaseRecStageDeleted
		emit("Reclaim.R1(stageDeleteSelf)", ns, true)

	case m2PhaseRecStageDeleted:
		// Step R2: ONLY AFTER .stage is gone, clean leftover .marker-* (lines 1684-1692)
		if s.marker != m2MarkerAbsent {
			if s.marker != m2MarkerOwnNonce {
				return // foreign marker refused -> lock retained
			}
			ns := s
			ns.marker = m2MarkerAbsent
			ns.phase = m2PhaseRecMarkerDeleted
			emit("Reclaim.R2(deleteVerifiedMarker)", ns, true)
			return
		}
		ns := s
		ns.phase = m2PhaseRecMarkerDeleted
		emit("Reclaim(markerAbsent->R3)", ns, true)

	case m2PhaseRecMarkerDeleted:
		// Step R3: clean any crash-interrupted .cleanup-* (lines 1695-1707)
		if s.cleanup != m2DirAbsent {
			ok, alreadyFinalizedEmpty := m2CanAuthorizePinnedDir(s.cleanup, st, s.hasPersistentGen, false, false)
			if !ok {
				return // refused -> lock retained
			}
			if alreadyFinalizedEmpty {
				ns := s
				ns.cleanup = m2DirAbsent
				// Continue to R4 (src dirName)
				ns.phase = m2PhaseRecMarkerDeleted
				emit("Reclaim.R3(deleteFinalizedCleanup)", ns, true)
				return
			}
			if m2DirHasForeignChild(s.cleanup) {
				return
			}
			ns := s
			if ns.cleanup == m2DirOwnMarkedWithHLS {
				ns.cleanup = m2DirOwnMarkedOnly
			}
			ns.phase = m2PhaseRecCleanDrainedHLS
			emit("Reclaim.R3(cleanupPass1+2DrainHLS)", ns, true)
			return
		}
		// Step R4 + R5: dirName absent -> gone=true! (line 1709)
		if s.dir == m2DirAbsent {
			ns := s
			ns.phase = m2PhaseRecAllGoneBeforeLck
			emit("Reclaim.R4(dirAbsent->allGone)", ns, true)
			return
		}
		// R4: dirName strictly requires verified .kankan-hls.id == nonce && dirMatchesRecordedID (lines 1732-1742)
		if !m2DirHasOwnMarker(s.dir) || !m2DirMatchesRecordedID(s.dir, st, s.hasPersistentGen, true) {
			return // refused!
		}
		// R5: RenameSelfNoReplace(dirName -> .cleanup-dirName) (line 1750)
		// cleanup is known absent here.
		ns := s
		ns.cleanup = s.dir
		ns.dir = m2DirAbsent
		ns.phase = m2PhaseRecDirRenamed
		emit("Reclaim.R5(renameDirToCleanup)", ns, true)

	case m2PhaseRecDirRenamed:
		// R6: drainAndDeleteOpenPinnedDir on the SAME open pinned handle (line 1772)
		if m2DirHasForeignChild(s.cleanup) {
			return // Pass 1 refuses foreign child; .cleanup stays, lock retained
		}
		ns := s
		if ns.cleanup == m2DirOwnMarkedWithHLS {
			ns.cleanup = m2DirOwnMarkedOnly
		}
		ns.phase = m2PhaseRecCleanDrainedHLS
		emit("Reclaim.R6(cleanupPass1+2DrainHLS)", ns, true)

	case m2PhaseRecCleanDrainedHLS:
		// Pass 3a: append finalizing=<dirID> if hasPersistentGen (lines 2163-2172)
		if s.hasPersistentGen && (st.legacyDirID || !st.hasFinaliz) {
			ns := s
			ns.lock = m2AppendFinalizing(s.lock, false)
			ns.phase = m2PhaseRecCleanFinalizing
			emit("Reclaim.R6(cleanupAppendFinalizing)", ns, true)
			torn := s
			torn.lock = m2AppendFinalizing(s.lock, true)
			torn.phase = m2PhaseCrashed
			emit("Crash@Reclaim.R6(cleanupTornFinalizing)", torn, false)
		} else {
			ns := s
			ns.phase = m2PhaseRecCleanFinalizing
			emit("Reclaim.R6(cleanupSkipFinalizing)", ns, true)
		}

	case m2PhaseRecCleanFinalizing:
		// Pass 3b: unlink .kankan-hls.id inside .cleanup (line 2177)
		ns := s
		ns.cleanup = m2DirOwnEmpty
		ns.phase = m2PhaseRecCleanUnlinkedID
		emit("Reclaim.R6(cleanupUnlinkMarker)", ns, true)

	case m2PhaseRecCleanUnlinkedID:
		// DeleteSelf(.cleanup) (line 2017)
		ns := s
		ns.cleanup = m2DirAbsent
		if ns.dir != m2DirAbsent {
			// Came from R3 while dirName still exists -> continue to R4
			ns.phase = m2PhaseRecMarkerDeleted
		} else {
			ns.phase = m2PhaseRecAllGoneBeforeLck
		}
		emit("Reclaim.R6(cleanupDeleteSelf)", ns, true)

	case m2PhaseRecAllGoneBeforeLck:
		// R7: releaseAndRemoveLockFile (line 1573)
		ns := s
		ns.lock = m2LockAbsent
		ns.phase = m2PhaseCrashed
		emit("Reclaim.R7(deleteLockFile)", ns, true)
	}
}

type m2TraceNode struct {
	parent int
	action string
	state  m2State
}

func m2FormatTrace(nodes []m2TraceNode, idx int) string {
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

func TestModel2_HLSLockStateCrashRecovery(t *testing.T) {
	// Cross-verify our m2ParseLock abstraction directly against the REAL
	// formatLockStateV3Record + appendLockState + readLockState on real temp files!
	verifyRealLockParserParity(t)

	totalStates := 0
	totalTransitions := 0

	for _, hasGen := range []bool{true, false} {
		// Seed initial states: fresh Create0 + legacy v1/v2 crashed sessions (clean & torn).
		seeds := []m2State{
			{hasPersistentGen: hasGen, phase: m2PhaseCreate0},
			{hasPersistentGen: hasGen, phase: m2PhaseCrashed, lock: m2LockV1, dir: m2DirOwnMarkedWithHLS},
			{hasPersistentGen: hasGen, phase: m2PhaseCrashed, lock: m2LockV1Torn, dir: m2DirOwnMarkedWithHLS},
			{hasPersistentGen: hasGen, phase: m2PhaseCrashed, lock: m2LockV2, dir: m2DirOwnMarkedWithHLS},
			{hasPersistentGen: hasGen, phase: m2PhaseCrashed, lock: m2LockV2Torn, dir: m2DirOwnMarkedWithHLS},
		}

		// Part A: Full adversarial BFS (including foreign directory/file swaps) to prove I1, I2, I3.
		visited := make(map[m2State]int)
		var nodes []m2TraceNode
		for _, seed := range seeds {
			if _, ok := visited[seed]; !ok {
				visited[seed] = len(nodes)
				nodes = append(nodes, m2TraceNode{parent: -1, state: seed})
			}
		}
		transitions := 0
		for head := 0; head < len(nodes); head++ {
			cur := nodes[head].state
			m2Step(cur, true, func(action string, next m2State, _ bool) {
				transitions++
				if viol := m2CheckTransitionInvariants(cur, next); viol != "" {
					t.Fatalf("Model 2 (hasGen=%t) invariant failed on %s:\n  %s\nShortest trace:\n  %s",
						hasGen, action, viol, m2FormatTrace(nodes, head))
				}
				if _, seen := visited[next]; !seen {
					visited[next] = len(nodes)
					nodes = append(nodes, m2TraceNode{parent: head, action: action, state: next})
				}
			})
		}
		totalStates += len(nodes)
		totalTransitions += transitions

		// Part B: Non-adversarial crash-recovery BFS (allowForeign=false) to prove
		// exact I4 Crash-Recovery Convergence characterization!
		cVisited := make(map[m2State]int)
		var cNodes []m2TraceNode
		var reclaimRevEdges [][]int
		for _, seed := range seeds {
			if _, ok := cVisited[seed]; !ok {
				cVisited[seed] = len(cNodes)
				cNodes = append(cNodes, m2TraceNode{parent: -1, state: seed})
				reclaimRevEdges = append(reclaimRevEdges, nil)
			}
		}
		for head := 0; head < len(cNodes); head++ {
			cur := cNodes[head].state
			m2Step(cur, false, func(action string, next m2State, isReclaimStep bool) {
				nextIdx, seen := cVisited[next]
				if !seen {
					nextIdx = len(cNodes)
					cVisited[next] = nextIdx
					cNodes = append(cNodes, m2TraceNode{parent: head, action: action, state: next})
					reclaimRevEdges = append(reclaimRevEdges, nil)
				}
				if isReclaimStep {
					reclaimRevEdges[nextIdx] = append(reclaimRevEdges[nextIdx], head)
				}
			})
		}

		// Backward BFS over Reclaim-only edges from clean empty namespace (lock==Absent && no artifacts).
		canConverge := make([]bool, len(cNodes))
		var q []int
		for idx, n := range cNodes {
			s := n.state
			if s.lock == m2LockAbsent && !m2AnyArtifactExists(s) {
				canConverge[idx] = true
				q = append(q, idx)
			}
		}
		for head := 0; head < len(q); head++ {
			dst := q[head]
			for _, src := range reclaimRevEdges[dst] {
				if !canConverge[src] {
					canConverge[src] = true
					q = append(q, src)
				}
			}
		}

		nonConvergingCrashed := 0
		for idx, n := range cNodes {
			s := n.state
			if s.phase != m2PhaseCrashed {
				continue
			}
			if canConverge[idx] {
				continue
			}
			nonConvergingCrashed++
			if hasGen {
				t.Fatalf("I4 Crash-Recovery Convergence violated for hasPersistentGen=true: crashed state cannot converge:\n  %s",
					m2FormatTrace(cNodes, idx))
			}
			// For hasPersistentGen=false, characterize the EXACT fail-closed boundary:
			// ONLY a crash in the post-unlink-marker-before-rmdir window (empty .cleanup or
			// empty .stage with no sibling .marker, no persistent dirID/finalizing) fails closed
			// and retains its lock file (preserving I1 Zero Foreign Deletion & I2 Lock-Last Retention).
			isExpectedFailClosed := s.lock != m2LockAbsent &&
				((s.cleanup == m2DirOwnEmpty && s.dir == m2DirAbsent) ||
					(s.stage == m2DirOwnEmpty && s.marker == m2MarkerAbsent))
			if !isExpectedFailClosed {
				t.Fatalf("I4 unexpected non-converging state for hasPersistentGen=false:\n  %s",
					m2FormatTrace(cNodes, idx))
			}
		}

		t.Logf("Model 2 (hasPersistentGen=%t): adversarial_states=%d adversarial_transitions=%d crash_states=%d non_converging_fail_closed=%d",
			hasGen, len(nodes), transitions, len(cNodes), nonConvergingCrashed)
	}

	t.Logf("Model 2 (hlsLockState Crash-Recovery): total_states=%d total_transitions=%d | PROVED I1(Zero-Foreign-Deletion), I2(Lock-Last-Retention), I3(Stage-Before-Marker), I4(Convergence: 100%% for hasPersistentGen=true; exact fail-closed post-unlink-marker boundary for hasPersistentGen=false)",
		totalStates, totalTransitions)
}

func verifyRealLockParserParity(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	nonce := ffmpegHLSNoncePrefix + "0123456789abcdef0123456789abcdef"
	stageTok := "fedcba9876543210fedcba9876543210"
	dirID := "darwin:1:2:3"

	v3Stage := formatLockStateV3Record(hlsLockState{nonce: nonce, stageTok: stageTok})
	v3DirID := formatLockStateV3Record(hlsLockState{nonce: nonce, stageTok: stageTok, dirID: dirID})
	v3Final := formatLockStateV3Record(hlsLockState{nonce: nonce, stageTok: stageTok, dirID: dirID, finalizing: dirID})
	tornTail := "\nv3 deadbeef nonce=" + nonce[:10]

	cases := []struct {
		fmt     m2LockFormat
		content string
	}{
		{m2LockEmpty, ""},
		{m2LockV3TornOnly, "v3 00000000 nonce=" + nonce[:8]},
		{m2LockV3Stage, v3Stage},
		{m2LockV3StageTorn, v3Stage + tornTail},
		{m2LockV3DirID, v3Stage + "\n" + v3DirID},
		{m2LockV3DirIDTorn, v3Stage + "\n" + v3DirID + tornTail},
		{m2LockV3Finalizing, v3Stage + "\n" + v3DirID + "\n" + v3Final},
		{m2LockV3FinalizingTorn, v3Stage + "\n" + v3DirID + "\n" + v3Final + tornTail},
		{m2LockV1, nonce + "\n"},
		{m2LockV1Torn, nonce + "\n" + "v3 1234"},
		{m2LockV2, ffmpegHLSLockV2Header + "\nnonce=" + nonce + "\ndir_id=unix:1:2\n"},
		{m2LockV2Torn, ffmpegHLSLockV2Header + "\nnonce=" + nonce + "\ndir_id=unix:1:2\n\nv3 1234"},
	}

	for i, tc := range cases {
		p := filepath.Join(dir, fmt.Sprintf("lock-%d.lock", i))
		if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
			t.Fatalf("write lock fixture: %v", err)
		}
		f, err := os.Open(p)
		if err != nil {
			t.Fatalf("open lock fixture: %v", err)
		}
		got, err := readLockState(f)
		_ = f.Close()
		if err != nil {
			t.Fatalf("readLockState(%d): %v", tc.fmt, err)
		}
		want := m2ParseLock(tc.fmt)
		if got.valid != want.valid ||
			got.legacyDirID != want.legacyDirID ||
			(got.stageTok != "") != want.hasStageTok ||
			(got.dirID != "") != want.hasDirID ||
			(got.finalizing != "") != want.hasFinaliz {
			t.Fatalf("real readLockState parity mismatch for format %d: got=%+v want=%+v", tc.fmt, got, want)
		}
	}
}
