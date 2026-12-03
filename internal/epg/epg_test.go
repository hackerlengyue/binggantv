package epg

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/model"

	"github.com/MoeForge/moego/base64"
)

func TestXMLTVFirstNonemptyProgrammeText(t *testing.T) {
	const feed = `<tv><programme channel="one" start="20261129010000 +0000">
		<title>  </title><title> First <![CDATA[& best]]> </title><title>Later</title>
		<desc/><desc> First description </desc><desc>Later</desc>
	</programme></tv>`
	for _, parse := range []func(io.Reader) (*Guide, error){ParseXMLTV, HybridScanner{}.Parse} {
		guide, err := parse(strings.NewReader(feed))
		if err != nil {
			t.Fatal(err)
		}
		programs := guide.ProgramsByChannel["one"]
		if len(programs) != 1 || programs[0].Title != "First & best" || programs[0].Desc != "First description" {
			t.Fatalf("unexpected programmes: %+v", programs)
		}
	}
}

const xmlGuide = `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="station-5">
    <display-name lang="en">CCTV5+</display-name>
    <display-name lang="zh">央视体育 &amp; 赛事</display-name>
  </channel>
  <programme start="20260101130000 +0800" stop="202601011400 +0800" channel="station-5">
    <title>Later</title>
  </programme>
  <programme start="202601011200 +0800" stop="20260101050000Z" channel="station-5">
    <title lang="zh">News &amp; Sports</title><desc><![CDATA[Results < scores & stats]]></desc>
  </programme>
  <programme start="20260101060000" stop="20260101070000Z" channel="undeclared"><title>Other</title></programme>
</tv>`

func gzipGuide(t *testing.T, body string) []byte {
	t.Helper()
	var compressed bytes.Buffer
	w := gzip.NewWriter(&compressed)
	if _, err := io.WriteString(w, body); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return compressed.Bytes()
}

func TestParseXMLTV(t *testing.T) {
	for _, test := range []struct {
		name string
		data []byte
	}{
		{"plain", []byte(xmlGuide)},
		{"gzip", gzipGuide(t, xmlGuide)},
	} {
		t.Run(test.name, func(t *testing.T) {
			guide, err := ParseXMLTV(bytes.NewReader(test.data))
			if err != nil {
				t.Fatal(err)
			}
			wantChannels := []Channel{{ID: "station-5", Names: []string{"CCTV5+", "央视体育 & 赛事"}}}
			if guide.Format != "xmltv" || !reflect.DeepEqual(guide.Channels, wantChannels) || guide.LoadedAt.IsZero() {
				t.Fatalf("unexpected guide metadata: %+v", guide)
			}
			programs := guide.ProgramsByChannel["station-5"]
			if len(programs) != 2 || programs[0].Title != "News & Sports" || programs[1].Title != "Later" {
				t.Fatalf("unsorted or missing programmes: %+v", programs)
			}
			first := programs[0]
			if first.Desc != "Results < scores & stats" || first.ChannelName != "CCTV5+" ||
				first.StartRaw != "202601011200 +0800" || first.StopRaw != "20260101050000Z" ||
				!first.Start.Equal(time.Date(2026, 1, 1, 4, 0, 0, 0, time.UTC)) || first.Stop.Sub(first.Start) != time.Hour {
				t.Fatalf("unexpected programme: %+v", first)
			}
			if p := guide.ProgramsByChannel["undeclared"][0]; p.Start.Location() != time.UTC || p.Start.Hour() != 6 {
				t.Fatalf("unexpected timestamp without zone: %+v", p)
			}
		})
	}
	corrupt := gzipGuide(t, xmlGuide)
	corrupt[len(corrupt)-8] ^= 1
	if _, err := ParseXMLTV(bytes.NewReader(corrupt)); !errors.Is(err, gzip.ErrChecksum) {
		t.Fatalf("corrupt gzip error = %v", err)
	}
}

