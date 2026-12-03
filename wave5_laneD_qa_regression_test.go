package main

import (
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

type splitAudioHandoffSurface struct {
	*fakeNativePlayerSurface
	mutedAtSubscribe bool
}

func (s *splitAudioHandoffSurface) Open(req player.BackendOpenRequest) error {
	s.SetMuted(req.Muted)
	return s.fakeNativePlayerSurface.Open(req)
}

func (s *splitAudioHandoffSurface) OnUpdate(fn func(player.BackendSnapshot)) io.Closer {
	s.mutedAtSubscribe = splitNativeFakeMuted(s.fakeNativePlayerSurface)
	return s.fakeNativePlayerSurface.OnUpdate(fn)
}

func TestSplitNewNativeTileClaimsAudioFromPlayingMain(t *testing.T) {
	a := splitNativeTestApp(t)
	main := newFakeNativePlayerSurface("test-native")
	a.player.nativeSurf, a.player.nativeActive = main, true
	a.player.playing, a.player.muted = true, false
	tile := &splitAudioHandoffSurface{fakeNativePlayerSurface: newFakeNativePlayerSurface("test-native")}
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return tile, nil })

	a.assignSplitSlotChannel(0, "", splitNativeTestChannel("New native tile", 1))
	if !tile.openReq.Muted {
		t.Fatal("new tile must open muted while the main player is audible")
	}
	if tile.mutedAtSubscribe || splitNativeFakeMuted(tile.fakeNativePlayerSurface) || !splitNativeFakeMuted(main) || !a.player.muted {
		t.Fatalf("audio handoff failed: tile muted at subscription=%t, tile muted=%t, main muted=%t",
			tile.mutedAtSubscribe, splitNativeFakeMuted(tile.fakeNativePlayerSurface), splitNativeFakeMuted(main))
	}
}

func TestSplitRelayEndedVODReleasesAudioWakeLockAndSkipsResume(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	t.Cleanup(a.closeSplitRuntime)
	s := a.splitState()
	ch := splitNativeTestChannel("Finite relay", 2)
	ch[model.KeyMediaMode] = "vod"
	slot := &s.slots[0]
	a.setSplitSlotChannel(slot, "", ch, 0)
	vp, err := ui.NewVideoPlayer(&round58SplitDecoder{})
	if err != nil {
		t.Fatal(err)
	}
	slot.vp, slot.relaySess, slot.startID = vp, &player.Session{}, nextSplitStartID()
	vp.Play()
	a.syncDesktopDisplayAwake()
	if !splitSlotAudible(s, 0) || system.awake != 1 {
		t.Fatal("playing relay tile should own audio and the wake lock")
	}

	// Seek past the last frame to deliver the decoder's EOF synchronously.
	vp.Seek(vp.Duration())
	if !splitSlotEnded(slot) || slot.relayEnded {
		t.Fatal("expected decoder EOF before the relay health check")
	}
	if splitSlotAudible(s, 0) || splitSlotActivelyPlaying(slot) || a.pauseSplitSlotsForSuspend() {
		t.Fatal("completed relay VOD remained audible, active, or eligible for wake resume")
	}
	if a.handleSplitRelayTerminal(0, slot, false) || system.awake != 0 || system.released != 1 {
		t.Fatalf("finite relay EOF should release the wake lock: awake=%d, releases=%d", system.awake, system.released)
	}
}

func TestSplitNativeEndedVODReleasesWakeLock(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	t.Cleanup(a.closeSplitRuntime)
	s := a.splitState()
	ch := splitNativeTestChannel("Finite native", 3)
	ch[model.KeyMediaMode] = "vod"
	slot := &s.slots[0]
	a.setSplitSlotChannel(slot, "", ch, 0)
	surf := newFakeNativePlayerSurface("test-native")
	slot.nativeSurf, slot.startID = surf, nextSplitStartID()
	a.applySplitNativeSnapshot(slot.startID, s.windowGen, surf, player.BackendSnapshot{State: "playing", DurationSec: 60})
	a.syncDesktopDisplayAwake()
	if system.awake != 1 {
		t.Fatal("native VOD should hold the wake lock while playing")
	}
	ended := player.BackendSnapshot{State: "ended", DurationSec: 60, PositionSec: 60}
	a.applySplitNativeSnapshot(slot.startID, s.windowGen, surf, ended)
	a.applySplitNativeSnapshot(slot.startID, s.windowGen, surf, ended)
	if !splitSlotEnded(slot) || system.awake != 0 || system.released != 1 {
		t.Fatalf("native EOF did not release the wake lock exactly once: awake=%d, releases=%d", system.awake, system.released)
	}
}

