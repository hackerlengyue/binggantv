package epg

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"kankan/internal/model"
)

// Round55 EPG edge tests: open-ended programmes, Xtream decoding and endpoint
// assembly, and missing stream-ID fallthrough in Manager.Lookup.

func TestRound55FindNowNextOpenEndedProgramme(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	// A single programme without a stop covers everything after its start.
	open := []Programme{{StartRaw: "20261128120000", Start: t0, StopRaw: "", ChannelID: "c", Title: "Open"}}
	current, next := FindNowNext(open, t0.Add(30*time.Minute))
	if current == nil || current.Title != "Open" {
		t.Fatalf("open-ended programme not current: %+v", current)
	}
	if next != nil {
		t.Fatalf("open-ended programme has next: %+v", next)
	}

	// The same programme before its start is only upcoming.
	current, next = FindNowNext(open, t0.Add(-time.Minute))
	if current != nil || next == nil || next.Title != "Open" {
		t.Fatalf("before start: current=%v next=%v", current, next)
	}

	// A later-starting programme supersedes an open-ended one.
	programs := []Programme{
		{Start: t0, ChannelID: "c", Title: "Open"},
		{Start: t0.Add(time.Hour), Stop: t0.Add(2 * time.Hour), ChannelID: "c", Title: "Next"},
	}
	current, _ = FindNowNext(programs, t0.Add(90*time.Minute))
	if current == nil || current.Title != "Next" {
		t.Fatalf("later programme did not supersede open cue: %+v", current)
	}
	// Before the later programme starts, the open one is still current.
	current, _ = FindNowNext(programs, t0.Add(30*time.Minute))
	if current == nil || current.Title != "Open" {
		t.Fatalf("open programme superseded too early: %+v", current)
	}
}

func TestRound55FindNowNextGapAfterOpenProgramme(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	programs := []Programme{
		{Start: t0, ChannelID: "c", Title: "Open"},
		{Start: t0.Add(30 * time.Minute), Stop: t0.Add(31 * time.Minute), ChannelID: "c", Title: "Brief"},
	}
	// After the brief programme ends nothing is active, even though the open
	// one started earlier.
	current, _ := FindNowNext(programs, t0.Add(45*time.Minute))
	if current != nil {
		t.Fatalf("expected a gap with no current programme, got %+v", current)
	}
}

func TestRound55ParseXtreamEPGDecoding(t *testing.T) {
	// base64 with an embedded newline plus a plain-text title must both decode
	// to readable text; inverted timings are dropped.
	titleB64 := base64.StdEncoding.EncodeToString([]byte("不会看戏"))
	wrapped := titleB64[:8] + "\n" + titleB64[8:]
	descB64 := base64.StdEncoding.EncodeToString([]byte("回放"))
	body := fmt.Sprintf(`{"epg_listings":[
		{"start":"2026-11-28 20:30:00","end":"2026-11-28 21:00:00",
		 "start_timestamp":1790000000,"stop_timestamp":1790001800,
		 "channel_id":"7","title":%q,"description":%q},
		{"start_timestamp":"1790100000","stop_timestamp":"1790101200",
		 "channel_id":"7","title":"Match of the Day","description":"plain"},
		{"start_timestamp":1790000000,"stop_timestamp":1789999999,
		 "channel_id":"7","title":"Invalid","description":""}
	]}`, wrapped, descB64)
	programs, err := ParseXtreamEPG([]byte(body))
	if err != nil {
		t.Fatalf("ParseXtreamEPG: %v", err)
	}
	if len(programs) != 2 {
		t.Fatalf("programmes = %+v", programs)
	}
	if programs[0].Title != "不会看戏" || programs[0].Desc != "回放" {
		t.Fatalf("base64 fields not decoded: %+v", programs[0])
	}
	if programs[1].Title != "Match of the Day" {
		t.Fatalf("plain text mangled: %+v", programs[1])
	}
	if !programs[0].Start.Equal(time.Unix(1790000000, 0)) || programs[0].Stop.Sub(programs[0].Start) != 30*time.Minute {
		t.Fatalf("unexpected timing: %+v", programs[0])
	}
	if !programs[1].Start.Equal(time.Unix(1790100000, 0)) {
		t.Fatalf("string timestamps ignored: %+v", programs[1])
	}
	if !programs[0].Start.Before(programs[1].Start) {
		t.Fatalf("programmes not sorted: %+v", programs)
	}
}

