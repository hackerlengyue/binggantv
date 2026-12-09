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
	"sync/atomic"
	"time"

	s "github.com/egoist/mygo/style"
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
	if !a.batchMoveModalOpen {
		return
	}
	if extra.batchMoveCfgID != a.activeConfigID {
		// The dialog captured channels from a config that is no longer applied.
		// Close it instead of leaving a dead sheet the user cannot finish.
		a.closeBatchMoveDialog()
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
	// Bumped on the UI thread whenever a manual refresh invalidates thumbnails
	// or latencies, so already-settled mounted cards reset and re-probe once.
	thumbRefreshRev   uint64
	latencyRefreshRev uint64

	// The query the global search strip limits belong to, and its normalized form.
	globalSearchQuerySeen string
	globalSearchQueryNorm string
	searchQueryRevision   uint64
	// Horizontal scroll positions of the per-config search strips, by config ID.
	// A new query resets them so its first hits show from the start.
	searchStrips       map[string]*ui.ScrollState
	favSearchQuerySeen string
	favGroupFilterSeen string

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

	// marqueeCards holds the channel card elements mounted in each page prefix's
	// virtualized grid, keyed by the batch selection ID. Cards register as their
	// cells mount and drop out through ui.OnCleanup when the grid retires them,
	// so the registry follows the retained-UI lifetime rather than paint frames:
	// a partial repaint that reuses a card's cached paint cannot lose it, and a
	// card unmounted off screen can never be selected from a stale box.
	marqueeCards map[string]map[string]ui.Element
	// marqueeExcluded holds the mounted controls (checkboxes, menu buttons) a
	// drag must not start from. The registry is keyed by element so a control
	// replaces itself instead of appending a rect on every repaint, and each
	// entry leaves in its own ui.OnCleanup, bounding the map by the mounted
	// controls however long a channel list is scrolled.
	marqueeExcluded map[string]map[ui.Element]struct{}
	// marqueeWraps holds each page's mounted drag-box wrapper. Hit-testing clips
	// against its live Bounds, which reads the current layout (scroll applied)
	// even when the frame only repainted part of the tree. Input handlers run
	// outside the build, so the element is kept from mount. marqueeWrapRTL holds
	// the page's direction for the scrollbar-gutter check.
	marqueeWraps   map[string]ui.Element
	marqueeWrapRTL map[string]bool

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
	// The batch set on each mounted channel page follows the model through the
	// changeNavigation watch; the catalog publication keeps other readers, such
	// as the Main toolbar's batch selection count, in step too.
	a.publishUI(changeNavigation | changeCatalog)
}

func (a *app) clearBatchSelection() {
	if len(a.batchSelected) != 0 {
		clear(a.batchSelected)
		a.batchSelectionRev++
		a.publishUI(changeNavigation | changeCatalog)
	}
}

// applyBatchSelectionKeys adopts the keys of one collection's multi-selection
// as the canonical model, without publishing back into the set that produced
// them.
func (a *app) applyBatchSelectionKeys(keys []string) bool {
	if len(keys) == len(a.batchSelected) {
		same := true
		for _, key := range keys {
			if !a.batchSelected[key] {
				same = false
				break
			}
		}
		if same {
			return false
		}
	}
	next := make(map[string]bool, len(keys))
	for _, key := range keys {
		if key != "" {
			next[key] = true
		}
	}
	a.batchSelected = next
	a.batchSelectionRev++
	return true
}

// resetGridSelectionCaches clears per-page selection bookkeeping. Under MyGo
// 1.0 the chosen rows live in the window's batch set, so the shared model needs
// no per-grid cache; the method remains for callers that end batch mode.
func (a *app) resetGridSelectionCaches() {}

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
		extra.probeNetSig = netSig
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

func (a *app) normalizeFavoriteGroupFilter() string {
	groupFilter := a.favGroupFilter
	if groupFilter == "" {
		return ""
	}
	for _, fav := range a.favorites {
		if favoriteGroupBucket(fav.Channel) == groupFilter {
			return groupFilter
		}
	}
	a.favGroupFilter = ""
	return ""
}

// favoritesChannelsProjection returns the Favorites page's filtered list, rebuilt only when the
// favorites generation, group filter, or search text changes.
func (a *app) favoritesChannelsProjection() *pagesChannelProjection {
	extra := a.pagesExtra()
	groupFilter := a.normalizeFavoriteGroupFilter()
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
	d, plain := a.dispatchUIFn, a.dispatchFn
	a.dispatchMu.RUnlock()
	if d != nil {
		d(changeCatalog|changeCatalogCards|changeNotices, fn)
		return true
	}
	if plain != nil {
		plain(func() {
			fn()
			a.publishUI(changeCatalog | changeCatalogCards | changeNotices)
		})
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
	}
	a.bumpConfigRev(id)
	a.markConfigChannelsLoaded(id)
	extra := a.pagesExtra()
	extra.searchProj = pagesSearchProjection{}
	a.publishUI(changeCatalog)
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

// mountTabBody is A3's entry into the Main window: it binds the active tab
// through one narrow structural branch, so switching tabs to a page's top
// level mounts that page once and leaves the rest of the window alone.
func (a *app) mountTabBody(w *windowSignals) {
	if w == nil {
		return
	}
	a.ensureCatalogSignals(w)
	a.watchWindowUI(w, changeNavigation|changeCatalog, func() {
		a.clearOrphanedBatchModals(a.pagesExtra())
		a.syncCatalogSignals(w)
	})
	ui.DynamicOn(func() string { return w.catalog.activeTab.Get() }, func(tab string) {
		switch tab {
		case "favorites":
			a.mountFavoritesPage(w)
		case "configs":
			a.mountConfigsPage(w)
		case "search":
			a.mountSearchPage(w)
		default:
			a.mountChannelsPage(w)
		}
	})
}

// ensureCatalogSignals initializes the shared catalog projections this lane
// consumes. A1's Main mount normally creates them from the model; this is the
// nil-safe fallback for a page (or a test) mounted on its own.
func (a *app) ensureCatalogSignals(w *windowSignals) {
	if w == nil {
		return
	}
	c := &w.catalog
	if c.activeTab == nil {
		c.activeTab = ui.NewSignal(a.activeTab)
	}
	if c.activeConfigID == nil {
		c.activeConfigID = ui.NewSignal(a.activeConfigID)
	}
	if c.selectedFilter == nil {
		c.selectedFilter = ui.NewSignal(a.selectedFilter)
	}
	if c.searchQuery == nil {
		c.searchQuery = ui.NewSignal(a.searchQuery)
	}
	if c.favSearchQuery == nil {
		c.favSearchQuery = ui.NewSignal(a.favSearchQuery)
	}
	if c.favGroupFilter == nil {
		c.favGroupFilter = ui.NewSignal(a.favGroupFilter)
	}
	if c.cfgSearchQuery == nil {
		c.cfgSearchQuery = ui.NewSignal(a.cfgSearchQuery)
	}
	if c.globalSearchQuery == nil {
		c.globalSearchQuery = ui.NewSignal(a.globalSearchQuery)
	}
	if c.homeSelectedID == nil {
		c.homeSelectedID = ui.NewSignal(a.homeSelectedID)
	}
	if c.favSelectedID == nil {
		c.favSelectedID = ui.NewSignal(a.favSelectedID)
	}
	if c.searchSelectedKey == nil {
		c.searchSelectedKey = ui.NewSignal(a.searchSelectedKey)
	}
	if c.batchSelectMode == nil {
		c.batchSelectMode = ui.NewSignal(a.batchSelectMode)
	}
	if c.configsEditMode == nil {
		c.configsEditMode = ui.NewSignal(a.configsEditMode)
	}
	if c.showArchivedConfigs == nil {
		c.showArchivedConfigs = ui.NewSignal(a.showArchivedConfigs)
	}
	if c.homeMediaMode == nil {
		c.homeMediaMode = ui.NewSignal(a.homeMediaModeForActive())
	}
	if c.homeMediaBusy == nil {
		c.homeMediaBusy = ui.NewSignal(a.vodSeriesBusy(a.activeConfig()))
	}
	if c.batchSelected == nil {
		keys := make([]string, 0, len(a.batchSelected))
		for key := range a.batchSelected {
			keys = append(keys, key)
		}
		c.batchSelected = ui.NewSet(keys...)
	}
	if c.configs == nil {
		c.configs = ui.NewSignalFunc(slices.Clone(a.configs), pagesSameConfigs)
		c.recordConfigs(a.configs, a.configsViewRev)
	}
	if c.favorites == nil {
		c.favorites = ui.NewSignalFunc(slices.Clone(a.favorites), pagesSameFavorites)
		c.recordFavorites(a.favorites, a.favoritesRev)
	}
	if c.recentPlayed == nil {
		c.recentPlayed = ui.NewSignalFunc(slices.Clone(a.recentPlayed), pagesSameRecentlyPlayed)
		c.recordRecentPlayed(a.recentPlayed, a.recentPlayedRev)
	}
}

// syncCatalogSignals projects the canonical model into the window's catalog
// signals while the window is visible, so a command that only moved the model
// (sidebar, tray, deep link, another lane) still updates the retained page.
func (a *app) syncCatalogSignals(w *windowSignals) {
	if w == nil {
		return
	}
	c := &w.catalog
	pagesSyncSignal(c.activeTab, a.activeTab)
	pagesSyncSignal(c.activeConfigID, a.activeConfigID)
	pagesSyncSignal(c.selectedFilter, a.selectedFilter)
	pagesSyncSignal(c.searchQuery, a.searchQuery)
	pagesSyncSignal(c.favSearchQuery, a.favSearchQuery)
	pagesSyncSignal(c.favGroupFilter, a.normalizeFavoriteGroupFilter())
	pagesSyncSignal(c.cfgSearchQuery, a.cfgSearchQuery)
	pagesSyncSignal(c.globalSearchQuery, a.globalSearchQuery)
	pagesSyncSignal(c.batchSelectMode, a.batchSelectMode)
	pagesSyncSignal(c.configsEditMode, a.configsEditMode)
	pagesSyncSignal(c.showArchivedConfigs, a.showArchivedConfigs)
	pagesSyncSignal(c.homeMediaMode, a.homeMediaModeForActive())
	pagesSyncSignal(c.homeMediaBusy, a.vodSeriesBusy(a.activeConfig()))
	c.syncConfigs(a.configs, a.configsViewRev, false)
	c.syncFavorites(a.favorites, a.favoritesRev, false)
	c.syncRecentPlayed(a.recentPlayed, a.recentPlayedRev, false)
}

// pagesSyncSignal writes v into sig when it differs. It runs in a watch's
// apply, where writes are allowed.
func pagesSyncSignal[T comparable](sig *ui.Signal[T], v T) {
	if sig != nil && sig.Peek() != v {
		sig.Set(v)
	}
}

func pagesSameConfigs(a, b []*model.Config) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func pagesSameFavorites(a, b []model.Favorite) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Key != y.Key || x.Seq != y.Seq || x.CreatedAt.Unix() != y.CreatedAt.Unix() || !maps.Equal(x.Channel, y.Channel) {
			return false
		}
	}
	return true
}

func pagesSameRecentlyPlayed(a, b []model.RecentlyPlay) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Key != b[i].Key || a[i].ConfigID != b[i].ConfigID || !maps.Equal(a[i].Channel, b[i].Channel) {
			return false
		}
	}
	return true
}

// pagesSelectionBridge keeps one collection's single-selection signal and its
// app-model field in step without two writers fighting over the same value.
type pagesSelectionBridge struct {
	sig  *ui.Signal[string]
	last string
}

func pagesNewSelectionBridge(sig *ui.Signal[string], model string) *pagesSelectionBridge {
	b := &pagesSelectionBridge{sig: sig, last: model}
	if sig != nil {
		b.last = sig.Peek()
	}
	return b
}

// pull adopts a model-side selection change, unless the user moved the signal
// since the last pull (the signal then wins, and its own watch mirrors it).
func (b *pagesSelectionBridge) pull(model string) {
	if b == nil || b.sig == nil {
		return
	}
	if cur := b.sig.Peek(); cur != b.last {
		b.last = cur
		return
	}
	if model != b.last {
		b.last = model
		b.sig.Set(model)
	}
}

// watch mirrors the signal's changes into the model, as the user moves the
// selection with the pointer or the keys.
func (b *pagesSelectionBridge) watch(model *string) {
	if b == nil || b.sig == nil || model == nil {
		return
	}
	ui.Watch(b.sig.Get, func(v, _ string) {
		b.last = v
		*model = v
	})
}

// pagesBatchBridge mirrors the window's batch selection set and the app's ID
// map, so the grid owns the interaction while every other reader keeps seeing
// the canonical model.
type pagesBatchBridge struct {
	set     *ui.Set[string]
	lastRev uint64
}

func pagesNewBatchBridge(set *ui.Set[string], a *app) *pagesBatchBridge {
	return &pagesBatchBridge{set: set, lastRev: a.batchSelectionRev}
}

func (b *pagesBatchBridge) pull(a *app) {
	if b == nil || b.set == nil || a.batchSelectionRev == b.lastRev {
		return
	}
	b.lastRev = a.batchSelectionRev
	keys := make([]string, 0, len(a.batchSelected))
	for key := range a.batchSelected {
		keys = append(keys, key)
	}
	b.set.Replace(keys...)
}

func (b *pagesBatchBridge) watch(a *app) {
	if b == nil || b.set == nil {
		return
	}
	ui.WatchFunc(func() []string { return b.set.Keys() }, func(keys, _ []string) {
		if a.applyBatchSelectionKeys(keys) {
			b.lastRev = a.batchSelectionRev
		}
	}, nil)
}

// pagesProbeFiltersActive reports whether a probe completion can change list
// membership or order, which is the only case a card completion may rebuild a
// channel page's projection.
func (a *app) pagesProbeFiltersActive() bool {
	extra := a.pagesExtra()
	return extra.homeFilterMask&(homeFilterReachable|homeFilterHD|homeFilterIPv6) != 0 ||
		extra.homeSortMode == homeSortLatency
}

// pagesProbeCompletionBits are the revisions a finished channel probe advances:
// the cards alone, plus the catalog when a live filter or sort waits on it.
func (a *app) pagesProbeCompletionBits() uiChange {
	if a.pagesProbeFiltersActive() {
		return changeCatalogCards | changeCatalog
	}
	return changeCatalogCards
}

// publishCardCompletion wakes the card bindings of every visible channel list.
func (a *app) publishCardCompletion() {
	a.publishUI(a.pagesProbeCompletionBits())
}

// pagesPlaybackPreviewPoll is how long a mounted page waits between preview
// wakes while the player blocks background previews: short enough that covers
// missing when playback stops are captured right away, long enough that idle
// playback costs one timer per page instead of per-card polling.
const pagesPlaybackPreviewPoll = time.Second

// mountPlaybackPreviewWake keeps a single one-shot timer armed while the player
// blocks background previews and the window is visible with previews or delay
// enabled. While playback stays active, ticks simply re-arm without waking
// cards; the first tick (or sync) after playback stops wakes mounted cards
// once so missing covers and latencies are captured. Hiding the window or
// turning off both preview and delay cancels the timer immediately.
func (a *app) mountPlaybackPreviewWake(ctx *ui.Context, w *windowSignals, onUnblocked func()) func() {
	if ctx == nil || onUnblocked == nil {
		return func() {}
	}
	var cancel func()
	var wasBlocking bool
	stop := func() {
		if cancel != nil {
			cancel()
			cancel = nil
		}
	}
	ui.OnCleanup(stop)
	visible := func() bool {
		return w == nil || w.hidden == nil || !w.hidden.Peek()
	}
	enabled := func() bool {
		return a.previewMgr != nil && a.isLiveUI() && (a.settings.showPreview || a.settings.showDelay)
	}
	var sync func()
	sync = func() {
		blocking := a.isActivePlaybackBlockingBackgroundPreview()
		if blocking {
			wasBlocking = true
		}
		if !visible() || !enabled() {
			stop()
			return
		}
		if !blocking {
			stop()
			if wasBlocking {
				wasBlocking = false
				onUnblocked()
			}
			return
		}
		if cancel != nil {
			return
		}
		cancel = ctx.After(pagesPlaybackPreviewPoll, func() {
			cancel = nil
			if !visible() || !enabled() {
				return
			}
			if a.isActivePlaybackBlockingBackgroundPreview() {
				sync()
				return
			}
			wasBlocking = false
			onUnblocked()
		})
	}
	if w != nil && w.hidden != nil {
		first := true
		ui.Watch(w.hidden.Get, func(_, _ bool) {
			if first {
				first = false
				return
			}
			sync()
		})
	}
	if w != nil {
		a.watchWindowUI(w, changeSettings, sync)
	}
	sync()
	return sync
}

// mountPageProbeNetSync tracks this page's last observed network signature
// independently of other mounted pages, keeping pagesExtra().probeNetSig fresh
// and bumping probeEpoch whenever network settings (UA, proxy, headers, RTSP
// transport) change so mounted cards re-key both their probes and render memos.
func (a *app) mountPageProbeNetSync(probeEpoch *ui.Signal[uint64]) func() {
	lastNetSig := a.pagesProbeNetSignature()
	extra := a.pagesExtra()
	if extra.probeNetSig == "" {
		extra.probeNetSig = lastNetSig
	}
	return func() {
		netSig := a.pagesProbeNetSignature()
		extra := a.pagesExtra()
		if extra.probeNetSig != netSig {
			extra.probeNetSig = netSig
		}
		if netSig != lastNetSig {
			lastNetSig = netSig
			if probeEpoch != nil {
				probeEpoch.Update(func(v uint64) uint64 { return v + 1 })
			}
		}
	}
}

// emptyCentered lays a page's empty or loading state in the middle of the body.
func (a *app) emptyCentered(body func()) {
	ui.Column().Style(s.Grow(1), s.Width(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Padding(24)).Children(func() {
		ui.Column().Style(s.Align(s.Center), s.Justify(s.Center), s.Gap(10), s.Margin(0, 0, 28, 0)).Children(body)
	})
}

// pagesCardLightSurfaceOf reports whether card surfaces are light for ctx, as the logo
// tone adaptation needs it; capture ctx at mount time before using inside a memo/binding.
func pagesCardLightSurfaceOf(c *ui.Context) bool {
	if c == nil {
		return false
	}
	th := c.Theme()
	return th != nil && !th.Dark
}

// pagesCardThumbnail resolves the live preview frame a card shows, if the
// preview manager already has one in memory.
func (a *app) pagesCardThumbnail(cfg *model.Config, ch model.Channel, probeKey string) *ui.Bitmap {
	noPreview, _ := a.channelDisplayPolicy(cfg, ch)
	if !a.settings.showPreview || a.previewMgr == nil || noPreview {
		return nil
	}
	if img, ok := a.previewMgr.GetMemoryThumbnail(probeKey); ok && img != nil {
		return a.getThumbBitmap(probeKey, img)
	}
	return nil
}

// pagesCardLogo resolves the channel's own logo (remote or built-in), adapted
// to the surface tone, and reports whether a thumbnail already covers it.
func (a *app) pagesCardLogo(c *ui.Context, cfg *model.Config, ch model.Channel) *ui.Bitmap {
	light := pagesCardLightSurfaceOf(c)
	bm := a.resolveChannelLogoBitmap(cfg, ch, ch.Name(), light)
	if bm == nil {
		return nil
	}
	return logoBitmapForSurface(bm, light)
}

// mountChannelCardThumbnail builds the layered thumbnail of one channel card:
// the live preview frame, else the channel logo, else the neutral media glyph.
// It returns a memo telling the card footer whether the logo already shows.
func (a *app) mountChannelCardThumbnail(cfg *model.Config, ch model.Channel, probeKey func() string, cardsRev, settingsRev *ui.Signal[uint64]) *ui.Memo[bool] {
	c := ui.Current()
	thumb := ui.NewMemo(func() *ui.Bitmap {
		if cardsRev != nil {
			_ = cardsRev.Get()
		}
		if settingsRev != nil {
			_ = settingsRev.Get()
		}
		key := ""
		if probeKey != nil {
			key = probeKey()
		}
		return a.pagesCardThumbnail(cfg, ch, key)
	})
	logo := ui.NewMemo(func() *ui.Bitmap {
		if cardsRev != nil {
			_ = cardsRev.Get()
		}
		return a.pagesCardLogo(c, cfg, ch)
	})
	shownLogo := ui.NewMemo(func() bool {
		return thumb.Get() == nil && logo.Get() != nil
	})
	ui.Show(func() bool { return thumb.Get() != nil }, func() {
		ui.Image(func() ui.ImageSource { return thumb.Get() }).Fit(ui.Cover).Style(s.Width(s.Fill), s.Height(s.Fill))
	}, func() {
		ui.Show(func() bool { return logo.Get() != nil }, func() {
			ui.Box().Style(
				s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Padding(10),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillQuaternary) }),
			).Children(func() {
				ui.Image(func() ui.ImageSource { return logo.Get() }).Fit(ui.Contain).Style(s.Width(s.Fill), s.Height(s.Fill))
			})
		}, func() {
			ui.Box().Style(
				s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillTertiary) }),
			).Children(func() {
				ui.Icon(lucide.Tv()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(s.FontSize(20), s.TextColor(tk.TextQuaternary))
				}))
			})
		})
	})
	return shownLogo
}

