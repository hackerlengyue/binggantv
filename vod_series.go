package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/source"
)

var errVODProxySetup = errors.New("代理配置无效")

func vodSeriesErrorText(lang string, err error) string {
	tr := i18n.Translator(lang)
	if errors.Is(err, errVODProxySetup) {
		return tr("代理配置无效")
	}
	var sourceErr *model.SourceError
	if errors.As(err, &sourceErr) && sourceErr != nil {
		switch sourceErr.Kind {
		case model.ErrKindNetwork:
			return tr("无法连接到服务器")
		case model.ErrKindHTTPStatus:
			return fmt.Sprintf(tr("服务器返回 HTTP %d"), sourceErr.StatusCode)
		case model.ErrKindInvalidContent:
			return tr("服务器返回了无效的 HTTP 响应")
		case model.ErrKindZeroChannels:
			return tr("播放列表为空")
		case model.ErrKindAuth:
			return tr("认证失败，请检查账号、密码或 MAC 地址")
		case model.ErrKindExpired:
			return tr("账号已过期")
		case model.ErrKindDisabled:
			return tr("账号已被禁用")
		case model.ErrKindValidation:
			return tr("直播源设置无效")
		}
	}
	return tr("无法加载内容")
}

const (
	homeModeLive   = 0
	homeModeVOD    = 1
	homeModeSeries = 2
)

type vodCatalogCacheEntry struct {
	configRev uint64
	loaded    bool
	loading   bool
	err       error
	items     []model.Channel
	cats      []string
	gen       uint64
	catalog   mediaCatalogView[model.Channel]
}

type seriesCatalogCacheEntry struct {
	configRev uint64
	loaded    bool
	loading   bool
	err       error
	items     []source.SeriesItem
	cats      []string
	gen       uint64
	catalog   mediaCatalogView[source.SeriesItem]
}

const maxSeriesInfoCacheEntries = 64

type seriesInfoCacheEntry struct {
	insertOrder uint64
	configRev   uint64
	loaded      bool
	loading     bool
	err         error
	info        *source.SeriesInfoResult
	gen         uint64
}

type vodSeriesAppState struct {
	activeTab int // 0 = Live, 1 = VOD, 2 = Series
	lastTab   int

	vodByCfg        map[string]*vodCatalogCacheEntry
	seriesByCfg     map[string]*seriesCatalogCacheEntry
	seriesInfoByKey map[string]*seriesInfoCacheEntry

	vodGridState    ui.GridState
	vodSelectedID   string
	seriesGridState ui.GridState
	seriesSelected  string

	// Season & Episode picker modal state.
	modalOpen      bool
	modalCfgID     string
	modalSeries    source.SeriesItem
	modalSeasonIdx int

	// cancelMu guards active request cancellations so shutdown or config switch
	// can abort in-flight background fetches cleanly from any thread.
	cancelMu  sync.Mutex
	cancels   map[string]vodSeriesRequest
	cancelGen uint64

	seriesInfoInsertOrder uint64
}

type vodSeriesRequest struct {
	cancel context.CancelFunc
	token  uint64
}

var vodSeriesStateByApp sync.Map // map[*app]*vodSeriesAppState

func (a *app) vodSeries() *vodSeriesAppState {
	if a == nil {
		return &vodSeriesAppState{}
	}
	if v, ok := vodSeriesStateByApp.Load(a); ok {
		return v.(*vodSeriesAppState)
	}
	actual, _ := vodSeriesStateByApp.LoadOrStore(a, &vodSeriesAppState{})
	return actual.(*vodSeriesAppState)
}

func (st *vodSeriesAppState) registerCancel(slot string, cancel context.CancelFunc) uint64 {
	st.cancelMu.Lock()
	defer st.cancelMu.Unlock()
	if prev, ok := st.cancels[slot]; ok {
		prev.cancel()
	}
	if cancel == nil {
		delete(st.cancels, slot)
		return 0
	}
	if st.cancels == nil {
		st.cancels = make(map[string]vodSeriesRequest)
	}
	st.cancelGen++
	st.cancels[slot] = vodSeriesRequest{cancel: cancel, token: st.cancelGen}
	return st.cancelGen
}

func (st *vodSeriesAppState) finishRequest(slot string, token uint64) {
	st.cancelMu.Lock()
	defer st.cancelMu.Unlock()
	if req, ok := st.cancels[slot]; ok && req.token == token {
		delete(st.cancels, slot)
		req.cancel()
	}
}

func (st *vodSeriesAppState) cancelAllRequests() {
	st.cancelMu.Lock()
	cancels := st.cancels
	st.cancels = nil
	st.cancelMu.Unlock()
	for _, req := range cancels {
		req.cancel()
	}
}

func (st *vodSeriesAppState) clearCaches() {
	st.cancelAllRequests()
	clear(st.vodByCfg)
	clear(st.seriesByCfg)
	clear(st.seriesInfoByKey)
}

func (a *app) trimVODSeriesCaches() {
	if v, ok := vodSeriesStateByApp.Load(a); ok {
		v.(*vodSeriesAppState).clearCaches()
	}
}

func (a *app) dropVODSeriesConfig(id string) {
	v, ok := vodSeriesStateByApp.Load(a)
	if !ok {
		return
	}
	st := v.(*vodSeriesAppState)
	st.registerCancel("vod:"+id, nil)
	st.registerCancel("series:"+id, nil)
	delete(st.vodByCfg, id)
	delete(st.seriesByCfg, id)
	for key := range st.seriesInfoByKey {
		if strings.HasPrefix(key, id+"\x00") {
			st.registerCancel("info:"+key, nil)
			delete(st.seriesInfoByKey, key)
		}
	}
	if st.modalCfgID == id {
		a.resetSeriesModal()
	}
}

// stalkerMediaParamsForChannel extracts optional Stalker VOD/Series parameters
// from ch. Live ITV channels leave both empty, preserving legacy behavior.
func stalkerMediaParamsForChannel(activeCh model.Channel) (mediaType, seriesEp string) {
	if activeCh == nil {
		return "", ""
	}
	mediaType = strings.ToLower(strings.TrimSpace(activeCh[model.KeyStalkerMediaType]))
	if mediaType != "vod" && mediaType != "series" {
		mediaType = ""
	}
	seriesEp = strings.TrimSpace(activeCh[model.KeyStalkerSeries])
	return mediaType, seriesEp
}

// configSupportsVODSeries reports whether cfg is an Xtream or Stalker source
// that exposes Live | VOD | Series browsing on the Home page.
func (a *app) configSupportsVODSeries(cfg *model.Config) bool {
	if cfg == nil {
		return false
	}
	return cfg.Type == model.ConfigTypeXtream || cfg.Type == model.ConfigTypeStalker
}

