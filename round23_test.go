package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/scan"
)

func TestRound23StalkerMACScopesFavoritesAndHistory(t *testing.T) {
	cfgA := &model.Config{ID: "demo-a", Type: model.ConfigTypeStalker, RemoteURL: "http://portal.test/Portal", Password: "00:1A:79:00:00:AA"}
	cfgB := &model.Config{ID: "demo-b", Type: model.ConfigTypeStalker, RemoteURL: cfgA.RemoteURL, Password: "00:1A:79:00:00:BB"}
	ch := model.Channel{model.KeyName: "demo-a", model.KeyStalkerCmd: "ffmpeg channel/1"}
	ch.EnsureKey()
	portalOnly := ch.Clone()
	portalOnly[model.KeyStalkerPortal] = cfgA.RemoteURL
	portalOnly.RecomputeKey()
	scopedA, scopedB := portalOnly.Clone(), portalOnly.Clone()
	scopedA[model.KeyStalkerMAC], scopedB[model.KeyStalkerMAC] = cfgA.Password, cfgB.Password
	keyA, keyB := scopedA.RecomputeKey(), scopedB.RecomputeKey()
	if keyA == keyB {
		t.Fatal("different Stalker MACs produced the same key")
	}
	normalized := scopedA.Clone()
	normalized[model.KeyStalkerPortal] = " http://PORTAL.TEST/Portal "
	normalized[model.KeyStalkerMAC] = " 00:1a:79:00:00:aa "
	if normalized.RecomputeKey() != keyA {
		t.Fatal("equivalent portal and MAC produced a different key")
	}

	for _, backend := range []string{"sqlite", "memory"} {
		t.Run(backend, func(t *testing.T) {
			a := &app{}
			if backend == "sqlite" {
				a.store = openMemoryStore(t)
			}
			a.configs = []*model.Config{cfgA, cfgB}
			if err := a.toggleFavoriteFromConfig(cfgA, ch); err != nil {
				t.Fatal(err)
			}
			// A stale unscoped favorite must not count for a different subscription.
			a.favoriteKeys[ch.Key()] = true
			if !a.isChannelFavorited(cfgA, portalOnly) || a.isChannelFavorited(cfgB, ch) || a.isChannelFavorited(cfgB, portalOnly) {
				t.Fatal("favorite lookup did not honor the Stalker MAC")
			}
			if err := a.toggleFavoriteFromConfig(cfgB, ch); err != nil {
				t.Fatal(err)
			}
			if len(a.favorites) != 2 {
				t.Fatalf("favorites = %d, want 2", len(a.favorites))
			}

			// Both legacy rows belong to demo-b. Replaying demo-a must preserve them.
			for _, legacy := range []model.Channel{portalOnly, ch} {
				if a.store != nil {
					if err := a.store.RecordRecentlyPlayed(cfgB.ID, legacy, 10); err != nil {
						t.Fatal(err)
					}
				} else {
					a.recentPlayed = append(a.recentPlayed, model.RecentlyPlay{ConfigID: cfgB.ID, Key: legacy.Key(), Channel: legacy})
				}
			}
			a.recordRecentlyPlayed(cfgA.ID, ch)
			if len(a.recentPlayed) != 3 {
				t.Fatalf("demo-a replay left %d history entries, want 3", len(a.recentPlayed))
			}
			a.recordRecentlyPlayed(cfgB.ID, ch)
			if len(a.recentPlayed) != 2 || a.recentPlayed[0].Key != keyB || a.recentPlayed[0].ConfigID != cfgB.ID ||
				a.recentPlayed[1].Key != keyA || a.recentPlayed[1].ConfigID != cfgA.ID {
				t.Fatalf("demo-b replay left unexpected history: %+v", a.recentPlayed)
			}
		})
	}
}

func TestRound23DLNASystemProxyRequiresEnhancedCast(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	var requests atomic.Int32
	ctrl, dev := round23Renderer(t, func(*http.Request, string) { requests.Add(1) })
	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(func() { _ = a.lanRelaySrv.Close() })
	a.dlnaCtrl = ctrl
	a.settings.useSystemHTTPProxy = true
	a.player.channel = model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://demo-a.test/live.m3u8"}
	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }

	a.castToDLNADeviceAsync(dev)
	if a.dlnaCastGen.Load() != 0 || !strings.Contains(a.player.dlnaStatus.Error, "增强投屏") {
		t.Fatalf("basic cast should reject the proxied URL before preparing: %+v", a.player.dlnaStatus)
	}
	t.Run("relay failure", func(t *testing.T) {
		missingTemp := filepath.Join(t.TempDir(), "missing")
		for _, env := range []string{"TMPDIR", "TMP", "TEMP"} {
			t.Setenv(env, missingTemp)
		}
		a.player.dlnaEnhanced = true
		a.castToDLNADeviceAsync(dev)
		round23Await(t, work)()
		if a.player.dlnaStatus.State != dlna.CastIdle || a.player.dlnaStatus.Error == "" || requests.Load() != 0 {
			t.Fatalf("failed relay contacted renderer (%d requests): %+v", requests.Load(), a.player.dlnaStatus)
		}
	})

	t.Setenv("NO_PROXY", "demo-a.test")
	a.player.dlnaEnhanced = false
	a.castToDLNADeviceAsync(dev)
	round23Await(t, work)()
	if a.player.dlnaStatus.State != dlna.CastCasting || requests.Load() != 2 {
		t.Fatalf("basic cast with NO_PROXY exemption = %+v (%d requests)", a.player.dlnaStatus, requests.Load())
	}
}

