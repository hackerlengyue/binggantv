package main

import (
	"math/bits"
	"slices"
	"sync"
	"time"
	"unsafe"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/scan"
	"binggantv/internal/updater"
)

// uiChange is a bitmask of canonical model domains whose revisions advance on
// publication. Each retained window subscribes only to the bits it projects.
type uiChange uint32

const (
	changeAppearance uiChange = 1 << iota
	changeNavigation
	changeCatalog
	changeCatalogCards
	changePlayerChrome
	changePlayerTransport
	changePlayerGuide
	changePlayerCaptions
	changeSplitLayout
	changeSplitTiles
	changeBrowserTabs
	changeBrowserPage
	changeBrowserCollections
	changeSettings
	changeModal
	changeQuick
	changeScan
	changeNotices
	changeShortcuts
)

const uiChangeCount = 19

const changeAll uiChange = (1 << uiChangeCount) - 1

type uiRevisions [uiChangeCount]uint64

type windowKind uint8

const (
	windowMain windowKind = iota
	windowPlayer
	windowPlayerInfo
	windowPlayerEPG
	windowPlayerCast
	windowSettings
	windowConfigForm
	windowQuick
	windowScan
	windowBrowser
	windowSplit
	// windowPlayerNav is the single player-owned companion window that hosts
	// the info, guide, routes, channels and cast tabs.
	windowPlayerNav
	windowKindCount
)

func windowKindScope(kind windowKind) windowScope {
	switch kind {
	case windowMain, windowConfigForm:
		return winScopeMain
	case windowPlayer, windowPlayerInfo, windowPlayerEPG, windowPlayerCast, windowPlayerNav:
		return winScopePlayer
	case windowSettings:
		return winScopeSettings
	case windowQuick:
		return winScopeQuick
	case windowScan:
		return winScopeScan
	case windowBrowser:
		return winScopeBrowser
	case windowSplit:
		return winScopeSplit
	default:
		return winScopeMain
	}
}

type appSignals struct {
	mu           sync.Mutex
	slots        [uiChangeCount]*ui.Signal[uint64]
	slotsReady   bool
	revisions    *ui.Signal[uiRevisions] // lazy compatibility shim
	nativeHidden [windowKindCount]*ui.Signal[bool]
}

type windowSignals struct {
	kind       windowKind
	scope      windowScope
	alive      bool
	hidden     ui.Reader[bool]
	active     ui.Reader[bool]
	size       ui.Reader[ui.Size]
	titleBar   ui.Reader[ui.TitleBar]
	appearance appearanceSignals
	catalog    catalogSignals
	player     playerSignals
	split      splitSignals
	browser    browserSignals
	settings   settingsSignals
	modal      modalSignals
	quick      quickSignals
	scan       scanSignals
}

type appearanceSignals struct {
	language            *ui.Signal[string]
	resolvedLang        *ui.Signal[i18n.Lang]
	appearance          *ui.Signal[string]
	shortcutEpoch       *ui.Signal[uint64]
	shortcutRecordingID *ui.Signal[string]
}

type catalogSignals struct {
	activeTab           *ui.Signal[string]
	sidebarSel          *ui.Signal[string]
	activeConfigID      *ui.Signal[string]
	selectedFilter      *ui.Signal[string]
	searchQuery         *ui.Signal[string]
	favSearchQuery      *ui.Signal[string]
	favGroupFilter      *ui.Signal[string]
	cfgSearchQuery      *ui.Signal[string]
	globalSearchQuery   *ui.Signal[string]
	homeSelectedID      *ui.Signal[string]
	favSelectedID       *ui.Signal[string]
	searchSelectedKey   *ui.Signal[string]
	sidebarWidth        *ui.Signal[float32]
	collapsed           *ui.Signal[bool]
	previewPaused       *ui.Signal[bool]
	configsEditMode     *ui.Signal[bool]
	showArchivedConfigs *ui.Signal[bool]
	batchSelectMode     *ui.Signal[bool]
	homeMediaMode       *ui.Signal[int]
	homeMediaBusy       *ui.Signal[bool]
	configsRev          *ui.Signal[uint64]
	activeConfigRev     *ui.Signal[uint64]
	favoritesRev        *ui.Signal[uint64]
	cardsRev            *ui.Signal[uint64]
	selectionEpoch      *ui.Signal[uint64]
	configs             *ui.Signal[[]*model.Config]
	favorites           *ui.Signal[[]model.Favorite]
	recentPlayed        *ui.Signal[[]model.RecentlyPlay]
	batchSelected       *ui.Set[string]
	configsSynced       bool
	configsLastRev      uint64
	configsLastPtr      **model.Config
	configsLastLen      int
	favoritesSynced     bool
	favoritesLastRev    uint64
	favoritesLastPtr    *model.Favorite
	favoritesLastLen    int
	recentSynced        bool
	recentLastRev       uint64
	recentLastPtr       *model.RecentlyPlay
	recentLastLen       int
}

