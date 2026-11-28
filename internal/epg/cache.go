package epg

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	defaultCacheTTL = 6 * time.Hour
	cachePrefix     = "epg-"
	cacheSuffix     = ".xmltv"
	hopsSuffix      = ".hops"
	urlSuffix       = ".url"
	cacheTempPrefix = ".epg-"
	maxGuideBytes   = maxXMLTVBytes + (1 << 20)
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
}

type guideFlight struct {
	done         chan struct{}
	cancel       context.CancelFunc
	waiters      int
	nativeHopsFn func() map[string]string
	// Results are published by closing done.
	entry        *guideEntry
	cached       bool
	cacheValid   bool
	observedHops map[string]string
	err          error
}

// NewManager creates an EPG manager. An empty cacheDir uses memory only.
// A nonpositive TTL uses six hours.
func NewManager(cacheDir string, ttl time.Duration) *Manager {
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	return &Manager{
		cacheDir: cacheDir, ttl: ttl,
		entries: make(map[string]*guideEntry), flights: make(map[string]*guideFlight),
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

func (m *Manager) loadGuide(ctx context.Context, client *http.Client, spec SourceSpec) (*guideEntry, bool, error) {
	key := guideCacheKey(spec)
	clearCache := spec.ForceRefresh
	for retried := false; ; {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		m.mu.Lock()
		if clearCache {
			// runLoad skips disk reads even if the old cache file could not be removed.
			_ = m.deleteCacheEntryLocked(key)
			clearCache = false
		}
		entry := m.entries[key]
		if entry != nil && time.Since(entry.guide.LoadedAt) >= m.ttl {
			delete(m.entries, key)
			entry = nil
		}
		if entry != nil {
			if len(entry.nativeHops) == 0 || spec.ValidateHops == nil {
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
				m.mu.Unlock()
				return entry, true, nil
			}
			_ = m.deleteCacheEntryLocked(key)
		}
		flight := m.flights[key]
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
			flight = &guideFlight{done: make(chan struct{}), cancel: cancel, nativeHopsFn: spec.NativeHops}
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
	var guide *Guide
	var hops map[string]string
	if !spec.ForceRefresh {
		guide, hops = m.readDisk(ctx, spec, key)
	}
	var pending string
	if guide == nil {
		guide, pending, flight.err = m.downloadGuide(ctx, client, spec)
	} else {
		flight.cached = true
	}
	if pending != "" {
		defer os.Remove(pending)
	}
	if guide != nil {
		guide.SourceURL = spec.URL
		guide.FromCache = flight.cached
		flight.entry = indexGuide(guide)
	}
	if !flight.cached && flight.nativeHopsFn != nil {
		// Failed requests can also have reached a hop whose proxy has changed.
		hops = maps.Clone(flight.nativeHopsFn())
	}
	flight.observedHops = hops
	flight.cacheValid = flight.entry != nil && (spec.CacheValid == nil || spec.CacheValid())
	if flight.cacheValid {
		flight.entry.nativeHops = hops
	}

	m.mu.Lock()
	defer m.mu.Unlock()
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
			m.entries[key] = flight.entry
			if pending != "" {
				m.commitDiskLocked(key, pending, spec.URL, hops)
			}
		}
	}
	close(flight.done)
}

func guideCacheKey(spec SourceSpec) string {
	hash := sha256.New()
	hashField := func(value string) {
		// Length prefixes make the URL and header boundaries unambiguous.
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		_, _ = hash.Write(length[:])
		_, _ = io.WriteString(hash, value)
	}
	hashField(spec.URL)
	hashField("transport:" + strings.TrimSpace(spec.TransportKey))
	hashField(spec.MergeMemberID)
	if strings.EqualFold(spec.Kind, formatXtream) {
		hashField(formatXtream)
		hashField(spec.Username)
		hashField(spec.Password)
		hashField(spec.StreamID)
	} else {
		hashField("")
	}
	type header struct{ name, value string }
	headers := make([]header, 0, len(spec.Headers))
	for name, value := range spec.Headers {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
			headers = append(headers, header{name, strings.TrimSpace(value)})
		}
	}
	slices.SortFunc(headers, func(a, b header) int {
		if order := strings.Compare(a.name, b.name); order != 0 {
			return order
		}
		return strings.Compare(a.value, b.value)
	})
	for _, h := range headers {
		hashField(h.name)
		hashField(h.value)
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
	// paired hop sidecar so a concurrent commitDiskLocked on this Manager cannot
	// tear (guide, hops), while XMLTV parsing proceeds unlocked.
	m.diskMu.RLock()
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxGuideBytes || time.Since(info.ModTime()) >= ttl {
		m.diskMu.RUnlock()
		return nil, nil
	}
	file, err := os.Open(name)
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

// commitDiskLocked publishes a completed download. The cached guide and its hop
// sidecar stay paired and non-destructive: if publishing the guide fails after
// updating the hop sidecar, the previous hop sidecar is restored so disk state
// never pairs an old guide with new hop metadata.
func (m *Manager) commitDiskLocked(key, pending, sourceURL string, hops map[string]string) {
	dst := filepath.Join(m.cacheDir, key)
	hopsPath := dst + hopsSuffix

	var hopsPending string
	if len(hops) > 0 {
		data, err := json.Marshal(hops)
		if err != nil {
			return
		}
		// Stage the sidecar beside the download before taking diskMu so a crash
		// cannot leave a half-written metadata file for the next reader to reject.
		hopsPending = pending + hopsSuffix
		if err := os.WriteFile(hopsPending, data, 0o600); err != nil {
			_ = os.Remove(hopsPending)
			return
		}
	}

	m.diskMu.Lock()
	defer m.diskMu.Unlock()

	var (
		prevHopsData []byte
		hadPrevHops  bool
	)
	if hopsPending != "" {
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
	}
	// Publish the guide only once its matching hop metadata is in place.
	if err := replaceFile(pending, dst); err != nil {
		if hopsPending != "" {
			rollbackHopsSidecar(hopsPath, pending, prevHopsData, hadPrevHops)
		}
		return
	}
	if hopsPending == "" {
		// The replacement has no hop metadata; drop the previous entry's.
		_ = os.Remove(hopsPath)
	}
	if sourceURL != "" {
		_ = os.WriteFile(dst+urlSuffix, []byte(RedactURL(sourceURL)), 0o600)
	}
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
	file := m.newCacheFile()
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
	return parseXMLTVWithLimit(reader, maxXMLTVBytes-skipped, started)
}

// A cache write failure leaves the response readable by the parser.
type cacheFile struct {
	*os.File
	failed bool
}

func (f *cacheFile) Write(p []byte) (int, error) {
	if !f.failed {
		_, err := f.File.Write(p)
		f.failed = err != nil
	}
	return len(p), nil
}

func (m *Manager) newCacheFile() *cacheFile {
	if m.cacheDir == "" || os.MkdirAll(m.cacheDir, 0o700) != nil {
		return nil
	}
	file, err := os.CreateTemp(m.cacheDir, cacheTempPrefix+"*")
	if err != nil {
		return nil
	}
	return &cacheFile{File: file}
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
func (m *Manager) ListCacheEntries() []CacheEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := make(map[string]CacheEntry)
	if m.cacheDir != "" {
		entries, _ := os.ReadDir(m.cacheDir)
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
			if raw, rErr := os.ReadFile(filepath.Join(m.cacheDir, name+urlSuffix)); rErr == nil {
				srcURL = strings.TrimSpace(string(raw))
			}
			if srcURL == "" {
				if mem := m.entries[name]; mem != nil && mem.guide != nil {
					srcURL = mem.guide.SourceURL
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
	}
	for k, mem := range m.entries {
		if _, ok := seen[k]; ok || mem == nil || mem.guide == nil {
			continue
		}
		srcURL := RedactURL(mem.guide.SourceURL)
		if srcURL == "" {
			srcURL = k
		}
		seen[k] = CacheEntry{
			Key:       k,
			SourceURL: srcURL,
			UpdatedAt: mem.guide.LoadedAt,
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
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deleteCacheEntryLocked(key)
}

func (m *Manager) deleteCacheEntryLocked(key string) error {
	delete(m.entries, key)
	// Dropping the flight keeps its result out of the cache while its waiters
	// still finish, instead of failing them with context.Canceled.
	delete(m.flights, key)
	if m.cacheDir == "" {
		return nil
	}
	dst := filepath.Join(m.cacheDir, key)
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = os.Remove(dst + urlSuffix)
	_ = os.Remove(dst + hopsSuffix)
	return nil
}

// CacheStats reports the number and size of committed disk cache files.
func (m *Manager) CacheStats() (files int, bytes int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cacheDir == "" {
		return 0, 0
	}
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
func (m *Manager) ClearCache() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.entries)
	clear(m.flights)
	if m.cacheDir == "" {
		return nil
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
		ext := filepath.Ext(name)
		base := strings.TrimSuffix(name, ext)
		if (ext == urlSuffix || ext == hopsSuffix) && isValidGuideCacheName(base) {
			if _, err := os.Lstat(filepath.Join(m.cacheDir, base)); errors.Is(err, os.ErrNotExist) {
				_ = os.Remove(filepath.Join(m.cacheDir, name))
			}
		}
	}
	return errors.Join(failures...)
}