// isVODOrSeriesMode reports whether the Home page is currently showing VOD or
// Series for cfg.
func (a *app) isVODOrSeriesMode(cfg *model.Config) bool {
	if !a.configSupportsVODSeries(cfg) {
		return false
	}
	tab := a.vodSeries().activeTab
	return tab == homeModeVOD || tab == homeModeSeries
}

func (a *app) vodSeriesModalOpen() bool {
	return a.vodSeries().modalOpen
}

// resetSeriesModal closes the season/episode picker and drops the series it was
// bound to. Context switches (config change, deep link, backup restore, main
// window close) call this so a late in-flight detail response can never
// repopulate a modal that belongs to the previous context.
func (a *app) resetSeriesModal() {
	st := a.vodSeries()
	st.modalOpen = false
	st.modalCfgID = ""
	st.modalSeries = source.SeriesItem{}
	st.modalSeasonIdx = 0
}

func (a *app) resetVODSeriesOnConfigSwitch() {
	st := a.vodSeries()
	st.cancelAllRequests()
	for _, entry := range st.vodByCfg {
		if entry.loading {
			entry.loading = false
			entry.gen++
		}
	}
	for _, entry := range st.seriesByCfg {
		if entry.loading {
			entry.loading = false
			entry.gen++
		}
	}
	for _, entry := range st.seriesInfoByKey {
		if entry.loading {
			entry.loading = false
			entry.gen++
		}
	}
	st.activeTab = homeModeLive
	st.lastTab = homeModeLive
	st.vodSelectedID = ""
	st.seriesSelected = ""
	a.resetSeriesModal()
}

func (a *app) resetVODSeriesOnRestore() {
	if v, ok := vodSeriesStateByApp.Load(a); ok {
		st := v.(*vodSeriesAppState)
		st.clearCaches()
		st.vodSelectedID = ""
		st.seriesSelected = ""
		if !a.configSupportsVODSeries(a.activeConfig()) {
			st.activeTab = homeModeLive
			st.lastTab = homeModeLive
		}
		a.resetSeriesModal()
	}
}

func (a *app) shutdownVODSeries() {
	if v, ok := vodSeriesStateByApp.LoadAndDelete(a); ok {
		if st, ok := v.(*vodSeriesAppState); ok && st != nil {
			st.cancelAllRequests()
		}
	}
}

func (a *app) vodCacheEntryFor(cfg *model.Config) *vodCatalogCacheEntry {
	st := a.vodSeries()
	if st.vodByCfg == nil {
		st.vodByCfg = make(map[string]*vodCatalogCacheEntry)
	}
	rev := a.configRevs[cfg.ID]
	entry, ok := st.vodByCfg[cfg.ID]
	if !ok {
		entry = &vodCatalogCacheEntry{configRev: rev}
		st.vodByCfg[cfg.ID] = entry
		return entry
	}
	if entry.configRev != rev {
		st.registerCancel("vod:"+cfg.ID, nil)
		entry.gen++
		entry.configRev = rev
		entry.loaded = false
		entry.loading = false
		entry.err = nil
		entry.items = nil
		entry.cats = nil
	}
	return entry
}

func (a *app) seriesCacheEntryFor(cfg *model.Config) *seriesCatalogCacheEntry {
	st := a.vodSeries()
	if st.seriesByCfg == nil {
		st.seriesByCfg = make(map[string]*seriesCatalogCacheEntry)
	}
	rev := a.configRevs[cfg.ID]
	entry, ok := st.seriesByCfg[cfg.ID]
	if !ok {
		entry = &seriesCatalogCacheEntry{configRev: rev}
		st.seriesByCfg[cfg.ID] = entry
		return entry
	}
	if entry.configRev != rev {
		st.registerCancel("series:"+cfg.ID, nil)
		entry.gen++
		entry.configRev = rev
		entry.loaded = false
		entry.loading = false
		entry.err = nil
		entry.items = nil
		entry.cats = nil
	}
	return entry
}

func seriesInfoCacheKey(cfgID, seriesID string) string {
	return cfgID + "\x00" + seriesID
}

func (a *app) seriesInfoCacheEntryFor(cfg *model.Config, seriesID string) *seriesInfoCacheEntry {
	st := a.vodSeries()
	if st.seriesInfoByKey == nil {
		st.seriesInfoByKey = make(map[string]*seriesInfoCacheEntry)
	}
	key := seriesInfoCacheKey(cfg.ID, seriesID)
	rev := a.configRevs[cfg.ID]
	entry, ok := st.seriesInfoByKey[key]
	if !ok {
		if len(st.seriesInfoByKey) >= maxSeriesInfoCacheEntries {
			var oldestKey string
			var oldest *seriesInfoCacheEntry
			for k, cached := range st.seriesInfoByKey {
				if oldest == nil || cached.insertOrder < oldest.insertOrder {
					oldestKey, oldest = k, cached
				}
			}
			st.registerCancel("info:"+oldestKey, nil)
			delete(st.seriesInfoByKey, oldestKey)
		}
		st.seriesInfoInsertOrder++
		entry = &seriesInfoCacheEntry{configRev: rev, insertOrder: st.seriesInfoInsertOrder}
		st.seriesInfoByKey[key] = entry
		return entry
	}
	if entry.configRev != rev {
		st.registerCancel("info:"+key, nil)
		entry.gen++
		entry.configRev = rev
		entry.loaded = false
		entry.loading = false
		entry.err = nil
		entry.info = nil
	}
	return entry
}

func (a *app) setHomeMediaMode(cfg *model.Config, mode int) {
	if !a.configSupportsVODSeries(cfg) {
		mode = homeModeLive
	}
	if mode < homeModeLive || mode > homeModeSeries {
		mode = homeModeLive
	}
	st := a.vodSeries()
	if st.activeTab != mode {
		st.activeTab = mode
	}
	if st.lastTab != mode {
		st.lastTab = mode
		a.selectedFilter = ""
		st.vodSelectedID = ""
		st.seriesSelected = ""
		st.vodGridState.ScrollTo(0, ui.Start)
		st.seriesGridState.ScrollTo(0, ui.Start)
		if mode != homeModeLive && a.batchSelectMode {
			a.batchSelectMode = false
			a.clearBatchSelection()
		}
	}
	switch mode {
	case homeModeVOD:
		a.ensureVODLoaded(cfg, false)
	case homeModeSeries:
		a.ensureSeriesLoaded(cfg, false)
	}
}

func (a *app) refreshActiveVODSeriesIfNeeded(cfg *model.Config) bool {
	if !a.isVODOrSeriesMode(cfg) {
		return false
	}
	switch a.vodSeries().activeTab {
	case homeModeVOD:
		a.ensureVODLoaded(cfg, true)
		return true
	case homeModeSeries:
		a.ensureSeriesLoaded(cfg, true)
		return true
	}
	return false
}