func TestWave5LaneDAllRouteSetupFailuresConvergeOnce(t *testing.T) {
	const routeCount = 257
	ch := splitNativeTestChannel("Invalid proxy playlist", 0)
	routes := make([]model.Channel, routeCount-1)
	for i := range routes {
		routes[i] = splitNativeTestChannel(fmt.Sprintf("Alternate %d", i+1), i+1)
	}
	ch.SetSubChannels(routes)
	cfg := &model.Config{ID: "invalid-proxy", ProxyID: "missing-proxy"}
	a := &app{
		configs:          []*model.Config{cfg},
		settings:         uiSettings{enableEPG: true, language: "简体中文"},
		enableAutoProbes: true,
		epgMgr:           epg.NewManager("", time.Hour),
		dispatchFn:       func(fn func()) { fn() },
	}
	t.Cleanup(a.closeSplitRuntime)

	t.Run("main player", func(t *testing.T) {
		a.player.channel, a.player.configID, a.player.playing = ch, cfg.ID, true
		a.player.epgResult = &epg.LookupResult{}
		reqID, epgReqID := a.player.loadReqID, a.player.epgReqID
		a.startPlayerPlayback()
		if a.player.activeRoute != routeCount-1 || a.player.loading || a.player.playing || !strings.Contains(a.player.loadErr, "代理配置无效") {
			t.Fatalf("terminal state: route=%d loading=%t playing=%t error=%q",
				a.player.activeRoute, a.player.loading, a.player.playing, a.player.loadErr)
		}
		if got := a.player.loadReqID - reqID; got != 2 {
			t.Errorf("playback generation advanced %d times, want one detach and one terminal failure", got)
		}
		if got := a.player.epgReqID - epgReqID; got != 1 || !a.playerExtra().lastLiveEPGRequest.IsZero() {
			t.Errorf("EPG generation advanced %d times, last lookup=%v", got, a.playerExtra().lastLiveEPGRequest)
		}
	})

	t.Run("split slot", func(t *testing.T) {
		starts := atomic.LoadUint64(&splitStartIDSeq)
		a.assignSplitSlotChannel(0, cfg.ID, ch)
		slot := &a.splitState().slots[0]
		if slot.activeRoute != routeCount-1 || slot.loading || slot.startID != 0 || !strings.Contains(slot.errMsg, "代理配置无效") {
			t.Fatalf("terminal state: route=%d loading=%t startID=%d error=%q",
				slot.activeRoute, slot.loading, slot.startID, slot.errMsg)
		}
		if got := atomic.LoadUint64(&splitStartIDSeq) - starts; got != 0 {
			t.Errorf("invalid routes allocated %d playback startups", got)
		}
	})
}

