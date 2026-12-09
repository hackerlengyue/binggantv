package epg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ulikunitz/xz"

	"binggantv/internal/model"
)

func buildXMLTVBenchPayload(numChannels, numProgrammes int) []byte {
	var buf bytes.Buffer
	buf.Grow(numProgrammes * 160)
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<tv>\n")
	for c := 0; c < numChannels; c++ {
		fmt.Fprintf(&buf, `<channel id="ch%d"><display-name>Channel %d</display-name></channel>`+"\n", c, c)
	}
	for i := 0; i < numProgrammes; i++ {
		ch := i % numChannels
		day := 1 + (i/48)%28
		hour := (i / 2) % 24
		minStart := (i % 2) * 30
		minStop := minStart + 29
		fmt.Fprintf(&buf,
			`<programme start="202604%02d%02d%02d00 +0800" stop="202604%02d%02d%02d59 +0800" channel="ch%d"><title lang="zh">News &amp; Sports %d</title><desc>Daily live broadcast coverage %d.</desc></programme>`+"\n",
			day, hour, minStart, day, hour, minStop, ch, i, i)
	}
	buf.WriteString("</tv>\n")
	return buf.Bytes()
}

func BenchmarkParseXMLTV(b *testing.B) {
	payload := buildXMLTVBenchPayload(200, 100_000)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		guide, err := ParseXMLTV(bytes.NewReader(payload))
		if err != nil {
			b.Fatalf("ParseXMLTV failed: %v", err)
		}
		if guide == nil || len(guide.ProgramsByChannel) == 0 {
			b.Fatal("empty guide")
		}
	}
}

// Property-7C (EPG): guideEntry.match precedence lattice & CE-7.3 verification.
// Proves that an ambiguous normalized display name between two OTHER channels
// NEVER blocks a unique exact/folded XMLTV ID match on a third channel, while
// an ambiguous channel's own ID never breaks its own display-name collision.
func TestProp_GuideEntryMatchPrecedenceLattice(t *testing.T) {
	t0 := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	mkProg := func(id, title string) []Programme {
		return []Programme{{ChannelID: id, Title: title, Start: t0, Stop: t0.Add(time.Hour)}}
	}

	// CE-7.3 exact counterexample scenario:
	// - ch-east & ch-west collide on normalized display name "cctv1" ("CCTV-1 HD" vs "CCTV-1 4K")
	// - third channel has XMLTV id="CCTV1" and unrelated display name "Central One"
	// Querying {KeyName: "CCTV1"} or {KeyTvgName: "CCTV1"} or {KeyName: "cctv1"} MUST match "CCTV1"!
	g := &Guide{
		Channels: []Channel{
			{ID: "ch-east", Names: []string{"CCTV-1 HD"}},
			{ID: "ch-west", Names: []string{"CCTV-1 4K"}},
			{ID: "CCTV1", Names: []string{"Central One"}},
			// Channel participating in its OWN ambiguous normalized name ("hbo1"):
			{ID: "HBO1", Names: []string{"HBO1 HD"}},
			{ID: "hbo1.alt", Names: []string{"HBO1 4K"}},
			// Unique display name vs another channel's normalized ID:
			{ID: "ch-disp", Names: []string{"Sports-1"}},
			{ID: "SPORTS1", Names: []string{"Other Sports"}},
		},
		ProgramsByChannel: map[string][]Programme{
			"ch-east":  mkProg("ch-east", "East"),
			"ch-west":  mkProg("ch-west", "West"),
			"CCTV1":    mkProg("CCTV1", "ExactID-CCTV1"),
			"HBO1":     mkProg("HBO1", "HBO-Primary"),
			"hbo1.alt": mkProg("hbo1.alt", "HBO-Alt"),
			"ch-disp":  mkProg("ch-disp", "Sports-Display"),
			"SPORTS1":  mkProg("SPORTS1", "Sports-ExactID"),
		},
	}
	entry := indexGuide(g)

	cases := []struct {
		name      string
		ch        model.Channel
		wantTitle string
	}{
		// CE-7.3: two OTHER channels colliding on normalized "cctv1" must NOT block unique ID "CCTV1".
		{"ce73_exact_id_via_name", model.Channel{model.KeyName: "CCTV1"}, "ExactID-CCTV1"},
		{"ce73_exact_id_via_tvg_name", model.Channel{model.KeyTvgName: "CCTV1"}, "ExactID-CCTV1"},
		{"ce73_folded_id_via_name", model.Channel{model.KeyName: "cctv1"}, "ExactID-CCTV1"},
		// Non-ID query for the ambiguous normalized name must still return NO match.
		{"ce73_ambiguous_norm_no_id_stays_blocked", model.Channel{model.KeyName: "CCTV-1 UHD"}, ""},
		// Participating channel's own ID must still NOT break its display-name collision.
		{"own_collision_blocked_by_name", model.Channel{model.KeyName: "HBO1"}, ""},
		{"own_collision_resolved_by_explicit_tvg_id", model.Channel{model.KeyTvgID: "HBO1", model.KeyName: "HBO1"}, "HBO-Primary"},
		// Exact ID > normalized display name when querying exact ID; normalized display name > normalized ID when not exact ID.
		{"unique_exact_id_beats_other_norm_name", model.Channel{model.KeyName: "SPORTS1"}, "Sports-ExactID"},
		{"unique_norm_name_beats_other_norm_id", model.Channel{model.KeyName: "Sports-1 HD"}, "Sports-Display"},
		// Exact display name wins over everything except explicit tvg-id.
		{"explicit_tvg_id_beats_display_name", model.Channel{model.KeyTvgID: "ch-west", model.KeyName: "Central One"}, "West"},
		{"exact_display_name_match", model.Channel{model.KeyName: "Central One"}, "ExactID-CCTV1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			progs, _, _ := entry.match(tc.ch)
			gotTitle := ""
			if len(progs) > 0 {
				gotTitle = progs[0].Title
			}
			if gotTitle != tc.wantTitle {
				t.Fatalf("%s: match(%v) = %q, want %q", tc.name, tc.ch, gotTitle, tc.wantTitle)
			}
		})
	}
}

