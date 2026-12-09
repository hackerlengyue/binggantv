//go:build darwin && !ios && (amd64 || arm64)

package source

import (
	"context"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

const (
	darwinPACTimeout       = 5 * time.Second
	darwinPACMaxBytes      = 1 << 20
	darwinProxyCacheTTL    = 10 * time.Second
	darwinSettingsCacheTTL = 2 * time.Second
	darwinProxyCacheMax    = 1024
	darwinPACScriptMax     = 16
	cfStringEncodingUTF8   = 0x08000100
	cfNumberSInt64Type     = 4
	cfRunLoopRunFinished   = 1
	darwinPACHTTPSSuffix   = ".pac-https.invalid"
)

var darwinPACTimeoutOverrideNs atomic.Int64

func effectiveDarwinPACTimeout() time.Duration {
	if ns := darwinPACTimeoutOverrideNs.Load(); ns > 0 {
		return time.Duration(ns)
	}
	return darwinPACTimeout
}

// darwinStreamClientContext matches CFStreamClientContext on 64-bit Darwin.
type darwinStreamClientContext struct {
	version                          int
	info                             uintptr
	retain, release, copyDescription uintptr
}

type darwinCFAPI struct {
	retain         func(cf uintptr) uintptr
	release        func(cf uintptr)
	typeID         func(cf uintptr) uint
	equal          func(a, b uintptr) bool
	stringTypeID   func() uint
	numberTypeID   func() uint
	boolTypeID     func() uint
	boolGetValue   func(b uintptr) bool
	dictTypeID     func() uint
	urlTypeID      func() uint
	stringCreate   func(alloc uintptr, s string, encoding uint32) uintptr
	stringLength   func(s uintptr) int
	stringMaxSize  func(length int, encoding uint32) int
	stringGet      func(s uintptr, buf *byte, size int, encoding uint32) bool
	dataLength     func(d uintptr) int
	dataBytePtr    func(d uintptr) *byte
	numberGet      func(n uintptr, typ int, value *int64) bool
	urlCreate      func(alloc, s, base uintptr) uintptr
	urlGetString   func(u uintptr) uintptr
	arrayCount     func(a uintptr) int
	arrayAt        func(a uintptr, i int) uintptr
	dictGet        func(d, key uintptr) uintptr
	dictCount      func(d uintptr) int
	dictKeysValues func(d uintptr, keys, values *uintptr)
	runLoopCurrent func() uintptr
	addSource      func(rl, source, mode uintptr)
	removeSource   func(rl, source, mode uintptr)
	invalidate     func(source uintptr)
	runInMode      func(mode uintptr, seconds float64, returnAfterSourceHandled bool) int32
	stop           func(rl uintptr)

	copySettings func() uintptr
	copyProxies  func(url, settings uintptr) uintptr
	runPACURL    func(script, url, callback uintptr, ctx *darwinStreamClientContext) uintptr
	runPACScript func(script, url, callback uintptr, ctx *darwinStreamClientContext) uintptr

	poolPush, poolPop uintptr

	keyType, keyHost, keyPort, keyPACURL, keyPACScript                  uintptr
	typeNone, typeHTTP, typeHTTPS, typeSOCKS, typePACURL, typePACScript uintptr

	keyPACEnable, keyPACURLString, keyPACJS, keyAutoDiscoveryEnable, keyScoped uintptr

	mode, callback uintptr
}

var (
	darwinCFOnce sync.Once
	darwinCFInst *darwinCFAPI
)

func darwinCF() *darwinCFAPI {
	darwinCFOnce.Do(func() {
		darwinCFInst = loadDarwinCF()
	})
	return darwinCFInst
}

func loadDarwinCF() *darwinCFAPI {
	open := func(path string) uintptr {
		h, _ := purego.Dlopen(path, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		return h
	}
	core := open("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation")
	network := open("/System/Library/Frameworks/CFNetwork.framework/CFNetwork")
	_ = open("/System/Library/Frameworks/Foundation.framework/Foundation")
	objcLib := open("/usr/lib/libobjc.A.dylib")
	if core == 0 || network == 0 || objcLib == 0 {
		return nil
	}
	a := &darwinCFAPI{}
	for _, f := range []struct {
		lib  uintptr
		fn   any
		name string
	}{
		{core, &a.retain, "CFRetain"},
		{core, &a.release, "CFRelease"},
		{core, &a.typeID, "CFGetTypeID"},
		{core, &a.equal, "CFEqual"},
		{core, &a.stringTypeID, "CFStringGetTypeID"},
		{core, &a.numberTypeID, "CFNumberGetTypeID"},
		{core, &a.boolTypeID, "CFBooleanGetTypeID"},
		{core, &a.boolGetValue, "CFBooleanGetValue"},
		{core, &a.dictTypeID, "CFDictionaryGetTypeID"},
		{core, &a.urlTypeID, "CFURLGetTypeID"},
		{core, &a.stringCreate, "CFStringCreateWithCString"},
		{core, &a.stringLength, "CFStringGetLength"},
		{core, &a.stringMaxSize, "CFStringGetMaximumSizeForEncoding"},
		{core, &a.stringGet, "CFStringGetCString"},
		{core, &a.dataLength, "CFDataGetLength"},
		{core, &a.dataBytePtr, "CFDataGetBytePtr"},
		{core, &a.numberGet, "CFNumberGetValue"},
		{core, &a.urlCreate, "CFURLCreateWithString"},
		{core, &a.urlGetString, "CFURLGetString"},
		{core, &a.arrayCount, "CFArrayGetCount"},
		{core, &a.arrayAt, "CFArrayGetValueAtIndex"},
		{core, &a.dictGet, "CFDictionaryGetValue"},
		{core, &a.dictCount, "CFDictionaryGetCount"},
		{core, &a.dictKeysValues, "CFDictionaryGetKeysAndValues"},
		{core, &a.runLoopCurrent, "CFRunLoopGetCurrent"},
		{core, &a.addSource, "CFRunLoopAddSource"},
		{core, &a.removeSource, "CFRunLoopRemoveSource"},
		{core, &a.invalidate, "CFRunLoopSourceInvalidate"},
		{core, &a.runInMode, "CFRunLoopRunInMode"},
		{core, &a.stop, "CFRunLoopStop"},
		{network, &a.copySettings, "CFNetworkCopySystemProxySettings"},
		{network, &a.copyProxies, "CFNetworkCopyProxiesForURL"},
		{network, &a.runPACURL, "CFNetworkExecuteProxyAutoConfigurationURL"},
		{network, &a.runPACScript, "CFNetworkExecuteProxyAutoConfigurationScript"},
	} {
		p, err := purego.Dlsym(f.lib, f.name)
		if err != nil || p == 0 {
			return nil
		}
		purego.RegisterFunc(f.fn, p)
	}
	var err error
	if a.poolPush, err = purego.Dlsym(objcLib, "objc_autoreleasePoolPush"); err != nil || a.poolPush == 0 {
		return nil
	}
	if a.poolPop, err = purego.Dlsym(objcLib, "objc_autoreleasePoolPop"); err != nil || a.poolPop == 0 {
		return nil
	}
	for _, c := range []struct {
		v    *uintptr
		name string
	}{
		{&a.keyType, "kCFProxyTypeKey"},
		{&a.keyHost, "kCFProxyHostNameKey"},
		{&a.keyPort, "kCFProxyPortNumberKey"},
		{&a.keyPACURL, "kCFProxyAutoConfigurationURLKey"},
		{&a.keyPACScript, "kCFProxyAutoConfigurationJavaScriptKey"},
		{&a.typeNone, "kCFProxyTypeNone"},
		{&a.typeHTTP, "kCFProxyTypeHTTP"},
		{&a.typeHTTPS, "kCFProxyTypeHTTPS"},
		{&a.typeSOCKS, "kCFProxyTypeSOCKS"},
		{&a.typePACURL, "kCFProxyTypeAutoConfigurationURL"},
		{&a.typePACScript, "kCFProxyTypeAutoConfigurationJavaScript"},
	} {
		p, err := purego.Dlsym(network, c.name)
		if err != nil || p == 0 {
			return nil
		}
		*c.v = **(**uintptr)(unsafe.Pointer(&p))
	}
	for _, sk := range []struct {
		v    *uintptr
		name string
	}{
		{&a.keyPACEnable, "ProxyAutoConfigEnable"},
		{&a.keyPACURLString, "ProxyAutoConfigURLString"},
		{&a.keyPACJS, "ProxyAutoConfigJavaScript"},
		{&a.keyAutoDiscoveryEnable, "ProxyAutoDiscoveryEnable"},
		{&a.keyScoped, "__SCOPED__"},
	} {
		if *sk.v = a.stringCreate(0, sk.name, cfStringEncodingUTF8); *sk.v == 0 {
			return nil
		}
	}
	if a.mode = a.stringCreate(0, "binggantv/internal/source.pac", cfStringEncodingUTF8); a.mode == 0 {
		return nil
	}
	a.callback = purego.NewCallback(darwinPACDone)
	return a
}

type darwinProxyCacheEntry struct {
	key         string
	proxy       *url.URL
	resolvedAt  time.Time
	seq         uint64
	settingsGen uint64
	until       time.Time
	prev, next  *darwinProxyCacheEntry
}

type darwinProxyCache struct {
	mu       sync.Mutex
	entries  map[string]*darwinProxyCacheEntry
	head     *darwinProxyCacheEntry // most recently used
	tail     *darwinProxyCacheEntry // least recently used
	gen      uint64
	seq      uint64
	ttl      time.Duration
	maxItems int
	now      func() time.Time
	resolve  func(string) *url.URL
}

func cloneProxyURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	cp := *u
	return &cp
}

func newDarwinProxyCache(ttl time.Duration, maxItems int, nowFn func() time.Time, resolveFn func(string) *url.URL) *darwinProxyCache {
	if ttl <= 0 {
		ttl = darwinProxyCacheTTL
	}
	if maxItems <= 0 {
		maxItems = darwinProxyCacheMax
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &darwinProxyCache{
		ttl:      ttl,
		maxItems: maxItems,
		now:      nowFn,
		resolve:  resolveFn,
	}
}

func (c *darwinProxyCache) invalidate() {
	c.mu.Lock()
	c.gen++
	c.entries = nil
	c.head = nil
	c.tail = nil
	c.mu.Unlock()
}

func (c *darwinProxyCache) pushFrontLocked(e *darwinProxyCacheEntry) {
	e.prev = nil
	e.next = c.head
	if c.head != nil {
		c.head.prev = e
	} else {
		c.tail = e
	}
	c.head = e
}

func (c *darwinProxyCache) unlinkLocked(e *darwinProxyCacheEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		c.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		c.tail = e.prev
	}
	e.prev = nil
	e.next = nil
}

func (c *darwinProxyCache) moveToFrontLocked(e *darwinProxyCacheEntry) {
	if c.head == e {
		return
	}
	c.unlinkLocked(e)
	c.pushFrontLocked(e)
}

func (c *darwinProxyCache) removeEntryLocked(e *darwinProxyCacheEntry) {
	c.unlinkLocked(e)
	delete(c.entries, e.key)
}

// beginLookup checks the cache under lock. On hit, returns (proxy, true, 0, time.Time{}, 0).
// On miss or expiry, returns (nil, false, startGen, startTime, startSeq) captured atomically
// before unlocking so store() can reject stale ABA overwrites across invalidations or newer writes.
func (c *darwinProxyCache) beginLookup(cacheKey string) (proxy *url.URL, hit bool, startGen uint64, startTime time.Time, startSeq uint64) {
	return c.beginLookupForSettings(cacheKey, 0)
}

func (c *darwinProxyCache) beginLookupForSettings(cacheKey string, settingsGen uint64) (proxy *url.URL, hit bool, startGen uint64, startTime time.Time, startSeq uint64) {
	c.mu.Lock()
	startTime = c.now()
	if e, ok := c.entries[cacheKey]; ok && startTime.Before(e.until) && e.settingsGen == settingsGen {
		c.moveToFrontLocked(e)
		proxy = cloneProxyURL(e.proxy)
		c.mu.Unlock()
		return proxy, true, 0, time.Time{}, 0
	}
	startGen = c.gen
	c.seq++
	startSeq = c.seq
	c.mu.Unlock()
	return nil, false, startGen, startTime, startSeq
}

// lookupHitOnlyBytes checks for a fresh cached entry using a byte slice key
// without heap-allocating a string (Go elides string(b) in map index expressions).
func (c *darwinProxyCache) lookupHitOnlyBytes(cacheKey []byte, settingsGen uint64) (*url.URL, bool) {
	c.mu.Lock()
	now := c.now()
	if e, ok := c.entries[string(cacheKey)]; ok && now.Before(e.until) && e.settingsGen == settingsGen {
		c.moveToFrontLocked(e)
		proxy := cloneProxyURL(e.proxy)
		c.mu.Unlock()
		return proxy, true
	}
	c.mu.Unlock()
	return nil, false
}

// store records a resolved proxy iff the cache generation has not changed since
// beginLookup, the entry has not already expired, and no newer resolution has
// already populated cacheKey. Returns true if stored.
func (c *darwinProxyCache) store(cacheKey string, stored *url.URL, startGen uint64, startTime time.Time, startSeq uint64) bool {
	return c.storeForSettings(cacheKey, stored, startGen, startTime, startSeq, 0, nil, nil)
}

func (c *darwinProxyCache) storeForSettings(cacheKey string, stored *url.URL, startGen uint64, startTime time.Time, startSeq uint64, settingsGen uint64, settingsMu *sync.Mutex, currentSettingsGen func() uint64) bool {
	if settingsMu != nil {
		settingsMu.Lock()
		defer settingsMu.Unlock()
	}
	if currentSettingsGen != nil && currentSettingsGen() != settingsGen {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != startGen {
		return false
	}
	storeNow := c.now()
	until := startTime.Add(c.ttl)
	if !storeNow.Before(until) {
		return false
	}
	if cur, exists := c.entries[cacheKey]; exists {
		if cur.resolvedAt.After(startTime) || (cur.resolvedAt.Equal(startTime) && cur.seq > startSeq) {
			return false
		}
		cur.proxy = stored
		cur.resolvedAt = startTime
		cur.seq = startSeq
		cur.settingsGen = settingsGen
		cur.until = until
		c.moveToFrontLocked(cur)
		return true
	}
	if c.entries == nil {
		c.entries = make(map[string]*darwinProxyCacheEntry, min(c.maxItems, 64))
	}
	for len(c.entries) >= c.maxItems && c.tail != nil {
		c.removeEntryLocked(c.tail)
	}
	e := &darwinProxyCacheEntry{
		key:         cacheKey,
		proxy:       stored,
		resolvedAt:  startTime,
		seq:         startSeq,
		settingsGen: settingsGen,
		until:       until,
	}
	c.entries[cacheKey] = e
	c.pushFrontLocked(e)
	return true
}

func (c *darwinProxyCache) lookup(targetURL string) *url.URL {
	if proxy, hit, startGen, startTime, startSeq := c.beginLookup(targetURL); hit {
		return proxy
	} else {
		stored := cloneProxyURL(c.resolve(targetURL))
		c.store(targetURL, stored, startGen, startTime, startSeq)
		return cloneProxyURL(stored)
	}
}

var darwinSystemProxyCache = newDarwinProxyCache(
	darwinProxyCacheTTL,
	darwinProxyCacheMax,
	time.Now,
	nil,
)

func init() {
	darwinSystemProxyCache.resolve = darwinResolveSystemProxyForTarget
}

var darwinSystemSettingsCache = struct {
	mu     sync.Mutex
	dict   uintptr
	hasPAC bool
	until  time.Time
	gen    uint64
}{
	gen: 1,
}

var darwinSystemSettingsGen atomic.Uint64

func init() {
	darwinSystemSettingsGen.Store(1)
}

func currentDarwinSettingsGen() uint64 {
	return darwinSystemSettingsGen.Load()
}

// InvalidateSystemProxyCaches clears macOS system proxy settings, resolved target
// proxy decisions, and cached PAC scripts, incrementing monotonic invalidation
// generations so any in-flight resolution cannot repopulate stale entries.
func InvalidateSystemProxyCaches() {
	var oldDict uintptr
	darwinSystemSettingsCache.mu.Lock()
	darwinSystemSettingsCache.gen++
	darwinSystemSettingsGen.Store(darwinSystemSettingsCache.gen)
	oldDict = darwinSystemSettingsCache.dict
	darwinSystemSettingsCache.dict = 0
	darwinSystemSettingsCache.hasPAC = false
	darwinSystemSettingsCache.until = time.Time{}
	darwinSystemProxyCache.invalidate()
	darwinSystemSettingsCache.mu.Unlock()
	if oldDict != 0 {
		if a := darwinCF(); a != nil {
			a.release(oldDict)
		}
	}

	darwinPACScriptStore.mu.Lock()
	darwinPACScriptStore.gen++
	darwinPACScriptStore.entries = nil
	darwinPACScriptStore.mu.Unlock()
}

func (a *darwinCFAPI) cfTruthy(v uintptr) bool {
	if v == 0 {
		return false
	}
	tid := a.typeID(v)
	if tid == a.numberTypeID() {
		var n int64
		if a.numberGet(v, cfNumberSInt64Type, &n) {
			return n != 0
		}
		return true
	}
	if tid == a.boolTypeID() {
		return a.boolGetValue(v)
	}
	return true
}

func (a *darwinCFAPI) darwinSettingsHasPAC(dict uintptr, depth int) bool {
	if dict == 0 || depth > 2 || a.typeID(dict) != a.dictTypeID() {
		return false
	}
	if pacEnable := a.dictGet(dict, a.keyPACEnable); pacEnable != 0 {
		if a.cfTruthy(pacEnable) {
			return true
		}
	} else if pacURL := a.dictGet(dict, a.keyPACURLString); pacURL != 0 && a.urlString(pacURL) != "" {
		return true
	}
	if a.cfTruthy(a.dictGet(dict, a.keyAutoDiscoveryEnable)) {
		return true
	}
	if pacJS := a.dictGet(dict, a.keyPACJS); pacJS != 0 && a.goString(pacJS) != "" {
		return true
	}
	if scoped := a.dictGet(dict, a.keyScoped); scoped != 0 && a.typeID(scoped) == a.dictTypeID() {
		n := a.dictCount(scoped)
		if n > 0 && n <= 256 {
			vals := make([]uintptr, n)
			a.dictKeysValues(scoped, nil, &vals[0])
			for _, v := range vals {
				if v != 0 && a.typeID(v) == a.dictTypeID() && a.darwinSettingsHasPAC(v, depth+1) {
					return true
				}
			}
		} else if n > 256 {
			return true
		}
	}
	return false
}

func cachedDarwinSettingsHasPAC() (hasPAC bool, ready bool, settingsGen uint64) {
	now := time.Now()
	darwinSystemSettingsCache.mu.Lock()
	if darwinSystemSettingsCache.dict != 0 && now.Before(darwinSystemSettingsCache.until) {
		hasPAC = darwinSystemSettingsCache.hasPAC
		settingsGen = darwinSystemSettingsCache.gen
		ready = true
	}
	darwinSystemSettingsCache.mu.Unlock()
	return hasPAC, ready, settingsGen
}

func (a *darwinCFAPI) getCachedSettings() (dict uintptr, hasPAC bool, settingsGen uint64, cacheable bool) {
	now := time.Now()
	darwinSystemSettingsCache.mu.Lock()
	if darwinSystemSettingsCache.dict != 0 && now.Before(darwinSystemSettingsCache.until) {
		dict = darwinSystemSettingsCache.dict
		hasPAC = darwinSystemSettingsCache.hasPAC
		settingsGen = darwinSystemSettingsCache.gen
		a.retain(dict)
		darwinSystemSettingsCache.mu.Unlock()
		return dict, hasPAC, settingsGen, true
	}
	startGen := darwinSystemSettingsCache.gen
	darwinSystemSettingsCache.mu.Unlock()

	fresh := a.copySettings()
	if fresh == 0 {
		return 0, false, 0, false
	}
	freshPAC := a.darwinSettingsHasPAC(fresh, 0)

	darwinSystemSettingsCache.mu.Lock()
	if darwinSystemSettingsCache.gen != startGen {
		darwinSystemSettingsCache.mu.Unlock()
		return fresh, freshPAC, 0, false
	}
	old := darwinSystemSettingsCache.dict
	changed := old != 0 && !a.equal(old, fresh)
	if changed {
		darwinSystemSettingsCache.gen++
		darwinSystemSettingsGen.Store(darwinSystemSettingsCache.gen)
		darwinSystemProxyCache.invalidate()
	}
	settingsGen = darwinSystemSettingsCache.gen
	darwinSystemSettingsCache.dict = fresh
	darwinSystemSettingsCache.hasPAC = freshPAC
	darwinSystemSettingsCache.until = time.Now().Add(darwinSettingsCacheTTL)
	a.retain(fresh)
	darwinSystemSettingsCache.mu.Unlock()

	if old != 0 {
		a.release(old)
	}
	return fresh, freshPAC, settingsGen, true
}

func darwinSettingsGenMatches(settingsGen uint64) bool {
	darwinSystemSettingsCache.mu.Lock()
	ok := darwinSystemSettingsCache.gen == settingsGen
	darwinSystemSettingsCache.mu.Unlock()
	return ok
}

func markDarwinSettingsHasPAC() {
	darwinSystemSettingsCache.mu.Lock()
	if darwinSystemSettingsCache.dict != 0 {
		darwinSystemSettingsCache.hasPAC = true
		darwinSystemSettingsCache.gen++
		darwinSystemSettingsGen.Store(darwinSystemSettingsCache.gen)
	}
	darwinSystemProxyCache.invalidate()
	darwinSystemSettingsCache.mu.Unlock()
}

// defaultNativeSystemProxy resolves macOS system proxy settings (including PAC scripts).
// When no PAC / AutoProxy URL or script is enabled, lookups key by canonical (scheme, host, port)
// origin so repeated HLS segment and logo fetches on the same origin stay on a fast Go cache path.
// Whenever PAC / AutoProxy is enabled, lookups ALWAYS key by the exact sanitized full URL
// (including path, query, explicit port, and RFC 6874 IPv6 zone).
func defaultNativeSystemProxy(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	if isLoopbackHost(req.URL.Hostname()) {
		return nil, nil
	}
	if noProxy, found := systemNoProxyEnvGetenv(os.Getenv); found || hasStandardProxyEnv() {
		return proxyFromEnvironmentWithFallback(req, os.Getenv, noProxy, "")
	}
	// Pure-Go fast hit path when system settings are already cached and PAC is disabled.
	if hasPAC, ready, settingsGen := cachedDarwinSettingsHasPAC(); ready && !hasPAC {
		var originBuf [128]byte
		if originBytes, ok := appendCanonicalDarwinProxyOrigin(originBuf[:0], req.URL); ok {
			if proxy, hit := darwinSystemProxyCache.lookupHitOnlyBytes(originBytes, settingsGen); hit {
				return proxy, nil
			}
		}
	}
	a := darwinCF()
	if a == nil {
		return nil, nil
	}
	settings, hasPAC, settingsGen, cacheable := a.getCachedSettings()
	if settings == 0 {
		return nil, nil
	}
	defer a.release(settings)

	if !hasPAC {
		var originBuf [128]byte
		originBytes, ok := appendCanonicalDarwinProxyOrigin(originBuf[:0], req.URL)
		if !ok {
			return nil, nil
		}
		originKey := string(originBytes)
		var (
			startGen  uint64
			startTime time.Time
			startSeq  uint64
		)
		if cacheable {
			proxy, hit, gen, ts, seq := darwinSystemProxyCache.beginLookupForSettings(originKey, settingsGen)
			if hit {
				return proxy, nil
			}
			startGen, startTime, startSeq = gen, ts, seq
		}
		targetURL, tok := sanitizeDarwinProxyTargetURL(req.URL)
		if !tok {
			return nil, nil
		}
		resolved, sawPAC := a.resolveWithSettings(targetURL, settings)
		stored := cloneProxyURL(resolved)
		if cacheable {
			if sawPAC {
				// Defensive PAC safety invariant: never cache a PAC decision under an origin key.
				if darwinSettingsGenMatches(settingsGen) {
					markDarwinSettingsHasPAC()
				}
			} else {
				darwinSystemProxyCache.storeForSettings(originKey, stored, startGen, startTime, startSeq, settingsGen, &darwinSystemSettingsCache.mu, currentDarwinSettingsGen)
			}
		}
		return cloneProxyURL(stored), nil
	}

	targetURL, ok := sanitizeDarwinProxyTargetURL(req.URL)
	if !ok {
		return nil, nil
	}
	var (
		startGen  uint64
		startTime time.Time
		startSeq  uint64
	)
	if cacheable {
		proxy, hit, gen, ts, seq := darwinSystemProxyCache.beginLookupForSettings(targetURL, settingsGen)
		if hit {
			return proxy, nil
		}
		startGen, startTime, startSeq = gen, ts, seq
	}
	resolved, _ := a.resolveWithSettings(targetURL, settings)
	stored := cloneProxyURL(resolved)
	if cacheable {
		darwinSystemProxyCache.storeForSettings(targetURL, stored, startGen, startTime, startSeq, settingsGen, &darwinSystemSettingsCache.mu, currentDarwinSettingsGen)
	}
	return cloneProxyURL(stored), nil
}

// appendCanonicalDarwinProxyOrigin writes canonical "scheme://host[:port]" into dst
// without heap allocation for common ASCII URLs.
func appendCanonicalDarwinProxyOrigin(dst []byte, u *url.URL) ([]byte, bool) {
	if u == nil || u.Host == "" {
		return nil, false
	}
	scheme := strings.TrimSpace(u.Scheme)
	if scheme == "" {
		return nil, false
	}
	for i := 0; i < len(scheme); i++ {
		c := scheme[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
			return nil, false
		}
		dst = append(dst, c)
	}
	dst = append(dst, ':', '/', '/')
	rawHost := strings.TrimSpace(u.Host)
	if rawHost == "" {
		return nil, false
	}
	// Fast path for plain ASCII host[:port] without IPv6 brackets, percent, or non-ASCII.
	if rawHost[0] != '[' {
		colon := -1
		fastOK := true
		for i := 0; i < len(rawHost); i++ {
			c := rawHost[i]
			if c <= 0x20 || c >= 0x7f || c == '%' || c == '[' || c == ']' || c == '/' || c == '\\' || c == '@' || c == '?' || c == '#' {
				fastOK = false
				break
			}
			if c == ':' {
				if colon >= 0 {
					return nil, false
				}
				colon = i
			}
		}
		if fastOK {
			hostPart := rawHost
			var portPart string
			if colon >= 0 {
				hostPart = rawHost[:colon]
				portPart = rawHost[colon+1:]
			}
			if hostPart == "" {
				return nil, false
			}
			if portPart != "" {
				n, ok := parseDarwinPort(portPart)
				if !ok {
					return nil, false
				}
				for i := 0; i < len(hostPart); i++ {
					c := hostPart[i]
					if c >= 'A' && c <= 'Z' {
						c += 'a' - 'A'
					}
					dst = append(dst, c)
				}
				dst = append(dst, ':')
				dst = strconv.AppendInt(dst, int64(n), 10)
				return dst, true
			}
			for i := 0; i < len(hostPart); i++ {
				c := hostPart[i]
				if c >= 'A' && c <= 'Z' {
					c += 'a' - 'A'
				}
				dst = append(dst, c)
			}
			return dst, true
		}
	}
	host := canonicalDarwinProxyHost(rawHost)
	if host == "" {
		return nil, false
	}
	dst = append(dst, host...)
	return dst, true
}

func parseDarwinPort(portStr string) (int, bool) {
	if portStr == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(portStr); i++ {
		c := portStr[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
		if n > 65535 {
			return 0, false
		}
	}
	if n < 1 {
		return 0, false
	}
	return n, true
}

// sanitizeDarwinProxyTargetURL strips userinfo and fragment while preserving scheme,
// canonical lowercased host, explicit port (stripping bare trailing colon), EscapedPath()
// verbatim (never coercing "" to "/"), ForceQuery, and RawQuery.
func sanitizeDarwinProxyTargetURL(u *url.URL) (string, bool) {
	if u == nil {
		return "", false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme == "" || u.Host == "" || u.Hostname() == "" {
		return "", false
	}
	if strings.IndexFunc(scheme, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '+' || r == '-' || r == '.')
	}) >= 0 {
		return "", false
	}
	host := canonicalDarwinProxyHost(u.Host)
	if host == "" {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(scheme) + 3 + len(host) + len(u.Path) + len(u.RawQuery) + 2)
	b.WriteString(scheme)
	b.WriteString("://")
	b.WriteString(host)
	escapedPath := u.EscapedPath()
	if escapedPath != "" && escapedPath[0] != '/' {
		b.WriteByte('/')
	}
	b.WriteString(escapedPath)
	if u.ForceQuery || u.RawQuery != "" {
		b.WriteByte('?')
		b.WriteString(u.RawQuery)
	}
	return b.String(), true
}

func canonicalDarwinProxyHost(rawHost string) string {
	rawHost = strings.TrimSpace(rawHost)
	if rawHost == "" {
		return ""
	}
	for i := 0; i < len(rawHost); i++ {
		c := rawHost[i]
		if c <= 0x20 || c == 0x7f || c == '/' || c == '\\' || c == '@' || c == '?' || c == '#' {
			return ""
		}
	}
	if strings.HasPrefix(rawHost, "[") {
		end := strings.LastIndexByte(rawHost, ']')
		if end <= 1 {
			return ""
		}
		inside := rawHost[1:end]
		rest := rawHost[end+1:]
		portSuffix := ""
		if rest != "" {
			if rest[0] != ':' {
				return ""
			}
			portPart := rest[1:]
			if portPart != "" {
				n, ok := parseDarwinPort(portPart)
				if !ok {
					return ""
				}
				portSuffix = ":" + strconv.Itoa(n)
			}
		}
		if zoneIdx := strings.IndexByte(inside, '%'); zoneIdx >= 0 {
			addrPart := strings.ToLower(inside[:zoneIdx])
			if addrPart == "" {
				return ""
			}
			// rawHost comes from url.URL.Host where net/url has already unescaped
			// the RFC 6874 "%25" zone separator to "%" (e.g. "[fe80::1%2525en0]" ->
			// "[fe80::1%25en0]" for zone "25en0") and decoded any percent-encoded
			// zone bytes such as "%5D" -> "]". Re-encode strictly per RFC 6874.
			return "[" + addrPart + "%25" + encodeDarwinRFC6874Zone(inside[zoneIdx+1:]) + "]" + portSuffix
		}
		return "[" + strings.ToLower(inside) + "]" + portSuffix
	}
	if strings.ContainsAny(rawHost, "[]") {
		return ""
	}
	hostPart := rawHost
	portSuffix := ""
	if colon := strings.IndexByte(rawHost, ':'); colon >= 0 {
		if strings.IndexByte(rawHost[colon+1:], ':') >= 0 {
			return ""
		}
		hostPart = rawHost[:colon]
		portPart := rawHost[colon+1:]
		if hostPart == "" {
			return ""
		}
		if portPart != "" {
			n, ok := parseDarwinPort(portPart)
			if !ok {
				return ""
			}
			portSuffix = ":" + strconv.Itoa(n)
		}
	}
	lower := strings.ToLower(hostPart)
	for i := 0; i < len(lower); i++ {
		if lower[i] >= 0x80 || lower[i] == '%' {
			return strings.TrimPrefix((&url.URL{Host: lower}).String(), "//") + portSuffix
		}
	}
	return lower + portSuffix
}

func encodeDarwinRFC6874Zone(zone string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(zone))
	for i := 0; i < len(zone); i++ {
		c := zone[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0F])
		}
	}
	return b.String()
}

