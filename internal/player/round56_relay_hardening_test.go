package player

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func init() {
	// Helper mode for testing stdin-EOF graceful shutdown without SIGKILL.
	if len(os.Args) == 2 && os.Args[1] == "--r56-stdin-eof-helper" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	// Helper mode that ignores stdin EOF so grace-period timeout kill is exercised.
	if len(os.Args) == 2 && os.Args[1] == "--r56-ignore-eof-helper" {
		time.Sleep(5 * time.Second)
		os.Exit(0)
	}
	// Helper mode that exits immediately on its own to test unexpected-exit FD cleanup.
	if len(os.Args) == 2 && os.Args[1] == "--r56-quick-exit-helper" {
		os.Exit(0)
	}
}

// Item 1 [P1]: AcquireSleepLock observes platform init() starter lazily instead of capturing nil.
func TestRound56HardeningAcquireSleepLockUsesPlatformInitStarter(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		if sleepHolderStarter == nil {
			t.Fatalf("sleepHolderStarter is nil on %s; platform init() did not register it", runtime.GOOS)
		}
	}

	// Verify calling public AcquireSleepLock() invokes the real platform init() starter
	// (without replacing sleepHolderStarter) on darwin/linux by intercepting spawn/lookpath.
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		var spawned [][]string
		r56Swap(t, &externalLookPath, func(name string) (string, error) {
			switch name {
			case "caffeinate":
				return "/usr/bin/caffeinate", nil
			case "systemd-inhibit":
				return "/usr/bin/systemd-inhibit", nil
			case "cat":
				return "/usr/bin/cat", nil
			default:
				return "", exec.ErrNotFound
			}
		})
		r56Swap(t, &sleepSpawn, func(cmd *exec.Cmd) error {
			spawned = append(spawned, append([]string(nil), cmd.Args...))
			return nil
		})
		lock, err := AcquireSleepLock()
		if err != nil {
			t.Fatalf("AcquireSleepLock() error: %v", err)
		}
		if lock == nil {
			t.Fatal("AcquireSleepLock() returned nil lock")
		}
		lock.Release()
		if len(spawned) != 1 {
			t.Fatalf("AcquireSleepLock() spawned %d helpers (%v), want 1 (defaultSleepPreventer must resolve sleepHolderStarter lazily)", len(spawned), spawned)
		}
	}

	// Also verify swapping sleepHolderStarter after package init is observed by AcquireSleepLock().
	log := &r56StartLog{}
	r56Swap(t, &sleepHolderStarter, log.start)
	lock, err := AcquireSleepLock()
	if err != nil {
		t.Fatalf("AcquireSleepLock() with swapped starter: %v", err)
	}
	if len(log.all()) != 1 {
		t.Fatalf("started %d holders, want 1", len(log.all()))
	}
	lock.Release()
	if stops := r56Stops(log.all()); len(stops) != 1 || stops[0] != 1 {
		t.Fatalf("stops = %v, want [1]", stops)
	}
}

