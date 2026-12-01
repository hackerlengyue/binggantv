package main

import (
	"context"
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/model"
	"binggantv/internal/subtitle"
)

func TestWave21LaneADLNAReceiverRebindsOnRestart(t *testing.T) {
	recv := &dlna.Receiver{ListenAddr: "127.0.0.1:0", DisableSSDP: true}
	t.Cleanup(func() { _ = recv.Stop() })
	a := &app{dlnaRecv: recv}
	dispatched := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { dispatched <- fn }
	start := func() {
		t.Helper()
		a.startDLNAReceiverFromSettings()
		drainDispatchUntil(t, dispatched, 5*time.Second, func() bool { return !a.dlnaRecvTransitioning() })
		if !a.dlnaRecvRunning || a.dlnaRecv != recv {
			t.Fatalf("receiver failed to attach: %q", a.dlnaRecvErr)
		}
	}
	seek := dlna.ReceivedMedia{
		Action: "Seek", MediaGen: 1, URL: "https://example.test/live.m3u8", Position: 5 * time.Second,
	}
	start()
	oldReceive := recv.OnReceive
	oldReceive(seek)
	drainDispatchUntil(t, dispatched, 5*time.Second, func() bool { return a.dlnaPendingSeek != nil })

	a.stopDLNAReceiverFromSettings()
	drainDispatchUntil(t, dispatched, 5*time.Second, func() bool { return !a.dlnaRecvTransitioning() })
	a.dlnaRecv = recv
	start()
	seek.MediaGen++
	seek.Position = 10 * time.Second
	oldReceive(seek)
	if a.dlnaPosKnown.Load() {
		t.Fatal("obsolete callback published a seek after the receiver restarted")
	}
	recv.OnReceive(seek)
	if got := time.Duration(a.dlnaPosNano.Load()); got != seek.Position {
		t.Fatalf("restarted callback published position %v, want %v", got, seek.Position)
	}
	drainDispatchUntil(t, dispatched, 5*time.Second, func() bool { return a.dlnaPendingSeek != nil })
	if got := *a.dlnaPendingSeek; got != seek.Position {
		t.Errorf("player received seek %v, want %v", got, seek.Position)
	}
}