// wrapDarwinPACScriptForTarget preserves full-URL PAC evaluation on modern macOS.
// Modern CFNetwork strips path and query from target CFURLRef internally (reducing
// even http://host/path?query and empty-path http://host to http://host/) before
// calling FindProxyForURL(url, host). Evaluating the original script inside an inner
// IIFE safely supports function, var, let, const, and global-this declarations of
// FindProxyForURL/FindProxyForURLEx without throwing TypeError on readonly ES6 const
// bindings, while keeping CFNetwork's native host extraction and PAC helpers.
// It also encodes PAC `HTTPS host[:port]` directives into RFC 1035-safe (<=63 byte
// label, <=253 byte total) single- or multi-chunk `.pac-https.invalid` PROXY tokens
// so CFNetwork preserves their position in the returned proxy list for any valid
// hostname length, and drops directives with out-of-range ports.
func wrapDarwinPACScriptForTarget(pacScript, targetURL string) string {
	pacScript = strings.TrimPrefix(pacScript, "\xef\xbb\xbf")
	if targetURL == "" {
		return pacScript
	}
	quotedURL, err := stdjson.Marshal(targetURL)
	if err != nil {
		return pacScript
	}
	return "(function(__kankan_url,__kankan_global){\n" +
		"function __kankan_hexLabels(x){var o=[],i;for(i=0;i<x.length;i+=62){o.push(x.slice(i,i+62));}return o;}\n" +
		"function __kankan_validPort(p){if(!/^\\d+$/.test(p))return 0;var n=Number(p);return(n>=1&&n<=65535)?n:0;}\n" +
		"function __kankan_splitHP(a){a=a.replace(/^\\s+|\\s+$/g,\"\");if(!a)return null;var h=\"\",p=\"\",r=\"\",i;if(a.charAt(0)===\"[\"){i=a.indexOf(\"]\");if(i<=1)return null;h=a.slice(1,i);r=a.slice(i+1);if(r!==\"\"){if(r.charAt(0)!==\":\")return null;p=r.slice(1);if(p===\"\")return null;}}else{i=a.indexOf(\":\");if(i!==-1){if(a.indexOf(\":\",i+1)!==-1)return null;h=a.slice(0,i);p=a.slice(i+1);if(p===\"\")return null;}else{h=a;}}if(!h||/[\\s\\/\\\\@]/.test(h))return null;return{h:h,p:p,b:a.charAt(0)===\"[\"};}\n" +
		"function __kankan_encHTTPS(a){var sp=__kankan_splitHP(a);if(!sp)return \"\";var pn=sp.p===\"\"?443:__kankan_validPort(sp.p);if(!pn)return \"\";var u=unescape(encodeURIComponent(sp.h)),x=\"\",i,b;for(i=0;i<u.length;i++){b=u.charCodeAt(i).toString(16);x+=b.length<2?\"0\"+b:b;}if(!x)return \"\";var single=__kankan_hexLabels(x).join(\".\")+\".pac-https.invalid\";if(single.length<=253){return \"PROXY \"+single+\":\"+String(pn);}var chunks=[],step=186;for(i=0;i<x.length;i+=step){chunks.push(x.slice(i,i+step));}if(chunks.length>8)return \"\";var out=[];for(i=0;i<chunks.length;i++){out.push(\"PROXY c\"+String(i)+\"-\"+String(chunks.length)+\".\"+__kankan_hexLabels(chunks[i]).join(\".\")+\".pac-https.invalid:\"+String(pn));}return out.join(\"; \");}\n" +
		"function __kankan_checkDir(kw,a){var sp=__kankan_splitHP(a);if(!sp)return \"\";if(sp.p!==\"\"){var pn=__kankan_validPort(sp.p);if(!pn)return \"\";return kw+\" \"+(sp.b?(\"[\"+sp.h+\"]\"):sp.h)+\":\"+String(pn);}return kw+\" \"+(sp.b?(\"[\"+sp.h+\"]\"):sp.h);}\n" +
		"function __kankan_norm(r){if(typeof r!==\"string\")return r;var ps=r.split(\";\"),o=[],i,s,m,e;for(i=0;i<ps.length;i++){s=ps[i].replace(/^\\s+|\\s+$/g,\"\");if(!s)continue;if((m=/^SOCKS5H?\\s+(.+)$/i.exec(s))){e=__kankan_checkDir(\"SOCKS\",m[1]);if(e)o.push(e);}else if((m=/^SOCKS\\s+(.+)$/i.exec(s))){e=__kankan_checkDir(\"SOCKS\",m[1]);if(e)o.push(e);}else if((m=/^(?:PROXY|HTTP)\\s+(.+)$/i.exec(s))){e=__kankan_checkDir(\"PROXY\",m[1]);if(e)o.push(e);}else if((m=/^HTTPS\\s+(.+)$/i.exec(s))){e=__kankan_encHTTPS(m[1]);if(e)o.push(e);}else{o.push(s);}}return o.join(\"; \");}\n" +
		"var __kankan_exp=(function(){\n" +
		pacScript + "\n;\n" +
		"return{fn:typeof FindProxyForURL===\"function\"?FindProxyForURL:null,fnEx:typeof FindProxyForURLEx===\"function\"?FindProxyForURLEx:null};\n" +
		"}).call(__kankan_global);\n" +
		"if(__kankan_exp.fn){__kankan_global.FindProxyForURL=function(u,h){return __kankan_norm(__kankan_exp.fn(__kankan_url,h));};}\n" +
		"if(__kankan_exp.fnEx){__kankan_global.FindProxyForURLEx=function(u,h){return __kankan_norm(__kankan_exp.fnEx(__kankan_url,h));};if(!__kankan_exp.fn){__kankan_global.FindProxyForURL=__kankan_global.FindProxyForURLEx;}}\n" +
		"})(" + string(quotedURL) + ",this);\n"
}

