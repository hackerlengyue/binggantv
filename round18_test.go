package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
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

	"github.com/egoist/mygo/ui"
	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/scan"
	"kankan/internal/store"
)

func TestRound18RecentlyPlayedDoesNotPairNewStalkerTokenWithOldPortal(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	cfg := &model.Config{
		ID:        "cfg-stalker-rec",
		Title:     "Stalker Live",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://new-portal.example/c/",
		Password:  "00:1A:79:BB:BB:BB",
		MetaData: map[string]string{
			"endpoint": "http://new-portal.example/portal.php",
			"token":    "new-secret-token",
		},
	}
	_ = a.saveAndActivateConfig(cfg, true)

	// Recently Played snapshot captured before the user edited the Stalker config to new-portal.
	oldSnap := model.Channel{
		model.KeyName:          "News",
		model.KeyStalkerCmd:    "ffmpeg channel/1",
		model.KeyStalkerPortal: "http://old-portal.example/c/",
		model.KeyStalkerMAC:    "00:1A:79:AA:AA:AA",
		model.KeyStalkerEndpt:  "http://old-portal.example/portal.php",
	}
	cmd, portal, mac, endpoint, token := a.stalkerParamsForChannel(cfg, oldSnap)
	if cmd != "ffmpeg channel/1" || portal != "http://old-portal.example/c/" || mac != "00:1A:79:AA:AA:AA" {
		t.Fatalf("unexpected stalker params: cmd=%q portal=%q mac=%q", cmd, portal, mac)
	}
	if token != "" {
		t.Fatalf("must NEVER pair new config token %q with old portal %q (endpoint=%q)", token, portal, endpoint)
	}
}

