package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/netx"
	"kankan/internal/player"
	"kankan/internal/preview"
	"kankan/internal/source"
)

func TestRound51QuickPlayLocalWebMTranscodesVideo(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), player.FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe are required")
	}
	path := filepath.Join(t.TempDir(), "demo-a.webm")
	round48FFmpeg(t, "-f", "lavfi", "-i", "testsrc2=s=96x64:r=10:d=6",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=6",
		"-c:v", "libvpx-vp9", "-deadline", "realtime", "-cpu-used", "8", "-c:a", "libopus", path)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	original, err := player.ProbeStreamInfo(ctx, ffprobe, path, "", nil, false)
	if err != nil || original.VideoCodec != "vp9" || original.AudioCodec != "opus" {
		t.Fatalf("fixture = %+v, %v, want VP9 and Opus", original, err)
	}

	relay := player.NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	work := make(chan func(), 8)
	var opened string
	a := &app{
		appCtx: t.Context(), quickPlayTab: 1, relaySrv: relay, enableAutoProbes: true,
		localVideoHistory: []localVideoRecord{{Name: "demo-a.webm", Path: path}},
		dispatchFn:        func(fn func()) { work <- fn },
		testOpenVideoURL: func(target string) (*ui.VideoPlayer, error) {
			opened = target
			return newTestVideoPlayer(t), nil
		},
	}
	a.settings.defaultPlayer = "自动 1"
	a.settings.language = "简体中文"
	a.settings.playTimeout = 12
	t.Cleanup(a.closePlayerSession)

	view := ui.NewTester(a.quickPlayWindowView, 680, 520)
	if err := view.Click("播放"); err != nil {
		t.Fatal(err)
	}
	for a.player.loading {
		select {
		case fn := <-work:
			fn()
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	sess := a.player.relaySess
	if !a.player.isLocalFile || sess == nil || sess.RelayMode != "ffmpeg-hls" || sess.LocalURL != opened || a.player.loadErr != "" {
		t.Fatalf("Quick Play URL = %q, session=%+v, error=%q", opened, sess, a.player.loadErr)
	}
	segment := strings.TrimSuffix(opened, "index.m3u8") + "seg_00000.ts"
	cmd := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_entries",
		"stream=codec_name,codec_type", "-of", "csv=p=0", segment)
	cmd.Env = netx.NoProxyEnv(os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("h264,video")) ||
		!bytes.Contains(out, []byte("aac,audio")) || bytes.Contains(out, []byte(",data")) {
		t.Fatalf("probe Quick Play TS: %v\n%s", err, out)
	}
	cmd = exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-xerror", "-i", segment,
		"-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-")
	cmd.Env = netx.NoProxyEnv(os.Environ())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("decode Quick Play TS: %v\n%s", err, out)
	}
}

func round51AppWithEPG(t *testing.T) (*app, <-chan func()) {
	t.Helper()
	work := make(chan func(), 8)
	a := &app{
		appCtx: t.Context(), disableVideoOpen: true, enableAutoProbes: true,
		dispatchFn: func(fn func()) { work <- fn },
		epgMgr:     epg.NewManager(t.TempDir(), time.Hour),
	}
	a.settings.enableEPG = true
	t.Cleanup(a.closePlayerSession)
	return a, work
}

func round51OpenGuide(t *testing.T, a *app, work <-chan func(), cfg *model.Config, title string) *epg.LookupResult {
	t.Helper()
	a.openChannelInPlayerWithAutoplay(cfg.ID, cfg.Channels[0], nil, nil, 0, false)
	for a.player.epgLoading {
		round23Await(t, work)()
	}
	result := a.player.epgResult
	if result == nil || result.Current == nil || result.Current.Title != title {
		t.Fatalf("EPG for %q = %+v, want %q", cfg.ID, result, title)
	}
	return result
}

func round51WriteGuide(w http.ResponseWriter, title string) {
	now := time.Now().UTC()
	fmt.Fprintf(w, `<tv><programme start="%s" stop="%s" channel="demo-a"><title>%s</title></programme></tv>`,
		now.Add(-time.Hour).Format("20060102150405 -0700"), now.Add(time.Hour).Format("20060102150405 -0700"), title)
}

func round51Config(origin, id, epgURL string) *model.Config {
	return &model.Config{
		ID: id, Type: model.ConfigTypeRemote, RemoteURL: origin + "/" + id + ".m3u", EPGURL: epgURL,
		Channels: []model.Channel{
			{model.KeyName: "demo-a", model.KeyURL: origin + "/" + id + ".mp4", model.KeyTvgID: "demo-a"},
		},
	}
}

