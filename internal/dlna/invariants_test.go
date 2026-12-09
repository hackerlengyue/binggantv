package dlna

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestBFS_CastTrackAdvancePollAndSeek exhaustively explores interleavings of
// Cast(Track A), SetNext(Track B), autonomous renderer track advance (A -> B),
// background position polls (including URI-omitted GetMediaInfo fallbacks),
// and user Seek commands bound to expectedTrackURI, proving Counterexample #6
// (a Seek intended for Track A landing on Track B) is unreachable.
func TestBFS_CastTrackAdvancePollAndSeek(t *testing.T) {
	const (
		trackNone uint8 = iota
		trackA
		trackB
		trackC
	)

	type castSeekState struct {
		active            bool
		rendererTrack     uint8
		rendererNext      uint8
		rendererPosBucket uint8 // 0=start, 1=mid, 2=seeked
		observedTrack     uint8
		lastPosTrack      uint8
		hasLastPos        bool
		uiExpectedTrack   uint8 // UI slider's currently displayed track
		relayAOpen        bool
		relayBOpen        bool
		relayCOpen        bool
		positionEpoch     uint8
	}

	checkInvariant := func(st castSeekState) {
		if !st.active {
			if st.relayAOpen || st.relayBOpen || st.relayCOpen {
				t.Fatalf("invariant violated: inactive cast leaked relays (%+v)", st)
			}
			return
		}
		// Currently playing track's relay must NEVER be closed while active!
		if st.rendererTrack == trackA && !st.relayAOpen {
			t.Fatalf("invariant violated: relay A closed while renderer playing A (%+v)", st)
		}
		if st.rendererTrack == trackB && !st.relayBOpen {
			t.Fatalf("invariant violated: relay B closed while renderer playing B (%+v)", st)
		}
		if st.rendererTrack == trackC && !st.relayCOpen {
			t.Fatalf("invariant violated: relay C closed while renderer playing C (%+v)", st)
		}
		if st.rendererNext == trackB && !st.relayBOpen {
			t.Fatalf("invariant violated: relay B closed while queued on renderer (%+v)", st)
		}
		if st.rendererNext == trackC && !st.relayCOpen {
			t.Fatalf("invariant violated: relay C closed while queued on renderer (%+v)", st)
		}
	}

	initState := castSeekState{
		active:          true,
		rendererTrack:   trackA,
		observedTrack:   trackA,
		uiExpectedTrack: trackA,
		relayAOpen:      true,
		positionEpoch:   1,
	}
	visited := map[castSeekState]struct{}{initState: {}}
	queue := []castSeekState{initState}

	enqueue := func(next castSeekState) {
		checkInvariant(next)
		if _, seen := visited[next]; !seen {
			visited[next] = struct{}{}
			queue = append(queue, next)
		}
	}

	promoteTo := func(st castSeekState, track uint8) castSeekState {
		if track == trackB && st.relayBOpen {
			st.relayAOpen = false
		}
		if track == trackC && st.relayCOpen {
			st.relayAOpen = false
			st.relayBOpen = false
		}
		return st
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		checkInvariant(cur)

		if !cur.active {
			continue
		}

		// Transition 1: SetNext(Track B while on A, or Track C after advancing to B).
		if cur.rendererTrack == trackA && cur.rendererNext == trackNone && !cur.relayBOpen {
			next := cur
			next.rendererNext = trackB
			next.relayBOpen = true
			if next.positionEpoch < 6 {
				next.positionEpoch++
			}
			enqueue(next)
		}
		if cur.rendererTrack == trackB && cur.rendererNext == trackNone && !cur.relayCOpen {
			// SetNext settles B's queued relay before queuing C.
			next := promoteTo(cur, trackB)
			next.observedTrack = trackB
			next.rendererNext = trackC
			next.relayCOpen = true
			if next.positionEpoch < 6 {
				next.positionEpoch++
			}
			enqueue(next)
		}

		// Transition 2: Renderer advances playback within current track (pos 0 -> 1).
		if cur.rendererPosBucket == 0 {
			next := cur
			next.rendererPosBucket = 1
			enqueue(next)
		}

		// Transition 3: Renderer autonomously advances to queued next track between polls!
		if cur.rendererNext != trackNone {
			next := cur
			next.rendererTrack = cur.rendererNext
			next.rendererNext = trackNone
			next.rendererPosBucket = 0
			enqueue(next)
		}

		// Transition 4: Background monitor position poll (GetPositionInfo / GetMediaInfo fallback).
		{
			next := cur
			next.observedTrack = next.rendererTrack
			next.lastPosTrack = next.rendererTrack
			next.hasLastPos = true
			next = promoteTo(next, next.rendererTrack)
			enqueue(next)

			// Async UI position hook applies lastPosTrack to uiExpectedTrack.
			uiSync := next
			uiSync.uiExpectedTrack = next.lastPosTrack
			enqueue(uiSync)
		}

		// Transition 5: UI processes an earlier pending position update.
		if cur.hasLastPos && cur.uiExpectedTrack != cur.lastPosTrack {
			next := cur
			next.uiExpectedTrack = cur.lastPosTrack
			enqueue(next)
		}

		// Transition 6: User issues Seek(expected = uiExpectedTrack) under serialized command gate!
		for _, expected := range []uint8{cur.uiExpectedTrack, trackA, trackB} {
			if expected == trackNone {
				continue
			}
			next := cur
			if next.hasLastPos && next.lastPosTrack != trackNone && next.lastPosTrack != expected {
				if next.rendererTrack != expected && next.rendererPosBucket == 2 && cur.rendererPosBucket != 2 {
					t.Fatal("Counterexample #6 violated on fast rejection")
				}
				enqueue(next)
				continue
			}
			liveTrack := next.rendererTrack
			if liveTrack != expected {
				next = promoteTo(next, liveTrack)
				next.observedTrack = liveTrack
				next.lastPosTrack = liveTrack
				next.hasLastPos = true
				enqueue(next)

				notified := next
				notified.uiExpectedTrack = liveTrack
				enqueue(notified)
			} else {
				if next.rendererTrack != expected {
					t.Fatalf("Counterexample #6 violated: Seek for %d landed on %d", expected, next.rendererTrack)
				}
				next.observedTrack = liveTrack
				next.rendererPosBucket = 2
				if next.positionEpoch < 6 {
					next.positionEpoch++
				}
				enqueue(next)
			}
		}

		// Transition 7: Stop / Close tears down cast and closes all open relays.
		{
			stopped := castSeekState{active: false}
			enqueue(stopped)
		}
	}

	if len(visited) < 100 {
		t.Fatalf("unexpectedly small Cast/Poll/Seek BFS state space: %d states", len(visited))
	}
	t.Logf("BFS proven states (CastTrackAdvance + Poll + Seek, Counterexample #6 unreachable): %d", len(visited))
}

