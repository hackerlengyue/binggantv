package main

import (
	"context"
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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/preview"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

type blockingCloseSurface struct {
	*fakeNativePlayerSurface
	closeEntered chan struct{}
	allowClose   chan struct{}
	closeDone    chan struct{}
}

func (b *blockingCloseSurface) Close() error {
	if b.closeEntered != nil {
		close(b.closeEntered)
	}
	if b.allowClose != nil {
		<-b.allowClose
	}
	err := b.fakeNativePlayerSurface.Close()
	if b.closeDone != nil {
		close(b.closeDone)
	}
	return err
}

func makeMPEGTSPackets(count int) []byte {
	out := make([]byte, count*188)
	for i := range count {
		out[i*188] = 0x47
		out[i*188+1] = 0x01
		out[i*188+3] = 0x10
	}
	return out
}

func TestZap1ProxiedNativeOpenNonBlockingAndPassiveSingleUseClassification(t *testing.T) {
	t.Run("surf.Open fires immediately while slow single-use master+live HLS classifies passively once", func(t *testing.T) {
		var masterHits, childHits atomic.Int32
		allowMaster := make(chan struct{})

		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/live/single-use-token":
				if masterHits.Add(1) > 1 {
					http.Error(w, "token already consumed", http.StatusGone)
					return
				}
				<-allowMaster
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2500000,RESOLUTION=1920x1080\n"+srv.URL+"/live/child.m3u8\n")
			case "/live/child.m3u8":
				if childHits.Add(1) > 1 {
					http.Error(w, "child single-use consumed", http.StatusGone)
					return
				}
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:100\n#EXTINF:4.0,\nseg100.ts\n")
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		a := newApp()
		defer a.shutdown()
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()

		var uiQueueMu sync.Mutex
		var uiQueue []func()
		a.dispatchFn = func(fn func()) {
			uiQueueMu.Lock()
			uiQueue = append(uiQueue, fn)
			uiQueueMu.Unlock()
		}
		drainUI := func() {
			for {
				uiQueueMu.Lock()
				if len(uiQueue) == 0 {
					uiQueueMu.Unlock()
					return
				}
				batch := uiQueue
				uiQueue = nil
				uiQueueMu.Unlock()
				for _, fn := range batch {
					fn()
				}
			}
		}

		fake := newFakeNativePlayerSurface(backendKindAppleplayer)
		origFactory := newNativePlayerSurface
		newNativePlayerSurface = func() (nativePlayerSurface, error) { return fake, nil }
		defer func() { newNativePlayerSurface = origFactory }()

		mediaURL := srv.URL + "/live/single-use-token"
		ch := model.Channel{model.KeyName: "Single-Use Live", model.KeyURL: mediaURL}
		a.player.sessionActive = true
		a.player.playing = true
		a.player.channel = ch
		a.player.loadReqID = 7

		loadCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		opts := player.StreamOptions{
			URL:                mediaURL,
			DisableSystemProxy: true, // forces native proxy relay on every OS
			Timeout:            4 * time.Second,
		}

		startAt := time.Now()
		ok := a.startNativePlayerPlayback(loadCtx, cancel, 7, opts, "", func() {
			t.Fatal("unexpected fallback to FFmpeg relay")
		})
		if !ok {
			t.Fatal("expected startNativePlayerPlayback to succeed immediately")
		}
		if elapsed := time.Since(startAt); elapsed > 250*time.Millisecond {
			t.Fatalf("startNativePlayerPlayback blocked for %v while upstream was stalled", elapsed)
		}

		// surf.Open must have been called BEFORE upstream ever answered!
		fake.mu.Lock()
		openedImmediately := fake.opened
		localPlayURL := fake.openReq.URL
		fake.mu.Unlock()
		if !openedImmediately {
			t.Fatal("expected surf.Open() to run at t=0ms without waiting for upstream manifest")
		}
		if masterHits.Load() != 0 {
			t.Fatalf("expected 0 pre-open upstream hits before player fetches LocalURL, got %d", masterHits.Load())
		}
		if ex := a.playerExtra(); ex.nativeHLS != nativeHLSChecking || !a.nativeHLSHidesDuration() {
			t.Fatalf("expected nativeHLSChecking initially to hide sliding-window duration, got state=%v hides=%v", ex.nativeHLS, a.nativeHLSHidesDuration())
		}

		// Simulate the native engine fetching the master playlist and child variant through LocalURL.
		close(allowMaster)
		resp, err := http.Get(localPlayURL)
		if err != nil {
			t.Fatalf("player GET master via proxy: %v", err)
		}
		masterBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("master status = %d, body=%q", resp.StatusCode, string(masterBody))
		}

		var variantPath string
		for line := range strings.SplitSeq(string(masterBody), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "/proxy/") {
				variantPath = line
				break
			}
		}
		if variantPath == "" {
			t.Fatalf("rewritten master playlist missing proxied variant URI: %q", string(masterBody))
		}
		proxyOrigin := localPlayURL[:strings.Index(localPlayURL, "/proxy/")]
		cResp, err := http.Get(proxyOrigin + variantPath)
		if err != nil {
			t.Fatalf("player GET child playlist via proxy: %v", err)
		}
		_, _ = io.ReadAll(cResp.Body)
		_ = cResp.Body.Close()
		if cResp.StatusCode != http.StatusOK {
			t.Fatalf("child status = %d, want 200", cResp.StatusCode)
		}

		// Feed a positive sliding-window duration snapshot and drain passive UI classification.
		fake.emit(player.BackendSnapshot{State: "playing", DurationSec: 36, PositionSec: 4, Width: 1920, Height: 1080})
		drainUI()

		if got := a.nativeLoadKind(); got != nativeLoadLive {
			t.Fatalf("passive classification = %v, want nativeLoadLive", got)
		}
		if !a.nativeHLSHidesDuration() || a.isCurrentMediaFinite(0) {
			t.Fatalf("expected live HLS sliding-window duration to stay hidden (hides=%v finite=%v)", a.nativeHLSHidesDuration(), a.isCurrentMediaFinite(0))
		}
		if masterHits.Load() != 1 || childHits.Load() != 1 {
			t.Fatalf("single-use upstream hit counts = (master=%d, child=%d), want (1, 1)", masterHits.Load(), childHits.Load())
		}
	})

	t.Run("passive proxy classifies single-use VOD HLS, live TS, and bounded TS with exactly 1 fetch", func(t *testing.T) {
		tsPayload := makeMPEGTSPackets(4)
		cases := []struct {
			name     string
			path     string
			serve    func(w http.ResponseWriter)
			wantKind nativeLoadKind
		}{
			{
				name: "VOD HLS playlist",
				path: "/vod/index.m3u8",
				serve: func(w http.ResponseWriter) {
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
				},
				wantKind: nativeLoadFinite,
			},
			{
				name: "chunked live MPEG-TS stream",
				path: "/live/channel101",
				serve: func(w http.ResponseWriter) {
					w.Header().Set("Content-Type", "application/octet-stream")
					w.WriteHeader(http.StatusOK)
					if fl, ok := w.(http.Flusher); ok {
						_, _ = w.Write(tsPayload[:200])
						fl.Flush()
						_, _ = w.Write(tsPayload[200:])
						fl.Flush()
						return
					}
					_, _ = w.Write(tsPayload)
				},
				wantKind: nativeLoadLive,
			},
			{
				name: "bounded MPEG-TS recording",
				path: "/recordings/clip.ts",
				serve: func(w http.ResponseWriter) {
					w.Header().Set("Content-Type", "video/mp2t")
					w.Header().Set("Content-Length", fmt.Sprintf("%d", len(tsPayload)))
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(tsPayload)
				},
				wantKind: nativeLoadFinite,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if hits.Add(1) > 1 {
						http.Error(w, "single-use URL fetched twice", http.StatusGone)
						return
					}
					tc.serve(w)
				}))
				defer srv.Close()

				a := newApp()
				defer a.shutdown()
				a.relaySrv = player.NewRelayServer(false)
				defer a.relaySrv.Close()

				var uiQueue []func()
				a.dispatchFn = func(fn func()) { uiQueue = append(uiQueue, fn) }

				fake := newFakeNativePlayerSurface(backendKindAppleplayer)
				origFactory := newNativePlayerSurface
				newNativePlayerSurface = func() (nativePlayerSurface, error) { return fake, nil }
				defer func() { newNativePlayerSurface = origFactory }()

				mediaURL := srv.URL + tc.path
				a.player.sessionActive = true
				a.player.playing = true
				a.player.channel = model.Channel{model.KeyName: tc.name, model.KeyURL: mediaURL}
				a.player.loadReqID = 11

				loadCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if !a.startNativePlayerPlayback(loadCtx, cancel, 11, player.StreamOptions{
					URL:                mediaURL,
					DisableSystemProxy: true,
					Timeout:            3 * time.Second,
				}, "", func() { t.Fatal("unexpected fallback") }) {
					t.Fatal("startNativePlayerPlayback failed")
				}

				fake.mu.Lock()
				localURL := fake.openReq.URL
				fake.mu.Unlock()

				resp, err := http.Get(localURL)
				if err != nil {
					t.Fatalf("GET local proxy URL: %v", err)
				}
				_, _ = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("proxy HTTP status = %d, want 200", resp.StatusCode)
				}

				for len(uiQueue) > 0 {
					fn := uiQueue[0]
					uiQueue = uiQueue[1:]
					fn()
				}

				if got := a.nativeLoadKind(); got != tc.wantKind {
					t.Fatalf("nativeLoadKind = %v, want %v", got, tc.wantKind)
				}
				if gotHits := hits.Load(); gotHits != 1 {
					t.Fatalf("upstream single-use hits = %d, want 1", gotHits)
				}
			})
		}
	})

	t.Run("KSPlayer explicit preferredDPI preselects master playlist variant passively with zero startup I/O", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360\nlow.m3u8\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080\nhigh.m3u8\n")
		}))
		defer srv.Close()

		a := newApp()
		defer a.shutdown()
		a.settings.defaultPlayer = "KSPlayer"
		a.settings.preferredDPI = "高清优先"
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		a.dispatchFn = func(fn func()) { fn() }

		fake := newFakeNativePlayerSurface(backendKindAppleplayer)
		origFactory := newNativePlayerSurface
		newNativePlayerSurface = func() (nativePlayerSurface, error) { return fake, nil }
		defer func() { newNativePlayerSurface = origFactory }()

		mediaURL := srv.URL + "/master.m3u8"
		a.player.sessionActive = true
		a.player.playing = true
		a.player.channel = model.Channel{model.KeyName: "KS Preselect", model.KeyURL: mediaURL}
		a.player.loadReqID = 19

		loadCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if !a.startNativePlayerPlayback(loadCtx, cancel, 19, player.StreamOptions{
			URL:                mediaURL,
			DisableSystemProxy: true,
			PreferredDPI:       player.DPIHigh,
			Timeout:            3 * time.Second,
		}, "", func() { t.Fatal("unexpected fallback") }) {
			t.Fatal("startNativePlayerPlayback failed")
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 startup upstream requests before player GET, got %d", hits.Load())
		}

		fake.mu.Lock()
		localURL := fake.openReq.URL
		fake.mu.Unlock()
		resp, err := http.Get(localURL)
		if err != nil {
			t.Fatalf("GET localURL: %v", err)
		}
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		body := string(bodyBytes)
		if strings.Count(body, "#EXT-X-STREAM-INF:") != 1 || !strings.Contains(body, "1920x1080") {
			t.Fatalf("expected 1-variant 1080p mini-master for KSPlayer, got:\n%s", body)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected exactly 1 upstream master fetch, got %d", hits.Load())
		}
	})

	t.Run("failed surf.Open detaches nativeSurf and closes surface asynchronously off UI thread", func(t *testing.T) {
		a := newApp()
		defer a.shutdown()
		a.dispatchFn = func(fn func()) {}

		baseFake := newFakeNativePlayerSurface(backendKindLibmpv)
		baseFake.openErr = errors.New("open boom")
		surf := &blockingCloseSurface{
			fakeNativePlayerSurface: baseFake,
			closeEntered:            make(chan struct{}),
			allowClose:              make(chan struct{}),
			closeDone:               make(chan struct{}),
		}
		a.player.nativeSurf = surf
		a.player.loadReqID = 23

		loadCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		doneUI := make(chan bool, 1)
		go func() {
			ok := a.finishNativePlayerOpen(loadCtx, cancel, 23, player.StreamOptions{URL: "https://example.test/live.m3u8"}, "", surf, player.NativeOpenConfig{
				PlayURL:     "https://example.test/live.m3u8",
				BackendKind: backendKindLibmpv,
			}, nativeLoadLive, false, nil)
			doneUI <- ok
		}()

		select {
		case ok := <-doneUI:
			if ok {
				t.Fatal("expected finishNativePlayerOpen to return false on Open error")
			}
		case <-time.After(2 * time.Second):
			close(surf.allowClose)
			t.Fatal("finishNativePlayerOpen blocked on UI thread waiting for surf.Close()")
		}

		if a.player.nativeSurf != nil {
			close(surf.allowClose)
			t.Fatal("expected a.player.nativeSurf detached to nil before async Close completes")
		}
		<-surf.closeEntered
		close(surf.allowClose)
		<-surf.closeDone
	})
}

