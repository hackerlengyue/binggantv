//go:build linux || windows

package mpvbackend

import (
	"testing"
	"time"
	"unsafe"
)

func BenchmarkMPVRenderFrame(b *testing.B) {
	const width, height = 1920, 1080
	backend := Backend{
		lib: &mpvLib{
			renderContextUpdate: func(uintptr) uint64 { return mpvRenderUpdateFrame },
			renderContextRender: func(_ uintptr, ptr unsafe.Pointer) int32 {
				params := (*[5]mpvRenderParam)(ptr)
				if size := *(*[2]int32)(params[0].data); size != [2]int32{width, height} {
					b.Fatalf("render size = %v", size)
				}
				if stride := *(*uintptr)(params[2].data); stride != width*4 {
					b.Fatalf("render stride = %d", stride)
				}
				*(*byte)(params[3].data) = 255
				return 0
			},
		},
		renderCtx: 1,
		sawBusy:   true,
	}
	b.ReportAllocs()
	for b.Loop() {
		backend.renderOneFrame(width, height, 0, time.Time{})
	}
}
