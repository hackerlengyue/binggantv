package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/player"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

func TestStalkerFavoriteEditURLOverridesPortalResolution(t *testing.T) {
	var createLinkCalls atomic.Int32
	var portalMediaHits atomic.Int32
	var directStreamHits atomic.Int32

	const hlsManifest = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n"

	var portalSrv *httptest.Server
	portalSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/server/load.php":
			switch r.URL.Query().Get("action") {
			case "handshake":
				_, _ = io.WriteString(w, `{"js":{"token":"tok-stalker-1"}}`)
			case "create_link":
				createLinkCalls.Add(1)
				_, _ = io.WriteString(w, `{"js":{"cmd":"ffrt `+portalSrv.URL+`/resolved/live.m3u8"}}`)
			default:
				http.NotFound(w, r)
			}
		case "/resolved/live.m3u8":
			portalMediaHits.Add(1)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, hlsManifest)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(portalSrv.Close)

	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/replacement.m3u8" {
			directStreamHits.Add(1)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, hlsManifest)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(directSrv.Close)

	portalMediaURL := portalSrv.URL + "/resolved/live.m3u8"
	replacementURL := directSrv.URL + "/replacement.m3u8"

	st, err := store.Open(filepath.Join(t.TempDir(), "stalker-fav.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := newApp()
	t.Cleanup(a.shutdown)
	a.store = st
	a.favorites = nil
	a.rebuildFavoriteIndex()
	a.httpClient = portalSrv.Client()
	a.relaySrv = player.NewRelayServer(false)

	var openCount atomic.Int32
	var openedLocalURL string
	a.testOpenVideoURL = func(localURL string) (*ui.VideoPlayer, error) {
		openedLocalURL = localURL
		openCount.Add(1)
		return ui.NewVideoPlayer(&zeroDurationVODDecoder{})
	}
	fetchOpenedStream := func() {
		t.Helper()
		if openedLocalURL == "" {
			t.Fatal("expected testOpenVideoURL to receive a local relay URL")
		}
		resp, err := http.Get(openedLocalURL)
		if err != nil {
			t.Fatalf("GET relay local URL %q: %v", openedLocalURL, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET relay local URL %q status = %d, want 200", openedLocalURL, resp.StatusCode)
		}
	}
	a.disableVideoOpen = false
	a.enableAutoProbes = true

	var dispatchMu sync.Mutex
	var dispatched []func()
	dispatchDone := make(chan struct{}, 8)
	runPlaybackAndWait := func(ch model.Channel) {
		t.Helper()
		a.dispatchFn = func(fn func()) {
			dispatchMu.Lock()
			dispatched = append(dispatched, fn)
			dispatchMu.Unlock()
			select {
			case dispatchDone <- struct{}{}:
			default:
			}
		}
		defer func() { a.dispatchFn = nil }()
		a.player.channel = ch.Clone()
		a.player.configID = ""
		a.player.activeRoute = 0
		a.player.playing = true
		a.player.nativeFallbackToRelay = true
		beforeOpen := openCount.Load()
		if msg := a.preparePlayerPlaybackAttempt(false, false, playerStartPoint{}, false); msg != "" {
			t.Fatalf("preparePlayerPlaybackAttempt failed: %s", msg)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			for {
				dispatchMu.Lock()
				if len(dispatched) == 0 {
					dispatchMu.Unlock()
					break
				}
				fn := dispatched[0]
				dispatched = dispatched[1:]
				dispatchMu.Unlock()
				fn()
			}
			if !a.player.loading && openCount.Load() > beforeOpen {
				return
			}
			select {
			case <-dispatchDone:
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Fatalf("timed out waiting for playback (loading=%v loadErr=%q probeURL=%q)",
			a.player.loading, a.player.loadErr, a.player.activeProbeURL)
	}

	stalkerCfg := &model.Config{
		ID:        "stk-fav-cfg",
		Title:     "Stalker Portal",
		Type:      model.ConfigTypeStalker,
		RemoteURL: portalSrv.URL + "/c",
		Password:  "00:1A:79:11:22:33",
		MetaData: map[string]string{
			"endpoint": portalSrv.URL + "/server/load.php",
		},
	}
	a.setConfigs([]*model.Config{stalkerCfg})

	stalkerCh := model.Channel{
		model.KeyName:          "Stalker Live",
		model.KeyURL:           portalSrv.URL + "/ch/1",
		model.KeyGroupTitle:    "News",
		model.KeyStalkerCmd:    "ffrt " + portalSrv.URL + "/ch/1",
		model.KeyStalkerPortal: stalkerCfg.RemoteURL,
		model.KeyStalkerMAC:    stalkerCfg.Password,
		model.KeyStalkerEndpt:  portalSrv.URL + "/server/load.php",
		model.KeyStreamID:      "10",
	}
	stalkerCh.EnsureKey()
	if err := a.toggleFavoriteFromConfig(stalkerCfg, stalkerCh); err != nil {
		t.Fatalf("toggleFavoriteFromConfig: %v", err)
	}
	if len(a.favorites) != 1 {
		t.Fatalf("expected 1 favorite, got %d", len(a.favorites))
	}

	// 1. Rename the favorite without modifying the URL -> Stalker metadata stays intact
	// and playback/casting/export still resolve via the portal (create_link called).
	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChName = "Stalker Renamed"
	a.editChGroup = "Updated News"
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("rename Stalker favorite failed: %s", a.editChError)
	}
	renamed := a.favorites[0].Channel
	if renamed.Name() != "Stalker Renamed" || renamed.Group() != "Updated News" {
		t.Fatalf("renamed favorite metadata mismatch: %+v", renamed)
	}
	if renamed[model.KeyStalkerCmd] != stalkerCh[model.KeyStalkerCmd] ||
		renamed[model.KeyStalkerPortal] != stalkerCfg.RemoteURL ||
		renamed[model.KeyStalkerMAC] != stalkerCfg.Password ||
		renamed[model.KeyStalkerEndpt] != portalSrv.URL+"/server/load.php" {
		t.Fatalf("non-URL edit dropped Stalker metadata: %+v", renamed)
	}

	runPlaybackAndWait(renamed)
	if a.player.loadErr != "" {
		t.Fatalf("renamed Stalker favorite playback failed: %s", a.player.loadErr)
	}
	fetchOpenedStream()
	if createLinkCalls.Load() < 1 {
		t.Fatalf("expected create_link to be called for renamed Stalker favorite, got %d", createLinkCalls.Load())
	}
	if portalMediaHits.Load() < 1 {
		t.Fatalf("expected portal resolved stream to be fetched for renamed Stalker favorite, got %d hits", portalMediaHits.Load())
	}
	if a.player.activeProbeURL != portalMediaURL {
		t.Fatalf("renamed Stalker playback probe URL = %q, want %q", a.player.activeProbeURL, portalMediaURL)
	}
	a.stopPlayerPlaybackHandles(true)

	// Cast scoping for renamed Stalker favorite still requests Stalker resolution.
	_, _, _, castStalker := a.dlnaCastHeaderScoping(nil, renamed, renamed.URL(), "", nil, false)
	if !castStalker.needResolve || castStalker.cmd != stalkerCh[model.KeyStalkerCmd] {
		t.Fatalf("renamed Stalker favorite cast scoping = %+v, want needResolve=true", castStalker)
	}

	// M3U export for renamed Stalker favorite calls create_link and exports resolved URL.
	beforeExportCalls := createLinkCalls.Load()
	exportedRenamed, expCount, _, err := a.buildExportM3U(context.Background(), nil, []model.Channel{renamed}, nil, nil)
	if err != nil || expCount != 1 {
		t.Fatalf("buildExportM3U(renamed) = (count=%d err=%v), want (1, nil)", expCount, err)
	}
	if createLinkCalls.Load() <= beforeExportCalls {
		t.Fatalf("expected M3U export of renamed Stalker favorite to call create_link")
	}
	if !strings.Contains(exportedRenamed, portalMediaURL) {
		t.Fatalf("expected exported renamed Stalker M3U to contain %q, got:\n%s", portalMediaURL, exportedRenamed)
	}

	// 2. Edit the favorite's URL to a replacement direct URL -> Stalker metadata is cleared
	// and playback, casting, preload, and export use the replacement URL directly without create_link.
	createLinkCalls.Store(0)
	portalMediaHits.Store(0)
	directStreamHits.Store(0)
	openCount.Store(0)

	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChURL = replacementURL
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("edit Stalker favorite URL failed: %s", a.editChError)
	}
	replaced := a.favorites[0].Channel
	if replaced.URL() != replacementURL {
		t.Fatalf("replaced favorite URL = %q, want %q", replaced.URL(), replacementURL)
	}
	for _, key := range []string{
		model.KeyStalkerCmd,
		model.KeyStalkerPortal,
		model.KeyStalkerMAC,
		model.KeyStalkerEndpt,
		model.KeyStalkerMediaType,
		model.KeyStalkerSeries,
	} {
		if strings.TrimSpace(replaced[key]) != "" {
			t.Fatalf("expected %s to be cleared after URL replacement, got %q", key, replaced[key])
		}
	}

	runPlaybackAndWait(replaced)
	if a.player.loadErr != "" {
		t.Fatalf("replaced Stalker favorite playback failed: %s", a.player.loadErr)
	}
	fetchOpenedStream()
	if createLinkCalls.Load() != 0 {
		t.Fatalf("expected zero create_link calls after URL replacement, got %d", createLinkCalls.Load())
	}
	if portalMediaHits.Load() != 0 {
		t.Fatalf("expected zero old portal media hits after URL replacement, got %d", portalMediaHits.Load())
	}
	if directStreamHits.Load() < 1 {
		t.Fatalf("expected replacement direct stream to be fetched, got %d hits", directStreamHits.Load())
	}
	if a.player.activeProbeURL != replacementURL {
		t.Fatalf("replaced favorite playback probe URL = %q, want %q", a.player.activeProbeURL, replacementURL)
	}
	a.stopPlayerPlaybackHandles(true)

	// Casting uses the replacement URL directly without Stalker resolution.
	castURL, _, _, castStalkerAfter := a.dlnaCastHeaderScoping(nil, replaced, replaced.URL(), "", nil, false)
	if castURL != replacementURL || castStalkerAfter.needResolve || castStalkerAfter.cmd != "" {
		t.Fatalf("replaced favorite cast scoping = (url=%q stalker=%+v), want direct %q without Stalker",
			castURL, castStalkerAfter, replacementURL)
	}

	// DLNA next-channel preload also uses the replacement URL directly.
	a.player.playlist = []model.Channel{replaced.Clone()}
	a.player.playlistConfigIDs = []string{""}
	preload, err := a.resolveDLNANextPreload(0)
	if err != nil {
		t.Fatalf("resolveDLNANextPreload(replaced): %v", err)
	}
	if preload.rawURL != replacementURL || preload.needStalkerResolve || preload.stalkerCmd != "" {
		t.Fatalf("replaced favorite DLNA preload = %+v, want direct %q without Stalker", preload, replacementURL)
	}

	// M3U export writes the replacement URL directly without calling create_link.
	exportedReplaced, expCount, _, err := a.buildExportM3U(context.Background(), nil, []model.Channel{replaced}, nil, nil)
	if err != nil || expCount != 1 {
		t.Fatalf("buildExportM3U(replaced) = (count=%d err=%v), want (1, nil)", expCount, err)
	}
	if createLinkCalls.Load() != 0 {
		t.Fatalf("expected M3U export of replaced favorite not to call create_link, got %d", createLinkCalls.Load())
	}
	if !strings.Contains(exportedReplaced, replacementURL) || strings.Contains(exportedReplaced, portalMediaURL) {
		t.Fatalf("unexpected exported M3U after URL replacement:\n%s", exportedReplaced)
	}
}

func TestStalkerChannelEditSyncAsyncAndMultiRoute(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "stalker-edit.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &model.Config{
		ID:        "stk-edit-cfg",
		Title:     "Stalker Channels",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal.example.test/c",
		Password:  "00:1A:79:AA:BB:CC",
		Channels: []model.Channel{
			{
				model.KeyName:             "Cmd Only",
				model.KeyGroupTitle:       "Movies",
				model.KeyStalkerCmd:       "/media/movie_1.mpg",
				model.KeyStalkerPortal:    "http://portal.example.test/c",
				model.KeyStalkerMAC:       "00:1A:79:AA:BB:CC",
				model.KeyStalkerMediaType: "series",
				model.KeyStalkerSeries:    "2",
			},
			{
				model.KeyName:          "Async Live",
				model.KeyURL:           "http://portal.example.test/ch/2",
				model.KeyGroupTitle:    "Live",
				model.KeyStalkerCmd:    "ffrt http://portal.example.test/ch/2",
				model.KeyStalkerPortal: "http://portal.example.test/c",
				model.KeyStalkerMAC:    "00:1A:79:AA:BB:CC",
			},
		},
	}
	cfg.NormalizeDefaults()
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	loaded, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	loaded.NormalizeDefaults()

	a := newApp()
	t.Cleanup(a.shutdown)
	a.store = st
	a.setConfigs([]*model.Config{loaded})

	// 1. Sync config channel edit: rename command-only Stalker channel without changing URL -> preserve Stalker metadata.
	a.openEditChannelModal(loaded.ID, loaded.Channels[0], false)
	a.editChName = "Cmd Only Renamed"
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("rename command-only Stalker channel failed: %s", a.editChError)
	}
	if loaded.Channels[0][model.KeyStalkerCmd] != "/media/movie_1.mpg" ||
		loaded.Channels[0][model.KeyStalkerMediaType] != "series" ||
		loaded.Channels[0][model.KeyStalkerSeries] != "2" {
		t.Fatalf("sync rename dropped Stalker metadata: %+v", loaded.Channels[0])
	}

	// 2. Sync config channel edit: provide replacement URL -> clears all Stalker metadata.
	direct1 := "https://cdn.direct.example/movie_1.m3u8"
	a.openEditChannelModal(loaded.ID, loaded.Channels[0], false)
	a.editChURL = direct1
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("replace command-only Stalker channel URL failed: %s", a.editChError)
	}
	if loaded.Channels[0].URL() != direct1 ||
		loaded.Channels[0][model.KeyStalkerCmd] != "" ||
		loaded.Channels[0][model.KeyStalkerPortal] != "" ||
		loaded.Channels[0][model.KeyStalkerMAC] != "" ||
		loaded.Channels[0][model.KeyStalkerMediaType] != "" ||
		loaded.Channels[0][model.KeyStalkerSeries] != "" {
		t.Fatalf("sync URL replacement left stale Stalker metadata: %+v", loaded.Channels[0])
	}

	// 3. Async worker path (runChannelEditWrite): verify rename preserves, URL override clears.
	ch1 := loaded.Channels[1]
	next, _, err := runChannelEditWrite(st, channelEditSnapshot{
		cfgID:     loaded.ID,
		entryID:   ch1.EntryID(),
		origName:  ch1.Name(),
		origGroup: ch1.Group(),
		origSnap:  ch1.Clone(),
	}, channelEditForm{
		name:   "Async Live Renamed",
		rawURL: ch1.URL(),
		group:  ch1.Group(),
	})
	if err != nil {
		t.Fatalf("runChannelEditWrite(rename): %v", err)
	}
	if next.Channels[1][model.KeyStalkerCmd] != ch1[model.KeyStalkerCmd] {
		t.Fatalf("async rename dropped Stalker metadata: %+v", next.Channels[1])
	}

	direct2 := "https://cdn.direct.example/live2.m3u8"
	ch1AfterRename := next.Channels[1]
	next2, _, err := runChannelEditWrite(st, channelEditSnapshot{
		cfgID:     loaded.ID,
		entryID:   ch1AfterRename.EntryID(),
		origName:  ch1AfterRename.Name(),
		origGroup: ch1AfterRename.Group(),
		origSnap:  ch1AfterRename.Clone(),
	}, channelEditForm{
		name:   ch1AfterRename.Name(),
		rawURL: direct2,
		group:  ch1AfterRename.Group(),
	})
	if err != nil {
		t.Fatalf("runChannelEditWrite(replace URL): %v", err)
	}
	if next2.Channels[1].URL() != direct2 ||
		next2.Channels[1][model.KeyStalkerCmd] != "" ||
		next2.Channels[1][model.KeyStalkerPortal] != "" ||
		next2.Channels[1][model.KeyStalkerMAC] != "" {
		t.Fatalf("async URL replacement left stale Stalker metadata: %+v", next2.Channels[1])
	}

	// 4. Multi-route Stalker favorite: overriding primary URL clears primary Stalker metadata
	// while preserving untouched alternate Stalker routes in SubChannels.
	multi := model.Channel{
		model.KeyName:          "Multi Stalker",
		model.KeyURL:           "http://portal.example.test/ch/primary",
		model.KeyGroupTitle:    "Sports",
		model.KeyStalkerCmd:    "ffrt http://portal.example.test/ch/primary",
		model.KeyStalkerPortal: "http://portal.example.test/c",
		model.KeyStalkerMAC:    "00:1A:79:AA:BB:CC",
	}
	altRoute := model.Channel{
		model.KeyName:          "Multi Stalker",
		model.KeyURL:           "http://portal.example.test/ch/backup",
		model.KeyStalkerCmd:    "ffrt http://portal.example.test/ch/backup",
		model.KeyStalkerPortal: "http://portal.example.test/c",
		model.KeyStalkerMAC:    "00:1A:79:AA:BB:CC",
	}
	multi.SetSubChannels([]model.Channel{altRoute})
	multi.EnsureKey()
	a.favorites = []model.Favorite{{Key: multi.Key(), Channel: multi}}
	a.rebuildFavoriteIndex()
	a.store = nil

	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChURL = "https://cdn.direct.example/primary.m3u8"
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("edit multi-route Stalker favorite failed: %s", a.editChError)
	}
	gotMulti := a.favorites[0].Channel
	if gotMulti.URL() != "https://cdn.direct.example/primary.m3u8" || gotMulti[model.KeyStalkerCmd] != "" {
		t.Fatalf("primary route should become direct after URL replacement: %+v", gotMulti)
	}
	subs := gotMulti.SubChannels()
	if len(subs) != 1 || subs[0][model.KeyStalkerCmd] != altRoute[model.KeyStalkerCmd] {
		t.Fatalf("untouched alternate Stalker route should stay intact, got %+v", subs)
	}
}

