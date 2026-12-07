package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/subtitle"
)

func TestOverlappingImportedSubtitlesVisibleInBothOverlayPaths(t *testing.T) {
	vtt := strings.Join([]string{
		"WEBVTT",
		"",
		"00:00:01.000 --> 00:00:04.000",
		"Speaker One",
		"",
		"00:00:02.000 --> 00:00:03.000",
		"Speaker Two",
		"",
		"00:00:05.000 --> 00:00:07.000",
		"Twin A",
		"",
		"00:00:05.000 --> 00:00:07.000",
		"Twin B",
		"",
	}, "\n")
	cues := subtitle.ParseAutoBytes([]byte(vtt))
	if len(cues) != 4 {
		t.Fatalf("parsed %d cues, want 4", len(cues))
	}

	for _, nativePath := range []bool{false, true} {
		name := "sidecar"
		if nativePath {
			name = "native"
		}
		t.Run(name, func(t *testing.T) {
			a := newTestAppWithStore(t)
			a.player.playing = true
			a.player.sessionActive = true
			a.player.loadReqID = 1
			a.player.subtitleMode = 1
			a.player.nativeActive = nativePath
			if nativePath {
				a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
				a.player.nativeSnap.State = "playing"
			}
			a.replacePlayerSubtitleCues(cues)

			pos := time.Duration(0)
			tt := newSubtitleOverlayHarness(t, func() {
				a.renderPlayerSubtitleOverlay(pos, true)
			}, 640, 360)

			check := func(at time.Duration, wantPresent []string, wantAbsent []string, wantNext time.Duration, wantHasNext bool) {
				t.Helper()
				pos = at
				tt.rebuild()
				joined := strings.Join(tt.Texts(), "\n")
				for _, s := range wantPresent {
					if !strings.Contains(joined, s) {
						t.Fatalf("at %v missing %q in rendered texts %q", at, s, joined)
					}
				}
				for _, s := range wantAbsent {
					if strings.Contains(joined, s) {
						t.Fatalf("at %v unexpectedly rendered %q in texts %q", at, s, joined)
					}
				}
				_, next, hasNext := a.playerExtra().nativeSubBridge.ActiveCues(a.player.subCues, a.playerExtra().subCuesGen, at, 0)
				if hasNext != wantHasNext || (hasNext && next != wantNext) {
					t.Fatalf("at %v nextChange=(%v,%v), want (%v,%v)", at, next, hasNext, wantNext, wantHasNext)
				}
			}

			// [1s, 2s): only Cue 1 visible; next repaint at 2s.
			check(1500*time.Millisecond, []string{"Speaker One"}, []string{"Speaker Two", "Twin A", "Twin B"}, 2*time.Second, true)
			// [2s, 3s): BOTH Cue 1 and Cue 2 visible; next repaint at 3s (Cue 2 end).
			check(2500*time.Millisecond, []string{"Speaker One", "Speaker Two"}, []string{"Twin A", "Twin B"}, 3*time.Second, true)
			// [3s, 4s): Cue 2 disappeared at 3s while Cue 1 stays visible through 4s.
			check(3000*time.Millisecond, []string{"Speaker One"}, []string{"Speaker Two"}, 4*time.Second, true)
			check(3500*time.Millisecond, []string{"Speaker One"}, []string{"Speaker Two"}, 4*time.Second, true)
			// [4s, 5s): gap; next repaint at 5s.
			check(4000*time.Millisecond, nil, []string{"Speaker One", "Speaker Two", "Twin A", "Twin B"}, 5*time.Second, true)
			// [5s, 7s): BOTH identical-timestamp cues visible; next repaint at 7s.
			check(5500*time.Millisecond, []string{"Twin A", "Twin B"}, []string{"Speaker One", "Speaker Two"}, 7*time.Second, true)
			// >= 7s: cleared; no more transitions.
			check(7000*time.Millisecond, nil, []string{"Speaker One", "Speaker Two", "Twin A", "Twin B"}, 0, false)
		})
	}
}

