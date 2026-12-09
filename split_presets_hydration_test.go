package main

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ncruces/go-sqlite3/driver"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/store"
)

func TestSplitPresetAndPickerHydrateLazySQLiteConfig(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "binggantv.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	chA := model.Channel{
		model.KeyName:       "Alpha Live",
		model.KeyURL:        "https://example.test/alpha.m3u8",
		model.KeyGroupTitle: "News",
	}
	chA.EnsureEntryID("alpha-1")

	chB := model.Channel{
		model.KeyName:       "Beta Live",
		model.KeyURL:        "https://example.test/beta.m3u8",
		model.KeyGroupTitle: "Sports",
	}
	chB.EnsureEntryID("beta-1")

	cfgA := &model.Config{
		ID:       "cfg-a",
		Title:    "Config A",
		Selected: true,
		Channels: []model.Channel{chA},
	}
	cfgB := &model.Config{
		ID:       "cfg-b",
		Title:    "Config B",
		Selected: false,
		Channels: []model.Channel{chB},
	}
	if err := st.SaveConfig(cfgA); err != nil {
		t.Fatalf("SaveConfig(cfgA): %v", err)
	}
	if err := st.SaveConfig(cfgB); err != nil {
		t.Fatalf("SaveConfig(cfgB): %v", err)
	}
	if err := st.SelectConfig(cfgA.ID); err != nil {
		t.Fatalf("SelectConfig(cfgA): %v", err)
	}

	// Reload a fresh app from SQLite so cfgA is active and cfgB starts unhydrated.
	a := newAppWithStore(st)
	t.Cleanup(func() { a.shutdown() })
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return newFakeNativePlayerSurface("test-native"), nil
	})

	reloadedB := a.findConfigByID(cfgB.ID)
	if reloadedB == nil {
		t.Fatalf("cfgB missing after reload")
	}
	if a.channelsLoaded[cfgB.ID] || len(reloadedB.Channels) != 0 || reloadedB.ChannelCount != 1 {
		t.Fatalf("expected cfgB unhydrated summary after reload: loaded=%t len=%d count=%d",
			a.channelsLoaded[cfgB.ID], len(reloadedB.Channels), reloadedB.ChannelCount)
	}

	s := a.splitState()
	preset := splitPreset{
		ID:         "preset-lazy-b",
		Name:       "Cross Config Preset",
		LayoutMode: splitLayoutMainSub,
		ActiveSlot: 0,
		Slots: []splitPresetSlotRef{{
			Slot:        0,
			ConfigID:    cfgB.ID,
			EntryID:     chB.EntryID(),
			ChannelKey:  chB.Key(),
			DisplayName: chB.Name(),
		}},
	}

	loaded, missing, readFailed := a.loadSplitPreset(s, preset)
	if loaded != 1 || missing != 0 || readFailed != 0 {
		t.Fatalf("loadSplitPreset(unhydrated cfgB) = (loaded=%d, missing=%d, readFailed=%d), want (1, 0, 0)", loaded, missing, readFailed)
	}
	if s.slots[0].channel == nil || s.slots[0].channel.Name() != chB.Name() || s.slots[0].configID != cfgB.ID {
		t.Fatalf("slot 0 after load = %+v, want cfgB/Beta Live", s.slots[0])
	}

	// Reset cfgB back to unhydrated summary and verify splitPresetRefForSlot preserves it on save.
	a.channelsLoaded[cfgB.ID] = false
	reloadedB.Channels = nil
	ref, ok, err := a.splitPresetRefForSlot(&s.slots[0], 0)
	if err != nil || !ok || ref.ConfigID != cfgB.ID || ref.EntryID != chB.EntryID() {
		t.Fatalf("splitPresetRefForSlot(unhydrated cfgB) = (%+v, %t, %v), want cfgB ref", ref, ok, err)
	}

	// Reset cfgB back to unhydrated summary and keep cfgA active; splitPickerSource(0) must
	// expose both non-archived configs with active cfgA first and hydrate cfgB on demand.
	a.channelsLoaded[cfgB.ID] = false
	reloadedB.Channels = nil
	a.dispatchMu.Lock()
	a.dispatchFn = func(func()) {}
	a.dispatchMu.Unlock()
	defer func() {
		a.dispatchMu.Lock()
		a.dispatchFn = nil
		a.dispatchMu.Unlock()
	}()

	src := a.splitPickerSource(0)
	if src.activeID != cfgA.ID || src.configCount != 2 || src.count != 2 {
		t.Fatalf("splitPickerSource(0) = %+v, want activeID=%q configCount=2 count=2", src, cfgA.ID)
	}
	entries := a.collectSplitPickerEntries(src)
	if len(entries) != 2 ||
		entries[0].configID != cfgA.ID || entries[0].channel.Name() != chA.Name() ||
		entries[1].configID != cfgB.ID || entries[1].channel.Name() != chB.Name() {
		t.Fatalf("collectSplitPickerEntries = %+v, want [Alpha Live (cfg-a), Beta Live (cfg-b)]", entries)
	}
}