func TestZap1LiveChannelSkipsPlaybackProgressBarrierWhileVODAndCatchupResume(t *testing.T) {
	t.Run("catalog live TV opens synchronously on same frame without SQLite lookup hop", func(t *testing.T) {
		st := openMemoryStore(t)
		a := newAppWithStore(st)
		defer a.shutdown()
		a.settings.recordPlaybackProgress = true

		cfg := &model.Config{
			ID:   "cfg-live",
			Type: model.ConfigTypeRemote,
		}
		ch := model.Channel{
			model.KeyName: "CCTV-1",
			model.KeyURL:  "https://iptv.example.test/live/cctv1.m3u8",
		}
		ch.EnsureKey()
		cfg.Channels = []model.Channel{ch}
		a.configs = []*model.Config{cfg}
		a.configsByID = map[string]*model.Config{cfg.ID: cfg}

		// Seed a stale progress row under the live URL's ID: live TV must ignore it and skip async SQLite lookup.
		a.player.configID = cfg.ID
		a.player.channel = ch
		liveProgID, _ := a.currentPlaybackProgressID()
		if err := st.SavePlaybackProgress(model.PlaybackProgress{
			ID:          liveProgID,
			Kind:        "network",
			PositionSec: 55,
			DurationSec: 180,
		}); err != nil {
			t.Fatal(err)
		}

		// Force proxyURL so darwin does not defer to async PAC lookup; any async hop would have to come from readPlaybackProgress.
		ch[model.KeyHTTPProxy] = "http://127.0.0.1:18080"
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()

		var dispatched int
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		origFactory := newNativePlayerSurface
		newNativePlayerSurface = func() (nativePlayerSurface, error) { return fake, nil }
		defer func() { newNativePlayerSurface = origFactory }()

		a.player.configID = cfg.ID
		a.player.channel = ch.Clone()
		a.player.sessionActive = true
		a.player.playing = true
		cleanupUI := installLiveUIDispatchForZapTest(a, func(fn func()) {
			dispatched++
		})
		defer cleanupUI()

		if errMsg := a.preparePlayerPlaybackAttempt(false, true, playerStartPoint{}, false); errMsg != "" {
			t.Fatalf("preparePlayerPlaybackAttempt errMsg = %q", errMsg)
		}
		fake.mu.Lock()
		openedSameFrame := fake.opened
		fake.mu.Unlock()
		if !openedSameFrame {
			t.Fatalf("expected live TV channel to call surf.Open synchronously on same frame (dispatched=%d)", dispatched)
		}
		if a.player.resumeSec != 0 {
			t.Fatalf("expected live TV channel resumeSec = 0, got %v", a.player.resumeSec)
		}
		if dispatched != 0 {
			t.Fatalf("expected 0 async dispatch hops for live TV open, got %d", dispatched)
		}
	})

	t.Run("VOD, finite MP4, local file, and catch-up still resume saved progress via async lookup", func(t *testing.T) {
		tmpDir := t.TempDir()
		localFile := filepath.Join(tmpDir, "episode.mp4")
		if err := os.WriteFile(localFile, []byte("fake-mp4"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name     string
			ch       model.Channel
			trusted  bool
			lookback *player.LookBackSession
			wantPos  float64
		}{
			{
				name: "explicit VOD channel",
				ch: model.Channel{
					model.KeyName:      "Movie VOD",
					model.KeyURL:       "https://vod.example.test/stream/9921",
					model.KeyMediaMode: "vod",
					model.KeyHTTPProxy: "http://127.0.0.1:18080",
				},
				wantPos: 42,
			},
			{
				name: "finite MP4 URL in catalog",
				ch: model.Channel{
					model.KeyName:      "Archive MP4",
					model.KeyURL:       "https://vod.example.test/archive/film.mp4",
					model.KeyHTTPProxy: "http://127.0.0.1:18080",
				},
				wantPos: 64,
			},
			{
				name: "trusted local video file",
				ch: model.Channel{
					model.KeyName: "Local Clip",
					model.KeyURL:  (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(localFile), "/")}).String(),
				},
				trusted: true,
				wantPos: 88,
			},
			{
				name: "catch-up lookback session",
				ch: model.Channel{
					model.KeyName:      "News Live",
					model.KeyURL:       "https://iptv.example.test/live/news.m3u8",
					model.KeyHTTPProxy: "http://127.0.0.1:18080",
				},
				lookback: &player.LookBackSession{
					ProgramTitle: "Evening News",
					CatchupURL:   "https://iptv.example.test/catchup/news-2026.m3u8",
					ProgressID:   "catchup:news-2026",
				},
				wantPos: 95,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				st := openMemoryStore(t)
				a := newAppWithStore(st)
				defer a.shutdown()
				a.settings.recordPlaybackProgress = true
				a.relaySrv = player.NewRelayServer(false)
				defer a.relaySrv.Close()

				cfg := &model.Config{ID: "cfg-resume", Type: model.ConfigTypeRemote, Channels: []model.Channel{tc.ch}}
				a.configs = []*model.Config{cfg}
				a.configsByID = map[string]*model.Config{cfg.ID: cfg}

				if tc.trusted {
					a.player.configID = ""
				} else {
					a.player.configID = cfg.ID
				}
				a.player.channel = tc.ch.Clone()
				a.player.trustedLocalFile = tc.trusted
				a.player.isLocalFile = tc.trusted
				if tc.trusted {
					a.player.localPath = localFile
				}
				a.player.lookback = tc.lookback
				progID, kind := a.currentPlaybackProgressID()
				if progID == "" {
					t.Fatal("empty progress ID")
				}
				if err := st.SavePlaybackProgress(model.PlaybackProgress{
					ID:          progID,
					Kind:        kind,
					PositionSec: tc.wantPos,
					DurationSec: 600,
				}); err != nil {
					t.Fatal(err)
				}

				queued := make(chan func(), 4)
				cleanupUI := installLiveUIDispatchForZapTest(a, func(fn func()) {
					queued <- fn
				})
				defer cleanupUI()

				fake := newFakeNativePlayerSurface(backendKindLibmpv)
				origFactory := newNativePlayerSurface
				newNativePlayerSurface = func() (nativePlayerSurface, error) { return fake, nil }
				defer func() { newNativePlayerSurface = origFactory }()

				a.player.sessionActive = true
				a.player.playing = true
				a.player.lookback = tc.lookback

				if errMsg := a.preparePlayerPlaybackAttempt(false, true, playerStartPoint{}, false); errMsg != "" {
					t.Fatalf("preparePlayerPlaybackAttempt errMsg = %q", errMsg)
				}
				// Async lookup must run before Open.
				select {
				case cont := <-queued:
					cont()
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for async readPlaybackProgress continuation")
				}
				if a.player.resumeSec != tc.wantPos {
					t.Fatalf("resumeSec = %v, want %v", a.player.resumeSec, tc.wantPos)
				}
			})
		}
	})
}

func TestZap1SystemProxyCacheWarmSyncAndInvalidation(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	now := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	origNow := nativeSysProxyNow
	nativeSysProxyNow = func() time.Time { return now }
	defer func() { nativeSysProxyNow = origNow }()

	queued := make(chan func(), 4)
	a.dispatchFn = func(fn func()) { queued <- fn }

	var lookupCalls atomic.Int32
	currentProxy := "http://proxy1.example.test:8080"
	lookup := func(raw string) (string, error) {
		lookupCalls.Add(1)
		return currentProxy, nil
	}

	ctx := context.Background()
	// 1. Cold miss runs off-thread and populates cache.
	a.player.loadReqID = 1
	gotSync := false
	gotProxy := false
	a.deferNativePlayerProxyLookup(ctx, 1, "https://iptv.example.test:8443/live/ch1.m3u8", lookup, func(useProxy bool) {
		gotSync = true
		gotProxy = useProxy
	})
	if gotSync {
		t.Fatal("cold lookup unexpectedly resolved synchronously")
	}
	select {
	case fn := <-queued:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("cold proxy lookup did not dispatch continuation")
	}
	if !gotSync || !gotProxy || lookupCalls.Load() != 1 {
		t.Fatalf("after cold lookup: completed=%v useProxy=%v calls=%d", gotSync, gotProxy, lookupCalls.Load())
	}

	// 2. Warm hit within 10s on the same canonical full URL (ignoring userinfo, uppercase host, and fragment) resolves synchronously with 0 goroutine/dispatch hops.
	now = now.Add(5 * time.Second)
	a.player.loadReqID = 2
	warmDone := false
	warmUseProxy := false
	a.deferNativePlayerProxyLookup(ctx, 2, "HTTPS://user:secret@IPTV.EXAMPLE.TEST:8443/live/ch1.m3u8#frag", lookup, func(useProxy bool) {
		warmDone = true
		warmUseProxy = useProxy
	})
	if !warmDone || !warmUseProxy {
		t.Fatalf("expected synchronous warm cache hit: warmDone=%v warmUseProxy=%v", warmDone, warmUseProxy)
	}
	if lookupCalls.Load() != 1 || len(queued) != 0 {
		t.Fatalf("warm hit spawned lookup or dispatch: calls=%d queued=%d", lookupCalls.Load(), len(queued))
	}

	// 3. TTL expiry at >= 10s invalidates cache and re-runs async lookup.
	now = now.Add(6 * time.Second) // 11s since initial store
	currentProxy = ""
	a.player.loadReqID = 3
	ttlDone := false
	ttlUseProxy := true
	a.deferNativePlayerProxyLookup(ctx, 3, "https://iptv.example.test:8443/live/ch1.m3u8", lookup, func(useProxy bool) {
		ttlDone = true
		ttlUseProxy = useProxy
	})
	if ttlDone {
		t.Fatal("expired cache entry should not resolve synchronously")
	}
	select {
	case fn := <-queued:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("expired proxy lookup did not dispatch")
	}
	if !ttlDone || ttlUseProxy || lookupCalls.Load() != 2 {
		t.Fatalf("after TTL refresh: done=%v useProxy=%v calls=%d", ttlDone, ttlUseProxy, lookupCalls.Load())
	}

	// 4. Explicit netEnvVersion bump (and netStatusRequest bump) invalidates warm cache immediately.
	currentProxy = "http://proxy2.example.test:8080"
	a.bumpPlayerNetEnvVersion()
	a.player.loadReqID = 4
	verDone := false
	verUseProxy := false
	a.deferNativePlayerProxyLookup(ctx, 4, "https://iptv.example.test:8443/live/ch1.m3u8", lookup, func(useProxy bool) {
		verDone = true
		verUseProxy = useProxy
	})
	if verDone {
		t.Fatal("netEnvVersion bump did not invalidate warm proxy cache")
	}
	select {
	case fn := <-queued:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("post-bump proxy lookup did not dispatch")
	}
	if !verDone || !verUseProxy || lookupCalls.Load() != 3 {
		t.Fatalf("after netEnvVersion bump: done=%v useProxy=%v calls=%d", verDone, verUseProxy, lookupCalls.Load())
	}

	// Also verify OS network transition counter (netStatusRequest++) invalidates warm cache.
	a.netStatusRequest++
	a.player.loadReqID = 5
	netReqDone := false
	a.deferNativePlayerProxyLookup(ctx, 5, "https://iptv.example.test:8443/live/ch1.m3u8", lookup, func(bool) {
		netReqDone = true
	})
	if netReqDone {
		t.Fatal("netStatusRequest bump did not invalidate warm proxy cache")
	}
	select {
	case fn := <-queued:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("post-netStatusRequest proxy lookup did not dispatch")
	}
	if !netReqDone || lookupCalls.Load() != 4 {
		t.Fatalf("expected 4th lookup after netStatusRequest bump, calls=%d", lookupCalls.Load())
	}
}

func TestZap1OpenPlayerChannelBuiltinSetsActiveLoadingAndCancelsPreviewBeforeVisitAndOpenFn(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	defer a.shutdown()
	a.disableVideoOpen = true

	// Attach a real preview.Manager with an in-flight probe against a blocking HTTP server
	// so CancelAll() visibly aborts the active upstream probe request immediately at entry!
	probeEntered := make(chan struct{})
	probeCanceled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(probeEntered)
		<-r.Context().Done()
		close(probeCanceled)
	}))
	defer srv.Close()

	mgr := preview.NewManager(t.TempDir(), "", 2, 5*time.Second)
	defer func() {
		mgr.CancelAll()
		_ = mgr.Wait(context.Background())
	}()
	a.previewMgr = mgr

	mgr.RequestLatency(context.Background(), srv.Client(), "probe-key", srv.URL+"/probe.ts", "", nil, func(preview.LatencyEntry) {})
	select {
	case <-probeEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("preview latency probe did not connect")
	}

	var (
		catalogSawBlocking bool
		catalogObserved    bool
		openFnSawActive    bool
		openFnSawLoading   bool
		openFnSawBlocking  bool
		openFnSawCanceled  bool
	)
	a.dispatchFn = func(fn func()) { fn() }
	watchTT := newUITester(t, func() {
		a.mountWindowUI(windowMain, func(w *windowSignals) {
			a.watchWindowUI(w, changeCatalog, func() {
				if a.recentPlayedRev == 0 {
					return
				}
				catalogObserved = true
				catalogSawBlocking = a.isActivePlaybackBlockingBackgroundPreview() && a.player.sessionActive && a.player.loading
			})
			ui.Box()
		})()
	}, 200, 100)
	watchTT.Frame()

	a.openPlayerFn = func() {
		openFnSawActive = a.player.sessionActive
		openFnSawLoading = a.player.loading
		openFnSawBlocking = a.isActivePlaybackBlockingBackgroundPreview()
		select {
		case <-probeCanceled:
			openFnSawCanceled = true
		case <-time.After(time.Second):
		}
	}

	ch := model.Channel{model.KeyName: "Zap Channel", model.KeyURL: "https://iptv.example.test/live/1.m3u8"}
	a.openPlayerChannelBuiltin("cfg-1", ch, []model.Channel{ch}, []string{"cfg-1"}, 0, true, nil, false, playerStartPoint{})

	if !catalogObserved || !catalogSawBlocking {
		t.Fatalf("during recordPlayerChannelVisit: observed=%v blocking=%v (want both true)", catalogObserved, catalogSawBlocking)
	}
	if !openFnSawActive || !openFnSawLoading || !openFnSawBlocking {
		t.Fatalf("during openPlayerFn: sessionActive=%v loading=%v blocking=%v (want all true)",
			openFnSawActive, openFnSawLoading, openFnSawBlocking)
	}
	if !openFnSawCanceled {
		t.Fatal("previewMgr.CancelAll() did not abort in-flight background probe before openFn()")
	}
}

func TestE08AsyncCoalescingRecordRecentlyPlayed(t *testing.T) {
	t.Run("updates in-memory immediately, coalesces rapid zaps off-thread, and flushes cleanly", func(t *testing.T) {
		st := openMemoryStore(t)
		a := newAppWithStore(st)
		defer a.shutdown()
		a.dispatchFn = func(fn func()) { fn() }

		cfg := &model.Config{ID: "cfg-zap", Title: "Zap List", Type: model.ConfigTypeRemote}
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		a.configs = []*model.Config{cfg}
		a.configsByID = map[string]*model.Config{cfg.ID: cfg}

		// Fire 15 rapid channel zaps back-to-back on the UI thread.
		initialRev := a.recentPlayedRev
		const totalZaps = 15
		for i := 1; i <= totalZaps; i++ {
			ch := model.Channel{
				model.KeyName: fmt.Sprintf("Channel-%02d", i),
				model.KeyURL:  fmt.Sprintf("https://iptv.example.test/live/%d.m3u8", i),
			}
			a.recordRecentlyPlayed(cfg.ID, ch)
			// In-memory state and cfg.LastPlay must reflect every single zap immediately at t=0ms!
			if len(a.recentPlayed) == 0 || a.recentPlayed[0].Channel.Name() != fmt.Sprintf("Channel-%02d", i) {
				t.Fatalf("in-memory recentPlayed[0] after zap %d = %+v", i, a.recentPlayed)
			}
			if cfg.LastPlay.Name() != fmt.Sprintf("Channel-%02d", i) {
				t.Fatalf("in-memory cfg.LastPlay after zap %d = %q", i, cfg.LastPlay.Name())
			}
		}
		if gotDelta := a.recentPlayedRev - initialRev; gotDelta != totalZaps {
			t.Fatalf("recentPlayedRev delta = %d, want %d", gotDelta, totalZaps)
		}

		// Wait for natural coalesce window (25ms) or flush, and verify SQLite coalesced the burst!
		time.Sleep(80 * time.Millisecond)
		a.flushPendingRecentlyPlayed()

		rows, err := st.ListRecentlyPlayed(20)
		if err != nil {
			t.Fatalf("ListRecentlyPlayed: %v", err)
		}
		if len(rows) == 0 || rows[0].Channel.Name() != "Channel-15" {
			t.Fatalf("expected latest zap Channel-15 persisted at top of SQLite, got %+v", rows)
		}
		if len(rows) >= totalZaps {
			t.Fatalf("expected rapid 15-zap burst to coalesce to fewer SQLite rows, got %d rows", len(rows))
		}
		persistedCfg, err := st.GetConfig(cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig: %v", err)
		}
		if persistedCfg.LastPlay.Name() != "Channel-15" {
			t.Fatalf("persisted cfg.LastPlay = %q, want Channel-15", persistedCfg.LastPlay.Name())
		}
	})

	t.Run("respects storeEpoch bump and storeRestorePending", func(t *testing.T) {
		st := openMemoryStore(t)
		a := newAppWithStore(st)
		defer a.shutdown()
		a.dispatchFn = func(fn func()) { fn() }

		// 1. Enqueue a visit, then bump storeEpoch before the coalesce timer fires: SQLite must drop the stale write.
		chStale := model.Channel{model.KeyName: "Stale Epoch Ch", model.KeyURL: "https://iptv.example.test/stale.m3u8"}
		a.recordRecentlyPlayed("", chStale)
		a.storeEpoch.Add(1)
		a.flushPendingRecentlyPlayed()

		rows, err := st.ListRecentlyPlayed(10)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 0 {
			t.Fatalf("stale-epoch coalesced write was not dropped: %+v", rows)
		}

		// 2. While storeRestorePending is true, recordRecentlyPlayed is rejected in both memory and SQLite.
		a.recentPlayed = nil
		a.storeRestorePending.Store(true)
		a.recordRecentlyPlayed("", model.Channel{model.KeyName: "During Restore", model.KeyURL: "https://iptv.example.test/restore.m3u8"})
		a.flushPendingRecentlyPlayed()
		a.storeRestorePending.Store(false)

		if len(a.recentPlayed) != 0 {
			t.Fatalf("storeRestorePending did not block in-memory recentPlayed update: %+v", a.recentPlayed)
		}
		rows, err = st.ListRecentlyPlayed(10)
		if err != nil || len(rows) != 0 {
			t.Fatalf("storeRestorePending did not block SQLite recentPlayed write: rows=%+v err=%v", rows, err)
		}

		// 3. Swapping a.store across a storeEpoch bump while a writer goroutine is
		// already active must route subsequent writes to the NEW store, never the old one.
		st2 := openMemoryStore(t)
		defer st2.Close()
		a.recordRecentlyPlayed("", model.Channel{model.KeyName: "Before Swap", model.KeyURL: "https://iptv.example.test/old.m3u8"})
		a.storeRestoreMu.Lock()
		a.store = st2
		a.storeEpoch.Add(1)
		a.storeRestoreMu.Unlock()
		a.recordRecentlyPlayed("", model.Channel{model.KeyName: "After Swap", model.KeyURL: "https://iptv.example.test/new.m3u8"})
		a.flushPendingRecentlyPlayed()

		oldRows, err := st.ListRecentlyPlayed(10)
		if err != nil || len(oldRows) != 0 {
			t.Fatalf("old store received post-swap write: rows=%+v err=%v", oldRows, err)
		}
		newRows, err := st2.ListRecentlyPlayed(10)
		if err != nil || len(newRows) != 1 || newRows[0].Channel.Name() != "After Swap" {
			t.Fatalf("new store did not receive post-swap write: rows=%+v err=%v", newRows, err)
		}
		a.storeRestoreMu.Lock()
		a.store = st
		a.storeRestoreMu.Unlock()
	})
}

