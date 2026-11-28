package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"

	"kankan/internal/model"
)

const currentBackupVersion = 1

var requiredBackupKeys = []string{
	"version",
	"exportedAt",
	"settings",
	"configs",
	"favorites",
	"userProxies",
}

var allowedBackupKeys = map[string]struct{}{
	"version":            {},
	"exportedAt":         {},
	"settings":           {},
	"configs":            {},
	"favorites":          {},
	"userProxies":        {},
	"fusionCalibrations": {},
	"recentlyPlayed":     {},
	"playbackProgress":   {},
}

// BackupRestoreMode controls how ImportBackup reconciles backed-up records with existing store data.
type BackupRestoreMode string

const (
	// BackupRestoreMerge upserts backed-up records while preserving existing entries not in the backup.
	BackupRestoreMerge BackupRestoreMode = "merge"
	// BackupRestoreReplace clears all backed-up tables and restores exclusively from the backup payload.
	BackupRestoreReplace BackupRestoreMode = "replace"
)

// BackupPayload is the versioned JSON format for full kankan store backup and restore.
type BackupPayload struct {
	Version            int                       `json:"version"`
	ExportedAt         time.Time                 `json:"exportedAt"`
	Settings           map[string]string         `json:"settings"`
	Configs            []*model.Config           `json:"configs"`
	Favorites          []model.Favorite          `json:"favorites"`
	UserProxies        []model.UserProxy         `json:"userProxies"`
	FusionCalibrations []model.FusionCalibration `json:"fusionCalibrations"`
	RecentlyPlayed     []model.RecentlyPlay      `json:"recentlyPlayed"`
	PlaybackProgress   []model.PlaybackProgress  `json:"playbackProgress"`
}

// BackupRestoreSummary reports the number of records restored by ImportBackup.
type BackupRestoreSummary struct {
	Configs          int
	Favorites        int
	UserProxies      int
	Settings         int
	RecentlyPlayed   int
	PlaybackProgress int
}

type sqlQueryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// ListSettings returns all key-value pairs persisted in kv_settings.
func (s *Store) ListSettings() (map[string]string, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store is closed")
	}
	return listSettingsQuery(s.db)
}

// ListFusionCalibrations returns all saved A/V sync calibrations ordered by channel_key ASC.
func (s *Store) ListFusionCalibrations() ([]model.FusionCalibration, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store is closed")
	}
	return listFusionCalibrationsQuery(s.db)
}

// ListPlaybackProgress returns all saved playback progress rows ordered by updated_at DESC, id ASC.
func (s *Store) ListPlaybackProgress() ([]model.PlaybackProgress, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store is closed")
	}
	return listPlaybackProgressQuery(s.db)
}

// ExportBackup reads all configs, favorites, user_proxies, kv_settings, fusion_calibration,
// recently_play, and playback_progress rows inside a single read snapshot transaction and
// returns an indented JSON backup payload.
func (s *Store) ExportBackup() ([]byte, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store is closed")
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin backup export snapshot: %w", err)
	}
	defer tx.Rollback()

	configs, err := listConfigsQuery(tx)
	if err != nil {
		return nil, fmt.Errorf("export configs: %w", err)
	}
	favorites, err := listFavoritesQuery(tx)
	if err != nil {
		return nil, fmt.Errorf("export favorites: %w", err)
	}
	proxies, err := listUserProxiesQuery(tx)
	if err != nil {
		return nil, fmt.Errorf("export user proxies: %w", err)
	}
	settings, err := listSettingsQuery(tx)
	if err != nil {
		return nil, fmt.Errorf("export settings: %w", err)
	}
	calibrations, err := listFusionCalibrationsQuery(tx)
	if err != nil {
		return nil, fmt.Errorf("export fusion calibrations: %w", err)
	}
	recentlyPlayed, err := listRecentlyPlayedQuery(tx)
	if err != nil {
		return nil, fmt.Errorf("export recently played: %w", err)
	}
	playbackProgress, err := listPlaybackProgressQuery(tx)
	if err != nil {
		return nil, fmt.Errorf("export playback progress: %w", err)
	}

	payload := BackupPayload{
		Version:            currentBackupVersion,
		ExportedAt:         time.Now().UTC(),
		Settings:           settings,
		Configs:            configs,
		Favorites:          favorites,
		UserProxies:        proxies,
		FusionCalibrations: calibrations,
		RecentlyPlayed:     recentlyPlayed,
		PlaybackProgress:   playbackProgress,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal backup payload: %w", err)
	}
	return data, nil
}

