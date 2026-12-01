package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/store"
)

func wave18LaneAReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for worker")
		var zero T
		return zero
	}
}

func wave18LaneAProgress(id string, pos float64) model.PlaybackProgress {
	return model.PlaybackProgress{ID: id, Kind: "catchup", PositionSec: pos, DurationSec: 100, UpdatedAt: time.Now()}
}

func wave18LaneACheckProgress(t *testing.T, st *store.Store, id string, pos float64) {
	t.Helper()
	got, ok, err := st.GetPlaybackProgress(id)
	if err != nil || ok != (pos > 0) || got.PositionSec != pos {
		t.Errorf("progress %q = %+v, found=%v, error=%v, want position %v", id, got, ok, err, pos)
	}
}

func TestWave18LaneA1QueuedProgressAcrossRestore(t *testing.T) {
	st := openMemoryStore(t)
	a := &app{store: st}
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { fn() }})
	if err := st.SavePlaybackProgress(wave18LaneAProgress("restored", 33)); err != nil {
		t.Fatal(err)
	}
	backup, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}

	drained := make(chan struct{})
	a.storeRestoreMu.Lock()
	func() {
		defer a.storeRestoreMu.Unlock()
		a.persistPlaybackProgress(wave18LaneAProgress("restored", 0))
		a.persistPlaybackProgress(wave18LaneAProgress("obsolete", 42))
		go func() {
			a.storeWriteWG.Wait()
			close(drained)
		}()
		select {
		case <-drained:
			t.Error("progress worker finished while restore held the write lock")
		case <-time.After(30 * time.Millisecond):
		}
		if got, ok := a.pendingPlaybackProgress("obsolete"); !ok || got.PositionSec != 42 {
			t.Errorf("queued current progress = %+v, found=%v", got, ok)
		}
		wave18LaneACheckProgress(t, st, "restored", 33)
		wave18LaneACheckProgress(t, st, "obsolete", 0)
		if _, err := st.ImportBackup(backup, store.BackupRestoreReplace); err != nil {
			t.Fatal(err)
		}
		a.storeEpoch.Add(1)
		if got, ok := a.pendingPlaybackProgress("obsolete"); ok {
			t.Errorf("pending lookup returned obsolete progress %+v", got)
		}
	}()
	wave18LaneAReceive(t, drained)
	a.persistPlaybackProgress(wave18LaneAProgress("current", 64))
	if !a.waitStoreWrites(3 * time.Second) {
		t.Fatal("progress worker did not drain")
	}
	wave18LaneACheckProgress(t, st, "restored", 33)
	wave18LaneACheckProgress(t, st, "obsolete", 0)
	wave18LaneACheckProgress(t, st, "current", 64)
}

func wave18LaneALookbackApp(t *testing.T) (*app, string, string) {
	t.Helper()
	a := &app{store: openMemoryStore(t)}
	a.settings.recordPlaybackProgress = true
	a.player.channel = model.Channel{model.KeyName: "Catchup", model.KeyURL: "https://example.test/live.m3u8"}
	lb := &player.LookBackSession{CatchupURL: "https://example.test/catchup.m3u8", ProgressID: "catchup:new"}
	a.player.lookback = lb
	legacyID := "catchup:" + lb.CatchupURL
	if err := a.store.SavePlaybackProgress(wave18LaneAProgress(legacyID, 36)); err != nil {
		t.Fatal(err)
	}
	return a, legacyID, lb.ProgressID
}

func TestWave18LaneA1SynchronousProgressDuringRestoreAndShutdown(t *testing.T) {
	a, legacyID, newID := wave18LaneALookbackApp(t)
	a.storeRestoreMu.Lock()
	func() {
		defer a.storeRestoreMu.Unlock()
		a.persistPlaybackProgress(wave18LaneAProgress(legacyID, 88))
		a.startPlayerPlayback()
	}()
	wave18LaneACheckProgress(t, a.store, legacyID, 36)
	wave18LaneACheckProgress(t, a.store, newID, 0)
	if a.player.resumeSec != 0 {
		t.Errorf("busy lookup applied resume position %v", a.player.resumeSec)
	}

	a.startPlayerPlayback()
	wave18LaneACheckProgress(t, a.store, legacyID, 0)
	wave18LaneACheckProgress(t, a.store, newID, 36)
	if a.player.resumeSec != 36 {
		t.Errorf("migrated resume position = %v, want 36", a.player.resumeSec)
	}
	a.persistPlaybackProgress(wave18LaneAProgress(newID, 48))
	wave18LaneACheckProgress(t, a.store, newID, 48)

	a.shuttingDown = true
	a.persistPlaybackProgress(wave18LaneAProgress(newID, 75))
	wave18LaneACheckProgress(t, a.store, newID, 48)
}

