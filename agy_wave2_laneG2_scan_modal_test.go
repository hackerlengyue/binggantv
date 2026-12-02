package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/scan"
)

// setupG2ScanCancellation starts a two-candidate scan whose first candidate succeeds and
// whose second candidate blocks until the scan is cancelled. The returned dispatch queue has
// already flushed the first hit, so the only pending work is scan.Run's completion dispatch,
// which carries the final ordered result slice for the cancellation.
func setupG2ScanCancellation(t *testing.T) (*app, <-chan func(), *ui.Tester, chan struct{}) {
	t.Helper()
	blocked := make(chan struct{}, 1)
	released := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ch1.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nsegment.ts\n")
		default:
			blocked <- struct{}{}
			<-r.Context().Done()
			released <- struct{}{}
		}
	}))
	t.Cleanup(server.Close)
	a := newApp()
	a.settings.language = "简体中文"
	a.settings.useSystemHTTPProxy = false
	a.scanConcurrency = 1
	a.scanTemplate = server.URL + "/ch(1-2).m3u8"
	jobs := laneCDispatchQueue(a)
	a.openScanModal()
	view := ui.NewTester(a.scanWindowView, 900, 600)
	t.Cleanup(func() { a.stopScanTool() })
	if err := view.Click("开始扫描"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("scan did not reach its blocked probe")
	}
	drainDispatchUntil(t, jobs, 5*time.Second, func() bool {
		return len(a.snapshotScanState().results) == 1
	})
	view.Frame()
	return a, jobs, view, released
}

func TestAgyWave2LaneG2ScanStopDefersUntilCompletion(t *testing.T) {
	a, jobs, view, released := setupG2ScanCancellation(t)

	if err := view.Click("停止扫描"); err != nil {
		t.Fatal(err)
	}
	// The probe must really be unwinding, not completed, before the assertions below.
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not cancel the in-flight probe")
	}

	snap := a.snapshotScanState()
	if !snap.running || !snap.cancelling {
		t.Fatalf("after Stop: running=%v cancelling=%v, want both true until scan.Run completes", snap.running, snap.cancelling)
	}

	// A second Stop and an Escape must neither end the run early nor close the window:
	// the cancelled results still belong to this run.
	winGen := a.scanWinGeneration()
	_ = view.Click("停止扫描") // the disabled button must not reach the handler
	a.cancelScanRun(false)
	view.Frame()
	view.Key(0, ui.KeyEscape)
	snap = a.snapshotScanState()
	if !snap.running || !snap.cancelling {
		t.Fatalf("repeated Stop/Escape ended the run early: running=%v cancelling=%v", snap.running, snap.cancelling)
	}
	if !a.scanModalOpen || a.scanWinGeneration() != winGen {
		t.Fatalf("second Escape closed the scanner mid-teardown: open=%v gen=%d want %d", a.scanModalOpen, a.scanWinGeneration(), winGen)
	}
	// The cancellation notice belongs to the completion dispatch, not to Stop.
	if snap.phase != scan.PhaseRunning || len(a.pendingToasts) != 0 {
		t.Fatalf("Stop finalized the run early: phase=%q toasts=%+v", snap.phase, a.pendingToasts)
	}

	// Result actions stay hidden and Stop is disabled while the run winds down.
	view.Frame()
	for _, label := range []string{"全部添加", "导出 M3U", "开始扫描"} {
		if info, ok := view.AccessByRole(ui.RoleButton, label); ok {
			t.Errorf("%q is reachable while cancellation is still winding down: %+v", label, info)
		}
	}
	stopInfo, ok := view.AccessByRole(ui.RoleButton, "停止扫描")
	if !ok {
		t.Fatal("Stop button disappeared while cancelling")
	}
	if !stopInfo.Disabled {
		t.Error("Stop button must be disabled while cancellation is winding down")
	}

	// Drain the completion dispatch: the cancelled run publishes its ordered results and
	// only then become idle.
	drainDispatchUntil(t, jobs, 5*time.Second, func() bool {
		return !a.snapshotScanState().running
	})
	snap = a.snapshotScanState()
	if snap.running || snap.cancelling || snap.phase != scan.PhaseCancelled {
		t.Fatalf("after completion: running=%v cancelling=%v phase=%q", snap.running, snap.cancelling, snap.phase)
	}
	if len(snap.results) != 1 || snap.results[0].Candidate.Index != 0 || !snap.results[0].Reachable {
		t.Fatalf("cancelled results = %+v, want the one reachable hit", snap.results)
	}
	if len(a.pendingToasts) != 1 || !strings.Contains(a.pendingToasts[0].Title, "保留 1 个可用频道") {
		t.Fatalf("missing cancellation notice: %+v", a.pendingToasts)
	}
	scanStateMu.Lock()
	_, leaked := scanCancelling[a]
	scanStateMu.Unlock()
	if leaked {
		t.Error("scanCancelling entry leaked after completion")
	}

	view.Frame()
	for _, label := range []string{"全部添加", "导出 M3U", "开始扫描"} {
		if _, ok := view.AccessByRole(ui.RoleButton, label); !ok {
			t.Errorf("%q is missing after the cancelled results arrived", label)
		}
	}

	// The idle scanner still closes on Escape.
	view.Key(0, ui.KeyEscape)
	if a.scanModalOpen {
		t.Error("Escape did not close the idle scanner")
	}
}

