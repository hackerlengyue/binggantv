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
