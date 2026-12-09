package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"

	"binggantv/internal/model"
	"binggantv/internal/preview"
)

// coverProbeFixture is a minimal app whose preview manager runs a POSIX shell
// stand-in for FFmpeg: it records every run in runs.log, copies frame.jpg to
// the output, and holds while the input URL contains "hold".
type coverProbeFixture struct {
	app     *app
	cfg     *model.Config
	updates chan func()
	dir     string
}

type coverProbeFixtureOptions struct {
	fail      bool
	listStyle string
	showDelay bool
	// seedDisk runs before the manager scans its cache directory, so a test can
	// plant an on-disk frame for a known probe key.
	seedDisk func(t *testing.T, a *app, cfg *model.Config, dir string)
}

func newCoverProbeFixture(t *testing.T, opts coverProbeFixtureOptions, channels ...model.Channel) *coverProbeFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("cover probe fixtures use a POSIX shell as the FFmpeg stand-in")
	}
	dir := t.TempDir()
	frame, err := os.Create(filepath.Join(dir, "frame.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	err = jpeg.Encode(frame, image.NewRGBA(image.Rect(0, 0, 8, 4)), nil)
	closeErr := frame.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("write capture frame: %v / %v", err, closeErr)
	}
	script := `#!/bin/sh
for output do :; done
for arg do
	case "$arg" in
	*hold*)
		until [ -f "$(dirname "$0")/release" ]; do sleep 0.02; done
		;;
	esac
done
printf 'run\n' >> "$(dirname "$0")/runs.log"
`
	if opts.fail {
		script += "exit 1\n"
	} else {
		script += "cp \"$(dirname \"$0\")/frame.jpg\" \"$output\"\n"
	}
	ffmpeg := filepath.Join(dir, "fake-ffmpeg")
	if err := os.WriteFile(ffmpeg, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := &model.Config{ID: "cover-probe", Channels: channels}
	cfg.NormalizeDefaults()
	a := &app{
		activeTab:        "home",
		activeConfigID:   cfg.ID,
		configs:          []*model.Config{cfg},
		settings:         defaultUISettings(),
		enableAutoProbes: true,
		configRevs:       map[string]uint64{},
	}
	a.settings.language = "简体中文"
	a.settings.showPreview = true
	a.settings.showDelay = opts.showDelay
	if opts.listStyle != "" {
		a.settings.listStyle = opts.listStyle
	}
	if opts.seedDisk != nil {
		opts.seedDisk(t, a, cfg, dir)
	}
	a.previewMgr = preview.NewManager(dir, ffmpeg, 1, 2*time.Second)
	a.previewMgr.WaitDiskIndexReady()
	f := &coverProbeFixture{app: a, cfg: cfg, updates: make(chan func(), 256), dir: dir}
	a.dispatchFn = func(fn func()) { f.updates <- fn }
	t.Cleanup(func() { f.stop(t) })
	return f
}

// stop releases a held capture, cancels pending work, and drains the UI
// callbacks the manager posts while its workers wind down.
func (f *coverProbeFixture) stop(t *testing.T) {
	t.Helper()
	if f == nil || f.app == nil || f.app.previewMgr == nil {
		return
	}
	_ = os.WriteFile(filepath.Join(f.dir, "release"), []byte("1"), 0o600)
	f.app.previewMgr.CancelAll()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.app.previewMgr.Wait(ctx)
	}()
	for {
		select {
		case <-f.updates:
		case <-done:
			for {
				select {
				case <-f.updates:
				default:
					pagesExtraByApp.Delete(f.app)
					return
				}
			}
		case <-ctx.Done():
			t.Errorf("cover probe manager did not stop: %v", ctx.Err())
			pagesExtraByApp.Delete(f.app)
			return
		}
	}
}

func (f *coverProbeFixture) key(ch model.Channel) string {
	return f.app.channelProbeCacheKey(f.cfg, ch)
}

func (f *coverProbeFixture) runCount(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "runs.log"))
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read fake FFmpeg log: %v", err)
	}
	return strings.Count(string(data), "run\n")
}

// drainCoverProbeUntil pumps the fixture's UI dispatch queue and lays out a
// frame until cond holds or timeout fires. Draining queued dispatches before
// checking cond avoids racing ahead of publishUI(changeCatalogCards) when a
// fast worker populates the cache before its UI callback runs.
func drainCoverProbeUntil(t *testing.T, f *coverProbeFixture, tt *ui.Tester, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		for {
			select {
			case fn := <-f.updates:
				fn()
			default:
				goto drained
			}
		}
	drained:
		if tt != nil {
			tt.Frame()
		}
		if cond() {
			return
		}
		select {
		case fn := <-f.updates:
			fn()
		case <-time.After(15 * time.Millisecond):
		case <-deadline:
			t.Fatal("timed out waiting for the mounted card's probe work")
		}
	}
}

// drainCoverProbeQuiet pumps dispatches until the queue has been quiet for d.
func drainCoverProbeQuiet(t *testing.T, f *coverProbeFixture, tt *ui.Tester, d time.Duration) {
	t.Helper()
	for {
		select {
		case fn := <-f.updates:
			fn()
			if tt != nil {
				tt.Frame()
			}
		case <-time.After(d):
			return
		}
	}
}

func mountCoverProbeChannelsPage(a *app) func() {
	return a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.mountChannelsPage(w)
	})
}

// TestMountedCardProbeRetriesAfterBoundedQueueEviction covers the scroll bug:
// more cards ask for a capture than the manager's bounded queue holds, the
// card's request is evicted, and only a later capture completion gives the
// still-mounted card another turn.
func TestMountedCardProbeRetriesAfterBoundedQueueEviction(t *testing.T) {
	target := model.Channel{model.KeyName: "Target", model.KeyURL: "http://example.test/target.ts"}
	f := newCoverProbeFixture(t, coverProbeFixtureOptions{}, target)
	a, cfg := f.app, f.cfg
	key := f.key(cfg.Channels[0])

	// Hold the only capture slot so the card's mount request has to wait in the
	// bounded queue, the way a large scrolling burst does. Use a loopback URL so
	// preview.Manager passes it straight to fake-ffmpeg (public hosts go through
	// the loopback guard proxy, which strips the "hold" marker from -i).
	a.previewMgr.RequestThumbnail(a.baseContext(), preview.ThumbnailRequest{
		Key: "hold-blocker", StreamURL: "http://127.0.0.1/hold-blocker.ts", Force: true,
	}, nil)

	tt := newUITester(t, mountCoverProbeChannelsPage(a), 900, 600)
	tt.Frame()
	if busy, _ := a.previewMgr.IsPendingOrCooling(key); !busy {
		t.Fatal("mounted card did not queue its preview capture")
	}

	// Overflow the queue: the waiting card request is the oldest entry and is
	// dropped before any of the later fillers.
	for i := 0; i < 70; i++ {
		a.previewMgr.RequestThumbnail(a.baseContext(), preview.ThumbnailRequest{
			Key: fmt.Sprintf("filler-%d", i), StreamURL: "http://127.0.0.1/hold-filler.ts", Force: true,
		}, nil)
	}
	if busy, _ := a.previewMgr.IsPendingOrCooling(key); busy {
		t.Fatal("bounded queue eviction did not drop the card's capture")
	}

	// A capture finishing is exactly what advances changeCatalogCards in the app.
	a.publishUI(changeCatalogCards)
	if busy, _ := a.previewMgr.IsPendingOrCooling(key); !busy {
		t.Fatal("evicted mounted card was not retried when a capture completed")
	}
}

