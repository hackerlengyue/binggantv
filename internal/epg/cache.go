package epg

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
	"binggantv/internal/store/fileops"
)

const (
	defaultCacheTTL  = 6 * time.Hour
	cachePrefix      = "epg-"
	cacheSuffix      = ".xmltv"
	hopsSuffix       = ".hops"
	hopsBackupSuffix = ".hops.bak"
	urlSuffix        = ".url"
	cacheTempPrefix  = ".epg-"
	maxGuideBytes    = maxXMLTVBytes + (1 << 20)
	// maxEPGSidecarBytes bounds the sidecars read back from the cache directory.
	// A .hops sidecar is a small JSON policy map and a .url sidecar is one
	// redacted URL, so anything approaching a megabyte is not ours and is
	// refused before it is read into memory.
	maxEPGSidecarBytes = 1 << 20

	// maxMemoryGuides and maxMemoryProgrammes cap the in-memory guide cache.
	// Disk entries are never evicted by these limits.
	maxMemoryGuides           = 4
	maxMemoryProgrammes       = 400_000
	maxMemoryDescriptionBytes = 64 << 20

	// maxDiskCacheBytes and maxDiskCacheAge bound the disk cache so guides for
	// URLs, headers and proxy routes that are no longer used cannot accumulate
	// without limit. The byte budget covers each guide together with its
	// sidecars. An incoming guide whose entry cannot fit the budget is kept in
	// memory only, so disk usage never exceeds it.
	// APTV's defaults are a 200 MiB quota with a 30-day retention window.
	maxDiskCacheBytes = 200 << 20
	maxDiskCacheAge   = 30 * 24 * time.Hour

	// Bound the DIYP cache by schedule count and estimated retained bytes.
	maxDIYPCacheEntries = 128
	maxDIYPCacheBytes   = 16 << 20
	diypTodayTTL        = 15 * time.Minute
	diypPastTTL         = 24 * time.Hour

	// Disk warmups and network loads share this limit through parsing and
	// index construction, including simultaneous misses on different keys.
	maxConcurrentWarmParses = 2
	// Cold downloads spool to disk before parsing. Bound those scratch files
	// independently so a network stall cannot consume a disk warmup slot.
	maxConcurrentGuideDownloads = 4

	// maxEPGKeyGenEntries bounds the per-key publication counter map. Long
	// 24h EPG/Xtream zapping touches an unbounded number of distinct cache keys
	// (URL, headers, credentials, stream id) and every delete/invalidation adds
	// one, so the map would otherwise grow for the life of the process. The
	// manager prunes counters for keys it no longer tracks and, failing that,
	// resets the map and bumps keyGenEpoch so in-flight work cannot publish.
	maxEPGKeyGenEntries = 4096
)

// maxEPGKeyGen is the effective cap for Manager.keyGen. It is a variable so
// tests can shrink it instead of inserting thousands of keys.
var maxEPGKeyGen = maxEPGKeyGenEntries

var errDIYPResponse = errors.New("XMLTV endpoint returned JSON")

// Manager shares loaded XMLTV guides across lookups.
type Manager struct {
	cacheDir      string
	ttl           time.Duration
	mu            sync.Mutex
	diskMu        sync.RWMutex
	pendingDisk   map[string]chan struct{} // latest scheduled publication per key, guarded by mu
	entries       map[string]*guideEntry
	flights       map[string]*guideFlight
	forcedFlights map[string]*guideFlight
	// maxDiskBytes and maxDiskAge bound the on-disk guide cache. A nonpositive
	// value disables that budget. They are read while diskMu is held and are
	// only changed before the Manager is shared, so tests can inject small
	// limits without racing production lookups.
	maxDiskBytes int64
	maxDiskAge   time.Duration
	// warmups coalesces concurrent disk warmups by cache key, and warmSem bounds
	// how many different keys parse their guide at once.
	warmups     map[string]*guideWarm
	warmSem     chan struct{}
	downloadSem chan struct{}
	// diyp caches parsed DIYP schedules per (URL, channel, date, location) under mu.
	diyp         map[diypScheduleKey]*diypEntry
	diypBytes    int64
	maxDIYPBytes int64 // Immutable after construction.
	// cacheGen is advanced by ClearCache while mu is held. A DIYP fetch records
	// it before its request starts and only publishes its parsed schedule if the
	// generation is still current, so a fetch that was in flight across a clear
	// cannot repopulate the cache the user just emptied.
	cacheGen   uint64
	diypLookup uint64
	// gen is advanced by a full cache clear. keyGen tracks updates and
	// invalidations per key under mu so an older warmup or normal load cannot
	// overwrite a newer result. keyGenEpoch is advanced whenever the whole map is
	// reset (a clear, or the size cap being hit); an in-flight warmup or load
	// records both before it parses, so versions restarting from zero can never
	// alias an older observer's snapshot.
	gen         atomic.Uint64
	keyGenEpoch uint64
	keyGen      map[string]uint64
	// warmDiskHook runs after a disk warmup has parsed its guide and before the
	// result is published, while a warmSem slot is held. warmIndexHook runs after
	// an in-memory index has been built, immediately before that slot is
	// released. mutationHook runs while the cache mutation lock (diskMu) is held,
	// after a delete/clear invalidated memory and before disk files are removed.
	// testRemoveSidecar overrides sidecar removal while diskMu is held so a test
	// can force a removal failure without filesystem permission tricks. They are
	// only set by tests to deterministically observe coalescing, concurrency,
	// cache invalidation and budget accounting.
	warmDiskHook      func()
	warmIndexHook     func()
	mutationHook      func()
	testRemoveSidecar func(path string) error
}

type guideFlight struct {
	done         chan struct{}
	cancel       context.CancelFunc
	waiters      int
	keyGen       uint64
	keyGenEpoch  uint64
	nativeHopsFn func() map[string]string
	// Results are published by closing done.
	entry        *guideEntry
	cached       bool
	cacheValid   bool
	observedHops map[string]string
	err          error
}

// guideWarm coalesces concurrent disk warmups for one cache key: the first
// caller starts the shared parse and the others wait for its result instead of
// each building another in-memory copy. Results are published by closing done.
type guideWarm struct {
	cancel  context.CancelFunc
	done    chan struct{}
	waiters int
	entry   *guideEntry
}

// diypEntry is one parsed DIYP schedule for a single channel and civil date.
// specKey records the endpoint, credentials and proxy route the schedule was
// fetched through; nativeHops records the native proxy decisions that route
// made so a later lookup can reject a schedule from a changed route. Entries
// are immutable after publication.
type diypEntry struct {
	programs      []Programme
	date          time.Time
	fetchedAt     time.Time
	specKey       string
	nativeHops    map[string]string
	retainedBytes int64
	lookup        uint64
}

type diypLookupVersion struct {
	generation uint64
	order      uint64
}

func (m *Manager) beginDIYPLookup() diypLookupVersion {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.diypLookup++
	return diypLookupVersion{generation: m.cacheGen, order: m.diypLookup}
}

// A cached schedule also records the format detected for this source. It
// shares the schedule's bounded lifetime and route identity.
func (m *Manager) hasDetectedDIYP(spec SourceSpec) bool {
	key := diypSpecKey(spec)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range m.diyp {
		if entry.specKey == key {
			return true
		}
	}
	return false
}

type diypScheduleKey struct {
	digest   string
	location *time.Location
}

// cachedDIYPSchedule returns a copy of the cached DIYP schedule for key when it
// is still fresh and still belongs to spec's proxy route. Today's schedule
// expires quickly because it grows through the day; past days are immutable and
// kept for longer. A schedule fetched through a route that is no longer valid is
// dropped instead of being served.
func (m *Manager) cachedDIYPSchedule(spec SourceSpec, key diypScheduleKey, now time.Time) ([]Programme, bool) {
	if spec.CacheValid != nil && !spec.CacheValid() {
		return nil, false
	}
	m.mu.Lock()
	entry := m.diyp[key]
	if entry == nil {
		m.mu.Unlock()
		return nil, false
	}
	ttl := diypScheduleTTL(entry.date, now)
	if now.Sub(entry.fetchedAt) >= ttl {
		m.deleteDIYPScheduleLocked(key)
		m.mu.Unlock()
		return nil, false
	}
	m.mu.Unlock()
	if !warmHopsAllowed(spec, entry.nativeHops) {
		m.mu.Lock()
		if m.diyp[key] == entry {
			m.deleteDIYPScheduleLocked(key)
		}
		m.mu.Unlock()
		return nil, false
	}
	return slices.Clone(entry.programs), true
}