func newStubMTranServer(t *testing.T, prefix string) (*httptest.Server, *atomic.Int32, *sync.Mutex, map[string]int) {
	t.Helper()
	var calls atomic.Int32
	var mu sync.Mutex
	counts := make(map[string]int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			From string `json:"from"`
			To   string `json:"to"`
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		calls.Add(1)
		mu.Lock()
		counts[req.Text]++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": prefix + req.Text})
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &mu, counts
}

func TestOverlappingImportedSubtitlesPreservePerCueTranslationIdentity(t *testing.T) {
	srv, _, mu, counts := newStubMTranServer(t, "ZH:")

	a := newTestAppWithStore(t)
	a.settings.subProvider = "MTranServer"
	a.settings.subMTranCustom = true
	a.settings.subMTranURL = srv.URL
	a.settings.subTargetLang = "简体中文"
	a.syncSubtitleTranslator()

	dispatches := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatches <- fn }
	a.player.playing = true
	a.player.sessionActive = true
	a.player.loadReqID = 7
	a.player.subGen = 2
	a.player.subtitleMode = 3 // bilingual translation enabled
	a.replacePlayerSubtitleCues([]subtitle.Cue{
		{Start: 1 * time.Second, End: 4 * time.Second, Text: "Hello there"},
		{Start: 2 * time.Second, End: 3 * time.Second, Text: "Watch out"},
		{Start: 5 * time.Second, End: 7 * time.Second, Text: "Same line"},
		{Start: 5 * time.Second, End: 7 * time.Second, Text: "Same line"},
	})

	pos := 2500 * time.Millisecond
	tt := newSubtitleOverlayHarness(t, func() {
		a.renderPlayerSubtitleOverlay(pos, true)
	}, 640, 360)

	// Render a second frame immediately while translations are in flight;
	// neither overlapping cue should spawn a duplicate request.
	tt.rebuild()

	drain := func(n int) {
		t.Helper()
		for range n {
			select {
			case fn := <-dispatches:
				fn()
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for %d translation dispatches", n)
			}
		}
	}
	drain(2)

	if a.player.subCues[0].Translated != "ZH:Hello there" {
		t.Fatalf("cue[0].Translated = %q, want %q", a.player.subCues[0].Translated, "ZH:Hello there")
	}
	if a.player.subCues[1].Translated != "ZH:Watch out" {
		t.Fatalf("cue[1].Translated = %q, want %q", a.player.subCues[1].Translated, "ZH:Watch out")
	}

	mu.Lock()
	c0, c1 := counts["Hello there"], counts["Watch out"]
	mu.Unlock()
	if c0 != 1 || c1 != 1 {
		t.Fatalf("provider call counts = (%d, %d), want (1, 1) without duplicate per-frame retries", c0, c1)
	}

	// Render at 2.5s: both original and translated lines appear together.
	tt.rebuild()
	joined := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"Hello there", "Watch out", "ZH:Hello there", "ZH:Watch out"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("at 2.5s missing %q in %q", want, joined)
		}
	}

	// At 3.0s: Cue 1 disappears while Cue 0 keeps both original and translation.
	pos = 3 * time.Second
	tt.rebuild()
	joined = strings.Join(tt.Texts(), "\n")
	if !strings.Contains(joined, "Hello there") || !strings.Contains(joined, "ZH:Hello there") {
		t.Fatalf("at 3.0s Cue 0 missing from %q", joined)
	}
	if strings.Contains(joined, "Watch out") || strings.Contains(joined, "ZH:Watch out") {
		t.Fatalf("at 3.0s Cue 1 should have disappeared from %q", joined)
	}

	// At 5.5s: two identical-timing cues both receive their own write-backs.
	pos = 5500 * time.Millisecond
	tt.rebuild()
	drain(2)
	if a.player.subCues[2].Translated != "ZH:Same line" || a.player.subCues[3].Translated != "ZH:Same line" {
		t.Fatalf("identical simultaneous cues translated = (%q, %q), want both translated",
			a.player.subCues[2].Translated, a.player.subCues[3].Translated)
	}
}

