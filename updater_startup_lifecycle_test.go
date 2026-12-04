package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestStartupUpdateCheckSurvivesClosingSettings(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	canceled := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"tag_name": "v9.8.7",
				"name": "Cookie TV v9.8.7",
				"html_url": "https://github.com/hackerlengyue/binggantv/releases/tag/v9.8.7",
				"body": "Startup release notes",
				"draft": false,
				"prerelease": false
			}`))
		case <-r.Context().Done():
			select {
			case canceled <- struct{}{}:
			default:
			}
		}
	}))
	defer srv.Close()

	a := newTestAppWithStore(t)
	a.settings.checkUpdatesOnLaunch = true
	a.settingsCategoryID = "about"
	a.updateCheckEndpoint = srv.URL
	jobs := make(chan func(), 16)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	m := &windowManager{app: a}

	if !a.maybeStartStartupUpdateCheck(time.Now()) {
		t.Fatal("maybeStartStartupUpdateCheck did not start")
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("startup update request did not reach test server")
	}

	// Closing Settings while the startup check is in flight must not cancel it.
	m.clearSettingsWindowTransientState()
	select {
	case <-canceled:
		t.Fatal("closing Settings canceled the in-flight automatic startup update check")
	case <-time.After(50 * time.Millisecond):
	}
	if !a.updateCheckBusy {
		t.Fatal("closing Settings cleared busy state while startup check was still in flight")
	}

	close(release)
	waitForUpdateCheck(t, a, jobs)

	if a.updateCheckErr != "" || a.updateCheckResult == nil || !a.updateCheckResult.HasUpdate || a.updateCheckResult.Release.Version != "v9.8.7" {
		t.Fatalf("startup check result after Settings close: err=%q res=%+v", a.updateCheckErr, a.updateCheckResult)
	}

	// Reopening Settings -> About must show the available update.
	tt := ui.NewTester(a.settingsWindowView, 1000, 1100)
	if !tt.HasText(fmt.Sprintf("发现新版本 v9.8.7（当前 v%s）", desktopAppVersion)) ||
		!tt.HasText("前往下载") || !tt.HasText("Startup release notes") {
		t.Fatalf("About view missing startup update details after reopen: %q", tt.Texts())
	}
}

func TestClosingSettingsCancelsManualCheckAndShutdownCancelsStartupCheck(t *testing.T) {
	t.Run("closing Settings cancels manual check", func(t *testing.T) {
		started := make(chan struct{}, 1)
		canceled := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			select {
			case canceled <- struct{}{}:
			default:
			}
		}))
		defer srv.Close()

		a := newTestAppWithStore(t)
		a.updateCheckEndpoint = srv.URL
		jobs := make(chan func(), 16)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
		m := &windowManager{app: a}

		a.startUpdateCheck()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("manual update request did not reach test server")
		}

		m.clearSettingsWindowTransientState()
		if a.updateCheckBusy {
			t.Fatal("manual check remained busy after closing Settings")
		}
		select {
		case <-canceled:
		case <-time.After(3 * time.Second):
			t.Fatal("closing Settings did not cancel the Settings-owned manual update check")
		}
	})

	t.Run("app shutdown cancels in-flight startup check", func(t *testing.T) {
		started := make(chan struct{}, 1)
		canceled := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			select {
			case canceled <- struct{}{}:
			default:
			}
		}))
		defer srv.Close()

		a := newTestAppWithStore(t)
		a.settings.checkUpdatesOnLaunch = true
		a.updateCheckEndpoint = srv.URL
		jobs := make(chan func(), 16)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})

		if !a.maybeStartStartupUpdateCheck(time.Now()) {
			t.Fatal("maybeStartStartupUpdateCheck did not start")
		}
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("startup update request did not reach test server")
		}

		a.shutdown()
		if a.updateCheckBusy {
			t.Fatal("startup check remained busy after app shutdown")
		}
		select {
		case <-canceled:
		case <-time.After(3 * time.Second):
			t.Fatal("app shutdown did not cancel the in-flight automatic startup update check")
		}
	})
}

func TestUpdateCheckManualAndAutoOrdering(t *testing.T) {
	t.Run("newer manual result is not overwritten by older auto check", func(t *testing.T) {
		var mu sync.Mutex
		reqCount := 0
		autoStarted := make(chan struct{}, 1)
		releaseAuto := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			reqCount++
			n := reqCount
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				select {
				case autoStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseAuto:
					_, _ = w.Write([]byte(`{"tag_name":"v2.0.0","html_url":"https://github.com/hackerlengyue/binggantv/releases/tag/v2.0.0"}`))
				case <-r.Context().Done():
				}
				return
			}
			_, _ = w.Write([]byte(`{"tag_name":"v3.0.0","html_url":"https://github.com/hackerlengyue/binggantv/releases/tag/v3.0.0"}`))
		}))
		defer srv.Close()

		a := newTestAppWithStore(t)
		a.settings.checkUpdatesOnLaunch = true
		a.updateCheckEndpoint = srv.URL
		jobs := make(chan func(), 16)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})

		if !a.maybeStartStartupUpdateCheck(time.Now()) {
			t.Fatal("startup check did not start")
		}
		select {
		case <-autoStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("auto request did not start")
		}

		// Manual check starts while auto is still in flight and returns newer v3.0.0.
		a.startUpdateCheck()
		waitForUpdateCheck(t, a, jobs)
		close(releaseAuto)

		// Drain any late dispatch from the older auto goroutine.
		drainDeadline := time.After(50 * time.Millisecond)
		for {
			select {
			case fn := <-jobs:
				fn()
			case <-drainDeadline:
				goto done
			}
		}
	done:
		if a.updateCheckResult == nil || a.updateCheckResult.Release.Version != "v3.0.0" {
			t.Fatalf("updateCheckResult = %+v, want newer manual v3.0.0", a.updateCheckResult)
		}
	})

	t.Run("closing Settings cancels manual check while keeping in-flight auto check", func(t *testing.T) {
		var mu sync.Mutex
		reqCount := 0
		autoStarted := make(chan struct{}, 1)
		manualStarted := make(chan struct{}, 1)
		manualCanceled := make(chan struct{}, 1)
		releaseAuto := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			reqCount++
			n := reqCount
			mu.Unlock()
			if n == 1 {
				select {
				case autoStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseAuto:
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"tag_name":"v4.0.0","html_url":"https://github.com/hackerlengyue/binggantv/releases/tag/v4.0.0"}`))
				case <-r.Context().Done():
				}
				return
			}
			select {
			case manualStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			select {
			case manualCanceled <- struct{}{}:
			default:
			}
		}))
		defer srv.Close()

		a := newTestAppWithStore(t)
		a.settings.checkUpdatesOnLaunch = true
		a.updateCheckEndpoint = srv.URL
		jobs := make(chan func(), 16)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
		m := &windowManager{app: a}

		if !a.maybeStartStartupUpdateCheck(time.Now()) {
			t.Fatal("startup check did not start")
		}
		select {
		case <-autoStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("auto request did not start")
		}

		a.startUpdateCheck()
		select {
		case <-manualStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("manual request did not start")
		}

		m.clearSettingsWindowTransientState()
		select {
		case <-manualCanceled:
		case <-time.After(3 * time.Second):
			t.Fatal("closing Settings did not cancel the manual check")
		}
		if !a.updateCheckBusy {
			t.Fatal("auto check should still be busy after manual check was canceled")
		}

		close(releaseAuto)
		waitForUpdateCheck(t, a, jobs)
		if a.updateCheckResult == nil || a.updateCheckResult.Release.Version != "v4.0.0" {
			t.Fatalf("updateCheckResult = %+v, want v4.0.0 from surviving auto check", a.updateCheckResult)
		}
	})
}

