package main

import (
	"context"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

func TestWave34QA69LocalizedErrors(t *testing.T) {
	for _, key := range []string{
		"请先在设置中添加与快速播放相同的代理，再导入订阅。",
		"数据存储未初始化",
		"缺少频道信息",
	} {
		en := i18n.T("en", key)
		for _, lang := range i18n.SupportedLanguages() {
			if lang.Code == i18n.LangZhHans {
				continue
			}
			got := i18n.T(lang.SettingValue, key)
			if got == "" || got == key || (lang.Code != i18n.LangEn && got == en) {
				t.Errorf("%s missing translation for %q: %q", lang.Code, key, got)
			}
		}
	}
}

func TestWave34QA69SplitNativeHLSChecking(t *testing.T) {
	for _, action := range []string{"suspend", "reload"} {
		t.Run(action, func(t *testing.T) {
			a := splitNativeTestApp(t)
			surface := newFakeNativePlayerSurface("test-native")
			installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return surface, nil })
			a.assignSplitSlotChannel(0, "", splitNativeTestChannel("Live HLS", 0))
			s := a.splitState()
			slot := &s.slots[0]
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			slot.nativeHLS, slot.cancel = nativeHLSChecking, cancel
			slot.nativeSnap = player.BackendSnapshot{State: "playing", DurationSec: 36, PositionSec: 6}
			if splitSlotFinite(slot) || splitSlotPlayerStartPoint(slot).position != 0 {
				t.Error("a probe in progress exposed the sliding window as seekable")
			}
			startID := slot.startID
			if action == "suspend" {
				if !a.pauseSplitSlotsForSuspend() || !slot.powerPaused {
					t.Fatal("suspend did not pause the tile")
				}
				if slot.cancel != nil || slot.nativeHLS != nativeHLSUnknown {
					t.Fatal("suspend did not clear the in-flight probe")
				}
				a.finishSplitNativeHLSProbe(startID, s.windowGen, true)
				if slot.nativeHLS != nativeHLSUnknown {
					t.Error("a suspended tile retained its probe classification")
				}
			} else {
				cur := a.settings
				cur.hardwareDecode = !cur.hardwareDecode
				a.splitApplySettings(a.settings, cur)
				if slot.startID == startID {
					t.Fatal("settings change did not restart the tile")
				}
			}
			if ctx.Err() != context.Canceled || slot.cancel != nil || slot.wakePosition != 0 {
				t.Errorf("probe error=%v, cancel retained=%t, wake position=%v", ctx.Err(), slot.cancel != nil, slot.wakePosition)
			}
		})
	}
}

func TestWave34QA69FusionCancelAfterFailedSave(t *testing.T) {
	for _, action := range []string{"cancel", "escape"} {
		t.Run(action, func(t *testing.T) {
			a := newWave21LaneBPlayer(t)
			a.settings.language = "en"
			ch := a.player.channel
			ch[model.KeyFusionVideo], ch[model.KeyFusionAudio] = ch.URL(), "https://example.test/audio"
			// A read from an unavailable store would return this channel default
			// instead of the saved zero.
			ch[model.KeyAudioDelay] = "75"
			if err := a.saveFusionCalibrationOffset(); err != nil {
				t.Fatal(err)
			}
			engine := player.NewFusionSyncEngine(nil, nil)
			a.player.fusionEngine = engine
			a.openFusionCalibration()
			a.applyFusionCalibrationStep(200, time.Now())
			if engine.EffectiveOffsetMs() != 200 {
				t.Fatal("draft was not previewed on the engine")
			}
			healthy := a.store
			a.store = nil
			defer func() { a.store = healthy }()
			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 720)
			if err := view.Click(a.trPlayer("保存 (Enter)")); err != nil {
				t.Fatal(err)
			}
			view.Frame()
			ex := a.playerExtra()
			if !ex.fusionCalOpen || ex.fusionCalDraftMs != 200 || !view.HasText("Failed to save: Data store not initialized") {
				t.Errorf("failed save: open=%t draft=%d error=%q", ex.fusionCalOpen, ex.fusionCalDraftMs, ex.fusionCalSaveErr)
			}
			if action == "escape" {
				view.Key(0, ui.KeyEscape)
			} else if err := view.Click(a.trPlayer("取消 (Esc)")); err != nil {
				t.Fatal(err)
			}
			if ex.fusionCalOpen || ex.fusionCalSaveErr != "" || a.player.audioOffsetM != 0 || engine.EffectiveOffsetMs() != 0 {
				t.Fatalf("cancel: open=%t error=%q offset=%d engine=%d", ex.fusionCalOpen, ex.fusionCalSaveErr, a.player.audioOffsetM, engine.EffectiveOffsetMs())
			}
		})
	}
}