func TestTranslationServiceTestPreservesActivePlaybackTranslations(t *testing.T) {
	activeSrv, activeCalls, _, _ := newStubMTranServer(t, "ACTIVE:")
	candidateSrv, candidateCalls, _, _ := newStubMTranServer(t, "TEST:")

	a := newTestAppWithStore(t)
	a.settings.subProvider = "MTranServer"
	a.settings.subMTranCustom = true
	a.settings.subMTranURL = activeSrv.URL
	a.settings.subTargetLang = "简体中文"
	a.syncSubtitleTranslator()

	// Warm the shared translator cache so we can prove the test does not wipe it.
	cached, err := a.subTranslator.Translate(t.Context(), "Breaking news", nil, subtitle.MediaContext{})
	if err != nil || cached != "ACTIVE:Breaking news" {
		t.Fatalf("initial Translate = (%q, %v), want ACTIVE:Breaking news", cached, err)
	}
	if got := activeCalls.Load(); got != 1 {
		t.Fatalf("active provider calls after warm = %d, want 1", got)
	}

	sharedVersionBefore := a.subTranslator.ConfigVersion()
	transGenBefore := a.player.subTransGen

	// Seed active translated live caption and sidecar cue.
	a.player.subLiveLines = []subtitle.LiveSubtitleLine{
		{
			Original:       "Breaking news",
			Translated:     "ACTIVE:Breaking news",
			Timestamp:      time.Now(),
			TranslationGen: sharedVersionBefore,
		},
	}
	a.player.subCues = []subtitle.Cue{
		{
			Start:      0,
			End:        10 * time.Second,
			Text:       "Sidecar line",
			Translated: "ACTIVE:Sidecar line",
		},
	}
	a.player.lastCueAttempt = a.player.subCues[0]
	a.player.lastCueTriedAt = time.Now()

	dispatches := make(chan func(), 4)
	a.dispatchFn = func(fn func()) { dispatches <- fn }

	// Point settings at a candidate server and click "Test Translation Service".
	a.settings.subMTranURL = candidateSrv.URL
	a.testSubtitleTranslationAsync()

	select {
	case fn := <-dispatches:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for translation service connection test")
	}

	if a.subTestBusy {
		t.Fatal("subTestBusy still true after test completion")
	}
	if a.subTestErr != "" {
		t.Fatalf("unexpected subTestErr = %q", a.subTestErr)
	}
	if !strings.Contains(a.subTestResult, "TEST:Hello world") {
		t.Fatalf("subTestResult = %q, want sample %q", a.subTestResult, "TEST:Hello world")
	}
	if got := candidateCalls.Load(); got != 1 {
		t.Fatalf("candidate provider calls = %d, want 1", got)
	}

	// Shared translator generation, playback translation generation, active live
	// caption translation, sidecar translation, and translator cache must all
	// remain completely untouched!
	if got := a.subTranslator.ConfigVersion(); got != sharedVersionBefore {
		t.Fatalf("shared translator ConfigVersion changed from %d to %d", sharedVersionBefore, got)
	}
	if got := a.player.subTransGen; got != transGenBefore {
		t.Fatalf("player.subTransGen changed from %d to %d", transGenBefore, got)
	}
	if got := a.player.subLiveLines[0].Translated; got != "ACTIVE:Breaking news" {
		t.Fatalf("active live caption translation wiped: got %q, want %q", got, "ACTIVE:Breaking news")
	}
	if got := a.player.subCues[0].Translated; got != "ACTIVE:Sidecar line" {
		t.Fatalf("active sidecar cue translation wiped: got %q, want %q", got, "ACTIVE:Sidecar line")
	}

	// Re-translating the cached line via the shared translator must still hit
	// its in-memory cache (0 additional network calls to activeSrv).
	cachedAgain, err := a.subTranslator.Translate(t.Context(), "Breaking news", nil, subtitle.MediaContext{})
	if err != nil || cachedAgain != "ACTIVE:Breaking news" {
		t.Fatalf("cached Translate = (%q, %v), want ACTIVE:Breaking news", cachedAgain, err)
	}
	if got := activeCalls.Load(); got != 1 {
		t.Fatalf("shared translator cache was cleared: active provider calls = %d, want 1", got)
	}
}

