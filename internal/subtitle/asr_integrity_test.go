package subtitle

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestASRDownloadRejectsTinyWeightResponse(t *testing.T) {
	root := t.TempDir()
	client := &http.Client{Transport: providerTestTransport(func(*http.Request) (*http.Response, error) {
		payload := "short response"
		return &http.Response{
			StatusCode: http.StatusOK, ContentLength: int64(len(payload)),
			Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload)),
		}, nil
	})}
	spec := ASRModelSpec{ID: "cantonese", Files: []ASRDownloadFile{
		{RelativePath: "tokens.txt", URL: "https://models.example/tokens"},
		{RelativePath: "model.int8.onnx", URL: "https://models.example/weights"},
	}}
	if _, err := DownloadASRModel(t.Context(), client, spec, root); err == nil || !strings.Contains(err.Error(), "模型权重文件") {
		t.Fatalf("tiny weight with matching Content-Length: %v", err)
	}
	entries := asrModelDirEntries(t, root)
	if len(entries) != 0 {
		t.Fatalf("failed install left entries %+v", entries)
	}
}

func TestASRTinyWeightCannotUseRecordedSizeToAppearInstalled(t *testing.T) {
	root := t.TempDir()
	spec := builtinModel(t, "cantonese")
	dir := modelFixture(t, root, spec.directory, "tokens.txt", "model.int8.onnx")
	if err := os.Truncate(filepath.Join(dir, "model.int8.onnx"), 12); err != nil {
		t.Fatal(err)
	}
	if err := writeASRCompleteMarker(dir); err != nil {
		t.Fatal(err)
	}
	if got := findModelSpec(t, BuiltinASRModelsIn(root), spec.id); got.Installed {
		t.Fatalf("tiny weight with recorded size was selected: %+v", got)
	}
}

