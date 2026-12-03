package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/store"
)

// TestWave5Lane16LANUploadReleaseAllowsCumulativeOver128MiB verifies Fix 1:
// config_modals.go uses source.StartLANUploadServerWithRelease and releases each
// pending upload's byte reservation on confirm, discard, and shutdown so
// cumulative uploads beyond 128 MiB do not get permanently stuck returning 503.
func TestWave5Lane16LANUploadReleaseAllowsCumulativeOver128MiB(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	// Wire an inline dispatcher so dispatchSync executes synchronously on test goroutine.
	a.dispatchFn = func(fn func()) { fn() }
	t.Cleanup(func() {
		a.stopLANUploadServer()
		a.shutdown()
	})

	a.openLANUploadModal()
	if a.lanServer == nil || a.lanURL == "" {
		t.Fatalf("openLANUploadModal failed: err=%q url=%q", a.lanError, a.lanURL)
	}
	uploadURL := a.lanServer.UploadURL()
	if uploadURL == "" {
		t.Fatal("missing LAN upload endpoint URL")
	}

	// Build a ~48 MiB valid M3U payload using short comment lines so the line-length
	// scanner accepts it; 3 uploads = ~144 MiB > 128 MiB budget.
	commentLine := "#" + strings.Repeat("a", 1022) + "\n" // 1024 bytes per line
	const lineCount = 48 * 1024                           // 48 MiB
	var payloadBuf bytes.Buffer
	payloadBuf.Grow(lineCount*len(commentLine) + 128)
	payloadBuf.WriteString("#EXTM3U\n")
	for range lineCount {
		payloadBuf.WriteString(commentLine)
	}
	payloadBuf.WriteString("#EXTINF:-1,LAN Test Channel\nhttp://192.168.1.10/live.m3u8\n")
	payloadBytes := payloadBuf.Bytes()

	postUpload := func(title string) *http.Response {
		t.Helper()
		const boundary = "Wave5Lane16Boundary"
		var body bytes.Buffer
		body.Grow(len(payloadBytes) + 512)
		body.WriteString("--" + boundary + "\r\n")
		body.WriteString("Content-Disposition: form-data; name=\"token\"\r\n\r\n")
		body.WriteString(a.lanServer.Token() + "\r\n")
		body.WriteString("--" + boundary + "\r\n")
		body.WriteString("Content-Disposition: form-data; name=\"title\"\r\n\r\n")
		body.WriteString(title + "\r\n")
		body.WriteString("--" + boundary + "\r\n")
		body.WriteString("Content-Disposition: form-data; name=\"file\"; filename=\"" + title + ".m3u\"\r\n")
		body.WriteString("Content-Type: application/octet-stream\r\n\r\n")
		body.Write(payloadBytes)
		body.WriteString("\r\n--" + boundary + "--\r\n")

		req, err := http.NewRequest(http.MethodPost, uploadURL, &body)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
		req.Header.Set("X-Upload-Token", a.lanServer.Token())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /upload (%s): %v", title, err)
		}
		return resp
	}

	// Upload #1 (48 MiB) -> confirm -> reservation released.
	resp1 := postUpload("Upload-1")
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("upload #1 status = %d, want 200 (body=%q)", resp1.StatusCode, string(body1))
	}
	if len(a.lanPendingQueue) != 1 {
		t.Fatalf("pending queue after upload #1 = %d, want 1", len(a.lanPendingQueue))
	}
	// Temporarily detach dispatcher so confirmPendingLANUpload runs synchronously.
	savedDispatch := a.dispatchFn
	a.dispatchFn = nil
	a.confirmPendingLANUpload()
	a.dispatchFn = savedDispatch
	if len(a.lanPendingQueue) != 0 || a.lanError != "" {
		t.Fatalf("confirm #1 failed: queue=%d err=%q", len(a.lanPendingQueue), a.lanError)
	}

	// Upload #2 (48 MiB) -> discard -> reservation released.
	resp2 := postUpload("Upload-2")
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("upload #2 status = %d, want 200 (body=%q)", resp2.StatusCode, string(body2))
	}
	a.discardPendingLANUpload()
	if len(a.lanPendingQueue) != 0 {
		t.Fatalf("pending queue after discard #2 = %d, want 0", len(a.lanPendingQueue))
	}

	// Upload #3 (48 MiB; cumulative 144 MiB > 128 MiB cap) -> must succeed (200), never 503!
	resp3 := postUpload("Upload-3")
	body3, _ := io.ReadAll(resp3.Body)
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("upload #3 (>128 MiB cumulative) status = %d, want 200 (body=%q)", resp3.StatusCode, string(body3))
	}

	// Release callback at-most-once safety check on shutdown/clear.
	var calls atomic.Int32
	dummy := &store.PreparedConfigSave{}
	registerLANPendingRelease(dummy, func() { calls.Add(1) })
	releaseLANPendingPrepared(dummy)
	releaseLANPendingPrepared(dummy)
	if got := calls.Load(); got != 1 {
		t.Fatalf("release callback invoked %d times, want 1", got)
	}
}

// TestWave5Lane16DLNARemoteMediaPreservesDestinationRestrictions verifies Fix 2:
// Remote DLNA media preserves SSRF/destination restrictions across playback,
// redirects, DNS rebinding, and HLS playlists, even when the origin is a private LAN host.
func TestWave5Lane16DLNARemoteMediaPreservesDestinationRestrictions(t *testing.T) {
	t.Run("dlnaReceiverOnReceive wraps private LAN URL and rejects IMDS", func(t *testing.T) {
		const gen = 1
		a := newApp()
		a.disableVideoOpen = true
		a.dlnaRecvRunning = true
		a.dlnaRecvGen = gen
		a.dlnaRecvActiveGen = gen
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.shutdown()
		})

		// IMDS / link-local URL must be rejected outright.
		a.dlnaReceiverOnReceive(gen)(dlna.ReceivedMedia{
			Action:   "SetAVTransportURI",
			MediaGen: 1,
			Title:    "IMDS",
			URL:      "http://169.254.169.254/latest/meta-data/",
		})
		if a.player.sessionActive || a.player.channel != nil {
			t.Fatalf("IMDS URL was accepted into player: active=%v ch=%v", a.player.sessionActive, a.player.channel)
		}

		// Private LAN URL must be routed through the loopback guard proxy with direct proxy flag.
		const lanURL = "http://192.168.1.50:8080/live.m3u8"
		a.dlnaReceiverOnReceive(gen)(dlna.ReceivedMedia{
			Action:   "SetAVTransportURI",
			MediaGen: 2,
			Title:    "LAN Stream",
			URL:      lanURL,
		})
		if a.player.channel == nil {
			t.Fatal("private LAN DLNA media did not open player channel")
		}
		gotURL := a.player.channel[model.KeyURL]
		if gotURL == lanURL || !strings.HasPrefix(gotURL, "http://127.0.0.1:") || !strings.Contains(gotURL, "/p/") {
			t.Fatalf("DLNA private LAN channel URL = %q, want loopback guard proxy URL", gotURL)
		}
		if a.player.channel[model.KeySourceDirectProxy] != "1" {
			t.Fatalf("KeySourceDirectProxy = %q, want 1", a.player.channel[model.KeySourceDirectProxy])
		}
		if a.dlnaLastReceivedURL != lanURL {
			t.Fatalf("dlnaLastReceivedURL = %q, want logical origin %q", a.dlnaLastReceivedURL, lanURL)
		}

		// Stop action tears down the active guard proxy.
		a.dlnaReceiverOnReceive(gen)(dlna.ReceivedMedia{
			Action:   "Stop",
			MediaGen: 3,
		})
		if cur := a.currentDLNAGuardProxyURL(gen, lanURL); cur != "" {
			t.Fatalf("guard proxy still active after Stop: %q", cur)
		}
	})

	t.Run("guard proxy blocks private LAN redirects, DNS rebinding, and HLS SSRF", func(t *testing.T) {
		var secretHits atomic.Int32
		secretSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			secretHits.Add(1)
			_, _ = io.WriteString(w, "TOP_SECRET")
		}))
		defer secretSrv.Close()

		lanOriginSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ok.mp4":
				w.Header().Set("Content-Type", "video/mp4")
				_, _ = io.WriteString(w, "LAN_OK_BYTES")
			case "/redirect-loopback":
				http.Redirect(w, r, secretSrv.URL+"/secret", http.StatusFound)
			case "/redirect-imds":
				http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
			case "/redirect-ipv6-loopback":
				http.Redirect(w, r, "http://[::1]:8080/secret", http.StatusFound)
			case "/redirect-rebind":
				http.Redirect(w, r, "http://rebind.example/secret", http.StatusFound)
			case "/bad.m3u8":
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:4,\n"+secretSrv.URL+"/seg.ts\n")
			case "/good.m3u8":
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:4,\nhttp://192.168.1.50:8080/ok.mp4\n")
			default:
				http.NotFound(w, r)
			}
		}))
		defer lanOriginSrv.Close()

		lanTargetAddr := lanOriginSrv.Listener.Addr().String()
		fakeDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if host == "192.168.1.50" {
				return (&net.Dialer{}).DialContext(ctx, network, lanTargetAddr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		fakeLookup := func(ctx context.Context, network, host string) ([]netip.Addr, error) {
			if host == "rebind.example" {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
			return nil, &net.DNSError{Err: "no such host", Name: host}
		}

		fetchViaGuard := func(rawURL string, allowPrivate bool) (int, string) {
			t.Helper()
			p, err := startDLNAGuardProxyWithPolicy(context.Background(), rawURL, allowPrivate, fakeDial, fakeLookup)
			if err != nil {
				t.Fatalf("startDLNAGuardProxyWithPolicy(%s): %v", rawURL, err)
			}
			defer p.stop()
			resp, err := http.Get(p.localURL)
			if err != nil {
				t.Fatalf("GET guard proxy (%s): %v", rawURL, err)
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(b)
		}

		// Allowed private LAN stream succeeds.
		if code, body := fetchViaGuard("http://192.168.1.50:8080/ok.mp4", true); code != http.StatusOK || body != "LAN_OK_BYTES" {
			t.Fatalf("private LAN stream = (%d, %q), want (200, LAN_OK_BYTES)", code, body)
		}
		// Redirects to loopback, IMDS, IPv6 loopback, DNS rebinding -> all blocked (403).
		for _, path := range []string{"/redirect-loopback", "/redirect-imds", "/redirect-ipv6-loopback", "/redirect-rebind", "/bad.m3u8"} {
			if code, body := fetchViaGuard("http://192.168.1.50:8080"+path, true); code != http.StatusForbidden {
				t.Errorf("%s status = %d (body=%q), want 403 Forbidden", path, code, body)
			}
		}
		if secretHits.Load() != 0 {
			t.Fatalf("loopback secret server was reached %d times, want 0", secretHits.Load())
		}
		// Valid private LAN HLS manifest is rewritten to loopback guard tokens and playable.
		p, err := startDLNAGuardProxyWithPolicy(context.Background(), "http://192.168.1.50:8080/good.m3u8", true, fakeDial, fakeLookup)
		if err != nil {
			t.Fatalf("startDLNAGuardProxyWithPolicy good.m3u8: %v", err)
		}
		defer p.stop()
		resp, err := http.Get(p.localURL)
		if err != nil {
			t.Fatalf("GET good.m3u8: %v", err)
		}
		manifestBytes, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(manifestBytes), "http://127.0.0.1:") {
			t.Fatalf("good.m3u8 = (%d, %q), want 200 with rewritten loopback proxy URI", resp.StatusCode, string(manifestBytes))
		}
		// Public initial origin must also block redirects to private LAN.
		if _, err := startDLNAGuardProxyWithPolicy(context.Background(), "http://192.168.1.50:8080/ok.mp4", false, fakeDial, fakeLookup); err == nil {
			t.Fatal("public policy unexpectedly accepted private LAN URL")
		}
	})
}

