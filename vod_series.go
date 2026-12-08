package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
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

type seriesEpisodesScope struct {
	cfgID    string
	seriesID string
	season   int
}

type vodSeriesAppState struct {
	activeTab int // 0 = Live, 1 = VOD, 2 = Series
	lastTab   int

	vodByCfg        map[string]*vodCatalogCacheEntry
	seriesByCfg     map[string]*seriesCatalogCacheEntry
	seriesInfoByKey map[string]*seriesInfoCacheEntry

	vodSelectedID  string
	seriesSelected string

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

func (st *vodSeriesAppState) trimCaches(keepVODCfgID, keepSeriesCfgID, keepInfoKey string) {
	if keepVODCfgID == "" && keepSeriesCfgID == "" && keepInfoKey == "" {
		st.clearCaches()
		return
	}
	keepSlots := make(map[string]struct{}, 3)
	if keepVODCfgID != "" {
		if entry := st.vodByCfg[keepVODCfgID]; entry != nil && (entry.loaded || entry.loading || entry.err != nil) {
			keepSlots["vod:"+keepVODCfgID] = struct{}{}
		} else {
			keepVODCfgID = ""
		}
	}
	if keepSeriesCfgID != "" {
		if entry := st.seriesByCfg[keepSeriesCfgID]; entry != nil && (entry.loaded || entry.loading || entry.err != nil) {
			keepSlots["series:"+keepSeriesCfgID] = struct{}{}
		} else {
			keepSeriesCfgID = ""
		}
	}
	if keepInfoKey != "" {
		if entry := st.seriesInfoByKey[keepInfoKey]; entry != nil && (entry.loaded || entry.loading || entry.err != nil) {
			keepSlots["info:"+keepInfoKey] = struct{}{}
		} else {
			keepInfoKey = ""
		}
	}
	if keepVODCfgID == "" && keepSeriesCfgID == "" && keepInfoKey == "" {
		st.clearCaches()
		return
	}
	st.cancelRequestsExcept(keepSlots)
	for id := range st.vodByCfg {
		if id != keepVODCfgID {
			delete(st.vodByCfg, id)
		}
	}
	for id := range st.seriesByCfg {
		if id != keepSeriesCfgID {
			delete(st.seriesByCfg, id)
		}
	}
	for key := range st.seriesInfoByKey {
		if key != keepInfoKey {
			delete(st.seriesInfoByKey, key)
		}
	}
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
			if win == nil || win.IsDestroyed() {
				return false
			}
			if mygo.App.IsReady() && !win.IsVisible() {
				return false
			}
			return true
		}
	}
	a.dispatchMu.RLock()
	mainWinFn := a.mainWinFn
	a.dispatchMu.RUnlock()
	if mainWinFn == nil {
		return true
	}
	win := mainWinFn()
	if win == nil || win.IsDestroyed() {
		return false
	}
	if mygo.App.IsReady() && !win.IsVisible() {
		return false
	}
	return true
}

// trimVODSeriesCaches evicts inactive VOD/Series catalogs and closed detail
// entries under memory pressure while keeping the single currently visible
// catalog (and open series modal detail, if any) intact so active views do not
// disappear into a false empty state. When the main window is closed or another
// tab is active, all VOD/Series caches are released and the active mode reloads
// cleanly if revisited.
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
			cfg := a.findConfigByID(a.activeConfigID)
			if cfg != nil && !cfg.Archive && a.configSupportsVODSeries(cfg) {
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
		entry.catalog = mediaCatalogView[model.Channel]{}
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
		entry.catalog = mediaCatalogView[source.SeriesItem]{}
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
	// Read the caches without creating them: a memory-pressure trim just
	// released them, and a toolbar repaint must not restore an entry.
	st := a.vodSeries()
	switch st.activeTab {
	case homeModeVOD:
		if entry := st.vodByCfg[cfg.ID]; entry != nil {
			return entry.loading
		}
	case homeModeSeries:
		if entry := st.seriesByCfg[cfg.ID]; entry != nil {
			return entry.loading
		}
	}
	return false
}

// stalkerSessionSnapshot reads the endpoint/token pair a Stalker config carried
// into a catalog request, trimmed the way the source package reads them.
func stalkerSessionSnapshot(meta map[string]string) (endpoint, token string) {
	return strings.TrimSpace(meta["endpoint"]), strings.TrimSpace(meta["token"])
}

// stalkerCatalogSnapshot freezes, on the UI thread, the config state a Stalker
// catalog request started from. A session the fetch negotiated may only be
// persisted while the full connection identity and the metadata revision still
// match this snapshot.
type stalkerCatalogSnapshot struct {
	// origin is a metadata-only clone of the config at request start; its
	// Channels and category lists are dropped.
	origin model.Config
}

// captureStalkerCatalogSnapshot clones cfg's connection identity for a request
// that is about to start. It must run on the UI thread.
func captureStalkerCatalogSnapshot(cfg *model.Config) stalkerCatalogSnapshot {
	if cfg == nil || cfg.Type != model.ConfigTypeStalker {
		return stalkerCatalogSnapshot{}
	}
	return stalkerCatalogSnapshot{origin: cloneConfigMetadataSnapshot(cfg)}
}

func (s stalkerCatalogSnapshot) valid() bool {
	return s.origin.ID != "" && s.origin.Type == model.ConfigTypeStalker
}

