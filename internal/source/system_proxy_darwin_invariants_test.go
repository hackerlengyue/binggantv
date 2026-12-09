//go:build darwin && !ios && (amd64 || arm64)

package source

import (
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// TestBFS_ProxyCacheGenerationAndInvalidation performs a bounded breadth-first
// model check over 2 concurrent resolver workers, an invalidator, and discrete
// clock ticks against the real darwinProxyCache beginLookup/store/invalidate
// implementation.
//
// Proves CE-2.2 invariants across every reachable state:
//  1. No stale-generation ABA overwrite: after invalidation to liveEpoch E, no
//     cached entry may ever contain a proxy from an older epoch < E.
//  2. No stale-resolution overwrite: a slower worker that started before a newer
//     cached entry (higher resolvedAt or seq) can never overwrite that fresher entry.
//  3. Post-invalidation freshness: invalidate() empties the cache and bumps gen.
//  4. Bounded capacity and doubly-linked LRU integrity: len(entries) <= maxItems
//     and forward/backward pointer traversal matches map size exactly.
func TestBFS_ProxyCacheGenerationAndInvalidation(t *testing.T) {
	const (
		maxItems    = 2
		numKeys     = 2
		ttlTicks    = 2
		maxTick     = 3
		maxEpochs   = 2 // epochs 0, 1, 2
		maxInvals   = 2
		maxWorkers  = 2
	)
	keys := [numKeys]string{"http://cdn0.example.test/a", "http://cdn1.example.test/b"}

	type workerPhase uint8
	const (
		wIdle workerPhase = iota
		wInFlight
	)
	type workerState struct {
		phase     workerPhase
		keyIdx    uint8
		startGen  uint64
		startTick uint8
		startSeq  uint64
		obsEpoch  uint8 // OS proxy epoch observed when worker resolved
	}
	type entrySnap struct {
		present    bool
		epoch      uint8
		resolvedAt uint8
		seq        uint64
		until      uint8
	}
	type bfsState struct {
		tick      uint8
		liveEpoch uint8
		gen       uint64
		seq       uint64
		entries   [numKeys]entrySnap
		lruOrder  [numKeys]int8 // key indices from head->tail, -1 unused
		workers   [maxWorkers]workerState
	}

	baseTime := time.Unix(1_700_000_000, 0)
	tickTime := func(tk uint8) time.Time { return baseTime.Add(time.Duration(tk) * time.Second) }

	// Reconstruct a real darwinProxyCache from a bfsState so every transition
	// exercises the exact production beginLookup / store / invalidate code.
	buildCache := func(st bfsState) (*darwinProxyCache, *uint8) {
		curTick := st.tick
		c := newDarwinProxyCache(time.Duration(ttlTicks)*time.Second, maxItems, func() time.Time {
			return tickTime(curTick)
		}, nil)
		c.gen = st.gen
		c.seq = st.seq
		c.entries = make(map[string]*darwinProxyCacheEntry, maxItems)
		// Rebuild LRU list from tail to head so pushFront produces exact lruOrder.
		for i := numKeys - 1; i >= 0; i-- {
			kIdx := st.lruOrder[i]
			if kIdx < 0 {
				continue
			}
			es := st.entries[kIdx]
			if !es.present {
				continue
			}
			e := &darwinProxyCacheEntry{
				key:        keys[kIdx],
				proxy:      &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", 8000+int(es.epoch))},
				resolvedAt: tickTime(es.resolvedAt),
				seq:        es.seq,
				until:      tickTime(es.until),
			}
			c.entries[keys[kIdx]] = e
			c.pushFrontLocked(e)
		}
		return c, &curTick
	}

	snapshotCache := func(c *darwinProxyCache, st bfsState) bfsState {
		c.mu.Lock()
		defer c.mu.Unlock()
		st.gen = c.gen
		st.seq = c.seq
		st.entries = [numKeys]entrySnap{}
		st.lruOrder = [numKeys]int8{-1, -1}

		// Invariant 4a: bounded capacity.
		if len(c.entries) > maxItems {
			t.Fatalf("BFS cap violated: len(entries)=%d > maxItems=%d", len(c.entries), maxItems)
		}
		// Invariant 4b: doubly-linked list integrity.
		fwdCount := 0
		var prev *darwinProxyCacheEntry
		for cur := c.head; cur != nil; cur = cur.next {
			if cur.prev != prev {
				t.Fatalf("BFS LRU prev pointer broken at key %q", cur.key)
			}
			if fwdCount >= maxItems {
				t.Fatalf("BFS LRU cycle or overflow detected")
			}
			kIdx := int8(0)
			if cur.key == keys[1] {
				kIdx = 1
			}
			st.lruOrder[fwdCount] = kIdx
			fwdCount++
			prev = cur
		}
		if prev != c.tail {
			t.Fatalf("BFS LRU tail mismatch")
		}
		if fwdCount != len(c.entries) {
			t.Fatalf("BFS LRU count %d != len(entries) %d", fwdCount, len(c.entries))
		}
		for kIdx := range numKeys {
			if e, ok := c.entries[keys[kIdx]]; ok {
				port, err := strconv.Atoi(e.proxy.Port())
				if err != nil {
					t.Fatalf("invalid proxy port in cache: %v", err)
				}
				ep := uint8(port - 8000)
				// Invariant 1: No stale-gen ABA overwrite — cached entry epoch MUST match
				// liveEpoch (since every epoch bump calls invalidate()!).
				if ep < st.liveEpoch {
					t.Fatalf("CE-2.2 VIOLATION: stale epoch %d cached while liveEpoch=%d (gen=%d)", ep, st.liveEpoch, st.gen)
				}
				st.entries[kIdx] = entrySnap{
					present:    true,
					epoch:      ep,
					resolvedAt: uint8(e.resolvedAt.Sub(baseTime) / time.Second),
					seq:        e.seq,
					until:      uint8(e.until.Sub(baseTime) / time.Second),
				}
			}
		}
		return st
	}

	initState := bfsState{lruOrder: [numKeys]int8{-1, -1}}
	visited := map[bfsState]struct{}{initState: {}}
	queue := []bfsState{initState}
	transitions := 0

	enqueue := func(next bfsState) {
		transitions++
		if _, seen := visited[next]; !seen {
			visited[next] = struct{}{}
			queue = append(queue, next)
		}
	}

	for len(queue) > 0 {
		st := queue[0]
		queue = queue[1:]

		// Action 1: Idle worker starts lookup for key k0 or k1.
		for w := range maxWorkers {
			if st.workers[w].phase == wIdle {
				for kIdx := uint8(0); kIdx < numKeys; kIdx++ {
					c, _ := buildCache(st)
					proxy, hit, startGen, startTime, startSeq := c.beginLookup(keys[kIdx])
					next := snapshotCache(c, st)
					if hit {
						// Hit must never return an epoch older than liveEpoch.
						port, _ := strconv.Atoi(proxy.Port())
						if uint8(port-8000) < st.liveEpoch {
							t.Fatalf("BFS hit returned stale epoch %d < liveEpoch %d", port-8000, st.liveEpoch)
						}
					} else {
						next.workers[w] = workerState{
							phase:     wInFlight,
							keyIdx:    kIdx,
							startGen:  startGen,
							startTick: uint8(startTime.Sub(baseTime) / time.Second),
							startSeq:  startSeq,
							obsEpoch:  st.liveEpoch,
						}
					}
					enqueue(next)
				}
			} else {
				// Action 2: In-flight worker finishes resolution and attempts store().
				ws := st.workers[w]
				c, _ := buildCache(st)
				beforeEntry := st.entries[ws.keyIdx]
				storedProxy := &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", 8000+int(ws.obsEpoch))}
				stored := c.store(keys[ws.keyIdx], storedProxy, ws.startGen, tickTime(ws.startTick), ws.startSeq)

				// Invariant 2: Must reject if gen mismatched OR if a newer entry already existed.
				if ws.startGen != st.gen && stored {
					t.Fatalf("CE-2.2 VIOLATION: store succeeded with stale gen %d != %d", ws.startGen, st.gen)
				}
				if beforeEntry.present && (beforeEntry.resolvedAt > ws.startTick || (beforeEntry.resolvedAt == ws.startTick && beforeEntry.seq > ws.startSeq)) && stored {
					t.Fatalf("CE-2.2 VIOLATION: older worker (t=%d,seq=%d) overwrote newer entry (t=%d,seq=%d)",
						ws.startTick, ws.startSeq, beforeEntry.resolvedAt, beforeEntry.seq)
				}
				if st.tick >= ws.startTick+ttlTicks && stored {
					t.Fatalf("CE-2.2 VIOLATION: already-expired resolution stored at tick=%d (start=%d, ttl=%d)", st.tick, ws.startTick, ttlTicks)
				}
				next := snapshotCache(c, st)
				next.workers[w] = workerState{phase: wIdle}
				enqueue(next)
			}
		}

		// Action 3: System proxy changes + invalidation fires.
		if st.liveEpoch < maxInvals {
			c, _ := buildCache(st)
			c.invalidate()
			// Invariant 3: Post-invalidation cache is completely empty and gen incremented.
			c.mu.Lock()
			if len(c.entries) != 0 || c.head != nil || c.tail != nil || c.gen != st.gen+1 {
				c.mu.Unlock()
				t.Fatalf("BFS post-invalidation invariant failed: entries=%d gen=%d want %d", len(c.entries), c.gen, st.gen+1)
			}
			c.mu.Unlock()
			next := snapshotCache(c, st)
			next.liveEpoch = st.liveEpoch + 1
			enqueue(next)
		}

		// Action 4: Clock advances by 1 tick (allowing expiry & slow-resolve races).
		if st.tick < maxTick {
			next := st
			next.tick++
			enqueue(next)
		}
	}

	if len(visited) < 500 {
		t.Fatalf("BFS explored unexpectedly few states: %d", len(visited))
	}
	t.Logf("BFS-2A verified: %d reachable states, %d transitions, 0 invariant violations", len(visited), transitions)
}

// TestProp_DarwinPACCanonicalizationAndES6Const verifies CE-2.3 across:
//  1. Exhaustive/randomized URL, port, trailing-colon, IPv6-zone, and non-ASCII host canonicalization.
//  2. Real macOS CFNetwork/JSC evaluation of function, var, let, const FindProxyForURL & FindProxyForURLEx.
//  3. Long HTTPS proxy hostnames up to RFC 1035 max 253 bytes (chunked <=63 label / <=253 host tokens).
//  4. Non-blocking immediate rejection of file:// FIFO and symlink PAC paths.
//  5. PAC detection in CFNetwork settings dicts (top-level and __SCOPED__).
func TestProp_DarwinPACCanonicalizationAndES6Const(t *testing.T) {
	t.Run("canonicalization_idempotence_trailing_colon_and_non_ascii", func(t *testing.T) {
		exactCases := []struct {
			raw  string
			want string
			ok   bool
		}{
			{"http://example.com:/a", "http://example.com/a", true},
			{"HTTP://EXAMPLE.COM:/live/1.ts?x=1#frag", "http://example.com/live/1.ts?x=1", true},
			{"http://[::1]:/a", "http://[::1]/a", true},
			{"http://[FE80::1%25en0]:/live", "http://[fe80::1%25en0]/live", true},
			{"http://[FE80::1%2525en0]:8080/live", "http://[fe80::1%2525en0]:8080/live", true},
			{"http://[FE80::1%25eth%5D0]:8080/live", "http://[fe80::1%25eth%5D0]:8080/live", true},
			{"http://example.com:080/a", "http://example.com:80/a", true},
			{"http://MÜNCHEN.DE:8080/a", "http://m%C3%BCnchen.de:8080/a", true},
			{"http://m%c3%bcnchen.de:8080/a", "http://m%C3%BCnchen.de:8080/a", true},
			{"http://MÜNCHEN.DE:/a", "http://m%C3%BCnchen.de/a", true},
			{"http://例え.jp/path", "http://%E4%BE%8B%E3%81%88.jp/path", true},
			{"http://example.com:0/a", "", false},
			{"http://example.com:70000/a", "", false},
			{"http://[::1]:99999/a", "", false},
		}
		for _, tc := range exactCases {
			u, err := url.Parse(tc.raw)
			if err != nil {
				t.Fatalf("url.Parse(%q) failed: %v", tc.raw, err)
			}
			got, ok := sanitizeDarwinProxyTargetURL(u)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("sanitizeDarwinProxyTargetURL(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
			}
			if ok {
				// Idempotence: sanitizing the parsed output must yield the exact same string.
				u2, err := url.Parse(got)
				if err != nil {
					t.Fatalf("re-parse sanitized %q failed: %v", got, err)
				}
				got2, ok2 := sanitizeDarwinProxyTargetURL(u2)
				if !ok2 || got2 != got {
					t.Fatalf("sanitize not idempotent: %q -> %q (ok=%v)", got, got2, ok2)
				}
				// Origin fast path must match prefix of sanitized URL.
				var buf [128]byte
				orig, okOrig := appendCanonicalDarwinProxyOrigin(buf[:0], u)
				if !okOrig {
					t.Fatalf("appendCanonicalDarwinProxyOrigin(%q) failed", tc.raw)
				}
				if !strings.HasPrefix(got, string(orig)) {
					t.Fatalf("origin %q is not a prefix of sanitized %q", string(orig), got)
				}
			}
		}

		// Randomized 300-trial idempotence & userinfo/fragment stripping oracle.
		rng := rand.New(rand.NewPCG(2026, 23))
		schemes := []string{"http", "HTTP", "https", "HTTPS"}
		hosts := []string{"Example.COM", "cdn0.example.test", "MÜNCHEN.DE", "[::1]", "[FE80::1%25en0]", "[FE80::1%2525en0]"}
		ports := []string{"", ":", ":80", ":443", ":8080", ":08080"}
		paths := []string{"", "/", "/live/ch1.m3u8", "/a%2Fb/c.ts"}
		queries := []string{"", "?", "?a=1&b=2"}
		for range 300 {
			raw := fmt.Sprintf("%s://alice:s3cr3t@%s%s%s%s#frag",
				schemes[rng.IntN(len(schemes))],
				hosts[rng.IntN(len(hosts))],
				ports[rng.IntN(len(ports))],
				paths[rng.IntN(len(paths))],
				queries[rng.IntN(len(queries))],
			)
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", raw, err)
			}
			s1, ok1 := sanitizeDarwinProxyTargetURL(u)
			if !ok1 {
				t.Fatalf("sanitizeDarwinProxyTargetURL(%q) = false", raw)
			}
			if strings.Contains(s1, "s3cr3t") || strings.Contains(s1, "#frag") {
				t.Fatalf("sanitized URL leaked userinfo or fragment: %q", s1)
			}
			u2, err := url.Parse(s1)
			if err != nil {
				t.Fatalf("re-parse %q failed: %v", s1, err)
			}
			s2, ok2 := sanitizeDarwinProxyTargetURL(u2)
			if !ok2 || s2 != s1 {
				t.Fatalf("not idempotent: %q -> %q", s1, s2)
			}
		}
	})

	t.Run("es6_const_let_var_function_and_findProxyForURLEx_in_real_cfnetwork", func(t *testing.T) {
		scripts := []struct {
			name   string
			script string
		}{
			{
				name:   "function_decl",
				script: `function FindProxyForURL(url, host) { return url.indexOf("/vip?k=1") !== -1 ? "PROXY 127.0.0.1:9101" : "DIRECT"; }`,
			},
			{
				name:   "var_expr",
				script: `var FindProxyForURL = function(url, host) { return url.indexOf("/vip?k=1") !== -1 ? "PROXY 127.0.0.1:9101" : "DIRECT"; };`,
			},
			{
				name:   "let_arrow",
				script: `let FindProxyForURL = (url, host) => url.indexOf("/vip?k=1") !== -1 ? "PROXY 127.0.0.1:9101" : "DIRECT";`,
			},
			{
				name: "const_arrow_strict_with_helper_and_trailing_comment",
				script: `"use strict";
const TARGET = "/vip?k=1";
const pick = (u) => u.indexOf(TARGET) !== -1 ? "PROXY 127.0.0.1:9101" : "DIRECT";
const FindProxyForURL = (url, host) => pick(url);
// trailing comment without newline`,
			},
			{
				name:   "this_global_assignment",
				script: `this.FindProxyForURL = function(url, host) { return url.indexOf("/vip?k=1") !== -1 ? "PROXY 127.0.0.1:9101" : "DIRECT"; };`,
			},
			{
				name:   "const_FindProxyForURLEx",
				script: `const FindProxyForURLEx = (url, host) => url.indexOf("/vip?k=1") !== -1 ? "PROXY 127.0.0.1:9101" : "DIRECT";`,
			},
		}
		for _, tc := range scripts {
			t.Run(tc.name, func(t *testing.T) {
				gotVIP, err := darwinEvalPACScript(tc.script, "https://stream.example.test/vip?k=1")
				if err != nil || fmtURL(gotVIP) != "http://127.0.0.1:9101" {
					t.Fatalf("%s (vip): got (%v, %v), want http://127.0.0.1:9101", tc.name, gotVIP, err)
				}
				gotDirect, err := darwinEvalPACScript(tc.script, "https://stream.example.test/free")
				if err != nil || gotDirect != nil {
					t.Fatalf("%s (free): got (%v, %v), want (nil, nil)", tc.name, gotDirect, err)
				}
			})
		}
	})

	t.Run("https_proxy_long_hostnames_up_to_253_bytes_in_real_cfnetwork", func(t *testing.T) {
		host120 := strings.Repeat("a", 58) + "." + strings.Repeat("b", 57) + ".net" // 120 bytes
		host180 := strings.Repeat("a", 60) + "." + strings.Repeat("b", 60) + "." + strings.Repeat("c", 54) + ".test"
		host253 := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61)
		if len(host253) != 253 {
			t.Fatalf("expected 253-byte hostname, got %d", len(host253))
		}
		for _, h := range []string{host120, host180, host253} {
			script := fmt.Sprintf(`const FindProxyForURL = (u, host) => "HTTPS %s:8443; PROXY 127.0.0.1:8080";`, h)
			got, err := darwinEvalPACScript(script, "https://stream.example.test/live/1.m3u8")
			if err != nil {
				t.Fatalf("darwinEvalPACScript(len=%d) error: %v", len(h), err)
			}
			want := "https://" + h + ":8443"
			if fmtURL(got) != want {
				t.Fatalf("len=%d: got %q, want %q", len(h), fmtURL(got), want)
			}
		}
	})

	t.Run("file_pac_rejects_fifo_and_symlink_without_blocking", func(t *testing.T) {
		dir := t.TempDir()
		fifoPath := filepath.Join(dir, "hang.pac")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("Mkfifo failed: %v", err)
		}
		fifoURL := (&url.URL{Scheme: "file", Path: fifoPath}).String()

		start := time.Now()
		gotScript, ok := fetchDarwinPACScript(fifoURL, time.Now().Add(2*time.Second))
		elapsed := time.Since(start)
		if ok || gotScript != "" {
			t.Fatalf("fetchDarwinPACScript(FIFO) = (%q, %v), want (\"\", false)", gotScript, ok)
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("fetchDarwinPACScript(FIFO) blocked for %v, expected immediate rejection", elapsed)
		}

		// darwinEvalPACURL must also reject FIFO immediately without falling through to CFNetwork.
		start = time.Now()
		gotProxy, err := darwinEvalPACURL(fifoURL, "https://stream.example.test/live.m3u8")
		elapsed = time.Since(start)
		if err != nil || gotProxy != nil {
			t.Fatalf("darwinEvalPACURL(FIFO) = (%v, %v), want (nil, nil)", gotProxy, err)
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("darwinEvalPACURL(FIFO) blocked for %v, expected immediate rejection", elapsed)
		}

		// Symlink to a regular file must also be rejected (O_NOFOLLOW).
		realFile := filepath.Join(dir, "real.pac")
		if err := os.WriteFile(realFile, []byte(`function FindProxyForURL(u,h){return "PROXY 127.0.0.1:8888";}`), 0o600); err != nil {
			t.Fatal(err)
		}
		symPath := filepath.Join(dir, "link.pac")
		if err := os.Symlink(realFile, symPath); err != nil {
			t.Fatal(err)
		}
		symURL := (&url.URL{Scheme: "file", Path: symPath}).String()
		if s, ok := fetchDarwinPACScript(symURL, time.Now().Add(time.Second)); ok || s != "" {
			t.Fatalf("fetchDarwinPACScript(symlink) = (%q, %v), want rejected", s, ok)
		}
	})

	t.Run("settings_has_pac_detection_top_level_and_scoped", func(t *testing.T) {
		a := darwinCF()
		if a == nil {
			t.Fatal("darwinCF unavailable")
		}
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		pool, _, _ := purego.SyscallN(a.poolPush)
		defer purego.SyscallN(a.poolPop, pool)

		clsDict := objc.GetClass("NSMutableDictionary")
		clsNum := objc.GetClass("NSNumber")
		selDict := objc.RegisterName("dictionary")
		selSet := objc.RegisterName("setObject:forKey:")
		selNum := objc.RegisterName("numberWithLongLong:")

		// 1. Static HTTP proxy only -> hasPAC == false.
		dStatic := objc.ID(clsDict).Send(selDict)
		kHTTPEnable := a.stringCreate(0, "HTTPEnable", cfStringEncodingUTF8)
		defer a.release(kHTTPEnable)
		dStatic.Send(selSet, objc.ID(clsNum).Send(selNum, int64(1)), objc.ID(kHTTPEnable))
		dStatic.Send(selSet, objc.ID(clsNum).Send(selNum, int64(0)), objc.ID(a.keyPACEnable))
		if a.darwinSettingsHasPAC(uintptr(dStatic), 0) {
			t.Fatal("static proxy dict wrongly classified as hasPAC=true")
		}

		// 2. Top-level PAC enabled -> hasPAC == true.
		dPAC := objc.ID(clsDict).Send(selDict)
		dPAC.Send(selSet, objc.ID(clsNum).Send(selNum, int64(1)), objc.ID(a.keyPACEnable))
		if !a.darwinSettingsHasPAC(uintptr(dPAC), 0) {
			t.Fatal("top-level ProxyAutoConfigEnable=1 not detected as hasPAC=true")
		}

		// 3. __SCOPED__ interface with PAC JS -> hasPAC == true.
		dInner := objc.ID(clsDict).Send(selDict)
		jsVal := a.stringCreate(0, `function FindProxyForURL(u,h){return "DIRECT";}`, cfStringEncodingUTF8)
		defer a.release(jsVal)
		dInner.Send(selSet, objc.ID(jsVal), objc.ID(a.keyPACJS))
		dScoped := objc.ID(clsDict).Send(selDict)
		ifKey := a.stringCreate(0, "utun0", cfStringEncodingUTF8)
		defer a.release(ifKey)
		dScoped.Send(selSet, dInner, objc.ID(ifKey))
		dOuter := objc.ID(clsDict).Send(selDict)
		dOuter.Send(selSet, dScoped, objc.ID(a.keyScoped))
		if !a.darwinSettingsHasPAC(uintptr(dOuter), 0) {
			t.Fatal("__SCOPED__ PAC JS not detected as hasPAC=true")
		}
	})
}