func TestDuplicateEmbeddedCuesKeepStableTranslationIdentityAcrossShiftAndTrim(t *testing.T) {
	t.Run("earlier embedded batch shifts duplicate into sibling index", func(t *testing.T) {
		// Use ProviderLLM so identical text with different preceding context
		// receives distinct translations and never collapses in translator cache.
		var seq atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := seq.Add(1)
			var body struct {
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			reply := fmt.Sprintf("LLM-%d", n)
			if len(body.Messages) > 0 && strings.Contains(body.Messages[len(body.Messages)-1].Content, "Same line") {
				// Distinguish cue 0 (no prior "Same line" context) vs cue 1 (preceded by "Same line").
				lastMsg := body.Messages[len(body.Messages)-1].Content
				if strings.Count(lastMsg, "Same line") >= 2 {
					reply = "TR-SECOND"
				} else {
					reply = "TR-FIRST"
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]string{"content": reply}},
				},
			})
		}))
		defer srv.Close()

		a := newTestAppWithStore(t)
		a.subTranslator = subtitle.NewTranslator(subtitle.TranslatorConfig{
			Provider:           subtitle.ProviderLLM,
			LLMBaseURL:         srv.URL,
			LLMAPIKey:          "test-key",
			LLMModel:           "test-model",
			LLMEnableContext:   true,
			TargetLang:         "简体中文",
			EndpointOverride:   srv.URL + "/chat/completions",
			DisableSystemProxy: true,
		})
		t.Cleanup(a.subTranslator.Close)

		dispatches := make(chan func(), 8)
		a.dispatchFn = func(fn func()) { dispatches <- fn }
		a.player.playing = true
		a.player.sessionActive = true
		a.player.loadReqID = 11
		a.player.subGen = 3
		a.player.subtitleMode = 3

		dup := subtitle.Cue{Start: 5 * time.Second, End: 7 * time.Second, Text: "Same line"}
		a.replacePlayerSubtitleCues([]subtitle.Cue{dup, dup})

		pos := 5500 * time.Millisecond
		newUITester(t, func() {
			a.renderPlayerSubtitleOverlay(pos, true)
		}, 640, 360)

		// Collect both in-flight translation callbacks before applying either.
		cbs := make([]func(), 0, 2)
		for range 2 {
			select {
			case fn := <-dispatches:
				cbs = append(cbs, fn)
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for duplicate cue callbacks (got %d)", len(cbs))
			}
		}

		// Insert an earlier embedded cue BEFORE applying callbacks:
		// dupA moves from idx 0 -> idx 1 (dupB's old index!), dupB moves from idx 1 -> idx 2.
		a.applyEmbeddedCueBatch(a.player.loadReqID, a.player.subGen, []subtitle.Cue{
			{Start: 1 * time.Second, End: 2 * time.Second, Text: "Earlier"},
		})
		if len(a.player.subCues) != 3 {
			t.Fatalf("len(subCues) = %d, want 3", len(a.player.subCues))
		}

		// Apply both callbacks; each duplicate MUST receive its own translation!
		for _, cb := range cbs {
			cb()
		}
		if a.player.subCues[0].Translated != "" {
			t.Fatalf("earlier cue unexpectedly translated: %q", a.player.subCues[0].Translated)
		}
		if a.player.subCues[1].Translated != "TR-FIRST" || a.player.subCues[2].Translated != "TR-SECOND" {
			t.Fatalf("duplicate cues got wrong translations: [1]=%q [2]=%q, want TR-FIRST and TR-SECOND",
				a.player.subCues[1].Translated, a.player.subCues[2].Translated)
		}
	})

	t.Run("trimmed duplicate cue callback is discarded", func(t *testing.T) {
		srv, _, _, _ := newStubMTranServer(t, "ZH:")
		a := newTestAppWithStore(t)
		a.settings.subProvider = "MTranServer"
		a.settings.subMTranCustom = true
		a.settings.subMTranURL = srv.URL
		a.settings.subTargetLang = "简体中文"
		a.syncSubtitleTranslator()

		dispatches := make(chan func(), 8)
		a.dispatchFn = func(fn func()) { dispatches <- fn }
		a.player.playing = true
		a.player.sessionActive = true
		a.player.loadReqID = 12
		a.player.subGen = 1
		a.player.subtitleMode = 3

		// Rolling stream (not finite): fill 1024 cues starting with two identical cues at 0..2s.
		cues := make([]subtitle.Cue, 1024)
		dup := subtitle.Cue{Start: 0, End: 2 * time.Second, Text: "Twin"}
		cues[0] = dup
		cues[1] = dup
		for i := 2; i < len(cues); i++ {
			st := time.Duration(i+5) * time.Second
			cues[i] = subtitle.Cue{Start: st, End: st + time.Second, Text: fmt.Sprintf("later-%d", i)}
		}
		a.replacePlayerSubtitleCues(cues)

		// Translate ONLY cues[0] by temporarily hiding cues[1] behind a translation.
		a.player.subCues[1].Translated = ""
		ex := a.playerExtra()
		idsBefore := append([]uint64(nil), ex.ensureSubCueIDs(a.player.subCues)...)

		// Trigger translation at t=500ms: both cues[0] and cues[1] dispatch.
		newUITester(t, func() {
			a.renderPlayerSubtitleOverlay(500*time.Millisecond, true)
		}, 640, 360)

		var cb0, cb1 func()
		select {
		case cb0 = <-dispatches:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first twin callback")
		}
		select {
		case cb1 = <-dispatches:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for second twin callback")
		}

		// Push 2 new cues to trim BOTH original twins out of the 1024-cue rolling buffer,
		// and insert a brand-new twin with identical (Start, End, Text) at 0..2s.
		a.applyEmbeddedCueBatch(a.player.loadReqID, a.player.subGen, []subtitle.Cue{
			{Start: 2000 * time.Second, End: 2001 * time.Second, Text: "tail-1"},
			{Start: 2002 * time.Second, End: 2003 * time.Second, Text: "tail-2"},
		})
		a.applyEmbeddedCueBatch(a.player.loadReqID, a.player.subGen, []subtitle.Cue{dup})

		if findCueIndexByID(a.player.subCues, ex.ensureSubCueIDs(a.player.subCues), 0, idsBefore[0], 0) != -1 {
			t.Fatal("trimmed cue ID 0 still found after rolling trim")
		}

		// Replaying trimmed callbacks MUST NOT write into the newly inserted duplicate.
		cb0()
		cb1()
		if a.player.subCues[0].Translated != "" {
			t.Fatalf("trimmed cue callback corrupted new duplicate cue: %q", a.player.subCues[0].Translated)
		}
	})
}