func TestRound51PlayerMergeGuideFallbackAndExplicitAuthorization(t *testing.T) {
	requests := make(chan string, 8)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		requests <- r.URL.Path + " " + auth
		switch {
		case r.URL.Path == "/demo-a.xml" && auth == "Bearer demo-a":
			round51WriteGuide(w, "demo-a")
		case r.URL.Path == "/demo-auth.xml" && auth == "Bearer demo-c":
			round51WriteGuide(w, "demo-c")
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(origin.Close)

	first := round51Config(origin.URL, "demo-b", "")
	second := round51Config(origin.URL, "demo-c", "/demo-a.xml")
	second.Headers = map[string]string{"Authorization": "Bearer demo-c"}
	third := round51Config(origin.URL, "demo-a", "/demo-a.xml")
	third.Headers = map[string]string{"Authorization": "Bearer demo-a"}
	members := []*model.Config{first, second, third}
	merged, err := source.NewMergeConfig("demo-a", []string{first.ID, second.ID, third.ID}, members)
	if err != nil {
		t.Fatal(err)
	}
	a, work := round51AppWithEPG(t)
	a.configs = append(members, merged)
	result := round51OpenGuide(t, a, work, merged, "demo-a")
	if a.activeRouteChannel()[model.KeyMergeSourceID] != first.ID || len(result.Attempts) != 2 ||
		!strings.Contains(result.Attempts[0].Error, "HTTP 401") || !result.Attempts[1].Success ||
		round23Await(t, requests) != "/demo-a.xml Bearer demo-c" || round23Await(t, requests) != "/demo-a.xml Bearer demo-a" {
		t.Fatalf("Merge EPG attempts = %+v", result.Attempts)
	}

	merged.EPGURL = origin.URL + "/demo-auth.xml"
	merged.Headers = map[string]string{"Authorization": "Bearer demo-c"}
	result = round51OpenGuide(t, a, work, merged, "demo-c")
	if result.SourceURL != merged.EPGURL || result.Attempts[1].Attempted ||
		round23Await(t, requests) != "/demo-auth.xml Bearer demo-c" || len(requests) != 0 {
		t.Fatalf("Merge explicit EPG attempts = %+v", result.Attempts)
	}
}

func TestRound51SubscriptionHeaderConsentDoesNotAffectEPG(t *testing.T) {
	var playlists, guides atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Global") != "demo-b" {
			t.Errorf("missing global header for %s", r.URL.Path)
		}
		switch r.URL.Path {
		case "/demo-a.m3u":
			playlists.Add(1)
			if got := r.Header.Get("X-Demo"); got != "" {
				t.Errorf("subscription received X-Demo %q with consent cleared", got)
			}
			fmt.Fprint(w, "#EXTM3U\n#EXTINF:-1 tvg-id=\"demo-a\",demo-a\nhttp://"+r.Host+"/demo-c.mp4\n")
		case "/demo-consent.xml":
			guides.Add(1)
			if got := r.Header.Get("X-Demo"); got != "demo-a" {
				t.Errorf("guide received X-Demo %q, want demo-a", got)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			round51WriteGuide(w, "demo-a")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)
	first := round51Config(origin.URL, "demo-b", "")
	member := round51Config(origin.URL, "demo-a", "/demo-consent.xml")
	member.Headers = map[string]string{"X-Demo": "demo-a"}
	member.SetFetchWithHeaders(false)
	a, work := round51AppWithEPG(t)
	a.settings.customHTTPHeaders = "X-Global: demo-b"
	a.configs = []*model.Config{first, member}

	a.refreshConfigAsync(member)
	round23Await(t, work)()
	if playlists.Load() != 1 || a.busyMessage != "" || member.FetchWithHeaders() ||
		len(member.Channels) != 1 || member.Channels[0].URL() != origin.URL+"/demo-c.mp4" {
		t.Fatalf("playlist refresh requests=%d, busy=%q, channels=%+v", playlists.Load(), a.busyMessage, member.Channels)
	}
	round51OpenGuide(t, a, work, member, "demo-a")
	merged, err := source.NewMergeConfig("demo-c", []string{first.ID, member.ID}, a.configs)
	if err != nil {
		t.Fatal(err)
	}
	a.configs = append(a.configs, merged)
	round51OpenGuide(t, a, work, merged, "demo-a")
	if guides.Load() != 2 {
		t.Fatalf("EPG requests=%d, want one direct and one through Merge", guides.Load())
	}
}

func TestRound51HeadlessPlayerAttachmentSkipsStreamProbe(t *testing.T) {
	a := &app{appCtx: t.Context(), disableVideoOpen: true}
	t.Cleanup(a.closePlayerSession)
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.mp4"}
	a.openChannelInPlayerWithAutoplay("", ch, nil, nil, 0, false)
	a.attachVideoPlayer(newTestVideoPlayer(t), nil, nil, nil, ch.URL(), "", nil, "", false, false, a.player.loadReqID)
	if a.player.probeCancel != nil || a.player.metrics != nil {
		t.Fatal("headless attachment started a stream probe without a dispatcher")
	}
}
