package epg

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestLookupDistinguishesSourceFailureFromValidEmptySchedule(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 30, 0, 0, time.UTC)
	validEmptyXML := `<?xml version="1.0" encoding="UTF-8"?><tv><channel id="other"><display-name>Other</display-name></channel></tv>`
	validLiveXML := `<?xml version="1.0" encoding="UTF-8"?><tv>
		<channel id="ch1"><display-name>News</display-name></channel>
		<programme start="20261204120000 +0000" stop="20261204130000 +0000" channel="ch1"><title>Midday News</title></programme>
	</tv>`
	validExpiredXML := `<?xml version="1.0" encoding="UTF-8"?><tv>
		<channel id="ch1"><display-name>News</display-name></channel>
		<programme start="20261203100000 +0000" stop="20261203110000 +0000" channel="ch1"><title>Yesterday</title></programme>
	</tv>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/down.xml", "/down-diyp", "/down-xtream/player_api.php":
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		case "/empty.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprint(w, validEmptyXML)
		case "/live.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprint(w, validLiveXML)
		case "/expired.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprint(w, validExpiredXML)
		case "/empty-diyp":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"epg_data":[]}`)
		case "/malformed-diyp":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"epg_data":[{}]}`)
		case "/malformed-diyp-with-date":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"date":"2026-12-04","epg_data":[{}]}`)
		case "/empty-xtream/player_api.php":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"epg_listings":[]}`)
		case "/malformed-xtream/player_api.php":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"epg_listings":[{}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ch := model.Channel{
		model.KeyTvgID:    "ch1",
		model.KeyName:     "News",
		model.KeyStreamID: "42",
	}

	cases := []struct {
		name       string
		sources    []SourceSpec
		cancelCtx  bool
		wantFailed bool
		wantProgs  int
	}{
		{
			name:       "single XMLTV HTTP 503 fails",
			sources:    []SourceSpec{{URL: srv.URL + "/down.xml"}},
			wantFailed: true,
		},
		{
			name:       "single DIYP HTTP 503 fails",
			sources:    []SourceSpec{{URL: srv.URL + "/down-diyp", Kind: formatDIYP}},
			wantFailed: true,
		},
		{
			name:       "single Xtream HTTP 503 fails",
			sources:    []SourceSpec{{URL: srv.URL + "/down-xtream", Kind: formatXtream, Username: "u", Password: "p", StreamID: "42"}},
			wantFailed: true,
		},
		{
			name:       "canceled context fails before attempting source",
			sources:    []SourceSpec{{URL: srv.URL + "/live.xml"}},
			cancelCtx:  true,
			wantFailed: true,
		},
		{
			name:       "single valid XMLTV with no matching channel is confirmed empty",
			sources:    []SourceSpec{{URL: srv.URL + "/empty.xml"}},
			wantFailed: false,
		},
		{
			name:       "single valid DIYP with empty epg_data is confirmed empty",
			sources:    []SourceSpec{{URL: srv.URL + "/empty-diyp", Kind: formatDIYP}},
			wantFailed: false,
		},
		{
			name:       "extensionless DIYP returning valid empty epg_data is confirmed empty",
			sources:    []SourceSpec{{URL: srv.URL + "/empty-diyp"}},
			wantFailed: false,
		},
		{
			name:       "single valid Xtream with empty listings is confirmed empty",
			sources:    []SourceSpec{{URL: srv.URL + "/empty-xtream", Kind: formatXtream, Username: "u", Password: "p", StreamID: "42"}},
			wantFailed: false,
		},
		{
			name:       "single Xtream with only malformed listing rows reports failure",
			sources:    []SourceSpec{{URL: srv.URL + "/malformed-xtream", Kind: formatXtream, Username: "u", Password: "p", StreamID: "42"}},
			wantFailed: true,
		},
		{
			name:       "single DIYP with only malformed epg_data rows reports failure",
			sources:    []SourceSpec{{URL: srv.URL + "/malformed-diyp", Kind: formatDIYP}},
			wantFailed: true,
		},
		{
			name:       "extensionless DIYP with only malformed epg_data rows reports failure",
			sources:    []SourceSpec{{URL: srv.URL + "/malformed-diyp"}},
			wantFailed: true,
		},
		{
			name:       "single DIYP with date and only malformed epg_data rows reports failure",
			sources:    []SourceSpec{{URL: srv.URL + "/malformed-diyp-with-date", Kind: formatDIYP}},
			wantFailed: true,
		},
		{
			name:       "primary HTTP 503 plus backup with no match still reports failure",
			sources:    []SourceSpec{{URL: srv.URL + "/down.xml"}, {URL: srv.URL + "/empty.xml"}},
			wantFailed: true,
		},
		{
			name:       "primary HTTP 503 plus backup with live match succeeds",
			sources:    []SourceSpec{{URL: srv.URL + "/down.xml"}, {URL: srv.URL + "/live.xml"}},
			wantFailed: false,
			wantProgs:  1,
		},
		{
			name:       "expired match followed by backup failure still publishes confirmed expired guide",
			sources:    []SourceSpec{{URL: srv.URL + "/expired.xml"}, {URL: srv.URL + "/down.xml"}},
			wantFailed: false,
			wantProgs:  1,
		},
		{
			name:       "no configured sources is not a source failure",
			sources:    nil,
			wantFailed: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.cancelCtx {
				cctx, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cctx
			}
			mgr := NewManager("", time.Hour)
			res := mgr.Lookup(ctx, srv.Client(), ch, tc.sources, now)
			if res.Failed != tc.wantFailed {
				t.Fatalf("Lookup().Failed = %v, want %v (attempts=%+v)", res.Failed, tc.wantFailed, res.Attempts)
			}
			if len(res.Programs) != tc.wantProgs {
				t.Fatalf("len(Programs) = %d, want %d", len(res.Programs), tc.wantProgs)
			}
		})
	}
}