// TestMountedCardProbeRecapturesOnManualRefresh proves an already-mounted card
// picks up the manual refresh invalidation without a remount or a network
// signature change.
func TestMountedCardProbeRecapturesOnManualRefresh(t *testing.T) {
	live := model.Channel{model.KeyName: "News", model.KeyURL: "http://example.test/news.ts"}
	f := newCoverProbeFixture(t, coverProbeFixtureOptions{}, live)
	a, cfg := f.app, f.cfg
	key := f.key(cfg.Channels[0])

	tt := newUITester(t, mountCoverProbeChannelsPage(a), 900, 600)
	tt.Frame()
	drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
		_, ok := a.previewMgr.GetMemoryThumbnail(key)
		return ok
	})
	if got := f.runCount(t); got != 1 {
		t.Fatalf("initial captures = %d, want 1", got)
	}

	a.forceChannelProbes(cfg, true, false)
	drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
		_, cached := a.previewMgr.GetMemoryThumbnail(key)
		return cached && f.runCount(t) >= 2
	})
}

// TestMountedCardProbeCapturesWhenPreviewPauseResumes covers the stopped-
// fetching menu edge: a mounted card that missed its capture while previews
// were paused captures as soon as previews resume.
func TestMountedCardProbeCapturesWhenPreviewPauseResumes(t *testing.T) {
	live := model.Channel{model.KeyName: "Resume", model.KeyURL: "http://example.test/resume.ts"}
	f := newCoverProbeFixture(t, coverProbeFixtureOptions{}, live)
	a, cfg := f.app, f.cfg
	key := f.key(cfg.Channels[0])

	a.previewPaused = true
	tt := newUITester(t, mountCoverProbeChannelsPage(a), 900, 600)
	tt.Frame()
	drainCoverProbeQuiet(t, f, tt, 100*time.Millisecond)
	if _, ok := a.previewMgr.GetMemoryThumbnail(key); ok || f.runCount(t) != 0 {
		t.Fatal("paused previews still captured a cover")
	}

	a.previewPaused = false
	a.publishUI(changeCatalog | changeCatalogCards)
	drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
		_, ok := a.previewMgr.GetMemoryThumbnail(key)
		return ok
	})
}

// TestPlaybackBlockingWarmsDiskAndCapturesAfterStop proves active playback
// never spawns FFmpeg for a mounted card: disk-cached frames are promoted, and
// the missing cover is captured once playback stops, without any remount.
func TestPlaybackBlockingWarmsDiskAndCapturesAfterStop(t *testing.T) {
	disk := model.Channel{model.KeyName: "Disk", model.KeyURL: "http://example.test/disk.ts"}
	live := model.Channel{model.KeyName: "Live", model.KeyURL: "http://example.test/live.ts"}
	var diskKey string
	f := newCoverProbeFixture(t, coverProbeFixtureOptions{
		seedDisk: func(t *testing.T, a *app, cfg *model.Config, dir string) {
			t.Helper()
			diskKey = a.channelProbeCacheKey(cfg, cfg.Channels[0])
			sum := sha256.Sum256([]byte(diskKey))
			out, err := os.Create(filepath.Join(dir, fmt.Sprintf("%x.jpg", sum[:12])))
			if err != nil {
				t.Fatal(err)
			}
			err = jpeg.Encode(out, image.NewRGBA(image.Rect(0, 0, 8, 4)), nil)
			closeErr := out.Close()
			if err != nil || closeErr != nil {
				t.Fatalf("seed disk cover: %v / %v", err, closeErr)
			}
		},
	}, disk, live)
	a, cfg := f.app, f.cfg
	liveKey := f.key(cfg.Channels[1])

	a.player.sessionActive, a.player.playing = true, true
	tt := newUITester(t, mountCoverProbeChannelsPage(a), 900, 600)
	tt.Frame()
	drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
		_, ok := a.previewMgr.GetMemoryThumbnail(diskKey)
		return ok
	})
	// Let any wrongly queued capture finish and record its run, so the miss is
	// asserted against FFmpeg, not just against a not-yet-arrived result.
	drainCoverProbeQuiet(t, f, tt, 200*time.Millisecond)
	if got := f.runCount(t); got != 0 {
		t.Fatalf("active playback spawned %d FFmpeg captures, want 0", got)
	}
	if _, ok := a.previewMgr.GetMemoryThumbnail(liveKey); ok {
		t.Fatal("active playback captured a cover that was not on disk")
	}
	if tt.Timers() == 0 {
		t.Fatal("active playback did not arm the post-playback wake")
	}

	a.player.playing = false
	tt.Advance(pagesPlaybackPreviewPoll + 100*time.Millisecond)
	drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
		_, ok := a.previewMgr.GetMemoryThumbnail(liveKey)
		return ok
	})
	if got := f.runCount(t); got != 1 {
		t.Fatalf("post-playback captures = %d, want 1", got)
	}
}