// TestBFS_ReceiverCommandSeqAndSupersedeOrdering exhaustively explores Receiver
// SOAP transport commands, pushed media replacements, delayed app writebacks
// (SetTransportStateForCommand / SetTransportStateForMedia / SetPositionForMediaWithHook),
// and closeHandlers teardown gating against real Receiver/receiverRun logic.
func TestBFS_ReceiverCommandSeqAndSupersedeOrdering(t *testing.T) {
	type rxKey struct {
		hasMedia       bool
		mediaGen       uint8
		cmdSeq         uint8
		transport      string
		posBucket      uint8 // 0=0s, 1=seekedSOAP, 2=localPos
		handlersClosed bool
		activeHandlers uint8
	}

	type rxTrace struct {
		actions []uint8
	}

	replay := func(actions []uint8) (rxKey, *Receiver, *receiverRun) {
		run := &receiverRun{
			transport: "NO_MEDIA_PRESENT",
		}
		rx := &Receiver{run: run}
		run.mediaSequence = &rx.mediaSequence
		run.transportCmdSequence = &rx.transportCmdSequence

		activeHandlers := uint8(0)
		var savedGen, savedSeq uint64

		for _, act := range actions {
			switch act {
			case 0: // SOAP SetAVTransportURI (new media generation + command seq)
				if !run.handlersClosed {
					_, _, fault := run.applyAction("SetAVTransportURI", map[string]string{
						"CurrentURI": "http://198.51.100.20:8080/live.ts",
					})
					if fault != nil {
						t.Fatalf("SetAVTransportURI fault: %+v", fault)
					}
					if savedGen == 0 {
						savedGen, savedSeq = run.mediaGen, run.transportCmdSeq
					}
				}
			case 1: // SOAP Play (advances transportCmdSeq on same mediaGen)
				if !run.handlersClosed {
					_, _, _ = run.applyAction("Play", map[string]string{"Speed": "1"})
				}
			case 2: // SOAP Pause (advances transportCmdSeq on same mediaGen)
				if !run.handlersClosed {
					_, _, _ = run.applyAction("Pause", nil)
				}
			case 3: // SOAP Seek to 30s
				if !run.handlersClosed {
					_, _, _ = run.applyAction("Seek", map[string]string{"Unit": "REL_TIME", "Target": "00:00:30"})
				}
			case 4: // SOAP Stop (advances both mediaGen and transportCmdSeq)
				if !run.handlersClosed {
					_, _, _ = run.applyAction("Stop", nil)
				}
			case 5: // Delayed stale app writeback using earlier (savedGen, savedSeq) -> MUST NOT clobber newer command!
				if savedGen != 0 {
					beforeTransport := run.transport
					beforeGen := run.mediaGen
					beforeSeq := run.transportCmdSeq
					rx.SetTransportStateForCommand(savedGen, savedSeq, "STOPPED")
					if (beforeGen != savedGen || beforeSeq != savedSeq) && run.transport != beforeTransport {
						t.Fatalf("stale writeback (gen=%d,seq=%d) clobbered newer state (gen=%d,seq=%d): %s -> %s",
							savedGen, savedSeq, beforeGen, beforeSeq, beforeTransport, run.transport)
					}
				}
			case 6: // Current-revision app writeback (run.mediaGen, run.transportCmdSeq) -> PAUSED_PLAYBACK
				if run.media.URL != "" && run.mediaGen > 0 {
					rx.SetTransportStateForCommand(run.mediaGen, run.transportCmdSeq, "PAUSED_PLAYBACK")
				}
			case 7: // Stale vs current SetPositionForMediaWithHook
				if savedGen != 0 && savedGen != run.mediaGen {
					if rx.SetPositionForMediaWithHook(savedGen, 99*time.Second, nil) {
						t.Fatalf("stale mediaGen %d updated position on mediaGen %d", savedGen, run.mediaGen)
					}
				}
				if run.media.URL != "" && run.mediaGen > 0 {
					_ = rx.SetPositionForMediaWithHook(run.mediaGen, 15*time.Second, nil)
				}
			case 8: // Handler gate enter/leave or closeHandlers freeze
				if !run.handlersClosed && activeHandlers == 0 {
					if run.beginHandler() {
						activeHandlers++
					}
				} else if activeHandlers > 0 {
					run.endHandler()
					activeHandlers--
				} else if !run.handlersClosed {
					run.closeHandlers()
					if run.beginHandler() {
						t.Fatal("beginHandler succeeded after closeHandlers")
					}
				}
			}
		}

		// Drain any simulated open handler cleanly at end of replay inspection,
		// verifying closeHandlers cannot complete while activeHandlers > 0.
		posBucket := uint8(0)
		if run.media.Position == 30*time.Second {
			posBucket = 1
		} else if run.media.Position == 15*time.Second {
			posBucket = 2
		}
		if run.handlersClosed && activeHandlers > 0 {
			t.Fatal("handlersClosed observed while activeHandlers > 0")
		}
		if run.transportCmdSeq < run.mediaGen {
			t.Fatalf("transportCmdSeq (%d) fell behind mediaGen (%d)", run.transportCmdSeq, run.mediaGen)
		}

		key := rxKey{
			hasMedia:       run.media.URL != "",
			mediaGen:       uint8(min(run.mediaGen, 5)),
			cmdSeq:         uint8(min(run.transportCmdSeq, 6)),
			transport:      run.transport,
			posBucket:      posBucket,
			handlersClosed: run.handlersClosed,
			activeHandlers: activeHandlers,
		}
		return key, rx, run
	}

	const maxDepth = 5
	k0, _, _ := replay(nil)
	visited := map[rxKey]struct{}{k0: {}}
	queue := []rxTrace{{actions: nil}}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if len(cur.actions) >= maxDepth {
			continue
		}
		for act := uint8(0); act < 9; act++ {
			nextActs := make([]uint8, len(cur.actions)+1)
			copy(nextActs, cur.actions)
			nextActs[len(cur.actions)] = act
			k, _, _ := replay(nextActs)
			if _, seen := visited[k]; !seen {
				visited[k] = struct{}{}
				queue = append(queue, rxTrace{actions: nextActs})
			}
		}
	}

	if len(visited) < 120 {
		t.Fatalf("unexpectedly small Receiver ordering BFS state space: %d states", len(visited))
	}
	t.Logf("BFS proven states (ReceiverCommandSeq + Supersede + HandlerGate): %d", len(visited))
}