// pagesResolutionLabel computes the resolution badge text of a card.
func (a *app) pagesResolutionLabel(cfg *model.Config, ch model.Channel, probeKey string) string {
	return a.channelResolutionBadgeKeyed(cfg, ch, probeKey)
}

type pagesCardBadges struct {
	resLabel string
	latLabel string
	latColor display.TagColor
	hasLat   bool
	ipv6     bool
}

// pagesCardBadgeState reads the card's top-right and IPv6 badges as one
// memoized value, so a probe completion repaints only the badge row.
func (a *app) pagesCardBadgeState(cfg *model.Config, ch model.Channel, probeKey func() string, cardsRev, settingsRev *ui.Signal[uint64]) *ui.Memo[pagesCardBadges] {
	return ui.NewMemo(func() pagesCardBadges {
		if cardsRev != nil {
			_ = cardsRev.Get()
		}
		if settingsRev != nil {
			_ = settingsRev.Get()
		}
		key := ""
		if probeKey != nil {
			key = probeKey()
		}
		var out pagesCardBadges
		out.resLabel = a.channelResolutionBadgeKeyed(cfg, ch, key)
		out.latLabel, out.latColor, out.hasLat = a.channelLatencyTagPropsKeyed(cfg, ch, key)
		out.ipv6 = a.channelShowsIPv6Badge(ch)
		return out
	})
}

// mountCardTopRightBadges renders the small resolution and latency pills the
// cards carry over their top-right corner.
func mountCardTopRightBadges(badges *ui.Memo[pagesCardBadges]) {
	ui.Show(func() bool {
		v := badges.Get()
		return v.resLabel != "" || v.hasLat
	}, func() {
		ui.Row().Style(s.Position(s.Absolute), s.Top(6), s.Right(6), s.Align(s.Center), s.Gap(4)).Children(func() {
			ui.Show(func() bool { return badges.Get().resLabel != "" }, func() {
				display.Tag(func() string { return badges.Get().resLabel }, display.TagProps{
					Color:   display.TagInfo,
					Variant: display.TagSolid,
				})
			})
			ui.Dynamic(func() {
				v := badges.Get()
				if v.hasLat {
					display.Tag(v.latLabel, pagesLatencyTag(v))
				}
			})
		})
	})
}

// pagesSourceTagColor maps a badge memo's color enum without reading the memo
// in the view body: the tag follows the memo's value through a binding.
func pagesLatencyTag(v pagesCardBadges) display.TagProps {
	return display.TagProps{Color: v.latColor, Variant: display.TagSolid, Size: theme.Small}
}

// mountDestructiveConfirm renders a guarded confirmation of a destructive batch
// action: the cancel button takes the focus and is the Enter default, while
// only an explicit click on the confirm button runs onConfirm. Escape or a
// click outside cancels.
func (a *app) mountDestructiveConfirm(tr func(string) func() string, open *ui.Signal[bool], key string, title, message func() string, confirmLabel func() string, onDismiss, onConfirm func()) {
	if open == nil {
		return
	}
	var confirmEl ui.Element
	lobeModalKeyed(key, open, onDismiss, func() {
		ui.Column().Style(s.Width(420), s.Gap(12)).Children(func() {
			ui.Text(title).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(15), s.FontWeight(600), s.TextColor(tk.TextHeading))
			}))
			ui.Text(message).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(13), s.TextColor(tk.TextSecondary))
			}), s.Width(0), s.MinWidth(s.Percent(100)))
			ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8)).Children(func() {
				action.Button(a.locText("取消"), action.ButtonProps{Variant: action.Filled}).AutoFocus().OnClick(func() {
					open.Set(false)
				})
				confirmEl = action.Button(confirmLabel, action.ButtonProps{Variant: action.Default}).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.TextColor(tk.Error)
				}))
				confirmEl.OnKey(func(ev ui.KeyEvent) bool {
					if ev.Mods != 0 {
						return false
					}
					switch ev.Key {
					case ui.KeyEnter, ui.KeySpace:
						// The keyboard default of a destructive dialog is always Cancel.
						open.Set(false)
						return true
					}
					return false
				})
				confirmEl.OnClick(func() {
					open.Set(false)
					onConfirm()
				})
			})
		})
	})
}

// mountRecentlyPlayedMenu fills one recently played pill's context menu.
func (a *app) mountRecentlyPlayedMenu(m *ui.Menu, rec model.RecentlyPlay, onPlay func()) {
	tr := func(key string) string { return a.locText(key) }
	m.Item(tr("播放")).OnClick(func() {
		if onPlay != nil {
			onPlay()
		}
	})
	cfg := a.findConfigByID(rec.ConfigID)
	resolved := a.resolveRecentChannel(rec)
	favLabel := tr("收藏")
	if a.isChannelFavorited(cfg, resolved) {
		favLabel = tr("取消收藏")
	}
	m.Item(favLabel).OnClick(func() {
		_ = a.toggleFavoriteFromConfig(cfg, resolved)
	})
	m.Separator()
	m.Item(tr("移除此条")).OnClick(func() {
		_ = a.deleteRecentlyPlayedItem(rec.Key)
	})
}

// mountRecentlyPlayedStrip renders the capped recently played pills and the
// 清空 action, following the catalog projection while the page shows it.
func (a *app) mountRecentlyPlayedStrip(w *windowSignals) {
	recent := w.catalog.recentPlayed
	if recent == nil {
		return
	}
	// showRecently and recentlyMax live in the settings model; follow its
	// publications so toggling "显示最近播放" updates the strip without a remount.
	settings := ui.NewSignal(a.settings)
	a.watchWindowUI(w, changeSettings, func() { settings.Set(a.settings) })
	visible := ui.NewMemoFunc(func() []model.RecentlyPlay {
		st := settings.Get()
		list := recent.Get()
		if st.recentlyMax > 0 {
			if limit := max(1, int(st.recentlyMax)); len(list) > limit {
				list = list[:limit]
			}
		}
		return list
	}, nil)
	ui.Show(func() bool { return settings.Get().showRecently }, func() {
		ui.Show(func() bool { return len(visible.Get()) == 0 }, func() {
			ui.Row().Style(
				s.Width(s.Fill), s.Height(40), s.NoShrink(true), s.Padding(0, 16),
				s.Align(s.Center), s.Gap(6),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }),
			).Children(func() {
				ui.Icon(lucide.Clock()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(s.FontSize(13), s.TextColor(tk.TextTertiary))
				}))
				ui.Text(func() string { return a.locText("最近播放") }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(s.FontSize(12), s.FontWeight(500), s.TextColor(tk.TextSecondary))
				}), s.SingleLine(true))
				ui.Text(func() string { return a.locText("最近播放为空") }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(s.FontSize(12), s.TextColor(tk.TextDescription))
				}), s.SingleLine(true))
			})
			layout.Divider(layout.DividerProps{})
		}, func() {
			ui.Row().Style(
				s.Width(s.Fill), s.Height(40), s.NoShrink(true), s.Padding(0, 16),
				s.Align(s.Center), s.Gap(8),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }),
			).Children(func() {
				ui.Row().Style(s.Align(s.Center), s.Gap(5), s.NoShrink(true)).Children(func() {
					ui.Icon(lucide.Clock()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(s.FontSize(13), s.TextColor(tk.TextTertiary))
					}))
					ui.Text(func() string { return a.locText("最近播放") }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(s.FontSize(12), s.FontWeight(500), s.TextColor(tk.TextSecondary))
					}), s.SingleLine(true))
				})
				ui.ScrollView().Style(s.Grow(1), s.Direction(s.Horizontal), s.Overflow(s.ScrollX)).Children(func() {
					ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
						ui.For(visible, func(rec model.RecentlyPlay) string { return rec.Key }, func(rec model.RecentlyPlay) {
							play := func() {
								list := visible.Peek()
								idx := slices.IndexFunc(list, func(r model.RecentlyPlay) bool { return r.Key == rec.Key })
								if idx >= 0 {
									a.openRecentlyPlayedAt(list, idx)
								}
							}
							pill := action.Button(rec.Channel.Name(), action.ButtonProps{Variant: action.Filled, Size: theme.Small})
							pill.Style(s.MaxWidth(160), s.Overflow(s.Clip))
							pill.ContextMenu(func(m *ui.Menu) {
								a.mountRecentlyPlayedMenu(m, rec, play)
							})
							pill.OnClick(play)
						})
					})
				})
				action.Button(func() string { return a.locText("清空") }, action.ButtonProps{Variant: action.Text, Size: theme.Small}).OnClick(func() {
					a.clearRecentlyPlayed()
				})
			})
			layout.Divider(layout.DividerProps{})
		})
	})
}

// clearRecentlyPlayed is the 清空 action of the recently played strip.
func (a *app) clearRecentlyPlayed() {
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
		if err := a.clearRecentlyPlayedGuarded(a.store); err != nil {
			a.setNotice(a.locText("清空最近播放失败：")+err.Error(), true)
			return
		}
	}
	a.recentPlayed = nil
	a.recentPlayedRev++
	a.noteLaunchIntent()
	a.setNotice(a.locText("已清空最近播放记录"), false)
	a.publishUI(changeCatalog)
}

// mountTransparentSelectionTheme scopes MyGo's default rectangular
// list/grid selection chrome away behind custom rounded cards while keeping
// selection, focus, keyboard navigation and drag-reorder intact. The body is
// built in a theme whose accent and hover fills are transparent; each card
// body wrapped with the returned helper shows in the real theme again.
func mountTransparentSelectionTheme(tr func(string) func() string, fillHeight bool, fn func(wrapItem func(body func()))) {
	orig := theme.ThemeReader()
	clean := ui.NewMemo(func() *ui.Theme {
		base := orig.Get()
		if base == nil {
			return nil
		}
		return kankanTransparentSelectionThemeFor(base)
	})
	wrapItem := func(body func()) {
		el := theme.ScopeReader(orig).Style(s.Background(s.Transparent))
		if fillHeight {
			el.Style(s.Width(s.Fill), s.Height(s.Fill))
		} else {
			el.Style(s.Width(s.Fill))
		}
		el.Children(body)
	}
	root := theme.Scope(clean).Style(
		s.Background(s.Transparent), s.Grow(1), s.Width(s.Fill), s.MinHeight(0),
	)
	root.Children(func() {
		fn(wrapItem)
	})
}

// copyChannelText writes text to the clipboard and reports the result, as the
// channel and config context menus do. Success is only shown once the platform
// accepted the write; a missing UI context or a failed write reports the
// failure instead of claiming the text was copied.
func (a *app) copyChannelText(text, success string) {
	if strings.TrimSpace(text) == "" {
		a.setNotice(a.locText("无法写入剪贴板"), true)
		return
	}
	c := ui.Current()
	if c == nil {
		a.setNotice(a.locText("无法写入剪贴板"), true)
		return
	}
	c.WriteClipboardThen(text, func(err error) {
		if err != nil {
			a.setNotice(a.locText("无法写入剪贴板"), true)
			return
		}
		a.setNotice(a.locText(success), false)
	})
}

type pagesChannelsStatus uint8

const (
	pagesChannelsReady pagesChannelsStatus = iota
	pagesChannelsNoConfig
	pagesChannelsLoading
	pagesChannelsLoadError
	pagesChannelsMedia
)

// pagesChannelPageData is one Channels page projection: the listed items with
// their stable IDs and O(1) index, and the state the page shows around them.
type pagesChannelPageData struct {
	rev        uint64
	status     pagesChannelsStatus
	cfgID      string
	items      []model.Channel
	ids        []string
	index      map[string]int
	total      int
	filterMask uint8
	query      string
	filter     string
	identity   string
	emptyKey   string
}

// buildChannelsPageData computes the Channels page projection from the
// canonical model. It runs in a watch's apply, where lazy loading and model
// writes are expected.
func (a *app) buildChannelsPageData() pagesChannelPageData {
	extra := a.pagesExtra()
	d := pagesChannelPageData{
		status:     pagesChannelsReady,
		filterMask: extra.homeFilterMask,
		query:      a.searchQuery,
		filter:     a.selectedFilter,
	}
	cfg := a.activeConfig()
	if cfg == nil {
		d.status = pagesChannelsNoConfig
		return d
	}
	d.cfgID = cfg.ID
	d.total = len(cfg.Channels)
	if a.hasDispatcher() && a.store != nil && !a.channelsLoaded[cfg.ID] {
		if load := a.activeChannelLoad; load != nil && load.err != nil {
			d.status = pagesChannelsLoadError
			d.emptyKey = "读取配置内容失败："
		} else {
			d.status = pagesChannelsLoading
		}
		d.identity = cfg.ID
		return d
	}
	if a.configSupportsVODSeries(cfg) && a.isVODOrSeriesMode(cfg) {
		d.status = pagesChannelsMedia
		d.identity = cfg.ID + "\x00media"
		return d
	}
	if !a.isVODOrSeriesMode(cfg) {
		if _, ok := a.toolbarFilterStatsFor(cfg).groupLabels[a.selectedFilter]; a.selectedFilter != "" && !ok {
			a.selectedFilter = ""
			d.filter = ""
		}
	}
	proj := a.homeChannelsProjection(cfg)
	d.items, d.ids, d.index = proj.items, proj.itemIDs, proj.index
	d.rev = proj.rev
	d.identity = strings.Join([]string{cfg.ID, d.query, d.filter, extra.homeSortMode, strconv.Itoa(int(extra.homeFilterMask))}, "\x00")
	if len(d.items) == 0 {
		switch {
		case len(cfg.Channels) == 0:
			d.emptyKey = "当前配置暂无频道"
		case extra.homeFilterMask != 0:
			d.emptyKey = "暂无符合筛选条件的频道"
		case a.selectedFilter != "" && strings.TrimSpace(a.searchQuery) == "":
			d.emptyKey = "当前分类暂无频道"
		default:
			d.emptyKey = "暂无匹配频道"
		}
	}
	return d
}

// mountChannelsPage mounts the Channels page once, then follows the catalog
// revisions through separate watches: changeCatalog rebuilds the projection,
// while changeCatalogCards only wakes the cards' own bindings.
func (a *app) mountChannelsPage(w *windowSignals) {
	if w == nil {
		return
	}
	a.ensureCatalogSignals(w)
	ctx := ui.Current()
	tr := trFunc(w)
	data := ui.NewSignalFunc(pagesChannelPageData{rev: 0}, func(x, y pagesChannelPageData) bool {
		return x.rev == y.rev && x.status == y.status && x.cfgID == y.cfgID
	})
	cards := ui.NewSignal[uint64](0)
	probeEpoch := ui.NewSignal[uint64](1)
	syncNetSig := a.mountPageProbeNetSync(probeEpoch)
	syncPlayback := a.mountPlaybackPreviewWake(ctx, w, func() {
		probeEpoch.Update(func(v uint64) uint64 { return v + 1 })
	})
	batchMode := ui.NewSignal(a.batchSelectMode)
	settingsRev := ui.NewSignal[uint64](0)
	sel := pagesNewSelectionBridge(w.catalog.homeSelectedID, a.homeSelectedID)
	sel.watch(&a.homeSelectedID)
	batch := pagesNewBatchBridge(w.catalog.batchSelected, a)
	batch.watch(a)

	var expiry func()
	ui.OnCleanup(func() {
		if expiry != nil {
			expiry()
			expiry = nil
		}
	})
	apply := func() {
		sel.pull(a.homeSelectedID)
		batch.pull(a)
		pagesSyncSignal(batchMode, a.batchSelectMode)
		pagesSyncSignal(w.catalog.activeConfigID, a.activeConfigID)
		syncNetSig()
		extra := a.pagesExtra()
		produced := a.buildChannelsPageData()
		// A selected row the current listing (or its config) no longer shows
		// must not stay selected: Enter and the batch bar act on listed IDs.
		if (produced.status == pagesChannelsReady || produced.status == pagesChannelsNoConfig) && a.homeSelectedID != "" {
			if _, ok := produced.index[a.homeSelectedID]; !ok {
				a.homeSelectedID = ""
				sel.pull("")
			}
		}
		data.Set(produced)
		pagesSyncSignal(w.catalog.selectedFilter, a.selectedFilter)
		if expiry != nil {
			expiry()
			expiry = nil
		}
		if deadline := extra.homeProjUntil; !deadline.IsZero() && ctx != nil {
			delay := time.Until(deadline)
			if delay < 0 {
				delay = 0
			}
			expiry = ctx.After(delay, func() {
				expiry = nil
				a.publishUI(a.pagesProbeCompletionBits())
			})
		}
		syncPlayback()
	}
	a.watchWindowUI(w, changeCatalog|changeNavigation, apply)
	a.watchWindowUI(w, changeCatalogCards, func() {
		syncNetSig()
		cards.Update(func(v uint64) uint64 { return v + 1 })
		syncPlayback()
	})
	a.watchWindowUI(w, changeSettings, func() {
		syncNetSig()
		settingsRev.Update(func(v uint64) uint64 { return v + 1 })
	})

	a.mountRecentlyPlayedStrip(w)
	ui.DynamicOn(func() string { return w.catalog.activeConfigID.Get() }, func(string) {
		a.mountChannelsBody(w, tr, data, cards, probeEpoch, settingsRev, syncPlayback, batchMode.Get, sel, batch)
	})
}

// mountChannelsBody mounts the per-config part of the Channels page: the
// VOD/Series mode bar when the source offers one, and either the media catalog
// or the live channel list.
func (a *app) mountChannelsBody(w *windowSignals, tr func(string) func() string, data *ui.Signal[pagesChannelPageData], cards, probeEpoch, settingsRev *ui.Signal[uint64], syncPlayback func(), batchMode func() bool, sel *pagesSelectionBridge, batch *pagesBatchBridge) {
	cfg := a.activeConfig()
	media := cfg != nil && a.configSupportsVODSeries(cfg)
	var mode *ui.Signal[int]
	if media {
		mode = ui.NewSignal(a.vodSeries().activeTab)
		a.watchWindowUI(w, changeCatalog|changeNavigation, func() {
			pagesSyncSignal(mode, a.vodSeries().activeTab)
		})
		a.mountVODSeriesModeBar(w, cfg, mode)
	}
	showLive := func() bool {
		if !media {
			return true
		}
		return mode.Get() == homeModeLive
	}
	ui.Show(showLive, func() {
		a.mountLiveChannelsBody(w, tr, cfg, data, cards, probeEpoch, settingsRev, syncPlayback, batchMode, sel, batch)
	}, func() {
		ui.DynamicOn(func() int { return mode.Get() }, func(tab int) {
			switch tab {
			case homeModeVOD:
				a.mountVODCatalogPage(w, cfg, cards)
			case homeModeSeries:
				a.mountSeriesCatalogPage(w, cfg, cards)
			}
		})
	})
}

