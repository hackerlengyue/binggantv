package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"

	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/source"
)

func TestRound37ExternalCatchupUsesOriginalRoutePolicy(t *testing.T) {
	const live = "http://127.0.0.1/demo-a.ts"
	xtream := "http://127.0.0.1" + round36XtreamPath
	proxy := model.UserProxy{ID: "demo-b", Type: "HTTP", Host: "127.0.0.1", Port: "8080"}
	for _, tc := range []struct {
		name, route, target, want string
		cfgType                   model.ConfigType
		useProxy, useHeaders      bool
		isLookback                bool
	}{
		{"attached blocks proxy", live, xtream, "专用代理", model.ConfigTypeMerge, true, true, true},
		{"attached blocks headers", live, xtream, "特定的 header", model.ConfigTypeMerge, false, true, true},
		{"detached retains its identity", xtream, live, "不支持的外部播放器", model.ConfigTypeMerge, true, true, true},
		{"local file target bypasses HTTP policy", "file:///demo-a.mp4", "file:///demo-a.mp4", "不支持的外部播放器", model.ConfigTypeLocal, true, true, false},
		{"catchup file target blocked by origin guard", live, "file:///demo-a.mp4", "远程直播源不允许访问本地文件路径", model.ConfigTypeMerge, true, true, true},
		{"network target uses HTTP policy", "file:///demo-a.mp4", live, "专用代理", model.ConfigTypeMerge, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &model.Config{ID: "demo-a", Type: tc.cfgType}
			if tc.useProxy {
				cfg.ProxyID = proxy.ID
			}
			if tc.useHeaders {
				cfg.Headers = map[string]string{"X-Demo": "sample-header"}
			}
			ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: tc.route, model.KeyCatchupSource: tc.target}
			primary := model.Channel{model.KeyName: "demo-a", model.KeyURL: live}
			primary.SetSubChannels([]model.Channel{ch})
			a := &app{configs: []*model.Config{cfg}, userProxies: []model.UserProxy{proxy}, disableVideoOpen: true}
			a.player.configID, a.player.channel, a.player.activeRoute = cfg.ID, primary, 1
			if tc.isLookback {
				a.player.lookback = &player.LookBackSession{CatchupURL: tc.target}
			}

			// An unsupported kind exercises policy without starting a process.
			a.launchCurrentInExternal(player.ExternalPlayerKind("demo-a"))
			if len(a.pendingToasts) != 1 || !strings.Contains(a.pendingToasts[0].Title, tc.want) {
				t.Fatalf("handoff notices = %v, want %q", a.pendingToasts, tc.want)
			}
			if a.activePlayerURL() != tc.route || len(a.recentPlayed) != 0 {
				t.Fatalf("failed handoff changed route or history: %q, %v", a.activePlayerURL(), a.recentPlayed)
			}
		})
	}
}