func TestExportM3UXtreamRefererOriginScoping(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)

	const portalReferer = "https://portal.example:8443/portal/watch"
	const customSameOriginRef = "https://portal.example:8443/custom/player"

	xtCfg := &model.Config{
		ID:        "xt-export-scope",
		Title:     "Xtream Portal",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "https://portal.example:8443/player_api.php",
		Username:  "alice",
		Password:  "secret",
		Headers: map[string]string{
			"Referer":       portalReferer,
			"Authorization": "Bearer portal-secret-token",
			"Cookie":        "sid=portal-session",
			"Accept":        "video/mp2t",
		},
	}

	sameOriginCh := model.Channel{
		model.KeyName:       "Same Origin Live",
		model.KeyURL:        "https://portal.example:8443/live/alice/secret/101.ts",
		model.KeyGroupTitle: "Live",
	}
	sameOriginCustomRefCh := model.Channel{
		model.KeyName:         "Same Origin Custom Ref",
		model.KeyURL:          "https://portal.example:8443/live/alice/secret/102.ts",
		model.KeyGroupTitle:   "Live",
		model.KeyHTTPReferrer: customSameOriginRef,
	}
	crossOriginDirectCh := model.Channel{
		model.KeyName:       "Cross Origin Direct",
		model.KeyURL:        "https://cdn.other.example/live/201.m3u8",
		model.KeyGroupTitle: "Direct",
		model.KeyHTTPHeader: "Referer: " + portalReferer + "\nAccept: */*",
	}
	crossOriginPortDiffCh := model.Channel{
		model.KeyName:       "Different Scheme Or Port",
		model.KeyURL:        "http://portal.example/live/alice/secret/202.ts",
		model.KeyGroupTitle: "Direct",
	}
	multiRouteCh := model.Channel{
		model.KeyName:       "Multi Route Xtream",
		model.KeyURL:        "https://portal.example:8443/live/alice/secret/301.ts",
		model.KeyGroupTitle: "Multi",
	}
	multiRouteCh.SetSubChannels([]model.Channel{
		{
			model.KeyURL: "https://portal.example:8443/live/alice/secret/301-hd.ts",
		},
		{
			model.KeyURL:          "https://cdn.other.example/live/301-backup.m3u8",
			model.KeyHTTPReferrer: portalReferer,
		},
		{
			model.KeyURL: "rtsp://portal.example:8443/live/301",
		},
	})
	crossPrimarySameSubCh := model.Channel{
		model.KeyName:       "Cross Primary Same Sub",
		model.KeyURL:        "https://cdn.other.example/live/401.m3u8",
		model.KeyGroupTitle: "Multi",
	}
	crossPrimarySameSubCh.SetSubChannels([]model.Channel{
		{
			model.KeyURL: "https://portal.example:8443/live/alice/secret/401.ts",
		},
	})

	xtCfg.Channels = []model.Channel{
		sameOriginCh,
		sameOriginCustomRefCh,
		crossOriginDirectCh,
		crossOriginPortDiffCh,
		multiRouteCh,
		crossPrimarySameSubCh,
	}
	a.setConfigs([]*model.Config{xtCfg})

	content, exported, skipped, err := a.buildExportM3U(context.Background(), xtCfg, xtCfg.Channels, nil, nil)
	if err != nil {
		t.Fatalf("buildExportM3U failed: %v", err)
	}
	if exported != 10 || skipped != 0 {
		t.Fatalf("buildExportM3U counts = (exported=%d skipped=%d), want (10, 0)", exported, skipped)
	}
	if strings.Contains(content, "portal-secret-token") || strings.Contains(content, "portal-session") {
		t.Fatalf("M3U export leaked credential headers:\n%s", content)
	}

	parsed, err := m3u.ParseString(content)
	if err != nil {
		t.Fatalf("m3u.ParseString(exported): %v", err)
	}
	if len(parsed.Channels) != 6 {
		t.Fatalf("re-imported channel count = %d, want 6", len(parsed.Channels))
	}

	assertHasNoReferer := func(label string, ch model.Channel) {
		t.Helper()
		if got := strings.TrimSpace(ch[model.KeyHTTPReferrer]); got != "" {
			t.Fatalf("%s leaked dedicated Referer after export+reimport: %q", label, got)
		}
		hdrs := source.ParseCustomHeaders(ch[model.KeyHTTPHeader])
		for k, v := range hdrs {
			if strings.EqualFold(strings.TrimSpace(k), "Referer") {
				t.Fatalf("%s leaked Referer in CustomHeaders after export+reimport: %q=%q", label, k, v)
			}
		}
		_, resolvedRef, resolvedHdrs := a.resolveChannelHeaders(nil, ch)
		if resolvedRef != "" {
			t.Fatalf("%s resolved non-empty Referer after reimport: %q", label, resolvedRef)
		}
		for k, v := range resolvedHdrs {
			if strings.EqualFold(strings.TrimSpace(k), "Referer") {
				t.Fatalf("%s resolved Referer header after reimport: %q=%q", label, k, v)
			}
		}
	}

	// 1. Same-origin stream retains portal Referer and safe Accept header.
	gotSame := parsed.Channels[0]
	if gotSame[model.KeyHTTPReferrer] != portalReferer {
		t.Fatalf("same-origin Referer = %q, want %q", gotSame[model.KeyHTTPReferrer], portalReferer)
	}
	if hdrs := source.ParseCustomHeaders(gotSame[model.KeyHTTPHeader]); hdrs["Accept"] != "video/mp2t" {
		t.Fatalf("same-origin safe Accept header = %q, want video/mp2t", hdrs["Accept"])
	}

	// 2. Same-origin stream with explicit per-channel Referer preserves its custom Referer.
	gotSameCustom := parsed.Channels[1]
	if gotSameCustom[model.KeyHTTPReferrer] != customSameOriginRef {
		t.Fatalf("same-origin custom Referer = %q, want %q", gotSameCustom[model.KeyHTTPReferrer], customSameOriginRef)
	}

	// 3. Cross-origin direct_source receives NO portal Referer (dedicated or CustomHeaders),
	// while keeping safe custom Accept header.
	gotCross := parsed.Channels[2]
	assertHasNoReferer("cross-origin direct_source", gotCross)
	if hdrs := source.ParseCustomHeaders(gotCross[model.KeyHTTPHeader]); hdrs["Accept"] != "*/*" {
		t.Fatalf("cross-origin safe channel Accept header = %q, want */*", hdrs["Accept"])
	}

	// 4. Different scheme/port on same host is cross-origin -> NO Referer.
	assertHasNoReferer("different-scheme/port stream", parsed.Channels[3])

	// 5. Multi-route channel: same-origin primary and sub keep Referer; cross-origin & RTSP subs strip Referer.
	gotMulti := parsed.Channels[4]
	if gotMulti[model.KeyHTTPReferrer] != portalReferer {
		t.Fatalf("multi-route same-origin primary Referer = %q, want %q", gotMulti[model.KeyHTTPReferrer], portalReferer)
	}
	multiSubs := gotMulti.SubChannels()
	if len(multiSubs) != 3 {
		t.Fatalf("multi-route sub count = %d, want 3", len(multiSubs))
	}
	if multiSubs[0][model.KeyHTTPReferrer] != portalReferer {
		t.Fatalf("multi-route same-origin sub Referer = %q, want %q", multiSubs[0][model.KeyHTTPReferrer], portalReferer)
	}
	assertHasNoReferer("multi-route cross-origin sub", multiSubs[1])
	assertHasNoReferer("multi-route rtsp sub", multiSubs[2])

	// 6. Cross-origin primary drops Referer while its same-origin sub keeps Referer.
	gotCrossPrimary := parsed.Channels[5]
	assertHasNoReferer("cross-origin primary", gotCrossPrimary)
	crossSubs := gotCrossPrimary.SubChannels()
	if len(crossSubs) != 1 || crossSubs[0][model.KeyHTTPReferrer] != portalReferer {
		t.Fatalf("same-origin sub under cross-origin primary = %+v, want Referer %q", crossSubs, portalReferer)
	}

	// 7. Non-Xtream channel with explicit per-channel Referer retains it on export + re-import.
	remoteCfg := &model.Config{
		ID:   "remote-ref",
		Type: model.ConfigTypeRemote,
	}
	remoteCh := model.Channel{
		model.KeyName:         "Explicit Direct Ref",
		model.KeyURL:          "https://cdn.other.example/live/direct.m3u8",
		model.KeyHTTPReferrer: "https://player.other.example/embed",
	}
	remoteM3U, expRemote, _, err := a.buildExportM3U(context.Background(), remoteCfg, []model.Channel{remoteCh}, nil, nil)
	if err != nil || expRemote != 1 {
		t.Fatalf("buildExportM3U(remote) = (%d, %v)", expRemote, err)
	}
	parsedRemote, err := m3u.ParseString(remoteM3U)
	if err != nil || len(parsedRemote.Channels) != 1 {
		t.Fatalf("re-parse remote M3U failed: err=%v len=%d", err, len(parsedRemote.Channels))
	}
	if parsedRemote.Channels[0][model.KeyHTTPReferrer] != "https://player.other.example/embed" {
		t.Fatalf("non-Xtream explicit per-channel Referer = %q, want https://player.other.example/embed",
			parsedRemote.Channels[0][model.KeyHTTPReferrer])
	}

	// 8. Detached Xtream favorite (cfg == nil, KeyXtreamServer set) also enforces origin scoping on export.
	favSame := model.Channel{
		model.KeyName:         "Fav Same",
		model.KeyURL:          "https://portal.example:8443/live/alice/secret/901.ts",
		model.KeyXtreamServer: xtCfg.RemoteURL,
		model.KeyHTTPReferrer: portalReferer,
	}
	favCross := model.Channel{
		model.KeyName:         "Fav Cross",
		model.KeyURL:          "https://cdn.other.example/live/902.m3u8",
		model.KeyXtreamServer: xtCfg.RemoteURL,
		model.KeyHTTPReferrer: portalReferer,
	}
	favM3U, expFav, _, err := a.buildExportM3U(context.Background(), nil, []model.Channel{favSame, favCross}, nil, nil)
	if err != nil || expFav != 2 {
		t.Fatalf("buildExportM3U(favorites) = (%d, %v)", expFav, err)
	}
	parsedFav, err := m3u.ParseString(favM3U)
	if err != nil || len(parsedFav.Channels) != 2 {
		t.Fatalf("re-parse favorites M3U failed: err=%v len=%d", err, len(parsedFav.Channels))
	}
	if parsedFav.Channels[0][model.KeyHTTPReferrer] != portalReferer {
		t.Fatalf("same-origin Xtream favorite Referer = %q, want %q", parsedFav.Channels[0][model.KeyHTTPReferrer], portalReferer)
	}
	assertHasNoReferer("cross-origin Xtream favorite", parsedFav.Channels[1])

	// 9. Xtream config with empty/malformed RemoteURL fails closed and never exports portal Referer.
	malformedXt := &model.Config{
		ID:        "xt-malformed",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "://bad-portal",
		Headers: map[string]string{
			"Referer": portalReferer,
		},
	}
	malformedCh := model.Channel{
		model.KeyName: "Malformed Portal Stream",
		model.KeyURL:  "https://portal.example:8443/live/1.ts",
	}
	malM3U, expMal, _, err := a.buildExportM3U(context.Background(), malformedXt, []model.Channel{malformedCh}, nil, nil)
	if err != nil || expMal != 1 {
		t.Fatalf("buildExportM3U(malformed) = (%d, %v)", expMal, err)
	}
	parsedMal, err := m3u.ParseString(malM3U)
	if err != nil || len(parsedMal.Channels) != 1 {
		t.Fatalf("re-parse malformed M3U failed: err=%v len=%d", err, len(parsedMal.Channels))
	}
	assertHasNoReferer("malformed Xtream portal stream", parsedMal.Channels[0])
}