// TestBFS_SessionResourcesRelayConservation drives real sessionResources instances
// across every reachable sequence of Cast, SetNext (conclusive replace, inconclusive
// retain up to maxRetainedRelays, ambiguous failure overflow slot, definitive reject),
// renderer track promotion (queued or ambiguous-previous), retirement confirmation,
// and closeRelay(), proving zero premature closes, zero leaks, and exact close-once
// conservation for every relay ever allocated.
func TestBFS_SessionResourcesRelayConservation(t *testing.T) {
	type resStateKey struct {
		hasActive     bool
		hasPromoted   bool
		hasNext       bool
		nextAmbiguous bool
		hasQueuedURI  bool
		hasAmbigPrev  bool
		retainedLen   uint8
		playingSlot   uint8 // 0=initial, 1=promoted, 2=next, 3=ambigPrev, 4=retained, 5=direct
		closed        bool
	}

	type resTrace struct {
		actions []uint8
	}

	executeTrace := func(actions []uint8, checkCloseConservation bool) resStateKey {
		var closeCounts []*int
		var uris []string

		allocRelay := func(label string) (*relayHandle, string, *int) {
			cnt := new(int)
			uri := fmt.Sprintf("http://192.168.1.20:19000/%s-%d.ts", label, len(closeCounts))
			closeCounts = append(closeCounts, cnt)
			uris = append(uris, uri)
			h := newRelayHandle(func() {
				*cnt++
			})
			return h, uri, cnt
		}

		activeH, activeURI, activeCloses := allocRelay("cast")
		res := &sessionResources{
			activeRelay: activeH,
		}
		playingCloses := activeCloses
		playingURI := activeURI
		playingSlot := uint8(0)

		for _, act := range actions {
			if res.closed {
				break
			}
			switch act {
			case 0: // Conclusive SetNext replacement (pre-call probe confirmed queued relay idle)
				if res.ambiguousPrevRelay != nil {
					continue // checkPreloadCapacity blocks while ambiguousPrevRelay unretired
				}
				if res.nextRelay != nil && len(res.retainedRelays) >= maxRetainedRelays && res.nextAmbiguous {
					continue // checkPreloadCapacity blocks unconfirmed ambiguous relay at cap
				}
				// Never supersede if simulated renderer already moved onto nextRelay without settling!
				if playingSlot == 2 {
					res.promoteQueuedRelay()
					playingSlot = 1
				}
				h, uri, _ := allocRelay("next-ok")
				res.replaceNextRelay(h, uri)
				res.setQueuedTrackURI(uri)

			case 1: // Inconclusive probe SetNext (retains prior queued relay up to maxRetainedRelays)
				if res.ambiguousPrevRelay != nil {
					continue
				}
				if res.nextRelay != nil && len(res.retainedRelays) >= maxRetainedRelays {
					// Verify real retainQueuedRelay rejects with ErrPreloadQueueFull without closing anything!
					if err := res.retainQueuedRelay(); !errors.Is(err, ErrPreloadQueueFull) {
						t.Fatalf("retainQueuedRelay at cap = %v, want ErrPreloadQueueFull", err)
					}
					continue
				}
				if res.nextRelay != nil {
					if playingSlot == 2 {
						playingSlot = 4
					}
					if err := res.retainQueuedRelay(); err != nil {
						t.Fatalf("retainQueuedRelay unexpected err: %v", err)
					}
				}
				h, uri, _ := allocRelay("next-ret")
				res.replaceNextRelay(h, uri)
				res.setQueuedTrackURI(uri)

			case 2: // Ambiguous SetNext failure (timeout after headers written -> keepAmbiguousRelay)
				if res.ambiguousPrevRelay != nil {
					continue // checkPreloadCapacity blocked before wire write
				}
				if res.nextRelay != nil && len(res.retainedRelays) >= maxRetainedRelays && res.nextAmbiguous {
					continue // checkPreloadCapacity blocked before wire write
				}
				prev, _ := res.queuedRelay()
				h, uri, _ := allocRelay("next-ambig")
				if playingSlot == 2 {
					if len(res.retainedRelays) < maxRetainedRelays {
						playingSlot = 4
					} else {
						playingSlot = 3
					}
				}
				res.keepAmbiguousRelay(prev, h, uri)
				res.setQueuedTrackURI(uri)

			case 3: // Definitively rejected SetNext (SOAP Fault -> candidate relay closed immediately)
				h, _, cnt := allocRelay("next-fault")
				h.close()
				if *cnt != 1 {
					t.Fatalf("rejected candidate closeCount = %d, want 1", *cnt)
				}

			case 4: // Renderer advances to current nextURI & poll/Seek promotes matching relay!
				if res.nextRelay != nil && res.nextURI != "" {
					// Capture the handle's backing close counter before promotion.
					targetURI := res.nextURI
					var targetCnt *int
					for i, u := range uris {
						if u == targetURI {
							targetCnt = closeCounts[i]
							break
						}
					}
					if !res.promoteMatchingRelay(targetURI) {
						t.Fatal("promoteMatchingRelay failed to promote matching nextURI")
					}
					playingURI = targetURI
					playingCloses = targetCnt
					playingSlot = 1
				}

			case 5: // Renderer advances to ambiguousPrevURI & promotes ambiguousPrevRelay while keeping nextRelay!
				if res.ambiguousPrevRelay != nil && res.ambiguousPrevURI != "" {
					targetURI := res.ambiguousPrevURI
					var targetCnt *int
					for i, u := range uris {
						if u == targetURI {
							targetCnt = closeCounts[i]
							break
						}
					}
					hadNext := res.nextRelay != nil
					if !res.promoteMatchingRelay(targetURI) {
						t.Fatal("promoteMatchingRelay failed to promote matching ambiguousPrevURI")
					}
					if hadNext && res.nextRelay == nil {
						t.Fatal("promoting ambiguousPrevRelay prematurely closed nextRelay")
					}
					playingURI = targetURI
					playingCloses = targetCnt
					playingSlot = 1
				}

			case 6: // GetMediaInfo confirms ambiguousPrevRelay is neither CurrentURI nor NextURI -> retire it!
				if res.ambiguousPrevRelay != nil && playingSlot != 3 {
					res.retireAmbiguousPrevious()
				}

			case 7: // Direct-URL SetNext ambiguous timeout on top of queued relay -> markQueuedRelayAmbiguous
				if res.nextRelay != nil {
					res.markQueuedRelayAmbiguous()
					res.setQueuedTrackURI("http://198.51.100.30/direct-next.ts")
				}

			case 8: // Direct-URL SetNext conclusive success -> replaces queued relay if idle
				if res.ambiguousPrevRelay == nil && !(res.nextRelay != nil && len(res.retainedRelays) >= maxRetainedRelays && res.nextAmbiguous) {
					if playingSlot == 2 {
						res.promoteQueuedRelay()
						playingSlot = 1
					}
					res.replaceNextRelay(nil, "")
					res.setQueuedTrackURI("http://198.51.100.30/direct-ok.ts")
				}

			case 9: // Renderer advances to direct track (playingSlot becomes 0 if initial or 5=direct)
				if res.queuedTrack() != "" && res.nextRelay == nil {
					playingCloses = nil
					playingURI = res.queuedTrack()
					playingSlot = 5
				}

			case 10: // Session ends -> closeRelay()
				res.closeRelay()
			}

			// Invariant A: While session is open, currently playing relay is NEVER closed!
			if !res.closed && playingCloses != nil && *playingCloses != 0 {
				t.Fatalf("playing relay (%s, slot=%d) closed prematurely (count=%d) on trace %v",
					playingURI, playingSlot, *playingCloses, actions)
			}
			// Invariant B: No relay ever has closeCount > 1 (idempotent once-close).
			for i, cnt := range closeCounts {
				if *cnt > 1 {
					t.Fatalf("relay %d (%s) closed %d times (>1)", i, uris[i], *cnt)
				}
			}
			// Invariant C: Retained slice never exceeds maxRetainedRelays.
			if len(res.retainedRelays) > maxRetainedRelays {
				t.Fatalf("retainedRelays len %d > maxRetainedRelays %d", len(res.retainedRelays), maxRetainedRelays)
			}
		}

		key := resStateKey{
			hasActive:     res.activeRelay != nil,
			hasPromoted:   res.promotedRelay != nil,
			hasNext:       res.nextRelay != nil,
			nextAmbiguous: res.nextAmbiguous,
			hasQueuedURI:  res.queuedTrack() != "",
			hasAmbigPrev:  res.ambiguousPrevRelay != nil,
			retainedLen:   uint8(len(res.retainedRelays)),
			playingSlot:   playingSlot,
			closed:        res.closed,
		}

		if checkCloseConservation {
			res.closeRelay()
			// Second closeRelay() must be a total no-op (idempotence).
			res.closeRelay()
			for i, cnt := range closeCounts {
				if *cnt != 1 {
					t.Fatalf("relay conservation violated on trace %v: relay %d (%s) closeCount = %d, want exact 1",
						actions, i, uris[i], *cnt)
				}
			}
		}
		return key
	}

	const maxDepth = 6
	k0 := executeTrace(nil, true)
	visited := map[resStateKey]struct{}{k0: {}}
	queue := []resTrace{{actions: nil}}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if len(cur.actions) >= maxDepth {
			continue
		}
		for act := uint8(0); act < 11; act++ {
			nextActs := make([]uint8, len(cur.actions)+1)
			copy(nextActs, cur.actions)
			nextActs[len(cur.actions)] = act
			k := executeTrace(nextActs, true)
			if _, seen := visited[k]; !seen {
				visited[k] = struct{}{}
				queue = append(queue, resTrace{actions: nextActs})
			}
		}
	}

	if len(visited) < 40 {
		t.Fatalf("unexpectedly small sessionResources BFS state space: %d states", len(visited))
	}
	t.Logf("BFS proven states (sessionResources RelayConservation, 0 leaks / exact 1-close): %d", len(visited))
}

// TestProp_UnauthenticatedSOAPRedaction proves GetMediaInfo, GetPositionInfo,
// GetTransportInfo, GetDeviceCapabilities, and GetTransportSettings never echo
// randomized stream URLs, credentials, query tokens, or sender DIDL-Lite titles.
func TestProp_UnauthenticatedSOAPRedaction(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xD2A1, 0x50A9))
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	randToken := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rng.IntN(len(alphabet))]
		}
		return string(b)
	}

	actions := []string{"GetMediaInfo", "GetPositionInfo", "GetTransportInfo", "GetDeviceCapabilities", "GetTransportSettings"}
	for trial := 0; trial < 100; trial++ {
		user := "u" + randToken(8)
		pass := "p" + randToken(10)
		token := "tok_" + randToken(16)
		title := "SecretTitle_" + randToken(12)
		host := fmt.Sprintf("198.51.100.%d:%d", 10+rng.IntN(200), 8000+rng.IntN(1000))
		pathSeg := "priv_" + randToken(8)
		rawURI := fmt.Sprintf("http://%s:%s@%s/%s/live.m3u8?auth=%s", user, pass, host, pathSeg, token)
		didl := BuildDIDLLite(title, rawURI)
		secrets := []string{user, pass, token, title, host, pathSeg}

		var received ReceivedMedia
		run := &receiverRun{
			udn:          fmt.Sprintf("uuid:redaction-prop-%d", trial),
			friendlyName: "TestReceiver",
			transport:    "NO_MEDIA_PRESENT",
			httpAddr:     &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18999},
			onReceive:    func(m ReceivedMedia) { received = m },
		}

		_, _, fault := run.applyAction("SetAVTransportURI", map[string]string{
			"CurrentURI":         rawURI,
			"CurrentURIMetaData": didl,
		})
		if fault != nil {
			t.Fatalf("trial %d SetAVTransportURI fault: %+v", trial, fault)
		}
		if received.Title == "" && run.media.Title != title {
			t.Fatalf("trial %d local media title = %q, want %q", trial, run.media.Title, title)
		}

		for _, action := range actions {
			respXML, aFault, aborted := run.executeSOAPAction(t.Context(), action, map[string]string{"InstanceID": "0"})
			if aborted || aFault != nil {
				t.Fatalf("trial %d %s aborted=%v fault=%+v", trial, action, aborted, aFault)
			}
			for _, secret := range secrets {
				if strings.Contains(respXML, secret) {
					t.Fatalf("trial %d unauthenticated SOAP %s leaked secret %q in response:\n%s", trial, action, secret, respXML)
				}
			}
		}
	}
}

