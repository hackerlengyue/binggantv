package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

func TestWave16LaneAOSVersion(t *testing.T) {
	packaged := (&mygo.Application{}).Version()
	previous := mygo.App.Version()
	t.Cleanup(func() { mygo.App.SetVersion(previous) })
	m := &windowManager{app: &app{settings: uiSettings{language: "English"}}}

	// An ordinary test build uses a runtime version. Running with MyGo's
	// packaging linker flags also checks that metadata wins over the override.
	mygo.App.SetVersion("42.7.3")
	want := "42.7.3"
	if packaged != "" {
		want = strings.TrimPrefix(strings.TrimSpace(packaged), "v")
	}
	t.Run("startup and About", func(t *testing.T) {
		defer m.initDesktopOSIntegration()()
		if got := mygo.App.Version(); got != want {
			t.Errorf("App.Version() = %q, want %q", got, want)
		}
		if got := desktopAboutPanelOptions("English").ApplicationVersion; got != want {
			t.Errorf("About version = %q, want %q", got, want)
		}
	})
	t.Run("unpackaged fallback", func(t *testing.T) {
		if packaged != "" {
			t.Skip("MyGo package metadata is present")
		}
		mygo.App.SetVersion("")
		if got := desktopAboutPanelOptions("English").ApplicationVersion; got != desktopAppVersion {
			t.Errorf("About version = %q, want %q", got, desktopAppVersion)
		}
		defer m.initDesktopOSIntegration()()
		if got := mygo.App.Version(); got != desktopAppVersion {
			t.Errorf("App.Version() = %q, want %q", got, desktopAppVersion)
		}
	})
}

func TestWave16LaneANetworkRecovery(t *testing.T) {
	const networkError = "dial tcp: network is unreachable"
	tests := []struct {
		name      string
		change    func(*splitSlot)
		suspended bool
	}{
		{name: "VOD", change: func(s *splitSlot) { (*s.channel)[model.KeyMediaMode] = "vod" }},
		{name: "finite native playback", change: func(s *splitSlot) {
			s.nativeSurf = &fakeNativePlayerSurface{}
			s.nativeSnap = player.BackendSnapshot{DurationSec: 60}
		}},
		{name: "loading", change: func(s *splitSlot) { s.loading = true }},
		{name: "power paused", change: func(s *splitSlot) { s.powerPaused = true }},
		{name: "empty", change: func(s *splitSlot) { s.channel = nil }},
		{name: "no error", change: func(s *splitSlot) { s.errMsg = "" }},
		{name: "local origin refusal", change: func(s *splitSlot) {
			// The failure can outlive the language it was rendered in.
			s.errMsg = i18n.T("日本語", remoteLocalPlaybackError)
		}},
		{name: "unsupported protocol", change: func(s *splitSlot) {
			s.errMsg = "Playback startup failed: 不支持的流媒体协议或地址格式"
		}},
		{name: "proxy protocol policy", change: func(s *splitSlot) {
			s.errMsg = "Playback startup failed: 代理设置不支持非 HTTP/HTTPS 协议流（禁止回退直连）"
		}},
		{name: "permanent HTTP refusal", change: func(s *splitSlot) {
			s.errMsg = "HTTP status 403"
		}},
		{name: "system suspended", suspended: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &app{settings: uiSettings{language: "English"}}
			var refreshes int
			state := &desktopMediaPowerState{
				hooks:     desktopMediaPowerHooks{refreshNetwork: func() { refreshes++ }},
				online:    true,
				suspended: tt.suspended,
			}
			desktopMediaPowerByApp.Store(a, state)
			t.Cleanup(func() { desktopMediaPowerByApp.Delete(a) })

			split := a.splitState()
			t.Cleanup(a.closeSplitRuntime)
			for i := range split.slots {
				ch := model.Channel{model.KeyURL: "https://example.test/live.m3u8"}
				split.slots[i] = splitSlot{channel: &ch, errMsg: networkError, liveReconnects: 2}
			}
			if tt.change != nil {
				tt.change(&split.slots[1])
			}
			skipped := split.slots[1]
			split.slots[2] = splitSlot{}

			var started []int
			previous := splitSlotPlaybackFn
			t.Cleanup(func() { splitSlotPlaybackFn = previous })
			splitSlotPlaybackFn = func(_ *app, idx int, _ model.Channel) {
				started = append(started, idx)
				if got := split.slots[idx].liveReconnects; got != 0 {
					t.Errorf("slot %d started with %d used reconnects", idx, got)
				}
			}

			state.networkChanged(a, mygo.NetworkStatus{Online: false})
			if len(started) != 0 {
				t.Fatalf("offline event started slots %v", started)
			}
			state.networkChanged(a, mygo.NetworkStatus{Online: true})
			state.networkChanged(a, mygo.NetworkStatus{Online: true, Metered: true})
			if refreshes != 2 {
				t.Errorf("network refreshed %d times, want one refresh per online transition", refreshes)
			}
			var want []int
			if !tt.suspended {
				want = []int{0, 3}
			}
			if !slices.Equal(started, want) {
				t.Errorf("restarted slots = %v, want %v", started, want)
			}
			if got := split.slots[1]; got.liveReconnects != skipped.liveReconnects || got.errMsg != skipped.errMsg || got.startID != skipped.startID {
				t.Error("network recovery changed a skipped slot")
			}
		})
	}
}

