package main

import (
	"cmp"
	"container/list"
	"context"
	"fmt"
	"image"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/player"
	"binggantv/internal/preview"
	"binggantv/internal/source"
)

func svgFillIcon(shapes string) *ui.SVG {
	return ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16" fill="currentColor">` + shapes + `</svg>`))
}

// locText translates a zh-Hans UI phrase into the language chosen in Settings. A phrase the
// dictionary does not cover yet falls back to the zh-Hans phrase itself.
func (a *app) locText(zh string) string {
	return i18n.T(a.settings.language, zh)
}

// pageModalOpen reports whether the Main window has a modal open, so a page-level Escape shortcut
// leaves the modal to close itself instead of also leaving batch or edit mode behind it. When the
// Scan tool or Config Form runs in its own native window, its flag belongs to that window rather
// than blocking Main window shortcuts or OS/Dock menu actions.
//
// The Channels / Favorites batch dialogs are only rendered by the page that owns them, so a flag
// left set while another tab is showing would otherwise claim a modal that nothing paints and no
// click can close, locking out every shortcut. Clearing the orphaned state here keeps that from
// happening whatever path moved the user off the page.
func (a *app) pageModalOpen() bool {
	extra := a.pagesExtra()
	a.clearOrphanedBatchModals(extra)
	if a.channelModalOpen || a.editChModalOpen || a.detailChModalOpen || a.catModalOpen ||
		a.favGroupModalOpen || a.batchMoveModalOpen || a.configsBatchDeleteOpen || a.guideModalOpen ||
		a.deleteConfirmOpen || a.lanModalOpen || a.shareLinkOpen || a.deepLinkPlayConfirmOpen || extra.batchDeleteConfirmOpen ||
		a.vodSeriesModalOpen() {
		return true
	}
	if !a.hasConfigFormWindow() && (a.addModalOpen || a.editCfgModalOpen) {
		return true
	}
	if !a.hasScanWindow() && a.scanModalOpen {
		return true
	}
	return false
}

// clearOrphanedBatchModals clears dialogs whose owning page or config is gone.
func (a *app) clearOrphanedBatchModals(extra *pagesExtraState) {
	if a.configsBatchDeleteOpen && (!a.settings.showConfigTab || a.activeTab != "configs") {
		a.clearConfigsBatchDelete()
	}
	if a.favGroupModalOpen && (!a.settings.showFavoriteTab || a.activeTab != "favorites") {
		a.clearFavoriteGroupModal()
	}
	if !a.batchMoveModalOpen && !extra.batchDeleteConfirmOpen {
		return
	}
	channelsVisible := false
	if a.settings.showChannelTab && (a.activeTab == "home" || a.activeTab == "channels") {
		// Use the summary so checking modal ownership never reads SQLite.
		cfg := a.findConfigByID(a.activeConfigID)
		channelsVisible = cfg != nil && !cfg.Archive
	}
	if a.batchMoveModalOpen && (!channelsVisible || extra.batchMoveCfgID != a.activeConfigID) {
		a.closeBatchMoveDialog()
	}
	if !extra.batchDeleteConfirmOpen {
		return
	}
	if extra.batchDeleteFav {
		if a.activeTab != "favorites" || !a.settings.showFavoriteTab {
			a.clearBatchDeleteConfirm(extra)
		}
		return
	}
	if !channelsVisible || extra.batchDeleteCfgID != a.activeConfigID {
		a.clearBatchDeleteConfirm(extra)
	}
}

func (a *app) openBatchMoveDialog(cfgID string, items []model.Channel) {
	extra := a.pagesExtra()
	selected := a.materializeSelectedIDs(items, false)
	extra.batchMoveIDs = make(map[string]bool, len(selected))
	for _, id := range selected {
		extra.batchMoveIDs[id] = true
	}
	extra.batchMoveCfgID = cfgID
	extra.batchMoveError = ""
	a.batchMoveGroup = ""
	a.batchMoveModalOpen = true
}

func (a *app) closeBatchMoveDialog() {
	extra := a.pagesExtra()
	extra.batchMoveIDs = nil
	extra.batchMoveCfgID = ""
	extra.batchMoveError = ""
	a.batchMoveModalOpen = false
	a.batchMoveGroup = ""
}

func (a *app) confirmBatchMoveDialog() {
	extra := a.pagesExtra()
	if !a.batchMoveModalOpen || extra.batchMoveCfgID != a.activeConfigID {
		return
	}
	if len(extra.batchMoveIDs) == 0 {
		extra.batchMoveError = a.locText("未选择频道")
		return
	}
	if err := a.batchMoveChannelsGroup(extra.batchMoveCfgID, extra.batchMoveIDs, a.batchMoveGroup); err != nil {
		extra.batchMoveError = categoryMutationErrorText(a.settings.language, err)
		a.setNotice(extra.batchMoveError, true)
		return
	}
	a.closeBatchMoveDialog()
}

// clearBatchDeleteConfirm forgets the pending batch-delete confirmation and the selection it was
// captured from, so a stale dialog can never delete channels its page no longer shows.
func (a *app) clearBatchDeleteConfirm(extra *pagesExtraState) {
	extra.batchDeleteConfirmOpen = false
	extra.batchDeleteFav = false
	extra.batchDeleteCfgID = ""
	extra.batchDeleteIDs = nil
	extra.batchDeleteCount = 0
}

// pagesExtraState keeps the page-local state pages.go and channel_manage.go need beyond a *app's
// own fields. It is keyed by the app (see pagesExtra), so every app, and every test, gets its own
// independent state without touching the app struct in main.go.
type pagesExtraState struct {
	// Pending destructive confirmation on the Channels or Favorites page.
	batchMoveCfgID         string
	batchMoveIDs           map[string]bool
	batchDeleteConfirmOpen bool
	batchDeleteFav         bool
	batchDeleteCfgID       string
	batchDeleteIDs         []string
	batchDeleteCount       int

	// Two-step inline delete confirmation of the category manager, and the search text it was
	// last cleared on.
	catDeleteConfirmName string
	catSearchSeen        string

	// The row chosen on the Configs page, by config ID, kept across frames.
	configsSelectedID string
	// The active config ID the Configs page last mirrored into configsSelectedID. A
	// change means the active config moved from outside the list (sidebar, deletion,
	// deep link), so the row choice must follow it again (BUG-174).
	configsSelectedActiveCfg string
	// Only the latest manual refresh owns pending keys. A card keeps its key
	// until its capture returns, so the bounded capture queue can evict jobs.
	manualPreviewRev    uint64
	manualPreviewTarget manualPreviewTarget
	manualPreviewKeys   map[string]struct{}

	// The query the global search strip limits belong to, and its normalized form.
	globalSearchQuerySeen string
	globalSearchQueryNorm string
	searchQueryRevision   uint64
	favSearchQuerySeen    string
	favGroupFilterSeen    string

	// Per-frame network fingerprint and the probe keys memoized under it.
	probeNetSig string
	probeKeys   map[pagesProbeKey]string

	homeProjKey     pagesHomeProjectionKey
	homeProjUntil   time.Time
	homeScrollScope pagesHomeScrollScope
	homeProj        pagesChannelProjection
	homeProjOK      bool
	homeSortMode    string
	homeFilterMask  uint8

	favProjKey pagesFavProjectionKey
	favProj    pagesChannelProjection
	favProjOK  bool

	searchProj    pagesSearchProjection
	searchCancel  context.CancelFunc
	searchCatalog []pagesSearchConfig
	configsProj   pagesConfigsProjection

	thumbLRU pagesBitmapLRU
	logoLRU  pagesBitmapLRU

	// searchScope narrows the aggregated search to the applied config ("current") or
	// searches every config ("" / "all"). It is read by globalSearchProjection, so the
	// cached projection is rebuilt when the scope changes.
	searchScope        string
	searchHistoryItems []string

	// searchHydrateMu guards the two maps below, which background SQLite readers touch on
	// their own goroutines while the UI thread reads them every frame.
	searchHydrateMu sync.Mutex
	// searchHydrating holds the config IDs one background reader is loading right now, so a
	// 60fps render pass never spawns a second reader for a config already on its way.
	searchHydrating map[string]bool
	// searchHydrateFailures backs off a config whose SQLite read failed, so a broken
	// config is retried every searchHydrateBackoff instead of on every render frame.
	searchHydrateFailures map[string]searchHydrateFailure

	// marqueeClickSuppress swallows the click a card reports right after a drag-box
	// selection, so a drag never also toggles the channel it started on.
	marqueeClickSuppress bool

	// marqueePainted holds the card boxes painted in the last completed frame per page
	// prefix, and marqueePainting the ones the frame being laid out registers. Cards register
	// through Element.Draw, so a virtualized grid reports exactly the boxes it painted.
	// marqueeExcludedPainted/Painting track interactive controls (checkboxes, menu buttons)
	// that must not start a marquee drag. marqueeWrapRects holds the marquee wrapper's window
	// box from its last paint: input handlers run outside the build, where an Element from the
	// previous pass has expired.
	marqueePainted          map[string]map[string]pagesMarqueeCard
	marqueePainting         map[string]map[string]pagesMarqueeCard
	marqueeExcludedPainted  map[string][]ui.Rect
	marqueeExcludedPainting map[string][]ui.Rect
	marqueeWrapRects        map[string]ui.Rect
	marqueeWrapRTL          map[string]bool

	gridSelections map[*ui.GridState]pagesGridSelectionCache

	// Cached batch selected counts per page projection + selection revision so hover/scroll
	// frames in batch mode avoid scanning all N channels or allocating selected slices.
	homeBatchCountKey pagesHomeBatchCountKey
	homeBatchCount    int
	homeBatchCountOK  bool

	favBatchCountKey pagesFavBatchCountKey
	favBatchCount    int
	favBatchCountOK  bool

	// Monotonic revision bumped on every channel projection rebuild for O(1) dragOrderGuard.
	projRev uint64

	// Cached per-category channel counts for the category management modal.
	catCountsKey pagesCategoryCountsKey
	catCounts    map[string]int
	catCountsOK  bool

	// Cached lowercased (name, group) pairs per config and for favorites so typing in search
	// allocates zero strings per channel.
	loweredChannels map[string]pagesChannelLowerEntry
	favLowerKey     pagesFavLowerKey
	favLowerItems   []pagesLoweredChannel
	favLowerOK      bool

	// Cached O(1) lookup sets for isFavoriteChannel across primary and alternate routes.
	favLookup pagesFavLookupIndex

	// O(1) remote logo LRU and byte accounting; guarded by a.remoteLogoMu.
	remoteLogoLRU  remoteLogoLRU
	remoteLogoPass remoteLogoPassCache
	batchMoveError string

	// ipv6Checker is the lazily created AAAA detector of this app; tests replace it.
	ipv6Checker   pagesIPv6Checker
	ipv6Mu        sync.Mutex
	ipv6InFlight  map[string]bool
	ipv6ProbedRev uint64

	// logoDecode holds images decoded on background workers until the UI thread turns them
	// into GPU bitmaps. All of it is guarded by logoDecodeMu; epoch invalidates results a
	// 导入本地台标 reload made obsolete.
	logoDecodeMu      sync.Mutex
	logoDecodeEpoch   uint64
	logoDecodePending map[string]bool
	logoDecodeImages  map[string]decodedLogoResult
	logoDecodeMissed  map[string]bool
}

// maxLogoDecodeMissed bounds pagesExtraState.logoDecodeMissed. A miss only saves a repeated decode
// attempt, so dropping the whole set at the cap is free correctness-wise and keeps a huge playlist
// whose names match no logo file from growing the map for the whole session.
const maxLogoDecodeMissed = 4096

// decodedLogoResult carries a worker-decoded (trimmed + downscaled) logo together with its
// precomputed light/dark exposed-ink adapted variants so the UI thread only uploads bitmaps.
type decodedLogoResult struct {
	img          image.Image
	lightAdapted image.Image
	darkAdapted  image.Image
}

type pagesHomeBatchCountKey struct {
	projKey      pagesHomeProjectionKey
	selectionRev uint64
}

type pagesFavBatchCountKey struct {
	projKey      pagesFavProjectionKey
	selectionRev uint64
}

type pagesCategoryCountsKey struct {
	cfgID    string
	cfgRev   int64
	memRev   uint64
	channels int
}

type pagesLoweredChannel struct {
	name  string
	group string
}

type pagesChannelLowerKey struct {
	config   *model.Config
	cfgRev   int64
	memRev   uint64
	channels int
}

type pagesChannelLowerEntry struct {
	key   pagesChannelLowerKey
	items []pagesLoweredChannel
}

type pagesFavLowerKey struct {
	rev   uint64
	count int
	first string
	last  string
}

type pagesFavLookupKey struct {
	rev      uint64
	count    int
	data     *model.Favorite
	firstKey string
	lastKey  string
	firstURL string
	lastURL  string
	firstSub string
	lastSub  string
}

type pagesFavLookupIndex struct {
	valid bool
	key   pagesFavLookupKey
	keys  map[string]struct{}
	urls  map[string]struct{}
}

// pagesGridSelectionCache keeps a grid's multi-selection while both the
// selected IDs and the displayed channel projection stay current.
type pagesGridSelectionCache struct {
	sel          *ui.Selection[string]
	selectionRev uint64
	projRev      uint64
	count        int
	selected     int
}

// pagesMarqueeCard is the painted box of one channel card in window DIPs, as the
// drag-box selection hit-tests against it.
type pagesMarqueeCard struct {
	eid  string
	card ui.Rect
}

// pagesIPv6Checker is the slice of *netx.IPv6Detector the badge uses; tests can substitute
// a deterministic checker without touching the network.
type pagesIPv6Checker interface {
	HasIPv6(ctx context.Context, rawURL string) bool
	CachedHasIPv6Until(rawURL string) (bool, bool, time.Time)
}

// pagesNewIPv6Checker builds the per-app detector; a package variable so a test may
// substitute one that never resolves through the system resolver.
var pagesNewIPv6Checker = func() pagesIPv6Checker { return netx.NewIPv6Detector() }

const (
	// pagesSearchScopeCurrent narrows 聚合搜索 to the applied config; "all" (the zero
	// value, so the historical behavior) searches every config.
	pagesSearchScopeCurrent = "current"
	pagesSearchScopeAll     = "all"

	homeSortDefault = ""
	homeSortName    = "name"
	homeSortLatency = "latency"
	homeSortGroup   = "group"
)

const (
	homeFilterReachable uint8 = 1 << iota
	homeFilterIPv6
	homeFilterCatchup
	homeFilterHD
)

func (e *pagesExtraState) hasHomeSortOrFilter() bool {
	return e != nil && (e.homeSortMode != homeSortDefault || e.homeFilterMask != 0)
}

func (e *pagesExtraState) resetHomeSortAndFilters() {
	if e == nil {
		return
	}
	e.homeSortMode = homeSortDefault
	e.homeFilterMask = 0
}

// pagesProbeKey identifies one memoized channelProbeCacheKey result: the channel entry, the
// config generation it was resolved against, and the frame's network settings fingerprint.
type pagesProbeKey struct {
	cfgID   string
	cfgRev  int64
	memRev  uint64
	netSig  string
	entryID string
}

// pagesChannelProjection is one page's filtered channel list with its stable IDs and an O(1)
// entry-ID index, rebuilt only when the inputs it was filtered by change.
type pagesChannelProjection struct {
	items   []model.Channel
	itemIDs []string
	index   map[string]int
	rev     uint64
}

// indexOf returns the listed position of the entry with id, or -1.
func (p *pagesChannelProjection) indexOf(id string) int {
	if p == nil || id == "" {
		return -1
	}
	if i, ok := p.index[id]; ok {
		return i
	}
	return -1
}

type pagesHomeProjectionKey struct {
	config     *model.Config
	cfgRev     int64
	memRev     uint64
	filter     string
	query      string
	channels   int
	banned     int
	sortMode   string
	filterMask uint8
	probeRev   uint64
	ipv6Rev    uint64
	netSig     string
	canProbe   bool
}

type pagesHomeScrollScope struct {
	configID   string
	filter     string
	query      string
	sortMode   string
	filterMask uint8
}

type pagesFavProjectionKey struct {
	rev         uint64
	query       string
	groupFilter string
	count       int
	first       string
	last        string
}

type pagesSearchGroup struct {
	cfg  *model.Config
	hits []model.Channel
}

type pagesSearchConfig struct {
	cfg      *model.Config
	rev      int64
	memRev   uint64
	channels int
	archived bool
	banned   []string
	items    []model.Channel
	lowered  []pagesLoweredChannel
}

type pagesSearchProjection struct {
	valid     bool
	query     string
	scopeCfg  string
	configs   []pagesSearchConfig
	groups    []pagesSearchGroup
	totalHits int
}

func (snapshot pagesSearchConfig) matches(cfg *model.Config, memRev uint64) bool {
	return snapshot.cfg == cfg && snapshot.rev == cfg.Rev && snapshot.memRev == memRev &&
		snapshot.channels == len(cfg.Channels) && snapshot.archived == cfg.Archive &&
		slices.Equal(snapshot.banned, cfg.BanCategoryList)
}

// pagesBitmapLRU is the recency bookkeeping of one bitmap cache, so eviction drops the tiles
// that have not been drawn for longest instead of clearing the tiles on screen. The recency
// list is a container/list with an index, so touching and evicting are O(1) instead of a
// scan of every cached tile each time a new one arrives (Perf #7).
type pagesBitmapLRU struct {
	order *list.List // front = most recently used; values are cache keys
	index map[string]*list.Element
}

func (l *pagesBitmapLRU) touch(key string) {
	if l.index == nil {
		l.index = make(map[string]*list.Element)
	}
	if el, ok := l.index[key]; ok {
		l.order.MoveToFront(el)
		return
	}
	if l.order == nil {
		l.order = list.New()
	}
	l.index[key] = l.order.PushFront(key)
}

// evict drops the least recently used entries of cache until one more entry fits under limit.
func (l *pagesBitmapLRU) evict(cache map[string]*ui.Bitmap, limit int) {
	l.evictWith(cache, limit, nil)
}

// evictWith drops the least recently used entries of cache until one more entry fits under
// limit, invoking onEvict for each non-nil bitmap removed. Stale tail nodes whose keys were
// already removed from cache are discarded lazily in O(1) amortized time instead of sweeping
// the entire index map on every eviction.
func (l *pagesBitmapLRU) evictWith(cache map[string]*ui.Bitmap, limit int, onEvict func(*ui.Bitmap)) {
	if limit <= 0 || len(cache) < limit {
		return
	}
	if l.order == nil {
		l.order = list.New()
	}
	for len(cache) >= limit {
		el := l.order.Back()
		if el == nil {
			// The cache holds entries this LRU never saw (a reloaded map): drop an
			// arbitrary one so the bound still holds.
			for key, bm := range cache {
				delete(cache, key)
				if onEvict != nil && bm != nil {
					onEvict(bm)
				}
				break
			}
			continue
		}
		key, _ := el.Value.(string)
		l.order.Remove(el)
		delete(l.index, key)
		bm, exists := cache[key]
		if !exists {
			continue
		}
		delete(cache, key)
		if onEvict != nil && bm != nil {
			onEvict(bm)
		}
	}
}

// reset forgets the recency list, used when the cache map is replaced wholesale.
func (l *pagesBitmapLRU) reset() {
	l.order = list.New()
	l.index = make(map[string]*list.Element)
}

func (a *app) setBatchSelected(id string, selected bool) {
	if a.batchSelected[id] == selected {
		return
	}
	if selected {
		if a.batchSelected == nil {
			a.batchSelected = make(map[string]bool)
		}
		a.batchSelected[id] = true
	} else {
		delete(a.batchSelected, id)
	}
	a.batchSelectionRev++
}

func (a *app) clearBatchSelection() {
	if len(a.batchSelected) != 0 {
		clear(a.batchSelected)
		a.batchSelectionRev++
	}
}

// resetGridSelectionCaches clears every grid's reused multi-selection, e.g. after batch mode
// ends or the whole page switches identity.
func (a *app) resetGridSelectionCaches() {
	a.pagesExtra().gridSelections = nil
}

// takeLogoDecoded pops an image and its precomputed theme-adapted variants that a background
// logo worker decoded under cacheKey.
func (e *pagesExtraState) takeLogoDecoded(cacheKey string) (decodedLogoResult, bool) {
	e.logoDecodeMu.Lock()
	defer e.logoDecodeMu.Unlock()
	res, ok := e.logoDecodeImages[cacheKey]
	if !ok || res.img == nil {
		return decodedLogoResult{}, false
	}
	delete(e.logoDecodeImages, cacheKey)
	return res, true
}

// beginLogoDecode reports whether a worker should decode cacheKey now, registering it as
// pending so a repaint does not enqueue the same logo twice. It never starts a decode for a
// key whose image or miss is already known at the current epoch.
func (e *pagesExtraState) beginLogoDecode(cacheKey string, epoch uint64) bool {
	e.logoDecodeMu.Lock()
	defer e.logoDecodeMu.Unlock()
	if epoch != e.logoDecodeEpoch {
		return false
	}
	if res, ok := e.logoDecodeImages[cacheKey]; ok && res.img != nil {
		return false
	}
	if e.logoDecodeMissed[cacheKey] {
		return false
	}
	if e.logoDecodePending[cacheKey] {
		return false
	}
	if e.logoDecodePending == nil {
		e.logoDecodePending = make(map[string]bool)
	}
	e.logoDecodePending[cacheKey] = true
	return true
}

// finishLogoDecode publishes a worker's result unless the cache epoch moved on meanwhile.
// A nil img records a miss at this epoch; the UI thread decides whether a nil may be cached
// permanently (it must not while the logo index has not been published).
func (e *pagesExtraState) finishLogoDecode(cacheKey string, epoch uint64, res decodedLogoResult) {
	e.logoDecodeMu.Lock()
	defer e.logoDecodeMu.Unlock()
	if epoch != e.logoDecodeEpoch {
		return
	}
	delete(e.logoDecodePending, cacheKey)
	if res.img == nil {
		if e.logoDecodeMissed == nil {
			e.logoDecodeMissed = make(map[string]bool)
		}
		// A 250k-channel playlist whose names match no logo file would otherwise grow this map for
		// the whole session. Misses are only a repaint optimization, so dropping the whole set at
		// the cap costs one extra decode attempt per key and keeps the map bounded.
		if len(e.logoDecodeMissed) >= maxLogoDecodeMissed {
			clear(e.logoDecodeMissed)
		}
		e.logoDecodeMissed[cacheKey] = true
		return
	}
	if e.logoDecodeImages == nil {
		e.logoDecodeImages = make(map[string]decodedLogoResult)
	}
	if len(e.logoDecodeImages) >= 256 {
		clear(e.logoDecodeImages)
	}
	e.logoDecodeImages[cacheKey] = res
}

// logoDecodeMissedAt reports whether a worker already proved cacheKey has no usable logo at
// the current epoch.
func (e *pagesExtraState) logoDecodeMissedAt(cacheKey string) bool {
	e.logoDecodeMu.Lock()
	defer e.logoDecodeMu.Unlock()
	return e.logoDecodeMissed[cacheKey]
}

// resetLogoDecodes invalidates every pending decode, so results of the old logo index are
// dropped rather than painted over the reloaded one.
func (e *pagesExtraState) resetLogoDecodes() uint64 {
	e.logoDecodeMu.Lock()
	defer e.logoDecodeMu.Unlock()
	e.logoDecodeEpoch++
	if e.logoDecodePending != nil {
		clear(e.logoDecodePending)
	}
	if e.logoDecodeImages != nil {
		clear(e.logoDecodeImages)
	}
	if e.logoDecodeMissed != nil {
		clear(e.logoDecodeMissed)
	}
	return e.logoDecodeEpoch
}

// beginIPv6Probe claims the one background AAAA lookup per URL, so a card repaint does not
// start a lookup the previous frame already started.
func (e *pagesExtraState) beginIPv6Probe(url string) bool {
	e.ipv6Mu.Lock()
	defer e.ipv6Mu.Unlock()
	if e.ipv6InFlight[url] {
		return false
	}
	if e.ipv6InFlight == nil {
		e.ipv6InFlight = make(map[string]bool)
	}
	if len(e.ipv6InFlight) >= 16 {
		return false
	}
	e.ipv6InFlight[url] = true
	return true
}

// finishIPv6Probe releases the claim taken by beginIPv6Probe.
func (e *pagesExtraState) finishIPv6Probe(url string) {
	e.ipv6Mu.Lock()
	defer e.ipv6Mu.Unlock()
	delete(e.ipv6InFlight, url)
	e.ipv6ProbedRev++
}

func (e *pagesExtraState) currentIPv6ProbedRev() uint64 {
	e.ipv6Mu.Lock()
	defer e.ipv6Mu.Unlock()
	return e.ipv6ProbedRev
}

// searchHydrateBackoff is how long a config whose channel hydration failed is left alone
// before the search page tries its SQLite read again. It bounds a failing config to one
// read per backoff window instead of one per render frame.
const searchHydrateBackoff = 15 * time.Second

type searchHydrateFailure struct {
	target  configChannelLoad
	retryAt time.Time
}

// beginSearchHydrate claims the background hydration of cfgID for this app. It reports false
// when a reader for that config is already in flight or when the previous read failed less
// than searchHydrateBackoff ago, so neither the UI thread nor a second worker can start a
// duplicate or a retry storm. The caller must call finishSearchHydrate when the read settles.
func (e *pagesExtraState) beginSearchHydrate(target configChannelLoad) bool {
	e.searchHydrateMu.Lock()
	defer e.searchHydrateMu.Unlock()
	cfgID := target.id
	if e.searchHydrating[cfgID] {
		return false
	}
	if failure := e.searchHydrateFailures[cfgID]; failure.target == target && time.Now().Before(failure.retryAt) {
		return false
	}
	if e.searchHydrating == nil {
		e.searchHydrating = make(map[string]bool)
	}
	e.searchHydrating[cfgID] = true
	return true
}

// finishSearchHydrate releases the claim taken by beginSearchHydrate and, on failure, arms the
// backoff window that keeps the config from being retried on the next render frame.
func (e *pagesExtraState) finishSearchHydrate(target configChannelLoad, err error) {
	e.searchHydrateMu.Lock()
	defer e.searchHydrateMu.Unlock()
	cfgID := target.id
	delete(e.searchHydrating, cfgID)
	if err != nil {
		if e.searchHydrateFailures == nil {
			e.searchHydrateFailures = make(map[string]searchHydrateFailure)
		}
		e.searchHydrateFailures[cfgID] = searchHydrateFailure{target: target, retryAt: time.Now().Add(searchHydrateBackoff)}
		return
	}
	delete(e.searchHydrateFailures, cfgID)
}