func TestE02PlayerSeekShortcutsAndShiftEqualAliasRespectRebindUnbindAndArrowModes(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"

	ch := model.Channel{
		model.KeyName:             "VOD Seek Test",
		model.KeyURL:              "https://vod.example.test/movie.mp4",
		model.KeyMediaMode:        "vod",
		model.KeyMediaDurationSec: "300",
	}
	ch.EnsureKey()

	fake := newFakeNativePlayerSurface(backendKindAppleplayer)
	fake.snapshot = player.BackendSnapshot{
		State:       "playing",
		PositionSec: 100,
		DurationSec: 300,
		Width:       1920,
		Height:      1080,
	}
	a.player.sessionActive = true
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	a.player.playing = true
	a.player.volume = 0.50
	a.player.knownDuration = 300 * time.Second
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	a.player.nativeSnap = fake.snapshot
	a.playerExtra().nativeHLS = nativeHLSFinite

	tt := newUITester(t, func() { a.playerView(nil) }, 960, 540)
	tt.Frame()

	lastSeek := func() float64 {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.seekPos
	}
	syncPlayhead := func(sec float64) {
		fake.mu.Lock()
		fake.seekPos = sec
		fake.snapshot.PositionSec = sec
		fake.mu.Unlock()
		a.player.nativeSnap.PositionSec = sec
		a.player.pendingSeek = nil
	}

	// 1. Default KeyRight seeks +10s (100 -> 110), Shift+= steps volume up (0.50 -> 0.55).
	tt.Key(0, ui.KeyRight)
	if got := lastSeek(); got != 110 {
		t.Fatalf("default KeyRight seekPos = %v, want 110", got)
	}
	syncPlayhead(110)

	tt.Key(ui.Shift, ui.KeyEqual)
	if a.player.volume < 0.54 || a.player.volume > 0.56 {
		t.Fatalf("default Shift+= volume = %v, want 0.55", a.player.volume)
	}

	// 2. Unbind player.seek_backward, player.seek_forward, and player.volume_up live on the mounted window.
	if err := a.shortcutReg().SetBinding("player.seek_backward", ShortcutBinding{}); err != nil {
		t.Fatal(err)
	}
	if err := a.shortcutReg().SetBinding("player.seek_forward", ShortcutBinding{}); err != nil {
		t.Fatal(err)
	}
	if err := a.shortcutReg().SetBinding("player.volume_up", ShortcutBinding{}); err != nil {
		t.Fatal(err)
	}
	a.publishShortcutChange()
	tt.Frame()

	tt.Key(0, ui.KeyLeft)
	tt.Key(0, ui.KeyRight)
	if got := lastSeek(); got != 110 {
		t.Fatalf("unbound KeyLeft/KeyRight still triggered seek: seekPos = %v, want 110", got)
	}
	volBefore := a.player.volume
	tt.Key(ui.Shift, ui.KeyEqual)
	if a.player.volume != volBefore {
		t.Fatalf("unbound player.volume_up still fired Shift+= alias: volume=%v, want %v", a.player.volume, volBefore)
	}

	// 3. Rebind seek_backward -> J and seek_forward -> K, and restore volume_up -> Equal.
	if err := a.shortcutReg().SetBinding("player.seek_backward", ShortcutBinding{Key: ui.KeyJ}); err != nil {
		t.Fatal(err)
	}
	if err := a.shortcutReg().SetBinding("player.seek_forward", ShortcutBinding{Key: ui.KeyK}); err != nil {
		t.Fatal(err)
	}
	if err := a.shortcutReg().SetBinding("player.volume_up", ShortcutBinding{Key: ui.KeyEqual}); err != nil {
		t.Fatal(err)
	}
	a.publishShortcutChange()
	tt.Frame()

	// Old KeyLeft/KeyRight must stay inactive in mode 0.
	tt.Key(0, ui.KeyLeft)
	tt.Key(0, ui.KeyRight)
	if got := lastSeek(); got != 110 {
		t.Fatalf("KeyLeft/KeyRight fired after rebinding seek to J/K: seekPos = %v", got)
	}

	// Rebound J and K seek -10s and +10s.
	tt.Key(0, ui.KeyJ)
	if got := lastSeek(); got != 100 {
		t.Fatalf("rebound KeyJ seekPos = %v, want 100", got)
	}
	syncPlayhead(100)
	tt.Key(0, ui.KeyK)
	if got := lastSeek(); got != 110 {
		t.Fatalf("rebound KeyK seekPos = %v, want 110", got)
	}
	syncPlayhead(110)

	// Restored volume_up = Equal dynamically re-enables Shift+= alias.
	tt.Key(ui.Shift, ui.KeyEqual)
	if a.player.volume <= volBefore {
		t.Fatalf("restoring player.volume_up to '=' did not re-enable Shift+= alias: volume=%v", a.player.volume)
	}

	// 4. Mode 1 (subtitle position adjust) and Mode 2 (fusion calibration) still capture KeyLeft/KeyRight!
	// Even if seek is bound back to KeyLeft/KeyRight AND shortcutEpoch bumps while inside mode 1/2!
	if err := a.shortcutReg().SetBinding("player.seek_backward", ShortcutBinding{Key: ui.KeyLeft}); err != nil {
		t.Fatal(err)
	}
	if err := a.shortcutReg().SetBinding("player.seek_forward", ShortcutBinding{Key: ui.KeyRight}); err != nil {
		t.Fatal(err)
	}
	a.publishShortcutChange()
	tt.Frame()

	ex := a.playerExtra()
	a.beginSubtitlePositionAdjust()
	a.publishUI(changePlayerChrome)
	tt.Frame()
	// Bump shortcutEpoch while in mode 1 to verify arrowMode keeps priority over seek_backward/forward.
	a.publishShortcutChange()
	tt.Frame()

	origX := ex.subAdjustDraftX
	tt.Key(0, ui.KeyRight)
	if got := lastSeek(); got != 110 {
		t.Fatalf("mode 1 KeyRight sought video instead of nudging subtitle: seekPos=%v", got)
	}
	if ex.subAdjustDraftX <= origX {
		t.Fatalf("mode 1 KeyRight did not nudge subtitle center X: before=%v after=%v", origX, ex.subAdjustDraftX)
	}
	a.cancelSubtitlePositionAdjust()
	a.publishUI(changePlayerChrome)
	tt.Frame()

	// Exiting mode 1 immediately restores KeyLeft seek on the very first frame.
	tt.Key(0, ui.KeyLeft)
	if got := lastSeek(); got != 100 {
		t.Fatalf("after exiting mode 1, KeyLeft seekPos = %v, want 100", got)
	}
	syncPlayhead(100)

	// Mode 2: fusion calibration overlay captures KeyLeft/KeyRight.
	ex.fusionCalOpen = true
	ex.fusionCalDraftMs = 0
	a.publishUI(changePlayerChrome)
	tt.Frame()
	a.publishShortcutChange()
	tt.Frame()

	tt.Key(0, ui.KeyRight)
	if got := lastSeek(); got != 100 {
		t.Fatalf("mode 2 KeyRight sought video instead of stepping fusion calibration: seekPos=%v", got)
	}
	if ex.fusionCalDraftMs <= 0 {
		t.Fatalf("mode 2 KeyRight did not step fusionCalDraftMs: got %d", ex.fusionCalDraftMs)
	}
	ex.fusionCalOpen = false
	// fusionCalibrationStep triggered restartPlayerPlayback because the fake
	// appleplayer surface has no live audio-delay setter; cancel that reload and
	// attach a fresh fake surface at 110s to verify mode-2 exit restores KeyLeft.
	if a.player.loadCancel != nil {
		a.player.loadCancel()
		a.player.loadCancel = nil
	}
	a.player.loadReqID++
	fake = newFakeNativePlayerSurface(backendKindAppleplayer)
	fake.snapshot = player.BackendSnapshot{State: "playing", PositionSec: 110, DurationSec: 300, Width: 1280, Height: 720}
	a.player.sessionActive = true
	a.player.knownDuration = 300 * time.Second
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	a.player.nativeSnap = fake.snapshot
	a.player.loading = false
	a.player.playing = true
	a.playerExtra().nativeHLS = nativeHLSFinite
	syncPlayhead(110)
	a.publishUI(changePlayerChrome)
	tt.Frame()

	// Back in mode 0 after exiting mode 2: KeyLeft seeks again immediately!
	tt.Key(0, ui.KeyLeft)
	if got := lastSeek(); got != 100 {
		t.Fatalf("after exiting modes 1/2, KeyLeft seekPos = %v, want 100", got)
	}
}

func TestE02SeekShortcutAllowsKeyRepeatWhenRebound(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	if err := a.shortcutReg().SetBinding("player.seek_forward", ShortcutBinding{Key: ui.KeyK}); err != nil {
		t.Fatal(err)
	}

	fake := newFakeNativePlayerSurface(backendKindAppleplayer)
	fake.snapshot = player.BackendSnapshot{State: "playing", PositionSec: 50, DurationSec: 300, Width: 1280, Height: 720}
	a.player.sessionActive = true
	a.player.playing = true
	a.player.channel = model.Channel{model.KeyName: "Repeat VOD", model.KeyURL: "https://vod.example.test/v.mp4", model.KeyMediaMode: "vod"}
	a.player.knownDuration = 300 * time.Second
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	a.player.nativeSnap = fake.snapshot
	a.playerExtra().nativeHLS = nativeHLSFinite

	repeating := true
	tt := newUITester(t, func() {
		a.mountWindowUI(windowPlayer, func(w *windowSignals) {
			c := ui.Current()
			a.initPlayerSignals(w)
			m := &playerMount{
				a: a, w: w, p: &w.player,
				now:            c.Now,
				after:          c.After,
				keysDown:       c.KeysDown,
				focusRoot:      func() {},
				shortcutRepeat: func() bool { return repeating },
				focusTakesText: c.FocusTakesText,
				tr:             func(s string) string { return s },
				reduceMotion:   func() bool { return true },
			}
			m.ui = playerUISignals{
				arrowMode:      ui.NewSignal(0),
				enterMode:      ui.NewSignal(0),
				filterFocused:  ui.NewSignal(false),
				epgFocused:     ui.NewSignal(false),
				menuOpen:       ui.NewSignal(false),
				gearMenuOpen:   ui.NewSignal(false),
				canvasMenuOpen: ui.NewSignal(false),
				subMenuOpen:    ui.NewSignal(false),
				enhMenuOpen:    ui.NewSignal(false),
				sleepMenuOpen:  ui.NewSignal(false),
				castMenuOpen:   ui.NewSignal(false),
			}
			m.registerShortcuts()
			ui.Box()
		})()
	}, 320, 200)
	tt.Frame()

	// Even with shortcutRepeat() == true, rebound player.seek_forward (KeyK) must seek,
	// whereas non-repeating player.play_pause (KeySpace) must ignore repeat!
	tt.Key(0, ui.KeySpace)
	if !a.player.playing {
		t.Fatal("play_pause should ignore repeated key event")
	}
	tt.Key(0, ui.KeyK)
	fake.mu.Lock()
	gotSeek := fake.seekPos
	fake.mu.Unlock()
	if gotSeek != 60 {
		t.Fatalf("repeated rebound KeyK seekPos = %v, want 60", gotSeek)
	}
}

func installLiveUIDispatchForZapTest(a *app, dispatch func(func())) func() {
	a.dispatchMu.Lock()
	prevDispatch := a.dispatchFn
	prevMainWin := a.mainWinFn
	a.dispatchFn = dispatch
	a.mainWinFn = func() *mygo.Window { return nil }
	a.dispatchMu.Unlock()
	return func() {
		a.dispatchMu.Lock()
		a.dispatchFn = prevDispatch
		a.mainWinFn = prevMainWin
		a.dispatchMu.Unlock()
	}
}

func TestZap1SystemProxyCacheURLSpecificPACBypass(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	now := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
	origNow := nativeSysProxyNow
	nativeSysProxyNow = func() time.Time { return now }
	defer func() { nativeSysProxyNow = origNow }()

	queued := make(chan func(), 4)
	a.dispatchFn = func(fn func()) { queued <- fn }

	var lookupCalls atomic.Int32
	pacLookup := func(raw string) (string, error) {
		lookupCalls.Add(1)
		u, err := url.Parse(raw)
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(u.Path, "/bypass/") || u.Query().Get("direct") == "1" {
			return "", nil // DIRECT
		}
		return "http://pac-proxy.example.test:8080", nil // PROXY
	}

	ctx := context.Background()

	// 1. Cold lookup for /stream/live.m3u8 resolves PROXY and warms cache for that full URL.
	a.player.loadReqID = 1
	var done1, proxy1 bool
	a.deferNativePlayerProxyLookup(ctx, 1, "https://cdn.example.test/stream/live.m3u8", pacLookup, func(useProxy bool) {
		done1 = true
		proxy1 = useProxy
	})
	if done1 {
		t.Fatal("expected cold lookup for /stream/live.m3u8 to run off-thread")
	}
	select {
	case fn := <-queued:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for /stream/live.m3u8 PAC lookup")
	}
	if !done1 || !proxy1 || lookupCalls.Load() != 1 {
		t.Fatalf("/stream/live.m3u8 result: done=%v useProxy=%v calls=%d", done1, proxy1, lookupCalls.Load())
	}

	// 2. Same-origin /bypass/live.m3u8 MUST consult PAC resolver and return DIRECT (not overridden by warm /stream/ cache!).
	now = now.Add(2 * time.Second)
	a.player.loadReqID = 2
	var done2, proxy2 bool
	a.deferNativePlayerProxyLookup(ctx, 2, "https://cdn.example.test/bypass/live.m3u8", pacLookup, func(useProxy bool) {
		done2 = true
		proxy2 = useProxy
	})
	if done2 {
		t.Fatal("/bypass/live.m3u8 unexpectedly hit /stream/live.m3u8 cache entry synchronously")
	}
	select {
	case fn := <-queued:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for /bypass/live.m3u8 PAC lookup")
	}
	if !done2 || proxy2 || lookupCalls.Load() != 2 {
		t.Fatalf("/bypass/live.m3u8 result: done=%v useProxy=%v (want false/DIRECT) calls=%d (want 2)", done2, proxy2, lookupCalls.Load())
	}

	// 3. Query-specific PAC bypass on /stream/live.m3u8?direct=1 also consults PAC resolver and returns DIRECT.
	a.player.loadReqID = 3
	var done3, proxy3 bool
	a.deferNativePlayerProxyLookup(ctx, 3, "https://cdn.example.test/stream/live.m3u8?direct=1", pacLookup, func(useProxy bool) {
		done3 = true
		proxy3 = useProxy
	})
	if done3 {
		t.Fatal("query-specific URL unexpectedly hit queryless cache entry")
	}
	select {
	case fn := <-queued:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for query-specific PAC lookup")
	}
	if !done3 || proxy3 || lookupCalls.Load() != 3 {
		t.Fatalf("query-specific result: done=%v useProxy=%v (want false) calls=%d (want 3)", done3, proxy3, lookupCalls.Load())
	}

	// 4. Repeated /stream/live.m3u8 (uppercase host, userinfo, and #fragment without port change) hits warm cache synchronously!
	now = now.Add(2 * time.Second)
	a.player.loadReqID = 4
	var done4, proxy4 bool
	a.deferNativePlayerProxyLookup(ctx, 4, "HTTPS://token@CDN.EXAMPLE.TEST/stream/live.m3u8#section", pacLookup, func(useProxy bool) {
		done4 = true
		proxy4 = useProxy
	})
	if !done4 || !proxy4 || lookupCalls.Load() != 3 || len(queued) != 0 {
		t.Fatalf("repeated /stream/live.m3u8 expected warm sync PROXY hit: done=%v useProxy=%v calls=%d queued=%d",
			done4, proxy4, lookupCalls.Load(), len(queued))
	}

	// 5. Repeated /bypass/live.m3u8 also hits its own warm DIRECT cache synchronously!
	a.player.loadReqID = 5
	var done5 bool
	proxy5 := true
	a.deferNativePlayerProxyLookup(ctx, 5, "https://cdn.example.test/bypass/live.m3u8", pacLookup, func(useProxy bool) {
		done5 = true
		proxy5 = useProxy
	})
	if !done5 || proxy5 || lookupCalls.Load() != 3 || len(queued) != 0 {
		t.Fatalf("repeated /bypass/live.m3u8 expected warm sync DIRECT hit: done=%v useProxy=%v calls=%d queued=%d",
			done5, proxy5, lookupCalls.Load(), len(queued))
	}
}

