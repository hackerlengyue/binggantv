package epg

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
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

	"github.com/MoeForge/moego/json"

	"kankan/internal/model"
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

	// maxMemoryGuides and maxMemoryProgrammes cap the in-memory guide cache.
	// Disk entries are never evicted by these limits.
	maxMemoryGuides     = 4
	maxMemoryProgrammes = 400_000

	// maxDiskCacheBytes and maxDiskCacheAge bound the disk cache so guides for
	// URLs, headers and proxy routes that are no longer used cannot accumulate
	// without limit. The byte budget covers each guide together with its
	// sidecars. An incoming guide whose entry cannot fit the budget is kept in
	// memory only, so disk usage never exceeds it.
	// APTV's defaults are a 200 MiB quota with a 30-day retention window.
	maxDiskCacheBytes = 200 << 20
	maxDiskCacheAge   = 30 * 24 * time.Hour

	// maxDIYPCacheEntries bounds the per-(URL, channel, date) DIYP schedule
	// cache. Today's schedule stays fresh for diypTodayTTL; past dates are
	// immutable and are kept for diypPastTTL.
	maxDIYPCacheEntries = 128
	diypTodayTTL        = 15 * time.Minute
	diypPastTTL         = 24 * time.Hour

	// maxConcurrentWarmParses bounds how many disk warmups may build an in-memory
	// index at the same time. Concurrent lookups for the same key share one parse
	// (see warmFromDisk); this cap covers simultaneous misses on different keys so
	// many large guides cannot each allocate a full copy of themselves at once.
	maxConcurrentWarmParses = 2
)

var errDIYPResponse = errors.New("XMLTV endpoint returned JSON")

// Manager shares loaded XMLTV guides across lookups.
type Manager struct {
	cacheDir string
	ttl      time.Duration
	mu       sync.Mutex
	diskMu   sync.RWMutex
	entries  map[string]*guideEntry
	flights  map[string]*guideFlight
	// maxDiskBytes and maxDiskAge bound the on-disk guide cache. A nonpositive
	// value disables that budget. They are read while diskMu is held and are
	// only changed before the Manager is shared, so tests can inject small
	// limits without racing production lookups.
	maxDiskBytes int64
	maxDiskAge   time.Duration
	// warmups coalesces concurrent disk warmups by cache key, and warmSem bounds
	// how many different keys parse their guide at once.
	warmups map[string]*guideWarm
	warmSem chan struct{}
	// diyp caches parsed DIYP schedules per (URL, channel, date) under mu.
	diyp map[string]*diypEntry
	// cacheGen is advanced by ClearCache while mu is held. A DIYP fetch records
	// it before its request starts and only publishes its parsed schedule if the
	// generation is still current, so a fetch that was in flight across a clear
	// cannot repopulate the cache the user just emptied.
	cacheGen uint64
	// gen is advanced whenever a cache key is invalidated. keyGen tracks per-key
	// download publication order under mu so a slower concurrent forced refresh
	// for the same key cannot overwrite a newer commit on disk without
	// suppressing unrelated keys' disk commits.
	gen    atomic.Uint64
	keyGen map[string]uint64
	// warmDiskHook runs after a disk warmup has parsed its guide and before the
	// result is published, while a warmSem slot is held. warmIndexHook runs after
	// the in-memory index has been built, immediately before that slot is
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
	forceRefresh bool
	nativeHopsFn func() map[string]string
	// Results are published by closing done.
	entry        *guideEntry
	cached       bool
	cacheValid   bool
	observedHops map[string]string
	err          error
}

// guideWarm coalesces concurrent disk warmups for one cache key: the first
// caller parses the cached guide and the others wait for its result instead of
// each building another in-memory copy. Results are published by closing done.
type guideWarm struct {
	done    chan struct{}
	waiters int
	entry   *guideEntry
}

// diypEntry is one parsed DIYP schedule for a single channel and civil date.
// specKey records the endpoint, credentials and proxy route the schedule was
// fetched through; nativeHops records the native proxy decisions that route
// made so a later lookup can reject a schedule from a changed route.
type diypEntry struct {
	programs   []Programme
	date       time.Time
	fetchedAt  time.Time
	specKey    string
	nativeHops map[string]string
}

