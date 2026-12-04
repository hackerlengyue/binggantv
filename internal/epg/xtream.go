package epg

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Xtream panel metadata may name IANA zones; keep them resolvable on every platform
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
)

// ParseXtreamEPG parses the Xtream get_simple_data_table response using time.Local
// for naive wall-clock timestamps.
func ParseXtreamEPG(body []byte) ([]Programme, error) {
	return ParseXtreamEPGInLocation(body, time.Local)
}

// ParseXtreamEPGInLocation parses the Xtream get_simple_data_table response,
// interpreting naive wall-clock timestamps in zone (defaulting to time.Local
// when zone is nil).
func ParseXtreamEPGInLocation(body []byte, zone *time.Location) ([]Programme, error) {
	return parseXtreamEPG(body, zone)
}

// ParseXtreamTimezone resolves an Xtream panel timezone descriptor (an IANA zone
// name such as "Asia/Shanghai", a fixed UTC offset such as "+08:00" or "UTC+8",
// or "UTC"/"GMT") to a *time.Location. Returns nil when raw is empty or invalid.
func ParseXtreamTimezone(raw string) *time.Location {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "|") {
		s = strings.TrimSpace(s[1:])
	} else if strings.EqualFold(s, ":utc") || strings.EqualFold(s, ":gmt") || strings.EqualFold(s, ":z") {
		return time.UTC
	}
	if s == "" || len(s) > 64 || strings.EqualFold(s, "local") {
		return nil
	}
	switch strings.ToLower(s) {
	case "utc", "gmt", "z":
		return time.UTC
	}
	if offset, ok := parseXtreamTimezoneOffset(s); ok {
		if offset == 0 {
			return time.UTC
		}
		return xmltvFixedZone(offset)
	}
	hasLetter := false
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
			hasLetter = true
		case r >= '0' && r <= '9', r == '/', r == '_', r == '-', r == '+':
		default:
			return nil
		}
	}
	if !hasLetter {
		return nil
	}
	loc, err := time.LoadLocation(s)
	if err != nil {
		return nil
	}
	return loc
}

func parseXtreamTimezoneOffset(name string) (int, bool) {
	prefixed := len(name) >= 3 && (strings.EqualFold(name[:3], "UTC") || strings.EqualFold(name[:3], "GMT"))
	if prefixed {
		name = name[3:]
		if name == "" {
			return 0, true
		}
	}
	if len(name) < 2 || (name[0] != '+' && name[0] != '-') {
		return 0, false
	}
	sign := name[0]
	hours, minutes, hasColon := strings.Cut(name[1:], ":")
	if !prefixed && !hasColon {
		if len(hours) != 4 {
			return 0, false
		}
		hours, minutes = hours[:2], hours[2:]
	}
	if len(hours) == 0 || len(hours) > 2 || (!prefixed && len(hours) != 2) ||
		(hasColon && len(minutes) != 2) || !isASCIIDigits(hours) || (minutes != "" && !isASCIIDigits(minutes)) {
		return 0, false
	}
	h, errH := strconv.Atoi(hours)
	m := 0
	if minutes != "" {
		var errM error
		m, errM = strconv.Atoi(minutes)
		if errM != nil {
			return 0, false
		}
	}
	if errH != nil || m >= 60 || h > 14 || (h == 14 && m != 0) {
		return 0, false
	}
	offset := h*3600 + m*60
	if sign == '-' {
		offset = -offset
	}
	return offset, true
}

// xtreamRow is one listing held until every row has been read. sortStart and
// sortStop order the row against its channel-mates without applying a previous
// stop, so that ordering never depends on the panel's row order.
type xtreamRow struct {
	channelKey               string
	startUnix, stopUnix      string
	startRaw, stopRaw        string
	channelName, title, desc string
	sortStart, sortStop      time.Time
	startClockKnown          bool
	authoritativeStart       bool
	authoritativeStop        bool
}

