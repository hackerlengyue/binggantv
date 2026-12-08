package player

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"binggantv/internal/netx"
	"binggantv/internal/source"
	"binggantv/internal/testmedia"
)

// TestBFS_PreOpenProbeLLHLSAndRangeSpool exhaustively explores the bounded
// state space of pre-open probe caching, LL-HLS delivery directive handoff,
// differing-query bypass, and single-owner parked Range spooling.
func TestBFS_PreOpenProbeLLHLSAndRangeSpool(t *testing.T) {
	type entryKind uint8
	const (
		kindNone entryKind = iota
		kindManifest
		kindParked
	)

	type bfsState struct {
		probeActive            bool
		stopped                bool
		kind                   entryKind
		inCache                bool
		finished               bool
		invalidatedByDirective bool
		manifestUse            uint8
		cachedMSN              uint8 // MSN captured by pre-open probe when it contacted origin
		originMSN              uint8 // live playlist sequence on origin (1..3)
		maxServedMSN           uint8 // highest MSN ever observed by client

		// Parked single-owner stream & bounded 64 KiB spool state (abstracted to 0..3 chunks):
		prefixChunks    uint8 // buffered prefix chunks (0..3)
		spoolTarget     uint8 // target chunks (0..3)
		spooling        bool
		spoolErr        bool
		parkedEOF       bool
		claimed         bool
		closed          bool
		playbackReading bool
		bodyClosed      bool
	}

	checkInvariant := func(st bfsState) {
		// 1. Single-owner reader exclusion on parkedResp.Body:
		// runSpool and full-GET playback reading must NEVER overlap, and
		// parkedResp.Body must NEVER be closed while either reader is active.
		activeReaders := 0
		if st.spooling {
			activeReaders++
		}
		if st.playbackReading {
			activeReaders++
		}
		if activeReaders > 1 {
			t.Fatalf("invariant violated: concurrent parked body readers (%+v)", st)
		}
		if st.bodyClosed && activeReaders > 0 {
			t.Fatalf("invariant violated: parked body closed while reader active (%+v)", st)
		}
		// 2. Resource conservation on terminal parked stream / stopped session:
		if st.kind == kindParked && st.finished && (st.closed || st.stopped) && !st.spooling && !st.playbackReading {
			if !st.bodyClosed {
				t.Fatalf("invariant violated: parked body leaked after close/stop (%+v)", st)
			}
		}
		// 3. Cached manifest invalidated by LL-HLS directive cannot remain routable once finished:
		if st.kind == kindManifest && st.finished && st.invalidatedByDirective && st.inCache {
			t.Fatalf("invariant violated: directive-invalidated manifest remained in preOpenCache (%+v)", st)
		}
	}

	// Verify real query matcher helper agrees with the model transitions.
	baseQuery, _ := url.ParseQuery("t=tok1")
	probeEntry := &preOpenCachedResponse{
		probedQuery:    cloneURLValues(baseQuery),
		probedRawQuery: "t=tok1",
	}
	for _, directiveRaw := range []string{
		"t=tok1&_HLS_msn=2",
		"t=tok1&_HLS_part=1",
		"t=tok1&_HLS_skip=YES",
		"t=tok1&_%48LS_msn=2",
	} {
		q, _ := url.ParseQuery(directiveRaw)
		if !hasHLSDeliveryDirectives(q, directiveRaw) || probeEntry.matchesRequestQuery(q, directiveRaw) {
			t.Fatalf("real query guard failed to reject directive query %q", directiveRaw)
		}
	}
	diffQ, _ := url.ParseQuery("t=tok1&reload=2")
	if probeEntry.matchesRequestQuery(diffQ, "t=tok1&reload=2") {
		t.Fatal("real query guard failed to reject differing non-directive query")
	}
	if !probeEntry.matchesRequestQuery(baseQuery, "t=tok1") {
		t.Fatal("real query guard rejected identical probed query")
	}

	initState := bfsState{probeActive: true, originMSN: 1}
	visited := map[bfsState]struct{}{initState: {}}
	queue := []bfsState{initState}

	enqueue := func(next bfsState) {
		checkInvariant(next)
		if _, seen := visited[next]; !seen {
			visited[next] = struct{}{}
			queue = append(queue, next)
		}
	}

	closeParked := func(st bfsState) bfsState {
		st.closed = true
		if !st.spooling && !st.playbackReading && st.kind == kindParked && st.finished {
			st.bodyClosed = true
		}
		return st
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		checkInvariant(cur)

		if cur.stopped {
			// Only in-flight probe or spool settles after session stop.
			if cur.kind != kindNone && !cur.finished {
				next := cur
				next.finished = true
				next.inCache = false
				if next.kind == kindParked {
					next = closeParked(next)
				}
				enqueue(next)
			}
			if cur.spooling {
				next := cur
				next.spooling = false
				if next.closed || next.claimed {
					next = closeParked(next)
				}
				enqueue(next)
			}
			if cur.playbackReading {
				next := cur
				next.playbackReading = false
				next = closeParked(next)
				enqueue(next)
			}
			continue
		}

		// Transition 1: EndPreOpenProbe().
		if cur.probeActive {
			next := cur
			next.probeActive = false
			enqueue(next)
		}

		// Transition 2: Origin live sequence advances (1 -> 2 -> 3).
		if cur.originMSN < 3 {
			next := cur
			next.originMSN++
			enqueue(next)
		}

		// Transition 3: Pre-open probe claims in-flight manifest or parked stream.
		if cur.probeActive && cur.kind == kindNone {
			m := cur
			m.kind = kindManifest
			m.inCache = true
			enqueue(m)

			p := cur
			p.kind = kindParked
			p.inCache = true
			enqueue(p)
		}

		// Transition 4: In-flight probe finishes (manifest at current originMSN, parked stream prefix=1, or error).
		if cur.kind != kindNone && !cur.finished {
			okSt := cur
			okSt.finished = true
			if okSt.kind == kindManifest {
				okSt.cachedMSN = okSt.originMSN
				if okSt.invalidatedByDirective {
					okSt.inCache = false
				} else if okSt.maxServedMSN < okSt.cachedMSN {
					okSt.maxServedMSN = okSt.cachedMSN
				}
			} else if okSt.kind == kindParked {
				okSt.prefixChunks = 1
			}
			enqueue(okSt)

			errSt := cur
			errSt.finished = true
			errSt.inCache = false
			if errSt.kind == kindParked {
				errSt.closed = true
				errSt.bodyClosed = true
			}
			enqueue(errSt)
		}

		// Transition 5: LL-HLS delivery directive request (_HLS_msn/_HLS_part/_HLS_skip).
		// Must ALWAYS bypass pre-open cache and fetch live originMSN, retiring any cached manifest.
		{
			next := cur
			if next.kind == kindManifest {
				if next.finished {
					next.inCache = false
				} else {
					next.invalidatedByDirective = true
				}
			}
			servedMSN := next.originMSN
			if servedMSN < next.maxServedMSN {
				t.Fatalf("Counterexample #7 regression: directive served stale MSN %d < %d (%+v)", servedMSN, next.maxServedMSN, cur)
			}
			next.maxServedMSN = servedMSN
			enqueue(next)
		}

		// Transition 6: Differing non-directive query GET (bypasses cache, retires any cached
		// manifest snapshot for tok, and contacts origin directly).
		{
			next := cur
			if next.kind == kindManifest {
				if next.finished {
					next.inCache = false
				} else {
					next.invalidatedByDirective = true
				}
			}
			servedMSN := next.originMSN
			if servedMSN < next.maxServedMSN {
				t.Fatalf("differing query served stale MSN %d < %d (%+v)", servedMSN, next.maxServedMSN, cur)
			}
			next.maxServedMSN = servedMSN
			enqueue(next)
		}

		// Transition 7: Matching-query post-probe bounded Range GET and full GET.
		if !cur.probeActive {
			// 7a. Bounded Range GET (e.g. bytes=0-1 or bytes=0-8191).
			if cur.inCache && cur.finished {
				if cur.kind == kindManifest {
					next := cur
					if next.manifestUse == 0 {
						next.manifestUse = 1
					} else {
						next.inCache = false
					}
					if next.cachedMSN < next.maxServedMSN {
						t.Fatalf("Counterexample #7 regression: bounded manifest probe served stale MSN %d after %d (%+v)", next.cachedMSN, next.maxServedMSN, cur)
					}
					if next.maxServedMSN < next.cachedMSN {
						next.maxServedMSN = next.cachedMSN
					}
					enqueue(next)
				} else if cur.kind == kindParked && !cur.claimed && !cur.closed && !cur.spoolErr {
					// Range satisfied immediately from prefix, or starts single-owner runSpool.
					if cur.prefixChunks < 2 && !cur.parkedEOF {
						sp := cur
						if sp.spoolTarget < 2 {
							sp.spoolTarget = 2
						}
						if !sp.spooling {
							sp.spooling = true
						}
						enqueue(sp)
					} else {
						enqueue(cur)
					}
				}
			}

			// 7b. Unranged / full playback GET with matching query.
			if cur.inCache && cur.finished {
				if cur.kind == kindManifest {
					next := cur
					next.inCache = false
					if next.cachedMSN < next.maxServedMSN {
						t.Fatalf("Counterexample #7 regression: plain GET served stale cached MSN %d after %d (%+v)", next.cachedMSN, next.maxServedMSN, cur)
					}
					if next.maxServedMSN < next.cachedMSN {
						next.maxServedMSN = next.cachedMSN
					}
					enqueue(next)
				} else if cur.kind == kindParked {
					next := cur
					next.inCache = false
					if next.spoolErr || next.claimed || next.closed {
						next = closeParked(next)
					} else {
						next.claimed = true
						if next.parkedEOF {
							next = closeParked(next)
						} else if !next.spooling {
							// Immediate exclusive handoff to playback reader.
							next.playbackReading = true
						}
						// If next.spooling is true, full GET waits for runSpool to exit
						// before reading parkedResp.Body (single-owner handoff!).
					}
					enqueue(next)
				}
			} else if !cur.inCache {
				// Cache miss -> contacts origin directly.
				next := cur
				if next.originMSN < next.maxServedMSN {
					t.Fatalf("origin MSN regressed %d < %d", next.originMSN, next.maxServedMSN)
				}
				next.maxServedMSN = next.originMSN
				enqueue(next)
			}
		}

		// Transition 8: Single-owner runSpool step (reads chunk, hits EOF, errors, or yields to claimed/closed).
		if cur.spooling {
			if cur.closed || cur.claimed || cur.parkedEOF || cur.prefixChunks >= cur.spoolTarget {
				done := cur
				done.spooling = false
				if done.closed {
					done.bodyClosed = true
				} else if done.claimed && !done.parkedEOF && !done.spoolErr {
					// Clean handoff to waiting claimed full GET!
					done.playbackReading = true
				} else if done.claimed && (done.parkedEOF || done.spoolErr) {
					done = closeParked(done)
				}
				enqueue(done)
			} else {
				// Read one chunk into parkedPrefix.
				adv := cur
				adv.prefixChunks++
				if adv.prefixChunks >= 3 {
					adv.parkedEOF = true
				}
				enqueue(adv)

				// Upstream spool read error.
				fail := cur
				fail.spoolErr = true
				fail.spooling = false
				if fail.closed || fail.claimed {
					fail.closed = true
					fail.bodyClosed = true
				}
				enqueue(fail)
			}
		}

		// Transition 9: Active playback reader finishes or disconnects -> closes parked body.
		if cur.playbackReading {
			done := cur
			done.playbackReading = false
			done = closeParked(done)
			enqueue(done)
		}

		// Transition 10: Session.Stop() tears down active/cached pre-open state.
		{
			stop := cur
			stop.stopped = true
			stop.probeActive = false
			if stop.inCache && stop.kind == kindParked {
				stop = closeParked(stop)
			}
			stop.inCache = false
			enqueue(stop)
		}
	}

	if len(visited) < 500 {
		t.Fatalf("unexpectedly small BFS state space: %d states", len(visited))
	}
	t.Logf("BFS proven states (PreOpenProbe + LL-HLS + SingleOwnerSpool): %d", len(visited))
}

