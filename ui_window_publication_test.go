package main

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

// publicationProbe is one mounted projection used by the publication
// regression: it counts the applies (projections) and timers its watch starts,
// and shows the projected value in its own text.
type publicationProbe struct {
	display *ui.Signal[string]
	applies int
	timers  int
	posts   int
}

// probeView mounts the probe as a window of the given kind, subscribed to
// changes. The probe projects the app's search query, which the tests drive.
func probeView(a *app, p *publicationProbe, kind windowKind, changes uiChange) func() {
	return a.mountWindowUI(kind, func(w *windowSignals) {
		p.display = ui.NewSignal("")
		a.watchWindowUI(w, changes, func() {
			p.applies++
			p.display.Set(a.searchQuery)
			cancel := ui.Current().After(time.Second, func() { p.timers++ })
			ui.OnCleanup(cancel)
		})
		ui.Text(func() string { return p.display.Get() })
	})
}

// newMainShellTester mounts a main-window component builder with the main
// window's model projections seeded, for tests of the shell's parts.
func newMainShellTester(t testing.TB, a *app, width, height float32, build func(w *windowSignals, shell *mainShell)) *ui.Tester {
	t.Helper()
	return newUITester(t, func() {
		a.mountWindowUI(windowMain, func(ws *windowSignals) {
			a.seedMainSignals(ws)
			shell := &mainShell{
				epoch: ui.NewSignal[uint64](0),
				busy:  ui.NewSignal(a.busyMessage),
			}
			build(ws, shell)
		})()
	}, width, height)
}

// TestWindowPublicationVisibleUpdates proves that publishing while a window is
// visible projects into it on the same frame.
func TestWindowPublicationVisibleUpdates(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	mainGate := a.registerWindowNativeHidden(windowMain, false)
	settingsGate := a.registerWindowNativeHidden(windowSettings, false)
	mainProbe, settingsProbe := &publicationProbe{}, &publicationProbe{}

	a.searchQuery = "旧值"
	tt := newUITester(t, func() {
		probeView(a, mainProbe, windowMain, changeCatalog)()
		probeView(a, settingsProbe, windowSettings, changeCatalog)()
	}, 800, 600)
	tt.Frame()
	mainGate.Set(false)
	settingsGate.Set(false)

	if !tt.HasText("旧值") {
		t.Fatalf("probe views did not show the seeded value: %q", tt.Texts())
	}
	mainBefore, settingsBefore := mainProbe.applies, settingsProbe.applies

	a.searchQuery = "新值"
	a.publishUI(changeCatalog)
	tt.Frame()

	if mainProbe.applies <= mainBefore || settingsProbe.applies <= settingsBefore {
		t.Fatalf("visible windows did not project: main %d->%d settings %d->%d",
			mainBefore, mainProbe.applies, settingsBefore, settingsProbe.applies)
	}
	if !tt.HasText("新值") {
		t.Fatalf("visible publish did not update the display: %q", tt.Texts())
	}
}

// TestWindowPublicationHiddenDoesNoWork proves that a hidden window without an
// unmount drops its revision subscriptions: publishes and frames run neither
// its projection nor its timers until it is restored.
func TestWindowPublicationHiddenDoesNoWork(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.registerWindowNativeHidden(windowMain, false)
	settingsGate := a.registerWindowNativeHidden(windowSettings, false)
	mainProbe, settingsProbe := &publicationProbe{}, &publicationProbe{}

	tt := newUITester(t, func() {
		probeView(a, mainProbe, windowMain, changeCatalog)()
		probeView(a, settingsProbe, windowSettings, changeCatalog)()
	}, 800, 600)
	tt.Frame()

	settingsGate.Set(true)
	tt.Frame()
	hiddenApplies, hiddenTimers := settingsProbe.applies, settingsProbe.timers

	for i := 0; i < 5; i++ {
		a.searchQuery = "隐藏发布"
		a.publishUI(changeCatalog)
		tt.Frame()
	}
	tt.Advance(100 * time.Millisecond)

	if settingsProbe.applies != hiddenApplies || settingsProbe.timers != hiddenTimers {
		t.Fatalf("hidden window did work: applies %d->%d timers %d->%d",
			hiddenApplies, settingsProbe.applies, hiddenTimers, settingsProbe.timers)
	}
	if mainProbe.applies <= hiddenApplies {
		t.Fatal("the visible window stopped projecting while the other was hidden")
	}

	a.searchQuery = "恢复后"
	a.publishUI(changeCatalog)
	settingsGate.Set(false)
	tt.Frame()

	if settingsProbe.applies != hiddenApplies+1 {
		t.Fatalf("restore projected %d times, want exactly one catch-up", settingsProbe.applies-hiddenApplies)
	}
	if !tt.HasText("恢复后") {
		t.Fatalf("restored window did not show the latest state: %q", tt.Texts())
	}
}

