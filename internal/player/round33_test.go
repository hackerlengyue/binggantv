package player

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound33FFmpegRelaysHLSAfterHeadNotFound(t *testing.T) {
	testRangeRejectingHLS(t, "/demo-a.m3u8", "application/vnd.apple.mpegurl", false, http.StatusNotFound)
}

func TestRound33HTTPMediaProbeFallsBackAfterRejectedHEAD(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound,
		http.StatusMethodNotAllowed, http.StatusInternalServerError, http.StatusNotImplemented} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var head, ranged, plain atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodHead:
					head.Add(1)
					w.Header().Set("Content-Type", "video/mp2t")
					w.WriteHeader(status)
				case r.Header.Get("Range") != "":
					ranged.Add(1)
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				default:
					plain.Add(1)
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2,\ndemo-b.ts\n#EXT-X-ENDLIST\n")
				}
			}))
			defer origin.Close()
			probe := probeHTTPMedia(t.Context(), StreamOptions{URL: origin.URL + "/demo-a", DisableSystemProxy: true, Timeout: time.Second})
			if !probe.isPlaylist || !probe.finite || !probe.rejectedRange || head.Load() != 1 || ranged.Load() != 1 || plain.Load() != 1 {
				t.Fatalf("probe=%+v, HEAD=%d, ranged GET=%d, plain GET=%d", probe, head.Load(), ranged.Load(), plain.Load())
			}
		})
	}
}