// cachedDIYPSchedule returns a copy of the cached DIYP schedule for key when it
// is still fresh and still belongs to spec's proxy route. Today's schedule
// expires quickly because it grows through the day; past days are immutable and
// kept for longer. A schedule fetched through a route that is no longer valid is
// dropped instead of being served.
func (m *Manager) cachedDIYPSchedule(spec SourceSpec, key string, now time.Time) ([]Programme, bool) {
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
		delete(m.diyp, key)
		m.mu.Unlock()
		return nil, false
	}
	programs := slices.Clone(entry.programs)
	hops := maps.Clone(entry.nativeHops)
	m.mu.Unlock()
	if !warmHopsAllowed(spec, hops) {
		m.mu.Lock()
		if m.diyp[key] == entry {
			delete(m.diyp, key)
		}
		m.mu.Unlock()
		return nil, false
	}
	return programs, true
}

// storeDIYPSchedule caches a parsed DIYP schedule keyed by (URL, channel, date),
// evicting the oldest schedules when the bounded cache is full. The schedule is
// bound to spec's transport route so switching proxies can never serve it, and
// to the cache generation captured before its fetch began so a ClearCache that
// ran while the fetch was in flight keeps its result out of the cache.
func (m *Manager) storeDIYPSchedule(key string, spec SourceSpec, date time.Time, programs []Programme, gen uint64) {
	if len(programs) == 0 {
		return
	}
	var hops map[string]string
	if spec.NativeHops != nil {
		hops = spec.NativeHops()
	}
	specKey := diypSpecKey(spec)
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cacheGen != gen {
		return
	}
	if m.diyp == nil {
		m.diyp = make(map[string]*diypEntry)
	}
	m.diyp[key] = &diypEntry{
		programs: slices.Clone(programs), date: date, fetchedAt: now,
		specKey: specKey, nativeHops: maps.Clone(hops),
	}
	for len(m.diyp) > maxDIYPCacheEntries {
		oldestKey := ""
		var oldest time.Time
		for candidate, entry := range m.diyp {
			if oldestKey == "" || entry.fetchedAt.Before(oldest) {
				oldestKey, oldest = candidate, entry.fetchedAt
			}
		}
		if oldestKey == "" {
			return
		}
		delete(m.diyp, oldestKey)
	}
}

func sameCivilDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// diypCacheKey identifies one channel's DIYP schedule for one civil date. The
// transport key and request headers are part of the key so switching proxies or
// credentials can never serve another route's schedule.
func diypCacheKey(spec SourceSpec, channelName, date string) string {
	hash := sha256.New()
	writeHashField(hash, diypSpecKey(spec))
	writeHashField(hash, channelName)
	writeHashField(hash, date)
	return "diyp-" + hex.EncodeToString(hash.Sum(nil))
}

// diypSpecKey identifies the endpoint, credentials and proxy route a DIYP
// schedule belongs to, independent of the channel and civil date.
func diypSpecKey(spec SourceSpec) string {
	hash := sha256.New()
	writeHashField(hash, strings.TrimSpace(spec.URL))
	writeHashField(hash, "transport:"+strings.TrimSpace(spec.TransportKey))
	for _, header := range normalizedCacheHeaders(spec.Headers) {
		writeHashField(hash, header.name)
		writeHashField(hash, header.value)
	}
	return "diypspec-" + hex.EncodeToString(hash.Sum(nil))
}

// writeHashField writes value with a length prefix so adjacent fields cannot
// collide across their boundary.
func writeHashField(hash io.Writer, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = hash.Write(length[:])
	_, _ = io.WriteString(hash, value)
}

type cacheHeader struct{ name, value string }

