package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/player"
)

// TestRound62PlayerHUDUsesNetSpeedNotDownload verifies the top-right Channel
// Info HUD uses APTV's "网速" label instead of "下载", and the live center pill
// stays clean ("LIVE") instead of flashing erratic speed numbers.
func TestRound62PlayerHUDUsesNetSpeedNotDownload(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.showChannelInfo = true
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }

	ch := model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "http://example.test/cctv1.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	vp := newRound27Video(t, newRound57ColorBarsDecoder(16, 16, 0))
	a.attachVideoPlayer(vp, nil, &player.Session{RelayMode: "hls-proxy"}, nil, ch.URL(), "", nil, "", true, false, a.player.loadReqID)
	a.player.metrics = &player.StreamMetrics{Width: 1920, Height: 1080, FPS: 25, VideoBitrate: 4_200_000}
	a.playerExtra().lastInteraction = time.Now()

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 560)
	view.Frame()
	texts := view.Texts()
	joined := strings.Join(texts, "\n")
	if strings.Contains(joined, "下载") {
		t.Fatalf("player HUD still displays bogus 下载 label:\n%s", joined)
	}
	if !strings.Contains(joined, "码率") || !strings.Contains(joined, "4.20M") || !strings.Contains(joined, "网速") {
		t.Fatalf("player HUD missing formatted bitrate/speed labels:\n%s", joined)
	}
	if !strings.Contains(joined, "LIVE") {
		t.Fatalf("live center pill missing LIVE indicator:\n%s", joined)
	}

	// Verify currentPlayerDisplaySpeedBps holds steady between 1-second ticks
	// instead of jittering at 60 FPS on every video frame.
	t0 := time.Now()
	first := a.currentPlayerDisplaySpeedBps(t0)
	a.playerExtra().speedDisplayBps = 256 * 1024
	if mid := a.currentPlayerDisplaySpeedBps(t0.Add(200 * time.Millisecond)); mid != 256*1024 {
		t.Fatalf("speed changed mid-second (%v -> %v), would jitter at 60 FPS", first, mid)
	}
	if after := a.currentPlayerDisplaySpeedBps(t0.Add(1100 * time.Millisecond)); after != 0 {
		t.Fatalf("speed did not resample after 1s tick: got %v, want 0", after)
	}
}

// TestRound62QuickPlayLocalPlayInvalidatesPendingNetworkProbe closes the P2
// where clicking Play on the Local tab left quickProbeSeq unchanged, allowing
// an in-flight network sniff from the Network tab to hijack local playback.
func TestRound62QuickPlayLocalPlayInvalidatesPendingNetworkProbe(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	localPath := filepath.Join(t.TempDir(), "movie.mp4")
	a.localVideoHistory = []localVideoRecord{{Name: "movie.mp4", Path: localPath}}
	a.quickPlayTab = 1 // Local tab

	// Simulate an in-flight network probe from the Network tab.
	beforeSeq := a.nextQuickProbeSeq()
	a.setQuickLinkProbe(modalLinkProbe{url: "http://example.test/live", checking: true})

	view := ui.NewTester(func(c *ui.Context) { a.quickPlayWindowView(c) }, 720, 540)
	view.Frame()
	if err := view.Click("播放"); err != nil {
		t.Fatalf("failed to click local Play button: %v", err)
	}
	view.Frame()

	lp := a.linkProbes()
	lp.mu.Lock()
	afterSeq := lp.quickSeq
	probe := lp.quick
	lp.mu.Unlock()
	if afterSeq == beforeSeq {
		t.Fatalf("local playback did not advance quickSeq (%d); pending network probe could replace it", beforeSeq)
	}
	if probe.checking {
		t.Fatalf("local playback left network probe checking indicator active: %+v", probe)
	}
}