func TestParseXMLTVHybridFallback(t *testing.T) {
	data := `<?xml version="1.0" encoding="wrong-encoding"?>
<tv>
<!-- <programme channel="bogus" start="20260101120000" /> -->
<channel id='one'><display-name>One & Two<display-name>第二台
<programme stop='20260101140000' channel=one start='20260101130000'>
  <title>Later
<programme channel='one' start='20260101120000' stop='20260101130000'>
  <title>Morning &amp; Sports</title><desc><![CDATA[A & < B]]></desc>`
	guide, err := ParseXMLTV(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if want := []Channel{{ID: "one", Names: []string{"One & Two", "第二台"}}}; !reflect.DeepEqual(guide.Channels, want) {
		t.Fatalf("channels = %+v, want %+v", guide.Channels, want)
	}
	programs := guide.ProgramsByChannel["one"]
	if len(programs) != 2 || programs[0].Title != "Morning & Sports" || programs[0].Desc != "A & < B" ||
		programs[1].Title != "Later" || len(guide.ProgramsByChannel) != 1 {
		t.Fatalf("recovered programmes = %+v", guide.ProgramsByChannel)
	}

	// This document is valid XML but differs in case from the standard tags.
	upper := `<tv><PROGRAMME CHANNEL="one" START="20260101120000" STOP="20260101130000"><TITLE>Upper</TITLE></PROGRAMME></tv>`
	guide, err = ParseXMLTV(strings.NewReader(upper))
	if err != nil || len(guide.ProgramsByChannel["one"]) != 1 || guide.ProgramsByChannel["one"][0].Title != "Upper" {
		t.Fatalf("empty strict-path fallback = %+v, %v", guide, err)
	}
	if _, err := ParseXMLTV(strings.NewReader("<html>invalid feed</html>")); err == nil {
		t.Fatal("unrelated XML accepted as XMLTV")
	}
}

func TestHybridScannerConfiguredTags(t *testing.T) {
	scanner := HybridScanner{
		ChannelOpenTag: "<station", ChannelCloseTag: "</station-end>",
		ProgrammeOpenTag: "show", ProgrammeCloseTag: "show-end",
		TitleOpenTag: "label", TitleCloseTag: "label-end",
		DisplayNameOpenTag: "alias", DisplayNameCloseTag: "alias-end",
		IDAttr: "key", StartAttr: "from", StopAttr: "until", ChannelAttr: "station",
	}
	body := `<station key="one"><alias>Alias</alias-end>ignored</station-end>
<show from="20260101120000" until="20260101130000" station="one"><label>Title</label-end>ignored</show-end>`
	guide, err := scanner.Parse(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if p := guide.ProgramsByChannel["one"]; len(p) != 1 || p[0].Title != "Title" || p[0].ChannelName != "Alias" {
		t.Fatalf("configured scanner = %+v", guide)
	}
}

func TestParseAndFetchDIYP(t *testing.T) {
	const body = `{"channel_name":"CCTV 5+","date":"2026-01-01","epg_data":[
		{"start":"23:45","end":"00:15","title":"Overnight","desc":"Midnight news"},
		{"start":"08:00","end":"09:30","title":"Morning"},
		{"start":"23:50","end":"24:00","date":"2026-01-02","title":42},
		{"start":"bad","end":"12:00","title":"Invalid"}]}`
	programs, err := ParseDIYP([]byte(body), "2000-01-01")
	if err != nil {
		t.Fatal(err)
	}
	if len(programs) != 3 || programs[0].Title != "Morning" || programs[2].Title != "42" {
		t.Fatalf("programmes = %+v", programs)
	}
	overnight := programs[1]
	if overnight.ChannelName != "CCTV 5+" || overnight.Desc != "Midnight news" || overnight.Start.Location() != time.Local ||
		overnight.Start.Format(time.DateTime) != "2026-01-01 23:45:00" || overnight.Stop.Format(time.DateTime) != "2026-01-02 00:15:00" ||
		programs[2].Stop.Format(time.DateTime) != "2026-01-03 00:00:00" {
		t.Fatalf("DIYP rollover = %+v, %+v", overnight, programs[2])
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("ch") != "体育 + & More" || q.Get("date") != "2026-01-02" || q.Get("key") != "/secret" || r.Header.Get("X-Guide") != "diyp" {
			t.Errorf("unexpected DIYP request: %s, headers %v", r.URL, r.Header)
		}
		fmt.Fprint(w, `{"epg_data":[{"start":"08:00","end":"09:30","title":"Morning"}]}`)
	}))
	defer server.Close()
	zone := time.FixedZone("guide", 8*3600)
	date := time.Date(2026, 1, 2, 0, 30, 0, 0, zone)
	programs, err = FetchDIYP(t.Context(), server.Client(), server.URL+"?key=%2Fsecret", "体育 + & More", date, map[string]string{"X-Guide": "diyp"})
	if err != nil || len(programs) != 1 || programs[0].Start.Location() != zone || programs[0].Start.Day() != 2 ||
		programs[0].ChannelName != "体育 + & More" {
		t.Fatalf("FetchDIYP = %+v, %v", programs, err)
	}
}

func TestDIYPCacheUsesRequestedTimeZone(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, `{"epg_data":[{"start":"08:00","end":"09:00","title":"Morning"}]}`)
	}))
	defer server.Close()
	mgr := NewManager("", time.Hour)
	specs := []SourceSpec{{URL: server.URL, Kind: formatDIYP}}
	ch := model.Channel{model.KeyName: "News"}
	east := time.FixedZone("Guide", 8*3600)
	west := time.FixedZone("Guide", -5*3600)
	for _, zone := range []*time.Location{east, west, east, west} {
		now := time.Date(2026, 1, 2, 8, 30, 0, 0, zone)
		result := mgr.Lookup(t.Context(), server.Client(), ch, specs, now)
		if result.Current == nil || !result.Current.Start.Equal(now.Add(-30*time.Minute)) {
			_, offset := now.Zone()
			t.Fatalf("offset %d: current = %+v, programmes = %+v", offset, result.Current, result.Programs)
		}
	}
	if got := requests.Load(); got != 4 {
		t.Fatalf("made %d requests, want today and yesterday per zone", got)
	}
}