type darwinPACScriptCacheEntry struct {
	script    string
	fetchedAt time.Time
	until     time.Time
}

var darwinPACScriptStore struct {
	mu        sync.Mutex
	gen       uint64
	entries   map[string]darwinPACScriptCacheEntry
	transport *http.Transport
	client    *http.Client
}

var (
	darwinNSURLSessionOnce                 sync.Once
	selDarwinRetain                        objc.SEL
	selDarwinRelease                       objc.SEL
	selDarwinEphemeralSessionConfiguration objc.SEL
	selDarwinDictionary                    objc.SEL
	selDarwinSetConnectionProxyDictionary  objc.SEL
	selDarwinSetRequestCachePolicy         objc.SEL
	selDarwinSetTimeoutForRequest          objc.SEL
	selDarwinSetTimeoutForResource         objc.SEL
	selDarwinRequestWithURL                objc.SEL
	selDarwinSetValueForHTTPHeaderField    objc.SEL
	selDarwinSessionWithConfiguration      objc.SEL
	selDarwinDataTaskWithRequest           objc.SEL
	selDarwinResume                        objc.SEL
	selDarwinCancel                        objc.SEL
	selDarwinInvalidateAndCancel           objc.SEL
	selDarwinRespondsToSelector            objc.SEL
	selDarwinStatusCode                    objc.SEL
)

