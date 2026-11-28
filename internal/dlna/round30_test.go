package dlna

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound30SetPositionUpdatesStoppedMediaAndStopResetsIt(t *testing.T) {
	var providerCalls atomic.Int32
	receiver := &Receiver{
		ListenAddr: "127.0.0.1:0", DisableSSDP: true,
		PositionProvider: func() (time.Duration, time.Duration) {
			providerCalls.Add(1)
			return 45 * time.Second, time.Minute
		},
	}
	ctx := t.Context()
	addr, err := receiver.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Stop()
	control := "http://" + addr + "/AVTransport/control"
	client := NewClient(nil)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	position := func(want time.Duration, wire string) {
		t.Helper()
		info, err := client.GetPositionInfo(ctx, control)
		if err != nil || info.RelTime != want {
			t.Fatalf("GetPositionInfo=%+v, error=%v, want %v", info, err, want)
		}
		raw, err := client.call(ctx, control, avTransportType, "GetPositionInfo", instanceZero)
		if err != nil || !strings.Contains(raw, "<RelTime>"+wire+"</RelTime>") {
			t.Fatalf("GetPositionInfo XML=%q, error=%v, want %s", raw, err, wire)
		}
	}

	receiver.SetPosition(time.Minute)
	position(0, "00:00:00")
	check(client.SetAVTransportURI(ctx, control, "http://127.0.0.1/demo-a", "demo-a"))
	check(client.Seek(ctx, control, 30*time.Second))
	receiver.SetPosition(20 * time.Second)
	position(20*time.Second, "00:00:20")
	receiver.SetPosition(-time.Second)
	position(0, "00:00:00")
	if calls := providerCalls.Load(); calls != 0 {
		t.Fatalf("position provider was called %d times while stopped or without media", calls)
	}

	check(client.Play(ctx, control))
	position(45*time.Second, "00:00:45")
	calls := providerCalls.Load()
	check(client.Stop(ctx, control))
	position(0, "00:00:00")
	if providerCalls.Load() != calls {
		t.Fatal("position provider was called after Stop")
	}
}
