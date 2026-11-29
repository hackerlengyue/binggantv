package main

import (
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/player"
)

type round57ColorBarsDecoder struct {
	frame *image.RGBA
	dur   time.Duration
	sent  bool
}

func newRound57ColorBarsDecoder(w, h int, dur time.Duration) *round57ColorBarsDecoder {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	bars := []color.RGBA{
		{R: 235, G: 16, B: 16, A: 255},
		{R: 16, G: 225, B: 24, A: 255},
		{R: 245, G: 235, B: 16, A: 255},
		{R: 16, G: 32, B: 235, A: 255},
		{R: 235, G: 16, B: 235, A: 255},
		{R: 16, G: 235, B: 235, A: 255},
	}
	barW := max(1, w/len(bars))
	for i, col := range bars {
		x0 := i * barW
		x1 := x0 + barW
		if i == len(bars)-1 {
			x1 = w
		}
		draw.Draw(img, image.Rect(x0, 0, x1, h), image.NewUniform(col), image.Point{}, draw.Src)
	}
	return &round57ColorBarsDecoder{frame: img, dur: dur}
}

func (d *round57ColorBarsDecoder) Next() (ui.VideoFrame, error) {
	if !d.sent {
		d.sent = true
		return ui.VideoFrame{Image: d.frame, Duration: d.dur}, nil
	}
	return ui.VideoFrame{}, io.EOF
}
func (d *round57ColorBarsDecoder) Rewind() error           { d.sent = false; return nil }
func (d *round57ColorBarsDecoder) Duration() time.Duration { return d.dur }