// TestWindowPublicationRemountIsolatesStaleWork proves that a torn-down mount
// cannot update anything: its queued post and timer do nothing, and only the
// replacement mount follows later publishes.
func TestWindowPublicationRemountIsolatesStaleWork(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	oldProbe, newProbe := &publicationProbe{}, &publicationProbe{}
	var show *ui.Signal[bool]
	var oldWindow *windowSignals
	var oldContext *ui.Context
	generation := 0

	tt := newUITester(t, func() {
		show = ui.NewSignal(true)
		a.mountWindowUI(windowMain, func(w *windowSignals) {
			a.watchWindowUI(w, changeCatalog, func() {})
		})()
		ui.Show(show.Get, func() {
			generation++
			gen := generation
			p := oldProbe
			if gen > 1 {
				p = newProbe
			}
			a.mountWindowUI(windowSettings, func(w *windowSignals) {
				if gen == 1 {
					oldWindow = w
					oldContext = ui.Current()
				}
				a.watchWindowUI(w, changeCatalog, func() {
					p.applies++
					cancel := ui.Current().After(10*time.Millisecond, func() { p.timers++ })
					ui.OnCleanup(cancel)
				})
			})()
		})
	}, 800, 600)
	tt.Frame()

	// Unmount the first settings mount; its watch and timer cleanup go with it.
	show.Set(false)
	tt.Frame()
	oldApplies, oldTimers, oldPosts := oldProbe.applies, oldProbe.timers, oldProbe.posts

	// A post queued for the dead mount must not run, now or later.
	a.postWindowUI(oldWindow, oldContext, func() { oldProbe.posts++ })

	show.Set(true)
	tt.Frame()

	a.searchQuery = "新挂载"
	a.publishUI(changeCatalog)
	tt.Frame()
	tt.Advance(50 * time.Millisecond)

	if oldProbe.applies != oldApplies || oldProbe.timers != oldTimers || oldProbe.posts != oldPosts {
		t.Fatalf("dead mount did work: applies %d->%d timers %d->%d posts %d->%d",
			oldApplies, oldProbe.applies, oldTimers, oldProbe.timers, oldPosts, oldProbe.posts)
	}
	if newProbe.applies == 0 {
		t.Fatal("the replacement mount did not follow the publish")
	}
}

// TestWindowPublicationTransportLeavesCatalogIdle proves that a player
// transport tick does not wake the main catalog or Settings projections.
func TestWindowPublicationTransportLeavesCatalogIdle(t *testing.T) {
	a := newApp()
	mainProbe := &publicationProbe{}
	settingsProbe := &publicationProbe{}
	playerProbe := &publicationProbe{}

	tt := newUITester(t, func() {
		probeView(a, mainProbe, windowMain, changeCatalog)()
		probeView(a, settingsProbe, windowSettings, changeSettings)()
		probeView(a, playerProbe, windowPlayer, changePlayerTransport)()
	}, 800, 600)
	tt.Frame()

	mainBefore, settingsBefore, playerBefore := mainProbe.applies, settingsProbe.applies, playerProbe.applies
	for i := 0; i < 3; i++ {
		a.publishUI(changePlayerTransport)
		tt.Frame()
	}

	if mainProbe.applies != mainBefore || settingsProbe.applies != settingsBefore {
		t.Fatalf("transport tick woke catalog/settings: catalog %d->%d settings %d->%d",
			mainBefore, mainProbe.applies, settingsBefore, settingsProbe.applies)
	}
	if playerProbe.applies <= playerBefore {
		t.Fatal("transport tick did not reach the player projection")
	}
}

// TestDispatchUIPublishesAfterCallback proves the two dispatch helpers run their
// callback first and then publish exactly the bits they own: the explicit bits
// for dispatchUI, the bits the callback returns for dispatchUIQuiet.
func TestDispatchUIPublishesAfterCallback(t *testing.T) {
	a := newApp()
	revSig := a.ensureRevisionSignal()

	before := revSig.Peek()
	ran := false
	a.dispatchUI(changeCatalog, func() {
		ran = true
		if maskRevisions(revSig.Peek(), changeCatalog) != maskRevisions(before, changeCatalog) {
			t.Fatal("dispatchUI published before its callback ran")
		}
	})
	if !ran {
		t.Fatal("dispatchUI did not run its callback")
	}
	after := revSig.Peek()
	if maskRevisions(after, changeCatalog) == maskRevisions(before, changeCatalog) {
		t.Fatal("dispatchUI did not publish changeCatalog")
	}
	if maskRevisions(after, changePlayerTransport) != maskRevisions(before, changePlayerTransport) {
		t.Fatal("dispatchUI published an unrelated bit")
	}

	quietBefore := revSig.Peek()
	a.dispatchUIQuiet(func() uiChange { return changePlayerTransport })
	quietAfter := revSig.Peek()
	if maskRevisions(quietAfter, changePlayerTransport) == maskRevisions(quietBefore, changePlayerTransport) {
		t.Fatal("dispatchUIQuiet did not publish the bits its callback returned")
	}
	if maskRevisions(quietAfter, changeCatalog) != maskRevisions(quietBefore, changeCatalog) {
		t.Fatal("dispatchUIQuiet published more than its callback returned")
	}

	// With a dispatcher bound, the work waits in the queue and publication
	// happens only when the batch runs.
	queue := make(chan func(), 1)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { queue <- fn }})
	queuedBefore := revSig.Peek()
	queuedRan := false
	a.dispatchUI(changeCatalog, func() { queuedRan = true })
	if queuedRan {
		t.Fatal("dispatchUI ran inline while a dispatcher was bound")
	}
	if maskRevisions(revSig.Peek(), changeCatalog) != maskRevisions(queuedBefore, changeCatalog) {
		t.Fatal("dispatchUI published before the queued batch ran")
	}
	(<-queue)()
	if !queuedRan {
		t.Fatal("queued dispatchUI callback did not run")
	}
	if maskRevisions(revSig.Peek(), changeCatalog) == maskRevisions(queuedBefore, changeCatalog) {
		t.Fatal("queued dispatchUI did not publish after its batch ran")
	}
}

