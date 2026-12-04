//go:build linux || windows

package mpvbackend

import (
	"sync"
	"testing"
	"unsafe"

	"binggantv/internal/player"
)

func TestBackendRotationMetadataTakeoverComposeAndReset(t *testing.T) {
	props := map[string]string{
		"idle-active":             "no",
		"pause":                   "no",
		"core-idle":               "no",
		"playlist-playing-pos":    "0",
		"video-dec-params/rotate": "90",
		"video-params/dw":         "1920",
		"video-params/dh":         "1080",
		"video-params/w":          "1920",
		"video-params/h":          "1080",
		"video-params/rotate":     "90",
		"video-out-params/dw":     "1920",
		"video-out-params/dh":     "1080",
		"video-out-params/w":      "1920",
		"video-out-params/h":      "1080",
		"video-out-params/rotate": "90",
		"width":                   "1920",
		"height":                  "1080",
	}
	setProps := make(map[string]string)

	b := &Backend{
		handle:        1,
		loadSubmitted: true,
		sawBusy:       true,
		loadSeq:       1,
		renderWake:    make(chan struct{}, 4),
		pollWake:      make(chan struct{}, 4),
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
			setProps[k] = v
			if k == "video-rotate" && v == "no" {
				props["video-params/rotate"] = "0"
				props["video-out-params/rotate"] = "0"
			}
			if k == "vf" {
				switch v {
				case "transpose=dir=clock", "transpose=dir=cclock":
					props["video-out-params/dw"] = "1080"
					props["video-out-params/dh"] = "1920"
					props["video-out-params/w"] = "1080"
					props["video-out-params/h"] = "1920"
				default:
					props["video-out-params/dw"] = "1920"
					props["video-out-params/dh"] = "1080"
					props["video-out-params/w"] = "1920"
					props["video-out-params/h"] = "1080"
				}
			}
			return 0
		},
	}

	// Initial poll on a 1920x1080 video with 90° container metadata where libmpv
	// left video-out-params/rotate=90 unapplied: display size is immediately portrait
	// 1080x1920, and the backend moves rotation into vf with video-rotate=no.
	b.pollStats()
	snap := b.Snapshot()
	if snap.Width != 1080 || snap.Height != 1920 {
		t.Fatalf("initial snapshot dimensions = (%d,%d), want (1080,1920)", snap.Width, snap.Height)
	}
	if setProps["video-rotate"] != "no" || setProps["vf"] != "transpose=dir=clock" {
		t.Fatalf("after takeover: video-rotate=%q vf=%q, want no and transpose=dir=clock", setProps["video-rotate"], setProps["vf"])
	}

	// Manual +90° composes with container 90° -> 180° landscape.
	b.SetVideoTransform(player.VideoTransform{RotateDeg: 90, Zoom: 1})
	if setProps["vf"] != "hflip,vflip" {
		t.Fatalf("manual +90° vf = %q, want hflip,vflip", setProps["vf"])
	}
	b.pollStats()
	if snap := b.Snapshot(); snap.Width != 1920 || snap.Height != 1080 {
		t.Fatalf("after manual +90° dimensions = (%d,%d), want (1920,1080)", snap.Width, snap.Height)
	}

	// Manual +180° composes with container 90° -> 270° portrait.
	b.SetVideoTransform(player.VideoTransform{RotateDeg: 180, Zoom: 1})
	if setProps["vf"] != "transpose=dir=cclock" {
		t.Fatalf("manual +180° vf = %q, want transpose=dir=cclock", setProps["vf"])
	}
	b.pollStats()
	if snap := b.Snapshot(); snap.Width != 1080 || snap.Height != 1920 {
		t.Fatalf("after manual +180° dimensions = (%d,%d), want (1080,1920)", snap.Width, snap.Height)
	}

	// Manual +270° composes with container 90° -> 0° landscape.
	b.SetVideoTransform(player.VideoTransform{RotateDeg: 270, Zoom: 1})
	if setProps["vf"] != "" {
		t.Fatalf("manual +270° vf = %q, want empty", setProps["vf"])
	}
	b.pollStats()
	if snap := b.Snapshot(); snap.Width != 1920 || snap.Height != 1080 {
		t.Fatalf("after manual +270° dimensions = (%d,%d), want (1920,1080)", snap.Width, snap.Height)
	}

	// Resetting manual rotation to 0° returns to upright portrait 1080x1920.
	b.SetVideoTransform(player.VideoTransform{RotateDeg: 0, Zoom: 1})
	if setProps["vf"] != "transpose=dir=clock" {
		t.Fatalf("reset manual 0° vf = %q, want transpose=dir=clock", setProps["vf"])
	}
	b.pollStats()
	if snap := b.Snapshot(); snap.Width != 1080 || snap.Height != 1920 {
		t.Fatalf("after reset 0° dimensions = (%d,%d), want (1080,1920)", snap.Width, snap.Height)
	}
}

