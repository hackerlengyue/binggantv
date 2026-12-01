package main

import (
	"context"
	"maps"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/store"
	"binggantv/internal/subtitle"
)

func wave33LaneDCommitMerge(t *testing.T, a *app, backup *store.Store) store.BackupRestoreSummary {
	t.Helper()
	raw, err := backup.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	summary, err := a.restoreBackup(a.store, raw, store.BackupRestoreMerge)
	if err != nil {
		t.Fatal(err)
	}
	return summary
}

func TestWave33LaneDASROptionsKeepEmbeddedCaptions(t *testing.T) {
	for _, option := range []string{"punctuation", "display mode"} {
		t.Run(option, func(t *testing.T) {
			a := newApp()
			a.settingsCategoryID = "ai"
			a.settings.subDisplayMode = "实时模式"
			a.player.sessionActive, a.player.subFromEmbedded = true, true
			a.player.subtitleMode = 1
			view := ui.NewTester(a.settingsWindowView, 1000, 1100)
			req, gen := a.player.loadReqID, a.player.subGen
			if option == "punctuation" {
				before := a.settings.enableSubPunctuation
				wave8LaneAClick(t, view, "切换标点恢复")
				if a.settings.enableSubPunctuation == before {
					t.Fatal("punctuation switch did not change")
				}
			} else {
				wave8LaneAClick(t, view, "实时模式")
				wave8LaneAClick(t, view, "稳定模式")
				if a.settings.subDisplayMode != "稳定模式" {
					t.Fatal("display mode did not change")
				}
			}
			a.applyEmbeddedCueBatch(req, gen, []subtitle.Cue{{Text: "next cue"}})
			if len(a.player.subCues) != 1 || a.player.subCues[0].Text != "next cue" {
				t.Fatal("the next batch from the active embedded track was discarded")
			}
		})
	}
}

func TestWave33LaneDMergeCaptionModes(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mode, want   int
		sidecar, off bool
	}{
		{"live ASR", 2, 2, false, false},
		{"embedded track", 1, 1, false, false},
		{"bilingual ASR", 3, 3, false, false},
		{"bilingual sidecar", 3, 3, true, false},
		{"subtitles disabled by restore", 2, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openMemoryStore(t)
			a := newAppWithStore(st)
			a.settings.autoRealtimeSubtitle = true
			// The player menu can select bilingual mode independently of the default.
			a.settings.enableSubTranslation = false
			a.settings.asrModelName = "英语流式"
			a.settings.enableEPG = false
			a.player.channel = model.Channel{model.KeyURL: "https://channel.invalid/live"}
			a.player.sessionActive, a.player.playing = true, true
			a.player.subtitleMode = tc.mode
			// Exercise capture setup without running FFmpeg or requiring an installed ASR model.
			workerCtx, stopWorkers := context.WithCancel(context.Background())
			stopWorkers()
			a.appCtx = workerCtx
			a.dispatchFn = func(func()) {}
			t.Cleanup(a.stopPlayerSubtitles)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.mode == 1 {
				a.player.subEmbedCancel = cancel
				a.player.subFromEmbedded = true
				a.player.subCues = []subtitle.Cue{{Text: "before merge"}}
			} else if tc.sidecar {
				a.player.subCues = []subtitle.Cue{{Text: "from file"}}
			} else {
				a.player.subSession = subtitle.NewLiveASRSession(subtitle.LiveASRConfig{}, nil)
				a.player.subASRCancel = cancel
			}

			backup := openMemoryStore(t)
			source := newAppWithStore(backup)
			source.settings = a.settings
			if tc.off {
				source.settings.subtitleSelection = "关闭"
			}
			if err := source.persistUIState(); err != nil {
				t.Fatal(err)
			}
			sum := wave33LaneDCommitMerge(t, a, backup)
			a.applyRestoredBackupState(store.BackupRestoreMerge, sum)
			if !a.player.sessionActive || a.player.subtitleMode != tc.want {
				t.Fatalf("active=%v mode=%d, want active with mode %d", a.player.sessionActive, a.player.subtitleMode, tc.want)
			}
			switch {
			case tc.off:
				if ctx.Err() == nil || a.player.subSession != nil {
					t.Fatal("restored off setting kept live ASR")
				}
			case tc.mode == 1:
				if ctx.Err() == nil || a.player.subEmbedCancel == nil || !a.player.subFromEmbedded {
					t.Fatal("embedded extraction was not rearmed")
				}
				a.applyEmbeddedCueBatch(a.player.loadReqID, a.player.subGen, []subtitle.Cue{{Text: "after merge"}})
				if len(a.player.subCues) != 1 || a.player.subCues[0].Text != "after merge" {
					t.Fatal("rearmed embedded extractor could not publish its next cue")
				}
			case tc.sidecar:
				if !a.hasImportedSubtitleCues() || a.player.subCues[0].Text != "from file" || a.player.subSession != nil {
					t.Fatal("sidecar no longer owns the captions")
				}
			default:
				if a.player.subSession == nil || a.player.subASRCancel == nil {
					t.Fatal("surviving playback lost its live ASR capture")
				}
			}
		})
	}
}