// TestMountedCardProbeSkipsSettledAndCoolingCards keeps the retry watch bounded:
// a card whose cover is already cached, or whose stream just failed and is in
// the manager's cooldown, must not enqueue another capture on a cards update.
func TestMountedCardProbeSkipsSettledAndCoolingCards(t *testing.T) {
	t.Run("cached", func(t *testing.T) {
		live := model.Channel{model.KeyName: "Cached", model.KeyURL: "http://example.test/cached.ts"}
		f := newCoverProbeFixture(t, coverProbeFixtureOptions{}, live)
		a, cfg := f.app, f.cfg
		key := f.key(cfg.Channels[0])

		tt := newUITester(t, mountCoverProbeChannelsPage(a), 900, 600)
		tt.Frame()
		drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
			_, ok := a.previewMgr.GetMemoryThumbnail(key)
			return ok
		})
		if got := f.runCount(t); got != 1 {
			t.Fatalf("initial captures = %d, want 1", got)
		}

		for i := 0; i < 5; i++ {
			a.publishUI(changeCatalogCards)
			tt.Frame()
		}
		drainCoverProbeQuiet(t, f, tt, 150*time.Millisecond)
		if got := f.runCount(t); got != 1 {
			t.Fatalf("settled card re-ran FFmpeg %d times, want 0 retries", got-1)
		}
	})

	t.Run("cooling", func(t *testing.T) {
		live := model.Channel{model.KeyName: "Cooling", model.KeyURL: "http://example.test/cooling.ts"}
		f := newCoverProbeFixture(t, coverProbeFixtureOptions{fail: true}, live)
		a, cfg := f.app, f.cfg
		key := f.key(cfg.Channels[0])

		tt := newUITester(t, mountCoverProbeChannelsPage(a), 900, 600)
		tt.Frame()
		drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
			busy, _ := a.previewMgr.IsPendingOrCooling(key)
			return busy && f.runCount(t) == 1
		})
		for i := 0; i < 5; i++ {
			a.publishUI(changeCatalogCards)
			tt.Frame()
		}
		drainCoverProbeQuiet(t, f, tt, 200*time.Millisecond)
		if got := f.runCount(t); got != 1 {
			t.Fatalf("cooling card re-ran FFmpeg %d times, want 0 retries", got-1)
		}
	})
}

// TestCompactGridLatencyProbeReactsToSettingsAndRefresh covers the 简洁 layout,
// which used to probe only during its one-time cell mount.
func TestCompactGridLatencyProbeReactsToSettingsAndRefresh(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	live := model.Channel{model.KeyName: "Compact", model.KeyURL: srv.URL + "/live.ts"}
	f := newCoverProbeFixture(t, coverProbeFixtureOptions{listStyle: "简洁"}, live)
	a, cfg := f.app, f.cfg
	a.httpClient = srv.Client()
	key := f.key(cfg.Channels[0])

	tt := newUITester(t, mountCoverProbeChannelsPage(a), 900, 600)
	tt.Frame()
	drainCoverProbeQuiet(t, f, tt, 100*time.Millisecond)
	if got := atomic.LoadInt32(&requests); got != 0 {
		t.Fatalf("compact row probed latency while delay display was off: %d requests", got)
	}

	a.settings.showDelay = true
	a.publishUI(changeSettings | changeCatalogCards)
	drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
		_, cached := a.previewMgr.GetLatency(key)
		return cached
	})

	before := atomic.LoadInt32(&requests)
	a.forceChannelProbes(cfg, false, true)
	drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
		return atomic.LoadInt32(&requests) > before
	})
}

// TestGlobalSearchStripSchedulesAndRetriesCardProbes covers the aggregated
// search strip, whose cards used to mount thumbnails without scheduling any
// preview probe at all.
func TestGlobalSearchStripSchedulesAndRetriesCardProbes(t *testing.T) {
	// Loopback URL passes straight to fake-ffmpeg so the "hold" marker keeps
	// the capture pending deterministically until CancelAll drops it.
	news := model.Channel{model.KeyName: "News One", model.KeyURL: "http://127.0.0.1/news1-hold.ts"}
	f := newCoverProbeFixture(t, coverProbeFixtureOptions{}, news)
	a := f.app
	a.activeTab = "search"
	a.globalSearchQuery = "News"
	key := f.key(f.cfg.Channels[0])

	tt := newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.mountSearchPage(w)
	}), 1200, 800)
	drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
		busy, _ := a.previewMgr.IsPendingOrCooling(key)
		return busy
	})

	// Drop the queued capture, then a completion wake must re-request it.
	a.previewMgr.CancelAll()
	drainCoverProbeQuiet(t, f, tt, 100*time.Millisecond)
	if busy, _ := a.previewMgr.IsPendingOrCooling(key); busy {
		t.Fatal("cancelled search capture was still queued")
	}
	a.publishUI(changeCatalogCards)
	drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
		busy, _ := a.previewMgr.IsPendingOrCooling(key)
		return busy
	})
}

func writeSolidJPEG(t *testing.T, path string, col color.RGBA) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetRGBA(x, y, col)
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	err = jpeg.Encode(f, img, &jpeg.Options{Quality: 95})
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("write solid jpeg %s: %v / %v", path, err, closeErr)
	}
}

func countImageColorPixels(img *image.RGBA, match func(c color.RGBA) bool) int {
	b := img.Bounds()
	n := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if match(img.RGBAAt(x, y)) {
				n++
			}
		}
	}
	return n
}

// TestDiskWarmupOver96CardsSettlesWithoutThrash guards against LRU thrashing
// when more than maxMemoryThumbs (96) visible cards already have disk covers:
// each card warms once and stays settled even after later warmups evict it from
// the 96-entry memory cache.
func TestDiskWarmupOver96CardsSettlesWithoutThrash(t *testing.T) {
	channels := make([]model.Channel, 105)
	for i := range channels {
		channels[i] = model.Channel{
			model.KeyName: fmt.Sprintf("Disk %03d", i+1),
			model.KeyURL:  fmt.Sprintf("http://example.test/disk-%03d.ts", i+1),
		}
	}
	f := newCoverProbeFixture(t, coverProbeFixtureOptions{
		seedDisk: func(t *testing.T, a *app, cfg *model.Config, dir string) {
			t.Helper()
			for _, ch := range cfg.Channels {
				k := a.channelProbeCacheKey(cfg, ch)
				sum := sha256.Sum256([]byte(k))
				writeSolidJPEG(t, filepath.Join(dir, fmt.Sprintf("%x.jpg", sum[:12])), color.RGBA{R: 30, G: 120, B: 220, A: 255})
			}
		},
	}, channels...)
	a := f.app
	var callbacks int
	origUpdates := f.updates
	f.updates = make(chan func(), 1024)
	a.dispatchFn = func(fn func()) { f.updates <- fn }
	_ = origUpdates

	// Tall viewport so all 105 cards mount visibly at once.
	tt := newUITester(t, mountCoverProbeChannelsPage(a), 1800, 2600)
	tt.Frame()

	quiet := time.NewTimer(250 * time.Millisecond)
	defer quiet.Stop()
	deadline := time.After(8 * time.Second)
	for {
		select {
		case fn := <-f.updates:
			callbacks++
			fn()
			tt.Frame()
			if callbacks > 200 {
				t.Fatalf("disk warmups thrashed past 200 callbacks (got %d, ffmpeg runs=%d)", callbacks, f.runCount(t))
			}
			if !quiet.Stop() {
				select {
				case <-quiet.C:
				default:
				}
			}
			quiet.Reset(250 * time.Millisecond)
		case <-quiet.C:
			if got := f.runCount(t); got != 0 {
				t.Fatalf("disk warmups spawned %d FFmpeg runs, want 0", got)
			}
			if callbacks < 96 || callbacks > 120 {
				t.Fatalf("settled callback count = %d, want between 96 and 120", callbacks)
			}
			return
		case <-deadline:
			t.Fatalf("disk warmups never settled (callbacks=%d, ffmpeg runs=%d)", callbacks, f.runCount(t))
		}
	}
}