func TestZap1QuickPlayDeferredResumeForFiniteHLSZeroReadsOnLive(t *testing.T) {
	installReadCounter := func(t *testing.T) *atomic.Int32 {
		t.Helper()
		var reads atomic.Int32
		fn := func(string) {
			reads.Add(1)
		}
		testReadPlaybackProgressHook.Store(&fn)
		t.Cleanup(func() {
			testReadPlaybackProgressHook.Store(nil)
		})
		return &reads
	}

	t.Run("Quick Play untagged finite m3u8 does 0 SQLite reads before classification then resumes to 42s on ENDLIST", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:10.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
		}))
		defer srv.Close()

		st := openMemoryStore(t)
		a := newAppWithStore(st)
		defer a.shutdown()
		a.settings.recordPlaybackProgress = true
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()

		mediaURL := srv.URL + "/quickplay/episode.m3u8"
		// Quick Play channel: empty configID and untagged KeyMediaMode == "".
		ch := model.Channel{
			model.KeyName:      "Quick Play Finite HLS",
			model.KeyURL:       mediaURL,
			model.KeyHTTPProxy: "", // use DisableSystemProxy via channel or let local http go through native proxy
		}
		// Force native proxy relay on every OS (including darwin) without custom upstream proxy.
		a.settings.useSystemHTTPProxy = false

		a.player.configID = ""
		a.player.channel = ch.Clone()
		progID, kind := a.currentPlaybackProgressID()
		if progID == "" {
			t.Fatal("empty progress ID for Quick Play channel")
		}
		if err := st.SavePlaybackProgress(model.PlaybackProgress{
			ID:          progID,
			Kind:        kind,
			PositionSec: 42,
			DurationSec: 180,
		}); err != nil {
			t.Fatal(err)
		}

		reads := installReadCounter(t)

		var uiQueueMu sync.Mutex
		var uiQueue []func()
		cleanupUI := installLiveUIDispatchForZapTest(a, func(fn func()) {
			uiQueueMu.Lock()
			uiQueue = append(uiQueue, fn)
			uiQueueMu.Unlock()
		})
		defer cleanupUI()
		drainUI := func() {
			for {
				uiQueueMu.Lock()
				if len(uiQueue) == 0 {
					uiQueueMu.Unlock()
					return
				}
				batch := uiQueue
				uiQueue = nil
				uiQueueMu.Unlock()
				for _, fn := range batch {
					fn()
				}
			}
		}

		fake := newFakeNativePlayerSurface(backendKindAppleplayer)
		origFactory := newNativePlayerSurface
		newNativePlayerSurface = func() (nativePlayerSurface, error) { return fake, nil }
		defer func() { newNativePlayerSurface = origFactory }()

		a.player.sessionActive = true
		a.player.playing = true

		if errMsg := a.preparePlayerPlaybackAttempt(false, true, playerStartPoint{}, false); errMsg != "" {
			t.Fatalf("preparePlayerPlaybackAttempt errMsg = %q", errMsg)
		}

		// Before classification: surf.Open must have run synchronously with 0 SQLite progress reads!
		fake.mu.Lock()
		opened := fake.opened
		localPlayURL := fake.openReq.URL
		fake.mu.Unlock()
		if !opened {
			t.Fatal("expected surf.Open() synchronously on frame 0")
		}
		if got := reads.Load(); got != 0 {
			t.Fatalf("SQLite progress reads before classification = %d, want 0", got)
		}

		// Simulate native engine reporting initial sliding/total duration while still nativeHLSChecking:
		// must STILL perform 0 SQLite reads before playlist liveness is confirmed!
		fake.emit(player.BackendSnapshot{State: "playing", DurationSec: 180, PositionSec: 0, Width: 1920, Height: 1080})
		drainUI()
		if got := reads.Load(); got != 0 {
			t.Fatalf("SQLite progress reads while nativeHLSChecking = %d, want 0", got)
		}

		// Now player fetches the .m3u8 playlist with #EXT-X-ENDLIST through LocalURL -> ManifestLivenessFinite!
		resp, err := http.Get(localPlayURL)
		if err != nil {
			t.Fatalf("GET localPlayURL: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("proxy status = %d, want 200", resp.StatusCode)
		}
		drainUI()

		if got := reads.Load(); got != 1 {
			t.Fatalf("SQLite progress reads after ManifestLivenessFinite = %d, want 1", got)
		}
		if a.player.resumeSec != 42 || !a.player.appliedResume {
			t.Fatalf("resumeSec=%v appliedResume=%v, want 42 and true", a.player.resumeSec, a.player.appliedResume)
		}
		fake.mu.Lock()
		gotSeek := fake.seekPos
		fake.mu.Unlock()
		if gotSeek != 42 {
			t.Fatalf("native surface seekPos = %v, want 42", gotSeek)
		}
	})

	t.Run("ManifestLivenessFinite arriving before ready snapshot populates resumeSec and seeks to 42s when ready arrives", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:10.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
		}))
		defer srv.Close()

		st := openMemoryStore(t)
		a := newAppWithStore(st)
		defer a.shutdown()
		a.settings.recordPlaybackProgress = true
		a.settings.useSystemHTTPProxy = false
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()

		mediaURL := srv.URL + "/quickplay/vod-first.m3u8"
		ch := model.Channel{model.KeyName: "VOD First", model.KeyURL: mediaURL}
		a.player.configID = ""
		a.player.channel = ch.Clone()
		progID, kind := a.currentPlaybackProgressID()
		if err := st.SavePlaybackProgress(model.PlaybackProgress{
			ID:          progID,
			Kind:        kind,
			PositionSec: 42,
			DurationSec: 200,
		}); err != nil {
			t.Fatal(err)
		}

		reads := installReadCounter(t)
		var uiQueueMu sync.Mutex
		var uiQueue []func()
		cleanupUI := installLiveUIDispatchForZapTest(a, func(fn func()) {
			uiQueueMu.Lock()
			uiQueue = append(uiQueue, fn)
			uiQueueMu.Unlock()
		})
		defer cleanupUI()
		drainUI := func() {
			for {
				uiQueueMu.Lock()
				if len(uiQueue) == 0 {
					uiQueueMu.Unlock()
					return
				}
				batch := uiQueue
				uiQueue = nil
				uiQueueMu.Unlock()
				for _, fn := range batch {
					fn()
				}
			}
		}

		fake := newFakeNativePlayerSurface(backendKindAppleplayer)
		origFactory := newNativePlayerSurface
		newNativePlayerSurface = func() (nativePlayerSurface, error) { return fake, nil }
		defer func() { newNativePlayerSurface = origFactory }()

		a.player.sessionActive = true
		a.player.playing = true
		if errMsg := a.preparePlayerPlaybackAttempt(false, true, playerStartPoint{}, false); errMsg != "" {
			t.Fatalf("preparePlayerPlaybackAttempt errMsg = %q", errMsg)
		}
		if reads.Load() != 0 {
			t.Fatalf("reads before classification = %d, want 0", reads.Load())
		}

		fake.mu.Lock()
		localPlayURL := fake.openReq.URL
		fake.mu.Unlock()

		// 1. Classification arrives while surface is still loading (DurationSec == 0).
		resp, err := http.Get(localPlayURL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		drainUI()

		if reads.Load() != 1 || a.player.resumeSec != 42 || a.player.appliedResume {
			t.Fatalf("after classification before ready: reads=%d resumeSec=%v applied=%v", reads.Load(), a.player.resumeSec, a.player.appliedResume)
		}

		// 2. Ready snapshot with duration arrives -> immediately triggers resume seek to 42s!
		fake.emit(player.BackendSnapshot{State: "playing", DurationSec: 200, PositionSec: 0, Width: 1280, Height: 720})
		drainUI()

		fake.mu.Lock()
		gotSeek := fake.seekPos
		fake.mu.Unlock()
		if gotSeek != 42 || !a.player.appliedResume {
			t.Fatalf("after ready snapshot: seekPos=%v appliedResume=%v, want 42 and true", gotSeek, a.player.appliedResume)
		}
	})

	t.Run("Quick Play live m3u8 makes 0 SQLite progress reads across entire lifecycle", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:50\n#EXTINF:4.0,\nseg50.ts\n")
		}))
		defer srv.Close()

		st := openMemoryStore(t)
		a := newAppWithStore(st)
		defer a.shutdown()
		a.settings.recordPlaybackProgress = true
		a.settings.useSystemHTTPProxy = false
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()

		mediaURL := srv.URL + "/quickplay/live.m3u8"
		ch := model.Channel{model.KeyName: "Quick Play Live HLS", model.KeyURL: mediaURL}
		a.player.configID = ""
		a.player.channel = ch.Clone()
		progID, kind := a.currentPlaybackProgressID()
		if err := st.SavePlaybackProgress(model.PlaybackProgress{
			ID:          progID,
			Kind:        kind,
			PositionSec: 42,
			DurationSec: 180,
		}); err != nil {
			t.Fatal(err)
		}

		reads := installReadCounter(t)
		var uiQueueMu sync.Mutex
		var uiQueue []func()
		cleanupUI := installLiveUIDispatchForZapTest(a, func(fn func()) {
			uiQueueMu.Lock()
			uiQueue = append(uiQueue, fn)
			uiQueueMu.Unlock()
		})
		defer cleanupUI()
		drainUI := func() {
			for {
				uiQueueMu.Lock()
				if len(uiQueue) == 0 {
					uiQueueMu.Unlock()
					return
				}
				batch := uiQueue
				uiQueue = nil
				uiQueueMu.Unlock()
				for _, fn := range batch {
					fn()
				}
			}
		}

		fake := newFakeNativePlayerSurface(backendKindAppleplayer)
		origFactory := newNativePlayerSurface
		newNativePlayerSurface = func() (nativePlayerSurface, error) { return fake, nil }
		defer func() { newNativePlayerSurface = origFactory }()

		a.player.sessionActive = true
		a.player.playing = true
		if errMsg := a.preparePlayerPlaybackAttempt(false, true, playerStartPoint{}, false); errMsg != "" {
			t.Fatalf("preparePlayerPlaybackAttempt errMsg = %q", errMsg)
		}

		fake.mu.Lock()
		localPlayURL := fake.openReq.URL
		fake.mu.Unlock()

		// Emit live sliding-window duration before and after live playlist classification.
		fake.emit(player.BackendSnapshot{State: "playing", DurationSec: 36, PositionSec: 4, Width: 1920, Height: 1080})
		drainUI()

		resp, err := http.Get(localPlayURL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		drainUI()

		fake.emit(player.BackendSnapshot{State: "playing", DurationSec: 40, PositionSec: 8, Width: 1920, Height: 1080})
		drainUI()

		if got := a.nativeLoadKind(); got != nativeLoadLive {
			t.Fatalf("nativeLoadKind = %v, want nativeLoadLive", got)
		}
		if got := reads.Load(); got != 0 {
			t.Fatalf("live m3u8 performed %d SQLite progress reads, want 0", got)
		}
		fake.mu.Lock()
		gotSeek := fake.seekPos
		fake.mu.Unlock()
		if gotSeek != 0 || a.player.resumeSec != 0 {
			t.Fatalf("live m3u8 seekPos=%v resumeSec=%v, want 0 and 0", gotSeek, a.player.resumeSec)
		}
	})

	t.Run("manual seek before finite classification prevents deferred resume from overwriting user position", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:10.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
		}))
		defer srv.Close()

		st := openMemoryStore(t)
		a := newAppWithStore(st)
		defer a.shutdown()
		a.settings.recordPlaybackProgress = true
		a.settings.useSystemHTTPProxy = false
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()

		mediaURL := srv.URL + "/quickplay/manual-seek.m3u8"
		ch := model.Channel{model.KeyName: "Manual Seek", model.KeyURL: mediaURL}
		a.player.configID = ""
		a.player.channel = ch.Clone()
		progID, kind := a.currentPlaybackProgressID()
		if err := st.SavePlaybackProgress(model.PlaybackProgress{
			ID:          progID,
			Kind:        kind,
			PositionSec: 42,
			DurationSec: 200,
		}); err != nil {
			t.Fatal(err)
		}

		reads := installReadCounter(t)
		var uiQueueMu sync.Mutex
		var uiQueue []func()
		cleanupUI := installLiveUIDispatchForZapTest(a, func(fn func()) {
			uiQueueMu.Lock()
			uiQueue = append(uiQueue, fn)
			uiQueueMu.Unlock()
		})
		defer cleanupUI()
		drainUI := func() {
			for {
				uiQueueMu.Lock()
				if len(uiQueue) == 0 {
					uiQueueMu.Unlock()
					return
				}
				batch := uiQueue
				uiQueue = nil
				uiQueueMu.Unlock()
				for _, fn := range batch {
					fn()
				}
			}
		}

		fake := newFakeNativePlayerSurface(backendKindAppleplayer)
		origFactory := newNativePlayerSurface
		newNativePlayerSurface = func() (nativePlayerSurface, error) { return fake, nil }
		defer func() { newNativePlayerSurface = origFactory }()

		a.player.sessionActive = true
		a.player.playing = true
		if errMsg := a.preparePlayerPlaybackAttempt(false, true, playerStartPoint{}, false); errMsg != "" {
			t.Fatalf("preparePlayerPlaybackAttempt errMsg = %q", errMsg)
		}

		// User manually queues a seek to 15s before playlist classification arrives.
		a.seekPlayerTo(15*time.Second, 200*time.Second)
		fake.emit(player.BackendSnapshot{State: "playing", DurationSec: 200, PositionSec: 0, Width: 1280, Height: 720})
		drainUI()

		fake.mu.Lock()
		localPlayURL := fake.openReq.URL
		fake.mu.Unlock()
		resp, err := http.Get(localPlayURL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		drainUI()

		if got := reads.Load(); got != 0 {
			t.Fatalf("expected 0 SQLite reads after manual seek already set appliedResume, got %d", got)
		}
		fake.mu.Lock()
		gotSeek := fake.seekPos
		fake.mu.Unlock()
		if gotSeek != 15 {
			t.Fatalf("manual seek overwritten by deferred resume: seekPos = %v, want 15", gotSeek)
		}
	})
}