// TestASRPinReusesWrittenIdentityForRegularFile pins Wave-6 BY #3: the same
// regular weight was SHA-256 hashed twice under the global write lock. The
// written (Lstat) snapshot already describes the same object, so the target
// identity must reuse it; a symlink still needs its own target capture.
func TestASRPinReusesWrittenIdentityForRegularFile(t *testing.T) {
	root := t.TempDir()
	weight := filepath.Join(root, "model.int8.onnx")
	if err := os.WriteFile(weight, []byte("weights"), 0o600); err != nil {
		t.Fatal(err)
	}
	asrDirMu.Lock()
	rec := captureASRPinRecordLocked(weight)
	asrDirMu.Unlock()
	if rec == nil || !rec.hasWritten || !rec.hasTarget {
		t.Fatalf("pin record = %+v", rec)
	}
	if rec.writtenIdentity != rec.targetIdentity {
		t.Fatalf("regular file target identity was re-captured: written=%+v target=%+v",
			rec.writtenIdentity, rec.targetIdentity)
	}
	if !rec.writtenIdentity.hasSHA {
		t.Fatal("regular weight pin has no digest")
	}

	link := filepath.Join(root, "link.onnx")
	if err := os.Symlink(weight, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	asrDirMu.Lock()
	linkRec := captureASRPinRecordLocked(link)
	asrDirMu.Unlock()
	if linkRec == nil || !linkRec.hasWritten || !linkRec.hasTarget {
		t.Fatalf("symlink pin record = %+v", linkRec)
	}
	if !linkRec.writtenIdentity.isSymlink() {
		t.Fatal("symlink pin captured the target as the written identity")
	}
	if linkRec.targetIdentity.isSymlink() || !linkRec.targetIdentity.hasSHA {
		t.Fatalf("symlink target identity = %+v", linkRec.targetIdentity)
	}
	if linkRec.writtenIdentity == linkRec.targetIdentity {
		t.Fatal("symlink target identity reused the link snapshot")
	}
}

// TestASRPinRecapturesInPlaceRewrite pins Wave-6 W6-4C P2-2: an in-place
// rewrite between the written (Lstat) snapshot and the resolved (Stat)
// snapshot keeps os.SameFile true, so reusing the written snapshot pinned the
// old size and digest of a file that had already changed on disk.
func TestASRPinRecapturesInPlaceRewrite(t *testing.T) {
	root := t.TempDir()
	weight := filepath.Join(root, "model.int8.onnx")
	const before, after = "before", "after truncation"
	if err := os.WriteFile(weight, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	original := asrPinCaptureAfterLstatHook
	t.Cleanup(func() { asrPinCaptureAfterLstatHook = original })
	rewritten := false
	asrPinCaptureAfterLstatHook = func(path string) {
		if path != weight || rewritten {
			return
		}
		rewritten = true
		if err := os.WriteFile(path, []byte(after), 0o600); err != nil {
			t.Errorf("rewrite pinned weight: %v", err)
		}
	}

	asrDirMu.Lock()
	rec := captureASRPinRecordLocked(weight)
	intact := rec != nil && rec.occupantIntactLocked()
	asrDirMu.Unlock()
	if !rewritten {
		t.Fatal("capture hook did not run between the two snapshots")
	}
	if rec == nil || !rec.hasWritten || !rec.hasTarget {
		t.Fatalf("pin record = %+v", rec)
	}
	if rec.writtenIdentity.size != int64(len(before)) {
		t.Fatalf("written size = %d, want %d", rec.writtenIdentity.size, len(before))
	}
	if rec.targetIdentity.size != int64(len(after)) {
		t.Fatalf("target size = %d, want %d (stale written digest was reused)",
			rec.targetIdentity.size, len(after))
	}
	if rec.writtenIdentity == rec.targetIdentity {
		t.Fatal("target identity reused the stale written snapshot")
	}
	if !intact {
		t.Fatal("occupantIntactLocked rejected the rewritten occupant")
	}
}

// TestASRPinRecapturesSameSizeMtimePreservingRewrite pins the case where an
// in-place rewrite between Lstat and Stat keeps the exact same size, mtime and
// mode (for example a same-length overwrite followed by Chtimes). The resolved
// target must be hashed fresh instead of reusing a stale pre-rewrite digest.
func TestASRPinRecapturesSameSizeMtimePreservingRewrite(t *testing.T) {
	root := t.TempDir()
	weight := filepath.Join(root, "model.int8.onnx")
	const before, after = "before", "after!"
	if err := os.WriteFile(weight, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	fixedTime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(weight, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}

	original := asrPinCaptureAfterLstatHook
	t.Cleanup(func() { asrPinCaptureAfterLstatHook = original })
	rewritten := false
	asrPinCaptureAfterLstatHook = func(path string) {
		if path != weight || rewritten {
			return
		}
		rewritten = true
		if err := os.WriteFile(path, []byte(after), 0o600); err != nil {
			t.Errorf("rewrite pinned weight: %v", err)
			return
		}
		if err := os.Chtimes(path, fixedTime, fixedTime); err != nil {
			t.Errorf("restore mtime: %v", err)
		}
	}

	asrDirMu.Lock()
	rec := captureASRPinRecordLocked(weight)
	intact := rec != nil && rec.occupantIntactLocked()
	asrDirMu.Unlock()
	if !rewritten {
		t.Fatal("capture hook did not run between Lstat and Stat")
	}
	if rec == nil || !rec.hasWritten || !rec.hasTarget || !rec.targetIdentity.hasSHA {
		t.Fatalf("pin record = %+v", rec)
	}
	wantSHA := sha256.Sum256([]byte(after))
	if rec.targetIdentity.sha256 != wantSHA {
		t.Fatalf("target sha256 = %x, want %x (stale pre-rewrite digest reused)",
			rec.targetIdentity.sha256, wantSHA)
	}
	if rec.writtenIdentity.sha256 != wantSHA {
		t.Fatalf("written sha256 = %x, want %x", rec.writtenIdentity.sha256, wantSHA)
	}
	if !intact {
		t.Fatal("occupantIntactLocked rejected the rewritten occupant")
	}
}

// TestResolveASRProxiedDownloadIPsKeepsEveryValidatedAddress pins Wave-6 BY #4:
// only the first resolved address was pinned, so an IPv4-only proxy rejected
// the IPv6 answer DNS listed first and the download failed with no fallback.
func TestResolveASRProxiedDownloadIPsKeepsEveryValidatedAddress(t *testing.T) {
	original := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = original })
	asrDownloadLookupIPFn = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{
			{IP: net.ParseIP("2001:4860:4860::8888")},
			{IP: net.ParseIP("8.8.8.8")},
			{IP: net.ParseIP("8.8.8.8")},
		}, nil
	}
	ips, err := resolveASRProxiedDownloadIPs(context.Background(), "models.example")
	if err != nil {
		t.Fatal(err)
	}
	want := []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("2001:4860:4860::8888")}
	if !slices.Equal(ips, want) {
		t.Fatalf("addresses = %v, want %v", ips, want)
	}

	// One private answer still fails the whole name closed.
	asrDownloadLookupIPFn = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("127.0.0.1")}}, nil
	}
	if _, err := resolveASRProxiedDownloadIPs(context.Background(), "models.example"); !errors.Is(err, asrDownloadRestrictedError) {
		t.Fatalf("mixed public/private answer = %v, want restricted error", err)
	}
}

