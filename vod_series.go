package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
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

type mediaCatalogCacheEntry[T any] struct {
	configRev  uint64
	loaded     bool
	loading    bool
	err        error
	items      []T
	cats       []string
	incomplete bool
	totalCount int
	gen        uint64
	catalog    mediaCatalogView[T]
}

type (
	vodCatalogCacheEntry    = mediaCatalogCacheEntry[model.Channel]
	seriesCatalogCacheEntry = mediaCatalogCacheEntry[source.SeriesItem]
)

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

	vodSelectedID  string
	seriesSelected string

	modalOpen      bool
	modalCfgID     string
	modalSeries    source.SeriesItem
	modalSeasonIdx int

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

func (st *vodSeriesAppState) cancelRequestsExcept(keepSlots map[string]struct{}) {
	st.cancelMu.Lock()
	var toCancel []context.CancelFunc
	for slot, req := range st.cancels {
		if _, keep := keepSlots[slot]; keep {
			continue
		}
		toCancel = append(toCancel, req.cancel)
		delete(st.cancels, slot)
	}
	if len(st.cancels) == 0 {
		st.cancels = nil
	}
	st.cancelMu.Unlock()
	for _, cancel := range toCancel {
		cancel()
	}
}

func (st *vodSeriesAppState) clearCaches() {
	st.cancelAllRequests()
	clear(st.vodByCfg)
	clear(st.seriesByCfg)
	clear(st.seriesInfoByKey)
}

func trimCacheMapExcept[V any](m map[string]V, keepKey string) {
	for k := range m {
		if k != keepKey {
			delete(m, k)
		}
	}
}

func (st *vodSeriesAppState) trimCaches(keepVODCfgID, keepSeriesCfgID, keepInfoKey string) {
	if keepVODCfgID == "" && keepSeriesCfgID == "" && keepInfoKey == "" {
		st.clearCaches()
		return
	}
	keepSlots := make(map[string]struct{}, 3)
	keepMedia := func(id, prefix string, active bool) string {
		if id != "" && active {
			keepSlots[prefix+id] = struct{}{}
			return id
		}
		return ""
	}
	vEntry, sEntry, iEntry := st.vodByCfg[keepVODCfgID], st.seriesByCfg[keepSeriesCfgID], st.seriesInfoByKey[keepInfoKey]
	keepVODCfgID = keepMedia(keepVODCfgID, "vod:", vEntry != nil && (vEntry.loaded || vEntry.loading || vEntry.err != nil))
	keepSeriesCfgID = keepMedia(keepSeriesCfgID, "series:", sEntry != nil && (sEntry.loaded || sEntry.loading || sEntry.err != nil))
	keepInfoKey = keepMedia(keepInfoKey, "info:", iEntry != nil && (iEntry.loaded || iEntry.loading || iEntry.err != nil))
	if len(keepSlots) == 0 {
		st.clearCaches()
		return
	}
	st.cancelRequestsExcept(keepSlots)
	trimCacheMapExcept(st.vodByCfg, keepVODCfgID)
	trimCacheMapExcept(st.seriesByCfg, keepSeriesCfgID)
	trimCacheMapExcept(st.seriesInfoByKey, keepInfoKey)
}

func windowReadyAndVisible(win *mygo.Window) bool {
	if win == nil || win.IsDestroyed() {
		return false
	}
	return !mygo.App.IsReady() || win.IsVisible()
}

func (a *app) mainWindowAvailableForVODSeries() bool {
	if a == nil {
		return false
	}
	if v, ok := windowManagers.Load(a); ok {
		if m, _ := v.(*windowManager); m != nil {
			if m.trayMainHidden.Load() {
				return false
			}
			if m.trayMainStateFn != nil {
				visible, _ := m.trayMainStateFn()
				return visible
			}
			m.mu.Lock()
			win := m.mainWin
			m.mu.Unlock()
			return windowReadyAndVisible(win)
		}
	}
	a.dispatchMu.RLock()
	mainWinFn := a.mainWinFn
	a.dispatchMu.RUnlock()
	return mainWinFn == nil || windowReadyAndVisible(mainWinFn())
}

func (a *app) trimVODSeriesCaches() {
	if a == nil {
		return
	}
	v, ok := vodSeriesStateByApp.Load(a)
	if !ok {
		return
	}
	st := v.(*vodSeriesAppState)

	var keepVODCfgID, keepSeriesCfgID, keepInfoKey string
	if a.mainWindowAvailableForVODSeries() {
		if a.activeTab == "home" {
			if cfg := a.findConfigByID(a.activeConfigID); cfg != nil && !cfg.Archive && a.configSupportsVODSeries(cfg) {
				switch st.activeTab {
				case homeModeVOD:
					keepVODCfgID = cfg.ID
				case homeModeSeries:
					keepSeriesCfgID = cfg.ID
				}
			}
		}
		if st.modalOpen && st.modalCfgID != "" && st.modalSeries.SeriesID != "" {
			if modalCfg := a.findConfigByID(st.modalCfgID); modalCfg != nil && !modalCfg.Archive && a.configSupportsVODSeries(modalCfg) {
				keepInfoKey = seriesInfoCacheKey(st.modalCfgID, st.modalSeries.SeriesID)
			}
		}
	}
	st.trimCaches(keepVODCfgID, keepSeriesCfgID, keepInfoKey)
	a.publishUI(changeCatalog)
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
	a.publishUI(changeCatalog)
}

func stalkerMediaParamsForChannel(activeCh model.Channel) (mediaType, seriesEp string) {
	if activeCh == nil {
		return "", ""
	}
	mediaType = strings.ToLower(strings.TrimSpace(activeCh[model.KeyStalkerMediaType]))
	if mediaType != "vod" && mediaType != "series" {
		mediaType = ""
	}
	return mediaType, strings.TrimSpace(activeCh[model.KeyStalkerSeries])
}

func (a *app) configSupportsVODSeries(cfg *model.Config) bool {
	return cfg != nil && (cfg.Type == model.ConfigTypeXtream || cfg.Type == model.ConfigTypeStalker)
}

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

func (a *app) resetSeriesModal() {
	st := a.vodSeries()
	st.modalOpen = false
	st.modalCfgID = ""
	st.modalSeries = source.SeriesItem{}
	st.modalSeasonIdx = 0
}

func abortLoadingMediaEntries[T any](m map[string]*mediaCatalogCacheEntry[T]) {
	for _, entry := range m {
		if entry.loading {
			entry.loading = false
			entry.gen++
		}
	}
}

func (a *app) resetVODSeriesOnConfigSwitch() {
	st := a.vodSeries()
	st.cancelAllRequests()
	abortLoadingMediaEntries(st.vodByCfg)
	abortLoadingMediaEntries(st.seriesByCfg)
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
	a.publishUI(changeCatalog | changeModal)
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
		a.publishUI(changeCatalog | changeModal)
	}
}