// mountLiveChannelsBody is the live part of the Channels page: the empty and
// loading states, the batch bar, and the virtualized channel collection.
func (a *app) mountLiveChannelsBody(w *windowSignals, tr func(string) func() string, cfg *model.Config, data *ui.Signal[pagesChannelPageData], cards, probeEpoch, settingsRev *ui.Signal[uint64], syncPlayback func(), batchMode func() bool, sel *pagesSelectionBridge, batch *pagesBatchBridge) {
	ui.Show(func() bool { return data.Get().status == pagesChannelsNoConfig }, func() {
		a.emptyCentered(func() {
			ui.Text(tr("请先添加并应用一个配置")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(15), s.FontWeight(600), s.TextColor(tk.TextHeading))
			}))
			ui.Row().Style(s.Align(s.Center), s.Gap(8), s.Margin(4, 0, 0, 0)).Children(func() {
				action.Button(tr("添加配置"), action.ButtonProps{Variant: action.Primary, Size: theme.Small}).OnClick(func() {
					a.openAddConfigModal(0)
				})
				// No label: the button's children below already render the text,
				// so passing it here too would draw "如何开始?" twice.
				helpBtn := action.StyleButton(ui.ButtonBase(), "", action.ButtonProps{Variant: action.Text, Size: theme.Small})
				helpBtn.Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Info) }))
				helpBtn.Children(func() {
					ui.Icon(lucide.CircleHelp()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(s.FontSize(14), s.TextColor(tk.Info))
					}))
					ui.Text(tr("如何开始?")).Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Info) }), s.SingleLine(true))
				})
				helpBtn.OnClick(func() {
					a.guideModalTitle = a.locText("如何开始?")
					a.guideModalOpen = true
					a.publishUI(changeModal)
				})
			})
		})
	})
	ui.Show(func() bool { return data.Get().status == pagesChannelsLoading }, func() {
		a.emptyCentered(func() {
			feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil)
			ui.Text(tr("加载中...")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(12), s.TextColor(tk.TextDescription))
			}))
		})
	})
	ui.Show(func() bool { return data.Get().status == pagesChannelsLoadError }, func() {
		a.emptyCentered(func() {
			// emptyKey already carries the "读取配置内容失败：" prefix for this
			// state; translating it as-is keeps the prefix from doubling.
			ui.Text(func() string { return tr(data.Get().emptyKey)() }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(14.5), s.TextColor(tk.TextHeading))
			}))
			action.Button(tr("重试"), action.ButtonProps{Size: theme.Small}).OnClick(func() {
				a.activeChannelLoad = nil
				a.activeConfig()
				a.publishUI(changeCatalog)
			})
		})
	})
	ready := func() bool { return data.Get().status == pagesChannelsReady }
	ui.Show(ready, func() {
		ui.Show(func() bool { return len(data.Get().items) > 0 }, func() {
			a.mountHomeBatchBar(w, tr, cfg, data, batchMode, batch)
			// Pass the config's ID, not "": playback routing, context menus, Edit
			// Channel, Channel Detail, favorites provenance, Share Link headers,
			// reorder, and delete all resolve channels through this ID.
			cfgID := ""
			if cfg != nil {
				cfgID = cfg.ID
			}
			a.mountChannelCollection(w, tr, cfg, cfgID, false, data, cards, probeEpoch, settingsRev, syncPlayback, batchMode, batch, sel)
		}, func() {
			a.mountChannelsEmptyState(tr, cfg, data)
		})
	})
	a.mountBatchMoveModal(w, tr)
}

// mountChannelsEmptyState renders the reason a live page lists nothing, with
// its reset affordances.
func (a *app) mountChannelsEmptyState(tr func(string) func() string, cfg *model.Config, data *ui.Signal[pagesChannelPageData]) {
	extra := a.pagesExtra()
	a.emptyCentered(func() {
		ui.Text(func() string { return tr(data.Get().emptyKey)() }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.FontSize(14.5), s.FontWeight(600), s.TextColor(tk.TextHeading))
		}))
		ui.Show(func() bool {
			d := data.Get()
			return d.total > 0 && (d.filter != "" || strings.TrimSpace(d.query) != "")
		}, func() {
			action.Button(tr("重置"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).Style(s.Margin(4, 0, 0, 0)).OnClick(func() {
				a.selectedFilter = ""
				a.searchQuery = ""
				a.pagesExtra().resetHomeSortAndFilters()
				a.publishUI(changeCatalog)
			})
		})
		ui.Show(func() bool { return data.Get().total > 0 && data.Get().filterMask != 0 }, func() {
			ui.Text(tr("部分频道可能尚未完成测速或预览探测")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(12), s.TextColor(tk.TextDescription))
			}))
			action.Button(tr("清除筛选"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).Style(s.Margin(4, 0, 0, 0)).OnClick(func() {
				extra.homeFilterMask = 0
				a.publishUI(changeCatalog)
			})
		})
		ui.Show(func() bool { return data.Get().total == 0 && isConfigWritable(cfg) }, func() {
			ui.Row().Style(s.Gap(8), s.Margin(4, 0, 0, 0)).Children(func() {
				action.Button(tr("添加单个频道"), action.ButtonProps{Variant: action.Primary, Size: theme.Small}).OnClick(func() {
					a.openAddChannelModalTab(cfg.ID, 0)
				})
				action.Button(tr("添加多个频道"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).OnClick(func() {
					a.openAddChannelModalTab(cfg.ID, 1)
				})
				action.Button(tr("添加融合频道"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).OnClick(func() {
					a.openAddChannelModalTab(cfg.ID, 2)
				})
			})
		})
	})
}

// mountHomeBatchBar renders the Channels page's batch action bar and binds its
// shortcuts while batch mode is on.
func (a *app) mountHomeBatchBar(w *windowSignals, tr func(string) func() string, cfg *model.Config, data *ui.Signal[pagesChannelPageData], batchMode func() bool, batch *pagesBatchBridge) {
	a.mountChannelBatchBar(w, tr, cfg, false, data, batchMode, batch)
}

// mountChannelBatchBar renders the shared batch action bar, shortcuts, and
// delete confirmation dialog for both Channels and Favorites pages.
func (a *app) mountChannelBatchBar(w *windowSignals, tr func(string) func() string, cfg *model.Config, isFavList bool, data *ui.Signal[pagesChannelPageData], batchMode func() bool, batch *pagesBatchBridge) {
	extra := a.pagesExtra()
	selectedCount := ui.NewMemo(func() int {
		d := data.Get()
		n := 0
		if batch.set != nil {
			_ = batch.set.Len()
			if isFavList {
				for _, ch := range d.items {
					if batch.set.Has(itemSelectionID(ch, true)) {
						n++
					}
				}
			} else {
				for _, id := range d.ids {
					if batch.set.Has(id) {
						n++
					}
				}
			}
		}
		return n
	})
	listedCount := ui.NewMemo(func() int { return len(data.Get().items) })
	exitBatch := func() {
		a.batchSelectMode = false
		a.clearBatchSelection()
		a.publishUI(changeNavigation | changeCatalog)
	}
	noSelection := func() bool { return selectedCount.Get() == 0 }
	openDeleteConfirm := func() {
		ids := a.materializeSelectedIDs(data.Peek().items, isFavList)
		extra.batchDeleteConfirmOpen = true
		extra.batchDeleteFav = isFavList
		if cfg != nil && !isFavList {
			extra.batchDeleteCfgID = cfg.ID
		} else {
			extra.batchDeleteCfgID = ""
		}
		extra.batchDeleteIDs = ids
		extra.batchDeleteCount = len(ids)
		a.publishUI(changeModal)
	}
	ui.Show(batchMode, func() {
		ui.Shortcut(0, ui.KeyEscape, func() {
			if !a.pageModalOpen() {
				exitBatch()
			}
		})
		ui.Shortcut(ui.Cmd, ui.KeyA, func() {
			if !a.pageModalOpen() {
				a.setListedChannelSelection(data.Peek().items, isFavList, true)
			}
		})
		ui.Row().Style(
			s.Width(s.Fill), s.NoShrink(true), s.Wrap(true), s.Padding(8, 16), s.Align(s.Center), s.Gap(8),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }),
		).Children(func() {
			ui.Text(func() string {
				return fmt.Sprintf(tr("已选 %d / %d 个频道")(), selectedCount.Get(), listedCount.Get())
			}).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(12.5), s.FontWeight(500), s.TextColor(tk.Text))
			}), s.SingleLine(true), s.Grow(1))
			lobeButton(tr("全选当前"), action.ButtonProps{Variant: action.Filled, Size: theme.Small}, func() bool {
				return listedCount.Get() == 0 || selectedCount.Get() == listedCount.Get()
			}).OnClick(func() { a.setListedChannelSelection(data.Peek().items, isFavList, true) })
			lobeButton(tr("取消全选"), action.ButtonProps{Variant: action.Default, Size: theme.Small}, noSelection).OnClick(func() {
				a.setListedChannelSelection(data.Peek().items, isFavList, false)
			})
			lobeButton(tr("反选"), action.ButtonProps{Variant: action.Default, Size: theme.Small}, func() bool {
				return listedCount.Get() == 0
			}).OnClick(func() { a.invertListedChannelSelection(data.Peek().items, isFavList) })
			lobeButton(tr("刷新预览图"), action.ButtonProps{Variant: action.Default, Size: theme.Small}, noSelection).OnClick(func() {
				a.refreshListedPreviews(cfg, previewRefreshSelected)
			})
			lobeButton(tr("导出 M3U"), action.ButtonProps{Variant: action.Default, Size: theme.Small}, noSelection).OnClick(func() {
				a.exportSelectedChannelsM3UAsync(cfg, a.materializeSelectedChannels(data.Peek().items, isFavList))
			})
			mountDelBtn := func() {
				delBtn := lobeButton(tr("删除选中"), action.ButtonProps{Variant: action.Default, Size: theme.Small}, noSelection)
				delBtn.Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Error) }))
				delBtn.OnClick(openDeleteConfirm)
			}
			if isFavList {
				mountDelBtn()
			} else {
				ui.Show(func() bool { return isConfigWritable(cfg) }, func() {
					lobeButton(tr("移动分组..."), action.ButtonProps{Variant: action.Default, Size: theme.Small}, noSelection).OnClick(func() {
						a.openBatchMoveDialog(cfg.ID, data.Peek().items)
						a.publishUI(changeModal)
					})
					mountDelBtn()
				})
			}
			action.Button(tr("完成"), action.ButtonProps{Variant: action.Primary, Size: theme.Small}).OnClick(exitBatch)
		})
		layout.Divider(layout.DividerProps{})
	})
	a.mountBatchDeleteConfirmFor(w, tr, extra, isFavList)
}

