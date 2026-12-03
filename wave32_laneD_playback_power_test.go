package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"github.com/egoist/mygo/ui"
)

func TestWave32LaneDQuickPlayProbeAfterLocalDrop(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nsegment.ts\n")
	}))
	defer server.Close()
	a := newTestAppWithStore(t)
	jobs := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	a.quickPlayURL = server.URL + "/stream"
	a.submitQuickPlayNetwork()
	if !a.quickLinkProbeSnapshot().checking {
		t.Fatalf("probe did not start: %s", a.quickPlayError)
	}
	ch, _, ok := buildDroppedLocalVideoChannel(filepath.Join(t.TempDir(), "movie.mp4"))
	if !ok {
		t.Fatal("could not build dropped channel")
	}
	openDroppedLocalVideo(a, ch, []model.Channel{ch}, 0)
	reqID := a.player.loadReqID
	drainDispatchUntil(t, jobs, 3*time.Second, func() bool { return !a.quickLinkProbeSnapshot().checking })
	if a.player.channel.URL() != ch.URL() || a.player.loadReqID != reqID || len(a.quickPlayHistory) != 0 || a.quickPlayError != "" {
		t.Fatalf("after probe: player=%q request=%d (want %d), history=%d error=%q", a.player.channel.URL(), a.player.loadReqID, reqID, len(a.quickPlayHistory), a.quickPlayError)
	}
}

func TestWave32LaneDSplitDecoderReloadNative(t *testing.T) {
	a := splitNativeTestApp(t)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return newFakeNativePlayerSurface("test-native"), nil })
	s := a.splitState()
	ch := splitNativeTestChannel("movie", 1)
	for i, state := range []string{"playing", "ended"} {
		a.assignSplitSlotChannel(i, "", ch)
		slot := &s.slots[i]
		a.applySplitNativeSnapshot(slot.startID, s.windowGen, slot.nativeSurf, player.BackendSnapshot{
			State: state, PositionSec: 27.5, DurationSec: 60,
		})
	}
	active, ended := &s.slots[0], &s.slots[1]
	oldActive, oldEnded := active.startID, ended.startID
	prev := a.settings
	a.settings.hardwareDecode = !prev.hardwareDecode
	a.splitApplySettings(prev, a.settings)
	if ended.startID != oldEnded {
		t.Error("finished tile restarted on decoder change")
	}
	if active.startID == oldActive {
		t.Fatal("active tile did not reload")
	}
	// Another decoder change can arrive before the new backend reports duration.
	prev = a.settings
	a.settings.autoDeinterlace = !prev.autoDeinterlace
	a.splitApplySettings(prev, a.settings)
	a.applySplitNativeSnapshot(active.startID, s.windowGen, active.nativeSurf, player.BackendSnapshot{State: "ready"})
	if got := active.nativeSurf.(*fakeNativePlayerSurface).seekPos; got != 27.5 {
		t.Fatalf("reloaded native tile sought to %v, want 27.5s", got)
	}
}

func TestWave32LaneDSplitRelayRateAndReload(t *testing.T) {
	a := newTestAppWithStore(t)
	t.Cleanup(a.closeSplitRuntime)
	s := a.splitState()
	var seeked time.Duration
	a.testOpenVideoURL = func(string) (*ui.VideoPlayer, error) {
		return ui.NewVideoPlayer(&recordingSplitWakeDecoder{seeked: &seeked})
	}
	prevHook := splitSlotPlaybackFn
	t.Cleanup(func() { splitSlotPlaybackFn = prevHook })
	splitSlotPlaybackFn = func(a *app, idx int, _ model.Channel) {
		a.finishSplitStartup(s.slots[idx].startID, s.windowGen, &player.Session{}, nil)
	}
	ch := splitNativeTestChannel("movie", 1)
	ch[model.KeyMediaMode] = "vod"
	a.player.rateIdx = 4 // 1.5x in the single player; split tiles ignore it
	a.assignSplitSlotChannel(0, "", ch)
	slot := &s.slots[0]
	if got := slot.vp.Rate(); got != 1 {
		t.Errorf("relay playback rate = %v, want normal 1x for a split tile", got)
	}
	old := slot.vp
	old.Seek(38 * time.Second)
	seeked = 0
	prev := a.settings
	a.settings.autoDeinterlace = !prev.autoDeinterlace
	a.splitApplySettings(prev, a.settings)
	ui.NewTester(func(c *ui.Context) {
		applyAPTVTheme(c, true, "")
		a.renderSplitSlotTile(c, s, 0)
	}, 480, 320)
	if slot.vp == old || seeked != 38*time.Second || slot.wakePosition != 0 {
		t.Fatalf("relay player replaced=%t seek=%v pending=%v", slot.vp != old, seeked, slot.wakePosition)
	}
}

func TestWave32LaneDDesktopWakeVODBeforeDuration(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	ch := model.Channel{model.KeyURL: "https://example.test/movie", model.KeyMediaMode: "vod"}
	a.openPlayerChannel("", ch, nil, nil, 0, true, nil)
	reqID := a.player.loadReqID
	if !a.player.playing || a.effectivePlayerDuration() != 0 {
		t.Fatal("expected a playing VOD awaiting duration")
	}
	system.suspend()
	system.resume()
	if system.resumeTimer != nil {
		system.resumeTimer()
		t.Error("wake scheduled a live reconnect for VOD")
	}
	if a.player.playing || a.player.loadReqID != reqID {
		t.Fatal("VOD did not remain paused on its original load")
	}
}