func (a *app) searchHydrationStatus(cfgs []*model.Config) (loading, failed int) {
	e := a.pagesExtra()
	e.searchHydrateMu.Lock()
	defer e.searchHydrateMu.Unlock()
	for _, cfg := range cfgs {
		if !a.searchConfigPending(cfg) {
			continue
		}
		if e.searchHydrating[cfg.ID] {
			loading++
		} else if e.searchHydrateFailures[cfg.ID].target == a.captureConfigChannelLoad(cfg) {
			failed++
		}
	}
	return loading, failed
}

func (a *app) retrySearchHydration(cfgs []*model.Config) {
	e := a.pagesExtra()
	pending := a.pendingSearchConfigs(cfgs)
	e.searchHydrateMu.Lock()
	for _, cfg := range pending {
		delete(e.searchHydrateFailures, cfg.ID)
	}
	e.searchHydrateMu.Unlock()
	a.ensureSearchScopeChannels(pending)
}

// consumeMarqueeClickSuppress reports whether a drag-box selection armed the click
// suppression, clearing it: a drag that selected cards must not also toggle the card it
// started on.
func (e *pagesExtraState) consumeMarqueeClickSuppress() bool {
	armed := e.marqueeClickSuppress
	e.marqueeClickSuppress = false
	return armed
}

var pagesExtraByApp sync.Map // map[*app]*pagesExtraState

// pagesExtra returns this app's page-local state, creating it on first use.
func (a *app) pagesExtra() *pagesExtraState {
	if a == nil {
		return &pagesExtraState{}
	}
	if v, ok := pagesExtraByApp.Load(a); ok {
		return v.(*pagesExtraState)
	}
	actual, _ := pagesExtraByApp.LoadOrStore(a, &pagesExtraState{})
	return actual.(*pagesExtraState)
}

// pagesProbeNetSignature encodes every global network setting channelProbeCacheKey reads into a
// canonical string, so a probe key memoized for one frame never survives a settings change. Every
// flag keeps a fixed position and every variable-length string is length-prefixed, so distinct
// proxy configurations can never share a signature: system-only and custom-only proxy modes stay
// different even when the custom proxy text is the same, and text moved between two fields
// changes the signature too.
func (a *app) pagesProbeNetSignature() string {
	var b strings.Builder
	field := func(name, value string) {
		b.WriteString(name)
		b.WriteByte('=')
		b.WriteString(strconv.Itoa(len(value)))
		b.WriteByte(':')
		b.WriteString(value)
		b.WriteByte(';')
	}
	flag := func(name string, value bool) {
		b.WriteString(name)
		b.WriteByte('=')
		if value {
			b.WriteByte('1')
		} else {
			b.WriteByte('0')
		}
		b.WriteByte(';')
	}
	flag("system-http-proxy", a.settings.useSystemHTTPProxy)
	if a.settings.useSystemHTTPProxy {
		field("system-proxy-scope", remoteLogoSysProxyScope())
	}
	flag("custom-proxy", a.settings.useCustomProxy)
	flag("rtsp-tcp", a.settings.rtspOverTCP)
	field("custom-proxy-type", a.settings.customProxyType)
	field("custom-proxy-addr", a.settings.customProxyAddr)
	field("select-proxy-id", a.settings.selectProxyID)
	field("custom-ua", a.settings.customUserAgent)
	field("custom-headers", a.settings.customHTTPHeaders)
	b.WriteString("user-proxies=")
	b.WriteString(strconv.Itoa(len(a.userProxies)))
	b.WriteByte(';')
	for _, p := range a.userProxies {
		field("id", p.ID)
		field("type", p.Type)
		field("url", p.URLString())
	}
	return b.String()
}

// channelProbeCacheKeyCached memoizes channelProbeCacheKey per visible card and frame: the card
// renderers otherwise rebuild the header map, resolve the proxy and hash it four times for one
// card, which is the scan that kept a large grid from repainting at 60fps.
func (a *app) channelProbeCacheKeyCached(cfg *model.Config, ch model.Channel, entryID string) string {
	if entryID == "" {
		return a.channelProbeCacheKey(cfg, ch)
	}
	extra := a.pagesExtra()
	netSig := extra.probeNetSig
	if netSig == "" {
		netSig = a.pagesProbeNetSignature()
	}
	key := pagesProbeKey{netSig: netSig, entryID: entryID}
	if cfg != nil {
		key.cfgID = cfg.ID
		key.cfgRev = cfg.Rev
		key.memRev = a.configRevs[cfg.ID]
	} else {
		key.memRev = a.favoritesRev
	}
	if cached, ok := extra.probeKeys[key]; ok {
		return cached
	}
	cached := a.channelProbeCacheKey(cfg, ch)
	// The UA session can discard resolved expressions when its cache fills.
	// Expression-backed requests must use the current resolution even when the
	// config and network settings are unchanged.
	if a.uaSession != nil && a.probeUsesUAExpression(cfg, ch) {
		return cached
	}
	if extra.probeKeys == nil {
		extra.probeKeys = make(map[pagesProbeKey]string)
	}
	if len(extra.probeKeys) >= pagesProbeKeyLimit(cfg) {
		clear(extra.probeKeys)
	}
	extra.probeKeys[key] = cached
	return cached
}

func pagesProbeKeyLimit(cfg *model.Config) int {
	if cfg == nil {
		return 4096
	}
	return max(4096, len(cfg.Channels)+256)
}

func (a *app) probeUsesUAExpression(cfg *model.Config, ch model.Channel) bool {
	if netx.HasUAExpressionSyntax(a.settings.customUserAgent) || netx.HasUAExpressionSyntax(a.settings.customHTTPHeaders) ||
		netx.HasUAExpressionSyntax(ch[model.KeyHTTPUserAgent]) || netx.HasUAExpressionSyntax(ch[model.KeyHTTPHeader]) {
		return true
	}
	if cfg != nil {
		for name, value := range cfg.Headers {
			if strings.EqualFold(strings.TrimSpace(name), "User-Agent") && netx.HasUAExpressionSyntax(value) {
				return true
			}
		}
	}
	return false
}

// loweredChannelsForConfig caches lowercased (name, group) pairs per config revision so typing
// in Home or Aggregated search allocates zero strings per channel.
func (a *app) loweredChannelsForConfig(cfg *model.Config) []pagesLoweredChannel {
	if cfg == nil || len(cfg.Channels) == 0 {
		return nil
	}
	extra := a.pagesExtra()
	key := pagesChannelLowerKey{
		config:   cfg,
		cfgRev:   cfg.Rev,
		memRev:   a.configRevs[cfg.ID],
		channels: len(cfg.Channels),
	}
	if extra.loweredChannels != nil {
		if entry, ok := extra.loweredChannels[cfg.ID]; ok && entry.key == key {
			return entry.items
		}
	}
	lowered := make([]pagesLoweredChannel, len(cfg.Channels))
	for i, ch := range cfg.Channels {
		lowered[i] = newPagesLoweredChannel(ch)
	}
	if extra.loweredChannels == nil {
		extra.loweredChannels = make(map[string]pagesChannelLowerEntry)
	}
	if len(extra.loweredChannels) >= 64 {
		clear(extra.loweredChannels)
	}
	extra.loweredChannels[cfg.ID] = pagesChannelLowerEntry{key: key, items: lowered}
	return lowered
}

// loweredFavorites caches lowercased (name, group) pairs for a.favorites across search keystrokes.
func (a *app) loweredFavorites() []pagesLoweredChannel {
	if len(a.favorites) == 0 {
		return nil
	}
	extra := a.pagesExtra()
	key := pagesFavLowerKey{
		rev:   a.favoritesRev,
		count: len(a.favorites),
		first: a.favorites[0].Key,
		last:  a.favorites[len(a.favorites)-1].Key,
	}
	if extra.favLowerOK && extra.favLowerKey == key {
		return extra.favLowerItems
	}
	lowered := make([]pagesLoweredChannel, len(a.favorites))
	for i, fav := range a.favorites {
		lowered[i] = newPagesLoweredChannel(fav.Channel)
	}
	extra.favLowerKey = key
	extra.favLowerItems = lowered
	extra.favLowerOK = true
	return lowered
}

// homeBatchSelectedCount caches the number of selected channels among the currently listed
// Home items by (homeProjKey, batchSelectionRev) so idle/hover/scroll frames in batch
// mode avoid rescanning all N items and allocating selected slices.
func (a *app) homeBatchSelectedCount(items []model.Channel) int {
	if !a.batchSelectMode || len(a.batchSelected) == 0 || len(items) == 0 {
		return 0
	}
	extra := a.pagesExtra()
	key := pagesHomeBatchCountKey{projKey: extra.homeProjKey, selectionRev: a.batchSelectionRev}
	if extra.homeBatchCountOK && extra.homeBatchCountKey == key {
		return extra.homeBatchCount
	}
	count := 0
	for i := range items {
		if a.batchSelected[items[i].EntryID()] {
			count++
		}
	}
	extra.homeBatchCountKey = key
	extra.homeBatchCount = count
	extra.homeBatchCountOK = true
	return count
}

// favBatchSelectedCount caches the number of selected channels among the currently listed
// Favorites items by (favProjKey, batchSelectionRev).
func (a *app) favBatchSelectedCount(items []model.Channel) int {
	if !a.batchSelectMode || len(a.batchSelected) == 0 || len(items) == 0 {
		return 0
	}
	extra := a.pagesExtra()
	key := pagesFavBatchCountKey{projKey: extra.favProjKey, selectionRev: a.batchSelectionRev}
	if extra.favBatchCountOK && extra.favBatchCountKey == key {
		return extra.favBatchCount
	}
	count := 0
	for i := range items {
		if a.batchSelected[itemSelectionID(items[i], true)] {
			count++
		}
	}
	extra.favBatchCountKey = key
	extra.favBatchCount = count
	extra.favBatchCountOK = true
	return count
}

// materializeSelectedChannels collects the selected listed channels on demand when a batch
// action (Export, Delete, Move) is actually triggered.
func (a *app) materializeSelectedChannels(items []model.Channel, isFavList bool) []model.Channel {
	if !a.batchSelectMode || len(a.batchSelected) == 0 || len(items) == 0 {
		return nil
	}
	out := make([]model.Channel, 0, min(len(items), len(a.batchSelected)))
	for _, ch := range items {
		if a.batchSelected[itemSelectionID(ch, isFavList)] {
			out = append(out, ch)
		}
	}
	return out
}

// materializeSelectedIDs collects the selected listed item IDs on demand for batch delete/move.
func (a *app) materializeSelectedIDs(items []model.Channel, isFavList bool) []string {
	if !a.batchSelectMode || len(a.batchSelected) == 0 || len(items) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(items), len(a.batchSelected)))
	for _, ch := range items {
		id := itemSelectionID(ch, isFavList)
		if a.batchSelected[id] {
			out = append(out, id)
		}
	}
	return out
}

// homeChannelsProjection returns the Channels page's filtered and sorted list, rebuilt only when
// the config generation, category filter, search text, sort mode, quick filters, or relevant probe
// caches change.
func (a *app) homeChannelsProjection(cfg *model.Config) *pagesChannelProjection {
	extra := a.pagesExtra()
	query := strings.ToLower(strings.TrimSpace(a.searchQuery))
	sortMode := extra.homeSortMode
	filterMask := extra.homeFilterMask
	probeMask := filterMask & (homeFilterReachable | homeFilterHD | homeFilterIPv6)
	if sortMode == homeSortLatency {
		probeMask |= homeFilterReachable
	}
	canProbe := probeMask != 0 && a.isLiveUI() && !a.previewPaused && !a.isActivePlaybackBlockingBackgroundPreview()
	now := time.Now()
	var probeRev, ipv6Rev uint64
	var netSig string
	if probeMask&(homeFilterReachable|homeFilterHD) != 0 {
		netSig = extra.probeNetSig
		if netSig == "" {
			netSig = a.pagesProbeNetSignature()
			extra.probeNetSig = netSig
		}
		probeRev = a.previewMgr.ProbeRev()
	}
	if filterMask&homeFilterIPv6 != 0 {
		ipv6Rev = extra.currentIPv6ProbedRev()
	}
	key := pagesHomeProjectionKey{
		config:     cfg,
		cfgRev:     cfg.Rev,
		memRev:     a.configRevs[cfg.ID],
		filter:     a.selectedFilter,
		query:      query,
		channels:   len(cfg.Channels),
		banned:     len(cfg.BanCategoryList),
		sortMode:   sortMode,
		filterMask: filterMask,
		probeRev:   probeRev,
		ipv6Rev:    ipv6Rev,
		netSig:     netSig,
		canProbe:   canProbe,
	}
	if extra.homeProjOK && extra.homeProjKey == key && (extra.homeProjUntil.IsZero() || now.Before(extra.homeProjUntil)) {
		return &extra.homeProj
	}
	items := cfg.Channels
	var latencyProbeKeys []string
	if sortMode == homeSortLatency {
		latencyProbeKeys = make([]string, 0, len(items))
	}
	if netSig != "" && len(extra.probeKeys)+len(items) > pagesProbeKeyLimit(cfg) {
		// Leave room for the full playlist while retaining this generation's keys.
		maps.DeleteFunc(extra.probeKeys, func(k pagesProbeKey, _ string) bool {
			return k.cfgID != cfg.ID || k.cfgRev != cfg.Rev || k.memRev != key.memRev || k.netSig != netSig
		})
	}
	cloned := false
	extra.homeProjUntil = time.Time{}
	trackDeadline := func(deadline time.Time) {
		if !deadline.IsZero() && (extra.homeProjUntil.IsZero() || deadline.Before(extra.homeProjUntil)) {
			extra.homeProjUntil = deadline
		}
	}
	// Keep admissions per build below the managers' queue bounds. Probe
	// completions and the retry deadline let later candidates take their turn.
	const probeBudget = 8
	latencyBudget, resolutionBudget := probeBudget, probeBudget
	if key.filter != "" || key.query != "" || key.banned != 0 || filterMask != 0 || probeMask != 0 {
		banned := groupSet(cfg.BanCategoryList)
		var lowered []pagesLoweredChannel
		if query != "" {
			lowered = a.loweredChannelsForConfig(cfg)
		}
		items = make([]model.Channel, 0, len(cfg.Channels))
		cloned = true
		for i, ch := range cfg.Channels {
			group := ch.Group()
			if banned[group] || (key.filter != "" && group != key.filter) {
				continue
			}
			if query != "" && !lowered[i].matches(query) {
				continue
			}
			// Apply static filters first. A missing capability for one probe
			// must never prevent this channel's other probes from being scheduled.
			if filterMask&homeFilterCatchup != 0 {
				cfgCatchup, cfgSource := catchupConfigDefaults(cfg, ch)
				if !player.SupportsCatchup(ch, cfgCatchup, cfgSource) {
					continue
				}
			}
			var probeKey string
			var missing uint8
			if a.previewMgr != nil && probeMask&(homeFilterReachable|homeFilterHD) != 0 {
				probeKey = a.channelProbeCacheKeyCached(cfg, ch, ch.EntryID())
			}
			reachable, hd, ipv6 := false, false, false
			if probeMask&homeFilterReachable != 0 && probeKey != "" {
				if entry, ok := a.previewMgr.GetLatency(probeKey); ok {
					trackDeadline(entry.ExpiresAt())
					reachable = entry.Reachable && entry.DelayMs > 0
				} else {
					missing |= homeFilterReachable
				}
			}
			if probeMask&homeFilterHD != 0 {
				var known bool
				hd, known = a.channelHDKeyed(ch, probeKey)
				if !known && probeKey != "" && !cfg.NoPreview {
					missing |= homeFilterHD
				}
			}
			if probeMask&homeFilterIPv6 != 0 {
				var deadline time.Time
				ipv6, _, deadline = a.channelIPv6(ch, canProbe)
				trackDeadline(deadline)
			}
			if canProbe && missing != 0 {
				thumbBusy, latencyBusy := a.previewMgr.IsPendingOrCooling(probeKey)
				wantLatency := missing&homeFilterReachable != 0 && !latencyBusy && preview.SupportsLatencyProbe(ch.URL())
				wantResolution := missing&homeFilterHD != 0 && !thumbBusy &&
					preview.SupportsThumbnailInput(ch.URL())
				forceResolution := false
				if wantResolution {
					if _, cached := a.previewMgr.GetMemoryThumbnail(probeKey); cached {
						// Disk-warmed thumbnails saved before source dimensions
						// were persisted need one metadata probe to recover HD
						// status while keeping the existing frame on screen.
						// Live captures without dimensions are not re-probed.
						if a.previewMgr.NeedsMetadataProbe(probeKey) {
							forceResolution = true
						} else {
							wantResolution = false
						}
					}
				}
				if wantLatency || wantResolution {
					if _, err := a.resolveProxyURLForChannel(cfg, ch); err == nil {
						// Automatic admissions may be rejected while the queue is full.
						trackDeadline(now.Add(time.Second))
						var request uint8
						var forcePreview bool
						if wantLatency && latencyBudget > 0 {
							request |= homeFilterReachable
							latencyBudget--
						}
						if wantResolution && resolutionBudget > 0 {
							request |= homeFilterHD
							resolutionBudget--
							forcePreview = forceResolution
						}
						if request != 0 {
							a.requestChannelProbeKeyed(cfg, ch, probeKey, false, forcePreview, false, false, request)
						}
					}
				}
			}
			if filterMask&homeFilterReachable != 0 && !reachable ||
				filterMask&homeFilterHD != 0 && !hd ||
				filterMask&homeFilterIPv6 != 0 && !ipv6 {
				continue
			}
			items = append(items, ch)
			if sortMode == homeSortLatency {
				latencyProbeKeys = append(latencyProbeKeys, probeKey)
			}
		}
	}
	if sortMode != homeSortDefault && len(items) > 1 {
		if !cloned {
			items = slices.Clone(items)
		}
		a.sortHomeProjectionItems(items, sortMode, latencyProbeKeys)
	}
	extra.projRev++
	proj := buildChannelProjection(items, extra.projRev, false)
	extra.homeProjKey, extra.homeProj, extra.homeProjOK = key, proj, true
	return &extra.homeProj
}

func (a *app) channelLatencySortKey(probeKey string) (tier int, delayMs int) {
	if a.previewMgr == nil || probeKey == "" {
		return 1, 0
	}
	entry, ok := a.previewMgr.GetLatency(probeKey)
	if !ok {
		return 1, 0
	}
	if entry.Reachable && entry.DelayMs > 0 {
		return 0, entry.DelayMs
	}
	return 2, 0
}

func (a *app) channelHDKeyed(ch model.Channel, probeKey string) (hd, known bool) {
	if ch == nil {
		return false, false
	}
	if a.previewMgr != nil && probeKey != "" {
		if meta, ok := a.previewMgr.GetStreamMeta(probeKey); ok && meta.Height > 0 {
			return meta.Height >= 720, true
		}
		if label, ok := a.previewMgr.GetResolution(probeKey); ok && strings.TrimSpace(label) != "" {
			return isResolutionLabelHD(label), true
		}
	}
	if dpi := strings.TrimSpace(ch["dpi"]); dpi != "" {
		return isResolutionLabelHD(dpi), true
	}
	if hStr := strings.TrimSpace(ch["height"]); hStr != "" {
		if h, err := strconv.Atoi(hStr); err == nil && h > 0 {
			return h >= 720, true
		}
	}
	return false, false
}

func isResolutionLabelHD(label string) bool {
	s := strings.ToUpper(strings.TrimSpace(label))
	if s == "" {
		return false
	}
	switch s {
	case "4K", "8K", "2K", "UHD", "FHD", "QHD", "HD":
		return true
	case "SD", "LD":
		return false
	}
	if _, rhs, ok := strings.Cut(s, "X"); ok {
		if h, err := strconv.Atoi(strings.TrimSpace(rhs)); err == nil && h > 0 {
			return h >= 720
		}
	}
	if _, rhs, ok := strings.Cut(s, "×"); ok {
		if h, err := strconv.Atoi(strings.TrimSpace(rhs)); err == nil && h > 0 {
			return h >= 720
		}
	}
	// Match "<height>P", "<height>I", "<height>P60", etc.
	digits := 0
	for digits < len(s) && s[digits] >= '0' && s[digits] <= '9' {
		digits++
	}
	if digits > 0 && digits < len(s) && (s[digits] == 'P' || s[digits] == 'I') {
		if h, err := strconv.Atoi(s[:digits]); err == nil && h > 0 {
			return h >= 720
		}
	}
	return false
}

func (a *app) sortHomeProjectionItems(items []model.Channel, sortMode string, latencyProbeKeys []string) {
	switch sortMode {
	case homeSortName:
		type nameSortEntry struct {
			ch   model.Channel
			name string
		}
		entries := make([]nameSortEntry, len(items))
		for i, ch := range items {
			entries[i] = nameSortEntry{ch: ch, name: strings.ToLower(ch.Name())}
		}
		slices.SortStableFunc(entries, func(x, y nameSortEntry) int {
			return cmp.Compare(x.name, y.name)
		})
		for i, e := range entries {
			items[i] = e.ch
		}
	case homeSortGroup:
		type groupSortEntry struct {
			ch    model.Channel
			group string
			name  string
		}
		entries := make([]groupSortEntry, len(items))
		for i, ch := range items {
			entries[i] = groupSortEntry{
				ch:    ch,
				group: strings.ToLower(ch.Group()),
				name:  strings.ToLower(ch.Name()),
			}
		}
		slices.SortStableFunc(entries, func(x, y groupSortEntry) int {
			if c := cmp.Compare(x.group, y.group); c != 0 {
				return c
			}
			return cmp.Compare(x.name, y.name)
		})
		for i, e := range entries {
			items[i] = e.ch
		}
	case homeSortLatency:
		type latencySortEntry struct {
			ch      model.Channel
			tier    int
			delayMs int
		}
		entries := make([]latencySortEntry, len(items))
		for i, ch := range items {
			tier, ms := a.channelLatencySortKey(latencyProbeKeys[i])
			entries[i] = latencySortEntry{ch: ch, tier: tier, delayMs: ms}
		}
		slices.SortStableFunc(entries, func(x, y latencySortEntry) int {
			if c := cmp.Compare(x.tier, y.tier); c != 0 {
				return c
			}
			if x.tier == 0 {
				return cmp.Compare(x.delayMs, y.delayMs)
			}
			return 0
		})
		for i, e := range entries {
			items[i] = e.ch
		}
	}
}

// favoritesChannelsProjection returns the Favorites page's filtered list, rebuilt only when the
// favorites generation, group filter, or search text changes.
func (a *app) favoritesChannelsProjection() *pagesChannelProjection {
	extra := a.pagesExtra()
	groupFilter := a.favGroupFilter
	if groupFilter != "" {
		foundGroup := false
		for _, fav := range a.favorites {
			if favoriteGroupBucket(fav.Channel) == groupFilter {
				foundGroup = true
				break
			}
		}
		if !foundGroup {
			a.favGroupFilter = ""
			groupFilter = ""
		}
	}
	query := strings.TrimSpace(a.favSearchQuery)
	key := pagesFavProjectionKey{rev: a.favoritesRev, query: query, groupFilter: groupFilter, count: len(a.favorites)}
	if key.count > 0 {
		key.first = a.favorites[0].Key
		key.last = a.favorites[key.count-1].Key
	}
	if extra.favProjOK && extra.favProjKey == key {
		return &extra.favProj
	}
	query = strings.ToLower(query)
	var lowered []pagesLoweredChannel
	if query != "" {
		lowered = a.loweredFavorites()
	}
	items := make([]model.Channel, 0, len(a.favorites))
	for i, fav := range a.favorites {
		ch := fav.Channel
		if groupFilter != "" && favoriteGroupBucket(ch) != groupFilter {
			continue
		}
		if query != "" && !lowered[i].matches(query) {
			continue
		}
		items = append(items, ch)
	}
	extra.projRev++
	proj := buildChannelProjection(items, extra.projRev, true)
	extra.favProjKey, extra.favProj, extra.favProjOK = key, proj, true
	return &extra.favProj
}

func buildChannelProjection(items []model.Channel, rev uint64, favorites bool) pagesChannelProjection {
	proj := pagesChannelProjection{
		items:   items,
		itemIDs: make([]string, len(items)),
		index:   make(map[string]int, len(items)),
		rev:     rev,
	}
	for i, ch := range items {
		id := itemSelectionID(ch, favorites)
		proj.itemIDs[i] = id
		if _, exists := proj.index[id]; !exists {
			proj.index[id] = i
		}
	}
	return proj
}

func groupSet(groups []string) map[string]bool {
	if len(groups) == 0 {
		return nil
	}
	set := make(map[string]bool, len(groups))
	for _, group := range groups {
		set[group] = true
	}
	return set
}

func normalizedChannelQuery(query string) string {
	return strings.ToLower(strings.TrimSpace(query))
}

func newPagesLoweredChannel(ch model.Channel) pagesLoweredChannel {
	return pagesLoweredChannel{name: strings.ToLower(ch.Name()), group: strings.ToLower(ch.Group())}
}

func (ch pagesLoweredChannel) matches(query string) bool {
	return strings.Contains(ch.name, query) || strings.Contains(ch.group, query)
}

// globalSearchProjection returns the Aggregated Search page's per-config hits, rebuilt only when
// a config changes, the query changes, or the 当前配置 / 所有配置 scope changes.
func (a *app) globalSearchProjection(q string) *pagesSearchProjection {
	return a.searchProjection(q, false)
}

func (a *app) searchScopeConfigs() (string, []*model.Config) {
	if a.pagesExtra().searchScope == pagesSearchScopeCurrent && a.activeConfigID != "" {
		if cfg := a.findConfigByID(a.activeConfigID); cfg != nil {
			return cfg.ID, []*model.Config{cfg}
		}
	}
	return "", a.configs
}