// E1: XMLTV ambiguous display-name permutation-invariance PBT (20 random
// permutations per trial!) + NormalizeChannelName(foldKey(s)) equivalence.
func TestProp_XMLTVAmbiguousDisplayNamePermutationInvariance(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 1111))
	t0 := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	// 1. Verify NormalizeChannelName(foldKey(s)) == NormalizeChannelName(s) across ASCII & Unicode.
	samples := []string{
		"CCTV-1 HD", "  CH0001  ", "ΦΩΣ HD", "Φως 4K", "ＣＣＴＶ－１　高清",
		"Kelvin K HD", "Long ſ SD", "BBC One [1080p]", "HBO (4K)", "Espn+ FHD",
	}
	for _, s := range samples {
		if a, b := NormalizeChannelName(foldKey(s)), NormalizeChannelName(s); a != b {
			t.Fatalf("NormalizeChannelName(foldKey(%q)) = %q != NormalizeChannelName = %q", s, a, b)
		}
	}

	// 2. Permutation-invariance across 25 random guides x 20 random channel permutations each.
	namePool := []string{
		"CCTV-1", "CCTV-1 HD", "CCTV-1 4K", "CCTV1", "News", "News HD", "NEWS",
		"ΦΩΣ", "Φως", "ΦΩΣ HD", "Sports", "Sports FHD", "Movie", "Unique-A", "Unique-B",
	}
	idPool := []string{
		"ch0", "ch1", "ch2", "CH2", "ch3", "CCTV1", "News", "ΦΩΣ HD", "ch4", "ch5", "ch6", "ch7",
	}
	queries := []model.Channel{
		{model.KeyName: "CCTV-1"},
		{model.KeyName: "CCTV1"},
		{model.KeyTvgName: "cctv1"},
		{model.KeyName: "CCTV-1 UHD"},
		{model.KeyName: "News"},
		{model.KeyName: "News 4K"},
		{model.KeyName: "ΦΩΣ"},
		{model.KeyName: "Φως HD"},
		{model.KeyTvgID: "ch0", model.KeyName: "CCTV-1"},
		{model.KeyTvgID: "CCTV1", model.KeyName: "News"},
		{model.KeyTvgName: "Sports", model.KeyName: "Unique-A"},
	}

	for trial := range 25 {
		numCh := 5 + rng.IntN(7)
		channels := make([]Channel, numCh)
		progsByCh := make(map[string][]Programme, numCh+2)
		for i := range numCh {
			id := idPool[i%len(idPool)]
			if i >= len(idPool) {
				id = fmt.Sprintf("extra-%d", i)
			}
			numNames := 1 + rng.IntN(2)
			names := make([]string, numNames)
			for j := range numNames {
				names[j] = namePool[rng.IntN(len(namePool))]
			}
			channels[i] = Channel{ID: id, Names: names}
			if rng.IntN(5) != 0 {
				progsByCh[id] = []Programme{{ChannelID: id, Title: "Prog-" + id, Start: t0, Stop: t0.Add(time.Hour)}}
			}
		}
		// Add an undeclared programme channel as well.
		progsByCh["UNDECLARED1"] = []Programme{{ChannelID: "UNDECLARED1", Title: "Prog-Undec", Start: t0, Stop: t0.Add(time.Hour)}}

		baseEntry := indexGuide(&Guide{Channels: channels, ProgramsByChannel: progsByCh})
		type matchRes struct {
			title string
			field string
			val   string
		}
		baseline := make([]matchRes, len(queries))
		for qi, q := range queries {
			ps, f, v := baseEntry.match(q)
			title := ""
			if len(ps) > 0 {
				title = ps[0].Title
			}
			baseline[qi] = matchRes{title, f, v}
		}

		for permIdx := range 20 {
			perm := rng.Perm(len(channels))
			shuffled := make([]Channel, len(channels))
			for i, p := range perm {
				ch := channels[p]
				// Also permute display-names within each channel.
				nPerm := rng.Perm(len(ch.Names))
				names := make([]string, len(ch.Names))
				for ni, np := range nPerm {
					names[ni] = ch.Names[np]
				}
				shuffled[i] = Channel{ID: ch.ID, Names: names}
			}
			permEntry := indexGuide(&Guide{Channels: shuffled, ProgramsByChannel: progsByCh})
			for qi, q := range queries {
				ps, f, v := permEntry.match(q)
				title := ""
				if len(ps) > 0 {
					title = ps[0].Title
				}
				got := matchRes{title, f, v}
				if got != baseline[qi] {
					t.Fatalf("trial %d perm %d query %v: permutation-dependent match %+v != baseline %+v",
						trial, permIdx, q, got, baseline[qi])
				}
			}
		}
	}
}

