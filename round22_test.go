package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/netimage"
	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/model"
)

func TestRound22XtreamPasswordChangeDetachesHistoryAndStalkerDetachedSkipsReplacementEPG(t *testing.T) {
	now := time.Now()
	makeEPG := func(title string) string {
		b64 := base64.StdEncoding.EncodeToString([]byte(title))
		return fmt.Sprintf(`{"epg_listings":[{"title":%q,"start_timestamp":"%d","stop_timestamp":"%d"}]}`,
			b64, now.Add(-time.Minute).Unix(), now.Add(time.Hour).Unix())
	}

	var gotPass, gotHeader atomic.Value
	xtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPass.Store(r.URL.Query().Get("password"))
		gotHeader.Store(r.Header.Get("Sample-Header"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, makeEPG("Demo A Programme"))
	}))
	defer xtSrv.Close()

	a := newAppWithStore(openMemoryStore(t))
	a.disableVideoOpen = true
	a.epgMgr = epg.NewManager(t.TempDir(), time.Hour)
	a.settings.epgDefaultURL = ""
	a.settings.epgBackupURL1, a.settings.epgBackupURL2, a.settings.epgBackupURL3 = "", "", ""

	cfg := &model.Config{
		ID:        "xt-pass",
		Title:     "Xtream",
		Type:      model.ConfigTypeXtream,
		RemoteURL: xtSrv.URL,
		Username:  "demo-user",
		Password:  "demo-a",
	}
	_ = a.saveAndActivateConfig(cfg, true)
	ch := model.Channel{
		model.KeyName:     "Demo Ch",
		model.KeyURL:      xtSrv.URL + "/live/demo-user/demo-a/101.ts",
		model.KeyStreamID: "101",
	}
	a.recordRecentlyPlayed(cfg.ID, ch)

	// Change ONLY the password + add replacement header & Direct flag.
	edited := cloneConfig(a.findConfigByID(cfg.ID))
	edited.Password = "demo-b"
	edited.Headers = map[string]string{"Sample-Header": "from-demo-b"}
	edited.SetDirectProxy(true)
	_ = a.saveAndActivateConfig(edited, true)

	// Replay twice: history snapshot must stay detached (keep demo-a, never absorb demo-b header or Direct flag).
	for range 2 {
		rec := a.recentPlayed[0]
		a.openChannelInPlayerFromConfig(rec.ConfigID, rec.Channel, []model.Channel{rec.Channel}, 0)
	}
	if a.recentPlayed[0].Channel[model.KeyHTTPHeader] != "" || a.recentPlayed[0].Channel[model.KeySourceDirectProxy] != "" {
		t.Fatalf("password-changed Xtream snapshot absorbed replacement fields: %+v", a.recentPlayed[0].Channel)
	}

	done := make(chan struct{})
	a.dispatchFn = func(fn func()) { fn(); close(done) }
	a.loadPlayerEPGAsync()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Xtream EPG timed out")
	}
	if p, _ := gotPass.Load().(string); p != "demo-a" {
		t.Fatalf("expected detached Xtream EPG to send demo-a, got %q", p)
	}
	if h, _ := gotHeader.Load().(string); h != "" {
		t.Fatalf("expected detached Xtream EPG to omit replacement header, got %q", h)
	}

	// P2-1: Detached Stalker history must NOT load the replacement subscription's XMLTV EPG.
	var replacementEPGHits atomic.Int32
	repEPG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		replacementEPGHits.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0"?><tv><channel id="c1"><display-name>News</display-name></channel><programme start="20261128000000 +0800" stop="20261128235900 +0800" channel="c1"><title>Replacement Guide</title></programme></tv>`)
	}))
	defer repEPG.Close()

	spCfg := &model.Config{
		ID:        "sp-epg",
		Title:     "Stalker",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal-a.example/portal.php",
		Password:  "00:1A:79:00:00:01",
	}
	_ = a.saveAndActivateConfig(spCfg, true)
	spCh := model.Channel{model.KeyName: "News", model.KeyTvgID: "c1", model.KeyStalkerCmd: "ffmpeg channel/1"}
	a.recordRecentlyPlayed(spCfg.ID, spCh)
	spRec := a.recentPlayed[0]

	spEdited := cloneConfig(a.findConfigByID(spCfg.ID))
	spEdited.RemoteURL = "http://portal-b.example/portal.php"
	spEdited.Password = "00:1A:79:00:00:02"
	spEdited.EPGURL = repEPG.URL + "/demo-b.xml"
	spEdited.Headers = map[string]string{"Sample-Header": "from-portal-b"}
	_ = a.saveAndActivateConfig(spEdited, true)

	a.player.configID = spRec.ConfigID
	a.player.channel = spRec.Channel.Clone()
	a.player.epgResult = nil
	a.loadPlayerEPGAsync()
	if replacementEPGHits.Load() != 0 {
		t.Fatalf("detached Stalker snapshot queried replacement EPG: hits=%d", replacementEPGHits.Load())
	}
}

