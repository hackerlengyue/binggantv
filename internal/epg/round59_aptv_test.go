package epg

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"kankan/internal/model"
)

func TestRound59APTVEPGDefaults(t *testing.T) {
	if maxDiskCacheBytes != 200<<20 {
		t.Fatalf("maxDiskCacheBytes = %d, want 200 MiB", maxDiskCacheBytes)
	}
	if maxDiskCacheAge != 30*24*time.Hour {
		t.Fatalf("maxDiskCacheAge = %v, want 30 days", maxDiskCacheAge)
	}
	m := NewManager("", time.Hour)
	if m.maxDiskBytes != maxDiskCacheBytes || m.maxDiskAge != maxDiskCacheAge {
		t.Fatalf("NewManager budgets = %d/%v, want %d/%v", m.maxDiskBytes, m.maxDiskAge, maxDiskCacheBytes, maxDiskCacheAge)
	}
	if MaxEPGBackfillDays != 7 {
		t.Fatalf("MaxEPGBackfillDays = %d, want 7", MaxEPGBackfillDays)
	}
}

func TestRound59ApplyTVGShift(t *testing.T) {
	base := time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)
	stop := base.Add(2 * time.Hour)
	input := []Programme{{StartRaw: "raw-start", StopRaw: "raw-stop", Start: base, Stop: stop, Title: "A"}}
	for _, tc := range []struct {
		shift     string
		wantStart time.Time
		wantStop  time.Time
		same      bool
	}{
		{"+1", base.Add(time.Hour), stop.Add(time.Hour), false},
		{"-2", base.Add(-2 * time.Hour), stop.Add(-2 * time.Hour), false},
		{"+0.5", base.Add(30 * time.Minute), stop.Add(30 * time.Minute), false},
		{"1:30", base.Add(90 * time.Minute), stop.Add(90 * time.Minute), false},
		{"+0", base, stop, true},
		{"", base, stop, true},
		{"abc", base, stop, true},
	} {
		got := ApplyTVGShift(input, tc.shift)
		if !got[0].Start.Equal(tc.wantStart) || !got[0].Stop.Equal(tc.wantStop) {
			t.Fatalf("shift %q = %v..%v, want %v..%v", tc.shift, got[0].Start, got[0].Stop, tc.wantStart, tc.wantStop)
		}
		if got[0].StartRaw != "raw-start" || got[0].StopRaw != "raw-stop" {
			t.Fatalf("shift %q rewrote raw timing fields: %+v", tc.shift, got[0])
		}
		// The input slice must never be mutated in place.
		if !input[0].Start.Equal(base) || !input[0].Stop.Equal(stop) {
			t.Fatalf("shift %q mutated the source slice: %+v", tc.shift, input[0])
		}
		if tc.same && &got[0] != &input[0] {
			t.Fatalf("shift %q copied a no-op slice", tc.shift)
		}
	}

	open := []Programme{{Start: base}}
	if shifted := ApplyTVGShift(open, "+1"); !shifted[0].Stop.IsZero() {
		t.Fatalf("open-ended stop became %v", shifted[0].Stop)
	}
}

