package dlna

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type round27WaitContext struct {
	context.Context
	waiting chan struct{}
	signal  sync.Once
}

func (c *round27WaitContext) Done() <-chan struct{} {
	c.signal.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func round27Await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for DLNA fixture")
		var zero T
		return zero
	}
}

func round27FailingStop(t *testing.T) (*Controller, Device, <-chan struct{}, func(), *atomic.Int32) {
	t.Helper()
	entered := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("SOAPAction"), `#Stop"`) {
			if calls.Add(1) == 1 {
				close(entered)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock)
	ctrl := NewController(NewClient(server.Client()))
	dev := Device{ID: server.URL, FriendlyName: "demo-a", AVTransportURL: server.URL}
	if err := ctrl.Cast(t.Context(), dev, "demo-a", "http://127.0.0.1/demo-a.mp4", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	return ctrl, dev, entered, unblock, &calls
}

func TestRound27DuplicateStopSharesCommittedFailure(t *testing.T) {
	ctrl, dev, entered, release, calls := round27FailingStop(t)
	first := make(chan error, 1)
	go func() { first <- ctrl.Stop(t.Context()) }()
	round27Await(t, entered)
	if status := ctrl.Status(); status.State != CastStopping || status.DeviceID != dev.ID || status.Error != "" {
		t.Fatalf("in-progress status = %+v", status)
	}
	ctrl.mu.Lock()
	requestID := ctrl.castRequestID
	ctrl.mu.Unlock()

	waitCtx := &round27WaitContext{Context: t.Context(), waiting: make(chan struct{})}
	type stopResult struct {
		err    error
		status CastStatus
	}
	duplicate := make(chan stopResult, 1)
	go func() {
		err := ctrl.Stop(waitCtx)
		duplicate <- stopResult{err, ctrl.Status()}
	}()
	round27Await(t, waitCtx.waiting)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelCtx := &round27WaitContext{Context: ctx, waiting: make(chan struct{})}
	canceled := make(chan error, 1)
	go func() { canceled <- ctrl.Stop(cancelCtx) }()
	round27Await(t, cancelCtx.waiting)
	cancel()
	if err := round27Await(t, canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled duplicate returned %v", err)
	}
	ctrl.mu.Lock()
	gotID := ctrl.castRequestID
	ctrl.mu.Unlock()
	if gotID != requestID || calls.Load() != 1 || ctrl.Status().State != CastStopping {
		t.Fatal("a duplicate interrupted the original Stop")
	}

	release()
	err := round27Await(t, first)
	result := round27Await(t, duplicate)
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") || result.err != err ||
		result.status.State != CastIdle || result.status.Error != err.Error() || calls.Load() != 1 {
		t.Fatalf("Stop errors first=%v duplicate=%v, status=%+v, SOAP calls=%d", err, result.err, result.status, calls.Load())
	}
}

func TestRound27StopAfterNewCastDoesNotJoinSupersededStop(t *testing.T) {
	ctrl, dev, entered, release, calls := round27FailingStop(t)
	first := make(chan error, 1)
	go func() { first <- ctrl.Stop(t.Context()) }()
	round27Await(t, entered)
	newDevice := Device{ID: dev.ID, FriendlyName: "demo-b", AVTransportURL: dev.AVTransportURL}
	cast := make(chan error, 1)
	go func() {
		cast <- ctrl.Cast(t.Context(), newDevice, "demo-b", "http://127.0.0.1/demo-b.mp4", nil, false, nil)
	}()
	round27WaitForStatus(t, ctrl, CastPreparing, "demo-b")
	second := make(chan error, 1)
	go func() { second <- ctrl.Stop(t.Context()) }()
	round27WaitForStatus(t, ctrl, CastStopping, "demo-b")
	release()
	if err := round27Await(t, first); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("first Stop returned %v", err)
	}
	if err := round27Await(t, cast); !errors.Is(err, context.Canceled) {
		t.Fatalf("superseded cast returned %v", err)
	}
	if err := round27Await(t, second); err != nil || ctrl.Status().State != CastIdle ||
		ctrl.Status().Error != "" || calls.Load() != 1 {
		t.Fatalf("second Stop returned %v, status=%+v, SOAP calls=%d", err, ctrl.Status(), calls.Load())
	}
}

func round27WaitForStatus(t *testing.T, ctrl *Controller, state CastState, device string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if got := ctrl.Status(); got.State == state && got.DeviceName == device {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("status = %+v, want %s for %s", ctrl.Status(), state, device)
}

func TestRound27ReceiverLocalTransportStates(t *testing.T) {
	r := &Receiver{ListenAddr: "127.0.0.1:0", DisableSSDP: true}
	r.SetTransportState("PLAYING")
	addr, err := r.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop() })
	endpoint := "http://" + addr + "/AVTransport/control"
	client := NewClient(nil)
	for _, state := range []string{"PLAYING", "PAUSED_PLAYBACK", "STOPPED", "NO_MEDIA_PRESENT"} {
		r.SetTransportState(state)
		r.SetTransportState("demo-a")
		info, err := client.call(t.Context(), endpoint, avTransportType, "GetTransportInfo", instanceZero)
		if err != nil || !strings.Contains(info, soapArgument("CurrentTransportState", state)) {
			t.Fatalf("GetTransportInfo = %q, error=%v, want %s", info, err, state)
		}
	}
}