func TestWave18LaneA1AsynchronousProgressAcrossRestore(t *testing.T) {
	for _, stage := range []string{"before migration", "before publication", "current epoch"} {
		t.Run(stage, func(t *testing.T) {
			a, legacyID, newID := wave18LaneALookbackApp(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			a.appCtx = ctx
			a.enableAutoProbes = true
			a.player.audioTrackExplicit = true
			a.player.audioTrackIdx = 1
			a.relaySrv = player.NewRelayServer(false)
			t.Cleanup(func() { _ = a.relaySrv.Close() })
			jobs := make(chan func(), 8)
			a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})

			prepare := func() {
				if reason := a.preparePlayerPlaybackAttempt(false, true, playerStartPoint{}, false); reason != "" {
					t.Fatalf("prepare catchup: %s", reason)
				}
			}
			if stage == "before migration" {
				a.storeRestoreMu.Lock()
				func() {
					defer a.storeRestoreMu.Unlock()
					prepare()
					select {
					case <-jobs:
						t.Error("lookup passed the restore write lock")
					case <-time.After(30 * time.Millisecond):
					}
					a.storeEpoch.Add(1)
				}()
				if !a.waitStoreWrites(3 * time.Second) {
					t.Fatal("lookup did not drain after restore")
				}
				wave18LaneACheckProgress(t, a.store, legacyID, 36)
				wave18LaneACheckProgress(t, a.store, newID, 0)
				return
			}

			prepare()
			apply := wave18LaneAReceive(t, jobs)
			wave18LaneACheckProgress(t, a.store, legacyID, 0)
			wave18LaneACheckProgress(t, a.store, newID, 36)
			want := float64(36)
			if stage == "before publication" {
				a.storeEpoch.Add(1)
				want = 0
			}
			apply()
			cancel()
			_ = wave18LaneAReceive(t, jobs) // Let canceled playback startup finish without applying it.
			if got := a.player.resumeSec; got != want {
				t.Errorf("published resume position = %v, want %v", got, want)
			}
		})
	}
}

func TestWave18LaneA2CalibrationDuringRestoreAndShutdown(t *testing.T) {
	st := openMemoryStore(t)
	a := &app{store: st}
	a.player.channel = model.Channel{model.KeyName: "Fusion", model.KeyURL: "https://example.test/av", model.KeyVideoDelay: "120"}
	key := a.activeRouteFusionCalibrationKey(a.player.channel)
	a.player.audioOffsetM = 45
	a.saveFusionCalibrationOffset()
	check := func() {
		t.Helper()
		got, ok, err := st.GetFusionCalibration(key)
		if err != nil || !ok || got.AudioDelayMs != 45 || got.VideoDelayMs != 120 {
			t.Errorf("calibration = %+v, found=%v, error=%v, want audio=45 and video=120", got, ok, err)
		}
	}
	check()
	a.player.audioOffsetM = 65
	a.storeRestoreMu.Lock()
	a.saveFusionCalibrationOffset()
	a.storeRestoreMu.Unlock()
	check()
	a.shuttingDown = true
	a.player.audioOffsetM = 85
	a.saveFusionCalibrationOffset()
	check()
}

func wave18LaneACastApp(transport roundTripFunc) (*app, <-chan func()) {
	a := &app{dlnaCtrl: dlna.NewController(nil), httpClient: &http.Client{Transport: transport}}
	a.settings.language = "English"
	a.player.dlnaEnhanced = true
	a.player.configID = "stalker"
	a.setConfigs([]*model.Config{{
		ID: "stalker", Type: model.ConfigTypeStalker, RemoteURL: "https://example.test",
		Password: "00:1A:79:00:00:01",
		MetaData: map[string]string{"endpoint": "https://example.test/portal.php", "token": "fixture"},
	}})
	a.player.channel = model.Channel{
		model.KeyName: "Stalker", model.KeyURL: "https://example.test/live",
		model.KeyStalkerCmd: "ffmpeg live",
	}
	jobs := make(chan func(), 4)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	return a, jobs
}

