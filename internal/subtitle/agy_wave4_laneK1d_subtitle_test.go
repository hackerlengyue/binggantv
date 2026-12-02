package subtitle

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"binggantv/internal/source"
)

// asrTestCert issues a self-signed server certificate. The outer proxy and the
// inner origin use different certificates so a single shared TLS ServerName
// cannot satisfy both handshakes.
func asrTestCert(t *testing.T, dnsNames []string, ips []net.IP) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: dnsNames[0]},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, leaf
}

// asrTLSProxyObservation is what an HTTPS CONNECT proxy saw for one tunnel.
type asrTLSProxyObservation struct {
	connectTarget string
	sni           string
	host          string
}

// newASRHTTPSConnectProxy starts an HTTPS CONNECT proxy whose own certificate
// is valid only for its listener address, while the tunnel terminates origin
// TLS with a certificate valid only for example.com.
func newASRHTTPSConnectProxy(t *testing.T) (*url.URL, *x509.CertPool, <-chan asrTLSProxyObservation, <-chan struct{}) {
	t.Helper()
	originCert, originLeaf := asrTestCert(t, []string{"example.com"}, nil)
	proxyCert, proxyLeaf := asrTestCert(t, []string{"proxy.invalid"}, []net.IP{net.ParseIP("127.0.0.1")})
	roots := x509.NewCertPool()
	roots.AddCert(originLeaf)
	roots.AddCert(proxyLeaf)

	observed := make(chan asrTLSProxyObservation, 1)
	idleClosed := make(chan struct{}, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		inner := tls.Server(conn, &tls.Config{
			Certificates: []tls.Certificate{originCert},
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				sni = hello.ServerName
				return nil, nil
			},
		})
		if err := inner.Handshake(); err != nil {
			return
		}
		defer inner.Close()
		reader := bufio.NewReader(inner)
		reported := false
		for {
			request, err := http.ReadRequest(reader)
			if err != nil {
				// The client closed an idle keep-alive connection.
				select {
				case idleClosed <- struct{}{}:
				default:
				}
				return
			}
			if !reported {
				reported = true
				observed <- asrTLSProxyObservation{connectTarget: r.Host, sni: sni, host: request.Host}
			}
			const body = "model-bytes"
			if _, err := fmt.Fprintf(inner,
				"HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body); err != nil {
				return
			}
			_ = request.Body.Close()
		}
	})

	proxy := httptest.NewUnstartedServer(handler)
	proxy.TLS = &tls.Config{Certificates: []tls.Certificate{proxyCert}}
	proxy.StartTLS()
	t.Cleanup(proxy.Close)

	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	return proxyURL, roots, observed, idleClosed
}