func TestDIYPLookupFindsOvernightProgrammeAcrossSkippedCivilDay(t *testing.T) {
	zone, err := time.LoadLocation("Pacific/Apia")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("date") {
		case "2011-12-29":
			fmt.Fprint(w, `{"epg_data":[{"start":"23:00","end":"01:00","title":"Overnight"}]}`)
		case "2011-12-31":
			fmt.Fprint(w, `{"epg_data":[{"start":"01:00","end":"02:00","title":"Morning"}]}`)
		default:
			http.Error(w, "unexpected guide date", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	mgr := NewManager("", time.Hour)
	specs := []SourceSpec{{URL: server.URL, Kind: formatDIYP}}
	now := time.Date(2011, 12, 31, 0, 30, 0, 0, zone)
	got := mgr.Lookup(t.Context(), server.Client(), model.Channel{model.KeyName: "News"}, specs, now)
	if got.Current == nil || got.Current.Title != "Overnight" || got.Next == nil || got.Next.Title != "Morning" {
		t.Fatalf("expected Overnight followed by Morning, got %+v", got)
	}
}

func TestDIYPLookupKeepsOvernightProgrammeAfterItAired(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("date") {
		case "2026-01-01":
			fmt.Fprint(w, `{"epg_data":[{"start":"15:00","end":"16:00","title":"Yesterday"},{"start":"23:00","end":"01:00","title":"Overnight"}]}`)
		case "2026-01-02":
			fmt.Fprint(w, `{"epg_data":[{"start":"01:00","end":"12:00","title":"Morning"}]}`)
		default:
			http.Error(w, "unexpected date", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	mgr := NewManager("", time.Hour)
	specs := []SourceSpec{{URL: server.URL, Kind: formatDIYP}}
	ch := model.Channel{model.KeyName: "News"}
	now := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	got := mgr.Lookup(t.Context(), server.Client(), ch, specs, now)
	if !got.UsedDIYP || len(got.Programs) != 2 || got.Programs[0].Title != "Overnight" ||
		got.Current == nil || got.Current.Title != "Morning" {
		t.Fatalf("today's guide should retain only yesterday's overlapping programme: %+v", got)
	}
	got = mgr.LookupForDate(t.Context(), server.Client(), ch, specs, now, now.AddDate(0, 0, -1))
	if !got.UsedDIYP || len(got.Programs) != 2 || got.Programs[0].Title != "Yesterday" || got.Programs[1].Title != "Overnight" {
		t.Fatalf("backfill should include all of yesterday: %+v", got)
	}
}

func TestDIYPLookupTriesAliasWhenFirstScheduleIsStale(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		date := query.Get("date")
		title := "Current schedule"
		if query.Get("ch") == "Stale alias" {
			date, title = "2025-12-31", "Stale schedule"
		}
		fmt.Fprintf(w, `{"date":%q,"epg_data":[{"start":"08:00","end":"09:00","title":%q}]}`, date, title)
	}))
	defer server.Close()
	mgr := NewManager("", time.Hour)
	specs := []SourceSpec{{URL: server.URL, Kind: formatDIYP}}
	ch := model.Channel{model.KeyName: "News", model.KeyTvgName: "Stale alias"}
	now := time.Date(2026, 1, 2, 8, 30, 0, 0, time.UTC)
	got := mgr.LookupForDate(t.Context(), server.Client(), ch, specs, now, now)
	if len(got.Programs) != 1 || got.Programs[0].Title != "Current schedule" || got.MatchValue != "News" {
		t.Fatalf("expected valid schedule from channel name, got %+v", got)
	}
	got = mgr.Lookup(t.Context(), server.Client(), ch, specs, now)
	if got.Current == nil || got.Current.Title != "Current schedule" || got.MatchValue != "News" {
		t.Fatalf("expected current programme from channel name, got %+v", got)
	}
}

func TestDIYPFreshnessRequiresProgrammesInRequestedDay(t *testing.T) {
	mgr := NewManager("", time.Hour)
	spec := SourceSpec{URL: "https://guide.example/diyp", Kind: formatDIYP}
	ch := model.Channel{model.KeyName: "News", model.KeyTvgName: "Stale alias", model.KeyTvgShift: "+2"}
	now := time.Now().UTC()
	today := civilDayStart(now, time.UTC)
	providerDay := addCivilDays(today, -1)
	key := diypCacheKey(spec, ch.TvgName(), providerDay)
	mgr.storeDIYPSchedule(key, spec, providerDay, []Programme{{Start: providerDay, Stop: providerDay.Add(time.Hour)}}, diypLookupVersion{})
	if mgr.HasFreshCacheForChannel([]SourceSpec{spec}, ch, today, now, time.Hour) {
		t.Error("an out-of-day schedule suppressed a channel refresh")
	}
	key = diypCacheKey(spec, ch.Name(), providerDay)
	mgr.storeDIYPSchedule(key, spec, providerDay, []Programme{{Start: today.Add(-time.Hour), Stop: today}}, diypLookupVersion{})
	if !mgr.HasFreshCacheForChannel([]SourceSpec{spec}, ch, today, now, time.Hour) {
		t.Error("a shifted schedule covering the requested day was reported stale")
	}
}

func TestDIYPFreshnessShiftedTodayRespectsMaxAgeAndSpansDays(t *testing.T) {
	spec := SourceSpec{URL: "https://guide.example/diyp", Kind: formatDIYP}
	ch := model.Channel{model.KeyName: "News", model.KeyTvgShift: "+2"}
	now := time.Now().UTC()
	dayStart := civilDayStart(now, time.UTC)
	start, end := dayStart.Add(-2*time.Hour), addCivilDays(dayStart, 1).Add(-2*time.Hour)
	providerYesterday := civilDayStart(start, time.UTC)
	providerToday := civilDayStart(end.Add(-time.Nanosecond), time.UTC)
	if providerYesterday.Equal(providerToday) {
		t.Fatal("test no longer spans two provider civil days")
	}
	covering := []Programme{{Start: start, Stop: end}}
	const maxAge = time.Hour

	t.Run("stale shifted day does not suppress today refresh", func(t *testing.T) {
		mgr := NewManager("", time.Hour)
		key := diypCacheKey(spec, ch.Name(), providerYesterday)
		mgr.storeDIYPSchedule(key, spec, providerYesterday, covering, diypLookupVersion{})
		mgr.mu.Lock()
		mgr.diyp[key].fetchedAt = now.Add(-2 * time.Hour)
		mgr.mu.Unlock()
		if mgr.HasFreshCacheForChannel([]SourceSpec{spec}, ch, dayStart, now, maxAge) {
			t.Error("a shifted-yesterday entry older than maxAge suppressed the foreground refresh")
		}
		// The same entry is fresh once the foreground window covers its age,
		// proving the probe rejected only the TTL, not the shifted day itself.
		if !mgr.HasFreshCacheForChannel([]SourceSpec{spec}, ch, dayStart, now, 3*time.Hour) {
			t.Error("a shifted schedule covering the requested interval was reported stale")
		}
	})

	t.Run("fresh provider today satisfies shifted channel without yesterday", func(t *testing.T) {
		mgr := NewManager("", time.Hour)
		key := diypCacheKey(spec, ch.Name(), providerToday)
		mgr.storeDIYPSchedule(key, spec, providerToday, covering, diypLookupVersion{})
		if _, cached := mgr.diyp[diypCacheKey(spec, ch.Name(), providerYesterday)]; cached {
			t.Fatal("test setup cached yesterday's provider schedule")
		}
		if !mgr.HasFreshCacheForChannel([]SourceSpec{spec}, ch, dayStart, now, maxAge) {
			t.Error("a fresh provider-today schedule did not satisfy the shifted channel")
		}
	})
}

func TestParseAndFetchXtreamEPG(t *testing.T) {
	title := base64.StdEncoding.EncodeToString([]byte("新闻联播"))
	desc := base64.RawStdEncoding.EncodeToString([]byte("Evening news and sports"))
	body := fmt.Sprintf(`{"epg_listings":[
		{"title":"News","description":"////","start":"2026-01-02T08:00:00+08:00","end":"2026-01-02T09:00:00+08:00"},
		{"channel_id":"abc","title":%q,"description":%q,"start_timestamp":"1767225600","stop_timestamp":1767229200},
		{"title":"invalid"}]}`, title, desc)
	programs, err := ParseXtreamEPG([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(programs) != 2 || programs[0].Title != "新闻联播" || programs[0].Desc != "Evening news and sports" ||
		programs[0].ChannelID != "abc" || programs[0].Start.Unix() != 1767225600 || programs[0].Stop.Sub(programs[0].Start) != time.Hour ||
		programs[1].Title != "News" || programs[1].Desc != "////" {
		t.Fatalf("Xtream programmes = %+v", programs)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.EscapedPath() != "/test%2Fpanel/player_api.php" || q.Get("region") != "a b" || q.Get("username") != "user & name" ||
			q.Get("password") != "secret=+" || q.Get("action") != "get_simple_data_table" || q.Get("stream_id") != "55" ||
			r.Header.Get("X-Guide") != "xtream" {
			t.Errorf("unexpected Xtream request: %s, headers %v", r.URL, r.Header)
		}
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	for _, suffix := range []string{"/test%2Fpanel", "/test%2Fpanel/player_api.php/"} {
		programs, err := FetchXtreamEPG(t.Context(), server.Client(), server.URL+suffix+"?region=a+b&action=old",
			"user & name", "secret=+", "55", map[string]string{"X-Guide": "xtream"})
		if err != nil || len(programs) != 2 || programs[1].ChannelID != "55" {
			t.Fatalf("FetchXtreamEPG = %+v, %v", programs, err)
		}
	}
}

func TestNormalizeChannelName(t *testing.T) {
	for _, test := range []struct{ name, want string }{
		{"CCTV-5+ HD", "cctv5+"},
		{"ＣＣＴＶ１ 高清", "cctv1"},
		{" CCTV－５＋　[ＨＥＶＣ] 60fps ", "cctv5+"},
		{"体育【蓝光】", "体育"},
		{"A－B", "a-b"},
		{"CCTV5+FHD", "cctv5+"},
		{"  ", ""},
	} {
		if got := NormalizeChannelName(test.name); got != test.want {
			t.Errorf("NormalizeChannelName(%q) = %q, want %q", test.name, got, test.want)
		}
	}
}

func TestXMLTVMatchPriority(t *testing.T) {
	guide := &Guide{
		Channels: []Channel{
			{ID: "normalized-id", Names: []string{"CCTV-5+ HD"}},
			{ID: "exact-id", Names: []string{"CCTV5+"}},
			{ID: "by-id"}, {ID: "empty-id"},
		},
		ProgramsByChannel: map[string][]Programme{
			"normalized-id": {{Title: "Normalized"}}, "exact-id": {{Title: "Exact"}},
			"by-id": {{Title: "ID"}}, "undeclared": {{Title: "Undeclared"}},
		},
	}
	entry := indexGuide(guide)
	tests := []struct {
		ch                  model.Channel
		title, field, value string
	}{
		{model.Channel{model.KeyTvgID: " BY-ID ", model.KeyTvgName: "CCTV5+"}, "ID", "tvg-id", "BY-ID"},
		{model.Channel{model.KeyTvgID: "empty-id", model.KeyTvgName: "CCTV5+"}, "Exact", "tvg-name", "CCTV5+"},
		{model.Channel{model.KeyTvgName: "ＣＣＴＶ５＋", model.KeyName: "by-id"}, "Normalized", "tvg-name", "ＣＣＴＶ５＋"},
		{model.Channel{model.KeyTvgName: "CCTV5+ FHD", model.KeyName: "CCTV5+"}, "Exact", "name", "CCTV5+"},
		{model.Channel{model.KeyName: "Undeclared"}, "Undeclared", "name", "Undeclared"},
	}
	for _, test := range tests {
		programs, field, value := entry.match(test.ch)
		if len(programs) != 1 || programs[0].Title != test.title || field != test.field || value != test.value {
			t.Errorf("match(%v) = %+v, %q, %q", test.ch, programs, field, value)
		}
	}
}

func TestFindNowNextSortedSkipsZeroStart(t *testing.T) {
	zero := time.Time{}
	programmes := []Programme{
		{Start: zero.Add(-2 * time.Hour), Stop: zero.Add(2 * time.Hour)},
		{Start: zero.Add(-time.Hour)},
		{},
		{Start: zero.Add(time.Hour), Stop: zero.Add(2 * time.Hour)},
	}
	for _, now := range []time.Time{zero.Add(-time.Minute), zero, zero.Add(time.Hour)} {
		wantCurrent, wantNext := FindNowNext(programmes, now)
		current, next := FindNowNextSorted(programmes, now)
		if current != wantCurrent || next != wantNext {
			t.Fatalf("at %s got (%v, %v), want (%v, %v)", now, current, next, wantCurrent, wantNext)
		}
	}
}

func TestFindNowNext(t *testing.T) {
	earlier := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := earlier.Add(time.Hour)
	programs := []Programme{
		{Start: now.Add(time.Hour), Stop: now.Add(2 * time.Hour), Title: "later"},
		{Start: earlier, Stop: now, Title: "expired"},
		{Start: now, Stop: now.Add(time.Hour), Title: "starts now"},
	}
	current, next := FindNowNext(programs, now)
	if current != &programs[2] || next != &programs[0] {
		t.Fatalf("exact start: current = %v, next = %v", current, next)
	}
	current, next = FindNowNext(programs, now.Add(time.Minute))
	if current != &programs[2] || next != &programs[0] {
		t.Fatalf("inside programme: current = %v, next = %v", current, next)
	}
	current, next = FindNowNext(programs, now.Add(2*time.Hour))
	if current != nil || next != nil {
		t.Fatalf("after guide: current = %v, next = %v", current, next)
	}
}

func TestLookupSourcePriorityAndDiagnostics(t *testing.T) {
	var skipped atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/broken.xml":
			http.Error(w, "", http.StatusForbidden)
		case "/panel/player_api.php":
			if r.URL.Query().Get("stream_id") != "33" || r.URL.Query().Get("username") != "user" ||
				r.URL.Query().Get("password") != "pass" || r.Header.Get("X-Guide") != "test" {
				t.Errorf("unexpected Xtream request: %s", r.URL)
			}
			fmt.Fprint(w, `{"epg_listings":[]}`)
		case "/missing.xml":
			fmt.Fprint(w, `<tv><programme start="20260101120000" stop="20260101130000" channel="other"><title>Other</title></programme></tv>`)
		case "/guide.xml.gz":
			fmt.Fprint(w, xmlGuide)
		case "/skipped.xml":
			skipped.Store(true)
		default:
			t.Errorf("unexpected request: %s", r.URL)
		}
	}))
	defer server.Close()
	cfg := &model.Config{
		Type: model.ConfigTypeXtream, RemoteURL: server.URL + "/panel", Username: "user", Password: "pass",
		EPGURL: " " + server.URL + "/broken.xml ", Headers: map[string]string{"X-Guide": "test"},
		URLTvgs: []string{"", server.URL + "/missing.xml", server.URL + "/broken.xml"},
	}
	sources := BuildSourcePriority(cfg, server.URL+"/guide.xml.gz", "", server.URL+"/skipped.xml", server.URL+"/guide.xml.gz")
	wantPaths := []string{"/broken.xml", "/panel", "/missing.xml", "/guide.xml.gz", "/skipped.xml"}
	if len(sources) != len(wantPaths) {
		t.Fatalf("sources = %+v", sources)
	}
	for i, suffix := range wantPaths {
		if sources[i].URL != server.URL+suffix {
			t.Fatalf("source %d = %+v, want %s", i, sources[i], suffix)
		}
	}
	now := time.Date(2026, 1, 1, 4, 30, 0, 0, time.UTC)
	ch := model.Channel{model.KeyStreamID: "33", model.KeyTvgID: " STATION-5 ", model.KeyTvgName: "Wrong"}
	result := NewManager("", time.Hour).Lookup(t.Context(), server.Client(), ch, sources, now)
	if result.SourceURL != sources[3].URL || result.MatchField != "tvg-id" || result.MatchValue != "STATION-5" ||
		result.Current == nil || result.Current.Title != "News & Sports" || result.Next == nil || result.Next.Title != "Later" {
		t.Fatalf("unexpected lookup result: %+v", result)
	}
	if len(result.Attempts) != len(sources) || skipped.Load() {
		t.Fatalf("unexpected attempts: %+v", result.Attempts)
	}
	for i, attempt := range result.Attempts {
		if attempt.SourceURL != sources[i].URL || attempt.Attempted != (i < 4) || attempt.Success != (i == 3) ||
			(attempt.Error != "") != (i < 3) || attempt.Duration < 0 || (i >= 4 && attempt.Duration != 0) ||
			attempt.ProgramCount != map[int]int{3: 2}[i] || attempt.FromCache {
			t.Fatalf("attempt %d = %+v", i, attempt)
		}
	}
	if result.Attempts[1].MatchField != "stream-id" || result.Attempts[1].MatchValue != "33" {
		t.Fatalf("Xtream attempt = %+v", result.Attempts[1])
	}
}

