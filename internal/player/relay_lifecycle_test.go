package player

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"binggantv/internal/source"
	"binggantv/internal/testmedia"
)

func TestSessionRelayProcessRunning(t *testing.T) {
	var nilSess *Session
	if nilSess.RelayProcessRunning() {
		t.Fatal("nil session reported process running")
	}
	if (&Session{}).RelayProcessRunning() {
		t.Fatal("session without cmdDone reported process running")
	}
	sess := &Session{cmdDone: make(chan struct{})}
	if !sess.RelayProcessRunning() {
		t.Fatal("live FFmpeg session should report process running before exit")
	}
	sess.mu.Lock()
	sess.exited = true
	sess.mu.Unlock()
	if sess.RelayProcessRunning() {
		t.Fatal("exited FFmpeg session should not report process running")
	}
}

func TestSessionStopWaitsForAsyncTeardown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reaped := make(chan struct{})
		cleaned := false
		session := &Session{cmdDone: reaped, cleanupProxy: func() { cleaned = true }}
		session.StopAsync()
		returned := false
		go func() {
			session.Stop()
			returned = true
		}()
		synctest.Wait()
		if returned {
			t.Error("Stop returned before the process was reaped")
		}
		close(reaped)
		synctest.Wait()
		if !returned || !cleaned {
			t.Fatalf("after reap: Stop returned = %v, proxy cleaned = %v", returned, cleaned)
		}
	})
}

func TestStoppedSessionDiscardsLatePlaylist(t *testing.T) {
	base, err := url.Parse("https://example.test/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	session := &Session{ID: "test", OriginalURL: base.String()}
	const playlist = "#EXTM3U\n#EXTINF:1,\npart.ts\n"
	active, err := session.rewritePlaylistBounded(playlist, base, source.HLSVariables{})
	if err != nil || !strings.Contains(active, "/proxy/test/") {
		t.Fatalf("active rewrite = %q, %v", active, err)
	}
	session.Stop()
	// A handler fetched the body before Stop detached the session. It can
	// still reach the rewrite with the entire response buffered in memory.
	late, err := session.rewritePlaylistBounded(playlist, base, source.HLSVariables{})
	if !errors.Is(err, context.Canceled) || late != "" {
		t.Fatalf("stopped session republished a playlist: %q, %v", late, err)
	}
}

func TestHLSPreselectionLeavesPartialMasterAtEntry(t *testing.T) {
	const partial = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow.m3u8\n"
	const full = partial + "#EXT-X-STREAM-INF:BANDWIDTH=9\nhigh.m3u8\n"
	var requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/master.m3u8" {
			http.NotFound(w, r)
			return
		}
		if requests.Add(1) == 1 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(partial)-1, len(full)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, partial)
			return
		}
		_, _ = io.WriteString(w, full)
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	entry := origin.URL + "/master.m3u8"
	session, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{URL: entry, HLSPreselect: true, PreferredDPI: DPIHigh})
	if err != nil {
		t.Fatal(err)
	}
	if session.OriginalURL != entry {
		t.Fatalf("selected %q from a partial master", session.OriginalURL)
	}
	resp, err := origin.Client().Get(session.LocalURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || strings.Count(string(body), "/proxy/") != 2 {
		t.Fatalf("complete master = HTTP %d %q, %v", resp.StatusCode, body, err)
	}
}

func TestRTSPRedirectCancelsInFlightRead(t *testing.T) {
	for _, tc := range []struct{ name, prefix string }{
		{"status", ""},
		{"headers", "RTSP/1.0 302 Moved Temporarily\r\nCSeq: 1\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			serverReady := make(chan error, 1)
			peerClosed := make(chan error, 1)
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					serverReady <- err
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						serverReady <- err
						return
					}
					if line == "\r\n" {
						break
					}
				}
				_, err = io.WriteString(conn, tc.prefix)
				serverReady <- err
				_, err = r.ReadByte()
				peerClosed <- err
			}()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := DetectRTSPRedirect(ctx, "rtsp://"+ln.Addr().String()+"/stream", "")
				result <- err
			}()
			select {
			case err := <-serverReady:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("RTSP peer did not receive DESCRIBE")
			}
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("probe error = %v, want context.Canceled", err)
				}
			case <-time.After(time.Second):
				t.Fatal("RTSP probe remained blocked after cancellation")
			}
			select {
			case err := <-peerClosed:
				// Closing with unread data can produce a TCP reset.
				var netErr net.Error
				if err == nil || (errors.As(err, &netErr) && netErr.Timeout()) {
					t.Fatalf("RTSP peer read error = %v, want a connection close", err)
				}
			case <-time.After(time.Second):
				t.Fatal("RTSP connection remained open after cancellation")
			}
		})
	}
}

