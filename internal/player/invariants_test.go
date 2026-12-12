package player

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"

	"binggantv/internal/model"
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

// TestBFS_NativeMediaObserverOneShot (BFS-1A) exhaustively proves the CE-1.1
// one-shot NativeMediaObservation contract on REAL *Session instances across
// every reachable interleaving of SetNativeMediaObserver, reportNativeMediaObservation
// (Live / Finite / Unknown / Rejected), and Stop(), plus concurrent -race stress
// and CE-1.6 StartNativeProxySession publication race safety.
func TestBFS_NativeMediaObserverOneShot(t *testing.T) {
	type obsStateKey struct {
		stopped      bool
		observerID   uint8 // 0=none, 1=fn1, 2=fn2
		hasFirst     bool
		firstLive    ManifestLiveness
		firstReject  bool
		delivered    bool
		deliveredID  uint8
		deliveredLiv ManifestLiveness
		deliveredRej bool
		deliverCount uint8
		manifestLiv  ManifestLiveness
	}

	observations := []NativeMediaObservation{
		{Liveness: ManifestLivenessLive, Rejected: false},
		{Liveness: ManifestLivenessFinite, Rejected: false},
		{Liveness: ManifestLivenessUnknown, Rejected: false},
		{Liveness: ManifestLivenessUnknown, Rejected: true},
	}

	// Actions:
	// 0: SetNativeMediaObserver(fn1)
	// 1: SetNativeMediaObserver(fn2)
	// 2..5: reportNativeMediaObservation(observations[act-2])
	// 6: Stop()
	runReplay := func(actions []uint8) obsStateKey {
		sess := &Session{ID: "bfs-obs"}
		var (
			mu             sync.Mutex
			deliverCount   uint8
			deliveredID    uint8
			deliveredObs   NativeMediaObservation
			deliveredAfter bool
			stoppedLocal   bool
			observerID     uint8
			hasFirst       bool
			firstObs       NativeMediaObservation
		)
		makeFn := func(id uint8) func(NativeMediaObservation) {
			return func(obs NativeMediaObservation) {
				mu.Lock()
				defer mu.Unlock()
				deliverCount++
				deliveredID = id
				deliveredObs = obs
				if stoppedLocal {
					deliveredAfter = true
				}
			}
		}

		for _, act := range actions {
			switch act {
			case 0, 1:
				id := act + 1
				if !stoppedLocal {
					observerID = id
				}
				sess.SetNativeMediaObserver("https://stream.example/ch.m3u8", makeFn(id))
			case 2, 3, 4, 5:
				obs := observations[act-2]
				if !hasFirst {
					hasFirst = true
					firstObs = obs
				}
				sess.reportNativeMediaObservation(obs)
			case 6:
				stoppedLocal = true
				sess.Stop()
			}
		}

		if deliveredAfter {
			t.Fatalf("invariant violated: callback delivered after Stop() on actions %v", actions)
		}
		if deliverCount > 1 {
			t.Fatalf("invariant violated: double delivery (%d) on actions %v", deliverCount, actions)
		}
		if hasFirst && observerID != 0 && !stoppedLocal && deliverCount != 1 {
			t.Fatalf("CE-1.1 regression: both observer and report occurred before Stop, but deliverCount=%d on actions %v", deliverCount, actions)
		}
		if deliverCount == 1 && deliveredObs != firstObs {
			t.Fatalf("CE-1.1 regression: delivered %+v != first reported %+v on actions %v", deliveredObs, firstObs, actions)
		}

		return obsStateKey{
			stopped:      stoppedLocal,
			observerID:   observerID,
			hasFirst:     hasFirst,
			firstLive:    firstObs.Liveness,
			firstReject:  firstObs.Rejected,
			delivered:    deliverCount > 0,
			deliveredID:  deliveredID,
			deliveredLiv: deliveredObs.Liveness,
			deliveredRej: deliveredObs.Rejected,
			deliverCount: deliverCount,
			manifestLiv:  sess.ManifestLiveness(),
		}
	}

	type node struct{ actions []uint8 }
	const maxDepth = 5
	initKey := runReplay(nil)
	visited := map[obsStateKey]struct{}{initKey: {}}
	queue := []node{{actions: nil}}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if len(cur.actions) >= maxDepth {
			continue
		}
		for act := uint8(0); act < 7; act++ {
			next := make([]uint8, len(cur.actions)+1)
			copy(next, cur.actions)
			next[len(cur.actions)] = act
			key := runReplay(next)
			if _, seen := visited[key]; !seen {
				visited[key] = struct{}{}
				queue = append(queue, node{actions: next})
			}
		}
	}
	if len(visited) < 100 {
		t.Fatalf("unexpectedly small NativeMediaObserver BFS state space: %d", len(visited))
	}
	t.Logf("BFS proven states (BFS-1A NativeMediaObserverOneShot): %d", len(visited))

	// Concurrent -race stress: SetNativeMediaObserver + reportNativeMediaObservation + Stop.
	for i := 0; i < 64; i++ {
		sess := &Session{ID: fmt.Sprintf("race-obs-%d", i)}
		var count atomic.Int32
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			sess.SetNativeMediaObserver("https://stream.example/live.ts", func(obs NativeMediaObservation) {
				count.Add(1)
				// Re-entrant Stop inside callback must never deadlock because s.mu is released!
				if i%4 == 0 {
					sess.Stop()
				}
			})
		}()
		go func() {
			defer wg.Done()
			sess.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessUnknown, Rejected: i%2 == 0})
		}()
		go func() {
			defer wg.Done()
			if i%3 == 0 {
				sess.Stop()
			}
		}()
		wg.Wait()
		if got := count.Load(); got > 1 {
			t.Fatalf("concurrent race delivered %d times (> 1)", got)
		}
		sess.Stop()
	}

	// CE-1.6: StartNativeProxySession must publish RelayMode/nativeHLSPreselect/nativePreferredDPI
	// before registering in RelayServer.sessions (verified under -race).
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=4000000\nhigh.m3u8\n")
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	for i := 0; i < 16; i++ {
		sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
			URL:                origin.URL + "/master.m3u8",
			HLSPreselect:       true,
			PreferredDPI:       DPIHigh,
			DisableSystemProxy: true,
			Timeout:            5 * time.Second,
		})
		if err != nil {
			t.Fatalf("StartNativeProxySession: %v", err)
		}
		if sess.RelayMode != nativeProxyRelayMode || !sess.nativeHLSPreselect || sess.nativePreferredDPI != DPIHigh {
			sess.Stop()
			t.Fatalf("CE-1.6 fields wrong: mode=%q preselect=%v dpi=%q", sess.RelayMode, sess.nativeHLSPreselect, sess.nativePreferredDPI)
		}
		resp, err := http.Get(sess.LocalURL)
		if err == nil {
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		sess.Stop()
	}
}

type bfsTrackedTransport struct {
	id         int
	key        int
	closeCount atomic.Int32
}

func (tr *bfsTrackedTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, nil }
func (tr *bfsTrackedTransport) CloseIdleConnections()                           { tr.closeCount.Add(1) }

