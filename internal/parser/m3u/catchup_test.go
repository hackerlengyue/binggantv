package m3u

import (
	"net/url"
	"strconv"
	"testing"
	"time"
)

func TestCatchupPlaceholderTimeBasesAndOffsets(t *testing.T) {
	start := time.Date(2026, 2, 3, 14, 0, 0, 250_000_000, time.FixedZone("", 8*3600))
	end := start.Add(90 * time.Minute).UTC()
	now := start.Add(2 * time.Hour)
	raw := expandCatchupURL("https://tv.example/archive?t=${utc}&u={utcend}&endUTC=${utcend:10}"+
		"&d={utc:8}&epoch={utc:10}&ms={utc:13}&dt={utc:14}&legacy=${(b)14}&legacyEnd=${(e)10}"+
		"&start={start}&end=${end}&s2=${start:HH:mm}&e2={end:HH:mm}"+
		"&lutc=${lutc}&lutc2={lutc:HH:mm}&now={timestamp}&now2=${timestamp:13}&offset={offset}&off2=${offset:HH:mm}"+
		"&zone1={utc:HH:mm|+08:00}&zone2={utc:HH:mm:+0800}&zone3={utc:HH:mm|UTC+8}"+
		"&zone4={utc:HH:mm|-07}&zone5={utc:HH:mm:-05:30}&zone6={utc:Z|+08}&iso={utc:iso|+08}&dur={duration_min}", start, end, now)
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"t": strconv.FormatInt(start.Unix(), 10), "u": strconv.FormatInt(end.Unix(), 10),
		"endUTC": strconv.FormatInt(end.Unix(), 10), "d": "20260203",
		"epoch": strconv.FormatInt(start.Unix(), 10), "ms": strconv.FormatInt(start.UnixMilli(), 10),
		"dt": "20260203060000", "legacy": "20260203140000", "legacyEnd": strconv.FormatInt(end.Unix(), 10),
		"start": "2026-02-03:14-00", "end": "2026-02-03:15-30", "s2": "14:00", "e2": "15:30",
		"lutc": strconv.FormatInt(now.Unix(), 10), "lutc2": "16:00", "now": strconv.FormatInt(now.Unix(), 10),
		"now2": strconv.FormatInt(now.UnixMilli(), 10), "offset": "7200", "off2": "02:00",
		"zone1": "14:00", "zone2": "14:00", "zone3": "14:00", "zone4": "23:00", "zone5": "00:30", "zone6": "+0800",
		"iso": "2026-02-03T14:00:00+08:00", "dur": "90",
	}
	for key, value := range want {
		if got := q.Get(key); got != value {
			t.Errorf("%s = %q, want %q", key, got, value)
		}
	}
}

// TestCatchupLegacyColonFormatterKeepsLiteralZoneSuffix is the P3-1 regression:
// an IANA zone name is recognized only after '|', so the legacy
// colon-delimited formatter "yyyy-MM-dd:CET" keeps "CET" as literal output
// instead of shifting the programme date into CET wall-clock time.
func TestCatchupLegacyColonFormatterKeepsLiteralZoneSuffix(t *testing.T) {
	start := time.Date(2026, 7, 31, 23, 30, 0, 0, time.UTC)
	expand := func(template string) string {
		t.Helper()
		raw := expandCatchupURL(template, start, start.Add(time.Hour), start)
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		return u.Query().Get("start")
	}
	if got := expand("https://tv.example/archive?start=${(b)yyyy-MM-dd:CET}"); got != "2026-07-31:CET" {
		t.Fatalf("legacy colon formatter = %q, want 2026-07-31:CET", got)
	}
	// The explicit "|Name" syntax still selects the IANA zone and shifts the
	// date across midnight.
	if got := expand("https://tv.example/archive?start=${(b)yyyy-MM-dd|CET}"); got != "2026-08-01" {
		t.Fatalf("named zone formatter = %q, want 2026-08-01", got)
	}
}

func TestCatchupIANAZoneFollowsDST(t *testing.T) {
	const tmpl = "https://tv.example/archive?start=${(b)yyyy-MM-dd:HH-mm|America/New_York}"
	cases := []struct {
		name  string
		start time.Time
		want  string
	}{
		{"winter", time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC), "2026-01-15:07-00"},
		{"summer", time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC), "2026-07-15:08-00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := expandCatchupURL(tmpl, tc.start, tc.start.Add(time.Hour), tc.start)
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			if got := u.Query().Get("start"); got != tc.want {
				t.Errorf("start = %q, want %q (raw %q)", got, tc.want, raw)
			}
		})
	}
}