func parseXtreamEPG(body []byte, zone *time.Location) ([]Programme, error) {
	if zone == nil {
		zone = time.Local
	}
	_, items, err := programmeJSON(body, "Xtream", "epg_listings")
	if err != nil {
		return nil, err
	}
	var (
		rows     []xtreamRow
		rawCount int
		capErr   error
	)
	items.ForEach(func(index, row ojson.Result) bool {
		if index.Int() >= maxParsedProgrammes {
			capErr = errTooManyProgrammes
			return false
		}
		rawCount++
		if !row.IsObject() {
			return true
		}
		startRaw := jsonProgrammeTime(row.Get("start"))
		stopRaw := jsonProgrammeTime(row.Get("end"))
		startUnix := jsonProgrammeTime(row.Get("start_timestamp"))
		stopUnix := jsonProgrammeTime(row.Get("stop_timestamp"))
		// Provisional resolution applies no preceding boundary: it only gives
		// the row a key that sorts chronologically within its channel. The
		// repeated-hour disambiguation runs later on the sorted rows.
		start, startClockKnown, authoritativeStart := xtreamTimeInLocation(startUnix, startRaw, zone, time.Time{}, false)
		stop, _, authoritativeStop := xtreamTimeInLocation(stopUnix, stopRaw, xtreamStopZone(start, zone), time.Time{}, true)
		if start.IsZero() || stop.IsZero() {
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
		rows = append(rows, xtreamRow{
			channelKey: cloneProgrammeText(id, maxXMLTVChannelIDBytes),
			startUnix:  startUnix, stopUnix: stopUnix,
			startRaw: strings.Clone(startRaw), stopRaw: strings.Clone(stopRaw),
			channelName: jsonString(row.Get("channel_name")),
			title:       jsonString(row.Get("title")),
			desc:        jsonString(row.Get("description")),
			sortStart:   start, sortStop: stop,
			startClockKnown: startClockKnown, authoritativeStart: authoritativeStart, authoritativeStop: authoritativeStop,
		})
		return true
	})
	if capErr != nil {
		return nil, capErr
	}
	// Resolve each channel in provisional start order. When a wall clock
	// repeats, an authoritative endpoint anchors the first occurrence before
	// a fully naive row uses that boundary to resolve the second occurrence.
	slices.SortStableFunc(rows, func(a, b xtreamRow) int {
		if c := strings.Compare(a.channelKey, b.channelKey); c != 0 {
			return c
		}
		if c := a.sortStart.Compare(b.sortStart); c != 0 {
			return c
		}
		aAnchored := a.authoritativeStart || a.authoritativeStop
		bAnchored := b.authoritativeStart || b.authoritativeStop
		if aAnchored != bAnchored {
			if aAnchored {
				return -1
			}
			return 1
		}
		return a.sortStop.Compare(b.sortStop)
	})
	programs := make([]Programme, 0, len(rows))
	previousStop := make(map[string]time.Time)
	for i, row := range rows {
		start, hasXtreamClock, _ := xtreamTimeInLocation(row.startUnix, row.startRaw, zone, previousStop[row.channelKey], false)
		stopZone := xtreamStopZone(start, zone)
		stop, _, authoritativeStop := xtreamTimeInLocation(row.stopUnix, row.stopRaw, stopZone, start, true)
		if !authoritativeStop && hasXtreamClock && stopZone == zone && i+1 < len(rows) {
			next := rows[i+1]
			if next.channelKey == row.channelKey {
				stop = xtreamStopWithNextStart(row.stopRaw, start, stop, next, zone)
			}
		}
		if start.IsZero() || stop.IsZero() || stop.Before(start) {
			continue
		}
		programs = append(programs, Programme{
			HasXtreamClock: hasXtreamClock,
			StartRaw:       row.startRaw, StopRaw: row.stopRaw, Start: start, Stop: stop,
			ChannelID:   row.channelKey,
			ChannelName: cloneProgrammeText(row.channelName, maxXMLTVChannelIDBytes),
			Title:       decodeXtreamText(row.title, maxProgrammeTitleBytes),
			Desc:        decodeXtreamText(row.desc, maxJSONProgrammeDescBytes),
		})
		previousStop[row.channelKey] = stop
	}
	if rawCount > 0 && len(programs) == 0 {
		return nil, errors.New("Xtream EPG response contains no valid programmes")
	}
	sortProgrammes(programs)
	return programs, nil
}

// xtreamStopZone picks the location a naive stop is resolved in. A start with
// an explicit offset, or a panel offset inferred from start_timestamp and the
// wall clock, carries the panel's fixed offset; when the viewer's zone does not
// share that offset at the start instant, resolving the naive stop in the
// viewer's zone can land before the start and drop a valid row. Such a start
// keeps its own offset instead. When both offsets agree, the DST-aware zone
// resolves the stop so a programme crossing a transition keeps its real length.
func xtreamStopZone(start time.Time, zone *time.Location) *time.Location {
	if zone == nil {
		zone = time.Local
	}
	if start.IsZero() {
		return zone
	}
	_, startOff := start.Zone()
	_, zoneOff := start.In(zone).Zone()
	if zoneOff != startOff {
		return start.Location()
	}
	return zone
}

// An authoritative start after the viewer's transition can show that the
// panel retained its offset. The next start can anchor the stop directly or
// carry its own wall clock and establish that the panel offset stayed fixed.
func xtreamStopWithNextStart(clock string, start, stop time.Time, next xtreamRow, zone *time.Location) time.Time {
	if !next.authoritativeStart || !next.sortStart.After(start) {
		return stop
	}
	_, transition := start.In(zone).ZoneBounds()
	if transition.IsZero() || next.sortStart.Before(transition) {
		return stop
	}
	_, offset := start.Zone()
	fixedStop, _, _ := xtreamTimeInLocation("", clock, xmltvFixedZone(offset), start, true)
	if stop.Before(transition) && fixedStop.Before(transition) {
		return stop
	}
	_, nextOffset := next.sortStart.Zone()
	_, viewerOffset := next.sortStart.In(zone).Zone()
	if fixedStop.Equal(next.sortStart) ||
		(next.startClockKnown && nextOffset == offset && nextOffset != viewerOffset && !fixedStop.After(next.sortStart)) {
		return fixedStop
	}
	return stop
}

var (
	strictBase64    = base64.StdEncoding.Strict()
	strictRawBase64 = base64.RawStdEncoding.Strict()
)

func decodeXtreamText(text string, limit int) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	// Decode complete base64 blocks with room for a rune past the output limit.
	encoded := trimmed[:min(len(trimmed), strictBase64.EncodedLen(limit+utf8.UTFMax))]
	var scratch [128]byte
	dst := scratch[:]
	if size := strictRawBase64.DecodedLen(len(encoded)); size > len(dst) {
		dst = make([]byte, size)
	}
	n, err := strictBase64.Decode(dst, []byte(encoded))
	if err != nil && !strings.Contains(encoded, "=") {
		n, err = strictRawBase64.Decode(dst, []byte(encoded))
	}
	if err != nil || n == 0 {
		return cloneProgrammeText(trimmed, limit)
	}
	value := string(dst[:n])
	if len(encoded) != len(trimmed) {
		value = truncateUTF8Octets(value, limit)
	}
	if !utf8.ValidString(value) {
		return cloneProgrammeText(trimmed, limit)
	}
	for _, r := range value {
		if !unicode.IsPrint(r) && !unicode.IsSpace(r) {
			return cloneProgrammeText(trimmed, limit)
		}
	}
	return cloneProgrammeText(value, limit)
}

