package mpvbackend

import (
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"binggantv/internal/player"
)

type point2D struct{ x, y int }

func applyClockwiseDeg(p point2D, deg int) point2D {
	norm := ((deg % 360) + 360) % 360
	steps := ((norm + 45) / 90) % 4
	for range steps {
		// Screen coordinates (+x right, +y down): 90 deg clockwise maps (x, y) -> (-y, x).
		p = point2D{x: -p.y, y: p.x}
	}
	return p
}

func applyFlips(p point2D, flipH, flipV bool) point2D {
	if flipH {
		p.x = -p.x
	}
	if flipV {
		p.y = -p.y
	}
	return p
}

func applyMPVGeometryFilterChain(p point2D, vf string) point2D {
	if vf == "" {
		return p
	}
	for tok := range strings.SplitSeq(vf, ",") {
		switch tok {
		case "hflip":
			p.x = -p.x
		case "vflip":
			p.y = -p.y
		case "transpose=dir=clock":
			p = point2D{x: -p.y, y: p.x}
		case "transpose=dir=cclock":
			p = point2D{x: p.y, y: -p.x}
		}
	}
	return p
}

// TestExhaustiveD4_ComposeVideoTransform verifies composeVideoTransform and
// videoFilterChainForRotation exhaustively against the dihedral group D4 pixel
// coordinate oracle across all container rotations, manual rotations, and flips.
func TestExhaustiveD4_ComposeVideoTransform(t *testing.T) {
	basis := []point2D{{x: 2, y: 5}, {x: -3, y: 7}, {x: 11, y: -4}}
	angles := []int{
		-1080, -990, -900, -810, -720, -630, -540, -450, -360, -270, -180, -90,
		0, 90, 180, 270, 360, 450, 540, 630, 720, 810, 900, 990, 1080,
	}

	checked := 0
	for _, cDeg := range angles {
		for _, mDeg := range angles {
			for _, fh := range []bool{false, true} {
				for _, fv := range []bool{false, true} {
					manual := player.VideoTransform{RotateDeg: mDeg, FlipH: fh, FlipV: fv}
					outFH, outFV, outRot := composeVideoTransform(cDeg, manual)
					if outRot != 0 && outRot != 90 && outRot != 180 && outRot != 270 {
						t.Fatalf("unnormalized composed rotation %d for (%d, %+v)", outRot, cDeg, manual)
					}

					vf := videoFilterChainForRotation(player.BackendOpenRequest{VideoTransform: manual}, cDeg)

					for _, pt := range basis {
						// Oracle: container display rotation first, then manual flips, then manual rotation.
						normManual := player.NormalizeVideoTransform(manual)
						want := applyClockwiseDeg(pt, cDeg)
						want = applyFlips(want, normManual.FlipH, normManual.FlipV)
						want = applyClockwiseDeg(want, normManual.RotateDeg)

						// Composed algebraic output: pre-rotation flips then total clockwise rotation.
						gotComposed := applyClockwiseDeg(applyFlips(pt, outFH, outFV), outRot)
						if gotComposed != want {
							t.Fatalf("D4 mismatch for container=%d manual=%+v on %+v: composed=(%v,%v,%d)->%+v, want %+v",
								cDeg, manual, pt, outFH, outFV, outRot, gotComposed, want)
						}

						// Emitted mpv vf filter chain execution must match identical D4 element.
						gotVF := applyMPVGeometryFilterChain(pt, vf)
						if gotVF != want {
							t.Fatalf("vf D4 mismatch for container=%d manual=%+v vf=%q on %+v: got %+v, want %+v",
								cDeg, manual, vf, pt, gotVF, want)
						}
					}
					checked++
				}
			}
		}
	}

	// Verify D4 group cardinality: the 16 canonical (c in {0,90,180,270}, fh, fv) outputs
	// collapse onto the exact 8 distinct symmetry elements of D4.
	type d4Elem [3]point2D
	seenElems := make(map[d4Elem]struct{})
	for _, rot := range []int{0, 90, 180, 270} {
		for _, fh := range []bool{false, true} {
			for _, fv := range []bool{false, true} {
				outFH, outFV, outRot := composeVideoTransform(0, player.VideoTransform{RotateDeg: rot, FlipH: fh, FlipV: fv})
				var elem d4Elem
				for i, pt := range basis {
					elem[i] = applyClockwiseDeg(applyFlips(pt, outFH, outFV), outRot)
				}
				seenElems[elem] = struct{}{}
			}
		}
	}
	if len(seenElems) != 8 {
		t.Fatalf("D4 image cardinality = %d, want 8", len(seenElems))
	}
	t.Logf("Exhaustive D4 oracle verified %d transform combinations onto |D4|=8 symmetries", checked)
}