// storeDIYPSchedule caches a parsed DIYP schedule keyed by (URL, channel, date, location),
// evicting the oldest schedules when the bounded cache is full. The schedule is
// bound to spec's transport route so switching proxies can never serve it, and
// to the cache generation captured before its fetch began so a ClearCache that
// ran while the fetch was in flight keeps its result out of the cache.
func (m *Manager) storeDIYPSchedule(key diypScheduleKey, spec SourceSpec, date time.Time, programs []Programme, version diypLookupVersion) {
	if len(programs) == 0 {
		return
	}
	var hops map[string]string
	if spec.NativeHops != nil {
		hops = spec.NativeHops()
	}
	specKey := diypSpecKey(spec)
	size := estimateDIYPBytes(key.digest, specKey, programs, hops)
	if size > m.maxDIYPBytes {
		return
	}
	entry := &diypEntry{
		programs: cloneDIYPCacheProgrammes(programs), date: date, fetchedAt: time.Now(),
		specKey: specKey, nativeHops: maps.Clone(hops), retainedBytes: size, lookup: version.order,
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cacheGen != version.generation {
		return
	}
	if current := m.diyp[key]; current != nil && current.lookup > version.order {
		return
	}
	if m.diyp == nil {
		m.diyp = make(map[diypScheduleKey]*diypEntry)
	}
	m.deleteDIYPScheduleLocked(key)
	m.diyp[key] = entry
	m.diypBytes += size
	for len(m.diyp) > maxDIYPCacheEntries || m.diypBytes > m.maxDIYPBytes {
		var oldestKey diypScheduleKey
		var oldest *diypEntry
		for candidate, entry := range m.diyp {
			if oldest == nil || entry.fetchedAt.Before(oldest.fetchedAt) ||
				(entry.fetchedAt.Equal(oldest.fetchedAt) && candidate.digest < oldestKey.digest) {
				oldestKey, oldest = candidate, entry
			}
		}
		m.deleteDIYPScheduleLocked(oldestKey)
	}
}

func (m *Manager) deleteDIYPScheduleLocked(key diypScheduleKey) {
	if entry := m.diyp[key]; entry != nil {
		m.diypBytes -= entry.retainedBytes
		delete(m.diyp, key)
	}
}

// cloneDIYPCacheProgrammes detaches cached text from its input and shares one
// copy of the channel name across adjacent programmes from the same channel.
func cloneDIYPCacheProgrammes(programs []Programme) []Programme {
	copied := slices.Clone(programs)
	var channelName string
	for i := range copied {
		p := &copied[i]
		p.StartRaw = strings.Clone(p.StartRaw)
		p.StopRaw = strings.Clone(p.StopRaw)
		p.ChannelID = strings.Clone(p.ChannelID)
		if p.ChannelName != channelName {
			channelName = strings.Clone(p.ChannelName)
		}
		p.ChannelName = channelName
		p.Title = strings.Clone(p.Title)
		p.Desc = strings.Clone(p.Desc)
	}
	return copied
}

// estimateDIYPBytes counts programme structs and string payloads, excluding
// allocator overhead and map buckets.
func estimateDIYPBytes(key, specKey string, programs []Programme, hops map[string]string) int64 {
	size := int64(unsafe.Sizeof(diypEntry{})) + int64(len(key)+len(specKey))
	size += int64(len(programs)) * int64(unsafe.Sizeof(Programme{}))
	var channelName string
	for _, p := range programs {
		size += int64(len(p.StartRaw) + len(p.StopRaw) + len(p.ChannelID) + len(p.Title) + len(p.Desc))
		if p.ChannelName != channelName {
			size += int64(len(p.ChannelName))
			channelName = p.ChannelName
		}
	}
	for host, hop := range hops {
		size += int64(2*unsafe.Sizeof(host)) + int64(len(host)+len(hop))
	}
	return size
}

func sameCivilDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.In(a.Location()).Date()
	return ay == by && am == bm && ad == bd
}

// diypCacheKey identifies one channel's DIYP schedule for one civil date and
// location. Civil clocks are converted to instants using the location's rules.
func diypCacheKey(spec SourceSpec, channelName string, date time.Time) diypScheduleKey {
	var scratch [256]byte
	input := appendHashField(scratch[:0], diypSpecKey(spec))
	input = appendHashField(input, channelName)
	input = appendHashField(input, date.Format(time.DateOnly))
	digest := sha256.Sum256(input)
	return diypScheduleKey{digest: "diyp-" + hex.EncodeToString(digest[:]), location: date.Location()}
}

// diypSpecKey identifies the endpoint, credentials and proxy route a DIYP
// schedule belongs to, independent of the channel and civil date.
func diypSpecKey(spec SourceSpec) string {
	var scratch [256]byte
	input := appendHashField(scratch[:0], strings.TrimSpace(spec.URL))
	input = appendHashField(input, "transport:"+strings.TrimSpace(spec.TransportKey))
	input = appendCacheHeaders(input, spec.Headers)
	digest := sha256.Sum256(input)
	return "diypspec-" + hex.EncodeToString(digest[:])
}

// appendHashField adds a length prefix so adjacent values cannot collide
// across their boundary.
func appendHashField(input []byte, value string) []byte {
	input = binary.BigEndian.AppendUint64(input, uint64(len(value)))
	return append(input, value...)
}

// Use the same validation and override order as the outgoing request. The
// additional field keeps old cache entries with ambiguous header casing from
// being reused. Guides without configured headers keep their existing keys.
func appendCacheHeaders(input []byte, headers map[string]string) []byte {
	if len(headers) == 0 {
		return input
	}
	req := &http.Request{Header: make(http.Header)}
	applyEPGHeaders(req, headers)
	input = appendHashField(input, req.Host)
	for _, name := range slices.Sorted(maps.Keys(req.Header)) {
		input = appendHashField(input, name)
		input = appendHashField(input, req.Header.Get(name))
	}
	return input
}

// NewManager creates an EPG manager. An empty cacheDir uses memory only.
// A nonpositive TTL uses six hours.
func NewManager(cacheDir string, ttl time.Duration) *Manager {
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	return &Manager{
		cacheDir: cacheDir, ttl: ttl,
		maxDiskBytes: maxDiskCacheBytes, maxDiskAge: maxDiskCacheAge,
		entries: make(map[string]*guideEntry), flights: make(map[string]*guideFlight),
		forcedFlights: make(map[string]*guideFlight),
		keyGen:        make(map[string]uint64),
		pendingDisk:   make(map[string]chan struct{}),
		warmups:       make(map[string]*guideWarm),
		diyp:          make(map[diypScheduleKey]*diypEntry), maxDIYPBytes: maxDIYPCacheBytes,
		warmSem:     make(chan struct{}, maxConcurrentWarmParses),
		downloadSem: make(chan struct{}, maxConcurrentGuideDownloads),
	}
}

// SetTTL updates the cache expiration duration for subsequent lookups.
func (m *Manager) SetTTL(ttl time.Duration) {
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	m.mu.Lock()
	m.ttl = ttl
	m.mu.Unlock()
}

func (m *Manager) currentTTL() time.Duration {
	m.mu.Lock()
	ttl := m.ttl
	m.mu.Unlock()
	if ttl <= 0 {
		return defaultCacheTTL
	}
	return ttl
}

// warmGuide reports whether spec already has a fresh XMLTV guide in memory or
// on disk. It answers extensionless endpoints from cache without any network
// work, so probing DIYP can no longer starve a warm guide.
func (m *Manager) warmGuide(ctx context.Context, spec SourceSpec) (*guideEntry, bool) {
	if !cacheRouteValid(spec) {
		return nil, false
	}
	key := guideCacheKey(spec)
	m.mu.Lock()
	entry := m.entries[key]
	if entry != nil && time.Since(entry.guide.LoadedAt) >= m.ttl {
		delete(m.entries, key)
		entry = nil
	}
	if entry != nil && (len(entry.nativeHops) == 0 || spec.ValidateHops == nil) {
		entry.lastUsed = time.Now()
		m.mu.Unlock()
		return entry, true
	}
	if entry == nil {
		m.mu.Unlock()
		if m.cacheDir == "" || ctx.Err() != nil {
			return nil, false
		}
		return m.warmFromDisk(ctx, spec, key)
	}
	m.mu.Unlock()
	if !spec.ValidateHops(maps.Clone(entry.nativeHops)) || !cacheRouteValid(spec) {
		return nil, false
	}
	m.mu.Lock()
	if m.entries[key] != entry {
		m.mu.Unlock()
		return nil, false
	}
	entry.lastUsed = time.Now()
	m.mu.Unlock()
	return entry, true
}

