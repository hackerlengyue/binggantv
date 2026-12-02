package subtitle

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"binggantv/internal/source"
)

func asrDirNamesWithPrefix(t *testing.T, dir, prefix string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			names = append(names, entry.Name())
		}
	}
	return names
}

// TestWave4LaneK1cVerifiedTombstoneOnlyEntersReapNamespace verifies the two
// namespaces are used in order: the candidate is moved into the verification
// namespace first, and only a verified tombstone is promoted into the reap
// namespace that every sweep may delete.
func TestWave4LaneK1cVerifiedTombstoneOnlyEntersReapNamespace(t *testing.T) {
	dir := t.TempDir()
	cand := modelFixture(t, dir, "verify-order-model", "tokens.txt", "model.onnx")
	if err := writeTombstoneFile(filepath.Join(cand, asrDeletePendingMarker)); err != nil {
		t.Fatal(err)
	}

	oldRename := asrRenameFn
	t.Cleanup(func() {
		asrRenameFn = oldRename
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(cand))
		asrDirMu.Unlock()
	})
	type renamePair struct{ from, to string }
	var renames []renamePair
	asrRenameFn = func(oldpath, newpath string) error {
		renames = append(renames, renamePair{from: oldpath, to: newpath})
		return os.Rename(oldpath, newpath)
	}

	CleanupStaleASRTempDirs(dir)

	if len(renames) != 2 {
		t.Fatalf("sweep performed %d renames, want 2 (%v)", len(renames), renames)
	}
	if canonicalPath(renames[0].from) != canonicalPath(cand) ||
		!strings.HasPrefix(filepath.Base(renames[0].to), asrVerifyPrefix) {
		t.Fatalf("first rename = %q -> %q, want the verification namespace",
			filepath.Base(renames[0].from), filepath.Base(renames[0].to))
	}
	if !strings.HasPrefix(filepath.Base(renames[1].from), asrVerifyPrefix) ||
		!strings.HasPrefix(filepath.Base(renames[1].to), asrReapPrefix) {
		t.Fatalf("second rename = %q -> %q, want verification -> reap",
			filepath.Base(renames[1].from), filepath.Base(renames[1].to))
	}
	if _, err := os.Stat(cand); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tombstoned model survived the sweep: %v", err)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrVerifyPrefix); len(names) != 0 {
		t.Fatalf("sweep left verification paths behind: %v", names)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrReapPrefix); len(names) != 0 {
		t.Fatalf("sweep left reap paths behind: %v", names)
	}
}

