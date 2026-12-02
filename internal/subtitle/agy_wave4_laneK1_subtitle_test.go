package subtitle

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWave4LaneK1FallbackSweepDoesNotPoisonFreshInstall reproduces the race
// where a fallback tombstone sweep (rename to a private reap path failed) would
// drop asrDirMu to delete the model in place. A second process can vacate the
// live path and install a fresh model while that removal runs. The sweep must
// never delete a live path: it keeps the tombstone and defers to a future
// sweep, so the fresh install always survives.
func TestWave4LaneK1FallbackSweepDoesNotPoisonFreshInstall(t *testing.T) {
	dir := t.TempDir()
	model := builtinModel(t, "mandarin")
	cand := modelFixture(t, dir, model.directory, "tokens.txt", "model.int8.onnx")
	if err := writeTombstoneFile(filepath.Join(cand, asrDeletePendingMarker)); err != nil {
		t.Fatal(err)
	}
	weight := filepath.Join(cand, "model.int8.onnx")

	oldRename := asrRenameFn
	t.Cleanup(func() {
		asrRenameFn = oldRename
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(cand))
		delete(asrActiveTempPaths, canonicalPath(cand))
		asrDirMu.Unlock()
	})
	// Force the slow path: vacating the tombstoned directory must fail.
	asrRenameFn = func(string, string) error { return errors.New("rename locked") }

	CleanupStaleASRTempDirs(dir)

	// The fallback must leave the live path and every child in place: no
	// recursive deletion may run against it outside asrDirMu.
	if !isRegularFileLstat(filepath.Join(cand, asrDeletePendingMarker)) {
		t.Fatal("fallback sweep stripped the tombstone instead of deferring")
	}
	if !regularModelFile(weight) {
		t.Fatal("fallback sweep deleted children of the live model path")
	}
	asrDirMu.RLock()
	deferred := asrDeferredCleanup[canonicalPath(cand)]
	active := asrActiveTempPaths[canonicalPath(cand)]
	asrDirMu.RUnlock()
	if !deferred {
		t.Fatal("fallback sweep did not defer the tombstoned path for retry")
	}
	if active != 0 {
		t.Fatalf("fallback sweep leaked an active temp count: %d", active)
	}

	// Another process now vacates the tombstoned directory and installs a
	// fresh model at the exact same live path. Any in-flight sweep work left
	// over from the failed fallback must not delete it.
	if err := os.RemoveAll(cand); err != nil {
		t.Fatal(err)
	}
	modelFixture(t, dir, model.directory, "tokens.txt", "model.int8.onnx")
	fresh := filepath.Join(cand, "model.int8.onnx")

	CleanupStaleASRTempDirs(dir)

	if !regularModelFile(fresh) {
		t.Fatal("a later sweep wiped the fresh install")
	}
	asrDirMu.RLock()
	deferred = asrDeferredCleanup[canonicalPath(cand)]
	asrDirMu.RUnlock()
	if deferred {
		t.Fatal("fresh install was poisoned by deferred cleanup")
	}
	if spec := findModelSpec(t, BuiltinASRModelsIn(dir), model.id); !spec.Installed || spec.LocalPath == "" {
		t.Fatalf("fresh install reported as uninstalled: %+v", spec)
	}
}