func TestCanceledManualRecheckPreservesStartupUpdateResult(t *testing.T) {
	var mu sync.Mutex
	reqCount := 0
	manualStarted := make(chan struct{}, 1)
	manualCanceled := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqCount++
		n := reqCount
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"tag_name": "v9.8.7",
				"name": "Cookie TV v9.8.7",
				"html_url": "https://github.com/hackerlengyue/binggantv/releases/tag/v9.8.7",
				"body": "Startup release notes",
				"draft": false,
				"prerelease": false
			}`))
			return
		}
		select {
		case manualStarted <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		select {
		case manualCanceled <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()

	a := newTestAppWithStore(t)
	a.settings.checkUpdatesOnLaunch = true
	a.settingsCategoryID = "about"
	a.updateCheckEndpoint = srv.URL
	jobs := make(chan func(), 16)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	m := &windowManager{app: a}

	// 1. Automatic startup check finds an update and publishes it.
	if !a.maybeStartStartupUpdateCheck(time.Now()) {
		t.Fatal("startup check did not start")
	}
	waitForUpdateCheck(t, a, jobs)
	if a.updateCheckErr != "" || a.updateCheckResult == nil || !a.updateCheckResult.HasUpdate || a.updateCheckResult.Release.Version != "v9.8.7" {
		t.Fatalf("startup check result = err:%q res:%+v, want v9.8.7", a.updateCheckErr, a.updateCheckResult)
	}

	// 2. User opens Settings -> About and starts a manual recheck.
	a.startUpdateCheck()
	select {
	case <-manualStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("manual recheck did not reach test server")
	}
	if !a.updateCheckBusy {
		t.Fatal("manual recheck did not enter busy state")
	}
	// While busy, the About view shows the loading spinner while retaining the published result.
	ttBusy := ui.NewTester(a.settingsWindowView, 1000, 1100)
	if !ttBusy.HasText("正在检查更新…") {
		t.Fatalf("About view missing busy indicator during manual recheck: %q", ttBusy.Texts())
	}

	// 3. User closes Settings before the manual recheck completes.
	m.clearSettingsWindowTransientState()
	select {
	case <-manualCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("closing Settings did not cancel in-flight manual recheck")
	}
	if a.updateCheckBusy {
		t.Fatal("updateCheckBusy remained true after canceling manual recheck")
	}

	// Drain any late dispatch from the canceled manual goroutine.
	drainDeadline := time.After(50 * time.Millisecond)
	for {
		select {
		case fn := <-jobs:
			fn()
		case <-drainDeadline:
			goto doneDrain
		}
	}
doneDrain:
	if a.updateCheckErr != "" || a.updateCheckResult == nil || !a.updateCheckResult.HasUpdate || a.updateCheckResult.Release.Version != "v9.8.7" {
		t.Fatalf("canceled manual recheck erased startup result: err=%q res=%+v", a.updateCheckErr, a.updateCheckResult)
	}

	// 4. Reopening Settings -> About still displays the startup update result.
	tt := ui.NewTester(a.settingsWindowView, 1000, 1100)
	if !tt.HasText(fmt.Sprintf("发现新版本 v9.8.7（当前 v%s）", desktopAppVersion)) ||
		!tt.HasText("前往下载") || !tt.HasText("Startup release notes") {
		t.Fatalf("reopened About view missing startup update result: %q", tt.Texts())
	}
}
