package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/browser"
	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/player"
	"binggantv/internal/preview"
)

func round12SampleJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg encode: %v", err)
	}
	return buf.Bytes()
}

func round12ThumbDiskName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:12]) + ".jpg"
}

func TestPreviewCachedThumbnailHDFilterAfterRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fake-ffmpeg helper is unix-only")
	}

	t.Run("persisted_1080p_survives_restart_without_reprobing", func(t *testing.T) {
		dir := t.TempDir()
		cacheDir := filepath.Join(dir, "cache")
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			t.Fatal(err)
		}
		framePath := filepath.Join(dir, "frame.jpg")
		if err := os.WriteFile(framePath, round12SampleJPEG(t, 360, 202, color.RGBA{R: 25, G: 110, B: 200, A: 255}), 0o600); err != nil {
			t.Fatal(err)
		}
		captureFFmpeg := filepath.Join(dir, "capture-ffmpeg")
		if err := os.WriteFile(captureFFmpeg, []byte(`#!/bin/sh
for output do :; done
echo 'Stream #0:0: Video: h264, yuv420p, 1920x1080, 30 fps' >&2
cp "$(dirname "$0")/frame.jpg" "$output"
`), 0o700); err != nil {
			t.Fatal(err)
		}

		cfg := &model.Config{ID: "hd-restart", Channels: []model.Channel{
			{model.KeyName: "Restart HD", model.KeyURL: "http://127.0.0.1:1/hd.ts"},
		}}
		cfg.NormalizeDefaults()

		// Session 1: capture 1080p thumbnail into disk cache.
		a1 := newApp()
		a1.previewMgr = preview.NewManager(cacheDir, captureFFmpeg, 1, 5*time.Second)
		updates1 := make(chan func(), 16)
		a1.dispatchFn = func(fn func()) { updates1 <- fn }
		a1.enableAutoProbes = true
		a1.setConfigs([]*model.Config{cfg})
		key := a1.channelProbeCacheKey(cfg, cfg.Channels[0])
		a1.pagesExtra().homeFilterMask = homeFilterHD
		a1.homeChannelsProjection(cfg)
		drainDispatchUntil(t, updates1, 6*time.Second, func() bool {
			meta, ok := a1.previewMgr.GetStreamMeta(key)
			return ok && meta.Height == 1080
		})
		_ = a1.previewMgr.Wait(context.Background())
		a1.shutdown()

		// Session 2: reopen cache with an ffmpeg that records any unexpected invocation.
		calledMarker := filepath.Join(dir, "ffmpeg-called")
		forbidFFmpeg := filepath.Join(dir, "forbid-ffmpeg")
		if err := os.WriteFile(forbidFFmpeg, []byte("#!/bin/sh\necho called > \""+calledMarker+"\"\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}

		a2 := newApp()
		defer a2.shutdown()
		a2.previewMgr = preview.NewManager(cacheDir, forbidFFmpeg, 1, 5*time.Second)
		updates2 := make(chan func(), 16)
		a2.dispatchFn = func(fn func()) { updates2 <- fn }
		a2.enableAutoProbes = true
		a2.setConfigs([]*model.Config{cfg})

		warmed := make(chan struct{}, 1)
		if !a2.previewMgr.RequestDiskWarmup(key, func() {
			select {
			case warmed <- struct{}{}:
			default:
			}
		}) {
			t.Fatal("expected disk warmup to be scheduled after restart")
		}
		select {
		case <-warmed:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for disk warmup")
		}

		a2.pagesExtra().homeFilterMask = homeFilterHD
		proj := a2.homeChannelsProjection(cfg)
		if len(proj.items) != 1 || proj.items[0].Name() != "Restart HD" {
			t.Fatalf("HD filter after restart returned %d items, want Restart HD immediately", len(proj.items))
		}
		_ = a2.previewMgr.Wait(context.Background())
		if _, err := os.Stat(calledMarker); !os.IsNotExist(err) {
			t.Fatal("persisted 1080p thumbnail unexpectedly triggered FFmpeg re-probe after restart")
		}
	})

	t.Run("legacy_image_only_thumbnail_recovers_dimensions_without_blanking", func(t *testing.T) {
		dir := t.TempDir()
		cacheDir := filepath.Join(dir, "cache")
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			t.Fatal(err)
		}
		frameBytes := round12SampleJPEG(t, 360, 202, color.RGBA{R: 180, G: 70, B: 30, A: 255})
		framePath := filepath.Join(dir, "frame.jpg")
		if err := os.WriteFile(framePath, frameBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		cfg := &model.Config{ID: "hd-legacy", Channels: []model.Channel{
			{model.KeyName: "Legacy HD", model.KeyURL: "http://127.0.0.1:1/legacy.ts"},
		}}
		cfg.NormalizeDefaults()

		// Pre-populate legacy disk cache file (plain JPEG with no embedded dimensions).
		probeKeyApp := newApp()
		key := probeKeyApp.channelProbeCacheKey(cfg, cfg.Channels[0])
		probeKeyApp.shutdown()
		if err := os.WriteFile(filepath.Join(cacheDir, round12ThumbDiskName(key)), frameBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		startedFile := filepath.Join(dir, "probe-started")
		releaseFile := filepath.Join(dir, "probe-release")
		gatedFFmpeg := filepath.Join(dir, "gated-ffmpeg")
		script := "#!/bin/sh\n" +
			"for output do :; done\n" +
			"echo started > \"" + startedFile + "\"\n" +
			"while [ ! -f \"" + releaseFile + "\" ]; do sleep 0.01; done\n" +
			"echo 'Stream #0:0: Video: h264, yuv420p, 1920x1080, 30 fps' >&2\n" +
			"cp \"" + framePath + "\" \"$output\"\n"
		if err := os.WriteFile(gatedFFmpeg, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}

		a := newApp()
		defer a.shutdown()
		a.previewMgr = preview.NewManager(cacheDir, gatedFFmpeg, 1, 5*time.Second)
		updates := make(chan func(), 32)
		a.dispatchFn = func(fn func()) { updates <- fn }
		a.enableAutoProbes = true
		a.setConfigs([]*model.Config{cfg})

		// Warm legacy thumbnail into memory before enabling HD filter.
		warmed := make(chan struct{}, 1)
		if !a.previewMgr.RequestDiskWarmup(key, func() {
			select {
			case warmed <- struct{}{}:
			default:
			}
		}) {
			t.Fatal("expected legacy thumbnail warmup to schedule")
		}
		select {
		case <-warmed:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out warming legacy thumbnail")
		}
		if img, ok := a.previewMgr.GetMemoryThumbnail(key); !ok || img == nil {
			t.Fatal("legacy thumbnail was not warmed into memory")
		}

		// Enable HD filter: probe must launch while existing warmed image stays visible.
		a.pagesExtra().homeFilterMask = homeFilterHD
		_ = a.homeChannelsProjection(cfg)

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(startedFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(startedFile); err != nil {
			t.Fatal("legacy warmed thumbnail did not trigger a metadata probe under HD filter")
		}
		if img, ok := a.previewMgr.GetMemoryThumbnail(key); !ok || img == nil {
			t.Fatal("warmed thumbnail was blanked out while metadata probe was running")
		}

		// Release probe and verify channel appears under HD filter once 1920x1080 arrives.
		if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
			t.Fatal(err)
		}
		drainDispatchUntil(t, updates, 6*time.Second, func() bool {
			meta, ok := a.previewMgr.GetStreamMeta(key)
			return ok && meta.Width == 1920 && meta.Height == 1080
		})
		proj := a.homeChannelsProjection(cfg)
		if len(proj.items) != 1 || proj.items[0].Name() != "Legacy HD" {
			t.Fatalf("HD filter after legacy metadata recovery returned %d items, want Legacy HD", len(proj.items))
		}
	})

	t.Run("legacy_stream_without_dimensions_probes_only_once", func(t *testing.T) {
		dir := t.TempDir()
		cacheDir := filepath.Join(dir, "cache")
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			t.Fatal(err)
		}
		frameBytes := round12SampleJPEG(t, 360, 202, color.RGBA{R: 90, G: 90, B: 90, A: 255})
		framePath := filepath.Join(dir, "frame.jpg")
		if err := os.WriteFile(framePath, frameBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := &model.Config{ID: "hd-nodim", Channels: []model.Channel{
			{model.KeyName: "NoDim Stream", model.KeyURL: "http://127.0.0.1:1/nodim.ts"},
		}}
		cfg.NormalizeDefaults()

		probeKeyApp := newApp()
		key := probeKeyApp.channelProbeCacheKey(cfg, cfg.Channels[0])
		probeKeyApp.shutdown()
		if err := os.WriteFile(filepath.Join(cacheDir, round12ThumbDiskName(key)), frameBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		countFile := filepath.Join(dir, "probe-count")
		noDimFFmpeg := filepath.Join(dir, "nodim-ffmpeg")
		script := "#!/bin/sh\n" +
			"for output do :; done\n" +
			"echo x >> \"" + countFile + "\"\n" +
			"cp \"" + framePath + "\" \"$output\"\n"
		if err := os.WriteFile(noDimFFmpeg, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}

		a := newApp()
		defer a.shutdown()
		a.previewMgr = preview.NewManager(cacheDir, noDimFFmpeg, 1, 5*time.Second)
		updates := make(chan func(), 32)
		a.dispatchFn = func(fn func()) { updates <- fn }
		a.enableAutoProbes = true
		a.setConfigs([]*model.Config{cfg})

		if _, ok := a.previewMgr.GetThumbnail(key); !ok {
			t.Fatal("failed to load legacy thumbnail")
		}
		a.pagesExtra().homeFilterMask = homeFilterHD
		_ = a.homeChannelsProjection(cfg)
		drainDispatchUntil(t, updates, 5*time.Second, func() bool {
			return !a.previewMgr.NeedsMetadataProbe(key)
		})
		_ = a.previewMgr.Wait(context.Background())

		// Force repeated projection rebuilds and confirm no second probe runs.
		a.pagesExtra().homeProjOK = false
		_ = a.homeChannelsProjection(cfg)
		a.pagesExtra().homeProjOK = false
		_ = a.homeChannelsProjection(cfg)
		_ = a.previewMgr.Wait(context.Background())

		rawCount, err := os.ReadFile(countFile)
		if err != nil {
			t.Fatalf("read probe count: %v", err)
		}
		if lines := len(strings.Fields(string(rawCount))); lines != 1 {
			t.Fatalf("dimension-less legacy stream was probed %d times, want 1", lines)
		}
	})
}

func TestSplitFinalFiniteClipRestoresMainPlayerAudio(t *testing.T) {
	newMainPlayingApp := func(t *testing.T, mainInitiallyMuted bool) (*app, *fakeNativePlayerSurface) {
		t.Helper()
		a := splitNativeTestApp(t)
		mainSurf := newFakeNativePlayerSurface("main-native")
		mainCh := splitNativeTestChannel("Main Live", 0)
		a.player.channel = mainCh
		a.player.nativeActive = true
		a.player.nativeSurf = mainSurf
		a.player.playing = true
		a.player.muted = mainInitiallyMuted
		mainSurf.SetMuted(mainInitiallyMuted)
		return a, mainSurf
	}

	finiteChannel := func(name string, n int) model.Channel {
		ch := splitNativeTestChannel(name, n)
		ch[model.KeyMediaMode] = "vod"
		ch[model.KeyMediaDurationSec] = "120"
		return ch
	}

	t.Run("single_finite_clip_ends_keeps_replay_surface_and_restores_main_audio", func(t *testing.T) {
		a, mainSurf := newMainPlayingApp(t, false)
		s := a.splitState()
		ch := finiteChannel("VOD Clip", 1)
		surf := newFakeNativePlayerSurface("split-vod")
		playingSnap := player.BackendSnapshot{State: "playing", PositionSec: 118, DurationSec: 120}
		s.slots[0] = splitSlot{
			channel:    &ch,
			title:      ch.Name(),
			startID:    1,
			nativeSurf: surf,
			nativeSnap: playingSnap,
		}
		s.activeSlot = 0
		a.muteMainPlayerForSplit()
		if !a.player.muted || !s.mutedMainPlayerBySplit || !splitNativeFakeMuted(mainSurf) {
			t.Fatal("split did not take main player mute ownership before EOF")
		}

		// Deliver finite EOF snapshot.
		a.applySplitNativeSnapshot(1, s.windowGen, surf, player.BackendSnapshot{
			State:       "ended",
			PositionSec: 120,
			DurationSec: 120,
		})

		if s.slots[0].nativeSurf != surf || !splitSlotEnded(&s.slots[0]) {
			t.Fatal("finished finite tile must stay attached and ended for Replay")
		}
		if a.player.muted || s.mutedMainPlayerBySplit || splitNativeFakeMuted(mainSurf) {
			t.Fatalf("main player stayed muted after final finite clip ended: player.muted=%v splitOwned=%v surfMuted=%v",
				a.player.muted, s.mutedMainPlayerBySplit, splitNativeFakeMuted(mainSurf))
		}

		// Replaying the finished tile must cleanly re-apply Split's mute ownership.
		prevHook := splitSlotPlaybackFn
		splitSlotPlaybackFn = func(_ *app, idx int, _ model.Channel) {
			replayed := newFakeNativePlayerSurface("split-vod-replay")
			s.slots[idx].nativeSurf = replayed
			s.slots[idx].nativeSnap = player.BackendSnapshot{State: "playing", PositionSec: 0, DurationSec: 120}
		}
		t.Cleanup(func() { splitSlotPlaybackFn = prevHook })

		a.playSplitSlotFromTile(0)
		if !a.player.muted || !s.mutedMainPlayerBySplit || !splitNativeFakeMuted(mainSurf) {
			t.Fatalf("replaying finished tile did not re-apply main player mute ownership: player.muted=%v splitOwned=%v surfMuted=%v",
				a.player.muted, s.mutedMainPlayerBySplit, splitNativeFakeMuted(mainSurf))
		}
	})

	t.Run("finite_clip_with_playing_sibling_hands_focus_and_keeps_main_muted", func(t *testing.T) {
		a, mainSurf := newMainPlayingApp(t, false)
		s := a.splitState()
		ch0 := finiteChannel("VOD Clip", 1)
		ch1 := splitNativeTestChannel("Live Sibling", 2)
		surf0 := newFakeNativePlayerSurface("split-vod")
		surf1 := newFakeNativePlayerSurface("split-live")
		s.slots[0] = splitSlot{
			channel:    &ch0,
			title:      ch0.Name(),
			startID:    1,
			nativeSurf: surf0,
			nativeSnap: player.BackendSnapshot{State: "playing", PositionSec: 118, DurationSec: 120},
		}
		s.slots[1] = splitSlot{
			channel:    &ch1,
			title:      ch1.Name(),
			startID:    2,
			nativeSurf: surf1,
			nativeSnap: player.BackendSnapshot{State: "playing"},
		}
		s.activeSlot = 0
		a.muteMainPlayerForSplit()
		a.applySplitAudioFocus()

		a.applySplitNativeSnapshot(1, s.windowGen, surf0, player.BackendSnapshot{
			State:       "ended",
			PositionSec: 120,
			DurationSec: 120,
		})

		if s.slots[0].nativeSurf != surf0 || !splitSlotEnded(&s.slots[0]) {
			t.Fatal("finished tile should stay attached for Replay")
		}
		if s.activeSlot != 1 || splitNativeFakeMuted(surf1) || !splitNativeFakeMuted(surf0) {
			t.Fatalf("playing sibling did not take audio focus: activeSlot=%d surf0Muted=%v surf1Muted=%v",
				s.activeSlot, splitNativeFakeMuted(surf0), splitNativeFakeMuted(surf1))
		}
		if !a.player.muted || !s.mutedMainPlayerBySplit || !splitNativeFakeMuted(mainSurf) {
			t.Fatalf("main player must stay muted while sibling tile is still playing: player.muted=%v splitOwned=%v surfMuted=%v",
				a.player.muted, s.mutedMainPlayerBySplit, splitNativeFakeMuted(mainSurf))
		}
	})

	t.Run("manually_muted_main_player_stays_muted_when_finite_clip_ends", func(t *testing.T) {
		a, mainSurf := newMainPlayingApp(t, true)
		s := a.splitState()
		ch := finiteChannel("VOD Clip", 1)
		surf := newFakeNativePlayerSurface("split-vod")
		s.slots[0] = splitSlot{
			channel:    &ch,
			title:      ch.Name(),
			startID:    1,
			nativeSurf: surf,
			nativeSnap: player.BackendSnapshot{State: "playing", PositionSec: 118, DurationSec: 120},
		}
		s.activeSlot = 0
		a.muteMainPlayerForSplit()
		if s.mutedMainPlayerBySplit {
			t.Fatal("split must not claim mute ownership when main player was already manually muted")
		}

		a.applySplitNativeSnapshot(1, s.windowGen, surf, player.BackendSnapshot{
			State:       "ended",
			PositionSec: 120,
			DurationSec: 120,
		})

		if !a.player.muted || !splitNativeFakeMuted(mainSurf) || s.mutedMainPlayerBySplit {
			t.Fatalf("manually muted main player was unmuted on split EOF: player.muted=%v surfMuted=%v splitOwned=%v",
				a.player.muted, splitNativeFakeMuted(mainSurf), s.mutedMainPlayerBySplit)
		}
	})

	t.Run("exiting_zoom_after_zoomed_eof_immediately_remutes_main_player", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			clearHandoff    bool
			globalMuteExit  bool
			wantMainMuted   bool
			wantActiveSlot  int
			wantSurf1Muted  bool
			release         func(a *app, s *splitWindowState)
		}{
			{
				name:           "exit_zoom_with_no_new_snapshot",
				wantMainMuted:  true,
				wantActiveSlot: 1,
				wantSurf1Muted: false,
				release:        func(a *app, s *splitWindowState) { a.exitSplitZoom(s) },
			},
			{
				name:           "toggle_pause_others_off_with_no_new_snapshot",
				wantMainMuted:  true,
				wantActiveSlot: 1,
				wantSurf1Muted: false,
				release:        func(a *app, s *splitWindowState) { a.toggleSplitPauseOthersOnZoom(s) },
			},
			{
				name:           "exit_zoom_after_manual_focus_cleared_handoff",
				clearHandoff:   true,
				wantMainMuted:  true,
				wantActiveSlot: 0,
				wantSurf1Muted: true,
				release:        func(a *app, s *splitWindowState) { a.exitSplitZoom(s) },
			},
			{
				name:           "switch_zoom_to_zoom_paused_sibling",
				wantMainMuted:  true,
				wantActiveSlot: 1,
				wantSurf1Muted: false,
				release:        func(a *app, s *splitWindowState) { a.enterSplitZoom(s, 1) },
			},
			{
				name:           "exit_zoom_while_globally_muted_leaves_main_unmuted",
				globalMuteExit: true,
				wantMainMuted:  false,
				wantActiveSlot: 0,
				wantSurf1Muted: true,
				release:        func(a *app, s *splitWindowState) { a.exitSplitZoom(s) },
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, mainSurf := newMainPlayingApp(t, false)
				s := a.splitState()
				ch0 := finiteChannel("Zoomed VOD", 1)
				ch1 := splitNativeTestChannel("Background Live", 2)
				surf0 := newFakeNativePlayerSurface("split-zoom-vod")
				surf1 := newFakeNativePlayerSurface("split-bg-live")
				s.slots[0] = splitSlot{
					channel:    &ch0,
					title:      ch0.Name(),
					startID:    1,
					nativeSurf: surf0,
					nativeSnap: player.BackendSnapshot{State: "playing", PositionSec: 118, DurationSec: 120},
				}
				s.slots[1] = splitSlot{
					channel:    &ch1,
					title:      ch1.Name(),
					startID:    2,
					nativeSurf: surf1,
					nativeSnap: player.BackendSnapshot{State: "playing"},
				}
				s.activeSlot = 0
				s.pauseOthersOnZoom = true
				a.muteMainPlayerForSplit()
				if !a.enterSplitZoom(s, 0) {
					t.Fatal("enterSplitZoom(0) failed")
				}
				if !s.slots[1].zoomPaused || !surf1.paused || !splitNativeFakeMuted(surf1) {
					t.Fatalf("background tile not zoomPaused on enter: zoomPaused=%v paused=%v muted=%v",
						s.slots[1].zoomPaused, surf1.paused, splitNativeFakeMuted(surf1))
				}

				// Zoomed tile 0 reaches finite EOF while tile 1 is zoomPaused (still
				// holding State:"playing" with no paused/resumed snapshot emitted).
				a.applySplitNativeSnapshot(1, s.windowGen, surf0, player.BackendSnapshot{
					State:       "ended",
					PositionSec: 120,
					DurationSec: 120,
				})
				if a.player.muted || s.mutedMainPlayerBySplit || splitNativeFakeMuted(mainSurf) {
					t.Fatalf("main player should unmute after zoomed EOF while sibling is zoomPaused: player.muted=%v splitOwned=%v surfMuted=%v",
						a.player.muted, s.mutedMainPlayerBySplit, splitNativeFakeMuted(mainSurf))
				}
				if s.globalMuted {
					t.Fatal("automatic main player restore after zoomed EOF must not force split globalMuted")
				}

				if tc.clearHandoff {
					a.focusSplitSlot(0)
				}
				if tc.globalMuteExit {
					s.globalMuted = true
				}

				// Exit zoom / resume background tile with NO new native snapshot yet.
				tc.release(a, s)

				if s.slots[1].zoomPaused || !surf1.playing {
					t.Fatalf("background tile did not resume: zoomPaused=%v playing=%v", s.slots[1].zoomPaused, surf1.playing)
				}
				if s.activeSlot != tc.wantActiveSlot {
					t.Fatalf("activeSlot = %d, want %d", s.activeSlot, tc.wantActiveSlot)
				}
				if splitNativeFakeMuted(surf1) != tc.wantSurf1Muted {
					t.Fatalf("surf1 muted = %v, want %v", splitNativeFakeMuted(surf1), tc.wantSurf1Muted)
				}
				if a.player.muted != tc.wantMainMuted || s.mutedMainPlayerBySplit != tc.wantMainMuted || splitNativeFakeMuted(mainSurf) != tc.wantMainMuted {
					t.Fatalf("main player mute state = (player.muted=%v splitOwned=%v surfMuted=%v), want all %v",
						a.player.muted, s.mutedMainPlayerBySplit, splitNativeFakeMuted(mainSurf), tc.wantMainMuted)
				}
			})
		}

		t.Run("go_backed_vp_tile_mutes_main_player_before_play", func(t *testing.T) {
			a, mainSurf := newMainPlayingApp(t, false)
			s := a.splitState()
			ch0 := finiteChannel("Zoomed VOD", 1)
			ch1 := splitNativeTestChannel("Background Relay", 2)
			surf0 := newFakeNativePlayerSurface("split-zoom-vod")
			vp1, err := ui.NewVideoPlayer(&round58SplitDecoder{})
			if err != nil {
				t.Fatalf("NewVideoPlayer: %v", err)
			}
			t.Cleanup(func() { vp1.Close() })
			vp1.Pause()
			vp1.SetMuted(true)
			s.slots[0] = splitSlot{
				channel:    &ch0,
				title:      ch0.Name(),
				startID:    1,
				nativeSurf: surf0,
				nativeSnap: player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120},
			}
			s.slots[1] = splitSlot{
				channel:    &ch1,
				title:      ch1.Name(),
				startID:    2,
				vp:         vp1,
				relaySess:  &player.Session{RelayMode: "ffmpeg-hls"},
				zoomPaused: true,
			}
			s.zoomedSlot = 0
			s.pauseOthersOnZoom = true
			s.activeSlot = 0
			s.deferredAudioHandoff = true
			s.deferredAudioHandoffIdx = 0

			if vp1.Playing() {
				t.Fatal("background vp tile should start paused before resume")
			}
			// Call resumeSplitZoomPausedSlot directly so the pre-Play mute in the
			// vp branch is exercised without relying on exitSplitZoom's fallback.
			if !a.resumeSplitZoomPausedSlot(s, 1) {
				t.Fatal("resumeSplitZoomPausedSlot(1) returned false")
			}
			if !vp1.Playing() {
				t.Fatal("background vp tile did not start playing")
			}
			if !a.player.muted || !s.mutedMainPlayerBySplit || !splitNativeFakeMuted(mainSurf) {
				t.Fatalf("main player was not muted when resuming Go-backed vp tile: player.muted=%v splitOwned=%v surfMuted=%v",
					a.player.muted, s.mutedMainPlayerBySplit, splitNativeFakeMuted(mainSurf))
			}
		})
	})
}