// TestFailedCardDoesNotRestartQueueAfterCooldownClears proves that a card whose
// capture failed stays settled through subsequent changeCatalogCards wakes even
// after its failure cooldown expires, while an explicit manual refresh still
// resets and retries it.
func TestFailedCardDoesNotRestartQueueAfterCooldownClears(t *testing.T) {
	ch1 := model.Channel{model.KeyName: "Fail 1", model.KeyURL: "http://example.test/fail1.ts"}
	ch2 := model.Channel{model.KeyName: "Fail 2", model.KeyURL: "http://example.test/fail2.ts"}
	ch3 := model.Channel{model.KeyName: "Fail 3", model.KeyURL: "http://example.test/fail3.ts"}
	f := newCoverProbeFixture(t, coverProbeFixtureOptions{fail: true}, ch1, ch2, ch3)
	a, cfg := f.app, f.cfg
	k1 := f.key(cfg.Channels[0])

	tt := newUITester(t, mountCoverProbeChannelsPage(a), 900, 600)
	tt.Frame()
	drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
		return f.runCount(t) == 3
	})
	drainCoverProbeQuiet(t, f, tt, 150*time.Millisecond)

	// Expire ch1's failure cooldown inside previewMgr without a manual refresh
	// (modeling a 30s cooldown expiring while later channels finish).
	a.previewMgr.InvalidateThumbnails([]string{k1})
	for range 5 {
		a.publishUI(changeCatalogCards)
		tt.Frame()
	}
	drainCoverProbeQuiet(t, f, tt, 200*time.Millisecond)
	if got := f.runCount(t); got != 3 {
		t.Fatalf("expired-cooldown failed card restarted capture queue: runs = %d, want 3", got)
	}

	// Explicit manual refresh must still reset settled failed cards.
	a.forceChannelProbes(cfg, true, false)
	drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
		return f.runCount(t) >= 6
	})
}

// TestMountedCardCoverUpdatesAfterNetworkChange verifies Home, Favorites, and
// Global Search re-key both their probes and thumbnail render bindings when
// network settings (such as User-Agent) change: a red cover captured under the
// old key is replaced on screen by the green cover captured under the new key.
func TestMountedCardCoverUpdatesAfterNetworkChange(t *testing.T) {
	isRed := func(c color.RGBA) bool { return c.R > 200 && c.G < 60 && c.B < 60 }
	isGreen := func(c color.RGBA) bool { return c.G > 200 && c.R < 60 && c.B < 60 }

	surfaces := []struct {
		name  string
		setup func(a *app, cfg *model.Config, ch model.Channel) func()
	}{
		{
			name: "home",
			setup: func(a *app, _ *model.Config, _ model.Channel) func() {
				a.activeTab = "home"
				return mountCoverProbeChannelsPage(a)
			},
		},
		{
			name: "favorites",
			setup: func(a *app, cfg *model.Config, ch model.Channel) func() {
				a.activeTab = "favorites"
				_ = a.toggleFavoriteFromConfig(cfg, ch)
				return a.mountWindowUI(windowMain, func(w *windowSignals) {
					applyAPTVTheme(w, false)
					a.mountFavoritesPage(w)
				})
			},
		},
		{
			name: "search",
			setup: func(a *app, _ *model.Config, _ model.Channel) func() {
				a.activeTab = "search"
				a.globalSearchQuery = "Color"
				return a.mountWindowUI(windowMain, func(w *windowSignals) {
					applyAPTVTheme(w, false)
					a.mountSearchPage(w)
				})
			},
		},
	}

	for _, tc := range surfaces {
		t.Run(tc.name, func(t *testing.T) {
			ch := model.Channel{model.KeyName: "Color Card", model.KeyURL: "http://example.test/color.ts"}
			f := newCoverProbeFixture(t, coverProbeFixtureOptions{}, ch)
			a, cfg := f.app, f.cfg

			// First capture produces solid RED.
			writeSolidJPEG(t, filepath.Join(f.dir, "frame.jpg"), color.RGBA{R: 240, G: 20, B: 20, A: 255})
			mount := tc.setup(a, cfg, cfg.Channels[0])
			var probeCfg *model.Config
			probeCh := cfg.Channels[0]
			if tc.name != "favorites" {
				probeCfg = cfg
			} else {
				probeCh = a.favorites[0].Channel
			}
			oldKey := a.channelProbeCacheKey(probeCfg, probeCh)

			tt := newUITester(t, mount, 1200, 800)
			tt.Frame()
			drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
				if _, ok := a.previewMgr.GetMemoryThumbnail(oldKey); !ok {
					return false
				}
				return countImageColorPixels(tt.Image(), isRed) > 0
			})

			// Next capture produces solid GREEN under the new User-Agent key.
			writeSolidJPEG(t, filepath.Join(f.dir, "frame.jpg"), color.RGBA{R: 20, G: 230, B: 30, A: 255})
			a.settings.customUserAgent = "UpdatedAgent/2.0"
			newKey := a.channelProbeCacheKey(probeCfg, probeCh)
			if newKey == oldKey {
				t.Fatal("User-Agent change did not move probe key")
			}
			a.publishUI(changeSettings | changeCatalog)
			drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
				if _, ok := a.previewMgr.GetMemoryThumbnail(newKey); !ok {
					return false
				}
				return countImageColorPixels(tt.Image(), isGreen) > 0
			})
			img := tt.Image()
			if greens := countImageColorPixels(img, isGreen); greens == 0 {
				t.Fatalf("%s still rendered old cover after network change (reds=%d, greens=%d)",
					tc.name, countImageColorPixels(img, isRed), greens)
			}
			if reds := countImageColorPixels(img, isRed); reds != 0 {
				t.Fatalf("%s kept %d stale red pixels after network change", tc.name, reds)
			}
		})
	}
}

