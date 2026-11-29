package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/source"
)

func TestRound20StalkerHistorySecondReplayDoesNotAbsorbReplacementHeaders(t *testing.T) {
	gotAuth := make(chan string, 10)
	oldPortal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth <- r.Header.Get("Authorization")
		http.Error(w, "stop after observing handshake", http.StatusUnauthorized)
	}))
	defer oldPortal.Close()

	a := newAppWithStore(openMemoryStore(t))
	a.disableVideoOpen = true

	st := &model.Config{
		ID:        "stalker-replay",
		Type:      model.ConfigTypeStalker,
		RemoteURL: oldPortal.URL + "/portal.php",
		Password:  "00:1A:79:00:00:AA",
	}
	st.SetDirectProxy(true)
	if err := a.saveAndActivateConfig(st, true); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{model.KeyName: "Old News", model.KeyStalkerCmd: "ffmpeg channel/1"}
	a.recordRecentlyPlayed(st.ID, ch)

	// Edit the subscription to point to a second portal with a new Authorization header.
	edited := cloneConfig(a.findConfigByID(st.ID))
	edited.RemoteURL = "http://replacement-portal.test/portal.php"
	edited.Headers = map[string]string{"Authorization": "Bearer replacement-portal-secret"}
	if err := a.saveAndActivateConfig(edited, true); err != nil {
		t.Fatal(err)
	}

	// Replay the old history entry TWICE: the first replay calls recordRecentlyPlayed again,
	// which must NOT copy edited.Headers into the saved old-portal snapshot!
	firstHist := a.recentPlayed[0]
	a.openChannelInPlayerFromConfig(firstHist.ConfigID, firstHist.Channel, []model.Channel{firstHist.Channel}, 0)
	secondHist := a.recentPlayed[0]
	a.openChannelInPlayerFromConfig(secondHist.ConfigID, secondHist.Channel, []model.Channel{secondHist.Channel}, 0)

	work := make(chan func(), 4)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.castToDLNADeviceAsync(dlna.Device{})
	select {
	case auth := <-gotAuth:
		if strings.Contains(auth, "replacement-portal-secret") {
			t.Fatalf("old portal received replacement portal's Authorization on second replay: %q", auth)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Stalker handshake")
	}
	select {
	case fn := <-work:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("cast did not finish")
	}
}

func TestRound20SubtitleTranslationHonorsGlobalCustomProxy(t *testing.T) {
	var directHits, proxyHits atomic.Int32
	mtranSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"result":"direct-result"}`)
	}))
	defer mtranSrv.Close()

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"result":"proxied-result"}`)
	}))
	defer proxySrv.Close()

	pu, _ := url.Parse(proxySrv.URL)
	a := newAppWithStore(openMemoryStore(t))
	a.settings.subProvider = "MTranServer"
	a.settings.subMTranURL = mtranSrv.URL
	a.settings.useSystemHTTPProxy = false
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = pu.Host

	// Enable global custom proxy through Settings UI control. The 帧率翻倍 dependency
	// hint (Round 58) sits above this switch, so the viewport is tall enough to keep it
	// onscreen instead of clipped below y=960.
	a.settingsCategoryID = "advanced"
	setView := ui.NewTester(a.settingsWindowView, 820, 1280)
	if err := setView.Click("使用全局自定义代理"); err != nil {
		t.Fatalf("click 使用全局自定义代理: %v", err)
	}
	if !a.settings.useCustomProxy {
		t.Fatal("expected useCustomProxy enabled after clicking Settings switch")
	}

	_, sample, err := a.subTranslator.TestConnection(context.Background())
	if err != nil {
		t.Fatalf("TestConnection via global custom proxy failed: %v", err)
	}
	if proxyHits.Load() != 1 || directHits.Load() != 0 || sample != "proxied-result" {
		t.Fatalf("expected translator to route through global custom proxy: proxyHits=%d directHits=%d sample=%q",
			proxyHits.Load(), directHits.Load(), sample)
	}
}

