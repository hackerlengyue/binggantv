package player

import "testing"

// TestPlanNativeOpenRequestCarriesLiveStream pins Fix 6's app→engine signal:
// the open-time liveness classification must reach BackendOpenRequest so the
// engine can fill its initial cache before advancing a live stream.
func TestPlanNativeOpenRequestCarriesLiveStream(t *testing.T) {
	for _, tc := range []struct {
		name string
		live bool
	}{
		{name: "live open", live: true},
		{name: "finite open", live: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := PlanNativeOpenRequest(NativeOpenConfig{
				PlayURL:    "http://example.test/live/index.m3u8",
				LiveStream: tc.live,
			})
			if req.LiveStream != tc.live {
				t.Fatalf("PlanNativeOpenRequest().LiveStream = %v, want %v", req.LiveStream, tc.live)
			}
		})
	}
}
