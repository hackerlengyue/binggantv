package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
)

const (
	minFusionDelayMs = -15000
	maxFusionDelayMs = 15000

	// maxPlaybackProgressSec caps persisted playback position/duration to 365 days
	// so corrupted or tampered SQLite REAL values can never overflow time.Duration.
	maxPlaybackProgressSec = 365 * 24 * 3600
)

// normalizeIPv6ZoneLiteral decodes a single RFC 6874 "%25<zone>" escape to "%<zone>".
func normalizeIPv6ZoneLiteral(unwrapped string) string {
	idx := strings.IndexByte(unwrapped, '%')
	if idx < 0 {
		return unwrapped
	}
	zone := unwrapped[idx+1:]
	if len(zone) > 2 && strings.HasPrefix(zone, "25") {
		return unwrapped[:idx+1] + zone[2:]
	}
	return unwrapped
}

func validateUserProxyDNSName(host string) error {
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" || len(trimmed) > 253 {
		return errors.New("主机名无效")
	}
	for _, label := range strings.Split(trimmed, ".") {
		if label == "" {
			return errors.New("主机名包含空标签")
		}
		if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return errors.New("主机名标签不能以连字符开头或结尾")
		}
		isASCII := true
		for _, r := range label {
			if r <= 0x7f {
				if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
					return errors.New("主机名包含非法字符")
				}
			} else {
				isASCII = false
				if !(unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)) {
					return errors.New("主机名包含非法字符")
				}
			}
		}
		if isASCII && len(label) > 63 {
			return errors.New("主机名标签过长")
		}
	}
	return nil
}

func normalizeAndValidateUserProxyHost(host string) (string, error) {
	return validateUserProxyHostInternal(host, true)
}

func validateCanonicalUserProxyHost(host string) (string, error) {
	return validateUserProxyHostInternal(host, false)
}

func validateUserProxyHostInternal(host string, decodePercent25 bool) (string, error) {
	for _, r := range host {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return "", errors.New("主机地址包含控制字符")
		}
	}
	trimmed := strings.Trim(host, " ")
	if trimmed == "" {
		return "", errors.New("主机地址不能为空")
	}
	hasOpen := strings.HasPrefix(trimmed, "[")
	hasClose := strings.HasSuffix(trimmed, "]")
	if hasOpen != hasClose {
		return "", errors.New("主机地址括号不匹配")
	}
	bracketed := hasOpen && hasClose
	unwrapped := trimmed
	if bracketed {
		unwrapped = trimmed[1 : len(trimmed)-1]
		if unwrapped == "" {
			return "", errors.New("主机地址不能为空")
		}
	}
	if strings.ContainsAny(unwrapped, "[]") {
		return "", errors.New("主机地址包含非法括号")
	}
	if strings.Contains(unwrapped, "://") || strings.ContainsAny(unwrapped, "/\\?#@<>\"`{}|^") {
		return "", errors.New("主机地址不能包含协议、路径或非法字符")
	}
	for _, r := range unwrapped {
		if unicode.IsSpace(r) {
			return "", errors.New("主机地址包含空白字符")
		}
	}
	if bracketed || strings.Contains(unwrapped, ":") {
		if decodePercent25 {
			unwrapped = normalizeIPv6ZoneLiteral(unwrapped)
		}
		addr, err := netip.ParseAddr(unwrapped)
		if err != nil || !addr.Is6() {
			return "", errors.New("主机地址不是有效的 IPv6 地址")
		}
		if z := addr.Zone(); strings.ContainsAny(z, ":%") {
			return "", errors.New("IPv6 区域标识无效")
		}
		if bracketed {
			return "[" + unwrapped + "]", nil
		}
		return unwrapped, nil
	}
	if strings.Contains(unwrapped, "%") {
		return "", errors.New("主机地址包含非法字符")
	}
	if addr, err := netip.ParseAddr(unwrapped); err == nil && addr.Is4() {
		return unwrapped, nil
	}
	if err := validateUserProxyDNSName(unwrapped); err != nil {
		return "", err
	}
	return unwrapped, nil
}

func validateUserProxyHost(host string) error {
	_, err := normalizeAndValidateUserProxyHost(host)
	return err
}

// validateUserProxyPort validates UserProxy.Port, which APTV keeps as a nullable String
// (Ch. 3.4): an empty port is legal and means the protocol default (HTTP 80, HTTPS 443,
// SOCKS5 1080), resolved by the connection layer. Any non-empty value must be a plain
// canonical decimal in 1..65535.
func validateUserProxyPort(port string) (string, error) {
	trimmed := strings.TrimSpace(port)
	if trimmed == "" {
		return "", nil
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return "", errors.New("无效代理端口")
		}
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n <= 0 || n > 65535 || strconv.Itoa(n) != trimmed {
		return "", errors.New("无效代理端口")
	}
	return trimmed, nil
}