func TestDarwinProxyInvalidatedSettingsGenIsolation(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	c := newDarwinProxyCache(10*time.Second, 8, func() time.Time { return now }, nil)
	oldProxy, _ := url.Parse("http://old-proxy.invalid:8080")
	newProxy, _ := url.Parse("http://new-proxy.invalid:8080")

	// Store under settingsGen=1.
	_, hit, gen, ts, seq := c.beginLookupForSettings("https://cdn.example.com", 1)
	if hit {
		t.Fatal("expected initial cache miss")
	}
	if !c.storeForSettings("https://cdn.example.com", oldProxy, gen, ts, seq, 1, nil, func() uint64 { return 1 }) {
		t.Fatal("expected store under settingsGen=1 to succeed")
	}
	// Hit under matching settingsGen=1 succeeds.
	got, hit := c.lookupHitOnlyBytes([]byte("https://cdn.example.com"), 1)
	if !hit || got == nil || got.String() != oldProxy.String() {
		t.Fatalf("expected hit under settingsGen=1, got (%v, %v)", got, hit)
	}
	// Generation 0 MUST NOT match a non-zero settingsGen entry in either lookup path.
	if got0, hit0 := c.lookupHitOnlyBytes([]byte("https://cdn.example.com"), 0); hit0 {
		t.Fatalf("settingsGen=0 wrongly matched settingsGen=1 entry in lookupHitOnlyBytes: %v", got0)
	}
	if _, hit0, _, _, _ := c.beginLookupForSettings("https://cdn.example.com", 0); hit0 {
		t.Fatal("settingsGen=0 wrongly matched settingsGen=1 entry in beginLookupForSettings")
	}
	// Store must reject when settingsGen advances before proxyCache.invalidate() runs.
	_, hit2, gen2, ts2, seq2 := c.beginLookupForSettings("https://cdn.example.com", 2)
	if hit2 {
		t.Fatal("beginLookupForSettings must miss on settingsGen mismatch")
	}
	if c.storeForSettings("https://cdn.example.com", oldProxy, gen2, ts2, seq2, 2, nil, func() uint64 { return 3 }) {
		t.Fatal("storeForSettings accepted stale write after settingsGen advanced before invalidate")
	}
	if !c.storeForSettings("https://cdn.example.com", newProxy, gen2, ts2, seq2, 2, nil, func() uint64 { return 2 }) {
		t.Fatal("expected store under settingsGen=2 to succeed")
	}
	got4, hit4 := c.lookupHitOnlyBytes([]byte("https://cdn.example.com"), 2)
	if !hit4 || got4 == nil || got4.String() != newProxy.String() {
		t.Fatalf("expected newProxy under settingsGen=2, got (%v, %v)", got4, hit4)
	}
	// Real darwinSystemSettingsGen must never start at 0.
	if currentDarwinSettingsGen() == 0 {
		t.Fatal("currentDarwinSettingsGen must be initialized non-zero")
	}

	// Verify darwinSettingsGenMatches detects InvalidateSystemProxyCaches().
	darwinSystemSettingsCache.mu.Lock()
	g0 := darwinSystemSettingsCache.gen
	darwinSystemSettingsCache.mu.Unlock()
	if !darwinSettingsGenMatches(g0) {
		t.Fatal("expected matching settings gen before invalidation")
	}
	InvalidateSystemProxyCaches()
	if darwinSettingsGenMatches(g0) {
		t.Fatal("expected settings gen mismatch after InvalidateSystemProxyCaches")
	}
}