func (a *app) mountBatchDeleteConfirmFor(w *windowSignals, tr func(string) func() string, extra *pagesExtraState, isFavList bool) {
	open := ui.NewSignal(extra.batchDeleteConfirmOpen && extra.batchDeleteFav == isFavList)
	a.watchWindowUI(w, changeModal, func() {
		want := extra.batchDeleteConfirmOpen && extra.batchDeleteFav == isFavList
		if open.Peek() != want {
			open.Set(want)
		}
	})
	modalKey := "modal-batch-delete-chs"
	if isFavList {
		modalKey = "modal-batch-delete-favs"
	}
	a.mountDestructiveConfirm(tr, open, modalKey,
		func() string { return a.locText("删除选中频道？") },
		func() string {
			return fmt.Sprintf(a.locText("删除后无法恢复，确定删除选中的 %d 个频道吗？"), extra.batchDeleteCount)
		},
		func() string { return a.locText("确认删除") },
		func() {
			if extra.batchDeleteConfirmOpen {
				a.clearBatchDeleteConfirm(extra)
				a.publishUI(changeModal)
			}
		},
		func() {
			if isFavList {
				if err := a.batchDeleteFavorites(slices.Clone(extra.batchDeleteIDs)); err != nil {
					a.noticeChannelStoreWriteRefusal(err)
				}
				return
			}
			ids := make(map[string]bool, len(extra.batchDeleteIDs))
			for _, id := range extra.batchDeleteIDs {
				ids[id] = true
			}
			target := a.findConfigByID(extra.batchDeleteCfgID)
			if target == nil {
				a.clearBatchDeleteConfirm(extra)
				return
			}
			if a.store != nil && a.hasDispatcher() {
				rev := a.batchSelectionRev
				removed := 0
				a.mutateStoredChannels(target.ID, func(cp *model.Config) error {
					before := len(cp.Channels)
					cp.Channels = slices.DeleteFunc(cp.Channels, func(ch model.Channel) bool { return ids[ch.EntryID()] })
					removed = before - len(cp.Channels)
					if removed == 0 {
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
		})
}

// mountBatchMoveModal mounts the batch move-group dialog for the Channels
// page, whose open signal follows the modal model.
func (a *app) mountBatchMoveModal(w *windowSignals, tr func(string) func() string) {
	extra := a.pagesExtra()
	if w.modal.batchMoveOpen == nil {
		w.modal.batchMoveOpen = ui.NewSignal(a.batchMoveModalOpen)
	}
	open := w.modal.batchMoveOpen
	a.watchWindowUI(w, changeModal, func() {
		if open.Peek() != a.batchMoveModalOpen {
			open.Set(a.batchMoveModalOpen)
		}
	})
	group := ui.NewSignal(a.batchMoveGroup)
	errSig := ui.NewSignal(extra.batchMoveError)
	ui.Watch(open.Get, func(on, _ bool) {
		if on {
			group.Set(a.batchMoveGroup)
			errSig.Set(extra.batchMoveError)
		}
	})
	ui.Watch(group.Get, func(v, _ string) { a.batchMoveGroup = v })
	ui.Watch(errSig.Get, func(v, _ string) { extra.batchMoveError = v })
	onDismiss := func() {
		if a.batchMoveModalOpen {
			a.closeBatchMoveDialog()
			a.publishUI(changeModal)
		}
	}
	confirm := func() {
		a.batchMoveGroup = group.Peek()
		a.confirmBatchMoveDialog()
		errSig.Set(extra.batchMoveError)
		if !a.batchMoveModalOpen {
			open.Set(false)
			a.publishUI(changeModal)
		}
	}
	lobeModalKeyed("modal-batch-move", open, onDismiss, func() {
		ui.Column().Style(s.Dynamic(func() s.Attr {
			winW := float32(0)
			if w.size != nil {
				winW = w.size.Get().Width
			}
			width := float32(360)
			if winW > 0 {
				width = min(width, max(float32(320), winW-48))
			}
			return s.Width(width)
		}), s.Gap(12)).Children(func() {
			lobeModalHeader(func() string { return a.locText("批量移动分组") }, nil, "batch-move-cancel", func() string { return a.locText("取消") }, onDismiss)
			ui.Field(a.locText("目标分组名称"), func() {
				in := lobeInput(group, func() string { return a.locText("例如：央视频道") }, nil, func() bool { return errSig.Get() != "" })
				in.OnChange(func() { errSig.Set("") })
				in.AutoFocus()
				in.OnSubmit(confirm)
			}).Error(func() string { return errSig.Get() })
			ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
				lobeButton(tr("移动"), action.ButtonProps{Variant: action.Primary}, func() bool {
					return len(extra.batchMoveIDs) == 0
				}).OnClick(confirm)
			})
		})
	})
}

// pagesGridMode is the structural state of one channel collection: whether the
// page is in batch mode, whether rows may be dragged, and which layout shows.
type pagesGridMode struct {
	batch     bool
	reorder   bool
	layout    string
	showGroup bool
}

// pagesGridEnv bundles what every channel cell needs.
type pagesGridEnv struct {
	cfg          *model.Config
	cfgID        string
	prefix       string
	isFavList    bool
	data         *ui.Signal[pagesChannelPageData]
	cards        *ui.Signal[uint64]
	probeEpoch   *ui.Signal[uint64]
	settingsRev  *ui.Signal[uint64]
	syncPlayback func()
	// favRev follows the window's favorites generation so a heart icon on an
	// already-mounted card flips as soon as a favorite toggles.
	favRev   *ui.Signal[uint64]
	batchSet *ui.Set[string]
	// batchOn follows the page's batch-mode signal. The wrapper and cards stay
	// mounted in normal view, so their marquee registrations follow it instead
	// of the mount: leaving batch mode empties the page's registries even when
	// the page itself stays.
	batchOn func() bool
	tr      func(string) func() string
	ms      *ui.Signal[pagesMarqueeState]
	box     *ui.Signal[ui.Rect]
}

// mountChannelCollection mounts one channel grid whose structure follows the
// grid mode: Select in normal mode, SelectMany in batch mode, Reorder only
// when the whole unfiltered list is shown.
func (a *app) mountChannelCollection(w *windowSignals, tr func(string) func() string, cfg *model.Config, cfgID string, isFavList bool, data *ui.Signal[pagesChannelPageData], cards, probeEpoch, settingsRev *ui.Signal[uint64], syncPlayback func(), batchMode func() bool, batch *pagesBatchBridge, sel *pagesSelectionBridge) {
	// Home and Favorites can mount the same collection type; each page owns its
	// own marquee registries under a distinct prefix so one page's painted boxes
	// can never be hit-tested by the other's drag.
	prefix := "home"
	if isFavList {
		prefix = "fav"
	}
	env := &pagesGridEnv{
		cfg: cfg, cfgID: cfgID, prefix: prefix, isFavList: isFavList,
		data: data, cards: cards, probeEpoch: probeEpoch, settingsRev: settingsRev,
		syncPlayback: syncPlayback,
		favRev:       w.catalog.favoritesRev,
		batchSet:     batch.set, batchOn: batchMode, tr: tr,
		// The wrapper's registration effect aborts a drag this wrapper owns when
		// batch mode leaves, so those two drag-state signals are written in an
		// owned scope; they are private to the marquee and have no other writers
		// in that scope.
		ms:  ui.NewSignal(pagesMarqueeState{}).OwnedWrite(),
		box: ui.NewSignal(ui.Rect{}).OwnedWrite(),
	}
	// The page's marquee registries live on the app, outside this branch's
	// elements, and each mounted wrapper, card and exclusion control drops its
	// own entry in an element-owned ui.OnCleanup when it unmounts. Nothing wipes
	// a whole prefix here: a rebuilt branch (a language or config switch) mounts
	// its replacement before this one disposes, so a prefix-wide delete would
	// wipe the new branch's live registrations.
	mode := ui.NewMemo(func() pagesGridMode {
		d := data.Get()
		_ = settingsRev.Get()
		reorder := false
		if !isFavList {
			extra := a.pagesExtra()
			reorder = a.activeTab != "search" && isConfigWritable(cfg) && strings.TrimSpace(d.query) == "" &&
				d.filter == "" && !extra.hasHomeSortOrFilter()
		}
		return pagesGridMode{
			batch:     batchMode(),
			reorder:   reorder,
			layout:    a.settings.listStyle,
			showGroup: a.settings.showGroup && (cfg == nil || !cfg.HideGroup()),
		}
	})
	ui.DynamicOn(func() pagesGridMode { return mode.Get() }, func(m pagesGridMode) {
		a.mountMarqueeWrapper(env, m.batch, func() {
			a.mountChannelGridFor(env, m, sel)
		})
	})
}

// mountChannelGridFor mounts the channel list in one of the three APTV layouts,
// all of them virtualized grids keyed by the channel's stable ID.
func (a *app) mountChannelGridFor(env *pagesGridEnv, mode pagesGridMode, sel *pagesSelectionBridge) {
	items := func() []model.Channel { return env.data.Get().items }
	key := func(ch model.Channel) string { return itemSelectionID(ch, env.isFavList) }
	switch mode.layout {
	case "单列表", "列表":
		a.mountChannelTwoColGrid(env, mode, sel, items, key)
	case "简洁":
		a.mountChannelSimpleGrid(env, mode, sel, items, key)
	default:
		a.mountChannelCardGrid(env, mode, sel, items, key)
	}
}

// pagesApplyGridSelection attaches the shared selection contracts to a grid:
// the single selection signal, the batch set in batch mode, activation and
// reorder behind the stale-drop guard.
func pagesApplyGridSelection(a *app, env *pagesGridEnv, mode pagesGridMode, sel *pagesSelectionBridge, grid *ui.GridElement[model.Channel, string], guard *dragOrderGuard) {
	grid.Select(sel.sig)
	if mode.batch && env.batchSet != nil {
		grid.SelectMany(env.batchSet)
	}
	grid.OnActivate(func(ch model.Channel) {
		if a.batchSelectMode && env.batchSet != nil {
			env.batchSet.Toggle(itemSelectionID(ch, env.isFavList))
			return
		}
		a.pagesOpenChannel(env, ch)
	})
	grid.ItemLabel(func(ch model.Channel) string { return ch.Name() })
	if mode.reorder {
		grid.Reorder(func(rows []int, to int) {
			d := env.data.Peek()
			if guard != nil && !guard.acceptDrop(d.ids) {
				return
			}
			a.reorderListedItems(env.cfgID, d.items, env.isFavList, rows, to)
		})
		if guard != nil {
			grid.ObserveInput(guard.observe)
		}
	}
}

// pagesOpenChannel opens a listed channel at its index in the page's current
// projection.
func (a *app) pagesOpenChannel(env *pagesGridEnv, ch model.Channel) {
	d := env.data.Peek()
	idx := d.index[itemSelectionID(ch, env.isFavList)]
	a.openListedChannel(env.cfgID, env.isFavList, ch, d.items, idx)
}

// pagesChannelMenu builds a channel card's secondary-click menu against the
// page's current projection.
func (a *app) pagesChannelMenu(m *ui.Menu, env *pagesGridEnv, ch model.Channel) {
	d := env.data.Peek()
	eid := itemSelectionID(ch, env.isFavList)
	a.buildChannelMenu(m, env.cfgID, ch, d.items, d.index[eid], env.isFavList)
}

// pagesCardFavorite reports whether the channel is a favorite and follows the
// window's favorites generation, so a heart already on screen flips as soon as
// the favorite toggles.
func (a *app) pagesCardFavorite(env *pagesGridEnv, ch model.Channel) bool {
	if env.favRev != nil {
		_ = env.favRev.Get()
	}
	return a.isChannelFavorited(env.cfg, ch)
}

// mountCardProbe schedules the card's preview, resolution and latency for as
// long as the card stays mounted. probeKey is the card's reactive probe-key
// reader so network changes, bounded-queue evictions, manual refreshes, cache
// clears, pause/resume and post-playback wakes all resolve the current key
// without re-warming >96 disk covers or re-running permanently failing streams.
func (a *app) mountCardProbe(env *pagesGridEnv, ch model.Channel, probeKey func() string) {
	if env.probeEpoch == nil {
		return
	}
	a.mountChannelCardProbe(env.cfg, ch, probeKey, env.probeEpoch, env.cards, env.settingsRev, env.syncPlayback)
}

// wakeLatencySlotProbes is the preview manager's slot-freed wake: an automatic
// latency probe was dropped because every slot was busy, so republish the card
// bindings once a slot frees and let every still-unsettled row request again.
// This is the only wake a row gets when the probe holding its slot was canceled
// (Clear Preview Cache), because a canceled probe reports no completion.
func (a *app) wakeLatencySlotProbes() {
	a.dispatchUIQuiet(func() uiChange { return a.pagesProbeCompletionBits() })
}

// mountChannelCardProbe schedules preview and latency probes for one mounted
// card across any surface (Home, Favorites, Global Search). Once a card's
// thumbnail or latency probe settles for the current (key, cache/refresh
// generation) — whether it hit memory, promoted from disk, succeeded or failed
// — it stays settled through subsequent changeCatalogCards ticks so >96
// visible disk covers never LRU-thrash and permanently failing streams never
// restart the capture queue after their cooldown expires. Only evicted jobs
// (whose completion callback never ran) retry on later completions, and only
// explicit key/cache/manual-refresh/settings/playback-stop transitions reset
// the card for another turn.
func (a *app) mountChannelCardProbe(cfg *model.Config, ch model.Channel, probeKey func() string, epoch, cards, settingsRev *ui.Signal[uint64], syncPlayback func()) {
	if a.previewMgr == nil || probeKey == nil {
		return
	}
	a.previewMgr.SetLatencySlotWake(a.wakeLatencySlotProbes)
	extra := a.pagesExtra()
	lastKey := ""
	lastBmGen := a.thumbBitmapGen
	lastThumbRefresh := extra.thumbRefreshRev
	lastLatRefresh := extra.latencyRefreshRev
	lastClearRev := a.previewMgr.ClearRev()
	thumbSettled := &atomic.Bool{}
	latSettled := &atomic.Bool{}
	diskWarmed := false

	wake := func() {
		key := probeKey()
		if key == "" || a.previewMgr == nil || !a.isLiveUI() || a.previewPaused {
			return
		}
		ex := a.pagesExtra()
		keyChanged := key != lastKey
		// Clear Preview Cache empties both the thumbnail and latency caches:
		// resetting the settled flags here makes an already-mounted card probe
		// again on the changeCatalogCards tick, instead of keeping a badge whose
		// cache entry is gone.
		clearRev := a.previewMgr.ClearRev()
		clearChanged := clearRev != lastClearRev
		if clearChanged {
			lastClearRev = clearRev
		}
		if keyChanged || a.thumbBitmapGen != lastBmGen || ex.thumbRefreshRev != lastThumbRefresh || clearChanged {
			lastBmGen = a.thumbBitmapGen
			lastThumbRefresh = ex.thumbRefreshRev
			thumbSettled = &atomic.Bool{}
			diskWarmed = false
		}
		if keyChanged || ex.latencyRefreshRev != lastLatRefresh || clearChanged {
			lastLatRefresh = ex.latencyRefreshRev
			latSettled = &atomic.Bool{}
		}
		lastKey = key

		noPreview, hideDelay := a.channelDisplayPolicy(cfg, ch)
		wantThumb := !thumbSettled.Load() && a.settings.showPreview && !noPreview
		wantLat := !latSettled.Load() && a.settings.showDelay && !hideDelay
		if !wantThumb && !wantLat {
			return
		}

		manualRefresh := wantThumb && a.hasManualPreviewKey(cfg, key)
		if a.isActivePlaybackBlockingBackgroundPreview() && !manualRefresh {
			if syncPlayback != nil {
				syncPlayback()
			}
			if wantThumb && !diskWarmed {
				diskWarmed = true
				settled := thumbSettled
				if _, cached := a.previewMgr.GetMemoryThumbnail(key); cached {
					settled.Store(true)
				} else {
					a.warmChannelCardPreview(cfg, ch, key, func() { settled.Store(true) })
				}
			}
			return
		}

		if wantThumb && !manualRefresh && a.previewMgr.IsThumbnailCooling(key) {
			thumbSettled.Store(true)
			wantThumb = false
		}
		if wantLat {
			if _, cached := a.previewMgr.GetLatency(key); cached {
				latSettled.Store(true)
				wantLat = false
			}
		}
		if !wantThumb && !wantLat {
			return
		}
		tSettled := thumbSettled
		lSettled := latSettled
		var onThumb, onLat func()
		if wantThumb {
			onThumb = func() { tSettled.Store(true) }
		}
		if wantLat {
			onLat = func() { lSettled.Store(true) }
		}
		a.requestChannelProbeKeyedSettled(cfg, ch, key, wantThumb, wantLat, false, false, false, 0, onThumb, onLat)
	}

	if epoch != nil {
		ui.Watch(epoch.Get, func(_, _ uint64) { wake() })
	} else {
		wake()
	}
	if cards != nil {
		first := true
		ui.Watch(cards.Get, func(_, _ uint64) {
			if first {
				first = false
				return
			}
			wake()
		})
	}
	if settingsRev != nil {
		first := true
		ui.Watch(settingsRev.Get, func(_, _ uint64) {
			if first {
				first = false
				return
			}
			wake()
		})
	}
}

// warmChannelCardPreview promotes a card's disk-cached frame into memory while
// the player owns the network. It never spawns FFmpeg or a network probe. Its
// completion marks onSettled synchronously before waking card bindings through
// changeCatalogCards, unless a Clear Preview Cache / low-memory flush landed
// since the request.
func (a *app) warmChannelCardPreview(cfg *model.Config, ch model.Channel, probeKey string, onSettled func()) {
	noPreview, _ := a.channelDisplayPolicy(cfg, ch)
	if probeKey == "" || a.previewMgr == nil || !a.settings.showPreview || noPreview {
		return
	}
	if _, cached := a.previewMgr.GetMemoryThumbnail(probeKey); cached {
		if onSettled != nil {
			onSettled()
		}
		return
	}
	bmGen := a.thumbBitmapGen
	a.previewMgr.RequestDiskWarmup(probeKey, func() {
		if onSettled != nil {
			onSettled()
		}
		a.dispatchUIQuiet(func() uiChange {
			if a.thumbBitmapGen != bmGen {
				return 0
			}
			return changeCatalogCards
		})
	})
}

// mountChannelLatencyProbe schedules the 简洁 row's latency badge for its
// lifetime: at mount, on a network-signature/post-playback epoch, on settings
// changes, and on capture completions for evicted probes while keeping settled
// rows idle.
func (a *app) mountChannelLatencyProbe(env *pagesGridEnv, ch model.Channel, probeKey func() string) {
	if env.probeEpoch == nil || probeKey == nil {
		return
	}
	if a.previewMgr != nil {
		a.previewMgr.SetLatencySlotWake(a.wakeLatencySlotProbes)
	}
	lastKey := ""
	lastLatRefresh := a.pagesExtra().latencyRefreshRev
	lastClearRev := a.previewMgr.ClearRev()
	latSettled := &atomic.Bool{}

	kick := func() {
		key := probeKey()
		if key == "" || a.previewMgr == nil || !a.isLiveUI() || a.previewPaused {
			return
		}
		ex := a.pagesExtra()
		clearRev := a.previewMgr.ClearRev()
		clearChanged := clearRev != lastClearRev
		if clearChanged {
			lastClearRev = clearRev
		}
		if key != lastKey || ex.latencyRefreshRev != lastLatRefresh || clearChanged {
			lastKey = key
			lastLatRefresh = ex.latencyRefreshRev
			latSettled = &atomic.Bool{}
		}
		_, hideDelay := a.channelDisplayPolicy(env.cfg, ch)
		if latSettled.Load() || !a.settings.showDelay || hideDelay {
			return
		}
		if a.isActivePlaybackBlockingBackgroundPreview() {
			if env.syncPlayback != nil {
				env.syncPlayback()
			}
			return
		}
		if _, cached := a.previewMgr.GetLatency(key); cached {
			latSettled.Store(true)
			return
		}
		settled := latSettled
		a.requestChannelProbeKeyedSettled(env.cfg, ch, key, false, true, false, false, false, 0, nil, func() {
			settled.Store(true)
		})
	}
	ui.Watch(env.probeEpoch.Get, func(_, _ uint64) { kick() })
	if env.cards != nil {
		first := true
		ui.Watch(env.cards.Get, func(_, _ uint64) {
			if first {
				first = false
				return
			}
			kick()
		})
	}
	if env.settingsRev != nil {
		first := true
		ui.Watch(env.settingsRev.Get, func(_, _ uint64) {
			if first {
				first = false
				return
			}
			kick()
		})
	}
}

// mountGridIdentityWatch scrolls a grid back to its start whenever the list's
// identity (config, query, filter, sort) changes.
func (a *app) mountGridIdentityWatch(data *ui.Signal[pagesChannelPageData], grid *ui.GridElement[model.Channel, string]) {
	identity := ui.NewMemo(func() string { return data.Get().identity })
	ui.Watch(identity.Get, func(v, prev string) {
		if v != prev {
			grid.ScrollTo(0, s.Start)
		}
	})
}

func (a *app) mountChannelGridView(env *pagesGridEnv, mode pagesGridMode, sel *pagesSelectionBridge, items func() []model.Channel, key func(model.Channel) string, cellW, cellH float32, renderItem func(ch model.Channel, r ui.ListRow, eid string, probeKey func() string, badges *ui.Memo[pagesCardBadges])) {
	guard := &dragOrderGuard{}
	ui.WatchFunc(env.data.Get, func(d, _ pagesChannelPageData) { guard.setRenderedWithRev(d.ids, d.rev) }, nil)
	var grid *ui.GridElement[model.Channel, string]
	mountTransparentSelectionTheme(env.tr, true, func(wrapItem func(func())) {
		grid = ui.GridView(items, key, func(ch model.Channel, r ui.ListRow) {
			wrapItem(func() {
				eid := itemSelectionID(ch, env.isFavList)
				probeKey := ui.NewMemo(func() string {
					if env.probeEpoch != nil {
						_ = env.probeEpoch.Get()
					}
					return a.channelProbeCacheKeyCached(env.cfg, ch, eid)
				})
				badges := a.pagesCardBadgeState(env.cfg, ch, probeKey.Get, env.cards, env.settingsRev)
				renderItem(ch, r, eid, probeKey.Get, badges)
			})
		}).CellSize(cellW, cellH)
		pagesApplyGridSelection(a, env, mode, sel, grid, guard)
		a.mountGridIdentityWatch(env.data, grid)
	})
}

func (a *app) mountChannelBatchCheckbox(env *pagesGridEnv, ch model.Channel, eid string) {
	checked := ui.NewSignal(env.batchSet.PeekHas(eid))
	ui.Watch(func() bool { return env.batchSet.Has(eid) }, func(v, _ bool) {
		if checked.Peek() != v {
			checked.Set(v)
		}
	})
	cb := choice.Checkbox(checked, "", choice.CheckboxProps{Size: 15}).Label(func() string {
		return env.tr("勾选")() + " " + ch.Name()
	})
	cb.OnChange(func() { env.batchSet.Set(eid, checked.Peek()) })
	a.registerMarqueeExclude(env.prefix, cb, env.batchOn)
}

func (a *app) wireChannelPlayTrigger(env *pagesGridEnv, mode pagesGridMode, ch model.Channel, eid string, btn ui.Element) {
	btn.OnClick(func() {
		if a.consumeMarqueeClickSuppress() {
			return
		}
		if mode.batch {
			env.batchSet.Toggle(eid)
			return
		}
		a.pagesOpenChannel(env, ch)
	})
	btn.OnPointer(func(ev ui.PointerEvent) { a.marqueeDragMove(env, ev) })
}

func pagesSelectableRowStyle(r ui.ListRow, pad, gap s.Attr) s.Attr {
	return s.Of(
		s.Width(s.Fill), s.Height(s.Fill), pad, s.Align(s.Center), gap, s.BorderWidth(1),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.Radius(tk.BorderRadius), s.Background(tk.BgContainer), s.BorderColor(tk.BorderSecondary),
				s.Hover(s.Background(tk.FillTertiary)),
				s.GroupPressed(s.Background(tk.FillSecondary)),
			)
		}),
		s.Dynamic(func() s.Attr {
			if r.Selected() {
				return s.Of(s.BorderWidth(1.5), s.BorderColor(s.Palette.Accent))
			}
			return s.Attr{}
		}),
	)
}

func mountFavHeartIcon(size float32) {
	ui.Icon(iconHeart).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
		return s.Of(s.FontSize(size), s.TextColor(tk.Error))
	}), s.NoShrink(true))
}

func mountCardDarkPill(text any, fontSize float32, weight int, alpha float32, boxAttrs ...s.Attr) {
	attrs := append([]s.Attr{
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusXS) }),
		s.Background(s.RGBA(0, 0, 0, alpha)),
	}, boxAttrs...)
	ui.Box().Style(attrs...).Children(func() {
		textAttrs := []s.Attr{s.FontSize(fontSize), s.FontWeight(weight), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true)}
		switch v := text.(type) {
		case string:
			ui.Text(v).Style(textAttrs...)
		case func() string:
			ui.Text(v).Style(append(textAttrs, s.Font("monospace"))...)
		}
	})
}

func mountChannelInlineBadges(badges *ui.Memo[pagesCardBadges]) {
	ui.Show(func() bool { return badges.Get().ipv6 }, func() {
		lobeTag("IPv6", display.TagBlue, display.TagFilled).Style(s.NoShrink(true))
	})
	ui.Show(func() bool { return badges.Get().resLabel != "" }, func() {
		display.Tag(func() string { return badges.Get().resLabel }, display.TagProps{Color: display.TagInfo, Variant: display.TagFilled})
	})
	ui.Dynamic(func() {
		if v := badges.Get(); v.hasLat {
			display.Tag(v.latLabel, pagesLatencyTag(v))
		}
	})
}

// mountChannelCardGrid is the 宫格 layout: a 16:9 thumbnail card with corner
// badges and a clean title row.
func (a *app) mountChannelCardGrid(env *pagesGridEnv, mode pagesGridMode, sel *pagesSelectionBridge, items func() []model.Channel, key func(model.Channel) string) {
	a.mountChannelGridView(env, mode, sel, items, key, 208, 152, func(ch model.Channel, r ui.ListRow, eid string, probeKey func() string, badges *ui.Memo[pagesCardBadges]) {
		a.mountCardProbe(env, ch, probeKey)
		var shownLogo *ui.Memo[bool]
		groupMaxW := float32(92)
		if ch.SubChannelCount() > 0 {
			groupMaxW = 56
		}
		outer := ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center))
		a.registerMarqueeCard(env.prefix, eid, outer, env.batchOn)
		outer.ContextMenu(func(m *ui.Menu) { a.pagesChannelMenu(m, env, ch) })
		outer.Children(func() {
			ui.Column().Style(s.Width(s.Fill), s.MaxWidth(channelCardMaxWidth), s.Height(s.Fill), s.Gap(6)).Children(func() {
				playBtn := ui.ButtonBase().Label(func() string { return env.tr("播放")() + " " + ch.Name() }).Style(
					s.Width(s.Fill), s.AspectRatio(16.0/9), s.NoShrink(true), s.Padding(0), s.Radius(10), s.Overflow(s.Clip), s.Cursor(s.CursorPointer),
					s.BorderWidth(1),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(s.BorderColor(tk.BorderSecondary), s.Hover(s.BorderColor(tk.Border)), s.Pressed(s.BorderColor(tk.TextTertiary)))
					}),
					s.Dynamic(func() s.Attr {
						if r.Selected() {
							return s.Of(s.BorderWidth(1.5), s.BorderColor(s.Palette.Accent))
						}
						return s.Attr{}
					}),
				)
				playBtn.Children(func() {
					ui.Box().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
						shownLogo = a.mountChannelCardThumbnail(env.cfg, ch, probeKey, env.cards, env.settingsRev)
						ui.Box().Style(
							s.Position(s.Absolute), s.Top(0), s.Right(0), s.Bottom(0), s.Left(0),
							theme.Style(func(tk *theme.Tokens) s.Attr {
								return s.Of(s.GroupHover(s.Background(tk.Text.Alpha(0.04))), s.GroupPressed(s.Background(tk.Text.Alpha(0.08))))
							}),
							s.Dynamic(func() s.Attr {
								if r.Selected() {
									return s.Background(s.Palette.Accent.Alpha(0.12))
								}
								return s.Attr{}
							}),
						)
						mountCardTopRightBadges(badges)
						ui.Row().Style(s.Position(s.Absolute), s.Bottom(6), s.Left(6), s.Align(s.Center), s.Gap(4)).Children(func() {
							mountCardDarkPill(func() string { return channelOrdinalLabel(r.Index() + 1) }, 10, 600, 0.58, s.Padding(1, 5))
							ui.Show(func() bool { return badges.Get().ipv6 }, func() {
								mountCardDarkPill("IPv6", 9.5, 600, 0.62, s.Padding(1, 5))
							})
						})
						ui.Show(func() bool { return mode.showGroup || ch.SubChannelCount() > 0 }, func() {
							ui.Row().Style(s.Position(s.Absolute), s.Bottom(6), s.Right(6), s.Align(s.Center), s.Gap(4)).Children(func() {
								ui.Show(func() bool { return mode.showGroup }, func() {
									mountCardDarkPill(ch.Group(), 10, 500, 0.62, s.MaxWidth(groupMaxW), s.Overflow(s.Clip), s.Padding(1, 6))
								})
								ui.Show(func() bool { return ch.SubChannelCount() > 0 }, func() {
									ui.Box().Style(
										s.NoShrink(true), s.Padding(1, 5),
										theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusXS) }),
										s.Background(s.RGBA(0, 0, 0, 0.62)),
									).Children(func() {
										ui.Text(func() string {
											return fmt.Sprintf(env.tr("%d 线路")(), ch.SubChannelCount()+1)
										}).Style(s.FontSize(10), s.FontWeight(500), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
									})
								})
							})
						})
					})
				})
				a.wireChannelPlayTrigger(env, mode, ch, eid, playBtn)
				ui.Row().Style(s.Width(s.Fill), s.Height(24), s.Align(s.Center), s.Padding(0, 2), s.Gap(6), s.NoShrink(true)).Children(func() {
					if mode.batch {
						a.mountChannelBatchCheckbox(env, ch, eid)
					}
					titleBtn := ui.ButtonBase().Label(func() string { return ch.Name() }).Style(
						s.Direction(s.Horizontal), s.Grow(1), s.MinWidth(0), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Start), s.Gap(6),
						s.Padding(0), s.Cursor(s.CursorPointer),
					)
					titleBtn.Children(func() {
						ui.Text(ch.Name()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(s.FontSize(13), s.FontWeight(600), s.TextColor(tk.TextHeading))
						}), s.SingleLine(true), s.Grow(1), s.MinWidth(0))
						ui.Show(func() bool { return a.pagesCardFavorite(env, ch) }, func() { mountFavHeartIcon(12) })
						ui.Show(func() bool { return !shownLogo.Get() }, func() {
							a.mountChannelCardLogo(env.cfg, ch, env.cards)
						})
					})
					a.wireChannelPlayTrigger(env, mode, ch, eid, titleBtn)
				})
			})
		})
	})
}

