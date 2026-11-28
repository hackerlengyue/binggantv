package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/subtitle"
)

func TestRound26DLNAStopWaitsForAcknowledgment(t *testing.T) {
	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	requestCanceled := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseStop) })
	var stops atomic.Int32
	ctrl, device := round23Renderer(t, func(r *http.Request, action string) {
		if action != "Stop" || stops.Add(1) != 1 {
			return
		}
		close(stopEntered)
		select {
		case <-releaseStop:
		case <-r.Context().Done():
			close(requestCanceled)
		}
	})
	t.Cleanup(release)
	if err := ctrl.Cast(t.Context(), device, "demo-a", "http://media.test/demo-a.mp4", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	a := &app{dlnaCtrl: ctrl}
	a.settings.language = "简体中文"
	work := make(chan func(), 4)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.player.dlnaStatus = ctrl.Status()
	view := ui.NewTester(func(c *ui.Context) { a.renderPlayerDLNABody(c, true, time.Minute, true) }, 460, 500)
	button, ok := view.AccessByRole(ui.RoleButton, "停止投屏")
	if !ok || button.Disabled {
		t.Fatalf("Stop should initially be enabled: %+v", button)
	}
	if err := view.Click("停止投屏"); err != nil {
		t.Fatal(err)
	}
	round23Await(t, stopEntered)
	reqID := a.player.dlnaCastReqID
	button, ok = view.AccessByRole(ui.RoleButton, "停止投屏")
	if !ok || !button.Disabled {
		t.Errorf("Stop should be disabled while awaiting SOAP: %+v", button)
	}
	view.ClickAt(button.Bounds.X+button.Bounds.W/2, button.Bounds.Y+button.Bounds.H/2)
	a.stopDLNACastAsync()
	if a.player.dlnaCastReqID != reqID || a.player.dlnaStatus.State != dlna.CastStopping || ctrl.Status().State != dlna.CastStopping {
		t.Fatalf("repeated Stop changed request or state: request=%d, want %d, app=%s controller=%s",
			a.player.dlnaCastReqID, reqID, a.player.dlnaStatus.State, ctrl.Status().State)
	}
	select {
	case <-requestCanceled:
		t.Fatal("the renderer's Stop request was canceled")
	case <-work:
		t.Fatal("Stop completed before the renderer acknowledged it")
	default:
	}
	release()
	round23Await(t, work)()
	if stops.Load() != 1 || a.player.dlnaStatus.State != dlna.CastIdle || a.player.dlnaStatus.Error != "" {
		t.Fatalf("acknowledged Stop left %d SOAP requests and status %+v", stops.Load(), a.player.dlnaStatus)
	}
}

func round26Receiver(t *testing.T) (*app, string, <-chan func()) {
	t.Helper()
	work := make(chan func(), 4)
	a := &app{
		disableVideoOpen: true,
		dispatchFn:       func(fn func()) { work <- fn },
		dlnaRecv:         &dlna.Receiver{FriendlyName: "demo-a", ListenAddr: "127.0.0.1:0", DisableSSDP: true},
	}
	a.settings.language = "简体中文"
	a.startDLNAReceiver()
	if !a.dlnaRecvRunning {
		t.Fatalf("start receiver: %s", a.dlnaRecvErr)
	}
	t.Cleanup(a.stopDLNAReceiver)
	return a, "http://" + a.dlnaRecvAddr + "/AVTransport/control", work
}

