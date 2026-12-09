package main

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo"
)

func TestWindowStatesSaveWhileInMini(t *testing.T) {
	mygo.App.SetPath(mygo.PathUserData, t.TempDir())
	t.Cleanup(func() { mygo.App.SetPath(mygo.PathUserData, "") })

	for _, savedBounds := range []bool{true, false} {
		name := "last normal state"
		if savedBounds {
			name = "pre-Mini bounds"
		}
		t.Run(name, func(t *testing.T) {
			normal := mygo.WindowState{
				X: 100, Y: 120, Width: 1280, Height: 720, Maximized: true,
				PixelX: 150, PixelY: 180, PixelWidth: 1920, PixelHeight: 1080,
			}
			m := &windowManager{
				app:                      &app{},
				playerMiniSavedBounds:    mygo.Rectangle{X: normal.X, Y: normal.Y, Width: normal.Width, Height: normal.Height},
				playerMiniHasBounds:      savedBounds,
				playerMiniWasMaximized:   true,
				playerLastNormalState:    normal,
				playerLastNormalStateSet: true,
			}
			m.app.player.miniMode = true
			store := playerWindowStateStore{manager: m}
			compact := mygo.WindowState{Width: 480, Height: 270, PixelWidth: 720, PixelHeight: 405}
			incoming := map[string]mygo.WindowState{playerWindowStateKey: compact}
			if err := store.SaveWindowStates(incoming); err != nil {
				t.Fatal(err)
			}
			path, err := store.windowStatePath()
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var saved map[string]mygo.WindowState
			if err := json.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			if got := saved[playerWindowStateKey]; got != normal {
				t.Fatalf("saved player state = %+v, want %+v", got, normal)
			}
			if incoming[playerWindowStateKey] != compact {
				t.Fatal("save mutated MyGo's input state")
			}
		})
	}
}

func TestWindowStatesLoadClampsMinimumsAndDropsInvalidBounds(t *testing.T) {
	dir := t.TempDir()
	mygo.App.SetPath(mygo.PathUserData, dir)
	t.Cleanup(func() { mygo.App.SetPath(mygo.PathUserData, "") })
	undersized := mygo.WindowState{
		X: -140, Y: 20, Width: 200, Height: 150, Maximized: true,
		PixelX: -210, PixelY: 30, PixelWidth: 300, PixelHeight: 225,
	}
	states := make(map[string]mygo.WindowState)
	for key := range windowStateMinSizes {
		states[key] = undersized
	}
	states["iconic"] = mygo.WindowState{X: -32000, Width: 1280, Height: 720}
	states["tiny"] = mygo.WindowState{Width: 1, Height: 720}
	states["oversized"] = mygo.WindowState{Width: 32768, Height: 720}
	states["future-window"] = undersized
	data, err := json.Marshal(states)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, playerWindowStateFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
	m := &windowManager{}
	got, err := (playerWindowStateStore{manager: m}).LoadWindowStates()
	if err != nil {
		t.Fatal(err)
	}
	for key, dims := range windowStateMinSizes {
		want := mygo.WindowState{X: -140, Y: 20, Width: dims.width, Height: dims.height, Maximized: true}
		if got[key] != want {
			t.Errorf("%s = %+v, want %+v", key, got[key], want)
		}
	}
	for _, key := range []string{"iconic", "tiny", "oversized"} {
		if _, ok := got[key]; ok {
			t.Errorf("unusable window %q was restored", key)
		}
	}
	if got["future-window"] != undersized {
		t.Error("valid geometry for an unknown window was changed")
	}
	if m.playerLastNormalState != got[playerWindowStateKey] || !m.playerLastNormalStateSet {
		t.Error("clamped player geometry was not cached as the last normal state")
	}
}

func TestFitWindowSizeToWorkAreaKeepsScaledWindowsOnScreen(t *testing.T) {
	// Windows 11 2424x1408 @ 200% DPI leaves roughly a 1212x656 DIP work area.
	win11Scaled := mygo.Rectangle{X: 0, Y: 0, Width: 1212, Height: 656}
	cases := []struct {
		name               string
		w, h, minW, minH   int
		workArea           mygo.Rectangle
	}{
		{"split-window", 1160, 700, 760, 460, win11Scaled},
		{"quick-play-window", 640, 700, 480, 520, win11Scaled},
		{"browser-window", 1120, 740, 780, 520, win11Scaled},
		{"settings-window", 820, 660, 700, 520, win11Scaled},
		{"tiny-display", 1160, 700, 760, 460, mygo.Rectangle{X: 0, Y: 0, Width: 600, Height: 400}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, h, mw, mh := fitWindowSizeToWorkArea(tc.w, tc.h, tc.minW, tc.minH, tc.workArea)
			if w > tc.workArea.Width || h > tc.workArea.Height {
				t.Fatalf("fitted (%d,%d) exceeds workArea (%d,%d)", w, h, tc.workArea.Width, tc.workArea.Height)
			}
			if mw > w || mh > h {
				t.Fatalf("min size (%d,%d) exceeds fitted size (%d,%d)", mw, mh, w, h)
			}
			// Centering the fitted window in workArea must never push its top edge above workArea.Y.
			centeredY := tc.workArea.Y + (tc.workArea.Height-h)/2
			if centeredY < tc.workArea.Y {
				t.Fatalf("centered top Y=%d < workArea.Y=%d", centeredY, tc.workArea.Y)
			}
		})
	}

	// Empty workArea (headless tests) leaves requested sizes untouched.
	w, h, mw, mh := fitWindowSizeToWorkArea(1160, 700, 760, 460, mygo.Rectangle{})
	if w != 1160 || h != 700 || mw != 760 || mh != 460 {
		t.Fatalf("empty workArea mutated sizes to (%d,%d,%d,%d)", w, h, mw, mh)
	}
}

