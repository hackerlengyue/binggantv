package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/store"
)

func TestWave34LaneBSplitPlaylistPickerProvenance(t *testing.T) {
	a := &app{disableVideoOpen: true}
	t.Cleanup(a.clearPlayerExtra)
	t.Cleanup(a.closeSplitRuntime)
	picked, _, ok := buildDroppedLocalVideoChannel(filepath.Join(t.TempDir(), "picked.mp4"), "en")
	if !ok {
		t.Fatal("local file fixture rejected")
	}
	other := model.Channel{model.KeyURL: filePathToURL(filepath.Join(t.TempDir(), "other.mp4"))}
	a.favorites = []model.Favorite{{Key: picked.Key(), Channel: picked}, {Key: other.Key(), Channel: other}}
	a.openTrustedLocalVideo(picked, []model.Channel{picked}, 0)
	a.seedSplitSlotFromCurrentPlayer()
	s := a.splitState()
	a.swapSplitSlotWithMain(1)
	network := splitNativeTestChannel("Network", 0)
	a.setSplitSlotChannel(&s.slots[0], "", network, 0)
	a.setSplitSlotChannel(&s.slots[2], "", other, 0)
	a.openSplitSlotInPlayer(0)

	expectLocal := func(ch model.Channel, allowed bool) {
		t.Helper()
		if a.player.channel.URL() != ch.URL() || a.player.isLocalFile != allowed || a.player.trustedLocalFile != allowed {
			t.Fatalf("entry %d: url=%q local=%t trusted=%t error=%q", a.player.playlistIdx, a.player.channel.URL(), a.player.isLocalFile, a.player.trustedLocalFile, a.player.loadErr)
		}
		if !allowed && a.player.loadErr != a.trPlayer(remoteLocalPlaybackError) {
			t.Fatalf("expected local origin refusal, got %q", a.player.loadErr)
		}
	}
	a.switchPlayerChannel(1, false)
	expectLocal(picked, true)
	a.switchPlayerChannel(1, false)
	expectLocal(other, false)
	a.switchPlayerChannel(-1, false)
	expectLocal(picked, true)
	a.openPlayerChannel("", network, []model.Channel{network, picked}, nil, 0, true, nil)
	a.switchPlayerChannel(1, false)
	expectLocal(picked, false)
}

func TestWave34LaneBSplitOnlineRestartsRouteAndEngineRetries(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	t.Cleanup(a.closeSplitRuntime)
	a.settings.defaultPlayer = "系统播放器"
	a.settings.enhancedSystemPlayer = true
	ch := splitNativeTestChannel("Primary", 0)
	backup := splitNativeTestChannel("Backup", 1)
	ch.SetSubChannels([]model.Channel{backup})
	s := a.splitState()
	a.setSplitSlotChannel(&s.slots[0], "", splitNativeTestChannel("Audible", 2), 0)
	audible := newFakeNativePlayerSurface("test-native")
	s.slots[0].nativeSurf = audible
	s.activeSlot = 0
	a.setSplitSlotChannel(&s.slots[1], "", ch, 0)
	slot := &s.slots[1]
	type attempt struct {
		route int
		alt   bool
	}
	var attempts []attempt
	online := false
	prev := splitSlotPlaybackFn
	t.Cleanup(func() { splitSlotPlaybackFn = prev })
	splitSlotPlaybackFn = func(a *app, idx int, route model.Channel) {
		attempts = append(attempts, attempt{slot.activeRoute, slot.triedAltEngine})
		if online && route.URL() == ch.URL() {
			slot.loading = false
			return
		}
		a.handleSplitSlotFailure(idx, "hls-proxy", "connection reset")
	}
	system.network(mygo.NetworkStatus{})
	a.startSlotPlayback(1)
	if slot.errMsg == "" || slot.routeFailoverHops != 1 || !slot.triedAltEngine {
		t.Fatalf("outage failed to exhaust both routes/engines: %v", attempts)
	}
	attempts = nil
	online = true
	system.network(mygo.NetworkStatus{Online: true})
	want := []attempt{{1, false}, {1, true}, {0, false}}
	if !slices.Equal(attempts, want) || slot.errMsg != "" || slot.loading {
		t.Fatalf("recovery attempts=%v error=%q loading=%t", attempts, slot.errMsg, slot.loading)
	}
	if s.activeSlot != 0 || splitNativeFakeMuted(audible) || !a.slotMuted(1) {
		t.Fatal("recovery changed the split audio owner")
	}
}