type preparedFavorite struct {
	key       string
	chJSON    string
	seq       int
	createdAt int64
}

type preparedRecentlyPlay struct {
	key      string
	configID string
	chJSON   string
	seq      int64
	playedAt int64
}

type preparedBackup struct {
	configs          []*PreparedConfigSave
	favorites        []preparedFavorite
	proxies          []model.UserProxy
	settingKeys      []string
	settings         map[string]string
	calibrations     []model.FusionCalibration
	recentlyPlayed   []preparedRecentlyPlay
	playbackProgress []model.PlaybackProgress
}

// ImportBackup strictly validates raw JSON and applies the backup atomically inside a single SQLite
// transaction according to mode (BackupRestoreMerge or BackupRestoreReplace).
func (s *Store) ImportBackup(raw []byte, mode BackupRestoreMode) (BackupRestoreSummary, error) {
	if s == nil || s.db == nil {
		return BackupRestoreSummary{}, errors.New("store is closed")
	}
	if mode != BackupRestoreMerge && mode != BackupRestoreReplace {
		return BackupRestoreSummary{}, fmt.Errorf("不支持的恢复模式：%q", mode)
	}

	prep, err := parseAndValidateBackup(raw)
	if err != nil {
		return BackupRestoreSummary{}, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("begin backup import tx: %w", err)
	}
	defer tx.Rollback()

	// Snapshot existing config revisions BEFORE mutating configs so every restored config
	// receives a rev strictly greater than both its pre-restore rev and any pre-restore max rev.
	// This guarantees any pre-restore in-flight SavePreparedConfigCAS fails with ErrConfigConflict.
	existingRevByID := make(map[string]int64)
	var maxExistingRev int64
	revRows, err := tx.Query(`SELECT id, rev FROM configs`)
	if err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("read existing config revs: %w", err)
	}
	for revRows.Next() {
		var id string
		var rev int64
		if err := revRows.Scan(&id, &rev); err != nil {
			_ = revRows.Close()
			return BackupRestoreSummary{}, fmt.Errorf("scan existing config rev: %w", err)
		}
		existingRevByID[id] = rev
		if rev > maxExistingRev {
			maxExistingRev = rev
		}
	}
	if err := revRows.Close(); err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("close existing config revs: %w", err)
	}
	if err := revRows.Err(); err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("iterate existing config revs: %w", err)
	}

	if mode == BackupRestoreReplace {
		for _, table := range []string{
			"configs",
			"favorites",
			"user_proxies",
			"kv_settings",
			"fusion_calibration",
			"recently_play",
			"playback_progress",
		} {
			if _, err := tx.Exec(`DELETE FROM ` + table); err != nil {
				return BackupRestoreSummary{}, fmt.Errorf("clear %s: %w", table, err)
			}
		}
	}

	for _, p := range prep.proxies {
		if _, err := tx.Exec(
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
			p.ID, p.Name, p.Type, p.Host, p.Port, p.Username, p.Password, p.Seq, p.CreatedAt.Unix(),
		); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("import user proxy %s: %w", p.ID, err)
		}
	}

	hasExistingSelected := false
	if mode == BackupRestoreMerge {
		var existingSelectedID string
		err := tx.QueryRow(`SELECT id FROM configs WHERE archive = 0 AND selected != 0 ORDER BY seq ASC, created_at ASC LIMIT 1`).Scan(&existingSelectedID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return BackupRestoreSummary{}, fmt.Errorf("check selected config: %w", err)
		}
		hasExistingSelected = existingSelectedID != ""
	}

	for _, p := range prep.configs {
		updateSelected := mode == BackupRestoreReplace || !hasExistingSelected
		if mode == BackupRestoreMerge && hasExistingSelected {
			p.Config.Selected = false
		}
		nextRev := max(existingRevByID[p.Config.ID], maxExistingRev, p.Config.Rev, 0) + 1
		if err := execRestoreConfig(tx, p, updateSelected, nextRev); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("import config %s: %w", p.Config.ID, err)
		}
	}
	if _, err := reconcileSelectionTx(tx, false); err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("reconcile config selection: %w", err)
	}

	for _, fav := range prep.favorites {
		if _, err := tx.Exec(
			`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET
				channel_json=excluded.channel_json,
				seq=excluded.seq,
				created_at=excluded.created_at`,
			fav.key, fav.chJSON, fav.seq, fav.createdAt,
		); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("import favorite %s: %w", fav.key, err)
		}
	}

	for _, k := range prep.settingKeys {
		if _, err := tx.Exec(
			`INSERT INTO kv_settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
			k, prep.settings[k],
		); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("import setting %s: %w", k, err)
		}
	}

	for _, cal := range prep.calibrations {
		if _, err := tx.Exec(
			`INSERT INTO fusion_calibration (channel_key, video_delay_ms, audio_delay_ms, updated_at)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT(channel_key) DO UPDATE SET
				video_delay_ms=excluded.video_delay_ms,
				audio_delay_ms=excluded.audio_delay_ms,
				updated_at=excluded.updated_at`,
			cal.ChannelKey, cal.VideoDelayMs, cal.AudioDelayMs, cal.UpdatedAt.Unix(),
		); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("import fusion calibration %s: %w", cal.ChannelKey, err)
		}
	}

	for _, rec := range prep.recentlyPlayed {
		if _, err := tx.Exec(
			`INSERT INTO recently_play (key, config_id, channel_json, seq, played_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET
				config_id=excluded.config_id,
				channel_json=excluded.channel_json,
				seq=excluded.seq,
				played_at=excluded.played_at`,
			rec.key, rec.configID, rec.chJSON, rec.seq, rec.playedAt,
		); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("import recently played %s: %w", rec.key, err)
		}
	}

	for _, prog := range prep.playbackProgress {
		if _, err := tx.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET
				kind=excluded.kind,
				position_sec=excluded.position_sec,
				duration_sec=excluded.duration_sec,
				updated_at=excluded.updated_at`,
			prog.ID, prog.Kind, prog.PositionSec, prog.DurationSec, prog.UpdatedAt.Unix(),
		); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("import playback progress %s: %w", prog.ID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("commit backup import: %w", err)
	}

	return BackupRestoreSummary{
		Configs:          len(prep.configs),
		Favorites:        len(prep.favorites),
		UserProxies:      len(prep.proxies),
		Settings:         len(prep.settingKeys),
		RecentlyPlayed:   len(prep.recentlyPlayed),
		PlaybackProgress: len(prep.playbackProgress),
	}, nil
}

func execRestoreConfig(ex sqlExecer, p *PreparedConfigSave, updateSelected bool, targetRev int64) error {
	cfg := p.Config
	const qPreserveSelected = `
INSERT INTO configs (
	id, title, config_type, remote_url, username, password, epg_url,
	url_tvgs_json, catchup, catchup_source, headers_json, meta_data_json, extra_info,
	channels_json, category_list_json, ban_category_list_json, selected_category,
	channel_count, seq, refresh_interval, auto_refresh, auto_refresh_preview,
	no_preview, hide_delay, archive, invalid, exp_date, merge_source_ids_json,
	proxy_id, selected, rev, created_at, updated_at
) VALUES (
	?, ?, ?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, ?, ?,
	?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, ?, ?, ?
) ON CONFLICT(id) DO UPDATE SET
	title=excluded.title,
	config_type=excluded.config_type,
	remote_url=excluded.remote_url,
	username=excluded.username,
	password=excluded.password,
	epg_url=excluded.epg_url,
	url_tvgs_json=excluded.url_tvgs_json,
	catchup=excluded.catchup,
	catchup_source=excluded.catchup_source,
	headers_json=excluded.headers_json,
	meta_data_json=excluded.meta_data_json,
	extra_info=excluded.extra_info,
	channels_json=excluded.channels_json,
	category_list_json=excluded.category_list_json,
	ban_category_list_json=excluded.ban_category_list_json,
	selected_category=excluded.selected_category,
	channel_count=excluded.channel_count,
	seq=excluded.seq,
	refresh_interval=excluded.refresh_interval,
	auto_refresh=excluded.auto_refresh,
	auto_refresh_preview=excluded.auto_refresh_preview,
	no_preview=excluded.no_preview,
	hide_delay=excluded.hide_delay,
	archive=excluded.archive,
	invalid=excluded.invalid,
	exp_date=excluded.exp_date,
	merge_source_ids_json=excluded.merge_source_ids_json,
	proxy_id=excluded.proxy_id,
	rev=excluded.rev,
	updated_at=excluded.updated_at
RETURNING rev;
`
	const qUpdateSelected = `
INSERT INTO configs (
	id, title, config_type, remote_url, username, password, epg_url,
	url_tvgs_json, catchup, catchup_source, headers_json, meta_data_json, extra_info,
	channels_json, category_list_json, ban_category_list_json, selected_category,
	channel_count, seq, refresh_interval, auto_refresh, auto_refresh_preview,
	no_preview, hide_delay, archive, invalid, exp_date, merge_source_ids_json,
	proxy_id, selected, rev, created_at, updated_at
) VALUES (
	?, ?, ?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, ?, ?,
	?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, ?, ?, ?
) ON CONFLICT(id) DO UPDATE SET
	title=excluded.title,
	config_type=excluded.config_type,
	remote_url=excluded.remote_url,
	username=excluded.username,
	password=excluded.password,
	epg_url=excluded.epg_url,
	url_tvgs_json=excluded.url_tvgs_json,
	catchup=excluded.catchup,
	catchup_source=excluded.catchup_source,
	headers_json=excluded.headers_json,
	meta_data_json=excluded.meta_data_json,
	extra_info=excluded.extra_info,
	channels_json=excluded.channels_json,
	category_list_json=excluded.category_list_json,
	ban_category_list_json=excluded.ban_category_list_json,
	selected_category=excluded.selected_category,
	channel_count=excluded.channel_count,
	seq=excluded.seq,
	refresh_interval=excluded.refresh_interval,
	auto_refresh=excluded.auto_refresh,
	auto_refresh_preview=excluded.auto_refresh_preview,
	no_preview=excluded.no_preview,
	hide_delay=excluded.hide_delay,
	archive=excluded.archive,
	invalid=excluded.invalid,
	exp_date=excluded.exp_date,
	merge_source_ids_json=excluded.merge_source_ids_json,
	proxy_id=excluded.proxy_id,
	selected=excluded.selected,
	rev=excluded.rev,
	updated_at=excluded.updated_at
RETURNING rev;
`
	q := qPreserveSelected
	if updateSelected {
		q = qUpdateSelected
	}
	var newRev int64
	err := ex.QueryRow(q,
		cfg.ID, cfg.DisplayTitle(), string(cfg.Type), cfg.RemoteURL, cfg.Username, cfg.Password, cfg.EPGURL,
		p.urlTvgsJSON, cfg.Catchup, cfg.CatchupSource, p.headersJSON, p.metaJSON, cfg.ExtraInfo,
		p.channelsJSON, p.catsJSON, p.banCatsJSON, cfg.SelectedCategory,
		cfg.ChannelCount, cfg.Seq, cfg.RefreshInterval, boolToInt(cfg.AutoRefresh), boolToInt(cfg.AutoRefreshPreview),
		boolToInt(cfg.NoPreview), boolToInt(cfg.HideDelay), boolToInt(cfg.Archive), boolToInt(cfg.Invalid),
		cfg.ExpDate, p.mergeIDsJSON, cfg.ProxyID, boolToInt(cfg.Selected), targetRev,
		cfg.CreatedAt.Unix(), cfg.UpdatedAt.Unix(),
	).Scan(&newRev)
	if err != nil {
		return fmt.Errorf("save config %s: %w", cfg.ID, err)
	}
	cfg.Rev = newRev
	return nil
}

func parseAndValidateBackup(raw []byte) (*preparedBackup, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("备份内容为空")
	}
	if trimmed[0] != '{' {
		return nil, errors.New("备份格式无效：根节点必须是 JSON 对象")
	}

	var topLevel map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &topLevel); err != nil {
		return nil, fmt.Errorf("备份 JSON 解析失败：%w", err)
	}
	if topLevel == nil {
		return nil, errors.New("备份内容不能为空")
	}

	// Reject any unknown top-level keys outside the allowed backup schema.
	var unknownKeys []string
	for k := range topLevel {
		if _, ok := allowedBackupKeys[k]; !ok {
			unknownKeys = append(unknownKeys, k)
		}
	}
	if len(unknownKeys) > 0 {
		slices.Sort(unknownKeys)
		return nil, fmt.Errorf("备份格式无效：包含未知顶层字段 %q", unknownKeys[0])
	}

	// Require all core exported sections to be explicitly present in the JSON object.
	for _, reqKey := range requiredBackupKeys {
		if _, ok := topLevel[reqKey]; !ok {
			return nil, fmt.Errorf("备份格式无效：缺少必需字段 %q", reqKey)
		}
	}

	var payload *BackupPayload
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, fmt.Errorf("备份 JSON 解析失败：%w", err)
	}
	if payload == nil {
		return nil, errors.New("备份内容不能为空")
	}
	if payload.Version < 1 || payload.Version > currentBackupVersion {
		return nil, fmt.Errorf("不支持的备份版本：%d（当前支持 1..%d）", payload.Version, currentBackupVersion)
	}

	// Validate and prepare user proxies.
	seenProxyIDs := make(map[string]struct{}, len(payload.UserProxies))
	proxies := make([]model.UserProxy, 0, len(payload.UserProxies))
	for i, p := range payload.UserProxies {
		p.ID = strings.TrimSpace(p.ID)
		if p.ID != "" {
			if _, dup := seenProxyIDs[p.ID]; dup {
				return nil, fmt.Errorf("备份代理 userProxies[%d] 存在重复 ID：%s", i, p.ID)
			}
			seenProxyIDs[p.ID] = struct{}{}
		} else {
			p.ID = NewID("proxy")
		}
		p.Type = strings.ToUpper(strings.TrimSpace(p.Type))
		if p.Type != "HTTP" && p.Type != "SOCKS5" {
			return nil, fmt.Errorf("备份代理 userProxies[%d] 类型无效：%q", i, p.Type)
		}
		host, err := validateCanonicalUserProxyHost(p.Host)
		if err != nil {
			return nil, fmt.Errorf("备份代理 userProxies[%d] 主机地址无效：%w", i, err)
		}
		p.Host = host
		port, err := validateUserProxyPort(p.Port)
		if err != nil {
			return nil, fmt.Errorf("备份代理 userProxies[%d] 端口无效：%q", i, strings.TrimSpace(p.Port))
		}
		p.Port = port
		if err := validateUserProxyURL(p); err != nil {
			return nil, fmt.Errorf("备份代理 userProxies[%d] 地址无效：%w", i, err)
		}
		p.Name = strings.TrimSpace(p.Name)
		if p.CreatedAt.IsZero() {
			p.CreatedAt = time.Now()
		}
		proxies = append(proxies, p)
	}

	// Validate and prepare configs (normalizing channel keys and EntryIDs).
	seenConfigIDs := make(map[string]struct{}, len(payload.Configs))
	configs := make([]*PreparedConfigSave, 0, len(payload.Configs))
	for i, cfg := range payload.Configs {
		if cfg == nil {
			return nil, fmt.Errorf("备份配置 configs[%d] 不能为空", i)
		}
		if strings.TrimSpace(cfg.Title) == "" {
			return nil, fmt.Errorf("备份配置 configs[%d] 缺少标题", i)
		}
		if !isValidConfigType(cfg.Type) {
			return nil, fmt.Errorf("备份配置 configs[%d] 类型无效：%q", i, cfg.Type)
		}
		cfg.ID = strings.TrimSpace(cfg.ID)
		if cfg.ID != "" {
			if _, dup := seenConfigIDs[cfg.ID]; dup {
				return nil, fmt.Errorf("备份配置 configs[%d] 存在重复 ID：%s", i, cfg.ID)
			}
			seenConfigIDs[cfg.ID] = struct{}{}
		}
		cfg.Title = strings.TrimSpace(cfg.Title)
		cfg.ProxyID = strings.TrimSpace(cfg.ProxyID)

		origCreatedAt := cfg.CreatedAt
		origUpdatedAt := cfg.UpdatedAt
		for j := range cfg.Channels {
			if cfg.Channels[j] == nil {
				cfg.Channels[j] = model.Channel{}
			}
			cfg.Channels[j].EnsureKey()
		}
		p, err := PrepareConfigSave(cfg)
		if err != nil {
			return nil, fmt.Errorf("预处理备份配置 configs[%d] 失败：%w", i, err)
		}
		if !origCreatedAt.IsZero() {
			p.Config.CreatedAt = origCreatedAt
		}
		if !origUpdatedAt.IsZero() {
			p.Config.UpdatedAt = origUpdatedAt
		}
		configs = append(configs, p)
	}

	// Validate and canonicalize favorites (deduplicating by canonical key).
	favIndexByKey := make(map[string]int, len(payload.Favorites))
	favorites := make([]preparedFavorite, 0, len(payload.Favorites))
	for i, fav := range payload.Favorites {
		if len(fav.Channel) == 0 || !hasValidChannelIdentity(fav.Channel) {
			return nil, fmt.Errorf("备份收藏 favorites[%d] 缺少有效的频道流地址或标识", i)
		}
		cp := fav.Channel.Clone()
		canonicalKey := cp.RecomputeKey()
		cp[model.KeyEntryID] = canonicalKey
		data, err := json.Marshal(cp)
		if err != nil {
			return nil, fmt.Errorf("序列化备份收藏 favorites[%d] 失败：%w", i, err)
		}
		created := fav.CreatedAt.Unix()
		if fav.CreatedAt.IsZero() {
			created = time.Now().Unix()
		}
		pf := preparedFavorite{
			key:       canonicalKey,
			chJSON:    string(data),
			seq:       fav.Seq,
			createdAt: created,
		}
		if idx, exists := favIndexByKey[canonicalKey]; exists {
			favorites[idx] = pf
		} else {
			favIndexByKey[canonicalKey] = len(favorites)
			favorites = append(favorites, pf)
		}
	}

	// Validate settings keys.
	settingKeys := make([]string, 0, len(payload.Settings))
	settings := make(map[string]string, len(payload.Settings))
	for k, v := range payload.Settings {
		if strings.TrimSpace(k) == "" {
			return nil, errors.New("备份设置包含空键名")
		}
		settingKeys = append(settingKeys, k)
		settings[k] = v
	}
	slices.Sort(settingKeys)

	// Validate fusion calibrations (deduplicating by trimmed channel key).
	calIndexByKey := make(map[string]int, len(payload.FusionCalibrations))
	calibrations := make([]model.FusionCalibration, 0, len(payload.FusionCalibrations))
	for i, cal := range payload.FusionCalibrations {
		cal.ChannelKey = strings.TrimSpace(cal.ChannelKey)
		if cal.ChannelKey == "" {
			return nil, fmt.Errorf("备份音画校准 fusionCalibrations[%d] 缺少频道键", i)
		}
		if cal.VideoDelayMs < minFusionDelayMs || cal.VideoDelayMs > maxFusionDelayMs {
			return nil, fmt.Errorf("备份音画校准 fusionCalibrations[%d] 视频延迟超出范围：%d（允许 %d..%d ms）", i, cal.VideoDelayMs, minFusionDelayMs, maxFusionDelayMs)
		}
		if cal.AudioDelayMs < minFusionDelayMs || cal.AudioDelayMs > maxFusionDelayMs {
			return nil, fmt.Errorf("备份音画校准 fusionCalibrations[%d] 音频延迟超出范围：%d（允许 %d..%d ms）", i, cal.AudioDelayMs, minFusionDelayMs, maxFusionDelayMs)
		}
		if cal.UpdatedAt.IsZero() {
			cal.UpdatedAt = time.Now()
		}
		if idx, exists := calIndexByKey[cal.ChannelKey]; exists {
			calibrations[idx] = cal
		} else {
			calIndexByKey[cal.ChannelKey] = len(calibrations)
			calibrations = append(calibrations, cal)
		}
	}

	// Validate and canonicalize recently played entries (recomputing canonical header-distinct keys).
	recentIndexByKey := make(map[string]int, len(payload.RecentlyPlayed))
	recentlyPlayed := make([]preparedRecentlyPlay, 0, len(payload.RecentlyPlayed))
	for i, rec := range payload.RecentlyPlayed {
		if len(rec.Channel) == 0 || !hasValidChannelIdentity(rec.Channel) {
			return nil, fmt.Errorf("备份播放历史 recentlyPlayed[%d] 缺少有效的频道流地址或标识", i)
		}
		cp := rec.Channel.Clone()
		canonicalKey := cp.RecomputeKey()
		data, err := json.Marshal(cp)
		if err != nil {
			return nil, fmt.Errorf("序列化备份播放历史 recentlyPlayed[%d] 失败：%w", i, err)
		}
		playedAt := rec.PlayedAt.Unix()
		if rec.PlayedAt.IsZero() {
			playedAt = time.Now().Unix()
		}
		pr := preparedRecentlyPlay{
			key:      canonicalKey,
			configID: strings.TrimSpace(rec.ConfigID),
			chJSON:   string(data),
			seq:      rec.Seq,
			playedAt: playedAt,
		}
		if idx, exists := recentIndexByKey[canonicalKey]; exists {
			recentlyPlayed[idx] = pr
		} else {
			recentIndexByKey[canonicalKey] = len(recentlyPlayed)
			recentlyPlayed = append(recentlyPlayed, pr)
		}
	}

	// Validate playback progress entries (deduplicating by trimmed ID).
	progIndexByID := make(map[string]int, len(payload.PlaybackProgress))
	playbackProgress := make([]model.PlaybackProgress, 0, len(payload.PlaybackProgress))
	for i, prog := range payload.PlaybackProgress {
		prog.ID = strings.TrimSpace(prog.ID)
		if prog.ID == "" {
			return nil, fmt.Errorf("备份播放进度 playbackProgress[%d] 缺少标识 ID", i)
		}
		prog.Kind = strings.TrimSpace(prog.Kind)
		if prog.Kind == "" {
			prog.Kind = "network"
		}
		if math.IsNaN(prog.PositionSec) || math.IsInf(prog.PositionSec, 0) || prog.PositionSec < 0 || prog.PositionSec > maxPlaybackProgressSec {
			return nil, fmt.Errorf("备份播放进度 playbackProgress[%d] 播放位置无效：%v", i, prog.PositionSec)
		}
		if math.IsNaN(prog.DurationSec) || math.IsInf(prog.DurationSec, 0) || prog.DurationSec < 0 || prog.DurationSec > maxPlaybackProgressSec {
			return nil, fmt.Errorf("备份播放进度 playbackProgress[%d] 总时长无效：%v", i, prog.DurationSec)
		}
		if prog.DurationSec > 0 && prog.PositionSec > prog.DurationSec {
			prog.PositionSec = prog.DurationSec
		}
		if prog.UpdatedAt.IsZero() {
			prog.UpdatedAt = time.Now()
		}
		if idx, exists := progIndexByID[prog.ID]; exists {
			playbackProgress[idx] = prog
		} else {
			progIndexByID[prog.ID] = len(playbackProgress)
			playbackProgress = append(playbackProgress, prog)
		}
	}

	return &preparedBackup{
		configs:          configs,
		favorites:        favorites,
		proxies:          proxies,
		settingKeys:      settingKeys,
		settings:         settings,
		calibrations:     calibrations,
		recentlyPlayed:   recentlyPlayed,
		playbackProgress: playbackProgress,
	}, nil
}