func TestRelayCloseClosesListenerBeforeServe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	relay := NewRelayServer(false)
	// Shutdown won the race with the serving goroutine. The listener exists,
	// but net/http has not registered it yet.
	relay.ln = ln
	relay.srv = &http.Server{}
	if err := relay.Close(); err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err == nil {
		conn.Close()
		t.Fatal("relay listener still accepts connections after Close")
	}
}

func TestResolveHLSPreselectRequiresCompleteManifest(t *testing.T) {
	const limit = 4 << 20
	const start = "#EXTM3U\n#"
	const variant = "\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nvariant.m3u8"
	exact := start + strings.Repeat(" ", limit-len(start)-len(variant)) + variant
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, exact)
		if req.URL.Path == "/long.m3u8" {
			_, _ = io.WriteString(w, ".backup\n")
		}
	}))
	defer srv.Close()

	res, err := ResolveHLSPreselect(t.Context(), srv.Client(), srv.URL+"/exact.m3u8", DPIMain, nil, "")
	if err != nil || res == nil || res.URL != srv.URL+"/variant.m3u8" {
		t.Fatalf("exact-limit preselection = %+v, %v", res, err)
	}
	res, err = ResolveHLSPreselect(t.Context(), srv.Client(), srv.URL+"/long.m3u8", DPIMain, nil, "")
	if res != nil || !errors.Is(err, source.ErrHLSPlaylistTooLarge) {
		t.Fatalf("oversize preselection = %+v, %v, want playlist size error", res, err)
	}
}

type deadlineCheckingRecorder struct {
	*httptest.ResponseRecorder
	deadline     time.Time
	boundedWrite bool
}

func (r *deadlineCheckingRecorder) SetWriteDeadline(deadline time.Time) error {
	r.deadline = deadline
	return nil
}

func (r *deadlineCheckingRecorder) Write(p []byte) (int, error) {
	r.boundedWrite = r.deadline.After(time.Now())
	return r.ResponseRecorder.Write(p)
}

func TestRelayBoundsWriteForUnrecognizedPlaylistBody(t *testing.T) {
	const body = "This text has no playlist header."
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.WriteString(w, body)
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	session, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{URL: origin.URL + "/index.m3u8"})
	if err != nil {
		t.Fatal(err)
	}
	recorder := &deadlineCheckingRecorder{ResponseRecorder: httptest.NewRecorder()}
	relay.handleProxy(recorder, httptest.NewRequest(http.MethodGet, session.LocalURL, nil))
	if recorder.Code != http.StatusOK || recorder.Body.String() != body {
		t.Fatalf("relay response = %d %q", recorder.Code, recorder.Body)
	}
	if !recorder.boundedWrite {
		t.Fatal("relay passthrough body was written without a write deadline")
	}
}

func TestHLSPreselectRejectsPartialMasterWithOKStatus(t *testing.T) {
	const body = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100\nlow.m3u8\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(body)-1, len(body)+100))
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	res, err := ResolveHLSPreselect(t.Context(), srv.Client(), srv.URL+"/master.m3u8", DPIHigh, nil, "")
	if err == nil || res != nil {
		t.Fatalf("selected variant from incomplete master: %+v, %v", res, err)
	}
}

func TestRelayRejectsPartialManifestOnGETAndHEAD(t *testing.T) {
	const body = "#EXTM3U\n#EXTINF:1,\npart.ts\n"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(body)-1, 1000))
		if req.URL.Path == "/partial.m3u8" {
			w.WriteHeader(http.StatusPartialContent)
		}
		_, _ = io.WriteString(w, body)
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	for _, path := range []string{"/ok.m3u8", "/partial.m3u8"} {
		sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{URL: origin.URL + path})
		if err != nil {
			t.Fatal(err)
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			w := httptest.NewRecorder()
			relay.handleProxy(w, httptest.NewRequest(method, sess.LocalURL, nil))
			if w.Code != http.StatusBadGateway {
				t.Errorf("%s %s = %d, want incomplete manifest rejected", method, path, w.Code)
			}
		}
	}
}

