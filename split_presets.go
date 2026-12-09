package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/store"
)

// Saved split presets live in kv_settings only. They are deliberately device-local: the v2
// backup format of 6f41051d rejects unknown settings keys, so keeping "split_presets_v1" out of
// isBackupSettingKey() and ui_state_v1 preserves forward and backward backup compatibility.
// A preset stores channel references only — never a raw URL, credentials, headers, cookies or
// proxy secrets — and resolves the live channel on load.
const (
	maxSplitPresets       = 24
	maxSplitPresetNameLen = 64
)

var errSplitPresetLimitReached = errors.New("split preset limit reached")

// splitPresetSlotRef names one saved tile. ConfigID == "" resolves through Favorites.
type splitPresetSlotRef struct {
	Slot        int    `json:"slot"`
	ConfigID    string `json:"configId,omitempty"`
	EntryID     string `json:"entryId,omitempty"`
	ChannelKey  string `json:"channelKey,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	Route       int    `json:"route,omitempty"`
}

type splitPreset struct {
	ID         string               `json:"id"`
	Name       string               `json:"name"`
	LayoutMode string               `json:"layoutMode"`
	ActiveSlot int                  `json:"activeSlot"`
	Slots      []splitPresetSlotRef `json:"slots"`
	UpdatedAt  int64                `json:"updatedAt"`
}

type splitPresetsEnvelope struct {
	Version int           `json:"version"`
	Presets []splitPreset `json:"presets"`
}

// splitPresetModalMode distinguishes the compact Save and Rename dialogs.
type splitPresetModalMode int

const (
	splitPresetModalSave splitPresetModalMode = iota
	splitPresetModalRename
)

// splitPresetConfirmKind identifies which destructive row action is currently
// armed for two-step inline confirmation inside the presets popover.
type splitPresetConfirmKind int

const (
	splitPresetConfirmNone splitPresetConfirmKind = iota
	splitPresetConfirmOverwrite
	splitPresetConfirmDelete
)

type splitPresetConfirmState struct {
	kind splitPresetConfirmKind
	id   string
}

const splitPresetConfirmTimeout = 3 * time.Second

func (sw *splitWindowUI) presetConfirmArmed() bool {
	return sw != nil && sw.presetConfirm != nil && sw.presetConfirm.Peek().kind != splitPresetConfirmNone
}

func (sw *splitWindowUI) isPresetConfirmArmed(kind splitPresetConfirmKind, id string) bool {
	return sw != nil && sw.presetConfirm != nil && sw.presetConfirm.Get() == (splitPresetConfirmState{kind: kind, id: id})
}

func (sw *splitWindowUI) presetConfirmMatches(kind splitPresetConfirmKind, id string) bool {
	return sw != nil && sw.presetConfirm != nil && sw.presetConfirm.Peek() == (splitPresetConfirmState{kind: kind, id: id})
}

func (sw *splitWindowUI) cancelPresetConfirmTimer() {
	if sw.presetConfirmCancel != nil {
		sw.presetConfirmCancel()
		sw.presetConfirmCancel = nil
	}
}

func (sw *splitWindowUI) disarmPresetConfirm() {
	if sw == nil {
		return
	}
	sw.cancelPresetConfirmTimer()
	if sw.presetConfirm != nil && sw.presetConfirm.Peek().kind != splitPresetConfirmNone {
		sw.presetConfirm.Set(splitPresetConfirmState{})
	}
}

func (sw *splitWindowUI) armPresetConfirm(c *ui.Context, kind splitPresetConfirmKind, id string) {
	if sw == nil || sw.presetConfirm == nil {
		return
	}
	sw.cancelPresetConfirmTimer()
	target := splitPresetConfirmState{kind: kind, id: id}
	sw.presetConfirm.Set(target)
	if c != nil {
		sw.presetConfirmCancel = c.After(splitPresetConfirmTimeout, func() {
			sw.presetConfirmCancel = nil
			if sw.presetConfirm.Peek() == target {
				sw.presetConfirm.Set(splitPresetConfirmState{})
			}
		})
	}
}

// splitPresetError is an expected preset failure whose message is the zh-Hans dictionary key the
// UI translates for display.
type splitPresetError string

func (e splitPresetError) Error() string { return string(e) }

func splitPresetErrorText(tr func(string) string, err error) string {
	var presetErr splitPresetError
	if errors.As(err, &presetErr) {
		return tr(string(presetErr))
	}
	return tr("本地存储不可用")
}

const (
	errSplitPresetNameEmpty        splitPresetError = "预设名称不能为空"
	errSplitPresetNameTooLong      splitPresetError = "预设名称不能超过 64 个字符"
	errSplitPresetNameInvalid      splitPresetError = "预设名称包含无效字符"
	errSplitPresetConfigReadFailed splitPresetError = "读取频道配置失败，无法保存预设"
	errSplitPresetRestorePending   splitPresetError = "正在导入..."
)

// splitSQLiteConfigReadObserver and splitReadConfigForEpochHook let tests count
// SQLite config loads, inject slow off-thread reads, or advance storeEpoch
// mid-hydration without blocking or mutating production behavior.
var (
	splitSQLiteConfigReadObserver func(id string)
	splitReadConfigForEpochHook   func(a *app, st *store.Store, epoch uint64, id string) (*model.Config, error)
)

func (a *app) readSplitConfigOffThread(st *store.Store, epoch uint64, id string) (*model.Config, error) {
	if splitSQLiteConfigReadObserver != nil {
		splitSQLiteConfigReadObserver(id)
	}
	if splitReadConfigForEpochHook != nil {
		return splitReadConfigForEpochHook(a, st, epoch, id)
	}
	return a.readConfigForEpoch(st, epoch, id)
}

// splitPresetValidateName trims and validates a preset name: 1..64 runes, no control or format runes.
func splitPresetValidateName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errSplitPresetNameEmpty
	}
	if !utf8.ValidString(name) {
		return "", errSplitPresetNameInvalid
	}
	if utf8.RuneCountInString(name) > maxSplitPresetNameLen {
		return "", errSplitPresetNameTooLong
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", errSplitPresetNameInvalid
		}
	}
	return name, nil
}

// reloadSplitPresetsIfNeeded refreshes the cache when the store epoch changed, so a backup
// restore or settings reset is reflected instead of resurrecting pre-restore presets.
func (a *app) reloadSplitPresetsIfNeeded(s *splitWindowState) {
	if s == nil || a.storeRestorePending.Load() {
		return
	}
	epoch := a.storeEpoch.Load()
	if s.presetsLoaded && s.presetsEpoch == epoch {
		return
	}
	if a.store != nil {
		finish, err := a.beginUIStoreBarrier("")
		if err != nil {
			return
		}
		defer finish()
		if a.storeRestorePending.Load() || a.storeEpoch.Load() != epoch {
			return
		}
	}
	s.presetsLoaded = true
	s.presetsEpoch = epoch
	s.presets = a.loadSplitPresetsFromStore()
}

// loadSplitPresetsFromStore decodes and sanitizes the persisted envelope. Malformed entries are
// dropped instead of failing the window; the list is capped at maxSplitPresets.
func (a *app) loadSplitPresetsFromStore() []splitPreset {
	if a.store == nil {
		return nil
	}
	raw, ok, err := a.store.GetSetting(store.SplitPresetsSettingKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return nil
	}
	var env splitPresetsEnvelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil || env.Version != 1 {
		return nil
	}
	out := make([]splitPreset, 0, min(len(env.Presets), maxSplitPresets))
	seenIDs := make(map[string]bool)
	seenNames := make(map[string]bool)
	for _, p := range env.Presets {
		if len(out) >= maxSplitPresets {
			break
		}
		name, nameErr := splitPresetValidateName(p.Name)
		id, idErr := splitPresetValidateName(p.ID)
		slotCount := splitLayoutSlotCount(p.LayoutMode)
		if nameErr != nil || idErr != nil || slotCount == 0 || seenIDs[id] || seenNames[name] {
			continue
		}
		p.ID, p.Name = id, name
		seenIDs[id], seenNames[name] = true, true
		if p.ActiveSlot < 0 || p.ActiveSlot >= slotCount {
			p.ActiveSlot = 0
		}
		refs := make([]splitPresetSlotRef, 0, min(len(p.Slots), slotCount))
		seenSlot := make([]bool, slotCount)
		for _, ref := range p.Slots {
			if ref.Slot < 0 || ref.Slot >= slotCount || seenSlot[ref.Slot] {
				continue
			}
			if ref.Route < 0 {
				ref.Route = 0
			}
			seenSlot[ref.Slot] = true
			refs = append(refs, ref)
		}
		p.Slots = refs
		out = append(out, p)
	}
	return out
}

// persistSplitPresets writes the device-local envelope unless a backup restore replaced the
// store snapshot in the meantime.
func (a *app) persistSplitPresets(s *splitWindowState) error {
	if a.store == nil {
		return splitPresetError("数据存储未初始化")
	}
	if a.storeRestorePending.Load() {
		return splitPresetError("正在导入...")
	}
	data, err := json.Marshal(splitPresetsEnvelope{Version: 1, Presets: s.presets})
	if err != nil {
		return err
	}
	// Shares the UI store barrier with backup restore/reset, so a preset write
	// admitted before a replace cannot land after it and resurrect old rows.
	finish, err := a.beginUIStoreBarrier("")
	if err != nil {
		return err
	}
	defer finish()
	if a.storeRestorePending.Load() || a.storeEpoch.Load() != s.presetsEpoch {
		return splitPresetError("正在导入...")
	}
	return a.store.SaveDeviceLocalSetting(store.SplitPresetsSettingKey, string(data))
}

// splitPresetLocalTarget reports whether a slot target is a local file or bare path. Presets only
// replay network channels; local files are skipped on save.
func splitPresetLocalTarget(raw string) bool {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return false
	}
	if strings.HasPrefix(raw, "file:") {
		return true
	}
	return !strings.Contains(raw, "://")
}

// splitPresetLookupCache memoizes per-config (byEntryID, byKey) and favorite
// lookup tables across tiles in a preset save/load and across repeated preset
// operations against unchanged configs/favorites. Each entry stores a slice
// index rather than a Channel copy and verifies the live element on hit.
type splitFavURLName struct{ url, name string }

type splitPresetConfigCacheKey struct {
	storeEpoch               uint64
	cfgRev                   int64
	memRev                   uint64
	chLen                    int
	firstPtr                 *model.Channel
	firstEntryID, lastEntryID string
}

type splitPresetConfigIndex struct {
	key              splitPresetConfigCacheKey
	byEntryID, byKey map[string]int // byKey built lazily on first ChannelKey fallback
}

type splitPresetFavCacheKey struct {
	favRev             uint64
	favLen             int
	firstPtr           *model.Favorite
	firstKey, lastKey  string
}

type splitPresetFavIndex struct {
	key                         splitPresetFavCacheKey
	byEntryID, byFavKey, byChKey map[string]int
	byURLName                   map[splitFavURLName]int
}

type splitPresetLookupCache struct {
	configs map[string]*splitPresetConfigIndex
	favs    *splitPresetFavIndex
}

func (a *app) splitPresetCacheFor(s *splitWindowState) *splitPresetLookupCache {
	if s == nil {
		return &splitPresetLookupCache{}
	}
	if s.presetLookup == nil {
		s.presetLookup = &splitPresetLookupCache{}
	}
	return s.presetLookup
}

func splitPresetInsertFirst[K comparable](m map[K]int, key K, idx int) {
	if _, exists := m[key]; !exists {
		m[key] = idx
	}
}

func (idx *splitPresetConfigIndex) ensureByKey(channels []model.Channel) {
	if idx.byKey != nil {
		return
	}
	byKey := make(map[string]int, len(channels))
	for i := range channels {
		if k := channels[i].Key(); k != "" {
			splitPresetInsertFirst(byKey, k, i)
		}
	}
	idx.byKey = byKey
}

func (a *app) splitPresetConfigIndexFor(cache *splitPresetLookupCache, cfg *model.Config, forceRebuild bool) *splitPresetConfigIndex {
	key := splitPresetConfigCacheKey{storeEpoch: a.storeEpoch.Load(), cfgRev: cfg.Rev, memRev: a.configRevs[cfg.ID], chLen: len(cfg.Channels)}
	if n := len(cfg.Channels); n > 0 {
		key.firstPtr, key.firstEntryID, key.lastEntryID = &cfg.Channels[0], cfg.Channels[0][model.KeyEntryID], cfg.Channels[n-1][model.KeyEntryID]
	}
	if cache.configs == nil {
		cache.configs = make(map[string]*splitPresetConfigIndex, 4)
	}
	if !forceRebuild {
		if existing := cache.configs[cfg.ID]; existing != nil && existing.key == key {
			return existing
		}
	}
	byEntryID := make(map[string]int, len(cfg.Channels))
	for i := range cfg.Channels {
		if eid := cfg.Channels[i].EntryID(); eid != "" {
			splitPresetInsertFirst(byEntryID, eid, i)
		}
	}
	built := &splitPresetConfigIndex{key: key, byEntryID: byEntryID}
	cache.configs[cfg.ID] = built
	return built
}

func (a *app) splitPresetFavIndexFor(cache *splitPresetLookupCache) *splitPresetFavIndex {
	key := splitPresetFavCacheKey{favRev: a.favoritesRev, favLen: len(a.favorites)}
	if n := len(a.favorites); n > 0 {
		key.firstPtr, key.firstKey, key.lastKey = &a.favorites[0], a.favorites[0].Key, a.favorites[n-1].Key
	}
	if cache.favs != nil && cache.favs.key == key {
		return cache.favs
	}
	n := len(a.favorites)
	idx := &splitPresetFavIndex{
		key:       key,
		byEntryID: make(map[string]int, n),
		byFavKey:  make(map[string]int, n),
		byChKey:   make(map[string]int, n),
		byURLName: make(map[splitFavURLName]int, n),
	}
	for i := range a.favorites {
		fav := &a.favorites[i]
		if fav.Key != "" {
			splitPresetInsertFirst(idx.byEntryID, fav.Key, i)
			splitPresetInsertFirst(idx.byFavKey, fav.Key, i)
		}
		if eid := fav.Channel.EntryID(); eid != "" {
			splitPresetInsertFirst(idx.byEntryID, eid, i)
		}
		if chKey := fav.Channel.Key(); chKey != "" {
			splitPresetInsertFirst(idx.byChKey, chKey, i)
		}
		if u := strings.TrimSpace(fav.Channel.URL()); u != "" {
			splitPresetInsertFirst(idx.byURLName, splitFavURLName{url: u, name: fav.Channel.Name()}, i)
		}
	}
	cache.favs = idx
	return idx
}

func splitBestIndex(pos1 int, ok1 bool, pos2 int, ok2 bool) int {
	best := -1
	if ok1 {
		best = pos1
	}
	if ok2 && (best < 0 || pos2 < best) {
		best = pos2
	}
	return best
}

func (a *app) splitFavoriteForChannelCached(cache *splitPresetLookupCache, ch model.Channel) *model.Favorite {
	if len(a.favorites) == 0 {
		return nil
	}
	idx := a.splitPresetFavIndexFor(cache)
	var pos1, pos2 int
	var ok1, ok2 bool
	if key := ch.Key(); key != "" {
		pos1, ok1 = idx.byChKey[key]
	}
	if u := strings.TrimSpace(ch.URL()); u != "" {
		pos2, ok2 = idx.byURLName[splitFavURLName{url: u, name: ch.Name()}]
	}
	if best := splitBestIndex(pos1, ok1, pos2, ok2); best >= 0 && best < len(a.favorites) {
		return &a.favorites[best]
	}
	return nil
}

// splitFavoriteForChannel finds the favorite snapshot backing ch.
func (a *app) splitFavoriteForChannel(ch model.Channel) *model.Favorite {
	s, _ := a.lookupSplitState()
	return a.splitFavoriteForChannelCached(a.splitPresetCacheFor(s), ch)
}

// splitPresetLiveSlotSnap captures one visible tile's descriptor before off-thread
// config hydration so intervening user edits to live tiles cannot silently drop
// newly assigned unhydrated slots or mix layouts mid-save.
type splitPresetLiveSlotSnap struct {
	idx              int
	channel          model.Channel
	configID         string
	trustedLocalFile bool
	activeRoute      int
	rawURL           string
}

type splitPresetLiveSnapshot struct {
	layoutMode string
	activeSlot int
	slots      []splitPresetLiveSlotSnap
}

func captureSplitPresetLiveSnapshot(s *splitWindowState) splitPresetLiveSnapshot {
	if s == nil {
		return splitPresetLiveSnapshot{}
	}
	count := splitLayoutSlotCount(s.layoutMode)
	snap := splitPresetLiveSnapshot{
		layoutMode: s.layoutMode,
		activeSlot: clampedSplitActiveSlot(s, s.activeSlot),
		slots:      make([]splitPresetLiveSlotSnap, 0, count),
	}
	for i := 0; i < count; i++ {
		slot := &s.slots[i]
		if slot.channel == nil {
			continue
		}
		snap.slots = append(snap.slots, splitPresetLiveSlotSnap{
			idx:              i,
			channel:          slot.channel.Clone(),
			configID:         slot.configID,
			trustedLocalFile: slot.trustedLocalFile,
			activeRoute:      slot.activeRoute,
			rawURL:           splitSlotRawURL(slot),
		})
	}
	return snap
}

func (a *app) splitPresetRefForSlotSnap(cache *splitPresetLookupCache, slot splitPresetLiveSlotSnap, hydrate bool, readFailedConfigs map[string]bool) (splitPresetSlotRef, bool, error) {
	if slot.channel == nil || slot.trustedLocalFile || splitPresetLocalTarget(slot.rawURL) {
		return splitPresetSlotRef{}, false, nil
	}
	ch := slot.channel
	ref := splitPresetSlotRef{
		Slot:        slot.idx,
		EntryID:     ch.EntryID(),
		ChannelKey:  ch.Key(),
		DisplayName: ch.Name(),
		Route:       slot.activeRoute,
	}
	if slot.configID != "" {
		ref.ConfigID = slot.configID
		_, _, ok, err := a.resolveSplitPresetSlotWithCache(cache, ref, hydrate, readFailedConfigs)
		if err != nil {
			return splitPresetSlotRef{}, false, err
		}
		if ok {
			return ref, true, nil
		}
	}
	fav := a.splitFavoriteForChannelCached(cache, ch)
	if fav == nil {
		return splitPresetSlotRef{}, false, nil
	}
	ref.ConfigID = ""
	if ref.EntryID == "" || ref.EntryID != fav.Channel.EntryID() {
		ref.EntryID = fav.Key
	}
	return ref, true, nil
}

// splitPresetRefForSlot builds one credential-free slot reference, or reports that the tile is
// ephemeral/local and must be skipped. Config-backed and favorite-backed channels are kept;
// browser-sniffed or file-picker tiles that resolve to neither are not. A SQLite read error on
// a non-archived config fails closed instead of silently dropping the slot.
func (a *app) splitPresetRefForSlot(slot *splitSlot, idx int) (splitPresetSlotRef, bool, error) {
	s, _ := a.lookupSplitState()
	var snap splitPresetLiveSlotSnap
	if slot != nil && slot.channel != nil {
		snap = splitPresetLiveSlotSnap{
			idx: idx, channel: *slot.channel, configID: slot.configID,
			trustedLocalFile: slot.trustedLocalFile, activeRoute: slot.activeRoute, rawURL: splitSlotRawURL(slot),
		}
	}
	return a.splitPresetRefForSlotSnap(a.splitPresetCacheFor(s), snap, true, nil)
}

func (a *app) collectSplitPresetSlotsFromSnapshot(s *splitWindowState, snap splitPresetLiveSnapshot, hydrate bool, readFailedConfigs map[string]bool) ([]splitPresetSlotRef, int, error) {
	cache := a.splitPresetCacheFor(s)
	refs := make([]splitPresetSlotRef, 0, len(snap.slots))
	skipped := 0
	for _, slotSnap := range snap.slots {
		ref, ok, err := a.splitPresetRefForSlotSnap(cache, slotSnap, hydrate, readFailedConfigs)
		if err != nil {
			return nil, skipped, err
		}
		if ok {
			refs = append(refs, ref)
		} else {
			skipped++
		}
	}
	return refs, skipped, nil
}

// collectSplitPresetSlots gathers the visible layout's saveable slots and counts the skipped
// ephemeral/local ones. If any live slot's backing config fails to load from storage, it fails
// closed and returns that error so saving/overwriting cannot silently drop slots.
func (a *app) collectSplitPresetSlots(s *splitWindowState) ([]splitPresetSlotRef, int, error) {
	return a.collectSplitPresetSlotsFromSnapshot(s, captureSplitPresetLiveSnapshot(s), true, nil)
}

// splitHydrateStatus distinguishes a readable config from an unavailable (nil/archived) config,
// a restore-barrier refusal, and a SQLite read failure on a non-archived config.
type splitHydrateStatus int

const (
	splitHydrateOK splitHydrateStatus = iota
	splitHydrateUnavailable
	splitHydrateReadErr
	splitHydrateRestoreBlocked
)

// hydrateSplitConfigChannels loads a metadata-only SQLite config's channels on demand.
// Configs that already carry channels in memory (or have no backing store) need no read.
func (a *app) hydrateSplitConfigChannels(cfg *model.Config) splitHydrateStatus {
	if cfg == nil || cfg.Archive {
		return splitHydrateUnavailable
	}
	if a.storeRestorePending.Load() {
		return splitHydrateRestoreBlocked
	}
	if len(cfg.Channels) > 0 || a.store == nil || a.channelsLoaded[cfg.ID] {
		return splitHydrateOK
	}
	finish, bErr := a.beginUIStoreBarrier("")
	if bErr != nil {
		return splitHydrateRestoreBlocked
	}
	defer finish()
	if a.storeRestorePending.Load() {
		return splitHydrateRestoreBlocked
	}
	if splitSQLiteConfigReadObserver != nil {
		splitSQLiteConfigReadObserver(cfg.ID)
	}
	if err := a.ensureConfigChannelsLoadedErr(cfg.ID); err != nil {
		if errors.Is(err, errStoreRestorePending) || a.storeRestorePending.Load() {
			return splitHydrateRestoreBlocked
		}
		if errors.Is(err, sql.ErrNoRows) {
			return splitHydrateUnavailable
		}
		return splitHydrateReadErr
	}
	if cfg.Archive {
		return splitHydrateUnavailable
	}
	return splitHydrateOK
}

func (a *app) lookupSplitPresetConfigChannel(cache *splitPresetLookupCache, cfg *model.Config, want string, byKey bool) (model.Channel, bool) {
	if want == "" || len(cfg.Channels) == 0 {
		return nil, false
	}
	lookup := func(forceRebuild bool) (int, bool) {
		idx := a.splitPresetConfigIndexFor(cache, cfg, forceRebuild)
		if byKey {
			idx.ensureByKey(cfg.Channels)
			pos, ok := idx.byKey[want]
			return pos, ok
		}
		pos, ok := idx.byEntryID[want]
		return pos, ok
	}
	matches := func(ch model.Channel) bool {
		if byKey {
			return ch.Key() == want
		}
		return ch.EntryID() == want
	}
	for _, rebuild := range [...]bool{false, true} {
		pos, ok := lookup(rebuild)
		if !ok {
			return nil, false
		}
		if pos < len(cfg.Channels) && matches(cfg.Channels[pos]) {
			return cfg.Channels[pos], true
		}
	}
	return nil, false
}

func (a *app) resolveSplitPresetSlotWithCache(cache *splitPresetLookupCache, ref splitPresetSlotRef, hydrate bool, readFailedConfigs map[string]bool) (model.Channel, string, bool, error) {
	if ref.ConfigID != "" {
		if readFailedConfigs[ref.ConfigID] {
			return nil, "", false, errSplitPresetConfigReadFailed
		}
		cfg := a.findConfigByID(ref.ConfigID)
		if hydrate {
			switch a.hydrateSplitConfigChannels(cfg) {
			case splitHydrateRestoreBlocked:
				return nil, "", false, errSplitPresetRestorePending
			case splitHydrateReadErr:
				return nil, "", false, errSplitPresetConfigReadFailed
			case splitHydrateUnavailable:
				return nil, "", false, nil
			}
		} else if cfg == nil || cfg.Archive || (len(cfg.Channels) == 0 && a.store != nil && !a.channelsLoaded[cfg.ID]) {
			return nil, "", false, nil
		}
		if ch, ok := a.lookupSplitPresetConfigChannel(cache, cfg, ref.EntryID, false); ok {
			return ch, cfg.ID, true, nil
		}
		if ch, ok := a.lookupSplitPresetConfigChannel(cache, cfg, ref.ChannelKey, true); ok {
			return ch, cfg.ID, true, nil
		}
		return nil, "", false, nil
	}
	if len(a.favorites) == 0 {
		return nil, "", false, nil
	}
	favIdx := a.splitPresetFavIndexFor(cache)
	var pos1, pos2 int
	var ok1, ok2 bool
	if ref.EntryID != "" {
		pos1, ok1 = favIdx.byEntryID[ref.EntryID]
	}
	if ref.ChannelKey != "" {
		pos2, ok2 = favIdx.byFavKey[ref.ChannelKey]
	}
	if best := splitBestIndex(pos1, ok1, pos2, ok2); best >= 0 && best < len(a.favorites) {
		return a.favorites[best].Channel, "", true, nil
	}
	return nil, "", false, nil
}

// resolveSplitPresetSlotInMemory resolves ref strictly from already-hydrated configs and
// favorites without touching SQLite. Configs recorded in readFailedConfigs report a read error.
func (a *app) resolveSplitPresetSlotInMemory(ref splitPresetSlotRef, readFailedConfigs map[string]bool) (model.Channel, string, bool, error) {
	s, _ := a.lookupSplitState()
	return a.resolveSplitPresetSlotWithCache(a.splitPresetCacheFor(s), ref, false, readFailedConfigs)
}

// resolveSplitPresetSlot resolves a saved reference against the live configs and favorites, so
// refreshed subscription tokens, renamed channels and deleted entries are handled correctly.
func (a *app) resolveSplitPresetSlot(ref splitPresetSlotRef) (model.Channel, string, bool, error) {
	s, _ := a.lookupSplitState()
	return a.resolveSplitPresetSlotWithCache(a.splitPresetCacheFor(s), ref, true, nil)
}

// splitPresetIndex finds a preset by id.
func splitPresetIndex(s *splitWindowState, id string) int {
	if s == nil {
		return -1
	}
	return slices.IndexFunc(s.presets, func(p splitPreset) bool { return p.ID == id })
}

// splitPresetNameIndex finds a preset by trimmed name, or -1.
func splitPresetNameIndex(s *splitWindowState, name string) int {
	if s == nil {
		return -1
	}
	name = strings.TrimSpace(name)
	return slices.IndexFunc(s.presets, func(p splitPreset) bool { return strings.TrimSpace(p.Name) == name })
}

// saveSplitPresetCurrent snapshots the current layout. A duplicate name overwrites that preset
// in place; otherwise a new preset is appended up to the cap. It returns the saved preset, the
// number of skipped ephemeral/local tiles, and any error.
// commitSplitPresets applies a copy-on-write mutation to s.presets, persists it,
// and rolls back on failure so the presets signal never aliases a mutated slice.
func (a *app) commitSplitPresets(s *splitWindowState, mutate func([]splitPreset) []splitPreset) error {
	previous := s.presets
	s.presets = mutate(slices.Clone(previous))
	if err := a.persistSplitPresets(s); err != nil {
		s.presets = previous
		return err
	}
	if s != nil {
		s.presetMutateGen++
		s.cancelPresetApplyJob()
	}
	a.publishUI(changeSplitLayout)
	return nil
}

func (a *app) saveSplitPresetCurrentWithRefs(s *splitWindowState, name, layoutMode string, activeSlot int, refs []splitPresetSlotRef, skipped int) (splitPreset, int, error) {
	if len(refs) == 0 {
		return splitPreset{}, skipped, splitPresetError("该布局下没有可保存的画面")
	}
	idx := splitPresetNameIndex(s, name)
	if idx < 0 && len(s.presets) >= maxSplitPresets {
		return splitPreset{}, skipped, errSplitPresetLimitReached
	}
	now := timeNowUnix()
	var saved splitPreset
	err := a.commitSplitPresets(s, func(next []splitPreset) []splitPreset {
		if idx >= 0 {
			preset := &next[idx]
			preset.Name = name
			preset.LayoutMode = layoutMode
			preset.ActiveSlot = activeSlot
			preset.Slots = refs
			preset.UpdatedAt = now
			saved = *preset
			return next
		}
		saved = splitPreset{
			ID:         store.NewID("spr"),
			Name:       name,
			LayoutMode: layoutMode,
			ActiveSlot: activeSlot,
			Slots:      refs,
			UpdatedAt:  now,
		}
		return append(next, saved)
	})
	if err != nil {
		return splitPreset{}, skipped, err
	}
	return saved, skipped, nil
}

func (a *app) prepareSplitPresetSyncMutation(s *splitWindowState, id string, checkRestore bool) (int, error) {
	if s != nil {
		s.cancelPresetMutateJob()
		s.cancelPresetApplyJob()
	}
	if checkRestore && a.storeRestorePending.Load() {
		return -1, errSplitPresetRestorePending
	}
	a.reloadSplitPresetsIfNeeded(s)
	if id == "" {
		return -1, nil
	}
	idx := splitPresetIndex(s, id)
	if idx < 0 {
		return -1, splitPresetError("预设不存在")
	}
	return idx, nil
}

func (a *app) saveSplitPresetCurrent(s *splitWindowState, name string) (splitPreset, int, error) {
	if _, err := a.prepareSplitPresetSyncMutation(s, "", true); err != nil {
		return splitPreset{}, 0, err
	}
	name, err := splitPresetValidateName(name)
	if err != nil {
		return splitPreset{}, 0, err
	}
	snap := captureSplitPresetLiveSnapshot(s)
	refs, skipped, err := a.collectSplitPresetSlotsFromSnapshot(s, snap, true, nil)
	if err != nil {
		return splitPreset{}, skipped, err
	}
	return a.saveSplitPresetCurrentWithRefs(s, name, snap.layoutMode, snap.activeSlot, refs, skipped)
}

func (a *app) overwriteSplitPresetWithRefs(s *splitWindowState, id, layoutMode string, activeSlot int, refs []splitPresetSlotRef, skipped int) (int, error) {
	idx := splitPresetIndex(s, id)
	if idx < 0 {
		return 0, splitPresetError("预设不存在")
	}
	if len(refs) == 0 {
		return skipped, splitPresetError("该布局下没有可保存的画面")
	}
	err := a.commitSplitPresets(s, func(next []splitPreset) []splitPreset {
		preset := &next[idx]
		preset.LayoutMode, preset.ActiveSlot, preset.Slots, preset.UpdatedAt = layoutMode, activeSlot, refs, timeNowUnix()
		return next
	})
	return skipped, err
}

// overwriteSplitPreset replaces a preset's saved layout with the current one, keeping its name.
func (a *app) overwriteSplitPreset(s *splitWindowState, id string) (int, error) {
	if _, err := a.prepareSplitPresetSyncMutation(s, id, true); err != nil {
		return 0, err
	}
	snap := captureSplitPresetLiveSnapshot(s)
	refs, skipped, err := a.collectSplitPresetSlotsFromSnapshot(s, snap, true, nil)
	if err != nil {
		return skipped, err
	}
	return a.overwriteSplitPresetWithRefs(s, id, snap.layoutMode, snap.activeSlot, refs, skipped)
}

// renameSplitPreset renames a preset, rejecting duplicates of another preset.
func (a *app) renameSplitPreset(s *splitWindowState, id, name string) error {
	idx, err := a.prepareSplitPresetSyncMutation(s, id, false)
	if err != nil {
		return err
	}
	name, err = splitPresetValidateName(name)
	if err != nil {
		return err
	}
	if other := splitPresetNameIndex(s, name); other >= 0 && other != idx {
		return splitPresetError("已存在同名预设")
	}
	return a.commitSplitPresets(s, func(next []splitPreset) []splitPreset {
		next[idx].Name, next[idx].UpdatedAt = name, timeNowUnix()
		return next
	})
}

// deleteSplitPreset removes one saved preset.
func (a *app) deleteSplitPreset(s *splitWindowState, id string) error {
	idx, err := a.prepareSplitPresetSyncMutation(s, id, false)
	if err != nil {
		return err
	}
	return a.commitSplitPresets(s, func(next []splitPreset) []splitPreset {
		return slices.Delete(next, idx, idx+1)
	})
}

func clampedSplitActiveSlot(s *splitWindowState, active int) int {
	if s == nil {
		return 0
	}
	if active < 0 || active >= splitLayoutSlotCount(s.layoutMode) || s.slots[active].channel == nil {
		return 0
	}
	return active
}

// timeNowUnix is a package hook so preset tests can assert UpdatedAt without sleeping.
var timeNowUnix = func() int64 { return time.Now().Unix() }

type resolvedSplitPresetSlot struct {
	slot     int
	configID string
	channel  model.Channel
	route    int
}

type splitAsyncConfigHydrateJob struct {
	target configChannelLoad
	fresh  *model.Config
	err    error
}

// unhydratedSplitConfigsByIDs collects unique non-archived configs that still need a SQLite read.
func (a *app) unhydratedSplitConfigsByIDs(ids []string) []*model.Config {
	if a.store == nil || len(ids) == 0 {
		return nil
	}
	var out []*model.Config
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		cfg := a.findConfigByID(id)
		if cfg == nil || cfg.Archive || len(cfg.Channels) > 0 || a.channelsLoaded[cfg.ID] {
			continue
		}
		out = append(out, cfg)
	}
	return out
}

func (a *app) unhydratedSplitConfigsForPreset(preset splitPreset) []*model.Config {
	count := splitLayoutSlotCount(preset.LayoutMode)
	if count <= 0 {
		return nil
	}
	ids := make([]string, 0, len(preset.Slots))
	for _, ref := range preset.Slots {
		if ref.Slot >= 0 && ref.Slot < count && ref.ConfigID != "" {
			ids = append(ids, ref.ConfigID)
		}
	}
	return a.unhydratedSplitConfigsByIDs(ids)
}

func (a *app) readAndValidateSplitConfigOffThread(st *store.Store, expectedEpoch uint64, target configChannelLoad) (*model.Config, error) {
	fresh, err := a.readSplitConfigOffThread(st, expectedEpoch, target.id)
	if err != nil {
		return nil, err
	}
	if fresh == nil || fresh.ID != target.id || fresh.Archive || fresh.Rev < target.rev {
		return nil, store.ErrConfigConflict
	}
	fresh.NormalizeDefaults()
	return fresh, nil
}

func (a *app) unhydratedSplitConfigsForSnapshot(snap splitPresetLiveSnapshot) []*model.Config {
	ids := make([]string, 0, len(snap.slots))
	for _, slot := range snap.slots {
		if slot.channel != nil && !slot.trustedLocalFile && slot.configID != "" && !splitPresetLocalTarget(slot.rawURL) {
			ids = append(ids, slot.configID)
		}
	}
	return a.unhydratedSplitConfigsByIDs(ids)
}

func (a *app) splitRestoreBarrierBlocksEpoch(s *splitWindowState, expectedEpoch uint64) bool {
	if a.isShuttingDown() || a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
		return true
	}
	if s != nil && s.presetsLoaded && s.presetsEpoch != expectedEpoch {
		return true
	}
	if a.store != nil {
		finish, err := a.beginUIStoreBarrier("")
		if err != nil {
			return true
		}
		finish()
		if a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
			return true
		}
	}
	return false
}

// hydrateSplitConfigsOffThread reads uncached configs from SQLite off the UI thread and delivers
// the results back to the UI thread only when the split window, generation, and store epoch remain
// current. Callers only invoke it when a.hasDispatcher() && len(configs) > 0.
func (a *app) hydrateSplitConfigsOffThread(
	s *splitWindowState,
	configs []*model.Config,
	expectedEpoch uint64,
	setCancel func(context.CancelFunc),
	isCurrent func(*splitWindowState) bool,
	onRestoreBlocked func(*splitWindowState),
	onReady func(*splitWindowState, map[string]bool),
) {
	if s == nil || a.isShuttingDown() {
		return
	}
	notifyBlocked := func(cur *splitWindowState) {
		if onRestoreBlocked != nil {
			onRestoreBlocked(cur)
		}
	}
	if a.splitRestoreBarrierBlocksEpoch(s, expectedEpoch) {
		notifyBlocked(s)
		return
	}
	if !a.beginStoreWrite() {
		return
	}
	if a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
		a.endStoreWrite()
		notifyBlocked(s)
		return
	}
	jobs := make([]splitAsyncConfigHydrateJob, len(configs))
	for i, cfg := range configs {
		jobs[i].target = a.captureConfigChannelLoad(cfg)
	}
	winGen, st := s.windowGen, a.store
	ctx, cancel := context.WithCancel(a.baseContext())
	if setCancel != nil {
		setCancel(cancel)
	}
	go func() {
		defer a.endStoreWrite()
		defer cancel()
		for i := range jobs {
			if ctx.Err() != nil || a.isShuttingDown() {
				return
			}
			jobs[i].fresh, jobs[i].err = a.readAndValidateSplitConfigOffThread(st, expectedEpoch, jobs[i].target)
		}
		if ctx.Err() != nil || a.isShuttingDown() {
			return
		}
		a.dispatchUI(changeSplitLayout|changeSplitTiles, func() {
			cur, ok := a.lookupSplitState()
			if !ok || cur != s || cur.windowGen != winGen || a.isShuttingDown() || !a.splitWindowOpen() {
				return
			}
			if isCurrent != nil && !isCurrent(cur) {
				return
			}
			if a.store != st || a.splitRestoreBarrierBlocksEpoch(cur, expectedEpoch) {
				notifyBlocked(cur)
				return
			}
			var readFailed map[string]bool
			markFailed := func(id string) {
				if readFailed == nil {
					readFailed = make(map[string]bool)
				}
				readFailed[id] = true
			}
			for _, job := range jobs {
				if a.channelsLoaded[job.target.id] {
					continue
				}
				if job.err != nil {
					if errors.Is(job.err, errStoreRestorePending) || a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
						notifyBlocked(cur)
						return
					}
					if !errors.Is(job.err, sql.ErrNoRows) {
						markFailed(job.target.id)
					}
					continue
				}
				if !a.configChannelLoadCurrent(job.target) {
					if curCfg := a.findConfigByID(job.target.id); curCfg != nil && !curCfg.Archive {
						markFailed(job.target.id)
					}
					continue
				}
				a.installConfigChannels(job.target.id, job.target.rev, job.fresh)
			}
			if a.splitRestoreBarrierBlocksEpoch(cur, expectedEpoch) {
				notifyBlocked(cur)
				return
			}
			onReady(cur, readFailed)
		})
	}()
}

// commitResolvedSplitPreset switches layout and replaces tiles ONLY after every restore/epoch
// barrier check and config hydration has already succeeded.
func (a *app) commitResolvedSplitPreset(s *splitWindowState, preset splitPreset, resolved []resolvedSplitPresetSlot) {
	count := splitLayoutSlotCount(preset.LayoutMode)
	a.clearSplitSlots()
	a.setSplitLayoutMode(preset.LayoutMode)
	// Keep all slots muted while populating so no transient unmute happens before
	// the preset's audio owner and globalMute policy are applied below.
	s.activeSlot = -1
	for _, r := range resolved {
		a.assignSplitSlotChannelInternal(r.slot, r.configID, r.channel, r.route, false, nil, false, false)
	}
	for i := range s.slots {
		s.slots[i].claimAudioOnStart = false
	}
	s.activeSlot = preset.ActiveSlot
	if s.activeSlot < 0 || s.activeSlot >= count || s.slots[s.activeSlot].channel == nil {
		a.reconcileSplitAudioOwner(s)
	}
	a.clearDeferredSplitAudioHandoff(s)
	a.noteSplitAudioChoice(s)
	if !s.globalMuted && (splitAnySlotAttached(s) || splitAnySlotLoading(s)) {
		a.muteMainPlayerForSplit()
	}
	a.applySplitAudioFocus()
	a.publishUI(changeSplitLayout | changeSplitTiles)
}

func splitPresetEqual(a, b splitPreset) bool {
	return a.ID == b.ID && a.Name == b.Name && a.LayoutMode == b.LayoutMode &&
		a.ActiveSlot == b.ActiveSlot && a.UpdatedAt == b.UpdatedAt &&
		slices.Equal(a.Slots, b.Slots)
}

func (a *app) applySplitPresetCore(s *splitWindowState, preset splitPreset, expectedEpoch uint64, hydrate, cancelBeforeCommit bool, readFailedConfigs map[string]bool) (loaded, missing, readFailed int, restoreAborted bool) {
	count := splitLayoutSlotCount(preset.LayoutMode)
	if s == nil || count == 0 {
		return 0, len(preset.Slots), 0, false
	}
	if a.splitRestoreBarrierBlocksEpoch(s, expectedEpoch) {
		return 0, 0, 0, true
	}
	cache := a.splitPresetCacheFor(s)
	resolved := make([]resolvedSplitPresetSlot, 0, len(preset.Slots))
	for _, ref := range preset.Slots {
		if ref.Slot < 0 || ref.Slot >= count {
			missing++
			continue
		}
		ch, cfgID, ok, err := a.resolveSplitPresetSlotWithCache(cache, ref, hydrate, readFailedConfigs)
		if errors.Is(err, errSplitPresetRestorePending) || errors.Is(err, errStoreRestorePending) || (hydrate && a.splitRestoreBarrierBlocksEpoch(s, expectedEpoch)) {
			return 0, 0, 0, true
		}
		if err != nil {
			readFailed++
			continue
		}
		if !ok || ch == nil {
			missing++
			continue
		}
		resolved = append(resolved, resolvedSplitPresetSlot{
			slot:     ref.Slot,
			configID: cfgID,
			channel:  ch.Clone(),
			route:    ref.Route,
		})
	}
	if a.splitRestoreBarrierBlocksEpoch(s, expectedEpoch) {
		return 0, 0, 0, true
	}
	if cancelBeforeCommit {
		s.cancelPresetApplyJob()
	}
	a.commitResolvedSplitPreset(s, preset, resolved)
	return len(resolved), missing, readFailed, false
}

func (a *app) applySplitPresetInMemory(s *splitWindowState, preset splitPreset, expectedEpoch uint64, readFailedConfigs map[string]bool) (loaded, missing, readFailed int, restoreAborted bool) {
	return a.applySplitPresetCore(s, preset, expectedEpoch, false, false, readFailedConfigs)
}

func (a *app) loadSplitPresetChecked(s *splitWindowState, preset splitPreset, expectedEpoch uint64) (loaded, missing, readFailed int, restoreAborted bool) {
	return a.applySplitPresetCore(s, preset, expectedEpoch, true, true, nil)
}

// loadSplitPreset applies a preset to the window: it validates the store restore barrier and
// resolves every slot reference first (aborting without clearing existing tiles if a backup
// restore is pending or advanced the store epoch), then leaves zoom, clears the current slots,
// switches to the saved layout, starts every resolvable channel and restores audio focus.
func (a *app) loadSplitPreset(s *splitWindowState, preset splitPreset) (loaded, missing, readFailed int) {
	loaded, missing, readFailed, _ = a.loadSplitPresetChecked(s, preset, a.storeEpoch.Load())
	return loaded, missing, readFailed
}

// ensureSplitPresetsReadyForEpoch checks the restore/epoch barrier and lazily loads
// the cached preset list when needed. It returns (expectedEpoch, true) on success.
func (a *app) ensureSplitPresetsReadyForEpoch(s *splitWindowState) (uint64, bool) {
	expectedEpoch := a.storeEpoch.Load()
	if s.presetsLoaded {
		expectedEpoch = s.presetsEpoch
	}
	if a.splitRestoreBarrierBlocksEpoch(s, expectedEpoch) {
		return 0, false
	}
	if !s.presetsLoaded {
		a.reloadSplitPresetsIfNeeded(s)
		if !s.presetsLoaded || a.splitRestoreBarrierBlocksEpoch(s, s.presetsEpoch) {
			return 0, false
		}
		expectedEpoch = s.presetsEpoch
	}
	return expectedEpoch, true
}

func (a *app) reportSplitPresetApplyNotice(preset splitPreset, missing, readFailed int) {
	switch {
	case readFailed > 0 && missing > 0:
		a.setNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已加载预设「%s」（%d 个频道读取失败，%d 个频道已失效）", preset.Name, readFailed, missing), true)
	case readFailed > 0:
		a.setNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已加载预设「%s」（%d 个频道读取失败）", preset.Name, readFailed), true)
	case missing > 0:
		a.setInfoNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已加载预设「%s」（%d 个频道已失效）", preset.Name, missing))
	}
}

func (a *app) reportSplitPresetSaveNotice(lang, name string, existed bool, skipped int) {
	if !existed {
		a.setInfoNoticeFor(winScopeSplit, i18n.Tf(lang, "已保存预设「%s」", name))
	} else {
		a.setInfoNoticeFor(winScopeSplit, i18n.Tf(lang, "已更新预设「%s」", name))
	}
	if skipped > 0 {
		a.setInfoNoticeFor(winScopeSplit, i18n.Tf(lang, "已跳过 %d 个临时/本地画面", skipped))
	}
}

// loadSplitPresetByID loads one preset and reports a partial resolution to the split window.
// When a UI dispatcher is installed and the preset references unhydrated SQLite configs, channel
// hydration runs off the UI thread guarded by s.presetApplyGen, s.presetMutateGen, s.slotMutateGen,
// target preset identity, and the store epoch; existing split tiles stay intact until hydration
// succeeds under the current state.
func (a *app) loadSplitPresetByID(s *splitWindowState, id string) {
	if s == nil {
		return
	}
	expectedEpoch, ok := a.ensureSplitPresetsReadyForEpoch(s)
	if !ok {
		s.cancelPresetApplyJob()
		a.setInfoNoticeFor(winScopeSplit, i18n.T(a.settings.language, "正在导入..."))
		return
	}
	idx := splitPresetIndex(s, id)
	if idx < 0 {
		return
	}
	preset := s.presets[idx]
	preset.Slots = slices.Clone(preset.Slots)
	s.cancelPresetApplyJob()
	applyGen := s.presetApplyGen
	mutateGen := s.presetMutateGen
	slotGen := s.slotMutateGen
	presetStillCurrent := func(cur *splitWindowState) bool {
		if cur.presetApplyGen != applyGen || cur.presetMutateGen != mutateGen || cur.slotMutateGen != slotGen {
			return false
		}
		curIdx := splitPresetIndex(cur, preset.ID)
		return curIdx >= 0 && splitPresetEqual(cur.presets[curIdx], preset)
	}

	finishApply := func(cur *splitWindowState, missing, readFailed int, aborted bool) {
		if aborted {
			a.setInfoNoticeFor(winScopeSplit, i18n.T(a.settings.language, "正在导入..."))
			return
		}
		cur.presetMenuOpen = false
		a.publishUI(changeSplitLayout)
		a.reportSplitPresetApplyNotice(preset, missing, readFailed)
	}

	if unhydrated := a.unhydratedSplitConfigsForPreset(preset); len(unhydrated) > 0 && a.hasDispatcher() {
		s.presetMenuOpen = false
		a.publishUI(changeSplitLayout)
		a.hydrateSplitConfigsOffThread(
			s, unhydrated, expectedEpoch,
			func(cancel context.CancelFunc) { s.presetApplyCancel = cancel },
			func(cur *splitWindowState) bool {
				if !presetStillCurrent(cur) {
					return false
				}
				cur.presetApplyCancel = nil
				return true
			},
			func(_ *splitWindowState) { a.setInfoNoticeFor(winScopeSplit, i18n.T(a.settings.language, "正在导入...")) },
			func(cur *splitWindowState, readFailedConfigs map[string]bool) {
				if !presetStillCurrent(cur) {
					return
				}
				_, missing, readFailed, aborted := a.applySplitPresetInMemory(cur, preset, expectedEpoch, readFailedConfigs)
				finishApply(cur, missing, readFailed, aborted)
			},
		)
		return
	}

	_, missing, readFailed, aborted := a.loadSplitPresetChecked(s, preset, expectedEpoch)
	finishApply(s, missing, readFailed, aborted)
}

func (a *app) setSplitPresetModal(s *splitWindowState, open bool, mode splitPresetModalMode, id, name string) {
	if s == nil {
		return
	}
	s.cancelPresetMutateJob()
	if open {
		s.presetMenuOpen, s.presetModalMode = false, mode
	}
	s.presetModalOpen, s.presetModalName, s.presetModalID, s.presetModalErr = open, name, id, ""
	a.publishUI(changeSplitLayout)
}

// openSplitPresetSaveModal opens the compact save dialog for the current layout.
func (a *app) openSplitPresetSaveModal(s *splitWindowState) {
	a.setSplitPresetModal(s, true, splitPresetModalSave, "", "")
}

// openSplitPresetRenameModal opens the compact rename dialog for one preset.
func (a *app) openSplitPresetRenameModal(s *splitWindowState, id string) {
	if idx := splitPresetIndex(s, id); idx >= 0 {
		a.setSplitPresetModal(s, true, splitPresetModalRename, id, s.presets[idx].Name)
	}
}

func (a *app) closeSplitPresetModal(s *splitWindowState) {
	a.setSplitPresetModal(s, false, splitPresetModalSave, "", "")
}

// runSplitPresetHydratedMutation captures an atomic snapshot of the live split layout
// and slots before any off-thread SQLite config hydration, then invokes commit with the
// resolved slot references (either asynchronously after hydration or synchronously when
// all referenced configs are already cached or headless).
func (a *app) runSplitPresetHydratedMutation(
	s *splitWindowState,
	expectedEpoch uint64,
	extraCurrent func(*splitWindowState) bool,
	onRestoreBlocked func(*splitWindowState),
	commit func(cur *splitWindowState, snap splitPresetLiveSnapshot, refs []splitPresetSlotRef, skipped int, collectErr error),
) {
	snap := captureSplitPresetLiveSnapshot(s)
	unhydrated := a.unhydratedSplitConfigsForSnapshot(snap)
	s.cancelPresetMutateJob()
	s.cancelPresetApplyJob()
	if len(unhydrated) > 0 && a.hasDispatcher() {
		mutateGen := s.presetMutateGen
		a.hydrateSplitConfigsOffThread(
			s,
			unhydrated,
			expectedEpoch,
			func(cancel context.CancelFunc) { s.presetMutateCancel = cancel },
			func(cur *splitWindowState) bool {
				if cur.presetMutateGen != mutateGen || (extraCurrent != nil && !extraCurrent(cur)) {
					return false
				}
				cur.presetMutateCancel = nil
				return true
			},
			onRestoreBlocked,
			func(cur *splitWindowState, readFailedConfigs map[string]bool) {
				refs, skipped, cErr := a.collectSplitPresetSlotsFromSnapshot(cur, snap, false, readFailedConfigs)
				commit(cur, snap, refs, skipped, cErr)
			},
		)
		return
	}
	refs, skipped, cErr := a.collectSplitPresetSlotsFromSnapshot(s, snap, true, nil)
	commit(s, snap, refs, skipped, cErr)
}

// submitSplitPresetModal validates and applies the Save/Rename dialog. When a dispatcher is
// installed and saving references unhydrated SQLite configs, channel hydration runs off the UI
// thread before persisting the preset.
func (a *app) submitSplitPresetModal(s *splitWindowState) {
	if s == nil {
		return
	}
	tr := i18n.Translator(a.settings.language)
	name, err := splitPresetValidateName(s.presetModalName)
	if err != nil {
		s.presetModalErr = splitPresetErrorText(tr, err)
		return
	}
	if s.presetModalMode == splitPresetModalRename {
		if err := a.renameSplitPreset(s, s.presetModalID, name); err != nil {
			s.presetModalErr = splitPresetErrorText(tr, err)
			return
		}
		a.setInfoNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已重命名预设「%s」", name))
		a.publishUI(changeSplitLayout)
		a.closeSplitPresetModal(s)
		return
	}
	expectedEpoch, ok := a.ensureSplitPresetsReadyForEpoch(s)
	if !ok {
		s.presetModalErr = splitPresetErrorText(tr, errSplitPresetRestorePending)
		a.publishUI(changeSplitLayout)
		return
	}
	if idx := splitPresetNameIndex(s, name); idx < 0 && len(s.presets) >= maxSplitPresets {
		s.presetModalErr = i18n.Tf(a.settings.language, "预设数量已达上限（%d）", maxSplitPresets)
		a.publishUI(changeSplitLayout)
		return
	}
	setModalErr := func(cur *splitWindowState, msg string) {
		cur.presetModalErr = msg
		a.publishUI(changeSplitLayout)
	}
	a.runSplitPresetHydratedMutation(
		s,
		expectedEpoch,
		func(cur *splitWindowState) bool { return cur.presetModalOpen && cur.presetModalMode == splitPresetModalSave },
		func(cur *splitWindowState) {
			setModalErr(cur, splitPresetErrorText(i18n.Translator(a.settings.language), errSplitPresetRestorePending))
		},
		func(cur *splitWindowState, snap splitPresetLiveSnapshot, refs []splitPresetSlotRef, skipped int, collectErr error) {
			trNow := i18n.Translator(a.settings.language)
			validName, vErr := splitPresetValidateName(cur.presetModalName)
			if vErr != nil {
				setModalErr(cur, splitPresetErrorText(trNow, vErr))
				return
			}
			if collectErr != nil {
				setModalErr(cur, splitPresetErrorText(trNow, collectErr))
				return
			}
			existed := splitPresetNameIndex(cur, validName) >= 0
			preset, skipped, sErr := a.saveSplitPresetCurrentWithRefs(cur, validName, snap.layoutMode, snap.activeSlot, refs, skipped)
			if errors.Is(sErr, errSplitPresetLimitReached) {
				setModalErr(cur, i18n.Tf(a.settings.language, "预设数量已达上限（%d）", maxSplitPresets))
				return
			}
			if sErr != nil {
				setModalErr(cur, splitPresetErrorText(trNow, sErr))
				return
			}
			a.reportSplitPresetSaveNotice(a.settings.language, preset.Name, existed, skipped)
			a.publishUI(changeSplitLayout)
			a.closeSplitPresetModal(cur)
		},
	)
}

// requestOverwriteSplitPreset overwrites preset id with the current layout, hydrating any
// uncached SQLite configs off the UI thread when a dispatcher is active.
func (a *app) requestOverwriteSplitPreset(s *splitWindowState, id, lang string) {
	if s == nil {
		return
	}
	if lang == "" {
		lang = a.settings.language
	}
	reportErr := func(err error) {
		a.setNoticeFor(winScopeSplit, splitPresetErrorText(i18n.Translator(lang), err), true)
	}
	expectedEpoch, ok := a.ensureSplitPresetsReadyForEpoch(s)
	if !ok {
		reportErr(errSplitPresetRestorePending)
		return
	}
	if splitPresetIndex(s, id) < 0 {
		reportErr(splitPresetError("预设不存在"))
		return
	}
	a.runSplitPresetHydratedMutation(
		s,
		expectedEpoch,
		nil,
		func(_ *splitWindowState) { reportErr(errSplitPresetRestorePending) },
		func(cur *splitWindowState, snap splitPresetLiveSnapshot, refs []splitPresetSlotRef, skipped int, collectErr error) {
			curIdx := splitPresetIndex(cur, id)
			if curIdx < 0 {
				reportErr(splitPresetError("预设不存在"))
				return
			}
			if collectErr != nil {
				reportErr(collectErr)
				return
			}
			curName := cur.presets[curIdx].Name
			skipped, oErr := a.overwriteSplitPresetWithRefs(cur, id, snap.layoutMode, snap.activeSlot, refs, skipped)
			if oErr != nil {
				reportErr(oErr)
				return
			}
			a.reportSplitPresetSaveNotice(lang, curName, true, skipped)
		},
	)
}

// mountSplitPresets mounts the toolbar presets popover: save-current, load, overwrite, rename and
// delete for up to maxSplitPresets device-local presets.
func (a *app) mountSplitPresets(w *windowSignals, sw *splitWindowUI, st *splitWindowState, anchor ui.Element) {
	tr := trFunc(w)
	lang := func() string { return string(w.appearance.resolvedLang.Get()) }
	ui.Popover(anchor, sw.presetMenuOpen, func(panel ui.Element) {
		ui.OnCleanup(sw.disarmPresetConfirm)
		panel.Style(s.Width(300), s.MaxWidth(340), s.Padding(10, 12), s.Gap(8))
		panel.OverlayShortcut(0, ui.KeyEscape, func() {
			if sw.presetConfirmArmed() {
				sw.disarmPresetConfirm()
				return
			}
			st.presetMenuOpen = false
			a.publishUI(changeSplitLayout)
		})
		ui.Column().Style(s.Gap(8)).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				splitThemedText(func() string {
					return i18n.Tf(lang(), "分屏预设 (%d/%d)", len(sw.w.split.presets.Get()), maxSplitPresets)
				}, 12.5, 600, func(tk *theme.Tokens) s.Color { return tk.TextHeading }, s.Grow(1), s.MinWidth(0))
				saveBtn := action.Button(tr("保存当前布局…"), action.ButtonProps{Variant: action.Primary, Size: theme.Small}).KeepFocus()
				saveBtn.Disabled(func() bool { return sw.populated.Get() == 0 })
				saveBtn.OnClick(func() {
					sw.disarmPresetConfirm()
					a.openSplitPresetSaveModal(st)
				})
			})
			layout.Divider(layout.DividerProps{})
			ui.Show(func() bool { return len(sw.w.split.presets.Get()) == 0 }, func() {
				splitThemedText(tr("暂无预设"), 12, 0, func(tk *theme.Tokens) s.Color { return tk.TextDescription }, s.Padding(4, 2))
			})
			ui.Show(func() bool { return len(sw.w.split.presets.Get()) > 0 }, func() {
				layout.ScrollArea(layout.ScrollAreaProps{}, func() {
					ui.Column().Style(s.Width(s.Fill), s.Gap(3)).Children(func() {
						ui.For(sw.w.split.presets, func(preset splitPreset) string { return preset.ID }, func(preset splitPreset) {
							a.mountSplitPresetRow(w, sw, st, preset)
						})
					})
				}).Style(s.Width(s.Fill), s.MaxHeight(260))
			})
		})
	})
}

// splitPresetConfirmIcon draws a 24px popover row action button that arms on the first click
// with a distinct warning/danger confirm cue and commits on the second click.
func splitPresetConfirmIcon(
	icon *ui.SVG,
	label, tooltip func() string,
	armed func() bool,
	danger bool,
	onClick func(),
) ui.Element {
	svg := func() *ui.SVG {
		if armed() {
			return lucide.Check()
		}
		return icon
	}
	return splitActionIcon(svg, label, tooltip, func() s.Attr {
		if !armed() {
			return s.Of(
				s.Background(s.Transparent), s.BorderWidth(1), s.BorderColor(s.Transparent),
				s.Hover(s.Background(splitGlassHoverFill)), s.Pressed(s.Background(splitGlassHoverFill)),
			)
		}
		if danger {
			return splitPillFill(splitDangerPillFill, splitDangerPillBorder, splitDangerPillHover)
		}
		return splitPillFill(splitMuteActiveFill, splitMuteActiveBorder, splitMuteActiveHover)
	}, func() s.Color {
		if armed() {
			if danger {
				return splitGlassDangerInk
			}
			return splitMuteActiveIcon
		}
		return splitOverlayIconInk(false, danger)
	}, onClick)
}

// mountSplitPresetRow mounts one saved preset with its load, overwrite,
// rename and delete actions sharing the row.
func (a *app) mountSplitPresetRow(w *windowSignals, sw *splitWindowUI, st *splitWindowState, preset splitPreset) {
	c := ui.Current()
	tr := trFunc(w)
	lang := func() string { return string(w.appearance.resolvedLang.Get()) }
	mountConfirm := func(kind splitPresetConfirmKind, icon *ui.SVG, actionKey, confirmKey string, danger bool, onConfirm func()) {
		armed := func() bool { return sw.isPresetConfirmArmed(kind, preset.ID) }
		tip := func() string {
			if armed() {
				return i18n.T(lang(), confirmKey)
			}
			return i18n.T(lang(), actionKey)
		}
		lbl := func() string { return tip() + " " + preset.Name }
		splitPresetConfirmIcon(icon, lbl, tip, armed, danger, func() {
			if !sw.presetConfirmMatches(kind, preset.ID) {
				sw.armPresetConfirm(c, kind, preset.ID)
				return
			}
			sw.disarmPresetConfirm()
			onConfirm()
		}).KeepFocus()
	}

	row := ui.Row().
		Style(
			s.Width(s.Fill), s.Padding(4, 5), s.Gap(4), s.Align(s.Center), s.Radius(6),
			s.Hover(s.Background(splitPickerHoverFill)),
		)
	row.Children(func() {
		load := ui.ButtonBase().
			Style(
				s.Grow(1), s.MinWidth(0), s.Gap(8), s.Align(s.Center),
				s.Padding(2, 4), s.Radius(4), s.Cursor(s.CursorPointer),
			).
			KeepFocus().
			Label(preset.Name)
		load.Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
				splitThemedText(preset.Name, 12, 500, func(tk *theme.Tokens) s.Color { return tk.Text })
				splitThemedText(func() string {
					return fmt.Sprintf("%s · %d/%d",
						splitLayoutTag(i18n.Translator(lang()), preset.LayoutMode),
						len(preset.Slots), splitLayoutSlotCount(preset.LayoutMode))
				}, 10.5, 0, func(tk *theme.Tokens) s.Color { return tk.TextDescription })
			})
		})
		load.OnClick(func() {
			sw.disarmPresetConfirm()
			a.loadSplitPresetByID(st, preset.ID)
		})

		mountConfirm(splitPresetConfirmOverwrite, lucide.Save(), "覆盖", "再次点击确认覆盖", false, func() {
			a.requestOverwriteSplitPreset(st, preset.ID, lang())
		})

		renameLabel := func() string { return i18n.T(lang(), "重命名") + " " + preset.Name }
		splitGlassIcon(lucide.Pencil(), renameLabel, tr("重命名"), func() bool { return false }, false, func() {
			sw.disarmPresetConfirm()
			a.openSplitPresetRenameModal(st, preset.ID)
		}).KeepFocus()

		mountConfirm(splitPresetConfirmDelete, lucide.Trash2(), "删除", "再次点击确认删除", true, func() {
			if err := a.deleteSplitPreset(st, preset.ID); err != nil {
				a.setNoticeFor(winScopeSplit, splitPresetErrorText(i18n.Translator(lang()), err), true)
				return
			}
			a.setInfoNoticeFor(winScopeSplit, i18n.Tf(lang(), "已删除预设「%s」", preset.Name))
		})
	})
}

// mountSplitPresetModal mounts the compact Save/Rename dialog with validated name input.
func (a *app) mountSplitPresetModal(w *windowSignals, sw *splitWindowUI, st *splitWindowState) {
	tr := trFunc(w)
	lang := func() string { return string(w.appearance.resolvedLang.Get()) }
	title := func() string {
		if st.presetModalMode == splitPresetModalRename {
			return i18n.T(lang(), "重命名预设")
		}
		return i18n.T(lang(), "保存预设")
	}
	submit := func() {
		st.presetModalName = sw.presetName.Peek()
		a.submitSplitPresetModal(st)
		sw.presetErr.Set(st.presetModalErr)
	}
	lobeModalKeyed("sp-preset-modal", sw.presetModalOpen, func() {
		a.closeSplitPresetModal(st)
	}, func() {
		ui.Column().Style(s.Width(380), s.MaxWidth(440), s.Gap(10)).Children(func() {
			lobeModalHeader(title, func() bool { return false }, "sp-preset-modal-close", tr("取消"), func() {
				a.closeSplitPresetModal(st)
			})
			// Field fixes its label once, so the field is remade when the
			// resolved language changes: an OS locale switch under "跟随系统"
			// must relabel the open dialog, title and field alike. The input's
			// text signal lives on the window, outside the dynamic, so what the
			// user already typed survives the remount.
			ui.DynamicOn(func() string {
				return i18n.T(string(w.appearance.resolvedLang.Get()), "预设名称")
			}, func(label string) {
				ui.Field(label, func() {
					in := lobeInput(sw.presetName, tr("输入预设名称"), func() bool { return false }, func() bool {
						return sw.presetErr.Get() != ""
					})
					in.OnSubmit(submit)
					in.AutoFocus()
				})
			})
			ui.Show(func() bool { return sw.presetErr.Get() != "" }, func() {
				ui.Text(sw.presetErr).Style(s.FontSize(11.5), s.TextColor(splitGlassDangerInk))
			})
			ui.Show(func() bool {
				return sw.presetErr.Get() == "" && st.presetModalMode == splitPresetModalSave
			}, func() {
				splitThemedText(func() string {
					name := strings.TrimSpace(sw.presetName.Get())
					if name != "" && splitPresetNameIndex(st, name) >= 0 {
						return i18n.Tf(lang(), "将覆盖同名预设「%s」", name)
					}
					return ""
				}, 11.5, 0, func(tk *theme.Tokens) s.Color { return tk.TextDescription })
			})
			ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8)).Children(func() {
				action.Button(tr("取消"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).OnClick(func() { a.closeSplitPresetModal(st) })
				action.Button(tr("保存"), action.ButtonProps{Variant: action.Primary, Size: theme.Small}).OnClick(submit)
			})
		})
	})
}
