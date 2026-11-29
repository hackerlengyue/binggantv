package main

import (
	"context"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/egoist/mygo/ui"

	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/preview"
	"kankan/internal/source"
	"kankan/internal/subtitle"
	"kankan/internal/testmedia"
)

func TestRound50SplitFusionSettingsSelectAudibleTrack(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), player.FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe are required")
	}
	dir := t.TempDir()
	audio := testmedia.MultiTrackM4A(t, ffmpeg, dir)
	sidecar := filepath.Join(dir, "demo-c.srt")
	if err := os.WriteFile(sidecar, []byte("1\n00:00:01,000 --> 00:00:02,000\ndemo-c\n"), 0600); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(dir, "demo-a.mp4")
	round48FFmpeg(t, "-f", "lavfi", "-i", "color=c=blue:s=64x48:r=10:d=3",
		"-f", "lavfi", "-i", "sine=frequency=220:sample_rate=16000:duration=3", "-i", sidecar,
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:s:0", "-c:v", "libx264", "-g", "10", "-c:a", "aac",
		"-metadata:s:a:0", "language=eng", "-c:s", "mov_text", "-movflags", "+faststart", video)
	silent := filepath.Join(dir, "demo-c.mp4")
	round48FFmpeg(t, "-f", "lavfi", "-i", "color=c=blue:s=64x48:r=10:d=3",
		"-c:v", "libx264", "-movflags", "+faststart", silent)

	files := http.FileServer(http.Dir(dir))
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Demo") != "demo-a" {
			t.Errorf("media request for %s missing configured X-Demo header", r.URL.Path)
			http.Error(w, "demo-a", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/demo-c" {
			_, _ = io.WriteString(w, "demo-c")
			return
		}
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(origin.Close)
	videoURL, audioURL := origin.URL+"/"+filepath.Base(video), origin.URL+"/"+filepath.Base(audio)
	relay := player.NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	work := make(chan func(), 8)
	a := &app{
		appCtx: t.Context(), enableAutoProbes: true, relaySrv: relay,
		dispatchFn:       func(fn func()) { work <- fn },
		testOpenVideoURL: func(string) (*ui.VideoPlayer, error) { return newTestVideoPlayer(t), nil },
	}
	a.settings.defaultPlayer = "自动 1"
	a.settings.clearVideoOnSwitch = true
	a.settings.language = "简体中文"
	t.Cleanup(a.closePlayerSession)
	ch := model.Channel{
		model.KeyName: "demo-a", model.KeyURL: videoURL,
		model.KeyFusionVideo: videoURL, model.KeyFusionAudio: audioURL, model.KeyHTTPHeader: "X-Demo: demo-a",
	}
	awaitMetrics := func() *player.StreamMetrics {
		t.Helper()
		for a.player.loading || a.player.metrics == nil && a.player.loadErr == "" {
			round23Await(t, work)()
		}
		if a.player.loadErr != "" || a.player.fusionEngine == nil || a.player.metrics == nil {
			t.Fatalf("Fusion playback failed: %s, metrics=%+v", a.player.loadErr, a.player.metrics)
		}
		return a.player.metrics
	}
	assertTracks := func(m *player.StreamMetrics, rate, channels int) {
		t.Helper()
		if len(m.AudioTracks) != 2 || m.AudioTracks[0].Language != "deu" || m.AudioTracks[1].Language != "fra" ||
			m.AudioCodec != "aac" || m.AudioSampleRate != rate || m.AudioChannels != channels {
			t.Fatalf("Fusion metrics = %+v, want German/French tracks and %d Hz %d channels", m, rate, channels)
		}
	}
	a.openChannelInPlayerWithAutoplay("", ch, nil, nil, 0, false)
	initial := awaitMetrics()
	assertTracks(initial, 32000, 1)
	if initial.Width != 64 || initial.Height != 48 || initial.FPS != 10 || initial.VideoCodec != "h264" ||
		len(initial.SubtitleTracks) != 1 || initial.SubtitleTracks[0].Codec != "mov_text" {
		t.Fatalf("video metadata was lost: %+v", initial)
	}
	assertASRTarget := func(wantTrack int) {
		t.Helper()
		target, ua, hdrs, proxyURL, track := a.currentSubtitleStreamTarget(videoURL, true)
		if target != a.player.fusionAudioRelaySess.LocalURL || ua != "" || len(hdrs) != 0 || proxyURL != "" || track != wantTrack {
			t.Fatalf("ASR target=%q UA=%q headers=%v proxy=%q track=%d", target, ua, hdrs, proxyURL, track)
		}
	}
	assertASRTarget(0)

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 650)
	const germanSubmenu, frenchSubmenu, frenchTrack = "音频：DEU · AAC", "音频：FRA · AAC", "FRA · AAC"
	openTracks := func(want string) {
		t.Helper()
		view.Frame()
		if err := view.Click("播放设置"); err != nil {
			t.Fatal(err)
		}
		// Round 58 groups tracks under an Audio submenu whose label names the
		// current track; the tracks themselves live in that submenu.
		var audioItems []string
		for _, item := range view.Menu() {
			if strings.HasPrefix(item, "音频：") {
				audioItems = append(audioItems, item)
			}
		}
		if !slices.Equal(audioItems, []string{want}) {
			t.Fatalf("audio menu=%q, want [%q], full menu=%q", audioItems, want, view.Menu())
		}
	}
	openTracks(germanSubmenu)
	prevReq := a.player.loadReqID
	prevAudio := a.player.fusionAudioRelaySess
	if err := view.ChooseMenuItem(germanSubmenu, frenchTrack); err != nil {
		t.Fatal(err)
	}
	if a.player.loadReqID == prevReq || a.player.audioTrackIdx != 1 || !a.player.audioTrackExplicit {
		t.Fatal("choosing French did not restart playback with track 1")
	}
	assertTracks(awaitMetrics(), 48000, 2)
	if a.player.relaySess.RelayMode != "hls-proxy" || a.player.fusionAudioRelaySess == prevAudio ||
		a.player.fusionAudioRelaySess.RelayMode != "ffmpeg-hls" {
		t.Fatalf("video mode=%q, audio mode=%q", a.player.relaySess.RelayMode, a.player.fusionAudioRelaySess.RelayMode)
	}
	assertASRTarget(0)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	assertFrenchOutput := func(target, wantVideoCodec string) {
		t.Helper()
		got, err := player.ProbeStreamInfoWithProxyOpts(ctx, ffprobe, target, "", nil, "", true, false)
		if err != nil || got == nil || got.VideoCodec != wantVideoCodec || len(got.AudioTracks) != 1 ||
			got.AudioTracks[0].Language != "fra" || got.AudioSampleRate != 48000 || got.AudioChannels != 2 {
			t.Fatalf("selected stream metrics=%+v, error=%v, want French audio with video codec %q", got, err, wantVideoCodec)
		}
	}
	assertFrenchOutput(a.player.fusionAudioRelaySess.LocalURL, "")
	// The submenu now names the selected French track.
	openTracks(frenchSubmenu)
	view.CloseMenu()

	assigned := make(chan string, 1)
	ctrl, dev := round23Renderer(t, func(r *http.Request, action string) {
		if action != "SetAVTransportURI" {
			return
		}
		var envelope struct {
			URI string `xml:"Body>SetAVTransportURI>CurrentURI"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&envelope); err != nil {
			t.Errorf("decode DLNA request: %v", err)
		}
		assigned <- envelope.URI
	})
	lanRelay := player.NewRelayServer(true)
	t.Cleanup(func() { _ = lanRelay.Close() })
	a.dlnaCtrl, a.lanRelaySrv, a.player.dlnaEnhanced = ctrl, lanRelay, true
	// Headless video players can open relays without a native window or a sleep lock.
	a.enableAutoProbes = false
	a.castToDLNADeviceAsync(dev)
	round23Await(t, work)()
	if a.player.dlnaStatus.Error != "" {
		t.Fatalf("Fusion cast failed: %+v", a.player.dlnaStatus)
	}
	castTarget, err := url.Parse(round23Await(t, assigned))
	if err != nil {
		t.Fatal(err)
	}
	castTarget.Host = net.JoinHostPort("127.0.0.1", castTarget.Port())
	assertFrenchOutput(castTarget.String(), "h264")

	a.enableAutoProbes = true
	for _, tc := range []struct{ path, codec string }{
		{"/demo-c.mp4", "h264"},
		{"/demo-c", ""},
	} {
		channel := ch.Clone()
		channel[model.KeyURL], channel[model.KeyFusionVideo] = origin.URL+tc.path, origin.URL+tc.path
		a.openChannelInPlayerWithAutoplay("", channel, nil, nil, 0, false)
		metrics := awaitMetrics()
		assertTracks(metrics, 32000, 1)
		if metrics.VideoCodec != tc.codec || len(metrics.SubtitleTracks) != 0 {
			t.Fatalf("video route %s supplied unexpected metadata: %+v", tc.path, metrics)
		}
	}
}

func TestRound50MergedExplicitEPGUsesSourceRequestSettings(t *testing.T) {
	dateFormat := "20060102150405 -0700"
	now := time.Now().UTC()
	writeGuide := func(w http.ResponseWriter, title string) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<tv><channel id="demo-a"><display-name>demo-a</display-name></channel>
<programme channel="demo-a" start="%s" stop="%s"><title>%s</title></programme></tv>`,
			now.Add(-time.Hour).Format(dateFormat), now.Add(time.Hour).Format(dateFormat), title)
	}
	var memberHits, mergeHits, proxyHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/demo-a.xml":
			memberHits.Add(1)
			if got := r.Header.Get("Authorization"); got != "Bearer demo-a" {
				t.Errorf("source guide Authorization = %q", got)
			}
			writeGuide(w, "demo-a programme")
		case "/demo-c.xml":
			mergeHits.Add(1)
			if r.Header.Get("Authorization") != "" || r.Header.Get("X-Demo") != "demo-c" {
				t.Errorf("merge guide received unexpected headers: %v", r.Header)
			}
			writeGuide(w, "demo-c programme")
		default:
			t.Errorf("unexpected guide request: %v", r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.URL.Path != "/demo-b.xml" || !r.URL.IsAbs() || r.Header.Get("Authorization") != "Bearer demo-b" {
			t.Errorf("source proxy request URL=%q headers=%v", r.URL, r.Header)
		}
		writeGuide(w, "demo-b programme")
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	channel := func(path string) model.Channel {
		return model.Channel{model.KeyName: "demo-a", model.KeyTvgID: "demo-a", model.KeyURL: origin.URL + path}
	}
	first := &model.Config{
		ID: "demo-a", Type: model.ConfigTypeRemote, RemoteURL: origin.URL + "/demo-a.m3u", EPGURL: "/demo-a.xml",
		Headers: map[string]string{"Authorization": "Bearer demo-a"}, Channels: []model.Channel{channel("/demo-a.mp4")},
	}
	second := &model.Config{
		ID: "demo-b", Type: model.ConfigTypeRemote, RemoteURL: origin.URL + "/demo-b.m3u", EPGURL: "/demo-b.xml",
		Headers: map[string]string{"Authorization": "Bearer demo-b"}, Channels: []model.Channel{channel("/demo-b.mp4")}, ProxyID: "demo-b",
	}
	merged, err := source.NewMergeConfig("demo-c", []string{first.ID, second.ID}, []*model.Config{first, second})
	if err != nil {
		t.Fatal(err)
	}
	work := make(chan func(), 8)
	a := &app{
		appCtx: t.Context(), disableVideoOpen: true, dispatchFn: func(fn func()) { work <- fn },
		configs: []*model.Config{first, second, merged},
		userProxies: []model.UserProxy{
			{ID: "demo-b", Type: "HTTP", Host: proxyURL.Hostname(), Port: proxyURL.Port()},
		},
		epgMgr: epg.NewManager(t.TempDir(), time.Hour),
	}
	a.settings.enableEPG = true
	t.Cleanup(a.closePlayerSession)
	view := ui.NewTester(a.playerEPGWindowView, 640, 400)
	load := func(cfg *model.Config, route int, path, title string) {
		t.Helper()
		a.openChannelInPlayerWithAutoplay(cfg.ID, cfg.Channels[0], nil, nil, 0, false)
		a.player.activeRoute = route
		a.loadPlayerEPGAsyncWithForce(true)
		for a.player.epgLoading {
			round23Await(t, work)()
		}
		result, current := a.player.epgResult, a.currentLiveEPGProgramme()
		if result == nil || current == nil || result.SourceURL != origin.URL+path || current.Title != title {
			t.Fatalf("guide for %s route %d = %+v, current=%+v", cfg.ID, route, result, current)
		}
		view.Frame()
		if _, ok := view.Find(title); !ok {
			t.Fatalf("programme %q was not rendered", title)
		}
	}
	load(first, 0, "/demo-a.xml", "demo-a programme")
	load(merged, 0, "/demo-a.xml", "demo-a programme")
	load(merged, 1, "/demo-b.xml", "demo-b programme")
	// A saved merge from before this fix has neither inherited guides nor route owners.
	merged.URLTvgs = nil
	delete(merged.Channels[0], model.KeyMergeSourceID)
	alternates := merged.Channels[0].SubChannels()
	delete(alternates[0], model.KeyMergeSourceID)
	merged.Channels[0].SetSubChannels(alternates)
	load(merged, 1, "/demo-b.xml", "demo-b programme")
	merged.EPGURL, merged.Headers = origin.URL+"/demo-c.xml", map[string]string{"X-Demo": "demo-c"}
	load(merged, 1, "/demo-c.xml", "demo-c programme")
	if memberHits.Load() != 2 || proxyHits.Load() != 2 || mergeHits.Load() != 1 {
		t.Fatalf("guide requests: source=%d proxy=%d merge=%d", memberHits.Load(), proxyHits.Load(), mergeHits.Load())
	}
}

func TestRound50SidecarImportDisplaysUTF16Cues(t *testing.T) {
	const caption = "demo-b 中文 😀"
	for _, format := range []struct{ ext, text string }{
		{"srt", "1\n00:00:01,000 --> 00:00:03,000\n" + caption},
		{"vtt", "WEBVTT\n\n00:00:01.000 --> 00:00:03.000\n" + caption},
		{"ass", "[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,," + caption},
	} {
		for _, enc := range []struct {
			name, bom string
			order     binary.ByteOrder
		}{
			{"UTF-16LE", "\xff\xfe", binary.LittleEndian},
			{"UTF-16BE", "\xfe\xff", binary.BigEndian},
		} {
			t.Run(format.ext+"/"+enc.name, func(t *testing.T) {
				name := "demo-b." + format.ext
				path := filepath.Join(t.TempDir(), name)
				raw := []byte(enc.bom)
				for _, unit := range utf16.Encode([]rune(format.text)) {
					var encoded [2]byte
					enc.order.PutUint16(encoded[:], unit)
					raw = append(raw, encoded[:]...)
				}
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}

				work := make(chan func(), 1)
				a := &app{appCtx: t.Context(), dispatchFn: func(fn func()) { work <- fn }}
				// Exercise the same file loader and dispatch used after the native file picker.
				a.loadSidecarSubtitleFile(path, a.player.loadReqID)
				round23Await(t, work)()
				cue := subtitle.CueAt(a.player.subCues, 2*time.Second)
				if cue == nil || cue.Start != time.Second || cue.End != 3*time.Second || cue.Text != caption ||
					a.player.subtitleMode != 1 || !strings.Contains(a.player.subStatus, name) {
					t.Fatalf("sidecar cue=%+v, mode=%d, status=%q", cue, a.player.subtitleMode, a.player.subStatus)
				}
				pos := 2 * time.Second
				view := ui.NewTester(func(c *ui.Context) { a.renderPlayerSubtitleOverlay(c, pos) }, 640, 400)
				if _, ok := view.Find(caption); !ok {
					t.Fatalf("overlay did not render %q", caption)
				}
				pos = 3 * time.Second
				view.Frame()
				if _, ok := view.Find(caption); ok {
					t.Fatal("overlay retained the cue at its end timestamp")
				}
			})
		}
	}
}
