package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/subtitle"
)

const round27MediaURL = "http://127.0.0.1/demo-a.mp4"

func TestRound27HTTPSubtitleOverlayUsesMediaTime(t *testing.T) {
	a := &app{}
	a.player.channel = model.Channel{model.KeyURL: round27MediaURL}
	a.player.video = newRound27Video(t, &round26VideoDecoder{})
	a.player.subtitleMode = 2
	a.player.subLiveLines = []subtitle.LiveSubtitleLine{
		{Original: "demo-a", MediaStart: 3 * time.Second, MediaEnd: 4 * time.Second},
	}
	pos := 4 * time.Second
	view := ui.NewTester(func(c *ui.Context) { a.renderPlayerSubtitleOverlay(c, pos) }, 480, 300)
	if !view.HasText("demo-a") {
		t.Fatal("caption missing at its media timestamp")
	}
	pos = time.Minute
	view.Frame()
	if view.HasText("demo-a") {
		t.Fatal("caption remained visible after playback moved past its timestamp")
	}
}

func TestRound27ReceiverPreparesPausedAndClearsControls(t *testing.T) {
	a, control, work := round26Receiver(t)
	client := dlna.NewClient(nil)
	if err := client.SetAVTransportURI(t.Context(), control, round27MediaURL, "demo-a"); err != nil {
		t.Fatal(err)
	}
	round23Await(t, work)()
	if !a.player.sessionActive || a.player.playing {
		t.Errorf("SetAVTransportURI left active=%t playing=%t", a.player.sessionActive, a.player.playing)
	}
	a.player.playlistConfigIDs = []string{"demo-a"}
	a.player.playlistIdx = 1
	a.player.configID = "demo-a"
	a.player.lookback = &player.LookBackSession{CatchupURL: round27MediaURL}
	a.player.seekPos = 0.5
	if err := client.Seek(t.Context(), control, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	round23Await(t, work)()
	if err := client.Stop(t.Context(), control); err != nil {
		t.Fatal(err)
	}
	round23Await(t, work)()
	a.togglePlayerPlayPause()
	a.switchPlayerChannel(1, true)
	if a.player.playing || a.player.channel != nil || a.player.sessionActive ||
		a.player.playlist != nil || a.player.playlistConfigIDs != nil || a.player.playlistIdx != 0 ||
		a.player.configID != "" || a.player.lookback != nil || a.player.pendingSeek != nil ||
		a.player.seekPos != 0 || a.dlnaPendingSeek != nil || a.dlnaPosNano.Load() != 0 {
		t.Fatalf("local controls revived stopped receiver playback, URL=%q", a.activePlayerURL())
	}
}

func TestRound27CheckpointDeletesAtFiveSecondsRemaining(t *testing.T) {
	const duration = 2 * time.Minute
	a := &app{store: openMemoryStore(t), disableVideoOpen: true}
	a.settings.recordPlaybackProgress = true
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: round27MediaURL}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	a.player.video = newRound27Video(t, &round26VideoDecoder{})
	a.player.videoReqID = a.player.loadReqID
	id, _ := a.currentPlaybackProgressID()
	a.seekPlayerTo(duration-5*time.Second-time.Millisecond, duration)
	a.saveActivePlaybackProgress()
	if saved, ok, err := a.store.GetPlaybackProgress(id); err != nil || !ok || saved.PositionSec != 114.999 {
		t.Fatalf("checkpoint before boundary: saved=%+v present=%t error=%v", saved, ok, err)
	}
	a.seekPlayerTo(duration-5*time.Second, duration)
	a.saveActivePlaybackProgress()
	if saved, ok, err := a.store.GetPlaybackProgress(id); err != nil || ok {
		t.Fatalf("checkpoint at boundary: saved=%+v present=%t error=%v", saved, ok, err)
	}
}

