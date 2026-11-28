package preview

import (
	"slices"
	"testing"
	"time"

	"kankan/internal/testmedia"
)

func TestRound48GzipLatencyAndBadge(t *testing.T) {
	const automaticRange = "bytes=0-1023"
	hls := testmedia.StoredGzipPayload(t, []byte("#EXTM3U\n#EXT-X-ENDLIST\n"))
	html := testmedia.GzipPayload(t, []byte("<!--demo-a--><html>demo-b</html>"), 0, "")
	for _, tc := range []struct {
		name, callerRange string
		full, partial     []byte
		retry, reachable  bool
	}{
		{name: "header only", full: hls, partial: hls[:10], retry: true, reachable: true},
		{name: "two deflate bytes", full: hls, partial: hls[:12], retry: true, reachable: true},
		{name: "truncated HTML", full: html, partial: html[:len(html)-8], retry: true},
		{name: "complete tiny 206", full: hls, partial: hls, reachable: true},
		{name: "caller range", full: hls, partial: hls[:10], callerRange: "bytes=0-9"},
		{name: "full response with truncated trailer", full: hls[:len(hls)-8]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, ranges := testmedia.GzipPartialProbeOrigin(t, tc.full, tc.partial)
			target := origin.URL + "/demo-a"
			headers := map[string]string{"Accept-Encoding": "gzip"}
			want := []string{automaticRange}
			if tc.callerRange != "" {
				headers["Range"] = tc.callerRange
				want[0] = tc.callerRange
			}
			if tc.retry {
				want = append(want, "")
			}
			check := func(entry LatencyEntry) {
				t.Helper()
				if entry.Reachable != tc.reachable || entry.DelayMs <= 0 || entry.ProbedAt.IsZero() {
					t.Fatalf("latency = %+v, want reachable=%t with timing", entry, tc.reachable)
				}
			}
			check(ProbeStreamLatency(t.Context(), origin.Client(), target, "", headers))
			if got := ranges(); !slices.Equal(got, want) {
				t.Fatalf("direct ranges = %q, want %q", got, want)
			}
			manager := NewManager(t.TempDir(), "", 1, 2*time.Second)
			t.Cleanup(manager.CancelAll)
			badge := make(chan LatencyEntry, 1)
			manager.RequestLatency(t.Context(), origin.Client(), "demo-a", target, "", headers, func(entry LatencyEntry) {
				badge <- entry
			})
			select {
			case entry := <-badge:
				check(entry)
			case <-time.After(3 * time.Second):
				t.Fatal("latency badge did not update")
			}
			if got := ranges()[len(want):]; !slices.Equal(got, want) {
				t.Fatalf("badge ranges = %q, want %q", got, want)
			}
		})
	}
}