// TestPlaybackWakeTimerCancelsOnHideAndDisable ensures the playback wake timer
// cancels immediately when the window hides or when both preview and delay
// display are disabled, leaving zero pending timers.
func TestPlaybackWakeTimerCancelsOnHideAndDisable(t *testing.T) {
	live := model.Channel{model.KeyName: "Timer", model.KeyURL: "http://example.test/timer.ts"}
	f := newCoverProbeFixture(t, coverProbeFixtureOptions{}, live)
	a := f.app
	a.player.sessionActive, a.player.playing = true, true
	hiddenGate := a.registerWindowNativeHidden(windowMain, false)
	t.Cleanup(func() { a.clearWindowNativeHidden(windowMain, hiddenGate) })

	tt := newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.mountChannelsPage(w)
	}), 900, 600)
	tt.Frame()
	if got := tt.Timers(); got != 1 {
		t.Fatalf("active playback timers = %d, want 1", got)
	}

	// Hide main window -> timer must cancel immediately.
	hiddenGate.Set(true)
	tt.Frame()
	if got := tt.Timers(); got != 0 {
		t.Fatalf("timers while main window hidden = %d, want 0", got)
	}

	// Show main window again -> timer must re-arm.
	hiddenGate.Set(false)
	tt.Frame()
	if got := tt.Timers(); got != 1 {
		t.Fatalf("timers after window shown = %d, want 1", got)
	}

	// Disable both preview and delay -> timer must cancel immediately.
	a.settings.showPreview = false
	a.settings.showDelay = false
	a.publishUI(changeSettings)
	tt.Frame()
	if got := tt.Timers(); got != 0 {
		t.Fatalf("timers with preview and delay disabled = %d, want 0", got)
	}
}

// TestFavoritesRespectOwningLocalConfigDisplayPolicy guarantees Favorites honors
// NoPreview and HideDelay on the owning local config, launching neither FFmpeg
// nor latency HTTP requests.
func TestFavoritesRespectOwningLocalConfigDisplayPolicy(t *testing.T) {
	var latRequests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&latRequests, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ch := model.Channel{model.KeyName: "Private Local", model.KeyURL: srv.URL + "/stream.ts"}
	f := newCoverProbeFixture(t, coverProbeFixtureOptions{showDelay: true}, ch)
	a, cfg := f.app, f.cfg
	a.httpClient = srv.Client()
	cfg.Type = model.ConfigTypeLocal
	cfg.NoPreview = true
	cfg.HideDelay = true
	if err := a.toggleFavoriteFromConfig(cfg, cfg.Channels[0]); err != nil {
		t.Fatalf("toggleFavoriteFromConfig: %v", err)
	}
	a.activeTab = "favorites"

	tt := newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.mountFavoritesPage(w)
	}), 900, 600)
	tt.Frame()
	drainCoverProbeQuiet(t, f, tt, 250*time.Millisecond)
	if got := f.runCount(t); got != 0 {
		t.Fatalf("Favorites launched %d FFmpeg captures despite local config NoPreview=true, want 0", got)
	}
	if got := atomic.LoadInt32(&latRequests); got != 0 {
		t.Fatalf("Favorites made %d latency requests despite local config HideDelay=true, want 0", got)
	}
}

// newRecentPlayGuardTestApp builds a minimal app with a real in-memory store and
// an installed dispatcher, so recordRecentlyPlayed takes the queued async-write
// path these guards cover.
func newRecentPlayGuardTestApp(t *testing.T, channels ...model.Channel) (*app, *model.Config) {
	t.Helper()
	cfg := &model.Config{ID: "recent-guard", Channels: channels}
	cfg.NormalizeDefaults()
	a := &app{
		activeTab:      "home",
		activeConfigID: cfg.ID,
		configs:        []*model.Config{cfg},
		settings:       defaultUISettings(),
		store:          openMemoryStore(t),
	}
	a.settings.language = "简体中文"
	a.dispatchFn = func(fn func()) { fn() }
	t.Cleanup(func() {
		// Drain the async writer before the memory store closes under it.
		a.flushPendingRecentlyPlayed()
	})
	return a, cfg
}

// takeQueuedRecentWrite returns the writer and the visit it queued, as the
// drain goroutine takes them. A Clear/Delete landing after this point is the
// exact ordering the writer guard must refuse to write back. It returns a nil
// item when the coalescing timer already drained the visit.
func takeQueuedRecentWrite(a *app) (*recentPlayPersistWriter, *recentPlayWriteItem) {
	recentPlayPersistMu.Lock()
	defer recentPlayPersistMu.Unlock()
	writer := recentPlayPersistWriters[a]
	if writer == nil || writer.pending == nil {
		return writer, nil
	}
	return writer, writer.pending
}

// queueRecentWriteBeforeDrain records a visit and catches it while it is still
// queued. If the writer won the race and drained it, recording again queues a
// fresh visit to hold.
func queueRecentWriteBeforeDrain(t *testing.T, a *app, cfgID string, ch model.Channel) (*recentPlayPersistWriter, *recentPlayWriteItem) {
	t.Helper()
	a.recordRecentlyPlayed(cfgID, ch)
	writer, queued := takeQueuedRecentWrite(a)
	for attempt := 0; queued == nil && attempt < 3; attempt++ {
		a.recordRecentlyPlayed(cfgID, ch)
		writer, queued = takeQueuedRecentWrite(a)
	}
	if queued == nil {
		t.Fatal("could not catch the queued visit before the writer drained it")
	}
	return writer, queued
}

func recentPlayKeys(recs []model.RecentlyPlay) []string {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Key)
	}
	return out
}

