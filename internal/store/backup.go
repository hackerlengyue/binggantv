package store

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/MoeForge/moego/json"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/idna"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/store/fileops"
)

const (
	currentBackupVersion = 1

	// MaxBackupBytes bounds the serialized backup on export and restore.
	MaxBackupBytes   = 128 << 20
	maxBackupRecords = 100_000
	maxBackupConfigs = 4096

	// maxBackupTotalChannels bounds the channels a restore may materialize across every
	// config, last-play snapshot, favorite, history row and alternate route. A backup can stay
	// under MaxBackupBytes while decoding into enough records to exhaust the SQLite WASM heap.
	maxBackupTotalChannels = 200_000
	maxBackupChannels      = maxBackupTotalChannels

	// maxBackupChannelPayloadBytes bounds the estimated size of decoded channel data.
	maxBackupChannelPayloadBytes = 64 << 20

	maxBackupJSONDepth = 32
	maxBackupStringLen = 64 << 10
	maxBackupSubRoutes = m3u.MaxSubChannelsPerChannel
	// Route JSON is charged both as a channel field and as decoded routes.
	maxBackupSubRoutesBytes = maxBackupChannelPayloadBytes / 2
	maxBackupRouteKeys      = 128
	maxBackupEPGURLs        = m3u.MaxConfigEPGURLs

	// maxBackupJSONTokens bounds the total number of JSON tokens the validator walks, so a
	// tiny-but-pathological payload (an array of millions of empty objects, or deeply nested
	// empty arrays) is rejected in the pre-scan instead of materializing hundreds of MiB of
	// interface values in json.Unmarshal. MaxBackupBytes alone does not bound that: a 128 MiB
	// payload of "{}," holds ~32M objects.
	maxBackupJSONTokens = 4_000_000

	maxBackupSettings        = 256
	maxBackupSettingKeyLen   = 128
	maxBackupSettingValueLen = 1 << 20
)

// PublishExportFile atomically publishes a closed staging file in the destination
// directory. The staging file's protected permissions travel with it.
func PublishExportFile(staged, dst string) error { return fileops.Replace(staged, dst) }

var ErrBackupTooLarge = fmt.Errorf("备份内容超过上限（最大 %d MiB）", MaxBackupBytes>>20)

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
	"browserBookmarks":   {},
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
	BrowserBookmarks   []model.BrowserBookmark   `json:"browserBookmarks,omitempty"`
}

// BackupRestoreSummary reports the number of records restored by ImportBackup.
type BackupRestoreSummary struct {
	Configs          int
	Favorites        int
	UserProxies      int
	Settings         int
	RecentlyPlayed   int
	PlaybackProgress int
	BrowserBookmarks int
}

// MarshalJSON normalizes nil collections to empty ones, so a payload built in memory never
// serializes a data section as JSON null. ImportBackup rejects null required sections, and
// in Go a nil slice is the natural "no records" value rather than a request to skip a
// section; normalizing here keeps the writer and the validator consistent.
func (p BackupPayload) MarshalJSON() ([]byte, error) {
	return json.Marshal(p.forJSON())
}

type backupPayloadJSON BackupPayload

func (p BackupPayload) forJSON() backupPayloadJSON {
	out := backupPayloadJSON(p)
	if out.Settings == nil {
		out.Settings = map[string]string{}
	}
	if out.Configs == nil {
		out.Configs = []*model.Config{}
	}
	if out.Favorites == nil {
		out.Favorites = []model.Favorite{}
	}
	if out.UserProxies == nil {
		out.UserProxies = []model.UserProxy{}
	}
	if out.FusionCalibrations == nil {
		out.FusionCalibrations = []model.FusionCalibration{}
	}
	if out.RecentlyPlayed == nil {
		out.RecentlyPlayed = []model.RecentlyPlay{}
	}
	if out.PlaybackProgress == nil {
		out.PlaybackProgress = []model.PlaybackProgress{}
	}
	return out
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

// recoverBackupPanic converts a recoverable Go panic, including SQLite's NOMEM panic, into
// an operation error. Register it before transaction cleanup so cleanup runs first.
func recoverBackupPanic(op string, err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("backup %s aborted: %v", op, r)
	}
}