func (a *app) searchProjection(q string, async bool) *pagesSearchProjection {
	extra := a.pagesExtra()
	scopeCfg, cfgs := a.searchScopeConfigs()
	// A lazily listed inactive config has no channels in memory, and a config the user just
	// switched to may not be hydrated yet either. Prepare every config this search scope will
	// scan before building (or reusing) the projection, or their channels silently contribute
	// zero hits. A store-backed app hydrates off the UI thread; a headless one loads inline.
	a.ensureSearchScopeChannels(cfgs)
	catalog := extra.searchCatalog
	sameCatalog := len(catalog) == len(cfgs)
	if sameCatalog {
		for i, cfg := range cfgs {
			if !catalog[i].matches(cfg, a.configRevs[cfg.ID]) {
				sameCatalog = false
				break
			}
		}
	}
	if (extra.searchProj.valid || async && extra.searchCancel != nil) && sameCatalog && extra.searchProj.query == q && extra.searchProj.scopeCfg == scopeCfg {
		return &extra.searchProj
	}
	if !sameCatalog {
		next := make([]pagesSearchConfig, len(cfgs))
		for i, cfg := range cfgs {
			memRev := a.configRevs[cfg.ID]
			if i < len(catalog) && catalog[i].matches(cfg, memRev) {
				next[i] = catalog[i]
				continue
			}
			snapshot := pagesSearchConfig{
				cfg: cfg, rev: cfg.Rev, memRev: memRev, channels: len(cfg.Channels),
				archived: cfg.Archive, banned: slices.Clone(cfg.BanCategoryList),
			}
			if !cfg.Archive {
				// Published channel data is copy-on-write (see shallowCloneConfig).
				snapshot.items = slices.Clip(cfg.Channels)

			}
			next[i] = snapshot
		}
		catalog = next
	}

	extra.searchCatalog = catalog
	if extra.searchCancel != nil {
		extra.searchCancel()
		extra.searchCancel = nil
	}
	if !async {
		extra.searchProj = matchSearchCatalog(context.Background(), catalog, q, scopeCfg)
		extra.searchCatalog = extra.searchProj.configs
		return &extra.searchProj
	}
	ctx, cancel := context.WithCancel(a.baseContext())
	extra.searchCancel = cancel
	extra.searchProj = pagesSearchProjection{query: q, scopeCfg: scopeCfg}
	go func() {
		result := matchSearchCatalog(ctx, catalog, q, scopeCfg)
		if ctx.Err() != nil {
			return
		}
		a.dispatchConfigLoad(func() {
			if ctx.Err() != nil {
				return
			}
			defer cancel()
			extra.searchCancel = nil
			// A config may have changed before a render has requested a new job.
			current := a.configs
			if scopeCfg != "" {
				current = nil
				if cfg := a.findConfigByID(scopeCfg); cfg != nil {
					current = []*model.Config{cfg}
				}
			}
			if len(current) != len(catalog) {
				return
			}
			for i, cfg := range current {
				if !catalog[i].matches(cfg, a.configRevs[cfg.ID]) {
					return
				}
			}
			extra.searchCatalog = result.configs
			extra.searchProj = result
		})
	}()
	return &extra.searchProj
}

func matchSearchCatalog(ctx context.Context, catalog []pagesSearchConfig, q, scopeCfg string) pagesSearchProjection {
	var indexes []int
	sp := pagesSearchProjection{valid: true, query: q, scopeCfg: scopeCfg, configs: slices.Clone(catalog)}
	for group := range sp.configs {
		snapshot := &sp.configs[group]
		if len(snapshot.items) > 0 && snapshot.lowered == nil {
			banned := groupSet(snapshot.banned)
			items := make([]model.Channel, 0, len(snapshot.items))
			lowered := make([]pagesLoweredChannel, 0, len(snapshot.items))
			for i, ch := range snapshot.items {
				if i%512 == 0 && ctx.Err() != nil {
					return pagesSearchProjection{}
				}
				if len(banned) > 0 && banned[ch.Group()] {
					continue
				}
				items = append(items, ch)
				lowered = append(lowered, newPagesLoweredChannel(ch))
			}
			snapshot.items, snapshot.lowered = items, lowered
		}
		indexes = indexes[:0]
		for i, item := range snapshot.lowered {
			if i%512 == 0 && ctx.Err() != nil {
				return pagesSearchProjection{}
			}
			if item.matches(q) {
				indexes = append(indexes, i)
			}
		}

		if len(indexes) == 0 {
			continue
		}
		// A broad query can share the catalog snapshot. Partial matches own their
		// slice so a subsequent keystroke cannot change an open menu's playlist.
		hits := snapshot.items
		if len(indexes) < len(hits) {
			hits = make([]model.Channel, len(indexes))
			for i, index := range indexes {
				hits[i] = snapshot.items[index]
			}
		}
		sp.groups = append(sp.groups, pagesSearchGroup{cfg: snapshot.cfg, hits: hits})
		sp.totalHits += len(hits)
	}
	return sp
}

// ensureSearchScopeChannels hydrates every config the active 聚合搜索 scope scans: the
// applied config for 当前配置, or every non-archived config for 所有配置. Each config is read
// from SQLite at most once per app session, so entering all-config search pays one lazy load
// per unhydrated config instead of showing incomplete results forever.
//
// A live app never reads SQLite here: hydration runs on a background goroutine and the loaded
// channels are installed on the UI thread when they arrive, because a cold start with several
// large playlists would otherwise freeze the window inside the render pass. A headless app
// (unit tests) keeps the synchronous read. Either way a config whose read failed is left alone
// for searchHydrateBackoff, so a broken config cannot turn every 60fps frame into a retry.
func (a *app) ensureSearchScopeChannels(cfgs []*model.Config) {
	if a.store == nil || a.isShuttingDown() || a.baseContext().Err() != nil {
		return
	}
	scope := a.pendingSearchConfigs(cfgs)
	if len(scope) == 0 {
		return
	}
	if !a.hasDispatcher() {
		// Headless: read inline so a test's very next assertion sees the hydrated channels.
		// The backoff still applies, so a failing config is tried once per window, not once
		// per frame.
		extra := a.pagesExtra()
		for _, cfg := range scope {
			target := a.captureConfigChannelLoad(cfg)
			if !extra.beginSearchHydrate(target) {
				continue
			}
			extra.finishSearchHydrate(target, a.ensureConfigChannelsLoadedErr(cfg.ID))
		}
		return
	}
	a.startSearchHydration(scope)
}

// pendingSearchConfigs lists the non-archived configs the 聚合搜索 scope scans whose channels are
// still lazy: the ones the store has not handed over to memory yet.
func (a *app) pendingSearchConfigs(cfgs []*model.Config) []*model.Config {
	var pending []*model.Config
	for _, cfg := range cfgs {
		if a.searchConfigPending(cfg) {
			pending = append(pending, cfg)
		}
	}
	return pending
}

func (a *app) searchConfigPending(cfg *model.Config) bool {
	// Legacy rows can have channel JSON despite a zero summary channel count.
	return cfg != nil && !cfg.Archive && !a.channelsLoaded[cfg.ID] && len(cfg.Channels) == 0
}

// startSearchHydration loads pending configs from SQLite on one background goroutine and
// installs each result back on the UI thread. The IDs and revisions are captured here, on the
// UI thread, so the worker never reads live app state: a config edited, replaced or deleted
// while its read was in flight is dropped instead of being overwritten with stale channels.
func (a *app) startSearchHydration(pending []*model.Config) {
	extra := a.pagesExtra()
	jobs := make([]configChannelLoad, 0, len(pending))
	for _, cfg := range pending {
		target := a.captureConfigChannelLoad(cfg)
		if extra.beginSearchHydrate(target) {
			jobs = append(jobs, target)
		}
	}
	if len(jobs) == 0 {
		return
	}
	storeEpoch := a.storeEpoch.Load()
	if !a.beginStoreWrite() {
		for _, job := range jobs {
			extra.finishSearchHydrate(job, nil)
		}
		return
	}
	ctx := a.baseContext()
	st := a.store
	go func() {
		defer a.endStoreWrite()
		for _, job := range jobs {
			if a.isShuttingDown() || ctx.Err() != nil {
				extra.finishSearchHydrate(job, nil)
				continue
			}
			fresh, err := a.readConfigForEpoch(st, storeEpoch, job.id)
			if a.isShuttingDown() || ctx.Err() != nil || a.storeEpoch.Load() != storeEpoch {
				extra.finishSearchHydrate(job, nil)
				continue
			}
			if err == nil && (fresh.ID != job.id || fresh.Archive || fresh.Rev < job.rev) {
				err = fmt.Errorf("unexpected SQLite snapshot for config %q", job.id)
			}
			if err == nil {
				fresh.NormalizeDefaults()
			}
			if !a.dispatchConfigLoad(func() {
				if a.isShuttingDown() || ctx.Err() != nil || a.store != st || a.storeEpoch.Load() != storeEpoch ||
					!a.configChannelLoadCurrent(job) || !a.searchConfigPending(job.config) {
					extra.finishSearchHydrate(job, nil)
					return
				}
				extra.finishSearchHydrate(job, err)
				if err == nil {
					a.installConfigChannels(job.id, job.rev, fresh)
				}
			}) {
				extra.finishSearchHydrate(job, nil)
			}
		}
	}()
}

// dispatchConfigLoad queues a completion only while a UI dispatcher is available.
// The general dispatcher can run inline after the UI hooks are detached.
func (a *app) dispatchConfigLoad(fn func()) bool {
	if a.isShuttingDown() {
		return false
	}
	a.dispatchMu.RLock()
	scoped, plain := a.dispatchScopedFn, a.dispatchFn
	a.dispatchMu.RUnlock()
	if scoped != nil {
		scoped(winScopeMain, fn)
		return true
	}
	if plain != nil {
		plain(fn)
		return true
	}
	return false
}

// installConfigChannels adopts one background-read config on the UI thread. It refuses a
// result whose config was deleted, archived or edited (its persisted generation moved on) while
// the read was in flight, so a stale snapshot never replaces newer channels.
func (a *app) installConfigChannels(id string, rev int64, fresh *model.Config) {
	if fresh == nil || fresh.ID != id || fresh.Archive || a.isShuttingDown() {
		return
	}
	cfg := a.findConfigByID(id)
	if cfg == nil || cfg.Archive || cfg.Rev != rev || fresh.Rev < rev || a.channelsLoaded[id] {
		return
	}
	if fresh.Rev == rev {
		cfg.Channels = fresh.Channels
		cfg.ChannelCount = fresh.ChannelCount
		cfg.CategoryList = fresh.CategoryList
	} else {
		fresh.Selected = cfg.Selected
		*cfg = *fresh
		a.bumpConfigRev(id)
	}
	a.markConfigChannelsLoaded(id)
	extra := a.pagesExtra()
	extra.searchProj = pagesSearchProjection{}
	a.invalidateWindowScope(winScopeMain)
}

// setListedChannelSelection chooses (on) or clears every listed channel of the batch selection,
// leaving selections the page filters out untouched.
func (a *app) setListedChannelSelection(items []model.Channel, isFavList, on bool) {
	for _, ch := range items {
		a.setBatchSelected(itemSelectionID(ch, isFavList), on)
	}
}

// invertListedChannelSelection flips the batch selection of every listed channel and keeps the
// selections the page filters out as they are.
func (a *app) invertListedChannelSelection(items []model.Channel, isFavList bool) {
	for _, ch := range items {
		id := itemSelectionID(ch, isFavList)
		a.setBatchSelected(id, !a.batchSelected[id])
	}
}

// bindChannelBatchShortcuts binds the batch keys of the Channels and Favorites pages: Esc leaves
// batch mode, and Cmd+A selects every listed channel while batch mode is on. Cmd+A stays with a
// text field that has the focus, so it still selects the text being typed. The grid binds Cmd+A
// too when it holds the keyboard; both paths select the same listed set.
func (a *app) bindChannelBatchShortcuts(c *ui.Context, items []model.Channel, isFavList bool) {
	pop := homeGroupPopover(c)
	favPop := favGroupPopover(c)
	if a.batchSelectMode && !c.FocusTakesText() {
		c.OnWindowShortcut(ui.Cmd, ui.KeyA, func() {
			if !a.batchSelectMode || a.pageModalOpen() || pop.open || favPop.open {
				return
			}
			a.setListedChannelSelection(items, isFavList, true)
		})
	}
	if !a.batchSelectMode {
		return
	}
	c.OnWindowShortcut(0, ui.KeyEscape, func() {
		if c.ShortcutRepeated() {
			return
		}
		if !a.batchSelectMode || a.pageModalOpen() || pop.open || favPop.open {
			return
		}
		a.batchSelectMode = false
		a.clearBatchSelection()
	})
}

// App icons backed by Lobe MyGo's Lucide icon set (plus a filled heart).
var (
	iconGlobe        = lucide.Globe()
	iconHeart        = svgFillIcon(`<path d="M8 13.8s-5.4-3.3-6.4-6.4C1 5.2 2.4 3 4.8 3c1.3 0 2.4.7 3.2 1.7C8.8 3.7 9.9 3 11.2 3c2.4 0 3.8 2.2 3.2 4.4-1 3.1-6.4 6.4-6.4 6.4z"/>`)
	iconHeartOutline = lucide.Heart()
	iconFolderGear   = lucide.FolderCog()
	iconSettings     = lucide.Settings()
	iconSearch       = lucide.Search()
	iconQuickPlay    = lucide.Tv()
	iconRefresh      = lucide.RefreshCw()
	iconFolder       = lucide.Folder()
	iconInfo         = lucide.Info()
	iconEPG          = lucide.Calendar()
	iconDisk         = lucide.HardDrive()
	iconSliders      = lucide.Sliders()
	iconSubtitle     = lucide.Subtitles()
	iconFlask        = lucide.FlaskConical()
	iconListIcon     = lucide.List()
)

func (a *app) renderTabBody(c *ui.Context) {
	a.clearOrphanedBatchModals(a.pagesExtra())
	switch a.activeTab {
	case "favorites":
		a.renderFavoritesPage(c)
	case "configs":
		a.renderConfigsPage(c)
	case "search":
		a.renderSearchPage(c)
	default:
		a.renderChannelsPage(c)
	}
}

func (a *app) renderEmptyCentered(c *ui.Context, body func()) {
	ui.Column(c.Key("empty-centered")).Grow(1).FillWidth().Center().Padding(24).Children(func() {
		ui.Column(c).Center().Gap(10).Margin(0, 0, 28, 0).Children(body)
	})
}

func itemSelectionID(ch model.Channel, isFavList bool) string {
	if isFavList && ch[model.KeyEntryID] == "" {
		return ch.Key()
	}
	return ch.EntryID()
}

func findEntryIndex(items []model.Channel, entryID string, isFavList bool) int {
	if entryID == "" {
		return -1
	}
	for i, ch := range items {
		if itemSelectionID(ch, isFavList) == entryID {
			return i
		}
	}
	return -1
}

// isActivePlaybackBlockingBackgroundPreview reports whether an active player
// session is currently loading or playing, in which case card renders should
// avoid enqueueing new background FFmpeg thumbnail or HTTP latency captures
// that compete for router/LAN bandwidth.
func (a *app) isActivePlaybackBlockingBackgroundPreview() bool {
	return a.player.sessionActive && (a.player.loading || a.player.playing)
}

// renderChannelThumbnailKeyed is renderChannelThumbnail with the card's probe cache key already
// resolved, so one card's preview, resolution and latency all reuse one SHA-256 computation.
// It returns shownLogo=true when the thumbnail rendered the channel's logo instead of a live
// preview frame, so callers can avoid duplicating the same logo in the card footer.
func (a *app) renderChannelThumbnailKeyed(c *ui.Context, cfg *model.Config, ch model.Channel, probeKey string) (shownLogo bool) {
	tk := lobeTokens(c)
	if a.isLiveUI() && !a.previewPaused {
		// Explicit refreshes can recapture a visible card during playback.
		manualRefresh := a.hasManualPreviewKey(cfg, probeKey)
		canRefresh := manualRefresh && a.settings.showPreview && (cfg == nil || !cfg.NoPreview)
		if a.isActivePlaybackBlockingBackgroundPreview() && !canRefresh {
			// Preserve already-cached on-disk thumbnails via local disk warmup
			// without spawning FFmpeg or network probes during active playback.
			if a.settings.showPreview && a.previewMgr != nil && (cfg == nil || !cfg.NoPreview) && probeKey != "" {
				if _, inMem := a.previewMgr.GetMemoryThumbnail(probeKey); !inMem {
					bmGen := a.thumbBitmapGen
					a.previewMgr.RequestDiskWarmup(probeKey, func() {
						a.dispatchTo(winScopeMain, func() {
							if a.thumbBitmapGen != bmGen {
								return
							}
						})
					})
				}
			}
		} else {
			a.requestChannelPreviewAndLatencyKeyed(cfg, ch, probeKey, false, false)
		}
	}
	// 1. FFmpeg live preview thumbnail if enabled & cached. Only the in-memory cache is
	// consulted here: the request above warms a disk-cached frame on a background worker, so
	// a render pass never reads or decodes the filesystem (Perf #7).
	if a.settings.showPreview && a.previewMgr != nil && (cfg == nil || !cfg.NoPreview) {
		if img, ok := a.previewMgr.GetMemoryThumbnail(probeKey); ok && img != nil {
			if bm := a.getThumbBitmap(probeKey, img); bm != nil {
				ui.Image(c, bm).Fill().Fit(ui.Cover)
				return false
			}
		}
	}
	// 2. Remote tvg-logo, explicitly imported local custom logo, or built-in channel logo library.
	if bm := a.resolveChannelLogoBitmap(c, cfg, ch, ch.Name(), !tk.Dark); bm != nil {
		bm = logoBitmapForSurface(bm, !tk.Dark)
		ui.Box(c).Fill().Center().Padding(10).Background(tk.FillQuaternary).Children(func() {
			ui.Image(c, bm).Fill().Fit(ui.Contain).Role(ui.RoleImage)
		})
		return true
	}
	// 3. Clean subtle media icon fallback.
	ui.Box(c).Fill().Center().Background(tk.FillTertiary).Children(func() {
		ui.Icon(c, lucide.Tv()).FontSize(20).TextColor(tk.TextQuaternary)
	})
	return false
}

// channelResolutionBadgeKeyed returns the channel's resolution badge label with
// the card's probe cache key already resolved.
func (a *app) channelResolutionBadgeKeyed(cfg *model.Config, ch model.Channel, probeKey string) string {
	if !a.settings.showResolution || ch == nil {
		return ""
	}
	if a.previewMgr != nil {
		if label, ok := a.previewMgr.GetResolution(probeKey); ok {
			if label = strings.TrimSpace(label); label != "" {
				return label
			}
		}
	}
	if dpi := strings.TrimSpace(ch["dpi"]); dpi != "" {
		return dpi
	}
	if hStr := strings.TrimSpace(ch["height"]); hStr != "" {
		if h, err := strconv.Atoi(hStr); err == nil && h > 0 {
			w := 0
			if wStr := strings.TrimSpace(ch["width"]); wStr != "" {
				if parsedW, wErr := strconv.Atoi(wStr); wErr == nil {
					w = parsedW
				} else {
					w = -1
				}
			}
			if label := preview.FormatResolutionLabel(w, h); label != "" {
				return label
			}
		}
	}
	return ""
}

// ipv6Detector returns this app's AAAA detector, created on first use (APTV Ch. 6.7).
func (a *app) ipv6Detector() pagesIPv6Checker {
	extra := a.pagesExtra()
	if extra.ipv6Checker == nil {
		extra.ipv6Checker = pagesNewIPv6Checker()
	}
	return extra.ipv6Checker
}

// channelShowsIPv6Badge reports whether a card shows the IPv6 micro-badge. A literal IPv6
// host answers without any I/O; a domain-hosted channel answers from the detector's cache and,
// on a miss, schedules one deduplicated AAAA lookup whose completion repaints the main window,
// so a render pass never waits on DNS.
func (a *app) channelShowsIPv6Badge(ch model.Channel) bool {
	if a == nil || !a.settings.showIPv6Icon {
		return false
	}
	has, _, _ := a.channelIPv6(ch, true)
	return has
}

// fastHTTPChannelURL extracts the hostname from a canonical lowercase http:// or https://
// URL whose url.Parse(s).String() equals s verbatim, avoiding url.Parse + u.String()
// allocations on the hot render path. Any other URL falls back to url.Parse.
func fastHTTPChannelURL(s string) (host string, ok bool) {
	var rest string
	switch {
	case strings.HasPrefix(s, "http://"):
		rest = s[7:]
	case strings.HasPrefix(s, "https://"):
		rest = s[8:]
	default:
		return "", false
	}
	authEnd := len(rest)
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == '/' || c == '?' || c == '#' {
			authEnd = i
			break
		}
	}
	// Ensure tail contains only printable ASCII characters that url.URL.String()
	// emits verbatim without percent-encoding or rejection.
	for i := authEnd; i < len(rest); i++ {
		c := rest[i]
		if c <= ' ' || c >= 0x7f || c == '%' || c == '"' || c == '<' || c == '>' || c == '\\' || c == '^' || c == '`' || c == '{' || c == '|' || c == '}' {
			return "", false
		}
	}
	auth := rest[:authEnd]
	if auth == "" {
		return "", false
	}
	colon := -1
	for i := 0; i < len(auth); i++ {
		c := auth[i]
		if c <= ' ' || c >= 0x7f || c == '@' || c == '[' || c == ']' || c == '%' || c == '\\' || c == '"' || c == '<' || c == '>' || c == '^' || c == '`' || c == '{' || c == '|' || c == '}' {
			return "", false
		}
		if c == ':' {
			if colon >= 0 {
				return "", false
			}
			colon = i
		}
	}
	host = auth
	if colon >= 0 {
		host = auth[:colon]
		for i := colon + 1; i < len(auth); i++ {
			if auth[i] < '0' || auth[i] > '9' {
				return "", false
			}
		}
	}
	if host == "" {
		return "", false
	}
	return host, true
}

func (a *app) channelIPv6(ch model.Channel, probe bool) (has, known bool, deadline time.Time) {
	if ch.IsIPv6() {
		return true, true, time.Time{}
	}
	trimmed := strings.TrimSpace(ch.URL())
	rawHost, fastOK := fastHTTPChannelURL(trimmed)
	rawURL := trimmed
	if !fastOK {
		u, err := url.Parse(trimmed)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return false, true, time.Time{}
		}
		rawHost = u.Hostname()
		rawURL = u.String()
	}
	det := a.ipv6Detector()
	if has, known, deadline = det.CachedHasIPv6Until(rawURL); known || !probe || !a.hasDispatcher() {
		return
	}
	host := strings.ToLower(strings.TrimSuffix(rawHost, "."))
	extra := a.pagesExtra()
	if extra.beginIPv6Probe(host) {
		go func() {
			det.HasIPv6(a.baseContext(), rawURL)
			extra.finishIPv6Probe(host)
			a.dispatchTo(winScopeMain, func() {})
		}()
	}
	return
}

func (a *app) renderResolutionBadgeKeyed(c *ui.Context, cfg *model.Config, ch model.Channel, probeKey string, solid bool) {
	label := a.channelResolutionBadgeKeyed(cfg, ch, probeKey)
	if label == "" {
		return
	}
	variant := display.TagFilled
	if solid {
		variant = display.TagSolid
	}
	lobeTag(c, label, display.TagInfo, variant).Shrink(0)
}

// channelLatencyTagPropsKeyed returns the channel's latency tag properties with
// the card's probe cache key already resolved.
func (a *app) channelLatencyTagPropsKeyed(cfg *model.Config, ch model.Channel, probeKey string) (string, display.TagColor, bool) {
	if !a.settings.showDelay || (cfg != nil && cfg.HideDelay) || a.previewMgr == nil {
		return "", "", false
	}
	entry, ok := a.previewMgr.GetLatency(probeKey)
	if !ok || !entry.Reachable || entry.DelayMs <= 0 {
		return "", "", false
	}
	color := display.TagSuccess
	if entry.DelayMs > 800 {
		color = display.TagError
	} else if entry.DelayMs > 300 {
		color = display.TagWarning
	}
	return i18n.IsolateDisplayLTR(i18n.ResolveLanguage(a.settings.language), formatChannelLatency(entry.DelayMs)), color, true
}

var commonChannelLatencyLabels = func() [1001]string {
	var labels [1001]string
	for i := range labels {
		labels[i] = strconv.Itoa(i) + " ms"
	}
	return labels
}()

func formatChannelLatency(delayMs int) string {
	if delayMs >= 0 && delayMs < len(commonChannelLatencyLabels) {
		return commonChannelLatencyLabels[delayMs]
	}
	return strconv.Itoa(delayMs) + " ms"
}

func (a *app) renderLatencyBadgeKeyed(c *ui.Context, cfg *model.Config, ch model.Channel, probeKey string, absolute bool) {
	label, color, ok := a.channelLatencyTagPropsKeyed(cfg, ch, probeKey)
	if !ok {
		return
	}
	variant := display.TagFilled
	if absolute {
		variant = display.TagSolid
	}
	tag := display.Tag(c, label, display.TagProps{
		Color:   color,
		Variant: variant,
		Size:    theme.Small,
	}).Shrink(0)
	if absolute {
		tag.Absolute().Top(6).Right(6)
	}
}

func (a *app) renderCardTopRightBadgesKeyed(c *ui.Context, cfg *model.Config, ch model.Channel, probeKey string) {
	res := a.channelResolutionBadgeKeyed(cfg, ch, probeKey)
	latLabel, latColor, hasLat := a.channelLatencyTagPropsKeyed(cfg, ch, probeKey)
	if res == "" && !hasLat {
		return
	}
	ui.Row(c).Absolute().Top(6).Right(6).AlignItems(ui.Center).Gap(4).Children(func() {
		if res != "" {
			lobeTag(c, res, display.TagInfo, display.TagSolid)
		}
		if hasLat {
			display.Tag(c, latLabel, display.TagProps{
				Color:   latColor,
				Variant: display.TagSolid,
				Size:    theme.Small,
			})
		}
	})
}

