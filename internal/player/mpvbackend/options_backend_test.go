//go:build linux || windows

package mpvbackend

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"binggantv/internal/player"
)

// TestBackendOpenWarmReuseTogglesCachePauseInitial exercises two consecutive
// Backend.Open calls (and a third back to live) on one fake libmpv handle,
// proving the actual Open path writes cache-pause-initial="yes" before a live
// loadfile and explicitly resets it to "no" before a subsequent finite VOD
// loadfile on the same reused handle.
func TestBackendOpenWarmReuseTogglesCachePauseInitial(t *testing.T) {
	type op struct {
		kind  string
		name  string
		value string
	}
	var (
		mu   sync.Mutex
		ops  []op
		live = map[string]string{}
	)
	b := &Backend{
		handle: 1,
		lib: &mpvLib{
			setPropertyString: func(_ uintptr, name, value *byte) int32 {
				k := goStringFromC(unsafe.Pointer(name))
				v := goStringFromC(unsafe.Pointer(value))
				mu.Lock()
				live[k] = v
				ops = append(ops, op{kind: "prop", name: k, value: v})
				mu.Unlock()
				return 0
			},
			command: func(_ uintptr, args **byte) int32 {
				cmd := ""
				if args != nil && *args != nil {
					cmd = goStringFromC(unsafe.Pointer(*args))
				}
				mu.Lock()
				ops = append(ops, op{kind: "cmd", name: cmd, value: live["cache-pause-initial"]})
				mu.Unlock()
				return 0
			},
			getPropertyString: func(uintptr, *byte) unsafe.Pointer { return nil },
			free:              func(unsafe.Pointer) {},
		},
	}

	steps := []struct {
		name string
		req  player.BackendOpenRequest
		want string
	}{
		{
			name: "first open live",
			req:  player.BackendOpenRequest{URL: "http://example.test/live/index.m3u8", LiveStream: true},
			want: "yes",
		},
		{
			name: "second open finite VOD on reused handle",
			req:  player.BackendOpenRequest{URL: "http://example.test/vod/movie.mp4", LiveStream: false},
			want: "no",
		},
		{
			name: "third open live on reused handle",
			req:  player.BackendOpenRequest{URL: "rtsp://example.test/live/cam1", LiveStream: true},
			want: "yes",
		},
	}

	for _, step := range steps {
		mu.Lock()
		ops = ops[:0]
		mu.Unlock()

		if err := b.Open(step.req); err != nil {
			t.Fatalf("%s: Open() error = %v", step.name, err)
		}

		mu.Lock()
		stepOps := append([]op(nil), ops...)
		mu.Unlock()

		sawPropBeforeLoad := false
		sawLoad := false
		for _, o := range stepOps {
			if o.kind == "prop" && o.name == "cache-pause-initial" {
				if sawLoad {
					t.Fatalf("%s: cache-pause-initial written after loadfile", step.name)
				}
				if o.value != step.want {
					t.Fatalf("%s: cache-pause-initial set to %q, want %q", step.name, o.value, step.want)
				}
				sawPropBeforeLoad = true
			}
			if o.kind == "cmd" && o.name == "loadfile" {
				if o.value != step.want {
					t.Fatalf("%s: live handle state at loadfile had cache-pause-initial=%q, want %q", step.name, o.value, step.want)
				}
				sawLoad = true
			}
		}
		if !sawPropBeforeLoad || !sawLoad {
			t.Fatalf("%s: expected cache-pause-initial=%q before loadfile, ops=%+v", step.name, step.want, stepOps)
		}
	}
}

