package subtitle

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestWave4LaneK1bFallbackTombstoneRetriesAfterRenameUnlocks covers the other
// half of the fallback policy: a tombstoned live path whose reap rename failed
// must stay queued (tombstone + deferred cleanup) until a later sweep can move
// it to a private path, and only then be deleted.
func TestWave4LaneK1bFallbackTombstoneRetriesAfterRenameUnlocks(t *testing.T) {
	dir := t.TempDir()
	cand := modelFixture(t, dir, "retry-model", "tokens.txt", "model.onnx")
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

	CleanupStaleASRTempDirs(dir)
	if _, err := os.Stat(cand); err != nil {
		t.Fatalf("fallback sweep removed the live path: %v", err)
	}
	asrDirMu.RLock()
	deferred := asrDeferredCleanup[canonicalPath(cand)]
	asrDirMu.RUnlock()
	if !deferred {
		t.Fatal("failed reap rename was not deferred for retry")
	}

	// Unlock the filesystem and sweep again: the directory is renamed to a
	// private reap path under the lock and only that path is deleted.
	asrRenameFn = oldRename
	CleanupStaleASRTempDirs(dir)
	if _, err := os.Stat(cand); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tombstoned path survived the retry sweep: %v", err)
	}
	asrDirMu.RLock()
	deferred = asrDeferredCleanup[canonicalPath(cand)]
	active := asrActiveTempPaths[canonicalPath(cand)]
	asrDirMu.RUnlock()
	if deferred {
		t.Fatal("retry sweep left stale deferred cleanup")
	}
	if active != 0 {
		t.Fatalf("retry sweep leaked active temp paths: %d", active)
	}
}

// TestWave4LaneK1bVacateRestoresReplacementInstall simulates the directory at
// the live path being replaced by a fresh install between the tombstone check
// and the sweep's reap rename. The renamed directory must be recognized as a
// replacement and restored instead of queued for recursive deletion.
func TestWave4LaneK1bVacateRestoresReplacementInstall(t *testing.T) {
	dir := t.TempDir()
	cand := modelFixture(t, dir, "replace-model", "tokens.txt", "model.onnx")
	if err := writeTombstoneFile(filepath.Join(cand, asrDeletePendingMarker)); err != nil {
		t.Fatal(err)
	}
	freshPayload := bytes.Repeat([]byte("f"), 2048)

	oldRename := asrRenameFn
	t.Cleanup(func() {
		asrRenameFn = oldRename
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(cand))
		delete(asrActiveTempPaths, canonicalPath(cand))
		asrDirMu.Unlock()
	})
	replaced := false
	asrRenameFn = func(oldpath, newpath string) error {
		if !replaced && canonicalPath(oldpath) == canonicalPath(cand) {
			replaced = true
			// A second process vacates the tombstoned directory and publishes a
			// fresh model at the same live path just before the sweep renames it.
			if err := os.Remove(filepath.Join(cand, asrDeletePendingMarker)); err != nil {
				t.Errorf("remove tombstone: %v", err)
			}
			if err := os.WriteFile(filepath.Join(cand, "fresh-model.onnx"), freshPayload, 0o600); err != nil {
				t.Errorf("write fresh model: %v", err)
			}
		}
		return os.Rename(oldpath, newpath)
	}

	CleanupStaleASRTempDirs(dir)

	if !replaced {
		t.Fatal("test never exercised the replacement window")
	}
	got, err := os.ReadFile(filepath.Join(cand, "fresh-model.onnx"))
	if err != nil || !bytes.Equal(got, freshPayload) {
		t.Fatalf("replacement install was not restored to the live path: %v", err)
	}
	asrDirMu.RLock()
	deferred := asrDeferredCleanup[canonicalPath(cand)]
	asrDirMu.RUnlock()
	if deferred {
		t.Fatal("restored replacement install was marked as deferred cleanup")
	}
	// No reap directory may still carry the replacement install's files.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		// The cross-process lock file is deliberately stable and never
		// unlinked, so it must not count as sweep residue.
		if entry.Name() == filepath.Base(cand) || entry.Name() == asrFlatLockName {
			continue
		}
		t.Errorf("sweep left a stray directory behind: %s", entry.Name())
	}
}