// TestASRProxyConnectRejectsBeforeReadingBody pins Wave-6 W6-4C P2-5: a proxy
// that answers CONNECT with a non-200 status and a Content-Length but holds the
// socket open without sending the body used to block in Body.Close until the
// tunnel deadline, so failover never reached the next validated IP candidate.
func TestASRProxyConnectRejectsBeforeReadingBody(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go func() {
		_, _ = io.WriteString(server, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 1\r\n\r\n")
		// Hold the socket open without ever sending the declared body byte.
		_, _ = io.Copy(io.Discard, server)
	}()
	done := make(chan error, 1)
	go func() { done <- asrProxyConnectResponse(bufio.NewReader(client)) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "HTTP 502") {
			t.Fatalf("CONNECT rejection = %v, want HTTP 502", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("rejected CONNECT body was drained instead of failing over")
	}
}

// TestASRProxyConnect200WithContentLengthDoesNotStall pins RFC 9110 §9.3.6: a
// proxy that returns 200 (or any 2xx) to CONNECT with a positive Content-Length
// immediately switches to tunnel mode after the headers. Closing response.Body
// would stall waiting for declared body bytes or consume buffered tunnel bytes.
func TestASRProxyConnect200WithContentLengthDoesNotStall(t *testing.T) {
	t.Run("no_body_sent", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		go func() {
			_, _ = io.WriteString(server, "HTTP/1.1 200 Connection Established\r\nContent-Length: 16\r\n\r\n")
			_, _ = io.Copy(io.Discard, server)
		}()
		done := make(chan error, 1)
		go func() { done <- asrProxyConnectResponse(bufio.NewReader(client)) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("CONNECT 200 with Content-Length failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("CONNECT 200 with Content-Length stalled draining body")
		}
	})

	t.Run("preserves_buffered_tunnel_bytes", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		const tunnelPayload = "TUNNEL-HANDSHAKE"
		go func() {
			_, _ = io.WriteString(server, "HTTP/1.1 200 Connection Established\r\nContent-Length: 16\r\n\r\n"+tunnelPayload)
			_, _ = io.Copy(io.Discard, server)
		}()
		reader := bufio.NewReader(client)
		done := make(chan error, 1)
		go func() { done <- asrProxyConnectResponse(reader) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("CONNECT 200 with Content-Length failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("CONNECT 200 with Content-Length stalled")
		}
		buf := make([]byte, len(tunnelPayload))
		if _, err := io.ReadFull(reader, buf); err != nil {
			t.Fatalf("read tunnel bytes after CONNECT: %v", err)
		}
		if string(buf) != tunnelPayload {
			t.Fatalf("tunnel bytes = %q, want %q", string(buf), tunnelPayload)
		}
	})
}

// countingReadCloser counts Close calls so a double close is observable.
type countingReadCloser struct {
	closes int32
}

func (c *countingReadCloser) Read([]byte) (int, error) { return 0, io.EOF }

func (c *countingReadCloser) Close() error {
	atomic.AddInt32(&c.closes, 1)
	return nil
}

// TestASRPinnedProxyRoundTripClosesBodyOnce pins Wave-6 W6-4C P3-2: a failed
// proxied RoundTrip was followed by closeASRRequestBody, but http.Transport
// owns and closes the request body as soon as RoundTrip runs, so the caller's
// body saw two Close calls.
func TestASRPinnedProxyRoundTripClosesBodyOnce(t *testing.T) {
	original := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = original })
	asrDownloadLookupIPFn = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
	}
	proxy, err := url.Parse("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	transport := newASRPinnedProxyTransport(nil, func(*http.Request) (*url.URL, error) {
		return proxy, nil
	}, &http.Transport{})
	body := &countingReadCloser{}
	req, err := http.NewRequest(http.MethodPost, "https://models.example/weights", body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transport.RoundTrip(req); err == nil {
		t.Fatal("proxied request to a closed port succeeded")
	}
	if got := atomic.LoadInt32(&body.closes); got != 1 {
		t.Fatalf("request body closed %d times, want 1", got)
	}
}