// TestProp_RotationStateAndMetadataCacheMonotonicity verifies rotationState
// vfGen monotonicity, stale-poll protection, and metadataCache loadSeq isolation.
func TestProp_RotationStateAndMetadataCacheMonotonicity(t *testing.T) {
	rng := rand.New(rand.NewPCG(91, 2026))
	for trial := 0; trial < 100; trial++ {
		var rs rotationState
		prevGen := rs.vfGen
		req := player.BackendOpenRequest{}

		for step := 0; step < 40; step++ {
			switch rng.IntN(5) {
			case 0: // reset (new file load)
				rs.reset()
				if rs.vfGen <= prevGen {
					t.Fatalf("reset did not strictly increment vfGen (%d -> %d)", prevGen, rs.vfGen)
				}
				if rs.sourceRotate != 0 || rs.filterOwnsSourceRotate {
					t.Fatalf("reset left non-zero state: %+v", rs)
				}
				prevGen = rs.vfGen

			case 1: // user manual transform
				req.VideoTransform = player.VideoTransform{
					RotateDeg: rng.IntN(4) * 90,
					FlipH:     rng.IntN(2) == 1,
					FlipV:     rng.IntN(2) == 1,
				}
				wasOwned := rs.filterOwnsSourceRotate
				hadSource := rs.sourceRotate != 0
				needNo, _ := rs.applyManualTransform(req)
				if rs.vfGen <= prevGen {
					t.Fatalf("applyManualTransform did not advance vfGen (%d -> %d)", prevGen, rs.vfGen)
				}
				if wasOwned && !rs.filterOwnsSourceRotate {
					t.Fatal("filterOwnsSourceRotate regressed within load")
				}
				if hadSource && !wasOwned && (!needNo || !rs.filterOwnsSourceRotate) {
					t.Fatal("nonzero sourceRotate failed to claim filter ownership on manual transform")
				}
				prevGen = rs.vfGen

			case 2: // non-transform filter control
				req.QualityEnhance = rng.IntN(2) == 1
				_ = rs.applyFilterControl(req)
				if rs.vfGen <= prevGen {
					t.Fatalf("applyFilterControl did not advance vfGen (%d -> %d)", prevGen, rs.vfGen)
				}
				prevGen = rs.vfGen

			case 3: // fresh poll sample (startVFGen == rs.vfGen)
				sample := rotationSample{
					hasDecRotate:       rng.IntN(3) == 0,
					decRotate:          rng.IntN(4) * 90,
					hasParamsRotate:    rng.IntN(2) == 0,
					paramsRotate:       rng.IntN(4) * 90,
					unappliedOutRotate: rng.IntN(2) * 90,
				}
				wasOwned := rs.filterOwnsSourceRotate
				_, applyVF, stale, _ := rs.reconcilePoll(req, rs.vfGen, sample)
				if stale {
					t.Fatal("fresh poll with matching startVFGen marked stale")
				}
				if wasOwned && !rs.filterOwnsSourceRotate {
					t.Fatal("filterOwnsSourceRotate regressed on poll")
				}
				if applyVF && rs.vfGen <= prevGen {
					t.Fatal("reconcilePoll requested applyVF without advancing vfGen")
				}
				if rs.vfGen < prevGen {
					t.Fatal("vfGen decreased")
				}
				prevGen = rs.vfGen

			case 4: // stale poll sample racing with an intervening user control (startVFGen < rs.vfGen)
				if rs.vfGen == 0 {
					continue
				}
				savedSource := rs.sourceRotate
				sample := rotationSample{
					hasDecRotate:       false,
					hasParamsRotate:    true,
					paramsRotate:       (savedSource + 90) % 360,
					unappliedOutRotate: 270,
				}
				_, _, stale, _ := rs.reconcilePoll(req, rs.vfGen-1, sample)
				if !stale {
					t.Fatal("stale poll (startVFGen < vfGen) was not flagged stale")
				}
				// Unlocked non-decoder paramsRotate / unappliedOutRotate from a stale
				// generation must NEVER overwrite sourceRotate.
				if rs.sourceRotate != savedSource {
					t.Fatalf("stale poll clobbered sourceRotate (%d -> %d)", savedSource, rs.sourceRotate)
				}
				if rs.vfGen < prevGen {
					t.Fatal("vfGen decreased on stale poll")
				}
				prevGen = rs.vfGen
			}
		}
	}

	// metadataCache monotonicity & loadSeq boundary isolation.
	cache := metadataCache{unobserved: allMetadata}
	t0 := time.Unix(1_700_000_000, 0)
	staticCalls := 0
	trackCalls := 0

	// Load #1: initial startup returns empty static dimensions, then decoder populates width.
	width := 0
	trackJSON := `[{"id":1,"type":"audio","codec":"aac","selected":true}]`
	snap := cache.read(1, t0, func() player.BackendSnapshot {
		staticCalls++
		return player.BackendSnapshot{Width: width}
	}, func() (string, bool) {
		trackCalls++
		return trackJSON, true
	})
	if staticCalls != 1 || trackCalls != 1 || len(snap.AudioTracks) != 1 {
		t.Fatalf("initial metadata read calls=(%d,%d) audio=%d", staticCalls, trackCalls, len(snap.AudioTracks))
	}

	// Next tick 100ms later while Width==0: retryStatic must re-read static WITHOUT re-parsing tracks!
	width = 1920
	snap = cache.read(1, t0.Add(100*time.Millisecond), func() player.BackendSnapshot {
		staticCalls++
		return player.BackendSnapshot{Width: width, Height: 1080}
	}, func() (string, bool) {
		trackCalls++
		return trackJSON, true
	})
	if staticCalls != 2 || trackCalls != 1 || snap.Width != 1920 || len(snap.AudioTracks) != 1 {
		t.Fatalf("startup retry calls=(%d,%d) width=%d audio=%d", staticCalls, trackCalls, snap.Width, len(snap.AudioTracks))
	}

	// Within 5s fallback window once static metadata is populated: zero extra calls.
	_ = cache.read(1, t0.Add(time.Second), func() player.BackendSnapshot {
		staticCalls++
		return player.BackendSnapshot{Width: width, Height: 1080}
	}, func() (string, bool) {
		trackCalls++
		return trackJSON, true
	})
	if staticCalls != 2 || trackCalls != 1 {
		t.Fatalf("unexpected poll within fallback window: (%d,%d)", staticCalls, trackCalls)
	}

	// Advancing loadSeq (Load #2) immediately invalidates both static and track caches.
	trackJSON = `[]`
	snap2 := cache.read(2, t0.Add(2*time.Second), func() player.BackendSnapshot {
		staticCalls++
		return player.BackendSnapshot{Width: 1280, Height: 720}
	}, func() (string, bool) {
		trackCalls++
		return trackJSON, true
	})
	if staticCalls != 3 || trackCalls != 2 || snap2.Width != 1280 || len(snap2.AudioTracks) != 0 {
		t.Fatalf("loadSeq=2 failed to invalidate stale tracks/static: calls=(%d,%d) snap=%+v", staticCalls, trackCalls, snap2)
	}
}