type playerSignals struct {
	configID          *ui.Signal[string]
	statusHint        *ui.Signal[string]
	loadErr           *ui.Signal[string]
	channelFilter     *ui.Signal[string]
	epgSelectedDay    *ui.Signal[string]
	channel           *ui.Signal[model.Channel]
	playlist          *ui.Signal[[]model.Channel]
	playlistConfigIDs *ui.Signal[[]string]
	playlistIdx       *ui.Signal[int]
	activeRoute       *ui.Signal[int]
	aspectIdx         *ui.Signal[int]
	rateIdx           *ui.Signal[int]
	drawerTab         *ui.Signal[int]
	audioOffsetM      *ui.Signal[int]
	subtitleMode      *ui.Signal[int]
	subOffsetMs       *ui.Signal[int]
	audioTrackIdx     *ui.Signal[int]
	subTrackIdx       *ui.Signal[int]
	playing           *ui.Signal[bool]
	muted             *ui.Signal[bool]
	pinned            *ui.Signal[bool]
	fullScreen        *ui.Signal[bool]
	miniMode          *ui.Signal[bool]
	drawerOpen        *ui.Signal[bool]
	volumePopoverOpen *ui.Signal[bool]
	controlsHidden    *ui.Signal[bool]
	loading           *ui.Signal[bool]
	epgLoading        *ui.Signal[bool]
	dlnaModalOpen     *ui.Signal[bool]
	sessionActive     *ui.Signal[bool]
	qualityEnhance    *ui.Signal[bool]
	frameInterp       *ui.Signal[bool]
	position          *ui.Signal[time.Duration]
	duration          *ui.Signal[time.Duration]
	seekPos           *ui.Signal[float64]
	volume            *ui.Signal[float64]
	epgResult         *ui.Signal[*epg.LookupResult]
	sessionID         *ui.Signal[uint64]
	guideRev          *ui.Signal[uint64]
	captionRev        *ui.Signal[uint64]
}

type splitSignals struct {
	layoutMode        *ui.Signal[string]
	pickerQuery       *ui.Signal[string]
	pickerSelectedKey *ui.Signal[string]
	activeSlot        *ui.Signal[int]
	zoomedSlot        *ui.Signal[int]
	pickerSlot        *ui.Signal[int]
	pickerSource      *ui.Signal[int]
	globalMuted       *ui.Signal[bool]
	pauseOthersOnZoom *ui.Signal[bool]
	tilesRev          *ui.Signal[uint64]
	presetsRev        *ui.Signal[uint64]
	pickerEntries     *ui.Signal[[]splitPickerEntry]
	presets           *ui.Signal[[]splitPreset]
}

type browserSignals struct {
	activeTabID   *ui.Signal[string]
	historyQuery  *ui.Signal[string]
	snifferFilter *ui.Signal[string]
	statusMsg     *ui.Signal[string]
	findQuery     *ui.Signal[string]
	showBookmarks *ui.Signal[bool]
	showHistory   *ui.Signal[bool]
	showSniffer   *ui.Signal[bool]
	statusErr     *ui.Signal[bool]
	findOpen      *ui.Signal[bool]
	historyPaused *ui.Signal[bool]
	findActive    *ui.Signal[int]
	findMatches   *ui.Signal[int]
	tabsRev       *ui.Signal[uint64]
	pageRev       *ui.Signal[uint64]
	bookmarksRev  *ui.Signal[uint64]
	historyRev    *ui.Signal[uint64]
	snifferRev    *ui.Signal[uint64]
	bookmarks     *ui.Signal[[]model.BrowserBookmark]
	history       *ui.Signal[[]browserHistoryListItem]
}