// TestWave5Lane16XtreamDirectSourceCrossOriginNoCredentialLeak verifies Fix 3:
// resolveChannelHeaders does not attach portal-scoped Authorization/Cookie/Referer/
// custom credential headers to an Xtream direct_source URL on a different origin.
func TestWave5Lane16XtreamDirectSourceCrossOriginNoCredentialLeak(t *testing.T) {
	a := newApp()
	cfg := &model.Config{
		ID:        "xt-1",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "https://portal.example.com:8443",
		Username:  "alice",
		Password:  "secret",
		Headers: map[string]string{
			"Authorization":       "Bearer portal-token",
			"Proxy-Authorization": "Basic cG9ydGFs",
			"Cookie":              "sid=portal-session",
			"Referer":             "https://portal.example.com/",
			"X-API-Key":           "portal-api-key",
			"User-Agent":          "PortalUA/2.0",
			"Accept-Language":     "en-US",
		},
	}

	// Same-origin stream keeps portal credentials.
	sameOriginCh := model.Channel{
		model.KeyName:     "Same Origin",
		model.KeyURL:      "https://portal.example.com:8443/live/alice/secret/101.m3u8",
		model.KeyStreamID: "101",
	}
	ua, ref, hdrs := a.resolveChannelHeaders(cfg, sameOriginCh)
	if ua != "PortalUA/2.0" || ref != "https://portal.example.com/" ||
		hdrs["Authorization"] != "Bearer portal-token" || hdrs["Cookie"] != "sid=portal-session" {
		t.Fatalf("same-origin Xtream lost portal headers: ua=%q ref=%q hdrs=%v", ua, ref, hdrs)
	}

	// Cross-origin direct_source (different host, scheme downgrade, different port) must strip credentials.
	for _, tc := range []struct {
		name string
		url  string
	}{
		{"different host", "https://cdn.thirdparty.example/stream/101.m3u8"},
		{"scheme downgrade", "http://portal.example.com:8443/live/alice/secret/101.m3u8"},
		{"different port", "https://portal.example.com:9443/live/alice/secret/101.m3u8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := model.Channel{
				model.KeyName:     "Direct Source",
				model.KeyURL:      tc.url,
				model.KeyStreamID: "101",
			}
			ua, ref, hdrs := a.resolveChannelHeaders(cfg, ch)
			if ua != "PortalUA/2.0" || hdrs["Accept-Language"] != "en-US" {
				t.Errorf("safe headers dropped: ua=%q hdrs=%v", ua, hdrs)
			}
			if ref != "" {
				t.Errorf("portal Referer leaked to cross-origin direct_source: %q", ref)
			}
			for _, forbidden := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Referer", "X-API-Key"} {
				if v := hdrs[forbidden]; v != "" {
					t.Errorf("portal header %s=%q leaked to cross-origin direct_source %s", forbidden, v, tc.url)
				}
			}
		})
	}

	// Regular remote M3U subscription still applies config headers to CDN channels.
	remoteCfg := &model.Config{
		ID:        "rem-1",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://sub.example.com/playlist.m3u",
		Headers:   map[string]string{"Authorization": "Bearer sub-token", "Cookie": "c=1"},
	}
	cdnCh := model.Channel{model.KeyName: "CDN", model.KeyURL: "https://media.cdn.example/ch.m3u8"}
	_, _, remoteHdrs := a.resolveChannelHeaders(remoteCfg, cdnCh)
	if remoteHdrs["Authorization"] != "Bearer sub-token" || remoteHdrs["Cookie"] != "c=1" {
		t.Fatalf("remote subscription headers unexpectedly stripped: %v", remoteHdrs)
	}
}