func TestZap1QuickPlayExtensionlessLiveAndVODResume(t *testing.T) {
	installReadCounter := func(t *testing.T) *atomic.Int32 {
		t.Helper()
		var reads atomic.Int32
		fn := func(string) {
			reads.Add(1)
		}
		testReadPlaybackProgressHook.Store(&fn)
		t.Cleanup(func() {
			testReadPlaybackProgressHook.Store(nil)
		})
		return &reads
	}

	mp4Header := []byte{
		0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm',
		0x00, 0x00, 0x02, 0x00, 'i', 's', 'o', 'm', 'i', 's', 'o', '2',
		0x00, 0x00, 0x00, 0x08, 'm', 'd', 'a', 't', 0xde, 0xad, 0xbe, 0xef,
	}

	t.Run("extensionless /live HLS performs 0 SQLite progress reads before open and across lifecycle", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/live" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:99\n#EXTINF:4.0,\nseg99.ts\n")
		}))
		defer srv.Close()

		st := openMemoryStore(t)
		a := newAppWithStore(st)
		defer a.shutdown()
		a.settings.recordPlaybackProgress = true
		a.settings.useSystemHTTPProxy = false
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()

		mediaURL := srv.URL + "/live"
		ch := model.Channel{model.KeyName: "Quick Play Extensionless Live", model.KeyURL: mediaURL}
		a.player.configID = ""
		a.player.channel = ch.Clone()
		progID, kind := a.currentPlaybackProgressID()
		if err := st.SavePlaybackProgress(model.PlaybackProgress{
			ID:          progID,
			Kind:        kind,
			PositionSec: 48,
			DurationSec: 200,
		}); err != nil {
			t.Fatal(err)
		}

		reads := installReadCounter(t)
		var uiQueueMu sync.Mutex
		var uiQueue []func()
		cleanupUI := installLiveUIDispatchForZapTest(a, func(fn func()) {
			uiQueueMu.Lock()
			uiQueue = append(uiQueue, fn)
			uiQueueMu.Unlock()
		})
		defer cleanupUI()
		drainUI := func() {
			for {
				uiQueueMu.Lock()
				if len(uiQueue) == 0 {
					uiQueueMu.Unlock()
					return
				}
				batch := uiQueue
				uiQueue = nil
				uiQueueMu.Unlock()
				for _, fn := range batch {
					fn()
				}
			}
		}

		fake := newFakeNativePlayerSurface(backendKindAppleplayer)
		origFactory := newNativePlayerSurface
		newNativePlayerSurface = func() (nativePlayerSurface, error) { return fake, nil }
		defer func() { newNativePlayerSurface = origFactory }()

		a.player.sessionActive = true
		a.player.playing = true
		if errMsg := a.preparePlayerPlaybackAttempt(false, true, playerStartPoint{}, false); errMsg != "" {
			t.Fatalf("preparePlayerPlaybackAttempt errMsg = %q", errMsg)
		}

		fake.mu.Lock()
		opened := fake.opened
		localPlayURL := fake.openReq.URL
		fake.mu.Unlock()
		if !opened {
			t.Fatal("expected extensionless /live to call surf.Open synchronously on frame 0")
		}
		if got := reads.Load(); got != 0 {
			t.Fatalf("extensionless /live SQLite reads before open = %d, want 0", got)
		}

		fake.emit(player.BackendSnapshot{State: "playing", DurationSec: 36, PositionSec: 4, Width: 1920, Height: 1080})
		drainUI()
		resp, err := http.Get(localPlayURL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		drainUI()
		fake.emit(player.BackendSnapshot{State: "playing", DurationSec: 40, PositionSec: 8, Width: 1920, Height: 1080})
		drainUI()

		if got := a.nativeLoadKind(); got != nativeLoadLive {
			t.Fatalf("nativeLoadKind = %v, want nativeLoadLive", got)
		}
		if got := reads.Load(); got != 0 {
			t.Fatalf("extensionless /live performed %d SQLite reads across lifecycle, want 0", got)
		}
		fake.mu.Lock()
		gotSeek := fake.seekPos
		fake.mu.Unlock()
		if gotSeek != 0 || a.player.resumeSec != 0 {
			t.Fatalf("extensionless /live seekPos=%v resumeSec=%v, want 0 and 0", gotSeek, a.player.resumeSec)
		}
	})

	for _, tc := range []struct {
		name  string
		serve func(w http.ResponseWriter, r *http.Request)
	}{
		{
			name: "extensionless /vod finite HLS",
			serve: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:10.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
			},
		},
		{
			name: "extensionless /vod finite MP4",
			serve: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "video/mp4")
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(mp4Header)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(mp4Header)
			},
		},
	} {
		t.Run(tc.name+" defers SQLite read before open then resumes at saved position", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/vod" {
					http.NotFound(w, r)
					return
				}
				tc.serve(w, r)
			}))
			defer srv.Close()

			st := openMemoryStore(t)
			a := newAppWithStore(st)
			defer a.shutdown()
			a.settings.recordPlaybackProgress = true
			a.settings.useSystemHTTPProxy = false
			a.relaySrv = player.NewRelayServer(false)
			defer a.relaySrv.Close()

			mediaURL := srv.URL + "/vod"
			ch := model.Channel{model.KeyName: tc.name, model.KeyURL: mediaURL}
			a.player.configID = ""
			a.player.channel = ch.Clone()
			progID, kind := a.currentPlaybackProgressID()
			if err := st.SavePlaybackProgress(model.PlaybackProgress{
				ID:          progID,
				Kind:        kind,
				PositionSec: 63,
				DurationSec: 240,
			}); err != nil {
				t.Fatal(err)
			}

			reads := installReadCounter(t)
			var uiQueueMu sync.Mutex
			var uiQueue []func()
			cleanupUI := installLiveUIDispatchForZapTest(a, func(fn func()) {
				uiQueueMu.Lock()
				uiQueue = append(uiQueue, fn)
				uiQueueMu.Unlock()
			})
			defer cleanupUI()
			drainUI := func() {
				for {
					uiQueueMu.Lock()
					if len(uiQueue) == 0 {
						uiQueueMu.Unlock()
						return
					}
					batch := uiQueue
					uiQueue = nil
					uiQueueMu.Unlock()
					for _, fn := range batch {
						fn()
					}
				}
			}

			fake := newFakeNativePlayerSurface(backendKindAppleplayer)
			origFactory := newNativePlayerSurface
			newNativePlayerSurface = func() (nativePlayerSurface, error) { return fake, nil }
			defer func() { newNativePlayerSurface = origFactory }()

			a.player.sessionActive = true
			a.player.playing = true
			if errMsg := a.preparePlayerPlaybackAttempt(false, true, playerStartPoint{}, false); errMsg != "" {
				t.Fatalf("preparePlayerPlaybackAttempt errMsg = %q", errMsg)
			}

			fake.mu.Lock()
			opened := fake.opened
			localPlayURL := fake.openReq.URL
			fake.mu.Unlock()
			if !opened {
				t.Fatal("expected extensionless /vod to call surf.Open synchronously on frame 0")
			}
			if got := reads.Load(); got != 0 {
				t.Fatalf("SQLite reads before finite confirmation = %d, want 0", got)
			}

			fake.emit(player.BackendSnapshot{State: "playing", DurationSec: 240, PositionSec: 0, Width: 1920, Height: 1080})
			drainUI()

			resp, err := http.Get(localPlayURL)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			drainUI()

			if got := reads.Load(); got != 1 {
				t.Fatalf("SQLite reads after finite confirmation = %d, want 1", got)
			}
			if a.player.resumeSec != 63 || !a.player.appliedResume {
				t.Fatalf("resumeSec=%v appliedResume=%v, want 63 and true", a.player.resumeSec, a.player.appliedResume)
			}
			fake.mu.Lock()
			gotSeek := fake.seekPos
			fake.mu.Unlock()
			if gotSeek != 63 {
				t.Fatalf("native surface seekPos = %v, want 63", gotSeek)
			}
		})
	}
}

func TestProxyCacheCanonicalKeyDistinguishesEmptyPathAndSlash(t *testing.T) {
	kEmpty := canonicalSystemProxyCacheKey("HTTP://User:Pass@HOST#frag")
	kSlash := canonicalSystemProxyCacheKey("http://host/")
	if kEmpty != "http://host" {
		t.Fatalf("canonicalSystemProxyCacheKey(empty path) = %q, want %q", kEmpty, "http://host")
	}
	if kSlash != "http://host/" {
		t.Fatalf("canonicalSystemProxyCacheKey(root slash) = %q, want %q", kSlash, "http://host/")
	}
	if kEmpty == kSlash {
		t.Fatalf("empty path and '/' collided on key %q", kEmpty)
	}
	if canonicalSystemProxyCacheKey("http://host?a=1") == canonicalSystemProxyCacheKey("http://host/?a=1") {
		t.Fatal("http://host?a=1 and http://host/?a=1 must remain distinct cache keys")
	}

	a := newApp()
	defer a.shutdown()
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	origNow := nativeSysProxyNow
	nativeSysProxyNow = func() time.Time { return now }
	defer func() { nativeSysProxyNow = origNow }()

	queued := make(chan func(), 4)
	a.dispatchFn = func(fn func()) { queued <- fn }

	var calls atomic.Int32
	pacLookup := func(raw string) (string, error) {
		calls.Add(1)
		u, err := url.Parse(raw)
		if err != nil {
			return "", err
		}
		if u.Path == "/" {
			return "", nil // DIRECT on explicit "/"
		}
		return "http://pac.example.test:8080", nil // PROXY on empty path ""
	}

	ctx := context.Background()
	a.player.loadReqID = 1
	var done1, proxy1 bool
	a.deferNativePlayerProxyLookup(ctx, 1, "http://host", pacLookup, func(useProxy bool) {
		done1, proxy1 = true, useProxy
	})
	if done1 {
		t.Fatal("cold lookup for http://host resolved synchronously")
	}
	(<-queued)()
	if !done1 || !proxy1 || calls.Load() != 1 {
		t.Fatalf("http://host result: done=%v useProxy=%v calls=%d", done1, proxy1, calls.Load())
	}

	// http://host/ must NOT hit http://host's warm cache entry.
	a.player.loadReqID = 2
	var done2, proxy2 bool
	a.deferNativePlayerProxyLookup(ctx, 2, "http://host/", pacLookup, func(useProxy bool) {
		done2, proxy2 = true, useProxy
	})
	if done2 {
		t.Fatal("http://host/ unexpectedly hit warm cache entry of http://host")
	}
	(<-queued)()
	if !done2 || proxy2 || calls.Load() != 2 {
		t.Fatalf("http://host/ result: done=%v useProxy=%v (want false) calls=%d (want 2)", done2, proxy2, calls.Load())
	}
}

func TestCompanionAudioScopePreservesVerifiedCrossHostOrigin(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	videoURL := "https://video-cdn.example.com/live/v.m4s"
	audioURL := "https://audio-cdn.other.example/live/a.m4s"

	t.Run("cross-host fusion preserves verified http-audio-origin including trailing dot without mutating caller map", func(t *testing.T) {
		callerHdrs := map[string]string{
			"Cookie":          "sid=secret",
			"Authorization":   "Bearer secret-token",
			"Origin":          "https://unverified.example.com",
			"Accept-Language": "zh-CN",
		}
		ch := model.Channel{
			model.KeyName:       "Sniffed Fusion",
			model.KeyURL:        videoURL,
			"http-audio-origin": "https://player.example.com.",
		}
		ref, got := a.scopeCompanionAudioHeaders(nil, ch, videoURL, audioURL, "https://player.example.com/watch", callerHdrs)
		if ref != "" {
			t.Fatalf("cross-host companion referer = %q, want empty", ref)
		}
		if got["Cookie"] != "" || got["Authorization"] != "" {
			t.Fatalf("expected Cookie and Authorization stripped, got %+v", got)
		}
		if got["Origin"] != "https://player.example.com." {
			t.Fatalf("Origin = %q, want %q (preserving trailing dot)", got["Origin"], "https://player.example.com.")
		}
		if got["Accept-Language"] != "zh-CN" {
			t.Fatalf("Accept-Language = %q, want zh-CN", got["Accept-Language"])
		}
		if callerHdrs["Origin"] != "https://unverified.example.com" || callerHdrs["Cookie"] != "sid=secret" {
			t.Fatalf("caller header map was mutated: %+v", callerHdrs)
		}
	})

	t.Run("unverified or malformed http-audio-origin is rejected and Origin stays stripped", func(t *testing.T) {
		badOrigins := []string{
			"",
			"javascript://player.example.com",
			"ftp://player.example.com",
			"https://player.example.com/path",
			"https://player.example.com?q=1",
			"https://player.example.com#frag",
			"https://user:pass@player.example.com",
			"https://player.example.com\r\nX-Injected: 1",
			"https://player.example.com extra",
			" https://example.com",
			"https://example.com\r\n",
			"\thttps://example.com",
			" https://example.com\r\n ",
			"https://example.com\n",
			"https://exämple.com",
			"https://",
			"https://player.example.com:",
		}
		for _, bad := range badOrigins {
			if gotHdr, ok := validCompanionAudioOriginHeader(bad); ok {
				t.Fatalf("validCompanionAudioOriginHeader(%q) = (%q, true), want rejected", bad, gotHdr)
			}
			ch := model.Channel{
				model.KeyName:       "Bad Origin Fusion",
				"http-audio-origin": bad,
			}
			_, got := a.scopeCompanionAudioHeaders(nil, ch, videoURL, audioURL, "https://player.example.com/watch", map[string]string{
				"Origin": "https://player.example.com",
				"Cookie": "sid=secret",
			})
			if _, exists := got["Origin"]; exists {
				t.Fatalf("bad http-audio-origin %q unexpectedly preserved Origin=%q", bad, got["Origin"])
			}
		}
	})

	t.Run("Xtream portal mismatch never restores Origin", func(t *testing.T) {
		cfg := &model.Config{
			ID:        "xtream-1",
			Type:      model.ConfigTypeXtream,
			RemoteURL: "https://portal.example.com",
		}
		ch := model.Channel{
			model.KeyName:       "Xtream Cross-Host",
			"http-audio-origin": "https://portal.example.com",
		}
		_, got := a.scopeCompanionAudioHeaders(cfg, ch, "https://portal.example.com/live/v.ts", audioURL, "https://portal.example.com/", map[string]string{
			"Cookie": "portal=1",
		})
		if _, exists := got["Origin"]; exists {
			t.Fatalf("Xtream portal mismatch unexpectedly restored Origin: %+v", got)
		}
	})
}