// TestWindowPublicationInactiveToastDoesNotSteal proves that an inactive
// window's toast consumer leaves a scoped notice for the active window.
func TestWindowPublicationInactiveToastDoesNotSteal(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.ensureRevisionSignal()

	mainTT := newUITester(t, func() {
		a.mountWindowUI(windowMain, func(w *windowSignals) { a.mountToastFor(w) })()
	}, 400, 300)
	settingsTT := newUITester(t, func() {
		a.mountWindowUI(windowSettings, func(w *windowSignals) { a.mountToastFor(w) })()
	}, 400, 300)
	mainTT.Frame()
	settingsTT.Frame()

	settingsTT.SetWindowActive(false)
	settingsTT.Frame()

	a.setNoticeFor(winScopeMain, "只给主窗口", false)
	if len(a.scopedNotices) != 1 {
		t.Fatalf("notice was not queued: %+v", a.scopedNotices)
	}

	// The inactive window must not consume it.
	settingsTT.Frame()
	if len(a.scopedNotices) != 1 {
		t.Fatalf("inactive window stole the scoped notice: %+v", a.scopedNotices)
	}

	mainTT.Frame()
	if len(a.scopedNotices) != 0 {
		t.Fatalf("active window did not drain its notice: %+v", a.scopedNotices)
	}
}

func TestPublishUIPerBitDoesNotWakeUnrelatedWatchers(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	var unrelatedComputes, unrelatedApplies, transportApplies int
	tt := newUITester(t, func() {
		a.mountWindowUI(windowMain, func(w *windowSignals) {
			a.watchWindowUI(w, changeCatalog, func() {
				unrelatedApplies++
			})
			// Directly subscribe to changeSettings slot to verify compute does not re-run.
			a.ensureRevisionSlots()
			settingsIdxs := changeSlotIndices(changeSettings)
			ui.Watch(func() uint64 {
				unrelatedComputes++
				return a.readSlotSum(settingsIdxs)
			}, func(_, _ uint64) {})
			a.watchWindowUI(w, changePlayerTransport, func() {
				transportApplies++
			})
		})()
	}, 400, 300)
	tt.Frame()

	compBefore := unrelatedComputes
	appBefore := unrelatedApplies
	trBefore := transportApplies
	for range 10 {
		a.publishUI(changePlayerTransport)
	}
	tt.Frame()

	if unrelatedComputes != compBefore {
		t.Fatalf("unrelated watcher compute ran %d times on changePlayerTransport, want 0", unrelatedComputes-compBefore)
	}
	if unrelatedApplies != appBefore {
		t.Fatalf("unrelated watcher apply ran %d times on changePlayerTransport, want 0", unrelatedApplies-appBefore)
	}
	if transportApplies <= trBefore {
		t.Fatalf("transport watcher did not fire: %d -> %d", trBefore, transportApplies)
	}
}

func BenchmarkPublishUI_TransportTickWith10Watchers(b *testing.B) {
	a := newApp()
	a.settings.language = "简体中文"
	unrelatedChanges := []uiChange{
		changeAppearance,
		changeNavigation,
		changeCatalog,
		changeCatalogCards,
		changePlayerChrome,
		changePlayerGuide,
		changeSplitLayout,
		changeBrowserTabs,
		changeSettings,
		changeModal,
	}
	var transportHits int
	tt := newUITester(b, func() {
		a.mountWindowUI(windowMain, func(w *windowSignals) {
			for _, ch := range unrelatedChanges {
				a.watchWindowUI(w, ch, func() {})
			}
			a.watchWindowUI(w, changePlayerTransport, func() {
				transportHits++
			})
		})()
	}, 400, 300)
	tt.Frame()
	transportHits = 0

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		a.publishUI(changePlayerTransport)
	}
	b.StopTimer()
	if transportHits == 0 {
		b.Fatal("transport watcher did not fire")
	}
}