func (a *app) vodSeriesBusy(cfg *model.Config) bool {
	if !a.isVODOrSeriesMode(cfg) {
		return false
	}
	switch a.vodSeries().activeTab {
	case homeModeVOD:
		return a.vodCacheEntryFor(cfg).loading
	case homeModeSeries:
		return a.seriesCacheEntryFor(cfg).loading
	default:
		return false
	}
}

func (a *app) ensureVODLoaded(cfg *model.Config, force bool) {
	if !a.configSupportsVODSeries(cfg) || a.isShuttingDown() {
		return
	}
	entry := a.vodCacheEntryFor(cfg)
	if !force && (entry.loaded || entry.loading) {
		return
	}
	st := a.vodSeries()
	slot := "vod:" + cfg.ID
	client, err := a.httpClientForConfig(cfg)
	if err != nil {
		entry.gen++
		st.registerCancel(slot, nil)
		entry.loading = false
		entry.err = errVODProxySetup
		if entry.loaded {
			a.setNoticeFor(winScopeMain, vodSeriesErrorText(a.settings.language, entry.err), true)
		}
		return
	}
	entry.gen++
	gen := entry.gen
	epoch := a.storeEpoch.Load()
	entry.loading = true
	entry.err = nil

	// Apply the same effective headers as live subscription refresh: global UA /
	// custom headers, expanded dynamic UA expressions, and the config's
	// FetchWithHeaders gate. Stalker seeded-session MetaData is deep-copied too.
	cfgSnap := a.withEffectiveRequestHeaders(cfg)
	cfgID := cfgSnap.ID
	ctx, cancel := context.WithCancel(a.baseContext())
	token := st.registerCancel(slot, cancel)

	go func() {
		defer st.finishRequest(slot, token)
		var (
			res      *source.MediaCatalogResult
			fetchErr error
		)
		switch cfgSnap.Type {
		case model.ConfigTypeXtream:
			res, fetchErr = source.FetchXtreamVOD(ctx, client, cfgSnap)
		case model.ConfigTypeStalker:
			res, fetchErr = source.FetchStalkerVOD(ctx, client, cfgSnap)
		}
		a.dispatchTo(winScopeMain, func() {
			if a.isShuttingDown() || a.storeEpoch.Load() != epoch {
				return
			}
			cur := st.vodByCfg[cfgID]
			if cur != entry || cur.gen != gen {
				return
			}
			cur.loading = false
			if fetchErr != nil {
				cur.err = fetchErr
				if cur.loaded {
					a.setNoticeFor(winScopeMain, vodSeriesErrorText(a.settings.language, fetchErr), true)
				}
				return
			}
			cur.gen++ // A view may have cached the old items during the refresh.
			cur.loaded = true
			cur.err = nil
			if res != nil {
				cur.items = res.Items
				cur.cats = res.Categories
			} else {
				cur.items = nil
				cur.cats = nil
			}
		})
	}()
}

func (a *app) ensureSeriesLoaded(cfg *model.Config, force bool) {
	if !a.configSupportsVODSeries(cfg) || a.isShuttingDown() {
		return
	}
	entry := a.seriesCacheEntryFor(cfg)
	if !force && (entry.loaded || entry.loading) {
		return
	}
	st := a.vodSeries()
	slot := "series:" + cfg.ID
	client, err := a.httpClientForConfig(cfg)
	if err != nil {
		entry.gen++
		st.registerCancel(slot, nil)
		entry.loading = false
		entry.err = errVODProxySetup
		if entry.loaded {
			a.setNoticeFor(winScopeMain, vodSeriesErrorText(a.settings.language, entry.err), true)
		}
		return
	}
	entry.gen++
	gen := entry.gen
	epoch := a.storeEpoch.Load()
	entry.loading = true
	entry.err = nil

	// Apply the same effective headers as live subscription refresh: global UA /
	// custom headers, expanded dynamic UA expressions, and the config's
	// FetchWithHeaders gate. Stalker seeded-session MetaData is deep-copied too.
	cfgSnap := a.withEffectiveRequestHeaders(cfg)
	cfgID := cfgSnap.ID
	ctx, cancel := context.WithCancel(a.baseContext())
	token := st.registerCancel(slot, cancel)

	go func() {
		defer st.finishRequest(slot, token)
		var (
			res      *source.SeriesCatalogResult
			fetchErr error
		)
		switch cfgSnap.Type {
		case model.ConfigTypeXtream:
			res, fetchErr = source.FetchXtreamSeries(ctx, client, cfgSnap)
		case model.ConfigTypeStalker:
			res, fetchErr = source.FetchStalkerSeries(ctx, client, cfgSnap)
		}
		a.dispatchTo(winScopeMain, func() {
			if a.isShuttingDown() || a.storeEpoch.Load() != epoch {
				return
			}
			cur := st.seriesByCfg[cfgID]
			if cur != entry || cur.gen != gen {
				return
			}
			cur.loading = false
			if fetchErr != nil {
				cur.err = fetchErr
				if cur.loaded {
					a.setNoticeFor(winScopeMain, vodSeriesErrorText(a.settings.language, fetchErr), true)
				}
				return
			}
			cur.gen++ // A view may have cached the old items during the refresh.
			cur.loaded = true
			cur.err = nil
			if res != nil {
				cur.items = res.Items
				cur.cats = res.Categories
			} else {
				cur.items = nil
				cur.cats = nil
			}
		})
	}()
}

func (a *app) openSeriesModal(cfg *model.Config, item source.SeriesItem) {
	if !a.configSupportsVODSeries(cfg) || strings.TrimSpace(item.SeriesID) == "" {
		return
	}
	st := a.vodSeries()
	st.modalOpen = true
	st.modalCfgID = cfg.ID
	st.modalSeries = item
	st.modalSeasonIdx = 0
	a.ensureSeriesInfoLoaded(cfg, item, false)
}

func (a *app) closeSeriesModal() {
	a.resetSeriesModal()
}