// TestBFS_RelayTransportPoolConservation (BFS-1B) exhaustively explores a
// bounded REAL *relayTransportPool (cap=2, keys=3), proving key isolation,
// capacity bound, O(1) LRU structure integrity, zero leaks, and
// CloseIdleConnections() on every evicted/closed transport once refs == 0,
// plus CE-1.4 pooled vs unpooled HLSBlockingReloadClient timeout widening.
func TestBFS_RelayTransportPoolConservation(t *testing.T) {
	type poolKeyState struct {
		closed   bool
		entryCnt uint8
		evictCnt uint8
		inPool   [3]bool  // whether key 0..2 is in p.entries
		lruOrder [2]int8  // MRU..LRU key indices (-1 if empty)
		liveRefs [3]uint8 // active acquired ref handles per key (capped at 2)
	}

	keys := [3]relayTransportKey{
		{proxyURL: "http://p0.test:8080"},
		{proxyURL: "http://p1.test:8080"},
		{proxyURL: "http://p2.test:8080"},
	}

	// Actions:
	// 0..2: getOrCreate(keys[0..2])
	// 3..5: release oldest handle acquired for key 0..2
	// 6:    pool.Close()
	runReplay := func(actions []uint8) (poolKeyState, bool) {
		p := newRelayTransportPool()
		p.maxSize = 2
		var created []*bfsTrackedTransport
		var handles [3][]func()
		var liveRefs [3]uint8
		nextID := 1

		verifyPool := func(step int) {
			p.mu.Lock()
			defer p.mu.Unlock()
			if len(p.entries) > 2 {
				t.Fatalf("step %d: pool entries %d > cap 2", step, len(p.entries))
			}
			if p.closed && len(p.entries) != 0 {
				t.Fatalf("step %d: closed pool still holds %d entries", step, len(p.entries))
			}
			// Verify intrusive LRU doubly-linked list parity with p.entries.
			fwd := 0
			seen := make(map[*relayTransportEntry]bool, len(p.entries))
			for e := p.lruHead; e != nil; e = e.next {
				fwd++
				if seen[e] {
					t.Fatalf("step %d: cycle in pool LRU", step)
				}
				seen[e] = true
				if p.entries[e.key] != e {
					t.Fatalf("step %d: LRU entry missing from entries map", step)
				}
			}
			bwd := 0
			for e := p.lruTail; e != nil; e = e.prev {
				bwd++
			}
			if fwd != len(p.entries) || bwd != len(p.entries) {
				t.Fatalf("step %d: LRU len mismatch fwd=%d bwd=%d map=%d", step, fwd, bwd, len(p.entries))
			}
			// Key isolation: distinct keys in p.entries must own distinct transports.
			rtByKey := make(map[*bfsTrackedTransport]relayTransportKey, len(p.entries))
			for k, e := range p.entries {
				tr := e.transport.(*bfsTrackedTransport)
				if prev, dup := rtByKey[tr]; dup && prev != k {
					t.Fatalf("step %d: transport shared across keys %+v and %+v", step, prev, k)
				}
				rtByKey[tr] = k
			}
		}

		for step, act := range actions {
			switch {
			case act <= 2:
				k := int(act)
				if liveRefs[k] >= 2 {
					return poolKeyState{}, false
				}
				rt, _, rel, err := p.getOrCreate(keys[k], func() (http.RoundTripper, error) {
					tr := &bfsTrackedTransport{id: nextID, key: k}
					nextID++
					created = append(created, tr)
					return tr, nil
				})
				if err != nil {
					t.Fatalf("getOrCreate: %v", err)
				}
				if rt.(*bfsTrackedTransport).key != k {
					t.Fatalf("key isolation violated: got transport for key %d, want %d", rt.(*bfsTrackedTransport).key, k)
				}
				handles[k] = append(handles[k], rel)
				liveRefs[k]++
			case act <= 5:
				k := int(act - 3)
				if len(handles[k]) == 0 {
					return poolKeyState{}, false
				}
				rel := handles[k][0]
				handles[k] = handles[k][1:]
				liveRefs[k]--
				rel()
				rel() // idempotency check!
			case act == 6:
				if p.closed {
					return poolKeyState{}, false
				}
				p.Close()
			}
			verifyPool(step)
		}

		p.mu.Lock()
		st := poolKeyState{
			closed:   p.closed,
			entryCnt: uint8(len(p.entries)),
			evictCnt: uint8(len(p.evicted)),
			lruOrder: [2]int8{-1, -1},
			liveRefs: liveRefs,
		}
		for k := range 3 {
			_, st.inPool[k] = p.entries[keys[k]]
		}
		idx := 0
		for e := p.lruHead; e != nil && idx < 2; e = e.next {
			st.lruOrder[idx] = int8(e.transport.(*bfsTrackedTransport).key)
			idx++
		}
		p.mu.Unlock()

		// Conservation check: finish releasing all handles + Close -> EVERY created transport must be closed!
		for k := range 3 {
			for _, rel := range handles[k] {
				rel()
			}
		}
		p.Close()
		p.mu.Lock()
		remEntries, remEvicted := len(p.entries), len(p.evicted)
		p.mu.Unlock()
		if remEntries != 0 || remEvicted != 0 {
			t.Fatalf("leak after teardown: entries=%d evicted=%d on actions %v", remEntries, remEvicted, actions)
		}
		for _, tr := range created {
			if tr.closeCount.Load() == 0 {
				t.Fatalf("conservation violated: transport id=%d (key=%d) never had CloseIdleConnections called on actions %v", tr.id, tr.key, actions)
			}
		}
		return st, true
	}

	type node struct{ actions []uint8 }
	const maxDepth = 6
	initState, _ := runReplay(nil)
	visited := map[poolKeyState]struct{}{initState: {}}
	queue := []node{{actions: nil}}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if len(cur.actions) >= maxDepth {
			continue
		}
		for act := uint8(0); act < 7; act++ {
			next := make([]uint8, len(cur.actions)+1)
			copy(next, cur.actions)
			next[len(cur.actions)] = act
			st, valid := runReplay(next)
			if !valid {
				continue
			}
			if _, seen := visited[st]; !seen {
				visited[st] = struct{}{}
				queue = append(queue, node{actions: next})
			}
		}
	}
	if len(visited) < 100 {
		t.Fatalf("unexpectedly small RelayTransportPool BFS state space: %d", len(visited))
	}
	t.Logf("BFS proven states (BFS-1B RelayTransportPoolConservation): %d", len(visited))

	// CE-1.4: pooled buildStreamHTTPClientPairPooled must widen ResponseHeaderTimeout < 20s
	// identically to unpooled even when opts.Timeout == 0.
	baseClient, err := source.NewHTTPClient(5*time.Second, source.ProxyConfig{})
	if err != nil {
		t.Fatalf("source.NewHTTPClient: %v", err)
	}
	if baseTr := baseHTTPTransport(baseClient.Transport); baseTr == nil {
		t.Fatal("expected *http.Transport inside source.NewHTTPClient")
	} else {
		baseTr.ResponseHeaderTimeout = 4 * time.Second
	}
	pool := newRelayTransportPool()
	defer pool.Close()

	opts := StreamOptions{
		URL:        "https://origin.example.test/live.m3u8",
		Timeout:    0,
		HTTPClient: baseClient,
	}
	pClient, relC, pBlocking, relB, err := buildStreamHTTPClientPairPooled(opts, pool)
	if err != nil {
		t.Fatalf("pooled buildStreamHTTPClientPairPooled: %v", err)
	}
	defer func() {
		if relC != nil {
			relC()
		}
		if relB != nil {
			relB()
		}
	}()
	uClient, uRelC, uBlocking, uRelB, err := buildStreamHTTPClientPairPooled(opts, nil)
	if err != nil {
		t.Fatalf("unpooled buildStreamHTTPClientPairPooled: %v", err)
	}
	defer func() {
		if uRelC != nil {
			uRelC()
		}
		if uRelB != nil {
			uRelB()
		}
	}()

	pBaseTr := baseHTTPTransport(pClient.Transport)
	pBlockTr := baseHTTPTransport(pBlocking.Transport)
	uBlockTr := baseHTTPTransport(uBlocking.Transport)
	if pBaseTr == nil || pBlockTr == nil || uBlockTr == nil {
		t.Fatalf("missing base *http.Transport: pooledBase=%v pooledBlock=%v unpooledBlock=%v", pBaseTr, pBlockTr, uBlockTr)
	}
	if pBaseTr.ResponseHeaderTimeout != 4*time.Second {
		t.Fatalf("pooled base ResponseHeaderTimeout = %v, want 4s", pBaseTr.ResponseHeaderTimeout)
	}
	if pBlockTr.ResponseHeaderTimeout < 20*time.Second || pBlockTr.ResponseHeaderTimeout != uBlockTr.ResponseHeaderTimeout {
		t.Fatalf("CE-1.4 regression: pooled blocking ResponseHeaderTimeout = %v, unpooled = %v (want >= 20s)",
			pBlockTr.ResponseHeaderTimeout, uBlockTr.ResponseHeaderTimeout)
	}
	_ = uClient
}

