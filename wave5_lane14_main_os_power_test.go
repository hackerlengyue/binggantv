package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/egoist/mygo"

	"binggantv/internal/dlna"
	"binggantv/internal/model"
	"binggantv/internal/preview"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

// Fix 1: OnOpenFile (macOS) and OnSecondInstance (Windows) before WhenReady must
// buffer until ready instead of calling openMainWindow/NewWindow prematurely,
// and an older buffered Finder video batch must never cancel a newer
// second-instance file open.
func TestWave5Lane14OpenFileAndSecondInstancePreReadyBuffering(t *testing.T) {
	t.Run("pre-ready Finder batch + playlist + activate drain cleanly when latest", func(t *testing.T) {
		a := newApp()
		a.settings.language = "en"
		dir := t.TempDir()
		playlistPath := filepath.Join(dir, "cold.m3u")
		vidB := filepath.Join(dir, "B.mp4")
		vidA := filepath.Join(dir, "A.mp4")
		for _, p := range []string{playlistPath, vidB, vidA} {
			if err := os.WriteFile(p, []byte("fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		prevPlaylist := droppedPlaylistImporter
		prevVideo := droppedLocalVideoOpener
		t.Cleanup(func() {
			droppedPlaylistImporter = prevPlaylist
			droppedLocalVideoOpener = prevVideo
		})

		var ready atomic.Bool
		var mainOpens int
		openMain := func() *mygo.Window {
			if !ready.Load() {
				t.Fatal("openMainWindow called before WhenReady (would panic in mygo.NewWindow)")
			}
			mainOpens++
			return nil
		}

		var importedPlaylists []string
		droppedPlaylistImporter = func(_ *app, path string, _ uint64) {
			if !ready.Load() {
				t.Fatalf("playlist imported before WhenReady: %s", path)
			}
			importedPlaylists = append(importedPlaylists, path)
		}
		var openedBatches [][]string
		droppedLocalVideoOpener = func(_ *app, _ model.Channel, playlist []model.Channel, _ int) {
			if !ready.Load() {
				t.Fatal("local video opened before WhenReady")
			}
			var names []string
			for _, ch := range playlist {
				names = append(names, ch.Name())
			}
			openedBatches = append(openedBatches, names)
		}

		var posted []func()
		post := func(fn func()) { posted = append(posted, fn) }
		coord := newDesktopLaunchCoordinator(a, openMain, post)

		coord.onOpenFile(playlistPath)
		coord.onOpenFile(vidB)
		coord.onOpenFile(vidA)
		coord.onActivate(false)

		if !a.launchIntentHandled.Load() {
			t.Fatal("pre-ready launch events did not mark launchIntentHandled")
		}
		if mainOpens != 0 || len(importedPlaylists) != 0 || len(openedBatches) != 0 {
			t.Fatalf("pre-ready events executed early: mainOpens=%d playlists=%v batches=%v",
				mainOpens, importedPlaylists, openedBatches)
		}

		ready.Store(true)
		coord.markReadyAndDrain()
		for len(posted) > 0 {
			batch := posted
			posted = nil
			for _, fn := range batch {
				fn()
			}
		}

		if !slices.Equal(importedPlaylists, []string{playlistPath}) {
			t.Fatalf("drained playlists = %v, want [%s]", importedPlaylists, playlistPath)
		}
		if len(openedBatches) != 1 || !slices.Equal(openedBatches[0], []string{"B.mp4", "A.mp4"}) {
			t.Fatalf("drained Finder video batch = %v, want [[B.mp4 A.mp4]]", openedBatches)
		}
		if mainOpens < 2 {
			t.Fatalf("expected main window opens for playlist + activate after ready, got %d", mainOpens)
		}
	})

	t.Run("older buffered Finder batch never cancels newer second-instance async probe", func(t *testing.T) {
		a := newApp()
		a.settings.language = "en"
		a.appCtx, a.appCancel = context.WithCancel(context.Background())
		defer a.appCancel()

		ui := make(chan func(), 16)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { ui <- fn }})

		dir := t.TempDir()
		vidB := filepath.Join(dir, "B.mp4")
		vidA := filepath.Join(dir, "A.mp4")
		secondVid := filepath.Join(dir, "second.mp4")
		for _, p := range []string{vidB, vidA, secondVid} {
			if err := os.WriteFile(p, []byte("fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		prevVideo := droppedLocalVideoOpener
		t.Cleanup(func() { droppedLocalVideoOpener = prevVideo })

		var mu sync.Mutex
		var openedBatches [][]string
		droppedLocalVideoOpener = func(_ *app, _ model.Channel, playlist []model.Channel, _ int) {
			var names []string
			for _, ch := range playlist {
				names = append(names, ch.Name())
			}
			mu.Lock()
			openedBatches = append(openedBatches, names)
			mu.Unlock()
		}

		// Hold all fileMetadataSlots so second.mp4's async stat probe stays in flight
		// while the older deferred Finder batch callback executes.
		held := 0
		release := func() {
			for held > 0 {
				<-fileMetadataSlots
				held--
			}
		}
		defer release()
		for held < cap(fileMetadataSlots) {
			fileMetadataSlots <- struct{}{}
			held++
		}

		var posted []func()
		post := func(fn func()) { posted = append(posted, fn) }
		coord := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, post)

		// Pre-ready: older Finder video batch arrives first, followed by a newer
		// second-instance open + synchronous URL echo.
		coord.onOpenFile(vidB)
		coord.onOpenFile(vidA)
		secondArgs := []string{"second.mp4", "aptv://open?source=second"}
		coord.onSecondInstance(secondArgs, dir)
		if secondArgs[0] != "" {
			t.Fatalf("second-instance file arg was not claimed synchronously: %q", secondArgs)
		}
		coord.onOpenURL("aptv://open?source=second")

		// Drain buffered events once ready. Finder batch schedules its deferred post
		// callback; second-instance launches its background os.Stat worker.
		coord.markReadyAndDrain()

		// Run the older deferred Finder batch callback BEFORE releasing the probe.
		// Previously this called noteLaunchIntent(), cancelling second.mp4 and
		// opening [B.mp4, A.mp4] instead.
		for len(posted) > 0 {
			batch := posted
			posted = nil
			for _, fn := range batch {
				fn()
			}
		}

		// Release the background probe and drain its UI completion.
		release()
		select {
		case fn := <-ui:
			fn()
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for newer second-instance file probe (was cancelled by older Finder batch!)")
		}

		mu.Lock()
		got := slices.Clone(openedBatches)
		mu.Unlock()
		if len(got) != 1 || !slices.Equal(got[0], []string{"second.mp4"}) {
			t.Fatalf("opened video batches = %v, want only [[second.mp4]]", got)
		}
	})
}

// Fix 2: uiPersistMu must never be held across blocking SQLite SetSetting /
// sidecar chmod I/O, and shuttingDown must remain non-blocking.
func TestWave5Lane14UIPersistOffMutexAndAtomicShutdown(t *testing.T) {
	t.Run("ui operations do not block during slow sqlite write and newer snapshot survives", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "persist.db")
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		a := newAppWithStore(st)
		a.sidebarWidth = 240
		a.scheduleUIStatePersist()

		a.uiPersistMu.Lock()
		gen := a.uiPersistGen
		a.uiPersistMu.Unlock()

		entered := make(chan struct{})
		release := make(chan struct{})
		var hooked atomic.Bool
		a.testBeforeUIPersistWrite = func() {
			if hooked.CompareAndSwap(false, true) {
				close(entered)
				<-release
			}
		}

		flushDone := make(chan struct{})
		go func() {
			defer close(flushDone)
			a.flushUIStatePersistFor(gen)
		}()

		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for persistSettingsDTO to enter write hook")
		}

		// While SQLite/chmod I/O is blocked, isShuttingDown(), scheduleUIStatePersist(),
		// and direct uiPersistMu acquisition must all complete immediately.
		nonBlockingDone := make(chan struct{})
		go func() {
			defer close(nonBlockingDone)
			if a.isShuttingDown() {
				t.Error("expected isShuttingDown() == false before shutdown")
			}
			a.sidebarWidth = 255
			a.scheduleUIStatePersist()
			a.uiPersistMu.Lock()
			_ = a.shuttingDown
			a.uiPersistMu.Unlock()
		}()
		select {
		case <-nonBlockingDone:
		case <-time.After(250 * time.Millisecond):
			close(release)
			t.Fatal("UI state operations blocked on uiPersistMu while SQLite write was in progress")
		}

		close(release)
		select {
		case <-flushDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for slow persist write to finish")
		}

		// Releasing the stale 240 write must not clear the newer 255 snapshot.
		if err := a.flushUIStatePersist(true); err != nil {
			t.Fatalf("final flushUIStatePersist(true): %v", err)
		}
		raw, ok, err := st.GetSetting(kvKeyUIState)
		if err != nil || !ok {
			t.Fatalf("read persisted ui state: ok=%v err=%v", ok, err)
		}
		var saved persistedSettingsDTO
		if err := json.Unmarshal([]byte(raw), &saved); err != nil {
			t.Fatal(err)
		}
		if saved.SidebarWidth != 255 {
			t.Fatalf("persisted SidebarWidth = %v, want 255 (newer snapshot lost)", saved.SidebarWidth)
		}
	})

	t.Run("markShuttingDown and isShuttingDown never block on slow persist", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "persist-shutdown.db")
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		a := newAppWithStore(st)
		a.sidebarWidth = 260
		a.scheduleUIStatePersist()
		a.uiPersistMu.Lock()
		gen := a.uiPersistGen
		a.uiPersistMu.Unlock()

		entered := make(chan struct{})
		release := make(chan struct{})
		a.testBeforeUIPersistWrite = func() {
			close(entered)
			<-release
		}

		flushDone := make(chan struct{})
		go func() {
			defer close(flushDone)
			a.flushUIStatePersistFor(gen)
		}()
		<-entered

		done := make(chan bool, 1)
		go func() {
			claimed := a.markShuttingDown()
			done <- claimed && a.isShuttingDown()
		}()
		select {
		case ok := <-done:
			if !ok {
				close(release)
				t.Fatal("markShuttingDown did not transition shuttingDown state")
			}
		case <-time.After(250 * time.Millisecond):
			close(release)
			t.Fatal("markShuttingDown/isShuttingDown blocked while SQLite write held uiPersistWriteMu")
		}

		close(release)
		<-flushDone
	})
}