func (a *app) ensureSeriesInfoLoaded(cfg *model.Config, item source.SeriesItem, force bool) {
	if !a.configSupportsVODSeries(cfg) || strings.TrimSpace(item.SeriesID) == "" || a.isShuttingDown() {
		return
	}
	entry := a.seriesInfoCacheEntryFor(cfg, item.SeriesID)
	if !force && (entry.loaded || entry.loading) {
		return
	}
	st := a.vodSeries()
	cacheKey := seriesInfoCacheKey(cfg.ID, item.SeriesID)
	slot := "info:" + cacheKey
	client, err := a.httpClientForConfig(cfg)
	if err != nil {
		entry.gen++
		st.registerCancel(slot, nil)
		entry.loading = false
		entry.err = errVODProxySetup
		if entry.loaded {
			a.setNoticeFor(winScopeMain, vodSeriesErrorText(a.settings.language, entry.err), true)
		}
		return
	}
	entry.gen++
	gen := entry.gen
	epoch := a.storeEpoch.Load()
	entry.loading = true
	entry.err = nil

	// Apply the same effective headers as live subscription refresh: global UA /
	// custom headers, expanded dynamic UA expressions, and the config's
	// FetchWithHeaders gate. Stalker seeded-session MetaData is deep-copied too.
	cfgSnap := a.withEffectiveRequestHeaders(cfg)
	itemSnap := item
	ctx, cancel := context.WithCancel(a.baseContext())
	token := st.registerCancel(slot, cancel)

	go func() {
		defer st.finishRequest(slot, token)
		var (
			res      *source.SeriesInfoResult
			fetchErr error
		)
		switch cfgSnap.Type {
		case model.ConfigTypeXtream:
			res, fetchErr = source.FetchXtreamSeriesInfo(ctx, client, cfgSnap, itemSnap.SeriesID)
		case model.ConfigTypeStalker:
			res, fetchErr = source.FetchStalkerSeriesInfo(ctx, client, cfgSnap, itemSnap)
		}
		a.dispatchTo(winScopeMain, func() {
			if a.isShuttingDown() || a.storeEpoch.Load() != epoch {
				return
			}
			cur := st.seriesInfoByKey[cacheKey]
			if cur != entry || cur.gen != gen {
				return
			}
			cur.loading = false
			if fetchErr != nil {
				cur.err = fetchErr
				if cur.loaded {
					a.setNoticeFor(winScopeMain, vodSeriesErrorText(a.settings.language, fetchErr), true)
				}
				return
			}
			cur.loaded = true
			cur.err = nil
			if res != nil {
				// Preserve catalog metadata when series_info omits summary fields.
				if res.Series.Name == "" {
					res.Series.Name = itemSnap.Name
				}
				if res.Series.Cover == "" {
					res.Series.Cover = itemSnap.Cover
				}
				if res.Series.Plot == "" {
					res.Series.Plot = itemSnap.Plot
				}
				if res.Series.Cast == "" {
					res.Series.Cast = itemSnap.Cast
				}
				if res.Series.Genre == "" {
					res.Series.Genre = itemSnap.Genre
				}
				if res.Series.ReleaseDate == "" {
					res.Series.ReleaseDate = itemSnap.ReleaseDate
				}
				if res.Series.Rating == "" {
					res.Series.Rating = itemSnap.Rating
				}
				if res.Series.CategoryName == "" {
					res.Series.CategoryName = itemSnap.CategoryName
				}
			}
			cur.info = res
			if a.vodSeries().modalOpen && a.vodSeries().modalCfgID == cfgSnap.ID && a.vodSeries().modalSeries.SeriesID == itemSnap.SeriesID {
				if res != nil && a.vodSeries().modalSeasonIdx >= len(res.Seasons) {
					a.vodSeries().modalSeasonIdx = 0
				}
			}
		})
	}()
}

// Each entry lives under its config ID. Keep one catalog index per generation
// and the most recent filter result shared by the mode bar and the grid.
type mediaCatalogView[T any] struct {
	gen    uint64
	rows   []mediaCatalogSearchRow
	stats  toolbarFilterStats
	result *mediaCatalogProjection[T]
}

type mediaCatalogSearchRow struct {
	id, category string
	fields       [5]string
}

type mediaCatalogProjection[T any] struct {
	category, query string
	items           []T
	indexByID       map[string]int
}

func (p *mediaCatalogProjection[T]) selectedIndex(id string) int {
	if index, ok := p.indexByID[id]; id != "" && ok {
		return index
	}
	return -1
}

func (v *mediaCatalogView[T]) prepare(gen uint64, items []T, cats []string, describe func(T) mediaCatalogSearchRow) {
	if v.stats.opts != nil && v.gen == gen {
		return
	}
	counts := make(map[string]int, len(cats))
	rows := make([]mediaCatalogSearchRow, len(items))
	for i, item := range items {
		row := describe(item)
		for field, value := range row.fields {
			row.fields[field] = strings.ToLower(value)
		}
		rows[i] = row
		counts[row.category]++
	}
	stats := toolbarFilterStats{
		opts:         []filterTabOption{{value: "", label: model.FilterAllChannels}},
		groupLabels:  make(map[string]string, len(cats)),
		groupCounts:  make(map[string]string, len(cats)),
		totalVisible: strconv.Itoa(len(items)),
	}
	for _, cat := range cats {
		if cat == "" || stats.groupLabels[cat] != "" {
			continue
		}
		stats.opts = append(stats.opts, filterTabOption{value: cat, label: cat, lowerLabel: strings.ToLower(cat)})
		stats.groupLabels[cat] = cat
		stats.groupCounts[cat] = strconv.Itoa(counts[cat])
	}
	*v = mediaCatalogView[T]{gen: gen, rows: rows, stats: stats}
}

func (v *mediaCatalogView[T]) project(items []T, category, rawQuery string) *mediaCatalogProjection[T] {
	query := normalizedChannelQuery(rawQuery)
	if p := v.result; p != nil && p.category == category && p.query == query {
		return p
	}
	p := &mediaCatalogProjection[T]{category: category, query: query, indexByID: make(map[string]int)}
	unfiltered := category == "" && query == ""
	if unfiltered {
		p.items = items
	}
	for i, row := range v.rows {
		if category != "" && row.category != category {
			continue
		}
		if query != "" {
			matches := false
			for _, field := range row.fields {
				if strings.Contains(field, query) {
					matches = true
					break
				}
			}
			if !matches {
				continue
			}
		}
		index := i
		if !unfiltered {
			index = len(p.items)
			p.items = append(p.items, items[i])
		}
		if _, exists := p.indexByID[row.id]; row.id != "" && !exists {
			p.indexByID[row.id] = index
		}
	}
	v.result = p
	return p
}

func (entry *vodCatalogCacheEntry) catalogView() *mediaCatalogView[model.Channel] {
	entry.catalog.prepare(entry.gen, entry.items, entry.cats, func(ch model.Channel) mediaCatalogSearchRow {
		return mediaCatalogSearchRow{id: ch.EntryID(), category: ch.Group(), fields: [5]string{ch.Name(), ch.Group(), ch[model.KeyVODYear]}}
	})
	return &entry.catalog
}

func (entry *seriesCatalogCacheEntry) catalogView() *mediaCatalogView[source.SeriesItem] {
	entry.catalog.prepare(entry.gen, entry.items, entry.cats, func(it source.SeriesItem) mediaCatalogSearchRow {
		return mediaCatalogSearchRow{id: it.SeriesID, category: it.CategoryName, fields: [5]string{it.Name, it.CategoryName, it.Genre, it.Cast, it.ReleaseDate}}
	})
	return &entry.catalog
}