func flatWeightStage(t *testing.T, weight string, size int) (string, []os.DirEntry) {
	t.Helper()
	stage := t.TempDir()
	if err := os.WriteFile(filepath.Join(stage, weight), bytes.Repeat([]byte("w"), size), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(stage)
	if err != nil {
		t.Fatal(err)
	}
	return stage, entries
}

// TestWave4LaneK1bPublishAbortsWhenSidecarCannotBeParked covers a stale flat
// weight tombstone that cannot be moved away (a busy Windows handle): the fresh
// weight must not be published while its tombstone survives, or the next sweep
// would delete the replacement weight.
func TestWave4LaneK1bPublishAbortsWhenSidecarCannotBeParked(t *testing.T) {
	dir := t.TempDir()
	const weight = "ggml-english.bin"
	stage, entries := flatWeightStage(t, weight, int(minVerifiedModelWeightBytes))
	src := filepath.Join(stage, weight)
	dst := filepath.Join(dir, weight)
	sidecar := dst + asrDeletePendingMarker
	oldPayload := bytes.Repeat([]byte("o"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(dst, oldPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeTombstoneFile(sidecar); err != nil {
		t.Fatal(err)
	}

	oldPublish := asrPublishRenameFn
	t.Cleanup(func() {
		asrPublishRenameFn = oldPublish
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(dst))
		asrDirMu.Unlock()
	})
	asrPublishRenameFn = func(oldpath, newpath string) error {
		if oldpath == sidecar {
			return errors.New("sidecar locked")
		}
		return os.Rename(oldpath, newpath)
	}

	err := publishASRStage(dir, stage, entries)
	if err == nil {
		t.Fatal("publishASRStage installed a weight whose tombstone could not be moved")
	}
	if !isRegularFileLstat(sidecar) {
		t.Fatal("failed publication lost the pending deletion tombstone")
	}
	if got, readErr := os.ReadFile(dst); readErr != nil || !bytes.Equal(got, oldPayload) {
		t.Fatalf("failed publication replaced the old weight: %v", readErr)
	}
	if _, statErr := os.Stat(src); statErr != nil {
		t.Fatalf("failed publication consumed the staged weight: %v", statErr)
	}
}

// TestWave4LaneK1bPublishRestoresSidecarWhenWeightRenameFails covers a failure
// after the stale sidecar was already parked: the pending deletion must be
// restored so the old weight is still reaped later.
func TestWave4LaneK1bPublishRestoresSidecarWhenWeightRenameFails(t *testing.T) {
	dir := t.TempDir()
	const weight = "ggml-english.bin"
	stage, entries := flatWeightStage(t, weight, int(minVerifiedModelWeightBytes))
	src := filepath.Join(stage, weight)
	dst := filepath.Join(dir, weight)
	sidecar := dst + asrDeletePendingMarker
	oldPayload := bytes.Repeat([]byte("o"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(dst, oldPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeTombstoneFile(sidecar); err != nil {
		t.Fatal(err)
	}

	oldPublish := asrPublishRenameFn
	t.Cleanup(func() {
		asrPublishRenameFn = oldPublish
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(dst))
		asrDirMu.Unlock()
	})
	asrPublishRenameFn = func(oldpath, newpath string) error {
		if oldpath == src {
			return errors.New("weight locked")
		}
		return os.Rename(oldpath, newpath)
	}

	err := publishASRStage(dir, stage, entries)
	if err == nil {
		t.Fatal("publishASRStage succeeded despite a locked weight rename")
	}
	if !isRegularFileLstat(sidecar) {
		t.Fatal("failed publication did not restore the pending-deletion tombstone")
	}
	if got, readErr := os.ReadFile(dst); readErr != nil || !bytes.Equal(got, oldPayload) {
		t.Fatalf("failed publication replaced the old weight: %v", readErr)
	}
	if _, statErr := os.Stat(src); statErr != nil {
		t.Fatalf("failed publication consumed the staged weight: %v", statErr)
	}
	if _, statErr := os.Stat(src + asrDeletePendingMarker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed publication leaked a parked sidecar in the stage: %v", statErr)
	}
}

// TestWave4LaneK1bPublishedWeightSurvivesStaleSidecarRemovalFailure covers the
// original sidecar bug end to end: after a fresh flat weight is published, a
// sidecar removal that still fails must not leave a tombstone in the model root
// for the next sweep to act on. The sidecar is parked outside the model root
// before publication, so only that private copy can be affected.
func TestWave4LaneK1bPublishedWeightSurvivesStaleSidecarRemovalFailure(t *testing.T) {
	dir := t.TempDir()
	const weight = "ggml-english.bin"
	stage, entries := flatWeightStage(t, weight, int(minVerifiedModelWeightBytes))
	dst := filepath.Join(dir, weight)
	sidecar := dst + asrDeletePendingMarker
	if err := os.WriteFile(dst, bytes.Repeat([]byte("o"), 32), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeTombstoneFile(sidecar); err != nil {
		t.Fatal(err)
	}

	oldRemove := asrRemoveFn
	t.Cleanup(func() {
		asrRemoveFn = oldRemove
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(dst))
		asrDirMu.Unlock()
	})
	removed := 0
	asrRemoveFn = func(path string) error {
		if strings.HasSuffix(path, asrDeletePendingMarker) {
			removed++
			return errors.New("sidecar remove locked")
		}
		return os.Remove(path)
	}

	if err := publishASRStage(dir, stage, entries); err != nil {
		t.Fatalf("publishASRStage: %v", err)
	}
	if removed == 0 {
		t.Fatal("test never exercised the parked-sidecar removal failure")
	}
	if isRegularFileLstat(sidecar) {
		t.Fatal("stale sidecar tombstone survived in the model root")
	}

	// The next sweep must leave the freshly published weight alone.
	CleanupStaleASRTempDirs(dir)
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("sweep deleted the freshly published weight: %v", err)
	}
	if spec := findModelSpec(t, BuiltinASRModelsIn(dir), "english"); !spec.Installed {
		t.Fatalf("fresh weight reported as uninstalled after sweep: %+v", spec)
	}
}

// TestWave4LaneK1bASRDownloadRejectsInternalSuffixHosts covers the proxy
// bypass where a dotted internal name (".internal", ".home.arpa", ".corp",
// ...) is forwarded by a system proxy without a local DNS lookup.
func TestWave4LaneK1bASRDownloadRejectsInternalSuffixHosts(t *testing.T) {
	restricted := []string{
		"api.internal", "foo.corp.internal", "metadata.google.internal",
		"printer.local", "host.localhost", "nas.home.arpa", "pc.localdomain",
		"router.lan", "box.home", "wiki.corp", "srv.intranet", "db.private",
		"files.localnet", "svc.intra", "APP.INTERNAL.", "LocalDomain.",
	}
	for _, host := range restricted {
		if !isRestrictedASRDownloadHost(host) {
			t.Errorf("isRestrictedASRDownloadHost(%q) = false, want true", host)
		}
		if err := checkASRDownloadURL("https://" + host + "/model.tar.bz2"); !errors.Is(err, asrDownloadRestrictedError) {
			t.Errorf("checkASRDownloadURL(https://%s) = %v, want restricted", host, err)
		}
	}
	for _, host := range []string{
		"models.example.test", "download.aptv.app", "internal.example.com",
		"corp.example.com", "cdn.example.net",
	} {
		if isRestrictedASRDownloadHost(host) {
			t.Errorf("isRestrictedASRDownloadHost(%q) = true, want false", host)
		}
		if err := checkASRDownloadURL("https://" + host + "/model.tar.bz2"); err != nil {
			t.Errorf("checkASRDownloadURL(https://%s) = %v, want nil", host, err)
		}
	}
	// Explicit loopback mirrors keep working.
	for _, raw := range []string{
		"https://localhost/model.tar.bz2",
		"http://127.0.0.1:8080/model.tar.bz2",
		"http://[::1]:8080/model.tar.bz2",
	} {
		if err := checkASRDownloadURL(raw); err != nil {
			t.Errorf("checkASRDownloadURL(%q) = %v, want nil", raw, err)
		}
	}
}

func TestWave4LaneK1bASRDownloadRejectsInternalInitialURLBeforeTransport(t *testing.T) {
	const internal = "https://model.internal/model.tar.bz2"
	client := &http.Client{Transport: asrModelTestTransport(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("transport received internal destination %s", req.URL.Redacted())
		return nil, errors.New("unreachable")
	})}
	for _, spec := range []ASRModelSpec{
		{ID: builtinASRModels[0].id, Name: builtinASRModels[0].name, DownloadURL: internal},
		{Files: []ASRDownloadFile{{RelativePath: "model.bin", URL: internal}}},
	} {
		if _, err := DownloadASRModel(t.Context(), client, spec, t.TempDir()); !errors.Is(err, asrDownloadRestrictedError) {
			t.Errorf("download of %q = %v, want restricted host", internal, err)
		}
	}
}

func TestWave4LaneK1bASRDownloadBlocksInternalRedirect(t *testing.T) {
	const (
		initial = "https://models.example.test/model.tar.bz2"
		target  = "https://model.internal/model.tar.bz2"
	)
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
		t.Fatal("redirect to an internal suffix host was followed")
	}
	if !errors.Is(err, asrDownloadRestrictedError) {
		t.Fatalf("redirect to %q = %v, want asrDownloadRestrictedError", target, err)
	}
	if calls != 1 {
		t.Fatalf("redirect to %q made %d transport requests, want 1", target, calls)
	}
}

// TestWave4LaneK1bProxiedDownloadVerifiesResolvedDestination covers the proxy
// bypass: the proxy resolves the hostname itself, so a public-looking name that
// resolves to a private address must be rejected before the proxy is contacted.
func TestWave4LaneK1bProxiedDownloadVerifiesResolvedDestination(t *testing.T) {
	oldLookup := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = oldLookup })

	proxyURL, err := url.Parse("http://proxy.example.test:3128")
	if err != nil {
		t.Fatal(err)
	}
	var dialed atomic.Bool
	newClient := func() *http.Client {
		return &http.Client{Transport: &http.Transport{
			Proxy: func(*http.Request) (*url.URL, error) { return proxyURL, nil },
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				dialed.Store(true)
				return nil, errors.New("sentinel proxy dial")
			},
		}}
	}
	download := func(t *testing.T, rawURL string) error {
		t.Helper()
		dialed.Store(false)
		clientForURL, cleanup, err := asrDownloadClient(newClient())
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := clientForURL(u).Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}

	t.Run("private answer is rejected before the proxy", func(t *testing.T) {
		asrDownloadLookupIPFn = func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("10.1.2.3")}}, nil
		}
		err := download(t, "https://models.example.test/model.tar.bz2")
		if !errors.Is(err, asrDownloadRestrictedError) {
			t.Fatalf("private DNS answer = %v, want asrDownloadRestrictedError", err)
		}
		if dialed.Load() {
			t.Fatal("private destination reached the proxy")
		}
	})

	t.Run("one private answer among public ones is rejected", func(t *testing.T) {
		asrDownloadLookupIPFn = func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("93.184.216.34")},
				{IP: net.ParseIP("169.254.169.254")},
			}, nil
		}
		err := download(t, "https://models.example.test/model.tar.bz2")
		if !errors.Is(err, asrDownloadRestrictedError) {
			t.Fatalf("mixed DNS answer = %v, want asrDownloadRestrictedError", err)
		}
		if dialed.Load() {
			t.Fatal("restricted destination reached the proxy")
		}
	})

	t.Run("lookup failure fails closed", func(t *testing.T) {
		asrDownloadLookupIPFn = func(context.Context, string) ([]net.IPAddr, error) {
			return nil, errors.New("dns unavailable")
		}
		err := download(t, "https://models.example.test/model.tar.bz2")
		if err == nil {
			t.Fatal("unverifiable proxy destination was forwarded")
		}
		if errors.Is(err, asrDownloadRestrictedError) {
			t.Fatalf("lookup failure reported as a restricted host: %v", err)
		}
		if dialed.Load() {
			t.Fatal("unverifiable destination reached the proxy")
		}
	})

	t.Run("public answer is forwarded to the proxy", func(t *testing.T) {
		asrDownloadLookupIPFn = func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}
		err := download(t, "https://models.example.test/model.tar.bz2")
		if err == nil || errors.Is(err, asrDownloadRestrictedError) {
			t.Fatalf("public proxied destination = %v, want a forwarded dial", err)
		}
		if !dialed.Load() {
			t.Fatal("public destination was never forwarded to the proxy")
		}
	})
}