// TestWave4LaneK1UnlockedSweepRefusesUnmarkedDirectory covers the wipe race:
// a fallback sweep must not queue the tombstoned live path for unlocked
// removal, and a fresh occupant that replaced it must never be deleted.
func TestWave4LaneK1UnlockedSweepRefusesUnmarkedDirectory(t *testing.T) {
	dir := t.TempDir()
	cand := modelFixture(t, dir, "sweep-race-model", "tokens.txt", "model.onnx")
	if err := writeTombstoneFile(filepath.Join(cand, asrDeletePendingMarker)); err != nil {
		t.Fatal(err)
	}

	oldRename := asrRenameFn
	t.Cleanup(func() {
		asrRenameFn = oldRename
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(cand))
		delete(asrActiveTempPaths, canonicalPath(cand))
		asrDirMu.Unlock()
	})
	asrRenameFn = func(string, string) error { return errors.New("rename locked") }

	asrDirMu.Lock()
	plan := collectStaleASRTempDirsLocked(dir, false)
	asrDirMu.Unlock()
	if len(plan.tombstoned) != 0 {
		t.Fatalf("fallback plan queued %d live paths for unlocked removal, want 0", len(plan.tombstoned))
	}
	if len(plan.reap) != 0 {
		t.Fatalf("fallback plan queued %d reap paths, want 0", len(plan.reap))
	}

	// Simulate the fresh install: the tombstone is gone and new files exist.
	if err := os.Remove(filepath.Join(cand, asrDeletePendingMarker)); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(cand, "fresh-model.onnx")
	if err := os.WriteFile(fresh, bytes.Repeat([]byte("f"), 1024), 0o600); err != nil {
		t.Fatal(err)
	}

	plan.run()

	if _, statErr := os.Stat(fresh); statErr != nil {
		t.Fatalf("unlocked sweep wiped a fresh install: %v", statErr)
	}
	// A later catalog poll notices the tombstone is gone and must drop the
	// stale deferred bookkeeping instead of hiding the fresh install.
	CleanupStaleASRTempDirs(dir)
	if _, statErr := os.Stat(fresh); statErr != nil {
		t.Fatalf("later sweep wiped a fresh install: %v", statErr)
	}
	asrDirMu.RLock()
	deferred := asrDeferredCleanup[canonicalPath(cand)]
	active := asrActiveTempPaths[canonicalPath(cand)]
	asrDirMu.RUnlock()
	if deferred {
		t.Fatal("fresh install was marked as deferred cleanup")
	}
	if active != 0 {
		t.Fatalf("sweep leaked an active temp count: %d", active)
	}
}

func TestWave4LaneK1RemoveTombstonedDirRequiresMarker(t *testing.T) {
	dir := t.TempDir()
	unmarked := modelFixture(t, dir, "unmarked-model", "model.onnx")
	if err := removeTombstonedDirIfMarked(unmarked); !errors.Is(err, errASRTombstoneMissing) {
		t.Fatalf("unmarked removal = %v, want errASRTombstoneMissing", err)
	}
	if _, statErr := os.Stat(filepath.Join(unmarked, "model.onnx")); statErr != nil {
		t.Fatalf("unmarked directory was modified: %v", statErr)
	}

	marked := modelFixture(t, dir, "marked-model", "model.onnx")
	if err := writeTombstoneFile(filepath.Join(marked, asrDeletePendingMarker)); err != nil {
		t.Fatal(err)
	}
	if err := removeTombstonedDirIfMarked(marked); err != nil {
		t.Fatalf("marked removal: %v", err)
	}
	if _, statErr := os.Stat(marked); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("marked directory still exists: %v", statErr)
	}

	// A failed child removal must keep the tombstone so the next sweep retries
	// instead of silently leaving a half-deleted model behind.
	stuck := modelFixture(t, dir, "stuck-model", "model.onnx")
	if err := writeTombstoneFile(filepath.Join(stuck, asrDeletePendingMarker)); err != nil {
		t.Fatal(err)
	}
	oldRemoveAll := asrRemoveAllFn
	t.Cleanup(func() { asrRemoveAllFn = oldRemoveAll })
	asrRemoveAllFn = func(string) error { return errors.New("file locked") }
	if err := removeTombstonedDir(stuck); err == nil {
		t.Fatal("removeTombstonedDir succeeded despite a locked child")
	}
	if !isRegularFileLstat(filepath.Join(stuck, asrDeletePendingMarker)) {
		t.Fatal("failed removal stripped the tombstone before its children")
	}
}