// mountChannelTwoColGrid is the 单列表 layout: wide horizontal cards with the
// thumbnail on the left and the title and badges on the right.
func (a *app) mountChannelTwoColGrid(env *pagesGridEnv, mode pagesGridMode, sel *pagesSelectionBridge, items func() []model.Channel, key func(model.Channel) string) {
	a.mountChannelGridView(env, mode, sel, items, key, 340, 74, func(ch model.Channel, r ui.ListRow, eid string, probeKey func() string, badges *ui.Memo[pagesCardBadges]) {
		a.mountCardProbe(env, ch, probeKey)
		card := ui.Row().Style(pagesSelectableRowStyle(r, s.Padding(8, 10), s.Gap(10)))
		a.registerMarqueeCard(env.prefix, eid, card, env.batchOn)
		card.ContextMenu(func(m *ui.Menu) { a.pagesChannelMenu(m, env, ch) })
		card.Children(func() {
			if mode.batch {
				a.mountChannelBatchCheckbox(env, ch, eid)
			}
			playArea := ui.ButtonBase().Label(func() string { return env.tr("播放")() + " " + ch.Name() }).Style(
				s.Direction(s.Horizontal), s.Grow(1), s.MinWidth(0), s.Overflow(s.Clip),
				s.Align(s.Center), s.Justify(s.Start), s.Gap(10), s.Padding(0), s.Cursor(s.CursorPointer),
			)
			playArea.Children(func() {
				ui.Box().Style(
					s.Width(94), s.Height(54), s.NoShrink(true), s.Overflow(s.Clip), s.BorderWidth(1),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(s.Radius(tk.BorderRadiusSM), s.Background(tk.FillTertiary), s.BorderColor(tk.BorderSecondary))
					}),
				).Children(func() {
					a.mountChannelCardThumbnail(env.cfg, ch, probeKey, env.cards, env.settingsRev)
				})
				ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(5)).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
						ui.Text(ch.Name()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(s.FontSize(13.5), s.FontWeight(600), s.TextColor(tk.Text))
						}), s.SingleLine(true), s.Grow(1), s.MinWidth(0))
						ui.Show(func() bool { return a.pagesCardFavorite(env, ch) }, func() { mountFavHeartIcon(12) })
					})
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(5), s.Overflow(s.Clip)).Children(func() {
						ui.Text(func() string { return channelOrdinalLabel(r.Index() + 1) }).Style(
							s.FontSize(10.5), s.Font("monospace"), s.SingleLine(true), s.NoShrink(true),
							theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
						)
						ui.Show(func() bool { return mode.showGroup }, func() {
							lobeTag(ch.Group(), "", display.TagFilled).Style(s.MaxWidth(96), s.Overflow(s.Clip), s.NoShrink(false), s.MinWidth(0))
						})
						mountChannelInlineBadges(badges)
						ui.Show(func() bool { return ch.SubChannelCount() > 0 }, func() {
							lobeTag(func() string { return fmt.Sprintf(env.tr("%d 线路")(), ch.SubChannelCount()+1) }, display.TagInfo, display.TagFilled).Style(s.NoShrink(true))
						})
					})
				})
			})
			a.wireChannelPlayTrigger(env, mode, ch, eid, playArea)
			menuBtn := a.mountChannelActionMenuButton(env, ch)
			a.registerMarqueeExclude(env.prefix, menuBtn, env.batchOn)
		})
	})
}

// mountChannelSimpleGrid is the 简洁 layout: one compact row per channel.
func (a *app) mountChannelSimpleGrid(env *pagesGridEnv, mode pagesGridMode, sel *pagesSelectionBridge, items func() []model.Channel, key func(model.Channel) string) {
	a.mountChannelGridView(env, mode, sel, items, key, 236, 46, func(ch model.Channel, r ui.ListRow, eid string, probeKey func() string, badges *ui.Memo[pagesCardBadges]) {
		a.mountChannelLatencyProbe(env, ch, probeKey)
		row := ui.Row().Style(pagesSelectableRowStyle(r, s.Padding(0, 8, 0, 10), s.Gap(6)))
		a.registerMarqueeCard(env.prefix, eid, row, env.batchOn)
		row.ContextMenu(func(m *ui.Menu) { a.pagesChannelMenu(m, env, ch) })
		row.Children(func() {
			if mode.batch {
				a.mountChannelBatchCheckbox(env, ch, eid)
			}
			playBtn := ui.ButtonBase().Label(func() string { return env.tr("播放")() + " " + ch.Name() }).Style(
				s.Direction(s.Horizontal), s.Grow(1), s.MinWidth(0), s.Overflow(s.Clip),
				s.Align(s.Center), s.Justify(s.Start), s.Gap(6), s.Padding(4, 2), s.Cursor(s.CursorPointer),
			)
			playBtn.Children(func() {
				ui.Text(ch.Name()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(s.FontSize(13), s.FontWeight(500), s.TextColor(tk.Text))
				}), s.SingleLine(true), s.Grow(1), s.MinWidth(0))
				ui.Show(func() bool { return mode.showGroup }, func() {
					ui.Text(ch.Group()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(s.FontSize(11), s.TextColor(tk.TextDescription))
					}), s.SingleLine(true), s.MaxWidth(64), s.Overflow(s.Clip), s.NoShrink(false), s.MinWidth(0))
				})
				mountChannelInlineBadges(badges)
				ui.Show(func() bool { return a.pagesCardFavorite(env, ch) }, func() { mountFavHeartIcon(12) })
			})
			a.wireChannelPlayTrigger(env, mode, ch, eid, playBtn)
			menuBtn := a.mountChannelActionMenuButton(env, ch)
			a.registerMarqueeExclude(env.prefix, menuBtn, env.batchOn)
		})
	})
}

type pagesLogoDims struct {
	w, h, radius float32
}

// mountChannelCardLogo renders the compact wordmark logo at the card footer.
func (a *app) mountChannelCardLogo(cfg *model.Config, ch model.Channel, cards *ui.Signal[uint64]) {
	c := ui.Current()
	bm := ui.NewMemo(func() *ui.Bitmap {
		if cards != nil {
			_ = cards.Get()
		}
		return a.pagesCardLogo(c, cfg, ch)
	})
	dims := ui.NewMemo(func() pagesLogoDims {
		b := bm.Get()
		d := pagesLogoDims{w: 22, h: 22, radius: 5}
		if b == nil {
			return d
		}
		bw, bh := b.Size()
		if bw > 0 && bh > 0 {
			ratio := float32(bw) / float32(bh)
			if ratio >= 1.35 {
				d.h = 20
				d.w = min(float32(46), max(float32(28), d.h*ratio))
				d.radius = 4
			}
		}
		return d
	})
	ui.Show(func() bool { return bm.Get() != nil }, func() {
		ui.Box().Style(
			s.NoShrink(true), s.Overflow(s.Clip),
			s.Dynamic(func() s.Attr {
				d := dims.Get()
				return s.Of(s.Width(d.w), s.Height(d.h), s.Radius(d.radius))
			}),
		).Children(func() {
			ui.Image(func() ui.ImageSource { return bm.Get() }).Fit(ui.Contain).Style(s.Width(s.Fill), s.Height(s.Fill))
		})
	})
}

// pagesMarqueeState tracks a pointer drag that draws a selection box over the
// channel cards. Coordinates are relative to the page's marquee wrapper.
// owner names the wrapper that started the drag, so only that wrapper's
// cleanup may abort it when it unmounts.
type pagesMarqueeState struct {
	owner    uint64
	pressing bool
	moved    bool
	startX   float32
	startY   float32
	curX     float32
	curY     float32
}

// pagesMarqueeThreshold is how far the pointer must travel before a press
// becomes a drag-box instead of the click it started as.
const pagesMarqueeThreshold = 6

// mountMarqueeWrapper wraps one channel collection in the drag-box selection
// region while batch mode is on. A drag can start anywhere inside the wrapper
// outside checkboxes, action buttons and the scrollbar gutter; the release
// click is swallowed, and a drag shorter than the threshold stays a click.
func (a *app) mountMarqueeWrapper(env *pagesGridEnv, batch bool, body func()) ui.Element {
	extra := a.pagesExtra()
	wrap := ui.Column().Style(s.Grow(1), s.Width(s.Fill))
	ms, box := env.ms, env.box
	rtl := ui.Current().Direction() == ui.RightToLeft
	// A rebuilt branch mounts the new wrapper before the old one disposes, so
	// only drop the entries while the map still names this wrapper. A drag only
	// this wrapper started dies with it: nothing forwards its moves once it is
	// gone, and aborting it here keeps its box from outliving it.
	unregister := func() {
		if cur, ok := extra.marqueeWraps[env.prefix]; ok && cur.ID() == wrap.ID() {
			delete(extra.marqueeWraps, env.prefix)
			delete(extra.marqueeWrapRTL, env.prefix)
		}
		if st := ms.Peek(); st.pressing && st.owner == wrap.ID() {
			ms.Set(pagesMarqueeState{})
			box.Set(ui.Rect{})
		}
	}
	ui.OnCleanup(unregister)
	// The wrapper stays mounted in normal view, so its registration follows
	// batch mode itself: leaving batch mode (Escape or 完成 while staying on the
	// page) runs the same element-guarded unregister the unmount does, and
	// re-entering registers the still-mounted wrapper again. During a rebuild
	// the displaced branch's effect is disposed, never re-run, so it cannot
	// drop the replacement's entry.
	ui.Effect(func() {
		if !env.batchOn() {
			unregister()
			return
		}
		if extra.marqueeWraps == nil {
			extra.marqueeWraps = make(map[string]ui.Element)
		}
		extra.marqueeWraps[env.prefix] = wrap
		if extra.marqueeWrapRTL == nil {
			extra.marqueeWrapRTL = make(map[string]bool)
		}
		extra.marqueeWrapRTL[env.prefix] = rtl
	})
	if batch {
		wrap.ObserveInput(func(ev ui.InputEvent) {
			a.observeMarqueeInput(extra, ms, box, env.prefix, env.batchSet, wrap.ID(), ev)
		})
	}
	wrap.Children(func() {
		body()
		ui.Show(func() bool {
			st := ms.Get()
			return st.pressing && st.moved
		}, func() {
			ui.Box().Style(
				s.Position(s.Absolute),
				s.Dynamic(func() s.Attr {
					r := box.Get()
					return s.Of(
						s.Left(r.X), s.Top(r.Y), s.Width(r.W), s.Height(r.H),
						s.Radius(4), s.Background(s.Palette.Accent.Alpha(0.12)),
						s.BorderWidth(1), s.BorderColor(s.Palette.Accent),
					)
				}),
			)
		})
	})
	return wrap
}

// marqueeViewport returns the live window box of a page's marquee wrapper,
// false while it is not mounted. Bounds reads the element's current layout with
// the scrolls around it applied, so it is right after a wheel or a resize even
// when only part of the frame repainted.
func (a *app) marqueeViewport(prefix string) (ui.Rect, bool) {
	wrap, ok := a.pagesExtra().marqueeWraps[prefix]
	if !ok || !wrap.Valid() {
		return ui.Rect{}, false
	}
	r := wrap.Bounds()
	if r.W <= 0 || r.H <= 0 {
		return ui.Rect{}, false
	}
	return r, true
}

// marqueeCardBox returns the part of a mounted card that shows inside the
// marquee viewport. A virtualized grid keeps overscan cards mounted past the
// visible area, laid out and posed but out of sight: their boxes must never
// count, or a drag ending at the viewport's edge would select rows nobody saw.
func marqueeCardBox(view ui.Rect, el ui.Element) (ui.Rect, bool) {
	if !el.Valid() {
		return ui.Rect{}, false
	}
	box := el.Bounds().Intersect(view)
	if box.Empty() {
		return ui.Rect{}, false
	}
	return box, true
}

// marqueeDragMove forwards a press's moves to the drag box. A press is
// captured by the button under it, so the cards' own buttons pass their moves
// here in window coordinates, converted to the wrapper's box.
func (a *app) marqueeDragMove(env *pagesGridEnv, ev ui.PointerEvent) {
	if ev.Kind != ui.PointerMove || env.ms == nil || env.box == nil {
		return
	}
	wb, ok := a.marqueeViewport(env.prefix)
	if !ok {
		return
	}
	a.moveMarquee(a.pagesExtra(), env.ms, env.box, env.prefix, env.batchSet, ev.Window.X-wb.X, ev.Window.Y-wb.Y)
}

// moveMarquee advances an active drag from the wrapper's pointer position and
// applies the selection the box touches.
func (a *app) moveMarquee(extra *pagesExtraState, ms *ui.Signal[pagesMarqueeState], box *ui.Signal[ui.Rect], prefix string, set *ui.Set[string], x, y float32) {
	st := ms.Peek()
	if !st.pressing {
		return
	}
	wb, ok := a.marqueeViewport(prefix)
	if !ok {
		return
	}
	st.curX, st.curY = x, y
	if !st.moved {
		st.moved = abs32(st.curX-st.startX) > pagesMarqueeThreshold || abs32(st.curY-st.startY) > pagesMarqueeThreshold
	}
	if !st.moved {
		ms.Set(st)
		return
	}
	ms.Set(st)
	// The painted marquee box is a child of the wrapper with Position(Absolute),
	// so its coordinates are wrapper-local, like startX/startY already are.
	local := ui.Rect{
		X: min(st.startX, st.curX),
		Y: min(st.startY, st.curY),
		W: abs32(st.curX - st.startX),
		H: abs32(st.curY - st.startY),
	}
	box.Set(local)
	// Hit-testing compares against the cards' live boxes, which are in window
	// coordinates.
	a.applyMarqueeSelection(set, prefix, ui.Rect{
		X: wb.X + local.X,
		Y: wb.Y + local.Y,
		W: local.W,
		H: local.H,
	})
}

// consumeMarqueeClickSuppress reports whether the release click that follows a
// drag-box should be swallowed, clearing the flag so only that one click is.
func (a *app) consumeMarqueeClickSuppress() bool {
	extra := a.pagesExtra()
	if !extra.marqueeClickSuppress {
		return false
	}
	extra.marqueeClickSuppress = false
	return true
}

// observeMarqueeInput starts and finishes a drag-box. The wrapper sees the
// press and release that happen over it, with coordinates relative to its own
// box; both are converted through the wrapper's live Bounds, never a paint.
func (a *app) observeMarqueeInput(extra *pagesExtraState, ms *ui.Signal[pagesMarqueeState], box *ui.Signal[ui.Rect], prefix string, set *ui.Set[string], owner uint64, ev ui.InputEvent) {
	switch ev.Kind {
	case ui.InputKeyDown:
		extra.marqueeClickSuppress = false
	case ui.InputPointerDown:
		extra.marqueeClickSuppress = false
		if ev.Button != 0 || !a.batchSelectMode || ev.Mods&(ui.Cmd|ui.Shift) != 0 {
			return
		}
		wb, ok := a.marqueeViewport(prefix)
		if !ok {
			return
		}
		if ev.X < 0 || ev.Y < 0 || ev.X >= wb.W || ev.Y >= wb.H {
			return
		}
		const scrollbarGutter = 14
		if extra.marqueeWrapRTL[prefix] {
			if ev.X <= scrollbarGutter {
				return
			}
		} else if ev.X >= wb.W-scrollbarGutter {
			return
		}
		if a.marqueeOriginExcluded(prefix, wb.X+ev.X, wb.Y+ev.Y) {
			return
		}
		ms.Set(pagesMarqueeState{owner: owner, pressing: true, startX: ev.X, startY: ev.Y, curX: ev.X, curY: ev.Y})
	case ui.InputPointerUp:
		st := ms.Peek()
		if !st.pressing {
			return
		}
		st.pressing = false
		st.curX, st.curY = ev.X, ev.Y
		if !st.moved {
			st.moved = abs32(ev.X-st.startX) > pagesMarqueeThreshold || abs32(ev.Y-st.startY) > pagesMarqueeThreshold
		}
		ms.Set(st)
		if !st.moved {
			return
		}
		if box, ok := a.marqueeBoxInWindow(prefix, st); ok {
			a.applyMarqueeSelection(set, prefix, box)
		}
		extra.marqueeClickSuppress = true
	}
}

// marqueeBoxInWindow converts the drag's wrapper-local corners into the window
// coordinates the cards' live boxes use.
func (a *app) marqueeBoxInWindow(prefix string, ms pagesMarqueeState) (ui.Rect, bool) {
	wb, ok := a.marqueeViewport(prefix)
	if !ok {
		return ui.Rect{}, false
	}
	x0, y0 := min(ms.startX, ms.curX), min(ms.startY, ms.curY)
	w, h := abs32(ms.curX-ms.startX), abs32(ms.curY-ms.startY)
	return ui.Rect{X: wb.X + x0, Y: wb.Y + y0, W: w, H: h}, true
}

// registerMarqueeCard records a channel card element with its page's marquee
// registry, keyed by the stable ID the batch selection uses. The element stays
// registered while it is mounted in batch mode and leaves through the same
// element-guarded unregister whether the virtualized grid retires the cell
// (scrolled out of the overscan, filtered away) or batch mode leaves while the
// card stays mounted: the registry follows both the retained-UI lifetime and
// the mode, so a partial repaint that reuses a card's cached paint never loses
// it, and an unmounted or normal-view card's box can never be hit-tested again.
func (a *app) registerMarqueeCard(prefix, eid string, el ui.Element, batchOn func() bool) {
	if eid == "" || !el.Valid() {
		return
	}
	extra := a.pagesExtra()
	ui.OnCleanup(func() {
		a.unregisterMarqueeCard(prefix, eid, el)
	})
	ui.Effect(func() {
		if !batchOn() {
			a.unregisterMarqueeCard(prefix, eid, el)
			return
		}
		if extra.marqueeCards == nil {
			extra.marqueeCards = make(map[string]map[string]ui.Element)
		}
		cards := extra.marqueeCards[prefix]
		if cards == nil {
			cards = make(map[string]ui.Element)
			extra.marqueeCards[prefix] = cards
		}
		cards[eid] = el
	})
}

// unregisterMarqueeCard drops el's entry for eid while the registry still names
// that element, pruning the page's map once empty. A cell or branch remount
// registers the same key again; only the element being cleaned up may drop the
// entry, so a displaced branch never unmounts its replacement's card.
func (a *app) unregisterMarqueeCard(prefix, eid string, el ui.Element) {
	extra := a.pagesExtra()
	cards := extra.marqueeCards[prefix]
	if cards == nil {
		return
	}
	if cur, ok := cards[eid]; ok && cur.ID() == el.ID() {
		delete(cards, eid)
		if len(cards) == 0 {
			delete(extra.marqueeCards, prefix)
		}
	}
}