func TestBackendConcurrentSetVideoTransformDuringRotationTakeover(t *testing.T) {
	t.Run("user_transform_interleaved_during_pollStats_takeover", func(t *testing.T) {
		var mu sync.Mutex
		props := map[string]string{
			"idle-active":             "no",
			"pause":                   "no",
			"core-idle":               "no",
			"playlist-playing-pos":    "0",
			"video-dec-params/rotate": "90",
			"video-params/dw":         "1920",
			"video-params/dh":         "1080",
			"video-params/w":          "1920",
			"video-params/h":          "1080",
			"video-params/rotate":     "90",
			"video-out-params/dw":     "1920",
			"video-out-params/dh":     "1080",
			"video-out-params/w":      "1920",
			"video-out-params/h":      "1080",
			"video-out-params/rotate": "90",
			"width":                   "1920",
			"height":                  "1080",
		}
		setProps := make(map[string]string)

		pollReadDec := make(chan struct{})
		transformDone := make(chan struct{})
		var triggerOnce sync.Once

		b := &Backend{
			handle:        1,
			loadSubmitted: true,
			sawBusy:       true,
			loadSeq:       1,
			renderWake:    make(chan struct{}, 4),
			pollWake:      make(chan struct{}, 4),
		}
		b.lib = &mpvLib{
			getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
				k := goStringFromC(unsafe.Pointer(name))
				mu.Lock()
				v, ok := props[k]
				mu.Unlock()
				if k == "video-dec-params/rotate" {
					triggerOnce.Do(func() {
						close(pollReadDec)
						<-transformDone
					})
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
				mu.Lock()
				setProps[k] = v
				if k == "video-rotate" && v == "no" {
					props["video-params/rotate"] = "0"
					props["video-out-params/rotate"] = "0"
				}
				mu.Unlock()
				return 0
			},
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-pollReadDec
			b.SetVideoTransform(player.VideoTransform{RotateDeg: 90, Zoom: 1})
			close(transformDone)
		}()

		b.pollStats()
		wg.Wait()

		mu.Lock()
		gotRotate := setProps["video-rotate"]
		gotVF := setProps["vf"]
		mu.Unlock()
		if gotRotate != "no" || gotVF != "hflip,vflip" {
			t.Fatalf("after concurrent takeover: video-rotate=%q vf=%q, want no and hflip,vflip", gotRotate, gotVF)
		}
	})

	t.Run("missing_video_out_params_during_reconfig_uses_composed_orientation", func(t *testing.T) {
		props := map[string]string{
			"idle-active":             "no",
			"pause":                   "no",
			"core-idle":               "no",
			"playlist-playing-pos":    "0",
			"video-dec-params/rotate": "90",
			"video-params/dw":         "1920",
			"video-params/dh":         "1080",
			"video-params/w":          "1920",
			"video-params/h":          "1080",
			"video-params/rotate":     "0",
			"width":                   "1920",
			"height":                  "1080",
		}

		b := &Backend{
			handle:        1,
			loadSubmitted: true,
			sawBusy:       true,
			loadSeq:       1,
			renderWake:    make(chan struct{}, 4),
			pollWake:      make(chan struct{}, 4),
		}
		b.rotation = rotationState{sourceRotate: 90, filterOwnsSourceRotate: true, vfGen: 1}
		b.lib = &mpvLib{
			getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
				v, ok := props[goStringFromC(unsafe.Pointer(name))]
				if !ok {
					return nil
				}
				buf := cString(v)
				return unsafe.Pointer(&buf[0])
			},
			free:              func(unsafe.Pointer) {},
			setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 },
		}

		// 90° container + 90° manual = 180° -> landscape 1920x1080 even without video-out-params.
		b.SetVideoTransform(player.VideoTransform{RotateDeg: 90, Zoom: 1})
		b.pollStats()
		if snap := b.Snapshot(); snap.Width != 1920 || snap.Height != 1080 {
			t.Fatalf("90° container + 90° manual without video-out-params = (%d,%d), want (1920,1080)", snap.Width, snap.Height)
		}

		// 90° container + 0° manual = 90° -> portrait 1080x1920 even without video-out-params.
		b.SetVideoTransform(player.VideoTransform{RotateDeg: 0, Zoom: 1})
		b.pollStats()
		if snap := b.Snapshot(); snap.Width != 1080 || snap.Height != 1920 {
			t.Fatalf("90° container + 0° manual without video-out-params = (%d,%d), want (1080,1920)", snap.Width, snap.Height)
		}
	})

	t.Run("stale_sample_during_0_90_0_preserves_landscape_dimensions_without_waking_render", func(t *testing.T) {
		props := map[string]string{
			"idle-active":             "no",
			"pause":                   "no",
			"core-idle":               "no",
			"playlist-playing-pos":    "0",
			"video-dec-params/rotate": "0",
			"video-params/dw":         "1920",
			"video-params/dh":         "1080",
			"video-params/w":          "1920",
			"video-params/h":          "1080",
			"video-params/rotate":     "0",
			"width":                   "1920",
			"height":                  "1080",
		}

		pollSampled90 := make(chan struct{})
		returnedTo0 := make(chan struct{})
		var triggerOnce sync.Once

		b := &Backend{
			handle:        1,
			loadSubmitted: true,
			sawBusy:       true,
			loadSeq:       1,
			snapshot:      player.BackendSnapshot{State: "playing", Width: 1920, Height: 1080},
			renderWake:    make(chan struct{}, 4),
			pollWake:      make(chan struct{}, 4),
		}
		b.lib = &mpvLib{
			getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
				k := goStringFromC(unsafe.Pointer(name))
				if k == "video-params/dw" {
					triggerOnce.Do(func() {
						close(pollSampled90)
						<-returnedTo0
					})
				}
				v, ok := props[k]
				if !ok {
					return nil
				}
				buf := cString(v)
				return unsafe.Pointer(&buf[0])
			},
			free:              func(unsafe.Pointer) {},
			setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 },
		}

		// User starts at 0° (published 1920x1080), rotates to 90°.
		b.SetVideoTransform(player.VideoTransform{RotateDeg: 90, Zoom: 1})

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-pollSampled90
			// While pollStats holds the intermediate 90° request with missing
			// video-out-params, user quickly rotates back to 0°.
			b.SetVideoTransform(player.VideoTransform{RotateDeg: 0, Zoom: 1})
			// Drain signals from SetVideoTransform so we only observe what the
			// stale poll itself emits.
			for len(b.renderWake) > 0 {
				<-b.renderWake
			}
			for len(b.pollWake) > 0 {
				<-b.pollWake
			}
			b.mu.Lock()
			b.forceRender = false
			b.mu.Unlock()
			close(returnedTo0)
		}()

		b.pollStats()
		wg.Wait()

		if snap := b.Snapshot(); snap.Width != 1920 || snap.Height != 1080 {
			t.Fatalf("stale 0->90->0 poll published (%d,%d), want preserved landscape (1920,1080)", snap.Width, snap.Height)
		}
		select {
		case <-b.renderWake:
			t.Fatal("stale poll unexpectedly woke render loop")
		default:
		}
		b.mu.Lock()
		forceRender := b.forceRender
		b.mu.Unlock()
		if forceRender {
			t.Fatal("stale poll unexpectedly set forceRender")
		}
		select {
		case <-b.pollWake:
		default:
			t.Fatal("stale poll did not schedule a follow-up poll")
		}

		// Follow-up clean poll converges cleanly on landscape 1920x1080.
		b.pollStats()
		if snap := b.Snapshot(); snap.Width != 1920 || snap.Height != 1080 {
			t.Fatalf("follow-up clean poll dimensions = (%d,%d), want (1920,1080)", snap.Width, snap.Height)
		}
	})

	t.Run("stale_sample_before_first_published_size_keeps_zero_without_waking_render", func(t *testing.T) {
		props := map[string]string{
			"idle-active":             "no",
			"pause":                   "no",
			"core-idle":               "no",
			"playlist-playing-pos":    "0",
			"video-dec-params/rotate": "0",
			"video-params/dw":         "1920",
			"video-params/dh":         "1080",
			"video-params/w":          "1920",
			"video-params/h":          "1080",
			"video-params/rotate":     "0",
			"width":                   "1920",
			"height":                  "1080",
		}

		pollSampled90 := make(chan struct{})
		returnedTo0 := make(chan struct{})
		var triggerOnce sync.Once

		b := &Backend{
			handle:        1,
			loadSubmitted: true,
			sawBusy:       true,
			loadSeq:       1,
			renderWake:    make(chan struct{}, 4),
			pollWake:      make(chan struct{}, 4),
		}
		b.lib = &mpvLib{
			getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
				k := goStringFromC(unsafe.Pointer(name))
				if k == "video-params/dw" {
					triggerOnce.Do(func() {
						close(pollSampled90)
						<-returnedTo0
					})
				}
				v, ok := props[k]
				if !ok {
					return nil
				}
				buf := cString(v)
				return unsafe.Pointer(&buf[0])
			},
			free:              func(unsafe.Pointer) {},
			setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 },
		}

		b.SetVideoTransform(player.VideoTransform{RotateDeg: 90, Zoom: 1})

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-pollSampled90
			b.SetVideoTransform(player.VideoTransform{RotateDeg: 0, Zoom: 1})
			for len(b.renderWake) > 0 {
				<-b.renderWake
			}
			for len(b.pollWake) > 0 {
				<-b.pollWake
			}
			b.mu.Lock()
			b.forceRender = false
			b.mu.Unlock()
			close(returnedTo0)
		}()

		b.pollStats()
		wg.Wait()

		if snap := b.Snapshot(); snap.Width != 0 || snap.Height != 0 {
			t.Fatalf("stale initial poll published (%d,%d), want (0,0) until fresh repoll", snap.Width, snap.Height)
		}
		select {
		case <-b.renderWake:
			t.Fatal("stale initial poll unexpectedly woke render loop")
		default:
		}
		b.mu.Lock()
		forceRender := b.forceRender
		b.mu.Unlock()
		if forceRender {
			t.Fatal("stale initial poll unexpectedly set forceRender")
		}
		select {
		case <-b.pollWake:
		default:
			t.Fatal("stale initial poll did not schedule a follow-up poll")
		}

		// Follow-up clean poll publishes the fresh landscape dimensions.
		b.pollStats()
		if snap := b.Snapshot(); snap.Width != 1920 || snap.Height != 1080 {
			t.Fatalf("follow-up initial poll dimensions = (%d,%d), want (1920,1080)", snap.Width, snap.Height)
		}
	})
}
