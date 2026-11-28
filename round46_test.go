package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/source"
	"kankan/internal/store"
	"kankan/internal/subtitle"
)

const (
	round46Duration = 30 * time.Second
	round46Seek     = 12 * time.Second
)

type round46VideoDecoder struct{ staticFrameDecoder }

func (*round46VideoDecoder) Duration() time.Duration { return round46Duration }

func (d *round46VideoDecoder) Next() (ui.VideoFrame, error) {
	frame, err := d.staticFrameDecoder.Next()
	frame.Duration = d.Duration()
	return frame, err
}

func TestRound46StalkerAccountsWithSameListedURLResumeIndependently(t *testing.T) {
	const macA, macB = "02:00:00:00:00:AB", "02:00:00:00:00:AC"
	mediaPaths := map[string]string{macA: "/demo-a.mp4", macB: "/demo-b.mp4"}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/demo-a.mp4" || r.URL.Path == "/demo-b.mp4" {
			_, _ = io.WriteString(w, r.URL.Path)
			return
		}
		listed := "ffmpeg http://" + r.Host + "/demo-listed.mp4"
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("action") {
		case "handshake", "get_profile":
			_, _ = io.WriteString(w, `{"js":{"token":"demo-a"}}`)
		case "get_all_channels":
			_, _ = fmt.Fprintf(w, `{"js":{"data":[{"id":"1","name":"demo-a","cmd":%q}]}}`, listed)
		case "create_link":
			cookie, err := r.Cookie("mac")
			if err != nil {
				http.Error(w, "missing MAC", http.StatusBadRequest)
				return
			}
			mac, _ := url.QueryUnescape(cookie.Value)
			path := mediaPaths[mac]
			if path == "" || r.URL.Query().Get("cmd") != listed {
				http.Error(w, "unexpected account or command", http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprintf(w, `{"js":{"cmd":%q}}`, "ffmpeg http://"+r.Host+path)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)
	endpoint := origin.URL + "/portal.php"
	makeConfig := func(id, mac string) *model.Config {
		t.Helper()
		client := &source.StalkerClient{PortalURL: endpoint, MAC: mac, Client: origin.Client()}
		listed, err := client.FetchLive(t.Context())
		if err != nil || len(listed.Channels) != 1 {
			t.Fatalf("FetchLive(%s) = %+v, %v", id, listed, err)
		}
		if got := listed.Channels[0].URL(); got != origin.URL+"/demo-listed.mp4" {
			t.Fatalf("listed URL = %q", got)
		}
		return &model.Config{
			ID: id, Type: model.ConfigTypeStalker, RemoteURL: endpoint, Password: mac,
			Channels: listed.Channels, MetaData: listed.MetaData,
		}
	}
	cfgA, cfgB := makeConfig("demo-a", macA), makeConfig("demo-b", macB)
	a := newTestAppWithStore(t)
	a.appCtx = t.Context()
	a.enableAutoProbes = true
	a.settings.enableEPG = false
	a.settings.recordPlaybackProgress = true
	a.settings.clearVideoOnSwitch = true
	a.settings.defaultPlayer = "自动 1"
	a.settings.autoDeinterlace = false
	a.settings.homePodMode = false
	a.configs = []*model.Config{cfgA, cfgB}
	work := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { work <- fn }
	var openedMedia string
	a.testOpenVideoURL = func(localURL string) (*ui.VideoPlayer, error) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, localURL, nil)
		if err != nil {
			return nil, err
		}
		resp, err := origin.Client().Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("resolved media HTTP %d: %v", resp.StatusCode, err)
		}
		openedMedia = string(body)
		return ui.NewVideoPlayer(&round46VideoDecoder{})
	}
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 600)
	open := func(cfg *model.Config, want time.Duration) string {
		t.Helper()
		a.openChannelInPlayerWithAutoplay(cfg.ID, cfg.Channels[0], cfg.Channels, nil, 0, false)
		for a.player.loading {
			round23Await(t, work)()
		}
		if !a.hasCurrentAttachedVideo() || a.player.relaySess == nil {
			t.Fatalf("playback failed: %s", a.player.loadErr)
		}
		path := mediaPaths[cfg.Password]
		if got := a.player.relaySess.OriginalURL; got != origin.URL+path || openedMedia != path {
			t.Fatalf("resolved URL = %q, opened media = %q, want %q", got, openedMedia, path)
		}
		view.Frame()
		round46CheckPosition(t, a, want)
		id, kind := a.currentPlaybackProgressID()
		wantID := "stalker:" + endpoint + "\x00" + strings.ToLower(cfg.Password) + "\x00ffmpeg " + cfg.Channels[0].URL()
		if id != wantID || kind != "network" {
			t.Errorf("progress ID = %q (%s), want %q (network)", id, kind, wantID)
		}
		return id
	}
	idA := open(cfgA, 0)
	a.seekPlayerTo(round46Seek, round46Duration)
	a.closePlayerSession()
	saved, ok, err := a.store.GetPlaybackProgress(idA)
	if err != nil || !ok || saved.PositionSec != round46Seek.Seconds() {
		t.Fatalf("account A checkpoint = %+v, present=%t, error=%v", saved, ok, err)
	}
	idB := open(cfgB, 0)
	if idB == idA {
		t.Fatalf("both accounts used %q", idA)
	}
	a.closePlayerSession()
	open(cfgA, round46Seek)
	a.closePlayerSession()
}