func TestExportM3URoundTripBrowserLiteralUserAgent(t *testing.T) {
	tr := func(s string) string { return s }

	primary := browserChannelForStream(browser.SniffedStream{
		URL:       "https://cdn.example.test/live.m3u8",
		PageTitle: "Browser Capture",
		UserAgent: "Fixture [A-Z]",
	}, tr)
	if primary[model.KeyHTTPUserAgentLiteral] != "1" {
		t.Fatalf("browserChannelForStream did not mark literal UA: %+v", primary)
	}

	altRoute := browserChannelForStream(browser.SniffedStream{
		URL:       "https://cdn.example.test/backup.m3u8",
		PageTitle: "Browser Capture",
		UserAgent: "RouteFixture [A-Z]",
	}, tr)
	primary.SetSubChannels([]model.Channel{altRoute})

	templateCh := model.Channel{
		model.KeyName:          "Template Channel",
		model.KeyGroupTitle:    "Live",
		model.KeyURL:           "https://cdn.example.test/template.m3u8",
		model.KeyHTTPUserAgent: "Fixture [A-Z]",
	}

	exported := m3u.ExportM3U(&model.PlaylistResult{
		Channels: []model.Channel{primary, templateCh},
	})
	reimported, err := m3u.ParseString(exported)
	if err != nil {
		t.Fatalf("m3u.ParseString(exported): %v", err)
	}
	if len(reimported.Channels) != 2 {
		t.Fatalf("len(reimported.Channels) = %d, want 2", len(reimported.Channels))
	}

	a := newApp()
	defer a.shutdown()

	importedPrimary := reimported.Channels[0]
	if importedPrimary[model.KeyHTTPUserAgentLiteral] != "1" {
		t.Fatalf("reimported primary lost literal UA flag: %+v", importedPrimary)
	}
	ua, _, _, _ := a.resolveChannelHeadersWithClear(nil, importedPrimary)
	if ua != "Fixture [A-Z]" {
		t.Fatalf("reimported literal UA resolved to %q, want verbatim %q", ua, "Fixture [A-Z]")
	}

	subs := importedPrimary.SubChannels()
	if len(subs) != 1 || subs[0][model.KeyHTTPUserAgentLiteral] != "1" {
		t.Fatalf("reimported sub route lost literal UA flag: %+v", subs)
	}
	subUA, _, _, _ := a.resolveChannelHeadersWithClear(nil, subs[0])
	if subUA != "RouteFixture [A-Z]" {
		t.Fatalf("reimported sub route literal UA resolved to %q, want verbatim %q", subUA, "RouteFixture [A-Z]")
	}

	importedTemplate := reimported.Channels[1]
	if importedTemplate[model.KeyHTTPUserAgentLiteral] != "" {
		t.Fatalf("non-literal channel unexpectedly got literal flag: %+v", importedTemplate)
	}
	tplUA, _, _, _ := a.resolveChannelHeadersWithClear(nil, importedTemplate)
	if tplUA == "Fixture [A-Z]" || !strings.HasPrefix(tplUA, "Fixture ") || len(tplUA) != len("Fixture X") || tplUA[len("Fixture ")] < 'A' || tplUA[len("Fixture ")] > 'Z' {
		t.Fatalf("non-literal template UA = %q, want expanded 'Fixture <A-Z>'", tplUA)
	}
}