// warmFromDisk loads a disk-cached guide into the in-memory cache. Concurrent
// lookups for one key share a single parse, and a semaphore bounds how many
// different keys parse (and build their index) at once so simultaneous misses
// on many huge guides cannot each hold a full index in memory. It also backs the
// explicit XMLTV cache-hit path in runLoad, which must obey the same bound and
// may reuse a warmup already in flight. The cache generation observed before the
// parse decides whether the result may still be published: a ClearCache or
// DeleteCacheEntry that ran while the file was being parsed must not be undone
// by re-inserting the cleared guide.
func (m *Manager) warmFromDisk(ctx context.Context, spec SourceSpec, key string) (*guideEntry, bool) {
	if m.cacheDir == "" || ctx.Err() != nil || !cacheRouteValid(spec) {
		return nil, false
	}
	m.mu.Lock()
	warm := m.warmups[key]
	if warm == nil {
		parseCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		warm = &guideWarm{done: make(chan struct{}), cancel: cancel}
		m.warmups[key] = warm
		go m.runWarm(parseCtx, spec, key, warm, m.gen.Load(), m.keyGen[key], m.keyGenEpoch)
	}
	warm.waiters++
	m.mu.Unlock()
	select {
	case <-warm.done:
		if warm.entry == nil || !warmHopsAllowed(spec, warm.entry.nativeHops) || !cacheRouteValid(spec) {
			return nil, false
		}
		return warm.entry, true
	case <-ctx.Done():
		m.mu.Lock()
		warm.waiters--
		if warm.waiters == 0 {
			if m.warmups[key] == warm {
				delete(m.warmups, key)
			}
			warm.cancel()
		}
		m.mu.Unlock()
		return nil, false
	}
}

func (m *Manager) runWarm(ctx context.Context, spec SourceSpec, key string, warm *guideWarm, gen, keyGen, keyGenEpoch uint64) {
	defer warm.cancel()
	var loaded *guideEntry
	if m.acquireParseSlot(ctx) == nil {
		guide, hops := m.readDisk(ctx, spec, key)
		if m.warmDiskHook != nil {
			m.warmDiskHook()
		}
		if guide != nil && ctx.Err() == nil {
			// The semaphore slot stays held through index construction: building
			// the index allocates a full copy of the guide's lookup tables, so
			// distinct guides must not do it concurrently beyond the same cap as
			// parsing. readDisk already validated these hops against spec.
			guide.SourceURL = spec.URL
			guide.FromCache = true
			loaded = indexGuide(guide)
			loaded.nativeHops = hops
			loaded.lastUsed = time.Now()
			if m.warmIndexHook != nil {
				m.warmIndexHook()
			}
		}
		<-m.warmSem
	}

	cacheValid := loaded != nil && cacheRouteValid(spec)
	m.mu.Lock()
	// Only detach this warmup if it is still the registered one. A cache clear or
	// delete detaches it so lookups that start afterwards cannot join it, and a
	// newer warmup may already be registered under the same key.
	registered := m.warmups[key] == warm
	if registered {
		delete(m.warmups, key)
	}
	// Publish only under both the manager-wide clear generation and this key's
	// publication sequence observed before parsing, so a newer forced refresh
	// or invalidation for key cannot be undone even if its entry was evicted
	// from memory while this warmup was still running. The epoch is checked too:
	// a full keyGen reset restarts counters at zero, so a matching counter alone
	// would let this pre-reset warmup publish after a clear. Discard loaded when
	// superseded so callers (e.g. runLoad) do not republish it either.
	if loaded != nil {
		if !registered || !cacheValid || gen != m.gen.Load() || keyGenEpoch != m.keyGenEpoch || keyGen != m.keyGen[key] {
			loaded = nil
		} else if m.entries[key] == nil {
			m.entries[key] = loaded
			m.enforceMemoryCapLocked(key)
		}
	}
	m.mu.Unlock()

	warm.entry = loaded
	close(warm.done)
}