func TestRound23DLNACommandsStayWithTheirCast(t *testing.T) {
	var pauses atomic.Int32
	ctrl, devA := round23Renderer(t, func(_ *http.Request, action string) {
		if action == "Pause" {
			pauses.Add(1)
		}
	})
	devB := devA
	devB.ID, devB.FriendlyName = "demo-b", "demo-b"
	const stream = "http://demo-a.test/live.m3u8"
	if ctrl.ActiveCastID() != 0 {
		t.Fatal("idle controller has an active cast ID")
	}
	if err := ctrl.Cast(t.Context(), devA, devA.ID, stream, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	oldID := ctrl.ActiveCastID()
	a := &app{dlnaCtrl: ctrl}
	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.player.dlnaStatus = ctrl.Status()
	entered := make(chan struct{}, 1)
	release := make(chan struct{}, 1)
	defer func() { close(release) }()
	result := make(chan error, 1)
	a.runDLNACommandAsync("暂停", func(ctx context.Context) error {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		err := ctrl.Pause(ctx)
		result <- err
		return err
	})
	round23Await(t, entered)
	// Replace the cast directly to exercise the controller ID check without an app generation change.
	if err := ctrl.Cast(t.Context(), devB, devB.ID, stream, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	newID := ctrl.ActiveCastID()
	if oldID == 0 || newID == 0 || oldID == newID {
		t.Fatalf("active cast IDs = %d, %d", oldID, newID)
	}
	release <- struct{}{}
	if err := round23Await(t, result); !errors.Is(err, dlna.ErrNoActiveCast) {
		t.Fatalf("delayed pause = %v, want ErrNoActiveCast", err)
	}
	round23Await(t, work)()
	if err := ctrl.Pause(dlna.WithExpectedCastID(t.Context(), 0)); !errors.Is(err, dlna.ErrNoActiveCast) {
		t.Fatalf("pause bound to ID zero = %v, want ErrNoActiveCast", err)
	}
	if pauses.Load() != 0 {
		t.Fatalf("replacement renderer received %d stale pause requests", pauses.Load())
	}
	if err := ctrl.Pause(dlna.WithExpectedCastID(t.Context(), newID)); err != nil || pauses.Load() != 1 {
		t.Fatalf("current cast pause = %v (%d requests)", err, pauses.Load())
	}

	a.runDLNACommandAsync("暂停", func(ctx context.Context) error {
		entered <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	round23Await(t, entered)
	a.closePlayerSession()
	a.player.dlnaStatus = ctrl.Status()
	round23Await(t, work)()
	if a.player.dlnaStatus.Error != "" {
		t.Fatalf("command from closed session updated player status: %+v", a.player.dlnaStatus)
	}
}

func TestRound23CancelledScanPublishesFinishedProbeCounts(t *testing.T) {
	lastProbe := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/demo-1.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:5,\ndemo-a.ts\n")
		case "/demo-2.m3u8":
			http.NotFound(w, r)
		case "/demo-3.m3u8":
			close(lastProbe)
			<-r.Context().Done()
		}
	}))
	defer server.Close()
	a := newAppWithStore(openMemoryStore(t))
	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.scanTemplate = server.URL + "/demo-(1-3).m3u8"
	a.scanConcurrency = 1
	a.scanTimeout = 30
	defer a.stopScanTool()

	a.startScanTool()
	round23Await(t, lastProbe)
	a.stopScanTool()
	// All queued progress callbacks now skip their UI updates.
	for a.scanPhase == scan.PhaseRunning {
		round23Await(t, work)()
	}
	if a.scanPhase != scan.PhaseCancelled || a.scanTotal != 3 || a.scanCompleted != 2 || a.scanFound != 1 || len(a.scanResults) != 1 {
		t.Fatalf("cancelled scan = %s, completed %d/%d, found %d, results %d",
			a.scanPhase, a.scanCompleted, a.scanTotal, a.scanFound, len(a.scanResults))
	}
}

func round23Renderer(t *testing.T, observe func(*http.Request, string)) (*dlna.Controller, dlna.Device) {
	t.Helper()
	const service = "urn:schemas-upnp-org:service:AVTransport:1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPACTION"), `"`), "#")
		observe(r, action)
		_, _ = w.Write(dlna.BuildSOAPEnvelope(service, action+"Response", ""))
	}))
	t.Cleanup(server.Close)
	ctrl := dlna.NewController(dlna.NewClient(server.Client()))
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
	return ctrl, dlna.Device{ID: "demo-a", FriendlyName: "demo-a", AVTransportURL: server.URL}
}

func round23Await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fixture")
		var zero T
		return zero
	}
}
