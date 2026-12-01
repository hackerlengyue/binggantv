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
	return parseXtreamEPG(body, time.Local)
}

func parseXtreamEPG(body []byte, zone *time.Location) ([]Programme, error) {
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
		start := xtreamTimeInLocation(startUnix, startRaw, zone, time.Time{})
		stop := xtreamTimeInLocation(stopUnix, stopRaw, start.Location(), start)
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
	var scratch [128]byte
	dst := scratch[:]
	if size := strictRawBase64.DecodedLen(len(trimmed)); size > len(dst) {
		dst = make([]byte, size)
	}
	n, err := strictBase64.Decode(dst, []byte(trimmed))
	if err != nil && !strings.Contains(trimmed, "=") {
		n, err = strictRawBase64.Decode(dst, []byte(trimmed))
	}
	decoded := dst[:n]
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

func xtreamTimeInLocation(timestamp, clock string, fallback *time.Location, earliest time.Time) time.Time {
	// Accept both string and number JSON representations, including fractional seconds.
	var stamp time.Time
	ts := strings.TrimSpace(timestamp)
	if ts != "" && !strings.ContainsAny(ts, "_xXpP") {
		if parsed, err := strconv.ParseFloat(ts, 64); err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0) && parsed > 0 && parsed < 253402300800 {
			seconds, fraction := math.Modf(parsed)
			stamp = time.Unix(int64(seconds), int64(math.Round(fraction*float64(time.Second)))).In(fallback)
		}
	}
	clock = strings.TrimSpace(clock)
	if clock == "" {
		return stamp
	}
	for _, layout := range []string{
		time.RFC3339Nano, "2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05 -07:00",
		"2006-01-02 15:04:05 -0700",
	} {
		if t, err := time.Parse(layout, clock); err == nil {
			if !stamp.IsZero() {
				_, offset := t.Zone()
				return stamp.In(xmltvFixedZone(offset))
			}
			return t
		}
	}
	for _, layout := range []string{time.DateTime, "2006-01-02 15:04"} {
		if wall, err := time.Parse(layout, clock); err == nil {
			if stamp.IsZero() {
				// A naive clock can occur twice on a fall-back day. The
				// programme start disambiguates its end in the repeated hour.
				date := civilDate{year: wall.Year(), month: wall.Month(), day: wall.Day()}
				seconds := wall.Hour()*3600 + wall.Minute()*60 + wall.Second()
				fraction := time.Duration(wall.Nanosecond())
				return atClock(date, seconds, fallback, earliest.Add(-fraction)).Add(fraction)
			}
			// The epoch is authoritative for the instant. Interpret the naive
			// clock as UTC temporarily to recover the panel's wall offset.
			reference := stamp
			if layout != time.DateTime {
				reference = stamp.Truncate(time.Minute)
			}
			offset := wall.Unix() - reference.Unix()
			if offset > -24*3600 && offset < 24*3600 {
				return stamp.In(xmltvFixedZone(int(offset)))
			}
			return stamp
		}
	}
	if !stamp.IsZero() {
		return stamp
	}
	t, _ := parseXMLTVTime(clock)
	return t
}

// wrapBareIPv6Endpoint brackets a bare IPv6 host that carries no scheme, and truncates a
// bare host at its first path, query or fragment separator.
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

// bracketBareIPv6Host brackets an unbracketed IPv6 literal in the authority of a URL that
// already carries a scheme, preserving the full address in URLs such as
// `http://2001:db8::1/portal`. A numeric suffix after a zone ID is a port. An unzoned authority
// that is itself a valid IPv6 address needs brackets to specify a port.
func bracketBareIPv6Host(raw string) string {
	sep := strings.Index(raw, "://")
	if sep <= 0 {
		return raw
	}
	rest := raw[sep+3:]
	end := len(rest)
	if idx := strings.IndexAny(rest, "/?#"); idx >= 0 {
		end = idx
	}
	authority := rest[:end]
	userinfo, hostPort := "", authority
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		userinfo, hostPort = authority[:at+1], authority[at+1:]
	}
	if strings.HasPrefix(hostPort, "[") {
		return raw
	}
	addr, suffix, ok := splitBareIPv6HostPort(hostPort)
	if !ok {
		return raw
	}
	hostURL := url.URL{Host: "[" + addr.String() + "]" + suffix}
	return raw[:sep+3] + userinfo + strings.TrimPrefix(hostURL.String(), "//") + rest[end:]
}

// splitBareIPv6HostPort splits an unbracketed `ipv6` or `ipv6:port` authority remainder into
// the address and the trailing `:port` (empty when absent).
func splitBareIPv6HostPort(hostPort string) (netip.Addr, string, bool) {
	parse := func(raw string) (netip.Addr, bool) {
		if host, zone, ok := strings.Cut(raw, "%25"); ok && !strings.Contains(host, "%") {
			decoded, err := url.PathUnescape(zone)
			if err != nil {
				return netip.Addr{}, false
			}
			raw = host + "%" + decoded
		}
		addr, err := netip.ParseAddr(raw)
		return addr, err == nil && addr.Is6()
	}
	colon := strings.LastIndexByte(hostPort, ':')
	hasPortSuffix := colon > 0 && isASCIIDigits(hostPort[colon+1:])
	zone := strings.IndexByte(hostPort, '%')
	if !hasPortSuffix || zone < 0 || colon < zone {
		if addr, ok := parse(hostPort); ok {
			return addr, "", true
		}
	}
	if hasPortSuffix {
		if addr, ok := parse(hostPort[:colon]); ok {
			return addr, hostPort[colon:], true
		}
	}
	return netip.Addr{}, "", false
}

func isASCIIDigits(raw string) bool {
	if raw == "" {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return false
		}
	}
	return true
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
	if serverURL != "" {
		if hasExplicitSchemePrefix(serverURL) {
			serverURL = bracketBareIPv6Host(serverURL)
		} else {
			serverURL = "http://" + wrapBareIPv6Endpoint(serverURL)
		}
	}
	endpoint, err := parseEndpoint(serverURL)
	if err != nil {
		return nil, err
	}
	// A panel URL often points at one of the provider's player scripts rather than at the
	// portal root (`http://panel:8080/get.php`, `.../xmltv.php`). Strip that script before
	// appending the API endpoint so the request never becomes /get.php/player_api.php.
	escaped := strings.TrimRight(endpoint.EscapedPath(), "/")
	lastSlash := strings.LastIndexByte(escaped, '/')
	decodedLastSeg, unescapeErr := url.PathUnescape(escaped[lastSlash+1:])
	switch {
	case unescapeErr != nil:
		escaped += "/player_api.php"
	case strings.EqualFold(decodedLastSeg, "player_api.php"):
		// Already the API endpoint: keep it and its existing casing untouched.
	case lastSlash >= 0 && (strings.EqualFold(decodedLastSeg, "get.php") || strings.EqualFold(decodedLastSeg, "xmltv.php")):
		escaped = escaped[:lastSlash] + "/player_api.php"
	default:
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