func TestStalkerCrossOriginReplacementStripsPortalCredentials(t *testing.T) {
	const hlsManifest = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n"

	var portalSrv *httptest.Server
	portalSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/server/load.php":
			switch r.URL.Query().Get("action") {
			case "handshake":
				_, _ = io.WriteString(w, `{"js":{"token":"tok-cred-1"}}`)
			case "create_link":
				_, _ = io.WriteString(w, `{"js":{"cmd":"ffrt `+portalSrv.URL+`/resolved/live.m3u8"}}`)
			default:
				http.NotFound(w, r)
			}
		default:
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, hlsManifest)
		}
	}))
	t.Cleanup(portalSrv.Close)

	var directMu sync.Mutex
	var lastDirectHeaders http.Header
	var directHits atomic.Int32
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directMu.Lock()
		lastDirectHeaders = r.Header.Clone()
		directMu.Unlock()
		directHits.Add(1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, hlsManifest)
	}))
	t.Cleanup(directSrv.Close)

	portalRef := portalSrv.URL + "/portal/ui"
	replacementURL := directSrv.URL + "/replacement.m3u8"
	sameOriginReplacementURL := portalSrv.URL + "/direct/live.m3u8"

	st, err := store.Open(filepath.Join(t.TempDir(), "stalker-cred.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := newApp()
	t.Cleanup(a.shutdown)
	a.store = st
	a.favorites = nil
	a.rebuildFavoriteIndex()
	a.httpClient = portalSrv.Client()
	a.relaySrv = player.NewRelayServer(false)

	var openCount atomic.Int32
	var openedLocalURL string
	a.testOpenVideoURL = func(localURL string) (*ui.VideoPlayer, error) {
		openedLocalURL = localURL
		openCount.Add(1)
		return ui.NewVideoPlayer(&zeroDurationVODDecoder{})
	}
	a.disableVideoOpen = false
	a.enableAutoProbes = false

	var dispatchMu sync.Mutex
	var dispatched []func()
	dispatchDone := make(chan struct{}, 8)
	runPlaybackAndFetch := func(cfgID string, ch model.Channel) {
		t.Helper()
		a.enableAutoProbes = true
		a.dispatchFn = func(fn func()) {
			dispatchMu.Lock()
			dispatched = append(dispatched, fn)
			dispatchMu.Unlock()
			select {
			case dispatchDone <- struct{}{}:
			default:
			}
		}
		defer func() {
			a.dispatchFn = nil
			a.enableAutoProbes = false
		}()
		openedLocalURL = ""
		a.player.channel = ch.Clone()
		a.player.configID = cfgID
		a.player.activeRoute = 0
		a.player.playing = true
		a.player.nativeFallbackToRelay = true
		beforeOpen := openCount.Load()
		if msg := a.preparePlayerPlaybackAttempt(false, false, playerStartPoint{}, false); msg != "" {
			t.Fatalf("preparePlayerPlaybackAttempt failed: %s", msg)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			for {
				dispatchMu.Lock()
				if len(dispatched) == 0 {
					dispatchMu.Unlock()
					break
				}
				fn := dispatched[0]
				dispatched = dispatched[1:]
				dispatchMu.Unlock()
				fn()
			}
			if !a.player.loading && openCount.Load() > beforeOpen {
				break
			}
			select {
			case <-dispatchDone:
			case <-time.After(10 * time.Millisecond):
			}
		}
		if openedLocalURL == "" {
			t.Fatalf("timed out waiting for playback (loading=%v loadErr=%q)", a.player.loading, a.player.loadErr)
		}
		resp, err := http.Get(openedLocalURL)
		if err != nil {
			t.Fatalf("GET relay local URL %q: %v", openedLocalURL, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET relay local URL %q status = %d, want 200", openedLocalURL, resp.StatusCode)
		}
		a.stopPlayerPlaybackHandles(true)
	}

	stalkerCfg := &model.Config{
		ID:        "stk-cred-cfg",
		Title:     "Stalker Portal With Creds",
		Type:      model.ConfigTypeStalker,
		RemoteURL: portalSrv.URL + "/c",
		Password:  "00:1A:79:11:22:33",
		Headers: map[string]string{
			"Authorization": "Bearer stalker-portal-secret",
			"Cookie":        "sid=stalker-portal-cookie",
			"Referer":       portalRef,
			"X-API-Key":     "stalker-portal-key",
			"User-Agent":    "MAG250-Portal",
			"Accept":        "video/mp2t",
		},
		MetaData: map[string]string{
			"endpoint": portalSrv.URL + "/server/load.php",
		},
	}
	stalkerCh := model.Channel{
		model.KeyName:          "Stalker Cred Live",
		model.KeyURL:           portalSrv.URL + "/ch/1",
		model.KeyGroupTitle:    "News",
		model.KeyStalkerCmd:    "ffrt " + portalSrv.URL + "/ch/1",
		model.KeyStalkerPortal: stalkerCfg.RemoteURL,
		model.KeyStalkerMAC:    stalkerCfg.Password,
		model.KeyStalkerEndpt:  portalSrv.URL + "/server/load.php",
	}
	stalkerCh.EnsureKey()
	stalkerCfg.Channels = []model.Channel{stalkerCh.Clone()}
	stalkerCfg.NormalizeDefaults()
	if err := st.SaveConfig(stalkerCfg); err != nil {
		t.Fatalf("SaveConfig(stalkerCfg): %v", err)
	}
	loadedStalker, err := st.GetConfig(stalkerCfg.ID)
	if err != nil {
		t.Fatalf("GetConfig(stalkerCfg): %v", err)
	}
	loadedStalker.NormalizeDefaults()

	// Build a merged config carrying a materialized Stalker route (for sync + async tests).
	mergedRoute1 := source.SnapshotChannelWithSource(stalkerCh.Clone(), loadedStalker)
	mergedRoute1[model.KeyName] = "Merged Stalker Sync"
	mergedRoute1[model.KeyMergeSourceID] = loadedStalker.ID
	mergedRoute2 := source.SnapshotChannelWithSource(stalkerCh.Clone(), loadedStalker)
	mergedRoute2[model.KeyName] = "Merged Stalker Async"
	mergedRoute2[model.KeyMergeSourceID] = loadedStalker.ID
	mergeCfg := &model.Config{
		ID:       "merge-stk-cred",
		Title:    "Merged Sources",
		Type:     model.ConfigTypeMerge,
		Channels: []model.Channel{mergedRoute1, mergedRoute2},
	}
	mergeCfg.NormalizeDefaults()
	if err := st.SaveConfig(mergeCfg); err != nil {
		t.Fatalf("SaveConfig(mergeCfg): %v", err)
	}
	loadedMerge, err := st.GetConfig(mergeCfg.ID)
	if err != nil {
		t.Fatalf("GetConfig(mergeCfg): %v", err)
	}
	loadedMerge.NormalizeDefaults()
	a.setConfigs([]*model.Config{loadedStalker, loadedMerge})

	// 1. Materialized Stalker favorite edited to a cross-origin URL strips old portal
	// Authorization, Cookie, X-API-Key, and Referer while keeping safe Accept/User-Agent,
	// and real playback to the cross-origin replacement URL receives zero portal credentials.
	if err := a.toggleFavoriteFromConfig(loadedStalker, loadedStalker.Channels[0]); err != nil {
		t.Fatalf("toggleFavoriteFromConfig: %v", err)
	}
	if len(a.favorites) != 1 {
		t.Fatalf("expected 1 favorite, got %d", len(a.favorites))
	}
	origFav := a.favorites[0].Channel
	origFavHdrs := source.ParseCustomHeaders(origFav[model.KeyHTTPHeader])
	if origFavHdrs["Authorization"] != "Bearer stalker-portal-secret" ||
		origFavHdrs["Cookie"] != "sid=stalker-portal-cookie" ||
		origFav[model.KeyHTTPReferrer] != portalRef {
		t.Fatalf("expected materialized Stalker favorite to carry portal headers before edit, got hdrs=%v ref=%q",
			origFavHdrs, origFav[model.KeyHTTPReferrer])
	}

	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChURL = replacementURL
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("replace Stalker favorite URL failed: %s", a.editChError)
	}
	replacedFav := a.favorites[0].Channel
	if replacedFav[model.KeyStalkerCmd] != "" || replacedFav[model.KeyStalkerPortal] != "" {
		t.Fatalf("expected Stalker metadata cleared, got %+v", replacedFav)
	}
	if replacedFav[model.KeyHTTPReferrer] != "" {
		t.Fatalf("cross-origin replacement retained old portal Referer: %q", replacedFav[model.KeyHTTPReferrer])
	}
	replacedHdrs := source.ParseCustomHeaders(replacedFav[model.KeyHTTPHeader])
	if replacedHdrs["Authorization"] != "" || replacedHdrs["Cookie"] != "" || replacedHdrs["X-API-Key"] != "" {
		t.Fatalf("cross-origin replacement retained old portal credentials: %v", replacedHdrs)
	}
	if replacedHdrs["Accept"] != "video/mp2t" || replacedFav[model.KeyHTTPUserAgent] != "MAG250-Portal" {
		t.Fatalf("cross-origin replacement dropped safe headers: hdrs=%v ua=%q", replacedHdrs, replacedFav[model.KeyHTTPUserAgent])
	}

	directHits.Store(0)
	runPlaybackAndFetch("", replacedFav)
	if directHits.Load() < 1 {
		t.Fatalf("expected playback to hit replacement server, got %d hits", directHits.Load())
	}
	directMu.Lock()
	gotReqHdrs := lastDirectHeaders.Clone()
	directMu.Unlock()
	if got := gotReqHdrs.Get("Authorization"); got != "" {
		t.Fatalf("cross-origin replacement received old portal Authorization: %q", got)
	}
	if got := gotReqHdrs.Get("Cookie"); got != "" {
		t.Fatalf("cross-origin replacement received old portal Cookie: %q", got)
	}
	if got := gotReqHdrs.Get("Referer"); got != "" {
		t.Fatalf("cross-origin replacement received old portal Referer: %q", got)
	}
	if got := gotReqHdrs.Get("X-API-Key"); got != "" {
		t.Fatalf("cross-origin replacement received old portal X-API-Key: %q", got)
	}
	if got := gotReqHdrs.Get("Accept"); got != "video/mp2t" {
		t.Fatalf("cross-origin replacement Accept = %q, want video/mp2t", got)
	}
	if got := gotReqHdrs.Get("User-Agent"); got != "MAG250-Portal" {
		t.Fatalf("cross-origin replacement User-Agent = %q, want MAG250-Portal", got)
	}

	// 2. Explicit headers entered in the edit modal for a cross-origin replacement URL
	// are preserved while untouched old portal credentials left in the textarea are stripped.
	explicitFav := source.SnapshotChannelWithSource(stalkerCh.Clone(), loadedStalker)
	explicitFav[model.KeyName] = "Stalker Explicit Override"
	explicitFav.EnsureKey()
	a.favorites = append(a.favorites, model.Favorite{Key: explicitFav.Key(), Channel: explicitFav})
	a.rebuildFavoriteIndex()
	a.store = nil // in-memory favorite edit check for explicit headers & same-origin

	a.openEditChannelModal("", explicitFav, true)
	a.editChURL = directSrv.URL + "/explicit.m3u8"
	a.editChReferer = directSrv.URL + "/embed"
	a.editChHeaders = "Authorization: Bearer new-cdn-token\nCookie: sid=stalker-portal-cookie\nAccept: video/mp2t"
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("explicit-header cross-origin edit failed: %s", a.editChError)
	}
	gotExplicit := a.favorites[len(a.favorites)-1].Channel
	expHdrs := source.ParseCustomHeaders(gotExplicit[model.KeyHTTPHeader])
	if expHdrs["Authorization"] != "Bearer new-cdn-token" || gotExplicit[model.KeyHTTPReferrer] != directSrv.URL+"/embed" {
		t.Fatalf("explicit new headers were lost: hdrs=%v ref=%q", expHdrs, gotExplicit[model.KeyHTTPReferrer])
	}
	if expHdrs["Cookie"] != "" {
		t.Fatalf("untouched old portal Cookie survived explicit header edit: %v", expHdrs)
	}

	// 3. Same-origin replacement URL clears Stalker metadata but retains portal headers.
	sameFav := source.SnapshotChannelWithSource(stalkerCh.Clone(), loadedStalker)
	sameFav[model.KeyName] = "Stalker Same Origin"
	sameFav.EnsureKey()
	a.favorites = append(a.favorites, model.Favorite{Key: sameFav.Key(), Channel: sameFav})
	a.rebuildFavoriteIndex()

	a.openEditChannelModal("", sameFav, true)
	a.editChURL = sameOriginReplacementURL
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("same-origin replacement edit failed: %s", a.editChError)
	}
	gotSame := a.favorites[len(a.favorites)-1].Channel
	sameHdrs := source.ParseCustomHeaders(gotSame[model.KeyHTTPHeader])
	if gotSame[model.KeyStalkerCmd] != "" {
		t.Fatalf("same-origin URL override should still clear Stalker command: %+v", gotSame)
	}
	if sameHdrs["Authorization"] != "Bearer stalker-portal-secret" ||
		sameHdrs["Cookie"] != "sid=stalker-portal-cookie" ||
		gotSame[model.KeyHTTPReferrer] != portalRef {
		t.Fatalf("same-origin URL replacement dropped portal headers: hdrs=%v ref=%q", sameHdrs, gotSame[model.KeyHTTPReferrer])
	}

	// 4. Merged Stalker route edited via sync saveEditedChannel AND async runChannelEditWrite.
	a.store = st
	a.openEditChannelModal(loadedMerge.ID, loadedMerge.Channels[0], false)
	a.editChURL = replacementURL
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("sync merged Stalker edit failed: %s", a.editChError)
	}
	gotMergedSync := loadedMerge.Channels[0]
	if gotMergedSync[model.KeyStalkerCmd] != "" || gotMergedSync[model.KeyHTTPReferrer] != "" {
		t.Fatalf("sync merged cross-origin replacement kept Stalker metadata or Referer: %+v", gotMergedSync)
	}
	if hdrs := source.ParseCustomHeaders(gotMergedSync[model.KeyHTTPHeader]); hdrs["Authorization"] != "" || hdrs["Cookie"] != "" || hdrs["X-API-Key"] != "" || hdrs["Accept"] != "video/mp2t" {
		t.Fatalf("sync merged cross-origin replacement headers = %v, want only safe Accept", hdrs)
	}

	chAsync := loadedMerge.Channels[1]
	nextMerged, _, err := runChannelEditWrite(st, channelEditSnapshot{
		cfgID:             loadedMerge.ID,
		entryID:           chAsync.EntryID(),
		origName:          chAsync.Name(),
		origGroup:         chAsync.Group(),
		origStalkerPortal: loadedStalker.RemoteURL,
		origSnap:          chAsync.Clone(),
		newUA:             chAsync[model.KeyHTTPUserAgent],
		newReferer:        chAsync[model.KeyHTTPReferrer],
		newHeaders:        chAsync[model.KeyHTTPHeader],
	}, channelEditForm{
		name:   chAsync.Name(),
		rawURL: replacementURL,
		group:  chAsync.Group(),
	})
	if err != nil {
		t.Fatalf("runChannelEditWrite(merged Stalker cross-origin): %v", err)
	}
	gotMergedAsync := nextMerged.Channels[1]
	if gotMergedAsync[model.KeyStalkerCmd] != "" || gotMergedAsync[model.KeyHTTPReferrer] != "" {
		t.Fatalf("async merged cross-origin replacement kept Stalker metadata or Referer: %+v", gotMergedAsync)
	}
	if hdrs := source.ParseCustomHeaders(gotMergedAsync[model.KeyHTTPHeader]); hdrs["Authorization"] != "" || hdrs["Cookie"] != "" || hdrs["X-API-Key"] != "" || hdrs["Accept"] != "video/mp2t" {
		t.Fatalf("async merged cross-origin replacement headers = %v, want only safe Accept", hdrs)
	}

	// 5. Channel edited directly inside a Stalker config must not receive cfg.Headers
	// portal credentials during playback/probing when its replacement URL is cross-origin.
	a.openEditChannelModal(loadedStalker.ID, loadedStalker.Channels[0], false)
	a.editChURL = replacementURL
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("edit channel inside Stalker config failed: %s", a.editChError)
	}
	gotStalkerDirect := loadedStalker.Channels[0]
	ua, ref, hdrs := a.resolveChannelHeaders(loadedStalker, gotStalkerDirect)
	if ref != "" || hdrs["Authorization"] != "" || hdrs["Cookie"] != "" || hdrs["X-API-Key"] != "" {
		t.Fatalf("Stalker config leaked portal credentials to cross-origin direct channel: ref=%q hdrs=%v", ref, hdrs)
	}
	if ua != "MAG250-Portal" || hdrs["Accept"] != "video/mp2t" {
		t.Fatalf("Stalker config dropped safe headers for cross-origin direct channel: ua=%q hdrs=%v", ua, hdrs)
	}
}