func initDarwinNSURLSessionSelectors() {
	darwinNSURLSessionOnce.Do(func() {
		selDarwinRetain = objc.RegisterName("retain")
		selDarwinRelease = objc.RegisterName("release")
		selDarwinEphemeralSessionConfiguration = objc.RegisterName("ephemeralSessionConfiguration")
		selDarwinDictionary = objc.RegisterName("dictionary")
		selDarwinSetConnectionProxyDictionary = objc.RegisterName("setConnectionProxyDictionary:")
		selDarwinSetRequestCachePolicy = objc.RegisterName("setRequestCachePolicy:")
		selDarwinSetTimeoutForRequest = objc.RegisterName("setTimeoutIntervalForRequest:")
		selDarwinSetTimeoutForResource = objc.RegisterName("setTimeoutIntervalForResource:")
		selDarwinRequestWithURL = objc.RegisterName("requestWithURL:")
		selDarwinSetValueForHTTPHeaderField = objc.RegisterName("setValue:forHTTPHeaderField:")
		selDarwinSessionWithConfiguration = objc.RegisterName("sessionWithConfiguration:")
		selDarwinDataTaskWithRequest = objc.RegisterName("dataTaskWithRequest:completionHandler:")
		selDarwinResume = objc.RegisterName("resume")
		selDarwinCancel = objc.RegisterName("cancel")
		selDarwinInvalidateAndCancel = objc.RegisterName("invalidateAndCancel")
		selDarwinRespondsToSelector = objc.RegisterName("respondsToSelector:")
		selDarwinStatusCode = objc.RegisterName("statusCode")
	})
}