func (a *app) shutdownVODSeries() {
	if v, ok := vodSeriesStateByApp.LoadAndDelete(a); ok {
		if st, ok := v.(*vodSeriesAppState); ok && st != nil {
			st.cancelAllRequests()
		}
	}
}

func mediaCacheEntryFor[T any](st *vodSeriesAppState, byCfg *map[string]*mediaCatalogCacheEntry[T], slotPrefix string, cfgID string, rev uint64) *mediaCatalogCacheEntry[T] {
	if *byCfg == nil {
		*byCfg = make(map[string]*mediaCatalogCacheEntry[T])
	}
	entry, ok := (*byCfg)[cfgID]
	if !ok {
		entry = &mediaCatalogCacheEntry[T]{configRev: rev}
		(*byCfg)[cfgID] = entry
		return entry
	}
	if entry.configRev != rev {
		st.registerCancel(slotPrefix+cfgID, nil)
		*entry = mediaCatalogCacheEntry[T]{configRev: rev, gen: entry.gen + 1}
	}
	return entry
}

func (a *app) vodCacheEntryFor(cfg *model.Config) *vodCatalogCacheEntry {
	st := a.vodSeries()
	return mediaCacheEntryFor(st, &st.vodByCfg, "vod:", cfg.ID, a.configRevs[cfg.ID])
}

func (a *app) seriesCacheEntryFor(cfg *model.Config) *seriesCatalogCacheEntry {
	st := a.vodSeries()
	return mediaCacheEntryFor(st, &st.seriesByCfg, "series:", cfg.ID, a.configRevs[cfg.ID])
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
		*entry = seriesInfoCacheEntry{insertOrder: entry.insertOrder, configRev: rev, gen: entry.gen + 1}
	}
	return entry
}