func TestWave18LaneA3CastDeadlineRecoversPlayer(t *testing.T) {
	for _, stage := range []string{"before preparation", "during Stalker resolution", "with previous enhanced cast"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requested := make(chan struct{}, 1)
				a, jobs := wave18LaneACastApp(func(req *http.Request) (*http.Response, error) {
					if req.URL.Query().Get("action") == "create_link" {
						requested <- struct{}{}
					}
					<-req.Context().Done()
					return nil, req.Context().Err()
				})
				defer func() { a.dlnaCtrl.Close() }()
				keepLock := stage == "with previous enhanced cast"
				if keepLock {
					renderer := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
						return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
					})}
					a.dlnaCtrl = dlna.NewController(dlna.NewClient(renderer))
					a.dlnaCtrl.SetPollInterval(time.Hour)
					previous := dlna.Device{ID: "previous", AVTransportURL: "http://192.0.2.10/transport"}
					relay := func(context.Context, string, map[string]string) (string, func(), error) {
						return "http://192.0.2.20/stream", func() {}, nil
					}
					if err := a.dlnaCtrl.Cast(t.Context(), previous, "Previous", "https://example.test/stream", nil, true, relay); err != nil {
						t.Fatalf("start previous enhanced cast: %v", err)
					}
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				a.appCtx = ctx
				if stage != "during Stalker resolution" {
					a.testBeforeDLNACast = func(uint64) { <-ctx.Done() }
				}
				released := false
				a.castSleepRelease = func() { released = true }
				a.castToDLNADeviceAsync(dlna.Device{ID: "renderer", FriendlyName: "TV"})
				if a.player.dlnaStatus.State != dlna.CastPreparing || a.castSleepCastReqID == 0 {
					t.Fatal("cast did not enter preparation and hold sleep inhibition")
				}
				if stage == "during Stalker resolution" {
					wave18LaneAReceive(t, requested)
				}
				wave18LaneAReceive(t, jobs)()
				if got, want := a.player.dlnaStatus, a.dlnaCtrl.Status(); got != want || a.player.dlnaActiveCtrlID != a.dlnaCtrl.ActiveCastID() {
					t.Errorf("player status = %+v, controller status = %+v", got, want)
				}
				if held := a.castSleepRelease != nil && a.castSleepCastReqID != 0; held != keepLock || released == keepLock {
					t.Errorf("deadline left sleep inhibition held=%v, released=%v, want held=%v", held, released, keepLock)
				}
				toasts := a.pendingToasts
				if len(toasts) != 1 || toasts[0].Type != "error" || !strings.Contains(strings.ToLower(toasts[0].Title), "timed out") {
					t.Errorf("deadline toasts = %+v, want English timeout error", toasts)
				}
			})
		})
	}
}

func TestWave18LaneA4StalkerErrorLanguageSnapshot(t *testing.T) {
	requested := make(chan struct{}, 1)
	proceed := make(chan struct{})
	a, jobs := wave18LaneACastApp(func(req *http.Request) (*http.Response, error) {
		select {
		case requested <- struct{}{}:
		default:
		}
		<-proceed
		return nil, errors.New("simulated Stalker failure")
	})
	t.Cleanup(a.dlnaCtrl.Close)
	a.castToDLNADeviceAsync(dlna.Device{ID: "renderer"})
	wave18LaneAReceive(t, requested)

	done := make(chan struct{})
	go func() {
		<-proceed
		for range 10000 {
			a.settings.language = "Deutsch"
			a.settings.language = "日本語"
		}
		close(done)
	}()
	close(proceed)
	apply := wave18LaneAReceive(t, jobs)
	wave18LaneAReceive(t, done)
	apply()
	if got := a.player.dlnaStatus.Error; !strings.HasPrefix(got, "Failed to resolve the Stalker cast URL: ") {
		t.Errorf("Stalker error = %q, want locale captured at launch", got)
	}
}