func TestRound27RemoteLogoRetriesFirst503(t *testing.T) {
	var pngBody bytes.Buffer
	if err := png.Encode(&pngBody, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(pngBody.Bytes())
	}))
	defer server.Close()
	callbacks := make(chan func(), 2)
	a := &app{dispatchFn: func(fn func()) { callbacks <- fn }}
	logoURL := server.URL + "/demo-a.png"
	a.getRemoteLogoBitmap(nil, nil, logoURL)
	round23Await(t, callbacks)()
	if len(a.remoteLogoBitmaps) != 0 {
		t.Errorf("503 populated bitmap cache: %v", a.remoteLogoBitmaps)
	}
	if got := a.getRemoteLogoBitmap(nil, nil, logoURL); got != nil {
		t.Fatal("lookup returned a bitmap before recovery")
	}
	if len(a.remoteLogoInFlight) != 1 {
		t.Fatal("lookup did not retry the first transient failure")
	}
	round23Await(t, callbacks)()
	if a.getRemoteLogoBitmap(nil, nil, logoURL) == nil || hits.Load() != 2 {
		t.Fatalf("503 then PNG left %d requests and no usable cache entry", hits.Load())
	}
	if len(a.remoteLogoFailCount) != 0 || len(a.remoteLogoRetryAfter) != 0 {
		t.Fatal("successful retry left failure state in the cache")
	}
}

func TestRound27ExplicitExternalHeadersBlocked(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	a := &app{}
	ch := model.Channel{
		model.KeyName:       "demo-a",
		model.KeyURL:        round27MediaURL,
		model.KeyHTTPHeader: "X-Demo: sample-header",
	}
	a.launchChannelInExternal("", ch, "IINA")
	if len(a.pendingToasts) != 1 || !strings.Contains(a.pendingToasts[0].Title, "特定的 header") {
		t.Fatalf("notices = %+v, want custom-header refusal", a.pendingToasts)
	}
	if len(a.recentPlayed) != 0 {
		t.Fatalf("blocked external launch recorded history: %+v", a.recentPlayed)
	}
}

func newRound27Video(t *testing.T, decoder ui.VideoDecoder) *ui.VideoPlayer {
	t.Helper()
	vp, err := ui.NewVideoPlayer(decoder)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(vp.Close)
	return vp
}

func TestRound27IINAHeaderPolicyAndLocalPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("external player fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	handoff := filepath.Join(dir, "handoff")
	t.Setenv("PATH", dir)
	t.Setenv("ROUND27_HANDOFF", handoff)
	for _, name := range []string{"open", "iina"} {
		round27Executable(t, dir, name, `
for arg do printf '%s' "$arg"; done > "$ROUND27_HANDOFF.tmp"
exec /bin/mv "$ROUND27_HANDOFF.tmp" "$ROUND27_HANDOFF"
`)
	}

	for _, tc := range []struct {
		name    string
		headers map[string]string
		channel model.Channel
		global  string
	}{
		{name: "channel header", channel: model.Channel{model.KeyHTTPHeader: "X-Demo: sample-header"}},
		{name: "config user agent", headers: map[string]string{"User-Agent": "sample-header"}},
		{name: "channel referer", channel: model.Channel{model.KeyHTTPReferrer: "http://127.0.0.1/demo-b"}},
		{name: "global header", global: "X-Demo: sample-header"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{disableVideoOpen: true, dispatchFn: func(fn func()) { fn() }}
			a.settings.defaultPlayer = "IINA"
			a.settings.customHTTPHeaders = tc.global
			a.configs = []*model.Config{{ID: "demo-a", Headers: tc.headers}}
			ch := tc.channel.Clone()
			if ch == nil {
				ch = make(model.Channel)
			}
			ch[model.KeyName], ch[model.KeyURL] = "demo-a", round27MediaURL
			a.openChannelInPlayerFromConfig("demo-a", ch, nil, 0)
			if !a.player.sessionActive || a.activePlayerURL() != round27MediaURL || len(a.pendingToasts) != 1 ||
				!strings.Contains(a.pendingToasts[0].Title, "特定的 header") || len(a.recentPlayed) != 1 {
				t.Fatalf("default IINA failed to fall back with a notice: active=%t URL=%q notices=%+v history=%d",
					a.player.sessionActive, a.activePlayerURL(), a.pendingToasts, len(a.recentPlayed))
			}
		})
	}
	a := &app{disableVideoOpen: true, dispatchFn: func(fn func()) { fn() }}
	a.settings.defaultPlayer = "IINA"
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: round27MediaURL, model.KeyHTTPUserAgent: defaultPlatformUserAgent()}
	if err := a.externalLaunchHeaderError(nil, ch); err != nil {
		t.Fatalf("platform default User-Agent blocked external playback: %v", err)
	}
	localPath := filepath.Join(dir, "demo-a demo-b.mp4")
	ch[model.KeyURL] = (&url.URL{Scheme: "file", Path: localPath}).String()
	ch[model.KeyHTTPHeader] = "X-Demo: sample-header"
	a.openChannelInPlayerFromConfig("", ch, nil, 0)
	if a.player.sessionActive || len(a.recentPlayed) != 1 {
		t.Fatalf("local file did not hand off to IINA: active=%t history=%d", a.player.sessionActive, len(a.recentPlayed))
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, err := os.ReadFile(handoff)
		if err == nil {
			if !strings.HasSuffix(string(data), localPath) && !strings.HasSuffix(string(data), url.QueryEscape(localPath)) {
				t.Fatalf("IINA target was not a normalized path: %q", data)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRound27IINAFallbackPassesHeadersToRelay(t *testing.T) {
	headers := make(chan http.Header, 1)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:10,\ndemo-a.ts\n")
	}))
	defer origin.Close()
	t.Setenv("PATH", t.TempDir())
	relay := player.NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	callbacks := make(chan func(), 1)
	a := &app{
		appCtx:           t.Context(),
		enableAutoProbes: true,
		relaySrv:         relay,
		dispatchFn:       func(fn func()) { callbacks <- fn },
	}
	a.settings.defaultPlayer = "IINA"
	a.settings.hlsVariantPreselect = true
	ch := model.Channel{
		model.KeyName:          "demo-a",
		model.KeyURL:           origin.URL + "/demo-a.m3u8",
		model.KeyHTTPHeader:    "X-Demo: sample-header",
		model.KeyHTTPReferrer:  origin.URL + "/demo-b",
		model.KeyHTTPUserAgent: "sample-header",
	}
	a.openChannelInPlayerFromConfig("", ch, nil, 0)
	got := round23Await(t, headers)
	if got.Get("X-Demo") != "sample-header" || got.Get("User-Agent") != "sample-header" ||
		got.Get("Referer") != origin.URL+"/demo-b" {
		t.Fatalf("built-in relay received headers %v", got)
	}
	// Wait for the relay to finish preparing. The native player is covered by the decoder fixtures.
	round23Await(t, callbacks)
}