func TestDenseOverlappingCuesBoundRetryStateAndConcurrentAdmission(t *testing.T) {
	// 1. Bounded retry cooldown map even when 1000 distinct cues fail within 1ms.
	var bridge nativeSubtitleBridge
	now := time.Now()
	for id := uint64(1); id <= 1000; id++ {
		bridge.recordCueTranslationCooldown(1, 1, 1, id, now)
	}
	if got := len(bridge.transAttempts); got > maxCueTranslationAttempts {
		t.Fatalf("transAttempts grew to %d, want <= %d", got, maxCueTranslationAttempts)
	}

	// 2. Bounded concurrent admission on dense simultaneous overlap (80 active cues),
	//    leaving deferred cues eligible (no cooldown / no error) for the next pass.
	gate := make(chan struct{})
	var active atomic.Int32
	var peak atomic.Int32
	var total atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		cur := active.Add(1)
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
		total.Add(1)
		<-gate
		active.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ZH:" + req.Text})
	}))
	defer srv.Close()

	a := newTestAppWithStore(t)
	a.settings.subProvider = "MTranServer"
	a.settings.subMTranCustom = true
	a.settings.subMTranURL = srv.URL
	a.settings.subTargetLang = "简体中文"
	a.syncSubtitleTranslator()

	dispatches := make(chan func(), 128)
	a.dispatchFn = func(fn func()) { dispatches <- fn }
	a.player.playing = true
	a.player.sessionActive = true
	a.player.loadReqID = 20
	a.player.subGen = 1
	a.player.subtitleMode = 3

	const cueCount = 40
	cues := make([]subtitle.Cue, cueCount)
	for i := range cues {
		cues[i] = subtitle.Cue{
			Start: 1 * time.Second,
			End:   10 * time.Second,
			Text:  fmt.Sprintf("Dense line %d", i),
		}
	}
	a.replacePlayerSubtitleCues(cues)

	tt := newSubtitleOverlayHarness(t, func() {
		a.renderPlayerSubtitleOverlay(5*time.Second, true)
	}, 640, 360)

	// Immediately render a second frame while first batch is blocked.
	tt.rebuild()

	ex := a.playerExtra()
	if got := int(ex.subCueInFlight.Load()); got != maxCueTranslationInFlight {
		t.Fatalf("in-flight cue goroutines = %d, want exact cap %d (not %d)", got, maxCueTranslationInFlight, cueCount)
	}
	// Deferred cues MUST NOT be placed on cooldown or given errors.
	if got := len(ex.nativeSubBridge.transAttempts); got != 0 {
		t.Fatalf("deferred cues were placed on cooldown: transAttempts=%d, want 0", got)
	}
	if got := len(ex.nativeSubBridge.transErrors); got != 0 {
		t.Fatalf("deferred cues recorded errors: transErrors=%d, want 0", got)
	}

	// Unblock provider and drain all passes until every dense cue translates cleanly.
	close(gate)
	deadline := time.After(5 * time.Second)
	for {
		allDone := true
		for i := range a.player.subCues {
			if a.player.subCues[i].Translated == "" {
				allDone = false
				break
			}
		}
		if allDone {
			break
		}
		select {
		case fn := <-dispatches:
			fn()
			tt.rebuild()
		case <-deadline:
			translated := 0
			for i := range a.player.subCues {
				if a.player.subCues[i].Translated != "" {
					translated++
				}
			}
			t.Fatalf("timed out translating dense cues: %d/%d translated", translated, cueCount)
		}
	}
	if got := total.Load(); got != cueCount {
		t.Fatalf("total provider calls = %d, want %d", got, cueCount)
	}
}