type chunkedReader struct {
	data  []byte
	sizes []int
	idx   int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	sz := r.sizes[r.idx%len(r.sizes)]
	r.idx++
	if sz > len(p) {
		sz = len(p)
	}
	if sz > len(r.data) {
		sz = len(r.data)
	}
	copy(p[:sz], r.data[:sz])
	r.data = r.data[sz:]
	return sz, nil
}

// E2: XMLTV random chunk-split invariance & FuzzParseXMLTV.
func TestProp_XMLTVRandomChunkSplitInvariance(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 2222))
	for trial := range 30 {
		var sb strings.Builder
		sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<tv>\n")
		numCh := 2 + rng.IntN(4)
		for c := range numCh {
			fmt.Fprintf(&sb, `<channel id="c&amp;%d"><display-name>Ch &#x%02x; &amp; <![CDATA[Live %d]]></display-name></channel>`+"\n", c, 'A'+c, c)
		}
		numProg := 4 + rng.IntN(10)
		for p := range numProg {
			ch := p % numCh
			hour := p % 23
			fmt.Fprintf(&sb,
				`<!-- comment %d --><programme start="20260401%02d0000 +0800" stop="20260401%02d3000 +0800" channel="c&amp;%d"><title>Show &lt;%d&gt; &#00065;</title><desc><![CDATA[Line 1]]>&#10;&quot;Quote&quot; &apos;ok&apos;</desc></programme>`+"\n",
				p, hour, hour, ch, p)
		}
		sb.WriteString("</tv>\n")
		raw := []byte(sb.String())

		want, err := ParseXMLTV(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("trial %d full parse failed: %v", trial, err)
		}
		sizes := make([]int, 16)
		for i := range sizes {
			sizes[i] = 1 + rng.IntN(37)
		}
		got, err := ParseXMLTV(&chunkedReader{data: raw, sizes: sizes})
		if err != nil {
			t.Fatalf("trial %d chunked parse failed: %v", trial, err)
		}
		if !reflect.DeepEqual(got.Channels, want.Channels) || !reflect.DeepEqual(got.ProgramsByChannel, want.ProgramsByChannel) {
			t.Fatalf("trial %d chunked parse diverged from full parse:\ngot:  %+v\nwant: %+v", trial, got, want)
		}
	}
}