// acquireParseSlot reserves a shared XMLTV parse slot. The caller releases it
// after parsing and building the index.
func (m *Manager) acquireParseSlot(ctx context.Context) error {
	select {
	case m.warmSem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-m.warmSem
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// warmHopsAllowed reports whether spec's proxy policy still accepts the hop
// metadata recorded for a disk-warmed guide. A guide without hop metadata, or a
// caller without a policy, has nothing to validate. Validators may mutate the
// map they receive, so they always get a clone.
func warmHopsAllowed(spec SourceSpec, hops map[string]string) bool {
	return len(hops) == 0 || spec.ValidateHops == nil || spec.ValidateHops(maps.Clone(hops))
}

func cacheRouteValid(spec SourceSpec) bool {
	return spec.CacheValid == nil || spec.CacheValid()
}

// HasFreshCache reports whether any of specs has a fresh (non-expired)
// cached guide in memory or on disk within maxAge, using each spec's exact
// cache key (never comparing redacted URLs) and respecting spec.CacheValid.
// DIYP schedules are considered source-wide; use HasFreshCacheForChannel to
// scope them to one channel. A nonpositive maxAge reports false.
func (m *Manager) HasFreshCache(specs []SourceSpec, now time.Time, maxAge time.Duration) bool {
	return m.HasFreshCacheForChannel(specs, nil, time.Time{}, now, maxAge)
}

// HasFreshCacheForChannel reports whether any of specs has a fresh cached
// guide the player could serve for ch on day (defaulting to now when
// day.IsZero()) within maxAge. A nil ch keeps the source-wide behavior of
// HasFreshCache.
//
// XMLTV guides are source-wide, but a guide loaded in memory is only accepted
// when it actually carries programmes for ch on day: an XMLTV endpoint can fall
// back to DIYP (and vice versa), so a guide that cannot serve ch must not
// suppress checking the sources that can. DIYP schedules are checked strictly
// for ch's candidate names (tvg-name / name) on day, and every spec is probed
// for them — an XMLTV-looking endpoint that answered with JSON caches the
// schedules its fallback served in the same per-spec DIYP cache. A nonpositive
// maxAge reports false.
func (m *Manager) HasFreshCacheForChannel(specs []SourceSpec, ch model.Channel, day, now time.Time, maxAge time.Duration) bool {
	if maxAge <= 0 {
		return false
	}
	if day.IsZero() {
		day = now
	}
	ttl := m.currentTTL()
	for _, spec := range specs {
		// Lookups always trim the endpoint before keying, so probe the same key.
		spec.URL = strings.TrimSpace(spec.URL)
		if spec.ClientErr != nil || spec.URL == "" {
			continue
		}
		if spec.CacheValid != nil && !spec.CacheValid() {
			continue
		}
		key := guideCacheKey(spec)
		inMem, memFresh := m.hasFreshMemoryGuide(spec, ch, key, day, now, maxAge, ttl)
		if memFresh {
			return true
		}
		// A disk-only guide cannot be matched to ch without parsing it, so its
		// freshness stays source-wide; when the exact same key is already loaded
		// and fresh in memory yet failed the channel/day match, never let its
		// on-disk mtime override that known mismatch.
		if !inMem && m.hasFreshDiskGuide(spec, key, now, maxAge, ttl) {
			return true
		}
		// Every spec can own DIYP schedules: lookups fall back from XMLTV to
		// DIYP when the endpoint answers with JSON, and those schedules are
		// cached under the same spec key.
		if ch == nil {
			if m.hasFreshDIYPSchedule(spec, now, maxAge) {
				return true
			}
			continue
		}
		if m.hasFreshDIYPScheduleForChannel(spec, ch, day, now, maxAge) {
			return true
		}
	}
	return false
}

// hasFreshMemoryGuide checks one spec's in-memory guide for its exact key. It
// returns (freshInMemory, matched): freshInMemory is true when a fresh,
// hop-allowed copy of key already lives in memory (so the caller knows not to
// let an unparsed disk stat override a known channel/day mismatch).
func (m *Manager) hasFreshMemoryGuide(spec SourceSpec, ch model.Channel, key string, day, now time.Time, maxAge, ttl time.Duration) (bool, bool) {
	m.mu.Lock()
	entry := m.entries[key]
	if entry == nil || entry.guide == nil {
		m.mu.Unlock()
		return false, false
	}
	age := now.Sub(entry.guide.LoadedAt)
	hops := maps.Clone(entry.nativeHops)
	m.mu.Unlock()
	if age >= maxAge || age >= ttl {
		return false, false
	}
	if !warmHopsAllowed(spec, hops) {
		return false, false
	}
	if ch == nil {
		return true, true
	}
	programs, _, _ := entry.match(ch)
	programs = ApplyTVGShift(programs, ch[model.KeyTvgShift])
	return true, hasProgrammeOnDay(programs, civilDayStart(day, day.Location()))
}

// The on-disk timestamp is wall time. A file dated after a clock rollback
// would otherwise look fresh for the entire interval until the clock catches up.
func freshGuideFile(info os.FileInfo, now time.Time, maxAge time.Duration) bool {
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxGuideBytes {
		return false
	}
	age := now.Sub(info.ModTime())
	return age >= 0 && age < maxAge
}

// hasFreshDiskGuide checks one spec's on-disk guide without parsing it. The
// guide and its hop sidecar are statted under diskMu so a concurrent commit
// cannot present a partially replaced entry.
func (m *Manager) hasFreshDiskGuide(spec SourceSpec, key string, now time.Time, maxAge, ttl time.Duration) bool {
	if m.cacheDir == "" {
		return false
	}
	name := filepath.Join(m.cacheDir, key)
	m.diskMu.RLock()
	info, err := os.Lstat(name)
	if err != nil || !freshGuideFile(info, now, min(maxAge, ttl)) {
		m.diskMu.RUnlock()
		return false
	}
	// If an interrupted no-hops rewrite left a .hops.bak file behind, fail
	// closed rather than treating the guide as having no proxy hop restrictions.
	if _, bakErr := os.Lstat(name + hopsBackupSuffix); !errors.Is(bakErr, os.ErrNotExist) {
		m.diskMu.RUnlock()
		return false
	}
	var hops map[string]string
	if data, err := readEPGSidecar(name + hopsSuffix); err == nil {
		if json.Unmarshal(data, &hops) != nil {
			m.diskMu.RUnlock()
			return false
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		m.diskMu.RUnlock()
		return false
	}
	m.diskMu.RUnlock()
	return warmHopsAllowed(spec, hops)
}

// hasFreshDIYPSchedule checks whether any cached DIYP schedule fetched through
// spec's transport route covers now's civil day and is still fresh.
func (m *Manager) hasFreshDIYPSchedule(spec SourceSpec, now time.Time, maxAge time.Duration) bool {
	specKey := diypSpecKey(spec)
	m.mu.Lock()
	var candidates []map[string]string
	for _, entry := range m.diyp {
		if entry == nil || entry.specKey != specKey || entry.date.Location() != now.Location() || !sameCivilDay(entry.date, now) {
			continue
		}
		age := now.Sub(entry.fetchedAt)
		if age >= maxAge || age >= diypTodayTTL {
			continue
		}
		candidates = append(candidates, entry.nativeHops)
	}
	m.mu.Unlock()
	for _, hops := range candidates {
		if warmHopsAllowed(spec, hops) {
			return true
		}
	}
	return false
}

// hasFreshDIYPScheduleForChannel checks only the exact per-(URL, channel, date)
// entries for ch's candidate names on day. Unlike hasFreshDIYPSchedule it never
// accepts another channel's schedule, so one channel cached for a source cannot
// suppress another channel's foreground refresh for that day. A schedule must
// overlap the shifted request window and meet the cache TTL. For today's
// schedule, the foreground interval can shorten that TTL.
func (m *Manager) hasFreshDIYPScheduleForChannel(spec SourceSpec, ch model.Channel, day, now time.Time, maxAge time.Duration) bool {
	shift, _ := parseTVGShift(ch[model.KeyTvgShift])
	dayStart := civilDayStart(day, day.Location())
	start, end := dayStart.Add(-shift), addCivilDays(dayStart, 1).Add(-shift)
	// The provider's day is the requester's day shifted by tvg-shift and can
	// span two civil dates, exactly like lookupDIYP's request window.
	firstDate := civilDayStart(start, start.Location())
	lastDate := civilDayStart(end.Add(-time.Nanosecond), end.Location())
	requestIsToday := sameCivilDay(dayStart, now)
	specKey := diypSpecKey(spec)
	for _, candidate := range diypChannelNames(ch) {
		for date := firstDate; !date.After(lastDate); date = addCivilDays(date, 1) {
			window := diypScheduleTTL(date, now)
			// The shifted provider day may be yesterday on the requester's
			// clock while still being today's growing schedule, so the
			// foreground interval caps its TTL too.
			if (sameCivilDay(date, now) || requestIsToday) && (maxAge <= 0 || maxAge < window) {
				window = maxAge
			}
			key := diypCacheKey(spec, candidate.value, date)
			m.mu.Lock()
			entry := m.diyp[key]
			var hops map[string]string
			var programs []Programme
			fresh := false
			if entry != nil && entry.specKey == specKey && sameCivilDay(entry.date, date) {
				if now.Sub(entry.fetchedAt) < window {
					hops = entry.nativeHops
					programs = entry.programs
					fresh = true
				}
			}
			m.mu.Unlock()
			if fresh && hasProgrammeInInterval(programs, start, end) && warmHopsAllowed(spec, hops) {
				return true
			}
		}
	}
	return false
}

// diypScheduleTTL is how long a cached DIYP schedule for scheduleDay stays
// servable at now. Today's schedule grows through the day, so it expires
// quickly; a past day's schedule never changes once it aired, so it is kept for
// the much longer past-day TTL. cachedDIYPSchedule and the foreground freshness
// probe share this rule so they always agree on whether an entry is servable.
func diypScheduleTTL(scheduleDay, now time.Time) time.Duration {
	if sameCivilDay(scheduleDay, now) {
		return diypTodayTTL
	}
	return diypPastTTL
}

// hasProgrammeOnDay reports whether any programme overlaps the civil day
// beginning at day, using the same rule as programmesOnDay without allocating
// the filtered slice.
func hasProgrammeOnDay(programs []Programme, day time.Time) bool {
	return hasProgrammeInInterval(programs, day, addCivilDays(day, 1))
}

func hasProgrammeInInterval(programs []Programme, start, end time.Time) bool {
	for i, p := range programs {
		if p.Start.IsZero() || !p.Start.Before(end) {
			continue
		}
		if stop := EffectiveStopSorted(programs, i); !stop.IsZero() && !stop.After(start) {
			continue
		}
		return true
	}
	return false
}

func (m *Manager) loadGuide(ctx context.Context, client *http.Client, spec SourceSpec) (*guideEntry, bool, error) {
	key := guideCacheKey(spec)
	flights := m.guideFlights(spec.ForceRefresh)
	for retried := false; ; {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		cacheAllowed := !spec.ForceRefresh && cacheRouteValid(spec)
		m.mu.Lock()
		entry := m.entries[key]
		if entry != nil && time.Since(entry.guide.LoadedAt) >= m.ttl {
			delete(m.entries, key)
			entry = nil
		}
		if cacheAllowed && entry != nil {
			if len(entry.nativeHops) == 0 || spec.ValidateHops == nil {
				entry.lastUsed = time.Now()
				m.mu.Unlock()
				return entry, true, nil
			}
			m.mu.Unlock()
			valid := spec.ValidateHops(maps.Clone(entry.nativeHops))
			cacheAllowed = cacheRouteValid(spec)
			m.mu.Lock()
			if m.entries[key] != entry {
				m.mu.Unlock()
				continue
			}
			if valid && cacheAllowed {
				entry.lastUsed = time.Now()
				m.mu.Unlock()
				return entry, true, nil
			}
			// The cached guide belongs to a proxy configuration that is no
			// longer valid; drop it from memory now so no concurrent lookup can
			// use it. The serialized invalidation that follows bumps the
			// generation again while holding diskMu, so a lookup starting in
			// between cannot reload the file before it is removed.
			if !valid {
				m.deleteEntryLocked(key)
				m.mu.Unlock()
				m.invalidateEntry(key)
				m.mu.Lock()
			}
		}
		flight := flights[key]
		if flight != nil && flight.nativeHopsFn != nil && spec.ValidateHops != nil {
			m.mu.Unlock()
			liveHops := flight.nativeHopsFn()
			valid := len(liveHops) == 0 || spec.ValidateHops(maps.Clone(liveHops))
			m.mu.Lock()
			if flights[key] != flight {
				m.mu.Unlock()
				continue
			}
			if !valid {
				// Existing waiters can finish, but only the replacement may cache its result.
				flight = nil
			}
		}
		owner := flight == nil
		if owner {
			loadCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			flight = &guideFlight{done: make(chan struct{}), cancel: cancel, keyGen: m.keyGen[key], keyGenEpoch: m.keyGenEpoch, nativeHopsFn: spec.NativeHops}
			flights[key] = flight
			spec.Headers = maps.Clone(spec.Headers)
			go m.runLoad(loadCtx, client, spec, key, flight)
		}
		flight.waiters++
		m.mu.Unlock()

		select {
		case <-flight.done:
			if flight.cached && !cacheRouteValid(spec) {
				continue
			}
			if !owner && spec.ValidateHops != nil {
				drifted := (flight.err == nil && !flight.cacheValid) ||
					(len(flight.observedHops) > 0 && !spec.ValidateHops(maps.Clone(flight.observedHops)))
				if drifted {
					if !retried {
						retried = true
						continue
					}
					if flight.err == nil {
						return nil, false, errors.New("XMLTV proxy changed during lookup")
					}
				}
			}
			return flight.entry, flight.cached, flight.err
		case <-ctx.Done():
			m.mu.Lock()
			flight.waiters--
			if flight.waiters == 0 {
				if flights[key] == flight {
					delete(flights, key)
				}
				flight.cancel()
			}
			m.mu.Unlock()
			return nil, false, ctx.Err()
		}
	}
}

func (m *Manager) guideFlights(forceRefresh bool) map[string]*guideFlight {
	if forceRefresh {
		return m.forcedFlights
	}
	return m.flights
}

func (m *Manager) runLoad(ctx context.Context, client *http.Client, spec SourceSpec, key string, flight *guideFlight) {
	defer flight.cancel()
	// Cache hits load through the shared warmup path, so XML parsing AND index
	// construction stay behind warmSem like every other disk warmup, and a
	// concurrent warmup for the same key is reused instead of parsed again.
	var entry *guideEntry
	var hops map[string]string
	var pending string
	if !spec.ForceRefresh {
		entry, _ = m.warmFromDisk(ctx, spec, key)
	}
	if entry != nil {
		flight.cached = true
		hops = entry.nativeHops
	} else {
		// Keep the slot until the closed spool is published or removed. Slow
		// disk writes then cannot queue unbounded files behind diskMu.
		select {
		case m.downloadSem <- struct{}{}:
			defer func() { <-m.downloadSem }()
			entry, pending, flight.err = m.loadNetworkGuide(ctx, client, spec)
		case <-ctx.Done():
			flight.err = ctx.Err()
		}
		if pending != "" {
			defer removeCacheFile(pending)
		}
		if flight.nativeHopsFn != nil {
			// Failed requests can also have reached a hop whose proxy has changed.
			hops = maps.Clone(flight.nativeHopsFn())
		}
	}
	flight.entry = entry
	flight.observedHops = hops
	flight.cacheValid = entry != nil && cacheRouteValid(spec)
	fetched := flight.cacheValid && !flight.cached
	if fetched {
		entry.nativeHops = hops
	}

	var diskDone chan struct{}
	flights := m.guideFlights(spec.ForceRefresh)
	m.mu.Lock()
	// A clear or cancellation may have invalidated this flight while it was loading.
	if flights[key] == flight {
		delete(flights, key)
		// The epoch check catches a keyGen map reset: counters restart at zero,
		// so a pre-reset flight could otherwise match a newer counter value.
		publish := fetched && flight.keyGenEpoch == m.keyGenEpoch && flight.keyGen == m.keyGen[key]
		if publish {
			now := time.Now()
			for expiredKey, entry := range m.entries {
				if now.Sub(entry.guide.LoadedAt) >= m.ttl {
					delete(m.entries, expiredKey)
				}
			}
			flight.entry.lastUsed = now
			m.entries[key] = flight.entry
			m.enforceMemoryCapLocked(key)
			if m.cacheDir != "" {
				diskDone = make(chan struct{})
				m.pendingDisk[key] = diskDone
			}
			m.bumpKeyGenLocked(key)
			// A forced refresh can supersede a concurrent normal load that
			// finished first. Keep its counter current only if it was valid
			// before this publication and the bump did not reset the map.
			if forced := m.forcedFlights[key]; forced != nil &&
				forced.keyGenEpoch == m.keyGenEpoch && forced.keyGenEpoch == flight.keyGenEpoch && forced.keyGen == flight.keyGen {
				forced.keyGen = m.keyGen[key]
			}
		}
	}
	m.mu.Unlock()
	close(flight.done)
	if diskDone == nil {
		return
	}
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	m.mu.Lock()
	current := m.pendingDisk[key] == diskDone
	m.mu.Unlock()
	if current {
		staged := m.stageGuideCacheFile(pending)
		if staged == "" {
			_ = m.removeCacheFilesLocked(key)
		} else {
			m.publishCacheFilesLocked(key, staged, spec.URL, hops)
			_ = removeCacheFile(staged)
		}
	}
	m.mu.Lock()
	if m.pendingDisk[key] == diskDone {
		delete(m.pendingDisk, key)
	}
	close(diskDone)
	m.mu.Unlock()
}

// loadNetworkGuide stages the download before taking a slot for parsing and indexing.
func (m *Manager) loadNetworkGuide(ctx context.Context, client *http.Client, spec SourceSpec) (*guideEntry, string, error) {
	started := time.Now()
	file, err := downloadGuide(ctx, client, spec)
	if err != nil {
		return nil, "", err
	}
	keepFile := false
	defer func() {
		file.Close()
		if !keepFile {
			_ = removeCacheFile(file.Name())
		}
	}()

	if err := m.acquireParseSlot(ctx); err != nil {
		return nil, "", err
	}
	entry, err := func() (*guideEntry, error) {
		defer func() { <-m.warmSem }()
		guide, err := readGuideResponse(ctx, file, started)
		if guide == nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		guide.SourceURL = spec.URL
		entry := indexGuide(guide)
		if m.warmIndexHook != nil {
			m.warmIndexHook()
		}
		return entry, err
	}()
	if err != nil || entry == nil {
		return entry, "", err
	}
	if m.cacheDir != "" {
		info, err := file.Stat()
		if err == nil && (m.maxDiskBytes <= 0 || info.Size() <= m.maxDiskBytes-int64(len(RedactURL(spec.URL)))-hopsSidecarBytes(spec)) {
			keepFile = true
			return entry, file.Name(), nil
		}
	}
	return entry, "", nil
}

// enforceMemoryCapLocked evicts the least recently used in-memory guides past
// maxMemoryGuides or maxMemoryProgrammes. Only memory entries are dropped; the
// corresponding disk files stay available for rescanning.
func (m *Manager) enforceMemoryCapLocked(keep string) {
	if len(m.entries) == 0 {
		return
	}
	total, descriptions := 0, 0
	for _, entry := range m.entries {
		total += entry.programmes
		descriptions += entry.guide.descriptionBytes
	}
	for len(m.entries) > maxMemoryGuides || total > maxMemoryProgrammes || descriptions > maxMemoryDescriptionBytes {
		victim := ""
		var oldest time.Time
		for key, entry := range m.entries {
			if key == keep {
				continue
			}
			if victim == "" || entry.lastUsed.Before(oldest) {
				victim, oldest = key, entry.lastUsed
			}
		}
		if victim == "" {
			return
		}
		total -= m.entries[victim].programmes
		descriptions -= m.entries[victim].guide.descriptionBytes
		delete(m.entries, victim)
	}
}

func guideCacheKey(spec SourceSpec) string {
	var scratch [256]byte
	input := scratch[:0]
	input = appendHashField(input, spec.URL)
	input = appendHashField(input, "transport:"+strings.TrimSpace(spec.TransportKey))
	input = appendHashField(input, spec.MergeMemberID)
	if strings.EqualFold(spec.Kind, formatXtream) {
		input = appendHashField(input, formatXtream)
		input = appendHashField(input, spec.Username)
		input = appendHashField(input, spec.Password)
		input = appendHashField(input, spec.StreamID)
	} else {
		input = appendHashField(input, "")
	}
	input = appendCacheHeaders(input, spec.Headers)
	digest := sha256.Sum256(input)
	return cachePrefix + hex.EncodeToString(digest[:]) + cacheSuffix
}

func (m *Manager) readDisk(ctx context.Context, spec SourceSpec, key string) (*Guide, map[string]string) {
	if m.cacheDir == "" || ctx.Err() != nil {
		return nil, nil
	}
	ttl := m.currentTTL()
	name := filepath.Join(m.cacheDir, key)

	// Hold diskMu.RLock only across opening the guide file and snapshotting its
	// paired hop sidecar so a concurrent disk commit on this Manager cannot
	// tear (guide, hops), while XMLTV parsing proceeds unlocked.
	m.diskMu.RLock()
	m.mu.Lock()
	pending := m.pendingDisk[key] != nil
	m.mu.Unlock()
	if pending {
		m.diskMu.RUnlock()
		return nil, nil
	}

	info, err := os.Lstat(name)
	if err != nil || !freshGuideFile(info, time.Now(), ttl) {
		m.diskMu.RUnlock()
		return nil, nil
	}
	file, err := openReadShareDelete(name)
	if err != nil {
		m.diskMu.RUnlock()
		return nil, nil
	}
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) {
		m.diskMu.RUnlock()
		file.Close()
		return nil, nil
	}
	// Fail closed if a prior process crashed while staging a no-hops sidecar
	// removal: the on-disk guide may still belong to the backed-up .hops policy.
	if _, bakErr := os.Lstat(name + hopsBackupSuffix); !errors.Is(bakErr, os.ErrNotExist) {
		m.diskMu.RUnlock()
		file.Close()
		return nil, nil
	}
	hopsPath := name + hopsSuffix
	hopsInfoBefore, hopsStatBeforeErr := os.Lstat(hopsPath)
	var hops map[string]string
	if data, err := readEPGSidecar(hopsPath); err == nil {
		if json.Unmarshal(data, &hops) != nil {
			m.diskMu.RUnlock()
			file.Close()
			return nil, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		m.diskMu.RUnlock()
		file.Close()
		return nil, nil
	}
	// Cross-process guard: ensure neither the XMLTV guide nor its hop sidecar
	// was swapped out by another process between open and sidecar read.
	current, err := os.Lstat(name)
	if err != nil || !os.SameFile(info, current) {
		m.diskMu.RUnlock()
		file.Close()
		return nil, nil
	}
	hopsInfoAfter, hopsStatAfterErr := os.Lstat(hopsPath)
	if _, err := os.Lstat(name + hopsBackupSuffix); !errors.Is(err, os.ErrNotExist) ||
		(hopsStatBeforeErr == nil) != (hopsStatAfterErr == nil) ||
		(hopsStatBeforeErr == nil && !os.SameFile(hopsInfoBefore, hopsInfoAfter)) {
		m.diskMu.RUnlock()
		file.Close()
		return nil, nil
	}
	m.diskMu.RUnlock()
	defer file.Close()

	// A plain-XML *os.File implements io.ReadSeeker, so ParseXMLTV streams it
	// without a replay copy and only rewinds for a malformed guide.
	guide, err := parseXMLTVSeekable(ctx, file, 0, maxXMLTVBytes, time.Now())
	if err != nil {
		return nil, nil
	}
	if len(hops) > 0 && spec.ValidateHops != nil && !spec.ValidateHops(maps.Clone(hops)) {
		return nil, nil
	}
	guide.LoadedAt = info.ModTime()
	return guide, hops
}

// commitDiskLocked publishes a completed download. The caller serializes the
// call (it must not hold m.mu, which is not needed for disk work). The cached
// guide and its hop sidecar stay paired and non-destructive: if publishing the
// guide fails after updating the hop sidecar, the previous hop sidecar is
// restored so disk state never pairs an old guide with new hop metadata.
func (m *Manager) commitDiskLocked(key, pending, sourceURL string, hops map[string]string) {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	m.publishCacheFilesLocked(key, pending, sourceURL, hops)
}

// publishCacheFilesLocked writes the hop sidecar and renames the staged guide
// into place. The caller holds diskMu. The sidecar is staged at a unique temp
// path first so a crash cannot leave a half-written file for the next reader.
// A guide whose entry (guide plus sidecars) cannot fit the disk byte budget by
// itself is kept in memory only: its temp file is removed instead of being
// published, so the cache never exceeds its hard disk limit. Sidecars from an
// earlier entry under the same key that this write does not publish — the URL
// sidecar, unknown extensions, and a hop sidecar the replacement has no
// metadata for — are removed before that budget check, and any that cannot be
// removed are counted at their exact on-disk size. The check therefore sees the
// key's real committed footprint (guide plus every surviving sidecar) before
// anything is renamed into place.
func (m *Manager) publishCacheFilesLocked(key, pending, sourceURL string, hops map[string]string) {
	dst := filepath.Join(m.cacheDir, key)
	hopsPath := dst + hopsSuffix
	urlPath := dst + urlSuffix

	var hopsData []byte
	if len(hops) > 0 {
		data, err := json.Marshal(hops)
		if err != nil {
			return
		}
		hopsData = data
	}
	var urlData []byte
	if sourceURL != "" {
		urlData = []byte(RedactURL(sourceURL))
	}

	var pendingSize int64
	if m.maxDiskBytes > 0 {
		info, err := os.Lstat(pending)
		if err != nil || !info.Mode().IsRegular() {
			_ = removeCacheFile(pending)
			return
		}
		pendingSize = info.Size()
	}

	baseBytes := pendingSize + int64(len(hopsData)) + int64(len(urlData))
	if m.maxDiskBytes > 0 && baseBytes > m.maxDiskBytes {
		// Reject before touching any existing guide or sidecar on disk so an
		// over-budget rewrite never strips the old guide's proxy hop metadata.
		_ = removeCacheFile(pending)
		m.pruneDiskCacheLocked("")
		return
	}

	// pruneDiskCacheLocked never evicts the key just written, so anything left
	// over from an earlier entry under this key inflates the committed footprint
	// beyond what pruning can ever recover. Remove obsolete non-hop sidecars
	// and check the full budget BEFORE modifying the existing .hops sidecar.
	retained := m.removeObsoleteSidecarsLocked(key, urlData != nil)
	if m.maxDiskBytes > 0 && baseBytes+retained > m.maxDiskBytes {
		_ = removeCacheFile(pending)
		m.pruneDiskCacheLocked("")
		return
	}

	// Stage sidecars in independent exclusive temp files so publication never
	// follows or truncates an existing link at the final sidecar name.
	// The key includes the source URL. Publish its diagnostic sidecar first:
	// if a lock leaves a larger previous URL file in place, the guide must
	// not be committed under a budget calculated from the shorter new URL.
	published := false
	if urlData != nil {
		stagedURL, err := stageSidecar(m.cacheDir, urlData)
		if err != nil {
			return
		}
		if err := fileops.Replace(stagedURL, urlPath); err != nil {
			_ = removeCacheFile(stagedURL)
			return
		}
		defer func() {
			if !published {
				if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
					_ = removeCacheFile(urlPath)
				}
			}
		}()
	}
	var stagedHops string
	if len(hopsData) > 0 {
		var err error
		stagedHops, err = stageSidecar(m.cacheDir, hopsData)
		if err != nil {
			return
		}
		defer removeCacheFile(stagedHops)
	}
	backup := dst + hopsBackupSuffix
	old, statErr := os.Lstat(hopsPath)
	hasOld := statErr == nil
	if (statErr != nil && !errors.Is(statErr, os.ErrNotExist)) || (hasOld && !old.Mode().IsRegular()) {
		return
	}
	if m.testRemoveSidecar != nil && hasOld && stagedHops == "" {
		if err := m.testRemoveSidecar(hopsPath); err != nil {
			return
		}
	}
	_, markerErr := os.Lstat(backup)
	interrupted := markerErr == nil
	if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
		return
	}
	// An interrupted update keeps its marker until both replacements succeed.
	// Moving the old hops preserves even unreadable or oversized metadata.
	if hasOld {
		if err := fileops.Replace(hopsPath, backup); err != nil {
			return
		}
	} else if stagedHops != "" && !interrupted {
		marker, err := os.OpenFile(backup, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		if err := marker.Close(); err != nil {
			return
		}
	}
	restore := func() {
		if interrupted {
			return
		}
		if hasOld {
			_ = fileops.Replace(backup, hopsPath)
		} else if stagedHops != "" {
			if err := removeCacheFile(hopsPath); err == nil || errors.Is(err, os.ErrNotExist) {
				_ = removeCacheFile(backup)
			}
		}
	}
	if stagedHops != "" {
		if err := fileops.Replace(stagedHops, hopsPath); err != nil {
			restore()
			return
		}
	}
	if err := fileops.Replace(pending, dst); err != nil {
		restore()
		return
	}
	published = true
	_ = removeCacheFile(backup)
	m.pruneDiskCacheLocked(key)
}

// removeObsoleteSidecarsLocked deletes every regular file named after key that
// this commit does not publish, returning the total size of any it could not
// remove. Both .hops and .hops.bak are left to the commit's transactional
// replace so a failed guide rename can still roll back and fail closed. The
// caller holds diskMu.
func (m *Manager) removeObsoleteSidecarsLocked(key string, keepURL bool) int64 {
	entries, err := os.ReadDir(m.cacheDir)
	if err != nil {
		return 0
	}
	prefix := key + "."
	var retained int64
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if name == key+hopsSuffix || name == key+hopsBackupSuffix || (name == key+urlSuffix && keepURL) {
			continue
		}
		if err := removeCacheFile(filepath.Join(m.cacheDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			if info, infoErr := entry.Info(); infoErr == nil {
				retained += info.Size()
			}
		}
	}
	return retained
}

// pruneDiskCacheLocked enforces the disk cache's age and byte budgets after a
// new guide was published. The caller holds diskMu, so deleting a guide and its
// sidecars is atomic with respect to readers. Byte accounting covers each guide
// together with every sidecar named after it. keepKey is the entry just written
// and is never evicted; its exact full footprint (guide plus ALL its sidecars)
// is always part of totalBytes, and only the oldest OTHER keys are evicted
// until the total fits the budget. publishCacheFilesLocked only publishes an
// entry that fits the budget by itself (after dropping retained sidecars), so
// trimming the other entries always reaches the budget.
func (m *Manager) pruneDiskCacheLocked(keepKey string) {
	if m.cacheDir == "" {
		return
	}
	entries, err := os.ReadDir(m.cacheDir)
	if err != nil {
		return
	}
	type diskGuide struct {
		key     string
		size    int64
		modTime time.Time
	}
	guides := make([]diskGuide, 0, len(entries))
	type sidecar struct {
		name string
		size int64
	}
	sidecars := make(map[string][]sidecar)
	var backupKeys []string
	for _, entry := range entries {
		name := entry.Name()
		isGuide := isGuideCacheFile(entry)
		base, isSidecar := guideSidecarKey(name)
		if !isGuide && (!isSidecar || !(entry.Type().IsRegular() || entry.Type()&os.ModeSymlink != 0)) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if isGuide {
			guides = append(guides, diskGuide{key: name, size: info.Size(), modTime: info.ModTime()})
		} else {
			sidecars[base] = append(sidecars[base], sidecar{name, info.Size()})
			if name == base+hopsBackupSuffix {
				backupKeys = append(backupKeys, base)
			}
		}
	}
	for _, base := range backupKeys {
		if _, err := os.Lstat(filepath.Join(m.cacheDir, base)); errors.Is(err, os.ErrNotExist) {
			_ = removeCacheFile(filepath.Join(m.cacheDir, base+hopsBackupSuffix))
		}
	}

	// Use the same directory snapshot for all evictions. Only count bytes as
	// reclaimed once their file is gone, including when a scanner holds a sidecar.
	evict := func(guide diskGuide) int64 {
		m.mu.Lock()
		if m.pendingDisk[guide.key] == nil {
			m.deleteEntryLocked(guide.key)
		}
		m.mu.Unlock()
		if err := removeCacheFile(filepath.Join(m.cacheDir, guide.key)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0
		}
		removed := guide.size
		for _, file := range sidecars[guide.key] {
			if err := removeCacheFile(filepath.Join(m.cacheDir, file.name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				removed -= file.size
			}
		}
		return removed
	}
	var total int64
	others := guides[:0]
	for _, guide := range guides {
		for _, file := range sidecars[guide.key] {
			guide.size += file.size
		}
		total += guide.size
		if guide.key != keepKey {
			others = append(others, guide)
		}
	}
	guides = others
	slices.SortFunc(guides, func(a, b diskGuide) int {
		if order := a.modTime.Compare(b.modTime); order != 0 {
			return order
		}
		return strings.Compare(a.key, b.key)
	})

	// Expire entries past the age budget first. The oldest-first order keeps the
	// second pass's eviction order identical to plain LRU by modification time.
	now := time.Now()
	live := guides[:0]
	for _, guide := range guides {
		if m.maxDiskAge > 0 && now.Sub(guide.modTime) > m.maxDiskAge {
			total -= evict(guide)
			continue
		}
		live = append(live, guide)
	}
	if m.maxDiskBytes <= 0 {
		return
	}
	for _, guide := range live {
		if total <= m.maxDiskBytes {
			break
		}
		total -= evict(guide)
	}
}

// guideSidecarKey strips the complete suffix of a guide sidecar.
func guideSidecarKey(name string) (string, bool) {
	const keyLength = len(cachePrefix) + 2*sha256.Size + len(cacheSuffix)
	if len(name) <= keyLength+1 || name[keyLength] != '.' {
		return "", false
	}
	base := name[:keyLength]
	return base, isValidGuideCacheName(base)
}

func stageSidecar(dir string, data []byte) (string, error) {
	file, err := os.CreateTemp(dir, cacheTempPrefix+"*")
	if err != nil {
		return "", err
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = removeCacheFile(file.Name())
		return "", err
	}
	return file.Name(), nil
}

func removeCacheFile(path string) error {
	return fileops.Retry(func() error { return os.Remove(path) })
}

func downloadGuide(ctx context.Context, client *http.Client, spec SourceSpec) (*os.File, error) {
	endpoint, err := parseEndpoint(spec.URL)
	if err != nil {
		return nil, err
	}
	body, err := openResponse(ctx, client, endpoint, spec.Headers)
	if err != nil {
		return nil, err
	}
	defer body.Close()

	// Use scratch outside the cache so ClearCache can run during downloads and
	// guides larger than the configured cache budget can still be parsed.
	file, err := os.CreateTemp("", "kankan-xmltv-*")
	if err != nil {
		return nil, err
	}
	written, err := io.Copy(file, io.LimitReader(body, maxGuideBytes+1))
	if err == nil && written > maxGuideBytes {
		err = errXMLTVResponseTooLarge
	}
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		file.Close()
		_ = os.Remove(file.Name())
		return nil, err
	}
	return file, nil
}

// Move the closed private download into the cache directory. A copy is
// necessary only when the scratch and cache directories cannot share a rename.
func (m *Manager) stageGuideCacheFile(path string) string {
	if path == "" || os.MkdirAll(m.cacheDir, 0700) != nil {
		return ""
	}
	name := filepath.Join(m.cacheDir, cacheTempPrefix+rand.Text())
	if os.Rename(path, name) == nil {
		return name
	}
	src, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer src.Close()
	dst, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return ""
	}
	_, err = io.Copy(dst, src)
	if errors.Join(err, dst.Close()) == nil {
		return name
	}
	_ = removeCacheFile(name)
	return ""
}

// hopsSidecarBytes projects the size of the hop sidecar a commit for spec will
// write. The metadata is finalized by the request itself, so this is a
// reservation only: publishCacheFilesLocked measures the exact bytes before it
// publishes. A route that gains hops mid-request can therefore only make the
// commit more conservative, never over-budget.
func hopsSidecarBytes(spec SourceSpec) int64 {
	if spec.NativeHops == nil {
		return 0
	}
	hops := spec.NativeHops()
	if len(hops) == 0 {
		return 0
	}
	data, err := json.Marshal(hops)
	if err != nil {
		return 0
	}
	return int64(len(data))
}

func readGuideResponse(ctx context.Context, body io.Reader, started time.Time) (*Guide, error) {
	var seekable io.ReadSeeker
	var startPos int64
	if rs, ok := body.(io.ReadSeeker); ok {
		if pos, err := rs.Seek(0, io.SeekCurrent); err == nil {
			seekable, startPos = rs, pos
		}
	}
	reader, closeReader, err := openEPGReader(cancelReader{ctx, body})
	if err != nil {
		return nil, err
	}
	defer closeReader()
	first, skipped, ok, err := skipLeadingSpaceAndBOM(reader, maxXMLTVBytes)
	if err != nil {
		return nil, err
	}
	if ok && (first == '{' || first == '[') {
		return nil, errDIYPResponse
	}
	if ok && first == '<' {
		prefix, err := reader.Peek(htmlResponsePrefixSize)
		if hasHTMLDocumentPrefix(prefix) {
			return nil, errUnexpectedHTMLResponse
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
	}
	if seekable != nil {
		if _, err := seekable.Seek(startPos, io.SeekStart); err != nil {
			return nil, err
		}
		return parseXMLTVSeekable(ctx, seekable, startPos, maxXMLTVBytes, started)
	}
	return parseXMLTVWithLimit(reader, maxXMLTVBytes-skipped, started)
}

// readEPGSidecar reads one guide sidecar (.hops or .url). Sidecar names live in
// the cache directory next to entries the application enumerates, so the read is
// hardened against a hostile file placed there: symlinks and every non-regular
// entry are rejected by an initial Lstat, the size is bounded before any
// allocation, and the opened file is confirmed to be the same inode that was
// statted so the path cannot be swapped between the check and the read.
func readEPGSidecar(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("epg: sidecar %q is not a regular file", path)
	}
	if info.Size() > maxEPGSidecarBytes {
		return nil, fmt.Errorf("epg: sidecar %q exceeds %d bytes", path, maxEPGSidecarBytes)
	}
	file, err := openEPGSidecarFile(path)
	if err != nil {
		// A sidecar observed by Lstat is not optional if it vanishes during open.
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("epg: sidecar %q disappeared while opening", path)
		}
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return nil, fmt.Errorf("epg: sidecar %q changed while opening", path)
	}
	if opened.Size() > maxEPGSidecarBytes {
		return nil, fmt.Errorf("epg: sidecar %q exceeds %d bytes", path, maxEPGSidecarBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxEPGSidecarBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxEPGSidecarBytes {
		return nil, fmt.Errorf("epg: sidecar %q exceeds %d bytes", path, maxEPGSidecarBytes)
	}
	return data, nil
}

// CacheEntry describes one cached EPG XMLTV guide on disk or in memory.
type CacheEntry struct {
	Key       string
	SourceURL string
	Size      int64
	UpdatedAt time.Time
}

func isValidGuideCacheName(name string) bool {
	key, ok := strings.CutPrefix(name, cachePrefix)
	if !ok {
		return false
	}
	key, ok = strings.CutSuffix(key, cacheSuffix)
	if !ok || len(key) != 2*sha256.Size {
		return false
	}
	_, err := hex.DecodeString(key)
	return err == nil
}

func isGuideCacheFile(entry os.DirEntry) bool {
	return entry.Type().IsRegular() && isValidGuideCacheName(entry.Name())
}

// isCacheTempFile reports a download scratch file left behind by an interrupted
// write. Temp names never match a cache key, so CacheStats and
// ListCacheEntries ignore them and only ClearCache reclaims them.
func isCacheTempFile(entry os.DirEntry) bool {
	return entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), cacheTempPrefix)
}

