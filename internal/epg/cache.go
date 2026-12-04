package epg

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	// hopsSidecarVersion versions the .hops format. Version 2 keys are
	// scheme+host+path only: userinfo, query strings and fragments are stripped
	// before a route is persisted. Unversioned sidecars written by older
	// releases may still hold signed URLs, so they are rejected and removed.
	hopsSidecarVersion = 2
	cacheTempPrefix    = ".epg-"
	// staleCacheTempAge is how old an abandoned .epg-* scratch file must be
	// before pruning reclaims it. Live publications stage and publish their
	// scratch files in well under an hour, so anything older was left by a
	// killed process.
	staleCacheTempAge = time.Hour
	maxGuideBytes     = maxXMLTVBytes + (1 << 20)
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

	// Bound the in-memory Xtream account timezone cache for legacy channels
	// whose stored snapshot predates KeyXtreamTimezone and has no catch-up suffix.
	maxXtreamZoneCacheEntries = 256
	xtreamZoneHitTTL          = 6 * time.Hour
	xtreamZoneMissTTL         = 10 * time.Minute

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
	// xtreamZones caches panel timezones by Xtream account under mu.
	xtreamZones map[string]xtreamZoneEntry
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
	// purgeHook runs while a legacy purge holds diskMu, after the stale guide was
	// removed and before its sidecars are. testRemoveSidecar overrides sidecar
	// removal while diskMu is held so a test can force a removal failure without
	// filesystem permission tricks. They are only set by tests to deterministically
	// observe coalescing, concurrency, cache invalidation and budget accounting.
	warmDiskHook        func()
	warmIndexHook       func()
	mutationHook        func()
	purgeHook           func()
	publishHook         func()
	stageHook           func(staged string)
	downloadWaitHook    func()
	testRemoveSidecar   func(path string) error
	testRemoveCacheFile func(path string) error
	testLockCacheDir    func(dir string, shared bool) (func(), error)
	testStatFileID      func(path string) (fileIdentity, bool, error)
	// testBeforeGuideOpen runs immediately before a disk read opens the guide
	// file, after the preliminary stat and identity capture, so a test can
	// deterministically replace the path between them.
	testBeforeGuideOpen func(path string)
	// testWarmStage runs in the warmup goroutine immediately before each
	// blocking cleanup stage of readDisk (see the warmStage* values), so a test
	// can cancel a warmup at the exact point that must honor cancellation.
	testWarmStage func(stage string)
}

// warmStage values identify the blocking cleanup stages of readDisk that a
// canceled disk warmup must unwind from instead of retaining its parse slot.
const (
	warmStageMigrate  = "migrate"
	warmStageDiskLock = "disk-lock"
	warmStagePurge    = "purge"
)

type guideFlight struct {
	done         chan struct{}
	cancel       context.CancelFunc
	ownerCtx     context.Context
	waiters      int
	nextWaiter   uint64
	waiterCtxs   map[uint64]context.Context
	keyGen       uint64
	keyGenEpoch  uint64
	nativeHopsFn func() map[string]string
	// Results are published by closing done.
	entry             *guideEntry
	cached            bool
	cacheValid        bool
	hopsStripped      bool
	diskOwnerCanceled bool
	observedHops      map[string]string
	err               error
}

// guideWarm coalesces concurrent disk warmups for one cache key: the first
// caller starts the shared parse and the others wait for its result instead of
// each building another in-memory copy. Results are published by closing done.
type guideWarm struct {
	cancel              context.CancelFunc
	done                chan struct{}
	ownerCtx            context.Context
	waiters             int
	nextWaiter          uint64
	waiterChecks        map[uint64]func() bool
	entry               *guideEntry
	ownerCanceledReject bool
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
	return m.cachedDIYPScheduleContext(context.Background(), spec, key, now)
}