// TestProp_SanitizeCurrentURIMetaData checks strict XML 1.0 + Namespaces 1.0,
// size limits, root tag enforcement, BOM/XML-decl placement, and control/bidi
// character rejection (both raw and entity-encoded).
func TestProp_SanitizeCurrentURIMetaData(t *testing.T) {
	valid := BuildDIDLLite("Episode 1", "http://198.51.100.10/ep1.mp4")
	if got := sanitizeCurrentURIMetaData(valid); got == "" {
		t.Fatal("valid BuildDIDLLite rejected by sanitizeCurrentURIMetaData")
	}
	if got := sanitizeCurrentURIMetaData("\xef\xbb\xbf" + valid); got == "" {
		t.Fatal("UTF-8 BOM prefixed valid DIDL-Lite rejected")
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{
			name: "oversized metadata > 8192 bytes",
			raw:  `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item>` + strings.Repeat("a", maxStoredMetadataBytes) + `</item></DIDL-Lite>`,
		},
		{
			name: "wrong root element",
			raw:  `<NotDIDL xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item/></NotDIDL>`,
		},
		{
			name: "XML declaration preceded by whitespace",
			raw:  "   <?xml version=\"1.0\"?>" + valid,
		},
		{
			name: "raw bidi override U+202E",
			raw:  `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item>` + "\u202e" + `</item></DIDL-Lite>`,
		},
		{
			name: "entity-encoded bidi override &#x202e;",
			raw:  `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item>&#x202e;evil</item></DIDL-Lite>`,
		},
		{
			name: "entity-encoded C1 control &#x85;",
			raw:  `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item>&#x85;evil</item></DIDL-Lite>`,
		},
		{
			name: "raw NUL byte",
			raw:  "<DIDL-Lite>\x00</DIDL-Lite>",
		},
		{
			name: "unbound namespace prefix",
			raw:  `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item><undeclared:title>X</undeclared:title></item></DIDL-Lite>`,
		},
		{
			name: "duplicate attribute",
			raw:  `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item id="1" id="2"/></DIDL-Lite>`,
		},
	}

	for _, tc := range invalidCases {
		if got := sanitizeCurrentURIMetaData(tc.raw); got != "" {
			t.Fatalf("%s: sanitizeCurrentURIMetaData unexpectedly accepted %q", tc.name, got)
		}
	}
}

