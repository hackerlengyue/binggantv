//go:build linux || windows

package mpvbackend

import (
	"image"
	"testing"
	"time"
	"unsafe"

	"binggantv/internal/player"
)

func TestReplacementSuppressesPreviousTelemetryAndDetectsIdleAfterBusy(t *testing.T) {
	props := map[string][]byte{}
	set := func(name, value string) { props[name] = cString(value) }
	b := &Backend{
		handle: 1,
		lib: &mpvLib{
			command:           func(uintptr, **byte) int32 { return 0 },
			setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 },
			getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
				if value := props[goStringFromC(unsafe.Pointer(name))]; value != nil {
					return unsafe.Pointer(&value[0])
				}
				return nil
			},
			free: func(unsafe.Pointer) {},
		},
	}

	req := player.BackendOpenRequest{URL: "https://example.test/stream", TimeoutSec: 60}
	if err := b.Open(req); err != nil {
		t.Fatal(err)
	}
	set("playlist-playing-pos", "0")
	set("width", "1280")
	set("height", "720")
	set("time-pos", "5")
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "playing" || snap.Width != 1280 || snap.PositionSec != 5 {
		t.Fatalf("active load snapshot = %+v", snap)
	}
	frame := image.NewRGBA(image.Rect(0, 0, 16, 16))
	before := b.loadStarted
	b.publishFrame(frame, before)
	if b.Bitmap() == nil {
		t.Fatal("active load did not publish a bitmap")
	}

	// Reload the same URL. mpv removes the old playlist entry right away,
	// but can still report that file's dimensions, position and EOF.
	if err := b.Open(req); err != nil {
		t.Fatal(err)
	}
	set("playlist-playing-pos", "-1")
	set("eof-reached", "yes")
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "loading" || snap.Width != 0 || snap.PositionSec != 0 || snap.Error != "" {
		t.Fatalf("previous load leaked into replacement snapshot %+v", snap)
	}
	b.publishFrame(frame, before)
	b.publishFrame(frame, b.loadStarted)
	if b.Bitmap() != nil {
		t.Fatal("previous load's bitmap survived the replacement")
	}

	set("playlist-playing-pos", "0")
	set("eof-reached", "no")
	set("core-idle", "yes")
	for _, name := range []string{"width", "height", "time-pos"} {
		delete(props, name)
	}
	b.pollStats()
	if !b.sawBusy || b.everStarted || b.Snapshot().State != "loading" {
		t.Fatalf("busy load: sawBusy=%v, everStarted=%v, state=%s", b.sawBusy, b.everStarted, b.Snapshot().State)
	}
	set("playlist-playing-pos", "-1")
	set("idle-active", "yes")
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "failed" || snap.Error == "" {
		t.Fatalf("load that returned to idle should fail before its timeout: %+v", snap)
	}
}

func TestFrameListenerCoalescesWhileBitmapIsPending(t *testing.T) {
	current := time.Now()
	b := Backend{loadStarted: current, sawBusy: true}
	redraws := 0
	b.SetFrameListener(func() { redraws++ })
	first := image.NewRGBA(image.Rect(0, 0, 16, 16))
	second := image.NewRGBA(image.Rect(0, 0, 16, 16))

	b.publishFrame(first, current)
	b.publishFrame(second, current)
	if redraws != 1 || b.readyBuf != second {
		t.Fatalf("pending frames = %p, redraws = %d, want newest frame and one redraw", b.readyBuf, redraws)
	}
	if b.Bitmap() == nil || b.shownBuf != second {
		t.Fatal("UI did not receive the newest frame")
	}
	b.publishFrame(first, current)
	if redraws != 2 {
		t.Fatalf("redraws after consuming the previous frame = %d, want 2", redraws)
	}
}