func (m *Manager) cachedDIYPScheduleContext(ctx context.Context, spec SourceSpec, key diypScheduleKey, now time.Time) ([]Programme, bool) {
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	if spec.CacheValid != nil && !spec.CacheValid() {
		return nil, false
	}
	if ctx != nil && ctx.Err() != nil {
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
	allowed := warmHopsAllowed(spec, entry.nativeHops)
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	if !allowed {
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

// processCacheDirLocks serializes disk-cache reads and mutations of one
// directory across every Manager in this process. diskMu alone is per-Manager,
// so two Managers sharing a directory could otherwise interleave a legacy purge
// or publication with a reader or another mutation. lockCacheDir / rlockCacheDir
// add a cross-process advisory lock file on top.
var processCacheDirLocks sync.Map // canonical directory -> *sync.RWMutex

func cacheDirMutex(dir string) *sync.RWMutex {
	key := filepath.Clean(dir)
	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}
	value, _ := processCacheDirLocks.LoadOrStore(key, &sync.RWMutex{})
	return value.(*sync.RWMutex)
}

// lockCacheDirectory acquires the exclusive process-local and cross-process
// advisory lock for m.cacheDir. It fails closed: when the OS advisory lock
// cannot be acquired, it releases the process-local lock and returns the error
// so callers never mutate the cache directory without cross-process
// serialization.
func (m *Manager) lockCacheDirectory() (func(), error) {
	if m.cacheDir == "" {
		return func() {}, nil
	}
	rw := cacheDirMutex(m.cacheDir)
	rw.Lock()
	var (
		unlockFile func()
		err        error
	)
	if m.testLockCacheDir != nil {
		unlockFile, err = m.testLockCacheDir(m.cacheDir, false)
	} else {
		unlockFile, err = lockCacheDir(m.cacheDir)
	}
	if err != nil {
		rw.Unlock()
		return nil, err
	}
	return func() {
		unlockFile()
		rw.Unlock()
	}, nil
}

// rlockCacheDirectory acquires the shared process-local and cross-process
// advisory lock for m.cacheDir so readers observe an atomic (guide, sidecars)
// pair across Managers and processes. It fails closed on lock acquisition error.
func (m *Manager) rlockCacheDirectory() (func(), error) {
	if m.cacheDir == "" {
		return func() {}, nil
	}
	rw := cacheDirMutex(m.cacheDir)
	rw.RLock()
	var (
		unlockFile func()
		err        error
	)
	if m.testLockCacheDir != nil {
		unlockFile, err = m.testLockCacheDir(m.cacheDir, true)
	} else {
		unlockFile, err = rlockCacheDir(m.cacheDir)
	}
	if err != nil {
		rw.RUnlock()
		return nil, err
	}
	return func() {
		unlockFile()
		rw.RUnlock()
	}, nil
}

// tryRLockCacheDirectory attempts the shared process-local and cross-process
// advisory lock without waiting. ok=false means a writer in this process or in
// another one holds the directory exclusively, or the lock cannot be acquired
// at all; callers treat that as a cache miss so a foreground freshness probe
// can never freeze behind a long publication.
func (m *Manager) tryRLockCacheDirectory() (func(), bool) {
	unlock, ok, _ := m.tryRLockCacheDirectoryStatus()
	return unlock, ok
}

// tryRLockCacheDirectoryStatus is tryRLockCacheDirectory with the inability to
// create or lock the lock file distinguished from ordinary contention. A
// cancel-aware disk read must fail closed on a broken lock path instead of
// polling it forever.
func (m *Manager) tryRLockCacheDirectoryStatus() (func(), bool, error) {
	if m.cacheDir == "" {
		return func() {}, true, nil
	}
	rw := cacheDirMutex(m.cacheDir)
	if !rw.TryRLock() {
		return nil, false, nil
	}
	unlockFile, ok, err := tryRLockCacheDir(m.cacheDir)
	if err != nil || !ok {
		rw.RUnlock()
		return nil, false, err
	}
	return func() {
		unlockFile()
		rw.RUnlock()
	}, true, nil
}

// cacheDirLockPollInterval bounds how often a cancel-aware lock wait retries a
// non-blocking directory or mutation lock. The first attempt normally succeeds;
// polling only happens while another reader or writer holds the lock.
const cacheDirLockPollInterval = 5 * time.Millisecond

// tryLockCacheDirectoryStatus attempts the exclusive process-local and
// cross-process advisory lock without waiting. ok=false means a reader or
// writer in this process or another one holds the directory, or the lock
// cannot be acquired at all; callers treat both as a deferred mutation.
func (m *Manager) tryLockCacheDirectoryStatus() (func(), bool, error) {
	if m.cacheDir == "" {
		return func() {}, true, nil
	}
	rw := cacheDirMutex(m.cacheDir)
	if !rw.TryLock() {
		return nil, false, nil
	}
	unlockFile, ok, err := tryLockCacheDir(m.cacheDir)
	if err != nil || !ok {
		rw.Unlock()
		return nil, false, err
	}
	return func() {
		unlockFile()
		rw.Unlock()
	}, true, nil
}

// tryLockCacheDirectory is tryLockCacheDirectoryStatus for callers that defer
// the mutation on any failure.
func (m *Manager) tryLockCacheDirectory() (func(), bool) {
	unlock, ok, _ := m.tryLockCacheDirectoryStatus()
	return unlock, ok
}

// lockCacheDirectoryContext acquires the exclusive directory lock for legacy
// migration while honoring ctx cancellation. A canceled warmup must unwind out
// of this wait instead of pinning its parse slot behind a reader or writer.
func (m *Manager) lockCacheDirectoryContext(ctx context.Context) (func(), error) {
	if m.cacheDir == "" {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for {
		unlock, ok, err := m.tryLockCacheDirectoryStatus()
		if err != nil {
			return nil, err
		}
		if ok {
			return unlock, nil
		}
		timer := time.NewTimer(cacheDirLockPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// rlockDiskMuContext acquires the cache mutation lock shared while honoring
// ctx cancellation, so a canceled warmup waiting behind disk I/O or a writer
// releases its parse slot instead of parking behind the mutation.
func (m *Manager) rlockDiskMuContext(ctx context.Context) error {
	return retryLockAttempt(ctx, m.diskMu.TryRLock)
}

// lockDiskMuContext acquires the cache mutation lock exclusively while honoring
// ctx cancellation for the legacy .url migration.
func (m *Manager) lockDiskMuContext(ctx context.Context) error {
	return retryLockAttempt(ctx, m.diskMu.TryLock)
}

// retryLockAttempt polls a non-blocking lock attempt until it succeeds or ctx
// is canceled. Go's mutexes cannot be waited on with a context, so every lock a
// canceled warmup could be parked on is retried this way.
func retryLockAttempt(ctx context.Context, try func() bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for {
		if try() {
			return nil
		}
		timer := time.NewTimer(cacheDirLockPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// rlockCacheDirectoryContext acquires the shared directory lock for a disk
// warmup while honoring ctx cancellation. Go's RWMutex cannot be waited on with
// a context, and an advisory lock held by another writer may last arbitrarily
// long, so both locks are retried non-blocking and the wait gives up as soon as
// the caller (or the last warmup waiter) cancels instead of pinning the parse
// slot and goroutine open behind a writer.
func (m *Manager) rlockCacheDirectoryContext(ctx context.Context) (func(), error) {
	if m.cacheDir == "" {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for {
		unlock, ok, err := m.tryRLockCacheDirectoryStatus()
		if err != nil {
			return nil, err
		}
		if ok {
			return unlock, nil
		}
		timer := time.NewTimer(cacheDirLockPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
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
	if ctx.Err() != nil || !cacheRouteValid(spec) || ctx.Err() != nil {
		return nil, false
	}
	key := guideCacheKey(spec)
	m.mu.Lock()
	entry := m.entries[key]
	if entry != nil && time.Since(entry.guide.LoadedAt) >= m.ttl {
		delete(m.entries, key)
		entry = nil
	}
	if entry != nil && entry.hopsStripped && !spec.ValidateHopsCanonicalOnly {
		m.mu.Unlock()
		return nil, false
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
	if !spec.ValidateHops(maps.Clone(entry.nativeHops)) || ctx.Err() != nil || !cacheRouteValid(spec) || ctx.Err() != nil {
		if !entry.diskBacked && m.cacheDir != "" && ctx.Err() == nil && cacheRouteValid(spec) && ctx.Err() == nil {
			return m.warmFromDisk(ctx, spec, key)
		}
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
	entry, ok, _ := m.warmFromDiskWithLive(ctx, spec, key, ctx, func() bool { return ctx.Err() == nil })
	return entry, ok
}

func (m *Manager) warmHasLiveWaiter(warm *guideWarm) bool {
	m.mu.Lock()
	if warm.waiters <= 0 {
		m.mu.Unlock()
		return false
	}
	checks := make([]func() bool, 0, len(warm.waiterChecks))
	for _, fn := range warm.waiterChecks {
		checks = append(checks, fn)
	}
	m.mu.Unlock()
	for _, fn := range checks {
		if fn == nil || fn() {
			return true
		}
	}
	return false
}

func (m *Manager) warmFromDiskWithLive(ctx context.Context, spec SourceSpec, key string, ownerCtx context.Context, liveCheck func() bool) (*guideEntry, bool, bool) {
	stillLive := func() bool {
		return ctx.Err() == nil && (liveCheck == nil || liveCheck())
	}
	if m.cacheDir == "" || !stillLive() || !cacheRouteValid(spec) || !stillLive() {
		return nil, false, ownerCtx != nil && ownerCtx.Err() != nil
	}
	for {
		m.mu.Lock()
		warm := m.warmups[key]
		owner := warm == nil
		if owner {
			parseCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			warm = &guideWarm{
				done:         make(chan struct{}),
				cancel:       cancel,
				ownerCtx:     ownerCtx,
				waiterChecks: make(map[uint64]func() bool, 1),
			}
			m.warmups[key] = warm
			go m.runWarm(parseCtx, spec, key, warm, m.gen.Load(), m.keyGen[key], m.keyGenEpoch)
		}
		warm.waiters++
		if warm.waiterChecks == nil {
			warm.waiterChecks = make(map[uint64]func() bool, 1)
		}
		warm.nextWaiter++
		waiterID := warm.nextWaiter
		warm.waiterChecks[waiterID] = stillLive
		m.mu.Unlock()
		select {
		case <-warm.done:
			m.mu.Lock()
			delete(warm.waiterChecks, waiterID)
			m.mu.Unlock()
			if !stillLive() {
				return nil, false, warm.ownerCanceledReject
			}
			if warm.entry == nil {
				if !owner && warm.ownerCanceledReject {
					continue
				}
				return nil, false, warm.ownerCanceledReject
			}
			if !entryHopsAllowed(spec, warm.entry.nativeHops, warm.entry.hopsStripped) || !stillLive() || !cacheRouteValid(spec) || !stillLive() {
				return nil, false, ownerCtx != nil && ownerCtx.Err() != nil
			}
			return warm.entry, true, false
		case <-ctx.Done():
			m.mu.Lock()
			delete(warm.waiterChecks, waiterID)
			warm.waiters--
			if warm.waiters == 0 {
				if m.warmups[key] == warm {
					delete(m.warmups, key)
				}
				warm.cancel()
			}
			m.mu.Unlock()
			return nil, false, false
		}
	}
}

func (m *Manager) runWarm(ctx context.Context, spec SourceSpec, key string, warm *guideWarm, gen, keyGen, keyGenEpoch uint64) {
	defer warm.cancel()
	liveCheck := func() bool {
		return ctx.Err() == nil && m.warmHasLiveWaiter(warm)
	}
	var loaded *guideEntry
	var ownerRejected bool
	if m.acquireParseSlot(ctx) == nil {
		guide, hops, stripped, rejected := m.readDiskWithLive(ctx, spec, key, liveCheck)
		if rejected && warm.ownerCtx != nil && warm.ownerCtx.Err() != nil {
			ownerRejected = true
		}
		if m.warmDiskHook != nil {
			m.warmDiskHook()
		}
		if guide != nil && liveCheck() {
			// The semaphore slot stays held through index construction: building
			// the index allocates a full copy of the guide's lookup tables, so
			// distinct guides must not do it concurrently beyond the same cap as
			// parsing. readDisk already validated these hops against spec.
			guide.SourceURL = spec.URL
			guide.FromCache = true
			loaded = indexGuide(guide)
			loaded.nativeHops = hops
			loaded.hopsStripped = stripped
			loaded.diskBacked = true
			loaded.lastUsed = time.Now()
			if m.warmIndexHook != nil {
				m.warmIndexHook()
			}
		}
		<-m.warmSem
	}

	cacheValid := false
	if loaded != nil && liveCheck() {
		cacheValid = cacheRouteValid(spec)
		if !cacheValid && warm.ownerCtx != nil && warm.ownerCtx.Err() != nil {
			ownerRejected = true
		}
		if !liveCheck() {
			cacheValid = false
		}
	}
	warm.ownerCanceledReject = ownerRejected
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

// noteWarmStage reports one blocking cleanup stage of a disk read to the
// testWarmStage hook, when one is installed.
func (m *Manager) noteWarmStage(stage string) {
	if m.testWarmStage != nil {
		m.testWarmStage(stage)
	}
}

// warmHopsAllowed reports whether spec's proxy policy still accepts the hop
// metadata recorded for a disk-warmed guide. A guide without hop metadata, or a
// caller without a policy, has nothing to validate. Validators may mutate the
// map they receive, so they always get a clone.
func warmHopsAllowed(spec SourceSpec, hops map[string]string) bool {
	return len(hops) == 0 || spec.ValidateHops == nil || spec.ValidateHops(maps.Clone(hops))
}

// entryHopsAllowed enforces both the stripped-hop opt-in contract and spec's
// hop validator before a cached guide entry may be served.
func entryHopsAllowed(spec SourceSpec, hops map[string]string, stripped bool) bool {
	if stripped && !spec.ValidateHopsCanonicalOnly {
		return false
	}
	return warmHopsAllowed(spec, hops)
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
	explicit := !day.IsZero()
	if explicit {
		var ok bool
		day, ok = isSelectableEPGDate(now, day)
		if !ok {
			return false
		}
	} else {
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
		inMem, memFresh := m.hasFreshMemoryGuide(spec, ch, key, day, explicit, now, maxAge, ttl)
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
		if m.hasFreshDIYPScheduleForChannel(spec, ch, day, explicit, now, maxAge) {
			return true
		}
	}
	return false
}

// hasFreshMemoryGuide checks one spec's in-memory guide for its exact key. It
// returns (freshInMemory, matched): freshInMemory is true when a fresh,
// hop-allowed copy of key already lives in memory (so the caller knows not to
// let an unparsed disk stat override a known channel/day mismatch).
func xmltvMatchesLookup(programs []Programme, explicit bool, day, now time.Time) bool {
	if explicit {
		return hasProgrammeOnDay(programs, civilDayStart(day, day.Location()))
	}
	current, next := FindNowNext(programs, now)
	return current != nil || next != nil || hasProgrammeOnDay(programs, civilDayStart(now, now.Location()))
}

// xmltvHasLiveOrUpcoming reports whether programs can satisfy a warm-cache
// shortcut without probing DIYP: an explicit-date lookup requires a programme
// on that day, whereas a live lookup requires a current or upcoming programme
// so finished-only XMLTV rows do not suppress a live DIYP schedule.
func xmltvHasLiveOrUpcoming(programs []Programme, explicit bool, day, now time.Time) bool {
	if explicit {
		return hasProgrammeOnDay(programs, civilDayStart(day, day.Location()))
	}
	current, next := FindNowNext(programs, now)
	return current != nil || next != nil
}

func (m *Manager) hasFreshMemoryGuide(spec SourceSpec, ch model.Channel, key string, day time.Time, explicit bool, now time.Time, maxAge, ttl time.Duration) (bool, bool) {
	m.mu.Lock()
	entry := m.entries[key]
	if entry == nil || entry.guide == nil {
		m.mu.Unlock()
		return false, false
	}
	age := now.Sub(entry.guide.LoadedAt)
	hops := maps.Clone(entry.nativeHops)
	stripped := entry.hopsStripped
	m.mu.Unlock()
	if age >= maxAge || age >= ttl {
		return false, false
	}
	if !entryHopsAllowed(spec, hops, stripped) {
		return false, false
	}
	if ch == nil {
		return true, true
	}
	programs, _, _ := entry.match(ch)
	programs = ApplyTVGShift(programs, ch[model.KeyTvgShift])
	return true, xmltvHasLiveOrUpcoming(programs, explicit, day, now)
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
// guide and its hop sidecars are inspected under diskMu and the shared
// cross-process directory lock so a concurrent commit or purge on any Manager
// or process cannot pair one publication's guide with another's hop policy.
// Both locks are acquired without waiting: when a local mutation or a writer in
// any process holds them, the probe reports a cache miss instead of stalling a
// foreground caller behind a long publication. Both .hops and .hops.bak are
// inspected independently of guide freshness so stale or missing guides cannot
// leave legacy, unreadable, corrupt or oversized hop sidecars on disk. The
// shared lock is released before calling ValidateHops.
func (m *Manager) hasFreshDiskGuide(spec SourceSpec, key string, now time.Time, maxAge, ttl time.Duration) bool {
	if m.cacheDir == "" {
		return false
	}
	name := filepath.Join(m.cacheDir, key)
	if !m.diskMu.TryRLock() {
		// A cache mutation is in progress. Like directory-lock contention, a
		// foreground probe reports a miss instead of waiting behind disk I/O.
		return false
	}
	unlockDir, locked := m.tryRLockCacheDirectory()
	if !locked {
		m.diskMu.RUnlock()
		return false
	}
	inspection := inspectHopsSidecars(name)
	if inspection.purge {
		unlockDir()
		m.diskMu.RUnlock()
		// Never wait for the exclusive purge locks here: another reader may hold
		// the directory shared indefinitely (it is parsing a guide), and a
		// foreground freshness check must report a miss instead of stalling.
		// The purge stays deferred until a later probe finds the locks free.
		m.tryPurgeLegacyHopsEntry(key)
		return false
	}
	if !inspection.ok {
		unlockDir()
		m.diskMu.RUnlock()
		return false
	}
	if inspection.stripped && !spec.ValidateHopsCanonicalOnly {
		unlockDir()
		m.diskMu.RUnlock()
		return false
	}
	info, err := os.Lstat(name)
	if err != nil || !freshGuideFile(info, now, min(maxAge, ttl)) {
		unlockDir()
		m.diskMu.RUnlock()
		return false
	}
	unlockDir()
	m.diskMu.RUnlock()
	return warmHopsAllowed(spec, inspection.hops)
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
func (m *Manager) hasFreshDIYPScheduleForChannel(spec SourceSpec, ch model.Channel, day time.Time, explicit bool, now time.Time, maxAge time.Duration) bool {
	shift, _ := ParseTVGShift(ch[model.KeyTvgShift])
	dayStart := civilDayStart(day, day.Location())
	start, end := dayStart.Add(-shift), addCivilDays(dayStart, 1).Add(-shift)
	// The provider's day is the requester's day shifted by tvg-shift and can
	// span two civil dates, exactly like lookupDIYP's request window. Also
	// check the preceding provider date for an overnight programme that is
	// still usable across the window boundary (matching lookupDIYP backfill).
	firstDate := civilDayStart(start, start.Location())
	prevDate := addCivilDays(firstDate, -1)
	lastDate := civilDayStart(end.Add(-time.Nanosecond), end.Location())
	requestIsToday := !explicit || sameCivilDay(dayStart, now)
	providerNow := now.Add(-shift)
	overnightThreshold := start
	if !explicit {
		overnightThreshold = providerNow
	}
	specKey := diypSpecKey(spec)
	for _, candidate := range diypChannelNames(ch) {
		firstDateSuppressesBackfill := false
		for date := firstDate; !date.After(lastDate); date = addCivilDays(date, 1) {
			ttl := diypScheduleTTL(date, now)
			window := ttl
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
			var age time.Duration
			matched := false
			if entry != nil && entry.specKey == specKey && sameCivilDay(entry.date, date) {
				age = now.Sub(entry.fetchedAt)
				if age < ttl {
					hops = entry.nativeHops
					programs = entry.programs
					matched = true
				}
			}
			m.mu.Unlock()
			if !matched || !warmHopsAllowed(spec, hops) {
				continue
			}
			if date.Equal(firstDate) && !diypNeedsOvernightBackfill(programs, start) {
				firstDateSuppressesBackfill = true
			}
			if age >= window {
				continue
			}
			if explicit {
				if hasProgrammeInInterval(programs, start, end) {
					return true
				}
				continue
			}
			if current, next := FindNowNextSorted(programs, providerNow); current != nil || next != nil {
				return true
			}
		}
		if firstDateSuppressesBackfill {
			continue
		}
		window := diypScheduleTTL(prevDate, now)
		if (sameCivilDay(prevDate, now) || requestIsToday) && (maxAge <= 0 || maxAge < window) {
			window = maxAge
		}
		key := diypCacheKey(spec, candidate.value, prevDate)
		m.mu.Lock()
		entry := m.diyp[key]
		var hops map[string]string
		var programs []Programme
		fresh := false
		if entry != nil && entry.specKey == specKey && sameCivilDay(entry.date, prevDate) {
			if now.Sub(entry.fetchedAt) < window {
				hops = entry.nativeHops
				programs = entry.programs
				fresh = true
			}
		}
		m.mu.Unlock()
		if fresh && warmHopsAllowed(spec, hops) && hasOvernightProgrammeAt(programs, start, overnightThreshold) {
			return true
		}
	}
	return false
}

func diypNeedsOvernightBackfill(schedule []Programme, threshold time.Time) bool {
	return len(schedule) == 0 || schedule[0].Start.After(threshold)
}

func hasOvernightProgrammeAt(programs []Programme, boundary, threshold time.Time) bool {
	for i, p := range programs {
		if stop := EffectiveStopSorted(programs, i); !p.Start.IsZero() && !p.Start.After(boundary) && stop.After(threshold) {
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
	return hasProgrammeInInterval(programs, day, addCivilDays(day, 1))
}

func hasProgrammeInInterval(programs []Programme, start, end time.Time) bool {
	for i, p := range programs {
		if p.Start.IsZero() || !p.Start.Before(end) {
			continue
		}
		stop := EffectiveStopSorted(programs, i)
		if stop.IsZero() {
			// A final open-ended row only overlaps the interval containing its
			// own start; without this bound it would match every later day.
			if p.Start.Before(start) {
				continue
			}
		} else if !stop.After(start) {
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
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		m.mu.Lock()
		entry := m.entries[key]
		if entry != nil && time.Since(entry.guide.LoadedAt) >= m.ttl {
			delete(m.entries, key)
			entry = nil
		}
		if cacheAllowed && entry != nil {
			if entry.hopsStripped && !spec.ValidateHopsCanonicalOnly {
				// Entry was warmed with stripped canonical-only disk hops;
				// callers without the same opt-in must not use or validate it.
			} else if len(entry.nativeHops) == 0 || spec.ValidateHops == nil {
				entry.lastUsed = time.Now()
				m.mu.Unlock()
				return entry, true, nil
			} else {
				m.mu.Unlock()
				valid := spec.ValidateHops(maps.Clone(entry.nativeHops))
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
				cacheAllowed = cacheRouteValid(spec)
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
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
					if entry.diskBacked {
						m.mu.Unlock()
						if err := m.invalidateEntryContext(ctx, key); err != nil {
							return nil, false, err
						}
						m.mu.Lock()
					}
				}
			}
		}
		flight := flights[key]
		if flight != nil && flight.nativeHopsFn != nil && spec.ValidateHops != nil {
			m.mu.Unlock()
			liveHops := flight.nativeHopsFn()
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			valid := len(liveHops) == 0 || spec.ValidateHops(maps.Clone(liveHops))
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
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
			flight = &guideFlight{
				done:         make(chan struct{}),
				cancel:       cancel,
				ownerCtx:     ctx,
				waiterCtxs:   make(map[uint64]context.Context, 1),
				keyGen:       m.keyGen[key],
				keyGenEpoch:  m.keyGenEpoch,
				nativeHopsFn: spec.NativeHops,
			}
			flights[key] = flight
			spec.Headers = maps.Clone(spec.Headers)
			go m.runLoad(loadCtx, client, spec, key, flight)
		}
		flight.waiters++
		if flight.waiterCtxs == nil {
			flight.waiterCtxs = make(map[uint64]context.Context, 1)
		}
		flight.nextWaiter++
		waiterID := flight.nextWaiter
		flight.waiterCtxs[waiterID] = ctx
		m.mu.Unlock()

		select {
		case <-flight.done:
			m.mu.Lock()
			delete(flight.waiterCtxs, waiterID)
			m.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			if !owner && flight.diskOwnerCanceled {
				continue
			}
			if flight.cached {
				validRoute := cacheRouteValid(spec)
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
				if !validRoute {
					continue
				}
			}
			if (flight.hopsStripped || (flight.entry != nil && flight.entry.hopsStripped)) && !spec.ValidateHopsCanonicalOnly {
				if !retried {
					retried = true
					continue
				}
				if flight.err == nil {
					return nil, false, errors.New("XMLTV cache entry has stripped hop metadata")
				}
			}
			if !owner && spec.ValidateHops != nil {
				drifted := (flight.err == nil && !flight.cacheValid) ||
					(len(flight.observedHops) > 0 && !spec.ValidateHops(maps.Clone(flight.observedHops)))
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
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
			delete(flight.waiterCtxs, waiterID)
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

func (m *Manager) flightHasLiveWaiter(flight *guideFlight) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if flight.waiters <= 0 {
		return false
	}
	for _, wctx := range flight.waiterCtxs {
		if wctx == nil || wctx.Err() == nil {
			return true
		}
	}
	return false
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
	var hopsStripped bool
	var pending string
	liveCheck := func() bool {
		return ctx.Err() == nil && m.flightHasLiveWaiter(flight)
	}
	var diskOwnerCanceled bool
	if !spec.ForceRefresh {
		entry, _, diskOwnerCanceled = m.warmFromDiskWithLive(ctx, spec, key, flight.ownerCtx, liveCheck)
	}
	var hopsValidatedForDisk bool
	var diskHopsOK bool = true
	if entry != nil {
		flight.cached = true
		hops = entry.nativeHops
		hopsStripped = entry.hopsStripped
	} else if !spec.ForceRefresh && (diskOwnerCanceled || (flight.ownerCtx != nil && flight.ownerCtx.Err() != nil)) && liveCheck() {
		// The flight's canceled owner did not return a disk guide (e.g. it
		// rejected or canceled during pre-warm/post-warm validation or disk
		// lookup); let live joiners retry disk warmup under their own policy
		// instead of issuing a network download on the canceled owner's behalf.
		flight.diskOwnerCanceled = true
		flight.err = context.Canceled
	} else {
		// Verify a live caller is still waiting before claiming a download slot
		// or invoking the transport; a sole waiter may have canceled inside
		// warmFromDisk's ValidateHops or CacheValid callback before its select
		// branch ran flight.cancel().
		if !liveCheck() {
			if err := ctx.Err(); err != nil {
				flight.err = err
			} else {
				flight.err = context.Canceled
			}
		} else {
			// Keep the slot until the closed spool is published or removed. Slow
			// disk writes then cannot queue unbounded files behind diskMu.
			var ownerDone <-chan struct{}
			if !spec.ForceRefresh && flight.ownerCtx != nil {
				ownerDone = flight.ownerCtx.Done()
			}
			if m.downloadWaitHook != nil {
				m.downloadWaitHook()
			}
			select {
			case m.downloadSem <- struct{}{}:
				defer func() { <-m.downloadSem }()
				if !liveCheck() {
					if err := ctx.Err(); err != nil {
						flight.err = err
					} else {
						flight.err = context.Canceled
					}
				} else if !spec.ForceRefresh && flight.ownerCtx != nil && flight.ownerCtx.Err() != nil {
					flight.diskOwnerCanceled = true
					flight.err = context.Canceled
				} else {
					var netHops map[string]string
					var netHopsCollected bool
					entry, pending, netHops, netHopsCollected, diskHopsOK, flight.err = m.loadNetworkGuide(ctx, client, spec, liveCheck)
					if netHopsCollected {
						hops = netHops
						hopsValidatedForDisk = true
					}
				}
			case <-ownerDone:
				if liveCheck() {
					flight.diskOwnerCanceled = true
					flight.err = context.Canceled
				} else if err := ctx.Err(); err != nil {
					flight.err = err
				} else {
					flight.err = context.Canceled
				}
			case <-ctx.Done():
				flight.err = ctx.Err()
			}
		}
		if pending != "" {
			defer removeCacheFile(pending)
		}
		if !hopsValidatedForDisk && flight.nativeHopsFn != nil && !errors.Is(flight.err, context.Canceled) && liveCheck() {
			// Failed requests can also have reached a hop whose proxy has changed.
			hops = maps.Clone(flight.nativeHopsFn())
		}
	}
	flight.entry = entry
	flight.observedHops = hops
	flight.hopsStripped = hopsStripped
	flight.cacheValid = entry != nil && liveCheck() && cacheRouteValid(spec) && liveCheck()
	fetched := flight.cacheValid && !flight.cached
	if fetched {
		entry.nativeHops = hops
		entry.hopsStripped = false
	}

	// Validate and sanitize disk hop metadata before registering pendingDisk or
	// acquiring diskMu so a ValidateHops callback that inspects Manager state
	// (such as CacheStats) cannot deadlock. The raw hops are handed to the
	// publication below so it can record whether the disk route was stripped.
	if fetched && m.cacheDir != "" && !hopsValidatedForDisk {
		_, _, diskHopsOK = prepareHopsForDiskLive(spec, hops, liveCheck)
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
			flight.entry.diskBacked = m.cacheDir != "" && diskHopsOK && pending != ""
			m.entries[key] = flight.entry
			m.enforceMemoryCapLocked(key)
			if m.cacheDir != "" && diskHopsOK {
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
		if os.MkdirAll(m.cacheDir, 0o700) == nil {
			if unlockDir, err := m.lockCacheDirectory(); err == nil {
				staged := m.stageGuideCacheFile(pending)
				if m.stageHook != nil {
					m.stageHook(staged)
				}
				if staged == "" {
					_ = m.removeCacheFilesDirLocked(key)
				} else {
					m.publishCacheFilesDirLocked(key, staged, spec.URL, hops, spec.ValidateHopsCanonicalOnly)
					_ = removeCacheFile(staged)
				}
				unlockDir()
			}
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
func (m *Manager) loadNetworkGuide(ctx context.Context, client *http.Client, spec SourceSpec, liveCheck func() bool) (*guideEntry, string, map[string]string, bool, bool, error) {
	stillLive := func() bool {
		return ctx.Err() == nil && (liveCheck == nil || liveCheck())
	}
	started := time.Now()
	file, err := downloadGuide(ctx, client, spec)
	if err != nil {
		return nil, "", nil, false, false, err
	}
	keepFile := false
	defer func() {
		file.Close()
		if !keepFile {
			_ = removeCacheFile(file.Name())
		}
	}()

	if err := m.acquireParseSlot(ctx); err != nil {
		return nil, "", nil, false, false, err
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
		return entry, "", nil, false, false, err
	}
	if !stillLive() {
		if err := ctx.Err(); err != nil {
			return nil, "", nil, false, false, err
		}
		return nil, "", nil, false, false, context.Canceled
	}
	var hops map[string]string
	hopsCollected := false
	if spec.NativeHops != nil {
		hops = maps.Clone(spec.NativeHops())
		hopsCollected = true
		if !stillLive() {
			if err := ctx.Err(); err != nil {
				return nil, "", hops, true, false, err
			}
			return nil, "", hops, true, false, context.Canceled
		}
	}
	if m.cacheDir != "" {
		info, err := file.Stat()
		if err == nil {
			sidecarBytes, diskHopsOK := hopsSidecarBytesForSnapshot(spec, hops, liveCheck)
			if !stillLive() {
				if err := ctx.Err(); err != nil {
					return nil, "", hops, hopsCollected, false, err
				}
				return nil, "", hops, hopsCollected, false, context.Canceled
			}
			if m.maxDiskBytes <= 0 || info.Size() <= m.maxDiskBytes-int64(len(diskURLSidecar(spec.URL)))-sidecarBytes {
				keepFile = true
				return entry, file.Name(), hops, hopsCollected, diskHopsOK, nil
			}
			return entry, "", hops, hopsCollected, diskHopsOK, nil
		}
	}
	return entry, "", hops, hopsCollected, true, nil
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
		input = appendHashField(input, strings.TrimSpace(spec.Timezone))
	} else {
		input = appendHashField(input, "")
	}
	input = appendCacheHeaders(input, spec.Headers)
	digest := sha256.Sum256(input)
	return cachePrefix + hex.EncodeToString(digest[:]) + cacheSuffix
}

type xtreamZoneEntry struct {
	loc       *time.Location
	expiresAt time.Time
}

func xtreamAccountTimezoneKey(spec SourceSpec, headers map[string]string) string {
	var scratch [256]byte
	input := scratch[:0]
	input = appendHashField(input, normalizeXtreamServerURL(spec.URL))
	input = appendHashField(input, "transport:"+strings.TrimSpace(spec.TransportKey))
	input = appendHashField(input, spec.Username)
	input = appendHashField(input, spec.Password)
	input = appendCacheHeaders(input, headers)
	digest := sha256.Sum256(input)
	return hex.EncodeToString(digest[:])
}

func (m *Manager) resolveXtreamAccountTimezone(ctx context.Context, client *http.Client, spec SourceSpec, headers map[string]string) *time.Location {
	if m == nil {
		_, loc, _ := FetchXtreamServerTimezone(ctx, client, spec.URL, spec.Username, spec.Password, headers)
		return loc
	}
	key := xtreamAccountTimezoneKey(spec, headers)
	now := time.Now()
	m.mu.Lock()
	gen := m.cacheGen
	if entry, ok := m.xtreamZones[key]; ok {
		if now.Before(entry.expiresAt) {
			m.mu.Unlock()
			return entry.loc
		}
		delete(m.xtreamZones, key)
	}
	m.mu.Unlock()

	_, loc, err := FetchXtreamServerTimezone(ctx, client, spec.URL, spec.Username, spec.Password, headers)
	if err != nil && isContextCancelError(ctx, err) {
		return nil
	}
	ttl := xtreamZoneHitTTL
	if loc == nil {
		ttl = xtreamZoneMissTTL
	}
	fetchedAt := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cacheGen != gen {
		return loc
	}
	if m.xtreamZones == nil {
		m.xtreamZones = make(map[string]xtreamZoneEntry)
	}
	if len(m.xtreamZones) >= maxXtreamZoneCacheEntries {
		for k, v := range m.xtreamZones {
			if !fetchedAt.Before(v.expiresAt) {
				delete(m.xtreamZones, k)
			}
		}
		if len(m.xtreamZones) >= maxXtreamZoneCacheEntries {
			var oldestKey string
			var oldestExp time.Time
			for k, v := range m.xtreamZones {
				if oldestKey == "" || v.expiresAt.Before(oldestExp) {
					oldestKey, oldestExp = k, v.expiresAt
				}
			}
			if oldestKey != "" {
				delete(m.xtreamZones, oldestKey)
			}
		}
	}
	m.xtreamZones[key] = xtreamZoneEntry{loc: loc, expiresAt: fetchedAt.Add(ttl)}
	return loc
}

func (m *Manager) readDisk(ctx context.Context, spec SourceSpec, key string) (*Guide, map[string]string, bool) {
	guide, hops, stripped, _ := m.readDiskWithLive(ctx, spec, key, nil)
	return guide, hops, stripped
}

func (m *Manager) readDiskWithLive(ctx context.Context, spec SourceSpec, key string, liveCheck func() bool) (*Guide, map[string]string, bool, bool) {
	stillLive := func() bool {
		return ctx.Err() == nil && (liveCheck == nil || liveCheck())
	}
	if m.cacheDir == "" || !stillLive() {
		return nil, nil, false, false
	}
	// Rewrite a pre-upgrade .url label that still carries credentials before the
	// guide is served. The migration re-reads and re-checks the sidecar under
	// diskMu, so a label another writer already sanitized is left untouched. Its
	// lock waits honor ctx so a canceled warmup releases its parse slot instead
	// of parking behind the directory lock.
	m.noteWarmStage(warmStageMigrate)
	m.migrateLegacyURLSidecar(ctx, key)
	if ctx.Err() != nil {
		return nil, nil, false, false
	}
	ttl := m.currentTTL()
	name := filepath.Join(m.cacheDir, key)

	// Hold diskMu.RLock and the shared cross-process directory lock only across
	// inspecting the sidecars and opening the guide file so a concurrent commit
	// or purge on any Manager or process cannot pair this guide with another
	// publication's hop policy, while XMLTV parsing and ValidateHops run
	// completely unlocked. Both waits honor ctx for the same reason.
	m.noteWarmStage(warmStageDiskLock)
	if err := m.rlockDiskMuContext(ctx); err != nil {
		return nil, nil, false, false
	}
	m.mu.Lock()
	pending := m.pendingDisk[key] != nil
	m.mu.Unlock()
	if pending {
		m.diskMu.RUnlock()
		return nil, nil, false, false
	}
	unlockDir, err := m.rlockCacheDirectoryContext(ctx)
	if err != nil {
		m.diskMu.RUnlock()
		return nil, nil, false, false
	}

	// Inspect BOTH .hops and .hops.bak independently of guide freshness (even
	// when the guide is stale or missing) so legacy, unreadable, corrupt or
	// oversized sidecars are purged fail-closed instead of lingering on disk.
	inspection := inspectHopsSidecars(name)
	if inspection.purge {
		unlockDir()
		m.diskMu.RUnlock()
		// Defer instead of waiting: a canceled warmup must not pin its parse slot
		// behind the exclusive purge lock, and another reader may hold the
		// directory shared for as long as it parses. The entry stays failed
		// closed and a later read or probe retries the purge.
		m.noteWarmStage(warmStagePurge)
		m.tryPurgeLegacyHopsEntry(key)
		return nil, nil, false, false
	}
	if !inspection.ok {
		unlockDir()
		m.diskMu.RUnlock()
		return nil, nil, false, false
	}
	// An entry published by a canonical-only caller recorded routes with query,
	// userinfo and fragment components removed. Without the same opt-in this
	// caller's validator may depend on those components, so it must not serve
	// (or validate) the incomplete route: refetch instead.
	if inspection.stripped && !spec.ValidateHopsCanonicalOnly {
		unlockDir()
		m.diskMu.RUnlock()
		return nil, nil, false, false
	}
	hops := inspection.hops

	info, err := os.Lstat(name)
	if err != nil || !freshGuideFile(info, time.Now(), ttl) {
		unlockDir()
		m.diskMu.RUnlock()
		return nil, nil, false, false
	}
	expectedID, present, idErr := captureFileIdentity(name)
	if idErr != nil || !present {
		unlockDir()
		m.diskMu.RUnlock()
		return nil, nil, false, false
	}
	if m.testBeforeGuideOpen != nil {
		m.testBeforeGuideOpen(name)
	}
	file, err := openReadShareDelete(name)
	if err != nil {
		unlockDir()
		m.diskMu.RUnlock()
		return nil, nil, false, false
	}
	openedID, openedErr := fileIdentityFromFile(file)
	actual, statErr := file.Stat()
	if openedErr != nil || statErr != nil || openedID != expectedID || !actual.Mode().IsRegular() ||
		!freshGuideFile(actual, time.Now(), ttl) {
		unlockDir()
		m.diskMu.RUnlock()
		file.Close()
		return nil, nil, false, false
	}
	unlockDir()
	m.diskMu.RUnlock()
	defer file.Close()

	// A plain-XML *os.File implements io.ReadSeeker, so ParseXMLTV streams it
	// without a replay copy and only rewinds for a malformed guide.
	guide, err := parseXMLTVSeekable(ctx, file, 0, maxXMLTVBytes, time.Now())
	if err != nil {
		return nil, nil, false, false
	}
	if len(hops) > 0 && spec.ValidateHops != nil {
		if !stillLive() {
			return nil, nil, false, false
		}
		valid := spec.ValidateHops(maps.Clone(hops))
		if !valid {
			return nil, nil, false, true
		}
		if !stillLive() {
			return nil, nil, false, false
		}
	}
	// Use the opened file's mtime: it is the timestamp whose freshness just
	// passed validation above. A same-inode update between the preliminary Lstat
	// and the open makes the Lstat value stale, and in-memory expiration must
	// track the guide that was actually parsed.
	guide.LoadedAt = actual.ModTime()
	return guide, hops, inspection.stripped, false
}

// commitDiskLocked publishes a completed download. The caller serializes the
// call (it must not hold m.mu, which is not needed for disk work). The cached
// guide and its hop sidecar stay paired and non-destructive: if publishing the
// guide fails after updating the hop sidecar, the previous hop sidecar is
// restored so disk state never pairs an old guide with new hop metadata.
func (m *Manager) commitDiskLocked(key, pending, sourceURL string, hops map[string]string) {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	m.publishCacheFilesLocked(key, pending, sourceURL, hops, false)
}

// prepareHopsForDisk converts live native proxy hops into the disk .hops
// contract and checks spec.ValidateHops BEFORE any disk lock or pendingDisk
// state is held. Guides whose live hop URLs had userinfo, query strings or
// fragments stripped stay memory-only unless spec.ValidateHopsCanonicalOnly
// explicitly declares that ValidateHops ignores them. The reported stripped
// flag records that the persisted routes lost URL components and is written
// into the sidecar so a caller without the same opt-in can refuse them.
func prepareHopsForDisk(spec SourceSpec, hops map[string]string) (clean map[string]string, stripped bool, ok bool) {
	return prepareHopsForDiskLive(spec, hops, nil)
}

func prepareHopsForDiskLive(spec SourceSpec, hops map[string]string, liveCheck func() bool) (clean map[string]string, stripped bool, ok bool) {
	cleanHops, wasStripped, safe := hopsForDisk(hops, spec.ValidateHopsCanonicalOnly)
	if !safe {
		return nil, false, false
	}
	if len(cleanHops) > 0 && spec.ValidateHops != nil {
		if liveCheck != nil && !liveCheck() {
			return nil, false, false
		}
		v1 := spec.ValidateHops(maps.Clone(hops))
		if liveCheck != nil && !liveCheck() {
			return nil, false, false
		}
		v2 := spec.ValidateHops(maps.Clone(cleanHops))
		if liveCheck != nil && !liveCheck() {
			return nil, false, false
		}
		if v1 != v2 {
			return nil, false, false
		}
	}
	return cleanHops, wasStripped, true
}

// hopsForDisk converts a route's native proxy decisions into the metadata that
// may be written to the .hops sidecar. Disk hop keys are scheme+host+path only:
// userinfo, query strings and fragments never reach disk. When allowStripped is
// false, any hop URL that carried userinfo, query or fragment is rejected so
// the guide stays memory-only (avoiding future policy drift if a PAC rule later
// inspects query parameters). Only direct routing and credential-free proxy
// URLs are allowed as decision values; anything else keeps the guide
// memory-only. The stripped result reports whether any route had components
// removed; it is persisted so readers can enforce the same contract.
func hopsForDisk(hops map[string]string, allowStripped bool) (clean map[string]string, stripped bool, ok bool) {
	if len(hops) == 0 {
		return nil, false, true
	}
	clean = make(map[string]string, len(hops))
	for raw, decision := range hops {
		if !diskHopDecisionAllowed(decision) {
			return nil, false, false
		}
		route, wasStripped, routeOK := diskHopKeyChecked(raw)
		if !routeOK || (wasStripped && !allowStripped) {
			return nil, false, false
		}
		if wasStripped {
			stripped = true
		}
		if existing, seen := clean[route]; seen && existing != decision {
			// Two different signed URLs collapsed onto one route with different
			// proxy decisions; persisting either would misrepresent the other.
			return nil, false, false
		}
		clean[route] = decision
	}
	return clean, stripped, true
}

// diskHopKey reduces a request URL to the key persisted in a .hops or .url
// sidecar: normalized scheme, host and path only. The display redaction
// allowlist is deliberately not used here — a query value worth showing (such
// as "id") can still be a private feed credential and must never reach disk.
func diskHopKey(raw string) (string, bool) {
	key, _, ok := diskHopKeyChecked(raw)
	return key, ok
}

func diskHopKeyChecked(raw string) (key string, stripped bool, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return "", false, false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false, false
	}
	stripped = u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != ""
	u.Scheme = scheme
	u.Host = strings.ToLower(u.Host)
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	canonical := u.String()
	if canonical != raw {
		// Any byte the disk contract rewrites (a mixed-case scheme or host, or
		// surrounding whitespace) changes the route a validator later sees. A
		// case-sensitive validator may depend on that exact spelling, so the
		// entry requires the same ValidateHopsCanonicalOnly opt-in as a route
		// that lost userinfo, query or fragment components.
		stripped = true
	}
	return canonical, stripped, true
}

// diskURLSidecar formats the query-free, userinfo-free label persisted in .url
// sidecars so feed credentials under display-allowlisted parameters (such as
// "id") or userinfo never reach disk.
func diskURLSidecar(sourceURL string) string {
	if clean, ok := diskHopKey(sourceURL); ok {
		return clean
	}
	return ""
}

// diskHopDecisionAllowed enforces a strict allowlist on .hops decision values:
// only direct routing ("" / "direct") and credential-free proxy URLs using a
// supported proxy scheme (http, https, socks5, socks5h) with no userinfo,
// query, fragment or non-root path may be persisted. Opaque error diagnostics
// (which can carry secret tokens) keep the guide memory-only.
func diskHopDecisionAllowed(decision string) bool {
	if decision == "" || decision == "direct" {
		return true
	}
	if strings.TrimSpace(decision) != decision {
		return false
	}
	u, err := url.Parse(decision)
	if err != nil || u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return false
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return false
	}
	return (u.Path == "" || u.Path == "/") && u.RawPath == ""
}

var (
	// errLegacyHopsSidecar marks a .hops file written before the disk contract
	// stripped query strings and userinfo. Such a file is never trusted.
	errLegacyHopsSidecar  = errors.New("epg: unversioned hop sidecar")
	errInvalidHopsSidecar = errors.New("epg: invalid hop sidecar")
)

// hopsSidecarFile is the versioned on-disk .hops payload. Version 2 carries
// scheme+host+path keys only; older releases wrote a bare map whose keys could
// still contain signed URLs or proxy credentials. Stripped records that at
// least one persisted route lost userinfo, query or fragment components, so a
// reader whose validator may depend on them must refuse the entry.
type hopsSidecarFile struct {
	Version  int               `json:"version"`
	Stripped bool              `json:"stripped"`
	Hops     map[string]string `json:"hops"`
}

func marshalHopsSidecar(hops map[string]string, stripped bool) ([]byte, error) {
	return json.Marshal(hopsSidecarFile{Version: hopsSidecarVersion, Stripped: stripped, Hops: hops})
}

// decodeHopsSidecar parses a versioned .hops payload strictly and validates it
// against the disk contract. The envelope is scanned token by token so unknown
// fields and duplicate keys (which plain unmarshalling silently tolerates and
// last-value-wins resolution could hide) are rejected instead of ignored. A
// bare legacy map (or any other version) is rejected with errLegacyHopsSidecar;
// a missing "stripped", missing/null/non-object "hops", duplicate hop keys,
// non-string decisions (including null), or entries that violate the canonical
// disk key or allowed decision contract are rejected with
// errInvalidHopsSidecar. The returned flag reports whether the persisted routes
// had URL components stripped.
func decodeHopsSidecar(data []byte) (hops map[string]string, stripped bool, err error) {
	decoder := stdjson.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return nil, false, errInvalidHopsSidecar
	}
	if delim, ok := token.(stdjson.Delim); !ok || delim != '{' {
		return nil, false, errInvalidHopsSidecar
	}
	var (
		version       int
		versionSeen   bool
		hopsSeen      bool
		strippedSeen  bool
		strippedValue bool
	)
	for decoder.More() {
		fieldToken, err := decoder.Token()
		if err != nil {
			return nil, false, errInvalidHopsSidecar
		}
		field, ok := fieldToken.(string)
		if !ok {
			return nil, false, errInvalidHopsSidecar
		}
		switch field {
		case "version":
			if versionSeen {
				return nil, false, errInvalidHopsSidecar
			}
			versionSeen = true
			valueToken, err := decoder.Token()
			if err != nil {
				return nil, false, errInvalidHopsSidecar
			}
			number, ok := valueToken.(stdjson.Number)
			if !ok {
				return nil, false, errInvalidHopsSidecar
			}
			parsed, convErr := strconv.Atoi(number.String())
			if convErr != nil {
				return nil, false, errInvalidHopsSidecar
			}
			version = parsed
		case "stripped":
			if strippedSeen {
				return nil, false, errInvalidHopsSidecar
			}
			strippedSeen = true
			valueToken, err := decoder.Token()
			if err != nil {
				return nil, false, errInvalidHopsSidecar
			}
			flag, ok := valueToken.(bool)
			if !ok {
				return nil, false, errInvalidHopsSidecar
			}
			strippedValue = flag
		case "hops":
			if hopsSeen {
				return nil, false, errInvalidHopsSidecar
			}
			hopsSeen = true
			decoded, decodeErr := decodeHopsMap(decoder)
			if decodeErr != nil {
				return nil, false, decodeErr
			}
			hops = decoded
		default:
			return nil, false, errInvalidHopsSidecar
		}
	}
	if token, err := decoder.Token(); err != nil {
		return nil, false, errInvalidHopsSidecar
	} else if delim, ok := token.(stdjson.Delim); !ok || delim != '}' {
		return nil, false, errInvalidHopsSidecar
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		// Anything after the envelope (a second value or trailing garbage) means
		// this is not the exact document the contract describes.
		return nil, false, errInvalidHopsSidecar
	}
	if version != hopsSidecarVersion {
		return nil, false, errLegacyHopsSidecar
	}
	if !strippedSeen || !hopsSeen || hops == nil {
		return nil, false, errInvalidHopsSidecar
	}
	for k, decision := range hops {
		canonical, hadStripped, ok := diskHopKeyChecked(k)
		if !ok || hadStripped || canonical != k || !diskHopDecisionAllowed(decision) {
			return nil, false, errInvalidHopsSidecar
		}
	}
	return hops, strippedValue, nil
}

// decodeHopsMap scans the "hops" object, requiring every key to be unique and
// every value to be a JSON string. A null decision would otherwise unmarshal
// into "" and be treated as direct routing.
func decodeHopsMap(decoder *stdjson.Decoder) (map[string]string, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, errInvalidHopsSidecar
	}
	if delim, ok := token.(stdjson.Delim); !ok || delim != '{' {
		return nil, errInvalidHopsSidecar
	}
	hops := make(map[string]string)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, errInvalidHopsSidecar
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, errInvalidHopsSidecar
		}
		if _, duplicate := hops[key]; duplicate {
			return nil, errInvalidHopsSidecar
		}
		valueToken, err := decoder.Token()
		if err != nil {
			return nil, errInvalidHopsSidecar
		}
		decision, ok := valueToken.(string)
		if !ok {
			return nil, errInvalidHopsSidecar
		}
		hops[key] = decision
	}
	if token, err := decoder.Token(); err != nil {
		return nil, errInvalidHopsSidecar
	} else if delim, ok := token.(stdjson.Delim); !ok || delim != '}' {
		return nil, errInvalidHopsSidecar
	}
	return hops, nil
}

// hopsInspection is the result of inspecting one cache entry's policy
// sidecars. hops/stripped describe a valid primary .hops; ok reports that the
// entry may be served (no interrupted update, no invalid sidecar); purge
// reports that legacy, corrupt or contract-violating metadata requires removing
// the whole entry.
type hopsInspection struct {
	hops     map[string]string
	stripped bool
	ok       bool
	purge    bool
}

// inspectHopsSidecars inspects BOTH primary .hops and .hops.bak independently
// of guide freshness. It returns:
//   - ok with the decoded hops (and their stripped flag) when no backup exists
//     and primary .hops is absent or a valid versioned disk-contract sidecar;
//   - neither ok nor purge when an interrupted versioned update left an empty
//     or valid versioned .hops.bak and primary .hops is absent or valid
//     versioned (fail-closed without disrupting an in-progress transaction);
//   - purge when EITHER sidecar is legacy, violates the disk contract, is
//     corrupt JSON, or cannot be read/classified within the read limit
//     (oversized, unreadable, symlink/non-regular).
func inspectHopsSidecars(name string) hopsInspection {
	var state hopsInspection
	hasBackup := false
	bakData, bakErr := readEPGSidecar(name + hopsBackupSuffix)
	if bakErr == nil {
		hasBackup = true
		if len(bytes.TrimSpace(bakData)) > 0 {
			if _, _, err := decodeHopsSidecar(bakData); err != nil {
				state.purge = true
			}
		}
	} else if !errors.Is(bakErr, os.ErrNotExist) {
		hasBackup = true
		state.purge = true
	}

	hopsData, hopsErr := readEPGSidecar(name + hopsSuffix)
	if hopsErr == nil {
		decoded, stripped, decodeErr := decodeHopsSidecar(hopsData)
		if decodeErr != nil {
			state.purge = true
		} else {
			state.hops = decoded
			state.stripped = stripped
		}
	} else if !errors.Is(hopsErr, os.ErrNotExist) {
		state.purge = true
	}

	if state.purge || hasBackup {
		return hopsInspection{purge: state.purge}
	}
	state.ok = true
	return state
}

func (m *Manager) removeDiskFile(path string) error {
	if m.testRemoveCacheFile != nil {
		return m.testRemoveCacheFile(path)
	}
	return removeCacheFile(path)
}

// purgeLegacyHopsEntry removes a disk entry whose .hops or .hops.bak sidecar is
// legacy, corrupt, unreadable, oversized, or violates the disk contract. The
// guide file is deleted FIRST; policy sidecars are removed ONLY after guide
// removal succeeds (or the guide is already absent) so a crash or blocked guide
// delete can never expose an unvalidated guide. In-memory invalidation drops
// only stale disk-backed entries while preserving active in-flight loads so an
// ordinary download replacing the legacy entry still publishes cleanly.
//
// The whole mutation is serialized against every other Manager using the same
// directory (and, through the lock file, other processes), so a replacement
// published by another Manager cannot slip between guide removal and sidecar
// removal. Every removal is additionally bound to the file identity observed at
// inspection time: a file that was replaced in the meantime belongs to a newer
// publication and is never deleted.
func (m *Manager) purgeLegacyHopsEntry(key string) {
	if m.cacheDir == "" {
		return
	}
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	unlockDir, err := m.lockCacheDirectory()
	if err != nil {
		return
	}
	defer unlockDir()
	m.purgeLegacyHopsEntryLocked(key)
}

// tryPurgeLegacyHopsEntry is purgeLegacyHopsEntry for foreground probes and
// disk reads that must never wait. When the mutation lock or the directory lock
// is busy — including another reader holding it shared while it parses — the
// purge is deferred and the caller reports a miss immediately. The entry still
// fails closed until a later attempt finds the locks free.
func (m *Manager) tryPurgeLegacyHopsEntry(key string) {
	if m.cacheDir == "" {
		return
	}
	if !m.diskMu.TryLock() {
		return
	}
	defer m.diskMu.Unlock()
	unlockDir, ok := m.tryLockCacheDirectory()
	if !ok {
		return
	}
	defer unlockDir()
	m.purgeLegacyHopsEntryLocked(key)
}

// purgeLegacyHopsEntryLocked performs the purge with diskMu and the
// cross-process directory lock held exclusively by the caller.
func (m *Manager) purgeLegacyHopsEntryLocked(key string) {
	name := filepath.Join(m.cacheDir, key)
	if !inspectHopsSidecars(name).purge {
		return
	}
	captureID := func(path string) (fileIdentity, bool, error) {
		if m.testStatFileID != nil {
			return m.testStatFileID(path)
		}
		return captureFileIdentity(path)
	}
	type observedFile struct {
		present bool
		id      fileIdentity
	}
	// Capture the guide's identity eagerly before any sidecar removal. Any
	// stat/open failure other than os.ErrNotExist means guide absence/removal
	// cannot be verified, so stop immediately and keep policy sidecars intact.
	guideID, guidePresent, err := captureID(name)
	if err != nil {
		return
	}
	observed := make(map[string]observedFile, 4)
	observed[name] = observedFile{present: guidePresent, id: guideID}
	for _, path := range []string{name + hopsSuffix, name + hopsBackupSuffix, name + urlSuffix} {
		if id, present, statErr := captureID(path); statErr == nil {
			observed[path] = observedFile{present: present, id: id}
		}
	}
	removeObserved := func(path string) (bool, error) {
		obs := observed[path]
		if !obs.present {
			return true, nil
		}
		currentID, present, err := captureID(path)
		if err != nil {
			return false, err
		}
		if !present {
			return true, nil
		}
		if currentID != obs.id {
			// A newer publication owns this name now; leave it untouched.
			return false, nil
		}
		if err := m.removeDiskFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		return true, nil
	}
	removed, err := removeObserved(name)
	if err != nil || !removed {
		// A failed guide stat/removal leaves the policy in place so the entry
		// still fails closed; a replaced guide means the sidecars belong to it.
		return
	}
	if m.purgeHook != nil {
		m.purgeHook()
	}
	for _, path := range []string{name + hopsSuffix, name + hopsBackupSuffix, name + urlSuffix} {
		_, _ = removeObserved(path)
	}
	m.mu.Lock()
	if entry := m.entries[key]; entry != nil && (entry.guide == nil || entry.guide.FromCache) {
		delete(m.entries, key)
	}
	m.mu.Unlock()
	m.runMutationHook()
}

// legacyURLSidecar reports whether the .url label at path still carries
// userinfo, query parameters or a fragment that the disk contract now strips.
func legacyURLSidecar(path string) bool {
	data, err := readEPGSidecar(path)
	if err != nil {
		return false
	}
	raw := strings.TrimSpace(string(data))
	return raw != "" && diskURLSidecar(raw) != raw
}

// migrateLegacyURLSidecar rewrites a .url label written before the disk contract
// sanitized labels, so an upgraded cache no longer retains feed credentials
// that older releases persisted verbatim. Detection happens without a lock; the
// sidecar is re-read under diskMu, so a label another writer already sanitized
// (or replaced) is left untouched. Both lock waits honor ctx cancellation so a
// canceled warmup unwinds instead of pinning its shared parse slot. An
// unparseable label is removed, and a rewrite failure leaves the guide itself
// readable.
func (m *Manager) migrateLegacyURLSidecar(ctx context.Context, key string) {
	if m.cacheDir == "" {
		return
	}
	name := filepath.Join(m.cacheDir, key) + urlSuffix
	if !legacyURLSidecar(name) {
		return
	}
	if err := m.lockDiskMuContext(ctx); err != nil {
		return
	}
	defer m.diskMu.Unlock()
	unlockDir, err := m.lockCacheDirectoryContext(ctx)
	if err != nil {
		return
	}
	defer unlockDir()
	data, err := readEPGSidecar(name)
	if err != nil {
		return
	}
	raw := strings.TrimSpace(string(data))
	clean := diskURLSidecar(raw)
	if clean == raw {
		return
	}
	if clean == "" {
		_ = m.removeDiskFile(name)
		return
	}
	staged, err := stageSidecar(m.cacheDir, []byte(clean))
	if err != nil {
		return
	}
	if err := fileops.Replace(staged, name); err != nil {
		_ = removeCacheFile(staged)
	}
}

// publishCacheFilesLocked acquires the cross-process directory lock and commits
// a staged guide and its sidecars into place. If the advisory directory lock
// cannot be acquired, the guide stays memory-only and pending is discarded.
func (m *Manager) publishCacheFilesLocked(key, pending, sourceURL string, hops map[string]string, allowStripped bool) {
	if m.cacheDir == "" || os.MkdirAll(m.cacheDir, 0o700) != nil {
		_ = removeCacheFile(pending)
		return
	}
	// Serialize the whole publication (sidecars, backups and the guide rename)
	// with every other Manager and process mutating this cache directory, so a
	// legacy purge can never remove the policy sidecars of this guide.
	unlockDir, err := m.lockCacheDirectory()
	if err != nil {
		_ = removeCacheFile(pending)
		return
	}
	defer unlockDir()
	m.publishCacheFilesDirLocked(key, pending, sourceURL, hops, allowStripped)
}

// publishCacheFilesDirLocked commits a staged guide and its sidecars into
// place. The caller holds both diskMu and lockCacheDirectory and must have
// already evaluated any ValidateHops callback outside those locks and before
// registering pendingDisk. The sidecar is staged at a unique temp path first so
// a crash cannot leave a half-written file for the next reader. A guide whose
// entry (guide plus sidecars) cannot fit the disk byte budget by itself is kept
// in memory only: its temp file is removed instead of being published, so the
// cache never exceeds its hard disk limit.
func (m *Manager) publishCacheFilesDirLocked(key, pending, sourceURL string, hops map[string]string, allowStripped bool) {
	cleanHops, hopsStripped, hopsSafe := hopsForDisk(hops, allowStripped)
	if !hopsSafe {
		// The route cannot be represented safely under the disk contract.
		// Keeping the guide in memory is preferable to writing a secret or
		// misrepresenting query-dependent proxy rules; any earlier entry under
		// this key stays untouched and keeps its own hop metadata.
		_ = removeCacheFile(pending)
		m.pruneDiskCacheLocked("")
		return
	}
	dst := filepath.Join(m.cacheDir, key)
	hopsPath := dst + hopsSuffix
	urlPath := dst + urlSuffix

	var hopsData []byte
	if len(cleanHops) > 0 {
		data, err := marshalHopsSidecar(cleanHops, hopsStripped)
		if err != nil {
			return
		}
		// The reader bounds every sidecar by maxEPGSidecarBytes before it will
		// decode one. A hop map whose bare JSON fits that cap can still exceed
		// it once wrapped in the versioned envelope, so measure the exact bytes
		// this publication would write. Publishing an oversized sidecar would
		// immediately be purged by the next reader and could replace an
		// otherwise valid entry; keep the guide memory-only instead.
		if len(data) > maxEPGSidecarBytes {
			_ = removeCacheFile(pending)
			return
		}
		hopsData = data
	}
	var urlData []byte
	if label := diskURLSidecar(sourceURL); label != "" {
		urlData = []byte(label)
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
	if m.publishHook != nil {
		m.publishHook()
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
	now := time.Now()
	for _, entry := range entries {
		name := entry.Name()
		if isCacheTempFile(entry) {
			// A hard-killed publish never runs its deferred scratch cleanup.
			// Reclaim stale .epg-* staging files (guide spools and sidecar
			// staging alike) so a crash cannot leave up to maxGuideBytes behind
			// forever; a concurrent publication's scratch file is much younger.
			if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) > staleCacheTempAge {
				_ = removeCacheFile(filepath.Join(m.cacheDir, name))
			}
			continue
		}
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
	// A same-filesystem rename preserves the download's mtime. A slow or queued
	// download can be older than staleCacheTempAge by the time it is staged, and
	// another manager's prune would then reclaim it as an abandoned scratch file
	// before this commit publishes it. Refresh the spool's mtime immediately
	// before the rename so the staged guide always looks freshly staged.
	now := time.Now()
	if os.Chtimes(path, now, now) == nil && os.Rename(path, name) == nil {
		return name
	}
	// A failed refresh is harmless here: the copy path below hands the cache a
	// brand-new file whose mtime is already current.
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
// commit more conservative, never over-budget. A secret-bearing route, or one
// whose validator disagrees with the disk contract, writes no sidecar at all
// and reserves nothing.
func hopsSidecarBytes(spec SourceSpec) int64 {
	if spec.NativeHops == nil {
		return 0
	}
	n, _ := hopsSidecarBytesForSnapshot(spec, spec.NativeHops(), nil)
	return n
}

func hopsSidecarBytesForSnapshot(spec SourceSpec, rawHops map[string]string, liveCheck func() bool) (int64, bool) {
	if len(rawHops) == 0 {
		return 0, true
	}
	hops, stripped, ok := prepareHopsForDiskLive(spec, rawHops, liveCheck)
	if !ok {
		return 0, false
	}
	if len(hops) == 0 {
		return 0, true
	}
	data, err := marshalHopsSidecar(hops, stripped)
	if err != nil || len(data) > maxEPGSidecarBytes {
		// A sidecar the reader refuses as oversized is never published, so it
		// is not persistable on disk and must not trigger deletion of a prior
		// canonical disk entry when the guide itself also exceeds the budget.
		return 0, false
	}
	return int64(len(data)), true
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
	expectedID, present, err := captureFileIdentity(path)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, fmt.Errorf("epg: sidecar %q disappeared while opening", path)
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
	openedID, err := fileIdentityFromFile(file)
	if err != nil {
		return nil, err
	}
	if openedID != expectedID || !opened.Mode().IsRegular() {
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
// ListCacheEntries ignore them; ClearCache reclaims all of them and
// pruneDiskCacheLocked reclaims ones older than staleCacheTempAge.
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
				// A label written by an older release may still carry userinfo,
				// query credentials or a fragment. The displayed contract is
				// scheme+host+path only, exactly like the on-disk contract.
				srcURL = diskURLSidecar(strings.TrimSpace(string(raw)))
			}
			if srcURL == "" {
				if memEntry, ok := memory[name]; ok {
					srcURL = diskURLSidecar(memEntry.SourceURL)
				}
			}
			if srcURL == "" {
				srcURL = name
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
		srcURL := diskURLSidecar(memEntry.SourceURL)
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
	_ = m.invalidateEntryContext(context.Background(), key)
}

func (m *Manager) invalidateEntryContext(ctx context.Context, key string) error {
	if err := m.lockDiskMuContext(ctx); err != nil {
		return err
	}
	defer m.diskMu.Unlock()
	m.mu.Lock()
	m.deleteEntryLocked(key)
	m.mu.Unlock()
	m.runMutationHook()
	if err := m.removeCacheFilesLockedContext(ctx, key); err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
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
	return m.removeCacheFilesLockedContext(context.Background(), key)
}

func (m *Manager) removeCacheFilesLockedContext(ctx context.Context, key string) error {
	if m.cacheDir == "" {
		return nil
	}
	unlockDir, err := m.lockCacheDirectoryContext(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Stat(m.cacheDir); errors.Is(statErr, os.ErrNotExist) {
				return nil
			}
		}
		return err
	}
	defer unlockDir()
	return m.removeCacheFilesDirLocked(key)
}

func (m *Manager) removeCacheFilesDirLocked(key string) error {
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
	clear(m.xtreamZones)
	m.cacheGen++
	m.gen.Add(1)
	m.mu.Unlock()
	if m.cacheDir == "" {
		return nil
	}
	m.runMutationHook()
	// Serialize the removal pass with publications and purges of the same
	// directory on every Manager (and, through the lock file, other processes).
	unlockDir, err := m.lockCacheDirectory()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Stat(m.cacheDir); errors.Is(statErr, os.ErrNotExist) {
				return nil
			}
		}
		return err
	}
	defer unlockDir()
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
