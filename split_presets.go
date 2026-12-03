package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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
	errSplitPresetNameEmpty   splitPresetError = "预设名称不能为空"
	errSplitPresetNameTooLong splitPresetError = "预设名称不能超过 64 个字符"
	errSplitPresetNameInvalid splitPresetError = "预设名称包含无效字符"
)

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
	if s == nil {
		return
	}
	epoch := a.storeEpoch.Load()
	if s.presetsLoaded && s.presetsEpoch == epoch {
		return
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

// splitPresetRefForSlot builds one credential-free slot reference, or reports that the tile is
// ephemeral/local and must be skipped. Config-backed and favorite-backed channels are kept;
// browser-sniffed or file-picker tiles that resolve to neither are not.
func (a *app) splitPresetRefForSlot(slot *splitSlot, idx int) (splitPresetSlotRef, bool) {
	if slot == nil || slot.channel == nil || slot.trustedLocalFile {
		return splitPresetSlotRef{}, false
	}
	ch := *slot.channel
	if splitPresetLocalTarget(splitSlotRawURL(slot)) {
		return splitPresetSlotRef{}, false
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
		if _, _, ok := a.resolveSplitPresetSlot(ref); ok {
			return ref, true
		}
	}
	fav := a.splitFavoriteForChannel(ch)
	if fav == nil {
		return splitPresetSlotRef{}, false
	}
	ref.ConfigID = ""
	if ref.EntryID == "" || ref.EntryID != fav.Channel.EntryID() {
		ref.EntryID = fav.Key
	}
	return ref, true
}

// collectSplitPresetSlots gathers the visible layout's saveable slots and counts the skipped
// ephemeral/local ones.
func (a *app) collectSplitPresetSlots(s *splitWindowState) ([]splitPresetSlotRef, int) {
	if s == nil {
		return nil, 0
	}
	refs := make([]splitPresetSlotRef, 0, splitLayoutSlotCount(s.layoutMode))
	skipped := 0
	for i := 0; i < splitLayoutSlotCount(s.layoutMode); i++ {
		if s.slots[i].channel == nil {
			continue
		}
		if ref, ok := a.splitPresetRefForSlot(&s.slots[i], i); ok {
			refs = append(refs, ref)
		} else {
			skipped++
		}
	}
	return refs, skipped
}

// resolveSplitPresetSlot resolves a saved reference against the live configs and favorites, so
// refreshed subscription tokens, renamed channels and deleted entries are handled correctly.
func (a *app) resolveSplitPresetSlot(ref splitPresetSlotRef) (model.Channel, string, bool) {
	if ref.ConfigID != "" {
		cfg := a.findConfigByID(ref.ConfigID)
		if cfg == nil || cfg.Archive {
			return nil, "", false
		}
		var fallback *model.Channel
		for i := range cfg.Channels {
			ch := cfg.Channels[i]
			if ref.EntryID != "" && ch.EntryID() == ref.EntryID {
				return ch, cfg.ID, true
			}
			if ref.ChannelKey != "" && ch.Key() == ref.ChannelKey && fallback == nil {
				copied := ch
				fallback = &copied
			}
		}
		if fallback != nil {
			return *fallback, cfg.ID, true
		}
		return nil, "", false
	}
	for _, fav := range a.favorites {
		if ref.EntryID != "" && (fav.Key == ref.EntryID || fav.Channel.EntryID() == ref.EntryID) {
			return fav.Channel, "", true
		}
		if ref.ChannelKey != "" && fav.Key == ref.ChannelKey {
			return fav.Channel, "", true
		}
	}
	return nil, "", false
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
func (a *app) saveSplitPresetCurrent(s *splitWindowState, name string) (splitPreset, int, error) {
	a.reloadSplitPresetsIfNeeded(s)
	name, err := splitPresetValidateName(name)
	if err != nil {
		return splitPreset{}, 0, err
	}
	refs, skipped := a.collectSplitPresetSlots(s)
	if len(refs) == 0 {
		return splitPreset{}, skipped, splitPresetError("该布局下没有可保存的画面")
	}
	idx := splitPresetNameIndex(s, name)
	if idx < 0 && len(s.presets) >= maxSplitPresets {
		return splitPreset{}, skipped, errSplitPresetLimitReached
	}
	now := timeNowUnix()
	if idx >= 0 {
		previous := s.presets[idx]
		preset := &s.presets[idx]
		preset.Name = name
		preset.LayoutMode = s.layoutMode
		preset.ActiveSlot = clampedSplitActiveSlot(s, s.activeSlot)
		preset.Slots = refs
		preset.UpdatedAt = now
		if err := a.persistSplitPresets(s); err != nil {
			s.presets[idx] = previous
			return splitPreset{}, skipped, err
		}
		return *preset, skipped, nil
	}
	preset := splitPreset{
		ID:         store.NewID("spr"),
		Name:       name,
		LayoutMode: s.layoutMode,
		ActiveSlot: clampedSplitActiveSlot(s, s.activeSlot),
		Slots:      refs,
		UpdatedAt:  now,
	}
	s.presets = append(s.presets, preset)
	if err := a.persistSplitPresets(s); err != nil {
		s.presets = s.presets[:len(s.presets)-1]
		return splitPreset{}, skipped, err
	}
	return preset, skipped, nil
}

// overwriteSplitPreset replaces a preset's saved layout with the current one, keeping its name.
func (a *app) overwriteSplitPreset(s *splitWindowState, id string) (int, error) {
	a.reloadSplitPresetsIfNeeded(s)
	idx := splitPresetIndex(s, id)
	if idx < 0 {
		return 0, splitPresetError("预设不存在")
	}
	refs, skipped := a.collectSplitPresetSlots(s)
	if len(refs) == 0 {
		return skipped, splitPresetError("该布局下没有可保存的画面")
	}
	previous := s.presets[idx]
	preset := &s.presets[idx]
	preset.LayoutMode = s.layoutMode
	preset.ActiveSlot = clampedSplitActiveSlot(s, s.activeSlot)
	preset.Slots = refs
	preset.UpdatedAt = timeNowUnix()
	if err := a.persistSplitPresets(s); err != nil {
		s.presets[idx] = previous
		return skipped, err
	}
	return skipped, nil
}

// renameSplitPreset renames a preset, rejecting duplicates of another preset.
func (a *app) renameSplitPreset(s *splitWindowState, id, name string) error {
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
	previous := s.presets[idx]
	s.presets[idx].Name = name
	s.presets[idx].UpdatedAt = timeNowUnix()
	if err := a.persistSplitPresets(s); err != nil {
		s.presets[idx] = previous
		return err
	}
	return nil
}

// deleteSplitPreset removes one saved preset.
func (a *app) deleteSplitPreset(s *splitWindowState, id string) error {
	a.reloadSplitPresetsIfNeeded(s)
	idx := splitPresetIndex(s, id)
	if idx < 0 {
		return splitPresetError("预设不存在")
	}
	previous := s.presets
	s.presets = slices.Delete(slices.Clone(previous), idx, idx+1)
	if err := a.persistSplitPresets(s); err != nil {
		s.presets = previous
		return err
	}
	return nil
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

// loadSplitPreset applies a preset to the window: it leaves zoom, clears the current slots,
// switches to the saved layout, starts every resolvable channel and restores audio focus. It
// returns how many slots started and how many references no longer resolve.
func (a *app) loadSplitPreset(s *splitWindowState, preset splitPreset) (loaded, missing int) {
	if s == nil || splitLayoutSlotCount(preset.LayoutMode) == 0 {
		return 0, len(preset.Slots)
	}
	a.clearSplitSlots()
	a.setSplitLayoutMode(preset.LayoutMode)
	count := splitLayoutSlotCount(preset.LayoutMode)
	for _, ref := range preset.Slots {
		if ref.Slot < 0 || ref.Slot >= count {
			missing++
			continue
		}
		ch, cfgID, ok := a.resolveSplitPresetSlot(ref)
		if !ok || ch == nil {
			missing++
			continue
		}
		a.assignSplitSlotChannelAtRoute(ref.Slot, cfgID, ch, ref.Route, false)
		loaded++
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
	return loaded, missing
}

// loadSplitPresetByID loads one preset and reports a partial resolution to the split window.
func (a *app) loadSplitPresetByID(s *splitWindowState, id string) {
	a.reloadSplitPresetsIfNeeded(s)
	idx := splitPresetIndex(s, id)
	if idx < 0 {
		return
	}
	preset := s.presets[idx]
	_, missing := a.loadSplitPreset(s, preset)
	s.presetMenuOpen = false
	if missing > 0 {
		a.setInfoNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已加载预设「%s」（%d 个频道已失效）", preset.Name, missing))
	}
}

// openSplitPresetSaveModal opens the compact save dialog for the current layout.
func (a *app) openSplitPresetSaveModal(s *splitWindowState) {
	s.presetMenuOpen = false
	s.presetModalOpen = true
	s.presetModalMode = splitPresetModalSave
	s.presetModalName = ""
	s.presetModalID = ""
	s.presetModalErr = ""
	s.presetModalFocus = true
}

// openSplitPresetRenameModal opens the compact rename dialog for one preset.
func (a *app) openSplitPresetRenameModal(s *splitWindowState, id string) {
	idx := splitPresetIndex(s, id)
	if idx < 0 {
		return
	}
	s.presetMenuOpen = false
	s.presetModalOpen = true
	s.presetModalMode = splitPresetModalRename
	s.presetModalName = s.presets[idx].Name
	s.presetModalID = id
	s.presetModalErr = ""
	s.presetModalFocus = true
}

func (a *app) closeSplitPresetModal(s *splitWindowState) {
	if s == nil {
		return
	}
	s.presetModalOpen = false
	s.presetModalName = ""
	s.presetModalID = ""
	s.presetModalErr = ""
}

// submitSplitPresetModal validates and applies the Save/Rename dialog.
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
	default:
		a.reloadSplitPresetsIfNeeded(s)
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
	a.closeSplitPresetModal(s)
}

// renderSplitPresets draws the toolbar presets popover: save-current, load, overwrite, rename and
// delete for up to maxSplitPresets device-local presets.
func (a *app) renderSplitPresets(c *ui.Context, s *splitWindowState, anchor ui.Element) {
	if s == nil {
		return
	}
	a.reloadSplitPresetsIfNeeded(s)
	tr := i18n.Translator(a.settings.language)
	tk := lobeTokens(c)
	populated := splitPopulatedCount(s)
	ui.Popover(c.Key("sp-presets-popover"), anchor, &s.presetMenuOpen, func() {
		ui.Column(c).Width(300).MaxWidth(340).Padding(10, 12).Gap(8).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, fmt.Sprintf(tr("分屏预设 (%d/%d)"), len(s.presets), maxSplitPresets)).
					FontSize(12.5).FontWeight(600).TextColor(tk.TextHeading).Grow(1).MinWidth(0).SingleLine()
				saveBtn := action.Button(c.Key("sp-preset-save-current"), tr("保存当前布局…"), action.ButtonProps{
					Variant: action.Primary,
					Size:    theme.Small,
				}).KeepFocus()
				saveBtn.Disabled(populated == 0)
				if saveBtn.Clicked() {
					a.openSplitPresetSaveModal(s)
				}
			})
			layout.Divider(c, layout.DividerProps{})
			if len(s.presets) == 0 {
				ui.Text(c, tr("暂无预设")).FontSize(12).TextColor(tk.TextDescription).Padding(4, 2)
				return
			}
			layout.ScrollArea(c.Key("sp-presets-scroll"), layout.ScrollAreaProps{}, func() {
				ui.Column(c).FillWidth().Gap(3).Children(func() {
					for _, preset := range s.presets {
						rowKey := "sp-preset-row-" + preset.ID
						row := ui.Row(c.Key(rowKey)).FillWidth().Padding(4, 5).Gap(4).AlignItems(ui.Center).Radius(6)
						if row.Hovered() {
							row.Background(splitPickerHoverFill)
						}
						row.Children(func() {
							load := ui.ButtonBase(c.Key("sp-preset-load-"+preset.ID)).Row().Grow(1).MinWidth(0).
								Gap(8).AlignItems(ui.Center).Padding(2, 4).Radius(4).
								Cursor(ui.CursorPointer).KeepFocus().Label(preset.Name)
							load.Children(func() {
								ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
									ui.Text(c, preset.Name).FontSize(12).FontWeight(500).TextColor(tk.Text).SingleLine()
									ui.Text(c, fmt.Sprintf("%s · %d/%d", splitLayoutTag(tr, preset.LayoutMode), len(preset.Slots), splitLayoutSlotCount(preset.LayoutMode))).
										FontSize(10.5).TextColor(tk.TextDescription).SingleLine()
								})
							})
							if load.Clicked() {
								a.loadSplitPresetByID(s, preset.ID)
								return
							}
							overwriteLabel := tr("覆盖") + " " + preset.Name
							if splitGlassIcon(c.Key("sp-preset-overwrite-"+preset.ID), lucide.Save(), overwriteLabel, tr("覆盖"), false, false).KeepFocus().Clicked() {
								skipped, err := a.overwriteSplitPreset(s, preset.ID)
								if err != nil {
									a.setNoticeFor(winScopeSplit, splitPresetErrorText(tr, err), true)
								} else {
									a.setInfoNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已更新预设「%s」", preset.Name))
									if skipped > 0 {
										a.setInfoNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已跳过 %d 个临时/本地画面", skipped))
									}
								}
							}
							renameLabel := tr("重命名") + " " + preset.Name
							if splitGlassIcon(c.Key("sp-preset-rename-"+preset.ID), lucide.Pencil(), renameLabel, tr("重命名"), false, false).KeepFocus().Clicked() {
								a.openSplitPresetRenameModal(s, preset.ID)
							}
							deleteLabel := tr("删除") + " " + preset.Name
							if splitGlassIcon(c.Key("sp-preset-delete-"+preset.ID), lucide.Trash2(), deleteLabel, tr("删除"), false, true).KeepFocus().Clicked() {
								if err := a.deleteSplitPreset(s, preset.ID); err != nil {
									a.setNoticeFor(winScopeSplit, splitPresetErrorText(tr, err), true)
								} else {
									a.setInfoNoticeFor(winScopeSplit, i18n.Tf(a.settings.language, "已删除预设「%s」", preset.Name))
								}
							}
						})
					}
				})
			}).FillWidth().MaxHeight(260)
		})
	})
}