// effectiveHomeToolbarFilterStats supplies categories for the current media mode.
func (a *app) effectiveHomeToolbarFilterStats(cfg *model.Config) toolbarFilterStats {
	if a.isVODOrSeriesMode(cfg) {
		switch a.vodSeries().activeTab {
		case homeModeVOD:
			return a.vodCacheEntryFor(cfg).catalogView().stats
		case homeModeSeries:
			return a.seriesCacheEntryFor(cfg).catalogView().stats
		}
	}
	return a.toolbarFilterStatsFor(cfg)
}

func mediaCatalogFilter(stats toolbarFilterStats, selected string) string {
	if len(stats.opts) > 1 && stats.groupLabels[selected] == "" {
		return ""
	}
	return selected
}

func (a *app) renderVODSeriesModeBar(c *ui.Context, cfg *model.Config) {
	tk := lobeTokens(c)
	tr := i18n.Translator(a.settings.language)
	st := a.vodSeries()

	// Sync lazy loading when the bound segmented control value changes across passes.
	if st.activeTab != st.lastTab {
		a.setHomeMediaMode(cfg, st.activeTab)
	}

	ui.Row(c.Key("home-vod-mode-bar")).FillWidth().Height(42).Shrink(0).Padding(0, 16).
		AlignItems(ui.Center).Gap(10).Background(tk.BgContainer).Children(func() {
		seg := action.Segmented(c.Key("home-vod-mode-seg"), &st.activeTab, []string{
			tr("直播"),
			tr("点播"),
			tr("剧集"),
		}, action.SegmentedProps{
			Variant: action.SegmentedFilled,
			Size:    theme.Small,
		}).Label(tr("点播/剧集模式"))
		if seg.Changed() {
			a.setHomeMediaMode(cfg, st.activeTab)
		}

		ui.Box(c).Grow(1)

		if st.activeTab == homeModeVOD {
			entry := a.vodCacheEntryFor(cfg)
			if entry.loaded {
				view := entry.catalogView()
				filtered := view.project(entry.items, mediaCatalogFilter(view.stats, a.selectedFilter), a.searchQuery).items
				ui.Text(c, fmt.Sprintf(tr("共 %d 部"), len(filtered))).FontSize(12).TextColor(tk.TextDescription).SingleLine().Shrink(0)
			}
			if lobeButton(c.Key("vod-refresh-btn"), tr("刷新"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}, entry.loading).Tooltip(tr("刷新点播列表")).Shrink(0).Clicked() {
				a.ensureVODLoaded(cfg, true)
			}
		} else if st.activeTab == homeModeSeries {
			entry := a.seriesCacheEntryFor(cfg)
			if entry.loaded {
				view := entry.catalogView()
				filtered := view.project(entry.items, mediaCatalogFilter(view.stats, a.selectedFilter), a.searchQuery).items
				ui.Text(c, fmt.Sprintf(tr("共 %d 部"), len(filtered))).FontSize(12).TextColor(tk.TextDescription).SingleLine().Shrink(0)
			}
			if lobeButton(c.Key("series-refresh-btn"), tr("刷新"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}, entry.loading).Tooltip(tr("刷新剧集列表")).Shrink(0).Clicked() {
				a.ensureSeriesLoaded(cfg, true)
			}
		}
	})
	layout.Divider(c, layout.DividerProps{})
}

func (a *app) renderVODSeriesCategoryPills(c *ui.Context, prefix string, stats toolbarFilterStats) {
	if len(stats.opts) <= 1 {
		return
	}
	tk := lobeTokens(c)
	tr := i18n.Translator(a.settings.language)

	a.selectedFilter = mediaCatalogFilter(stats, a.selectedFilter)
	const maxCategoryPills = 48
	cats := stats.opts[1:min(len(stats.opts), 1+maxCategoryPills)]

	ui.Row(c.Key(prefix+"-cat-bar")).FillWidth().Height(40).Shrink(0).Padding(0, 16).
		AlignItems(ui.Center).Background(tk.BgContainer).Children(func() {
		ui.ScrollHorizontal(c.Key(prefix + "-cat-scroll")).Grow(1).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				allVariant := action.Filled
				if a.selectedFilter == "" {
					allVariant = action.Primary
				}
				if action.Button(c.Key(prefix+"-cat-all"), tr("全部分类"), action.ButtonProps{
					Variant: allVariant,
					Size:    theme.Small,
				}).Shrink(0).Clicked() {
					a.selectedFilter = ""
				}
				selected := a.selectedFilter
				renderPill := func(cat string) {
					variant := action.Filled
					if selected == cat {
						variant = action.Primary
					}
					if action.Button(c.Key(prefix+"-cat-"+cat), cat, action.ButtonProps{
						Variant: variant,
						Size:    theme.Small,
					}).Shrink(0).Clicked() {
						a.selectedFilter = cat
					}
				}
				selectedShown := false
				for _, cat := range cats {
					renderPill(cat.value)
					selectedShown = selectedShown || cat.value == selected
				}
				if selected != "" && !selectedShown {
					renderPill(selected)
				}
			})
		})
	})
	layout.Divider(c, layout.DividerProps{})
}

func (a *app) renderVODSeriesContent(c *ui.Context, cfg *model.Config) {
	switch a.vodSeries().activeTab {
	case homeModeVOD:
		a.renderVODCatalogPage(c, cfg)
	case homeModeSeries:
		a.renderSeriesCatalogPage(c, cfg)
	}
}

func (a *app) resolvePosterBitmap(c *ui.Context, cfg *model.Config, posterURL, title string) *ui.Bitmap {
	posterURL = strings.TrimSpace(posterURL)
	if posterURL == "" || !a.isLiveUI() {
		return nil
	}
	scheme, _, ok := strings.Cut(posterURL, "://")
	if !ok || (!strings.EqualFold(scheme, "http") && !strings.EqualFold(scheme, "https")) {
		return nil
	}
	ch := model.Channel{
		model.KeyName:    title,
		model.KeyTvgLogo: posterURL,
	}
	return a.getRemoteLogoBitmapWithContext(c, cfg, ch, posterURL)
}