func TestRound55FetchXtreamEPGEndpointAssembly(t *testing.T) {
	var mu sync.Mutex
	seen := make(map[string]url.Values)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/player_api.php") {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		mu.Lock()
		seen[r.URL.Path] = r.URL.Query()
		mu.Unlock()
		fmt.Fprint(w, `{"epg_listings":[{"start_timestamp":"1790000000","stop_timestamp":"1790001800","channel_id":"","title":"","description":""}]}`)
	}))
	defer srv.Close()

	programs, err := FetchXtreamEPG(context.Background(), srv.Client(), srv.URL+"/portal", "user", "pass", "42", nil)
	if err != nil || len(programs) != 1 {
		t.Fatalf("FetchXtreamEPG: %+v %v", programs, err)
	}
	if programs[0].ChannelID != "42" {
		t.Fatalf("missing channel_id not replaced by stream ID: %+v", programs[0])
	}
	mu.Lock()
	query := seen["/portal/player_api.php"]
	mu.Unlock()
	if query.Get("username") != "user" || query.Get("password") != "pass" ||
		query.Get("action") != "get_simple_data_table" || query.Get("stream_id") != "42" {
		t.Fatalf("unexpected query: %v", query)
	}

	// A bare host and a URL that already ends in player_api.php both work.
	for _, base := range []string{srv.URL, srv.URL + "/player_api.php"} {
		if _, err := FetchXtreamEPG(context.Background(), srv.Client(), base, "user", "pass", "42", nil); err != nil {
			t.Fatalf("FetchXtreamEPG(%q): %v", base, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("expected the portal and canonical paths, saw %v", seen)
	}
}

func TestRound55LookupXtreamMissingStreamIDFallsThrough(t *testing.T) {
	guide := `<tv><channel id="c1"><display-name>C1</display-name></channel>
<programme start="20261128120000 +0000" stop="20261128130000 +0000" channel="c1"><title>Show</title></programme></tv>`
	xmltv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, guide)
	}))
	defer xmltv.Close()

	mgr := NewManager("", 0)
	now := time.Date(2026, 11, 28, 12, 30, 0, 0, time.UTC)
	sources := []SourceSpec{
		{URL: "http://missing-stream.example/guide", Kind: formatXtream, FromConfig: true},
		{URL: xmltv.URL + "/guide.xml", FromConfig: true},
	}
	res := mgr.Lookup(context.Background(), xmltv.Client(), model.Channel{
		model.KeyName: "C1", model.KeyTvgID: "c1",
	}, sources, now)
	if res.Current == nil || res.Current.Title != "Show" {
		t.Fatalf("expected Show after stream-ID failure: %+v", res)
	}
	if !res.Attempts[0].Attempted || res.Attempts[0].Success ||
		!strings.Contains(res.Attempts[0].Error, "missing Xtream stream ID") {
		t.Fatalf("first attempt diagnostics = %+v", res.Attempts[0])
	}
	if !res.Attempts[1].Success || res.Attempts[1].ProgramCount != 1 || res.Attempts[1].MatchField != model.KeyTvgID {
		t.Fatalf("second attempt diagnostics = %+v", res.Attempts[1])
	}
}

func TestRound55ParseXMLTVTimeNamedZones(t *testing.T) {
	cases := []struct {
		in     string
		wantOK bool
		wantH  int
		wantZ  int
	}{
		{"20261128120000 UTC", true, 12, 0},
		{"20261128120000 GMT", true, 12, 0},
		{"20261128120000 EST", true, 12, -5 * 3600},
		{"20261128120000 JST", true, 12, 9 * 3600},
		// Unknown abbreviations must not silently parse as UTC.
		{"20261128120000 UNKNOWNZONE", false, 0, 0},
		{"20261128120000 +0800", true, 12, 8 * 3600},
		{"20261128120000 +08:00", true, 12, 8 * 3600},
		{"20261128120000 +1400", true, 12, 14 * 3600},
		{"20261128120000 -1200", true, 12, -12 * 3600},
		// Hours >= 24 and minutes >= 60 are malformed, not silent day shifts.
		{"20261128120000 +2400", false, 0, 0},
		{"20261128120000 +24:00", false, 0, 0},
		{"20261128120000 +0060", false, 0, 0},
		{"20261128120000 +08:60", false, 0, 0},
		{"20261128120000 +9999", false, 0, 0},
	}
	for _, tc := range cases {
		got, ok := parseXMLTVTime(tc.in)
		if ok != tc.wantOK {
			t.Fatalf("parseXMLTVTime(%q) ok=%t, want %t", tc.in, ok, tc.wantOK)
		}
		if !ok {
			continue
		}
		_, off := got.Zone()
		if got.Hour() != tc.wantH || off != tc.wantZ {
			t.Fatalf("parseXMLTVTime(%q) = %v (hour=%d off=%d), want hour=%d off=%d", tc.in, got, got.Hour(), off, tc.wantH, tc.wantZ)
		}
	}
}