func TestBackendOpenUppercaseLoopbackCanonicalizesScheme(t *testing.T) {
	var proxyBypassAdded bool
	var loadedURL string
	b := &Backend{
		handle: 1,
		lib: &mpvLib{
			setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 },
			command: func(_ uintptr, argv **byte) int32 {
				cmd := goStringFromC(unsafe.Pointer(*argv))
				if cmd == "change-list" {
					args := unsafe.Slice(argv, 4)
					if goStringFromC(unsafe.Pointer(args[1])) == "stream-lavf-o" &&
						goStringFromC(unsafe.Pointer(args[2])) == "append" &&
						goStringFromC(unsafe.Pointer(args[3])) == "http_proxy=" {
						proxyBypassAdded = true
					}
				}
				return 0
			},
			getPropertyString: func(uintptr, *byte) unsafe.Pointer { return nil },
			free:              func(unsafe.Pointer) {},
		},
		loadFileWithEntryID: func(_ uintptr, url string) (int64, int32) {
			loadedURL = url
			return 1, 0
		},
	}

	if err := b.Open(player.BackendOpenRequest{URL: "HTTP://127.0.0.1:1234/Live?Token=AbC"}); err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if !proxyBypassAdded {
		t.Fatal("uppercase HTTP://127.0.0.1 URL did not trigger loopback http_proxy bypass")
	}
	if want := "http://127.0.0.1:1234/Live?Token=AbC"; loadedURL != want {
		t.Fatalf("loadfile URL = %q, want %q", loadedURL, want)
	}
}