// TestProp_SyntheticRangeLiveExclusionAndSteeringDataURI (Exhaustive-1C) proves:
// 1) CE-1.3 exhaustive truth table: !(isLiveRaw && shouldSynthesizeUnknownLengthRange(...))
//    plus end-to-end HTTP proxy test on gzipped live ICY/TS/FLV/ADTS streams;
// 2) CE-1.2 property + end-to-end test proving inline data: EXT-X-CONTENT-STEERING
//    RELOAD-URI is rewritten through the relay proxy or rejected on SSRF/bad scheme/duplicate key.
func TestProp_SyntheticRangeLiveExclusionAndSteeringDataURI(t *testing.T) {
	// 1. Exhaustive truth table over all predicate inputs.
	checked := 0
	for _, isLiveRaw := range []bool{false, true} {
		for _, isFiniteBinary := range []bool{false, true} {
			for _, contentLen := range []int64{-1, 0, 1, 4096} {
				for _, wireLen := range []int64{-1, 0, 1, 4096} {
					synth := shouldSynthesizeUnknownLengthRange(isLiveRaw, isFiniteBinary, contentLen, wireLen)
					if isLiveRaw && synth {
						t.Fatalf("CE-1.3 violated: isLiveRaw=true synthesized 206 (finite=%v cl=%d wire=%d)", isFiniteBinary, contentLen, wireLen)
					}
					if contentLen >= 0 && synth {
						t.Fatalf("unknown-length range synthesized with known contentLen=%d", contentLen)
					}
					checked++
				}
			}
		}
	}
	t.Logf("Exhaustive-1C truth table verified %d combinations", checked)

	// End-to-end CE-1.3: gzipped live ICY/TS/FLV/ADTS stream with wire Content-Length > 0
	// requested with Range: bytes=0-1 must NEVER emit 206 Partial Content or Accept-Ranges: bytes.
	t.Run("CE-1.3 gzipped live streams never emit synthetic 206", func(t *testing.T) {
		liveCases := []struct {
			name        string
			contentType string
			icyName     string
			payload     []byte
		}{
			{"icy-aac", "audio/aac", "Live Radio", append([]byte{0xff, 0xf1, 0x50, 0x80}, bytes.Repeat([]byte{0x11}, 512)...)},
			{"mpegts", "video/mp2t", "", append([]byte{0x47, 0x40, 0x00, 0x10}, bytes.Repeat([]byte{0x00}, 560)...)},
			{"flv", "video/x-flv", "", append([]byte{'F', 'L', 'V', 1, 5, 0, 0, 0, 9}, bytes.Repeat([]byte{0x22}, 512)...)},
		}
		for _, tc := range liveCases {
			wire := testmedia.GzipPayload(t, tc.payload, 0, "")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				if tc.icyName != "" {
					w.Header().Set("Icy-Name", tc.icyName)
				}
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Length", strconv.Itoa(len(wire)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(wire)
			}))
			relay := NewRelayServer(false)
			sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
				URL:                srv.URL + "/live",
				DisableSystemProxy: true,
				Timeout:            5 * time.Second,
			})
			if err != nil {
				relay.Close()
				srv.Close()
				t.Fatalf("%s StartNativeProxySession: %v", tc.name, err)
			}
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
			req.Header.Set("Range", "bytes=0-1")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				sess.Stop()
				relay.Close()
				srv.Close()
				t.Fatalf("%s GET: %v", tc.name, err)
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusPartialContent || resp.Header.Get("Accept-Ranges") == "bytes" {
				sess.Stop()
				relay.Close()
				srv.Close()
				t.Fatalf("CE-1.3 regression (%s): got status=%d Accept-Ranges=%q on gzipped live stream",
					tc.name, resp.StatusCode, resp.Header.Get("Accept-Ranges"))
			}
			sess.Stop()
			relay.Close()
			srv.Close()
		}
	})

	// 2. CE-1.2: Inline data: EXT-X-CONTENT-STEERING RELOAD-URI SSRF + proxy rewrite property test.
	t.Run("CE-1.2 inline data steering RELOAD-URI rewritten or SSRF-rejected", func(t *testing.T) {
		pubBase, _ := url.Parse("https://origin.example.test/dir/master.m3u8")
		pubSess := &Session{
			ID:          "pub-inline-steer",
			OriginalURL: pubBase.String(),
		}

		// Disallowed SSRF / bad-scheme / duplicate-key / non-string RELOAD-URI payloads MUST be rejected
		// in BOTH resolveHLSContentSteeringTag AND rewritePlaylistBounded!
		badPayloads := []string{
			`{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["A"],"RELOAD-URI":"http://127.0.0.1/secret.json"}`,
			`{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["A"],"RELOAD-URI":"http://[::1]/secret.json"}`,
			`{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["A"],"RELOAD-URI":"http://169.254.169.254/latest/meta-data"}`,
			`{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["A"],"RELOAD-URI":"http://10.0.0.5/internal.json"}`,
			`{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["A"],"RELOAD-URI":"file:///etc/passwd"}`,
			`{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["A"],"RELOAD-URI":"javascript:alert(1)"}`,
			`{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["A"],"RELOAD-URI":"data:application/json,{}"}`,
			`{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["A"],"RELOAD-URI":12345}`,
			`{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["A"],"RELOAD-URI":null}`,
			`{"VERSION":1,"RELOAD-URI":"http://127.0.0.1/smuggled","RELOAD-URI":"https://origin.example.test/ok.json"}`,
		}
		for i, payload := range badPayloads {
			for _, asBase64 := range []bool{true, false} {
				var dataURI string
				if asBase64 {
					dataURI = "data:application/vnd.apple.steering-list;base64," + base64.StdEncoding.EncodeToString([]byte(payload))
				} else {
					dataURI = "data:application/json," + url.PathEscape(payload)
				}
				tag := `#EXT-X-CONTENT-STEERING:SERVER-URI="` + dataURI + `",PATHWAY-ID="A"`
				if _, err := resolveHLSContentSteeringTag(tag, pubBase, source.MaxExpandedHLSPlaylistBytes, false); !errors.Is(err, source.ErrHLSDisallowedURI) {
					t.Fatalf("bad[%d] b64=%v: resolveHLSContentSteeringTag err=%v, want ErrHLSDisallowedURI", i, asBase64, err)
				}
				playlist := "#EXTM3U\n" + tag + "\n#EXT-X-STREAM-INF:BANDWIDTH=1000000,PATHWAY-ID=\"A\"\nhttps://origin.example.test/a.m3u8\n"
				if _, err := pubSess.rewritePlaylistBounded(playlist, pubBase, source.HLSVariables{}); !errors.Is(err, source.ErrHLSDisallowedURI) {
					t.Fatalf("bad[%d] b64=%v: rewritePlaylistBounded err=%v, want ErrHLSDisallowedURI", i, asBase64, err)
				}
			}
		}

		// Valid inline data: steering manifest WITH public/relative RELOAD-URI MUST rewrite RELOAD-URI
		// to a relay-proxied /proxy/<id>/steer.json?t=... URL and NEVER leave the raw upstream URL!
		for _, asBase64 := range []bool{true, false} {
			goodJSON := `{"VERSION":1,"TTL":300,"PATHWAY-PRIORITY":["B","A"],"RELOAD-URI":"next/steer.json?k=1","X-EXTRA":"keep"}`
			var dataURI string
			if asBase64 {
				dataURI = "data:application/vnd.apple.steering-list;base64," + base64.StdEncoding.EncodeToString([]byte(goodJSON))
			} else {
				dataURI = "data:application/json," + url.PathEscape(goodJSON)
			}
			playlist := "#EXTM3U\n#EXT-X-CONTENT-STEERING:SERVER-URI=\"" + dataURI + "\",PATHWAY-ID=\"A\"\n#EXT-X-STREAM-INF:BANDWIDTH=1000000,PATHWAY-ID=\"A\"\nhttps://origin.example.test/a.m3u8\n"
			out, err := pubSess.rewritePlaylistBounded(playlist, pubBase, source.HLSVariables{})
			if err != nil {
				t.Fatalf("good b64=%v rewritePlaylistBounded err=%v", asBase64, err)
			}
			if strings.Contains(out, "next/steer.json") {
				t.Fatalf("raw RELOAD-URI leaked into rewritten playlist:\n%s", out)
			}
			var steeringURI string
			for line := range strings.SplitSeq(out, "\n") {
				if strings.HasPrefix(line, "#EXT-X-CONTENT-STEERING:") {
					steeringURI = source.ParseHLSAttrList(line[len("#EXT-X-CONTENT-STEERING:"):])["SERVER-URI"]
				}
			}
			if !isHLSDataURI(steeringURI) {
				t.Fatalf("expected rewritten data: URI, got %q", steeringURI)
			}
			_, _, decoded, err := parseHLSContentSteeringDataURI(steeringURI)
			if err != nil {
				t.Fatalf("re-encoded data URI invalid: %v (%q)", err, steeringURI)
			}
			var parsed map[string]any
			if err := json.Unmarshal(decoded, &parsed); err != nil {
				t.Fatalf("decoded JSON invalid: %v", err)
			}
			reloadStr, _ := parsed["RELOAD-URI"].(string)
			if !strings.HasPrefix(reloadStr, "/proxy/pub-inline-steer/steer.json?t=") {
				t.Fatalf("rewritten inline RELOAD-URI = %q, want /proxy/pub-inline-steer/steer.json?t=...", reloadStr)
			}
			if parsed["X-EXTRA"] != "keep" {
				t.Fatalf("unknown JSON field dropped: %+v", parsed)
			}
		}

		// End-to-end relay check: fetching the rewritten RELOAD-URI inside an inline data: manifest
		// routes cleanly through the relay to the upstream steering server!
		var reloadHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/master.m3u8":
				inline := `{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["A"],"RELOAD-URI":"/steer-v2.json"}`
				uri := "data:application/vnd.apple.steering-list;base64," + base64.StdEncoding.EncodeToString([]byte(inline))
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-CONTENT-STEERING:SERVER-URI=\""+uri+"\",PATHWAY-ID=\"A\"\n#EXT-X-STREAM-INF:BANDWIDTH=1000000,PATHWAY-ID=\"A\"\n/v.m3u8\n")
			case "/steer-v2.json":
				reloadHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"VERSION":1,"TTL":120,"PATHWAY-PRIORITY":["A"]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		relay := NewRelayServer(false)
		defer relay.Close()
		sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
			URL:                srv.URL + "/master.m3u8",
			DisableSystemProxy: true,
			Timeout:            5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()
		resp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("master status = %d", resp.StatusCode)
		}
		var dataURI string
		for line := range strings.SplitSeq(string(body), "\n") {
			if strings.HasPrefix(line, "#EXT-X-CONTENT-STEERING:") {
				dataURI = source.ParseHLSAttrList(line[len("#EXT-X-CONTENT-STEERING:"):])["SERVER-URI"]
			}
		}
		_, _, decoded, err := parseHLSContentSteeringDataURI(dataURI)
		if err != nil {
			t.Fatalf("parseHLSContentSteeringDataURI: %v", err)
		}
		var obj map[string]any
		_ = json.Unmarshal(decoded, &obj)
		reloadRel, _ := obj["RELOAD-URI"].(string)
		localBase, _ := url.Parse(sess.LocalURL)
		reloadURL, _ := localBase.Parse(reloadRel)
		rResp, err := http.Get(reloadURL.String() + "&_HLS_pathway=A")
		if err != nil {
			t.Fatal(err)
		}
		rBody, _ := io.ReadAll(rResp.Body)
		_ = rResp.Body.Close()
		if rResp.StatusCode != http.StatusOK || reloadHits.Load() != 1 || !strings.Contains(string(rBody), `"TTL":120`) {
			t.Fatalf("proxied inline RELOAD-URI failed: status=%d hits=%d body=%q", rResp.StatusCode, reloadHits.Load(), rBody)
		}
	})
}