func TestRound20XtreamHistoryEPGUsesOriginalAccountAndNextChannelResetsSubTrack(t *testing.T) {
	now := time.Now()
	makeXtreamEPG := func(title string) string {
		b64 := base64.StdEncoding.EncodeToString([]byte(title))
		return fmt.Sprintf(`{"epg_listings":[{"title":%q,"start_timestamp":"%d","stop_timestamp":"%d"}]}`,
			b64, now.Add(-10*time.Minute).Unix(), now.Add(50*time.Minute).Unix())
	}
	var oldHits, newHits atomic.Int32
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oldHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, makeXtreamEPG("Old Xtream Programme"))
	}))
	defer oldSrv.Close()
	newSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		newHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, makeXtreamEPG("Replacement Xtream Programme"))
	}))
	defer newSrv.Close()

	a := newAppWithStore(openMemoryStore(t))
	a.disableVideoOpen = true
	a.epgMgr = epg.NewManager(t.TempDir(), time.Hour)

	xtCfg := &model.Config{
		ID:        "xt-1",
		Title:     "Xtream",
		Type:      model.ConfigTypeXtream,
		RemoteURL: oldSrv.URL,
		Username:  "olduser",
		Password:  "oldpass",
	}
	_ = a.saveAndActivateConfig(xtCfg, true)
	ch := model.Channel{
		model.KeyName:     "Xt Ch 1",
		model.KeyURL:      oldSrv.URL + "/live/olduser/oldpass/101.ts",
		model.KeyStreamID: "101",
	}
	a.recordRecentlyPlayed(xtCfg.ID, ch)
	saved := a.recentPlayed[0]

	// Edit Xtream config to replacement server/account.
	edited := cloneConfig(a.findConfigByID(xtCfg.ID))
	edited.RemoteURL = newSrv.URL
	edited.Username = "newuser"
	edited.Password = "newpass"
	_ = a.saveAndActivateConfig(edited, true)

	a.player.configID = saved.ConfigID
	a.player.channel = saved.Channel.Clone()
	done := make(chan struct{})
	a.dispatchFn = func(fn func()) { fn(); close(done) }
	a.loadPlayerEPGAsync()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("EPG lookup timed out")
	}
	if oldHits.Load() == 0 || newHits.Load() != 0 {
		t.Fatalf("Xtream history EPG queried replacement server: oldHits=%d newHits=%d", oldHits.Load(), newHits.Load())
	}
	if a.player.epgResult == nil || len(a.player.epgResult.Programs) == 0 || a.player.epgResult.Programs[0].Title != "Old Xtream Programme" {
		t.Fatalf("expected Old Xtream Programme, got %+v", a.player.epgResult)
	}

	// P2-3: Next Channel resets subTrackIdx back to 0.
	c1 := model.Channel{model.KeyName: "Ch1", model.KeyURL: "http://1.example/1.m3u8"}
	c2 := model.Channel{model.KeyName: "Ch2", model.KeyURL: "http://2.example/2.m3u8"}
	a.openChannelInPlayerFromConfig("", c1, []model.Channel{c1, c2}, 0)
	a.player.subTrackIdx = 2
	a.switchPlayerChannel(1, false)
	if a.player.subTrackIdx != 0 {
		t.Fatalf("Next Channel retained invalid subTrackIdx=%d, want 0", a.player.subTrackIdx)
	}
}

func TestRound20SameOriginProxyHonorsLowercaseAllProxy(t *testing.T) {
	var proxyHits, originHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		_, _ = io.WriteString(w, "origin")
	}))
	defer origin.Close()

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		_, _ = io.WriteString(w, "via-all-proxy")
	}))
	defer proxySrv.Close()

	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("all_proxy", proxySrv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	localURL, stop, err := source.StartSameOriginHTTPProxyWithOptions(ctx, "http://stream.example.test/live.ts", source.SameOriginProxyOptions{
		Headers:            map[string]string{"Authorization": "Bearer test"},
		DisableSystemProxy: false,
	})
	if err != nil {
		t.Fatalf("StartSameOriginHTTPProxyWithOptions: %v", err)
	}
	defer stop()

	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(localURL)
	if err != nil {
		t.Fatalf("GET local same-origin relay: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if proxyHits.Load() != 1 || originHits.Load() != 0 || string(body) != "via-all-proxy" {
		t.Fatalf("same-origin relay bypassed lowercase all_proxy: proxyHits=%d originHits=%d body=%q",
			proxyHits.Load(), originHits.Load(), string(body))
	}
}