func TestPartialTranslationKeepsSimultaneousDialogueAndPerCueWarning(t *testing.T) {
	// Cue A ("Speaker Alpha") succeeds AFTER Cue B ("Speaker Beta") fails.
	failDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Text == "Speaker Beta" {
			http.Error(w, "upstream boom", http.StatusInternalServerError)
			return
		}
		<-failDone
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "译文甲"})
	}))
	defer srv.Close()

	a := newTestAppWithStore(t)
	a.settings.subProvider = "MTranServer"
	a.settings.subMTranCustom = true
	a.settings.subMTranURL = srv.URL
	a.settings.subTargetLang = "简体中文"
	a.settings.subTranslationMode = "仅译文"
	a.settings.validateTranslation = true
	a.syncSubtitleTranslator()

	dispatches := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { dispatches <- fn }
	a.player.playing = true
	a.player.sessionActive = true
	a.player.loadReqID = 30
	a.player.subGen = 1
	a.player.subtitleMode = 3

	a.replacePlayerSubtitleCues([]subtitle.Cue{
		{Start: 1 * time.Second, End: 6 * time.Second, Text: "Speaker Alpha"},
		{Start: 2 * time.Second, End: 4 * time.Second, Text: "Speaker Beta"},
	})

	pos := 2500 * time.Millisecond
	tt := newSubtitleOverlayHarness(t, func() {
		a.renderPlayerSubtitleOverlay(pos, true)
	}, 640, 360)

	// Drain Cue B's failure first, then release and drain Cue A's success.
	select {
	case fn := <-dispatches:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Cue B failure callback")
	}
	close(failDone)
	select {
	case fn := <-dispatches:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Cue A success callback")
	}

	// Render at 2.5s in "仅译文" mode:
	// 1. Cue A shows its translation "译文甲", AND Cue B's original "Speaker Beta"
	//    MUST still be visible instead of vanishing!
	// 2. Cue B's warning pill MUST stay visible even though Cue A succeeded after it!
	tt.rebuild()
	joined := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(joined, "译文甲") {
		t.Fatalf("missing translated Cue A in %q", joined)
	}
	if !strings.Contains(joined, "Speaker Beta") {
		t.Fatalf("untranslated simultaneous Cue B vanished in 仅译文 mode: %q", joined)
	}
	if a.playerExtra().subTransError == "" || !strings.Contains(joined, "字幕翻译失败") {
		t.Fatalf("Cue A success wiped Cue B's active warning: subTransError=%q texts=%q",
			a.playerExtra().subTransError, joined)
	}

	// Advance to 4.5s: Cue B has left screen, only translated Cue A remains.
	// Warning pill MUST now clear cleanly.
	pos = 4500 * time.Millisecond
	tt.rebuild()
	joined = strings.Join(tt.Texts(), "\n")
	if !strings.Contains(joined, "译文甲") || strings.Contains(joined, "Speaker Beta") {
		t.Fatalf("at 4.5s unexpected texts: %q", joined)
	}
	if a.playerExtra().subTransError != "" || strings.Contains(joined, "字幕翻译失败") {
		t.Fatalf("warning did not clear after failing Cue B left screen: subTransError=%q texts=%q",
			a.playerExtra().subTransError, joined)
	}
}

func TestRelaySubtitleOverlaySchedulesShortCueBoundaryRepaints(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playing = true
	a.player.sessionActive = true
	a.player.loadReqID = 40
	a.player.subtitleMode = 1
	a.player.nativeActive = false
	a.player.nativeSurf = nil

	a.replacePlayerSubtitleCues([]subtitle.Cue{
		{Start: 120 * time.Millisecond, End: 280 * time.Millisecond, Text: "Brief Flash"},
		{Start: 800 * time.Millisecond, End: 950 * time.Millisecond, Text: "Second Flash"},
	})

	var start time.Time
	tt := newSubtitleOverlayHarness(t, func() {
		c := ui.Current()
		if start.IsZero() {
			start = c.Now()
		}
		pos := c.Now().Sub(start)
		a.renderPlayerSubtitleOverlay(pos, true)
	}, 640, 360)

	// At t=0: before the short cue starts.
	if tt.HasText("Brief Flash") {
		t.Fatalf("short cue appeared too early at t=0: %v", tt.Texts())
	}

	// Advance 120ms without manual rebuild: the overlay's scheduled wake MUST
	// land on the exact start boundary (well under the 500ms relay tick).
	before := tt.wakeCount()
	tt.Advance(120 * time.Millisecond)
	if tt.wakeCount() <= before {
		t.Fatalf("relay overlay scheduled no repaint for the 120ms cue start")
	}
	if !tt.HasText("Brief Flash") {
		t.Fatalf("relay overlay missed short cue start boundary at 120ms: %v", tt.Texts())
	}

	// Advance 160ms to 280ms: the overlay's wake MUST land on the end boundary.
	before = tt.wakeCount()
	tt.Advance(160 * time.Millisecond)
	if tt.wakeCount() <= before {
		t.Fatalf("relay overlay scheduled no repaint for the 280ms cue end")
	}
	if tt.HasText("Brief Flash") {
		t.Fatalf("relay overlay missed short cue end boundary at 280ms: %v", tt.Texts())
	}

	// Stopping playback must stop scheduling future cue-boundary repaints: a
	// frame after the stop rebuilds the overlay, which then schedules nothing.
	a.player.playing = false
	tt.rebuild()
	afterStop := tt.wakeCount()
	tt.Advance(time.Second)
	if tt.wakeCount() != afterStop {
		t.Fatalf("stopped relay playback still fired cue-boundary repaints (wakes grew from %d to %d)", afterStop, tt.wakeCount())
	}
}