// Item 2 [P1]: All remote & deep-link schemes classified consistently; macOS open errors never leak credentials.
func TestRound56HardeningExternalRemoteSchemesAndFixedErrorDiagnostic(t *testing.T) {
	remoteSchemes := []string{
		"http://user:s3cr3t@ex.com/live.m3u8?token=tok123",
		"https://user:s3cr3t@ex.com/live.m3u8?token=tok123",
		"rtsp://user:s3cr3t@ex.com:554/stream?auth=tok123",
		"rtsps://user:s3cr3t@ex.com:322/stream?auth=tok123",
		"rtmp://user:s3cr3t@ex.com/live/key?sig=tok123",
		"rtmps://user:s3cr3t@ex.com/live/key?sig=tok123",
		"rtp://239.0.0.1:5004",
		"udp://@239.0.0.1:1234",
		"mms://user:s3cr3t@ex.com/ch1",
		"mmsh://user:s3cr3t@ex.com/ch1",
		"mmst://user:s3cr3t@ex.com/ch1",
		"srt://ingest.ex.com:9000?passphrase=s3cr3t&streamid=tok123",
		"iina://weblink?url=" + url.QueryEscape("https://user:s3cr3t@ex.com/live.m3u8?token=tok123"),
		"vlc://rtsps://user:s3cr3t@ex.com:322/stream?token=tok123",
	}

	exitErr := errors.New("exit status 1")
	for _, raw := range remoteSchemes {
		if !isRemoteTarget(raw) || isLocalTarget(raw) {
			t.Errorf("isRemoteTarget(%q) = false, want true", raw)
		}
		target, isLocal, err := prepareExternalTarget(raw, "darwin")
		if err != nil || isLocal || target != raw {
			t.Errorf("prepareExternalTarget(%q) = (%q, %v, %v), want (%q, false, nil)", raw, target, isLocal, err, raw)
		}

		// Verify macOS open runner NEVER echoes raw stdout/stderr for any remote/deep-link scheme.
		r56Swap(t, &externalExecOutput, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte("LSOpenURLsWithRole() failed for " + raw + " encoded=" + url.QueryEscape(raw) + "\n"), exitErr
		})
		runErr := externalCommandRunner("open", "-a", "/Applications/IINA.app", raw)
		if !errors.Is(runErr, exitErr) {
			t.Errorf("open(%q) err = %v, want wrapped exitErr", raw, runErr)
		}
		if !strings.Contains(runErr.Error(), "<流地址>") {
			t.Errorf("open(%q) err = %q, want <流地址>", raw, runErr.Error())
		}
		for _, secret := range []string{"s3cr3t", "tok123", "ex.com", "239.0.0.1", "LSOpenURLsWithRole", "weblink"} {
			if strings.Contains(runErr.Error(), secret) {
				t.Errorf("open(%q) error leaked %q: %q", raw, secret, runErr.Error())
			}
		}

		// Defense-in-depth: scrubStreamSecrets must also redact raw & query-escaped forms.
		scrubbed := scrubStreamSecrets("failed: "+raw+" and "+url.QueryEscape(raw), raw)
		for _, secret := range []string{"s3cr3t", "tok123"} {
			if strings.Contains(scrubbed, secret) {
				t.Errorf("scrubStreamSecrets(%q) leaked %q: %q", raw, secret, scrubbed)
			}
		}
	}

	// Verify macOS IINA deep-link fallback error path end-to-end never leaks encoded credentials.
	secretURL := "rtsps://alice:TopSecret99@stream.example.net:322/ch/tok98765"
	r56Swap(t, &externalGOOS, "darwin")
	r56Swap(t, &externalStat, func(string) (os.FileInfo, error) { return nil, os.ErrNotExist })
	r56Swap(t, &externalUserHomeDir, func() (string, error) { return "/Users/tester", nil })
	r56Swap(t, &externalExecOutput, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		return []byte("open failed: " + strings.Join(args, " ")), exitErr
	})
	err := LaunchExternalPlayer(ExternalIINA, secretURL)
	if err == nil || !errors.Is(err, exitErr) || !strings.Contains(err.Error(), "<流地址>") {
		t.Fatalf("LaunchExternalPlayer(IINA, rtsps) = %v, want fixed <流地址> error", err)
	}
	for _, secret := range []string{"TopSecret99", "tok98765", "stream.example.net", "url="} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("IINA deep-link failure leaked %q: %v", secret, err)
		}
	}
}