func (a *app) setHomeMediaMode(cfg *model.Config, mode int) {
	if !a.configSupportsVODSeries(cfg) || mode < homeModeLive || mode > homeModeSeries {
		mode = homeModeLive
	}
	st := a.vodSeries()
	st.activeTab = mode
	if st.lastTab != mode {
		st.lastTab = mode
		a.selectedFilter = ""
		st.vodSelectedID = ""
		st.seriesSelected = ""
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
	a.publishUI(changeCatalog)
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
	st := a.vodSeries()
	switch st.activeTab {
	case homeModeVOD:
		return st.vodByCfg[cfg.ID] != nil && st.vodByCfg[cfg.ID].loading
	case homeModeSeries:
		return st.seriesByCfg[cfg.ID] != nil && st.seriesByCfg[cfg.ID].loading
	}
	return false
}

func stalkerSessionSnapshot(meta map[string]string) (endpoint, token string) {
	return strings.TrimSpace(meta["endpoint"]), strings.TrimSpace(meta["token"])
}

type stalkerCatalogSnapshot struct {
	origin model.Config
}

func captureStalkerCatalogSnapshot(cfg *model.Config) stalkerCatalogSnapshot {
	if cfg == nil || cfg.Type != model.ConfigTypeStalker {
		return stalkerCatalogSnapshot{}
	}
	return stalkerCatalogSnapshot{origin: cloneConfigMetadataSnapshot(cfg)}
}

func (s stalkerCatalogSnapshot) valid() bool {
	return s.origin.ID != "" && s.origin.Type == model.ConfigTypeStalker
}

func (s stalkerCatalogSnapshot) matches(cfg *model.Config) bool {
	return s.valid() && cfg != nil && cfg.Type == model.ConfigTypeStalker && !cfg.Archive &&
		cfg.Rev == s.origin.Rev && sameStalkerConnection(cfg, &s.origin)
}

func sameStalkerConnection(a, b *model.Config) bool {
	return a != nil && b != nil &&
		a.Type == b.Type &&
		a.RemoteURL == b.RemoteURL &&
		a.Username == b.Username &&
		a.Password == b.Password &&
		strings.TrimSpace(a.ProxyID) == strings.TrimSpace(b.ProxyID) &&
		a.DirectProxy() == b.DirectProxy() &&
		maps.Equal(a.Headers, b.Headers) &&
		maps.Equal(a.MetaData, b.MetaData)
}

func (a *app) persistRefreshedStalkerSession(cfgID string, snap stalkerCatalogSnapshot, refreshed map[string]string) {
	if a.isShuttingDown() || !snap.valid() {
		return
	}
	endpoint, token := stalkerSessionSnapshot(refreshed)
	if endpoint == "" && token == "" {
		return
	}
	cur := a.findConfigByID(cfgID)
	if cur == nil || cur.Type != model.ConfigTypeStalker || cur.Archive || a.editConfigSaveInFlightFor(cfgID) || !snap.matches(cur) {
		return
	}
	prevEndpoint, prevToken := stalkerSessionSnapshot(snap.origin.MetaData)
	nextEndpoint, nextToken := cmp.Or(endpoint, prevEndpoint), cmp.Or(token, prevToken)
	if nextEndpoint == prevEndpoint && nextToken == prevToken {
		return
	}
	meta := maps.Clone(cur.MetaData)
	if meta == nil {
		meta = make(map[string]string, 2)
	}
	meta["endpoint"] = nextEndpoint
	meta["token"] = nextToken
	if a.store == nil {
		cur.MetaData = meta
		return
	}
	finish, err := a.beginUIStoreWrite("")
	if err != nil {
		return
	}
	defer finish()
	stored, err := a.store.GetConfigMetadata(cfgID)
	if err != nil || !snap.matches(stored) {
		return
	}
	cp := *cur
	cp.MetaData = meta
	if a.testBeforeStoreWrite != nil {
		a.testBeforeStoreWrite()
	}
	newRev, err := a.store.UpdateConfigMetadataCheckedRev(&cp, &snap.origin)
	if err != nil {
		return
	}
	cur.MetaData = cp.MetaData
	cur.Rev = newRev
}

func runVODSeriesFetch[E any, R any](
	a *app,
	cfg *model.Config,
	slot string,
	entry *E,
	genPtr *uint64,
	loadingPtr, loadedPtr *bool,
	errPtr *error,
	lookup func(*vodSeriesAppState) *E,
	fetch func(context.Context, *http.Client, *model.Config) (R, error),
	apply func(*E, R),
) {
	st := a.vodSeries()
	client, err := a.httpClientForConfig(cfg)
	if err != nil {
		*genPtr++
		st.registerCancel(slot, nil)
		*loadingPtr = false
		*errPtr = errVODProxySetup
		if *loadedPtr {
			a.setNoticeFor(winScopeMain, vodSeriesErrorText(a.settings.language, *errPtr), true)
		}
		a.publishUI(changeCatalog)
		return
	}
	*genPtr++
	gen := *genPtr
	epoch := a.storeEpoch.Load()
	*loadingPtr = true
	*errPtr = nil
	a.publishUI(changeCatalog)

	cfgSnap := a.withEffectiveRequestHeaders(cfg)
	cfgID := cfgSnap.ID
	stalkerSnap := captureStalkerCatalogSnapshot(cfg)
	ctx, cancel := context.WithCancel(a.baseContext())
	token := st.registerCancel(slot, cancel)

	go func() {
		defer st.finishRequest(slot, token)
		res, fetchErr := fetch(ctx, client, cfgSnap)
		a.dispatchUI(changeCatalog, func() {
			if a.isShuttingDown() || a.storeEpoch.Load() != epoch {
				return
			}
			cur := lookup(st)
			if cur != entry || *genPtr != gen {
				return
			}
			*loadingPtr = false
			if fetchErr != nil {
				*errPtr = fetchErr
				if *loadedPtr {
					a.setNoticeFor(winScopeMain, vodSeriesErrorText(a.settings.language, fetchErr), true)
				}
				return
			}
			if cfgSnap.Type == model.ConfigTypeStalker {
				a.persistRefreshedStalkerSession(cfgID, stalkerSnap, cfgSnap.MetaData)
			}
			*loadedPtr = true
			*errPtr = nil
			apply(cur, res)
		})
	}()
}

type mediaCatalogFetchResult[T any] struct {
	items      []T
	cats       []string
	incomplete bool
	totalCount int
}

func ensureMediaCatalogLoaded[T any](
	a *app,
	cfg *model.Config,
	force bool,
	slotPrefix string,
	getMap func(*vodSeriesAppState) map[string]*mediaCatalogCacheEntry[T],
	entryFor func(*model.Config) *mediaCatalogCacheEntry[T],
	fetch func(context.Context, *http.Client, *model.Config) (mediaCatalogFetchResult[T], error),
) {
	if !a.configSupportsVODSeries(cfg) || a.isShuttingDown() {
		return
	}
	entry := entryFor(cfg)
	if !force && (entry.loaded || entry.loading) {
		return
	}
	cfgID := cfg.ID
	runVODSeriesFetch(a, cfg, slotPrefix+cfgID, entry, &entry.gen, &entry.loading, &entry.loaded, &entry.err,
		func(st *vodSeriesAppState) *mediaCatalogCacheEntry[T] { return getMap(st)[cfgID] },
		fetch,
		func(cur *mediaCatalogCacheEntry[T], r mediaCatalogFetchResult[T]) {
			cur.gen++
			cur.items, cur.cats = r.items, r.cats
			cur.incomplete, cur.totalCount = r.incomplete, r.totalCount
		})
}

func (a *app) ensureVODLoaded(cfg *model.Config, force bool) {
	ensureMediaCatalogLoaded(a, cfg, force, "vod:", func(st *vodSeriesAppState) map[string]*vodCatalogCacheEntry { return st.vodByCfg },
		a.vodCacheEntryFor, func(ctx context.Context, client *http.Client, cfgSnap *model.Config) (mediaCatalogFetchResult[model.Channel], error) {
			fetch := source.FetchXtreamVOD
			if cfgSnap.Type == model.ConfigTypeStalker {
				fetch = source.FetchStalkerVOD
			} else if cfgSnap.Type != model.ConfigTypeXtream {
				return mediaCatalogFetchResult[model.Channel]{}, nil
			}
			res, err := fetch(ctx, client, cfgSnap)
			if err != nil || res == nil {
				return mediaCatalogFetchResult[model.Channel]{}, err
			}
			return mediaCatalogFetchResult[model.Channel]{
				items:      res.Items,
				cats:       res.Categories,
				incomplete: res.Incomplete,
				totalCount: res.TotalCount,
			}, nil
		})
}

func (a *app) ensureSeriesLoaded(cfg *model.Config, force bool) {
	ensureMediaCatalogLoaded(a, cfg, force, "series:", func(st *vodSeriesAppState) map[string]*seriesCatalogCacheEntry { return st.seriesByCfg },
		a.seriesCacheEntryFor, func(ctx context.Context, client *http.Client, cfgSnap *model.Config) (mediaCatalogFetchResult[source.SeriesItem], error) {
			fetch := source.FetchXtreamSeries
			if cfgSnap.Type == model.ConfigTypeStalker {
				fetch = source.FetchStalkerSeries
			} else if cfgSnap.Type != model.ConfigTypeXtream {
				return mediaCatalogFetchResult[source.SeriesItem]{}, nil
			}
			res, err := fetch(ctx, client, cfgSnap)
			if err != nil || res == nil {
				return mediaCatalogFetchResult[source.SeriesItem]{}, err
			}
			return mediaCatalogFetchResult[source.SeriesItem]{
				items:      res.Items,
				cats:       res.Categories,
				incomplete: res.Incomplete,
				totalCount: res.TotalCount,
			}, nil
		})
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
	a.publishUI(changeModal)
}

func (a *app) closeSeriesModal() {
	a.resetSeriesModal()
	a.publishUI(changeModal)
}

func (a *app) ensureSeriesInfoLoaded(cfg *model.Config, item source.SeriesItem, force bool) {
	if !a.configSupportsVODSeries(cfg) || strings.TrimSpace(item.SeriesID) == "" || a.isShuttingDown() {
		return
	}
	entry := a.seriesInfoCacheEntryFor(cfg, item.SeriesID)
	if !force && (entry.loaded || entry.loading) {
		return
	}
	cacheKey := seriesInfoCacheKey(cfg.ID, item.SeriesID)
	cfgID, itemSnap := cfg.ID, item
	runVODSeriesFetch(a, cfg, "info:"+cacheKey, entry, &entry.gen, &entry.loading, &entry.loaded, &entry.err,
		func(st *vodSeriesAppState) *seriesInfoCacheEntry { return st.seriesInfoByKey[cacheKey] },
		func(ctx context.Context, client *http.Client, cfgSnap *model.Config) (*source.SeriesInfoResult, error) {
			switch cfgSnap.Type {
			case model.ConfigTypeXtream:
				return source.FetchXtreamSeriesInfo(ctx, client, cfgSnap, itemSnap.SeriesID)
			case model.ConfigTypeStalker:
				return source.FetchStalkerSeriesInfo(ctx, client, cfgSnap, itemSnap)
			default:
				return nil, nil
			}
		},
		func(cur *seriesInfoCacheEntry, res *source.SeriesInfoResult) {
			if res != nil {
				sr := &res.Series
				sr.Name = cmp.Or(sr.Name, itemSnap.Name)
				sr.Cover = cmp.Or(sr.Cover, itemSnap.Cover)
				sr.Plot = cmp.Or(sr.Plot, itemSnap.Plot)
				sr.Cast = cmp.Or(sr.Cast, itemSnap.Cast)
				sr.Genre = cmp.Or(sr.Genre, itemSnap.Genre)
				sr.ReleaseDate = cmp.Or(sr.ReleaseDate, itemSnap.ReleaseDate)
				sr.Rating = cmp.Or(sr.Rating, itemSnap.Rating)
				sr.CategoryName = cmp.Or(sr.CategoryName, itemSnap.CategoryName)
			}
			cur.info = res
			if vs := a.vodSeries(); vs.modalOpen && vs.modalCfgID == cfgID && vs.modalSeries.SeriesID == itemSnap.SeriesID {
				if res != nil && vs.modalSeasonIdx >= len(res.Seasons) {
					vs.modalSeasonIdx = 0
				}
			}
		})
}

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

func describeMediaCatalogItem[T any](item T) mediaCatalogSearchRow {
	switch v := any(item).(type) {
	case model.Channel:
		return mediaCatalogSearchRow{id: v.EntryID(), category: v.Group(), fields: [5]string{v.Name(), v.Group(), v[model.KeyVODYear]}}
	case source.SeriesItem:
		return mediaCatalogSearchRow{id: v.SeriesID, category: v.CategoryName, fields: [5]string{v.Name, v.CategoryName, v.Genre, v.Cast, v.ReleaseDate}}
	default:
		return mediaCatalogSearchRow{}
	}
}

func (entry *mediaCatalogCacheEntry[T]) catalogView() *mediaCatalogView[T] {
	entry.catalog.prepare(entry.gen, entry.items, entry.cats, describeMediaCatalogItem[T])
	return &entry.catalog
}

func (a *app) effectiveHomeToolbarFilterStats(cfg *model.Config) toolbarFilterStats {
	if a.isVODOrSeriesMode(cfg) && a.mainWindowAvailableForVODSeries() && a.activeTab == "home" {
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

type mediaCatalogData[T any] struct {
	rev      uint64
	status   pagesChannelsStatus
	items    []T
	identity string
	emptyKey string
	errMsg   string
}

type (
	vodCatalogData    = mediaCatalogData[model.Channel]
	seriesCatalogData = mediaCatalogData[source.SeriesItem]
)

type mediaCatalogStrings struct {
	prefix        string
	errPrefix     string
	emptyAllKey   string
	emptyCatKey   string
	emptyMatchKey string
}

func buildMediaCatalogData[T any](a *app, cfg *model.Config, entry *mediaCatalogCacheEntry[T], copySpec mediaCatalogStrings) mediaCatalogData[T] {
	d := mediaCatalogData[T]{status: pagesChannelsReady, emptyKey: copySpec.emptyAllKey}
	switch {
	case entry.loading && !entry.loaded:
		d.status = pagesChannelsLoading
	case entry.err != nil && !entry.loaded:
		d.status = pagesChannelsLoadError
		d.errMsg = copySpec.errPrefix + vodSeriesErrorText(a.settings.language, entry.err)
	case !entry.loaded:
		d.status = pagesChannelsLoading
	default:
		view := entry.catalogView()
		a.selectedFilter = mediaCatalogFilter(view.stats, a.selectedFilter)
		d.items = view.project(entry.items, a.selectedFilter, a.searchQuery).items
		d.identity = strings.Join([]string{copySpec.prefix, cfg.ID, a.selectedFilter, a.searchQuery}, "\x00")
		if len(d.items) == 0 {
			switch {
			case len(entry.items) == 0:
				d.emptyKey = copySpec.emptyAllKey
			case a.selectedFilter != "" && strings.TrimSpace(a.searchQuery) == "":
				d.emptyKey = copySpec.emptyCatKey
			default:
				d.emptyKey = copySpec.emptyMatchKey
			}
		}
	}
	return d
}

func (a *app) buildVODCatalogData(cfg *model.Config) vodCatalogData {
	return buildMediaCatalogData(a, cfg, a.vodCacheEntryFor(cfg), mediaCatalogStrings{
		prefix:        "vod",
		errPrefix:     a.locText("加载点播列表失败："),
		emptyAllKey:   "当前配置暂无点播内容",
		emptyCatKey:   "当前分类暂无点播",
		emptyMatchKey: "暂无匹配点播",
	})
}

func (a *app) buildSeriesCatalogData(cfg *model.Config) seriesCatalogData {
	return buildMediaCatalogData(a, cfg, a.seriesCacheEntryFor(cfg), mediaCatalogStrings{
		prefix:        "series",
		errPrefix:     a.locText("加载剧集列表失败："),
		emptyAllKey:   "当前配置暂无剧集内容",
		emptyCatKey:   "当前分类暂无剧集",
		emptyMatchKey: "暂无匹配剧集",
	})
}

func (a *app) resolvePosterBitmap(cfg *model.Config, posterURL, title string) *ui.Bitmap {
	posterURL = strings.TrimSpace(posterURL)
	if posterURL == "" || !a.isLiveUI() {
		return nil
	}
	scheme, _, ok := strings.Cut(posterURL, "://")
	if !ok || (!strings.EqualFold(scheme, "http") && !strings.EqualFold(scheme, "https")) {
		return nil
	}
	return a.getRemoteLogoBitmap(cfg, model.Channel{
		model.KeyName:    title,
		model.KeyTvgLogo: posterURL,
	}, posterURL)
}

func renderModeBarCatalogActions[T any](a *app, tr func(string) func() string, entry *mediaCatalogCacheEntry[T], refreshTip func() string, onRefresh func()) {
	if entry.loaded {
		view := entry.catalogView()
		count := len(view.project(entry.items, mediaCatalogFilter(view.stats, a.selectedFilter), a.searchQuery).items)
		ui.Text(func() string { return fmt.Sprintf(tr("共 %d 部")(), count) }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(s.FontSize(12), s.TextColor(tk.TextDescription))
		}), s.SingleLine(true), s.NoShrink(true))
		if entry.incomplete {
			loadedCount := len(entry.items)
			lobeTag(func() string {
				return fmt.Sprintf(tr("仅展示前 %d 项（服务器返回内容过多，已截断）")(), loadedCount)
			}, display.TagWarning, display.TagFilled).Style(s.NoShrink(true))
		}
	}
	lobeButton(tr("刷新"), action.ButtonProps{Variant: action.Default, Size: theme.Small}, func() bool {
		return entry.loading
	}).Style(s.NoShrink(true)).Tooltip(refreshTip).OnClick(onRefresh)
}

func (a *app) mountVODSeriesModeBar(w *windowSignals, cfg *model.Config, mode *ui.Signal[int]) {
	tr := trFunc(w)
	rev := ui.NewSignal[uint64](0)
	a.watchWindowUI(w, changeCatalog|changeNavigation, func() {
		rev.Update(func(v uint64) uint64 { return v + 1 })
	})
	ui.Watch(mode.Get, func(v, prev int) {
		if v < homeModeLive || v > homeModeSeries {
			mode.Set(homeModeLive)
			return
		}
		if v != prev && v != a.vodSeries().activeTab {
			a.setHomeMediaMode(cfg, v)
		}
	})
	ui.Watch(mode.Get, func(v, _ int) {
		if !a.mainWindowAvailableForVODSeries() || a.activeTab != "home" || a.activeConfigID != cfg.ID {
			return
		}
		switch v {
		case homeModeVOD:
			a.ensureVODLoaded(cfg, false)
		case homeModeSeries:
			a.ensureSeriesLoaded(cfg, false)
		}
	})
	ui.Row().Style(
		s.Width(s.Fill), s.Height(42), s.NoShrink(true), s.Padding(0, 16),
		s.Align(s.Center), s.Gap(10),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }),
	).Children(func() {
		action.Segmented(mode, []string{"直播", "点播", "剧集"}, action.SegmentedProps{
			Variant: action.SegmentedFilled,
			Size:    theme.Small,
			LabelAt: func(i int) string {
				switch i {
				case homeModeVOD:
					return tr("点播")()
				case homeModeSeries:
					return tr("剧集")()
				default:
					return tr("直播")()
				}
			},
		}).Label(tr("点播/剧集模式"))
		ui.Spacer()
		ui.Dynamic(func() {
			_ = rev.Get()
			if !a.mainWindowAvailableForVODSeries() || a.activeTab != "home" || a.activeConfigID != cfg.ID {
				return
			}
			switch mode.Get() {
			case homeModeVOD:
				renderModeBarCatalogActions(a, tr, a.vodCacheEntryFor(cfg), tr("刷新点播列表"), func() { a.ensureVODLoaded(cfg, true) })
			case homeModeSeries:
				renderModeBarCatalogActions(a, tr, a.seriesCacheEntryFor(cfg), tr("刷新剧集列表"), func() { a.ensureSeriesLoaded(cfg, true) })
			}
		})
	})
	layout.Divider(layout.DividerProps{})
}

