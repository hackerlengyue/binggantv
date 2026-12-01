package main

import (
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/source"
)

func TestConfigRenamePreservesArchivedMergeMembers(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	member := &model.Config{ID: "member", Title: "Archived source", Type: model.ConfigTypeBlank, Archive: true}
	merge := &model.Config{ID: "merge", Title: "Original", Type: model.ConfigTypeMerge, MergeSourceIDs: []string{member.ID}}
	for _, cfg := range []*model.Config{member, merge} {
		if err := a.saveAndActivateConfig(cfg, false); err != nil {
			t.Fatal(err)
		}
	}
	a.openEditConfigModal(a.findConfigByID(merge.ID))
	tt := ui.NewTester(a.configFormWindowView, 720, 860)
	tt.Frame()
	a.editCfgTitle = "Renamed merge"
	a.saveEditedConfig()
	saved, err := a.store.GetConfig(merge.ID)
	if err != nil || saved.Title != "Renamed merge" || !slices.Equal(saved.MergeSourceIDs, []string{member.ID}) {
		t.Fatalf("merge rename lost archived member: %+v err=%v form=%q", saved, err, a.editCfgError)
	}
}

func TestConfigSmartPlayUsesDirectMode(t *testing.T) {
	a := newApp()
	a.settings.useSystemHTTPProxy = true
	a.settings.useCustomProxy, a.settings.customProxyType, a.settings.customProxyAddr = true, "HTTP", "127.0.0.1:8181"
	a.openAddConfigModal(0)
	a.formURL, a.formProxyChoice = "https://example.test/live.m3u8", proxyChoiceDirect
	a.playSmartSingleStream()
	ch := a.player.channel
	if ch == nil {
		t.Fatalf("direct playback did not start: %q", a.formError)
	}
	if proxy, err := a.resolveProxyURLForChannel(nil, ch); proxy != "" || err != nil || !a.disableSystemProxyForChannel(nil, ch) {
		t.Fatalf("direct playback inherited proxy %q, err=%v", proxy, err)
	}
}

func TestConfigProbeClearedOnHeaderEdit(t *testing.T) {
	a := newApp()
	a.openAddConfigModal(0)
	a.formAdvancedOpen = true
	a.formURL = "https://example.test/live"
	a.formUA = "Original-UA"
	a.setAddLinkProbe(modalLinkProbe{kind: source.SniffOutcomeSingleStream, url: a.formURL})
	tt := ui.NewTester(a.configFormWindowView, 800, 1000)
	focusWave3Input(t, tt, "User-Agent")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("Changed-UA")
	if a.formUA != "Changed-UA" || a.addLinkProbeView().url != "" {
		t.Fatalf("edited request keeps previous classification: ua=%q probe=%+v", a.formUA, a.addLinkProbeView())
	}
}

func TestConfigFormsValidateHeadersAndShowLocalEPG(t *testing.T) {
	a := newApp()
	a.openAddConfigModal(0)
	a.formURL, a.formHeaders = "https://example.test/list.m3u", "Broken header"
	a.submitRemoteConfig()
	if a.formError == "" || a.addModalBusy {
		t.Fatal("malformed custom header was silently dropped")
	}
	if !validCustomHeaderLines("X-Valid=one\nX-Other: two", true) {
		t.Fatal("documented header assignments should validate")
	}
	a.openAddConfigModal(1)
	tt := ui.NewTester(a.configFormWindowView, 680, 710)
	if !tt.HasText("专属 EPG 地址") {
		t.Fatal("fresh local import does not offer an EPG field")
	}
	a.closeAddConfigModal()
	a.settings.showConfigTab = false
	a.guideModalOpen = true
	tt = ui.NewTester(a.view, 1080, 720)
	if tt.HasText("前往配置中心") || !tt.HasText("添加订阅配置") {
		t.Fatal("guide offered navigation to the hidden Configs tab")
	}
}