func TestBackendSWHDRTonemapProbeAndFallback(t *testing.T) {
	newHDRBackend := func(lowMemory bool, syncRejectTonemap bool, asyncRejectTonemap bool) (*Backend, *[]string, map[string]string, *time.Time) {
		now := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
		props := map[string]string{
			"idle-active":              "no",
			"pause":                    "no",
			"core-idle":                "no",
			"playlist-playing-pos":     "0",
			"time-pos":                 "0.0",
			"video-out-params/dw":      "1920",
			"video-out-params/dh":      "1080",
			"video-out-params/gamma":   "pq",
			"video-params/gamma":       "pq",
			"video-params/primaries":   "bt.2020",
			"video-params/pixelformat": "yuv420p10",
			"video-codec":              "hevc (Main 10)",
		}
		var vfWrites []string
		b := &Backend{
			handle:        1,
			loadSubmitted: true,
			sawBusy:       true,
			loadSeq:       1,
			lastReq:       player.BackendOpenRequest{LowMemoryProfile: lowMemory, QualityEnhance: !lowMemory},
			renderWake:    make(chan struct{}, 4),
			pollWake:      make(chan struct{}, 4),
			nowFunc:       func() time.Time { return now },
		}
		b.lib = &mpvLib{
			getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
				v, ok := props[goStringFromC(unsafe.Pointer(name))]
				if !ok {
					return nil
				}
				buf := cString(v)
				return unsafe.Pointer(&buf[0])
			},
			free: func(unsafe.Pointer) {},
			setPropertyString: func(_ uintptr, name, value *byte) int32 {
				k := goStringFromC(unsafe.Pointer(name))
				v := goStringFromC(unsafe.Pointer(value))
				if k == "vf" {
					vfWrites = append(vfWrites, v)
					if strings.Contains(v, "zscale=") {
						if syncRejectTonemap {
							return -1
						}
						if !asyncRejectTonemap {
							props["video-out-params/gamma"] = "bt.1886"
						}
					}
				}
				return 0
			},
		}
		return b, &vfWrites, props, &now
	}

	t.Run("supported HDR10 applies preserves and reverts on SDR", func(t *testing.T) {
		if !strings.HasPrefix(swHDRTonemapFilter, "lavfi=[") || !strings.HasSuffix(swHDRTonemapFilter, "]") {
			t.Fatalf("swHDRTonemapFilter must wrap FFmpeg graph in lavfi=[...], got %q", swHDRTonemapFilter)
		}
		b, vfWrites, props, now := newHDRBackend(false, false, false)
		b.pollStats()
		if len(*vfWrites) != 1 || !strings.Contains((*vfWrites)[0], swHDRTonemapFilter) {
			t.Fatalf("expected single tonemap vf write, got %q", *vfWrites)
		}
		if !b.rotation.swTonemap || b.swTonemapUnsupported {
			t.Fatalf("expected active tonemap immediately after probe, swTonemap=%v unsupported=%v", b.rotation.swTonemap, b.swTonemapUnsupported)
		}
		// Second poll sees SDR output gamma and must not re-apply vf.
		*now = now.Add(250 * time.Millisecond)
		props["time-pos"] = "0.25"
		b.pollStats()
		if len(*vfWrites) != 1 {
			t.Fatalf("second poll rewrote vf unexpectedly: %q", *vfWrites)
		}
		if !b.rotation.swTonemap || b.swTonemapUnsupported {
			t.Fatalf("expected active tonemap after SDR output gamma, swTonemap=%v unsupported=%v", b.rotation.swTonemap, b.swTonemapUnsupported)
		}
		// Subsequent user filter control must preserve tonemap.
		b.SetVideoColor(player.VideoColor{Brightness: 10})
		if len(*vfWrites) != 2 || !strings.Contains((*vfWrites)[1], swHDRTonemapFilter) {
			t.Fatalf("SetVideoColor lost tonemap filter: %q", *vfWrites)
		}
		// Mid-stream HDR -> SDR switch (signaled via observed video-params change)
		// must drop the tonemap filter cleanly.
		props["video-params/gamma"] = "bt.1886"
		props["video-params/primaries"] = "bt.709"
		props["video-params/pixelformat"] = "yuv420p"
		props["video-out-params/gamma"] = "bt.1886"
		b.metadata.dirty |= staticMetadata
		*now = now.Add(250 * time.Millisecond)
		props["time-pos"] = "0.50"
		b.pollStats()
		if len(*vfWrites) != 3 || strings.Contains((*vfWrites)[2], swHDRTonemapFilter) {
			t.Fatalf("HDR -> SDR switch failed to clear tonemap filter: %q", *vfWrites)
		}
	})

	t.Run("working graph with slow filter startup survives rapid event polls", func(t *testing.T) {
		b, vfWrites, props, now := newHDRBackend(false, false, true)
		// Poll 1 probes tonemap; output stays PQ while buffered pre-filter frames drain.
		b.pollStats()
		if len(*vfWrites) != 1 || !strings.Contains((*vfWrites)[0], swHDRTonemapFilter) {
			t.Fatalf("expected initial tonemap probe write, got %q", *vfWrites)
		}
		// 10 rapid event-driven polls within 400ms with pos advancing < 0.5s.
		for i := 1; i <= 10; i++ {
			*now = now.Add(40 * time.Millisecond)
			props["time-pos"] = strconv.FormatFloat(float64(i)*0.04, 'f', 2, 64)
			b.pollStats()
			if b.swTonemapUnsupported || !b.rotation.swTonemap || len(*vfWrites) != 1 {
				t.Fatalf("rapid poll %d falsely tripped unsupported: unsupported=%v swTonemap=%v writes=%q", i, b.swTonemapUnsupported, b.rotation.swTonemap, *vfWrites)
			}
		}
		// Filtered SDR frame arrives.
		*now = now.Add(50 * time.Millisecond)
		props["time-pos"] = "0.45"
		props["video-out-params/gamma"] = "bt.1886"
		b.pollStats()
		if b.swTonemapUnsupported || !b.rotation.swTonemap || len(*vfWrites) != 1 {
			t.Fatalf("expected working tonemap to remain active, unsupported=%v swTonemap=%v writes=%q", b.swTonemapUnsupported, b.rotation.swTonemap, *vfWrites)
		}
	})

	t.Run("HDR10 to SDR to HLG working transition toggles cleanly", func(t *testing.T) {
		b, vfWrites, props, now := newHDRBackend(false, false, false)
		// Phase 1: HDR10 -> swTonemap ON.
		b.pollStats()
		if !b.rotation.swTonemap || b.swTonemapUnsupported || len(*vfWrites) != 1 || !strings.Contains((*vfWrites)[0], swHDRTonemapFilter) {
			t.Fatalf("HDR10 phase failed: swTonemap=%v unsupported=%v writes=%q", b.rotation.swTonemap, b.swTonemapUnsupported, *vfWrites)
		}
		*now = now.Add(250 * time.Millisecond)
		props["time-pos"] = "0.25"
		b.pollStats()

		// Phase 2: SDR -> swTonemap OFF.
		props["video-params/gamma"] = "bt.1886"
		props["video-params/primaries"] = "bt.709"
		props["video-params/pixelformat"] = "yuv420p"
		props["video-out-params/gamma"] = "bt.1886"
		b.metadata.dirty |= staticMetadata
		*now = now.Add(250 * time.Millisecond)
		props["time-pos"] = "4.00"
		b.pollStats()
		if b.rotation.swTonemap || len(*vfWrites) != 2 || strings.Contains((*vfWrites)[1], swHDRTonemapFilter) {
			t.Fatalf("SDR phase failed: swTonemap=%v writes=%q", b.rotation.swTonemap, *vfWrites)
		}

		// Phase 3: HLG -> swTonemap ON again and stays active.
		props["video-params/gamma"] = "hlg"
		props["video-params/primaries"] = "bt.2020"
		props["video-params/pixelformat"] = "yuv420p10"
		b.metadata.dirty |= staticMetadata
		*now = now.Add(250 * time.Millisecond)
		props["time-pos"] = "8.00"
		b.pollStats()
		if !b.rotation.swTonemap || b.swTonemapUnsupported || len(*vfWrites) != 3 || !strings.Contains((*vfWrites)[2], swHDRTonemapFilter) {
			t.Fatalf("HLG phase failed: swTonemap=%v unsupported=%v writes=%q", b.rotation.swTonemap, b.swTonemapUnsupported, *vfWrites)
		}
		*now = now.Add(250 * time.Millisecond)
		props["time-pos"] = "8.25"
		b.pollStats()
		if !b.rotation.swTonemap || b.swTonemapUnsupported || len(*vfWrites) != 3 {
			t.Fatalf("HLG phase did not stay active: swTonemap=%v unsupported=%v writes=%q", b.rotation.swTonemap, b.swTonemapUnsupported, *vfWrites)
		}
	})

	t.Run("SDR to HLG broken graph reverts after draining SDR frames", func(t *testing.T) {
		b, vfWrites, props, now := newHDRBackend(false, false, true)
		// Start in SDR.
		props["video-params/gamma"] = "bt.1886"
		props["video-params/primaries"] = "bt.709"
		props["video-params/pixelformat"] = "yuv420p"
		props["video-out-params/gamma"] = "bt.1886"
		b.pollStats()
		if b.rotation.swTonemap || len(*vfWrites) != 0 {
			t.Fatalf("SDR start unexpectedly probed tonemap: swTonemap=%v writes=%q", b.rotation.swTonemap, *vfWrites)
		}

		// Transition to HLG while old SDR frame is still on output.
		props["video-params/gamma"] = "hlg"
		props["video-params/primaries"] = "bt.2020"
		props["video-params/pixelformat"] = "yuv420p10"
		b.metadata.dirty |= staticMetadata
		*now = now.Add(250 * time.Millisecond)
		props["time-pos"] = "4.00"
		b.pollStats()
		if !b.rotation.swTonemap || len(*vfWrites) != 1 || !strings.Contains((*vfWrites)[0], swHDRTonemapFilter) {
			t.Fatalf("HLG transition did not probe tonemap: swTonemap=%v writes=%q", b.rotation.swTonemap, *vfWrites)
		}

		// 3 polls while old SDR frame is still draining: must NOT permanently disable monitoring.
		for i := 1; i <= 3; i++ {
			*now = now.Add(50 * time.Millisecond)
			props["time-pos"] = strconv.FormatFloat(4.0+float64(i)*0.05, 'f', 2, 64)
			b.pollStats()
			if b.swTonemapUnsupported || !b.rotation.swTonemap || len(*vfWrites) != 1 {
				t.Fatalf("draining SDR poll %d unexpectedly reverted: unsupported=%v swTonemap=%v writes=%q", i, b.swTonemapUnsupported, b.rotation.swTonemap, *vfWrites)
			}
		}

		// Broken lavfi graph now outputs raw HLG continuously past grace window.
		props["video-out-params/gamma"] = "hlg"
		for i := 0; i < 3; i++ {
			*now = now.Add(250 * time.Millisecond)
			props["time-pos"] = strconv.FormatFloat(4.40+float64(i)*0.25, 'f', 2, 64)
			b.pollStats()
			if b.swTonemapUnsupported {
				t.Fatalf("raw HLG poll %d tripped before grace window", i+1)
			}
		}
		// 4th raw HLG poll: elapsed=750ms (>=600ms) and posAdvanced=0.75s (>=0.75s) -> revert.
		*now = now.Add(250 * time.Millisecond)
		props["time-pos"] = "5.15"
		b.pollStats()
		if !b.swTonemapUnsupported || b.rotation.swTonemap {
			t.Fatalf("expected broken HLG graph to revert, unsupported=%v swTonemap=%v", b.swTonemapUnsupported, b.rotation.swTonemap)
		}
		if len(*vfWrites) != 2 || (*vfWrites)[1] != qualityEnhanceFilter {
			t.Fatalf("expected vf revert to %q, got %q", qualityEnhanceFilter, *vfWrites)
		}
	})

	t.Run("unsupported libmpv reverts cleanly and remembers", func(t *testing.T) {
		b, vfWrites, _, _ := newHDRBackend(false, true, false)
		b.pollStats()
		if !b.swTonemapUnsupported || b.rotation.swTonemap {
			t.Fatalf("expected swTonemapUnsupported=true and swTonemap=false after rejected zscale probe, got unsupported=%v swTonemap=%v", b.swTonemapUnsupported, b.rotation.swTonemap)
		}
		if len(*vfWrites) != 2 || !strings.Contains((*vfWrites)[0], swHDRTonemapFilter) || (*vfWrites)[1] != qualityEnhanceFilter {
			t.Fatalf("expected probe then clean fallback to %q, got %q", qualityEnhanceFilter, *vfWrites)
		}
		if b.propFailures["vf"] {
			t.Fatal("rejected tonemap probe must not record propFailure log spam")
		}
		// Further polls must never retry zscale.
		b.pollStats()
		if len(*vfWrites) != 2 {
			t.Fatalf("subsequent poll retried tonemap after failure: %q", *vfWrites)
		}
	})

	t.Run("async lavfi rejection reverts when output stays PQ past grace window", func(t *testing.T) {
		b, vfWrites, props, now := newHDRBackend(false, false, true)
		// Poll 1: probes tonemap; setPropertyString returns 0 while output stays PQ.
		b.pollStats()
		if len(*vfWrites) != 1 || !strings.Contains((*vfWrites)[0], swHDRTonemapFilter) {
			t.Fatalf("expected initial tonemap probe write, got %q", *vfWrites)
		}
		if !b.rotation.swTonemap || b.swTonemapUnsupported {
			t.Fatalf("expected active tonemap after rc=0 probe, swTonemap=%v unsupported=%v", b.rotation.swTonemap, b.swTonemapUnsupported)
		}
		// Polls within grace window wait for filter startup/flush.
		for i := 1; i <= 3; i++ {
			*now = now.Add(250 * time.Millisecond)
			props["time-pos"] = strconv.FormatFloat(float64(i)*0.25, 'f', 2, 64)
			b.pollStats()
			if len(*vfWrites) != 1 || b.swTonemapUnsupported {
				t.Fatalf("poll %d within grace window should not revert, writes=%q unsupported=%v", i, *vfWrites, b.swTonemapUnsupported)
			}
		}
		// Poll 5: elapsed=750ms (>=600ms) and posAdvanced=0.75s (>=0.75s) -> async fallback.
		*now = now.Add(250 * time.Millisecond)
		props["time-pos"] = "1.00"
		b.pollStats()
		if !b.swTonemapUnsupported || b.rotation.swTonemap {
			t.Fatalf("expected async fallback to disable tonemap, unsupported=%v swTonemap=%v", b.swTonemapUnsupported, b.rotation.swTonemap)
		}
		if len(*vfWrites) != 2 || (*vfWrites)[1] != qualityEnhanceFilter {
			t.Fatalf("expected vf revert to %q, got %q", qualityEnhanceFilter, *vfWrites)
		}
		// Subsequent poll never retries zscale after async rejection.
		*now = now.Add(250 * time.Millisecond)
		props["time-pos"] = "1.25"
		b.pollStats()
		if len(*vfWrites) != 2 {
			t.Fatalf("subsequent poll retried tonemap after async rejection: %q", *vfWrites)
		}
	})

	t.Run("low memory profile never probes tonemap", func(t *testing.T) {
		b, vfWrites, _, _ := newHDRBackend(true, false, false)
		b.pollStats()
		if len(*vfWrites) != 0 {
			t.Fatalf("LowMemoryProfile wrote vf=%q on HDR stream", *vfWrites)
		}
	})
}