func TestWave5LaneDStableBackupReopensPrimary(t *testing.T) {
	channel := splitNativeTestChannel("Primary", 10)
	backup := splitNativeTestChannel("Backup", 11)
	channel.SetSubChannels([]model.Channel{backup})
	failed := player.BackendSnapshot{State: "failed", Error: "HTTP error 404", HTTPStatus: 404}
	playing := player.BackendSnapshot{State: "playing", PositionSec: 20, Width: 640, Height: 360}

	t.Run("main native", func(t *testing.T) {
		a := splitNativeTestApp(t)
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return newFakeNativePlayerSurface("test-native"), nil })
		a.openPlayerChannelBuiltin("", channel, nil, nil, 0, true, nil, false, playerStartPoint{})
		update := func(snap player.BackendSnapshot) {
			t.Helper()
			if !a.hasNativePlayer() {
				t.Fatalf("route %d has no native player: %q", a.player.activeRoute, a.player.loadErr)
			}
			a.applyNativeSnapshot(a.player.nativeSurf, a.player.loadReqID, snap)
		}
		update(failed)
		if a.player.activeRoute != 1 || a.playerExtra().routeFailoverHops != 1 {
			t.Fatal("main player did not switch to the backup with one hop consumed")
		}
		update(player.BackendSnapshot{State: "buffering"})
		update(player.BackendSnapshot{State: "playing"})
		if a.playerExtra().routeFailoverHops != 1 {
			t.Fatal("main player reset the hop budget before playback produced output")
		}
		update(playing)
		update(failed)
		if a.player.activeRoute != 0 || !a.hasNativePlayer() || a.player.loadErr != "" {
			t.Fatalf("main player did not wrap to primary: route=%d error=%q", a.player.activeRoute, a.player.loadErr)
		}
	})

	t.Run("split native", func(t *testing.T) {
		a := splitNativeTestApp(t)
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return newFakeNativePlayerSurface("test-native"), nil })
		a.assignSplitSlotChannel(0, "", channel)
		s := a.splitState()
		slot := &s.slots[0]
		update := func(snap player.BackendSnapshot) {
			t.Helper()
			if slot.nativeSurf == nil {
				t.Fatalf("route %d has no native player: %q", slot.activeRoute, slot.errMsg)
			}
			a.applySplitNativeSnapshot(slot.startID, s.windowGen, slot.nativeSurf, snap)
		}
		update(failed)
		if slot.activeRoute != 1 || slot.routeFailoverHops != 1 {
			t.Fatal("split slot did not switch to the backup with one hop consumed")
		}
		update(player.BackendSnapshot{State: "buffering"})
		update(player.BackendSnapshot{State: "playing"})
		if slot.routeFailoverHops != 1 {
			t.Fatal("split slot reset the hop budget before playback produced output")
		}
		update(playing)
		update(failed)
		if slot.activeRoute != 0 || slot.nativeSurf == nil || slot.errMsg != "" {
			t.Fatalf("split slot did not wrap to primary: route=%d error=%q", slot.activeRoute, slot.errMsg)
		}
	})

	t.Run("relay", func(t *testing.T) {
		t.Run("main player", func(t *testing.T) {
			a, _ := newDesktopMediaPowerTestApp(t)
			a.openPlayerChannelBuiltin("", channel, nil, nil, 0, true, nil, false, playerStartPoint{})
			a.player.loadErr = failed.Error
			a.handlePlaybackFailure(a.player.loadReqID)
			if a.player.activeRoute != 1 || a.playerExtra().routeFailoverHops != 1 {
				t.Fatal("main player did not switch to the backup")
			}
			vp, err := ui.NewVideoPlayer(&round58SplitDecoder{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(vp.Close)
			a.attachVideoPlayer(vp, nil, &player.Session{}, nil, backup.URL(), "", nil, "", false, false, a.player.loadReqID)
			tester := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
			tester.Advance(time.Second)
			tester.Frame()
			a.player.loadErr = failed.Error
			a.handlePlaybackFailure(a.player.loadReqID)
			if a.player.activeRoute != 0 || a.player.loadErr != "" {
				t.Fatalf("main relay did not wrap to primary: route=%d error=%q", a.player.activeRoute, a.player.loadErr)
			}
		})

		t.Run("split slot", func(t *testing.T) {
			a := &app{disableVideoOpen: true}
			t.Cleanup(a.closeSplitRuntime)
			a.testOpenVideoURL = func(string) (*ui.VideoPlayer, error) {
				return ui.NewVideoPlayer(&round58SplitDecoder{})
			}
			s := a.splitState()
			prior := splitSlotPlaybackFn
			t.Cleanup(func() { splitSlotPlaybackFn = prior })
			splitSlotPlaybackFn = func(a *app, idx int, _ model.Channel) {
				a.finishSplitStartup(s.slots[idx].startID, s.windowGen, &player.Session{}, nil)
			}
			a.assignSplitSlotChannel(0, "", channel)
			a.failSplitSlotRoute(0, failed.Error)
			slot := &s.slots[0]
			if slot.activeRoute != 1 || slot.routeFailoverHops != 1 || slot.vp == nil {
				t.Fatal("split slot did not attach the backup relay")
			}
			a.handleSplitRelayTerminal(0, slot, false)
			a.failSplitSlotRoute(0, failed.Error)
			if slot.activeRoute != 0 || slot.vp == nil || slot.errMsg != "" {
				t.Fatalf("split relay did not wrap to primary: route=%d error=%q", slot.activeRoute, slot.errMsg)
			}
		})
	})
}