func TestRound59LookupAppliesTVGShiftWithoutMutatingCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"channel_name":"CCTV-1","date":%q,"epg_data":[{"start":"08:00","end":"10:00","title":"Morning"}]}`,
			r.URL.Query().Get("date"))
	}))
	defer srv.Close()

	mgr := NewManager("", time.Hour)
	sources := []SourceSpec{{URL: srv.URL + "/epg", Kind: "diyp"}}
	now := time.Date(2026, 1, 2, 10, 30, 0, 0, time.Local)

	shifted := mgr.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "CCTV-1", model.KeyTvgShift: "+2"}, sources, now)
	if len(shifted.Programs) != 1 || shifted.Programs[0].Start.Hour() != 10 {
		t.Fatalf("shifted program = %+v, want a 10:00 start", shifted.Programs)
	}
	if shifted.Current == nil || shifted.Current.Title != "Morning" {
		t.Fatalf("current after shift = %+v, want the shifted programme", shifted.Current)
	}

	// The second lookup reuses the same cached DIYP schedule but must see the
	// unshifted times: ApplyTVGShift works on a copy.
	plain := mgr.Lookup(t.Context(), srv.Client(), model.Channel{model.KeyName: "CCTV-1"}, sources, now)
	if len(plain.Programs) != 1 || plain.Programs[0].Start.Hour() != 8 {
		t.Fatalf("plain program = %+v, want the cached 08:00 start", plain.Programs)
	}
	if plain.Current != nil {
		t.Fatalf("plain current = %+v, want none at 10:30", plain.Current)
	}
}

func TestRound59LookupForDateDIYPBackfill(t *testing.T) {
	var mu sync.Mutex
	var dates []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("date")
		mu.Lock()
		dates = append(dates, date)
		mu.Unlock()
		fmt.Fprintf(w, `{"channel_name":"CCTV-1","date":%q,"epg_data":[{"start":"08:00","end":"09:00","title":"Morning"}]}`, date)
	}))
	defer srv.Close()

	mgr := NewManager("", time.Hour)
	ch := model.Channel{model.KeyName: "CCTV-1"}
	sources := []SourceSpec{{URL: srv.URL + "/epg", Kind: "diyp"}}
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)

	requested := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), dates...)
	}

	day := now.AddDate(0, 0, -2)
	res := mgr.LookupForDate(t.Context(), srv.Client(), ch, sources, now, day)
	if len(res.Programs) != 1 || !res.Programs[0].Start.Equal(time.Date(2026, 1, 8, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("Jan 8 lookup = %+v", res.Programs)
	}
	if res.Attempts[0].Success != true || res.Attempts[0].ProgramCount != 1 {
		t.Fatalf("Jan 8 attempt = %+v", res.Attempts[0])
	}
	if got := requested(); len(got) != 1 || got[0] != "2026-01-08" {
		t.Fatalf("DIYP dates = %v, want [2026-01-08]", got)
	}

	// Same (URL, channel, date) is answered from the DIYP cache.
	mgr.LookupForDate(t.Context(), srv.Client(), ch, sources, now, day)
	if got := requested(); len(got) != 1 {
		t.Fatalf("cached day refetched: %v", got)
	}

	// A different past day uses its own cache entry.
	older := now.AddDate(0, 0, -3)
	res = mgr.LookupForDate(t.Context(), srv.Client(), ch, sources, now, older)
	if len(res.Programs) != 1 || !res.Programs[0].Start.Equal(time.Date(2026, 1, 7, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("Jan 7 lookup = %+v", res.Programs)
	}
	if got := requested(); len(got) != 2 || got[1] != "2026-01-07" {
		t.Fatalf("DIYP dates = %v, want a Jan 7 entry", got)
	}

	// Out-of-window days are rejected before any network access.
	for _, bad := range []time.Time{now.AddDate(0, 0, -(MaxEPGBackfillDays + 1)), now.AddDate(0, 0, 1)} {
		out := mgr.LookupForDate(t.Context(), srv.Client(), ch, sources, now, bad)
		if len(out.Attempts) != 1 || out.Attempts[0].Attempted || out.Attempts[0].Error == "" || len(out.Programs) != 0 {
			t.Fatalf("out-of-window lookup %v = %+v", bad, out)
		}
	}
	if got := requested(); len(got) != 2 {
		t.Fatalf("out-of-window lookups hit the network: %v", got)
	}

	// ClearCache also drops the in-memory DIYP schedules.
	if err := mgr.ClearCache(); err != nil {
		t.Fatal(err)
	}
	mgr.LookupForDate(t.Context(), srv.Client(), ch, sources, now, day)
	if got := requested(); len(got) != 3 {
		t.Fatalf("ClearCache did not drop DIYP schedules: %v", got)
	}
}

func TestRound59LookupForDateFiltersXMLTV(t *testing.T) {
	const guide = `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="c1"><display-name>CCTV-1</display-name></channel>
  <programme start="20260107080000 +0000" stop="20260107090000 +0000" channel="c1"><title>Jan7</title></programme>
  <programme start="20260108080000 +0000" stop="20260108090000 +0000" channel="c1"><title>Jan8</title></programme>
</tv>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(guide))
	}))
	defer srv.Close()

	mgr := NewManager("", time.Hour)
	ch := model.Channel{model.KeyName: "CCTV-1"}
	sources := []SourceSpec{{URL: srv.URL + "/guide.xml"}}
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)

	res := mgr.LookupForDate(t.Context(), srv.Client(), ch, sources, now, time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC))
	if len(res.Programs) != 1 || res.Programs[0].Title != "Jan8" {
		t.Fatalf("Jan 8 XMLTV lookup = %+v", res.Programs)
	}

	// The cached guide is filtered per requested day, so an earlier view still
	// returns that day's programme without mutating the shared guide.
	res = mgr.LookupForDate(t.Context(), srv.Client(), ch, sources, now, time.Date(2026, 1, 7, 0, 0, 0, 0, time.UTC))
	if len(res.Programs) != 1 || res.Programs[0].Title != "Jan7" {
		t.Fatalf("Jan 7 XMLTV lookup = %+v", res.Programs)
	}

	// A day with no programmes is a failed attempt, not an empty success.
	res = mgr.LookupForDate(t.Context(), srv.Client(), ch, sources, now, time.Date(2026, 1, 9, 0, 0, 0, 0, time.UTC))
	if res.Attempts[0].Success || res.Attempts[0].Error == "" || len(res.Programs) != 0 {
		t.Fatalf("empty-day attempt = %+v", res.Attempts[0])
	}
}

func TestRound59LookupForDateRejectsBeforeNetworkInCanceledContext(t *testing.T) {
	// A canceled context must not produce attempts or hit the DIYP cache.
	mgr := NewManager("", time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	res := mgr.LookupForDate(ctx, nil, model.Channel{model.KeyName: "CCTV-1"},
		[]SourceSpec{{URL: "http://127.0.0.1:1/epg", Kind: "diyp"}}, now, now)
	if len(res.Programs) != 0 {
		t.Fatalf("canceled lookup returned programmes: %+v", res.Programs)
	}
}