// fetchDarwinPACScriptViaNSURLSession fetches a PAC script using macOS's native
// CFNetwork/NSURLSession stack with proxies disabled (connectionProxyDictionary = @{}),
// preserving full-URL script wrapping when a PAC server rejects Go's HTTP client
// (for example returning 403 to Go-http-client/1.1 while serving CFNetwork).
func fetchDarwinPACScriptViaNSURLSession(pacURL string, deadline time.Time) ([]byte, bool) {
	a := darwinCF()
	if a == nil {
		return nil, false
	}
	left := time.Until(deadline)
	if left <= 0 {
		return nil, false
	}
	initDarwinNSURLSessionSelectors()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool, _, _ := purego.SyscallN(a.poolPush)
	defer purego.SyscallN(a.poolPop, pool)

	cfURL := a.createCFURL(pacURL)
	if cfURL == 0 {
		return nil, false
	}
	defer a.release(cfURL)

	clsCfg := objc.GetClass("NSURLSessionConfiguration")
	clsDict := objc.GetClass("NSDictionary")
	clsReq := objc.GetClass("NSMutableURLRequest")
	clsSession := objc.GetClass("NSURLSession")
	if clsCfg == 0 || clsDict == 0 || clsReq == 0 || clsSession == 0 {
		return nil, false
	}

	cfg := objc.ID(clsCfg).Send(selDarwinEphemeralSessionConfiguration)
	if cfg == 0 {
		return nil, false
	}
	emptyDict := objc.ID(clsDict).Send(selDarwinDictionary)
	if emptyDict != 0 {
		cfg.Send(selDarwinSetConnectionProxyDictionary, emptyDict)
	}
	// NSURLRequestReloadIgnoringLocalCacheData = 1
	cfg.Send(selDarwinSetRequestCachePolicy, uintptr(1))
	sec := max(left.Seconds(), 0.01)
	cfg.Send(selDarwinSetTimeoutForRequest, sec)
	cfg.Send(selDarwinSetTimeoutForResource, sec)

	req := objc.ID(clsReq).Send(selDarwinRequestWithURL, objc.ID(cfURL))
	if req == 0 {
		return nil, false
	}
	hdrConn := a.stringCreate(0, "Connection", cfStringEncodingUTF8)
	valClose := a.stringCreate(0, "close", cfStringEncodingUTF8)
	if hdrConn != 0 && valClose != 0 {
		req.Send(selDarwinSetValueForHTTPHeaderField, objc.ID(valClose), objc.ID(hdrConn))
	}
	if hdrConn != 0 {
		a.release(hdrConn)
	}
	if valClose != 0 {
		a.release(valClose)
	}

	session := objc.ID(clsSession).Send(selDarwinSessionWithConfiguration, cfg)
	if session == 0 {
		return nil, false
	}
	session.Send(selDarwinRetain)
	defer func() {
		session.Send(selDarwinInvalidateAndCancel)
		session.Send(selDarwinRelease)
	}()

	type fetchResult struct {
		data []byte
		ok   bool
	}
	done := make(chan fetchResult, 1)
	block := objc.NewBlock(func(_ objc.Block, nsData, nsResp, nsErr objc.ID) {
		var res fetchResult
		if nsErr == 0 && nsResp != 0 && nsData != 0 {
			if objc.Send[bool](nsResp, selDarwinRespondsToSelector, selDarwinStatusCode) {
				status := objc.Send[int](nsResp, selDarwinStatusCode)
				length := a.dataLength(uintptr(nsData))
				if status == http.StatusOK && length > 0 && length <= darwinPACMaxBytes {
					if ptr := a.dataBytePtr(uintptr(nsData)); ptr != nil {
						res.data = slices.Clone(unsafe.Slice(ptr, length))
						res.ok = true
					}
				}
			}
		}
		select {
		case done <- res:
		default:
		}
	})
	defer block.Release()

	task := session.Send(selDarwinDataTaskWithRequest, req, block)
	if task == 0 {
		return nil, false
	}
	task.Send(selDarwinRetain)
	defer task.Send(selDarwinRelease)

	rem := time.Until(deadline)
	if rem <= 0 {
		return nil, false
	}
	timer := time.NewTimer(rem)
	defer timer.Stop()

	task.Send(selDarwinResume)
	select {
	case res := <-done:
		return res.data, res.ok
	case <-timer.C:
		task.Send(selDarwinCancel)
		return nil, false
	}
}