func (a *app) mountVODSeriesCategoryPills(w *windowSignals, tr func(string) func() string, prefix string, stats func() toolbarFilterStats, rev *ui.Signal[uint64]) {
	ui.Dynamic(func() {
		if rev != nil {
			_ = rev.Get()
		}
		statsNow := stats()
		if len(statsNow.opts) <= 1 {
			return
		}
		a.selectedFilter = mediaCatalogFilter(statsNow, a.selectedFilter)
		const maxCategoryPills = 48
		cats := statsNow.opts[1:min(len(statsNow.opts), 1+maxCategoryPills)]
		ui.Row().Style(
			s.Width(s.Fill), s.Height(40), s.NoShrink(true), s.Padding(0, 16), s.Align(s.Center),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }),
		).Children(func() {
			ui.ScrollView().Style(s.Grow(1), s.Direction(s.Horizontal), s.Overflow(s.ScrollX)).Children(func() {
				ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
					selected := a.selectedFilter
					renderPill := func(label func() string, val string) {
						variant := action.Filled
						if selected == val {
							variant = action.Primary
						}
						action.Button(label, action.ButtonProps{Variant: variant, Size: theme.Small}).Style(s.NoShrink(true)).OnClick(func() {
							a.selectedFilter = val
							a.publishUI(changeCatalog)
						})
					}
					renderPill(tr("全部分类"), "")
					selectedShown := false
					for _, cat := range cats {
						v := cat.value
						renderPill(func() string { return v }, v)
						selectedShown = selectedShown || v == selected
					}
					if selected != "" && !selectedShown {
						renderPill(func() string { return selected }, selected)
					}
				})
			})
		})
		layout.Divider(layout.DividerProps{})
	})
}