// TestProp_SessionPreOpenProbeStatefulConcurrency (P2) exercises real *Session
// and *RelayServer under randomized concurrent pre-open probe, LL-HLS directive
// retirement, single-owner Range spooling, playback handoff, and Stop() teardown.
func TestProp_SessionPreOpenProbeStatefulConcurrency(t *testing.T) {
	t.Run("LL-HLS directive retires pre-open manifest cache", func(t *testing.T) {
		var msn atomic.Int32
		msn.Store(1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cur := msn.Load()
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXTINF:4.0,\nseg%d.ts\n", cur, cur)
		}))
		defer srv.Close()

		relay := NewRelayServer(false)
		defer relay.Close()
		sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
			URL:                srv.URL + "/live.m3u8",
			DisableSystemProxy: true,
			Timeout:            5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		sess.BeginPreOpenProbe()
		r1, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		b1, _ := io.ReadAll(r1.Body)
		_ = r1.Body.Close()
		if !strings.Contains(string(b1), "#EXT-X-MEDIA-SEQUENCE:1") {
			t.Fatalf("probe body = %q, want MSN 1", b1)
		}
		sess.EndPreOpenProbe()

		// Origin advances to MSN 2; LL-HLS directive MUST bypass & retire MSN 1 cache!
		msn.Store(2)
		r2, err := http.Get(sess.LocalURL + "&_HLS_msn=2")
		if err != nil {
			t.Fatal(err)
		}
		b2, _ := io.ReadAll(r2.Body)
		_ = r2.Body.Close()
		if !strings.Contains(string(b2), "#EXT-X-MEDIA-SEQUENCE:2") {
			t.Fatalf("directive body = %q, want MSN 2", b2)
		}
		// Follow-up plain GET must NEVER regress back to cached MSN 1!
		r3, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		b3, _ := io.ReadAll(r3.Body)
		_ = r3.Body.Close()
		if !strings.Contains(string(b3), "#EXT-X-MEDIA-SEQUENCE:2") {
			t.Fatalf("follow-up GET regressed to stale manifest: %q", b3)
		}
	})

	t.Run("single-owner Range spool + playback handoff + concurrent Stop", func(t *testing.T) {
		payload := make([]byte, 32<<10)
		copy(payload, []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'})
		for i := 12; i < len(payload); i++ {
			payload[i] = byte((i*13 + 5) & 0xff)
		}
		var upstreamHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			for off := 0; off < len(payload); off += 2048 {
				_, _ = w.Write(payload[off:min(len(payload), off+2048)])
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
		}))
		defer srv.Close()

		relay := NewRelayServer(false)
		defer relay.Close()
		for trial := 0; trial < 8; trial++ {
			upstreamHits.Store(0)
			sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
				URL:                srv.URL + "/vod.mp4",
				DisableSystemProxy: true,
				Timeout:            5 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			sess.BeginPreOpenProbe()
			pResp, err := http.Get(sess.LocalURL)
			if err != nil {
				sess.Stop()
				t.Fatal(err)
			}
			_, _ = io.ReadAll(pResp.Body)
			_ = pResp.Body.Close()
			sess.EndPreOpenProbe()

			// Concurrent bounded Range probes sharing the parked single-owner spool.
			var wg sync.WaitGroup
			for _, rngHdr := range []string{"bytes=0-1", "bytes=0-4095", "bytes=0-12287"} {
				wg.Add(1)
				go func(rh string) {
					defer wg.Done()
					req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
					req.Header.Set("Range", rh)
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						return
					}
					got, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if resp.StatusCode == http.StatusPartialContent && len(got) > 0 && !bytes.Equal(got, payload[:len(got)]) {
						t.Errorf("trial %d range %s prefix corruption", trial, rh)
					}
				}(rngHdr)
			}
			wg.Wait()

			if trial%2 == 0 {
				// Full playback GET claims the exact same single upstream response!
				fullResp, err := http.Get(sess.LocalURL)
				if err != nil {
					sess.Stop()
					t.Fatal(err)
				}
				got, err := io.ReadAll(fullResp.Body)
				_ = fullResp.Body.Close()
				if err != nil || !bytes.Equal(got, payload) {
					sess.Stop()
					t.Fatalf("trial %d full playback mismatch: err=%v len=%d want=%d", trial, err, len(got), len(payload))
				}
				if hits := upstreamHits.Load(); hits != 1 {
					sess.Stop()
					t.Fatalf("trial %d upstream hits = %d, want 1 (single-use preservation)", trial, hits)
				}
				sess.Stop()
			} else {
				// Concurrent Stop() while a full GET may race with teardown.
				var stopWG sync.WaitGroup
				stopWG.Add(2)
				go func() {
					defer stopWG.Done()
					resp, err := http.Get(sess.LocalURL)
					if err == nil {
						_, _ = io.ReadAll(resp.Body)
						_ = resp.Body.Close()
					}
				}()
				go func() {
					defer stopWG.Done()
					sess.Stop()
				}()
				stopWG.Wait()
			}
		}
	})
}

