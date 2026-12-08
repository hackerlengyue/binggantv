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
		// Copy-on-write: the presets signal may still be holding the old slice,
		// and mutating its backing array in place would make splitPresetsEqual
		// compare the new value against itself and suppress the popover update.
		previous := s.presets
		next := slices.Clone(previous)
		preset := &next[idx]
		preset.Name = name
		preset.LayoutMode = s.layoutMode
		preset.ActiveSlot = clampedSplitActiveSlot(s, s.activeSlot)
		preset.Slots = refs
		preset.UpdatedAt = now
		s.presets = next
		if err := a.persistSplitPresets(s); err != nil {
			s.presets = previous
			return splitPreset{}, skipped, err
		}
		a.publishUI(changeSplitLayout)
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
	a.publishUI(changeSplitLayout)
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
	// Copy-on-write for the same reason as saveSplitPresetCurrent: an in-place
	// write would leave the presets signal comparing an aliased old value.
	previous := s.presets
	next := slices.Clone(previous)
	preset := &next[idx]
	preset.LayoutMode = s.layoutMode
	preset.ActiveSlot = clampedSplitActiveSlot(s, s.activeSlot)
	preset.Slots = refs
	preset.UpdatedAt = timeNowUnix()
	s.presets = next
	if err := a.persistSplitPresets(s); err != nil {
		s.presets = previous
		return skipped, err
	}
	a.publishUI(changeSplitLayout)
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
	// Copy-on-write so the presets signal notices the rename instead of
	// comparing a mutated backing array against itself.
	previous := s.presets
	next := slices.Clone(previous)
	next[idx].Name = name
	next[idx].UpdatedAt = timeNowUnix()
	s.presets = next
	if err := a.persistSplitPresets(s); err != nil {
		s.presets = previous
		return err
	}
	a.publishUI(changeSplitLayout)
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
	a.publishUI(changeSplitLayout)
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
	a.publishUI(changeSplitLayout | changeSplitTiles)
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
	a.publishUI(changeSplitLayout)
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
	a.publishUI(changeSplitLayout)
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
	a.publishUI(changeSplitLayout)
}

func (a *app) closeSplitPresetModal(s *splitWindowState) {
	if s == nil {
		return
	}
	s.presetModalOpen = false
	s.presetModalName = ""
	s.presetModalID = ""
	s.presetModalErr = ""
	a.publishUI(changeSplitLayout)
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
	a.publishUI(changeSplitLayout)
	a.closeSplitPresetModal(s)
}

// mountSplitPresets mounts the toolbar presets popover: save-current, load, overwrite, rename and
// delete for up to maxSplitPresets device-local presets.
func (a *app) mountSplitPresets(w *windowSignals, sw *splitWindowUI, st *splitWindowState, anchor ui.Element) {
	tr := trFunc(w)
	lang := func() string { return string(w.appearance.resolvedLang.Get()) }
	ui.Popover(anchor, sw.presetMenuOpen, func(panel ui.Element) {
		panel.Style(s.Width(300), s.MaxWidth(340), s.Padding(10, 12), s.Gap(8))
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
				saveBtn.OnClick(func() { a.openSplitPresetSaveModal(st) })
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
							a.mountSplitPresetRow(w, st, preset)
						})
					})
				}).Style(s.Width(s.Fill), s.MaxHeight(260))
			})
		})
	})
}

// mountSplitPresetRow mounts one saved preset with its load, overwrite,
// rename and delete actions sharing the row.
func (a *app) mountSplitPresetRow(w *windowSignals, st *splitWindowState, preset splitPreset) {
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
		load.OnClick(func() { a.loadSplitPresetByID(st, preset.ID) })

		overwriteLabel := func() string { return i18n.T(lang(), "覆盖") + " " + preset.Name }
		splitGlassIcon(lucide.Save(), overwriteLabel, tr("覆盖"), func() bool { return false }, false, func() {
			skipped, err := a.overwriteSplitPreset(st, preset.ID)
			if err != nil {
				a.setNoticeFor(winScopeSplit, splitPresetErrorText(i18n.Translator(lang()), err), true)
				return
			}
			a.setInfoNoticeFor(winScopeSplit, i18n.Tf(lang(), "已更新预设「%s」", preset.Name))
			if skipped > 0 {
				a.setInfoNoticeFor(winScopeSplit, i18n.Tf(lang(), "已跳过 %d 个临时/本地画面", skipped))
			}
		}).KeepFocus()

		renameLabel := func() string { return i18n.T(lang(), "重命名") + " " + preset.Name }
		splitGlassIcon(lucide.Pencil(), renameLabel, tr("重命名"), func() bool { return false }, false, func() {
			a.openSplitPresetRenameModal(st, preset.ID)
		}).KeepFocus()

		deleteLabel := func() string { return i18n.T(lang(), "删除") + " " + preset.Name }
		splitGlassIcon(lucide.Trash2(), deleteLabel, tr("删除"), func() bool { return false }, true, func() {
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