func FuzzParseXMLTV(f *testing.F) {
	f.Add([]byte(`<?xml version="1.0"?><tv><channel id="c1"><display-name>One</display-name></channel><programme start="20260401120000 +0800" stop="20260401130000 +0800" channel="c1"><title>News &amp; Weather</title><desc><![CDATA[Live]]></desc></programme></tv>`))
	f.Add([]byte(`<tv><programme start="20260401120000" channel="x"><title>&#00000065;</title></programme></tv>`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64*1024 {
			return
		}
		g, err := ParseXMLTV(bytes.NewReader(data))
		if err != nil || g == nil {
			return
		}
		for _, progs := range g.ProgramsByChannel {
			for _, p := range progs {
				if !p.Stop.IsZero() && p.Stop.Before(p.Start) {
					t.Fatalf("inverted programme survived: %v > %v", p.Start, p.Stop)
				}
			}
		}
	})
}

// E3a: Restored TestPropXtreamNaiveWallClockShift + timezone bounds + FuzzParseXtreamTimezone.
func TestPropXtreamNaiveWallClockShift(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 3333))
	for trial := range 100 {
		offHours := -12 + rng.IntN(27) // -12 .. +14
		offMins := 0
		if offHours > -12 && offHours < 14 && rng.IntN(3) == 0 {
			offMins = 30
		}
		sign := "+"
		absH := offHours
		if offHours < 0 {
			sign = "-"
			absH = -offHours
		}
		tzSpec := fmt.Sprintf("UTC%s%02d:%02d", sign, absH, offMins)
		loc := ParseXtreamTimezone(tzSpec)
		if loc == nil {
			t.Fatalf("trial %d: ParseXtreamTimezone(%q) = nil", trial, tzSpec)
		}
		year, month, day := 2026, time.Month(1+rng.IntN(12)), 1+rng.IntN(28)
		hour, minute := rng.IntN(22), rng.IntN(60)
		startStr := fmt.Sprintf("%04d-%02d-%02d %02d:%02d:00", year, month, day, hour, minute)
		stopStr := fmt.Sprintf("%04d-%02d-%02d %02d:%02d:00", year, month, day, hour+1, minute)
		body := fmt.Sprintf(`{"epg_listings":[{"id":"1","epg_id":"c1","title":"U2hvdw==","start":%q,"end":%q}]}`, startStr, stopStr)

		progsUTC, err := ParseXtreamEPGInLocation([]byte(body), time.UTC)
		if err != nil || len(progsUTC) != 1 {
			t.Fatalf("trial %d UTC parse failed: (%v, %v)", trial, progsUTC, err)
		}
		progsLoc, err := ParseXtreamEPGInLocation([]byte(body), loc)
		if err != nil || len(progsLoc) != 1 {
			t.Fatalf("trial %d loc(%s) parse failed: (%v, %v)", trial, tzSpec, progsLoc, err)
		}
		// Interpreting the same naive wall-clock in offset +off must shift the UTC instant by -off.
		wantOffSec := absH*3600 + offMins*60
		if offHours < 0 {
			wantOffSec = -wantOffSec
		}
		gotDiff := progsUTC[0].Start.Unix() - progsLoc[0].Start.Unix()
		if gotDiff != int64(wantOffSec) {
			t.Fatalf("trial %d (%s): naive wall-clock shift = %ds, want %ds", trial, tzSpec, gotDiff, wantOffSec)
		}
	}
}

func FuzzParseXtreamTimezone(f *testing.F) {
	f.Add("Asia/Shanghai")
	f.Add("UTC+08:00")
	f.Add("-0530")
	f.Add("GMT-14:00")
	f.Add("+14:01")
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 256 {
			return
		}
		if off, ok := parseXtreamTimezoneOffset(raw); ok {
			const maxOff = 14 * 3600
			if off < -maxOff || off > maxOff {
				t.Fatalf("parseXtreamTimezoneOffset(%q) = %d out of [-14h, +14h]", raw, off)
			}
		}
		_ = ParseXtreamTimezone(raw)
	})
}

