package epg

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
)

// ParseXtreamEPG parses the Xtream get_simple_data_table response.
func ParseXtreamEPG(body []byte) ([]Programme, error) {
	_, items, err := programmeJSON(body, "Xtream", "epg_listings")
	if err != nil {
		return nil, err
	}
	var programs []Programme
	var capErr error
	items.ForEach(func(_, row ojson.Result) bool {
		if !row.IsObject() {
			return true
		}
		startRaw := strings.TrimSpace(jsonString(row.Get("start")))
		stopRaw := strings.TrimSpace(jsonString(row.Get("end")))
		startUnix := strings.TrimSpace(jsonString(row.Get("start_timestamp")))
		stopUnix := strings.TrimSpace(jsonString(row.Get("stop_timestamp")))
		start, stop := xtreamTime(startUnix, startRaw), xtreamTime(stopUnix, stopRaw)
		if start.IsZero() || stop.IsZero() || stop.Before(start) {
			return true
		}
		if startRaw == "" {
			startRaw = startUnix
		}
		if stopRaw == "" {
			stopRaw = stopUnix
		}
		id := strings.TrimSpace(jsonString(row.Get("channel_id")))
		if id == "" {
			id = strings.TrimSpace(jsonString(row.Get("stream_id")))
		}
		if len(programs) >= maxParsedProgrammes {
			capErr = errTooManyProgrammes
			return false
		}
		programs = append(programs, Programme{
			StartRaw: startRaw, StopRaw: stopRaw, Start: start, Stop: stop, ChannelID: id,
			ChannelName: strings.TrimSpace(jsonString(row.Get("channel_name"))),
			Title:       decodeXtreamText(jsonString(row.Get("title"))), Desc: decodeXtreamText(jsonString(row.Get("description"))),
		})
		return true
	})
	if capErr != nil {
		return nil, capErr
	}
	sortProgrammes(programs)
	return programs, nil
}

var (
	strictBase64    = base64.StdEncoding.Strict()
	strictRawBase64 = base64.RawStdEncoding.Strict()
)

func decodeXtreamText(text string) string {
	trimmed := strings.TrimSpace(strings.ToValidUTF8(text, "\uFFFD"))
	if trimmed == "" {
		return ""
	}
	decoded, err := strictBase64.DecodeString(trimmed)
	if err != nil && !strings.Contains(trimmed, "=") {
		decoded, err = strictRawBase64.DecodeString(trimmed)
	}
	if err != nil || len(decoded) == 0 || !utf8.Valid(decoded) {
		return trimmed
	}
	value := string(decoded)
	for _, r := range value {
		if !unicode.IsPrint(r) && !unicode.IsSpace(r) {
			return trimmed
		}
	}
	return strings.TrimSpace(value)
}

func xtreamTime(timestamp, clock string) time.Time {
	// Accept both string and number JSON representations, including fractional seconds.
	ts := strings.TrimSpace(timestamp)
	if ts != "" && !strings.ContainsAny(ts, "_xXpP") {
		if parsed, err := strconv.ParseFloat(ts, 64); err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0) && parsed > 0 && parsed < 253402300800 {
			seconds, fraction := math.Modf(parsed)
			return time.Unix(int64(seconds), int64(math.Round(fraction*float64(time.Second)))).Local()
		}
	}
	clock = strings.TrimSpace(clock)
	if clock == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano, "2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05 -07:00",
		"2006-01-02 15:04:05 -0700", time.DateTime, "2006-01-02 15:04",
	} {
		if t, err := time.ParseInLocation(layout, clock, time.Local); err == nil {
			return t
		}
	}
	t, _ := parseXMLTVTime(clock)
	return t
}

func wrapBareIPv6Endpoint(raw string) string {
	if strings.HasPrefix(raw, "[") || !strings.Contains(raw, ":") {
		return raw
	}
	hostPart, rest := raw, ""
	if idx := strings.IndexAny(raw, "/?#"); idx >= 0 {
		hostPart, rest = raw[:idx], raw[idx:]
	}
	candidate := hostPart
	if strings.Contains(candidate, "%25") {
		candidate = strings.Replace(candidate, "%25", "%", 1)
	}
	if addr, err := netip.ParseAddr(candidate); err == nil && addr.Is6() {
		return "[" + strings.Replace(addr.String(), "%", "%25", 1) + "]" + rest
	}
	return raw
}

func hasExplicitSchemePrefix(raw string) bool {
	idx := strings.Index(raw, "://")
	if idx <= 0 {
		return false
	}
	scheme := raw[:idx]
	if !isASCIIAlpha(scheme[0]) {
		return false
	}
	for i := 1; i < len(scheme); i++ {
		c := scheme[i]
		if !isASCIIAlpha(c) && !(c >= '0' && c <= '9') && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// FetchXtreamEPG requests the programme schedule for a stream ID.
func FetchXtreamEPG(ctx context.Context, client *http.Client, serverURL, username, password, streamID string, headers map[string]string) ([]Programme, error) {
	serverURL, streamID = strings.TrimSpace(serverURL), strings.TrimSpace(streamID)
	if streamID == "" {
		return nil, errors.New("missing Xtream stream ID")
	}
	if serverURL != "" && !hasExplicitSchemePrefix(serverURL) {
		serverURL = "http://" + wrapBareIPv6Endpoint(serverURL)
	}
	endpoint, err := parseEndpoint(serverURL)
	if err != nil {
		return nil, err
	}
	escaped := strings.TrimRight(endpoint.EscapedPath(), "/")
	lastSeg := escaped
	if slash := strings.LastIndexByte(escaped, '/'); slash >= 0 {
		lastSeg = escaped[slash+1:]
	}
	decodedLastSeg, unescapeErr := url.PathUnescape(lastSeg)
	if unescapeErr != nil || !strings.EqualFold(decodedLastSeg, "player_api.php") {
		escaped += "/player_api.php"
	}
	endpoint.Path, _ = url.PathUnescape(escaped)
	if escaped != endpoint.Path {
		endpoint.RawPath = escaped
	} else {
		endpoint.RawPath = ""
	}
	query := endpoint.Query()
	if username != "" || !query.Has("username") {
		query.Set("username", username)
	}
	if password != "" || !query.Has("password") {
		query.Set("password", password)
	}
	query.Set("action", "get_simple_data_table")
	query.Set("stream_id", streamID)
	endpoint.RawQuery = query.Encode()

	body, err := fetchJSON(ctx, client, endpoint, headers)
	if err != nil {
		return nil, err
	}
	programs, err := ParseXtreamEPG(body)
	for i := range programs {
		if programs[i].ChannelID == "" {
			programs[i].ChannelID = streamID
		}
	}
	return programs, err
}