func refBitByBitMPEG2CRC32(data []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for range 8 {
			if (crc & 0x80000000) != 0 {
				crc = (crc << 1) ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func buildSyntheticTSPacket(pid uint16, pusi bool, payload []byte) []byte {
	pkt := make([]byte, 188)
	for i := range pkt {
		pkt[i] = 0xFF
	}
	pkt[0] = 0x47
	pkt[1] = byte((pid >> 8) & 0x1F)
	if pusi {
		pkt[1] |= 0x40
	}
	pkt[2] = byte(pid & 0xFF)
	pkt[3] = 0x10 // payload only
	copy(pkt[4:], payload)
	return pkt
}

func buildSyntheticPATPacket(programNum, pmtPID uint16) []byte {
	// pointer_field=0, table_id=0x00, section_length=13
	sec := []byte{
		0x00,       // table_id = PAT
		0xB0, 0x0D, // section_syntax_indicator=1, section_length=13
		0x00, 0x01, // transport_stream_id
		0xC1,       // version 0, current_next=1
		0x00, 0x00, // section_number, last_section_number
		byte(programNum >> 8), byte(programNum),
		0xE0 | byte((pmtPID>>8)&0x1F), byte(pmtPID),
	}
	crc := mpeg2CRC32(sec)
	sec = binary.BigEndian.AppendUint32(sec, crc)
	payload := append([]byte{0x00}, sec...)
	return buildSyntheticTSPacket(0x0000, true, payload)
}

func buildSyntheticPMTPacket(pmtPID, programNum uint16, esList []struct {
	streamType byte
	pid        uint16
}) []byte {
	secLen := 9 + len(esList)*5 + 4
	sec := []byte{
		0x02, // table_id = PMT
		0xB0 | byte((secLen>>8)&0x0F), byte(secLen),
		byte(programNum >> 8), byte(programNum),
		0xC1,
		0x00, 0x00,
		0xE1, 0x00, // PCR_PID
		0xF0, 0x00, // program_info_length = 0
	}
	for _, es := range esList {
		sec = append(sec,
			es.streamType,
			0xE0|byte((es.pid>>8)&0x1F), byte(es.pid),
			0xF0, 0x00, // ES_info_length = 0
		)
	}
	crc := mpeg2CRC32(sec)
	sec = binary.BigEndian.AppendUint32(sec, crc)
	payload := append([]byte{0x00}, sec...)
	return buildSyntheticTSPacket(pmtPID, true, payload)
}

// FuzzInspectMPEGTSAudioOnly (P3) fuzzes the pure-Go MPEG-TS PSI parser and
// audio-only classifier to guarantee panic-free bounded execution on arbitrary inputs.
func FuzzInspectMPEGTSAudioOnly(f *testing.F) {
	type esDef = struct {
		streamType byte
		pid        uint16
	}
	audioTS := bytes.Join([][]byte{
		buildSyntheticPATPacket(1, 0x100),
		buildSyntheticPMTPacket(0x100, 1, []esDef{{0x0F, 0x101}}),
		buildSyntheticTSPacket(0x101, true, []byte{0x00, 0x00, 0x01, 0xC0}),
	}, nil)
	avTS := bytes.Join([][]byte{
		buildSyntheticPATPacket(1, 0x100),
		buildSyntheticPMTPacket(0x100, 1, []esDef{{0x1B, 0x101}, {0x0F, 0x102}}),
		buildSyntheticTSPacket(0x101, true, []byte{0x00, 0x00, 0x01, 0xE0}),
		buildSyntheticTSPacket(0x102, true, []byte{0x00, 0x00, 0x01, 0xC0}),
	}, nil)
	f.Add(audioTS)
	f.Add(avTS)
	f.Add([]byte("not an mpeg-ts stream"))
	f.Add(make([]byte, 188))

	f.Fuzz(func(t *testing.T, raw []byte) {
		audioOnly, ok := inspectMPEGTSAudioOnly(bytes.NewReader(raw))
		if audioOnly && !ok {
			t.Fatal("inspectMPEGTSAudioOnly returned audioOnly=true with ok=false")
		}
	})
}

// TestProp_MPEGTSAudioOnlyAndProgramSelection (P3) verifies:
// 1) slicing-by-4 mpeg2CRC32 matches bit-by-bit oracle across 200 random slices;
// 2) synthetic PAT/PMT MPEG-TS inspection for audio-only, A/V, private ES, and corrupt CRC;
// 3) randomized multi-programme selectMPEGTSVideoProgram selection & tie-breaking.
func TestProp_MPEGTSAudioOnlyAndProgramSelection(t *testing.T) {
	rng := rand.New(rand.NewPCG(13818, 1))
	for i := 0; i < 200; i++ {
		n := rng.IntN(513)
		buf := make([]byte, n)
		for j := range buf {
			buf[j] = byte(rng.IntN(256))
		}
		got := mpeg2CRC32(buf)
		want := refBitByBitMPEG2CRC32(buf)
		if got != want {
			t.Fatalf("mpeg2CRC32 mismatch on len=%d: got 0x%08x, want 0x%08x", n, got, want)
		}
		withCRC := binary.BigEndian.AppendUint32(buf, got)
		if rem := mpeg2CRC32(withCRC); rem != 0 {
			t.Fatalf("mpeg2CRC32(data||crc) = 0x%08x, want 0", rem)
		}
	}

	type esDef = struct {
		streamType byte
		pid        uint16
	}
	audioTypes := []byte{0x03, 0x04, 0x0F, 0x11, 0x81, 0x82, 0x86, 0x87}
	videoTypes := []byte{0x01, 0x02, 0x1B, 0x24}
	for trial := 0; trial < 40; trial++ {
		progNum := uint16(1 + rng.IntN(20))
		pmtPID := uint16(0x100 + rng.IntN(0x100))
		aPID := uint16(0x300 + rng.IntN(0x100))
		vPID := uint16(0x500 + rng.IntN(0x100))
		aType := audioTypes[rng.IntN(len(audioTypes))]
		vType := videoTypes[rng.IntN(len(videoTypes))]

		// Audio-only TS -> (true, true)
		audioOnlyStream := bytes.Join([][]byte{
			buildSyntheticPATPacket(progNum, pmtPID),
			buildSyntheticPMTPacket(pmtPID, progNum, []esDef{{aType, aPID}}),
			buildSyntheticTSPacket(aPID, true, []byte{0x00, 0x00, 0x01, 0xC0}),
		}, nil)
		if ao, ok := inspectMPEGTSAudioOnly(bytes.NewReader(audioOnlyStream)); !ao || !ok {
			t.Fatalf("trial %d audio-only (type=0x%02x) = (%v, %v), want (true, true)", trial, aType, ao, ok)
		}

		// Audio+Video TS -> (false, true)
		avStream := bytes.Join([][]byte{
			buildSyntheticPATPacket(progNum, pmtPID),
			buildSyntheticPMTPacket(pmtPID, progNum, []esDef{{vType, vPID}, {aType, aPID}}),
			buildSyntheticTSPacket(vPID, true, []byte{0x00, 0x00, 0x01, 0xE0}),
			buildSyntheticTSPacket(aPID, true, []byte{0x00, 0x00, 0x01, 0xC0}),
		}, nil)
		if ao, ok := inspectMPEGTSAudioOnly(bytes.NewReader(avStream)); ao || !ok {
			t.Fatalf("trial %d A/V (v=0x%02x a=0x%02x) = (%v, %v), want (false, true)", trial, vType, aType, ao, ok)
		}

		// Private/unrecognized ES type (0x06) -> ok=false (must fall back to ffprobe!)
		privStream := bytes.Join([][]byte{
			buildSyntheticPATPacket(progNum, pmtPID),
			buildSyntheticPMTPacket(pmtPID, progNum, []esDef{{0x06, vPID}, {aType, aPID}}),
			buildSyntheticTSPacket(aPID, true, []byte{0x00, 0x00, 0x01, 0xC0}),
		}, nil)
		if ao, ok := inspectMPEGTSAudioOnly(bytes.NewReader(privStream)); ao || ok {
			t.Fatalf("trial %d private ES = (%v, %v), want (false, false)", trial, ao, ok)
		}

		// Corrupt PMT CRC -> ok=false
		corrupt := slices.Clone(audioOnlyStream)
		corrupt[188+10] ^= 0xFF
		if ao, ok := inspectMPEGTSAudioOnly(bytes.NewReader(corrupt)); ao || ok {
			t.Fatalf("trial %d corrupt CRC = (%v, %v), want (false, false)", trial, ao, ok)
		}
	}

	// Randomized multi-programme selectMPEGTSVideoProgram PBT.
	for trial := 0; trial < 80; trial++ {
		numProgs := 2 + rng.IntN(4)
		var progs []map[string]any
		wantProgID := int64(-1)
		wantArea := int64(-1)
		wantIndex := int64(math.MaxInt64)
		wantVideoPos := -1
		streamIdx := 0

		for p := 0; p < numProgs; p++ {
			pid := int64(100 + p)
			var streams []map[string]any
			vPos := 0
			numStreams := 1 + rng.IntN(4)
			for s := 0; s < numStreams; s++ {
				idx := int64(streamIdx)
				streamIdx++
				if rng.IntN(3) == 0 {
					streams = append(streams, map[string]any{"index": idx, "codec_type": "audio", "codec_name": "aac"})
					continue
				}
				attached := rng.IntN(5) == 0
				w := int64([]int{0, 640, 1280, 1920, 3840}[rng.IntN(5)])
				h := int64([]int{0, 360, 720, 1080, 2160}[rng.IntN(5)])
				streams = append(streams, map[string]any{
					"index":       idx,
					"codec_type":  "video",
					"codec_name":  "h264",
					"width":       w,
					"height":      h,
					"disposition": map[string]any{"attached_pic": attached},
				})
				curVPos := vPos
				vPos++
				if !attached {
					area := int64(0)
					if w > 0 && h > 0 {
						area = w * h
					}
					if area > wantArea || (area == wantArea && idx < wantIndex) {
						wantArea = area
						wantIndex = idx
						wantProgID = pid
						wantVideoPos = curVPos
					}
				}
			}
			progs = append(progs, map[string]any{"program_id": pid, "streams": streams})
		}
		raw, _ := json.Marshal(map[string]any{"programs": progs})
		doc := ojson.ParseBytes(raw)
		sel, _, _, ok := selectMPEGTSVideoProgram(doc.Get("programs").Array())
		if wantProgID < 0 {
			if ok {
				t.Fatalf("trial %d: expected no video program, got %+v", trial, sel)
			}
			continue
		}
		if !ok || !sel.set || sel.id != wantProgID || sel.videoPos != wantVideoPos {
			t.Fatalf("trial %d: selectMPEGTSVideoProgram = (%+v, %v), want (id=%d, videoPos=%d)",
				trial, sel, ok, wantProgID, wantVideoPos)
		}
	}
}

// TestProp_HLSContentSteeringAndManifestLiveness (P4) verifies randomized
// forwardHLSSteeringQuery (never leaking relay token t), clampLocalHLSTargetDuration
// parity with a line-splitting reference oracle, and randomized HLS/DASH liveness.
func TestProp_HLSContentSteeringAndManifestLiveness(t *testing.T) {
	rng := rand.New(rand.NewPCG(8216, 4))

	// 1. forwardHLSSteeringQuery preserves origin params & forwards _HLS_* while never leaking "t".
	for i := 0; i < 100; i++ {
		target, _ := url.Parse("https://cdn.example/steer.json?origin=keep&_HLS_pathway=OLD")
		incoming := url.Values{
			"t":               {"secret-relay-token"},
			"other":           {"ignore-me"},
			"_HLS_pathway":    {fmt.Sprintf("CDN-%d", rng.IntN(5))},
			"_HLS_throughput": {strconv.Itoa(500000 + rng.IntN(5000000))},
		}
		forwardHLSSteeringQuery(target, incoming)
		q := target.Query()
		if q.Has("t") || q.Has("other") {
			t.Fatalf("iter %d: leaked non-_HLS_ query param in %q", i, target.RawQuery)
		}
		if q.Get("origin") != "keep" {
			t.Fatalf("iter %d: dropped origin param in %q", i, target.RawQuery)
		}
		if q.Get("_HLS_pathway") != incoming.Get("_HLS_pathway") || q.Get("_HLS_throughput") != incoming.Get("_HLS_throughput") {
			t.Fatalf("iter %d: _HLS_* params mismatch in %q", i, target.RawQuery)
		}
	}

	// 2. Differential oracle test for #21a optimized clampLocalHLSTargetDuration.
	refClamp := func(text string) string {
		const prefix = "#EXT-X-TARGETDURATION:"
		if !strings.Contains(text, prefix) {
			return text
		}
		lines := strings.SplitAfter(text, "\n")
		changed := false
		for i, rawLine := range lines {
			lineEnd := ""
			line := rawLine
			if strings.HasSuffix(line, "\r\n") {
				lineEnd = "\r\n"
				line = strings.TrimSuffix(line, "\r\n")
			} else if strings.HasSuffix(line, "\n") {
				lineEnd = "\n"
				line = strings.TrimSuffix(line, "\n")
			}
			trimmed := strings.TrimSpace(line)
			if rest, ok := strings.CutPrefix(trimmed, prefix); ok {
				if dur, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil && dur <= 0 {
					lines[i] = prefix + "1" + lineEnd
					changed = true
				}
			}
		}
		if !changed {
			return text
		}
		return strings.Join(lines, "")
	}
	durs := []string{"0", "-1", "-42", " 0 ", "1", "4", "10", "abc", "", "00"}
	eols := []string{"\n", "\r\n", ""}
	leads := []string{"", "  ", "\t", "#comment "}
	for i := 0; i < 200; i++ {
		eol := eols[rng.IntN(2)]
		var sb strings.Builder
		sb.WriteString("#EXTM3U" + eol)
		tags := 1 + rng.IntN(3)
		for k := 0; k < tags; k++ {
			sb.WriteString(leads[rng.IntN(len(leads))] + "#EXT-X-TARGETDURATION:" + durs[rng.IntN(len(durs))] + eol)
			sb.WriteString("#EXTINF:4.0," + eol + "seg" + strconv.Itoa(k) + ".ts" + eols[rng.IntN(len(eols))])
		}
		in := sb.String()
		got := clampLocalHLSTargetDuration(in)
		want := refClamp(in)
		if got != want {
			t.Fatalf("iter %d: clampLocalHLSTargetDuration mismatch:\nin:  %q\ngot: %q\nwant:%q", i, in, got, want)
		}
	}

	// 3. Randomized HLS/DASH manifest liveness classification.
	for i := 0; i < 60; i++ {
		hasEnd := rng.IntN(2) == 1
		hasVOD := rng.IntN(2) == 1
		var pl strings.Builder
		pl.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:4\n")
		if hasVOD {
			pl.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
		}
		pl.WriteString("#EXTINF:4.0,\nseg0.ts\n")
		if hasEnd {
			pl.WriteString("#EXT-X-ENDLIST\n")
		}
		sess := &Session{}
		sess.recordHLSManifestLiveness(pl.String())
		want := ManifestLivenessLive
		if hasEnd || hasVOD {
			want = ManifestLivenessFinite
		}
		if sess.ManifestLiveness() != want {
			t.Fatalf("iter %d: HLS liveness=%v want=%v (end=%v vod=%v)", i, sess.ManifestLiveness(), want, hasEnd, hasVOD)
		}
	}
}

// TestProp_CatchupURLXtreamRetentionAndFinite (P5) verifies randomized catch-up
// URL expansion, Xtream retention cutoff enforcement, and rolling-catchup
// IsFiniteCatchup / LookBackSession invariants.
func TestProp_CatchupURLXtreamRetentionAndFinite(t *testing.T) {
	rng := rand.New(rand.NewPCG(77, 55))
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 120; i++ {
		daysBack := rng.IntN(14)
		durMin := 15 + rng.IntN(120)
		start := now.Add(-time.Duration(daysBack)*24*time.Hour - time.Hour)
		end := start.Add(time.Duration(durMin) * time.Minute)
		retentionDays := 1 + rng.IntN(10)

		// 1. Xtream retention cutoff: programmes starting before now - retentionDays MUST be rejected!
		xtCh := model.Channel{
			model.KeyName:          "Xtream-HD",
			model.KeyURL:           "https://xt.example/live/user/pass/12345.ts",
			model.KeyCatchup:       "default",
			source.KeyCatchupDays:  strconv.Itoa(retentionDays),
			model.KeyCatchupSource: "https://xt.example/timeshift/user/pass/${duration_min}/${(b)yyyy-MM-dd:HH-mm}/12345.ts",
		}
		u, ok := buildCatchupURLAt(xtCh, "", "", start, end, now, false)
		cutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour)
		if start.Before(cutoff) {
			if ok {
				t.Fatalf("iter %d: expired catchup (start=%v < cutoff=%v) unexpectedly succeeded: %q", i, start, cutoff, u)
			}
		} else {
			if !ok || !strings.Contains(u, fmt.Sprintf("/%d/", durMin)) {
				t.Fatalf("iter %d: valid catchup failed or missed duration=%d: (%q, %v)", i, durMin, u, ok)
			}
		}

		// 2. Template-less shift mode and live-following catchups MUST NEVER classify as finite!
		shiftCh := model.Channel{
			model.KeyName:    "Shift-Live",
			model.KeyURL:     "https://tv.example/ch/index.m3u8",
			model.KeyCatchup: "shift",
		}
		if IsFiniteCatchup(shiftCh, "", "", start, end, now, false) {
			t.Fatalf("iter %d: template-less shift catchup classified as finite", i)
		}
		appendCh := model.Channel{
			model.KeyName:          "Archive-Bounded",
			model.KeyURL:           "https://tv.example/PLTV/888/224/322/index.m3u8",
			model.KeyCatchup:       "append",
			model.KeyCatchupSource: "?playseek=${(b)yyyyMMddHHmmss}-${(e)yyyyMMddHHmmss}",
		}
		if IsFiniteCatchup(appendCh, "", "", start, end, now, true) {
			t.Fatalf("iter %d: live-following catchup classified as finite", i)
		}
		if !end.After(now) && !IsFiniteCatchup(appendCh, "", "", start, end, now, false) {
			t.Fatalf("iter %d: completed bounded archive catchup classified as non-finite", i)
		}

		// PLTV -> TVOD rewrite property.
		tvodURL, ok := buildCatchupURLAt(appendCh, "", "", start, end, now, true)
		if !ok || !strings.Contains(tvodURL, "/TVOD/") || strings.Contains(tvodURL, "/PLTV/") {
			t.Fatalf("iter %d: PLTV->TVOD rewrite failed: (%q, %v)", i, tvodURL, ok)
		}
	}
}

// TestProp_BuildFFmpegHLSArgsInvariants (P6) checks scheme canonicalization,
// positive non-zero -hls_time, -shortest with fusion audio, protocol whitelist
// isolation, and header sanitization across randomized StreamOptions.
func TestProp_BuildFFmpegHLSArgsInvariants(t *testing.T) {
	rng := rand.New(rand.NewPCG(606, 707))
	inputs := []string{
		"SRT://stream.example:9000?streamid=live",
		"RTSP://cam.example:554/live",
		"MMST://legacy.example/ch",
		"HTTP://cdn.example/live.ts",
		"HTTPS://cdn.example/live.m3u8",
		"/tmp/local-clip.mkv",
	}
	for iter := 0; iter < 150; iter++ {
		in := inputs[rng.IntN(len(inputs))]
		isLocal := strings.HasPrefix(in, "/")
		finite := rng.IntN(2) == 1
		useFusion := !isLocal && rng.IntN(2) == 1
		opts := StreamOptions{
			URL:               in,
			AllowLocalFile:    isLocal,
			IsFinite:          finite,
			SecondOpen:        rng.IntN(2) == 1,
			MiniBufferTimeSec: rng.IntN(15) - 2,
			OptimizeMulticast: rng.IntN(2) == 1,
			RTSPOverTCP:       rng.IntN(2) == 1,
			UserAgent:         "TestUA/1.0",
			Referer:           "https://ref.example/page",
			Headers: map[string]string{
				"X-Safe":            "ok-token",
				"X-Evil-CRLF":       "bad\r\nInjected: 1",
				"Host":              "spoof.example",
				"Transfer-Encoding": "chunked",
				"Connection":        "X-Nominated",
				"X-Nominated":       "drop-me",
			},
		}
		if useFusion {
			opts.FusionAudioURL = "http://127.0.0.1:9999/audio.aac"
		}
		args := BuildFFmpegHLSArgs(opts, in, "/tmp/seg_%05d.ts", "/tmp/index.m3u8", false)

		// 1. -hls_time must ALWAYS be present and strictly positive!
		hlsTimeIdx := slices.Index(args, "-hls_time")
		if hlsTimeIdx < 0 || hlsTimeIdx+1 >= len(args) {
			t.Fatalf("iter %d: missing -hls_time in %v", iter, args)
		}
		if sec, err := strconv.ParseFloat(args[hlsTimeIdx+1], 64); err != nil || sec <= 0 {
			t.Fatalf("iter %d: invalid -hls_time=%q", iter, args[hlsTimeIdx+1])
		}

		// 2. -i argument scheme must be lowercased for remote protocols.
		inputIdx := slices.Index(args, "-i")
		if inputIdx < 0 || inputIdx+1 >= len(args) {
			t.Fatalf("iter %d: missing -i", iter)
		}
		if !isLocal {
			gotIn := args[inputIdx+1]
			scheme, _, _ := strings.Cut(gotIn, "://")
			if scheme != strings.ToLower(scheme) {
				t.Fatalf("iter %d: remote scheme not canonicalized: %q", iter, gotIn)
			}
		}

		// 3. -protocol_whitelist must strictly isolate local vs remote.
		wlIdx := slices.Index(args, "-protocol_whitelist")
		if wlIdx < 0 || wlIdx+1 >= len(args) {
			t.Fatalf("iter %d: missing -protocol_whitelist", iter)
		}
		if isLocal && strings.Contains(args[wlIdx+1], "http") {
			t.Fatalf("iter %d: local input got network protocol_whitelist %q", iter, args[wlIdx+1])
		}
		if !isLocal && strings.Contains(args[wlIdx+1], "file") {
			t.Fatalf("iter %d: remote input got file protocol_whitelist %q", iter, args[wlIdx+1])
		}

		// 4. Finite fusion audio must pair apad + -shortest; live streams must NEVER emit -shortest.
		wantShortest := useFusion && (finite || isLocal)
		hasShortest := slices.Contains(args, "-shortest")
		if hasShortest != wantShortest {
			t.Fatalf("iter %d (useFusion=%v finite=%v local=%v): hasShortest=%v, want %v", iter, useFusion, finite, isLocal, hasShortest, wantShortest)
		}
		if wantShortest {
			afIdx := slices.Index(args, "-af")
			if afIdx < 0 || afIdx+1 >= len(args) || !strings.Contains(args[afIdx+1], "apad") {
				t.Fatalf("iter %d: finite fusion audio missing apad in -af: %v", iter, args)
			}
		}

		// 5. -headers block must never leak CRLF, Host, Transfer-Encoding, or nominated fields.
		if hIdx := slices.Index(args, "-headers"); hIdx >= 0 && hIdx+1 < len(args) {
			hb := args[hIdx+1]
			for _, bad := range []string{"Injected:", "Host:", "Transfer-Encoding:", "X-Nominated:"} {
				if strings.Contains(hb, bad) {
					t.Fatalf("iter %d: forbidden header %q leaked into -headers=%q", iter, bad, hb)
				}
			}
		}
	}
}

// FuzzReadLockState (P7) fuzzes V1/V2/V3 lock-journal parsing to ensure
// panic-free handling and strict nonce validity on any parsed valid record.
func FuzzReadLockState(f *testing.F) {
	nonce := ffmpegHLSNoncePrefix + "0123456789abcdef0123456789abcdef"
	v3 := formatLockStateV3Record(hlsLockState{
		valid: true, nonce: nonce, stageTok: "fedcba9876543210fedcba9876543210", dirID: "apfs:1:2",
	})
	f.Add([]byte(""))
	f.Add([]byte(nonce + "\n"))
	f.Add([]byte(ffmpegHLSLockV2Header + "\nnonce=" + nonce + "\ndir_id=unix:1:2\n"))
	f.Add([]byte(v3))
	f.Add([]byte(v3[:len(v3)/2]))
	f.Add([]byte("v3 bad crc garbage\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		p := filepath.Join(t.TempDir(), "fuzz.lock")
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		st, err := readLockState(file)
		if err != nil {
			return
		}
		if st.valid && !isValidSessionNonce(st.nonce) {
			t.Fatalf("readLockState returned valid=true with invalid nonce %q", st.nonce)
		}
	})
}

// TestProp_HLSReclaimRealFSOrphans (P7) exercises real filesystem creation,
// active lock protection, crashed orphan reclamation, and unrelated-directory
// preservation inside t.TempDir().
func TestProp_HLSReclaimRealFSOrphans(t *testing.T) {
	if !ffmpegHLSLocksSupported {
		t.Skip("OS file locking unsupported on this platform")
	}
	rng := rand.New(rand.NewPCG(7007, 8008))
	tempBase := t.TempDir()

	var liveHandles []*ffmpegHLSSessionDir
	defer func() {
		for _, h := range liveHandles {
			h.CleanupAndClose()
		}
	}()

	var orphanDirs []string
	var liveDirs []string
	var unrelatedDirs []string

	// Create a randomized mix of active locked sessions, crashed orphans, and unrelated directories.
	for i := 0; i < 10; i++ {
		switch rng.IntN(3) {
		case 0: // Live active session holding OS lock
			h, err := createLockedFFmpegHLSSessionDir(tempBase)
			if err != nil {
				t.Fatalf("createLockedFFmpegHLSSessionDir: %v", err)
			}
			liveHandles = append(liveHandles, h)
			liveDirs = append(liveDirs, h.Dir())
		case 1: // Crashed orphan session (lock released without cleanup)
			dir, _ := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
				"index.m3u8": []byte("#EXTM3U\n"),
				"seg_000.ts": []byte("tsdata"),
			})
			orphanDirs = append(orphanDirs, dir)
		case 2: // Unrelated non-session directory inside tempBase (must NEVER be touched!)
			uDir := filepath.Join(tempBase, fmt.Sprintf("user-dir-%d", i))
			if err := os.MkdirAll(uDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(uDir, "keep.txt"), []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			unrelatedDirs = append(unrelatedDirs, uDir)
		}
	}

	reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase)
	if reclaimed != len(orphanDirs) {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want %d orphans", reclaimed, len(orphanDirs))
	}
	for _, od := range orphanDirs {
		if _, err := os.Stat(od); !os.IsNotExist(err) {
			t.Fatalf("orphan dir %s survived reclamation (err=%v)", od, err)
		}
	}
	for _, ld := range liveDirs {
		if _, err := os.Stat(ld); err != nil {
			t.Fatalf("live active dir %s was deleted (err=%v)", ld, err)
		}
	}
	for _, ud := range unrelatedDirs {
		if _, err := os.Stat(filepath.Join(ud, "keep.txt")); err != nil {
			t.Fatalf("unrelated dir %s was damaged (err=%v)", ud, err)
		}
	}
}

