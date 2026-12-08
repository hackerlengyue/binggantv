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
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/idna"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/source"
	"binggantv/internal/store/fileops"
)

const (
	// currentBackupVersion is the envelope version exported by this build. Version 2 is the
	// first envelope that may carry checkpointIdentityVersion, so an older strict reader that
	// rejects unknown top-level fields refuses the file by version instead of by field.
	// ImportBackup keeps accepting every version from 1 through currentBackupVersion.
	currentBackupVersion = 2

	// checkpointIdentityVersion is the playback_progress ID identity generation stamped into
	// exports. Version 2 checkpoints already use the current RequestHeaderIdentity semantics
	// (explicit empty header clears and empty continuation delimiters), so ImportBackup must
	// not pass them through the legacy pre-v2 re-key migration. Backups written before the
	// field existed carry 0 and keep the historical migration behavior.
	checkpointIdentityVersion = 2

	// MaxBackupBytes bounds the serialized backup on export and restore.
	MaxBackupBytes   = 128 << 20
	maxBackupRecords = 100_000
	maxBackupConfigs = 4096

	// maxBackupTotalChannels bounds the channels a restore may materialize across every
	// config, last-play snapshot, favorite, history row and alternate route. The M3U
	// importer accepts up to 250,000 channels+routes in a single playlist, so this cap
	// leaves headroom for two full 250,000-channel playlists plus last-play snapshots,
	// favorites, history rows, and alternate routes within maxBackupChannelPayloadBytes
	// while still stopping tiny-channel OOM bombs.
	maxBackupTotalChannels = 550_000
	maxBackupChannels      = maxBackupTotalChannels

	// maxBackupChannelPayloadBytes bounds the estimated size of decoded channel data.
	maxBackupChannelPayloadBytes = 64 << 20

	maxBackupJSONDepth = 32
	// MaxBackupStringLen bounds individual channel string fields (such as group-title)
	// so persisted edits always stay exportable by ExportBackup.
	MaxBackupStringLen = 64 << 10
	maxBackupStringLen = MaxBackupStringLen
	maxBackupSubRoutes = m3u.MaxSubChannelsPerChannel
	// Route JSON is charged both as a channel field and as decoded routes.
	maxBackupSubRoutesBytes = maxBackupChannelPayloadBytes / 2
	maxBackupRouteKeys      = 128
	maxBackupEPGURLs        = m3u.MaxConfigEPGURLs

	// maxBackupJSONTokens is the fixed baseline token budget for tokens outside recognized
	// channel snapshots. It bounds a tiny-but-pathological token stream (an array of millions
	// of empty objects, or deeply nested empty arrays) so such a payload is rejected in the
	// pre-scan instead of materializing hundreds of MiB of values in json.Unmarshal.
	// Recognized channel snapshot fields are accounted separately and never subsidize this
	// baseline budget.
	maxBackupJSONTokens = 4_000_000

	maxBackupSettings        = 256
	maxBackupSettingKeyLen   = 128
	maxBackupSettingValueLen = 1 << 20

	// maxBackupBlockedProgressOwners bounds the retained legacy ownership metadata a restore
	// accepts. The map only grows when a blocked pre-v2 merge leaves a destination row in place,
	// so it can never exceed the number of restored checkpoints.
	maxBackupBlockedProgressOwners = maxBackupRecords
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
	"version":                     {},
	"exportedAt":                  {},
	"settings":                    {},
	"configs":                     {},
	"favorites":                   {},
	"userProxies":                 {},
	"fusionCalibrations":          {},
	"recentlyPlayed":              {},
	"playbackProgress":            {},
	"browserBookmarks":            {},
	"checkpointIdentityVersion":   {},
	"blockedLegacyProgressOwners": {},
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
	// CheckpointIdentityVersion records which playback_progress ID generation produced
	// PlaybackProgress. Older backups omit it (0) and keep the legacy re-key repair.
	CheckpointIdentityVersion int `json:"checkpointIdentityVersion,omitempty"`
	// BlockedLegacyProgressOwners carries the retained legacy-row bookkeeping
	// (legacy playback_progress ID -> canonical ID) across an export/restore. A pre-v2 merge
	// that cannot relocate a destination legacy row records its known owner; without this
	// metadata a restore into a fresh store would forget the row is legacy and a retry of the
	// same backup would move or overwrite it. The field is omitted when empty, so ordinary
	// backups remain readable by older v2 readers.
	BlockedLegacyProgressOwners map[string]string `json:"blockedLegacyProgressOwners,omitempty"`
}