func TestSplitPresetSQLiteReadErrorFailsClosedOnOverwriteAndReportsReadFailureOnLoad(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "binggantv.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	chA := model.Channel{
		model.KeyName:       "Alpha Live",
		model.KeyURL:        "https://example.test/alpha.m3u8",
		model.KeyGroupTitle: "News",
	}
	chA.EnsureEntryID("alpha-1")

	chB := model.Channel{
		model.KeyName:       "Beta Live",
		model.KeyURL:        "https://example.test/beta.m3u8",
		model.KeyGroupTitle: "Sports",
	}
	chB.EnsureEntryID("beta-1")

	cfgA := &model.Config{
		ID:       "cfg-a",
		Title:    "Config A",
		Selected: true,
		Channels: []model.Channel{chA},
	}
	cfgB := &model.Config{
		ID:       "cfg-b",
		Title:    "Config B",
		Selected: false,
		Channels: []model.Channel{chB},
	}
	if err := st.SaveConfig(cfgA); err != nil {
		t.Fatalf("SaveConfig(cfgA): %v", err)
	}
	if err := st.SaveConfig(cfgB); err != nil {
		t.Fatalf("SaveConfig(cfgB): %v", err)
	}
	if err := st.SelectConfig(cfgA.ID); err != nil {
		t.Fatalf("SelectConfig(cfgA): %v", err)
	}

	a := newAppWithStore(st)
	t.Cleanup(func() { a.shutdown() })
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return newFakeNativePlayerSurface("test-native"), nil
	})

	s := a.splitState()
	s.layoutMode = splitLayoutMainSub
	a.settings.splitLayoutMode = splitLayoutMainSub
	s.slots[0] = splitPresetTestSlot(chA, cfgA.ID, chA.Name(), false)
	s.slots[1] = splitPresetTestSlot(chB, cfgB.ID, chB.Name(), false)

	saved, skipped, err := a.saveSplitPresetCurrent(s, "Dual Config")
	if err != nil || skipped != 0 || len(saved.Slots) != 2 {
		t.Fatalf("saveSplitPresetCurrent = (%+v, skipped=%d, err=%v), want 2 slots", saved, skipped, err)
	}

	// Reset cfgB to unhydrated and corrupt only cfgB's channels_json in SQLite so reading cfgB
	// fails while cfgA and kv_settings preset writes remain healthy.
	reloadedB := a.findConfigByID(cfgB.ID)
	if reloadedB == nil {
		t.Fatal("cfgB missing")
	}
	a.channelsLoaded[cfgB.ID] = false
	reloadedB.Channels = nil

	rawDB, err := driver.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("driver.Open: %v", err)
	}
	if _, err := rawDB.Exec(`UPDATE configs SET channels_json = '{bad json' WHERE id = ?`, cfgB.ID); err != nil {
		_ = rawDB.Close()
		t.Fatalf("corrupt cfgB channels_json: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("rawDB.Close: %v", err)
	}

	// Overwrite must fail closed and leave both memory and SQLite presets untouched.
	s.layoutMode = splitLayoutGrid
	_, err = a.overwriteSplitPreset(s, saved.ID)
	if !errors.Is(err, errSplitPresetConfigReadFailed) {
		t.Fatalf("overwriteSplitPreset err = %v, want %v", err, errSplitPresetConfigReadFailed)
	}
	if len(s.presets) != 1 || s.presets[0].LayoutMode != splitLayoutMainSub || len(s.presets[0].Slots) != 2 {
		t.Fatalf("in-memory preset mutated after read error: %+v", s.presets)
	}
	if s.presets[0].Slots[1].ConfigID != cfgB.ID || s.presets[0].Slots[1].EntryID != chB.EntryID() {
		t.Fatalf("in-memory preset dropped cfgB slot: %+v", s.presets[0].Slots)
	}
	persisted := a.loadSplitPresetsFromStore()
	if len(persisted) != 1 || persisted[0].LayoutMode != splitLayoutMainSub || len(persisted[0].Slots) != 2 ||
		persisted[0].Slots[1].ConfigID != cfgB.ID || persisted[0].Slots[1].EntryID != chB.EntryID() {
		t.Fatalf("persisted preset mutated after read error: %+v", persisted)
	}

	// Save as a new preset must also fail closed without persisting a partial preset.
	if _, _, err := a.saveSplitPresetCurrent(s, "Partial Save"); !errors.Is(err, errSplitPresetConfigReadFailed) {
		t.Fatalf("saveSplitPresetCurrent err = %v, want %v", err, errSplitPresetConfigReadFailed)
	}
	if got := a.loadSplitPresetsFromStore(); len(got) != 1 {
		t.Fatalf("failed save persisted partial preset: %+v", got)
	}

	// Loading the preset must report the store read failure accurately and never say "已失效".
	a.scopedNotices = nil
	a.loadSplitPresetByID(s, saved.ID)
	if s.slots[0].channel == nil || s.slots[0].channel.Name() != chA.Name() {
		t.Fatalf("slot 0 did not load cfgA channel: %+v", s.slots[0])
	}
	if s.slots[1].channel != nil {
		t.Fatalf("slot 1 unexpectedly populated for unreadable cfgB: %+v", s.slots[1])
	}
	foundReadErrNotice := false
	for _, n := range a.scopedNotices {
		if n.scope != winScopeSplit {
			continue
		}
		if strings.Contains(n.toast.Title, "已失效") {
			t.Fatalf("read failure misreported as expired channel: %q", n.toast.Title)
		}
		if strings.Contains(n.toast.Title, "读取失败") {
			foundReadErrNotice = true
		}
	}
	if !foundReadErrNotice {
		t.Fatalf("expected split notice mentioning 读取失败, got notices=%+v", a.scopedNotices)
	}
}

func TestSplitPickerRenderedShowsInactiveUnhydratedConfigAndOmitsArchived(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "binggantv.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	chA := model.Channel{
		model.KeyName:       "Alpha Live",
		model.KeyURL:        "https://example.test/alpha.m3u8",
		model.KeyGroupTitle: "News",
	}
	chA.EnsureEntryID("alpha-1")

	chB := model.Channel{
		model.KeyName:       "Beta Live",
		model.KeyURL:        "https://example.test/beta.m3u8",
		model.KeyGroupTitle: "Sports",
	}
	chB.EnsureEntryID("beta-1")

	chC := model.Channel{
		model.KeyName:       "Gamma Archived",
		model.KeyURL:        "https://example.test/gamma.m3u8",
		model.KeyGroupTitle: "Movies",
	}
	chC.EnsureEntryID("gamma-1")

	cfgA := &model.Config{
		ID:       "cfg-a",
		Title:    "Config A",
		Selected: true,
		Channels: []model.Channel{chA},
	}
	cfgB := &model.Config{
		ID:       "cfg-b",
		Title:    "Config B",
		Selected: false,
		Channels: []model.Channel{chB},
	}
	cfgC := &model.Config{
		ID:       "cfg-c",
		Title:    "Config C",
		Selected: false,
		Archive:  true,
		Channels: []model.Channel{chC},
	}
	for _, cfg := range []*model.Config{cfgA, cfgB, cfgC} {
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatalf("SaveConfig(%s): %v", cfg.ID, err)
		}
	}
	if err := st.SelectConfig(cfgA.ID); err != nil {
		t.Fatalf("SelectConfig(cfgA): %v", err)
	}

	// Reload fresh app from SQLite: cfgA stays active and cfgB starts unhydrated.
	a := newAppWithStore(st)
	t.Cleanup(func() { a.shutdown() })
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return newFakeNativePlayerSurface("test-native"), nil
	})
	if a.activeConfigID != cfgA.ID {
		t.Fatalf("activeConfigID = %q, want %q", a.activeConfigID, cfgA.ID)
	}
	reloadedB := a.findConfigByID(cfgB.ID)
	if reloadedB == nil || a.channelsLoaded[cfgB.ID] || len(reloadedB.Channels) != 0 {
		t.Fatalf("expected cfgB unhydrated before opening picker: cfg=%+v loaded=%t", reloadedB, a.channelsLoaded[cfgB.ID])
	}

	s := a.splitState()
	a.openSplitPicker(0)

	view := newUITester(t, a.splitWindowView, 960, 600)
	view.Frame()

	if !view.HasText("全部频道") {
		t.Fatalf("expected multi-config picker tab label 全部频道, got texts=%q", view.Texts())
	}
	if !view.HasText("Alpha Live") || !view.HasText("Beta Live") {
		t.Fatalf("rendered picker missing Alpha Live or Beta Live: %q", view.Texts())
	}
	if !view.HasText("Config B · Sports") {
		t.Fatalf("expected non-active config subtitle 'Config B · Sports', got texts=%q", view.Texts())
	}
	if view.HasText("Gamma Archived") {
		t.Fatalf("archived config channel should be omitted from picker: %q", view.Texts())
	}

	// Search for Beta Live and click it to assign slot 0 with cfgB.ID.
	view.Type("Beta")
	view.Frame()
	if !view.HasText("Beta Live") || view.HasText("Alpha Live") {
		t.Fatalf("picker search did not narrow to Beta Live: %q", view.Texts())
	}
	if err := view.Click("Beta Live"); err != nil {
		t.Fatalf("click Beta Live: %v", err)
	}
	view.Frame()

	if s.slots[0].channel == nil || s.slots[0].channel.Name() != chB.Name() || s.slots[0].configID != cfgB.ID {
		t.Fatalf("slot 0 after clicking Beta Live = (ch=%v, configID=%q), want (Beta Live, %q)",
			s.slots[0].channel, s.slots[0].configID, cfgB.ID)
	}
}

