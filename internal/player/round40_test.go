package player

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"kankan/internal/model"
)

func TestRound40CatchupMatchesDecodedPathSegments(t *testing.T) {
	start := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	timestamp := strconv.FormatInt(start.Unix(), 10)
	for _, tc := range []struct {
		name, path, mode, template string
		wantPath, wantQuery        string
	}{
		{
			name: "Flussonic index", path: "/demo-a%2Fdemo-b/%69ndex.m3u8", mode: "flussonic",
			wantPath: "/demo-a%2Fdemo-b/timeshift_abs-" + timestamp + ".m3u8", wantQuery: "q=1",
		},
		{
			name: "Flussonic video", path: "/demo-a%2Fdemo-b/%76ideo.m3u8", mode: "flussonic",
			wantPath: "/demo-a%2Fdemo-b/archive-" + timestamp + "-3600.m3u8", wantQuery: "q=1",
		},
		{
			name: "PLTV explicit template", path: "/%50LTV/demo-a%2Fdemo-b.ts", template: "/%50LTV/demo-a%2Fdemo-b.ts?q=1#f",
			wantPath: "/TVOD/demo-a%2Fdemo-b.ts", wantQuery: "q=1",
		},
		{
			name: "PLTV default playseek", path: "/%50LTV/demo-a%2fdemo-b.ts",
			wantPath: "/TVOD/demo-a%2fdemo-b.ts", wantQuery: "q=1&playseek=20261128100000-20261128110000",
		},
		{
			name: "Flussonic slash within final segment", path: "/demo-a%2Findex.m3u8", mode: "flussonic",
			wantPath: "/demo-a%2Findex.m3u8", wantQuery: fmt.Sprintf("duration=3600&q=1&utc=%s", timestamp),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.EscapedPath(); got != tc.wantPath {
					t.Errorf("origin escaped path = %q, want %q", got, tc.wantPath)
				}
				if got := r.URL.RawQuery; got != tc.wantQuery {
					t.Errorf("origin query = %q, want %q", got, tc.wantQuery)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer origin.Close()

			ch := model.Channel{model.KeyURL: origin.URL + tc.path + "?q=1#f"}
			template := tc.template
			if template != "" {
				template = origin.URL + template
			}
			if !SupportsCatchup(ch, tc.mode, template) {
				t.Fatal("channel should support catchup")
			}
			got, ok := BuildCatchupURL(ch, tc.mode, template, start, end, true)
			want := origin.URL + tc.wantPath + "?" + tc.wantQuery + "#f"
			if !ok || got != want {
				t.Fatalf("catchup URL = %q, ok=%t, want %q", got, ok, want)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, got, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := origin.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("origin status = %s", resp.Status)
			}
		})
	}

	ch := model.Channel{model.KeyURL: "http://127.0.0.1/demo-a%2FPLTV%2Fdemo-b.ts?q=/PLTV/#/PLTV/"}
	if got, ok := BuildCatchupURL(ch, "", "", start, end, true); ok || got != "" || SupportsCatchup(ch, "", "") {
		t.Fatalf("false PLTV match outside a path segment: URL=%q, ok=%t", got, ok)
	}
}