func TestRelayRecoversAfterListenerFailure(t *testing.T) {
	relay := NewRelayServer(false)
	defer relay.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "clip") }))
	defer origin.Close()
	opts := StreamOptions{URL: origin.URL + "/clip.mp4"}
	old, err := relay.StartHTTPProxySession(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	relay.mu.RLock()
	socket, oldCtx, epoch := relay.ln, relay.srvCtx, relay.epoch
	relay.mu.RUnlock()
	if err := socket.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-oldCtx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("failed listener was not retired")
	}
	current, err := relay.StartHTTPProxySession(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-old.sessCtx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("failed listener left its session running")
	}
	relay.mu.RLock()
	newEpoch := relay.epoch
	relay.mu.RUnlock()
	if newEpoch == epoch {
		t.Fatal("new playback reused the failed listener")
	}
	resp, err := http.Get(current.LocalURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "clip" {
		t.Fatalf("replacement session response: %d %q %v", resp.StatusCode, body, err)
	}
}

// A 206 body may start a representation just like a 200 body. Content-Range is
// origin-supplied metadata, so a manifest must be sniffed and rewritten even
// when the origin claims a mid-representation slice; otherwise SSRF/URI guards
// are bypassed and the raw manifest reaches the player.
func TestNativeProxySniffsPartialManifestRegardlessOfContentRange(t *testing.T) {
	for _, tc := range []struct {
		name        string
		contentType string
		body        string
	}{
		{
			"hls non-zero start",
			"video/mp2t",
			"#EXTM3U\n#EXTINF:2,\nhttp://169.254.169.254/latest/meta-data/\n",
		},
		{
			"dash non-zero start",
			"application/octet-stream",
			`<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>http://127.0.0.1:9/</BaseURL></MPD>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 10-%d/%d", 10+len(tc.body)-1, len(tc.body)+500))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer origin.Close()

			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
				URL:                origin.URL + "/live",
				DisableSystemProxy: true,
				HTTPClient:         origin.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Stop()

			resp, err := origin.Client().Get(sess.LocalURL)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("partial manifest relayed as HTTP %d %q; want 502 so raw manifest URIs never reach the player", resp.StatusCode, body)
			}
		})
	}
}

// Duplicate Content-Range fields are ambiguous; a 200 carrying them cannot be
// treated as one complete representation (mirrors source.completeResponseRangeSize).
func TestPartialHLSResponseRejectsRepeatedContentRange(t *testing.T) {
	const complete = "bytes 0-9/10"
	for _, tc := range []struct {
		name   string
		header http.Header
		want   bool
	}{
		{"no range", http.Header{}, false},
		{"single complete", http.Header{"Content-Range": {complete}}, false},
		{"single partial", http.Header{"Content-Range": {"bytes 0-4/10"}}, true},
		{"repeated complete", http.Header{"Content-Range": {complete, complete}}, true},
		{"empty then complete", http.Header{"Content-Range": {"", complete}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: http.StatusOK, Header: tc.header, ContentLength: 10}
			if got := partialHLSResponse(resp); got != tc.want {
				t.Fatalf("partialHLSResponse = %v, want %v", got, tc.want)
			}
		})
	}
}

// The HLS attribute grammar accepts blanks and '=' as separators between
// attributes. Preselection validation must scan with that same grammar: a
// comma-only split glues a whitespace-separated URI= onto the previous
// attribute name and skips the scheme/SSRF allowlist entirely.
func TestHLSPreselectRejectsWhitespaceSeparatedURI(t *testing.T) {
	for _, tc := range []struct {
		name   string
		master string
	}{
		{
			"session key",
			"#EXTM3U\n#EXT-X-SESSION-KEY:METHOD=AES-128 URI=\"file:///etc/passwd\"\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=1000\nvideo.m3u8\n",
		},
		{
			"media rendition",
			"#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"main\" URI=\"http://169.254.169.254/audio.m3u8\"\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=1000,AUDIO=\"aud\"\nvideo.m3u8\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: round28ProbeTransport(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/vnd.apple.mpegurl"}},
					Body:       io.NopCloser(strings.NewReader(tc.master)),
					Request:    req,
				}, nil
			})}
			res, err := ResolveHLSPreselect(t.Context(), client, "http://origin.example.test/master.m3u8", DPIHigh, nil, "")
			if !errors.Is(err, source.ErrHLSDisallowedURI) || res != nil {
				t.Fatalf("whitespace-separated URI was not rejected: res=%+v err=%v", res, err)
			}
		})
	}
}

// A zero remaining budget must fail before source.ResolveHLSURIAttributesBounded
// sees it: a non-positive per-line cap is widened to the 16 MiB default there.
func TestBuildMiniMasterRejectsExhaustedBudget(t *testing.T) {
	const master = "#EXTM3U\n#EXT-X-SESSION-KEY:METHOD=AES-128,URI=\"key.bin\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=1000\nvideo.m3u8\n"
	mp, err := ParseMasterPlaylist(master)
	if err != nil || mp == nil || len(mp.sessionKeys) != 1 {
		t.Fatalf("ParseMasterPlaylist = %+v, %v", mp, err)
	}
	chosen, ok := SelectVariant(mp, DPIHigh)
	if !ok {
		t.Fatal("SelectVariant failed")
	}
	base, err := url.Parse("https://origin.example.test/live/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	// "#EXTM3U\n" already fills 8 of 9 bytes, leaving no room for a line.
	if out, err := BuildMiniMasterBounded(mp, chosen, base, 9); !errors.Is(err, source.ErrHLSPlaylistTooLarge) || out != "" {
		t.Fatalf("exhausted budget = %q, %v; want ErrHLSPlaylistTooLarge", out, err)
	}
}

// A valid mid-representation 206 is ordinary media even when its payload
// happens to start with an HLS header line (for example an MP4 `free` box
// payload). The unranged representation does not start with a manifest, so the
// confirmation probe must leave the original 206 intact instead of rejecting or
// rewriting the whole file.
func TestNativeProxyKeepsValidPartialMediaWithPlaylistLookingPayload(t *testing.T) {
	for _, tc := range []struct {
		name        string
		probeStatus int
		manifest    bool
	}{
		{"ordinary media", http.StatusOK, false},
		{"manifest-looking HTTP error", http.StatusInternalServerError, true},
		{"confirmed partial playlist", http.StatusPartialContent, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full := make([]byte, 4096)
			copy(full, []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2avc1mp41"))
			copy(full[100:], "#EXTM3U\n")
			for i := 112; i < len(full); i++ {
				full[i] = byte(i % 251)
			}
			const offset = 100
			var ranged, unranged atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" {
					ranged.Add(1)
					w.Header().Set("Content-Type", "video/mp4")
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, len(full)-1, len(full)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(full[offset:])
					return
				}
				unranged.Add(1)
				w.Header().Set("Content-Type", "video/mp4")
				const playlist = "#EXTM3U\n#EXTINF:1,\nseg.ts\n"
				if tc.probeStatus == http.StatusPartialContent {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(playlist)-1, len(playlist)+50))
				}
				w.WriteHeader(tc.probeStatus)
				if tc.manifest {
					_, _ = io.WriteString(w, playlist)
				} else {
					_, _ = w.Write(full)
				}
			}))
			defer origin.Close()

			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
				URL:                origin.URL + "/movie.mp4",
				DisableSystemProxy: true,
				HTTPClient:         origin.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Stop()

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
			resp, err := origin.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if ranged.Load() != 1 || unranged.Load() != 1 {
				t.Fatalf("upstream requests = %d ranged, %d unranged; want one each", ranged.Load(), unranged.Load())
			}
			if tc.probeStatus == http.StatusPartialContent {
				if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "partial HLS playlist") {
					t.Fatalf("confirmed partial playlist = HTTP %d %q, want partial-playlist rejection", resp.StatusCode, body)
				}
				return
			}
			if resp.StatusCode != http.StatusPartialContent {
				t.Fatalf("status = %d, want the original 206", resp.StatusCode)
			}
			wantRange := fmt.Sprintf("bytes %d-%d/%d", offset, len(full)-1, len(full))
			if cr := resp.Header.Get("Content-Range"); cr != wantRange {
				t.Fatalf("Content-Range = %q, want %q", cr, wantRange)
			}
			if string(body) != string(full[offset:]) {
				t.Fatalf("ranged body differs from the upstream slice (%d bytes)", len(body))
			}
		})
	}
}

// A single "#" at a nonzero offset can never begin a manifest. The relay must
// not spend a second upstream request confirming it.
func TestNativeProxySkipsUnrangedProbeForShortPartialPrefix(t *testing.T) {
	var requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Range") != "bytes=100-100" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 100-100/4096")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "#")
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/movie.mp4",
		DisableSystemProxy: true,
		HTTPClient:         origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=100-100")
	resp, err := origin.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(body) != "#" {
		t.Fatalf("response = HTTP %d %q, want 206 %q", resp.StatusCode, body, "#")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("upstream requests = %d, want a single ranged request", got)
	}
}

// A gzip member beginning in a ranged response can carry a playlist even
// when the range starts after byte zero or the offset cannot be established.
func TestNativeProxyRewritesGzipPlaylistFromAmbiguousPartial(t *testing.T) {
	for _, tc := range []struct {
		name        string
		ranges      []string
		passthrough bool
	}{
		{"nonzero", nil, false},
		{"missing", nil, false},
		{"malformed", []string{"bytes invalid"}, false},
		{"repeated", []string{"bytes 0-9/20", "bytes 10-19/20"}, false},
		{"ordinary encoded media with unknown offset", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := "#EXTM3U\n#EXTINF:1,\nseg.ts\n"
			if tc.passthrough {
				payload = "ordinary media bytes"
			}
			wire := testmedia.GzipPayload(t, []byte(payload), 0, "")
			ranges := tc.ranges
			if tc.name == "nonzero" {
				const start = 10
				ranges = []string{fmt.Sprintf("bytes %d-%d/%d", start, start+len(wire)-1, start+len(wire))}
			}
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Encoding", "gzip")
				if r.Header.Get("Range") != "" {
					for _, value := range ranges {
						w.Header().Add("Content-Range", value)
					}
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(wire)
					return
				}
				_, _ = w.Write(wire)
			}))
			defer origin.Close()

			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
				URL:                origin.URL + "/live",
				DisableSystemProxy: true,
				HTTPClient:         origin.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Stop()

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", "bytes=10-")
			resp, err := origin.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if tc.passthrough {
				if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Encoding") != "gzip" ||
					string(body) != string(wire) {
					t.Fatalf("encoded media response = HTTP %d %v %q; want unchanged gzip 206", resp.StatusCode, resp.Header, body)
				}
				return
			}
			if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/vnd.apple.mpegurl" {
				t.Fatalf("gzip manifest response = HTTP %d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
			}
			if !strings.Contains(string(body), "/proxy/") || !strings.Contains(string(body), "#EXTM3U") {
				t.Fatalf("manifest was not rewritten: %q", body)
			}
		})
	}
}

// With chunked framing the representation size can only be verified after
// reading the body. For gzip the range describes encoded bytes.
func TestHLSValidatesChunkedRangeBodyWireLength(t *testing.T) {
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100\nlow.m3u8\n"
	for _, encoding := range []string{"identity", "gzip"} {
		for _, delta := range []int{-1, 0, 1} {
			t.Run(fmt.Sprintf("%s/%+d", encoding, delta), func(t *testing.T) {
				wire := []byte(master)
				if encoding == "gzip" {
					wire = testmedia.GzipPayload(t, wire, 0, "")
				}
				declared := len(wire) + delta
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					if encoding == "gzip" {
						w.Header().Set("Content-Encoding", encoding)
					}
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", declared-1, declared))
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					_, _ = w.Write(wire)
				}))
				defer origin.Close()

				target := origin.URL + "/master.m3u8"
				res, err := ResolveHLSPreselect(t.Context(), origin.Client(), target, DPIMain, nil, "")
				if delta == 0 {
					if err != nil || res == nil || res.URL != origin.URL+"/low.m3u8" {
						t.Fatalf("exact-length chunked master = %+v, %v", res, err)
					}
				} else if res != nil || err == nil || !strings.Contains(err.Error(), "partial HLS playlist") {
					t.Fatalf("mismatched chunked master = %+v, %v; want partial-playlist rejection", res, err)
				}

				relay := NewRelayServer(false)
				defer relay.Close()
				sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
					URL: target, DisableSystemProxy: true, HTTPClient: origin.Client(),
				})
				if err != nil {
					t.Fatal(err)
				}
				defer sess.Stop()
				resp, err := origin.Client().Get(sess.LocalURL)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				raw, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				if delta == 0 {
					if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "/proxy/") {
						t.Fatalf("exact-length relay response = HTTP %d %q; want rewritten playlist", resp.StatusCode, raw)
					}
				} else if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(raw), "partial HLS playlist") {
					t.Fatalf("mismatched relay response = HTTP %d %q; want partial-playlist rejection", resp.StatusCode, raw)
				}
			})
		}
	}
}