func TestLookupDIYPDetection(t *testing.T) {
	for _, test := range []struct {
		name, path, kind string
		wantRequests     int32
	}{
		{"extensionless", "/guide", "", 4},
		{"explicit", "/guide.xml", "diyp", 4},
		{"XML returning JSON", "/guide.xml", "", 5},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Query().Get("ch") == "Channel+" {
					fmt.Fprint(w, `{"epg_data":[{"start":"08:00","end":"09:30","title":"Morning"}]}`)
					return
				}
				fmt.Fprint(w, `{"epg_data":[]}`)
			}))
			defer server.Close()
			ch := model.Channel{model.KeyTvgName: "Bad alias", model.KeyName: "Channel+"}
			result := NewManager("", time.Hour).Lookup(t.Context(), server.Client(), ch,
				[]SourceSpec{{URL: server.URL + test.path, Kind: test.kind}}, time.Date(2026, 1, 1, 8, 30, 0, 0, time.UTC))
			if len(result.Programs) != 1 || result.MatchField != "name" || result.MatchValue != "Channel+" || requests.Load() != test.wantRequests {
				t.Fatalf("lookup = %+v, requests = %d", result, requests.Load())
			}
		})
	}
}

func TestCachePersistenceAndClear(t *testing.T) {
	dir := t.TempDir()
	unrelated := filepath.Join(dir, "other-cache.xml")
	if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	payload := gzipGuide(t, xmlGuide)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	sources := []SourceSpec{{URL: server.URL + "/guide.xml.gz?token=abc"}}
	ch := model.Channel{model.KeyTvgID: "station-5"}
	now := time.Date(2026, 1, 1, 4, 30, 0, 0, time.UTC)
	check := func(m *Manager, cached bool, wantRequests int32) LookupResult {
		t.Helper()
		got := m.Lookup(t.Context(), server.Client(), ch, sources, now)
		if len(got.Programs) != 2 || got.Programs[0].Title != "News & Sports" ||
			got.Attempts[0].FromCache != cached || requests.Load() != wantRequests {
			t.Fatalf("lookup = %+v, requests = %d", got, requests.Load())
		}
		return got
	}
	m := NewManager(dir, time.Hour)
	first := check(m, false, 1)
	first.Programs[0].Title = "Modified by caller"
	check(m, true, 1)
	if files, size := m.CacheStats(); files != 1 || size != int64(len(payload)) {
		t.Fatalf("cache stats = %d, %d", files, size)
	}
	m = NewManager(dir, time.Hour)
	check(m, true, 1)
	if err := m.ClearCache(); err != nil {
		t.Fatal(err)
	}
	if files, size := m.CacheStats(); files != 0 || size != 0 {
		t.Fatalf("cache stats after clear = %d, %d", files, size)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated file lost: %v", err)
	}
	check(m, false, 2)

	m.waitDiskWrites()
	diskFile := filepath.Join(dir, guideCacheKey(sources[0]))
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(diskFile, old, old); err != nil {
		t.Fatal(err)
	}
	m = NewManager(dir, time.Hour)
	check(m, false, 3)
	m.waitDiskWrites()
}