// TestRecentPlayClearDropsQueuedWrite covers E-08: a visit queued for the async
// recently-played writer must not be re-inserted after Clear history already
// emptied SQLite, while a later re-visit of the same channel still persists.
func TestRecentPlayClearDropsQueuedWrite(t *testing.T) {
	ch := model.Channel{model.KeyName: "History Clear", model.KeyURL: "http://example.test/history-clear.ts"}
	a, cfg := newRecentPlayGuardTestApp(t, ch)

	a.recordRecentlyPlayed(cfg.ID, ch)
	if len(a.recentPlayed) != 1 {
		t.Fatalf("in-memory recents = %d, want 1", len(a.recentPlayed))
	}
	key := a.recentPlayed[0].Key
	writer, queued := queueRecentWriteBeforeDrain(t, a, cfg.ID, ch)

	a.clearRecentlyPlayed()
	if len(a.recentPlayed) != 0 {
		t.Fatalf("clear left %d in-memory recents", len(a.recentPlayed))
	}
	// The race itself: the writer already holds this visit when the clear lands.
	a.persistRecentPlayWrite(writer, queued)
	if recs, err := a.store.ListRecentlyPlayed(10); err != nil || len(recs) != 0 {
		t.Fatalf("in-flight visit resurrected %d cleared rows (%v): %v", len(recs), recentPlayKeys(recs), err)
	}

	// The prescribed ordering end to end: record, clear, then flush the writer.
	a.recordRecentlyPlayed(cfg.ID, ch)
	a.clearRecentlyPlayed()
	a.flushPendingRecentlyPlayed()
	recs, err := a.store.ListRecentlyPlayed(10)
	if err != nil {
		t.Fatalf("ListRecentlyPlayed: %v", err)
	}
	if len(recs) != 0 {
		t.Fatalf("queued write restored %d cleared rows: %v", len(recs), recentPlayKeys(recs))
	}

	// A visit after the clear is new history and must persist normally.
	a.recordRecentlyPlayed(cfg.ID, ch)
	a.flushPendingRecentlyPlayed()
	recs, err = a.store.ListRecentlyPlayed(10)
	if err != nil {
		t.Fatalf("ListRecentlyPlayed: %v", err)
	}
	if len(recs) != 1 || recs[0].Key != key {
		t.Fatalf("re-visit after clear persisted %v, want the cleared key %q", recentPlayKeys(recs), key)
	}
}

// TestRecentPlayDeleteDropsQueuedWrite covers E-08 for a single entry: deleting
// a recently-played row while its visit is still queued must keep it deleted,
// while re-visiting the same channel after the delete persists again.
func TestRecentPlayDeleteDropsQueuedWrite(t *testing.T) {
	ch := model.Channel{model.KeyName: "History Delete", model.KeyURL: "http://example.test/history-delete.ts"}
	a, cfg := newRecentPlayGuardTestApp(t, ch)

	a.recordRecentlyPlayed(cfg.ID, ch)
	if len(a.recentPlayed) != 1 {
		t.Fatalf("in-memory recents = %d, want 1", len(a.recentPlayed))
	}
	key := a.recentPlayed[0].Key
	writer, queued := queueRecentWriteBeforeDrain(t, a, cfg.ID, ch)

	if err := a.deleteRecentlyPlayedItem(key); err != nil {
		t.Fatalf("deleteRecentlyPlayedItem: %v", err)
	}
	if len(a.recentPlayed) != 0 {
		t.Fatalf("delete left %d in-memory recents", len(a.recentPlayed))
	}
	// The race itself: the writer already holds this visit when the delete lands.
	a.persistRecentPlayWrite(writer, queued)
	if recs, err := a.store.ListRecentlyPlayed(10); err != nil || len(recs) != 0 {
		t.Fatalf("in-flight visit resurrected a deleted row (%v): %v", recentPlayKeys(recs), err)
	}

	// The prescribed ordering end to end: record, delete, then flush the writer.
	a.recordRecentlyPlayed(cfg.ID, ch)
	if err := a.deleteRecentlyPlayedItem(key); err != nil {
		t.Fatalf("deleteRecentlyPlayedItem: %v", err)
	}
	a.flushPendingRecentlyPlayed()
	recs, err := a.store.ListRecentlyPlayed(10)
	if err != nil {
		t.Fatalf("ListRecentlyPlayed: %v", err)
	}
	if len(recs) != 0 {
		t.Fatalf("queued write restored %d deleted rows: %v", len(recs), recentPlayKeys(recs))
	}

	// Re-visiting the same channel after the delete persists cleanly.
	a.recordRecentlyPlayed(cfg.ID, ch)
	a.flushPendingRecentlyPlayed()
	recs, err = a.store.ListRecentlyPlayed(10)
	if err != nil {
		t.Fatalf("ListRecentlyPlayed: %v", err)
	}
	if len(recs) != 1 || recs[0].Key != key {
		t.Fatalf("re-visit after delete persisted %v, want the deleted key %q", recentPlayKeys(recs), key)
	}
}

// TestPreviewClearCacheReprobesSettledLatencyBadge covers the Clear Preview
// Cache latency gap: a mounted card whose latency probe already settled must
// reset through ClearRev and probe again, not keep a badge whose cache entry
// ClearCache just dropped.
func TestPreviewClearCacheReprobesSettledLatencyBadge(t *testing.T) {
	var latRequests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&latRequests, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	live := model.Channel{model.KeyName: "Latency Clear", model.KeyURL: srv.URL + "/live.ts"}
	f := newCoverProbeFixture(t, coverProbeFixtureOptions{showDelay: true}, live)
	a, cfg := f.app, f.cfg
	a.httpClient = srv.Client()
	key := f.key(cfg.Channels[0])

	tt := newUITester(t, mountCoverProbeChannelsPage(a), 900, 600)
	tt.Frame()
	drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
		_, cached := a.previewMgr.GetLatency(key)
		return cached
	})

	revBefore := a.previewMgr.ClearRev()
	before := atomic.LoadInt32(&latRequests)
	if err := a.previewMgr.ClearCache(); err != nil {
		t.Fatalf("ClearCache: %v", err)
	}
	if got := a.previewMgr.ClearRev(); got <= revBefore {
		t.Fatalf("ClearRev = %d after ClearCache, want > %d", got, revBefore)
	}
	if _, cached := a.previewMgr.GetLatency(key); cached {
		t.Fatal("ClearCache left the settled latency entry cached")
	}

	// The settings action wakes mounted cards after the clear; the card must
	// treat the ClearRev bump as a reset and probe latency again.
	a.publishUI(changeCatalogCards)
	drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
		return atomic.LoadInt32(&latRequests) > before
	})
}