func rectContainedIn(r, area mygo.Rectangle) bool {
	return area.Width > 0 && area.Height > 0 &&
		r.Width > 0 && r.Height > 0 &&
		r.X >= area.X &&
		r.Y >= area.Y &&
		r.X+r.Width <= area.X+area.Width &&
		r.Y+r.Height <= area.Y+area.Height
}

// TestExhaustive_WorkAreaClampingAndFit proves CE-5.1 and R4 invariants across
// exhaustive edge cases and 500 randomized multi-monitor layouts:
//   - Containment inside a valid connected work area + titlebar reachability
//   - Strict idempotence: clamp(clamp(r)) == clamp(r)
//   - Junk zero/negative-size work areas skipped cleanly
//   - Zero signed int overflow at extreme ±1e9 / ±3e9 coordinates
//   - fitWindowSizeToWorkArea always guarantees minW <= area.Width and minH <= area.Height
//     even when width == 0 or height == 0
//   - LoadWindowStates always clamps saved normal restore bounds even when Maximized or FullScreen
func TestExhaustive_WorkAreaClampingAndFit(t *testing.T) {
	// 1. CE-5.1 targeted counterexample proofs: junk areas + extreme ±1e9/±3e9 coords.
	t.Run("CE5_1_JunkAreasAndExtremeCoords", func(t *testing.T) {
		junk := mygo.Rectangle{X: 0, Y: 0, Width: 0, Height: 0}
		negJunk := mygo.Rectangle{X: -100, Y: -100, Width: -500, Height: 800}
		leftMon := mygo.Rectangle{X: -1920, Y: 0, Width: 1920, Height: 1080}
		rightMon := mygo.Rectangle{X: 1920, Y: 0, Width: 1280, Height: 720}
		areas := []mygo.Rectangle{junk, negJunk, leftMon, rightMon}

		// Window near (0,0) must skip index-0 junk {0,0,0,0} and clamp into a real display.
		rNearZero := mygo.Rectangle{X: 10, Y: 10, Width: 800, Height: 600}
		clamped := clampRectToWorkAreas(rNearZero, areas)
		if !rectContainedIn(clamped, leftMon) && !rectContainedIn(clamped, rightMon) {
			t.Fatalf("junk area poisoned clamping: got %+v", clamped)
		}

		// Extreme coordinates (±1e9, ±3e9) must never trigger signed int overflow in distance math.
		extremeCases := []struct {
			name string
			raw  mygo.Rectangle
			want mygo.Rectangle // expected display chosen
		}{
			{"pos_1e9", mygo.Rectangle{X: 1_000_000_000, Y: 1_000_000_000, Width: 900, Height: 600}, rightMon},
			{"neg_1e9", mygo.Rectangle{X: -1_000_000_000, Y: -1_000_000_000, Width: 900, Height: 600}, leftMon},
			{"pos_3e9_int64_sq_overflow", mygo.Rectangle{X: 3_000_000_000, Y: 3_000_000_000, Width: 900, Height: 600}, rightMon},
			{"neg_3e9_int64_sq_overflow", mygo.Rectangle{X: -3_000_000_000, Y: -3_000_000_000, Width: 900, Height: 600}, leftMon},
		}
		for _, tc := range extremeCases {
			gotArea := bestWorkAreaFor(tc.raw, areas)
			if gotArea != tc.want {
				t.Fatalf("%s: bestWorkAreaFor(%+v) = %+v, want %+v", tc.name, tc.raw, gotArea, tc.want)
			}
			got := clampRectToWorkAreas(tc.raw, areas)
			if !rectContainedIn(got, tc.want) {
				t.Fatalf("%s: clamped %+v not contained in %+v", tc.name, got, tc.want)
			}
			if again := clampRectToWorkAreas(got, areas); again != got {
				t.Fatalf("%s: not idempotent: %+v -> %+v", tc.name, got, again)
			}
		}

		// All-junk or empty slice must not panic and leaves r untouched.
		allJunk := []mygo.Rectangle{junk, negJunk}
		if got := bestWorkAreaFor(rNearZero, nil); got != (mygo.Rectangle{}) {
			t.Fatalf("empty areas returned %+v", got)
		}
		if got := clampRectToWorkAreas(rNearZero, allJunk); got != rNearZero {
			t.Fatalf("all-junk areas mutated rect to %+v", got)
		}
	})

	// 2. CE-5.1: fitWindowSizeToWorkArea clamps minW/minH even when width==0 or height==0.
	t.Run("CE5_1_FitZeroDimensionClampsMinSize", func(t *testing.T) {
		displays := []mygo.Rectangle{
			{X: 0, Y: 0, Width: 960, Height: 540},
			{X: 0, Y: 0, Width: 1280, Height: 720},
			{X: -1212, Y: -656, Width: 1212, Height: 656},
			{X: 0, Y: 0, Width: 320, Height: 240},
			{X: 0, Y: 0, Width: 16, Height: 16},
		}
		dims := []int{0, 200, 760, 1200, 2500}
		for _, area := range displays {
			for _, wIn := range dims {
				for _, hIn := range dims {
					for _, mwIn := range dims {
						for _, mhIn := range dims {
							w, h, mw, mh := fitWindowSizeToWorkArea(wIn, hIn, mwIn, mhIn, area)
							if w > area.Width || h > area.Height {
								t.Fatalf("area=%+v in=(%d,%d,%d,%d) -> size (%d,%d) exceeds area", area, wIn, hIn, mwIn, mhIn, w, h)
							}
							if mw > area.Width || mh > area.Height {
								t.Fatalf("CE-5.1: area=%+v in=(%d,%d,%d,%d) -> min (%d,%d) exceeds area", area, wIn, hIn, mwIn, mhIn, mw, mh)
							}
							if w > 0 && mw > w {
								t.Fatalf("area=%+v in=(%d,%d,%d,%d) -> mw=%d > w=%d", area, wIn, hIn, mwIn, mhIn, mw, w)
							}
							if h > 0 && mh > h {
								t.Fatalf("area=%+v in=(%d,%d,%d,%d) -> mh=%d > h=%d", area, wIn, hIn, mwIn, mhIn, mh, h)
							}
						}
					}
				}
			}
		}
	})

	// 3. CE-5.1: LoadWindowStates clamps saved normal restore bounds even when Maximized or FullScreen.
	t.Run("CE5_1_LoadWindowStatesClampsMaximizedAndFullScreen", func(t *testing.T) {
		dir := t.TempDir()
		mygo.App.SetPath(mygo.PathUserData, dir)
		t.Cleanup(func() { mygo.App.SetPath(mygo.PathUserData, "") })

		laptop := mygo.Rectangle{X: 0, Y: 0, Width: 1280, Height: 720}
		origProvider := displayWorkAreasOverride
		displayWorkAreasOverride = func() []mygo.Rectangle {
			return []mygo.Rectangle{{X: 0, Y: 0, Width: 0, Height: 0}, laptop}
		}
		t.Cleanup(func() { displayWorkAreasOverride = origProvider })

		disconnectedOffscreen := mygo.WindowState{
			X: 2560, Y: 100, Width: 1400, Height: 900,
			PixelX: 3840, PixelY: 150, PixelWidth: 2100, PixelHeight: 1350,
		}
		maxState := disconnectedOffscreen
		maxState.Maximized = true
		fsState := disconnectedOffscreen
		fsState.FullScreen = true

		saved := map[string]mygo.WindowState{
			"main-window":       disconnectedOffscreen,
			playerWindowStateKey: maxState,
			"split-window":      fsState,
		}
		data, err := json.Marshal(saved)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, playerWindowStateFileName), data, 0o600); err != nil {
			t.Fatal(err)
		}

		got, err := (playerWindowStateStore{}).LoadWindowStates()
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			key      string
			wantMax  bool
			wantFS   bool
		}{
			{"main-window", false, false},
			{playerWindowStateKey, true, false},
			{"split-window", false, true},
		} {
			ws, ok := got[tc.key]
			if !ok {
				t.Fatalf("missing key %q", tc.key)
			}
			r := mygo.Rectangle{X: ws.X, Y: ws.Y, Width: ws.Width, Height: ws.Height}
			if !rectContainedIn(r, laptop) {
				t.Fatalf("CE-5.1: %s (max=%v fs=%v) restored off-screen rect %+v outside %+v", tc.key, ws.Maximized, ws.FullScreen, r, laptop)
			}
			if ws.Maximized != tc.wantMax || ws.FullScreen != tc.wantFS {
				t.Fatalf("%s lost state flags: max=%v fs=%v, want max=%v fs=%v", tc.key, ws.Maximized, ws.FullScreen, tc.wantMax, tc.wantFS)
			}
			if ws.PixelX != 0 || ws.PixelY != 0 || ws.PixelWidth != 0 || ws.PixelHeight != 0 {
				t.Fatalf("%s retained stale disconnected-monitor pixel bounds: %+v", tc.key, ws)
			}
		}
	})

	// 4. 500 randomized multi-monitor trials asserting containment, reachability, idempotence, and fit.
	t.Run("Randomized500MultiMonitorTrials", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(20260510, 5555))
		presets := [][2]int{
			{960, 540},
			{1212, 656},
			{1280, 720},
			{1920, 1080},
			{2560, 1440},
			{800, 600},
		}
		for trial := range 500 {
			numMonitors := 1 + rng.IntN(3)
			areas := make([]mygo.Rectangle, 0, numMonitors+2)
			// Sprinkle junk zero/negative areas randomly (including at index 0).
			if rng.IntN(3) == 0 {
				areas = append(areas, mygo.Rectangle{X: rng.IntN(2000) - 1000, Y: rng.IntN(2000) - 1000, Width: 0, Height: rng.IntN(800)})
			}
			for range numMonitors {
				dim := presets[rng.IntN(len(presets))]
				ax := rng.IntN(6000) - 3000
				ay := rng.IntN(3000) - 1500
				areas = append(areas, mygo.Rectangle{X: ax, Y: ay, Width: dim[0], Height: dim[1]})
			}
			if rng.IntN(3) == 0 {
				areas = append(areas, mygo.Rectangle{X: 0, Y: 0, Width: -100, Height: 0})
			}

			var raw mygo.Rectangle
			switch rng.IntN(5) {
			case 0: // Extreme coordinates
				signX, signY := 1, 1
				if rng.IntN(2) == 0 {
					signX = -1
				}
				if rng.IntN(2) == 0 {
					signY = -1
				}
				raw = mygo.Rectangle{
					X:      signX * (1_000_000_000 + rng.IntN(1_000_000_000)),
					Y:      signY * (1_000_000_000 + rng.IntN(1_000_000_000)),
					Width:  200 + rng.IntN(2800),
					Height: 150 + rng.IntN(1800),
				}
			default:
				raw = mygo.Rectangle{
					X:      rng.IntN(10000) - 5000,
					Y:      rng.IntN(6000) - 3000,
					Width:  100 + rng.IntN(3200),
					Height: 100 + rng.IntN(2000),
				}
			}

			clamped := clampRectToWorkAreas(raw, areas)
			chosen := bestWorkAreaFor(raw, areas)
			if chosen.Width <= 0 || chosen.Height <= 0 {
				t.Fatalf("trial %d: bestWorkAreaFor returned invalid area %+v", trial, chosen)
			}
			// Containment + titlebar reachability.
			if !rectContainedIn(clamped, chosen) {
				t.Fatalf("trial %d: clamped %+v not contained in chosen %+v (raw=%+v)", trial, clamped, chosen, raw)
			}
			if clamped.Y < chosen.Y || clamped.Y >= chosen.Y+chosen.Height {
				t.Fatalf("trial %d: titlebar Y=%d unreachable in %+v", trial, clamped.Y, chosen)
			}
			// Minimal shrinkage.
			if clamped.Width != min(raw.Width, chosen.Width) || clamped.Height != min(raw.Height, chosen.Height) {
				t.Fatalf("trial %d: unexpected shrinkage raw=%+v clamped=%+v area=%+v", trial, raw, clamped, chosen)
			}
			// Strict idempotence.
			if again := clampRectToWorkAreas(clamped, areas); again != clamped {
				t.Fatalf("trial %d: clamp not idempotent: %+v -> %+v", trial, clamped, again)
			}
			// Verify distance optimality when disjoint from all valid areas.
			hasOverlap := false
			for _, a := range areas {
				if a.Width <= 0 || a.Height <= 0 {
					continue
				}
				ow := min(float64(a.X)+float64(a.Width), float64(raw.X)+float64(raw.Width)) - max(float64(a.X), float64(raw.X))
				oh := min(float64(a.Y)+float64(a.Height), float64(raw.Y)+float64(raw.Height)) - max(float64(a.Y), float64(raw.Y))
				if ow > 0 && oh > 0 {
					hasOverlap = true
					break
				}
			}
			if !hasOverlap {
				rcx := float64(raw.X) + float64(raw.Width)/2
				rcy := float64(raw.Y) + float64(raw.Height)/2
				chosenDist := math.Hypot(float64(chosen.X)+float64(chosen.Width)/2-rcx, float64(chosen.Y)+float64(chosen.Height)/2-rcy)
				for _, a := range areas {
					if a.Width <= 0 || a.Height <= 0 {
						continue
					}
					d := math.Hypot(float64(a.X)+float64(a.Width)/2-rcx, float64(a.Y)+float64(a.Height)/2-rcy)
					if d+1e-6 < chosenDist {
						t.Fatalf("trial %d: chose suboptimal area %+v (dist=%g) over %+v (dist=%g) for raw=%+v", trial, chosen, chosenDist, a, d, raw)
					}
				}
			}

			// Random fitWindowSizeToWorkArea check (including 0 width/height).
			reqW, reqH := rng.IntN(2400), rng.IntN(1600)
			if rng.IntN(4) == 0 {
				reqW = 0
			}
			if rng.IntN(4) == 0 {
				reqH = 0
			}
			minW, minH := rng.IntN(1800), rng.IntN(1200)
			fw, fh, fmw, fmh := fitWindowSizeToWorkArea(reqW, reqH, minW, minH, chosen)
			if fw > chosen.Width || fh > chosen.Height || fmw > chosen.Width || fmh > chosen.Height {
				t.Fatalf("trial %d: fit(%d,%d,%d,%d, %+v) = (%d,%d,%d,%d) exceeded area", trial, reqW, reqH, minW, minH, chosen, fw, fh, fmw, fmh)
			}
			if (fw > 0 && fmw > fw) || (fh > 0 && fmh > fh) {
				t.Fatalf("trial %d: fit min (%d,%d) exceeded size (%d,%d)", trial, fmw, fmh, fw, fh)
			}
		}
	})
}