// TestProp_RTSPRedirectRootDotAndEnhanceCapabilityMatrix (P8) verifies:
// 1) RTSP redirect scoping across root-dot / IDNA-dot spellings, cross-origin
//    credential stripping, and public->private SSRF refusal;
// 2) Exhaustive truth-matrix over EvaluateEnhanceCapability rules 1..9.
func TestProp_RTSPRedirectRootDotAndEnhanceCapabilityMatrix(t *testing.T) {
	// 1. RTSP redirect root-dot & SSRF scoping.
	baseOpts := StreamOptions{
		Referer: "https://portal.example/watch",
		Headers: map[string]string{
			"Authorization": "Bearer secret",
			"X-Token":       "priv",
			"Accept":        "*/*",
			"Connection":    "Accept",
		},
	}
	// Trailing root dot and IDNA dot variants on the same host MUST NOT be treated as same-origin
	// with bare hostname (or must safely strip credentials if treated cross-origin), and MUST refuse private pivots.
	for _, target := range []string{
		"rtsp://127.0.0.1:554/secret",
		"rtsp://[::1]:554/secret",
		"http://169.254.169.254/latest/meta-data",
		`rtsp://evil.example\foo/bar`,
	} {
		sc := scopeRTSPRedirect("rtsp://public.example.test:554/live", target, baseOpts)
		if !sc.Refused {
			t.Fatalf("public RTSP -> %q was not refused: %+v", target, sc)
		}
	}
	// Cross-origin redirect (including trailing root-dot and IDNA dot) strips credentials & Connection-nominated Accept.
	for _, redir := range []string{
		"rtsp://public.example.test.:554/live2",
		"rtsp://public.example.test\u3002:554/live2",
		"rtsp://public.example.test\uff0e:554/live2",
		"https://cdn2.example.test/live.m3u8",
	} {
		sc := scopeRTSPRedirect("rtsp://user:pw@public.example.test:554/live", redir, baseOpts)
		if sc.Refused {
			t.Fatalf("valid public cross-origin redirect %q was refused", redir)
		}
		if sc.Referer != "" {
			t.Fatalf("cross-origin redirect %q leaked Referer %q", redir, sc.Referer)
		}
		if strings.Contains(sc.URL, "user:pw@") {
			t.Fatalf("cross-origin redirect %q leaked userinfo in %q", redir, sc.URL)
		}
		for _, stripped := range []string{"Authorization", "X-Token", "Accept"} {
			if _, ok := sc.Headers[stripped]; ok {
				t.Fatalf("cross-origin redirect %q leaked header %q", redir, stripped)
			}
		}
	}

	// 2. Exhaustive EvaluateEnhanceCapability matrix.
	filters := []EnhanceFilter{EnhanceFilterQuality, EnhanceFilterFrameInterp}
	backends := []string{"", "appleplayer", "libmpv", "relay", "unknown"}
	engines := []string{"", EngineKSPlayer, EngineAVPlayer, EngineMPV, "unknown"}
	dims := [][2]int{{0, 0}, {1920, 1080}}
	fpsVals := []float64{0, math.NaN(), math.Inf(1), 50.0}
	osSupports := []EnhanceOSSupport{EnhanceOSUnknown, EnhanceOSReady, EnhanceOSTooOld}

	combos := 0
	for _, filter := range filters {
		for _, enabled := range []bool{false, true} {
			for _, backend := range backends {
				for _, engine := range engines {
					for _, hw := range []bool{false, true} {
						for _, dim := range dims {
							for _, fps := range fpsVals {
								for _, fb := range []bool{false, true} {
									for _, osSup := range osSupports {
										in := EnhanceCapabilityInput{
											Enabled:          enabled,
											BackendKind:      backend,
											ActiveEngine:     engine,
											HardwareDecode:   hw,
											Width:            dim[0],
											Height:           dim[1],
											FPS:              fps,
											FallbackOccurred: fb,
											OSSupport:        osSup,
										}
										got := EvaluateEnhanceCapability(filter, in)
										got2 := EvaluateEnhanceCapability(filter, in)
										if got != got2 {
											t.Fatalf("non-deterministic EvaluateEnhanceCapability for %+v", in)
										}
										if got.String() == "unknown" || got.Label() == "未知" {
											t.Fatalf("invalid EnhanceStatus %d for %+v", got, in)
										}
										// Verify core invariants:
										if !enabled && got != EnhanceStatusOff {
											t.Fatalf("disabled filter returned %v, want Off", got)
										}
										if enabled && backend == enhanceBackendRelay && !fb && dim[0] > 0 && (filter == EnhanceFilterQuality || (!math.IsNaN(fps) && !math.IsInf(fps, 0) && fps > 0)) {
											if got != EnhanceStatusActive {
												t.Fatalf("relay with known stream returned %v, want Active (%+v)", got, in)
											}
										}
										if enabled && backend != enhanceBackendRelay && !fb && osSup != EnhanceOSTooOld &&
											filter == EnhanceFilterFrameInterp && (engine == EngineKSPlayer || engine == EngineMPV || engine == EngineAVPlayer) {
											if got != EnhanceStatusUnsupported {
												t.Fatalf("native frameInterp returned %v, want Unsupported (%+v)", got, in)
											}
										}
										combos++
									}
								}
							}
						}
					}
				}
			}
		}
	}
	t.Logf("Exhaustive EnhanceCapability matrix verified %d combinations", combos)
}