func TestAgyWave2LaneG2ScanCloseDuringCancellation(t *testing.T) {
	a, jobs, view, _ := setupG2ScanCancellation(t)

	if err := view.Click("停止扫描"); err != nil {
		t.Fatal(err)
	}
	if snap := a.snapshotScanState(); !snap.running || !snap.cancelling {
		t.Fatalf("after Stop: running=%v cancelling=%v, want an in-flight cancellation", snap.running, snap.cancelling)
	}

	// Closing the scanner while the cancelled run is still winding down retires the run
	// immediately; the late completion must not touch the closed window.
	a.cancelScanRun(true)
	a.scanModalOpen = false
	before := a.snapshotScanState()
	if before.running || before.cancelling || before.phase != scan.PhaseCancelled {
		t.Fatalf("after close: running=%v cancelling=%v phase=%q, want false/false/cancelled", before.running, before.cancelling, before.phase)
	}

	// The pending 80ms flush may reach the queue just before scan.Run's completion (its
	// final progress snapshot schedules one). Drain both so the late completion certainly
	// runs against the closed scanner; neither may touch the retired window.
	laneCNextDispatch(t, jobs)()
	select {
	case fn := <-jobs:
		fn()
	case <-time.After(500 * time.Millisecond):
	}
	after := a.snapshotScanState()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("late completion touched the closed scanner: before=%+v, after=%+v", before, after)
	}
	if len(a.pendingToasts) != 0 {
		t.Fatalf("late completion reported a closed scan: %+v", a.pendingToasts)
	}
	scanStateMu.Lock()
	_, leaked := scanCancelling[a]
	_, workerLeaked := scanWorkerGen[a]
	scanStateMu.Unlock()
	if leaked || workerLeaked {
		t.Errorf("scan state maps leaked after closing: cancelling=%v worker=%v", leaked, workerLeaked)
	}
}

func TestAgyWave2LaneG2FallbackModalEscapeDuringCancellation(t *testing.T) {
	a, jobs, _, _ := setupG2ScanCancellation(t)
	modal := ui.NewTester(a.renderScanModal, 940, 760)
	if !a.scanModalOpen {
		t.Fatal("fallback scan modal did not open")
	}

	// First Escape initiates cancellation without closing the fallback modal.
	modal.Key(0, ui.KeyEscape)
	if !a.scanModalOpen {
		t.Fatal("first Escape closed the fallback modal while scan was running")
	}
	if snap := a.snapshotScanState(); !snap.running || !snap.cancelling {
		t.Fatalf("after first Escape: running=%v cancelling=%v, want true/true", snap.running, snap.cancelling)
	}

	// Second Escape during cancellation stays a no-op and keeps the modal open.
	modal.Key(0, ui.KeyEscape)
	if !a.scanModalOpen {
		t.Fatal("second Escape closed the fallback modal during cancellation")
	}
	if snap := a.snapshotScanState(); !snap.running || !snap.cancelling {
		t.Fatalf("after second Escape: running=%v cancelling=%v, want true/true", snap.running, snap.cancelling)
	}

	// Drain completion, then Escape closes the idle fallback modal cleanly.
	drainDispatchUntil(t, jobs, 5*time.Second, func() bool { return !a.snapshotScanState().running })
	modal.Frame()
	modal.Key(0, ui.KeyEscape)
	if a.scanModalOpen {
		t.Error("Escape did not close the idle fallback modal after cancellation finished")
	}
}