func TestWave4LaneK1PublishClearsStaleTombstoneBookkeeping(t *testing.T) {
	dir := t.TempDir()
	model := builtinModel(t, "mandarin")
	stage := t.TempDir()
	modelFixture(t, stage, model.directory, "tokens.txt", "model.int8.onnx")
	entries, err := os.ReadDir(stage)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, model.directory)
	asrDirMu.Lock()
	asrDeferredCleanup[canonicalPath(dst)] = true
	asrDirMu.Unlock()
	t.Cleanup(func() {
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(dst))
		delete(asrActiveTempPaths, canonicalPath(dst))
		asrDirMu.Unlock()
	})

	if err := publishASRStage(dir, stage, entries); err != nil {
		t.Fatalf("publishASRStage: %v", err)
	}
	asrDirMu.RLock()
	deferred := asrDeferredCleanup[canonicalPath(dst)]
	asrDirMu.RUnlock()
	if deferred {
		t.Fatal("direct directory install left stale deferred cleanup")
	}
	if spec := findModelSpec(t, BuiltinASRModelsIn(dir), model.id); !spec.Installed {
		t.Fatalf("installed directory model reported as uninstalled: %+v", spec)
	}

	// Flat Whisper weights take the direct-rename branch too, and their
	// sidecar tombstone must not survive the fresh install.
	flatStage := t.TempDir()
	const weight = "ggml-english.bin"
	if err := os.WriteFile(filepath.Join(flatStage, weight), bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	flatEntries, err := os.ReadDir(flatStage)
	if err != nil {
		t.Fatal(err)
	}
	flatDst := filepath.Join(dir, weight)
	sidecar := flatDst + asrDeletePendingMarker
	if err := writeTombstoneFile(sidecar); err != nil {
		t.Fatal(err)
	}
	asrDirMu.Lock()
	asrDeferredCleanup[canonicalPath(flatDst)] = true
	asrDirMu.Unlock()
	t.Cleanup(func() {
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(flatDst))
		delete(asrActiveTempPaths, canonicalPath(flatDst))
		asrDirMu.Unlock()
	})

	if err := publishASRStage(dir, flatStage, flatEntries); err != nil {
		t.Fatalf("publishASRStage(flat weight): %v", err)
	}
	if isRegularFileLstat(sidecar) {
		t.Fatal("stale sidecar tombstone survived a fresh weight install")
	}
	asrDirMu.RLock()
	flatDeferred := asrDeferredCleanup[canonicalPath(flatDst)]
	asrDirMu.RUnlock()
	if flatDeferred {
		t.Fatal("direct weight install left stale deferred cleanup")
	}
	if spec := findModelSpec(t, BuiltinASRModelsIn(dir), "english"); !spec.Installed {
		t.Fatalf("installed weight model reported as uninstalled: %+v", spec)
	}
}

func TestWave4LaneK1ASRDownloadRejectsSingleLabelHosts(t *testing.T) {
	for _, raw := range []string{
		"https://intranet/model.tar.bz2",
		"https://redis/model.tar.bz2",
		"https://nas/model.tar.bz2",
	} {
		if err := checkASRDownloadURL(raw); !errors.Is(err, asrDownloadRestrictedError) {
			t.Errorf("checkASRDownloadURL(%q) = %v, want asrDownloadRestrictedError", raw, err)
		}
	}
	for _, raw := range []string{
		"https://models.example.test/model.tar.bz2",
		"https://localhost/model.tar.bz2",
		"http://127.0.0.1:8080/model.tar.bz2",
		"http://[::1]:8080/model.tar.bz2",
	} {
		if err := checkASRDownloadURL(raw); err != nil {
			t.Errorf("checkASRDownloadURL(%q) = %v, want nil", raw, err)
		}
	}

	for _, tc := range []struct {
		host       string
		restricted bool
	}{
		{"intranet", true},
		{"redis", true},
		{"models.example.test", false},
		{"127.0.0.1", true},
		{"::1", true},
		{`evil\.example`, true}, // unnormalizable, fail closed
		{"", false},
	} {
		if got := isRestrictedASRDownloadHost(tc.host); got != tc.restricted {
			t.Errorf("isRestrictedASRDownloadHost(%q) = %v, want %v", tc.host, got, tc.restricted)
		}
	}
}