func TestExportM3UXtreamFusionRefererOriginScoping(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)

	const portalReferer = "https://portal.example:8443/portal/watch"

	xtCfg := &model.Config{
		ID:        "xt-fusion-export-scope",
		Title:     "Xtream Fusion Portal",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "https://portal.example:8443/player_api.php",
		Username:  "alice",
		Password:  "secret",
		Headers: map[string]string{
			"Referer":       portalReferer,
			"Authorization": "Bearer portal-secret",
			"Cookie":        "sid=portal-cookie",
			"Accept":        "video/mp2t",
		},
		Channels: []model.Channel{
			{
				// Portal-origin primary URL paired with cross-origin fusion-video:
				// playback prefers fusion-video, so export must NOT retain portal Referer.
				model.KeyName:        "Portal Primary Cross Fusion Video",
				model.KeyURL:         "https://portal.example:8443/live/alice/secret/101.ts",
				model.KeyIsFusion:    "1",
				model.KeyFusionVideo: "https://cdn.other.example/live/101-video.m3u8",
				model.KeyGroupTitle:  "Fusion",
			},
			{
				// Implicit split-fusion (fusion-video + fusion-audio without is-fusion=1):
				// cross-origin fusion-video must strip portal Referer.
				model.KeyName:        "Split Fusion Cross Video",
				model.KeyURL:         "https://portal.example:8443/live/alice/secret/102.ts",
				model.KeyFusionVideo: "https://cdn.other.example/live/102-video.m3u8",
				model.KeyFusionAudio: "https://portal.example:8443/live/alice/secret/102-audio.aac",
				model.KeyGroupTitle:  "Fusion",
			},
			{
				// Portal-origin primary + portal-origin fusion-video + cross-origin fusion-audio:
				// cross-origin fusion-audio must also strip portal Referer.
				model.KeyName:        "Fusion Cross Audio",
				model.KeyURL:         "https://portal.example:8443/live/alice/secret/103.ts",
				model.KeyIsFusion:    "1",
				model.KeyFusionVideo: "https://portal.example:8443/live/alice/secret/103-video.ts",
				model.KeyFusionAudio: "https://cdn.other.example/live/103-audio.aac",
				model.KeyGroupTitle:  "Fusion",
			},
			{
				// Every Fusion target on the portal origin -> retain portal Referer.
				model.KeyName:        "Fusion All Portal Origin",
				model.KeyURL:         "https://portal.example:8443/live/alice/secret/104.ts",
				model.KeyIsFusion:    "1",
				model.KeyFusionVideo: "https://portal.example:8443/live/alice/secret/104-video.ts",
				model.KeyFusionAudio: "https://portal.example:8443/live/alice/secret/104-audio.ts",
				model.KeyGroupTitle:  "Fusion",
			},
		},
	}
	a.setConfigs([]*model.Config{xtCfg})

	content, exported, skipped, err := a.buildExportM3U(context.Background(), xtCfg, xtCfg.Channels, nil, nil)
	if err != nil {
		t.Fatalf("buildExportM3U failed: %v", err)
	}
	if exported != 4 || skipped != 0 {
		t.Fatalf("buildExportM3U counts = (%d, %d), want (4, 0)", exported, skipped)
	}
	parsed, err := m3u.ParseString(content)
	if err != nil {
		t.Fatalf("m3u.ParseString: %v", err)
	}
	if len(parsed.Channels) != 4 {
		t.Fatalf("re-imported channels = %d, want 4", len(parsed.Channels))
	}

	assertNoPortalReferer := func(label string, ch model.Channel) {
		t.Helper()
		if got := strings.TrimSpace(ch[model.KeyHTTPReferrer]); got != "" {
			t.Fatalf("%s leaked http-referrer after export+reimport: %q", label, got)
		}
		for k, v := range source.ParseCustomHeaders(ch[model.KeyHTTPHeader]) {
			if strings.EqualFold(strings.TrimSpace(k), "Referer") {
				t.Fatalf("%s leaked Referer in http-header: %q=%q", label, k, v)
			}
		}
		target := strings.TrimSpace(ch[model.KeyFusionVideo])
		if target == "" {
			target = ch.URL()
		}
		_, ref, hdrs := a.resolveChannelHeadersForTarget(nil, ch, target)
		if ref != "" {
			t.Fatalf("%s resolved Referer after reimport: %q", label, ref)
		}
		for k, v := range hdrs {
			if strings.EqualFold(strings.TrimSpace(k), "Referer") {
				t.Fatalf("%s resolved Referer header after reimport: %q=%q", label, k, v)
			}
		}
		if hdrs["Accept"] != "video/mp2t" {
			t.Fatalf("%s lost safe Accept header: %v", label, hdrs)
		}
	}

	assertNoPortalReferer("portal-primary + cross-origin fusion-video", parsed.Channels[0])
	if parsed.Channels[0][model.KeyFusionVideo] != "https://cdn.other.example/live/101-video.m3u8" {
		t.Fatalf("fusion-video did not round-trip: %q", parsed.Channels[0][model.KeyFusionVideo])
	}
	assertNoPortalReferer("split-fusion cross-origin video", parsed.Channels[1])
	assertNoPortalReferer("fusion cross-origin audio", parsed.Channels[2])

	if got := parsed.Channels[3][model.KeyHTTPReferrer]; got != portalReferer {
		t.Fatalf("all-portal-origin fusion Referer = %q, want %q", got, portalReferer)
	}

	// Detached Xtream favorite with portal primary URL + cross-origin fusion-video.
	detachedFav := model.Channel{
		model.KeyName:         "Detached Fusion Cross Video",
		model.KeyURL:          "https://portal.example:8443/live/alice/secret/201.ts",
		model.KeyIsFusion:     "1",
		model.KeyFusionVideo:  "https://cdn.other.example/live/201-video.m3u8",
		model.KeyXtreamServer: xtCfg.RemoteURL,
		model.KeyHTTPReferrer: portalReferer,
		model.KeyHTTPHeader:   "Accept: video/mp2t",
	}
	favContent, favExp, _, err := a.buildExportM3U(context.Background(), nil, []model.Channel{detachedFav}, nil, nil)
	if err != nil || favExp != 1 {
		t.Fatalf("buildExportM3U(detached fusion fav) = (%d, %v)", favExp, err)
	}
	parsedFav, err := m3u.ParseString(favContent)
	if err != nil || len(parsedFav.Channels) != 1 {
		t.Fatalf("re-parse detached fusion fav M3U failed: err=%v len=%d", err, len(parsedFav.Channels))
	}
	assertNoPortalReferer("detached Xtream fusion cross-origin video", parsedFav.Channels[0])
}