func TestConcurrentLookupSharesDownload(t *testing.T) {
	payload := gzipGuide(t, xmlGuide)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	m := NewManager(t.TempDir(), time.Hour)
	t.Cleanup(m.waitDiskWrites)
	specs := []SourceSpec{{URL: server.URL + "/guide.xml.gz"}}
	ch := model.Channel{model.KeyTvgID: "station-5"}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			<-start
			result := m.Lookup(t.Context(), server.Client(), ch, specs, time.Now())
			if len(result.Programs) != 2 || !result.Attempts[0].Success {
				t.Errorf("lookup failed: %+v", result)
			}
		})
	}
	close(start)
	wg.Wait()
	if got := requests.Load(); got != 1 {
		t.Fatalf("HTTP requests = %d, want 1", got)
	}
}

type observedContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *observedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestCancelOneLookupKeepsSharedDownload(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			fmt.Fprint(w, xmlGuide)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	var lookups sync.WaitGroup
	defer lookups.Wait()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	m := NewManager("", time.Hour)
	specs := []SourceSpec{{URL: server.URL + "/guide.xml"}}
	ch := model.Channel{model.KeyTvgID: "station-5"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first, second := make(chan LookupResult, 1), make(chan LookupResult, 1)
	lookups.Go(func() { first <- m.Lookup(ctx, server.Client(), ch, specs, time.Now()) })
	<-started
	waiter := &observedContext{Context: t.Context(), waiting: make(chan struct{})}
	lookups.Go(func() { second <- m.Lookup(waiter, server.Client(), ch, specs, time.Now()) })
	<-waiter.waiting
	cancel()
	if result := <-first; result.Attempts[0].Error != context.Canceled.Error() {
		t.Fatalf("cancelled result = %+v", result)
	}
	close(release)
	if result := <-second; len(result.Programs) != 2 || requests.Load() != 1 {
		t.Fatalf("remaining lookup = %+v, requests = %d", result, requests.Load())
	}
}

func TestClearCacheDuringDownload(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		fmt.Fprint(w, xmlGuide)
	}))
	defer server.Close()
	var lookups sync.WaitGroup
	defer lookups.Wait()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	m := NewManager(t.TempDir(), time.Hour)
	t.Cleanup(m.waitDiskWrites)
	specs := []SourceSpec{{URL: server.URL + "/guide.xml"}}
	ch := model.Channel{model.KeyTvgID: "station-5"}
	first := make(chan LookupResult, 1)
	lookups.Go(func() { first <- m.Lookup(t.Context(), server.Client(), ch, specs, time.Now()) })
	<-started
	if err := m.ClearCache(); err != nil {
		t.Fatal(err)
	}
	close(release)
	if result := <-first; !result.Attempts[0].Success {
		t.Fatalf("in-flight result = %+v", result)
	}
	if files, size := m.CacheStats(); files != 0 || size != 0 {
		t.Fatalf("cache repopulated by invalidated download: %d files, %d bytes", files, size)
	}
	if result := m.Lookup(t.Context(), server.Client(), ch, specs, time.Now()); !result.Attempts[0].Success ||
		result.Attempts[0].FromCache || requests.Load() != 2 {
		t.Fatalf("lookup after clear = %+v, requests = %d", result, requests.Load())
	}
}