func isValidConfigType(t model.ConfigType) bool {
	switch t {
	case model.ConfigTypeRemote,
		model.ConfigTypeLocal,
		model.ConfigTypeBlank,
		model.ConfigTypeLike,
		model.ConfigTypeAll,
		model.ConfigTypeXtream,
		model.ConfigTypeStalker,
		model.ConfigTypeMerge:
		return true
	default:
		return false
	}
}

func hasValidChannelIdentity(ch model.Channel) bool {
	return ch.URL() != "" ||
		ch.FusionIdentity() != "" ||
		strings.TrimSpace(ch[model.KeyStalkerCmd]) != "" ||
		strings.TrimSpace(ch[model.KeyStreamID]) != ""
}

func listConfigsQuery(q sqlQueryer) ([]*model.Config, error) {
	const query = `
SELECT
	id, title, config_type, remote_url, username, password, epg_url,
	url_tvgs_json, catchup, catchup_source, headers_json, meta_data_json, extra_info,
	channels_json, category_list_json, ban_category_list_json, selected_category,
	channel_count, seq, refresh_interval, auto_refresh, auto_refresh_preview,
	no_preview, hide_delay, archive, invalid, exp_date, merge_source_ids_json,
	proxy_id, selected, rev, created_at, updated_at
FROM configs
ORDER BY seq ASC, created_at ASC, id ASC;
`
	rows, err := q.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*model.Config, 0)
	for rows.Next() {
		cfg, err := scanConfig(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, cfg)
	}
	return out, rows.Err()
}

