package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/scan"
	"kankan/internal/source"
)

func TestRound24StalkerRefreshScopesFavoritesAndHistory(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "handshake":
			_, _ = io.WriteString(w, `{"js":{"token":"demo"}}`)
		case "get_all_channels":
			_, _ = io.WriteString(w, `{"js":{"data":[
				{"name":"demo-a","cmd":"ffmpeg channel/1"},
				{"name":"demo-b","cmd":"ffmpeg http://media.test/demo-b.ts"}
			]}}`)
		default:
			_, _ = io.WriteString(w, `{"js":{}}`)
		}
	}))
	t.Cleanup(server.Close)
	cfgA := &model.Config{ID: "demo-a", Type: model.ConfigTypeStalker, RemoteURL: server.URL + "/portal.php", Password: "00:1A:79:00:00:AA"}
	cfgB := &model.Config{ID: "demo-b", Type: model.ConfigTypeStalker, RemoteURL: cfgA.RemoteURL, Password: "00:1A:79:00:00:BB"}
	for _, cfg := range []*model.Config{cfgA, cfgB} {
		if err := source.RefreshConfig(t.Context(), server.Client(), cfg, nil); err != nil {
			t.Fatal(err)
		}
	}
	for i, kind := range []string{"opaque", "url"} {
		t.Run(kind, func(t *testing.T) {
			chA, chB := cfgA.Channels[i], cfgB.Channels[i]
			if (chA.URL() == "") != (kind == "opaque") {
				t.Fatalf("unexpected fixture URL %q", chA.URL())
			}
			if chA.Key() == chB.Key() {
				t.Fatal("refreshed channels for different MACs share a key")
			}
			if chA[model.KeyStalkerPortal] != cfgA.RemoteURL || chA[model.KeyStalkerMAC] != cfgA.Password {
				t.Fatal("refreshed channel is missing the portal or MAC")
			}

			unscoped := chA.Clone()
			delete(unscoped, model.KeyStalkerPortal)
			delete(unscoped, model.KeyStalkerMAC)
			unscoped.RecomputeKey()
			if chA.URL() != "" {
				legacyURL := chA.Clone()
				delete(legacyURL, model.KeyStalkerCmd)
				if legacyURL.RecomputeKey() != unscoped.Key() {
					t.Fatal("unscoped URL-bearing channel did not retain its legacy URL key")
				}
			}
			portalOnly := unscoped.Clone()
			portalOnly[model.KeyStalkerPortal] = cfgA.RemoteURL
			portalOnly.RecomputeKey()

			for _, backend := range []string{"sqlite", "memory"} {
				t.Run(backend, func(t *testing.T) {
					a := &app{configs: []*model.Config{cfgA, cfgB}}
					if backend == "sqlite" {
						a.store = openMemoryStore(t)
					}
					if err := a.toggleFavoriteFromConfig(cfgA, unscoped); err != nil {
						t.Fatal(err)
					}
					a.favoriteKeys[unscoped.Key()] = true
					if !a.isChannelFavorited(cfgA, unscoped) || a.isChannelFavorited(cfgB, unscoped) {
						t.Fatal("lookups for old live channels did not use the owning MAC")
					}
					if err := a.toggleFavoriteFromConfig(cfgB, chB); err != nil {
						t.Fatal(err)
					}
					if len(a.favorites) != 2 || !a.favoriteKeys[chA.Key()] || !a.favoriteKeys[chB.Key()] {
						t.Fatalf("expected both fetched keys to be starred, got %d favorites", len(a.favorites))
					}

					for _, legacy := range []model.Channel{portalOnly, unscoped} {
						if a.store != nil {
							if err := a.store.RecordRecentlyPlayed(cfgB.ID, legacy, 10); err != nil {
								t.Fatal(err)
							}
						} else {
							a.recentPlayed = append(a.recentPlayed, model.RecentlyPlay{Key: legacy.Key(), ConfigID: cfgB.ID, Channel: legacy})
						}
					}
					a.recordRecentlyPlayed(cfgA.ID, chA)
					if len(a.recentPlayed) != 3 {
						t.Fatalf("demo-a replay left %d recent rows, want 3", len(a.recentPlayed))
					}
					a.recordRecentlyPlayed(cfgB.ID, chB)
					if len(a.recentPlayed) != 2 || a.recentPlayed[0].Key != chB.Key() || a.recentPlayed[0].ConfigID != cfgB.ID ||
						a.recentPlayed[1].Key != chA.Key() || a.recentPlayed[1].ConfigID != cfgA.ID {
						t.Fatalf("same-config migration did not leave both scoped rows, got %d rows", len(a.recentPlayed))
					}
				})
			}
		})
	}
}