func TestRound46PlaybackRestartPreservesPosition(t *testing.T) {
	for _, received := range []bool{false, true} {
		name := "recording disabled"
		if received {
			name = "DLNA received"
		}
		t.Run(name, func(t *testing.T) {
			const stream = "http://127.0.0.1/demo-a.mp4"
			st, err := store.Open(filepath.Join(t.TempDir(), "demo-a.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			a := &app{disableVideoOpen: true}
			var checkDLNA func()
			var startDLNA func()
			if received {
				var control string
				var work <-chan func()
				a, control, work = round26Receiver(t)
				client := dlna.NewClient(nil)
				if err := client.SetAVTransportURI(t.Context(), control, stream, "demo-a"); err != nil {
					t.Fatal(err)
				}
				round23Await(t, work)()
				startDLNA = func() {
					t.Helper()
					if err := client.Play(t.Context(), control); err != nil {
						t.Fatal(err)
					}
					round23Await(t, work)()
					if err := client.Pause(t.Context(), control); err != nil {
						t.Fatal(err)
					}
					round23Await(t, work)()
				}
				checkDLNA = func() {
					t.Helper()
					info, err := client.GetPositionInfo(t.Context(), control)
					if err != nil || info.RelTime != round46Seek || info.TrackDuration != round46Duration {
						t.Fatalf("DLNA position = %+v, error=%v, want %s of %s", info, err, round46Seek, round46Duration)
					}
				}
			} else {
				ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: stream}
				a.openChannelInPlayerWithAutoplay("", ch, []model.Channel{ch}, nil, 0, false)
				checkDLNA = func() {}
			}
			a.appCtx = t.Context()
			a.store = st
			a.settings.language = "简体中文"
			a.settings.recordPlaybackProgress = received
			a.settings.clearVideoOnSwitch = true
			a.settings.videoEnhanceEnabled = true
			probeTarget := filepath.Join(t.TempDir(), "demo-a.mp4")
			attach := func() {
				a.attachVideoPlayer(newRound27Video(t, &round46VideoDecoder{}), nil, nil, nil,
					probeTarget, "", nil, "", false, false, a.player.loadReqID)
			}
			t.Cleanup(a.closePlayerSession)
			attach()
			if startDLNA != nil {
				startDLNA()
			}
			a.seekPlayerTo(round46Seek, round46Duration)
			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 600)
			round46CheckPosition(t, a, round46Seek)
			checkDLNA()

			for _, toggle := range []struct {
				item    string
				enabled *bool
			}{
				{"帧率增强（2x 倍帧）", &a.player.frameInterp},
				{"画质增强 (反交错/硬件超分)", &a.player.qualityEnhance},
			} {
				reqID := a.player.loadReqID
				round46ToggleEnhance(t, view, toggle.item)
				if !*toggle.enabled || a.player.loadReqID == reqID || a.player.video != nil {
					t.Fatalf("%s did not restart playback", toggle.item)
				}
				// If another restart begins before attachment, only the queued seek can supply the duration.
				a.restartPlayerPlayback()
				if seek := a.player.pendingSeek; seek == nil || !seek.needsApply || seek.target != round46Seek ||
					seek.duration != round46Duration || a.player.seekPos != 0.4 || !a.player.appliedResume {
					t.Fatalf("restart seek = %+v, slider=%v, applied resume=%t", seek, a.player.seekPos, a.player.appliedResume)
				}
				checkDLNA()
				attach()
				view.Frame()
				round46CheckPosition(t, a, round46Seek)
				checkDLNA()
			}
			a.closePlayerSession()
			if saved, ok, err := st.GetPlaybackProgress("net:" + stream); err != nil || ok {
				t.Fatalf("restart wrote a bookmark: %+v, present=%t, error=%v", saved, ok, err)
			}
		})
	}
}

