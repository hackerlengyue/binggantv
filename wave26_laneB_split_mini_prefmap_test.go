package main

import (
	"encoding/json"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
)

func TestWave26LaneBSplitLocalVideoHandoff(t *testing.T) {
	for _, tc := range []struct {
		language string
		group    string
		favorite bool
	}{
		{"en", "Local Videos", false},
		{"ja", "ローカル動画", false},
		{"zh-Hans", "本地视频", true},
	} {
		t.Run(tc.language, func(t *testing.T) {
			a := &app{disableVideoOpen: true}
			a.settings.language = tc.language
			t.Cleanup(a.clearPlayerExtra)
			t.Cleanup(a.closeSplitRuntime)
			ch, _, ok := buildDroppedLocalVideoChannel(filepath.Join(t.TempDir(), "video.mp4"), tc.language)
			if !ok || ch.Group() != tc.group {
				t.Fatalf("dropped channel has group %q, want %q", ch.Group(), tc.group)
			}
			openDroppedLocalVideo(a, ch, []model.Channel{ch}, 0)
			if !a.player.trustedLocalFile || !a.player.isLocalFile {
				t.Fatalf("dropped video did not open as trusted local media: %q", a.player.loadErr)
			}
			if tc.favorite {
				a.favorites = []model.Favorite{{Key: ch.Key(), Channel: ch.Clone()}}
			}

			var started []int
			previousPlayback := splitSlotPlaybackFn
			splitSlotPlaybackFn = func(_ *app, idx int, _ model.Channel) { started = append(started, idx) }
			t.Cleanup(func() { splitSlotPlaybackFn = previousPlayback })

			a.seedSplitSlotFromCurrentPlayer()
			s := a.splitState()
			if slot := &s.slots[0]; slot.channel == nil || !slot.isTrustedLocalRoute() || slot.errMsg != "" {
				t.Errorf("seeding split slot did not accept the local video: %q", slot.errMsg)
			}

			a.openChannelInSplitAtRoute(a.player.channel, a.player.configID, a.player.activeRoute)
			slot := &s.slots[1]
			if !slot.isTrustedLocalRoute() || slot.errMsg != "" || !slices.Equal(started, []int{1}) {
				t.Errorf("opening in split did not start slot 1: starts %v, error %q", started, slot.errMsg)
			}
			opts, err := a.splitSlotStreamOptionsForRoute(nil, slot.routeChannel(), slot.streamURL, slot)
			if err != nil || !opts.AllowLocalFile {
				t.Errorf("split relay did not authorize the local file: %v", err)
			}

			network := model.Channel{model.KeyURL: "https://example.test/live"}
			for _, mode := range []string{"live", "vod"} {
				// Switch away so each handoff has to restore the tile's provenance.
				// A VOD start point takes the direct built-in handoff path.
				(*slot.channel)[model.KeyMediaMode] = mode
				a.openPlayerChannel("", network, nil, nil, 0, false, nil)
				a.openSplitSlotInPlayer(1)
				if a.player.channel.URL() != ch.URL() || !a.player.trustedLocalFile || !a.player.isLocalFile {
					t.Errorf("%s split handoff did not restore the trusted local video: %q", mode, a.player.loadErr)
				}
			}

			a.assignSplitSlotChannel(2, "", network)
			a.swapSplitSlotWithMain(2)
			if s.slots[0].trustedLocalFile || s.slots[0].streamURL != network.URL() ||
				!s.slots[2].isTrustedLocalRoute() || s.slots[2].streamURL != ch.URL() {
				t.Fatal("swapping tiles did not move trust with the local channel")
			}

			untrusted := model.Channel{model.KeyURL: filePathToURL(filepath.Join(t.TempDir(), "untrusted.mp4"))}
			startCount := len(started)
			a.assignSplitSlotChannel(2, "", untrusted)
			wantError := i18n.T(tc.language, remoteLocalPlaybackError)
			if s.slots[2].trustedLocalFile || s.slots[2].errMsg != wantError || len(started) != startCount {
				t.Errorf("reassigned tile started or retained local trust: starts %v, error %q", started, s.slots[2].errMsg)
			}
		})
	}
}

func TestWave26LaneBSplitLocalTrustAppliesOnlyToOriginalRoute(t *testing.T) {
	a := &app{disableVideoOpen: true}
	a.settings.language = "en"
	t.Cleanup(a.clearPlayerExtra)
	t.Cleanup(a.closeSplitRuntime)

	dir := t.TempDir()
	ch, _, ok := buildDroppedLocalVideoChannel(filepath.Join(dir, "primary.mp4"), "en")
	if !ok {
		t.Fatal("could not build the primary local video")
	}
	alternate := model.Channel{model.KeyURL: filePathToURL(filepath.Join(dir, "alternate.mp4"))}
	ch.SetSubChannels([]model.Channel{alternate})
	openDroppedLocalVideo(a, ch, nil, 0)
	a.seedSplitSlotFromCurrentPlayer()
	slot := &a.splitState().slots[0]
	if !slot.isTrustedLocalRoute() || !advanceSplitSlotRoute(slot) || slot.isTrustedLocalRoute() {
		t.Fatal("route failover did not scope trust to the primary route")
	}

	a.openChannelInSplitAtRoute(ch, "", 1)
	conflicting := ch.Clone()
	conflicting[model.KeyURL] = alternate.URL()
	a.openChannelInSplitAtRoute(conflicting, "", 0)
	wantError := i18n.T(a.settings.language, remoteLocalPlaybackError)
	for i := 1; i <= 2; i++ {
		slot := &a.splitState().slots[i]
		if slot.trustedLocalFile || slot.errMsg != wantError {
			t.Errorf("slot %d accepted trust for a different file: %q", i, slot.errMsg)
		}
	}
}