func TestDrawerChannelSearchEscClearsBeforeClosingAndAutoScrolls(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"

	playlist := make([]model.Channel, 40)
	for i := range playlist {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("频道-%02d-超长高清测试名称", i+1),
			model.KeyURL:        fmt.Sprintf("https://iptv.example.test/live/%d.m3u8", i+1),
			model.KeyGroupTitle: "央视频道",
		}
		ch.EnsureKey()
		playlist[i] = ch
	}

	fake := newFakeNativePlayerSurface(backendKindAppleplayer)
	fake.snapshot = player.BackendSnapshot{State: "playing", Width: 1920, Height: 1080}
	a.player.sessionActive = true
	a.player.playing = true
	a.player.playlist = playlist
	a.player.playlistIdx = 28
	a.player.channel = playlist[28]
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	a.player.nativeSnap = fake.snapshot
	a.player.drawerOpen = true
	a.player.drawerTab = 3

	tt := newUITester(t, func() { a.playerView(nil) }, 960, 540)
	tt.Frame()
	tt.Frame()

	// 1. Auto-scroll brings the active channel (#29, index 28) into view inside the virtualized list without stealing focus.
	if _, ok := tt.Find(playlist[28].Name()); !ok {
		t.Fatalf("expected channel drawer to auto-scroll active channel %q into view; texts=%v", playlist[28].Name(), tt.Texts())
	}
	if a.playerExtra().filterFocused {
		t.Fatal("opening channel drawer should not steal keyboard focus into search input")
	}

	// 2. Typing into channel SearchBar narrows rows; first Escape clears filter without closing drawer, second Escape closes drawer.
	if err := tt.Click("筛选播放列表频道"); err != nil {
		t.Fatalf("focus channel search bar: %v", err)
	}
	tt.Type("频道-03")
	tt.Frame()
	if a.player.channelFilter != "频道-03" {
		t.Fatalf("channelFilter = %q, want 频道-03", a.player.channelFilter)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.player.channelFilter != "" || !a.player.drawerOpen {
		t.Fatalf("first Escape while focused: channelFilter=%q drawerOpen=%v (want empty and true)", a.player.channelFilter, a.player.drawerOpen)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.player.drawerOpen {
		t.Fatal("second Escape when channelFilter is empty should close drawer")
	}

	// 3. Unfocused Escape on Tab 3 with non-empty filter also clears filter before closing drawer.
	a.player.drawerOpen = true
	a.player.drawerTab = 3
	a.player.channelFilter = "频道-05"
	a.publishUI(changePlayerChrome)
	tt.Frame()
	// Click drawer header text so search input is unfocused.
	_ = tt.Click("频道")
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.player.channelFilter != "" || !a.player.drawerOpen {
		t.Fatalf("unfocused Escape with non-empty channelFilter: filter=%q drawerOpen=%v", a.player.channelFilter, a.player.drawerOpen)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.player.drawerOpen {
		t.Fatal("second unfocused Escape should close drawer")
	}
}

func TestSeekHoverPillEdgeClampAndVolumeHoverReveal(t *testing.T) {
	// 1. Direct edge-clamp unit assertions.
	if got := clampSeekHoverPillLeft(2, 300, 56); got != 0 {
		t.Fatalf("left edge clamp = %v, want 0", got)
	}
	if got := clampSeekHoverPillLeft(298, 300, 56); got != 244 {
		t.Fatalf("right edge clamp = %v, want 244", got)
	}
	if got := clampSeekHoverPillLeft(150, 300, 56); got != 122 {
		t.Fatalf("center placement = %v, want 122", got)
	}

	// 2. End-to-end UI test on VOD player window (where seekbar AND volume popover coexist).
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"

	ch := model.Channel{
		model.KeyName:             "VOD Hover & Volume Test",
		model.KeyURL:              "https://vod.example.test/film.mp4",
		model.KeyMediaMode:        "vod",
		model.KeyMediaDurationSec: "600",
	}
	ch.EnsureKey()

	fake := newFakeNativePlayerSurface(backendKindAppleplayer)
	fake.snapshot = player.BackendSnapshot{
		State:       "playing",
		PositionSec: 120,
		DurationSec: 600,
		Width:       1920,
		Height:      1080,
	}
	a.player.sessionActive = true
	a.player.playing = true
	a.player.volume = 0.75
	a.player.knownDuration = 600 * time.Second
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	a.player.nativeSnap = fake.snapshot
	a.playerExtra().nativeHLS = nativeHLSFinite

	tt := newUITester(t, func() { a.playerView(nil) }, 860, 520)
	tt.Frame()
	tt.Frame()

	seekBar, ok := tt.Find("播放进度")
	if !ok {
		t.Fatalf("missing seekbar 播放进度; texts=%v", tt.Texts())
	}

	// Hover near 00:00 (left edge of seekbar): timestamp pill must not clip left of seekBar.X.
	tt.MoveTo(ui.Point{X: seekBar.X + 2, Y: seekBar.Y + seekBar.H/2})
	tt.Frame()
	leftTip, ok := tt.Find("00:00")
	if !ok {
		t.Fatalf("expected 00:00 hover pill near left edge; texts=%v", tt.Texts())
	}
	if leftTip.X < seekBar.X-1 {
		t.Fatalf("hover pill clipped past left edge: tip.X=%.2f < seekBar.X=%.2f", leftTip.X, seekBar.X)
	}

	// Hover near far right end: timestamp pill must not clip right of seekBar.X + seekBar.W.
	tt.MoveTo(ui.Point{X: seekBar.X + seekBar.W - 2, Y: seekBar.Y + seekBar.H/2})
	tt.Frame()
	rightTip, ok := tt.Find("10:00")
	if !ok {
		t.Fatalf("expected 10:00 hover pill near right edge; texts=%v", tt.Texts())
	}
	if rightTip.X+rightTip.W > seekBar.X+seekBar.W+1 {
		t.Fatalf("hover pill clipped past right edge: tipRight=%.2f > barRight=%.2f", rightTip.X+rightTip.W, seekBar.X+seekBar.W)
	}

	// Hover shows a tooltip only; a click reveals the click-anchored volume card
	// with its slider, mute button and readout.
	muteBtn, ok := tt.Find("静音")
	if !ok {
		t.Fatalf("missing volume mute button; texts=%v", tt.Texts())
	}
	mutePoint := ui.Point{X: muteBtn.X + muteBtn.W/2, Y: muteBtn.Y + muteBtn.H/2}
	tt.MoveTo(mutePoint)
	tt.Frame()
	tt.Frame()
	if a.player.volumePopoverOpen {
		t.Fatal("hovering the volume button opened the volume card")
	}
	tt.ClickAt(mutePoint)
	tt.Frame()
	if !a.player.volumePopoverOpen {
		t.Fatal("clicking volume mute button on VOD seekbar chrome did not open volumePopoverOpen")
	}
	if _, ok := tt.Find("75%"); !ok {
		t.Fatalf("expected 75%% volume readout inside revealed volume popover; texts=%v", tt.Texts())
	}

	// Moving the pointer up and onto the slider keeps the card open: hover
	// neither opens nor closes a surface.
	tt.MoveTo(ui.Point{X: muteBtn.X + muteBtn.W/2, Y: 520 - 52})
	tt.Frame()
	if !a.player.volumePopoverOpen {
		t.Fatal("volume popover closed from pointer movement")
	}
	pctRect, ok := tt.Find("75%")
	if !ok {
		t.Fatal("75% volume readout disappeared")
	}
	tt.MoveTo(ui.Point{X: pctRect.X + pctRect.W/2, Y: pctRect.Y + pctRect.H/2})
	tt.Frame()
	if !a.player.volumePopoverOpen {
		t.Fatal("volume popover closed when moving onto percentage readout inside capsule")
	}
}

func TestXtreamEPGArchiveCutoffHidesExpiredCatchup(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	origNow := playerEPGNow
	playerEPGNow = func() time.Time { return now }
	t.Cleanup(func() { playerEPGNow = origNow })

	a := newApp()
	defer a.shutdown()
	a.disableVideoOpen = true
	a.settings.language = "简体中文"

	ch := model.Channel{
		model.KeyName:          "Xtream Archive 3d",
		model.KeyURL:           "https://xtream.example.test/live/u/p/101.ts",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?utc={utc}&lutc={lutc}",
		source.KeyCatchupDays:  "3",
	}
	ch.EnsureKey()

	expiredProg := epg.Programme{
		ChannelID: "101",
		Title:     "四天前过期节目",
		Start:     now.Add(-96 * time.Hour),
		Stop:      now.Add(-95 * time.Hour),
	}
	validPastProg := epg.Programme{
		ChannelID: "101",
		Title:     "两天前可回看节目",
		Start:     now.Add(-48 * time.Hour),
		Stop:      now.Add(-47 * time.Hour),
	}
	liveProg := epg.Programme{
		ChannelID: "101",
		Title:     "当前直播节目",
		Start:     now.Add(-20 * time.Minute),
		Stop:      now.Add(40 * time.Minute),
	}

	a.player.sessionActive = true
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	a.player.epgResult = &epg.LookupResult{
		Programs: []epg.Programme{expiredProg, validPastProg, liveProg},
	}

	// 1. Select the 4-day-old civil day in the EPG drawer: expired programme must NOT show 回看 or 拷贝.
	a.player.epgSelectedDay = expiredProg.Start.Local().Format("2006-01-02")
	w := companionTestSignals(a)
	a.projectPlayerChrome(w)
	a.projectPlayerGuide(w)
	view := newUITester(t, func() {
		applyAPTVTheme(w, true)
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			a.renderPlayerEPGDrawerPadded(w, &a.playerExtra().epgCompanionSearchEl, 0, 0, 0, 0)
		})
	}, 380, 640)
	view.Frame()
	view.Frame()

	if _, ok := view.Find("四天前过期节目"); !ok {
		t.Fatalf("expected expired programme title on its day; texts=%v", view.Texts())
	}
	if _, ok := view.Find("回看"); ok {
		t.Fatalf("expired programme older than 3-day Xtream archive cutoff must NOT show 回看 button; texts=%v", view.Texts())
	}

	// 2. Switch to the 2-day-old civil day: programme within 3-day cutoff MUST show 回看.
	a.player.epgSelectedDay = validPastProg.Start.Local().Format("2006-01-02")
	a.playerExtra().guideRev++
	a.projectPlayerChrome(w)
	a.projectPlayerGuide(w)
	view.Frame()
	view.Frame()
	if _, ok := view.Find("两天前可回看节目"); !ok {
		t.Fatalf("expected 2-day-old programme title; texts=%v", view.Texts())
	}
	if _, ok := view.Find("回看"); !ok {
		t.Fatalf("2-day-old programme within 3-day Xtream archive cutoff should show 回看; texts=%v", view.Texts())
	}

	// 3. Direct catchup launch rejects expired programme and accepts in-window programme.
	if a.startCatchupPlaybackWithEffectiveStop(expiredProg, expiredProg.Stop) {
		t.Fatal("startCatchupPlaybackWithEffectiveStop unexpectedly accepted programme older than archive cutoff")
	}
	if !a.startCatchupPlaybackWithEffectiveStop(validPastProg, validPastProg.Stop) {
		t.Fatal("startCatchupPlaybackWithEffectiveStop rejected valid programme within archive cutoff")
	}

	// 4. Reactive archive cutoff while EPG drawer stays open:
	// Add a programme right on the 3-day retention boundary (starts 72h - 30s ago),
	// keep the drawer open without reopening/rebuilding, advance clock by 1 minute,
	// and verify both 回看 and 拷贝 automatically disappear!
	edgeProg := epg.Programme{
		ChannelID: "101",
		Title:     "即将跨过保留期节目",
		Start:     now.Add(-72*time.Hour + 30*time.Second),
		Stop:      now.Add(-71*time.Hour + 30*time.Second),
	}
	a.player.epgResult = &epg.LookupResult{
		Programs: []epg.Programme{edgeProg, liveProg},
	}
	a.player.epgSelectedDay = edgeProg.Start.Local().Format("2006-01-02")
	a.playerExtra().guideRev++
	a.projectPlayerChrome(w)
	a.projectPlayerGuide(w)
	view.Frame()
	view.Frame()

	if _, ok := view.Find("即将跨过保留期节目"); !ok {
		t.Fatalf("expected boundary programme title; texts=%v", view.Texts())
	}
	if _, ok := view.Find("回看"); !ok {
		t.Fatalf("boundary programme inside 3-day window should initially show 回看; texts=%v", view.Texts())
	}
	if _, ok := view.Find("拷贝"); !ok {
		t.Fatalf("boundary programme inside 3-day window should initially show 拷贝; texts=%v", view.Texts())
	}

	// Advance clock by 1 minute past the 72h archive cutoff WITHOUT reopening the drawer or bumping guideRev.
	now = now.Add(time.Minute)
	view.Advance(2 * time.Second)
	view.Frame()

	if _, ok := view.Find("回看"); ok {
		t.Fatalf("回看 stayed visible after programme crossed archive retention cutoff while drawer remained open; texts=%v", view.Texts())
	}
	if _, ok := view.Find("拷贝"); ok {
		t.Fatalf("拷贝 stayed visible after programme crossed archive retention cutoff while drawer remained open; texts=%v", view.Texts())
	}
}

func TestPlayerHoverTruncatedFullscreenTitleAndDrawerRowSingleEscapeImmediate(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"

	longChName := "超长超长超长超长超长超长超长超长超长超长超长超长超长超长超长超长旗舰高清频道-4K-HDR-DolbyVision"
	otherChName := "另一个超长超长超长超长超长超长超长超长超长超长超长超长超长超长超长超长测试备用频道-2"
	ch1 := model.Channel{
		model.KeyName:       longChName,
		model.KeyURL:        "https://iptv.example.test/live/1.m3u8",
		model.KeyGroupTitle: "超长分组名称超长分组名称超长分组名称超长分组名称",
	}
	ch2 := model.Channel{
		model.KeyName:       otherChName,
		model.KeyURL:        "https://iptv.example.test/live/2.m3u8",
		model.KeyGroupTitle: "超长分组名称超长分组名称超长分组名称超长分组名称",
	}
	ch1.EnsureKey()
	ch2.EnsureKey()

	fake := newFakeNativePlayerSurface(backendKindAppleplayer)
	fake.snapshot = player.BackendSnapshot{State: "playing", Width: 1920, Height: 1080}
	a.player.sessionActive = true
	a.player.playing = true
	a.player.playlist = []model.Channel{ch1, ch2}
	a.player.playlistIdx = 0
	a.player.channel = ch1
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	a.player.nativeSnap = fake.snapshot
	a.player.fullScreen = true
	a.player.drawerOpen = true
	a.player.drawerTab = 3

	// Narrow viewport forces both top-bar/HUD channel title and drawer channel row text to truncate.
	tt := newUITester(t, func() { a.playerView(nil) }, 480, 420)
	tt.Frame()
	tt.Frame()

	// 1. Hover over the truncated drawer channel row past tooltip hover delay -> single Esc immediately closes drawer!
	drawerRowRect, ok := tt.Find(otherChName)
	if !ok {
		t.Fatalf("expected drawer channel name %q in rendered UI; texts=%v", otherChName, tt.Texts())
	}
	tt.MoveTo(ui.Point{X: drawerRowRect.X + min(24, drawerRowRect.W/2), Y: drawerRowRect.Y + drawerRowRect.H/2})
	tt.Advance(1200 * time.Millisecond)
	tt.Frame()

	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.player.drawerOpen {
		t.Fatal("first Escape while hovering truncated drawer channel name failed to close drawer immediately")
	}
	if !a.player.fullScreen {
		t.Fatal("first Escape should close open drawer before exiting fullscreen")
	}

	// 2. Move pointer to reveal top bar in fullscreen, hover truncated fullscreen channel title past tooltip delay -> single Esc immediately exits fullscreen!
	tt.MoveTo(ui.Point{X: 120, Y: 18})
	tt.Frame()
	titleRect, ok := tt.Find(longChName)
	if !ok {
		t.Fatalf("expected fullscreen channel title %q in top bar/HUD; texts=%v", longChName, tt.Texts())
	}
	tt.MoveTo(ui.Point{X: titleRect.X + min(24, titleRect.W/2), Y: titleRect.Y + titleRect.H/2})
	tt.Advance(1200 * time.Millisecond)
	tt.Frame()

	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.player.fullScreen {
		t.Fatal("first Escape while hovering truncated fullscreen title failed to exit fullscreen immediately")
	}
}