func TestRound22InvalidGlobalProxyFailsClosedForLogosAndLateDLNACommandIgnoredAfterStop(t *testing.T) {
	// P1-2: Enabling custom proxy with blank address must fail closed for shared netimage logos too.
	var logoHits atomic.Int32
	logoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logoHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer logoSrv.Close()

	a := newAppWithStore(openMemoryStore(t))
	a.enableAutoProbes = true
	a.settings.useSystemHTTPProxy = false
	a.syncManagedHTTPClient()
	// Now enable invalid custom proxy (blank address) and sync.
	a.settings.useCustomProxy = true
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = ""
	a.syncManagedHTTPClient()

	cfg := &model.Config{
		ID:       "cfg-logo-fail",
		Title:    "Logo Test",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyName: "Demo", model.KeyURL: "http://stream.example/1.m3u8", model.KeyTvgLogo: logoSrv.URL + "/demo-a.png"}},
	}
	_ = a.saveAndActivateConfig(cfg, true)
	v := ui.NewTester(func(c *ui.Context) {
		a.renderChannelThumbnail(c, cfg, cfg.Channels[0])
	}, 240, 160)
	v.Frame()
	// Also test netimage directly to verify syncManagedHTTPClient replaced netimage's shared client.
	vDirect := ui.NewTester(func(c *ui.Context) {
		netimage.Image(c, logoSrv.URL+"/direct-probe.png").Fill()
	}, 120, 120)
	vDirect.Frame()
	time.Sleep(80 * time.Millisecond)
	if logoHits.Load() != 0 {
		t.Fatalf("invalid global custom proxy leaked %d direct logo request(s)", logoHits.Load())
	}

	// Restore valid netimage client for subsequent tests.
	a.settings.useCustomProxy = false
	a.syncManagedHTTPClient()

	// P2-4: A late DLNA command error after stopDLNACastAsync must NOT overwrite idle status error.
	aDLNA := newAppWithStore(openMemoryStore(t))
	work := make(chan func(), 8)
	aDLNA.dispatchFn = func(fn func()) { work <- fn }
	aDLNA.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, DeviceName: "TV"}
	aDLNA.player.dlnaCastReqID = aDLNA.dlnaCastGen.Add(1)

	cmdEntered := make(chan struct{})
	releaseCmd := make(chan struct{})
	aDLNA.runDLNACommandAsync("暂停", func(ctx context.Context) error {
		close(cmdEntered)
		<-releaseCmd
		return errors.New("late command failure")
	})
	<-cmdEntered

	aDLNA.stopDLNACastAsync()
	// Drain stopDLNACastAsync completion.
	select {
	case fn := <-work:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("stopDLNACastAsync timed out")
	}
	if aDLNA.player.dlnaStatus.State != dlna.CastIdle || aDLNA.player.dlnaStatus.Error != "" {
		t.Fatalf("expected clean idle status after stop, got %+v", aDLNA.player.dlnaStatus)
	}

	// Now release the late command error and drain its callback.
	close(releaseCmd)
	select {
	case fn := <-work:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("late DLNA command callback timed out")
	}
	if aDLNA.player.dlnaStatus.Error != "" {
		t.Fatalf("late DLNA command error overwrote idle status: %q", aDLNA.player.dlnaStatus.Error)
	}
	if strings.Contains(aDLNA.player.dlnaStatus.Error, "late command failure") {
		t.Fatal("late command error must be discarded after stop")
	}

	// P2-3: ASR download client clones managed transport with Timeout=0 so 10m context governs transfer.
	dlClient, err := a.asrDownloadHTTPClient()
	if err != nil || dlClient.Timeout != 0 {
		t.Fatalf("expected Timeout=0 on ASR download client, got timeout=%v err=%v", dlClient.Timeout, err)
	}
}