func TestRound55ParseXMLTVTimeMalformedOffsetsDropProgrammes(t *testing.T) {
	// Programmes carrying malformed offsets are dropped instead of shifting a
	// day in the guide.
	guide := `<tv><channel id="c1"><display-name>C1</display-name></channel>
<programme start="20261128120000 +2400" stop="20261128130000 +2400" channel="c1"><title>Bad</title></programme>
<programme start="20261128120000 UNKNOWNZONE" stop="20261128130000 UNKNOWNZONE" channel="c1"><title>Unknown</title></programme>
<programme start="20261128120000 +0800" stop="20261128130000 +0800" channel="c1"><title>Good</title></programme></tv>`
	g, err := ParseXMLTV(strings.NewReader(guide))
	if err != nil {
		t.Fatalf("ParseXMLTV: %v", err)
	}
	programs := g.ProgramsByChannel["c1"]
	if len(programs) != 1 || programs[0].Title != "Good" {
		t.Fatalf("malformed offsets were kept: %+v", programs)
	}
}

func TestRound55EffectiveStop(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	programs := []Programme{
		{Title: "Open", Start: t0},
		{Title: "Later", Start: t0.Add(2 * time.Hour), Stop: t0.Add(3 * time.Hour)},
		{Title: "Sooner", Start: t0.Add(time.Hour)},
		{Title: "Earlier", Start: t0.Add(-time.Hour), Stop: t0.Add(-30 * time.Minute)},
		{Title: "Timed", Start: t0.Add(4 * time.Hour), Stop: t0.Add(5 * time.Hour)},
	}
	if got := EffectiveStop(programs, 0); !got.Equal(t0.Add(time.Hour)) {
		t.Fatalf("open-ended effective stop = %v, want the earliest later start", got)
	}
	if got := EffectiveStop(programs, 1); !got.Equal(t0.Add(3 * time.Hour)) {
		t.Fatalf("explicit stop not preferred: %v", got)
	}
	if got := EffectiveStop(programs, 2); !got.Equal(t0.Add(2 * time.Hour)) {
		t.Fatalf("open-ended with one later start = %v", got)
	}
	if got := EffectiveStop(programs, 3); !got.Equal(t0.Add(-30 * time.Minute)) {
		t.Fatalf("earlier explicit stop = %v", got)
	}
	if got := EffectiveStop(programs, 4); !got.Equal(t0.Add(5 * time.Hour)) {
		t.Fatalf("timed effective stop = %v", got)
	}
	// No later programme, so the programme has no known end.
	if got := EffectiveStop([]Programme{{Title: "Tail", Start: t0}}, 0); !got.IsZero() {
		t.Fatalf("tail open-ended effective stop = %v, want zero", got)
	}
	// Out-of-range indexes are inert.
	for _, idx := range []int{-1, len(programs)} {
		if got := EffectiveStop(programs, idx); !got.IsZero() {
			t.Fatalf("EffectiveStop(%d) = %v, want zero", idx, got)
		}
	}
}

func TestRound55FindNowNextOpenEndedGuideScalesLinearly(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	const count = 50000
	programs := make([]Programme, count)
	for i := range programs {
		programs[i] = Programme{Start: t0.Add(time.Duration(i) * time.Minute), ChannelID: "c", Title: "Open"}
	}
	programs[0] = Programme{Start: t0.Add(-time.Hour), ChannelID: "c", Title: "Old"}

	now := t0.Add(30 * time.Minute)
	startedAt := time.Now()
	current, next := FindNowNext(programs, now)
	elapsed := time.Since(startedAt)

	// A quadratic scan over 50k open-ended programmes takes seconds; the
	// linear pass is microseconds even under the race detector.
	if elapsed > 2*time.Second {
		t.Fatalf("FindNowNext took %v for %d open-ended programmes", elapsed, count)
	}
	if current != &programs[30] {
		t.Fatalf("current = %+v, want the latest started open programme", current)
	}
	if next != &programs[31] {
		t.Fatalf("next = %+v, want the earliest upcoming programme", next)
	}
}

func TestRound55FindNowNextPreYearOneOpenEnded(t *testing.T) {
	// A valid timestamp before Go's zero time (0001-01-01 00:00:00 UTC) must
	// still be picked as the latest started open-ended programme.
	start := time.Date(0, 12, 31, 23, 0, 0, 0, time.UTC)
	now := time.Date(0, 12, 31, 23, 30, 0, 0, time.UTC)
	programs := []Programme{
		{ChannelID: "c1", Title: "AncientLive", Start: start},
	}
	current, next := FindNowNext(programs, now)
	if current == nil || current.Title != "AncientLive" {
		t.Fatalf("current = %+v, want AncientLive", current)
	}
	if next != nil {
		t.Fatalf("next = %+v, want nil", next)
	}
}