func TestRound46RestartReextractsEmbeddedSubtitlesAndKeepsSidecar(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the interrupted FFmpeg fixture uses a POSIX shell")
	}
	ffmpeg, ffErr := exec.LookPath("ffmpeg")
	_, fpErr := exec.LookPath("ffprobe")
	if ffErr != nil || fpErr != nil {
		t.Skip("FFmpeg and FFprobe are required")
	}
	dir := t.TempDir()
	captions := filepath.Join(dir, "demo-a.srt")
	media := filepath.Join(dir, "demo-a.mkv")
	const raw = "1\n00:00:01,000 --> 00:00:02,000\ndemo-a\n\n2\n00:00:03,000 --> 00:00:04,000\ndemo-b\n"
	if err := os.WriteFile(captions, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", captions,
		"-map", "0:s:0", "-c:s", "srt", media).CombinedOutput(); err != nil {
		t.Fatalf("generate subtitle fixture: %v\n%s", err, out)
	}

	// The first extraction publishes exactly one complete cue and stays active until canceled.
	t.Setenv("ROUND46_FFMPEG", ffmpeg)
	t.Setenv("ROUND46_FIRST_EXTRACTION", filepath.Join(dir, "demo-first"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("KANKAN_ASR_MODEL_DIR", t.TempDir())
	round27Executable(t, dir, "ffmpeg", `
if [ ! -e "$ROUND46_FIRST_EXTRACTION" ]; then
    : > "$ROUND46_FIRST_EXTRACTION"
    printf 'WEBVTT\n\n00:00:01.000 --> 00:00:02.000\ndemo-a\n\n'
    exec /bin/sleep 30
fi
exec "$ROUND46_FFMPEG" "$@"
`)

	work := make(chan func(), 16)
	a := &app{appCtx: t.Context(), disableVideoOpen: true, dispatchFn: func(fn func()) { work <- fn }}
	a.settings.language = "简体中文"
	a.settings.videoEnhanceEnabled = true
	a.settings.clearVideoOnSwitch = true
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.mkv"}
	a.openChannelInPlayerWithAutoplay("", ch, []model.Channel{ch}, nil, 0, true)
	t.Cleanup(a.closePlayerSession)
	a.player.subtitleMode = 1
	attach := func() {
		a.attachVideoPlayer(newRound27Video(t, &round46VideoDecoder{}), nil, nil, nil,
			media, "", nil, "", false, false, a.player.loadReqID)
	}
	attach()
	awaitCues := func(count int) {
		t.Helper()
		for len(a.player.subCues) < count {
			round23Await(t, work)()
		}
		if !a.player.subFromEmbedded || !slices.Equal(a.player.subCues, subtitle.ParseAuto(raw)[:count]) {
			t.Fatalf("expected %d embedded cues, got %v", count, a.player.subCues)
		}
	}
	awaitCues(1)
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 600)
	round46ToggleEnhance(t, view, "帧率增强（2x 倍帧）")
	if !a.player.frameInterp || len(a.player.subCues) != 0 || a.player.subFromEmbedded || a.player.subEmbedCancel != nil {
		t.Fatalf("restart left embedded extraction state: %v", a.player.subCues)
	}
	attach()
	awaitCues(2)

	// Install a parsed sidecar with live ASR mode selected, as the sidecar import path allows.
	a.stopPlayerSubtitles()
	sidecar := subtitle.ParseAuto("1\n00:00:01,000 --> 00:00:02,000\ndemo-c\n")
	a.player.subCues, a.player.subStatus, a.player.subtitleMode = sidecar, "demo-b.srt", 3
	round46ToggleEnhance(t, view, "帧率增强（2x 倍帧）")
	attach()
	view.Frame()
	if a.player.frameInterp || !a.player.playing || !slices.Equal(a.player.subCues, sidecar) ||
		a.player.subStatus != "demo-b.srt" || a.player.subFromEmbedded ||
		a.player.subSession != nil || a.player.subASRCancel != nil {
		t.Fatalf("sidecar = %v, status=%q, ASR active=%t", a.player.subCues, a.player.subStatus, a.player.subSession != nil)
	}
}

func round46ToggleEnhance(t *testing.T, view *ui.Tester, item string) {
	t.Helper()
	view.Frame()
	if err := view.Click("画面增强"); err != nil {
		t.Fatal(err)
	}
	if err := view.ChooseMenuItem(item); err != nil {
		t.Fatal(err)
	}
}

func round46CheckPosition(t *testing.T, a *app, want time.Duration) {
	t.Helper()
	if pos, decoded := a.currentPlayerPosition(), a.player.video.Position(); pos != want || decoded != want ||
		a.player.seekPos != want.Seconds()/round46Duration.Seconds() {
		t.Fatalf("position=%s, decoder=%s, slider=%v, want %s of %s", pos, decoded, a.player.seekPos, want, round46Duration)
	}
}
