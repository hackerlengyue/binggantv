package player

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestPreOpenParkedStreamRangeConcurrencyAndLifecycle covers the three P1/P2
// pre-open proxy concurrency invariants:
//  1. A concurrent range request racing a full GET cannot truncate the full GET.
//  2. Stopping the session right after spooling cannot panic the range handler.
//  3. Canceling a range request while the origin stalls does not block the
//     follow-up full GET from receiving headers and flushing the saved prefix.
func TestPreOpenParkedStreamRangeConcurrencyAndLifecycle(t *testing.T) {
	t.Run("concurrent range request cannot truncate full playback GET", func(t *testing.T) {
		payload := make([]byte, 4096)
		for i := range payload {
			payload[i] = byte(i % 251)
		}
		payload[0], payload[188], payload[376] = 0x47, 0x47, 0x47

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		t.Cleanup(origin.Close)

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                origin.URL + "/stream.ts",
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		probeResp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(probeResp.Body)
		_ = probeResp.Body.Close()
		sess.EndPreOpenProbe()

		// Fire a range request and a full GET concurrently against the parked stream.
		var wg sync.WaitGroup
		var fullBody []byte
		var fullStatus int
		var fullErr error

		wg.Add(2)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
			req.Header.Set("Range", "bytes=1024-2047")
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_, _ = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
			}
		}()
		go func() {
			defer wg.Done()
			resp, err := http.Get(sess.LocalURL)
			if err != nil {
				fullErr = err
				return
			}
			fullStatus = resp.StatusCode
			fullBody, fullErr = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}()
		wg.Wait()

		if fullErr != nil || fullStatus != http.StatusOK {
			t.Fatalf("full GET failed: status=%d err=%v", fullStatus, fullErr)
		}
		if !bytes.Equal(fullBody, payload) {
			t.Fatalf("full GET truncated/corrupted: got %d bytes, want %d bytes", len(fullBody), len(payload))
		}
	})

	t.Run("session Stop immediately after range spool does not panic", func(t *testing.T) {
		payload := make([]byte, 4096)
		payload[0], payload[188], payload[376] = 0x47, 0x47, 0x47
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		t.Cleanup(origin.Close)

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                origin.URL + "/stream.ts",
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}

		sess.BeginPreOpenProbe()
		probeResp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(probeResp.Body)
		_ = probeResp.Body.Close()
		sess.EndPreOpenProbe()

		// Directly exercise serveSpoolRange followed by Stop before reading headers.
		sess.mu.Lock()
		var entry *preOpenCachedResponse
		for _, e := range sess.preOpenCache {
			entry = e
		}
		sess.mu.Unlock()
		if entry == nil {
			t.Fatal("expected parked entry in preOpenCache")
		}
		slice, hdr, _, ok := entry.serveSpoolRange(t.Context(), 0, 1023)
		if !ok || len(slice) != 1024 || hdr == nil {
			t.Fatalf("serveSpoolRange failed: ok=%v len=%d hdr=%v", ok, len(slice), hdr)
		}
		// Teardown right before writing headers must not panic or invalidate hdr.
		sess.Stop()
		if got := hdr.Get("Content-Type"); got != "video/mp2t" {
			t.Fatalf("captured header lost Content-Type after Stop: %q", got)
		}
	})

	t.Run("canceled range on stalled origin lets follow-up full GET flush prefix immediately", func(t *testing.T) {
		firstChunk := make([]byte, 1024)
		firstChunk[0], firstChunk[188], firstChunk[376] = 0x47, 0x47, 0x47
		restChunk := bytes.Repeat([]byte{0x47}, 1024)
		releaseOrigin := make(chan struct{})

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(firstChunk)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-releaseOrigin:
				_, _ = w.Write(restChunk)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(func() {
			select {
			case <-releaseOrigin:
			default:
				close(releaseOrigin)
			}
			origin.Close()
		})

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                origin.URL + "/stalled.ts",
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		probeResp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(probeResp.Body)
		_ = probeResp.Body.Close()
		sess.EndPreOpenProbe()

		// Start a range request beyond the first 1024 bytes, then cancel it while stalled.
		rangeCtx, cancelRange := context.WithTimeout(t.Context(), 80*time.Millisecond)
		defer cancelRange()
		rangeReq, _ := http.NewRequestWithContext(rangeCtx, http.MethodGet, sess.LocalURL, nil)
		rangeReq.Header.Set("Range", "bytes=0-2047")
		_, _ = http.DefaultClient.Do(rangeReq)

		// Follow-up full GET must receive 200 headers and the 1024 saved prefix bytes
		// promptly WITHOUT waiting for releaseOrigin.
		fullCtx, cancelFull := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancelFull()
		fullReq, _ := http.NewRequestWithContext(fullCtx, http.MethodGet, sess.LocalURL, nil)
		respCh := make(chan *http.Response, 1)
		errCh := make(chan error, 1)
		go func() {
			resp, err := http.DefaultClient.Do(fullReq)
			if err != nil {
				errCh <- err
				return
			}
			respCh <- resp
		}()

		var fullResp *http.Response
		select {
		case err := <-errCh:
			t.Fatalf("full GET failed: %v", err)
		case fullResp = <-respCh:
		case <-time.After(400 * time.Millisecond):
			t.Fatal("full GET blocked waiting for headers after canceled range request")
		}
		defer fullResp.Body.Close()
		if fullResp.StatusCode != http.StatusOK {
			t.Fatalf("full GET status = %d, want 200", fullResp.StatusCode)
		}

		// Read the already-saved first 1024 bytes BEFORE releasing the stalled origin.
		gotPrefix := make([]byte, len(firstChunk))
		readDone := make(chan error, 1)
		go func() {
			_, err := io.ReadFull(fullResp.Body, gotPrefix)
			readDone <- err
		}()
		select {
		case err := <-readDone:
			if err != nil {
				t.Fatalf("reading saved prefix failed: %v", err)
			}
		case <-time.After(400 * time.Millisecond):
			t.Fatal("full GET failed to flush saved prefix while origin remained stalled")
		}
		if !bytes.Equal(gotPrefix, firstChunk) {
			t.Fatal("saved prefix bytes did not match")
		}

		// Release origin and verify the full remainder streams through cleanly with zero loss.
		close(releaseOrigin)
		gotRest, err := io.ReadAll(fullResp.Body)
		if err != nil {
			t.Fatalf("reading remainder failed: %v", err)
		}
		if !bytes.Equal(gotRest, restChunk) {
			t.Fatalf("remainder len = %d, want %d", len(gotRest), len(restChunk))
		}
	})

	t.Run("custom RoundTripper returning nil Response.Request does not crash pre-open", func(t *testing.T) {
		const playlist = "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n#EXT-X-ENDLIST\n"
		nilReqClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				hdr.Set("Content-Type", "application/vnd.apple.mpegurl")
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        hdr,
					Body:          io.NopCloser(bytes.NewBufferString(playlist)),
					ContentLength: int64(len(playlist)),
					Request:       nil, // intentionally nil
				}, nil
			}),
		}

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                "http://127.0.0.1:9/live.m3u8",
			DisableSystemProxy: true,
			HTTPClient:         nilReqClient,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		resp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatalf("pre-open GET failed: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		sess.EndPreOpenProbe()
		if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("#EXT-X-ENDLIST")) {
			t.Fatalf("pre-open response = %d %q, want 200 #EXT-X-ENDLIST", resp.StatusCode, string(body))
		}
	})

	t.Run("full GET falls back to fresh origin GET when earlier canceled range left spoolErr", func(t *testing.T) {
		payload := make([]byte, 4096)
		for i := range payload {
			payload[i] = byte(i % 251)
		}
		payload[0], payload[188], payload[376] = 0x47, 0x47, 0x47

		var hits atomic.Int32
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			w.Header().Set("Content-Type", "video/mp2t")
			if n == 1 {
				// First request: write 1024 bytes, then hijack and close abruptly so spool gets unexpected EOF.
				w.Header().Set("Content-Length", "4096")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(payload[:1024])
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				time.Sleep(80 * time.Millisecond)
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
					}
				}
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		t.Cleanup(origin.Close)

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                origin.URL + "/rec.ts",
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		pResp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(pResp.Body)
		_ = pResp.Body.Close()
		sess.EndPreOpenProbe()

		// Trigger range spool, cancel before origin drops, then wait for spoolErr to land.
		rangeCtx, cancelRange := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancelRange()
		rReq, _ := http.NewRequestWithContext(rangeCtx, http.MethodGet, sess.LocalURL, nil)
		rReq.Header.Set("Range", "bytes=0-2047")
		_, _ = http.DefaultClient.Do(rReq)

		// Wait briefly for the background spool to observe the abrupt upstream drop.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			sess.mu.Lock()
			var entry *preOpenCachedResponse
			for _, e := range sess.preOpenCache {
				entry = e
			}
			sess.mu.Unlock()
			if entry != nil {
				entry.mu.Lock()
				hasErr := entry.spoolErr != nil
				entry.mu.Unlock()
				if hasErr {
					break
				}
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Subsequent full GET must discard the errored parked response and fetch fresh complete 4096 bytes.
		fullResp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatalf("full GET failed: %v", err)
		}
		got, err := io.ReadAll(fullResp.Body)
		_ = fullResp.Body.Close()
		if err != nil || fullResp.StatusCode != http.StatusOK {
			t.Fatalf("full GET = %d err=%v, want 200 nil", fullResp.StatusCode, err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("full GET got %d bytes, want complete %d bytes", len(got), len(payload))
		}
	})

	t.Run("parked cache honors If-Range and returns full 200 when ETag mismatches", func(t *testing.T) {
		payload := make([]byte, 2048)
		for i := range payload {
			payload[i] = byte(i % 251)
		}
		payload[0], payload[188], payload[376] = 0x47, 0x47, 0x47

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("ETag", `"current"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		t.Cleanup(origin.Close)

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                origin.URL + "/etag.ts",
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		pResp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(pResp.Body)
		_ = pResp.Body.Close()
		sess.EndPreOpenProbe()

		// Matching If-Range serves 206 (2 bytes) without consuming the parked stream.
		matchReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		matchReq.Header.Set("Range", "bytes=0-1")
		matchReq.Header.Set("If-Range", `"current"`)
		matchResp, err := http.DefaultClient.Do(matchReq)
		if err != nil {
			t.Fatal(err)
		}
		matchBody, _ := io.ReadAll(matchResp.Body)
		_ = matchResp.Body.Close()
		if matchResp.StatusCode != http.StatusPartialContent || len(matchBody) != 2 {
			t.Fatalf("matching If-Range = %d len=%d, want 206 len=2", matchResp.StatusCode, len(matchBody))
		}

		// Stale If-Range ignores Range and serves full 200 representation.
		staleReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		staleReq.Header.Set("Range", "bytes=0-1")
		staleReq.Header.Set("If-Range", `"stale"`)
		staleResp, err := http.DefaultClient.Do(staleReq)
		if err != nil {
			t.Fatal(err)
		}
		staleBody, _ := io.ReadAll(staleResp.Body)
		_ = staleResp.Body.Close()
		if staleResp.StatusCode != http.StatusOK || !bytes.Equal(staleBody, payload) {
			t.Fatalf("stale If-Range = %d len=%d, want 200 len=%d", staleResp.StatusCode, len(staleBody), len(payload))
		}
	})

	t.Run("panicking body inside runSpool recovers, closes body, and wakes waiters", func(t *testing.T) {
		var closed atomic.Bool
		var calls atomic.Int32
		panicClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				hdr.Set("Content-Type", "video/mp2t")
				if calls.Add(1) == 1 {
					return &http.Response{
						StatusCode:    http.StatusOK,
						Header:        hdr,
						Body:          &panicAfterPrefixBody{prefix: bytes.Repeat([]byte{0x47}, 564), closed: &closed},
						ContentLength: 4096,
						Request:       req,
					}, nil
				}
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        hdr,
					Body:          io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{0x47}, 2048))),
					ContentLength: 2048,
					Request:       req,
				}, nil
			}),
		}

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                "http://127.0.0.1:9/panic-spool.ts",
			DisableSystemProxy: true,
			HTTPClient:         panicClient,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		pResp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(pResp.Body)
		_ = pResp.Body.Close()
		sess.EndPreOpenProbe()

		rReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		rReq.Header.Set("Range", "bytes=0-2047")
		rResp, err := http.DefaultClient.Do(rReq)
		if err != nil {
			t.Fatalf("range GET after spool panic failed: %v", err)
		}
		_, _ = io.ReadAll(rResp.Body)
		_ = rResp.Body.Close()
		if !closed.Load() {
			t.Fatal("panicking spool body was never closed")
		}
	})

	t.Run("fixed-length full GET resolves in-flight spool error before committing 200 headers", func(t *testing.T) {
		payload := make([]byte, 4096)
		for i := range payload {
			payload[i] = byte(i % 251)
		}
		payload[0], payload[188], payload[376] = 0x47, 0x47, 0x47

		var hits atomic.Int32
		dropFirst := make(chan struct{})
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				w.Header().Set("Content-Type", "video/mp2t")
				w.Header().Set("Content-Length", "4096")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(payload[:1024])
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				<-dropFirst
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
					}
				}
				return
			}
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Length", "4096")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		t.Cleanup(origin.Close)

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                origin.URL + "/fixed.ts",
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		pResp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(pResp.Body)
		_ = pResp.Body.Close()
		sess.EndPreOpenProbe()

		// Start range beyond 1024 and cancel while spool read is blocked on dropFirst.
		rCtx, cancelR := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancelR()
		rReq, _ := http.NewRequestWithContext(rCtx, http.MethodGet, sess.LocalURL, nil)
		rReq.Header.Set("Range", "bytes=0-2047")
		_, _ = http.DefaultClient.Do(rReq)

		// Start full GET while spool read is still blocked, then close first origin early.
		fullDone := make(chan struct{})
		var fullBody []byte
		var fullStatus int
		var fullErr error
		go func() {
			defer close(fullDone)
			resp, err := http.Get(sess.LocalURL)
			if err != nil {
				fullErr = err
				return
			}
			fullStatus = resp.StatusCode
			fullBody, fullErr = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}()
		time.Sleep(40 * time.Millisecond)
		close(dropFirst)
		<-fullDone

		if fullErr != nil || fullStatus != http.StatusOK {
			t.Fatalf("full GET failed: status=%d err=%v", fullStatus, fullErr)
		}
		if !bytes.Equal(fullBody, payload) {
			t.Fatalf("full GET got %d bytes, want complete %d bytes", len(fullBody), len(payload))
		}
		if got := hits.Load(); got != 2 {
			t.Fatalf("origin hits = %d, want 2 (fresh fallback after dropped spool)", got)
		}
	})

	t.Run("custom transport with nil Response.Request across redirect rewrites relative HLS segment against final URL", func(t *testing.T) {
		const mediaPlaylist = "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n#EXT-X-ENDLIST\n"
		var segReqPath atomic.Value
		redirClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/entry.m3u8":
					hdr := make(http.Header)
					hdr.Set("Location", "/archive/index.m3u8")
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     hdr,
						Body:       io.NopCloser(bytes.NewReader(nil)),
						Request:    nil,
					}, nil
				case "/archive/index.m3u8":
					hdr := make(http.Header)
					hdr.Set("Content-Type", "application/vnd.apple.mpegurl")
					return &http.Response{
						StatusCode:    http.StatusOK,
						Header:        hdr,
						Body:          io.NopCloser(bytes.NewBufferString(mediaPlaylist)),
						ContentLength: int64(len(mediaPlaylist)),
						Request:       nil,
					}, nil
				default:
					segReqPath.Store(req.URL.Path)
					hdr := make(http.Header)
					hdr.Set("Content-Type", "video/mp2t")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     hdr,
						Body:       io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{0x47}, 188))),
						Request:    nil,
					}, nil
				}
			}),
		}

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                "http://127.0.0.1:9/entry.m3u8",
			DisableSystemProxy: true,
			HTTPClient:         redirClient,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		pResp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(pResp.Body)
		_ = pResp.Body.Close()
		sess.EndPreOpenProbe()
		if pResp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", pResp.StatusCode)
		}
		// Find the rewritten segment proxy URL and fetch it to verify it targets /archive/seg.ts.
		var segURL string
		for line := range bytes.SplitSeq(body, []byte("\n")) {
			s := string(bytes.TrimSpace(line))
			if s != "" && s[0] != '#' {
				segURL = s
				break
			}
		}
		if segURL == "" {
			t.Fatalf("missing rewritten segment URL in %q", string(body))
		}
		baseURL, err := url.Parse(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		resolvedSeg, err := baseURL.Parse(segURL)
		if err != nil {
			t.Fatal(err)
		}
		segResp, err := http.Get(resolvedSeg.String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(segResp.Body)
		_ = segResp.Body.Close()
		if got, _ := segReqPath.Load().(string); got != "/archive/seg.ts" {
			t.Fatalf("rewritten segment targeted %q, want /archive/seg.ts", got)
		}
	})

	t.Run("date-form If-Range requires valid strong Last-Modified validator (Date - LM >= 60s)", func(t *testing.T) {
		base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		lmStr := base.Format(http.TimeFormat)
		sameDate := base.Format(http.TimeFormat)
		strongDate := base.Add(2 * time.Minute).Format(http.TimeFormat)

		hdrValid := make(http.Header)
		hdrValid.Set("Last-Modified", lmStr)
		if preOpenIfRangeMatches(lmStr, hdrValid, sameDate) {
			t.Fatal("If-Range matched when Last-Modified == Date (weak validator)")
		}
		if !preOpenIfRangeMatches(lmStr, hdrValid, strongDate) {
			t.Fatal("If-Range rejected valid strong Last-Modified (Date - LM >= 60s)")
		}
		hdrInvalid := make(http.Header)
		hdrInvalid.Set("Last-Modified", "not-a-valid-http-date")
		if preOpenIfRangeMatches("not-a-valid-http-date", hdrInvalid, strongDate) {
			t.Fatal("If-Range matched identical invalid date strings")
		}
	})

	t.Run("parked cache honors Connection nomination for Range and If-Range", func(t *testing.T) {
		payload := make([]byte, 2048)
		payload[0], payload[188], payload[376] = 0x47, 0x47, 0x47
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("ETag", `"current"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		t.Cleanup(origin.Close)

		// Case 1: Connection nominates Range -> Range header ignored -> full 200.
		relay1 := NewRelayServer(false)
		t.Cleanup(func() { _ = relay1.Close() })
		sess1, err := relay1.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                origin.URL + "/nom-range.ts",
			Headers:            map[string]string{"Connection": "Range"},
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess1.Stop)
		sess1.BeginPreOpenProbe()
		if pResp, err := http.Get(sess1.LocalURL); err == nil {
			_, _ = io.ReadAll(pResp.Body)
			_ = pResp.Body.Close()
		}
		sess1.EndPreOpenProbe()

		req1, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, sess1.LocalURL, nil)
		req1.Header.Set("Range", "bytes=0-1")
		resp1, err := http.DefaultClient.Do(req1)
		if err != nil {
			t.Fatal(err)
		}
		body1, _ := io.ReadAll(resp1.Body)
		_ = resp1.Body.Close()
		if resp1.StatusCode != http.StatusOK || len(body1) != len(payload) {
			t.Fatalf("Connection: Range returned %d len=%d, want 200 len=%d", resp1.StatusCode, len(body1), len(payload))
		}

		// Case 2: Connection nominates If-Range -> stale If-Range ignored -> 206.
		relay2 := NewRelayServer(false)
		t.Cleanup(func() { _ = relay2.Close() })
		sess2, err := relay2.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                origin.URL + "/nom-ifrange.ts",
			Headers:            map[string]string{"Connection": "If-Range"},
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess2.Stop)
		sess2.BeginPreOpenProbe()
		if pResp, err := http.Get(sess2.LocalURL); err == nil {
			_, _ = io.ReadAll(pResp.Body)
			_ = pResp.Body.Close()
		}
		sess2.EndPreOpenProbe()

		req2, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, sess2.LocalURL, nil)
		req2.Header.Set("Range", "bytes=0-1")
		req2.Header.Set("If-Range", `"stale"`)
		resp2, err := http.DefaultClient.Do(req2)
		if err != nil {
			t.Fatal(err)
		}
		body2, _ := io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusPartialContent || len(body2) != 2 {
			t.Fatalf("Connection: If-Range with stale validator returned %d len=%d, want 206 len=2", resp2.StatusCode, len(body2))
		}
	})

	t.Run("body panicking during gzip init returns 502 and closes body", func(t *testing.T) {
		var closed atomic.Bool
		gzPanicClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				hdr.Set("Content-Type", "video/mp2t")
				hdr.Set("Content-Encoding", "gzip")
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        hdr,
					Body:          &panicImmediateBody{closed: &closed},
					ContentLength: 64,
					Request:       req,
				}, nil
			}),
		}

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                "http://127.0.0.1:9/gz-panic.ts",
			DisableSystemProxy: true,
			HTTPClient:         gzPanicClient,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		resp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		sess.EndPreOpenProbe()

		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("gzip init panic status = %d, want 502", resp.StatusCode)
		}
		if !closed.Load() {
			t.Fatal("body that panicked during gzip init was never closed")
		}
	})

	t.Run("double panic (Read and Close both panic) during runSpool does not crash process", func(t *testing.T) {
		var closeCalled atomic.Bool
		var calls atomic.Int32
		dblClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				hdr.Set("Content-Type", "video/mp2t")
				if calls.Add(1) == 1 {
					return &http.Response{
						StatusCode:    http.StatusOK,
						Header:        hdr,
						Body:          &doublePanicBody{prefix: bytes.Repeat([]byte{0x47}, 564), closeCalled: &closeCalled},
						ContentLength: 4096,
						Request:       req,
					}, nil
				}
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        hdr,
					Body:          io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{0x47}, 2048))),
					ContentLength: 2048,
					Request:       req,
				}, nil
			}),
		}

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                "http://127.0.0.1:9/double-panic.ts",
			DisableSystemProxy: true,
			HTTPClient:         dblClient,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		if pResp, err := http.Get(sess.LocalURL); err == nil {
			_, _ = io.ReadAll(pResp.Body)
			_ = pResp.Body.Close()
		}
		sess.EndPreOpenProbe()

		rReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		rReq.Header.Set("Range", "bytes=0-2047")
		rResp, err := http.DefaultClient.Do(rReq)
		if err != nil {
			t.Fatalf("range GET after double panic failed: %v", err)
		}
		_, _ = io.ReadAll(rResp.Body)
		_ = rResp.Body.Close()
		if !closeCalled.Load() {
			t.Fatal("double-panicking body Close was never called")
		}
	})

	t.Run("short io.EOF before declared Content-Length during spool falls back to fresh full GET", func(t *testing.T) {
		payload := make([]byte, 4096)
		for i := range payload {
			payload[i] = byte(i % 251)
		}
		payload[0], payload[188], payload[376] = 0x47, 0x47, 0x47

		var calls atomic.Int32
		shortEOFClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				hdr.Set("Content-Type", "video/mp2t")
				if calls.Add(1) == 1 {
					return &http.Response{
						StatusCode:    http.StatusOK,
						Header:        hdr,
						Body:          io.NopCloser(bytes.NewReader(payload[:1024])),
						ContentLength: int64(len(payload)),
						Request:       req,
					}, nil
				}
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        hdr,
					Body:          io.NopCloser(bytes.NewReader(payload)),
					ContentLength: int64(len(payload)),
					Request:       req,
				}, nil
			}),
		}

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                "http://127.0.0.1:9/short-eof.ts",
			DisableSystemProxy: true,
			HTTPClient:         shortEOFClient,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		if pResp, err := http.Get(sess.LocalURL); err == nil {
			_, _ = io.ReadAll(pResp.Body)
			_ = pResp.Body.Close()
		}
		sess.EndPreOpenProbe()

		// Trigger spool which hits io.EOF at 1024 < 4096.
		rReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		rReq.Header.Set("Range", "bytes=0-2047")
		if rResp, err := http.DefaultClient.Do(rReq); err == nil {
			_, _ = io.ReadAll(rResp.Body)
			_ = rResp.Body.Close()
		}

		// Subsequent full GET must fall back to a fresh GET and return all 4096 bytes.
		fullResp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatalf("full GET failed: %v", err)
		}
		got, err := io.ReadAll(fullResp.Body)
		_ = fullResp.Body.Close()
		if err != nil || fullResp.StatusCode != http.StatusOK || !bytes.Equal(got, payload) {
			t.Fatalf("full GET = %d len=%d err=%v, want 200 len=%d", fullResp.StatusCode, len(got), err, len(payload))
		}
		if calls.Load() < 2 {
			t.Fatalf("expected fallback to second upstream GET, got %d calls", calls.Load())
		}
	})

	t.Run("finite gzip response dropping during in-flight spool resolves error before committing 200 headers", func(t *testing.T) {
		part1 := make([]byte, 1024)
		part1[0], part1[188], part1[376] = 0x47, 0x47, 0x47
		part2 := bytes.Repeat([]byte{0x47}, 3072)
		fullRaw := append(append([]byte(nil), part1...), part2...)

		gzipBytes := func(data []byte) []byte {
			var b bytes.Buffer
			gw := gzip.NewWriter(&b)
			_, _ = gw.Write(data)
			_ = gw.Close()
			return b.Bytes()
		}
		member1 := gzipBytes(part1)
		member2 := gzipBytes(part2)
		fullWire := append(append([]byte(nil), member1...), member2...)

		var hits atomic.Int32
		dropFirst := make(chan struct{})
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(fullWire)))
			if hits.Add(1) == 1 {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(member1)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				<-dropFirst
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
					}
				}
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(fullWire)
		}))
		t.Cleanup(origin.Close)

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                origin.URL + "/finite-gz.ts",
			DisableSystemProxy: true,
			HTTPClient:         origin.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		if pResp, err := http.Get(sess.LocalURL); err == nil {
			_, _ = io.ReadAll(pResp.Body)
			_ = pResp.Body.Close()
		}
		sess.EndPreOpenProbe()

		rCtx, cancelR := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancelR()
		rReq, _ := http.NewRequestWithContext(rCtx, http.MethodGet, sess.LocalURL, nil)
		rReq.Header.Set("Range", "bytes=0-2047")
		_, _ = http.DefaultClient.Do(rReq)

		fullDone := make(chan struct{})
		var fullBody []byte
		var fullStatus int
		var fullErr error
		go func() {
			defer close(fullDone)
			resp, err := http.Get(sess.LocalURL)
			if err != nil {
				fullErr = err
				return
			}
			fullStatus = resp.StatusCode
			fullBody, fullErr = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}()
		time.Sleep(40 * time.Millisecond)
		close(dropFirst)
		<-fullDone

		if fullErr != nil || fullStatus != http.StatusOK || !bytes.Equal(fullBody, fullRaw) {
			t.Fatalf("finite gzip fallback GET = %d len=%d err=%v, want 200 len=%d", fullStatus, len(fullBody), fullErr, len(fullRaw))
		}
		if got := hits.Load(); got != 2 {
			t.Fatalf("origin hits = %d, want 2", got)
		}
	})

	t.Run("finite gzip clean io.EOF after first member during blocked spool falls back to fresh full GET", func(t *testing.T) {
		part1 := make([]byte, 1024)
		part1[0], part1[188], part1[376] = 0x47, 0x47, 0x47
		part2 := bytes.Repeat([]byte{0x47}, 3072)
		fullRaw := append(append([]byte(nil), part1...), part2...)

		gzipBytes := func(data []byte) []byte {
			var b bytes.Buffer
			gw := gzip.NewWriter(&b)
			_, _ = gw.Write(data)
			_ = gw.Close()
			return b.Bytes()
		}
		member1 := gzipBytes(part1)
		member2 := gzipBytes(part2)
		fullWire := append(append([]byte(nil), member1...), member2...)

		releaseEOF := make(chan struct{})
		spoolBlocked := make(chan struct{})
		var calls atomic.Int32
		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				hdr.Set("Content-Type", "video/mp2t")
				hdr.Set("Content-Encoding", "gzip")
				hdr.Set("Content-Length", fmt.Sprintf("%d", len(fullWire)))
				if calls.Add(1) == 1 {
					return &http.Response{
						StatusCode:    http.StatusOK,
						Header:        hdr,
						Body:          &gatedEOFBody{prefix: member1, onWait: spoolBlocked, release: releaseEOF},
						ContentLength: int64(len(fullWire)),
						Request:       req,
					}, nil
				}
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        hdr,
					Body:          io.NopCloser(bytes.NewReader(fullWire)),
					ContentLength: int64(len(fullWire)),
					Request:       req,
				}, nil
			}),
		}

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                "http://127.0.0.1:9/short-gz-spool.ts",
			DisableSystemProxy: true,
			HTTPClient:         client,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		if pResp, err := http.Get(sess.LocalURL); err == nil {
			_, _ = io.ReadAll(pResp.Body)
			_ = pResp.Body.Close()
		}
		sess.EndPreOpenProbe()

		// Start a startup range that triggers spooling past member1 and blocks on member2.
		rCtx, cancelR := context.WithCancel(t.Context())
		rDone := make(chan struct{})
		go func() {
			defer close(rDone)
			rReq, _ := http.NewRequestWithContext(rCtx, http.MethodGet, sess.LocalURL, nil)
			rReq.Header.Set("Range", "bytes=0-2047")
			if rResp, err := http.DefaultClient.Do(rReq); err == nil {
				_, _ = io.ReadAll(rResp.Body)
				_ = rResp.Body.Close()
			}
		}()
		select {
		case <-spoolBlocked:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for spool read to block after member1")
		}
		cancelR()
		<-rDone

		// Start full GET while spool read is still blocked, then release clean io.EOF.
		fullDone := make(chan struct{})
		var fullBody []byte
		var fullStatus int
		var fullErr error
		go func() {
			defer close(fullDone)
			resp, err := http.Get(sess.LocalURL)
			if err != nil {
				fullErr = err
				return
			}
			fullStatus = resp.StatusCode
			fullBody, fullErr = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}()
		time.Sleep(30 * time.Millisecond)
		close(releaseEOF)
		<-fullDone

		if fullErr != nil || fullStatus != http.StatusOK || !bytes.Equal(fullBody, fullRaw) {
			t.Fatalf("short gzip spool fallback GET = %d len=%d err=%v, want 200 len=%d", fullStatus, len(fullBody), fullErr, len(fullRaw))
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("upstream calls = %d, want 2", got)
		}
	})

	t.Run("finite gzip clean io.EOF observed during probe falls back to fresh full GET", func(t *testing.T) {
		part1 := make([]byte, 376)
		part1[0], part1[188] = 0x47, 0x47
		part2 := bytes.Repeat([]byte{0x47}, 2048)
		fullRaw := append(append([]byte(nil), part1...), part2...)

		gzipBytes := func(data []byte) []byte {
			var b bytes.Buffer
			gw := gzip.NewWriter(&b)
			_, _ = gw.Write(data)
			_ = gw.Close()
			return b.Bytes()
		}
		member1 := gzipBytes(part1)
		member2 := gzipBytes(part2)
		fullWire := append(append([]byte(nil), member1...), member2...)

		var calls atomic.Int32
		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				hdr.Set("Content-Type", "video/mp2t")
				hdr.Set("Content-Encoding", "gzip")
				hdr.Set("Content-Length", fmt.Sprintf("%d", len(fullWire)))
				if calls.Add(1) == 1 {
					return &http.Response{
						StatusCode:    http.StatusOK,
						Header:        hdr,
						Body:          io.NopCloser(bytes.NewReader(member1)),
						ContentLength: int64(len(fullWire)),
						Request:       req,
					}, nil
				}
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        hdr,
					Body:          io.NopCloser(bytes.NewReader(fullWire)),
					ContentLength: int64(len(fullWire)),
					Request:       req,
				}, nil
			}),
		}

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                "http://127.0.0.1:9/short-gz-probe.ts",
			DisableSystemProxy: true,
			HTTPClient:         client,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		if pResp, err := http.Get(sess.LocalURL); err == nil {
			_, _ = io.ReadAll(pResp.Body)
			_ = pResp.Body.Close()
		}
		sess.EndPreOpenProbe()

		resp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatalf("full GET failed: %v", err)
		}
		got, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(got, fullRaw) {
			t.Fatalf("short gzip probe fallback GET = %d len=%d err=%v, want 200 len=%d", resp.StatusCode, len(got), err, len(fullRaw))
		}
		if gotCalls := calls.Load(); gotCalls != 2 {
			t.Fatalf("upstream calls = %d, want 2", gotCalls)
		}
	})

	t.Run("finite gzip clean io.EOF during remainder stream aborts response", func(t *testing.T) {
		part1 := make([]byte, 1024)
		part1[0], part1[188], part1[376] = 0x47, 0x47, 0x47
		part2 := bytes.Repeat([]byte{0x47}, 3072)

		gzipBytes := func(data []byte) []byte {
			var b bytes.Buffer
			gw := gzip.NewWriter(&b)
			_, _ = gw.Write(data)
			_ = gw.Close()
			return b.Bytes()
		}
		member1 := gzipBytes(part1)
		member2 := gzipBytes(part2)
		fullWire := append(append([]byte(nil), member1...), member2...)

		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				hdr.Set("Content-Type", "video/mp2t")
				hdr.Set("Content-Encoding", "gzip")
				hdr.Set("Content-Length", fmt.Sprintf("%d", len(fullWire)))
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        hdr,
					Body:          io.NopCloser(bytes.NewReader(member1)),
					ContentLength: int64(len(fullWire)),
					Request:       req,
				}, nil
			}),
		}

		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
			URL:                "http://127.0.0.1:9/short-gz-stream.ts",
			DisableSystemProxy: true,
			HTTPClient:         client,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sess.Stop)

		sess.BeginPreOpenProbe()
		if pResp, err := http.Get(sess.LocalURL); err == nil {
			_, _ = io.ReadAll(pResp.Body)
			_ = pResp.Body.Close()
		}
		sess.EndPreOpenProbe()

		resp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatalf("full GET failed to connect: %v", err)
		}
		got, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr == nil {
			t.Fatalf("expected read error on truncated gzip remainder stream, got clean 200 len=%d", len(got))
		}
	})

	t.Run("probe prefix extension preserves gzip UnexpectedEOF so truncated second member or trailer is not cached", func(t *testing.T) {
		part1 := bytes.Repeat([]byte("A"), 540)
		part2 := bytes.Repeat([]byte("B"), 1260)
		fullRaw := append(append([]byte(nil), part1...), part2...)

		gzipBytes := func(data []byte) []byte {
			var b bytes.Buffer
			gw := gzip.NewWriter(&b)
			_, _ = gw.Write(data)
			_ = gw.Close()
			return b.Bytes()
		}
		member1 := gzipBytes(part1)
		member2 := gzipBytes(part2)
		fullWire := append(append([]byte(nil), member1...), member2...)
		truncatedSecondMember := append(append([]byte(nil), member1...), member2[:6]...)
		truncatedTrailer := append([]byte(nil), member1[:len(member1)-4]...)

		cases := []struct {
			name        string
			brokenWire  []byte
			fixedLength bool
		}{
			{name: "truncated_second_member_fixed", brokenWire: truncatedSecondMember, fixedLength: true},
			{name: "truncated_second_member_chunked", brokenWire: truncatedSecondMember, fixedLength: false},
			{name: "truncated_trailer_fixed", brokenWire: truncatedTrailer, fixedLength: true},
			{name: "truncated_trailer_chunked", brokenWire: truncatedTrailer, fixedLength: false},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				client := &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						hdr := make(http.Header)
						// Use generic Content-Type so handleProxy runs the 564-byte probe prefix extension.
						hdr.Set("Content-Type", "application/octet-stream")
						hdr.Set("Content-Encoding", "gzip")
						if calls.Add(1) == 1 {
							cl := int64(-1)
							if tc.fixedLength {
								cl = int64(len(tc.brokenWire))
								hdr.Set("Content-Length", fmt.Sprintf("%d", cl))
							}
							return &http.Response{
								StatusCode:    http.StatusOK,
								Header:        hdr,
								Body:          io.NopCloser(bytes.NewReader(tc.brokenWire)),
								ContentLength: cl,
								Request:       req,
							}, nil
						}
						cl := int64(-1)
						if tc.fixedLength {
							cl = int64(len(fullWire))
							hdr.Set("Content-Length", fmt.Sprintf("%d", cl))
						}
						return &http.Response{
							StatusCode:    http.StatusOK,
							Header:        hdr,
							Body:          io.NopCloser(bytes.NewReader(fullWire)),
							ContentLength: cl,
							Request:       req,
						}, nil
					}),
				}

				relay := NewRelayServer(false)
				t.Cleanup(func() { _ = relay.Close() })
				sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
					URL:                "http://127.0.0.1:9/probe-trunc-" + tc.name + ".bin",
					DisableSystemProxy: true,
					HTTPClient:         client,
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(sess.Stop)

				sess.BeginPreOpenProbe()
				if pResp, err := http.Get(sess.LocalURL); err == nil {
					_, _ = io.ReadAll(pResp.Body)
					_ = pResp.Body.Close()
				}
				sess.EndPreOpenProbe()

				resp, err := http.Get(sess.LocalURL)
				if err != nil {
					t.Fatalf("full GET failed: %v", err)
				}
				got, readErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if readErr != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(got, fullRaw) {
					t.Fatalf("%s: full GET = %d len=%d err=%v, want 200 len=%d", tc.name, resp.StatusCode, len(got), readErr, len(fullRaw))
				}
				if gotCalls := calls.Load(); gotCalls != 2 {
					t.Fatalf("%s: upstream calls = %d, want 2", tc.name, gotCalls)
				}
			})
		}
	})
}

