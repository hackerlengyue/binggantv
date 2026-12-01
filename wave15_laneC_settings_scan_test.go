package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/scan"
	"binggantv/internal/store"
)

func TestWave15LaneCBackupRestorePlayerAndSheets(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mode         store.BackupRestoreMode
		configExists bool
		sheet        string
		proxyExists  bool
		wantPlayer   bool
		wantSheet    bool
	}{
		{"replace reused IDs", store.BackupRestoreReplace, true, "proxy", true, false, false},
		{"replace deleted IDs", store.BackupRestoreReplace, false, pendingProxyDeletePrefix + "proxy", false, false, false},
		{"merge stale IDs", store.BackupRestoreMerge, false, "proxy", false, false, false},
		{"merge live IDs", store.BackupRestoreMerge, true, "proxy", true, true, true},
		{"merge pending proxy deletion", store.BackupRestoreMerge, true, pendingProxyDeletePrefix + "proxy", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, backup := openMemoryStore(t), openMemoryStore(t)
			ch := model.Channel{model.KeyName: "Before restore", model.KeyURL: "https://example.test/old"}
			oldConfig := &model.Config{ID: "playing", Type: model.ConfigTypeBlank, Channels: []model.Channel{ch}}
			proxy := model.UserProxy{ID: "proxy", Name: "Proxy", Type: "HTTP", Host: "127.0.0.1", Port: "8080"}
			if err := st.SaveConfig(oldConfig); err != nil {
				t.Fatal(err)
			}
			if _, err := st.SaveUserProxy(proxy); err != nil {
				t.Fatal(err)
			}
			a := newAppWithStore(st)
			a.player.configID, a.player.channel, a.player.playlist = oldConfig.ID, ch, []model.Channel{ch}
			a.player.sessionActive = true
			cancelled := false
			a.player.loadCancel = func() { cancelled = true }
			a.settingsSubSheet, a.proxyEditID, a.proxyFormPass = tc.sheet, proxy.ID, "draft password"
			a.dangerConfirmKind, a.resetConfirmOpen = "homepod", true
			if tc.mode == store.BackupRestoreReplace {
				a.settings.homePodMode = !defaultUISettings().homePodMode
			}
			// Remove rows in the store before publication, as when another UI operation
			// has committed a deletion whose completion has not reached the window.
			if !tc.configExists {
				if err := st.DeleteConfig(oldConfig.ID); err != nil {
					t.Fatal(err)
				}
			} else if err := backup.SaveConfig(&model.Config{ID: oldConfig.ID, Type: oldConfig.Type}); err != nil {
				t.Fatal(err)
			}
			if !tc.proxyExists {
				if err := st.DeleteUserProxy(proxy.ID); err != nil {
					t.Fatal(err)
				}
			} else if _, err := backup.SaveUserProxy(proxy); err != nil {
				t.Fatal(err)
			}
			restarts := 0
			originalRestart := settingsHomePodRestart
			settingsHomePodRestart = func(*app) { restarts++ }
			t.Cleanup(func() { settingsHomePodRestart = originalRestart })
			raw, err := backup.ExportBackup()
			if err != nil {
				t.Fatal(err)
			}
			summary, err := a.restoreBackup(st, raw, tc.mode)
			if err != nil {
				t.Fatal(err)
			}
			a.applyRestoredBackupState(tc.mode, summary)

			if tc.wantPlayer {
				if cancelled || !a.player.sessionActive || a.player.configID != oldConfig.ID || a.player.channel == nil || len(a.player.playlist) != 1 {
					t.Error("restore stopped valid playback during merge")
				}
			} else if !cancelled || a.player.sessionActive || a.player.configID != "" || a.player.channel != nil || a.player.playlist != nil || restarts != 0 {
				t.Errorf("restore retained old playback: cancelled=%v, active=%v, config=%q, restarts=%d", cancelled, a.player.sessionActive, a.player.configID, restarts)
			}
			if tc.wantSheet {
				if a.settingsSubSheet != tc.sheet || a.proxyEditID != proxy.ID || a.proxyFormPass != "draft password" {
					t.Error("merge discarded a valid proxy editor")
				}
			} else if a.settingsSubSheet != "" || a.proxyEditID != "" || a.proxyFormPass != "" {
				t.Errorf("restore retained a stale proxy sheet or draft: sheet=%q, proxy=%q", a.settingsSubSheet, a.proxyEditID)
			}
			if tc.mode == store.BackupRestoreReplace && (a.dangerConfirmKind != "" || a.resetConfirmOpen) {
				t.Error("replace retained a destructive confirmation")
			}
		})
	}
}