// TestWave4LaneK1dHTTPSProxySeparatesOuterAndInnerTLS covers the https://
// forward-proxy case: the outer handshake must verify the proxy's own
// certificate against the proxy hostname, and the origin certificate is only
// verified inside the CONNECT tunnel against the original hostname.
func TestWave4LaneK1dHTTPSProxySeparatesOuterAndInnerTLS(t *testing.T) {
	proxyURL, roots, observed, idleClosed := newASRHTTPSConnectProxy(t)
	oldLookup := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = oldLookup })
	asrDownloadLookupIPFn = asrProxyPublicLookup

	client := &http.Client{Transport: &http.Transport{
		Proxy:           func(*http.Request) (*url.URL, error) { return proxyURL, nil },
		TLSClientConfig: &tls.Config{RootCAs: roots},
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
	for i := range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := clientForURL(endpoint).Do(req)
		if err != nil {
			t.Fatalf("request %d through an https proxy failed: %v", i, err)
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil || string(body) != "model-bytes" {
			t.Fatalf("request %d body = %q, %v", i, body, readErr)
		}
	}

	select {
	case obs := <-observed:
		if obs.connectTarget != "93.184.216.34:443" {
			t.Fatalf("CONNECT target = %q, want the validated public IP", obs.connectTarget)
		}
		if obs.sni != "example.com" {
			t.Fatalf("inner TLS SNI = %q, want the origin hostname", obs.sni)
		}
		if obs.host != "example.com" {
			t.Fatalf("Host header = %q, want the origin hostname", obs.host)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proxy observed no tunnel")
	}

	// CloseIdleConnections must tear down pooled tunnels; without it the
	// proxy handler would block reading the next request until the test ends.
	cleanup()
	select {
	case <-idleClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not close idle tunnel connections")
	}
}

// TestWave4LaneK1dFixedProxyPolicySurvivesEnvironment proves the caller's
// exact fixed proxy selector is preserved on the pinned transport; substituting
// a fresh system-proxy selector would route through the environment instead.
func TestWave4LaneK1dFixedProxyPolicySurvivesEnvironment(t *testing.T) {
	proxyURL, pool, observed, _ := newASRConnectProxy(t)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("NO_PROXY", "")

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
		t.Fatalf("fixed proxy was replaced by the environment proxy: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil || string(body) != "model-bytes" {
		t.Fatalf("body = %q, %v", body, readErr)
	}
	obs := awaitASRProxyObservation(t, observed)
	if obs.connectTarget != "93.184.216.34:443" {
		t.Fatalf("CONNECT target = %q, want the validated public IP", obs.connectTarget)
	}
}

type asrOpaqueRoundTripper struct{}

func (asrOpaqueRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("opaque transport must not be used")
}

// TestWave4LaneK1dProxyPolicyInspection verifies the caller's policy is read
// exactly: a fixed selector is returned unchanged, a direct-only guarded stack
// stays direct-only despite the environment, and an opaque stack reports that
// it cannot be inspected.
func TestWave4LaneK1dProxyPolicyInspection(t *testing.T) {
	fixedURL, err := url.Parse("http://proxy.example:3128")
	if err != nil {
		t.Fatal(err)
	}
	fixed := func(*http.Request) (*url.URL, error) { return fixedURL, nil }
	policy, ok := asrDownloadProxyPolicy(&http.Client{Transport: &http.Transport{Proxy: fixed}})
	if !ok || policy == nil {
		t.Fatalf("fixed proxy policy was not inspectable: ok=%v nil=%v", ok, policy == nil)
	}
	got, err := policy(&http.Request{})
	if err != nil || got == nil || got.String() != fixedURL.String() {
		t.Fatalf("fixed proxy policy returned %v, %v", got, err)
	}

	t.Setenv("HTTPS_PROXY", "http://203.0.113.9:3128")
	t.Setenv("HTTP_PROXY", "http://203.0.113.9:3128")
	direct := source.WithRestrictedDialGuard(&http.Client{Transport: &http.Transport{}})
	policy, ok = asrDownloadProxyPolicy(direct)
	if !ok {
		t.Fatal("guarded direct-only stack should be inspectable")
	}
	if policy != nil {
		t.Fatal("guarded direct-only stack gained a proxy policy")
	}

	if _, ok := asrDownloadProxyPolicy(&http.Client{Transport: asrOpaqueRoundTripper{}}); ok {
		t.Fatal("opaque transport reported an inspectable proxy policy")
	}
}

// TestWave4LaneK1dOpaqueTransportRejectedInProduction verifies downloads fail
// closed for a custom RoundTripper the destination binder cannot inspect. The
// TestMain seam keeps fake in-process transports usable in the rest of the
// package; this test flips it off explicitly.
func TestWave4LaneK1dOpaqueTransportRejectedInProduction(t *testing.T) {
	previous := asrAllowTestTransport.Load()
	t.Cleanup(func() { asrAllowTestTransport.Store(previous) })
	asrAllowTestTransport.Store(false)

	if _, _, err := asrDownloadClient(&http.Client{Transport: asrOpaqueRoundTripper{}}); !errors.Is(err, errASROpaqueTransport) {
		t.Fatalf("opaque transport in production = %v, want errASROpaqueTransport", err)
	}

	asrAllowTestTransport.Store(true)
	_, cleanup, err := asrDownloadClient(&http.Client{Transport: asrOpaqueRoundTripper{}})
	if err != nil {
		t.Fatalf("test seam did not allow the fake transport: %v", err)
	}
	cleanup()
}

// TestWave4LaneK1dWeightIdentityDetectsMetadataPreservingReplacement covers the
// decisive hash check: a replacement weight that keeps the recorded size and
// modification time is still recognized as a different file, so its stale
// deletion marker is dropped instead of deleting the replacement.
func TestWave4LaneK1dWeightIdentityDetectsMetadataPreservingReplacement(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	original := bytes.Repeat([]byte("a"), 4096)
	if err := os.WriteFile(weight, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeASRWeightTombstone(weight); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(weight)
	if err != nil {
		t.Fatal(err)
	}
	replacement := bytes.Repeat([]byte("b"), len(original))
	if err := os.WriteFile(weight, replacement, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(weight, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(weight)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		t.Fatalf("test setup did not preserve metadata: %+v vs %+v", after, info)
	}

	CleanupStaleASRTempDirs(dir)

	got, err := os.ReadFile(weight)
	if err != nil || !bytes.Equal(got, replacement) {
		t.Fatalf("replacement weight was deleted by a stale sidecar: %v", err)
	}
	if isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("stale sidecar survived a metadata-preserving replacement")
	}
	asrDirMu.RLock()
	deferred := asrDeferredCleanup[canonicalPath(weight)]
	asrDirMu.RUnlock()
	if deferred {
		t.Fatal("replacement weight was marked as deferred cleanup")
	}
}

// TestWave4LaneK1dSidecarParsingStates distinguishes the exact legacy marker
// from corrupt records so only the former can authorize a deletion.
func TestWave4LaneK1dSidecarParsingStates(t *testing.T) {
	valid := fmt.Sprintf("%s\nsize=4\nmtime=5\nmode=0\nsha256=%s\n",
		asrWeightTombstoneHeader, strings.Repeat("ab", sha256Size))
	cases := []struct {
		name string
		data string
		want asrWeightSidecarState
	}{
		{"legacy", "pending\n", asrWeightSidecarLegacy},
		{"legacy without newline", "pending", asrWeightSidecarLegacy},
		{"legacy crlf", "pending\r\n", asrWeightSidecarLegacy},
		{"legacy empty", "", asrWeightSidecarLegacy},
		{"versioned", valid, asrWeightSidecarVersioned},
		{"legacy with suffix", "pending extra", asrWeightSidecarCorrupt},
		{"header only", asrWeightTombstoneHeader + "\n", asrWeightSidecarCorrupt},
		{"missing field", strings.Replace(valid, "mtime=5\n", "", 1), asrWeightSidecarCorrupt},
		{"bad digest", strings.Replace(valid, strings.Repeat("ab", sha256Size), "zz", 1), asrWeightSidecarCorrupt},
		{"unknown field", valid + "extra=1\n", asrWeightSidecarCorrupt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, got := parseASRWeightSidecarBytes([]byte(tc.data)); got != tc.want {
				t.Fatalf("parse(%q) state = %v, want %v", tc.data, got, tc.want)
			}
		})
	}
}

const sha256Size = 32

// TestWave4LaneK1dCorruptAndUnreadableSidecarsFailClosed verifies a marker that
// cannot be parsed or read never authorizes deleting its target or dropping the
// marker.
func TestWave4LaneK1dCorruptAndUnreadableSidecarsFailClosed(t *testing.T) {
	weightPayload := bytes.Repeat([]byte("w"), 4096)
	t.Run("corrupt", func(t *testing.T) {
		dir := t.TempDir()
		weight := filepath.Join(dir, "ggml-english.bin")
		if err := os.WriteFile(weight, weightPayload, 0o600); err != nil {
			t.Fatal(err)
		}
		sidecar := weight + asrDeletePendingMarker
		if err := os.WriteFile(sidecar, []byte(asrWeightTombstoneHeader+"\nsize=oops\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		CleanupStaleASRTempDirs(dir)
		if got, err := os.ReadFile(weight); err != nil || !bytes.Equal(got, weightPayload) {
			t.Fatalf("corrupt sidecar deleted its target: %v", err)
		}
		if !isRegularFileLstat(sidecar) {
			t.Fatal("corrupt sidecar was dropped")
		}
	})

	t.Run("unreadable", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 000 does not block reads for this user")
		}
		dir := t.TempDir()
		weight := filepath.Join(dir, "ggml-english.bin")
		if err := os.WriteFile(weight, weightPayload, 0o600); err != nil {
			t.Fatal(err)
		}
		sidecar := weight + asrDeletePendingMarker
		if err := writeASRWeightTombstone(weight); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(sidecar, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sidecar, 0o600) })
		CleanupStaleASRTempDirs(dir)
		if got, err := os.ReadFile(weight); err != nil || !bytes.Equal(got, weightPayload) {
			t.Fatalf("unreadable sidecar deleted its target: %v", err)
		}
		if _, err := os.Lstat(sidecar); err != nil {
			t.Fatalf("unreadable sidecar was dropped: %v", err)
		}
	})
}

