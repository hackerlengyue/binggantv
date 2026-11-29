package main

import (
	"context"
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
	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/source"
)

func TestRound21DetachedEPGAndReplayDoNotInheritReplacementProxy(t *testing.T) {
	var oldHits, replacementProxyHits atomic.Int32
	oldServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oldHits.Add(1)
		now := time.Now()
		_, _ = fmt.Fprintf(w, `{"epg_listings":[{"title":"RGVtbyBQcm9ncmFtbWU=","start_timestamp":"%d","stop_timestamp":"%d"}]}`,
			now.Add(-time.Minute).Unix(), now.Add(time.Hour).Unix())
	}))
	defer oldServer.Close()

	replacementProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/player_api.php" && r.URL.Query().Get("username") == "old-fixture-user" {
			replacementProxyHits.Add(1)
		}
		http.Error(w, "proxy rejected", http.StatusBadGateway)
	}))
	defer replacementProxy.Close()

	replacementEndpoint := httptest.NewServer(http.NotFoundHandler())
	defer replacementEndpoint.Close()

	px, _ := url.Parse(replacementProxy.URL)
	st := openMemoryStore(t)
	p, err := st.SaveUserProxy(model.UserProxy{
		ID: "replacement-proxy", Name: "Replacement", Type: "HTTP", Host: px.Hostname(), Port: px.Port(),
	})
	if err != nil {
		t.Fatal(err)
	}

	a := newAppWithStore(st)
	a.settings.useSystemHTTPProxy = false
	a.settings.epgDefaultURL = ""
	a.settings.epgBackupURL1, a.settings.epgBackupURL2, a.settings.epgBackupURL3 = "", "", ""
	a.epgMgr = epg.NewManager(t.TempDir(), time.Hour)
	a.disableVideoOpen = true

	oldCfg := &model.Config{
		ID:        "xtream-audit",
		Type:      model.ConfigTypeXtream,
		RemoteURL: oldServer.URL,
		Username:  "old-fixture-user",
		Password:  "old-fixture-pass",
	}
	if err := a.saveAndActivateConfig(oldCfg, true); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{
		model.KeyName:     "Fixture channel",
		model.KeyURL:      oldServer.URL + "/live/old-fixture-user/old-fixture-pass/101.ts",
		model.KeyStreamID: "101",
	}
	a.recordRecentlyPlayed(oldCfg.ID, ch)

	// Edit subscription to replacement server + replacement named proxy.
	edited := cloneConfig(a.findConfigByID(oldCfg.ID))
	edited.RemoteURL = replacementEndpoint.URL
	edited.Username = "new-fixture-user"
	edited.Password = "new-fixture-pass"
	edited.ProxyID = p.ID
	if err := a.saveAndActivateConfig(edited, true); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		saved := a.recentPlayed[0]
		a.openChannelInPlayerFromConfig(saved.ConfigID, saved.Channel, []model.Channel{saved.Channel}, 0)
	}
	if got := a.recentPlayed[0].Channel[model.KeySourceProxyID]; got != "" {
		t.Fatalf("snapshot materialized replacement proxy: %q", got)
	}
	if pxURL, err := a.resolveProxyURLForChannel(a.findConfigByID(a.player.configID), a.activeRouteChannel()); err != nil || pxURL != "" {
		t.Fatalf("detached snapshot inherited replacement proxy: px=%q err=%v", pxURL, err)
	}

	work := make(chan func(), 1)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.loadPlayerEPGAsync()
	select {
	case fn := <-work:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("EPG timed out")
	}
	if oldHits.Load() != 1 || replacementProxyHits.Load() != 0 {
		t.Fatalf("detached EPG used replacement proxy: oldHits=%d replacementProxyHits=%d", oldHits.Load(), replacementProxyHits.Load())
	}
}

func TestRound21SettingsCustomProxyAddressAndTypeSync(t *testing.T) {
	var originHits, proxyHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		_, _ = io.WriteString(w, `{"result":"direct"}`)
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		_, _ = io.WriteString(w, `{"result":"via proxy"}`)
	}))
	defer proxy.Close()

	a := newAppWithStore(openMemoryStore(t))
	a.settings.subProvider, a.settings.subMTranURL = "MTranServer", origin.URL
	a.settings.useSystemHTTPProxy = false
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = ""
	a.settingsCategoryID = "advanced"

	v := ui.NewTester(a.settingsWindowView, 820, 1400)
	if err := v.Click("使用全局自定义代理"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.subTranslator.TestConnection(context.Background()); err == nil {
		t.Fatal("empty custom proxy must fail closed")
	}
	if originHits.Load() != 0 {
		t.Fatal("invalid custom proxy must not send a direct request")
	}

	sel, ok := v.Find("HTTP")
	if !ok {
		t.Fatalf("missing proxy type selector; texts=%q", v.Texts())
	}
	// Select width is 110 + 8 gap, so sel.X+150 lands cleanly inside the host:port text input.
	v.ClickAt(sel.X+150, sel.Y+sel.H/2)
	v.Type(proxy.URL)

	gotClient, err := a.effectiveHTTPClient()
	if err != nil {
		t.Fatalf("address edit did not sync managed client: addr=%q err=%v", a.settings.customProxyAddr, err)
	}
	req, _ := http.NewRequest("GET", origin.URL, nil)
	tr := source.BaseHTTPTransport(gotClient.Transport)
	if tr == nil {
		t.Fatalf("expected *http.Transport underlying %T", gotClient.Transport)
	}
	p, err := tr.Proxy(req)
	if err != nil || p == nil || p.String() != proxy.URL {
		t.Fatalf("managed proxy = %v, %v", p, err)
	}
	if _, s, err := a.subTranslator.TestConnection(context.Background()); err != nil || s != "via proxy" {
		t.Fatalf("translation after editing address = %q, %v", s, err)
	}
	if err := v.Click("HTTP"); err != nil {
		t.Fatal(err)
	}
	if err := v.Click("SOCKS5"); err != nil {
		t.Fatal(err)
	}
	if a.settings.customProxyType != "SOCKS5" {
		t.Fatalf("expected SOCKS5, got %q", a.settings.customProxyType)
	}
	if _, _, err := a.subTranslator.TestConnection(context.Background()); err == nil || !strings.Contains(err.Error(), "invalid translation proxy") {
		t.Fatalf("conflicting SOCKS5 type with http:// URL must fail closed: %v", err)
	}
	if originHits.Load() != 0 || proxyHits.Load() != 1 {
		t.Fatalf("originHits=%d proxyHits=%d", originHits.Load(), proxyHits.Load())
	}
}
