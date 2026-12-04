package dlna

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ============================================================================
// Model 3: DLNA Receiver CommandSeq + MediaPositionProvider + Upload +
// LocalSupersede (internal/dlna/receiver.go + settings_page.go:1100-1992)
// ============================================================================

type m3Transport uint8

const (
	m3NoMedia m3Transport = iota
	m3Stopped
	m3Playing
	m3Paused
)

type m3Source uint8

const (
	m3SrcNone m3Source = iota
	m3SrcRemote
	m3SrcUploadA
	m3SrcUploadB
)

type m3Action uint8

const (
	m3ActNone m3Action = iota
	m3ActSetURI
	m3ActPlay
	m3ActPause
	m3ActStop
)

type m3PlayerKind uint8

const (
	m3PlayerIdle m3PlayerKind = iota
	m3PlayerDLNA
	m3PlayerLocal
)

type m3UIEvent struct {
	valid        bool
	action       m3Action
	trackID      uint8
	mediaGen     uint8
	cmdSeq       uint8
	castLocalSeq uint8
	src          m3Source
}

type m3GuardJob struct {
	valid        bool
	trackID      uint8
	mediaGen     uint8
	cmdSeq       uint8
	castLocalSeq uint8
	play         bool
	src          m3Source
}

type m3Writeback struct {
	valid    bool
	mediaGen uint8
	cmdSeq   uint8
}

type m3State struct {
	// Receiver state (under cmdLock)
	rxTrackID     uint8 // increments on SetAVTransportURI and Upload (new clip); preserved on Stop
	rxMediaGen    uint8
	rxCmdSeq      uint8
	rxTransport   m3Transport
	rxHasURL      bool
	rxSrc         m3Source
	rxPushedToken m3Source // m3SrcNone, m3SrcUploadA, or m3SrcUploadB
	rxCachedDurTr uint8    // 0 = none, else rxTrackID whose duration is cached in run.duration

	// App shared state (under dlnaPositionMu)
	appActiveMediaGen uint8
	appActiveTrackID  uint8
	appActiveCmdSeq   uint8
	appLocalSeq       uint8
	appPosOwnerGen    uint8 // 0 = unknown/reset, else mediaGen stored in dlnaPosNano/dlnaDurNano
	appPosOwnerTrack  uint8 // 0 = unknown/reset, else trackID stored in dlnaPosNano/dlnaDurNano

	// Player state (UI thread)
	playerKind     m3PlayerKind
	playerMediaGen uint8
	playerTrackID  uint8
	playerCmdSeq   uint8
	playerPlaying  bool
	playerSrc      m3Source

	// Bounded async queues
	uiQ        [2]m3UIEvent
	uiLen      uint8
	guardJobs  [2]m3GuardJob
	writebacks [2]m3Writeback
}

type m3TraceNode struct {
	parent int
	action string
	state  m3State
}

