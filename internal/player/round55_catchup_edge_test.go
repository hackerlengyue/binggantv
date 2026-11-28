package player

import (
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"kankan/internal/model"
)

// Round55 catchup edge tests: Java quoted literals, strftime %s, URL encoding
// of expanded tokens, protocol-relative templates, and append-mode merging.

func TestRound55CatchupJavaQuotedLiterals(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 30, 9, 0, time.UTC)
	tests := []struct {
		spec string
		want string
	}{
		{"yyyy-MM-dd'T'HH:mm:ss'Z'", "2026-05-10T14:30:09Z"},
		{"HH'时'mm", "14时30"},
		{"'yyyy'HH", "yyyy14"},
		{"yyyy'T", "2026T"},
		{"HH:mm:ss'Z':utc", "14:30:09Z"},
	}
	for _, test := range tests {
		if got := formatCatchupTimeToken(test.spec, start); got != test.want {
			t.Errorf("formatCatchupTimeToken(%q) = %q, want %q", test.spec, got, test.want)
		}
	}
}

func TestRound55CatchupStrftimeEpochSeconds(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	ch := model.Channel{
		model.KeyURL:           "http://tv.example/live/1.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?start=${(b)%s}&end=${(e)%s}&stamp=${(b)%Y%m%d%H%M%S}",
	}
	got, ok := BuildCatchupURL(ch, "", "", start, end, false)
	want := "http://tv.example/live/1.m3u8?start=1778421600&end=1778425200&stamp=20260510140000"
	if !ok || got != want {
		t.Fatalf("strftime epoch template: ok=%v url=%q want %q", ok, got, want)
	}
}

func TestRound55CatchupSpaceEncodedInToken(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 0, 0, 0, time.UTC)
	ch := model.Channel{
		model.KeyURL:           "http://tv.example/live/1.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?t=${(b)yyyy-MM-dd HH:mm:ss}",
	}
	got, ok := BuildCatchupURL(ch, "", "", start, start.Add(time.Hour), false)
	if !ok {
		t.Fatalf("space in time spec disabled catchup: %q", got)
	}
	if !strings.Contains(got, "t=2026-05-10%2014:00:00") || strings.ContainsAny(got, " \t") {
		t.Fatalf("space not percent-encoded: %q", got)
	}
}

func TestRound55CatchupProtocolRelativeTemplate(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 0, 0, 0, time.UTC)
	ch := model.Channel{
		model.KeyURL:           "https://tv.example/live/1.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "//cdn.example/ts.m3u8?utc={utc}",
	}
	got, ok := BuildCatchupURL(ch, "", "", start, start.Add(time.Hour), false)
	if !ok || !strings.HasPrefix(got, "https://cdn.example/ts.m3u8?utc=") {
		t.Fatalf("protocol-relative template not resolved: ok=%v url=%q", ok, got)
	}
}

func TestRound55CatchupAppendMergesExistingQuery(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 0, 0, 0, time.UTC)
	end := start.Add(90 * time.Minute)

	// Relative path suffix appends to the path; a query suffix merges with
	// the base query instead of adding a second "?".
	ch := model.Channel{
		model.KeyURL:           "http://tv.example/live/1.m3u8?token=abc",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?utc={utc}&utcend={utcend}",
	}
	got, ok := BuildCatchupURL(ch, "", "", start, end, false)
	want := "http://tv.example/live/1.m3u8?token=abc&utc=1778421600&utcend=1778427000"
	if !ok || got != want {
		t.Fatalf("append merge: ok=%v url=%q want %q", ok, got, want)
	}

	// An absolute template ignores the channel URL entirely.
	chAbs := model.Channel{
		model.KeyURL:           "http://tv.example/live/1.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "http://archive.example/vod.m3u8?utc={utc}",
	}
	gotAbs, okAbs := BuildCatchupURL(chAbs, "", "", start, end, false)
	if !okAbs || !strings.HasPrefix(gotAbs, "http://archive.example/vod.m3u8?utc=") ||
		strings.Contains(gotAbs, "tv.example") {
		t.Fatalf("absolute append template: ok=%v url=%q", okAbs, gotAbs)
	}
}

func TestRound55CatchupShortDurationClamped(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 0, 0, 0, time.UTC)
	ch := model.Channel{
		model.KeyURL:           "http://tv.example/live/1.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?d=${duration}&m=${duration_min}",
	}
	got, ok := BuildCatchupURL(ch, "", "", start, start.Add(5*time.Second), false)
	if !ok || !strings.HasSuffix(got, "d=60&m=1") {
		t.Fatalf("duration below one minute not clamped: ok=%v url=%q", ok, got)
	}
}

func TestRound55CatchupPLTVMixedCaseRewrite(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	ch := model.Channel{
		model.KeyURL:     "http://tv.example/pltv/888/1/index.m3u8",
		model.KeyCatchup: "default",
	}
	if !SupportsCatchup(ch, "", "") {
		t.Fatal("mixed-case PLTV path not detected")
	}
	got, ok := BuildCatchupURL(ch, "", "", start, end, true)
	if !ok || !strings.HasPrefix(got, "http://tv.example/TVOD/888/1/index.m3u8?playseek=20260510140000-20260510150000") {
		t.Fatalf("mixed-case PLTV rewrite: ok=%v url=%q", ok, got)
	}
}