func TestRound18StandalonePlaybackDoesNotInheritSelectedSubscription(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	a.disableVideoOpen = true

	if _, err := st.SaveUserProxy(model.UserProxy{
		ID: "px-sub", Name: "SubProxy", Type: "HTTP", Host: "127.0.0.1", Port: "9999",
	}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	a.reloadFromStore()

	remoteCfg := &model.Config{
		ID:      "cfg-remote-selected",
		Title:   "Selected Remote",
		Type:    model.ConfigTypeRemote,
		ProxyID: "px-sub",
		Headers: map[string]string{"Authorization": "Bearer secret-sub-token"},
	}
	if err := a.saveAndActivateConfig(remoteCfg, true); err != nil {
		t.Fatalf("save remoteCfg: %v", err)
	}

	// 1. Deep-link standalone playback must NOT inherit active remote subscription's configID, proxy, or auth headers.
	a.handleDeepLink("aptv://play?url=http%3A%2F%2Fpublic.example%2Flive.m3u8&name=DeepLink")
	if a.player.configID != "" {
		t.Fatalf("deep-link playback inherited active subscription configID=%q", a.player.configID)
	}
	if px, err := a.resolveProxyURLForChannel(a.findConfigByID(a.player.configID), a.activeRouteChannel()); err != nil || px != "" {
		t.Fatalf("deep-link playback inherited proxy: px=%q err=%v", px, err)
	}
	if _, _, hdrs := a.resolveChannelHeaders(a.findConfigByID(a.player.configID), a.activeRouteChannel()); hdrs["Authorization"] != "" {
		t.Fatalf("deep-link playback inherited auth headers: %+v", hdrs)
	}

	// 2. Scanner 试播 must NOT inherit active remote subscription.
	a.scanResults = []scan.Result{{
		Candidate: scan.Candidate{Index: 0, Name: "Scanned 1", URL: "http://scan.example/1.m3u8"},
		Reachable: true,
	}}
	scanView := ui.NewTester(a.scanWindowView, 780, 560)
	if err := scanView.Click("试播"); err != nil {
		t.Fatalf("expected 试播 button in scan view: %v, texts=%q", err, scanView.Texts())
	}
	if a.player.configID != "" {
		t.Fatalf("scanner 试播 inherited active subscription configID=%q", a.player.configID)
	}

	// 3. Quick Play local video must NOT be blocked when a remote subscription is active.
	tmpFile := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(tmpFile, []byte("fake"), 0o644); err != nil {
		t.Fatalf("write clip: %v", err)
	}
	a.quickPlayTab = 1
	a.localVideoHistory = []localVideoRecord{{Name: "clip.mp4", Path: tmpFile}}
	qpView := ui.NewTester(a.quickPlayWindowView, 680, 520)
	if err := qpView.Click("播放"); err != nil {
		t.Fatalf("expected local Quick Play 播放 button: %v, texts=%q", err, qpView.Texts())
	}
	if a.player.configID != "" || !a.player.isLocalFile || a.player.loadErr != "" {
		t.Fatalf("local Quick Play blocked by active remote subscription: cfgID=%q isLocal=%v loadErr=%q",
			a.player.configID, a.player.isLocalFile, a.player.loadErr)
	}
}

func TestRound18OpaqueStalkerNavigationDistinctPortalsAndIINAGuard(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.disableVideoOpen = true

	// P2-1: Player channel switching records opaque Stalker channels in Recently Played.
	cfgA := &model.Config{
		ID:        "cfg-sp-a",
		Title:     "Portal A",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal-a.example/c/",
		Password:  "00:1A:79:00:00:01",
		Channels: []model.Channel{
			{model.KeyName: "News", model.KeyStalkerCmd: "ffmpeg channel/1"},
			{model.KeyName: "Sports", model.KeyStalkerCmd: "ffmpeg channel/2"},
		},
	}
	cfgB := &model.Config{
		ID:        "cfg-sp-b",
		Title:     "Portal B",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal-b.example/c/",
		Password:  "00:1A:79:00:00:02",
		Channels: []model.Channel{
			{model.KeyName: "News", model.KeyStalkerCmd: "ffmpeg channel/1"},
		},
	}
	_ = a.saveAndActivateConfig(cfgA, true)
	_ = a.saveAndActivateConfig(cfgB, false)

	a.openChannelInPlayerFromConfig(cfgA.ID, cfgA.Channels[0], cfgA.Channels, 0)
	a.switchPlayerChannel(1, false)
	recent, err := st.ListRecentlyPlayed(10)
	if err != nil || len(recent) != 2 {
		t.Fatalf("player navigation must record opaque Stalker channels in history: len=%d err=%v", len(recent), err)
	}

	// P2-2: Two distinct Stalker portals with the same channel name and opaque command stay distinct in Favorites & Recently Played.
	if err := a.toggleFavoriteFromConfig(cfgA, cfgA.Channels[0]); err != nil {
		t.Fatalf("star portal A: %v", err)
	}
	if err := a.toggleFavoriteFromConfig(cfgB, cfgB.Channels[0]); err != nil {
		t.Fatalf("star portal B: %v", err)
	}
	if len(a.favorites) != 2 {
		t.Fatalf("two distinct Stalker portals collided in Favorites: got %d favorites", len(a.favorites))
	}
	if !a.isChannelFavorited(cfgA, cfgA.Channels[0]) || !a.isChannelFavorited(cfgB, cfgB.Channels[0]) {
		t.Fatal("isChannelFavorited must recognize opaque Stalker favorites for both portals")
	}
	a.recordRecentlyPlayed(cfgB.ID, cfgB.Channels[0])
	recent, _ = st.ListRecentlyPlayed(10)
	if len(recent) != 3 {
		t.Fatalf("distinct Stalker portals collided in Recently Played: got %d entries (want 3)", len(recent))
	}

	// P2-3: Default IINA playback skips raw external launch for Stalker channels with a listed URL.
	a.settings.defaultPlayer = "IINA"
	a.dispatchFn = func(fn func()) { fn() }
	stalkerListed := model.Channel{
		model.KeyName:       "Listed Stalker",
		model.KeyURL:        "http://portal-a.example/raw/1.ts",
		model.KeyStalkerCmd: "ffmpeg http://portal-a.example/raw/1.ts",
	}
	a.openChannelInPlayerFromConfig(cfgA.ID, stalkerListed, []model.Channel{stalkerListed}, 0)
	if a.player.channel == nil || a.player.channel.Name() != "Listed Stalker" {
		t.Fatal("default IINA must fall through to built-in player for Stalker channels requiring CreateLink")
	}
	// Explicit external launch also refuses unresolved Stalker channel.
	a.pendingToasts = nil
	a.launchChannelInExternal(cfgA.ID, stalkerListed, player.ExternalIINA)
	if len(a.pendingToasts) == 0 || !strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, "Stalker") {
		t.Fatalf("expected explicit external launch refusal notice for Stalker channel, got %+v", a.pendingToasts)
	}
}