// Item 3 [P1]: Cookie 4,096-byte budget includes Name+Value+Path+Domain and clones retained strings.
func TestRound56HardeningCookieBudgetIncludesPathDomainAndClonesStrings(t *testing.T) {
	jar := newOriginScopedCookieJar()
	u := r56URL(t, "https://sub.example.com/a")

	// Huge Path pushes total over 4096 bytes -> must be rejected.
	hugePath := "/" + strings.Repeat("p", cookieJarMaxCookieBytes)
	jar.SetCookies(u, []*http.Cookie{{Name: "a", Value: "1", Path: hugePath}})
	if got := jar.Cookies(u); len(got) != 0 {
		t.Fatalf("huge-path cookie was accepted: %v", got)
	}

	// Exact boundary: len(name) + len(value) + len(path) + len(domain) == 4096 accepted, 4097 rejected.
	name := "sid"
	path := "/live"
	domain := "example.com"
	maxValLen := cookieJarMaxCookieBytes - len(name) - len(path) - len(domain)
	jar.SetCookies(u, []*http.Cookie{
		{Name: name, Value: strings.Repeat("v", maxValLen), Path: path, Domain: "." + domain},
		{Name: "over", Value: strings.Repeat("v", cookieJarMaxCookieBytes-len("over")-len(path)-len(domain)+1), Path: path, Domain: domain},
	})
	got := jar.Cookies(r56URL(t, "https://sub.example.com/live/ch1"))
	if len(got) != 1 || got[0].Name != name {
		t.Fatalf("boundary cookies = %v, want only %q", got, name)
	}

	// Verify strings.Clone detaches stored Name/Value/Path from a large parent backing buffer.
	backing := strings.Repeat("Z", 64*1024)
	bigBuf := "tok" + "val" + "/clone" + backing
	subName := bigBuf[0:3]
	subVal := bigBuf[3:6]
	subPath := bigBuf[6:12]

	jar2 := newOriginScopedCookieJar()
	u2 := r56URL(t, "https://clone.example.com/clone/play")
	jar2.SetCookies(u2, []*http.Cookie{{Name: subName, Value: subVal, Path: subPath}})

	jar2.mu.RLock()
	stored := jar2.origins["https://clone.example.com:443"]
	jar2.mu.RUnlock()
	if len(stored) != 1 {
		t.Fatalf("stored len = %d, want 1", len(stored))
	}
	basePtr := uintptr(unsafe.Pointer(unsafe.StringData(bigBuf)))
	baseEnd := basePtr + uintptr(len(bigBuf))
	for label, s := range map[string]string{
		"name":  stored[0].name,
		"value": stored[0].value,
		"path":  stored[0].path,
	} {
		p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		if p >= basePtr && p < baseEnd {
			t.Errorf("stored %s still aliases the parent 64KB backing string (not cloned)", label)
		}
	}
}

// Items 4 & 5 [P2]: StdinPipe closes cleanly on release and unexpected exit, and grace period avoids SIGKILL/orphans.
func TestRound56HardeningGracefulProcessSleepHolderPipeAndGrace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix stdin-pipe helper test")
	}
	self := r56SelfPath(t)

	t.Run("exits cleanly on stdin EOF within grace period without SIGKILL", func(t *testing.T) {
		cmd := exec.Command(self, "--r56-stdin-eof-helper")
		pipe, err := cmd.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe: %v", err)
		}
		var closeOnce sync.Once
		closeStdin := func() { closeOnce.Do(func() { _ = pipe.Close() }) }
		if err := cmd.Start(); err != nil {
			closeStdin()
			t.Fatalf("Start: %v", err)
		}
		var killed atomic.Int32
		h := newGracefulProcessSleepHolder(cmd, closeStdin, closeStdin, 2*time.Second, func() {
			killed.Add(1)
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		})
		h.stop()
		if killed.Load() != 0 {
			t.Fatalf("kill hook fired %d times; helper should have exited cleanly on stdin EOF within grace period", killed.Load())
		}
		if _, err := pipe.Write([]byte("x")); err == nil {
			t.Fatal("stdin pipe still writable after stop()")
		}
	})

	t.Run("kills only after grace period expires on stuck helper", func(t *testing.T) {
		cmd := exec.Command(self, "--r56-ignore-eof-helper")
		pipe, err := cmd.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe: %v", err)
		}
		var closeOnce sync.Once
		closeStdin := func() { closeOnce.Do(func() { _ = pipe.Close() }) }
		if err := cmd.Start(); err != nil {
			closeStdin()
			t.Fatalf("Start: %v", err)
		}
		var killed atomic.Int32
		start := time.Now()
		h := newGracefulProcessSleepHolder(cmd, closeStdin, closeStdin, 80*time.Millisecond, func() {
			killed.Add(1)
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		})
		h.stop()
		elapsed := time.Since(start)
		if killed.Load() != 1 {
			t.Fatalf("kill hook fired %d times, want 1", killed.Load())
		}
		if elapsed < 60*time.Millisecond || elapsed > 3*time.Second {
			t.Fatalf("stop elapsed = %v, want ~80ms grace before kill", elapsed)
		}
	})

	t.Run("unexpected helper exit closes stdin pipe without stop() being called", func(t *testing.T) {
		cmd := exec.Command(self, "--r56-quick-exit-helper")
		pipe, err := cmd.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe: %v", err)
		}
		var closeCount atomic.Int32
		var closeOnce sync.Once
		closeStdin := func() {
			closeOnce.Do(func() {
				closeCount.Add(1)
				_ = pipe.Close()
			})
		}
		if err := cmd.Start(); err != nil {
			closeStdin()
			t.Fatalf("Start: %v", err)
		}
		h := newGracefulProcessSleepHolder(cmd, closeStdin, closeStdin, 500*time.Millisecond, nil)
		select {
		case <-h.done():
		case <-time.After(5 * time.Second):
			t.Fatal("quick-exit helper never signaled done()")
		}
		if closeCount.Load() != 1 {
			t.Fatalf("stdin cleanup ran %d times on unexpected exit, want 1", closeCount.Load())
		}
		if _, err := pipe.Write([]byte("x")); err == nil {
			t.Fatal("stdin pipe still writable after unexpected helper exit")
		}
	})
}

