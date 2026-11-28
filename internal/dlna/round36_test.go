package dlna

import (
	"testing"
	"time"
)

func TestRound36MediaHooksRunInsideCommandLock(t *testing.T) {
	run := &receiverRun{
		mediaGen: 1,
		media:    ReceivedMedia{URL: "http://127.0.0.1/demo-a", Volume: 25},
	}
	receiver := &Receiver{run: run}
	volume, muted := 78, true
	position := 35 * time.Second
	hooks := 0
	underCommandLock := func() {
		t.Helper()
		hooks++
		if run.commands.TryLock() {
			run.commands.Unlock()
			t.Fatal("hook ran outside the SOAP command lock")
		}
	}
	if !receiver.UpdateRenderingForMedia(1, &volume, &muted, func() {
		underCommandLock()
		if run.media.Volume != volume || run.media.Muted != muted {
			t.Errorf("hook observed rendering state %+v", run.media)
		}
	}) {
		t.Fatal("current rendering state was rejected")
	}
	if !receiver.SetPositionForMediaWithHook(1, position, func() {
		underCommandLock()
		if run.media.Position != position {
			t.Errorf("hook observed position %v, want %v", run.media.Position, position)
		}
	}) {
		t.Fatal("current seek was rejected")
	}

	for _, generation := range []uint64{0, 2} {
		if receiver.UpdateRenderingForMedia(generation, &volume, &muted, underCommandLock) ||
			receiver.SetPositionForMediaWithHook(generation, position, underCommandLock) {
			t.Fatalf("update accepted stale or missing media generation %d", generation)
		}
	}
	run.media.URL = ""
	if receiver.UpdateRenderingForMedia(1, &volume, &muted, underCommandLock) ||
		receiver.SetPositionForMediaWithHook(1, position, underCommandLock) {
		t.Fatal("update accepted empty media")
	}
	if hooks != 2 {
		t.Fatalf("hooks called %d times, want 2", hooks)
	}
}