func TestWave21LaneASettingsTranslationToggle(t *testing.T) {
	for _, tc := range []struct {
		name      string
		active    bool
		imported  bool
		enabled   bool
		startMode int
		wantMode  int
	}{
		{name: "enable while idle", startMode: 2, wantMode: 3},
		{name: "disable while idle", enabled: true, startMode: 3, wantMode: 2},
		{name: "enable during playback", active: true, startMode: 2, wantMode: 3},
		{name: "disable during playback", active: true, enabled: true, startMode: 3, wantMode: 2},
		{name: "disable with imported cues", active: true, imported: true, enabled: true, startMode: 3, wantMode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAppWithStore(openMemoryStore(t))
			t.Cleanup(a.clearPlayerExtra)
			a.settingsCategoryID = "ai"
			a.settings.asrModelName = "未选择"
			a.settings.enableSubTranslation = tc.enabled
			a.dispatchFn = func(fn func()) { fn() }
			a.player.channel = model.Channel{model.KeyURL: "https://example.test/live.m3u8"}
			a.player.playing = tc.active
			a.player.sessionActive = tc.active
			a.player.subtitleMode = tc.startMode
			view := ui.NewTester(a.settingsWindowView, 960, 900)
			a.playerExtra().subTransError = "obsolete translation failure"
			if tc.imported {
				a.player.subCues = []subtitle.Cue{{Text: "Imported", Translated: "Previous translation"}}
			}
			capture, cancel := context.WithCancel(context.Background())
			defer cancel()
			var oldSession *subtitle.LiveASRSession
			if tc.active && !tc.imported {
				oldSession = subtitle.NewLiveASRSession(subtitle.LiveASRConfig{}, nil)
				a.player.subSession = oldSession
				a.player.subASRCancel = cancel
			}
			persistGen, subTransGen, subGen := a.uiPersistGen, a.player.subTransGen, a.player.subGen

			if err := view.Click("启用字幕翻译"); err != nil {
				t.Fatal(err)
			}
			view.Frame()
			if a.settings.enableSubTranslation == tc.enabled || a.player.subtitleMode != tc.wantMode {
				t.Errorf("translation toggle yielded enabled=%t and mode=%d, want enabled=%t and mode=%d",
					a.settings.enableSubTranslation, a.player.subtitleMode, !tc.enabled, tc.wantMode)
			}
			if a.player.subTransGen <= subTransGen || a.playerExtra().subTransError != "" {
				t.Errorf("obsolete translation state survived: generation=%d, error=%q", a.player.subTransGen, a.playerExtra().subTransError)
			}
			if got := a.uiPersistGen - persistGen; got != 1 {
				t.Errorf("one switch change scheduled %d Settings writes, want 1", got)
			}
			raw, ok, err := a.store.GetSetting(kvKeyUIState)
			var dto persistedSettingsDTO
			if err != nil || !ok || json.Unmarshal([]byte(raw), &dto) != nil || dto.EnableSubTranslation == tc.enabled {
				t.Errorf("persisted translation enabled=%t, want %t (read error=%v)", dto.EnableSubTranslation, !tc.enabled, err)
			}
			if oldSession != nil {
				if capture.Err() != context.Canceled || a.player.subSession == nil || a.player.subSession == oldSession || a.player.subGen <= subGen {
					t.Error("playback did not re-arm its live subtitle session")
				}
			} else if a.player.subSession != nil || a.player.subGen != subGen {
				t.Error("Settings touched the live subtitle session without live captions")
			}
			if a.player.subASRCancel != nil {
				t.Error("live capture was armed with no selected model")
			}
			if tc.imported && (len(a.player.subCues) != 1 || a.player.subCues[0].Text != "Imported" || a.player.subCues[0].Translated != "") {
				t.Errorf("imported cues after the toggle = %+v", a.player.subCues)
			}
		})
	}
}

func TestWave21LaneASettingsTranslatorCredentialClearsError(t *testing.T) {
	a := newApp()
	t.Cleanup(a.clearPlayerExtra)
	a.settingsCategoryID = "ai"
	a.settingsSubSheet = "translator"
	a.settings.subProvider = "MTranServer"
	a.settings.subMTranCustom = true
	view := ui.NewTester(a.settingsWindowView, 960, 900)
	focusWave3Input(t, view, "API Token（可选）")
	a.playerExtra().subTransError = "obsolete credential failure"
	a.player.subCues = []subtitle.Cue{{Text: "Caption", Translated: "Previous translation"}}
	var invalidated windowScope
	a.invalidateScopeFn = func(scope windowScope) { invalidated |= scope }

	view.Type("updated-test-token")
	view.Frame()
	if a.settings.subMTranKey != "updated-test-token" {
		t.Fatal("translator credential was not updated")
	}
	if a.playerExtra().subTransError != "" || a.player.subCues[0].Translated != "" {
		t.Error("translator credential change retained obsolete translation state")
	}
	if want := winScopePlayer | winScopeSplit; invalidated&want != want {
		t.Errorf("invalidated scopes = %v, want Player and Split", invalidated)
	}
}