func TestRound18HideAllFreshCategoriesUnappliedDeleteArchiveLogoClearEpochAndLANFailure(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	// P2-4: Hide All computes ban list from latest SQLite categories atomically (never misses concurrently added category).
	cfg := &model.Config{
		ID:           "cfg-hide-fresh",
		Title:        "HideAllTest",
		Type:         model.ConfigTypeRemote,
		CategoryList: []string{"Old"},
		Channels:     []model.Channel{{model.KeyName: "C1", model.KeyURL: "http://1.example/1.m3u8", model.KeyGroupTitle: "Old"}},
	}
	_ = a.saveAndActivateConfig(cfg, true)
	ref := cloneConfig(a.findConfigByID(cfg.ID))
	ref.CategoryList = []string{"Old", "New"}
	ref.Channels = append(ref.Channels, model.Channel{model.KeyName: "C2", model.KeyURL: "http://1.example/2.m3u8", model.KeyGroupTitle: "New"})
	prep, _ := store.PrepareConfigSaveNormalized(ref)
	if _, err := st.SavePreparedConfigCAS(prep, ref.Rev); err != nil {
		t.Fatalf("SavePreparedConfigCAS: %v", err)
	}
	a.setAllCategoriesBanned(a.findConfigByID(cfg.ID), true)
	reloaded, _ := st.GetConfig(cfg.ID)
	if !slices.Contains(reloaded.BanCategoryList, "New") || !slices.Contains(a.findConfigByID(cfg.ID).BanCategoryList, "New") {
		t.Fatalf("Hide All omitted concurrently committed category New: db=%+v mem=%+v",
			reloaded.BanCategoryList, a.findConfigByID(cfg.ID).BanCategoryList)
	}

	// P2-5: Deleting or archiving an unapplied config when nothing is selected must NOT apply another config.
	stUn := openMemoryStore(t)
	aUn := newAppWithStore(stUn)
	_ = aUn.saveAndActivateConfig(&model.Config{ID: "u1", Title: "Unapplied 1", Type: model.ConfigTypeLocal}, false)
	_ = aUn.saveAndActivateConfig(&model.Config{ID: "u2", Title: "Unapplied 2", Type: model.ConfigTypeLocal}, false)
	_ = aUn.saveAndActivateConfig(&model.Config{ID: "u3", Title: "Unapplied 3", Type: model.ConfigTypeLocal}, false)
	if err := aUn.toggleArchiveConfig(aUn.findConfigByID("u3")); err != nil {
		t.Fatalf("archive u3: %v", err)
	}
	if aUn.activeConfig() != nil || aUn.activeConfigID != "" {
		t.Fatalf("archiving unapplied config selected another config: %q", aUn.activeConfigID)
	}
	if err := aUn.deleteConfig("u2"); err != nil {
		t.Fatalf("delete u2: %v", err)
	}
	u1DB, _ := stUn.GetConfig("u1")
	if aUn.activeConfig() != nil || u1DB.Selected {
		t.Fatalf("deleting unapplied config selected u1 without Apply: active=%q dbSelected=%v", aUn.activeConfigID, u1DB.Selected)
	}

	// P2-6: An in-flight remote logo fetch cannot repopulate remoteLogoBitmaps after Clear Logo Cache.
	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	_ = png.Encode(&pngBuf, img)
	releaseLogo := make(chan struct{})
	logoStarted := make(chan struct{}, 1)
	logoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case logoStarted <- struct{}{}:
		default:
		}
		<-releaseLogo
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBuf.Bytes())
	}))
	defer logoSrv.Close()
	defer func() {
		select {
		case <-releaseLogo:
		default:
			close(releaseLogo)
		}
	}()

	dispatchCh := make(chan func(), 8)
	aLogo := newAppWithStore(openMemoryStore(t))
	aLogo.dispatchFn = func(fn func()) { dispatchCh <- fn }
	directCfg := &model.Config{ID: "cfg-direct-logo", Title: "Direct", Type: model.ConfigTypeRemote}
	directCfg.SetDirectProxy(true)
	chLogo := model.Channel{model.KeyName: "LogoCh", model.KeyURL: "http://live.example/1.m3u8", model.KeyTvgLogo: logoSrv.URL + "/l.png"}
	_ = aLogo.getRemoteLogoBitmap(directCfg, chLogo, chLogo[model.KeyTvgLogo])
	<-logoStarted
	// User clicks 清除台标缓存 while fetch is in flight.
	aLogo.settingsCategoryID = "cache"
	setView := ui.NewTester(aLogo.settingsWindowView, 820, 660)
	if err := setView.Click("清除台标缓存"); err != nil {
		t.Fatalf("expected 清除台标缓存 button: %v", err)
	}
	close(releaseLogo)
	select {
	case fn := <-dispatchCh:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight logo callback")
	}
	if len(aLogo.remoteLogoBitmaps) != 0 {
		t.Fatalf("in-flight logo fetch repopulated cleared cache: len=%d", len(aLogo.remoteLogoBitmaps))
	}

	// P2-7: A failed LAN save keeps the failed upload at the head of the queue AND keeps 确认导入/忽略 visible.
	stLAN := openMemoryStore(t)
	aLAN := newAppWithStore(stLAN)
	aLAN.openLANUploadModal()
	defer aLAN.stopLANUploadServer()
	postLAN := func(name, content string) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", name)
		_, _ = io.WriteString(fw, content)
		_ = mw.Close()
		resp, err := http.Post(aLAN.lanServer.UploadURL(), mw.FormDataContentType(), &body)
		if err != nil {
			t.Fatalf("POST %s: %v", name, err)
		}
		_ = resp.Body.Close()
	}
	postLAN("first.txt", "G,#genre#\nFirstCh,http://1.example/a.m3u8\n")
	postLAN("second.txt", "G,#genre#\nSecondCh,http://2.example/b.m3u8\n")
	// Force SQLite write failure by closing the store temporarily.
	_ = stLAN.Close()
	aLAN.confirmPendingLANUpload()
	if aLAN.lanError == "" {
		t.Fatal("expected save error when SQLite is closed")
	}
	if len(aLAN.lanPendingQueue) != 2 || aLAN.lanPendingTitle != "first" {
		t.Fatalf("failed LAN save must retain head item in queue: len=%d head=%q", len(aLAN.lanPendingQueue), aLAN.lanPendingTitle)
	}
	lanView := ui.NewTester(aLAN.renderLANUploadModal, 640, 520)
	if !lanView.HasText("确认导入") || !lanView.HasText("忽略") {
		t.Fatalf("LAN modal hid confirmation controls on save error: texts=%q", lanView.Texts())
	}
}