type gatedEOFBody struct {
	prefix   []byte
	pos      int
	waitOnce sync.Once
	onWait   chan struct{}
	release  <-chan struct{}
}

func (b *gatedEOFBody) Read(p []byte) (int, error) {
	if b.pos < len(b.prefix) {
		n := copy(p, b.prefix[b.pos:])
		b.pos += n
		return n, nil
	}
	b.waitOnce.Do(func() {
		if b.onWait != nil {
			close(b.onWait)
		}
	})
	if b.release != nil {
		<-b.release
	}
	return 0, io.EOF
}

func (b *gatedEOFBody) Close() error { return nil }

type doublePanicBody struct {
	prefix      []byte
	pos         int
	closeCalled *atomic.Bool
}

func (b *doublePanicBody) Read(p []byte) (int, error) {
	if b.pos < len(b.prefix) {
		n := copy(p, b.prefix[b.pos:])
		b.pos += n
		return n, nil
	}
	panic("boom during read")
}

func (b *doublePanicBody) Close() error {
	b.closeCalled.Store(true)
	panic("boom during close")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type panicAfterPrefixBody struct {
	prefix []byte
	pos    int
	closed *atomic.Bool
}

func (b *panicAfterPrefixBody) Read(p []byte) (int, error) {
	if b.pos < len(b.prefix) {
		n := copy(p, b.prefix[b.pos:])
		b.pos += n
		return n, nil
	}
	panic("boom during spool read")
}

func (b *panicAfterPrefixBody) Close() error {
	b.closed.Store(true)
	return nil
}

type panicImmediateBody struct {
	closed *atomic.Bool
}

func (b *panicImmediateBody) Read([]byte) (int, error) {
	panic("boom during gzip init")
}

func (b *panicImmediateBody) Close() error {
	b.closed.Store(true)
	return nil
}