type settingsSignals struct {
	values             *ui.Signal[uiSettings]
	categoryID         *ui.Signal[string]
	subSheet           *ui.Signal[string]
	dangerConfirmKind  *ui.Signal[string]
	updateCheckErr     *ui.Signal[string]
	resetConfirmOpen   *ui.Signal[bool]
	backupBusy         *ui.Signal[bool]
	webdavTestBusy     *ui.Signal[bool]
	updateCheckBusy    *ui.Signal[bool]
	updateLogModalOpen *ui.Signal[bool]
	faqModalOpen       *ui.Signal[bool]
	updateCheckResult  *ui.Signal[*updater.Result]
	updateCheckLastAt  *ui.Signal[time.Time]
	userProxies        *ui.Signal[[]model.UserProxy]
	opsRev             *ui.Signal[uint64]
}

type modalSignals struct {
	addConfigOpen       *ui.Signal[bool]
	editConfigOpen      *ui.Signal[bool]
	guideOpen           *ui.Signal[bool]
	shareOpen           *ui.Signal[bool]
	deepLinkConfirmOpen *ui.Signal[bool]
	addChannelOpen      *ui.Signal[bool]
	editChannelOpen     *ui.Signal[bool]
	channelDetailOpen   *ui.Signal[bool]
	categoryOpen        *ui.Signal[bool]
	batchMoveOpen       *ui.Signal[bool]
	lanOpen             *ui.Signal[bool]
	configFormRev       *ui.Signal[uint64]
	channelFormRev      *ui.Signal[uint64]
	shareRev            *ui.Signal[uint64]
	lanRev              *ui.Signal[uint64]
}

type quickSignals struct {
	tab          *ui.Signal[int]
	url          *ui.Signal[string]
	name         *ui.Signal[string]
	ua           *ui.Signal[string]
	referer      *ui.Signal[string]
	headers      *ui.Signal[string]
	httpProxy    *ui.Signal[string]
	socks5Proxy  *ui.Signal[string]
	historyQuery *ui.Signal[string]
	err          *ui.Signal[string]
	history      *ui.Signal[[]quickPlayRecord]
	localHistory *ui.Signal[[]localVideoRecord]
	probeRev     *ui.Signal[uint64]
}

type scanSignals struct {
	mode         *ui.Signal[int]
	total        *ui.Signal[int]
	completed    *ui.Signal[int]
	found        *ui.Signal[int]
	concurrency  *ui.Signal[float64]
	timeout      *ui.Signal[float64]
	template     *ui.Signal[string]
	customUA     *ui.Signal[string]
	err          *ui.Signal[string]
	advancedOpen *ui.Signal[bool]
	running      *ui.Signal[bool]
	cancelling   *ui.Signal[bool]
	saving       *ui.Signal[bool]
	exporting    *ui.Signal[bool]
	phase        *ui.Signal[scan.Phase]
	results      *ui.Signal[[]scan.Result]
}

func (c *catalogSignals) recordConfigs(configs []*model.Config, rev uint64) {
	c.configsSynced = true
	c.configsLastRev = rev
	c.configsLastPtr = unsafe.SliceData(configs)
	c.configsLastLen = len(configs)
}

func (c *catalogSignals) recordFavorites(favorites []model.Favorite, rev uint64) {
	c.favoritesSynced = true
	c.favoritesLastRev = rev
	c.favoritesLastPtr = unsafe.SliceData(favorites)
	c.favoritesLastLen = len(favorites)
}

func (c *catalogSignals) recordRecentPlayed(recent []model.RecentlyPlay, rev uint64) {
	c.recentSynced = true
	c.recentLastRev = rev
	c.recentLastPtr = unsafe.SliceData(recent)
	c.recentLastLen = len(recent)
}