func TestSplitPresetPopoverTwoStepOverwriteAndDelete(t *testing.T) {
	a, cfg, ch, _ := splitPresetTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayoutMainSub
	a.settings.splitLayoutMode = splitLayoutMainSub
	s.slots[0] = splitPresetTestSlot(ch, cfg.ID, ch.Name(), false)

	if _, _, err := a.saveSplitPresetCurrent(s, "预设A"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.saveSplitPresetCurrent(s, "预设B"); err != nil {
		t.Fatal(err)
	}

	// Change current layout so an overwrite is observable.
	s.layoutMode = splitLayoutGrid
	a.settings.splitLayoutMode = splitLayoutGrid
	s.presetMenuOpen = true

	view := newUITester(t, a.splitWindowView, 960, 600)
	view.Frame()

	// 1. First click on Overwrite arms without mutating the preset.
	if err := view.Click("覆盖 预设A"); err != nil {
		t.Fatalf("first overwrite click: %v", err)
	}
	view.Frame()
	if s.presets[0].LayoutMode != splitLayoutMainSub {
		t.Fatalf("first overwrite click mutated preset layout to %q", s.presets[0].LayoutMode)
	}
	if _, ok := view.Find("再次点击确认覆盖 预设A"); !ok {
		t.Fatalf("overwrite button did not switch to armed confirm label")
	}

	// 2. Escape disarms without mutating and keeps the popover open; second Escape closes popover.
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if !s.presetMenuOpen {
		t.Fatalf("Escape while armed should disarm first without closing popover")
	}
	if s.presets[0].LayoutMode != splitLayoutMainSub {
		t.Fatalf("Escape mutated preset layout to %q", s.presets[0].LayoutMode)
	}
	if _, ok := view.Find("覆盖 预设A"); !ok {
		t.Fatalf("Escape did not disarm overwrite button")
	}
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if s.presetMenuOpen {
		t.Fatalf("second Escape should close presets popover")
	}

	// 3. Re-open, arm overwrite, advance virtual clock past timeout -> auto-disarms without mutating.
	s.presetMenuOpen = true
	a.publishUI(changeSplitLayout)
	view.Frame()
	if err := view.Click("覆盖 预设A"); err != nil {
		t.Fatalf("re-arm overwrite click: %v", err)
	}
	view.Frame()
	if _, ok := view.Find("再次点击确认覆盖 预设A"); !ok {
		t.Fatalf("overwrite button not armed before timeout")
	}
	view.Advance(splitPresetConfirmTimeout + 100*time.Millisecond)
	view.Frame()
	if _, ok := view.Find("覆盖 预设A"); !ok {
		t.Fatalf("overwrite button did not auto-disarm after timeout")
	}
	if s.presets[0].LayoutMode != splitLayoutMainSub {
		t.Fatalf("timeout mutated preset layout to %q", s.presets[0].LayoutMode)
	}

	// 4. Arm overwrite, switch action to Delete on same preset -> disarms overwrite and arms delete.
	if err := view.Click("覆盖 预设A"); err != nil {
		t.Fatalf("arm overwrite before switch: %v", err)
	}
	view.Frame()
	if err := view.Click("删除 预设A"); err != nil {
		t.Fatalf("switch to delete: %v", err)
	}
	view.Frame()
	if s.presets[0].LayoutMode != splitLayoutMainSub || len(s.presets) != 2 {
		t.Fatalf("switching action mutated presets: %+v", s.presets)
	}
	if _, ok := view.Find("再次点击确认删除 预设A"); !ok {
		t.Fatalf("switching action did not arm delete")
	}
	if _, ok := view.Find("覆盖 预设A"); !ok {
		t.Fatalf("switching action did not disarm overwrite")
	}

	// 5. Closing popover disarms delete without mutating.
	s.presetMenuOpen = false
	a.publishUI(changeSplitLayout)
	view.Frame()
	s.presetMenuOpen = true
	a.publishUI(changeSplitLayout)
	view.Frame()
	if len(s.presets) != 2 {
		t.Fatalf("closing popover mutated presets: %+v", s.presets)
	}
	if _, ok := view.Find("删除 预设A"); !ok {
		t.Fatalf("reopened popover kept delete armed")
	}

	// 6. Two clicks on Overwrite commits the layout update.
	if err := view.Click("覆盖 预设A"); err != nil {
		t.Fatalf("arm overwrite for commit: %v", err)
	}
	view.Frame()
	if err := view.Click("再次点击确认覆盖 预设A"); err != nil {
		t.Fatalf("confirm overwrite click: %v", err)
	}
	view.Frame()
	if s.presets[0].LayoutMode != splitLayoutGrid {
		t.Fatalf("confirmed overwrite did not update layoutMode: got %q, want %q", s.presets[0].LayoutMode, splitLayoutGrid)
	}

	// 7. Two clicks on Delete removes 预设B.
	if err := view.Click("删除 预设B"); err != nil {
		t.Fatalf("arm delete for commit: %v", err)
	}
	view.Frame()
	if len(s.presets) != 2 {
		t.Fatalf("first delete click mutated presets: %+v", s.presets)
	}
	if err := view.Click("再次点击确认删除 预设B"); err != nil {
		t.Fatalf("confirm delete click: %v", err)
	}
	view.Frame()
	if len(s.presets) != 1 || s.presets[0].Name != "预设A" {
		t.Fatalf("confirmed delete did not remove 预设B: %+v", s.presets)
	}
}

func TestSplitPickerEscapeClearsQueryBeforeClosing(t *testing.T) {
	a := splitNativeTestApp(t)
	ch1 := model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "https://example.test/1.m3u8"}
	ch1.EnsureEntryID("e-1")
	ch2 := model.Channel{model.KeyName: "湖南卫视", model.KeyURL: "https://example.test/2.m3u8"}
	ch2.EnsureEntryID("e-2")
	cfg := &model.Config{
		ID:       "cfg-picker",
		Title:    "Picker",
		Selected: true,
		Channels: []model.Channel{ch1, ch2},
	}
	a.configs = []*model.Config{cfg}
	a.configsByID = nil
	a.activeConfigID = cfg.ID

	s := a.splitState()
	a.openSplitPicker(0)

	view := newUITester(t, a.splitWindowView, 960, 600)
	view.Frame()
	if s.pickerSlot != 0 {
		t.Fatalf("picker did not open: slot=%d", s.pickerSlot)
	}

	// Type a search query into the focused search field.
	view.Type("CCTV")
	view.Frame()
	if s.pickerQuery != "CCTV" {
		t.Fatalf("pickerQuery = %q, want %q", s.pickerQuery, "CCTV")
	}
	if !view.HasText("CCTV-1") || view.HasText("湖南卫视") {
		t.Fatalf("picker filter did not narrow results: %q", view.Texts())
	}

	// First Escape clears the query without closing the picker.
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if s.pickerSlot != 0 {
		t.Fatalf("first Escape closed picker instead of clearing query: pickerSlot=%d", s.pickerSlot)
	}
	if s.pickerQuery != "" {
		t.Fatalf("first Escape did not clear pickerQuery: %q", s.pickerQuery)
	}
	if !view.HasText("CCTV-1") || !view.HasText("湖南卫视") {
		t.Fatalf("clearing query did not restore all channels: %q", view.Texts())
	}

	// Second Escape closes the picker.
	view.Key(0, ui.KeyEscape)
	view.Frame()
	if s.pickerSlot != -1 {
		t.Fatalf("second Escape did not close picker: pickerSlot=%d", s.pickerSlot)
	}
}

