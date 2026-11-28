package preview

import (
	"slices"
	"testing"
	"time"

	"kankan/internal/testmedia"
)

func TestRound47ExplicitGzipLatencyAndBadge(t *testing.T) {
	const xhtml = `<?xml version="1.0"?><html xmlns="http://www.w3.org/1999/xhtml"><body>demo-a</body></html>`
	const hls = "#EXTM3U\n#EXT-X-TARGETDURATION:3\n#EXTINF:3,\ndemo-b.ts\n#EXT-X-ENDLIST\n"
	for _, tc := range []struct {
		name, body, customRange string
		extra                   int
		partial, reachable      bool
		wantRanges              []string
	}{
		{name: "full XHTML", body: xhtml, wantRanges: []string{"bytes=0-1023"}},
		{name: "full HLS", body: hls, reachable: true, wantRanges: []string{"bytes=0-1023"}},
		{name: "truncated header before XHTML", body: xhtml, extra: 1200, partial: true, wantRanges: []string{"bytes=0-1023", ""}},
		{name: "truncated header before HLS", body: hls, extra: 1200, partial: true, reachable: true, wantRanges: []string{"bytes=0-1023", ""}},
		{name: "caller zero range", body: xhtml, partial: true, customRange: "bytes=0-", wantRanges: []string{"bytes=0-"}},
		{name: "caller nonzero range", body: xhtml, partial: true, customRange: "bytes=20-49", reachable: true, wantRanges: []string{"bytes=20-49"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := testmedia.GzipPayload(t, []byte(tc.body), tc.extra, "")
			origin, ranges := testmedia.GzipProbeOrigin(t, payload, tc.partial)
			client := *origin.Client()
			client.Timeout = 2 * time.Second
			headers := map[string]string{"Accept-Encoding": "gzip"}
			if tc.customRange != "" {
				headers["Range"] = tc.customRange
			}
			check := func(name string, entry LatencyEntry) {
				t.Helper()
				if entry.Reachable != tc.reachable || entry.DelayMs <= 0 {
					t.Fatalf("%s = %+v, want reachable=%t with response timing", name, entry, tc.reachable)
				}
			}

			check("direct latency", ProbeStreamLatency(t.Context(), &client, origin.URL, "", headers))
			if got := ranges(); !slices.Equal(got, tc.wantRanges) {
				t.Fatalf("direct Range requests = %q, want %q", got, tc.wantRanges)
			}
			manager := NewManager(t.TempDir(), "", 1, 2*time.Second)
			t.Cleanup(manager.CancelAll)
			callback := make(chan LatencyEntry, 1)
			manager.RequestLatency(t.Context(), &client, "demo-a", origin.URL, "", headers, func(entry LatencyEntry) {
				callback <- entry
			})
			select {
			case entry := <-callback:
				check("badge", entry)
				if got := ranges()[len(tc.wantRanges):]; !slices.Equal(got, tc.wantRanges) {
					t.Fatalf("badge Range requests = %q, want %q", got, tc.wantRanges)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("latency badge did not report a result")
			}
		})
	}
}