// Fix 3: app.shutdown() awaits tracked worker completion (preview/ASR/scan)
// directly under the bounded deadline without directory polling or fixed sleeps.
func TestWave5Lane14ShutdownAwaitsSubprocessesAndPreviewTempCleanup(t *testing.T) {
	t.Run("preview shutdown does not poll orphaned tmp files and still awaits index/workers", func(t *testing.T) {
		cacheDir := t.TempDir()
		orphanTmp := filepath.Join(cacheDir, ".tmp-orphan-stale.jpg")
		if err := os.WriteFile(orphanTmp, []byte("orphan"), 0o600); err != nil {
			t.Fatal(err)
		}

		a := newApp()
		a.appCtx, a.appCancel = context.WithCancel(context.Background())
		a.thumbCacheDir = cacheDir
		a.previewMgr = preview.NewManager(cacheDir, "", 1, time.Second)
		a.shutdownTaskTimeout = 800 * time.Millisecond

		var previewWorkerDone atomic.Bool
		doneWorker := a.beginShutdownWorker()
		go func() {
			defer doneWorker()
			<-a.appCtx.Done()
			time.Sleep(35 * time.Millisecond)
			previewWorkerDone.Store(true)
		}()

		start := time.Now()
		a.shutdown()
		elapsed := time.Since(start)

		if !previewWorkerDone.Load() {
			t.Fatal("shutdown returned before tracked preview worker finished cleanup")
		}
		// Must not block until the full 800ms timeout polling the unrelated .tmp file.
		if elapsed > 400*time.Millisecond {
			t.Fatalf("preview shutdown stalled on orphaned tmp file polling: elapsed=%v", elapsed)
		}
	})

	t.Run("awaits fast cleanup tasks and bounds hung tasks", func(t *testing.T) {
		a := newApp()
		a.appCtx, a.appCancel = context.WithCancel(context.Background())
		a.shutdownTaskTimeout = 100 * time.Millisecond

		var fastDone atomic.Bool
		unblockStuck := make(chan struct{})
		defer close(unblockStuck)

		a.registerShutdownCleanup(func(context.Context) {
			time.Sleep(25 * time.Millisecond)
			fastDone.Store(true)
		})
		a.registerShutdownCleanup(func(context.Context) {
			<-unblockStuck
		})

		start := time.Now()
		a.shutdown()
		elapsed := time.Since(start)

		if !fastDone.Load() {
			t.Fatal("shutdown returned before fast tracked cleanup finished")
		}
		if elapsed > 600*time.Millisecond {
			t.Fatalf("shutdown did not bound hung cleanup task: elapsed=%v", elapsed)
		}
	})

	t.Run("awaits tracked ASR and scan workers past 150ms even after cancel handles cleared", func(t *testing.T) {
		a := newApp()
		a.appCtx, a.appCancel = context.WithCancel(context.Background())
		a.shutdownTaskTimeout = 2 * time.Second

		// Simulate an ASR/scan worker whose Stop/close already cleared the cancel
		// handles before app.shutdown(), and whose subprocess reaping + temp-dir
		// cleanup takes longer than the old 150ms fixed sleep.
		tmpDir := t.TempDir()
		tempWork := filepath.Join(tmpDir, "asr-temp-work")
		if err := os.Mkdir(tempWork, 0o700); err != nil {
			t.Fatal(err)
		}
		stopCh := make(chan struct{})
		var reaped atomic.Bool
		doneWorker := a.trackSubprocessWorker()
		go func() {
			defer doneWorker()
			<-stopCh
			time.Sleep(200 * time.Millisecond)
			_ = os.RemoveAll(tempWork)
			reaped.Store(true)
		}()

		// Cancel handles already cleared (simulating in-window Stop before quit).
		a.player.subASRCancel = nil
		a.scanCancel = nil
		close(stopCh)

		a.shutdown()
		if !reaped.Load() {
			t.Fatal("shutdown returned before tracked subprocess worker finished reaping")
		}
		if _, err := os.Stat(tempWork); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("shutdown returned before subprocess temp dir was cleaned up: err=%v", err)
		}
	})

	t.Run("awaits detached playerNativeSurfaceCloseWait under bounded deadline", func(t *testing.T) {
		a := newApp()
		a.appCtx, a.appCancel = context.WithCancel(context.Background())
		a.shutdownTaskTimeout = time.Second

		var surfaceClosed atomic.Bool
		playerNativeSurfaceCloseWait.Add(1)
		go func() {
			defer playerNativeSurfaceCloseWait.Done()
			time.Sleep(50 * time.Millisecond)
			surfaceClosed.Store(true)
		}()

		a.shutdown()
		if !surfaceClosed.Load() {
			t.Fatal("shutdown returned before detached playerNativeSurfaceCloseWait finished")
		}
	})
}

// Fix 4: app.shutdown() must await LAN Upload Server (including detached
// in-flight closes) and DLNA Receiver teardown (including real context-cancelled
// start/stop workers) with a bounded deadline rather than fire-and-forget.
func TestWave5Lane14ShutdownWaitsLANUploadAndDLNAReceiver(t *testing.T) {
	a := newApp()
	a.appCtx, a.appCancel = context.WithCancel(context.Background())
	a.shutdownTaskTimeout = 2 * time.Second

	lanSrv, err := source.StartLANUploadServer("127.0.0.1:0", func(string, []byte) error { return nil })
	if err != nil {
		t.Fatalf("start LAN upload server: %v", err)
	}
	lanURL := lanSrv.URL()
	a.lanServer = lanSrv

	recv := &dlna.Receiver{FriendlyName: "Wave5 Shutdown Test"}
	recvAddr, err := recv.Start(a.appCtx)
	if err != nil && recvAddr == "" {
		t.Fatalf("start DLNA receiver: %v", err)
	}
	a.dlnaRecv = recv
	a.dlnaRecvRunning = true
	a.dlnaRecvAddr = recvAddr

	a.shutdown()

	if a.lanServer != nil || a.dlnaRecv != nil || a.dlnaRecvRunning {
		t.Fatalf("shutdown left server state attached: lan=%v dlna=%v running=%v",
			a.lanServer, a.dlnaRecv, a.dlnaRecvRunning)
	}

	client := &http.Client{Timeout: 300 * time.Millisecond}
	if resp, err := client.Get(lanURL); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("LAN upload server %s was still accepting connections after app.shutdown() returned", lanURL)
	}
	if recvAddr != "" {
		descURL := "http://" + recvAddr + "/description.xml"
		if resp, err := client.Get(descURL); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("DLNA receiver %s was still accepting connections after app.shutdown() returned", descURL)
		}
	}

	t.Run("normal quit joins already-detached LAN upload server close", func(t *testing.T) {
		aDetached := newApp()
		aDetached.appCtx, aDetached.appCancel = context.WithCancel(context.Background())
		aDetached.shutdownTaskTimeout = 2 * time.Second

		srv, err := source.StartLANUploadServer("127.0.0.1:0", func(string, []byte) error { return nil })
		if err != nil {
			t.Fatalf("start LAN upload server: %v", err)
		}
		url := srv.URL()
		// Simulate Main window closing before app.shutdown(): a.lanServer is cleared
		// while Close() is tracked on shutdownTaskWG.
		aDetached.lanServer = nil
		var closeFinished atomic.Bool
		aDetached.trackShutdownTask(func() {
			time.Sleep(60 * time.Millisecond)
			_ = srv.Close()
			closeFinished.Store(true)
		})

		aDetached.shutdown()
		if !closeFinished.Load() {
			t.Fatal("shutdown returned before detached LAN upload server close completed")
		}
		if resp, err := client.Get(url); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("detached LAN upload server %s was still accepting connections after shutdown", url)
		}
	})

	t.Run("real appCtx cancellation awaits DLNA worker Stop and cleanup", func(t *testing.T) {
		a2 := newApp()
		a2.appCtx, a2.appCancel = context.WithCancel(context.Background())
		a2.shutdownTaskTimeout = 2 * time.Second

		// Register the settings job on the REAL a2.appCtx (just like beginSettingsJob
		// does), so appCancel() deletes the settingsAsyncJobs entry immediately,
		// while the tracked DLNA worker still runs recv.Stop() + cleanup.
		key := settingsJobKey{app: a2, name: "dlnaRecv"}
		realJob := &settingsJob{key: key, ctx: a2.appCtx}
		settingsAsyncJobs.Store(key, realJob)
		realJob.stopCleanup = context.AfterFunc(realJob.ctx, func() {
			settingsAsyncJobs.CompareAndDelete(key, realJob)
		})
		t.Cleanup(func() {
			realJob.stopCleanup()
			settingsAsyncJobs.CompareAndDelete(key, realJob)
		})

		recv2 := &dlna.Receiver{FriendlyName: "Wave5 Transition Shutdown Test"}
		recv2Addr, err := recv2.Start(a2.appCtx)
		if err != nil && recv2Addr == "" {
			t.Fatalf("start transitioning DLNA receiver: %v", err)
		}

		var cleanupDone atomic.Bool
		doneDLNA := a2.trackDLNAReceiverWorker()
		go func() {
			defer doneDLNA()
			<-a2.appCtx.Done()
			// Simulate uploaded-media teardown + recv.Stop() taking time AFTER
			// appCtx cancellation already removed the settingsAsyncJobs entry.
			time.Sleep(60 * time.Millisecond)
			_ = recv2.Stop()
			cleanupDone.Store(true)
		}()

		a2.shutdown()
		if !cleanupDone.Load() {
			t.Fatal("shutdown returned while DLNA receiver worker was still running recv.Stop() and cleanup")
		}
		if recv2Addr != "" {
			if resp, err := client.Get("http://" + recv2Addr + "/description.xml"); err == nil {
				_ = resp.Body.Close()
				t.Fatalf("transitioning DLNA receiver %s was still listening after shutdown", recv2Addr)
			}
		}
	})
}

// Fix 5: runDesktopLifecycle must always close the store even when App.Run
// returns an error (replacing log.Fatal which skipped defer st.Close()).
type wave5TrackingCloser struct {
	mu     sync.Mutex
	events *[]string
	closed bool
}

func (c *wave5TrackingCloser) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	*c.events = append(*c.events, "store.Close")
	return nil
}

func TestWave5Lane14ShutdownClosesStoreOnRunError(t *testing.T) {
	var events []string
	closer := &wave5TrackingCloser{events: &events}
	wantErr := errors.New("native run loop failed")

	gotErr := runDesktopLifecycle(closer, func() error {
		events = append(events, "run")
		return wantErr
	}, func() {
		events = append(events, "cleanup")
	})

	if !errors.Is(gotErr, wantErr) {
		t.Fatalf("runDesktopLifecycle error = %v, want %v", gotErr, wantErr)
	}
	if !closer.closed {
		t.Fatal("store.Close was not executed when App.Run returned an error")
	}
	wantOrder := []string{"run", "cleanup", "store.Close"}
	if !slices.Equal(events, wantOrder) {
		t.Fatalf("lifecycle order = %v, want %v", events, wantOrder)
	}
}