const vodPosterCardMaxWidth = float32(256-4-22-6) * 2.0 / 3.0

func renderPosterImageOrIcon(poster *ui.Memo[*ui.Bitmap], fallbackIcon *ui.SVG, iconSize float32) {
	ui.Show(func() bool { return poster.Get() != nil }, func() {
		ui.Image(func() ui.ImageSource { return poster.Get() }).Fit(ui.Cover).Style(s.Width(s.Fill), s.Height(s.Fill))
	}, func() {
		ui.Box().Style(
			s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillTertiary) }),
		).Children(func() {
			ui.Icon(fallbackIcon).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(iconSize), s.TextColor(tk.TextQuaternary))
			}))
		})
	})
}

type mediaCatalogPageSpec[T any] struct {
	prefix       string
	selectedPtr  *string
	loadingLabel func() string
	fallbackIcon *ui.SVG
	entryFor     func(*model.Config) *mediaCatalogCacheEntry[T]
	ensureLoaded func(*model.Config, bool)
	buildData    func(*model.Config) mediaCatalogData[T]
	itemID       func(T) string
	itemName     func(T) string
	itemLogo     func(T) string
	itemRating   func(T) string
	itemYear     func(T) string
	itemGroup    func(T) string
	showGroup    func(T) bool
	posterLabel  func(T) func() string
	openItem     func(T, []T)
	buildMenu    func(*ui.Menu, T, func())
	favorited    func(T) func() bool
}