func TestWave16LaneASettingsWindowClose(t *testing.T) {
	for _, tt := range []struct {
		name, sheet, wantMsg string
		downloading          bool
	}{
		{name: "translator open", sheet: "translator"},
		{name: "no sheet"},
		{name: "ASR download active", sheet: "asr", downloading: true, wantMsg: "Downloading"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := &app{
				settingsSubSheet: tt.sheet,
				subTestGen:       17,
				subTestBusy:      true,
				subTestResult:    "previous translation",
				subTestErr:       "previous failure",
				asrDownloading:   tt.downloading,
				asrDownloadMsg:   "Downloading",
			}
			(&windowManager{app: a}).clearSettingsWindowTransientState()
			if a.settingsSubSheet != "" || a.subTestGen != 18 || a.subTestBusy || a.subTestResult != "" || a.subTestErr != "" {
				t.Errorf("Settings close left translator state: sheet=%q generation=%d busy=%t result=%q error=%q",
					a.settingsSubSheet, a.subTestGen, a.subTestBusy, a.subTestResult, a.subTestErr)
			}
			if a.asrDownloading != tt.downloading || a.asrDownloadMsg != tt.wantMsg {
				t.Errorf("ASR downloading=%t message=%q, want %t and %q",
					a.asrDownloading, a.asrDownloadMsg, tt.downloading, tt.wantMsg)
			}
		})
	}
}

func TestWave16LaneAMainWindowClose(t *testing.T) {
	for _, tt := range []struct {
		name          string
		hasCfgFormWin bool
	}{
		{name: "embedded config form"},
		{name: "independent config form", hasCfgFormWin: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := &app{
				editCfgModalOpen:          true,
				editChModalOpen:           true,
				configsBatchDeleteOpen:    true,
				configsBatchDeleteIDs:     []string{"config"},
				configsBatchDeleteTargets: []configDeleteTarget{{id: "config"}},
				catModalOpen:              true,
				catRenameOrig:             "News",
				catRenameNew:              "Local news",
				catModalError:             "Category exists",
				batchMoveModalOpen:        true,
				batchMoveGroup:            "Sports",
			}
			editGen := a.bumpEditChannelModalGen()
			t.Cleanup(a.clearEditChannelModalGen)
			t.Cleanup(func() { pagesExtraByApp.Delete(a) })
			t.Cleanup(a.resetConfigFormTransientState)
			t.Cleanup(func() { a.clearModalWrites(modalWriteEditChannel) })
			t.Cleanup(a.clearFavoriteEditSnapshot)
			a.favorites = []model.Favorite{{Key: "favorite", Channel: model.Channel{model.KeyName: "News"}}}
			a.snapshotFavoriteForEdit("favorite")
			if _, ok := a.favoriteEditSnapshot(); !ok {
				t.Fatal("could not seed the favorite edit snapshot")
			}
			a.setEditConfigOrigin(&model.Config{ID: "config", Title: "Playlist"})
			cfgGen := a.addModalGen
			if !a.beginModalWrite(modalWriteEditChannel, editGen) || !a.beginModalWrite(modalWriteEditConfig, cfgGen) || !a.beginEditConfigSave("config") {
				t.Fatal("could not seed the active form writes")
			}

			(&windowManager{app: a}).clearMainWindowTransientState(false, tt.hasCfgFormWin)
			if a.editChModalOpen || a.editChannelModalGen() <= editGen || a.modalWriteInFlight(modalWriteEditChannel, editGen) {
				t.Error("Main close did not retire the Edit Channel form and its write")
			}
			if _, ok := a.favoriteEditSnapshot(); ok {
				t.Error("Main close kept the favorite edit snapshot")
			}
			if a.configsBatchDeleteOpen || a.configsBatchDeleteIDs != nil || a.configsBatchDeleteTargets != nil {
				t.Error("Main close kept Configs batch-delete state")
			}
			if a.catModalOpen || a.catRenameOrig != "" || a.catRenameNew != "" || a.catModalError != "" || a.batchMoveModalOpen || a.batchMoveGroup != "" {
				t.Error("Main close kept the category or batch-move drafts")
			}
			_, hasOrigin := a.editConfigOrigin()
			if a.editCfgModalOpen != tt.hasCfgFormWin || hasOrigin != tt.hasCfgFormWin ||
				a.editCfgSaving != tt.hasCfgFormWin || a.modalWriteInFlight(modalWriteEditConfig, cfgGen) != tt.hasCfgFormWin {
				t.Errorf("Edit Config state did not match independent window ownership (%t)", tt.hasCfgFormWin)
			}
		})
	}
}
