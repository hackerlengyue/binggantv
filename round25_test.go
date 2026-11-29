package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/model"
)

func TestRound25DLNATransportControlsDisabledDuringStop(t *testing.T) {
	ctrl, device := round23Renderer(t, func(*http.Request, string) {})
	if err := ctrl.Cast(t.Context(), device, "demo-a", "http://media.test/demo-a.mp4", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseStop) })
	defer release()

	a := &app{dlnaCtrl: ctrl}
	a.settings.language = "简体中文"
	a.player.dlnaStatus = ctrl.Status()
	a.player.dlnaStatus.Error = "demo-a"
	a.player.dlnaVolume, a.player.dlnaSeekPos = 25, 0.25
	view := ui.NewTester(func(c *ui.Context) { a.renderPlayerDLNABody(c, true, time.Minute, true) }, 460, 500)
	clickSliders := func() {
		t.Helper()
		for _, label := range []string{"音量", "进度"} {
			bounds, ok := view.Find(label)
			if !ok {
				t.Fatalf("missing slider row %q", label)
			}
			view.ClickAt(350, bounds.Y+bounds.H/2)
		}
	}

	// Confirm the clicks reach both tracks while the sliders are enabled.
	clickSliders()
	if a.player.dlnaVolume == 25 || a.player.dlnaSeekPos == 0.25 {
		t.Fatal("slider clicks did not reach the enabled controls")
	}
	a.player.dlnaVolume, a.player.dlnaSeekPos = 25, 0.25
	view.Frame()

	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.testBeforeDLNAStop = func(uint64) {
		close(stopEntered)
		<-releaseStop
	}
	if err := view.Click("停止投屏"); err != nil {
		t.Fatal(err)
	}
	if st := a.player.dlnaStatus; st.State != dlna.CastStopping || st.Error != "" {
		t.Errorf("status immediately after clicking Stop = %+v", st)
	}
	round23Await(t, stopEntered)
	if ctrl.Status().State != dlna.CastCasting {
		t.Fatal("Stop fixture must hold the worker before it updates the controller")
	}
	for _, button := range []string{"播放", "暂停", "静音"} {
		if err := view.Click(button); err != nil {
			t.Fatal(err)
		}
	}
	clickSliders()
	if a.player.dlnaCmdCtx != nil || a.player.dlnaMuted || a.player.dlnaVolume != 25 || a.player.dlnaSeekPos != 0.25 {
		t.Errorf("transport controls accepted input during Stop: command=%t mute=%t volume=%g seek=%g",
			a.player.dlnaCmdCtx != nil, a.player.dlnaMuted, a.player.dlnaVolume, a.player.dlnaSeekPos)
	}

	release()
	for a.player.dlnaStatus.State == dlna.CastStopping {
		round23Await(t, work)()
	}
	if a.player.dlnaStatus.State != dlna.CastIdle {
		t.Errorf("completed Stop left state %s", a.player.dlnaStatus.State)
	}
}