// TestWave5Lane16StoreRestorePendingRejectsCheckpointAndHistoryWrites verifies Fix 4:
// While storeRestorePending is set during backup restore (commit→reload gap),
// stale history, playback checkpoint, and proxy writes cannot clobber the restored database.
func TestWave5Lane16StoreRestorePendingRejectsCheckpointAndHistoryWrites(t *testing.T) {
	st := openMemoryStore(t)
	restoredCh := model.Channel{
		model.KeyEntryID: "ent-1",
		model.KeyName:    "Restored Channel",
		model.KeyURL:     "https://example.test/restored.m3u8",
	}
	restoredCh.EnsureKey()
	cfg := &model.Config{
		ID:       "cfg-restore",
		Title:    "Restore Config",
		Type:     model.ConfigTypeBlank,
		Selected: true,
		Channels: []model.Channel{restoredCh},
		LastPlay: restoredCh.Clone(),
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordRecentlyPlayed(cfg.ID, restoredCh, 10); err != nil {
		t.Fatal(err)
	}
	const progID = "net:https://example.test/vod.mp4"
	if err := st.SavePlaybackProgress(model.PlaybackProgress{
		ID:          progID,
		Kind:        "network",
		PositionSec: 42,
		DurationSec: 300,
		UpdatedAt:   time.Unix(1_700_000_000, 0),
	}); err != nil {
		t.Fatal(err)
	}

	backupBytes, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(t.TempDir(), "backup.json")
	if err := os.WriteFile(backupPath, backupBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Mutate live DB after backup so restore has something real to roll back.
	staleCh := model.Channel{
		model.KeyEntryID: "ent-stale",
		model.KeyName:    "Stale Pre-Restore",
		model.KeyURL:     "https://example.test/stale.m3u8",
	}
	staleCh.EnsureKey()
	if err := st.RecordRecentlyPlayed(cfg.ID, staleCh, 10); err != nil {
		t.Fatal(err)
	}
	if err := st.SavePlaybackProgress(model.PlaybackProgress{
		ID:          progID,
		Kind:        "network",
		PositionSec: 99,
		DurationSec: 300,
		UpdatedAt:   time.Unix(1_700_000_100, 0),
	}); err != nil {
		t.Fatal(err)
	}

	a := newAppWithStore(st)
	jobs := make(chan func(), 16)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	t.Cleanup(func() {
		a.storeRestorePending.Store(false)
		a.shutdown()
	})

	a.backupBusy = true
	a.importBackupFromPathAsync(st, backupPath, store.BackupRestoreReplace, "English")

	// Hold the UI apply callback right in the commit→reload gap (storeRestorePending == true).
	var apply func()
	select {
	case apply = <-jobs:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for restore apply callback")
	}
	if !a.storeRestorePending.Load() {
		t.Fatal("storeRestorePending was not set during commit→reload gap")
	}

	// 1. Stale recordRecentlyPlayed during the gap must be rejected.
	a.recordRecentlyPlayed(cfg.ID, staleCh)
	recent, err := st.ListRecentlyPlayed(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 1 || recent[0].Channel.URL() != restoredCh.URL() {
		t.Fatalf("gap recordRecentlyPlayed clobbered restored history: %+v", recent)
	}
	savedCfg, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if savedCfg.LastPlay.URL() != restoredCh.URL() {
		t.Fatalf("gap recordRecentlyPlayed clobbered LastPlay: got %q, want %q", savedCfg.LastPlay.URL(), restoredCh.URL())
	}

	// 2. Stale playback checkpoint written during the gap must not survive applyRestoredBackupState.
	a.persistPlaybackProgress(model.PlaybackProgress{
		ID:          progID,
		Kind:        "network",
		PositionSec: 250,
		DurationSec: 300,
		UpdatedAt:   time.Unix(1_700_000_200, 0),
	})
	a.persistPlaybackProgress(model.PlaybackProgress{
		ID:          "net:https://example.test/stale-extra.mp4",
		Kind:        "network",
		PositionSec: 77,
		DurationSec: 300,
		UpdatedAt:   time.Unix(1_700_000_200, 0),
	})
	// Wait briefly for the async drain goroutine to settle before apply runs.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		playerProgressMu.Lock()
		empty := playerProgressWriters[a] == nil
		playerProgressMu.Unlock()
		if empty {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 3. Stale saveUserProxyForm during the gap must be rejected.
	a.proxyFormName = "Gap Proxy"
	a.proxyFormType = "HTTP"
	a.proxyFormHost = "127.0.0.1"
	a.proxyFormPort = "7890"
	a.saveUserProxyForm()
	if proxies, pErr := st.ListUserProxies(); pErr != nil || len(proxies) != 0 {
		t.Fatalf("gap saveUserProxyForm wrote into restored store: %+v err=%v", proxies, pErr)
	}

	// Deliver UI apply callback: reconciles checkpoints and clears storeRestorePending.
	apply()
	if a.storeRestorePending.Load() {
		t.Fatal("storeRestorePending remained set after apply")
	}
	gotProg, ok, err := st.GetPlaybackProgress(progID)
	if err != nil || !ok || gotProg.PositionSec != 42 {
		t.Fatalf("restored playback progress = (%+v, ok=%v, err=%v), want PositionSec=42", gotProg, ok, err)
	}
	if extraProg, extraOk, _ := st.GetPlaybackProgress("net:https://example.test/stale-extra.mp4"); extraOk {
		t.Fatalf("stale gap checkpoint survived restore: %+v", extraProg)
	}
}

// TestWave5Lane16EPGReloadResetsSelectedDay verifies Fix 5:
// reloadLiveSettingsEPG clears stale epgSelectedDay and epgSelectedDate so
// yesterday does not stay selected after EPG settings change or reload.
func TestWave5Lane16EPGReloadResetsSelectedDay(t *testing.T) {
	a := newApp()
	t.Cleanup(a.clearPlayerExtra)
	yesterday := time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)
	a.player.epgSelectedDay = "2026-01-01"
	a.playerExtra().epgSelectedDate = yesterday
	a.playerExtra().epgSourcesDIYPAvailable = true
	a.playerExtra().epgRouteUsedDIYP = true

	a.reloadLiveSettingsEPG()

	if a.player.epgSelectedDay != "" {
		t.Fatalf("epgSelectedDay = %q after reload, want empty", a.player.epgSelectedDay)
	}
	if !a.playerExtra().epgSelectedDate.IsZero() {
		t.Fatalf("epgSelectedDate = %v after reload, want zero", a.playerExtra().epgSelectedDate)
	}
}

// TestWave5Lane16SettingsDecoderOrEngineChangeClearsNativeFallback verifies Fix 6:
// Changing hardware decode or playback engine settings in Settings (or via reset /
// backup restore) clears nativeFallbackToRelay on both the main player and split slots.
func TestWave5Lane16SettingsDecoderOrEngineChangeClearsNativeFallback(t *testing.T) {
	t.Run("settings toggle hardware decode clears fallback", func(t *testing.T) {
		a := newApp()
		t.Cleanup(a.clearPlayerExtra)
		t.Cleanup(func() { splitStates.Delete(a) })
		a.settingsCategoryID = "advanced"
		a.player.nativeFallbackToRelay = true
		a.player.triedEnhancedFallback = true
		s := a.splitState()
		s.slots[0].nativeFallbackToRelay = true
		s.slots[0].triedAltEngine = true

		view := ui.NewTester(a.settingsWindowView, 1000, 1200)
		beforeHW := a.settings.hardwareDecode
		wave8LaneAClick(t, view, "硬件解码")
		if a.settings.hardwareDecode == beforeHW {
			t.Fatal("hardwareDecode toggle did not change")
		}
		if a.player.nativeFallbackToRelay || a.player.triedEnhancedFallback {
			t.Fatalf("player fallback state was not cleared: nativeFallback=%v enhanced=%v",
				a.player.nativeFallbackToRelay, a.player.triedEnhancedFallback)
		}
		if s.slots[0].nativeFallbackToRelay || s.slots[0].triedAltEngine {
			t.Fatalf("split slot fallback state was not cleared: nativeFallback=%v alt=%v",
				s.slots[0].nativeFallbackToRelay, s.slots[0].triedAltEngine)
		}
	})

	t.Run("reset settings clears fallback when decoder differs from default", func(t *testing.T) {
		a := newApp()
		t.Cleanup(a.clearPlayerExtra)
		t.Cleanup(func() { splitStates.Delete(a) })
		a.settings.hardwareDecode = !defaultUISettings().hardwareDecode
		a.player.nativeFallbackToRelay = true
		s := a.splitState()
		s.slots[0].nativeFallbackToRelay = true

		a.performResetSettings()

		if a.player.nativeFallbackToRelay || s.slots[0].nativeFallbackToRelay {
			t.Fatalf("reset settings left nativeFallbackToRelay set: player=%v split=%v",
				a.player.nativeFallbackToRelay, s.slots[0].nativeFallbackToRelay)
		}
	})

	t.Run("backup restore clears fallback when engine changes", func(t *testing.T) {
		st := openMemoryStore(t)
		a := newAppWithStore(st)
		t.Cleanup(a.clearPlayerExtra)
		t.Cleanup(a.shutdown)
		a.settings.defaultPlayer = "系统播放器"
		if err := a.persistUIState(); err != nil {
			t.Fatal(err)
		}
		raw, err := st.ExportBackup()
		if err != nil {
			t.Fatal(err)
		}
		a.settings.defaultPlayer = "自动 1"
		a.player.nativeFallbackToRelay = true

		sum, err := a.restoreBackup(st, raw, store.BackupRestoreReplace)
		if err != nil {
			t.Fatal(err)
		}
		a.applyRestoredBackupState(store.BackupRestoreReplace, sum)
		if a.player.nativeFallbackToRelay {
			t.Fatal("backup restore changing defaultPlayer left nativeFallbackToRelay set")
		}
	})
}

// TestWave5Lane16DeepLinkPreservesUnsavedAddConfigDraft verifies Fix 7:
// Incoming subscription deep links preserve an unsaved Add Config draft while
// still allowing untouched deep-link prefills or empty forms to be replaced.
func TestWave5Lane16DeepLinkPreservesUnsavedAddConfigDraft(t *testing.T) {
	a := newApp()
	t.Cleanup(func() {
		a.closeAddConfigModal()
		a.shutdown()
	})

	// 1. User opens Add Config and types an unsaved draft -> incoming links must NOT clobber it.
	a.openAddConfigModal(0)
	a.formTitle = "My Draft Title"
	a.formURL = "https://draft.example.test/list.m3u"
	gen := a.addModalGen

	a.handleDeepLink("aptv://add?url=https://incoming.example.test/override.m3u&title=Incoming")
	if a.addModalGen != gen || a.formTitle != "My Draft Title" || a.formURL != "https://draft.example.test/list.m3u" {
		t.Fatalf("incoming add deep link clobbered unsaved draft: gen=%d title=%q url=%q", a.addModalGen, a.formTitle, a.formURL)
	}
	a.handleDeepLink("aptv://xtream?url=http://xt.example.test:8080&username=u&password=p&title=XT")
	if a.addModalGen != gen || a.addTabIndex != 0 || a.formTitle != "My Draft Title" {
		t.Fatalf("incoming xtream deep link clobbered unsaved draft: tab=%d title=%q", a.addTabIndex, a.formTitle)
	}

	// 2. Empty open form accepts an incoming deep link, and an untouched deep-link prefill can be replaced.
	a.openAddConfigModal(0)
	a.handleDeepLink("aptv://add?url=https://first.example.test/1.m3u&title=First")
	if a.formURL != "https://first.example.test/1.m3u" || a.formTitle != "First" {
		t.Fatalf("empty form rejected first deep link: title=%q url=%q", a.formTitle, a.formURL)
	}
	a.handleDeepLink("aptv://add?url=https://second.example.test/2.m3u&title=Second")
	if a.formURL != "https://second.example.test/2.m3u" || a.formTitle != "Second" {
		t.Fatalf("untouched deep-link prefill was not replaced: title=%q url=%q", a.formTitle, a.formURL)
	}

	// 3. Once the user edits the prefilled form, a subsequent deep link must preserve their edits.
	a.formTitle = "Edited Second"
	editedGen := a.addModalGen
	a.handleDeepLink("aptv://add?url=https://third.example.test/3.m3u&title=Third")
	if a.addModalGen != editedGen || a.formTitle != "Edited Second" || a.formURL != "https://second.example.test/2.m3u" {
		t.Fatalf("third deep link clobbered user-edited prefill: title=%q url=%q", a.formTitle, a.formURL)
	}
}

// TestWave5Lane16RecentlyPlayedResolvesCurrentSourceByConfigAndEntryID verifies Fix 8:
// Launching a channel from Recently Played resolves the live channel entry by
// configID + entryID so updated subscription URLs/headers are used.
func TestWave5Lane16RecentlyPlayedResolvesCurrentSourceByConfigAndEntryID(t *testing.T) {
	a := newApp()
	a.disableVideoOpen = true
	t.Cleanup(func() {
		pagesExtraByApp.Delete(a)
		a.shutdown()
	})

	oldCh := model.Channel{
		model.KeyEntryID:    "ent-live-1",
		model.KeyName:       "CCTV-1",
		model.KeyURL:        "https://old.cdn.example/cctv1.m3u8",
		model.KeyHTTPHeader: "X-Token: old",
	}
	oldCh.EnsureKey()

	newCh := model.Channel{
		model.KeyEntryID:    "ent-live-1",
		model.KeyName:       "CCTV-1",
		model.KeyURL:        "https://fresh.cdn.example/cctv1.m3u8",
		model.KeyHTTPHeader: "X-Token: fresh",
	}
	newCh.EnsureKey()

	cfg := &model.Config{
		ID:       "sub-1",
		Title:    "Subscription",
		Type:     model.ConfigTypeRemote,
		Selected: true,
		Channels: []model.Channel{newCh},
	}
	a.setConfigs([]*model.Config{cfg})
	rec := model.RecentlyPlay{
		Key:      oldCh.Key(),
		ConfigID: cfg.ID,
		Channel:  oldCh,
	}
	a.recentPlayed = []model.RecentlyPlay{rec}

	resolved := a.resolveRecentChannel(rec)
	if resolved.URL() != newCh.URL() || resolved[model.KeyHTTPHeader] != "X-Token: fresh" {
		t.Fatalf("resolveRecentChannel = %+v, want updated URL %q and header", resolved, newCh.URL())
	}

	// Clicking the Recently Played pill launches the resolved current channel URL.
	view := ui.NewTester(func(c *ui.Context) {
		a.renderRecentlyPlayedStrip(c, lobeTokens(c))
	}, 900, 120)
	if err := view.Click("CCTV-1"); err != nil {
		t.Fatalf("click recently played pill: %v", err)
	}
	if a.player.channel == nil || a.player.channel.URL() != newCh.URL() {
		t.Fatalf("launched recent channel = %+v, want updated URL %q", a.player.channel, newCh.URL())
	}

	// Detached Xtream snapshot (edited to a different portal) must keep its snapshot.
	xtCfg := &model.Config{
		ID:        "xt-edited",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "https://new-portal.example",
		Username:  "newuser",
		Password:  "newpass",
		Channels: []model.Channel{{
			model.KeyEntryID: "sid:10",
			model.KeyURL:     "https://new-portal.example/live/newuser/newpass/10.m3u8",
		}},
	}
	a.setConfigs([]*model.Config{cfg, xtCfg})
	detachedRec := model.RecentlyPlay{
		Key:      "old-xt",
		ConfigID: xtCfg.ID,
		Channel: model.Channel{
			model.KeyEntryID:      "sid:10",
			model.KeyName:         "Old Portal Ch",
			model.KeyURL:          "https://old-portal.example/live/olduser/oldpass/10.m3u8",
			model.KeyXtreamServer: "https://old-portal.example",
			model.KeyXtreamUser:   "olduser",
			model.KeyXtreamPass:   "oldpass",
		},
	}
	if got := a.resolveRecentChannel(detachedRec); got.URL() != detachedRec.Channel.URL() {
		t.Fatalf("detached snapshot unexpectedly resolved to new portal: %q", got.URL())
	}
}

// TestWave5Lane16AddChannelModalDisablesEditsDuringAsyncSave verifies Fix 9:
// While Add Channel async save is in flight, form edits, tab switches, dismiss,
// and duplicate submissions are disabled.
func TestWave5Lane16AddChannelModalDisablesEditsDuringAsyncSave(t *testing.T) {
	st := openMemoryStore(t)
	cfg := &model.Config{ID: "local-1", Title: "Local", Type: model.ConfigTypeBlank, Selected: true}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	a := newAppWithStore(st)
	a.enableAutoProbes = true
	jobs := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			close(release)
		}
	}
	t.Cleanup(func() {
		releaseOnce()
		a.shutdown()
	})
	a.testBeforeStoreWrite = func() {
		started <- struct{}{}
		<-release
	}

	a.openAddChannelModal(cfg.ID)
	a.chFormURL = "https://example.test/initial.m3u8"
	a.chFormName = "Initial Channel"
	a.submitSingleChannel()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("async add channel save did not start")
	}
	if !a.addChannelModalWriteInFlight() {
		t.Fatal("addChannelModalWriteInFlight = false while save is blocked")
	}

	view := ui.NewTester(func(c *ui.Context) {
		a.renderAddChannelModal(c)
	}, 900, 700)
	view.Frame()

	// Attempt to switch tabs, click submit, click cancel, or press Escape while write is in flight.
	_ = view.Click("多个频道")
	if a.channelModalTab != 0 {
		t.Fatalf("tab changed to %d while async save in flight", a.channelModalTab)
	}
	_ = view.Click("保存频道")
	view.Key(ui.Cmd, ui.KeyEnter)
	_ = view.Click("取消")
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if !a.channelModalOpen {
		t.Fatal("modal closed while async save was in flight")
	}
	// Attempt to type into the URL field while disabled.
	_ = view.Click("http:// / rtsp:// / rtmp:// / rtp://")
	view.Type("mutated")
	view.Frame()
	if a.chFormURL != "https://example.test/initial.m3u8" {
		t.Fatalf("chFormURL mutated during async save: %q", a.chFormURL)
	}

	// No duplicate worker started.
	select {
	case <-started:
		t.Fatal("duplicate submit started a second worker")
	default:
	}

	releaseOnce()
	select {
	case fn := <-jobs:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("async add channel completion never arrived")
	}
	if a.channelModalOpen || a.addChannelModalWriteInFlight() {
		t.Fatalf("modal did not close cleanly after completion: open=%v writing=%v",
			a.channelModalOpen, a.addChannelModalWriteInFlight())
	}
	saved, err := st.GetConfig(cfg.ID)
	if err != nil || len(saved.Channels) != 1 || saved.Channels[0].URL() != "https://example.test/initial.m3u8" {
		t.Fatalf("saved channels = %+v, err=%v", saved.Channels, err)
	}
}

