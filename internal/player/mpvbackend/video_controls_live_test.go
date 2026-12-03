//go:build linux || windows

package mpvbackend

import (
	"math"
	"slices"
	"testing"
	"unsafe"

	"binggantv/internal/player"
)

func TestLiveVideoControlsPublishRenderWakeAfterPropertyWrites(t *testing.T) {
	b := &Backend{handle: 1, renderWake: make(chan struct{}, 1)}
	writes := 0
	b.lib = &mpvLib{setPropertyString: func(uintptr, *byte, *byte) int32 {
		writes++
		if b.forceRender {
			t.Error("render loop can consume the forced paint before the properties are applied")
		}
		return 0
	}}

	b.SetVideoTransform(player.VideoTransform{RotateDeg: 90, Zoom: 2})
	if writes != 2 {
		t.Fatalf("transform wrote %d properties, want zoom and vf", writes)
	}
	select {
	case <-b.renderWake:
	default:
		t.Fatal("transform did not wake the render loop")
	}
	if !b.forceRender {
		t.Fatal("transform wake did not request a forced render")
	}

	b.forceRender = false
	b.SetVideoColor(player.VideoColor{Brightness: 50})
	if writes != 3 {
		t.Fatalf("color changed %d properties, want one additional vf update", writes)
	}
	select {
	case <-b.renderWake:
	default:
		t.Fatal("color did not wake the render loop")
	}
	if !b.forceRender || b.lastReq.VideoTransform.RotateDeg != 90 || b.lastReq.VideoColor.Brightness != 50 {
		t.Fatal("color update lost the forced redraw or the active transform")
	}
}

func TestLiveVideoControlsLoopPropertiesWakePoll(t *testing.T) {
	type property struct{ name, value string }
	b := &Backend{handle: 1, pollWake: make(chan struct{}, 1)}
	var writes []property
	b.lib = &mpvLib{setPropertyString: func(_ uintptr, name, value *byte) int32 {
		select {
		case <-b.pollWake:
			t.Error("poll woke before the property writes completed")
		default:
		}
		writes = append(writes, property{goStringFromC(unsafe.Pointer(name)), goStringFromC(unsafe.Pointer(value))})
		return 0
	}}
	check := func(want ...property) {
		t.Helper()
		if !slices.Equal(writes, want) {
			t.Fatalf("property writes = %v, want %v", writes, want)
		}
		select {
		case <-b.pollWake:
		default:
			t.Fatal("loop property update did not wake the poller")
		}
		writes = nil
	}

	b.SetLoopFile(true)
	check(property{"loop-file", "inf"})
	if !b.lastReq.LoopFile {
		t.Fatal("loop-file enable was lost from the last open request")
	}
	b.SetLoopFile(false)
	check(property{"loop-file", "no"})
	if b.lastReq.LoopFile {
		t.Fatal("loop-file disable was lost from the last open request")
	}

	for _, tc := range []struct {
		name string
		a, b float64
	}{
		{"negative start", -1, 20},
		{"negative end", 12, -1},
		{"zero length", 0, 0},
		{"equal endpoints", 12, 12},
		{"backward range", 12, 10},
		{"NaN start", math.NaN(), 20},
		{"infinite end", 12, math.Inf(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b.SetABLoop(0, 20.5)
			check(property{"ab-loop-a", "0.000"}, property{"ab-loop-b", "20.500"})
			if b.lastReq.ABLoopA != 0 || b.lastReq.ABLoopB != 20.5 {
				t.Fatal("armed A-B range was lost from the last open request")
			}
			b.SetABLoop(tc.a, tc.b)
			check(property{"ab-loop-a", "no"}, property{"ab-loop-b", "no"})
			if b.lastReq.ABLoopA != -1 || b.lastReq.ABLoopB != -1 {
				t.Fatal("clearing the A-B loop left endpoints in the last open request")
			}
		})
	}
}