// Item 6 [P2]: Composite and periodic desktop idle inhibitors clean up properly.
func TestRound56HardeningCompositeAndPeriodicSleepHolder(t *testing.T) {
	t.Run("composite stops companions on explicit stop", func(t *testing.T) {
		primary := &r56FakeHolder{exited: make(chan struct{})}
		comp := &r56FakeHolder{exited: make(chan struct{})}
		c := newCompositeSleepHolder(primary, comp)
		c.stop()
		if primary.stops.Load() != 1 || comp.stops.Load() != 1 {
			t.Fatalf("stops primary=%d comp=%d, want 1 and 1", primary.stops.Load(), comp.stops.Load())
		}
		select {
		case <-c.done():
		default:
			t.Fatal("composite done() not closed after stop()")
		}
	})

	t.Run("composite tears down companions when primary dies unexpectedly", func(t *testing.T) {
		primary := &r56FakeHolder{exited: make(chan struct{})}
		comp := &r56FakeHolder{exited: make(chan struct{})}
		c := newCompositeSleepHolder(primary, comp)
		primary.die()
		select {
		case <-c.done():
		case <-time.After(2 * time.Second):
			t.Fatal("composite done() did not close after primary died")
		}
		if comp.stops.Load() != 1 {
			t.Fatalf("companion stopped %d times on primary crash, want 1", comp.stops.Load())
		}
	})

	t.Run("periodic holder ticks and stops cleanly", func(t *testing.T) {
		var ticks atomic.Int32
		h := newPeriodicSleepHolder(15*time.Millisecond, func(ctx context.Context) {
			ticks.Add(1)
		})
		deadline := time.Now().Add(2 * time.Second)
		for ticks.Load() < 2 {
			if time.Now().After(deadline) {
				t.Fatalf("periodic holder only ticked %d times", ticks.Load())
			}
			time.Sleep(5 * time.Millisecond)
		}
		h.stop()
		h.stop()
		select {
		case <-h.done():
		default:
			t.Fatal("periodic holder done() not closed after stop()")
		}
	})
}