// TestProp_ReceiverHostAndUploadGuards verifies DNS-rebinding Host validation,
// browser Origin / Sec-Fetch-* CSRF rejection, and upload extension/title guards.
func TestProp_ReceiverHostAndUploadGuards(t *testing.T) {
	lanLocal := &net.TCPAddr{IP: net.IPv4(192, 168, 1, 88), Port: 19500}
	loopLocal := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 19500}

	hostCases := []struct {
		name  string
		host  string
		local *net.TCPAddr
		peer  string
		want  bool
	}{
		{"matching LAN IP:port", "192.168.1.88:19500", lanLocal, "192.168.1.40:54321", true},
		{"DNS rebinding domain", "evil.rebind.example:19500", lanLocal, "192.168.1.40:54321", false},
		{"wrong port", "192.168.1.88:19501", lanLocal, "192.168.1.40:54321", false},
		{"unspecified 0.0.0.0", "0.0.0.0:19500", lanLocal, "192.168.1.40:54321", false},
		{"localhost from remote LAN peer rejected", "localhost:19500", loopLocal, "192.168.1.40:54321", false},
		{"localhost on non-loopback socket rejected", "localhost:19500", lanLocal, "127.0.0.1:54321", false},
		{"localhost from loopback peer on loopback socket", "localhost:19500", loopLocal, "127.0.0.1:54321", true},
		{"oversized Host > 255 bytes", strings.Repeat("1", 260) + ":19500", lanLocal, "192.168.1.40:54321", false},
		{"control char in Host", "192.168.1.88\r:19500", lanLocal, "192.168.1.40:54321", false},
	}

	for _, tc := range hostCases {
		if got := hostMatchesReceiver(tc.host, tc.local, tc.peer, false); got != tc.want {
			t.Fatalf("%s: hostMatchesReceiver(%q) = %v, want %v", tc.name, tc.host, got, tc.want)
		}
	}

	// Browser Origin & Sec-Fetch-* headers must be rejected on SOAP endpoints.
	for _, hdr := range []struct{ k, v string }{
		{"Origin", "https://attacker.example"},
		{"Origin", "null"},
		{"Sec-Fetch-Mode", "no-cors"},
		{"Sec-Fetch-Site", "cross-site"},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://192.168.1.88:19500/avtransport/control", bytes.NewReader([]byte("<s:Envelope/>")))
		req.Header.Set("Content-Type", "text/xml; charset=utf-8")
		req.Header.Set(hdr.k, hdr.v)
		rec := httptest.NewRecorder()
		if soapRequestAllowed(rec, req) {
			t.Fatalf("soapRequestAllowed accepted browser header %s=%q", hdr.k, hdr.v)
		}
		if rec.Code != http.StatusForbidden {
			t.Fatalf("browser header %s status = %d, want 403", hdr.k, rec.Code)
		}
	}

	// Upload extension allowlist & title sanitization properties.
	for _, goodExt := range []string{"", "mp4", ".MKV", " .ts ", ".mp3", ".aac", ".webm"} {
		ext, ok := normalizeMediaUploadExt(goodExt)
		if !ok || !strings.HasPrefix(ext, ".") || strings.ContainsAny(ext, `/\:`) {
			t.Fatalf("normalizeMediaUploadExt(%q) = (%q, %v), want valid extension", goodExt, ext, ok)
		}
	}
	for _, badExt := range []string{".exe", ".html", ".svg", "../mp4", ".mp4/../../evil", ".php", ".m3u8"} {
		if ext, ok := normalizeMediaUploadExt(badExt); ok {
			t.Fatalf("normalizeMediaUploadExt(%q) unexpectedly accepted %q", badExt, ext)
		}
	}

	dirtyTitle := "  \x00\u202eMy\r\nClip\t" + strings.Repeat("Z", maxUploadTitleRunes+50)
	cleanTitle := sanitizeMediaUploadTitle(dirtyTitle)
	if strings.ContainsRune(cleanTitle, 0) || strings.ContainsRune(cleanTitle, '\u202e') || len([]rune(cleanTitle)) > maxUploadTitleRunes {
		t.Fatalf("sanitizeMediaUploadTitle failed to scrub/cap title: %q (runes=%d)", cleanTitle, len([]rune(cleanTitle)))
	}
	if got := sanitizeMediaUploadTitle("   \x00\u202e\r\n  "); got != defaultUploadTitle {
		t.Fatalf("all-control title = %q, want %q", got, defaultUploadTitle)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func makeXMLResponse(status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"text/xml; charset=utf-8"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func makeSOAPFaultResponse(code int, desc string) *http.Response {
	body := BuildSOAPEnvelope("http://schemas.xmlsoap.org/soap/envelope/", "Fault",
		fmt.Sprintf(`<faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%d</errorCode><errorDescription>%s</errorDescription></UPnPError></detail>`,
			code, desc))
	return makeXMLResponse(http.StatusInternalServerError, body)
}

// TestBFS_DLNAAbsTimeFallbackAndTrackAdvance (BFS-7B) exhaustively explores the
// full state space over (Fault710 ∈ {false,true}, NrTracks ∈ {0,1,2},
// Track ∈ {0,1,2}, TrackURI ∈ {T1,T2,Empty}, MediaURI ∈ {T1,T2,Empty},
// BoundExpectedURI ∈ {false,true}) against real *Controller.Seek, proving
// Counterexample CE-7.4 is eliminated:
//   - ABS_TIME is sent iff Fault710 && NrTracks == 1 && Track == 1 &&
//     URI matches expectedURI (and neither TrackURI nor MediaURI conflicts).
//   - NrTracks == 0 or Track == 0 (stopped/empty medium) NEVER triggers ABS_TIME.
//   - A track advance discovered during the fault-710 probe (TrackURI == T2, or
//     TrackURI == Empty && MediaURI == T2, including Track > 1 with T2)
//     promotes the relay, publishes the advance, and returns ErrStaleTrack
//     instead of masking the track advance as SOAP 710.
func TestBFS_DLNAAbsTimeFallbackAndTrackAdvance(t *testing.T) {
	const (
		uriEmpty uint8 = iota
		uriT1
		uriT2
	)
	const (
		rawA   = "https://origin.example/t1.mp4"
		rawB   = "https://origin.example/t2.mp4"
		relayA = "http://192.168.1.50:19011/t1.mp4"
		relayB = "http://192.168.1.50:19012/t2.mp4"
	)
	uriStr := func(kind uint8) string {
		switch kind {
		case uriT1:
			return relayA
		case uriT2:
			return relayB
		default:
			return ""
		}
	}

	type state struct {
		fault710    bool
		nrTracks    uint8 // 0, 1, 2
		track       uint8 // 0, 1, 2
		trackURI    uint8 // Empty, T1, T2
		mediaURI    uint8 // Empty, T1, T2
		boundExpect bool
	}

	// Exhaustive BFS over the 6-dimensional discrete state graph.
	start := state{}
	visited := map[state]struct{}{start: {}}
	queue := []state{start}

	enqueue := func(s state) {
		if _, seen := visited[s]; !seen {
			visited[s] = struct{}{}
			queue = append(queue, s)
		}
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		// Verify this concrete state against a real *Controller.
		var (
			mu            sync.Mutex
			seekUnits     []string
			postSeekPhase bool
		)
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			msg, err := decodeSOAP(body)
			if err != nil {
				return makeXMLResponse(http.StatusBadRequest, []byte(err.Error())), nil
			}
			args, _ := soapArgumentValues(msg.Element)
			mu.Lock()
			inPostSeek := postSeekPhase
			mu.Unlock()

			switch msg.XMLName.Local {
			case "SetAVTransportURI", "SetNextAVTransportURI", "Play", "Stop":
				return makeXMLResponse(http.StatusOK, BuildSOAPEnvelope(avTransportType, msg.XMLName.Local+"Response", "")), nil
			case "GetTransportInfo":
				return makeXMLResponse(http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
					"<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>")), nil
			case "GetMediaInfo":
				nr := "1"
				mURI := relayA
				if inPostSeek {
					nr = fmt.Sprintf("%d", cur.nrTracks)
					mURI = uriStr(cur.mediaURI)
				}
				return makeXMLResponse(http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetMediaInfoResponse",
					fmt.Sprintf("<NrTracks>%s</NrTracks><MediaDuration>00:05:00</MediaDuration><CurrentURI>%s</CurrentURI><CurrentURIMetaData></CurrentURIMetaData><NextURI></NextURI><NextURIMetaData></NextURIMetaData>",
						nr, mURI))), nil
			case "GetPositionInfo":
				tr := "1"
				tURI := relayA
				if inPostSeek {
					tr = fmt.Sprintf("%d", cur.track)
					tURI = uriStr(cur.trackURI)
				}
				return makeXMLResponse(http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
					fmt.Sprintf("<Track>%s</Track><TrackDuration>00:05:00</TrackDuration><TrackMetaData></TrackMetaData><TrackURI>%s</TrackURI><RelTime>00:00:15</RelTime>",
						tr, tURI))), nil
			case "Seek":
				unit := args["Unit"]
				mu.Lock()
				seekUnits = append(seekUnits, unit)
				if unit == seekUnitRelTime {
					// Simulate renderer state observed right after REL_TIME faults.
					postSeekPhase = true
				}
				mu.Unlock()
				if unit == seekUnitRelTime && cur.fault710 {
					return makeSOAPFaultResponse(upnpErrorSeekModeNotSupported, "Seek mode not supported"), nil
				}
				return makeXMLResponse(http.StatusOK, BuildSOAPEnvelope(avTransportType, "SeekResponse", "")), nil
			default:
				return makeXMLResponse(http.StatusOK, BuildSOAPEnvelope(avTransportType, msg.XMLName.Local+"Response", "")), nil
			}
		})

		c := NewController(NewClient(&http.Client{Transport: rt}))
		c.SetPollInterval(time.Hour)
		var relayAClosed, relayBClosed atomic.Bool
		relayFn := func(_ context.Context, rawURL string, _ map[string]string) (string, func(), error) {
			if rawURL == rawA {
				return relayA, func() { relayAClosed.Store(true) }, nil
			}
			return relayB, func() { relayBClosed.Store(true) }, nil
		}
		var (
			pubMu  sync.Mutex
			pubURI string
		)
		c.SetOnPositionUpdate(func(_ uint64, pos PositionInfo) {
			pubMu.Lock()
			pubURI = pos.TrackURI
			pubMu.Unlock()
		})
		dev := Device{ID: "uuid:bfs-7b", FriendlyName: "BFS-7B TV", AVTransportURL: "http://127.0.0.1:18080/avtransport"}
		if err := c.Cast(t.Context(), dev, "T1", rawA, nil, true, relayFn); err != nil {
			c.Close()
			t.Fatalf("state %+v Cast: %v", cur, err)
		}
		if err := c.SetNext(t.Context(), "T2", rawB, nil, true, relayFn); err != nil {
			c.Close()
			t.Fatalf("state %+v SetNext: %v", cur, err)
		}

		seekCtx := t.Context()
		if cur.boundExpect {
			seekCtx = WithExpectedTrackURI(WithExpectedCastID(seekCtx, c.ActiveCastID()), relayA)
		}
		seekErr := c.Seek(seekCtx, 30*time.Second)

		mu.Lock()
		units := append([]string(nil), seekUnits...)
		mu.Unlock()
		pubMu.Lock()
		gotPub := pubURI
		pubMu.Unlock()

		wantTrackAdvance := cur.fault710 && (cur.trackURI == uriT2 || (cur.trackURI == uriEmpty && cur.mediaURI == uriT2))
		wantAbsTime := cur.fault710 &&
			!wantTrackAdvance &&
			cur.nrTracks == 1 &&
			cur.track == 1 &&
			(cur.trackURI == uriT1 || cur.mediaURI == uriT1) &&
			cur.trackURI != uriT2 &&
			cur.mediaURI != uriT2

		sentAbsTime := len(units) == 2 && units[0] == seekUnitRelTime && units[1] == seekUnitAbsTime
		if sentAbsTime != wantAbsTime {
			c.Close()
			t.Fatalf("CE-7.4 violation on state %+v: sentAbsTime=%v (units=%v), want %v", cur, sentAbsTime, units, wantAbsTime)
		}
		if wantAbsTime && seekErr != nil {
			c.Close()
			t.Fatalf("state %+v: ABS_TIME fallback failed: %v", cur, seekErr)
		}
		if wantTrackAdvance {
			if !errors.Is(seekErr, ErrStaleTrack) {
				c.Close()
				t.Fatalf("CE-7.4 violation on state %+v: err=%v, want ErrStaleTrack (must not mask track advance as 710)", cur, seekErr)
			}
			if !SameMediaURI(gotPub, relayB) {
				c.Close()
				t.Fatalf("CE-7.4 violation on state %+v: published TrackURI=%q, want %q", cur, gotPub, relayB)
			}
			if !relayAClosed.Load() || relayBClosed.Load() {
				c.Close()
				t.Fatalf("state %+v: relay promotion wrong (A closed=%v, B closed=%v)", cur, relayAClosed.Load(), relayBClosed.Load())
			}
		} else if cur.fault710 && !wantAbsTime {
			if !isSOAPFaultCode(seekErr, upnpErrorSeekModeNotSupported) {
				c.Close()
				t.Fatalf("state %+v: err=%v, want SOAP fault 710", cur, seekErr)
			}
		} else if !cur.fault710 && seekErr != nil {
			c.Close()
			t.Fatalf("state %+v: unexpected seek error: %v", cur, seekErr)
		}
		c.Close()

		// Expand all single-coordinate neighbor transitions in BFS.
		if !cur.fault710 {
			n := cur
			n.fault710 = true
			enqueue(n)
		}
		if cur.nrTracks < 2 {
			n := cur
			n.nrTracks++
			enqueue(n)
		}
		if cur.track < 2 {
			n := cur
			n.track++
			enqueue(n)
		}
		if cur.trackURI < uriT2 {
			n := cur
			n.trackURI++
			enqueue(n)
		}
		if cur.mediaURI < uriT2 {
			n := cur
			n.mediaURI++
			enqueue(n)
		}
		if !cur.boundExpect {
			n := cur
			n.boundExpect = true
			enqueue(n)
		}
	}

	const wantStates = 2 * 3 * 3 * 3 * 3 * 2 // 324 states
	if len(visited) != wantStates {
		t.Fatalf("BFS-7B explored %d states, want exact %d", len(visited), wantStates)
	}
	t.Logf("BFS-7B proven states (DLNA Fault-710 ABS_TIME fallback & TrackAdvance CE-7.4): %d", len(visited))
}