func TestWave21LaneADeleteASRModelScrubsChannelOverrides(t *testing.T) {
	for _, tc := range []struct {
		name          string
		async         bool
		activeMatched bool
		globalMatched bool
	}{
		{name: "async active override", async: true, activeMatched: true},
		{name: "sync active override", activeMatched: true},
		{name: "sync global and active override", activeMatched: true, globalMatched: true},
		{name: "async other override", async: true},
		{name: "sync other override"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "mandarin"
			installASRFiles(t, id)
			ta := newRound70ASRTestApp(t)
			a := ta.app
			a.settings = defaultUISettings()
			a.settings.asrModelName = "未选择"
			if tc.globalMatched {
				a.settings.asrModelName = "中文流式"
			}
			if !tc.async {
				a.dispatchFn = nil
				a.dispatchScopedFn = nil
			}
			a.player.channel[model.KeyEntryID] = "test-entry"
			activeKey := a.playbackASRPreferenceKey(a.player.channel.Key())
			want := map[string]string{"kept": "english"}
			if !tc.activeMatched {
				want[activeKey] = "english"
			}
			a.channelASRModelMap = maps.Clone(want)
			a.channelASRModelMap["other-channel"] = id
			a.channelASRModelMap[a.player.channel.Key()] = id
			if tc.activeMatched {
				a.channelASRModelMap[activeKey] = id
			}
			a.persistChannelPreferenceMap(kvKeyChannelASRModels, a.channelASRModelMap)
			a.player.playing = true
			a.player.subtitleMode = 2
			oldSession := subtitle.NewLiveASRSession(subtitle.LiveASRConfig{}, nil)
			a.player.subSession = oldSession
			capture, cancel := context.WithCancel(context.Background())
			defer cancel()
			a.player.subASRCancel = cancel
			spec := round70ASRSpec(t, id)
			var view *ui.Tester
			if !tc.async {
				a.settingsCategoryID = "ai"
				a.asrDeleteConfirmOpen = true
				a.asrDeleteConfirmSpec = spec
				a.asrDeleteConfirmName = "中文流式"
				view = ui.NewTester(a.settingsWindowView, 960, 900)
			}
			persistGen, subTransGen, subGen := a.uiPersistGen, a.player.subTransGen, a.player.subGen

			if tc.async {
				a.deleteASRModelAsync(spec, "中文流式")
				ta.completeDelete(t)
			} else if err := view.Click("确认删除"); err != nil {
				t.Fatal(err)
			}

			if !maps.Equal(a.channelASRModelMap, want) {
				t.Errorf("channel ASR map = %v, want %v", a.channelASRModelMap, want)
			}
			raw, ok, err := a.store.GetSetting(kvKeyChannelASRModels)
			var persisted map[string]string
			if err != nil || !ok || json.Unmarshal([]byte(raw), &persisted) != nil || !maps.Equal(persisted, want) {
				t.Errorf("stored channel ASR map = %s, want %v (read error=%v)", raw, want, err)
			}
			if tc.globalMatched {
				if a.settings.asrModelName != "未选择" || persistedASRModelName(t, a) != "未选择" || a.uiPersistGen != persistGen+1 {
					t.Error("Settings did not persist the cleared global ASR selection exactly once")
				}
			} else if a.settings.asrModelName != "未选择" || a.uiPersistGen != persistGen {
				t.Error("removing channel overrides rewrote the unrelated global selection")
			}
			if tc.activeMatched {
				if capture.Err() != context.Canceled || a.player.subSession == oldSession || a.player.subASRCancel != nil ||
					a.player.subTransGen <= subTransGen || a.player.subGen <= subGen {
					t.Error("the active channel's subtitles did not re-arm with the fallback model")
				}
				if tc.async && a.player.subSession == nil {
					t.Error("the dispatched re-arm did not create a replacement subtitle session")
				}
				if !ta.sawScope(winScopeSettings | winScopePlayer | winScopeSplit) {
					t.Errorf("invalidated scopes = %v, want Settings, Player and Split", ta.tookScopes())
				}
			} else if capture.Err() != nil || a.player.subSession != oldSession || a.player.subGen != subGen || a.player.subTransGen != subTransGen {
				t.Error("deleting another channel's override touched the active subtitle session")
			}
			if !ta.sawScope(winScopePlayer | winScopeSplit) {
				t.Errorf("invalidated scopes = %v, want Player and Split", ta.tookScopes())
			}
		})
	}
}
