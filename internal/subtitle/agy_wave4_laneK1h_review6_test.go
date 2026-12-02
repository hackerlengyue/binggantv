package subtitle

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestWave4LaneK1hPinnedDeleteValidatesExistingSidecar covers review 6 finding
// 1: a pinned deletion used to overwrite whatever sidecar already sat at the
// marker path with a fresh valid v2 marker, so a corrupt, mismatched or
// non-regular marker was laundered into an authorization to delete the weight
// at unpin. Every such marker must fail closed and stay byte-for-byte intact.
func TestWave4LaneK1hPinnedDeleteValidatesExistingSidecar(t *testing.T) {
	payload := bytes.Repeat([]byte("w"), 8192)
	cases := []struct {
		name   string
		plant  func(t *testing.T, weight, sidecar string)
		verify func(t *testing.T, sidecar string, before []byte)
	}{
		{
			name: "corrupt marker",
			plant: func(t *testing.T, _, sidecar string) {
				t.Helper()
				if err := os.WriteFile(sidecar, []byte("not-a-marker\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "mismatched versioned marker",
			plant: func(t *testing.T, weight, sidecar string) {
				t.Helper()
				info, err := os.Stat(weight)
				if err != nil {
					t.Fatal(err)
				}
				content := fmt.Sprintf("%s\nsize=%d\nmtime=%d\nmode=%d\nsha256=%x\n",
					asrWeightTombstoneHeader, info.Size()+1, info.ModTime().UnixNano(),
					uint32(info.Mode()), make([]byte, 32))
				if err := os.WriteFile(sidecar, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink marker",
			plant: func(t *testing.T, _, sidecar string) {
				t.Helper()
				target := sidecar + ".target"
				if err := os.WriteFile(target, []byte("pending\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, sidecar); err != nil {
					t.Skipf("symlink unsupported: %v", err)
				}
			},
			verify: func(t *testing.T, sidecar string, _ []byte) {
				t.Helper()
				info, err := os.Lstat(sidecar)
				if err != nil {
					t.Fatalf("pinned delete removed the symlink marker: %v", err)
				}
				if info.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("pinned delete replaced the symlink marker with %v", info.Mode())
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			weight := filepath.Join(dir, "ggml-english.bin")
			if err := os.WriteFile(weight, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			asrDirMu.Lock()
			pinASRPathLocked(weight)
			asrDirMu.Unlock()
			clearASRPinState(t, weight)

			sidecar := weight + asrDeletePendingMarker
			tc.plant(t, weight, sidecar)
			before, err := os.ReadFile(sidecar)
			if err != nil {
				t.Fatalf("read planted marker: %v", err)
			}

			if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err == nil {
				t.Fatal("pinned delete accepted an untrusted existing marker")
			}

			if tc.verify != nil {
				tc.verify(t, sidecar, before)
			} else {
				after, readErr := os.ReadFile(sidecar)
				if readErr != nil {
					t.Fatalf("pinned delete removed the existing marker: %v", readErr)
				}
				if !bytes.Equal(after, before) {
					t.Fatalf("pinned delete overwrote the existing marker:\n got %q\nwant %q", after, before)
				}
			}
			if _, statErr := os.Lstat(weight); statErr != nil {
				t.Fatalf("pinned delete removed the weight: %v", statErr)
			}

			unpinASRModelDir(weight)
			got, readErr := os.ReadFile(weight)
			if readErr != nil || !bytes.Equal(got, payload) {
				t.Fatalf("unpin deleted the weight guarded by an untrusted marker: %v", readErr)
			}
		})
	}
}

// TestWave4LaneK1hAliasPinBlocksFlatWeightDeletion covers review 6 finding 2:
// a session can pin a weight through a hardlink (or, on a case-insensitive
// filesystem, a differently cased name) while deletion targets the canonical
// spelling. String-only pin lookup misses it and unlinks the actively pinned
// inode; OS file identity must keep the deletion deferred until unpin.
func TestWave4LaneK1hAliasPinBlocksFlatWeightDeletion(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	alias := filepath.Join(dir, "session-weight-alias.bin")
	payload := bytes.Repeat([]byte("w"), 8192)
	if err := os.WriteFile(weight, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(weight, alias); err != nil {
		t.Fatalf("create hardlink alias: %v", err)
	}

	asrDirMu.Lock()
	pinASRPathLocked(alias)
	asrDirMu.Unlock()
	clearASRPinState(t, alias)

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err != nil {
		t.Fatalf("DeleteASRModelIn: %v", err)
	}
	if _, err := os.Lstat(weight); err != nil {
		t.Fatalf("deletion unlinked the weight pinned through an alias: %v", err)
	}
	if !isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("deletion of an alias-pinned weight was not queued")
	}

	unpinASRModelDir(alias)
	if _, err := os.Lstat(weight); !os.IsNotExist(err) {
		t.Fatalf("deferred alias-pinned weight survived unpin: %v", err)
	}
}

// TestWave4LaneK1hFlatPublicationRejectsUnsafeModelRoot covers review 6 finding
// 3: flat publication acquired the model-root OS lock and ran journal recovery
// without validating the root, and a symlink resolving to "/" passed
// asrValidModelRoot. Both must fail closed before any lock or journal is
// touched.
func TestWave4LaneK1hFlatPublicationRejectsUnsafeModelRoot(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	lockPath := filepath.Join(dir, asrFlatLockName)
	stage, entries := flatWeightStage(t, "ggml-english.bin", 8192)

	if err := publishASRStage(".", stage, entries); err == nil {
		t.Fatal("flat publication accepted \".\" as a model root")
	}
	if pathExistsLstat(lockPath) {
		t.Fatal("flat publication created the model-root lock in the working directory")
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, asrFlatTxPrefix+"*.json")); len(matches) != 0 {
		t.Fatalf("flat publication created journal records in the working directory: %v", matches)
	}
	called := false
	if err := withASRFlatLock(".", func() error { called = true; return nil }); err == nil || called {
		t.Fatal("withASRFlatLock accepted \".\" as a model root")
	}
	if pathExistsLstat(lockPath) {
		t.Fatal("withASRFlatLock created the model-root lock in the working directory")
	}

	link := filepath.Join(dir, "root-link")
	if err := os.Symlink(string(filepath.Separator), link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if root, ok := asrValidModelRoot(link); ok {
		t.Fatalf("asrValidModelRoot(%q) = %q, true; want a symlink to the filesystem root rejected", link, root)
	}
	// Neither the sweep nor publication may reach the root through the link.
	CleanupStaleASRTempDirs(link)
	reconcileASRFlatTransactions(link)
	if err := publishASRStage(link, stage, entries); err == nil {
		t.Fatal("flat publication accepted a symlink to the filesystem root")
	}
}

// TestWave4LaneK1hRepinHashesCurrentBytes covers review 6 finding 4: the old
// cross-pin digest cache keyed on size, mtime, mode and file identity, all of
// which survive a truncating in-place rewrite followed by Chtimes. A second pin
// inherited the stale digest, the pinned identity check treated the live weight
// as a replacement, and the queued deletion silently vanished. A fresh pin must
// always hash the bytes on disk, so the current weight is queued and removed at
// unpin.
func TestWave4LaneK1hRepinHashesCurrentBytes(t *testing.T) {
	dir := t.TempDir()
	weight := filepath.Join(dir, "ggml-english.bin")
	payloadA := bytes.Repeat([]byte("a"), 8192)
	payloadB := bytes.Repeat([]byte("b"), len(payloadA))
	if err := os.WriteFile(weight, payloadA, 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(weight)
	if err != nil {
		t.Fatal(err)
	}

	asrDirMu.Lock()
	pinASRPathLocked(weight)
	asrDirMu.Unlock()
	unpinASRModelDir(weight)

	// Rewrite in place: truncating write keeps the inode, Chtimes restores the
	// exact modification time, and the mode is unchanged.
	if err := os.WriteFile(weight, payloadB, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(weight, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(weight)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || after.Size() != before.Size() ||
		!after.ModTime().Equal(before.ModTime()) || after.Mode() != before.Mode() {
		t.Fatalf("test setup did not preserve stat identity: before=%+v after=%+v", before, after)
	}

	asrDirMu.Lock()
	pinASRPathLocked(weight)
	asrDirMu.Unlock()
	clearASRPinState(t, weight)

	if err := DeleteASRModelIn(ASRModelSpec{ID: "english"}, dir); err != nil {
		t.Fatalf("DeleteASRModelIn: %v", err)
	}
	if !isRegularFileLstat(weight + asrDeletePendingMarker) {
		t.Fatal("current weight was not queued for deletion after re-pin")
	}

	unpinASRModelDir(weight)
	if _, err := os.Lstat(weight); !os.IsNotExist(err) {
		t.Fatalf("unpin did not delete the current weight: %v", err)
	}
}

// TestWave4LaneK1hProxyConnectHeaderBoundedBySetupDeadline covers review 6
// finding 5: GetProxyConnectHeader received the raw request context, which has
// no deadline when the caller uses context.Background(). A callback that waits
// on cancellation could block far past the tunnel setup deadline even after the
// socket deadline expired. The callback must observe the setup-bounded context
// and let Do return promptly.
func TestWave4LaneK1hProxyConnectHeaderBoundedBySetupDeadline(t *testing.T) {
	oldTimeout := asrProxyTunnelTimeout
	asrProxyTunnelTimeout = 100 * time.Millisecond
	t.Cleanup(func() { asrProxyTunnelTimeout = oldTimeout })
	oldLookup := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = oldLookup })
	asrDownloadLookupIPFn = asrProxyPublicLookup

	proxyURL, pool, _ := newASRDynamicHeaderProxy(t)
	callbackElapsed := make(chan time.Duration, 1)
	client := &http.Client{Transport: &http.Transport{
		Proxy:           func(*http.Request) (*url.URL, error) { return proxyURL, nil },
		TLSClientConfig: &tls.Config{RootCAs: pool},
		GetProxyConnectHeader: func(ctx context.Context, _ *url.URL, _ string) (http.Header, error) {
			start := time.Now()
			select {
			case <-ctx.Done():
				callbackElapsed <- time.Since(start)
				return nil, ctx.Err()
			case <-time.After(5 * time.Second):
				// The test-side fallback keeps the broken build from hanging
				// the whole test binary; the assertions below still fail.
				callbackElapsed <- -1
				return http.Header{}, nil
			}
		},
	}}
	clientForURL, cleanup, err := asrDownloadClient(client)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	endpoint, err := url.Parse("https://example.com/model.tar.bz2")
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, endpoint.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := clientForURL(endpoint).Do(req); err == nil {
		t.Fatal("blocked GetProxyConnectHeader unexpectedly completed the download")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Do returned after %v; the connect-header callback escaped the setup deadline", elapsed)
	}
	select {
	case elapsed := <-callbackElapsed:
		if elapsed < 0 {
			t.Fatal("GetProxyConnectHeader context was never canceled at the setup deadline")
		}
		if elapsed > 3*time.Second {
			t.Fatalf("connect-header context cancelled after %v, want the setup deadline", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("connect-header callback never observed its context")
	}
}