// registerMarqueeExclude records an interactive control whose area must not
// initiate a marquee drag. The controls are keyed by element, so one control
// takes one entry however often it repaints or scrolls, and each entry leaves
// through the same element-keyed unregister whether the grid unmounts the
// control or batch mode leaves while the control stays mounted. The map is thus
// bounded by the mounted controls of a page in batch mode, not by frames or
// scrolled distance.
func (a *app) registerMarqueeExclude(prefix string, el ui.Element, batchOn func() bool) {
	if !el.Valid() {
		return
	}
	extra := a.pagesExtra()
	ui.OnCleanup(func() {
		a.unregisterMarqueeExclude(prefix, el)
	})
	ui.Effect(func() {
		if !batchOn() {
			a.unregisterMarqueeExclude(prefix, el)
			return
		}
		if extra.marqueeExcluded == nil {
			extra.marqueeExcluded = make(map[string]map[ui.Element]struct{})
		}
		controls := extra.marqueeExcluded[prefix]
		if controls == nil {
			controls = make(map[ui.Element]struct{})
			extra.marqueeExcluded[prefix] = controls
		}
		controls[el] = struct{}{}
	})
}

// unregisterMarqueeExclude drops el's entry and prunes the page's map once
// empty, so a control of a displaced branch or of normal view leaves no trace.
func (a *app) unregisterMarqueeExclude(prefix string, el ui.Element) {
	extra := a.pagesExtra()
	controls := extra.marqueeExcluded[prefix]
	if controls == nil {
		return
	}
	delete(controls, el)
	if len(controls) == 0 {
		delete(extra.marqueeExcluded, prefix)
	}
}

// marqueeOriginExcluded reports whether a press landed on an excluded control,
// read from each mounted control's live box clipped to the wrapper's viewport.
func (a *app) marqueeOriginExcluded(prefix string, x, y float32) bool {
	view, ok := a.marqueeViewport(prefix)
	if !ok {
		return false
	}
	point := ui.Point{X: x, Y: y}
	for el := range a.pagesExtra().marqueeExcluded[prefix] {
		if !el.Valid() {
			continue
		}
		if el.Bounds().Intersect(view).Contains(point) {
			return true
		}
	}
	return false
}

// applyMarqueeSelection adds every mounted card the box touches to the batch
// selection. A drag only adds, so a box over an existing selection never
// clears it. The window's batch set is updated directly (one publication when
// anything changed) instead of publishing once per touched card.
func (a *app) applyMarqueeSelection(set *ui.Set[string], prefix string, box ui.Rect) {
	if box.W <= 0 && box.H <= 0 {
		return
	}
	view, ok := a.marqueeViewport(prefix)
	if !ok {
		return
	}
	changed := false
	for eid, el := range a.pagesExtra().marqueeCards[prefix] {
		card, shown := marqueeCardBox(view, el)
		if !shown || !rectsOverlap(box, card) {
			continue
		}
		if set != nil {
			if !set.PeekHas(eid) {
				set.Add(eid)
				changed = true
			}
			continue
		}
		if !a.batchSelected[eid] {
			a.setBatchSelected(eid, true)
			changed = true
		}
	}
	if changed {
		// Adopt the window set into the model before publishing: the catalog
		// projection prunes the window set down to the model, and an adoption
		// left to the async watch would arrive after that prune and lose the
		// drag's selection.
		if set != nil {
			a.applyBatchSelectionKeys(set.PeekKeys())
		}
		a.publishUI(changeCatalog)
	}
}

// mountChannelActionMenuButton renders a channel row's ⋯ menu button.
func (a *app) mountChannelActionMenuButton(env *pagesGridEnv, ch model.Channel) ui.Element {
	menuOpen := ui.NewSignal(false)
	btn := action.ActionIcon(lucide.Ellipsis(), action.ActionIconProps{
		Variant:    action.ActionIconBorderless,
		BlockSize:  22,
		GlyphSize:  13,
		TitleText:  func() string { return env.tr("更多操作：")() + ch.Name() },
		ActiveWhen: menuOpen.Get,
	}).Style(s.NoShrink(true))
	btn.PopoverMenuButton(func(m *ui.Menu) {
		a.pagesChannelMenu(m, env, ch)
	}, ui.PopoverMenuButtonOptions{
		Placement: ui.Placement{Side: ui.SideBottom, Align: s.End},
		Open:      menuOpen,
	})
	return btn
}

// mountFavoritesPage mounts the Favorites page, which shares the channel grid
// layouts with a list of favorites keyed by the favorite's stable key.
func (a *app) mountFavoritesPage(w *windowSignals) {
	if w == nil {
		return
	}
	a.ensureCatalogSignals(w)
	ctx := ui.Current()
	tr := trFunc(w)
	data := ui.NewSignalFunc(pagesChannelPageData{rev: 0}, func(x, y pagesChannelPageData) bool { return x.rev == y.rev })
	cards := ui.NewSignal[uint64](0)
	probeEpoch := ui.NewSignal[uint64](1)
	syncNetSig := a.mountPageProbeNetSync(probeEpoch)
	syncPlayback := a.mountPlaybackPreviewWake(ctx, w, func() {
		probeEpoch.Update(func(v uint64) uint64 { return v + 1 })
	})
	batchMode := ui.NewSignal(a.batchSelectMode)
	settingsRev := ui.NewSignal[uint64](0)
	sel := pagesNewSelectionBridge(w.catalog.favSelectedID, a.favSelectedID)
	sel.watch(&a.favSelectedID)
	batch := pagesNewBatchBridge(w.catalog.batchSelected, a)
	batch.watch(a)

	apply := func() {
		sel.pull(a.favSelectedID)
		batch.pull(a)
		pagesSyncSignal(batchMode, a.batchSelectMode)
		syncNetSig()
		data.Set(a.buildFavoritesPageData())
		syncPlayback()
	}
	a.watchWindowUI(w, changeCatalog|changeNavigation, apply)
	a.watchWindowUI(w, changeCatalogCards, func() {
		syncNetSig()
		cards.Update(func(v uint64) uint64 { return v + 1 })
		syncPlayback()
	})
	a.watchWindowUI(w, changeSettings, func() {
		syncNetSig()
		settingsRev.Update(func(v uint64) uint64 { return v + 1 })
	})

	ui.Show(func() bool { return data.Get().total == 0 }, func() {
		a.emptyCentered(func() {
			ui.Text(tr("右键频道可收藏")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(15), s.FontWeight(600), s.TextColor(tk.TextHeading))
			}))
		})
	}, func() {
		a.mountFavoritesBody(w, tr, data, cards, probeEpoch, settingsRev, syncPlayback, batchMode.Get, batch, sel)
	})
}

// buildFavoritesPageData projects the Favorites page's filtered list.
func (a *app) buildFavoritesPageData() pagesChannelPageData {
	proj := a.favoritesChannelsProjection()
	d := pagesChannelPageData{
		status:   pagesChannelsReady,
		items:    proj.items,
		ids:      proj.itemIDs,
		index:    proj.index,
		rev:      proj.rev,
		total:    len(a.favorites),
		query:    a.favSearchQuery,
		filter:   a.favGroupFilter,
		identity: strings.Join([]string{"fav", a.favSearchQuery, a.favGroupFilter}, "\x00"),
	}
	if len(d.items) == 0 {
		d.emptyKey = "暂无匹配的收藏频道"
	}
	return d
}

// mountFavoritesBody mounts the batch bar, the delete confirmation and the
// shared channel collection for the Favorites page.
func (a *app) mountFavoritesBody(w *windowSignals, tr func(string) func() string, data *ui.Signal[pagesChannelPageData], cards, probeEpoch, settingsRev *ui.Signal[uint64], syncPlayback func(), batchMode func() bool, batch *pagesBatchBridge, sel *pagesSelectionBridge) {
	a.mountChannelBatchBar(w, tr, nil, true, data, batchMode, batch)
	ui.Show(func() bool { return len(data.Get().items) > 0 }, func() {
		a.mountChannelCollection(w, tr, nil, "", true, data, cards, probeEpoch, settingsRev, syncPlayback, batchMode, batch, sel)
	}, func() {
		a.emptyCentered(func() {
			ui.Text(tr("暂无匹配的收藏频道")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(14), s.TextColor(tk.TextDescription))
			}))
			ui.Show(func() bool {
				d := data.Get()
				return d.total > 0 && (strings.TrimSpace(d.query) != "" || d.filter != "")
			}, func() {
				action.Button(tr("重置"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).Style(s.Margin(4, 0, 0, 0)).OnClick(func() {
					a.favSearchQuery = ""
					a.favGroupFilter = ""
					a.publishUI(changeCatalog)
				})
			})
		})
	})
}

// buildChannelMenu fills a channel card's context menu. The menu is built when
// it opens, so it reads the current projection and language then.
func (a *app) buildChannelMenu(m *ui.Menu, cfgID string, ch model.Channel, items []model.Channel, idx int, isFavList bool) {
	if m == nil {
		return
	}
	cfg := a.findConfigByID(cfgID)
	isFav := a.isChannelFavorited(cfg, ch)
	playCfgID := cfgID
	if isFavList && playCfgID == "" {
		playCfgID = a.verifiedFavoriteLocalConfigID(ch)
	}
	m.Item(a.locText("查看详情")).OnClick(func() { a.openChannelDetailModal(cfgID, ch) })
	m.Item(a.locText("编辑")).OnClick(func() { a.openEditChannelModal(cfgID, ch, isFavList) })
	if a.activeTab != "search" {
		batchLbl := a.locText("进入批量模式")
		if a.batchSelectMode {
			batchLbl = a.locText("退出批量模式")
		}
		m.Item(batchLbl).OnClick(func() {
			a.batchSelectMode = !a.batchSelectMode
			a.clearBatchSelection()
			a.publishUI(changeNavigation | changeCatalog)
		})
	}
	m.Submenu(a.locText("使用外部播放器"), func(sub *ui.Menu) {
		sub.Item(a.locText("在分屏中打开")).OnClick(func() { a.openChannelInSplit(ch, playCfgID) })
		sub.Item(a.locText("投电视")).OnClick(func() { a.openChannelForDLNACast(cfgID, isFavList, ch, items, idx) })
		sub.Separator()
		for _, item := range externalPlayerMenuItems(externalMenuPlatform) {
			label := a.locText(item.channelLabel)
			kind := item.kind
			sub.Item(label).OnClick(func() { a.launchChannelInExternal(playCfgID, ch, kind) })
		}
	})
	favLabel := a.locText("添加到收藏")
	if isFav {
		favLabel = a.locText("取消收藏")
	}
	m.Item(favLabel).OnClick(func() {
		favKey := itemSelectionID(ch, true)
		if isFavList && favKey != ch.Key() {
			if err := a.batchDeleteFavorites([]string{favKey}); err != nil {
				a.noticeChannelStoreWriteRefusal(err)
			}
			return
		}
		_ = a.toggleFavoriteFromConfig(cfg, ch)
	})
	m.Item(a.locText("刷新预览图")).OnClick(func() {
		noPreview, hideDelay := a.channelDisplayPolicy(cfg, ch)
		previewDisabled := !a.settings.showPreview || noPreview
		if previewDisabled {
			if a.settings.showDelay && !hideDelay {
				a.requestChannelLatencyOnlyKeyed(cfg, ch, a.channelProbeCacheKey(cfg, ch), true)
				a.setInfoNotice(a.locText("测速中..."))
			} else if noPreview {
				a.setInfoNotice(a.locText("当前配置已关闭预览图"))
			} else {
				a.setInfoNotice(a.locText("已在设置中关闭预览图"))
			}
			return
		}
		a.requestChannelPreviewAndLatency(cfg, ch, true)
		if a.settings.showDelay && !hideDelay {
			a.setInfoNotice(a.locText("正在刷新「") + ch.Name() + a.locText("」预览图与延迟..."))
		} else {
			a.setInfoNotice(a.locText("刷新预览图") + " · " + ch.Name())
		}
	})
	m.Item(a.locText("拷贝频道链接")).OnClick(func() { a.copyChannelText(ch.URL(), "已拷贝频道链接") })
	m.Item(a.locText("生成分享链接...")).OnClick(func() {
		shareCh := ch
		if cfg != nil {
			shareCh = source.SnapshotChannelWithSource(ch, cfg)
		}
		a.openShareChannelDeepLink(shareCh)
	})
	if isFavList {
		favSearching := strings.TrimSpace(a.favSearchQuery) != ""
		favFiltered := favSearching || a.favGroupFilter != ""
		favKey := itemSelectionID(ch, true)
		favIdx := slices.IndexFunc(a.favorites, func(f model.Favorite) bool { return f.Key == favKey })
		m.Item(a.locText("修改分组...")).OnClick(func() { a.openFavoriteGroupModal(favKey) })
		m.Submenu(a.locText("调整顺序"), func(sub *ui.Menu) {
			if !favFiltered && idx > 0 && favIdx > 0 {
				sub.Item(a.locText("置顶")).OnClick(func() { a.pinFavoriteToTop(favKey) })
			}
			sub.Item(a.locText("上移")).Disabled(favFiltered || favIdx <= 0).OnClick(func() {
				a.moveFavoriteOrder(favKey, -1)
			})
			sub.Item(a.locText("下移")).Disabled(favFiltered || favIdx < 0 || favIdx >= len(a.favorites)-1).OnClick(func() {
				a.moveFavoriteOrder(favKey, 1)
			})
		})
	} else if a.canReorderHomeChannels(cfg) {
		if entryID := strings.TrimSpace(ch[model.KeyEntryID]); entryID != "" {
			chIdx := slices.IndexFunc(cfg.Channels, func(x model.Channel) bool { return x.EntryID() == entryID })
			m.Submenu(a.locText("调整顺序"), func(sub *ui.Menu) {
				if idx > 0 && channelMoveTarget(cfg, chIdx, -1) >= 0 {
					sub.Item(a.locText("置顶")).OnClick(func() {
						if err := a.pinChannelToTopInConfig(cfg.ID, entryID); err != nil {
							a.setNotice(a.locText(channelOrderErrorPrefix)+channelStoreErrorText(a.settings.language, err), true)
						}
					})
				}
				sub.Item(a.locText("上移")).Disabled(channelMoveTarget(cfg, chIdx, -1) < 0).OnClick(func() {
					if err := a.moveChannelOrderInConfig(cfg.ID, entryID, -1); err != nil {
						a.setNotice(a.locText("调整频道顺序失败：")+channelStoreErrorText(a.settings.language, err), true)
					}
				})
				sub.Item(a.locText("下移")).Disabled(channelMoveTarget(cfg, chIdx, 1) < 0).OnClick(func() {
					if err := a.moveChannelOrderInConfig(cfg.ID, entryID, 1); err != nil {
						a.setNotice(a.locText("调整频道顺序失败：")+channelStoreErrorText(a.settings.language, err), true)
					}
				})
			})
		}
	}
	if !isFavList && isConfigWritable(cfg) {
		m.Separator()
		m.Item(a.locText("删除")).OnClick(func() {
			if err := a.deleteChannelFromConfig(cfgID, ch.EntryID()); err != nil {
				a.setNotice(a.locText("删除频道失败：")+channelStoreErrorText(a.settings.language, err), true)
			}
		})
	}
}

type pagesConfigsData struct {
	rev      uint64
	items    []*model.Config
	ids      []string
	index    map[string]int
	archived int
	total    int
}

// buildConfigsPageData projects the Configs page from the model.
func (a *app) buildConfigsPageData() pagesConfigsData {
	proj := a.configsPageProjection()
	return pagesConfigsData{
		rev:      proj.rev,
		items:    proj.configs,
		ids:      proj.ids,
		index:    proj.index,
		archived: proj.archivedCount,
		total:    len(a.configs),
	}
}

// mountConfigsPage mounts the Configs page: an edit-mode list of archived and
// active configurations whose rows keep their identity by config ID.
func (a *app) mountConfigsPage(w *windowSignals) {
	if w == nil {
		return
	}
	a.ensureCatalogSignals(w)
	tr := trFunc(w)
	extra := a.pagesExtra()
	data := ui.NewSignalFunc(pagesConfigsData{}, func(x, y pagesConfigsData) bool { return x.rev == y.rev })
	editMode := ui.NewSignal(a.configsEditMode)
	showArchived := ui.NewSignal(a.showArchivedConfigs)
	selID := ui.NewSignal(extra.configsSelectedID)
	editSelRev := ui.NewSignal[uint64](0)
	identityRev := ui.NewSignal[uint64](0)
	lastSel := extra.configsSelectedID

	ui.Watch(selID.Get, func(v, _ string) {
		lastSel = v
		extra.configsSelectedID = v
		if editMode.Peek() {
			return
		}
		cfg := a.findConfigByID(v)
		if cfg != nil && !cfg.Archive && cfg.ID != a.activeConfigID {
			_ = a.selectConfig(cfg.ID)
		}
	})

	apply := func() {
		pagesSyncSignal(editMode, a.configsEditMode)
		pagesSyncSignal(showArchived, a.showArchivedConfigs)
		// The toolbar's 全选 / 取消全选 / 完成 act on the model only; bump the
		// revision the row checkboxes follow whenever the page reapplies.
		editSelRev.Update(func(v uint64) uint64 { return v + 1 })
		proj := a.buildConfigsPageData()
		pagesSyncSignal(w.catalog.activeConfigID, a.activeConfigID)
		wanted := ""
		if a.configsEditMode {
			if extra.configsSelectedID != "" {
				if _, ok := proj.index[extra.configsSelectedID]; ok {
					wanted = extra.configsSelectedID
				} else {
					extra.configsSelectedID = ""
				}
			}
		} else {
			if extra.configsSelectedID != "" && extra.configsSelectedActiveCfg == a.activeConfigID {
				if i, ok := proj.index[extra.configsSelectedID]; ok && proj.items[i].Archive {
					wanted = extra.configsSelectedID
				}
			}
			if wanted == "" {
				extra.configsSelectedID = ""
				if a.activeConfigID != "" {
					if i, ok := proj.index[a.activeConfigID]; ok && !proj.items[i].Archive {
						wanted = proj.items[i].ID
						extra.configsSelectedID = wanted
					}
				}
			}
			extra.configsSelectedActiveCfg = a.activeConfigID
		}
		if selID.Peek() != lastSel {
			lastSel = selID.Peek()
		} else if wanted != lastSel {
			lastSel = wanted
			selID.Set(wanted)
		}
		data.Set(proj)
	}

	a.watchWindowUI(w, changeCatalog|changeNavigation, apply)
	// The toolbar's select-all / clear / done buttons change the model and
	// publish only changeCatalogCards; re-read every row's checkbox so the
	// visible rows follow the toolbar instead of freezing at their mount state.
	a.watchWindowUI(w, changeCatalogCards, func() {
		editSelRev.Update(func(v uint64) uint64 { return v + 1 })
	})
	a.watchWindowUI(w, changeSettings, func() { identityRev.Update(func(v uint64) uint64 { return v + 1 }) })

	ui.Show(func() bool { return data.Get().total == 0 }, func() {
		a.emptyCentered(func() {
			ui.Text(tr("请点击右上角添加按钮添加配置")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(15), s.FontWeight(600), s.TextColor(tk.TextHeading), s.Align(s.Center))
			}))
			action.Button(tr("查看配置同步教程"), action.ButtonProps{Variant: action.Text, Size: theme.Small}).Style(
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Info) }),
			).OnClick(func() {
				a.guideModalTitle = a.locText("配置导入与同步教程")
				a.guideModalOpen = true
				a.publishUI(changeModal)
			})
		})
	}, func() {
		a.mountConfigsList(w, tr, data, editMode, showArchived, selID, editSelRev, identityRev)
	})
}