// matches reports whether cfg still holds exactly the connection and revision
// the request started from. Any change to the portal, the MAC, the credentials,
// the request headers or the routing can rebind the negotiated session; any
// committed write advances the revision, which makes the in-flight request's
// snapshot stale by definition.
func (s stalkerCatalogSnapshot) matches(cfg *model.Config) bool {
	if !s.valid() || cfg == nil || cfg.Type != model.ConfigTypeStalker || cfg.Archive {
		return false
	}
	if cfg.Rev != s.origin.Rev {
		return false
	}
	return sameStalkerConnection(cfg, &s.origin)
}

// sameStalkerConnection compares every field that decides which portal session
// a Stalker request presents itself as: portal URL, MAC, username/password,
// request headers (User-Agent and custom headers), proxy routing, and the
// whole metadata map, which carries any additional device identity keys
// (serial, device ids, signature, login, ...) next to endpoint/token.
func sameStalkerConnection(a, b *model.Config) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Type == b.Type &&
		a.RemoteURL == b.RemoteURL &&
		a.Username == b.Username &&
		a.Password == b.Password &&
		strings.TrimSpace(a.ProxyID) == strings.TrimSpace(b.ProxyID) &&
		a.DirectProxy() == b.DirectProxy() &&
		maps.Equal(a.Headers, b.Headers) &&
		maps.Equal(a.MetaData, b.MetaData)
}

