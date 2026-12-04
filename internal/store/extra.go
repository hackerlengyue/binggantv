package store

import (
	"database/sql"
	"encoding/json/jsontext"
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

// normalizeAndValidateUserProxyHost validates one raw host-only input (a named proxy's Host
// field or the Add/Edit form). The value is a host literal, never a URL, so an IPv6 zone is
// kept exactly as typed: URL-unescaping "%25" here would rewrite a legitimate zone such as
// "251" to "1". URL-form inputs are decoded by net/url where they are parsed instead.
func normalizeAndValidateUserProxyHost(host string) (string, error) {
	return validateUserProxyHostInternal(host)
}

func validateCanonicalUserProxyHost(host string) (string, error) {
	return validateUserProxyHostInternal(host)
}

func validateUserProxyHostInternal(host string) (string, error) {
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

func initExtraTables(tx *sql.Tx) error {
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
	if _, err := tx.Exec(extraSchema); err != nil {
		return fmt.Errorf("init extra schema: %w", err)
	}
	if err := initBookmarksTable(tx); err != nil {
		return err
	}
	if err := initBrowserHistoryTable(tx); err != nil {
		return err
	}
	// Table creation only: canonicalizing legacy recently-played keys is a one-time data
	// migration and runs from init's version-gated block, not on every open.
	return nil
}

// migrateCanonicalHistoryKeys canonicalizes legacy recently_play keys and collapses rows that
// now share a key. It returns every snapshot it read BEFORE deduplication: the rows an older
// build stored under a legacy key are often the only evidence that a bare playback_progress ID
// belongs to one channel, and deduplication would otherwise erase that evidence before the
// checkpoint migration can inspect it.
func migrateCanonicalHistoryKeys(tx *sql.Tx) ([]model.Channel, error) {
	rows, err := tx.Query(`SELECT key, config_id, channel_json, seq, played_at FROM recently_play ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type historyRow struct {
		oldKey, key, configID, snapshot string
		seq, playedAt                   int64
	}
	winners := make(map[string]historyRow)
	var oldKeys []string
	var snapshots []model.Channel
	for rows.Next() {
		var row historyRow
		if err := rows.Scan(&row.oldKey, &row.configID, &row.snapshot, &row.seq, &row.playedAt); err != nil {
			return nil, err
		}
		row.key = row.oldKey
		var ch model.Channel
		if json.Unmarshal([]byte(row.snapshot), &ch) == nil && len(ch) > 0 {
			// Keep the raw snapshot: RecomputeKey below mutates ch.
			snapshots = append(snapshots, ch.Clone())
			if ch.FusionIdentity() != "" || ch.RequestHeaderIdentity() != "" {
				row.key = ch.RecomputeKey()
				if row.key != row.oldKey {
					data, err := json.Marshal(ch)
					if err != nil {
						return nil, err
					}
					row.snapshot = string(data)
					oldKeys = append(oldKeys, row.oldKey)
				}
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
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, key := range oldKeys {
		if _, err := tx.Exec(`DELETE FROM recently_play WHERE key = ?`, key); err != nil {
			return nil, err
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
			return nil, err
		}
	}
	return snapshots, nil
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

	// Allocate the sequence in the upsert. Keep the int64 wrap behavior of
	// the previous Go calculation, since SQLite promotes an overflowing sum to REAL.
	const upsert = ` ON CONFLICT(key) DO UPDATE SET config_id=excluded.config_id,
		channel_json=excluded.channel_json, seq=excluded.seq, played_at=excluded.played_at`
	chJSON := string(data)
	result, err := tx.Exec(`
		INSERT INTO recently_play (key, config_id, channel_json, seq, played_at)
		SELECT ?1, ?2, ?3, CASE
			WHEN latest < ?4 THEN ?4
			WHEN latest = 9223372036854775807 THEN -9223372036854775808
			ELSE latest + 1 END, ?5
		FROM (SELECT COALESCE(MAX(seq), 0) AS latest FROM recently_play)
		WHERE typeof(latest) = 'integer'`+upsert, key, configID, chJSON, now, playedSec)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		// Preserve database/sql conversion and errors for legacy rows
		// containing a non-integer sequence.
		var maxSeq int64
		if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM recently_play`).Scan(&maxSeq); err != nil {
			return err
		}
		if now <= maxSeq {
			now = maxSeq + 1
		}
		if _, err := tx.Exec(`INSERT INTO recently_play (key, config_id, channel_json, seq, played_at)
			VALUES (?, ?, ?, ?, ?)`+upsert, key, configID, chJSON, now, playedSec); err != nil {
			return err
		}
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

// DeleteRecentlyPlayed removes a single recently played entry by key.
func (s *Store) DeleteRecentlyPlayed(key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM recently_play WHERE key = ?`, key); err != nil {
		return err
	}
	return s.finishSensitiveWrite(tx.Commit())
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

// SaveUserProxy inserts or updates a UserProxy record. Host is always a raw host-only
// value, so an IPv6 zone is stored verbatim (a zone beginning with "25" is not mistaken for
// an RFC 6874 escape); URL-form inputs are decoded by the URL parser before they get here.
func (s *Store) SaveUserProxy(p model.UserProxy) (model.UserProxy, error) {
	return s.saveUserProxy(p)
}

// SaveUserProxyCanonical inserts or updates a UserProxy whose Host is already in
// canonical unescaped form (for example from an edit form prefilled from storage).
// Raw host-only values are always preserved verbatim now, so this shares SaveUserProxy's
// behavior and remains for callers that make the intent explicit.
func (s *Store) SaveUserProxyCanonical(p model.UserProxy) (model.UserProxy, error) {
	return s.saveUserProxy(p)
}

func (s *Store) saveUserProxy(p model.UserProxy) (model.UserProxy, error) {
	p.ID = strings.TrimSpace(p.ID)
	if p.ID == "" {
		p.ID = NewID("proxy")
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now()
	}
	p.Type = strings.ToUpper(strings.TrimSpace(p.Type))
	switch p.Type {
	case "":
		// Callers that predate typed proxies leave Type empty; keep the historical default.
		p.Type = "HTTP"
	case "HTTP", "HTTPS", "SOCKS5", "SOCKS5H":
		// Every supported type is stored verbatim so URLString keeps HTTPS off plaintext
		// HTTP and preserves SOCKS5H's remote-DNS semantics.
	default:
		// Silently rewriting an unsupported type to HTTP would downgrade a TLS/SOCKS
		// proxy to a plaintext or wrong-protocol route.
		return model.UserProxy{}, errors.New("无效代理类型")
	}
	host, err := normalizeAndValidateUserProxyHost(p.Host)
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
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return model.UserProxy{}, err
	}
	defer tx.Rollback()
	var createdUnix int64
	err = tx.QueryRow(
		`INSERT INTO user_proxies (id, name, proxy_type, host, port, username, password, seq, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
			name=excluded.name,
			proxy_type=excluded.proxy_type,
			host=excluded.host,
			port=excluded.port,
			username=excluded.username,
			password=excluded.password,
			seq=excluded.seq RETURNING created_at`,
		p.ID, p.Name, p.Type, p.Host, p.Port,
		p.Username, p.Password, p.Seq, p.CreatedAt.Unix(),
	).Scan(&createdUnix)
	if err != nil {
		return model.UserProxy{}, err
	}
	// ui_state_v1 caches the selected proxy's resolved address. The row updated
	// above is the source of truth, so drop the cached copy in the same
	// transaction: it would otherwise keep the previous (rotated-out) password
	// in plaintext and make ExportBackup reject settings it reads as
	// credential-bearing.
	addrCleared, err := clearSelectedProxyAddrTx(tx, p.ID)
	if err != nil {
		return model.UserProxy{}, err
	}
	var nextRev uint64
	if addrCleared {
		nextRev, err = bumpUIStateRevisionTx(tx)
		if err != nil {
			return model.UserProxy{}, err
		}
	}
	if err := s.finishSensitiveWrite(tx.Commit()); err != nil {
		return model.UserProxy{}, err
	}
	if addrCleared {
		s.recordSettingsVersion(nextRev)
	}
	p.CreatedAt = time.Unix(createdUnix, 0)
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

// effectiveSelectedProxyID resolves the effective selectProxyID from a persisted ui_state_v1
// JSON object using the exact same encoding/json v1 decoder semantics as application startup
// (accepting duplicate keys, matching member names case-insensitively, last non-null value wins).
func effectiveSelectedProxyID(raw string) (string, bool) {
	dec := jsontext.NewDecoder(strings.NewReader(raw), jsontext.AllowDuplicateNames(true))
	if dec.PeekKind() != jsontext.KindBeginObject {
		return "", false
	}
	var probe struct {
		SelectProxyID string `json:"selectProxyID"`
	}
	if err := json.Unmarshal([]byte(raw), &probe); err != nil {
		return "", false
	}
	return strings.TrimSpace(probe.SelectProxyID), true
}

// ClearDeletedGlobalProxy clears a persisted ui_state_v1 global-proxy selection if and only
// if startup's JSON decoder would resolve selectProxyID to deletedID. Unrelated JSON members
// keep their exact original bytes and order, and duplicate/case-variant keys are evaluated
// with startup's last-matching-key-wins semantics.
//
// The rewrite is deliberately lenient about string contents: startup's encoding/json decoder
// replaces an unpaired UTF-16 surrogate such as `\uD800` with U+FFFD and accepts the document,
// while a strict jsontext round trip rejects it. Since the same blob must never keep pointing
// at a deleted proxy just because an unrelated string used that escape, only structural bytes
// are parsed here and untouched values are copied verbatim.
func ClearDeletedGlobalProxy(raw, deletedID string) (string, bool, error) {
	deletedID = strings.TrimSpace(deletedID)
	if deletedID == "" {
		return raw, false, nil
	}
	selectedID, ok := effectiveSelectedProxyID(raw)
	if !ok || selectedID != deletedID {
		return raw, false, nil
	}
	return clearDeletedGlobalProxyJSON(raw)
}

// clearDeletedGlobalProxyJSON replaces every top-level selectProxyID, useCustomProxy and
// customProxyAddr value with an empty/false literal, preserving every other byte. Replacing
// all occurrences keeps last-non-null-key-wins decoding cleared even when the blob repeats a
// name; both spellings of a case-variant duplicate are rewritten.
func clearDeletedGlobalProxyJSON(raw string) (string, bool, error) {
	return rewriteUIStateMembers(raw, map[string]string{
		"selectproxyid":   `""`,
		"usecustomproxy":  `false`,
		"customproxyaddr": `""`,
	})
}

// clearSelectedProxyAddr removes the cached address from a persisted
// ui_state_v1 object when (and only when) it selects selectedID. The named
// user_proxies record is the sole source of truth for the selected proxy's
// address: a cached copy goes stale as soon as the proxy is edited, keeps the
// rotated-out password in plaintext, and makes ExportBackup reject settings it
// reads as credential-bearing. The selection itself is left untouched.
func clearSelectedProxyAddr(raw, selectedID string) (string, bool, error) {
	selectedID = strings.TrimSpace(selectedID)
	if selectedID == "" {
		return raw, false, nil
	}
	effective, ok := effectiveSelectedProxyID(raw)
	if !ok || effective != selectedID {
		return raw, false, nil
	}
	return rewriteUIStateMembers(raw, map[string]string{"customproxyaddr": `""`})
}

// rewriteUIStateMembers replaces the named top-level ui_state_v1 members with
// the supplied JSON literals, preserving every other byte (including member
// order and duplicate or case-variant keys, which are all rewritten). The
// caller's map keys are lower-case member names.
func rewriteUIStateMembers(raw string, replacements map[string]string) (string, bool, error) {
	pos := skipJSONSpace(raw, 0)
	if pos >= len(raw) || raw[pos] != '{' {
		return raw, false, nil
	}
	pos++
	var out strings.Builder
	out.Grow(len(raw))
	last := 0
	changed := false
	for {
		pos = skipJSONSpace(raw, pos)
		if pos >= len(raw) {
			return raw, false, nil
		}
		if raw[pos] == '}' {
			break
		}
		nameStart := pos
		nameEnd, ok := scanJSONString(raw, pos)
		if !ok {
			return raw, false, nil
		}
		var member string
		if err := json.Unmarshal([]byte(raw[nameStart:nameEnd]), &member); err != nil {
			member = ""
		}
		pos = skipJSONSpace(raw, nameEnd)
		if pos >= len(raw) || raw[pos] != ':' {
			return raw, false, nil
		}
		pos = skipJSONSpace(raw, pos+1)
		valueStart := pos
		valueEnd, ok := skipJSONValue(raw, pos)
		if !ok {
			return raw, false, nil
		}
		for name, replacement := range replacements {
			if strings.EqualFold(member, name) && raw[valueStart:valueEnd] != replacement {
				out.WriteString(raw[last:valueStart])
				out.WriteString(replacement)
				last = valueEnd
				changed = true
				break
			}
		}
		pos = skipJSONSpace(raw, valueEnd)
		if pos >= len(raw) {
			return raw, false, nil
		}
		switch raw[pos] {
		case ',':
			pos++
		case '}':
			if !changed {
				return raw, false, nil
			}
			out.WriteString(raw[last:])
			return out.String(), true, nil
		default:
			return raw, false, nil
		}
	}
	if !changed {
		return raw, false, nil
	}
	out.WriteString(raw[last:])
	return out.String(), true, nil
}

func skipJSONSpace(raw string, i int) int {
	for i < len(raw) {
		switch raw[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

// scanJSONString returns the index just past the closing quote. It only tracks escape
// boundaries, so invalid surrogate pairs (which encoding/json accepts) do not fail it.
func scanJSONString(raw string, i int) (int, bool) {
	if i >= len(raw) || raw[i] != '"' {
		return i, false
	}
	for i++; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			i++
		case '"':
			return i + 1, true
		}
	}
	return i, false
}

// skipJSONValue returns the index just past the value starting at i. The document has already
// been accepted by encoding/json before this is called, so it only needs to find the boundary
// without decoding strings.
func skipJSONValue(raw string, i int) (int, bool) {
	if i >= len(raw) {
		return i, false
	}
	switch raw[i] {
	case '"':
		return scanJSONString(raw, i)
	case '{', '[':
		depth := 0
		for i < len(raw) {
			switch raw[i] {
			case '"':
				next, ok := scanJSONString(raw, i)
				if !ok {
					return i, false
				}
				i = next
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return i, false
	default:
		for i < len(raw) {
			switch raw[i] {
			case ' ', '\t', '\r', '\n', ',', '}', ']':
				return i, true
			}
			i++
		}
		return i, true
	}
}

// clearSelectedProxyAddrTx clears the cached address of selectedID from
// ui_state_v1 inside the caller's transaction. It reports whether the blob
// changed.
func clearSelectedProxyAddrTx(tx *sql.Tx, selectedID string) (bool, error) {
	var raw string
	err := tx.QueryRow(`SELECT v FROM kv_settings WHERE k = ?`, uiStateSettingKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	updated, changed, err := clearSelectedProxyAddr(raw, selectedID)
	if err != nil || !changed {
		return false, err
	}
	if _, err := tx.Exec(`UPDATE kv_settings SET v = ? WHERE k = ?`, updated, uiStateSettingKey); err != nil {
		return false, fmt.Errorf("clear selected proxy address: %w", err)
	}
	return true, nil
}

// clearDeletedGlobalProxyTx drops a persisted global-proxy selection that still names the
// proxy being deleted, inside the same transaction as the delete. On startup the app resolves
// selectProxyID against the named-proxy table and falls back to the cached customProxyAddr
// when the ID no longer resolves, so leaving either value behind would keep routing through
// the deleted proxy after a restart. The settings delete handler clears the same fields; doing
// it here means the database can never hold the dangling selection even when the proxy was
// removed by an import or another window.
//
// A blob that is not a JSON object is left untouched: it cannot resolve to this proxy, and the
// settings loader reports or repairs it. Members are edited as raw JSON values so every other
// persisted setting keeps its exact order and representation.
func clearDeletedGlobalProxyTx(tx *sql.Tx, id string) error {
	var raw string
	err := tx.QueryRow(`SELECT v FROM kv_settings WHERE k = ?`, uiStateSettingKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	updated, changed, err := ClearDeletedGlobalProxy(raw, id)
	if err != nil || !changed {
		return err
	}
	if _, err := tx.Exec(`UPDATE kv_settings SET v = ? WHERE k = ?`, updated, uiStateSettingKey); err != nil {
		return fmt.Errorf("clear deleted proxy selection: %w", err)
	}
	return nil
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
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM user_proxies WHERE id = ?`, id); err != nil {
		return nil, err
	}
	if err := clearDeletedGlobalProxyTx(tx, id); err != nil {
		return nil, err
	}

	// Generated IDs occur verbatim at every JSON nesting level. Other IDs
	// may be escaped several times inside alternate routes. For those,
	// find the stable field name and compare its decoded value below.
	needle := id
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			needle = model.KeySourceProxyID
			break
		}
	}
	const matchChannels = "instr(channels_json, ?1) > 0"
	const matchLastPlay = "instr(last_play_json, ?1) > 0"
	// Collect only the candidate IDs first: a config row can carry a multi-MB
	// channels_json, and the old single query materialized every matching row's
	// JSON before the transaction did any work. Each candidate is then fetched
	// and scrubbed one at a time inside the same transaction, so peak memory is
	// one row regardless of how many configs reference the proxy.
	idRows, err := tx.Query(
		`SELECT id FROM configs LEFT JOIN config_last_play lp ON lp.config_id=configs.id
		 WHERE proxy_id = ?2 OR `+matchChannels+` OR `+matchLastPlay,
		needle, id,
	)
	if err != nil {
		return nil, err
	}
	var candidateIDs []string
	for idRows.Next() {
		var cfgID string
		if err := idRows.Scan(&cfgID); err != nil {
			_ = idRows.Close()
			return nil, err
		}
		candidateIDs = append(candidateIDs, cfgID)
	}
	if err := idRows.Close(); err != nil {
		return nil, err
	}
	if err := idRows.Err(); err != nil {
		return nil, err
	}

	updatedRevs := make(map[string]int64)
	for _, cfgID := range candidateIDs {
		type rowItem struct {
			cfgID        string
			proxyID      string
			channelsJSON string
			lastPlayJSON string
		}
		var it rowItem
		err := tx.QueryRow(
			`SELECT id, proxy_id,
			        CASE WHEN `+matchChannels+` THEN channels_json ELSE '' END,
			        CASE WHEN `+matchLastPlay+` THEN last_play_json ELSE '' END
			 FROM configs LEFT JOIN config_last_play lp ON lp.config_id=configs.id
			 WHERE configs.id = ?2`,
			needle, cfgID,
		).Scan(&it.cfgID, &it.proxyID, &it.channelsJSON, &it.lastPlayJSON)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		changed := false
		nextProxyID := it.proxyID
		if nextProxyID == id {
			nextProxyID = ""
			changed = true
		}
		nextChannelsJSON := it.channelsJSON
		channelsChanged := false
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
						channelsChanged = true
						changed = true
					}
				}
			}
		}
		// last_play_json is only loaded for rows whose text might embed the ID, and a text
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
		if lastPlayChanged {
			if _, err := tx.Exec(`UPDATE config_last_play SET last_play_json=? WHERE config_id=?`, nextLastPlayJSON, it.cfgID); err != nil {
				return nil, err
			}
		}
		// Include channels_json only when stripping actually changed it: a
		// metadata-only match (proxy_id) or a false-positive text match must not
		// rewrite an unchanged multi-MB JSON column.
		sets := "proxy_id=?,rev=rev+1"
		args := []any{nextProxyID}
		if channelsChanged {
			sets = "proxy_id=?,channels_json=?,rev=rev+1"
			args = append(args, nextChannelsJSON)
		}
		args = append(args, it.cfgID)
		if err := tx.QueryRow(`UPDATE configs SET `+sets+` WHERE id=? RETURNING rev`, args...).Scan(&newRev); err != nil {
			return nil, err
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
			`SELECT key, channel_json FROM `+table+` WHERE instr(channel_json, ?) > 0`, needle,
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
	// Advance the persisted settings revision in the same transaction: a stale UI-state save
	// that still selects the deleted proxy is rejected by any Store handle, not just this one.
	nextSettingsRev, err := bumpUIStateRevisionTx(tx)
	if err != nil {
		return nil, err
	}

	if err := s.finishSensitiveWrite(tx.Commit()); err != nil {
		return nil, err
	}
	s.recordSettingsVersion(nextSettingsRev)
	return updatedRevs, nil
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
			if StripChannelProxyID(subs[i], id) {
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

const maxPlaybackProgressEntries = 5000

// SavePlaybackProgress upserts playback resume progress and keeps the newest checkpoints.
func (s *Store) SavePlaybackProgress(p model.PlaybackProgress) error {
	if strings.TrimSpace(p.ID) == "" {
		return errors.New("empty playback progress id")
	}
	p = sanitizePlaybackProgress(p)
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET kind=excluded.kind, position_sec=excluded.position_sec, duration_sec=excluded.duration_sec, updated_at=excluded.updated_at`,
		p.ID, p.Kind, p.PositionSec, p.DurationSec, p.UpdatedAt.Unix(),
	); err != nil {
		return err
	}
	if err := clearBlockedLegacyProgressOwnersTx(tx, p.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM playback_progress WHERE rowid IN (
		SELECT rowid FROM playback_progress ORDER BY updated_at DESC, rowid DESC LIMIT -1 OFFSET ?
	)`, maxPlaybackProgressEntries); err != nil {
		return err
	}
	return s.finishSensitiveWrite(tx.Commit())
}

// MigratePlaybackProgress moves a legacy checkpoint and removes duplicate legacy IDs
// in the same transaction, preserving any checkpoint already saved under newID.
func (s *Store) MigratePlaybackProgress(oldID, newID string, duplicateIDs ...string) error {
	if strings.TrimSpace(newID) == "" {
		return errors.New("empty new playback progress id")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A same-ID migration moves no row: it must not run the UPDATE at all, because SQLite still
	// reports one affected row for `SET id = id` and that would retire ownership that still
	// describes the untouched checkpoint. Explicit duplicate cleanup below continues to run.
	var cleared []string
	if oldID != newID {
		result, err := tx.Exec(`UPDATE OR IGNORE playback_progress SET id = ? WHERE id = ?`, newID, oldID)
		if err != nil {
			return err
		}
		moved, err := result.RowsAffected()
		if err != nil {
			return err
		}
		// Only rows that actually moved or were deleted may give up their retained legacy
		// ownership: a no-op migration must leave the bookkeeping of the untouched rows exactly
		// as it was.
		if moved > 0 {
			cleared = append(cleared, oldID, newID)
		}
	}
	// Checkpoint IDs are unique across kinds.
	allIDs := append([]string{oldID}, duplicateIDs...)
	for _, id := range allIDs {
		result, err := tx.Exec(`DELETE FROM playback_progress WHERE id = ? AND id != ?
			AND EXISTS (SELECT 1 FROM playback_progress WHERE id = ?)`, id, newID, newID)
		if err != nil {
			return err
		}
		deleted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if deleted > 0 {
			cleared = append(cleared, id)
		}
	}
	if err := clearBlockedLegacyProgressOwnersTx(tx, cleared...); err != nil {
		return err
	}
	return s.finishSensitiveWrite(tx.Commit())
}

// DeletePlaybackProgress removes a saved playback position.
func (s *Store) DeletePlaybackProgress(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM playback_progress WHERE id = ?`, id); err != nil {
		return err
	}
	if err := clearBlockedLegacyProgressOwnersTx(tx, id); err != nil {
		return err
	}
	return s.finishSensitiveWrite(tx.Commit())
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
	defer s.tightenSidecarPermissions()
	_, err := s.db.Exec(
		`INSERT INTO fusion_calibration (channel_key, video_delay_ms, audio_delay_ms, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(channel_key) DO UPDATE SET video_delay_ms=excluded.video_delay_ms, audio_delay_ms=excluded.audio_delay_ms, updated_at=excluded.updated_at`,
		cal.ChannelKey, cal.VideoDelayMs, cal.AudioDelayMs, cal.UpdatedAt.Unix(),
	)
	return err
}

// ReorderConfigs transactionally persists seq values matching orderedIDs. A row
// whose seq already equals its target position is left untouched: SQLite still
// writes a full row version (and fires UPDATE OF triggers) for a same-value
// UPDATE, so skipping unchanged rows keeps a large drag reorder proportional to
// the rows that actually moved.
func (s *Store) ReorderConfigs(orderedIDs []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, id := range orderedIDs {
		if _, err := tx.Exec(`UPDATE configs SET seq = ? WHERE id = ? AND seq != ?`, i, id, i); err != nil {
			return err
		}
	}
	return s.finishSensitiveWrite(tx.Commit())
}

// ReorderFavorites transactionally persists seq values matching orderedKeys.
// Rows whose seq already matches their target position are skipped via
// `AND seq != ?` (matching ReorderConfigs), and a single prepared statement is
// reused across all keys.
func (s *Store) ReorderFavorites(orderedKeys []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`UPDATE favorites SET seq = ? WHERE key = ? AND seq != ?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, k := range orderedKeys {
		if _, err := stmt.Exec(i, k, i); err != nil {
			return err
		}
	}
	return s.finishSensitiveWrite(tx.Commit())
}

// ErrFavoriteGroupTooLong indicates a favorite group name exceeds the backup string field limit.
var ErrFavoriteGroupTooLong = fmt.Errorf("分组名称过长（最大 %d 字节）", MaxBackupStringLen)

// UpdateFavoriteGroup atomically updates the group-title of an existing favorite without
// changing its key, seq, or created_at. Passing an empty group clears group-title.
func (s *Store) UpdateFavoriteGroup(key, group string) (model.Favorite, error) {
	return s.updateFavoriteGroup(key, nil, group)
}

// UpdateFavoriteGroupChecked atomically updates the group-title of an existing favorite only
// while the stored row still matches expected (as UpdateFavoriteChecked requires), so a stale
// favorite-group modal can never overwrite a favorite modified or restored underneath it.
func (s *Store) UpdateFavoriteGroupChecked(key string, expected model.Favorite, group string) (model.Favorite, error) {
	return s.updateFavoriteGroup(key, &expected, group)
}

func (s *Store) updateFavoriteGroup(key string, expected *model.Favorite, group string) (model.Favorite, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return model.Favorite{}, ErrFavoriteNotFound
	}
	group = strings.TrimSpace(group)
	if len(group) > MaxBackupStringLen {
		return model.Favorite{}, ErrFavoriteGroupTooLong
	}

	var expCh model.Channel
	var expKey string
	if expected != nil {
		expCh, expKey = canonicalFavoriteChannel(expected.Channel)
		if expKey == "" {
			return model.Favorite{}, ErrFavoriteConflict
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return model.Favorite{}, err
	}
	defer tx.Rollback()

	var chJSON string
	var seq int
	var createdUnix int64
	err = tx.QueryRow(
		`SELECT channel_json, seq, created_at FROM favorites WHERE key = ?`,
		key,
	).Scan(&chJSON, &seq, &createdUnix)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Favorite{}, ErrFavoriteNotFound
	}
	if err != nil {
		return model.Favorite{}, err
	}
	var ch model.Channel
	if err := json.Unmarshal([]byte(chJSON), &ch); err != nil {
		if expected != nil {
			return model.Favorite{}, ErrFavoriteConflict
		}
		return model.Favorite{}, err
	}
	if ch == nil {
		if expected != nil {
			return model.Favorite{}, ErrFavoriteConflict
		}
		ch = model.Channel{}
	}
	if expected != nil {
		storedCanon, storedKey := canonicalFavoriteChannel(ch)
		if storedKey != expKey || !favoriteChannelsEqual(storedCanon, expCh) || seq != expected.Seq {
			return model.Favorite{}, ErrFavoriteConflict
		}
		if !expected.CreatedAt.IsZero() && createdUnix != expected.CreatedAt.Unix() {
			return model.Favorite{}, ErrFavoriteConflict
		}
	}
	if group == "" {
		delete(ch, model.KeyGroupTitle)
	} else {
		ch[model.KeyGroupTitle] = group
	}
	ch.EnsureKey()
	ch[model.KeyEntryID] = key
	data, err := json.Marshal(ch)
	if err != nil {
		return model.Favorite{}, err
	}
	if _, err := tx.Exec(`UPDATE favorites SET channel_json = ? WHERE key = ?`, string(data), key); err != nil {
		return model.Favorite{}, err
	}
	if err := s.finishSensitiveWrite(tx.Commit()); err != nil {
		return model.Favorite{}, err
	}
	return model.Favorite{
		Key:       key,
		Channel:   ch,
		Seq:       seq,
		CreatedAt: time.Unix(createdUnix, 0),
	}, nil
}

// UpdateConfigCategoryOrder atomically updates category_list_json and category_map_json and increments rev.
func (s *Store) UpdateConfigCategoryOrder(id string, categoryList []string, categoryMap map[string]int) (int64, error) {
	return s.updateConfigCategoryOrder(id, nil, categoryList, categoryMap)
}

// UpdateConfigCategoryOrderCAS atomically updates category_list_json and category_map_json
// ONLY when the persisted config revision matches expectedRev. Returns ErrConfigConflict on
// revision mismatch so callers can reload and recompute the move against the latest categories.
func (s *Store) UpdateConfigCategoryOrderCAS(id string, expectedRev int64, categoryList []string, categoryMap map[string]int) (int64, error) {
	if expectedRev == math.MaxInt64 {
		return 0, errors.New("config revision exhausted")
	}
	return s.updateConfigCategoryOrder(id, &expectedRev, categoryList, categoryMap)
}

func (s *Store) updateConfigCategoryOrder(id string, expectedRev *int64, categoryList []string, categoryMap map[string]int) (int64, error) {
	ordered := model.ApplyCategoryOrder(categoryList, categoryMap)
	if len(categoryMap) == 0 && len(ordered) > 0 {
		categoryMap = model.BuildCategoryOrderMap(ordered)
	}
	catsJSON := mustMarshalJSON(ordered, "[]")
	catMapJSON := mustMarshalJSON(categoryMap, "{}")
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var newRev int64
	if expectedRev != nil {
		err = tx.QueryRow(
			`UPDATE configs SET category_list_json = ?, category_map_json = ?, updated_at = ?, rev = rev + 1 WHERE id = ? AND rev = ? RETURNING rev`,
			catsJSON, catMapJSON, time.Now().Unix(), id, *expectedRev,
		).Scan(&newRev)
		if errors.Is(err, sql.ErrNoRows) {
			var exists int
			if checkErr := tx.QueryRow(`SELECT 1 FROM configs WHERE id = ?`, id).Scan(&exists); errors.Is(checkErr, sql.ErrNoRows) {
				return 0, fmt.Errorf("配置不存在：%s", id)
			}
			return 0, ErrConfigConflict
		}
	} else {
		err = tx.QueryRow(
			`UPDATE configs SET category_list_json = ?, category_map_json = ?, updated_at = ?, rev = rev + 1 WHERE id = ? RETURNING rev`,
			catsJSON, catMapJSON, time.Now().Unix(), id,
		).Scan(&newRev)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("配置不存在：%s", id)
		}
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