// ListCacheEntries returns individual cached XMLTV sources sorted newest first.
// In-memory state is snapshotted under m.mu before any disk access.
func (m *Manager) ListCacheEntries() []CacheEntry {
	m.mu.Lock()
	memory := make(map[string]CacheEntry, len(m.entries))
	for key, entry := range m.entries {
		if entry == nil || entry.guide == nil {
			continue
		}
		memory[key] = CacheEntry{
			Key: key, SourceURL: entry.guide.SourceURL, UpdatedAt: entry.guide.LoadedAt,
		}
	}
	cacheDir := m.cacheDir
	m.mu.Unlock()

	seen := make(map[string]CacheEntry)
	if cacheDir != "" {
		m.diskMu.RLock()
		entries, _ := os.ReadDir(cacheDir)
		for _, entry := range entries {
			if !isGuideCacheFile(entry) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			name := entry.Name()
			srcURL := ""
			if raw, rErr := readEPGSidecar(filepath.Join(cacheDir, name+urlSuffix)); rErr == nil {
				srcURL = strings.TrimSpace(string(raw))
			}
			if srcURL == "" {
				if memEntry, ok := memory[name]; ok {
					srcURL = memEntry.SourceURL
				}
			}
			if srcURL == "" {
				srcURL = name
			} else {
				srcURL = RedactURL(srcURL)
			}
			seen[name] = CacheEntry{
				Key:       name,
				SourceURL: srcURL,
				Size:      info.Size(),
				UpdatedAt: info.ModTime(),
			}
		}
		m.diskMu.RUnlock()
	}
	for key, memEntry := range memory {
		if _, ok := seen[key]; ok {
			continue
		}
		srcURL := RedactURL(memEntry.SourceURL)
		if srcURL == "" {
			srcURL = key
		}
		seen[key] = CacheEntry{
			Key:       key,
			SourceURL: srcURL,
			UpdatedAt: memEntry.UpdatedAt,
		}
	}
	out := make([]CacheEntry, 0, len(seen))
	for _, ce := range seen {
		out = append(out, ce)
	}
	slices.SortFunc(out, func(a, b CacheEntry) int {
		if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.SourceURL, b.SourceURL)
	})
	return out
}

