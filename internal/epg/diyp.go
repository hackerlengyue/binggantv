package epg

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
)

var errXMLTVResponse = errors.New("DIYP endpoint returned XMLTV")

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
	channelName := strings.TrimSpace(jsonString(doc.Get("channel_name")))
	date := parseCivilDate(jsonString(doc.Get("date")))
	if !date.valid {
		date = parseCivilDate(dateHint)
	}
	hasDate := date.valid
	var programs []Programme
	var rowCount int
	var capErr error
	items.ForEach(func(_, row ojson.Result) bool {
		rowCount++
		if !row.IsObject() {
			return true
		}
		day := date
		if raw := strings.TrimSpace(jsonString(row.Get("date"))); raw != "" {
			if itemDate := parseCivilDate(raw); itemDate.valid {
				day = itemDate
			}
		}
		if !day.valid {
			return true
		}
		hasDate = true
		startRaw := strings.TrimSpace(jsonString(row.Get("start")))
		stopRaw := strings.TrimSpace(jsonString(row.Get("end")))
		startClock, okStart := clockSeconds(startRaw)
		stopClock, okStop := clockSeconds(stopRaw)
		if !okStart || !okStop {
			return true
		}
		endDay := day
		if stopClock < startClock {
			endDay = endDay.nextDay()
		}
		start := atClock(day, startClock, zone)
		stop := atClock(endDay, stopClock, zone)
		if stop.Before(start) {
			return true
		}
		if len(programs) >= maxParsedProgrammes {
			capErr = errTooManyProgrammes
			return false
		}
		programs = append(programs, Programme{
			StartRaw: startRaw, StopRaw: stopRaw, Start: start, Stop: stop,
			ChannelName: channelName, Title: strings.TrimSpace(jsonString(row.Get("title"))),
			Desc: strings.TrimSpace(jsonString(row.Get("desc"))),
		})
		return true
	})
	if capErr != nil {
		return nil, capErr
	}
	if rowCount > 0 && !hasDate {
		return nil, errors.New("DIYP EPG response has no usable date")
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
	parts := strings.Split(clock, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return 0, false
	}
	hour, ok := parseClockPart(parts[0], 1, 2, 23)
	if !ok {
		return 0, false
	}
	minute, ok := parseClockPart(parts[1], 2, 2, 59)
	if !ok {
		return 0, false
	}
	second := 0
	if len(parts) == 3 {
		second, ok = parseClockPart(parts[2], 2, 2, 59)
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

func atClock(day civilDate, seconds int, zone *time.Location) time.Time {
	if seconds == 86400 {
		next := day.nextDay()
		return time.Date(next.year, next.month, next.day, 0, 0, 0, 0, zone)
	}
	return time.Date(day.year, day.month, day.day, seconds/3600, seconds/60%60, seconds%60, 0, zone)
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
	for i := range programs {
		if programs[i].ChannelName == "" {
			programs[i].ChannelName = channelName
		}
	}
	return programs, err
}