// TestWave5Lane16LocalizationAndSettingsShortcutParity verifies Fix 10 (Audit P #7, #8, #9, #11):
// - Backup import validation errors are localized across all 13 locales
// - EPG URL validation error is localized across all 13 locales
// - Category Manager errors (including named not-found) are localized across all 13 locales
// - Settings window Cmd+\ / Cmd+Alt+S toggles the sidebar matching toggleShortcutHint()
func TestWave5Lane16LocalizationAndSettingsShortcutParity(t *testing.T) {
	nonHanLangs := []i18n.Lang{
		i18n.LangEn, i18n.LangJa, i18n.LangDe, i18n.LangEs, i18n.LangPt,
		i18n.LangRu, i18n.LangAr, i18n.LangTh, i18n.LangTr, i18n.LangVi,
	}

	// Audit P #7: Backup import error localization.
	t.Run("backup import errors localized", func(t *testing.T) {
		sampleErrs := []error{
			store.ErrBackupTooLarge,
			&testStaticErr{"不支持的备份版本：99"},
			&testStaticErr{"备份文件必须是 JSON 对象"},
			&testStaticErr{"备份 JSON 嵌套超出上限"},
			&testStaticErr{"备份设置 customProxyAddr 主机无效"},
		}
		for _, opt := range i18n.SupportedLanguages() {
			for _, err := range sampleErrs {
				got := backupImportErrorText(opt.SettingValue, err)
				if strings.TrimSpace(got) == "" {
					t.Errorf("backupImportErrorText(%s, %v) returned empty string", opt.Code, err)
				}
				if opt.Code != i18n.LangZhHans && opt.Code != i18n.LangZhHant && opt.Code != i18n.LangZhHK && opt.Code != i18n.LangJa {
					if containsHanRune(got) {
						t.Errorf("backupImportErrorText(%s, %v) leaked Han characters: %q", opt.Code, err, got)
					}
				}
			}
		}

		// End-to-end async backup import with invalid JSON in English posts localized notice.
		st := openMemoryStore(t)
		a := newAppWithStore(st)
		jobs := make(chan func(), 4)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
		t.Cleanup(a.shutdown)
		badPath := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(badPath, []byte("{bad-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		a.backupBusy = true
		a.importBackupFromPathAsync(st, badPath, store.BackupRestoreMerge, "English")
		select {
		case fn := <-jobs:
			fn()
		case <-time.After(5 * time.Second):
			t.Fatal("backup import error callback never arrived")
		}
		if len(a.pendingToasts) == 0 {
			t.Fatal("expected error toast for corrupt backup")
		}
		title := a.pendingToasts[len(a.pendingToasts)-1].Title
		if !strings.HasPrefix(title, "Failed to restore backup: ") || containsHanRune(title) {
			t.Fatalf("English backup error toast not cleanly localized: %q", title)
		}
	})

	// Audit P #8: EPG URL validation error localized in all 13 locales.
	t.Run("EPG URL validation error localized", func(t *testing.T) {
		key := validateOptionalEPGURL("ftp://bad.example/epg.xml")
		if key != "请输入有效的 http:// 或 https:// 地址" {
			t.Fatalf("validateOptionalEPGURL key = %q", key)
		}
		for _, opt := range i18n.SupportedLanguages() {
			got := i18n.T(opt.SettingValue, key)
			if strings.TrimSpace(got) == "" {
				t.Errorf("%s: empty EPG validation translation", opt.Code)
			}
			if opt.Code != i18n.LangZhHans && got == key {
				t.Errorf("%s: EPG validation error untranslated: %q", opt.Code, got)
			}
		}
	})

	// Audit P #9: Category Manager error messages localized in all 13 locales.
	t.Run("Category Manager errors localized", func(t *testing.T) {
		errs := []error{
			ErrCategoryEmptyName,
			ErrCategoryDuplicateName,
			ErrCategoryInvalidSeparator,
			ErrCategoryProtected,
			ErrCategoryNotFound,
			&ChannelCategoryMutationError{Kind: CategoryErrNotFound, Category: "Sports"},
			&ChannelCategoryMutationError{Kind: 999},
		}
		for _, opt := range i18n.SupportedLanguages() {
			for _, err := range errs {
				got := categoryMutationErrorText(opt.SettingValue, err)
				if strings.TrimSpace(got) == "" {
					t.Errorf("%s: empty category error for %v", opt.Code, err)
				}
				if opt.Code != i18n.LangZhHans && opt.Code != i18n.LangZhHant && opt.Code != i18n.LangZhHK && opt.Code != i18n.LangJa {
					if containsHanRune(got) {
						t.Errorf("%s: category error for %v leaked Han characters: %q", opt.Code, err, got)
					}
				}
			}
		}
		for _, code := range nonHanLangs {
			got := categoryMutationErrorText(string(code), &ChannelCategoryMutationError{Kind: CategoryErrNotFound, Category: "Sports"})
			if !strings.Contains(got, "Sports") {
				t.Errorf("%s: named not-found error dropped category name: %q", code, got)
			}
		}
	})

	// Audit P #11: Settings window Cmd+\ and Cmd+Alt+S toggle sidebar matching hint.
	t.Run("Settings window sidebar shortcut parity", func(t *testing.T) {
		a := newApp()
		a.settingsCategoryID = "general"
		t.Cleanup(a.clearPlayerExtra)
		view := ui.NewTester(a.settingsWindowView, 1000, 900)
		view.Frame()

		hintFound := false
		for _, txt := range view.Texts() {
			if txt == toggleShortcutHint() {
				hintFound = true
				break
			}
		}
		if !hintFound {
			t.Fatalf("Settings window did not display toggleShortcutHint() %q", toggleShortcutHint())
		}

		// Cmd+\ collapses and expands sidebar in Settings window.
		view.Key(ui.Cmd, ui.KeyBackslash)
		view.Frame()
		if !a.collapsed {
			t.Fatal("Cmd+\\ in Settings window did not collapse sidebar")
		}
		view.Key(ui.Cmd, ui.KeyBackslash)
		view.Frame()
		if a.collapsed {
			t.Fatal("second Cmd+\\ in Settings window did not expand sidebar")
		}

		// Cmd+Alt+S also toggles sidebar in Settings window.
		view.Key(ui.Cmd|ui.Alt, ui.KeyS)
		view.Frame()
		if !a.collapsed {
			t.Fatal("Cmd+Alt+S in Settings window did not collapse sidebar")
		}
	})
}

type testStaticErr struct{ msg string }

func (e *testStaticErr) Error() string { return e.msg }

// TestWave5Lane16XtreamMaterializedSnapshotCrossOriginNoCredentialLeak verifies
// P1-1: the Xtream cross-origin credential filter also covers channel-level
// headers materialized by SnapshotChannelWithSource onto Favorites / detached
// Recently Played snapshots (cfg == nil) and Merge-config members, including the
// dedicated KeyHTTPReferrer credential.
func TestWave5Lane16XtreamMaterializedSnapshotCrossOriginNoCredentialLeak(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)

	const materialized = "Authorization: Bearer portal-token\nCookie: session=1\nX-API-Key: key-1\nAccept-Language: en-US"
	credentialKeys := []string{"Authorization", "Proxy-Authorization", "Cookie", "Referer", "X-API-Key"}

	// A favorite snapshot materializes the portal origin and credentials onto the
	// channel and is played with cfg == nil.
	favCross := model.Channel{
		model.KeyName:         "Fav Cross",
		model.KeyURL:          "https://cdn.thirdparty.example/fav.m3u8",
		model.KeyXtreamServer: "https://portal.example.com:8443",
		model.KeyXtreamUser:   "alice",
		model.KeyXtreamPass:   "secret",
		model.KeyHTTPHeader:   materialized,
		model.KeyHTTPReferrer: "https://portal.example.com/",
	}
	ua, ref, hdrs := a.resolveChannelHeaders(nil, favCross)
	if ua == "" || hdrs["Accept-Language"] != "en-US" {
		t.Fatalf("safe headers dropped for favorite snapshot: ua=%q hdrs=%v", ua, hdrs)
	}
	if ref != "" {
		t.Fatalf("materialized Referer leaked to cross-origin favorite: %q", ref)
	}
	for _, key := range credentialKeys {
		if v := hdrs[key]; v != "" {
			t.Fatalf("materialized %s=%q leaked to cross-origin favorite %s", key, v, favCross.URL())
		}
	}

	// The same snapshot on the portal origin keeps its credentials.
	favSame := favCross.Clone()
	favSame[model.KeyURL] = "https://portal.example.com:8443/live/alice/secret/7.m3u8"
	_, ref, hdrs = a.resolveChannelHeaders(nil, favSame)
	if ref != "https://portal.example.com/" || hdrs["Authorization"] == "" || hdrs["Cookie"] == "" || hdrs["X-API-Key"] == "" || hdrs["Referer"] == "" {
		t.Fatalf("same-origin favorite lost materialized credentials: ref=%q hdrs=%v", ref, hdrs)
	}

	// A Merge-config member carries KeyMergeSourceID but may not carry
	// KeyXtreamServer; the portal must still be derived from the member config.
	member := &model.Config{
		ID:        "xtm-member-1",
		Title:     "XT Member",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "https://portal.example.com:8443",
		Username:  "alice",
		Password:  "secret",
		Selected:  true,
	}
	mergeCfg := &model.Config{
		ID:             "merge-1",
		Title:          "Merge",
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: []string{member.ID},
		Selected:       true,
	}
	a.setConfigs([]*model.Config{member, mergeCfg})

	mergeCross := model.Channel{
		model.KeyName:          "Merge Cross",
		model.KeyURL:           "https://cdn.thirdparty.example/merge.m3u8",
		model.KeyMergeSourceID: member.ID,
		model.KeyXtreamUser:    "alice",
		model.KeyXtreamPass:    "secret",
		model.KeyHTTPHeader:    materialized,
		model.KeyHTTPReferrer:  "https://portal.example.com/",
	}
	_, ref, hdrs = a.resolveChannelHeaders(mergeCfg, mergeCross)
	if ref != "" {
		t.Fatalf("merge-member Referer leaked cross-origin: %q", ref)
	}
	for _, key := range credentialKeys {
		if v := hdrs[key]; v != "" {
			t.Fatalf("merge-member %s=%q leaked cross-origin to %s", key, v, mergeCross.URL())
		}
	}
	if hdrs["Accept-Language"] != "en-US" {
		t.Fatalf("merge-member safe header dropped: %v", hdrs)
	}

	mergeSame := mergeCross.Clone()
	mergeSame[model.KeyURL] = "https://portal.example.com:8443/live/alice/secret/8.m3u8"
	_, _, hdrs = a.resolveChannelHeaders(mergeCfg, mergeSame)
	if hdrs["Authorization"] == "" || hdrs["Cookie"] == "" {
		t.Fatalf("same-origin merge member lost credentials: %v", hdrs)
	}
}

// TestWave5Lane16DLNAGuardedCastTransportControls verifies P1-2: a cast routed
// through the loopback destination guard still honors Pause, Volume, Mute, Seek,
// and Play resume, because the player's active URL is the guard URL while the
// receiver's last accepted URL is the raw renderer URL.
func TestWave5Lane16DLNAGuardedCastTransportControls(t *testing.T) {
	const gen = 7
	const rawURL = "http://192.168.1.50:8080/live.m3u8"
	const guardURL = "http://127.0.0.1:45678/p/tok123.m3u8"
	const mediaGen = 11

	a := newApp()
	a.disableVideoOpen = true
	a.dlnaRecvRunning = true
	a.dlnaRecvGen = gen
	a.dlnaRecvActiveGen = gen
	a.dlnaLastReceivedURL = rawURL
	a.player.isDLNAReceived = true
	a.player.sessionActive = true
	a.player.playing = true
	a.player.dlnaMediaGen = mediaGen
	a.dlnaActiveMediaGen = mediaGen
	a.player.channel = model.Channel{model.KeyURL: guardURL}
	a.player.activeRoute = 0
	dlnaGuardProxies.Store(a, &dlnaGuardProxy{gen: gen, originURL: rawURL, localURL: guardURL})
	t.Cleanup(func() {
		a.stopDLNAGuardProxy()
		a.shutdown()
	})

	if !a.isCurrentDLNAReceivedOrGuardedMedia() {
		t.Fatal("guard-proxied cast is not recognized as current DLNA media")
	}
	recv := a.dlnaReceiverOnReceive(gen)

	// Pause
	recv(dlna.ReceivedMedia{Action: "Pause", MediaGen: mediaGen})
	if a.player.playing {
		t.Fatal("Pause did not pause a guard-proxied cast")
	}
	a.player.playing = true

	// Volume
	recv(dlna.ReceivedMedia{Action: "SetVolume", MediaGen: mediaGen, Volume: 35})
	if math.Abs(a.player.volume-0.35) > 1e-6 {
		t.Fatalf("SetVolume left volume %.4f, want 0.35", a.player.volume)
	}

	// Mute
	recv(dlna.ReceivedMedia{Action: "SetMute", MediaGen: mediaGen, Muted: true})
	if !a.player.muted {
		t.Fatal("SetMute did not mute a guard-proxied cast")
	}

	// Seek
	recv(dlna.ReceivedMedia{Action: "Seek", MediaGen: mediaGen, Position: 5 * time.Second})
	if a.dlnaPendingSeek == nil || *a.dlnaPendingSeek != 5*time.Second {
		t.Fatalf("Seek did not queue the DLNA position: %v", a.dlnaPendingSeek)
	}
	if a.player.pendingSeek == nil || a.player.pendingSeek.target != 5*time.Second {
		t.Fatalf("Seek did not reach the player: %v", a.player.pendingSeek)
	}

	// Play resume fast path (empty URL means "the media already loaded").
	a.player.loading = true
	recv(dlna.ReceivedMedia{Action: "Play", MediaGen: mediaGen})
	if !a.player.playing {
		t.Fatal("Play did not resume a paused guard-proxied cast")
	}
}

// TestWave5Lane16RecentlyPlayedRecordsRawDLNAGuardOrigin verifies P2-1:
// Recently Played records the renderer's raw URL, never the transient loopback
// /p/<token> guard URL that dies with the proxy.
func TestWave5Lane16RecentlyPlayedRecordsRawDLNAGuardOrigin(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.disableVideoOpen = true
	t.Cleanup(func() {
		a.stopDLNAGuardProxy()
		a.shutdown()
	})

	const rawURL = "http://192.168.1.50:8080/live.m3u8"
	const guardURL = "http://127.0.0.1:54321/p/tok12.m3u8"
	a.dlnaLastReceivedURL = rawURL
	dlnaGuardProxies.Store(a, &dlnaGuardProxy{originURL: rawURL, localURL: guardURL})

	ch := model.Channel{
		model.KeyName:              "投屏内容",
		model.KeyURL:               guardURL,
		model.KeyGroupTitle:        "DLNA 接收",
		model.KeySourceDirectProxy: "1",
	}
	ch.EnsureKey()
	a.recordRecentlyPlayed("", ch)

	list, err := st.ListRecentlyPlayed(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Channel.URL() != rawURL {
		t.Fatalf("Recently Played = %+v, want the raw renderer URL %q", list, rawURL)
	}

	// After the proxy stops the map entry is gone, but the guard URL shape plus the
	// receiver's last accepted URL still sanitizes the entry.
	dlnaGuardProxies.Delete(a)
	deadCh := ch.Clone()
	deadCh[model.KeyURL] = "http://127.0.0.1:11111/p/dead.ts"
	deadCh.RecomputeKey()
	a.recordRecentlyPlayed("", deadCh)
	list, err = st.ListRecentlyPlayed(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Channel.URL() != rawURL {
		t.Fatalf("stopped guard URL was persisted: %+v", list)
	}
	for _, rec := range list {
		if strings.Contains(rec.Channel.URL(), "/p/") || strings.HasPrefix(rec.Channel.URL(), "http://127.0.0.1:") {
			t.Fatalf("Recently Played contains a transient guard URL: %q", rec.Channel.URL())
		}
	}

	// An ordinary loopback relay URL is not guard-shaped and must be preserved.
	relayCh := model.Channel{model.KeyName: "Local Relay", model.KeyURL: "http://127.0.0.1:8080/hls/live.m3u8"}
	relayCh.EnsureKey()
	a.recordRecentlyPlayed("", relayCh)
	list, err = st.ListRecentlyPlayed(10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, rec := range list {
		if rec.Channel.URL() == "http://127.0.0.1:8080/hls/live.m3u8" {
			found = true
		}
	}
	if !found {
		t.Fatalf("ordinary loopback relay URL was rewritten: %+v", list)
	}
}

// TestWave5Lane16DLNAHostnameLANResolutionPolicy verifies P2-2: a hostname-based
// LAN cast (nas, media.home.arpa) resolves to private LAN space and must be
// dialable, while loopback/IMDS/public/mixed answers still fail closed.
func TestWave5Lane16DLNAHostnameLANResolutionPolicy(t *testing.T) {
	oldLookup := dlnaGuardResolveHost
	t.Cleanup(func() { dlnaGuardResolveHost = oldLookup })
	dlnaGuardResolveHost = func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "nas":
			return []netip.Addr{netip.MustParseAddr("192.168.1.50")}, nil
		case "media.home.arpa":
			return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
		case "mixed.home.arpa":
			return []netip.Addr{netip.MustParseAddr("192.168.1.50"), netip.MustParseAddr("93.184.216.34")}, nil
		case "loopback.home.arpa":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		case "imds.home.arpa":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		case "public.example":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host}
	}

	for _, tc := range []struct {
		host string
		want bool
	}{
		{"nas", true},
		{"media.home.arpa", true},
		{"192.168.1.50", true},
		{"local", true},
		{"mixed.home.arpa", false},
		{"loopback.home.arpa", false},
		{"imds.home.arpa", false},
		{"public.example", false},
		{"unknown.example", false},
		{"127.0.0.1", false},
		{"169.254.169.254", false},
	} {
		if got := dlnaPrivateLANHostAllowed(tc.host); got != tc.want {
			t.Errorf("dlnaPrivateLANHostAllowed(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}

	// The guard proxy built for http://nas:5000/live.m3u8 must carry the private
	// LAN policy the resolver authorized.
	a := newApp()
	t.Cleanup(func() {
		a.stopDLNAGuardProxy()
		a.shutdown()
	})
	local, err := a.ensureDLNAGuardProxyURL(3, "http://nas:5000/live.m3u8")
	if err != nil || local == "" || !strings.HasPrefix(local, "http://127.0.0.1:") || !strings.Contains(local, "/p/") {
		t.Fatalf("hostname cast was not routed through the guard proxy: %q err=%v", local, err)
	}
	v, ok := dlnaGuardProxies.Load(a)
	if !ok {
		t.Fatal("guard proxy missing from dlnaGuardProxies")
	}
	p, ok := v.(*dlnaGuardProxy)
	if !ok || p == nil || !p.allowPrivateLAN {
		t.Fatalf("guard proxy did not allow resolved private LAN: %+v", p)
	}

	// A hostname resolving to loopback keeps the public-only policy.
	if got, err := a.ensureDLNAGuardProxyURL(4, "http://loopback.home.arpa:5000/live.m3u8"); err != nil || got == "" {
		t.Fatalf("guard proxy for loopback-resolving hostname was rejected before dial: %q err=%v", got, err)
	}
	v, _ = dlnaGuardProxies.Load(a)
	if p, _ := v.(*dlnaGuardProxy); p != nil && p.allowPrivateLAN {
		t.Fatal("loopback-resolving hostname enabled the private LAN policy")
	}

	// End-to-end: the guard dials the resolved private address and serves bytes.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = io.WriteString(w, "LAN_OK_BYTES")
	}))
	defer srv.Close()
	target := srv.Listener.Addr().String()
	fakeDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if host == "192.168.1.50" {
			return (&net.Dialer{}).DialContext(ctx, network, target)
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	fakeLookup := func(_ context.Context, _ string, host string) ([]netip.Addr, error) {
		if host == "nas" {
			return []netip.Addr{netip.MustParseAddr("192.168.1.50")}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host}
	}
	gp, err := startDLNAGuardProxyWithPolicy(context.Background(), "http://nas:5000/live.m3u8", true, fakeDial, fakeLookup)
	if err != nil {
		t.Fatalf("startDLNAGuardProxyWithPolicy(nas): %v", err)
	}
	defer gp.stop()
	resp, err := http.Get(gp.localURL)
	if err != nil {
		t.Fatalf("GET guard proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "LAN_OK_BYTES" {
		t.Fatalf("guard proxy via resolved LAN host = (%d, %q)", resp.StatusCode, string(body))
	}
}

// TestWave5Lane16EPGURLValidationParity verifies P2-3: Settings accepts exactly
// the EPG URLs a backup export can persist.
func TestWave5Lane16EPGURLValidationParity(t *testing.T) {
	for _, raw := range []string{
		"https://epg.example/a%0Ab.xml",
		`https://epg.example/a\b.xml`,
		"https://user:pass@epg.example/guide.xml",
		"https://epg.example/v1/../guide.xml",
		"https://epg.example/%2e%2e/guide.xml",
		"ftp://bad.example/epg.xml",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"",
		"  https://epg.example/guide.xml  ",
	} {
		storeOK := store.ValidateBackupEPGURL(raw) == nil
		settingsOK := validateOptionalEPGURL(raw) == ""
		if storeOK != settingsOK {
			t.Errorf("parity mismatch for %q: store=%v settings=%v", raw, storeOK, settingsOK)
		}
	}
}

// TestWave5Lane16CategoryAndFavoriteMutationsRefuseRestoreGap verifies P2-4:
// category visibility and favorite deletion mutations cannot write the stale
// pre-restore snapshot during the backup commit→reload gap.
func TestWave5Lane16CategoryAndFavoriteMutationsRefuseRestoreGap(t *testing.T) {
	st := openMemoryStore(t)
	ch := model.Channel{
		model.KeyEntryID:    "ent-gap",
		model.KeyName:       "News 1",
		model.KeyURL:        "https://media.example/news1.m3u8",
		model.KeyGroupTitle: "News",
	}
	ch.EnsureKey()
	cfg := &model.Config{
		ID:           "cfg-gap",
		Title:        "Gap Config",
		Type:         model.ConfigTypeBlank,
		Selected:     true,
		Channels:     []model.Channel{ch},
		CategoryList: []string{"News"},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	fav := model.Favorite{Key: "fav-gap", Channel: ch}
	if err := st.UpsertFavorite(fav); err != nil {
		t.Fatal(err)
	}
	storedFavs, err := st.ListFavorites()
	if err != nil || len(storedFavs) != 1 {
		t.Fatalf("stored favorites = %+v err=%v", storedFavs, err)
	}
	favKey := storedFavs[0].Key
	a := newAppWithStore(st)
	t.Cleanup(func() {
		a.storeRestorePending.Store(false)
		a.shutdown()
	})
	liveCfg := a.findConfigByID(cfg.ID)
	if liveCfg == nil {
		t.Fatal("config not loaded")
	}
	a.favorites = []model.Favorite{storedFavs[0]}
	a.rebuildFavoriteIndex()

	a.storeRestorePending.Store(true)

	a.toggleBanCategory(liveCfg, "News")
	if slices.Contains(liveCfg.BanCategoryList, "News") {
		t.Fatal("toggleBanCategory mutated the old snapshot during the restore gap")
	}
	if stored, err := st.GetConfig(cfg.ID); err != nil || slices.Contains(stored.BanCategoryList, "News") {
		t.Fatalf("toggleBanCategory wrote through the gap: cfg=%+v err=%v", stored, err)
	}

	a.setAllCategoriesBanned(liveCfg, true)
	if len(liveCfg.BanCategoryList) != 0 {
		t.Fatalf("setAllCategoriesBanned mutated the old snapshot: %v", liveCfg.BanCategoryList)
	}
	if stored, err := st.GetConfig(cfg.ID); err != nil || len(stored.BanCategoryList) != 0 {
		t.Fatalf("setAllCategoriesBanned wrote through the gap: cfg=%+v err=%v", stored, err)
	}

	if err := a.batchDeleteFavorites([]string{favKey}); !errors.Is(err, errStoreRestorePending) {
		t.Fatalf("batchDeleteFavorites error = %v, want errStoreRestorePending", err)
	}
	if len(a.favorites) != 1 {
		t.Fatalf("batchDeleteFavorites removed favorites during the gap: %+v", a.favorites)
	}
	if list, err := st.ListFavorites(); err != nil || len(list) != 1 {
		t.Fatalf("batchDeleteFavorites deleted store rows during the gap: %+v err=%v", list, err)
	}

	// Once the gap closes the same mutations apply normally.
	a.storeRestorePending.Store(false)
	a.toggleBanCategory(liveCfg, "News")
	if !slices.Contains(liveCfg.BanCategoryList, "News") {
		t.Fatalf("toggleBanCategory after restore = %v, want News banned", liveCfg.BanCategoryList)
	}
	if stored, err := st.GetConfig(cfg.ID); err != nil || !slices.Contains(stored.BanCategoryList, "News") {
		t.Fatalf("toggleBanCategory was not persisted after restore: cfg=%+v err=%v", stored, err)
	}
	if err := a.batchDeleteFavorites([]string{favKey}); err != nil {
		t.Fatalf("batchDeleteFavorites after restore: %v", err)
	}
	if list, err := st.ListFavorites(); err != nil || len(list) != 0 {
		t.Fatalf("batchDeleteFavorites did not persist after restore: %+v err=%v", list, err)
	}
}

// TestWave5Lane16ShutdownTrackersAndProxyPurge verifies P2-5: the settings DLNA
// stop worker and the LAN upload close are registered on the shutdown tracker,
// and the shared shutdown cleanup purges guard proxies and restore checkpoints.
func TestWave5Lane16ShutdownTrackersAndProxyPurge(t *testing.T) {
	t.Run("DLNA receiver stop worker is tracked and purges the guard proxy", func(t *testing.T) {
		a := newApp()
		a.appCtx, a.appCancel = context.WithCancel(context.Background())
		var guardStopped atomic.Bool
		dlnaGuardProxies.Store(a, &dlnaGuardProxy{
			originURL: "http://192.168.1.9/live.m3u8",
			localURL:  "http://127.0.0.1:1/p/tok.mp4",
			stopFn:    func() { guardStopped.Store(true) },
		})
		recv := &dlna.Receiver{FriendlyName: "Wave5 Lane16 Stop Tracking"}
		addr, err := recv.Start(a.appCtx)
		if err != nil && addr == "" {
			t.Skipf("DLNA multicast receiver unavailable in this environment: %v", err)
		}
		a.dlnaRecv = recv
		a.dlnaRecvRunning = true
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { fn() }})
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.shutdown()
		})

		a.stopDLNAReceiverFromSettings()
		if !guardStopped.Load() {
			t.Fatal("stopping the DLNA receiver did not stop the guard proxy")
		}
		if _, ok := dlnaGuardProxies.Load(a); ok {
			t.Fatal("stopping the DLNA receiver left the guard proxy entry behind")
		}
		// The worker completes the settings job only after recv.Stop() returns, so
		// waiting for the job to finish makes the tracker assertion deterministic:
		// the worker must already have registered before it started Stop.
		deadline := time.Now().Add(3 * time.Second)
		for a.settingsJobRunning("dlnaRecv") && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if a.settingsJobRunning("dlnaRecv") {
			t.Fatal("DLNA stop worker never completed its settings job")
		}
		if !a.waitShutdownTasks(3 * time.Second) {
			t.Fatal("tracked DLNA stop worker did not finish")
		}
		if addr != "" {
			client := &http.Client{Timeout: 300 * time.Millisecond}
			if resp, getErr := client.Get("http://" + addr + "/description.xml"); getErr == nil {
				resp.Body.Close()
				t.Fatalf("DLNA receiver %s still listening after tracked stop", addr)
			}
		}
	})

	t.Run("LAN upload close is tracked on stop", func(t *testing.T) {
		st := openMemoryStore(t)
		a := newAppWithStore(st)
		t.Cleanup(a.shutdown)
		a.openLANUploadModal()
		if a.lanServer == nil {
			t.Fatalf("openLANUploadModal failed: %q", a.lanError)
		}
		uploadURL := a.lanServer.UploadURL()
		a.stopLANUploadServer()
		if !a.waitShutdownTasks(3 * time.Second) {
			t.Fatal("tracked LAN upload close did not finish")
		}
		client := &http.Client{Timeout: 300 * time.Millisecond}
		if resp, err := client.Get(uploadURL); err == nil {
			resp.Body.Close()
			t.Fatalf("LAN upload server %s still accepting connections after stop", uploadURL)
		}
	})

	t.Run("shutdown cleanup purges guard proxy and restore checkpoints", func(t *testing.T) {
		a := newApp()
		if _, err := a.ensureDLNAGuardProxyURL(5, "http://203.0.113.10:8080/live.mp4"); err != nil {
			t.Fatalf("ensureDLNAGuardProxyURL: %v", err)
		}
		pendingRestoreCheckpoints.Store(a, []model.PlaybackProgress{{ID: "net:shutdown", Kind: "network"}})

		a.shutdown()

		if _, ok := dlnaGuardProxies.Load(a); ok {
			t.Fatal("guard proxy survived app shutdown")
		}
		if _, ok := pendingRestoreCheckpoints.Load(a); ok {
			t.Fatal("pending restore checkpoints survived app shutdown")
		}
		if _, ok := appShutdownCleanupOnce.Load(a); ok {
			t.Fatal("shutdown cleanup registration survived app shutdown")
		}
	})
}

// TestWave5Lane16DLNAGuardStopAfterRace verifies P3-1: an already-canceled
// context fires p.stop concurrently with publishing the AfterFunc handle; the
// handle must be read and written under p.mu (run with -race).
func TestWave5Lane16DLNAGuardStopAfterRace(t *testing.T) {
	for i := 0; i < 64; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		p, err := startDLNAGuardProxyWithPolicy(ctx, "http://203.0.113.10:8080/live.mp4", false, nil, nil)
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		p.stop()
	}
}