func (c *catalogSignals) syncConfigs(configs []*model.Config, rev uint64, forceOnChange bool) {
	if c.configs == nil {
		return
	}
	ptr := unsafe.SliceData(configs)
	n := len(configs)
	if c.configsSynced && c.configsLastRev == rev && c.configsLastPtr == ptr && c.configsLastLen == n {
		return
	}
	c.configsSynced = true
	c.configsLastRev = rev
	c.configsLastPtr = ptr
	c.configsLastLen = n
	if forceOnChange || !pagesSameConfigs(c.configs.Peek(), configs) {
		c.configs.Set(slices.Clone(configs))
	}
}

func (c *catalogSignals) syncFavorites(favorites []model.Favorite, rev uint64, forceOnChange bool) {
	if c.favorites == nil {
		return
	}
	ptr := unsafe.SliceData(favorites)
	n := len(favorites)
	if c.favoritesSynced && c.favoritesLastRev == rev && c.favoritesLastPtr == ptr && c.favoritesLastLen == n {
		return
	}
	c.favoritesSynced = true
	c.favoritesLastRev = rev
	c.favoritesLastPtr = ptr
	c.favoritesLastLen = n
	if forceOnChange || !pagesSameFavorites(c.favorites.Peek(), favorites) {
		c.favorites.Set(slices.Clone(favorites))
	}
}

func (c *catalogSignals) syncRecentPlayed(recent []model.RecentlyPlay, rev uint64, forceOnChange bool) {
	if c.recentPlayed == nil {
		return
	}
	ptr := unsafe.SliceData(recent)
	n := len(recent)
	if c.recentSynced && c.recentLastRev == rev && c.recentLastPtr == ptr && c.recentLastLen == n {
		return
	}
	c.recentSynced = true
	c.recentLastRev = rev
	c.recentLastPtr = ptr
	c.recentLastLen = n
	if forceOnChange || !pagesSameRecentlyPlayed(c.recentPlayed.Peek(), recent) {
		c.recentPlayed.Set(slices.Clone(recent))
	}
}

// ensureRevisionSlots initializes the per-bit revision signals on first mount.
func (a *app) ensureRevisionSlots() {
	a.signals.mu.Lock()
	if !a.signals.slotsReady {
		for i := range uiChangeCount {
			a.signals.slots[i] = ui.NewSignal[uint64](0)
		}
		a.signals.slotsReady = true
	}
	a.signals.mu.Unlock()
}

// ensureRevisionSignal lazily initializes the legacy monolithic revision signal
// only when a caller explicitly requests it.
func (a *app) ensureRevisionSignal() *ui.Signal[uiRevisions] {
	a.signals.mu.Lock()
	defer a.signals.mu.Unlock()
	if a.signals.revisions == nil {
		var init uiRevisions
		if a.signals.slotsReady {
			for i := range uiChangeCount {
				init[i] = a.signals.slots[i].Peek()
			}
		}
		a.signals.revisions = ui.NewSignal(init)
	}
	return a.signals.revisions
}

// registerWindowNativeHidden registers a concrete window's native hidden/minimized
// signal before its first mount so hidden windows drop revision subscriptions.
func (a *app) registerWindowNativeHidden(kind windowKind, hidden bool) *ui.Signal[bool] {
	gate := ui.NewSignal(hidden)
	if kind < windowKindCount {
		a.signals.mu.Lock()
		a.signals.nativeHidden[kind] = gate
		a.signals.mu.Unlock()
	}
	return gate
}

// clearWindowNativeHidden clears the native hidden slot on window close only if
// the slot still holds gate (protecting a freshly reopened replacement window).
func (a *app) clearWindowNativeHidden(kind windowKind, gate *ui.Signal[bool]) {
	if kind >= windowKindCount || gate == nil {
		return
	}
	a.signals.mu.Lock()
	if a.signals.nativeHidden[kind] == gate {
		a.signals.nativeHidden[kind] = nil
	}
	a.signals.mu.Unlock()
}

func (a *app) nativeHiddenGate(kind windowKind) *ui.Signal[bool] {
	if kind >= windowKindCount {
		return nil
	}
	a.signals.mu.Lock()
	gate := a.signals.nativeHidden[kind]
	a.signals.mu.Unlock()
	return gate
}