func TestStalkerFusionEditPreservesMetadataOnRenameAndClearsOnURLChange(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "stalker-fusion-edit.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const portalURL = "http://portal.example.test/c"
	const portalMAC = "00:1A:79:AA:BB:CC"
	const portalEndpoint = "http://portal.example.test/server/load.php"
	const videoURL = "http://portal.example.test/ch/1"
	const audioURL = "https://audio.example.test/commentary.aac"
	const stalkerCmd = "ffrt http://portal.example.test/ch/1"

	makeStalkerFusion := func(name string, legacyVideoInURLOnly bool) model.Channel {
		ch := model.Channel{
			model.KeyName:             name,
			model.KeyURL:              videoURL,
			model.KeyGroupTitle:       "Sports",
			model.KeyFusionAudio:      audioURL,
			model.KeyStalkerCmd:       stalkerCmd,
			model.KeyStalkerPortal:    portalURL,
			model.KeyStalkerMAC:       portalMAC,
			model.KeyStalkerEndpt:     portalEndpoint,
			model.KeyStalkerMediaType: "itv",
			model.KeyHTTPReferrer:     "http://portal.example.test/ui",
			model.KeyHTTPHeader:       "Authorization: Bearer portal-secret\nAccept: video/mp2t",
		}
		if !legacyVideoInURLOnly {
			ch[model.KeyIsFusion] = "1"
			ch[model.KeyFusionVideo] = videoURL
		}
		return ch
	}

	cfg := &model.Config{
		ID:        "stk-fusion-cfg",
		Title:     "Stalker Fusion Channels",
		Type:      model.ConfigTypeStalker,
		RemoteURL: portalURL,
		Password:  portalMAC,
		Channels: []model.Channel{
			makeStalkerFusion("Sync Fusion", false),
			makeStalkerFusion("Legacy Fusion", true),
			makeStalkerFusion("Async Fusion", false),
		},
	}
	cfg.NormalizeDefaults()
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	loaded, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	loaded.NormalizeDefaults()

	a := newApp()
	t.Cleanup(a.shutdown)
	a.store = st
	a.setConfigs([]*model.Config{loaded})

	assertStalkerPreserved := func(label string, ch model.Channel) {
		t.Helper()
		if ch[model.KeyStalkerCmd] != stalkerCmd ||
			ch[model.KeyStalkerPortal] != portalURL ||
			ch[model.KeyStalkerMAC] != portalMAC ||
			ch[model.KeyStalkerEndpt] != portalEndpoint ||
			ch[model.KeyStalkerMediaType] != "itv" {
			t.Fatalf("%s cleared Stalker metadata unexpectedly: %+v", label, ch)
		}
	}
	assertStalkerClearedAndCredsStripped := func(label string, ch model.Channel, wantVideo string) {
		t.Helper()
		if ch.URL() != wantVideo || ch[model.KeyFusionVideo] != wantVideo {
			t.Fatalf("%s video URL = (url=%q fusion=%q), want %q", label, ch.URL(), ch[model.KeyFusionVideo], wantVideo)
		}
		for _, k := range []string{
			model.KeyStalkerCmd,
			model.KeyStalkerPortal,
			model.KeyStalkerMAC,
			model.KeyStalkerEndpt,
			model.KeyStalkerMediaType,
			model.KeyStalkerSeries,
		} {
			if ch[k] != "" {
				t.Fatalf("%s left stale %s=%q", label, k, ch[k])
			}
		}
		if ch[model.KeyHTTPReferrer] != "" {
			t.Fatalf("%s kept old portal Referer %q after cross-origin URL change", label, ch[model.KeyHTTPReferrer])
		}
		if hdrs := source.ParseCustomHeaders(ch[model.KeyHTTPHeader]); hdrs["Authorization"] != "" || hdrs["Accept"] != "video/mp2t" {
			t.Fatalf("%s headers = %v, want Authorization stripped and Accept preserved", label, hdrs)
		}
	}

	// 1. Existing Stalker Fusion favorite: rename (URLs untouched) -> preserve Stalker metadata.
	fav := makeStalkerFusion("Fav Stalker Fusion", false)
	fav.EnsureKey()
	a.favorites = []model.Favorite{{Key: fav.Key(), Channel: fav}}
	a.rebuildFavoriteIndex()
	a.store = nil

	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChName = "Fav Stalker Fusion Renamed"
	a.editChGroup = "HD Sports"
	a.editChAudioDelay = "120"
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("rename Stalker Fusion favorite failed: %s", a.editChError)
	}
	gotFavRenamed := a.favorites[0].Channel
	if gotFavRenamed.Name() != "Fav Stalker Fusion Renamed" || gotFavRenamed[model.KeyAudioDelay] != "120" {
		t.Fatalf("favorite rename fields mismatch: %+v", gotFavRenamed)
	}
	assertStalkerPreserved("favorite rename", gotFavRenamed)

	// Changing fusion-video URL on the Stalker Fusion favorite clears Stalker metadata & old creds.
	const replacementVideo = "https://cdn.other.example/new-video.m3u8"
	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChFusionVideo = replacementVideo
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("replace Stalker Fusion favorite video URL failed: %s", a.editChError)
	}
	assertStalkerClearedAndCredsStripped("favorite fusion-video replacement", a.favorites[0].Channel, replacementVideo)

	// 2. Sync config channel edits (canonical Fusion + legacy audio-only Fusion).
	a.store = st
	a.openEditChannelModal(loaded.ID, loaded.Channels[0], false)
	a.editChName = "Sync Fusion Renamed"
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("sync rename Stalker Fusion channel failed: %s", a.editChError)
	}
	assertStalkerPreserved("sync canonical fusion rename", loaded.Channels[0])

	a.openEditChannelModal(loaded.ID, loaded.Channels[1], false)
	a.editChName = "Legacy Fusion Renamed"
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("sync rename legacy Stalker Fusion channel failed: %s", a.editChError)
	}
	assertStalkerPreserved("sync legacy fusion rename", loaded.Channels[1])

	a.openEditChannelModal(loaded.ID, loaded.Channels[0], false)
	a.editChFusionVideo = replacementVideo
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("sync replace Stalker Fusion video URL failed: %s", a.editChError)
	}
	assertStalkerClearedAndCredsStripped("sync fusion-video replacement", loaded.Channels[0], replacementVideo)

	// 3. Async worker path (runChannelEditWrite): rename preserves, video URL change clears.
	ch2 := loaded.Channels[2]
	nextRename, _, err := runChannelEditWrite(st, channelEditSnapshot{
		cfgID:       loaded.ID,
		entryID:     ch2.EntryID(),
		origName:    ch2.Name(),
		origGroup:   ch2.Group(),
		origSnap:    ch2.Clone(),
		newReferer:  ch2[model.KeyHTTPReferrer],
		newHeaders:  ch2[model.KeyHTTPHeader],
		isFusion:    true,
		fusionVideo: ch2[model.KeyFusionVideo],
		fusionAudio: ch2[model.KeyFusionAudio],
	}, channelEditForm{
		name:   "Async Fusion Renamed",
		rawURL: ch2[model.KeyFusionVideo],
		group:  ch2.Group(),
	})
	if err != nil {
		t.Fatalf("runChannelEditWrite(fusion rename): %v", err)
	}
	assertStalkerPreserved("async fusion rename", nextRename.Channels[2])

	ch2After := nextRename.Channels[2]
	nextReplace, _, err := runChannelEditWrite(st, channelEditSnapshot{
		cfgID:       loaded.ID,
		entryID:     ch2After.EntryID(),
		origName:    ch2After.Name(),
		origGroup:   ch2After.Group(),
		origSnap:    ch2After.Clone(),
		newReferer:  ch2After[model.KeyHTTPReferrer],
		newHeaders:  ch2After[model.KeyHTTPHeader],
		isFusion:    true,
		fusionVideo: replacementVideo,
		fusionAudio: ch2After[model.KeyFusionAudio],
	}, channelEditForm{
		name:   ch2After.Name(),
		rawURL: replacementVideo,
		group:  ch2After.Group(),
	})
	if err != nil {
		t.Fatalf("runChannelEditWrite(fusion video replace): %v", err)
	}
	assertStalkerClearedAndCredsStripped("async fusion-video replacement", nextReplace.Channels[2], replacementVideo)
}

