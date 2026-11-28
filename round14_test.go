package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/source"
)

func TestRound14DLNAReceiverDoesNotForwardGlobalCredentials(t *testing.T) {
	var mu sync.Mutex
	var gotAuth, gotCookie string
	senderMedia := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2.0,\nseg.ts\n")
	}))
	defer senderMedia.Close()

	a := newTestAppWithStore(t)
	a.enableAutoProbes = true
	a.settings.customHTTPHeaders = "Authorization: Bearer global-secret\nCookie: gsid=topsecret"
	a.settings.defaultPlayer = "系统播放器"
	a.settings.hlsVariantPreselect = true

	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	a.dlnaRecv = &dlna.Receiver{FriendlyName: "Test Recv", DisableSSDP: true}
	a.startDLNAReceiver()
	defer a.stopDLNAReceiver()

	a.dlnaRecv.OnReceive(dlna.ReceivedMedia{
		Action: "SetAVTransportURI",
		URL:    senderMedia.URL + "/pushed.m3u8",
		Title:  "Untrusted Push",
	})

	// Drain initial SetAVTransportURI dispatch, then wait for playback startup dispatch.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case fn := <-dispatchCh:
			fn()
			if a.player.channel != nil && !a.player.loading {
				goto done
			}
		case <-deadline:
			goto done
		}
	}
done:
	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "" || gotCookie != "" {
		t.Fatalf("DLNA receiver forwarded global credentials to sender URL: auth=%q cookie=%q", gotAuth, gotCookie)
	}
	if a.player.channel == nil || a.player.channel[model.KeySkipGlobalHeaders] != "1" {
		t.Fatalf("expected DLNA received channel marked KeySkipGlobalHeaders=1, got %+v", a.player.channel)
	}
}

func TestRound14DeleteUserProxySyncsConfigRevsAndCleansMergedRoutes(t *testing.T) {
	subSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,Refreshed CH\nhttp://example.invalid/refreshed.m3u8\n")
	}))
	defer subSrv.Close()

	a := newTestAppWithStore(t)
	a.httpClient = subSrv.Client()
	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	savedProxy, err := a.store.SaveUserProxy(model.UserProxy{
		Name: "DelProxy",
		Type: "HTTP",
		Host: "127.0.0.1",
		Port: "18080",
	})
	if err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	a.userProxies = []model.UserProxy{savedProxy}

	subCfg := &model.Config{
		ID:        "cfg-sub-px",
		Title:     "Sub",
		Type:      model.ConfigTypeRemote,
		RemoteURL: subSrv.URL + "/list.m3u",
		ProxyID:   savedProxy.ID,
		Channels:  []model.Channel{{model.KeyName: "Old CH", model.KeyURL: "http://example.invalid/old.m3u8"}},
	}
	if err := a.saveAndActivateConfig(subCfg, true); err != nil {
		t.Fatalf("save subCfg: %v", err)
	}

	merged, err := source.NewMergeConfig("Merged Px", []string{subCfg.ID}, a.configs)
	if err != nil {
		t.Fatalf("NewMergeConfig: %v", err)
	}
	if err := a.saveAndActivateConfig(merged, false); err != nil {
		t.Fatalf("save merged: %v", err)
	}
	if got := a.findConfigByID(merged.ID).Channels[0][model.KeySourceProxyID]; got != savedProxy.ID {
		t.Fatalf("expected merged channel to carry source-proxy-id=%q before delete, got %q", savedProxy.ID, got)
	}

	// Delete the named proxy: MUST sync Rev on subCfg + merged AND clear merged source-proxy-id!
	a.deleteUserProxy(savedProxy.ID)

	curSub := a.findConfigByID(subCfg.ID)
	curMerged := a.findConfigByID(merged.ID)
	if curSub.ProxyID != "" {
		t.Fatalf("expected subCfg.ProxyID cleared, got %q", curSub.ProxyID)
	}
	if got := curMerged.Channels[0][model.KeySourceProxyID]; got != "" {
		t.Fatalf("expected merged channel source-proxy-id cleared after proxy delete, got %q", got)
	}

	// Refresh subCfg now: MUST succeed (not fail with stale Rev ErrConfigConflict!).
	a.refreshConfigAsync(curSub)
	deadline := time.After(5 * time.Second)
	for {
		cur := a.findConfigByID(subCfg.ID)
		if cur != nil && len(cur.Channels) == 1 && cur.Channels[0].Name() == "Refreshed CH" {
			break
		}
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatalf("refresh after proxy delete failed or discarded due to stale Rev (channels=%+v)", a.findConfigByID(subCfg.ID).Channels)
		}
	}

	// Unknown / dangling proxy ID must fail closed instead of falling through to direct access.
	dangling := model.Channel{model.KeyName: "Dangling", model.KeyURL: "http://example.invalid/a.ts", model.KeySourceProxyID: "nonexistent-proxy"}
	if _, err := a.resolveProxyURLForChannel(nil, dangling); err == nil {
		t.Fatal("expected resolveProxyURLForChannel to fail closed on missing/deleted proxy ID")
	}
	if _, err := a.httpClientForChannel(nil, dangling); err == nil {
		t.Fatal("expected httpClientForChannel to fail closed on missing/deleted proxy ID")
	}
}

