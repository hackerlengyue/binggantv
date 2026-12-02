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
