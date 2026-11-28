package dlna

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestRound29StoppedReceiverReportsAcknowledgedSeek(t *testing.T) {
	var providerCalls atomic.Int32
	r := &Receiver{
		ListenAddr: "127.0.0.1:0", DisableSSDP: true,
		PositionProvider: func() (time.Duration, time.Duration) {
			providerCalls.Add(1)
			return 45 * time.Second, time.Minute
		},
	}
	addr, err := r.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop() })
	ctx := t.Context()
	endpoint := "http://" + addr + "/AVTransport/control"
	client := NewClient(nil)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	assertPosition := func(want time.Duration) {
		t.Helper()
		info, err := client.GetPositionInfo(ctx, endpoint)
		if err != nil || info.RelTime != want || info.TrackDuration != 0 {
			t.Fatalf("position info = %+v, error=%v, want %v of 0s", info, err, want)
		}
	}
	assertPosition(0)
	check(client.SetAVTransportURI(ctx, endpoint, "http://127.0.0.1/demo-a", "demo-a"))
	check(client.Seek(ctx, endpoint, 30*time.Second))
	assertPosition(30 * time.Second)
	check(client.Stop(ctx, endpoint))
	assertPosition(0)
	check(client.Seek(ctx, endpoint, 30*time.Second))
	check(client.SetAVTransportURI(ctx, endpoint, "http://127.0.0.1/demo-b", "demo-b"))
	assertPosition(0)
	if calls := providerCalls.Load(); calls != 0 {
		t.Errorf("stopped receiver read the live provider %d times", calls)
	}
}