// publishUI increments only the per-bit revision signals named by changes.
// Single-bit publishes (such as 60Hz changePlayerTransport) do one Signal.Set
// and wake only watchers subscribed to that bit.
func (a *app) publishUI(changes uiChange) {
	if changes == 0 {
		return
	}
	a.signals.mu.Lock()
	slotsReady := a.signals.slotsReady
	revSig := a.signals.revisions
	a.signals.mu.Unlock()
	if !slotsReady && revSig == nil {
		return
	}
	if slotsReady {
		if changes&(changes-1) == 0 {
			if idx := bits.TrailingZeros32(uint32(changes)); idx < uiChangeCount {
				sig := a.signals.slots[idx]
				sig.Set(sig.Peek() + 1)
			}
		} else {
			for m := uint32(changes); m != 0; m &= m - 1 {
				if idx := bits.TrailingZeros32(m); idx < uiChangeCount {
					sig := a.signals.slots[idx]
					sig.Set(sig.Peek() + 1)
				}
			}
		}
	}
	if revSig != nil {
		cur := revSig.Peek()
		for m := uint32(changes); m != 0; m &= m - 1 {
			if idx := bits.TrailingZeros32(m); idx < uiChangeCount {
				cur[idx]++
			}
		}
		revSig.Set(cur)
	}
}

// dispatchUI enqueues fn onto the app FIFO and publishes changes once the batch drains.
// When no window manager or test dispatcher is installed, fn runs inline and publishes changes.
func (a *app) dispatchUI(changes uiChange, fn func()) {
	if fn == nil {
		if changes != 0 {
			a.dispatch(func() { a.publishUI(changes) })
		}
		return
	}
	a.dispatchMu.RLock()
	d := a.dispatchUIFn
	fallback := a.dispatchFn
	a.dispatchMu.RUnlock()
	if d != nil {
		d(changes, fn)
		return
	}
	if fallback != nil {
		fallback(func() {
			fn()
			if changes != 0 {
				a.publishUI(changes)
			}
		})
		return
	}
	fn()
	if changes != 0 {
		a.publishUI(changes)
	}
}

// dispatchUIQuiet enqueues fn onto the app FIFO and publishes only the uiChange bits fn returns.
func (a *app) dispatchUIQuiet(fn func() uiChange) {
	if fn == nil {
		return
	}
	a.dispatchMu.RLock()
	q := a.dispatchUIQuietFn
	fallback := a.dispatchFn
	a.dispatchMu.RUnlock()
	if q != nil {
		q(fn)
		return
	}
	if fallback != nil {
		fallback(func() {
			if changes := fn(); changes != 0 {
				a.publishUI(changes)
			}
		})
		return
	}
	if changes := fn(); changes != 0 {
		a.publishUI(changes)
	}
}

// mountWindowUI wraps a retained window view builder: it captures window-level
// MyGo 1.0 readers, gates visibility against both native hide/minimize and
// context occlusion, initializes shared appearance signals, and marks the mount
// dead on ui.OnCleanup so stale posted closures never run after teardown.
func (a *app) mountWindowUI(kind windowKind, view func(*windowSignals)) func() {
	return func() {
		a.ensureRevisionSlots()
		c := ui.Current()
		gate := a.nativeHiddenGate(kind)
		ctxHidden := c.WindowHidden()
		var hidden ui.Reader[bool] = ctxHidden
		if gate != nil {
			hidden = ui.NewMemo(func() bool {
				return gate.Get() || ctxHidden.Get()
			})
		}
		w := &windowSignals{
			kind:     kind,
			scope:    windowKindScope(kind),
			alive:    true,
			hidden:   hidden,
			active:   c.WindowActive(),
			size:     c.Size(),
			titleBar: c.TitleBar(),
			appearance: appearanceSignals{
				language:            ui.NewSignal(a.settings.language),
				resolvedLang:        ui.NewSignal(i18n.ResolveLanguage(a.settings.language)),
				appearance:          ui.NewSignal(a.settings.appearance),
				shortcutEpoch:       ui.NewSignal[uint64](0),
				shortcutRecordingID: ui.NewSignal(a.shortcutRecordingID),
			},
		}
		ui.OnCleanup(func() {
			w.alive = false
		})
		a.watchWindowUI(w, changeAppearance|changeShortcuts, func() {
			w.appearance.language.Set(a.settings.language)
			w.appearance.resolvedLang.Set(i18n.ResolveLanguage(a.settings.language))
			w.appearance.appearance.Set(a.settings.appearance)
			w.appearance.shortcutRecordingID.Set(a.shortcutRecordingID)
			w.appearance.shortcutEpoch.Set(a.shortcutEpoch)
		})
		if view != nil {
			view(w)
		}
	}
}