func TestRound57AudioOnlyNoVideoEscalation(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.defaultPlayer = "自动 1"
	a.disableVideoOpen = true

	ch := model.Channel{model.KeyName: "CCTV1综合", model.KeyURL: "http://8.137.121.66:20241/608807420"}
	alt := model.Channel{model.KeyName: "CCTV1综合", model.KeyURL: "http://backup.example.test/cctv1.m3u8"}
	ch.SetSubChannels([]model.Channel{alt})
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	a.testVideoReady = func(*ui.VideoPlayer) bool { return false }

	attachStuck := func(mode string, advancedAudio bool, audioOnly bool) *ui.VideoPlayer {
		vp := newRound27Video(t, newRound57ColorBarsDecoder(16, 16, 2*time.Minute))
		sess := &player.Session{RelayMode: mode, AudioOnly: audioOnly}
		a.attachVideoPlayer(vp, nil, sess, nil, ch.URL(), "", nil, "", true, false, a.player.loadReqID)
		if advancedAudio {
			// Simulate actual playback advancing 2.5s after attach with no pending seek and Ready()==false.
			a.player.pendingSeek = nil
			vp.Seek(a.player.videoStartPos + 2500*time.Millisecond)
		} else {
			a.player.videoAttachedAt = time.Now().Add(-12 * time.Second)
		}
		return vp
	}

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)

	// P1 #2: A pending seek or resumed VOD starting at 60s MUST NOT trigger false failover on frame 1.
	vpSeek := newRound27Video(t, newRound57ColorBarsDecoder(16, 16, 2*time.Minute))
	a.attachVideoPlayer(vpSeek, nil, &player.Session{RelayMode: "hls-proxy"}, nil, ch.URL(), "", nil, "", true, false, a.player.loadReqID)
	a.seekPlayerTo(60*time.Second, 2*time.Minute)
	reqBeforeSeek := a.player.loadReqID
	view.Frame()
	if a.player.loadReqID != reqBeforeSeek || a.player.triedEnhancedFallback {
		t.Fatalf("pending seek at 60s falsely triggered failover: req %d -> %d enhanced=%t",
			reqBeforeSeek, a.player.loadReqID, a.player.triedEnhancedFallback)
	}

	// Stage 0 -> Stage 1: hls-proxy audio advancing >= 1.8s with zero video frames ("只有声音没有画面") escalates to Enhanced Engine.
	attachStuck("hls-proxy", true, false)
	view.Frame()
	if !a.player.triedEnhancedFallback || a.player.triedCompatTranscode || a.player.activeRoute != 0 {
		t.Fatalf("stage 1 escalation mismatch: enhanced=%t compat=%t route=%d",
			a.player.triedEnhancedFallback, a.player.triedCompatTranscode, a.player.activeRoute)
	}

	// Stage 1 -> Stage 2: ffmpeg-hls hitting first-frame timeout escalates to H.264 compat transcode.
	attachStuck("ffmpeg-hls", false, false)
	view.Frame()
	if !a.player.triedCompatTranscode || a.player.activeRoute != 0 {
		t.Fatalf("stage 2 escalation mismatch: compat=%t route=%d", a.player.triedCompatTranscode, a.player.activeRoute)
	}

	// Stage 2 -> Stage 3: compat transcode still stuck advances to alternate route with reset flags.
	attachStuck("ffmpeg-hls", true, false)
	view.Frame()
	if a.player.activeRoute != 1 || a.player.triedEnhancedFallback || a.player.triedCompatTranscode {
		t.Fatalf("stage 3 route advance mismatch: route=%d enhanced=%t compat=%t",
			a.player.activeRoute, a.player.triedEnhancedFallback, a.player.triedCompatTranscode)
	}

	// P1 #4: Relay-confirmed AudioOnly session MUST NOT trigger escalation even before metadata probe returns.
	attachStuck("ffmpeg-hls", true, true)
	a.player.metrics = nil
	reqBefore := a.player.loadReqID
	view.Frame()
	if a.player.loadReqID != reqBefore || a.player.triedEnhancedFallback {
		t.Fatalf("relay-confirmed audio-only session falsely escalated: req %d -> %d enhanced=%t",
			reqBefore, a.player.loadReqID, a.player.triedEnhancedFallback)
	}

	// Metadata-confirmed audio-only radio stream MUST NOT trigger video-missing escalation.
	attachStuck("hls-proxy", true, false)
	a.player.metrics = &player.StreamMetrics{VideoCodec: "", AudioCodec: "aac"}
	reqBefore = a.player.loadReqID
	view.Frame()
	if a.player.loadReqID != reqBefore || a.player.triedEnhancedFallback {
		t.Fatalf("confirmed audio-only radio falsely escalated: req %d -> %d enhanced=%t",
			reqBefore, a.player.loadReqID, a.player.triedEnhancedFallback)
	}

	// P1 #1: Catchup completion with clearVideoOnSwitch=true must NOT nil-deref vp.Ready() on the same frame.
	a.settings.clearVideoOnSwitch = true
	a.testVideoReady = nil
	a.player.lookback = &player.LookBackSession{
		ProgramTitle:        "Ended Catchup",
		FollowsLiveTimeline: true,
		CatchupURL:          "http://example.test/catchup.m3u8",
	}
	vpEnded := newRound56EndedVideoPlayer(t)
	a.player.pendingSeek = nil
	a.player.video = vpEnded
	a.player.videoReqID = a.player.loadReqID
	a.player.relaySess = &player.Session{RelayMode: "hls-proxy"}
	view.Frame()
	if a.player.lookback != nil || a.player.video != nil {
		t.Fatalf("expected catchup to exit cleanly to live and clear video without crashing, lookback=%+v video=%v", a.player.lookback, a.player.video)
	}

	// P2 #6: Auto 2 (Enhanced→System) fallback to system clears triedEnhancedFallback/triedCompatTranscode so it doesn't repeat compat FFmpeg.
	a.settings.defaultPlayer = "自动 2"
	a.resetPlaybackFallbackState()
	a.player.triedEnhancedFallback = true
	a.player.triedCompatTranscode = true
	a.player.failoverHandled = false
	a.player.relaySess = &player.Session{RelayMode: "ffmpeg-hls"}
	a.handlePlaybackFailure(a.player.loadReqID)
	if !a.player.triedSystemFallback || a.player.triedEnhancedFallback || a.player.triedCompatTranscode || !a.player.compatTranscodeExhausted {
		t.Fatalf("Auto 1 system fallback flags mismatch: sys=%t enh=%t compat=%t exhausted=%t",
			a.player.triedSystemFallback, a.player.triedEnhancedFallback, a.player.triedCompatTranscode, a.player.compatTranscodeExhausted)
	}

	// Follow-up P2: Auto 1 after Step 0 without prior compat escalates to compat H.264 (not plain Enhanced again),
	// and explicit "Retry with Enhanced Engine" button overrides system fallback cleanly.
	a.resetPlaybackFallbackState()
	a.player.triedSystemFallback = true
	a.player.failoverHandled = false
	a.player.relaySess = &player.Session{RelayMode: "hls-proxy"}
	a.handleNoVideoFrameEscalation(a.player.loadReqID, "检测到仅音频无画面")
	if !a.player.triedEnhancedFallback || !a.player.triedCompatTranscode {
		t.Fatalf("Auto 1 post-system watchdog did not escalate to compat transcode: enh=%t compat=%t",
			a.player.triedEnhancedFallback, a.player.triedCompatTranscode)
	}
	// The minimal error view keeps a single reconnect pill; "用增强引擎重试"
	// lives in the canvas context menu (APTV Ch. 7.8). Choosing it after Auto 1
	// system fallback must NOT stay in system fallback mode.
	a.resetPlaybackFallbackState()
	a.player.triedSystemFallback = true
	a.player.loadErr = "播放失败"
	a.player.video = nil
	view.Frame()
	view.RightClickAt(80, 300)
	if err := view.ChooseMenuItem("用增强引擎重试"); err != nil {
		t.Fatalf("choose retry-enhanced: %v", err)
	}
	if !a.player.triedEnhancedFallback || !a.player.triedCompatTranscode {
		t.Fatalf("Retry with Enhanced Engine left Auto 1 on system path: enh=%t compat=%t",
			a.player.triedEnhancedFallback, a.player.triedCompatTranscode)
	}
}