type splitQueuedTestDispatcher struct {
	mu    sync.Mutex
	queue []func()
	wake  chan struct{}
}

func installSplitQueuedDispatcher(t *testing.T, a *app) *splitQueuedTestDispatcher {
	t.Helper()
	d := &splitQueuedTestDispatcher{wake: make(chan struct{}, 1)}
	enqueue := func(changes uiChange, fn func()) {
		d.mu.Lock()
		d.queue = append(d.queue, func() {
			if fn != nil {
				fn()
			}
			if changes != 0 {
				a.publishUI(changes)
			}
		})
		d.mu.Unlock()
		select {
		case d.wake <- struct{}{}:
		default:
		}
	}
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) { enqueue(0, fn) },
		dispatchUI: func(changes uiChange, fn func()) {
			enqueue(changes, fn)
		},
		dispatchUIQuiet: func(fn func() uiChange) {
			enqueue(0, func() {
				if fn != nil {
					if c := fn(); c != 0 {
						a.publishUI(c)
					}
				}
			})
		},
	})
	t.Cleanup(func() { a.setWindowHooks(windowHooks{}) })
	return d
}

func (d *splitQueuedTestDispatcher) drainOnce() int {
	d.mu.Lock()
	batch := d.queue
	d.queue = nil
	d.mu.Unlock()
	for _, fn := range batch {
		fn()
	}
	return len(batch)
}

func (d *splitQueuedTestDispatcher) waitAndDrain(t *testing.T, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if d.drainOnce() > 0 {
			for d.drainOnce() > 0 {
			}
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out after %v waiting for background Split UI dispatch", timeout)
		}
		select {
		case <-d.wake:
		case <-time.After(min(remaining, 10*time.Millisecond)):
		}
	}
}