func TestRound37ExternalCatchupLaunchesTargetAndRecordsOriginalRoute(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("external player fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	handoff := filepath.Join(dir, "handoff")
	t.Setenv("PATH", dir)
	t.Setenv("ROUND37_HANDOFF", handoff)
	for _, name := range []string{"open", "iina"} {
		round27Executable(t, dir, name, `
for arg do printf '%s' "$arg"; done > "$ROUND37_HANDOFF.tmp"
exec /bin/mv "$ROUND37_HANDOFF.tmp" "$ROUND37_HANDOFF"
`)
	}
	const target = "http://127.0.0.1/demo-b.mp4"
	original := "http://127.0.0.1" + round36XtreamPath
	ch := model.Channel{model.KeyURL: original, model.KeyName: "demo-a", model.KeyCatchupSource: target}
	cfg := &model.Config{ID: "demo-a", Type: model.ConfigTypeMerge, ProxyID: "demo-b",
		Headers: map[string]string{"X-Demo": "sample-header"}}
	a := &app{configs: []*model.Config{cfg}}
	a.player.configID, a.player.channel = cfg.ID, ch
	a.player.lookback = &player.LookBackSession{CatchupURL: target}
	a.launchCurrentInExternal(player.ExternalIINA)

	if len(a.recentPlayed) != 1 || a.recentPlayed[0].ConfigID != cfg.ID ||
		a.recentPlayed[0].Channel.URL() != original || a.recentPlayed[0].Channel[model.KeyHTTPHeader] != "" ||
		a.recentPlayed[0].Channel[model.KeySourceProxyID] != "" || ch.URL() != original {
		t.Fatalf("handoff recorded incorrect history: %v, notices=%v", a.recentPlayed, a.pendingToasts)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, err := os.ReadFile(handoff)
		if err == nil {
			if !strings.HasSuffix(string(data), target) && !strings.HasSuffix(string(data), url.QueryEscape(target)) {
				t.Fatalf("handoff target = %q, want %q", data, target)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRound37LegacyXtreamEPGMatchesPortalSubpath(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, want   string
		otherPort, duplicate bool
	}{
		{name: "same origin", prefix: "/demo-b", want: "/demo-b/player_api.php"},
		{name: "unrelated prefix", prefix: "/demo-c"},
		{name: "media port override", prefix: "/demo-b", otherPort: true, want: "/demo-b/player_api.php"},
		{name: "media port override with unrelated prefix", prefix: "/demo-c", otherPort: true},
		{name: "ambiguous exact prefix", prefix: "/demo-b", duplicate: true},
		{name: "ambiguous media port override", prefix: "/demo-b", otherPort: true, duplicate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				q := r.URL.Query()
				if r.URL.Path != tc.want || q.Get("username") != "demo-a" || q.Get("password") != "demo-b" ||
					q.Get("stream_id") != "101" {
					t.Errorf("unexpected guide request: %s", r.URL)
				}
				_, _ = io.WriteString(w, `{"epg_listings":[{"start":"2026-11-28 10:00:00","end":"2026-11-28 11:00:00","title":"demo-b"}]}`)
			}))
			defer api.Close()
			mediaURL := api.URL
			if tc.otherPort {
				media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					t.Errorf("EPG contacted the media server: %s", r.URL)
					http.NotFound(w, r)
				}))
				defer media.Close()
				mediaURL = media.URL
			}

			newOwner := func(id, prefix string) *model.Config {
				return &model.Config{ID: id, Type: model.ConfigTypeXtream, RemoteURL: api.URL + prefix,
					Username: "demo-a", Password: "demo-b"}
			}
			ownerA, ownerB := newOwner("demo-a", "/demo-a"), newOwner("demo-b", "/demo-b/")
			merge := &model.Config{ID: "demo-c", Type: model.ConfigTypeMerge, MergeSourceIDs: []string{ownerA.ID, ownerB.ID}}
			work := make(chan func(), 1)
			a := &app{configs: []*model.Config{merge, ownerA, ownerB}, disableVideoOpen: true,
				dispatchFn: func(fn func()) { work <- fn }, epgMgr: epg.NewManager(t.TempDir(), time.Hour)}
			t.Cleanup(a.closePlayerSession)
			if tc.duplicate {
				owner := newOwner("demo-d", "/demo-b")
				merge.MergeSourceIDs = append(merge.MergeSourceIDs, owner.ID)
				a.configs = append(a.configs, owner)
			}
			a.settings.enableEPG = true
			route := model.Channel{model.KeyName: "demo-b", model.KeyURL: mediaURL + tc.prefix + round36XtreamPath}
			a.openChannelInPlayerFromConfig(merge.ID, route, []model.Channel{route}, 0)
			a.loadPlayerEPGAsync()
			if a.player.epgLoading {
				round23Await(t, work)()
			}
			result := a.player.epgResult
			if tc.want == "" {
				if hits.Load() != 0 || result == nil || len(result.Attempts) != 0 {
					t.Fatalf("unmatched guide: hits=%d, result=%+v", hits.Load(), result)
				}
			} else if hits.Load() != 1 || result == nil || len(result.Programs) != 1 || result.Programs[0].Title != "demo-b" {
				t.Fatalf("matching guide: hits=%d, result=%+v", hits.Load(), result)
			}
		})
	}
}

