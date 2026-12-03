//go:build linux || windows

package mpvbackend

import (
	"testing"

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