func TestConfigStalkerMACAndEditableCommandOnlyChannel(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	cfg := &model.Config{
		ID: "stalker", Type: model.ConfigTypeStalker, Title: "Portal", RemoteURL: "https://example.test/portal", Password: "00-1a-79-00-00-01",
		Channels: []model.Channel{{model.KeyName: "Before", model.KeyStalkerCmd: "ffmpeg command-only"}},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatal(err)
	}
	a.openAddConfigModal(5)
	a.formURL, a.formMAC = cfg.RemoteURL, "00:1A:79:too-short"
	a.submitStalkerConfig()
	if a.formError == "" || a.addModalBusy {
		t.Fatal("invalid MAC attempted import")
	}
	a.formMAC = "001A79000001"
	a.submitStalkerConfig()
	if !a.duplicateConfigPromptOpen() || a.addModalBusy {
		t.Fatal("unseparated MAC did not match an already imported portal")
	}
	a.closeAddConfigModal()

	current := a.findConfigByID(cfg.ID)
	a.openEditChannelModal(cfg.ID, current.Channels[0], false)
	a.editChName = "After"
	a.saveEditedChannel()
	reloaded, err := a.store.GetConfig(cfg.ID)
	if err != nil || reloaded.Channels[0].Name() != "After" || reloaded.Channels[0][model.KeyStalkerCmd] == "" {
		t.Fatalf("command-only channel rename failed: cfg=%+v err=%v form=%q", reloaded, err, a.editChError)
	}
}

func TestConfigChannelRenamePreservesLocalFavoriteAndPreferences(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	file := model.Channel{model.KeyName: "File", model.KeyURL: "file:///tmp/movie.mp4"}
	if _, err := a.store.ToggleFavorite(file); err != nil {
		t.Fatal(err)
	}
	if err := a.reloadFavoritesFromStore(); err != nil {
		t.Fatal(err)
	}
	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChName = "New title"
	a.saveEditedChannel()
	if a.editChModalOpen || a.favorites[0].Channel.Name() != "New title" || a.favorites[0].Channel.URL() != file.URL() {
		t.Fatalf("local favorite rename failed: %v form=%q", a.favorites, a.editChError)
	}

	cfg := &model.Config{ID: "local", Type: model.ConfigTypeBlank, Channels: []model.Channel{
		{model.KeyName: "Before", model.KeyURL: "https://example.test/live", model.KeyEntryID: "channel"},
	}}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatal(err)
	}
	ch := a.findConfigByID(cfg.ID).Channels[0]
	a.setPersistedChannelASRModel(ch.Key(), "cantonese") // Legacy preference.
	if err := a.store.SaveFusionCalibration(model.FusionCalibration{ChannelKey: ch.Key(), AudioDelayMs: 125}); err != nil {
		t.Fatal(err)
	}
	a.openEditChannelModal(cfg.ID, ch, false)
	a.editChName = "After"
	a.saveEditedChannel()
	renamed := a.findConfigByID(cfg.ID).Channels[0]
	a.player.configID, a.player.channel = cfg.ID, renamed
	stableKey := channelPreferenceEntryKey(cfg.ID, renamed)
	if a.channelASRModel(renamed) != "cantonese" || a.channelASRModelMap[stableKey] != "cantonese" {
		t.Fatal("ASR model did not follow the stable entry")
	}
	if cal, ok, err := a.store.GetFusionCalibration(stableKey); !ok || err != nil || cal.AudioDelayMs != 125 {
		t.Fatalf("audio calibration did not migrate: %+v %t %v", cal, ok, err)
	}
}

func TestConfigChannelDetailDisplaysAlternateRouteCount(t *testing.T) {
	a := newApp()
	ch := model.Channel{model.KeyName: "Station", model.KeyURL: "https://example.test/primary"}
	ch.SetSubChannels([]model.Channel{{model.KeyURL: "https://example.test/backup"}})
	a.openChannelDetailModal("", ch)
	tt := ui.NewTester(a.view, 1080, 900)
	if !tt.HasText("备选线路") || !tt.HasText("1 条") || tt.HasText("2 条") {
		t.Fatalf("incorrect alternate route count: %q", tt.Texts())
	}
}