func validateUserProxyURL(p model.UserProxy) error {
	// Never include credentials when constructing/parsing the proxy URL for
	// validation so a parse error can never expose username or password.
	p.Username = ""
	p.Password = ""
	port, err := validateUserProxyPort(p.Port)
	if err != nil {
		return err
	}
	p.Port = port
	u, err := url.Parse(p.URLString())
	if err != nil {
		return errors.New("代理地址解析失败")
	}
	hostname := u.Hostname()
	if strings.TrimSpace(hostname) == "" {
		return errors.New("代理地址缺少主机名")
	}
	expectedHost := strings.TrimSpace(p.Host)
	if strings.HasPrefix(expectedHost, "[") && strings.HasSuffix(expectedHost, "]") {
		expectedHost = expectedHost[1 : len(expectedHost)-1]
	}
	if hostname != expectedHost {
		return errors.New("代理地址主机名解析不一致")
	}
	portStr := u.Port()
	// An empty port is legal and URLString omits it entirely, so both sides are ""; a written
	// port must survive the round trip through url.Parse unchanged.
	if portStr != port {
		return errors.New("代理地址端口无效")
	}
	return nil
}

func decodeSQLiteFloat(raw any) float64 {
	switch v := raw.(type) {
	case nil:
		return 0
	case float64:
		return v
	case float32:
		return float64(v)
	case int64:
		return float64(v)
	case int:
		return float64(v)
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0
		}
		return f
	case []byte:
		f, err := strconv.ParseFloat(strings.TrimSpace(string(v)), 64)
		if err != nil {
			return 0
		}
		return f
	default:
		return 0
	}
}

func clampInt64ToRange(v int64, minVal, maxVal int) int {
	if v < int64(minVal) {
		return minVal
	}
	if v > int64(maxVal) {
		return maxVal
	}
	return int(v)
}

func clampFloat64ToRange(v float64, minVal, maxVal int) int {
	if math.IsNaN(v) {
		return 0
	}
	if v <= float64(minVal) {
		return minVal
	}
	if v >= float64(maxVal) {
		return maxVal
	}
	return int(math.Round(v))
}

func decodeSQLiteClampedInt(raw any, minVal, maxVal int) int {
	switch v := raw.(type) {
	case nil:
		return 0
	case int64:
		return clampInt64ToRange(v, minVal, maxVal)
	case int:
		return clampInt64ToRange(int64(v), minVal, maxVal)
	case float64:
		return clampFloat64ToRange(v, minVal, maxVal)
	case float32:
		return clampFloat64ToRange(float64(v), minVal, maxVal)
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0
		}
		if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
			return clampInt64ToRange(iv, minVal, maxVal)
		}
		if fv, err := strconv.ParseFloat(s, 64); err == nil || errors.Is(err, strconv.ErrRange) {
			return clampFloat64ToRange(fv, minVal, maxVal)
		}
		return 0
	case []byte:
		s := strings.TrimSpace(string(v))
		if s == "" {
			return 0
		}
		if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
			return clampInt64ToRange(iv, minVal, maxVal)
		}
		if fv, err := strconv.ParseFloat(s, 64); err == nil || errors.Is(err, strconv.ErrRange) {
			return clampFloat64ToRange(fv, minVal, maxVal)
		}
		return 0
	default:
		return 0
	}
}

func clampFusionDelayMs(ms int) int {
	if ms < minFusionDelayMs {
		return minFusionDelayMs
	}
	if ms > maxFusionDelayMs {
		return maxFusionDelayMs
	}
	return ms
}

func sanitizeFusionCalibration(cal model.FusionCalibration) model.FusionCalibration {
	cal.VideoDelayMs = clampFusionDelayMs(cal.VideoDelayMs)
	cal.AudioDelayMs = clampFusionDelayMs(cal.AudioDelayMs)
	return cal
}

func sanitizePlaybackSec(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > maxPlaybackProgressSec {
		return 0
	}
	return v
}

func sanitizePlaybackProgress(p model.PlaybackProgress) model.PlaybackProgress {
	p.PositionSec = sanitizePlaybackSec(p.PositionSec)
	p.DurationSec = sanitizePlaybackSec(p.DurationSec)
	if p.DurationSec > 0 && p.PositionSec > p.DurationSec {
		p.PositionSec = p.DurationSec
	}
	return p
}

func (s *Store) initExtraTables() error {
	const extraSchema = `
CREATE TABLE IF NOT EXISTS recently_play (
	key TEXT PRIMARY KEY,
	config_id TEXT NOT NULL DEFAULT '',
	channel_json TEXT NOT NULL,
	seq INTEGER NOT NULL DEFAULT 0,
	played_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS user_proxies (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL DEFAULT '',
	proxy_type TEXT NOT NULL DEFAULT 'HTTP',
	host TEXT NOT NULL DEFAULT '',
	port TEXT NOT NULL DEFAULT '',
	username TEXT NOT NULL DEFAULT '',
	password TEXT NOT NULL DEFAULT '',
	seq INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS playback_progress (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL DEFAULT 'network',
	position_sec REAL NOT NULL DEFAULT 0,
	duration_sec REAL NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS fusion_calibration (
	channel_key TEXT PRIMARY KEY,
	video_delay_ms INTEGER NOT NULL DEFAULT 0,
	audio_delay_ms INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL
);
`
	if _, err := s.db.Exec(extraSchema); err != nil {
		return fmt.Errorf("init extra schema: %w", err)
	}
	if err := s.initBookmarksTable(); err != nil {
		return err
	}
	// Table creation only: canonicalizing legacy recently-played keys is a one-time data
	// migration and runs from init's version-gated block, not on every open.
	return nil
}