func isFilePACURL(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "file:")
}

func readDarwinRegularPACFile(filePath string, deadline time.Time) ([]byte, bool) {
	if !deadline.IsZero() && time.Until(deadline) <= 0 {
		return nil, false
	}
	// Open non-blocking without following a trailing symlink so a FIFO, pipe,
	// socket, device, or symlink-to-FIFO can never block or bypass regular-file checks.
	fd, err := syscall.Open(filePath, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, false
	}
	f := os.NewFile(uintptr(fd), filePath)
	if f == nil {
		_ = syscall.Close(fd)
		return nil, false
	}
	info, statErr := f.Stat()
	if statErr != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > darwinPACMaxBytes {
		_ = f.Close()
		return nil, false
	}
	if deadline.IsZero() {
		deadline = time.Now().Add(effectiveDarwinPACTimeout())
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		_ = f.Close()
		return nil, false
	}
	type fileReadResult struct {
		data []byte
		err  error
	}
	done := make(chan fileReadResult, 1)
	go func() {
		data, rErr := io.ReadAll(io.LimitReader(f, darwinPACMaxBytes+1))
		_ = f.Close()
		done <- fileReadResult{data: data, err: rErr}
	}()
	timer := time.NewTimer(rem)
	defer timer.Stop()
	select {
	case res := <-done:
		if res.err != nil || len(res.data) == 0 || len(res.data) > darwinPACMaxBytes {
			return nil, false
		}
		return res.data, true
	case <-timer.C:
		_ = f.Close()
		return nil, false
	}
}

func fetchDarwinPACScript(pacURL string, deadline time.Time) (string, bool) {
	pacURL = strings.TrimSpace(pacURL)
	if pacURL == "" {
		return "", false
	}
	now := time.Now()
	darwinPACScriptStore.mu.Lock()
	if e, ok := darwinPACScriptStore.entries[pacURL]; ok && now.Before(e.until) {
		darwinPACScriptStore.mu.Unlock()
		return e.script, true
	}
	startGen := darwinPACScriptStore.gen
	tr := darwinPACScriptStore.transport
	client := darwinPACScriptStore.client
	if client == nil || tr == nil {
		tr = &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
			ForceAttemptHTTP2: false,
		}
		client = &http.Client{
			Transport: tr,
		}
		darwinPACScriptStore.transport = tr
		darwinPACScriptStore.client = client
	}
	darwinPACScriptStore.mu.Unlock()

	if !deadline.IsZero() && !now.Before(deadline) {
		return "", false
	}

	u, err := url.Parse(pacURL)
	if err != nil || u == nil {
		return "", false
	}

	var body []byte
	switch strings.ToLower(u.Scheme) {
	case "file":
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return "", false
		}
		// u.Path is already unescaped once by url.Parse; do not unescape again
		// so literal percent sequences like "route%20name.pac" are preserved.
		filePath := u.Path
		if filePath == "" {
			return "", false
		}
		data, ok := readDarwinRegularPACFile(filePath, deadline)
		if !ok {
			return "", false
		}
		body = data
	case "http", "https":
		if deadline.IsZero() {
			deadline = time.Now().Add(effectiveDarwinPACTimeout())
		}
		if time.Until(deadline) <= 0 {
			return "", false
		}
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, pacURL, nil)
		var oversized bool
		if reqErr == nil {
			req.Close = true
			resp, doErr := client.Do(req)
			if doErr == nil {
				if resp.StatusCode != http.StatusOK {
					_ = resp.Body.Close()
				} else {
					data, rErr := io.ReadAll(io.LimitReader(resp.Body, darwinPACMaxBytes+1))
					_ = resp.Body.Close()
					if len(data) > darwinPACMaxBytes {
						oversized = true
					} else if rErr == nil && len(data) > 0 {
						body = data
					}
				}
			}
			tr.CloseIdleConnections()
		}
		cancel()
		if len(body) == 0 && !oversized && time.Until(deadline) > 0 {
			if cfData, ok := fetchDarwinPACScriptViaNSURLSession(pacURL, deadline); ok {
				body = cfData
			}
		}
		if len(body) == 0 {
			return "", false
		}
	default:
		return "", false
	}

	script := string(body)
	storeNow := time.Now()
	until := now.Add(darwinProxyCacheTTL)
	darwinPACScriptStore.mu.Lock()
	if darwinPACScriptStore.gen == startGen && storeNow.Before(until) {
		if existing, exists := darwinPACScriptStore.entries[pacURL]; !exists || !existing.fetchedAt.After(now) {
			if darwinPACScriptStore.entries == nil {
				darwinPACScriptStore.entries = make(map[string]darwinPACScriptCacheEntry, min(darwinPACScriptMax, 8))
			}
			if !exists && len(darwinPACScriptStore.entries) >= darwinPACScriptMax {
				var oldestKey string
				var oldestUntil time.Time
				for k, cur := range darwinPACScriptStore.entries {
					if !storeNow.Before(cur.until) {
						delete(darwinPACScriptStore.entries, k)
						continue
					}
					if oldestKey == "" || cur.until.Before(oldestUntil) {
						oldestKey, oldestUntil = k, cur.until
					}
				}
				if len(darwinPACScriptStore.entries) >= darwinPACScriptMax && oldestKey != "" {
					delete(darwinPACScriptStore.entries, oldestKey)
				}
			}
			darwinPACScriptStore.entries[pacURL] = darwinPACScriptCacheEntry{
				script:    script,
				fetchedAt: now,
				until:     until,
			}
		}
	}
	darwinPACScriptStore.mu.Unlock()
	return script, true
}

func (a *darwinCFAPI) createCFURL(rawTarget string) uintptr {
	tryCreate := func(candidate string) uintptr {
		s := a.stringCreate(0, candidate, cfStringEncodingUTF8)
		if s == 0 {
			return 0
		}
		u := a.urlCreate(0, s, 0)
		a.release(s)
		return u
	}
	if u := tryCreate(rawTarget); u != 0 {
		return u
	}
	if escaped, changed := escapeNonRFC3986QueryBytes(rawTarget); changed {
		if u := tryCreate(escaped); u != 0 {
			return u
		}
		if stripped, ok := stripIPv6ZoneForCFURL(escaped); ok {
			if u := tryCreate(stripped); u != 0 {
				return u
			}
		}
	}
	if stripped, ok := stripIPv6ZoneForCFURL(rawTarget); ok {
		return tryCreate(stripped)
	}
	return 0
}

func stripIPv6ZoneForCFURL(rawTarget string) (string, bool) {
	openIdx := strings.Index(rawTarget, "://[")
	if openIdx < 0 {
		return rawTarget, false
	}
	hostStart := openIdx + 4
	closeRel := strings.IndexByte(rawTarget[hostStart:], ']')
	if closeRel < 0 {
		return rawTarget, false
	}
	inside := rawTarget[hostStart : hostStart+closeRel]
	pct := strings.IndexByte(inside, '%')
	if pct < 0 {
		return rawTarget, false
	}
	return rawTarget[:hostStart+pct] + rawTarget[hostStart+closeRel:], true
}