func (a *app) renderVODCatalogPage(c *ui.Context, cfg *model.Config) {
	tk := lobeTokens(c)
	tr := i18n.Translator(a.settings.language)
	st := a.vodSeries()
	entry := a.vodCacheEntryFor(cfg)

	if entry.loading && !entry.loaded {
		a.renderEmptyCentered(c, func() {
			feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil)
			ui.Text(c, tr("正在加载点播列表...")).FontSize(13).TextColor(tk.TextDescription)
		})
		return
	}
	if entry.err != nil && !entry.loaded {
		a.renderEmptyCentered(c, func() {
			ui.Text(c, tr("加载点播列表失败：")+vodSeriesErrorText(a.settings.language, entry.err)).FontSize(13.5).TextColor(tk.Error)
			if action.Button(c.Key("vod-retry-btn"), tr("重试"), action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).Clicked() {
				a.ensureVODLoaded(cfg, true)
			}
		})
		return
	}

	view := entry.catalogView()
	a.renderVODSeriesCategoryPills(c, "vod", view.stats)
	projection := view.project(entry.items, a.selectedFilter, a.searchQuery)
	items := projection.items
	if len(items) == 0 {
		msg := tr("暂无匹配点播")
		if len(entry.items) == 0 {
			msg = tr("当前配置暂无点播内容")
		} else if a.selectedFilter != "" && strings.TrimSpace(a.searchQuery) == "" {
			msg = tr("当前分类暂无点播")
		}
		a.renderEmptyCentered(c, func() {
			ui.Text(c, msg).FontSize(14.5).FontWeight(600).TextColor(tk.TextHeading)
		})
		return
	}

	selIdx := projection.selectedIndex(st.vodSelectedID)
	st.vodGridState.Key = func(i int) any { return items[i].EntryID() }
	st.vodGridState.Label = func(i int) string { return items[i].Name() }
	st.vodGridState.Selected = &selIdx
	st.vodGridState.Reorder = nil

	showGroup := a.settings.showGroup && !cfg.HideGroup()
	var gv ui.Element
	a.withTransparentSelectionTheme(c, true, func(wrapItem func(func())) {
		gv = ui.GridView(c.Key("vod-gridview"), &st.vodGridState, len(items), 172, 256, func(i int) {
			wrapItem(func() {
				ch := items[i]
				eid := ch.EntryID()
				isFav := a.isChannelFavorited(cfg, ch)
				activate := func() {
					st.vodSelectedID = eid
					st.vodGridState.Focus(c)
					a.openChannelInPlayerFromConfig(cfg.ID, ch, items, i)
				}

				card := ui.Column(c).Fill().Gap(6)
				card.ContextMenu(func(m *ui.Menu) {
					if m.Item(tr("播放")).Chosen() {
						activate()
					}
					favLabel := tr("收藏")
					if isFav {
						favLabel = tr("取消收藏")
					}
					if m.Item(favLabel).Chosen() {
						_ = a.toggleFavoriteFromConfig(cfg, ch)
					}
				})
				card.Children(func() {
					posterBtn := ui.ButtonBase(c.Key("vod-play")).
						FillWidth().Grow(1).Padding(0).Radius(10).Clip().
						Cursor(ui.CursorPointer).Label(tr("播放") + " " + ch.Name())
					switch {
					case i == selIdx:
						posterBtn.Border(1.5, tk.Primary)
					case posterBtn.Pressed():
						posterBtn.Border(1, tk.TextTertiary)
					case posterBtn.Hovered():
						posterBtn.Border(1, tk.Border)
					default:
						posterBtn.Border(1, tk.BorderSecondary)
					}
					posterBtn.Children(func() {
						ui.Box(c).Fill().Children(func() {
							if bm := a.resolvePosterBitmap(c, cfg, ch.TvgLogo(), ch.Name()); bm != nil {
								ui.Image(c, bm).Fill().Fit(ui.Cover).Role(ui.RoleImage)
							} else {
								ui.Box(c).Fill().Center().Background(tk.FillTertiary).Children(func() {
									ui.Icon(c, lucide.Film()).FontSize(26).TextColor(tk.TextQuaternary)
								})
							}
							if rating := strings.TrimSpace(ch[model.KeyVODRating]); rating != "" {
								ui.Box(c).Absolute().Top(6).Right(6).Padding(2, 6).Radius(tk.BorderRadiusXS).
									Background(ui.RGBA(0, 0, 0, 0.68)).Children(func() {
									ui.Text(c, "★ "+rating).FontSize(10).FontWeight(600).TextColor(ui.Hex("#FFD166")).SingleLine()
								})
							}
							if year := strings.TrimSpace(ch[model.KeyVODYear]); year != "" {
								ui.Box(c).Absolute().Bottom(6).Left(6).Padding(1, 5).Radius(tk.BorderRadiusXS).
									Background(ui.RGBA(0, 0, 0, 0.62)).Children(func() {
									ui.Text(c, year).FontSize(10).Font("monospace").FontWeight(600).TextColor(ui.Hex("#FFFFFF")).SingleLine()
								})
							}
							if showGroup {
								ui.Box(c).Absolute().Bottom(6).Right(6).MaxWidth(90).Clip().Padding(1, 6).Radius(tk.BorderRadiusXS).
									Background(ui.RGBA(0, 0, 0, 0.62)).Children(func() {
									ui.Text(c, ch.Group()).FontSize(10).FontWeight(500).TextColor(ui.Hex("#FFFFFF")).SingleLine()
								})
							}
						})
					})
					if posterBtn.Clicked() || posterBtn.Shortcut(0, ui.KeyEnter) || posterBtn.Shortcut(0, ui.KeySpace) {
						activate()
					}

					titleBtn := ui.ButtonBase(c.Key("vod-title")).
						Row().FillWidth().Height(22).Shrink(0).AlignItems(ui.Center).Justify(ui.Start).Gap(4).
						Padding(0, 2).Cursor(ui.CursorPointer)
					titleBtn.Children(func() {
						ui.Text(c, ch.Name()).FontSize(12.5).FontWeight(600).TextColor(tk.TextHeading).SingleLine().Grow(1).MinWidth(0)
						if isFav {
							ui.Icon(c, iconHeart).FontSize(11).TextColor(tk.Error).Shrink(0)
						}
					})
					if titleBtn.Clicked() {
						activate()
					}
				})
			})
		}).Grow(1).FillWidth().Padding(14, 18, 20, 18)
	})
	if gv.Changed() && selIdx >= 0 && selIdx < len(items) {
		st.vodSelectedID = items[selIdx].EntryID()
	}
	if gv.Submitted() && selIdx >= 0 && selIdx < len(items) {
		a.openChannelInPlayerFromConfig(cfg.ID, items[selIdx], items, selIdx)
	}
}