// mountConfigsList mounts the toolbar rows and the virtualized configuration
// list itself.
func (a *app) mountConfigsList(w *windowSignals, tr func(string) func() string, data *ui.Signal[pagesConfigsData], editMode, showArchived *ui.Signal[bool], selID *ui.Signal[string], editSelRev, identityRev *ui.Signal[uint64]) {
	extra := a.pagesExtra()
	ui.Column().Style(s.Grow(1), s.Width(s.Fill), s.MinHeight(0)).Children(func() {
		ui.Show(func() bool { return data.Get().archived > 0 }, func() {
			ui.Row().Style(s.Width(s.Fill), s.Padding(12, 20, 0, 20), s.Justify(s.End)).Children(func() {
				action.Button(func() string {
					if showArchived.Get() {
						return tr("隐藏已归档")()
					}
					return fmt.Sprintf(tr("显示已归档 (%d)")(), data.Get().archived)
				}, action.ButtonProps{Variant: action.Filled, Size: theme.Small}).OnClick(func() {
					a.showArchivedConfigs = !a.showArchivedConfigs
					if !a.showArchivedConfigs && len(a.configsEditSelected) > 0 {
						for _, cfg := range a.configs {
							if cfg.Archive {
								delete(a.configsEditSelected, cfg.ID)
							}
						}
					}
					a.publishUI(changeCatalog | changeCatalogCards)
				})
			})
		})
		ui.Show(func() bool { return len(data.Get().items) == 0 }, func() {
			ui.Column().Style(s.Width(s.Fill), s.Padding(80, 20), s.Align(s.Center)).Children(func() {
				ui.Text(func() string {
					if strings.TrimSpace(a.cfgSearchQuery) == "" && data.Get().archived > 0 && !showArchived.Get() {
						return tr("所有配置均已归档")()
					}
					return tr("未找到匹配的配置")()
				}).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(s.FontSize(14), s.TextColor(tk.TextDescription))
				}))
			})
		})
		ui.Show(func() bool { return len(data.Get().items) > 0 }, func() {
			guard := &dragOrderGuard{}
			ui.WatchFunc(data.Get, func(d, _ pagesConfigsData) { guard.setRenderedWithRev(d.ids, d.rev) }, nil)
			var list *ui.ListElement[*model.Config, string]
			mountTransparentSelectionTheme(tr, false, func(wrapItem func(func())) {
				list = ui.List(func() []*model.Config { return data.Get().items }, func(cfg *model.Config) string { return cfg.ID }, func(cfg *model.Config, r ui.ListRow) {
					wrapItem(func() {
						a.mountConfigsRow(w, tr, data, editMode, editSelRev, cfg, r)
					})
				}).RowLabel(func(cfg *model.Config) string { return cfg.DisplayTitle() })
			})
			if list != nil {
				list.Select(selID)
				list.OnActivate(func(cfg *model.Config) {
					if !editMode.Peek() {
						if !cfg.Archive && cfg.ID != a.activeConfigID {
							_ = a.selectConfig(cfg.ID)
						}
						return
					}
					if a.configsEditSelected == nil {
						a.configsEditSelected = make(map[string]bool)
					}
					if a.configsEditSelected[cfg.ID] {
						delete(a.configsEditSelected, cfg.ID)
					} else {
						a.configsEditSelected[cfg.ID] = true
					}
					editSelRev.Update(func(v uint64) uint64 { return v + 1 })
					// The toolbar's select-all and delete labels/counts follow the
					// selection through this publication.
					a.publishUI(changeCatalogCards)
				})
				list.Reorder(func(rows []int, to int) {
					d := data.Peek()
					if !guard.acceptDrop(d.ids) {
						return
					}
					a.reorderListedConfigs(d.items, rows, to)
				})
				list.ObserveInput(guard.observe)
				list.Style(s.Grow(1), s.Width(s.Fill), s.Padding(func() s.Edges { return s.Pad(listPadTop(data.Get().archived), 22, 24, 22) }), s.Gap(10))
			}
		})
		ui.Show(editMode.Get, func() {
			ui.Shortcut(0, ui.KeyEscape, func() {
				if a.pageModalOpen() {
					return
				}
				a.configsEditMode = false
				clear(a.configsEditSelected)
				a.configsBatchDeleteIDs = nil
				a.configsBatchDeleteTargets = nil
				editSelRev.Update(func(v uint64) uint64 { return v + 1 })
				// The window's configsEditMode projection follows changeCatalog, so
				// the toolbar returns to its 编辑 button with the rows, not one frame
				// behind or wedged on a mode the page already left.
				a.publishUI(changeCatalog | changeCatalogCards)
			})
			ui.Shortcut(ui.Cmd, ui.KeyA, func() {
				if a.pageModalOpen() {
					return
				}
				if a.configsEditSelected == nil {
					a.configsEditSelected = make(map[string]bool)
				}
				for _, id := range data.Peek().ids {
					a.configsEditSelected[id] = true
				}
				editSelRev.Update(func(v uint64) uint64 { return v + 1 })
				a.publishUI(changeCatalogCards)
			})
		})
		a.mountConfigsBatchDelete(w, tr)
	})
	_ = extra
}

// mountConfigsRow renders one configuration card in the Configs page list.
func (a *app) mountConfigsRow(w *windowSignals, tr func(string) func() string, data *ui.Signal[pagesConfigsData], editMode *ui.Signal[bool], editSelRev *ui.Signal[uint64], cfg *model.Config, r ui.ListRow) {
	extra := a.pagesExtra()
	active := func() bool { return cfg.ID == w.catalog.activeConfigID.Get() && !cfg.Archive }
	// These follow the config value, not its mount-time snapshot: the row body
	// re-runs on the projection revision, so an edit in place (a type change,
	// an archive toggle, a new EPG URL) updates its actions and tags.
	canRefresh := func() bool { return isConfigRefreshable(cfg) }
	canWrite := func() bool { return isConfigWritable(cfg) }
	hasEPG := func() bool {
		return strings.TrimSpace(cfg.EPGURL) != "" || len(cfg.URLTvgs) > 0 || cfg.Type == model.ConfigTypeXtream
	}
	checked := ui.NewSignal(editMode.Peek() && a.configsEditSelected[cfg.ID])
	ui.Watch(editSelRev.Get, func(_, _ uint64) {
		checked.Set(editMode.Peek() && a.configsEditSelected[cfg.ID])
	})
	buildCfgMenu := func(m *ui.Menu) {
		trNow := a.locText
		if !(cfg.ID == w.catalog.activeConfigID.Peek() && !cfg.Archive) && !cfg.Archive {
			m.Item(trNow("应用配置")).OnClick(func() { _ = a.selectConfig(cfg.ID) })
		}
		m.Item(trNow("编辑配置")).OnClick(func() { a.openEditConfigModal(cfg) })
		if !cfg.Archive {
			m.Item(trNow("刷新配置")).OnClick(func() {
				if canRefresh() {
					a.refreshConfigInScopeAsync(cfg, configLoadForTarget)
				} else {
					a.refreshLocalConfigAssets(cfg)
				}
			})
		}
		m.Item(trNow("分类管理...")).OnClick(func() { a.openCategoryManageModal(cfg) })
		if canWrite() {
			m.Separator()
			m.Item(trNow("添加单个频道")).OnClick(func() { a.openAddChannelModalTab(cfg.ID, 0) })
			m.Item(trNow("添加多个频道")).OnClick(func() { a.openAddChannelModalTab(cfg.ID, 1) })
			m.Item(trNow("添加融合频道")).OnClick(func() { a.openAddChannelModalTab(cfg.ID, 2) })
		}
		m.Separator()
		if cfg.RemoteURL != "" {
			m.Item(trNow("拷贝链接")).OnClick(func() { a.copyChannelText(cfg.RemoteURL, "已拷贝配置链接") })
		}
		switch cfg.Type {
		case model.ConfigTypeRemote, model.ConfigTypeXtream, model.ConfigTypeStalker, model.ConfigTypeBlank:
			m.Item(trNow("生成分享链接...")).OnClick(func() { a.openShareConfigDeepLink(cfg) })
		}
		m.Item(trNow("导出 M3U")).OnClick(func() { a.exportConfigM3UAsync(cfg) })
		m.Separator()
		m.Item(trNow("上移")).Disabled(a.configMoveTarget(cfg.ID, -1) < 0).OnClick(func() { a.moveConfigOrder(cfg.ID, -1) })
		m.Item(trNow("下移")).Disabled(a.configMoveTarget(cfg.ID, 1) < 0).OnClick(func() { a.moveConfigOrder(cfg.ID, 1) })
		archLbl := trNow("归档")
		if cfg.Archive {
			archLbl = trNow("移出归档")
		}
		m.Item(archLbl).OnClick(func() { _ = a.toggleArchiveConfig(cfg) })
		m.Separator()
		m.Item(trNow("删除")).OnClick(func() { a.requestDeleteConfig(cfg) })
	}
	card := layout.Block(layout.BlockProps{Variant: layout.BlockOutlined}).Style(
		s.Width(s.Fill), s.MinHeight(68),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.Radius(tk.BorderRadiusLG), s.Padding(13, 16), s.BorderWidth(1),
				s.Hover(s.Background(tk.FillQuaternary), s.BorderColor(tk.Border)),
			)
		}),
		s.Dynamic(func() s.Attr {
			if checked.Get() {
				return s.Of(s.Background(s.Palette.Accent.Alpha(0.12)), s.BorderWidth(1.5), s.BorderColor(s.Palette.Accent))
			}
			if active() && !editMode.Get() {
				return s.Of(s.Background(s.Palette.Accent.Alpha(0.08)), s.BorderWidth(1.5), s.BorderColor(s.Palette.Accent))
			}
			return s.Attr{}
		}),
	)
	card.Style(s.Dynamic(func() s.Attr {
		_ = data.Get().rev
		if !editMode.Get() && !cfg.Archive && !active() {
			return s.Cursor(s.CursorPointer)
		}
		return s.Cursor(s.CursorDefault)
	}))
	card.Tooltip(func() string {
		_ = data.Get().rev
		if !editMode.Get() && !cfg.Archive && !active() {
			return tr("应用配置")()
		}
		return ""
	})
	card.ContextMenu(buildCfgMenu)
	renderInfo := func() {
		ui.Box().Style(
			s.Width(36), s.Height(36), s.NoShrink(true), s.Align(s.Center), s.Justify(s.Center),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				base := tk.FillTertiary
				if cfg.Invalid {
					base = tk.ErrorFillTertiary
				}
				return s.Of(s.Radius(tk.BorderRadius), s.Background(base))
			}),
			s.Dynamic(func() s.Attr {
				if active() {
					return s.Background(s.Palette.Accent.Alpha(0.12))
				}
				return s.Attr{}
			}),
		).Children(func() {
			ui.Icon(configTypeIcon(cfg.Type)).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				color := tk.TextSecondary
				switch {
				case cfg.Invalid:
					color = tk.Error
				case active():
					color = tk.Info
				}
				return s.Of(s.FontSize(16), s.TextColor(color))
			}))
		})
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(4)).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Overflow(s.Clip), s.Align(s.Center), s.Gap(7)).Children(func() {
				ui.Text(cfg.DisplayTitle()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(s.FontSize(14), s.FontWeight(600), s.TextColor(tk.TextHeading))
				}), s.SingleLine(true), s.NoShrink(false), s.MinWidth(0))
				ui.Show(editMode.Get, func() {
					ui.Text(func() string { return fmt.Sprintf("#%d", r.Index()+1) }).Style(
						s.FontSize(11), s.Font("monospace"), s.SingleLine(true), s.NoShrink(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextQuaternary) }),
					)
				})
				if cfg.Invalid {
					lobeTag(tr("已失效"), display.TagError, display.TagFilled).Style(s.NoShrink(true))
				}
				if cfg.Archive {
					lobeTag(tr("已归档"), display.TagGray, display.TagOutlined).Style(s.NoShrink(true))
				}
				if hasEPG() {
					lobeTag("EPG", "", display.TagFilled).Style(s.NoShrink(true))
				}
			})
			ui.Text(func() string {
				stats := strings.ReplaceAll(fmt.Sprintf(tr("%d 个频道  ·  %d 个分组")(), cfg.ChannelCount, len(cfg.CategoryList)), "  ·  ", " · ")
				if len(cfg.BanCategoryList) > 0 {
					stats += fmt.Sprintf(tr("（隐藏 %d）")(), len(cfg.BanCategoryList))
				}
				meta := a.localizedConfigTypeLabel(cfg.Type) + " · " + stats
				if cfg.ExpDate != "" {
					meta += strings.ReplaceAll(tr("  ·  到期 ")(), "  ·  ", " · ") + cfg.ExpDate
				}
				if !cfg.UpdatedAt.IsZero() {
					meta += " · " + cfg.UpdatedAt.Format("01-02 15:04")
				}
				return meta
			}).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(12), s.TextColor(tk.TextDescription))
			}), s.SingleLine(true), s.MinWidth(0), s.NoShrink(false))
		})
	}
	card.Children(func() {
		ui.Dynamic(func() {
			// The row is kept by config ID; its content follows the projection's
			// revision so an edit to the config in place still shows.
			_ = data.Get().rev
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
				ui.Show(editMode.Get, func() {
					if a.configsEditSelected == nil {
						a.configsEditSelected = make(map[string]bool)
					}
					cb := choice.Checkbox(checked, "", choice.CheckboxProps{Size: 16}).Label(func() string {
						return tr("勾选")() + " " + cfg.DisplayTitle()
					})
					cb.OnChange(func() {
						extra.configsSelectedID = cfg.ID
						if checked.Peek() {
							a.configsEditSelected[cfg.ID] = true
						} else {
							delete(a.configsEditSelected, cfg.ID)
						}
						a.publishUI(changeCatalogCards)
					})
					toggleBtn := ui.ButtonBase().Style(
						s.Direction(s.Horizontal), s.Grow(1), s.MinWidth(0), s.Align(s.Center), s.Justify(s.Start), s.Gap(12),
						s.Padding(0), s.Cursor(s.CursorPointer),
					)
					toggleBtn.Children(renderInfo)
					toggleBtn.OnClick(func() {
						if a.configsEditSelected[cfg.ID] {
							delete(a.configsEditSelected, cfg.ID)
						} else {
							a.configsEditSelected[cfg.ID] = true
						}
						checked.Set(a.configsEditSelected[cfg.ID])
						extra.configsSelectedID = cfg.ID
						a.publishUI(changeCatalogCards)
					})
				}, func() {
					renderInfo()
				})
				ui.Row().Style(s.Align(s.Center), s.Gap(4), s.NoShrink(true)).Children(func() {
					ui.Show(editMode.Get, func() {
						lobeActionIcon(lucide.ChevronUp(), tr("上移"), nil, func() bool { return a.configMoveTarget(cfg.ID, -1) < 0 }, func() {
							a.moveConfigOrder(cfg.ID, -1)
						})
						lobeActionIcon(lucide.ChevronDown(), tr("下移"), nil, func() bool { return a.configMoveTarget(cfg.ID, 1) < 0 }, func() {
							a.moveConfigOrder(cfg.ID, 1)
						})
						action.Button(tr("编辑"), action.ButtonProps{Variant: action.Filled, Size: theme.Small}).OnClick(func() {
							a.openEditConfigModal(cfg)
						})
					}, func() {
						if !cfg.Archive {
							action.ActionIcon(lucide.RefreshCw(), action.ActionIconProps{
								Variant: action.ActionIconBorderless, BlockSize: 28, GlyphSize: 14,
								TitleText: tr("刷新配置"),
							}).OnClick(func() {
								if canRefresh() {
									a.refreshConfigInScopeAsync(cfg, configLoadForTarget)
								} else {
									a.refreshLocalConfigAssets(cfg)
								}
							})
						}
						action.ActionIcon(lucide.Pencil(), action.ActionIconProps{
							Variant: action.ActionIconBorderless, BlockSize: 28, GlyphSize: 14,
							TitleText: tr("编辑配置"),
						}).OnClick(func() { a.openEditConfigModal(cfg) })
						moreBtn := action.ActionIcon(lucide.Ellipsis(), action.ActionIconProps{
							Variant: action.ActionIconBorderless, BlockSize: 28, GlyphSize: 15,
							TitleText: tr("配置操作"),
						})
						moreBtn.Menu(buildCfgMenu)
					})
				})
			})
		})
	})
}

// mountConfigsBatchDelete mounts the guarded confirmation for deleting several
// configurations at once.
func (a *app) mountConfigsBatchDelete(w *windowSignals, tr func(string) func() string) {
	open := ui.NewSignal(a.configsBatchDeleteOpen)
	a.watchWindowUI(w, changeModal, func() {
		if open.Peek() != a.configsBatchDeleteOpen {
			open.Set(a.configsBatchDeleteOpen)
		}
	})
	a.mountDestructiveConfirm(tr, open, "modal-batch-delete-cfgs",
		func() string { return a.locText("删除选中配置？") },
		func() string {
			return fmt.Sprintf(a.locText("删除后无法恢复，确定删除选中的 %d 项配置吗？"), len(a.configsBatchDeleteIDs))
		},
		func() string { return a.locText("确认删除") },
		func() {
			if a.configsBatchDeleteOpen {
				a.configsBatchDeleteOpen = false
				a.publishUI(changeModal)
			}
			a.configsBatchDeleteIDs = nil
			a.configsBatchDeleteTargets = nil
		},
		func() {
			ids := slices.Clone(a.configsBatchDeleteIDs)
			a.deleteConfirmedConfigs(ids, a.configsBatchDeleteTargets)
		})
}

type pagesSearchGroupData struct {
	cfg  *model.Config
	hits []model.Channel
}

type pagesSearchData struct {
	rev       uint64
	query     string
	valid     bool
	groups    []pagesSearchGroupData
	totalHits int
	hydrating int
	failed    int
	scope     []*model.Config
	history   []string
}

// buildSearchPageData projects the Aggregated Search page. It runs in a
// watch's apply, where starting the asynchronous match and reading the store
// hydration status are expected.
func (a *app) buildSearchPageData(rev uint64) pagesSearchData {
	extra := a.pagesExtra()
	q := a.globalSearchQuery
	if extra.globalSearchQuerySeen != q {
		extra.searchQueryRevision++
		extra.globalSearchQuerySeen = q
		extra.globalSearchQueryNorm = strings.ToLower(strings.TrimSpace(q))
		a.searchStripLimit = nil
		for _, strip := range extra.searchStrips {
			strip.ScrollTo(0, 0)
		}
	}
	norm := extra.globalSearchQueryNorm
	d := pagesSearchData{rev: rev, query: norm}
	d.history = a.globalSearchHistory()
	if norm == "" {
		a.clearSearchCaches(true)
		return d
	}
	proj := a.searchProjection(norm, a.hasDispatcher())
	_, cfgs := a.searchScopeConfigs()
	d.valid = proj.valid
	d.totalHits = proj.totalHits
	d.scope = cfgs
	d.hydrating, d.failed = a.searchHydrationStatus(cfgs)
	d.groups = make([]pagesSearchGroupData, len(proj.groups))
	for i, g := range proj.groups {
		d.groups[i] = pagesSearchGroupData{cfg: g.cfg, hits: g.hits}
	}
	return d
}