func TestSplitClosedPickerDoesZeroSQLiteLoadsAndOffThreadHydrationDoesNotBlockUI(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "binggantv.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	chA := model.Channel{
		model.KeyName:       "Alpha Live",
		model.KeyURL:        "https://example.test/alpha.m3u8",
		model.KeyGroupTitle: "News",
	}
	chA.EnsureEntryID("alpha-1")

	chB := model.Channel{
		model.KeyName:       "Beta Live",
		model.KeyURL:        "https://example.test/beta.m3u8",
		model.KeyGroupTitle: "Sports",
	}
	chB.EnsureEntryID("beta-1")

	chC := model.Channel{
		model.KeyName:       "Charlie Live",
		model.KeyURL:        "https://example.test/charlie.m3u8",
		model.KeyGroupTitle: "Drama",
	}
	chC.EnsureEntryID("charlie-1")

	cfgA := &model.Config{ID: "cfg-a", Title: "Config A", Selected: true, Channels: []model.Channel{chA}}
	cfgB := &model.Config{ID: "cfg-b", Title: "Config B", Selected: false, Channels: []model.Channel{chB}}
	cfgC := &model.Config{ID: "cfg-c", Title: "Config C", Selected: false, Channels: []model.Channel{chC}}
	for _, cfg := range []*model.Config{cfgA, cfgB, cfgC} {
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatalf("SaveConfig(%s): %v", cfg.ID, err)
		}
	}
	if err := st.SelectConfig(cfgA.ID); err != nil {
		t.Fatalf("SelectConfig(cfgA): %v", err)
	}

	a := newAppWithStore(st)
	t.Cleanup(func() {
		a.closeSplitRuntime()
		a.shutdown()
	})
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return newFakeNativePlayerSurface("test-native"), nil
	})
	disp := installSplitQueuedDispatcher(t, a)

	var sqliteReads atomic.Int32
	prevObserver := splitSQLiteConfigReadObserver
	splitSQLiteConfigReadObserver = func(_ string) { sqliteReads.Add(1) }
	t.Cleanup(func() { splitSQLiteConfigReadObserver = prevObserver })

	// 1. Opening Split with closed picker (pickerSlot == -1) + changeCatalog updates
	// must perform 0 SQLite channel loads for inactive configs.
	view := newUITester(t, a.splitWindowView, 960, 600)
	view.Frame()
	a.publishUI(changeCatalog)
	view.Frame()
	disp.drainOnce()
	view.Frame()
	if got := sqliteReads.Load(); got != 0 {
		t.Fatalf("closed picker performed %d SQLite config reads on open/changeCatalog, want 0", got)
	}
	if a.channelsLoaded[cfgB.ID] || a.channelsLoaded[cfgC.ID] {
		t.Fatalf("inactive configs hydrated while picker remained closed: B=%t C=%t", a.channelsLoaded[cfgB.ID], a.channelsLoaded[cfgC.ID])
	}

	// 2. Opening the picker hydrates inactive configs off the UI thread without blocking,
	// and typing search queries filters off the UI thread with generation guards.
	readEntered := make(chan string, 8)
	releaseReads := make(chan struct{})
	prevHook := splitReadConfigForEpochHook
	t.Cleanup(func() { splitReadConfigForEpochHook = prevHook })
	splitReadConfigForEpochHook = func(app *app, s *store.Store, epoch uint64, id string) (*model.Config, error) {
		readEntered <- id
		<-releaseReads
		return app.readConfigForEpoch(s, epoch, id)
	}

	uiThreadStart := time.Now()
	a.openSplitPicker(0)
	view.Frame()
	if elapsed := time.Since(uiThreadStart); elapsed > 200*time.Millisecond {
		t.Fatalf("openSplitPicker + Frame blocked UI thread for %v", elapsed)
	}
	select {
	case id := <-readEntered:
		if id != cfgB.ID && id != cfgC.ID {
			t.Fatalf("unexpected background config read for %q", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("picker did not start background SQLite hydration")
	}
	if a.channelsLoaded[cfgB.ID] {
		t.Fatal("cfgB was hydrated synchronously on the UI thread")
	}
	close(releaseReads)
	disp.waitAndDrain(t, 2*time.Second)
	view.Frame()
	if !view.HasText("Alpha Live") || !view.HasText("Beta Live") || !view.HasText("Charlie Live") {
		t.Fatalf("off-thread picker hydration did not render all channels: %q", view.Texts())
	}

	// Rapid typing filters off the UI thread and never overwrites newer query with stale results.
	view.Type("Al")
	view.Frame()
	view.Type("pha")
	view.Frame()
	disp.waitAndDrain(t, 2*time.Second)
	view.Frame()
	if !view.HasText("Alpha Live") || view.HasText("Beta Live") || view.HasText("Charlie Live") {
		t.Fatalf("off-thread search did not narrow to Alpha Live: %q", view.Texts())
	}
	a.closeSplitPicker()
	view.Frame()

	// 3. Preset Save, Overwrite, and Apply (plus rapid preset switching via presetApplyGen)
	// hydrate uncached configs off the UI thread without blocking the UI thread.
	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	a.settings.splitLayoutMode = splitLayoutGrid
	s.slots[0] = splitPresetTestSlot(chA, cfgA.ID, chA.Name(), false)
	s.slots[1] = splitPresetTestSlot(chB, cfgB.ID, chB.Name(), false)

	unhydrateInactive := func() {
		for _, id := range []string{cfgB.ID, cfgC.ID} {
			a.channelsLoaded[id] = false
			if cfg := a.findConfigByID(id); cfg != nil {
				cfg.Channels = nil
			}
		}
	}

	// 3a. Save with slow SQLite read does not block UI thread.
	unhydrateInactive()
	saveReadEntered := make(chan string, 4)
	releaseSave := make(chan struct{})
	splitReadConfigForEpochHook = func(app *app, st *store.Store, epoch uint64, id string) (*model.Config, error) {
		saveReadEntered <- id
		<-releaseSave
		return app.readConfigForEpoch(st, epoch, id)
	}
	a.openSplitPresetSaveModal(s)
	s.presetModalName = "Preset B"
	a.submitSplitPresetModal(s)
	select {
	case gotID := <-saveReadEntered:
		if gotID != cfgB.ID {
			t.Fatalf("save hydrated %q, want %q", gotID, cfgB.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("submitSplitPresetModal did not start off-thread hydration")
	}
	if len(s.presets) != 0 {
		t.Fatalf("save mutated presets before off-thread hydration completed: %+v", s.presets)
	}
	close(releaseSave)
	disp.waitAndDrain(t, 2*time.Second)
	if len(s.presets) != 1 || s.presets[0].Name != "Preset B" || len(s.presets[0].Slots) != 2 {
		t.Fatalf("off-thread save did not persist Preset B: %+v", s.presets)
	}
	presetBID := s.presets[0].ID

	// Save a second preset referencing cfgC so we can test rapid preset switching (presetApplyGen).
	splitReadConfigForEpochHook = nil
	s.slots[0] = splitPresetTestSlot(chC, cfgC.ID, chC.Name(), false)
	s.slots[1] = splitSlot{}
	presetC, _, err := a.saveSplitPresetCurrent(s, "Preset C")
	if err != nil {
		t.Fatalf("saveSplitPresetCurrent(Preset C): %v", err)
	}

	// 3b. Overwrite with slow SQLite read does not block UI thread.
	s.layoutMode = splitLayout3x2
	a.settings.splitLayoutMode = splitLayout3x2
	s.slots[0] = splitPresetTestSlot(chA, cfgA.ID, chA.Name(), false)
	s.slots[1] = splitPresetTestSlot(chB, cfgB.ID, chB.Name(), false)
	unhydrateInactive()
	overwriteEntered := make(chan string, 4)
	releaseOverwrite := make(chan struct{})
	splitReadConfigForEpochHook = func(app *app, st *store.Store, epoch uint64, id string) (*model.Config, error) {
		overwriteEntered <- id
		<-releaseOverwrite
		return app.readConfigForEpoch(st, epoch, id)
	}
	a.requestOverwriteSplitPreset(s, presetBID, "")
	select {
	case <-overwriteEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("requestOverwriteSplitPreset did not start off-thread hydration")
	}
	if s.presets[0].LayoutMode != splitLayoutGrid {
		t.Fatalf("overwrite mutated preset before off-thread hydration completed: %q", s.presets[0].LayoutMode)
	}
	close(releaseOverwrite)
	disp.waitAndDrain(t, 2*time.Second)
	if s.presets[0].LayoutMode != splitLayout3x2 {
		t.Fatalf("off-thread overwrite did not commit layout %q: got %q", splitLayout3x2, s.presets[0].LayoutMode)
	}

	// 3c. Apply with slow SQLite read + rapid switch (Preset B -> Preset C):
	// existing tiles stay live while hydrating, and stale Preset B completion is discarded!
	s.layoutMode = splitLayout2x1
	a.settings.splitLayoutMode = splitLayout2x1
	liveSurf := newFakeNativePlayerSurface("test-native")
	s.slots[0] = splitSlot{
		channel:    &chA,
		configID:   cfgA.ID,
		title:      chA.Name(),
		startID:    nextSplitStartID(),
		nativeSurf: liveSurf,
		nativeSnap: player.BackendSnapshot{State: "playing"},
	}
	s.slots[1] = splitSlot{}
	unhydrateInactive()

	enteredB := make(chan struct{})
	releaseB := make(chan struct{})
	enteredC := make(chan struct{})
	releaseC := make(chan struct{})
	splitReadConfigForEpochHook = func(app *app, st *store.Store, epoch uint64, id string) (*model.Config, error) {
		switch id {
		case cfgB.ID:
			close(enteredB)
			<-releaseB
		case cfgC.ID:
			close(enteredC)
			<-releaseC
		}
		return app.readConfigForEpoch(st, epoch, id)
	}

	a.loadSplitPresetByID(s, presetBID)
	select {
	case <-enteredB:
	case <-time.After(2 * time.Second):
		t.Fatal("loadSplitPresetByID(Preset B) did not start off-thread hydration")
	}
	// Existing playing tile MUST still be untouched while Preset B hydrates!
	if s.slots[0].nativeSurf != liveSurf || s.layoutMode != splitLayout2x1 {
		t.Fatalf("loadSplitPresetByID cleared existing tile before hydration completed: slot0=%+v layout=%q", s.slots[0], s.layoutMode)
	}

	// Rapidly switch to Preset C before Preset B finishes hydrating.
	a.loadSplitPresetByID(s, presetC.ID)
	select {
	case <-enteredC:
	case <-time.After(2 * time.Second):
		t.Fatal("loadSplitPresetByID(Preset C) did not start off-thread hydration")
	}
	close(releaseC)
	disp.waitAndDrain(t, 2*time.Second)
	if s.slots[0].channel == nil || s.slots[0].channel.Name() != chC.Name() {
		t.Fatalf("winning Preset C did not apply Charlie Live: slot0=%+v", s.slots[0])
	}

	// Now let stale Preset B finish: presetApplyGen must discard it without touching Charlie Live!
	close(releaseB)
	time.Sleep(15 * time.Millisecond)
	disp.drainOnce()
	if s.slots[0].channel == nil || s.slots[0].channel.Name() != chC.Name() || s.slots[1].channel != nil {
		t.Fatalf("stale Preset B overwrote newer Preset C: slot0=%+v slot1=%+v", s.slots[0], s.slots[1])
	}
}

func TestSplitPresetApplyAbortsNonClearingOnRestorePendingAndEpochAdvance(t *testing.T) {
	cases := []struct {
		name string
		mode string // "pending-before", "epoch-before", "epoch-during-async", "pending-during-async"
	}{
		{"storeRestorePending before apply", "pending-before"},
		{"storeEpoch advanced before apply", "epoch-before"},
		{"storeEpoch advanced during off-thread hydration", "epoch-during-async"},
		{"storeRestorePending set during off-thread hydration", "pending-during-async"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "binggantv.db")
			st, err := store.Open(dbPath)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })

			chA := model.Channel{model.KeyName: "Existing Tile 1", model.KeyURL: "https://example.test/t1.m3u8"}
			chA.EnsureEntryID("t1")
			chA2 := model.Channel{model.KeyName: "Existing Tile 2", model.KeyURL: "https://example.test/t2.m3u8"}
			chA2.EnsureEntryID("t2")
			chB := model.Channel{model.KeyName: "Uncached Preset Ch", model.KeyURL: "https://example.test/b.m3u8"}
			chB.EnsureEntryID("b1")

			cfgA := &model.Config{ID: "cfg-a", Title: "Config A", Selected: true, Channels: []model.Channel{chA, chA2}}
			cfgB := &model.Config{ID: "cfg-b", Title: "Config B", Selected: false, Channels: []model.Channel{chB}}
			if err := st.SaveConfig(cfgA); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveConfig(cfgB); err != nil {
				t.Fatal(err)
			}
			if err := st.SelectConfig(cfgA.ID); err != nil {
				t.Fatal(err)
			}

			a := newAppWithStore(st)
			t.Cleanup(func() {
				a.storeRestorePending.Store(false)
				a.closeSplitRuntime()
				a.shutdown()
			})
			disp := installSplitQueuedDispatcher(t, a)

			s := a.splitState()
			s.layoutMode = splitLayout3x2
			a.settings.splitLayoutMode = splitLayout3x2
			s.slots[0] = splitPresetTestSlot(chB, cfgB.ID, chB.Name(), false)
			preset, _, err := a.saveSplitPresetCurrent(s, "Restore Race Preset")
			if err != nil {
				t.Fatalf("saveSplitPresetCurrent: %v", err)
			}

			// Reset cfgB back to uncached SQLite state and populate two live playing tiles in 2x1.
			a.channelsLoaded[cfgB.ID] = false
			if reloadedB := a.findConfigByID(cfgB.ID); reloadedB != nil {
				reloadedB.Channels = nil
			}
			s.layoutMode = splitLayout2x1
			a.settings.splitLayoutMode = splitLayout2x1
			surf0 := newFakeNativePlayerSurface("test-native")
			surf1 := newFakeNativePlayerSurface("test-native")
			start0 := nextSplitStartID()
			start1 := nextSplitStartID()
			s.slots[0] = splitSlot{
				channel:    &chA,
				configID:   cfgA.ID,
				title:      chA.Name(),
				startID:    start0,
				nativeSurf: surf0,
				nativeSnap: player.BackendSnapshot{State: "playing"},
			}
			s.slots[1] = splitSlot{
				channel:    &chA2,
				configID:   cfgA.ID,
				title:      chA2.Name(),
				startID:    start1,
				nativeSurf: surf1,
				nativeSnap: player.BackendSnapshot{State: "playing"},
			}
			s.activeSlot = 1
			a.scopedNotices = nil

			prevHook := splitReadConfigForEpochHook
			t.Cleanup(func() { splitReadConfigForEpochHook = prevHook })

			switch tc.mode {
			case "pending-before":
				a.storeRestorePending.Store(true)
				a.loadSplitPresetByID(s, preset.ID)
			case "epoch-before":
				a.storeEpoch.Add(1)
				a.loadSplitPresetByID(s, preset.ID)
			case "epoch-during-async":
				entered := make(chan struct{})
				release := make(chan struct{})
				splitReadConfigForEpochHook = func(app *app, st *store.Store, epoch uint64, id string) (*model.Config, error) {
					close(entered)
					<-release
					return app.readConfigForEpoch(st, epoch, id)
				}
				a.loadSplitPresetByID(s, preset.ID)
				<-entered
				a.storeEpoch.Add(1)
				close(release)
				disp.waitAndDrain(t, 2*time.Second)
			case "pending-during-async":
				entered := make(chan struct{})
				release := make(chan struct{})
				splitReadConfigForEpochHook = func(app *app, st *store.Store, epoch uint64, id string) (*model.Config, error) {
					close(entered)
					<-release
					return app.readConfigForEpoch(st, epoch, id)
				}
				a.loadSplitPresetByID(s, preset.ID)
				<-entered
				a.storeRestorePending.Store(true)
				close(release)
				disp.waitAndDrain(t, 2*time.Second)
			}

			// ALL existing split tiles, layout, activeSlot, and live surfaces MUST remain 100% intact!
			if s.layoutMode != splitLayout2x1 {
				t.Fatalf("layoutMode altered to %q during restore-blocked preset apply, want %q", s.layoutMode, splitLayout2x1)
			}
			if s.activeSlot != 1 {
				t.Fatalf("activeSlot altered to %d, want 1", s.activeSlot)
			}
			if s.slots[0].channel == nil || s.slots[0].channel.Name() != chA.Name() || s.slots[0].nativeSurf != surf0 || s.slots[0].startID != start0 {
				t.Fatalf("slot 0 altered or cleared: %+v", s.slots[0])
			}
			if s.slots[1].channel == nil || s.slots[1].channel.Name() != chA2.Name() || s.slots[1].nativeSurf != surf1 || s.slots[1].startID != start1 {
				t.Fatalf("slot 1 altered or cleared: %+v", s.slots[1])
			}
			if closed, stopped := splitNativeFakeClosed(surf0); closed || stopped {
				t.Fatalf("slot 0 surface closed=%t stopped=%t, want untouched", closed, stopped)
			}
			if closed, stopped := splitNativeFakeClosed(surf1); closed || stopped {
				t.Fatalf("slot 1 surface closed=%t stopped=%t, want untouched", closed, stopped)
			}
			for _, n := range a.scopedNotices {
				if strings.Contains(n.toast.Title, "读取失败") {
					t.Fatalf("restore refusal misreported as read failure: %q", n.toast.Title)
				}
			}
		})
	}
}