func listFavoritesQuery(q sqlQueryer) ([]model.Favorite, error) {
	rows, err := q.Query(`SELECT key, channel_json, seq, created_at FROM favorites ORDER BY seq ASC, created_at DESC, key ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.Favorite, 0)
	for rows.Next() {
		var fav model.Favorite
		var chJSON string
		var created int64
		if err := rows.Scan(&fav.Key, &chJSON, &fav.Seq, &created); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(chJSON), &fav.Channel)
		if fav.Channel == nil {
			fav.Channel = model.Channel{}
		}
		canonicalKey := fav.Channel.RecomputeKey()
		fav.Key = canonicalKey
		fav.Channel[model.KeyEntryID] = canonicalKey
		fav.CreatedAt = time.Unix(created, 0)
		out = append(out, fav)
	}
	return out, rows.Err()
}

func listUserProxiesQuery(q sqlQueryer) ([]model.UserProxy, error) {
	rows, err := q.Query(
		`SELECT id, name, proxy_type, host, port, username, password, seq, created_at
		 FROM user_proxies
		 ORDER BY seq ASC, created_at ASC, id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.UserProxy, 0)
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

func listSettingsQuery(q sqlQueryer) (map[string]string, error) {
	rows, err := q.Query(`SELECT k, v FROM kv_settings ORDER BY k ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func listFusionCalibrationsQuery(q sqlQueryer) ([]model.FusionCalibration, error) {
	rows, err := q.Query(
		`SELECT channel_key, video_delay_ms, audio_delay_ms, updated_at
		 FROM fusion_calibration
		 ORDER BY channel_key ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.FusionCalibration, 0)
	for rows.Next() {
		var cal model.FusionCalibration
		var videoRaw, audioRaw any
		var updatedUnix int64
		if err := rows.Scan(&cal.ChannelKey, &videoRaw, &audioRaw, &updatedUnix); err != nil {
			return nil, err
		}
		cal.VideoDelayMs = decodeSQLiteClampedInt(videoRaw, minFusionDelayMs, maxFusionDelayMs)
		cal.AudioDelayMs = decodeSQLiteClampedInt(audioRaw, minFusionDelayMs, maxFusionDelayMs)
		cal = sanitizeFusionCalibration(cal)
		cal.UpdatedAt = time.Unix(updatedUnix, 0)
		out = append(out, cal)
	}
	return out, rows.Err()
}

func listRecentlyPlayedQuery(q sqlQueryer) ([]model.RecentlyPlay, error) {
	rows, err := q.Query(
		`SELECT key, config_id, channel_json, seq, played_at
		 FROM recently_play
		 ORDER BY played_at DESC, seq DESC, key ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.RecentlyPlay, 0)
	for rows.Next() {
		var rec model.RecentlyPlay
		var chJSON string
		var playedUnix int64
		if err := rows.Scan(&rec.Key, &rec.ConfigID, &chJSON, &rec.Seq, &playedUnix); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(chJSON), &rec.Channel)
		if rec.Channel == nil {
			rec.Channel = model.Channel{}
		}
		rec.Key = rec.Channel.RecomputeKey()
		rec.PlayedAt = time.Unix(playedUnix, 0)
		out = append(out, rec)
	}
	return out, rows.Err()
}

func listPlaybackProgressQuery(q sqlQueryer) ([]model.PlaybackProgress, error) {
	rows, err := q.Query(
		`SELECT id, kind, position_sec, duration_sec, updated_at
		 FROM playback_progress
		 ORDER BY updated_at DESC, id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.PlaybackProgress, 0)
	for rows.Next() {
		var prog model.PlaybackProgress
		var posRaw, durRaw any
		var updatedUnix int64
		if err := rows.Scan(&prog.ID, &prog.Kind, &posRaw, &durRaw, &updatedUnix); err != nil {
			return nil, err
		}
		prog.PositionSec = decodeSQLiteFloat(posRaw)
		prog.DurationSec = decodeSQLiteFloat(durRaw)
		prog = sanitizePlaybackProgress(prog)
		prog.UpdatedAt = time.Unix(updatedUnix, 0)
		out = append(out, prog)
	}
	return out, rows.Err()
}