func TestWave4LaneK1ASRDownloadBlocksSingleLabelRedirect(t *testing.T) {
	const initial = "https://models.example.test/model.tar.bz2"
	for _, target := range []string{
		"https://intranet/model.tar.bz2",
		"https://redis/model.tar.bz2",
	} {
		t.Run(target, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: asrModelTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {target}},
					Body:       http.NoBody,
					Request:    req,
				}, nil
			})}
			clientForURL, cleanup, err := asrDownloadClient(client)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			initialURL, err := url.Parse(initial)
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, initial, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := clientForURL(initialURL).Do(req)
			if err == nil {
				resp.Body.Close()
				t.Fatalf("redirect to %q was followed", target)
			}
			if !errors.Is(err, asrDownloadRestrictedError) {
				t.Fatalf("redirect to %q = %v, want asrDownloadRestrictedError", target, err)
			}
			if calls != 1 {
				t.Fatalf("redirect to %q made %d requests, want no second request", target, calls)
			}
		})
	}
}

func TestWave4LaneK1ASRDownloadStripsCredentialsAcrossSubdomainRedirect(t *testing.T) {
	const (
		initial  = "https://reader:secret@models.example.test/model.tar.bz2"
		redirect = "https://cdn.models.example.test/model.tar.bz2"
	)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(&url.URL{Scheme: "https", Host: "models.example.test", Path: "/"}, []*http.Cookie{
		{Name: "session", Value: "jar-cookie", Path: "/"},
	})

	type captured struct {
		authorization string
		cookie        string
		user          string
	}
	var requests []captured
	client := &http.Client{
		Jar: jar,
		Transport: asrModelTestTransport(func(req *http.Request) (*http.Response, error) {
			user := ""
			if req.URL.User != nil {
				user = req.URL.User.String()
			}
			requests = append(requests, captured{
				authorization: req.Header.Get("Authorization"),
				cookie:        req.Header.Get("Cookie"),
				user:          user,
			})
			if len(requests) == 1 {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {redirect}},
					Body:       http.NoBody,
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("ok")),
				Request:    req,
			}, nil
		}),
	}
	clientForURL, cleanup, err := asrDownloadClient(client)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	initialURL, err := url.Parse(initial)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, initial, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer top-secret")
	req.Header.Set("Cookie", "manual=1")

	resp, err := clientForURL(initialURL).Do(req)
	if err != nil {
		t.Fatalf("download across a subdomain redirect: %v", err)
	}
	resp.Body.Close()

	if len(requests) != 2 {
		t.Fatalf("redirect chain made %d requests, want 2", len(requests))
	}
	if requests[0].authorization == "" {
		t.Fatal("initial request did not carry its Authorization header")
	}
	second := requests[1]
	if second.authorization != "" || second.cookie != "" || second.user != "" {
		t.Fatalf("cross-origin redirect leaked credentials: %+v", second)
	}
}

func TestWave4LaneK1FFmpegMediaInputRequiresAuthority(t *testing.T) {
	for _, input := range []string{
		"http:169.254.169.254/live.m3u8",
		"https:example.test/live.m3u8",
		"HTTP:example.test/live.m3u8",
		"rtsp:example.test/live\r\n",
		"udp:239.0.0.1:5004\n",
		"http:///live.m3u8",
	} {
		if err := validateFFmpegMediaInput(input); err == nil {
			t.Errorf("validateFFmpegMediaInput(%q) = nil, want a rejection", input)
		}
		if got, err := validatedFFmpegMediaInput(input); err == nil {
			t.Errorf("validatedFFmpegMediaInput(%q) = %q, want a rejection", input, got)
		}
	}
	for _, input := range []string{
		"https://example.test/live.m3u8",
		"rtsp://example.test/live",
		"udp://@239.255.0.1:5004",
		"file:/tmp/movie.mkv",
		"/tmp/a:b.mkv",
	} {
		if err := validateFFmpegMediaInput(input); err != nil {
			t.Errorf("validateFFmpegMediaInput(%q) = %v, want nil", input, err)
		}
		if got, err := validatedFFmpegMediaInput(input); err != nil || got == "" {
			t.Errorf("validatedFFmpegMediaInput(%q) = %q, %v", input, got, err)
		}
	}
}
