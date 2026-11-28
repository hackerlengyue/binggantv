package player

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"kankan/internal/model"
)

func TestRound39CatchupPreservesEscapedPathSegments(t *testing.T) {
	type request struct{ path, query string }
	requests := make(chan request, 1)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- request{r.URL.EscapedPath(), r.URL.RawQuery}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer origin.Close()
	start := time.Unix(1795860000, 0).UTC()
	stop := start.Add(time.Hour)
	ts := strconv.FormatInt(start.Unix(), 10)
	for _, tc := range []struct {
		name, mode, live, path, query string
	}{
		{"PLTV", "", "/PLTV/demo-a%2Fdemo-b.ts", "/TVOD/demo-a%2Fdemo-b.ts", "q=1&playseek=" + start.Format("20060102150405") + "-" + stop.Format("20060102150405")},
		{"Flussonic index", "flussonic", "/demo-a%2Fdemo-b/index.m3u8", "/demo-a%2Fdemo-b/timeshift_abs-" + ts + ".m3u8", "q=1"},
		{"Flussonic video", "flussonic", "/demo-a%2Fdemo-b/video.m3u8", "/demo-a%2Fdemo-b/archive-" + ts + "-3600.m3u8", "q=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := model.Channel{model.KeyURL: origin.URL + tc.live + "?q=1#f", model.KeyCatchup: tc.mode}
			got, ok := BuildCatchupURL(ch, "", "", start, stop, true)
			want := origin.URL + tc.path + "?" + tc.query + "#f"
			if !ok || got != want {
				t.Fatalf("catchup URL = %q (%t), want %q", got, ok, want)
			}
			resp, err := origin.Client().Get(got)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if got, want := <-requests, (request{tc.path, tc.query}); got != want {
				t.Errorf("origin request = %+v, want %+v", got, want)
			}
		})
	}
}