// TestASRDownloadTrimsManifestURL pins Wave-6 BY #5: validation trims file.URL
// but the request used the raw value, so a manifest URL with surrounding
// whitespace passed validation and then failed when the request was built.
func TestASRDownloadTrimsManifestURL(t *testing.T) {
	payload := bytes.Repeat([]byte("w"), int(minVerifiedModelWeightBytes))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/wave6-trim.bin" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	spec := ASRModelSpec{ID: "wave6-trim", Files: []ASRDownloadFile{{
		RelativePath: "wave6-trim.bin",
		URL:          " " + srv.URL + "/wave6-trim.bin\n",
		Size:         int64(len(payload)),
	}}}
	dir, err := DownloadASRModel(t.Context(), srv.Client(), spec, t.TempDir())
	if err != nil {
		t.Fatalf("download with padded URL: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "wave6-trim.bin")); err != nil {
		t.Fatalf("published weight: %v", err)
	}
}

func TestASRStartupSweepReapsAbandonedDirectory(t *testing.T) {
	root := t.TempDir()
	orphan := modelFixture(t, root, ".kankan-asr-reap-123-1", "model.int8.onnx")
	oldStage := modelFixture(t, root, ".tmp-asr-stage-123", "tokens.txt")
	freshStage := modelFixture(t, root, ".tmp-asr-stage-124", "tokens.txt")
	unrelated := modelFixture(t, root, ".kankan-asr-reap-manual", "tokens.txt")
	inUse := modelFixture(t, root, "pending", "tokens.txt")
	old := time.Now().Add(-2 * asrStaleStageMaxAge)
	for _, path := range []string{oldStage, filepath.Join(oldStage, "tokens.txt")} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	asrDirMu.Lock()
	activeReap, moved := vacateASRPathLocked(inUse)
	asrDirMu.Unlock()
	if !moved {
		t.Fatalf("could not vacate fixture %s", inUse)
	}
	defer reapASRDir(activeReap)

	BuiltinASRModelsIn(root)
	for _, gone := range []string{orphan, oldStage} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("abandoned path %q remains: %v", gone, err)
		}
	}
	for _, keep := range []string{freshStage, unrelated, activeReap} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("expected %q to be preserved: %v", keep, err)
		}
	}
}