// mountSearchPage mounts APTV's 聚合搜索 page: the empty prompt with recent
// searches, and one horizontally scrolling strip of playable cards per config.
func (a *app) mountSearchPage(w *windowSignals) {
	if w == nil {
		return
	}
	a.ensureCatalogSignals(w)
	tr := trFunc(w)
	data := ui.NewSignalFunc(pagesSearchData{}, func(x, y pagesSearchData) bool { return x.rev == y.rev })
	probeEpoch := ui.NewSignal[uint64](1)
	settingsRev := ui.NewSignal[uint64](0)
	syncNetSig := a.mountPageProbeNetSync(probeEpoch)
	syncPlayback := a.mountPlaybackPreviewWake(ui.Current(), w, func() {
		probeEpoch.Update(func(v uint64) uint64 { return v + 1 })
	})
	var rev uint64
	apply := func() {
		rev++
		syncNetSig()
		data.Set(a.buildSearchPageData(rev))
		syncPlayback()
	}
	a.watchWindowUI(w, changeCatalog|changeNavigation, apply)
	cards := ui.NewSignal[uint64](0)
	a.watchWindowUI(w, changeCatalogCards, func() {
		syncNetSig()
		cards.Update(func(v uint64) uint64 { return v + 1 })
		syncPlayback()
	})
	a.watchWindowUI(w, changeSettings, func() {
		syncNetSig()
		settingsRev.Update(func(v uint64) uint64 { return v + 1 })
	})

	ui.Show(func() bool { return data.Get().query == "" }, func() {
		a.mountSearchEmpty(w, tr, data)
	}, func() {
		ui.Show(func() bool { return data.Get().totalHits == 0 }, func() {
			a.emptyCentered(func() {
				ui.Show(func() bool { return !data.Get().valid }, func() {
					feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil)
				}, func() {
					ui.Show(func() bool { return data.Get().hydrating > 0 }, func() {
						a.mountSearchHydratingHint(tr, data)
					}, func() {
						ui.Show(func() bool { return data.Get().failed == 0 }, func() {
							ui.Text(func() string {
								return fmt.Sprintf(tr("未找到「%s」")(), strings.TrimSpace(a.globalSearchQuery))
							}).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
								return s.Of(s.FontSize(14.5), s.FontWeight(600), s.TextColor(tk.TextHeading))
							}))
						})
					})
				})
				ui.Show(func() bool { return data.Get().failed > 0 }, func() {
					a.mountSearchHydrationFailure(tr, data)
				})
			})
		}, func() {
			ui.Column().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill), s.Gap(14)).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.NoShrink(true), s.Padding(16, 20, 0, 20), s.Gap(8)).Children(func() {
					ui.Text(func() string {
						d := data.Get()
						return fmt.Sprintf(tr("找到 %d 个频道 · %d 个配置")(), d.totalHits, len(d.groups))
					}).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(s.FontSize(12), s.TextColor(tk.TextDescription))
					}), s.SingleLine(true))
					ui.Show(func() bool { return data.Get().hydrating > 0 }, func() {
						a.mountSearchHydratingHint(tr, data)
					})
					ui.Show(func() bool { return data.Get().failed > 0 }, func() {
						a.mountSearchHydrationFailure(tr, data)
					})
				})
				ui.List(func() []pagesSearchGroupData { return data.Get().groups }, func(g pagesSearchGroupData) string {
					if g.cfg == nil {
						return ""
					}
					return g.cfg.ID
				}, func(g pagesSearchGroupData, r ui.ListRow) {
					a.mountSearchGroup(w, tr, data, cards, probeEpoch, settingsRev, syncPlayback, g, r)
				}).Style(s.Grow(1), s.Width(s.Fill), s.Padding(0, 20, 20, 20), s.Gap(18)).
					RowLabel(func(g pagesSearchGroupData) string {
						if g.cfg == nil {
							return ""
						}
						return g.cfg.DisplayTitle()
					})
			})
		})
	})
}

// mountSearchEmpty renders the empty query prompt and the recent searches.
func (a *app) mountSearchEmpty(w *windowSignals, tr func(string) func() string, data *ui.Signal[pagesSearchData]) {
	a.emptyCentered(func() {
		ui.Icon(lucide.Search()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.FontSize(34), s.TextColor(tk.TextQuaternary))
		}))
		ui.Text(tr("请输入您想要搜索的频道名称")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.FontSize(15), s.FontWeight(600), s.TextColor(tk.TextHeading))
		}))
		ui.Text(tr("不区分大小写")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.FontSize(12.5), s.TextColor(tk.TextDescription))
		}))
		ui.Show(func() bool { return len(data.Get().history) > 0 }, func() {
			ui.Column().Style(s.Width(480), s.MaxWidth(480), s.Margin(14, 0, 0, 0), s.Gap(10)).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
					ui.Row().Style(s.Align(s.Center), s.Gap(5)).Children(func() {
						ui.Icon(lucide.Clock()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(s.FontSize(12), s.TextColor(tk.TextTertiary))
						}), s.NoShrink(true))
						ui.Text(tr("最近搜索")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(s.FontSize(12), s.FontWeight(500), s.TextColor(tk.TextSecondary))
						}), s.SingleLine(true))
					})
					ui.Spacer()
					action.Button(tr("清空历史"), action.ButtonProps{Variant: action.Text, Size: theme.Small}).OnClick(func() {
						a.clearGlobalSearchHistory()
						a.publishUI(changeCatalog)
					})
				})
				ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(8), s.Align(s.Center)).Children(func() {
					ui.For(func() []string { return data.Get().history }, func(term string) string { return term }, func(term string) {
						chip := ui.Row().Style(
							s.Align(s.Center), s.Gap(2), s.Padding(3, 6, 3, 10),
							theme.Style(func(tk *theme.Tokens) s.Attr {
								return s.Of(s.Radius(999), s.Background(tk.FillTertiary), s.BorderColor(tk.BorderSecondary), s.BorderWidth(1))
							}),
						)
						chip.ContextMenu(func(m *ui.Menu) {
							m.Item(a.locText("移除此记录")).OnClick(func() {
								a.removeGlobalSearchHistory(term)
								a.publishUI(changeCatalog)
							})
							m.Item(a.locText("清空历史")).OnClick(func() {
								a.clearGlobalSearchHistory()
								a.publishUI(changeCatalog)
							})
						})
						chip.Children(func() {
							pick := ui.ButtonBase().Label(term).Style(
								s.Padding(1, 2), s.Radius(4), s.Cursor(s.CursorPointer), s.MaxWidth(180), s.Overflow(s.Clip),
							)
							pick.Children(func() {
								ui.Text(term).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
									return s.Of(s.FontSize(12), s.FontWeight(500), s.TextColor(tk.TextHeading))
								}), s.SingleLine(true))
							})
							pick.OnClick(func() {
								a.globalSearchQuery = term
								a.recordGlobalSearchHistory(term)
								a.publishUI(changeCatalog | changeNavigation)
							})
							del := ui.ButtonBase().Label(func() string { return tr("移除此记录")() + " " + term }).Style(
								s.Width(18), s.Height(18), s.Radius(9), s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
								s.Cursor(s.CursorPointer),
								theme.Style(func(tk *theme.Tokens) s.Attr { return s.Hover(s.Background(tk.FillSecondary)) }),
							)
							del.Tooltip(tr("移除此记录"))
							del.Children(func() {
								ui.Icon(lucide.X()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
									return s.Of(s.FontSize(11), s.TextColor(tk.TextTertiary))
								}))
							})
							del.OnClick(func() {
								a.removeGlobalSearchHistory(term)
								a.publishUI(changeCatalog)
							})
						})
					})
				})
			})
		})
	})
}

// pagesSearchStripWindow is the slice of one config's search-hit strip built
// around its horizontal scroll position: the cards in [first, last). limit is
// the strip's current expansion, so "展开更多" widens it in place.
type pagesSearchStripWindow struct {
	first int
	last  int
	limit int
}

// pagesSearchStripCard is one hit of a search strip with its index in the
// strip and its stable selection ID, so the keyed row of a card that survives
// a horizontal scroll step stays mounted with its thumbnail, focus and probe
// watchers intact.
type pagesSearchStripCard struct {
	idx int
	eid string
	ch  model.Channel
}

// pagesSearchStripCardKey keys a strip card's row by its selection ID and its
// index in the hits, which is stable across a scroll step (the scroll moves the
// window, not the hits) and keeps duplicate IDs of different entries apart.
type pagesSearchStripCardKey struct {
	eid string
	idx int
}

// mountSearchGroup renders one config's strip of hits.
func (a *app) mountSearchGroup(w *windowSignals, tr func(string) func() string, data *ui.Signal[pagesSearchData], cards, probeEpoch, settingsRev *ui.Signal[uint64], syncPlayback func(), g pagesSearchGroupData, r ui.ListRow) {
	cfg := g.cfg
	hits := g.hits
	if cfg == nil {
		return
	}
	showGroup := a.settings.showGroup && !cfg.HideGroup()
	stored := 20
	if a.searchStripLimit != nil && a.searchStripLimit[cfg.ID] > stored {
		stored = a.searchStripLimit[cfg.ID]
	}
	// The limit is a signal, not a mount-time snapshot: "展开更多" must widen
	// the strip past its first 20 hits without the row being remade.
	limitSig := ui.NewSignal(min(len(hits), stored))
	limitNow := func() int { return min(len(hits), limitSig.Get()) }
	remainingNow := func() int { return len(hits) - limitNow() }
	expand := func() {
		if a.searchStripLimit == nil {
			a.searchStripLimit = make(map[string]int)
		}
		next := min(len(hits), limitSig.Peek()+20)
		a.searchStripLimit[cfg.ID] = next
		limitSig.Set(next)
		a.publishUI(changeCatalog)
	}
	ui.Column().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Icon(configTypeIcon(cfg.Type)).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(14), s.TextColor(tk.TextSecondary))
			}), s.NoShrink(true))
			ui.Text(cfg.DisplayTitle()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(14), s.FontWeight(600), s.TextColor(tk.TextHeading))
			}), s.SingleLine(true))
			ui.Text(func() string { return fmt.Sprintf(tr("共 %d 个频道")(), len(hits)) }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(12), s.TextColor(tk.TextDescription))
			}), s.SingleLine(true))
			ui.Spacer()
			ui.Show(func() bool { return remainingNow() > 0 }, func() {
				action.Button(func() string { return fmt.Sprintf(tr("展开更多 (+%d)")(), remainingNow()) }, action.ButtonProps{
					Variant: action.Text, Size: theme.Small,
				}).OnClick(expand)
			})
		})
		const pitch = 206
		extra := a.pagesExtra()
		strip := extra.searchStrips[cfg.ID]
		if strip == nil {
			if extra.searchStrips == nil {
				extra.searchStrips = make(map[string]*ui.ScrollState)
			}
			strip = ui.NewScrollState()
			extra.searchStrips[cfg.ID] = strip
		}
		stripWindowNow := func() pagesSearchStripWindow {
			width := float32(0)
			if w != nil && w.size != nil {
				width = w.size.Get().Width
			}
			if width <= 0 {
				width = fallbackWindowWidth
			}
			limit := limitNow()
			first := min(limit, max(0, int(strip.X()/pitch)-1))
			last := min(limit, first+int(width/pitch)+3)
			return pagesSearchStripWindow{first: first, last: last, limit: limit}
		}
		scroll := ui.ScrollView().TrackScroll(strip).Style(s.Width(s.Fill), s.Direction(s.Horizontal), s.Overflow(s.ScrollX))
		scroll.Children(func() {
			ui.Row().Style(s.Gap(10), s.Padding(2, 0, 10, 0)).Children(func() {
				// The leading and trailing spacers carry the off-window width; the
				// keyed For keeps a card's row mounted while it stays inside the
				// window, so a horizontal scroll step no longer tears down and
				// remounts every visible thumbnail, focus and probe watcher.
				ui.Show(func() bool { return stripWindowNow().first > 0 }, func() {
					ui.Box().Style(s.Width(func() float32 {
						return float32(stripWindowNow().first)*pitch - 10
					}), s.NoShrink(true))
				})
				ui.For(func() []pagesSearchStripCard {
					win := stripWindowNow()
					out := make([]pagesSearchStripCard, 0, win.last-win.first)
					for i := win.first; i < win.last; i++ {
						ch := hits[i]
						out = append(out, pagesSearchStripCard{idx: i, eid: itemSelectionID(ch, false), ch: ch})
					}
					return out
				}, func(entry pagesSearchStripCard) pagesSearchStripCardKey {
					return pagesSearchStripCardKey{eid: entry.eid, idx: entry.idx}
				}, func(entry pagesSearchStripCard) {
					ch, idx, eid := entry.ch, entry.idx, entry.eid
					probeKey := ui.NewMemo(func() string {
						if probeEpoch != nil {
							_ = probeEpoch.Get()
						}
						return a.channelProbeCacheKeyCached(cfg, ch, eid)
					})
					// The strip has no per-card wake signal of its own: the
					// page's epoch and capture-completion watchers re-request
					// every card the moment it is built, so a card whose
					// capture was evicted is retried without reopening search.
					a.mountChannelCardProbe(cfg, ch, probeKey.Get, probeEpoch, cards, settingsRev, syncPlayback)
					card := ui.Column().Style(s.Width(196), s.Height(142), s.Gap(6), s.NoShrink(true))
					card.ContextMenu(func(m *ui.Menu) {
						a.buildChannelMenu(m, cfg.ID, ch, hits, idx, false)
					})
					card.Children(func() {
						playBtn := ui.ButtonBase().Label(func() string { return tr("播放")() + " " + ch.Name() }).Style(
							s.Width(s.Fill), s.Grow(1), s.Padding(0), s.Radius(10), s.Overflow(s.Clip), s.Cursor(s.CursorPointer),
							s.BorderWidth(1),
							theme.Style(func(tk *theme.Tokens) s.Attr {
								return s.Of(
									s.BorderColor(tk.BorderSecondary),
									s.Hover(s.BorderColor(tk.Border)),
									s.Pressed(s.BorderColor(tk.TextTertiary)),
								)
							}),
						)
						playBtn.Children(func() {
							ui.Box().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
								a.mountChannelCardThumbnail(cfg, ch, probeKey.Get, cards, settingsRev)
								badges := a.pagesCardBadgeState(cfg, ch, probeKey.Get, cards, settingsRev)
								mountCardTopRightBadges(badges)
								ui.Show(func() bool { return badges.Get().ipv6 }, func() {
									mountCardDarkPill("IPv6", 9.5, 600, 0.62, s.Position(s.Absolute), s.Bottom(6), s.Left(6), s.Padding(1, 5))
								})
								ui.Show(func() bool { return showGroup }, func() {
									mountCardDarkPill(ch.Group(), 10, 500, 0.62, s.Position(s.Absolute), s.Bottom(6), s.Right(6), s.MaxWidth(92), s.Overflow(s.Clip), s.Padding(1, 6))
								})
							})
						})
						playBtn.OnClick(func() {
							a.recordGlobalSearchHistory(a.globalSearchQuery)
							a.openChannelInPlayerFromConfig(cfg.ID, ch, hits, idx)
						})
						titleBtn := ui.ButtonBase().Label(func() string { return ch.Name() }).Style(
							s.Direction(s.Horizontal), s.Width(s.Fill), s.Height(24), s.Align(s.Center), s.Justify(s.Start),
							s.Padding(0, 2), s.Gap(6), s.NoShrink(true), s.Cursor(s.CursorPointer),
						)
						titleBtn.Children(func() {
							ui.Text(ch.Name()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
								return s.Of(s.FontSize(12.5), s.FontWeight(600), s.TextColor(tk.TextHeading))
							}), s.SingleLine(true), s.Grow(1), s.MinWidth(0))
							ui.Show(func() bool {
								if w.catalog.favoritesRev != nil {
									_ = w.catalog.favoritesRev.Get()
								}
								return a.isChannelFavorited(cfg, ch)
							}, func() { mountFavHeartIcon(11) })
						})
						titleBtn.OnClick(func() {
							a.recordGlobalSearchHistory(a.globalSearchQuery)
							a.openChannelInPlayerFromConfig(cfg.ID, ch, hits, idx)
						})
					})
				})
				ui.Show(func() bool { return stripWindowNow().last < limitNow() }, func() {
					ui.Box().Style(s.Width(func() float32 {
						win := stripWindowNow()
						return float32(win.limit-win.last)*pitch - 10
					}), s.NoShrink(true))
				})
				ui.Show(func() bool { return remainingNow() > 0 }, func() {
					moreBtn := ui.ButtonBase().Label(func() string { return fmt.Sprintf(tr("展开更多 (+%d)")(), remainingNow()) }).Style(
						s.Direction(s.Vertical), s.Width(148), s.Height(142), s.NoShrink(true), s.Align(s.Center), s.Justify(s.Center), s.Gap(6),
						s.Cursor(s.CursorPointer), s.BorderWidth(1),
						theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(
								s.Radius(tk.BorderRadius), s.Background(tk.FillQuaternary), s.BorderColor(tk.BorderSecondary),
								s.Hover(s.Background(tk.FillSecondary)),
								s.Pressed(s.Background(tk.FillTertiary)),
							)
						}),
					)
					moreBtn.Children(func() {
						ui.Text(tr("展开更多")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(s.FontSize(13), s.FontWeight(600), s.TextColor(tk.TextHeading))
						}))
						ui.Text(func() string { return fmt.Sprintf(tr("剩余 %d 个频道")(), remainingNow()) }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(s.FontSize(11.5), s.TextColor(tk.TextDescription))
						}))
					})
					moreBtn.OnClick(expand)
				})
			})
		})
	})
	_ = r
}

// mountSearchHydrationFailure renders the retry row of a failed hydration.
func (a *app) mountSearchHydrationFailure(tr func(string) func() string, data *ui.Signal[pagesSearchData]) {
	ui.Row().Style(
		s.Align(s.Center), s.Gap(8), s.Padding(4, 8),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Of(s.Radius(tk.BorderRadiusSM), s.Background(tk.WarningBg)) }),
	).Children(func() {
		ui.Icon(lucide.TriangleAlert()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.FontSize(14), s.TextColor(tk.Warning))
		}), s.NoShrink(true))
		ui.Text(func() string {
			return tr("读取配置失败")() + " · " + fmt.Sprintf(tr("共 %d 项配置")(), data.Get().failed)
		}).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.FontSize(13), s.FontWeight(600), s.TextColor(tk.TextHeading))
		}))
		action.Button(tr("重试"), action.ButtonProps{Size: theme.Small}).Style(s.NoShrink(true)).OnClick(func() {
			a.retrySearchHydration(data.Peek().scope)
			a.publishUI(changeCatalog)
		})
	})
}

// mountSearchHydratingHint renders the muted line that says the search scope is
// still reading configs from SQLite.
func (a *app) mountSearchHydratingHint(tr func(string) func() string, data *ui.Signal[pagesSearchData]) {
	ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
		ui.Icon(lucide.RefreshCw()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.FontSize(12), s.TextColor(tk.TextQuaternary))
		}), s.NoShrink(true))
		ui.Text(tr("加载中...")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.FontSize(11.5), s.TextColor(tk.TextDescription))
		}), s.SingleLine(true))
		ui.Text(func() string { return fmt.Sprintf("(%d)", data.Get().hydrating) }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.FontSize(11.5), s.TextColor(tk.TextQuaternary))
		}), s.SingleLine(true))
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

// channelLatencyTagPropsKeyed returns the channel's latency tag properties with
// the card's probe cache key already resolved.
func (a *app) channelLatencyTagPropsKeyed(cfg *model.Config, ch model.Channel, probeKey string) (string, display.TagColor, bool) {
	_, hideDelay := a.channelDisplayPolicy(cfg, ch)
	if !a.settings.showDelay || hideDelay || a.previewMgr == nil {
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

func formatChannelLatency(delayMs int) string {
	if delayMs >= 0 && delayMs < len(commonChannelLatencyLabels) {
		return commonChannelLatencyLabels[delayMs]
	}
	return strconv.Itoa(delayMs) + " ms"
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
			a.dispatchUIQuiet(func() uiChange { return a.pagesProbeCompletionBits() })
		}()
	}
	return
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
		a.dispatchUI(changeCatalog, func() {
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
		if err := a.deleteRecentlyPlayedGuarded(a.store, key); err != nil {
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
				a.recentPlayedRev++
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
		a.recentPlayedRev++
	}
	a.noteLaunchIntent()
	a.setNotice(a.locText("已移除最近播放记录"), false)
	a.publishUI(changeCatalog)
	return nil
}

func (a *app) canReorderHomeChannels(cfg *model.Config) bool {
	return a.activeTab != "search" && isConfigWritable(cfg) && strings.TrimSpace(a.searchQuery) == "" &&
		a.selectedFilter == "" && !a.pagesExtra().hasHomeSortOrFilter()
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
		a.dispatchUI(changeCatalog|changeCatalogCards, func() {
			if ctx.Err() != nil || a.previewPaused || a.pagesProbeNetSignature() != netSig ||
				cfg.NoPreview != cfgSnap.NoPreview || len(cfg.Channels) != len(cfgSnap.Channels) ||
				!a.applyManualPreviewInvalidation(target, mgr, invalidate, latencyKeys) {
				return
			}
			if wantPreviews {
				a.armManualPreviewKeys(target, armedKeys)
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

const channelCardMaxWidth = float32(152-4-24-6) * 16.0 / 9.0

var commonChannelLatencyLabels = func() [1001]string {
	var labels [1001]string
	for i := range labels {
		labels[i] = strconv.Itoa(i) + " ms"
	}
	return labels
}()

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

type recentConfigSnapshot struct {
	cfg        *model.Config
	needSQLite bool
}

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