// DeleteCacheEntry removes one cached EPG guide by cache key from memory and disk.
func (m *Manager) DeleteCacheEntry(key string) error {
	if !isValidGuideCacheName(key) {
		return errors.New("invalid EPG cache key")
	}
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	m.mu.Lock()
	m.deleteEntryLocked(key)
	m.mu.Unlock()
	m.runMutationHook()
	return m.removeCacheFilesLocked(key)
}

// invalidateEntry forgets one cache key in memory and removes its disk files
// as one serialized mutation. The disk write/cleanup lock is acquired before
// m.mu and held through file removal, so a lookup that starts after the
// generation bump cannot reload the file being deleted.
func (m *Manager) invalidateEntry(key string) {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	m.mu.Lock()
	m.deleteEntryLocked(key)
	m.mu.Unlock()
	m.runMutationHook()
	_ = m.removeCacheFilesLocked(key)
}

func (m *Manager) runMutationHook() {
	if m.mutationHook != nil {
		m.mutationHook()
	}
}

// deleteEntryLocked forgets one cache key in memory and invalidates commits
// that were already in flight for it. Disk files are reclaimed separately
// under diskMu, outside m.mu.
func (m *Manager) deleteEntryLocked(key string) {
	delete(m.pendingDisk, key)
	delete(m.entries, key)
	// Dropping the flight keeps its result out of the cache while its waiters
	// still finish, instead of failing them with context.Canceled.
	delete(m.flights, key)
	delete(m.forcedFlights, key)
	// Detach an in-flight disk warmup too: a lookup that starts after this
	// invalidation must not join the pre-clear parse and receive the deleted
	// guide. The detached warmup still finishes for the waiters already on it.
	delete(m.warmups, key)
	// Advance only this key's sequence (never the manager-wide generation) so
	// evicting or deleting one guide cannot suppress another key's pending disk
	// commit.
	m.bumpKeyGenLocked(key)
}