// E3b: FindNowNextSorted vs FindNowNext differential oracle + 366-day ProgrammeCivilDays cap.
func TestProp_FindNowNextSortedDifferentialAnd366DayCap(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 3334))
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	for trial := range 200 {
		n := rng.IntN(25)
		progs := make([]Programme, n)
		cur := base
		for i := range n {
			gap := time.Duration(rng.IntN(40)-10) * time.Minute // allows overlaps, abuts, and gaps
			start := cur.Add(gap)
			if i > 0 && start.Before(progs[i-1].Start) {
				start = progs[i-1].Start
			}
			var stop time.Time
			if rng.IntN(8) != 0 { // occasionally zero-stop
				dur := time.Duration(rng.IntN(90)) * time.Minute
				stop = start.Add(dur)
			}
			progs[i] = Programme{
				ChannelID: "c1",
				Title:     fmt.Sprintf("P%d", i),
				Start:     start,
				Stop:      stop,
			}
			cur = start.Add(30 * time.Minute)
		}
		sortProgrammes(progs)

		for q := range 10 {
			queryTime := base.Add(time.Duration(rng.IntN(n*45+120)-60) * time.Minute)
			curRef, nextRef := FindNowNext(progs, queryTime)
			curFast, nextFast := FindNowNextSorted(progs, queryTime)
			if !reflect.DeepEqual(curFast, curRef) || !reflect.DeepEqual(nextFast, nextRef) {
				t.Fatalf("trial %d q=%d: FindNowNextSorted=(%v,%v) != FindNowNext=(%v,%v) at %v",
					trial, q, curFast, nextFast, curRef, nextRef, queryTime)
			}
		}
	}

	// Verify 366-day cap on ProgrammeCivilDays even for multi-year pathological spans.
	multiYearStart := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	multiYearStop := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	count := 0
	var prevDay time.Time
	for day := range ProgrammeCivilDays(multiYearStart, multiYearStop, time.UTC) {
		if count > 0 && !day.After(prevDay) {
			t.Fatalf("ProgrammeCivilDays not strictly increasing: %v <= %v", day, prevDay)
		}
		prevDay = day
		count++
	}
	if count != maxProgrammeCivilDays {
		t.Fatalf("ProgrammeCivilDays yielded %d days for 10-year span, want cap %d", count, maxProgrammeCivilDays)
	}
}