// TestProp_MediaOptionsAndHeaderFieldsSafety verifies explicit cache-pause-initial,
// per-open state resets, low-memory caps, and headerFields sanitization/escaping.
func TestProp_MediaOptionsAndHeaderFieldsSafety(t *testing.T) {
	rng := rand.New(rand.NewPCG(77, 88))
	for i := 0; i < 200; i++ {
		live := rng.IntN(2) == 1
		lowMem := rng.IntN(2) == 1
		req := player.BackendOpenRequest{
			LiveStream:            live,
			LowMemoryProfile:      lowMem,
			HardwareDecode:        rng.IntN(2) == 1,
			SecondOpen:            rng.IntN(2) == 1,
			MiniBufferSec:         float64(rng.IntN(40)) - 5,
			QualityEnhance:        rng.IntN(2) == 1,
			FrameInterp:           rng.IntN(2) == 1,
			AutoDeinterlace:       rng.IntN(2) == 1,
			DeinterlaceDoubleRate: rng.IntN(2) == 1,
			UserAgent:             "TestAgent\r\nEvil: 1",
			Referer:               "https://ref.example\x00/bad",
			Headers: map[string]string{
				"Host":                "spoofed.example",
				"Content-Length":      "999",
				"Transfer-Encoding":   "chunked",
				"Proxy-Authorization": "Basic secret",
				"User-Agent":          "IgnoredMapUA",
				"Referer":             "https://ignored.ref",
				"Connection":          "X-HopByHop, Keep-Alive",
				"X-HopByHop":          "drop-me",
				"X-Bad-CRLF":          "a\nb",
				"X-Comma-Slash":       `a,b\c`,
			},
			Volume:  float64(rng.IntN(300)) - 20,
			Rate:    float64(rng.IntN(600)) / 100.0,
			ABLoopA: 10,
			ABLoopB: 5, // B <= A invalid -> both must reset to "no"
		}

		opts := mediaOptions(req)
		byName := make(map[string]string, len(opts))
		for _, opt := range opts {
			byName[opt.Name] = opt.Value
		}

		// Explicit cache-pause-initial must ALWAYS be present and match LiveStream.
		wantCachePause := "no"
		if live {
			wantCachePause = "yes"
		}
		if got, ok := byName["cache-pause-initial"]; !ok || got != wantCachePause {
			t.Fatalf("cache-pause-initial = (%q, %v), want (%q, true)", got, ok, wantCachePause)
		}

		// Cross-loadfile sticky properties must ALWAYS be explicitly reset.
		for _, mustReset := range []struct{ k, v string }{
			{"video-rotate", "0"},
			{"sub-visibility", "no"},
			{"sub-delay", "0"},
			{"ab-loop-a", "no"},
			{"ab-loop-b", "no"},
			{"user-agent", defaultUserAgent},
			{"referrer", ""},
		} {
			if got, ok := byName[mustReset.k]; !ok || got != mustReset.v {
				t.Fatalf("option %s = (%q, %v), want %q", mustReset.k, got, ok, mustReset.v)
			}
		}

		if lowMem {
			if byName["demuxer-max-bytes"] != "16MiB" || byName["vd-lavc-threads"] != "2" {
				t.Fatalf("low-memory caps missing: max=%q threads=%q", byName["demuxer-max-bytes"], byName["vd-lavc-threads"])
			}
			if byName["interpolation"] != "no" || strings.Contains(byName["vf"], qualityEnhanceFilter) {
				t.Fatalf("low-memory failed to disable heavy filters: interp=%q vf=%q", byName["interpolation"], byName["vf"])
			}
		}

		// headerFields must drop stack-owned, UA/Referer, CRLF, and nominated headers,
		// while escaping commas and backslashes in surviving fields.
		wantHdr := `X-Comma-Slash: a\,b\\c`
		if byName["http-header-fields"] != wantHdr {
			t.Fatalf("http-header-fields = %q, want %q", byName["http-header-fields"], wantHdr)
		}
	}
}