// TestWave4LaneK1dRestoreRefusesToReplaceLiveInstall covers the no-replace
// restore: a directory parked in the verification namespace must never
// overwrite a fresh install that reused the live path, even if the check ran
// earlier.
func TestWave4LaneK1dRestoreRefusesToReplaceLiveInstall(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "model")
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatal(err)
	}
	const fresh = "fresh-install"
	if err := os.WriteFile(filepath.Join(live, "state"), []byte(fresh), 0o600); err != nil {
		t.Fatal(err)
	}
	parked := newASRVerifyPath(dir)
	if parked == "" {
		t.Fatal("could not allocate a verification path")
	}
	if err := os.MkdirAll(parked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeTombstoneFile(filepath.Join(parked, asrDeletePendingMarker)); err != nil {
		t.Fatal(err)
	}

	restoreVerifiedASRPathLocked(parked, live)

	if got, err := os.ReadFile(filepath.Join(live, "state")); err != nil || string(got) != fresh {
		t.Fatalf("live install was replaced by the parked candidate: %v", err)
	}
	if _, err := os.Lstat(parked); err != nil {
		t.Fatalf("parked candidate was not left under the verification prefix: %v", err)
	}

	// The atomic no-replace primitive alone reports the collision.
	other := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(other, []byte("src"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "dst")
	if err := os.WriteFile(target, []byte("dst"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplace(other, target); !errors.Is(err, os.ErrExist) {
		t.Fatalf("renameNoReplace over an existing destination = %v, want os.ErrExist", err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "dst" {
		t.Fatalf("renameNoReplace replaced the destination: %q, %v", got, err)
	}
}

// TestWave4LaneK1dSuccessiveInstallsReapOldGenerations covers intentional
// generation pruning: after three or more versioned installs, superseded
// generations that no session pinned are retired instead of leaking forever.
func TestWave4LaneK1dSuccessiveInstallsReapOldGenerations(t *testing.T) {
	dir := t.TempDir()
	const modelDir = "sherpa-onnx-lane-k1d-test-model"
	install := func(t *testing.T, content string) {
		t.Helper()
		stage := t.TempDir()
		sub := filepath.Join(stage, modelDir)
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "tokens.txt"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(stage)
		if err != nil {
			t.Fatal(err)
		}
		if err := publishASRStage(dir, stage, entries); err != nil {
			t.Fatalf("publish %q: %v", content, err)
		}
	}
	versionDirs := func() []string {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, entry := range entries {
			if entry.IsDir() && asrVersionName(entry.Name(), modelDir) {
				names = append(names, entry.Name())
			}
		}
		return names
	}

	install(t, "one")
	install(t, "two")
	install(t, "three")
	if _, err := os.Lstat(filepath.Join(dir, modelDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("original generation survived the third install: %v", err)
	}
	versions := versionDirs()
	if len(versions) != 2 {
		t.Fatalf("generation count after three installs = %d (%v), want 2", len(versions), versions)
	}
	install(t, "four")
	versions = versionDirs()
	if len(versions) != 2 {
		t.Fatalf("generation count after four installs = %d (%v), want 2", len(versions), versions)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrVerifyPrefix); len(names) != 0 {
		t.Fatalf("generation pruning left verification paths: %v", names)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrReapPrefix); len(names) != 0 {
		t.Fatalf("generation pruning left reap paths: %v", names)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrFlatTxPrefix); len(names) != 0 {
		t.Fatalf("generation pruning left transaction records: %v", names)
	}
}

// TestWave4LaneK1dLockTimeoutNeverDefersUnmarkedWeight verifies the lock-timeout
// path derives the deferred flag from the marker actually on disk. A fresh,
// unmarked install must stay reported as installed even while another process
// holds the model-root lock.
func TestWave4LaneK1dLockTimeoutNeverDefersUnmarkedWeight(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	if err := os.WriteFile(weight, bytes.Repeat([]byte("w"), 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	clean := canonicalPath(weight)

	oldWait, oldPoll := asrFlatLockWait, asrFlatLockPoll
	asrFlatLockWait, asrFlatLockPoll = 20*time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() {
		asrFlatLockWait, asrFlatLockPoll = oldWait, oldPoll
		asrDirMu.Lock()
		delete(asrDeferredCleanup, clean)
		asrDirMu.Unlock()
	})

	lockFile, err := os.OpenFile(filepath.Join(dir, asrFlatLockName), os.O_CREATE|os.O_RDWR, 0o600)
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

	asrDirMu.Lock()
	asrDeferredCleanup[clean] = true
	rmErr := deleteFlatASRWeightLocked(clean)
	asrDirMu.Unlock()
	if rmErr == nil || !errors.Is(rmErr, errASRFlatLockTimeout) {
		t.Fatalf("delete under a held lock = %v, want lock timeout", rmErr)
	}
	if _, err := os.Lstat(weight); err != nil {
		t.Fatalf("timed-out delete removed the weight: %v", err)
	}
	if isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("timed-out delete wrote a marker for a per-request deletion")
	}
	asrDirMu.RLock()
	deferred := asrDeferredCleanup[clean]
	asrDirMu.RUnlock()
	if deferred {
		t.Fatal("timed-out delete marked an unmarked live weight as deferred")
	}

	// A sweep that loses the lock race must also drop stale deferred state when
	// the marker is gone (a publisher finished while it waited).
	asrDirMu.Lock()
	asrDeferredCleanup[clean] = true
	asrDirMu.Unlock()
	cleanupFlatASRWeight(weight+asrDeletePendingMarker, clean)
	asrDirMu.RLock()
	deferred = asrDeferredCleanup[clean]
	asrDirMu.RUnlock()
	if deferred {
		t.Fatal("sweep marked an unmarked live weight as deferred after a lock timeout")
	}
	if _, err := os.Lstat(weight); err != nil {
		t.Fatalf("sweep deleted the weight after a lock timeout: %v", err)
	}
}

// TestWave4LaneK1dOrphanSidecarWaitsForFlatLock verifies orphaned sidecar
// removal is serialized by the cross-process lock instead of unlinking during
// collection.
func TestWave4LaneK1dOrphanSidecarWaitsForFlatLock(t *testing.T) {
	dir := t.TempDir()
	sidecar := filepath.Join(dir, "ggml-english.bin"+asrDeletePendingMarker)
	if err := os.WriteFile(sidecar, []byte("pending\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	oldWait, oldPoll := asrFlatLockWait, asrFlatLockPoll
	asrFlatLockWait, asrFlatLockPoll = 20*time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() { asrFlatLockWait, asrFlatLockPoll = oldWait, oldPoll })

	lockFile, err := os.OpenFile(filepath.Join(dir, asrFlatLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := lockASRFlatFile(lockFile); err != nil {
		t.Fatalf("acquire fixture lock: %v", err)
	}

	CleanupStaleASRTempDirs(dir)
	if _, err := os.Lstat(sidecar); err != nil {
		t.Fatalf("orphan sidecar was removed while the flat lock was held: %v", err)
	}

	if err := unlockASRFlatFile(lockFile); err != nil {
		t.Fatal(err)
	}
	if err := lockFile.Close(); err != nil {
		t.Fatal(err)
	}

	CleanupStaleASRTempDirs(dir)
	if _, err := os.Lstat(sidecar); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan sidecar survived an unlocked sweep: %v", err)
	}
}

// parkASRFlatSidecar simulates a process that parked a weight's deletion
// marker and crashed before replacing the weight, including the journal it
// wrote first.
func parkASRFlatSidecar(t *testing.T, dir, weightName, sidecarContent string) (string, string, asrFlatTxRecord) {
	t.Helper()
	weight := filepath.Join(dir, weightName)
	sidecar := weight + asrDeletePendingMarker
	if err := os.WriteFile(sidecar, []byte(sidecarContent), 0o600); err != nil {
		t.Fatal(err)
	}
	identity, err := newASRWeightIdentity(weight)
	if err != nil {
		t.Fatal(err)
	}
	parked := newASRVerifyFilePath(dir, asrDeletePendingMarker)
	if parked == "" {
		t.Fatal("could not allocate a parked marker path")
	}
	if err := os.Rename(sidecar, parked); err != nil {
		t.Fatal(err)
	}
	record := asrFlatTxRecord{
		Version:         asrFlatTxVersion,
		Phase:           asrFlatTxPhaseParking,
		Target:          weightName,
		Parked:          filepath.Base(parked),
		OriginalSidecar: sidecarContent,
		Size:            identity.size,
		ModTime:         identity.modTime,
		Mode:            identity.mode,
		SHA256:          hex.EncodeToString(identity.sha256[:]),
		FileID:          encodeASRFileIdentity(identity.fileID),
	}
	txPath := newASRFlatTxPath(dir)
	if txPath == "" {
		t.Fatal("could not allocate a transaction record path")
	}
	if err := writeASRFlatTxRecordAt(txPath, record); err != nil {
		t.Fatal(err)
	}
	return weight, parked, record
}

// TestWave4LaneK1dReconcileParkingRecordRestoresExactSidecar covers the crash
// window after a marker is parked but before the replacement weight is
// published: the next reconcile restores the saved original bytes verbatim.
func TestWave4LaneK1dReconcileParkingRecordRestoresExactSidecar(t *testing.T) {
	dir := t.TempDir()
	const weightName = "ggml-english.bin"
	weight := filepath.Join(dir, weightName)
	if err := os.WriteFile(weight, bytes.Repeat([]byte("o"), 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	originalBytes := []byte("pending\n")
	weight, parked, _ := parkASRFlatSidecar(t, dir, weightName, string(originalBytes))
	sidecar := weight + asrDeletePendingMarker
	txPath := asrDirNamesWithPrefix(t, dir, asrFlatTxPrefix)
	if len(txPath) != 1 {
		t.Fatalf("transaction record count = %d (%v), want 1", len(txPath), txPath)
	}

	reconcileASRFlatTransactions(dir)

	restored, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatalf("original marker was not restored: %v", err)
	}
	if !bytes.Equal(restored, originalBytes) {
		t.Fatalf("restored marker = %q, want the exact original bytes %q", restored, originalBytes)
	}
	if _, err := os.Lstat(parked); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("parked marker survived the restore: %v", err)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrFlatTxPrefix); len(names) != 0 {
		t.Fatalf("transaction record survived the restore: %v", names)
	}
	if _, err := os.Lstat(weight); err != nil {
		t.Fatalf("reconcile disturbed the unchanged weight: %v", err)
	}
}

// TestWave4LaneK1dReconcileParkingRecordDropsObsoleteRecord covers the other
// side of the same crash window: when the target no longer matches the saved
// identity, the replacement committed and the obsolete record must be cleaned
// without restoring a marker that could delete the new weight.
func TestWave4LaneK1dReconcileParkingRecordDropsObsoleteRecord(t *testing.T) {
	dir := t.TempDir()
	const weightName = "ggml-english.bin"
	weight := filepath.Join(dir, weightName)
	if err := os.WriteFile(weight, bytes.Repeat([]byte("o"), 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(weight)
	if err != nil {
		t.Fatal(err)
	}
	weight, parked, record := parkASRFlatSidecar(t, dir, weightName, "pending\n")
	sidecar := weight + asrDeletePendingMarker

	// Same size and modification time, different content: only the digest can
	// tell that this is a replacement.
	replacement := bytes.Repeat([]byte("n"), 4096)
	if err := os.WriteFile(weight, replacement, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(weight, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(weight)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != record.Size || after.ModTime().UnixNano() != record.ModTime {
		t.Fatalf("test setup did not preserve metadata: %+v", after)
	}

	reconcileASRFlatTransactions(dir)

	if isRegularFileLstat(sidecar) {
		t.Fatal("obsolete parking record restored a marker over the replacement")
	}
	if _, err := os.Lstat(parked); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("parked marker survived obsolete-record cleanup: %v", err)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrFlatTxPrefix); len(names) != 0 {
		t.Fatalf("transaction record survived obsolete-record cleanup: %v", names)
	}
	if got, err := os.ReadFile(weight); err != nil || !bytes.Equal(got, replacement) {
		t.Fatalf("reconcile disturbed the replacement weight: %v", err)
	}
}

// TestWave4LaneK1dReconcileCommittedRecordCleansParkedMarker covers a crash
// after the replacement committed: the journal retries removing the parked
// marker and then deletes itself.
func TestWave4LaneK1dReconcileCommittedRecordCleansParkedMarker(t *testing.T) {
	dir := t.TempDir()
	const weightName = "ggml-english.bin"
	if err := os.WriteFile(filepath.Join(dir, weightName), bytes.Repeat([]byte("n"), 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	parked := newASRVerifyFilePath(dir, asrDeletePendingMarker)
	if parked == "" {
		t.Fatal("could not allocate a parked marker path")
	}
	if err := os.WriteFile(parked, []byte("pending\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	record := asrFlatTxRecord{
		Version: asrFlatTxVersion,
		Phase:   asrFlatTxPhaseCommitted,
		Target:  weightName,
		Parked:  filepath.Base(parked),
	}
	txPath := newASRFlatTxPath(dir)
	if err := writeASRFlatTxRecordAt(txPath, record); err != nil {
		t.Fatal(err)
	}

	reconcileASRFlatTransactions(dir)

	if _, err := os.Lstat(parked); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("committed journal did not remove the parked marker: %v", err)
	}
	if _, err := os.Lstat(txPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("committed journal record survived: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, weightName)); err != nil {
		t.Fatalf("committed journal disturbed the replacement weight: %v", err)
	}
}

// TestWave4LaneK1dFailedRollbackRecreatesExactSidecarBytes verifies rollback
// restores the exact original marker from memory when renaming the parked copy
// back fails, instead of synthesizing a new identity from the current path.
func TestWave4LaneK1dFailedRollbackRecreatesExactSidecarBytes(t *testing.T) {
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
	originalBytes, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}

	sentinel := errors.New("weight locked")
	oldPublish := asrPublishRenameFn
	t.Cleanup(func() {
		asrPublishRenameFn = oldPublish
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(dst))
		asrDirMu.Unlock()
	})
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

	err = publishASRStage(dir, stage, entries)
	if !errors.Is(err, sentinel) {
		t.Fatalf("publish error = %v, want the publication failure", err)
	}
	restored, readErr := os.ReadFile(sidecar)
	if readErr != nil {
		t.Fatalf("sidecar was not recreated: %v", readErr)
	}
	if !bytes.Equal(restored, originalBytes) {
		t.Fatalf("recreated sidecar differs from the original bytes:\n got %q\nwant %q", restored, originalBytes)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrVerifyPrefix); len(names) != 0 {
		t.Fatalf("rollback left verification files behind: %v", names)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrFlatTxPrefix); len(names) != 0 {
		t.Fatalf("rollback left transaction records behind: %v", names)
	}
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, oldPayload) {
		t.Fatalf("failed publication replaced the old weight: %v", err)
	}
}

// TestWave4LaneK1dPublicationRefusesCorruptSidecar verifies an unparseable
// marker blocks a replacement instead of being parked and restored blindly.
func TestWave4LaneK1dPublicationRefusesCorruptSidecar(t *testing.T) {
	dir := t.TempDir()
	const weightName = "ggml-english.bin"
	stage, entries := flatWeightStage(t, weightName, int(minVerifiedModelWeightBytes))
	dst := filepath.Join(dir, weightName)
	oldPayload := bytes.Repeat([]byte("o"), int(minVerifiedModelWeightBytes))
	if err := os.WriteFile(dst, oldPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	sidecar := dst + asrDeletePendingMarker
	corrupt := []byte(asrWeightTombstoneHeader + "\nsize=oops\n")
	if err := os.WriteFile(sidecar, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		asrDirMu.Lock()
		delete(asrDeferredCleanup, canonicalPath(dst))
		asrDirMu.Unlock()
	})

	err := publishASRStage(dir, stage, entries)
	if err == nil || !strings.Contains(err.Error(), "删除标记已损坏") {
		t.Fatalf("publish over a corrupt marker = %v, want a refusal", err)
	}
	if got, readErr := os.ReadFile(dst); readErr != nil || !bytes.Equal(got, oldPayload) {
		t.Fatalf("refused publication replaced the old weight: %v", readErr)
	}
	if got, readErr := os.ReadFile(sidecar); readErr != nil || !bytes.Equal(got, corrupt) {
		t.Fatalf("refused publication changed the corrupt marker: %v", readErr)
	}
	if _, statErr := os.Lstat(filepath.Join(stage, weightName)); statErr != nil {
		t.Fatalf("refused publication consumed the staged weight: %v", statErr)
	}
	if names := asrDirNamesWithPrefix(t, dir, asrFlatTxPrefix); len(names) != 0 {
		t.Fatalf("refused publication left transaction records: %v", names)
	}
}