// Fix 6: Queued OS media commands (stop/seek/pause/play/next/prev) must carry
// the loadReqID captured at dispatch time and be ignored if the player already
// switched to a newer channel before the command executes on the UI thread.
func TestWave5Lane14MediaCommandIgnoresStaleChannel(t *testing.T) {
	a, system := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, true)
	a.player.knownDuration = time.Minute

	var queued []func()
	a.dispatchScopedFn = func(scope windowScope, fn func()) {
		if scope != winScopePlayer {
			t.Fatalf("unexpected media command scope %v", scope)
		}
		queued = append(queued, fn)
	}

	// Queue stale OS media commands while Channel 1 is active.
	system.command(mygo.MediaStop, 0)
	system.command(mygo.MediaSeek, 42*time.Second)
	system.command(mygo.MediaPause, 0)
	system.command(mygo.MediaNext, 0)
	system.command(mygo.MediaPrevious, 0)
	if len(queued) != 5 {
		t.Fatalf("queued media commands = %d, want 5", len(queued))
	}

	// User switches to Channel 2 before the queued OS commands run.
	a.switchPlayerChannel(1, false)
	a.player.knownDuration = 2 * time.Minute
	ch2ReqID := a.player.loadReqID

	for _, fn := range queued {
		fn()
	}
	queued = nil

	if !a.player.sessionActive || a.player.channel == nil || a.player.channel.Name() != "Second" {
		t.Fatalf("stale OS media commands disturbed Channel 2: active=%v ch=%v", a.player.sessionActive, a.player.channel)
	}
	if a.player.loadReqID != ch2ReqID || a.player.playlistIdx != 1 || !a.player.playing {
		t.Fatalf("stale OS media commands altered Channel 2 playback: reqID=%d (want %d) idx=%d playing=%v",
			a.player.loadReqID, ch2ReqID, a.player.playlistIdx, a.player.playing)
	}
	if pos := a.currentPlayerPosition(); pos != 0 {
		t.Fatalf("stale MediaSeek moved Channel 2 position to %v, want 0", pos)
	}

	// Fresh OS media commands dispatched for Channel 2 must still work normally.
	system.command(mygo.MediaSeek, 30*time.Second)
	system.command(mygo.MediaPause, 0)
	for _, fn := range queued {
		fn()
	}
	if pos := a.currentPlayerPosition(); pos != 30*time.Second {
		t.Fatalf("fresh MediaSeek on Channel 2 position = %v, want 30s", pos)
	}
	if a.player.playing {
		t.Fatal("fresh MediaPause on Channel 2 did not pause playback")
	}

	// Windows SMTC native-queue race: a Stop/Seek for Channel 1 can arrive in
	// OnCommand shortly AFTER Channel 2 is published because MyGo's SMTC agile
	// delegate posts asynchronously with no track token.
	t.Run("switch guard rejects post-switch Stop/Seek during settle window and while loading", func(t *testing.T) {
		a2 := &app{
			disableVideoOpen: true,
			settings:         uiSettings{language: "简体中文"},
			configs:          []*model.Config{{ID: "source", Title: "Test Playlist"}},
		}
		a2.player.rateIdx = 2
		sys2 := &desktopMediaPowerTestSystem{t: t}
		clock := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
		hooks := sys2.hooks()
		hooks.now = func() time.Time { return clock }
		hooks.switchGuardWindow = desktopMediaSwitchGuardWindow
		t.Cleanup(a2.initDesktopMediaAndPowerWithHooks(hooks, func(fn func()) { fn() }))

		var q2 []func()
		a2.dispatchScopedFn = func(_ windowScope, fn func()) { q2 = append(q2, fn) }
		drain2 := func() {
			for _, fn := range q2 {
				fn()
			}
			q2 = nil
		}

		// Initial open (no prior channel): Stop/Seek work immediately (no switch guard).
		openDesktopMediaPowerTestChannel(a2, true)
		a2.player.knownDuration = time.Minute
		a2.syncDesktopNowPlaying()
		sys2.command(mygo.MediaSeek, 10*time.Second)
		drain2()
		if pos := a2.currentPlayerPosition(); pos != 10*time.Second {
			t.Fatalf("initial channel MediaSeek = %v, want 10s", pos)
		}

		// Switch to Channel 2 -> records switchedAt = clock.
		a2.switchPlayerChannel(1, false)
		a2.player.knownDuration = 2 * time.Minute
		a2.syncDesktopNowPlaying()

		// 50ms after switch (inside 250ms switchGuardWindow): delayed SMTC Stop &
		// Seek from Channel 1 must be dropped before touching Channel 2.
		clock = clock.Add(50 * time.Millisecond)
		sys2.command(mygo.MediaStop, 0)
		sys2.command(mygo.MediaSeek, 45*time.Second)
		drain2()
		if !a2.player.sessionActive || a2.player.channel == nil || a2.player.channel.Name() != "Second" {
			t.Fatalf("post-switch MediaStop killed Channel 2 within switch guard window")
		}
		if pos := a2.currentPlayerPosition(); pos != 0 {
			t.Fatalf("post-switch MediaSeek moved Channel 2 to %v within switch guard window", pos)
		}

		// Advance past switchGuardWindow, but mark Channel 2 still loading: Seek
		// must stay rejected and not advertised while loading.
		clock = clock.Add(300 * time.Millisecond)
		a2.player.loading = true
		a2.syncDesktopNowPlaying()
		if sys2.latest().Commands&mygo.MediaSeek != 0 {
			t.Fatal("MediaSeek should not be advertised while channel is still loading")
		}
		sys2.command(mygo.MediaSeek, 30*time.Second)
		drain2()
		if pos := a2.currentPlayerPosition(); pos != 0 {
			t.Fatalf("MediaSeek succeeded while loading: pos=%v", pos)
		}

		// The Stop settle window is wider than the seek guard: a Stop held in
		// MyGo's native queue past 250ms still belongs to Channel 1 and must not
		// close Channel 2.
		clock = clock.Add(300 * time.Millisecond)
		sys2.command(mygo.MediaStop, 0)
		drain2()
		if !a2.player.sessionActive {
			t.Fatal("post-switch MediaStop killed Channel 2 inside the native stop settle window")
		}

		// Once loaded, past switchGuardWindow, and past the wider native-delivery
		// stop settle window, Seek and Stop work normally.
		clock = clock.Add(desktopMediaStopSettleWindow)
		a2.player.loading = false
		a2.syncDesktopNowPlaying()
		sys2.command(mygo.MediaSeek, 30*time.Second)
		drain2()
		if pos := a2.currentPlayerPosition(); pos != 30*time.Second {
			t.Fatalf("settled MediaSeek = %v, want 30s", pos)
		}
		sys2.command(mygo.MediaStop, 0)
		drain2()
		if a2.player.sessionActive {
			t.Fatal("settled MediaStop did not close Channel 2")
		}
	})
}

// Fix 7: First OS open of a playlist file must both import AND select/apply it
// with channels loaded (and persist selection in SQLite).
func TestWave5Lane14FirstOpenPlaylistImportsAndApplies(t *testing.T) {
	for _, tc := range []struct {
		name      string
		preConfig bool
	}{
		{name: "cold empty app", preConfig: false},
		{name: "with existing active config", preConfig: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openMemoryStore(t)
			a := newAppWithStore(st)
			a.guideModalOpen = true

			if tc.preConfig {
				existing := &model.Config{
					ID:       "existing-cfg",
					Title:    "Existing",
					Type:     model.ConfigTypeLocal,
					Selected: true,
					Channels: []model.Channel{{model.KeyName: "Old", model.KeyURL: "https://example.test/old.m3u8"}},
				}
				if err := a.saveAndActivateConfig(existing, true); err != nil {
					t.Fatal(err)
				}
			}

			jobs := make(chan func(), 16)
			a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})

			dir := t.TempDir()
			m3uPath := filepath.Join(dir, "FirstOpen.m3u")
			content := "#EXTM3U\n#EXTINF:-1,Alpha\nhttps://example.test/alpha.m3u8\n#EXTINF:-1,Beta\nhttps://example.test/beta.m3u8\n"
			if err := os.WriteFile(m3uPath, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}

			oldRecent := nativeAddRecentDocument
			t.Cleanup(func() { nativeAddRecentDocument = oldRecent })
			var recent []string
			nativeAddRecentDocument = func(p string) { recent = append(recent, p) }

			a.openDesktopFile(m3uPath, func() *mygo.Window { return nil })
			drainDispatchUntil(t, jobs, 3*time.Second, func() bool { return len(recent) == 1 })

			active := a.activeConfig()
			if active == nil {
				t.Fatal("first OS playlist open left activeConfig nil")
			}
			if active.DisplayTitle() != "FirstOpen" {
				t.Fatalf("activeConfig title = %q, want FirstOpen", active.DisplayTitle())
			}
			if !active.Selected || a.activeConfigID != active.ID {
				t.Fatalf("imported playlist was not selected: Selected=%v activeConfigID=%q id=%q",
					active.Selected, a.activeConfigID, active.ID)
			}
			if len(active.Channels) != 2 || !a.channelsLoaded[active.ID] {
				t.Fatalf("imported playlist channels not loaded: len=%d loaded=%v",
					len(active.Channels), a.channelsLoaded[active.ID])
			}
			if a.guideModalOpen {
				t.Fatal("first OS playlist open did not dismiss empty-state guide modal")
			}

			// Persisted selection must survive reloadFromStore.
			importedID := active.ID
			a.reloadFromStore()
			if a.activeConfigID != importedID {
				t.Fatalf("after reloadFromStore activeConfigID = %q, want %q", a.activeConfigID, importedID)
			}
		})
	}
}