func mountMediaCatalogPage[T any](a *app, w *windowSignals, cfg *model.Config, cards *ui.Signal[uint64], tr func(string) func() string, spec mediaCatalogPageSpec[T]) {
	data := ui.NewSignalFunc(mediaCatalogData[T]{}, func(x, y mediaCatalogData[T]) bool { return x.rev == y.rev })
	rev := ui.NewSignal[uint64](0)
	selected := ui.NewSignal(*spec.selectedPtr)
	lastSel := *spec.selectedPtr
	ui.Watch(selected.Get, func(v, _ string) {
		lastSel = v
		*spec.selectedPtr = v
	})
	apply := func() {
		if selected.Peek() != lastSel {
			lastSel = selected.Peek()
		} else if *spec.selectedPtr != lastSel {
			lastSel = *spec.selectedPtr
			selected.Set(*spec.selectedPtr)
		}
		if !a.mainWindowAvailableForVODSeries() || a.activeTab != "home" {
			data.Set(mediaCatalogData[T]{status: pagesChannelsLoading, rev: rev.Peek() + 1})
			rev.Update(func(v uint64) uint64 { return v + 1 })
			return
		}
		if entry := spec.entryFor(cfg); !entry.loaded && !entry.loading && entry.err == nil {
			spec.ensureLoaded(cfg, false)
		}
		d := spec.buildData(cfg)
		d.rev = rev.Peek() + 1
		rev.Update(func(v uint64) uint64 { return v + 1 })
		data.Set(d)
		pagesSyncSignal(w.catalog.selectedFilter, a.selectedFilter)
	}
	a.watchWindowUI(w, changeCatalog|changeNavigation|changeSettings, apply)

	ui.Show(func() bool { return data.Get().status == pagesChannelsLoading }, func() {
		a.emptyCentered(func() {
			feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil)
			ui.Text(spec.loadingLabel).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(13), s.TextColor(tk.TextDescription))
			}))
		})
	})
	ui.Show(func() bool { return data.Get().status == pagesChannelsLoadError }, func() {
		a.emptyCentered(func() {
			ui.Text(func() string { return data.Get().errMsg }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.FontSize(13.5), s.TextColor(tk.Error))
			}))
			action.Button(tr("重试"), action.ButtonProps{Variant: action.Primary, Size: theme.Small}).OnClick(func() {
				spec.ensureLoaded(cfg, true)
			})
		})
	})
	ui.Show(func() bool { return data.Get().status == pagesChannelsReady }, func() {
		a.mountVODSeriesCategoryPills(w, tr, spec.prefix, func() toolbarFilterStats {
			if !a.mainWindowAvailableForVODSeries() || a.activeTab != "home" {
				return toolbarFilterStats{}
			}
			return spec.entryFor(cfg).catalogView().stats
		}, rev)
		ui.Show(func() bool { return len(data.Get().items) == 0 }, func() {
			a.emptyCentered(func() {
				ui.Text(func() string { return tr(data.Get().emptyKey)() }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(s.FontSize(14.5), s.FontWeight(600), s.TextColor(tk.TextHeading))
				}))
			})
		}, func() {
			var grid *ui.GridElement[T, string]
			mountTransparentSelectionTheme(tr, true, func(wrapItem func(func())) {
				grid = ui.GridView(
					func() []T { return data.Get().items },
					spec.itemID,
					func(it T, r ui.ListRow) {
						wrapItem(func() {
							name := spec.itemName(it)
							poster := ui.NewMemo(func() *ui.Bitmap {
								if cards != nil {
									_ = cards.Get()
								}
								return a.resolvePosterBitmap(cfg, spec.itemLogo(it), name)
							})
							open := func() { spec.openItem(it, data.Peek().items) }
							outer := ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center))
							outer.ContextMenu(func(m *ui.Menu) { spec.buildMenu(m, it, open) })
							outer.Children(func() {
								ui.Column().Style(s.Width(s.Fill), s.MaxWidth(vodPosterCardMaxWidth), s.Height(s.Fill), s.Gap(6)).Children(func() {
									posterBtn := ui.ButtonBase().Label(spec.posterLabel(it)).Style(
										s.Width(s.Fill), s.AspectRatio(2.0/3), s.NoShrink(true), s.Padding(0), s.Radius(10), s.Overflow(s.Clip),
										s.Cursor(s.CursorPointer), s.BorderWidth(1),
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
									posterBtn.Children(func() {
										ui.Box().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
											renderPosterImageOrIcon(poster, spec.fallbackIcon, 26)
											renderBadge := func(text string, alpha float32, pos, txtStyle s.Attr) {
												ui.Box().Style(
													s.Position(s.Absolute), pos,
													theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusXS) }),
													s.Background(s.RGBA(0, 0, 0, alpha)),
												).Children(func() {
													ui.Text(text).Style(s.FontSize(10), s.SingleLine(true), txtStyle).TooltipTruncated()
												})
											}
											if rating := strings.TrimSpace(spec.itemRating(it)); rating != "" {
												renderBadge("★ "+rating, 0.68, s.Of(s.Top(6), s.Right(6), s.Padding(2, 6)), s.Of(s.FontWeight(600), s.TextColor(s.Hex("#FFD166"))))
											}
											if year := strings.TrimSpace(spec.itemYear(it)); year != "" {
												renderBadge(year, 0.62, s.Of(s.Bottom(6), s.Left(6), s.Padding(1, 5)), s.Of(s.Font("monospace"), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF"))))
											}
											ui.Show(func() bool {
												_ = w.settings.values.Get()
												return a.settings.showGroup && !cfg.HideGroup() && spec.showGroup(it)
											}, func() {
												renderBadge(spec.itemGroup(it), 0.62, s.Of(s.Bottom(6), s.Right(6), s.MaxWidth(90), s.Overflow(s.Clip), s.Padding(1, 6)), s.Of(s.FontWeight(500), s.TextColor(s.Hex("#FFFFFF"))))
											})
										})
									})
									posterBtn.OnClick(open)
									titleBtn := ui.ButtonBase().Label(func() string { return name }).Style(
										s.Direction(s.Horizontal), s.Width(s.Fill), s.Height(22), s.NoShrink(true),
										s.Align(s.Center), s.Justify(s.Start), s.Gap(4), s.Padding(0, 2), s.Cursor(s.CursorPointer),
									)
									titleBtn.Children(func() {
										ui.Text(name).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
											return s.Of(s.FontSize(12.5), s.FontWeight(600), s.TextColor(tk.TextHeading))
										}), s.SingleLine(true), s.Grow(1), s.MinWidth(0)).TooltipTruncated()
										if spec.favorited != nil {
											ui.Show(spec.favorited(it), func() {
												ui.Icon(iconHeart).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
													return s.Of(s.FontSize(11), s.TextColor(tk.Error))
												}), s.NoShrink(true))
											})
										}
									})
									titleBtn.OnClick(open)
								})
							})
						})
					},
				).CellSize(172, 256)
				if grid != nil {
					grid.Select(selected)
					grid.OnActivate(func(it T) { spec.openItem(it, data.Peek().items) })
					grid.ItemLabel(spec.itemName)
					grid.Style(s.Grow(1), s.Width(s.Fill), s.Padding(14, 18, 20, 18))
					identity := ui.NewMemo(func() string { return data.Get().identity })
					ui.Watch(identity.Get, func(v, prev string) {
						if v != prev {
							grid.ScrollTo(0, s.Start)
						}
					})
				}
			})
		})
	})
}

func (a *app) mountVODCatalogPage(w *windowSignals, cfg *model.Config, cards *ui.Signal[uint64]) {
	tr := trFunc(w)
	st := a.vodSeries()
	mountMediaCatalogPage(a, w, cfg, cards, tr, mediaCatalogPageSpec[model.Channel]{
		prefix:       "vod",
		selectedPtr:  &st.vodSelectedID,
		loadingLabel: tr("正在加载点播列表..."),
		fallbackIcon: lucide.Film(),
		entryFor:     a.vodCacheEntryFor,
		ensureLoaded: a.ensureVODLoaded,
		buildData:    a.buildVODCatalogData,
		itemID:       func(ch model.Channel) string { return ch.EntryID() },
		itemName:     func(ch model.Channel) string { return ch.Name() },
		itemLogo:     func(ch model.Channel) string { return ch.TvgLogo() },
		itemRating:   func(ch model.Channel) string { return ch[model.KeyVODRating] },
		itemYear:     func(ch model.Channel) string { return ch[model.KeyVODYear] },
		itemGroup:    func(ch model.Channel) string { return ch.Group() },
		showGroup:    func(model.Channel) bool { return true },
		posterLabel:  func(ch model.Channel) func() string { return func() string { return tr("播放")() + " " + ch.Name() } },
		openItem: func(ch model.Channel, items []model.Channel) {
			eid := ch.EntryID()
			idx := slices.IndexFunc(items, func(x model.Channel) bool { return x.EntryID() == eid })
			a.openChannelInPlayerFromConfig(cfg.ID, ch, items, idx)
		},
		buildMenu: func(m *ui.Menu, ch model.Channel, open func()) {
			m.Item(a.locText("播放")).OnClick(open)
			favLabel := tr("收藏")
			if a.isChannelFavorited(cfg, ch) {
				favLabel = tr("取消收藏")
			}
			m.Item(favLabel()).OnClick(func() { _ = a.toggleFavoriteFromConfig(cfg, ch) })
		},
		favorited: func(ch model.Channel) func() bool {
			return func() bool {
				if w.catalog.favoritesRev != nil {
					_ = w.catalog.favoritesRev.Get()
				}
				return a.isChannelFavorited(cfg, ch)
			}
		},
	})
}