func (a *darwinCFAPI) urlString(cfVal uintptr) string {
	if cfVal == 0 {
		return ""
	}
	tid := a.typeID(cfVal)
	if tid == a.urlTypeID() {
		return a.goString(a.urlGetString(cfVal))
	}
	if tid == a.stringTypeID() {
		return a.goString(cfVal)
	}
	return ""
}

func escapeNonRFC3986QueryBytes(rawTarget string) (string, bool) {
	qIdx := strings.IndexByte(rawTarget, '?')
	if qIdx < 0 {
		return rawTarget, false
	}
	query := rawTarget[qIdx+1:]
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	changed := false
	for i := 0; i < len(query); i++ {
		ch := query[i]
		if ch == '%' && i+2 < len(query) && isASCIIHex(query[i+1]) && isASCIIHex(query[i+2]) {
			if changed {
				b.WriteString(query[i : i+3])
			}
			i += 2
			continue
		}
		if isRFC3986QueryChar(ch) {
			if changed {
				b.WriteByte(ch)
			}
			continue
		}
		if !changed {
			changed = true
			b.Grow(len(rawTarget) + 16)
			b.WriteString(rawTarget[:qIdx+1])
			b.WriteString(query[:i])
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[ch>>4])
		b.WriteByte(hexDigits[ch&0x0F])
	}
	if !changed {
		return rawTarget, false
	}
	return b.String(), true
}

func isASCIIHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isRFC3986QueryChar(c byte) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '-', '.', '_', '~', '!', '$', '&', '\'', '(', ')', '*', '+', ',', ';', '=', ':', '@', '/', '?':
		return true
	default:
		return false
	}
}