func TestRound14FailedStalkerCastPreservesActiveCastInUI(t *testing.T) {
	r1 := &dlna.Receiver{FriendlyName: "Active TV", DisableSSDP: true}
	addr1, err := r1.Start(context.Background())
	if err != nil && addr1 == "" {
		t.Fatalf("start r1: %v", err)
	}
	defer r1.Stop()

	badPortal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "portal denied", http.StatusForbidden)
	}))
	defer badPortal.Close()

	a := newTestAppWithStore(t)
	a.dlnaCtrl = dlna.NewController(nil)
	a.httpClient = badPortal.Client()
	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	// 1. Start active cast on dev1.
	dev1 := dlna.Device{ID: "uuid:active-tv", FriendlyName: "Active TV", AVTransportURL: "http://" + addr1 + "/AVTransport/control"}
	a.player.channel = model.Channel{model.KeyName: "Normal", model.KeyURL: "http://127.0.0.1/live.m3u8"}
	a.player.dlnaEnhanced = false
	a.castToDLNADeviceAsync(dev1)
	deadline := time.After(5 * time.Second)
	for a.player.dlnaStatus.State != dlna.CastCasting {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatalf("timed out casting to dev1: %+v", a.player.dlnaStatus)
		}
	}

	// 2. Now attempt to cast a Stalker channel whose portal rejects CreateLink.
	stCfg := &model.Config{
		ID:        "cfg-bad-stalker",
		Title:     "Bad Stalker",
		Type:      model.ConfigTypeStalker,
		RemoteURL: badPortal.URL + "/portal.php",
		Password:  "00:1A:79:11:22:33",
	}
	a.configs = []*model.Config{stCfg}
	a.player.configID = stCfg.ID
	a.player.channel = model.Channel{
		model.KeyName:       "Bad Stalker CH",
		model.KeyURL:        badPortal.URL + "/ch/1",
		model.KeyStalkerCmd: "ffrt " + badPortal.URL + "/ch/1",
	}
	a.castToDLNADeviceAsync(dev1)
	deadline = time.After(5 * time.Second)
	for a.player.dlnaStatus.Error == "" {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for Stalker cast failure status: %+v", a.player.dlnaStatus)
		}
	}
	if a.player.dlnaStatus.State != dlna.CastCasting || a.player.dlnaStatus.DeviceID != dev1.ID {
		t.Fatalf("failed Stalker cast hid active dev1 cast in UI: %+v", a.player.dlnaStatus)
	}
}

func TestRound14CacheKeyIncludesSystemProxyToggle(t *testing.T) {
	a := newTestAppWithStore(t)
	ch := model.Channel{model.KeyName: "CH", model.KeyURL: "http://example.invalid/live.ts"}
	ch.EnsureKey()

	a.settings.useCustomProxy = false
	a.settings.useSystemHTTPProxy = true
	kOn := a.channelProbeCacheKey(nil, ch)

	a.settings.useSystemHTTPProxy = false
	kOff := a.channelProbeCacheKey(nil, ch)

	if kOn == kOff {
		t.Fatalf("expected channelProbeCacheKey to change when useSystemHTTPProxy toggles (both %q)", kOn)
	}
}

