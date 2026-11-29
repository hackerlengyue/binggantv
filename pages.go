package main

import (
	"container/list"
	"context"
	"fmt"
	"image"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"kankan/internal/dlna"
	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/netx"
	"kankan/internal/player"
	"kankan/internal/preview"
)

func svgFillIcon(shapes string) *ui.SVG {
	return ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16" fill="currentColor">` + shapes + `</svg>`))
}

// locText translates a zh-Hans UI phrase into the language chosen in Settings. A phrase the
// dictionary does not cover yet falls back to the zh-Hans phrase itself.
func (a *app) locText(zh string) string {
	return i18n.T(a.settings.language, zh)
}

// pageModalOpen reports whether this window has a modal open, so a page-level Escape shortcut
// leaves the modal to close itself instead of also leaving batch or edit mode behind it.
func (a *app) pageModalOpen() bool {
	return a.channelModalOpen || a.editChModalOpen || a.detailChModalOpen || a.catModalOpen ||
		a.batchMoveModalOpen || a.configsBatchDeleteOpen || a.guideModalOpen || a.deleteConfirmOpen ||
		a.editCfgModalOpen || a.lanModalOpen || a.addModalOpen || a.scanModalOpen ||
		a.pagesExtra().batchDeleteConfirmOpen
}

// pagesExtraState keeps the page-local state pages.go and channel_manage.go need beyond a *app's
// own fields. It is keyed by the app (see pagesExtra), so every app, and every test, gets its own
// independent state without touching the app struct in main.go.
type pagesExtraState struct {
	// Pending destructive confirmation on the Channels or Favorites page.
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

	// The query the global search strip limits belong to.
	globalSearchQuerySeen string

	// Per-frame network fingerprint and the probe keys memoized under it.
	probeNetSig string
	probeKeys   map[pagesProbeKey]string

	homeProjKey pagesHomeProjectionKey
	homeProj    pagesChannelProjection
	homeProjOK  bool

	favProjKey pagesFavProjectionKey
	favProj    pagesChannelProjection
	favProjOK  bool

	searchProj pagesSearchProjection

	thumbLRU pagesBitmapLRU
	logoLRU  pagesBitmapLRU

	// searchScope narrows the aggregated search to the applied config ("current") or
	// searches every config ("" / "all"). It is read by globalSearchProjection, so the
	// cached projection is rebuilt when the scope changes.
	searchScope string

	// marqueeClickSuppress swallows the click a card reports right after a drag-box
	// selection, so a drag never also toggles the channel it started on.
	marqueeClickSuppress bool

	// marqueePainted holds the card boxes painted in the last completed frame per page
	// prefix, and marqueePainting the ones the frame being laid out registers. Cards register
	// through Element.Draw, so a virtualized grid reports exactly the boxes it painted.
	// marqueeWrapRects holds the marquee wrapper's window box from its last paint: input
	// handlers run outside the build, where an Element from the previous pass has expired.
	marqueePainted   map[string]map[string]pagesMarqueeCard
	marqueePainting  map[string]map[string]pagesMarqueeCard
	marqueeWrapRects map[string]ui.Rect

	// batchSelectionSig fingerprints a.batchSelected so the grid's multi-selection can be
	// reused across frames instead of being rebuilt over every listed item.
	batchSelectionSig uint64
	gridSelections    map[*ui.GridState]pagesGridSelectionCache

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
	logoDecodeImages  map[string]image.Image
	logoDecodeMissed  map[string]bool
}

// pagesGridSelectionCache is one grid's multi-selection kept across frames while
// a.batchSelected has not changed under it.
type pagesGridSelectionCache struct {
	sel *ui.Selection[string]
	sig uint64
}

// pagesMarqueeCard is the painted box of one channel card and of its play area, in
// window DIPs, as the drag-box selection hit-tests against them.
type pagesMarqueeCard struct {
	eid     string
	card    ui.Rect
	play    ui.Rect
	hasPlay bool
}

// pagesIPv6Checker is the slice of *netx.IPv6Detector the badge uses; tests can substitute
// a deterministic checker without touching the network.
type pagesIPv6Checker interface {
	HasIPv6(ctx context.Context, rawURL string) bool
	CachedHasIPv6(rawURL string) (bool, bool)
}

// pagesNewIPv6Checker builds the per-app detector; a package variable so a test may
// substitute one that never resolves through the system resolver.
var pagesNewIPv6Checker = func() pagesIPv6Checker { return netx.NewIPv6Detector() }

const (
	// pagesSearchScopeCurrent narrows 聚合搜索 to the applied config; "all" (the zero
	// value, so the historical behavior) searches every config.
	pagesSearchScopeCurrent = "current"
	pagesSearchScopeAll     = "all"
)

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
	configID string
	cfgRev   int64
	memRev   uint64
	filter   string
	query    string
	channels int
	banned   int
}

type pagesFavProjectionKey struct {
	rev   uint64
	query string
	count int
	first string
	last  string
}

type pagesSearchGroup struct {
	cfg   *model.Config
	hits  []model.Channel
	ids   []string
	index map[string]int
}

type pagesSearchProjection struct {
	valid     bool
	query     string
	scopeCfg  string
	cfgPtrs   []*model.Config
	cfgRevs   []int64
	cfgLens   []int
	cfgArch   []bool
	groups    []pagesSearchGroup
	totalHits int
}

// matches reports whether cfgs is the same list of configs, at the same generations, the
// projection was built from.
func (sp *pagesSearchProjection) matches(cfgs []*model.Config) bool {
	if len(sp.cfgPtrs) != len(cfgs) {
		return false
	}
	for i, cfg := range cfgs {
		if sp.cfgPtrs[i] != cfg || sp.cfgRevs[i] != cfg.Rev || sp.cfgLens[i] != len(cfg.Channels) || sp.cfgArch[i] != cfg.Archive {
			return false
		}
	}
	return true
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
	if limit <= 0 || len(cache) < limit {
		return
	}
	if l.order == nil {
		l.order = list.New()
	}
	// Drop recency entries of tiles the cache already released, so the loop below can never
	// walk bookkeeping for keys that are not in the map.
	for key, el := range l.index {
		if _, ok := cache[key]; !ok {
			l.order.Remove(el)
			delete(l.index, key)
		}
	}
	for len(cache) >= limit {
		el := l.order.Back()
		if el == nil {
			// The cache holds entries this LRU never saw (a reloaded map): drop an
			// arbitrary one so the bound still holds.
			for key := range cache {
				delete(cache, key)
				break
			}
			continue
		}
		key, _ := el.Value.(string)
		l.order.Remove(el)
		delete(l.index, key)
		delete(cache, key)
	}
}

// reset forgets the recency list, used when the cache map is replaced wholesale.
func (l *pagesBitmapLRU) reset() {
	l.order = list.New()
	l.index = make(map[string]*list.Element)
}

// batchSelectedSignature fingerprints the chosen IDs of a.batchSelected independently of
// map iteration order, so beginChannelGridSelection can tell whether the selection changed
// without walking every listed item.
func (a *app) batchSelectedSignature() uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var sum, xor uint64
	count := uint64(0)
	for key, on := range a.batchSelected {
		if !on {
			continue
		}
		count++
		h := uint64(offset64)
		for i := 0; i < len(key); i++ {
			h ^= uint64(key[i])
			h *= prime64
		}
		sum += h
		xor ^= h
	}
	return count*prime64 ^ sum ^ (xor * 31)
}

// resetGridSelectionCaches clears every grid's reused multi-selection, e.g. after batch mode
// ends or the whole page switches identity.
func (a *app) resetGridSelectionCaches() {
	a.pagesExtra().gridSelections = nil
}

