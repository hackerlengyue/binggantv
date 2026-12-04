package epg

import (
	"context"
	"errors"
	"html"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
)

var errXMLTVResponse = errors.New("DIYP endpoint returned XMLTV")

// JSON schedules are per-channel responses with a smaller byte budget than XMLTV feeds.
// Reuse the XMLTV title, identifier and timestamp limits, and bound JSON descriptions
// separately from XMLTV's long-description allowance for full guides.
const maxJSONProgrammeDescBytes = 64 << 10

func cloneProgrammeText(text string, limit int) string {
	return strings.Clone(truncateUTF8Octets(strings.TrimSpace(text), limit))
}

func jsonProgrammeTime(value ojson.Result) string {
	text := strings.TrimSpace(jsonString(value))
	if len(text) > maxXMLTVTimestampBytes {
		return ""
	}
	return text
}

func decodeDIYPText(value ojson.Result, limit int) string {
	// Leave room for entities to contract without copying a large field to unescape it.
	text := truncateUTF8Octets(strings.TrimSpace(jsonString(value)), 8*limit)
	return cloneProgrammeText(html.UnescapeString(text), limit)
}

// ParseDIYP parses a DIYP response in the local time zone.
func ParseDIYP(body []byte, dateHint string) ([]Programme, error) {
	return parseDIYP(body, dateHint, time.Local)
}

func parseDIYP(body []byte, dateHint string, zone *time.Location) ([]Programme, error) {
	if zone == nil {
		zone = time.Local
	}
	if hasLeadingByte(body, '<') {
		return nil, errXMLTVResponse
	}
	doc, items, err := programmeJSON(body, "DIYP", "epg_data")
	if err != nil {
		return nil, err
	}
	channelName := cloneProgrammeText(jsonString(doc.Get("channel_name")), maxXMLTVChannelIDBytes)
	date := parseCivilDate(jsonProgrammeTime(doc.Get("date")))
	if !date.valid {
		date = parseCivilDate(dateHint)
	}
	hasDate := date.valid
	var programs []Programme
	var rowCount int
	var capErr error
	var previousStop time.Time
	items.ForEach(func(_, row ojson.Result) bool {
		rowCount++
		if rowCount > maxParsedProgrammes {
			capErr = errTooManyProgrammes
			return false
		}
		if !row.IsObject() {
			return true
		}
		day := date
		if raw := jsonProgrammeTime(row.Get("date")); raw != "" {
			if itemDate := parseCivilDate(raw); itemDate.valid {
				day = itemDate
			}
		}
		if !day.valid {
			return true
		}
		hasDate = true
		startRaw := jsonProgrammeTime(row.Get("start"))
		stopRaw := jsonProgrammeTime(row.Get("end"))
		startClock, okStart := clockSeconds(startRaw)
		stopClock, okStop := clockSeconds(stopRaw)
		if !okStart || !okStop {
			return true
		}
		start := atClock(day, startClock, zone, previousStop)
		stop := atStopClock(day, stopClock, zone, start)
		if stopClock < startClock && !stop.After(start) {
			stop = atClock(day.nextDay(), stopClock, zone)
		}
		if stop.Before(start) {
			return true
		}
		programs = append(programs, Programme{
			StartRaw: strings.Clone(startRaw), StopRaw: strings.Clone(stopRaw), Start: start, Stop: stop,
			ChannelName: channelName,
			Title:       decodeDIYPText(row.Get("title"), maxProgrammeTitleBytes),
			Desc:        decodeDIYPText(row.Get("desc"), maxJSONProgrammeDescBytes),
		})
		previousStop = stop
		return true
	})
	if capErr != nil {
		return nil, capErr
	}
	if rowCount > 0 && !hasDate {
		return nil, errors.New("DIYP EPG response has no usable date")
	}
	if rowCount > 0 && len(programs) == 0 {
		return nil, errors.New("DIYP EPG response contains no valid programmes")
	}
	sortProgrammes(programs)
	return programs, nil
}

type civilDate struct {
	year  int
	month time.Month
	day   int
	valid bool
}

func parseCivilDate(raw string) civilDate {
	t, err := time.Parse(time.DateOnly, strings.TrimSpace(raw))
	if err != nil {
		return civilDate{}
	}
	return civilDate{year: t.Year(), month: t.Month(), day: t.Day(), valid: true}
}

func (d civilDate) nextDay() civilDate {
	t := time.Date(d.year, d.month, d.day+1, 0, 0, 0, 0, time.UTC)
	return civilDate{year: t.Year(), month: t.Month(), day: t.Day(), valid: true}
}

func clockSeconds(raw string) (int, bool) {
	clock := strings.TrimSpace(raw)
	if clock == "24:00" || clock == "24:00:00" {
		return 86400, true
	}
	hourText, rest, found := strings.Cut(clock, ":")
	if !found {
		return 0, false
	}
	minuteText, secondText, hasSeconds := strings.Cut(rest, ":")
	hour, ok := parseClockPart(hourText, 1, 2, 23)
	if !ok {
		return 0, false
	}
	minute, ok := parseClockPart(minuteText, 2, 2, 59)
	if !ok {
		return 0, false
	}
	second := 0
	if hasSeconds {
		second, ok = parseClockPart(secondText, 2, 2, 59)
		if !ok {
			return 0, false
		}
	}
	return hour*3600 + minute*60 + second, true
}