// keyGenLiveLocked reports whether key still has state the manager tracks, so
// its publication counter must survive pruning. A counter is only ever compared
// by a warmup (m.warmups) or a load (m.flights / m.forcedFlights), so those are
// the keys whose sequences still matter; a counter for any other key is dead
// weight left behind by zapping. The caller holds m.mu.
func (m *Manager) keyGenLiveLocked(key string) bool {
	if _, ok := m.entries[key]; ok {
		return true
	}
	if _, ok := m.flights[key]; ok {
		return true
	}
	if _, ok := m.forcedFlights[key]; ok {
		return true
	}
	_, ok := m.warmups[key]
	return ok
}

// bumpKeyGenLocked advances the per-key publication sequence while bounding
// keyGen by entry count. It mirrors preview.Manager.bumpThumbVerLocked: when the
// map is full it first drops counters for keys the manager no longer tracks, and
// if it is still full it resets the whole map and advances keyGenEpoch. Without
// the epoch, a counter restarting at zero could alias the snapshot an in-flight
// warmup or load took before it started working, letting that stale result be
// published. The caller holds m.mu.
func (m *Manager) bumpKeyGenLocked(key string) {
	if m.keyGen == nil {
		m.keyGen = make(map[string]uint64)
	}
	if _, tracked := m.keyGen[key]; !tracked && m.keyGenCapExceededLocked() {
		for k := range m.keyGen {
			if m.keyGenLiveLocked(k) {
				continue
			}
			delete(m.keyGen, k)
		}
		if m.keyGenCapExceededLocked() {
			clear(m.keyGen)
			m.keyGenEpoch++
		}
	}
	m.keyGen[key]++
}