func (a *app) mountSeriesCatalogPage(w *windowSignals, cfg *model.Config, cards *ui.Signal[uint64]) {
	tr := trFunc(w)
	st := a.vodSeries()
	mountMediaCatalogPage(a, w, cfg, cards, tr, mediaCatalogPageSpec[source.SeriesItem]{
		prefix:       "series",
		selectedPtr:  &st.seriesSelected,
		loadingLabel: tr("正在加载剧集列表..."),
		fallbackIcon: lucide.Clapperboard(),
		entryFor:     a.seriesCacheEntryFor,
		ensureLoaded: a.ensureSeriesLoaded,
		buildData:    a.buildSeriesCatalogData,
		itemID:       func(it source.SeriesItem) string { return it.SeriesID },
		itemName:     func(it source.SeriesItem) string { return it.Name },
		itemLogo:     func(it source.SeriesItem) string { return it.Cover },
		itemRating:   func(it source.SeriesItem) string { return it.Rating },
		itemYear: func(it source.SeriesItem) string {
			y := strings.TrimSpace(it.ReleaseDate)
			if len(y) > 4 {
				return y[:4]
			}
			return y
		},
		itemGroup: func(it source.SeriesItem) string { return it.CategoryName },
		showGroup: func(it source.SeriesItem) bool { return it.CategoryName != "" },
		posterLabel: func(it source.SeriesItem) func() string {
			return func() string { return tr("选择季和剧集")() + " " + it.Name }
		},
		openItem:  func(it source.SeriesItem, _ []source.SeriesItem) { a.openSeriesModal(cfg, it) },
		buildMenu: func(m *ui.Menu, _ source.SeriesItem, open func()) { m.Item(a.locText("播放")).OnClick(open) },
	})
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

type seriesPickerScope struct {
	cfgID    string
	seriesID string
	season   int
}

type seriesEpisodeRow struct {
	ep  source.SeriesEpisode
	key string
	idx int
}

func (a *app) mountSeriesPickerModal(w *windowSignals) {
	st := a.vodSeries()
	tr := trFunc(w)
	open := ui.NewSignal(st.modalOpen)
	rev := ui.NewSignal[uint64](0)
	cards := ui.NewSignal[uint64](0)
	seasonIdx := ui.NewSignal(st.modalSeasonIdx)
	a.watchWindowUI(w, changeModal|changeCatalog, func() {
		if open.Peek() != st.modalOpen {
			open.Set(st.modalOpen)
		}
		rev.Update(func(v uint64) uint64 { return v + 1 })
		if st.modalOpen && st.modalCfgID != "" && st.modalSeries.SeriesID != "" && a.mainWindowAvailableForVODSeries() {
			if cfg := a.findConfigByID(st.modalCfgID); cfg != nil {
				a.ensureSeriesInfoLoaded(cfg, st.modalSeries, false)
			}
		}
	})
	a.watchWindowUI(w, changeCatalogCards, func() {
		cards.Update(func(v uint64) uint64 { return v + 1 })
	})
	ui.Watch(seasonIdx.Get, func(v, _ int) { st.modalSeasonIdx = v })
	ui.Watch(open.Get, func(on, prev bool) {
		if !on || prev {
			return
		}
		seasonIdx.Set(st.modalSeasonIdx)
		if cfg := a.findConfigByID(st.modalCfgID); cfg != nil {
			a.ensureSeriesInfoLoaded(cfg, st.modalSeries, false)
		}
	})
	lobeModalKeyed("modal-series-picker", open, a.closeSeriesModal, func() {
		ui.Column().Style(a3ModalWidth(w, 640), s.Gap(12)).Children(func() {
			ui.Dynamic(func() {
				_ = rev.Get()
				cfg := a.findConfigByID(st.modalCfgID)
				if cfg == nil || !a.mainWindowAvailableForVODSeries() {
					return
				}
				entry := a.seriesInfoCacheEntryFor(cfg, st.modalSeries.SeriesID)
				series := st.modalSeries
				if entry.info != nil {
					series = entry.info.Series
				}
				title := cmp.Or(strings.TrimSpace(series.Name), tr("剧集详情")())
				lobeModalHeader(func() string { return title }, func() bool { return entry.loading }, "series-modal-close", func() string {
					return a.locText("关闭")
				}, a.closeSeriesModal)
				poster := ui.NewMemo(func() *ui.Bitmap {
					_ = cards.Get()
					return a.resolvePosterBitmap(cfg, series.Cover, series.Name)
				})
				ui.Row().Style(s.Width(s.Fill), s.Gap(14), s.Align(s.Start)).Children(func() {
					ui.Box().Style(
						s.Width(92), s.Height(132), s.NoShrink(true), s.Overflow(s.Clip), s.BorderWidth(1),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.Of(s.Radius(8), s.BorderColor(tk.BorderSecondary)) }),
					).Children(func() {
						renderPosterImageOrIcon(poster, lucide.Clapperboard(), 24)
					})
					ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(6)).Children(func() {
						ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(6), s.Align(s.Center)).Children(func() {
							if series.Rating != "" {
								lobeTag("★ "+series.Rating, display.TagWarning, display.TagFilled)
							}
							if series.ReleaseDate != "" {
								lobeTag(series.ReleaseDate, display.TagGray, display.TagFilled)
							}
							if series.Genre != "" {
								lobeTag(series.Genre, display.TagInfo, display.TagFilled)
							}
							ui.Spacer()
							lobeButton(tr("刷新剧集"), action.ButtonProps{Variant: action.Text, Size: theme.Small}, func() bool {
								return entry.loading
							}).Style(s.NoShrink(true)).OnClick(func() {
								a.ensureSeriesInfoLoaded(cfg, st.modalSeries, true)
							})
						})
						if series.Cast != "" {
							ui.Text(func() string { return tr("演员：")() + series.Cast }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
								return s.Of(s.FontSize(12), s.TextColor(tk.TextSecondary))
							}))
						}
						if series.Plot != "" {
							ui.Text(series.Plot).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
								return s.Of(s.FontSize(12.5), s.TextColor(tk.Text))
							}), s.MaxLines(3))
						}
					})
				})
				layout.Divider(layout.DividerProps{})
				if entry.loading && !entry.loaded {
					ui.Row().Style(s.Width(s.Fill), s.Padding(28, 0), s.Align(s.Center), s.Justify(s.Center), s.Gap(8)).Children(func() {
						feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil)
						ui.Text(tr("正在加载分集列表...")).Style(s.FontSize(13), a9DescriptionTextStyle())
					})
					return
				}
				if entry.err != nil && !entry.loaded {
					ui.Column().Style(s.Width(s.Fill), s.Padding(24, 0), s.Align(s.Center), s.Justify(s.Center), s.Gap(10)).Children(func() {
						ui.Text(func() string {
							return tr("加载分集列表失败：")() + vodSeriesErrorText(a.settings.language, entry.err)
						}).
							Style(s.FontSize(13), a9ErrorTextStyle())
						action.Button(tr("重试"), action.ButtonProps{Variant: action.Primary, Size: theme.Small}).
							OnClick(func() { a.ensureSeriesInfoLoaded(cfg, st.modalSeries, true) })
					})
					return
				}
				if !entry.loaded {
					return
				}
				var playableSeasons []source.SeriesSeason
				anySeasonIncomplete := false
				droppedIncompleteSeason := false
				if entry.info != nil {
					for _, season := range entry.info.Seasons {
						if season.Incomplete {
							anySeasonIncomplete = true
						}
						if len(season.Episodes) > 0 {
							playableSeasons = append(playableSeasons, season)
						} else if season.Incomplete {
							droppedIncompleteSeason = true
						}
					}
				}
				seasonsIncomplete := entry.info != nil && (entry.info.SeasonsIncomplete ||
					droppedIncompleteSeason ||
					(entry.info.Incomplete && !anySeasonIncomplete))
				if seasonsIncomplete {
					shownSeasons := len(playableSeasons)
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
						lobeTag(func() string {
							return fmt.Sprintf(tr("仅展示前 %d 项（服务器返回内容过多，已截断）")(), shownSeasons)
						}, display.TagWarning, display.TagFilled)
					})
				}
				if len(playableSeasons) == 0 {
					ui.Row().Style(s.Width(s.Fill), s.Padding(24, 0), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
						ui.Text(tr("暂无可播放剧集")).Style(s.FontSize(13.5), a9DescriptionTextStyle())
					})
					return
				}
				seasonAt := func() int { return min(max(0, seasonIdx.Get()), len(playableSeasons)-1) }
				ui.Dynamic(func() {
					idx := seasonAt()
					ui.ScrollView().Style(s.Width(s.Fill), s.NoShrink(true), s.Direction(s.Horizontal), s.Overflow(s.ScrollX)).Children(func() {
						ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
							for i, season := range playableSeasons {
								label := cmp.Or(strings.TrimSpace(season.Name), fmt.Sprintf(tr("第 %d 季")(), season.SeasonNumber))
								variant := action.Filled
								if i == idx {
									variant = action.Primary
								}
								action.Button(label, action.ButtonProps{Variant: variant, Size: theme.Small}).Style(s.NoShrink(true)).OnClick(func() {
									seasonIdx.Set(i)
									st.modalSeasonIdx = i
									a.publishUI(changeCatalog)
								})
							}
						})
					})
				})
				plot := series.Plot
				playLabel := tr("播放")()
				episodeFormat := tr("第 %d 集")()
				seasonFor := func(number int) source.SeriesSeason {
					for _, season := range playableSeasons {
						if season.SeasonNumber == number {
							return season
						}
					}
					return playableSeasons[0]
				}
				ui.DynamicOn(func() seriesPickerScope {
					return seriesPickerScope{cfgID: cfg.ID, seriesID: st.modalSeries.SeriesID, season: playableSeasons[seasonAt()].SeasonNumber}
				}, func(scope seriesPickerScope) {
					active := seasonFor(scope.season)
					if active.Incomplete {
						shownEpisodes := len(active.Episodes)
						ui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
							lobeTag(func() string {
								return fmt.Sprintf(tr("仅展示前 %d 项（服务器返回内容过多，已截断）")(), shownEpisodes)
							}, display.TagWarning, display.TagFilled)
						})
					}
					if len(active.Episodes) == 0 {
						return
					}
					epSelected := ui.NewSignal("")
					rows := make([]seriesEpisodeRow, len(active.Episodes))
					for i, ep := range active.Episodes {
						rows[i] = seriesEpisodeRow{ep: ep, key: fmt.Sprintf("%d\x00%s", i, ep.ID), idx: i}
					}
					ui.List(func() []seriesEpisodeRow { return rows }, func(er seriesEpisodeRow) string {
						return er.key
					}, func(er seriesEpisodeRow, r ui.ListRow) {
						ep := er.ep
						epTitle := cmp.Or(strings.TrimSpace(ep.Title), fmt.Sprintf(episodeFormat, ep.EpisodeNum))
						row := ui.ButtonBase().Label(func() string { return playLabel + " " + epTitle }).Style(
							s.Direction(s.Horizontal), s.Width(s.Fill), s.Padding(9, 12),
							s.Align(s.Center), s.Justify(s.Start), s.Gap(10), s.Cursor(s.CursorPointer),
							theme.Style(func(tk *theme.Tokens) s.Attr {
								return s.Of(s.Radius(tk.BorderRadius), s.Background(tk.FillQuaternary), s.Hover(s.Background(tk.FillSecondary)), s.Pressed(s.Background(tk.Fill)))
							}),
						)
						row.Children(func() {
							ui.Box().Style(
								s.Padding(2, 7), s.NoShrink(true),
								theme.Style(func(tk *theme.Tokens) s.Attr { return s.Of(s.Radius(tk.BorderRadiusXS), s.Background(tk.FillTertiary)) }),
							).Children(func() {
								ui.Text(func() string { return fmt.Sprintf("E%02d", ep.EpisodeNum) }).Style(
									s.FontSize(11), s.Font("monospace"), s.FontWeight(600), s.SingleLine(true),
									theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.PrimaryText) }),
								)
							})
							ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
								ui.Text(epTitle).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
									return s.Of(s.FontSize(13), s.FontWeight(500), s.TextColor(tk.TextHeading))
								}), s.SingleLine(true), s.MinWidth(0))
								if ep.Plot != "" && ep.Plot != plot {
									ui.Text(ep.Plot).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
										return s.Of(s.FontSize(11.5), s.TextColor(tk.TextDescription))
									}), s.SingleLine(true), s.MinWidth(0))
								}
							})
							if ep.Duration != "" {
								ui.Text(ep.Duration).Style(
									s.FontSize(11), s.Font("monospace"), s.NoShrink(true), s.SingleLine(true),
									theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
								)
							}
							ui.Icon(lucide.Play()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
								return s.Of(s.FontSize(13), s.TextColor(tk.TextSecondary))
							}), s.NoShrink(true))
						})
						row.OnClick(func() { a.playSeriesEpisode(cfg.ID, active, r.Index()) })
					}).OnActivate(func(er seriesEpisodeRow) {
						a.playSeriesEpisode(cfg.ID, active, er.idx)
					}).Select(epSelected).Style(
						s.Width(s.Fill), s.Gap(4),
						s.Dynamic(func() s.Attr {
							count := len(active.Episodes)
							winH := float32(0)
							if w.size != nil {
								winH = w.size.Get().Height
							}
							height := min(float32(count)*60, max(float32(120), min(float32(300), winH-300)))
							if winH <= 0 {
								height = min(float32(count)*60, 300)
							}
							return s.Height(height)
						}),
					)
				})
			})
		})
	})
}