// TestWave5Lane16DeepLinkPreservesUnsavedDisplaySwitches verifies P3-2: a manual
// boolean/numeric 更新与显示 toggle counts as an unsaved Add Config draft.
func TestWave5Lane16DeepLinkPreservesUnsavedDisplaySwitches(t *testing.T) {
	a := newApp()
	t.Cleanup(func() {
		a.closeAddConfigModal()
		a.shutdown()
	})
	a.openAddConfigModal(0)
	if a.hasUnsavedAddConfigDraft() {
		t.Fatal("fresh Add Config form reported an unsaved draft")
	}

	for _, tc := range []struct {
		name  string
		dirty func()
		check func() bool
	}{
		{"auto refresh", func() { a.formAutoRefresh = false }, func() bool { return !a.formAutoRefresh }},
		{"refresh interval", func() { a.formRefreshMins = 120 }, func() bool { return a.formRefreshMins == 120 }},
		{"hide delay", func() { a.formHideDelay = true }, func() bool { return a.formHideDelay }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a.openAddConfigModal(0)
			tc.dirty()
			if !a.hasUnsavedAddConfigDraft() {
				t.Fatal("display switch edit was not treated as an unsaved draft")
			}
			gen := a.addModalGen
			a.handleDeepLink("aptv://add?url=https://incoming.example.test/switch.m3u&title=Incoming")
			if a.addModalGen != gen || !tc.check() {
				t.Fatalf("deep link clobbered the display switch: gen=%d", a.addModalGen)
			}
		})
	}
}

