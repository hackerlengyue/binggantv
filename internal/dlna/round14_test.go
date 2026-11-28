package dlna

import (
	"context"
	"errors"
	"testing"
)

func TestRound14CancelledStopWaitingOnGateRestoresTruthfulStatus(t *testing.T) {
	ctrl := NewController(nil)
	ctrl.mu.Lock()
	ctrl.active = &castSession{requestID: 1, device: Device{ID: "dev-1", FriendlyName: "Living Room TV"}}
	ctrl.status = CastStatus{State: CastCasting, DeviceID: "dev-1", DeviceName: "Living Room TV"}
	ctrl.mu.Unlock()

	// Hold the command gate so Stop blocks before stopping.
	_ = ctrl.lockCommands(context.Background())

	stopCtx, cancelStop := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- ctrl.Stop(stopCtx)
	}()

	// Wait until Stop has transitioned status to CastStopping while blocked on the gate.
	for ctrl.Status().State != CastStopping {
	}

	cancelStop()
	ctrl.unlockCommands()

	err := <-errCh
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from cancelled Stop, got %v", err)
	}
	st := ctrl.Status()
	if st.State == CastStopping {
		t.Fatalf("Controller.Status left stuck in CastStopping after Stop cancellation: %+v", st)
	}
	if st.State != CastCasting || st.DeviceID != "dev-1" {
		t.Fatalf("expected active cast status restored to CastCasting, got %+v", st)
	}
}

func TestRound14EnhancedRelayRequiredDoesNotFallbackDirect(t *testing.T) {
	_, _, _, err := ResolveCastURL(
		context.Background(),
		"http://stream.example/live.m3u8",
		nil,
		true,
		func(ctx context.Context, rawURL string, headers map[string]string) (string, func(), error) {
			return "", nil, ErrRelayRequired
		},
	)
	if !errors.Is(err, ErrRelayRequired) {
		t.Fatalf("expected ErrRelayRequired fail-closed error, got %v", err)
	}
}