func TestSingleCueErrTranslationBusyRetriesPromptlyWithout30sCooldown(t *testing.T) {
	var attempts atomic.Int32
	origFn := translateSubtitleCueFn
	translateSubtitleCueFn = func(ctx context.Context, tr any, text string, contextLines []string, media subtitle.MediaContext) (string, error) {
		if attempts.Add(1) == 1 {
			return "", subtitle.ErrTranslationBusy
		}
		return "ZH:" + text, nil
	}
	t.Cleanup(func() { translateSubtitleCueFn = origFn })

	// Use a gated MTran server so we can also verify the 250ms wakeup when the
	// translator is saturated at 64 active calls during the busy callback render.
	block := make(chan struct{})
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(block) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "filler"})
	}))
	// Register srv.Close first and unblock second so LIFO cleanup always
	// unblocks any waiting HTTP handler before srv.Close() runs on failure.
	t.Cleanup(srv.Close)
	t.Cleanup(unblock)

	a := newTestAppWithStore(t)
	a.settings.subProvider = "MTranServer"
	a.settings.subMTranCustom = true
	a.settings.subMTranURL = srv.URL
	a.settings.subTargetLang = "简体中文"
	a.syncSubtitleTranslator()

	dispatches := make(chan func(), 8)
	var inFlightAtDispatch atomic.Int32
	inFlightAtDispatch.Store(-1)
	a.dispatchFn = func(fn func()) {
		inFlightAtDispatch.Store(a.playerExtra().subCueInFlight.Load())
		dispatches <- fn
	}
	// Paused playback ensures only the 250ms busy retry timer (not cue boundary
	// repaints) can wake the overlay!
	a.player.playing = false
	a.player.sessionActive = true
	a.player.loadReqID = 50
	a.player.subGen = 1
	a.player.subtitleMode = 3
	a.replacePlayerSubtitleCues([]subtitle.Cue{
		{Start: 1 * time.Second, End: 10 * time.Second, Text: "Single busy cue"},
	})

	tt := newSubtitleOverlayHarness(t, func() {
		a.renderPlayerSubtitleOverlay(2*time.Second, true)
	}, 640, 360)

	// Drain the ErrTranslationBusy callback and verify the worker released its
	// in-flight slot strictly BEFORE queuing the UI callback.
	select {
	case fn := <-dispatches:
		if got := inFlightAtDispatch.Load(); got != 0 {
			t.Fatalf("subCueInFlight at dispatchTo = %d, want 0 (must release before dispatching)", got)
		}
		fn()
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ErrTranslationBusy callback")
	}

	// Lone cue MUST NOT be trapped by lastCueAttempt/lastCueTriedAt 30s fallback,
	// nor placed in transAttempts/transErrors.
	if a.player.lastCueAttempt != (subtitle.Cue{}) || !a.player.lastCueTriedAt.IsZero() {
		t.Fatalf("lastCueAttempt/lastCueTriedAt not cleared on lone ErrTranslationBusy: %+v %v",
			a.player.lastCueAttempt, a.player.lastCueTriedAt)
	}
	ex := a.playerExtra()
	if len(ex.nativeSubBridge.transAttempts) != 0 || len(ex.nativeSubBridge.transErrors) != 0 {
		t.Fatalf("ErrTranslationBusy recorded cooldown/error: attempts=%d errors=%d",
			len(ex.nativeSubBridge.transAttempts), len(ex.nativeSubBridge.transErrors))
	}

	// Saturate all 64 slots on a.subTranslator so the busy-callback render sees
	// AvailableCapacity()==0 and MUST arm the 250ms c.After retry timer.
	satCtx, satCancel := context.WithCancel(t.Context())
	defer satCancel()
	var satWG sync.WaitGroup
	for i := range 64 {
		satWG.Add(1)
		go func(i int) {
			defer satWG.Done()
			_, _ = a.subTranslator.Translate(satCtx, fmt.Sprintf("sat-%d", i), nil, subtitle.MediaContext{})
		}(i)
	}
	deadline := time.Now().Add(2 * time.Second)
	for a.subTranslator.AvailableCapacity() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := a.subTranslator.AvailableCapacity(); got != 0 {
		t.Fatalf("failed to saturate translator capacity: remaining=%d", got)
	}

	// Render while paused and saturated: consumes busyRetryPending and arms 250ms timer.
	tt.rebuild()

	// Free translator capacity, then advance 250ms WITHOUT manual tt.Frame():
	// the scheduled 250ms timer MUST wake the paused overlay and retry the cue!
	satCancel()
	unblock()
	satWG.Wait()
	for a.subTranslator.AvailableCapacity() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	tt.Advance(250 * time.Millisecond)
	select {
	case fn := <-dispatches:
		fn()
	case <-time.After(2 * time.Second):
		t.Fatal("paused lone cue missed its 250ms retry wakeup after ErrTranslationBusy")
	}

	if got := a.player.subCues[0].Translated; got != "ZH:Single busy cue" {
		t.Fatalf("cue Translated = %q, want %q", got, "ZH:Single busy cue")
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
}