func TestRound18XMLTVCacheIsolatedAcrossProxyPolicies(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.epgMgr = epg.NewManager(t.TempDir(), time.Hour)

	const xmlDirect = `<?xml version="1.0" encoding="UTF-8"?><tv><channel id="c1"><display-name>CCTV1</display-name></channel><programme start="20261128000000 +0800" stop="20261128235900 +0800" channel="c1"><title>Direct Guide</title></programme></tv>`
	const xmlProxy = `<?xml version="1.0" encoding="UTF-8"?><tv><channel id="c1"><display-name>CCTV1</display-name></channel><programme start="20261128000000 +0800" stop="20261128235900 +0800" channel="c1"><title>Proxied Guide</title></programme></tv>`

	var directHits, proxyHits atomic.Int32
	epgOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, xmlDirect)
	}))
	defer epgOrigin.Close()

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, xmlProxy)
	}))
	defer proxySrv.Close()

	pu, _ := url.Parse(proxySrv.URL)
	if _, err := st.SaveUserProxy(model.UserProxy{
		ID: "px-epg", Name: "EPGProxy", Type: "HTTP", Host: pu.Hostname(), Port: pu.Port(),
	}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	a.reloadFromStore()

	ch := model.Channel{model.KeyName: "CCTV1", model.KeyTvgID: "c1", model.KeyURL: "http://live.example/1.m3u8"}
	cfgDirect := &model.Config{ID: "cfg-epg-direct", Title: "Direct", Type: model.ConfigTypeRemote, EPGURL: epgOrigin.URL + "/guide.xml", Channels: []model.Channel{ch}}
	cfgDirect.SetDirectProxy(true)
	cfgProxy := &model.Config{ID: "cfg-epg-proxy", Title: "Proxied", Type: model.ConfigTypeRemote, ProxyID: "px-epg", EPGURL: epgOrigin.URL + "/guide.xml", Channels: []model.Channel{ch}}
	_ = a.saveAndActivateConfig(cfgDirect, true)
	_ = a.saveAndActivateConfig(cfgProxy, false)

	// Load via Direct config first.
	a.player.configID = cfgDirect.ID
	a.player.channel = ch.Clone()
	done1 := make(chan struct{})
	a.dispatchFn = func(fn func()) { fn(); close(done1) }
	a.loadPlayerEPGAsync()
	select {
	case <-done1:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for direct EPG")
	}
	if a.player.epgResult == nil || len(a.player.epgResult.Programs) == 0 || a.player.epgResult.Programs[0].Title != "Direct Guide" {
		t.Fatalf("expected Direct Guide, got %+v", a.player.epgResult)
	}

	// Now load the exact same URL via Named-Proxy config: must NOT reuse Direct cache entry.
	a.player.configID = cfgProxy.ID
	a.player.channel = ch.Clone()
	done2 := make(chan struct{})
	a.dispatchFn = func(fn func()) { fn(); close(done2) }
	a.loadPlayerEPGAsync()
	select {
	case <-done2:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for proxied EPG")
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("expected named proxy EPG request, got proxyHits=%d directHits=%d", proxyHits.Load(), directHits.Load())
	}
	if a.player.epgResult == nil || len(a.player.epgResult.Programs) == 0 || a.player.epgResult.Programs[0].Title != "Proxied Guide" {
		t.Fatalf("expected Proxied Guide, got %+v", a.player.epgResult)
	}
}