// persistRefreshedStalkerSession folds the endpoint/token a Stalker catalog fetch
// wrote into its request snapshot back into the live config and its SQLite row,
// so later VOD/Series requests reuse the negotiated portal session instead of
// handshaking again. It runs on the UI thread inside the dispatch that already
// checked storeEpoch and shutdown, and refuses unless the config still matches
// the request snapshot: a connection edit, another refresh, or any committed
// write that the live config has not caught up with yet owns the row instead.
func (a *app) persistRefreshedStalkerSession(cfgID string, snap stalkerCatalogSnapshot, refreshed map[string]string) {
	if a.isShuttingDown() || !snap.valid() {
		return
	}
	endpoint := strings.TrimSpace(refreshed["endpoint"])
	token := strings.TrimSpace(refreshed["token"])
	if endpoint == "" && token == "" {
		return
	}
	cur := a.findConfigByID(cfgID)
	if cur == nil || cur.Type != model.ConfigTypeStalker || cur.Archive {
		return
	}
	// An Edit Config save that already committed its row to SQLite still owns
	// this config until its completion applies that row to live memory. Live
	// memory is the stale side of that handoff: writing it back now would
	// revert the new URL/metadata in SQLite and advance the revision past the
	// edit, so its completion would skip applying the new values.
	if a.editConfigSaveInFlightFor(cfgID) {
		return
	}
	if !snap.matches(cur) {
		// A connection edit or another refresh rewrote the portal/MAC/session
		// while this request was in flight; the fetched pair belongs to a
		// stale portal.
		return
	}
	prevEndpoint, prevToken := stalkerSessionSnapshot(snap.origin.MetaData)
	nextEndpoint, nextToken := prevEndpoint, prevToken
	if endpoint != "" {
		nextEndpoint = endpoint
	}
	if token != "" {
		nextToken = token
	}
	if nextEndpoint == prevEndpoint && nextToken == prevToken {
		return
	}
	meta := make(map[string]string, len(cur.MetaData)+2)
	for k, v := range cur.MetaData {
		meta[k] = v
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
	// Live memory may trail a write whose SQLite row already moved (another
	// worker's completion is still queued). Require the stored row itself to
	// match the request snapshot, then CAS the write against that row's
	// revision in the same transaction so a commit landing after this read
	// refuses the patch instead of having its metadata reverted. The CAS
	// applies to rev 0 too: a migrated row's first metadata write must still
	// reject a concurrent bump instead of landing unguarded.
	stored, err := a.store.GetConfig(cfgID)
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
		a.publishUI(changeCatalog)
		return
	}
	entry.gen++
	gen := entry.gen
	epoch := a.storeEpoch.Load()
	entry.loading = true
	entry.err = nil
	// The loading state is visible (spinner, disabled refresh) before any
	// network completion, so publish it now instead of waiting for the fetch.
	a.publishUI(changeCatalog)

	// Apply the same effective headers as live subscription refresh: global UA /
	// custom headers, expanded dynamic UA expressions, and the config's
	// FetchWithHeaders gate. Stalker seeded-session MetaData is deep-copied too.
	cfgSnap := a.withEffectiveRequestHeaders(cfg)
	cfgID := cfgSnap.ID
	var stalkerSnap stalkerCatalogSnapshot
	if cfgSnap.Type == model.ConfigTypeStalker {
		stalkerSnap = captureStalkerCatalogSnapshot(cfg)
	}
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
		a.dispatchUI(changeCatalog, func() {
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
			if cfgSnap.Type == model.ConfigTypeStalker {
				a.persistRefreshedStalkerSession(cfgID, stalkerSnap, cfgSnap.MetaData)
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
		a.publishUI(changeCatalog)
		return
	}
	entry.gen++
	gen := entry.gen
	epoch := a.storeEpoch.Load()
	entry.loading = true
	entry.err = nil
	a.publishUI(changeCatalog)

	// Apply the same effective headers as live subscription refresh: global UA /
	// custom headers, expanded dynamic UA expressions, and the config's
	// FetchWithHeaders gate. Stalker seeded-session MetaData is deep-copied too.
	cfgSnap := a.withEffectiveRequestHeaders(cfg)
	cfgID := cfgSnap.ID
	var stalkerSnap stalkerCatalogSnapshot
	if cfgSnap.Type == model.ConfigTypeStalker {
		stalkerSnap = captureStalkerCatalogSnapshot(cfg)
	}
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
		a.dispatchUI(changeCatalog, func() {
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
			if cfgSnap.Type == model.ConfigTypeStalker {
				a.persistRefreshedStalkerSession(cfgID, stalkerSnap, cfgSnap.MetaData)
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
		a.publishUI(changeCatalog)
		return
	}
	entry.gen++
	gen := entry.gen
	epoch := a.storeEpoch.Load()
	entry.loading = true
	entry.err = nil
	a.publishUI(changeCatalog)

	// Apply the same effective headers as live subscription refresh: global UA /
	// custom headers, expanded dynamic UA expressions, and the config's
	// FetchWithHeaders gate. Stalker seeded-session MetaData is deep-copied too.
	cfgSnap := a.withEffectiveRequestHeaders(cfg)
	itemSnap := item
	var stalkerSnap stalkerCatalogSnapshot
	if cfgSnap.Type == model.ConfigTypeStalker {
		stalkerSnap = captureStalkerCatalogSnapshot(cfg)
	}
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
		a.dispatchUI(changeCatalog, func() {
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
			if cfgSnap.Type == model.ConfigTypeStalker {
				a.persistRefreshedStalkerSession(cfgSnap.ID, stalkerSnap, cfgSnap.MetaData)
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

type vodCatalogData struct {
	rev      uint64
	status   pagesChannelsStatus
	items    []model.Channel
	identity string
	emptyKey string
	errMsg   string
}

type seriesCatalogData struct {
	rev      uint64
	status   pagesChannelsStatus
	items    []source.SeriesItem
	identity string
	emptyKey string
	errMsg   string
}

// buildVODCatalogData projects the VOD catalog from its cache entry.
func (a *app) buildVODCatalogData(cfg *model.Config) vodCatalogData {
	entry := a.vodCacheEntryFor(cfg)
	d := vodCatalogData{status: pagesChannelsReady, emptyKey: "当前配置暂无点播内容"}
	switch {
	case entry.loading && !entry.loaded:
		d.status = pagesChannelsLoading
	case entry.err != nil && !entry.loaded:
		d.status = pagesChannelsLoadError
		d.errMsg = a.locText("加载点播列表失败：") + vodSeriesErrorText(a.settings.language, entry.err)
	case !entry.loaded:
		d.status = pagesChannelsLoading
	default:
		view := entry.catalogView()
		a.selectedFilter = mediaCatalogFilter(view.stats, a.selectedFilter)
		proj := view.project(entry.items, a.selectedFilter, a.searchQuery)
		d.items = proj.items
		d.identity = strings.Join([]string{"vod", cfg.ID, a.selectedFilter, a.searchQuery}, "\x00")
		if len(d.items) == 0 {
			switch {
			case len(entry.items) == 0:
				d.emptyKey = "当前配置暂无点播内容"
			case a.selectedFilter != "" && strings.TrimSpace(a.searchQuery) == "":
				d.emptyKey = "当前分类暂无点播"
			default:
				d.emptyKey = "暂无匹配点播"
			}
		}
	}
	return d
}

// buildSeriesCatalogData projects the Series catalog from its cache entry.
func (a *app) buildSeriesCatalogData(cfg *model.Config) seriesCatalogData {
	entry := a.seriesCacheEntryFor(cfg)
	d := seriesCatalogData{status: pagesChannelsReady, emptyKey: "当前配置暂无剧集内容"}
	switch {
	case entry.loading && !entry.loaded:
		d.status = pagesChannelsLoading
	case entry.err != nil && !entry.loaded:
		d.status = pagesChannelsLoadError
		d.errMsg = a.locText("加载剧集列表失败：") + vodSeriesErrorText(a.settings.language, entry.err)
	case !entry.loaded:
		d.status = pagesChannelsLoading
	default:
		view := entry.catalogView()
		a.selectedFilter = mediaCatalogFilter(view.stats, a.selectedFilter)
		proj := view.project(entry.items, a.selectedFilter, a.searchQuery)
		d.items = proj.items
		d.identity = strings.Join([]string{"series", cfg.ID, a.selectedFilter, a.searchQuery}, "\x00")
		if len(d.items) == 0 {
			switch {
			case len(entry.items) == 0:
				d.emptyKey = "当前配置暂无剧集内容"
			case a.selectedFilter != "" && strings.TrimSpace(a.searchQuery) == "":
				d.emptyKey = "当前分类暂无剧集"
			default:
				d.emptyKey = "暂无匹配剧集"
			}
		}
	}
	return d
}

// resolvePosterBitmap returns the poster already cached for a VOD or Series
// card, requesting it in the background on a miss.
func (a *app) resolvePosterBitmap(cfg *model.Config, posterURL, title string) *ui.Bitmap {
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
	return a.getRemoteLogoBitmap(cfg, ch, posterURL)
}

// mountVODSeriesModeBar mounts the Live | VOD | Series segmented bar above the
// Home page, with the mode's count and refresh action.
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
	// Loading is a side effect, so it belongs to this watch (which also runs at
	// mount), never to the render-only dynamic below. That keeps a
	// publishUI-on-loading-state out of view construction.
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
		// The displayed labels are localized by LabelAt, which renders inside a
		// text binding (tracked): the options themselves are never shown.
		seg := action.Segmented(mode, []string{"直播", "点播", "剧集"}, action.SegmentedProps{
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
		})
		seg.Label(tr("点播/剧集模式"))
		ui.Spacer()
		ui.Dynamic(func() {
			_ = rev.Get()
			if !a.mainWindowAvailableForVODSeries() || a.activeTab != "home" || a.activeConfigID != cfg.ID {
				return
			}
			switch mode.Get() {
			case homeModeVOD:
				entry := a.vodCacheEntryFor(cfg)
				if entry.loaded {
					view := entry.catalogView()
					filtered := view.project(entry.items, mediaCatalogFilter(view.stats, a.selectedFilter), a.searchQuery).items
					ui.Text(func() string { return fmt.Sprintf(tr("共 %d 部")(), len(filtered)) }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(s.FontSize(12), s.TextColor(tk.TextDescription))
					}), s.SingleLine(true), s.NoShrink(true))
				}
				lobeButton(tr("刷新"), action.ButtonProps{Variant: action.Default, Size: theme.Small}, func() bool {
					return entry.loading
				}).Style(s.NoShrink(true)).Tooltip(tr("刷新点播列表")).OnClick(func() {
					a.ensureVODLoaded(cfg, true)
				})
			case homeModeSeries:
				entry := a.seriesCacheEntryFor(cfg)
				if entry.loaded {
					view := entry.catalogView()
					filtered := view.project(entry.items, mediaCatalogFilter(view.stats, a.selectedFilter), a.searchQuery).items
					ui.Text(func() string { return fmt.Sprintf(tr("共 %d 部")(), len(filtered)) }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(s.FontSize(12), s.TextColor(tk.TextDescription))
					}), s.SingleLine(true), s.NoShrink(true))
				}
				lobeButton(tr("刷新"), action.ButtonProps{Variant: action.Default, Size: theme.Small}, func() bool {
					return entry.loading
				}).Style(s.NoShrink(true)).Tooltip(tr("刷新剧集列表")).OnClick(func() {
					a.ensureSeriesLoaded(cfg, true)
				})
			}
		})
	})
	layout.Divider(layout.DividerProps{})
}

// mountVODSeriesCategoryPills mounts the catalog's category pills.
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
					allVariant := action.Filled
					if a.selectedFilter == "" {
						allVariant = action.Primary
					}
					action.Button(tr("全部分类"), action.ButtonProps{Variant: allVariant, Size: theme.Small}).Style(s.NoShrink(true)).OnClick(func() {
						a.selectedFilter = ""
						a.publishUI(changeCatalog)
					})
					selected := a.selectedFilter
					renderPill := func(cat string) {
						variant := action.Filled
						if selected == cat {
							variant = action.Primary
						}
						action.Button(cat, action.ButtonProps{Variant: variant, Size: theme.Small}).Style(s.NoShrink(true)).OnClick(func() {
							a.selectedFilter = cat
							a.publishUI(changeCatalog)
						})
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
		layout.Divider(layout.DividerProps{})
	})
}