// TestProp_RenderTargetForDisplayAndByteEstimatorBounds verifies bounds and
// monotonicity of renderTargetForDisplay and byteEstimator across edge inputs.
func TestProp_RenderTargetForDisplayAndByteEstimatorBounds(t *testing.T) {
	dims := []int{-100, 0, 1, 16, 160, 320, 640, 1280, 1920, 3840, 7680}
	displays := []int{-50, 0, 1, 80, 200, 480, 960, 1440, 2560}
	for _, vw := range dims {
		for _, vh := range dims {
			for _, mode := range []int{0, 1, 2, 3, 99} {
				for _, dw := range displays {
					for _, dh := range displays {
						w, h := renderTargetForDisplay(vw, vh, mode, dw, dh)
						if vw <= 0 || vh <= 0 {
							if w != 0 || h != 0 {
								t.Fatalf("non-positive video (%d,%d) produced (%d,%d)", vw, vh, w, h)
							}
							continue
						}
						if w < 1 || w > maxRenderWidth || h < 1 || h > maxRenderHeight {
							t.Fatalf("renderTargetForDisplay(%d,%d,%d,%d,%d) = (%d,%d) out of [1..%d, 1..%d]",
								vw, vh, mode, dw, dh, w, h, maxRenderWidth, maxRenderHeight)
						}
						if mode != 2 && dw > 0 && dh > 0 {
							baseW, baseH := renderTargetForAspect(vw, vh, mode)
							if w > baseW || h > baseH {
								t.Fatalf("non-fill mode %d upscaled (%d,%d) past aspect target (%d,%d)",
									mode, w, h, baseW, baseH)
							}
						}
					}
				}
			}
		}
	}

	// byteEstimator monotonicity, sleep-gap clamping (dtSec <= 1s), NaN/Inf immunity, and MaxInt64 cap.
	var est byteEstimator
	samples := [][2]float64{
		{math.NaN(), 0.5},
		{1000, math.NaN()},
		{math.Inf(1), 0.5},
		{1000, math.Inf(1)},
		{-5000, 1.0},
		{1000, -2.0},
		{0, 1.0},
	}
	for _, s := range samples {
		if got := est.observe(s[0], s[1]); got != 0 {
			t.Fatalf("invalid sample (%v,%v) mutated byteEstimator to %d", s[0], s[1], got)
		}
	}

	// A 60s sleep gap at 1000 B/s must integrate at most 1s (1000 bytes).
	if got := est.observe(1000, 60.0); got != 1000 {
		t.Fatalf("sleep gap observe(1000, 60s) = %d, want 1000", got)
	}

	prev := int64(1000)
	rng := rand.New(rand.NewPCG(19, 23))
	for i := 0; i < 200; i++ {
		rate := rng.Float64()*1e8 - 1e7
		dt := rng.Float64()*3.0 - 0.5
		cur := est.observe(rate, dt)
		if cur < prev {
			t.Fatalf("byteEstimator regressed: %d -> %d on (%v,%v)", prev, cur, rate, dt)
		}
		prev = cur
	}

	// Saturation at math.MaxInt64 without signed overflow wrap.
	if got := est.observe(1e30, 1.0); got != math.MaxInt64 {
		t.Fatalf("overflow saturation = %d, want MaxInt64", got)
	}
	est.reset()
	if got := est.observe(0, 0); got != 0 {
		t.Fatalf("after reset = %d, want 0", got)
	}
}

