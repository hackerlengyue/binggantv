//go:build linux || windows

package mpvbackend

import (
	"sync"
	"testing"
	"unsafe"

	"binggantv/internal/player"
)

// TestBackendOpenWarmReuseTogglesCachePauseInitial exercises two consecutive
// Backend.Open calls (and a third back to live) on one fake libmpv handle,
// proving the actual Open path writes cache-pause-initial="yes" before a live
// loadfile and explicitly resets it to "no" before a subsequent finite VOD
// loadfile on the same reused handle.
func TestBackendOpenWarmReuseTogglesCachePauseInitial(t *testing.T) {
	type op struct {
		kind  string
		name  string
		value string
	}
	var (
		mu   sync.Mutex
		ops  []op
		live = map[string]string{}
	)
	b := &Backend{
		handle: 1,
		lib: &mpvLib{
			setPropertyString: func(_ uintptr, name, value *byte) int32 {
				k := goStringFromC(unsafe.Pointer(name))
				v := goStringFromC(unsafe.Pointer(value))
				mu.Lock()
				live[k] = v
				ops = append(ops, op{kind: "prop", name: k, value: v})
				mu.Unlock()
				return 0
			},
			command: func(_ uintptr, args **byte) int32 {
				cmd := ""
				if args != nil && *args != nil {
					cmd = goStringFromC(unsafe.Pointer(*args))
				}
				mu.Lock()
				ops = append(ops, op{kind: "cmd", name: cmd, value: live["cache-pause-initial"]})
				mu.Unlock()
				return 0
			},
			getPropertyString: func(uintptr, *byte) unsafe.Pointer { return nil },
			free:              func(unsafe.Pointer) {},
		},
	}

	steps := []struct {
		name string
		req  player.BackendOpenRequest
		want string
	}{
		{
			name: "first open live",
			req:  player.BackendOpenRequest{URL: "http://example.test/live/index.m3u8", LiveStream: true},
			want: "yes",
		},
		{
			name: "second open finite VOD on reused handle",
			req:  player.BackendOpenRequest{URL: "http://example.test/vod/movie.mp4", LiveStream: false},
			want: "no",
		},
		{
			name: "third open live on reused handle",
			req:  player.BackendOpenRequest{URL: "rtsp://example.test/live/cam1", LiveStream: true},
			want: "yes",
		},
	}

	for _, step := range steps {
		mu.Lock()
		ops = ops[:0]
		mu.Unlock()

		if err := b.Open(step.req); err != nil {
			t.Fatalf("%s: Open() error = %v", step.name, err)
		}

		mu.Lock()
		stepOps := append([]op(nil), ops...)
		mu.Unlock()

		sawPropBeforeLoad := false
		sawLoad := false
		for _, o := range stepOps {
			if o.kind == "prop" && o.name == "cache-pause-initial" {
				if sawLoad {
					t.Fatalf("%s: cache-pause-initial written after loadfile", step.name)
				}
				if o.value != step.want {
					t.Fatalf("%s: cache-pause-initial set to %q, want %q", step.name, o.value, step.want)
				}
				sawPropBeforeLoad = true
			}
			if o.kind == "cmd" && o.name == "loadfile" {
				if o.value != step.want {
					t.Fatalf("%s: live handle state at loadfile had cache-pause-initial=%q, want %q", step.name, o.value, step.want)
				}
				sawLoad = true
			}
		}
		if !sawPropBeforeLoad || !sawLoad {
			t.Fatalf("%s: expected cache-pause-initial=%q before loadfile, ops=%+v", step.name, step.want, stepOps)
		}
	}
}