type round27DurationDecoder struct {
	round26VideoDecoder
	duration time.Duration
}

func (d *round27DurationDecoder) Duration() time.Duration { return d.duration }

func TestRound27HTTPCaptureUpgradesSeeksAndPauses(t *testing.T) {
	callbacks := make(chan func(), 8)
	a := &app{appCtx: t.Context(), dispatchFn: func(fn func()) { callbacks <- fn }}
	a.player.channel = model.Channel{model.KeyName: "demo-a", model.KeyURL: round27MediaURL}
	a.player.sessionActive, a.player.playing = true, true
	a.player.subtitleMode = 2
	decoder := &round27DurationDecoder{}
	vp := newRound27Video(t, decoder)
	a.player.video = vp
	vp.Seek(13 * time.Second)
	argsPath := round27ASRFixture(t)
	t.Cleanup(a.closePlayerSession)

	a.startCurrentLiveSubtitleSession(13 * time.Second)
	old := a.player.subSession
	round27AssertCapture(t, a, callbacks, argsPath, 0, false)
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 640, 400)
	decoder.duration = 2 * time.Minute
	view.Frame()
	if old == a.player.subSession || !a.player.subSessionFinite {
		t.Fatal("discovered duration did not replace live capture")
	}
	finite := a.player.subSession
	round27AssertCapture(t, a, callbacks, argsPath, 13*time.Second, true)
	view.Frame()
	if a.player.subSession != finite {
		t.Fatal("a second frame restarted already-finite capture")
	}

	a.seekPlayerTo(30*time.Second, decoder.duration)
	if len(a.player.subLiveLines) != 0 || a.player.subSession == finite {
		t.Fatal("active finite HTTP seek did not clear and restart capture")
	}
	round27AssertCapture(t, a, callbacks, argsPath, 30*time.Second, true)
	afterSeek := a.player.subSession
	cancel := a.player.subASRCancel
	canceled := false
	a.player.subASRCancel = func() {
		canceled = true
		cancel()
	}
	if err := afterSeek.FeedCaption(t.Context(), "demo-a", false); err != nil {
		t.Fatal(err)
	}
	a.togglePlayerPlayPause()
	round23Await(t, callbacks)()
	if a.player.playing || vp.Playing() || !canceled || a.player.subSession != nil || a.player.subSessionFinite ||
		len(a.player.subLiveLines) != 1 || a.player.subLiveLines[0].Original != "demo-b" {
		t.Fatal("pause failed to cancel capture, preserve its last caption, or discard a stale update")
	}
	a.seekPlayerTo(time.Minute, decoder.duration)
	a.startCurrentLiveSubtitleSession(time.Minute)
	if a.player.subSession != nil || a.player.subASRCancel != nil || len(a.player.subLiveLines) != 0 ||
		a.currentPlayerPosition() != time.Minute {
		t.Fatal("paused seek or subtitle start spawned capture or preserved stale captions")
	}
	a.togglePlayerPlayPause()
	if !a.player.playing || !vp.Playing() || !a.player.subSessionFinite {
		t.Fatal("resume did not restart finite capture")
	}
	round27AssertCapture(t, a, callbacks, argsPath, time.Minute, true)
}