// Item 8 [P2]: Explicit Acquire re-establishes dead holder; SleepLock value copy & zero value are safe.
func TestRound56HardeningSleepPreventerDeadHolderRecoveryAndLockSafety(t *testing.T) {
	t.Run("later Acquire re-establishes assertion after dead holder and fails if starter broken", func(t *testing.T) {
		p, log := r56Preventer(t)
		lock1, err := p.acquireLock()
		if err != nil {
			t.Fatalf("lock1: %v", err)
		}
		// Exhaust the automatic restart budget while lock1 is still held.
		seen := 0
		for log.awaitCount(seen+1, 300*time.Millisecond) {
			log.all()[seen].die()
			seen++
		}
		if seen != sleepMaxRestarts+1 {
			t.Fatalf("seen = %d, want %d", seen, sleepMaxRestarts+1)
		}

		// While starter is failing, a second Acquire MUST fail rather than share the dead assertion.
		boom := errors.New("inhibitor unavailable")
		log.setFail(boom)
		lock2, err := p.acquireLock()
		if !errors.Is(err, boom) || lock2 != nil {
			t.Fatalf("Acquire on dead assertion with failing starter = (%v, %v), want (nil, %v)", lock2, err, boom)
		}

		// Once starter recovers, a second Acquire MUST re-establish a live holder.
		log.setFail(nil)
		lock3, err := p.acquireLock()
		if err != nil || lock3 == nil {
			t.Fatalf("Acquire after starter recovery = (%v, %v)", lock3, err)
		}
		holders := log.all()
		if len(holders) != seen+1 {
			t.Fatalf("holders started = %d, want %d", len(holders), seen+1)
		}
		lock1.Release()
		if !p.Held() {
			t.Fatal("preventer dropped while lock3 still held")
		}
		lock3.Release()
		if p.Held() {
			t.Fatal("preventer still held after both locks released")
		}
		if holders[len(holders)-1].stops.Load() != 1 {
			t.Fatalf("recovered holder stops = %d, want 1", holders[len(holders)-1].stops.Load())
		}
	})

	t.Run("SleepLock value copy shares single-release guard and zero value is no-op", func(t *testing.T) {
		// Zero-value and pointer-to-zero-value must not panic.
		var zero SleepLock
		zero.Release()
		(&SleepLock{}).Release()

		p, log := r56Preventer(t)
		lock1, err := p.acquireLock()
		if err != nil {
			t.Fatal(err)
		}
		lock2, err := p.acquireLock()
		if err != nil {
			t.Fatal(err)
		}

		// Copy lock1 by value and release both original and copies concurrently.
		copyA := *lock1
		copyB := *lock1
		var wg sync.WaitGroup
		for _, l := range []*SleepLock{lock1, &copyA, &copyB} {
			l := l
			wg.Add(1)
			go func() {
				defer wg.Done()
				l.Release()
				l.Release()
			}()
		}
		wg.Wait()

		// lock2 MUST still hold its reference!
		if !p.Held() {
			t.Fatal("copy of SleepLock double-decremented refcount and stole lock2's hold")
		}
		if stops := r56Stops(log.all()); len(stops) != 1 || stops[0] != 0 {
			t.Fatalf("stops = %v, want [0] while lock2 is still held", stops)
		}
		lock2.Release()
		if p.Held() {
			t.Fatal("still held after lock2 released")
		}
	})
}

// Item 9 [P2]: Leading-dash paths keep relative spelling without filepath.Abs collapsing "..".
func TestRound56HardeningLeadingDashPreservesRelativeDotDot(t *testing.T) {
	cases := []struct {
		goos, in, want string
	}{
		{"darwin", "-symlink/../movie.mp4", "./-symlink/../movie.mp4"},
		{"linux", "-symlink/../movie.mp4", "./-symlink/../movie.mp4"},
		{"windows", "-symlink/../movie.mp4", `.\-symlink/../movie.mp4`},
	}
	for _, tc := range cases {
		got, isLocal, err := prepareExternalTarget(tc.in, tc.goos)
		if err != nil || !isLocal || got != tc.want {
			t.Errorf("prepareExternalTarget(%q, %q) = (%q, %v, %v), want (%q, true, nil)", tc.in, tc.goos, got, isLocal, err, tc.want)
		}
	}
}

// Item 10 [P2]: Leading/trailing control bytes are rejected before TrimSpace.
func TestRound56HardeningLeadingTrailingControlBytesRejected(t *testing.T) {
	badInputs := []string{
		"\nhttps://ex.com/live.m3u8",
		"https://ex.com/live.m3u8\r",
		"\thttps://ex.com/live.m3u8",
		"https://ex.com/live.m3u8\t",
		"\x00https://ex.com/live.m3u8",
		"rtsps://ex.com/live\x7f",
		"\x1fsrt://ex.com:9000",
		" \r\nhttps://ex.com/live.m3u8 ",
		"\n/tmp/movie.mp4",
		"/tmp/movie.mp4\r",
	}
	for _, raw := range badInputs {
		if target, _, err := prepareExternalTarget(raw, "darwin"); err == nil {
			t.Errorf("prepareExternalTarget(%q) unexpectedly accepted as %q", raw, target)
		}
	}
	// Ordinary surrounding spaces around a remote URL still trim cleanly.
	got, isLocal, err := prepareExternalTarget("   https://ex.com/live.m3u8   ", "darwin")
	if err != nil || isLocal || got != "https://ex.com/live.m3u8" {
		t.Fatalf("prepareExternalTarget(spaced remote) = (%q, %v, %v)", got, isLocal, err)
	}
}