// xtreamTimeInLocation resolves an Xtream start/stop pair. When the clock is a
// naive wall clock it is resolved in fallback; earliest is the preceding
// boundary on the same stream, and preferAfter selects the stop rule (first
// occurrence strictly after the start) instead of the start rule (first
// occurrence at or after the previous stop). The booleans report whether a
// panel wall clock is known and whether the instant is authoritative.
func xtreamTimeInLocation(timestamp, clock string, fallback *time.Location, earliest time.Time, preferAfter bool) (t time.Time, hasPanelClock, authoritative bool) {
	if fallback == nil {
		fallback = time.Local
	}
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
		return stamp, false, !stamp.IsZero()
	}
	for _, layout := range []string{
		time.RFC3339Nano, "2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05 -07:00",
		"2006-01-02 15:04:05 -0700",
	} {
		if t, err := time.Parse(layout, clock); err == nil {
			if !stamp.IsZero() {
				_, offset := t.Zone()
				return stamp.In(xmltvFixedZone(offset)), true, true
			}
			return t, true, true
		}
	}
	for _, layout := range []string{time.DateTime, "2006-01-02 15:04"} {
		if wall, err := time.Parse(layout, clock); err == nil {
			if stamp.IsZero() {
				// A naive clock can occur twice on a fall-back day. The
				// preceding boundary disambiguates the occurrence: a start
				// prefers the first occurrence at or after the previous stop,
				// while a stop prefers the first occurrence strictly after its
				// start, so a 01:30-01:30 programme spans the repeated hour
				// instead of collapsing to zero length.
				date := civilDate{year: wall.Year(), month: wall.Month(), day: wall.Day()}
				seconds := wall.Hour()*3600 + wall.Minute()*60 + wall.Second()
				fraction := time.Duration(wall.Nanosecond())
				threshold := earliest
				if !threshold.IsZero() {
					threshold = threshold.Add(-fraction)
				}
				return resolveClock(date, seconds, fallback, []time.Time{threshold}, preferAfter).Add(fraction), false, false
			}
			// The epoch is authoritative for the instant. Interpret the naive
			// clock as UTC temporarily to recover the panel's wall offset.
			reference := stamp
			if layout != time.DateTime {
				reference = stamp.Truncate(time.Minute)
			}
			offset := wall.Unix() - reference.Unix()
			if offset > -24*3600 && offset < 24*3600 {
				return stamp.In(xmltvFixedZone(int(offset))), true, true
			}
			return stamp, false, !stamp.IsZero()
		}
	}
	if !stamp.IsZero() {
		return stamp, false, !stamp.IsZero()
	}
	t, ok := parseXMLTVTime(clock)
	// The compact XMLTV form defaults to UTC when the clock has no zone.
	return t, ok && strings.TrimLeft(clock, "0123456789.") != "", ok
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