// TestWave5Lane16DeepLinkPreservesUnsavedEditConfigDraft verifies P3-3: an open
// Edit Config modal with unsaved changes survives an incoming deep link.
func TestWave5Lane16DeepLinkPreservesUnsavedEditConfigDraft(t *testing.T) {
	a := newApp()
	t.Cleanup(func() {
		a.closeEditConfigModal()
		a.shutdown()
	})
	cfg := &model.Config{
		ID:        "cfg-edit-1",
		Title:     "Original",
		Type:      model.ConfigTypeBlank,
		RemoteURL: "https://old.example.test/list.m3u",
		Selected:  true,
	}
	a.setConfigs([]*model.Config{cfg})
	a.openEditConfigModal(cfg)
	if a.hasUnsavedEditConfigDraft() {
		t.Fatal("freshly opened Edit Config form reported unsaved changes")
	}

	a.editCfgTitle = "Edited Title"
	if !a.hasUnsavedEditConfigDraft() {
		t.Fatal("edit was not treated as an unsaved Edit Config draft")
	}
	gen := a.addModalGen
	a.handleDeepLink("aptv://add?url=https://incoming.example.test/override.m3u&title=Incoming")
	if a.addModalGen != gen || !a.editCfgModalOpen || a.editCfgID != cfg.ID || a.editCfgTitle != "Edited Title" {
		t.Fatalf("deep link discarded unsaved Edit Config draft: gen=%d open=%v id=%q title=%q",
			a.addModalGen, a.editCfgModalOpen, a.editCfgID, a.editCfgTitle)
	}
	if a.addModalOpen {
		t.Fatal("deep link opened the Add Config modal over an unsaved Edit Config draft")
	}

	// An untouched edit form may still be replaced by a deep link.
	a.openEditConfigModal(cfg)
	a.handleDeepLink("aptv://add?url=https://incoming.example.test/clean.m3u&title=Clean")
	if !a.addModalOpen || a.editCfgModalOpen {
		t.Fatalf("deep link did not replace an untouched Edit Config form: add=%v edit=%v", a.addModalOpen, a.editCfgModalOpen)
	}
}

