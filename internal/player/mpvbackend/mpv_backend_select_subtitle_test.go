//go:build linux || windows

package mpvbackend

// Tests for the two libmpv-only halves of the Round 70 fixes: the property
// writes SelectSubtitleTrack performs (BUG-146) and the readings getFloat /
// getInt accept from mpv (BUG-148). Both need a real *Backend wired to a fake
// mpvLib, which only exists on the platforms that build this file: on macOS the
// backend is a stub (mpv_other.go). The option-plan halves are covered by the
// build-tag-free mpv_backend_test.go, so every platform still runs that.

import (
	"runtime"
	"testing"
	"time"
	"unsafe"

	"binggantv/internal/player"
)

func TestSelectSubtitleTrackAppliesBothProperties(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("libmpv backend only exists on Linux and Windows")
	}
	tests := []struct {
		name     string
		trackID  int
		wantSid  string
		wantShow string
	}{
		{name: "embedded track shows", trackID: 3, wantSid: "3", wantShow: "yes"},
		{name: "auto shows", trackID: 0, wantSid: "auto", wantShow: "yes"},
		{name: "off hides", trackID: -1, wantSid: "no", wantShow: "no"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			props := map[string]string{}
			b := &Backend{
				handle: 1,
				lib: &mpvLib{
					setPropertyString: func(_ uintptr, name, value *byte) int32 {
						props[goStringFromC(unsafe.Pointer(name))] = goStringFromC(unsafe.Pointer(value))
						return 0
					},
					free: func(unsafe.Pointer) {},
				},
			}
			b.SelectSubtitleTrack(tc.trackID)
			if got := props["sid"]; got != tc.wantSid {
				t.Errorf("sid = %q, want %q", got, tc.wantSid)
			}
			if got := props["sub-visibility"]; got != tc.wantShow {
				t.Errorf("sub-visibility = %q, want %q", got, tc.wantShow)
			}
		})
	}
}

// TestGetFloatAndIntRejectNonFinite pins BUG-148 at its source. mpv hands
// readings like "nan" or "inf" through strconv.ParseFloat without complaint;
// a NaN position then latches into a stall tracker whose every comparison
// against it is false, so the tile waits the whole stall timeout and reconnects
// forever.
func TestGetFloatAndIntRejectNonFinite(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("libmpv backend only exists on Linux and Windows")
	}
	newBackend := func(values map[string]string) *Backend {
		return &Backend{
			handle: 1,
			lib: &mpvLib{
				getPropertyString: func(_ uintptr, name *byte) unsafe.Pointer {
					value, ok := values[goStringFromC(unsafe.Pointer(name))]
					if !ok {
						return nil
					}
					// The backend frees what it reads, so every read gets its
					// own NUL-terminated copy.
					buf := cString(value)
					return unsafe.Pointer(&buf[0])
				},
				free: func(unsafe.Pointer) {},
			},
		}
	}

	nonFinite := map[string]string{
		"a": "nan", "b": "NaN", "c": "inf", "d": "+Inf", "e": "-inf", "f": "infinity", "g": " -Inf ",
	}
	for raw, spelling := range nonFinite {
		b := newBackend(map[string]string{raw: spelling})
		if got := b.getFloat(raw); got != 0 {
			t.Errorf("getFloat(%q=%q) = %v, want 0", raw, spelling, got)
		}
		if got := b.getInt(raw); got != 0 {
			t.Errorf("getInt(%q=%q) = %v, want 0", raw, spelling, got)
		}
	}

	// A rejected reading must fall through to the next candidate name instead
	// of becoming the value, so time-pos=nan still reports a duration.
	b := newBackend(map[string]string{"time-pos": "nan", "playback-time": "+Inf", "duration": "12.5", "width": "1920"})
	if got := b.getFloat("time-pos", "playback-time", "duration"); got != 12.5 {
		t.Errorf("getFloat fell back to %v, want 12.5 from the next finite name", got)
	}
	if got := b.getInt("time-pos", "width"); got != 1920 {
		t.Errorf("getInt fell back to %v, want 1920 from the next name", got)
	}
	for _, raw := range []string{"1e100", "-1e100"} {
		b := newBackend(map[string]string{"out-of-range": raw, "width": "1920"})
		if got := b.getInt("out-of-range", "width"); got != 1920 {
			t.Errorf("getInt accepted out-of-range value %q and returned %v, want 1920 from the next name", raw, got)
		}
	}

	// Finite readings survive untouched, including negatives and the
	// fractional fallback getInt uses for mpv's float-typed counters.
	frac := newBackend(map[string]string{"frame-drop-count": "-3.75", "rotate": "90", "missing": ""})
	if got := b.getFloat("duration"); got != 12.5 {
		t.Errorf("getFloat(duration) = %v, want 12.5", got)
	}
	if got := frac.getInt("frame-drop-count"); got != -3 {
		t.Errorf("getInt(fractional) = %v, want -3", got)
	}
	if got := frac.getInt("rotate"); got != 90 {
		t.Errorf("getInt(integer) = %v, want 90", got)
	}
	if got := frac.getFloat("missing"); got != 0 {
		t.Errorf("getFloat(missing) = %v, want 0", got)
	}
	if got := frac.getFloat("absent"); got != 0 {
		t.Errorf("getFloat(absent) = %v, want 0", got)
	}
}