// mountVODCatalogPage mounts the VOD catalog's poster grid.
// vodPosterCardMaxWidth is the widest a VOD/Series poster card may grow: the
// 256 DIP grid row less the 2 DIP cell border on each side, the 22 DIP title
// row and the 6 DIP gap above it, at 2:3. A wider cell centers the card
// instead of stretching it.
const vodPosterCardMaxWidth = float32(256-4-22-6) * 2.0 / 3.0

func (a *app) mountVODCatalogPage(w *windowSignals, cfg *model.Config, cards *ui.Signal[uint64]) {
	tr := trFunc(w)
	st := a.vodSeries()
	data := ui.NewSignalFunc(vodCatalogData{}, func(x, y vodCatalogData) bool { return x.rev == y.rev })
	rev := ui.NewSignal[uint64](0)
	selected := ui.NewSignal(st.vodSelectedID)
	lastSel := st.vodSelectedID
	ui.Watch(selected.Get, func(v, _ string) {
		lastSel = v
		st.vodSelectedID = v
	})
	apply := func() {
		if selected.Peek() != lastSel {
			lastSel = selected.Peek()
		} else if st.vodSelectedID != lastSel {
			lastSel = st.vodSelectedID
			selected.Set(st.vodSelectedID)
		}
		if !a.mainWindowAvailableForVODSeries() || a.activeTab != "home" {
			// The main window is closed, hidden to the tray, or showing another
			// tab: a memory-pressure trim already released these catalogs, and
			// a repaint of this stale page must not repopulate them.
			data.Set(vodCatalogData{status: pagesChannelsLoading, rev: rev.Peek() + 1})
			rev.Update(func(v uint64) uint64 { return v + 1 })
			return
		}
		entry := a.vodCacheEntryFor(cfg)
		if !entry.loaded && !entry.loading && entry.err == nil {
			a.ensureVODLoaded(cfg, false)
		}
		d := a.buildVODCatalogData(cfg)
		d.rev = rev.Peek() + 1
		rev.Update(func(v uint64) uint64 { return v + 1 })
		data.Set(d)
		pagesSyncSignal(w.catalog.selectedFilter, a.selectedFilter)
	}
	a.watchWindowUI(w, changeCatalog|changeNavigation|changeSettings, apply)
	ui.Show(func() bool { return data.Get().status == pagesChannelsLoading }, func() {
		a.emptyCentered(func() {
			feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil)
			ui.Text(tr("正在加载点播列表...")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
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
				a.ensureVODLoaded(cfg, true)
			})
		})
	})
	ready := func() bool { return data.Get().status == pagesChannelsReady }
	ui.Show(ready, func() {
		view := a.vodCacheEntryFor(cfg).catalogView()
		stats := view.stats
		a.mountVODSeriesCategoryPills(w, tr, "vod", func() toolbarFilterStats {
			if !a.mainWindowAvailableForVODSeries() || a.activeTab != "home" {
				return toolbarFilterStats{}
			}
			return a.vodCacheEntryFor(cfg).catalogView().stats
		}, rev)
		_ = stats
		ui.Show(func() bool { return len(data.Get().items) == 0 }, func() {
			a.emptyCentered(func() {
				ui.Text(func() string { return tr(data.Get().emptyKey)() }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(s.FontSize(14.5), s.FontWeight(600), s.TextColor(tk.TextHeading))
				}))
			})
		}, func() {
			var grid *ui.GridElement[model.Channel, string]
			mountTransparentSelectionTheme(tr, true, func(wrapItem func(func())) {
				grid = ui.GridView(
					func() []model.Channel { return data.Get().items },
					func(ch model.Channel) string { return ch.EntryID() },
					func(ch model.Channel, r ui.ListRow) {
						wrapItem(func() {
							eid := ch.EntryID()
							favorited := func() bool {
								if w.catalog.favoritesRev != nil {
									_ = w.catalog.favoritesRev.Get()
								}
								return a.isChannelFavorited(cfg, ch)
							}
							poster := ui.NewMemo(func() *ui.Bitmap {
								if cards != nil {
									_ = cards.Get()
								}
								return a.resolvePosterBitmap(cfg, ch.TvgLogo(), ch.Name())
							})
							openItem := func() {
								d := data.Peek()
								idx := slices.IndexFunc(d.items, func(x model.Channel) bool { return x.EntryID() == eid })
								a.openChannelInPlayerFromConfig(cfg.ID, ch, d.items, idx)
							}
							outer := ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center))
							outer.ContextMenu(func(m *ui.Menu) {
								m.Item(a.locText("播放")).OnClick(openItem)
								// The menu is built on open, so it reads the favorite
								// state then instead of a row-build snapshot.
								favLabel := tr("收藏")
								if a.isChannelFavorited(cfg, ch) {
									favLabel = tr("取消收藏")
								}
								m.Item(favLabel()).OnClick(func() { _ = a.toggleFavoriteFromConfig(cfg, ch) })
							})
							outer.Children(func() {
								card := ui.Column().Style(s.Width(s.Fill), s.MaxWidth(vodPosterCardMaxWidth), s.Height(s.Fill), s.Gap(6))
								card.Children(func() {
									posterBtn := ui.ButtonBase().Label(func() string { return tr("播放")() + " " + ch.Name() }).Style(
										s.Width(s.Fill), s.AspectRatio(2.0/3), s.NoShrink(true), s.Padding(0), s.Radius(10), s.Overflow(s.Clip),
										s.Cursor(s.CursorPointer), s.BorderWidth(1),
										theme.Style(func(tk *theme.Tokens) s.Attr {
											return s.Of(
												s.BorderColor(tk.BorderSecondary),
												s.Hover(s.BorderColor(tk.Border)),
												s.Pressed(s.BorderColor(tk.TextTertiary)),
											)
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
											ui.Show(func() bool { return poster.Get() != nil }, func() {
												ui.Image(func() ui.ImageSource { return poster.Get() }).Fit(ui.Cover).Style(s.Width(s.Fill), s.Height(s.Fill))
											}, func() {
												ui.Box().Style(
													s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center),
													theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillTertiary) }),
												).Children(func() {
													ui.Icon(lucide.Film()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
														return s.Of(s.FontSize(26), s.TextColor(tk.TextQuaternary))
													}))
												})
											})
											if rating := strings.TrimSpace(ch[model.KeyVODRating]); rating != "" {
												ui.Box().Style(
													s.Position(s.Absolute), s.Top(6), s.Right(6), s.Padding(2, 6),
													theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusXS) }),
													s.Background(s.RGBA(0, 0, 0, 0.68)),
												).Children(func() {
													ui.Text("★ "+rating).Style(s.FontSize(10), s.FontWeight(600), s.TextColor(s.Hex("#FFD166")), s.SingleLine(true))
												})
											}
											if year := strings.TrimSpace(ch[model.KeyVODYear]); year != "" {
												ui.Box().Style(
													s.Position(s.Absolute), s.Bottom(6), s.Left(6), s.Padding(1, 5),
													theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusXS) }),
													s.Background(s.RGBA(0, 0, 0, 0.62)),
												).Children(func() {
													ui.Text(year).Style(s.FontSize(10), s.Font("monospace"), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
												})
											}
											ui.Show(func() bool {
												_ = w.settings.values.Get()
												return a.settings.showGroup && !cfg.HideGroup()
											}, func() {
												ui.Box().Style(
													s.Position(s.Absolute), s.Bottom(6), s.Right(6), s.MaxWidth(90), s.Overflow(s.Clip), s.Padding(1, 6),
													theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusXS) }),
													s.Background(s.RGBA(0, 0, 0, 0.62)),
												).Children(func() {
													ui.Text(ch.Group()).Style(s.FontSize(10), s.FontWeight(500), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
												})
											})
										})
									})
									posterBtn.OnClick(openItem)
									titleBtn := ui.ButtonBase().Label(func() string { return ch.Name() }).Style(
										s.Direction(s.Horizontal), s.Width(s.Fill), s.Height(22), s.NoShrink(true),
										s.Align(s.Center), s.Justify(s.Start), s.Gap(4), s.Padding(0, 2), s.Cursor(s.CursorPointer),
									)
									titleBtn.Children(func() {
										ui.Text(ch.Name()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
											return s.Of(s.FontSize(12.5), s.FontWeight(600), s.TextColor(tk.TextHeading))
										}), s.SingleLine(true), s.Grow(1), s.MinWidth(0))
										ui.Show(favorited, func() {
											ui.Icon(iconHeart).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
												return s.Of(s.FontSize(11), s.TextColor(tk.Error))
											}), s.NoShrink(true))
										})
									})
									titleBtn.OnClick(openItem)
								})
							})
						})
					},
				).CellSize(172, 256)
				if grid != nil {
					grid.Select(selected)
					grid.OnActivate(func(ch model.Channel) {
						d := data.Peek()
						idx := slices.IndexFunc(d.items, func(x model.Channel) bool { return x.EntryID() == ch.EntryID() })
						a.openChannelInPlayerFromConfig(cfg.ID, ch, d.items, idx)
					})
					grid.ItemLabel(func(ch model.Channel) string { return ch.Name() })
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

// mountSeriesCatalogPage mounts the Series catalog's poster grid.
func (a *app) mountSeriesCatalogPage(w *windowSignals, cfg *model.Config, cards *ui.Signal[uint64]) {
	tr := trFunc(w)
	st := a.vodSeries()
	data := ui.NewSignalFunc(seriesCatalogData{}, func(x, y seriesCatalogData) bool { return x.rev == y.rev })
	rev := ui.NewSignal[uint64](0)
	selected := ui.NewSignal(st.seriesSelected)
	lastSel := st.seriesSelected
	ui.Watch(selected.Get, func(v, _ string) {
		lastSel = v
		st.seriesSelected = v
	})
	apply := func() {
		if selected.Peek() != lastSel {
			lastSel = selected.Peek()
		} else if st.seriesSelected != lastSel {
			lastSel = st.seriesSelected
			selected.Set(st.seriesSelected)
		}
		if !a.mainWindowAvailableForVODSeries() || a.activeTab != "home" {
			data.Set(seriesCatalogData{status: pagesChannelsLoading, rev: rev.Peek() + 1})
			rev.Update(func(v uint64) uint64 { return v + 1 })
			return
		}
		entry := a.seriesCacheEntryFor(cfg)
		if !entry.loaded && !entry.loading && entry.err == nil {
			a.ensureSeriesLoaded(cfg, false)
		}
		d := a.buildSeriesCatalogData(cfg)
		d.rev = rev.Peek() + 1
		rev.Update(func(v uint64) uint64 { return v + 1 })
		data.Set(d)
		pagesSyncSignal(w.catalog.selectedFilter, a.selectedFilter)
	}
	a.watchWindowUI(w, changeCatalog|changeNavigation|changeSettings, apply)
	ui.Show(func() bool { return data.Get().status == pagesChannelsLoading }, func() {
		a.emptyCentered(func() {
			feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil)
			ui.Text(tr("正在加载剧集列表...")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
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
				a.ensureSeriesLoaded(cfg, true)
			})
		})
	})
	ready := func() bool { return data.Get().status == pagesChannelsReady }
	ui.Show(ready, func() {
		a.mountVODSeriesCategoryPills(w, tr, "series", func() toolbarFilterStats {
			if !a.mainWindowAvailableForVODSeries() || a.activeTab != "home" {
				return toolbarFilterStats{}
			}
			return a.seriesCacheEntryFor(cfg).catalogView().stats
		}, rev)
		ui.Show(func() bool { return len(data.Get().items) == 0 }, func() {
			a.emptyCentered(func() {
				ui.Text(func() string { return tr(data.Get().emptyKey)() }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(s.FontSize(14.5), s.FontWeight(600), s.TextColor(tk.TextHeading))
				}))
			})
		}, func() {
			var grid *ui.GridElement[source.SeriesItem, string]
			mountTransparentSelectionTheme(tr, true, func(wrapItem func(func())) {
				grid = ui.GridView(
					func() []source.SeriesItem { return data.Get().items },
					func(it source.SeriesItem) string { return it.SeriesID },
					func(it source.SeriesItem, r ui.ListRow) {
						wrapItem(func() {
							poster := ui.NewMemo(func() *ui.Bitmap {
								if cards != nil {
									_ = cards.Get()
								}
								return a.resolvePosterBitmap(cfg, it.Cover, it.Name)
							})
							openSeries := func() { a.openSeriesModal(cfg, it) }
							outer := ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center))
							outer.ContextMenu(func(m *ui.Menu) {
								m.Item(a.locText("播放")).OnClick(openSeries)
							})
							outer.Children(func() {
								card := ui.Column().Style(s.Width(s.Fill), s.MaxWidth(vodPosterCardMaxWidth), s.Height(s.Fill), s.Gap(6))
								card.Children(func() {
									posterBtn := ui.ButtonBase().Label(func() string {
										return tr("选择季和剧集")() + " " + it.Name
									}).Style(
										s.Width(s.Fill), s.AspectRatio(2.0/3), s.NoShrink(true), s.Padding(0), s.Radius(10), s.Overflow(s.Clip),
										s.Cursor(s.CursorPointer), s.BorderWidth(1),
										theme.Style(func(tk *theme.Tokens) s.Attr {
											return s.Of(
												s.BorderColor(tk.BorderSecondary),
												s.Hover(s.BorderColor(tk.Border)),
												s.Pressed(s.BorderColor(tk.TextTertiary)),
											)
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
											ui.Show(func() bool { return poster.Get() != nil }, func() {
												ui.Image(func() ui.ImageSource { return poster.Get() }).Fit(ui.Cover).Style(s.Width(s.Fill), s.Height(s.Fill))
											}, func() {
												ui.Box().Style(
													s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center),
													theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillTertiary) }),
												).Children(func() {
													ui.Icon(lucide.Clapperboard()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
														return s.Of(s.FontSize(26), s.TextColor(tk.TextQuaternary))
													}))
												})
											})
											if rating := strings.TrimSpace(it.Rating); rating != "" {
												ui.Box().Style(
													s.Position(s.Absolute), s.Top(6), s.Right(6), s.Padding(2, 6),
													theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusXS) }),
													s.Background(s.RGBA(0, 0, 0, 0.68)),
												).Children(func() {
													ui.Text("★ "+rating).Style(s.FontSize(10), s.FontWeight(600), s.TextColor(s.Hex("#FFD166")), s.SingleLine(true))
												})
											}
											if year := strings.TrimSpace(it.ReleaseDate); year != "" {
												if len(year) > 4 {
													year = year[:4]
												}
												ui.Box().Style(
													s.Position(s.Absolute), s.Bottom(6), s.Left(6), s.Padding(1, 5),
													theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusXS) }),
													s.Background(s.RGBA(0, 0, 0, 0.62)),
												).Children(func() {
													ui.Text(year).Style(s.FontSize(10), s.Font("monospace"), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
												})
											}
											ui.Show(func() bool {
												_ = w.settings.values.Get()
												return a.settings.showGroup && !cfg.HideGroup() && it.CategoryName != ""
											}, func() {
												ui.Box().Style(
													s.Position(s.Absolute), s.Bottom(6), s.Right(6), s.MaxWidth(90), s.Overflow(s.Clip), s.Padding(1, 6),
													theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusXS) }),
													s.Background(s.RGBA(0, 0, 0, 0.62)),
												).Children(func() {
													ui.Text(it.CategoryName).Style(s.FontSize(10), s.FontWeight(500), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
												})
											})
										})
									})
									posterBtn.OnClick(openSeries)
									titleBtn := ui.ButtonBase().Label(func() string { return it.Name }).Style(
										s.Direction(s.Horizontal), s.Width(s.Fill), s.Height(22), s.NoShrink(true),
										s.Align(s.Center), s.Justify(s.Start), s.Padding(0, 2), s.Cursor(s.CursorPointer),
									)
									titleBtn.Children(func() {
										ui.Text(it.Name).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
											return s.Of(s.FontSize(12.5), s.FontWeight(600), s.TextColor(tk.TextHeading))
										}), s.SingleLine(true), s.Grow(1), s.MinWidth(0))
									})
									titleBtn.OnClick(openSeries)
								})
							})
						})
					},
				).CellSize(172, 256)
				if grid != nil {
					grid.Select(selected)
					grid.OnActivate(func(it source.SeriesItem) { a.openSeriesModal(cfg, it) })
					grid.ItemLabel(func(it source.SeriesItem) string { return it.Name })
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

// seriesEpisodeRow keys one episode list row by its position as well as its
// provider id: Xtream catalogs can repeat an episode id, and the position is
// the only field guaranteed unique within a season.
type seriesEpisodeRow struct {
	ep  source.SeriesEpisode
	key string
	// idx is the episode's position in the season. The row keeps it so the
	// list's OnActivate (Enter or double click) can play it without reading the
	// list's own render index.
	idx int
}

// mountSeriesPickerModal mounts the Season & Episode picker, lazy-loading the
// series detail and following the chosen season through a structural branch.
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
		// A tray-hidden or closed main window must not repopulate a detail cache
		// a memory-pressure trim just released; a visible window reloads it.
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
	closeModal := func() {
		a.closeSeriesModal()
	}
	lobeModalKeyed("modal-series-picker", open, closeModal, func() {
		ui.Column().Style(a3ModalWidth(w, 640), s.Gap(12)).Children(func() {
			ui.Dynamic(func() {
				_ = rev.Get()
				cfg := a.findConfigByID(st.modalCfgID)
				if cfg == nil {
					return
				}
				if !a.mainWindowAvailableForVODSeries() {
					return
				}
				entry := a.seriesInfoCacheEntryFor(cfg, st.modalSeries.SeriesID)
				series := st.modalSeries
				if entry.info != nil {
					series = entry.info.Series
				}
				title := strings.TrimSpace(series.Name)
				if title == "" {
					title = tr("剧集详情")()
				}
				lobeModalHeader(func() string { return title }, func() bool { return entry.loading }, "series-modal-close", func() string {
					return a.locText("关闭")
				}, closeModal)
				poster := ui.NewMemo(func() *ui.Bitmap {
					_ = cards.Get()
					return a.resolvePosterBitmap(cfg, series.Cover, series.Name)
				})
				ui.Row().Style(s.Width(s.Fill), s.Gap(14), s.Align(s.Start)).Children(func() {
					ui.Box().Style(
						s.Width(92), s.Height(132), s.NoShrink(true), s.Overflow(s.Clip), s.BorderWidth(1),
						theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(s.Radius(8), s.BorderColor(tk.BorderSecondary))
						}),
					).Children(func() {
						ui.Show(func() bool { return poster.Get() != nil }, func() {
							ui.Image(func() ui.ImageSource { return poster.Get() }).Fit(ui.Cover).Style(s.Width(s.Fill), s.Height(s.Fill))
						}, func() {
							ui.Box().Style(
								s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center),
								theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillTertiary) }),
							).Children(func() {
								ui.Icon(lucide.Clapperboard()).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
									return s.Of(s.FontSize(24), s.TextColor(tk.TextQuaternary))
								}))
							})
						})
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
						ui.Text(tr("正在加载分集列表...")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(s.FontSize(13), s.TextColor(tk.TextDescription))
						}))
					})
					return
				}
				if entry.err != nil && !entry.loaded {
					ui.Column().Style(s.Width(s.Fill), s.Padding(24, 0), s.Align(s.Center), s.Justify(s.Center), s.Gap(10)).Children(func() {
						ui.Text(func() string {
							return tr("加载分集列表失败：")() + vodSeriesErrorText(a.settings.language, entry.err)
						}).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(s.FontSize(13), s.TextColor(tk.Error))
						}))
						action.Button(tr("重试"), action.ButtonProps{Variant: action.Primary, Size: theme.Small}).OnClick(func() {
							a.ensureSeriesInfoLoaded(cfg, st.modalSeries, true)
						})
					})
					return
				}
				if !entry.loaded {
					return
				}
				var seasons []source.SeriesSeason
				if entry.info != nil {
					seasons = entry.info.Seasons
				}
				if len(seasons) == 0 {
					ui.Row().Style(s.Width(s.Fill), s.Padding(24, 0), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
						ui.Text(tr("暂无可播放剧集")).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(s.FontSize(13.5), s.TextColor(tk.TextDescription))
						}))
					})
					return
				}
				seasonAt := func() int {
					return min(max(0, seasonIdx.Get()), len(seasons)-1)
				}
				// Only the season pills and the episode list follow the chosen
				// season; the header and poster above stay mounted, so switching
				// seasons neither reloads the poster nor remounts the sheet.
				ui.Dynamic(func() {
					idx := seasonAt()
					ui.ScrollView().Style(s.Width(s.Fill), s.NoShrink(true), s.Direction(s.Horizontal), s.Overflow(s.ScrollX)).Children(func() {
						ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
							for i, season := range seasons {
								season := season
								label := strings.TrimSpace(season.Name)
								if label == "" {
									label = fmt.Sprintf(tr("第 %d 季")(), season.SeasonNumber)
								}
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
				// Localized strings the episode rows reuse are resolved here, in
				// the tracked dynamic, not inside the untracked list body.
				playLabel := tr("播放")()
				episodeFormat := tr("第 %d 集")()
				seasonFor := func(number int) source.SeriesSeason {
					for _, season := range seasons {
						if season.SeasonNumber == number {
							return season
						}
					}
					return seasons[0]
				}
				ui.DynamicOn(func() seriesPickerScope {
					active := seasons[seasonAt()]
					return seriesPickerScope{cfgID: cfg.ID, seriesID: st.modalSeries.SeriesID, season: active.SeasonNumber}
				}, func(scope seriesPickerScope) {
					active := seasonFor(scope.season)
					episodes := active.Episodes
					if len(episodes) == 0 {
						return
					}
					epSelected := ui.NewSignal("")
					rows := make([]seriesEpisodeRow, len(episodes))
					for i, ep := range episodes {
						rows[i] = seriesEpisodeRow{ep: ep, key: fmt.Sprintf("%d\x00%s", i, ep.ID), idx: i}
					}
					list := ui.List(func() []seriesEpisodeRow { return rows }, func(er seriesEpisodeRow) string {
						return er.key
					}, func(er seriesEpisodeRow, r ui.ListRow) {
						ep := er.ep
						epTitle := strings.TrimSpace(ep.Title)
						if epTitle == "" {
							epTitle = fmt.Sprintf(episodeFormat, ep.EpisodeNum)
						}
						row := ui.ButtonBase().Label(func() string { return playLabel + " " + epTitle }).Style(
							s.Direction(s.Horizontal), s.Width(s.Fill), s.Padding(9, 12),
							s.Align(s.Center), s.Justify(s.Start), s.Gap(10), s.Cursor(s.CursorPointer),
							theme.Style(func(tk *theme.Tokens) s.Attr {
								return s.Of(
									s.Radius(tk.BorderRadius), s.Background(tk.FillQuaternary),
									s.Hover(s.Background(tk.FillSecondary)),
									s.Pressed(s.Background(tk.Fill)),
								)
							}),
						)
						row.Children(func() {
							ui.Box().Style(
								s.Padding(2, 7), s.NoShrink(true),
								theme.Style(func(tk *theme.Tokens) s.Attr {
									return s.Of(s.Radius(tk.BorderRadiusXS), s.Background(tk.FillTertiary))
								}),
							).Children(func() {
								ui.Text(func() string { return fmt.Sprintf("E%02d", ep.EpisodeNum) }).Style(
									s.FontSize(11), s.Font("monospace"), s.FontWeight(600), s.SingleLine(true),
									theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.PrimaryText) }),
								)
							})
							ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
								ui.Text(epTitle).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
									return s.Of(s.FontSize(13), s.FontWeight(500), s.TextColor(tk.TextHeading))
								}), s.SingleLine(true))
								if ep.Plot != "" && ep.Plot != plot {
									ui.Text(ep.Plot).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
										return s.Of(s.FontSize(11.5), s.TextColor(tk.TextDescription))
									}), s.SingleLine(true))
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
						row.OnClick(func() {
							a.playSeriesEpisode(cfg.ID, active, r.Index())
						})
					}).OnActivate(func(er seriesEpisodeRow) {
						// Enter with a row chosen, or a double click: play the
						// episode the row carries, even when ids repeat in the season.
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
					_ = list
				})
			})
		})
	})
}