type watchSlotState struct {
	visible bool
	revSum  uint64
}

func changeSlotIndices(mask uiChange) []int {
	if mask == 0 {
		return nil
	}
	idxs := make([]int, 0, bits.OnesCount32(uint32(mask)))
	for m := uint32(mask); m != 0; m &= m - 1 {
		if idx := bits.TrailingZeros32(m); idx < uiChangeCount {
			idxs = append(idxs, idx)
		}
	}
	return idxs
}

func (a *app) readSlotSum(idxs []int) uint64 {
	if len(idxs) == 1 {
		return a.signals.slots[idxs[0]].Get()
	}
	var sum uint64
	for _, idx := range idxs {
		sum += a.signals.slots[idx].Get()
	}
	return sum
}

func maskRevisions(rev uiRevisions, mask uiChange) uiRevisions {
	var out uiRevisions
	for m := uint32(mask); m != 0; m &= m - 1 {
		if idx := bits.TrailingZeros32(m); idx < uiChangeCount {
			out[idx] = rev[idx]
		}
	}
	return out
}

// peekRevisionSlot returns the current value of one per-bit revision slot without tracking.
func (a *app) peekRevisionSlot(idx int) uint64 {
	if idx < 0 || idx >= uiChangeCount {
		return 0
	}
	a.signals.mu.Lock()
	var sig *ui.Signal[uint64]
	if a.signals.slotsReady {
		sig = a.signals.slots[idx]
	}
	a.signals.mu.Unlock()
	if sig == nil {
		return 0
	}
	return sig.Peek()
}

// readMaskedSlots tracks only the per-bit slots named by idxs and returns their values in a uiRevisions array.
func (a *app) readMaskedSlots(idxs []int) uiRevisions {
	var out uiRevisions
	for _, idx := range idxs {
		out[idx] = a.signals.slots[idx].Get()
	}
	return out
}

// watchChanges subscribes to only the per-bit revision slots named by changes.
func (a *app) watchChanges(changes uiChange, apply func()) {
	if apply == nil {
		return
	}
	a.ensureRevisionSlots()
	idxs := changeSlotIndices(changes)
	ui.Watch(func() uint64 {
		return a.readSlotSum(idxs)
	}, func(_, _ uint64) {
		apply()
	})
}

// watchWindowUI projects canonical model state into window-local signals while
// the window is visible. When hidden, the computed value returns zero without
// reading any revision slots, dropping all subscriptions until the window
// becomes visible again, at which point apply runs once to catch up.
func (a *app) watchWindowUI(w *windowSignals, changes uiChange, apply func()) {
	if w == nil || apply == nil {
		return
	}
	a.ensureRevisionSlots()
	idxs := changeSlotIndices(changes)
	ui.Watch(func() watchSlotState {
		if w.hidden != nil && w.hidden.Get() {
			return watchSlotState{}
		}
		return watchSlotState{
			visible: true,
			revSum:  a.readSlotSum(idxs),
		}
	}, func(cur, _ watchSlotState) {
		if !cur.visible || !w.alive {
			return
		}
		apply()
	})
}

// postWindowUI posts fn onto c's main loop and runs it only if w is still alive.
func (a *app) postWindowUI(w *windowSignals, c *ui.Context, fn func()) {
	if w == nil || c == nil || fn == nil {
		return
	}
	c.Post(func() {
		if !w.alive {
			return
		}
		fn()
	})
}