func parseClockPart(s string, minLen, maxLen, maxVal int) (int, bool) {
	if len(s) < minLen || len(s) > maxLen {
		return 0, false
	}
	val := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		val = val*10 + int(s[i]-'0')
	}
	if val > maxVal {
		return 0, false
	}
	return val, true
}

func atClock(day civilDate, seconds int, zone *time.Location, after ...time.Time) time.Time {
	return resolveClock(day, seconds, zone, after, false)
}

// atStopClock resolves a programme's stop time. When a DST fall-back repeats
// the stop's wall clock and the plain resolution lands exactly on start, the
// programme would collapse to zero length; a repeated wall clock always has a
// later occurrence, so that one is used instead. The resolved stop then becomes
// the next row's previousStop, which disambiguates a following start that shares
// the same repeated wall clock.
func atStopClock(day civilDate, seconds int, zone *time.Location, start time.Time) time.Time {
	return resolveClock(day, seconds, zone, []time.Time{start}, true)
}

// resolveClock maps a wall clock on day to an instant in zone. In a spring
// forward gap the clock is moved past the gap. In a fall-back repeated clock
// every occurrence is ranked explicitly: a stop prefers the earliest occurrence
// strictly after the preceding boundary (so 02:30 -> 02:30 always spans both
// occurrences and keeps a real duration), while a start prefers the earliest
// occurrence at or after it. time.Date may seed either occurrence, so the seed
// never decides the result.
func resolveClock(day civilDate, seconds int, zone *time.Location, after []time.Time, preferAfter bool) time.Time {
	hour, minute, second := seconds/3600, seconds/60%60, seconds%60
	candidate := time.Date(day.year, day.month, day.day, hour, minute, second, 0, zone)
	if zone == time.UTC {
		return candidate
	}
	wall := time.Date(day.year, day.month, day.day, hour, minute, second, 0, time.UTC)
	_, offset := candidate.Zone()
	delta := wall.Unix() - (candidate.Unix() + int64(offset))
	if delta != 0 {
		// Go may place a clock in a spring-forward gap before the transition.
		// Move it forward by the gap so its minute and second are preserved.
		if delta > 0 {
			candidate = candidate.Add(time.Duration(delta) * time.Second)
		}
		return candidate
	}
	before, end := candidate.ZoneBounds()
	var threshold time.Time
	if len(after) != 0 {
		threshold = after[0]
	}
	if !before.IsZero() {
		before = before.Add(-time.Second)
	}
	var occurrences [3]time.Time
	occurrences[0] = candidate
	count := 1
	for _, neighbor := range [2]time.Time{before, end} {
		if neighbor.IsZero() {
			continue
		}
		_, otherOffset := neighbor.Zone()
		other := wall.Add(-time.Duration(otherOffset) * time.Second).In(zone)
		if _, actual := other.Zone(); actual != otherOffset {
			continue
		}
		duplicate := false
		for i := 0; i < count; i++ {
			if occurrences[i].Equal(other) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			occurrences[count] = other
			count++
		}
	}
	earliest := func() time.Time {
		best := occurrences[0]
		for i := 1; i < count; i++ {
			if occurrences[i].Before(best) {
				best = occurrences[i]
			}
		}
		return best
	}
	if threshold.IsZero() {
		return earliest()
	}
	if preferAfter {
		// Stops first prefer the earliest occurrence strictly later than the
		// preceding boundary (so 01:30 -> 01:30 at the first occurrence spans
		// the full repeated hour). When no strictly later occurrence exists
		// (for example, an equal-start-stop row already starting at the second
		// occurrence), prefer an occurrence equal to start before falling back
		// to an earlier one so valid zero-length rows are retained instead of
		// dropped.
		best, found := time.Time{}, false
		for i := 0; i < count; i++ {
			if o := occurrences[i]; o.After(threshold) && (!found || o.Before(best)) {
				best, found = o, true
			}
		}
		if found {
			return best
		}
		for i := 0; i < count; i++ {
			if o := occurrences[i]; o.Equal(threshold) {
				return o
			}
		}
		return earliest()
	}
	// Starts prefer the earliest occurrence at or after the previous stop.
	best, found := time.Time{}, false
	for i := 0; i < count; i++ {
		if o := occurrences[i]; !o.Before(threshold) && (!found || o.Before(best)) {
			best, found = o, true
		}
	}
	if found {
		return best
	}
	return earliest()
}

// FetchDIYP requests a channel's schedule for the calendar day in date's location.
func FetchDIYP(ctx context.Context, client *http.Client, baseURL, channelName string, date time.Time, headers map[string]string) ([]Programme, error) {
	endpoint, err := parseEndpoint(baseURL)
	if err != nil {
		return nil, err
	}
	query := endpoint.Query()
	dateHint := date.Format(time.DateOnly)
	query.Set("ch", channelName)
	query.Set("date", dateHint)
	endpoint.RawQuery = query.Encode()
	body, err := fetchJSON(ctx, client, endpoint, headers)
	if err != nil {
		return nil, err
	}
	programs, err := parseDIYP(body, dateHint, date.Location())
	channelName = cloneProgrammeText(channelName, maxXMLTVChannelIDBytes)
	for i := range programs {
		if programs[i].ChannelName == "" {
			programs[i].ChannelName = channelName
		}
	}
	return programs, err
}