func TestSplitPresetCachedOverwriteAdvancesMutateGenAndRejectsDelayedAsyncOverwrite(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "binggantv.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	chA := model.Channel{
		model.KeyName:       "Alpha Cached",
		model.KeyURL:        "https://example.test/alpha.m3u8",
		model.KeyGroupTitle: "News",
	}
	chA.EnsureEntryID("alpha-1")
	chA2 := model.Channel{
		model.KeyName:       "Alpha Cached 2",
		model.KeyURL:        "https://example.test/alpha2.m3u8",
		model.KeyGroupTitle: "News",
	}
	chA2.EnsureEntryID("alpha-2")
	chB := model.Channel{
		model.KeyName:       "Beta Uncached",
		model.KeyURL:        "https://example.test/beta.m3u8",
		model.KeyGroupTitle: "Sports",
	}
	chB.EnsureEntryID("beta-1")

	cfgA := &model.Config{ID: "cfg-a", Title: "Config A", Selected: true, Channels: []model.Channel{chA, chA2}}
	cfgB := &model.Config{ID: "cfg-b", Title: "Config B", Selected: false, Channels: []model.Channel{chB}}
	for _, cfg := range []*model.Config{cfgA, cfgB} {
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatalf("SaveConfig(%s): %v", cfg.ID, err)
		}
	}
	if err := st.SelectConfig(cfgA.ID); err != nil {
		t.Fatalf("SelectConfig(cfgA): %v", err)
	}

	a := newAppWithStore(st)
	t.Cleanup(func() {
		a.closeSplitRuntime()
		a.shutdown()
	})
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
		return newFakeNativePlayerSurface("test-native"), nil
	})
	disp := installSplitQueuedDispatcher(t, a)

	s := a.splitState()
	s.layoutMode = splitLayout2x1
	a.settings.splitLayoutMode = splitLayout2x1
	s.slots[0] = splitPresetTestSlot(chA, cfgA.ID, chA.Name(), false)
	saved, _, err := a.saveSplitPresetCurrent(s, "Race Preset")
	if err != nil {
		t.Fatalf("saveSplitPresetCurrent: %v", err)
	}

	// Reset cfgB back to uncached SQLite summary so overwriting with chB triggers async hydration.
	a.channelsLoaded[cfgB.ID] = false
	if reloadedB := a.findConfigByID(cfgB.ID); reloadedB != nil {
		reloadedB.Channels = nil
	}

	enteredRead := make(chan struct{})
	releaseRead := make(chan struct{})
	prevHook := splitReadConfigForEpochHook
	t.Cleanup(func() { splitReadConfigForEpochHook = prevHook })
	splitReadConfigForEpochHook = func(app *app, st *store.Store, epoch uint64, id string) (*model.Config, error) {
		if id == cfgB.ID {
			close(enteredRead)
			<-releaseRead
		}
		return app.readConfigForEpoch(st, epoch, id)
	}

	// 1. Start overwriting the preset from a layout containing uncached cfgB.
	s.layoutMode = splitLayoutGrid
	a.settings.splitLayoutMode = splitLayoutGrid
	s.slots[0] = splitPresetTestSlot(chA, cfgA.ID, chA.Name(), false)
	s.slots[1] = splitPresetTestSlot(chB, cfgB.ID, chB.Name(), false)
	a.requestOverwriteSplitPreset(s, saved.ID, "")
	genAfterAsyncStart := s.presetMutateGen

	select {
	case <-enteredRead:
	case <-time.After(2 * time.Second):
		t.Fatal("async overwrite did not begin reading uncached cfgB")
	}

	// 2. Overwrite the same preset again from a fully cached 3x2 layout while the first read is still pending.
	s.layoutMode = splitLayout3x2
	a.settings.splitLayoutMode = splitLayout3x2
	for i := range s.slots {
		s.slots[i] = splitSlot{}
	}
	s.slots[0] = splitPresetTestSlot(chA, cfgA.ID, chA.Name(), false)
	s.slots[1] = splitPresetTestSlot(chA2, cfgA.ID, chA2.Name(), false)
	a.requestOverwriteSplitPreset(s, saved.ID, "")

	if s.presetMutateGen <= genAfterAsyncStart {
		t.Fatalf("cached overwrite did not advance presetMutateGen: got %d, started at %d", s.presetMutateGen, genAfterAsyncStart)
	}
	if len(s.presets) != 1 || s.presets[0].LayoutMode != splitLayout3x2 || len(s.presets[0].Slots) != 2 {
		t.Fatalf("cached 3x2 overwrite did not commit immediately: %+v", s.presets)
	}

	// 3. Switch live layout to 3x3 before the delayed first read completes.
	s.layoutMode = splitLayout3x3
	a.settings.splitLayoutMode = splitLayout3x3
	s.slots[2] = splitPresetTestSlot(chA, cfgA.ID, chA.Name(), false)

	// 4. Release the delayed first read and drain UI dispatches: saved preset MUST stay 3x2!
	close(releaseRead)
	time.Sleep(20 * time.Millisecond)
	disp.drainOnce()

	if len(s.presets) != 1 || s.presets[0].LayoutMode != splitLayout3x2 || len(s.presets[0].Slots) != 2 {
		t.Fatalf("delayed async overwrite clobbered cached 3x2 preset: got %+v", s.presets)
	}
	persisted := a.loadSplitPresetsFromStore()
	if len(persisted) != 1 || persisted[0].LayoutMode != splitLayout3x2 || len(persisted[0].Slots) != 2 {
		t.Fatalf("persisted preset clobbered by delayed async overwrite: got %+v", persisted)
	}

	// Also verify synchronous save, rename, and delete advance presetMutateGen.
	genBeforeSave := s.presetMutateGen
	other, _, err := a.saveSplitPresetCurrent(s, "Second Preset")
	if err != nil {
		t.Fatalf("saveSplitPresetCurrent(Second Preset): %v", err)
	}
	if s.presetMutateGen <= genBeforeSave {
		t.Fatalf("sync saveSplitPresetCurrent did not advance presetMutateGen: %d -> %d", genBeforeSave, s.presetMutateGen)
	}
	genBeforeRename := s.presetMutateGen
	if err := a.renameSplitPreset(s, other.ID, "Second Renamed"); err != nil {
		t.Fatalf("renameSplitPreset: %v", err)
	}
	if s.presetMutateGen <= genBeforeRename {
		t.Fatalf("renameSplitPreset did not advance presetMutateGen: %d -> %d", genBeforeRename, s.presetMutateGen)
	}
	genBeforeDelete := s.presetMutateGen
	if err := a.deleteSplitPreset(s, other.ID); err != nil {
		t.Fatalf("deleteSplitPreset: %v", err)
	}
	if s.presetMutateGen <= genBeforeDelete {
		t.Fatalf("deleteSplitPreset did not advance presetMutateGen: %d -> %d", genBeforeDelete, s.presetMutateGen)
	}
}