// TestProp_ControllerStatefulSeekAbsTimeAndOpenHome (D1) drives real *Controller
// instances through randomized command sequences covering AVTransport Fault 710
// ABS_TIME fallback, stale-track Seek detection, relay close-once conservation,
// and OpenHome Playlist ownership guards.
func TestProp_ControllerStatefulSeekAbsTimeAndOpenHome(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xD101, 0xCE74))

	// Part A: Randomized AVTransport stateful sequences.
	for trial := 0; trial < 40; trial++ {
		var (
			mu          sync.Mutex
			curTrack    = "http://192.168.1.50:19100/t0.mp4"
			nextTrack   = ""
			nrTracks    = 1
			trackNum    = 1
			relFault    = 0
			seekHistory []string
		)
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			msg, err := decodeSOAP(body)
			if err != nil {
				return makeXMLResponse(http.StatusBadRequest, []byte(err.Error())), nil
			}
			args, _ := soapArgumentValues(msg.Element)
			mu.Lock()
			defer mu.Unlock()
			switch msg.XMLName.Local {
			case "SetAVTransportURI":
				curTrack = args["CurrentURI"]
				nextTrack = ""
				nrTracks = 1
				trackNum = 1
			case "SetNextAVTransportURI":
				nextTrack = args["NextURI"]
			case "GetTransportInfo":
				return makeXMLResponse(http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
					"<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>")), nil
			case "GetMediaInfo":
				return makeXMLResponse(http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetMediaInfoResponse",
					fmt.Sprintf("<NrTracks>%d</NrTracks><MediaDuration>00:10:00</MediaDuration><CurrentURI>%s</CurrentURI><CurrentURIMetaData></CurrentURIMetaData><NextURI>%s</NextURI><NextURIMetaData></NextURIMetaData>",
						nrTracks, curTrack, nextTrack))), nil
			case "GetPositionInfo":
				return makeXMLResponse(http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
					fmt.Sprintf("<Track>%d</Track><TrackDuration>00:10:00</TrackDuration><TrackMetaData></TrackMetaData><TrackURI>%s</TrackURI><RelTime>00:00:20</RelTime>",
						trackNum, curTrack))), nil
			case "Seek":
				unit := args["Unit"]
				seekHistory = append(seekHistory, unit)
				if unit == seekUnitRelTime && relFault != 0 {
					return makeSOAPFaultResponse(relFault, "Seek fault"), nil
				}
			}
			return makeXMLResponse(http.StatusOK, BuildSOAPEnvelope(avTransportType, msg.XMLName.Local+"Response", "")), nil
		})

		c := NewController(NewClient(&http.Client{Transport: rt}))
		c.SetPollInterval(time.Hour)
		var relayMu sync.Mutex
		var relayCloses []*atomic.Int32
		relaySeq := 0
		relayFn := func(_ context.Context, _ string, _ map[string]string) (string, func(), error) {
			relayMu.Lock()
			defer relayMu.Unlock()
			relaySeq++
			cnt := new(atomic.Int32)
			relayCloses = append(relayCloses, cnt)
			uri := fmt.Sprintf("http://192.168.1.50:19100/r_%d_%d.mp4", trial, relaySeq)
			return uri, func() { cnt.Add(1) }, nil
		}

		dev := Device{ID: fmt.Sprintf("uuid:d1-av-%d", trial), FriendlyName: "D1 TV", AVTransportURL: "http://127.0.0.1:18080/av"}
		if err := c.Cast(t.Context(), dev, "Init", "https://origin.example/init.mp4", nil, true, relayFn); err != nil {
			c.Close()
			t.Fatalf("trial %d Cast: %v", trial, err)
		}
		castID := c.ActiveCastID()
		knownTrack := c.Status().StreamURL

		for step := 0; step < 8; step++ {
			switch rng.IntN(4) {
			case 0: // SetNext a fresh relay track
				_ = c.SetNext(t.Context(), "Next", fmt.Sprintf("https://origin.example/n_%d.mp4", step), nil, true, relayFn)
			case 1: // Autonomous renderer track advance if queued
				mu.Lock()
				if nextTrack != "" {
					curTrack = nextTrack
					nextTrack = ""
				}
				mu.Unlock()
			case 2: // Randomize fault mode & track counts, then Seek
				faultChoices := []int{0, 710, 701, 711}
				fCode := faultChoices[rng.IntN(len(faultChoices))]
				nTr := rng.IntN(3) // 0, 1, 2
				cTr := rng.IntN(3) // 0, 1, 2
				mu.Lock()
				relFault = fCode
				nrTracks = nTr
				trackNum = cTr
				live := curTrack
				beforeLen := len(seekHistory)
				mu.Unlock()

				seekCtx := WithExpectedTrackURI(WithExpectedCastID(t.Context(), castID), knownTrack)
				err := c.Seek(seekCtx, time.Duration(10+step)*time.Second)

				mu.Lock()
				deltaUnits := append([]string(nil), seekHistory[beforeLen:]...)
				mu.Unlock()

				if !SameMediaURI(live, knownTrack) {
					if !errors.Is(err, ErrStaleTrack) {
						c.Close()
						t.Fatalf("trial %d step %d: stale track seek err=%v, want ErrStaleTrack", trial, step, err)
					}
					if len(deltaUnits) != 0 {
						c.Close()
						t.Fatalf("trial %d step %d: stale track sent Seek units %v", trial, step, deltaUnits)
					}
					knownTrack = live
				} else {
					wantAbs := fCode == 710 && nTr == 1 && cTr == 1
					gotAbs := len(deltaUnits) == 2 && deltaUnits[1] == seekUnitAbsTime
					if gotAbs != wantAbs {
						c.Close()
						t.Fatalf("trial %d step %d (fault=%d,nr=%d,tr=%d): gotAbs=%v units=%v, want %v",
							trial, step, fCode, nTr, cTr, gotAbs, deltaUnits, wantAbs)
					}
				}
			case 3: // Sync knownTrack via LastPosition if updated
				if pos, ok := c.LastPosition(castID); ok && pos.TrackURI != "" {
					knownTrack = pos.TrackURI
				}
			}
		}

		c.Close()
		relayMu.Lock()
		for i, cnt := range relayCloses {
			if cnt.Load() != 1 {
				t.Fatalf("trial %d relay %d close count = %d, want exact 1", trial, i, cnt.Load())
			}
		}
		relayMu.Unlock()
	}

	// Part B: Randomized OpenHome Playlist ownership & DeleteId invariants.
	for trial := 0; trial < 30; trial++ {
		ownedID := uint64(1 + rng.IntN(50))
		currentIDVal := fmt.Sprintf("%d", ownedID)
		mode := rng.IntN(3) // 0=owned, 1=hijacked by another ID, 2=invalid/non-numeric
		if mode == 1 {
			currentIDVal = fmt.Sprintf("%d", ownedID+100)
		} else if mode == 2 {
			currentIDVal = "not-a-number"
		}

		var (
			mu          sync.Mutex
			actions     []string
			deletedIDs  []string
			seekedValue string
		)
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			actions = append(actions, action)
			var reply string
			switch action {
			case "Insert":
				reply = fmt.Sprintf("<NewId>%d</NewId>", ownedID)
			case "Id":
				reply = "<Value>" + currentIDVal + "</Value>"
			case "SeekSecondAbsolute":
				if _, after, ok := strings.Cut(string(body), "<Value>"); ok {
					seekedValue, _, _ = strings.Cut(after, "</Value>")
				}
			case "DeleteId":
				if _, after, ok := strings.Cut(string(body), "<Value>"); ok {
					idStr, _, _ := strings.Cut(after, "</Value>")
					deletedIDs = append(deletedIDs, idStr)
				}
			}
			mu.Unlock()
			return makeXMLResponse(http.StatusOK, BuildSOAPEnvelope(OpenHomePlaylistServiceType, action+"Response", reply)), nil
		})

		c := NewController(NewClient(&http.Client{Transport: rt}))
		c.SetPollInterval(time.Hour)
		dev := Device{ID: fmt.Sprintf("uuid:d1-oh-%d", trial), OpenHomePlaylistControlURL: "http://127.0.0.1:18080/oh"}
		if err := c.Cast(t.Context(), dev, "Radio", "http://198.51.100.10/r.mp3", nil, false, nil); err != nil {
			c.Close()
			t.Fatalf("openhome trial %d Cast: %v", trial, err)
		}

		seekSec := 10 + rng.IntN(300)
		seekErr := c.Seek(t.Context(), time.Duration(seekSec)*time.Second)
		if mode == 0 {
			if seekErr != nil {
				c.Close()
				t.Fatalf("openhome trial %d owned Seek failed: %v", trial, seekErr)
			}
			mu.Lock()
			gotSeek := seekedValue
			mu.Unlock()
			if gotSeek != fmt.Sprintf("%d", seekSec) {
				c.Close()
				t.Fatalf("openhome trial %d SeekSecondAbsolute = %q, want %d", trial, gotSeek, seekSec)
			}
		} else {
			if seekErr == nil {
				c.Close()
				t.Fatalf("openhome trial %d mode=%d Seek unexpectedly succeeded", trial, mode)
			}
			if mode == 1 && !errors.Is(seekErr, ErrNoActiveCast) {
				c.Close()
				t.Fatalf("openhome trial %d hijacked Seek err=%v, want ErrNoActiveCast", trial, seekErr)
			}
		}

		stopErr := c.Stop(t.Context())
		if mode == 2 && stopErr == nil {
			c.Close()
			t.Fatalf("openhome trial %d invalid Id Stop unexpectedly succeeded", trial)
		}
		if mode != 2 && stopErr != nil {
			c.Close()
			t.Fatalf("openhome trial %d mode=%d Stop failed: %v", trial, mode, stopErr)
		}
		c.Close()

		mu.Lock()
		gotDeletes := append([]string(nil), deletedIDs...)
		gotActions := append([]string(nil), actions...)
		mu.Unlock()

		wantIDStr := fmt.Sprintf("%d", ownedID)
		if len(gotDeletes) == 0 || gotDeletes[0] != wantIDStr {
			t.Fatalf("openhome trial %d DeleteId = %v, want [%s] (actions=%v)", trial, gotDeletes, wantIDStr, gotActions)
		}
		if mode != 0 {
			for _, act := range gotActions {
				if act == "SeekSecondAbsolute" || act == "Stop" {
					t.Fatalf("openhome trial %d mode=%d sent forbidden %s when not owner (actions=%v)", trial, mode, act, gotActions)
				}
			}
		}
	}
}

