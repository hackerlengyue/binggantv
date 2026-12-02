package main

import (
	"fmt"
	"image"
	"image/color"
	"io"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
)

// laneG3SecondarySurface records the presentation calls a reused secondary
// window must receive. The openers used to inline SetTitle/Restore/Show/Focus
// without Invalidating, so the regression is only visible through this seam.
type laneG3SecondarySurface struct {
	calls []string
	title string
}

func (s *laneG3SecondarySurface) SetTitle(title string) {
	s.calls = append(s.calls, "SetTitle")
	s.title = title
}
func (s *laneG3SecondarySurface) Restore()    { s.calls = append(s.calls, "Restore") }
func (s *laneG3SecondarySurface) Show()       { s.calls = append(s.calls, "Show") }
func (s *laneG3SecondarySurface) Focus()      { s.calls = append(s.calls, "Focus") }
func (s *laneG3SecondarySurface) Invalidate() { s.calls = append(s.calls, "Invalidate") }

func (s *laneG3SecondarySurface) requirePresented(t *testing.T) {
	t.Helper()
	want := []string{"SetTitle", "Restore", "Show", "Focus", "Invalidate"}
	if len(s.calls) != len(want) {
		t.Fatalf("presentation calls = %v, want %v", s.calls, want)
	}
	for i := range want {
		if s.calls[i] != want[i] {
			t.Fatalf("presentation calls = %v, want %v", s.calls, want)
		}
	}
	if s.title == "" {
		t.Fatal("reused window was presented without a title")
	}
}

// laneG3RunWithTimeout runs one open call and fails rather than hanging when a
// regressed reuse path calls the native Window methods directly: on a headless
// test those wait for a main loop that never runs.
func laneG3RunWithTimeout(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s bypassed the shared secondary-window presentation path", what)
	}
}

// TestAgyWave2LaneG3ReusedSecondaryWindowsInvalidate covers the five openers
// that still skipped Invalidate when the window was already open: reusing one
// must still request a redraw so a synchronous caller (e.g. "在分屏中打开" or
// "投电视" updating its target first) never leaves stale content on screen.
func TestAgyWave2LaneG3ReusedSecondaryWindowsInvalidate(t *testing.T) {
	previous := secondarySurfaceFor
	t.Cleanup(func() { secondarySurfaceFor = previous })

	m := &windowManager{
		app:           newTestAppWithStore(t),
		browserWin:    new(mygo.Window),
		splitWin:      new(mygo.Window),
		playerInfoWin: new(mygo.Window),
		playerEPGWin:  new(mygo.Window),
		playerCastWin: new(mygo.Window),
	}
	cases := []struct {
		name string
		win  *mygo.Window
		open func() *mygo.Window
	}{
		{"browser", m.browserWin, m.openBrowserWindow},
		{"split", m.splitWin, m.openSplitWindow},
		{"player info", m.playerInfoWin, m.openPlayerInfoWindow},
		{"player EPG", m.playerEPGWin, m.openPlayerEPGWindow},
		{"player cast", m.playerCastWin, m.openPlayerCastWindow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			surface := new(laneG3SecondarySurface)
			var presented *mygo.Window
			secondarySurfaceFor = func(w *mygo.Window) secondaryWindowSurface {
				presented = w
				return surface
			}
			var got *mygo.Window
			laneG3RunWithTimeout(t, tc.name, func() { got = tc.open() })
			if got != tc.win {
				t.Fatal("reused opener returned a different window")
			}
			if presented != tc.win {
				t.Fatal("reused opener presented a different window")
			}
			surface.requirePresented(t)
		})
	}
}

// TestAgyWave2LaneG3OpenChannelInSplitInvalidatesReusedWindow covers the user
// path behind the bug: handing a channel into an already-open split window
// fills a slot synchronously and then refocuses the window. The reused window
// must repaint or the new tile never appears.
func TestAgyWave2LaneG3OpenChannelInSplitInvalidatesReusedWindow(t *testing.T) {
	previous := secondarySurfaceFor
	t.Cleanup(func() { secondarySurfaceFor = previous })

	m := &windowManager{app: newTestAppWithStore(t), splitWin: new(mygo.Window)}
	a := m.app
	t.Cleanup(a.closeSplitRuntime)
	previousPlayback := splitSlotPlaybackFn
	t.Cleanup(func() { splitSlotPlaybackFn = previousPlayback })
	splitSlotPlaybackFn = func(*app, int, model.Channel) {}
	a.setWindowHooks(windowHooks{openSplit: func() { m.openSplitWindow() }})

	surface := new(laneG3SecondarySurface)
	var presented *mygo.Window
	secondarySurfaceFor = func(w *mygo.Window) secondaryWindowSurface {
		presented = w
		return surface
	}
	ch := laneG3SplitChannel("分屏交接", 31)
	laneG3RunWithTimeout(t, "openChannelInSplit", func() { a.openChannelInSplit(ch, "") })
	if presented != m.splitWin {
		t.Fatal("openChannelInSplit presented a different window")
	}
	surface.requirePresented(t)
	s, ok := a.lookupSplitState()
	if !ok || s.slots[0].channel == nil || s.slots[0].channel.Name() != ch.Name() {
		t.Fatal("openChannelInSplit did not fill the first split slot")
	}
}

// laneG3FiniteDecoder plays one long frame and then reports EOF. Seeking to its
// Duration drives the VideoPlayer to a clean Ended state synchronously, the
// same way a finite relay tile finishes on the UI thread.
type laneG3FiniteDecoder struct {
	sent bool
}