// keyGenCapExceededLocked reports whether keyGen holds at least the configured
// number of counters. A nonpositive cap disables the bound.
func (m *Manager) keyGenCapExceededLocked() bool {
	limit := maxEPGKeyGen
	return limit > 0 && len(m.keyGen) >= limit
}

// removeCacheFilesLocked deletes the guide file and every sidecar named after
// it for key. The caller holds diskMu, so no m.mu holder ever waits on
// filesystem I/O and no disk reader can observe a half-removed entry. Sidecars
// are matched by name prefix rather than by a fixed suffix list so a new
// sidecar kind cannot survive eviction and still occupy the byte budget.
func (m *Manager) removeCacheFilesLocked(key string) error {
	if m.cacheDir == "" {
		return nil
	}
	dst := filepath.Join(m.cacheDir, key)
	if err := removeCacheFile(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(m.cacheDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, key+".") && (entry.Type().IsRegular() || entry.Type()&os.ModeSymlink != 0) {
			if err := removeCacheFile(filepath.Join(m.cacheDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

// waitDiskWrites waits for publications scheduled by completed lookups. Disk
// inventory callers can then see their results without delaying playback.
func (m *Manager) waitDiskWrites() {
	m.mu.Lock()
	pending := make([]chan struct{}, 0, len(m.pendingDisk))
	for _, done := range m.pendingDisk {
		pending = append(pending, done)
	}
	m.mu.Unlock()
	for _, done := range pending {
		<-done
	}
}

// CacheStats reports the number and size of committed disk cache files.
func (m *Manager) CacheStats() (files int, bytes int64) {
	m.waitDiskWrites()
	if m.cacheDir == "" {
		return 0, 0
	}
	m.diskMu.RLock()
	defer m.diskMu.RUnlock()
	entries, _ := os.ReadDir(m.cacheDir)
	for _, entry := range entries {
		if isGuideCacheFile(entry) {
			if info, err := entry.Info(); err == nil {
				files++
				bytes += info.Size()
			}
		}
	}
	return files, bytes
}

// ClearCache removes cached guides and invalidates active loads for caching.
// The disk write/cleanup lock is acquired before m.mu and held through file
// removal, so a lookup that starts after the clear cannot reload a guide file
// that is still being deleted.
func (m *Manager) ClearCache() error {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	m.mu.Lock()
	clear(m.entries)
	clear(m.pendingDisk)
	clear(m.flights)
	clear(m.forcedFlights)
	// Detach in-flight disk warmups so a lookup that starts after this clear
	// cannot join a pre-clear parse and receive the deleted guide.
	clear(m.warmups)
	// The per-key sequences are meaningless once nothing is cached, and keeping
	// them would leak one map entry per cache key the user ever looked at. The
	// epoch bump keeps a warmup or load that is still in flight (it captured the
	// old epoch before parsing) from republishing into the emptied cache.
	clear(m.keyGen)
	m.keyGenEpoch++
	// DIYP schedules live only in memory, but a user clearing the EPG cache
	// expects the drawer to refetch them too. Advance the DIYP generation so a
	// fetch already in flight cannot repopulate the cache after this clear.
	clear(m.diyp)
	m.diypBytes = 0
	m.cacheGen++
	m.gen.Add(1)
	m.mu.Unlock()
	if m.cacheDir == "" {
		return nil
	}
	m.runMutationHook()
	entries, err := os.ReadDir(m.cacheDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		name := entry.Name()
		if isCacheTempFile(entry) {
			// Reclaim scratch files from interrupted downloads; they are never
			// visible through CacheStats, ListCacheEntries or DeleteCacheEntry.
			_ = removeCacheFile(filepath.Join(m.cacheDir, name))
			continue
		}
		if isGuideCacheFile(entry) {
			if err := removeCacheFile(filepath.Join(m.cacheDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err)
			}
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() && entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		base, found := guideSidecarKey(name)
		if !found {
			continue
		}
		if _, err := os.Lstat(filepath.Join(m.cacheDir, base)); errors.Is(err, os.ErrNotExist) {
			if err := removeCacheFile(filepath.Join(m.cacheDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}