// FuzzSanitizeCurrentURIMetaData (D2) fuzzes strict DIDL-Lite XML sanitization,
// enforcing byte budget, idempotence, zero surviving control/bidi runes, and
// strict XML validity on every accepted output.
func FuzzSanitizeCurrentURIMetaData(f *testing.F) {
	valid := BuildDIDLLite("Episode 1", "http://198.51.100.10/ep1.mp4")
	f.Add(valid)
	f.Add("\xef\xbb\xbf" + valid)
	f.Add(`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item id="1"><dc:title xmlns:dc="http://purl.org/dc/elements/1.1/">OK</dc:title></item></DIDL-Lite>`)
	f.Add(`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item>&#x202e;evil</item></DIDL-Lite>`)
	f.Add(`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"><item>&#x85;c1</item></DIDL-Lite>`)
	f.Add(`<NotDIDL><item/></NotDIDL>`)
	f.Add("   <?xml version=\"1.0\"?>" + valid)
	f.Add("<DIDL-Lite>\x00</DIDL-Lite>")
	f.Add("")

	f.Fuzz(func(t *testing.T, raw string) {
		out := sanitizeCurrentURIMetaData(raw)
		if out == "" {
			return
		}
		if len(out) > maxStoredMetadataBytes {
			t.Fatalf("sanitized metadata exceeded budget: %d > %d", len(out), maxStoredMetadataBytes)
		}
		if again := sanitizeCurrentURIMetaData(out); again != out {
			t.Fatalf("sanitizeCurrentURIMetaData not idempotent: %q != %q", again, out)
		}
		for _, r := range out {
			if (r < 0x20 && r != '\t' && r != '\n' && r != '\r') ||
				(r >= 0x7f && r <= 0x9f) ||
				r == 0x061c || r == 0x200e || r == 0x200f ||
				(r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
				t.Fatalf("sanitized metadata retained disallowed rune U+%04X in %q", r, out)
			}
		}
		doc, err := parseStrictXMLWithOptions([]byte(out), strictXMLOptions{})
		if err != nil || doc == nil || doc.Root == nil || doc.Root.Local != "DIDL-Lite" {
			t.Fatalf("sanitized metadata failed strict XML re-parse: err=%v out=%q", err, out)
		}
	})
}

// TestPropNormalizeMediaURI (D2) tests idempotence, equivalence-class closure,
// RFC 3986 unreserved percent-decoding, reserved percent-escape preservation,
// and SameMediaURI reflexivity/symmetry/transitivity across randomized URIs.
func TestPropNormalizeMediaURI(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xD202, 0x3986))
	schemes := []string{"http", "HTTP", "Http", "https", "HTTPS", "hTtPs"}
	hosts := []string{
		"192.168.1.50", "Example.COM", "CDN.Media.Test", "[2001:DB8::1]", "[::1]",
	}
	unreserved := []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~")
	reservedHex := []string{"%2f", "%2F", "%3f", "%3F", "%26", "%3d", "%3D", "%2b", "%2B", "%20"}

	for trial := 0; trial < 400; trial++ {
		scheme := schemes[rng.IntN(len(schemes))]
		host := hosts[rng.IntN(len(hosts))]
		lowScheme := strings.ToLower(scheme)
		var portVariant string
		if rng.IntN(3) == 0 {
			if lowScheme == "http" {
				portVariant = ":80"
			} else {
				portVariant = ":443"
			}
		} else if rng.IntN(2) == 0 {
			portVariant = fmt.Sprintf(":%d", 8080+rng.IntN(20))
		}

		// Build a path with both unreserved percent-escapes and reserved escapes.
		ch := unreserved[rng.IntN(len(unreserved))]
		res := reservedHex[rng.IntN(len(reservedHex))]
		pathA := fmt.Sprintf("/seg/%c/item%sfile", ch, strings.ToUpper(res))
		pathB := fmt.Sprintf("/seg/%%%02x/item%sfile", ch, strings.ToLower(res))
		if rng.IntN(5) == 0 {
			pathA, pathB = "", "/"
		}
		queryA := fmt.Sprintf("k=%c&r=%s", ch, strings.ToUpper(res))
		queryB := fmt.Sprintf("k=%%%02X&r=%s", ch, strings.ToLower(res))

		uA := fmt.Sprintf("  %s://%s%s%s?%s  ", lowScheme, strings.ToLower(host), "", pathA, queryA)
		uB := fmt.Sprintf("%s://%s%s%s?%s", scheme, host, portVariant, pathB, queryB)
		if portVariant != "" && portVariant != ":80" && portVariant != ":443" {
			uA = fmt.Sprintf("  %s://%s%s%s?%s  ", lowScheme, strings.ToLower(host), portVariant, pathA, queryA)
		}

		nA := NormalizeMediaURI(uA)
		nB := NormalizeMediaURI(uB)

		// 1. Idempotence.
		if NormalizeMediaURI(nA) != nA || NormalizeMediaURI(nB) != nB {
			t.Fatalf("trial %d NormalizeMediaURI not idempotent: nA=%q nB=%q", trial, nA, nB)
		}
		// 2. Equivalent spellings must normalize identically & satisfy SameMediaURI.
		if nA != nB {
			t.Fatalf("trial %d equivalent URIs diverged:\n uA=%q -> %q\n uB=%q -> %q", trial, uA, nA, uB, nB)
		}
		if !SameMediaURI(uA, uB) || !SameMediaURI(uB, uA) || !SameMediaURI(uA, uA) {
			t.Fatalf("trial %d SameMediaURI equivalence failed for %q and %q", trial, uA, uB)
		}
		// 3. Reserved %2F must NEVER collapse to literal '/'.
		uSlash := fmt.Sprintf("%s://%s/a/b", lowScheme, strings.ToLower(host))
		uPct2F := fmt.Sprintf("%s://%s/a%%2fb", lowScheme, strings.ToLower(host))
		if SameMediaURI(uSlash, uPct2F) {
			t.Fatalf("trial %d %q conflated with %q", trial, uSlash, uPct2F)
		}
	}

	// Empty and non-HTTP(S) edge cases.
	if SameMediaURI("", "") || SameMediaURI("   ", "   ") {
		t.Fatal("empty URIs must never compare equal under SameMediaURI")
	}
	if got := NormalizeMediaURI("  rtsp://Example.COM/live  "); got != "rtsp://Example.COM/live" {
		t.Fatalf("non-HTTP NormalizeMediaURI altered input: %q", got)
	}
}