func TestSplitPickerAsyncHydrationRevalidatesArchivedAndDeletedSources(t *testing.T) {
	for _, mode := range []string{"archive", "delete"} {
		t.Run(mode, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "binggantv.db")
			st, err := store.Open(dbPath)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })

			chA := model.Channel{
				model.KeyName:       "Alpha Active",
				model.KeyURL:        "https://example.test/alpha.m3u8",
				model.KeyGroupTitle: "News",
			}
			chA.EnsureEntryID("alpha-1")
			ch1 := model.Channel{
				model.KeyName:       "SourceOne RemovedMidHydrate",
				model.KeyURL:        "https://example.test/src1.m3u8",
				model.KeyGroupTitle: "Sports",
			}
			ch1.EnsureEntryID("src1-1")
			ch2 := model.Channel{
				model.KeyName:       "SourceTwo StillLive",
				model.KeyURL:        "https://example.test/src2.m3u8",
				model.KeyGroupTitle: "Movies",
			}
			ch2.EnsureEntryID("src2-1")

			cfgA := &model.Config{ID: "cfg-a", Title: "Config A", Selected: true, Channels: []model.Channel{chA}}
			cfg1 := &model.Config{ID: "cfg-1", Title: "Config 1", Selected: false, Channels: []model.Channel{ch1}}
			cfg2 := &model.Config{ID: "cfg-2", Title: "Config 2", Selected: false, Channels: []model.Channel{ch2}}
			for _, cfg := range []*model.Config{cfgA, cfg1, cfg2} {
				if err := st.SaveConfig(cfg); err != nil {
					t.Fatalf("SaveConfig(%s): %v", cfg.ID, err)
				}
			}
			if err := st.SelectConfig(cfgA.ID); err != nil {
				t.Fatalf("SelectConfig(cfgA): %v", err)
			}

			// Reload from SQLite so cfg1 and cfg2 start unhydrated.
			a := newAppWithStore(st)
			t.Cleanup(func() {
				a.closeSplitRuntime()
				a.shutdown()
			})
			installSplitNativeConstructor(t, func() (nativePlayerSurface, error) {
				return newFakeNativePlayerSurface("test-native"), nil
			})
			disp := installSplitQueuedDispatcher(t, a)

			if a.channelsLoaded[cfg1.ID] || a.channelsLoaded[cfg2.ID] {
				t.Fatalf("expected cfg1 and cfg2 unhydrated initially: 1=%t 2=%t", a.channelsLoaded[cfg1.ID], a.channelsLoaded[cfg2.ID])
			}

			var src1Once, src2Once sync.Once
			src1Done := make(chan struct{})
			src2Entered := make(chan struct{})
			releaseSrc2 := make(chan struct{})
			prevHook := splitReadConfigForEpochHook
			t.Cleanup(func() { splitReadConfigForEpochHook = prevHook })
			splitReadConfigForEpochHook = func(app *app, st *store.Store, epoch uint64, id string) (*model.Config, error) {
				switch id {
				case cfg1.ID:
					res, err := app.readConfigForEpoch(st, epoch, id)
					src1Once.Do(func() { close(src1Done) })
					return res, err
				case cfg2.ID:
					src2Once.Do(func() { close(src2Entered) })
					<-releaseSrc2
					return app.readConfigForEpoch(st, epoch, id)
				default:
					return app.readConfigForEpoch(st, epoch, id)
				}
			}

			view := newUITester(t, a.splitWindowView, 960, 600)
			a.openSplitPicker(0)
			view.Frame()

			// Wait until source 1 has ALREADY been read off-thread and source 2 is pending.
			select {
			case <-src1Done:
			case <-time.After(2 * time.Second):
				t.Fatal("source 1 did not finish off-thread SQLite read")
			}
			select {
			case <-src2Entered:
			case <-time.After(2 * time.Second):
				t.Fatal("source 2 did not enter off-thread SQLite read")
			}

			// Archive or delete source 1 on the UI thread while source 2 is still pending.
			if mode == "archive" {
				liveCfg1 := a.findConfigByID(cfg1.ID)
				if liveCfg1 == nil {
					t.Fatal("cfg1 missing from a.configs")
				}
				liveCfg1.Archive = true
				a.bumpConfigRev(cfg1.ID)
			} else {
				for i := range a.configs {
					if a.configs[i] != nil && a.configs[i].ID == cfg1.ID {
						a.configs = append(a.configs[:i], a.configs[i+1:]...)
						break
					}
				}
				delete(a.configsByID, cfg1.ID)
				delete(a.channelsLoaded, cfg1.ID)
			}
			a.publishUI(changeCatalog)
			view.Frame()

			// Let source 2 finish hydrating and drain dispatches until both the hydration
			// completion and its live-catalog revalidation pass have settled.
			close(releaseSrc2)
			s := a.splitState()
			deadline := time.Now().Add(2 * time.Second)
			for !s.pickerFilterValid || s.pickerHydrateActive || s.pickerSearchCancel != nil {
				if time.Now().After(deadline) {
					t.Fatal("timed out waiting for async picker revalidation to settle")
				}
				disp.waitAndDrain(t, 2*time.Second)
			}
			view.Frame()

			// Source 1's channel MUST NOT appear in the picker UI, cached pickerAll, or filtered list, and MUST NOT be selectable!
			if view.HasText(ch1.Name()) {
				t.Fatalf("%s source 1 channel %q rendered in picker: %q", mode, ch1.Name(), view.Texts())
			}
			if !view.HasText(chA.Name()) || !view.HasText(ch2.Name()) {
				t.Fatalf("live channels missing from picker after hydration: %q", view.Texts())
			}
			if err := view.Click(ch1.Name()); err == nil {
				t.Fatalf("%s source 1 channel %q was clickable/selectable in picker", mode, ch1.Name())
			}

			for _, entry := range s.pickerAll {
				if entry.configID == cfg1.ID || entry.channel.Name() == ch1.Name() {
					t.Fatalf("%s source 1 leaked into s.pickerAll under current catalog key: %+v", mode, entry)
				}
			}
			for _, entry := range s.pickerFiltered {
				if entry.configID == cfg1.ID || entry.channel.Name() == ch1.Name() {
					t.Fatalf("%s source 1 leaked into s.pickerFiltered: %+v", mode, entry)
				}
			}
			if a.channelsLoaded[cfg1.ID] {
				t.Fatalf("%s source 1 unexpectedly installed hydrated channels into memory", mode)
			}
			if !a.channelsLoaded[cfg2.ID] {
				t.Fatal("live source 2 did not install hydrated channels into memory")
			}

			// Live source 2 channel remains selectable.
			if err := view.Click(ch2.Name()); err != nil {
				t.Fatalf("click live source 2 channel %q: %v", ch2.Name(), err)
			}
			view.Frame()
			if s.slots[0].channel == nil || s.slots[0].channel.Name() != ch2.Name() || s.slots[0].configID != cfg2.ID {
				t.Fatalf("slot 0 after selecting live source 2 = %+v, want %q/%q", s.slots[0], cfg2.ID, ch2.Name())
			}
		})
	}
}
