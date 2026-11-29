package player

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// r58cxManifest renders a VOD media playlist with n distinct segments.
func r58cxManifest(segments int, prefix string) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n")
	for i := 0; i < segments; i++ {
		fmt.Fprintf(&b, "#EXTINF:2.0,\n%s-%05d.ts\n", prefix, i)
	}
	return b.String()
}

// Codex P1-9: the relay must publish one upstream manifest as an atomic target batch.
// A manifest that cannot fit the registry returns 502 instead of HTTP 200 with its early
// segments already evicted, while a normal manifest keeps every segment resolvable.
func TestRound58CodexRelayHLSManifestRegistrationIsAtomic(t *testing.T) {
	const normalSegments = 4
	normalManifest := r58cxManifest(normalSegments, "seg")
	// The proxy registry holds maxHLSProxyTargets (4096) entries including the pinned root
	// of this session, so a 4096-segment VOD manifest can never fit beside it.
	oversizedManifest := r58cxManifest(4096, "vod")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vod/normal.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, normalManifest)
		case "/vod/oversized.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, oversizedManifest)
		default:
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = io.WriteString(w, "SEG:"+strings.TrimSuffix(path.Base(r.URL.Path), path.Ext(r.URL.Path)))
		}
	}))
	defer upstream.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	// Loopback fetches must never consult an ambient system proxy.
	direct := &http.Client{Transport: &http.Transport{Proxy: nil}}
	start := func(manifest string) *Session {
		t.Helper()
		sess, err := relay.StartHTTPProxySession(context.Background(), StreamOptions{
			URL:                upstream.URL + "/vod/" + manifest,
			HTTPClient:         upstream.Client(),
			DisableSystemProxy: true,
			Timeout:            5 * time.Second,
		})
		if err != nil {
			t.Fatalf("StartHTTPProxySession(%s): %v", manifest, err)
		}
		t.Cleanup(sess.Stop)
		return sess
	}

	sess := start("normal.m3u8")
	resp, err := direct.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET relay manifest: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read relay manifest: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("normal manifest status = %d (%s), want 200", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	base, err := url.Parse(sess.LocalURL)
	if err != nil {
		t.Fatalf("parse relay URL: %v", err)
	}
	segments := 0
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		ref, err := url.Parse(line)
		if err != nil {
			t.Fatalf("parse rewritten segment %q: %v", line, err)
		}
		segResp, err := direct.Get(base.ResolveReference(ref).String())
		if err != nil {
			t.Fatalf("GET rewritten segment %d: %v", segments, err)
		}
		segBody, _ := io.ReadAll(segResp.Body)
		_ = segResp.Body.Close()
		if segResp.StatusCode != http.StatusOK {
			t.Fatalf("rewritten segment %d status = %d (%s), want 200", segments, segResp.StatusCode, strings.TrimSpace(string(segBody)))
		}
		if !strings.HasPrefix(string(segBody), "SEG:seg-") {
			t.Fatalf("rewritten segment %d body = %q, want the upstream segment payload", segments, segBody)
		}
		segments++
	}
	if segments != normalSegments {
		t.Fatalf("rewritten manifest resolves %d segments, want %d", segments, normalSegments)
	}

	big := start("oversized.m3u8")
	bigResp, err := direct.Get(big.LocalURL)
	if err != nil {
		t.Fatalf("GET oversized manifest: %v", err)
	}
	bigBody, _ := io.ReadAll(bigResp.Body)
	_ = bigResp.Body.Close()
	if bigResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("oversized manifest status = %d (%s), want 502", bigResp.StatusCode, strings.TrimSpace(string(bigBody)))
	}
}

// TestRound58CodexLocalHLSByteAccounting reproduces the ranged/HEAD segment
// accounting bug: a 10-byte 206 response recorded the whole 1 MiB file as
// transferred, and a HEAD probe counted it again. Transferred bytes must equal
// the response body bytes actually written.
func TestRound58CodexLocalHLSByteAccounting(t *testing.T) {
	dir := t.TempDir()
	segment := bytes.Repeat([]byte("h"), 1<<20)
	if err := os.WriteFile(filepath.Join(dir, "seg_00000.ts"), segment, 0o600); err != nil {
		t.Fatal(err)
	}
	relay := NewRelayServer(false)
	defer relay.Close()
	sess := &Session{tempDir: dir}
	relay.sessions["acct"] = sess

	ranged := httptest.NewRecorder()
	rangeReq := httptest.NewRequest(http.MethodGet, "/hls/acct/seg_00000.ts", nil)
	rangeReq.Header.Set("Range", "bytes=0-9")
	relay.handleLocalHLS(ranged, rangeReq)
	if ranged.Code != http.StatusPartialContent {
		t.Fatalf("ranged status = %d, want 206", ranged.Code)
	}
	if got := ranged.Body.Len(); got != 10 {
		t.Fatalf("ranged body = %d bytes, want 10", got)
	}
	if got := sess.TotalBytes(); got != 10 {
		t.Fatalf("bytes recorded for a 10-byte 206 = %d, want 10", got)
	}

	head := httptest.NewRecorder()
	relay.handleLocalHLS(head, httptest.NewRequest(http.MethodHead, "/hls/acct/seg_00000.ts", nil))
	if head.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", head.Code)
	}
	if head.Body.Len() != 0 {
		t.Fatalf("HEAD body = %d bytes, want 0", head.Body.Len())
	}
	if got := sess.TotalBytes(); got != 10 {
		t.Fatalf("HEAD added %d transferred bytes, want 0", got-10)
	}
}