func TestRound37FullConfigExportScopesCatchup(t *testing.T) {
	const template = "http://127.0.0.1/demo-a.mp4?utc={utc}"
	for _, typ := range []model.ConfigType{model.ConfigTypeMerge, model.ConfigTypeStalker} {
		t.Run(string(typ), func(t *testing.T) {
			const live = "http://127.0.0.1/demo-a.ts"
			const resolved = "http://127.0.0.1/demo-b.ts"
			detached := model.Channel{model.KeyName: "demo-b", model.KeyURL: "http://127.0.0.1" + round36XtreamPath}
			attached := model.Channel{model.KeyName: "demo-c", model.KeyURL: "http://127.0.0.1/demo-c.ts"}
			shift := model.Channel{model.KeyName: "demo-d", model.KeyURL: "http://127.0.0.1/demo-d.ts", model.KeyCatchup: "shift"}
			primary := model.Channel{model.KeyName: "demo-a", model.KeyURL: live}

			cfg := &model.Config{ID: "demo-a", Type: typ, Catchup: "default", CatchupSource: template}
			wantPrimaryURL := live
			if typ == model.ConfigTypeStalker {
				portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Query().Get("action") {
					case "handshake", "get_profile":
						_, _ = io.WriteString(w, `{"js":{"token":"demo-a"}}`)
					case "create_link":
						_, _ = io.WriteString(w, `{"js":{"cmd":"ffmpeg `+resolved+`"}}`)
					default:
						http.NotFound(w, r)
					}
				}))
				defer portal.Close()
				cfg.RemoteURL, cfg.Password = portal.URL+"/portal.php", "demo-b"
				primary[model.KeyStalkerCmd] = "ffmpeg " + live
				wantPrimaryURL = resolved
			}
			work := make(chan func(), 1)
			out := filepath.Join(t.TempDir(), "demo-a.m3u")
			a := &app{configs: []*model.Config{cfg}, dispatchFn: func(fn func()) { work <- fn },
				testSaveM3UDialog: func(mygo.SaveDialogOptions) (string, error) { return out, nil }}
			export := func(subs []model.Channel) *model.Config {
				t.Helper()
				primary.SetSubChannels(subs)
				cfg.Channels = []model.Channel{primary}
				a.exportConfigM3UAsync(cfg)
				round23Await(t, work)()
				imported, err := source.ImportLocalFile(out, "demo-a")
				if err != nil || len(imported.Channels) != 1 {
					t.Fatalf("reimported playlist = %+v, error = %v", imported, err)
				}
				return imported
			}

			imported := export([]model.Channel{detached, attached, shift})
			ch := imported.Channels[0]
			subs := ch.SubChannels()
			if imported.Catchup != "" || imported.CatchupSource != "" || ch.URL() != wantPrimaryURL || len(subs) != 3 {
				t.Fatalf("reimported header=%q/%q, primary=%v, alternates=%v", imported.Catchup, imported.CatchupSource, ch, subs)
			}
			for _, route := range []model.Channel{ch, subs[1]} {
				if route[model.KeyCatchup] != "default" || route[model.KeyCatchupSource] != template {
					t.Errorf("attached route lost the playlist catchup rule: %v", route)
				}
			}
			if subs[0].URL() != detached.URL() || subs[0][model.KeyCatchup] != "" || subs[0][model.KeyCatchupSource] != "" {
				t.Errorf("detached route inherited the playlist catchup rule: %v", subs[0])
			}
			if subs[2][model.KeyCatchup] != "shift" || subs[2][model.KeyCatchupSource] != "" {
				t.Errorf("explicit shift changed on export: %v", subs[2])
			}
			if primary.URL() != live || primary[model.KeyCatchupSource] != "" || attached[model.KeyCatchupSource] != "" {
				t.Fatal("export mutated the source playlist")
			}

			imported = export([]model.Channel{attached, shift})
			if imported.Catchup != "default" || imported.CatchupSource != template ||
				imported.Channels[0][model.KeyCatchupSource] != "" {
				t.Fatalf("playlist without detached routes lost its catchup header: %+v", imported)
			}
		})
	}
}

