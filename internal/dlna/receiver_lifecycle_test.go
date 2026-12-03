package dlna

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestReceiverRestartAdvertisesAfterPreviousByebye(t *testing.T) {
	byebyeStarted, releaseByebye := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseByebye) })
	events := make(chan SSDPAnnouncementKind, 4)
	var byebyeOnce sync.Once
	receiver := &Receiver{
		ListenAddr: "127.0.0.1:0",
		SSDPAddr:   "127.0.0.1:0",
		notifySender: func(packets [][]byte, byebye bool) error {
			if byebye {
				byebyeOnce.Do(func() {
					close(byebyeStarted)
					<-releaseByebye
				})
			}
			event, _ := ParseSSDPNotify(packets[0])
			events <- event.Kind
			return nil
		},
	}
	t.Cleanup(func() {
		release()
		_ = receiver.Stop()
	})
	if _, err := receiver.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, events); got != SSDPAlive {
		t.Fatalf("initial announcement = %v", got)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- receiver.Stop() }()
	receive(t, byebyeStarted)
	if _, err := receiver.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-events:
		t.Errorf("replacement announced %v before previous byebye finished", got)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if err := receive(t, stopped); err != nil {
		t.Fatal(err)
	}
	if t.Failed() {
		return
	}
	if first, second := receive(t, events), receive(t, events); first != SSDPByebye || second != SSDPAlive {
		t.Fatalf("restart order = %v, %v", first, second)
	}
}

func TestReceiverRestartRejectsPreviousMediaGeneration(t *testing.T) {
	events := make(chan ReceivedMedia, 1)
	receiver := &Receiver{ListenAddr: "127.0.0.1:0", DisableSSDP: true,
		OnReceive: func(media ReceivedMedia) { events <- media }}
	t.Cleanup(func() { _ = receiver.Stop() })
	load := func(stream string) uint64 {
		t.Helper()
		addr, err := receiver.Start(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := NewClient(nil).SetAVTransportURI(t.Context(), "http://"+addr+avTransportPath+"/control", stream, ""); err != nil {
			t.Fatal(err)
		}
		return receive(t, events).MediaGen
	}
	old := load("http://example.test/old")
	if err := receiver.Stop(); err != nil {
		t.Fatal(err)
	}
	current := load("http://example.test/new")
	if receiver.SetPositionForMediaWithHook(old, time.Minute, nil) {
		t.Fatalf("old generation %d updated the new track (generation %d)", old, current)
	}
	if !receiver.SetPositionForMediaWithHook(current, time.Second, nil) {
		t.Fatal("current generation lost its position update")
	}
}

// The lifetime callback may already have detached the run while it waits for
// its workers or a Windows file handle. A caller of Stop still needs that join.
func TestReceiverStopJoinsDetachedRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		departed := make(chan struct{})
		release := sync.OnceFunc(func() { close(departed) })
		defer release()
		run := &receiverRun{cancel: func() {}, notifyDone: departed}
		r := &Receiver{run: run}
		go func() { _ = r.stop(run) }()
		synctest.Wait()
		done := make(chan error, 1)
		go func() { done <- r.Stop() }()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("Stop returned while the detached run was still shutting down")
		default:
		}
		release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

// TestRefreshInterfacesWakesSSDPWatcher verifies that an OS network-change
// hint reaches the multicast watcher immediately while the fallback interface
// scan stays on its slow cadence, and that Stop joins the watcher without
// hanging.
func TestRefreshInterfacesWakesSSDPWatcher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A receiver that never started has no watcher to wake.
		(&Receiver{}).RefreshInterfaces()

		ctx, cancel := context.WithCancel(context.Background())
		run := &receiverRun{
			ctx:         ctx,
			cancel:      cancel,
			ssdpRefresh: make(chan struct{}, 1),
			ssdpChanged: make(chan struct{}, 1),
		}
		var scans atomic.Int64
		done := make(chan struct{})
		run.workers.Go(func() {
			run.watchSSDPInterfacesWith("239.255.255.250:1900",
				func() []ssdpInterface { return nil },
				func(string, []ssdpInterface) ([]ssdpListener, error) {
					scans.Add(1)
					return nil, nil
				})
			close(done)
		})
		receiver := &Receiver{run: run}
		synctest.Wait()
		if got := scans.Load(); got != 0 {
			t.Fatalf("watcher scanned %d times before a hint", got)
		}

		receiver.RefreshInterfaces()
		synctest.Wait()
		if got := scans.Load(); got != 1 {
			t.Fatalf("network-change hint produced %d scans, want 1", got)
		}

		// The fallback tick must not fire early: 29 quiet seconds stay scan-free.
		time.Sleep(29 * time.Second)
		synctest.Wait()
		if got := scans.Load(); got != 1 {
			t.Fatalf("fallback scanned %d times within 29s, want the 30s cadence", got)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := scans.Load(); got != 2 {
			t.Fatalf("fallback tick produced %d total scans, want 2", got)
		}

		if err := receiver.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		<-done
	})
}