// TestSearchStripScrollKeepsMountedCardFocus covers the global search strip's
// virtualization: scrolling it horizontally must keep the rows that survive the
// window shift mounted, so their thumbnail, probe watchers and keyboard focus
// stay intact instead of the whole strip being remounted.
func TestSearchStripScrollKeepsMountedCardFocus(t *testing.T) {
	channels := make([]model.Channel, 0, 24)
	for i := 1; i <= 24; i++ {
		channels = append(channels, model.Channel{
			model.KeyName: fmt.Sprintf("Strip %02d", i),
			model.KeyURL:  fmt.Sprintf("http://example.test/strip-%02d.ts", i),
		})
	}
	f := newCoverProbeFixture(t, coverProbeFixtureOptions{}, channels...)
	a := f.app
	a.activeTab = "search"
	a.globalSearchQuery = "Strip"

	tt := newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.mountSearchPage(w)
	}), 1100, 800)
	tt.Frame()
	drainCoverProbeQuiet(t, f, tt, 150*time.Millisecond)

	strip := a.pagesExtra().searchStrips[f.cfg.ID]
	if strip == nil {
		t.Fatal("search strip scroll state was not registered")
	}
	if strip.X() != 0 {
		t.Fatalf("search strip starts at x = %v, want 0", strip.X())
	}
	if _, ok := tt.Find("播放 Strip 01"); !ok {
		t.Fatal("first search strip card is not mounted")
	}

	// Tab to a card inside the initial window so the keyed row and its focus
	// are both live when the strip scrolls.
	const focusLabel = "播放 Strip 05"
	for i := 0; i < 200; i++ {
		if info, ok := tt.AccessNamed(focusLabel); ok && info.Focused {
			break
		}
		tt.Key(0, ui.KeyTab)
	}
	if info, ok := tt.AccessNamed(focusLabel); !ok || !info.Focused {
		t.Fatal("Tab never focused a search strip card")
	}

	beforeMade := tt.Stats().Made
	strip.ScrollTo(3*206, 0)
	// The scroll state is applied at the end of a frame, and the window
	// bindings it feeds settle on the next one.
	tt.Frame()
	tt.Frame()
	madeNodes := tt.Stats().Made - beforeMade

	if info, ok := tt.AccessNamed(focusLabel); !ok || !info.Focused {
		t.Fatal("scrolling the strip dropped the focused card")
	}
	if _, ok := tt.Find("播放 Strip 05"); !ok {
		t.Fatal("a card that survived the scroll step was unmounted")
	}
	if _, ok := tt.Find("播放 Strip 01"); ok {
		t.Fatal("a card scrolled out of the window stayed mounted")
	}
	if madeNodes > 400 {
		t.Fatalf("scrolling the strip made %d nodes, want only the entering cards (the strip was rebuilt)", madeNodes)
	}
}

// TestCopyChannelTextReportsClipboardOutcome covers the channel/config copy
// actions: success is only reported once the clipboard accepted the text, and a
// refused write reports failure instead of claiming a copy that did not happen.
func TestCopyChannelTextReportsClipboardOutcome(t *testing.T) {
	a := &app{settings: defaultUISettings()}
	a.settings.language = "简体中文"
	link := "http://example.test/copy.ts"
	view := a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		ui.Column().Children(func() {
			action.Button("拷贝", action.ButtonProps{}).OnClick(func() {
				a.copyChannelText(link, "已拷贝频道链接")
			})
			action.Button("拷贝空", action.ButtonProps{}).OnClick(func() {
				a.copyChannelText("  ", "已拷贝频道链接")
			})
		})
	})
	tt := newUITester(t, view, 480, 240)
	tt.Frame()

	tt.SetClipboard("")
	a.pendingToasts = nil
	if err := tt.Click("拷贝"); err != nil {
		t.Fatalf("click 拷贝: %v", err)
	}
	tt.Frame()
	if got := tt.Clipboard(); got != link {
		t.Fatalf("clipboard = %q, want %q", got, link)
	}
	if len(a.pendingToasts) != 1 || a.pendingToasts[0].Title != "已拷贝频道链接" {
		t.Fatalf("success notice = %+v, want 已拷贝频道链接", a.pendingToasts)
	}

	// A refused write must report failure and leave the clipboard untouched.
	tt.FailClipboard(errors.New("clipboard denied"))
	a.pendingToasts = nil
	if err := tt.Click("拷贝"); err != nil {
		t.Fatalf("click 拷贝 with refused clipboard: %v", err)
	}
	tt.Frame()
	if got := tt.Clipboard(); got != link {
		t.Fatalf("refused write changed clipboard to %q", got)
	}
	if len(a.pendingToasts) != 1 || a.pendingToasts[0].Type != "error" {
		t.Fatalf("refused write notices = %+v, want one error notice", a.pendingToasts)
	}
	tt.FailClipboard(nil)

	// Empty text fails before touching the platform clipboard.
	a.pendingToasts = nil
	if err := tt.Click("拷贝空"); err != nil {
		t.Fatalf("click 拷贝空: %v", err)
	}
	tt.Frame()
	if len(a.pendingToasts) != 1 || a.pendingToasts[0].Type != "error" {
		t.Fatalf("empty copy notices = %+v, want one error notice", a.pendingToasts)
	}
}

// TestGridKeyboardNavigationAfterCardClick covers the GridView keyboard path:
// a click on a card leaves the keyboard focus inside the grid, so the arrow
// keys keep moving the selection and Enter activates the chosen card (a batch
// toggle here, so activation is observed without opening a player).
func TestGridKeyboardNavigationAfterCardClick(t *testing.T) {
	channels := []model.Channel{
		{model.KeyName: "Keyboard 01", model.KeyURL: "http://example.test/kb1.ts"},
		{model.KeyName: "Keyboard 02", model.KeyURL: "http://example.test/kb2.ts"},
		{model.KeyName: "Keyboard 03", model.KeyURL: "http://example.test/kb3.ts"},
		{model.KeyName: "Keyboard 04", model.KeyURL: "http://example.test/kb4.ts"},
	}
	a, cfg := newPreviewRefreshTestApp(t, channels...)
	a.batchSelectMode = true
	tt := newUITester(t, mountCoverProbeChannelsPage(a), 1200, 800)
	tt.Frame()

	// Batch mode makes the card's own click toggle the batch set instead of
	// opening a player, while the grid stays the keyboard owner of the press.
	if err := tt.Click("播放 Keyboard 02"); err != nil {
		t.Fatalf("click channel card: %v", err)
	}
	if !a.batchSelected[cfg.Channels[1].EntryID()] {
		t.Fatalf("clicking a card did not reach it, batch = %v", a.batchSelected)
	}

	// The click left no selection cursor, so the first arrow picks the first
	// card and each next step moves along the row: 0, then 1 (the clicked card),
	// then 2. The grid keeps the batch set on the chosen card as it moves.
	tt.Key(0, ui.KeyRight)
	if got, want := a.homeSelectedID, cfg.Channels[0].EntryID(); got != want {
		t.Fatalf("first Right selected %q, want %q", got, want)
	}
	tt.Key(0, ui.KeyRight)
	if got, want := a.homeSelectedID, cfg.Channels[1].EntryID(); got != want {
		t.Fatalf("second Right selected %q, want %q", got, want)
	}
	tt.Key(0, ui.KeyRight)
	if got, want := a.homeSelectedID, cfg.Channels[2].EntryID(); got != want {
		t.Fatalf("third Right selected %q, want %q", got, want)
	}
	third := cfg.Channels[2].EntryID()
	if !a.batchSelected[third] {
		t.Fatalf("arrows did not carry the batch set to the chosen card, batch = %v", a.batchSelected)
	}
	tt.Key(0, ui.KeyEnter)
	if a.batchSelected[third] {
		t.Fatalf("Enter did not activate the grid's chosen card, batch = %v", a.batchSelected)
	}
	tt.Key(0, ui.KeyEnter)
	if !a.batchSelected[third] {
		t.Fatalf("a second Enter did not toggle the chosen card back, batch = %v", a.batchSelected)
	}
}