// BackupRestoreSummary reports the number of records restored by ImportBackup
// or found in a backup file by InspectBackupSummary.
type BackupRestoreSummary struct {
	Configs            int
	Favorites          int
	UserProxies        int
	Settings           int
	FusionCalibrations int
	RecentlyPlayed     int
	PlaybackProgress   int
	BrowserBookmarks   int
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

// BackupSelection selects which of the 8 backup sections an export writes or a
// restore applies. The zero value selects nothing; use AllBackupSections for
// the complete v2 backup that ExportBackup and ImportBackup always produce.
type BackupSelection struct {
	Configs            bool
	Favorites          bool
	UserProxies        bool
	Settings           bool
	FusionCalibrations bool
	RecentlyPlayed     bool
	PlaybackProgress   bool
	BrowserBookmarks   bool
}

// AllBackupSections selects all 8 backup sections.
func AllBackupSections() BackupSelection {
	return BackupSelection{
		Configs:            true,
		Favorites:          true,
		UserProxies:        true,
		Settings:           true,
		FusionCalibrations: true,
		RecentlyPlayed:     true,
		PlaybackProgress:   true,
		BrowserBookmarks:   true,
	}
}

// Any reports whether at least one backup section is selected.
func (sel BackupSelection) Any() bool {
	return sel.Configs || sel.Favorites || sel.UserProxies || sel.Settings ||
		sel.FusionCalibrations || sel.RecentlyPlayed || sel.PlaybackProgress ||
		sel.BrowserBookmarks
}

// InspectBackupSummary validates a raw backup payload read-only and returns
// per-section counts so callers can present non-empty sections before writing
// to SQLite.
func InspectBackupSummary(raw []byte) (summary BackupRestoreSummary, err error) {
	defer recoverBackupPanic("inspect", &err)
	prep, err := parseAndValidateBackupMode(raw, true)
	if err != nil {
		return BackupRestoreSummary{}, err
	}
	return BackupRestoreSummary{
		Configs:            prep.configCount,
		Favorites:          len(prep.favorites),
		UserProxies:        len(prep.proxies),
		Settings:           len(prep.settingKeys),
		FusionCalibrations: len(prep.calibrations),
		RecentlyPlayed:     len(prep.recentlyPlayed),
		PlaybackProgress:   len(prep.playbackProgress),
		BrowserBookmarks:   len(prep.bookmarks),
	}, nil
}

// ExportBackup reads all configs, favorites, user_proxies, kv_settings, fusion_calibration,
// recently_play, playback_progress, and browser_bookmarks rows inside a single read snapshot
// transaction and returns an indented JSON backup payload.
func (s *Store) ExportBackup() (data []byte, err error) {
	return s.ExportBackupSelected(AllBackupSections())
}

// ExportBackupSelected is ExportBackup restricted to sel. Unselected sections
// are still emitted in the v2 envelope (as [] or {}) so older readers keep
// accepting the file; only the selected sections are queried and serialized.
func (s *Store) ExportBackupSelected(sel BackupSelection) (data []byte, err error) {
	defer recoverBackupPanic("export", &err)
	if s == nil || s.db == nil {
		return nil, errors.New("store is closed")
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin backup export snapshot: %w", err)
	}
	defer tx.Rollback()

	favorites := []model.Favorite{}
	if sel.Favorites {
		favorites, err = listFavoritesQuery(tx)
		if err != nil {
			return nil, fmt.Errorf("export favorites: %w", err)
		}
	}
	proxies := []model.UserProxy{}
	if sel.UserProxies {
		proxies, err = listUserProxiesQuery(tx)
		if err != nil {
			return nil, fmt.Errorf("export user proxies: %w", err)
		}
	}
	settings := map[string]string{}
	if sel.Settings {
		settings, err = listSettingsQuery(tx)
		if err != nil {
			return nil, fmt.Errorf("export settings: %w", err)
		}
		for key := range settings {
			if !isBackupSettingKey(key) {
				delete(settings, key)
			}
		}
		// Older stores carried device-local history and WebDAV credentials in ui_state_v1.
		// Strip both before exporting the portable preferences.
		scrubLegacyDeviceLocalUIState(settings)
		// Sanitize invalid legacy drafts BEFORE normalizeBackupProxyAddr, whose
		// validation rejects an unusable cached address outright. An existing
		// database must always produce an exportable snapshot.
		if err := normalizeExportedBackupUIState(settings); err != nil {
			return nil, err
		}
		normProxies := proxies
		if !sel.UserProxies {
			// Load named proxies strictly to strip cached named-proxy credentials
			// from ui_state_v1.customProxyAddr without serializing userProxies.
			normProxies, err = listUserProxiesQuery(tx)
			if err != nil {
				return nil, fmt.Errorf("export settings proxy normalization: %w", err)
			}
		}
		if err := normalizeBackupProxyAddr(settings, normProxies); err != nil {
			return nil, err
		}
	}
	calibrations := []model.FusionCalibration{}
	if sel.FusionCalibrations {
		calibrations, err = listFusionCalibrationsQuery(tx)
		if err != nil {
			return nil, fmt.Errorf("export fusion calibrations: %w", err)
		}
	}
	budget := &backupChannelBudget{}
	recentlyPlayed := []model.RecentlyPlay{}
	if sel.RecentlyPlayed {
		recentlyPlayed, err = listRecentlyPlayedQuery(tx, budget)
		if err != nil {
			return nil, fmt.Errorf("export recently played: %w", err)
		}
	}
	playbackProgress := []model.PlaybackProgress{}
	var blockedOwners map[string]string
	if sel.PlaybackProgress {
		playbackProgress, err = listPlaybackProgressQuery(tx)
		if err != nil {
			return nil, fmt.Errorf("export playback progress: %w", err)
		}
		// Retained legacy ownership is bookkeeping, not a setting, but a restore into a fresh store
		// needs it to recognize the legacy rows a pre-v2 merge kept in place.
		blockedOwners, err = loadBlockedLegacyProgressOwnersTx(tx)
		if err != nil {
			return nil, fmt.Errorf("export blocked legacy progress owners: %w", err)
		}
	}
	bookmarks := []model.BrowserBookmark{}
	if sel.BrowserBookmarks {
		bookmarks, err = listBrowserBookmarksQuery(tx)
		if err != nil {
			return nil, fmt.Errorf("export browser bookmarks: %w", err)
		}
	}
	payload := BackupPayload{
		Version:                     currentBackupVersion,
		ExportedAt:                  time.Now().UTC(),
		Settings:                    settings,
		Favorites:                   favorites,
		UserProxies:                 proxies,
		FusionCalibrations:          calibrations,
		RecentlyPlayed:              recentlyPlayed,
		PlaybackProgress:            playbackProgress,
		BrowserBookmarks:            bookmarks,
		CheckpointIdentityVersion:   checkpointIdentityVersion,
		BlockedLegacyProgressOwners: sanitizeBlockedLegacyProgressOwners(blockedOwners, playbackProgress),
	}
	for i := range favorites {
		fav := &favorites[i]
		if len(fav.Key) > maxBackupStringLen {
			return nil, fmt.Errorf("备份导出内容未通过恢复校验：备份字符串过长（最大 %d 字节）", maxBackupStringLen)
		}
		if err := budget.prepareExportChannel(fav.Channel, exportChannelContext{allowLocal: true}, 0); err != nil {
			return nil, err
		}
		preBytes := channelSnapshotBytes(fav.Channel)
		ck := fav.Channel.RecomputeKey()
		fav.Channel[model.KeyEntryID] = ck
		if len(fav.Channel) > maxBackupRouteKeys {
			return nil, errors.New("备份频道字段数量超过上限")
		}
		if len(ck) > maxBackupStringLen {
			return nil, fmt.Errorf("备份字符串过长（最大 %d 字节）", maxBackupStringLen)
		}
		if err := budget.chargeBytes(channelSnapshotBytes(fav.Channel) - preBytes); err != nil {
			return nil, err
		}
	}
	if err := validateExportedPayloadInline(&payload, sel, budget); err != nil {
		return nil, fmt.Errorf("备份导出内容未通过恢复校验：%w", err)
	}
	// The config section is emitted directly from the snapshot, one row at a time.
	var buf bytes.Buffer
	var rawSize int64
	if sel.Configs {
		if err := tx.QueryRow(`SELECT coalesce(sum(octet_length(channels_json)),0) FROM configs`).Scan(&rawSize); err != nil {
			return nil, err
		}
	}
	buf.Grow(int(min(rawSize, 8<<20)))
	configs := jsonv2.MarshalToFunc(func(enc *jsontext.Encoder, _ []*model.Config) error {
		if !sel.Configs {
			return writeEmptyBackupArray(enc)
		}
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
	channel      model.Channel
	seq          int
	createdAt    int64
}

// reservedFavoriteSnapshot is the canonical record an incoming favorite will write at one
// reserved address. It lets a displaced legacy occupant be compared against the incoming row
// that takes its place, instead of being rehomed as a second copy of the same favorite.
type reservedFavoriteSnapshot struct {
	canonicalKey string
	channel      model.Channel
}

func (fav preparedFavorite) reservedSnapshot() reservedFavoriteSnapshot {
	if fav.channel != nil {
		return reservedFavoriteSnapshot{canonicalKey: fav.canonicalKey, channel: fav.channel}
	}
	ch, key := canonicalFavoriteChannel(mustDecodeChannel(fav.chJSON))
	return reservedFavoriteSnapshot{canonicalKey: key, channel: ch}
}

type preparedRecentlyPlay struct {
	key           string
	configID      string
	chJSON        string
	seq           int64
	playedAt      int64
	requiresLocal bool
}

type preparedBackup struct {
	configCount               int
	configs                   []*PreparedConfigSave
	favorites                 []preparedFavorite
	proxies                   []model.UserProxy
	settingKeys               []string
	settings                  map[string]string
	calibrations              []model.FusionCalibration
	recentlyPlayed            []preparedRecentlyPlay
	playbackProgress          []model.PlaybackProgress
	bookmarks                 []model.BrowserBookmark
	checkpointIdentityVersion int
	// incomingProgress holds the compact legacy->current remap table computed incrementally
	// during parseAndValidateBackup ONLY for pre-v2 backups carrying network playback progress.
	incomingProgress incomingProgressResolution
	// historySnapshots holds only incoming recently-played channels relevant to pre-v2 network
	// playback progress BEFORE key deduplication. A dropped row can be the only evidence linking
	// a pre-v2 checkpoint to its channel on Replace. Nil when the backup has no legacy progress.
	historySnapshots []model.Channel
	// blockedLegacyProgressOwners preserves the retained legacy-row ownership carried by the
	// backup; ImportBackup merges it into the destination bookkeeping after the progress rows
	// are written.
	blockedLegacyProgressOwners map[string]string
}

// backupChannelBudget tracks the same decoded channel, record, EPG and non-channel token
// footprint on export and restore.
type backupChannelBudget struct {
	count           int
	bytes           int
	records         int
	epgURLs         int
	unrelatedTokens int
}

func (b *backupChannelBudget) chargeRecords(n int) error {
	b.records += n
	if b.records > maxBackupRecords {
		return fmt.Errorf("备份记录数量超过上限（最大 %d）", maxBackupRecords)
	}
	return nil
}

func (b *backupChannelBudget) chargeEPGURLs(n int) error {
	b.epgURLs += n
	if b.epgURLs > maxBackupRecords {
		return fmt.Errorf("备份 EPG 地址数量超过上限（每个配置最多 %d，总计最多 %d）", maxBackupEPGURLs, maxBackupRecords)
	}
	return nil
}

func (b *backupChannelBudget) chargeUnrelatedTokens(n int) error {
	b.unrelatedTokens += n
	if b.unrelatedTokens > maxBackupJSONTokens {
		return fmt.Errorf("备份 JSON 元素数量超过上限（最大 %d 个标记）", maxBackupJSONTokens)
	}
	return nil
}

func (b *backupChannelBudget) charge(bytesPerRecord int) error {
	b.count++
	if b.count > maxBackupTotalChannels {
		return fmt.Errorf("备份频道数量超过上限（最大 %d）", maxBackupTotalChannels)
	}
	return b.chargeBytes(bytesPerRecord)
}

func (b *backupChannelBudget) chargeBytes(delta int) error {
	b.bytes += delta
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
	for key, value := range ch {
		if model.IsBoundedVODMetadata(key) {
			ch[key] = model.LimitVODMetadata(value)
		}
	}
	ctx.allowLocal = channelAllowsLocal(ch, ctx.allowLocal)
	ctx.merged = ctx.merged || strings.TrimSpace(ch[model.KeyMergeSourceID]) != ""
	// A stored channel carries whatever an untrusted playlist or an older build
	// wrote. Import validation stays strict; only this exported copy is
	// normalized, so one bad optional attribute can no longer make every
	// backup of the whole store fail.
	sanitizeExportedChannel(ch, ctx.allowLocal, depth)
	if !ctx.allowLocal && isAppManagedCustomLogoPath(ch[model.KeyTvgLogo]) {
		// An imported custom logo lives in this machine's own logo directory.
		// A provider snapshot cannot carry that file to another machine, so the
		// artwork is omitted and the route exports cleanly. Arbitrary local
		// paths still reach normalizeBackupChannelLogo and fail validation.
		delete(ch, model.KeyTvgLogo)
	}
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
	if len(ch) > maxBackupRouteKeys {
		return errors.New("备份频道字段数量超过上限")
	}
	if !hasValidChannelIdentity(ch) {
		return errors.New("缺少有效的频道流地址或标识")
	}
	for _, key := range []string{model.KeyURL, model.KeyFusionVideo, model.KeyFusionAudio} {
		raw := ch[key]
		if hasControlChars(raw) {
			return fmt.Errorf("频道 %s 包含控制字符", key)
		}
		addr := strings.TrimSpace(raw)
		if addr != "" && !isValidBackupStreamAddr(addr) &&
			!(ctx.allowLocal && isBackupLocalMediaURL(addr)) {
			return fmt.Errorf("频道 %s 的流地址无效", key)
		}
	}
	if err := walkBackupRoutes(ch, depth, true, func(route model.Channel, depth int) error {
		return b.prepareExportChannel(route, ctx, depth)
	}); err != nil {
		return err
	}
	if len(ch[model.KeySubChannels]) > maxBackupSubRoutesBytes {
		return errors.New("备份备用线路长度超过上限")
	}
	return b.charge(channelSnapshotBytes(ch))
}

// validateExportedPayloadInline enforces the exact import-side non-config validation rules
// and structural budgets during export without re-parsing or re-marshaling the serialized JSON.
func validateExportedPayloadInline(payload *BackupPayload, sel BackupSelection, budget *backupChannelBudget) error {
	if sel.UserProxies {
		seenProxyIDs := make(map[string]struct{}, len(payload.UserProxies))
		for i, p := range payload.UserProxies {
			if len(p.ID) > maxBackupStringLen || len(p.Name) > maxBackupStringLen ||
				len(p.Type) > maxBackupStringLen || len(p.Host) > maxBackupStringLen ||
				len(p.Port) > maxBackupStringLen || len(p.Username) > maxBackupStringLen ||
				len(p.Password) > maxBackupStringLen {
				return fmt.Errorf("备份字符串过长（最大 %d 字节）", maxBackupStringLen)
			}
			id := strings.TrimSpace(p.ID)
			if id != "" {
				if _, dup := seenProxyIDs[id]; dup {
					return fmt.Errorf("备份代理 userProxies[%d] 存在重复 ID", i)
				}
				seenProxyIDs[id] = struct{}{}
			}
			p.Type = strings.ToUpper(strings.TrimSpace(p.Type))
			switch p.Type {
			case "HTTP", "HTTPS", "SOCKS5", "SOCKS5H":
			default:
				return fmt.Errorf("备份代理 userProxies[%d] 类型无效", i)
			}
			host, err := validateUserProxyHost(p.Host)
			if err != nil {
				return fmt.Errorf("备份代理 userProxies[%d] 主机地址无效：%w", i, err)
			}
			p.Host = host
			port, err := validateUserProxyPort(p.Port)
			if err != nil {
				return fmt.Errorf("备份代理 userProxies[%d] 端口无效", i)
			}
			p.Port = port
			if err := validateUserProxyURL(p); err != nil {
				return fmt.Errorf("备份代理 userProxies[%d] 地址无效：%w", i, err)
			}
		}
	}
	if sel.Settings {
		if len(payload.Settings) > maxBackupSettings {
			return fmt.Errorf("备份设置数量超过上限（最大 %d）", maxBackupSettings)
		}
		for k, v := range payload.Settings {
			if len(k) > maxBackupSettingKeyLen {
				return fmt.Errorf("备份设置的键名过长（最大 %d 字节）", maxBackupSettingKeyLen)
			}
			if len(v) > maxBackupSettingValueLen {
				return fmt.Errorf("备份设置的值过大（最大 %d 字节）", maxBackupSettingValueLen)
			}
			if hasControlChars(k) {
				return errors.New("备份设置的键名包含控制字符")
			}
			if err := validateBackupSetting(k, v); err != nil {
				return err
			}
		}
	}
	for i, cal := range payload.FusionCalibrations {
		if strings.TrimSpace(cal.ChannelKey) == "" {
			return fmt.Errorf("备份音画校准 fusionCalibrations[%d] 缺少频道键", i)
		}
		if len(cal.ChannelKey) > maxBackupStringLen {
			return fmt.Errorf("备份字符串过长（最大 %d 字节）", maxBackupStringLen)
		}
	}
	for i, prog := range payload.PlaybackProgress {
		if strings.TrimSpace(prog.ID) == "" {
			return fmt.Errorf("备份播放进度 playbackProgress[%d] 缺少标识 ID", i)
		}
		if len(prog.ID) > maxBackupStringLen || len(prog.Kind) > maxBackupStringLen {
			return fmt.Errorf("备份字符串过长（最大 %d 字节）", maxBackupStringLen)
		}
	}
	if len(payload.BlockedLegacyProgressOwners) > maxBackupBlockedProgressOwners {
		return fmt.Errorf("备份遗留进度归属数量超过上限（最大 %d）", maxBackupBlockedProgressOwners)
	}
	for i, b := range payload.BrowserBookmarks {
		if hasControlChars(b.RecordID) {
			return fmt.Errorf("备份网页书签 browserBookmarks[%d] 的 ID 包含控制字符", i)
		}
		if len(b.RecordID) > maxBackupStringLen || len(b.Title) > maxBackupStringLen ||
			len(b.URL) > maxBackupStringLen || len(b.IconURL) > maxBackupStringLen {
			return fmt.Errorf("备份字符串过长（最大 %d 字节）", maxBackupStringLen)
		}
		if _, err := model.ValidateBookmarkURL(b.URL); err != nil {
			return fmt.Errorf("备份网页书签 browserBookmarks[%d] 地址无效", i)
		}
		if math.IsNaN(b.Position) || math.IsInf(b.Position, 0) {
			return fmt.Errorf("备份网页书签 browserBookmarks[%d] 位置无效：%v", i, b.Position)
		}
	}
	nonConfigRecords := len(payload.Settings) + len(payload.Favorites) + len(payload.UserProxies) +
		len(payload.FusionCalibrations) + len(payload.RecentlyPlayed) + len(payload.PlaybackProgress) +
		len(payload.BrowserBookmarks) + len(payload.BlockedLegacyProgressOwners)
	if err := budget.chargeRecords(nonConfigRecords); err != nil {
		return err
	}
	nonConfigTokens := 28 + 2*len(payload.Settings) + 8*len(payload.Favorites) + 18*len(payload.UserProxies) +
		8*len(payload.FusionCalibrations) + 10*len(payload.RecentlyPlayed) + 10*len(payload.PlaybackProgress) +
		16*len(payload.BrowserBookmarks) + 2*len(payload.BlockedLegacyProgressOwners)
	return budget.chargeUnrelatedTokens(nonConfigTokens)
}

// stripBackupControls removes Unicode control characters from a single-line
// exported string. The strict restore validator rejects them, so an exported
// snapshot must not carry them even when an older database still does.
func stripBackupControls(s string) string {
	if !hasControlChars(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// truncateBackupUTF8 returns at most limit bytes of s without splitting a
// multibyte rune.
func truncateBackupUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

// stripBackupMultilineControls removes control characters from a field that
// legitimately spans lines (channel names round-trip wrapped titles, and the
// header draft keeps its own separators). CR, LF and tab survive; everything
// else control-like is dropped.
func stripBackupMultilineControls(s string) string {
	if !hasControlChars(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' {
			b.WriteRune(r)
			continue
		}
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// backupChannelAllowsMultiline reports whether an exported channel field may
// keep line breaks. The playlist parser maps the internal x-kankan-name marker
// into Channel.Name for wrapped titles, so both spellings are handled.
func backupChannelAllowsMultiline(key string) bool {
	switch key {
	case model.KeyName, "x-kankan-name":
		return true
	}
	return false
}

func isBackupHexByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// trimIncompletePercentEscape backs off a trailing "%" or "%X" so a truncated
// URL never ends inside a percent escape; url.Parse rejects that outright.
func trimIncompletePercentEscape(s string) string {
	for {
		n := len(s)
		i := n
		for i > 0 && isBackupHexByte(s[i-1]) {
			i--
		}
		if i > 0 && s[i-1] == '%' && n-i < 2 {
			s = s[:i-1]
			continue
		}
		return s
	}
}

// backupChannelStreamURLValid mirrors validateBackupChannel's stream address
// rule so a truncated export still passes the restore validator.
func backupChannelStreamURLValid(raw string, allowLocal bool) bool {
	addr := strings.TrimSpace(raw)
	return (m3u.IsSupportedStreamURL(addr) && !strings.ContainsRune(addr, '\\')) ||
		(allowLocal && isBackupLocalMediaURL(addr))
}

// truncateBackupURL returns at most limit bytes of a URL that still satisfies
// valid. It backs off any incomplete percent escape and, when a cut inside
// userinfo, an IPv6 literal, or a port defeated the direct cut, earlier URL
// delimiters. A truncated form must also keep the original scheme and host:
// slicing a long userinfo can otherwise turn part of the credentials into a
// fake destination. ok is false when no valid truncation exists.
func truncateBackupURL(s string, limit int, valid func(string) bool) (string, bool) {
	orig, origErr := url.Parse(strings.TrimSpace(s))
	// authorityKept guards every candidate: userinfo, IPv6 literals, and ports
	// all sit before the first path delimiter, so a byte cut that ignores them
	// can silently retarget the stream. An unparseable original keeps the old
	// shape checks instead of rejecting everything.
	authorityKept := func(candidate string) bool {
		if origErr != nil || orig.Scheme == "" || orig.Host == "" {
			return true
		}
		cand, err := url.Parse(strings.TrimSpace(candidate))
		return err == nil && cand.Scheme == orig.Scheme && cand.Host == orig.Host
	}
	accept := func(candidate string) (string, bool) {
		if candidate == "" || !valid(candidate) || !authorityKept(candidate) {
			return "", false
		}
		return candidate, true
	}
	truncate := func(source string) (string, bool) {
		candidate := trimIncompletePercentEscape(truncateBackupUTF8(source, limit))
		if out, ok := accept(candidate); ok {
			return out, true
		}
		search := candidate
		for attempts := 0; attempts < 8 && len(search) > 0; attempts++ {
			cut := strings.LastIndexAny(search, "/?#&;")
			if cut < 0 {
				break
			}
			prefix := trimIncompletePercentEscape(truncateBackupUTF8(source[:cut+1], limit))
			if out, ok := accept(prefix); ok {
				return out, true
			}
			search = search[:cut]
		}
		return "", false
	}
	if out, ok := truncate(s); ok {
		return out, true
	}
	// A cut inside userinfo or an IP literal can defeat every delimiter. Parse
	// the original and rebuild without its credentials so the result names the
	// same destination; keep the path and query where they fit.
	if origErr == nil && orig.Scheme != "" && orig.Host != "" {
		if orig.User != nil {
			withoutUser := *orig
			withoutUser.User = nil
			if out, ok := truncate(withoutUser.String()); ok {
				return out, true
			}
		}
		// The origin is the only part a truncated stream address can still name
		// reliably; if even that does not fit, no restorable form exists.
		origin := orig.Scheme + "://" + orig.Host
		if len(origin) <= limit {
			if out, ok := accept(origin); ok {
				return out, true
			}
		}
	}
	return "", false
}

// truncateEssentialBackupValue shortens an identity-bearing channel value to
// the backup field limit. URL values must stay valid after the cut; ok is false
// when no valid representation fits and the caller drops the field.
func truncateEssentialBackupValue(key, value string, allowLocal bool) (string, bool) {
	switch key {
	case model.KeyURL, model.KeyFusionVideo, model.KeyFusionAudio:
		return truncateBackupURL(value, maxBackupStringLen, func(s string) bool {
			return backupChannelStreamURLValid(s, allowLocal)
		})
	}
	return truncateBackupUTF8(value, maxBackupStringLen), true
}

// isEssentialBackupChannelValue reports whether key establishes the channel's
// identity. Such a value is truncated instead of dropped when it exceeds the
// backup field limit, because dropping it would leave the record restorable
// only as an invalid channel.
func isEssentialBackupChannelValue(key string) bool {
	switch key {
	case model.KeyURL, model.KeyFusionVideo, model.KeyFusionAudio, model.KeyStalkerCmd, model.KeyStreamID:
		return true
	}
	return false
}

// sanitizeExportedChannel normalizes one exported channel snapshot into a shape
// the strict restore validator accepts. It never runs on import data.
func sanitizeExportedChannel(ch model.Channel, allowLocal bool, depth int) {
	keyLimit := maxBackupStringLen
	if depth > 0 {
		// Nested alternate routes are re-read by readBackupRoute, which applies
		// the tighter member-name limit.
		keyLimit = maxBackupSettingKeyLen
	}
	for key, value := range ch {
		if hasControlChars(key) || len(key) > keyLimit {
			delete(ch, key)
			continue
		}
		if key == model.KeySubChannels {
			// Embedded route JSON is walked separately and must stay parseable.
			continue
		}
		if key == model.KeyHTTPHeader {
			// Header lines are separated by newlines and validated line by line
			// at playback, so only the field-size limit applies here.
			if len(value) > maxBackupStringLen {
				delete(ch, key)
			}
			continue
		}
		cleaned := value
		if backupChannelAllowsMultiline(key) {
			// A wrapped channel title legitimately contains line breaks and must
			// survive the backup round-trip; only other controls are stripped.
			cleaned = stripBackupMultilineControls(value)
		} else {
			cleaned = stripBackupControls(value)
		}
		if len(cleaned) > maxBackupStringLen {
			if !isEssentialBackupChannelValue(key) {
				delete(ch, key)
				continue
			}
			truncated, ok := truncateEssentialBackupValue(key, cleaned, allowLocal)
			if !ok {
				// No valid representation fits the backup limit; dropping the
				// field is the only way to keep the export restorable.
				delete(ch, key)
				continue
			}
			cleaned = truncated
		}
		if cleaned != value {
			ch[key] = cleaned
		}
	}
	sanitizeExportedChannelEgress(ch, allowLocal)
}

// sanitizeExportedChannelEgress drops optional egress fields that strict restore
// validation would reject. The stream itself is not touched: an invalid stream
// URL must still fail the export instead of silently pointing elsewhere.
func sanitizeExportedChannelEgress(ch model.Channel, allowLocal bool) {
	if raw := ch[model.KeyCatchupSource]; raw != "" {
		if err := validateBackupChannelCatchupSource(raw, allowLocal); err != nil {
			delete(ch, model.KeyCatchupSource)
		}
	}
	for _, key := range []string{model.KeyFusionVideo, model.KeyFusionAudio} {
		raw := ch[key]
		if raw == "" {
			continue
		}
		addr := strings.TrimSpace(raw)
		if !(m3u.IsSupportedStreamURL(addr) && !strings.ContainsRune(addr, '\\')) &&
			!(allowLocal && isBackupLocalMediaURL(addr)) {
			delete(ch, key)
		}
	}
	for _, key := range []string{model.KeyHTTPProxy, model.KeySOCKS5Proxy} {
		if err := validateBackupChannelProxy(key, ch[key]); err != nil {
			delete(ch, key)
		}
	}
	// Provider endpoints steer follow-up requests exactly like the proxy fields,
	// so a stored value these rules reject is dropped rather than exported.
	for _, key := range []string{model.KeyStalkerPortal, model.KeyStalkerEndpt, model.KeyXtreamServer} {
		if raw := ch[key]; raw != "" && !isOptionalBackupHTTPURL(raw) {
			delete(ch, key)
		}
	}
}

// sanitizeExportedGuideReference keeps an EPG reference only when the restore
// validator accepts it; a legacy or oversized value exports cleared.
func sanitizeExportedGuideReference(raw string) string {
	if raw == "" {
		return raw
	}
	if len(raw) > maxBackupStringLen || !isBackupGuideReference(raw) {
		return ""
	}
	return raw
}

// sanitizeExportedConfigRemoteURL drops a stored subscription address that the
// restore validator would refuse. A local config may keep a local media source;
// every other kind needs an optional http(s) URL, and empty is always legal.
func sanitizeExportedConfigRemoteURL(cfg *model.Config) {
	raw := cfg.RemoteURL
	if raw == "" {
		return
	}
	if len(raw) > maxBackupStringLen {
		cfg.RemoteURL = ""
		return
	}
	if isOptionalBackupHTTPURL(raw) {
		return
	}
	if isBackupLocalConfig(cfg.Type) && isBackupLocalMediaURL(strings.TrimSpace(raw)) {
		return
	}
	cfg.RemoteURL = ""
}

// truncateBackupStrings caps every entry of an exported string list at the
// per-string backup limit so the payload scanner accepts it.
func truncateBackupStrings(values []string) {
	for i, value := range values {
		if len(value) > maxBackupStringLen {
			values[i] = truncateBackupUTF8(value, maxBackupStringLen)
		}
	}
}

// sanitizeExportedConfigMetaData drops metadata entries the payload scanner
// would reject. Metadata entries are non-essential flags, so dropping is safe.
func sanitizeExportedConfigMetaData(meta map[string]string) {
	for key, value := range meta {
		if len(key) > maxBackupStringLen || len(value) > maxBackupStringLen || hasControlChars(key) {
			delete(meta, key)
		}
	}
}

// sanitizeExportedConfigMetadata normalizes the small config fields exported
// outside the channel stream, so a stored value can never make the export fail
// its own restore validation.
func sanitizeExportedConfigMetadata(cfg *model.Config) {
	cfg.ID = truncateBackupUTF8(cfg.ID, maxBackupStringLen)
	cfg.Title = truncateBackupUTF8(cfg.Title, maxBackupStringLen)
	cfg.Username = truncateBackupUTF8(cfg.Username, maxBackupStringLen)
	cfg.Password = truncateBackupUTF8(cfg.Password, maxBackupStringLen)
	cfg.Catchup = truncateBackupUTF8(cfg.Catchup, maxBackupStringLen)
	cfg.ExtraInfo = truncateBackupUTF8(cfg.ExtraInfo, maxBackupStringLen)
	cfg.SelectedCategory = truncateBackupUTF8(cfg.SelectedCategory, maxBackupStringLen)
	cfg.ExpDate = truncateBackupUTF8(cfg.ExpDate, maxBackupStringLen)
	cfg.ProxyID = truncateBackupUTF8(cfg.ProxyID, maxBackupStringLen)
	cfg.EPGURL = sanitizeExportedGuideReference(cfg.EPGURL)
	for name, value := range cfg.Headers {
		if checkBackupConfigHeader(name, value) != nil {
			delete(cfg.Headers, name)
		}
	}
	sanitizeExportedConfigMetaData(cfg.MetaData)
	truncateBackupStrings(cfg.MergeSourceIDs)
	truncateBackupStrings(cfg.CategoryList)
	truncateBackupStrings(cfg.BanCategoryList)
	for category := range cfg.CategoryMap {
		if len(category) > maxBackupStringLen {
			delete(cfg.CategoryMap, category)
		}
	}
}

// readBackupSettingValueTx reads one kv_settings value inside the caller's transaction.
// A missing row reports (\"\", false, nil).
func readBackupSettingValueTx(tx *sql.Tx, key string) (string, bool, error) {
	var val string
	err := tx.QueryRow(`SELECT v FROM kv_settings WHERE k = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// ImportBackup strictly validates raw JSON and applies the backup atomically inside a single SQLite
// transaction according to mode (BackupRestoreMerge or BackupRestoreReplace).
func (s *Store) ImportBackup(raw []byte, mode BackupRestoreMode) (summary BackupRestoreSummary, err error) {
	return s.ImportBackupSelected(raw, mode, AllBackupSections())
}

// ImportBackupSelected is ImportBackup restricted to sel. Sections outside sel
// keep the destination's existing rows: Replace only clears selected tables.
// When UserProxies is replaced while Configs/Favorites/RecentlyPlayed/Settings
// stay unselected, dangling proxy references in untouched tables and ui_state_v1
// are still scrubbed to preserve referential integrity. Internal bookkeeping
// keys (__internal_*) follow the tables they govern rather than user Settings.
func (s *Store) ImportBackupSelected(raw []byte, mode BackupRestoreMode, sel BackupSelection) (summary BackupRestoreSummary, err error) {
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
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("begin backup import tx: %w", err)
	}
	defer s.tightenSidecarPermissions()
	defer tx.Rollback()

	// Capture which playback_progress IDs the destination catalogue already owns BEFORE any
	// restore write mutates it. A pre-v2 merge may bring a legacy checkpoint whose stored ID is
	// the live ID of a *different* destination checkpoint; resolving the incoming ID pre-write
	// and consulting this snapshot keeps the destination row from being overwritten or deleted.
	var destinationProgressScan *progressOwnerScan
	if sel.PlaybackProgress && mode == BackupRestoreMerge && prep.checkpointIdentityVersion < checkpointIdentityVersion && len(prep.playbackProgress) > 0 {
		destinationProgressScan = newProgressOwnerScan()
		if err := scanProgressSnapshotsInTx(tx, destinationProgressScan.noteSnapshot); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("scan destination progress ownership: %w", err)
		}
	}

	// Snapshot existing config revisions BEFORE mutating configs so every restored config
	// receives a rev strictly greater than both its pre-restore rev and any pre-restore max rev.
	// This guarantees any pre-restore in-flight SavePreparedConfigCAS fails with ErrConfigConflict.
	existingRevByID := make(map[string]int64)
	if sel.Configs {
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
	}
	// Read the persistent monotonic sequence before any writes or scrubs run.
	// It already accounts for MAX(configs.rev), so every restored or scrubbed config receives
	// a revision strictly above any revision ever issued for the same ID.
	revSeq, err := configRevSeqValueTx(tx)
	if err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("read config rev sequence: %w", err)
	}
	initialRevSeq := revSeq
	// Read the persisted settings revision before any settings writes, so a restore that
	// modifies kv_settings always advances it (never resets it backwards).
	uiRev, err := readUIStateRevision(tx)
	if err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("read settings revision: %w", err)
	}
	if uiRev == ^uint64(0) {
		return BackupRestoreSummary{}, errors.New("settings revision exhausted")
	}

	if _, err := migrateSearchHistory(tx); err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("preserve local search history: %w", err)
	}

	// Capture the device-local WebDAV value in the restore transaction.
	deviceLocalWebDAV, hasDeviceLocalWebDAV, err := readBackupSettingValueTx(tx, WebDAVLocalSettingKey)
	if err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("read local WebDAV settings: %w", err)
	}

	if mode == BackupRestoreReplace {
		tables := make([]string, 0, 7)
		if sel.Configs {
			tables = append(tables, "configs")
		}
		if sel.Favorites {
			tables = append(tables, "favorites")
		}
		if sel.UserProxies {
			tables = append(tables, "user_proxies")
		}
		if sel.FusionCalibrations {
			tables = append(tables, "fusion_calibration")
		}
		if sel.RecentlyPlayed {
			tables = append(tables, "recently_play")
		}
		if sel.PlaybackProgress {
			tables = append(tables, "playback_progress")
		}
		if sel.BrowserBookmarks {
			tables = append(tables, "browser_bookmarks")
		}
		for _, table := range tables {
			if _, err := tx.Exec(`DELETE FROM ` + table); err != nil {
				return BackupRestoreSummary{}, fmt.Errorf("clear %s: %w", table, err)
			}
		}
		if sel.Settings {
			if err := clearPortableSettings(tx); err != nil {
				return BackupRestoreSummary{}, fmt.Errorf("clear kv_settings: %w", err)
			}
		}
		if sel.PlaybackProgress {
			if _, err := tx.Exec(`DELETE FROM kv_settings WHERE k = ?`, blockedLegacyProgressOwnersKey); err != nil {
				return BackupRestoreSummary{}, fmt.Errorf("clear blocked legacy progress owners: %w", err)
			}
		}
	}

	if sel.UserProxies {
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
	}

	// Resolve proxy references after user_proxies upserts so Merge and partial restores
	// recognize existing destination proxies and scrub only truly missing IDs.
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
	if sel.Configs && mode == BackupRestoreMerge {
		var existingSelectedID string
		err := tx.QueryRow(`SELECT id FROM configs WHERE archive = 0 AND selected != 0 ORDER BY seq ASC, created_at ASC LIMIT 1`).Scan(&existingSelectedID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return BackupRestoreSummary{}, fmt.Errorf("check selected config: %w", err)
		}
		hasExistingSelected = existingSelectedID != ""
	}

	if sel.Configs {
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
	}

	legacyFavorites := false
	if sel.Favorites && len(prep.favorites) > 0 {
		upsertFavStmt, err := tx.Prepare(
			`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET
				channel_json=excluded.channel_json,
				seq=excluded.seq,
				created_at=excluded.created_at`,
		)
		if err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("prepare favorite upsert: %w", err)
		}
		defer upsertFavStmt.Close()

		if mode == BackupRestoreMerge {
			// Reserve every incoming favorite address before any relocation: moving an existing legacy
			// occupant onto a key a later row of this same merge writes would destroy one record.
			// Reuse prepared statements and each incoming favorite's pre-canonicalized snapshot.
			stmts, err := prepareFavoriteMergeStmtsTx(tx)
			if err != nil {
				return BackupRestoreSummary{}, fmt.Errorf("prepare favorite merge: %w", err)
			}
			defer stmts.close()

			snapshots := make([]reservedFavoriteSnapshot, len(prep.favorites))
			reservedFavoriteKeys := make(map[string]struct{}, len(prep.favorites))
			incomingFavoritesAt := make(map[string]reservedFavoriteSnapshot, len(prep.favorites))
			for i, fav := range prep.favorites {
				snap := fav.reservedSnapshot()
				snapshots[i] = snap
				reservedFavoriteKeys[fav.key] = struct{}{}
				incomingFavoritesAt[fav.key] = snap
			}
			for i, fav := range prep.favorites {
				snap := snapshots[i]
				legacyFavorites = legacyFavorites || fav.key != fav.canonicalKey
				delete(reservedFavoriteKeys, fav.key)
				delete(incomingFavoritesAt, fav.key)
				relocated, err := preserveFavoriteLegacyOccupantTx(tx, stmts, &fav, snap, reservedFavoriteKeys, incomingFavoritesAt)
				reservedFavoriteKeys[fav.key] = struct{}{}
				incomingFavoritesAt[fav.key] = snap
				if err != nil {
					return BackupRestoreSummary{}, fmt.Errorf("import favorite: %w", err)
				}
				legacyFavorites = legacyFavorites || relocated
				if _, err := upsertFavStmt.Exec(fav.key, fav.chJSON, fav.seq, fav.createdAt); err != nil {
					return BackupRestoreSummary{}, fmt.Errorf("import favorite: %w", err)
				}
			}
		} else {
			for _, fav := range prep.favorites {
				legacyFavorites = legacyFavorites || fav.key != fav.canonicalKey
				if _, err := upsertFavStmt.Exec(fav.key, fav.chJSON, fav.seq, fav.createdAt); err != nil {
					return BackupRestoreSummary{}, fmt.Errorf("import favorite: %w", err)
				}
			}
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
	var nextUIVer uint64
	if sel.Settings {
		for _, k := range prep.settingKeys {
			if _, err := tx.Exec(
				`INSERT INTO kv_settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
				k, prep.settings[k],
			); err != nil {
				return BackupRestoreSummary{}, fmt.Errorf("import setting %s: %w", k, err)
			}
		}
	}
	// Keep the device-local WebDAV value captured before applying the backup.
	if hasDeviceLocalWebDAV {
		if _, err := tx.Exec(
			`INSERT INTO kv_settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
			WebDAVLocalSettingKey, deviceLocalWebDAV,
		); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("preserve local WebDAV settings: %w", err)
		}
	}
	// The post-restore ui_state_v1 may name a proxy absent from user_proxies (either restored
	// settings brought an unknown proxy ID, or Replace on UserProxies deleted the destination's
	// selected proxy while Settings stayed unselected), or carry a cached address for a named
	// proxy. Apply the normal UI-state write policy inside the same transaction.
	uiProxyCleared := false
	if sel.Settings || (mode == BackupRestoreReplace && sel.UserProxies) {
		uiProxyCleared, err = scrubRestoredProxySelectionTx(tx)
		if err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("scrub restored proxy selection: %w", err)
		}
	}
	uiRevUpdated := sel.Settings || uiProxyCleared
	if uiRevUpdated {
		nextUIVer = uiRev + 1
		if err := writeUIStateRevision(tx, nextUIVer); err != nil {
			return BackupRestoreSummary{}, err
		}
	}

	if sel.FusionCalibrations {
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
	}

	if sel.RecentlyPlayed {
		if err := validateRecentlyPlayedLocalConfigsTx(tx, prep.recentlyPlayed); err != nil {
			return BackupRestoreSummary{}, err
		}
		stmt := `INSERT INTO recently_play (key, config_id, channel_json, seq, played_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET
				config_id=excluded.config_id,
				channel_json=excluded.channel_json,
				seq=excluded.seq,
				played_at=excluded.played_at`
		if mode == BackupRestoreMerge {
			stmt += `
			 WHERE excluded.played_at > recently_play.played_at
			    OR (excluded.played_at = recently_play.played_at AND excluded.seq >= recently_play.seq)`
		}
		for _, rec := range prep.recentlyPlayed {
			if _, err := tx.Exec(
				stmt,
				rec.key, rec.configID, rec.chJSON, rec.seq, rec.playedAt,
			); err != nil {
				return BackupRestoreSummary{}, fmt.Errorf("import recently played: %w", err)
			}
		}
	}

	// Scrub existing target rows whenever Merge touched proxy-bearing tables OR Replace
	// modified UserProxies while any of Configs/Favorites/RecentlyPlayed stayed unselected.
	if (mode == BackupRestoreMerge && (sel.Configs || sel.Favorites || sel.RecentlyPlayed || sel.UserProxies)) ||
		(mode == BackupRestoreReplace && sel.UserProxies && (!sel.Configs || !sel.Favorites || !sel.RecentlyPlayed)) {
		if err := scrubExistingBackupProxyReferences(tx, keepProxyID, &revSeq); err != nil {
			return BackupRestoreSummary{}, fmt.Errorf("scrub existing proxy references: %w", err)
		}
	}
	// Maintain the monotonic __internal_config_rev_seq invariant whenever configs were
	// restored or scrubbed, independently of whether user-facing Settings was selected.
	if sel.Configs || revSeq != initialRevSeq {
		if err := bumpConfigRevSeqTx(tx, revSeq); err != nil {
			return BackupRestoreSummary{}, err
		}
	}

	if sel.PlaybackProgress {
		// A pre-v2 backup may carry checkpoints written under the old header identity. Its own
		// snapshots name each legacy checkpoint's current owner, so resolve the incoming IDs BEFORE
		// writing any row: the destination may already store a different canonical checkpoint at
		// the legacy address, and comparing timestamps there would overwrite or delete it.
		var migrateProgressIDs map[string]struct{}
		mergeProgressResolution := mode == BackupRestoreMerge && prep.checkpointIdentityVersion < checkpointIdentityVersion && len(prep.playbackProgress) > 0
		var incomingProgress incomingProgressResolution
		var blockedLegacyOwners map[string]string
		var destinationProgressRows map[string]progressRowValue
		if mode == BackupRestoreMerge && len(prep.playbackProgress) > 0 {
			// Both progress paths need the destination's retained legacy rows: a pre-v2 merge plans
			// their relocation, and a current merge must not let a canonical checkpoint turn one of
			// them into a stale legacy address.
			blockedLegacyOwners, err = loadBlockedLegacyProgressOwnersTx(tx)
			if err != nil {
				return BackupRestoreSummary{}, err
			}
		}
		if prep.checkpointIdentityVersion < checkpointIdentityVersion && len(prep.playbackProgress) > 0 {
			migrateProgressIDs = make(map[string]struct{}, len(prep.playbackProgress))
			for _, prog := range prep.playbackProgress {
				migrateProgressIDs[prog.ID] = struct{}{}
			}
			preexisting, err := playbackProgressIDsTx(tx)
			if err != nil {
				return BackupRestoreSummary{}, fmt.Errorf("read existing playback progress: %w", err)
			}
			for id := range preexisting {
				delete(migrateProgressIDs, id)
			}
			if mergeProgressResolution {
				incomingProgress = prep.incomingProgress
				involved := expandInvolvedProgressIDs(prep.playbackProgress,
					func(id string) (string, bool) {
						t, ok := incomingProgress.moves[id]
						return t, ok && t != "" && t != id
					},
					func(id string) (string, bool) {
						return progressLegacyTarget(destinationProgressScan, blockedLegacyOwners, id)
					},
				)
				destinationProgressRows, err = readPlaybackProgressRowsTx(tx, involved)
				if err != nil {
					return BackupRestoreSummary{}, fmt.Errorf("read destination playback progress: %w", err)
				}
			}
		}
		// A merge only accepts the retained ownership carried by the backup for a checkpoint that
		// won its own slot. An incoming retained row older than the destination's canonical
		// checkpoint leaves that newer row in place, and applying the backup's ownership would
		// relabel the winner as a legacy address of another route. Redirected rows are excluded too:
		// they already merged at their canonical target, which retires their legacy ownership.
		var wonProgress map[string]struct{}
		if mode == BackupRestoreMerge {
			wonProgress = make(map[string]struct{}, len(prep.playbackProgress))
		}
		if mergeProgressResolution {
			// Decide every incoming checkpoint's final address, and which destination rows must be
			// relocated/vacated, against the pre-restore snapshot before writing anything. Deletions
			// run first, then destination-owned legacy relocations merge into their canonical IDs,
			// then incoming rows upsert by timestamp so a displaced destination row is never lost.
			plan := planProgressRestoreMerge(
				prep.playbackProgress, incomingProgress, destinationProgressScan, blockedLegacyOwners, destinationProgressRows,
			)
			if err := applyProgressRelocationBatchTx(tx, plan.deletes, plan.relocations); err != nil {
				return BackupRestoreSummary{}, err
			}
			for _, row := range plan.rows {
				if row.skip {
					continue
				}
				affected, err := upsertPlaybackProgressRowTx(tx, row.target, row.prog, false)
				if err != nil {
					return BackupRestoreSummary{}, err
				}
				if affected > 0 && row.target == row.prog.ID {
					wonProgress[row.prog.ID] = struct{}{}
				}
			}
			if len(blockedLegacyOwners) > 0 || len(plan.retainLegacyOwners) > 0 {
				nextOwners := make(map[string]string, len(blockedLegacyOwners)+len(plan.retainLegacyOwners))
				for id, owner := range blockedLegacyOwners {
					nextOwners[id] = owner
				}
				for _, id := range plan.deletes {
					delete(nextOwners, id)
				}
				for id, owner := range plan.retainLegacyOwners {
					nextOwners[id] = owner
				}
				if err := savePrunedAcyclicBlockedLegacyProgressOwnersTx(tx, nextOwners); err != nil {
					return BackupRestoreSummary{}, err
				}
			}
		} else {
			ownersChanged := false
			redirects := make(map[string]string)
			if mode == BackupRestoreMerge && len(prep.playbackProgress) > 0 &&
				(len(blockedLegacyOwners) > 0 || len(prep.blockedLegacyProgressOwners) > 0) {
				plan, err := planCurrentProgressMerge(tx, prep.playbackProgress, blockedLegacyOwners, prep.blockedLegacyProgressOwners)
				if err != nil {
					return BackupRestoreSummary{}, err
				}
				if err := applyProgressRelocationBatchTx(tx, plan.deletes, plan.relocations); err != nil {
					return BackupRestoreSummary{}, err
				}
				redirects = plan.redirects
				ownersChanged = plan.ownersChanged
			}
			for _, prog := range prep.playbackProgress {
				targetID := prog.ID
				if target, redirected := redirects[prog.ID]; redirected {
					targetID = target
				}
				affected, err := upsertPlaybackProgressRowTx(tx, targetID, prog, mode == BackupRestoreReplace)
				if err != nil {
					return BackupRestoreSummary{}, err
				}
				if mode != BackupRestoreMerge || affected == 0 {
					continue
				}
				if _, redirected := redirects[prog.ID]; redirected {
					continue
				}
				wonProgress[prog.ID] = struct{}{}
				if _, retained := blockedLegacyOwners[prog.ID]; retained {
					delete(blockedLegacyOwners, prog.ID)
					ownersChanged = true
				}
			}
			if ownersChanged {
				if err := saveBlockedLegacyProgressOwnersTx(tx, blockedLegacyOwners); err != nil {
					return BackupRestoreSummary{}, err
				}
			}
		}
		// A pre-v2 merge already wrote every resolved checkpoint at its current ID, so there is
		// nothing left for the post-write re-key. A replace restore still runs it: the restored
		// catalogue is the destination catalogue now, and its snapshots name the current owner of
		// every imported row. Checkpoints from a current (v2) export are left exactly as exported.
		if !mergeProgressResolution && len(migrateProgressIDs) > 0 {
			opts := progressMigrationOptions{
				eligible: migrateProgressIDs,
				// The inserted history has already been deduplicated; the dropped snapshots still
				// nominate owners.
				extraSnapshots: prep.historySnapshots,
				// A restored local checkpoint may block a legacy move. Keep the known ownership so
				// a later retry of this backup relocates the surviving row instead of duplicating it.
				recordBlockedOwners: true,
			}
			if err := migratePlaybackProgressHeaderKeysFor(tx, opts); err != nil {
				return BackupRestoreSummary{}, fmt.Errorf("migrate restored playback progress: %w", err)
			}
		}
		// Merge the retained legacy ownership carried by the backup once every progress row has
		// reached its final address. The destination's own records (including the ownership a v1
		// Replace migration derived from the restored rows) stay on conflict, and incoming records
		// are accepted only for checkpoints that won their slot. Both sides are pruned to rows that
		// really are network checkpoints in the restored table.
		if err := applyRestoredBlockedLegacyProgressOwnersTx(tx, prep.blockedLegacyProgressOwners, wonProgress); err != nil {
			return BackupRestoreSummary{}, err
		}
		// Record completion independently of the favorite schema version below: a restore that
		// leaves legacy favorite keys must not make the next Open re-key these checkpoints again.
		if err := recordCheckpointIdentityMigrationTx(tx); err != nil {
			return BackupRestoreSummary{}, err
		}
	}
	if (sel.Favorites || sel.RecentlyPlayed || sel.PlaybackProgress) && !legacyFavorites {
		if err := recordHeaderKeyMigrationTx(tx); err != nil {
			return BackupRestoreSummary{}, err
		}
	}

	if sel.BrowserBookmarks {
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
	}

	if err := tx.Commit(); err != nil {
		return BackupRestoreSummary{}, fmt.Errorf("commit backup import: %w", err)
	}
	if uiRevUpdated {
		s.recordSettingsVersion(nextUIVer)
	}
	// writeConfigRow persists every archived config as selected=0 and must not mutate the
	// prepared snapshot before the transaction commits. Mirror that committed invariant onto
	// the prepared configs now that the restore is durable.
	if sel.Configs {
		for _, p := range prep.configs {
			if p.Config.Archive {
				p.Config.Selected = false
			}
		}
	}
	summary = BackupRestoreSummary{}
	if sel.Configs {
		summary.Configs = len(prep.configs)
	}
	if sel.Favorites {
		summary.Favorites = len(prep.favorites)
	}
	if sel.UserProxies {
		summary.UserProxies = len(prep.proxies)
	}
	if sel.Settings {
		summary.Settings = len(prep.settingKeys)
	}
	if sel.FusionCalibrations {
		summary.FusionCalibrations = len(prep.calibrations)
	}
	if sel.RecentlyPlayed {
		summary.RecentlyPlayed = len(prep.recentlyPlayed)
	}
	if sel.PlaybackProgress {
		summary.PlaybackProgress = len(prep.playbackProgress)
	}
	if sel.BrowserBookmarks {
		summary.BrowserBookmarks = len(prep.bookmarks)
	}
	return summary, nil
}

// incomingProgressResolution carries the pre-v2 backup's unambiguous legacy->current moves
// along with any legacy IDs whose owner cannot be unambiguously established (two distinct
// routes share the legacy ID, or a headered route collides with an unchanged route at it).
type incomingProgressResolution struct {
	moves     map[string]string
	ambiguous map[string]struct{}
}

// buildIncomingProgressResolution turns an incremental legacy progress ownership scan into
// unambiguous legacy->current moves and ambiguous legacy IDs for pre-v2 merge planning.
func buildIncomingProgressResolution(nomination *progressOwnerScan) incomingProgressResolution {
	if nomination == nil {
		return incomingProgressResolution{}
	}
	res := incomingProgressResolution{
		moves:     make(map[string]string, len(nomination.owners)),
		ambiguous: make(map[string]struct{}),
	}
	for legacyID, currentID := range nomination.owners {
		if _, ambiguous := nomination.ambiguous[legacyID]; ambiguous {
			res.ambiguous[legacyID] = struct{}{}
			continue
		}
		if _, live := nomination.liveUnchanged[legacyID]; live {
			res.ambiguous[legacyID] = struct{}{}
			continue
		}
		res.moves[legacyID] = currentID
	}
	return res
}

// progressRestoreRow is one incoming checkpoint's final placement in a pre-v2 merge.
type progressRestoreRow struct {
	prog   model.PlaybackProgress
	target string
	skip   bool
}

// progressRelocation moves a destination-owned legacy row out of a write target to its
// canonical address so a competing incoming write never overwrites or drops it.
type progressRelocation struct {
	source string
	target string
	row    progressRowValue
}

// progressRestorePlan is the whole batch decision for a pre-v2 merge: the final address of every
// incoming checkpoint plus any destination legacy rows that must be vacated and relocated to
// their canonical addresses first. Planning the batch as one unit lets blocked moves propagate
// across chains, and lets the caller apply every deletion and relocation before the first
// incoming upsert.
type progressRestorePlan struct {
	rows               []progressRestoreRow
	deletes            []string
	relocations        []progressRelocation
	retainLegacyOwners map[string]string
}

// planProgressRestoreMerge decides where every incoming pre-v2 checkpoint is written, using the
// pre-restore destination snapshot and the destination catalogue's ownership evidence.
//
// A network checkpoint's header-derived ID is resolved to its canonical address before anything
// is written, so the timestamp merge always happens at that canonical address. The destination
// row stored at the legacy address is a separate record and is preserved by default: it can be
// the live checkpoint of a headerless route whose only remaining trace is the row itself.
//
// Moves are planned to closure. A move is blocked when the canonical address holds a local
// checkpoint, when another incoming checkpoint must keep that address (its own move was
// blocked, so it falls back to its legacy ID), or when a destination-owned legacy row occupying
// the target cannot relocate to its canonical address.
//
// Whenever a non-skipped competing incoming checkpoint writes to a destination-owned legacy
// address, that destination row is relocated into its canonical address (merging by timestamp
// there even when the backup carries an older checkpoint or none for that owner) and its legacy
// slot is vacated first. Rows retained after a blocked relocation record their known legacy
// owner in retainLegacyOwners so retrying the same merge still recognizes them even after the
// incoming route has been added to the destination catalogue.
func planProgressRestoreMerge(
	progress []model.PlaybackProgress,
	incoming incomingProgressResolution,
	destination *progressOwnerScan,
	persistedOwners map[string]string,
	rows map[string]progressRowValue,
) progressRestorePlan {
	plan := progressRestorePlan{rows: make([]progressRestoreRow, len(progress))}
	moving := make([]bool, len(progress))
	for i, prog := range progress {
		row := progressRestoreRow{prog: prog, target: prog.ID}
		// Only incoming network checkpoints carry a header-derived identity. A local checkpoint
		// whose ID happens to be nominated by a network snapshot must never be re-keyed.
		if prog.Kind == "network" {
			if target, ok := incoming.moves[prog.ID]; ok && target != prog.ID {
				row.target = target
				moving[i] = true
			}
		}
		plan.rows[i] = row
	}

	// Identify pre-restore destination network rows unambiguously owned as legacy addresses.
	destLegacyTarget := make(map[string]string)
	for id, occ := range rows {
		if occ.kind != "network" {
			continue
		}
		if target, ok := progressLegacyTarget(destination, persistedOwners, id); ok {
			destLegacyTarget[id] = target
		}
	}

	recordRetainedLegacyOwner := func(legacyID string) {
		destTarget, ok := destLegacyTarget[legacyID]
		if !ok {
			return
		}
		if plan.retainLegacyOwners == nil {
			plan.retainLegacyOwners = make(map[string]string)
		}
		plan.retainLegacyOwners[legacyID] = destTarget
	}

	// recordBlockedChain retains every destination legacy row left in place because a move into
	// the head of its relocation chain is blocked. The whole chain stays, so each link's known
	// owner stays valid for a later retry. Rows that do move are removed again by the displaced
	// pass below.
	recordBlockedChain := func(legacyID string) {
		seen := make(map[string]struct{}, 4)
		for {
			if _, cycle := seen[legacyID]; cycle {
				return
			}
			destTarget, ok := destLegacyTarget[legacyID]
			if !ok {
				return
			}
			seen[legacyID] = struct{}{}
			recordRetainedLegacyOwner(legacyID)
			legacyID = destTarget
		}
	}

	// localIncomingOccupies reports whether a non-moving incoming local checkpoint can really
	// land at its own address. A local row that loses its timestamp upsert to the destination
	// network row staying there never occupies the address and must not block a network move
	// into it. The address is occupied when no row remains there, when the occupant is not a
	// network checkpoint, or when the occupant is a destination-owned legacy row that this row
	// itself displaces towards its canonical address.
	localIncomingOccupies := func(id string, updatedAt int64) bool {
		occupant, occupied := rows[id]
		if !occupied {
			return true
		}
		if _, isDestLegacy := destLegacyTarget[id]; isDestLegacy {
			return true
		}
		if occupant.kind != "network" {
			return true
		}
		return updatedAt > occupant.updatedAt
	}

	// buildBlockedRelocTargets collects addresses where a non-moving incoming row will write
	// under an identity that is NOT that address's own canonical owner (a local row, an
	// ambiguous pre-v2 row onto an empty slot, or a blocked move to another canonical ID).
	// A destination legacy row cannot relocate onto such an address without colliding.
	buildBlockedRelocTargets := func() map[string]struct{} {
		blocked := make(map[string]struct{})
		for i := range plan.rows {
			if moving[i] {
				continue
			}
			row := plan.rows[i]
			id := row.prog.ID
			_, isAmbiguous := incoming.ambiguous[id]
			occ, occupied := rows[id]
			if occupied {
				switch {
				case occ.kind != "network" && row.prog.Kind == "network":
					continue
				case row.prog.Kind == "network" && isAmbiguous:
					continue
				case row.target != id && !progressLegacyOwnership(destination, persistedOwners, id, row.target):
					continue
				}
			}
			if row.prog.Kind != "network" {
				if localIncomingOccupies(id, row.prog.UpdatedAt.Unix()) {
					blocked[id] = struct{}{}
				}
				continue
			}
			if isAmbiguous || row.target != id {
				blocked[id] = struct{}{}
			}
		}
		return blocked
	}

	destRelocationBlocked := func(legacyID string, blockedTarget map[string]struct{}) bool {
		visiting := make(map[string]struct{}, 4)
		var blocked func(string) bool
		blocked = func(id string) bool {
			destTarget, ok := destLegacyTarget[id]
			if !ok {
				return false
			}
			if _, cycle := visiting[id]; cycle {
				// A relocation cycle cannot be applied as one batch without conflating rows.
				return true
			}
			visiting[id] = struct{}{}
			defer delete(visiting, id)
			if occupant, occupied := rows[destTarget]; occupied && occupant.kind != "network" {
				return true
			}
			if _, blockedByStaying := blockedTarget[destTarget]; blockedByStaying {
				return true
			}
			// The canonical address may itself hold a destination legacy row that has to move
			// first; the batch only vacates this row if that whole upstream chain can move.
			return blocked(destTarget)
		}
		return blocked(legacyID)
	}

	// Propagate blocked moves to closure. staying names every address an incoming checkpoint
	// keeps because it is not moving; a move into that address would merge two distinct
	// checkpoints, so it is blocked too. A move targeting a destination-owned legacy row whose
	// own relocation is blocked is also blocked so the destination row stays intact.
	for changed := true; changed; {
		changed = false
		staying := make(map[string]struct{}, len(progress))
		for i := range plan.rows {
			if moving[i] {
				continue
			}
			row := plan.rows[i]
			// A network row always keeps its address. A local row keeps it only when its own
			// upsert can occupy it; an older local row loses to the destination network row
			// that stays and vacates nothing.
			if row.prog.Kind == "network" || localIncomingOccupies(row.prog.ID, row.prog.UpdatedAt.Unix()) {
				staying[row.prog.ID] = struct{}{}
			}
		}
		blockedRelocTarget := buildBlockedRelocTargets()
		for i := range plan.rows {
			if !moving[i] {
				continue
			}
			target := plan.rows[i].target
			if occupant, occupied := rows[target]; occupied && occupant.kind != "network" {
				moving[i] = false
				changed = true
				continue
			}
			if _, kept := staying[target]; kept {
				moving[i] = false
				changed = true
				continue
			}
			if destRelocationBlocked(target, blockedRelocTarget) {
				recordBlockedChain(target)
				moving[i] = false
				changed = true
			}
		}
	}

	blockedRelocTarget := buildBlockedRelocTargets()
	for i := range plan.rows {
		row := &plan.rows[i]
		if moving[i] {
			continue
		}
		// A blocked (or naturally unmoved) checkpoint stays at its own address. Never overwrite
		// a local destination checkpoint, never let an ambiguous pre-v2 checkpoint overwrite an
		// existing destination row whose owner cannot be established, never displace a
		// destination-owned legacy row whose relocation is blocked, and only merge into a
		// destination network row at a blocked legacy address when the destination catalogue
		// identifies that row as this checkpoint's own legacy row.
		if occupant, occupied := rows[row.prog.ID]; occupied {
			_, ambiguousOwner := incoming.ambiguous[row.prog.ID]
			destTarget, isDestLegacy := destLegacyTarget[row.prog.ID]
			switch {
			case occupant.kind != "network":
				if row.prog.Kind == "network" {
					row.skip = true
				}
			case row.prog.Kind == "network" && ambiguousOwner:
				row.skip = true
			case row.target != row.prog.ID && !progressLegacyOwnership(destination, persistedOwners, row.prog.ID, row.target):
				row.skip = true
			case isDestLegacy && row.target != destTarget && destRelocationBlocked(row.prog.ID, blockedRelocTarget):
				recordBlockedChain(row.prog.ID)
				row.skip = true
			}
		}
		// A blocked network move written as a fallback at its own legacy ID becomes a
		// destination-owned legacy row itself, even when the destination held no row there
		// before. Record its canonical owner so a later retry relocates the fallback instead of
		// leaving a duplicate behind.
		if !row.skip && row.prog.Kind == "network" {
			if moveTarget, ok := incoming.moves[row.prog.ID]; ok && moveTarget != row.prog.ID {
				if plan.retainLegacyOwners == nil {
					plan.retainLegacyOwners = make(map[string]string)
				}
				plan.retainLegacyOwners[row.prog.ID] = moveTarget
			}
		}
		row.target = row.prog.ID
	}

	// Any destination-owned legacy row sitting on an address that a non-skipped competing
	// incoming checkpoint will write is relocated into its canonical address and vacated first.
	// Likewise, if a previously blocked legacy row (recorded in persistedOwners) can now move
	// to its canonical target, relocate and vacate its old legacy slot too. Chains are vacated
	// as one batch: a legacy row pushed onto an address that holds another legacy row first
	// vacates that occupant towards its own canonical address, so two distinct checkpoints never
	// merge at one address.
	displaced := make(map[string]struct{})
	displaceChain := func(legacyID string) {
		for {
			destTarget, ok := destLegacyTarget[legacyID]
			if !ok {
				return
			}
			if _, seen := displaced[legacyID]; seen {
				return
			}
			displaced[legacyID] = struct{}{}
			legacyID = destTarget
		}
	}
	for i := range plan.rows {
		row := plan.rows[i]
		if row.skip {
			continue
		}
		if moving[i] && persistedOwners[row.prog.ID] == row.target {
			if _, isDestLegacy := destLegacyTarget[row.prog.ID]; isDestLegacy {
				displaceChain(row.prog.ID)
			}
		}
		destTarget, isDestLegacy := destLegacyTarget[row.target]
		if !isDestLegacy {
			continue
		}
		// A non-moving incoming row whose own blocked move shares the same canonical owner
		// merges in place at the legacy address rather than displacing the destination row.
		if !moving[i] && row.prog.Kind == "network" && incoming.moves[row.prog.ID] == destTarget {
			recordRetainedLegacyOwner(row.target)
			continue
		}
		displaceChain(row.target)
	}
	for id := range displaced {
		delete(plan.retainLegacyOwners, id)
	}
	plan.deletes, plan.relocations = buildProgressRelocationBatch(displaced, destLegacyTarget, rows)
	return plan
}

// expandInvolvedProgressIDs returns the transitive closure of checkpoint IDs starting from
// progress and following every edge function in follow, using the seen-set as a cycle guard.
func expandInvolvedProgressIDs(progress []model.PlaybackProgress, follow ...func(string) (string, bool)) map[string]struct{} {
	involved := make(map[string]struct{}, len(progress)*2)
	for _, prog := range progress {
		involved[prog.ID] = struct{}{}
	}
	for changed := true; changed; {
		changed = false
		for id := range involved {
			for _, fn := range follow {
				target, ok := fn(id)
				if !ok || target == "" || target == id {
					continue
				}
				if _, seen := involved[target]; !seen {
					involved[target] = struct{}{}
					changed = true
				}
			}
		}
	}
	return involved
}

// buildProgressRelocationBatch converts a set of displaced legacy progress IDs into sorted
// delete and relocation lists so pre-v2 and current-generation merges execute deterministically.
func buildProgressRelocationBatch(
	displaced map[string]struct{},
	targets map[string]string,
	rows map[string]progressRowValue,
) ([]string, []progressRelocation) {
	if len(displaced) == 0 {
		return nil, nil
	}
	deletes := make([]string, 0, len(displaced))
	relocations := make([]progressRelocation, 0, len(displaced))
	for id := range displaced {
		deletes = append(deletes, id)
		relocations = append(relocations, progressRelocation{
			source: id,
			target: targets[id],
			row:    rows[id],
		})
	}
	slices.Sort(deletes)
	slices.SortFunc(relocations, func(a, b progressRelocation) int {
		return cmp.Or(cmp.Compare(a.target, b.target), cmp.Compare(a.source, b.source))
	})
	return deletes, relocations
}

func applyProgressRelocationBatchTx(tx *sql.Tx, deletes []string, relocations []progressRelocation) error {
	for _, id := range deletes {
		if _, err := tx.Exec(`DELETE FROM playback_progress WHERE id = ?`, id); err != nil {
			return fmt.Errorf("drop superseded legacy playback progress: %w", err)
		}
	}
	for _, reloc := range relocations {
		if _, err := tx.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET
				kind=excluded.kind,
				position_sec=excluded.position_sec,
				duration_sec=excluded.duration_sec,
				updated_at=excluded.updated_at
			 WHERE excluded.updated_at > playback_progress.updated_at`,
			reloc.target, reloc.row.kind, reloc.row.position, reloc.row.duration, reloc.row.updatedAt,
		); err != nil {
			return fmt.Errorf("relocate destination legacy playback progress: %w", err)
		}
	}
	return nil
}

func upsertPlaybackProgressRowTx(tx *sql.Tx, targetID string, prog model.PlaybackProgress, forceOverwrite bool) (int64, error) {
	result, err := tx.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
			kind=excluded.kind,
			position_sec=excluded.position_sec,
			duration_sec=excluded.duration_sec,
			updated_at=excluded.updated_at
		 WHERE excluded.updated_at > playback_progress.updated_at OR ?`,
		targetID, prog.Kind, prog.PositionSec, prog.DurationSec, prog.UpdatedAt.Unix(), forceOverwrite,
	)
	if err != nil {
		return 0, fmt.Errorf("import playback progress: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("import playback progress: %w", err)
	}
	return affected, nil
}

// progressLegacyTarget returns the canonical current ID when either a persisted blocked-relocation
// record or the destination catalogue unambiguously establishes that legacyID is the pre-upgrade
// address of that route. Row-level persisted records are consulted before catalogue current-ID
// claims so retrying a blocked merge keeps recognizing the retained legacy row.
func progressLegacyTarget(destination *progressOwnerScan, persistedOwners map[string]string, legacyID string) (string, bool) {
	if owner, ok := persistedOwners[legacyID]; ok && owner != "" && owner != legacyID {
		return owner, true
	}
	if destination == nil {
		return "", false
	}
	if _, claimedCurrent := destination.claimedCurrent[legacyID]; claimedCurrent {
		return "", false
	}
	if _, live := destination.liveUnchanged[legacyID]; live {
		return "", false
	}
	if _, ambiguous := destination.ambiguous[legacyID]; ambiguous {
		return "", false
	}
	owner, ok := destination.owners[legacyID]
	if !ok || owner == "" || owner == legacyID {
		return "", false
	}
	return owner, true
}

// progressLegacyOwnership reports whether the destination catalogue (or persisted blocked-relocation
// record) establishes that legacyID is the pre-upgrade address of the checkpoint the incoming row
// resolves to currentID.
func progressLegacyOwnership(destination *progressOwnerScan, persistedOwners map[string]string, legacyID, currentID string) bool {
	owner, ok := progressLegacyTarget(destination, persistedOwners, legacyID)
	return ok && owner == currentID
}

// validProgressIdentity reports whether s can be a stored playback_progress ID. IDs are stored
// and compared verbatim: request-header identities embed NUL and newline separators, and an
// empty header value leaves a significant trailing space, so control characters are legal here.
// The same policy as playbackProgress applies: non-blank and bounded.
func validProgressIdentity(s string) bool {
	return strings.TrimSpace(s) != "" && len(s) <= maxBackupStringLen
}

// sanitizeBlockedLegacyProgressOwners keeps only ownership entries that describe a network
// checkpoint present in progress. Export uses it so corrupted local bookkeeping can never
// produce a backup this build's own importer rejects.
func sanitizeBlockedLegacyProgressOwners(owners map[string]string, progress []model.PlaybackProgress) map[string]string {
	if len(owners) == 0 {
		return nil
	}
	network := make(map[string]struct{}, len(progress))
	for _, prog := range progress {
		if prog.Kind == "network" {
			network[prog.ID] = struct{}{}
		}
	}
	out := make(map[string]string, len(owners))
	for id, owner := range owners {
		if !validProgressIdentity(id) || !validProgressIdentity(owner) || id == owner {
			continue
		}
		if _, ok := network[id]; !ok {
			continue
		}
		out[id] = owner
	}
	// A corrupted store must never export metadata its own importer rejects.
	dropProgressOwnershipCycles(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

// dropProgressOwnershipCycles removes every entry that participates in an ownership cycle.
// Entries merely pointing into a cycle remain, now terminating at an absent key.
func dropProgressOwnershipCycles(owners map[string]string) {
	const (
		unvisited = 0
		visiting  = 1
		done      = 2
	)
	state := make(map[string]int, len(owners))
	cyclic := make(map[string]struct{})
	var visit func(id string)
	visit = func(id string) {
		state[id] = visiting
		if next, ok := owners[id]; ok {
			switch state[next] {
			case visiting:
				for cur := next; ; {
					cyclic[cur] = struct{}{}
					if cur == id {
						break
					}
					cur = owners[cur]
				}
			case unvisited:
				visit(next)
			}
		}
		state[id] = done
	}
	for id := range owners {
		if state[id] == unvisited {
			visit(id)
		}
	}
	for id := range cyclic {
		delete(owners, id)
	}
}

// validateBackupBlockedLegacyProgressOwners strictly validates the optional retained ownership
// metadata. Every entry names a legacy network checkpoint and the canonical ID it belongs to.
// Ownership chains are allowed (a legacy address may itself have been re-addressed), but a chain
// that loops back on itself cannot describe any real checkpoint and is rejected.
func validateBackupBlockedLegacyProgressOwners(owners map[string]string) (map[string]string, error) {
	if len(owners) == 0 {
		return nil, nil
	}
	if len(owners) > maxBackupBlockedProgressOwners {
		return nil, fmt.Errorf("备份遗留进度归属数量超过上限（最大 %d）", maxBackupBlockedProgressOwners)
	}
	for id, owner := range owners {
		if !validProgressIdentity(id) || !validProgressIdentity(owner) {
			return nil, errors.New("备份格式无效：blockedLegacyProgressOwners 包含无效的进度标识")
		}
		if id == owner {
			return nil, errors.New("备份格式无效：blockedLegacyProgressOwners 的条目不能指向自身")
		}
	}
	if cyclicProgressOwner(owners) != "" {
		return nil, errors.New("备份格式无效：blockedLegacyProgressOwners 包含循环归属")
	}
	return owners, nil
}

// cyclicProgressOwner returns one owner ID that participates in an ownership cycle, or "" when
// every chain terminates at an ID that is not itself a source entry.
func cyclicProgressOwner(owners map[string]string) string {
	const (
		unvisited = 0
		visiting  = 1
		done      = 2
	)
	state := make(map[string]int, len(owners))
	var found string
	var visit func(id string)
	visit = func(id string) {
		if found != "" {
			return
		}
		switch state[id] {
		case visiting:
			found = id
			return
		case done:
			return
		}
		next, ok := owners[id]
		if !ok {
			return
		}
		state[id] = visiting
		visit(next)
		state[id] = done
	}
	for id := range owners {
		visit(id)
		if found != "" {
			return found
		}
	}
	return ""
}

// validateBackupBlockedLegacyOwnersAgainstProgress requires every retained-ownership key to be a
// network checkpoint the backup itself carries. A local (or missing) source row cannot own a
// legacy address: the restore would either silently drop the entry or attach it to an address
// the backup never provides. Values are deliberately unconstrained — a local checkpoint at the
// target is a legitimate blocker, not an invalid target.
func validateBackupBlockedLegacyOwnersAgainstProgress(owners map[string]string, progress []model.PlaybackProgress) error {
	if len(owners) == 0 {
		return nil
	}
	network := make(map[string]struct{}, len(progress))
	for _, prog := range progress {
		if prog.Kind == "network" {
			network[prog.ID] = struct{}{}
		}
	}
	for id := range owners {
		if _, ok := network[id]; !ok {
			return fmt.Errorf("备份格式无效：blockedLegacyProgressOwners 的条目 %q 不是备份中的网络进度检查点", id)
		}
	}
	return nil
}

// currentProgressMergePlan is the batch decision for one current-generation merge: destination
// rows that vacate their retained legacy addresses, the incoming rows that merge at a canonical
// address instead of being written again at their legacy ID, and whether the destination's
// retained-ownership bookkeeping changed.
type currentProgressMergePlan struct {
	deletes       []string
	relocations   []progressRelocation
	redirects     map[string]string
	ownersChanged bool
}

// planCurrentProgressMerge decides, against the pre-write destination snapshot, where every
// checkpoint of a current-generation merge is written.
//
// Both sides may carry retained legacy ownership: the destination because an earlier blocked
// merge kept a canonical checkpoint at its legacy address, and the backup because it exported
// such a row. Planning them together is required because one side's relocation target can be the
// other side's legacy row: relocating only the destination row would merge two distinct
// checkpoints, and relocating the incoming row only after the destination write is too late.
//
// Every relocation moves exactly one hop (legacy -> canonical). A move is executable only when
// its target can really receive it: a local checkpoint blocks the address, another route's
// retained row must be able to vacate it first, and an incoming row that stays at the address is
// a distinct checkpoint too. A blocked destination move keeps its row and its recorded ownership
// so a later retry can act on it. An incoming retained row that cannot move stays at its own
// address and keeps its ownership through the ordinary won-at-own-address rule.
//
// Two distinct routes can share one legacy ID when their canonical targets differ. At most one of
// them can keep that address; when neither relocation can execute the merge cannot preserve both
// checkpoints, so planning fails and the surrounding transaction rolls back. The same holds when
// one side carries a canonical checkpoint for an address the other side retains for a different
// route: a copy that would replace the retained row while its own canonical target stays blocked
// drops that route's checkpoint, so planning fails instead of overwriting silently.
func planCurrentProgressMerge(
	tx *sql.Tx,
	progress []model.PlaybackProgress,
	destOwners, incomingOwners map[string]string,
) (currentProgressMergePlan, error) {
	plan := currentProgressMergePlan{redirects: make(map[string]string)}
	inRows := make(map[string]model.PlaybackProgress, len(progress))
	for _, prog := range progress {
		inRows[prog.ID] = prog
	}

	// Snapshot every address this merge can read or write: the incoming rows plus every chain
	// reachable through either ownership map. The seen-set doubles as the cycle guard.
	involved := expandInvolvedProgressIDs(progress,
		func(id string) (string, bool) {
			t, ok := destOwners[id]
			return t, ok && t != "" && t != id
		},
		func(id string) (string, bool) {
			t, ok := incomingOwners[id]
			return t, ok && t != "" && t != id
		},
	)
	rows, err := readPlaybackProgressRowsTx(tx, involved)
	if err != nil {
		return currentProgressMergePlan{}, err
	}

	// destMove and inMove name the one-hop relocation each side's ownership records.
	destMove := make(map[string]string)
	inMove := make(map[string]string)
	activateDest := func(id string) {
		target, ok := destOwners[id]
		if !ok || target == "" || target == id {
			return
		}
		if row, occupied := rows[id]; !occupied || row.kind != "network" {
			return
		}
		destMove[id] = target
	}
	activateIncoming := func(id string) {
		target, ok := incomingOwners[id]
		if !ok || target == "" || target == id {
			return
		}
		if prog, arriving := inRows[id]; !arriving || prog.Kind != "network" {
			return
		}
		inMove[id] = target
	}

	// incomingStays names incoming retained checkpoints that beat the distinct network row stored
	// at their own legacy address. They merge in place and keep that address, so the planner must
	// not redirect them onto their canonical target (which would discard the win and the
	// ownership), and no other relocation may move into the address.
	incomingStays := make(map[string]struct{})
	for _, prog := range progress {
		destTarget, destOwned := destOwners[prog.ID]
		destOwned = destOwned && destTarget != "" && destTarget != prog.ID
		if destOwned {
			if row, occupied := rows[prog.ID]; !occupied || row.kind != "network" {
				destOwned = false
			}
		}
		if destOwned {
			activateDest(prog.ID)
		}
		if prog.Kind != "network" {
			continue
		}
		incomingTarget, incomingOwned := incomingOwners[prog.ID]
		incomingOwned = incomingOwned && incomingTarget != "" && incomingTarget != prog.ID
		switch {
		case destOwned:
			// Different canonical owners mean two distinct routes sharing one legacy address;
			// each must try to reach its own slot. Equal owners are the same retained
			// checkpoint, whose incoming copy is redirected onto the destination relocation.
			if incomingOwned && incomingTarget != destTarget {
				activateIncoming(prog.ID)
			}
		case incomingOwned:
			// A replayed merge whose destination entry was already retired: the canonical row
			// is present, so writing the legacy copy again would duplicate the checkpoint.
			// When a distinct network checkpoint occupies prog.ID instead, the incoming copy
			// merges there by timestamp: a winning copy keeps its legacy ownership, a losing
			// copy relocates onto its own canonical target first so the checkpoint survives.
			if row, occupied := rows[prog.ID]; !occupied {
				if canonical, present := rows[incomingTarget]; present && canonical.kind == "network" {
					activateIncoming(prog.ID)
				}
			} else if row.kind == "network" {
				activateIncoming(prog.ID)
				if prog.UpdatedAt.Unix() > row.updatedAt {
					incomingStays[prog.ID] = struct{}{}
				}
			}
		}
	}
	// Activate the chains an executing move has to clear: the occupant of a target may be the
	// other side's retained row, which can only vacate if its own target can receive it.
	for changed := true; changed; {
		changed = false
		addDest := func(id string) {
			if _, planned := destMove[id]; planned {
				return
			}
			if _, owned := destOwners[id]; !owned {
				return
			}
			activateDest(id)
			if _, planned := destMove[id]; planned {
				changed = true
			}
		}
		addIncoming := func(id string) {
			if _, planned := inMove[id]; planned {
				return
			}
			if _, owned := incomingOwners[id]; !owned {
				return
			}
			activateIncoming(id)
			if _, planned := inMove[id]; planned {
				changed = true
			}
		}
		for _, target := range destMove {
			addDest(target)
			addIncoming(target)
		}
		for _, target := range inMove {
			addDest(target)
			addIncoming(target)
		}
	}

	blockedDest := make(map[string]bool, len(destMove))
	blockedIncoming := make(map[string]bool, len(inMove))
	var destBlocked, incomingBlocked func(id string, visiting map[string]struct{}) bool
	occupantVacates := func(id string, visiting map[string]struct{}) bool {
		if _, planned := destMove[id]; !planned {
			return false
		}
		return !destBlocked(id, visiting)
	}
	checkDestOccupant := func(target string, visiting map[string]struct{}) bool {
		row, occupied := rows[target]
		if !occupied {
			return false
		}
		if row.kind != "network" {
			return true
		}
		if owner, retained := destOwners[target]; retained && owner != "" && owner != target {
			// The occupant belongs to another route and must vacate before anyone else can
			// take the address.
			return !occupantVacates(target, visiting)
		}
		return false
	}
	checkIncomingOccupant := func(target string, visiting map[string]struct{}) bool {
		prog, arriving := inRows[target]
		if !arriving {
			return false
		}
		if prog.Kind != "network" {
			// A local incoming row only holds the address when its own upsert lands there: it
			// must not lose the timestamp merge to the destination network row staying put.
			occupant, occupied := rows[target]
			if occupied && occupant.kind == "network" && !occupantVacates(target, visiting) &&
				prog.UpdatedAt.Unix() <= occupant.updatedAt {
				return false
			}
			return true
		}
		if _, planned := inMove[target]; planned {
			if _, stays := incomingStays[target]; stays {
				// The copy wins the address and stays on it instead of relocating away.
				return true
			}
			return incomingBlocked(target, visiting)
		}
		_, retained := incomingOwners[target]
		return retained
	}
	destBlocked = func(id string, visiting map[string]struct{}) bool {
		if result, done := blockedDest[id]; done {
			return result
		}
		if _, cycle := visiting[id]; cycle {
			return true
		}
		visiting[id] = struct{}{}
		defer delete(visiting, id)
		target := destMove[id]
		result := checkDestOccupant(target, visiting) || checkIncomingOccupant(target, visiting)
		blockedDest[id] = result
		return result
	}
	incomingBlocked = func(id string, visiting map[string]struct{}) bool {
		if result, done := blockedIncoming[id]; done {
			return result
		}
		if _, cycle := visiting[id]; cycle {
			return true
		}
		visiting[id] = struct{}{}
		defer delete(visiting, id)
		target := inMove[id]
		result := checkDestOccupant(target, visiting) || checkIncomingOccupant(target, visiting)
		blockedIncoming[id] = result
		return result
	}

	executedDest := make(map[string]struct{}, len(destMove))
	for id := range destMove {
		if !destBlocked(id, make(map[string]struct{}, 4)) {
			executedDest[id] = struct{}{}
		}
	}
	executedIncoming := make(map[string]struct{}, len(inMove))
	for id := range inMove {
		if !incomingBlocked(id, make(map[string]struct{}, 4)) {
			executedIncoming[id] = struct{}{}
		}
	}

	// Two distinct routes anchored at one address: when neither can vacate it, the merge
	// would silently drop one of their checkpoints (including when one side is a canonical
	// network row at prog.ID and the other side retains a different route's legacy row there).
	for _, prog := range progress {
		if prog.Kind != "network" {
			continue
		}
		row, occupied := rows[prog.ID]
		if !occupied || row.kind != "network" {
			continue
		}
		destTarget, destOwned := destOwners[prog.ID]
		destOwned = destOwned && destTarget != "" && destTarget != prog.ID
		incomingTarget, incomingOwned := incomingOwners[prog.ID]
		incomingOwned = incomingOwned && incomingTarget != "" && incomingTarget != prog.ID
		switch {
		case destOwned && incomingOwned:
			if incomingTarget == destTarget {
				continue
			}
			if destBlocked(prog.ID, make(map[string]struct{}, 4)) &&
				incomingBlocked(prog.ID, make(map[string]struct{}, 4)) {
				return plan, fmt.Errorf(
					"备份合并冲突：遗留进度地址 %q 同时属于两条不同线路（%q 与 %q），且两边都无法迁移到规范地址",
					prog.ID, destTarget, incomingTarget,
				)
			}
		case destOwned && !incomingOwned:
			// Incoming is a canonical network row for prog.ID while destination retains
			// another route's legacy row (destTarget) at prog.ID. Only a copy that would
			// actually replace the retained row drops a distinct route's checkpoint; an older
			// copy loses the upsert and leaves both the row and its ownership intact.
			if prog.UpdatedAt.Unix() > row.updatedAt && destBlocked(prog.ID, make(map[string]struct{}, 4)) {
				return plan, fmt.Errorf(
					"备份合并冲突：进度地址 %q 既包含待迁移的遗留线路（%q）又收到另一条规范线路（%q），且无法迁移",
					prog.ID, destTarget, prog.ID,
				)
			}
		case !destOwned && incomingOwned:
			// Destination holds a canonical network row for prog.ID while incoming carries
			// another route's legacy row (incomingTarget) at prog.ID. A losing copy leaves the
			// destination row untouched; a winning copy that cannot reach its canonical target
			// would replace the destination row without preserving the incoming checkpoint.
			if prog.UpdatedAt.Unix() > row.updatedAt && incomingBlocked(prog.ID, make(map[string]struct{}, 4)) {
				return plan, fmt.Errorf(
					"备份合并冲突：进度地址 %q 已存在规范线路，无法覆盖写入另一条待迁移线路（%q）",
					prog.ID, incomingTarget,
				)
			}
		}
	}

	for _, prog := range progress {
		if prog.Kind != "network" {
			continue
		}
		destTarget, destOwned := destOwners[prog.ID]
		destOwned = destOwned && destTarget != "" && destTarget != prog.ID
		incomingTarget, incomingOwned := incomingOwners[prog.ID]
		incomingOwned = incomingOwned && incomingTarget != "" && incomingTarget != prog.ID
		switch {
		case destOwned && incomingOwned && destTarget == incomingTarget:
			// The same retained checkpoint on both sides: only a destination row that really
			// vacated its address lets the incoming copy merge there without duplication.
			if _, moved := executedDest[prog.ID]; moved {
				plan.redirects[prog.ID] = destTarget
			}
		case incomingOwned:
			// A copy that wins the distinct row at its own address merges there and keeps its
			// legacy ownership; only a losing copy relocates onto its canonical target.
			if _, stays := incomingStays[prog.ID]; stays {
				continue
			}
			if _, moved := executedIncoming[prog.ID]; moved {
				plan.redirects[prog.ID] = incomingTarget
			}
		}
	}

	plan.deletes, plan.relocations = buildProgressRelocationBatch(executedDest, destMove, rows)
	for id := range executedDest {
		delete(destOwners, id)
		plan.ownersChanged = true
	}
	// Destination bookkeeping for an arriving legacy address is stale when the destination no
	// longer stores a network checkpoint there; drop it so a retry never acts on a missing row.
	for id := range destOwners {
		if _, arriving := inRows[id]; !arriving {
			continue
		}
		if row, occupied := rows[id]; occupied && row.kind == "network" {
			continue
		}
		delete(destOwners, id)
		plan.ownersChanged = true
	}
	return plan, nil
}

// applyRestoredBlockedLegacyProgressOwnersTx merges the retained legacy ownership carried by a
// backup into the destination bookkeeping. Existing records (the destination's own, plus any
// ownership a v1 Replace migration derived from the restored rows) win on conflict, because they
// describe the rows that really survived the restore. An incoming record is accepted only when
// its own incoming checkpoint won at its own address: an older incoming retained row leaves a
// newer canonical row in place, and a redirected row already merged at its canonical target, so
// neither may relabel the surviving row as a legacy address of another route. Both sides are
// pruned to IDs that really are network checkpoints in the final table, so a relocated or stale
// row never keeps an owner a later retry would act on.
func applyRestoredBlockedLegacyProgressOwnersTx(tx *sql.Tx, incoming map[string]string, won map[string]struct{}) error {
	if len(incoming) == 0 {
		return nil
	}
	existing, err := loadBlockedLegacyProgressOwnersTx(tx)
	if err != nil {
		return err
	}
	owners := make(map[string]string, len(existing)+len(incoming))
	for id, owner := range existing {
		owners[id] = owner
	}
	for id, owner := range incoming {
		if _, exists := owners[id]; exists {
			continue
		}
		if won != nil {
			if _, accepted := won[id]; !accepted {
				continue
			}
		}
		owners[id] = owner
	}
	return savePrunedAcyclicBlockedLegacyProgressOwnersTx(tx, owners)
}

func savePrunedAcyclicBlockedLegacyProgressOwnersTx(tx *sql.Tx, owners map[string]string) error {
	pruned := make(map[string]string, len(owners))
	for id, owner := range owners {
		var kind string
		err := tx.QueryRow(`SELECT kind FROM playback_progress WHERE id = ?`, id).Scan(&kind)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read restored playback progress %q: %w", id, err)
		}
		if kind == "network" {
			pruned[id] = owner
		}
	}
	// Each backup is validated on its own, but the destination's bookkeeping and the incoming
	// graph together can loop (A -> B in the store, B -> A in the backup). A stored cycle cannot
	// describe any real checkpoint and export would silently strip it, so reject the whole merge
	// before committing instead of persisting metadata this store cannot round-trip.
	if cyclic := cyclicProgressOwner(pruned); cyclic != "" {
		return fmt.Errorf("备份合并冲突：遗留进度归属会形成循环（%q），已取消恢复", cyclic)
	}
	return saveBlockedLegacyProgressOwnersTx(tx, pruned)
}

// preserveFavoriteLegacyOccupantTx protects a distinct favorite stored under a merge target's
// SQL key from being overwritten by the incoming favorite for that key. Two collisions are
// possible:
//
//   - The target row at fav.key is itself legacy: its snapshot recomputes to a key different
//     from both its stored key and the incoming favorite's canonical key. The occupant is moved
//     to its current key (or a collision-free legacy key) before the upsert.
//   - The target row at fav.key is canonical for a DIFFERENT record, while the incoming row
//     arrived under a legacy key that happens to equal the occupant's canonical key. The
//     occupant must stay where it is, so the incoming legacy row is rehomed under a fresh
//     deterministic key ("<canonical>#legacy:N") instead of replacing an unrelated favorite.
//
// Identical snapshots already canonicalized elsewhere are deduplicated, and corrupt rows are
// left to the upsert because they cannot name a favorite. fav.key is updated in place when the
// incoming row is rehomed; the caller's upsert then uses the new key.
//
// reserved names the addresses other incoming favorites of the same merge still have to write,
// and incomingAt names the canonical snapshot each of those addresses will receive. A displaced
// occupant identical to the snapshot reserved for its recomputed key is the same favorite the
// merge is about to restore, so it is dropped instead of being rehomed as a duplicate.
type favoriteMergeStmts struct {
	selectOccupant    *sql.Stmt
	selectLegacyRange *sql.Stmt
}

func prepareFavoriteMergeStmtsTx(tx *sql.Tx) (*favoriteMergeStmts, error) {
	occ, err := tx.Prepare(`SELECT channel_json, seq, created_at FROM favorites WHERE key = ?`)
	if err != nil {
		return nil, err
	}
	rng, err := tx.Prepare(`SELECT key, channel_json FROM favorites WHERE key >= ? AND key < ?`)
	if err != nil {
		_ = occ.Close()
		return nil, err
	}
	return &favoriteMergeStmts{selectOccupant: occ, selectLegacyRange: rng}, nil
}

func (s *favoriteMergeStmts) close() {
	if s == nil {
		return
	}
	_ = s.selectOccupant.Close()
	_ = s.selectLegacyRange.Close()
}

func preserveFavoriteLegacyOccupantTx(tx *sql.Tx, stmts *favoriteMergeStmts, fav *preparedFavorite, incomingSnap reservedFavoriteSnapshot, reserved map[string]struct{}, incomingAt map[string]reservedFavoriteSnapshot) (bool, error) {
	var chJSON string
	var seq int
	var createdAt int64
	err := stmts.selectOccupant.QueryRow(fav.key).Scan(&chJSON, &seq, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var stored model.Channel
	if err := json.Unmarshal([]byte(chJSON), &stored); err != nil || len(stored) == 0 {
		return false, nil
	}
	storedCh, storedKey := canonicalFavoriteChannel(stored)
	if storedKey == "" {
		// Corrupt occupant: it cannot name a favorite, so the merge upsert leaves it alone.
		return false, nil
	}
	if storedKey == fav.canonicalKey {
		if incomingSnap.canonicalKey == storedKey && favoriteChannelsEqual(incomingSnap.channel, storedCh) {
			return false, nil
		}
		if storedKey == fav.key {
			return false, nil
		}
		target, err := freshLegacyFavoriteKeyTx(stmts, fav, incomingSnap, reserved)
		if err != nil {
			return false, err
		}
		fav.key = target
		return true, nil
	}
	if storedKey == fav.key {
		target, err := freshLegacyFavoriteKeyTx(stmts, fav, incomingSnap, reserved)
		if err != nil {
			return false, err
		}
		fav.key = target
		return true, nil
	}
	target := storedKey
	if _, taken := reserved[target]; taken {
		if incoming, ok := incomingAt[target]; ok &&
			incoming.canonicalKey == storedKey && favoriteChannelsEqual(incoming.channel, storedCh) {
			// The incoming favorite that will write this address restores the same record the
			// legacy occupant holds, so the displaced row is a duplicate of it. Drop the
			// duplicate rather than preserving a second copy under a #legacy key.
			if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, fav.key); err != nil {
				return false, err
			}
			return false, nil
		}
		// A later incoming favorite writes this address; keep the legacy record elsewhere.
		target = ""
	}
	if target != "" {
		var occupantJSON string
		switch err := tx.QueryRow(`SELECT channel_json FROM favorites WHERE key = ?`, target).Scan(&occupantJSON); {
		case err == nil:
			occupantCh, occupantKey := canonicalFavoriteChannel(mustDecodeChannel(occupantJSON))
			if occupantKey == storedKey && favoriteChannelsEqual(occupantCh, storedCh) {
				// The canonical copy already exists; the legacy row is a duplicate.
				if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, fav.key); err != nil {
					return false, err
				}
				return false, nil
			}
			target = ""
		case errors.Is(err, sql.ErrNoRows):
			// The recomputed key is free.
		default:
			return false, err
		}
	}
	if target == "" {
		// The current key is unavailable. Preserve the legacy record under a deterministic
		// collision-free key that the next startup migration will leave alone.
		target, err = nextFreeLegacyFavoriteSlotTx(tx, storedKey, fav.key, reserved)
		if err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)`,
		target, chJSON, seq, createdAt,
	); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, fav.key); err != nil {
		return false, err
	}
	return true, nil
}

// nextFreeLegacyFavoriteSlotTx finds the lowest unused "<base>#legacy:N" key via an indexed
// primary-key range scan over [base+"#legacy:", base+"#legacy;").
func nextFreeLegacyFavoriteSlotTx(tx *sql.Tx, base, excludeKey string, reserved map[string]struct{}) (string, error) {
	prefix := base + "#legacy:"
	upper := base + "#legacy;"
	rows, err := tx.Query(`SELECT key FROM favorites WHERE key >= ? AND key < ?`, prefix, upper)
	if err != nil {
		return "", err
	}
	var occupied map[string]struct{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			_ = rows.Close()
			return "", err
		}
		if occupied == nil {
			occupied = make(map[string]struct{})
		}
		occupied[k] = struct{}{}
	}
	if err := rows.Close(); err != nil {
		return "", err
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	for n := 0; ; n++ {
		candidate := prefix + strconv.Itoa(n)
		if candidate == excludeKey {
			continue
		}
		if _, taken := reserved[candidate]; taken {
			continue
		}
		if _, taken := occupied[candidate]; !taken {
			return candidate, nil
		}
	}
}

// freshLegacyFavoriteKeyTx returns a deterministic key that is free in favorites and cannot
// collide with a canonical key: canonical favorites never end in "#legacy:N". The incoming
// legacy row keeps its own snapshot; only its address changes. A slot already holding an
// identical canonicalized snapshot is reused even when a lower-numbered slot is free, so a
// repeated merge updates that row instead of duplicating it around the hole. reserved names the
// addresses other incoming favorites of the same merge still have to write and is never reused.
//
// Uses an indexed primary-key range query WHERE key >= base+"#legacy:" AND key < base+"#legacy;"
// (':' + 1 == ';' in ASCII/BINARY collation) instead of scanning the entire favorites table.
func freshLegacyFavoriteKeyTx(stmts *favoriteMergeStmts, fav *preparedFavorite, incomingSnap reservedFavoriteSnapshot, reserved map[string]struct{}) (string, error) {
	base := fav.canonicalKey
	if base == "" {
		base = fav.key
	}
	prefix := base + "#legacy:"
	upper := base + "#legacy;"
	rows, err := stmts.selectLegacyRange.Query(prefix, upper)
	if err != nil {
		return "", err
	}
	bestKey, bestSlot := "", 0
	var occupied map[string]struct{}
	for rows.Next() {
		var key, chJSON string
		if err := rows.Scan(&key, &chJSON); err != nil {
			_ = rows.Close()
			return "", err
		}
		if occupied == nil {
			occupied = make(map[string]struct{})
		}
		occupied[key] = struct{}{}
		slot, convErr := strconv.Atoi(key[len(prefix):])
		if convErr != nil {
			continue
		}
		if _, taken := reserved[key]; taken {
			continue
		}
		occupantCh, occupantKey := canonicalFavoriteChannel(mustDecodeChannel(chJSON))
		if occupantKey != "" && occupantKey == incomingSnap.canonicalKey && favoriteChannelsEqual(occupantCh, incomingSnap.channel) {
			if bestKey == "" || slot < bestSlot {
				bestKey, bestSlot = key, slot
			}
		}
	}
	if err := rows.Close(); err != nil {
		return "", err
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if bestKey != "" {
		return bestKey, nil
	}
	for n := 0; ; n++ {
		target := prefix + strconv.Itoa(n)
		if target == fav.key {
			continue
		}
		if _, taken := reserved[target]; taken {
			continue
		}
		if _, taken := occupied[target]; !taken {
			return target, nil
		}
	}
}

func mustDecodeChannel(chJSON string) model.Channel {
	var ch model.Channel
	if err := json.Unmarshal([]byte(chJSON), &ch); err != nil {
		return model.Channel{}
	}
	return ch
}

// scrubRestoredProxySelectionTx applies the normal UI-state write policy
// after the restore has written both its settings and the proxy catalogue.
func scrubRestoredProxySelectionTx(tx *sql.Tx) (bool, error) {
	return rewritePersistedUIStateTx(tx, "", func(raw string) (string, bool, error) {
		updated, err := sanitizeProxyInUIStateTx(tx, raw)
		return updated, err == nil && updated != raw, err
	})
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

// playbackProgressIDsTx returns the set of playback_progress IDs that exist inside the
// caller's transaction.
func playbackProgressIDsTx(ex sqlQueryer) (map[string]struct{}, error) {
	rows, err := ex.Query(`SELECT id FROM playback_progress`)
	if err != nil {
		return nil, fmt.Errorf("read playback progress ids: %w", err)
	}
	defer rows.Close()
	ids := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan playback progress id: %w", err)
		}
		ids[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate playback progress ids: %w", err)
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
		if len(cfg.Channels) > 0 {
			if next, changed := scrubChannelListProxyIDs(cfg.Channels, keep); changed {
				cfg.Channels = next
				prepped.channelsJSON = mustMarshalJSON(next, "[]")
			}
		} else if strings.Contains(prepped.channelsJSON, model.KeySourceProxyID) || strings.Contains(prepped.channelsJSON, model.KeySubChannels) {
			var channels []model.Channel
			if err := json.Unmarshal([]byte(prepped.channelsJSON), &channels); err == nil {
				if next, changed := scrubChannelListProxyIDs(channels, keep); changed {
					prepped.channelsJSON = mustMarshalJSON(next, "[]")
				}
			}
		}
		if next, changed := scrubChannelProxyID(cfg.LastPlay, keep); changed {
			cfg.LastPlay = next
			prepped.lastPlayJSON = mustMarshalJSON(next, "{}")
		}
	}
	for i := range p.favorites {
		fav := &p.favorites[i]
		var changed bool
		fav.chJSON, changed = scrubBackupChannelJSON(fav.chJSON, keep)
		if changed {
			fav.channel = nil
		}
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

// backupScanFrame is one open JSON container during scanBackupJSON. Objects remember the
// member name whose value is currently being decoded, so a channel snapshot is recognized by
// its exact container path rather than by a flag that merely saw a matching field name.
type backupScanFrame struct {
	kind    jsontext.Kind // jsontext.KindBeginObject or jsontext.KindBeginArray
	member  string        // current member name of an object frame
	channel bool          // object frame is a recognized channel snapshot
}

// isChannelSnapshotStart reports whether a BeginObject read against stack begins a
// recognized channel snapshot. The object must be entered DIRECTLY as
//   - an element of a config's "channels" array,
//   - the value of a config's "lastPlay" member, or
//   - the value of a "channel" member of a favorites/recentlyPlayed array element.
//
// In particular, nested objects inside an object-valued "channels" are never recognized, so
// their fields cannot be charged outside the baseline token budget.
func isChannelSnapshotStart(stack []backupScanFrame) bool {
	n := len(stack)
	if n < 3 {
		return false
	}
	parent := stack[n-1]
	if parent.kind == jsontext.KindBeginArray {
		// root object -> "configs" array -> config object -> "channels" array
		if n != 4 || stack[n-2].kind != jsontext.KindBeginObject ||
			!strings.EqualFold(stack[n-2].member, "channels") ||
			stack[n-3].kind != jsontext.KindBeginArray {
			return false
		}
		return stack[n-4].kind == jsontext.KindBeginObject && stack[n-4].member == "configs"
	}
	if parent.kind != jsontext.KindBeginObject || n != 3 || stack[n-2].kind != jsontext.KindBeginArray {
		return false
	}
	switch {
	case strings.EqualFold(parent.member, "lastPlay"):
		return stack[n-3].kind == jsontext.KindBeginObject && stack[n-3].member == "configs"
	case strings.EqualFold(parent.member, "channel"):
		return stack[n-3].kind == jsontext.KindBeginObject &&
			(strings.EqualFold(stack[n-3].member, "favorites") || strings.EqualFold(stack[n-3].member, "recentlyPlayed"))
	default:
		return false
	}
}

// backupScanChannelArray reports whether the array currently on top of stack is a config's
// "channels" array or "urlTvgs" array, i.e. the only arrays whose direct elements are counted
// as channel snapshots and EPG URLs.
func backupScanChannelArray(stack []backupScanFrame) (channels, epgURLs bool) {
	n := len(stack)
	if n != 4 || stack[n-1].kind != jsontext.KindBeginArray {
		return false, false
	}
	owner := stack[n-2]
	if owner.kind != jsontext.KindBeginObject || stack[n-3].kind != jsontext.KindBeginArray {
		return false, false
	}
	root := stack[n-4]
	if root.kind != jsontext.KindBeginObject || root.member != "configs" {
		return false, false
	}
	switch {
	case strings.EqualFold(owner.member, "channels"):
		return true, false
	case strings.EqualFold(owner.member, "urlTvgs"):
		return false, true
	}
	return false, false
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
	var stack []backupScanFrame
	var section string
	var subChannels bool
	var sectionStart int64
	var records, channels, epgURLs, unrelatedTokens int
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
		kind := token.Kind()
		name := parent == jsontext.KindBeginObject && count%2 == 0 &&
			kind != jsontext.KindEndObject && kind != jsontext.KindEndArray
		inChannelObject := len(stack) > 0 && stack[len(stack)-1].channel
		channelObjectStart := kind == jsontext.KindBeginObject && isChannelSnapshotStart(stack)
		// Only tokens belonging directly to a recognized channel snapshot (its braces,
		// bounded string field names, and scalar string/null values) are charged outside
		// the baseline budget. Every other token — including empty non-channel records,
		// nested objects, and any member of an object-valued "channels" — consumes the
		// fixed baseline budget, so empty or tiny records can never subsidize unrelated
		// JSON scanning.
		channelToken := channelObjectStart ||
			(inChannelObject && (kind == jsontext.KindEndObject ||
				(name && kind == jsontext.KindString && count/2 < maxBackupRouteKeys) ||
				(!name && (kind == jsontext.KindString || kind == jsontext.KindNull))))
		if !channelToken {
			unrelatedTokens++
			if unrelatedTokens > maxBackupJSONTokens {
				return fmt.Errorf("备份 JSON 元素数量超过上限（最大 %d 个标记）", maxBackupJSONTokens)
			}
		}
		if parent == jsontext.KindBeginObject && count/2 > maxBackupRecords {
			return fmt.Errorf("备份 JSON 元素数量超过上限（每对象最多 %d 个成员）", maxBackupRecords)
		}
		if dec.StackDepth() > maxBackupJSONDepth {
			return errors.New("备份 JSON 嵌套超出上限")
		}
		if depth == 0 && count != 0 {
			return errors.New("备份必须包含单个 JSON 对象")
		}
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
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		if inChannelObject && name && count/2 >= maxBackupRouteKeys {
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
			channelsArray, epgURLArray := backupScanChannelArray(stack)
			switch {
			case channelsArray:
				channels++
				if channels > maxBackupChannels {
					return fmt.Errorf("备份频道数量超过上限（最大 %d）", maxBackupChannels)
				}
			case epgURLArray:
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
			case !name && inChannelObject && subChannels:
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
				if len(stack) > 0 {
					stack[len(stack)-1].member = token.String()
				}
				switch {
				case depth == 1:
					section = token.String()
				case inChannelObject:
					// Alternate routes are the only embedded JSON field in a channel.
					subChannels = len(bytes.TrimLeft(raw[start:dec.InputOffset()], " \t\r\n,")) <= 6*len(model.KeySubChannels)+2 && token.String() == model.KeySubChannels
				}
			}
		}
		if kind == jsontext.KindBeginObject || kind == jsontext.KindBeginArray {
			stack = append(stack, backupScanFrame{kind: kind, channel: channelObjectStart})
		}
	}
}

const (
	uiStateSettingKey      = "ui_state_v1"
	quickPlaySettingKey    = "quick_play_history_v1"
	localVideoSettingKey   = "local_video_history_v1"
	channelASRSettingKey   = "channel_asr_models_v1"
	channelAudioSettingKey = "channel_audio_tracks_v1"
	shortcutsSettingKey    = "shortcuts_v1"
	maxBackupShortcuts     = 128

	// WebDAVLocalSettingKey holds the device-local WebDAV sync configuration
	// (endpoint, username, password, remote path). It deliberately lives outside
	// ui_state_v1 and outside every backup payload: backups are plaintext JSON, and a
	// restore from another device must never overwrite or erase this device's
	// credentials.
	WebDAVLocalSettingKey = "webdav_sync_local_v1"

	// SplitPresetsSettingKey holds device-local multiview layouts.
	SplitPresetsSettingKey = "split_presets_v1"

	// lastUpdateCheckSettingKey stores the device-local timestamp of the last
	// automatic update check. Excluded from backups and preserved across Replace.
	lastUpdateCheckSettingKey = "last_update_check_v1"
)

func isBackupSettingKey(key string) bool {
	switch key {
	case uiStateSettingKey, quickPlaySettingKey, localVideoSettingKey,
		channelASRSettingKey, channelAudioSettingKey, shortcutsSettingKey,
		"theme", "player.engine", "epg.autoUpdate":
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
	backupEPGEndpoint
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
		mouseWheelMode loopMode
	`),
	backupBool: strings.Fields(`
		showChannelTab showFavoriteTab showConfigTab showSearchTab videoEnhanceEnabled videoEnhanceKeep
		secondOpen autoFitPlayerWindow clearVideoOnSwitch autoPlayNext showChannelInfo recordPlaybackProgress showGroup
		showIPv6Icon showDelay showResolution showPreview useBuiltinLogo showRecently switchReversal
		enableEPG hardwareDecode autoDeinterlace deinterlaceDoubleRate useSystemHTTPProxy
		useCustomProxy hlsVariantPreselect rtspRedirect rtspOverTCP optimizeMulticast
		autoRealtimeSubtitle enableSubTranslation validateTranslation subLLMDisableThink homePodMode
		floatPlayer enhancedSystemPlayer lookBackReplacePLTV subMSCustom subGoogleCustom
		subLLMEnableCtx subBilingualSwap subFloating playOnLaunch enableSubPunctuation subMainBold
		subOrigBold videoQualityEnhancement videoFrameInterpolation forceAVSync subDeepLCustom
		subMTranCustom showBlankConfigTip addConfigAdvancedExpanded sidebarCollapsed checkUpdatesOnLaunch allowVolumeBoost
		showTrayIcon minimizeToTray
	`),
	backupNumber: strings.Fields(`
		playTimeout miniBufferTime recentlyMax refreshInterval previewConcurrency previewTimeout
		subMainFontSize subOrigFontSize subOutlineWidth subBgOpacity subLLMMaxCtx
		subMainFontSizeFullscreen subOrigFontSizeFullscreen subFloatCenterX subFloatCenterY
		subFloatFullCenterX subFloatFullCenterY subOrigBgOpacity subOrigOutlineWidth playbackVolume
		sidebarWidth
	`),
	backupEndpoint: strings.Fields(`
		subDeepLEndpoint subMTranURL subLLMBaseURL
	`),
	// EPG feeds may legitimately use HTTP Basic Auth, and the settings page accepts such
	// URLs, so restore must accept exactly what export can contain. Every other scheme,
	// control-byte and host check still applies.
	backupEPGEndpoint: strings.Fields(`
		epgDefaultURL epgBackupURL1 epgBackupURL2 epgBackupURL3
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
	"mouseWheelMode":  {"volume", "channel", "disabled"},
	"loopMode":        {"off", "single", "list"},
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

// ValidateBackupEPGURL validates one optional EPG URL using the same strict rules enforced
// during backup restore: empty is legal, otherwise it must be an absolute http(s) URL with
// a hostname, no backslashes, no raw or percent-decoded control characters (including in
// userinfo or path), and no parent-directory ("..") path segments.
func ValidateBackupEPGURL(raw string) error {
	return validateBackupEgressURL("epgURL", raw, true)
}

// NormalizeBackupEPGURL validates an optional EPG URL and resolves RFC 3986 dot segments in
// its path (for example "https://epg.example/v1/../guide.xml" -> "https://epg.example/guide.xml")
// so previously saved settings URLs with parent segments can be exported cleanly without
// relaxing scheme, host, backslash, or raw/decoded control-character checks.
func NormalizeBackupEPGURL(raw string) (string, error) {
	if hasControlChars(raw) {
		return "", errors.New("备份设置 epgURL 包含控制字符")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if hasForbiddenURLScheme(trimmed) {
		return "", errors.New("备份设置 epgURL 使用了不支持的 URL 协议")
	}
	if strings.ContainsRune(trimmed, '\\') {
		return "", errors.New("备份设置 epgURL 不是有效的 URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", errors.New("备份设置 epgURL 不是有效的 URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("备份设置 epgURL 必须是 http:// 或 https:// 地址")
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return "", errors.New("备份设置 epgURL 缺少主机名")
	}
	if u.User != nil {
		pass, _ := u.User.Password()
		if hasControlChars(u.User.Username()) || hasControlChars(pass) {
			return "", errors.New("备份设置 epgURL 包含控制字符")
		}
	}
	if hasControlChars(u.Path) || !m3u.IsValidHTTPURL(trimmed) {
		return "", errors.New("备份设置 epgURL 不是有效的 URL")
	}
	if !hasBackupDotSegments(u.EscapedPath()) {
		// The unchanged value must still pass the same restore-side validation the rewritten
		// path runs. Otherwise an export can emit a URL that its own restore rejects.
		if err := ValidateBackupEPGURL(trimmed); err != nil {
			return "", err
		}
		return trimmed, nil
	}
	// Clean dot segments on the RFC 3986 escaped path, not the decoded path: splitting the
	// decoded form would treat an encoded "%2F" as a segment separator and turn
	// "/feeds/a%2Fb/../guide.xml" into "/feeds/a/guide.xml" instead of "/feeds/guide.xml".
	// Surviving percent-escapes and empty trailing segments stay exactly as written.
	cleanedEscaped := cleanBackupEscapedPath(u.EscapedPath())
	cleanedPath, err := url.PathUnescape(cleanedEscaped)
	if err != nil {
		return "", errors.New("备份设置 epgURL 不是有效的 URL")
	}
	u.Path = cleanedPath
	u.RawPath = cleanedEscaped
	normalized := u.String()
	if err := validateBackupEgressURL("epgURL", normalized, true); err != nil {
		return "", err
	}
	return normalized, nil
}

// cleanBackupEscapedPath resolves RFC 3986 dot segments on an escaped URL path. Segments are
// split on literal '/' only, so a percent-escaped "%2F" stays inside one segment instead of
// splitting it, and every surviving byte (including percent-escapes) is preserved verbatim.
// Percent-encoded dots are still recognized as dot segments (RFC 3986 §6.2.2.2), and a path
// whose last segment is "." or ".." keeps the trailing slash that removal leaves behind.
func cleanBackupEscapedPath(escaped string) string {
	if escaped == "" {
		return ""
	}
	absolute := strings.HasPrefix(escaped, "/")
	body := escaped
	if absolute {
		body = body[1:]
	}
	segments := strings.Split(body, "/")
	out := make([]string, 0, len(segments))
	for _, segment := range segments {
		switch escapedDotSegment(segment) {
		case 1: // "."
			continue
		case 2: // ".."
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
			continue
		}
		out = append(out, segment)
	}
	cleaned := strings.Join(out, "/")
	if absolute {
		cleaned = "/" + cleaned
	}
	// Removing a terminal dot segment leaves the trailing slash RFC 3986 §5.2.4 substitutes
	// for "/." or "/..". The slash belongs to the output buffer whether or not a segment
	// survived: "/a//." -> "/a//", and "//%2E" keeps the empty root segment -> "//", while a
	// bare "/%2E" collapses to the root "/" because no segment preceded the dot.
	terminalDot := escapedDotSegment(segments[len(segments)-1]) != 0
	if terminalDot && len(out) > 0 {
		cleaned += "/"
	} else if absolute && cleaned != "/" && !strings.HasSuffix(cleaned, "/") && strings.HasSuffix(escaped, "/") {
		cleaned += "/"
	}
	return cleaned
}

// hasBackupDotSegments reports whether an escaped URL path contains a "." or ".." segment
// (including percent-encoded dots). Segments are split on literal '/' so "%2F" cannot create
// one.
func hasBackupDotSegments(escaped string) bool {
	for segment := range strings.SplitSeq(escaped, "/") {
		if escapedDotSegment(segment) != 0 {
			return true
		}
	}
	return false
}

// escapedDotSegment classifies one escaped path segment as ".", ".." or a normal segment.
// Dots written as "%2E" are equivalent to literal dots under RFC 3986 path normalization;
// any other escape (notably "%2F") is left alone.
func escapedDotSegment(segment string) int {
	if !strings.ContainsRune(segment, '%') {
		switch segment {
		case ".":
			return 1
		case "..":
			return 2
		}
		return 0
	}
	var decoded strings.Builder
	decoded.Grow(len(segment))
	for i := 0; i < len(segment); i++ {
		if segment[i] == '%' && i+2 < len(segment) && strings.EqualFold(segment[i+1:i+3], "2e") {
			decoded.WriteByte('.')
			i += 2
			continue
		}
		decoded.WriteByte(segment[i])
	}
	switch decoded.String() {
	case ".":
		return 1
	case "..":
		return 2
	}
	return 0
}

// legacyWebDAVUIStateFields are the ui_state_v1 members the first WebDAV build persisted.
// They are no longer part of persistedSettingsDTO or backupUIStateFields; a legacy local
// store or an early backup that still carries them is scrubbed instead of rejected so the
// upgrade neither leaks the remote credential nor refuses the file.
var legacyWebDAVUIStateFields = []string{
	"webdavEndpointURL", "webdavUsername", "webdavPassword", "webdavRemotePath",
}

// scrubLegacyDeviceLocalUIState removes device-local WebDAV preferences and
// search history from ui_state_v1. Leave malformed values for the schema
// validator to diagnose.
func scrubLegacyDeviceLocalUIState(settings map[string]string) {
	raw := settings[uiStateSettingKey]
	if strings.TrimSpace(raw) == "" {
		return
	}
	var fields map[string]jsontext.Value
	if err := jsonv2.Unmarshal([]byte(raw), &fields); err != nil {
		return
	}
	_, changed := fields["searchHistory"]
	delete(fields, "searchHistory")
	for _, name := range legacyWebDAVUIStateFields {
		if _, ok := fields[name]; ok {
			delete(fields, name)
			changed = true
		}
	}
	if !changed {
		return
	}
	data, err := jsonv2.Marshal(fields, jsonv2.Deterministic(true))
	if err != nil {
		return
	}
	settings[uiStateSettingKey] = string(data)
}

// normalizeExportedBackupUIState normalizes EPG URL paths and clears or cleans
// legacy drafts that the strict v2 validator would reject. It only prepares the
// local snapshot for export; an untrusted imported payload still faces the
// unmodified strict validation in prepareBackupSettings. An existing database
// must always produce an exportable snapshot, so every value the restore side
// refuses is cleared (URLs and drafts) or truncated (plain strings) here.
func normalizeExportedBackupUIState(settings map[string]string) error {
	raw := settings[uiStateSettingKey]
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var fields map[string]jsontext.Value
	if err := jsonv2.Unmarshal([]byte(raw), &fields); err != nil {
		// Leave schema diagnostics (including duplicate-name errors) to the validator.
		return nil
	}
	changed := false
	clearField := func(field string) {
		fields[field] = jsontext.Value(`""`)
		changed = true
	}
	setField := func(field, value string) error {
		encoded, err := jsonv2.Marshal(value)
		if err != nil {
			return fmt.Errorf("normalize backup setting %s: %w", field, err)
		}
		fields[field] = jsontext.Value(encoded)
		changed = true
		return nil
	}
	epgFields := []string{"epgDefaultURL", "epgBackupURL1", "epgBackupURL2", "epgBackupURL3"}
	for _, field := range epgFields {
		value, ok := fields[field]
		if !ok {
			continue
		}
		var urlStr string
		if err := jsonv2.Unmarshal(value, &urlStr); err != nil {
			clearField(field)
			continue
		}
		if len(urlStr) > maxBackupStringLen {
			clearField(field)
			continue
		}
		normalized, err := NormalizeBackupEPGURL(urlStr)
		if err != nil {
			// A legacy draft the restore validator refuses must not brick every
			// backup export; export it cleared instead. This includes values
			// that are nothing but control characters such as "\r\n".
			clearField(field)
			continue
		}
		if normalized != urlStr {
			if err := setField(field, normalized); err != nil {
				return err
			}
		}
	}
	endpointFields := []string{"subDeepLEndpoint", "subMTranURL", "subLLMBaseURL"}
	for _, field := range endpointFields {
		value, ok := fields[field]
		if !ok {
			continue
		}
		var urlStr string
		if err := jsonv2.Unmarshal(value, &urlStr); err != nil {
			clearField(field)
			continue
		}
		if len(urlStr) > maxBackupStringLen || validateBackupEgressURL(field, urlStr, false) != nil {
			clearField(field)
		}
	}
	if value, ok := fields["customProxyAddr"]; ok {
		var addr string
		if err := jsonv2.Unmarshal(value, &addr); err != nil {
			clearField("customProxyAddr")
		} else if len(addr) > maxBackupStringLen || validateBackupProxyAddr(addr) != nil {
			// The named-proxy table is the source of truth; an unusable cached
			// manual draft is dropped so the export can still be restored.
			clearField("customProxyAddr")
		}
	}
	// Every remaining ui_state_v1 string field is checked by the restorer for
	// the field-size limit and (except for the header draft) control bytes.
	// Normalize the exported copy so no legacy value can block the export.
	handled := make(map[string]struct{}, len(epgFields)+len(endpointFields)+1)
	for _, field := range epgFields {
		handled[field] = struct{}{}
	}
	for _, field := range endpointFields {
		handled[field] = struct{}{}
	}
	handled["customProxyAddr"] = struct{}{}
	for field, value := range fields {
		if _, ok := handled[field]; ok {
			continue
		}
		rule, known := backupUIStateFields[field]
		if !known || value.Kind() != jsontext.KindString {
			continue
		}
		var str string
		if err := jsonv2.Unmarshal(value, &str); err != nil {
			clearField(field)
			continue
		}
		cleaned := str
		if rule == backupHeaders {
			// The restore validator scrubs CR/LF/tab from the header draft
			// itself; every other control byte must be gone.
			cleaned = stripBackupMultilineControls(cleaned)
		} else {
			cleaned = stripBackupControls(cleaned)
		}
		cleaned = truncateBackupUTF8(cleaned, maxBackupStringLen)
		if choices, ok := backupUIStateEnums[field]; ok && cleaned != "" && !slices.Contains(choices, cleaned) {
			clearField(field)
			continue
		}
		if cleaned != str {
			if err := setField(field, cleaned); err != nil {
				return err
			}
		}
	}
	if !changed {
		return nil
	}
	data, err := jsonv2.Marshal(fields, jsonv2.Deterministic(true))
	if err != nil {
		return errors.New("备份设置 ui_state_v1 无法序列化")
	}
	settings[uiStateSettingKey] = string(data)
	return nil
}

// validateBackupEgressURL checks one ui_state_v1 URL member. An empty value is legal (the
// user cleared it); a non-empty one must be an absolute http(s) URL with a hostname, no
// control characters (raw or percent-decoded in userinfo/path), and a non-traversing path.
// allowCredentials keeps userinfo for EPG feeds, which the settings page accepts for HTTP
// Basic Auth; translation endpoints still reject it because a restored backup would otherwise
// persist a username:password@ pair for a URL the app treats as a plain API endpoint.
func validateBackupEgressURL(field, raw string, allowCredentials bool) error {
	if hasControlChars(raw) {
		return fmt.Errorf("备份设置 %s 包含控制字符", field)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if hasForbiddenURLScheme(trimmed) {
		return fmt.Errorf("备份设置 %s 使用了不支持的 URL 协议", field)
	}
	u, err := url.Parse(trimmed)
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
		if !allowCredentials {
			return fmt.Errorf("备份设置 %s 不能包含用户名或口令", field)
		}
		pass, _ := u.User.Password()
		if hasControlChars(u.User.Username()) || hasControlChars(pass) {
			return fmt.Errorf("备份设置 %s 包含控制字符", field)
		}
	}
	if strings.ContainsRune(trimmed, '\\') || hasControlChars(u.Path) || hasPathTraversal(u.Path) || !m3u.IsValidHTTPURL(trimmed) {
		return fmt.Errorf("备份设置 %s 不是有效的 URL", field)
	}
	return nil
}

// validateBackupProxyAddr checks ui_state_v1.customProxyAddr, which source.ParseProxyURL
// accepts either as a bare "host:port" or as a full proxy URL. Only http/https/socks5(h) are
// allowed, the port must be a valid decimal, and no control character may appear. Full URLs
// are parsed directly with net/url.Parse so raw unescaped '%' IPv6 zone separators are
// rejected and percent-escaped zones are decoded identically to runtime.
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
	full := addr
	hostPort := addr
	if idx := strings.Index(addr, "://"); idx >= 0 {
		scheme := strings.ToLower(addr[:idx])
		switch scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			return errors.New("备份设置 customProxyAddr 使用了不支持的代理协议")
		}
		hostPort = addr[idx+3:]
	} else {
		full = "http://" + addr
	}
	// source.ParseProxyURL accepts an optional root slash ("http://proxy.example:8080/")
	// and drops it when dialing; a manual proxy URL saved with one must not block export or
	// restore. Any other path, query or fragment would be silently dropped by the proxy
	// dialer and can hide an unintended target.
	if strings.HasSuffix(hostPort, "/") {
		hostPort = strings.TrimSuffix(hostPort, "/")
		full = strings.TrimSuffix(full, "/")
	}
	if strings.ContainsAny(hostPort, "/?#") {
		return errors.New("备份设置 customProxyAddr 只能包含主机与端口")
	}
	if strings.ContainsRune(hostPort, '@') {
		// Credentials in the address are legal for a proxy URL, but the UI stores them in the
		// named-proxy table instead; an embedded pair would reach the dialer unseen.
		return errors.New("备份设置 customProxyAddr 不能包含用户名或口令")
	}
	u, err := url.Parse(full)
	if err != nil {
		if strings.Contains(err.Error(), "invalid port") {
			return errors.New("备份设置 customProxyAddr 端口无效")
		}
		return errors.New("备份设置 customProxyAddr 主机无效")
	}
	if strings.HasSuffix(u.Host, ":") {
		return errors.New("备份设置 customProxyAddr 端口无效")
	}
	if u.Host == "" || u.Hostname() == "" ||
		u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return errors.New("备份设置 customProxyAddr 主机无效")
	}
	if u.User != nil {
		return errors.New("备份设置 customProxyAddr 不能包含用户名或口令")
	}
	if _, err := validateUserProxyHost(u.Hostname()); err != nil {
		return errors.New("备份设置 customProxyAddr 主机无效")
	}
	if port := u.Port(); port != "" {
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
	case shortcutsSettingKey:
		return validateBackupShortcutsSetting(raw)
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
		return validateBackupEgressURL(field, value, false)
	case backupEPGEndpoint:
		return validateBackupEgressURL(field, value, true)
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

type backupShortcutActionMeta struct {
	scope      string
	defaultKey string
}

// backupShortcutActions mirrors defaultShortcutCatalog in package main so
// backup restore validates action IDs, reserved-key rules, and intra-scope
// uniqueness strictly without importing the UI package.
var backupShortcutActions = map[string]backupShortcutActionMeta{
	"main.toggle_sidebar":        {scope: "main", defaultKey: `cmd+\`},
	"main.open_settings":         {scope: "main", defaultKey: "cmd+,"},
	"main.open_quick_play":       {scope: "main", defaultKey: "cmd+l"},
	"main.focus_search":          {scope: "main", defaultKey: "cmd+f"},
	"main.tab_1":                 {scope: "main", defaultKey: "cmd+1"},
	"main.tab_2":                 {scope: "main", defaultKey: "cmd+2"},
	"main.tab_3":                 {scope: "main", defaultKey: "cmd+3"},
	"main.tab_4":                 {scope: "main", defaultKey: "cmd+4"},
	"main.refresh":               {scope: "main", defaultKey: "cmd+r"},
	"main.add_config":            {scope: "main", defaultKey: "cmd+n"},
	"main.open_browser":          {scope: "main", defaultKey: "cmd+b"},
	"main.open_split":            {scope: "main", defaultKey: "cmd+shift+m"},
	"player.play_pause":          {scope: "player", defaultKey: "space"},
	"player.prev_channel":        {scope: "player", defaultKey: "up"},
	"player.next_channel":        {scope: "player", defaultKey: "down"},
	"player.seek_backward":       {scope: "player", defaultKey: "left"},
	"player.seek_forward":        {scope: "player", defaultKey: "right"},
	"player.toggle_mute":         {scope: "player", defaultKey: "m"},
	"player.toggle_hud":          {scope: "player", defaultKey: "h"},
	"player.toggle_fullscreen":   {scope: "player", defaultKey: "f"},
	"player.volume_up":           {scope: "player", defaultKey: "="},
	"player.volume_down":         {scope: "player", defaultKey: "-"},
	"player.toggle_info":         {scope: "player", defaultKey: "i"},
	"player.toggle_epg":          {scope: "player", defaultKey: "e"},
	"player.toggle_channel_list": {scope: "player", defaultKey: "c"},
	"player.toggle_pip":          {scope: "player", defaultKey: "p"},
	"player.toggle_pin":          {scope: "player", defaultKey: "t"},
	"player.reconnect":           {scope: "player", defaultKey: "r"},
}

var backupShortcutKeyTokens = map[string]bool{
	"a": true, "b": true, "c": true, "d": true, "e": true, "f": true,
	"g": true, "h": true, "i": true, "j": true, "k": true, "l": true,
	"m": true, "n": true, "o": true, "p": true, "q": true, "r": true,
	"s": true, "t": true, "u": true, "v": true, "w": true, "x": true,
	"y": true, "z": true,
	"0": true, "1": true, "2": true, "3": true, "4": true,
	"5": true, "6": true, "7": true, "8": true, "9": true,
	"f1": true, "f2": true, "f3": true, "f4": true, "f5": true, "f6": true,
	"f7": true, "f8": true, "f9": true, "f10": true, "f11": true, "f12": true,
	"space": true, "up": true, "down": true, "left": true, "right": true,
	"home": true, "end": true, "pageup": true, "pagedown": true,
	"insert": true, "delete": true, "enter": true, "escape": true,
	"tab": true, "backspace": true,
	"-": true, "=": true, ",": true, ".": true, "/": true, ";": true,
	"'": true, "[": true, "]": true, `\`: true, "`": true,
}

// ValidateBackupShortcutsSetting validates the "shortcuts_v1" backup setting
// payload against the action allowlist, canonical binding syntax, reserved key
// guards, entry limit, control characters, and intra-scope uniqueness.
func ValidateBackupShortcutsSetting(raw string) error {
	return validateBackupShortcutsSetting(raw)
}

func validateBackupShortcutsSetting(raw string) error {
	trimmed := strings.TrimSpace(raw)
	switch trimmed {
	case "", "null":
		return nil
	}
	dec := jsontext.NewDecoder(strings.NewReader(raw))
	if dec.PeekKind() != jsontext.KindBeginObject {
		return fmt.Errorf("备份设置 %s 必须是 JSON 对象", shortcutsSettingKey)
	}
	_, _ = dec.ReadToken()
	overrides := make(map[string]string)
	count := 0
	for dec.PeekKind() != jsontext.KindEndObject {
		count++
		if count > maxBackupShortcuts {
			return fmt.Errorf("备份设置 %s 记录数量超过上限", shortcutsSettingKey)
		}
		nameTok, err := dec.ReadToken()
		if err != nil {
			return fmt.Errorf("备份设置 %s 包含无效的快捷键动作", shortcutsSettingKey)
		}
		actionID := nameTok.String()
		if hasControlChars(actionID) {
			return fmt.Errorf("备份设置 %s 包含控制字符", shortcutsSettingKey)
		}
		meta, known := backupShortcutActions[actionID]
		if !known {
			return fmt.Errorf("备份设置 %s 包含未知的快捷键动作", shortcutsSettingKey)
		}
		if _, dupKey := overrides[actionID]; dupKey {
			return fmt.Errorf("备份设置 %s 包含重复的快捷键动作", shortcutsSettingKey)
		}
		valTok, err := dec.ReadToken()
		if err != nil || valTok.Kind() != jsontext.KindString {
			return fmt.Errorf("备份设置 %s 的值必须是字符串", shortcutsSettingKey)
		}
		binding := valTok.String()
		if len(binding) > 64 || hasControlChars(binding) {
			return fmt.Errorf("备份设置 %s 包含无效的快捷键绑定", shortcutsSettingKey)
		}
		if err := validateCanonicalBackupShortcut(meta.scope, binding); err != nil {
			return err
		}
		overrides[actionID] = binding
	}
	if !finishBackupJSON(dec) {
		return fmt.Errorf("备份设置 %s 不是有效的 JSON 对象", shortcutsSettingKey)
	}
	// Check intra-scope duplicates across the resolved effective binding table
	// (defaults overlaid with overrides). Portable tokens compare exactly: on
	// macOS ⌃ and ⌘ are distinct modifiers, so "ctrl+f" and "cmd+f" are different
	// chords and a valid macOS layout must survive export and restore on every
	// OS. Windows/Linux, where Ctrl aliases Cmd, resolve such a pair safely when
	// the app loads the setting (shortcutRegistry.LoadOverridesJSON drops the
	// losing relocation), so the backup need not pre-collapse them.
	seenByScope := map[string]map[string]string{
		"main":   make(map[string]string),
		"player": make(map[string]string),
	}
	for actionID, meta := range backupShortcutActions {
		eff := meta.defaultKey
		if ov, ok := overrides[actionID]; ok {
			eff = ov
		}
		if eff == "" {
			continue
		}
		if _, dup := seenByScope[meta.scope][eff]; dup {
			return fmt.Errorf("备份设置 %s 在同一作用域内存在重复的快捷键绑定", shortcutsSettingKey)
		}
		seenByScope[meta.scope][eff] = actionID
	}
	return nil
}

func validateCanonicalBackupShortcut(scope, binding string) error {
	if binding == "" {
		return nil
	}
	if strings.ContainsAny(binding, " \t\r\n") {
		return fmt.Errorf("备份设置 %s 包含无效的快捷键绑定", shortcutsSettingKey)
	}
	parts := strings.Split(binding, "+")
	if len(parts) == 0 || len(parts) > 5 {
		return fmt.Errorf("备份设置 %s 包含无效的快捷键绑定", shortcutsSettingKey)
	}
	keyTok := parts[len(parts)-1]
	if !backupShortcutKeyTokens[keyTok] {
		return fmt.Errorf("备份设置 %s 包含无效的快捷键按键", shortcutsSettingKey)
	}
	lastRank := 0
	hasCmd := false
	hasCtrl := false
	mods := parts[:len(parts)-1]
	for _, mod := range mods {
		var rank int
		switch mod {
		case "cmd":
			rank = 1
			hasCmd = true
		case "ctrl":
			rank = 2
			hasCtrl = true
		case "alt":
			rank = 3
		case "shift":
			rank = 4
		default:
			return fmt.Errorf("备份设置 %s 包含无效的快捷键修饰键", shortcutsSettingKey)
		}
		if rank <= lastRank {
			return fmt.Errorf("备份设置 %s 的修饰键顺序不规范", shortcutsSettingKey)
		}
		lastRank = rank
	}
	if hasCmd && hasCtrl {
		return fmt.Errorf("备份设置 %s 不能同时包含 cmd 和 ctrl 修饰键", shortcutsSettingKey)
	}
	// Reserved key hijack protection.
	switch keyTok {
	case "escape", "enter", "tab", "backspace":
		return fmt.Errorf("备份设置 %s 不允许覆盖系统保留快捷键", shortcutsSettingKey)
	}
	if len(mods) == 1 && (mods[0] == "cmd" || mods[0] == "ctrl") {
		switch keyTok {
		case "q", "w", "c", "v", "x", "a", "z":
			return fmt.Errorf("备份设置 %s 不允许覆盖系统保留快捷键", shortcutsSettingKey)
		}
	}
	if scope == "player" {
		if len(mods) == 0 && len(keyTok) == 1 && keyTok[0] >= '0' && keyTok[0] <= '9' {
			return fmt.Errorf("备份设置 %s 不允许占用播放器数字切台键", shortcutsSettingKey)
		}
		// Keep in sync with IsReservedShortcut in package main.
		switch binding {
		case "s", "shift+r", "shift+h", "shift+v", "shift+c",
			"alt+=", "alt+-", "alt+0", "l", "[", "]", `\`:
			return fmt.Errorf("备份设置 %s 不允许占用播放器内置快捷键", shortcutsSettingKey)
		}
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
	// Older backups may include internal bookkeeping keys. Local bookkeeping
	// always wins, including during a replace restore.
	delete(settings, configRevSeqKey)
	delete(settings, headerKeyMigrationVersionKey)
	delete(settings, uiStateRevKey)
	delete(settings, checkpointIdentityMigrationKey)
	delete(settings, blockedLegacyProgressOwnersKey)
	// The WebDAV sync configuration is device-local. A backup can never carry it and can
	// never overwrite the local value, whatever keys an old or hand-edited payload holds.
	delete(settings, WebDAVLocalSettingKey)
	scrubLegacyDeviceLocalUIState(settings)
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
	if raw, ok := settings[uiStateSettingKey]; ok && strings.TrimSpace(raw) != "" {
		var fields map[string]jsontext.Value
		if err := jsonv2.Unmarshal([]byte(raw), &fields); err != nil {
			return nil, nil, err
		}
		if value := fields["playbackVolume"]; value.Kind() == jsontext.KindNumber {
			volume, _ := strconv.ParseFloat(value.String(), 64) // validated above
			ceiling := 1.0
			if fields["allowVolumeBoost"].Kind() == jsontext.KindTrue {
				ceiling = 2
			}
			if clamped := min(ceiling, max(0, volume)); clamped != volume {
				fields["playbackVolume"] = jsontext.Value(strconv.FormatFloat(clamped, 'g', -1, 64))
				data, err := jsonv2.Marshal(fields, jsonv2.Deterministic(true))
				if err != nil {
					return nil, nil, err
				}
				settings[uiStateSettingKey] = string(data)
			}
		}
	}
	return settings, keys, nil
}

func parseAndValidateBackup(raw []byte) (*preparedBackup, error) {
	return parseAndValidateBackupMode(raw, false)
}

func parseAndValidateBackupMode(raw []byte, inspectOnly bool) (*preparedBackup, error) {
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
		"blockedLegacyProgressOwners",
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
		case "settings", "blockedLegacyProgressOwners":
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

	// Decode each non-config section straight from its validated top-level slice instead of
	// unmarshaling the whole — often multi-megabyte — backup a second time. UnmarshalNoCopy lets
	// the decoded strings view those slices while ImportBackup consumes the prepared payload.
	// Configs are decoded incrementally below so large multi-config backups only materialize one
	// config's channel maps at a time.
	payload := &BackupPayload{}
	for _, section := range []struct {
		name string
		dest any
	}{
		{"version", &payload.Version},
		{"exportedAt", &payload.ExportedAt},
		{"favorites", &payload.Favorites},
		{"userProxies", &payload.UserProxies},
		{"fusionCalibrations", &payload.FusionCalibrations},
		{"recentlyPlayed", &payload.RecentlyPlayed},
		{"playbackProgress", &payload.PlaybackProgress},
		{"browserBookmarks", &payload.BrowserBookmarks},
		{"checkpointIdentityVersion", &payload.CheckpointIdentityVersion},
		{"blockedLegacyProgressOwners", &payload.BlockedLegacyProgressOwners},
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
	// checkpointIdentityVersion names the playback_progress ID generation that produced the
	// exported checkpoints. 0 is the historical "field absent" value and anything up to the
	// current generation is understood; a newer generation cannot be re-keyed correctly, and
	// accepting it would record the checkpoint migration as complete for rows this build never
	// interpreted. Reject it here, before ImportBackup starts its transaction.
	if payload.CheckpointIdentityVersion < 0 || payload.CheckpointIdentityVersion > checkpointIdentityVersion {
		return nil, fmt.Errorf("不支持的检查点标识版本：%d（当前支持 0..%d）", payload.CheckpointIdentityVersion, checkpointIdentityVersion)
	}
	blockedOwners, err := validateBackupBlockedLegacyProgressOwners(payload.BlockedLegacyProgressOwners)
	if err != nil {
		return nil, err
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
		// Accept every type the runtime supports; importing an HTTPS or SOCKS5H entry must
		// not fail (or silently degrade the route) just because older code only knew two.
		switch p.Type {
		case "HTTP", "HTTPS", "SOCKS5", "SOCKS5H":
		default:
			return nil, fmt.Errorf("备份代理 userProxies[%d] 类型无效", i)
		}
		host, err := validateUserProxyHost(p.Host)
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

	// For pre-v2 backups that actually carry network playback progress, build a compact
	// legacy->current ownership index incrementally while streaming each config, instead of
	// retaining decoded channel slices across configs or cloning a second snapshot catalog.
	var legacyProgressIDs map[string]struct{}
	var incomingProgressScan *progressOwnerScan
	if !inspectOnly && payload.CheckpointIdentityVersion < checkpointIdentityVersion && len(payload.PlaybackProgress) > 0 {
		for _, prog := range payload.PlaybackProgress {
			kind := strings.TrimSpace(prog.Kind)
			if (kind == "" || kind == "network") && strings.TrimSpace(prog.ID) != "" {
				if legacyProgressIDs == nil {
					legacyProgressIDs = make(map[string]struct{})
				}
				legacyProgressIDs[prog.ID] = struct{}{}
			}
		}
		if len(legacyProgressIDs) > 0 {
			incomingProgressScan = newProgressOwnerScan()
		}
	}

	// Stream-decode, validate, and prepare configs one element at a time (normalizing channel
	// keys and EntryIDs) so multi-config backups never hold all decoded channel maps at once.
	rawConfigs := bytes.TrimSpace(topLevel["configs"])
	cfgDec := jsontext.NewDecoder(bytes.NewBuffer(rawConfigs))
	tok, err := cfgDec.ReadToken()
	if err != nil || tok.Kind() != jsontext.KindBeginArray {
		return nil, fmt.Errorf("备份 JSON 解析失败：字段 %q 无效", "configs")
	}
	configAllowsLocal := make(map[string]bool)
	var configs []*PreparedConfigSave
	if !inspectOnly {
		configs = make([]*PreparedConfigSave, 0)
	}
	configCount := 0
	budget := &backupChannelBudget{}
	for i := 0; cfgDec.PeekKind() != jsontext.KindEndArray; i++ {
		start := cfgDec.InputOffset()
		if err := cfgDec.SkipValue(); err != nil {
			return nil, fmt.Errorf("备份 JSON 解析失败：字段 %q 无效", "configs")
		}
		elemRaw := bytes.TrimLeft(rawConfigs[start:cfgDec.InputOffset()], " \t\r\n,")
		var cfg *model.Config
		if err := json.UnmarshalNoCopy(elemRaw, &cfg); err != nil {
			return nil, fmt.Errorf("备份 JSON 解析失败：字段 %q 无效", "configs")
		}
		if cfg == nil {
			return nil, fmt.Errorf("备份配置 configs[%d] 不能为空", i)
		}
		allowLocal, err := validateBackupConfigMetadata(cfg, i, configAllowsLocal)
		if err != nil {
			return nil, err
		}
		origCreatedAt := cfg.CreatedAt
		origUpdatedAt := cfg.UpdatedAt
		var preNormTotal int
		for j := range cfg.Channels {
			if err := validateBackupChannel(cfg.Channels[j], allowLocal, budget, 0); err != nil {
				return nil, fmt.Errorf("备份配置 configs[%d].channels[%d] 无效：%w", i, j, err)
			}
			preNormTotal += channelSnapshotBytes(cfg.Channels[j])
		}
		if len(cfg.LastPlay) != 0 {
			if err := validateBackupChannel(cfg.LastPlay, allowLocal, budget, 0); err != nil {
				return nil, fmt.Errorf("备份配置 configs[%d].lastPlay 无效：%w", i, err)
			}
		}
		if cfg.ID == "" {
			cfg.ID = NewID("cfg")
		}
		// Normalize channel keys and EntryIDs BEFORE charging the final byte budget so
		// restore and export enforce the exact same byte cap on the persisted records.
		cfg.NormalizeDefaults()
		var postNormTotal int
		for j := range cfg.Channels {
			ch := cfg.Channels[j]
			if len(ch) > maxBackupRouteKeys {
				return nil, fmt.Errorf("备份配置 configs[%d].channels[%d] 无效：备份频道字段数量超过上限", i, j)
			}
			if len(ch[model.KeyChannelKey]) > maxBackupStringLen || len(ch[model.KeyEntryID]) > maxBackupStringLen {
				return nil, fmt.Errorf("备份配置 configs[%d].channels[%d] 无效：备份字符串过长（最大 %d 字节）", i, j, maxBackupStringLen)
			}
			postNormTotal += channelSnapshotBytes(ch)
		}
		if err := budget.chargeBytes(postNormTotal - preNormTotal); err != nil {
			return nil, fmt.Errorf("备份配置 configs[%d] 无效：%w", i, err)
		}
		configCount++
		if inspectOnly {
			continue
		}
		if incomingProgressScan != nil {
			for _, ch := range cfg.Channels {
				incomingProgressScan.noteSnapshotForIDs(source.SnapshotChannelWithSource(ch, cfg), legacyProgressIDs)
			}
			if len(cfg.LastPlay) > 0 {
				incomingProgressScan.noteSnapshotForIDs(source.SnapshotChannelWithSource(cfg.LastPlay, cfg), legacyProgressIDs)
			}
		}
		p, err := PrepareConfigSaveNormalized(cfg)
		if err != nil {
			return nil, fmt.Errorf("预处理备份配置 configs[%d] 失败：%w", i, err)
		}
		if !origCreatedAt.IsZero() {
			p.Config.CreatedAt = origCreatedAt
		}
		if !origUpdatedAt.IsZero() {
			p.Config.UpdatedAt = origUpdatedAt
		}
		// Release decoded channel maps once channelsJSON is serialized so peak restore
		// memory stays bounded to one config at a time for both current and legacy backups.
		p.Config.Channels = nil
		configs = append(configs, p)
	}
	if !finishBackupJSON(cfgDec) {
		return nil, fmt.Errorf("备份 JSON 解析失败：字段 %q 无效", "configs")
	}

	favorites, err := prepareBackupFavorites(payload.Favorites, budget, incomingProgressScan, legacyProgressIDs, inspectOnly)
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
	// When a pre-v2 backup carries network playback progress, keep only relevant pre-dedup
	// snapshots so a dropped row can still identify a legacy checkpoint on Replace.
	recentIndexByKey := make(map[string]int, len(payload.RecentlyPlayed))
	recentlyPlayed := make([]preparedRecentlyPlay, 0, len(payload.RecentlyPlayed))
	var historySnapshots []model.Channel
	for i, rec := range payload.RecentlyPlayed {
		configID := strings.TrimSpace(rec.ConfigID)
		allowLocal := configID == "" || configAllowsLocal[configID]
		if !allowLocal && configCount == 0 {
			// A selective export with Configs deselected omits configs while
			// preserving each recently-played row's owning config ID. Still enforce
			// channelAllowsLocal and local-media URL rules here, and verify against
			// destination configs inside ImportBackupSelected.
			allowLocal = true
		}
		if err := validateBackupChannel(rec.Channel, allowLocal, budget, 0); err != nil {
			return nil, fmt.Errorf("备份播放历史 recentlyPlayed[%d] 无效：%w", i, err)
		}
		requiresLocal := false
		if !inspectOnly && allowLocal && configID != "" {
			requiresLocal = validateBackupChannel(rec.Channel, false, &backupChannelBudget{}, 0) != nil
		}
		preBytes := channelSnapshotBytes(rec.Channel)
		canonicalKey := rec.Channel.RecomputeKey()
		if len(rec.Channel) > maxBackupRouteKeys {
			return nil, fmt.Errorf("备份播放历史 recentlyPlayed[%d] 无效：备份频道字段数量超过上限", i)
		}
		if len(canonicalKey) > maxBackupStringLen {
			return nil, fmt.Errorf("备份播放历史 recentlyPlayed[%d] 无效：备份字符串过长（最大 %d 字节）", i, maxBackupStringLen)
		}
		if err := budget.chargeBytes(channelSnapshotBytes(rec.Channel) - preBytes); err != nil {
			return nil, fmt.Errorf("备份播放历史 recentlyPlayed[%d] 无效：%w", i, err)
		}
		var chJSON string
		if !inspectOnly {
			if incomingProgressScan != nil && incomingProgressScan.noteSnapshotForIDs(rec.Channel, legacyProgressIDs) {
				historySnapshots = append(historySnapshots, rec.Channel.Clone())
			}
			data, err := json.Marshal(rec.Channel)
			if err != nil {
				return nil, fmt.Errorf("序列化备份播放历史 recentlyPlayed[%d] 失败：%w", i, err)
			}
			chJSON = string(data)
		}
		// Keep missing/zero/non-positive playedAt at 0 instead of substituting time.Now():
		// an undated row must never beat a dated local play on Merge or advance on repeated pulls.
		var playedAt int64
		if !rec.PlayedAt.IsZero() {
			if unix := rec.PlayedAt.Unix(); unix > 0 {
				playedAt = unix
			}
		}
		pr := preparedRecentlyPlay{
			key:           canonicalKey,
			configID:      configID,
			chJSON:        chJSON,
			seq:           rec.Seq,
			playedAt:      playedAt,
			requiresLocal: requiresLocal,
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
		// A request-header fingerprint can end in an empty header value, so a legitimate ID may
		// have a significant trailing space (for example "net:...\x00hdr:x-token: "). Reject
		// blank IDs, but keep the original bytes: SavePlaybackProgress, GetPlaybackProgress,
		// deduplication and SQLite storage all use the ID verbatim, and trimming it here would
		// make the restored checkpoint unreachable under its saved ID.
		if strings.TrimSpace(prog.ID) == "" {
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
	// Ownership may only describe a legacy address the backup itself carries as a network
	// checkpoint; validate against the deduplicated set, before ImportBackup opens a transaction.
	if err := validateBackupBlockedLegacyOwnersAgainstProgress(blockedOwners, playbackProgress); err != nil {
		return nil, err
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

	if !inspectOnly {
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
	}

	return &preparedBackup{
		configCount:                 configCount,
		configs:                     configs,
		favorites:                   favorites,
		proxies:                     proxies,
		settingKeys:                 settingKeys,
		settings:                    settings,
		calibrations:                calibrations,
		recentlyPlayed:              recentlyPlayed,
		playbackProgress:            playbackProgress,
		bookmarks:                   bookmarks,
		checkpointIdentityVersion:   payload.CheckpointIdentityVersion,
		incomingProgress:            buildIncomingProgressResolution(incomingProgressScan),
		historySnapshots:            historySnapshots,
		blockedLegacyProgressOwners: blockedOwners,
	}, nil
}

// prepareBackupFavorites can update the channel maps owned by the decoded payload.
func prepareBackupFavorites(
	input []model.Favorite,
	budget *backupChannelBudget,
	legacyScan *progressOwnerScan,
	legacyProgressIDs map[string]struct{},
	inspectOnly bool,
) ([]preparedFavorite, error) {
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
		preBytes := channelSnapshotBytes(ch)
		canonicalKey := ch.RecomputeKey()
		ch[model.KeyEntryID] = canonicalKey
		if len(ch) > maxBackupRouteKeys {
			return nil, fmt.Errorf("备份收藏 favorites[%d] 无效：备份频道字段数量超过上限", i)
		}
		if len(canonicalKey) > maxBackupStringLen {
			return nil, fmt.Errorf("备份收藏 favorites[%d] 无效：备份字符串过长（最大 %d 字节）", i, maxBackupStringLen)
		}
		if err := budget.chargeBytes(channelSnapshotBytes(ch) - preBytes); err != nil {
			return nil, fmt.Errorf("备份收藏 favorites[%d] 无效：%w", i, err)
		}
		if legacyScan != nil {
			legacyScan.noteSnapshotForIDs(ch, legacyProgressIDs)
		}
		// Deterministic sorted-key JSON gives identical snapshots the same fingerprint without reflection.
		data := marshalChannelDeterministic(ch)
		var chJSON string
		var savedCh model.Channel
		if !inspectOnly {
			chJSON = string(data)
			savedCh = ch
		}
		createdAt := fav.CreatedAt.Unix()
		if fav.CreatedAt.IsZero() {
			createdAt = time.Now().Unix()
		}
		item := candidate{
			preparedFavorite: preparedFavorite{
				key: fav.Key, canonicalKey: canonicalKey, chJSON: chJSON, channel: savedCh,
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
	if hasControlChars(raw) || strings.ContainsRune(raw, '\\') {
		return false
	}
	trimmed := strings.TrimSpace(raw)
	return trimmed == "" || isFastValidASCIIHTTPURL(trimmed) || m3u.IsValidHTTPURL(trimmed)
}

func isValidBackupStreamAddr(addr string) bool {
	return isFastValidASCIIHTTPURL(addr) || (m3u.IsSupportedStreamURL(addr) && !strings.ContainsRune(addr, '\\'))
}

// isFastValidASCIIHTTPURL validates common plain ASCII http(s)://host[:port][/...] URLs in one
// pass with zero heap allocations. Whenever any uncommon character (userinfo '@', IPv6 brackets,
// non-ASCII bytes, percent-escapes in authority, or non-http(s) scheme) appears, it returns false
// so callers fall back to net/url-based m3u.IsValidHTTPURL / m3u.IsSupportedStreamURL.
func isFastValidASCIIHTTPURL(s string) bool {
	var schemeEnd int
	if len(s) > 8 && (s[:8] == "https://" || strings.EqualFold(s[:8], "https://")) {
		schemeEnd = 8
	} else if len(s) > 7 && (s[:7] == "http://" || strings.EqualFold(s[:7], "http://")) {
		schemeEnd = 7
	} else {
		return false
	}
	pathStart := len(s)
	for i := schemeEnd; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f || c == '\\' {
			return false
		}
		if c == '/' || c == '?' || c == '#' {
			pathStart = i
			break
		}
	}
	auth := s[schemeEnd:pathStart]
	if auth == "" {
		return false
	}
	host := auth
	if colon := strings.IndexByte(auth, ':'); colon >= 0 {
		host = auth[:colon]
		port := auth[colon+1:]
		if host == "" || port == "" || len(port) > 5 {
			return false
		}
		n := 0
		for i := 0; i < len(port); i++ {
			d := port[i]
			if d < '0' || d > '9' {
				return false
			}
			n = n*10 + int(d-'0')
		}
		if n <= 0 || n > 65535 {
			return false
		}
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_') {
			return false
		}
	}
	for i := pathStart; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f || c == '\\' {
			return false
		}
		if c == '%' {
			if i+2 >= len(s) || !isBackupHexByte(s[i+1]) || !isBackupHexByte(s[i+2]) {
				return false
			}
			i += 2
		}
	}
	return true
}

func validateBackupConfigMetadata(cfg *model.Config, idx int, configAllowsLocal map[string]bool) (bool, error) {
	if strings.TrimSpace(cfg.Title) == "" {
		return false, fmt.Errorf("备份配置 configs[%d] 缺少标题", idx)
	}
	if !isValidConfigType(cfg.Type) {
		return false, fmt.Errorf("备份配置 configs[%d] 类型无效", idx)
	}
	allowLocal := backupConfigAllowsLocal(cfg.Type, cfg.RemoteURL)
	cfg.ID = strings.TrimSpace(cfg.ID)
	if cfg.ID != "" {
		if _, dup := configAllowsLocal[cfg.ID]; dup {
			return false, fmt.Errorf("备份配置 configs[%d] 存在重复 ID", idx)
		}
		configAllowsLocal[cfg.ID] = allowLocal
	}
	cfg.Title = strings.TrimSpace(cfg.Title)
	cfg.ProxyID = strings.TrimSpace(cfg.ProxyID)
	switch cfg.Type {
	case model.ConfigTypeRemote, model.ConfigTypeXtream, model.ConfigTypeStalker:
		if !isOptionalBackupHTTPURL(cfg.RemoteURL) {
			return false, fmt.Errorf("备份配置 configs[%d] 的订阅地址无效", idx)
		}
	case model.ConfigTypeLocal, model.ConfigTypeBlank:
		if !allowLocal && !isOptionalBackupHTTPURL(cfg.RemoteURL) {
			return false, fmt.Errorf("备份配置 configs[%d] 的订阅地址无效", idx)
		}
	default:
		if !isOptionalBackupHTTPURL(cfg.RemoteURL) {
			return false, fmt.Errorf("备份配置 configs[%d] 的订阅地址无效", idx)
		}
	}
	if err := validateBackupChannelCatchupSource(cfg.CatchupSource, allowLocal); err != nil {
		return false, fmt.Errorf("备份配置 configs[%d] 的回看地址无效：%w", idx, err)
	}
	if err := validateBackupConfigHeaders(cfg.Headers); err != nil {
		return false, fmt.Errorf("备份配置 configs[%d] 的请求头无效：%w", idx, err)
	}
	if !isBackupGuideReference(cfg.EPGURL) {
		return false, fmt.Errorf("备份配置 configs[%d] 的 EPG 地址无效", idx)
	}
	for _, rawURL := range cfg.URLTvgs {
		if !isBackupGuideReference(rawURL) {
			return false, fmt.Errorf("备份配置 configs[%d] 的 EPG 地址无效", idx)
		}
	}
	return allowLocal, nil
}

func internChannelFieldKey(s string) string {
	switch s {
	case model.KeyName:
		return model.KeyName
	case model.KeyURL:
		return model.KeyURL
	case model.KeyTvgID:
		return model.KeyTvgID
	case model.KeyTvgName:
		return model.KeyTvgName
	case model.KeyTvgLogo:
		return model.KeyTvgLogo
	case model.KeyGroupTitle:
		return model.KeyGroupTitle
	case model.KeyChannelKey:
		return model.KeyChannelKey
	case model.KeyEntryID:
		return model.KeyEntryID
	case model.KeyHTTPHeader:
		return model.KeyHTTPHeader
	case "http-user-agent":
		return "http-user-agent"
	case "http-referrer":
		return "http-referrer"
	case model.KeyCatchup:
		return model.KeyCatchup
	case model.KeyCatchupSource:
		return model.KeyCatchupSource
	case model.KeySubChannels:
		return model.KeySubChannels
	case model.KeyMergeSourceID:
		return model.KeyMergeSourceID
	case model.KeySourceProxyID:
		return model.KeySourceProxyID
	}
	return strings.Clone(s)
}

func readStreamedChannelInto(dec *jsontext.Decoder, dst model.Channel) (model.Channel, bool, error) {
	tok, err := dec.ReadToken()
	if err != nil {
		return nil, false, err
	}
	switch tok.Kind() {
	case jsontext.KindNull:
		return nil, false, nil
	case jsontext.KindBeginObject:
	default:
		return nil, false, errors.New("expected channel object")
	}
	clear(dst)
	for dec.PeekKind() != jsontext.KindEndObject {
		kTok, err := dec.ReadToken()
		if err != nil || kTok.Kind() != jsontext.KindString {
			return nil, false, errors.New("invalid channel key")
		}
		key := internChannelFieldKey(kTok.String())
		vTok, err := dec.ReadToken()
		if err != nil {
			return nil, false, err
		}
		switch vTok.Kind() {
		case jsontext.KindString:
			dst[key] = strings.Clone(vTok.String())
		case jsontext.KindNull:
			dst[key] = ""
		default:
			return nil, false, errors.New("invalid channel value")
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, false, err
	}
	return dst, true, nil
}

func writeStreamedChannelDeterministic(enc *jsontext.Encoder, ch model.Channel) error {
	if ch == nil {
		return enc.WriteToken(jsontext.Null)
	}
	var stackKeys [16]string
	var keys []string
	if len(ch) <= len(stackKeys) {
		keys = stackKeys[:0]
	} else {
		keys = make([]string, 0, len(ch))
	}
	for k := range ch {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	for _, k := range keys {
		if err := enc.WriteToken(jsontext.String(k)); err != nil {
			return err
		}
		if err := enc.WriteToken(jsontext.String(ch[k])); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndObject)
}

func marshalChannelDeterministic(ch model.Channel) []byte {
	var stackKeys [16]string
	var keys []string
	if len(ch) <= len(stackKeys) {
		keys = stackKeys[:0]
	} else {
		keys = make([]string, 0, len(ch))
	}
	size := 2
	for k, v := range ch {
		keys = append(keys, k)
		size += len(k) + len(v) + 8
	}
	slices.Sort(keys)
	var buf bytes.Buffer
	buf.Grow(size)
	enc := jsontext.NewEncoder(&buf, stdjson.DefaultOptionsV1())
	_ = enc.WriteToken(jsontext.BeginObject)
	for _, k := range keys {
		_ = enc.WriteToken(jsontext.String(k))
		_ = enc.WriteToken(jsontext.String(ch[k]))
	}
	_ = enc.WriteToken(jsontext.EndObject)
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out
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

// checkBackupConfigHeader validates one config request header exactly as a
// restore does, so export can drop the entries restore would refuse.
func checkBackupConfigHeader(name, value string) error {
	if hasControlChars(name) || hasControlChars(value) ||
		!httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
		return errors.New("请求头名称或值格式无效")
	}
	switch strings.ToLower(name) {
	case "host":
		if !source.IsValidHostHeaderValue(value) {
			return errors.New("Host 请求头格式无效")
		}
	case "content-length", "transfer-encoding", "connection", "keep-alive", "proxy-connection", "te", "trailer", "upgrade":
		return errors.New("包含禁止自定义的请求头")
	}
	return nil
}

func validateBackupConfigHeaders(headers map[string]string) error {
	if len(headers) > maxBackupRouteKeys {
		return errors.New("请求头数量超过上限")
	}
	for name, value := range headers {
		if err := checkBackupConfigHeader(name, value); err != nil {
			return err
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
	if budget.count >= maxBackupTotalChannels {
		return fmt.Errorf("备份频道数量超过上限（最大 %d）", maxBackupTotalChannels)
	}
	if len(ch) > maxBackupRouteKeys {
		return errors.New("备份频道字段数量超过上限")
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
		if addr != "" && !isValidBackupStreamAddr(addr) &&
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
	if err := walkBackupRoutes(ch, depth, false, func(route model.Channel, depth int) error {
		return validateBackupChannel(route, allowLocal, budget, depth)
	}); err != nil {
		return err
	}
	return budget.charge(channelSnapshotBytes(ch))
}

func walkBackupRoutes(ch model.Channel, depth int, exporting bool, visit func(model.Channel, int) error) error {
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
		route, err := readBackupRoute(dec, exporting)
		if err != nil {
			return err
		}
		logo, subs := route[model.KeyTvgLogo], route[model.KeySubChannels]
		var beforeBytes int
		if exporting {
			beforeBytes = channelSnapshotBytes(route)
		}
		if err := visit(route, depth+1); err != nil {
			return err
		}
		if logo != route[model.KeyTvgLogo] || subs != route[model.KeySubChannels] ||
			(exporting && beforeBytes != channelSnapshotBytes(route)) {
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

var backupCatchupValidationStart = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// expandBackupCatchupTemplateForValidation expands recognized catch-up placeholders
// using the same URL-escaping expander playback uses, so spaces inside formatter
// placeholders (e.g. "{utc:%Y-%m-%d %H:%M:%S}") validate cleanly while spaces
// outside placeholders or inside unrecognized tokens are still rejected.
func expandBackupCatchupTemplateForValidation(template string) string {
	return m3u.ExpandCatchupURL(template, backupCatchupValidationStart, backupCatchupValidationStart.Add(time.Hour))
}

var backupCatchupValidationBase, _ = url.Parse("https://example.invalid/live/channel.m3u8")

func backupCatchupAuthorityHasStaticHostPort(rawAfterSlashes string) bool {
	authority := rawAfterSlashes
	if idx := strings.IndexAny(authority, "/?#"); idx >= 0 {
		authority = authority[:idx]
	}
	if authority == "" {
		return false
	}
	return !strings.ContainsAny(authority, "{}$ \t\r\n")
}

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
		if !backupCatchupAuthorityHasStaticHostPort(template[2:]) {
			return fmt.Errorf("频道 %s 的地址无效", key)
		}
		if !m3u.IsValidHTTPURL(expandBackupCatchupTemplateForValidation("https:" + template)) {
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
		if !backupCatchupAuthorityHasStaticHostPort(template[i+3:]) {
			return fmt.Errorf("频道 %s 的地址无效", key)
		}
		if !m3u.IsSupportedStreamURL(expandBackupCatchupTemplateForValidation(template)) {
			return fmt.Errorf("频道 %s 的地址无效", key)
		}
		return nil
	}
	// Everything else is appended to or resolved against the channel's own stream URL.
	// Validate both raw path-safety invariants and the expanded URL under playback's
	// append/resolve rules so literal spaces outside placeholders or malformed relative
	// references are rejected while spaces inside recognized placeholders still pass.
	if hasPathTraversal(template) {
		return fmt.Errorf("频道 %s 的地址无效", key)
	}
	if isBackupUnixAbsolutePath(template) && !allowLocal {
		return fmt.Errorf("频道 %s 不能指向本地路径", key)
	}
	expanded := strings.TrimSpace(expandBackupCatchupTemplateForValidation(template))
	if expanded == "" || strings.ContainsRune(expanded, '\\') || strings.ContainsAny(expanded, " \t\r\n") || hasPathTraversal(expanded) {
		return fmt.Errorf("频道 %s 的地址无效", key)
	}
	if isBackupUnixAbsolutePath(expanded) && !allowLocal {
		return fmt.Errorf("频道 %s 不能指向本地路径", key)
	}
	var resolved string
	if strings.HasPrefix(expanded, "?") || strings.HasPrefix(expanded, "&") {
		if strings.HasPrefix(expanded, "&") {
			resolved = backupCatchupValidationBase.String() + "?" + strings.TrimPrefix(expanded, "&")
		} else {
			resolved = backupCatchupValidationBase.String() + expanded
		}
	} else {
		ref, err := url.Parse(expanded)
		if err != nil || ref.IsAbs() {
			return fmt.Errorf("频道 %s 的地址无效", key)
		}
		resolved = backupCatchupValidationBase.ResolveReference(ref).String()
	}
	if !m3u.IsValidHTTPURL(resolved) {
		return fmt.Errorf("频道 %s 的地址无效", key)
	}
	if parsed, err := url.Parse(resolved); err != nil || !hasValidPercentEscapes(parsed.RawQuery) {
		return fmt.Errorf("频道 %s 的地址无效", key)
	}
	return nil
}

func hasValidPercentEscapes(s string) bool {
	isHex := func(b byte) bool {
		return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '%' {
			if i+2 >= len(s) || !isHex(s[i+1]) || !isHex(s[i+2]) {
				return false
			}
			i += 2
		}
	}
	return true
}

func validateRecentlyPlayedLocalConfigsTx(tx *sql.Tx, rows []preparedRecentlyPlay) error {
	checked := make(map[string]bool)
	for i, rec := range rows {
		if !rec.requiresLocal || rec.configID == "" {
			continue
		}
		allowed, seen := checked[rec.configID]
		if !seen {
			var kind model.ConfigType
			var remoteURL string
			err := tx.QueryRow(`SELECT config_type, remote_url FROM configs WHERE id = ?`, rec.configID).Scan(&kind, &remoteURL)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("备份播放历史 recentlyPlayed[%d] 引用的本地配置 %q 不存在，请先导入对应配置", i, rec.configID)
			} else if err != nil {
				return fmt.Errorf("validate recently played config %q: %w", rec.configID, err)
			} else {
				allowed = backupConfigAllowsLocal(kind, remoteURL)
			}
			checked[rec.configID] = allowed
		}
		if !allowed {
			return fmt.Errorf("备份播放历史 recentlyPlayed[%d] 关联的非本地配置不允许本地媒体地址", i)
		}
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

// isAppManagedCustomLogoPath recognizes artwork written by the app's channel
// logo importer: <UserConfigDir>/kankan/logos/<stem>.png, with either path
// separator. Provider snapshots may reference such a file after the user picked
// a custom logo, but it only exists on this machine. Export omits it instead of
// failing validation on a path that could never resolve after a restore, while
// every other local path still fails the provider logo policy.
func isAppManagedCustomLogoPath(raw string) bool {
	logo := strings.TrimSpace(raw)
	if logo == "" || hasControlChars(logo) {
		return false
	}
	p := strings.ReplaceAll(logo, `\`, "/")
	// Absolute POSIX/UNC paths, or a Windows drive path. A drive-relative
	// spelling (C:foo) is not a path the importer can produce.
	if !path.IsAbs(p) && !(len(p) >= 3 && p[1] == ':' && p[2] == '/') {
		return false
	}
	p = path.Clean(p)
	base := path.Base(p)
	ext := path.Ext(base)
	if base == "." || base == ".." || !strings.EqualFold(ext, ".png") || len(base) == len(ext) {
		return false
	}
	dir := path.Dir(p)
	return strings.EqualFold(path.Base(dir), "logos") &&
		strings.EqualFold(path.Base(path.Dir(dir)), "kankan")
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
	if !isFastValidASCIIHTTPURL(logo) && !m3u.IsValidHTTPURL(logo) {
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
	// The proxy dialer accepts one optional root slash ("http://proxy.example:8080/") and drops
	// it when dialing. A Quick Play proxy saved with one must not block export or restore. Any
	// other path, query or fragment would be silently dropped, so it stays rejected.
	hostPort = strings.TrimSuffix(hostPort, "/")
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
	u, err := url.Parse(scheme + "://" + hostPort)
	if err != nil || u.Host == "" || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") ||
		u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return fmt.Errorf("频道 %s 的代理地址无效", key)
	}
	if strings.ContainsRune(hostPort, '@') {
		if u.User == nil {
			return fmt.Errorf("频道 %s 的代理地址无效", key)
		}
		credential, _ := u.User.Password()
		if hasControlChars(u.User.Username()) || hasControlChars(credential) {
			return fmt.Errorf("频道 %s 包含控制字符", key)
		}
	}
	if _, err := validateUserProxyHost(u.Hostname()); err != nil {
		return fmt.Errorf("频道 %s 的主机地址无效", key)
	}
	if port := u.Port(); port != "" {
		if _, err := validateUserProxyPort(port); err != nil {
			return fmt.Errorf("频道 %s 的代理端口无效", key)
		}
	}
	return nil
}

func readBackupRoute(dec *jsontext.Decoder, exporting bool) (model.Channel, error) {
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
		if len(key) > maxBackupSettingKeyLen && !exporting {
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
		// Export must still decode oversized optional route values so that
		// sanitizeExportedChannel can drop or truncate them; an untrusted
		// import enforces the hard field limit right here.
		if len(value) > limit && !exporting {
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

func writeEmptyBackupArray(enc *jsontext.Encoder) error {
	if err := enc.WriteToken(jsontext.BeginArray); err != nil {
		return err
	}
	return enc.WriteToken(jsontext.EndArray)
}

func writeBackupConfigs(q sqlQueryer, enc *jsontext.Encoder, budget *backupChannelBudget) error {
	// Fetch config IDs in export order first so SQLite never buffers multi-megabyte
	// channels_json blobs inside an in-memory ORDER BY sorter (PRAGMA temp_store=MEMORY).
	idRows, err := q.Query(`SELECT id FROM configs ORDER BY seq ASC, created_at ASC, id ASC`)
	if err != nil {
		return err
	}
	var ids []string
	for idRows.Next() {
		if len(ids) >= maxBackupConfigs {
			_ = idRows.Close()
			return fmt.Errorf("备份配置数量超过上限（最大 %d）", maxBackupConfigs)
		}
		var id string
		if err := idRows.Scan(&id); err != nil {
			_ = idRows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := idRows.Err(); err != nil {
		_ = idRows.Close()
		return err
	}
	if err := idRows.Close(); err != nil {
		return err
	}

	const rowQuery = configFullSelect + ` WHERE configs.id = ?;`
	if err := enc.WriteToken(jsontext.BeginArray); err != nil {
		return err
	}
	seenConfigIDs := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		rows, err := q.Query(rowQuery, id)
		if err != nil {
			return err
		}
		var cfg *model.Config
		var raw []byte
		var scanErr error
		if rows.Next() {
			cfg, scanErr = scanConfigRow(rows, true, &raw)
		}
		if err := rows.Err(); err != nil && scanErr == nil {
			scanErr = err
		}
		if err := rows.Close(); err != nil && scanErr == nil {
			scanErr = err
		}
		if scanErr != nil {
			return scanErr
		}
		if cfg == nil {
			continue
		}
		if err := writeBackupConfig(enc, cfg, raw, budget, seenConfigIDs); err != nil {
			return fmt.Errorf("export config %s: %w", cfg.ID, err)
		}
	}
	return enc.WriteToken(jsontext.EndArray)
}

// Aggregate configs do not fetch a subscription URL. Drop invalid legacy
// values at the save and export boundaries so they cannot block a backup.
func clearInvalidAggregateRemoteURL(cfg *model.Config) {
	switch cfg.Type {
	case model.ConfigTypeMerge, model.ConfigTypeLike, model.ConfigTypeAll:
		if !isOptionalBackupHTTPURL(cfg.RemoteURL) {
			cfg.RemoteURL = ""
		}
	}
}

// clearInvalidExportedCatchupSource drops a stored config-level catch-up
// template that strict restore validation would reject. The channel-level
// equivalent runs in prepareExportChannel.
func clearInvalidExportedCatchupSource(cfg *model.Config, allowLocal bool) {
	if cfg.CatchupSource == "" {
		return
	}
	if len(cfg.CatchupSource) > maxBackupStringLen ||
		validateBackupChannelCatchupSource(cfg.CatchupSource, allowLocal) != nil {
		cfg.CatchupSource = ""
	}
}

// Stream each channel while checking the stored []map[string]string shape. Only
// the small config metadata passes through a separate encoder.
func writeBackupConfig(enc *jsontext.Encoder, cfg *model.Config, raw []byte, budget *backupChannelBudget, seenConfigIDs map[string]struct{}) error {
	if err := budget.chargeRecords(1); err != nil {
		return fmt.Errorf("备份导出内容未通过恢复校验：%w", err)
	}
	clearInvalidAggregateRemoteURL(cfg)
	sanitizeExportedConfigRemoteURL(cfg)
	ctx := exportChannelContext{allowLocal: backupConfigAllowsLocal(cfg.Type, cfg.RemoteURL), merged: cfg.Type == model.ConfigTypeMerge}
	clearInvalidExportedCatchupSource(cfg, ctx.allowLocal)
	sanitizeExportedConfigMetadata(cfg)
	if strings.TrimSpace(cfg.Title) == "" {
		return errors.New("备份导出内容未通过恢复校验：配置缺少标题")
	}
	if !isValidConfigType(cfg.Type) {
		return errors.New("备份导出内容未通过恢复校验：配置类型无效")
	}
	if trimmedID := strings.TrimSpace(cfg.ID); trimmedID != "" {
		if _, dup := seenConfigIDs[trimmedID]; dup {
			return errors.New("备份导出内容未通过恢复校验：配置存在重复 ID")
		}
		seenConfigIDs[trimmedID] = struct{}{}
	}
	if err := validateBackupConfigHeaders(cfg.Headers); err != nil {
		return fmt.Errorf("备份导出内容未通过恢复校验：%w", err)
	}
	if len(cfg.MetaData) > maxBackupRecords || len(cfg.CategoryMap) > maxBackupRecords {
		return fmt.Errorf("备份导出内容未通过恢复校验：备份 JSON 元素数量超过上限（每对象最多 %d 个成员）", maxBackupRecords)
	}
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
	if err := budget.chargeEPGURLs(len(cfg.URLTvgs)); err != nil {
		return fmt.Errorf("备份导出内容未通过恢复校验：%w", err)
	}
	configTokens := 70 + len(cfg.URLTvgs) + 2*len(cfg.Headers) + 2*len(cfg.MetaData) +
		len(cfg.CategoryList) + len(cfg.BanCategoryList) + 2*len(cfg.CategoryMap) + len(cfg.MergeSourceIDs)
	if err := budget.chargeUnrelatedTokens(configTokens); err != nil {
		return fmt.Errorf("备份导出内容未通过恢复校验：%w", err)
	}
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

type pendingExportEntryID struct {
	seed   string
	hadEID bool
	oldLen int
}

func allocateExportEntryID(base string, next map[string]int, used map[string]bool) string {
	if _, reserved := used[base]; !reserved {
		return base
	}
	for n := max(1, next[base]); ; n++ {
		candidate := fmt.Sprintf("%s#%d", base, n)
		if _, reserved := used[candidate]; !reserved {
			next[base] = n + 1
			return candidate
		}
	}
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
	usedEntryIDs := make(map[string]bool)
	var pendingEntryIDs []pendingExportEntryID
	reusedCh := make(model.Channel, 16)
	count := 0
	for dec.PeekKind() != jsontext.KindEndArray {
		ch, ok, err := readStreamedChannelInto(dec, reusedCh)
		if err != nil {
			return 0, err
		}
		if !ok {
			ch = nil
		}
		if err := budget.prepareExportChannel(ch, ctx, 0); err != nil {
			return 0, err
		}
		// Account for post-NormalizeDefaults key/EntryID fields on unnormalized stored channels
		// without mutating ch, preserving exact byte-budget parity with ImportBackup.
		extraFields, extraBytes := 0, 0
		storedKey, hadKey := ch[model.KeyChannelKey]
		normKey := storedKey
		if strings.TrimSpace(storedKey) == "" || ch.FusionIdentity() != "" || ch.RequestHeaderIdentity() != "" {
			normKey = ch.RecomputeKey()
			if hadKey {
				ch[model.KeyChannelKey] = storedKey
			} else {
				delete(ch, model.KeyChannelKey)
			}
		}
		if len(normKey) > maxBackupStringLen {
			return 0, fmt.Errorf("备份字符串过长（最大 %d 字节）", maxBackupStringLen)
		}
		if !hadKey {
			extraFields++
			extraBytes += backupChannelFieldBytes(model.KeyChannelKey, normKey)
		} else {
			extraBytes += len(normKey) - len(storedKey)
		}
		rawEID, hadEID := ch[model.KeyEntryID]
		eid := strings.TrimSpace(rawEID)
		if eid != "" && !usedEntryIDs[eid] {
			usedEntryIDs[eid] = true
			if len(eid) > maxBackupStringLen {
				return 0, fmt.Errorf("备份字符串过长（最大 %d 字节）", maxBackupStringLen)
			}
			extraBytes += len(eid) - len(rawEID)
			if len(ch)+extraFields > maxBackupRouteKeys {
				return 0, errors.New("备份频道字段数量超过上限")
			}
			if err := budget.chargeBytes(extraBytes); err != nil {
				return 0, err
			}
		} else {
			if !hadEID {
				extraFields++
			}
			if len(ch)+extraFields > maxBackupRouteKeys {
				return 0, errors.New("备份频道字段数量超过上限")
			}
			if err := budget.chargeBytes(extraBytes); err != nil {
				return 0, err
			}
			pendingEntryIDs = append(pendingEntryIDs, pendingExportEntryID{
				seed:   ch.EntryIdentitySeed(),
				hadEID: hadEID,
				oldLen: len(rawEID),
			})
		}
		if err := writeStreamedChannelDeterministic(enc, ch); err != nil {
			return 0, err
		}
		count++
	}
	if len(pendingEntryIDs) > 0 {
		nextSeq := make(map[string]int)
		for _, p := range pendingEntryIDs {
			candidate := allocateExportEntryID(p.seed, nextSeq, usedEntryIDs)
			usedEntryIDs[candidate] = true
			if len(candidate) > maxBackupStringLen {
				return 0, fmt.Errorf("备份字符串过长（最大 %d 字节）", maxBackupStringLen)
			}
			delta := len(candidate) - p.oldLen
			if !p.hadEID {
				delta = backupChannelFieldBytes(model.KeyEntryID, candidate)
			}
			if err := budget.chargeBytes(delta); err != nil {
				return 0, err
			}
		}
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
	// Internal bookkeeping keys are not user settings, so they never appear in ListSettings
	// or an exported backup. The checkpoint migration marker is local bookkeeping: a restore
	// records its own marker, and an export must never let it suppress migration on another
	// device.
	rows, err := q.Query(`SELECT k, v FROM kv_settings WHERE k NOT IN (?, ?, ?, ?, ?) ORDER BY k ASC`,
		configRevSeqKey, headerKeyMigrationVersionKey, uiStateRevKey, checkpointIdentityMigrationKey, blockedLegacyProgressOwnersKey)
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
		if len(rec.ConfigID) > maxBackupStringLen {
			return nil, fmt.Errorf("备份字符串过长（最大 %d 字节）", maxBackupStringLen)
		}
		ctx := exportChannelContext{allowLocal: rec.ConfigID == "" || backupConfigAllowsLocal(kind, remoteURL), merged: kind == model.ConfigTypeMerge}
		if err := budget.prepareExportChannel(rec.Channel, ctx, 0); err != nil {
			return nil, err
		}
		preBytes := channelSnapshotBytes(rec.Channel)
		rec.Key = rec.Channel.RecomputeKey()
		if len(rec.Channel) > maxBackupRouteKeys {
			return nil, errors.New("备份频道字段数量超过上限")
		}
		if len(rec.Key) > maxBackupStringLen {
			return nil, fmt.Errorf("备份字符串过长（最大 %d 字节）", maxBackupStringLen)
		}
		if err := budget.chargeBytes(channelSnapshotBytes(rec.Channel) - preBytes); err != nil {
			return nil, err
		}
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