func TestConcurrentSubtitleSelectionsKeepVisibilityWithTrack(t *testing.T) {
	entered, resume := make(chan struct{}), make(chan struct{})
	props := map[string]string{}
	b := &Backend{handle: 1, lib: &mpvLib{
		setPropertyString: func(_ uintptr, name, value *byte) int32 {
			key, val := goStringFromC(unsafe.Pointer(name)), goStringFromC(unsafe.Pointer(value))
			props[key] = val
			if key == "sid" && val == "3" {
				close(entered)
				<-resume
			}
			return 0
		},
	}}
	selected, disabled := make(chan struct{}), make(chan struct{})
	go func() { b.SelectSubtitleTrack(3); close(selected) }()
	<-entered
	go func() { b.SelectSubtitleTrack(-1); close(disabled) }()
	// Allow a second selection to finish if the first one is not serialized.
	select {
	case <-disabled:
	case <-time.After(50 * time.Millisecond):
	}
	close(resume)
	<-selected
	<-disabled
	if props["sid"] != "no" || props["sub-visibility"] != "no" {
		t.Fatalf("selection after disabling subtitles = %v", props)
	}
}

func TestRejectedOpenUpdatesSnapshot(t *testing.T) {
	b := &Backend{handle: 1, lib: &mpvLib{
		setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 },
		command:           func(uintptr, **byte) int32 { return -5 },
	}}
	err := b.Open(player.BackendOpenRequest{URL: "https://example.test/tv"})
	if err == nil {
		t.Fatal("loadfile error was lost")
	}
	b.pollStats()
	if snap := b.Snapshot(); snap.State != "failed" || snap.Error != "" {
		t.Fatalf("snapshot after rejected load = %+v, returned error = %v", snap, err)
	}
}

func TestSetSubtitleDelayMsWritesSignedSeconds(t *testing.T) {
	props := map[string]string{}
	b := &Backend{handle: 1, lib: &mpvLib{
		setPropertyString: func(_ uintptr, name, value *byte) int32 {
			props[goStringFromC(unsafe.Pointer(name))] = goStringFromC(unsafe.Pointer(value))
			return 0
		},
	}}
	for _, test := range []struct {
		ms   int
		want string
	}{{500, "0.500"}, {-100, "-0.100"}, {0, "0.000"}} {
		b.SetSubtitleDelayMs(test.ms)
		if got := props["sub-delay"]; got != test.want {
			t.Errorf("sub-delay after %dms = %q, want %q", test.ms, got, test.want)
		}
	}
}