func TestRound27HTTPSubtitleSeekControls(t *testing.T) {
	a := &app{}
	a.settings.language = "简体中文"
	a.player.channel = model.Channel{model.KeyName: "demo-a", model.KeyURL: round27MediaURL}
	a.player.sessionActive = true
	a.player.subtitleMode = 2
	a.player.video = newRound27Video(t, &round26VideoDecoder{})
	a.player.video.Pause()
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 640, 400)
	slider, ok := view.AccessByRole(ui.RoleSlider, "播放进度")
	if !ok {
		t.Fatal("finite HTTP video has no seek slider")
	}
	assertSeek := func(want, tolerance time.Duration, action func()) {
		t.Helper()
		a.player.subLiveLines = []subtitle.LiveSubtitleLine{{Original: "demo-a", MediaEnd: time.Second}}
		action()
		if pos := a.currentPlayerPosition(); (pos-want).Abs() > tolerance || len(a.player.subLiveLines) != 0 ||
			a.player.subSession != nil {
			t.Fatalf("seek landed at %v, want %v, with captions %+v", pos, want, a.player.subLiveLines)
		}
	}
	b := slider.Bounds
	assertSeek(time.Minute, time.Second, func() { view.ClickAt(b.X+b.W/2, b.Y+b.H/2) })
	assertSeek(0, 0, func() { view.Key(0, ui.KeyHome) })
	assertSeek(2*time.Minute, 0, func() { view.Key(0, ui.KeyEnd) })
}

func round27AssertCapture(t *testing.T, a *app, callbacks <-chan func(), argsPath string, offset time.Duration, finite bool) {
	t.Helper()
	round23Await(t, callbacks)()
	data, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatalf("capture failed: %v (%s)", err, a.player.subStatus)
	}
	args := strings.Split(strings.TrimSpace(string(data)), "\n")
	i := slices.Index(args, "-i")
	if i < 0 || i+1 >= len(args) || args[i+1] != round27MediaURL || slices.Contains(args, "-re") != finite {
		t.Fatalf("capture arguments for finite=%t: %q", finite, args)
	}
	if offset > 0 {
		if i < 3 || !slices.Equal(args[i-3:i], []string{"-re", "-ss", fmt.Sprintf("%.3f", offset.Seconds())}) {
			t.Fatalf("capture arguments at %v: %q", offset, args)
		}
	} else if slices.Contains(args, "-ss") {
		t.Fatalf("live capture tried to seek: %q", args)
	}
	lines := a.player.subLiveLines
	if len(lines) == 0 || lines[len(lines)-1].Original != "demo-b" || lines[len(lines)-1].MediaStart != offset {
		t.Fatalf("capture did not publish the expected caption at %v: %+v", offset, lines)
	}
}