func TestRound37XMLTVRedirectKeepsProxySnapshot(t *testing.T) {
	const guide = "http://guide.test/demo-a.xml"
	var aHits, bHits, redirectHits atomic.Int32
	proxy := func(title string, hits *atomic.Int32) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.URL.String() != guide {
				t.Errorf("proxy request = %s, want %s", r.URL, guide)
			}
			_, _ = fmt.Fprintf(w, `<tv><channel id="demo-a"><display-name>demo-a</display-name></channel>
<programme channel="demo-a" start="20261128100000 +0000" stop="20261128110000 +0000"><title>%s</title></programme></tv>`, title)
		}))
		t.Cleanup(server.Close)
		return server
	}
	proxyA, proxyB := proxy("demo-a", &aHits), proxy("demo-b", &bHits)
	entered, unblocked := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(unblocked) }) }
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if redirectHits.Add(1) == 1 {
			close(entered)
			<-unblocked
		}
		http.Redirect(w, r, guide, http.StatusFound)
	}))
	defer redirect.Close()
	defer release()
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(key, "")
	}
	t.Setenv("HTTP_PROXY", proxyA.URL)

	ch := model.Channel{model.KeyURL: "http://127.0.0.1/demo-a.ts", model.KeyTvgID: "demo-a"}
	cfg := &model.Config{ID: "demo-a", Type: model.ConfigTypeMerge, EPGURL: redirect.URL + "/demo-a.xml"}
	work := make(chan func(), 1)
	a := &app{configs: []*model.Config{cfg}, disableVideoOpen: true,
		dispatchFn: func(fn func()) { work <- fn }, epgMgr: epg.NewManager(t.TempDir(), time.Hour)}
	t.Cleanup(a.closePlayerSession)
	a.settings.enableEPG = true
	a.settings.useSystemHTTPProxy = true
	a.openChannelInPlayerFromConfig(cfg.ID, ch, []model.Channel{ch}, 0)
	awaitGuide := func(title string, cached bool) {
		t.Helper()
		round23Await(t, work)()
		got := a.player.epgResult
		if got == nil || len(got.Programs) != 1 || got.Programs[0].Title != title ||
			len(got.Attempts) != 1 || got.Attempts[0].FromCache != cached {
			t.Fatalf("guide lookup = %+v, want title=%q cached=%t", got, title, cached)
		}
	}

	a.loadPlayerEPGAsync()
	round23Await(t, entered)
	t.Setenv("HTTP_PROXY", proxyB.URL)
	release()
	awaitGuide("demo-a", false)

	t.Setenv("HTTP_PROXY", proxyA.URL)
	a.loadPlayerEPGAsync()
	awaitGuide("demo-a", true)

	t.Setenv("HTTP_PROXY", proxyB.URL)
	a.loadPlayerEPGAsync()
	awaitGuide("demo-b", false)
	if redirectHits.Load() != 2 || aHits.Load() != 1 || bHits.Load() != 1 {
		t.Fatalf("requests: redirect=%d proxy A=%d proxy B=%d", redirectHits.Load(), aHits.Load(), bHits.Load())
	}
}

func TestRound37ShiftCatchupResumesAcrossWallClockSeconds(t *testing.T) {
	a := &app{store: openMemoryStore(t), disableVideoOpen: true}
	t.Cleanup(a.closePlayerSession)
	a.settings.recordPlaybackProgress = true
	a.settings.clearVideoOnSwitch = true
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.ts", model.KeyCatchup: "shift"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	start := time.Unix(1795860000, 0)
	prog := epg.Programme{Title: "demo-a", Start: start, Stop: start.Add(time.Hour)}
	a.startCatchupPlayback(prog)

	oldURL := a.player.lookback.CatchupURL
	first, err := url.Parse(oldURL)
	if err != nil {
		t.Fatal(err)
	}
	lutc, err := strconv.ParseInt(first.Query().Get("lutc"), 10, 64)
	if err != nil {
		t.Fatalf("shift URL = %q: %v", oldURL, err)
	}
	round35AttachVideo(t, a, oldURL)
	a.seekPlayerTo(35*time.Second, round36Duration)
	a.exitCatchupToLive()
	round36AssertResume(t, a, 0)
	time.Sleep(time.Until(time.Unix(lutc+1, 0)))
	a.startCatchupPlayback(prog)
	if current := a.player.lookback.CatchupURL; oldURL == current {
		t.Fatalf("shift URL held the old wall-clock parameter: %q", current)
	}
	round36AssertAttachedResume(t, a, a.player.lookback.CatchupURL, 35*time.Second)
}