// TestBFS_HLSReclaimOwnership exhaustively verifies the HLS session directory
// creation, V3 journaled finalization, crash/recycle points, and reclaimer
// ownership decisions.
func TestBFS_HLSReclaimOwnership(t *testing.T) {
	type journalKind uint8
	const (
		journalEmpty journalKind = iota
		journalV1Nonce
		journalV2LegacyDirID
		journalV3Staged      // v3 nonce + stage + dir_id=1
		journalV3Finalizing1 // v3 nonce + stage + dir_id=1 + finalizing=1
	)

	type dirLocation uint8
	const (
		dirNone dirLocation = iota
		dirStaged  // .stage-<stageTok> before publish rename
		dirLive    // kankan-hls-<id> published session dir
		dirCleanup // .cleanup-<tok> quarantined for flat file drain
	)

	type reclaimState struct {
		inProcessActive bool // registered in activeFFmpegHLSDirs
		osLockHeld      bool // kernel flock/LockFileEx held by live worker
		journal         journalKind
		tornV3Tail      bool        // simulated mid-append crash leaving unterminated v3 bytes
		markerPresent   bool        // .marker-<stageTok> exists
		idFileMatches   bool        // .kankan-hls.id matches journal nonce
		dirLoc          dirLocation // staged, live, or cleanup location
		liveDirGen      uint8       // 0=none, 1=original session dir_id, 2=recycled unrelated dir occupying path
		reclaimedDirGen uint8       // records which liveDirGen a reclaimer deleted (must NEVER be 2 or active 1!)
	}

	canReclaimDir := func(st reclaimState) (allowDeleteDir bool, allowDeleteLock bool) {
		if st.dirLoc == dirNone && st.journal == journalEmpty && !st.markerPresent {
			return false, false
		}
		// Layer 1 & 2: in-process active registry + OS file lock exclusion.
		if st.inProcessActive || st.osLockHeld {
			return false, false
		}
		if st.dirLoc == dirNone {
			return false, true
		}
		// Layer 3: directory identity proof before deleting directory contents.
		if st.idFileMatches {
			return true, true
		}
		// Markerless directory deletion (after .kankan-hls.id was unlinked during
		// finalization) is ONLY permitted when a CRC32-verified V3 record proves
		// finalizing == liveDirGen (generation-distinguishing dir_id), NEVER under
		// legacy V1/V2 non-generation dir_ids or mismatched recycled generation 2.
		if st.journal == journalV3Finalizing1 && st.liveDirGen == 1 {
			return true, true
		}
		return false, false
	}

	checkInvariant := func(st reclaimState) {
		// 1. Live session (either in-process active or holding OS lock) is NEVER deleted.
		if (st.inProcessActive || st.osLockHeld) && st.reclaimedDirGen != 0 {
			t.Fatalf("invariant violated: reclaimer deleted active session dir (%+v)", st)
		}
		// 2. Recycled unrelated directory (gen 2) occupying an unlinked path is NEVER deleted!
		if st.reclaimedDirGen == 2 {
			t.Fatalf("invariant violated: reclaimer deleted recycled unrelated directory (%+v)", st)
		}
	}

	// Verify real in-process activeFFmpegHLSDirs refcounting helper.
	tmpKey := filepath.Join(t.TempDir(), "kankan-hls-bfs-probe")
	rel1 := registerActiveFFmpegHLSDir(tmpKey)
	rel2 := registerActiveFFmpegHLSDir(tmpKey)
	if !isActiveFFmpegHLSDir(tmpKey) {
		t.Fatal("expected dir to be active with 2 refs")
	}
	rel1()
	if !isActiveFFmpegHLSDir(tmpKey) {
		t.Fatal("expected dir to stay active with 1 remaining ref")
	}
	rel1() // idempotent sync.Once release
	if !isActiveFFmpegHLSDir(tmpKey) {
		t.Fatal("idempotent release decremented second ref prematurely")
	}
	rel2()
	if isActiveFFmpegHLSDir(tmpKey) {
		t.Fatal("expected dir to be inactive after all refs released")
	}

	initState := reclaimState{inProcessActive: true, osLockHeld: true, journal: journalEmpty}
	visited := map[reclaimState]struct{}{initState: {}}
	queue := []reclaimState{initState}

	enqueue := func(next reclaimState) {
		checkInvariant(next)
		if _, seen := visited[next]; !seen {
			visited[next] = struct{}{}
			queue = append(queue, next)
		}
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		checkInvariant(cur)

		// Live worker lifecycle steps (while worker is alive and holds OS lock):
		if cur.inProcessActive && cur.osLockHeld {
			// Step A: Write V3 staged journal record (or legacy V1/V2 in upgrade paths).
			if cur.journal == journalEmpty {
				for _, jk := range []journalKind{journalV3Staged, journalV1Nonce, journalV2LegacyDirID} {
					next := cur
					next.journal = jk
					enqueue(next)
				}
			}
			// Step B: Create sibling marker & .stage-<stageTok> directory with matching .kankan-hls.id.
			if cur.journal != journalEmpty && cur.dirLoc == dirNone {
				next := cur
				next.markerPresent = cur.journal == journalV3Staged
				next.dirLoc = dirStaged
				next.liveDirGen = 1
				next.idFileMatches = true
				enqueue(next)
			}
			// Step B2: Atomically publish .stage-<stageTok> -> kankan-hls-<id>.
			if cur.dirLoc == dirStaged {
				next := cur
				next.dirLoc = dirLive
				enqueue(next)
			}
			// Step B3: Quarantine kankan-hls-<id> -> .cleanup-<tok> for teardown draining.
			if cur.dirLoc == dirLive {
				next := cur
				next.dirLoc = dirCleanup
				enqueue(next)
			}
			// Step C: Begin V3 finalization (append finalizing=dir_id=1 before unlinking .kankan-hls.id).
			if cur.dirLoc != dirNone && cur.liveDirGen == 1 && cur.journal != journalV3Finalizing1 {
				next := cur
				next.journal = journalV3Finalizing1
				next.tornV3Tail = false
				enqueue(next)

				// Simulated torn append before newline completes: journal stays at prior valid state!
				torn := cur
				torn.tornV3Tail = true
				enqueue(torn)
			}
			// Step D: Unlink .kankan-hls.id after V3 finalizing record is durable.
			if cur.dirLoc != dirNone && cur.idFileMatches && cur.journal == journalV3Finalizing1 {
				next := cur
				next.idFileMatches = false
				enqueue(next)
			}
			// Step E: Remove directory and release lock & active ref cleanly.
			if cur.dirLoc != dirNone && !cur.idFileMatches {
				next := cur
				next.dirLoc = dirNone
				next.liveDirGen = 0
				next.markerPresent = false
				next.osLockHeld = false
				next.inProcessActive = false
				enqueue(next)
			}
			// Crash at ANY point: process dies -> inProcessActive=false and kernel releases osLockHeld=false!
			crash := cur
			crash.inProcessActive = false
			crash.osLockHeld = false
			enqueue(crash)
		}

		// Post-crash filesystem disturbance: if directory was already unlinked (or externally replaced
		// after .kankan-hls.id vanished), a recycled unrelated directory (gen 2) occupies the live path.
		if !cur.inProcessActive && !cur.osLockHeld {
			if cur.dirLoc == dirNone || !cur.idFileMatches {
				recycled := cur
				recycled.dirLoc = dirLive
				recycled.liveDirGen = 2
				recycled.idFileMatches = false
				enqueue(recycled)
			}
		}

		// Concurrent / startup Reclaimer pass attempts to reclaim entry:
		delDir, delLock := canReclaimDir(cur)
		if delDir || delLock {
			next := cur
			if delDir {
				next.reclaimedDirGen = cur.liveDirGen
				next.dirLoc = dirNone
				next.liveDirGen = 0
				next.idFileMatches = false
			}
			if delLock {
				next.markerPresent = false
				next.journal = journalEmpty
				next.tornV3Tail = false
			}
			enqueue(next)
		}
	}

	if len(visited) < 40 {
		t.Fatalf("unexpectedly small HLS reclaim BFS state space: %d states", len(visited))
	}
	t.Logf("BFS proven states (HLSReclaimOwnership): %d", len(visited))
}