// TestWave4LaneK1cReplacementParkedOutsideReapNamespace covers the hazard Codex
// found: after the candidate is moved into the verification namespace, a
// restored fresh install must never end up under a name another process's sweep
// treats as ready to reap. Restoring fails here (another install occupies the
// live path), so the candidate must stay parked where every sweep ignores it.
func TestWave4LaneK1cReplacementParkedOutsideReapNamespace(t *testing.T) {
	dir := t.TempDir()
	cand := modelFixture(t, dir, "replace-model", "tokens.txt", "model.onnx")
	if err := writeTombstoneFile(filepath.Join(cand, asrDeletePendingMarker)); err != nil {
		t.Fatal(err)
	}
	freshPayload := bytes.Repeat([]byte("f"), 2048)
	var verifyPath string

	oldRename := asrRenameFn
	t.Cleanup(func() {
		asrRenameFn = oldRename
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(cand))
		asrDirMu.Unlock()
	})
	asrRenameFn = func(oldpath, newpath string) error {
		if canonicalPath(oldpath) != canonicalPath(cand) {
			return os.Rename(oldpath, newpath)
		}
		// A second process replaced the queued model just before the sweep's
		// rename: the directory no longer carries a tombstone.
		if err := os.Remove(filepath.Join(cand, asrDeletePendingMarker)); err != nil {
			t.Errorf("remove tombstone: %v", err)
		}
		if err := os.WriteFile(filepath.Join(cand, "fresh-model.onnx"), freshPayload, 0o600); err != nil {
			t.Errorf("write fresh model: %v", err)
		}
		if err := os.Rename(oldpath, newpath); err != nil {
			return err
		}
		verifyPath = newpath
		// The live path is reused again before the sweep can restore the
		// directory it just moved, so the restore must be refused.
		if err := os.MkdirAll(cand, 0o700); err != nil {
			t.Errorf("recreate live path: %v", err)
		}
		return os.WriteFile(filepath.Join(cand, "new-install.onnx"), []byte("new-install"), 0o600)
	}

	CleanupStaleASRTempDirs(dir)

	if verifyPath == "" || !strings.HasPrefix(filepath.Base(verifyPath), asrVerifyPrefix) {
		t.Fatalf("candidate was not parked in the verification namespace: %q", verifyPath)
	}
	got, err := os.ReadFile(filepath.Join(verifyPath, "fresh-model.onnx"))
	if err != nil || !bytes.Equal(got, freshPayload) {
		t.Fatalf("parked replacement was modified: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cand, "new-install.onnx")); err != nil {
		t.Fatalf("fresh live install was removed: %v", err)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrReapPrefix); len(names) != 0 {
		t.Fatalf("replacement install ended up under a sweepable reap name: %v", names)
	}

	// A second sweep must not delete the parked verification directory or the
	// fresh live install.
	CleanupStaleASRTempDirs(dir)
	if _, err := os.Stat(filepath.Join(verifyPath, "fresh-model.onnx")); err != nil {
		t.Fatalf("second sweep deleted the parked replacement: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cand, "new-install.onnx")); err != nil {
		t.Fatalf("second sweep deleted the fresh live install: %v", err)
	}
}

// TestWave4LaneK1cUnpinNeverDeletesReplacementInstall is the deterministic
// version of Codex's stale-deferred-state race: process A pins a model and
// defers its deletion, process B reaps it and installs a fresh unmarked model
// at the same path, then process A unpins. The replacement must survive.
func TestWave4LaneK1cUnpinNeverDeletesReplacementInstall(t *testing.T) {
	dir := t.TempDir()
	cand := modelFixture(t, dir, "english", "model.bin")
	clean := canonicalPath(cand)

	asrDirMu.Lock()
	pinASRPathLocked(cand)
	markDeferredCleanupLocked(cand)
	asrDirMu.Unlock()
	t.Cleanup(func() {
		asrDirMu.Lock()
		clearASRPinsForPathLocked(clean)
		delete(asrDeferredCleanup, clean)
		delete(asrActiveTempPaths, clean)
		asrDirMu.Unlock()
	})

	// Process B reaps the queued model and publishes a fresh, unmarked install
	// at the exact same name.
	if err := os.RemoveAll(cand); err != nil {
		t.Fatal(err)
	}
	fresh := modelFixture(t, dir, "english", "model.bin")
	freshPayload := bytes.Repeat([]byte("n"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(filepath.Join(fresh, "model.bin"), freshPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	unpinASRModelDir(cand)

	got, err := os.ReadFile(filepath.Join(cand, "model.bin"))
	if err != nil || !bytes.Equal(got, freshPayload) {
		t.Fatalf("unpin deleted or modified the replacement install: %v", err)
	}
	if isRegularFileLstat(filepath.Join(cand, asrDeletePendingMarker)) {
		t.Fatal("unpin left a tombstone on the replacement install")
	}
	asrDirMu.RLock()
	deferred := asrDeferredCleanup[clean]
	pinned := asrPinnedDirs[clean]
	asrDirMu.RUnlock()
	if deferred || pinned != 0 {
		t.Fatalf("stale pin state after unpin: deferred=%v pinned=%d", deferred, pinned)
	}
	if spec := findModelSpec(t, BuiltinASRModelsIn(dir), "english"); !spec.Installed {
		t.Fatalf("replacement install reported as uninstalled: %+v", spec)
	}
}

// TestWave4LaneK1cUnpinKeepsReplacementWeight covers the same stale-state race
// for a flat whisper weight: the sidecar describes the reaped file, and the
// replacement published at the same name must never be unlinked.
func TestWave4LaneK1cUnpinKeepsReplacementWeight(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	clean := canonicalPath(weight)
	if err := os.WriteFile(weight, bytes.Repeat([]byte("o"), int(minVerifiedModelWeightBytes)), 0o600); err != nil {
		t.Fatal(err)
	}

	asrDirMu.Lock()
	pinASRPathLocked(weight)
	markDeferredCleanupLocked(weight)
	asrDirMu.Unlock()
	t.Cleanup(func() {
		asrDirMu.Lock()
		clearASRPinsForPathLocked(clean)
		delete(asrDeferredCleanup, clean)
		asrDirMu.Unlock()
	})
	if !isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("deferring a flat weight did not write its sidecar")
	}

	// Process B reaps the weight and publishes a replacement at the same name.
	if err := os.Remove(weight); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(weight + asrDeletePendingMarker); err != nil {
		t.Fatal(err)
	}
	freshPayload := bytes.Repeat([]byte("n"), int(minVerifiedModelWeightBytes)+1024)
	if err := os.WriteFile(weight, freshPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	unpinASRModelDir(weight)

	got, err := os.ReadFile(weight)
	if err != nil || !bytes.Equal(got, freshPayload) {
		t.Fatalf("unpin deleted or modified the replacement weight: %v", err)
	}
	asrDirMu.RLock()
	deferred := asrDeferredCleanup[clean]
	pinned := asrPinnedDirs[clean]
	asrDirMu.RUnlock()
	if deferred || pinned != 0 {
		t.Fatalf("stale pin state after unpin: deferred=%v pinned=%d", deferred, pinned)
	}
}

// TestWave4LaneK1cSweepCannotUnlinkReplacementWeight reproduces Codex's
// in-flight sweep race: the sweep reads the old sidecar, another process
// publishes a replacement weight at the same name, and the sweep must verify
// the recorded identity instead of unlinking the replacement.
func TestWave4LaneK1cSweepCannotUnlinkReplacementWeight(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	if err := os.WriteFile(weight, bytes.Repeat([]byte("o"), int(minVerifiedModelWeightBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeASRWeightTombstone(weight); err != nil {
		t.Fatal(err)
	}
	asrDirMu.Lock()
	asrDeferredCleanup[canonicalPath(weight)] = true
	asrDirMu.Unlock()
	t.Cleanup(func() {
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(weight))
		asrDirMu.Unlock()
	})

	replacement := bytes.Repeat([]byte("r"), int(minVerifiedModelWeightBytes)+2048)
	oldHook := asrFlatSweepReadFn
	t.Cleanup(func() { asrFlatSweepReadFn = oldHook })
	asrFlatSweepReadFn = func() {
		// Another process publishes a replacement after the sweep read the
		// sidecar but before it unlinks the target. It bypasses the shared lock
		// on purpose: identity verification alone must protect the weight.
		if err := os.WriteFile(weight, replacement, 0o600); err != nil {
			t.Errorf("replace weight: %v", err)
		}
	}

	CleanupStaleASRTempDirs(dir)

	got, err := os.ReadFile(weight)
	if err != nil || !bytes.Equal(got, replacement) {
		t.Fatalf("sweep unlinked or rewrote the replacement weight: %v", err)
	}
	if isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("sweep left the stale sidecar behind")
	}
	asrDirMu.RLock()
	deferred := asrDeferredCleanup[canonicalPath(weight)]
	asrDirMu.RUnlock()
	if deferred {
		t.Fatal("stale deferred cleanup survived the replacement")
	}
	if spec := findModelSpec(t, BuiltinASRModelsIn(dir), "english"); !spec.Installed {
		t.Fatalf("replacement weight reported as uninstalled: %+v", spec)
	}
}

// TestWave4LaneK1cSweepRespectsHeldFlatLock verifies flat-weight sidecar
// deletion is serialized across processes: while another holder owns the
// model-root lock the sweep must not unlink anything, and once the lock is free
// a legacy sidecar's target is removed as before.
func TestWave4LaneK1cSweepRespectsHeldFlatLock(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	if err := os.WriteFile(weight, bytes.Repeat([]byte("o"), int(minVerifiedModelWeightBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	// A legacy sidecar (no identity) must still be honoured once the lock is
	// available.
	if err := writeTombstoneFile(weight + asrDeletePendingMarker); err != nil {
		t.Fatal(err)
	}

	oldWait, oldPoll := asrFlatLockWait, asrFlatLockPoll
	asrFlatLockWait, asrFlatLockPoll = 30*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		asrFlatLockWait, asrFlatLockPoll = oldWait, oldPoll
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(weight))
		asrDirMu.Unlock()
	})

	lockPath := filepath.Join(dir, asrFlatLockName)
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := lockASRFlatFile(lockFile); err != nil {
		t.Fatalf("acquire fixture lock: %v", err)
	}
	t.Cleanup(func() {
		_ = unlockASRFlatFile(lockFile)
		_ = lockFile.Close()
	})

	CleanupStaleASRTempDirs(dir)
	if _, err := os.Stat(weight); err != nil {
		t.Fatalf("sweep deleted a weight while the flat lock was held elsewhere: %v", err)
	}
	if !isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("sweep dropped the sidecar while the flat lock was held elsewhere")
	}

	if err := unlockASRFlatFile(lockFile); err != nil {
		t.Fatal(err)
	}
	if err := lockFile.Close(); err != nil {
		t.Fatal(err)
	}
	CleanupStaleASRTempDirs(dir)
	if _, err := os.Stat(weight); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy sidecar target survived an unlocked sweep: %v", err)
	}
	if isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("sweep left the sidecar behind after deleting its target")
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("stable flat lock file was unlinked: %v", err)
	}
}

// TestWave4LaneK1cFailedRollbackPreservesParkedSidecar covers the loss Codex
// found: when the weight rename fails and both restoring and recreating the
// sidecar fail, the rollback record must survive outside the staging directory
// (whose caller removes it) and the returned error must surface the failure.
func TestWave4LaneK1cFailedRollbackPreservesParkedSidecar(t *testing.T) {
	dir := t.TempDir()
	const weightName = "ggml-english.bin"
	stage, entries := flatWeightStage(t, weightName, int(minVerifiedModelWeightBytes))
	dst := filepath.Join(dir, weightName)
	sidecar := dst + asrDeletePendingMarker
	oldPayload := bytes.Repeat([]byte("o"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(dst, oldPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeASRWeightTombstone(dst); err != nil {
		t.Fatal(err)
	}

	sentinel := errors.New("weight locked")
	oldPublish := asrPublishRenameFn
	oldRestore := asrFlatSidecarRestoreFn
	t.Cleanup(func() {
		asrPublishRenameFn = oldPublish
		asrFlatSidecarRestoreFn = oldRestore
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(dst))
		asrDirMu.Unlock()
	})
	asrFlatSidecarRestoreFn = func(string, []byte) error { return errors.New("marker write locked") }
	asrPublishRenameFn = func(oldpath, newpath string) error {
		switch {
		case oldpath == sidecar:
			return os.Rename(oldpath, newpath)
		case oldpath == filepath.Join(stage, weightName):
			return sentinel
		case strings.Contains(filepath.Base(oldpath), asrVerifyPrefix):
			return errors.New("restore locked")
		default:
			return os.Rename(oldpath, newpath)
		}
	}

	err := publishASRStage(dir, stage, entries)
	if err == nil {
		t.Fatal("publishASRStage succeeded despite a locked weight rename")
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("returned error does not wrap the publication failure: %v", err)
	}
	if !strings.Contains(err.Error(), "回滚失败") {
		t.Fatalf("returned error does not surface the rollback failure: %v", err)
	}

	parked := asrDirNamesWithPrefix(t, dir, asrVerifyPrefix)
	if len(parked) != 1 {
		t.Fatalf("rollback record count = %d (%v), want 1", len(parked), parked)
	}
	parkedPath := filepath.Join(dir, parked[0])
	if !strings.HasPrefix(parkedPath, dir+string(filepath.Separator)) ||
		strings.HasPrefix(parkedPath, stage+string(filepath.Separator)) {
		t.Fatalf("rollback record was parked inside the staging directory: %q", parkedPath)
	}
	data, readErr := os.ReadFile(parkedPath)
	if readErr != nil {
		t.Fatalf("rollback record did not survive: %v", readErr)
	}
	if !strings.Contains(string(data), asrWeightTombstoneHeader) {
		t.Fatalf("rollback record lost its deletion identity: %q", data)
	}
	if got, readErr := os.ReadFile(dst); readErr != nil || !bytes.Equal(got, oldPayload) {
		t.Fatalf("failed publication replaced the old weight: %v", readErr)
	}
	if _, statErr := os.Stat(filepath.Join(stage, weightName)); statErr != nil {
		t.Fatalf("failed publication consumed the staged weight: %v", statErr)
	}
}

// asrProxyObservation is what the fake CONNECT proxy saw for one download.
type asrProxyObservation struct {
	connectTarget string
	sni           string
	host          string
}

// newASRConnectProxy starts a minimal HTTP CONNECT proxy that terminates TLS
// with httptest's certificate (valid for example.com) and answers one model
// download. It reports the CONNECT target, the TLS SNI and the inner Host.
func newASRConnectProxy(t *testing.T) (*url.URL, *x509.CertPool, <-chan asrProxyObservation, *httptest.Server) {
	t.Helper()
	tlsSrv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(tlsSrv.Close)
	cert := tlsSrv.TLS.Certificates[0]
	pool := x509.NewCertPool()
	pool.AddCert(tlsSrv.Certificate())
	observed := make(chan asrProxyObservation, 2)

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		var sni string
		tlsConn := tls.Server(conn, &tls.Config{
			Certificates: []tls.Certificate{cert},
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				sni = hello.ServerName
				return nil, nil
			},
		})
		if err := tlsConn.Handshake(); err != nil {
			return
		}
		defer tlsConn.Close()
		inner, err := http.ReadRequest(bufio.NewReader(tlsConn))
		if err != nil {
			return
		}
		observed <- asrProxyObservation{connectTarget: r.Host, sni: sni, host: inner.Host}
		const body = "model-bytes"
		_, _ = fmt.Fprintf(tlsConn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	return proxyURL, pool, observed, proxy
}

func asrProxyPublicLookup(context.Context, string) ([]net.IPAddr, error) {
	return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
}

func awaitASRProxyObservation(t *testing.T, observed <-chan asrProxyObservation) asrProxyObservation {
	t.Helper()
	select {
	case obs := <-observed:
		return obs
	case <-time.After(5 * time.Second):
		t.Fatal("proxy observed no request")
		return asrProxyObservation{}
	}
}

// TestWave4LaneK1cProxiedDownloadPinsConnectTarget verifies Codex's proxy gap:
// the proxy receives CONNECT for the validated public IP, never the hostname,
// while TLS SNI and the HTTP Host header keep the original hostname so
// certificate verification and virtual hosting still work.
func TestWave4LaneK1cProxiedDownloadPinsConnectTarget(t *testing.T) {
	proxyURL, pool, observed, _ := newASRConnectProxy(t)
	oldLookup := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = oldLookup })
	asrDownloadLookupIPFn = asrProxyPublicLookup

	client := &http.Client{Transport: &http.Transport{
		Proxy:           func(*http.Request) (*url.URL, error) { return proxyURL, nil },
		TLSClientConfig: &tls.Config{RootCAs: pool},
	}}
	clientForURL, cleanup, err := asrDownloadClient(client)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	const target = "https://example.com/model.tar.bz2"
	endpoint, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := clientForURL(endpoint).Do(req)
	if err != nil {
		t.Fatalf("proxied download failed: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || string(body) != "model-bytes" {
		t.Fatalf("proxied download body = %q, %v", body, err)
	}

	obs := awaitASRProxyObservation(t, observed)
	if obs.connectTarget != "93.184.216.34:443" {
		t.Fatalf("CONNECT target = %q, want the validated public IP", obs.connectTarget)
	}
	if obs.sni != "example.com" {
		t.Fatalf("TLS SNI = %q, want the original hostname", obs.sni)
	}
	if obs.host != "example.com" {
		t.Fatalf("Host header = %q, want the original hostname", obs.host)
	}
}

// TestWave4LaneK1cGuardedClientStillGetsProxyValidation covers the second half
// of Codex's finding: a client that already carries the source direct-dial
// guard must still be validated and pinned through the proxy, and a private DNS
// answer must be rejected before the proxy is contacted.
func TestWave4LaneK1cGuardedClientStillGetsProxyValidation(t *testing.T) {
	proxyURL, pool, observed, _ := newASRConnectProxy(t)

	// Use an explicit selector instead of http.ProxyFromEnvironment: that
	// helper caches the environment once per process, so a second test run in
	// the same binary would keep dialing the previous run's closed server.
	base := &http.Client{Transport: &http.Transport{
		Proxy:           func(*http.Request) (*url.URL, error) { return proxyURL, nil },
		TLSClientConfig: &tls.Config{RootCAs: pool},
	}}
	guarded := source.WithRestrictedDialGuard(base)
	if !source.IsRestrictedDialGuarded(guarded) {
		t.Fatal("test client is not dial-guarded")
	}

	oldLookup := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = oldLookup })

	const target = "https://example.com/model.tar.bz2"
	endpoint, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	doDownload := func(t *testing.T) error {
		t.Helper()
		clientForURL, cleanup, err := asrDownloadClient(guarded)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := clientForURL(endpoint).Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}

	t.Run("private answer rejected before the proxy", func(t *testing.T) {
		asrDownloadLookupIPFn = func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("10.1.2.3")}}, nil
		}
		if err := doDownload(t); !errors.Is(err, asrDownloadRestrictedError) {
			t.Fatalf("guarded client with private DNS answer = %v, want restricted", err)
		}
		select {
		case obs := <-observed:
			t.Fatalf("private destination reached the proxy: %+v", obs)
		case <-time.After(100 * time.Millisecond):
		}
	})

	t.Run("public answer is validated and pinned", func(t *testing.T) {
		asrDownloadLookupIPFn = asrProxyPublicLookup
		if err := doDownload(t); err != nil {
			t.Fatalf("guarded proxied download failed: %v", err)
		}
		obs := awaitASRProxyObservation(t, observed)
		if obs.connectTarget != "93.184.216.34:443" {
			t.Fatalf("guarded CONNECT target = %q, want the validated public IP", obs.connectTarget)
		}
		if obs.sni != "example.com" || obs.host != "example.com" {
			t.Fatalf("guarded SNI/Host = %q/%q, want example.com", obs.sni, obs.host)
		}
	})
}