func TestRound25DLNAReceiverPlayReopensClosedPlayer(t *testing.T) {
	for _, play := range []dlna.ReceivedMedia{
		{Action: "Play", URL: "http://media.test/demo-a.mp4"},
		{Action: "Play"},
	} {
		name := "explicit URL"
		if play.URL == "" {
			name = "remembered URL"
		}
		t.Run(name, func(t *testing.T) {
			a := &app{
				disableVideoOpen: true,
				dispatchFn:       func(fn func()) { fn() },
				dlnaRecv:         &dlna.Receiver{FriendlyName: "demo-a", DisableSSDP: true},
			}
			opens := 0
			a.openPlayerFn = func() { opens++ }
			a.startDLNAReceiver()
			if !a.dlnaRecvRunning {
				t.Fatalf("start receiver: %s", a.dlnaRecvErr)
			}
			t.Cleanup(a.stopDLNAReceiver)
			const stream = "http://media.test/demo-a.mp4"
			a.dlnaRecv.OnReceive(dlna.ReceivedMedia{Action: "SetAVTransportURI", URL: stream, Title: "demo-a"})

			// Model the loading state of a player that has not attached the video yet.
			a.player.loading = true
			a.player.playing = false
			a.dlnaRecv.OnReceive(play)
			if opens != 1 || !a.player.sessionActive || !a.player.playing {
				t.Fatalf("Play during loading opened %d windows, active=%t, playing=%t", opens, a.player.sessionActive, a.player.playing)
			}

			a.closePlayerSession()
			if a.player.sessionActive {
				t.Fatal("closed player still reports an active session")
			}
			closedReqID := a.player.loadReqID
			a.dlnaRecv.OnReceive(play)
			if opens != 2 || a.player.loadReqID <= closedReqID || !a.player.sessionActive || !a.player.playing {
				t.Fatalf("Play after close opened %d windows, previous/current request=%d/%d, active=%t, playing=%t",
					opens, closedReqID, a.player.loadReqID, a.player.sessionActive, a.player.playing)
			}
			if a.activePlayerURL() != stream || a.player.channel.Name() != "demo-a" {
				t.Fatalf("reopened channel = %q at %q", a.player.channel.Name(), a.activePlayerURL())
			}
		})
	}
}

func TestRound25EPGRefreshFetchesNewProgramme(t *testing.T) {
	var requests atomic.Int32
	now := time.Now().UTC()
	refreshStarted := make(chan struct{}, 1)
	releaseRefresh := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseRefresh) })
	defer release()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		title := "demo-a"
		if hits := requests.Add(1); hits > 1 {
			title = "demo-b"
			if hits == 2 {
				refreshStarted <- struct{}{}
				select {
				case <-releaseRefresh:
				case <-r.Context().Done():
					return
				}
			}
		}
		fmt.Fprintf(w, `<tv><channel id="demo"><display-name>demo</display-name></channel>
<programme channel="demo" start="%s" stop="%s"><title>%s</title></programme></tv>`,
			now.Add(-time.Hour).Format("20060102150405 -0700"), now.Add(time.Hour).Format("20060102150405 -0700"), title)
	}))
	t.Cleanup(server.Close)

	cacheDir := t.TempDir()
	a := &app{epgMgr: epg.NewManager(cacheDir, time.Hour), httpClient: server.Client()}
	a.settings.language = "简体中文"
	work := make(chan func(), 1)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.settings.enableEPG = true
	a.settings.epgDefaultURL = server.URL + "/guide.xml"
	a.player.channel = model.Channel{model.KeyName: "demo", model.KeyTvgID: "demo"}
	view := ui.NewTester(a.renderPlayerEPGDrawer, 460, 320)

	assertProgramme := func(title string, hits int32, fromCache bool) {
		t.Helper()
		round23Await(t, work)()
		view.Frame()
		result := a.player.epgResult
		if requests.Load() != hits || !view.HasText(title) || result == nil || len(result.Attempts) != 1 ||
			result.Attempts[0].FromCache != fromCache {
			t.Fatalf("EPG requests=%d, texts=%v, result=%+v, want %d requests and %s (cached=%t)",
				requests.Load(), view.Texts(), result, hits, title, fromCache)
		}
	}

	a.loadPlayerEPGAsync()
	assertProgramme("demo-a", 1, false)
	a.loadPlayerEPGAsync()
	assertProgramme("demo-a", 1, true)

	if err := view.Click("刷新"); err != nil {
		t.Fatal(err)
	}
	round23Await(t, refreshStarted)
	// Non-destructive force refresh preserves the previous cached guide while the
	// replacement request is still in flight (so a timeout does not erase it),
	// then replaces both memory and disk once the fresh guide downloads.
	release()
	assertProgramme("demo-b", 2, false)

	// A new cache manager must also see the refreshed guide on disk.
	a.epgMgr = epg.NewManager(cacheDir, time.Hour)
	a.loadPlayerEPGAsync()
	assertProgramme("demo-b", 2, true)
}