// Item 11 [P2]: Equivalent numeric ports normalize to the same canonical origin & cookie bucket.
func TestRound56HardeningCanonicalOriginNormalizesNumericPorts(t *testing.T) {
	httpEquiv := []string{
		"http://example.com/a",
		"http://example.com:80/a",
		"http://example.com:080/a",
		"http://example.com:00080/a",
	}
	for _, raw := range httpEquiv {
		if got := canonicalOrigin(raw); got != "http://example.com:80" {
			t.Errorf("canonicalOrigin(%q) = %q, want http://example.com:80", raw, got)
		}
	}
	if got := canonicalOrigin("https://example.com:0443/a"); got != "https://example.com:443" {
		t.Errorf("canonicalOrigin(https :0443) = %q, want https://example.com:443", got)
	}
	if got := canonicalOrigin("http://example.com:008080/a"); got != "http://example.com:8080" {
		t.Errorf("canonicalOrigin(:008080) = %q, want http://example.com:8080", got)
	}
	if got := canonicalOrigin("http://example.com:99999/a"); got != "" {
		t.Errorf("canonicalOrigin(:99999) = %q, want empty", got)
	}

	jar := newOriginScopedCookieJar()
	jar.SetCookies(r56URL(t, "http://example.com:080/"), []*http.Cookie{{Name: "sid", Value: "1"}})
	if got := r56CookieNames(jar.Cookies(r56URL(t, "http://example.com/"))); got != "sid=1" {
		t.Errorf("cookie from :080 not shared with default port: %q", got)
	}
	jar.SetCookies(r56URL(t, "http://example.com:008080/"), []*http.Cookie{{Name: "alt", Value: "2"}})
	if got := r56CookieNames(jar.Cookies(r56URL(t, "http://example.com:8080/"))); got != "alt=2" {
		t.Errorf("cookie from :008080 not shared with :8080: %q", got)
	}
}

// Item 12 [P2]: Cookie default-path and path matching use u.EscapedPath() per RFC 6265 §5.1.4.
func TestRound56HardeningCookiePathUsesEscapedPath(t *testing.T) {
	jar := newOriginScopedCookieJar()
	jar.SetCookies(r56URL(t, "https://example.com/"), []*http.Cookie{{Name: "api", Value: "1", Path: "/api"}})

	// %2F must NOT be treated as a "/" path separator.
	if got := r56CookieNames(jar.Cookies(r56URL(t, "https://example.com/api%2Fv2"))); got != "" {
		t.Errorf("cookie for /api falsely matched /api%%2Fv2: %q", got)
	}
	if got := r56CookieNames(jar.Cookies(r56URL(t, "https://example.com/api/v2"))); got != "api=1" {
		t.Errorf("cookie for /api missed /api/v2: %q", got)
	}

	// Default path from /a/b%2Fc is /a (not /a/b), so it matches /a/other.
	jar2 := newOriginScopedCookieJar()
	jar2.SetCookies(r56URL(t, "https://example.com/a/b%2Fc"), []*http.Cookie{{Name: "def", Value: "1"}})
	if got := r56CookieNames(jar2.Cookies(r56URL(t, "https://example.com/a/other"))); got != "def=1" {
		t.Errorf("default path from /a/b%%2Fc did not resolve to /a: got %q for /a/other", got)
	}
}