// Fix 8: A delayed async video file drop must abort starting playback if the
// user already started a newer channel/video before the drop probe finished.
func TestWave5Lane14DelayedVideoDropDoesNotInterruptNewerPlayback(t *testing.T) {
	dir := t.TempDir()
	vidPath := filepath.Join(dir, "delayed.mp4")
	subPath := filepath.Join(dir, "delayed.srt")
	for _, p := range []string{vidPath, subPath} {
		if err := os.WriteFile(p, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	prevVideo := droppedLocalVideoOpener
	prevSub := droppedSubtitleLoader
	prevRecent := nativeAddRecentDocument
	t.Cleanup(func() {
		droppedLocalVideoOpener = prevVideo
		droppedSubtitleLoader = prevSub
		nativeAddRecentDocument = prevRecent
	})

	for _, tc := range []struct {
		name      string
		trigger   func(wm *windowManager)
		interrupt func(a *app)
	}{
		{
			name: "main window drop superseded by channel open",
			trigger: func(wm *windowManager) {
				wm.handleMainWindowFileDrop(&mygo.FileDropEvent{Paths: []string{vidPath}}, 1)
			},
			interrupt: func(a *app) {
				a.openPlayerChannel("", model.Channel{model.KeyName: "Live", model.KeyURL: "https://example.test/live.m3u8"}, nil, nil, 0, true, nil)
			},
		},
		{
			name: "player window video+subtitle drop superseded by loadReqID switch",
			trigger: func(wm *windowManager) {
				wm.handlePlayerWindowFileDrop(&mygo.FileDropEvent{Paths: []string{vidPath, subPath}})
			},
			interrupt: func(a *app) {
				a.player.loadReqID++
			},
		},
		{
			name: "quickplay window drop superseded by external handoff intent",
			trigger: func(wm *windowManager) {
				wm.handleQuickPlayWindowFileDrop(&mygo.FileDropEvent{Paths: []string{vidPath}})
			},
			interrupt: func(a *app) {
				a.noteLaunchIntent()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			a.disableVideoOpen = true
			wm := &windowManager{app: a}
			wm.bindAppHooks()
			// Keep openPlayerChannel headless so it never attempts to open a native window.
			a.dispatchMu.Lock()
			a.openPlayerFn = func() {}
			a.setPlayerTitleFn = func(string) {}
			a.dispatchMu.Unlock()
			t.Cleanup(func() {
				unregisterWindowManager(a)
				wm.closeDispatch()
			})

			dispatches := make(chan func(), 8)
			wm.setDispatchRunner(func(fn func()) { dispatches <- fn })

			var openedVideos int
			var loadedSubs int
			var recentDocs []string
			droppedLocalVideoOpener = func(_ *app, _ model.Channel, _ []model.Channel, _ int) { openedVideos++ }
			droppedSubtitleLoader = func(_ *app, _ string, _ uint64) { loadedSubs++ }
			nativeAddRecentDocument = func(p string) { recentDocs = append(recentDocs, p) }

			tc.trigger(wm)
			var delayedDrop func()
			select {
			case delayedDrop = <-dispatches:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for async drop metadata completion")
			}

			// User starts newer playback before the delayed drop callback executes.
			tc.interrupt(a)
			delayedDrop()

			if openedVideos != 0 || loadedSubs != 0 || len(recentDocs) != 0 {
				t.Fatalf("stale delayed drop interrupted newer playback: videos=%d subs=%d recent=%v",
					openedVideos, loadedSubs, recentDocs)
			}
		})
	}
}

// Fix 9: macOS CLI file arguments must be claimed before MyGo's launchArgs()
// can call os.Stat on the UI thread, and probed in a background worker instead.
func TestWave5Lane14MacOSStartupFileArgsOffUIThread(t *testing.T) {
	a := newApp()
	a.settings.language = "en"
	a.appCtx, a.appCancel = context.WithCancel(context.Background())
	defer a.appCancel()

	ui := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { ui <- fn }})

	oldVideo := droppedLocalVideoOpener
	t.Cleanup(func() { droppedLocalVideoOpener = oldVideo })
	var played []string
	droppedLocalVideoOpener = func(_ *app, _ model.Channel, channels []model.Channel, _ int) {
		for _, ch := range channels {
			played = append(played, ch.Name())
		}
	}

	dir := t.TempDir()
	// Occupy every fileMetadataSlots slot: if handleStartupArgs ran os.Stat on
	// the UI thread, movie.mp4 (not created yet) would be rejected immediately.
	held := 0
	release := func() {
		for held > 0 {
			<-fileMetadataSlots
			held--
		}
	}
	defer release()
	for held < cap(fileMetadataSlots) {
		fileMetadataSlots <- struct{}{}
		held++
	}

	coord := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, func(fn func()) { fn() })
	var replayHooks []func()
	rawArgs := []string{"-psn_0_12345", "movie.mp4"}
	coord.handleStartupArgs("darwin", rawArgs, dir, func(fn func()) {
		replayHooks = append(replayHooks, fn)
	})

	if rawArgs[0] != "-psn_0_12345" || rawArgs[1] != "" {
		t.Fatalf("macOS startup args not sanitized for MyGo launchArgs: %q", rawArgs)
	}
	if !a.launchIntentHandled.Load() {
		t.Fatal("macOS CLI file arg did not mark launch intent")
	}

	// Create movie.mp4 AFTER the UI-thread call returned, proving os.Stat runs
	// off the UI thread in the background metadata worker.
	if err := os.WriteFile(filepath.Join(dir, "movie.mp4"), []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	release()

	select {
	case fn := <-ui:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for background macOS CLI file probe")
	}
	if !slices.Equal(played, []string{"movie.mp4"}) {
		t.Fatalf("macOS CLI played = %v, want [movie.mp4]", played)
	}

	// Running afterReplay must restore os.Args[1:] for relaunch fidelity.
	for _, fn := range replayHooks {
		fn()
	}
	if rawArgs[1] != "movie.mp4" {
		t.Fatalf("afterReplay did not restore rawArgs: %q", rawArgs)
	}

	// macOS LaunchServices -psn flag alone must be a quiet no-op.
	a2 := newApp()
	coord2 := newDesktopLaunchCoordinator(a2, func() *mygo.Window {
		t.Fatal("unexpected openMainWindow for macOS -psn flag")
		return nil
	}, func(fn func()) { fn() })
	psnOnly := []string{"-psn_0_99999"}
	coord2.handleStartupArgs("darwin", psnOnly, dir, nil)
	if a2.launchIntentHandled.Load() || psnOnly[0] != "-psn_0_99999" {
		t.Fatalf("macOS -psn flag mutated state: intent=%v args=%q", a2.launchIntentHandled.Load(), psnOnly)
	}

	// Leading-dash relative media/playlist filenames (e.g. "-episode.mp4") must
	// be claimed for off-UI-thread probing and NOT discarded as CLI flags, while
	// actual flags ("-psn_*", "--unknown", "-v") remain untouched.
	t.Run("macOS relative leading-dash media filename is preserved", func(t *testing.T) {
		aDash := newApp()
		aDash.settings.language = "en"
		aDash.appCtx, aDash.appCancel = context.WithCancel(context.Background())
		defer aDash.appCancel()

		uiDash := make(chan func(), 8)
		aDash.setWindowHooks(windowHooks{dispatch: func(fn func()) { uiDash <- fn }})

		var dashPlayed []string
		droppedLocalVideoOpener = func(_ *app, _ model.Channel, channels []model.Channel, _ int) {
			for _, ch := range channels {
				dashPlayed = append(dashPlayed, ch.Name())
			}
		}

		dashDir := t.TempDir()
		dashFile := filepath.Join(dashDir, "-episode.mp4")
		if err := os.WriteFile(dashFile, []byte("video"), 0o600); err != nil {
			t.Fatal(err)
		}

		coordDash := newDesktopLaunchCoordinator(aDash, func() *mygo.Window { return nil }, func(fn func()) { fn() })
		dashArgs := []string{"-psn_0_555", "--unknown-flag", "-v", "-episode.mp4"}
		coordDash.handleStartupArgs("darwin", dashArgs, dashDir, nil)

		if dashArgs[0] != "-psn_0_555" || dashArgs[1] != "--unknown-flag" || dashArgs[2] != "-v" || dashArgs[3] != "" {
			t.Fatalf("unexpected arg sanitization for leading-dash file: %q", dashArgs)
		}
		select {
		case fn := <-uiDash:
			fn()
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for background probe of -episode.mp4")
		}
		if !slices.Equal(dashPlayed, []string{"-episode.mp4"}) {
			t.Fatalf("played = %v, want [-episode.mp4]", dashPlayed)
		}
	})
}

// Fix 10: Moving a Windows portable app must detect stale HKCU URL scheme and
// file-association command paths ONLY when verified by an exact recorded
// ownership marker AND when the old executable no longer exists on disk.
func TestWave5Lane14WindowsPortableMovedRegistrationRefresh(t *testing.T) {
	currentExe := `E:\Portable\NewDir\binggantv.exe`
	installedCmd := `"C:\Program Files\BingganTV\binggantv.exe" "%1"`
	oldPortableCmd := `"D:\Portable\OldDir\binggantv.exe" "%1"`
	sameCmd := `"e:/portable/newdir/binggantv.exe" "%1"`
	foreignSameBaseCmd := `"C:\ForeignApp\binggantv.exe" "%1"`
	foreignAppCmd := `"C:\Other App\other.exe" "%1"`

	missingOnDisk := func(string) bool { return false }
	presentOnDisk := func(string) bool { return true }

	// 1. Unclaimed scheme -> must register (claimed == false).
	if windowsURLSchemeClaimedState("", "", "", currentExe, missingOnDisk) {
		t.Fatal("unclaimed scheme reported as claimed")
	}
	// 2. Already registered to current exe (case/slash insensitive) -> claimed == true.
	if !windowsURLSchemeClaimedState(sameCmd, sameCmd, sameCmd, currentExe, missingOnDisk) {
		t.Fatal("up-to-date scheme reported as unclaimed")
	}
	// 3. Working installed handler (exact ownership marker matches, old exe STILL
	//    exists on disk) -> MUST NOT be redirected by launching a portable build!
	if !windowsURLSchemeClaimedState(installedCmd, installedCmd, installedCmd, currentExe, presentOnDisk) {
		t.Fatal("working installed URL scheme handler was erroneously redirected by portable build")
	}
	// 4. Stale moved portable folder (exact ownership marker matches AND old exe
	//    no longer exists on disk) -> claimed == false (refresh to currentExe).
	if windowsURLSchemeClaimedState(oldPortableCmd, oldPortableCmd, oldPortableCmd, currentExe, missingOnDisk) {
		t.Fatal("stale moved portable scheme was not flagged for refresh")
	}
	// 5. Foreign app with matching executable basename ("binggantv.exe") and NO
	//    matching recorded ownership marker -> MUST NOT be overwritten even if missing.
	if !windowsURLSchemeClaimedState(foreignSameBaseCmd, foreignSameBaseCmd, "", currentExe, missingOnDisk) {
		t.Fatal("foreign handler with matching basename was erroneously treated as ours")
	}
	// 6. Foreign command retaining our old ownership marker for a different exe -> MUST NOT overwrite.
	if !windowsURLSchemeClaimedState(foreignAppCmd, foreignAppCmd, oldPortableCmd, currentExe, missingOnDisk) {
		t.Fatal("foreign command with mismatched recorded ownership marker was erroneously flagged for overwrite")
	}
	// 7. Nil exeExists predicate stays conservative -> MUST NOT overwrite.
	if !windowsURLSchemeClaimedState(oldPortableCmd, oldPortableCmd, oldPortableCmd, currentExe, nil) {
		t.Fatal("nil exeExists predicate erroneously treated handler as missing")
	}

	// File association command refresh checks.
	if !windowsFileAssocCommandNeedsUpdate(oldPortableCmd, oldPortableCmd, currentExe, missingOnDisk) {
		t.Fatal("stale moved portable file association command was not flagged for update")
	}
	if windowsFileAssocCommandNeedsUpdate(installedCmd, installedCmd, currentExe, presentOnDisk) {
		t.Fatal("working installed file association command was erroneously flagged for update")
	}
	if windowsFileAssocCommandNeedsUpdate(sameCmd, sameCmd, currentExe, missingOnDisk) {
		t.Fatal("up-to-date file association command was unnecessarily flagged for update")
	}
	if windowsFileAssocCommandNeedsUpdate(foreignSameBaseCmd, "", currentExe, missingOnDisk) {
		t.Fatal("foreign file association with matching basename was erroneously flagged for update")
	}
	if windowsFileAssocCommandNeedsUpdate(foreignAppCmd, oldPortableCmd, currentExe, missingOnDisk) {
		t.Fatal("foreign file association with mismatched marker was erroneously flagged for update")
	}

	// End-to-end ensureWindowsURLSchemes updates stale moved schemes and skips
	// working installed / foreign schemes.
	oldAuto := urlSchemeAutoRegisterOS
	oldIsReg := nativeIsURLSchemeRegistered
	oldReg := nativeRegisterURLScheme
	oldSync := nativeSyncFileAssociations
	t.Cleanup(func() {
		urlSchemeAutoRegisterOS = oldAuto
		nativeIsURLSchemeRegistered = oldIsReg
		nativeRegisterURLScheme = oldReg
		nativeSyncFileAssociations = oldSync
	})

	urlSchemeAutoRegisterOS = func() bool { return true }
	nativeIsURLSchemeRegistered = func(scheme string) bool {
		switch scheme {
		case "aptv":
			// Working installed handler must stay untouched.
			return windowsURLSchemeClaimedState(installedCmd, installedCmd, installedCmd, currentExe, presentOnDisk)
		case "binggantv":
			// Stale moved portable handler must refresh.
			return windowsURLSchemeClaimedState(oldPortableCmd, oldPortableCmd, oldPortableCmd, currentExe, missingOnDisk)
		default:
			// Unclaimed scheme must register.
			return windowsURLSchemeClaimedState("", "", "", currentExe, missingOnDisk)
		}
	}
	var registered []string
	nativeRegisterURLScheme = func(scheme string) error {
		registered = append(registered, scheme)
		return nil
	}
	syncCalls := 0
	nativeSyncFileAssociations = func() { syncCalls++ }

	wm := &windowManager{app: newApp()}
	wm.ensureWindowsURLSchemes()

	if !slices.Equal(registered, []string{"binggantv", "kankan"}) {
		t.Fatalf("re-registered schemes = %v, want [binggantv kankan]", registered)
	}
	if syncCalls != 1 {
		t.Fatalf("file-association sync calls = %d, want 1", syncCalls)
	}
}