// TestFSM_SWHDRTonemapMonitor exhaustively verifies M1: the software HDR-to-SDR
// tonemap persistence monitor across playing/paused, SDR/empty/PQ/HLG samples,
// position advances, wall-clock grace boundaries, and LowMemoryProfile gating.
func TestFSM_SWHDRTonemapMonitor(t *testing.T) {
	// 1. needsSWHDRTonemap + buildVideoFilterChain LowMemory gating.
	for _, kind := range []player.DynamicRangeKind{
		"", player.DynamicRangeSDR, player.DynamicRangeHDR,
		player.DynamicRangeHDR10, player.DynamicRangeHLG, player.DynamicRangeDolbyVision,
	} {
		for _, lowMem := range []bool{false, true} {
			got := needsSWHDRTonemap(string(kind), lowMem)
			want := !lowMem && (kind == player.DynamicRangeHDR10 || kind == player.DynamicRangeHLG)
			if got != want {
				t.Fatalf("needsSWHDRTonemap(%q, lowMem=%v) = %v, want %v", kind, lowMem, got, want)
			}
			vf := buildVideoFilterChain(player.BackendOpenRequest{LowMemoryProfile: lowMem}, 0, true)
			hasTonemap := strings.Contains(vf, swHDRTonemapFilter)
			if hasTonemap != !lowMem {
				t.Fatalf("buildVideoFilterChain(lowMem=%v, swTonemap=true) hasTonemap=%v, want %v (vf=%q)", lowMem, hasTonemap, !lowMem, vf)
			}
		}
	}

	// 2. Stateful randomized + boundary FSM over swTonemapMonitor.
	t0 := time.Unix(1_700_000_000, 0)
	var m swTonemapMonitor

	// Single raw HDR poll NEVER trips immediately even after long wall time.
	if m.observe(t0, true, "pq", 10.0, true) {
		t.Fatal("first raw HDR poll tripped monitor prematurely")
	}
	// Empty gamma sample during transition does NOT reset the raw HDR streak.
	if m.observe(t0.Add(300*time.Millisecond), true, "  ", 10.3, true) {
		t.Fatal("blank gamma sample tripped monitor")
	}
	// SDR frame drains through -> MUST reset persistence without disabling future detection!
	if m.observe(t0.Add(400*time.Millisecond), true, "bt.1886", 10.4, true) {
		t.Fatal("SDR gamma tripped monitor")
	}
	if !m.rawHDRSince.IsZero() || m.rawHDRPolls != 0 {
		t.Fatalf("SDR gamma failed to reset monitor: %+v", m)
	}
	// Now HLG starts arriving after SDR drain: 2nd poll with >= 0.75s pos advance AND >= 600ms wall trips!
	t1 := t0.Add(time.Second)
	if m.observe(t1, true, "HLG", 11.0, true) {
		t.Fatal("first HLG poll tripped prematurely")
	}
	if m.observe(t1.Add(599*time.Millisecond), true, "hlg", 11.8, true) {
		t.Fatal("tripped before 600ms minimum wall elapsed")
	}
	if !m.observe(t1.Add(600*time.Millisecond), true, "hlg", 11.75, true) {
		t.Fatal("failed to trip at posAdvance=0.75s and elapsed=600ms")
	}

	// Wall-clock fallback without position (live stream where hasPos=false): trips at 1500ms on >= 2 polls.
	m.reset()
	if m.observe(t1, true, "pq", -1, false) {
		t.Fatal("first poll without pos tripped")
	}
	if m.observe(t1.Add(1499*time.Millisecond), true, "pq", -1, false) {
		t.Fatal("wall-clock fallback tripped before 1500ms")
	}
	if !m.observe(t1.Add(1500*time.Millisecond), true, "pq", -1, false) {
		t.Fatal("wall-clock fallback failed to trip at 1500ms")
	}

	// Pausing (playing=false) resets the monitor immediately and never trips.
	if m.observe(t1.Add(2*time.Second), false, "pq", 20.0, true) {
		t.Fatal("paused state tripped monitor")
	}
	if !m.rawHDRSince.IsZero() || m.rawHDRPolls != 0 {
		t.Fatalf("paused state did not reset monitor: %+v", m)
	}

	// Randomized oracle check across 200 sequences.
	rng := rand.New(rand.NewPCG(101, 202))
	gammas := []string{"", " ", "bt.1886", "srgb", "pq", "PQ", "hlg", "HLG"}
	for trial := 0; trial < 200; trial++ {
		var mon swTonemapMonitor
		var modelSince time.Time
		modelPos := -1.0
		modelPolls := 0
		now := t0
		pos := 0.0

		for step := 0; step < 30; step++ {
			now = now.Add(time.Duration(100+rng.IntN(700)) * time.Millisecond)
			pos += float64(rng.IntN(600)) / 1000.0
			playing := rng.IntN(5) != 0
			gamma := gammas[rng.IntN(len(gammas))]
			hasPos := rng.IntN(3) != 0

			got := mon.observe(now, playing, gamma, pos, hasPos)
			var want bool
			if !playing {
				modelSince, modelPos, modelPolls = time.Time{}, -1, 0
			} else if tr := strings.TrimSpace(gamma); tr != "" {
				if !isHDRTransferGamma(tr) {
					modelSince, modelPos, modelPolls = time.Time{}, -1, 0
				} else {
					modelPolls++
					if modelSince.IsZero() {
						modelSince = now
						if hasPos && pos >= 0 {
							modelPos = pos
						} else {
							modelPos = -1
						}
					}
					el := now.Sub(modelSince)
					adv := 0.0
					if hasPos && pos >= 0 && modelPos >= 0 && pos >= modelPos {
						adv = pos - modelPos
					}
					want = modelPolls >= swTonemapMinRawHDRPolls &&
						((adv >= swTonemapGracePosAdvanceSec && el >= swTonemapGracePosMinElapsed) || el >= swTonemapGraceWallElapsed)
				}
			}
			if got != want {
				t.Fatalf("trial %d step %d: observe = %v, oracle = %v", trial, step, got, want)
			}
		}
	}
}