type opaqueRoundTripperFunc func(*http.Request) (*http.Response, error)

func (f opaqueRoundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestProp_MultiMemberGzipTruncationOpaqueRoundTripper (P9) verifies that
// multi-member gzip responses flowing through an opaque (non-unwrappable)
// RoundTripper decode all members intact and reject truncated wire streams.
func TestProp_MultiMemberGzipTruncationOpaqueRoundTripper(t *testing.T) {
	rng := rand.New(rand.NewPCG(909, 1010))
	relay := NewRelayServer(false)
	defer relay.Close()

	for trial := 0; trial < 12; trial++ {
		members := 2 + rng.IntN(3)
		var wireBuf, plainBuf bytes.Buffer
		plainBuf.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:4\n")
		gz0 := gzip.NewWriter(&wireBuf)
		_, _ = gz0.Write(plainBuf.Bytes())
		_ = gz0.Close()
		for m := 1; m < members; m++ {
			part := fmt.Sprintf("#EXTINF:4.0,\nseg-%d-%d.ts\n", trial, m)
			plainBuf.WriteString(part)
			gz := gzip.NewWriter(&wireBuf)
			_, _ = gz.Write([]byte(part))
			_ = gz.Close()
		}
		wire := wireBuf.Bytes()

		var truncateAt atomic.Int32
		truncateAt.Store(-1)

		opaqueClient := &http.Client{
			Transport: opaqueRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				bodyBytes := wire
				if cut := int(truncateAt.Load()); cut > 0 && cut < len(wire) {
					bodyBytes = wire[:cut]
				}
				hdr := make(http.Header)
				hdr.Set("Content-Type", "application/vnd.apple.mpegurl")
				hdr.Set("Content-Encoding", "gzip")
				hdr.Set("Content-Length", strconv.Itoa(len(wire)))
				return &http.Response{
					StatusCode:    http.StatusOK,
					Status:        "200 OK",
					Proto:         "HTTP/1.1",
					ProtoMajor:    1,
					ProtoMinor:    1,
					Header:        hdr,
					ContentLength: int64(len(wire)),
					Body:          io.NopCloser(bytes.NewReader(bodyBytes)),
					Request:       req,
				}, nil
			}),
		}

		sess, err := relay.StartNativeProxySession(t.Context(), SessionRequest{
			URL:        "https://opaque.example.test/live.m3u8",
			HTTPClient: opaqueClient,
			Timeout:    5 * time.Second,
		})
		if err != nil {
			t.Fatalf("trial %d StartNativeProxySession: %v", trial, err)
		}

		// 1. Intact multi-member gzip playlist -> 200 OK with all segments rewritten!
		resp, err := http.Get(sess.LocalURL)
		if err != nil {
			sess.Stop()
			t.Fatalf("trial %d intact GET: %v", trial, err)
		}
		gotBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(gotBody), "#EXTM3U") ||
			strings.Count(string(gotBody), "#EXTINF:4.0,") != members-1 {
			sess.Stop()
			t.Fatalf("trial %d intact multi-member failed: status=%d body=%q", trial, resp.StatusCode, gotBody)
		}

		// 2. Truncated multi-member gzip playlist -> MUST NOT succeed with 200 OK!
		cut := len(wire) - 1 - rng.IntN(max(1, len(wire)/4))
		truncateAt.Store(int32(cut))
		tResp, err := http.Get(sess.LocalURL)
		if err == nil {
			_, _ = io.ReadAll(tResp.Body)
			_ = tResp.Body.Close()
			if tResp.StatusCode == http.StatusOK {
				sess.Stop()
				t.Fatalf("trial %d truncated multi-member gzip (cut=%d/%d) returned 200 OK!", trial, cut, len(wire))
			}
		}
		sess.Stop()
	}
}