// E4: DIYP multi-alias TTL, merge deduplication, and O(1) bounded cache eviction invariants.
func TestProp_DIYPMultiAliasTTLAndBoundedEviction(t *testing.T) {
	// 1. Multi-alias candidate generation & quality stripping.
	ch := model.Channel{
		model.KeyTvgName: "CCTV-1 HD",
		model.KeyName:    "CCTV-1 4K",
	}
	cands := diypChannelNames(ch)
	if len(cands) < 3 {
		t.Fatalf("expected multi-alias DIYP candidates, got %+v", cands)
	}

	// 2. Past-day TTL is strictly longer than today's TTL.
	now := time.Date(2026, 4, 10, 14, 0, 0, 0, time.UTC)
	today := civilDayStart(now, time.UTC)
	yesterday := addCivilDays(today, -1)
	if diypScheduleTTL(yesterday, now) <= diypScheduleTTL(today, now) {
		t.Fatalf("expected past-day TTL (%v) > today TTL (%v)", diypScheduleTTL(yesterday, now), diypScheduleTTL(today, now))
	}

	// 3. mergeDIYPProgrammes deduplicates identical (start, stop, title) and preserves sorted order.
	p1 := Programme{Title: "A", Start: today.Add(10 * time.Hour), Stop: today.Add(11 * time.Hour)}
	p2 := Programme{Title: "B", Start: today.Add(9 * time.Hour), Stop: today.Add(10 * time.Hour)}
	merged := mergeDIYPProgrammes([]Programme{p1, p2, p1})
	if len(merged) != 2 || merged[0].Title != "B" || merged[1].Title != "A" {
		t.Fatalf("mergeDIYPProgrammes mismatch: %+v", merged)
	}

	// 4. O(1) FIFO eviction invariant: len(m.diyp) <= maxDIYPCacheEntries, diypBytes <= maxDIYPBytes,
	//    and intrusive doubly-linked list count == len(m.diyp) across 300 randomized stores (over 256!).
	mgr := NewManager("", time.Hour)
	spec := SourceSpec{URL: "https://diyp.example.test/api"}
	rng := rand.New(rand.NewPCG(2026, 4444))
	for i := range 300 {
		key := diypCacheKey(spec, fmt.Sprintf("ch-%d", rng.IntN(260)), today)
		progs := []Programme{{
			ChannelID:   fmt.Sprintf("c%d", i),
			ChannelName: fmt.Sprintf("Ch %d", i),
			Title:       fmt.Sprintf("Show %d", i),
			Start:       today.Add(time.Duration(i%24) * time.Hour),
			Stop:        today.Add(time.Duration(i%24+1) * time.Hour),
		}}
		ver := mgr.beginDIYPLookup()
		mgr.storeDIYPSchedule(key, spec, today, progs, ver)

		mgr.mu.Lock()
		if len(mgr.diyp) > maxDIYPCacheEntries {
			mgr.mu.Unlock()
			t.Fatalf("step %d: len(diyp)=%d > maxDIYPCacheEntries=%d", i, len(mgr.diyp), maxDIYPCacheEntries)
		}
		if mgr.diypBytes > mgr.maxDIYPBytes || mgr.diypBytes < 0 {
			mgr.mu.Unlock()
			t.Fatalf("step %d: diypBytes=%d out of [0, %d]", i, mgr.diypBytes, mgr.maxDIYPBytes)
		}
		listLen := 0
		var prev *diypEntry
		for cur := mgr.diypHead; cur != nil; cur = cur.next {
			if cur.prev != prev {
				mgr.mu.Unlock()
				t.Fatalf("step %d: broken diyp prev pointer", i)
			}
			prev = cur
			listLen++
		}
		if prev != mgr.diypTail || listLen != len(mgr.diyp) {
			mgr.mu.Unlock()
			t.Fatalf("step %d: diyp listLen=%d != mapLen=%d or tail mismatch", i, listLen, len(mgr.diyp))
		}
		mgr.mu.Unlock()
	}

	// 5. Xtream timezone cache respects 256-entry cap via resolveXtreamAccountTimezone.
	tzSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"server_info":{"timezone":"UTC+08:00"}}`)
	}))
	defer tzSrv.Close()
	for i := range maxXtreamZoneCacheEntries + 20 {
		tzSpec := SourceSpec{URL: tzSrv.URL, Username: fmt.Sprintf("u%d", i), Password: "p"}
		loc := mgr.resolveXtreamAccountTimezone(context.Background(), tzSrv.Client(), tzSpec, nil)
		if loc == nil {
			t.Fatalf("resolveXtreamAccountTimezone(%d) returned nil", i)
		}
	}
	mgr.mu.Lock()
	xzLen := len(mgr.xtreamZones)
	mgr.mu.Unlock()
	if xzLen > maxXtreamZoneCacheEntries {
		t.Fatalf("xtreamZones=%d exceeded cap %d", xzLen, maxXtreamZoneCacheEntries)
	}
}

func TestInvariant_ParseXtreamTimezoneAntisymmetryAndBounds(t *testing.T) {
	const maxOffset = 14 * 3600

	for h := 0; h <= 14; h++ {
		for m := 0; m < 60; m += 15 {
			if h == 14 && m != 0 {
				continue
			}
			forms := [][2]string{
				{fmt.Sprintf("+%02d%02d", h, m), fmt.Sprintf("-%02d%02d", h, m)},
				{fmt.Sprintf("+%02d:%02d", h, m), fmt.Sprintf("-%02d:%02d", h, m)},
				{fmt.Sprintf("UTC+%02d:%02d", h, m), fmt.Sprintf("UTC-%02d:%02d", h, m)},
				{fmt.Sprintf("GMT+%02d:%02d", h, m), fmt.Sprintf("GMT-%02d:%02d", h, m)},
			}
			if m == 0 {
				forms = append(forms,
					[2]string{fmt.Sprintf("UTC+%d", h), fmt.Sprintf("UTC-%d", h)},
					[2]string{fmt.Sprintf("GMT+%d", h), fmt.Sprintf("GMT-%d", h)},
				)
			}
			for _, pair := range forms {
				posOff, posOK := parseXtreamTimezoneOffset(pair[0])
				negOff, negOK := parseXtreamTimezoneOffset(pair[1])
				if !posOK || !negOK {
					t.Fatalf("expected both %q and %q to parse, got (%v,%v)", pair[0], pair[1], posOK, negOK)
				}
				if posOff != -negOff {
					t.Fatalf("antisymmetry violated for (%q,%q): %d != -%d", pair[0], pair[1], posOff, negOff)
				}
				if posOff < -maxOffset || posOff > maxOffset || negOff < -maxOffset || negOff > maxOffset {
					t.Fatalf("offset out of [-14h, +14h] bounds: %d, %d", posOff, negOff)
				}
			}
		}
	}

	for _, bad := range []string{"+14:01", "-14:01", "+15:00", "-23:59", "+00:60", "+9999", "UTC+14:30", "UTC+25", "+8", "-8", "++0800", ""} {
		if off, ok := parseXtreamTimezoneOffset(bad); ok {
			t.Fatalf("parseXtreamTimezoneOffset(%q) unexpectedly succeeded with %d", bad, off)
		}
	}

	rng := rand.New(rand.NewPCG(2026, 408))
	chars := "UTCGMT+-:0123456789/ _AmericaEuropeAsia\x00\n"
	for i := 0; i < 500; i++ {
		n := rng.IntN(80)
		b := make([]byte, n)
		for j := range b {
			b[j] = chars[rng.IntN(len(chars))]
		}
		s := string(b)
		if off, ok := parseXtreamTimezoneOffset(s); ok {
			if off < -maxOffset || off > maxOffset {
				t.Fatalf("parseXtreamTimezoneOffset(%q) = %d out of bounds", s, off)
			}
		}
		_ = ParseXtreamTimezone(s)
	}
}

func TestInvariant_XMLTVResourceBudgetsAndWellFormedness(t *testing.T) {
	t.Run("token_cap_enforced", func(t *testing.T) {
		hugeComment := "<!--" + strings.Repeat("a", maxXMLTVTokenBytes+16) + "-->"
		feed := "<tv>" + hugeComment + "</tv>"
		_, err := ParseXMLTV(strings.NewReader(feed))
		if !errors.Is(err, errXMLTVTokenTooLarge) {
			t.Fatalf("expected errXMLTVTokenTooLarge, got %v", err)
		}
	})

	t.Run("depth_cap_enforced", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("<tv>")
		for i := 0; i < maxXMLTVSkipDepth+5; i++ {
			sb.WriteString("<a>")
		}
		for i := 0; i < maxXMLTVSkipDepth+5; i++ {
			sb.WriteString("</a>")
		}
		sb.WriteString("</tv>")
		_, err := ParseXMLTV(strings.NewReader(sb.String()))
		if !errors.Is(err, errXMLTVElementTooDeep) {
			t.Fatalf("expected errXMLTVElementTooDeep, got %v", err)
		}
	})

	t.Run("timestamp_cap_and_start_le_end", func(t *testing.T) {
		overlong := "20260401120000 " + strings.Repeat(" ", maxXMLTVTimestampBytes) + "+0800"
		if _, ok := parseXMLTVTime(overlong); ok {
			t.Fatal("expected overlong timestamp to be rejected")
		}
		feed := `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="c1"><display-name>One</display-name></channel>
  <programme start="20260401120000 +0800" stop="20260401110000 +0800" channel="c1"><title>Inverted</title></programme>
  <programme start="20260401120000 +0800" stop="20260401120000 +0800" channel="c1"><title>Equal</title></programme>
  <programme start="20260401120000 +0800" stop="20260401130000 +0800" channel="c1"><title>Valid</title></programme>