// takeLogoDecoded pops an image a background logo worker decoded under cacheKey.
func (e *pagesExtraState) takeLogoDecoded(cacheKey string) image.Image {
	e.logoDecodeMu.Lock()
	defer e.logoDecodeMu.Unlock()
	img, ok := e.logoDecodeImages[cacheKey]
	if !ok {
		return nil
	}
	delete(e.logoDecodeImages, cacheKey)
	return img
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
	if img := e.logoDecodeImages[cacheKey]; img != nil {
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
// img nil records a miss at this epoch; the UI thread decides whether a nil may be cached
// permanently (it must not while the logo index has not been published).
func (e *pagesExtraState) finishLogoDecode(cacheKey string, epoch uint64, img image.Image) {
	e.logoDecodeMu.Lock()
	defer e.logoDecodeMu.Unlock()
	if epoch != e.logoDecodeEpoch {
		return
	}
	delete(e.logoDecodePending, cacheKey)
	if img == nil {
		if e.logoDecodeMissed == nil {
			e.logoDecodeMissed = make(map[string]bool)
		}
		e.logoDecodeMissed[cacheKey] = true
		return
	}
	if e.logoDecodeImages == nil {
		e.logoDecodeImages = make(map[string]image.Image)
	}
	if len(e.logoDecodeImages) >= 256 {
		clear(e.logoDecodeImages)
	}
	e.logoDecodeImages[cacheKey] = img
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
	if len(e.ipv6InFlight) >= 512 {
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
	flag("custom-proxy", a.settings.useCustomProxy)
	flag("rtsp-tcp", a.settings.rtspOverTCP)
	field("custom-proxy-type", a.settings.customProxyType)
	field("custom-proxy-addr", a.settings.customProxyAddr)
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
	cfgID := ""
	cfgRev := int64(0)
	if cfg != nil {
		cfgID = cfg.ID
		cfgRev = cfg.Rev
	}
	key := pagesProbeKey{cfgID: cfgID, cfgRev: cfgRev, memRev: a.configRevs[cfgID], netSig: netSig, entryID: entryID}
	if cached, ok := extra.probeKeys[key]; ok {
		return cached
	}
	cached := a.channelProbeCacheKey(cfg, ch)
	if extra.probeKeys == nil {
		extra.probeKeys = make(map[pagesProbeKey]string)
	}
	if len(extra.probeKeys) >= 4096 {
		clear(extra.probeKeys)
	}
	extra.probeKeys[key] = cached
	return cached
}

// homeChannelsProjection returns the Channels page's filtered list, rebuilt only when the
// config generation, the category filter or the search text changes.
func (a *app) homeChannelsProjection(cfg *model.Config) *pagesChannelProjection {
	extra := a.pagesExtra()
	query := strings.TrimSpace(strings.ToLower(a.searchQuery))
	key := pagesHomeProjectionKey{
		configID: cfg.ID,
		cfgRev:   cfg.Rev,
		memRev:   a.configRevs[cfg.ID],
		filter:   a.selectedFilter,
		query:    query,
		channels: len(cfg.Channels),
		banned:   len(cfg.BanCategoryList),
	}
	if extra.homeProjOK && extra.homeProjKey == key {
		return &extra.homeProj
	}
	banned := make(map[string]bool, len(cfg.BanCategoryList))
	for _, b := range cfg.BanCategoryList {
		banned[b] = true
	}
	items := make([]model.Channel, 0, len(cfg.Channels))
	for _, ch := range cfg.Channels {
		if banned[ch.Group()] {
			continue
		}
		if a.selectedFilter != "" && ch.Group() != a.selectedFilter {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(ch.Name()), query) && !strings.Contains(strings.ToLower(ch.Group()), query) {
			continue
		}
		items = append(items, ch)
	}
	proj := pagesChannelProjection{
		items:   items,
		itemIDs: make([]string, len(items)),
		index:   make(map[string]int, len(items)),
	}
	for i := range items {
		id := items[i].EntryID()
		proj.itemIDs[i] = id
		if _, exists := proj.index[id]; !exists {
			proj.index[id] = i
		}
	}
	extra.homeProjKey, extra.homeProj, extra.homeProjOK = key, proj, true
	return &extra.homeProj
}

// favoritesChannelsProjection returns the Favorites page's filtered list, rebuilt only when the
// favorites generation or the search text changes.
func (a *app) favoritesChannelsProjection() *pagesChannelProjection {
	extra := a.pagesExtra()
	query := strings.TrimSpace(strings.ToLower(a.favSearchQuery))
	key := pagesFavProjectionKey{rev: a.favoritesRev, query: query, count: len(a.favorites)}
	if key.count > 0 {
		key.first = a.favorites[0].Key
		key.last = a.favorites[key.count-1].Key
	}
	if extra.favProjOK && extra.favProjKey == key {
		return &extra.favProj
	}
	items := make([]model.Channel, 0, len(a.favorites))
	for _, fav := range a.favorites {
		ch := fav.Channel
		if query != "" && !strings.Contains(strings.ToLower(ch.Name()), query) && !strings.Contains(strings.ToLower(ch.Group()), query) {
			continue
		}
		items = append(items, ch)
	}
	proj := pagesChannelProjection{
		items:   items,
		itemIDs: make([]string, len(items)),
		index:   make(map[string]int, len(items)),
	}
	for i := range items {
		id := items[i].Key()
		proj.itemIDs[i] = id
		if _, exists := proj.index[id]; !exists {
			proj.index[id] = i
		}
	}
	extra.favProjKey, extra.favProj, extra.favProjOK = key, proj, true
	return &extra.favProj
}

// globalSearchProjection returns the Aggregated Search page's per-config hits, rebuilt only when
// a config changes, the query changes, or the 当前配置 / 所有配置 scope changes.
func (a *app) globalSearchProjection(q string) *pagesSearchProjection {
	extra := a.pagesExtra()
	scopeCfg := ""
	if extra.searchScope == pagesSearchScopeCurrent {
		scopeCfg = a.activeConfigID
	}
	// A lazily listed inactive config has no channels in memory, and a config the user just
	// switched to may not be hydrated yet either. Load every config this search scope will
	// scan before building (or reusing) the projection, or their channels silently contribute
	// zero hits. After the first load each call is an O(1) no-op.
	a.ensureSearchScopeChannels(scopeCfg)
	if extra.searchProj.valid && extra.searchProj.query == q && extra.searchProj.scopeCfg == scopeCfg &&
		extra.searchProj.matches(a.configs) {
		return &extra.searchProj
	}
	sp := pagesSearchProjection{
		valid:    true,
		query:    q,
		scopeCfg: scopeCfg,
		cfgPtrs:  make([]*model.Config, 0, len(a.configs)),
		cfgRevs:  make([]int64, 0, len(a.configs)),
		cfgLens:  make([]int, 0, len(a.configs)),
		cfgArch:  make([]bool, 0, len(a.configs)),
	}
	for _, cfg := range a.configs {
		sp.cfgPtrs = append(sp.cfgPtrs, cfg)
		sp.cfgRevs = append(sp.cfgRevs, cfg.Rev)
		sp.cfgLens = append(sp.cfgLens, len(cfg.Channels))
		sp.cfgArch = append(sp.cfgArch, cfg.Archive)
		if cfg.Archive {
			continue
		}
		if scopeCfg != "" && cfg.ID != scopeCfg {
			continue
		}
		var hits []model.Channel
		for _, ch := range cfg.Channels {
			if strings.Contains(strings.ToLower(ch.Name()), q) || strings.Contains(strings.ToLower(ch.Group()), q) {
				hits = append(hits, ch)
			}
		}
		if len(hits) == 0 {
			continue
		}
		group := pagesSearchGroup{
			cfg:   cfg,
			hits:  hits,
			ids:   make([]string, len(hits)),
			index: make(map[string]int, len(hits)),
		}
		for i := range hits {
			id := hits[i].EntryID()
			group.ids[i] = id
			if _, exists := group.index[id]; !exists {
				group.index[id] = i
			}
		}
		sp.groups = append(sp.groups, group)
		sp.totalHits += len(hits)
	}
	extra.searchProj = sp
	return &extra.searchProj
}

// ensureSearchScopeChannels hydrates every config the active 聚合搜索 scope scans: the
// applied config for 当前配置, or every non-archived config for 所有配置. Each config is read
// from SQLite at most once per app session, so entering all-config search pays one lazy load
// per unhydrated config instead of showing incomplete results forever.
func (a *app) ensureSearchScopeChannels(scopeCfg string) {
	if a.store == nil {
		return
	}
	if scopeCfg != "" {
		a.ensureConfigChannelsLoaded(scopeCfg)
		return
	}
	for _, cfg := range a.configs {
		if cfg == nil || cfg.Archive {
			continue
		}
		a.ensureConfigChannelsLoaded(cfg.ID)
	}
}

// setListedChannelSelection chooses (on) or clears every listed channel of the batch selection,
// leaving selections the page filters out untouched.
func (a *app) setListedChannelSelection(items []model.Channel, isFavList, on bool) {
	if a.batchSelected == nil {
		a.batchSelected = make(map[string]bool)
	}
	for _, ch := range items {
		id := itemSelectionID(ch, isFavList)
		if on {
			a.batchSelected[id] = true
		} else {
			delete(a.batchSelected, id)
		}
	}
}

// invertListedChannelSelection flips the batch selection of every listed channel and keeps the
// selections the page filters out as they are.
func (a *app) invertListedChannelSelection(items []model.Channel, isFavList bool) {
	if a.batchSelected == nil {
		a.batchSelected = make(map[string]bool)
	}
	for _, ch := range items {
		id := itemSelectionID(ch, isFavList)
		if a.batchSelected[id] {
			delete(a.batchSelected, id)
		} else {
			a.batchSelected[id] = true
		}
	}
}

// bindChannelBatchShortcuts binds the batch keys of the Channels and Favorites pages: Esc leaves
// batch mode, and Cmd+A selects every listed channel while batch mode is on. Cmd+A stays with a
// text field that has the focus, so it still selects the text being typed. The grid binds Cmd+A
// too when it holds the keyboard; both paths select the same listed set.
func (a *app) bindChannelBatchShortcuts(c *ui.Context, items []model.Channel, isFavList bool) {
	if a.batchSelectMode && !c.FocusTakesText() {
		c.OnShortcut(ui.Cmd, ui.KeyA, func() {
			if a.batchSelectMode {
				a.setListedChannelSelection(items, isFavList, true)
			}
		})
	}
	c.OnShortcut(0, ui.KeyEscape, func() {
		if !a.batchSelectMode || a.pageModalOpen() {
			return
		}
		a.batchSelectMode = false
		clear(a.batchSelected)
	})
}

// App icons backed by Lobe MyGo's Lucide icon set (plus a filled heart).
var (
	iconSidebar      = lucide.PanelLeft()
	iconGlobe        = lucide.Globe()
	iconHeart        = svgFillIcon(`<path d="M8 13.8s-5.4-3.3-6.4-6.4C1 5.2 2.4 3 4.8 3c1.3 0 2.4.7 3.2 1.7C8.8 3.7 9.9 3 11.2 3c2.4 0 3.8 2.2 3.2 4.4-1 3.1-6.4 6.4-6.4 6.4z"/>`)
	iconHeartOutline = lucide.Heart()
	iconFolderGear   = lucide.FolderCog()
	iconSettings     = lucide.Settings()
	iconSearch       = lucide.Search()
	iconQuickPlay    = lucide.Tv()
	iconHelpCircle   = lucide.CircleHelp()
	iconChevronDown  = lucide.ChevronDown()
	iconRefresh      = lucide.RefreshCw()
	iconShare        = lucide.Share()
	iconDocSearch    = lucide.ScanSearch()
	iconLinkPlus     = lucide.Plus()
	iconClock        = lucide.Clock()
	iconFilm         = lucide.Film()
	iconFolder       = lucide.Folder()
	iconMedia        = lucide.Tv()
	iconPlaySolid    = lucide.Play()
	iconPauseSolid   = lucide.Pause()
	iconPrev         = lucide.SkipBack()
	iconNext         = lucide.SkipForward()
	iconVolume       = lucide.Volume2()
	iconMute         = lucide.VolumeX()
	iconPin          = lucide.Pin()
	iconInfo         = lucide.Info()
	iconEPG          = lucide.Calendar()
	iconRoutes       = lucide.Layers()
	iconCast         = lucide.Cast()
	iconPiP          = lucide.PictureInPicture()
	iconMore         = lucide.Ellipsis()
	iconDisk         = lucide.HardDrive()
	iconSliders      = lucide.Sliders()
	iconSubtitle     = lucide.Subtitles()
	iconFlask        = lucide.FlaskConical()
	iconListIcon     = lucide.List()
)

func (a *app) renderTabBody(c *ui.Context) {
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
	if isFavList {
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

// renderChannelThumbnail renders FFmpeg preview, remote tvg-logo, built-in logo, or icon fallback.
func (a *app) renderChannelThumbnail(c *ui.Context, cfg *model.Config, ch model.Channel) {
	a.renderChannelThumbnailKeyed(c, cfg, ch, a.channelProbeCacheKey(cfg, ch))
}

// renderChannelThumbnailKeyed is renderChannelThumbnail with the card's probe cache key already
// resolved, so one card's preview, resolution and latency all reuse one SHA-256 computation.
func (a *app) renderChannelThumbnailKeyed(c *ui.Context, cfg *model.Config, ch model.Channel, probeKey string) {
	tk := lobeTokens(c)
	if a.isLiveUI() && !a.previewPaused {
		a.requestChannelPreviewAndLatencyKeyed(cfg, ch, probeKey, false, false)
	}
	// 1. FFmpeg live preview thumbnail if enabled & cached. Only the in-memory cache is
	// consulted here: the request above warms a disk-cached frame on a background worker, so
	// a render pass never reads or decodes the filesystem (Perf #7).
	if a.settings.showPreview && a.previewMgr != nil && (cfg == nil || !cfg.NoPreview) {
		if img, ok := a.previewMgr.GetMemoryThumbnail(probeKey); ok && img != nil {
			if bm := a.getThumbBitmap(probeKey, img); bm != nil {
				ui.Image(c, bm).Fill().Fit(ui.Cover)
				return
			}
		}
	}
	// 2. Remote tvg-logo using the channel's effective HTTP route.
	if logoURL := strings.TrimSpace(ch[model.KeyTvgLogo]); a.isLiveUI() && (strings.HasPrefix(logoURL, "http://") || strings.HasPrefix(logoURL, "https://")) {
		if bm := a.getRemoteLogoBitmapWithContext(c, cfg, ch, logoURL); bm != nil {
			ui.Box(c).Fill().Center().Padding(10).Background(tk.FillQuaternary).Children(func() {
				ui.Image(c, bm).Fill().Fit(ui.Contain).Role(ui.RoleImage)
			})
			return
		}
	}
	// 3. Built-in channel logo library (respecting per-config HideBuiltinLogo).
	if bm := a.getLogoBitmapForConfig(cfg, ch.Name(), !tk.Dark); bm != nil {
		ui.Box(c).Fill().Center().Padding(10).Background(tk.FillQuaternary).Children(func() {
			ui.Image(c, bm).Fill().Fit(ui.Contain)
		})
		return
	}
	// 4. Clean subtle media icon fallback.
	ui.Box(c).Fill().Center().Background(tk.FillTertiary).Children(func() {
		ui.Icon(c, lucide.Tv()).FontSize(20).TextColor(tk.TextQuaternary)
	})
}

func (a *app) channelResolutionBadge(cfg *model.Config, ch model.Channel) string {
	return a.channelResolutionBadgeKeyed(cfg, ch, a.channelProbeCacheKey(cfg, ch))
}

// channelResolutionBadgeKeyed is channelResolutionBadge with the card's probe cache key already
// resolved.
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
	if a == nil || !a.settings.showIPv6Icon || ch == nil {
		return false
	}
	if ch.IsIPv6() {
		return true
	}
	rawURL := strings.TrimSpace(ch.URL())
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return false
	}
	det := a.ipv6Detector()
	if has, known := det.CachedHasIPv6(rawURL); known {
		return has
	}
	if a.hasDispatcher() {
		extra := a.pagesExtra()
		if extra.beginIPv6Probe(rawURL) {
			go func() {
				has := det.HasIPv6(a.baseContext(), rawURL)
				extra.finishIPv6Probe(rawURL)
				if has {
					a.dispatchTo(winScopeMain, func() {})
				}
			}()
		}
	}
	return false
}

func (a *app) renderResolutionBadge(c *ui.Context, cfg *model.Config, ch model.Channel, solid bool) {
	a.renderResolutionBadgeKeyed(c, cfg, ch, a.channelProbeCacheKey(cfg, ch), solid)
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
	lobeTag(c, label, display.TagInfo, variant)
}

func (a *app) channelLatencyTagProps(cfg *model.Config, ch model.Channel) (string, display.TagColor, bool) {
	return a.channelLatencyTagPropsKeyed(cfg, ch, a.channelProbeCacheKey(cfg, ch))
}

// channelLatencyTagPropsKeyed is channelLatencyTagProps with the card's probe cache key already
// resolved.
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
	return fmt.Sprintf("%d ms", entry.DelayMs), color, true
}

func (a *app) renderLatencyBadge(c *ui.Context, cfg *model.Config, ch model.Channel, absolute bool) {
	a.renderLatencyBadgeKeyed(c, cfg, ch, a.channelProbeCacheKey(cfg, ch), absolute)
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
	})
	if absolute {
		tag.Absolute().Top(6).Right(6)
	}
}