func TestXtreamWallClockEndsInRepeatedHour(t *testing.T) {
	zone, err := time.LoadLocation("Australia/Lord_Howe")
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"epg_listings":[
		{"title":"Fold","start":"2026-04-05 01:55:00","end":"2026-04-05 01:35:00"},
		{"title":"Out of order","start":"2026-04-06 01:55:00","end":"2026-04-06 01:35:00"}]}`)
	rows, err := parseXtreamEPG(body, zone)
	if err != nil || len(rows) != 1 {
		t.Fatalf("fall-back listing = %v, %v", rows, err)
	}
	first := time.Date(2026, 4, 4, 14, 55, 0, 0, time.UTC)
	if !rows[0].Start.Equal(first) || !rows[0].Stop.Equal(first.Add(10*time.Minute)) {
		t.Fatalf("fall-back interval = %s to %s", rows[0].Start, rows[0].Stop)
	}
}

func TestXMLTVRecoveryMatchesStrictTitleLimit(t *testing.T) {
	prefix := strings.Repeat("x", maxProgrammeTitleBytes-1)
	body := `<tv><programme start="20261129010000 +0000" channel="one"><title>` + prefix + `<![CDATA[节目]]></title></programme></tv>`
	for _, feed := range []string{body, body + "<broken"} {
		guide, err := ParseXMLTV(strings.NewReader(feed))
		if err != nil {
			t.Fatal(err)
		}
		items := guide.ProgramsByChannel["one"]
		if len(items) != 1 {
			t.Fatalf("recovered %d programmes", len(items))
		}
		if items[0].Title != prefix {
			t.Fatalf("recovered title has %d bytes, want %d", len(items[0].Title), len(prefix))
		}
	}
}

func TestExpiredProviderScheduleFallsThroughToCurrentGuide(t *testing.T) {
	now := time.Date(2026, 1, 1, 4, 30, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/diyp":
			fmt.Fprint(w, `{"epg_data":[{"start":"00:00","end":"02:00","title":"Expired DIYP"}]}`)
		case "/player_api.php":
			fmt.Fprint(w, `{"epg_listings":[{"title":"Expired Xtream","start":"2026-01-01T00:00:00Z","end":"2026-01-01T02:00:00Z"}]}`)
		case "/guide.xml":
			fmt.Fprint(w, xmlGuide)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ch := model.Channel{model.KeyName: "News", model.KeyTvgID: "station-5", model.KeyStreamID: "42"}
	for _, provider := range []SourceSpec{
		{Kind: formatDIYP, URL: server.URL + "/diyp"},
		{Kind: formatXtream, URL: server.URL, Username: "user", Password: "password"},
	} {
		t.Run(provider.Kind, func(t *testing.T) {
			m := NewManager("", time.Hour)
			result := m.Lookup(t.Context(), server.Client(), ch,
				[]SourceSpec{provider, {URL: server.URL + "/guide.xml"}}, now)
			if !result.Attempts[0].Success || result.Current == nil || result.Current.Title != "News & Sports" || result.SourceURL != server.URL+"/guide.xml" {
				t.Fatalf("lookup with expired first provider = %+v", result)
			}
			only := m.Lookup(t.Context(), server.Client(), ch, []SourceSpec{provider}, now)
			if len(only.Programs) != 1 || only.Current != nil || only.SourceURL != provider.URL || only.UsedDIYP != (provider.Kind == formatDIYP) {
				t.Fatalf("lookup with expired provider alone = %+v", only)
			}
		})
	}
}

func TestXMLLookingDIYPForceRefreshKeepsNewestScheduleOffline(t *testing.T) {
	oldStarted := make(chan struct{})
	releaseOld := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOld) }) }
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		title := "Fresh"
		if r.URL.Query().Get("ch") == "News" && r.Header.Get("X-Test-Old-Lookup") != "" {
			close(oldStarted)
			select {
			case <-releaseOld:
			case <-r.Context().Done():
				return
			}
			title = "Old"
		}
		fmt.Fprintf(w, `{"epg_data":[{"start":"00:00","end":"23:00","title":%q}]}`, title)
	}))
	defer server.Close()
	defer release()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ch := model.Channel{model.KeyName: "News"}
	spec := SourceSpec{URL: server.URL + "/guide.xml"}
	force := spec
	force.ForceRefresh = true
	m := NewManager("", time.Hour)
	oldClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		req.Header.Set("X-Test-Old-Lookup", "1")
		return http.DefaultTransport.RoundTrip(req)
	})}
	oldDone := make(chan LookupResult, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() { oldDone <- m.Lookup(ctx, oldClient, ch, []SourceSpec{spec}, now) }()
	select {
	case <-oldStarted:
	case <-ctx.Done():
		t.Fatal("old lookup never reached DIYP")
	}
	freshResult := m.Lookup(ctx, server.Client(), ch, []SourceSpec{force}, now)
	if freshResult.Current == nil || freshResult.Current.Title != "Fresh" {
		t.Fatalf("forced lookup = %+v", freshResult)
	}
	release()
	if old := <-oldDone; old.Current == nil || old.Current.Title != "Old" {
		t.Fatalf("older lookup = %+v", old)
	}
	if cached := m.Lookup(ctx, server.Client(), ch, []SourceSpec{spec}, now); cached.Current == nil || cached.Current.Title != "Fresh" {
		t.Errorf("older lookup overwrote the refreshed schedule: %+v", cached)
	}
	requests := calls.Load()
	offlineClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("warm DIYP lookup attempted network access")
		return nil, errors.New("offline")
	})}
	offline := m.Lookup(ctx, offlineClient, ch, []SourceSpec{spec}, now)
	if !offline.UsedDIYP || offline.Current == nil || offline.Current.Title != "Fresh" || requests != calls.Load() {
		t.Fatalf("offline lookup = %+v", offline)
	}
}

func TestParseTVGShiftRangeAndSyntax(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  time.Duration
		valid bool
	}{
		{"+168:00", 168 * time.Hour, true},
		{"-168", -168 * time.Hour, true},
		{" +01:30 ", 90 * time.Minute, true},
		{"168:01", 0, false},
		{"-168.5", 0, false},
		{"307445734561825861:00", 0, false},
		{"+1:+30", 0, false},
		{"1_0", 0, false},
	} {
		got, valid := ParseTVGShift(tc.input)
		if got != tc.want || valid != tc.valid {
			t.Errorf("ParseTVGShift(%q) = %v, %v, want %v, %v", tc.input, got, valid, tc.want, tc.valid)
		}
	}
}