// Item 13 [P2]: Expired origins are purged before evicting live origins, and removed tail slots are zeroed.
func TestRound56HardeningCookieJarPurgesExpiredBeforeEvictingLiveAndClearsTail(t *testing.T) {
	jar := newOriginScopedCookieJar()
	originURL := func(i int) *url.URL {
		return r56URL(t, "https://o"+strconv.Itoa(i)+".example.com/")
	}

	// Fill all 32 origin slots: origin 0 is oldest and LIVE; origin 15 will expire.
	for i := 0; i < cookieJarMaxOrigins; i++ {
		if i == 15 {
			jar.SetCookies(originURL(i), []*http.Cookie{{Name: "exp", Value: "stale", MaxAge: 3600}})
		} else {
			jar.SetCookies(originURL(i), []*http.Cookie{{Name: "live", Value: strconv.Itoa(i)}})
		}
	}
	// Back-date origin 15's cookie so it is expired.
	jar.mu.Lock()
	jar.origins["https://o15.example.com:443"][0].expiry = time.Now().Add(-time.Minute)
	jar.mu.Unlock()

	// Adding origin 32 MUST purge expired origin 15 rather than evicting live origin 0.
	jar.SetCookies(originURL(cookieJarMaxOrigins), []*http.Cookie{{Name: "live", Value: "new"}})
	if got := r56CookieNames(jar.Cookies(originURL(0))); got != "live=0" {
		t.Fatalf("live oldest origin 0 was evicted instead of expired origin 15: got %q", got)
	}
	if _, ok := jar.origins["https://o15.example.com:443"]; ok {
		t.Fatal("expired origin 15 was not purged")
	}

	// Verify backing-array tail slots are zeroed after deletion and eviction.
	jar2 := newOriginScopedCookieJar()
	u := r56URL(t, "https://tail.example.com/")
	jar2.SetCookies(u, []*http.Cookie{
		{Name: "a", Value: "secret-a"},
		{Name: "b", Value: "secret-b"},
		{Name: "c", Value: "secret-c"},
	})
	jar2.SetCookies(u, []*http.Cookie{{Name: "a", MaxAge: -1}})
	jar2.mu.RLock()
	slice := jar2.origins["https://tail.example.com:443"]
	fullCap := slice[:cap(slice)]
	tail := fullCap[len(slice):]
	jar2.mu.RUnlock()
	for i, sc := range tail {
		if sc.name != "" || sc.value != "" || sc.path != "" {
			t.Errorf("backing array tail slot %d not zeroed after delete: %+v", i, sc)
		}
	}
}

// Item 14 [P2]: Cookie replay preserves Quoted and large Max-Age does not overflow time.Duration.
func TestRound56HardeningCookieJarPreservesQuotedAndClampsLargeMaxAge(t *testing.T) {
	jar := newOriginScopedCookieJar()
	u := r56URL(t, "https://example.com/")
	jar.SetCookies(u, []*http.Cookie{
		{Name: "q", Value: "hello world", Quoted: true},
		{Name: "u", Value: "plain", Quoted: false},
		{Name: "huge", Value: "alive", MaxAge: math.MaxInt},
		{Name: "huge2", Value: "alive2", MaxAge: 999999999999},
	})
	got := jar.Cookies(u)
	byName := make(map[string]*http.Cookie, len(got))
	for _, c := range got {
		byName[c.Name] = c
	}
	if c := byName["q"]; c == nil || !c.Quoted || c.Value != "hello world" {
		t.Errorf("quoted cookie = %+v, want Quoted=true Value=%q", c, "hello world")
	}
	if c := byName["u"]; c == nil || c.Quoted {
		t.Errorf("unquoted cookie = %+v, want Quoted=false", c)
	}
	if c := byName["huge"]; c == nil || c.Value != "alive" {
		t.Errorf("MaxInt Max-Age cookie overflowed/expired: %+v", c)
	}
	if c := byName["huge2"]; c == nil || c.Value != "alive2" {
		t.Errorf("999999999999 Max-Age cookie overflowed/expired: %+v", c)
	}
}