func (a *darwinCFAPI) resolveWithSettings(targetURL string, settings uintptr) (*url.URL, bool) {
	if a == nil || settings == 0 {
		return nil, false
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool, _, _ := purego.SyscallN(a.poolPush)
	defer purego.SyscallN(a.poolPop, pool)

	u := a.createCFURL(targetURL)
	if u == 0 {
		return nil, false
	}
	defer a.release(u)

	list := a.copyProxies(u, settings)
	if list == 0 {
		return nil, false
	}
	defer a.release(list)

	deadline := time.Now().Add(effectiveDarwinPACTimeout())
	entries, sawPAC := a.proxiesWithPACFlag(list, u, targetURL, deadline)
	return firstSupportedDarwinProxy(entries), sawPAC
}

func darwinResolveSystemProxyForTarget(targetURL string) *url.URL {
	a := darwinCF()
	if a == nil {
		return nil
	}
	settings, _, _, _ := a.getCachedSettings()
	if settings == 0 {
		return nil
	}
	defer a.release(settings)
	proxy, _ := a.resolveWithSettings(targetURL, settings)
	return proxy
}

// darwinEvalPACScript evaluates an inline PAC JavaScript string against rawTargetURL
// using macOS CFNetwork's real CFNetworkExecuteProxyAutoConfigurationScript engine.
func darwinEvalPACScript(pacScript, rawTargetURL string) (*url.URL, error) {
	return darwinEvalPAC(pacScript, rawTargetURL, true)
}

// darwinEvalPACURL fetches and evaluates a PAC URL against rawTargetURL
// using macOS CFNetwork's PAC engine with full-URL preservation.
func darwinEvalPACURL(pacURL, rawTargetURL string) (*url.URL, error) {
	return darwinEvalPAC(pacURL, rawTargetURL, false)
}

func darwinEvalPAC(pacSource, rawTargetURL string, isScript bool) (*url.URL, error) {
	parsed, err := url.Parse(rawTargetURL)
	if err != nil {
		return nil, err
	}
	sanitized, ok := sanitizeDarwinProxyTargetURL(parsed)
	if !ok {
		return nil, errors.New("invalid target URL for PAC evaluation")
	}
	deadline := time.Now().Add(effectiveDarwinPACTimeout())
	if !isScript {
		if fetched, ok := fetchDarwinPACScript(pacSource, deadline); ok {
			pacSource = fetched
			isScript = true
		} else if isFilePACURL(pacSource) || time.Until(deadline) <= 0 {
			return nil, nil
		}
	}

	a := darwinCF()
	if a == nil {
		return nil, errors.New("CFNetwork unavailable")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool, _, _ := purego.SyscallN(a.poolPush)
	defer purego.SyscallN(a.poolPop, pool)

	u := a.createCFURL(sanitized)
	if u == 0 {
		return nil, errors.New("CFURLCreateWithString rejected target URL")
	}
	defer a.release(u)

	var sourceRef uintptr
	if isScript {
		wrapped := wrapDarwinPACScriptForTarget(pacSource, sanitized)
		sourceRef = a.stringCreate(0, wrapped, cfStringEncodingUTF8)
	} else {
		sourceRef = a.createCFURL(pacSource)
	}
	if sourceRef == 0 {
		return nil, errors.New("failed to create PAC CF reference")
	}
	defer a.release(sourceRef)

	return firstSupportedDarwinProxy(a.runPAC(sourceRef, u, isScript, deadline)), nil
}

func (a *darwinCFAPI) runWrappedPACScript(rawScript string, target uintptr, targetURL string, deadline time.Time) []string {
	if rawScript == "" || target == 0 || (!deadline.IsZero() && time.Until(deadline) <= 0) {
		return nil
	}
	wrapped := wrapDarwinPACScriptForTarget(rawScript, targetURL)
	scriptRef := a.stringCreate(0, wrapped, cfStringEncodingUTF8)
	if scriptRef == 0 {
		return nil
	}
	defer a.release(scriptRef)
	return a.runPAC(scriptRef, target, true, deadline)
}

func (a *darwinCFAPI) proxies(list, target uintptr, targetURL string, deadline time.Time) []string {
	entries, _ := a.proxiesWithPACFlag(list, target, targetURL, deadline)
	return entries
}

func (a *darwinCFAPI) proxiesWithPACFlag(list, target uintptr, targetURL string, deadline time.Time) ([]string, bool) {
	var out []string
	var sawPAC bool
	var (
		chunkTotal   int
		chunkNextIdx int
		chunkPort    int64
		chunkHex     strings.Builder
	)
	resetChunks := func() {
		chunkTotal = 0
		chunkNextIdx = 0
		chunkPort = 0
		chunkHex.Reset()
	}

	count := a.arrayCount(list)
	for i := range count {
		d := a.arrayAt(list, i)
		if d == 0 || a.typeID(d) != a.dictTypeID() {
			resetChunks()
			continue
		}
		typ := a.dictGet(d, a.keyType)
		switch {
		case typ == 0:
			resetChunks()
		case a.equal(typ, a.typeNone):
			resetChunks()
			out = append(out, "direct://")
		case a.equal(typ, a.typeHTTP), a.equal(typ, a.typeHTTPS):
			// Check for multi-chunk encoded PAC HTTPS hostnames before single-entry decoding.
			rawHost := strings.TrimSpace(a.goString(a.dictGet(d, a.keyHost)))
			if idx, total, hexPart, isChunk := parseDarwinPACHTTPSChunk(rawHost); isChunk {
				port, portOK := a.dictPort(d)
				if !portOK {
					resetChunks()
					continue
				}
				if idx == 0 {
					resetChunks()
					chunkTotal = total
					chunkNextIdx = 1
					chunkPort = port
					chunkHex.WriteString(hexPart)
				} else if chunkTotal > 0 && total == chunkTotal && idx == chunkNextIdx && port == chunkPort {
					chunkHex.WriteString(hexPart)
					chunkNextIdx++
					if chunkNextIdx == chunkTotal {
						decodedHost, ok := decodeDarwinPACHTTPSHex(chunkHex.String())
						p := chunkPort
						resetChunks()
						if ok {
							out = append(out, "https://"+net.JoinHostPort(decodedHost, strconv.FormatInt(p, 10)))
						}
					}
				} else {
					resetChunks()
				}
				continue
			}
			resetChunks()
			// macOS CFNetwork reports Secure Web Proxy (HTTPS) as kCFProxyTypeHTTPS;
			// it is spoken to over HTTP CONNECT. PAC `HTTPS host[:port]` directives
			// encoded with darwinPACHTTPSSuffix are decoded back to "https://" in server().
			out = append(out, a.server("http", d))
		case a.equal(typ, a.typeSOCKS):
			resetChunks()
			out = append(out, a.server("socks5", d))
		case target != 0 && a.equal(typ, a.typePACURL):
			resetChunks()
			sawPAC = true
			if !deadline.IsZero() && time.Until(deadline) <= 0 {
				continue
			}
			pacURLRef := a.dictGet(d, a.keyPACURL)
			pacURLStr := a.urlString(pacURLRef)
			if rawScript, ok := fetchDarwinPACScript(pacURLStr, deadline); ok {
				out = append(out, a.runWrappedPACScript(rawScript, target, targetURL, deadline)...)
			} else if !isFilePACURL(pacURLStr) && (deadline.IsZero() || time.Until(deadline) > 0) {
				out = append(out, a.runPAC(pacURLRef, target, false, deadline)...)
			}
		case target != 0 && a.equal(typ, a.typePACScript):
			resetChunks()
			sawPAC = true
			if !deadline.IsZero() && time.Until(deadline) <= 0 {
				continue
			}
			rawScript := a.goString(a.dictGet(d, a.keyPACScript))
			out = append(out, a.runWrappedPACScript(rawScript, target, targetURL, deadline)...)
		default:
			resetChunks()
		}
	}
	return out, sawPAC
}

func (a *darwinCFAPI) dictPort(d uintptr) (int64, bool) {
	n := a.dictGet(d, a.keyPort)
	if n == 0 || a.typeID(n) != a.numberTypeID() {
		return 0, false
	}
	var port int64
	if !a.numberGet(n, cfNumberSInt64Type, &port) || port < 1 || port > 65535 {
		return 0, false
	}
	return port, true
}

// parseDarwinPACHTTPSChunk parses multi-chunk synthetic HTTPS proxy hosts of the form
// "c<idx>-<total>.<hex-labels>.pac-https.invalid".
func parseDarwinPACHTTPSChunk(host string) (idx, total int, hexPart string, ok bool) {
	lower := strings.ToLower(host)
	if !strings.HasSuffix(lower, darwinPACHTTPSSuffix) {
		return 0, 0, "", false
	}
	body := lower[:len(lower)-len(darwinPACHTTPSSuffix)]
	dot := strings.IndexByte(body, '.')
	if dot <= 3 || body[0] != 'c' {
		return 0, 0, "", false
	}
	meta := body[1:dot]
	dash := strings.IndexByte(meta, '-')
	if dash <= 0 || dash >= len(meta)-1 {
		return 0, 0, "", false
	}
	idx, err1 := strconv.Atoi(meta[:dash])
	total, err2 := strconv.Atoi(meta[dash+1:])
	if err1 != nil || err2 != nil || total < 2 || total > 8 || idx < 0 || idx >= total {
		return 0, 0, "", false
	}
	hexPart = strings.ReplaceAll(body[dot+1:], ".", "")
	if hexPart == "" || len(hexPart)%2 != 0 {
		return 0, 0, "", false
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return 0, 0, "", false
		}
	}
	return idx, total, hexPart, true
}

func decodeDarwinPACHTTPSHex(hexPart string) (string, bool) {
	if hexPart == "" || len(hexPart)%2 != 0 || len(hexPart) > 2048 {
		return "", false
	}
	raw, err := hex.DecodeString(hexPart)
	if err != nil || len(raw) == 0 {
		return "", false
	}
	decoded := strings.TrimSpace(string(raw))
	if strings.HasPrefix(decoded, "[") && strings.HasSuffix(decoded, "]") {
		decoded = decoded[1 : len(decoded)-1]
	}
	if decoded == "" || strings.IndexFunc(decoded, func(r rune) bool {
		return r <= 0x20 || r == 0x7f || r == '/' || r == '\\' || r == '@' || r == '?' || r == '#' || r == '[' || r == ']'
	}) >= 0 {
		return "", false
	}
	return decoded, true
}

func decodeDarwinPACHTTPSHost(host string) (string, bool) {
	lower := strings.ToLower(host)
	if !strings.HasSuffix(lower, darwinPACHTTPSSuffix) {
		return "", false
	}
	hexPart := strings.ReplaceAll(lower[:len(lower)-len(darwinPACHTTPSSuffix)], ".", "")
	return decodeDarwinPACHTTPSHex(hexPart)
}

func (a *darwinCFAPI) server(scheme string, d uintptr) string {
	host := strings.TrimSpace(a.goString(a.dictGet(d, a.keyHost)))
	if host == "" {
		return ""
	}
	if decodedHTTPSHost, ok := decodeDarwinPACHTTPSHost(host); ok {
		scheme = "https"
		host = decodedHTTPSHost
	} else if strings.HasSuffix(strings.ToLower(host), darwinPACHTTPSSuffix) {
		return ""
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
		if host == "" {
			return ""
		}
	}
	if n := a.dictGet(d, a.keyPort); n != 0 {
		if a.typeID(n) != a.numberTypeID() {
			return ""
		}
		var port int64
		if !a.numberGet(n, cfNumberSInt64Type, &port) || port < 1 || port > 65535 {
			return ""
		}
		return scheme + "://" + net.JoinHostPort(host, strconv.FormatInt(port, 10))
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return scheme + "://" + host
}

func (a *darwinCFAPI) goString(s uintptr) string {
	if s == 0 || a.typeID(s) != a.stringTypeID() {
		return ""
	}
	n := a.stringMaxSize(a.stringLength(s), cfStringEncodingUTF8) + 1
	if n <= 1 {
		return ""
	}
	buf := make([]byte, n)
	if !a.stringGet(s, &buf[0], n, cfStringEncodingUTF8) {
		return ""
	}
	if idx := strings.IndexByte(string(buf), 0); idx >= 0 {
		return string(buf[:idx])
	}
	return string(buf)
}

type darwinPACResult struct {
	done    bool
	proxies []string
}

var darwinPACRegistry struct {
	sync.Mutex
	next    uintptr
	results map[uintptr]*darwinPACResult
}

func (a *darwinCFAPI) runPAC(script, target uintptr, isScript bool, deadline time.Time) []string {
	if script == 0 || target == 0 {
		return nil
	}
	if deadline.IsZero() {
		deadline = time.Now().Add(effectiveDarwinPACTimeout())
	}
	if time.Until(deadline) <= 0 {
		return nil
	}
	res := &darwinPACResult{}
	darwinPACRegistry.Lock()
	if darwinPACRegistry.results == nil {
		darwinPACRegistry.results = make(map[uintptr]*darwinPACResult)
	}
	darwinPACRegistry.next++
	id := darwinPACRegistry.next
	darwinPACRegistry.results[id] = res
	darwinPACRegistry.Unlock()
	defer func() {
		darwinPACRegistry.Lock()
		delete(darwinPACRegistry.results, id)
		darwinPACRegistry.Unlock()
	}()

	ctx := &darwinStreamClientContext{info: id}
	var source uintptr
	if isScript {
		source = a.runPACScript(script, target, a.callback, ctx)
	} else {
		source = a.runPACURL(script, target, a.callback, ctx)
	}
	if source == 0 {
		return nil
	}
	rl := a.runLoopCurrent()
	a.addSource(rl, source, a.mode)
	for {
		darwinPACRegistry.Lock()
		done := res.done
		darwinPACRegistry.Unlock()
		left := time.Until(deadline)
		if done || left <= 0 {
			break
		}
		if a.runInMode(a.mode, left.Seconds(), false) == cfRunLoopRunFinished {
			break
		}
	}
	a.invalidate(source)
	a.removeSource(rl, source, a.mode)
	a.release(source)
	runtime.KeepAlive(ctx)

	darwinPACRegistry.Lock()
	out := slices.Clone(res.proxies)
	darwinPACRegistry.Unlock()
	return out
}

func darwinPACDone(info, list, cfErr uintptr) {
	a := darwinCF()
	if a == nil {
		return
	}
	var proxies []string
	if cfErr == 0 && list != 0 {
		proxies = a.proxies(list, 0, "", time.Time{})
	}
	darwinPACRegistry.Lock()
	if res := darwinPACRegistry.results[info]; res != nil {
		res.done = true
		res.proxies = proxies
	}
	darwinPACRegistry.Unlock()
	a.stop(a.runLoopCurrent())
}

func firstSupportedDarwinProxy(list []string) *url.URL {
	for _, entry := range list {
		if p, direct := parseDarwinProxyEntry(entry); direct {
			return nil
		} else if p != nil {
			return p
		}
	}
	return nil
}

func parseDarwinProxyEntry(raw string) (proxy *url.URL, direct bool) {
	raw = strings.TrimSpace(raw)
	if strings.EqualFold(raw, "direct://") || strings.EqualFold(raw, "direct") {
		return nil, true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return nil, false
	}
	if portStr := u.Port(); portStr != "" {
		p, pErr := strconv.Atoi(portStr)
		if pErr != nil || p < 1 || p > 65535 {
			return nil, false
		}
	} else if colon := strings.LastIndexByte(u.Host, ':'); colon >= 0 && colon > strings.LastIndexByte(u.Host, ']') {
		return nil, false
	}
	switch u.Scheme = strings.ToLower(u.Scheme); u.Scheme {
	case "http", "https", "socks5", "socks5h":
	case "socks":
		u.Scheme = "socks5"
	default:
		return nil, false
	}
	return &url.URL{Scheme: u.Scheme, User: u.User, Host: u.Host}, false
}
