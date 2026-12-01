package main

import (
	"context"
	"runtime"
	"testing"
	"time"

	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

// The caller holds a read lock. Once TryRLock fails, the writer must be queued
// behind that reader and would reject an independent nested read lock.
func wave25LaneDQueueRestore(t *testing.T, a *app) <-chan struct{} {
	t.Helper()
	if a.storeRestoreMu.TryLock() {
		a.storeRestoreMu.Unlock()
		t.Fatal("restore queued outside a store barrier")
	}
	acquired := make(chan struct{})
	go func() {
		a.storeRestoreMu.Lock()
		a.storeRestoreMu.Unlock()
		close(acquired)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for a.storeRestoreMu.TryRLock() {
		a.storeRestoreMu.RUnlock()
		if time.Now().After(deadline) {
			t.Fatal("restore writer did not queue")
		}
		runtime.Gosched()
	}
	return acquired
}

func TestWave25LaneDResetSettingsWithQueuedRestore(t *testing.T) {
	for _, mode := range []string{"synchronous playback", "playback with EPG"} {
		t.Run(mode, func(t *testing.T) {
			a, _, _ := round70TestApp(t, player.BackendSnapshot{State: "playing", PositionSec: 44, DurationSec: 100})
			a.store = openMemoryStore(t)
			a.settings = defaultUISettings()
			a.settings.hardwareDecode = !a.settings.hardwareDecode // Force a restart on reset.
			a.disableVideoOpen = true

			// Restart checkpoints the first route, then the missing URL triggers a
			// failover that loads both the saved offset and resume for the next route.
			first := model.Channel{model.KeyName: "Unavailable", model.KeyMediaID: "first"}
			second := model.Channel{model.KeyName: "Alternate", model.KeyURL: "https://example.test/alternate.m3u8"}
			first.SetSubChannels([]model.Channel{second})
			a.player.channel = first
			a.player.configID = "merge"
			firstProgress, _ := a.currentPlaybackProgressID()
			a.player.activeRoute = 1
			secondProgress, _ := a.currentPlaybackProgressID()
			calibrationKey := a.activeRouteFusionCalibrationKey(second)
			a.player.activeRoute = 0
			if firstProgress == "" || secondProgress == "" || firstProgress == secondProgress || calibrationKey == "" {
				t.Fatal("expected distinct progress IDs and an alternate calibration key")
			}
			if err := a.store.SavePlaybackProgress(wave18LaneAProgress(secondProgress, 61)); err != nil {
				t.Fatal(err)
			}
			if err := a.store.SaveFusionCalibration(model.FusionCalibration{ChannelKey: calibrationKey, AudioDelayMs: 127}); err != nil {
				t.Fatal(err)
			}

			var epgJobs chan func()
			var member *model.Config
			if mode == "playback with EPG" {
				if err := a.store.SaveConfig(&model.Config{
					ID: "member", Type: model.ConfigTypeBlank, Channels: []model.Channel{second},
				}); err != nil {
					t.Fatal(err)
				}
				summaries, err := a.store.ListConfigSummaries()
				if err != nil || len(summaries) != 1 || summaries[0].ChannelCount != 1 || len(summaries[0].Channels) != 0 {
					t.Fatalf("expected a lazy EPG member, got %v (error %v)", summaries, err)
				}
				member = summaries[0]
				a.setConfigs([]*model.Config{{ID: "merge", Type: model.ConfigTypeMerge, MergeSourceIDs: []string{member.ID}}, member})
				a.epgMgr = epg.NewManager("", time.Hour)
				ctx, cancel := context.WithCancel(t.Context())
				cancel() // Keep synchronous source resolution and skip network requests.
				a.appCtx = ctx
				epgJobs = make(chan func(), 1)
				a.setWindowHooks(windowHooks{dispatch: func(fn func()) { epgJobs <- fn }})
			}

			var acquired <-chan struct{}
			a.onCollapsedChange = func(bool) { acquired = wave25LaneDQueueRestore(t, a) }
			a.performResetSettings()
			if acquired == nil {
				t.Fatal("reset did not reach the restore queue point")
			}
			wave18LaneAReceive(t, acquired)
			if !a.waitStoreWrites(3 * time.Second) {
				t.Fatal("reset or its playback checkpoint leaked a tracked store write")
			}
			if a.uiStoreBarrierDepth != 0 {
				t.Errorf("barrier depth after reset = %d, want 0", a.uiStoreBarrierDepth)
			}
			if a.player.activeRoute != 1 || a.player.resumeSec != 61 || a.player.audioOffsetM != 127 {
				t.Errorf("reset left route=%d resume=%v offset=%d, want route=1 resume=61 offset=127",
					a.player.activeRoute, a.player.resumeSec, a.player.audioOffsetM)
			}
			wave18LaneACheckProgress(t, a.store, firstProgress, 44)
			if member != nil {
				wave18LaneAReceive(t, epgJobs)()
				if !a.channelsLoaded[member.ID] || len(member.Channels) != 1 || member.Channels[0].URL() != second.URL() {
					t.Errorf("reset did not hydrate the merge member for EPG: %v", member.Channels)
				}
			}
		})
	}
}

func TestWave25LaneDNestedPlayerStoreAccessWithQueuedRestore(t *testing.T) {
	a, legacyID, progressID := wave18LaneALookbackApp(t)
	const key = "fusion:fixture"
	if err := a.store.SaveFusionCalibration(model.FusionCalibration{ChannelKey: key, AudioDelayMs: -89}); err != nil {
		t.Fatal(err)
	}
	finish, err := a.beginUIStoreBarrier("")
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	acquired := wave25LaneDQueueRestore(t, a)

	if got := a.savedFusionAudioOffsetMs(key, "", 0); got != -89 {
		t.Errorf("nested calibration offset = %d, want -89", got)
	}
	a.tryApplySavedPlaybackProgress(progressID, a.storeEpoch.Load())
	if a.player.resumeSec != 36 {
		t.Errorf("nested resume lookup = %v, want 36", a.player.resumeSec)
	}
	wave18LaneACheckProgress(t, a.store, legacyID, 0)
	wave18LaneACheckProgress(t, a.store, progressID, 36)
	a.persistPlaybackProgress(wave18LaneAProgress(progressID, 48))
	wave18LaneACheckProgress(t, a.store, progressID, 48)
	if len(a.pendingToasts) != 0 || a.uiStoreBarrierDepth != 1 {
		t.Errorf("nested calls left toasts=%v and barrier depth=%d", a.pendingToasts, a.uiStoreBarrierDepth)
	}
	if a.storeRestoreMu.TryRLock() {
		a.storeRestoreMu.RUnlock()
		t.Error("nested calls released the outer lock, letting the queued writer through")
	}
	finish()
	wave18LaneAReceive(t, acquired)
	if !a.waitStoreWrites(3 * time.Second) {
		t.Fatal("nested calls leaked a tracked store write")
	}
}

func TestWave25LaneDPlayerStoreAccessRefused(t *testing.T) {
	for _, state := range []string{"restoring", "shutting down", "writes closed"} {
		t.Run(state, func(t *testing.T) {
			a, legacyID, progressID := wave18LaneALookbackApp(t)
			const key = "fusion:fixture"
			if err := a.store.SaveFusionCalibration(model.FusionCalibration{ChannelKey: key, AudioDelayMs: 89}); err != nil {
				t.Fatal(err)
			}
			wave17LaneCGuardStore(t, a, state)

			if got := a.savedFusionAudioOffsetMs(key, "", -20000); got != -15000 {
				t.Errorf("refused calibration offset = %d, want clamped fallback -15000", got)
			}
			a.tryApplySavedPlaybackProgress(progressID, a.storeEpoch.Load())
			a.persistPlaybackProgress(wave18LaneAProgress(legacyID, 48))
			if a.player.resumeSec != 0 || len(a.pendingToasts) != 0 || a.uiStoreBarrierDepth != 0 {
				t.Errorf("refused calls left resume=%v toasts=%v barrier depth=%d", a.player.resumeSec, a.pendingToasts, a.uiStoreBarrierDepth)
			}
			wave18LaneACheckProgress(t, a.store, legacyID, 36)
			wave18LaneACheckProgress(t, a.store, progressID, 0)
			if state != "restoring" {
				a.settings.language = "English"
				a.performResetSettings()
				if a.settings.language != "English" || len(a.pendingToasts) != 0 {
					t.Errorf("blocked reset changed language to %q or queued a toast: %v", a.settings.language, a.pendingToasts)
				}
				if !a.storeRestoreMu.TryLock() {
					t.Fatal("refused access retained the restore read lock")
				}
				a.storeRestoreMu.Unlock()
			}
		})
	}
}

func TestWave25LaneDResetSettingsWithoutStore(t *testing.T) {
	a := &app{settings: defaultUISettings(), collapsed: true}
	t.Cleanup(a.clearPlayerExtra)
	a.settings.language = "English"
	a.performResetSettings()
	if a.settings.language != defaultUISettings().language || a.collapsed {
		t.Errorf("reset without a store left language=%q collapsed=%v", a.settings.language, a.collapsed)
	}
}