// ExportBackup reads all configs, favorites, user_proxies, kv_settings, fusion_calibration,
// recently_play, and playback_progress rows inside a single read snapshot transaction and
// returns an indented JSON backup payload.
func (s *Store) ExportBackup() (data []byte, err error) {
	defer recoverBackupPanic("export", &err)
	if s == nil || s.db == nil {
		return nil, errors.New("store is closed")
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin backup export snapshot: %w", err)
	}
	defer tx.Rollback()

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
	for key := range settings {
		if !isBackupSettingKey(key) {
			delete(settings, key)
		}
	}
	if err := normalizeBackupProxyAddr(settings, proxies); err != nil {
		return nil, err
	}
	calibrations, err := listFusionCalibrationsQuery(tx)
	if err != nil {
		return nil, fmt.Errorf("export fusion calibrations: %w", err)
	}
	budget := &backupChannelBudget{}
	recentlyPlayed, err := listRecentlyPlayedQuery(tx, budget)
	if err != nil {
		return nil, fmt.Errorf("export recently played: %w", err)
	}
	playbackProgress, err := listPlaybackProgressQuery(tx)
	if err != nil {
		return nil, fmt.Errorf("export playback progress: %w", err)
	}
	bookmarks, err := listBrowserBookmarksQuery(tx)
	if err != nil {
		return nil, fmt.Errorf("export browser bookmarks: %w", err)
	}
	payload := BackupPayload{
		Version:            currentBackupVersion,
		ExportedAt:         time.Now().UTC(),
		Settings:           settings,
		Favorites:          favorites,
		UserProxies:        proxies,
		FusionCalibrations: calibrations,
		RecentlyPlayed:     recentlyPlayed,
		PlaybackProgress:   playbackProgress,
		BrowserBookmarks:   bookmarks,
	}
	for _, fav := range favorites {
		if err := budget.prepareExportChannel(fav.Channel, exportChannelContext{allowLocal: true}, 0); err != nil {
			return nil, err
		}
	}
	// The config section is emitted directly from the snapshot, one row at a time.
	var buf bytes.Buffer
	var rawSize int64
	if err := tx.QueryRow(`SELECT coalesce(sum(octet_length(channels_json)),0) FROM configs`).Scan(&rawSize); err != nil {
		return nil, err
	}
	buf.Grow(int(min(rawSize, 8<<20)))
	configs := jsonv2.MarshalToFunc(func(enc *jsontext.Encoder, _ []*model.Config) error {
		return writeBackupConfigs(tx, enc, budget)
	})
	dst := &backupSizeWriter{dst: &buf}
	err = jsonv2.MarshalWrite(dst, payload.forJSON(), stdjson.DefaultOptionsV1(), jsontext.WithIndent("  "), jsonv2.WithMarshalers(configs))
	if err != nil {
		return nil, fmt.Errorf("marshal backup payload: %w", err)
	}
	if err := tx.Rollback(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

type backupSizeWriter struct {
	dst io.Writer
	n   int
}

func (w *backupSizeWriter) Write(p []byte) (int, error) {
	if len(p) > MaxBackupBytes-w.n {
		return 0, ErrBackupTooLarge
	}
	n, err := w.dst.Write(p)
	w.n += n
	return n, err
}

type preparedFavorite struct {
	canonicalKey string
	key          string
	chJSON       string
	seq          int
	createdAt    int64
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
	bookmarks        []model.BrowserBookmark
}

// backupChannelBudget tracks the same decoded channel footprint on export and restore.
type backupChannelBudget struct {
	count int
	bytes int
}

func (b *backupChannelBudget) charge(bytesPerRecord int) error {
	b.count++
	if b.count > maxBackupTotalChannels {
		return fmt.Errorf("备份频道数量超过上限（最大 %d）", maxBackupTotalChannels)
	}
	b.bytes += bytesPerRecord
	if b.bytes > maxBackupChannelPayloadBytes {
		return fmt.Errorf("备份频道数据超过上限（最大 %d MiB）", maxBackupChannelPayloadBytes>>20)
	}
	return nil
}

type exportChannelContext struct {
	allowLocal bool
	merged     bool
}

func (b *backupChannelBudget) prepareExportChannel(ch model.Channel, ctx exportChannelContext, depth int) error {
	if err := b.charge(channelSnapshotBytes(ch)); err != nil {
		return err
	}
	// readBackupRoute enforces the nested field limits. The serialized route list
	// itself has a separate, larger limit checked by walkBackupRoutes.
	if depth == 0 {
		for key, value := range ch {
			if len(key) > maxBackupStringLen || (key != model.KeySubChannels && len(value) > maxBackupStringLen) {
				return fmt.Errorf("备份字符串过长（最大 %d 字节）", maxBackupStringLen)
			}
		}
	}
	ctx.allowLocal = channelAllowsLocal(ch, ctx.allowLocal)
	ctx.merged = ctx.merged || strings.TrimSpace(ch[model.KeyMergeSourceID]) != ""
	if ctx.merged && !ctx.allowLocal {
		// Older merge snapshots copied artwork relative to a local member's playlist.
		// Strip every local reference (file URL, POSIX/drive path, or UNC share) so a
		// legacy merged config exports cleanly; tampered remote file:// artwork is
		// still rejected by normalizeBackupChannelLogo below.
		logo := ch[model.KeyTvgLogo]
		if !hasControlChars(logo) && isBackupLocalMediaURL(strings.TrimSpace(logo)) {
			delete(ch, model.KeyTvgLogo)
		}
	}
	if err := normalizeBackupChannelLogo(ch, ctx.allowLocal); err != nil {
		return err
	}
	return walkBackupRoutes(ch, depth, func(route model.Channel, depth int) error {
		return b.prepareExportChannel(route, ctx, depth)
	})
}

// ImportBackup strictly validates raw JSON and applies the backup atomically inside a single SQLite
// transaction according to mode (BackupRestoreMerge or BackupRestoreReplace).
func (s *Store) ImportBackup(raw []byte, mode BackupRestoreMode) (summary BackupRestoreSummary, err error) {
	defer recoverBackupPanic("import", &err)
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
	revRows, err := tx.Query(`SELECT id, rev FROM configs`)
	if err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("read existing config revs: %w", err)
	}
	defer revRows.Close()
	for revRows.Next() {
		var id string
		var rev int64
		if err := revRows.Scan(&id, &rev); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("scan existing config rev: %w", err)
		}
		existingRevByID[id] = rev
	}
	if err := revRows.Close(); err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("close existing config revs: %w", err)
	}
	if err := revRows.Err(); err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("iterate existing config revs: %w", err)
	}
	// Read the persistent monotonic sequence before a replace-restore clears kv_settings.
	// It already accounts for MAX(configs.rev), so every restored config can be allocated a
	// revision strictly above any revision ever issued for the same ID.
	revSeq, err := configRevSeqValueTx(tx)
	if err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("read config rev sequence: %w", err)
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
			"browser_bookmarks",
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
			return BackupRestoreSummary{}, fmt.Errorf("import user proxy: %w", err)
		}
	}

	// Resolve proxy references after the upserts so Merge recognizes target-only proxies.
	validProxyIDs, err := userProxyIDsTx(tx)
	if err != nil {
		return BackupRestoreSummary{}, err
	}
	keepProxyID := func(id string) bool {
		if id == "" || id == directProxyChoice {
			return true
		}
		_, ok := validProxyIDs[id]
		return ok
	}
	prep.scrubDanglingProxyReferences(keepProxyID)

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
		baseRev := max(existingRevByID[p.Config.ID], revSeq, 0)
		if baseRev == math.MaxInt64 {
			return BackupRestoreSummary{}, errors.New("config revision exhausted")
		}
		nextRev := baseRev + 1
		if err := execRestoreConfig(tx, p, updateSelected, nextRev); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("import config: %w", err)
		}
		revSeq = p.Config.Rev
	}
	if _, err := reconcileSelectionTx(tx, false); err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("reconcile config selection: %w", err)
	}

	legacyFavorites := false
	for _, fav := range prep.favorites {
		legacyFavorites = legacyFavorites || fav.key != fav.canonicalKey
		if _, err := tx.Exec(
			`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET
				channel_json=excluded.channel_json,
				seq=excluded.seq,
				created_at=excluded.created_at`,
			fav.key, fav.chJSON, fav.seq, fav.createdAt,
		); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("import favorite: %w", err)
		}
	}

	if legacyFavorites {
		// Older opens also read this marker. A store containing legacy keys must rerun the
		// existing migration rather than assume every key is canonical. The marker must stay
		// below 4: a version 4 build (this build included) treats user_version 4 as fully
		// migrated, so writing 4 would make it skip the legacy-favorite repair. Versions at or
		// above 4 rerun their whole migration block for any stored version below their own, so
		// 3 makes each of them repair the restored rows on the next Open.
		version, err := schemaVersion(tx)
		if err != nil {
			return BackupRestoreSummary{}, err
		}
		if version > legacyFavoritesPendingSchemaVersion {
			if err := setSchemaVersion(tx, legacyFavoritesPendingSchemaVersion); err != nil {
				return BackupRestoreSummary{}, err
			}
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
			return BackupRestoreSummary{}, fmt.Errorf("import fusion calibration: %w", err)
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
			return BackupRestoreSummary{}, fmt.Errorf("import recently played: %w", err)
		}
	}

	if mode == BackupRestoreMerge {
		// Ordinary snapshot writes and older releases can leave dangling bindings in target rows.
		// Check after the upserts so a replaced row is only written once.
		if err := scrubExistingBackupProxyReferences(tx, keepProxyID, &revSeq); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("scrub existing proxy references: %w", err)
		}
	}
	// Preserve the revision sequence even after Replace clears kv_settings.
	if err := bumpConfigRevSeqTx(tx, revSeq); err != nil {
		return BackupRestoreSummary{}, err
	}

	for _, prog := range prep.playbackProgress {
		if _, err := tx.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET
				kind=excluded.kind,
				position_sec=excluded.position_sec,
				duration_sec=excluded.duration_sec,
				updated_at=excluded.updated_at
			 WHERE excluded.updated_at > playback_progress.updated_at OR ?`,
			prog.ID, prog.Kind, prog.PositionSec, prog.DurationSec, prog.UpdatedAt.Unix(),
			mode == BackupRestoreReplace,
		); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("import playback progress: %w", err)
		}
	}

	for _, b := range prep.bookmarks {
		var iconUnix int64
		if !b.IconModifiedAt.IsZero() {
			iconUnix = b.IconModifiedAt.Unix()
		}
		if _, err := tx.Exec(
			`INSERT INTO browser_bookmarks (record_id, title, url, icon_url, position, is_removed, modified_at, icon_modified_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(record_id) DO UPDATE SET
				title=excluded.title,
				url=excluded.url,
				icon_url=excluded.icon_url,
				position=excluded.position,
				is_removed=excluded.is_removed,
				modified_at=excluded.modified_at,
				icon_modified_at=excluded.icon_modified_at
			 WHERE (excluded.modified_at, excluded.is_removed) >= (browser_bookmarks.modified_at, browser_bookmarks.is_removed)`,
			b.RecordID, b.Title, b.URL, b.IconURL, b.Position, boolToInt(b.IsRemoved), b.ModifiedAt.Unix(), iconUnix,
		); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("import browser bookmark: %w", err)
		}
	}
	// A backup may carry the same page twice under different record IDs, or be merged into a
	// store that already holds it, and several backups together can exceed the active cap.
	// Re-apply the invariants UpsertBrowserBookmark enforces on every normal write inside the
	// same transaction, so a restored store never exposes duplicate tiles or >100 bookmarks.
	if err := reconcileBrowserBookmarksTx(tx); err != nil {
		return BackupRestoreSummary{}, err
	}

	if err := tx.Commit(); err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("commit backup import: %w", err)
	}
	// writeConfigRow persists every archived config as selected=0 and must not mutate the
	// prepared snapshot before the transaction commits. Mirror that committed invariant onto
	// the prepared configs now that the restore is durable.
	for _, p := range prep.configs {
		if p.Config.Archive {
			p.Config.Selected = false
		}
	}
	// A restore writes proxies, configs and the settings blob straight into the WAL, so the
	// sidecars must be re-restricted immediately rather than at the next Open.
	s.tightenSidecarPermissions()

	return BackupRestoreSummary{
		Configs:          len(prep.configs),
		Favorites:        len(prep.favorites),
		UserProxies:      len(prep.proxies),
		Settings:         len(prep.settingKeys),
		RecentlyPlayed:   len(prep.recentlyPlayed),
		PlaybackProgress: len(prep.playbackProgress),
		BrowserBookmarks: len(prep.bookmarks),
	}, nil
}

// userProxyIDsTx returns the set of user_proxies IDs that exist inside the caller's transaction.
func userProxyIDsTx(ex sqlQueryer) (map[string]struct{}, error) {
	rows, err := ex.Query(`SELECT id FROM user_proxies`)
	if err != nil {
		return nil, fmt.Errorf("read user proxy ids: %w", err)
	}
	defer rows.Close()
	ids := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan user proxy id: %w", err)
		}
		ids[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate user proxy ids: %w", err)
	}
	return ids, nil
}

// scrubDanglingProxyReferences updates the prepared columns before they are written.
func (p *preparedBackup) scrubDanglingProxyReferences(keep func(string) bool) {
	for _, prepped := range p.configs {
		cfg := prepped.Config
		if !keep(strings.TrimSpace(cfg.ProxyID)) {
			cfg.ProxyID = ""
		}
		// channelsJSON and lastPlayJSON are the marshaled columns execRestoreConfig writes, so
		// they — not cfg.Channels/cfg.LastPlay — are what a scrub has to fix. Re-marshaling only a
		// value that actually lost a reference keeps an untouched playlist byte-identical.
		if next, changed := scrubChannelListProxyIDs(cfg.Channels, keep); changed {
			cfg.Channels = next
			prepped.channelsJSON = mustMarshalJSON(next, "[]")
		}
		if next, changed := scrubChannelProxyID(cfg.LastPlay, keep); changed {
			cfg.LastPlay = next
			prepped.lastPlayJSON = mustMarshalJSON(next, "{}")
		}
	}
	for i := range p.favorites {
		fav := &p.favorites[i]
		fav.chJSON, _ = scrubBackupChannelJSON(fav.chJSON, keep)
	}
	for i := range p.recentlyPlayed {
		rec := &p.recentlyPlayed[i]
		rec.chJSON, _ = scrubBackupChannelJSON(rec.chJSON, keep)
	}
}

// scrubExistingBackupProxyReferences repairs target rows left by earlier writes. Only copy
// candidate keys from SQLite so a large target playlist can be processed one config at a time.
func scrubExistingBackupProxyReferences(tx *sql.Tx, keep func(string) bool, revSeq *int64) error {
	const matchChannels = "(instr(channels_json, ?) > 0 OR instr(channels_json, ?) > 0)"
	const matchLastPlay = "(instr(last_play_json, ?) > 0 OR instr(last_play_json, ?) > 0)"
	ids, err := backupProxyCandidateKeys(tx, `SELECT id FROM configs AS c LEFT JOIN config_last_play lp ON lp.config_id=c.id
		WHERE (proxy_id NOT IN ('', ?) AND NOT EXISTS (SELECT 1 FROM user_proxies WHERE id = c.proxy_id))
		OR `+matchChannels+` OR `+matchLastPlay, directProxyChoice,
		model.KeySourceProxyID, model.KeySubChannels, model.KeySourceProxyID, model.KeySubChannels)
	if err != nil {
		return err
	}
	for _, id := range ids {
		var proxyID, channelsJSON, lastPlayJSON string
		if err := tx.QueryRow(`SELECT proxy_id, channels_json, COALESCE(lp.last_play_json,'') FROM configs LEFT JOIN config_last_play lp ON lp.config_id=configs.id WHERE id = ?`, id).
			Scan(&proxyID, &channelsJSON, &lastPlayJSON); err != nil {
			return err
		}
		proxyChanged := !keep(strings.TrimSpace(proxyID))
		if proxyChanged {
			proxyID = ""
		}
		var channelsChanged bool
		if strings.Contains(channelsJSON, model.KeySourceProxyID) || strings.Contains(channelsJSON, model.KeySubChannels) {
			var channels []model.Channel
			if err := json.Unmarshal([]byte(channelsJSON), &channels); err == nil {
				if next, changed := scrubChannelListProxyIDs(channels, keep); changed {
					channelsJSON = mustMarshalJSON(next, "[]")
					channelsChanged = true
				}
			}
		}
		lastPlayJSON, lastPlayChanged := scrubBackupChannelJSON(lastPlayJSON, keep)
		if !proxyChanged && !channelsChanged && !lastPlayChanged {
			continue
		}
		if *revSeq == math.MaxInt64 {
			return errors.New("config revision exhausted")
		}
		nextRev := *revSeq + 1
		if _, err := tx.Exec(`UPDATE configs SET proxy_id = ?, channels_json = ?, rev = ? WHERE id = ?`,
			proxyID, channelsJSON, nextRev, id); err != nil {
			return err
		}
		if lastPlayChanged {
			if _, err := tx.Exec(`UPDATE config_last_play SET last_play_json=? WHERE config_id=?`, lastPlayJSON, id); err != nil {
				return err
			}
		}
		*revSeq = nextRev
	}

	for _, table := range []string{"favorites", "recently_play"} {
		keys, err := backupProxyCandidateKeys(tx,
			`SELECT key FROM `+table+` WHERE instr(channel_json, ?) > 0 OR instr(channel_json, ?) > 0`,
			model.KeySourceProxyID, model.KeySubChannels)
		if err != nil {
			return err
		}
		for _, key := range keys {
			var raw string
			if err := tx.QueryRow(`SELECT channel_json FROM `+table+` WHERE key = ?`, key).Scan(&raw); err != nil {
				return err
			}
			if next, changed := scrubBackupChannelJSON(raw, keep); changed {
				if _, err := tx.Exec(`UPDATE `+table+` SET channel_json = ? WHERE key = ?`, next, key); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func backupProxyCandidateKeys(tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func scrubBackupChannelJSON(raw string, keep func(string) bool) (string, bool) {
	if !strings.Contains(raw, model.KeySourceProxyID) && !strings.Contains(raw, model.KeySubChannels) {
		return raw, false
	}
	var ch model.Channel
	if err := json.Unmarshal([]byte(raw), &ch); err != nil {
		return raw, false
	}
	if next, changed := scrubChannelProxyID(ch, keep); changed {
		if data, err := marshalScrubbedChannel(ch, next); err == nil {
			return string(data), true
		}
	}
	return raw, false
}

// marshalScrubbedChannel retains the original channel key when writing a repaired snapshot.
func marshalScrubbedChannel(original, scrubbed model.Channel) ([]byte, error) {
	if key, hadKey := original[model.KeyChannelKey]; hadKey {
		scrubbed[model.KeyChannelKey] = key
	}
	return json.Marshal(scrubbed)
}

// scrubChannelListProxyIDs scrubs every channel in chs and reports whether any of them changed.
// The input slice is only replaced lazily, so an unaffected playlist is returned untouched.
func scrubChannelListProxyIDs(chs []model.Channel, keep func(string) bool) ([]model.Channel, bool) {
	next := chs
	changed := false
	for i := range chs {
		scrubbed, chChanged := scrubChannelProxyID(chs[i], keep)
		if !chChanged {
			continue
		}
		if !changed {
			next = make([]model.Channel, len(chs))
			copy(next, chs)
			changed = true
		}
		next[i] = scrubbed
	}
	return next, changed
}

// scrubChannelProxyID checks each route independently and preserves its other fields.
func scrubChannelProxyID(ch model.Channel, keep func(string) bool) (model.Channel, bool) {
	next := ch
	changed := !keep(strings.TrimSpace(ch[model.KeySourceProxyID]))
	if changed {
		next = ch.Clone()
		delete(next, model.KeySourceProxyID)
	}
	// Decode the stored route list directly to preserve deeper routes and their keys.
	if raw := ch[model.KeySubChannels]; raw != "" {
		var subs []model.Channel
		if err := json.Unmarshal([]byte(raw), &subs); err == nil {
			if scrubbed, subChanged := scrubChannelListProxyIDs(subs, keep); subChanged {
				if !changed {
					next = ch.Clone()
				}
				next[model.KeySubChannels] = mustMarshalJSON(scrubbed, "[]")
				changed = true
			}
		}
	}
	return next, changed
}

// bookmarkRestoreRow is one browser_bookmarks row read back inside the restore
// transaction so the active set can be reconciled after a merge.
type bookmarkRestoreRow struct {
	recordID string
	url      string
	position float64
	modified int64
}

// bookmarkRestoreListOrder orders rows the way ListBrowserBookmarks presents
// them (position ASC, modified_at DESC, record_id ASC), so trimming and tie
// breaking always agree with what the user sees.
func bookmarkRestoreListOrder(a, b bookmarkRestoreRow) int {
	if a.position != b.position {
		if a.position < b.position {
			return -1
		}
		return 1
	}
	if a.modified != b.modified {
		if a.modified > b.modified {
			return -1
		}
		return 1
	}
	return strings.Compare(a.recordID, b.recordID)
}

// bookmarkRestoreWinner reports whether a should represent a shared normalized
// URL instead of b: the most recently modified row wins, with list order as the
// deterministic tie break.
func bookmarkRestoreWinner(a, b bookmarkRestoreRow) bool {
	if a.modified != b.modified {
		return a.modified > b.modified
	}
	return bookmarkRestoreListOrder(a, b) < 0
}

// reconcileBrowserBookmarksTx re-applies the invariants UpsertBrowserBookmark
// maintains on every normal write, after a backup merge may have introduced rows
// that violate them: at most one active row per normalized URL and at most
// MaxBrowserBookmarks active rows. Duplicate losers and cap overflow are
// soft-deleted (tombstoned) in the same transaction, so a later restore of the
// same backup cannot resurrect them as extra active tiles and the trim stays
// deterministic.
func reconcileBrowserBookmarksTx(tx *sql.Tx) error {
	rows, err := tx.Query(
		`SELECT record_id, url, position, modified_at FROM browser_bookmarks
		 WHERE is_removed = 0
		 ORDER BY position ASC, modified_at DESC, record_id ASC`,
	)
	if err != nil {
		return fmt.Errorf("read active browser bookmarks: %w", err)
	}
	defer rows.Close()
	active := make([]bookmarkRestoreRow, 0)
	for rows.Next() {
		var row bookmarkRestoreRow
		var posRaw any
		if err := rows.Scan(&row.recordID, &row.url, &posRaw, &row.modified); err != nil {
			return fmt.Errorf("scan active browser bookmark: %w", err)
		}
		row.position = sanitizeBookmarkPosition(decodeSQLiteFloat(posRaw))
		active = append(active, row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate active browser bookmarks: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close active browser bookmarks: %w", err)
	}
	if len(active) < 2 {
		return nil
	}

	winners := make(map[string]bookmarkRestoreRow, len(active))
	losers := make([]bookmarkRestoreRow, 0, len(active))
	for _, row := range active {
		key := row.url
		if normalized, normErr := model.ValidateBookmarkURL(row.url); normErr == nil {
			key = normalized
		}
		current, exists := winners[key]
		if !exists {
			winners[key] = row
			continue
		}
		if bookmarkRestoreWinner(row, current) {
			winners[key] = row
			losers = append(losers, current)
		} else {
			losers = append(losers, row)
		}
	}

	survivors := make([]bookmarkRestoreRow, 0, len(winners))
	for _, row := range winners {
		survivors = append(survivors, row)
	}
	slices.SortFunc(survivors, bookmarkRestoreListOrder)
	if len(survivors) > MaxBrowserBookmarks {
		losers = append(losers, survivors[MaxBrowserBookmarks:]...)
	}

	for _, loser := range losers {
		if _, err := tx.Exec(
			`UPDATE browser_bookmarks SET is_removed = 1 WHERE record_id = ? AND is_removed = 0`,
			loser.recordID,
		); err != nil {
			return fmt.Errorf("reconcile browser bookmark: %w", err)
		}
	}
	return nil
}

func execRestoreConfig(ex sqlExecer, p *PreparedConfigSave, updateSelected bool, targetRev int64) error {
	return writeConfigRow(ex, p, updateSelected, targetRev, true, false)
}

func validateBackupJSON(raw []byte) error {
	return scanBackupJSON(raw, nil)
}

// scanBackupJSON checks object names and collection sizes before materializing
// application records. jsontext rejects duplicate names, including escaped equivalents.
//
// It also enforces a total token budget and the settings egress bounds (key/value lengths and
// member count), so a crafted backup fails here — before json.UnmarshalNoCopy allocates a
// decoded value per element — rather than after.
func scanBackupJSON(raw []byte, sections map[string][]byte) error {
	// A bytes.Buffer lets jsontext scan the existing bytes without buffering a second copy.
	dec := jsontext.NewDecoder(bytes.NewBuffer(raw))
	var section string
	var configChannels, configLastPlay, configURLTvgs, subChannels bool
	var sectionStart int64
	var records, channels, epgURLs, tokens int
	for {
		depth := dec.StackDepth()
		parent, count := dec.StackIndex(depth)
		start := dec.InputOffset()
		token, err := dec.ReadToken()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			if errors.Is(err, jsontext.ErrDuplicateName) {
				return jsontext.ErrDuplicateName
			}
			return fmt.Errorf("无效的 JSON（字节 %d）", start)
		}
		tokens++
		if tokens > maxBackupJSONTokens || (parent == jsontext.KindBeginObject && count/2 > maxBackupRecords) {
			return fmt.Errorf("备份 JSON 元素数量超过上限（最大 %d 个标记或每对象 %d 个成员）", maxBackupJSONTokens, maxBackupRecords)
		}
		if dec.StackDepth() > maxBackupJSONDepth {
			return errors.New("备份 JSON 嵌套超出上限")
		}
		if depth == 0 && count != 0 {
			return errors.New("备份必须包含单个 JSON 对象")
		}
		kind := token.Kind()
		if sections != nil {
			switch {
			case depth == 1 && parent == jsontext.KindBeginObject && count%2 != 0:
				sectionStart = start
				if kind != jsontext.KindBeginObject && kind != jsontext.KindBeginArray {
					sections[section] = bytes.TrimLeft(raw[sectionStart:dec.InputOffset()], " \t\r\n:")
				}
			case depth == 2 && (kind == jsontext.KindEndObject || kind == jsontext.KindEndArray):
				sections[section] = bytes.TrimLeft(raw[sectionStart:dec.InputOffset()], " \t\r\n:")
			}
		}
		if kind == jsontext.KindEndObject || kind == jsontext.KindEndArray {
			continue
		}
		name := parent == jsontext.KindBeginObject && count%2 == 0
		channelObject := parent == jsontext.KindBeginObject &&
			((section == "configs" && ((depth == 5 && configChannels) || (depth == 4 && configLastPlay))) ||
				(depth == 4 && (section == "favorites" || section == "recentlyPlayed")))
		if channelObject && name && count/2 >= maxBackupRouteKeys {
			return errors.New("备份频道字段数量超过上限")
		}
		if depth == 2 && (parent == jsontext.KindBeginArray || name) {
			records++
			if records > maxBackupRecords {
				return fmt.Errorf("备份记录数量超过上限（最大 %d）", maxBackupRecords)
			}
		}
		if depth == 2 && parent == jsontext.KindBeginArray && section == "configs" && count >= maxBackupConfigs {
			return fmt.Errorf("备份配置数量超过上限（最大 %d）", maxBackupConfigs)
		}
		if depth == 4 && parent == jsontext.KindBeginArray && section == "configs" {
			switch {
			case configChannels:
				channels++
				if channels > maxBackupChannels {
					return fmt.Errorf("备份频道数量超过上限（最大 %d）", maxBackupChannels)
				}
			case configURLTvgs:
				epgURLs++
				if count >= maxBackupEPGURLs || epgURLs > maxBackupRecords {
					return fmt.Errorf("备份 EPG 地址数量超过上限（每个配置最多 %d，总计最多 %d）", maxBackupEPGURLs, maxBackupRecords)
				}
			}
		}
		if depth == 2 && section == "settings" {
			switch {
			case name && count/2 >= maxBackupSettings:
				return fmt.Errorf("备份设置数量超过上限（最大 %d）", maxBackupSettings)
			case !name && kind != jsontext.KindString:
				return errors.New("备份设置的值必须是字符串")
			}
		}
		if kind == jsontext.KindNumber && dec.InputOffset()-start > 128 &&
			len(bytes.TrimLeft(raw[start:dec.InputOffset()], " \t\r\n,:")) > 128 {
			return errors.New("备份数字过长")
		}
		if kind == jsontext.KindString {
			limit, label := maxBackupStringLen, "备份字符串过长"
			switch {
			case depth == 2 && section == "settings" && name:
				limit, label = maxBackupSettingKeyLen, "备份设置的键名过长"
			case depth == 2 && section == "settings":
				limit, label = maxBackupSettingValueLen, "备份设置的值过大"
			case !name && channelObject && subChannels:
				limit = maxBackupSubRoutesBytes
			}
			// Unescaped UTF-8 never expands. A JSON-escaped string can use up to
			// six encoded bytes per decoded byte. Only decode to measure when needed.
			if dec.InputOffset()-start > int64(limit+2) {
				encoded := bytes.TrimLeft(raw[start:dec.InputOffset()], " \t\r\n,:")
				if len(encoded) > limit*6+2 || (len(encoded) > limit+2 && len(token.String()) > limit) {
					return fmt.Errorf("%s（最大 %d 字节）", label, limit)
				}
			}
			if name {
				subChannels = false
				switch {
				case depth == 1:
					section = token.String()
				case depth == 3 && section == "configs":
					field := token.String()
					configChannels = strings.EqualFold(field, "channels")
					configLastPlay = strings.EqualFold(field, "lastPlay")
					configURLTvgs = strings.EqualFold(field, "urlTvgs")
				case channelObject:
					// Alternate routes are the only embedded JSON field in a channel.
					subChannels = len(bytes.TrimLeft(raw[start:dec.InputOffset()], " \t\r\n,")) <= 6*len(model.KeySubChannels)+2 && token.String() == model.KeySubChannels
				}
			}
		}
	}
}

const (
	uiStateSettingKey      = "ui_state_v1"
	quickPlaySettingKey    = "quick_play_history_v1"
	localVideoSettingKey   = "local_video_history_v1"
	channelASRSettingKey   = "channel_asr_models_v1"
	channelAudioSettingKey = "channel_audio_tracks_v1"
)

func isBackupSettingKey(key string) bool {
	switch key {
	case uiStateSettingKey, quickPlaySettingKey, localVideoSettingKey,
		channelASRSettingKey, channelAudioSettingKey, "theme", "player.engine", "epg.autoUpdate":
		return true
	default:
		return false
	}
}

type backupSettingField uint8

const (
	backupText backupSettingField = iota
	backupBool
	backupNumber
	backupEndpoint
	backupProxy
	backupQuickPlayProxy
	backupHeaders
	backupSecret
	backupMediaURL
	backupLocalPath
	backupFingerprint
)

func backupSettingFields(groups map[backupSettingField][]string) map[string]backupSettingField {
	fields := make(map[string]backupSettingField)
	for kind, names := range groups {
		for _, name := range names {
			fields[name] = kind
		}
	}
	return fields
}

// These names mirror persistedSettingsDTO. Match exact JSON names: the application
// decoder matches struct fields case-insensitively, which a second spelling could bypass.
var backupUIStateFields = backupSettingFields(map[backupSettingField][]string{
	backupText: strings.Fields(`
		appearance defaultTab language defaultPlayer preferredDPI defaultAspect subtitleSelection
		listStyle customUserAgent customProxyType asrModelName subTargetLang subTranslationMode
		subProvider subTextColor castUserAgent subMSRegion subTencentID subTencentRegion subLLMModel
		launchPlaySource splitLayoutMode subDisplayMode subBgMode subBgColor subOutlineColor
		subOrigTextColor subOrigBgColor subOrigOutlineColor selectProxyID themeColor
	`),
	backupBool: strings.Fields(`
		showChannelTab showFavoriteTab showConfigTab showSearchTab videoEnhanceEnabled videoEnhanceKeep
		secondOpen clearVideoOnSwitch autoPlayNext showChannelInfo recordPlaybackProgress showGroup
		showIPv6Icon showDelay showResolution showPreview useBuiltinLogo showRecently switchReversal
		enableEPG hardwareDecode autoDeinterlace deinterlaceDoubleRate useSystemHTTPProxy
		useCustomProxy hlsVariantPreselect rtspRedirect rtspOverTCP optimizeMulticast
		autoRealtimeSubtitle enableSubTranslation validateTranslation subLLMDisableThink homePodMode
		floatPlayer enhancedSystemPlayer lookBackReplacePLTV subMSCustom subGoogleCustom
		subLLMEnableCtx subBilingualSwap subFloating playOnLaunch enableSubPunctuation subMainBold
		subOrigBold videoQualityEnhancement videoFrameInterpolation forceAVSync subDeepLCustom
		subMTranCustom showBlankConfigTip addConfigAdvancedExpanded sidebarCollapsed
	`),
	backupNumber: strings.Fields(`
		playTimeout miniBufferTime recentlyMax refreshInterval previewConcurrency previewTimeout
		subMainFontSize subOrigFontSize subOutlineWidth subBgOpacity subLLMMaxCtx
		subMainFontSizeFullscreen subOrigFontSizeFullscreen subFloatCenterX subFloatCenterY
		subFloatFullCenterX subFloatFullCenterY subOrigBgOpacity subOrigOutlineWidth playbackVolume
		sidebarWidth
	`),
	backupEndpoint: strings.Fields(`
		epgDefaultURL epgBackupURL1 epgBackupURL2 epgBackupURL3 subDeepLEndpoint subMTranURL
		subLLMBaseURL
	`),
	backupHeaders: strings.Fields(`
		customHTTPHeaders
	`),
	backupProxy: strings.Fields(`
		customProxyAddr
	`),
	backupSecret: strings.Fields(`
		subMSKey subGoogleKey subDeepLKey subTencentKey subMTranKey subLLMKey
	`),
})

var backupUIStateEnums = map[string][]string{
	"defaultPlayer":   {"自动", "自动 1", "自动 2", "增强播放器", "系统播放器", "IINA"},
	"asrModelName":    {"未选择", "中文流式", "英语流式", "粤语", "日语", "韩语", "西班牙语", "德语", "法语"},
	"customProxyType": {"HTTP", "HTTPS", "SOCKS5", "SOCKS5H"},
}

var backupQuickPlayFields = backupSettingFields(map[backupSettingField][]string{
	backupText:           {"id", "name", "ua", "referer", "lastPlayedAt"},
	backupMediaURL:       {"url"},
	backupHeaders:        {"headers"},
	backupQuickPlayProxy: {"httpProxy", "socks5Proxy"},
	backupFingerprint:    {"fingerprint"},
})

var backupLocalVideoFields = map[string]backupSettingField{
	"name": backupText, "path": backupLocalPath,
	"fileSizeBytes": backupNumber, "lastPlaybackPosition": backupNumber,
}

// forbiddenURLPrefixes are URL schemes that must never reach a stored egress field: a
// file:// endpoint makes the app read a local path on every fetch, and javascript: is only
// meaningful in a renderer that evaluates it.
var forbiddenURLPrefixes = []string{"file:", "javascript:", "vbscript:", "data:", "blob:"}

// hasControlChars reports whether s carries an ASCII control byte or a Unicode control rune.
// Trimmed blank space is not enough: an inner "\r\n" splits a header, and a NUL truncates a
// path for C string consumers.
func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// hasForbiddenURLScheme reports whether raw starts with a scheme no egress field may use.
func hasForbiddenURLScheme(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range forbiddenURLPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// validateBackupEgressURL checks one ui_state_v1 URL member. An empty value is legal (the
// user cleared it); a non-empty one must be an absolute http(s) URL with a hostname, no
// embedded credentials, and no control characters. Credentials are rejected because a restored
// backup would otherwise persist a username:password@ pair that the UI never shows.
func validateBackupEgressURL(field, raw string) error {
	if hasControlChars(raw) {
		return fmt.Errorf("备份设置 %s 包含控制字符", field)
	}
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	if hasForbiddenURLScheme(raw) {
		return fmt.Errorf("备份设置 %s 使用了不支持的 URL 协议", field)
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("备份设置 %s 不是有效的 URL", field)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("备份设置 %s 必须是 http:// 或 https:// 地址", field)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return fmt.Errorf("备份设置 %s 缺少主机名", field)
	}
	if u.User != nil {
		return fmt.Errorf("备份设置 %s 不能包含用户名或口令", field)
	}
	if strings.ContainsRune(raw, '\\') || hasControlChars(u.Path) || hasPathTraversal(u.Path) || !m3u.IsValidHTTPURL(raw) {
		return fmt.Errorf("备份设置 %s 不是有效的 URL", field)
	}
	return nil
}

// validateBackupProxyAddr checks ui_state_v1.customProxyAddr, which source.ParseProxyURL
// accepts either as a bare "host:port" or as a full proxy URL. Only http/https/socks5 are
// allowed, the port must be a valid decimal, and no control character may appear.
func validateBackupProxyAddr(raw string) error {
	addr := strings.TrimSpace(raw)
	if hasControlChars(raw) {
		return errors.New("备份设置 customProxyAddr 包含控制字符")
	}
	if addr == "" {
		return nil
	}
	if strings.ContainsAny(addr, " \t\r\n") {
		return errors.New("备份设置 customProxyAddr 不能包含空白字符")
	}
	if hasForbiddenURLScheme(addr) {
		return errors.New("备份设置 customProxyAddr 使用了不支持的 URL 协议")
	}
	scheme := "http"
	hostPort := addr
	if idx := strings.Index(addr, "://"); idx >= 0 {
		scheme = strings.ToLower(addr[:idx])
		hostPort = addr[idx+3:]
	}
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return errors.New("备份设置 customProxyAddr 使用了不支持的代理协议")
	}
	// Reject anything past the authority: a path, query or fragment would be silently
	// dropped by the proxy dialer and can hide an unintended target.
	if strings.ContainsAny(hostPort, "/?#") {
		return errors.New("备份设置 customProxyAddr 只能包含主机与端口")
	}
	if at := strings.LastIndex(hostPort, "@"); at >= 0 {
		// Credentials in the address are legal for a proxy URL, but the UI stores them in the
		// named-proxy table instead; an embedded pair would reach the dialer unseen.
		return errors.New("备份设置 customProxyAddr 不能包含用户名或口令")
	}
	host, port := hostPort, ""
	if h, p, err := net.SplitHostPort(hostPort); err == nil {
		if p == "" {
			return errors.New("备份设置 customProxyAddr 端口无效")
		}
		host, port = h, p
	} else if strings.HasPrefix(hostPort, "[") && strings.HasSuffix(hostPort, "]") {
		// A bracketed IPv6 literal with no port.
		host = strings.Trim(hostPort, "[]")
	}
	if net.ParseIP(strings.Trim(host, "[]")) == nil {
		if _, err := validateCanonicalUserProxyHost(host); err != nil {
			return errors.New("备份设置 customProxyAddr 主机无效")
		}
	}
	if port != "" {
		if _, err := validateUserProxyPort(port); err != nil {
			return errors.New("备份设置 customProxyAddr 端口无效")
		}
	}
	return nil
}

// Keep errors tied to schema names and positions. A malformed backup may contain
// credentials in any string, including object names and invalid type values.
func validateBackupSetting(key, raw string) error {
	blank := strings.TrimSpace(raw) == ""
	if hasControlChars(raw) && blank {
		return errors.New("备份设置包含控制字符")
	}
	switch key {
	case "theme":
		if raw == "light" || raw == "dark" || raw == "system" {
			return nil
		}
	case "player.engine":
		if raw == "mpv" || raw == "auto" || raw == "native" {
			return nil
		}
	case "epg.autoUpdate":
		if raw == "true" || raw == "false" {
			return nil
		}
	case uiStateSettingKey:
		if blank {
			return nil
		}
		return validateBackupSettingObject([]byte(raw), backupUIStateFields, key)
	case quickPlaySettingKey:
		return validateBackupSettingHistory(raw, backupQuickPlayFields, key, 30)
	case localVideoSettingKey:
		return validateBackupSettingHistory(raw, backupLocalVideoFields, key, 50)
	case channelASRSettingKey, channelAudioSettingKey:
		return validateBackupChannelPrefs(raw, key)
	default:
		return errors.New("备份包含不支持的设置键")
	}
	return fmt.Errorf("备份设置 %s 的值无效", key)
}

func validateBackupSettingObject(raw []byte, fields map[string]backupSettingField, section string) error {
	dec := jsontext.NewDecoder(bytes.NewBuffer(raw))
	if dec.PeekKind() != jsontext.KindBeginObject {
		return fmt.Errorf("备份设置 %s 必须是 JSON 对象", section)
	}
	_, _ = dec.ReadToken()
	for dec.PeekKind() != jsontext.KindEndObject {
		name, err := dec.ReadToken()
		if err != nil {
			return fmt.Errorf("备份设置 %s 不是有效的 JSON 对象", section)
		}
		field := name.String()
		rule, ok := fields[field]
		if !ok {
			return fmt.Errorf("备份设置 %s 包含不支持的字段", section)
		}
		value, err := dec.ReadToken()
		if err != nil {
			return fmt.Errorf("备份设置 %s 不是有效的 JSON 对象", section)
		}
		if err := validateBackupSettingField(value, rule, field); err != nil {
			return err
		}
	}
	if !finishBackupJSON(dec) {
		return fmt.Errorf("备份设置 %s 不是有效的 JSON 对象", section)
	}
	return nil
}

func finishBackupJSON(dec *jsontext.Decoder) bool {
	if _, err := dec.ReadToken(); err != nil {
		return false
	}
	_, err := dec.ReadToken()
	return errors.Is(err, io.EOF)
}

func validateBackupSettingField(token jsontext.Token, rule backupSettingField, field string) error {
	switch rule {
	case backupBool:
		if token.Kind() == jsontext.KindTrue || token.Kind() == jsontext.KindFalse || token.Kind() == jsontext.KindNull {
			return nil
		}
		return fmt.Errorf("备份设置 %s 必须是布尔值", field)
	case backupNumber:
		if token.Kind() == jsontext.KindNull {
			return nil
		}
		if token.Kind() == jsontext.KindNumber {
			if number, err := strconv.ParseFloat(token.String(), 64); err == nil && !math.IsInf(number, 0) {
				return nil
			}
		}
		return fmt.Errorf("备份设置 %s 必须是有效数字", field)
	}
	if token.Kind() == jsontext.KindNull {
		return nil
	}
	if token.Kind() != jsontext.KindString {
		return fmt.Errorf("备份设置 %s 必须是字符串", field)
	}
	value := token.String()
	if len(value) > maxBackupStringLen {
		return fmt.Errorf("备份设置 %s 的字符串过长", field)
	}
	switch rule {
	case backupEndpoint:
		return validateBackupEgressURL(field, value)
	case backupProxy:
		return validateBackupProxyAddr(value)
	case backupQuickPlayProxy:
		return validateBackupChannelProxy(field, value)
	case backupHeaders:
		value = strings.NewReplacer("\r\n", "", "\n", "", "\t", "").Replace(value)
	case backupFingerprint:
		// Quick-play fingerprints deliberately use NUL separators.
		value = strings.NewReplacer("\x00", "", "\r\n", "", "\n", "", "\t", "").Replace(value)
	case backupMediaURL:
		if strings.ContainsRune(value, '\\') || !m3u.IsSupportedStreamURL(value) {
			return fmt.Errorf("备份设置 %s 必须是网络流地址", field)
		}
	case backupLocalPath:
		if !isBackupLocalPath(value) {
			return fmt.Errorf("备份设置 %s 必须是有效的本地文件路径", field)
		}
	case backupText:
		if _, isFilePath := model.LocalFileURL(value, nil); hasPathTraversal(value) || isFilePath || hasForbiddenURLScheme(value) {
			return fmt.Errorf("备份设置 %s 包含不支持的路径", field)
		}
	}
	if hasControlChars(value) {
		return fmt.Errorf("备份设置 %s 包含控制字符", field)
	}
	if choices, ok := backupUIStateEnums[field]; ok && value != "" && !slices.Contains(choices, value) {
		return fmt.Errorf("备份设置 %s 的值无效", field)
	}
	return nil
}

func validateBackupSettingHistory(raw string, fields map[string]backupSettingField, key string, limit int64) error {
	dec := jsontext.NewDecoder(strings.NewReader(raw))
	switch strings.TrimSpace(raw) {
	case "", "null":
		return nil
	}
	if dec.PeekKind() != jsontext.KindBeginArray {
		return fmt.Errorf("备份设置 %s 必须是 JSON 数组", key)
	}
	_, _ = dec.ReadToken()
	for dec.PeekKind() != jsontext.KindEndArray {
		_, count := dec.StackIndex(1)
		if count >= limit {
			return fmt.Errorf("备份设置 %s 记录数量超过上限", key)
		}
		item, err := dec.ReadValue()
		if err != nil {
			return fmt.Errorf("备份设置 %s 包含无效记录", key)
		}
		if err := validateBackupSettingObject(item, fields, key); err != nil {
			return err
		}
	}
	if !finishBackupJSON(dec) {
		return fmt.Errorf("备份设置 %s 包含无效记录", key)
	}
	return nil
}

func validateBackupChannelPrefs(raw, key string) error {
	switch strings.TrimSpace(raw) {
	case "", "null":
		return nil
	}
	dec := jsontext.NewDecoder(strings.NewReader(raw))
	if dec.PeekKind() != jsontext.KindBeginObject {
		return fmt.Errorf("备份设置 %s 必须是 JSON 对象", key)
	}
	_, _ = dec.ReadToken()
	for dec.PeekKind() != jsontext.KindEndObject {
		_, count := dec.StackIndex(1)
		if count/2 >= maxBackupRecords {
			return fmt.Errorf("备份设置 %s 记录数量超过上限", key)
		}
		name, err := dec.ReadToken()
		if err != nil {
			return fmt.Errorf("备份设置 %s 包含无效的频道键", key)
		}
		channelKey := name.String()
		if len(channelKey) == 0 || len(channelKey) > maxBackupSettingKeyLen || hasControlChars(channelKey) || hasPathTraversal(channelKey) {
			return fmt.Errorf("备份设置 %s 包含无效的频道键", key)
		}
		value, err := dec.ReadToken()
		if err != nil {
			return fmt.Errorf("备份设置 %s 包含无效的频道偏好", key)
		}
		if key == channelASRSettingKey && value.Kind() == jsontext.KindString {
			switch value.String() {
			case "english", "mandarin", "cantonese", "japanese", "korean", "spanish", "german", "french":
				continue
			}
		} else if key == channelAudioSettingKey && value.Kind() == jsontext.KindNumber {
			if _, err := strconv.ParseUint(value.String(), 10, 31); err == nil {
				continue
			}
		}
		return fmt.Errorf("备份设置 %s 包含无效的频道偏好", key)
	}
	if !finishBackupJSON(dec) {
		return fmt.Errorf("备份设置 %s 包含无效的频道偏好", key)
	}
	return nil
}

func hasPathTraversal(path string) bool {
	for part := range strings.FieldsFuncSeq(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return true
		}
	}
	return false
}

func isBackupLocalPath(raw string) bool {
	if strings.EqualFold(raw[:min(5, len(raw))], "file:") || hasPathTraversal(raw) {
		return false
	}
	u, ok := model.LocalFileURL(raw, nil)
	return ok && isBackupLocalFileHost(u.Host)
}

// Decimal and octal literals share the all-digit form.
var backupNumericFileHost = regexp.MustCompile(`^([0-9]+|0[xX][0-9a-fA-F]+)$`)

func isBackupLocalFileHost(host string) bool {
	host = strings.TrimSpace(host)
	if strings.ContainsFunc(host, func(r rune) bool { return r > unicode.MaxASCII }) {
		ascii, err := idna.Lookup.ToASCII(host)
		if err != nil || ascii == "" {
			return false
		}
		host = ascii
	}
	return !strings.ContainsAny(host, `.:\`) &&
		!strings.ContainsFunc(host, func(r rune) bool { return r < 0x20 || r == 0x7f }) &&
		!backupNumericFileHost.MatchString(host)
}

// The app caches the selected named proxy's URL in its UI state. Keep the
// named record as the sole source of that address, including in older backups.
func normalizeBackupProxyAddr(settings map[string]string, proxies []model.UserProxy) error {
	raw := settings[uiStateSettingKey]
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var fields map[string]jsontext.Value
	if err := jsonv2.Unmarshal([]byte(raw), &fields); err != nil {
		// Retain the usual schema diagnostics, including duplicate-field rejection.
		return validateBackupSetting(uiStateSettingKey, raw)
	}
	var addr, id string
	if value, ok := fields["customProxyAddr"]; !ok {
		return nil
	} else if err := jsonv2.Unmarshal(value, &addr); err != nil {
		return errors.New("备份设置 customProxyAddr 必须是字符串")
	}
	if addr == "" {
		return nil
	}
	if value, ok := fields["selectProxyID"]; ok {
		if err := jsonv2.Unmarshal(value, &id); err != nil {
			return errors.New("备份设置 selectProxyID 必须是字符串")
		}
	}
	if id = strings.TrimSpace(id); id != "" {
		for _, proxy := range proxies {
			if proxy.ID == id && addr == proxy.URLString() {
				delete(fields, "customProxyAddr")
				data, err := jsonv2.Marshal(fields, jsonv2.Deterministic(true))
				if err != nil {
					return errors.New("备份设置 ui_state_v1 无法序列化")
				}
				settings[uiStateSettingKey] = string(data)
				return nil
			}
		}
	}
	return validateBackupProxyAddr(addr)
}

func prepareBackupSettings(raw []byte, proxies []model.UserProxy) (map[string]string, []string, error) {
	var settings map[string]string
	if err := json.UnmarshalNoCopy(raw, &settings); err != nil {
		return nil, nil, errors.New("备份设置解析失败")
	}
	// Older backups may include the internal revision sequence. The local sequence
	// always wins, including during a replace restore.
	delete(settings, configRevSeqKey)
	if err := normalizeBackupProxyAddr(settings, proxies); err != nil {
		return nil, nil, err
	}
	keys := make([]string, 0, len(settings))
	for key := range settings {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if hasControlChars(key) {
			return nil, nil, errors.New("备份设置的键名包含控制字符")
		}
		if err := validateBackupSetting(key, settings[key]); err != nil {
			return nil, nil, err
		}
	}
	return settings, keys, nil
}

func parseAndValidateBackup(raw []byte) (*preparedBackup, error) {
	if len(raw) > MaxBackupBytes {
		return nil, ErrBackupTooLarge
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(raw, []byte("\ufeff")))
	if len(trimmed) == 0 {
		return nil, errors.New("备份内容为空")
	}
	if trimmed[0] != '{' {
		return nil, errors.New("备份格式无效：根节点必须是 JSON 对象")
	}

	// Collect the top-level value spans during validation. They view the input
	// until this import finishes, avoiding a second scan and a copy per section.
	topLevel := make(map[string][]byte, len(allowedBackupKeys))
	if err := scanBackupJSON(trimmed, topLevel); err != nil {
		return nil, fmt.Errorf("备份 JSON 解析失败：%w", err)
	}

	for key := range topLevel {
		if _, ok := allowedBackupKeys[key]; !ok {
			return nil, errors.New("备份格式无效：包含未知顶层字段")
		}
	}

	// Require all core exported sections to be explicitly present in the JSON object.
	for _, reqKey := range requiredBackupKeys {
		if _, ok := topLevel[reqKey]; !ok {
			return nil, fmt.Errorf("备份格式无效：缺少必需字段 %q", reqKey)
		}
	}

	// A section must carry its declared JSON type and must never be JSON null. JSON null
	// unmarshals into a nil slice/map, so it used to pass the presence check while carrying no
	// data: a replace restore would clear the table without restoring anything. Explicitly
	// empty "[]" and "{}" remain valid and mean "restore no records". Optional sections may
	// still be omitted entirely (for example a pre-bookmarks backup).
	for _, section := range []string{
		"version", "exportedAt", "settings", "configs", "favorites", "userProxies",
		"fusionCalibrations", "recentlyPlayed", "playbackProgress", "browserBookmarks",
	} {
		rawSection, present := topLevel[section]
		if !present {
			continue
		}
		trimmedSection := bytes.TrimSpace(rawSection)
		if bytes.Equal(trimmedSection, []byte("null")) {
			return nil, fmt.Errorf("备份格式无效：字段 %q 不能为 null", section)
		}
		switch section {
		case "settings":
			if len(trimmedSection) == 0 || trimmedSection[0] != '{' {
				return nil, fmt.Errorf("备份格式无效：字段 %q 必须是 JSON 对象", section)
			}
		case "configs", "favorites", "userProxies", "fusionCalibrations",
			"recentlyPlayed", "playbackProgress", "browserBookmarks":
			if len(trimmedSection) == 0 || trimmedSection[0] != '[' {
				return nil, fmt.Errorf("备份格式无效：字段 %q 必须是 JSON 数组", section)
			}
		}
	}

	// Decode each section straight from its validated top-level slice instead of unmarshaling
	// the whole — often multi-megabyte — backup a second time. UnmarshalNoCopy lets the decoded
	// strings view those slices while ImportBackup consumes the prepared payload.
	payload := &BackupPayload{}
	for _, section := range []struct {
		name string
		dest any
	}{
		{"version", &payload.Version},
		{"exportedAt", &payload.ExportedAt},
		{"configs", &payload.Configs},
		{"favorites", &payload.Favorites},
		{"userProxies", &payload.UserProxies},
		{"fusionCalibrations", &payload.FusionCalibrations},
		{"recentlyPlayed", &payload.RecentlyPlayed},
		{"playbackProgress", &payload.PlaybackProgress},
		{"browserBookmarks", &payload.BrowserBookmarks},
	} {
		rawSection, present := topLevel[section.name]
		if !present {
			// Optional sections may be absent (for example a pre-bookmarks backup); the
			// required ones were already rejected above when missing.
			continue
		}
		if err := json.UnmarshalNoCopy(rawSection, section.dest); err != nil {
			return nil, fmt.Errorf("备份 JSON 解析失败：字段 %q 无效", section.name)
		}
	}
	if payload.Version < 1 || payload.Version > currentBackupVersion {
		return nil, fmt.Errorf("不支持的备份版本：%d（当前支持 1..%d）", payload.Version, currentBackupVersion)
	}
	// exportedAt must be a real, non-zero RFC3339 timestamp. A missing/null/invalid value
	// leaves the zero time, which previously slipped through validation entirely.
	if payload.ExportedAt.IsZero() {
		return nil, errors.New("备份格式无效：exportedAt 时间戳缺失或无效")
	}

	// Validate and prepare user proxies.
	seenProxyIDs := make(map[string]struct{}, len(payload.UserProxies))
	proxies := make([]model.UserProxy, 0, len(payload.UserProxies))
	for i, p := range payload.UserProxies {
		p.ID = strings.TrimSpace(p.ID)
		if p.ID != "" {
			if _, dup := seenProxyIDs[p.ID]; dup {
				return nil, fmt.Errorf("备份代理 userProxies[%d] 存在重复 ID", i)
			}
			seenProxyIDs[p.ID] = struct{}{}
		} else {
			p.ID = NewID("proxy")
		}
		p.Type = strings.ToUpper(strings.TrimSpace(p.Type))
		if p.Type != "HTTP" && p.Type != "SOCKS5" {
			return nil, fmt.Errorf("备份代理 userProxies[%d] 类型无效", i)
		}
		host, err := validateCanonicalUserProxyHost(p.Host)
		if err != nil {
			return nil, fmt.Errorf("备份代理 userProxies[%d] 主机地址无效：%w", i, err)
		}
		p.Host = host
		port, err := validateUserProxyPort(p.Port)
		if err != nil {
			return nil, fmt.Errorf("备份代理 userProxies[%d] 端口无效", i)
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

	settings, settingKeys, err := prepareBackupSettings(topLevel["settings"], proxies)
	if err != nil {
		return nil, err
	}

	// Validate and prepare configs (normalizing channel keys and EntryIDs).
	configAllowsLocal := make(map[string]bool, len(payload.Configs))
	configs := make([]*PreparedConfigSave, 0, len(payload.Configs))
	budget := &backupChannelBudget{}
	for i, cfg := range payload.Configs {
		if cfg == nil {
			return nil, fmt.Errorf("备份配置 configs[%d] 不能为空", i)
		}
		if strings.TrimSpace(cfg.Title) == "" {
			return nil, fmt.Errorf("备份配置 configs[%d] 缺少标题", i)
		}
		if !isValidConfigType(cfg.Type) {
			return nil, fmt.Errorf("备份配置 configs[%d] 类型无效", i)
		}
		allowLocal := backupConfigAllowsLocal(cfg.Type, cfg.RemoteURL)
		cfg.ID = strings.TrimSpace(cfg.ID)
		if cfg.ID != "" {
			if _, dup := configAllowsLocal[cfg.ID]; dup {
				return nil, fmt.Errorf("备份配置 configs[%d] 存在重复 ID", i)
			}
			configAllowsLocal[cfg.ID] = allowLocal
		}
		cfg.Title = strings.TrimSpace(cfg.Title)
		cfg.ProxyID = strings.TrimSpace(cfg.ProxyID)

		origCreatedAt := cfg.CreatedAt
		origUpdatedAt := cfg.UpdatedAt
		switch cfg.Type {
		case model.ConfigTypeRemote, model.ConfigTypeXtream, model.ConfigTypeStalker:
			if !isOptionalBackupHTTPURL(cfg.RemoteURL) {
				return nil, fmt.Errorf("备份配置 configs[%d] 的订阅地址无效", i)
			}
		case model.ConfigTypeLocal, model.ConfigTypeBlank:
			if !allowLocal && !isOptionalBackupHTTPURL(cfg.RemoteURL) {
				return nil, fmt.Errorf("备份配置 configs[%d] 的订阅地址无效", i)
			}
		}
		if err := validateBackupChannelCatchupSource(cfg.CatchupSource, allowLocal); err != nil {
			return nil, fmt.Errorf("备份配置 configs[%d] 的回看地址无效：%w", i, err)
		}
		if err := validateBackupConfigHeaders(cfg.Headers); err != nil {
			return nil, fmt.Errorf("备份配置 configs[%d] 的请求头无效：%w", i, err)
		}
		for _, rawURL := range append([]string{cfg.EPGURL}, cfg.URLTvgs...) {
			if !isBackupGuideReference(rawURL) {
				return nil, fmt.Errorf("备份配置 configs[%d] 的 EPG 地址无效", i)
			}
		}
		for j := range cfg.Channels {
			if err := validateBackupChannel(cfg.Channels[j], allowLocal, budget, 0); err != nil {
				return nil, fmt.Errorf("备份配置 configs[%d].channels[%d] 无效：%w", i, j, err)
			}
		}
		if len(cfg.LastPlay) != 0 {
			if err := validateBackupChannel(cfg.LastPlay, allowLocal, budget, 0); err != nil {
				return nil, fmt.Errorf("备份配置 configs[%d].lastPlay 无效：%w", i, err)
			}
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

	favorites, err := prepareBackupFavorites(payload.Favorites, budget)
	if err != nil {
		return nil, err
	}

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
		configID := strings.TrimSpace(rec.ConfigID)
		allowLocal := configID == "" || configAllowsLocal[configID]
		if err := validateBackupChannel(rec.Channel, allowLocal, budget, 0); err != nil {
			return nil, fmt.Errorf("备份播放历史 recentlyPlayed[%d] 无效：%w", i, err)
		}
		canonicalKey := rec.Channel.RecomputeKey()
		data, err := json.Marshal(rec.Channel)
		if err != nil {
			return nil, fmt.Errorf("序列化备份播放历史 recentlyPlayed[%d] 失败：%w", i, err)
		}
		playedAt := rec.PlayedAt.Unix()
		if rec.PlayedAt.IsZero() {
			playedAt = time.Now().Unix()
		}
		pr := preparedRecentlyPlay{
			key:      canonicalKey,
			configID: configID,
			chJSON:   string(data),
			seq:      rec.Seq,
			playedAt: playedAt,
		}
		if idx, exists := recentIndexByKey[canonicalKey]; exists {
			prior := recentlyPlayed[idx]
			if pr.playedAt > prior.playedAt || (pr.playedAt == prior.playedAt && pr.seq >= prior.seq) {
				recentlyPlayed[idx] = pr
			}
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

	// Validate browser bookmarks (canonicalizing URLs and deduplicating by record ID).
	bookmarkIndexByID := make(map[string]int, len(payload.BrowserBookmarks))
	bookmarks := make([]model.BrowserBookmark, 0, len(payload.BrowserBookmarks))
	for i, b := range payload.BrowserBookmarks {
		if hasControlChars(b.RecordID) {
			return nil, fmt.Errorf("备份网页书签 browserBookmarks[%d] 的 ID 包含控制字符", i)
		}
		b.RecordID = strings.TrimSpace(b.RecordID)
		if b.RecordID == "" {
			b.RecordID = NewID("bmk")
		}
		normalizedURL, err := model.ValidateBookmarkURL(b.URL)
		if err != nil {
			return nil, fmt.Errorf("备份网页书签 browserBookmarks[%d] 地址无效", i)
		}
		b.URL = normalizedURL
		b.Title = strings.TrimSpace(stripControlBytes(b.Title))
		if b.Title == "" {
			b.Title = bookmarkDefaultTitle(normalizedURL)
		}
		b.IconURL = normalizeBookmarkIconURL(b.IconURL)
		if math.IsNaN(b.Position) || math.IsInf(b.Position, 0) {
			return nil, fmt.Errorf("备份网页书签 browserBookmarks[%d] 位置无效：%v", i, b.Position)
		}
		if b.ModifiedAt.IsZero() {
			b.ModifiedAt = payload.ExportedAt
		}
		b.ModifiedAt = time.Unix(b.ModifiedAt.Unix(), 0)
		if !b.IconModifiedAt.IsZero() {
			b.IconModifiedAt = time.Unix(b.IconModifiedAt.Unix(), 0)
		}
		if idx, exists := bookmarkIndexByID[b.RecordID]; exists {
			prior := bookmarks[idx]
			if b.ModifiedAt.After(prior.ModifiedAt) ||
				(b.ModifiedAt.Equal(prior.ModifiedAt) && (b.IsRemoved || !prior.IsRemoved)) {
				bookmarks[idx] = b
			}
		} else {
			bookmarkIndexByID[b.RecordID] = len(bookmarks)
			bookmarks = append(bookmarks, b)
		}
	}

	// Ranks are relative ordering, so compact imported ranks without trusting an
	// external value as the next append position. History seq is a timestamp tie-breaker.
	slices.SortStableFunc(configs, func(a, b *PreparedConfigSave) int {
		return cmp.Or(cmp.Compare(a.Config.Seq, b.Config.Seq), a.Config.CreatedAt.Compare(b.Config.CreatedAt), cmp.Compare(a.Config.ID, b.Config.ID))
	})
	for i, p := range configs {
		p.Config.Seq = i
	}
	slices.SortStableFunc(proxies, func(a, b model.UserProxy) int {
		return cmp.Or(cmp.Compare(a.Seq, b.Seq), a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	for i := range proxies {
		proxies[i].Seq = int64(i)
	}
	slices.SortStableFunc(favorites, func(a, b preparedFavorite) int {
		return cmp.Or(cmp.Compare(a.seq, b.seq), cmp.Compare(b.createdAt, a.createdAt), cmp.Compare(a.key, b.key))
	})
	for i := range favorites {
		favorites[i].seq = i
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
		bookmarks:        bookmarks,
	}, nil
}

// prepareBackupFavorites can update the channel maps owned by the decoded payload.
func prepareBackupFavorites(input []model.Favorite, budget *backupChannelBudget) ([]preparedFavorite, error) {
	type candidate struct {
		preparedFavorite
		fingerprint [sha256.Size]byte
	}
	favorites := make([]candidate, 0, len(input))
	bySnapshot := make(map[[sha256.Size]byte]int, len(input))
	canonicalOwner := make(map[string]int, len(input))
	for i, fav := range input {
		if err := validateBackupChannel(fav.Channel, true, budget, 0); err != nil {
			return nil, fmt.Errorf("备份收藏 favorites[%d] 无效：%w", i, err)
		}
		ch := fav.Channel
		canonicalKey := ch.RecomputeKey()
		ch[model.KeyEntryID] = canonicalKey
		// Stable map ordering gives identical snapshots the same fingerprint.
		data, err := stdjson.Marshal(ch)
		if err != nil {
			return nil, fmt.Errorf("序列化备份收藏 favorites[%d] 失败：%w", i, err)
		}
		createdAt := fav.CreatedAt.Unix()
		if fav.CreatedAt.IsZero() {
			createdAt = time.Now().Unix()
		}
		item := candidate{
			preparedFavorite: preparedFavorite{
				key: fav.Key, canonicalKey: canonicalKey, chJSON: string(data),
				seq: fav.Seq, createdAt: createdAt,
			},
			fingerprint: sha256.Sum256(data),
		}
		if idx, exists := bySnapshot[item.fingerprint]; exists {
			if favorites[idx].key == canonicalKey {
				item.key = canonicalKey
			}
			favorites[idx] = item
			continue
		}
		bySnapshot[item.fingerprint] = len(favorites)
		favorites = append(favorites, item)
	}
	for i, item := range favorites {
		if _, exists := canonicalOwner[item.canonicalKey]; !exists || item.key == item.canonicalKey {
			canonicalOwner[item.canonicalKey] = i
		}
	}
	keys := make(map[string]struct{}, len(favorites))
	for key := range canonicalOwner {
		keys[key] = struct{}{}
	}
	out := make([]preparedFavorite, 0, len(favorites))
	for i, item := range favorites {
		if canonicalOwner[item.canonicalKey] == i {
			item.key = item.canonicalKey
		} else if _, occupied := keys[item.key]; item.key == "" || occupied {
			// Old exports sometimes supplied the canonical key for every row.
			// Derive a persistent fallback for those distinct snapshots.
			for n := 0; ; n++ {
				item.key = fmt.Sprintf("legacy-favorite:%x:%d", item.fingerprint, n)
				if _, occupied := keys[item.key]; !occupied {
					break
				}
			}
		}
		keys[item.key] = struct{}{}
		out = append(out, item.preparedFavorite)
	}
	return out, nil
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

func backupConfigAllowsLocal(kind model.ConfigType, remoteURL string) bool {
	remoteURL = strings.TrimSpace(remoteURL)
	return isBackupLocalConfig(kind) && (remoteURL == "" || isBackupLocalMediaURL(remoteURL))
}

func isBackupLocalConfig(kind model.ConfigType) bool {
	return kind == model.ConfigTypeLocal || kind == model.ConfigTypeBlank
}

func isOptionalBackupHTTPURL(raw string) bool {
	return !hasControlChars(raw) && !strings.ContainsRune(raw, '\\') &&
		(strings.TrimSpace(raw) == "" || m3u.IsValidHTTPURL(raw))
}

// isBackupGuideReference accepts the relative guide references kept by the
// playlist importer. When resolved at playback, their scheme comes from the
// HTTP(S) subscription URL.
func isBackupGuideReference(raw string) bool {
	if isOptionalBackupHTTPURL(raw) {
		return true
	}
	if hasControlChars(raw) || strings.ContainsRune(raw, '\\') {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.IsAbs() {
		return false
	}
	if u.Host == "" {
		return true
	}
	u.Scheme = "https"
	return m3u.IsValidHTTPURL(u.String())
}

func isBackupLocalMediaURL(raw string) bool {
	if isBackupLocalPath(raw) {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" || hasPathTraversal(u.Path) {
		return false
	}
	localURL, ok := model.LocalFileURL(raw, nil)
	return ok && isBackupLocalFileHost(localURL.Host)
}

func validateBackupConfigHeaders(headers map[string]string) error {
	if len(headers) > maxBackupRouteKeys {
		return errors.New("请求头数量超过上限")
	}
	for name, value := range headers {
		if hasControlChars(name) || hasControlChars(value) ||
			!httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
			return errors.New("请求头名称或值格式无效")
		}
		switch strings.ToLower(name) {
		case "host", "content-length", "transfer-encoding", "connection", "keep-alive", "proxy-connection", "te", "trailer", "upgrade":
			return errors.New("包含禁止自定义的请求头")
		}
	}
	return nil
}

func channelAllowsLocal(ch model.Channel, allowLocal bool) bool {
	// Provider snapshots remain remote even when detached or displayed by a local config.
	for _, key := range []string{model.KeyStalkerCmd, model.KeyStalkerPortal, model.KeyStalkerMAC,
		model.KeyStalkerEndpt, model.KeyXtreamServer, model.KeyStreamID, model.KeyMergeSourceID} {
		if strings.TrimSpace(ch[key]) != "" {
			return false
		}
	}
	return allowLocal
}

func validateBackupChannel(ch model.Channel, allowLocal bool, budget *backupChannelBudget, depth int) error {
	if err := budget.charge(channelSnapshotBytes(ch)); err != nil {
		return err
	}
	if !hasValidChannelIdentity(ch) {
		return errors.New("缺少有效的频道流地址或标识")
	}
	allowLocal = channelAllowsLocal(ch, allowLocal)
	for _, key := range []string{model.KeyURL, model.KeyFusionVideo, model.KeyFusionAudio} {
		raw := ch[key]
		if hasControlChars(raw) {
			return fmt.Errorf("频道 %s 包含控制字符", key)
		}
		addr := strings.TrimSpace(raw)
		if addr != "" && !(m3u.IsSupportedStreamURL(addr) && !strings.ContainsRune(addr, '\\')) &&
			!(allowLocal && isBackupLocalMediaURL(addr)) {
			return fmt.Errorf("频道 %s 的流地址无效", key)
		}
	}
	for _, key := range []string{model.KeyStalkerPortal, model.KeyStalkerEndpt, model.KeyXtreamServer} {
		if !isOptionalBackupHTTPURL(ch[key]) {
			return fmt.Errorf("频道 %s 的服务器地址无效", key)
		}
	}
	// These fields steer a fetch rather than only describe a channel: a local path or an
	// unsupported scheme restored here would silently become an outbound read target.
	if err := validateBackupChannelCatchupSource(ch[model.KeyCatchupSource], allowLocal); err != nil {
		return err
	}
	if err := normalizeBackupChannelLogo(ch, allowLocal); err != nil {
		return err
	}
	for _, key := range []string{model.KeyHTTPProxy, model.KeySOCKS5Proxy} {
		if err := validateBackupChannelProxy(key, ch[key]); err != nil {
			return err
		}
	}
	return walkBackupRoutes(ch, depth, func(route model.Channel, depth int) error {
		return validateBackupChannel(route, allowLocal, budget, depth)
	})
}

func walkBackupRoutes(ch model.Channel, depth int, visit func(model.Channel, int) error) error {
	raw := ch[model.KeySubChannels]
	if len(raw) > maxBackupSubRoutesBytes {
		return errors.New("备份备用线路长度超过上限")
	}
	routes := strings.TrimSpace(raw)
	if routes == "" {
		return nil
	}
	if depth >= 4 {
		return errors.New("备份备用线路嵌套超过上限")
	}
	dec := jsontext.NewDecoder(strings.NewReader(routes))
	if dec.PeekKind() != jsontext.KindBeginArray {
		return errors.New("备份备用线路必须是 JSON 数组")
	}
	_, _ = dec.ReadToken()
	var updated strings.Builder
	var copied int64
	for dec.PeekKind() != jsontext.KindEndArray {
		_, count := dec.StackIndex(1)
		if count >= maxBackupSubRoutes {
			return errors.New("备份备用线路数量超过上限")
		}
		start := dec.InputOffset()
		route, err := readBackupRoute(dec)
		if err != nil {
			return err
		}
		logo, subs := route[model.KeyTvgLogo], route[model.KeySubChannels]
		if err := visit(route, depth+1); err != nil {
			return err
		}
		if logo != route[model.KeyTvgLogo] || subs != route[model.KeySubChannels] {
			// Preserve untouched routes and the comma/whitespace preceding this object.
			start += int64(strings.IndexByte(routes[start:], '{'))
			updated.WriteString(routes[copied:start])
			data, err := jsonv2.Marshal(route, jsonv2.Deterministic(true))
			if err != nil {
				return err
			}
			updated.Write(data)
			copied = dec.InputOffset()
		}
	}
	if !finishBackupJSON(dec) {
		return errors.New("备份备用线路格式无效")
	}
	if copied != 0 {
		updated.WriteString(routes[copied:])
		ch[model.KeySubChannels] = updated.String()
	}
	return nil
}

// channelSnapshotBytes estimates the encoded size a channel record occupies once it is written
// to channels_json / channel_json, so a restore can budget the decoded payload before it starts.
func channelSnapshotBytes(ch model.Channel) int {
	n := 2 // enclosing braces
	for k, v := range ch {
		// "key":"value",  — quoting and the separating colon/comma, plus a per-member margin.
		n += backupChannelFieldBytes(k, v)
	}
	return n
}

func backupChannelFieldBytes(key, value string) int { return len(key) + len(value) + 8 }

// validateBackupChannelCatchupSource accepts stream URLs and relative templates.
// Configs whose own source is local may also reference validated local media.
func validateBackupChannelCatchupSource(raw string, allowLocal bool) error {
	const key = model.KeyCatchupSource
	if hasControlChars(raw) {
		return fmt.Errorf("频道 %s 包含控制字符", key)
	}
	template := strings.TrimSpace(raw)
	if template == "" {
		return nil
	}
	if strings.ContainsRune(template, '\\') {
		return fmt.Errorf("频道 %s 的地址无效", key)
	}
	if strings.HasPrefix(template, "//") {
		if !m3u.IsValidHTTPURL("https:" + template) {
			return fmt.Errorf("频道 %s 的地址无效", key)
		}
		return nil
	}
	if allowLocal && isBackupLocalMediaURL(template) {
		return nil
	}
	// A colon before any path, query or placeholder delimiter selects a protocol,
	// including FFmpeg pseudo-protocols with syntax that net/url does not recognize.
	if i := strings.IndexAny(template, ":/?#{$"); i >= 0 && template[i] == ':' && !strings.HasPrefix(template, "&") {
		if !strings.HasPrefix(template[i:], "://") || hasForbiddenURLScheme(template) {
			return fmt.Errorf("频道 %s 使用了不支持的 URL 协议", key)
		}
		if !m3u.IsSupportedStreamURL(template) {
			return fmt.Errorf("频道 %s 的地址无效", key)
		}
		return nil
	}
	// Everything else is appended to the channel's own stream URL, so it can never resolve to a
	// local file on its own. Reject only what some consumer could still interpret as one.
	if hasPathTraversal(template) {
		return fmt.Errorf("频道 %s 的地址无效", key)
	}
	if isBackupUnixAbsolutePath(template) && !allowLocal {
		return fmt.Errorf("频道 %s 不能指向本地路径", key)
	}
	return nil
}

// isBackupUnixAbsolutePath recognizes drive paths, UNC shares and path prefixes under
// common local filesystem roots. Other single-slash paths can be relative URL suffixes.
func isBackupUnixAbsolutePath(raw string) bool {
	if raw == "" {
		return false
	}
	path := strings.ReplaceAll(raw, `\`, "/")
	if strings.HasPrefix(path, "//") {
		host, share, ok := strings.Cut(path[2:], "/")
		return ok && host != "" && share != ""
	}
	if len(path) >= 3 && path[1:3] == ":/" {
		c := path[0]
		return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
	}
	// A bare "/x" is ambiguous: it is a URL path suffix far more often than a filesystem path.
	// Only the well-known local credential/system roots are treated as filesystem paths.
	if !strings.HasPrefix(path, "/") {
		return false
	}
	root, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	switch strings.ToLower(root) {
	case "etc", "users", "home", "root", "private", "var", "tmp", "proc", "sys", "dev", "mnt", "media", "volumes", "windows", "program files":
		return true
	}
	return false
}

// isUnresolvedLogo identifies an ordinary relative artwork path that cannot be
// used without a playlist base. Leave absolute and unsafe references to the
// consumer's URL policy.
func isUnresolvedLogo(raw string) bool {
	if hasControlChars(raw) || strings.ContainsRune(raw, '\\') {
		return false
	}
	ref, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && !ref.IsAbs() && ref.Host == "" && ref.Path != "" &&
		!strings.HasPrefix(ref.Path, "/") && !strings.ContainsAny(ref.Path, `\:`) &&
		!hasControlChars(ref.Path) && !hasPathTraversal(ref.Path)
}

func normalizeBackupChannelLogo(ch model.Channel, allowLocal bool) error {
	logo := ch[model.KeyTvgLogo]
	err := validateBackupChannelLogo(logo, allowLocal)
	if err != nil && isUnresolvedLogo(logo) {
		delete(ch, model.KeyTvgLogo)
		return nil
	}
	return err
}

// validateBackupChannelLogo checks model.KeyTvgLogo. A remote config may only reference a
// network image: a restored file:// or local path would make the UI read a local file.
func validateBackupChannelLogo(raw string, allowLocal bool) error {
	const key = model.KeyTvgLogo
	if hasControlChars(raw) {
		return fmt.Errorf("频道 %s 包含控制字符", key)
	}
	logo := strings.TrimSpace(raw)
	if logo == "" {
		return nil
	}
	// A local config may point at local artwork, exactly as its channels point at local media.
	// That check runs first so a config whose own source is local is not blocked by the generic
	// scheme ban below.
	if allowLocal && isBackupLocalMediaURL(logo) {
		return nil
	}
	if strings.ContainsRune(logo, '\\') {
		return fmt.Errorf("频道 %s 的地址无效", key)
	}
	if hasForbiddenURLScheme(logo) {
		return fmt.Errorf("频道 %s 使用了不支持的 URL 协议", key)
	}
	if !m3u.IsValidHTTPURL(logo) {
		return fmt.Errorf("频道 %s 必须是 http:// 或 https:// 地址", key)
	}
	return nil
}

// validateBackupChannelProxy checks model.KeyHTTPProxy and model.KeySOCKS5Proxy. The value is
// handed to the dialer, so it must be a proxy authority (host:port or a proxy URL) and never a
// local path or a file-reading scheme.
func validateBackupChannelProxy(key, raw string) error {
	if hasControlChars(raw) {
		return fmt.Errorf("频道 %s 包含控制字符", key)
	}
	addr := strings.TrimSpace(raw)
	if addr == "" {
		return nil
	}
	// The dialer accepts "host:port" and a proxy URL; nothing else, and never a file target.
	if strings.ContainsRune(addr, '\\') || hasForbiddenURLScheme(addr) {
		return fmt.Errorf("频道 %s 的代理地址无效", key)
	}
	scheme := "http"
	hostPort := addr
	if idx := strings.Index(addr, "://"); idx >= 0 {
		scheme = strings.ToLower(addr[:idx])
		hostPort = addr[idx+3:]
	} else if isBackupUnixAbsolutePath(addr) {
		return fmt.Errorf("频道 %s 的代理地址无效", key)
	}
	if strings.ContainsAny(hostPort, "/?#") {
		return fmt.Errorf("频道 %s 只能包含主机与端口", key)
	}
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("频道 %s 使用了不支持的代理协议", key)
	}
	if hostPort == "" || strings.ContainsAny(hostPort, " \t\r\n") {
		return fmt.Errorf("频道 %s 的代理地址无效", key)
	}
	if strings.ContainsRune(hostPort, '@') {
		// Channel proxy overrides can carry credentials. Validate the URL and check the
		// authority separately so malformed userinfo never appears in the returned error.
		u, err := url.Parse(scheme + "://" + hostPort)
		if err != nil || u.User == nil || u.Hostname() == "" {
			return fmt.Errorf("频道 %s 的代理地址无效", key)
		}
		credential, _ := u.User.Password()
		if hasControlChars(u.User.Username()) || hasControlChars(credential) {
			return fmt.Errorf("频道 %s 包含控制字符", key)
		}
		hostPort = u.Host
	}
	host, port := hostPort, ""
	if h, p, err := net.SplitHostPort(hostPort); err == nil {
		if p == "" {
			return fmt.Errorf("频道 %s 的代理端口无效", key)
		}
		host, port = h, p
	} else if strings.HasPrefix(hostPort, "[") && strings.HasSuffix(hostPort, "]") {
		host = strings.Trim(hostPort, "[]")
	}
	if net.ParseIP(strings.Trim(host, "[]")) == nil {
		if _, err := validateCanonicalUserProxyHost(host); err != nil {
			return fmt.Errorf("频道 %s 的主机地址无效", key)
		}
	}
	if port != "" {
		if _, err := validateUserProxyPort(port); err != nil {
			return fmt.Errorf("频道 %s 的代理端口无效", key)
		}
	}
	return nil
}

func readBackupRoute(dec *jsontext.Decoder) (model.Channel, error) {
	if dec.PeekKind() != jsontext.KindBeginObject {
		return nil, errors.New("备份备用线路必须是 JSON 对象")
	}
	_, _ = dec.ReadToken()
	route := make(model.Channel)
	for dec.PeekKind() != jsontext.KindEndObject {
		if len(route) >= maxBackupRouteKeys {
			return nil, errors.New("备份备用线路字段数量超过上限")
		}
		name, err := dec.ReadToken()
		if err != nil {
			return nil, errors.New("备份备用线路字段无效")
		}
		key := name.String()
		if len(key) > maxBackupSettingKeyLen {
			return nil, errors.New("备份备用线路字段名过长")
		}
		token, err := dec.ReadToken()
		if err != nil || token.Kind() != jsontext.KindString {
			return nil, errors.New("备份备用线路字段必须是字符串")
		}
		value := token.String()
		limit := maxBackupStringLen
		if key == model.KeySubChannels {
			limit = maxBackupSubRoutesBytes
		}
		if len(value) > limit {
			return nil, errors.New("备份备用线路字段值过长")
		}
		route[key] = value
	}
	_, err := dec.ReadToken()
	if err != nil {
		return nil, errors.New("备份备用线路格式无效")
	}
	return route, nil
}

func writeBackupConfigs(q sqlQueryer, enc *jsontext.Encoder, budget *backupChannelBudget) error {
	const query = `
SELECT
	id, title, config_type, remote_url, username, password, epg_url,
	url_tvgs_json, catchup, catchup_source, headers_json, meta_data_json, extra_info,
	channels_json, category_list_json, ban_category_list_json, selected_category,
	channel_count, seq, refresh_interval, auto_refresh, auto_refresh_preview,
	no_preview, hide_delay, archive, invalid, exp_date, merge_source_ids_json,
	proxy_id, COALESCE(lp.last_play_json,''), category_map_json, selected, rev, created_at, updated_at
FROM configs LEFT JOIN config_last_play lp ON lp.config_id=configs.id
ORDER BY seq ASC, created_at ASC, id ASC;
`
	rows, err := q.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()
	if err := enc.WriteToken(jsontext.BeginArray); err != nil {
		return err
	}
	for count := 0; rows.Next(); count++ {
		if count >= maxBackupConfigs {
			return fmt.Errorf("备份配置数量超过上限（最大 %d）", maxBackupConfigs)
		}
		var raw []byte
		cfg, err := scanConfigRow(rows, &raw)
		if err != nil {
			return err
		}
		if err := writeBackupConfig(enc, cfg, raw, budget); err != nil {
			return fmt.Errorf("export config %s: %w", cfg.ID, err)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return enc.WriteToken(jsontext.EndArray)
}

// Stream each channel while checking the stored []map[string]string shape. Only
// the small config metadata passes through a separate encoder.
func writeBackupConfig(enc *jsontext.Encoder, cfg *model.Config, raw []byte, budget *backupChannelBudget) error {
	ctx := exportChannelContext{allowLocal: backupConfigAllowsLocal(cfg.Type, cfg.RemoteURL), merged: cfg.Type == model.ConfigTypeMerge}
	if len(cfg.LastPlay) > 0 {
		if err := budget.prepareExportChannel(cfg.LastPlay, ctx, 0); err != nil {
			return err
		}
	}
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	count, err := writeStoredChannels(enc, raw, ctx, budget)
	if err != nil {
		return err
	}
	if cfg.ChannelCount == 0 {
		cfg.ChannelCount = count
	}
	cfg.URLTvgs = exportGuideURLs(cfg.URLTvgs)
	meta, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	dec := jsontext.NewDecoder(bytes.NewReader(meta))
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	for dec.PeekKind() != jsontext.KindEndObject {
		name, err := dec.ReadToken()
		if err != nil {
			return err
		}
		if err := enc.WriteToken(name); err != nil {
			return err
		}
		value, err := dec.ReadValue()
		if err != nil {
			return err
		}
		if err := enc.WriteValue(value); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndObject)
}

// Keep the first distinct guides in source order for databases predating the merge cap.
func exportGuideURLs(guides []string) []string {
	seen := make(map[string]bool, min(len(guides), maxBackupEPGURLs))
	out := guides[:0]
	for _, guide := range guides {
		if hasControlChars(guide) {
			continue
		}
		guide = strings.TrimSpace(guide)
		if guide == "" || len(guide) > maxBackupStringLen || seen[guide] || !isBackupGuideReference(guide) {
			continue
		}
		seen[guide] = true
		out = append(out, guide)
		if len(out) == maxBackupEPGURLs {
			break
		}
	}
	return out
}

// The enclosing config omits an empty channels field. A nonempty list
// contains channel objects with string values (or historical null maps).
func writeStoredChannels(enc *jsontext.Encoder, raw []byte, ctx exportChannelContext, budget *backupChannelBudget) (int, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0, nil
	}
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	token, err := dec.ReadToken()
	if err != nil {
		return 0, err
	}
	if token.Kind() != jsontext.KindBeginArray {
		return 0, errors.New("expected channel array")
	}
	nonempty := dec.PeekKind() != jsontext.KindEndArray
	if nonempty {
		if err := enc.WriteToken(jsontext.String("channels")); err != nil {
			return 0, err
		}
		if err := enc.WriteToken(jsontext.BeginArray); err != nil {
			return 0, err
		}
	}
	count := 0
	for dec.PeekKind() != jsontext.KindEndArray {
		var ch model.Channel
		if err := jsonv2.UnmarshalDecode(dec, &ch); err != nil {
			return 0, err
		}
		if err := budget.prepareExportChannel(ch, ctx, 0); err != nil {
			return 0, err
		}
		if err := jsonv2.MarshalEncode(enc, ch, jsonv2.Deterministic(true), jsonv2.FormatNilMapAsNull(true)); err != nil {
			return 0, err
		}
		count++
	}
	if _, err := dec.ReadToken(); err != nil {
		return 0, err
	}
	if nonempty {
		if err := enc.WriteToken(jsontext.EndArray); err != nil {
			return 0, err
		}
	}
	if _, err := dec.ReadToken(); err != io.EOF {
		return 0, errors.New("trailing channel data")
	}
	return count, nil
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
		if err := json.Unmarshal([]byte(chJSON), &fav.Channel); err != nil || !hasValidChannelIdentity(fav.Channel) {
			return nil, errors.New("invalid stored favorite channel")
		}
		canonicalKey := fav.Channel.RecomputeKey()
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
	// The internal config revision sequence is store bookkeeping, not a user setting, so it
	// never appears in ListSettings or an exported backup.
	rows, err := q.Query(`SELECT k, v FROM kv_settings WHERE k <> ? ORDER BY k ASC`, configRevSeqKey)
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

func listRecentlyPlayedQuery(q sqlQueryer, budget *backupChannelBudget) ([]model.RecentlyPlay, error) {
	rows, err := q.Query(
		`SELECT r.key, COALESCE(c.id, ''), COALESCE(c.config_type, ''), COALESCE(c.remote_url, ''), r.channel_json, r.seq, r.played_at
		 FROM recently_play r LEFT JOIN configs c ON c.id = r.config_id
		 ORDER BY r.played_at DESC, r.seq DESC, r.key ASC`,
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
		var kind model.ConfigType
		var remoteURL string
		if err := rows.Scan(&rec.Key, &rec.ConfigID, &kind, &remoteURL, &chJSON, &rec.Seq, &playedUnix); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(chJSON), &rec.Channel); err != nil || !hasValidChannelIdentity(rec.Channel) {
			return nil, errors.New("invalid stored recently played channel")
		}
		ctx := exportChannelContext{allowLocal: rec.ConfigID == "" || backupConfigAllowsLocal(kind, remoteURL), merged: kind == model.ConfigTypeMerge}
		if err := budget.prepareExportChannel(rec.Channel, ctx, 0); err != nil {
			return nil, err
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