// latencySlotCount mirrors the preview manager's maxLatencyConcurrency (16),
// which bounds concurrent latency probes.
const latencySlotCount = 16

// saturatedLatencyTransport holds every latency probe that reaches it until
// release closes. It ignores context cancellation the way a canceled probe keeps
// its slot until its goroutine unwinds, which is the window this test needs.
type saturatedLatencyTransport struct {
	started chan struct{}
	release chan struct{}
}

func (tr *saturatedLatencyTransport) RoundTrip(*http.Request) (*http.Response, error) {
	tr.started <- struct{}{}
	<-tr.release
	return nil, errors.New("gated latency probe released")
}

// TestPreviewClearCacheWakesLatencyRetryWhenSlotsFull covers the slot-saturated
// Clear Preview Cache gap: with every latency slot held, a mounted row's retry
// is dropped for lack of a slot, and the canceled probes that hold the slots
// then release them without reporting completion. The manager must wake the
// mounted rows when a slot frees, or the latency badge stays blank until an
// unrelated network, settings or key change.
func TestPreviewClearCacheWakesLatencyRetryWhenSlotsFull(t *testing.T) {
	for _, style := range []string{"宫格", "简洁"} {
		t.Run(style, func(t *testing.T) {
			var latRequests int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&latRequests, 1)
				// A non-HTML body: the probe only counts a stream reachable when
				// sampling it does not fail or look like an HTML error page.
				_, _ = w.Write([]byte("ok"))
			}))
			defer srv.Close()

			live := model.Channel{model.KeyName: "Slot Saturated", model.KeyURL: srv.URL + "/live.ts"}
			f := newCoverProbeFixture(t, coverProbeFixtureOptions{showDelay: true, listStyle: style}, live)
			a, cfg := f.app, f.cfg
			a.httpClient = srv.Client()
			key := f.key(cfg.Channels[0])

			// Fill every latency slot, and keep the probes blocked across
			// ClearCache: they stand in for probes canceled but not yet unwound.
			gate := &saturatedLatencyTransport{
				started: make(chan struct{}, latencySlotCount),
				release: make(chan struct{}),
			}
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(gate.release) }) }
			t.Cleanup(release)
			blockerClient := &http.Client{Transport: gate}
			for i := 0; i < latencySlotCount; i++ {
				a.previewMgr.RequestLatency(a.baseContext(), blockerClient,
					fmt.Sprintf("slot-blocker-%02d", i), fmt.Sprintf("http://example.test/hold-%02d.ts", i), "", nil, nil)
			}
			for i := 0; i < latencySlotCount; i++ {
				select {
				case <-gate.started:
				case <-time.After(5 * time.Second):
					t.Fatalf("latency blocker %d never started; less than %d slots are occupied", i, latencySlotCount)
				}
			}

			tt := newUITester(t, mountCoverProbeChannelsPage(a), 900, 600)
			tt.Frame()
			drainCoverProbeQuiet(t, f, tt, 100*time.Millisecond)
			if got := atomic.LoadInt32(&latRequests); got != 0 {
				t.Fatalf("mounted row probed latency through a full slot set: %d requests", got)
			}

			if err := a.previewMgr.ClearCache(); err != nil {
				t.Fatalf("ClearCache: %v", err)
			}
			// The clear republishes the cards while the canceled probes still hold
			// their slots: this retry is the one dropped for saturation.
			a.publishUI(changeCatalogCards)
			tt.Frame()
			drainCoverProbeQuiet(t, f, tt, 100*time.Millisecond)
			if _, cached := a.previewMgr.GetLatency(key); cached {
				t.Fatal("row latency was cached while every slot was still held")
			}
			if got := atomic.LoadInt32(&latRequests); got != 0 {
				t.Fatalf("row reached the stream while every slot was held: %d requests", got)
			}

			// Free the canceled probes with no further publish: their exit alone
			// must wake the dropped row and repopulate its latency badge.
			release()
			drainCoverProbeUntil(t, f, tt, 5*time.Second, func() bool {
				_, cached := a.previewMgr.GetLatency(key)
				return cached
			})
			tt.Frame()
			if _, _, hasLat := a.channelLatencyTagPropsKeyed(cfg, cfg.Channels[0], key); !hasLat {
				t.Fatal("latency badge stayed blank after the freed-slot wake")
			}
		})
	}
}

// TestBatchModeEscapeExitsOnFirstPressOverLongChannelTitle covers the batch
// keyboard path: hovering a card title long enough for its old truncated-title
// tooltip to show must not make the first Escape dismiss that tooltip instead of
// leaving batch mode, so channel titles carry no truncation tooltip.
func TestBatchModeEscapeExitsOnFirstPressOverLongChannelTitle(t *testing.T) {
	const name = "这是一个特别特别长的频道名称用于验证悬停标题提示不会吞掉批量模式第一次按下的退出键"
	ch := model.Channel{model.KeyName: name, model.KeyURL: "http://example.test/long-title.ts"}
	a, _ := newPreviewRefreshTestApp(t, ch)
	a.batchSelectMode = true
	tt := newUITester(t, mountCoverProbeChannelsPage(a), 1200, 800)
	tt.Frame()
	if !a.batchSelectMode {
		t.Fatal("batch mode did not start")
	}

	// The grid cell carries the channel name, so point at the title text's own
	// box at the bottom of the cell instead of Hover(name), which would land on
	// the cell's center (the thumbnail).
	countName := func() int {
		n := 0
		for _, txt := range tt.Texts() {
			if txt == name {
				n++
			}
		}
		return n
	}
	before := countName()
	cell, ok := tt.Find(name)
	if !ok {
		t.Fatalf("card for %q is not mounted", name)
	}
	tt.MoveTo(ui.Point{X: cell.X + cell.W/2, Y: cell.Y + cell.H - 11})
	tt.Advance(800 * time.Millisecond)
	if got := countName(); got != before {
		t.Fatalf("the long title opened a tooltip (%d copies on hover, want %d); the first Escape would dismiss it", got, before)
	}

	tt.Key(0, ui.KeyEscape)
	if a.batchSelectMode {
		t.Fatal("the first Escape did not exit batch mode")
	}
}
