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
	if sw == nil || sw.presetConfirm == nil {
		return false
	}
	cur := sw.presetConfirm.Get()
	return cur.kind == kind && cur.id == id
}

func (sw *splitWindowUI) presetConfirmMatches(kind splitPresetConfirmKind, id string) bool {
	if sw == nil || sw.presetConfirm == nil {
		return false
	}
	cur := sw.presetConfirm.Peek()
	return cur.kind == kind && cur.id == id
}

func (sw *splitWindowUI) disarmPresetConfirm() {
	if sw == nil {
		return
	}
	if sw.presetConfirmCancel != nil {
		sw.presetConfirmCancel()
		sw.presetConfirmCancel = nil
	}
	if sw.presetConfirm != nil && sw.presetConfirm.Peek().kind != splitPresetConfirmNone {
		sw.presetConfirm.Set(splitPresetConfirmState{})
	}
}

func (sw *splitWindowUI) armPresetConfirm(c *ui.Context, kind splitPresetConfirmKind, id string) {
	if sw == nil || sw.presetConfirm == nil {
		return
	}
	if sw.presetConfirmCancel != nil {
		sw.presetConfirmCancel()
		sw.presetConfirmCancel = nil
	}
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

// splitFavoriteForChannel finds the favorite snapshot backing ch.
func (a *app) splitFavoriteForChannel(ch model.Channel) *model.Favorite {
	key := ch.Key()
	url := strings.TrimSpace(ch.URL())
	for i := range a.favorites {
		fav := &a.favorites[i]
		if key != "" && fav.Channel.Key() == key {
			return fav
		}
		if url != "" && strings.TrimSpace(fav.Channel.URL()) == url && fav.Channel.Name() == ch.Name() {
			return fav
		}
	}
	return nil
}

func (a *app) splitPresetRefForSlotInMemory(slot *splitSlot, idx int, readFailedConfigs map[string]bool) (splitPresetSlotRef, bool, error) {
	if slot == nil || slot.channel == nil || slot.trustedLocalFile {
		return splitPresetSlotRef{}, false, nil
	}
	ch := *slot.channel
	if splitPresetLocalTarget(splitSlotRawURL(slot)) {
		return splitPresetSlotRef{}, false, nil
	}
	ref := splitPresetSlotRef{
		Slot:        idx,
		EntryID:     ch.EntryID(),
		ChannelKey:  ch.Key(),
		DisplayName: ch.Name(),
		Route:       slot.activeRoute,
	}
	if slot.configID != "" {
		ref.ConfigID = slot.configID
		_, _, ok, err := a.resolveSplitPresetSlotInMemory(ref, readFailedConfigs)
		if err != nil {
			return splitPresetSlotRef{}, false, err
		}
		if ok {
			return ref, true, nil
		}
	}
	fav := a.splitFavoriteForChannel(ch)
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
	if slot == nil || slot.channel == nil || slot.trustedLocalFile {
		return splitPresetSlotRef{}, false, nil
	}
	if slot.configID != "" {
		cfg := a.findConfigByID(slot.configID)
		switch a.hydrateSplitConfigChannels(cfg) {
		case splitHydrateRestoreBlocked:
			return splitPresetSlotRef{}, false, errSplitPresetRestorePending
		case splitHydrateReadErr:
			return splitPresetSlotRef{}, false, errSplitPresetConfigReadFailed
		}
	}
	return a.splitPresetRefForSlotInMemory(slot, idx, nil)
}

func (a *app) collectSplitPresetSlotsInMemory(s *splitWindowState, readFailedConfigs map[string]bool) ([]splitPresetSlotRef, int, error) {
	if s == nil {
		return nil, 0, nil
	}
	refs := make([]splitPresetSlotRef, 0, splitLayoutSlotCount(s.layoutMode))
	skipped := 0
	for i := 0; i < splitLayoutSlotCount(s.layoutMode); i++ {
		if s.slots[i].channel == nil {
			continue
		}
		ref, ok, err := a.splitPresetRefForSlotInMemory(&s.slots[i], i, readFailedConfigs)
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
	if s == nil {
		return nil, 0, nil
	}
	refs := make([]splitPresetSlotRef, 0, splitLayoutSlotCount(s.layoutMode))
	skipped := 0
	for i := 0; i < splitLayoutSlotCount(s.layoutMode); i++ {
		if s.slots[i].channel == nil {
			continue
		}
		ref, ok, err := a.splitPresetRefForSlot(&s.slots[i], i)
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

// resolveSplitPresetSlotInMemory resolves ref strictly from already-hydrated configs and
// favorites without touching SQLite. Configs recorded in readFailedConfigs report a read error.
func (a *app) resolveSplitPresetSlotInMemory(ref splitPresetSlotRef, readFailedConfigs map[string]bool) (model.Channel, string, bool, error) {
	if ref.ConfigID != "" {
		if readFailedConfigs[ref.ConfigID] {
			return nil, "", false, errSplitPresetConfigReadFailed
		}
		cfg := a.findConfigByID(ref.ConfigID)
		if cfg == nil || cfg.Archive {
			return nil, "", false, nil
		}
		if len(cfg.Channels) == 0 && a.store != nil && !a.channelsLoaded[cfg.ID] {
			return nil, "", false, nil
		}
		var fallback *model.Channel
		for i := range cfg.Channels {
			ch := cfg.Channels[i]
			if ref.EntryID != "" && ch.EntryID() == ref.EntryID {
				return ch, cfg.ID, true, nil
			}
			if ref.ChannelKey != "" && ch.Key() == ref.ChannelKey && fallback == nil {
				copied := ch
				fallback = &copied
			}
		}
		if fallback != nil {
			return *fallback, cfg.ID, true, nil
		}
		return nil, "", false, nil
	}
	for _, fav := range a.favorites {
		if ref.EntryID != "" && (fav.Key == ref.EntryID || fav.Channel.EntryID() == ref.EntryID) {
			return fav.Channel, "", true, nil
		}
		if ref.ChannelKey != "" && fav.Key == ref.ChannelKey {
			return fav.Channel, "", true, nil
		}
	}
	return nil, "", false, nil
}

// resolveSplitPresetSlot resolves a saved reference against the live configs and favorites, so
// refreshed subscription tokens, renamed channels and deleted entries are handled correctly.
func (a *app) resolveSplitPresetSlot(ref splitPresetSlotRef) (model.Channel, string, bool, error) {
	if ref.ConfigID != "" {
		cfg := a.findConfigByID(ref.ConfigID)
		switch a.hydrateSplitConfigChannels(cfg) {
		case splitHydrateRestoreBlocked:
			return nil, "", false, errSplitPresetRestorePending
		case splitHydrateReadErr:
			return nil, "", false, errSplitPresetConfigReadFailed
		case splitHydrateUnavailable:
			return nil, "", false, nil
		}
	}
	return a.resolveSplitPresetSlotInMemory(ref, nil)
}

// splitPresetIndex finds a preset by id.
func splitPresetIndex(s *splitWindowState, id string) int {
	if s == nil {
		return -1
	}
	for i := range s.presets {
		if s.presets[i].ID == id {
			return i
		}
	}
	return -1
}

// splitPresetNameIndex finds a preset by trimmed name, or -1.
func splitPresetNameIndex(s *splitWindowState, name string) int {
	if s == nil {
		return -1
	}
	name = strings.TrimSpace(name)
	for i := range s.presets {
		if strings.TrimSpace(s.presets[i].Name) == name {
			return i
		}
	}
	return -1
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
	}
	a.publishUI(changeSplitLayout)
	return nil
}

func (a *app) saveSplitPresetCurrentWithRefs(s *splitWindowState, name string, refs []splitPresetSlotRef, skipped int) (splitPreset, int, error) {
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
			preset.LayoutMode = s.layoutMode
			preset.ActiveSlot = clampedSplitActiveSlot(s, s.activeSlot)
			preset.Slots = refs
			preset.UpdatedAt = now
			saved = *preset
			return next
		}
		saved = splitPreset{
			ID:         store.NewID("spr"),
			Name:       name,
			LayoutMode: s.layoutMode,
			ActiveSlot: clampedSplitActiveSlot(s, s.activeSlot),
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

func (a *app) saveSplitPresetCurrent(s *splitWindowState, name string) (splitPreset, int, error) {
	if s != nil {
		s.cancelPresetMutateJob()
	}
	if a.storeRestorePending.Load() {
		return splitPreset{}, 0, errSplitPresetRestorePending
	}
	a.reloadSplitPresetsIfNeeded(s)
	name, err := splitPresetValidateName(name)
	if err != nil {
		return splitPreset{}, 0, err
	}
	refs, skipped, err := a.collectSplitPresetSlots(s)
	if err != nil {
		return splitPreset{}, skipped, err
	}
	return a.saveSplitPresetCurrentWithRefs(s, name, refs, skipped)
}

func (a *app) overwriteSplitPresetWithRefs(s *splitWindowState, id string, refs []splitPresetSlotRef, skipped int) (int, error) {
	idx := splitPresetIndex(s, id)
	if idx < 0 {
		return 0, splitPresetError("预设不存在")
	}
	if len(refs) == 0 {
		return skipped, splitPresetError("该布局下没有可保存的画面")
	}
	err := a.commitSplitPresets(s, func(next []splitPreset) []splitPreset {
		preset := &next[idx]
		preset.LayoutMode = s.layoutMode
		preset.ActiveSlot = clampedSplitActiveSlot(s, s.activeSlot)
		preset.Slots = refs
		preset.UpdatedAt = timeNowUnix()
		return next
	})
	return skipped, err
}

// overwriteSplitPreset replaces a preset's saved layout with the current one, keeping its name.
func (a *app) overwriteSplitPreset(s *splitWindowState, id string) (int, error) {
	if s != nil {
		s.cancelPresetMutateJob()
	}
	if a.storeRestorePending.Load() {
		return 0, errSplitPresetRestorePending
	}
	a.reloadSplitPresetsIfNeeded(s)
	idx := splitPresetIndex(s, id)
	if idx < 0 {
		return 0, splitPresetError("预设不存在")
	}
	refs, skipped, err := a.collectSplitPresetSlots(s)
	if err != nil {
		return skipped, err
	}
	return a.overwriteSplitPresetWithRefs(s, id, refs, skipped)
}

// renameSplitPreset renames a preset, rejecting duplicates of another preset.
func (a *app) renameSplitPreset(s *splitWindowState, id, name string) error {
	if s != nil {
		s.cancelPresetMutateJob()
	}
	a.reloadSplitPresetsIfNeeded(s)
	idx := splitPresetIndex(s, id)
	if idx < 0 {
		return splitPresetError("预设不存在")
	}
	name, err := splitPresetValidateName(name)
	if err != nil {
		return err
	}
	if other := splitPresetNameIndex(s, name); other >= 0 && other != idx {
		return splitPresetError("已存在同名预设")
	}
	return a.commitSplitPresets(s, func(next []splitPreset) []splitPreset {
		next[idx].Name = name
		next[idx].UpdatedAt = timeNowUnix()
		return next
	})
}

// deleteSplitPreset removes one saved preset.
func (a *app) deleteSplitPreset(s *splitWindowState, id string) error {
	if s != nil {
		s.cancelPresetMutateJob()
	}
	a.reloadSplitPresetsIfNeeded(s)
	idx := splitPresetIndex(s, id)
	if idx < 0 {
		return splitPresetError("预设不存在")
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

func (a *app) unhydratedSplitConfigsForLiveSlots(s *splitWindowState) []*model.Config {
	if s == nil {
		return nil
	}
	count := splitLayoutSlotCount(s.layoutMode)
	ids := make([]string, 0, count)
	for i := 0; i < count; i++ {
		slot := &s.slots[i]
		if slot.channel != nil && !slot.trustedLocalFile && slot.configID != "" && !splitPresetLocalTarget(splitSlotRawURL(slot)) {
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
	if a.splitRestoreBarrierBlocksEpoch(s, expectedEpoch) {
		if onRestoreBlocked != nil {
			onRestoreBlocked(s)
		}
		return
	}
	if !a.beginStoreWrite() {
		return
	}
	if a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
		a.endStoreWrite()
		if onRestoreBlocked != nil {
			onRestoreBlocked(s)
		}
		return
	}
	jobs := make([]splitAsyncConfigHydrateJob, 0, len(configs))
	for _, cfg := range configs {
		jobs = append(jobs, splitAsyncConfigHydrateJob{target: a.captureConfigChannelLoad(cfg)})
	}
	winGen := s.windowGen
	st := a.store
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
			fresh, err := a.readSplitConfigOffThread(st, expectedEpoch, jobs[i].target.id)
			if err == nil {
				if fresh == nil || fresh.ID != jobs[i].target.id || fresh.Archive || fresh.Rev < jobs[i].target.rev {
					err = store.ErrConfigConflict
				} else {
					fresh.NormalizeDefaults()
				}
			}
			jobs[i].fresh = fresh
			jobs[i].err = err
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
				if onRestoreBlocked != nil {
					onRestoreBlocked(cur)
				}
				return
			}
			var readFailed map[string]bool
			for _, job := range jobs {
				if a.channelsLoaded[job.target.id] {
					continue
				}
				if job.err != nil {
					if errors.Is(job.err, errStoreRestorePending) || a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
						if onRestoreBlocked != nil {
							onRestoreBlocked(cur)
						}
						return
					}
					if errors.Is(job.err, sql.ErrNoRows) {
						continue
					}
					if readFailed == nil {
						readFailed = make(map[string]bool)
					}
					readFailed[job.target.id] = true
					continue
				}
				if !a.configChannelLoadCurrent(job.target) {
					if curCfg := a.findConfigByID(job.target.id); curCfg == nil || curCfg.Archive {
						continue
					}
					if readFailed == nil {
						readFailed = make(map[string]bool)
					}
					readFailed[job.target.id] = true
					continue
				}
				a.installConfigChannels(job.target.id, job.target.rev, job.fresh)
			}
			if a.splitRestoreBarrierBlocksEpoch(cur, expectedEpoch) {
				if onRestoreBlocked != nil {
					onRestoreBlocked(cur)
				}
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
	for _, r := range resolved {
		a.assignSplitSlotChannelAtRoute(r.slot, r.configID, r.channel, r.route, false)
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
	if splitAnySlotAttached(s) || splitAnySlotLoading(s) {
		a.muteMainPlayerForSplit()
	}
	a.applySplitAudioFocus()
	a.publishUI(changeSplitLayout | changeSplitTiles)
}

func (a *app) applySplitPresetInMemory(s *splitWindowState, preset splitPreset, expectedEpoch uint64, readFailedConfigs map[string]bool) (loaded, missing, readFailed int, restoreAborted bool) {
	count := splitLayoutSlotCount(preset.LayoutMode)
	if s == nil || count == 0 {
		return 0, len(preset.Slots), 0, false
	}
	if a.splitRestoreBarrierBlocksEpoch(s, expectedEpoch) {
		return 0, 0, 0, true
	}
	resolved := make([]resolvedSplitPresetSlot, 0, len(preset.Slots))
	for _, ref := range preset.Slots {
		if ref.Slot < 0 || ref.Slot >= count {
			missing++
			continue
		}
		ch, cfgID, ok, err := a.resolveSplitPresetSlotInMemory(ref, readFailedConfigs)
		if err != nil {
			if errors.Is(err, errSplitPresetRestorePending) || errors.Is(err, errStoreRestorePending) {
				return 0, 0, 0, true
			}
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
	a.commitResolvedSplitPreset(s, preset, resolved)
	return len(resolved), missing, readFailed, false
}

func (a *app) loadSplitPresetChecked(s *splitWindowState, preset splitPreset, expectedEpoch uint64) (loaded, missing, readFailed int, restoreAborted bool) {
	count := splitLayoutSlotCount(preset.LayoutMode)
	if s == nil || count == 0 {
		return 0, len(preset.Slots), 0, false
	}
	if a.splitRestoreBarrierBlocksEpoch(s, expectedEpoch) {
		return 0, 0, 0, true
	}
	resolved := make([]resolvedSplitPresetSlot, 0, len(preset.Slots))
	for _, ref := range preset.Slots {
		if ref.Slot < 0 || ref.Slot >= count {
			missing++
			continue
		}
		ch, cfgID, ok, err := a.resolveSplitPresetSlot(ref)
		if errors.Is(err, errSplitPresetRestorePending) || errors.Is(err, errStoreRestorePending) || a.splitRestoreBarrierBlocksEpoch(s, expectedEpoch) {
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
	s.cancelPresetApplyJob()
	a.commitResolvedSplitPreset(s, preset, resolved)
	return len(resolved), missing, readFailed, false
}

// loadSplitPreset applies a preset to the window: it validates the store restore barrier and
// resolves every slot reference first (aborting without clearing existing tiles if a backup
// restore is pending or advanced the store epoch), then leaves zoom, clears the current slots,
// switches to the saved layout, starts every resolvable channel and restores audio focus.
func (a *app) loadSplitPreset(s *splitWindowState, preset splitPreset) (loaded, missing, readFailed int) {
	loaded, missing, readFailed, _ = a.loadSplitPresetChecked(s, preset, a.storeEpoch.Load())
	return loaded, missing, readFailed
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

// loadSplitPresetByID loads one preset and reports a partial resolution to the split window.
// When a UI dispatcher is installed and the preset references unhydrated SQLite configs, channel
// hydration runs off the UI thread guarded by s.presetApplyGen and the store epoch; existing
// split tiles stay intact until hydration succeeds under the current epoch.
func (a *app) loadSplitPresetByID(s *splitWindowState, id string) {
	if s == nil {
		return
	}
	expectedEpoch := a.storeEpoch.Load()
	if s.presetsLoaded {
		expectedEpoch = s.presetsEpoch
	}
	if a.splitRestoreBarrierBlocksEpoch(s, expectedEpoch) {
		s.cancelPresetApplyJob()
		a.setInfoNoticeFor(winScopeSplit, i18n.T(a.settings.language, "正在导入..."))
		return
	}
	if !s.presetsLoaded {
		a.reloadSplitPresetsIfNeeded(s)
		if !s.presetsLoaded || a.splitRestoreBarrierBlocksEpoch(s, s.presetsEpoch) {
			s.cancelPresetApplyJob()
			a.setInfoNoticeFor(winScopeSplit, i18n.T(a.settings.language, "正在导入..."))
			return
		}
		expectedEpoch = s.presetsEpoch
	}
	idx := splitPresetIndex(s, id)
	if idx < 0 {
		return
	}
	preset := s.presets[idx]
	s.cancelPresetApplyJob()
	applyGen := s.presetApplyGen

	unhydrated := a.unhydratedSplitConfigsForPreset(preset)
	if len(unhydrated) > 0 && a.hasDispatcher() {
		s.presetMenuOpen = false
		a.publishUI(changeSplitLayout)
		a.hydrateSplitConfigsOffThread(
			s,
			unhydrated,
			expectedEpoch,
			func(cancel context.CancelFunc) { s.presetApplyCancel = cancel },
			func(cur *splitWindowState) bool {
				if cur.presetApplyGen != applyGen {
					return false
				}
				cur.presetApplyCancel = nil
				return true
			},
			func(_ *splitWindowState) {
				a.setInfoNoticeFor(winScopeSplit, i18n.T(a.settings.language, "正在导入..."))
			},
			func(cur *splitWindowState, readFailedConfigs map[string]bool) {
				_, missing, readFailed, aborted := a.applySplitPresetInMemory(cur, preset, expectedEpoch, readFailedConfigs)
				if aborted {
					a.setInfoNoticeFor(winScopeSplit, i18n.T(a.settings.language, "正在导入..."))
					return
				}
				cur.presetMenuOpen = false
				a.publishUI(changeSplitLayout)
				a.reportSplitPresetApplyNotice(preset, missing, readFailed)
			},
		)
		return
	}

	_, missing, readFailed, aborted := a.loadSplitPresetChecked(s, preset, expectedEpoch)
	if aborted {
		a.setInfoNoticeFor(winScopeSplit, i18n.T(a.settings.language, "正在导入..."))
		return
	}
	s.presetMenuOpen = false
	a.publishUI(changeSplitLayout)
	a.reportSplitPresetApplyNotice(preset, missing, readFailed)
}

func (a *app) setSplitPresetModal(s *splitWindowState, open bool, mode splitPresetModalMode, id, name string) {
	if s == nil {
		return
	}
	s.cancelPresetMutateJob()
	if open {
		s.presetMenuOpen = false
		s.presetModalMode = mode
	}
	s.presetModalOpen = open
	s.presetModalName = name
	s.presetModalID = id
	s.presetModalErr = ""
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
	switch s.presetModalMode {
	case splitPresetModalRename:
		if err := a.renameSplitPreset(s, s.presetModalID, name); err != nil {
			s.presetModalErr = splitPresetErrorText(tr, err)
			return
		}
		a.setInfoNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已重命名预设「%s」", name))
		a.publishUI(changeSplitLayout)
		a.closeSplitPresetModal(s)
		return
	default:
		expectedEpoch := a.storeEpoch.Load()
		if s.presetsLoaded {
			expectedEpoch = s.presetsEpoch
		}
		if a.splitRestoreBarrierBlocksEpoch(s, expectedEpoch) {
			s.presetModalErr = splitPresetErrorText(tr, errSplitPresetRestorePending)
			a.publishUI(changeSplitLayout)
			return
		}
		if !s.presetsLoaded {
			a.reloadSplitPresetsIfNeeded(s)
			if !s.presetsLoaded || a.splitRestoreBarrierBlocksEpoch(s, s.presetsEpoch) {
				s.presetModalErr = splitPresetErrorText(tr, errSplitPresetRestorePending)
				a.publishUI(changeSplitLayout)
				return
			}
			expectedEpoch = s.presetsEpoch
		}
		if idx := splitPresetNameIndex(s, name); idx < 0 && len(s.presets) >= maxSplitPresets {
			s.presetModalErr = i18n.Tf(a.settings.language, "预设数量已达上限（%d）", maxSplitPresets)
			a.publishUI(changeSplitLayout)
			return
		}
		unhydrated := a.unhydratedSplitConfigsForLiveSlots(s)
		s.cancelPresetMutateJob()
		if len(unhydrated) > 0 && a.hasDispatcher() {
			mutateGen := s.presetMutateGen
			a.hydrateSplitConfigsOffThread(
				s,
				unhydrated,
				expectedEpoch,
				func(cancel context.CancelFunc) { s.presetMutateCancel = cancel },
				func(cur *splitWindowState) bool {
					if cur.presetMutateGen != mutateGen || !cur.presetModalOpen || cur.presetModalMode != splitPresetModalSave {
						return false
					}
					cur.presetMutateCancel = nil
					return true
				},
				func(cur *splitWindowState) {
					cur.presetModalErr = splitPresetErrorText(i18n.Translator(a.settings.language), errSplitPresetRestorePending)
					a.publishUI(changeSplitLayout)
				},
				func(cur *splitWindowState, readFailedConfigs map[string]bool) {
					trNow := i18n.Translator(a.settings.language)
					validName, vErr := splitPresetValidateName(cur.presetModalName)
					if vErr != nil {
						cur.presetModalErr = splitPresetErrorText(trNow, vErr)
						a.publishUI(changeSplitLayout)
						return
					}
					existed := splitPresetNameIndex(cur, validName) >= 0
					refs, skipped, cErr := a.collectSplitPresetSlotsInMemory(cur, readFailedConfigs)
					if cErr != nil {
						cur.presetModalErr = splitPresetErrorText(trNow, cErr)
						a.publishUI(changeSplitLayout)
						return
					}
					preset, skipped, sErr := a.saveSplitPresetCurrentWithRefs(cur, validName, refs, skipped)
					if errors.Is(sErr, errSplitPresetLimitReached) {
						cur.presetModalErr = i18n.Tf(a.settings.language, "预设数量已达上限（%d）", maxSplitPresets)
						a.publishUI(changeSplitLayout)
						return
					}
					if sErr != nil {
						cur.presetModalErr = splitPresetErrorText(trNow, sErr)
						a.publishUI(changeSplitLayout)
						return
					}
					if !existed {
						a.setInfoNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已保存预设「%s」", preset.Name))
					} else {
						a.setInfoNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已更新预设「%s」", preset.Name))
					}
					if skipped > 0 {
						a.setInfoNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已跳过 %d 个临时/本地画面", skipped))
					}
					a.publishUI(changeSplitLayout)
					a.closeSplitPresetModal(cur)
				},
			)
			return
		}
		existed := splitPresetNameIndex(s, name) >= 0
		preset, skipped, err := a.saveSplitPresetCurrent(s, name)
		if errors.Is(err, errSplitPresetLimitReached) {
			s.presetModalErr = i18n.Tf(a.settings.language, "预设数量已达上限（%d）", maxSplitPresets)
			return
		}
		if err != nil {
			s.presetModalErr = splitPresetErrorText(tr, err)
			return
		}
		if !existed {
			a.setInfoNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已保存预设「%s」", preset.Name))
		} else {
			a.setInfoNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已更新预设「%s」", preset.Name))
		}
		if skipped > 0 {
			a.setInfoNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已跳过 %d 个临时/本地画面", skipped))
		}
	}
	a.publishUI(changeSplitLayout)
	a.closeSplitPresetModal(s)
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
	expectedEpoch := a.storeEpoch.Load()
	if s.presetsLoaded {
		expectedEpoch = s.presetsEpoch
	}
	if a.splitRestoreBarrierBlocksEpoch(s, expectedEpoch) {
		a.setNoticeFor(winScopeSplit, splitPresetErrorText(i18n.Translator(lang), errSplitPresetRestorePending), true)
		return
	}
	if !s.presetsLoaded {
		a.reloadSplitPresetsIfNeeded(s)
		if !s.presetsLoaded || a.splitRestoreBarrierBlocksEpoch(s, s.presetsEpoch) {
			a.setNoticeFor(winScopeSplit, splitPresetErrorText(i18n.Translator(lang), errSplitPresetRestorePending), true)
			return
		}
		expectedEpoch = s.presetsEpoch
	}
	idx := splitPresetIndex(s, id)
	if idx < 0 {
		a.setNoticeFor(winScopeSplit, splitPresetErrorText(i18n.Translator(lang), splitPresetError("预设不存在")), true)
		return
	}
	presetName := s.presets[idx].Name
	unhydrated := a.unhydratedSplitConfigsForLiveSlots(s)
	s.cancelPresetMutateJob()
	if len(unhydrated) > 0 && a.hasDispatcher() {
		mutateGen := s.presetMutateGen
		a.hydrateSplitConfigsOffThread(
			s,
			unhydrated,
			expectedEpoch,
			func(cancel context.CancelFunc) { s.presetMutateCancel = cancel },
			func(cur *splitWindowState) bool {
				if cur.presetMutateGen != mutateGen {
					return false
				}
				cur.presetMutateCancel = nil
				return true
			},
			func(_ *splitWindowState) {
				a.setNoticeFor(winScopeSplit, splitPresetErrorText(i18n.Translator(lang), errSplitPresetRestorePending), true)
			},
			func(cur *splitWindowState, readFailedConfigs map[string]bool) {
				curIdx := splitPresetIndex(cur, id)
				if curIdx < 0 {
					a.setNoticeFor(winScopeSplit, splitPresetErrorText(i18n.Translator(lang), splitPresetError("预设不存在")), true)
					return
				}
				curName := cur.presets[curIdx].Name
				refs, skipped, cErr := a.collectSplitPresetSlotsInMemory(cur, readFailedConfigs)
				if cErr != nil {
					a.setNoticeFor(winScopeSplit, splitPresetErrorText(i18n.Translator(lang), cErr), true)
					return
				}
				skipped, oErr := a.overwriteSplitPresetWithRefs(cur, id, refs, skipped)
				if oErr != nil {
					a.setNoticeFor(winScopeSplit, splitPresetErrorText(i18n.Translator(lang), oErr), true)
					return
				}
				a.setInfoNoticeFor(winScopeSplit, i18n.Tf(lang, "已更新预设「%s」", curName))
				if skipped > 0 {
					a.setInfoNoticeFor(winScopeSplit, i18n.Tf(lang, "已跳过 %d 个临时/本地画面", skipped))
				}
			},
		)
		return
	}
	skipped, err := a.overwriteSplitPreset(s, id)
	if err != nil {
		a.setNoticeFor(winScopeSplit, splitPresetErrorText(i18n.Translator(lang), err), true)
		return
	}
	a.setInfoNoticeFor(winScopeSplit, i18n.Tf(lang, "已更新预设「%s」", presetName))
	if skipped > 0 {
		a.setInfoNoticeFor(winScopeSplit, i18n.Tf(lang, "已跳过 %d 个临时/本地画面", skipped))
	}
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
				ui.Text(func() string {
					return i18n.Tf(lang(), "分屏预设 (%d/%d)", len(sw.w.split.presets.Get()), maxSplitPresets)
				}).Style(
					s.FontSize(12.5), s.FontWeight(600), s.Grow(1), s.MinWidth(0), s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }),
				)
				saveBtn := action.Button(tr("保存当前布局…"), action.ButtonProps{
					Variant: action.Primary,
					Size:    theme.Small,
				}).KeepFocus()
				saveBtn.Disabled(func() bool { return sw.populated.Get() == 0 })
				saveBtn.OnClick(func() {
					sw.disarmPresetConfirm()
					a.openSplitPresetSaveModal(st)
				})
			})
			layout.Divider(layout.DividerProps{})
			ui.Show(func() bool { return len(sw.w.split.presets.Get()) == 0 }, func() {
				ui.Text(tr("暂无预设")).Style(
					s.FontSize(12), s.Padding(4, 2),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
				)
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
	b := ui.ButtonBase().
		Style(
			s.Width(24), s.Height(24), s.Radius(6),
			s.Align(s.Center), s.Justify(s.Center),
			s.Cursor(s.CursorPointer),
			s.Dynamic(func() s.Attr {
				if armed() {
					if danger {
						return s.Of(
							s.Background(splitDangerPillFill),
							s.BorderWidth(1), s.BorderColor(splitDangerPillBorder),
							s.Hover(s.Background(splitDangerPillHover), s.BorderColor(splitDangerPillBorder)),
							s.Pressed(s.Background(splitDangerPillHover), s.BorderColor(splitDangerPillBorder)),
						)
					}
					return s.Of(
						s.Background(splitMuteActiveFill),
						s.BorderWidth(1), s.BorderColor(splitMuteActiveBorder),
						s.Hover(s.Background(splitMuteActiveHover), s.BorderColor(splitMuteActiveBorder)),
						s.Pressed(s.Background(splitMuteActiveHover), s.BorderColor(splitMuteActiveBorder)),
					)
				}
				return s.Of(
					s.Background(s.Transparent),
					s.BorderWidth(1), s.BorderColor(s.Transparent),
					s.Hover(s.Background(splitGlassHoverFill)),
					s.Pressed(s.Background(splitGlassHoverFill)),
				)
			}),
		).
		Label(label)
	b.Tooltip(tooltip)
	b.Children(func() {
		ui.Icon(func() *ui.SVG {
			if armed() {
				return lucide.Check()
			}
			return icon
		}).Style(
			s.FontSize(14),
			s.Dynamic(func() s.Attr {
				if armed() {
					if danger {
						return s.TextColor(splitGlassDangerInk)
					}
					return s.TextColor(splitMuteActiveIcon)
				}
				return s.TextColor(splitOverlayIconInk(false, danger))
			}),
		)
	})
	if onClick != nil {
		b.OnClick(onClick)
	}
	return b
}

// mountSplitPresetRow mounts one saved preset with its load, overwrite,
// rename and delete actions sharing the row.
func (a *app) mountSplitPresetRow(w *windowSignals, sw *splitWindowUI, st *splitWindowState, preset splitPreset) {
	c := ui.Current()
	tr := trFunc(w)
	lang := func() string { return string(w.appearance.resolvedLang.Get()) }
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
				ui.Text(preset.Name).Style(
					s.FontSize(12), s.FontWeight(500), s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
				)
				ui.Text(func() string {
					return fmt.Sprintf("%s · %d/%d",
						splitLayoutTag(i18n.Translator(lang()), preset.LayoutMode),
						len(preset.Slots), splitLayoutSlotCount(preset.LayoutMode))
				}).Style(
					s.FontSize(10.5), s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
				)
			})
		})
		load.OnClick(func() {
			sw.disarmPresetConfirm()
			a.loadSplitPresetByID(st, preset.ID)
		})

		overwriteArmed := func() bool { return sw.isPresetConfirmArmed(splitPresetConfirmOverwrite, preset.ID) }
		overwriteLabel := func() string {
			if overwriteArmed() {
				return i18n.T(lang(), "再次点击确认覆盖") + " " + preset.Name
			}
			return i18n.T(lang(), "覆盖") + " " + preset.Name
		}
		overwriteTooltip := func() string {
			if overwriteArmed() {
				return i18n.T(lang(), "再次点击确认覆盖")
			}
			return i18n.T(lang(), "覆盖")
		}
		splitPresetConfirmIcon(lucide.Save(), overwriteLabel, overwriteTooltip, overwriteArmed, false, func() {
			if !sw.presetConfirmMatches(splitPresetConfirmOverwrite, preset.ID) {
				sw.armPresetConfirm(c, splitPresetConfirmOverwrite, preset.ID)
				return
			}
			sw.disarmPresetConfirm()
			a.requestOverwriteSplitPreset(st, preset.ID, lang())
		}).KeepFocus()

		renameLabel := func() string { return i18n.T(lang(), "重命名") + " " + preset.Name }
		splitGlassIcon(lucide.Pencil(), renameLabel, tr("重命名"), func() bool { return false }, false, func() {
			sw.disarmPresetConfirm()
			a.openSplitPresetRenameModal(st, preset.ID)
		}).KeepFocus()

		deleteArmed := func() bool { return sw.isPresetConfirmArmed(splitPresetConfirmDelete, preset.ID) }
		deleteLabel := func() string {
			if deleteArmed() {
				return i18n.T(lang(), "再次点击确认删除") + " " + preset.Name
			}
			return i18n.T(lang(), "删除") + " " + preset.Name
		}
		deleteTooltip := func() string {
			if deleteArmed() {
				return i18n.T(lang(), "再次点击确认删除")
			}
			return i18n.T(lang(), "删除")
		}
		splitPresetConfirmIcon(lucide.Trash2(), deleteLabel, deleteTooltip, deleteArmed, true, func() {
			if !sw.presetConfirmMatches(splitPresetConfirmDelete, preset.ID) {
				sw.armPresetConfirm(c, splitPresetConfirmDelete, preset.ID)
				return
			}
			sw.disarmPresetConfirm()
			if err := a.deleteSplitPreset(st, preset.ID); err != nil {
				a.setNoticeFor(winScopeSplit, splitPresetErrorText(i18n.Translator(lang()), err), true)
				return
			}
			a.setInfoNoticeFor(winScopeSplit, i18n.Tf(lang(), "已删除预设「%s」", preset.Name))
		}).KeepFocus()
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
				ui.Text(func() string {
					name := strings.TrimSpace(sw.presetName.Get())
					if name != "" && splitPresetNameIndex(st, name) >= 0 {
						return i18n.Tf(lang(), "将覆盖同名预设「%s」", name)
					}
					return ""
				}).Style(
					s.FontSize(11.5),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
				)
			})
			ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8)).Children(func() {
				action.Button(tr("取消"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).OnClick(func() { a.closeSplitPresetModal(st) })
				action.Button(tr("保存"), action.ButtonProps{
					Variant: action.Primary,
					Size:    theme.Small,
				}).OnClick(submit)
			})
		})
	})
}