// Item 15 [Audit R5 P2]: LAN RelayServer resolves LAN IPv4 dynamically per StartSession.
func TestRound56HardeningLANRelayResolvesIPDynamicallyPerSession(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2.0,\nseg.ts\n"))
	}))
	defer upstream.Close()

	var currentIP atomic.Value
	currentIP.Store("192.168.1.10")
	r56Swap(t, &relayLocalLANIPv4, func() string {
		return currentIP.Load().(string)
	})

	srv := NewRelayServer(true)
	defer srv.Close()

	ctx := context.Background()
	s1, err := srv.StartSession(ctx, StreamOptions{URL: upstream.URL + "/live.m3u8"})
	if err != nil {
		t.Fatalf("StartSession #1: %v", err)
	}
	defer s1.Stop()
	u1 := r56URL(t, s1.LocalURL)
	if u1.Hostname() != "192.168.1.10" {
		t.Fatalf("session 1 host = %q, want 192.168.1.10", u1.Hostname())
	}
	port1 := u1.Port()

	// Simulate Wi-Fi/DHCP IP change without restarting RelayServer.
	currentIP.Store("10.20.30.40")
	s2, err := srv.StartSession(ctx, StreamOptions{URL: upstream.URL + "/live.m3u8"})
	if err != nil {
		t.Fatalf("StartSession #2: %v", err)
	}
	defer s2.Stop()
	u2 := r56URL(t, s2.LocalURL)
	if u2.Hostname() != "10.20.30.40" || u2.Port() != port1 {
		t.Fatalf("session 2 = %q:%q, want 10.20.30.40:%s", u2.Hostname(), u2.Port(), port1)
	}

	// Simulate temporary offline drop: falls back to last valid LAN IP.
	currentIP.Store("127.0.0.1")
	s3, err := srv.StartSession(ctx, StreamOptions{URL: upstream.URL + "/live.m3u8"})
	if err != nil {
		t.Fatalf("StartSession #3: %v", err)
	}
	defer s3.Stop()
	u3 := r56URL(t, s3.LocalURL)
	if u3.Hostname() != "10.20.30.40" || u3.Port() != port1 {
		t.Fatalf("session 3 offline fallback = %q:%q, want last valid 10.20.30.40:%s", u3.Hostname(), u3.Port(), port1)
	}

	// Fresh LAN RelayServer starting offline falls back to 127.0.0.1, then upgrades once LAN returns.
	currentIP.Store("")
	srv2 := NewRelayServer(true)
	defer srv2.Close()
	s4, err := srv2.StartSession(ctx, StreamOptions{URL: upstream.URL + "/live.m3u8"})
	if err != nil {
		t.Fatalf("StartSession #4: %v", err)
	}
	defer s4.Stop()
	if h := r56URL(t, s4.LocalURL).Hostname(); h != "127.0.0.1" {
		t.Fatalf("offline startup host = %q, want 127.0.0.1", h)
	}
	currentIP.Store("172.16.0.9")
	s5, err := srv2.StartSession(ctx, StreamOptions{URL: upstream.URL + "/live.m3u8"})
	if err != nil {
		t.Fatalf("StartSession #5: %v", err)
	}
	defer s5.Stop()
	if h := r56URL(t, s5.LocalURL).Hostname(); h != "172.16.0.9" {
		t.Fatalf("recovered LAN host = %q, want 172.16.0.9", h)
	}
}

type r56TrackingRoundTripper struct {
	closed atomic.Int32
}

func (rt *r56TrackingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unused")
}

func (rt *r56TrackingRoundTripper) CloseIdleConnections() {
	rt.closed.Add(1)
}

// Item 16 [Audit R2/R P2]: Session.Stop() closes idle connections on primary s.client and s.blockingClient.
func TestRound56HardeningSessionStopClosesPrimaryClientIdleConnections(t *testing.T) {
	primaryRT := &r56TrackingRoundTripper{}
	blockingRT := &r56TrackingRoundTripper{}

	sess := &Session{
		ID:             "stop-idle-test",
		client:         &http.Client{Transport: primaryRT},
		blockingClient: &http.Client{Transport: blockingRT},
	}
	sess.Stop()
	sess.Stop() // idempotent

	if primaryRT.closed.Load() != 1 {
		t.Fatalf("primary s.client.CloseIdleConnections called %d times, want 1", primaryRT.closed.Load())
	}
	if blockingRT.closed.Load() != 1 {
		t.Fatalf("s.blockingClient.CloseIdleConnections called %d times, want 1", blockingRT.closed.Load())
	}

	// Same client pointer for both fields must only be closed once.
	sharedRT := &r56TrackingRoundTripper{}
	sharedClient := &http.Client{Transport: sharedRT}
	sess2 := &Session{
		ID:             "stop-idle-shared",
		client:         sharedClient,
		blockingClient: sharedClient,
	}
	sess2.Stop()
	if sharedRT.closed.Load() != 1 {
		t.Fatalf("shared client CloseIdleConnections called %d times, want 1", sharedRT.closed.Load())
	}

	// Nil clients must not panic.
	(&Session{ID: "stop-idle-nil"}).Stop()
}
