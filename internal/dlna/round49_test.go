package dlna

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound49PreparedReceiverKeepsMediaDurationWhenStopped(t *testing.T) {
	const duration = 30 * time.Second
	var loaded atomic.Uint64
	receiver := &Receiver{
		ListenAddr: "127.0.0.1:0", DisableSSDP: true,
		MediaDurationProvider: func(gen uint64) time.Duration {
			if gen == loaded.Load() {
				return duration
			}
			return 0
		},
		PositionProvider: func() (time.Duration, time.Duration) { return 45 * time.Second, 0 },
	}
	ctx := t.Context()
	addr, err := receiver.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = receiver.Stop() })
	control := "http://" + addr + "/AVTransport/control"
	client := NewClient(nil)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	position := func(pos, dur time.Duration) {
		t.Helper()
		info, err := client.GetPositionInfo(ctx, control)
		if err != nil || info.RelTime != pos || info.TrackDuration != dur {
			t.Fatalf("position = %+v, %v, want %s of %s", info, err, pos, dur)
		}
	}
	state := func(want string) {
		t.Helper()
		xml, err := client.call(ctx, control, avTransportType, "GetTransportInfo", instanceZero)
		if err != nil || !strings.Contains(xml, "<CurrentTransportState>"+want+"</CurrentTransportState>") {
			t.Fatalf("GetTransportInfo = %q, %v, want %s", xml, err, want)
		}
	}

	state("NO_MEDIA_PRESENT")
	position(0, 0)
	check(client.SetAVTransportURI(ctx, control, "http://127.0.0.1/demo-a.mp4", "demo-a"))
	state("STOPPED")
	position(0, 0)
	loaded.Store(1)
	position(0, duration)
	receiver.SetPositionForMedia(1, 12*time.Second)
	position(12*time.Second, duration)
	check(client.Stop(ctx, control))
	state("STOPPED")
	position(0, duration)
	receiver.SetPositionForMedia(1, 12*time.Second)
	position(0, duration)
	check(client.SetAVTransportURI(ctx, control, "http://127.0.0.1/demo-b.mp4", "demo-b"))
	position(0, 0)
	check(client.SetAVTransportURI(ctx, control, "", ""))
	state("NO_MEDIA_PRESENT")
	position(0, 0)
}