func round27ASRFixture(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("ASR fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	modelDir := filepath.Join(dir, "mandarin")
	if err := os.Mkdir(modelDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, payload := range map[string][]byte{
		"tokens.txt":      []byte("demo-a"),
		"model.int8.onnx": bytes.Repeat([]byte("a"), 1<<20),
	} {
		if err := os.WriteFile(filepath.Join(modelDir, name), payload, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	argsPath := filepath.Join(dir, "capture-args")
	t.Setenv("KANKAN_ASR_MODEL_DIR", dir)
	t.Setenv("ROUND27_CAPTURE_ARGS", argsPath)
	t.Setenv("PATH", dir)
	round27Executable(t, dir, "ffmpeg", `
printf '%s\n' "$@" > "$ROUND27_CAPTURE_ARGS"
exec /bin/dd if=/dev/zero bs=32000 count=1 2>/dev/null
`)
	round27Executable(t, dir, "sherpa-onnx", `printf '%s\n' '{"text":"demo-b"}' >&2`)
	return argsPath
}

func round27Executable(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nset -eu\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestRound27ReceiverTransportAndQueuedSeeks(t *testing.T) {
	a, control, work := round26Receiver(t)
	client := dlna.NewClient(nil)
	a.settings.autoRealtimeSubtitle = true
	argsPath := round27ASRFixture(t)
	t.Cleanup(a.closePlayerSession)
	assertState := func(want string) {
		t.Helper()
		const service = "urn:schemas-upnp-org:service:AVTransport:1"
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, control,
			bytes.NewReader(dlna.BuildSOAPEnvelope(service, "GetTransportInfo", "<InstanceID>0</InstanceID>")))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("SOAPAction", `"`+service+`#GetTransportInfo"`)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK ||
			!strings.Contains(string(body), "<CurrentTransportState>"+want+"</CurrentTransportState>") {
			t.Fatalf("GetTransportInfo = %s %s (%v), want %s", resp.Status, body, err, want)
		}
	}
	command := func(fn func(context.Context, string) error) {
		t.Helper()
		if err := fn(t.Context(), control); err != nil {
			t.Fatal(err)
		}
		round23Await(t, work)()
	}
	setURI := func(mediaURL string) {
		t.Helper()
		command(func(ctx context.Context, endpoint string) error {
			return client.SetAVTransportURI(ctx, endpoint, mediaURL, "demo-a")
		})
	}
	seek := func(pos time.Duration) {
		t.Helper()
		command(func(ctx context.Context, endpoint string) error {
			return client.Seek(ctx, endpoint, pos)
		})
		if position := time.Duration(a.dlnaPosNano.Load()); position != pos {
			t.Fatalf("receiver reports %v after seeking to %v", position, pos)
		}
	}
	attach := func(pos time.Duration, playing bool) *ui.VideoPlayer {
		t.Helper()
		vp := newRound27Video(t, &round26VideoDecoder{})
		audio := newRound27Video(t, &round26VideoDecoder{})
		a.attachVideoPlayer(vp, audio, nil, nil, round27MediaURL, "", nil, "", false, false, a.player.loadReqID)
		if vp.Playing() != playing || audio.Playing() != playing || a.currentPlayerPosition() != pos ||
			vp.Position() != pos || audio.Position() != pos || a.player.seekPos != pos.Seconds()/120 {
			t.Fatalf("attachment: video=%v playing=%t audio=%v playing=%t slider=%g, want position=%v playing=%t",
				vp.Position(), vp.Playing(), audio.Position(), audio.Playing(), a.player.seekPos, pos, playing)
		}
		return vp
	}

	setURI(round27MediaURL)
	assertState("STOPPED")
	a.player.loading = true
	seek(30 * time.Second)
	if pending := a.player.pendingSeek; pending == nil || !pending.needsApply ||
		pending.target != 30*time.Second || !a.player.appliedResume {
		t.Fatalf("seek during loading was lost: pending=%+v resumeApplied=%t", pending, a.player.appliedResume)
	}
	vp := attach(30*time.Second, false)
	if a.dlnaPendingSeek != nil || a.player.subSession != nil {
		t.Fatal("prepared attachment retained a seek or started capture")
	}
	a.togglePlayerPlayPause()
	assertState("PLAYING")
	round27AssertCapture(t, a, work, argsPath, 30*time.Second, true)
	command(client.Pause)
	assertState("PAUSED_PLAYBACK")
	if vp.Playing() || a.player.playing || a.player.subSession != nil || len(a.player.subLiveLines) != 1 {
		t.Fatal("SOAP Pause failed to stop finite capture and hold its captions")
	}
	seek(40 * time.Second)
	if vp.Position() != 40*time.Second || a.player.subSession != nil || len(a.player.subLiveLines) != 0 {
		t.Fatal("SOAP Seek while paused did not seek and clear captions without capture")
	}
	command(client.Play)
	assertState("PLAYING")
	round27AssertCapture(t, a, work, argsPath, 40*time.Second, true)
	a.togglePlayerPlayPause()
	assertState("PAUSED_PLAYBACK")

	a.closePlayerSession()
	assertState("STOPPED")
	seek(55 * time.Second)
	command(client.Play)
	assertState("PLAYING")
	if !a.player.sessionActive || !a.player.playing || a.currentPlayerPosition() != 55*time.Second {
		t.Fatal("Play lost a seek issued after the window closed")
	}
	attach(55*time.Second, true)
	round27AssertCapture(t, a, work, argsPath, 55*time.Second, true)

	demoB := model.Channel{model.KeyName: "demo-b", model.KeyURL: "http://127.0.0.1/demo-b.mp4"}
	a.player.playlist = append(a.player.playlist, demoB)
	a.switchPlayerChannel(1, true)
	assertState("STOPPED")
	command(client.Play)
	assertState("PLAYING")
	a.openChannelInPlayerFromConfig("", demoB, nil, 0)
	assertState("STOPPED")

	seek(45 * time.Second)
	setURI(demoB.URL())
	assertState("STOPPED")
	if a.dlnaPendingSeek != nil || a.player.pendingSeek != nil || a.dlnaPosNano.Load() != 0 {
		t.Fatal("new URI inherited a queued seek from the old media")
	}
	setURI("")
	assertState("NO_MEDIA_PRESENT")
}

func TestRound27RemoteLogoBackoffAndCacheClear(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"408", http.StatusRequestTimeout},
		{"429", http.StatusTooManyRequests},
		{"503", http.StatusServiceUnavailable},
		{"transport error", 0},
		{"404", http.StatusNotFound},
		{"invalid image", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if tc.status == 0 {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						_ = conn.Close()
					}
					return
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "demo-a")
			}))
			defer server.Close()
			callbacks := make(chan func(), 2)
			a := &app{dispatchFn: func(fn func()) { callbacks <- fn }}
			logoURL := server.URL + "/demo-a.png"
			fetch := func() string {
				t.Helper()
				a.getRemoteLogoBitmap(nil, nil, logoURL)
				if len(a.remoteLogoInFlight) != 1 {
					t.Fatal("lookup did not start a request")
				}
				var key string
				for key = range a.remoteLogoInFlight {
					break
				}
				round23Await(t, callbacks)()
				if len(a.remoteLogoBitmaps) != 0 || len(a.remoteLogoInFlight) != 0 {
					t.Fatal("failed fetch polluted the bitmap cache or remained in flight")
				}
				return key
			}
			key := fetch()
			transient := tc.status == 0 || tc.status == 408 || tc.status == 429 || tc.status >= 500
			checkDelay := func(want time.Duration) {
				t.Helper()
				got := time.Until(a.remoteLogoRetryAfter[key])
				if got > want || got < want-time.Second {
					t.Fatalf("backoff = %v, want %v", got, want)
				}
				count := hits.Load()
				a.getRemoteLogoBitmap(nil, nil, logoURL)
				if len(a.remoteLogoInFlight) != 0 || hits.Load() != count {
					t.Fatal("lookup issued a request during backoff")
				}
			}
			if transient {
				if a.remoteLogoFailCount[key] != 1 || !a.remoteLogoRetryAfter[key].IsZero() {
					t.Fatal("first transient failure should permit an immediate retry")
				}
				for _, delay := range []time.Duration{5, 15, 30, 60, 60} {
					delete(a.remoteLogoRetryAfter, key)
					fetch()
					checkDelay(delay * time.Second)
				}
			} else {
				checkDelay(time.Minute)
			}
			view := ui.NewTester(a.renderAPTVSettingsCache, 680, 680)
			if err := view.Click("清除台标缓存"); err != nil {
				t.Fatal(err)
			}
			if len(a.remoteLogoFailCount) != 0 || len(a.remoteLogoRetryAfter) != 0 || a.remoteLogoEpoch != 1 {
				t.Fatal("clearing the logo cache left retry state")
			}
			fetch()
		})
	}
}

func TestRound27RemoteLogoFailureMapsStayBounded(t *testing.T) {
	a := &app{}
	for i := range 300 {
		key := fmt.Sprintf("demo-a-%d", i)
		a.recordRemoteLogoFailure(key, true)
		a.recordRemoteLogoFailure(key, true)
	}
	if len(a.remoteLogoFailCount) != 256 || len(a.remoteLogoRetryAfter) != 256 || len(a.remoteLogoBitmaps) != 0 {
		t.Fatalf("failure counts=%d retry deadlines=%d bitmaps=%d", len(a.remoteLogoFailCount),
			len(a.remoteLogoRetryAfter), len(a.remoteLogoBitmaps))
	}
}