func TestWave15LaneCASRDownloadSheetDismissal(t *testing.T) {
	for _, method := range []string{"settings Escape", "modal Escape", "backdrop", "header"} {
		t.Run(method, func(t *testing.T) {
			a := newApp()
			a.settings.language = "简体中文"
			a.settingsSubSheet, a.asrDownloadMsg, a.asrDownloading = "asr", "Download in progress", true
			windowCloses := 0
			if method == "settings Escape" {
				win := new(mygo.Window)
				a.setWindowHooks(windowHooks{settingsWin: func() *mygo.Window { return win }})
				originalCloser := settingsWindowCloser
				settingsWindowCloser = func(*mygo.Window) { windowCloses++ }
				t.Cleanup(func() { settingsWindowCloser = originalCloser })
			}
			view := ui.NewTester(func(c *ui.Context) {
				applyAPTVTheme(c, false, a.settings.appearance)
				a.renderSettingsSubSheets(c)
			}, 940, 760)
			dismiss := func() {
				switch method {
				case "settings Escape":
					a.settingsHandleEscape()
				case "modal Escape":
					view.Key(0, ui.KeyEscape)
				case "backdrop":
					view.ClickAt(8, 8)
				case "header":
					if button, ok := view.AccessByRole(ui.RoleButton, "完成"); ok {
						if button.Disabled != a.asrDownloading {
							t.Errorf("header close disabled = %v during download = %v", button.Disabled, a.asrDownloading)
						}
						view.ClickAt(button.Bounds.X+button.Bounds.W/2, button.Bounds.Y+button.Bounds.H/2)
					} else {
						t.Fatal("ASR header close button is missing")
					}
				}
				view.Frame()
			}
			dismiss()
			if windowCloses != 0 || a.settingsSubSheet != "asr" || !view.HasText("Download in progress") || !view.HasText("取消下载") {
				t.Fatal("download progress or cancellation disappeared")
			}
			a.asrDownloading = false
			view.Frame()
			dismiss()
			if windowCloses != 0 || a.settingsSubSheet != "" || a.asrDownloadMsg != "" || view.HasText("语音识别模型") {
				t.Fatal("idle ASR sheet did not close and clear its status")
			}
			if method == "settings Escape" {
				a.settingsHandleEscape()
				if windowCloses != 1 {
					t.Fatal("Escape did not reach the window after the ASR sheet closed")
				}
			}
		})
	}
}

func TestWave15LaneCAboutVersion(t *testing.T) {
	previous := mygo.App.Version()
	t.Cleanup(func() { mygo.App.SetVersion(previous) })
	mygo.App.SetVersion(" v42.7.3 ")
	want := "42.7.3"
	if packaged := (&mygo.Application{}).Version(); packaged != "" {
		// The release build's linker metadata has priority over the runtime
		// override set by desktop initialization.
		want = strings.TrimPrefix(packaged, "v")
	}
	a := newApp()
	a.settings.language = "简体中文"
	view := ui.NewTester(func(c *ui.Context) {
		applyAPTVTheme(c, false, a.settings.appearance)
		ui.Column(c).Fill().Children(func() { a.renderAPTVSettingsAbout(c) })
		a.renderAboutInfoModals(c)
	}, 940, 960)
	if !view.HasText("v" + want) {
		t.Error("About badge does not show the current app version")
	}
	if err := view.Click("复制诊断信息"); err != nil {
		t.Fatal(err)
	}
	if firstLine, _, _ := strings.Cut(view.Clipboard(), "\n"); firstLine != "饼干TV (Cookie TV / binggantv) v"+want {
		t.Errorf("diagnostic version line = %q", firstLine)
	}
	if err := view.Click("更新日志"); err != nil {
		t.Fatal(err)
	}
	if !view.HasText("饼干TV " + want) {
		t.Error("Update Log does not show the current app version")
	}
}

func TestWave15LaneCAppVersionFallback(t *testing.T) {
	if (&mygo.Application{}).Version() != "" {
		t.Skip("fallback applies to unpackaged builds")
	}
	previous := mygo.App.Version()
	t.Cleanup(func() { mygo.App.SetVersion(previous) })
	for _, version := range []string{"", "v", "dev", "vdev", "(devel)"} {
		mygo.App.SetVersion(version)
		if got := settingsAppVersion(); got != "0.1.2" {
			t.Errorf("settingsAppVersion with %q = %q, want 0.1.2", version, got)
		}
	}
}

func TestWave15LaneCScanWindowDirection(t *testing.T) {
	a := newApp()
	a.settings.language = "العربية"
	view := ui.NewTester(a.scanWindowView, 900, 600)
	startButton := func() ui.Rect {
		t.Helper()
		button, ok := view.AccessByRole(ui.RoleButton, i18n.T(a.settings.language, "开始扫描"))
		if !ok {
			t.Fatal("scan start button is missing")
		}
		return button.Bounds
	}
	rtl := startButton()
	a.settings.language = "简体中文"
	view.Frame()
	ltr := startButton()
	if rtl.X+rtl.W >= 450 || ltr.X <= 450 {
		t.Errorf("scan start button should mirror across the window: RTL %+v, LTR %+v", rtl, ltr)
	}
}

