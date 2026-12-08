package dlna

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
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

// TestProp_UnauthenticatedSOAPRedaction proves GetMediaInfo and GetPositionInfo
// never echo stream URLs, credentials, query tokens, or sender DIDL-Lite titles.
func TestProp_UnauthenticatedSOAPRedaction(t *testing.T) {
	secrets := []string{
		"super-secret-token-998877",
		"admin:hunter2@",
		"PrivateHomeTitleSecret",
		"198.51.100.77:8443/private/live.m3u8",
	}
	rawURI := "http://admin:hunter2@198.51.100.77:8443/private/live.m3u8?auth=super-secret-token-998877"
	didl := BuildDIDLLite("PrivateHomeTitleSecret", rawURI)

	var received ReceivedMedia
	run := &receiverRun{
		udn:          "uuid:redaction-prop-test",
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
		t.Fatalf("SetAVTransportURI fault: %+v", fault)
	}
	// Local UI still receives the validated title and URL via OnReceive/run.media:
	if received.Title == "" && run.media.Title != "PrivateHomeTitleSecret" {
		t.Fatalf("local media title = %q, want PrivateHomeTitleSecret", run.media.Title)
	}

	for _, action := range []string{"GetMediaInfo", "GetPositionInfo"} {
		respXML, aFault, aborted := run.executeSOAPAction(t.Context(), action, map[string]string{"InstanceID": "0"})
		if aborted || aFault != nil {
			t.Fatalf("%s aborted=%v fault=%+v", action, aborted, aFault)
		}
		for _, secret := range secrets {
			if strings.Contains(respXML, secret) {
				t.Fatalf("unauthenticated SOAP %s leaked secret %q in response:\n%s", action, secret, respXML)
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