// TestWave4LaneK1bCustomRedirectPolicyStillHitsHopCap covers a caller-supplied
// CheckRedirect that always returns nil: the ASR policy must still stop the
// loop at its own hop cap instead of running until the context expires.
func TestWave4LaneK1bCustomRedirectPolicyStillHitsHopCap(t *testing.T) {
	const target = "https://models.example.test/loop"
	calls := 0
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return nil },
		Transport: asrModelTestTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			// Bound the fixture itself so a regression to the unbounded loop
			// fails deterministically instead of spinning forever.
			if calls > maxASRDownloadRedirects {
				return nil, errors.New("redirect loop exceeded the test bound")
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": {target}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}),
	}
	clientForURL, cleanup, err := asrDownloadClient(client)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	// A bounded context keeps a regression to the old unbounded loop from
	// hanging the suite; the hop cap must fire long before this deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := clientForURL(u).Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("unbounded redirect loop completed without an error")
	}
	if !strings.Contains(err.Error(), "stopped after") {
		t.Fatalf("redirect loop error = %v, want the hop cap error", err)
	}
	if calls > maxASRDownloadRedirects {
		t.Fatalf("redirect loop made %d requests, want at most %d", calls, maxASRDownloadRedirects)
	}
	if calls != maxASRDownloadRedirects {
		t.Fatalf("redirect loop made %d requests, want exactly %d", calls, maxASRDownloadRedirects)
	}
}