// TestWave5Lane16ResolveRecentMergeMemberHydrates verifies P3-4: Merge-config
// members carrying Xtream identity hydrate from their live member config
// instead of always returning the stale snapshot.
func TestWave5Lane16ResolveRecentMergeMemberHydrates(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)

	freshCh := model.Channel{
		model.KeyEntryID:  "sid:10",
		model.KeyStreamID: "10",
		model.KeyName:     "News 10",
		model.KeyURL:      "https://portal.example.com/live/alice/secret/10.m3u8",
	}
	freshCh.EnsureKey()
	member := &model.Config{
		ID:        "xtm-member-2",
		Title:     "XT Member",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "https://portal.example.com",
		Username:  "alice",
		Password:  "secret",
		Selected:  true,
		Channels:  []model.Channel{freshCh},
	}
	staleCh := model.Channel{
		model.KeyEntryID:       "sid:10",
		model.KeyStreamID:      "10",
		model.KeyName:          "News 10",
		model.KeyURL:           "https://old-cdn.example/10.m3u8",
		model.KeyMergeSourceID: member.ID,
		model.KeyXtreamServer:  "https://portal.example.com",
		model.KeyXtreamUser:    "alice",
		model.KeyXtreamPass:    "secret",
		model.KeyHTTPHeader:    "X-Token: old",
	}
	staleCh.EnsureKey()
	mergeCfg := &model.Config{
		ID:             "merge-2",
		Title:          "Merge",
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: []string{member.ID},
		Selected:       true,
		Channels:       []model.Channel{staleCh},
	}
	a.setConfigs([]*model.Config{member, mergeCfg})

	rec := model.RecentlyPlay{Key: staleCh.Key(), ConfigID: mergeCfg.ID, Channel: staleCh}
	got := a.resolveRecentChannel(rec)
	if got.URL() != freshCh.URL() {
		t.Fatalf("merge member resolved to %q, want fresh member URL %q", got.URL(), freshCh.URL())
	}
	if got[model.KeyMergeSourceID] != member.ID {
		t.Fatalf("hydrated member lost merge provenance: %q", got[model.KeyMergeSourceID])
	}

	// Removing/archiving the member keeps the stored snapshot playable.
	archived := *member
	archived.Archive = true
	a.setConfigs([]*model.Config{&archived, mergeCfg})
	if got := a.resolveRecentChannel(rec); got.URL() != staleCh.URL() {
		t.Fatalf("archived member unexpectedly hydrated: %q", got.URL())
	}
}