// renderDestructiveConfirm renders a guarded confirmation of a destructive batch action.
// ui.AlertDialog's focus falls back to its first button after a click on the alert's title or
// body, so a following Enter can confirm a deletion the user never chose. Here the cancel button
// is built first, takes the focus and is the dialog's Enter default, while the confirm button
// ignores the keyboard: only an explicit click on it runs onConfirm. Escape and a click outside
// the panel cancel, and the caller clears its pending IDs once *open is false.
func (a *app) renderDestructiveConfirm(c *ui.Context, key string, open *bool, title, message, confirmLabel string, onConfirm func()) {
	tk := lobeTokens(c)
	lobeModalKeyed(c, key, open, func() {
		ui.Column(c).Width(420).Gap(12).Children(func() {
			ui.Text(c, title).FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
			ui.Text(c, message).FontSize(13).TextColor(tk.TextSecondary).Width(0).MinWidthPercent(100)
			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
				cancel := action.Button(c.Key(key+"-cancel"), a.locText("取消"), action.ButtonProps{
					Variant: action.Filled,
				}).AutoFocus()
				if cancel.Clicked() {
					*open = false
				}
				confirm := action.Button(c.Key(key+"-confirm"), confirmLabel, action.ButtonProps{
					Variant: action.Default,
				}).TextColor(tk.Error)
				confirm.HandleInput(func(ev ui.InputEvent) bool {
					if ev.Kind != ui.InputKeyDown || ev.Mods != 0 {
						return false
					}
					switch ev.Key {
					case ui.KeyEnter:
						// The keyboard default of a destructive dialog is always Cancel, wherever
						// Tab left the focus.
						*open = false
						return true
					case ui.KeySpace:
						// Space activates a focused button as Enter does; this one asks for a click.
						return true
					}
					return false
				})
				if confirm.Clicked() {
					*open = false
					onConfirm()
				}
			})
		})
	})
}

// resolveRecentChannel looks up the live channel entry in its owning config by
// configID + entryID so refreshed subscription URLs and headers are used instead
// of a stale recently_played snapshot. Falls back to the stored snapshot when the
// config is missing, detached (e.g. edited to another portal/account), or no
// longer contains that entry.
func (a *app) resolveRecentChannel(rec model.RecentlyPlay) model.Channel {
	ch := rec.Channel
	// VOD movies and Series episodes never live in cfg.Channels, and their
	// provider ids are independent from Live channel ids. Looking the snapshot up
	// in the playlist would match an unrelated Live entry (e.g. Stalker itv.id=1
	// vs video.id=1), so keep the recorded channel instead.
	if len(ch) > 0 && (ch.IsMediaVOD() || strings.TrimSpace(ch[model.KeyStalkerMediaType]) != "") {
		return ch
	}
	cfgID := strings.TrimSpace(rec.ConfigID)
	if cfgID == "" || len(ch) == 0 {
		return ch
	}
	cfg := a.findConfigByID(cfgID)
	if cfg == nil {
		return ch
	}
	lookupCfg := cfg
	memberID := ""
	mergedEntry := model.Channel(nil)
	if cfg.Type == model.ConfigTypeMerge {
		// Merge-config members carry materialized Xtream/Stalker identity, which
		// makes IsDetachedSourceSnapshot reject the merge config itself. Resolve the
		// member that produced this route (KeyMergeSourceID) and hydrate the entry
		// from the member's live playlist instead.
		memberID = strings.TrimSpace(ch[model.KeyMergeSourceID])
		// The stored provenance must still name a member of this merge: a stale
		// (member removed by an edit) or imported (restored) KeyMergeSourceID must
		// not resolve against an unrelated config and hand back its route.
		if memberID == "" || !slices.Contains(cfg.MergeSourceIDs, memberID) {
			return ch
		}
		member := a.findConfigByID(memberID)
		if member == nil || member.Archive || member.Type == model.ConfigTypeMerge {
			return ch
		}
		lookupCfg = member
	}
	if source.IsDetachedSourceSnapshot(lookupCfg, ch) {
		return ch
	}
	entryID := ch.EntryID()
	if entryID == "" {
		return ch
	}
	if cfg.Type == model.ConfigTypeMerge {
		if len(cfg.Channels) == 0 && cfg.ChannelCount > 0 {
			a.ensureConfigChannelsLoaded(cfg.ID)
		}
		// The merge's own entry carries the materialized merge context and the
		// alternate routes rebuilt by the last merge refresh; the member's raw
		// playlist has neither.
		for _, candidate := range cfg.Channels {
			if candidate.EntryID() == entryID {
				mergedEntry = candidate
				break
			}
		}
	}
	if len(lookupCfg.Channels) == 0 && lookupCfg.ChannelCount > 0 {
		a.ensureConfigChannelsLoaded(lookupCfg.ID)
	}
	for _, candidate := range lookupCfg.Channels {
		if candidate.EntryID() == entryID {
			if lookupCfg != cfg {
				// The member's raw entry has no merge-materialized headers or proxy
				// policy yet. Snapshot it against the member config (the same pass
				// BuildMergeResult applies) and restore the merge provenance so
				// playback keeps the member's headers and the route stays attributed.
				fresh := source.SnapshotChannelWithSource(candidate, lookupCfg)
				if memberID != "" {
					fresh[model.KeyMergeSourceID] = memberID
				}
				// The merge built alternate routes from the member snapshot; the
				// member config itself does not carry them. When a matching live
				// merged entry exists, its SubChannels list is authoritative even
				// when empty (all alternates were removed). Only fall back to the
				// stored snapshot's alternates when no live merged entry matched.
				if mergedEntry != nil {
					fresh.SetSubChannels(mergedEntry.SubChannels())
				} else if subs := ch.SubChannels(); len(subs) > 0 {
					fresh.SetSubChannels(subs)
				}
				return fresh
			}
			return candidate
		}
	}
	if mergedEntry != nil {
		// The member no longer has the entry (or its channels could not be loaded)
		// but the merge still serves this route; use the live merged materialization
		// instead of the stale stored snapshot.
		return mergedEntry
	}
	return ch
}

type recentConfigSnapshot struct {
	cfg        *model.Config
	needSQLite bool
}

// resolveRecentChannelsWithSnapshots resolves every recently played entry against
// captured config snapshots, building at most one entryID index per referenced
// config instead of linearly scanning each config per pill.
func resolveRecentChannelsWithSnapshots(
	recs []model.RecentlyPlay,
	snapshots map[string]*model.Config,
	onIndexBuild func(cfgID string),
) ([]model.Channel, []string) {
	indexByCfg := make(map[string]map[string]model.Channel, len(snapshots))
	indexFor := func(cfg *model.Config) map[string]model.Channel {
		if cfg == nil {
			return nil
		}
		if idx, ok := indexByCfg[cfg.ID]; ok {
			return idx
		}
		if onIndexBuild != nil {
			onIndexBuild(cfg.ID)
		}
		idx := make(map[string]model.Channel, len(cfg.Channels))
		for _, candidate := range cfg.Channels {
			if eid := candidate.EntryID(); eid != "" {
				if _, exists := idx[eid]; !exists {
					idx[eid] = candidate
				}
			}
		}
		indexByCfg[cfg.ID] = idx
		return idx
	}
	recentChs := make([]model.Channel, len(recs))
	recentCfgIDs := make([]string, len(recs))
	for j, rec := range recs {
		recentCfgIDs[j] = rec.ConfigID
		ch := rec.Channel
		cfgID := strings.TrimSpace(rec.ConfigID)
		if cfgID == "" || len(ch) == 0 || ch.IsMediaVOD() || strings.TrimSpace(ch[model.KeyStalkerMediaType]) != "" {
			recentChs[j] = ch
			continue
		}
		cfg := snapshots[cfgID]
		if cfg == nil {
			recentChs[j] = ch
			continue
		}
		lookupCfg := cfg
		memberID := ""
		var mergedEntry model.Channel
		if cfg.Type == model.ConfigTypeMerge {
			memberID = strings.TrimSpace(ch[model.KeyMergeSourceID])
			if memberID == "" || !slices.Contains(cfg.MergeSourceIDs, memberID) {
				recentChs[j] = ch
				continue
			}
			member := snapshots[memberID]
			if member == nil || member.Archive || member.Type == model.ConfigTypeMerge {
				recentChs[j] = ch
				continue
			}
			lookupCfg = member
		}
		if source.IsDetachedSourceSnapshot(lookupCfg, ch) {
			recentChs[j] = ch
			continue
		}
		entryID := ch.EntryID()
		if entryID == "" {
			recentChs[j] = ch
			continue
		}
		if cfg.Type == model.ConfigTypeMerge {
			mergedEntry = indexFor(cfg)[entryID]
		}
		if candidate := indexFor(lookupCfg)[entryID]; candidate != nil {
			if lookupCfg != cfg {
				fresh := source.SnapshotChannelWithSource(candidate, lookupCfg)
				if memberID != "" {
					fresh[model.KeyMergeSourceID] = memberID
				}
				if mergedEntry != nil {
					fresh.SetSubChannels(mergedEntry.SubChannels())
				} else if subs := ch.SubChannels(); len(subs) > 0 {
					fresh.SetSubChannels(subs)
				}
				recentChs[j] = fresh
				continue
			}
			recentChs[j] = candidate
			continue
		}
		if mergedEntry != nil {
			recentChs[j] = mergedEntry
			continue
		}
		recentChs[j] = ch
	}
	return recentChs, recentCfgIDs
}

// openRecentlyPlayedAt resolves the recently played playlist off the UI thread
// from captured config snapshots (hydrating any unhydrated referenced configs
// on a worker with at most one entry-ID index per config) and opens the chosen
// item only if the launch intent and store epoch are still current.
func (a *app) openRecentlyPlayedAt(visibleRecent []model.RecentlyPlay, idx int) {
	if idx < 0 || idx >= len(visibleRecent) {
		return
	}
	recs := slices.Clone(visibleRecent)
	gen := a.nextLaunchIntent()
	epoch := a.storeEpoch.Load()
	startLoadReqID := a.player.loadReqID

	snaps := make(map[string]recentConfigSnapshot)
	captureCfg := func(id string) *model.Config {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil
		}
		if existing, ok := snaps[id]; ok {
			return existing.cfg
		}
		cfg := a.findConfigByID(id)
		if cfg == nil {
			return nil
		}
		needSQLite := a.store != nil && !a.channelsLoaded[id] && len(cfg.Channels) == 0 && cfg.ChannelCount > 0
		cp := shallowCloneConfig(cfg)
		snaps[id] = recentConfigSnapshot{cfg: cp, needSQLite: needSQLite}
		return cp
	}
	for _, rec := range recs {
		cfg := captureCfg(rec.ConfigID)
		if cfg != nil && cfg.Type == model.ConfigTypeMerge {
			memberID := strings.TrimSpace(rec.Channel[model.KeyMergeSourceID])
			if memberID != "" && slices.Contains(cfg.MergeSourceIDs, memberID) {
				captureCfg(memberID)
			}
		}
	}

	st := a.store
	resolve := func() ([]model.Channel, []string, map[string]*model.Config) {
		resolvedSnaps := make(map[string]*model.Config, len(snaps))
		var hydrated map[string]*model.Config
		for id, snap := range snaps {
			resolvedSnaps[id] = snap.cfg
			if !snap.needSQLite || st == nil {
				continue
			}
			var fresh *model.Config
			a.storeRestoreMu.RLock()
			if !a.storeRestorePending.Load() && a.storeEpoch.Load() == epoch {
				if loaded, err := st.GetConfig(id); err == nil && loaded != nil {
					loaded.NormalizeDefaults()
					fresh = loaded
				}
			}
			a.storeRestoreMu.RUnlock()
			if fresh != nil {
				resolvedSnaps[id] = fresh
				if hydrated == nil {
					hydrated = make(map[string]*model.Config)
				}
				hydrated[id] = fresh
			}
		}
		chs, cfgIDs := resolveRecentChannelsWithSnapshots(recs, resolvedSnaps, nil)
		return chs, cfgIDs, hydrated
	}

	publish := func(recentChs []model.Channel, recentCfgIDs []string, hydrated map[string]*model.Config) {
		if a.isShuttingDown() || a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() {
			return
		}
		if a.playbackIntentGen.Load() != gen || a.player.loadReqID != startLoadReqID {
			return
		}
		if !slices.ContainsFunc(a.recentPlayed, func(rec model.RecentlyPlay) bool { return rec.Key == recs[idx].Key }) {
			return
		}
		for id, fresh := range hydrated {
			if snap, ok := snaps[id]; ok && snap.cfg != nil {
				a.installConfigChannels(id, snap.cfg.Rev, fresh)
			}
		}
		a.openChannelInPlayerWithPlaylistConfigIDs(recs[idx].ConfigID, recentChs[idx], recentChs, recentCfgIDs, idx)
	}

	if !a.hasDispatcher() {
		recentChs, recentCfgIDs, hydrated := resolve()
		publish(recentChs, recentCfgIDs, hydrated)
		return
	}
	go func() {
		recentChs, recentCfgIDs, hydrated := resolve()
		a.dispatchTo(winScopeMain|winScopePlayer, func() {
			publish(recentChs, recentCfgIDs, hydrated)
		})
	}()
}

// deleteRecentlyPlayedItem removes a single recently played entry from SQLite and in-memory state,
// reloading from SQLite within the current store epoch so the capped strip backfills the next older row.
func (a *app) deleteRecentlyPlayedItem(key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	const errorPrefix = "移除最近播放失败："
	finish, err := a.beginRestoreGuardedUIStoreWrite(errorPrefix)
	if err != nil {
		a.noticeChannelStoreWriteRefusal(err)
		return err
	}
	defer finish()
	reloaded := false
	if a.store != nil {
		epoch := a.storeEpoch.Load()
		if err := a.store.DeleteRecentlyPlayed(key); err != nil {
			a.setNotice(a.locText(errorPrefix)+err.Error(), true)
			return err
		}
		maxRec := int(a.settings.recentlyMax)
		if maxRec < 1 {
			maxRec = 10
		}
		if !a.storeRestorePending.Load() && a.storeEpoch.Load() == epoch {
			if rec, reloadErr := a.store.ListRecentlyPlayed(maxRec); reloadErr == nil {
				a.recentPlayed = rec
				reloaded = true
			}
		}
	}
	if !reloaded {
		next := make([]model.RecentlyPlay, 0, len(a.recentPlayed))
		for _, r := range a.recentPlayed {
			if r.Key == key {
				continue
			}
			next = append(next, r)
		}
		a.recentPlayed = next
	}
	a.noteLaunchIntent()
	a.setNotice(a.locText("已移除最近播放记录"), false)
	a.invalidateOtherWindows()
	return nil
}

// buildRecentlyPlayedMenu populates the context menu for a single 最近播放 pill.
func (a *app) buildRecentlyPlayedMenu(m *ui.Menu, rec model.RecentlyPlay, onPlay func()) {
	if m.Item(a.locText("播放")).Chosen() {
		if onPlay != nil {
			onPlay()
		}
	}
	cfg := a.findConfigByID(rec.ConfigID)
	resolved := a.resolveRecentChannel(rec)
	favLabel := a.locText("收藏")
	if a.isChannelFavorited(cfg, resolved) {
		favLabel = a.locText("取消收藏")
	}
	if m.Item(favLabel).Chosen() {
		_ = a.toggleFavoriteFromConfig(cfg, resolved)
	}
	m.Separator()
	if m.Item(a.locText("移除此条")).Chosen() {
		_ = a.deleteRecentlyPlayedItem(rec.Key)
	}
}

// renderRecentlyPlayedStrip renders the capped 最近播放 pills and the 清空 action.
func (a *app) renderRecentlyPlayedStrip(c *ui.Context, tk *theme.Tokens) {
	visibleRecent := a.recentPlayed
	if a.settings.recentlyMax > 0 {
		if limit := max(1, int(a.settings.recentlyMax)); len(visibleRecent) > limit {
			visibleRecent = visibleRecent[:limit]
		}
	}
	ui.Row(c.Key("recent-strip-bar")).FillWidth().Height(40).Shrink(0).Padding(0, 16).AlignItems(ui.Center).Gap(8).
		Background(tk.BgContainer).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(5).Shrink(0).Children(func() {
			ui.Icon(c, lucide.Clock()).FontSize(13).TextColor(tk.TextTertiary)
			ui.Text(c, a.locText("最近播放")).FontSize(12).FontWeight(500).TextColor(tk.TextSecondary).SingleLine()
		})
		ui.ScrollHorizontal(c.Key("recent-strip-scroll")).Grow(1).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				for i, rec := range visibleRecent {
					playRecent := func() {
						a.openRecentlyPlayedAt(visibleRecent, i)
					}
					pill := action.Button(c.Key(rec.Key), rec.Channel.Name(), action.ButtonProps{
						Variant: action.Filled,
						Size:    theme.Small,
					}).MaxWidth(160).Clip()
					pill.ContextMenu(func(m *ui.Menu) {
						a.buildRecentlyPlayedMenu(m, rec, playRecent)
					})
					if pill.Clicked() {
						playRecent()
					}
				}
			})
		})
		if action.Button(c.Key("recent-clear-btn"), a.locText("清空"), action.ButtonProps{
			Variant: action.Text,
			Size:    theme.Small,
		}).Clicked() {
			if a.isShuttingDown() {
				return
			}
			if a.storeRestorePending.Load() || !a.storeRestoreMu.TryRLock() {
				a.setNotice(a.locText("清空最近播放失败：")+a.locText("正在导入..."), true)
				return
			}
			defer a.storeRestoreMu.RUnlock()
			if a.storeRestorePending.Load() {
				a.setNotice(a.locText("清空最近播放失败：")+a.locText("正在导入..."), true)
				return
			}
			if a.store != nil {
				if !a.beginStoreWrite() {
					return
				}
				defer a.endStoreWrite()
				if err := a.store.ClearRecentlyPlayed(); err != nil {
					a.setNotice(a.locText("清空最近播放失败：")+err.Error(), true)
					return
				}
			}
			a.recentPlayed = nil
			a.noteLaunchIntent()
			a.setNotice(a.locText("已清空最近播放记录"), false)
			a.invalidateOtherWindows()
		}
	})
	layout.Divider(c, layout.DividerProps{})
}

// withTransparentSelectionTheme suppresses MyGo's default rectangular list/grid
// selection, unfocused-selection, and hover chrome behind custom rounded cards
// while keeping selection, focus, keyboard navigation, and drag-reorder intact.
// It scopes the clean theme via ui.Themed so item 1..N-1 never leak and c.Root().bg
// is never mutated; wrapItem scopes each item body back to the real theme.
func (a *app) withTransparentSelectionTheme(c *ui.Context, fillHeight bool, fn func(wrapItem func(body func()))) {
	origTheme := c.Theme()
	wrapItem := func(body func()) {
		if origTheme == nil {
			body()
			return
		}
		el := ui.Themed(c, origTheme).Background(ui.Transparent)
		if fillHeight {
			el.Fill()
		} else {
			el.FillWidth()
		}
		el.Children(body)
	}
	if origTheme == nil {
		fn(wrapItem)
		return
	}
	clean := *origTheme
	clean.Accent = ui.Transparent
	// Non-zero transparent color so MyGo's inactiveAccent() does not fall back to opaque gray.
	clean.InactiveAccent = ui.Color{R: 1, A: 0}
	clean.SurfaceHover = ui.Transparent
	clean.SurfacePressed = ui.Transparent
	clean.Border = ui.Transparent
	ui.Themed(c, &clean).Background(ui.Transparent).Grow(1).FillWidth().MinHeight(0).Children(func() {
		fn(wrapItem)
	})
}

// renderChannelCardLogo renders the compact channel avatar/logo on the right
// edge of a channel grid card's floating info row (APTV style). Transparent
// white/dark wordmarks automatically adapt their achromatic ink to match the
// page theme while preserving colored brand marks, with zero box clutter.
func (a *app) renderChannelCardLogo(c *ui.Context, cfg *model.Config, ch model.Channel, tk *theme.Tokens) {
	bm := a.resolveChannelLogoBitmap(c, cfg, ch, ch.Name(), !tk.Dark)
	if bm == nil {
		return
	}
	bm = logoBitmapForSurface(bm, !tk.Dark)
	bw, bh := bm.Size()
	logoW, logoH := float32(22), float32(22)
	radius := float32(5)
	if bw > 0 && bh > 0 {
		ratio := float32(bw) / float32(bh)
		if ratio >= 1.35 {
			logoH = 20
			logoW = min(float32(46), max(float32(28), logoH*ratio))
			radius = 4
		}
	}
	ui.Box(c).Size(logoW, logoH).Radius(radius).Clip().Shrink(0).Children(func() {
		ui.Image(c, bm).Fill().Fit(ui.Contain).Role(ui.RoleImage)
	})
}