func (a *app) renderCardTopRightBadges(c *ui.Context, cfg *model.Config, ch model.Channel) {
	a.renderCardTopRightBadgesKeyed(c, cfg, ch, a.channelProbeCacheKey(cfg, ch))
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

// renderRecentlyPlayedStrip renders the capped 最近播放 pills and the 清空 action.
func (a *app) renderRecentlyPlayedStrip(c *ui.Context, tk *theme.Tokens) {
	visibleRecent := a.recentPlayed
	if a.settings.recentlyMax > 0 {
		if limit := max(1, int(a.settings.recentlyMax)); len(visibleRecent) > limit {
			visibleRecent = visibleRecent[:limit]
		}
	}
	ui.Row(c.Key("recent-strip-bar")).FillWidth().Shrink(0).Padding(8, 16).AlignItems(ui.Center).Gap(8).
		Background(tk.BgContainer).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(5).Shrink(0).Children(func() {
			ui.Icon(c, lucide.Clock()).FontSize(13).TextColor(tk.TextTertiary)
			ui.Text(c, a.locText("最近播放")).FontSize(12).FontWeight(500).TextColor(tk.TextSecondary).SingleLine()
		})
		ui.ScrollHorizontal(c.Key("recent-strip-scroll")).Grow(1).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				recentChs := make([]model.Channel, len(visibleRecent))
				recentCfgIDs := make([]string, len(visibleRecent))
				for i, r := range visibleRecent {
					recentChs[i] = r.Channel
					recentCfgIDs[i] = r.ConfigID
				}
				for i, rec := range visibleRecent {
					if action.Button(c.Key("recent-btn-"+rec.Key), rec.Channel.Name(), action.ButtonProps{
						Variant: action.Filled,
						Size:    theme.Small,
					}).Clicked() {
						a.openChannelInPlayerWithPlaylistConfigIDs(rec.ConfigID, rec.Channel, recentChs, recentCfgIDs, i)
					}
				}
			})
		})
		if action.Button(c.Key("recent-clear-btn"), a.locText("清空"), action.ButtonProps{
			Variant: action.Text,
			Size:    theme.Small,
		}).Clicked() {
			if a.store != nil {
				if err := a.store.ClearRecentlyPlayed(); err != nil {
					a.setNotice(a.locText("清空最近播放失败：")+err.Error(), true)
					return
				}
			}
			a.recentPlayed = nil
			a.setNotice(a.locText("已清空最近播放记录"), false)
		}
	})
	layout.Divider(c, layout.DividerProps{})
}

// renderCategoryChipBar renders APTV's top category strip on the Channels page: one horizontal
// row of pills for 全部频道, every enabled category of the applied config, and 未分类. A pill
// chooses the same a.selectedFilter the toolbar popover does, so the two stay in sync, and the
// active pill is highlighted. Banned categories stay out of the strip, as they are out of the
// popover.
func (a *app) renderCategoryChipBar(c *ui.Context, cfg *model.Config) {
	tk := lobeTokens(c)
	opts := a.filterOptionsForActive()
	hasUncategorized := slices.ContainsFunc(opts, func(opt filterTabOption) bool {
		return opt.value == model.DefaultUncategorizedGroup
	})
	banned := slices.Contains(cfg.BanCategoryList, model.DefaultUncategorizedGroup)
	if !hasUncategorized && !banned {
		opts = append(opts, filterTabOption{value: model.DefaultUncategorizedGroup, label: model.DefaultUncategorizedGroup})
	}
	ui.Row(c.Key("cat-chip-bar")).FillWidth().Shrink(0).Padding(8, 16).AlignItems(ui.Center).
		Background(tk.BgContainer).Children(func() {
		ui.ScrollHorizontal(c.Key("cat-chip-scroll")).Grow(1).MinWidth(0).Scrollbars(false).Children(func() {
			ui.Row(c).Gap(6).Padding(2, 0).AlignItems(ui.Center).Children(func() {
				for _, opt := range opts {
					value := opt.value
					label := a.locText(opt.label)
					active := a.selectedFilter == value
					chip := ui.ButtonBase(c.Key("cat-chip-"+value)).Padding(6, 10).Radius(999).
						Cursor(ui.CursorPointer).Shrink(0).
						Label(a.locText("分类：") + label)
					switch {
					case active:
						chip.Background(tk.Primary).Border(1, tk.Primary)
					case chip.Hovered():
						chip.Background(tk.FillTertiary).Border(1, tk.BorderSecondary)
					default:
						chip.Background(tk.FillQuaternary).Border(1, tk.BorderSecondary)
					}
					chip.Children(func() {
						color := tk.Text
						if active {
							color = tk.PrimaryForeground
						}
						ui.Text(c, label).FontSize(12).FontWeight(500).TextColor(color).SingleLine()
					})
					if chip.Clicked() {
						a.selectedFilter = value
					}
				}
			})
		})
	})
}