func (a *app) renderSeriesCatalogPage(c *ui.Context, cfg *model.Config) {
	tk := lobeTokens(c)
	tr := i18n.Translator(a.settings.language)
	st := a.vodSeries()
	entry := a.seriesCacheEntryFor(cfg)

	if entry.loading && !entry.loaded {
		a.renderEmptyCentered(c, func() {
			feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil)
			ui.Text(c, tr("正在加载剧集列表...")).FontSize(13).TextColor(tk.TextDescription)
		})
		return
	}
	if entry.err != nil && !entry.loaded {
		a.renderEmptyCentered(c, func() {
			ui.Text(c, tr("加载剧集列表失败：")+vodSeriesErrorText(a.settings.language, entry.err)).FontSize(13.5).TextColor(tk.Error)
			if action.Button(c.Key("series-retry-btn"), tr("重试"), action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).Clicked() {
				a.ensureSeriesLoaded(cfg, true)
			}
		})
		return
	}

	view := entry.catalogView()
	a.renderVODSeriesCategoryPills(c, "series", view.stats)
	projection := view.project(entry.items, a.selectedFilter, a.searchQuery)
	items := projection.items
	if len(items) == 0 {
		msg := tr("暂无匹配剧集")
		if len(entry.items) == 0 {
			msg = tr("当前配置暂无剧集内容")
		} else if a.selectedFilter != "" && strings.TrimSpace(a.searchQuery) == "" {
			msg = tr("当前分类暂无剧集")
		}
		a.renderEmptyCentered(c, func() {
			ui.Text(c, msg).FontSize(14.5).FontWeight(600).TextColor(tk.TextHeading)
		})
		return
	}

	selIdx := projection.selectedIndex(st.seriesSelected)
	st.seriesGridState.Key = func(i int) any { return items[i].SeriesID }
	st.seriesGridState.Label = func(i int) string { return items[i].Name }
	st.seriesGridState.Selected = &selIdx
	st.seriesGridState.Reorder = nil

	showGroup := a.settings.showGroup && !cfg.HideGroup()
	var gv ui.Element
	a.withTransparentSelectionTheme(c, true, func(wrapItem func(func())) {
		gv = ui.GridView(c.Key("series-gridview"), &st.seriesGridState, len(items), 172, 256, func(i int) {
			wrapItem(func() {
				it := items[i]
				openSeries := func() {
					st.seriesSelected = it.SeriesID
					st.seriesGridState.Focus(c)
					a.openSeriesModal(cfg, it)
				}

				ui.Column(c).Fill().Gap(6).Children(func() {
					posterBtn := ui.ButtonBase(c.Key("series-open")).
						FillWidth().Grow(1).Padding(0).Radius(10).Clip().
						Cursor(ui.CursorPointer).Label(tr("选择季和剧集") + " " + it.Name)
					switch {
					case i == selIdx:
						posterBtn.Border(1.5, tk.Primary)
					case posterBtn.Pressed():
						posterBtn.Border(1, tk.TextTertiary)
					case posterBtn.Hovered():
						posterBtn.Border(1, tk.Border)
					default:
						posterBtn.Border(1, tk.BorderSecondary)
					}
					posterBtn.Children(func() {
						ui.Box(c).Fill().Children(func() {
							if bm := a.resolvePosterBitmap(c, cfg, it.Cover, it.Name); bm != nil {
								ui.Image(c, bm).Fill().Fit(ui.Cover).Role(ui.RoleImage)
							} else {
								ui.Box(c).Fill().Center().Background(tk.FillTertiary).Children(func() {
									ui.Icon(c, lucide.Clapperboard()).FontSize(26).TextColor(tk.TextQuaternary)
								})
							}
							if rating := strings.TrimSpace(it.Rating); rating != "" {
								ui.Box(c).Absolute().Top(6).Right(6).Padding(2, 6).Radius(tk.BorderRadiusXS).
									Background(ui.RGBA(0, 0, 0, 0.68)).Children(func() {
									ui.Text(c, "★ "+rating).FontSize(10).FontWeight(600).TextColor(ui.Hex("#FFD166")).SingleLine()
								})
							}
							if year := strings.TrimSpace(it.ReleaseDate); year != "" {
								if len(year) > 4 {
									year = year[:4]
								}
								ui.Box(c).Absolute().Bottom(6).Left(6).Padding(1, 5).Radius(tk.BorderRadiusXS).
									Background(ui.RGBA(0, 0, 0, 0.62)).Children(func() {
									ui.Text(c, year).FontSize(10).Font("monospace").FontWeight(600).TextColor(ui.Hex("#FFFFFF")).SingleLine()
								})
							}
							if showGroup && it.CategoryName != "" {
								ui.Box(c).Absolute().Bottom(6).Right(6).MaxWidth(90).Clip().Padding(1, 6).Radius(tk.BorderRadiusXS).
									Background(ui.RGBA(0, 0, 0, 0.62)).Children(func() {
									ui.Text(c, it.CategoryName).FontSize(10).FontWeight(500).TextColor(ui.Hex("#FFFFFF")).SingleLine()
								})
							}
						})
					})
					if posterBtn.Clicked() || posterBtn.Shortcut(0, ui.KeyEnter) || posterBtn.Shortcut(0, ui.KeySpace) {
						openSeries()
					}

					titleBtn := ui.ButtonBase(c.Key("series-title")).
						Row().FillWidth().Height(22).Shrink(0).AlignItems(ui.Center).Justify(ui.Start).
						Padding(0, 2).Cursor(ui.CursorPointer)
					titleBtn.Children(func() {
						ui.Text(c, it.Name).FontSize(12.5).FontWeight(600).TextColor(tk.TextHeading).SingleLine().Grow(1).MinWidth(0)
					})
					if titleBtn.Clicked() {
						openSeries()
					}
				})
			})
		}).Grow(1).FillWidth().Padding(14, 18, 20, 18)
	})
	if gv.Changed() && selIdx >= 0 && selIdx < len(items) {
		st.seriesSelected = items[selIdx].SeriesID
	}
	if gv.Submitted() && selIdx >= 0 && selIdx < len(items) {
		a.openSeriesModal(cfg, items[selIdx])
	}
}

func (a *app) playSeriesEpisode(cfgID string, season source.SeriesSeason, epIdx int) {
	if epIdx < 0 || epIdx >= len(season.Episodes) {
		return
	}
	playlist := make([]model.Channel, len(season.Episodes))
	for i, ep := range season.Episodes {
		playlist[i] = ep.Channel
	}
	a.closeSeriesModal()
	a.openChannelInPlayerFromConfig(cfgID, playlist[epIdx], playlist, epIdx)
}