func TestWave26LaneBPlayerMiniRestoresMaximizedState(t *testing.T) {
	for _, tc := range []struct {
		name            string
		enterFullScreen bool
		returnToMini    bool
		closeWindow     bool
		deferUnmaximize bool
	}{
		{name: "exit mini"},
		{name: "close mini", closeWindow: true},
		{name: "leave fullscreen", enterFullScreen: true},
		{name: "return from fullscreen to mini", enterFullScreen: true, returnToMini: true},
		{name: "close from fullscreen", enterFullScreen: true, closeWindow: true},
		{name: "asynchronous unmaximize", deferUnmaximize: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			normal := mygo.Rectangle{X: 70, Y: 90, Width: 960, Height: 600}
			maximized := mygo.Rectangle{Width: 1920, Height: 1080}
			compact := mygo.Rectangle{X: normal.X, Y: normal.Y, Width: playerMiniDefaultWidth, Height: playerMiniDefaultHeight}
			native := &wave26MiniWindow{bounds: maximized, normal: normal, maximized: true, deferUnmaximize: tc.deferUnmaximize}
			win := &mygo.Window{}
			a := &app{}
			m := &windowManager{app: a, playerWin: win, playerMiniWindowOverride: native}

			m.applyPlayerMiniMode(win)
			if tc.deferUnmaximize {
				native.expectCalls(t, "unmaximize")
				if a.player.miniMode || !m.pendingMiniAfterUnmaximize {
					t.Fatal("Mini mode did not wait for native unmaximize")
				}
				native.finishUnmaximize()
				m.handlePlayerUnmaximize(&mygo.Window{})
				native.expectCalls(t)
				m.handlePlayerUnmaximize(win)
			} else {
				native.expectFirstCall(t, "unmaximize")
			}
			native.expectCalls(t, "bounds", "minimum size", "set bounds", "pin", "invalidate")
			if m.pendingMiniAfterUnmaximize || !a.player.miniMode || !a.player.pinned || !m.playerMiniWasMaximized ||
				m.playerMiniSavedBounds != normal || native.bounds != compact {
				t.Fatalf("invalid Mini state: mini=%v, previously maximized=%v, saved=%+v, current=%+v",
					a.player.miniMode, m.playerMiniWasMaximized, m.playerMiniSavedBounds, native.bounds)
			}

			if tc.enterFullScreen {
				native.fullScreen = true
				m.handlePlayerEnterFullScreen(win)
				native.expectCalls(t, "unpin")
				if a.player.miniMode || !a.player.fullScreen || !m.playerMiniWasMaximized {
					t.Fatal("fullscreen discarded the pre-mini maximize state")
				}
			}
			switch {
			case tc.closeWindow:
				m.handlePlayerWindowClosing(win)
				native.expectCalls(t, "minimum size", "set bounds", "unpin", "invalidate")
			case tc.returnToMini:
				m.pendingMiniAfterFullScreenExit = true
				native.fullScreen = false
				m.handlePlayerLeaveFullScreen(win)
				native.expectCalls(t, "bounds", "minimum size", "set bounds", "pin", "invalidate")
				if !a.player.miniMode || a.player.fullScreen || !m.playerMiniWasMaximized || m.playerMiniSavedBounds != normal {
					t.Fatal("returning to Mini after fullscreen replaced the saved maximize state or bounds")
				}
				m.exitPlayerMiniMode(win)
				native.expectCalls(t, "minimum size", "set bounds", "unpin", "maximize", "invalidate")
			case tc.enterFullScreen:
				native.fullScreen = false
				m.handlePlayerLeaveFullScreen(win)
				native.expectCalls(t, "minimum size", "set bounds", "unpin", "maximize", "invalidate")
			default:
				m.exitPlayerMiniMode(win)
				native.expectCalls(t, "minimum size", "set bounds", "unpin", "maximize", "invalidate")
			}
			if a.player.miniMode || a.player.pinned || m.playerMiniWasMaximized || m.playerMiniHasBounds ||
				native.maximized == tc.closeWindow || native.bounds != normal {
				t.Fatalf("invalid restored state: mini=%v, maximized=%v, saved maximize=%v, bounds=%+v",
					a.player.miniMode, native.maximized, m.playerMiniWasMaximized, native.bounds)
			}
		})
	}
}

