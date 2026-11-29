package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/source"
	"kankan/internal/subtitle"
)

func TestRound45CommandOnlyStalkerResumesAcrossResolvedURLs(t *testing.T) {
	const (
		cmd        = "demo-a"
		mac        = "02:00:00:00:00:AB"
		duration   = 30 * time.Second
		checkpoint = 12 * time.Second
	)
	// Serve finite media that MyGo can decode without the platform media framework.
	frame := image.NewPaletted(image.Rect(0, 0, 2, 2), color.Palette{color.Black, color.White})
	var media bytes.Buffer
	if err := gif.EncodeAll(&media, &gif.GIF{
		Image: []*image.Paletted{frame, frame, frame}, Delay: []int{1000, 1000, 1000}, LoopCount: -1,
	}); err != nil {
		t.Fatal(err)
	}
	var links atomic.Int32
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/demo-a.gif" {
			if r.URL.Query().Get("token") == "" {
				http.NotFound(w, r)
				return
			}
			http.ServeContent(w, r, "demo-a.gif", time.Time{}, bytes.NewReader(media.Bytes()))
			return
		}
		switch r.URL.Query().Get("action") {
		case "handshake", "get_profile":
			_, _ = io.WriteString(w, `{"js":{"token":"demo-a"}}`)
		case "get_all_channels":
			_, _ = io.WriteString(w, `{"js":{"data":[{"id":"1","name":"demo-a","cmd":"demo-a"}]}}`)
		case "create_link":
			if got := r.URL.Query().Get("cmd"); got != cmd {
				t.Errorf("create_link cmd = %q, want %q", got, cmd)
			}
			_, _ = fmt.Fprintf(w, `{"js":{"cmd":"ffmpeg http://%s/demo-a.gif?token=demo-%d"}}`, r.Host, links.Add(1))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(portal.Close)
	endpoint := portal.URL + "/portal.php"
	client := &source.StalkerClient{PortalURL: endpoint, MAC: mac, Client: portal.Client()}
	listed, err := client.FetchLive(t.Context())
	if err != nil || len(listed.Channels) != 1 {
		t.Fatalf("FetchLive = %+v, %v", listed, err)
	}
	ch := listed.Channels[0].Clone()
	if ch.Name() != "demo-a" || ch.URL() != "" || ch[model.KeyStalkerCmd] != cmd {
		t.Fatalf("expected a command-only channel, got %v", ch)
	}
	// Exercise the config fallback as well as the channel snapshots used to reopen.
	delete(ch, model.KeyStalkerPortal)
	delete(ch, model.KeyStalkerMAC)
	cfg := &model.Config{ID: "demo-a", Type: model.ConfigTypeStalker, RemoteURL: endpoint, Password: mac,
		Channels: []model.Channel{ch}, MetaData: listed.MetaData}
	merged, err := source.BuildMergeResult([]*model.Config{cfg})
	if err != nil || len(merged.Channels) != 1 {
		t.Fatalf("BuildMergeResult = %+v, %v", merged, err)
	}
	merge := &model.Config{ID: "demo-b", Type: model.ConfigTypeMerge, Channels: merged.Channels}

	a := newTestAppWithStore(t)
	work := make(chan func(), 32)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.enableAutoProbes = true
	a.settings.enableEPG = false
	a.settings.recordPlaybackProgress = true
	a.settings.clearVideoOnSwitch = true
	a.settings.defaultPlayer = "自动 1"
	a.settings.autoDeinterlace = false
	a.settings.homePodMode = false
	a.configs = []*model.Config{cfg, merge}
	a.testOpenVideoURL = func(rawURL string) (*ui.VideoPlayer, error) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		resp, err := portal.Client().Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("relay media status = %d", resp.StatusCode)
		}
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		decoder, err := ui.NewGIFDecoder(data)
		if err != nil {
			return nil, err
		}
		return ui.NewVideoPlayer(decoder)
	}

	var previousURL string
	attach := func() {
		t.Helper()
		for a.player.loading {
			round23Await(t, work)()
		}
		if !a.hasCurrentAttachedVideo() || a.player.relaySess == nil || a.player.video.Duration() != duration {
			t.Fatalf("expected attached %s decoder, playback error = %q", duration, a.player.loadErr)
		}
		resolvedURL := a.player.relaySess.OriginalURL
		if !strings.HasPrefix(resolvedURL, portal.URL+"/demo-a.gif?token=demo-") || resolvedURL == previousURL {
			t.Fatalf("resolved URL = %q, previous URL = %q", resolvedURL, previousURL)
		}
		previousURL = resolvedURL
	}
	a.openChannelInPlayerWithAutoplay(cfg.ID, ch, cfg.Channels, nil, 0, true)
	id, kind := a.currentPlaybackProgressID()
	if !strings.HasPrefix(id, "stalker:") || kind != "network" {
		t.Fatalf("initial progress ID = %q, kind = %q", id, kind)
	}
	attach()
	a.seekPlayerTo(checkpoint, duration)
	a.setPlayerPlaying(false)
	a.closePlayerSession()
	saved, ok, err := a.store.GetPlaybackProgress(id)
	if err != nil || !ok || saved.PositionSec != checkpoint.Seconds() || saved.DurationSec != duration.Seconds() {
		t.Fatalf("saved checkpoint = %+v, present=%t, error=%v", saved, ok, err)
	}
	if err := a.toggleFavoriteFromConfig(cfg, ch); err != nil || len(a.favorites) != 1 || len(a.recentPlayed) != 1 {
		t.Fatalf("favorite count=%d, recent count=%d, error=%v", len(a.favorites), len(a.recentPlayed), err)
	}
	for _, entry := range []struct {
		name, cfgID string
		channel     model.Channel
	}{
		{"Stalker config", cfg.ID, ch},
		{"Merge config", merge.ID, merge.Channels[0]},
		{"Favorites", "", a.favorites[0].Channel},
		{"Recently Played", a.recentPlayed[0].ConfigID, a.recentPlayed[0].Channel},
	} {
		t.Log(entry.name)
		a.openChannelInPlayerWithAutoplay(entry.cfgID, entry.channel, []model.Channel{entry.channel}, nil, 0, false)
		if got, gotKind := a.currentPlaybackProgressID(); got != id || gotKind != kind {
			t.Fatalf("%s progress ID = %q (%s), want %q (%s)", entry.name, got, gotKind, id, kind)
		}
		if a.player.resumeSec != checkpoint.Seconds() || a.hasCurrentAttachedVideo() {
			t.Fatalf("%s did not load resume before video attachment: %v", entry.name, a.player.resumeSec)
		}
		attach()
		view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 600)
		view.Frame()
		if pos, decoded := a.currentPlayerPosition(), a.player.video.Position(); pos != checkpoint || decoded != checkpoint ||
			!a.player.appliedResume || a.player.seekPos != checkpoint.Seconds()/duration.Seconds() {
			t.Fatalf("%s resumed at UI=%s, decoder=%s, slider=%v, applied=%t", entry.name, pos, decoded, a.player.seekPos, a.player.appliedResume)
		}
		a.closePlayerSession()
	}
}