// TestProp_HeaderFieldsCachePauseWaitAndRTSPWarmReset verifies M2 across
// randomized header maps, buffer/fast-start budgets, and RTSP -> HTTP warm reopens.
func TestProp_HeaderFieldsCachePauseWaitAndRTSPWarmReset(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 222))
	urls := []string{
		"rtsp://cam.example/live",
		"RTSP://cam.example/live",
		"rtsps://cam.example/live",
		"RTSPS://cam.example/live",
		"http://cdn.example/live.m3u8",
		"HTTPS://cdn.example/vod.mp4",
		"/tmp/local.ts",
		`C:\Videos\clip.mp4`,
	}
	for iter := 0; iter < 300; iter++ {
		rawURL := urls[rng.IntN(len(urls))]
		timeoutSec := rng.IntN(120) - 10
		miniBuf := float64(rng.IntN(40)) - 5
		secondOpen := rng.IntN(2) == 1
		live := rng.IntN(2) == 1

		buf := planBuffer(miniBuf, secondOpen)
		fastStartLive := secondOpen && live
		waitStr := cachePauseWaitValue(buf, fastStartLive)
		if waitStr == "" || strings.HasPrefix(waitStr, "-") {
			t.Fatalf("iter %d: invalid cachePauseWaitValue %q", iter, waitStr)
		}
		// Must stay strictly below the demuxer cache budget so libmpv cannot deadlock.
		var waitSec float64
		if _, err := parseFloatTestHelper(waitStr, &waitSec); err != nil || waitSec <= 0 || waitSec > buf.CacheSecs {
			t.Fatalf("iter %d: cache-pause-wait=%q out of (0, %.3f]", iter, waitStr, buf.CacheSecs)
		}
		if fastStartLive && waitSec > 0.2001 {
			t.Fatalf("iter %d: fast-start live cache-pause-wait=%v > 0.2s", iter, waitSec)
		}

		// RTSP timeout option must appear ONLY on rtsp:// or rtsps:// and reset to "" on warm non-RTSP reopens.
		lavfOpt := demuxerLavfOptions(rawURL, timeoutSec)
		if isRTSPURL(rawURL) {
			if !strings.HasPrefix(lavfOpt, "timeout=") {
				t.Fatalf("iter %d: RTSP URL %q missing timeout in demuxer-lavf-o=%q", iter, rawURL, lavfOpt)
			}
		} else if lavfOpt != "" {
			t.Fatalf("iter %d: non-RTSP URL %q leaked demuxer-lavf-o=%q", iter, rawURL, lavfOpt)
		}

		// Scheme canonicalization must lowercase remote schemes without touching local Windows paths.
		canon := canonicalizeRemoteScheme(rawURL)
		if strings.HasPrefix(rawURL, `C:\`) && canon != rawURL {
			t.Fatalf("Windows local path mutated: %q -> %q", rawURL, canon)
		}
		if strings.HasPrefix(strings.ToUpper(rawURL), "HTTPS://") && !strings.HasPrefix(canon, "https://") {
			t.Fatalf("uppercase HTTPS scheme not canonicalized: %q -> %q", rawURL, canon)
		}

		// Randomized headerFields: verify determinism, forbidden drops, and comma/backslash escaping.
		hdrs := map[string]string{
			"X-Good-A":       `val,with\slash`,
			"x-good-a":       `alt,val`,
			"X-Good-B":       "plain-token",
			"Connection":     "X-Good-B, Keep-Alive",
			"Host":           "evil.example",
			"Content-Length": "42",
			"User-Agent":     "ShouldDrop",
			"Referer":        "https://drop.example",
			"X-CRLF":         "bad\r\nInjected: 1",
		}
		out1 := headerFields(hdrs)
		out2 := headerFields(hdrs)
		if out1 != out2 {
			t.Fatalf("headerFields non-deterministic: %q vs %q", out1, out2)
		}
		if strings.Contains(out1, "X-Good-B") || strings.Contains(out1, "Host:") ||
			strings.Contains(out1, "Content-Length:") || strings.Contains(out1, "User-Agent:") ||
			strings.Contains(out1, "Referer:") || strings.Contains(out1, "Injected:") {
			t.Fatalf("forbidden/nominated header leaked into headerFields: %q", out1)
		}
		if !strings.Contains(out1, `val\,with\\slash`) {
			t.Fatalf("comma/backslash escaping missing in headerFields: %q", out1)
		}
	}
}

func parseFloatTestHelper(s string, dst *float64) (int, error) {
	v := 0.0
	frac := 0.0
	scale := 0.1
	inFrac := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' && !inFrac {
			inFrac = true
			continue
		}
		if c < '0' || c > '9' {
			return 0, &time.ParseError{Value: s}
		}
		if !inFrac {
			v = v*10 + float64(c-'0')
		} else {
			frac += float64(c-'0') * scale
			scale *= 0.1
		}
	}
	*dst = v + frac
	return len(s), nil
}

// TestProp_MetadataCacheLoadSeqAndSiblingPlayback verifies M3: randomized
// loadSeq transitions, dirty/unobserved bitmasks, fallback refresh cadence,
// and playlist sibling playbackState transitions.
func TestProp_MetadataCacheLoadSeqAndSiblingPlayback(t *testing.T) {
	rng := rand.New(rand.NewPCG(303, 404))
	for trial := 0; trial < 80; trial++ {
		cache := metadataCache{unobserved: uint64(rng.IntN(4))}
		now := time.Unix(1_700_000_000, 0)
		var curSeq uint64 = 1
		var lastLoadedSeq uint64
		staticCalls := 0
		trackCalls := 0
		hasStatic := false

		for step := 0; step < 30; step++ {
			if rng.IntN(4) == 0 {
				curSeq++
				hasStatic = rng.IntN(2) == 1
			}
			if rng.IntN(5) == 0 {
				cache.dirty |= uint64(1 + rng.IntN(3))
			}
			now = now.Add(time.Duration(100+rng.IntN(7000)) * time.Millisecond)

			prevStatic, prevTrack := staticCalls, trackCalls
			newLoad := curSeq != lastLoadedSeq
			w := 0
			if hasStatic {
				w = int(curSeq * 100)
			}
			snap := cache.read(curSeq, now, func() player.BackendSnapshot {
				staticCalls++
				return player.BackendSnapshot{Width: w, Height: 720}
			}, func() (string, bool) {
				trackCalls++
				return `[{"id":1,"type":"audio","codec":"aac","selected":true}]`, true
			})

			if newLoad {
				if staticCalls != prevStatic+1 || trackCalls != prevTrack+1 {
					t.Fatalf("trial %d step %d: new loadSeq=%d failed to refresh both static & tracks", trial, step, curSeq)
				}
				lastLoadedSeq = curSeq
			}
			if cache.dirty != 0 {
				t.Fatalf("trial %d step %d: dirty bits not cleared: %d", trial, step, cache.dirty)
			}
			if hasStatic && snap.Width != int(curSeq*100) && newLoad {
				t.Fatalf("trial %d step %d: stale width %d on loadSeq=%d", trial, step, snap.Width, curSeq)
			}
		}
	}

	// Exhaustive sibling-handoff states in playbackState.
	for _, awaiting := range []bool{false, true} {
		for _, hasSibling := range []bool{false, true} {
			for _, elapsed := range []time.Duration{time.Second, loadTimeout} {
				st, msg := playbackState(playbackFlags{
					IdleActive:         true,
					SawBusy:            true,
					AwaitingSibling:    awaiting,
					HasPlaylistSibling: hasSibling,
					LoadElapsed:        elapsed,
					LoadTimeout:        loadTimeout,
				})
				if awaiting || hasSibling {
					if elapsed < loadTimeout && st != "loading" {
						t.Fatalf("awaiting=%v sibling=%v elapsed=%v -> (%q,%q), want loading", awaiting, hasSibling, elapsed, st, msg)
					}
					if elapsed >= loadTimeout && st != "failed" {
						t.Fatalf("awaiting=%v sibling=%v elapsed=%v -> (%q,%q), want failed", awaiting, hasSibling, elapsed, st, msg)
					}
				} else if st != "failed" {
					t.Fatalf("idle after SawBusy without sibling -> (%q,%q), want failed", st, msg)
				}
			}
		}
	}
}