func TestRound26DLNAReceiverUsesBuiltinWithIINADefault(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the external player fixture is a shell executable")
	}
	dir := t.TempDir()
	handoff := filepath.Join(dir, "handoff")
	script := []byte("#!/bin/sh\n: > \"$ROUND26_HANDOFF\"\n")
	for _, name := range []string{"open", "iina"} {
		if err := os.WriteFile(filepath.Join(dir, name), script, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("ROUND26_HANDOFF", handoff)
	a, control, work := round26Receiver(t)
	a.settings.defaultPlayer = "IINA"
	opens := 0
	a.openPlayerFn = func() { opens++ }

	client := dlna.NewClient(nil)
	const stream = "http://media.test/demo-a.mp4"
	if err := client.SetAVTransportURI(t.Context(), control, stream, "demo-a"); err != nil {
		t.Fatal(err)
	}
	round23Await(t, work)()
	if opens != 1 || !a.player.sessionActive || a.activePlayerURL() != stream {
		t.Errorf("SetAVTransportURI opened %d windows, active=%t, URL=%q", opens, a.player.sessionActive, a.activePlayerURL())
	}

	// Force Play to reopen the session so both SOAP actions exercise the default-player routing.
	a.closePlayerSession()
	if err := client.Play(t.Context(), control); err != nil {
		t.Fatal(err)
	}
	round23Await(t, work)()
	if opens != 2 || !a.player.sessionActive || !a.player.playing || a.activePlayerURL() != stream {
		t.Errorf("Play opened %d windows, active=%t, playing=%t, URL=%q", opens, a.player.sessionActive, a.player.playing, a.activePlayerURL())
	}
	if _, err := os.Stat(handoff); !os.IsNotExist(err) {
		t.Fatalf("received media reached the external player: stat=%v", err)
	}
}

func TestRound26DLNAReceiverClearAndStopTearDownPlayback(t *testing.T) {
	for _, action := range []string{"clear URI", "Stop"} {
		t.Run(action, func(t *testing.T) {
			a, control, work := round26Receiver(t)
			client := dlna.NewClient(nil)
			if err := client.SetAVTransportURI(t.Context(), control, "http://media.test/demo-a.mp4", "demo-a"); err != nil {
				t.Fatal(err)
			}
			round23Await(t, work)()
			if !a.player.sessionActive || a.player.channel.Name() != "demo-a" {
				t.Fatal("the fixture did not start received playback")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			a.player.loadCancel = cancel
			a.player.loading = true
			a.dlnaPosNano.Store(int64(time.Second))
			a.dlnaDurNano.Store(int64(time.Minute))
			if action == "Stop" {
				if err := client.Stop(t.Context(), control); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := client.SetAVTransportURI(t.Context(), control, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			round23Await(t, work)()
			if a.dlnaLastReceivedURL != "" || a.dlnaLastReceivedTitle != "" || a.player.playing ||
				a.player.sessionActive || a.player.channel != nil || a.player.loading || ctx.Err() == nil ||
				a.dlnaPosNano.Load() != 0 || a.dlnaDurNano.Load() != 0 {
				t.Fatalf("received media survived %s: url=%q title=%q channel=%v playing=%t active=%t loading=%t cancel=%v position=%d duration=%d",
					action, a.dlnaLastReceivedURL, a.dlnaLastReceivedTitle, a.player.channel, a.player.playing,
					a.player.sessionActive, a.player.loading, ctx.Err(), a.dlnaPosNano.Load(), a.dlnaDurNano.Load())
			}
			if action == "clear URI" {
				if err := client.Play(t.Context(), control); err == nil {
					t.Fatal("Play accepted an empty receiver URI")
				}
				a.dlnaRecv.OnReceive(dlna.ReceivedMedia{Action: "Play"})
				round23Await(t, work)()
				if a.player.sessionActive || a.player.channel != nil {
					t.Fatal("Play reopened the cleared channel")
				}
			}
		})
	}
}

func TestRound26FiniteSubtitleOverlayFollowsMediaPosition(t *testing.T) {
	a := &app{}
	a.player.isLocalFile = true
	a.player.subtitleMode = 2
	a.player.playing = true
	caption := subtitle.LiveSubtitleLine{Original: "demo-a", MediaStart: 3 * time.Second, MediaEnd: 4 * time.Second}
	a.player.subLiveLines = []subtitle.LiveSubtitleLine{caption}
	pos := 4 * time.Second
	view := ui.NewTester(func(c *ui.Context) { a.renderPlayerSubtitleOverlay(c, pos) }, 480, 300)
	if !view.HasText("demo-a") {
		t.Fatalf("caption missing at 00:04: %v", view.Texts())
	}
	pos = time.Minute
	view.Frame()
	if view.HasText("demo-a") {
		t.Fatal("00:04 caption still visible at 01:00")
	}

	// Keep capture offline while exercising the session lifecycle and its queued callback.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var queued []func()
	a.appCtx = ctx
	a.dispatchFn = func(fn func()) { queued = append(queued, fn) }
	a.player.localPath = "demo-a.mp4"
	a.startCurrentLiveSubtitleSession(4 * time.Second)
	oldSession := a.player.subSession
	if oldSession == nil {
		t.Fatal("fixture failed to start a subtitle session")
	}
	if err := oldSession.FeedCaption(t.Context(), "demo-a", false); err != nil {
		t.Fatal(err)
	}
	a.player.subLiveLines = []subtitle.LiveSubtitleLine{caption}
	a.seekPlayerTo(time.Minute, 2*time.Minute)
	if len(a.player.subLiveLines) != 0 || a.player.subSession == nil || a.player.subSession == oldSession {
		t.Fatal("seek did not clear captions and replace the capture session")
	}
	queued[0]()
	if len(a.player.subLiveLines) != 0 {
		t.Fatal("callback from the old session restored a stale caption")
	}
	a.player.subLiveLines = []subtitle.LiveSubtitleLine{
		{Original: "demo-b", MediaStart: time.Minute, MediaEnd: time.Minute + 4*time.Second},
	}
	view.Frame()
	if !view.HasText("demo-b") {
		t.Fatalf("caption missing for the new position: %v", view.Texts())
	}
}

type round26VideoDecoder struct{ staticFrameDecoder }

func (*round26VideoDecoder) Duration() time.Duration { return 2 * time.Minute }

func (d *round26VideoDecoder) Next() (ui.VideoFrame, error) {
	frame, err := d.staticFrameDecoder.Next()
	frame.Duration = d.Duration()
	return frame, err
}

func TestRound26RewindDeletesPlaybackCheckpoint(t *testing.T) {
	const duration = 2 * time.Minute
	for _, tc := range []struct {
		name     string
		target   time.Duration
		attached bool
	}{
		{"attached rewind", time.Second, true},
		{"headless rewind", time.Second, false},
		{"near end", duration - time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{store: openMemoryStore(t), disableVideoOpen: true}
			a.settings.recordPlaybackProgress = true
			ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: "file:///demo-a.mp4"}
			open := func() { a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0) }
			attach := func() *ui.VideoPlayer {
				t.Helper()
				vp, err := ui.NewVideoPlayer(&round26VideoDecoder{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(vp.Close)
				a.player.video, a.player.videoReqID = vp, a.player.loadReqID
				return vp
			}
			open()
			id, _ := a.currentPlaybackProgressID()
			attach().Seek(30 * time.Second)
			a.closePlayerSession()
			open()
			if a.player.resumeSec != 30 {
				t.Fatalf("fixture did not load the original checkpoint: %g", a.player.resumeSec)
			}
			if tc.attached {
				attach().Seek(30 * time.Second)
			}
			a.seekPlayerTo(tc.target, duration)
			if want := tc.target.Seconds() / duration.Seconds(); a.player.seekPos != want {
				t.Errorf("seek progress = %g, want %g", a.player.seekPos, want)
			}
			a.closePlayerSession()
			if saved, ok, err := a.store.GetPlaybackProgress(id); err != nil || ok || a.player.resumeSec != 0 {
				t.Errorf("close left a checkpoint: saved=%+v, present=%t, error=%v, resumeSec=%g", saved, ok, err, a.player.resumeSec)
			}
			open()
			if a.player.resumeSec != 0 {
				t.Errorf("reopened player would resume at %g seconds", a.player.resumeSec)
			}
		})
	}
}