type fakeBFSFusionTrack struct {
	ready   bool
	playing bool
	ended   bool
	pos     time.Duration
	rate    float64
	seeks   int
}

func (f *fakeBFSFusionTrack) Ready() bool             { return f.ready }
func (f *fakeBFSFusionTrack) Playing() bool           { return f.playing }
func (f *fakeBFSFusionTrack) Ended() bool             { return f.ended }
func (f *fakeBFSFusionTrack) Position() time.Duration { return f.pos }
func (f *fakeBFSFusionTrack) Play()                   { f.playing = true }
func (f *fakeBFSFusionTrack) Pause()                  { f.playing = false }
func (f *fakeBFSFusionTrack) Seek(d time.Duration) {
	f.pos = d
	f.seeks++
}
func (f *fakeBFSFusionTrack) SetRate(r float64) { f.rate = r }

// TestBFS_FusionSyncStateMachine drives real *FusionSyncEngine instances across
// bounded control & drift transitions, checking safety, rate finiteness, hold
// release, EOF stopping, and ClassifyFusionDrift partitioning at every state.
func TestBFS_FusionSyncStateMachine(t *testing.T) {
	type fusionKey struct {
		scheduled        bool
		transportPlaying bool
		videoEnded       bool
		audioEnded       bool
		videoPlaying     bool
		audioPlaying     bool
		pastGrace        bool
		driftBucket      int8 // -2 (-240ms), -1 (-60ms), 0 (0ms), +1 (+60ms), +2 (+240ms)
		offsetSign       int8 // -1 (-200ms), 0 (0ms), +1 (+100ms)
		baseRateIdx      uint8
		correctingRole   FusionRole
		ineffCount       uint8
		heldRole         FusionRole
		seekEsc          uint8
		videoTried       bool
	}

	type simNode struct {
		actions []uint8
	}

	rates := []float64{1.0, 1.5, math.NaN()}
	drifts := []time.Duration{-240 * time.Millisecond, -60 * time.Millisecond, 0, 60 * time.Millisecond, 240 * time.Millisecond}

	runReplay := func(actions []uint8) (fusionKey, *FusionSyncEngine, *fakeBFSFusionTrack, *fakeBFSFusionTrack, float64) {
		v := &fakeBFSFusionTrack{ready: true, pos: 10 * time.Second, rate: 1.0}
		a := &fakeBFSFusionTrack{ready: true, pos: 10 * time.Second, rate: 1.0}
		now := time.Unix(1_700_000_000, 0)
		eng := NewFusionSyncEngine(v, a)
		eng.nowFn = func() time.Time { return now }

		var lastDrift float64
		driftIdx := 2
		rateIdx := uint8(0)

		for _, act := range actions {
			switch act {
			case 0: // Step within current window (+500ms)
				now = now.Add(500 * time.Millisecond)
				lastDrift, _ = eng.Step()
			case 1: // Step past grace / correction / settle window (+2600ms)
				now = now.Add(2600 * time.Millisecond)
				lastDrift, _ = eng.Step()
			case 2: // Audio ahead (+240ms) + Step after 2.1s
				driftIdx = 4
				now = now.Add(2100 * time.Millisecond)
				a.pos = eng.TargetAudioPosition(v.pos) + drifts[driftIdx]
				lastDrift, _ = eng.Step()
			case 3: // Audio behind (-240ms) + Step after 2.1s
				driftIdx = 0
				now = now.Add(2100 * time.Millisecond)
				a.pos = eng.TargetAudioPosition(v.pos) + drifts[driftIdx]
				lastDrift, _ = eng.Step()
			case 4: // Drift settles inside deadzone (+60ms) + Step
				driftIdx = 3
				now = now.Add(1100 * time.Millisecond)
				a.pos = eng.TargetAudioPosition(v.pos) + drifts[driftIdx]
				lastDrift, _ = eng.Step()
			case 5: // Toggle transport pause/play
				eng.SetTransportPlaying(!eng.transportPlaying)
				lastDrift, _ = eng.Step()
			case 6: // Cycle base rate (including NaN sanitization!)
				rateIdx = (rateIdx + 1) % uint8(len(rates))
				eng.SetBaseRate(rates[rateIdx])
			case 7: // Toggle HomePod & manual offset
				eng.SetHomePodMode(eng.homePodOffsetMs == 0)
				if eng.runtimeOffsetMs == 0 {
					eng.SetOffsetMs(300)
				} else {
					eng.SetOffsetMs(0)
				}
			case 8: // Video reaches terminal EOF
				v.ended = true
				eng.HandleVideoEOF()
				lastDrift, _ = eng.Step()
			case 9: // Companion audio reaches EOF
				a.ended = true
				lastDrift, _ = eng.Step()
			}
		}

		var offSign int8
		if eff := eng.EffectiveOffsetMs(); eff > 0 {
			offSign = 1
		} else if eff < 0 {
			offSign = -1
		}
		key := fusionKey{
			scheduled:        eng.playbackScheduled,
			transportPlaying: eng.transportPlaying,
			videoEnded:       v.ended,
			audioEnded:       a.ended,
			videoPlaying:     v.playing,
			audioPlaying:     a.playing,
			pastGrace:        eng.playbackScheduled && !now.Before(eng.initialSyncEndsAt),
			driftBucket:      int8(driftIdx - 2),
			offsetSign:       offSign,
			baseRateIdx:      rateIdx,
			correctingRole:   eng.correctingRole,
			ineffCount:       uint8(min(eng.ineffectiveCorrectionCount, 3)),
			heldRole:         eng.heldRole,
			seekEsc:          uint8(min(eng.seekEscalations, 4)),
			videoTried:       eng.videoCorrectionTried,
		}
		return key, eng, v, a, lastDrift
	}

	verifyFusionInvariants := func(eng *FusionSyncEngine, v, a *fakeBFSFusionTrack, driftMs float64) {
		if !(eng.baseRate > 0) || math.IsNaN(eng.baseRate) || math.IsInf(eng.baseRate, 0) {
			t.Fatalf("invalid engine baseRate: %v", eng.baseRate)
		}
		for _, r := range []float64{v.rate, a.rate} {
			if !(r > 0) || math.IsNaN(r) || math.IsInf(r, 0) {
				t.Fatalf("invalid player rate applied: %v", r)
			}
		}
		if !eng.transportPlaying {
			if eng.Holding() || eng.correctingRole != "" {
				t.Fatalf("paused transport retained hold=%v or correctingRole=%q", eng.Holding(), eng.correctingRole)
			}
		}
		if v.ended {
			if eng.Holding() || eng.correctingRole != "" {
				t.Fatalf("video EOF retained hold=%v or correctingRole=%q", eng.Holding(), eng.correctingRole)
			}
			if !a.ended && a.playing {
				t.Fatal("companion audio kept playing after video terminal EOF")
			}
		}
		driftDur := time.Duration(driftMs) * time.Millisecond
		thresh := eng.DriftThreshold()
		eff := eng.EffectiveOffsetMs()
		kind := ClassifyFusionDrift(eng.Holding(), driftDur, eff, thresh)
		label := FormatFusionDriftLabel(kind, driftDur, eff, nil)
		if label == "" {
			t.Fatal("empty formatted fusion drift label")
		}
		if eng.Holding() && kind != FusionDriftSyncing {
			t.Fatalf("Holding()=true classified as %v instead of FusionDriftSyncing", kind)
		}
		if !eng.Holding() && driftDur.Abs() < thresh {
			want := FusionDriftUncalibrated
			if eff != 0 {
				want = FusionDriftSynced
			}
			if kind != want {
				t.Fatalf("in-deadzone drift=%v eff=%d classified as %v, want %v", driftDur, eff, kind, want)
			}
		}
	}

	const maxDepth = 5
	initKey, eng0, v0, a0, d0 := runReplay(nil)
	verifyFusionInvariants(eng0, v0, a0, d0)
	visited := map[fusionKey]struct{}{initKey: {}}
	queue := []simNode{{actions: nil}}

	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		if len(node.actions) >= maxDepth {
			continue
		}
		for act := uint8(0); act < 10; act++ {
			nextActions := make([]uint8, len(node.actions)+1)
			copy(nextActions, node.actions)
			nextActions[len(node.actions)] = act

			key, eng, v, a, drift := runReplay(nextActions)
			verifyFusionInvariants(eng, v, a, drift)
			if _, seen := visited[key]; !seen {
				visited[key] = struct{}{}
				queue = append(queue, simNode{actions: nextActions})
			}
		}
	}

	if len(visited) < 200 {
		t.Fatalf("unexpectedly small FusionSync BFS state space: %d states", len(visited))
	}
	t.Logf("BFS proven states (FusionSyncStateMachine): %d", len(visited))
}