func normalizeXtreamServerURL(serverURL string) string {
	serverURL = strings.TrimSpace(serverURL)
	if serverURL == "" || hasExplicitSchemePrefix(serverURL) {
		return bracketBareIPv6Host(serverURL)
	}
	return "http://" + wrapBareIPv6Endpoint(serverURL)
}

// FetchXtreamEPG requests the programme schedule for a stream ID using time.Local
// for naive wall-clock timestamps. Headers must be scoped to serverURL by the caller.
func FetchXtreamEPG(ctx context.Context, client *http.Client, serverURL, username, password, streamID string, headers map[string]string) ([]Programme, error) {
	return FetchXtreamEPGInLocation(ctx, client, serverURL, username, password, streamID, headers, time.Local)
}

// FetchXtreamEPGInLocation requests the programme schedule for a stream ID and
// interprets naive wall-clock timestamps in zone (defaulting to time.Local when
// zone is nil). Headers must be scoped to serverURL by the caller.
func FetchXtreamEPGInLocation(ctx context.Context, client *http.Client, serverURL, username, password, streamID string, headers map[string]string, zone *time.Location) ([]Programme, error) {
	body, err := fetchXtreamEPGJSON(ctx, client, serverURL, username, password, streamID, headers)
	if err != nil {
		return nil, err
	}
	return parseXtreamEPGForStream(body, streamID, zone)
}