func TestWave33LaneDMergeProxyEditor(t *testing.T) {
	for _, timing := range []string{"save before UI reload", "reconcile open editor", "unchanged editor"} {
		t.Run(timing, func(t *testing.T) {
			st := openMemoryStore(t)
			p, err := st.SaveUserProxy(model.UserProxy{
				ID: "p", Name: "original", Host: "old.invalid", Port: "8080",
				Username: "old-user", Password: "old-pass",
			})
			if err != nil {
				t.Fatal(err)
			}
			a := newAppWithStore(st)
			a.settingsCategoryID = "advanced"
			t.Cleanup(a.clearProxySheetState)
			view := ui.NewTester(a.settingsWindowView, 1000, 2400)
			wave8LaneAClick(t, view, "编辑")
			if a.proxyEditID != p.ID {
				t.Fatal("proxy editor did not open")
			}
			a.proxyFormName = "rename draft"
			backup := openMemoryStore(t)
			if timing != "unchanged editor" {
				p.Host, p.Username, p.Password = "new.invalid", "new-user", "new-pass"
			}
			if _, err := backup.SaveUserProxy(p); err != nil {
				t.Fatal(err)
			}
			sum := wave33LaneDCommitMerge(t, a, backup)
			if timing == "save before UI reload" {
				a.saveUserProxyForm()
			}
			a.applyRestoredBackupState(store.BackupRestoreMerge, sum)
			if timing == "unchanged editor" {
				if a.settingsSubSheet != "proxy" || a.proxyFormName != "rename draft" {
					t.Fatal("merge discarded unchanged proxy's draft")
				}
				return
			}
			if a.proxyEditID != "" || a.settingsSubSheet == "proxy" || a.proxyFormPass != "" {
				t.Error("changed proxy retained its stale editor")
			}
			rows, err := st.ListUserProxies()
			if err != nil || len(rows) != 1 || rows[0].Host != p.Host || rows[0].Username != p.Username || rows[0].Password != p.Password || rows[0].Name != p.Name {
				t.Fatal("restored proxy was overwritten")
			}
		})
	}
}

func TestWave33LaneDMergeChannelDetail(t *testing.T) {
	st, backup := openMemoryStore(t), openMemoryStore(t)
	ch := model.Channel{model.KeyEntryID: "stable", model.KeyName: "old", model.KeyURL: "https://old.invalid/live"}
	cfg := &model.Config{ID: "cfg", Type: model.ConfigTypeBlank, Channels: []model.Channel{ch}}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	a := newAppWithStore(st)
	a.openChannelDetailModal(cfg.ID, ch)
	ch[model.KeyURL], ch[model.KeyName] = "https://new.invalid/live", "new"
	cfg.Channels = []model.Channel{ch}
	if err := backup.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	sum := wave33LaneDCommitMerge(t, a, backup)
	a.applyRestoredBackupState(store.BackupRestoreMerge, sum)
	row := a.findConfigByID(cfg.ID).Channels[0]
	if !a.detailChModalOpen || a.detailCh.URL() != ch.URL() || !maps.Equal(a.detailCh, row) {
		t.Fatal("dialog did not receive the restored channel")
	}
	row[model.KeyName] = "later"
	if a.detailCh.Name() != "new" {
		t.Fatal("dialog aliases the catalog row")
	}
}