// renderChannelsPage renders real-APTV empty state, optional Recently Played strip,
// batch action bar, and virtualized Grid / 2-Column List / Compact views (group filtering lives in toolbar popover).
func (a *app) renderChannelsPage(c *ui.Context) {
	tk := lobeTokens(c)
	cfg := a.activeConfig()
	extra := a.pagesExtra()
	extra.probeNetSig = a.pagesProbeNetSignature()
	defer a.beginRemoteLogoRenderPass()()

	if cfg == nil {
		a.resetHomeGridScroll(pagesHomeScrollScope{})
		a.renderEmptyCentered(c, func() {
			ui.Text(c, a.locText("请先添加并应用一个配置")).FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
			ui.Row(c).AlignItems(ui.Center).Gap(8).Margin(4, 0, 0, 0).Children(func() {
				if action.Button(c.Key("empty-add-config"), a.locText("添加配置"), action.ButtonProps{
					Variant: action.Primary,
					Size:    theme.Small,
				}).Clicked() {
					a.openAddConfigModal(0)
				}
				kc := c.Key("empty-how-to-start")
				helpBtn := action.StyleButton(kc, ui.ButtonBase(kc), "", action.ButtonProps{
					Variant: action.Text,
					Size:    theme.Small,
				}).Label(a.locText("如何开始?"))
				helpBtn.Children(func() {
					ui.Icon(c, lucide.CircleHelp()).FontSize(14).TextColor(tk.Info)
					ui.Text(c, a.locText("如何开始?")).TextColor(tk.Info).SingleLine()
				})
				if helpBtn.Clicked() {
					a.guideModalTitle = a.locText("如何开始?")
					a.guideModalOpen = true
				}
			})
		})
		return
	}

	// Ensure selectedFilter remains valid against non-banned categories (live mode only;
	// VOD/Series validates selectedFilter against its own catalog categories).
	if !a.isVODOrSeriesMode(cfg) {
		if _, ok := a.toolbarFilterStatsFor(cfg).groupLabels[a.selectedFilter]; a.selectedFilter != "" && !ok {
			a.selectedFilter = ""
		}
	}
	q := strings.ToLower(strings.TrimSpace(a.searchQuery))
	a.resetHomeGridScroll(pagesHomeScrollScope{
		configID:   cfg.ID,
		filter:     a.selectedFilter,
		query:      q,
		sortMode:   extra.homeSortMode,
		filterMask: extra.homeFilterMask,
	})

	if a.hasDispatcher() && a.store != nil && !a.channelsLoaded[cfg.ID] {
		a.renderEmptyCentered(c, func() {
			if load := a.activeChannelLoad; load != nil && load.err != nil {
				ui.Text(c, a.locText("读取配置内容失败：")+cfg.DisplayTitle()).FontSize(14.5).TextColor(tk.TextHeading)
				action.Button(c.Key("retry-active-config-load"), a.locText("重试"), action.ButtonProps{Size: theme.Small}).OnClick(func() {
					a.activeChannelLoad = nil
					a.activeConfig()
				})
			} else {
				feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil)
				ui.Text(c, a.locText("加载中...")).FontSize(12).TextColor(tk.TextDescription)
			}
		})
		return
	}

	if a.configSupportsVODSeries(cfg) {
		a.renderVODSeriesModeBar(c, cfg)
		if a.isVODOrSeriesMode(cfg) {
			a.renderVODSeriesContent(c, cfg)
			return
		}
	}

	// Optional Recently Played horizontal bar (configured under 通用 -> 标签栏).
	if a.settings.showRecently {
		if len(a.recentPlayed) == 0 {
			// An empty strip keeps its slot with one muted line instead of jumping the grid
			// up and back down when the first channel is played.
			ui.Row(c.Key("recent-empty-strip")).FillWidth().Height(40).Shrink(0).Padding(0, 16).
				AlignItems(ui.Center).Gap(6).Background(tk.BgContainer).Children(func() {
				ui.Icon(c, lucide.Clock()).FontSize(13).TextColor(tk.TextTertiary)
				ui.Text(c, a.locText("最近播放")).FontSize(12).FontWeight(500).TextColor(tk.TextSecondary).SingleLine()
				ui.Text(c, a.locText("最近播放为空")).FontSize(12).TextColor(tk.TextDescription).SingleLine()
			})
			layout.Divider(c, layout.DividerProps{})
		} else {
			a.renderRecentlyPlayedStrip(c, tk)
		}
	}

	homeProj := a.homeChannelsProjection(cfg)
	if !extra.homeProjUntil.IsZero() {
		c.After(time.Until(extra.homeProjUntil))
	}
	items := homeProj.items

	// A pending 删除选中 waits here for its explicit confirmation, so one stray click never
	// deletes a batch. The IDs, count and config were captured when the dialog opened.
	if extra.batchDeleteConfirmOpen && !extra.batchDeleteFav {
		a.renderDestructiveConfirm(c, "modal-batch-delete-chs", &extra.batchDeleteConfirmOpen,
			a.locText("删除选中频道？"),
			fmt.Sprintf(a.locText("删除后无法恢复，确定删除选中的 %d 个频道吗？"), extra.batchDeleteCount),
			a.locText("确认删除"),
			func() {
				ids := make(map[string]bool, len(extra.batchDeleteIDs))
				for _, id := range extra.batchDeleteIDs {
					ids[id] = true
				}
				if target := a.findConfigByID(extra.batchDeleteCfgID); target != nil {
					if a.store != nil && a.hasDispatcher() {
						rev := a.batchSelectionRev
						removed := 0
						a.mutateStoredChannels(target.ID, func(cp *model.Config) error {
							before := len(cp.Channels)
							cp.Channels = slices.DeleteFunc(cp.Channels, func(ch model.Channel) bool { return ids[ch.EntryID()] })
							removed = before - len(cp.Channels)
							if removed == 0 {
								// Every selected id had already disappeared (another window
								// deleted them): skip the CAS write and the misleading
								// "已删除 0 个频道" success notice.
								return errChannelsUnchanged
							}
							cp.CategoryList = model.MergeCategoriesPreservingExisting(cp.CategoryList, cp.Channels)
							cp.NormalizeDefaults()
							return nil
						}, func(cfg *model.Config) {
							if a.activeConfigID == cfg.ID {
								if a.batchSelectionRev == rev {
									a.clearBatchSelection()
								} else {
									for id := range ids {
										a.setBatchSelected(id, false)
									}
								}
							}
							a.setNotice(fmt.Sprintf(a.locText("已删除 %d 个频道"), removed), false)
						}, channelMutationNotice{readOnly: "仅本地配置和空白配置支持删除频道"})
						return
					}
					if err := a.batchDeleteChannelsFromConfig(target.ID, ids); err != nil {
						a.setNotice(err.Error(), true)
					} else {
						a.clearBatchSelection()
					}
				}
			})
		if !extra.batchDeleteConfirmOpen {
			a.clearBatchDeleteConfirm(extra)
		}
	}

	// The batch actions take the selected channels that are listed right now. A search, the
	// category filter and banned categories hide channels, and a hidden channel stays untouched
	// even when it is selected: the badge, 导出 M3U, 删除选中 and 移动分组 all go by this one set.
	// The count is cached by (homeProjKey, batchSelectionRev); the selected slice/IDs are
	// only materialized when a batch action is actually triggered.
	selectedCount := a.homeBatchSelectedCount(items)
	a.bindChannelBatchShortcuts(c, items, false)

	// Batch selection action bar when active.
	if a.batchSelectMode {
		ui.Row(c.Key("home-batch-bar")).FillWidth().Shrink(0).Wrap().Padding(8, 16).AlignItems(ui.Center).Gap(8).
			Background(tk.BgContainer).Children(func() {
			ui.Text(c, fmt.Sprintf(a.locText("已选 %d / %d 个频道"), selectedCount, len(items))).FontSize(12.5).FontWeight(500).TextColor(tk.Text).SingleLine().Grow(1)
			if lobeButton(c.Key("batch-sel-all"), a.locText("全选当前"), action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}, len(items) == 0 || selectedCount == len(items)).Clicked() {
				a.setListedChannelSelection(items, false, true)
			}
			if lobeButton(c.Key("batch-sel-none"), a.locText("取消全选"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}, selectedCount == 0).Clicked() {
				a.setListedChannelSelection(items, false, false)
			}
			if lobeButton(c.Key("batch-sel-invert"), a.locText("反选"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}, len(items) == 0).Clicked() {
				a.invertListedChannelSelection(items, false)
			}
			lobeButton(c.Key("batch-refresh-previews"), a.locText("刷新预览图"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}, selectedCount == 0).OnClick(func() {
				a.refreshListedPreviews(cfg, previewRefreshSelected)
			})
			if lobeButton(c.Key("batch-export"), a.locText("导出 M3U"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}, selectedCount == 0).Clicked() {
				a.exportSelectedChannelsM3UAsync(cfg, a.materializeSelectedChannels(items, false))
			}
			if isConfigWritable(cfg) {
				if lobeButton(c.Key("batch-move"), a.locText("移动分组..."), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}, selectedCount == 0).Clicked() {
					a.openBatchMoveDialog(cfg.ID, items)
				}
				if lobeButton(c.Key("batch-delete"), a.locText("删除选中"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}, selectedCount == 0).TextColor(tk.Error).Clicked() {
					ids := a.materializeSelectedIDs(items, false)
					extra.batchDeleteConfirmOpen = true
					extra.batchDeleteFav = false
					extra.batchDeleteCfgID = cfg.ID
					extra.batchDeleteIDs = ids
					extra.batchDeleteCount = len(ids)
				}
			}
			if action.Button(c.Key("batch-exit"), a.locText("完成"), action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).Clicked() {
				a.batchSelectMode = false
				a.clearBatchSelection()
			}
		})
		layout.Divider(c, layout.DividerProps{})
	}

	// Batch Move Group Modal.
	winW, _ := c.Size()
	batchMoveW := float32(360)
	if winW > 0 {
		batchMoveW = min(batchMoveW, max(float32(320), winW-48))
	}
	lobeModalKeyed(c, "modal-batch-move", &a.batchMoveModalOpen, func() {
		ui.Column(c).Width(batchMoveW).Gap(12).Children(func() {
			lobeModalHeader(c, a.locText("批量移动分组"), false, "batch-move-cancel", a.locText("取消"), func() {
				a.closeBatchMoveDialog()
			})
			ui.Field(c.Key("f-batch-move-grp"), a.locText("目标分组名称"), func() {
				in := lobeInput(c.Key("batch-move-input"), &a.batchMoveGroup, a.locText("例如：央视频道"), false, extra.batchMoveError != "")
				clearOnChange(in, &extra.batchMoveError)
				in.AutoFocus()
				if in.Submitted() {
					a.confirmBatchMoveDialog()
				}
			}).Error(extra.batchMoveError)
			ui.Row(c).Justify(ui.End).Gap(8).Children(func() {
				if lobeButton(c.Key("batch-move-ok"), a.locText("移动"), action.ButtonProps{
					Variant: action.Primary,
				}, len(extra.batchMoveIDs) == 0).Clicked() {
					a.confirmBatchMoveDialog()
				}
			})
		})
	})

	if len(items) == 0 {
		syncBatchSession(c, a.batchSelectMode)
		if !a.batchSelectMode {
			clearChannelGridSelections(&a.homeGridState, &a.homeListGridState, &a.homeSimpleGridState)
		}
		a.homeSelectedID = ""
		msg := a.locText("暂无匹配频道")
		if len(cfg.Channels) == 0 {
			msg = a.locText("当前配置暂无频道")
		} else if extra.homeFilterMask != 0 {
			msg = a.locText("暂无符合筛选条件的频道")
		} else if a.selectedFilter != "" && q == "" {
			msg = a.locText("当前分类暂无频道")
		}
		a.renderEmptyCentered(c, func() {
			ui.Text(c, msg).FontSize(14.5).FontWeight(600).TextColor(tk.TextHeading)
			if len(cfg.Channels) > 0 && (a.selectedFilter != "" || q != "") {
				if action.Button(c.Key("empty-reset-filter"), a.locText("重置"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Margin(4, 0, 0, 0).Clicked() {
					a.selectedFilter = ""
					a.searchQuery = ""
				}
			}
			if len(cfg.Channels) > 0 && extra.homeFilterMask != 0 {
				if extra.homeFilterMask&(homeFilterReachable|homeFilterHD|homeFilterIPv6) != 0 {
					ui.Text(c, a.locText("部分频道可能尚未完成测速或预览探测")).FontSize(12).TextColor(tk.TextDescription)
				}
				if action.Button(c.Key("empty-clear-home-filters"), a.locText("清除筛选"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Margin(4, 0, 0, 0).Clicked() {
					extra.homeFilterMask = 0
				}
			}
			if len(cfg.Channels) == 0 && isConfigWritable(cfg) {
				ui.Row(c).Gap(8).Margin(4, 0, 0, 0).Children(func() {
					if action.Button(c.Key("empty-add-ch"), a.locText("添加单个频道"), action.ButtonProps{
						Variant: action.Primary,
						Size:    theme.Small,
					}).Clicked() {
						a.openAddChannelModalTab(cfg.ID, 0)
					}
					if action.Button(c.Key("empty-add-multi"), a.locText("添加多个频道"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Clicked() {
						a.openAddChannelModalTab(cfg.ID, 1)
					}
					if action.Button(c.Key("empty-add-fusion"), a.locText("添加融合频道"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Clicked() {
						a.openAddChannelModalTab(cfg.ID, 2)
					}
				})
			}
		})
		return
	}

	a.renderChannelsWithMarquee(c, cfg.ID, homeProj, "home", &a.homeGridState, &a.homeListGridState, &a.homeSimpleGridState, &a.homeSelectedID, false,
		a.canReorderHomeChannels(cfg))
}

func (a *app) canReorderHomeChannels(cfg *model.Config) bool {
	return a.activeTab != "search" && isConfigWritable(cfg) && strings.TrimSpace(a.searchQuery) == "" &&
		a.selectedFilter == "" && !a.pagesExtra().hasHomeSortOrFilter()
}

func (a *app) resetHomeGridScroll(scope pagesHomeScrollScope) {
	extra := a.pagesExtra()
	if extra.homeScrollScope == scope {
		return
	}
	extra.homeScrollScope = scope
	a.homeGridState.ScrollTo(0, ui.Start)
	a.homeListGridState.ScrollTo(0, ui.Start)
	a.homeSimpleGridState.ScrollTo(0, ui.Start)
}

func (a *app) renderFavoritesPage(c *ui.Context) {
	tk := lobeTokens(c)
	tr := i18n.Translator(a.settings.language)
	extra := a.pagesExtra()
	extra.probeNetSig = a.pagesProbeNetSignature()
	defer a.beginRemoteLogoRenderPass()()

	if extra.favSearchQuerySeen != a.favSearchQuery || extra.favGroupFilterSeen != a.favGroupFilter {
		extra.favSearchQuerySeen = a.favSearchQuery
		extra.favGroupFilterSeen = a.favGroupFilter
		a.favGridState.ScrollTo(0, ui.Start)
		a.favListGridState.ScrollTo(0, ui.Start)
		a.favSimpleGridState.ScrollTo(0, ui.Start)
	}

	// A pending 删除选中 waits here for its explicit confirmation, so one stray click never
	// unfavorites a batch.
	if extra.batchDeleteConfirmOpen && extra.batchDeleteFav {
		a.renderDestructiveConfirm(c, "modal-batch-delete-favs", &extra.batchDeleteConfirmOpen,
			tr("删除选中频道？"),
			fmt.Sprintf(tr("删除后无法恢复，确定删除选中的 %d 个频道吗？"), extra.batchDeleteCount),
			tr("确认删除"),
			func() {
				if err := a.batchDeleteFavorites(slices.Clone(extra.batchDeleteIDs)); err != nil {
					a.noticeChannelStoreWriteRefusal(err)
				}
			})
		if !extra.batchDeleteConfirmOpen {
			a.clearBatchDeleteConfirm(extra)
		}
	}

	if len(a.favorites) == 0 {
		if a.batchSelectMode {
			a.batchSelectMode = false
			a.clearBatchSelection()
		}
		clearChannelGridSelections(&a.favGridState, &a.favListGridState, &a.favSimpleGridState)
		syncBatchSession(c, a.batchSelectMode)
		a.favSelectedID = ""
		a.renderEmptyCentered(c, func() {
			ui.Text(c, tr("右键频道可收藏")).FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
		})
		return
	}

	favProj := a.favoritesChannelsProjection()
	items := favProj.items

	// Batch selection action bar when active on Favorites (no 移动分组 since favorites span configs).
	if a.batchSelectMode {
		selectedCount := a.favBatchSelectedCount(items)
		ui.Row(c.Key("fav-batch-bar")).FillWidth().Shrink(0).Wrap().Padding(8, 16).AlignItems(ui.Center).Gap(8).
			Background(tk.BgContainer).Children(func() {
			ui.Text(c, fmt.Sprintf(tr("已选 %d / %d 个频道"), selectedCount, len(items))).FontSize(12.5).FontWeight(500).TextColor(tk.Text).SingleLine().Grow(1)
			if lobeButton(c.Key("fav-batch-sel-all"), tr("全选当前"), action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}, len(items) == 0 || selectedCount == len(items)).Clicked() {
				a.setListedChannelSelection(items, true, true)
			}
			if lobeButton(c.Key("fav-batch-sel-none"), tr("取消全选"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}, selectedCount == 0).Clicked() {
				a.setListedChannelSelection(items, true, false)
			}
			if lobeButton(c.Key("fav-batch-sel-invert"), tr("反选"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}, len(items) == 0).Clicked() {
				a.invertListedChannelSelection(items, true)
			}
			lobeButton(c.Key("fav-batch-refresh-previews"), tr("刷新预览图"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}, selectedCount == 0).OnClick(func() {
				a.refreshListedPreviews(nil, previewRefreshSelected)
			})
			// APTV Ch. 1.4: export the chosen favorites, not the whole list. Favorites span
			// configs, so there is no single config to resolve routes through.
			if lobeButton(c.Key("fav-batch-export"), tr("导出 M3U"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}, selectedCount == 0).Clicked() {
				a.exportSelectedChannelsM3UAsync(nil, a.materializeSelectedChannels(items, true))
			}
			if lobeButton(c.Key("fav-batch-delete"), tr("删除选中"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}, selectedCount == 0).TextColor(tk.Error).Clicked() {
				keys := a.materializeSelectedIDs(items, true)
				extra.batchDeleteConfirmOpen = true
				extra.batchDeleteFav = true
				extra.batchDeleteCfgID = ""
				extra.batchDeleteIDs = keys
				extra.batchDeleteCount = len(keys)
			}
			if action.Button(c.Key("fav-batch-exit"), tr("完成"), action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).Clicked() {
				a.batchSelectMode = false
				a.clearBatchSelection()
			}
		})
		layout.Divider(c, layout.DividerProps{})
	}
	a.bindChannelBatchShortcuts(c, items, true)

	if len(items) == 0 {
		syncBatchSession(c, a.batchSelectMode)
		if !a.batchSelectMode {
			clearChannelGridSelections(&a.favGridState, &a.favListGridState, &a.favSimpleGridState)
		}
		a.favSelectedID = ""
		a.renderEmptyCentered(c, func() {
			ui.Text(c, tr("暂无匹配的收藏频道")).FontSize(14).TextColor(tk.TextDescription)
			if len(a.favorites) > 0 && (strings.TrimSpace(a.favSearchQuery) != "" || a.favGroupFilter != "") {
				if action.Button(c.Key("fav-empty-reset-filter"), a.locText("重置"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Margin(4, 0, 0, 0).Clicked() {
					a.favSearchQuery = ""
					a.favGroupFilter = ""
				}
			}
		})
		return
	}

	a.renderChannelsWithMarquee(c, "", favProj, "fav", &a.favGridState, &a.favListGridState, &a.favSimpleGridState, &a.favSelectedID, true,
		strings.TrimSpace(a.favSearchQuery) == "" && a.favGroupFilter == "")
}

func (a *app) renderChannelsByStyle(
	c *ui.Context,
	cfgID string,
	proj *pagesChannelProjection,
	prefix string,
	cardGS *ui.GridState,
	listGS *ui.GridState,
	simpleGS *ui.GridState,
	selectedID *string,
	isFavList bool,
	allowReorder bool,
) {
	scope := [3]string{prefix, cfgID, a.settings.listStyle}
	previousScope := ui.Local(c.Root(), "channel-action-menu-scope", func() [3]string { return scope })
	if *previousScope != scope {
		a.channelMenuOpenKey = ""
		*previousScope = scope
	}
	switch a.settings.listStyle {
	case "单列表", "列表":
		a.renderChannelTwoColListView(c, cfgID, proj, prefix, listGS, selectedID, isFavList, allowReorder)
	case "简洁":
		a.renderChannelSimpleGridView(c, cfgID, proj, prefix, simpleGS, selectedID, isFavList, allowReorder)
	default:
		a.renderChannelCardGridView(c, cfgID, proj, prefix, cardGS, selectedID, isFavList, allowReorder)
	}
}

// pagesMarqueeState tracks a pointer drag that draws a selection box over the channel cards
// (APTV Ch. 1.1 MacChannelMarqueeSelection). Coordinates are relative to the page's marquee
// wrapper, where the input observer and PointerPosition agree.
type pagesMarqueeState struct {
	pressing bool
	moved    bool
	startX   float32
	startY   float32
	curX     float32
	curY     float32
}

// pagesMarqueeThreshold is how far the pointer must travel before a press becomes a drag-box
// instead of the click it started as.
const pagesMarqueeThreshold = 6

// renderChannelsWithMarquee wraps one channel style view in a region that turns a pointer drag
// in batch mode into a selection box over the painted cards. The single-click toggle, Shift
// range, keyboard navigation and scrolling all keep working: a drag can start anywhere inside
// the wrapper outside checkboxes, action buttons, and scrollbars, the release click is
// swallowed, and a drag shorter than the threshold stays a normal click. Reordering is
// disabled while the box is available, so the two drags never fight.
func (a *app) renderChannelsWithMarquee(
	c *ui.Context,
	cfgID string,
	proj *pagesChannelProjection,
	prefix string,
	cardGS *ui.GridState,
	listGS *ui.GridState,
	simpleGS *ui.GridState,
	selectedID *string,
	isFavList bool,
	allowReorder bool,
) {
	extra := a.pagesExtra()
	ms := ui.Local(c.Root(), "kankan:marquee:"+prefix, func() pagesMarqueeState {
		return pagesMarqueeState{}
	})
	wrap := ui.Column(c.Key(prefix + "-marquee-wrap")).Grow(1).FillWidth()
	if a.batchSelectMode {
		// The previous frame's paint is complete now: publish its boxes and start collecting the
		// ones this frame paints. The build reads the published set (one frame behind the pointer),
		// which matches the layout PointerPosition is relative to.
		if painted := extra.marqueePainting[prefix]; len(painted) > 0 {
			if extra.marqueePainted == nil {
				extra.marqueePainted = make(map[string]map[string]pagesMarqueeCard)
			}
			extra.marqueePainted[prefix] = painted
		}
		if extra.marqueePainting == nil {
			extra.marqueePainting = make(map[string]map[string]pagesMarqueeCard)
		}
		extra.marqueePainting[prefix] = make(map[string]pagesMarqueeCard)

		if extra.marqueeExcludedPainted == nil {
			extra.marqueeExcludedPainted = make(map[string][]ui.Rect)
		}
		if extra.marqueeExcludedPainting != nil {
			extra.marqueeExcludedPainted[prefix] = extra.marqueeExcludedPainting[prefix]
		}
		if extra.marqueeExcludedPainting == nil {
			extra.marqueeExcludedPainting = make(map[string][]ui.Rect)
		}
		extra.marqueeExcludedPainting[prefix] = nil

		if extra.marqueeWrapRects == nil {
			extra.marqueeWrapRects = make(map[string]ui.Rect)
		}
		if extra.marqueeWrapRTL == nil {
			extra.marqueeWrapRTL = make(map[string]bool)
		}
		extra.marqueeWrapRTL[prefix] = c.Direction() == ui.RightToLeft
		// Element values expire between passes, so the wrapper's window box is captured at paint
		// time and the input observer reads that instead of an expired Element.
		wrap.Draw(func(_ *ui.Painter, r ui.Rect) {
			extra.marqueeWrapRects[prefix] = r
			// The release click has already been handled by the grid build.
			extra.marqueeClickSuppress = false
		})
		wrap.ObserveInput(func(ev ui.InputEvent) {
			a.observeMarqueeInput(extra, ms, prefix, isFavList, ev)
		})
	} else {
		ms.pressing = false
		ms.moved = false
		if extra.marqueePainted != nil {
			delete(extra.marqueePainted, prefix)
		}
		if extra.marqueePainting != nil {
			delete(extra.marqueePainting, prefix)
		}
		if extra.marqueeExcludedPainted != nil {
			delete(extra.marqueeExcludedPainted, prefix)
		}
		if extra.marqueeExcludedPainting != nil {
			delete(extra.marqueeExcludedPainting, prefix)
		}
	}
	wrap.Children(func() {
		// Advance marquee selection BEFORE rendering cards so newly touched cards highlight
		// in this very frame with zero 1-frame lag, then paint the selection box on top.
		var marqueeBox ui.Rect
		var showMarquee bool
		if a.batchSelectMode && ms.pressing {
			marqueeBox, showMarquee = a.updateMarquee(wrap, extra, ms, prefix, isFavList)
		}
		a.renderChannelsByStyle(c, cfgID, proj, prefix, cardGS, listGS, simpleGS, selectedID, isFavList,
			allowReorder && !a.batchSelectMode)
		if showMarquee {
			tk := lobeTokens(c)
			ui.Box(c).Absolute().Left(marqueeBox.X).Top(marqueeBox.Y).Size(marqueeBox.W, marqueeBox.H).Radius(4).
				Background(tk.Primary.Alpha(0.12)).Border(1, tk.Primary)
		}
	})
}

// registerMarqueeCard records the painted box of a channel card, keyed by the same stable ID
// the batch selection uses.
func (a *app) registerMarqueeCard(prefix, eid string, el ui.Element) {
	if !a.batchSelectMode || eid == "" {
		return
	}
	el.Draw(func(_ *ui.Painter, r ui.Rect) {
		extra := a.pagesExtra()
		m := extra.marqueePainting[prefix]
		if m == nil {
			m = make(map[string]pagesMarqueeCard)
			extra.marqueePainting[prefix] = m
		}
		entry := m[eid]
		entry.eid = eid
		entry.card = r
		m[eid] = entry
	})
}

// registerMarqueeExclude records an interactive control (such as a batch checkbox or action
// menu button) whose area must not initiate a marquee drag.
func (a *app) registerMarqueeExclude(prefix string, el ui.Element) {
	if !a.batchSelectMode {
		return
	}
	el.Draw(func(_ *ui.Painter, r ui.Rect) {
		if r.W <= 0 || r.H <= 0 {
			return
		}
		extra := a.pagesExtra()
		if extra.marqueeExcludedPainting == nil {
			extra.marqueeExcludedPainting = make(map[string][]ui.Rect)
		}
		extra.marqueeExcludedPainting[prefix] = append(extra.marqueeExcludedPainting[prefix], r)
	})
}

// marqueeRegistryForInput returns the card boxes an input event hit-tests against: the paint of
// the frame just shown, which is fresher than what the build of that frame read.
func marqueeRegistryForInput(extra *pagesExtraState, prefix string) map[string]pagesMarqueeCard {
	if m := extra.marqueePainting[prefix]; len(m) > 0 {
		return m
	}
	return extra.marqueePainted[prefix]
}

// marqueeOriginExcluded reports whether a press at wrapper-local (x, y) landed on an excluded
// interactive control (checkbox or action menu button) of the last painted frame.
func marqueeOriginExcluded(extra *pagesExtraState, prefix string, originX, originY, x, y float32) bool {
	px, py := originX+x, originY+y
	rects := extra.marqueeExcludedPainting[prefix]
	if len(rects) == 0 {
		rects = extra.marqueeExcludedPainted[prefix]
	}
	for _, r := range rects {
		if r.W > 0 && r.H > 0 && r.Contains(px, py) {
			return true
		}
	}
	return false
}

// observeMarqueeInput starts and finishes a drag-box. The wrapper sees the press and release
// that happen over it, with coordinates relative to its own box, which its last paint recorded.
func (a *app) observeMarqueeInput(extra *pagesExtraState, ms *pagesMarqueeState, prefix string, isFavList bool, ev ui.InputEvent) {
	switch ev.Kind {
	case ui.InputKeyDown:
		extra.marqueeClickSuppress = false
	case ui.InputPointerDown:
		ms.pressing, ms.moved = false, false
		// A new press is a new gesture: drop a suppression whose release click never arrived
		// (a press on one card and release on another), so the next real click still toggles.
		extra.marqueeClickSuppress = false
		if ev.Button != 0 || !a.batchSelectMode || ev.Mods&(ui.Cmd|ui.Shift) != 0 {
			return
		}
		wb, ok := extra.marqueeWrapRects[prefix]
		if !ok || wb.W <= 0 || wb.H <= 0 {
			return
		}
		if ev.X < 0 || ev.Y < 0 || ev.X >= wb.W || ev.Y >= wb.H {
			return
		}
		// Keep the trailing scrollbar gutter free for thumb dragging.
		const scrollbarGutter = 14
		if extra.marqueeWrapRTL[prefix] {
			if ev.X <= scrollbarGutter {
				return
			}
		} else if ev.X >= wb.W-scrollbarGutter {
			return
		}
		if marqueeOriginExcluded(extra, prefix, wb.X, wb.Y, ev.X, ev.Y) {
			return
		}
		ms.pressing = true
		ms.startX, ms.startY = ev.X, ev.Y
		ms.curX, ms.curY = ev.X, ev.Y
	case ui.InputPointerUp:
		if !ms.pressing {
			return
		}
		ms.pressing = false
		ms.curX, ms.curY = ev.X, ev.Y
		if !ms.moved {
			ms.moved = abs32(ev.X-ms.startX) > pagesMarqueeThreshold || abs32(ev.Y-ms.startY) > pagesMarqueeThreshold
		}
		if !ms.moved {
			return
		}
		if box, ok := marqueeBoxInWindow(extra, prefix, ms); ok {
			a.applyMarqueeSelection(marqueeRegistryForInput(extra, prefix), box)
		}
		// The release that ends a drag over a card still counts as a click on that card;
		// swallow it so the drag never toggles its starting card back out.
		extra.marqueeClickSuppress = true
	}
}

// updateMarquee advances an active drag from the pointer's current position and returns the
// selection box in wrapper-local coordinates for the frame to draw.
func (a *app) updateMarquee(wrap ui.Element, extra *pagesExtraState, ms *pagesMarqueeState, prefix string, isFavList bool) (ui.Rect, bool) {
	px, py, over := wrap.PointerPosition()
	if !over {
		// The pointer left the page area: end the gesture instead of letting a stale press
		// keep selecting while the button state is unknown here.
		ms.pressing = false
		return ui.Rect{}, false
	}
	ms.curX, ms.curY = px, py
	if !ms.moved {
		ms.moved = abs32(px-ms.startX) > pagesMarqueeThreshold || abs32(py-ms.startY) > pagesMarqueeThreshold
	}
	if !ms.moved {
		return ui.Rect{}, false
	}
	if box, ok := marqueeBoxInWindow(extra, prefix, ms); ok {
		a.applyMarqueeSelection(extra.marqueePainted[prefix], box)
	}
	x0, y0 := min(ms.startX, px), min(ms.startY, py)
	return ui.Rect{X: x0, Y: y0, W: abs32(px - ms.startX), H: abs32(py - ms.startY)}, true
}

// marqueeBoxInWindow converts the drag's wrapper-local corners into the window coordinates the
// painted card boxes use. The wrapper's window box comes from its last paint, as an Element
// from an earlier pass has expired by the time an input handler runs.
func marqueeBoxInWindow(extra *pagesExtraState, prefix string, ms *pagesMarqueeState) (ui.Rect, bool) {
	wb, ok := extra.marqueeWrapRects[prefix]
	if !ok || wb.W <= 0 || wb.H <= 0 {
		return ui.Rect{}, false
	}
	x0, y0 := min(ms.startX, ms.curX), min(ms.startY, ms.curY)
	w, h := abs32(ms.curX-ms.startX), abs32(ms.curY-ms.startY)
	return ui.Rect{X: wb.X + x0, Y: wb.Y + y0, W: w, H: h}, true
}

// applyMarqueeSelection adds every painted card the box touches to the batch selection. A
// drag only adds, so a box drawn over an existing selection never clears it.
func (a *app) applyMarqueeSelection(cards map[string]pagesMarqueeCard, box ui.Rect) {
	if box.W <= 0 && box.H <= 0 {
		return
	}
	for eid, entry := range cards {
		if entry.card.W <= 0 || entry.card.H <= 0 {
			continue
		}
		if rectsOverlap(box, entry.card) {
			a.setBatchSelected(eid, true)
		}
	}
}

// rectsOverlap reports whether a and b share any area.
func rectsOverlap(a, b ui.Rect) bool {
	return a.X < b.X+b.W && b.X < a.X+a.W && a.Y < b.Y+b.H && b.Y < a.Y+a.H
}

func abs32(v float32) float32 {
	if v < 0 {
		return -v
	}
	return v
}

func (a *app) openListedChannel(cfgID string, isFavList bool, ch model.Channel, items []model.Channel, idx int) {
	if !isFavList || cfgID != "" {
		a.openChannelInPlayerFromConfig(cfgID, ch, items, idx)
		return
	}
	playlistCfgIDs := make([]string, len(items))
	for i, item := range items {
		playlistCfgIDs[i] = a.verifiedFavoriteLocalConfigID(item)
	}
	activeCfgID := ""
	if idx >= 0 && idx < len(playlistCfgIDs) {
		activeCfgID = playlistCfgIDs[idx]
	} else {
		activeCfgID = a.verifiedFavoriteLocalConfigID(ch)
	}
	a.openChannelInPlayerWithPlaylistConfigIDs(activeCfgID, ch, items, playlistCfgIDs, idx)
}

func (a *app) openChannelForDLNACast(cfgID string, isFavList bool, ch model.Channel, items []model.Channel, idx int) {
	castCh := ch
	if a.settings.defaultPlayer == "IINA" && ch != nil && strings.TrimSpace(ch[model.KeyForceBuiltinPlayer]) != "1" {
		castCh = ch.Clone()
		castCh[model.KeyForceBuiltinPlayer] = "1"
	}
	a.openListedChannel(cfgID, isFavList, castCh, items, idx)
	a.refreshDLNACastStatus()
	a.startDLNADiscoveryAsync()
	if a.hasPlayerCompanionWindows() {
		a.openPlayerCastWindow()
	} else {
		a.player.dlnaModalOpen = true
	}
}

func (a *app) buildChannelMenu(c *ui.Context, m *ui.Menu, cfgID string, ch model.Channel, items []model.Channel, idx int, isFavList bool) {
	cfg := a.findConfigByID(cfgID)
	isFav := a.isChannelFavorited(cfg, ch)
	playCfgID := cfgID
	if isFavList && playCfgID == "" {
		playCfgID = a.verifiedFavoriteLocalConfigID(ch)
	}
	if m.Item(a.locText("查看详情")).Chosen() {
		a.openChannelDetailModal(cfgID, ch)
	}
	if m.Item(a.locText("编辑")).Chosen() {
		a.openEditChannelModal(cfgID, ch, isFavList)
	}
	if a.activeTab != "search" {
		batchLbl := a.locText("进入批量模式")
		if a.batchSelectMode {
			batchLbl = a.locText("退出批量模式")
		}
		if m.Item(batchLbl).Chosen() {
			a.batchSelectMode = !a.batchSelectMode
			a.clearBatchSelection()
		}
	}
	m.Submenu(a.locText("使用外部播放器"), func(sub *ui.Menu) {
		if sub.Item(a.locText("在分屏中打开")).Chosen() {
			a.openChannelInSplit(ch, playCfgID)
		}
		if sub.Item(a.locText("投电视")).Chosen() {
			a.openChannelForDLNACast(cfgID, isFavList, ch, items, idx)
		}
		sub.Separator()
		for _, item := range externalPlayerMenuItems(externalMenuPlatform) {
			if sub.Item(a.locText(item.channelLabel)).Chosen() {
				a.launchChannelInExternal(playCfgID, ch, item.kind)
			}
		}
	})
	favLabel := a.locText("添加到收藏")
	if isFav {
		favLabel = a.locText("取消收藏")
	}
	if m.Item(favLabel).Chosen() {
		favKey := itemSelectionID(ch, true)
		if isFavList && favKey != ch.Key() {
			if err := a.batchDeleteFavorites([]string{favKey}); err != nil {
				a.noticeChannelStoreWriteRefusal(err)
			}
		} else {
			_ = a.toggleFavoriteFromConfig(cfg, ch)
		}
	}
	if m.Item(a.locText("刷新预览图")).Chosen() {
		// cfg.NoPreview suppresses thumbnail capture even while previews are enabled in
		// Settings (every Stalker config sets it), so the toast must not claim a preview
		// refresh that requestChannelProbeKeyed will skip.
		previewDisabled := !a.settings.showPreview || (cfg != nil && cfg.NoPreview)
		if previewDisabled {
			if a.settings.showDelay && (cfg == nil || !cfg.HideDelay) {
				a.requestChannelLatencyOnlyKeyed(cfg, ch, a.channelProbeCacheKey(cfg, ch), true)
				a.setInfoNotice(a.locText("测速中..."))
			} else if cfg != nil && cfg.NoPreview {
				a.setInfoNotice(a.locText("当前配置已关闭预览图"))
			} else {
				a.setInfoNotice(a.locText("已在设置中关闭预览图"))
			}
		} else {
			a.requestChannelPreviewAndLatency(cfg, ch, true)
			if a.settings.showDelay && (cfg == nil || !cfg.HideDelay) {
				a.setInfoNotice(a.locText("正在刷新「") + ch.Name() + a.locText("」预览图与延迟..."))
			} else {
				a.setInfoNotice(a.locText("刷新预览图") + " · " + ch.Name())
			}
		}
	}
	if m.Item(a.locText("拷贝频道链接")).Chosen() {
		a.copyToClipboard(c, ch.URL(), "已拷贝频道链接")
	}
	if m.Item(a.locText("生成分享链接...")).Chosen() {
		shareCh := ch
		if cfg != nil {
			shareCh = source.SnapshotChannelWithSource(ch, cfg)
		}
		a.openShareChannelDeepLink(shareCh)
	}
	if isFavList {
		favSearching := strings.TrimSpace(a.favSearchQuery) != ""
		favFiltered := favSearching || a.favGroupFilter != ""
		favKey := itemSelectionID(ch, true)
		favIdx := slices.IndexFunc(a.favorites, func(f model.Favorite) bool { return f.Key == favKey })
		if m.Item(a.locText("修改分组...")).Chosen() {
			a.openFavoriteGroupModal(favKey)
		}
		m.Submenu(a.locText("调整顺序"), func(sub *ui.Menu) {
			if !favFiltered && idx > 0 && favIdx > 0 {
				if sub.Item(a.locText("置顶")).Chosen() {
					a.pinFavoriteToTop(favKey)
				}
			}
			if sub.Item(a.locText("上移")).Disabled(favFiltered || favIdx <= 0).Chosen() {
				a.moveFavoriteOrder(favKey, -1)
			}
			if sub.Item(a.locText("下移")).Disabled(favFiltered || favIdx < 0 || favIdx >= len(a.favorites)-1).Chosen() {
				a.moveFavoriteOrder(favKey, 1)
			}
		})
	} else if a.canReorderHomeChannels(cfg) {
		if entryID := strings.TrimSpace(ch[model.KeyEntryID]); entryID != "" {
			chIdx := slices.IndexFunc(cfg.Channels, func(x model.Channel) bool { return x.EntryID() == entryID })
			m.Submenu(a.locText("调整顺序"), func(sub *ui.Menu) {
				if idx > 0 && channelMoveTarget(cfg, chIdx, -1) >= 0 {
					if sub.Item(a.locText("置顶")).Chosen() {
						if err := a.pinChannelToTopInConfig(cfg.ID, entryID); err != nil {
							a.setNotice(a.locText(channelOrderErrorPrefix)+channelStoreErrorText(a.settings.language, err), true)
						}
					}
				}
				if sub.Item(a.locText("上移")).Disabled(channelMoveTarget(cfg, chIdx, -1) < 0).Chosen() {
					if err := a.moveChannelOrderInConfig(cfg.ID, entryID, -1); err != nil {
						a.setNotice(a.locText("调整频道顺序失败：")+channelStoreErrorText(a.settings.language, err), true)
					}
				}
				if sub.Item(a.locText("下移")).Disabled(channelMoveTarget(cfg, chIdx, 1) < 0).Chosen() {
					if err := a.moveChannelOrderInConfig(cfg.ID, entryID, 1); err != nil {
						a.setNotice(a.locText("调整频道顺序失败：")+channelStoreErrorText(a.settings.language, err), true)
					}
				}
			})
		}
	}
	if !isFavList && isConfigWritable(cfg) {
		m.Separator()
		if m.Item(a.locText("删除")).Chosen() {
			a.channelMenuOpenKey = ""
			if err := a.deleteChannelFromConfig(cfgID, ch.EntryID()); err != nil {
				a.setNotice(a.locText("删除频道失败：")+channelStoreErrorText(a.settings.language, err), true)
			}
		}
	}
}

func channelActionMenuScope(prefix, layout, cfgID string) string {
	return prefix + "-" + layout + "-menu-" + strconv.Quote(cfgID) + ":"
}

func (a *app) renderChannelActionMenuButton(c *ui.Context, openKey, cfgID string, ch model.Channel, items []model.Channel, idx int, isFavList bool) ui.Element {
	menuOpen := a.channelMenuOpenKey == openKey
	btn := action.ActionIcon(c.Key(openKey), lucide.Ellipsis(), action.ActionIconProps{
		Variant:   action.ActionIconBorderless,
		BlockSize: 22,
		GlyphSize: 13,
		Active:    menuOpen,
		Title:     a.locText("更多操作：") + ch.Name(),
	}).Shrink(0)
	if btn.Shortcut(0, ui.KeyEnter) || btn.Shortcut(0, ui.KeySpace) || btn.Shortcut(0, ui.KeyDown) {
		menuOpen = true
	}
	btn.PopoverMenuButton(func(m *ui.Menu) {
		a.buildChannelMenu(c, m, cfgID, ch, items, idx, isFavList)
	}, ui.PopoverMenuButtonOptions{
		At:   ui.AnchorBottomEnd,
		Self: ui.AnchorTopEnd,
		Open: &menuOpen,
	})
	if menuOpen {
		a.channelMenuOpenKey = openKey
	} else if a.channelMenuOpenKey == openKey {
		a.channelMenuOpenKey = ""
	}
	return btn
}

// Grid and compact cards reuse the three-digit labels on each visible row.
var paddedChannelOrdinals = func() [1000]string {
	var labels [1000]string
	for n := range labels {
		labels[n] = string([]byte{byte('0' + n/100), byte('0' + n/10%10), byte('0' + n%10)})
	}
	return labels
}()

func channelOrdinalLabel(n int) string {
	if uint(n) < uint(len(paddedChannelOrdinals)) {
		return paddedChannelOrdinals[n]
	}
	return strconv.Itoa(n)
}

// channelCardMaxWidth is the widest a channel card's 16:9 thumbnail may grow:
// the 152 DIP grid row less the 2 DIP cell border on each side, the 24 DIP
// title row and the 6 DIP gap above it, at 16:9. A wider cell centers the
// card instead of stretching it.
const channelCardMaxWidth = float32(152-4-24-6) * 16.0 / 9.0

// renderChannelCardGridView renders the APTV 宫格 layout (16:9 thumbnail + corner channel number/group/latency + clean title).
func (a *app) renderChannelCardGridView(c *ui.Context, cfgID string, proj *pagesChannelProjection, prefix string, gs *ui.GridState, selectedID *string, isFavList, allowReorder bool) {
	tk := lobeTokens(c)
	tr := i18n.Translator(a.settings.language)
	cfg := a.findConfigByID(cfgID)
	showGroup := a.settings.showGroup && (cfg == nil || !cfg.HideGroup())
	items := proj.items
	selIdx := proj.indexOf(*selectedID)
	if selIdx < 0 {
		*selectedID = ""
	}

	batchMode := a.batchSelectMode
	pivot := prepareChannelGridBatchPivot(c, "batch-pivot:"+prefix, gs, batchMode)
	itemIDs := proj.itemIDs
	var dragGuard *dragOrderGuard
	if allowReorder {
		dragGuard = dragOrderGuardState(c, "drag-guard:"+prefix+":card")
		dragGuard.setRenderedWithRev(itemIDs, proj.rev)
	}

	gs.Key = func(i int) any { return itemIDs[i] }
	gs.Label = func(i int) string { return items[i].Name() }
	gs.Selected = &selIdx
	sel := a.beginChannelGridSelection(gs, items, isFavList, batchMode)
	if allowReorder {
		gs.Reorder = func(from []int, to int) {
			if !dragGuard.acceptDrop(itemIDs) {
				return
			}
			a.reorderListedItems(cfgID, items, isFavList, from, to)
		}
	} else {
		gs.Reorder = nil
	}

	selectionDirty := false
	var gv ui.Element
	a.withTransparentSelectionTheme(c, true, func(wrapItem func(func())) {
		gv = ui.GridView(c.Key(prefix+"-gridview"), gs, len(items), 208, 152, func(i int) {
			wrapItem(func() {
				ch := items[i]
				eid := itemIDs[i]
				isFav := a.isChannelFavorited(cfg, ch)
				subCount := ch.SubChannelCount()
				probeKey := a.channelProbeCacheKeyCached(cfg, ch, eid)
				activate := func(src ui.Element) {
					if batchMode {
						mods := src.ClickModifiers()
						if mods == 0 {
							mods = c.Modifiers()
						}
						if a.handleChannelBatchClick(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, mods) {
							selectionDirty = true
						}
					} else {
						*selectedID = eid
						gs.Focus(c)
						a.openListedChannel(cfgID, isFavList, ch, items, i)
					}
				}

				// Real APTV two-region card: standalone rounded 16:9 thumbnail card on top,
				// clean floating title + logo strip directly on the page background below.
				// Right-click anywhere on the tile opens the channel context menu.
				// Center the capped 16:9 card in its cell: GridView lets a cell grow
				// well past the card's natural width before it adds a column.
				ui.Column(c).Fill().AlignItems(ui.Center).Children(func() {
					card := ui.Column(c).FillWidth().MaxWidth(channelCardMaxWidth).FillHeight().Gap(6)
					a.registerMarqueeCard(prefix, eid, card)
					card.ContextMenu(func(m *ui.Menu) {
						a.buildChannelMenu(c, m, cfgID, ch, items, i, isFavList)
					})
					card.Children(func() {
						playBtn := ui.ButtonBase(c.Key("play")).
							FillWidth().AspectRatio(16.0 / 9).Shrink(0).Padding(0).Radius(10).Clip().
							Cursor(ui.CursorPointer).Label(tr("播放") + " " + ch.Name())
						switch {
						case batchMode && a.batchSelected[eid]:
							playBtn.Border(1.5, tk.Primary)
						case !batchMode && i == selIdx:
							playBtn.Border(1.5, tk.Primary)
						case playBtn.Pressed():
							playBtn.Border(1, tk.TextTertiary)
						case playBtn.Hovered():
							playBtn.Border(1, tk.Border)
						default:
							playBtn.Border(1, tk.BorderSecondary)
						}
						shownLogo := false
						playBtn.Children(func() {
							ui.Box(c).Fill().Children(func() {
								shownLogo = a.renderChannelThumbnailKeyed(c, cfg, ch, probeKey)
								switch {
								case batchMode && a.batchSelected[eid]:
									ui.Box(c).Absolute().Top(0).Right(0).Bottom(0).Left(0).Background(tk.InfoFillTertiary)
								case playBtn.Pressed():
									ui.Box(c).Absolute().Top(0).Right(0).Bottom(0).Left(0).Background(tk.Text.Alpha(0.08))
								case playBtn.Hovered():
									ui.Box(c).Absolute().Top(0).Right(0).Bottom(0).Left(0).Background(tk.Text.Alpha(0.04))
								}
								// Top-right: resolution + latency badges.
								a.renderCardTopRightBadgesKeyed(c, cfg, ch, probeKey)
								// Bottom-left: 3-digit channel number + optional IPv6 micro-badge.
								ui.Row(c).Absolute().Bottom(6).Left(6).AlignItems(ui.Center).Gap(4).Children(func() {
									ui.Box(c).Padding(1, 5).Radius(tk.BorderRadiusXS).
										Background(ui.Hex("#000000").Alpha(0.58)).Children(func() {
										ui.Text(c, channelOrdinalLabel(i+1)).FontSize(10).Font("monospace").FontWeight(600).TextColor(ui.Hex("#FFFFFF")).SingleLine()
									})
									if a.channelShowsIPv6Badge(ch) {
										ui.Box(c).Padding(1, 5).Radius(tk.BorderRadiusXS).
											Background(ui.RGBA(0, 0, 0, 0.62)).Children(func() {
											ui.Text(c, "IPv6").FontSize(9.5).FontWeight(600).TextColor(ui.Hex("#FFFFFF")).SingleLine()
										})
									}
								})
								// Bottom-right: dark-translucent group pill and route micro-pill, narrow enough
								// to never meet the number and IPv6 badge on the bottom-left of a 208px card.
								if showGroup || subCount > 0 {
									groupMaxW := float32(92)
									if subCount > 0 {
										groupMaxW = 56
									}
									ui.Row(c).Absolute().Bottom(6).Right(6).AlignItems(ui.Center).Gap(4).Children(func() {
										if showGroup {
											ui.Box(c).MaxWidth(groupMaxW).Clip().Padding(1, 6).Radius(tk.BorderRadiusXS).
												Background(ui.RGBA(0, 0, 0, 0.62)).Children(func() {
												ui.Text(c, ch.Group()).FontSize(10).FontWeight(500).TextColor(ui.Hex("#FFFFFF")).SingleLine()
											})
										}
										if subCount > 0 {
											ui.Box(c).Shrink(0).Padding(1, 5).Radius(tk.BorderRadiusXS).
												Background(ui.RGBA(0, 0, 0, 0.62)).Children(func() {
												ui.Text(c, fmt.Sprintf(tr("%d 线路"), subCount+1)).FontSize(10).FontWeight(500).TextColor(ui.Hex("#FFFFFF")).SingleLine()
											})
										}
									})
								}
							})
						})
						if playBtn.Clicked() || playBtn.Shortcut(0, ui.KeyEnter) || playBtn.Shortcut(0, ui.KeySpace) {
							activate(playBtn)
						}

						ui.Row(c).FillWidth().Height(24).AlignItems(ui.Center).Padding(0, 2).Gap(6).Shrink(0).Children(func() {
							if batchMode {
								checked := a.batchSelected[eid]
								cb := choice.Checkbox(c.Key("select"), &checked, "", choice.CheckboxProps{Size: 15}).
									Label(tr("勾选") + " " + ch.Name())
								a.registerMarqueeExclude(prefix, cb)
								if cb.Changed() {
									mods := cb.ClickModifiers()
									if mods == 0 {
										mods = c.Modifiers()
									}
									a.handleChannelBatchCheckbox(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, checked, mods)
									selectionDirty = true
								}
							}
							titleBtn := ui.ButtonBase(c.Key("title")).
								Row().Grow(1).MinWidth(0).FillHeight().AlignItems(ui.Center).Justify(ui.Start).Gap(6).
								Padding(0).Cursor(ui.CursorPointer)
							titleBtn.Children(func() {
								ui.Text(c, ch.Name()).FontSize(13).FontWeight(600).TextColor(tk.TextHeading).SingleLine().Grow(1).MinWidth(0)
								if isFav {
									ui.Icon(c, iconHeart).FontSize(12).TextColor(tk.Error).Shrink(0)
								}
								if !shownLogo {
									a.renderChannelCardLogo(c, cfg, ch, tk)
								}
							})
							if titleBtn.Clicked() || titleBtn.Shortcut(0, ui.KeyEnter) || titleBtn.Shortcut(0, ui.KeySpace) {
								activate(titleBtn)
							}
						})
					})
				})
			})
		}).Grow(1).FillWidth().Padding(14, 18, 20, 18)
	})
	if allowReorder {
		gv.ObserveInput(dragGuard.observe)
	}

	if batchMode && sel != nil && gv.Shortcut(ui.Cmd, ui.KeyA) {
		channelGridSelectAll(sel, gs, len(items))
		selectionDirty = true
	}
	if gv.Changed() {
		gs.Focus(c)
		if selIdx >= 0 && selIdx < len(items) {
			*selectedID = itemIDs[selIdx]
		} else {
			*selectedID = ""
		}
		a.syncChannelBatchGridChange(c, sel, gs, pivot, items, isFavList, selIdx, batchMode)
		if batchMode {
			selectionDirty = true
		}
	}
	if (gv.Submitted() || !batchMode && gv.Focused() && gv.Shortcut(0, ui.KeySpace)) && selIdx >= 0 && selIdx < len(items) {
		if batchMode {
			eid := itemIDs[selIdx]
			a.toggleChannelGridSelection(sel, gs, selIdx, eid)
			if pivot != nil {
				pivot.anchorID = eid
			}
			selectionDirty = true
		} else {
			a.openListedChannel(cfgID, isFavList, items[selIdx], items, selIdx)
		}
	}
	if a.batchSelectMode && selectionDirty {
		a.applyChannelGridSelection(sel, gs, items, isFavList)
	}
}

// renderChannelTwoColListView renders real APTV's 单列表 (2-column wide horizontal cards, thumbnail left,
// clean title + badges right, zero raw URL clutter, click card to play).
func (a *app) renderChannelTwoColListView(c *ui.Context, cfgID string, proj *pagesChannelProjection, prefix string, gs *ui.GridState, selectedID *string, isFavList, allowReorder bool) {
	tk := lobeTokens(c)
	tr := i18n.Translator(a.settings.language)
	cfg := a.findConfigByID(cfgID)
	menuScope := channelActionMenuScope(prefix, "list", cfgID)
	showGroup := a.settings.showGroup && (cfg == nil || !cfg.HideGroup())
	items := proj.items
	selIdx := proj.indexOf(*selectedID)
	if selIdx < 0 {
		*selectedID = ""
	}
	batchMode := a.batchSelectMode
	pivot := prepareChannelGridBatchPivot(c, "batch-pivot:"+prefix, gs, batchMode)
	itemIDs := proj.itemIDs
	var dragGuard *dragOrderGuard
	if allowReorder {
		dragGuard = dragOrderGuardState(c, "drag-guard:"+prefix+":list")
		dragGuard.setRenderedWithRev(itemIDs, proj.rev)
	}

	gs.Key = func(i int) any { return itemIDs[i] }
	gs.Label = func(i int) string { return items[i].Name() }
	gs.Selected = &selIdx
	sel := a.beginChannelGridSelection(gs, items, isFavList, batchMode)
	if allowReorder {
		gs.Reorder = func(from []int, to int) {
			if !dragGuard.acceptDrop(itemIDs) {
				return
			}
			a.reorderListedItems(cfgID, items, isFavList, from, to)
		}
	} else {
		gs.Reorder = nil
	}

	selectionDirty := false
	var gv ui.Element
	a.withTransparentSelectionTheme(c, true, func(wrapItem func(func())) {
		gv = ui.GridView(c.Key(prefix+"-listview"), gs, len(items), 340, 74, func(i int) {
			wrapItem(func() {
				ch := items[i]
				eid := itemIDs[i]
				isFav := a.isChannelFavorited(cfg, ch)
				probeKey := a.channelProbeCacheKeyCached(cfg, ch, eid)

				card := ui.Row(c).Fill().Padding(8, 10).AlignItems(ui.Center).Gap(10).
					Radius(tk.BorderRadius).Background(tk.BgContainer).Border(1, tk.BorderSecondary)
				a.registerMarqueeCard(prefix, eid, card)
				card.ContextMenu(func(m *ui.Menu) {
					a.buildChannelMenu(c, m, cfgID, ch, items, i, isFavList)
				})
				var playArea ui.Element
				card.Children(func() {
					if batchMode {
						checked := a.batchSelected[eid]
						cb := choice.Checkbox(c.Key("select"), &checked, "", choice.CheckboxProps{Size: 15}).
							Label(tr("勾选") + " " + ch.Name())
						a.registerMarqueeExclude(prefix, cb)
						if cb.Changed() {
							mods := cb.ClickModifiers()
							if mods == 0 {
								mods = c.Modifiers()
							}
							a.handleChannelBatchCheckbox(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, checked, mods)
							selectionDirty = true
						}
					}
					playArea = ui.ButtonBase(c.Key("play")).Row().Grow(1).MinWidth(0).Clip().
						AlignItems(ui.Center).Justify(ui.Start).Gap(10).Padding(0).Cursor(ui.CursorPointer).Label(tr("播放") + " " + ch.Name())
					playArea.Children(func() {
						ui.Box(c).Size(94, 54).Radius(tk.BorderRadiusSM).Clip().Shrink(0).
							Background(tk.FillTertiary).Border(1, tk.BorderSecondary).Children(func() {
							a.renderChannelThumbnailKeyed(c, cfg, ch, probeKey)
						})
						ui.Column(c).Grow(1).MinWidth(0).Gap(5).Children(func() {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
								ui.Text(c, ch.Name()).FontSize(13.5).FontWeight(600).TextColor(tk.Text).SingleLine().Grow(1).MinWidth(0)
								if isFav {
									ui.Icon(c, iconHeart).FontSize(12).TextColor(tk.Error).Shrink(0)
								}
							})
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(5).Clip().Children(func() {
								ui.Text(c, channelOrdinalLabel(i+1)).FontSize(10.5).Font("monospace").TextColor(tk.TextDescription).SingleLine().Shrink(0)
								if showGroup {
									lobeTag(c, ch.Group(), "", display.TagFilled).MaxWidth(96).Clip().Shrink(1).MinWidth(0)
								}
								if a.channelShowsIPv6Badge(ch) {
									lobeTag(c, "IPv6", display.TagBlue, display.TagFilled).Shrink(0)
								}
								a.renderResolutionBadgeKeyed(c, cfg, ch, probeKey, false)
								a.renderLatencyBadgeKeyed(c, cfg, ch, probeKey, false)
								if ch.SubChannelCount() > 0 {
									lobeTag(c, fmt.Sprintf(tr("%d 线路"), ch.SubChannelCount()+1), display.TagInfo, display.TagFilled).Shrink(0)
								}
							})
						})
					})
					if playArea.Clicked() || playArea.Shortcut(0, ui.KeyEnter) || playArea.Shortcut(0, ui.KeySpace) {
						if batchMode {
							mods := playArea.ClickModifiers()
							if mods == 0 {
								mods = c.Modifiers()
							}
							if a.handleChannelBatchClick(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, mods) {
								selectionDirty = true
							}
						} else {
							*selectedID = eid
							gs.Focus(c)
							a.openListedChannel(cfgID, isFavList, ch, items, i)
						}
					}
					menuBtn := a.renderChannelActionMenuButton(c, menuScope+eid, cfgID, ch, items, i, isFavList)
					a.registerMarqueeExclude(prefix, menuBtn)
				})
				switch {
				case batchMode && a.batchSelected[eid]:
					card.Background(tk.InfoFillTertiary).Border(1.5, tk.Primary)
				case !batchMode && i == selIdx:
					card.Border(1.5, tk.Primary)
					if playArea.Pressed() {
						card.Background(tk.FillSecondary)
					} else if card.Hovered() {
						card.Background(tk.FillTertiary)
					}
				case playArea.Pressed():
					card.Background(tk.FillSecondary)
				case card.Hovered():
					card.Background(tk.FillTertiary)
				}
			})
		}).Grow(1).FillWidth().Padding(14, 18, 20, 18)
	})
	if allowReorder {
		gv.ObserveInput(dragGuard.observe)
	}

	if batchMode && sel != nil && gv.Shortcut(ui.Cmd, ui.KeyA) {
		channelGridSelectAll(sel, gs, len(items))
		selectionDirty = true
	}
	if gv.Changed() {
		gs.Focus(c)
		if selIdx >= 0 && selIdx < len(items) {
			*selectedID = itemIDs[selIdx]
		} else {
			*selectedID = ""
		}
		a.syncChannelBatchGridChange(c, sel, gs, pivot, items, isFavList, selIdx, batchMode)
		if batchMode {
			selectionDirty = true
		}
	}
	if (gv.Submitted() || !batchMode && gv.Focused() && gv.Shortcut(0, ui.KeySpace)) && selIdx >= 0 && selIdx < len(items) {
		if batchMode {
			eid := itemIDs[selIdx]
			a.toggleChannelGridSelection(sel, gs, selIdx, eid)
			if pivot != nil {
				pivot.anchorID = eid
			}
			selectionDirty = true
		} else {
			a.openListedChannel(cfgID, isFavList, items[selIdx], items, selIdx)
		}
	}
	if a.batchSelectMode && selectionDirty {
		a.applyChannelGridSelection(sel, gs, items, isFavList)
	}
}

func (a *app) renderChannelSimpleGridView(c *ui.Context, cfgID string, proj *pagesChannelProjection, prefix string, gs *ui.GridState, selectedID *string, isFavList, allowReorder bool) {
	tk := lobeTokens(c)
	tr := i18n.Translator(a.settings.language)
	cfg := a.findConfigByID(cfgID)
	menuScope := channelActionMenuScope(prefix, "simple", cfgID)
	showGroup := a.settings.showGroup && (cfg == nil || !cfg.HideGroup())
	items := proj.items
	selIdx := proj.indexOf(*selectedID)
	if selIdx < 0 {
		*selectedID = ""
	}
	batchMode := a.batchSelectMode
	pivot := prepareChannelGridBatchPivot(c, "batch-pivot:"+prefix, gs, batchMode)
	itemIDs := proj.itemIDs
	var dragGuard *dragOrderGuard
	if allowReorder {
		dragGuard = dragOrderGuardState(c, "drag-guard:"+prefix+":simple")
		dragGuard.setRenderedWithRev(itemIDs, proj.rev)
	}

	gs.Key = func(i int) any { return itemIDs[i] }
	gs.Label = func(i int) string { return items[i].Name() }
	gs.Selected = &selIdx
	sel := a.beginChannelGridSelection(gs, items, isFavList, batchMode)
	if allowReorder {
		gs.Reorder = func(from []int, to int) {
			if !dragGuard.acceptDrop(itemIDs) {
				return
			}
			a.reorderListedItems(cfgID, items, isFavList, from, to)
		}
	} else {
		gs.Reorder = nil
	}

	selectionDirty := false
	var gv ui.Element
	a.withTransparentSelectionTheme(c, true, func(wrapItem func(func())) {
		gv = ui.GridView(c.Key(prefix+"-simpleview"), gs, len(items), 236, 46, func(i int) {
			wrapItem(func() {
				ch := items[i]
				eid := itemIDs[i]
				isFav := a.isChannelFavorited(cfg, ch)
				probeKey := a.channelProbeCacheKeyCached(cfg, ch, eid)
				if a.isLiveUI() && !a.previewPaused && !a.isActivePlaybackBlockingBackgroundPreview() && a.settings.showDelay && (cfg == nil || !cfg.HideDelay) {
					a.requestChannelLatencyOnlyKeyed(cfg, ch, probeKey, false)
				}
				row := ui.Row(c).Fill().Padding(0, 8, 0, 10).AlignItems(ui.Center).Gap(6).
					Radius(tk.BorderRadius).Background(tk.BgContainer).Border(1, tk.BorderSecondary)
				a.registerMarqueeCard(prefix, eid, row)
				row.ContextMenu(func(m *ui.Menu) {
					a.buildChannelMenu(c, m, cfgID, ch, items, i, isFavList)
				})
				var playBtn ui.Element
				row.Children(func() {
					if batchMode {
						checked := a.batchSelected[eid]
						cb := choice.Checkbox(c.Key("select"), &checked, "", choice.CheckboxProps{Size: 15}).
							Label(tr("勾选") + " " + ch.Name())
						a.registerMarqueeExclude(prefix, cb)
						if cb.Changed() {
							mods := cb.ClickModifiers()
							if mods == 0 {
								mods = c.Modifiers()
							}
							a.handleChannelBatchCheckbox(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, checked, mods)
							selectionDirty = true
						}
					}
					playBtn = ui.ButtonBase(c.Key("play")).Row().
						Grow(1).MinWidth(0).Clip().AlignItems(ui.Center).Justify(ui.Start).Gap(6).
						Padding(4, 2).Cursor(ui.CursorPointer).Label(tr("播放") + " " + ch.Name())
					playBtn.Children(func() {
						ui.Text(c, ch.Name()).FontSize(13).FontWeight(500).TextColor(tk.Text).SingleLine().Grow(1).MinWidth(0)
						if showGroup {
							ui.Text(c, ch.Group()).FontSize(11).TextColor(tk.TextDescription).SingleLine().MaxWidth(64).Clip().Shrink(1).MinWidth(0)
						}
						if a.channelShowsIPv6Badge(ch) {
							lobeTag(c, "IPv6", display.TagBlue, display.TagFilled).Shrink(0)
						}
						a.renderResolutionBadgeKeyed(c, cfg, ch, probeKey, false)
						a.renderLatencyBadgeKeyed(c, cfg, ch, probeKey, false)
						if isFav {
							ui.Icon(c, iconHeart).FontSize(12).TextColor(tk.Error).Shrink(0)
						}
					})
					if playBtn.Clicked() || playBtn.Shortcut(0, ui.KeyEnter) || playBtn.Shortcut(0, ui.KeySpace) {
						if batchMode {
							mods := playBtn.ClickModifiers()
							if mods == 0 {
								mods = c.Modifiers()
							}
							if a.handleChannelBatchClick(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, mods) {
								selectionDirty = true
							}
						} else {
							*selectedID = eid
							gs.Focus(c)
							a.openListedChannel(cfgID, isFavList, ch, items, i)
						}
					}
					menuBtn := a.renderChannelActionMenuButton(c, menuScope+eid, cfgID, ch, items, i, isFavList)
					a.registerMarqueeExclude(prefix, menuBtn)
				})
				switch {
				case batchMode && a.batchSelected[eid]:
					row.Background(tk.InfoFillTertiary).Border(1.5, tk.Primary)
				case !batchMode && i == selIdx:
					row.Border(1.5, tk.Primary)
					if playBtn.Pressed() {
						row.Background(tk.FillSecondary)
					} else if row.Hovered() {
						row.Background(tk.FillTertiary)
					}
				case playBtn.Pressed():
					row.Background(tk.FillSecondary)
				case row.Hovered():
					row.Background(tk.FillTertiary)
				}
			})
		}).Grow(1).FillWidth().Padding(14, 18, 20, 18)
	})
	if allowReorder {
		gv.ObserveInput(dragGuard.observe)
	}

	if batchMode && sel != nil && gv.Shortcut(ui.Cmd, ui.KeyA) {
		channelGridSelectAll(sel, gs, len(items))
		selectionDirty = true
	}
	if gv.Changed() {
		gs.Focus(c)
		if selIdx >= 0 && selIdx < len(items) {
			*selectedID = itemIDs[selIdx]
		} else {
			*selectedID = ""
		}
		a.syncChannelBatchGridChange(c, sel, gs, pivot, items, isFavList, selIdx, batchMode)
		if batchMode {
			selectionDirty = true
		}
	}
	if (gv.Submitted() || !batchMode && gv.Focused() && gv.Shortcut(0, ui.KeySpace)) && selIdx >= 0 && selIdx < len(items) {
		if batchMode {
			eid := itemIDs[selIdx]
			a.toggleChannelGridSelection(sel, gs, selIdx, eid)
			if pivot != nil {
				pivot.anchorID = eid
			}
			selectionDirty = true
		} else {
			a.openListedChannel(cfgID, isFavList, items[selIdx], items, selIdx)
		}
	}
	if a.batchSelectMode && selectionDirty {
		a.applyChannelGridSelection(sel, gs, items, isFavList)
	}
}

func configTypeIcon(t model.ConfigType) *ui.SVG {
	switch t {
	case model.ConfigTypeRemote:
		return lucide.Globe()
	case model.ConfigTypeLocal:
		return lucide.FolderOpen()
	case model.ConfigTypeMerge:
		return lucide.Layers()
	case model.ConfigTypeXtream, model.ConfigTypeStalker:
		return lucide.Server()
	default:
		return lucide.Radio()
	}
}

// These locales have add-config action translations but lack standalone type labels
// in the shared dictionary.
var configTypeBadgeLabels = map[i18n.Lang]struct {
	remote, local, blank, merge string
}{
	i18n.LangAr: {"تكوين اشتراك", "تكوين محلي", "تكوين فارغ", "تكوين مجمّع"},
	i18n.LangDe: {"Abonnementkonfiguration", "Lokale Konfiguration", "Leere Konfiguration", "Aggregierte Konfiguration"},
	i18n.LangEs: {"Configuración de suscripción", "Configuración local", "Configuración vacía", "Configuración agregada"},
	i18n.LangJa: {"サブスクリプション構成", "ローカル構成", "空の構成", "集約構成"},
	i18n.LangPt: {"Configuração de assinatura", "Configuração local", "Configuração em branco", "Configuração agregada"},
	i18n.LangRu: {"Конфигурация подписки", "Локальная конфигурация", "Пустая конфигурация", "Агрегированная конфигурация"},
	i18n.LangTh: {"คอนฟิกการสมัครสมาชิก", "คอนฟิกในเครื่อง", "คอนฟิกว่าง", "คอนฟิกรวม"},
	i18n.LangTr: {"Abonelik yapılandırması", "Yerel yapılandırma", "Boş yapılandırma", "Birleşik yapılandırma"},
	i18n.LangVi: {"Cấu hình đăng ký", "Cấu hình cục bộ", "Cấu hình trống", "Cấu hình tổng hợp"},
}

// localizedConfigTypeLabel returns the Configs page's type badge in the active language.
func (a *app) localizedConfigTypeLabel(t model.ConfigType) string {
	lang := i18n.ResolveLanguage(a.settings.language)
	if labels, ok := configTypeBadgeLabels[lang]; ok {
		switch t {
		case model.ConfigTypeRemote:
			return labels.remote
		case model.ConfigTypeLocal:
			return labels.local
		case model.ConfigTypeBlank:
			return labels.blank
		case model.ConfigTypeMerge:
			return labels.merge
		}
	}
	switch t {
	case model.ConfigTypeRemote:
		return i18n.TForLang(lang, "订阅配置")
	case model.ConfigTypeLocal:
		return i18n.TForLang(lang, "本地配置")
	case model.ConfigTypeBlank:
		return i18n.TForLang(lang, "空白配置")
	case model.ConfigTypeMerge:
		return i18n.TForLang(lang, "聚合配置")
	case model.ConfigTypeLike:
		return i18n.TForLang(lang, "收藏")
	default:
		return i18n.TForLang(lang, t.DisplayName())
	}
}

type pagesConfigsProjection struct {
	generation    uint64
	query         string
	showArchived  bool
	configs       []*model.Config
	ids           []string
	index         map[string]int
	archivedCount int
	rev           uint64
}

func (a *app) configsPageProjection() *pagesConfigsProjection {
	extra := a.pagesExtra()
	cached := &extra.configsProj
	if cached.rev != 0 && cached.generation == a.configsViewRev &&
		cached.query == a.cfgSearchQuery && cached.showArchived == a.showArchivedConfigs {
		return cached
	}

	query := normalizedChannelQuery(a.cfgSearchQuery)
	extra.projRev++
	next := pagesConfigsProjection{
		generation: a.configsViewRev, query: a.cfgSearchQuery,
		showArchived: a.showArchivedConfigs, rev: extra.projRev,
		index: make(map[string]int),
	}
	for _, cfg := range a.configs {
		if cfg.Archive {
			next.archivedCount++
		}
		if !configMatchesPage(cfg, next.showArchived, query) {
			continue
		}
		if _, exists := next.index[cfg.ID]; !exists {
			next.index[cfg.ID] = len(next.configs)
		}
		next.configs = append(next.configs, cfg)
		next.ids = append(next.ids, cfg.ID)
	}
	// Callbacks and the drag guard retain the immutable slices from their build.
	*cached = next
	return cached
}

func (a *app) renderConfigsPage(c *ui.Context) {
	tk := lobeTokens(c)
	tr := i18n.Translator(a.settings.language)
	proj := a.configsPageProjection()
	visible, visibleIDs, visibleIndex := proj.configs, proj.ids, proj.index
	archivedCount, visibleRev := proj.archivedCount, proj.rev

	// The toolbar and list are siblings, so both share window-level batch shortcuts.
	if a.configsEditMode {
		c.OnWindowShortcut(0, ui.KeyEscape, func() {
			if c.ShortcutRepeated() {
				return
			}
			if a.pageModalOpen() {
				return
			}
			a.configsEditMode = false
			clear(a.configsEditSelected)
			a.configsBatchDeleteIDs = nil
			a.configsBatchDeleteTargets = nil
		})
		if !c.FocusTakesText() {
			c.OnWindowShortcut(ui.Cmd, ui.KeyA, func() {
				if a.pageModalOpen() {
					return
				}
				if a.configsEditSelected == nil {
					a.configsEditSelected = make(map[string]bool)
				}
				for _, id := range visibleIDs {
					a.configsEditSelected[id] = true
				}
			})
		}
	}

	// Safe confirmation dialog for batch delete in Edit mode: operates ONLY on the captured visible
	// IDs, and the dialog is only built while it is open, so a closed one never claims a key.
	if a.configsBatchDeleteOpen {
		a.renderDestructiveConfirm(c, "modal-batch-delete-cfgs", &a.configsBatchDeleteOpen,
			tr("删除选中配置？"),
			fmt.Sprintf(tr("删除后无法恢复，确定删除选中的 %d 项配置吗？"), len(a.configsBatchDeleteIDs)),
			tr("确认删除"),
			func() {
				idsToDelete := slices.Clone(a.configsBatchDeleteIDs)
				a.deleteConfirmedConfigs(idsToDelete, a.configsBatchDeleteTargets)
			})
		if !a.configsBatchDeleteOpen {
			a.configsBatchDeleteIDs = nil
			a.configsBatchDeleteTargets = nil
		}
	}

	if len(a.configs) == 0 {
		a.renderEmptyCentered(c, func() {
			ui.Text(c, tr("请点击右上角添加按钮添加配置")).FontSize(15).FontWeight(600).TextColor(tk.TextHeading).TextAlign(ui.Center)
			if action.Button(c.Key("cfg-sync-tutorial"), tr("查看配置同步教程"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).TextColor(tk.Info).Clicked() {
				a.guideModalTitle = tr("配置导入与同步教程")
				a.guideModalOpen = true
			}
		})
		return
	}

	ui.Column(c.Key("configs-body-col")).Grow(1).FillWidth().MinHeight(0).Children(func() {
		if archivedCount > 0 {
			ui.Row(c).FillWidth().Padding(12, 20, 0, 20).Justify(ui.End).Children(func() {
				lbl := fmt.Sprintf(tr("显示已归档 (%d)"), archivedCount)
				if a.showArchivedConfigs {
					lbl = tr("隐藏已归档")
				}
				if action.Button(c.Key("toggle-archived"), lbl, action.ButtonProps{
					Variant: action.Filled,
					Size:    theme.Small,
				}).Clicked() {
					a.showArchivedConfigs = !a.showArchivedConfigs
					if !a.showArchivedConfigs && len(a.configsEditSelected) > 0 {
						for _, cfg := range a.configs {
							if cfg.Archive {
								delete(a.configsEditSelected, cfg.ID)
							}
						}
					}
				}
			})
		}

		if len(visible) == 0 {
			emptyMsg := tr("未找到匹配的配置")
			if strings.TrimSpace(a.cfgSearchQuery) == "" && archivedCount > 0 && !a.showArchivedConfigs {
				emptyMsg = tr("所有配置均已归档")
			}
			ui.Column(c).FillWidth().Padding(80, 20).Center().Children(func() {
				ui.Text(c, emptyMsg).FontSize(14).TextColor(tk.TextDescription)
			})
			return
		}

		// A List keeps the page's place and lets a config row be dragged to another place;
		// rows keep their state with the config id, so a drag or a refresh leaves them where
		// the page shows them.
		dragGuard := dragOrderGuardState(c, "drag-guard:configs")
		dragGuard.setRenderedWithRev(visibleIDs, visibleRev)
		extra := a.pagesExtra()
		ls := ui.Local(c.Root(), "configs-list-state", func() ui.ListState { return ui.ListState{} })
		ls.Key = func(i int) any { return visible[i].ID }
		ls.Label = func(i int) string { return visible[i].DisplayTitle() }
		selIdx := -1
		if a.configsEditMode {
			if extra.configsSelectedID != "" {
				if i, ok := visibleIndex[extra.configsSelectedID]; ok {
					selIdx = i
				}
			}
			if selIdx < 0 && extra.configsSelectedID != "" {
				extra.configsSelectedID = ""
			}
		} else {
			// Normal mode: the list selection mirrors the active config, so a single click on
			// any other config card switches to it. Recomputing that every frame used to undo
			// keyboard navigation: arrowing onto an archived row keeps it chosen on purpose
			// (the row is shown, it just cannot be applied), and on the next frame the mirror
			// snapped the highlight back to the active config, so Down could never get past an
			// archived row sitting between two normal ones (BUG-174). The row choice therefore
			// survives while it still names a visible row, and follows the active config again
			// when that one moved from outside the list.
			if extra.configsSelectedID != "" && extra.configsSelectedActiveCfg == a.activeConfigID {
				if i, ok := visibleIndex[extra.configsSelectedID]; ok && visible[i].Archive {
					selIdx = i
				}
			}
			if selIdx < 0 {
				extra.configsSelectedID = ""
				if a.activeConfigID != "" {
					if i, ok := visibleIndex[a.activeConfigID]; ok && !visible[i].Archive {
						selIdx = i
						extra.configsSelectedID = visible[i].ID
					}
				}
			}
			extra.configsSelectedActiveCfg = a.activeConfigID
		}
		ls.Selected = &selIdx
		ls.Reorder = func(from []int, to int) {
			if !dragGuard.acceptDrop(visibleIDs) {
				return
			}
			a.reorderListedConfigs(visible, from, to)
		}
		trailingActionHandled := false
		var lv ui.Element
		a.withTransparentSelectionTheme(c, false, func(wrapItem func(func())) {
			lv = ui.List(c.Key("configs-list"), ls, len(visible), func(i int) {
				wrapItem(func() {
					cfg := visible[i]
					active := cfg.ID == a.activeConfigID && !cfg.Archive
					canRefresh := isConfigRefreshable(cfg)
					canWrite := isConfigWritable(cfg)
					hasEPG := strings.TrimSpace(cfg.EPGURL) != "" || len(cfg.URLTvgs) > 0 || cfg.Type == model.ConfigTypeXtream
					cfgChecked := a.configsEditMode && a.configsEditSelected[cfg.ID]

					card := layout.Block(c.Key("cfg-manage-"+cfg.ID), layout.BlockProps{
						Variant: layout.BlockOutlined,
					}).FillWidth().MinHeight(68).Radius(tk.BorderRadiusLG).Padding(13, 16)
					switch {
					case cfgChecked:
						card.Background(tk.InfoFillTertiary).Border(1.5, tk.Info)
					case active && !a.configsEditMode:
						card.Border(1.5, tk.Info)
						if card.Hovered() {
							card.Background(tk.InfoBgHover)
						} else {
							card.Background(tk.InfoBg)
						}
					case card.Hovered():
						card.Background(tk.FillQuaternary).Border(1, tk.Border)
					}
					if !a.configsEditMode && !cfg.Archive && !active {
						card.Cursor(ui.CursorPointer).Tooltip(tr("应用配置"))
					}
					buildCfgMenu := func(m *ui.Menu) {
						if !active && !cfg.Archive && m.Item(tr("应用配置")).Chosen() {
							_ = a.selectConfig(cfg.ID)
						}
						if m.Item(tr("编辑配置")).Chosen() {
							a.openEditConfigModal(cfg)
						}
						if !cfg.Archive && m.Item(tr("刷新配置")).Chosen() {
							if canRefresh {
								a.refreshConfigInScopeAsync(cfg, configLoadForTarget)
							} else {
								a.refreshLocalConfigAssets(cfg)
							}
						}
						if m.Item(tr("分类管理...")).Chosen() {
							a.openCategoryManageModal(cfg)
						}
						if canWrite {
							m.Separator()
							if m.Item(tr("添加单个频道")).Chosen() {
								a.openAddChannelModalTab(cfg.ID, 0)
							}
							if m.Item(tr("添加多个频道")).Chosen() {
								a.openAddChannelModalTab(cfg.ID, 1)
							}
							if m.Item(tr("添加融合频道")).Chosen() {
								a.openAddChannelModalTab(cfg.ID, 2)
							}
						}
						m.Separator()
						if cfg.RemoteURL != "" && m.Item(tr("拷贝链接")).Chosen() {
							a.copyToClipboard(c, cfg.RemoteURL, "已拷贝配置链接")
						}
						switch cfg.Type {
						case model.ConfigTypeRemote, model.ConfigTypeXtream, model.ConfigTypeStalker, model.ConfigTypeBlank:
							if m.Item(tr("生成分享链接...")).Chosen() {
								a.openShareConfigDeepLink(cfg)
							}
						}
						if m.Item(tr("导出 M3U")).Chosen() {
							a.exportConfigM3UAsync(cfg)
						}
						m.Separator()
						if m.Item(tr("上移")).Disabled(a.configMoveTarget(cfg.ID, -1) < 0).Chosen() {
							a.moveConfigOrder(cfg.ID, -1)
						}
						if m.Item(tr("下移")).Disabled(a.configMoveTarget(cfg.ID, 1) < 0).Chosen() {
							a.moveConfigOrder(cfg.ID, 1)
						}
						archLbl := tr("归档")
						if cfg.Archive {
							archLbl = tr("移出归档")
						}
						if m.Item(archLbl).Chosen() {
							_ = a.toggleArchiveConfig(cfg)
						}
						m.Separator()
						if m.Item(tr("删除")).Chosen() {
							a.requestDeleteConfig(cfg)
						}
					}
					card.ContextMenu(buildCfgMenu)

					renderCfgInfo := func() {
						iconBg := tk.FillTertiary
						iconColor := tk.TextSecondary
						switch {
						case cfg.Invalid:
							iconBg = tk.ErrorFillTertiary
							iconColor = tk.Error
						case active:
							iconBg = tk.InfoFillTertiary
							iconColor = tk.Info
						}
						ui.Box(c).Size(36, 36).Radius(tk.BorderRadius).Center().Shrink(0).
							Background(iconBg).
							Children(func() {
								ui.Icon(c, configTypeIcon(cfg.Type)).FontSize(16).TextColor(iconColor)
							})

						ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
							ui.Row(c).FillWidth().Clip().AlignItems(ui.Center).Gap(7).Children(func() {
								ui.Text(c, cfg.DisplayTitle()).FontSize(14).FontWeight(600).TextColor(tk.TextHeading).SingleLine().Shrink(1).MinWidth(0)
								if a.configsEditMode {
									ui.Text(c, fmt.Sprintf("#%d", i+1)).FontSize(11).Font("monospace").TextColor(tk.TextQuaternary).SingleLine().Shrink(0)
								}
								if cfg.Invalid {
									lobeTag(c, tr("已失效"), display.TagError, display.TagFilled).Shrink(0)
								}
								if cfg.Archive {
									lobeTag(c, tr("已归档"), display.TagGray, display.TagOutlined).Shrink(0)
								}
								if hasEPG {
									lobeTag(c, "EPG", "", display.TagFilled).Shrink(0)
								}
							})

							stats := strings.ReplaceAll(
								fmt.Sprintf(tr("%d 个频道  ·  %d 个分组"), cfg.ChannelCount, len(cfg.CategoryList)),
								"  ·  ", " · ",
							)
							if len(cfg.BanCategoryList) > 0 {
								stats += fmt.Sprintf(tr("（隐藏 %d）"), len(cfg.BanCategoryList))
							}
							meta := a.localizedConfigTypeLabel(cfg.Type) + " · " + stats
							if cfg.ExpDate != "" {
								meta += strings.ReplaceAll(tr("  ·  到期 "), "  ·  ", " · ") + cfg.ExpDate
							}
							if !cfg.UpdatedAt.IsZero() {
								meta += " · " + cfg.UpdatedAt.Format("01-02 15:04")
							}
							ui.Text(c, meta).FontSize(12).TextColor(tk.TextDescription).SingleLine().MinWidth(0).Shrink(1)
						})
					}

					card.Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
							if a.configsEditMode {
								if a.configsEditSelected == nil {
									a.configsEditSelected = make(map[string]bool)
								}
								sel := a.configsEditSelected[cfg.ID]
								cb := choice.Checkbox(c.Key("cfg-esel-"+cfg.ID), &sel, "", choice.CheckboxProps{Size: 16}).
									Label(tr("勾选") + " " + cfg.DisplayTitle())
								if cb.Changed() {
									extra.configsSelectedID = cfg.ID
									ls.Focus(c)
									if sel {
										a.configsEditSelected[cfg.ID] = true
									} else {
										delete(a.configsEditSelected, cfg.ID)
									}
								}
								toggleBtn := ui.ButtonBase(c.Key("cfg-etoggle-" + cfg.ID)).
									Row().Grow(1).MinWidth(0).AlignItems(ui.Center).Justify(ui.Start).Gap(12).
									Padding(0).Cursor(ui.CursorPointer)
								toggleBtn.Children(renderCfgInfo)
								if toggleBtn.Clicked() || toggleBtn.Shortcut(0, ui.KeyEnter) || toggleBtn.Shortcut(0, ui.KeySpace) {
									if a.configsEditSelected[cfg.ID] {
										delete(a.configsEditSelected, cfg.ID)
									} else {
										a.configsEditSelected[cfg.ID] = true
									}
									extra.configsSelectedID = cfg.ID
									ls.Focus(c)
								}
							} else {
								renderCfgInfo()
							}

							// Right-side cohesive actions: edit controls in edit mode, or active checkmark +
							// quiet icon actions in normal mode (clicking the card itself switches configs).
							ui.Row(c).AlignItems(ui.Center).Gap(4).Shrink(0).Children(func() {
								if a.configsEditMode {
									if lobeActionIcon(c.Key("up-"+cfg.ID), lucide.ChevronUp(), tr("上移"), false, a.configMoveTarget(cfg.ID, -1) < 0) {
										a.moveConfigOrder(cfg.ID, -1)
									}
									if lobeActionIcon(c.Key("down-"+cfg.ID), lucide.ChevronDown(), tr("下移"), false, a.configMoveTarget(cfg.ID, 1) < 0) {
										a.moveConfigOrder(cfg.ID, 1)
									}
									if action.Button(c.Key("edit-"+cfg.ID), tr("编辑"), action.ButtonProps{
										Variant: action.Filled,
										Size:    theme.Small,
									}).Clicked() {
										a.openEditConfigModal(cfg)
									}
								} else {
									if !cfg.Archive {
										refreshBtn := action.ActionIcon(c.Key("cfg-refresh-"+cfg.ID), lucide.RefreshCw(), action.ActionIconProps{
											Variant:   action.ActionIconBorderless,
											BlockSize: 28,
											GlyphSize: 14,
											Title:     tr("刷新配置"),
										})
										if refreshBtn.Pressed() || refreshBtn.Clicked() {
											trailingActionHandled = true
										}
										if refreshBtn.Clicked() {
											if canRefresh {
												a.refreshConfigInScopeAsync(cfg, configLoadForTarget)
											} else {
												a.refreshLocalConfigAssets(cfg)
											}
										}
									}
									editBtn := action.ActionIcon(c.Key("cfg-edit-"+cfg.ID), lucide.Pencil(), action.ActionIconProps{
										Variant:   action.ActionIconBorderless,
										BlockSize: 28,
										GlyphSize: 14,
										Title:     tr("编辑配置"),
									})
									if editBtn.Pressed() || editBtn.Clicked() {
										trailingActionHandled = true
									}
									if editBtn.Clicked() {
										a.openEditConfigModal(cfg)
									}
									moreBtn := action.ActionIcon(c.Key("cfg-more-"+cfg.ID), lucide.Ellipsis(), action.ActionIconProps{
										Variant:   action.ActionIconBorderless,
										BlockSize: 28,
										GlyphSize: 15,
										Title:     tr("配置操作：") + cfg.DisplayTitle(),
									})
									if moreBtn.Pressed() || moreBtn.Clicked() {
										trailingActionHandled = true
									}
									moreBtn.Menu(buildCfgMenu)
								}
							})
						})
					})
				})
			}).Grow(1).FillWidth().Padding(listPadTop(archivedCount), 22, 24, 22).Gap(10)
		})
		lv.ObserveInput(dragGuard.observe)
		if lv.Changed() {
			if selIdx >= 0 && selIdx < len(visible) {
				cfg := visible[selIdx]
				extra.configsSelectedID = cfg.ID
				if !a.configsEditMode && !trailingActionHandled && !cfg.Archive && cfg.ID != a.activeConfigID {
					_ = a.selectConfig(cfg.ID)
				}
			} else {
				extra.configsSelectedID = ""
			}
		}
		if (lv.Submitted() || a.configsEditMode && lv.Focused() && lv.Shortcut(0, ui.KeySpace)) && selIdx >= 0 && selIdx < len(visible) {
			// Enter or a double click on the chosen row does what a double click on its card does:
			// apply it, or tick it while the page edits several configs at once.
			cfg := visible[selIdx]
			if a.configsEditMode {
				if a.configsEditSelected == nil {
					a.configsEditSelected = make(map[string]bool)
				}
				if a.configsEditSelected[cfg.ID] {
					delete(a.configsEditSelected, cfg.ID)
				} else {
					a.configsEditSelected[cfg.ID] = true
				}
			} else if !cfg.Archive && cfg.ID != a.activeConfigID {
				_ = a.selectConfig(cfg.ID)
			}
		}
	})
}

// refreshLocalConfigAssets is the 刷新配置 action for local and blank configs, which have
// no upstream playlist to re-fetch. It refreshes what the config can actually refresh:
// its preview thumbnails and latency probes, plus the active EPG when it is the applied
// config. Every step used to be a silent no-op (a lazily listed config carried no
// channels, and thumbnail invalidation is gated on AutoRefreshPreview, off by default)
// while the notice claimed success unconditionally (BUG-173).
func (a *app) refreshLocalConfigAssets(cfg *model.Config) {
	if cfg == nil || cfg.Archive {
		return
	}
	if a.loadConfigChannelsAsync([]*model.Config{cfg}, configLoadForTarget, func(current bool, err error) {
		if !current {
			return
		}
		if err != nil {
			a.setNoticeFor(winScopeMain, a.locText("刷新失败：读取配置失败：")+err.Error(), true)
			return
		}
		a.refreshLoadedLocalConfigAssets(cfg)
	}) {
		return
	}
	// A config listed from the store holds a metadata-only summary: hydrate it, or the
	// channel loop below sees none and reports an empty config that is not empty.
	if err := a.ensureConfigChannelsLoadedErr(cfg.ID); err != nil {
		a.setNoticeFor(winScopeMain, a.locText("刷新失败：读取配置失败：")+err.Error(), true)
		return
	}
	a.refreshLoadedLocalConfigAssets(cfg)
}

func (a *app) refreshLoadedLocalConfigAssets(cfg *model.Config) {
	a.previewPaused = false
	hasChannels := len(cfg.Channels) > 0
	wantPreviews := hasChannels && !cfg.NoPreview && a.settings.showPreview
	wantLatency := hasChannels && !cfg.HideDelay && a.settings.showDelay
	if wantPreviews || wantLatency {
		a.forceChannelProbes(cfg, wantPreviews, wantLatency)
	}
	if cfg.ID == a.activeConfigID {
		_ = a.refreshActiveEPGOnForeground()
	}
	switch {
	case !hasChannels:
		a.setNoticeFor(winScopeMain, a.locText("当前配置暂无频道"), false)
	case cfg.NoPreview:
		a.setNoticeFor(winScopeMain, a.locText("当前配置已关闭预览图"), false)
	case a.settings.showPreview:
		a.setNoticeFor(winScopeMain, a.locText("已刷新频道预览图"), false)
	default:
		a.setNoticeFor(winScopeMain, a.locText("已在设置中关闭预览图"), false)
	}
}

// clearSearchCaches cancels any in-flight global search and releases its
// snapshots and projections. When keepActiveLowered is true, only inactive
// configs' lowered channel indexes are dropped; when false (memory pressure),
// all lowered indexes are evicted.
func (a *app) clearSearchCaches(keepActiveLowered bool) {
	if a == nil {
		return
	}
	extra := a.pagesExtra()
	if extra.searchCancel != nil {
		extra.searchCancel()
		extra.searchCancel = nil
	}
	extra.searchCatalog = nil
	extra.searchProj = pagesSearchProjection{}
	a.searchStripLimit = nil
	if len(extra.loweredChannels) > 0 {
		if keepActiveLowered && a.activeConfigID != "" {
			for id := range extra.loweredChannels {
				if id != a.activeConfigID {
					delete(extra.loweredChannels, id)
				}
			}
		} else {
			clear(extra.loweredChannels)
		}
	}
}

// forceChannelProbes re-captures the previews and re-measures the latency of every
// channel in cfg, bypassing the cfg.AutoRefreshPreview / previewPaused gates the
// per-frame render path applies. Only cfg's own keys are invalidated (preserving
// other configs' thumbnails and latencies); preview keys are handed to
// requestChannelProbeKeyed through pagesExtra().manualPreviewKeys (BUG-173).
func (a *app) forceChannelProbes(cfg *model.Config, wantPreviews, wantLatency bool) {
	if cfg == nil || a.previewMgr == nil || (!wantPreviews && !wantLatency) {
		return
	}
	if len(cfg.Channels) == 0 {
		return
	}
	target := a.beginManualPreviewRefresh(cfg)
	cfgSnap := shallowCloneConfig(cfg)
	keyCalc := a.snapshotProbeApp()
	mgr := keyCalc.previewMgr
	netSig := target.netSig
	ctx := a.baseContext()
	scan := func() {
		keys := make([]string, 0, len(cfgSnap.Channels))
		for _, ch := range cfgSnap.Channels {
			if ctx.Err() != nil {
				return
			}
			if k := keyCalc.channelProbeCacheKey(cfgSnap, ch); k != "" {
				keys = append(keys, k)
			}
		}
		if ctx.Err() != nil || len(keys) == 0 {
			return
		}
		var invalidate func()
		var armedKeys []string
		if wantPreviews {
			invalidate = mgr.PrepareThumbnailInvalidation(keys)
			if ctx.Err() != nil {
				return
			}
			// Uncached channels request captures normally. Limit the explicit
			// recapture set for subscription refreshes.
			const maxManualPreviewKeys = 2048
			armedKeys = mgr.CachedThumbnailKeys(keys, maxManualPreviewKeys)
		}
		var latencyKeys []string
		if wantLatency {
			latencyKeys = keys
		}
		a.dispatchTo(winScopeMain, func() {
			if ctx.Err() != nil || a.previewPaused || a.pagesProbeNetSignature() != netSig ||
				cfg.NoPreview != cfgSnap.NoPreview || len(cfg.Channels) != len(cfgSnap.Channels) ||
				!a.applyManualPreviewInvalidation(target, mgr, invalidate, latencyKeys) {
				return
			}
			if wantPreviews {
				a.armManualPreviewKeys(target, armedKeys)
			}
			if a.settings.showPreview || a.settings.showDelay {
				a.invalidateOtherWindows()
			}
		})
	}
	if a.hasDispatcher() && a.store != nil && !a.store.IsInMemory() {
		done := a.beginShutdownWorker()
		go func() {
			defer done()
			scan()
		}()
	} else {
		scan()
	}
}

// snapshotProbeApp copies the settings and proxies channelProbeCacheKey reads, so an
// off-thread key computation never touches the live app's maps.
func (a *app) snapshotProbeApp() *app {
	return &app{
		settings:      a.settings,
		userProxies:   slices.Clone(a.userProxies),
		uaSession:     a.uaSession,
		previewMgr:    a.previewMgr,
		previewPaused: false,
	}
}

// listPadTop leaves a small gap under the archived toggle row, instead of stacking its padding
// on the list's own and opening a 40px hole above the first card.
func listPadTop(archivedCount int) float32 {
	if archivedCount > 0 {
		return 10
	}
	return 16
}

// renderSearchPage renders real APTV's 聚合搜索: clean empty prompt + per-config headings
// with horizontally scrolling strips of playable channel cards (25-search-results.png).
func (a *app) renderSearchPage(c *ui.Context) {
	tk := lobeTokens(c)
	tr := i18n.Translator(a.settings.language)
	extra := a.pagesExtra()
	extra.probeNetSig = a.pagesProbeNetSignature()
	defer a.beginRemoteLogoRenderPass()()
	// A new query is a new result set: strip limits of the old one must not hide its hits.
	if extra.globalSearchQuerySeen != a.globalSearchQuery {
		extra.searchQueryRevision++
		extra.globalSearchQuerySeen = a.globalSearchQuery
		extra.globalSearchQueryNorm = strings.ToLower(strings.TrimSpace(a.globalSearchQuery))
		a.searchStripLimit = nil
	}
	q := extra.globalSearchQueryNorm
	if q == "" {
		a.clearSearchCaches(true)
		a.renderEmptyCentered(c, func() {
			ui.Icon(c, lucide.Search()).FontSize(34).TextColor(tk.TextQuaternary)
			ui.Text(c, tr("请输入您想要搜索的频道名称")).FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
			ui.Text(c, tr("不区分大小写")).FontSize(12.5).TextColor(tk.TextDescription)
			if history := a.globalSearchHistory(); len(history) > 0 {
				a.renderSearchHistoryPills(c, tk, tr, history)
			}
		})
		return
	}

	proj := a.searchProjection(q, a.hasDispatcher())
	// Configs this scope scans may still be loading their channels on a background reader. The
	// page keeps working and shows what it already knows with a muted hint, so a cold start
	// never reads as "no such channel" while the rest of the playlists are on their way.
	_, cfgs := a.searchScopeConfigs()
	hydrating, failed := a.searchHydrationStatus(cfgs)
	if proj.totalHits == 0 {
		a.renderEmptyCentered(c, func() {
			if !proj.valid {
				feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil)
			} else if hydrating > 0 {
				a.renderSearchHydratingHint(c, tk, hydrating)
			} else if failed == 0 {
				ui.Text(c, fmt.Sprintf(tr("未找到「%s」"), strings.TrimSpace(a.globalSearchQuery))).FontSize(14.5).FontWeight(600).TextColor(tk.TextHeading)
			}
			if failed > 0 {
				a.renderSearchHydrationFailure(c, tk, cfgs, failed)
			}
		})
		return
	}

	body := ui.Column(c.Key("search-results-scroll")).Grow(1).MinHeight(0).FillWidth().Gap(14)
	state := ui.Local(body, "groups", func() ui.ListState { return ui.ListState{} })
	revision := ui.Local(body, "query", func() uint64 { return 0 })
	if *revision != extra.searchQueryRevision {
		state.ScrollTo(0, ui.Start)
		*revision = extra.searchQueryRevision
	}
	body.Children(func() {
		ui.Column(c).FillWidth().Shrink(0).Padding(16, 20, 0, 20).Gap(8).Children(func() {
			ui.Text(c, fmt.Sprintf(tr("找到 %d 个频道 · %d 个配置"), proj.totalHits, len(proj.groups))).
				FontSize(12).TextColor(tk.TextDescription).SingleLine()
			if hydrating > 0 {
				a.renderSearchHydratingHint(c, tk, hydrating)
			}
			if failed > 0 {
				a.renderSearchHydrationFailure(c, tk, cfgs, failed)
			}
		})
		ui.List(c.Key("groups"), state, len(proj.groups)).Grow(1).FillWidth().Padding(0, 20, 20, 20).Gap(18).ItemKey(func(i int) any { return proj.groups[i].cfg.ID }).Rows(func(row ui.ListRow) {
			g := proj.groups[row.Index]
			cfg := g.cfg
			hits := g.hits
			showGroup := a.settings.showGroup && !cfg.HideGroup()
			stripLimit := 20
			if a.searchStripLimit != nil && a.searchStripLimit[cfg.ID] > stripLimit {
				stripLimit = a.searchStripLimit[cfg.ID]
			}
			limit := min(len(hits), stripLimit)
			remaining := len(hits) - limit
			ui.Column(c.Key("sg-" + cfg.ID)).FillWidth().Gap(10).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Icon(c, configTypeIcon(cfg.Type)).FontSize(14).TextColor(tk.TextSecondary).Shrink(0)
					ui.Text(c, cfg.DisplayTitle()).FontSize(14).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
					ui.Text(c, fmt.Sprintf(tr("共 %d 个频道"), len(hits))).FontSize(12).TextColor(tk.TextDescription).SingleLine()
					ui.Spacer(c)
					if remaining > 0 {
						if action.Button(c.Key("sg-expand-"+cfg.ID), fmt.Sprintf(tr("展开更多 (+%d)"), remaining), action.ButtonProps{
							Variant: action.Text,
							Size:    theme.Small,
						}).Clicked() {
							if a.searchStripLimit == nil {
								a.searchStripLimit = make(map[string]int)
							}
							a.searchStripLimit[cfg.ID] = limit + 20
						}
					}
				})

				strip := ui.ScrollHorizontal(c.Key("sg-strip-" + cfg.ID)).FillWidth()
				scroll := ui.Local(strip, "offset", func() ui.ScrollState { return ui.ScrollState{} })
				revision := ui.Local(strip, "query", func() uint64 { return 0 })
				if *revision != extra.searchQueryRevision {
					scroll.X = 0
					*revision = extra.searchQueryRevision
				}
				strip.TrackScroll(scroll).Children(func() {
					ui.Row(c).Gap(10).Padding(2, 0, 10, 0).Children(func() {
						const pitch = 206
						width := strip.Bounds().W
						if width <= 0 {
							width = c.Root().Bounds().W
						}
						first := min(limit, max(0, int(scroll.X/pitch)-1))
						end := max(first, min(limit, int((scroll.X+width)/pitch)+3))
						if first > 0 {
							ui.Box(c.Key("before")).Width(float32(first*pitch - 10)).Shrink(0)
						}
						for i := first; i < end; i++ {
							ch := hits[i]
							eid := ch.EntryID()
							rowKey := cfg.ID + "-" + eid + "-" + strconv.Itoa(i)
							isFav := a.isChannelFavorited(cfg, ch)
							probeKey := a.channelProbeCacheKeyCached(cfg, ch, eid)
							card := ui.Column(c.Key("sr-" + rowKey)).Width(196).Height(142).Gap(6).Shrink(0)
							card.ContextMenu(func(m *ui.Menu) {
								a.buildChannelMenu(c, m, cfg.ID, ch, hits, i, false)
							})
							card.Children(func() {
								playBtn := ui.ButtonBase(c.Key("sr-play-" + rowKey)).
									FillWidth().Grow(1).Padding(0).Radius(10).Clip().
									Cursor(ui.CursorPointer).Label(tr("播放") + " " + ch.Name())
								switch {
								case playBtn.Pressed():
									playBtn.Border(1, tk.TextTertiary)
								case playBtn.Hovered():
									playBtn.Border(1, tk.Border)
								default:
									playBtn.Border(1, tk.BorderSecondary)
								}
								shownLogo := false
								playBtn.Children(func() {
									ui.Box(c).Fill().Children(func() {
										shownLogo = a.renderChannelThumbnailKeyed(c, cfg, ch, probeKey)
										switch {
										case playBtn.Pressed():
											ui.Box(c).Absolute().Top(0).Right(0).Bottom(0).Left(0).Background(tk.Text.Alpha(0.08))
										case playBtn.Hovered():
											ui.Box(c).Absolute().Top(0).Right(0).Bottom(0).Left(0).Background(tk.Text.Alpha(0.04))
										}
										a.renderCardTopRightBadgesKeyed(c, cfg, ch, probeKey)
										if a.channelShowsIPv6Badge(ch) {
											ui.Box(c).Absolute().Bottom(6).Left(6).Padding(1, 5).Radius(tk.BorderRadiusXS).
												Background(ui.RGBA(0, 0, 0, 0.62)).Children(func() {
												ui.Text(c, "IPv6").FontSize(9.5).FontWeight(600).TextColor(ui.Hex("#FFFFFF")).SingleLine()
											})
										}
										if showGroup {
											ui.Box(c).Absolute().Bottom(6).Right(6).MaxWidth(92).Clip().Padding(1, 6).Radius(tk.BorderRadiusXS).
												Background(ui.RGBA(0, 0, 0, 0.62)).Children(func() {
												ui.Text(c, ch.Group()).FontSize(10).FontWeight(500).TextColor(ui.Hex("#FFFFFF")).SingleLine()
											})
										}
									})
								})
								if playBtn.Clicked() || playBtn.Shortcut(0, ui.KeyEnter) || playBtn.Shortcut(0, ui.KeySpace) {
									a.recordGlobalSearchHistory(a.globalSearchQuery)
									a.openChannelInPlayerFromConfig(cfg.ID, ch, hits, i)
								}
								titleBtn := ui.ButtonBase(c.Key("sr-title-"+rowKey)).
									Row().FillWidth().Height(24).AlignItems(ui.Center).Justify(ui.Start).
									Padding(0, 2).Gap(6).Shrink(0).Cursor(ui.CursorPointer)
								titleBtn.Children(func() {
									ui.Text(c, ch.Name()).FontSize(12.5).FontWeight(600).TextColor(tk.TextHeading).SingleLine().Grow(1).MinWidth(0)
									if isFav {
										ui.Icon(c, iconHeart).FontSize(11).TextColor(tk.Error).Shrink(0)
									}
									if !shownLogo {
										a.renderChannelCardLogo(c, cfg, ch, tk)
									}
								})
								if titleBtn.Clicked() || titleBtn.Shortcut(0, ui.KeyEnter) || titleBtn.Shortcut(0, ui.KeySpace) {
									a.recordGlobalSearchHistory(a.globalSearchQuery)
									a.openChannelInPlayerFromConfig(cfg.ID, ch, hits, i)
								}
							})
						}
						if end < limit {
							ui.Box(c.Key("after")).Width(float32((limit-end)*pitch - 10)).Shrink(0)
						}
						if remaining := len(hits) - limit; remaining > 0 {
							moreBtn := ui.ButtonBase(c.Key("sr-more-page-"+cfg.ID)).
								Column().Width(148).Height(142).Shrink(0).Center().Gap(6).Radius(tk.BorderRadius).
								Background(tk.FillQuaternary).Border(1, tk.BorderSecondary).Cursor(ui.CursorPointer).
								Label(fmt.Sprintf(tr("展开更多 (+%d)"), remaining))
							switch {
							case moreBtn.Pressed():
								moreBtn.Background(tk.FillTertiary)
							case moreBtn.Hovered():
								moreBtn.Background(tk.FillSecondary)
							}
							moreBtn.Children(func() {
								ui.Text(c, tr("展开更多")).FontSize(13).FontWeight(600).TextColor(tk.TextHeading)
								ui.Text(c, fmt.Sprintf(tr("剩余 %d 个频道"), remaining)).FontSize(11.5).TextColor(tk.TextDescription)
							})
							if moreBtn.Clicked() {
								if a.searchStripLimit == nil {
									a.searchStripLimit = make(map[string]int)
								}
								a.searchStripLimit[cfg.ID] = limit + 20
							}
						}
					})
				})
			})
		})
	})
}