// Fix 11: Database corruption recovery notice must include the quarantine
// directory name so users can locate the quarantined backup files.
func TestWave5Lane14DBRecoveredNoticeIncludesQuarantineDir(t *testing.T) {
	// End-to-end recovery of an actually corrupted database file.
	dbPath := filepath.Join(t.TempDir(), "binggantv.db")
	if err := os.WriteFile(dbPath, []byte("not a valid sqlite database header"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, recoveredBackup, err := store.OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("OpenOrRecover: %v", err)
	}
	defer st.Close()

	quarantineDir := filepath.Base(filepath.Dir(recoveredBackup))
	if !strings.Contains(quarantineDir, "binggantv.db.corrupt-") {
		t.Fatalf("unexpected quarantine dir %q from %q", quarantineDir, recoveredBackup)
	}

	for _, lang := range []string{"简体中文", "English", "ja"} {
		notice := dbRecoveredNotice(lang, recoveredBackup)
		if !strings.Contains(notice, quarantineDir) {
			t.Errorf("dbRecoveredNotice(%s) = %q omitted quarantine dir %q", lang, notice, quarantineDir)
		}
		if !strings.Contains(notice, filepath.Base(recoveredBackup)) {
			t.Errorf("dbRecoveredNotice(%s) = %q omitted db filename", lang, notice)
		}
	}

	// Flat legacy path must still display cleanly without attaching parent "tmp".
	flat := dbRecoveredNotice("English", "/tmp/binggantv-corrupt-20260101.db")
	if strings.Contains(flat, "tmp") || !strings.Contains(flat, "binggantv-corrupt-20260101.db") {
		t.Fatalf("legacy flat path notice = %q", flat)
	}
}

// Review Finding 5: Playlist import with activate=true must commit config +
// selection in one atomic SQLite transaction (SavePreparedAndSelectConfigWithDeps);
// a SQLite trigger rejecting selection must roll back the insert and report
// error instead of invoking onSuccess.
func TestWave5Lane14PlaylistImportAtomicSelectionTriggerRollback(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "atomic-select.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	a := newAppWithStore(st)
	existing := &model.Config{
		ID:       "cfg-existing",
		Title:    "Existing",
		Type:     model.ConfigTypeLocal,
		Selected: true,
		Channels: []model.Channel{{model.KeyName: "Old", model.KeyURL: "https://example.test/old.m3u8"}},
	}
	if err := a.saveAndActivateConfig(existing, true); err != nil {
		t.Fatal(err)
	}

	// Install a SQLite trigger on a second handle to the same database that
	// rejects selecting the imported config row.
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.Exec(`
		CREATE TRIGGER reject_import_select_insert
		BEFORE INSERT ON configs
		WHEN NEW.id = 'cfg-import-fail' AND NEW.selected = 1
		BEGIN
			SELECT RAISE(ABORT, 'selection rejected by trigger');
		END;
		CREATE TRIGGER reject_import_select_update
		BEFORE UPDATE OF selected ON configs
		WHEN NEW.id = 'cfg-import-fail' AND NEW.selected = 1
		BEGIN
			SELECT RAISE(ABORT, 'selection rejected by trigger');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	imported := &model.Config{
		ID:       "cfg-import-fail",
		Title:    "Imported",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyName: "New", model.KeyURL: "https://example.test/new.m3u8"}},
	}
	prepared, err := store.PrepareConfigSave(imported)
	if err != nil {
		t.Fatal(err)
	}

	jobs := make(chan func(), 8)
	var succeeded atomic.Bool
	var gotErr error
	done := make(chan struct{})
	a.commitPreparedNewConfigForEpochWithActivate(
		a.storeEpoch.Load(),
		prepared,
		nil,
		true,
		func(fn func()) { jobs <- fn },
		func(*model.Config) {
			succeeded.Store(true)
			close(done)
		},
		func(err error) {
			gotErr = err
			close(done)
		},
	)

	select {
	case fn := <-jobs:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for import completion callback")
	}
	<-done

	if succeeded.Load() {
		t.Fatal("onSuccess was invoked despite SQLite rejecting selection")
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "selection rejected by trigger") {
		t.Fatalf("onError = %v, want trigger rejection error", gotErr)
	}
	if a.findConfigByID("cfg-import-fail") != nil {
		t.Fatal("failed atomic import leaked config into in-memory list")
	}
	if _, err := st.GetConfig("cfg-import-fail"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failed atomic import was not rolled back in SQLite: err=%v", err)
	}
	if a.activeConfigID != "cfg-existing" {
		t.Fatalf("activeConfigID = %q, want cfg-existing", a.activeConfigID)
	}
	gotExisting, err := st.GetConfig("cfg-existing")
	if err != nil || !gotExisting.Selected {
		t.Fatalf("existing config lost SQLite selection after rollback: cfg=%+v err=%v", gotExisting, err)
	}
}

// Review Finding 6: A newer manual config selection between an async import's
// start/commit and its delayed UI callback must NOT be overwritten; the list
// still refreshes with the imported config while keeping the user's newer choice.
func TestWave5Lane14DelayedImportCallbackDoesNotOverwriteManualSelection(t *testing.T) {
	t.Run("manual selection after SQLite commit but before delayed UI callback", func(t *testing.T) {
		st := openMemoryStore(t)
		a := newAppWithStore(st)

		cfgA := &model.Config{
			ID:       "cfg-a",
			Title:    "Alpha",
			Type:     model.ConfigTypeLocal,
			Selected: true,
			Channels: []model.Channel{{model.KeyName: "A1", model.KeyURL: "https://example.test/a1.m3u8"}},
		}
		cfgB := &model.Config{
			ID:       "cfg-b",
			Title:    "Beta",
			Type:     model.ConfigTypeLocal,
			Channels: []model.Channel{{model.KeyName: "B1", model.KeyURL: "https://example.test/b1.m3u8"}},
		}
		if err := a.saveAndActivateConfig(cfgA, true); err != nil {
			t.Fatal(err)
		}
		if err := a.saveAndActivateConfig(cfgB, false); err != nil {
			t.Fatal(err)
		}

		imported := &model.Config{
			ID:       "cfg-imported",
			Title:    "Imported",
			Type:     model.ConfigTypeLocal,
			Channels: []model.Channel{{model.KeyName: "Imp1", model.KeyURL: "https://example.test/imp1.m3u8"}},
		}
		prepared, err := store.PrepareConfigSave(imported)
		if err != nil {
			t.Fatal(err)
		}

		callbacks := make(chan func(), 4)
		var savedCfg *model.Config
		a.commitPreparedNewConfigForEpochWithActivate(
			a.storeEpoch.Load(),
			prepared,
			nil,
			true,
			func(fn func()) { callbacks <- fn },
			func(c *model.Config) { savedCfg = c },
			func(err error) { t.Errorf("unexpected import error: %v", err) },
		)

		// Hold the delayed UI completion callback after SQLite commit.
		var delayedUI func()
		select {
		case delayedUI = <-callbacks:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for import SQLite commit")
		}

		// User manually selects cfg-b BEFORE the import's UI callback runs.
		if err := a.selectConfig(cfgB.ID); err != nil {
			t.Fatalf("manual selectConfig(cfg-b): %v", err)
		}

		// Now run the delayed UI callback.
		delayedUI()

		if savedCfg == nil || a.findConfigByID("cfg-imported") == nil {
			t.Fatal("delayed import callback did not refresh config list with imported config")
		}
		if a.activeConfigID != cfgB.ID {
			t.Fatalf("delayed import overwrote manual selection: activeConfigID = %q, want %q", a.activeConfigID, cfgB.ID)
		}
		if a.findConfigByID("cfg-imported").Selected || !a.findConfigByID(cfgB.ID).Selected {
			t.Fatalf("in-memory Selected flags wrong: imported=%v cfgB=%v",
				a.findConfigByID("cfg-imported").Selected, a.findConfigByID(cfgB.ID).Selected)
		}

		// SQLite selection must also agree with the manual choice after reload.
		a.reloadFromStore()
		if a.activeConfigID != cfgB.ID {
			t.Fatalf("after reloadFromStore activeConfigID = %q, want %q", a.activeConfigID, cfgB.ID)
		}
	})

	t.Run("manual selection before import goroutine reaches SQLite", func(t *testing.T) {
		st := openMemoryStore(t)
		a := newAppWithStore(st)

		cfgA := &model.Config{
			ID:       "cfg-a",
			Title:    "Alpha",
			Type:     model.ConfigTypeLocal,
			Selected: true,
			Channels: []model.Channel{{model.KeyName: "A1", model.KeyURL: "https://example.test/a1.m3u8"}},
		}
		cfgB := &model.Config{
			ID:       "cfg-b",
			Title:    "Beta",
			Type:     model.ConfigTypeLocal,
			Channels: []model.Channel{{model.KeyName: "B1", model.KeyURL: "https://example.test/b1.m3u8"}},
		}
		if err := a.saveAndActivateConfig(cfgA, true); err != nil {
			t.Fatal(err)
		}
		if err := a.saveAndActivateConfig(cfgB, false); err != nil {
			t.Fatal(err)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		a.testBeforeStoreWrite = func() {
			close(entered)
			<-release
		}

		imported := &model.Config{
			ID:       "cfg-imported-late",
			Title:    "Imported Late",
			Type:     model.ConfigTypeLocal,
			Channels: []model.Channel{{model.KeyName: "Imp1", model.KeyURL: "https://example.test/imp1.m3u8"}},
		}
		prepared, err := store.PrepareConfigSave(imported)
		if err != nil {
			t.Fatal(err)
		}

		callbacks := make(chan func(), 4)
		a.commitPreparedNewConfigForEpochWithActivate(
			a.storeEpoch.Load(),
			prepared,
			nil,
			true,
			func(fn func()) { callbacks <- fn },
			func(*model.Config) {},
			func(err error) { t.Errorf("unexpected import error: %v", err) },
		)

		<-entered
		// Manual selection commits while the import goroutine is paused before SQLite.
		if err := a.selectConfig(cfgB.ID); err != nil {
			close(release)
			t.Fatalf("manual selectConfig(cfg-b): %v", err)
		}
		close(release)

		select {
		case fn := <-callbacks:
			fn()
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for late import completion")
		}

		if a.findConfigByID("cfg-imported-late") == nil {
			t.Fatal("late import was not added to config list")
		}
		if a.activeConfigID != cfgB.ID {
			t.Fatalf("late import overwrote activeConfigID = %q, want %q", a.activeConfigID, cfgB.ID)
		}
		a.reloadFromStore()
		if a.activeConfigID != cfgB.ID {
			t.Fatalf("late import overwrote SQLite selection: activeConfigID = %q, want %q", a.activeConfigID, cfgB.ID)
		}
	})
}

// Cross-lane W5-8 Review Finding (main.go:3349): A pending debounced UI state
// persist (or shutdown flush) captured before a global proxy deletion must NOT
// restore the deleted proxy in kv_settings.
func TestWave5Lane14PendingUIPersistDoesNotRestoreDeletedGlobalProxy(t *testing.T) {
	t.Run("debounced persist discards stale snapshot on ErrSettingsConflict and re-snapshots cleanly", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "proxy-persist.db")
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		proxy := model.UserProxy{
			ID:   "proxy-global-1",
			Name: "Office Proxy",
			Type: "HTTP",
			Host: "127.0.0.1",
			Port: "8080",
		}
		if _, err := st.SaveUserProxy(proxy); err != nil {
			t.Fatal(err)
		}

		a := newAppWithStore(st)
		ui := make(chan func(), 8)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { ui <- fn }})

		a.userProxies = []model.UserProxy{proxy}
		a.settings.selectProxyID = proxy.ID
		a.sidebarWidth = 220
		if err := a.persistUIState(); err != nil {
			t.Fatalf("initial persistUIState: %v", err)
		}

		// User starts a sidebar edit while proxy-global-1 is still selected.
		a.sidebarWidth = 260
		a.scheduleUIStatePersist()
		a.uiPersistMu.Lock()
		staleGen := a.uiPersistGen
		a.uiPersistMu.Unlock()

		// Proxy is deleted in SQLite before the debounced timer writes, clearing
		// selectProxyID in kv_settings and advancing st.SettingsVersion().
		if _, err := st.DeleteUserProxyWithRevs(proxy.ID); err != nil {
			t.Fatalf("DeleteUserProxyWithRevs: %v", err)
		}

		// The stale debounced timer fires now.
		a.flushUIStatePersistFor(staleGen)

		// Verify SQLite did NOT restore the deleted proxy!
		raw, ok, err := st.GetSetting(kvKeyUIState)
		if err != nil || !ok {
			t.Fatalf("GetSetting(ui_state_v1): ok=%v err=%v", ok, err)
		}
		var saved persistedSettingsDTO
		if err := json.Unmarshal([]byte(raw), &saved); err != nil {
			t.Fatal(err)
		}
		if saved.SelectProxyID != "" {
			t.Fatalf("stale debounced UI persist restored deleted proxy: SelectProxyID=%q", saved.SelectProxyID)
		}

		// Simulate UI-thread proxy deletion update clearing selectProxyID, then
		// drain the conflict-triggered re-snapshot dispatch so SidebarWidth=260
		// persists cleanly with SelectProxyID="".
		a.settings.selectProxyID = ""
		select {
		case fn := <-ui:
			fn()
		case <-time.After(3 * time.Second):
			t.Fatal("expected clean UI-thread re-snapshot after ErrSettingsConflict")
		}
		if err := a.flushUIStatePersist(true); err != nil {
			t.Fatalf("final flushUIStatePersist: %v", err)
		}
		raw, ok, err = st.GetSetting(kvKeyUIState)
		if err != nil || !ok {
			t.Fatalf("final GetSetting(ui_state_v1): ok=%v err=%v", ok, err)
		}
		var finalSaved persistedSettingsDTO
		if err := json.Unmarshal([]byte(raw), &finalSaved); err != nil {
			t.Fatal(err)
		}
		if finalSaved.SelectProxyID != "" || finalSaved.SidebarWidth != 260 {
			t.Fatalf("final persisted settings = {SelectProxyID:%q SidebarWidth:%v}, want {\"\", 260}",
				finalSaved.SelectProxyID, finalSaved.SidebarWidth)
		}
	})

	t.Run("shutdown flush discards pre-deletion snapshot without restoring deleted proxy", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "proxy-shutdown-persist.db")
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		proxy := model.UserProxy{
			ID:   "proxy-global-2",
			Name: "Shutdown Proxy",
			Type: "HTTP",
			Host: "127.0.0.1",
			Port: "8081",
		}
		if _, err := st.SaveUserProxy(proxy); err != nil {
			t.Fatal(err)
		}

		a := newAppWithStore(st)
		a.userProxies = []model.UserProxy{proxy}
		a.settings.selectProxyID = proxy.ID
		a.sidebarWidth = 230
		if err := a.persistUIState(); err != nil {
			t.Fatal(err)
		}

		a.sidebarWidth = 270
		a.scheduleUIStatePersist()

		if _, err := st.DeleteUserProxyWithRevs(proxy.ID); err != nil {
			t.Fatal(err)
		}

		// Closing flush sees ErrSettingsConflict and discards the stale snapshot.
		if err := a.flushUIStatePersist(true); err != nil {
			t.Fatalf("flushUIStatePersist(true): %v", err)
		}
		raw, ok, err := st.GetSetting(kvKeyUIState)
		if err != nil || !ok {
			t.Fatalf("GetSetting(ui_state_v1): ok=%v err=%v", ok, err)
		}
		var saved persistedSettingsDTO
		if err := json.Unmarshal([]byte(raw), &saved); err != nil {
			t.Fatal(err)
		}
		if saved.SelectProxyID != "" {
			t.Fatalf("shutdown flush restored deleted proxy: SelectProxyID=%q", saved.SelectProxyID)
		}
	})
}

func TestWave5Lane14NonPlayDeepLinkPreservesPendingLaunchIntent(t *testing.T) {
	a := &app{settings: defaultUISettings()}
	c := newDesktopLaunchCoordinator(a, nil, func(fn func()) { fn() })
	before := a.nextLaunchIntent()
	ctx, cancel := context.WithCancel(context.Background())
	a.launchFileCancelMu.Lock()
	a.launchFileCancel = cancel
	a.launchFileCancelMu.Unlock()

	// A valid non-play action must not be read as a media intent...
	c.onOpenURL("kankan://add?url=https://example.test/list.m3u")
	if got := a.playbackIntentGen.Load(); got != before {
		t.Fatalf("non-play deep link bumped playbackIntentGen from %d to %d", before, got)
	}
	if ctx.Err() != nil {
		t.Fatalf("non-play deep link cancelled pending launch file context: %v", ctx.Err())
	}

	// ...and neither may a malformed link that fails to parse.
	c.onOpenURL("kankan://config?type=add&name=Test&url=https://example.test/list.m3u")
	if got := a.playbackIntentGen.Load(); got != before {
		t.Fatalf("malformed deep link bumped playbackIntentGen from %d to %d", before, got)
	}
	if ctx.Err() != nil {
		t.Fatalf("malformed deep link cancelled pending launch file context: %v", ctx.Err())
	}

	c.onOpenURL("kankan://play?url=https://example.test/live.m3u8")
	if got := a.playbackIntentGen.Load(); got <= before {
		t.Fatalf("play deep link did not bump playbackIntentGen (got %d, before %d)", got, before)
	}
	if ctx.Err() == nil {
		t.Fatal("play deep link did not cancel superseded launch file context")
	}
}

// Audit AQ P2-1: a second instance opened with a non-play deep link must not
// claim a playback intent, which would bump playbackIntentGen and cancel an
// in-flight local-file launch probe. Only a play link (or a file) chooses media.
func TestWave5Lane14SecondInstanceNonPlayDeepLinkPreservesPendingLaunchFile(t *testing.T) {
	a := newApp()
	a.settings.language = "en"
	c := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, func(fn func()) { fn() })

	before := a.playbackIntentGen.Load()
	ctx, cancel := context.WithCancel(context.Background())
	a.launchFileCancelMu.Lock()
	a.launchFileCancel = cancel
	a.launchFileCancelGen = before
	a.launchFileCancelMu.Unlock()

	c.onSecondInstance([]string{"kankan://add?url=https://example.test/list.m3u"}, t.TempDir())
	if got := a.playbackIntentGen.Load(); got != before {
		t.Fatalf("non-play second-instance link bumped playbackIntentGen from %d to %d", before, got)
	}
	if ctx.Err() != nil {
		t.Fatalf("non-play second-instance link cancelled the pending launch file probe: %v", ctx.Err())
	}

	c.onSecondInstance([]string{"kankan://play?url=https://example.test/live.m3u8"}, t.TempDir())
	if got := a.playbackIntentGen.Load(); got <= before {
		t.Fatalf("play second-instance link did not bump playbackIntentGen (got %d, before %d)", got, before)
	}
	if ctx.Err() == nil {
		t.Fatal("play second-instance link did not cancel the superseded launch file probe")
	}
}

// Audit AQ P3-1: a play deep link in the same argv batch bumps the playback
// intent as it opens its channel. The batch's own file probe runs on that new
// generation, so the file must not be dropped as superseded by its own URL.
func TestWave5Lane14SameBatchPlayDeepLinkKeepsLaunchFile(t *testing.T) {
	a := newApp()
	a.settings.language = "en"
	a.appCtx, a.appCancel = context.WithCancel(context.Background())
	defer a.appCancel()
	a.dispatchMu.Lock()
	a.openPlayerFn = func() {}
	a.setPlayerTitleFn = func(string) {}
	a.dispatchMu.Unlock()

	prevVideo := droppedLocalVideoOpener
	t.Cleanup(func() { droppedLocalVideoOpener = prevVideo })
	var opened [][]string
	droppedLocalVideoOpener = func(_ *app, _ model.Channel, playlist []model.Channel, _ int) {
		var names []string
		for _, ch := range playlist {
			names = append(names, ch.Name())
		}
		opened = append(opened, names)
	}

	dir := t.TempDir()
	videoPath := filepath.Join(dir, "clip.mp4")
	if err := os.WriteFile(videoPath, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}

	a.handleDesktopLaunchArgsForIntent([]string{videoPath, "kankan://play?url=https://example.test/live.m3u8"},
		dir, func() *mygo.Window { return nil }, 0)

	if len(opened) != 1 || !slices.Equal(opened[0], []string{"clip.mp4"}) {
		t.Fatalf("same-batch play deep link dropped the launch file: %v", opened)
	}
}

func TestWave5Lane14ParseWindowsCommandExecutableUnquotedWithSpaces(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`"C:\Program Files\BingganTV\binggantv.exe" "%1"`, `C:\Program Files\BingganTV\binggantv.exe`},
		{`C:\Program Files\BingganTV\binggantv.exe "%1"`, `C:\Program Files\BingganTV\binggantv.exe`},
		{`C:\My Apps\Tool.EXE /open %1`, `C:\My Apps\Tool.EXE`},
		{`C:\Plain\Runner arg1`, `C:\Plain\Runner`},
	}
	for _, tc := range cases {
		if got := parseWindowsCommandExecutable(tc.in); got != tc.want {
			t.Errorf("parseWindowsCommandExecutable(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Review #2 P3-1/P3-2: the executable boundary must be found on the ORIGINAL
// UTF-8 bytes (a lower-cased copy can change byte offsets: U+023A "Ⱥ"
// lowercases to the two-byte U+2C65 "ⱥ"), and it must end at the FIRST `.exe`
// token instead of a later executable-looking argument. Ambiguous unquoted
// commands must leave the registry repair alone.
func TestWave5Lane14WindowsCommandParsingUnicodeAndTrailingExe(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		// U+023A lowercases to the 2-byte-expanding U+2C65; slicing with a
		// lower-cased byte offset used to panic here.
		{`C:\Ⱥudio Apps\binggantv.EXE`, `C:\Ⱥudio Apps\binggantv.EXE`},
		{`C:\Ⱥudio Apps\binggantv.exe "%1"`, `C:\Ⱥudio Apps\binggantv.exe`},
		// A trailing executable-looking argument is part of the argument list.
		{`C:\Program Files\BingganTV\binggantv.exe --helper C:\Tools\Helper.EXE "%1"`, `C:\Program Files\BingganTV\binggantv.exe`},
		{`C:\Apps.exe\Tool.exe "%1"`, `C:\Apps.exe\Tool.exe`},
	}
	for _, tc := range cases {
		if got := parseWindowsCommandExecutable(tc.in); got != tc.want {
			t.Errorf("parseWindowsCommandExecutable(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// An unquoted command with spaces and no `.exe` boundary cannot name its
	// executable with certainty; registry repair must stay conservative
	// (claimed == true, needsUpdate == false) even though the recorded marker
	// matches and the guessed executable is missing.
	ambiguous := `C:\My Apps\myplayer "%1"`
	missingOnDisk := func(string) bool { return false }
	currentExe := `E:\Portable\NewDir\binggantv.exe`
	if !windowsURLSchemeClaimedState(ambiguous, ambiguous, ambiguous, currentExe, missingOnDisk) {
		t.Fatal("ambiguous unquoted command was not left untouched by URL scheme repair")
	}
	if windowsFileAssocCommandNeedsUpdate(ambiguous, ambiguous, currentExe, missingOnDisk) {
		t.Fatal("ambiguous unquoted command triggered file-association repair")
	}
}

// Review #3 P3: the executable search must stop at argument syntax. A quoted
// argument that precedes a later `.exe` argument must never be merged into the
// executable path, and an unterminated opening quote (or `"foo"bar`) is not a
// trustworthy quoted boundary, so registry repair must leave it untouched.
func TestWave5Lane14WindowsCommandArgumentExeAndUnterminatedQuote(t *testing.T) {
	launcherCmd := `C:\Tools\Launcher "%1" C:\Tools\Helper.exe`
	if got := parseWindowsCommandExecutable(launcherCmd); got != `C:\Tools\Launcher` {
		t.Fatalf("parseWindowsCommandExecutable(%q) = %q, want %q", launcherCmd, got, `C:\Tools\Launcher`)
	}
	if windowsCommandExecutableBoundaryCertain(launcherCmd) {
		t.Fatal("unquoted launcher command without an executable token was treated as certain")
	}
	launcherExists := func(p string) bool {
		return sameWindowsExePath(p, `C:\Tools\Launcher`)
	}
	currentExe := `E:\Portable\NewDir\binggantv.exe`
	if !windowsURLSchemeClaimedState(launcherCmd, launcherCmd, launcherCmd, currentExe, launcherExists) {
		t.Fatal("URL scheme repair requested for an existing launcher that owns the command")
	}
	if windowsFileAssocCommandNeedsUpdate(launcherCmd, launcherCmd, currentExe, launcherExists) {
		t.Fatal("file-association repair requested for an existing launcher that owns the command")
	}

	unterminated := `"C:\Tools\Launcher.exe`
	if got := parseWindowsCommandExecutable(unterminated); got != "" {
		t.Fatalf("parseWindowsCommandExecutable(%q) = %q, want empty", unterminated, got)
	}
	if windowsCommandExecutableBoundaryCertain(unterminated) {
		t.Fatal("unterminated opening quote was treated as a valid quoted boundary")
	}
	missingOnDisk := func(string) bool { return false }
	if !windowsURLSchemeClaimedState(unterminated, unterminated, unterminated, currentExe, missingOnDisk) {
		t.Fatal("unterminated quoted command was not left untouched by URL scheme repair")
	}
	if windowsFileAssocCommandNeedsUpdate(unterminated, unterminated, currentExe, missingOnDisk) {
		t.Fatal("unterminated quoted command triggered file-association repair")
	}

	badBoundary := `"C:\Tools\Launcher.exe"junk "%1"`
	if windowsCommandExecutableBoundaryCertain(badBoundary) {
		t.Fatal(`a closing quote followed by non-whitespace was treated as a valid quoted boundary`)
	}
	if got := parseWindowsCommandExecutable(badBoundary); got != "" {
		t.Fatalf("parseWindowsCommandExecutable(%q) = %q, want empty", badBoundary, got)
	}
}

// Review #2 P2-1: shutdown must not pair a stale UI snapshot with the latest
// store revision and revert a settings field another commit already advanced
// (a language change from en to ja). The pending volume change is the only
// field merged into the reloaded persisted settings.
func TestWave5Lane14ShutdownFlushMergesOnlyPendingVolume(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "shutdown-merge.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	a := newAppWithStore(st)
	a.settings.language = "en"
	a.sidebarWidth = 200
	if err := a.persistUIState(); err != nil {
		t.Fatalf("initial persistUIState: %v", err)
	}

	// Queue a sidebar edit: its snapshot captures the current revision.
	a.sidebarWidth = 260
	a.scheduleUIStatePersist()
	a.uiPersistMu.Lock()
	a.stopSidebarPersistTimerLocked()
	a.uiPersistMu.Unlock()

	// A playback volume change is still waiting for its quiet period.
	ex := a.playerExtra()
	ex.volumePersistDirty = true
	ex.volumePersistValue = 0.35

	// Another window commits a language change at a newer revision. This app's
	// in-memory settings were never reloaded, so its snapshot still says "en".
	newer := a.toPersistedSettings()
	newer.Language = "ja"
	raw, err := json.Marshal(newer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveUIStateIfCurrent(st.SettingsVersion(), string(raw)); err != nil {
		t.Fatalf("commit newer language revision: %v", err)
	}

	a.shutdown()

	persistedRaw, ok, err := st.GetSetting(kvKeyUIState)
	if err != nil || !ok {
		t.Fatalf("read persisted ui state: ok=%v err=%v", ok, err)
	}
	var saved persistedSettingsDTO
	if err := json.Unmarshal([]byte(persistedRaw), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Language != "ja" {
		t.Fatalf("shutdown reverted the newer committed language: got %q, want ja", saved.Language)
	}
	if saved.PlaybackVolume == nil || *saved.PlaybackVolume != 0.35 {
		t.Fatalf("shutdown did not merge the pending volume into the persisted settings: %v", saved.PlaybackVolume)
	}
}

// Review #3 P2: shutdown with a pending volume change but NO revisioned UI
// snapshot must reload the latest persisted settings and merge ONLY the volume.
// Pairing stale in-memory settings with the current store revision used to
// commit a full snapshot that reverted a language change another window had
// already persisted.
func TestWave5Lane14ShutdownVolumeOnlyWithoutSidebarSnapshot(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "shutdown-volume-only.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	a := newAppWithStore(st)
	a.settings.language = "en"
	if err := a.persistUIState(); err != nil {
		t.Fatalf("initial persistUIState: %v", err)
	}

	// A playback volume change is still waiting for its quiet period; nothing
	// revisioned is pending, so no sidebar snapshot exists at shutdown.
	ex := a.playerExtra()
	ex.volumePersistDirty = true
	ex.volumePersistValue = 0.35

	// Another window commits a language change at a newer revision. This app's
	// in-memory settings were never reloaded, so they still say "en".
	newer := a.toPersistedSettings()
	newer.Language = "ja"
	raw, err := json.Marshal(newer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveUIStateIfCurrent(st.SettingsVersion(), string(raw)); err != nil {
		t.Fatalf("commit newer language revision: %v", err)
	}

	a.shutdown()

	persistedRaw, ok, err := st.GetSetting(kvKeyUIState)
	if err != nil || !ok {
		t.Fatalf("read persisted ui state: ok=%v err=%v", ok, err)
	}
	var saved persistedSettingsDTO
	if err := json.Unmarshal([]byte(persistedRaw), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Language != "ja" {
		t.Fatalf("volume-only shutdown reverted the newer committed language: got %q, want ja", saved.Language)
	}
	if saved.PlaybackVolume == nil || *saved.PlaybackVolume != 0.35 {
		t.Fatalf("volume-only shutdown did not persist the pending volume: %v", saved.PlaybackVolume)
	}
}

// Review #3 P2: the same protection is required when the pre-quit flush has
// already discarded a conflicting sidebar snapshot, leaving shutdown without a
// revisioned snapshot to pair the pending volume with.
func TestWave5Lane14ShutdownVolumeOnlyAfterDiscardedSidebarSnapshot(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "shutdown-volume-only-discarded.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	a := newAppWithStore(st)
	a.settings.language = "en"
	if err := a.persistUIState(); err != nil {
		t.Fatalf("initial persistUIState: %v", err)
	}

	// Queue a sidebar edit: its snapshot captures the current revision.
	a.sidebarWidth = 260
	a.scheduleUIStatePersist()
	a.uiPersistMu.Lock()
	a.stopSidebarPersistTimerLocked()
	a.uiPersistMu.Unlock()

	// A playback volume change is still waiting for its quiet period.
	ex := a.playerExtra()
	ex.volumePersistDirty = true
	ex.volumePersistValue = 0.35

	// Another window commits a language change at a newer revision.
	newer := a.toPersistedSettings()
	newer.Language = "ja"
	raw, err := json.Marshal(newer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveUIStateIfCurrent(st.SettingsVersion(), string(raw)); err != nil {
		t.Fatalf("commit newer language revision: %v", err)
	}

	// The pre-quit flush conflicts with the newer revision and discards the
	// stale sidebar snapshot before shutdown stages the pending volume.
	if err := a.flushUIStatePersist(false); err != nil {
		t.Fatalf("pre-quit flush: %v", err)
	}
	a.uiPersistMu.Lock()
	snapshotDiscarded := a.sidebarPersistDTO == nil
	a.uiPersistMu.Unlock()
	if !snapshotDiscarded {
		t.Fatal("pre-quit flush did not discard the conflicting sidebar snapshot")
	}

	a.shutdown()

	persistedRaw, ok, err := st.GetSetting(kvKeyUIState)
	if err != nil || !ok {
		t.Fatalf("read persisted ui state: ok=%v err=%v", ok, err)
	}
	var saved persistedSettingsDTO
	if err := json.Unmarshal([]byte(persistedRaw), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Language != "ja" {
		t.Fatalf("volume-only shutdown reverted the newer committed language: got %q, want ja", saved.Language)
	}
	if saved.PlaybackVolume == nil || *saved.PlaybackVolume != 0.35 {
		t.Fatalf("volume-only shutdown did not persist the pending volume: %v", saved.PlaybackVolume)
	}
}

// Review #2 P2-2: the startup argv playback intent is claimed before launch
// callbacks are enabled, so a pre-ready second-instance open (newer
// generation) supersedes argv instead of being cancelled by the readiness
// handler's fresh generation.
func TestWave5Lane14StartupArgvSupersededByPreReadyPlaybackRequest(t *testing.T) {
	a := newApp()
	a.settings.language = "en"
	a.appCtx, a.appCancel = context.WithCancel(context.Background())
	defer a.appCancel()

	ui := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { ui <- fn }})

	prevVideo := droppedLocalVideoOpener
	t.Cleanup(func() { droppedLocalVideoOpener = prevVideo })
	var played []string
	droppedLocalVideoOpener = func(_ *app, _ model.Channel, channels []model.Channel, _ int) {
		for _, ch := range channels {
			played = append(played, ch.Name())
		}
	}

	dir := t.TempDir()
	for _, name := range []string{"old.mp4", "later.mp4"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	coord := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, func(fn func()) { fn() })
	// runMain claims the startup argv intent before enabling launch callbacks.
	coord.claimStartupIntent([]string{"old.mp4"}, dir)
	// A second instance asks for a newer file before WhenReady finishes.
	coord.onSecondInstance([]string{"later.mp4"}, dir)
	// The readiness handler then runs the older startup argv.
	coord.handleStartupArgs("darwin", []string{"old.mp4"}, dir, nil)
	coord.markReadyAndDrain()

	drainDispatchUntil(t, ui, 3*time.Second, func() bool { return len(played) == 1 })
	if !slices.Equal(played, []string{"later.mp4"}) {
		t.Fatalf("startup argv was not superseded by the newer pre-ready request: played=%v", played)
	}
}

// Review #2 P3-1: a superseded batch still routes its non-play deep links and
// flags; only the media targets are dropped by the generation check.
func TestWave5Lane14SupersededBatchStillRoutesNonPlayActions(t *testing.T) {
	a := newApp()
	a.settings.language = "en"
	a.appCtx, a.appCancel = context.WithCancel(context.Background())
	defer a.appCancel()

	ui := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { ui <- fn }})

	prevVideo := droppedLocalVideoOpener
	t.Cleanup(func() { droppedLocalVideoOpener = prevVideo })
	var played []string
	droppedLocalVideoOpener = func(_ *app, _ model.Channel, channels []model.Channel, _ int) {
		for _, ch := range channels {
			played = append(played, ch.Name())
		}
	}

	dir := t.TempDir()
	for _, name := range []string{"old.mp4", "later.mp4"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	coord := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, func(fn func()) { fn() })
	// Older batch: a file plus an independent blank-config link.
	coord.onSecondInstance([]string{"old.mp4", "kankan://blank?title=Keep"}, dir)
	// A newer playback request supersedes the older batch's media choice.
	coord.onSecondInstance([]string{"later.mp4"}, dir)
	coord.markReadyAndDrain()

	drainDispatchUntil(t, ui, 3*time.Second, func() bool { return len(played) == 1 })
	if !a.addModalOpen || a.formTitle != "Keep" {
		t.Fatalf("superseded batch dropped its non-play deep link: modal=%v title=%q", a.addModalOpen, a.formTitle)
	}
	if !slices.Equal(played, []string{"later.mp4"}) {
		t.Fatalf("played = %v, want [later.mp4] (superseded old.mp4 must not open)", played)
	}
}

// Review #2 P3-3: every spelling ParseDeepLink accepts (`kankan://`, `kankan:/`
// and the opaque `kankan:`) must classify, route and de-duplicate as one link
// scheme, so MyGo's replay cannot cancel the same batch's file probe.
func TestWave5Lane14SingleSlashAndOpaqueDeepLinksRouteAsLinks(t *testing.T) {
	dir := t.TempDir()
	links := []string{
		"kankan://play?url=https%3A%2F%2Fexample.test%2Flive",
		"kankan:/play?url=https%3A%2F%2Fexample.test%2Flive",
		"kankan:play?type=play&url=https%3A%2F%2Fexample.test%2Flive",
	}
	for _, link := range links {
		if got := desktopLaunchTargets([]string{link}, dir); !slices.Equal(got, []string{link}) {
			t.Errorf("desktopLaunchTargets(%q) = %v, want the link itself", link, got)
		}
		if key := launchEchoKeyFor(link); key.kind != "url" || key.target != link {
			t.Errorf("launchEchoKeyFor(%q) = %+v, want url echo", link, key)
		}
		if !desktopLaunchTargetsHaveMedia([]string{link}) {
			t.Errorf("desktopLaunchTargetsHaveMedia(%q) = false, want true", link)
		}
		echoes := newLaunchEchoes([]string{link}, func(func()) {})
		if !echoes.consume(launchEchoKey{kind: "url", target: link}) {
			t.Errorf("replay echo for %q was not consumed", link)
		}
	}

	// A file in the same batch as a single-slash play link still opens.
	a := newApp()
	a.settings.language = "en"
	a.dispatchMu.Lock()
	a.openPlayerFn = func() {}
	a.setPlayerTitleFn = func(string) {}
	a.dispatchMu.Unlock()

	prevVideo := droppedLocalVideoOpener
	t.Cleanup(func() { droppedLocalVideoOpener = prevVideo })
	var opened [][]string
	droppedLocalVideoOpener = func(_ *app, _ model.Channel, playlist []model.Channel, _ int) {
		var names []string
		for _, ch := range playlist {
			names = append(names, ch.Name())
		}
		opened = append(opened, names)
	}

	videoPath := filepath.Join(dir, "clip.mp4")
	if err := os.WriteFile(videoPath, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.handleDesktopLaunchArgsForIntent([]string{videoPath, links[1]},
		dir, func() *mygo.Window { return nil }, 0)
	if len(opened) != 1 || !slices.Equal(opened[0], []string{"clip.mp4"}) {
		t.Fatalf("same-batch single-slash play link dropped the launch file: %v", opened)
	}
}

// Review #2 P3-4: a play link whose stream URL the playback handler rejects
// chooses no media, so it must not claim playback intent or cancel the pending
// local-file probe before the handler refuses it.
func TestWave5Lane14RejectedPlayLinkPreservesPendingLaunchProbe(t *testing.T) {
	a := newApp()
	a.settings.language = "en"
	c := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, func(fn func()) { fn() })

	before := a.nextLaunchIntent()
	ctx, cancel := context.WithCancel(context.Background())
	a.launchFileCancelMu.Lock()
	a.launchFileCancel = cancel
	a.launchFileCancelGen = before
	a.launchFileCancelMu.Unlock()

	rejected := []string{
		"kankan://play?url=not-a-stream",
		"kankan:/play?url=ftp%3A%2F%2Fexample.test%2Flive",
	}
	for _, link := range rejected {
		if desktopLaunchTargetsHaveMedia([]string{link}) {
			t.Fatalf("rejected play link %q was classified as media", link)
		}
		c.onOpenURL(link)
		if got := a.playbackIntentGen.Load(); got != before {
			t.Fatalf("rejected play link %q bumped playbackIntentGen from %d to %d", link, before, got)
		}
		if ctx.Err() != nil {
			t.Fatalf("rejected play link %q cancelled the pending launch probe: %v", link, ctx.Err())
		}
	}

	// The same rule applies to a second-instance delivery.
	c.onSecondInstance(rejected[:1], t.TempDir())
	if got := a.playbackIntentGen.Load(); got != before {
		t.Fatalf("rejected second-instance play link bumped playbackIntentGen from %d to %d", before, got)
	}
	if ctx.Err() != nil {
		t.Fatalf("rejected second-instance play link cancelled the pending launch probe: %v", ctx.Err())
	}

	// The link is still handed to the playback handler, which refuses it.
	c.markReadyAndDrain()
	if len(a.pendingToasts) == 0 {
		t.Fatal("rejected play link was not routed to the playback handler at all")
	}
}

// Review #2 P3-5: Finder video deliveries are one batch only while their
// playback generations stay consecutive. Another playback intent between them
// (a second-instance media open) breaks the batch, so its older files never
// join the latest playlist.
func TestWave5Lane14InterveningPlaybackIntentBreaksPendingFinderBatch(t *testing.T) {
	a := newApp()
	a.settings.language = "en"
	a.appCtx, a.appCancel = context.WithCancel(context.Background())
	defer a.appCancel()

	prevVideo := droppedLocalVideoOpener
	t.Cleanup(func() { droppedLocalVideoOpener = prevVideo })
	var opened [][]string
	droppedLocalVideoOpener = func(_ *app, _ model.Channel, playlist []model.Channel, _ int) {
		var names []string
		for _, ch := range playlist {
			names = append(names, ch.Name())
		}
		opened = append(opened, names)
	}

	dir := t.TempDir()
	for _, name := range []string{"old.mp4", "later.mp4", "latest.mp4"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var posted []func()
	coord := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, func(fn func()) {
		posted = append(posted, fn)
	})

	coord.onOpenFile(filepath.Join(dir, "old.mp4"))
	coord.onSecondInstance([]string{"later.mp4"}, dir)
	coord.onOpenFile(filepath.Join(dir, "latest.mp4"))
	coord.markReadyAndDrain()
	for len(posted) > 0 {
		batch := posted
		posted = nil
		for _, fn := range batch {
			fn()
		}
	}

	if len(opened) != 1 || !slices.Equal(opened[0], []string{"latest.mp4"}) {
		t.Fatalf("superseded Finder files leaked into the latest playlist: %v", opened)
	}
}

// Review #2 P3-6: MyGo v0.10.0 delivers SMTC commands through an asynchronous
// native post. A Stop pressed while channel A was shown can reach OnCommand
// after the user switched to B, past the short switch guard; it must not close
// B. The longer native-delivery settle window covers that lateness, and a real
// Stop for B still works once it has elapsed.
func TestWave5Lane14DelayedNativeStopDoesNotCloseNextChannel(t *testing.T) {
	a := &app{
		disableVideoOpen: true,
		settings:         uiSettings{language: "简体中文"},
		configs:          []*model.Config{{ID: "source", Title: "Test Playlist"}},
	}
	a.player.rateIdx = 2
	system := &desktopMediaPowerTestSystem{t: t}
	clock := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	hooks := system.hooks()
	hooks.now = func() time.Time { return clock }
	hooks.switchGuardWindow = desktopMediaSwitchGuardWindow
	t.Cleanup(a.initDesktopMediaAndPowerWithHooks(hooks, func(fn func()) { fn() }))

	var queued []func()
	a.dispatchScopedFn = func(_ windowScope, fn func()) { queued = append(queued, fn) }
	drain := func() {
		for _, fn := range queued {
			fn()
		}
		queued = nil
	}

	openDesktopMediaPowerTestChannel(a, true)
	a.player.knownDuration = time.Minute
	a.syncDesktopNowPlaying() // channel A is published

	a.switchPlayerChannel(1, false)
	a.player.knownDuration = 2 * time.Minute
	a.syncDesktopNowPlaying() // channel B is published, recording the switch time
	drain()
	chBReq := a.player.loadReqID

	// The Stop was pressed for channel A and held in the native queue; it is
	// delivered 300ms after the switch: past the 250ms switch guard, inside the
	// native-delivery settle window.
	clock = clock.Add(300 * time.Millisecond)
	system.command(mygo.MediaStop, 0)
	drain()
	if !a.player.sessionActive || a.player.channel == nil || a.player.channel.Name() != "Second" || a.player.loadReqID != chBReq {
		t.Fatalf("delayed native Stop closed the next channel: active=%v ch=%v req=%d want=%d",
			a.player.sessionActive, a.player.channel, a.player.loadReqID, chBReq)
	}

	// Once the settle window has fully elapsed, a real Stop for channel B works.
	clock = clock.Add(desktopMediaStopSettleWindow)
	system.command(mygo.MediaStop, 0)
	drain()
	if a.player.sessionActive {
		t.Fatal("settled native Stop did not close channel B")
	}
}

// Review #3 P3: closing the player and immediately reopening another session
// must not let the previous session's delayed native Stop close the new one.
// Clearing Now Playing keeps the clear timestamp, and a republish shortly
// after a clear arms the Stop settle window at the republish.
func TestWave5Lane14DelayedNativeStopDoesNotCloseReopenedSession(t *testing.T) {
	a := &app{
		disableVideoOpen: true,
		settings:         uiSettings{language: "简体中文"},
		configs:          []*model.Config{{ID: "source", Title: "Test Playlist"}},
	}
	a.player.rateIdx = 2
	system := &desktopMediaPowerTestSystem{t: t}
	clock := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	hooks := system.hooks()
	hooks.now = func() time.Time { return clock }
	hooks.switchGuardWindow = desktopMediaSwitchGuardWindow
	t.Cleanup(a.initDesktopMediaAndPowerWithHooks(hooks, func(fn func()) { fn() }))

	var queued []func()
	a.dispatchScopedFn = func(_ windowScope, fn func()) { queued = append(queued, fn) }
	drain := func() {
		for _, fn := range queued {
			fn()
		}
		queued = nil
	}

	openDesktopMediaPowerTestChannel(a, true)
	a.player.knownDuration = time.Minute
	a.syncDesktopNowPlaying() // session A is published
	drain()

	// Close the player (Now Playing clears) and immediately reopen a session.
	a.closePlayerSession()
	drain()
	clock = clock.Add(100 * time.Millisecond)
	openDesktopMediaPowerTestChannel(a, true)
	a.player.knownDuration = time.Minute
	a.syncDesktopNowPlaying() // session B is published shortly after the clear
	drain()

	// The Stop was pressed for session A and held in the native queue; it is
	// delivered 300ms after the reopen: past the 250ms switch guard, inside the
	// native-delivery settle window armed by the republish-after-clear.
	clock = clock.Add(300 * time.Millisecond)
	system.command(mygo.MediaStop, 0)
	drain()
	if !a.player.sessionActive {
		t.Fatal("delayed native Stop from the closed session closed the reopened session")
	}

	// Once the settle window has fully elapsed, a real Stop for session B works.
	clock = clock.Add(desktopMediaStopSettleWindow)
	system.command(mygo.MediaStop, 0)
	drain()
	if a.player.sessionActive {
		t.Fatal("settled native Stop did not close the reopened session")
	}
}