func TestRound57APTVPlayerLayoutAndScreenshots(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.appearance = "浅色"
	a.settings.showChannelInfo = true
	a.settings.videoEnhanceEnabled = true
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }

	ch1 := model.Channel{model.KeyName: "Audit Alpha", model.KeyURL: "http://example.test/alpha.m3u8"}
	ch1Alt := model.Channel{model.KeyName: "Audit Alpha", model.KeyURL: "http://example.test/alpha-b.m3u8"}
	ch1.SetSubChannels([]model.Channel{ch1Alt})
	ch2 := model.Channel{model.KeyName: "Audit Beta", model.KeyURL: "http://example.test/beta.m3u8"}
	a.openChannelInPlayerFromConfig("", ch1, []model.Channel{ch1, ch2}, 0)

	now := time.Now().Truncate(time.Hour)
	a.player.epgResult = &epg.LookupResult{
		Programs: []epg.Programme{
			{Title: "Audit Alpha programme 2", Start: now.Add(-2 * time.Hour), Stop: now.Add(-1 * time.Hour)},
			{Title: "Audit Alpha programme 3", Start: now.Add(-1 * time.Hour), Stop: now},
			{Title: "Audit Alpha programme 4", Start: now, Stop: now.Add(time.Hour)},
			{Title: "Audit Alpha programme 5", Start: now.Add(time.Hour), Stop: now.Add(2 * time.Hour)},
			{Title: "Audit Alpha programme 6", Start: now.Add(2 * time.Hour), Stop: now.Add(3 * time.Hour)},
			{Title: "Audit Alpha tomorrow", Start: now.Add(24 * time.Hour), Stop: now.Add(25 * time.Hour)},
		},
	}
	a.player.metrics = &player.StreamMetrics{
		Width:           1920,
		Height:          1080,
		FPS:             25.03,
		VideoBitrate:    1080000,
		VideoCodec:      "h264",
		AudioCodec:      "aac",
		AudioLayout:     "mono",
		AudioChannels:   1,
		AudioSampleRate: 44100,
		RelayMode:       "ffmpeg-hls",
		HardwareDecode:  true,
	}
	a.player.connectLatencyMs = 114

	// Attach a real colorful SMPTE-bars VideoPlayer frame (VOD 2m duration at 00:06) to match APTV 26-player-controls.png!
	vp := newRound27Video(t, newRound57ColorBarsDecoder(640, 360, 2*time.Minute))
	vp.Play()
	deadline := time.Now().Add(2 * time.Second)
	for !vp.Ready() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	a.attachVideoPlayer(vp, nil, &player.Session{RelayMode: "ffmpeg-hls"}, nil, ch1.URL(), "", nil, "", true, false, a.player.loadReqID)
	a.player.connectLatencyMs = 114
	a.seekPlayerTo(6*time.Second, 2*time.Minute)
	a.player.volume = 0.88

	// 1. Main Player Window (960x560, Light adaptive titlebar + Frosted HUD + 3-pill Liquid Glass bottom dock + Volume popover).
	a.player.volumePopoverOpen = true
	pt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	pt.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	pt.Frame()

	for _, want := range []string{"Audit Alpha", "投电视", "简介", "窗口置顶", "114 ms", "1/2 线路", "正在播放", "Audit Alpha programme 4", "即将播放", "Audit Alpha programme 5", "播放设置", "字幕: 自动"} {
		if !pt.HasText(want) {
			t.Fatalf("APTV player missing %q; texts=%q", want, pt.Texts())
		}
	}
	if _, ok := pt.AccessByRole(ui.RoleSlider, "音量"); !ok {
		t.Fatal("expected floating volume capsule slider when volumePopoverOpen=true")
	}
	if _, ok := pt.Find("播放进度"); !ok {
		t.Fatal("expected coral-red seek slider in center Liquid Glass pill")
	}

	// P2 #7: Traveling straight upward pixel-by-pixel from Mute button into Volume capsule must never dismiss it.
	a.player.volumePopoverOpen = false
	pt.Frame()
	muteRect, ok := pt.Find("静音")
	if !ok {
		t.Fatal("expected 静音 icon in right Liquid Glass pill")
	}
	mx := muteRect.X + muteRect.W/2
	pt.Move(mx, muteRect.Y+muteRect.H/2)
	pt.Frame()
	if !a.player.volumePopoverOpen {
		t.Fatal("hovering Mute button did not open floating volume capsule")
	}
	volSlider, ok := pt.AccessByRole(ui.RoleSlider, "音量")
	if !ok {
		t.Fatal("floating volume slider missing after hovering Mute button")
	}
	targetY := volSlider.Bounds.Y + volSlider.Bounds.H/2
	for y := muteRect.Y + muteRect.H/2; y >= targetY; y -= 2 {
		pt.Move(mx, y)
		pt.Frame()
		if !a.player.volumePopoverOpen {
			t.Fatalf("volume popover closed mid-travel at y=%.1f (muteY=%.1f targetY=%.1f)", y, muteRect.Y, targetY)
		}
	}

	// P2 #8: Verify English mode translates seek slider and Cast window/buttons with zero Chinese leak.
	a.settings.language = "English"
	a.player.dlnaDevices = []dlna.Device{{ID: "tv-1", FriendlyName: "Living Room TV", AVTransportURL: "http://127.0.0.1/ctrl"}}
	ptEn := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	ptEn.Frame()
	if _, ok := ptEn.Find("Playback Progress"); !ok {
		t.Fatalf("expected English seek slider label 'Playback Progress'; texts=%q", ptEn.Texts())
	}
	if ptEn.HasText("播放进度") {
		t.Fatal("English player seek slider leaked Chinese '播放进度'")
	}
	castEn := ui.NewTester(a.playerCastWindowView, 420, 540)
	castEn.Frame()
	if _, ok := castEn.AccessByRole(ui.RoleButton, "Cast"); !ok {
		t.Fatalf("expected English 'Cast' button in Cast window; texts=%q", castEn.Texts())
	}
	if castEn.HasText("投屏") || castEn.HasText("增强投屏") {
		t.Fatalf("English Cast window leaked Chinese labels; texts=%q", castEn.Texts())
	}
	a.settings.language = "简体中文"
	a.player.dlnaDevices = nil
	a.player.volumePopoverOpen = true
	pt.Frame()

	// Verify 640x400 compact size has zero out-of-bounds controls.
	ptMin := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 640, 400)
	ptMin.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
	ptMin.Frame()
	for _, label := range []string{"投电视", "简介", "窗口置顶", "暂停", "播放设置"} {
		r, ok := ptMin.Find(label)
		if !ok {
			t.Fatalf("640x400 player missing %q", label)
		}
		if r.X < 0 || r.Y < 0 || r.X+r.W > 640 || r.Y+r.H > 400 {
			t.Fatalf("640x400 control %q clipped: %+v", label, r)
		}
	}

	// 2. Companion Windows (Info, EPG, Cast) in Light mode.
	infoView := ui.NewTester(a.playerInfoWindowView, 380, 580)
	infoView.Frame()
	for _, want := range []string{"Audit Alpha", "视频信息 1", "音频信息 1", "H.264", "AAC"} {
		if !infoView.HasText(want) {
			t.Fatalf("Info companion window missing %q; texts=%q", want, infoView.Texts())
		}
	}

	epgView := ui.NewTester(a.playerEPGWindowView, 380, 640)
	epgView.Frame()
	for _, want := range []string{"Audit Alpha programme 4", "直播中", "查看节目单来源详情"} {
		if !epgView.HasText(want) {
			t.Fatalf("EPG companion window missing %q; texts=%q", want, epgView.Texts())
		}
	}

	castView := ui.NewTester(a.playerCastWindowView, 420, 540)
	castView.Frame()
	if !castView.HasText("DLNA 投屏设备") || !castView.HasText("增强投屏（中继转封装）") {
		t.Fatalf("Cast companion window missing expected fields; texts=%q", castView.Texts())
	}

	// Verify English Cast localization translates real controller fallback warnings and uses cross-platform wording.
	castOrigLang := a.settings.language
	castOrigWarn := a.player.dlnaStatus.Warning
	castOrigRecvRun, castOrigRecvAddr := a.dlnaRecvRunning, a.dlnaRecvAddr
	_, _, realCastWarn, _ := dlna.ResolveCastURL(t.Context(), "http://example.test/live.m3u8", nil, true, nil)
	if realCastWarn == "" {
		t.Fatal("expected non-empty fallback warning from dlna.ResolveCastURL")
	}
	a.settings.language = "English"
	a.player.dlnaStatus.Warning = realCastWarn
	a.dlnaRecvRunning = true
	a.dlnaRecvAddr = "127.0.0.1:49152"
	castEnView := ui.NewTester(a.playerCastWindowView, 420, 540)
	castEnView.Frame()
	for _, want := range []string{
		"Notice: Enhanced cast failed to start; trying the original channel URL instead.",
		"Running: 127.0.0.1:49152",
		"Use This Device as DLNA Receiver",
	} {
		if !castEnView.HasText(want) {
			t.Fatalf("English Cast view missing %q; texts=%q", want, castEnView.Texts())
		}
	}
	for _, forbid := range []string{"提示：", "运行中：", "增强投屏启动失败", "Use This Mac"} {
		if castEnView.HasText(forbid) {
			t.Fatalf("English Cast view leaked %q; texts=%q", forbid, castEnView.Texts())
		}
	}
	a.settings.language = castOrigLang
	a.player.dlnaStatus.Warning = castOrigWarn
	a.dlnaRecvRunning, a.dlnaRecvAddr = castOrigRecvRun, castOrigRecvAddr

	if outDir := strings.TrimSpace(os.Getenv("KANKAN_DUMP_APTV_PLAYER_SHOTS")); outDir != "" {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			t.Fatal(err)
		}
		save := func(name string, view *ui.Tester) {
			f, err := os.Create(filepath.Join(outDir, name+".png"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if err := png.Encode(f, view.Image()); err != nil {
				t.Fatal(err)
			}
		}
		save("after-player-light-controls", pt)
		save("after-player-640x400", ptMin)
		save("after-player-info-light", infoView)
		save("after-player-epg-light", epgView)
		save("after-player-cast-light", castView)

		// Also dump dark appearance + live mode!
		a.settings.appearance = "深色"
		a.player.volumePopoverOpen = false
		ptDark := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
		ptDark.SetTitleBar(ui.TitleBar{Height: 52, Left: 78, Bottom: 33})
		ptDark.Frame()
		save("after-player-dark-controls", ptDark)
	}
}