func (d *laneG3FiniteDecoder) Next() (ui.VideoFrame, error) {
	if d.sent {
		return ui.VideoFrame{}, io.EOF
	}
	d.sent = true
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 40, G: 120, B: 220, A: 255})
	return ui.VideoFrame{Image: img, Duration: time.Hour}, nil
}

func (d *laneG3FiniteDecoder) Rewind() error           { d.sent = false; return nil }
func (d *laneG3FiniteDecoder) Duration() time.Duration { return time.Hour }

func laneG3SplitChannel(name string, n int) model.Channel {
	ch := model.Channel{
		model.KeyName: name,
		model.KeyURL:  fmt.Sprintf("http://example.test/lane-g3/%d.m3u8", n),
	}
	ch.EnsureKey()
	return ch
}

// TestAgyWave2LaneG3FinishedFiniteRelayTileStopsPolling covers the perpetual
// 1 Hz rebuild: a finite relay tile that finished cleanly renders a static
// idle card, so it must stop the health poll, while an active finite tile must
// keep it running.
func TestAgyWave2LaneG3FinishedFiniteRelayTileStopsPolling(t *testing.T) {
	t.Run("finished", func(t *testing.T) {
		a := newTestAppWithStore(t)
		t.Cleanup(a.closeSplitRuntime)
		s := a.splitState()
		ch := laneG3SplitChannel("已结束的分屏 VOD", 41)
		ch[model.KeyMediaMode] = "vod"
		slot := &s.slots[0]
		a.setSplitSlotChannel(slot, "", ch, 0)

		vp, err := ui.NewVideoPlayer(&laneG3FiniteDecoder{})
		if err != nil {
			t.Fatalf("NewVideoPlayer: %v", err)
		}
		t.Cleanup(vp.Close)
		slot.vp, slot.relaySess, slot.startID = vp, &player.Session{}, nextSplitStartID()
		// Seek past the last frame to deliver the decoder's EOF synchronously.
		vp.Seek(vp.Duration())
		if !vp.Ended() || vp.Err() != nil || vp.Duration() <= 0 || !splitSlotFinite(slot) {
			t.Fatalf("setup: ended=%t err=%v duration=%v finite=%t", vp.Ended(), vp.Err(), vp.Duration(), splitSlotFinite(slot))
		}
		startID := slot.startID

		if a.reapSplitSlotRuntimeFailures(s, time.Now(), false) {
			t.Fatal("a finished finite relay tile must not keep the health poll alive")
		}
		if !slot.relayEnded {
			t.Fatal("relay EOF must mark the tile ended")
		}
		if slot.startID != startID || slot.liveReconnects != 0 {
			t.Fatalf("finished finite tile reconnected: start %d -> %d, reconnects %d", startID, slot.startID, slot.liveReconnects)
		}
	})

	t.Run("active", func(t *testing.T) {
		a := newTestAppWithStore(t)
		t.Cleanup(a.closeSplitRuntime)
		s := a.splitState()
		ch := laneG3SplitChannel("播放中的分屏 VOD", 42)
		ch[model.KeyMediaMode] = "vod"
		slot := &s.slots[0]
		a.setSplitSlotChannel(slot, "", ch, 0)

		vp, err := ui.NewVideoPlayer(&laneG3FiniteDecoder{})
		if err != nil {
			t.Fatalf("NewVideoPlayer: %v", err)
		}
		t.Cleanup(vp.Close)
		slot.vp, slot.relaySess, slot.startID = vp, &player.Session{}, nextSplitStartID()
		if vp.Ended() || !splitSlotFinite(slot) {
			t.Fatalf("setup: ended=%t finite=%t", vp.Ended(), splitSlotFinite(slot))
		}

		if !a.reapSplitSlotRuntimeFailures(s, time.Now(), false) {
			t.Fatal("an active finite relay tile must keep the health poll running")
		}
		if slot.relayEnded {
			t.Fatal("an active relay tile must not be marked ended")
		}
	})

	t.Run("ended while relay process publishes exit status mid-poll", func(t *testing.T) {
		orig := splitRelayProcessRunning
		t.Cleanup(func() { splitRelayProcessRunning = orig })
		// Simulate FFmpeg still running at poll start and finishing its exit
		// right as handleSplitRelayTerminal inspects the session: the first
		// check returns true and immediately flips to false, so a post-check
		// read would wrongly see false and drop the final poll.
		running := true
		splitRelayProcessRunning = func(*player.Session) bool {
			was := running
			running = false
			return was
		}

		a := newTestAppWithStore(t)
		t.Cleanup(a.closeSplitRuntime)
		s := a.splitState()
		ch := laneG3SplitChannel("等待中继退出的分屏流", 43)
		slot := &s.slots[0]
		a.setSplitSlotChannel(slot, "", ch, 0)

		vp, err := ui.NewVideoPlayer(&laneG3FiniteDecoder{})
		if err != nil {
			t.Fatalf("NewVideoPlayer: %v", err)
		}
		t.Cleanup(vp.Close)
		slot.vp, slot.relaySess, slot.startID = vp, &player.Session{}, nextSplitStartID()
		vp.Seek(vp.Duration())
		if !vp.Ended() || vp.Duration() <= 0 {
			t.Fatalf("setup: ended=%t duration=%v", vp.Ended(), vp.Duration())
		}

		if !a.reapSplitSlotRuntimeFailures(s, time.Now(), false) {
			t.Fatal("must keep polling for one more tick when FFmpeg exited after poll start")
		}
		// On the next tick, FFmpeg had already exited before handleSplitRelayTerminal
		// ran, so the clean finite tile now stops polling.
		if a.reapSplitSlotRuntimeFailures(s, time.Now(), false) {
			t.Fatal("must stop polling once the finite relay process had already exited before the check")
		}
	})
}