func TestRound14LegacyMergedXtreamEPGOwnerMatchingAndRouteSwitchRefresh(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	t1 := base64.StdEncoding.EncodeToString([]byte("Provider1 Show"))
	t2 := base64.StdEncoding.EncodeToString([]byte("Provider2 Show"))

	mkSrv := func(titleB64 string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/player_api.php" && r.URL.Query().Get("action") == "get_simple_data_table" {
				_, _ = fmt.Fprintf(w, `{"epg_listings":[{"stream_id":"10","title":%q,"start_timestamp":"%d","stop_timestamp":"%d"}]}`,
					titleB64, now.Add(-5*time.Minute).Unix(), now.Add(55*time.Minute).Unix())
				return
			}
			http.NotFound(w, r)
		}))
	}
	srv1 := mkSrv(t1)
	defer srv1.Close()
	srv2 := mkSrv(t2)
	defer srv2.Close()

	// Both Xtream providers have overlapping stream_id="10"!
	xt1 := &model.Config{
		ID: "xt-1", Title: "XT1", Type: model.ConfigTypeXtream,
		RemoteURL: srv1.URL, Username: "u1", Password: "p1",
		Channels: []model.Channel{{model.KeyName: "Shared", model.KeyURL: srv1.URL + "/live/u1/p1/10.ts", model.KeyStreamID: "10"}},
	}
	xt2 := &model.Config{
		ID: "xt-2", Title: "XT2", Type: model.ConfigTypeXtream,
		RemoteURL: srv2.URL, Username: "u2", Password: "p2",
		Channels: []model.Channel{{model.KeyName: "Shared", model.KeyURL: srv2.URL + "/live/u2/p2/10.ts", model.KeyStreamID: "10"}},
	}

	// Simulate a LEGACY merged channel (NO KeyXtreamServer materialized!) owned by xt2, with xt1 as route 2!
	legacyPrimary := model.Channel{
		model.KeyName:     "Shared",
		model.KeyURL:      srv2.URL + "/live/u2/p2/10.ts",
		model.KeyStreamID: "10",
	}
	legacySub := model.Channel{
		model.KeyName:     "Shared",
		model.KeyURL:      srv1.URL + "/live/u1/p1/10.ts",
		model.KeyStreamID: "10",
	}
	legacyPrimary.SetSubChannels([]model.Channel{legacySub})

	merged := &model.Config{
		ID:             "cfg-legacy-merge",
		Title:          "Legacy Merge",
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: []string{xt1.ID, xt2.ID}, // xt1 listed FIRST, but primary channel belongs to xt2!
		Channels:       []model.Channel{legacyPrimary},
	}

	a := newTestAppWithStore(t)
	a.settings.enableEPG = true
	a.httpClient = srv1.Client()
	a.configs = []*model.Config{xt1, xt2, merged}
	a.player.configID = merged.ID
	a.player.channel = legacyPrimary.Clone()
	a.player.activeRoute = 0

	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	// 1. Primary route (owned by xt2) MUST load Provider2 Show, NOT Provider1 Show!
	a.loadPlayerEPGAsync()
	deadline := time.After(5 * time.Second)
	for a.player.epgLoading {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatal("timed out loading legacy merged Xtream EPG for route 0")
		}
	}
	if a.player.epgResult == nil || len(a.player.epgResult.Programs) != 1 || a.player.epgResult.Programs[0].Title != "Provider2 Show" {
		t.Fatalf("legacy merge picked wrong Xtream provider: got %+v, want Provider2 Show", a.player.epgResult)
	}

	// 2. Failover route switch to route 1 (owned by xt1) MUST automatically refresh EPG to Provider1 Show!
	a.player.loadReqID = 10
	a.player.failoverHandled = false
	a.player.triedEnhancedFallback = true
	a.handlePlaybackFailure(10)
	deadline = time.After(5 * time.Second)
	for a.player.epgLoading || a.player.epgResult == nil {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatalf("timed out refreshing EPG after route failover (route=%d result=%+v)", a.player.activeRoute, a.player.epgResult)
		}
	}
	if a.player.activeRoute != 1 {
		t.Fatalf("expected activeRoute=1 after failover, got %d", a.player.activeRoute)
	}
	if len(a.player.epgResult.Programs) != 1 || a.player.epgResult.Programs[0].Title != "Provider1 Show" {
		t.Fatalf("route switch left stale EPG: got %+v, want Provider1 Show", a.player.epgResult)
	}
}

func TestRound14EnhancedDLNAWithProxyDoesNotFallbackDirectOnRelayFailure(t *testing.T) {
	var tvReceived atomic.Bool
	recv := &dlna.Receiver{
		FriendlyName: "Proxy TV",
		DisableSSDP:  true,
		OnReceive: func(ev dlna.ReceivedMedia) {
			if ev.URL != "" {
				tvReceived.Store(true)
			}
		},
	}
	addr, err := recv.Start(context.Background())
	if err != nil && addr == "" {
		t.Fatalf("start receiver: %v", err)
	}
	defer recv.Stop()

	a := newTestAppWithStore(t)
	a.dlnaCtrl = dlna.NewController(nil)
	if a.lanRelaySrv == nil {
		a.lanRelaySrv = player.NewRelayServer(true)
		t.Cleanup(func() { _ = a.lanRelaySrv.Close() })
	}

	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	// Non-HTTP stream (rtsp) with an explicit proxy makes StartSession fail immediately and deterministically.
	a.player.channel = model.Channel{
		model.KeyName:      "Proxied Live",
		model.KeyURL:       "rtsp://127.0.0.1:1/live",
		model.KeyHTTPProxy: "http://127.0.0.1:18080",
	}
	a.player.dlnaEnhanced = true
	dev := dlna.Device{ID: "uuid:proxy-tv", FriendlyName: "Proxy TV", AVTransportURL: "http://" + addr + "/AVTransport/control"}
	a.castToDLNADeviceAsync(dev)

	deadline := time.After(5 * time.Second)
	for a.player.dlnaStatus.State == dlna.CastPreparing {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for enhanced cast fail-closed: %+v", a.player.dlnaStatus)
		}
	}
	if tvReceived.Load() {
		t.Fatal("enhanced DLNA abandoned configured proxy and sent original URL directly to TV renderer")
	}
	if !strings.Contains(a.player.dlnaStatus.Error, "投屏失败") {
		t.Fatalf("expected cast error status, got %+v", a.player.dlnaStatus)
	}
}