func (a *app) renderSeriesPickerModal(c *ui.Context) {
	st := a.vodSeries()
	if !st.modalOpen {
		return
	}
	cfg := a.findConfigByID(st.modalCfgID)
	if cfg == nil {
		st.modalOpen = false
		return
	}
	tk := lobeTokens(c)
	tr := i18n.Translator(a.settings.language)
	entry := a.seriesInfoCacheEntryFor(cfg, st.modalSeries.SeriesID)
	series := st.modalSeries
	if entry.info != nil {
		series = entry.info.Series
	}

	_, winH := c.Size()
	m := lobeModalKeyed(c, "modal-series-picker", &st.modalOpen, func() {
		modalW := modalClampedWidth(c, 640)
		ui.Column(c).Width(modalW).Gap(12).Children(func() {
			title := strings.TrimSpace(series.Name)
			if title == "" {
				title = tr("剧集详情")
			}
			lobeModalHeader(c, title, entry.loading, "series-modal-close", tr("关闭"), func() {
				a.closeSeriesModal()
			})

			// Metadata hero section: poster + rating/year/genre/cast/plot.
			ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Start).Children(func() {
				ui.Box(c).Size(92, 132).Radius(8).Clip().Shrink(0).Border(1, tk.BorderSecondary).Children(func() {
					if bm := a.resolvePosterBitmap(c, cfg, series.Cover, series.Name); bm != nil {
						ui.Image(c, bm).Fill().Fit(ui.Cover).Role(ui.RoleImage)
					} else {
						ui.Box(c).Fill().Center().Background(tk.FillTertiary).Children(func() {
							ui.Icon(c, lucide.Clapperboard()).FontSize(24).TextColor(tk.TextQuaternary)
						})
					}
				})
				ui.Column(c).Grow(1).MinWidth(0).Gap(6).Children(func() {
					ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
						if series.Rating != "" {
							lobeTag(c, "★ "+series.Rating, display.TagWarning, display.TagFilled)
						}
						if series.ReleaseDate != "" {
							lobeTag(c, series.ReleaseDate, display.TagGray, display.TagFilled)
						}
						if series.Genre != "" {
							lobeTag(c, series.Genre, display.TagInfo, display.TagFilled)
						}
						ui.Box(c).Grow(1)
						if lobeButton(c.Key("series-info-refresh"), tr("刷新剧集"), action.ButtonProps{
							Variant: action.Text,
							Size:    theme.Small,
						}, entry.loading).Shrink(0).Clicked() {
							a.ensureSeriesInfoLoaded(cfg, st.modalSeries, true)
						}
					})
					if series.Cast != "" {
						ui.Text(c, tr("演员：")+series.Cast).FontSize(12).TextColor(tk.TextSecondary)
					}
					if series.Plot != "" {
						ui.Text(c, series.Plot).FontSize(12.5).TextColor(tk.Text).MaxLines(3)
					}
				})
			})

			layout.Divider(c, layout.DividerProps{})

			if entry.loading && !entry.loaded {
				ui.Row(c).FillWidth().Padding(28, 0).Center().Gap(8).Children(func() {
					feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil)
					ui.Text(c, tr("正在加载分集列表...")).FontSize(13).TextColor(tk.TextDescription)
				})
				return
			}
			if entry.err != nil && !entry.loaded {
				ui.Column(c).FillWidth().Padding(24, 0).Center().Gap(10).Children(func() {
					ui.Text(c, tr("加载分集列表失败：")+vodSeriesErrorText(a.settings.language, entry.err)).FontSize(13).TextColor(tk.Error)
					if action.Button(c.Key("series-info-retry"), tr("重试"), action.ButtonProps{
						Variant: action.Primary,
						Size:    theme.Small,
					}).Clicked() {
						a.ensureSeriesInfoLoaded(cfg, st.modalSeries, true)
					}
				})
				return
			}

			var seasons []source.SeriesSeason
			if entry.info != nil {
				seasons = entry.info.Seasons
			}
			if len(seasons) == 0 {
				ui.Row(c).FillWidth().Padding(24, 0).Center().Children(func() {
					ui.Text(c, tr("暂无可播放剧集")).FontSize(13.5).TextColor(tk.TextDescription)
				})
				return
			}

			if st.modalSeasonIdx < 0 || st.modalSeasonIdx >= len(seasons) {
				st.modalSeasonIdx = 0
			}

			// Season tabs.
			ui.ScrollHorizontal(c.Key("series-seasons-scroll")).FillWidth().Shrink(0).Children(func() {
				ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
					for i, s := range seasons {
						label := strings.TrimSpace(s.Name)
						if label == "" {
							label = fmt.Sprintf(tr("第 %d 季"), s.SeasonNumber)
						}
						variant := action.Filled
						if i == st.modalSeasonIdx {
							variant = action.Primary
						}
						if action.Button(c.Key(fmt.Sprintf("series-season-%d", s.SeasonNumber)), label, action.ButtonProps{
							Variant: variant,
							Size:    theme.Small,
						}).Shrink(0).Clicked() {
							st.modalSeasonIdx = i
						}
					}
				})
			})

			activeSeason := seasons[st.modalSeasonIdx]

			// Scope the scroll position to the series and season.
			scope := struct {
				cfgID, seriesID string
				season          int
			}{cfg.ID, st.modalSeries.SeriesID, activeSeason.SeasonNumber}
			episodes := activeSeason.Episodes
			listHost := ui.Column(c.Key(scope)).FillWidth()
			listState := ui.Local(listHost, "episode-list", func() ui.ListState { return ui.ListState{} })
			listHost.Children(func() {
				height := min(float32(len(episodes))*60, max(120, min(300, winH-300)))
				ui.List(c.Key("series-episodes-scroll"), listState, len(episodes)).FillWidth().Height(height).Gap(4).
					ItemKey(func(i int) any {
						ep := episodes[i]
						if ep.ID != "" {
							return struct {
								id    string
								index int
							}{ep.ID, i}
						}
						return fmt.Sprintf("s%d-e%d-%d", ep.Season, ep.EpisodeNum, i)
					}).Rows(func(listRow ui.ListRow) {
					epIdx := listRow.Index
					ep := episodes[epIdx]
					row := ui.ButtonBase(c.Key("play")).
						Row().FillWidth().Padding(9, 12).Radius(tk.BorderRadius).
						AlignItems(ui.Center).Justify(ui.Start).Gap(10).
						Cursor(ui.CursorPointer).Label(tr("播放") + " " + ep.Title)
					switch {
					case row.Pressed():
						row.Background(tk.Fill)
					case row.Hovered():
						row.Background(tk.FillSecondary)
					default:
						row.Background(tk.FillQuaternary)
					}
					row.Children(func() {
						ui.Box(c).Padding(2, 7).Radius(tk.BorderRadiusXS).Background(tk.FillTertiary).Shrink(0).Children(func() {
							ui.Text(c, fmt.Sprintf("E%02d", ep.EpisodeNum)).FontSize(11).Font("monospace").FontWeight(600).TextColor(tk.PrimaryText).SingleLine()
						})
						ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
							epTitle := strings.TrimSpace(ep.Title)
							if epTitle == "" {
								epTitle = fmt.Sprintf(tr("第 %d 集"), ep.EpisodeNum)
							}
							ui.Text(c, epTitle).FontSize(13).FontWeight(500).TextColor(tk.TextHeading).SingleLine()
							if ep.Plot != "" && ep.Plot != series.Plot {
								ui.Text(c, ep.Plot).FontSize(11.5).TextColor(tk.TextDescription).SingleLine()
							}
						})
						if ep.Duration != "" {
							ui.Text(c, ep.Duration).FontSize(11).Font("monospace").TextColor(tk.TextDescription).Shrink(0).SingleLine()
						}
						ui.Icon(c, lucide.Play()).FontSize(13).TextColor(tk.TextSecondary).Shrink(0)
					})
					if row.Clicked() {
						a.playSeriesEpisode(cfg.ID, activeSeason, epIdx)
					}
				})
			})
		})
	})
	if dismissedByFreshInput(c, m, &st.modalOpen) {
		a.closeSeriesModal()
	}
}