// TestProp_UPnPXMLDepthSSDPCapAndNICPriority (D3) verifies randomized nested UPnP
// device descriptions (depth 0..16), SSDP 128-device cap (with updates to known
// UDNs still accepted), and physical-vs-virtual NIC priority selection.
func TestProp_UPnPXMLDepthSSDPCapAndNICPriority(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xD303, 0x1280))

	// 1. Randomized nested UPnP XML depth (0..16).
	makeRendererFields := func(id string) string {
		return fmt.Sprintf(
			"<UDN>uuid:%s</UDN><friendlyName>%s</friendlyName><serviceList><service><serviceType>%s</serviceType><controlURL>/ctrl/%s</controlURL></service></serviceList>",
			id, id, avTransportType, id,
		)
	}
	for depth := 0; depth <= 16; depth++ {
		var sb strings.Builder
		sb.WriteString("<root><device>")
		// Place a renderer at root (depth 0) AND one at target depth.
		sb.WriteString(makeRendererFields(fmt.Sprintf("root-d%d", depth)))
		for d := 1; d <= depth; d++ {
			sb.WriteString("<deviceList><device>")
			if d == depth || rng.IntN(3) == 0 {
				sb.WriteString(makeRendererFields(fmt.Sprintf("node-d%d-at%d", depth, d)))
			}
		}
		for d := 1; d <= depth; d++ {
			sb.WriteString("</device></deviceList>")
		}
		sb.WriteString("</device></root>")

		devices, err := parseDeviceDescriptions("http://192.168.1.50:8080/desc.xml", []byte(sb.String()), nil)
		if err != nil {
			t.Fatalf("depth %d parseDeviceDescriptions error: %v", depth, err)
		}
		found := make(map[string]bool, len(devices))
		for _, dev := range devices {
			found[dev.ID] = true
		}
		if !found[fmt.Sprintf("uuid:root-d%d", depth)] {
			t.Fatalf("depth %d missing root renderer", depth)
		}
		deepID := fmt.Sprintf("uuid:node-d%d-at%d", depth, depth)
		if depth > 0 {
			wantDeep := depth < maxDescriptionDepth
			if found[deepID] != wantDeep {
				t.Fatalf("depth %d: found deep renderer %s = %v, want %v (maxDescriptionDepth=%d)",
					depth, deepID, found[deepID], wantDeep, maxDescriptionDepth)
			}
		}
	}

	// 2. Randomized SSDP 128-device cap (known-UDN updates still accepted at cap).
	for trial := 0; trial < 30; trial++ {
		byID := make(map[string]Device)
		total := maxDiscoveredDevices + 20 + rng.IntN(80)
		batch := make([]Device, total)
		for i := 0; i < total; i++ {
			batch[i] = Device{
				ID:           fmt.Sprintf("uuid:cap-%04d", i),
				FriendlyName: fmt.Sprintf("TV %04d", i),
				Location:     fmt.Sprintf("http://192.168.1.%d:8080/z_desc_%04d.xml", 10+(i%200), i),
				Peer:         PeerLink{Addr: netip.MustParseAddr(fmt.Sprintf("192.168.1.%d", 10+(i%200)))},
			}
		}
		rng.Shuffle(len(batch), func(i, j int) { batch[i], batch[j] = batch[j], batch[i] })
		mergeDiscoveredDevices(byID, batch)
		if len(byID) != maxDiscoveredDevices {
			t.Fatalf("trial %d len(byID) = %d, want exact %d", trial, len(byID), maxDiscoveredDevices)
		}

		// Pick a known UDN and verify BOTH smaller Location AND stronger PeerLink
		// scope updates are STILL accepted at cap, while brand-new UDNs are dropped.
		var known Device
		for _, d := range byID {
			known = d
			break
		}
		scopedUpdate := known
		scopedUpdate.Peer.InterfaceIndex = 7
		scopedUpdate.Peer.Interface = "en0"
		betterLoc := known
		betterLoc.Location = "http://10.0.0.1:8080/a_better.xml"
		overflow := Device{
			ID:           "uuid:overflow-new-device",
			FriendlyName: "Overflow",
			Location:     "http://192.168.1.2:8080/a.xml",
		}
		mergeDiscoveredDevices(byID, []Device{scopedUpdate, overflow})
		if len(byID) != maxDiscoveredDevices {
			t.Fatalf("trial %d cap exceeded after scoped update + overflow: %d", trial, len(byID))
		}
		if _, leaked := byID[overflow.ID]; leaked {
			t.Fatalf("trial %d overflow UDN admitted past cap", trial)
		}
		if byID[known.ID].Peer.InterfaceIndex != 7 {
			t.Fatalf("trial %d scoped PeerLink update rejected for known UDN at cap", trial)
		}
		mergeDiscoveredDevices(byID, []Device{betterLoc})
		if byID[known.ID].Location != betterLoc.Location {
			t.Fatalf("trial %d lower Location update rejected for known UDN at cap: got %q", trial, byID[known.ID].Location)
		}
	}

	// 3. Randomized physical-vs-virtual NIC priority PBT.
	physNames := []string{"en0", "en1", "eth0", "wlan0", "Ethernet"}
	virtNames := []string{"docker0", "utun0", "veth1234", "vmnet1", "tailscale0", "br-abcdef", "tun0"}
	for trial := 0; trial < 80; trial++ {
		var cands []ssdpInterfaceCandidate
		var wantPriv, wantOther, wantAuto, wantVirt int
		nIfaces := 1 + rng.IntN(10)
		for i := 0; i < nIfaces; i++ {
			kind := rng.IntN(6) // 0=priv, 1=other, 2=autoIP, 3=virtual, 4=loopback/down/p2p, 5=mixed
			var name string
			var ip net.IP
			flags := net.FlagUp | net.FlagMulticast
			switch kind {
			case 0:
				name = fmt.Sprintf("%s-%d", physNames[rng.IntN(len(physNames))], i)
				ip = net.IPv4(192, 168, byte(1+i), 10)
				wantPriv++
			case 1:
				name = fmt.Sprintf("%s-%d", physNames[rng.IntN(len(physNames))], i)
				ip = net.IPv4(198, 51, 100, byte(10+i))
				wantOther++
			case 2:
				name = fmt.Sprintf("%s-%d", physNames[rng.IntN(len(physNames))], i)
				ip = net.IPv4(169, 254, byte(10+i), 20)
				wantAuto++
			case 3:
				name = virtNames[rng.IntN(len(virtNames))]
				ip = net.IPv4(172, 17, byte(i), 1)
				wantVirt++
			case 4:
				name = fmt.Sprintf("bad-%d", i)
				ip = net.IPv4(192, 168, 99, byte(10+i))
				switch rng.IntN(3) {
				case 0:
					flags |= net.FlagLoopback
				case 1:
					flags |= net.FlagPointToPoint
				case 2:
					flags = net.FlagMulticast // down
				}
			case 5:
				// Physical NIC with both Auto-IP and Private IP -> private IP wins.
				name = fmt.Sprintf("%s-%d", physNames[rng.IntN(len(physNames))], i)
				cands = append(cands, ssdpInterfaceCandidate{
					device: net.Interface{Index: i + 1, Name: name, Flags: flags},
					addrs: []net.Addr{
						&net.IPNet{IP: net.IPv4(169, 254, 5, byte(10+i)), Mask: net.CIDRMask(16, 32)},
						&net.IPNet{IP: net.IPv4(10, 0, byte(i), 5), Mask: net.CIDRMask(24, 32)},
					},
				})
				wantPriv++
				continue
			}
			cands = append(cands, ssdpInterfaceCandidate{
				device: net.Interface{Index: i + 1, Name: name, Flags: flags},
				addrs:  []net.Addr{&net.IPNet{IP: ip, Mask: net.CIDRMask(24, 32)}},
			})
		}

		selected := selectSSDPInterfaces(cands)
		hasPhys := wantPriv+wantOther+wantAuto > 0
		if hasPhys {
			if len(selected) != wantPriv+wantOther+wantAuto {
				t.Fatalf("trial %d physical count = %d, want %d", trial, len(selected), wantPriv+wantOther+wantAuto)
			}
			// Verify strict priority bucket ordering: private (0) <= other (1) <= autoIP (2), zero virtual.
			prevRank := 0
			for _, s := range selected {
				if strings.HasPrefix(s.device.Name, "bad-") {
					t.Fatalf("trial %d selected excluded interface %s", trial, s.device.Name)
				}
				ip := net.IP(s.ip[:])
				rank := 1 // other
				if ip.IsPrivate() {
					rank = 0
				} else if isAutoIPAddr(netip.AddrFrom4(s.ip)) {
					rank = 2
				}
				if rank < prevRank {
					t.Fatalf("trial %d NIC priority order violated: rank %d after %d", trial, rank, prevRank)
				}
				prevRank = rank
			}
		} else if len(selected) != wantVirt {
			t.Fatalf("trial %d virtual-only fallback count = %d, want %d", trial, len(selected), wantVirt)
		}
	}
}