func TestWave15LaneCScanCancellationWindowLifetime(t *testing.T) {
	for _, action := range []string{"stop", "focus and stop", "close", "close and reopen"} {
		t.Run(action, func(t *testing.T) {
			waiting := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/ch1.m3u8" {
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nsegment.ts\n")
					return
				}
				waiting <- struct{}{}
				<-r.Context().Done()
			}))
			defer server.Close()
			a := newApp()
			a.settings.language = "简体中文"
			a.settings.useSystemHTTPProxy = false
			a.scanConcurrency = 1
			a.scanTemplate = server.URL + "/ch(1-2).m3u8"
			jobs := laneCDispatchQueue(a)
			a.openScanModal()
			view := ui.NewTester(a.renderScanModal, 940, 760)
			defer a.stopScanTool()
			if err := view.Click("开始扫描"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-waiting:
			case <-time.After(5 * time.Second):
				t.Fatal("scan did not reach its blocked probe")
			}
			drainDispatchUntil(t, jobs, 5*time.Second, func() bool { return len(a.snapshotScanState().results) == 1 })
			view.Frame()
			stop := action == "stop" || action == "focus and stop"
			if stop {
				if action == "focus and stop" {
					a.openScanModal()
				}
				if err := view.Click("停止扫描"); err != nil {
					t.Fatal(err)
				}
			} else {
				view.ClickAt(8, 8)
				if a.scanModalOpen {
					t.Fatal("backdrop did not close scanner")
				}
				if action == "close and reopen" {
					a.openScanModal()
				}
			}
			before := a.snapshotScanState()
			laneCNextDispatch(t, jobs)()
			after := a.snapshotScanState()
			if stop {
				if !a.scanModalOpen || after.running || after.phase != scan.PhaseCancelled || len(after.results) != 1 ||
					len(a.pendingToasts) != 1 || !strings.Contains(a.pendingToasts[0].Title, "保留 1 个可用频道") {
					t.Fatalf("in-window Stop lost the cancellation result or notice: %+v, toasts=%+v", after, a.pendingToasts)
				}
			} else {
				if !reflect.DeepEqual(before, after) || len(a.pendingToasts) != 0 {
					t.Fatalf("old scan completion touched the UI after close: before=%+v, after=%+v, toasts=%+v", before, after, a.pendingToasts)
				}
			}
		})
	}
}

func TestWave15LaneCScanFormDisabledWhileSaving(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.scanAdvancedOpen = true
	view := ui.NewTester(a.scanWindowView, 900, 600)
	type textInput struct {
		placeholder string
		value       *string
		bounds      ui.Rect
	}
	inputs := []textInput{
		{placeholder: "http://ip:port/000000001000(0-9)/index.m3u8", value: &a.scanTemplate},
		{placeholder: "留空使用全局默认 User-Agent", value: &a.scanCustomUA},
	}
	for i := range inputs {
		for _, field := range view.AccessAll() {
			if field.Role == ui.RoleTextField && field.Placeholder == inputs[i].placeholder {
				inputs[i].bounds = field.Bounds
				break
			}
		}
		if inputs[i].bounds.W == 0 {
			t.Fatalf("missing text input %q", inputs[i].placeholder)
		}
	}
	tryTextEdit := func(input textInput, want string) {
		t.Helper()
		bounds := input.bounds
		view.ClickAt(bounds.X+bounds.W/2, bounds.Y+bounds.H/2)
		view.Key(ui.Cmd, ui.KeyA)
		view.Type("test edit")
		if *input.value != want {
			t.Errorf("editing %q gave %q, want %q", input.placeholder, *input.value, want)
		}
	}
	checkAdvanced := func(disabled bool) {
		t.Helper()
		for _, control := range []struct {
			role ui.Role
			name string
		}{
			{ui.RoleTextField, "并发数"},
			{ui.RoleTextField, "超时（秒）"},
			{ui.RoleCheckBox, "增强模式（支持组播/RTSP 探测与分辨率/编码识别）"},
		} {
			if field, ok := view.AccessByRole(control.role, control.name); !ok || field.Disabled != disabled {
				t.Errorf("%s: found=%v, disabled=%v, want disabled=%v", control.name, ok, field.Disabled, disabled)
			}
		}
	}
	checkAdvanced(false)
	token := a.beginScanSave()
	if token == 0 {
		t.Fatal("could not acquire scan save slot")
	}
	t.Cleanup(func() { a.endScanSave(token) })
	view.Frame()
	checkAdvanced(true)
	for _, input := range inputs {
		tryTextEdit(input, "")
	}
	a.endScanSave(token)
	view.Frame()
	checkAdvanced(false)
	for _, input := range inputs {
		tryTextEdit(input, "test edit")
	}
}