func TestRound24StalkerEditUpdatesLiveChannelsAndPreservesSnapshots(t *testing.T) {
	for _, backend := range []string{"sqlite", "memory"} {
		t.Run(backend, func(t *testing.T) {
			a := &app{}
			if backend == "sqlite" {
				a = newAppWithStore(openMemoryStore(t))
			}
			cfg := &model.Config{
				ID: "demo-a", Title: "demo-a", Type: model.ConfigTypeStalker,
				RemoteURL: "http://demo-a.test/portal.php", Password: "00:1A:79:00:00:AA",
				MetaData: map[string]string{"endpoint": "http://demo-a.test/server/load.php", "token": "demo"},
				Channels: []model.Channel{{
					model.KeyName: "demo-a", model.KeyStalkerCmd: "ffmpeg http://media.test/demo-a.ts",
					model.KeyURL: "http://media.test/demo-a.ts", model.KeyStalkerPortal: "http://demo-a.test/portal.php",
					model.KeyStalkerMAC: "00:1A:79:00:00:AA",
				}},
			}
			if err := a.saveAndActivateConfig(cfg, true); err != nil {
				t.Fatal(err)
			}
			live := a.findConfigByID(cfg.ID)
			oldKey := live.Channels[0].Key()
			if err := a.toggleFavoriteFromConfig(live, live.Channels[0]); err != nil {
				t.Fatal(err)
			}
			a.recordRecentlyPlayed(live.ID, live.Channels[0])

			a.openEditConfigModal(live)
			if a.store != nil {
				// Simulate a refresh that has saved but whose UI callback is still queued.
				fresh := cloneConfig(live)
				fresh.Channels = append(fresh.Channels, model.Channel{model.KeyName: "demo-b", model.KeyStalkerCmd: "ffmpeg channel/2"})
				if err := a.store.SaveConfig(fresh); err != nil {
					t.Fatal(err)
				}
			}
			a.editCfgURL = "http://demo-b.test/portal.php"
			a.editCfgPassword = "00:1A:79:00:00:BB"
			a.saveEditedConfig()
			if a.editCfgError != "" {
				t.Fatal(a.editCfgError)
			}
			checkLive := func(current *model.Config) {
				t.Helper()
				ch := current.Channels[0]
				if ch[model.KeyStalkerPortal] != current.RemoteURL || ch[model.KeyStalkerMAC] != current.Password || ch.Key() == oldKey {
					t.Fatal("live channel kept its previous portal, MAC or key")
				}
				if current.MetaData["endpoint"] != "" || current.MetaData["token"] != "" {
					t.Fatal("live config kept the previous endpoint or token")
				}
			}
			checkLive(live)
			if a.store != nil {
				if len(live.Channels) != 2 || live.Channels[1][model.KeyStalkerMAC] != live.Password {
					t.Fatal("edit did not retain and rescope the channel just added by refresh")
				}
				persisted, err := a.store.GetConfig(live.ID)
				if err != nil {
					t.Fatal(err)
				}
				checkLive(persisted)
			}
			for _, snapshot := range []model.Channel{a.favorites[0].Channel, a.recentPlayed[0].Channel} {
				if snapshot.Key() != oldKey || !source.IsDetachedSourceSnapshot(live, snapshot) {
					t.Fatal("saved snapshot lost its original Stalker identity")
				}
			}
		})
	}
}