// TestWave5Lane16DLNARejectsMalformedAndFileURLsAndDropsStoppedProxy verifies
// P3-5: malformed/file cast URLs never reach the player and a stopped guard
// proxy is removed from dlnaGuardProxies instead of being handed out again.
func TestWave5Lane16DLNARejectsMalformedAndFileURLsAndDropsStoppedProxy(t *testing.T) {
	t.Run("malformed and file URLs are rejected", func(t *testing.T) {
		const gen = 2
		a := newApp()
		a.disableVideoOpen = true
		a.dlnaRecvRunning = true
		a.dlnaRecvGen = gen
		a.dlnaRecvActiveGen = gen
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.shutdown()
		})
		recv := a.dlnaReceiverOnReceive(gen)
		for i, raw := range []string{
			"file:///etc/passwd",
			"file://127.0.0.1/tmp/passwd",
			"http://[::1",
			"://missing-scheme",
		} {
			a.player.channel = nil
			a.player.sessionActive = false
			a.dlnaLastReceivedURL = ""
			recv(dlna.ReceivedMedia{
				Action:   "SetAVTransportURI",
				MediaGen: uint64(i + 1),
				Title:    "Bad Cast",
				URL:      raw,
			})
			if a.player.channel != nil || a.player.sessionActive {
				t.Fatalf("cast URL %q reached the player", raw)
			}
			if a.dlnaLastReceivedURL != "" {
				t.Fatalf("cast URL %q was recorded as received media", raw)
			}
		}
	})

	t.Run("stopped guard proxy entries are dropped", func(t *testing.T) {
		const rawURL = "http://203.0.113.10:8080/live.mp4"
		a := newApp()
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.shutdown()
		})
		ctx, cancel := context.WithCancel(context.Background())
		p, err := startDLNAGuardProxyWithPolicy(ctx, rawURL, false, nil, nil)
		if err != nil {
			t.Fatalf("startDLNAGuardProxyWithPolicy: %v", err)
		}
		p.gen = 9
		dlnaGuardProxies.Store(a, p)
		cancel()
		deadline := time.Now().Add(3 * time.Second)
		for !p.stopped.Load() && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}
		if !p.stopped.Load() {
			t.Fatal("guard proxy did not stop after context cancellation")
		}
		if got := a.currentDLNAGuardProxyURL(9, rawURL); got != "" {
			t.Fatalf("stopped guard proxy URL was returned: %q", got)
		}
		if _, ok := dlnaGuardProxies.Load(a); ok {
			t.Fatal("stopped guard proxy entry was not deleted from dlnaGuardProxies")
		}
	})
}