func TestBackendSWHDRTonemapInFlightResetDiscardsStaleSample(t *testing.T) {
	cases := []struct {
		name string
		run  func(b *Backend)
	}{
		{name: "Seek", run: func(b *Backend) { b.Seek(10.0) }},
		{name: "PausePlay", run: func(b *Backend) { b.Pause(); b.Play() }},
		{name: "SetQualityEnhance", run: func(b *Backend) { b.SetQualityEnhance(false) }},
		{name: "SetVideoTransform", run: func(b *Backend) { b.SetVideoTransform(player.VideoTransform{RotateDeg: 90}) }},
		{name: "SetVideoColor", run: func(b *Backend) { b.SetVideoColor(player.VideoColor{Brightness: 10}) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stateMu sync.Mutex
			now := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
			props := map[string]string{
				"idle-active":              "no",
				"pause":                    "no",
				"core-idle":                "no",
				"seeking":                  "no",
				"playlist-playing-pos":     "0",
				"time-pos":                 "0.0",
				"video-out-params/dw":      "1920",
				"video-out-params/dh":      "1080",
				"video-out-params/gamma":   "hlg",
				"video-params/gamma":       "hlg",
				"video-params/primaries":   "bt.2020",
				"video-params/pixelformat": "yuv420p10",
				"video-codec":              "hevc (Main 10)",
			}
			var barrierArmed bool
			enteredCh := make(chan struct{})
			releaseCh := make(chan struct{})

			b := &Backend{
				handle:        1,
				loadSubmitted: true,
				sawBusy:       true,
				loadSeq:       1,
				lastReq:       player.BackendOpenRequest{QualityEnhance: true},
				renderWake:    make(chan struct{}, 4),
				pollWake:      make(chan struct{}, 4),
				nowFunc: func() time.Time {
					stateMu.Lock()
					defer stateMu.Unlock()
					return now
				},
			}
			b.lib = &mpvLib{
				getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
					k := goStringFromC(unsafe.Pointer(name))
					stateMu.Lock()
					v, ok := props[k]
					shouldBlock := barrierArmed && k == "video-out-params/gamma"
					if shouldBlock {
						barrierArmed = false
					}
					stateMu.Unlock()
					if shouldBlock {
						close(enteredCh)
						<-releaseCh
					}
					if !ok {
						return nil
					}
					buf := cString(v)
					return unsafe.Pointer(&buf[0])
				},
				free: func(unsafe.Pointer) {},
				setPropertyString: func(_ uintptr, name, value *byte) int32 {
					k := goStringFromC(unsafe.Pointer(name))
					v := goStringFromC(unsafe.Pointer(value))
					stateMu.Lock()
					if k == "pause" {
						props["pause"] = v
					}
					stateMu.Unlock()
					return 0
				},
				command: func(_ uintptr, _ **byte) int32 {
					return 0
				},
			}

			// Poll 1: enable SW tonemap on HLG stream.
			b.pollStats()
			if !b.rotation.swTonemap || b.swTonemapUnsupported {
				t.Fatalf("expected active tonemap after probe, swTonemap=%v unsupported=%v", b.rotation.swTonemap, b.swTonemapUnsupported)
			}

			// Arm barrier so an in-flight pollStats reads stale pre-command "hlg"
			// before the control command resets swTonemapMon.
			stateMu.Lock()
			barrierArmed = true
			stateMu.Unlock()

			doneCh := make(chan struct{})
			go func() {
				defer close(doneCh)
				b.pollStats()
			}()

			<-enteredCh
			tc.run(b)
			close(releaseCh)
			<-doneCh

			b.mu.Lock()
			pollsAfterStale := b.swTonemapMon.rawHDRPolls
			sinceAfterStale := b.swTonemapMon.rawHDRSince
			unsupported := b.swTonemapUnsupported
			swActive := b.rotation.swTonemap
			b.mu.Unlock()
			if pollsAfterStale != 0 || !sinceAfterStale.IsZero() {
				t.Fatalf("stale in-flight HLG sample was not discarded: rawHDRPolls=%d rawHDRSince=%v", pollsAfterStale, sinceAfterStale)
			}
			if unsupported || !swActive {
				t.Fatalf("unexpected fallback after stale sample: unsupported=%v swTonemap=%v", unsupported, swActive)
			}

			// Single fresh HLG sample at 650ms (+1.0s pos) must NOT latch unsupported.
			stateMu.Lock()
			now = now.Add(650 * time.Millisecond)
			props["time-pos"] = "1.00"
			stateMu.Unlock()
			b.pollStats()

			b.mu.Lock()
			unsupported = b.swTonemapUnsupported
			swActive = b.rotation.swTonemap
			pollsAfterFresh := b.swTonemapMon.rawHDRPolls
			b.mu.Unlock()
			if unsupported || !swActive || pollsAfterFresh != 1 {
				t.Fatalf("first fresh HLG sample at 650ms tripped or miscounted: unsupported=%v swTonemap=%v polls=%d", unsupported, swActive, pollsAfterFresh)
			}

			// Filtered SDR output arrives at 700ms -> keeps tone mapping active.
			stateMu.Lock()
			now = now.Add(50 * time.Millisecond)
			props["time-pos"] = "1.05"
			props["video-out-params/gamma"] = "bt.1886"
			stateMu.Unlock()
			b.pollStats()

			b.mu.Lock()
			unsupported = b.swTonemapUnsupported
			swActive = b.rotation.swTonemap
			pollsAfterSDR := b.swTonemapMon.rawHDRPolls
			b.mu.Unlock()
			if unsupported || !swActive || pollsAfterSDR != 0 {
				t.Fatalf("expected tonemap to remain active after SDR at 700ms: unsupported=%v swTonemap=%v polls=%d", unsupported, swActive, pollsAfterSDR)
			}
		})
	}
}

