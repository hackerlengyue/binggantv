package epg

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestXMLTVRefreshRequiresCompleteRepresentation(t *testing.T) {
	// A complete programme followed by a missing </tv> is recoverable XMLTV.
	prefix := xmlGuide[:strings.Index(xmlGuide, "</programme>")+len("</programme>")]
	fullRange := fmt.Sprintf("bytes 0-%d/%d", len(prefix)-1, len(prefix))
	for _, tc := range []struct {
		name         string
		status       int
		contentRange string
		recoverable  bool
	}{
		{"partial status", 206, fullRange, false},
		{"partial range", 200, "bytes 0-9/100", false},
		{"malformed range", 200, "nonsense", false},
		{"short body", 200, fmt.Sprintf("bytes 0-%d/%d", len(prefix), len(prefix)+1), false},
		{"conditional response", 304, "", false},
		{"complete malformed XML", 200, "", true},
		{"complete range", 200, fullRange, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" || r.Header.Get("If-None-Match") != `"old"` {
					t.Errorf("guide headers = %v", r.Header)
				}
				if requests.Add(1) == 1 {
					fmt.Fprint(w, xmlGuide)
					return
				}
				if tc.contentRange != "" {
					w.Header().Set("Content-Range", tc.contentRange)
				}
				w.WriteHeader(tc.status)
				if tc.status != http.StatusNotModified {
					w.(http.Flusher).Flush()
					fmt.Fprint(w, prefix)
				}
			}))
			defer server.Close()
			mgr := NewManager("", time.Hour)
			spec := SourceSpec{URL: server.URL, Kind: formatXMLTV, Headers: map[string]string{"Range": "bytes=0-99", "If-None-Match": `"old"`}}
			original, _, err := mgr.loadGuide(t.Context(), server.Client(), spec)
			if err != nil {
				t.Fatal(err)
			}
			spec.ForceRefresh = true
			refreshed, _, err := mgr.loadGuide(t.Context(), server.Client(), spec)
			if tc.recoverable {
				if err != nil || len(refreshed.guide.ProgramsByChannel["station-5"]) != 1 {
					t.Fatalf("complete response recovery = %v, %v", refreshed, err)
				}
				return
			}
			if err == nil {
				t.Fatal("refresh accepted incomplete or absent guide")
			}
			spec.ForceRefresh = false
			got, cached, err := mgr.loadGuide(t.Context(), server.Client(), spec)
			if err != nil || !cached || got != original || len(got.guide.ProgramsByChannel["undeclared"]) != 1 {
				t.Fatalf("cached guide changed: cached=%v, err=%v", cached, err)
			}
		})
	}
}

func TestDIYPLookupExpiredAliasFallback(t *testing.T) {
	for _, tc := range []struct{ name, start, stop, want string }{
		{"later alias upcoming after shift", "10:00", "11:00", "news"},
		{"all aliases expired", "07:00", "08:00", "stale"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("date") != "2026-01-02" {
					fmt.Fprint(w, `{"epg_data":[]}`)
					return
				}
				alias := r.URL.Query().Get("ch")
				start, stop := "08:00", "09:00"
				if alias == "news" {
					start, stop = tc.start, tc.stop
				}
				fmt.Fprintf(w, `{"date":%q,"epg_data":[{"start":%q,"end":%q,"title":%q}]}`, r.URL.Query().Get("date"), start, stop, alias)
			}))
			defer server.Close()
			ch := model.Channel{model.KeyName: "news", model.KeyTvgName: "stale", model.KeyTvgShift: "+2"}
			now := time.Date(2026, 1, 2, 11, 30, 0, 0, time.UTC)
			result := NewManager("", time.Hour).Lookup(t.Context(), server.Client(), ch, []SourceSpec{{URL: server.URL, Kind: formatDIYP}}, now)
			if !result.UsedDIYP || result.MatchValue != tc.want || len(result.Programs) != 1 || result.Programs[0].Title != tc.want || result.Current != nil {
				t.Fatalf("unexpected alias result: %+v", result)
			}
			if tc.want == "news" && (result.Next == nil || result.Next.Title != "news") || tc.want == "stale" && result.Next != nil {
				t.Fatalf("unexpected next: %+v", result.Next)
			}
		})
	}
}