// TestWave4LaneK1bFFmpegMediaInputRequiresHost covers authority-less and
// host-less network spellings: "rtsp:///clip", "rtsp://:8554/clip", "RTMP://"
// and "srt:///x" carry no host and must be rejected like "http:///".
func TestWave4LaneK1bFFmpegMediaInputRequiresHost(t *testing.T) {
	for _, input := range []string{
		"rtsp:///clip",
		"rtsp://:8554/clip",
		"RTMP://",
		"rtmps:///x",
		"srt:///x",
		"rtsps://:8554/x",
		"udp://@:1234",
		"rtp://@:5004",
		"mms://",
	} {
		if err := validateFFmpegMediaInput(input); err == nil {
			t.Errorf("validateFFmpegMediaInput(%q) = nil, want a rejection", input)
		}
		if got, err := validatedFFmpegMediaInput(input); err == nil {
			t.Errorf("validatedFFmpegMediaInput(%q) = %q, want a rejection", input, got)
		}
	}
	for _, input := range []string{
		"rtsp://example.com:8554/clip",
		"rtsps://example.com:8554/clip",
		"rtmp://example.com/live",
		"rtmps://example.com/live",
		"srt://example.com:9000",
		"udp://@239.0.0.1:1234",
		"udp://239.0.0.1:1234",
		"rtp://@239.0.0.1:5004",
		"mms://example.com/live",
		"mmsh://example.com/live",
		`C:\video.mp4`,
		`C:/video.mp4`,
		"/tmp/a:b.mkv",
		"file:///tmp/movie.mkv",
	} {
		if err := validateFFmpegMediaInput(input); err != nil {
			t.Errorf("validateFFmpegMediaInput(%q) = %v, want nil", input, err)
		}
		if got, err := validatedFFmpegMediaInput(input); err != nil || got == "" {
			t.Errorf("validatedFFmpegMediaInput(%q) = %q, %v", input, got, err)
		}
	}
}