func TestSessionUpstreamTTFB_ThrottledEMAAndExcludesBlockingReload(t *testing.T) {
	var sess Session
	t0 := time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC)

	// Blocking LL-HLS reload waits must never pollute upstream TTFB.
	sess.recordUpstreamTTFBAt(4500*time.Millisecond, true, t0)
	if got := sess.UpstreamTTFBMs(); got != 0 {
		t.Fatalf("blocking reload polluted TTFB: got %d, want 0", got)
	}

	// First real sample publishes immediately.
	sess.recordUpstreamTTFBAt(80*time.Millisecond, false, t0)
	if got := sess.UpstreamTTFBMs(); got != 80 {
		t.Fatalf("first sample TTFB = %d, want 80", got)
	}

	// Samples within the 5-second publish window update EMA internally without
	// churning the published HUD value.
	sess.recordUpstreamTTFBAt(200*time.Millisecond, false, t0.Add(2*time.Second))
	if got := sess.UpstreamTTFBMs(); got != 80 {
		t.Fatalf("published TTFB changed before 5s throttle: got %d, want 80", got)
	}

	// Once >= 5s elapsed, the smoothed EMA publishes cleanly.
	sess.recordUpstreamTTFBAt(120*time.Millisecond, false, t0.Add(5*time.Second))
	// EMA step 1: (80*3 + 200 + 2)/4 = 110; step 2: (110*3 + 120 + 2)/4 = 113.
	if got := sess.UpstreamTTFBMs(); got != 113 {
		t.Fatalf("post-throttle smoothed TTFB = %d, want 113", got)
	}
}