func TestRound55CatchupFormattingSinglePass(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 30, 9, 123000000, time.UTC)
	epoch := strconv.FormatInt(start.Unix(), 10)
	rawTests := []struct {
		spec string
		want string
	}{
		// A doubled apostrophe is a literal quote both inside and outside a
		// Java quoted run.
		{"HH''mm", "14'30"},
		{"'HH''mm'", "HH'mm"},
		// Quoted text must never be reinterpreted through Go's reference layout.
		{"yyyy'-2006'", "2026-2006"},
		{"'2006'", "2006"},
		{"'yyyy'", "yyyy"},
		{"'Jan'-'Mon'", "Jan-Mon"},
		// Unquoted Go reference layouts, RFC3339 Z07:00, and fractional seconds keep working.
		{"20060102150405", "20260510143009"},
		{"2006-01-02T15:04:05Z07:00", "2026-05-10T14:30:09Z"},
		{"2006-01-02T15:04:05.000", "2026-05-10T14:30:09.123"},
		{"ss.000", "09.123"},
		{"yyyy-MM-dd'T'HH:mm:ss.000'Z'", "2026-05-10T14:30:09.123Z"},
		// %s expands only outside quotes, and %% yields a literal percent.
		{"%s", epoch},
		{"%%s", "%s"},
		{"'%s'", "%s"},
		{"'%%s'", "%%s"},
		{"%Y-%m-%dT%H:%M:%S", "2026-05-10T14:30:09"},
		{"yyyy-MM-dd'T'HH:mm:ss", "2026-05-10T14:30:09"},
		{"'literal'%Y", "literal2026"},
	}
	for _, test := range rawTests {
		if got := formatCatchupSpec(test.spec, start); got != test.want {
			t.Errorf("formatCatchupSpec(%q) = %q, want %q", test.spec, got, test.want)
		}
	}
	urlTokenTests := []struct {
		spec string
		want string
	}{
		{"20060102150405", "20260510143009"},
		{"ss.000", "09.123"},
		{"%%s", "%25s"},
		{"'%s'", "%25s"},
		{"'%%s'", "%25%25s"},
		{"yyyy-MM-dd HH:mm:ss", "2026-05-10%2014:30:09"},
	}
	for _, test := range urlTokenTests {
		if got := formatCatchupTimeToken(test.spec, start); got != test.want {
			t.Errorf("formatCatchupTimeToken(%q) = %q, want %q", test.spec, got, test.want)
		}
	}
}