// fakePlayerMiniWin simulates native window geometry semantics (including Win32
// keeping compact Mini bounds as the OS restored rect after maximizing straight
// out of Mini mode, and optional async unmaximize delivery).
type fakePlayerMiniWin struct {
	bounds         mygo.Rectangle
	restoredBounds mygo.Rectangle
	maximized      bool
	fullScreen     bool
	minimized      bool
	alwaysOnTop    bool
	minW, minH     int
	asyncUnmax     bool
}

func (f *fakePlayerMiniWin) Bounds() mygo.Rectangle    { return f.bounds }
func (f *fakePlayerMiniWin) IsFullScreen() bool        { return f.fullScreen }
func (f *fakePlayerMiniWin) IsMaximized() bool         { return f.maximized }
func (f *fakePlayerMiniWin) IsMinimized() bool         { return f.minimized }
func (f *fakePlayerMiniWin) Invalidate()               {}
func (f *fakePlayerMiniWin) SetMinimumSize(w, h int)   { f.minW, f.minH = w, h }
func (f *fakePlayerMiniWin) SetAlwaysOnTop(on bool)    { f.alwaysOnTop = on }
func (f *fakePlayerMiniWin) SetBounds(r mygo.Rectangle) {
	f.bounds = r
	if !f.maximized && !f.fullScreen {
		f.restoredBounds = r
	}
}
func (f *fakePlayerMiniWin) SetSize(w, h int) {
	f.bounds.Width, f.bounds.Height = w, h
	if !f.maximized && !f.fullScreen {
		f.restoredBounds = f.bounds
	}
}
func (f *fakePlayerMiniWin) Maximize() {
	if !f.maximized && !f.fullScreen {
		f.restoredBounds = f.bounds
	}
	f.maximized = true
	f.bounds = mygo.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1040}
}
func (f *fakePlayerMiniWin) Unmaximize() {
	if !f.maximized {
		return
	}
	if f.asyncUnmax {
		return
	}
	f.maximized = false
	f.bounds = f.restoredBounds
}
func (f *fakePlayerMiniWin) Restore() {
	f.minimized = false
	if f.maximized {
		f.maximized = false
		f.bounds = f.restoredBounds
	}
}