func (a *app) renderSearchHydrationFailure(c *ui.Context, tk *theme.Tokens, cfgs []*model.Config, count int) {
	ui.Row(c.Key("search-hydration-failure")).AlignItems(ui.Center).Gap(8).
		Padding(4, 8).Radius(tk.BorderRadiusSM).Background(tk.WarningBg).Children(func() {
		ui.Icon(c, lucide.TriangleAlert()).FontSize(14).TextColor(tk.Warning).Shrink(0)
		ui.Text(c, a.locText("读取配置失败")+" · "+fmt.Sprintf(a.locText("共 %d 项配置"), count)).
			FontSize(13).FontWeight(600).TextColor(tk.TextHeading)
		action.Button(c.Key("retry-search-config-loads"), a.locText("重试"), action.ButtonProps{Size: theme.Small}).
			Shrink(0).OnClick(func() { a.retrySearchHydration(cfgs) })
	})
}

// renderSearchHydratingHint shows the muted one-liner that says the current 聚合搜索 scope is
// still reading configs from SQLite. It never blocks input or hides results already known: the
// finished hydration repaints the page through installConfigChannels. The label is a
// dictionary key every locale already carries, and each config is listed as it arrives.
func (a *app) renderSearchHydratingHint(c *ui.Context, tk *theme.Tokens, count int) {
	ui.Row(c.Key("search-hydrating-hint")).AlignItems(ui.Center).Gap(6).Children(func() {
		ui.Icon(c, lucide.RefreshCw()).FontSize(12).TextColor(tk.TextQuaternary).Shrink(0)
		ui.Text(c, a.locText("加载中...")).FontSize(11.5).TextColor(tk.TextDescription).SingleLine()
		ui.Text(c, fmt.Sprintf("(%d)", count)).FontSize(11.5).TextColor(tk.TextQuaternary).SingleLine()
	})
}