// renderChannelsPage renders real-APTV empty state, optional Recently Played strip,
// batch action bar, and virtualized Grid / 2-Column List / Compact views (group filtering lives in toolbar popover).
func (a *app) renderChannelsPage(c *ui.Context) {
	tk := lobeTokens(c)
	cfg := a.activeConfig()
	extra := a.pagesExtra()
	extra.probeNetSig = a.pagesProbeNetSignature()

	if cfg == nil {
		a.renderEmptyCentered(c, func() {
			ui.Text(c, a.locText("请先添加并应用一个配置")).FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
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
		return
	}

	// Ensure selectedFilter remains valid against non-banned categories.
	opts := a.filterOptionsForActive()
	validFilter := false
	for _, opt := range opts {
		if opt.value == a.selectedFilter {
			validFilter = true
			break
		}
	}
	if !validFilter {
		a.selectedFilter = ""
	}

	// APTV Ch. 1.1: the category strip under the toolbar. It writes a.selectedFilter, the
	// same field the toolbar popover uses, so choosing on either side lights the other.
	a.renderCategoryChipBar(c, cfg)

	// Optional Recently Played horizontal bar (configured under 通用 -> 标签栏).
	if a.settings.showRecently {
		if len(a.recentPlayed) == 0 {
			// An empty strip keeps its slot with one muted line instead of jumping the grid
			// up and back down when the first channel is played.
			ui.Row(c.Key("recent-empty-strip")).FillWidth().Shrink(0).Padding(7, 16).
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
	items := homeProj.items
	q := strings.TrimSpace(strings.ToLower(a.searchQuery))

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
					if err := a.batchDeleteChannelsFromConfig(target.ID, ids); err != nil {
						a.setNotice(err.Error(), true)
					} else {
						clear(a.batchSelected)
					}
				}
			})
		if !extra.batchDeleteConfirmOpen {
			extra.batchDeleteIDs = nil
			extra.batchDeleteCfgID = ""
			extra.batchDeleteCount = 0
		}
	}

	// The batch actions take the selected channels that are listed right now. A search, the
	// category filter and banned categories hide channels, and a hidden channel stays untouched
	// even when it is selected: the badge, 导出 M3U, 删除选中 and 移动分组 all go by this one list.
	var selectedChs []model.Channel
	if a.batchSelectMode {
		for _, ch := range items {
			if a.batchSelected[ch.EntryID()] {
				selectedChs = append(selectedChs, ch)
			}
		}
	}
	a.bindChannelBatchShortcuts(c, items, false)

	// Batch selection action bar when active.
	if a.batchSelectMode {
		selectedCount := len(selectedChs)
		ui.Row(c.Key("home-batch-bar")).FillWidth().Shrink(0).Wrap().Padding(8, 16).AlignItems(ui.Center).Gap(8).
			Background(tk.BgContainer).Children(func() {
			ui.Text(c, fmt.Sprintf(a.locText("已选 %d / %d 个频道"), selectedCount, len(items))).FontSize(12.5).FontWeight(500).TextColor(tk.Text).SingleLine().Grow(1)
			if action.Button(c.Key("batch-sel-all"), a.locText("全选当前"), action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}).Clicked() {
				a.setListedChannelSelection(items, false, true)
			}
			if action.Button(c.Key("batch-sel-none"), a.locText("取消全选"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(selectedCount == 0).Clicked() {
				a.setListedChannelSelection(items, false, false)
			}
			if action.Button(c.Key("batch-sel-invert"), a.locText("反选"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(len(items) == 0).Clicked() {
				a.invertListedChannelSelection(items, false)
			}
			if action.Button(c.Key("batch-export"), a.locText("导出 M3U"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(selectedCount == 0).Clicked() {
				a.exportSelectedChannelsM3UAsync(cfg, selectedChs)
			}
			if isConfigWritable(cfg) {
				if action.Button(c.Key("batch-move"), a.locText("移动分组..."), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Disabled(selectedCount == 0).Clicked() {
					a.batchMoveGroup = ""
					a.batchMoveModalOpen = true
				}
				if action.Button(c.Key("batch-delete"), a.locText("删除选中"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Disabled(selectedCount == 0).TextColor(tk.Error).Clicked() {
					ids := make([]string, 0, selectedCount)
					for _, ch := range selectedChs {
						ids = append(ids, ch.EntryID())
					}
					extra.batchDeleteConfirmOpen = true
					extra.batchDeleteFav = false
					extra.batchDeleteCfgID = cfg.ID
					extra.batchDeleteIDs = ids
					extra.batchDeleteCount = selectedCount
				}
			}
			if action.Button(c.Key("batch-exit"), a.locText("完成"), action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).Clicked() {
				a.batchSelectMode = false
				clear(a.batchSelected)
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
		// 移动分组... opens the modal for a listed selection, which a refresh can empty before
		// 移动 is pressed. Nothing listed is selected then, so nothing may move.
		moveSelected := func() {
			if len(selectedChs) == 0 {
				return
			}
			// The listed selection only, the channels 删除选中 acts on.
			ids := make(map[string]bool, len(selectedChs))
			for _, ch := range selectedChs {
				ids[ch.EntryID()] = true
			}
			if err := a.batchMoveChannelsGroup(cfg.ID, ids, a.batchMoveGroup); err != nil {
				a.setNotice(err.Error(), true)
			} else {
				a.batchMoveModalOpen = false
				clear(a.batchSelected)
			}
		}
		ui.Column(c).Width(batchMoveW).Gap(12).Children(func() {
			lobeModalHeader(c, a.locText("批量移动分组"), false, "batch-move-cancel", a.locText("取消"), func() {
				a.batchMoveModalOpen = false
			})
			ui.Field(c.Key("f-batch-move-grp"), a.locText("目标分组名称"), func() {
				in := lobeInput(c.Key("batch-move-input"), &a.batchMoveGroup, a.locText("例如：央视频道"), false, false)
				in.AutoFocus()
				if in.Submitted() {
					moveSelected()
				}
			})
			ui.Row(c).Justify(ui.End).Gap(8).Children(func() {
				if action.Button(c.Key("batch-move-ok"), a.locText("移动"), action.ButtonProps{
					Variant: action.Primary,
				}).Disabled(len(selectedChs) == 0).Clicked() {
					moveSelected()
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
		} else if a.selectedFilter != "" && q == "" {
			msg = a.locText("当前分类暂无频道")
		}
		a.renderEmptyCentered(c, func() {
			ui.Text(c, msg).FontSize(14.5).FontWeight(600).TextColor(tk.TextHeading)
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
		isConfigWritable(cfg) && strings.TrimSpace(a.searchQuery) == "" && a.selectedFilter == "")
}

func (a *app) renderFavoritesPage(c *ui.Context) {
	tk := lobeTokens(c)
	extra := a.pagesExtra()
	extra.probeNetSig = a.pagesProbeNetSignature()

	// A pending 删除选中 waits here for its explicit confirmation, so one stray click never
	// unfavorites a batch.
	if extra.batchDeleteConfirmOpen && extra.batchDeleteFav {
		a.renderDestructiveConfirm(c, "modal-batch-delete-favs", &extra.batchDeleteConfirmOpen,
			a.locText("删除选中频道？"),
			fmt.Sprintf(a.locText("删除后无法恢复，确定删除选中的 %d 个频道吗？"), extra.batchDeleteCount),
			a.locText("确认删除"),
			func() {
				_ = a.batchDeleteFavorites(slices.Clone(extra.batchDeleteIDs))
			})
		if !extra.batchDeleteConfirmOpen {
			extra.batchDeleteIDs = nil
			extra.batchDeleteCfgID = ""
			extra.batchDeleteCount = 0
		}
	}

	if len(a.favorites) == 0 {
		if a.batchSelectMode {
			a.batchSelectMode = false
			clear(a.batchSelected)
		}
		clearChannelGridSelections(&a.favGridState, &a.favListGridState, &a.favSimpleGridState)
		syncBatchSession(c, a.batchSelectMode)
		a.favSelectedID = ""
		a.renderEmptyCentered(c, func() {
			ui.Text(c, a.locText("右键频道可收藏")).FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
		})
		return
	}

	favProj := a.favoritesChannelsProjection()
	items := favProj.items

	// Batch selection action bar when active on Favorites (no 移动分组 since favorites span configs).
	var selectedFavs []model.Channel
	if a.batchSelectMode {
		for _, ch := range items {
			if a.batchSelected[ch.Key()] {
				selectedFavs = append(selectedFavs, ch)
			}
		}
		selectedCount := len(selectedFavs)
		ui.Row(c.Key("fav-batch-bar")).FillWidth().Shrink(0).Wrap().Padding(8, 16).AlignItems(ui.Center).Gap(8).
			Background(tk.BgContainer).Children(func() {
			ui.Text(c, fmt.Sprintf(a.locText("已选 %d / %d 个频道"), selectedCount, len(items))).FontSize(12.5).FontWeight(500).TextColor(tk.Text).Grow(1)
			if action.Button(c.Key("fav-batch-sel-all"), a.locText("全选当前"), action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}).Clicked() {
				a.setListedChannelSelection(items, true, true)
			}
			if action.Button(c.Key("fav-batch-sel-none"), a.locText("取消全选"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(selectedCount == 0).Clicked() {
				a.setListedChannelSelection(items, true, false)
			}
			if action.Button(c.Key("fav-batch-sel-invert"), a.locText("反选"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(len(items) == 0).Clicked() {
				a.invertListedChannelSelection(items, true)
			}
			// APTV Ch. 1.4: export the chosen favorites, not the whole list. Favorites span
			// configs, so there is no single config to resolve routes through.
			if action.Button(c.Key("fav-batch-export"), a.locText("导出 M3U"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(selectedCount == 0).Clicked() {
				a.exportSelectedChannelsM3UAsync(nil, selectedFavs)
			}
			if action.Button(c.Key("fav-batch-delete"), a.locText("删除选中"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(selectedCount == 0).TextColor(tk.Error).Clicked() {
				keys := make([]string, len(selectedFavs))
				for i, ch := range selectedFavs {
					keys[i] = ch.Key()
				}
				extra.batchDeleteConfirmOpen = true
				extra.batchDeleteFav = true
				extra.batchDeleteCfgID = ""
				extra.batchDeleteIDs = keys
				extra.batchDeleteCount = selectedCount
			}
			if action.Button(c.Key("fav-batch-exit"), a.locText("完成"), action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).Clicked() {
				a.batchSelectMode = false
				clear(a.batchSelected)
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
			ui.Text(c, a.locText("暂无匹配的收藏频道")).FontSize(14).TextColor(tk.TextDescription)
		})
		return
	}

	a.renderChannelsWithMarquee(c, "", favProj, "fav", &a.favGridState, &a.favListGridState, &a.favSimpleGridState, &a.favSelectedID, true,
		strings.TrimSpace(a.favSearchQuery) == "")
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
// range, keyboard navigation and scrolling all keep working: a drag only starts on a card's
// play area, the release click is swallowed, and a drag shorter than the threshold stays a
// normal click. Reordering is disabled while the box is available, so the two drags never fight.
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

	ms := ui.Local(c.Root(), "kankan:marquee:"+prefix, func() pagesMarqueeState {
		return pagesMarqueeState{}
	})
	wrap := ui.Column(c.Key(prefix + "-marquee-wrap")).Grow(1).FillWidth()
	if extra.marqueeWrapRects == nil {
		extra.marqueeWrapRects = make(map[string]ui.Rect)
	}
	// Element values expire between passes, so the wrapper's window box is captured at paint
	// time and the input observer reads that instead of an expired Element.
	wrap.Draw(func(_ *ui.Painter, r ui.Rect) {
		extra.marqueeWrapRects[prefix] = r
	})
	wrap.ObserveInput(func(ev ui.InputEvent) {
		a.observeMarqueeInput(extra, ms, prefix, isFavList, ev)
	})
	wrap.Children(func() {
		a.renderChannelsByStyle(c, cfgID, proj, prefix, cardGS, listGS, simpleGS, selectedID, isFavList,
			allowReorder && !a.batchSelectMode)
		if a.batchSelectMode && ms.pressing {
			if box, ok := a.updateMarquee(wrap, extra, ms, prefix, isFavList); ok {
				tk := lobeTokens(c)
				ui.Box(c).Absolute().Left(box.X).Top(box.Y).Size(box.W, box.H).Radius(4).
					Background(tk.Primary.Alpha(0.12)).Border(1, tk.Primary)
			}
		}
	})
}

// registerMarqueeCard records the painted box of a channel card, keyed by the same stable ID
// the batch selection uses.
func (a *app) registerMarqueeCard(prefix, eid string, el ui.Element) {
	if eid == "" {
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

// registerMarqueePlay records the painted box of a card's play area: only a drag that starts
// there begins a selection box, so a press on a title, checkbox or menu button keeps its click.
func (a *app) registerMarqueePlay(prefix, eid string, el ui.Element) {
	if eid == "" {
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
		entry.play = r
		entry.hasPlay = true
		m[eid] = entry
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

// marqueeOriginOnPlay reports whether a press at wrapper-local (x, y) landed on a card's play
// area of the last painted frame.
func marqueeOriginOnPlay(extra *pagesExtraState, prefix string, originX, originY, x, y float32) bool {
	px, py := originX+x, originY+y
	for _, entry := range marqueeRegistryForInput(extra, prefix) {
		if entry.hasPlay && entry.play.W > 0 && entry.play.H > 0 && entry.play.Contains(px, py) {
			return true
		}
	}
	return false
}

// observeMarqueeInput starts and finishes a drag-box. The wrapper sees the press and release
// that happen over it, with coordinates relative to its own box, which its last paint recorded.
func (a *app) observeMarqueeInput(extra *pagesExtraState, ms *pagesMarqueeState, prefix string, isFavList bool, ev ui.InputEvent) {
	switch ev.Kind {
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
		if !marqueeOriginOnPlay(extra, prefix, wb.X, wb.Y, ev.X, ev.Y) {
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
	if a.batchSelected == nil {
		a.batchSelected = make(map[string]bool)
	}
	for eid, entry := range cards {
		if entry.card.W <= 0 || entry.card.H <= 0 {
			continue
		}
		if rectsOverlap(box, entry.card) {
			a.batchSelected[eid] = true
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

func (a *app) openChannelForDLNACast(cfgID string, ch model.Channel, items []model.Channel, idx int) {
	castCh := ch
	if a.settings.defaultPlayer == "IINA" && ch != nil && strings.TrimSpace(ch[model.KeyForceBuiltinPlayer]) != "1" {
		castCh = ch.Clone()
		castCh[model.KeyForceBuiltinPlayer] = "1"
	}
	a.openChannelInPlayerFromConfig(cfgID, castCh, items, idx)
	if a.dlnaCtrl != nil && a.player.dlnaStatus.State != dlna.CastStopping {
		a.player.dlnaStatus = a.dlnaCtrl.Status()
	}
	a.startDLNADiscoveryAsync()
	if a.hasPlayerCompanionWindows() {
		a.openPlayerCastWindow()
	} else {
		a.player.dlnaModalOpen = true
	}
}

func (a *app) buildChannelMenu(m *ui.Menu, cfgID string, ch model.Channel, items []model.Channel, idx int, isFavList bool) {
	cfg := a.findConfigByID(cfgID)
	isFav := a.isChannelFavorited(cfg, ch)
	if m.Item(a.locText("播放")).Chosen() {
		a.openChannelInPlayerFromConfig(cfgID, ch, items, idx)
	}
	if m.Item(a.locText("查看详情")).Chosen() {
		a.openChannelDetailModal(cfgID, ch)
	}
	if m.Item(a.locText("编辑频道")).Chosen() {
		a.openEditChannelModal(cfgID, ch, isFavList)
	}
	// After the three entries keyboard users already know by position: Down ×3 still reaches
	// 编辑频道, as TestGridSingleClickPlayKeyboardMenuAndStableSelection fixes in place.
	if m.Item(a.locText("在分屏中打开")).Chosen() {
		a.openChannelInSplit(ch, cfgID)
	}
	if a.activeTab != "search" {
		batchLbl := a.locText("进入批量模式")
		if a.batchSelectMode {
			batchLbl = a.locText("退出批量模式")
		}
		if m.Item(batchLbl).Chosen() {
			a.batchSelectMode = !a.batchSelectMode
			clear(a.batchSelected)
		}
	}
	m.Separator()
	if runtime.GOOS == "darwin" {
		if m.Item(a.locText("用 IINA 打开")).Chosen() {
			a.launchChannelInExternal(cfgID, ch, player.ExternalIINA)
		}
		if m.Item(a.locText("用 Infuse 打开")).Chosen() {
			a.launchChannelInExternal(cfgID, ch, player.ExternalInfuse)
		}
	}
	if m.Item(a.locText("用 VLC 打开")).Chosen() {
		a.launchChannelInExternal(cfgID, ch, player.ExternalVLC)
	}
	if m.Item(a.locText("投电视")).Chosen() {
		a.openChannelForDLNACast(cfgID, ch, items, idx)
	}
	m.Separator()
	favLabel := a.locText("收藏")
	if isFav {
		favLabel = a.locText("取消收藏")
	}
	if m.Item(favLabel).Chosen() {
		_ = a.toggleFavoriteFromConfig(cfg, ch)
	}
	if isFavList {
		favSearching := strings.TrimSpace(a.favSearchQuery) != ""
		favIdx := slices.IndexFunc(a.favorites, func(f model.Favorite) bool { return f.Key == ch.Key() })
		if m.Item(a.locText("上移")).Disabled(favSearching || favIdx <= 0).Chosen() {
			a.moveFavoriteOrder(ch.Key(), -1)
		}
		if m.Item(a.locText("下移")).Disabled(favSearching || favIdx < 0 || favIdx >= len(a.favorites)-1).Chosen() {
			a.moveFavoriteOrder(ch.Key(), 1)
		}
	} else if a.activeTab != "search" && isConfigWritable(cfg) &&
		strings.TrimSpace(a.searchQuery) == "" && a.selectedFilter == "" {
		if entryID := strings.TrimSpace(ch[model.KeyEntryID]); entryID != "" {
			chIdx := slices.IndexFunc(cfg.Channels, func(x model.Channel) bool { return x.EntryID() == entryID })
			if m.Item(a.locText("上移")).Disabled(channelMoveTarget(cfg, chIdx, -1) < 0).Chosen() {
				if err := a.moveChannelOrderInConfig(cfg.ID, entryID, -1); err != nil {
					a.setNotice(a.locText("调整频道顺序失败：")+err.Error(), true)
				}
			}
			if m.Item(a.locText("下移")).Disabled(channelMoveTarget(cfg, chIdx, 1) < 0).Chosen() {
				if err := a.moveChannelOrderInConfig(cfg.ID, entryID, 1); err != nil {
					a.setNotice(a.locText("调整频道顺序失败：")+err.Error(), true)
				}
			}
		}
	}
	if m.Item(a.locText("刷新预览")).Chosen() {
		a.requestChannelPreviewAndLatency(cfg, ch, true)
		a.setInfoNotice(a.locText("正在刷新「") + ch.Name() + a.locText("」预览图与延迟..."))
	}
	if m.Item(a.locText("拷贝链接")).Chosen() {
		mygo.Clipboard.WriteText(ch.URL())
		a.setNotice(a.locText("已拷贝频道链接"), false)
	}
	if !isFavList {
		if isConfigWritable(cfg) {
			m.Separator()
			if m.Item(a.locText("删除频道")).Chosen() {
				a.channelMenuOpenKey = ""
				if err := a.deleteChannelFromConfig(cfgID, ch.EntryID()); err != nil {
					a.setNotice(a.locText("删除频道失败：")+err.Error(), true)
				}
			}
		}
	}
}

func (a *app) renderChannelActionMenuButton(c *ui.Context, key, cfgID string, ch model.Channel, items []model.Channel, idx int, isFavList bool) {
	menuOpen := a.channelMenuOpenKey == key
	btn := action.ActionIcon(c.Key(key), lucide.Ellipsis(), action.ActionIconProps{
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
		a.buildChannelMenu(m, cfgID, ch, items, idx, isFavList)
	}, ui.PopoverMenuButtonOptions{
		At:   ui.AnchorBottomEnd,
		Self: ui.AnchorTopEnd,
		Open: &menuOpen,
	})
	if menuOpen {
		a.channelMenuOpenKey = key
	} else if a.channelMenuOpenKey == key {
		a.channelMenuOpenKey = ""
	}
}

// renderChannelCardGridView renders the APTV 宫格 layout (16:9 thumbnail + corner channel number/group/latency + clean title).
func (a *app) renderChannelCardGridView(c *ui.Context, cfgID string, proj *pagesChannelProjection, prefix string, gs *ui.GridState, selectedID *string, isFavList, allowReorder bool) {
	tk := lobeTokens(c)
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
	dragGuard := dragOrderGuardState(c, "drag-guard:"+prefix+":card")
	dragGuard.setRendered(itemIDs)

	gs.Key = func(i int) any { return prefix + ":" + itemSelectionID(items[i], isFavList) }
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

	gv := ui.GridView(c.Key(prefix+"-gridview"), gs, len(items), 208, 162, func(i int) {
		ch := items[i]
		eid := itemSelectionID(ch, isFavList)
		isFav := a.isChannelFavorited(cfg, ch)
		subCount := ch.SubChannelCount()
		probeKey := a.channelProbeCacheKeyCached(cfg, ch, eid)

		card := layout.Block(c, layout.BlockProps{
			Variant: layout.BlockOutlined,
		}).Fill().Radius(tk.BorderRadius).Padding(6).Gap(6)
		if batchMode && a.batchSelected[eid] {
			card.Border(1.5, tk.Primary)
		}
		a.registerMarqueeCard(prefix, eid, card)
		card.ContextMenu(func(m *ui.Menu) {
			a.buildChannelMenu(m, cfgID, ch, items, i, isFavList)
		})
		card.Children(func() {
			playBtn := ui.ButtonBase(c.Key(prefix + "-play-" + eid)).
				FillWidth().Grow(1).Padding(0).Radius(tk.BorderRadiusSM).Clip().
				Cursor(ui.CursorPointer).Label(a.locText("播放") + " " + ch.Name())
			a.registerMarqueePlay(prefix, eid, playBtn)
			if playBtn.Hovered() {
				playBtn.Border(1, tk.Border)
			}
			playBtn.Children(func() {
				ui.Box(c).Fill().Children(func() {
					a.renderChannelThumbnailKeyed(c, cfg, ch, probeKey)
					// Top-right: resolution + latency badges.
					a.renderCardTopRightBadgesKeyed(c, cfg, ch, probeKey)
					// Bottom-left: 3-digit channel number + optional IPv6 micro-badge.
					ui.Row(c).Absolute().Bottom(6).Left(6).AlignItems(ui.Center).Gap(4).Children(func() {
						ui.Box(c).Padding(1, 5).Radius(tk.BorderRadiusXS).
							Background(ui.Hex("#000000").Alpha(0.58)).Children(func() {
							ui.Text(c, fmt.Sprintf("%03d", i+1)).FontSize(10).Font("monospace").FontWeight(600).TextColor(ui.Hex("#FFFFFF")).SingleLine()
						})
						if a.channelShowsIPv6Badge(ch) {
							ui.Box(c).Padding(1, 5).Radius(tk.BorderRadiusXS).
								Background(ui.RGBA(0, 0, 0, 0.62)).Children(func() {
								ui.Text(c, "IPv6").FontSize(9.5).FontWeight(600).TextColor(ui.Hex("#FFFFFF")).SingleLine()
							})
						}
					})
					// Bottom-right: group pill and route badge, narrow enough to never meet the
					// number and IPv6 badge on the bottom-left of a 208px card.
					if showGroup || subCount > 0 {
						groupMaxW := float32(84)
						if subCount > 0 {
							groupMaxW = 68
						}
						ui.Row(c).Absolute().Bottom(6).Right(6).AlignItems(ui.Center).Gap(4).Children(func() {
							if showGroup {
								ui.Box(c).MaxWidth(groupMaxW).Clip().Padding(1, 6).Radius(tk.BorderRadiusXS).
									Background(tk.BgElevated.Alpha(0.88)).Children(func() {
									ui.Text(c, ch.Group()).FontSize(10).FontWeight(500).TextColor(tk.Text).SingleLine()
								})
							}
							if subCount > 0 {
								lobeTag(c, fmt.Sprintf(a.locText("%d 线路"), subCount+1), display.TagInfo, display.TagSolid).Shrink(0)
							}
						})
					}
				})
			})
			if playBtn.Clicked() || playBtn.Shortcut(0, ui.KeyEnter) || playBtn.Shortcut(0, ui.KeySpace) {
				if batchMode {
					mods := playBtn.ClickModifiers()
					if mods == 0 {
						mods = c.Modifiers()
					}
					a.handleChannelBatchClick(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, mods)
				} else {
					*selectedID = eid
					a.openChannelInPlayerFromConfig(cfgID, ch, items, i)
				}
			}

			ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(0, 2).Gap(5).Shrink(0).Children(func() {
				if batchMode {
					checked := a.batchSelected[eid]
					cb := choice.Checkbox(c.Key(prefix+"-bsel-"+eid), &checked, "", choice.CheckboxProps{Size: 15}).
						Label(a.locText("勾选") + " " + ch.Name())
					if cb.Changed() {
						mods := cb.ClickModifiers()
						if mods == 0 {
							mods = c.Modifiers()
						}
						a.handleChannelBatchCheckbox(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, checked, mods)
					}
				}
				ui.Text(c, ch.Name()).FontSize(13).FontWeight(500).TextColor(tk.Text).SingleLine().Grow(1)
				if isFav {
					ui.Icon(c, iconHeart).FontSize(12).TextColor(tk.Error)
				}
				a.renderChannelActionMenuButton(c, prefix+"-menu-"+eid, cfgID, ch, items, i, isFavList)
			})
		})
	}).Grow(1).FillWidth().Padding(14, 18, 20, 18)
	gv.ObserveInput(dragGuard.observe)

	if batchMode && sel != nil && gv.Shortcut(ui.Cmd, ui.KeyA) {
		channelGridSelectAll(sel, gs, len(items))
	}
	if gv.Changed() {
		if selIdx >= 0 && selIdx < len(items) {
			*selectedID = itemSelectionID(items[selIdx], isFavList)
		} else {
			*selectedID = ""
		}
		a.syncChannelBatchGridChange(c, sel, gs, pivot, items, isFavList, selIdx, batchMode)
	}
	if gv.Submitted() && selIdx >= 0 && selIdx < len(items) {
		if batchMode {
			eid := itemSelectionID(items[selIdx], isFavList)
			a.toggleChannelGridSelection(sel, gs, selIdx, eid)
			if pivot != nil {
				pivot.anchorID = eid
			}
		} else {
			a.openChannelInPlayerFromConfig(cfgID, items[selIdx], items, selIdx)
		}
	}
	if a.batchSelectMode {
		a.applyChannelGridSelection(sel, gs, items, isFavList)
	}
}

// renderChannelTwoColListView renders real APTV's 单列表 (2-column wide horizontal cards, thumbnail left,
// clean title + badges right, zero raw URL clutter, click card to play).
func (a *app) renderChannelTwoColListView(c *ui.Context, cfgID string, proj *pagesChannelProjection, prefix string, gs *ui.GridState, selectedID *string, isFavList, allowReorder bool) {
	tk := lobeTokens(c)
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
	dragGuard := dragOrderGuardState(c, "drag-guard:"+prefix+":list")
	dragGuard.setRendered(itemIDs)

	gs.Key = func(i int) any { return prefix + ":l:" + itemSelectionID(items[i], isFavList) }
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

	gv := ui.GridView(c.Key(prefix+"-listview"), gs, len(items), 340, 74, func(i int) {
		ch := items[i]
		eid := itemSelectionID(ch, isFavList)
		isFav := a.isChannelFavorited(cfg, ch)
		probeKey := a.channelProbeCacheKeyCached(cfg, ch, eid)

		card := ui.Row(c).Fill().Padding(8, 10).AlignItems(ui.Center).Gap(10).
			Radius(tk.BorderRadius).Background(tk.BgContainer).Border(1, tk.BorderSecondary)
		a.registerMarqueeCard(prefix, eid, card)
		switch {
		case batchMode && a.batchSelected[eid]:
			card.Background(tk.InfoFillTertiary).Border(1.5, tk.Primary)
		case card.Pressed():
			card.Background(tk.FillSecondary)
		case card.Hovered():
			card.Background(tk.FillTertiary)
		}
		card.ContextMenu(func(m *ui.Menu) {
			a.buildChannelMenu(m, cfgID, ch, items, i, isFavList)
		})
		card.Children(func() {
			if batchMode {
				checked := a.batchSelected[eid]
				cb := choice.Checkbox(c.Key(prefix+"-lbsel-"+eid), &checked, "", choice.CheckboxProps{Size: 15}).
					Label(a.locText("勾选") + " " + ch.Name())
				if cb.Changed() {
					mods := cb.ClickModifiers()
					if mods == 0 {
						mods = c.Modifiers()
					}
					a.handleChannelBatchCheckbox(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, checked, mods)
				}
			}
			playArea := ui.ButtonBase(c.Key(prefix + "-list-play-" + eid)).Row().Grow(1).MinWidth(0).
				AlignItems(ui.Center).Justify(ui.Start).Gap(10).Padding(0).Cursor(ui.CursorPointer).Label(a.locText("播放") + " " + ch.Name())
			a.registerMarqueePlay(prefix, eid, playArea)
			playArea.Children(func() {
				ui.Box(c).Size(94, 54).Radius(tk.BorderRadiusSM).Clip().Shrink(0).
					Background(tk.FillTertiary).Border(1, tk.BorderSecondary).Children(func() {
					a.renderChannelThumbnailKeyed(c, cfg, ch, probeKey)
				})
				ui.Column(c).Grow(1).MinWidth(0).Gap(5).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Text(c, ch.Name()).FontSize(13.5).FontWeight(600).TextColor(tk.Text).SingleLine().Grow(1)
						if isFav {
							ui.Icon(c, iconHeart).FontSize(12).TextColor(tk.Error)
						}
					})
					ui.Row(c).AlignItems(ui.Center).Gap(5).Clip().Children(func() {
						ui.Text(c, fmt.Sprintf("%03d", i+1)).FontSize(10.5).Font("monospace").TextColor(tk.TextDescription).SingleLine()
						if showGroup {
							lobeTag(c, ch.Group(), "", display.TagFilled).Shrink(1).MinWidth(0)
						}
						if a.channelShowsIPv6Badge(ch) {
							lobeTag(c, "IPv6", display.TagBlue, display.TagFilled).Shrink(0)
						}
						a.renderResolutionBadgeKeyed(c, cfg, ch, probeKey, false)
						a.renderLatencyBadgeKeyed(c, cfg, ch, probeKey, false)
						if ch.SubChannelCount() > 0 {
							lobeTag(c, fmt.Sprintf(a.locText("%d 线路"), ch.SubChannelCount()+1), display.TagInfo, display.TagFilled).Shrink(0)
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
					a.handleChannelBatchClick(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, mods)
				} else {
					*selectedID = eid
					a.openChannelInPlayerFromConfig(cfgID, ch, items, i)
				}
			}
			a.renderChannelActionMenuButton(c, prefix+"-list-menu-"+eid, cfgID, ch, items, i, isFavList)
		})
	}).Grow(1).FillWidth().Padding(14, 18, 20, 18)
	gv.ObserveInput(dragGuard.observe)

	if batchMode && sel != nil && gv.Shortcut(ui.Cmd, ui.KeyA) {
		channelGridSelectAll(sel, gs, len(items))
	}
	if gv.Changed() {
		if selIdx >= 0 && selIdx < len(items) {
			*selectedID = itemSelectionID(items[selIdx], isFavList)
		} else {
			*selectedID = ""
		}
		a.syncChannelBatchGridChange(c, sel, gs, pivot, items, isFavList, selIdx, batchMode)
	}
	if gv.Submitted() && selIdx >= 0 && selIdx < len(items) {
		if batchMode {
			eid := itemSelectionID(items[selIdx], isFavList)
			a.toggleChannelGridSelection(sel, gs, selIdx, eid)
			if pivot != nil {
				pivot.anchorID = eid
			}
		} else {
			a.openChannelInPlayerFromConfig(cfgID, items[selIdx], items, selIdx)
		}
	}
	if a.batchSelectMode {
		a.applyChannelGridSelection(sel, gs, items, isFavList)
	}
}

func (a *app) renderChannelSimpleGridView(c *ui.Context, cfgID string, proj *pagesChannelProjection, prefix string, gs *ui.GridState, selectedID *string, isFavList, allowReorder bool) {
	tk := lobeTokens(c)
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
	dragGuard := dragOrderGuardState(c, "drag-guard:"+prefix+":simple")
	dragGuard.setRendered(itemIDs)

	gs.Key = func(i int) any { return prefix + ":s:" + itemSelectionID(items[i], isFavList) }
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

	gv := ui.GridView(c.Key(prefix+"-simpleview"), gs, len(items), 236, 46, func(i int) {
		ch := items[i]
		eid := itemSelectionID(ch, isFavList)
		isFav := a.isChannelFavorited(cfg, ch)
		probeKey := a.channelProbeCacheKeyCached(cfg, ch, eid)
		row := ui.Row(c).Fill().Padding(0, 8, 0, 10).AlignItems(ui.Center).Gap(6).
			Radius(tk.BorderRadius).Background(tk.BgContainer).Border(1, tk.BorderSecondary)
		a.registerMarqueeCard(prefix, eid, row)
		switch {
		case batchMode && a.batchSelected[eid]:
			row.Background(tk.InfoFillTertiary).Border(1.5, tk.Primary)
		case row.Pressed():
			row.Background(tk.FillSecondary)
		case row.Hovered():
			row.Background(tk.FillTertiary)
		}
		row.ContextMenu(func(m *ui.Menu) {
			a.buildChannelMenu(m, cfgID, ch, items, i, isFavList)
		})
		row.Children(func() {
			if batchMode {
				checked := a.batchSelected[eid]
				cb := choice.Checkbox(c.Key(prefix+"-sbsel-"+eid), &checked, "", choice.CheckboxProps{Size: 15}).
					Label(a.locText("勾选") + " " + ch.Name())
				if cb.Changed() {
					mods := cb.ClickModifiers()
					if mods == 0 {
						mods = c.Modifiers()
					}
					a.handleChannelBatchCheckbox(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, checked, mods)
				}
			}
			playBtn := ui.ButtonBase(c.Key(prefix+"-s-play-"+eid)).Row().
				Grow(1).MinWidth(0).AlignItems(ui.Center).Justify(ui.Start).Gap(6).
				Padding(4, 2).Cursor(ui.CursorPointer).Label(a.locText("播放") + " " + ch.Name())
			a.registerMarqueePlay(prefix, eid, playBtn)
			playBtn.Children(func() {
				ui.Text(c, ch.Name()).FontSize(13).FontWeight(500).TextColor(tk.Text).SingleLine().Grow(1)
				if showGroup {
					ui.Text(c, ch.Group()).FontSize(11).TextColor(tk.TextDescription).SingleLine()
				}
				if a.channelShowsIPv6Badge(ch) {
					lobeTag(c, "IPv6", display.TagBlue, display.TagFilled).Shrink(0)
				}
				a.renderResolutionBadgeKeyed(c, cfg, ch, probeKey, false)
				a.renderLatencyBadgeKeyed(c, cfg, ch, probeKey, false)
				if isFav {
					ui.Icon(c, iconHeart).FontSize(12).TextColor(tk.Error)
				}
			})
			if playBtn.Clicked() || playBtn.Shortcut(0, ui.KeyEnter) || playBtn.Shortcut(0, ui.KeySpace) {
				if batchMode {
					mods := playBtn.ClickModifiers()
					if mods == 0 {
						mods = c.Modifiers()
					}
					a.handleChannelBatchClick(c, sel, gs, pivot, items, isFavList, selectedID, i, eid, mods)
				} else {
					*selectedID = eid
					a.openChannelInPlayerFromConfig(cfgID, ch, items, i)
				}
			}
			a.renderChannelActionMenuButton(c, prefix+"-s-menu-"+eid, cfgID, ch, items, i, isFavList)
		})
	}).Grow(1).FillWidth().Padding(14, 18, 20, 18)
	gv.ObserveInput(dragGuard.observe)

	if batchMode && sel != nil && gv.Shortcut(ui.Cmd, ui.KeyA) {
		channelGridSelectAll(sel, gs, len(items))
	}
	if gv.Changed() {
		if selIdx >= 0 && selIdx < len(items) {
			*selectedID = itemSelectionID(items[selIdx], isFavList)
		} else {
			*selectedID = ""
		}
		a.syncChannelBatchGridChange(c, sel, gs, pivot, items, isFavList, selIdx, batchMode)
	}
	if gv.Submitted() && selIdx >= 0 && selIdx < len(items) {
		if batchMode {
			eid := itemSelectionID(items[selIdx], isFavList)
			a.toggleChannelGridSelection(sel, gs, selIdx, eid)
			if pivot != nil {
				pivot.anchorID = eid
			}
		} else {
			a.openChannelInPlayerFromConfig(cfgID, items[selIdx], items, selIdx)
		}
	}
	if a.batchSelectMode {
		a.applyChannelGridSelection(sel, gs, items, isFavList)
	}
}

func configDotColor(t model.ConfigType, tk *theme.Tokens) ui.Color {
	switch t {
	case model.ConfigTypeRemote:
		return tk.Info
	case model.ConfigTypeLocal:
		return tk.Success
	case model.ConfigTypeMerge:
		return tk.Warning
	case model.ConfigTypeXtream, model.ConfigTypeStalker:
		return tk.Purple
	default:
		return tk.TextTertiary
	}
}

func (a *app) renderConfigsPage(c *ui.Context) {
	tk := lobeTokens(c)

	var visible []*model.Config
	archivedCount := 0
	for _, cfg := range a.configs {
		if cfg.Archive {
			archivedCount++
		}
		if !a.configShownOnConfigsPage(cfg) {
			continue
		}
		visible = append(visible, cfg)
	}

	// Keyboard batch/edit keys: Esc leaves edit mode cleanly, and Cmd+A chooses every config the
	// page lists (archived ones only while 显示已归档 shows them). Cmd+A stays with a text field
	// that has the focus so it still selects the text being typed.
	c.OnShortcut(0, ui.KeyEscape, func() {
		if !a.configsEditMode || a.pageModalOpen() {
			return
		}
		a.configsEditMode = false
		clear(a.configsEditSelected)
		a.configsBatchDeleteIDs = nil
	})
	if a.configsEditMode && !c.FocusTakesText() {
		c.OnShortcut(ui.Cmd, ui.KeyA, func() {
			if a.configsEditSelected == nil {
				a.configsEditSelected = make(map[string]bool)
			}
			for _, cfg := range visible {
				a.configsEditSelected[cfg.ID] = true
			}
		})
	}

	// Safe confirmation dialog for batch delete in Edit mode: operates ONLY on the captured visible
	// IDs, and the dialog is only built while it is open, so a closed one never claims a key.
	if a.configsBatchDeleteOpen {
		a.renderDestructiveConfirm(c, "modal-batch-delete-cfgs", &a.configsBatchDeleteOpen,
			a.locText("删除选中配置？"),
			fmt.Sprintf(a.locText("删除后无法恢复，确定删除选中的 %d 项配置吗？"), len(a.configsBatchDeleteIDs)),
			a.locText("确认删除"),
			func() {
				idsToDelete := slices.Clone(a.configsBatchDeleteIDs)
				for _, id := range idsToDelete {
					if err := a.deleteConfig(id); err != nil {
						continue
					}
					delete(a.configsEditSelected, id)
				}
				if len(a.configs) == 0 {
					a.configsEditMode = false
				}
			})
		if !a.configsBatchDeleteOpen {
			a.configsBatchDeleteIDs = nil
		}
	}

	if len(a.configs) == 0 {
		a.renderEmptyCentered(c, func() {
			ui.Text(c, a.locText("请点击右上角添加按钮添加配置")).FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
			if action.Button(c.Key("cfg-sync-tutorial"), a.locText("查看配置同步教程"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).TextColor(tk.Info).Clicked() {
				a.guideModalTitle = a.locText("配置导入与同步教程")
				a.guideModalOpen = true
			}
		})
		return
	}

	ui.Column(c.Key("configs-body-col")).Grow(1).FillWidth().MinHeight(0).Children(func() {
		if archivedCount > 0 {
			ui.Row(c).FillWidth().Padding(12, 20, 0, 20).Justify(ui.End).Children(func() {
				lbl := fmt.Sprintf(a.locText("显示已归档 (%d)"), archivedCount)
				if a.showArchivedConfigs {
					lbl = a.locText("隐藏已归档")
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
			ui.Column(c).FillWidth().Padding(80, 20).Center().Children(func() {
				ui.Text(c, a.locText("未找到匹配的配置")).FontSize(14).TextColor(tk.TextDescription)
			})
			return
		}

		// A List keeps the page's place and lets a config row be dragged to another place;
		// rows keep their state with the config id, so a drag or a refresh leaves them where
		// the page shows them.
		visibleIDs := make([]string, len(visible))
		for i, cfg := range visible {
			visibleIDs[i] = cfg.ID
		}
		dragGuard := dragOrderGuardState(c, "drag-guard:configs")
		dragGuard.setRendered(visibleIDs)
		extra := a.pagesExtra()
		ls := ui.Local(c.Root(), "configs-list-state", func() ui.ListState { return ui.ListState{} })
		ls.Key = func(i int) any { return visible[i].ID }
		ls.Label = func(i int) string { return visible[i].DisplayTitle() }
		selIdx := -1
		if extra.configsSelectedID != "" {
			selIdx = slices.IndexFunc(visible, func(cfg *model.Config) bool { return cfg.ID == extra.configsSelectedID })
		}
		if selIdx < 0 && extra.configsSelectedID != "" {
			extra.configsSelectedID = ""
		}
		ls.Selected = &selIdx
		ls.Reorder = func(from []int, to int) {
			if !dragGuard.acceptDrop(visibleIDs) {
				return
			}
			a.reorderListedConfigs(visible, from, to)
		}
		lv := ui.List(c.Key("configs-list"), ls, len(visible), func(i int) {
			cfg := visible[i]
			active := cfg.ID == a.activeConfigID && !cfg.Archive
			canRefresh := isConfigRefreshable(cfg)
			canWrite := isConfigWritable(cfg)
			hasEPG := strings.TrimSpace(cfg.EPGURL) != "" || len(cfg.URLTvgs) > 0 || cfg.Type == model.ConfigTypeXtream

			card := layout.Block(c.Key("cfg-manage-"+cfg.ID), layout.BlockProps{
				Variant: layout.BlockOutlined,
			}).FillWidth().Radius(tk.BorderRadiusLG).Padding(14, 16)
			if active && !a.configsEditMode {
				card.Border(1, tk.Primary)
			}
			// The list owns primary clicks on its rows: a single click chooses the row, and Enter
			// or a double click on the chosen row applies it (lv.Submitted below). The card must
			// not take DoubleClicked itself, or it would swallow the choosing click.
			if !a.configsEditMode && !cfg.Archive && !active {
				card.Cursor(ui.CursorPointer).Tooltip(a.locText("双击应用此配置"))
			}
			buildCfgMenu := func(m *ui.Menu) {
				if !active && !cfg.Archive && m.Item(a.locText("应用配置")).Chosen() {
					_ = a.selectConfig(cfg.ID)
				}
				if m.Item(a.locText("编辑配置")).Chosen() {
					a.openEditConfigModal(cfg)
				}
				if canRefresh && m.Item(a.locText("刷新配置")).Chosen() {
					a.invalidateConfigThumbnails(cfg)
					a.refreshConfigAsync(cfg)
				}
				if m.Item(a.locText("分类管理...")).Chosen() {
					a.openCategoryManageModal(cfg)
				}
				if canWrite {
					m.Separator()
					if m.Item(a.locText("添加单个频道")).Chosen() {
						a.openAddChannelModalTab(cfg.ID, 0)
					}
					if m.Item(a.locText("添加多个频道")).Chosen() {
						a.openAddChannelModalTab(cfg.ID, 1)
					}
					if m.Item(a.locText("添加融合频道")).Chosen() {
						a.openAddChannelModalTab(cfg.ID, 2)
					}
				}
				m.Separator()
				if cfg.RemoteURL != "" && m.Item(a.locText("拷贝链接")).Chosen() {
					mygo.Clipboard.WriteText(cfg.RemoteURL)
					a.setNotice(a.locText("已拷贝配置链接"), false)
				}
				if m.Item(a.locText("导出 M3U")).Chosen() {
					a.exportConfigM3UAsync(cfg)
				}
				m.Separator()
				if m.Item(a.locText("上移")).Disabled(a.configMoveTarget(cfg.ID, -1) < 0).Chosen() {
					a.moveConfigOrder(cfg.ID, -1)
				}
				if m.Item(a.locText("下移")).Disabled(a.configMoveTarget(cfg.ID, 1) < 0).Chosen() {
					a.moveConfigOrder(cfg.ID, 1)
				}
				archLbl := a.locText("归档")
				if cfg.Archive {
					archLbl = a.locText("移出归档")
				}
				if m.Item(archLbl).Chosen() {
					_ = a.toggleArchiveConfig(cfg)
				}
				m.Separator()
				if m.Item(a.locText("删除")).Chosen() {
					a.requestDeleteConfig(cfg)
				}
			}
			card.ContextMenu(buildCfgMenu)

			card.Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
					if a.configsEditMode {
						if a.configsEditSelected == nil {
							a.configsEditSelected = make(map[string]bool)
						}
						sel := a.configsEditSelected[cfg.ID]
						cb := choice.Checkbox(c.Key("cfg-esel-"+cfg.ID), &sel, "", choice.CheckboxProps{Size: 16})
						if cb.Changed() {
							a.configsEditSelected[cfg.ID] = sel
						}
					}

					ui.Column(c).Grow(1).MinWidth(0).Gap(5).Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(7).Children(func() {
							ui.Box(c).Size(8, 8).Radius(999).Background(configDotColor(cfg.Type, tk)).Shrink(0)
							ui.Text(c, cfg.DisplayTitle()).FontSize(14.5).FontWeight(600).TextColor(tk.TextHeading).SingleLine().Shrink(1).MinWidth(0)
							if a.configsEditMode {
								ui.Text(c, fmt.Sprintf("#%d", i+1)).FontSize(11).Font("monospace").TextColor(tk.TextQuaternary).SingleLine().Shrink(0)
							}
							lobeTag(c, cfg.Type.DisplayName(), "", display.TagFilled).Shrink(0)
							if hasEPG {
								lobeTag(c, "EPG", display.TagInfo, display.TagFilled).Shrink(0)
							}
							if cfg.Invalid {
								lobeTag(c, a.locText("已失效"), display.TagError, display.TagSolid).Shrink(0)
							}
							if cfg.Archive {
								lobeTag(c, a.locText("已归档"), display.TagGray, display.TagOutlined).Shrink(0)
							}
						})

						meta := fmt.Sprintf(a.locText("%d 个频道  ·  %d 个分组"), cfg.ChannelCount, len(cfg.CategoryList))
						if len(cfg.BanCategoryList) > 0 {
							meta += fmt.Sprintf(a.locText("（隐藏 %d）"), len(cfg.BanCategoryList))
						}
						if cfg.ExpDate != "" {
							meta += a.locText("  ·  到期 ") + cfg.ExpDate
						}
						if !cfg.UpdatedAt.IsZero() {
							meta += "  ·  " + cfg.UpdatedAt.Format("01-02 15:04")
						}
						ui.Text(c, meta).FontSize(12).TextColor(tk.TextSecondary).SingleLine()

						if cfg.RemoteURL != "" {
							ui.Text(c, cfg.RemoteURL).FontSize(11).TextColor(tk.TextDescription).SingleLine()
						}
					})

					// Right-side clean APTV controls (circular active check / compact actions).
					ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
						if a.configsEditMode {
							if lobeActionIcon(c.Key("up-"+cfg.ID), lucide.ChevronUp(), a.locText("上移"), false, a.configMoveTarget(cfg.ID, -1) < 0) {
								a.moveConfigOrder(cfg.ID, -1)
							}
							if lobeActionIcon(c.Key("down-"+cfg.ID), lucide.ChevronDown(), a.locText("下移"), false, a.configMoveTarget(cfg.ID, 1) < 0) {
								a.moveConfigOrder(cfg.ID, 1)
							}
							if action.Button(c.Key("edit-"+cfg.ID), a.locText("编辑"), action.ButtonProps{
								Variant: action.Filled,
								Size:    theme.Small,
							}).Clicked() {
								a.openEditConfigModal(cfg)
							}
						} else {
							if !cfg.Archive {
								if active {
									ui.Box(c).Size(24, 24).Radius(999).Center().Background(tk.Primary).Children(func() {
										ui.Icon(c, lucide.Check()).FontSize(13).TextColor(tk.PrimaryForeground)
									})
								} else {
									applyBtn := ui.ButtonBase(c.Key("use-"+cfg.ID)).Size(24, 24).Radius(999).Center().
										Border(1.5, tk.Border).Cursor(ui.CursorPointer).Label(a.locText("应用") + " " + cfg.DisplayTitle()).Tooltip(a.locText("应用配置"))
									if applyBtn.Hovered() {
										applyBtn.Border(1.5, tk.Primary)
									}
									if applyBtn.Clicked() {
										_ = a.selectConfig(cfg.ID)
									}
								}
							}
							moreBtn := action.ActionIcon(c.Key("cfg-more-"+cfg.ID), lucide.Ellipsis(), action.ActionIconProps{
								Variant:   action.ActionIconBorderless,
								BlockSize: 28,
								GlyphSize: 15,
								Title:     a.locText("配置操作：") + cfg.DisplayTitle(),
							})
							moreBtn.Menu(buildCfgMenu)
						}
					})
				})
			})
		}).Grow(1).FillWidth().Padding(listPadTop(archivedCount), 20, 24, 20).Gap(10)
		lv.ObserveInput(dragGuard.observe)
		if lv.Changed() {
			if selIdx >= 0 && selIdx < len(visible) {
				extra.configsSelectedID = visible[selIdx].ID
			} else {
				extra.configsSelectedID = ""
			}
		}
		if lv.Submitted() && selIdx >= 0 && selIdx < len(visible) {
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

// listPadTop leaves a small gap under the archived toggle row, instead of stacking its padding
// on the list's own and opening a 40px hole above the first card.
func listPadTop(archivedCount int) float32 {
	if archivedCount > 0 {
		return 10
	}
	return 16
}

// renderSearchScopeToggle renders the 当前配置 / 所有配置 segment of 聚合搜索 (APTV Ch. 1.8).
// The chosen scope is kept on pagesExtraState, so it survives tab switches; the cached
// projection drops its results when the scope changes.
func (a *app) renderSearchScopeToggle(c *ui.Context, extra *pagesExtraState) {
	tk := lobeTokens(c)
	current := extra.searchScope == pagesSearchScopeCurrent
	ui.Row(c.Key("search-scope-bar")).FillWidth().Shrink(0).Padding(9, 20).
		AlignItems(ui.Center).Gap(8).Background(tk.BgContainer).Children(func() {
		ui.Text(c, a.locText("搜索范围")).FontSize(12).FontWeight(500).
			TextColor(tk.TextSecondary).SingleLine().Shrink(0)
		pill := func(key, label string, active bool, on func()) {
			btn := ui.ButtonBase(c.Key(key)).Padding(5, 10).Radius(999).Shrink(0).
				Cursor(ui.CursorPointer).Label(a.locText("搜索范围：") + label)
			switch {
			case active:
				btn.Background(tk.Primary).Border(1, tk.Primary)
			case btn.Hovered():
				btn.Background(tk.FillTertiary).Border(1, tk.BorderSecondary)
			default:
				btn.Background(tk.FillQuaternary).Border(1, tk.BorderSecondary)
			}
			btn.Children(func() {
				color := tk.Text
				if active {
					color = tk.PrimaryForeground
				}
				ui.Text(c, label).FontSize(12).FontWeight(500).TextColor(color).SingleLine()
			})
			if btn.Clicked() {
				on()
			}
		}
		pill("search-scope-current", a.locText("当前配置"), current, func() {
			extra.searchScope = pagesSearchScopeCurrent
		})
		pill("search-scope-all", a.locText("所有配置"), !current, func() {
			extra.searchScope = pagesSearchScopeAll
		})
	})
	layout.Divider(c, layout.DividerProps{})
}

// renderSearchPage renders real APTV's 聚合搜索: clean empty prompt + per-config headings
// with horizontally scrolling strips of playable channel cards (25-search-results.png).
func (a *app) renderSearchPage(c *ui.Context) {
	tk := lobeTokens(c)
	extra := a.pagesExtra()
	extra.probeNetSig = a.pagesProbeNetSignature()
	q := strings.TrimSpace(strings.ToLower(a.globalSearchQuery))

	// A new query is a new result set: strip limits of the old one must not hide its hits.
	if extra.globalSearchQuerySeen != a.globalSearchQuery {
		extra.globalSearchQuerySeen = a.globalSearchQuery
		a.searchStripLimit = nil
	}

	a.renderSearchScopeToggle(c, extra)

	if q == "" {
		a.renderEmptyCentered(c, func() {
			ui.Icon(c, lucide.Search()).FontSize(34).TextColor(tk.TextQuaternary)
			ui.Text(c, a.locText("请输入您想要搜索的频道名称")).FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
			ui.Text(c, a.locText("不区分大小写")).FontSize(12.5).TextColor(tk.TextDescription)
		})
		return
	}

	proj := a.globalSearchProjection(q)
	if proj.totalHits == 0 {
		a.renderEmptyCentered(c, func() {
			ui.Text(c, fmt.Sprintf(a.locText("未找到「%s」"), strings.TrimSpace(a.globalSearchQuery))).FontSize(14.5).FontWeight(600).TextColor(tk.TextHeading)
		})
		return
	}

	layout.ScrollArea(c.Key("search-results-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Padding(16, 20, 24, 20).Gap(18).Children(func() {
			ui.Text(c, fmt.Sprintf(a.locText("找到 %d 个频道 · %d 个配置"), proj.totalHits, len(proj.groups))).
				FontSize(12).TextColor(tk.TextDescription).SingleLine()
			for _, g := range proj.groups {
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
						ui.Box(c).Size(8, 8).Radius(999).Background(configDotColor(cfg.Type, tk)).Shrink(0)
						ui.Text(c, cfg.DisplayTitle()).FontSize(14).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
						ui.Text(c, fmt.Sprintf(a.locText("共 %d 个频道"), len(hits))).FontSize(12).TextColor(tk.TextDescription).SingleLine()
						ui.Spacer(c)
						if remaining > 0 {
							if action.Button(c.Key("sg-expand-"+cfg.ID), fmt.Sprintf(a.locText("展开更多 (+%d)"), remaining), action.ButtonProps{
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

					ui.ScrollHorizontal(c.Key("sg-strip-" + cfg.ID)).FillWidth().Children(func() {
						ui.Row(c).Gap(10).Padding(2, 0, 6, 0).Children(func() {
							for i := 0; i < limit; i++ {
								ch := hits[i]
								eid := g.ids[i]
								isFav := a.isChannelFavorited(cfg, ch)
								probeKey := a.channelProbeCacheKeyCached(cfg, ch, eid)
								card := layout.Block(c.Key("sr-"+cfg.ID+"-"+eid), layout.BlockProps{
									Variant: layout.BlockOutlined,
								}).Width(196).Height(150).Radius(tk.BorderRadius).Padding(6).Gap(6).Shrink(0)
								card.ContextMenu(func(m *ui.Menu) {
									a.buildChannelMenu(m, cfg.ID, ch, hits, i, false)
								})
								card.Children(func() {
									playBtn := ui.ButtonBase(c.Key("sr-play-" + cfg.ID + "-" + eid)).
										FillWidth().Grow(1).Padding(0).Radius(tk.BorderRadiusSM).Clip().
										Cursor(ui.CursorPointer).Label(a.locText("播放") + " " + ch.Name())
									if playBtn.Hovered() {
										playBtn.Border(1, tk.Border)
									}
									playBtn.Children(func() {
										ui.Box(c).Fill().Children(func() {
											a.renderChannelThumbnailKeyed(c, cfg, ch, probeKey)
											a.renderCardTopRightBadgesKeyed(c, cfg, ch, probeKey)
											if showGroup {
												ui.Box(c).Absolute().Bottom(6).Right(6).MaxWidth(84).Clip().Padding(1, 6).Radius(tk.BorderRadiusXS).
													Background(tk.BgElevated.Alpha(0.88)).Children(func() {
													ui.Text(c, ch.Group()).FontSize(10).TextColor(tk.Text).SingleLine()
												})
											}
										})
									})
									if playBtn.Clicked() {
										a.openChannelInPlayerFromConfig(cfg.ID, ch, hits, i)
									}
									ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(0, 2).Gap(4).Shrink(0).Children(func() {
										ui.Text(c, ch.Name()).FontSize(12.5).FontWeight(500).TextColor(tk.Text).SingleLine().Grow(1)
										if isFav {
											ui.Icon(c, iconHeart).FontSize(11).TextColor(tk.Error)
										}
										a.renderChannelActionMenuButton(c, "sr-menu-"+cfg.ID+"-"+eid, cfg.ID, ch, hits, i, false)
									})
								})
							}
							if remaining := len(hits) - limit; remaining > 0 {
								moreBtn := ui.ButtonBase(c.Key("sr-more-page-"+cfg.ID)).
									Column().Width(148).Height(150).Center().Gap(6).Radius(tk.BorderRadius).
									Background(tk.FillQuaternary).Border(1, tk.BorderSecondary).Cursor(ui.CursorPointer).
									Label(fmt.Sprintf(a.locText("展开更多 (+%d)"), remaining))
								switch {
								case moreBtn.Pressed():
									moreBtn.Background(tk.FillTertiary)
								case moreBtn.Hovered():
									moreBtn.Background(tk.FillSecondary)
								}
								moreBtn.Children(func() {
									ui.Text(c, a.locText("展开更多")).FontSize(13).FontWeight(600).TextColor(tk.TextHeading)
									ui.Text(c, fmt.Sprintf(a.locText("剩余 %d 个频道"), remaining)).FontSize(11.5).TextColor(tk.TextDescription)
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
			}
		})
	}).Grow(1).FillWidth()
}