func TestRound37CatchupCheckpointDistinguishesRulesOnSameLiveURL(t *testing.T) {
	a := &app{store: openMemoryStore(t), disableVideoOpen: true}
	t.Cleanup(a.closePlayerSession)
	a.settings.recordPlaybackProgress = true
	live := "http://127.0.0.1/demo-a.ts"
	first := model.Channel{model.KeyName: "demo-a", model.KeyURL: live, model.KeyCatchup: "shift"}
	second := model.Channel{model.KeyName: "demo-b", model.KeyURL: live,
		model.KeyCatchup: "append", model.KeyCatchupSource: "?start={utc}"}
	start := time.Unix(1795860000, 0)
	prog := epg.Programme{Title: "demo-a", Start: start, Stop: start.Add(time.Hour)}
	playCatchup := func(ch model.Channel) {
		a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
		a.startCatchupPlayback(prog)
	}
	playCatchup(first)
	round35AttachVideo(t, a, a.player.lookback.CatchupURL)
	a.seekPlayerTo(35*time.Second, round36Duration)
	a.exitCatchupToLive()
	playCatchup(second)
	round36AssertResume(t, a, 0)
	playCatchup(first)
	round36AssertResume(t, a, 35*time.Second)
}

func TestRound37ClosingReadyDecoderKeepsUnappliedCheckpoint(t *testing.T) {
	a := &app{store: openMemoryStore(t), disableVideoOpen: true}
	t.Cleanup(a.closePlayerSession)
	a.settings.recordPlaybackProgress = true
	a.settings.clearVideoOnSwitch = true
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: filePathToURL(filepath.Join(t.TempDir(), "demo-a.mp4"))}
	open := func() { a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0) }
	attachUnplayed := func() {
		t.Helper()
		round35AttachVideo(t, a, ch.URL())
		a.player.video.Pause()
		if !a.player.video.Ready() || a.currentPlayerPosition() != 0 || a.player.appliedResume {
			t.Fatalf("decoder fixture at %v, ready=%t, resume applied=%t",
				a.currentPlayerPosition(), a.player.video.Ready(), a.player.appliedResume)
		}
	}
	const checkpoint = 35 * time.Second
	open()
	attachUnplayed()
	a.seekPlayerTo(checkpoint, round36Duration)
	a.closePlayerSession()

	open()
	round36AssertResume(t, a, checkpoint)
	attachUnplayed()
	a.closePlayerSession()

	open()
	round36AssertAttachedResume(t, a, ch.URL(), checkpoint)
	a.closePlayerSession()

	open()
	round36AssertResume(t, a, checkpoint)
	attachUnplayed()
	a.seekPlayerTo(0, round36Duration)
	a.closePlayerSession()
	open()
	round36AssertResume(t, a, 0)
	id, _ := a.currentPlaybackProgressID()
	if saved, ok, err := a.store.GetPlaybackProgress(id); err != nil || ok {
		t.Fatalf("explicit seek to zero left checkpoint %+v, exists=%t, error=%v", saved, ok, err)
	}
}