func (s *Store) migrateCanonicalHistoryKeys() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT key, config_id, channel_json, seq, played_at FROM recently_play ORDER BY key`)
	if err != nil {
		return err
	}
	defer rows.Close()

	type historyRow struct {
		oldKey, key, configID, snapshot string
		seq, playedAt                   int64
	}
	winners := make(map[string]historyRow)
	var oldKeys []string
	for rows.Next() {
		var row historyRow
		if err := rows.Scan(&row.oldKey, &row.configID, &row.snapshot, &row.seq, &row.playedAt); err != nil {
			return err
		}
		row.key = row.oldKey
		var ch model.Channel
		if json.Unmarshal([]byte(row.snapshot), &ch) == nil &&
			(ch.FusionIdentity() != "" || ch.RequestHeaderIdentity() != "") {
			row.key = ch.RecomputeKey()
			if row.key != row.oldKey {
				data, err := json.Marshal(ch)
				if err != nil {
					return err
				}
				row.snapshot = string(data)
				oldKeys = append(oldKeys, row.oldKey)
			}
		}
		winner, exists := winners[row.key]
		if !exists || row.playedAt > winner.playedAt ||
			(row.playedAt == winner.playedAt && (row.seq > winner.seq ||
				(row.seq == winner.seq && row.key == row.oldKey))) {
			winners[row.key] = row
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, key := range oldKeys {
		if _, err := tx.Exec(`DELETE FROM recently_play WHERE key = ?`, key); err != nil {
			return err
		}
	}
	for _, row := range winners {
		if row.key == row.oldKey {
			continue
		}
		if _, err := tx.Exec(
			`INSERT OR REPLACE INTO recently_play (key, config_id, channel_json, seq, played_at) VALUES (?, ?, ?, ?, ?)`,
			row.key, row.configID, row.snapshot, row.seq, row.playedAt,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListRecentlyPlayed returns up to limit recently played channels ordered newest first.
func (s *Store) ListRecentlyPlayed(limit int) ([]model.RecentlyPlay, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(
		`SELECT key, config_id, channel_json, seq, played_at FROM recently_play ORDER BY played_at DESC, seq DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.RecentlyPlay
	for rows.Next() {
		var r model.RecentlyPlay
		var chJSON string
		var playedUnix int64
		if err := rows.Scan(&r.Key, &r.ConfigID, &chJSON, &r.Seq, &playedUnix); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(chJSON), &r.Channel)
		if r.Channel == nil {
			r.Channel = model.Channel{}
		}
		r.Channel.EnsureKey()
		r.PlayedAt = time.Unix(playedUnix, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecordRecentlyPlayed upserts a channel into recently_play and trims older entries past maxCount.
func (s *Store) RecordRecentlyPlayed(configID string, ch model.Channel, maxCount int) error {
	if maxCount <= 0 {
		maxCount = 10
	}
	cp := ch.Clone()
	key := cp.RecomputeKey()
	data, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	now := time.Now().UnixNano()
	playedSec := time.Now().Unix()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, legacyKey := range cp.LegacyStalkerHistoryKeys() {
		if _, err := tx.Exec(`DELETE FROM recently_play WHERE key = ? AND config_id = ?`, legacyKey, configID); err != nil {
			return err
		}
	}

	var maxSeq int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM recently_play`).Scan(&maxSeq); err != nil {
		return err
	}
	if now <= maxSeq {
		now = maxSeq + 1
	}

	if _, err := tx.Exec(
		`INSERT INTO recently_play (key, config_id, channel_json, seq, played_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET config_id=excluded.config_id, channel_json=excluded.channel_json, seq=excluded.seq, played_at=excluded.played_at`,
		key, configID, string(data), now, playedSec,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`DELETE FROM recently_play WHERE key NOT IN (
			SELECT key FROM recently_play ORDER BY played_at DESC, seq DESC LIMIT ?
		)`,
		maxCount,
	); err != nil {
		return err
	}
	return s.finishSensitiveWrite(tx.Commit())
}

// ClearRecentlyPlayed removes all recently played entries.
func (s *Store) ClearRecentlyPlayed() error {
	_, err := s.db.Exec(`DELETE FROM recently_play`)
	return s.finishSensitiveWrite(err)
}

// ListUserProxies returns all saved user proxies ordered by seq ASC, created_at ASC.
func (s *Store) ListUserProxies() ([]model.UserProxy, error) {
	rows, err := s.db.Query(
		`SELECT id, name, proxy_type, host, port, username, password, seq, created_at FROM user_proxies ORDER BY seq ASC, created_at ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.UserProxy
	for rows.Next() {
		var p model.UserProxy
		var createdUnix int64
		if err := rows.Scan(&p.ID, &p.Name, &p.Type, &p.Host, &p.Port, &p.Username, &p.Password, &p.Seq, &createdUnix); err != nil {
			return nil, err
		}
		p.CreatedAt = time.Unix(createdUnix, 0)
		out = append(out, p)
	}
	return out, rows.Err()
}

// SaveUserProxy inserts or updates a UserProxy record. For newly typed input it decodes
// a single RFC 6874 "%25<zone>" escape, while preserving unchanged canonical hosts on
// updates so stored IPv6 zones starting with "25" are never stripped on re-save.
func (s *Store) SaveUserProxy(p model.UserProxy) (model.UserProxy, error) {
	canonicalHost := false
	if id := strings.TrimSpace(p.ID); id != "" && s != nil && s.db != nil {
		var existingHost string
		if err := s.db.QueryRow(`SELECT host FROM user_proxies WHERE id = ?`, id).Scan(&existingHost); err == nil {
			if strings.Trim(strings.TrimSpace(existingHost), "[]") == strings.Trim(strings.TrimSpace(p.Host), "[]") {
				canonicalHost = true
			}
		}
	}
	return s.saveUserProxy(p, canonicalHost)
}

// SaveUserProxyCanonical inserts or updates a UserProxy whose Host is already in
// canonical unescaped form (for example from an edit form prefilled from storage),
// never stripping a leading "25" from an IPv6 zone identifier.
func (s *Store) SaveUserProxyCanonical(p model.UserProxy) (model.UserProxy, error) {
	return s.saveUserProxy(p, true)
}

func (s *Store) saveUserProxy(p model.UserProxy, canonicalHost bool) (model.UserProxy, error) {
	p.ID = strings.TrimSpace(p.ID)
	if p.ID == "" {
		p.ID = NewID("proxy")
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now()
	}
	p.Type = strings.ToUpper(strings.TrimSpace(p.Type))
	if p.Type != "SOCKS5" {
		p.Type = "HTTP"
	}
	var (
		host string
		err  error
	)
	if canonicalHost {
		host, err = validateCanonicalUserProxyHost(p.Host)
	} else {
		host, err = normalizeAndValidateUserProxyHost(p.Host)
	}
	if err != nil {
		return model.UserProxy{}, err
	}
	p.Name = strings.TrimSpace(p.Name)
	p.Host = host
	port, err := validateUserProxyPort(p.Port)
	if err != nil {
		return model.UserProxy{}, err
	}
	p.Port = port
	if err := validateUserProxyURL(p); err != nil {
		return model.UserProxy{}, err
	}
	_, err = s.db.Exec(
		`INSERT INTO user_proxies (id, name, proxy_type, host, port, username, password, seq, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
			name=excluded.name,
			proxy_type=excluded.proxy_type,
			host=excluded.host,
			port=excluded.port,
			username=excluded.username,
			password=excluded.password,
			seq=excluded.seq`,
		p.ID, p.Name, p.Type, p.Host, p.Port,
		p.Username, p.Password, p.Seq, p.CreatedAt.Unix(),
	)
	if err != nil {
		return model.UserProxy{}, err
	}
	// user_proxies holds proxy usernames and passwords in plaintext; keep the WAL sidecars
	// owner-only even if something widened them after Open.
	s.tightenSidecarPermissions()
	return p, nil
}

// DeleteUserProxy deletes a UserProxy by ID and clears any Config or merged route referencing it.
func (s *Store) DeleteUserProxy(id string) error {
	_, err := s.DeleteUserProxyWithRevs(id)
	return err
}

// DeleteUserProxyWithRevs deletes a UserProxy by ID, clears every Config.ProxyID and merged
// channel/sub-channel source-proxy-id referencing it in a single transaction, and returns the
// incremented rev column for every modified config ID.
//
// A blank ID names no proxy: it would match the "%" + id + "%" LIKE patterns as "%%" (every row)
// and bump the rev of every unbound config, so it is a no-op returning an empty map instead of
// opening a transaction at all.
func (s *Store) DeleteUserProxyWithRevs(id string) (map[string]int64, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return map[string]int64{}, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM user_proxies WHERE id = ?`, id); err != nil {
		return nil, err
	}

	type rowItem struct {
		cfgID        string
		proxyID      string
		channelsJSON string
		lastPlayJSON string
	}
	// Escape LIKE metacharacters in the ID and declare ESCAPE so a proxy ID containing '%',
	// '_' or '\' matches literally. JSON encodes a backslash as "\\", so the verbatim ID is
	// not present in channels_json text; the JSON-encoded spelling is matched as well. A
	// channel's sub-channels are themselves stored as a JSON *string* inside the channel
	// object, so their text is escaped twice: an ID containing '\' or '"' only appears in
	// that doubly escaped spelling, which is matched by doubleJSONPattern too.
	// channels_json and last_play_json are only loaded when they may embed the ID: rows bound
	// solely through the proxy_id column get '', so large playlists are not decoded or copied
	// just to clear a dangling binding.
	rawPattern := "%" + escapeLikePattern(id) + "%"
	jsonPattern := likePatternForJSONText(id)
	if jsonPattern == "" {
		jsonPattern = rawPattern
	}
	doubleJSONPattern := likePatternForDoubleJSONText(id)
	if doubleJSONPattern == "" {
		doubleJSONPattern = jsonPattern
	}
	const matchClause = `(channels_json LIKE ? ESCAPE '\' OR channels_json LIKE ? ESCAPE '\' OR channels_json LIKE ? ESCAPE '\')`
	const lastPlayClause = `(last_play_json LIKE ? ESCAPE '\' OR last_play_json LIKE ? ESCAPE '\' OR last_play_json LIKE ? ESCAPE '\')`
	rows, err := tx.Query(
		`SELECT id, proxy_id,
		        CASE WHEN `+matchClause+` THEN channels_json ELSE '' END,
		        CASE WHEN `+lastPlayClause+` THEN last_play_json ELSE '' END
		 FROM configs
		 WHERE proxy_id = ? OR `+matchClause+` OR `+lastPlayClause,
		rawPattern, jsonPattern, doubleJSONPattern,
		rawPattern, jsonPattern, doubleJSONPattern,
		id,
		rawPattern, jsonPattern, doubleJSONPattern,
		rawPattern, jsonPattern, doubleJSONPattern,
	)
	if err != nil {
		return nil, err
	}
	var items []rowItem
	for rows.Next() {
		var it rowItem
		if err := rows.Scan(&it.cfgID, &it.proxyID, &it.channelsJSON, &it.lastPlayJSON); err != nil {
			_ = rows.Close()
			return nil, err
		}
		items = append(items, it)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	updatedRevs := make(map[string]int64)
	for _, it := range items {
		changed := false
		nextProxyID := it.proxyID
		if nextProxyID == id {
			nextProxyID = ""
			changed = true
		}
		nextChannelsJSON := it.channelsJSON
		if nextChannelsJSON != "" {
			var chs []model.Channel
			if uErr := json.Unmarshal([]byte(nextChannelsJSON), &chs); uErr == nil {
				chChanged := false
				for i := range chs {
					if StripChannelProxyID(chs[i], id) {
						chChanged = true
					}
				}
				if chChanged {
					if raw, mErr := json.Marshal(chs); mErr == nil {
						nextChannelsJSON = string(raw)
						changed = true
					}
				}
			}
		}
		// last_play_json is only loaded for rows whose text might embed the ID, and a LIKE
		// match can be a false positive (the ID is a substring of some other binding), so the
		// column is rewritten only when stripping actually removed something. Otherwise it is
		// left out of the UPDATE, exactly like channels_json, so a scrub never blanks the
		// channel the user last played.
		nextLastPlayJSON := it.lastPlayJSON
		lastPlayChanged := false
		if it.lastPlayJSON != "" {
			var lastPlay model.Channel
			if uErr := json.Unmarshal([]byte(it.lastPlayJSON), &lastPlay); uErr == nil && StripChannelProxyID(lastPlay, id) {
				if raw, mErr := json.Marshal(lastPlay); mErr == nil {
					nextLastPlayJSON = string(raw)
					lastPlayChanged = true
					changed = true
				}
			}
		}
		if !changed {
			continue
		}
		var newRev int64
		switch {
		case it.channelsJSON == "" && !lastPlayChanged:
			// The row matched only through proxy_id (or its channel list is already empty),
			// so clearing the binding must not rewrite — and must never blank — channels_json.
			if err := tx.QueryRow(
				`UPDATE configs SET proxy_id = ?, rev = rev + 1 WHERE id = ? RETURNING rev`,
				nextProxyID, it.cfgID,
			).Scan(&newRev); err != nil {
				return nil, err
			}
		case it.channelsJSON == "":
			// Matched through last_play_json: leave channels_json untouched.
			if err := tx.QueryRow(
				`UPDATE configs SET proxy_id = ?, last_play_json = ?, rev = rev + 1 WHERE id = ? RETURNING rev`,
				nextProxyID, nextLastPlayJSON, it.cfgID,
			).Scan(&newRev); err != nil {
				return nil, err
			}
		case !lastPlayChanged:
			if err := tx.QueryRow(
				`UPDATE configs SET proxy_id = ?, channels_json = ?, rev = rev + 1 WHERE id = ? RETURNING rev`,
				nextProxyID, nextChannelsJSON, it.cfgID,
			).Scan(&newRev); err != nil {
				return nil, err
			}
		default:
			if err := tx.QueryRow(
				`UPDATE configs SET proxy_id = ?, channels_json = ?, last_play_json = ?, rev = rev + 1 WHERE id = ? RETURNING rev`,
				nextProxyID, nextChannelsJSON, nextLastPlayJSON, it.cfgID,
			).Scan(&newRev); err != nil {
				return nil, err
			}
		}
		updatedRevs[it.cfgID] = newRev
	}

	// Also scrub deleted proxy references from saved Favorites and Recently Played snapshots
	// inside the same transaction so pinned shortcuts stay playable after deleting a named proxy.
	for _, table := range []string{"favorites", "recently_play"} {
		type snapRow struct {
			key    string
			chJSON string
		}
		sRows, qErr := tx.Query(
			`SELECT key, channel_json FROM `+table+
				` WHERE channel_json LIKE ? ESCAPE '\' OR channel_json LIKE ? ESCAPE '\' OR channel_json LIKE ? ESCAPE '\'`,
			rawPattern, jsonPattern, doubleJSONPattern,
		)
		if qErr != nil {
			return nil, qErr
		}
		var snaps []snapRow
		for sRows.Next() {
			var sr snapRow
			if sErr := sRows.Scan(&sr.key, &sr.chJSON); sErr != nil {
				_ = sRows.Close()
				return nil, sErr
			}
			snaps = append(snaps, sr)
		}
		if cErr := sRows.Close(); cErr != nil {
			return nil, cErr
		}
		if rErr := sRows.Err(); rErr != nil {
			return nil, rErr
		}
		for _, sr := range snaps {
			var ch model.Channel
			if uErr := json.Unmarshal([]byte(sr.chJSON), &ch); uErr != nil {
				continue
			}
			if !StripChannelProxyID(ch, id) {
				continue
			}
			raw, mErr := json.Marshal(ch)
			if mErr != nil {
				return nil, mErr
			}
			if _, uErr := tx.Exec(`UPDATE `+table+` SET channel_json = ? WHERE key = ?`, string(raw), sr.key); uErr != nil {
				return nil, uErr
			}
		}
	}

	// Keep the persistent sequence at or above every rev this delete just issued.
	var highestRev int64
	for _, rev := range updatedRevs {
		if rev > highestRev {
			highestRev = rev
		}
	}
	if err := bumpConfigRevSeqTx(tx, highestRev); err != nil {
		return nil, err
	}

	if err := s.finishSensitiveWrite(tx.Commit()); err != nil {
		return nil, err
	}
	return updatedRevs, nil
}

// escapeLikePattern escapes the LIKE metacharacters %, _ and \ so a value is matched
// literally. Callers must append " ESCAPE '\'" to the LIKE expression.
func escapeLikePattern(raw string) string {
	if !strings.ContainsAny(raw, `%_\`) {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw) + 8)
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '%', '_', '\\':
			b.WriteByte('\\')
		}
		b.WriteByte(raw[i])
	}
	return b.String()
}

// likePatternForJSONText returns the LIKE pattern (used with ESCAPE '\') that matches raw in
// the JSON-encoded spelling a JSON column stores. JSON doubles backslashes and escapes
// quotes and control bytes, so an ID containing a backslash never appears verbatim in the
// text. It returns "" when the JSON spelling is identical to raw.
func likePatternForJSONText(raw string) string {
	encoded, err := json.Marshal(raw)
	if err != nil || len(encoded) < 2 {
		return ""
	}
	inner := string(encoded[1 : len(encoded)-1])
	if inner == "" || inner == raw {
		return ""
	}
	return "%" + escapeLikePattern(inner) + "%"
}

// likePatternForDoubleJSONText returns the LIKE pattern (used with ESCAPE '\') matching raw in
// the twice-JSON-encoded spelling a JSON *string* member stores. model.Channel keeps its
// sub-channels as a JSON document inside a string value, so the channel object's own
// serialization escapes every quote and backslash of that inner document a second time: an ID
// containing '\' or '"' only appears in this spelling and is missed by the single-level
// pattern. It returns "" when that spelling is no different from raw.
func likePatternForDoubleJSONText(raw string) string {
	encoded, err := json.Marshal(raw)
	if err != nil || len(encoded) < 2 {
		return ""
	}
	inner := string(encoded[1 : len(encoded)-1])
	if inner == "" {
		return ""
	}
	encoded, err = json.Marshal(inner)
	if err != nil || len(encoded) < 2 {
		return ""
	}
	inner = string(encoded[1 : len(encoded)-1])
	if inner == "" || inner == raw {
		return ""
	}
	return "%" + escapeLikePattern(inner) + "%"
}

// StripChannelProxyID removes source-proxy-id references matching id from ch and its sub-channels.
func StripChannelProxyID(ch model.Channel, id string) bool {
	if ch == nil || id == "" {
		return false
	}
	changed := false
	if strings.TrimSpace(ch[model.KeySourceProxyID]) == id {
		delete(ch, model.KeySourceProxyID)
		changed = true
	}
	subs := ch.SubChannels()
	if len(subs) > 0 {
		subChanged := false
		for i := range subs {
			if strings.TrimSpace(subs[i][model.KeySourceProxyID]) == id {
				delete(subs[i], model.KeySourceProxyID)
				subChanged = true
			}
		}
		if subChanged {
			ch.SetSubChannels(subs)
			changed = true
		}
	}
	return changed
}

// GetPlaybackProgress loads persisted playback resume position for id.
func (s *Store) GetPlaybackProgress(id string) (model.PlaybackProgress, bool, error) {
	var p model.PlaybackProgress
	var posRaw, durRaw any
	var updatedUnix int64
	err := s.db.QueryRow(
		`SELECT id, kind, position_sec, duration_sec, updated_at FROM playback_progress WHERE id = ?`,
		id,
	).Scan(&p.ID, &p.Kind, &posRaw, &durRaw, &updatedUnix)
	if errors.Is(err, sql.ErrNoRows) {
		return model.PlaybackProgress{}, false, nil
	}
	if err != nil {
		return model.PlaybackProgress{}, false, err
	}
	p.PositionSec = decodeSQLiteFloat(posRaw)
	p.DurationSec = decodeSQLiteFloat(durRaw)
	p = sanitizePlaybackProgress(p)
	p.UpdatedAt = time.Unix(updatedUnix, 0)
	return p, true, nil
}

// CatchupProgressByPrefix returns catchup checkpoints with a literal ID prefix, newest first.
func (s *Store) CatchupProgressByPrefix(prefix string) ([]model.PlaybackProgress, error) {
	// Find the exclusive upper bound under SQLite's binary collation.
	upper := []byte(prefix)
	for len(upper) > 0 && upper[len(upper)-1] == 0xff {
		upper = upper[:len(upper)-1]
	}
	if len(upper) == 0 {
		return nil, errors.New("invalid catchup progress prefix")
	}
	upper[len(upper)-1]++
	rows, err := s.db.Query(
		`SELECT id, kind, position_sec, duration_sec, updated_at FROM playback_progress
		 WHERE kind = 'catchup' AND id >= ? AND id < ? ORDER BY updated_at DESC, id DESC`,
		prefix, string(upper),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var matches []model.PlaybackProgress
	for rows.Next() {
		var p model.PlaybackProgress
		var posRaw, durRaw any
		var updatedUnix int64
		if err := rows.Scan(&p.ID, &p.Kind, &posRaw, &durRaw, &updatedUnix); err != nil {
			return nil, err
		}
		p.PositionSec = decodeSQLiteFloat(posRaw)
		p.DurationSec = decodeSQLiteFloat(durRaw)
		p = sanitizePlaybackProgress(p)
		p.UpdatedAt = time.Unix(updatedUnix, 0)
		matches = append(matches, p)
	}
	return matches, rows.Err()
}

// SavePlaybackProgress upserts playback resume progress.
func (s *Store) SavePlaybackProgress(p model.PlaybackProgress) error {
	if strings.TrimSpace(p.ID) == "" {
		return errors.New("empty playback progress id")
	}
	p = sanitizePlaybackProgress(p)
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now()
	}
	_, err := s.db.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET kind=excluded.kind, position_sec=excluded.position_sec, duration_sec=excluded.duration_sec, updated_at=excluded.updated_at`,
		p.ID, p.Kind, p.PositionSec, p.DurationSec, p.UpdatedAt.Unix(),
	)
	return s.finishSensitiveWrite(err)
}

// MigratePlaybackProgress moves a legacy checkpoint and removes duplicate legacy IDs
// in the same transaction, preserving any checkpoint already saved under newID.
func (s *Store) MigratePlaybackProgress(oldID, newID string, duplicateIDs ...string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE OR IGNORE playback_progress SET id = ? WHERE id = ?`, newID, oldID); err != nil {
		return err
	}
	for _, id := range append([]string{oldID}, duplicateIDs...) {
		if _, err := tx.Exec(`DELETE FROM playback_progress WHERE id = ? AND id != ? AND kind = 'catchup'
			AND EXISTS (SELECT 1 FROM playback_progress WHERE id = ?)`, id, newID, newID); err != nil {
			return err
		}
	}
	return s.finishSensitiveWrite(tx.Commit())
}

// DeletePlaybackProgress removes a saved playback position.
func (s *Store) DeletePlaybackProgress(id string) error {
	_, err := s.db.Exec(`DELETE FROM playback_progress WHERE id = ?`, id)
	return s.finishSensitiveWrite(err)
}

// GetFusionCalibration loads saved A/V sync offset for a channel key.
func (s *Store) GetFusionCalibration(channelKey string) (model.FusionCalibration, bool, error) {
	var cal model.FusionCalibration
	var videoRaw, audioRaw any
	var updatedUnix int64
	err := s.db.QueryRow(
		`SELECT channel_key, video_delay_ms, audio_delay_ms, updated_at FROM fusion_calibration WHERE channel_key = ?`,
		channelKey,
	).Scan(&cal.ChannelKey, &videoRaw, &audioRaw, &updatedUnix)
	if errors.Is(err, sql.ErrNoRows) {
		return model.FusionCalibration{}, false, nil
	}
	if err != nil {
		return model.FusionCalibration{}, false, err
	}
	cal.VideoDelayMs = decodeSQLiteClampedInt(videoRaw, minFusionDelayMs, maxFusionDelayMs)
	cal.AudioDelayMs = decodeSQLiteClampedInt(audioRaw, minFusionDelayMs, maxFusionDelayMs)
	cal = sanitizeFusionCalibration(cal)
	cal.UpdatedAt = time.Unix(updatedUnix, 0)
	return cal, true, nil
}

// SaveFusionCalibration persists per-channel A/V sync calibration.
func (s *Store) SaveFusionCalibration(cal model.FusionCalibration) error {
	if strings.TrimSpace(cal.ChannelKey) == "" {
		return errors.New("empty channel key")
	}
	cal = sanitizeFusionCalibration(cal)
	if cal.UpdatedAt.IsZero() {
		cal.UpdatedAt = time.Now()
	}
	_, err := s.db.Exec(
		`INSERT INTO fusion_calibration (channel_key, video_delay_ms, audio_delay_ms, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(channel_key) DO UPDATE SET video_delay_ms=excluded.video_delay_ms, audio_delay_ms=excluded.audio_delay_ms, updated_at=excluded.updated_at`,
		cal.ChannelKey, cal.VideoDelayMs, cal.AudioDelayMs, cal.UpdatedAt.Unix(),
	)
	return err
}

// ReorderConfigs transactionally persists seq values matching orderedIDs.
func (s *Store) ReorderConfigs(orderedIDs []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, id := range orderedIDs {
		if _, err := tx.Exec(`UPDATE configs SET seq = ? WHERE id = ?`, i, id); err != nil {
			return err
		}
	}
	return s.finishSensitiveWrite(tx.Commit())
}

// ReorderFavorites transactionally persists seq values matching orderedKeys.
func (s *Store) ReorderFavorites(orderedKeys []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, k := range orderedKeys {
		if _, err := tx.Exec(`UPDATE favorites SET seq = ? WHERE key = ?`, i, k); err != nil {
			return err
		}
	}
	return s.finishSensitiveWrite(tx.Commit())
}

// UpdateConfigBanCategories atomically updates ban_category_list_json and increments rev.
func (s *Store) UpdateConfigBanCategories(id string, banList []string) (int64, error) {
	banJSON := mustMarshalJSON(banList, "[]")
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var newRev int64
	err = tx.QueryRow(
		`UPDATE configs SET ban_category_list_json = ?, updated_at = ?, rev = rev + 1 WHERE id = ? RETURNING rev`,
		banJSON, time.Now().Unix(), id,
	).Scan(&newRev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("配置不存在：%s", id)
	}
	if err != nil {
		return 0, err
	}
	if err := bumpConfigRevSeqTx(tx, newRev); err != nil {
		return 0, err
	}
	if err := s.finishSensitiveWrite(tx.Commit()); err != nil {
		return 0, err
	}
	return newRev, nil
}

// SetAllCategoriesBanned atomically computes the full ban list from the latest persisted categories
// (so concurrently refreshed categories are never missed by Hide All) and increments rev in one tx.
// channels_json is only read and unmarshaled when banAll needs it and the persisted category list
// is empty, so Hide All/Show All on a large playlist stay cheap.
func (s *Store) SetAllCategoriesBanned(id string, banAll bool) (int64, []string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()

	var catsJSON string
	err = tx.QueryRow(`SELECT category_list_json FROM configs WHERE id = ?`, id).Scan(&catsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, fmt.Errorf("配置不存在：%s", id)
	}
	if err != nil {
		return 0, nil, err
	}
	var next []string
	if banAll {
		var cats []string
		_ = json.Unmarshal([]byte(catsJSON), &cats)
		if len(cats) == 0 {
			var channelsJSON string
			if err := tx.QueryRow(`SELECT channels_json FROM configs WHERE id = ?`, id).Scan(&channelsJSON); err != nil {
				return 0, nil, err
			}
			var chs []model.Channel
			_ = json.Unmarshal([]byte(channelsJSON), &chs)
			cats = model.ExtractCategories(chs)
		}
		next = cats
	}
	banJSON := mustMarshalJSON(next, "[]")
	var newRev int64
	if err := tx.QueryRow(
		`UPDATE configs SET ban_category_list_json = ?, updated_at = ?, rev = rev + 1 WHERE id = ? RETURNING rev`,
		banJSON, time.Now().Unix(), id,
	).Scan(&newRev); err != nil {
		return 0, nil, err
	}
	if err := bumpConfigRevSeqTx(tx, newRev); err != nil {
		return 0, nil, err
	}
	if err := s.finishSensitiveWrite(tx.Commit()); err != nil {
		return 0, nil, err
	}
	return newRev, next, nil
}

// UpdateConfigProxyID atomically updates a config's proxy_id and increments rev.
// Any named proxy ID not present in user_proxies is cleared to "" inside the
// same transaction so a concurrent proxy delete can never leave a dangling binding.
func (s *Store) UpdateConfigProxyID(id, proxyID string) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	cfg := &model.Config{ProxyID: proxyID}
	if err := clearMissingConfigProxyTx(tx, cfg); err != nil {
		return 0, err
	}
	var newRev int64
	err = tx.QueryRow(
		`UPDATE configs SET proxy_id = ?, updated_at = ?, rev = rev + 1 WHERE id = ? RETURNING rev`,
		cfg.ProxyID, time.Now().Unix(), id,
	).Scan(&newRev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("配置不存在：%s", id)
	}
	if err != nil {
		return 0, err
	}
	if err := bumpConfigRevSeqTx(tx, newRev); err != nil {
		return 0, err
	}
	if err := s.finishSensitiveWrite(tx.Commit()); err != nil {
		return 0, err
	}
	return newRev, nil
}