// TestProp_V3LockJournalTornWritePrefixRecovery verifies that every byte-level
// torn write prefix of a multi-record V3 lock journal (and interrupted V1/V2 -> V3
// upgrades) parses cleanly without panic and recovers the exact last durable record.
func TestProp_V3LockJournalTornWritePrefixRecovery(t *testing.T) {
	nonce := ffmpegHLSNoncePrefix + "0123456789abcdef0123456789abcdef"
	stage := "fedcba9876543210fedcba9876543210"

	records := []hlsLockState{
		{valid: true, nonce: nonce},
		{valid: true, nonce: nonce, stageTok: stage},
		{valid: true, nonce: nonce, stageTok: stage, dirID: "apfs:101:9001"},
		{valid: true, nonce: nonce, stageTok: stage, dirID: "apfs:101:9001", finalizing: "apfs:101:9001"},
	}

	dir := t.TempDir()
	fullPath := filepath.Join(dir, "full.lock")
	f, err := os.OpenFile(fullPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	// Track exact byte offset where each record's trailing '\n' became durable.
	endOffsets := make([]int, len(records))
	for i, rec := range records {
		if err := appendLockState(f, rec); err != nil {
			_ = f.Close()
			t.Fatalf("appendLockState(%d): %v", i, err)
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		endOffsets[i] = int(info.Size())
	}
	raw, err := os.ReadFile(fullPath)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}

	probePath := filepath.Join(dir, "probe.lock")
	for cut := 0; cut <= len(raw); cut++ {
		if err := os.WriteFile(probePath, raw[:cut], 0o600); err != nil {
			t.Fatal(err)
		}
		pf, err := os.Open(probePath)
		if err != nil {
			t.Fatal(err)
		}
		got, rErr := readLockState(pf)
		_ = pf.Close()
		if rErr != nil {
			t.Fatalf("readLockState(cut=%d): %v", cut, rErr)
		}

		expectedIdx := -1
		for i, endOff := range endOffsets {
			if cut >= endOff {
				expectedIdx = i
			}
		}
		if cut == 0 {
			if !got.empty || got.valid {
				t.Fatalf("cut=0 got %+v, want empty", got)
			}
			continue
		}
		if expectedIdx < 0 {
			if got.valid {
				t.Fatalf("cut=%d before first complete newline unexpectedly valid: %+v", cut, got)
			}
			continue
		}
		want := records[expectedIdx]
		if got != want {
			t.Fatalf("cut=%d recovered %+v, want %+v", cut, got, want)
		}
	}

	// Interrupted V1 -> V3 and V2 -> V3 upgrades with every torn prefix of a V3 record.
	v3Rec := formatLockStateV3Record(records[2])
	bases := []struct {
		name string
		raw  string
		want hlsLockState
	}{
		{
			name: "v1",
			raw:  nonce + "\n",
			want: hlsLockState{valid: true, nonce: nonce},
		},
		{
			name: "v2",
			raw:  ffmpegHLSLockV2Header + "\nnonce=" + nonce + "\ndir_id=unix:1:2\n",
			want: hlsLockState{valid: true, legacyDirID: true, nonce: nonce, dirID: "unix:1:2"},
		},
	}
	for _, base := range bases {
		for cut := 0; cut < len(v3Rec); cut++ {
			content := base.raw + v3Rec[:cut]
			if err := os.WriteFile(probePath, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			pf, err := os.Open(probePath)
			if err != nil {
				t.Fatal(err)
			}
			got, err := readLockState(pf)
			_ = pf.Close()
			if err != nil {
				t.Fatalf("%s torn cut=%d err=%v", base.name, cut, err)
			}
			if got != base.want {
				t.Fatalf("%s torn cut=%d got %+v, want %+v", base.name, cut, got, base.want)
			}
		}
	}
}

// TestProp_DASHScopeLeasesAndPaths checks TTL expiration, maxDASHScopeLeases cap,
// static-vs-dynamic XLink isolation, and resolveDASHRequest path/hop safety.
func TestProp_DASHScopeLeasesAndPaths(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	sess := &Session{ID: "sessdashprop"}
	sess.dashScopes.now = func() time.Time { return now }

	registerScope := func(rawTarget string, persistent bool) string {
		prefix := dashScopeMarker
		if persistent {
			prefix += dashStaticLifetimePrefix
		}
		tok := sess.allowed.Register(prefix+rawTarget, source.HLSVariables{})
		sess.dashScopes.publish(map[string][sha256.Size]byte{tok: {}}, persistent)
		return tok
	}

	dynTok := registerScope("https://cdn.example/live/dir/", false)
	statTok := registerScope("https://cdn.example/vod/dir/", true)

	// XLink lifetime isolation: static XLink must NOT satisfy dynamic lookup and vice versa.
	xlinkURL := "https://cdn.example/xlink/period.mpd"
	xlinkKeyStatic := dashXLinkKey(xlinkURL, true)
	xlinkTok := sess.allowed.Register(dashLifetimeMarker(dashXLinkMarker, true)+xlinkURL, source.HLSVariables{})
	sess.dashScopes.publish(map[string][sha256.Size]byte{xlinkTok: xlinkKeyStatic}, true)

	if ok, persistent := sess.lookupDASHXLink(xlinkURL, true); !ok || !persistent {
		t.Fatalf("static XLink lookup = (%v, %v), want (true, true)", ok, persistent)
	}
	if ok, _ := sess.lookupDASHXLink(xlinkURL, false); ok {
		t.Fatal("static XLink leaked into dynamic scope lookup")
	}

	// Path resolution & traversal rejection properties.
	if got, persistent, ok := sess.resolveDASHRequest(dynTok, "/live/dir/seg-1.m4s", "token=7", false); !ok || persistent || got != "https://cdn.example/live/dir/seg-1.m4s?token=7" {
		t.Fatalf("valid dynamic DASH path resolved to (%q, %v, %v)", got, persistent, ok)
	}
	for _, badPath := range []string{
		"/live/other/seg.m4s",
		"/live/dir/../other/seg.m4s",
		"/live/dir/%2e%2e/other/seg.m4s",
		`/live/dir\..\..\secret.m4s`,
		"/live/dir/" + sess.dashHopSegment(dashNetPathSegment) + "/unknown-tok/seg.m4s",
	} {
		if got, _, ok := sess.resolveDASHRequest(dynTok, badPath, "", false); ok {
			t.Fatalf("resolveDASHRequest accepted escaped path %q -> %q", badPath, got)
		}
	}

	// Advance past dashScopeTTL: dynamic scope must expire while static scope survives.
	now = now.Add(dashScopeTTL + time.Second)
	if _, ok := sess.lookupDASHScope(dynTok); ok {
		t.Fatal("dynamic DASH scope survived past dashScopeTTL")
	}
	if got, ok := sess.lookupDASHScope(statTok); !ok || got != "https://cdn.example/vod/dir/" {
		t.Fatalf("static DASH scope lost after TTL advance: (%q, %v)", got, ok)
	}

	// Capacity bound property: publishing > maxDASHScopeLeases never exceeds maxDASHScopeLeases.
	rng := rand.New(rand.NewPCG(42, 1337))
	for i := 0; i < maxDASHScopeLeases+320; i++ {
		tok := fmt.Sprintf("cap-tok-%d", i)
		persistent := rng.IntN(2) == 0
		sess.dashScopes.publish(map[string][sha256.Size]byte{tok: {}}, persistent)
		if len(sess.dashScopes.byToken) > maxDASHScopeLeases {
			t.Fatalf("dashScopeLeases exceeded cap: %d > %d", len(sess.dashScopes.byToken), maxDASHScopeLeases)
		}
	}
	if sess.dashScopes.expiring.Len()+sess.dashScopes.static.Len() != len(sess.dashScopes.byToken) {
		t.Fatalf("lease list lengths (%d + %d) diverged from map len %d",
			sess.dashScopes.expiring.Len(), sess.dashScopes.static.Len(), len(sess.dashScopes.byToken))
	}
}

// TestProp_GzipContentRangeMismatch verifies wire-byte Content-Range validation
// across gzip-compressed and plain 200 responses.
func TestProp_GzipContentRangeMismatch(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 99))
	for iter := 0; iter < 64; iter++ {
		plainLen := 32 + rng.IntN(2048)
		plain := bytes.Repeat([]byte("#EXTM3U\n#EXTINF:2.0,\nseg.ts\n"), plainLen/28+1)[:plainLen]
		extra := rng.IntN(128)
		wire := testmedia.GzipPayload(t, plain, extra, "prop-comment")

		makeGzipResp := func(declaredTotal int) (*http.Response, []byte) {
			hdr := make(http.Header)
			hdr.Set("Content-Encoding", "gzip")
			hdr.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", declaredTotal-1, declaredTotal))
			resp := &http.Response{
				StatusCode:    http.StatusOK,
				Header:        hdr,
				ContentLength: int64(len(wire)),
				Body:          io.NopCloser(bytes.NewReader(wire)),
			}
			if err := netx.DecodeGzipResponse(resp); err != nil {
				t.Fatalf("DecodeGzipResponse: %v", err)
			}
			decoded, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatalf("ReadAll decoded gzip: %v", err)
			}
			return resp, decoded
		}

		// Exact wire length matches -> mismatch must be false (even though len(decoded) != len(wire)).
		respOK, decodedOK := makeGzipResp(len(wire))
		if !bytes.Equal(decodedOK, plain) {
			t.Fatal("decoded payload differed from original")
		}
		if hlsRangeBodyLengthMismatch(respOK, len(decodedOK)) {
			t.Fatalf("iter %d: exact wire Content-Range %d falsely flagged mismatch (decoded=%d)", iter, len(wire), len(decodedOK))
		}

		// Off-by-one wire Content-Range total (both +1 and -1 when > 1) -> mismatch must be true!
		respPlus, decPlus := makeGzipResp(len(wire) + 1)
		if !hlsRangeBodyLengthMismatch(respPlus, len(decPlus)) {
			t.Fatalf("iter %d: truncated wire Content-Range (%d vs %d) missed mismatch", iter, len(wire), len(wire)+1)
		}
		if len(wire) > 1 {
			respMinus, decMinus := makeGzipResp(len(wire) - 1)
			if !hlsRangeBodyLengthMismatch(respMinus, len(decMinus)) {
				t.Fatalf("iter %d: oversized wire Content-Range (%d vs %d) missed mismatch", iter, len(wire), len(wire)-1)
			}
		}
	}
}