func TestRound37FavoriteRemotePlaylistCatchup(t *testing.T) {
	const template = "http://127.0.0.1/demo-a.mp4?utc={utc}"
	playlist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `#EXTM3U catchup="default" catchup-source="%s"
#EXTINF:-1,demo-a
http://127.0.0.1/demo-a.ts
#EXTINF:-1 catchup="shift",demo-b
http://127.0.0.1/demo-b.ts
`, template)
	}))
	defer playlist.Close()
	cfg := &model.Config{ID: "demo-a", Type: model.ConfigTypeRemote, RemoteURL: playlist.URL}
	if err := source.RefreshConfig(t.Context(), playlist.Client(), cfg, nil); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Channels) != 2 || cfg.CatchupSource != template || cfg.Channels[0][model.KeyCatchupSource] != "" {
		t.Fatalf("invalid header-only catchup fixture: %+v", cfg)
	}
	a := &app{configs: []*model.Config{cfg}, activeConfigID: cfg.ID, store: openMemoryStore(t), disableVideoOpen: true}
	t.Cleanup(a.closePlayerSession)
	start := time.Unix(1795860000, 0)
	prog := epg.Programme{Title: "demo-a", Start: start, Stop: start.Add(time.Hour)}
	for _, ch := range cfg.Channels {
		if err := a.toggleFavorite(ch); err != nil {
			t.Fatal(err)
		}
	}
	favorites, err := a.store.ListFavorites()
	if err != nil || len(favorites) != 2 {
		t.Fatalf("favorites = %v, error = %v", favorites, err)
	}
	for _, favorite := range favorites {
		ch := favorite.Channel
		a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
		a.startCatchupPlayback(prog)
		if a.player.lookback == nil {
			t.Fatalf("could not start catchup from favorite %v", ch)
		}
		wantMode, wantTemplate := "default", template
		wantURL := "http://127.0.0.1/demo-a.mp4?utc=1795860000"
		if ch.Name() == "demo-b" {
			wantMode, wantTemplate = "shift", ""
			wantURL = ch.URL() + "?utc=1795860000&lutc="
		}
		if ch[model.KeyCatchup] != wantMode || ch[model.KeyCatchupSource] != wantTemplate ||
			(wantMode == "shift" && !strings.HasPrefix(a.player.lookback.CatchupURL, wantURL)) ||
			(wantMode != "shift" && a.player.lookback.CatchupURL != wantURL) {
			t.Fatalf("favorite %v played %q, want mode=%q template=%q URL=%q",
				ch, a.player.lookback.CatchupURL, wantMode, wantTemplate, wantURL)
		}
	}
	// The built-in shift rule also takes precedence while still in the subscription.
	a.openChannelInPlayerFromConfig(cfg.ID, cfg.Channels[1], cfg.Channels, 1)
	a.startCatchupPlayback(prog)
	if a.player.lookback == nil || !strings.HasPrefix(a.player.lookback.CatchupURL, cfg.Channels[1].URL()+"?utc=1795860000&lutc=") {
		t.Fatalf("subscription template overrode explicit shift: %+v", a.player.lookback)
	}
}

func TestRound37MigratesMatchingLegacyCatchupCheckpoint(t *testing.T) {
	a := &app{store: openMemoryStore(t), disableVideoOpen: true}
	t.Cleanup(a.closePlayerSession)
	a.settings.recordPlaybackProgress = true
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.ts",
		model.KeyCatchupSource: "http://127.0.0.1/demo-b.mp4"}
	legacyID := "catchup:" + ch[model.KeyCatchupSource]
	round36SaveCheckpoint(t, a, legacyID, "catchup", 35*time.Second)
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	start := time.Unix(1795860000, 0)
	a.startCatchupPlayback(epg.Programme{Title: "demo-a", Start: start, Stop: start.Add(time.Hour)})
	round36AssertResume(t, a, 35*time.Second)
	id, _ := a.currentPlaybackProgressID()
	if saved, ok, err := a.store.GetPlaybackProgress(id); err != nil || !ok || saved.PositionSec != 35 || id == legacyID {
		t.Fatalf("migrated checkpoint = %+v, found=%t, error=%v", saved, ok, err)
	}
	if _, ok, err := a.store.GetPlaybackProgress(legacyID); err != nil || ok {
		t.Fatalf("legacy checkpoint remains: found=%t, error=%v", ok, err)
	}
}