func TestRound55CatchupQuotedLiteralsThroughTemplateExpansion(t *testing.T) {
	start := time.Date(2026, 5, 10, 14, 30, 9, 123000000, time.UTC)
	epoch := strconv.FormatInt(start.Unix(), 10)
	ch := model.Channel{
		model.KeyURL:     "http://tv.example/live/1.m3u8",
		model.KeyCatchup: "append",
		model.KeyCatchupSource: "?q=${(b)HH''mm}&lit=${(b)yyyy'-2006'}&esc=${(b)%%s}" +
			"&quoted=${(b)'%s'}&epoch=${(b)%s}&go=${(b)20060102150405}&ms=${(b)ss.000}",
	}
	got, ok := BuildCatchupURL(ch, "", "", start, start.Add(time.Hour), false)
	want := "http://tv.example/live/1.m3u8?q=14'30&lit=2026-2006&esc=%25s&quoted=%25s&epoch=" + epoch + "&go=20260510143009&ms=09.123"
	if !ok || got != want {
		t.Fatalf("quoted/escaped template: ok=%v url=%q want %q", ok, got, want)
	}
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", got, err)
	}
	q, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		t.Fatalf("url.ParseQuery(%q): %v", parsed.RawQuery, err)
	}
	if q.Get("esc") != "%s" || q.Get("quoted") != "%s" {
		t.Fatalf("decoded query params = esc:%q quoted:%q, want %%s", q.Get("esc"), q.Get("quoted"))
	}

	// Literal %s inside a path segment must remain a valid URL and decode back to /archive/%s.ts.
	chPath := model.Channel{
		model.KeyURL:           "http://tv.example/live/1.m3u8",
		model.KeyCatchup:       "default",
		model.KeyCatchupSource: "http://tv.example/archive/${(b)%%s}.ts",
	}
	gotPath, okPath := BuildCatchupURL(chPath, "", "", start, start.Add(time.Hour), false)
	if !okPath || gotPath != "http://tv.example/archive/%25s.ts" {
		t.Fatalf("path literal percent template: ok=%v url=%q", okPath, gotPath)
	}
	parsedPath, err := url.Parse(gotPath)
	if err != nil || parsedPath.Path != "/archive/%s.ts" {
		t.Fatalf("parsed path = %q err=%v, want /archive/%%s.ts", parsedPath.Path, err)
	}

	// Query values with +0800 (%z / Z07:00), &, =, and # must stay intact when parsed.
	cst := time.FixedZone("CST", 8*3600)
	startCST := time.Date(2026, 5, 10, 22, 30, 9, 0, cst)
	chQuery := model.Channel{
		model.KeyURL:           "http://tv.example/live/1.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?tz=${(b)%z}&rfc=${(b)2006-01-02T15:04:05Z07:00}&mix=${(b)'a&b=1#frag'}",
	}
	gotQuery, okQuery := BuildCatchupURL(chQuery, "", "", startCST, startCST.Add(time.Hour), false)
	if !okQuery {
		t.Fatalf("BuildCatchupURL query escaping failed: %q", gotQuery)
	}
	parsedQ, err := url.Parse(gotQuery)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", gotQuery, err)
	}
	if parsedQ.Fragment != "" {
		t.Fatalf("quoted '#' leaked into URL fragment: %q (url=%q)", parsedQ.Fragment, gotQuery)
	}
	vals, err := url.ParseQuery(parsedQ.RawQuery)
	if err != nil {
		t.Fatalf("url.ParseQuery(%q): %v", parsedQ.RawQuery, err)
	}
	if vals.Get("tz") != "+0800" {
		t.Fatalf("tz = %q, want +0800 (url=%q)", vals.Get("tz"), gotQuery)
	}
	if vals.Get("rfc") != "2026-05-10T22:30:09+08:00" {
		t.Fatalf("rfc = %q, want 2026-05-10T22:30:09+08:00 (url=%q)", vals.Get("rfc"), gotQuery)
	}
	if vals.Get("mix") != "a&b=1#frag" || vals.Has("b") {
		t.Fatalf("mix = %q vals=%v, want a&b=1#frag without split param", vals.Get("mix"), vals)
	}

	// Path values containing '?' or '#' must not bleed into query/fragment.
	chPathMeta := model.Channel{
		model.KeyURL:           "http://tv.example/live/1.m3u8",
		model.KeyCatchup:       "default",
		model.KeyCatchupSource: "http://tv.example/archive/${(b)'a?b#c'}.ts",
	}
	gotPathMeta, okPathMeta := BuildCatchupURL(chPathMeta, "", "", start, start.Add(time.Hour), false)
	if !okPathMeta {
		t.Fatalf("path meta escaping failed: %q", gotPathMeta)
	}
	if pm, err := url.Parse(gotPathMeta); err != nil || pm.Path != "/archive/a?b#c.ts" || pm.RawQuery != "" || pm.Fragment != "" {
		t.Fatalf("path meta parsed = path:%q query:%q frag:%q err=%v", pm.Path, pm.RawQuery, pm.Fragment, err)
	}

	// Earlier placeholders containing '#' or ';' must not corrupt the URL context
	// of subsequent placeholders, and semicolons in query values must be escaped.
	chOrder := model.Channel{
		model.KeyURL:           "http://tv.example/live/1.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?tag=${(b)'a#b;c'}&tz=${(e)%z}",
	}
	gotOrder, okOrder := BuildCatchupURL(chOrder, "", "", startCST, startCST.Add(time.Hour), false)
	if !okOrder {
		t.Fatalf("multi-placeholder context escaping failed: %q", gotOrder)
	}
	po, err := url.Parse(gotOrder)
	if err != nil || po.Fragment != "" {
		t.Fatalf("multi-placeholder url.Parse(%q): frag=%q err=%v", gotOrder, po.Fragment, err)
	}
	qo, err := url.ParseQuery(po.RawQuery)
	if err != nil {
		t.Fatalf("multi-placeholder url.ParseQuery(%q): %v", po.RawQuery, err)
	}
	if qo.Get("tag") != "a#b;c" || qo.Get("tz") != "+0800" {
		t.Fatalf("multi-placeholder query = tag:%q tz:%q (url=%q)", qo.Get("tag"), qo.Get("tz"), gotOrder)
	}

	// Earlier path placeholder containing '?' must not switch a later path placeholder into query mode.
	chPathOrder := model.Channel{
		model.KeyURL:           "http://tv.example/live/1.m3u8",
		model.KeyCatchup:       "default",
		model.KeyCatchupSource: "http://tv.example/archive/${(b)'a?b'}/${(e)'c?d'}.ts",
	}
	gotPathOrder, okPathOrder := BuildCatchupURL(chPathOrder, "", "", start, start.Add(time.Hour), false)
	if !okPathOrder {
		t.Fatalf("path-order escaping failed: %q", gotPathOrder)
	}
	ppo, err := url.Parse(gotPathOrder)
	if err != nil || ppo.Path != "/archive/a?b/c?d.ts" || ppo.RawQuery != "" {
		t.Fatalf("path-order parsed = path:%q query:%q err=%v", ppo.Path, ppo.RawQuery, err)
	}
}