// TestBFS_PlayerWindowMiniMaximizeFullscreenBounds performs a bounded BFS over
// reachable {Normal, Mini, Maximized, Fullscreen} transitions (both sync and
// async unmaximize) and proves that pre-mini normal bounds are NEVER overwritten
// by compact Mini (480x270) or Maximized bounds — neither in live Normal mode
// nor in persisted WindowState (SaveWindowStates / handlePlayerWindowClosing).
func TestBFS_PlayerWindowMiniMaximizeFullscreenBounds(t *testing.T) {
	dir := t.TempDir()
	mygo.App.SetPath(mygo.PathUserData, dir)
	t.Cleanup(func() { mygo.App.SetPath(mygo.PathUserData, "") })

	workArea := mygo.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1040}
	origWorkAreas := displayWorkAreasOverride
	displayWorkAreasOverride = func() []mygo.Rectangle { return []mygo.Rectangle{workArea} }
	t.Cleanup(func() { displayWorkAreasOverride = origWorkAreas })

	// Prevent background fallback timers from firing concurrently during BFS.
	origDelay := playerMiniUnmaximizeFallbackDelay
	playerMiniUnmaximizeFallbackDelay = time.Hour
	t.Cleanup(func() { playerMiniUnmaximizeFallbackDelay = origDelay })

	normalBounds := mygo.Rectangle{X: 120, Y: 140, Width: 1280, Height: 720}
	maxBounds := mygo.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1040}
	fsBounds := mygo.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1080}
	miniBounds := mygo.Rectangle{X: 120, Y: 140, Width: playerMiniDefaultWidth, Height: playerMiniDefaultHeight}

	type bfsSnap struct {
		// Fake native window state.
		winBounds      mygo.Rectangle
		restoredBounds mygo.Rectangle
		maximized      bool
		fullScreen     bool
		alwaysOnTop    bool
		asyncUnmax     bool

		// App player flags.
		miniMode   bool
		appFS      bool
		appPinned  bool

		// WindowManager mini/max/fs bookkeeping.
		miniSavedBounds      mygo.Rectangle
		miniHasBounds        bool
		miniWasMaximized     bool
		miniPrevPinned       bool
		fsFromMini           bool
		maxFromMini          bool
		maxFromMiniBounds    mygo.Rectangle
		pendingMiniAfterFS   bool
		pendingMiniAfterUnmx bool
		override             mygo.WindowState
		overrideSet          bool
		overridePostRestore  bool
		lastNormal           mygo.WindowState
		lastNormalSet        bool
	}

	materialize := func(s bfsSnap) (*windowManager, *mygo.Window, *fakePlayerMiniWin) {
		a := &app{}
		a.player.miniMode = s.miniMode
		a.player.fullScreen = s.appFS
		a.player.pinned = s.appPinned
		win := &mygo.Window{}
		fw := &fakePlayerMiniWin{
			bounds:         s.winBounds,
			restoredBounds: s.restoredBounds,
			maximized:      s.maximized,
			fullScreen:     s.fullScreen,
			alwaysOnTop:    s.alwaysOnTop,
			minW:           playerWindowMinWidth,
			minH:           playerWindowMinHeight,
			asyncUnmax:     s.asyncUnmax,
		}
		m := &windowManager{
			app:                            a,
			playerWin:                      win,
			playerMiniWindowOverride:       fw,
			playerMiniSavedBounds:          s.miniSavedBounds,
			playerMiniHasBounds:            s.miniHasBounds,
			playerMiniWasMaximized:         s.miniWasMaximized,
			playerMiniPrevPinned:           s.miniPrevPinned,
			playerFullScreenFromMini:       s.fsFromMini,
			playerMaximizedFromMini:        s.maxFromMini,
			playerMaximizedFromMiniBounds:  s.maxFromMiniBounds,
			pendingMiniAfterFullScreenExit: s.pendingMiniAfterFS,
			pendingMiniAfterUnmaximize:     s.pendingMiniAfterUnmx,
			playerStateOverride:            s.override,
			playerStateOverrideSet:         s.overrideSet,
			playerStateOverridePostRestore: s.overridePostRestore,
			playerLastNormalState:          s.lastNormal,
			playerLastNormalStateSet:       s.lastNormalSet,
		}
		return m, win, fw
	}
	capture := func(m *windowManager, fw *fakePlayerMiniWin) bfsSnap {
		m.mu.Lock()
		m.stopPlayerMiniUnmaximizeTimerLocked()
		s := bfsSnap{
			winBounds:            fw.bounds,
			restoredBounds:       fw.restoredBounds,
			maximized:            fw.maximized,
			fullScreen:           fw.fullScreen,
			alwaysOnTop:          fw.alwaysOnTop,
			asyncUnmax:           fw.asyncUnmax,
			miniMode:             m.app.player.miniMode,
			appFS:                m.app.player.fullScreen,
			appPinned:            m.app.player.pinned,
			miniSavedBounds:      m.playerMiniSavedBounds,
			miniHasBounds:        m.playerMiniHasBounds,
			miniWasMaximized:     m.playerMiniWasMaximized,
			miniPrevPinned:       m.playerMiniPrevPinned,
			fsFromMini:           m.playerFullScreenFromMini,
			maxFromMini:          m.playerMaximizedFromMini,
			maxFromMiniBounds:    m.playerMaximizedFromMiniBounds,
			pendingMiniAfterFS:   m.pendingMiniAfterFullScreenExit,
			pendingMiniAfterUnmx: m.pendingMiniAfterUnmaximize,
			override:             m.playerStateOverride,
			overrideSet:          m.playerStateOverrideSet,
			overridePostRestore:  m.playerStateOverridePostRestore,
			lastNormal:           m.playerLastNormalState,
			lastNormalSet:        m.playerLastNormalStateSet,
		}
		m.mu.Unlock()
		return s
	}

	assertInvariants := func(s bfsSnap, path string) {
		t.Helper()
		// 1. In Normal mode (neither Mini, Maximized, nor Fullscreen), bounds MUST be normalBounds.
		if !s.miniMode && !s.maximized && !s.fullScreen {
			if s.winBounds != normalBounds {
				t.Fatalf("path %s: returned to Normal with bounds %+v, want pre-mini normal %+v", path, s.winBounds, normalBounds)
			}
		}
		// 2. Mini mode MUST NOT be active simultaneously with Maximized or Fullscreen.
		if s.miniMode && (s.maximized || s.fullScreen) {
			t.Fatalf("path %s: miniMode active while maximized=%v fullScreen=%v", path, s.maximized, s.fullScreen)
		}
		// 3. Saved pre-mini / max-from-mini bounds MUST NEVER be corrupted by compact Mini or Maximized bounds.
		if s.miniHasBounds && (s.miniSavedBounds == miniBounds || s.miniSavedBounds == maxBounds || s.miniSavedBounds == fsBounds) {
			t.Fatalf("path %s: playerMiniSavedBounds corrupted to %+v", path, s.miniSavedBounds)
		}
		if s.maxFromMini && (s.maxFromMiniBounds == miniBounds || s.maxFromMiniBounds == maxBounds || s.maxFromMiniBounds == fsBounds) {
			t.Fatalf("path %s: playerMaximizedFromMiniBounds corrupted to %+v", path, s.maxFromMiniBounds)
		}

		// 4. SaveWindowStates probe: simulate MyGo saving the OS's restored rect right now.
		m, _, fw := materialize(s)
		store := playerWindowStateStore{manager: m}
		incoming := map[string]mygo.WindowState{
			playerWindowStateKey: {
				X:          fw.restoredBounds.X,
				Y:          fw.restoredBounds.Y,
				Width:      fw.restoredBounds.Width,
				Height:     fw.restoredBounds.Height,
				Maximized:  fw.maximized,
				FullScreen: fw.fullScreen,
			},
		}
		if err := store.SaveWindowStates(incoming); err != nil {
			t.Fatalf("path %s: SaveWindowStates: %v", path, err)
		}
		loaded, err := store.LoadWindowStates()
		if err != nil {
			t.Fatalf("path %s: LoadWindowStates: %v", path, err)
		}
		ws := loaded[playerWindowStateKey]
		savedRect := mygo.Rectangle{X: ws.X, Y: ws.Y, Width: ws.Width, Height: ws.Height}
		if savedRect != normalBounds {
			t.Fatalf("path %s: SaveWindowStates persisted %+v (max=%v fs=%v), want normalBounds %+v",
				path, savedRect, ws.Maximized, ws.FullScreen, normalBounds)
		}

		// 5. Closing probe: closing from ANY reachable state must persist normalBounds.
		mClose, winClose, fwClose := materialize(s)
		mClose.handlePlayerWindowClosing(winClose)
		storeClose := playerWindowStateStore{manager: mClose}
		incomingClose := map[string]mygo.WindowState{
			playerWindowStateKey: {
				X:          fwClose.restoredBounds.X,
				Y:          fwClose.restoredBounds.Y,
				Width:      fwClose.restoredBounds.Width,
				Height:     fwClose.restoredBounds.Height,
				Maximized:  fwClose.maximized,
				FullScreen: fwClose.fullScreen,
			},
		}
		if err := storeClose.SaveWindowStates(incomingClose); err != nil {
			t.Fatalf("path %s: close SaveWindowStates: %v", path, err)
		}
		loadedClose, err := storeClose.LoadWindowStates()
		if err != nil {
			t.Fatalf("path %s: close LoadWindowStates: %v", path, err)
		}
		wsClose := loadedClose[playerWindowStateKey]
		closeRect := mygo.Rectangle{X: wsClose.X, Y: wsClose.Y, Width: wsClose.Width, Height: wsClose.Height}
		if closeRect != normalBounds {
			t.Fatalf("path %s: close persisted %+v, want normalBounds %+v", path, closeRect, normalBounds)
		}
		m.mu.Lock()
		m.stopPlayerMiniUnmaximizeTimerLocked()
		m.mu.Unlock()
		mClose.mu.Lock()
		mClose.stopPlayerMiniUnmaximizeTimerLocked()
		mClose.mu.Unlock()
	}

	type queueEntry struct {
		snap  bfsSnap
		depth int
		path  string
	}

	// Seed BFS with both sync-unmaximize and async-unmaximize Normal roots.
	totalStates := 0
	totalEdges := 0
	for _, asyncUnmax := range []bool{false, true} {
		root := bfsSnap{
			winBounds:      normalBounds,
			restoredBounds: normalBounds,
			asyncUnmax:     asyncUnmax,
			lastNormal: mygo.WindowState{
				X: normalBounds.X, Y: normalBounds.Y, Width: normalBounds.Width, Height: normalBounds.Height,
			},
			lastNormalSet: true,
		}
		visited := map[bfsSnap]bool{root: true}
		queue := []queueEntry{{snap: root, depth: 0, path: "Normal"}}
		assertInvariants(root, "Normal")

		const maxDepth = 6
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if cur.depth >= maxDepth {
				continue
			}

			tryStep := func(name string, fn func(m *windowManager, win *mygo.Window, fw *fakePlayerMiniWin) bool) {
				m, win, fw := materialize(cur.snap)
				if !fn(m, win, fw) {
					m.mu.Lock()
					m.stopPlayerMiniUnmaximizeTimerLocked()
					m.mu.Unlock()
					return
				}
				next := capture(m, fw)
				totalEdges++
				nextPath := cur.path + "->" + name
				assertInvariants(next, nextPath)
				if !visited[next] {
					visited[next] = true
					queue = append(queue, queueEntry{snap: next, depth: cur.depth + 1, path: nextPath})
				}
			}

			// Transition 1: Enter Mini (from Normal or Maximized) / Exit Mini (from Mini).
			tryStep("toggleMini", func(m *windowManager, win *mygo.Window, fw *fakePlayerMiniWin) bool {
				if cur.snap.pendingMiniAfterUnmx {
					return false
				}
				if cur.snap.miniMode {
					m.exitPlayerMiniMode(win)
					return true
				}
				if cur.snap.fullScreen {
					// Deferred mini until fullscreen exit.
					if cur.snap.pendingMiniAfterFS {
						m.mu.Lock()
						m.pendingMiniAfterFullScreenExit = false
						m.mu.Unlock()
						return true
					}
					m.mu.Lock()
					m.pendingMiniAfterFullScreenExit = true
					m.mu.Unlock()
					fw.fullScreen = false
					fw.bounds = fw.restoredBounds
					if fw.maximized {
						fw.bounds = maxBounds
					}
					m.handlePlayerLeaveFullScreen(win)
					return true
				}
				m.applyPlayerMiniMode(win)
				return true
			})

			// Transition 2: OS Maximize (from Normal or Mini, not Fullscreen).
			tryStep("enterMax", func(m *windowManager, win *mygo.Window, fw *fakePlayerMiniWin) bool {
				if cur.snap.maximized || cur.snap.fullScreen {
					return false
				}
				fw.Maximize()
				m.handlePlayerMaximize(win)
				return true
			})

			// Transition 3: OS Unmaximize (from Maximized, not Fullscreen).
			tryStep("leaveMax", func(m *windowManager, win *mygo.Window, fw *fakePlayerMiniWin) bool {
				if !cur.snap.maximized || cur.snap.fullScreen {
					return false
				}
				fw.maximized = false
				fw.bounds = fw.restoredBounds
				m.handlePlayerUnmaximize(win)
				return true
			})

			// Transition 4: Fallback unmaximize timeout (when async unmaximize is pending).
			tryStep("unmaxTimeout", func(m *windowManager, win *mygo.Window, fw *fakePlayerMiniWin) bool {
				if !cur.snap.pendingMiniAfterUnmx {
					return false
				}
				m.mu.Lock()
				gen := m.playerMiniUnmaximizeTimerGen
				m.mu.Unlock()
				// On timeout, allow Restore() to succeed in clearing maximized.
				m.handlePlayerMiniUnmaximizeTimeoutGen(win, gen)
				return true
			})

			// Transition 5: Enter Fullscreen (from Normal, Mini, or Maximized).
			tryStep("enterFS", func(m *windowManager, win *mygo.Window, fw *fakePlayerMiniWin) bool {
				if cur.snap.fullScreen {
					return false
				}
				if !fw.maximized {
					fw.restoredBounds = fw.bounds
				}
				fw.fullScreen = true
				fw.bounds = fsBounds
				m.handlePlayerEnterFullScreen(win)
				return true
			})

			// Transition 6: Leave Fullscreen.
			tryStep("leaveFS", func(m *windowManager, win *mygo.Window, fw *fakePlayerMiniWin) bool {
				if !cur.snap.fullScreen {
					return false
				}
				fw.fullScreen = false
				if fw.maximized {
					fw.bounds = maxBounds
				} else {
					fw.bounds = fw.restoredBounds
				}
				m.handlePlayerLeaveFullScreen(win)
				return true
			})
		}
		totalStates += len(visited)
	}

	if totalStates < 15 {
		t.Fatalf("BFS explored unexpectedly few states: %d", totalStates)
	}
	t.Logf("R4 Mini/Max/Fullscreen BFS verified %d unique states and %d transitions (0 normal-bounds corruptions)", totalStates, totalEdges)
}