func (a *app) renderSearchHistoryPills(c *ui.Context, tk *theme.Tokens, tr func(string) string, history []string) {
	ui.Column(c.Key("search-history-section")).Width(480).MaxWidth(480).Margin(14, 0, 0, 0).Gap(10).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
				ui.Icon(c, lucide.Clock()).FontSize(12).TextColor(tk.TextTertiary).Shrink(0)
				ui.Text(c, tr("最近搜索")).FontSize(12).FontWeight(500).TextColor(tk.TextSecondary).SingleLine()
			})
			ui.Spacer(c)
			if action.Button(c.Key("search-history-clear"), tr("清空历史"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Clicked() {
				a.clearGlobalSearchHistory()
			}
		})
		ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
			for _, term := range history {
				chip := ui.Row(c.Key("search-hist-chip-"+term)).AlignItems(ui.Center).Gap(2).
					Padding(3, 6, 3, 10).Radius(999).Background(tk.FillTertiary).Border(1, tk.BorderSecondary)
				chip.ContextMenu(func(m *ui.Menu) {
					if m.Item(tr("移除此记录")).Chosen() {
						a.removeGlobalSearchHistory(term)
					}
					if m.Item(tr("清空历史")).Chosen() {
						a.clearGlobalSearchHistory()
					}
				})
				chip.Children(func() {
					pickBtn := ui.ButtonBase(c.Key("pick")).Padding(1, 2).Radius(4).
						Cursor(ui.CursorPointer).Label(term).MaxWidth(180).Clip()
					pickBtn.Children(func() {
						ui.Text(c, term).FontSize(12).FontWeight(500).TextColor(tk.TextHeading).SingleLine()
					})
					if pickBtn.Clicked() {
						a.globalSearchQuery = term
						a.recordGlobalSearchHistory(term)
					}
					delBtn := ui.ButtonBase(c.Key("del")).Size(18, 18).Radius(9).Center().Shrink(0).
						Cursor(ui.CursorPointer).Label(tr("移除此记录") + " " + term).Tooltip(tr("移除此记录"))
					if delBtn.Hovered() {
						delBtn.Background(tk.FillSecondary)
					}
					delBtn.Children(func() {
						ui.Icon(c, lucide.X()).FontSize(11).TextColor(tk.TextTertiary)
					})
					if delBtn.Clicked() {
						a.removeGlobalSearchHistory(term)
					}
				})
			}
		})
	})
}