func xtreamPlayerAPIEndpoint(serverURL, username, password string) (*url.URL, error) {
	endpoint, err := parseEndpoint(normalizeXtreamServerURL(serverURL))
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
	endpoint.RawQuery = query.Encode()
	return endpoint, nil
}

func fetchXtreamEPGJSON(ctx context.Context, client *http.Client, serverURL, username, password, streamID string, headers map[string]string) ([]byte, error) {
	streamID = strings.TrimSpace(streamID)
	if streamID == "" {
		return nil, errors.New("missing Xtream stream ID")
	}
	endpoint, err := xtreamPlayerAPIEndpoint(serverURL, username, password)
	if err != nil {
		return nil, err
	}
	query := endpoint.Query()
	query.Set("action", "get_simple_data_table")
	query.Set("stream_id", streamID)
	endpoint.RawQuery = query.Encode()
	return fetchJSON(ctx, client, endpoint, headers)
}

func parseXtreamEPGForStream(body []byte, streamID string, zone *time.Location) ([]Programme, error) {
	programs, err := ParseXtreamEPGInLocation(body, zone)
	streamID = cloneProgrammeText(strings.TrimSpace(streamID), maxXMLTVChannelIDBytes)
	for i := range programs {
		if programs[i].ChannelID == "" {
			programs[i].ChannelID = streamID
		}
	}
	return programs, err
}

// FetchXtreamServerTimezone queries the Xtream account info endpoint
// (player_api.php without an action) and extracts a validated server_info.timezone.
func FetchXtreamServerTimezone(ctx context.Context, client *http.Client, serverURL, username, password string, headers map[string]string) (string, *time.Location, error) {
	endpoint, err := xtreamPlayerAPIEndpoint(serverURL, username, password)
	if err != nil {
		return "", nil, err
	}
	query := endpoint.Query()
	query.Del("action")
	query.Del("stream_id")
	endpoint.RawQuery = query.Encode()
	body, err := fetchJSON(ctx, client, endpoint, headers)
	if err != nil {
		return "", nil, err
	}
	doc := ojson.ParseBytes(body)
	if !doc.IsObject() {
		return "", nil, nil
	}
	rawTZ := strings.TrimSpace(jsonString(doc.Get("server_info.timezone")))
	if rawTZ == "" {
		return "", nil, nil
	}
	loc := ParseXtreamTimezone(rawTZ)
	if loc == nil {
		return "", nil, nil
	}
	return rawTZ, loc, nil
}

// xtreamBodyNeedsTimezone reports whether any listing in an Xtream EPG payload
// contains naive wall-clock timestamps (missing both epoch seconds and an explicit
// timezone offset) whose instant depends on the panel timezone.
func xtreamBodyNeedsTimezone(body []byte) bool {
	_, items, err := programmeJSON(body, "Xtream", "epg_listings")
	if err != nil {
		return false
	}
	needed := false
	items.ForEach(func(index, row ojson.Result) bool {
		if index.Int() >= maxParsedProgrammes {
			return false
		}
		if !row.IsObject() {
			return true
		}
		startRaw := jsonProgrammeTime(row.Get("start"))
		stopRaw := jsonProgrammeTime(row.Get("end"))
		startUnix := jsonProgrammeTime(row.Get("start_timestamp"))
		stopUnix := jsonProgrammeTime(row.Get("stop_timestamp"))
		start, _, authStart := xtreamTimeInLocation(startUnix, startRaw, time.UTC, time.Time{}, false)
		stop, _, authStop := xtreamTimeInLocation(stopUnix, stopRaw, xtreamStopZone(start, time.UTC), time.Time{}, true)
		if start.IsZero() || stop.IsZero() {
			return true
		}
		if !authStart || !authStop {
			needed = true
			return false
		}
		return true
	})
	return needed
}
