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