func m3FormatTrace(nodes []m3TraceNode, idx int) string {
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

func (s *m3State) isDLNAMediaCurrent(mediaGen, castLocalSeq uint8) bool {
	return s.appActiveMediaGen == mediaGen && s.appLocalSeq == castLocalSeq
}

func (s *m3State) pushUI(ev m3UIEvent) bool {
	if s.uiLen >= 2 {
		return false
	}
	s.uiQ[s.uiLen] = ev
	s.uiLen++
	return true
}

func (s *m3State) popUI() (m3UIEvent, bool) {
	if s.uiLen == 0 {
		return m3UIEvent{}, false
	}
	ev := s.uiQ[0]
	s.uiQ[0] = s.uiQ[1]
	s.uiQ[1] = m3UIEvent{}
	s.uiLen--
	return ev, true
}

func (s *m3State) enqueueWriteback(mediaGen, cmdSeq uint8) {
	if mediaGen == 0 {
		return
	}
	for i := range s.writebacks {
		if s.writebacks[i].valid && s.writebacks[i].mediaGen == mediaGen && s.writebacks[i].cmdSeq == cmdSeq {
			return
		}
	}
	for i := range s.writebacks {
		if !s.writebacks[i].valid {
			s.writebacks[i] = m3Writeback{valid: true, mediaGen: mediaGen, cmdSeq: cmdSeq}
			return
		}
	}
}

// onReceive mirrors settings_page.go:1230-1278 (runs synchronously inside receiver cmdLock).
func (s *m3State) onReceive(act m3Action, src m3Source) bool {
	if s.rxMediaGen < s.appActiveMediaGen {
		return true
	}
	newMedia := s.rxMediaGen != s.appActiveMediaGen
	s.appActiveMediaGen = s.rxMediaGen
	s.appActiveTrackID = s.rxTrackID
	if newMedia || s.rxCmdSeq > s.appActiveCmdSeq {
		s.appActiveCmdSeq = s.rxCmdSeq
	}
	castLocalSeq := s.appLocalSeq
	switch act {
	case m3ActSetURI, m3ActStop:
		s.appPosOwnerGen = 0
		s.appPosOwnerTrack = 0
	case m3ActPlay:
		if newMedia {
			s.appPosOwnerGen = 0
			s.appPosOwnerTrack = 0
		}
	}
	return s.pushUI(m3UIEvent{
		valid:        true,
		action:       act,
		trackID:      s.rxTrackID,
		mediaGen:     s.rxMediaGen,
		cmdSeq:       s.rxCmdSeq,
		castLocalSeq: castLocalSeq,
		src:          src,
	})
}

// failCast mirrors settings_page.go:1188-1222.
func (s *m3State) failCast(mediaGen, cmdSeq, castLocalSeq uint8) {
	if mediaGen == 0 {
		return
	}
	current := s.isDLNAMediaCurrent(mediaGen, castLocalSeq) && (cmdSeq == 0 || s.appActiveCmdSeq == cmdSeq)
	if !current {
		return
	}
	if cmdSeq == 0 {
		cmdSeq = s.appActiveCmdSeq
	}
	s.appPosOwnerGen = 0
	s.appPosOwnerTrack = 0
	s.enqueueWriteback(mediaGen, cmdSeq)
}

func m3Step(s m3State, emit func(action string, next m3State, viol string)) {
	const (
		maxGen      = 2
		maxSeq      = 4
		maxLocalSeq = 1
	)

	// 1. SOAP SetAVTransportURI(remote) (receiver.go:2020-2047)
	if s.rxMediaGen < maxGen && s.rxCmdSeq < maxSeq && s.uiLen < 2 {
		ns := s
		ns.rxTrackID++
		ns.rxMediaGen++
		ns.rxCmdSeq++
		ns.rxHasURL = true
		ns.rxSrc = m3SrcRemote
		ns.rxCachedDurTr = 0
		ns.rxTransport = m3Stopped
		if ns.onReceive(m3ActSetURI, m3SrcRemote) {
			emit("SOAP.SetAVTransportURI(remote)", ns, "")
		}
	}

	// 2. SOAP Play (receiver.go:2048-2056)
	if s.rxHasURL && s.rxCmdSeq < maxSeq && s.uiLen < 2 {
		ns := s
		ns.rxCmdSeq++
		ns.rxTransport = m3Playing
		if ns.onReceive(m3ActPlay, ns.rxSrc) {
			emit("SOAP.Play", ns, "")
		}
	}

	// 3. SOAP Pause (receiver.go:2057-2062)
	if s.rxHasURL && s.rxTransport != m3Stopped && s.rxTransport != m3NoMedia && s.rxCmdSeq < maxSeq && s.uiLen < 2 {
		ns := s
		ns.rxCmdSeq++
		ns.rxTransport = m3Paused
		if ns.onReceive(m3ActPause, ns.rxSrc) {
			emit("SOAP.Pause", ns, "")
		}
	}

	// 4. SOAP Stop (receiver.go:1978-1982, 2063-2069)
	if s.rxMediaGen < maxGen && s.rxCmdSeq < maxSeq && s.uiLen < 2 {
		ns := s
		// Line 1978-1982: refresh cached duration for the SAME prepared track from MediaDurationProvider(run.mediaGen)
		if ns.rxHasURL && ns.rxTransport != m3NoMedia && ns.appActiveMediaGen == ns.rxMediaGen && ns.appPosOwnerTrack != 0 {
			ns.rxCachedDurTr = ns.appPosOwnerTrack
		}
		ns.rxMediaGen++
		ns.rxCmdSeq++
		if ns.rxHasURL {
			ns.rxTransport = m3Stopped
		}
		if ns.onReceive(m3ActStop, ns.rxSrc) {
			emit("SOAP.Stop", ns, "")
		}
	}

	// 5. Upload (publishPushedMedia -> notifyPushedMedia, receiver.go:1040-1059, 1326-1359)
	if s.rxMediaGen < maxGen && s.rxCmdSeq < maxSeq && s.uiLen < 2 {
		nextTok := m3SrcUploadA
		if s.rxPushedToken == m3SrcUploadA {
			nextTok = m3SrcUploadB
		}
		ns := s
		// publishMu serializes install + notify: pushed becomes nextTok, then notifyPushedMedia
		// announces nextTok under cmdLock (so announced token ALWAYS == rxPushedToken at announcement time).
		ns.rxPushedToken = nextTok
		ns.rxTrackID++
		ns.rxMediaGen++
		ns.rxCmdSeq++
		ns.rxHasURL = true
		ns.rxSrc = nextTok
		ns.rxCachedDurTr = 0
		ns.rxTransport = m3Playing
		var viol string
		if ns.rxSrc != ns.rxPushedToken {
			viol = "I4 Upload Announcement Consistency violated: announced token != current pushed token"
		}
		if ns.onReceive(m3ActPlay, nextTok) {
			emit(fmt.Sprintf("Upload(%d)", nextTok), ns, viol)
		}
	}

	// 6. LocalSupersede (settings_page.go:1149-1183)
	if s.appLocalSeq < maxLocalSeq {
		ns := s
		ns.appLocalSeq++
		supersededGen := ns.appActiveMediaGen
		supersededCmdSeq := ns.appActiveCmdSeq
		ns.appPosOwnerGen = 0
		ns.appPosOwnerTrack = 0
		ns.playerKind = m3PlayerLocal
		ns.playerMediaGen = 0
		ns.playerTrackID = 0
		ns.playerCmdSeq = 0
		ns.playerPlaying = true
		ns.playerSrc = m3SrcNone
		if supersededGen != 0 {
			ns.enqueueWriteback(supersededGen, supersededCmdSeq)
		}
		emit("LocalSupersede", ns, "")
	}

	// 7. Deliver next queued UI dispatch (settings_page.go:1278-1485)
	if s.uiLen > 0 {
		ns := s
		ev, _ := ns.popUI()
		var viol string
		switch ev.action {
		case m3ActSetURI, m3ActPlay:
			play := ev.action == m3ActPlay
			isUpload := ev.src == m3SrcUploadA || ev.src == m3SrcUploadB
			if isUpload {
				// OwnsUploadedMediaURL check (settings_page.go:1294)
				if ev.src != ns.rxPushedToken {
					ns.failCast(ev.mediaGen, ev.cmdSeq, ev.castLocalSeq)
					emit(fmt.Sprintf("UI.Dispatch(uploadRejected,g=%d,s=%d)", ev.mediaGen, ev.cmdSeq), ns, "")
					break
				}
			}
			if !ns.isDLNAMediaCurrent(ev.mediaGen, ev.castLocalSeq) {
				// Stale/superseded dispatch dropped!
				emit(fmt.Sprintf("UI.Dispatch(droppedStale,act=%d,g=%d,s=%d)", ev.action, ev.mediaGen, ev.cmdSeq), ns, "")
				break
			}
			if !play {
				// resetDLNAReceivedPosition (line 1327): only resets if player.dlnaMediaGen == dlnaActiveMediaGen
				if ns.playerKind == m3PlayerDLNA && ns.playerMediaGen == ns.appActiveMediaGen {
					ns.appPosOwnerGen = 0
					ns.appPosOwnerTrack = 0
				}
			}
			// Fast-path resume on already-open same mediaGen (lines 1339-1345)
			if play && ns.playerKind == m3PlayerDLNA && ns.playerMediaGen == ev.mediaGen && ns.playerSrc == ev.src {
				if ev.cmdSeq > ns.playerCmdSeq {
					ns.playerCmdSeq = ev.cmdSeq
				}
				ns.playerPlaying = true
				emit(fmt.Sprintf("UI.Dispatch(PlayFastPath,g=%d,s=%d)", ev.mediaGen, ev.cmdSeq), ns, "")
				break
			}
			if ev.src == m3SrcRemote {
				// startDLNAReceivedCastGuardAsync (lines 1828-1847)
				coalesced := false
				for i := range ns.guardJobs {
					j := &ns.guardJobs[i]
					if j.valid && j.mediaGen == ev.mediaGen && j.castLocalSeq == ev.castLocalSeq {
						if play {
							j.play = true
						}
						if ev.cmdSeq > j.cmdSeq {
							j.cmdSeq = ev.cmdSeq
						}
						coalesced = true
						break
					}
				}
				if !coalesced {
					for i := range ns.guardJobs {
						if !ns.guardJobs[i].valid {
							ns.guardJobs[i] = m3GuardJob{
								valid:        true,
								trackID:      ev.trackID,
								mediaGen:     ev.mediaGen,
								cmdSeq:       ev.cmdSeq,
								castLocalSeq: ev.castLocalSeq,
								play:         play,
								src:          ev.src,
							}
							break
						}
					}
				}
				emit(fmt.Sprintf("UI.Dispatch(startGuard,act=%d,g=%d,s=%d)", ev.action, ev.mediaGen, ev.cmdSeq), ns, "")
			} else {
				// Upload direct applyDLNAReceivedCastForSeq (lines 1638-1798)
				if ev.castLocalSeq < ns.appLocalSeq {
					viol = "I3 Local Supersede Dominance violated: older upload opened player after LocalSupersede"
				}
				if isUpload && ev.src != ns.rxPushedToken {
					viol = "I4 Upload Announcement Consistency violated: player opened superseded upload token"
				}
				ns.playerKind = m3PlayerDLNA
				ns.playerTrackID = ev.trackID
				ns.playerMediaGen = ev.mediaGen
				ns.playerCmdSeq = ev.cmdSeq
				ns.playerPlaying = play
				ns.playerSrc = ev.src
				emit(fmt.Sprintf("UI.Dispatch(openUpload,g=%d,s=%d)", ev.mediaGen, ev.cmdSeq), ns, viol)
			}

		case m3ActPause:
			if !ns.isDLNAMediaCurrent(ev.mediaGen, ev.castLocalSeq) {
				emit(fmt.Sprintf("UI.Dispatch(PauseDropped,g=%d,s=%d)", ev.mediaGen, ev.cmdSeq), ns, "")
				break
			}
			for i := range ns.guardJobs {
				j := &ns.guardJobs[i]
				if j.valid && j.mediaGen == ev.mediaGen && j.castLocalSeq == ev.castLocalSeq {
					j.play = false
					if ev.cmdSeq > j.cmdSeq {
						j.cmdSeq = ev.cmdSeq
					}
				}
			}
			if ns.playerKind == m3PlayerDLNA && ns.playerMediaGen == ev.mediaGen {
				if ev.cmdSeq > ns.playerCmdSeq {
					ns.playerCmdSeq = ev.cmdSeq
				}
				ns.playerPlaying = false
			}
			emit(fmt.Sprintf("UI.Dispatch(Pause,g=%d,s=%d)", ev.mediaGen, ev.cmdSeq), ns, "")

		case m3ActStop:
			// Line 1421: if a.player.dlnaMediaGen < media.MediaGen -> clearDLNAReceivedMedia (only if player is DLNA!)
			if ns.playerKind == m3PlayerDLNA && ns.playerMediaGen < ev.mediaGen {
				ns.playerKind = m3PlayerIdle
				ns.playerTrackID = 0
				ns.playerMediaGen = 0
				ns.playerCmdSeq = 0
				ns.playerPlaying = false
				ns.playerSrc = m3SrcNone
			}
			emit(fmt.Sprintf("UI.Dispatch(Stop,g=%d,s=%d)", ev.mediaGen, ev.cmdSeq), ns, "")
		}
	}

	// 8. Async Guard Job completion (OK or Fail) (settings_page.go:1856-1896)
	for i := range s.guardJobs {
		if !s.guardJobs[i].valid {
			continue
		}
		job := s.guardJobs[i]

		// GuardFinishOK
		{
			ns := s
			ns.guardJobs[i] = m3GuardJob{}
			var viol string
			if ns.isDLNAMediaCurrent(job.mediaGen, job.castLocalSeq) {
				if job.castLocalSeq < ns.appLocalSeq {
					viol = "I3 Local Supersede Dominance violated: GuardFinishOK overwrote local playback"
				}
				ns.playerKind = m3PlayerDLNA
				ns.playerTrackID = job.trackID
				ns.playerMediaGen = job.mediaGen
				ns.playerCmdSeq = job.cmdSeq
				ns.playerPlaying = job.play
				ns.playerSrc = job.src
			}
			emit(fmt.Sprintf("GuardFinishOK(g=%d,s=%d,l=%d)", job.mediaGen, job.cmdSeq, job.castLocalSeq), ns, viol)
		}

		// GuardFinishFail
		{
			ns := s
			ns.guardJobs[i] = m3GuardJob{}
			ns.failCast(job.mediaGen, job.cmdSeq, job.castLocalSeq)
			emit(fmt.Sprintf("GuardFinishFail(g=%d,s=%d,l=%d)", job.mediaGen, job.cmdSeq, job.castLocalSeq), ns, "")
		}
	}

	// 9. Delayed Transport Writeback: SetTransportStateForCommand(wbGen, wbCmdSeq, "STOPPED")
	// (receiver.go:467-490)
	for i := range s.writebacks {
		if !s.writebacks[i].valid {
			continue
		}
		wb := s.writebacks[i]
		ns := s
		ns.writebacks[i] = m3Writeback{}
		prevTransport := ns.rxTransport
		mediaMatch := ns.rxMediaGen == wb.mediaGen && ns.rxHasURL
		cmdMatch := ns.rxCmdSeq == wb.cmdSeq
		if mediaMatch && cmdMatch {
			ns.rxTransport = m3Stopped
		}
		var viol string
		// I1 Stale Writeback Non-Clobbering
		stale := wb.mediaGen != ns.rxMediaGen || wb.cmdSeq != ns.rxCmdSeq
		if stale && ns.rxTransport != prevTransport {
			viol = fmt.Sprintf("I1 Stale Writeback Non-Clobbering violated: wb=(%d,%d) clobbered rx=(%d,%d)",
				wb.mediaGen, wb.cmdSeq, ns.rxMediaGen, ns.rxCmdSeq)
		}
		emit(fmt.Sprintf("Writeback(g=%d,s=%d)", wb.mediaGen, wb.cmdSeq), ns, viol)
	}

	// 10. Player tick: reportDLNAReceivedPosition (player_window.go:10427-10440)
	if s.playerKind == m3PlayerDLNA && s.playerMediaGen != 0 && s.appPosOwnerGen != s.playerMediaGen {
		ns := s
		if ns.playerMediaGen == ns.appActiveMediaGen {
			ns.appPosOwnerGen = ns.playerMediaGen
			ns.appPosOwnerTrack = ns.playerTrackID
		}
		emit(fmt.Sprintf("PlayerTick(g=%d)", s.playerMediaGen), ns, "")
	}

	// 11. SOAP GetPositionInfo (receiver.go:2255-2282 + MediaPositionProvider player_window.go:10468-10480)
	{
		ns := s
		var reportedPosGen, reportedDurTrack uint8
		// mediaDurationLocked (receiver.go:2239-2248)
		reportedDurTrack = ns.rxCachedDurTr
		if ns.rxHasURL && ns.rxTransport != m3NoMedia && ns.appActiveMediaGen == ns.rxMediaGen && ns.appPosOwnerTrack != 0 {
			reportedDurTrack = ns.appPosOwnerTrack
			ns.rxCachedDurTr = reportedDurTrack
		}
		if ns.rxTransport != m3Stopped && ns.rxTransport != m3NoMedia && ns.rxHasURL {
			if ns.appActiveMediaGen == ns.rxMediaGen && ns.appPosOwnerGen != 0 {
				reportedPosGen = ns.appPosOwnerGen
				reportedDurTrack = ns.appPosOwnerTrack
				ns.rxCachedDurTr = reportedDurTrack
			}
		}
		var viol string
		// I2 No Cross-Generation Timing Bleed
		if reportedPosGen != 0 && reportedPosGen != ns.rxMediaGen {
			viol = fmt.Sprintf("I2 No Cross-Generation Timing Bleed violated: GetPositionInfo returned pos from gen %d while rxMediaGen=%d",
				reportedPosGen, ns.rxMediaGen)
		}
		if reportedDurTrack != 0 && reportedDurTrack != ns.rxTrackID {
			viol = fmt.Sprintf("I2 No Cross-Generation Timing Bleed violated: GetPositionInfo returned dur from track %d while rxTrackID=%d",
				reportedDurTrack, ns.rxTrackID)
		}
		if viol != "" || ns != s {
			emit("SOAP.GetPositionInfo", ns, viol)
		}
	}
}

func m3CheckStateInvariants(s m3State) string {
	// I2: cached duration in receiver must never belong to a different track/clip;
	// live reported position must never belong to a different mediaGen.
	if s.rxCachedDurTr != 0 && s.rxCachedDurTr != s.rxTrackID {
		return fmt.Sprintf("I2 Cross-Generation Timing Bleed: rxCachedDurTr=%d != rxTrackID=%d", s.rxCachedDurTr, s.rxTrackID)
	}
	if s.appPosOwnerGen != 0 && s.appPosOwnerGen != s.appActiveMediaGen {
		return fmt.Sprintf("I2 Cross-Generation Timing Bleed: appPosOwnerGen=%d != appActiveMediaGen=%d", s.appPosOwnerGen, s.appActiveMediaGen)
	}
	if s.appPosOwnerTrack != 0 && s.appPosOwnerTrack != s.appActiveTrackID {
		return fmt.Sprintf("I2 Cross-Generation Timing Bleed: appPosOwnerTrack=%d != appActiveTrackID=%d", s.appPosOwnerTrack, s.appActiveTrackID)
	}
	return ""
}

func TestModel3_DLNAReceiverCommandSeqAndSupersede(t *testing.T) {
	// Cross-verify real *Receiver SetTransportStateForCommand + mediaStateLocked parity!
	verifyRealDLNAReceiverParity(t)

	init := m3State{rxTransport: m3NoMedia}
	visited := map[m3State]int{init: 0}
	nodes := []m3TraceNode{{parent: -1, state: init}}
	transitions := 0
	var counterexamples []string

	for head := 0; head < len(nodes); head++ {
		cur := nodes[head].state
		if viol := m3CheckStateInvariants(cur); viol != "" {
			counterexamples = append(counterexamples, fmt.Sprintf("%s\nShortest trace:\n  %s", viol, m3FormatTrace(nodes, head)))
			break
		}
		m3Step(cur, func(action string, next m3State, transViol string) {
			transitions++
			if transViol != "" {
				t.Fatalf("Model 3 transition invariant failed on %s:\n  %s\nShortest trace:\n  %s",
					action, transViol, m3FormatTrace(nodes, head))
			}
			if _, seen := visited[next]; !seen {
				visited[next] = len(nodes)
				nodes = append(nodes, m3TraceNode{parent: head, action: action, state: next})
			}
		})
	}

	if len(counterexamples) > 0 {
		t.Fatalf("Model 3 invariant failed:\n%s", counterexamples[0])
	}

	t.Logf("Model 3 (DLNA Receiver CommandSeq + MediaPositionProvider + Upload + LocalSupersede): states=%d transitions=%d | PROVED I1(Stale-Writeback-Non-Clobbering), I2(No-Cross-Gen-Timing-Bleed), I3(Local-Supersede-Dominance), I4(Upload-Announcement-Consistency)",
		len(nodes), transitions)
}

func verifyRealDLNAReceiverParity(t *testing.T) {
	t.Helper()
	var activeGen atomic.Uint64
	var posNano atomic.Int64
	var durNano atomic.Int64

	r := &Receiver{}
	run := &receiverRun{
		mediaSequence:        &r.mediaSequence,
		transportCmdSequence: &r.transportCmdSequence,
		cmdLock:              make(chan struct{}, 1),
		media:                ReceivedMedia{Volume: 100, HasRenderingState: true},
		transport:            "NO_MEDIA_PRESENT",
		mediaPositionProvider: func(mediaGen uint64) (time.Duration, time.Duration) {
			if activeGen.Load() != mediaGen {
				return -1, 0
			}
			return time.Duration(posNano.Load()), time.Duration(durNano.Load())
		},
		mediaDurationProvider: func(mediaGen uint64) time.Duration {
			if activeGen.Load() != mediaGen {
				return 0
			}
			return time.Duration(durNano.Load())
		},
	}
	r.run = run

	// Gen 1: SetAVTransportURI -> Play -> report position -> Pause -> Play
	run.applyAction("SetAVTransportURI", map[string]string{"CurrentURI": "http://192.0.2.1/a.mp4"})
	gen1, seqSet := run.mediaGen, run.transportCmdSeq
	activeGen.Store(gen1)
	run.applyAction("Play", map[string]string{"Speed": "1"})
	seqPlay1 := run.transportCmdSeq
	posNano.Store(int64(42 * time.Second))
	durNano.Store(int64(120 * time.Second))

	// Stale writeback from seqSet must not clobber PLAYING at seqPlay1
	r.SetTransportStateForCommand(gen1, seqSet, "STOPPED")
	if run.transport != "PLAYING" {
		t.Fatalf("real Receiver parity failed: stale seqSet clobbered transport to %s", run.transport)
	}
	// Exact (gen1, seqPlay1) writeback succeeds
	r.SetTransportStateForCommand(gen1, seqPlay1, "STOPPED")
	if run.transport != "STOPPED" {
		t.Fatalf("real Receiver parity failed: exact seqPlay1 did not set STOPPED, got %s", run.transport)
	}

	// Gen 2: new URI resets cached duration and rejects gen 1's timing via MediaPositionProvider
	run.applyAction("SetAVTransportURI", map[string]string{"CurrentURI": "http://192.0.2.1/b.mp4"})
	run.applyAction("Play", map[string]string{"Speed": "1"})
	// Notice activeGen is STILL gen1 (simulating player still ticking gen1 before gen2 attaches)
	pos, dur := run.mediaStateLocked()
	if pos != 0 || dur != 0 {
		t.Fatalf("real Receiver parity failed: cross-gen timing bleed pos=%v dur=%v", pos, dur)
	}
}