func TestWave34LaneBSplitNativeHLSSlidingWindow(t *testing.T) {
	for _, state := range []string{"ended", "playing", "finite"} {
		t.Run(state, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\none.ts\n")
				if state == "finite" {
					io.WriteString(w, "#EXT-X-ENDLIST\n")
				}
			}))
			defer srv.Close()
			a := splitNativeTestApp(t)
			surface := newFakeNativePlayerSurface("test-native")
			installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return surface, nil })
			queue := make(chan func(), 8)
			a.dispatchFn = func(fn func()) { queue <- fn }
			runDispatch := func() {
				t.Helper()
				select {
				case fn := <-queue:
					fn()
				case <-time.After(5 * time.Second):
					t.Fatal("missing split UI dispatch")
				}
			}
			ch := model.Channel{model.KeyURL: srv.URL + "/stream.m3u8"}
			a.assignSplitSlotChannel(1, "", ch)
			s := a.splitState()
			snap := player.BackendSnapshot{State: state, DurationSec: 36, PositionSec: 6}
			if state == "finite" {
				snap.State = "ended"
			}
			surface.emit(snap)
			runDispatch()
			a.swapSplitSlotWithMain(1)
			slot := &s.slots[0]
			startID := slot.startID
			runDispatch()
			finite := state == "finite"
			if splitSlotFinite(slot) != finite {
				t.Fatalf("finite=%t for %s playlist", splitSlotFinite(slot), state)
			}
			a.finishSplitNativeHLSProbe(startID, s.windowGen+1, finite)
			a.finishSplitNativeHLSProbe(startID+1, s.windowGen, finite)
			if splitSlotFinite(slot) != finite || s.slots[1].nativeHLS != nativeHLSUnknown {
				t.Fatal("stale probe result changed the classification")
			}
			now := time.Now()
			a.reapSplitSlotRuntimeFailures(s, now, false)
			if state == "playing" {
				a.reapSplitSlotRuntimeFailures(s, now.Add(nativeLiveStallTimeout+time.Second), false)
			}
			if (slot.startID == startID) != finite || (!finite && slot.liveReconnects != 1) {
				t.Fatalf("watchdog restart for %s: same start=%t reconnects=%d", state, slot.startID == startID, slot.liveReconnects)
			}
		})
	}
}

func TestWave34LaneBFusionCalibrationSaveFailure(t *testing.T) {
	a := newWave21LaneBPlayer(t)
	a.settings.language = "en"
	ch := a.player.channel
	ch[model.KeyFusionVideo] = ch.URL()
	ch[model.KeyFusionAudio] = "https://example.test/audio"
	healthy := a.store
	closed, err := store.Open(filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err = closed.Close(); err != nil {
		t.Fatal(err)
	}
	a.store = closed
	defer func() { a.store = healthy }()
	if err = a.saveFusionCalibrationOffset(); err == nil {
		t.Fatal("SQLite write error was discarded")
	}
	a.openFusionCalibration()
	ex := a.playerExtra()
	ex.fusionCalDraftMs = 175
	overlay := ui.NewTester(a.renderFusionCalibrationOverlay, 800, 600)
	save := a.trPlayer("保存 (Enter)")
	if err = overlay.Click(save); err != nil {
		t.Fatal(err)
	}
	overlay.Frame()
	message := ex.fusionCalSaveErr
	if !strings.HasPrefix(message, "Failed to save: ") || !overlay.HasText(message) || !ex.fusionCalOpen || ex.fusionCalDraftMs != 175 {
		t.Fatalf("failed overlay save: open=%t draft=%d message=%q texts=%v", ex.fusionCalOpen, ex.fusionCalDraftMs, message, overlay.Texts())
	}
	a.store = healthy
	if err = overlay.Click(save); err != nil {
		t.Fatal(err)
	}
	cal, ok, err := healthy.GetFusionCalibration(a.activeRouteFusionCalibrationKey(ch))
	if err != nil || !ok || cal.AudioDelayMs != 175 || ex.fusionCalOpen || ex.fusionCalSaveErr != "" {
		t.Fatalf("retry: saved=%+v ok=%t err=%v open=%t message=%q", cal, ok, err, ex.fusionCalOpen, ex.fusionCalSaveErr)
	}
	a.store = closed
	drawer := ui.NewTester(func(c *ui.Context) { a.renderPlayerInfoBody(c, true) }, 800, 1000)
	if err = drawer.Click(a.trPlayer("归零")); err != nil {
		t.Fatal(err)
	}
	drawer.Frame()
	if !drawer.HasText(message) {
		t.Fatalf("drawer save error missing: %v", drawer.Texts())
	}
	a.store = healthy
	if err = drawer.Click(a.trPlayer("归零")); err != nil {
		t.Fatal(err)
	}
	drawer.Frame()
	if drawer.HasText(message) || ex.fusionCalSaveErr != "" {
		t.Fatal("drawer reset retained save error")
	}
}