type wave26MiniWindow struct {
	bounds, normal        mygo.Rectangle
	maximized, fullScreen bool
	deferUnmaximize       bool
	calls                 []string
}

func (w *wave26MiniWindow) Bounds() mygo.Rectangle {
	w.calls = append(w.calls, "bounds")
	return w.bounds
}

func (w *wave26MiniWindow) IsFullScreen() bool { return w.fullScreen }
func (w *wave26MiniWindow) IsMaximized() bool  { return w.maximized }

func (w *wave26MiniWindow) Unmaximize() {
	w.calls = append(w.calls, "unmaximize")
	if !w.deferUnmaximize {
		w.finishUnmaximize()
	}
}

func (w *wave26MiniWindow) finishUnmaximize() {
	w.maximized = false
	w.bounds = w.normal
}

func (w *wave26MiniWindow) Maximize() {
	w.calls = append(w.calls, "maximize")
	w.maximized = true
}

func (w *wave26MiniWindow) SetMinimumSize(int, int) { w.calls = append(w.calls, "minimum size") }

func (w *wave26MiniWindow) SetBounds(bounds mygo.Rectangle) {
	w.calls = append(w.calls, "set bounds")
	w.bounds = bounds
}

func (w *wave26MiniWindow) SetSize(width, height int) {
	w.calls = append(w.calls, "set size")
	w.bounds.Width, w.bounds.Height = width, height
}

func (w *wave26MiniWindow) SetAlwaysOnTop(pinned bool) {
	if pinned {
		w.calls = append(w.calls, "pin")
	} else {
		w.calls = append(w.calls, "unpin")
	}
}

func (w *wave26MiniWindow) Invalidate() { w.calls = append(w.calls, "invalidate") }

func (w *wave26MiniWindow) expectCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(w.calls, want) {
		t.Fatalf("native calls = %v, want %v", w.calls, want)
	}
	w.calls = nil
}

func (w *wave26MiniWindow) expectFirstCall(t *testing.T, want string) {
	t.Helper()
	if len(w.calls) == 0 || w.calls[0] != want {
		t.Fatalf("native calls = %v, want first call %q", w.calls, want)
	}
	w.calls = w.calls[1:]
}

func TestWave26LaneBRenamedASRPreferencePersistsWithQueuedRestore(t *testing.T) {
	a := &app{store: openMemoryStore(t)}
	previous := model.Channel{model.KeyName: "Before", model.KeyURL: "https://example.test/news"}
	current := model.Channel{model.KeyName: "After", model.KeyURL: previous.URL()}
	a.channelASRModelMap = map[string]string{previous.Key(): "english"}
	finish, err := a.beginUIStoreWrite("")
	if err != nil {
		t.Fatal(err)
	}
	defer finish()

	restoreDone := make(chan struct{})
	go func() {
		a.storeRestoreMu.Lock()
		a.storeRestoreMu.Unlock()
		close(restoreDone)
	}()

	// The outer read lock is still held. A failed probe proves the writer
	// has queued and would reject an independent nested read lock.
	const timeout = 3 * time.Second
	deadline := time.Now().Add(timeout)
	for a.storeRestoreMu.TryRLock() {
		a.storeRestoreMu.RUnlock()
		if time.Now().After(deadline) {
			t.Fatal("restore writer did not queue")
		}
		runtime.Gosched()
	}

	a.preserveRenamedChannelASR("", previous, current)
	select {
	case <-restoreDone:
		t.Fatal("the nested write released the outer restore lock")
	default:
	}
	finish()
	select {
	case <-restoreDone:
	case <-time.After(timeout):
		t.Fatal("restore writer could not acquire the lock after the outer write finished")
	}
	if !a.waitStoreWrites(timeout) {
		t.Fatal("the store write tracker did not drain")
	}

	raw, found, err := a.store.GetSetting(kvKeyChannelASRModels)
	if err != nil || !found {
		t.Fatalf("renamed ASR preferences were not saved: found=%v, error %v", found, err)
	}
	var saved map[string]string
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		t.Fatal(err)
	}
	if saved[current.Key()] != "english" || saved[previous.Key()] != "english" {
		t.Errorf("saved ASR preferences = %v, want the override under both channel keys", saved)
	}
}

func TestWave26LaneBPreferenceWriteRespectsStoreBarriers(t *testing.T) {
	for _, barrier := range wave19LaneAStoreBarriers {
		t.Run(barrier.name, func(t *testing.T) {
			a := &app{store: openMemoryStore(t)}
			barrier.block(t, a)
			a.persistChannelPreferenceMap(kvKeyChannelASRModels, map[string]string{"channel": "english"})
			if value, found, err := a.store.GetSetting(kvKeyChannelASRModels); found || err != nil {
				t.Errorf("blocked preference write: value=%q, found=%v, error=%v", value, found, err)
			}
		})
	}
}
