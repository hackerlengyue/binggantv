package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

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