func TestBackendSWHDRTonemapSeekingAndCoreIdlePreserveGrace(t *testing.T) {
	now := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	props := map[string]string{
		"idle-active":              "no",
		"pause":                    "no",
		"core-idle":                "no",
		"seeking":                  "no",
		"playlist-playing-pos":     "0",
		"time-pos":                 "0.0",
		"video-out-params/dw":      "1920",
		"video-out-params/dh":      "1080",
		"video-out-params/gamma":   "hlg",
		"video-params/gamma":       "hlg",
		"video-params/primaries":   "bt.2020",
		"video-params/pixelformat": "yuv420p10",
		"video-codec":              "hevc (Main 10)",
	}
	var vfWrites []string
	b := &Backend{
		handle:        1,
		loadSubmitted: true,
		sawBusy:       true,
		loadSeq:       1,
		lastReq:       player.BackendOpenRequest{QualityEnhance: true},
		renderWake:    make(chan struct{}, 4),
		pollWake:      make(chan struct{}, 4),
		nowFunc:       func() time.Time { return now },
	}
	b.lib = &mpvLib{
		getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
			v, ok := props[goStringFromC(unsafe.Pointer(name))]
			if !ok {
				return nil
			}
			buf := cString(v)
			return unsafe.Pointer(&buf[0])
		},
		free: func(unsafe.Pointer) {},
		setPropertyString: func(_ uintptr, name, value *byte) int32 {
			if goStringFromC(unsafe.Pointer(name)) == "vf" {
				vfWrites = append(vfWrites, goStringFromC(unsafe.Pointer(value)))
			}
			return 0
		},
	}

	// Poll 1: enable SW tonemap on HLG stream (everStarted becomes true).
	b.pollStats()
	if !b.rotation.swTonemap || b.swTonemapUnsupported || len(vfWrites) != 1 {
		t.Fatalf("expected active tonemap after probe, swTonemap=%v unsupported=%v writes=%q", b.rotation.swTonemap, b.swTonemapUnsupported, vfWrites)
	}

	// Active seek + core-idle with fixed time-pos=0 and raw "hlg" across >2.0s
	// must NOT exhaust the wall-clock grace timer.
	props["seeking"] = "yes"
	props["core-idle"] = "yes"
	for i := 1; i <= 10; i++ {
		now = now.Add(250 * time.Millisecond)
		b.pollStats()
		if b.swTonemapUnsupported || !b.rotation.swTonemap || len(vfWrites) != 1 {
			t.Fatalf("seeking/core-idle poll %d (%dms) falsely tripped fallback: unsupported=%v swTonemap=%v writes=%q",
				i, i*250, b.swTonemapUnsupported, b.rotation.swTonemap, vfWrites)
		}
		if b.swTonemapMon.rawHDRPolls != 0 || !b.swTonemapMon.rawHDRSince.IsZero() {
			t.Fatalf("seeking/core-idle poll %d did not keep monitor reset: polls=%d since=%v",
				i, b.swTonemapMon.rawHDRPolls, b.swTonemapMon.rawHDRSince)
		}
	}

	// Clear seeking and core-idle while raw "hlg" persists: fallback must trigger
	// cleanly after the grace window.
	props["seeking"] = "no"
	props["core-idle"] = "no"
	for i := 0; i < 3; i++ {
		now = now.Add(250 * time.Millisecond)
		props["time-pos"] = strconv.FormatFloat(float64(i)*0.25, 'f', 2, 64)
		b.pollStats()
		if b.swTonemapUnsupported {
			t.Fatalf("post-seek raw HLG poll %d tripped before grace window", i+1)
		}
	}
	// 4th active poll: elapsed=750ms (>=600ms) and posAdvanced=0.75s (>=0.75s) -> revert.
	now = now.Add(250 * time.Millisecond)
	props["time-pos"] = "0.75"
	b.pollStats()
	if !b.swTonemapUnsupported || b.rotation.swTonemap {
		t.Fatalf("expected fallback after active playback grace window, unsupported=%v swTonemap=%v", b.swTonemapUnsupported, b.rotation.swTonemap)
	}
	if len(vfWrites) != 2 || vfWrites[1] != qualityEnhanceFilter {
		t.Fatalf("expected vf revert to %q, got %q", qualityEnhanceFilter, vfWrites)
	}
}