func TestPlayerFusionAudioLoopbackProbeAndStalkerSessionPersistence(t *testing.T) {
	t.Run("probeFusionAudioRelay bypasses environment proxy and preserves single-use HLS upstream token", func(t *testing.T) {
		var upstreamHits atomic.Int32
		audioOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if upstreamHits.Add(1) > 1 {
				http.Error(w, "single-use audio playlist fetched twice", http.StatusGone)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\naudio0.aac\n#EXT-X-ENDLIST\n")
		}))
		defer audioOrigin.Close()

		// Poison HTTP_PROXY / NO_PROXY to a dead port: loopbackRelayProbeClient (Proxy: nil) must never consult it.
		t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
		t.Setenv("http_proxy", "http://127.0.0.1:1")
		t.Setenv("NO_PROXY", "")
		t.Setenv("no_proxy", "")

		relay := player.NewRelayServer(false)
		defer relay.Close()
		sess, err := relay.StartSession(context.Background(), player.StreamOptions{
			URL:                audioOrigin.URL + "/single-use-audio.m3u8",
			HTTPClient:         audioOrigin.Client(),
			DisableSystemProxy: true,
			Timeout:            3 * time.Second,
		})
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Stop()
		if sess.RelayMode != "hls-proxy" {
			t.Fatalf("RelayMode = %q, want hls-proxy", sess.RelayMode)
		}

		if err := probeFusionAudioRelay(context.Background(), sess, "简体中文"); err != nil {
			t.Fatalf("probeFusionAudioRelay failed: %v", err)
		}
		if upstreamHits.Load() != 1 {
			t.Fatalf("upstreamHits after pre-open probe = %d, want 1", upstreamHits.Load())
		}

		// Subsequent real player GET on sess.LocalURL must hit the cached pre-open probe response instead of burning a 2nd upstream hit!
		resp, err := loopbackRelayProbeClient.Get(sess.LocalURL)
		if err != nil {
			t.Fatalf("player GET LocalURL: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "#EXTM3U") {
			t.Fatalf("player GET status=%d body=%q", resp.StatusCode, string(body))
		}
		if upstreamHits.Load() != 1 {
			t.Fatalf("single-use upstream was hit %d times, want 1 (cached from BeginPreOpenProbe)", upstreamHits.Load())
		}
	})

	t.Run("Stalker playback token refresh persists refreshed session and opens native surface directly", func(t *testing.T) {
		var handshakeHits atomic.Int32
		var portalSrv *httptest.Server
		portalSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			action := r.URL.Query().Get("action")
			switch action {
			case "create_link":
				if r.Header.Get("Authorization") != "Bearer refreshed-tok-99" {
					// Return empty payload with expired token so StalkerClient re-handshakes!
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"js":{"cmd":""}}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"js":{"cmd":"ffmpeg %s/live/stalker-ch1.m3u8"}}`, portalSrv.URL)
			case "handshake":
				handshakeHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"js":{"token":"refreshed-tok-99"}}`)
			case "get_profile":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"js":{"id":1}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer portalSrv.Close()

		st := openMemoryStore(t)
		a := newAppWithStore(st)
		defer a.shutdown()
		a.settings.useSystemHTTPProxy = false
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()

		cfg := &model.Config{
			ID:        "stalker-cfg-1",
			Title:     "Stalker Portal",
			Type:      model.ConfigTypeStalker,
			RemoteURL: portalSrv.URL + "/c/",
			Password:  "00:1A:79:AA:BB:CC",
			MetaData: map[string]string{
				"endpoint": portalSrv.URL + "/server/load.php",
				"token":    "expired-tok-00",
			},
		}
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		ch := model.Channel{
			model.KeyName:             "Stalker HD 1",
			model.KeyURL:              portalSrv.URL + "/placeholder",
			model.KeyStalkerCmd:       "ffrt http://localhost/ch/101",
			model.KeyStalkerPortal:    cfg.RemoteURL,
			model.KeyStalkerMAC:       cfg.Password,
			model.KeyStalkerMediaType: "itv",
			model.KeySourceConfigID:   cfg.ID,
		}
		ch.EnsureKey()
		cfg.Channels = []model.Channel{ch}
		a.configs = []*model.Config{cfg}
		a.configsByID = map[string]*model.Config{cfg.ID: cfg}

		doneCh := make(chan struct{}, 4)
		cleanupUI := installLiveUIDispatchForZapTest(a, func(fn func()) {
			fn()
			select {
			case doneCh <- struct{}{}:
			default:
			}
		})
		defer cleanupUI()

		fake := newFakeNativePlayerSurface(backendKindAppleplayer)
		origFactory := newNativePlayerSurface
		newNativePlayerSurface = func() (nativePlayerSurface, error) { return fake, nil }
		defer func() { newNativePlayerSurface = origFactory }()

		a.player.configID = cfg.ID
		a.player.channel = ch.Clone()
		a.player.playlist = []model.Channel{ch}
		a.player.sessionActive = true
		a.player.playing = true

		if errMsg := a.preparePlayerPlaybackAttempt(false, true, playerStartPoint{}, false); errMsg != "" {
			t.Fatalf("preparePlayerPlaybackAttempt errMsg = %q", errMsg)
		}
		select {
		case <-doneCh:
		case <-time.After(4 * time.Second):
			t.Fatal("timed out waiting for async Stalker CreateLinkForMedia dispatch")
		}

		if handshakeHits.Load() != 1 {
			t.Fatalf("handshakeHits = %d, want 1", handshakeHits.Load())
		}
		if cfg.MetaData["token"] != "refreshed-tok-99" {
			t.Fatalf("cfg.MetaData[token] = %q, want refreshed-tok-99", cfg.MetaData["token"])
		}
		persisted, err := st.GetConfig(cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		if persisted.MetaData["token"] != "refreshed-tok-99" {
			t.Fatalf("persisted MetaData[token] = %q, want refreshed-tok-99", persisted.MetaData["token"])
		}
		fake.mu.Lock()
		opened := fake.opened
		fake.mu.Unlock()
		if !opened {
			t.Fatal("expected Stalker resolved stream to open native player surface directly")
		}
	})
}

func TestProxyCacheCanonicalKeyPreservesExplicitDefaultPorts(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{raw: "http://host/live.m3u8", want: "http://host/live.m3u8"},
		{raw: "http://host:80/live.m3u8", want: "http://host:80/live.m3u8"},
		{raw: "HTTP://user:pw@HOST:080/live.m3u8#frag", want: "http://host:080/live.m3u8"},
		{raw: "https://host/live.m3u8", want: "https://host/live.m3u8"},
		{raw: "https://host:443/live.m3u8", want: "https://host:443/live.m3u8"},
		{raw: "HTTPS://user@HOST:0443/live.m3u8#frag", want: "https://host:0443/live.m3u8"},
		{raw: "https://host", want: "https://host"},
		{raw: "https://host:443", want: "https://host:443"},
		{raw: "http://host./live.m3u8", want: "http://host./live.m3u8"},
		{raw: "http://[fe80::1%2525en0]:080/live.m3u8", want: "http://[fe80::1%2525en0]:080/live.m3u8"},
		{raw: "http://[fe80::1%25en0%5Dtest]:080/live.m3u8", want: "http://[fe80::1%25en0%5Dtest]:080/live.m3u8"},
		{raw: "http://[fe80::1%25en0]:080/live.m3u8", want: "http://[fe80::1%25en0]:080/live.m3u8"},
	}
	for _, tc := range cases {
		if got := canonicalSystemProxyCacheKey(tc.raw); got != tc.want {
			t.Fatalf("canonicalSystemProxyCacheKey(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	if canonicalSystemProxyCacheKey("http://[fe80::1%25en0%5Dtest]:080/live.m3u8") == canonicalSystemProxyCacheKey("http://[fe80::1%25en0]:080/live.m3u8") {
		t.Fatal("IPv6 zone containing encoded ']' must not alias truncated zone in cache")
	}
	if canonicalSystemProxyCacheKey("http://host/live.m3u8") == canonicalSystemProxyCacheKey("http://host:80/live.m3u8") {
		t.Fatal("http://host/live.m3u8 and http://host:80/live.m3u8 must have distinct canonical cache keys")
	}
	if canonicalSystemProxyCacheKey("http://host:80/live.m3u8") == canonicalSystemProxyCacheKey("http://host:080/live.m3u8") {
		t.Fatal("http://host:80/live.m3u8 and http://host:080/live.m3u8 must have distinct canonical cache keys")
	}
	if canonicalSystemProxyCacheKey("https://host") == canonicalSystemProxyCacheKey("https://host:443") {
		t.Fatal("https://host and https://host:443 must have distinct canonical cache keys")
	}
	if canonicalSystemProxyCacheKey("https://host:443/live.m3u8") == canonicalSystemProxyCacheKey("https://host:0443/live.m3u8") {
		t.Fatal("https://host:443/live.m3u8 and https://host:0443/live.m3u8 must have distinct canonical cache keys")
	}

	a := newApp()
	defer a.shutdown()
	now := time.Date(2026, 12, 9, 4, 0, 0, 0, time.UTC)
	origNow := nativeSysProxyNow
	nativeSysProxyNow = func() time.Time { return now }
	defer func() { nativeSysProxyNow = origNow }()

	queued := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { queued <- fn }

	var calls atomic.Int32
	// Port-sensitive PAC: explicit :80 -> PROXY while portless http -> DIRECT;
	// portless https -> PROXY while explicit :443 -> DIRECT.
	pacLookup := func(raw string) (string, error) {
		calls.Add(1)
		u, err := url.Parse(raw)
		if err != nil {
			return "", err
		}
		switch {
		case u.Scheme == "http" && u.Port() == "080":
			return "", nil
		case u.Scheme == "http" && u.Port() == "80":
			return "http://pac.example.test:8080", nil
		case u.Scheme == "http":
			return "", nil
		case u.Scheme == "https" && u.Port() == "0443":
			return "http://pac.example.test:8080", nil
		case u.Scheme == "https" && u.Port() == "443":
			return "", nil
		default:
			return "http://pac.example.test:8080", nil
		}
	}

	ctx := context.Background()
	resolveCold := func(reqID uint64, target string) bool {
		t.Helper()
		a.player.loadReqID = reqID
		var syncDone, got bool
		a.deferNativePlayerProxyLookup(ctx, reqID, target, pacLookup, func(useProxy bool) {
			syncDone = true
			got = useProxy
		})
		if syncDone {
			t.Fatalf("expected cold PAC lookup for %q, but hit warm cache synchronously", target)
		}
		select {
		case fn := <-queued:
			fn()
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for PAC lookup of %q", target)
		}
		return got
	}

	if got := resolveCold(1, "http://host/live.m3u8"); got {
		t.Fatalf("http://host/live.m3u8 useProxy = %v, want false (DIRECT)", got)
	}
	if got := resolveCold(2, "http://host:80/live.m3u8"); !got {
		t.Fatalf("http://host:80/live.m3u8 useProxy = %v, want true (PROXY)", got)
	}
	if got := resolveCold(3, "https://host/live.m3u8"); !got {
		t.Fatalf("https://host/live.m3u8 useProxy = %v, want true (PROXY)", got)
	}
	if got := resolveCold(4, "https://host:443/live.m3u8"); got {
		t.Fatalf("https://host:443/live.m3u8 useProxy = %v, want false (DIRECT)", got)
	}
	if calls.Load() != 4 {
		t.Fatalf("PAC lookup calls = %d, want 4 distinct cold lookups", calls.Load())
	}

	// Zero-padded :080 / :0443 must NOT alias :80 / :443 in cache (matching CFNetwork raw port spelling).
	if got := resolveCold(5, "http://host:080/live.m3u8"); got {
		t.Fatalf("http://host:080/live.m3u8 useProxy = %v, want false (DIRECT, distinct from :80)", got)
	}
	if got := resolveCold(6, "https://host:0443/live.m3u8"); !got {
		t.Fatalf("https://host:0443/live.m3u8 useProxy = %v, want true (PROXY, distinct from :443)", got)
	}
	if calls.Load() != 6 {
		t.Fatalf("PAC lookup calls = %d, want 6 distinct cold lookups", calls.Load())
	}

	// Warm synchronous lookups with matching exact port spellings hit their own cache entries!
	a.player.loadReqID = 7
	var syncHTTP80, proxyHTTP80 bool
	a.deferNativePlayerProxyLookup(ctx, 7, "HTTP://user@HOST:80/live.m3u8#frag", pacLookup, func(useProxy bool) {
		syncHTTP80, proxyHTTP80 = true, useProxy
	})
	if !syncHTTP80 || !proxyHTTP80 || calls.Load() != 6 {
		t.Fatalf("warm http://host:80 hit: sync=%v useProxy=%v calls=%d", syncHTTP80, proxyHTTP80, calls.Load())
	}

	a.player.loadReqID = 8
	var syncHTTP080 bool
	proxyHTTP080 := true
	a.deferNativePlayerProxyLookup(ctx, 8, "HTTP://user@HOST:080/live.m3u8#frag", pacLookup, func(useProxy bool) {
		syncHTTP080, proxyHTTP080 = true, useProxy
	})
	if !syncHTTP080 || proxyHTTP080 || calls.Load() != 6 {
		t.Fatalf("warm http://host:080 hit: sync=%v useProxy=%v calls=%d", syncHTTP080, proxyHTTP080, calls.Load())
	}

	a.player.loadReqID = 9
	var syncHTTPS443 bool
	proxyHTTPS443 := true
	a.deferNativePlayerProxyLookup(ctx, 9, "HTTPS://HOST:443/live.m3u8#frag", pacLookup, func(useProxy bool) {
		syncHTTPS443, proxyHTTPS443 = true, useProxy
	})
	if !syncHTTPS443 || proxyHTTPS443 || calls.Load() != 6 {
		t.Fatalf("warm https://host:443 hit: sync=%v useProxy=%v calls=%d", syncHTTPS443, proxyHTTPS443, calls.Load())
	}
}

func TestNativeOpenLiveStreamUnclassifiedHLSNotPinnedLive(t *testing.T) {
	t.Run("Quick Play unclassified finite m3u8 opens with LiveStream=false while confirmed IPTV live channel opens with LiveStream=true", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
		}))
		defer srv.Close()

		a := newApp()
		defer a.shutdown()
		a.settings.useSystemHTTPProxy = false
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		a.dispatchFn = func(fn func()) { fn() }

		fakeQuickPlay := newFakeNativePlayerSurface(backendKindAppleplayer)
		origFactory := newNativePlayerSurface
		newNativePlayerSurface = func() (nativePlayerSurface, error) { return fakeQuickPlay, nil }
		defer func() { newNativePlayerSurface = origFactory }()

		// 1. Unclassified Quick Play .m3u8 (nativeLoadUnknown): must pass LiveStream=false!
		qpURL := srv.URL + "/quickplay/finite.m3u8"
		a.player.configID = ""
		a.player.channel = model.Channel{model.KeyName: "Quick Play Finite HLS", model.KeyURL: qpURL}
		a.player.sessionActive = true
		a.player.playing = true
		a.player.loadReqID = 101

		ctx1, cancel1 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel1()
		if !a.startNativePlayerPlayback(ctx1, cancel1, 101, player.StreamOptions{
			URL:                qpURL,
			DisableSystemProxy: true,
			Timeout:            3 * time.Second,
		}, "", func() { t.Fatal("unexpected fallback") }) {
			t.Fatal("Quick Play startNativePlayerPlayback failed")
		}
		fakeQuickPlay.mu.Lock()
		qpOpened := fakeQuickPlay.opened
		qpLive := fakeQuickPlay.openReq.LiveStream
		fakeQuickPlay.mu.Unlock()
		if !qpOpened || qpLive {
			t.Fatalf("unclassified Quick Play .m3u8 open=(%v, LiveStream=%v), want (true, false)", qpOpened, qpLive)
		}
		if a.nativeOpenLiveStream(nativeLoadUnknown, "https://cdn.example.test/vod/clip.m3u") {
			t.Fatal("nativeOpenLiveStream(nativeLoadUnknown, .m3u) = true, want false")
		}

		// 2. Confirmed IPTV live channel (explicit live media mode or Xtream live stream): must pass LiveStream=true!
		fakeLive := newFakeNativePlayerSurface(backendKindAppleplayer)
		newNativePlayerSurface = func() (nativePlayerSurface, error) { return fakeLive, nil }

		xtreamCfg := &model.Config{ID: "cfg-xtream-live", Type: model.ConfigTypeXtream}
		liveURL := srv.URL + "/live/user/pass/501.m3u8"
		liveCh := model.Channel{
			model.KeyName:     "Confirmed IPTV Live",
			model.KeyURL:      liveURL,
			model.KeyStreamID: "501",
		}
		liveCh.EnsureKey()
		xtreamCfg.Channels = []model.Channel{liveCh}
		a.configs = []*model.Config{xtreamCfg}
		a.configsByID = map[string]*model.Config{xtreamCfg.ID: xtreamCfg}

		if a.player.relaySess != nil {
			a.player.relaySess.Stop()
			a.player.relaySess = nil
		}
		a.player.nativeSurf = nil
		a.player.configID = xtreamCfg.ID
		a.player.channel = liveCh
		a.player.loadReqID = 102

		ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel2()
		if !a.startNativePlayerPlayback(ctx2, cancel2, 102, player.StreamOptions{
			URL:                liveURL,
			DisableSystemProxy: true,
			Timeout:            3 * time.Second,
		}, "", func() { t.Fatal("unexpected fallback") }) {
			t.Fatal("confirmed live startNativePlayerPlayback failed")
		}
		fakeLive.mu.Lock()
		liveOpened := fakeLive.opened
		liveFlag := fakeLive.openReq.LiveStream
		fakeLive.mu.Unlock()
		if !liveOpened || !liveFlag {
			t.Fatalf("confirmed IPTV live channel open=(%v, LiveStream=%v), want (true, true)", liveOpened, liveFlag)
		}

		// 3. Lookback session: rolling live-following lookback -> true; bounded past archive -> false.
		past := time.Now().Add(-2 * time.Hour)
		a.player.lookback = &player.LookBackSession{
			ProgramStart:        past,
			ProgramEnd:          past.Add(time.Hour),
			CatchupURL:          "https://iptv.example.test/catchup/news.m3u8",
			FollowsLiveTimeline: true,
		}
		if !a.nativeOpenLiveStream(nativeLoadFinite, a.player.lookback.CatchupURL) {
			t.Fatal("rolling live-following lookback expected LiveStream=true")
		}
		a.player.lookback.FollowsLiveTimeline = false
		if a.nativeOpenLiveStream(nativeLoadFinite, a.player.lookback.CatchupURL) {
			t.Fatal("bounded finite archive lookback expected LiveStream=false")
		}
	})
}