// normalizedCacheHeaders returns the lowercased, trimmed headers in a stable
// order so a cache key does not depend on map iteration order.
func normalizedCacheHeaders(headers map[string]string) []cacheHeader {
	normalized := make([]cacheHeader, 0, len(headers))
	for name, value := range headers {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
			normalized = append(normalized, cacheHeader{name, strings.TrimSpace(value)})
		}
	}
	slices.SortFunc(normalized, func(a, b cacheHeader) int {
		if order := strings.Compare(a.name, b.name); order != 0 {
			return order
		}
		return strings.Compare(a.value, b.value)
	})
	return normalized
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
		warmups: make(map[string]*guideWarm),
		diyp:    make(map[string]*diypEntry),
		warmSem: make(chan struct{}, maxConcurrentWarmParses),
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
	if !spec.ValidateHops(maps.Clone(entry.nativeHops)) {
		return nil, false
	}
	m.mu.Lock()
	if m.entries[key] == entry {
		entry.lastUsed = time.Now()
	}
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
	m.mu.Lock()
	if warm := m.warmups[key]; warm != nil {
		warm.waiters++
		m.mu.Unlock()
		select {
		case <-warm.done:
			// Joining another lookup's warmup must not bypass this caller's proxy
			// policy: the owner validated the recorded hops against its own policy,
			// which may be more permissive than this caller's.
			if warm.entry == nil || !warmHopsAllowed(spec, warm.entry.nativeHops) {
				return nil, false
			}
			return warm.entry, true
		case <-ctx.Done():
			return nil, false
		}
	}
	gen := m.gen.Load()
	keyGen := m.keyGen[key]
	warm := &guideWarm{done: make(chan struct{}), waiters: 1}
	m.warmups[key] = warm
	m.mu.Unlock()

	acquired := false
	select {
	case m.warmSem <- struct{}{}:
		acquired = true
	case <-ctx.Done():
	}
	var loaded *guideEntry
	if acquired {
		guide, hops := m.readDisk(ctx, spec, key)
		if m.warmDiskHook != nil {
			m.warmDiskHook()
		}
		if guide != nil {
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

	m.mu.Lock()
	// Only detach this warmup if it is still the registered one. A cache clear or
	// delete detaches it so lookups that start afterwards cannot join it, and a
	// newer warmup may already be registered under the same key.
	if m.warmups[key] == warm {
		delete(m.warmups, key)
	}
	// Publish only under both the manager-wide clear generation and this key's
	// publication sequence observed before parsing, so a newer forced refresh
	// or invalidation for key cannot be undone even if its entry was evicted
	// from memory while this warmup was still running. Discard loaded when
	// superseded so callers (e.g. runLoad) do not republish it either.
	if loaded != nil {
		if gen != m.gen.Load() || keyGen != m.keyGen[key] {
			loaded = nil
		} else if spec.CacheValid == nil || spec.CacheValid() {
			if m.entries[key] == nil {
				m.entries[key] = loaded
				m.enforceMemoryCapLocked(key)
			}
		}
	}
	m.mu.Unlock()

	warm.entry = loaded
	close(warm.done)
	return loaded, loaded != nil
}

// warmHopsAllowed reports whether spec's proxy policy still accepts the hop
// metadata recorded for a disk-warmed guide. A guide without hop metadata, or a
// caller without a policy, has nothing to validate. Validators may mutate the
// map they receive, so they always get a clone.
func warmHopsAllowed(spec SourceSpec, hops map[string]string) bool {
	return len(hops) == 0 || spec.ValidateHops == nil || spec.ValidateHops(maps.Clone(hops))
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
	matches := true
	if ch != nil {
		programs, _, _ := entry.match(ch)
		matches = hasProgrammeOnDay(programs, civilDayStart(day, day.Location()))
	}
	m.mu.Unlock()
	if age >= maxAge || age >= ttl {
		return false, false
	}
	if !warmHopsAllowed(spec, hops) {
		return false, false
	}
	return true, matches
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
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxGuideBytes {
		m.diskMu.RUnlock()
		return false
	}
	age := now.Sub(info.ModTime())
	if age >= maxAge || age >= ttl {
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
	if data, err := os.ReadFile(name + hopsSuffix); err == nil {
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
		if entry == nil || entry.specKey != specKey || !sameCivilDay(entry.date, now) {
			continue
		}
		age := now.Sub(entry.fetchedAt)
		if age >= maxAge || age >= diypTodayTTL {
			continue
		}
		candidates = append(candidates, maps.Clone(entry.nativeHops))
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
// suppress another channel's foreground refresh for that day. It accepts an
// entry exactly when cachedDIYPSchedule would serve it: a past day is immutable
// and lives for diypPastTTL, while today's schedule expires on the shorter of
// the foreground interval and diypTodayTTL. A past-day entry reported stale
// while LookupForDate would still serve it from cache is a needless refetch.
func (m *Manager) hasFreshDIYPScheduleForChannel(spec SourceSpec, ch model.Channel, day, now time.Time, maxAge time.Duration) bool {
	dateStr := day.Format(time.DateOnly)
	specKey := diypSpecKey(spec)
	window := diypScheduleTTL(day, now)
	if sameCivilDay(day, now) && (maxAge <= 0 || maxAge < window) {
		window = maxAge
	}
	tvgName, name := ch.TvgName(), ch.Name()
	candidates := make([]string, 0, 2)
	if tvgName != "" {
		candidates = append(candidates, tvgName)
	}
	if name != "" && name != tvgName {
		candidates = append(candidates, name)
	}
	for _, candidate := range candidates {
		key := diypCacheKey(spec, candidate, dateStr)
		m.mu.Lock()
		entry := m.diyp[key]
		var hops map[string]string
		fresh := false
		if entry != nil && entry.specKey == specKey && sameCivilDay(entry.date, day) {
			if now.Sub(entry.fetchedAt) < window {
				hops = maps.Clone(entry.nativeHops)
				fresh = true
			}
		}
		m.mu.Unlock()
		if fresh && warmHopsAllowed(spec, hops) {
			return true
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
	start, end := day, day.AddDate(0, 0, 1)
	for _, p := range programs {
		if p.Start.IsZero() || !p.Start.Before(end) {
			continue
		}
		if !p.Stop.IsZero() && !p.Stop.After(start) {
			continue
		}
		return true
	}
	return false
}

func (m *Manager) loadGuide(ctx context.Context, client *http.Client, spec SourceSpec) (*guideEntry, bool, error) {
	key := guideCacheKey(spec)
	for retried := false; ; {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		m.mu.Lock()
		entry := m.entries[key]
		if entry != nil && time.Since(entry.guide.LoadedAt) >= m.ttl {
			delete(m.entries, key)
			entry = nil
		}
		if !spec.ForceRefresh && entry != nil {
			if len(entry.nativeHops) == 0 || spec.ValidateHops == nil {
				entry.lastUsed = time.Now()
				m.mu.Unlock()
				return entry, true, nil
			}
			m.mu.Unlock()
			valid := spec.ValidateHops(maps.Clone(entry.nativeHops))
			m.mu.Lock()
			if m.entries[key] != entry {
				m.mu.Unlock()
				continue
			}
			if valid {
				entry.lastUsed = time.Now()
				m.mu.Unlock()
				return entry, true, nil
			}
			// The cached guide belongs to a proxy configuration that is no
			// longer valid; drop it from memory now so no concurrent lookup can
			// use it. The serialized invalidation that follows bumps the
			// generation again while holding diskMu, so a lookup starting in
			// between cannot reload the file before it is removed.
			m.deleteEntryLocked(key)
			m.mu.Unlock()
			m.invalidateEntry(key)
			m.mu.Lock()
		}
		flight := m.flights[key]
		if spec.ForceRefresh && flight != nil && !flight.forceRefresh {
			// A forced refresh must not coalesce onto an in-flight cache warmup
			// or non-forced fetch; launch a dedicated forced network fetch while
			// preserving the existing cached entry if the network request fails.
			flight = nil
		}
		if flight != nil && flight.nativeHopsFn != nil && spec.ValidateHops != nil {
			m.mu.Unlock()
			liveHops := flight.nativeHopsFn()
			valid := len(liveHops) == 0 || spec.ValidateHops(maps.Clone(liveHops))
			m.mu.Lock()
			if m.flights[key] != flight {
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
			flight = &guideFlight{done: make(chan struct{}), cancel: cancel, forceRefresh: spec.ForceRefresh, nativeHopsFn: spec.NativeHops}
			m.flights[key] = flight
			spec.Headers = maps.Clone(spec.Headers)
			go m.runLoad(loadCtx, client, spec, key, flight)
		}
		flight.waiters++
		m.mu.Unlock()

		select {
		case <-flight.done:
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
				if m.flights[key] == flight {
					delete(m.flights, key)
				}
				flight.cancel()
			}
			m.mu.Unlock()
			return nil, false, ctx.Err()
		}
	}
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
		var guide *Guide
		guide, pending, flight.err = m.downloadGuide(ctx, client, spec)
		if pending != "" {
			defer os.Remove(pending)
		}
		if guide != nil {
			guide.SourceURL = spec.URL
			entry = indexGuide(guide)
		}
		if flight.nativeHopsFn != nil {
			// Failed requests can also have reached a hop whose proxy has changed.
			hops = maps.Clone(flight.nativeHopsFn())
		}
	}
	flight.entry = entry
	flight.observedHops = hops
	flight.cacheValid = entry != nil && (spec.CacheValid == nil || spec.CacheValid())
	if flight.cacheValid && !flight.cached {
		entry.nativeHops = hops
	}

	var commit bool
	var commitGen uint64
	var commitKeyGen uint64
	m.mu.Lock()
	// A clear or cancellation may have invalidated this flight while it was loading.
	if m.flights[key] == flight {
		delete(m.flights, key)
		if flight.cacheValid {
			now := time.Now()
			for expiredKey, entry := range m.entries {
				if now.Sub(entry.guide.LoadedAt) >= m.ttl {
					delete(m.entries, expiredKey)
				}
			}
			flight.entry.lastUsed = now
			m.entries[key] = flight.entry
			m.enforceMemoryCapLocked(key)
			if pending != "" {
				commit = true
				commitGen = m.gen.Load()
				if m.keyGen == nil {
					m.keyGen = make(map[string]uint64)
				}
				m.keyGen[key]++
				commitKeyGen = m.keyGen[key]
			}
		}
	}
	m.mu.Unlock()
	if commit {
		m.commitDisk(key, pending, spec.URL, hops, commitGen, commitKeyGen)
	}
	close(flight.done)
}

// enforceMemoryCapLocked evicts the least recently used in-memory guides past
// maxMemoryGuides or maxMemoryProgrammes. Only memory entries are dropped; the
// corresponding disk files stay available for rescanning.
func (m *Manager) enforceMemoryCapLocked(keep string) {
	if len(m.entries) == 0 {
		return
	}
	total := 0
	for _, entry := range m.entries {
		total += entry.programmes
	}
	for len(m.entries) > maxMemoryGuides || total > maxMemoryProgrammes {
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
		delete(m.entries, victim)
	}
}

func guideCacheKey(spec SourceSpec) string {
	hash := sha256.New()
	writeHashField(hash, spec.URL)
	writeHashField(hash, "transport:"+strings.TrimSpace(spec.TransportKey))
	writeHashField(hash, spec.MergeMemberID)
	if strings.EqualFold(spec.Kind, formatXtream) {
		writeHashField(hash, formatXtream)
		writeHashField(hash, spec.Username)
		writeHashField(hash, spec.Password)
		writeHashField(hash, spec.StreamID)
	} else {
		writeHashField(hash, "")
	}
	for _, header := range normalizedCacheHeaders(spec.Headers) {
		writeHashField(hash, header.name)
		writeHashField(hash, header.value)
	}
	return cachePrefix + hex.EncodeToString(hash.Sum(nil)) + cacheSuffix
}

func (m *Manager) readDisk(ctx context.Context, spec SourceSpec, key string) (*Guide, map[string]string) {
	if m.cacheDir == "" || ctx.Err() != nil {
		return nil, nil
	}
	ttl := m.currentTTL()
	name := filepath.Join(m.cacheDir, key)

	// Hold diskMu.RLock only across opening the guide file and snapshotting its
	// paired hop sidecar so a concurrent commitDisk on this Manager cannot
	// tear (guide, hops), while XMLTV parsing proceeds unlocked.
	m.diskMu.RLock()
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxGuideBytes || time.Since(info.ModTime()) >= ttl {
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
	if data, err := os.ReadFile(hopsPath); err == nil {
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
	if (hopsStatBeforeErr == nil) != (hopsStatAfterErr == nil) ||
		(hopsStatBeforeErr == nil && !os.SameFile(hopsInfoBefore, hopsInfoAfter)) {
		m.diskMu.RUnlock()
		file.Close()
		return nil, nil
	}
	m.diskMu.RUnlock()
	defer file.Close()

	// A plain-XML *os.File implements io.ReadSeeker, so ParseXMLTV streams it
	// without a replay copy and only rewinds for a malformed guide.
	guide, err := ParseXMLTV(file)
	if err != nil {
		return nil, nil
	}
	if len(hops) > 0 && spec.ValidateHops != nil && !spec.ValidateHops(maps.Clone(hops)) {
		return nil, nil
	}
	guide.LoadedAt = info.ModTime()
	return guide, hops
}

// commitDisk publishes a completed download when both the manager-wide
// invalidation generation and this key's publication sequence are still current.
// Disk I/O runs under diskMu, never m.mu.
func (m *Manager) commitDisk(key, pending, sourceURL string, hops map[string]string, gen, keyGen uint64) {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	if m.gen.Load() != gen {
		return
	}
	m.mu.Lock()
	curKeyGen := m.keyGen[key]
	m.mu.Unlock()
	if curKeyGen != keyGen {
		return
	}
	m.publishCacheFilesLocked(key, pending, sourceURL, hops)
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
			_ = os.Remove(pending)
			return
		}
		pendingSize = info.Size()
	}

	baseBytes := pendingSize + int64(len(hopsData)) + int64(len(urlData))
	if m.maxDiskBytes > 0 && baseBytes > m.maxDiskBytes {
		// Reject before touching any existing guide or sidecar on disk so an
		// over-budget rewrite never strips the old guide's proxy hop metadata.
		_ = os.Remove(pending)
		m.pruneDiskCacheLocked("")
		return
	}

	// pruneDiskCacheLocked never evicts the key just written, so anything left
	// over from an earlier entry under this key inflates the committed footprint
	// beyond what pruning can ever recover. Remove obsolete non-hop sidecars
	// and check the full budget BEFORE modifying the existing .hops sidecar.
	retained := m.removeObsoleteSidecarsLocked(key, urlData != nil)
	if m.maxDiskBytes > 0 && baseBytes+retained > m.maxDiskBytes {
		_ = os.Remove(pending)
		m.pruneDiskCacheLocked("")
		return
	}

	var (
		hopsPending  string
		hopsBackup   string
		prevHopsData []byte
		hadPrevHops  bool
	)
	if len(hopsData) > 0 {
		hopsPending = pending + hopsSuffix
		if err := os.WriteFile(hopsPending, hopsData, 0o600); err != nil {
			_ = os.Remove(hopsPending)
			return
		}
		if oldInfo, err := os.Lstat(hopsPath); err == nil && oldInfo.Mode().IsRegular() && oldInfo.Size() <= 1<<20 {
			if oldData, readErr := os.ReadFile(hopsPath); readErr == nil {
				prevHopsData = oldData
				hadPrevHops = true
			}
		}
		if err := replaceFile(hopsPending, hopsPath); err != nil {
			_ = os.Remove(hopsPending)
			return
		}
	} else {
		// When the replacement has no hop metadata, stage removal of any
		// existing .hops sidecar transactionally via rename (works even for
		// unreadable or >1 MiB sidecars) so a failed guide rename can always
		// restore the exact original .hops file, and an unremovable .hops
		// aborts publication cleanly instead of pairing stale hops with the
		// new guide.
		if _, statErr := os.Lstat(hopsPath); statErr == nil {
			if m.testRemoveSidecar != nil {
				if err := m.testRemoveSidecar(hopsPath); err != nil && !errors.Is(err, os.ErrNotExist) {
					_ = os.Remove(pending)
					m.pruneDiskCacheLocked("")
					return
				}
			} else {
				// Use a deterministic key-scoped backup path so an interrupted
				// process between the two renames leaves key.hops.bak on disk
				// and readers fail closed instead of skipping hop validation.
				hopsBackup = dst + hopsBackupSuffix
				if err := os.Rename(hopsPath, hopsBackup); err != nil && !errors.Is(err, os.ErrNotExist) {
					_ = os.Remove(pending)
					m.pruneDiskCacheLocked("")
					return
				}
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			_ = os.Remove(pending)
			m.pruneDiskCacheLocked("")
			return
		}
	}
	// Publish the guide only once its matching hop metadata is in place.
	if err := replaceFile(pending, dst); err != nil {
		if hopsBackup != "" {
			_ = os.Rename(hopsBackup, hopsPath)
		} else if hopsPending != "" {
			rollbackHopsSidecar(hopsPath, pending, prevHopsData, hadPrevHops)
		}
		return
	}
	// Only remove any .hops.bak after the replacement guide has atomically
	// replaced dst, so an earlier aborted retry never strips fail-closed hop
	// protection from the old guide.
	_ = os.Remove(dst + hopsBackupSuffix)
	if urlData != nil {
		_ = os.WriteFile(urlPath, urlData, 0o600)
	}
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
		if err := os.Remove(filepath.Join(m.cacheDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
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
	guideSizes := make(map[string]int64, len(entries))
	sidecarSizes := make(map[string]int64, len(entries))
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		name := entry.Name()
		if isGuideCacheFile(entry) {
			guideSizes[name] = info.Size()
			continue
		}
		// Any file named after a guide key (".url", ".hops", or a future
		// sidecar extension) counts against that guide's disk footprint.
		if base, found := strings.CutSuffix(name, filepath.Ext(name)); found && isValidGuideCacheName(base) {
			sidecarSizes[base] += info.Size()
		}
	}
	var guides []diskGuide
	var keptSize int64
	for _, entry := range entries {
		if !isGuideCacheFile(entry) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		name := entry.Name()
		size := guideSizes[name] + sidecarSizes[name]
		if name == keepKey {
			keptSize = size
			continue
		}
		guides = append(guides, diskGuide{key: name, size: size, modTime: info.ModTime()})
	}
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
	total := keptSize
	for _, guide := range guides {
		if m.maxDiskAge > 0 && now.Sub(guide.modTime) > m.maxDiskAge {
			m.evictDiskCacheEntryLocked(guide.key)
			continue
		}
		live = append(live, guide)
		total += guide.size
	}
	if m.maxDiskBytes <= 0 {
		return
	}
	for _, guide := range live {
		if total <= m.maxDiskBytes {
			break
		}
		m.evictDiskCacheEntryLocked(guide.key)
		total -= guide.size
	}
}

// evictDiskCacheEntryLocked removes one guide's files together with its in-memory
// index. The caller holds diskMu; m.mu is acquired second, matching
// DeleteCacheEntry and invalidateEntry, so an in-flight commit cannot restore an
// evicted entry and no lock order inversion is introduced.
func (m *Manager) evictDiskCacheEntryLocked(key string) {
	m.mu.Lock()
	m.deleteEntryLocked(key)
	m.mu.Unlock()
	_ = m.removeCacheFilesLocked(key)
}

func rollbackHopsSidecar(hopsPath, pending string, prevData []byte, hadPrev bool) {
	if !hadPrev {
		_ = os.Remove(hopsPath)
		return
	}
	tmp := pending + ".hops.rollback"
	if err := os.WriteFile(tmp, prevData, 0o600); err != nil {
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, hopsPath); err != nil {
		_ = os.Remove(tmp)
	}
}

// replaceFile publishes src at dst using a single atomic os.Rename (rename(2)
// on POSIX, MoveFileExW with MOVEFILE_REPLACE_EXISTING on Windows). It never
// deletes dst before renaming, so a rename failure leaves any existing entry
// untouched on disk.
func replaceFile(src, dst string) error {
	return os.Rename(src, dst)
}

func (m *Manager) downloadGuide(ctx context.Context, client *http.Client, spec SourceSpec) (*Guide, string, error) {
	started := time.Now()
	endpoint, err := parseEndpoint(spec.URL)
	if err != nil {
		return nil, "", err
	}
	body, err := openResponse(ctx, client, endpoint, spec.Headers)
	if err != nil {
		return nil, "", err
	}
	defer body.Close()
	raw := &io.LimitedReader{R: body, N: maxGuideBytes + 1}
	var reader io.Reader = raw
	// Reserve the bytes the sidecars will add at commit time so a guide that
	// cannot fit the disk budget is never written to a scratch file in full.
	// The hop sidecar is only finalized once the response arrives, so it is
	// reserved from the route's current hops and publishCacheFilesLocked
	// re-checks the exact sidecar bytes before publishing anything.
	reserve := int64(len(RedactURL(spec.URL))) + hopsSidecarBytes(spec)
	file := m.newCacheFile(reserve)
	if file != nil {
		reader = io.TeeReader(reader, file)
	}
	guide, err := readGuideResponse(reader, started)
	if raw.N == 0 {
		guide, err = nil, errors.New("XMLTV download exceeds size limit")
	}
	pending := ""
	if file != nil {
		closeErr := file.Close()
		if err == nil && !file.failed && closeErr == nil {
			pending = file.Name()
		} else {
			_ = os.Remove(file.Name())
		}
	}
	return guide, pending, err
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

func readGuideResponse(body io.Reader, started time.Time) (*Guide, error) {
	reader, closeReader, err := openEPGReader(body)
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
	return parseXMLTVWithLimit(reader, maxXMLTVBytes-skipped, started)
}

// A cache write failure or an over-budget write leaves the response readable by
// the parser. limit caps how many bytes may reach the scratch file; once the
// next write would exceed it the file is abandoned (and removed as soon as the
// platform allows) and the guide stays in memory only. A negative limit is
// unlimited.
type cacheFile struct {
	*os.File
	failed  bool
	written int64
	limit   int64
}

func (f *cacheFile) Write(p []byte) (int, error) {
	if !f.failed {
		if f.limit >= 0 && f.written+int64(len(p)) > f.limit {
			f.failed = true
			// Remove now on POSIX; on Windows removal while open fails, and
			// downloadGuide reclaims the file after Close.
			_ = os.Remove(f.Name())
			return len(p), nil
		}
		f.written += int64(len(p))
		_, err := f.File.Write(p)
		f.failed = err != nil
	}
	return len(p), nil
}

// newCacheFile creates a scratch file for an incoming guide, capping writes so
// an oversized guide can never exceed the disk byte budget on its own: the cap
// is the budget minus reserve bytes of sidecars the caller will publish with
// it. A nonpositive budget disables the cap.
func (m *Manager) newCacheFile(reserve int64) *cacheFile {
	if m.cacheDir == "" || os.MkdirAll(m.cacheDir, 0o700) != nil {
		return nil
	}
	file, err := os.CreateTemp(m.cacheDir, cacheTempPrefix+"*")
	if err != nil {
		return nil
	}
	limit := int64(-1)
	if m.maxDiskBytes > 0 {
		limit = max(0, m.maxDiskBytes-reserve)
	}
	return &cacheFile{File: file, limit: limit}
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
			if raw, rErr := os.ReadFile(filepath.Join(cacheDir, name+urlSuffix)); rErr == nil {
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
	delete(m.entries, key)
	// Dropping the flight keeps its result out of the cache while its waiters
	// still finish, instead of failing them with context.Canceled.
	delete(m.flights, key)
	// Detach an in-flight disk warmup too: a lookup that starts after this
	// invalidation must not join the pre-clear parse and receive the deleted
	// guide. The detached warmup still finishes for the waiters already on it.
	delete(m.warmups, key)
	// Advance only this key's sequence (never the manager-wide generation) so
	// evicting or deleting one guide cannot suppress another key's pending disk
	// commit.
	if m.keyGen == nil {
		m.keyGen = make(map[string]uint64)
	}
	m.keyGen[key]++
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
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = os.Remove(dst + urlSuffix)
	_ = os.Remove(dst + hopsSuffix)
	if entries, err := os.ReadDir(m.cacheDir); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if entry.Type().IsRegular() && strings.HasPrefix(name, key+".") {
				_ = os.Remove(filepath.Join(m.cacheDir, name))
			}
		}
	}
	return nil
}

// CacheStats reports the number and size of committed disk cache files.
func (m *Manager) CacheStats() (files int, bytes int64) {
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
	clear(m.flights)
	// Detach in-flight disk warmups so a lookup that starts after this clear
	// cannot join a pre-clear parse and receive the deleted guide.
	clear(m.warmups)
	// DIYP schedules live only in memory, but a user clearing the EPG cache
	// expects the drawer to refetch them too. Advance the DIYP generation so a
	// fetch already in flight cannot repopulate the cache after this clear.
	clear(m.diyp)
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
			_ = os.Remove(filepath.Join(m.cacheDir, name))
			continue
		}
		if isGuideCacheFile(entry) {
			if err := os.Remove(filepath.Join(m.cacheDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err)
			}
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() {
			continue
		}
		base, found := strings.CutSuffix(name, filepath.Ext(name))
		if !found || base == name || !isValidGuideCacheName(base) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(m.cacheDir, base)); errors.Is(err, os.ErrNotExist) {
			_ = os.Remove(filepath.Join(m.cacheDir, name))
		}
	}
	return errors.Join(failures...)
}