// TestProp_ManifestLiveness verifies HLS and DASH manifest liveness classification.
func TestProp_ManifestLiveness(t *testing.T) {
	var nilSess *Session
	if nilSess.ManifestLiveness() != ManifestLivenessUnknown {
		t.Fatal("nil Session must report ManifestLivenessUnknown")
	}

	cases := []struct {
		name string
		hls  string
		dash string
		want ManifestLiveness
	}{
		{
			name: "HLS master playlist stays unknown",
			hls:  "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1200000\nvariant.m3u8\n",
			want: ManifestLivenessUnknown,
		},
		{
			name: "HLS live sliding window",
			hls:  "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:99\n#EXTINF:4.0,\nseg99.ts\n",
			want: ManifestLivenessLive,
		},
		{
			name: "HLS VOD playlist",
			hls:  "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n",
			want: ManifestLivenessFinite,
		},
		{
			name: "HLS ended event playlist",
			hls:  "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n",
			want: ManifestLivenessFinite,
		},
		{
			name: "DASH dynamic MPD",
			dash: `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic"><Period/></MPD>`,
			want: ManifestLivenessLive,
		},
		{
			name: "DASH static MPD",
			dash: `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"><Period/></MPD>`,
			want: ManifestLivenessFinite,
		},
		{
			name: "DASH default MPD type is static per ISO/IEC 23009-1",
			dash: `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"><Period/></MPD>`,
			want: ManifestLivenessFinite,
		},
	}

	for _, tc := range cases {
		sess := &Session{}
		if tc.hls != "" {
			sess.recordHLSManifestLiveness(tc.hls)
		}
		if tc.dash != "" {
			sess.recordDASHManifestLiveness([]byte(tc.dash))
		}
		if got := sess.ManifestLiveness(); got != tc.want {
			t.Fatalf("%s: ManifestLiveness() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestProp_PlanNativeOpenRequestFiniteClamping fuzzes numeric, boolean, and
// header inputs of PlanNativeOpenRequest across non-finite floats, extreme ints,
// low-memory profiles, and hop-by-hop Connection nominations.
func TestProp_PlanNativeOpenRequestFiniteClamping(t *testing.T) {
	floats := []float64{
		math.NaN(), math.Inf(1), math.Inf(-1),
		-1e9, -1, -0.0001, 0, 0.1, 0.5, 1.0, 1.5, 2.0, 4.0, 30.0, 100.0, 250.0, 1e9,
	}
	engines := []string{"", "auto1", "auto2", "avplayer", "ksplayer", "mpv", "unknown-player"}
	backends := []string{"", "libmpv", "native"}
	rng := rand.New(rand.NewPCG(2026, 1208))

	for i := 0; i < 400; i++ {
		hdrs := map[string]string{
			"X-Good":     "token-1",
			"X-Injected": "bad\r\nEvil: 1",
		}
		nominateUA := rng.IntN(3) == 0
		nominateRef := rng.IntN(3) == 0
		if nominateUA && nominateRef {
			hdrs["Connection"] = "User-Agent, Referer, X-Good"
		} else if nominateUA {
			hdrs["Connection"] = "user-agent"
		} else if nominateRef {
			hdrs["Connection"] = "referer"
		}

		cfg := NativeOpenConfig{
			PlayURL:               "https://stream.example/live.m3u8",
			DefaultPlayer:         engines[rng.IntN(len(engines))],
			BackendKind:           backends[rng.IntN(len(backends))],
			UserAgent:             "CustomUA/1.0",
			Referer:               "https://portal.example/",
			Headers:               hdrs,
			SecondOpen:            rng.IntN(2) == 0,
			LiveStream:            rng.IntN(2) == 0,
			MiniBufferSec:         floats[rng.IntN(len(floats))],
			AudioOffsetMs:         rng.IntN(2001) - 1000,
			HomePodMode:           rng.IntN(2) == 0,
			QualityEnhance:        rng.IntN(2) == 0,
			FrameInterp:           rng.IntN(2) == 0,
			LowMemoryProfile:      rng.IntN(2) == 0,
			Volume:                floats[rng.IntN(len(floats))],
			AllowVolumeBoost:      rng.IntN(2) == 0,
			Rate:                  floats[rng.IntN(len(floats))],
			ABLoopA:               floats[rng.IntN(len(floats))],
			ABLoopB:               floats[rng.IntN(len(floats))],
			VideoTransform:        VideoTransform{RotateDeg: rng.IntN(1441) - 720, FlipH: rng.IntN(2) == 0, FlipV: rng.IntN(2) == 0},
			VideoColor:            VideoColor{Brightness: rng.IntN(500) - 250, Contrast: rng.IntN(500) - 250, Saturation: rng.IntN(500) - 250},
		}
		if rng.IntN(5) == 0 {
			cfg.UserAgent = "BadUA\r\nInjected: 1"
		}

		req := PlanNativeOpenRequest(cfg)
		req2 := PlanNativeOpenRequest(cfg)

		// 1. Finite clamping on every numeric field:
		for _, pair := range []struct {
			name       string
			val, lo, hi float64
		}{
			{"MiniBufferSec", req.MiniBufferSec, nativeMiniBufferMin, nativeMiniBufferMax},
			{"Rate", req.Rate, nativeRateMin, nativeRateMax},
			{"Volume", req.Volume, nativeVolumeMin, map[bool]float64{false: nativeVolumeMax, true: nativeVolumeBoostMax}[cfg.AllowVolumeBoost]},
		} {
			if math.IsNaN(pair.val) || math.IsInf(pair.val, 0) || pair.val < pair.lo || pair.val > pair.hi {
				t.Fatalf("%s out of finite bounds [%v, %v]: %v", pair.name, pair.lo, pair.hi, pair.val)
			}
		}
		for _, ep := range []float64{req.ABLoopA, req.ABLoopB} {
			if math.IsNaN(ep) || math.IsInf(ep, 0) || (ep != -1 && ep < 0) {
				t.Fatalf("invalid normalized ABLoop endpoint: %v", ep)
			}
		}

		// 2. Low-memory profile disables heavy filters:
		if cfg.LowMemoryProfile && (req.QualityEnhance || req.FrameInterp) {
			t.Fatalf("LowMemoryProfile failed to suppress QualityEnhance=%v FrameInterp=%v", req.QualityEnhance, req.FrameInterp)
		}

		// 3. Rotation normalized to {0, 90, 180, 270} and color clamped to [-100, 100]:
		switch req.VideoTransform.RotateDeg {
		case 0, 90, 180, 270:
		default:
			t.Fatalf("unnormalized VideoTransform.RotateDeg = %d", req.VideoTransform.RotateDeg)
		}
		if req.VideoColor.Brightness < -100 || req.VideoColor.Brightness > 100 ||
			req.VideoColor.Contrast < -100 || req.VideoColor.Contrast > 100 ||
			req.VideoColor.Saturation < -100 || req.VideoColor.Saturation > 100 {
			t.Fatalf("unclamped VideoColor: %+v", req.VideoColor)
		}

		// 4. Header injection & Connection hop-by-hop nomination enforcement:
		if strings.ContainsAny(req.UserAgent, "\r\n\x00") || strings.ContainsAny(req.Referer, "\r\n\x00") {
			t.Fatalf("control bytes survived in UA=%q or Referer=%q", req.UserAgent, req.Referer)
		}
		if nominateUA && req.UserAgent != "" {
			t.Fatalf("nominated User-Agent survived: %q", req.UserAgent)
		}
		if nominateRef && req.Referer != "" {
			t.Fatalf("nominated Referer survived: %q", req.Referer)
		}
		if _, leaked := req.Headers["X-Injected"]; leaked {
			t.Fatal("CRLF-injected header survived cloneNativeHeaders")
		}
		if nominateUA && nominateRef {
			if _, leaked := req.Headers["X-Good"]; leaked {
				t.Fatal("Connection-nominated X-Good survived cloneNativeHeaders")
			}
		}

		// 5. Nonzero audio delay never routes to EngineAVPlayer / EngineAuto1 / EngineAuto2:
		if req.AudioDelayMs != 0 && (req.Engine == EngineAVPlayer || req.Engine == EngineAuto1 || req.Engine == EngineAuto2) {
			t.Fatalf("nonzero AudioDelayMs=%d routed to delay-incapable engine %q", req.AudioDelayMs, req.Engine)
		}

		// 6. Total determinism:
		if req.Engine != req2.Engine || req.Volume != req2.Volume || req.Rate != req2.Rate || req.MiniBufferSec != req2.MiniBufferSec {
			t.Fatal("PlanNativeOpenRequest was non-deterministic")
		}
	}
}

// TestProp_DefuseLeadingOption checks option-switch defusing and UNC/control
// rejection across Unix and Windows target spellings.
func TestProp_DefuseLeadingOption(t *testing.T) {
	prefixes := []string{"-", "--", "--extraintf=rc", ":demux=rawvid", ":sout=#std", "/clipboard", "/config=evil.ini", "normal.mp4", "./clip.mkv"}
	for _, goos := range []string{"darwin", "linux", "windows"} {
		for _, in := range prefixes {
			out := defuseLeadingOption(in, goos)
			if strings.HasPrefix(out, "-") || strings.HasPrefix(out, ":") {
				t.Fatalf("defuseLeadingOption(%q, %q) = %q still starts with option leader", in, goos, out)
			}
			if goos == "windows" && strings.HasPrefix(out, "/") {
				t.Fatalf("defuseLeadingOption(%q, windows) = %q still starts with Windows switch '/'", in, out)
			}
			// Idempotence on already-defused relative paths (except Windows '/' -> '\' which stays '\'):
			out2 := defuseLeadingOption(out, goos)
			if out2 != out {
				t.Fatalf("defuseLeadingOption not idempotent for (%q, %q): %q -> %q", in, goos, out, out2)
			}
		}
	}

	// prepareExternalTarget must reject UNC shares on Windows and control bytes everywhere,
	// while defusing local option-like filenames safely.
	for _, bad := range []string{
		`\\attacker.example\share\movie.mp4`,
		`//attacker.example/share/movie.mp4`,
		"file://attacker.example/share/movie.mp4",
		" https://stream.example/live.m3u8\r\n",
		"-evil\x00.mp4",
	} {
		if got, _, err := prepareExternalTarget(bad, "windows"); err == nil {
			t.Fatalf("prepareExternalTarget(%q, windows) unexpectedly succeeded with %q", bad, got)
		}
	}
	for _, localSwitch := range []string{"--input-slave=evil", ":network-caching=0"} {
		got, isLocal, err := prepareExternalTarget(localSwitch, "linux")
		if err != nil || !isLocal || !strings.HasPrefix(got, "./") {
			t.Fatalf("prepareExternalTarget(%q, linux) = (%q, %v, %v), want ./-prefixed local path", localSwitch, got, isLocal, err)
		}
		gotWin, isLocalWin, errWin := prepareExternalTarget(localSwitch, "windows")
		if errWin != nil || !isLocalWin || !strings.HasPrefix(gotWin, `.\`) {
			t.Fatalf("prepareExternalTarget(%q, windows) = (%q, %v, %v), want .\\-prefixed local path", localSwitch, gotWin, isLocalWin, errWin)
		}
	}
}