func TestRound45StalkerProgressUsesActiveRouteAndAccount(t *testing.T) {
	const primaryURL = "http://127.0.0.1/demo-a.mp4"
	primary := model.Channel{model.KeyName: "demo-a", model.KeyURL: primaryURL, model.KeyStalkerCmd: "demo-a"}
	stalker := model.Channel{model.KeyName: "demo-b", model.KeyStalkerCmd: " demo-b ",
		model.KeyStalkerPortal: " http://127.0.0.1/portal.php ", model.KeyStalkerMAC: " 02:00:00:00:00:AB "}
	primary.SetSubChannels([]model.Channel{stalker})
	a := &app{}
	a.player.channel = primary
	if id, _ := a.currentPlaybackProgressID(); id != "net:"+primaryURL {
		t.Fatalf("primary route progress ID = %q", id)
	}
	a.player.activeRoute = 1
	id, _ := a.currentPlaybackProgressID()
	if !strings.HasPrefix(id, "stalker:") {
		t.Fatalf("alternate route progress ID = %q", id)
	}
	stalker[model.KeyStalkerMAC] = "02:00:00:00:00:ab"
	stalker[model.KeyStalkerCmd] = "demo-b"
	stalker[model.KeyStalkerPortal] = "http://127.0.0.1/portal.php"
	primary.SetSubChannels([]model.Channel{stalker})
	if normalized, _ := a.currentPlaybackProgressID(); normalized != id {
		t.Fatalf("normalized progress ID = %q, want %q", normalized, id)
	}
	for key, value := range map[string]string{
		model.KeyStalkerPortal: "http://127.0.0.1:8080/portal.php",
		model.KeyStalkerMAC:    "02:00:00:00:00:ac",
		model.KeyStalkerCmd:    "demo-c",
	} {
		different := stalker.Clone()
		different[key] = value
		primary.SetSubChannels([]model.Channel{different})
		if got, _ := a.currentPlaybackProgressID(); got == id {
			t.Errorf("changing %s reused progress ID %q", key, id)
		}
	}
}