func TestSubtitleTranslationFIFOsStayBoundedAcrossRepeatedFailClearCycles(t *testing.T) {
	var bridge nativeSubtitleBridge
	now := time.Now()
	const activeWindow = 10
	for id := uint64(1); id <= 2000; id++ {
		bridge.recordCueTranslationError(1, 1, 1, id, "boom")
		bridge.recordCueTranslationCooldown(1, 1, 1, id, now)
		if id > activeWindow {
			old := id - activeWindow
			bridge.clearCueTranslationError(old)
			bridge.clearCueTranslationCooldown(old)
		}
		if len(bridge.transErrorQueue) > 2*maxCueTranslationErrors {
			t.Fatalf("at id=%d transErrorQueue grew to %d, want <= %d",
				id, len(bridge.transErrorQueue), 2*maxCueTranslationErrors)
		}
		if len(bridge.transAttemptQueue) > 2*maxCueTranslationAttempts {
			t.Fatalf("at id=%d transAttemptQueue grew to %d, want <= %d",
				id, len(bridge.transAttemptQueue), 2*maxCueTranslationAttempts)
		}
	}
	if len(bridge.transErrors) != activeWindow || len(bridge.transAttempts) != activeWindow {
		t.Fatalf("live entries = (%d, %d), want (%d, %d)",
			len(bridge.transErrors), len(bridge.transAttempts), activeWindow, activeWindow)
	}
}

func TestNativeEOFStopsSchedulingSubtitleRepaints(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.playing = true
	a.player.sessionActive = true
	a.player.loadReqID = 60
	a.player.subtitleMode = 1
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.State = "playing"
	a.replacePlayerSubtitleCues([]subtitle.Cue{
		{Start: 0, End: 10 * time.Second, Text: "Final line"},
	})

	tt := newSubtitleOverlayHarness(t, func() {
		a.renderPlayerSubtitleOverlay(5*time.Second, true)
	}, 640, 360)

	// While playing, the end boundary at 10s (5s ahead) schedules a repaint.
	before := tt.wakeCount()
	tt.Advance(5 * time.Second)
	if tt.wakeCount() <= before {
		t.Fatalf("playing native overlay did not schedule the cue-end repaint (wakes=%d)", tt.wakeCount())
	}

	// Native EOF: even if a.player.playing is still true and the cue extends past
	// the final position, subtitle repaints MUST stop scheduling. The frame after
	// the EOF rebuilds the overlay, which then schedules nothing.
	a.player.nativeSnap.State = "ended"
	tt.rebuild()
	afterEOF := tt.wakeCount()
	tt.Advance(10 * time.Second)
	if tt.wakeCount() != afterEOF {
		t.Fatalf("native EOF kept firing subtitle boundary repaints (wakes grew from %d to %d)", afterEOF, tt.wakeCount())
	}
}