func TestStalkerFusionCrossOriginAudioScoping(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)
	a.store = nil

	const portalBase = "http://portal.example.test"
	const portalURL = portalBase + "/c"
	const portalEndpoint = portalBase + "/server/load.php"
	const portalMAC = "00:1A:79:11:22:33"
	const portalRef = portalBase + "/portal/ui"
	const origVideo = portalBase + "/ch/1"
	const sameOriginReplacementVideo = portalBase + "/direct/video.m3u8"
	const sameOriginAudio = portalBase + "/direct/audio.aac"
	const crossOriginAudio = "https://cdn.other.example/audio/commentary.aac"
	const crossOriginResolvedVideo = "https://cdn.other.example/live/video.m3u8"
	const stalkerCmd = "ffrt " + origVideo

	stalkerCfg := &model.Config{
		ID:        "stk-fusion-audio-cfg",
		Title:     "Stalker Portal",
		Type:      model.ConfigTypeStalker,
		RemoteURL: portalURL,
		Password:  portalMAC,
		Headers: map[string]string{
			"Authorization": "Bearer portal-secret",
			"Cookie":        "sid=portal-cookie",
			"Referer":       portalRef,
			"X-API-Key":     "portal-key",
			"User-Agent":    "MAG250-Portal",
			"Accept":        "video/mp2t",
		},
		MetaData: map[string]string{
			"endpoint": portalEndpoint,
		},
	}
	a.setConfigs([]*model.Config{stalkerCfg})

	baseStalkerFusion := func(name, audioURL string) model.Channel {
		ch := model.Channel{
			model.KeyName:          name,
			model.KeyURL:           origVideo,
			model.KeyGroupTitle:    "Sports",
			model.KeyIsFusion:      "1",
			model.KeyFusionVideo:   origVideo,
			model.KeyFusionAudio:   audioURL,
			model.KeyStalkerCmd:    stalkerCmd,
			model.KeyStalkerPortal: portalURL,
			model.KeyStalkerMAC:    portalMAC,
			model.KeyStalkerEndpt:  portalEndpoint,
		}
		mat := source.SnapshotChannelWithSource(ch, stalkerCfg)
		mat.EnsureKey()
		return mat
	}

	// 1. Replacing fusion-video with a same-origin URL while fusion-audio is cross-origin
	// clears Stalker metadata AND strips inherited portal credentials.
	favCrossAudio := baseStalkerFusion("Same Video Cross Audio", crossOriginAudio)
	a.favorites = []model.Favorite{{Key: favCrossAudio.Key(), Channel: favCrossAudio}}
	a.rebuildFavoriteIndex()

	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChFusionVideo = sameOriginReplacementVideo
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("same-origin video + cross-origin audio edit failed: %s", a.editChError)
	}
	gotCrossAudio := a.favorites[0].Channel
	if gotCrossAudio[model.KeyStalkerCmd] != "" || gotCrossAudio[model.KeyHTTPReferrer] != "" {
		t.Fatalf("same-origin video + cross-origin audio kept Stalker metadata or Referer: %+v", gotCrossAudio)
	}
	if hdrs := source.ParseCustomHeaders(gotCrossAudio[model.KeyHTTPHeader]); hdrs["Authorization"] != "" ||
		hdrs["Cookie"] != "" || hdrs["X-API-Key"] != "" || hdrs["Accept"] != "video/mp2t" {
		t.Fatalf("same-origin video + cross-origin audio headers = %v, want only safe Accept", hdrs)
	}

	// 2. Replacing fusion-video with a same-origin URL when fusion-audio is also same-origin
	// clears Stalker metadata while retaining portal credentials.
	favSameAudio := baseStalkerFusion("Same Video Same Audio", sameOriginAudio)
	a.favorites = []model.Favorite{{Key: favSameAudio.Key(), Channel: favSameAudio}}
	a.rebuildFavoriteIndex()

	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChFusionVideo = sameOriginReplacementVideo
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("same-origin video + same-origin audio edit failed: %s", a.editChError)
	}
	gotSameAudio := a.favorites[0].Channel
	if gotSameAudio[model.KeyStalkerCmd] != "" {
		t.Fatalf("expected Stalker cmd cleared on URL replacement: %+v", gotSameAudio)
	}
	if hdrs := source.ParseCustomHeaders(gotSameAudio[model.KeyHTTPHeader]); hdrs["Authorization"] != "Bearer portal-secret" ||
		hdrs["Cookie"] != "sid=portal-cookie" || gotSameAudio[model.KeyHTTPReferrer] != portalRef {
		t.Fatalf("all-same-origin fusion replacement lost portal credentials: hdrs=%v ref=%q", hdrs, gotSameAudio[model.KeyHTTPReferrer])
	}

	// 3. Audio-only edit on an existing Stalker Fusion favorite (video URL untouched):
	// stalker-cmd stays intact, AND companion audio header scoping strips Stalker portal
	// credentials/Referer whenever fusion-audio is cross-origin to the Stalker portal —
	// even when create_link resolves video to the same cross-origin CDN as fusion-audio!
	favAudioOnly := baseStalkerFusion("Audio Only Edit", sameOriginAudio)
	a.favorites = []model.Favorite{{Key: favAudioOnly.Key(), Channel: favAudioOnly}}
	a.rebuildFavoriteIndex()

	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChFusionAudio = crossOriginAudio
	a.saveEditedChannel()
	if a.editChError != "" {
		t.Fatalf("audio-only Stalker Fusion edit failed: %s", a.editChError)
	}
	gotAudioOnly := a.favorites[0].Channel
	if gotAudioOnly[model.KeyStalkerCmd] != stalkerCmd || gotAudioOnly[model.KeyStalkerPortal] != portalURL {
		t.Fatalf("audio-only edit must preserve stalker-cmd and portal metadata: %+v", gotAudioOnly)
	}
	if gotAudioOnly[model.KeyFusionAudio] != crossOriginAudio {
		t.Fatalf("audio-only edit did not save new fusion-audio: %q", gotAudioOnly[model.KeyFusionAudio])
	}

	_, rawRef, rawHdrs := a.resolveChannelHeaders(nil, gotAudioOnly)
	if rawRef != portalRef || rawHdrs["Authorization"] != "Bearer portal-secret" {
		t.Fatalf("expected portal headers available for create_link, got ref=%q hdrs=%v", rawRef, rawHdrs)
	}

	// 3a. Resolved video is on the SAME third-party CDN as fusion-audio (cross-origin to Stalker portal).
	aOptsSameCDN := a.companionAudioStreamOptions(
		player.StreamOptions{URL: crossOriginResolvedVideo},
		nil, nil, gotAudioOnly, crossOriginAudio, false, 0, false, rawRef, rawHdrs,
	)
	if aOptsSameCDN.Referer != "" || aOptsSameCDN.Headers["Authorization"] != "" ||
		aOptsSameCDN.Headers["Cookie"] != "" || aOptsSameCDN.Headers["X-API-Key"] != "" {
		t.Fatalf("cross-origin fusion-audio leaked Stalker portal credentials when video resolved to same CDN: ref=%q hdrs=%v",
			aOptsSameCDN.Referer, aOptsSameCDN.Headers)
	}
	if aOptsSameCDN.Headers["Accept"] != "video/mp2t" {
		t.Fatalf("cross-origin fusion-audio dropped safe Accept header: %v", aOptsSameCDN.Headers)
	}

	// 3b. Resolved video is on the Stalker portal origin, fusion-audio is cross-origin.
	aOptsPortalVid := a.companionAudioStreamOptions(
		player.StreamOptions{URL: portalBase + "/resolved/live.m3u8"},
		nil, nil, gotAudioOnly, crossOriginAudio, false, 0, false, rawRef, rawHdrs,
	)
	if aOptsPortalVid.Referer != "" || aOptsPortalVid.Headers["Authorization"] != "" ||
		aOptsPortalVid.Headers["Cookie"] != "" || aOptsPortalVid.Headers["X-API-Key"] != "" {
		t.Fatalf("cross-origin fusion-audio leaked Stalker portal credentials with portal video: ref=%q hdrs=%v",
			aOptsPortalVid.Referer, aOptsPortalVid.Headers)
	}

	// 3c. Both resolved video and fusion-audio stay on the Stalker portal origin -> keep portal credentials.
	aOptsBothPortal := a.companionAudioStreamOptions(
		player.StreamOptions{URL: portalBase + "/resolved/live.m3u8"},
		nil, nil, gotAudioOnly, sameOriginAudio, false, 0, false, rawRef, rawHdrs,
	)
	if aOptsBothPortal.Referer != portalRef || aOptsBothPortal.Headers["Authorization"] != "Bearer portal-secret" ||
		aOptsBothPortal.Headers["Cookie"] != "sid=portal-cookie" {
		t.Fatalf("same-origin portal fusion-audio lost portal credentials: ref=%q hdrs=%v",
			aOptsBothPortal.Referer, aOptsBothPortal.Headers)
	}

	// 4. Direct (no stalker-cmd) Fusion channel inside a Stalker config with same-origin video
	// and cross-origin fusion-audio never forwards cfg.Headers portal credentials to fusion-audio.
	directFusionInStalkerCfg := model.Channel{
		model.KeyName:        "Direct Fusion In Stalker Config",
		model.KeyURL:         sameOriginReplacementVideo,
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: sameOriginReplacementVideo,
		model.KeyFusionAudio: crossOriginAudio,
	}
	_, audTargetRef, audTargetHdrs := a.resolveChannelHeadersForTarget(stalkerCfg, directFusionInStalkerCfg, crossOriginAudio)
	if audTargetRef != "" || audTargetHdrs["Authorization"] != "" || audTargetHdrs["Cookie"] != "" || audTargetHdrs["X-API-Key"] != "" {
		t.Fatalf("resolveChannelHeadersForTarget leaked Stalker config credentials to cross-origin fusion-audio: ref=%q hdrs=%v",
			audTargetRef, audTargetHdrs)
	}
	_, vidRef, vidHdrs := a.resolveChannelHeadersForTarget(stalkerCfg, directFusionInStalkerCfg, sameOriginReplacementVideo)
	aOptsDirect := a.companionAudioStreamOptions(
		player.StreamOptions{URL: sameOriginReplacementVideo},
		nil, stalkerCfg, directFusionInStalkerCfg, crossOriginAudio, false, 0, false, vidRef, vidHdrs,
	)
	if aOptsDirect.Referer != "" || aOptsDirect.Headers["Authorization"] != "" ||
		aOptsDirect.Headers["Cookie"] != "" || aOptsDirect.Headers["X-API-Key"] != "" {
		t.Fatalf("companionAudioStreamOptions leaked Stalker config credentials to cross-origin fusion-audio: ref=%q hdrs=%v",
			aOptsDirect.Referer, aOptsDirect.Headers)
	}
}