func TestRound45RestartKeepsLoadedBilingualSubtitles(t *testing.T) {
	t.Setenv("KANKAN_ASR_MODEL_DIR", t.TempDir())
	a := &app{appCtx: t.Context(), disableVideoOpen: true, dispatchFn: func(func()) {}}
	a.settings.language = "简体中文"
	a.settings.videoEnhanceEnabled = true
	a.settings.clearVideoOnSwitch = true
	first := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.mp4"}
	other := model.Channel{model.KeyName: "demo-b", model.KeyURL: "http://127.0.0.1/demo-b.mp4"}
	a.openChannelInPlayerFromConfig("", first, []model.Channel{first, other}, 0)
	t.Cleanup(a.closePlayerSession)
	probeTarget := filepath.Join(t.TempDir(), "demo-a.mp4")
	attach := func() {
		a.attachVideoPlayer(newTestVideoPlayer(t), nil, nil, nil, probeTarget, "", nil, "", false, false, a.player.loadReqID)
	}
	attach()
	cues := subtitle.ParseAuto("1\n00:00:01,000 --> 00:00:04,000\ndemo-a\n")
	if len(cues) != 1 {
		t.Fatalf("sidecar cue count = %d, want 1", len(cues))
	}
	const subStatus = "demo-a.srt"
	loadSidecar := func() {
		a.stopPlayerSubtitles()
		a.player.subtitleMode = 3
		a.player.subCues = slices.Clone(cues)
		a.player.subStatus = subStatus
	}
	loadSidecar()
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 600)
	assertSidecar := func() {
		t.Helper()
		if !slices.Equal(a.player.subCues, cues) || a.player.subStatus != subStatus || a.player.subtitleMode != 3 ||
			a.player.subSession != nil || a.player.subASRCancel != nil {
			t.Fatalf("cues=%v, status=%q, mode=%d, ASR=%t", a.player.subCues, a.player.subStatus, a.player.subtitleMode, a.player.subSession != nil || a.player.subASRCancel != nil)
		}
	}
	choose := func(button string, path ...string) {
		t.Helper()
		view.Frame()
		if err := view.Click(button); err != nil {
			t.Fatal(err)
		}
		if err := view.ChooseMenuItem(path...); err != nil {
			t.Fatal(err)
		}
	}
	a.seekPlayerTo(2*time.Second, a.player.video.Duration())
	if pos := a.currentPlayerPosition(); pos != 2*time.Second {
		t.Fatalf("position=%s after seek, want 2s", pos)
	}
	assertSidecar()
	for _, toggle := range []struct {
		item    string
		enabled *bool
	}{
		{"画质增强 (反交错/硬件超分)", &a.player.qualityEnhance},
		{"帧率增强（2x 倍帧）", &a.player.frameInterp},
	} {
		loadGen := a.player.loadReqID
		embedCanceled := false
		a.player.subEmbedCancel = func() { embedCanceled = true }
		choose("画面增强", toggle.item)
		if !*toggle.enabled || a.player.loadReqID == loadGen || a.player.video != nil || !embedCanceled || a.player.subEmbedCancel != nil {
			t.Fatalf("%q did not restart playback and cancel previous subtitle extraction", toggle.item)
		}
		assertSidecar()
		if !a.player.playing {
			t.Fatal("exercise attachment while playing so the ASR guard is required")
		}
		attach()
		view.Frame()
		assertSidecar()
	}
	a.player.metrics = &player.StreamMetrics{AudioTracks: []player.TrackItem{{Title: "demo-a"}, {Title: "demo-b"}}}
	// Round 58 groups the Gear menu into submenus: the Audio entry names the
	// current track and expands to the full track list.
	choose("播放设置", "音频：demo-a", "demo-b")
	if !a.player.audioTrackExplicit || a.player.audioTrackIdx != 1 || a.player.video != nil {
		t.Fatal("switching audio tracks did not restart playback")
	}
	attach()
	view.Frame()
	assertSidecar()

	a.settings.defaultPlayer = "自动 1"
	a.settings.enhancedSystemPlayer = true
	a.handlePlaybackFailure(a.player.loadReqID)
	if !a.player.triedEnhancedFallback || a.player.video != nil {
		t.Fatal("enhanced-engine fallback did not restart playback")
	}
	attach()
	view.Frame()
	assertSidecar()

	a.setPlayerPlaying(false)
	choose("字幕设置", "AI 双语翻译字幕")
	if len(a.player.subCues) != 0 || a.player.subStatus != "" || a.player.subtitleMode != 3 {
		t.Fatal("explicit bilingual ASR selection did not clear the sidecar")
	}
	loadSidecar()
	choose("字幕设置", "关闭字幕")
	if len(a.player.subCues) != 0 || a.player.subStatus != "" || a.player.subtitleMode != 0 {
		t.Fatal("turning subtitles off did not clear the sidecar")
	}
	loadSidecar()
	a.switchPlayerChannel(1, false)
	if a.player.channel.Name() != other.Name() || len(a.player.subCues) != 0 || a.player.subStatus != "" {
		t.Fatal("switching channels did not clear the sidecar")
	}
}