// renderSplitPresetModal draws the compact Save/Rename dialog with validated name input.
func (a *app) renderSplitPresetModal(c *ui.Context, s *splitWindowState) {
	if s == nil || !s.presetModalOpen {
		return
	}
	tr := i18n.Translator(a.settings.language)
	tk := lobeTokens(c)
	title := tr("保存预设")
	if s.presetModalMode == splitPresetModalRename {
		title = tr("重命名预设")
	}
	m := lobeModalKeyed(c, "sp-preset-modal", &s.presetModalOpen, func() {
		ui.Column(c).Width(380).MaxWidth(440).Gap(10).Children(func() {
			lobeModalHeader(c, title, false, "sp-preset-modal-close", tr("取消"), func() {
				a.closeSplitPresetModal(s)
			})
			ui.Field(c.Key("sp-preset-name-field"), tr("预设名称"), func() {
				var in ui.Element
				ui.Column(c.Key("sp-preset-name")).FillWidth().Children(func() {
					in = lobeInput(c, &s.presetModalName, tr("输入预设名称"), false, s.presetModalErr != "")
				})
				if s.presetModalFocus {
					s.presetModalFocus = false
					in.Focus()
				}
				if in.Changed() && s.presetModalErr != "" {
					s.presetModalErr = ""
				}
				if in.Submitted() {
					a.submitSplitPresetModal(s)
				}
			})
			if s.presetModalErr != "" {
				ui.Text(c, s.presetModalErr).FontSize(11.5).TextColor(splitGlassDangerInk)
			} else if s.presetModalMode == splitPresetModalSave {
				if name := strings.TrimSpace(s.presetModalName); name != "" && splitPresetNameIndex(s, name) >= 0 {
					ui.Text(c, i18n.Tf(a.settings.language, "将覆盖同名预设「%s」", name)).
						FontSize(11.5).TextColor(tk.TextDescription)
				}
			}
			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
				if action.Button(c.Key("sp-preset-modal-cancel"), tr("取消"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Clicked() {
					a.closeSplitPresetModal(s)
				}
				if action.Button(c.Key("sp-preset-modal-submit"), tr("保存"), action.ButtonProps{
					Variant: action.Primary,
					Size:    theme.Small,
				}).Clicked() {
					a.submitSplitPresetModal(s)
				}
			})
		})
	})
	if m.Dismissed() {
		a.closeSplitPresetModal(s)
	}
}