func TestWave18LaneA5ExternalHandoffsAcrossRestore(t *testing.T) {
	for _, tc := range []struct {
		name        string
		defaultIINA bool
		launchErr   error
	}{
		{name: "explicit VLC"},
		{name: "default IINA success", defaultIINA: true},
		{name: "default IINA failure", defaultIINA: true, launchErr: errors.New("IINA unavailable")},
	} {
		for _, restored := range []bool{true, false} {
			stage := "current epoch"
			if restored {
				stage = "restored epoch"
			}
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				st := openMemoryStore(t)
				backup, err := st.ExportBackup()
				if err != nil {
					t.Fatal(err)
				}
				a := &app{store: st, enableAutoProbes: true, disableVideoOpen: true}
				a.settings.language = "English"
				jobs := make(chan func(), 8)
				opened := 0
				a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }, openPlayer: func() { opened++ }})
				started := make(chan player.ExternalPlayerKind, 1)
				resume := make(chan struct{})
				defer func() {
					select {
					case <-resume:
					default:
						close(resume)
					}
				}()
				a.playerExtra().testOffloadedExternalLaunch = func(kind player.ExternalPlayerKind, _ string) error {
					started <- kind
					<-resume
					return tc.launchErr
				}
				ch := model.Channel{model.KeyName: "Before restore", model.KeyURL: "https://example.test/live.m3u8"}
				wantKind := player.ExternalVLC
				if tc.defaultIINA {
					a.settings.defaultPlayer = "IINA"
					wantKind = player.ExternalIINA
					a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
				} else {
					a.launchChannelInExternalWithTarget("", ch, ch.URL(), false, wantKind)
				}
				if got := wave18LaneAReceive(t, started); got != wantKind {
					t.Fatalf("launched %s, want %s", got, wantKind)
				}
				if restored {
					if _, err := a.restoreBackup(st, backup, store.BackupRestoreReplace); err != nil {
						t.Fatal(err)
					}
				}
				close(resume)
				wave18LaneAReceive(t, jobs)()
				history, err := st.ListRecentlyPlayed(10)
				if err != nil {
					t.Fatal(err)
				}
				if restored {
					if len(history) != 0 || len(a.recentPlayed) != 0 || opened != 0 || a.player.sessionActive || len(a.pendingToasts) != 0 {
						t.Errorf("obsolete launch changed history=%v, opened=%d, session=%v, toasts=%v", history, opened, a.player.sessionActive, a.pendingToasts)
					}
				} else if len(history) != 1 || history[0].Channel.URL() != ch.URL() || (opened != 0) != (tc.launchErr != nil) {
					t.Errorf("current launch history=%v, built-in opens=%d", history, opened)
				}
			})
		}
	}
}

func TestWave18LaneA6PlayerNotices(t *testing.T) {
	t.Run("Fusion fallback", func(t *testing.T) {
		a := &app{disableVideoOpen: true}
		a.settings.language = "English"
		a.settings.defaultPlayer = "IINA"
		ch := model.Channel{
			model.KeyName: "Fusion", model.KeyURL: "https://example.test/video",
			model.KeyFusionVideo: "https://example.test/video", model.KeyFusionAudio: "https://example.test/audio",
		}
		a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
		toasts := a.pendingToasts
		if !a.player.sessionActive || len(toasts) != 1 || toasts[0].Type != "info" ||
			toasts[0].Title != "This fusion channel has separate streams; switched to the built-in player" {
			t.Errorf("Fusion fallback active=%v, toasts=%+v", a.player.sessionActive, toasts)
		}
	})
	t.Run("calendar separators", func(t *testing.T) {
		previous := openEPGCalendarFile
		t.Cleanup(func() { openEPGCalendarFile = previous })
		openEPGCalendarFile = os.Remove
		now := time.Now()
		prog := epg.Programme{Title: "Evening news", Start: now.Add(time.Hour), Stop: now.Add(2 * time.Hour)}
		previousLocale := i18n.RuntimeSystemLocale()
		t.Cleanup(func() { i18n.SetRuntimeSystemLocale(previousLocale) })
		i18n.SetRuntimeSystemLocale("ko-KR")
		for _, tc := range []struct{ lang, sep string }{
			{"English", ": "}, {"Deutsch", ": "}, {"Español", ": "}, {"Русский", ": "}, {"ko-KR", ": "},
			{i18n.FollowSystem, ": "}, {"简体中文", "："}, {"繁體中文", "："}, {"繁體中文（香港）", "："}, {"日本語", "："},
		} {
			t.Run(tc.lang, func(t *testing.T) {
				a := &app{}
				a.settings.language = tc.lang
				jobs := make(chan func(), 1)
				a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
				a.addEPGProgrammeToCalendarAsync("News", prog, prog.Stop)
				wave18LaneAReceive(t, jobs)()
				want := i18n.T(tc.lang, "已在日历中打开提醒") + tc.sep + prog.Title
				if toasts := a.pendingToasts; len(toasts) != 1 || toasts[0].Type != "success" || toasts[0].Title != want {
					t.Errorf("calendar toasts = %+v, want %q", toasts, want)
				}
			})
		}
	})
}