func TestRound24DLNAPauseCannotTargetConnectingReplacement(t *testing.T) {
	setURI := make(chan struct{})
	releaseURI := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseURI) })
	var pauses atomic.Int32
	ctrl, devA := round23Renderer(t, func(r *http.Request, action string) {
		if r.URL.Path != "/demo-b" {
			return
		}
		switch action {
		case "SetAVTransportURI":
			close(setURI)
			select {
			case <-releaseURI:
			case <-r.Context().Done():
			}
		case "Pause":
			pauses.Add(1)
		}
	})
	defer release()
	devB := devA
	devB.ID, devB.FriendlyName = "demo-b", "demo-b"
	devB.AVTransportURL += "/demo-b"
	const stream = "http://media.test/demo.ts"
	if err := ctrl.Cast(t.Context(), devA, devA.ID, stream, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	a := &app{dlnaCtrl: ctrl}
	a.settings.language = "简体中文"
	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }
	replacement := make(chan error, 1)
	go func() { replacement <- ctrl.Cast(t.Context(), devB, devB.ID, stream, nil, false, nil) }()
	round23Await(t, setURI)
	if id := ctrl.ActiveCastID(); id != 0 {
		t.Fatalf("replacement has active ID %d before SetAVTransportURI finished", id)
	}

	t.Run("controls disabled", func(t *testing.T) {
		view := ui.NewTester(func(c *ui.Context) { a.renderPlayerDLNABody(c, true, time.Minute, true) }, 460, 500)
		for _, state := range []dlna.CastState{dlna.CastPreparing, dlna.CastConnecting, dlna.CastStopping} {
			a.player.dlnaStatus = dlna.CastStatus{State: state, DeviceName: devB.FriendlyName}
			view.Frame()
			if err := view.Click("暂停"); err != nil {
				t.Fatal(err)
			}
			if err := view.Click("静音"); err != nil {
				t.Fatal(err)
			}
			if a.player.dlnaCmdCtx != nil || a.player.dlnaMuted {
				t.Fatalf("controls were active in state %s", state)
			}
		}
		a.player.dlnaStatus.State = dlna.CastIdle
		a.runDLNACommandAsync("Pause", ctrl.Pause)
		if a.player.dlnaCmdCtx != nil {
			t.Fatal("idle player initialized a transport command")
		}
	})

	// An older UI status can still say casting while the controller is connecting.
	a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, DeviceName: devA.FriendlyName}
	pauseEntered := make(chan struct{})
	result := make(chan error, 1)
	a.runDLNACommandAsync("Pause", func(ctx context.Context) error {
		close(pauseEntered)
		<-releaseURI
		err := ctrl.Pause(ctx)
		result <- err
		return err
	})
	round23Await(t, pauseEntered)
	release()
	if err := round23Await(t, replacement); err != nil {
		t.Fatal(err)
	}
	if err := round23Await(t, result); !errors.Is(err, dlna.ErrNoActiveCast) || pauses.Load() != 0 {
		t.Fatalf("stale pause returned %v and sent %d requests to demo-b", err, pauses.Load())
	}
	if err := ctrl.Pause(t.Context()); err != nil || pauses.Load() != 1 {
		t.Fatalf("active pause returned %v and sent %d requests to demo-b", err, pauses.Load())
	}
}

func TestRound24ScanCancellationPreservesCompletedFailure(t *testing.T) {
	closing := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound, Header: make(http.Header),
			Body: round24ProbeBody{Reader: strings.NewReader("demo-a"), onClose: func() {
				close(closing)
				<-release
			}},
		}, nil
	})}
	a := &app{httpClient: client, scanTemplate: "http://demo-a.test/(1-2).ts", scanConcurrency: 1, scanTimeout: 10}
	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }

	a.startScanTool()
	round23Await(t, closing)
	a.stopScanTool()
	unblock()
	for a.scanPhase == scan.PhaseRunning {
		round23Await(t, work)()
	}
	failed := a.scanCompleted - a.scanFound
	if a.scanPhase != scan.PhaseCancelled || a.scanTotal != 2 || a.scanCompleted != 1 || a.scanFound != 0 || failed != 1 || len(a.scanResults) != 0 {
		t.Fatalf("scan = %s, completed %d/%d, found %d, failed %d, reachable results %d",
			a.scanPhase, a.scanCompleted, a.scanTotal, a.scanFound, failed, len(a.scanResults))
	}
}

type round24ProbeBody struct {
	io.Reader
	onClose func()
}

func (b round24ProbeBody) Close() error {
	b.onClose()
	return nil
}