</tv>`
		guide, err := ParseXMLTV(strings.NewReader(feed))
		if err != nil {
			t.Fatalf("ParseXMLTV failed: %v", err)
		}
		progs := guide.ProgramsByChannel["c1"]
		if len(progs) != 2 {
			t.Fatalf("expected 2 valid programmes (inverted dropped), got %d: %+v", len(progs), progs)
		}
		for _, p := range progs {
			if !p.Stop.IsZero() && p.Stop.Before(p.Start) {
				t.Fatalf("invariant violated: stop %v < start %v", p.Stop, p.Start)
			}
		}
	})

	t.Run("strict_well_formedness_rejections", func(t *testing.T) {
		badDocs := []string{
			`<notv></notv>`,
			`<tv><channel id="c1"><display-name>A</channel></tv>`,
			`<tv></tv><extra/>`,
			`junk<tv></tv>`,
			`<tv><programme start="20260401120000 +0000" channel="c1"><title>Unclosed`,
		}
		for _, doc := range badDocs {
			if _, err := decodeXMLTV(strings.NewReader(doc)); err == nil {
				t.Fatalf("decodeXMLTV unexpectedly accepted malformed XML: %q", doc)
			}
		}
	})
}

func xzCompressBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := xz.NewWriter(&buf)
	if err != nil {
		t.Fatalf("xz.NewWriter: %v", err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatalf("xz write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("xz close: %v", err)
	}
	return buf.Bytes()
}

func TestInvariant_XZBudgetCapAndNestedMagicRejection(t *testing.T) {
	t.Run("xz_input_budget_cap", func(t *testing.T) {
		payload := bytes.Repeat([]byte("A"), 4096)
		compressed := xzCompressBytes(t, payload)
		capErr := errors.New("xz input cap reached")
		r, err := newXZReaderWithLimit(bytes.NewReader(compressed), int64(len(compressed)/2), xzMaxDictSize, capErr)
		if err == nil {
			_, err = io.ReadAll(r)
		}
		if !errors.Is(err, capErr) {
			t.Fatalf("expected xz input cap error, got %v", err)
		}
	})

	t.Run("nested_xz_magic_rejected", func(t *testing.T) {
		inner := xzCompressBytes(t, []byte(`<tv><channel id="c1"><display-name>C1</display-name></channel></tv>`))
		outer := xzCompressBytes(t, inner)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "xz")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(outer)
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		body, err := openResponse(ctx, srv.Client(), u, nil)
		if body != nil {
			_ = body.Close()
		}
		if !errors.Is(err, errMultipleXZLayers) {
			t.Fatalf("expected errMultipleXZLayers for nested XZ payload, got %v", err)
		}
	})
}

func TestInvariant_XMLTVEntityParsingAndLargeFeedNoFallback(t *testing.T) {
	t.Run("leading_zero_char_refs_and_one_byte_reads", func(t *testing.T) {
		raw := `<?xml version="1.0" encoding="UTF-8"?>` +
			`<tv>` +
			`<channel id="ch&amp;1"><display-name>Alpha &amp; &#00000000000000000066; &#x000000000000000043;</display-name></channel>` +
			`<programme start="20260401000000 +0000" stop="20260401010000 +0000" channel="ch&amp;1">` +
			`<title>News &amp; &#00000000000000000065;&#x000000000000000042;</title>` +
			`<sub-title>Ignored &amp; &#00000000000000000067; text</sub-title>` +
			`<desc>Line &lt;1&gt; &quot;ok&quot; &apos;yes&apos; &#00000000000000000090;</desc>` +
			`</programme>` +
			`</tv>`
		g, err := ParseXMLTV(iotest.OneByteReader(strings.NewReader(raw)))
		if err != nil {
			t.Fatalf("ParseXMLTV failed on valid 1-byte-chunked entities: %v", err)
		}
		progs := g.ProgramsByChannel["ch&1"]
		if len(progs) != 1 {
			t.Fatalf("got %d programmes, want 1", len(progs))
		}
		if progs[0].Title != "News & AB" {
			t.Fatalf("title = %q, want %q", progs[0].Title, "News & AB")
		}
		if progs[0].Desc != `Line <1> "ok" 'yes' Z` {
			t.Fatalf("desc = %q, want %q", progs[0].Desc, `Line <1> "ok" 'yes' Z`)
		}
	})

	t.Run("large_over_16MiB_valid_feed_with_entities_succeeds_in_strict_pass", func(t *testing.T) {
		const targetBytes = maxLenientXMLTVBytes + (512 << 10)
		pad := strings.Repeat("x", 900)
		item := `<programme start="20260401000000 +0000" stop="20260401010000 +0000" channel="c1">` +
			`<title>Show &amp; &#00000000000000000065;</title>` +
			`<sub-title>` + pad + ` &amp; &#x000000000000000042;</sub-title>` +
			`</programme>` + "\n"
		reps := targetBytes/len(item) + 1
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			_, _ = io.WriteString(pw, `<?xml version="1.0" encoding="UTF-8"?><!DOCTYPE tv [<!-- [ --> <?pi ] ?>]><tv><channel id="c1"><display-name>C &amp; &#00000000000000000049;</display-name></channel>`+"\n")
			for range reps {
				if _, err := io.WriteString(pw, item); err != nil {
					return
				}
			}
			_, _ = io.WriteString(pw, "</tv>\n")
		}()
		g, err := ParseXMLTV(pr)
		if err != nil {
			t.Fatalf("valid >16 MiB XMLTV feed with entities failed strict pass: %v", err)
		}
		if got := len(g.ProgramsByChannel["c1"]); got != reps {
			t.Fatalf("programmes = %d, want %d", got, reps)
		}
	})
}