func TestManagedChannelHTTPClientRelayPoolReusesSingleUpstreamTCPConnection(t *testing.T) {
	var newConns atomic.Int32
	var ch1Hits, ch2Hits atomic.Int32
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/ch1.m3u8":
			ch1Hits.Add(1)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg1.ts\n")
		case "/live/ch2.m3u8":
			ch2Hits.Add(1)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg2.ts\n")
		default:
			http.NotFound(w, r)
		}
	}))
	origin.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	origin.Start()
	defer origin.Close()

	a := newApp()
	defer a.shutdown()
	a.settings.useSystemHTTPProxy = false
	a.relaySrv = player.NewRelayServer(false)
	defer a.relaySrv.Close()

	ch1 := model.Channel{model.KeyName: "Channel 1", model.KeyURL: origin.URL + "/live/ch1.m3u8"}
	ch2 := model.Channel{model.KeyName: "Channel 2", model.KeyURL: origin.URL + "/live/ch2.m3u8"}
	ch1.EnsureKey()
	ch2.EnsureKey()
	cfg := &model.Config{
		ID:       "cfg-reuse",
		Type:     model.ConfigTypeRemote,
		Channels: []model.Channel{ch1, ch2},
	}
	a.configs = []*model.Config{cfg}
	a.configsByID = map[string]*model.Config{cfg.ID: cfg}

	client1, err := a.httpClientForChannel(cfg, ch1)
	if err != nil {
		t.Fatalf("httpClientForChannel(ch1): %v", err)
	}
	sess1, err := a.relaySrv.StartNativeProxySession(context.Background(), player.SessionRequest{
		URL:                ch1.URL(),
		HTTPClient:         client1,
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession(ch1): %v", err)
	}
	resp1, err := loopbackRelayProbeClient.Get(sess1.LocalURL)
	if err != nil {
		t.Fatalf("GET ch1 LocalURL: %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK || !strings.Contains(string(body1), "/proxy/") || ch1Hits.Load() != 1 {
		t.Fatalf("ch1 response status=%d hits=%d body=%q", resp1.StatusCode, ch1Hits.Load(), string(body1))
	}
	sess1.Stop()

	client2, err := a.httpClientForChannel(cfg, ch2)
	if err != nil {
		t.Fatalf("httpClientForChannel(ch2): %v", err)
	}
	sess2, err := a.relaySrv.StartNativeProxySession(context.Background(), player.SessionRequest{
		URL:                ch2.URL(),
		HTTPClient:         client2,
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession(ch2): %v", err)
	}
	resp2, err := loopbackRelayProbeClient.Get(sess2.LocalURL)
	if err != nil {
		t.Fatalf("GET ch2 LocalURL: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || !strings.Contains(string(body2), "/proxy/") || ch2Hits.Load() != 1 {
		t.Fatalf("ch2 response status=%d hits=%d body=%q", resp2.StatusCode, ch2Hits.Load(), string(body2))
	}
	sess2.Stop()

	if got := newConns.Load(); got != 1 {
		t.Fatalf("upstream TCP connections across Channel 1 -> Channel 2 switch = %d, want 1", got)
	}
}

func TestOpenOrTogglePlayerTabFromMenuOpensRequestedDrawerTab(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"

	ch1 := model.Channel{model.KeyName: "菜单测试台 1", model.KeyURL: "https://iptv.example.test/live/1.ts"}
	ch2 := model.Channel{model.KeyName: "菜单测试台 2", model.KeyURL: "https://iptv.example.test/live/2.ts"}
	ch1.EnsureKey()
	ch2.EnsureKey()

	fake := newFakeNativePlayerSurface(backendKindAppleplayer)
	fake.snapshot = player.BackendSnapshot{State: "playing", Width: 1280, Height: 720}
	a.player.sessionActive = true
	a.player.playing = true
	a.player.playlist = []model.Channel{ch1, ch2}
	a.player.playlistIdx = 0
	a.player.channel = ch1
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	a.player.nativeSnap = fake.snapshot
	a.player.drawerOpen = false
	a.player.drawerTab = 0

	tt := newUITester(t, func() { a.playerView(nil) }, 960, 540)
	tt.Frame()

	// Regression: clicking "频道列表" in the gear DropdownMenu calls
	// openOrTogglePlayerTab(3, false, true) directly without calling
	// afterChromeMutation(). Previously w.player.drawerTab stayed at 0 and the
	// drawer's ui.Watch immediately clobbered a.player.drawerTab back to 0 ("信息").
	if !a.openOrTogglePlayerTab(3, false, true) {
		t.Fatal("openOrTogglePlayerTab(3, false, true) returned false")
	}
	tt.Frame()
	tt.Frame()

	if !a.player.drawerOpen || a.player.drawerTab != 3 {
		t.Fatalf("after openOrTogglePlayerTab(3): drawerOpen=%v drawerTab=%d, want true / 3", a.player.drawerOpen, a.player.drawerTab)
	}
	if _, ok := tt.Find("菜单测试台 2"); !ok {
		t.Fatalf("expected channel list drawer to render playlist item %q, texts=%v", "菜单测试台 2", tt.Texts())
	}

	// Clicking another tab inside the mounted drawer still switches cleanly.
	if err := tt.Click("信息"); err != nil {
		t.Fatalf("click 信息 tab: %v", err)
	}
	tt.Frame()
	if a.player.drawerTab != 0 {
		t.Fatalf("after clicking 信息 tab: drawerTab=%d, want 0", a.player.drawerTab)
	}

	// Toggling the same tab closes the drawer cleanly.
	if !a.openOrTogglePlayerTab(0, false, true) {
		t.Fatal("openOrTogglePlayerTab(0, false, true) returned false")
	}
	tt.Frame()
	if a.player.drawerOpen {
		t.Fatal("expected toggling active tab 0 to close drawer")
	}
}

func TestResolveFavoriteLocalConfigIDs(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "fav-local.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	a := newApp()
	defer a.shutdown()
	a.store = st

	chDirect := model.Channel{model.KeyName: "Local Direct", model.KeyURL: "/media/direct.mp4"}
	chDirect.EnsureKey()
	chDirect.EnsureEntryID("e-direct")

	chByKey := model.Channel{model.KeyName: "Local Key Match", model.KeyURL: "/media/bykey.mp4"}
	chByKey.EnsureKey()
	chByKey.EnsureEntryID("e-bykey")

	subRoute := model.Channel{model.KeyName: "Sub Route", model.KeyURL: "/media/sub.mp4"}
	subRoute.EnsureKey()
	chMerged := model.Channel{model.KeyName: "Merged Parent", model.KeyURL: "https://example.test/main.m3u8"}
	chMerged.EnsureKey()
	chMerged.EnsureEntryID("e-merged")
	chMerged.SetSubChannels([]model.Channel{subRoute})

	localCfg := &model.Config{
		ID:       "cfg-local-1",
		Title:    "Local Playlist",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{chDirect, chByKey, chMerged},
	}
	remoteCfg := &model.Config{
		ID:        "cfg-remote-1",
		Title:     "Remote Playlist",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.test/list.m3u",
		Channels:  []model.Channel{{model.KeyName: "Remote", model.KeyURL: "/media/forged.mp4"}},
	}
	if err := st.SaveConfig(localCfg); err != nil {
		t.Fatalf("SaveConfig local: %v", err)
	}
	if err := st.SaveConfig(remoteCfg); err != nil {
		t.Fatalf("SaveConfig remote: %v", err)
	}
	a.configs = []*model.Config{localCfg, remoteCfg}
	a.configsByID = nil

	favDirect := chDirect.Clone()
	favDirect[model.KeySourceConfigID] = localCfg.ID

	favKeyNoEntry := model.Channel{model.KeyName: chByKey.Name(), model.KeyURL: chByKey.URL(), model.KeySourceConfigID: localCfg.ID}
	favKeyNoEntry.EnsureKey()

	favSub := subRoute.Clone()
	favSub[model.KeySourceConfigID] = localCfg.ID

	favSubForgedName := model.Channel{model.KeyName: "Sub Fav Forged", model.KeyURL: "/media/sub.mp4", model.KeySourceConfigID: localCfg.ID}
	favSubForgedName.EnsureKey()

	favLegacyBlank := model.Channel{model.KeyName: chDirect.Name(), model.KeyURL: chDirect.URL()}
	favLegacyBlank.EnsureKey()

	favTampered := model.Channel{model.KeyName: "Forged", model.KeyURL: "/etc/passwd", model.KeySourceConfigID: localCfg.ID}
	favTampered.EnsureKey()

	favDeletedCfg := model.Channel{model.KeyName: "Deleted", model.KeyURL: "/media/direct.mp4", model.KeySourceConfigID: "cfg-deleted"}
	favDeletedCfg.EnsureKey()

	favRemote := model.Channel{model.KeyName: "Remote", model.KeyURL: "/media/forged.mp4", model.KeySourceConfigID: remoteCfg.ID}
	favRemote.EnsureKey()

	items := []model.Channel{favDirect, favKeyNoEntry, favSub, favSubForgedName, favLegacyBlank, favTampered, favDeletedCfg, favRemote}
	got := a.resolveFavoriteLocalConfigIDs(items)
	if len(got) != len(items) {
		t.Fatalf("len(resolveFavoriteLocalConfigIDs) = %d, want %d", len(got), len(items))
	}
	want := []string{localCfg.ID, localCfg.ID, localCfg.ID, "", localCfg.ID, "", "", ""}
	for i, item := range items {
		single := a.verifiedFavoriteLocalConfigID(item)
		if got[i] != want[i] || got[i] != single {
			t.Fatalf("item[%d] (%s): batch=%q single=%q want=%q", i, item.Name(), got[i], single, want[i])
		}
	}
}

func TestPlayerCE16BackslashURLPathExtension(t *testing.T) {
	// CE-1.6: URL path extension checks must use path.Ext (forward-slash URL
	// semantics), never OS filepath.Ext which treats '\' as a separator on Windows.
	if got := nativeStreamExtension(`https://example.test/dir\clip.mp4`); got != ".mp4" {
		t.Fatalf("nativeStreamExtension backslash path = %q, want .mp4", got)
	}
	if got := nativeStreamExtension(`https://example.test/a.mp4\segment`); got != `.mp4\segment` {
		t.Fatalf("nativeStreamExtension dot-before-backslash = %q, want .mp4\\segment (POSIX path.Ext semantics)", got)
	}
	if !nativeHLSProbeCandidate(`https://example.test/live\channel.m3u8`) {
		t.Fatal("nativeHLSProbeCandidate should accept .m3u8 with backslash in URL path")
	}
	if !nativeHLSProbeCandidate(`https://example.test/a.mp4\segment`) {
		t.Fatal("nativeHLSProbeCandidate should treat .mp4\\segment as non-.mp4 via path.Ext")
	}
	if nativeHLSProbeCandidate(`https://example.test/dir\movie.mp4`) {
		t.Fatal("nativeHLSProbeCandidate should reject .mp4 with backslash in URL path")
	}
}

func TestPlayerCE21NetEnvVersionAndInvalidateSystemProxyCache(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	// CE-2.1: typed struct key eliminates the old (netStatusReq<<32)^manualVer XOR collision.
	vZero := playerNetEnvVersion{netStatusReq: 0, manualVer: 0}
	vXorCollided := playerNetEnvVersion{netStatusReq: 1, manualVer: 1 << 32}
	if vZero == vXorCollided {
		t.Fatal("playerNetEnvVersion must not collide on (1<<32) ^ (1<<32)")
	}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	origNow := nativeSysProxyNow
	nativeSysProxyNow = func() time.Time { return now }
	defer func() { nativeSysProxyNow = origNow }()

	target := "http://example.test/live.m3u8"
	v1 := a.currentPlayerNetEnvVersion()
	a.storeCachedNativeSystemProxy(target, true, v1)
	if useProxy, ok := a.lookupCachedNativeSystemProxy(target, v1); !ok || !useProxy {
		t.Fatalf("expected warm proxy cache hit before invalidation, got (%v, %v)", useProxy, ok)
	}

	a.invalidateSystemProxyCache()
	v2 := a.currentPlayerNetEnvVersion()
	if v2 == v1 || v2.manualVer != v1.manualVer+1 {
		t.Fatalf("invalidateSystemProxyCache version = %+v, want manualVer=%d", v2, v1.manualVer+1)
	}
	if _, ok := a.lookupCachedNativeSystemProxy(target, v2); ok {
		t.Fatal("expected cache miss after invalidateSystemProxyCache")
	}
	if _, ok := a.lookupCachedNativeSystemProxy(target, v1); ok {
		t.Fatal("expected sysProxyCache cleared after invalidateSystemProxyCache")
	}
}

func TestRecordPlayerConnectLatencyIsOneShotPerLoad(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	a.player.loadStartedAt = time.Now().Add(-350 * time.Millisecond)
	a.player.connectLatencyMs = 0
	a.recordPlayerConnectLatency()
	first := a.player.connectLatencyMs
	if first < 300 || first > 2000 {
		t.Fatalf("first connectLatencyMs = %d, want ~350ms", first)
	}

	// Subsequent playback snapshots while the stream keeps playing MUST NOT keep
	// overwriting connectLatencyMs with elapsed playback time.
	a.player.loadStartedAt = time.Now().Add(-8500 * time.Millisecond)
	a.recordPlayerConnectLatency()
	if a.player.connectLatencyMs != first {
		t.Fatalf("connectLatencyMs drifted on subsequent snapshot: got %d, want frozen %d", a.player.connectLatencyMs, first)
	}
}
