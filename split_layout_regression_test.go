package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
)

// The test window pins a 46-DIP title bar, so the split toolbar is exactly that
// tall and its divider adds one DIP: the surface starts at y=47. The surface's
// 8-DIP padding then puts the first tile at y=55, and the grid must reach the
// surface bottom minus the same padding.
const (
	splitLayoutTestWidth      = 1200
	splitLayoutTestHeight     = 720
	splitLayoutTestTitleBar   = 46
	splitLayoutTestSurfaceTop = splitLayoutTestTitleBar + 1
	splitLayoutTestPad        = 8
	splitLayoutTestGap        = 6
	splitRectEpsilon          = 0.51
)

// splitLayoutTestApp builds an app whose visible slots all hold a uniquely
// named channel, so each tile's accessibility label ("画面 N") resolves to the
// tile box itself rather than to a child text.
func splitLayoutTestApp(t *testing.T, mode string) (*app, *splitWindowState) {
	t.Helper()
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = mode
	a.settings.splitLayoutMode = mode
	for i := 0; i < splitLayoutSlotCount(mode); i++ {
		ch := splitNativeTestChannel(fmt.Sprintf("布局 %s %d", mode, i+1), i+1)
		s.slots[i] = splitSlot{
			channel:   &ch,
			title:     ch.Name(),
			streamURL: ch.URL(),
			routes:    []model.Channel{ch},
		}
	}
	s.activeSlot = 0
	return a, s
}

// splitLayoutTestFrame renders splitWindowView with the pinned title bar the
// surface-top constants rely on.
func splitLayoutTestFrame(t *testing.T, a *app) *ui.Tester {
	t.Helper()
	view := ui.NewTester(a.splitWindowView, splitLayoutTestWidth, splitLayoutTestHeight)
	view.SetTitleBar(ui.TitleBar{Height: splitLayoutTestTitleBar})
	view.Frame()
	return view
}

func splitLayoutTestTileRects(t *testing.T, view *ui.Tester, mode string) []ui.Rect {
	t.Helper()
	rects := make([]ui.Rect, 0, splitLayoutSlotCount(mode))
	for i := 0; i < splitLayoutSlotCount(mode); i++ {
		r, ok := view.Find(fmt.Sprintf("画面 %d", i+1))
		if !ok {
			t.Fatalf("%s: tile %d label missing (texts=%q)", mode, i+1, view.Texts())
		}
		rects = append(rects, r)
	}
	return rects
}

func splitLayoutTestOverlaps(a, b ui.Rect) bool {
	return a.X < b.X+b.W && b.X < a.X+a.W && a.Y < b.Y+b.H && b.Y < a.Y+a.H
}

func splitLayoutTestClose(a, b float32) bool {
	d := a - b
	return d <= splitRectEpsilon && d >= -splitRectEpsilon
}

// TestSplitLayoutFillsSurface is the regression for the split grid starting
// halfway down the window: every layout must mount its tiles inside sp-surface,
// beginning 8 DIPs under its top and ending 8 DIPs above its bottom. Before the
// fix, the four regular grids were siblings of an empty Grow(1) surface, so the
// first row started around the window's midpoint.
func TestSplitLayoutFillsSurface(t *testing.T) {
	surfaceTop := float32(splitLayoutTestSurfaceTop)
	surfaceBottom := float32(splitLayoutTestHeight)
	surfaceLeft := float32(0)
	surfaceRight := float32(splitLayoutTestWidth)
	wantFirstY := surfaceTop + splitLayoutTestPad

	for _, mode := range splitLayoutModes {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			a, _ := splitLayoutTestApp(t, mode)
			view := splitLayoutTestFrame(t, a)
			rects := splitLayoutTestTileRects(t, view, mode)

			first := rects[0]
			if !splitLayoutTestClose(first.Y, wantFirstY) {
				t.Fatalf("%s: first tile Y = %v, want %v (8 DIPs under the surface top; the grid must start right below the toolbar)",
					mode, first.Y, wantFirstY)
			}
			if !splitLayoutTestClose(first.X, surfaceLeft+splitLayoutTestPad) {
				t.Fatalf("%s: first tile X = %v, want %v", mode, first.X, surfaceLeft+splitLayoutTestPad)
			}

			var maxBottom, maxRight float32
			for i, r := range rects {
				if bottom := r.Y + r.H; bottom > maxBottom {
					maxBottom = bottom
				}
				if right := r.X + r.W; right > maxRight {
					maxRight = right
				}
				for j := i + 1; j < len(rects); j++ {
					if splitLayoutTestOverlaps(r, rects[j]) {
						t.Fatalf("%s: tiles %d and %d overlap: %+v vs %+v", mode, i+1, j+1, r, rects[j])
					}
				}
			}
			if !splitLayoutTestClose(maxBottom, surfaceBottom-splitLayoutTestPad) {
				t.Fatalf("%s: last row bottom = %v, want %v (8 DIPs above the surface bottom)",
					mode, maxBottom, surfaceBottom-splitLayoutTestPad)
			}
			if !splitLayoutTestClose(maxRight, surfaceRight-splitLayoutTestPad) {
				t.Fatalf("%s: last column right = %v, want %v", mode, maxRight, surfaceRight-splitLayoutTestPad)
			}

			switch mode {
			case splitLayoutMainSub:
				splitLayoutTestAssertMainSub(t, rects)
			case splitLayout2x1:
				splitLayoutTestAssertGrid(t, mode, rects, 2, 1)
			case splitLayout3x2:
				splitLayoutTestAssertGrid(t, mode, rects, 3, 2)
			case splitLayout3x3:
				splitLayoutTestAssertGrid(t, mode, rects, 3, 3)
			default:
				splitLayoutTestAssertGrid(t, mode, rects, 2, 2)
			}
		})
	}
}

// splitLayoutTestAssertGrid checks one rows x cols grid: every row has the same
// height, cells in a row share width and height, and neighbours are separated
// by the surface gap.
func splitLayoutTestAssertGrid(t *testing.T, mode string, rects []ui.Rect, cols, rows int) {
	t.Helper()
	if len(rects) != cols*rows {
		t.Fatalf("%s: %d tiles, want %d", mode, len(rects), cols*rows)
	}
	var rowHeight float32
	for row := 0; row < rows; row++ {
		base := rects[row*cols]
		for col := 0; col < cols; col++ {
			r := rects[row*cols+col]
			if !splitLayoutTestClose(r.Y, base.Y) || !splitLayoutTestClose(r.H, base.H) {
				t.Fatalf("%s: row %d cell %d = %+v, want Y=%v H=%v", mode, row, col, r, base.Y, base.H)
			}
			if !splitLayoutTestClose(r.W, base.W) {
				t.Fatalf("%s: row %d cell %d width = %v, want %v", mode, row, col, r.W, base.W)
			}
			if col > 0 {
				if gap := r.X - (rects[row*cols+col-1].X + rects[row*cols+col-1].W); !splitLayoutTestClose(gap, splitLayoutTestGap) {
					t.Fatalf("%s: row %d gap before cell %d = %v, want %v", mode, row, col, gap, splitLayoutTestGap)
				}
			}
		}
		if row == 0 {
			rowHeight = base.H
		} else if !splitLayoutTestClose(base.H, rowHeight) {
			t.Fatalf("%s: row %d height = %v, want %v like row 0", mode, row, base.H, rowHeight)
		}
		if row > 0 {
			prev := rects[(row-1)*cols]
			if gap := base.Y - (prev.Y + prev.H); !splitLayoutTestClose(gap, splitLayoutTestGap) {
				t.Fatalf("%s: row %d gap = %v, want %v", mode, row, gap, splitLayoutTestGap)
			}
		}
	}
}

// splitLayoutTestAssertMainSub checks the 1+3 shape: the main tile spans the
// whole right-column stack, and the three secondary tiles are equal-height
// siblings separated by the surface gap.
func splitLayoutTestAssertMainSub(t *testing.T, rects []ui.Rect) {
	t.Helper()
	main := rects[0]
	right := rects[1]
	if gap := right.X - (main.X + main.W); !splitLayoutTestClose(gap, splitLayoutTestGap) {
		t.Fatalf("%s: main/secondary gap = %v, want %v", splitLayoutMainSub, gap, splitLayoutTestGap)
	}
	if !splitLayoutTestClose(right.W, rects[2].W) || !splitLayoutTestClose(right.W, rects[3].W) {
		t.Fatalf("%s: secondary column widths differ: %v %v %v", splitLayoutMainSub, right.W, rects[2].W, rects[3].W)
	}
	if !splitLayoutTestClose(right.H, rects[2].H) || !splitLayoutTestClose(right.H, rects[3].H) {
		t.Fatalf("%s: secondary heights differ: %v %v %v", splitLayoutMainSub, right.H, rects[2].H, rects[3].H)
	}
	for i := 2; i < 4; i++ {
		prev := rects[i-1]
		if gap := rects[i].Y - (prev.Y + prev.H); !splitLayoutTestClose(gap, splitLayoutTestGap) {
			t.Fatalf("%s: secondary stack gap %d = %v, want %v", splitLayoutMainSub, i, gap, splitLayoutTestGap)
		}
	}
	if !splitLayoutTestClose(main.Y, right.Y) || !splitLayoutTestClose(main.Y+main.H, rects[3].Y+rects[3].H) {
		t.Fatalf("%s: main tile does not span the secondary stack: main %+v, secondary %+v", splitLayoutMainSub, main, rects[3])
	}
}

// TestSplitZoomPreservesSurfaceBounds checks that zooming one tile in or out
// keeps the picture on the full surface content box instead of shrinking it or
// leaving the empty surface slab visible.
func TestSplitZoomPreservesSurfaceBounds(t *testing.T) {
	a, s := splitLayoutTestApp(t, splitLayoutGrid)
	view := splitLayoutTestFrame(t, a)
	gridRects := splitLayoutTestTileRects(t, view, splitLayoutGrid)

	if !a.enterSplitZoom(s, 1) {
		t.Fatal("enterSplitZoom(1) failed")
	}
	view.Frame()
	zoomed, ok := view.Find("画面 2")
	if !ok {
		t.Fatalf("zoomed tile label missing (texts=%q)", view.Texts())
	}
	want := ui.Rect{
		X: splitLayoutTestPad,
		Y: splitLayoutTestSurfaceTop + splitLayoutTestPad,
		W: splitLayoutTestWidth - 2*splitLayoutTestPad,
		H: splitLayoutTestHeight - splitLayoutTestSurfaceTop - 2*splitLayoutTestPad,
	}
	if !splitLayoutTestClose(zoomed.X, want.X) || !splitLayoutTestClose(zoomed.Y, want.Y) ||
		!splitLayoutTestClose(zoomed.W, want.W) || !splitLayoutTestClose(zoomed.H, want.H) {
		t.Fatalf("zoomed tile = %+v, want full surface content box %+v", zoomed, want)
	}

	if !a.exitSplitZoom(s) {
		t.Fatal("exitSplitZoom reported no active zoom")
	}
	view.Frame()
	restored := splitLayoutTestTileRects(t, view, splitLayoutGrid)
	for i := range gridRects {
		if !splitLayoutTestClose(restored[i].X, gridRects[i].X) || !splitLayoutTestClose(restored[i].Y, gridRects[i].Y) ||
			!splitLayoutTestClose(restored[i].W, gridRects[i].W) || !splitLayoutTestClose(restored[i].H, gridRects[i].H) {
			t.Fatalf("tile %d after zoom-out = %+v, want pre-zoom %+v", i+1, restored[i], gridRects[i])
		}
	}
	var maxBottom float32
	for _, r := range restored {
		if bottom := r.Y + r.H; bottom > maxBottom {
			maxBottom = bottom
		}
	}
	if !splitLayoutTestClose(maxBottom, splitLayoutTestHeight-splitLayoutTestPad) {
		t.Fatalf("grid after zoom-out ends at %v, want %v", maxBottom, splitLayoutTestHeight-splitLayoutTestPad)
	}
}

func splitLayoutTestVideoPlayer(t *testing.T) *ui.VideoPlayer {
	t.Helper()
	vp, err := ui.NewVideoPlayer(&round58SplitDecoder{})
	if err != nil {
		t.Fatalf("ui.NewVideoPlayer: %v", err)
	}
	if vp.Duration() <= 0 {
		t.Fatalf("test decoder duration = %v, want positive", vp.Duration())
	}
	return vp
}

// TestSplitSlotFiniteLiveSlidingWindow covers the finiteness classification: a
// live channel whose engine reports a positive sliding-window duration must not
// be treated as a finite VOD file, while real VOD, local files and explicit
// media-mode VOD channels stay finite.
func TestSplitSlotFiniteLiveSlidingWindow(t *testing.T) {
	vp := splitLayoutTestVideoPlayer(t)
	liveURL := "http://example.test/live/chan.m3u8"
	newLiveChannel := func(url string) model.Channel {
		return model.Channel{model.KeyName: "直播", model.KeyURL: url}
	}

	tests := []struct {
		name   string
		slot   splitSlot
		finite bool
	}{
		{
			name: "live HLS sliding window via native engine",
			slot: splitSlot{
				channel:    splitChannelPtr(newLiveChannel(liveURL)),
				nativeSurf: newFakeNativePlayerSurface("test-native"),
				nativeSnap: player.BackendSnapshot{State: "playing", DurationSec: 120},
			},
			finite: false,
		},
		{
			name: "extensionless live IPTV URL via native engine",
			slot: splitSlot{
				channel:    splitChannelPtr(newLiveChannel("http://example.test/live/12345")),
				nativeSurf: newFakeNativePlayerSurface("test-native"),
				nativeSnap: player.BackendSnapshot{State: "playing", DurationSec: 120},
			},
			finite: false,
		},
		{
			name: "explicitly live channel with finite extension via native engine",
			slot: splitSlot{
				channel: splitChannelPtr(model.Channel{
					model.KeyName:      "直播",
					model.KeyURL:       "https://example.test/files/live.mp4",
					model.KeyMediaMode: "live",
				}),
				nativeSurf: newFakeNativePlayerSurface("test-native"),
				nativeSnap: player.BackendSnapshot{State: "playing", DurationSec: 120},
			},
			finite: false,
		},
		{
			name: "untyped HLS VOD via relay keeps decoder finite duration",
			slot: splitSlot{
				channel:   splitChannelPtr(newLiveChannel(liveURL)),
				vp:        vp,
				relaySess: &player.Session{RelayMode: "ffmpeg-hls"},
			},
			finite: true,
		},
		{
			name: "static DASH via relay keeps decoder finite duration",
			slot: splitSlot{
				channel:   splitChannelPtr(newLiveChannel("http://example.test/vod/stream.mpd")),
				vp:        vp,
				relaySess: &player.Session{RelayMode: "ffmpeg-hls"},
			},
			finite: true,
		},
		{
			name: "extensionless recording via relay keeps decoder finite duration",
			slot: splitSlot{
				channel:   splitChannelPtr(newLiveChannel("http://example.test/vod/12345")),
				vp:        vp,
				relaySess: &player.Session{RelayMode: "ffmpeg-hls"},
			},
			finite: true,
		},
		{
			name: "explicit VOD channel",
			slot: splitSlot{
				channel: splitChannelPtr(model.Channel{
					model.KeyName:      "点播",
					model.KeyURL:       liveURL,
					model.KeyMediaMode: "vod",
				}),
				vp:        vp,
				relaySess: &player.Session{RelayMode: "ffmpeg-hls"},
			},
			finite: true,
		},
		{
			name: "remote mp4 file via native engine",
			slot: splitSlot{
				channel:    splitChannelPtr(newLiveChannel("https://example.test/files/movie.mp4")),
				nativeSurf: newFakeNativePlayerSurface("test-native"),
				nativeSnap: player.BackendSnapshot{State: "playing", DurationSec: 120},
			},
			finite: true,
		},
		{
			name: "local file",
			slot: splitSlot{
				channel:   splitChannelPtr(newLiveChannel("/tmp/movies/movie.mp4")),
				vp:        vp,
				relaySess: &player.Session{RelayMode: "ffmpeg-hls"},
			},
			finite: true,
		},
		{
			name: "trusted local playlist",
			slot: splitSlot{
				channel:          splitChannelPtr(newLiveChannel("http://127.0.0.1:9/local.m3u8")),
				trustedLocalFile: true,
				vp:               vp,
				relaySess:        &player.Session{RelayMode: "ffmpeg-hls"},
			},
			finite: true,
		},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if got := splitSlotFinite(&tc.slot); got != tc.finite {
				t.Fatalf("splitSlotFinite() = %t, want %t (duration=%v)", got, tc.finite, vp.Duration())
			}
		})
	}
}

func splitChannelPtr(ch model.Channel) *model.Channel {
	return &ch
}

func TestSplitNativeOpenConfigLiveStreamFlag(t *testing.T) {
	a, s := splitLayoutTestApp(t, splitLayoutGrid)
	surf := newFakeNativePlayerSurface("split-live")

	liveCh := model.Channel{
		model.KeyName: "Live HLS",
		model.KeyURL:  "http://example.test/live/chan.m3u8",
	}
	s.slots[0].channel = splitChannelPtr(liveCh)
	if cfg := a.splitNativeOpenConfig(s, 0, surf, liveCh.URL(), player.StreamOptions{}); !cfg.LiveStream {
		t.Fatalf("live split slot LiveStream = false, want true")
	}

	vodCh := model.Channel{
		model.KeyName:      "VOD HLS",
		model.KeyURL:       "http://example.test/vod/movie.m3u8",
		model.KeyMediaMode: "vod",
	}
	s.slots[0].channel = splitChannelPtr(vodCh)
	if cfg := a.splitNativeOpenConfig(s, 0, surf, vodCh.URL(), player.StreamOptions{IsFinite: true}); cfg.LiveStream {
		t.Fatalf("VOD split slot LiveStream = true, want false")
	}
}

// TestSplitUntypedHLSVODStaysFiniteAndDoesNotReconnectAtEOF pins P1 #2: an
// untyped .m3u8 with #EXT-X-ENDLIST in split screen must open with
// LiveStream=false, preserve nativeHLSFinite after probe completion, and NOT
// route EOF to live recovery; meanwhile an untyped live .m3u8 opens with
// LiveStream=true and arms live health recovery at EOF.
func TestSplitUntypedHLSVODStaysFiniteAndDoesNotReconnectAtEOF(t *testing.T) {
	const vodHLS = "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n#EXT-X-ENDLIST\n"
	const liveHLS = "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n"

	var singleUseHits, flakyVODHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		switch r.URL.Path {
		case "/vod.m3u8":
			_, _ = io.WriteString(w, vodHLS)
		case "/single-use-vod.m3u8":
			if singleUseHits.Add(1) > 1 {
				w.WriteHeader(http.StatusGone)
				return
			}
			_, _ = io.WriteString(w, vodHLS)
		case "/flaky-vod.m3u8":
			if flakyVODHits.Add(1) == 1 {
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			_, _ = io.WriteString(w, vodHLS)
		default:
			_, _ = io.WriteString(w, liveHLS)
		}
	}))
	t.Cleanup(srv.Close)

	t.Run("untyped HLS VOD opens with LiveStream=false and stays ended at EOF", func(t *testing.T) {
		a := splitNativeTestApp(t)
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })

		s := a.splitState()
		ch := model.Channel{
			model.KeyName: "Untyped HLS VOD",
			model.KeyURL:  srv.URL + "/vod.m3u8",
		}
		ch.EnsureKey()
		s.slots[0].channel = splitChannelPtr(ch)
		s.slots[0].startID = 11

		opts := player.StreamOptions{URL: ch.URL(), HTTPClient: srv.Client(), DisableSystemProxy: true}
		if !a.openSplitNativeSlot(s, 0, ch.URL(), opts, true) {
			t.Fatal("openSplitNativeSlot() failed")
		}
		if fake.openReq.LiveStream {
			t.Fatalf("untyped HLS VOD opened with LiveStream=true, want false")
		}
		if s.slots[0].nativeHLS != nativeHLSFinite {
			t.Fatalf("slot.nativeHLS = %v, want nativeHLSFinite", s.slots[0].nativeHLS)
		}
		if !splitSlotFinite(&s.slots[0]) {
			t.Fatal("splitSlotFinite() = false for probe-confirmed HLS VOD, want true")
		}
		future := time.Now().Add(time.Hour)
		s.nextHealthCheck = future
		endedSnap := player.BackendSnapshot{
			State: "ended", PositionSec: 120, DurationSec: 120,
		}
		fake.snapshot = endedSnap
		a.applySplitNativeSnapshot(11, s.windowGen, fake, endedSnap)
		if s.nextHealthCheck.IsZero() {
			t.Fatal("HLS VOD EOF armed live recovery (nextHealthCheck reset to zero)")
		}
		if !splitSlotEnded(&s.slots[0]) {
			t.Fatal("HLS VOD tile did not stay ended")
		}
	})

	t.Run("single-use split playlist URL serves 200 to playback with one upstream GET", func(t *testing.T) {
		singleUseHits.Store(0)
		a := splitNativeTestApp(t)
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })

		s := a.splitState()
		ch := model.Channel{
			model.KeyName: "Single-Use Split VOD",
			model.KeyURL:  srv.URL + "/single-use-vod.m3u8",
		}
		ch.EnsureKey()
		s.slots[0].channel = splitChannelPtr(ch)
		s.slots[0].startID = 15

		opts := player.StreamOptions{URL: ch.URL(), HTTPClient: srv.Client(), DisableSystemProxy: true}
		if !a.openSplitNativeSlot(s, 0, ch.URL(), opts, true) {
			t.Fatal("openSplitNativeSlot() failed")
		}
		if fake.openReq.LiveStream {
			t.Fatal("single-use HLS VOD opened with LiveStream=true, want false")
		}
		resp, err := http.Get(fake.openReq.URL)
		if err != nil {
			t.Fatalf("split playback GET failed: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "#EXT-X-ENDLIST") {
			t.Fatalf("split playback GET = %d %q, want 200 #EXT-X-ENDLIST", resp.StatusCode, string(body))
		}
		if hits := singleUseHits.Load(); hits != 1 {
			t.Fatalf("single-use split upstream GET count = %d, want 1", hits)
		}
	})

	t.Run("untyped live HLS opens with LiveStream=true and arms recovery at EOF", func(t *testing.T) {
		a := splitNativeTestApp(t)
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })

		s := a.splitState()
		ch := model.Channel{
			model.KeyName: "Untyped Live HLS",
			model.KeyURL:  srv.URL + "/live.m3u8",
		}
		ch.EnsureKey()
		s.slots[0].channel = splitChannelPtr(ch)
		s.slots[0].startID = 12

		opts := player.StreamOptions{URL: ch.URL(), HTTPClient: srv.Client(), DisableSystemProxy: true}
		if !a.openSplitNativeSlot(s, 0, ch.URL(), opts, true) {
			t.Fatal("openSplitNativeSlot() failed")
		}
		if !fake.openReq.LiveStream {
			t.Fatalf("untyped live HLS opened with LiveStream=false, want true")
		}
		if s.slots[0].nativeHLS != nativeHLSLive {
			t.Fatalf("slot.nativeHLS = %v, want nativeHLSLive", s.slots[0].nativeHLS)
		}
		if splitSlotFinite(&s.slots[0]) {
			t.Fatal("splitSlotFinite() = true for live HLS, want false")
		}
		s.nextHealthCheck = time.Now().Add(time.Hour)
		endedSnap := player.BackendSnapshot{
			State: "ended", PositionSec: 60, DurationSec: 60,
		}
		fake.snapshot = endedSnap
		a.applySplitNativeSnapshot(12, s.windowGen, fake, endedSnap)
		if !s.nextHealthCheck.IsZero() {
			t.Fatal("live HLS EOF did not arm immediate live recovery")
		}
	})

	t.Run("inconclusive pre-open probe keeps split HLS VOD eligible for post-open finite verdict before EOF recovery", func(t *testing.T) {
		flakyVODHits.Store(0)
		a := splitNativeTestApp(t)
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })

		dispatched := make(chan func(), 8)
		a.dispatchMu.Lock()
		a.dispatchFn = func(fn func()) { dispatched <- fn }
		a.dispatchMu.Unlock()
		t.Cleanup(func() {
			a.dispatchMu.Lock()
			a.dispatchFn = nil
			a.dispatchMu.Unlock()
		})

		s := a.splitState()
		ch := model.Channel{
			model.KeyName: "Flaky Split VOD",
			model.KeyURL:  srv.URL + "/flaky-vod.m3u8",
		}
		ch.EnsureKey()
		s.slots[0].channel = splitChannelPtr(ch)
		s.slots[0].startID = 16

		opts := player.StreamOptions{URL: ch.URL(), HTTPClient: srv.Client(), DisableSystemProxy: true}
		if !a.openSplitNativeSlot(s, 0, ch.URL(), opts, true) {
			t.Fatal("openSplitNativeSlot() failed")
		}
		select {
		case fn := <-dispatched:
			fn()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for pre-open probe dispatch")
		}
		if !fake.opened || s.slots[0].nativeHLS != nativeHLSUnknown || s.slots[0].nativeHLSProbe == nil {
			t.Fatalf("after inconclusive pre-open probe: opened=%v nativeHLS=%v probe=%v", fake.opened, s.slots[0].nativeHLS, s.slots[0].nativeHLSProbe != nil)
		}
		future := time.Now().Add(time.Hour)
		s.nextHealthCheck = future
		endedSnap := player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120}
		fake.snapshot = endedSnap
		a.applySplitNativeSnapshot(16, s.windowGen, fake, endedSnap)
		if s.nextHealthCheck.IsZero() {
			t.Fatal("EOF armed live recovery before post-open probe settled")
		}
		select {
		case fn := <-dispatched:
			fn()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for post-open probe dispatch")
		}
		if s.slots[0].nativeHLS != nativeHLSFinite || !splitSlotFinite(&s.slots[0]) || !splitSlotEnded(&s.slots[0]) {
			t.Fatalf("after post-open finite retry: nativeHLS=%v finite=%v ended=%v", s.slots[0].nativeHLS, splitSlotFinite(&s.slots[0]), splitSlotEnded(&s.slots[0]))
		}
		if s.nextHealthCheck.IsZero() {
			t.Fatal("post-open finite verdict armed live recovery")
		}
	})

	t.Run("exiting zoom during async pre-open probe recomputes AutoPlay=true", func(t *testing.T) {
		a := splitNativeTestApp(t)
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })

		dispatched := make(chan func(), 8)
		a.dispatchMu.Lock()
		a.dispatchFn = func(fn func()) { dispatched <- fn }
		a.dispatchMu.Unlock()
		t.Cleanup(func() {
			a.dispatchMu.Lock()
			a.dispatchFn = nil
			a.dispatchMu.Unlock()
		})

		s := a.splitState()
		s.layoutMode = splitLayoutGrid
		s.zoomedSlot = 0
		s.pauseOthersOnZoom = true
		ch0 := model.Channel{model.KeyName: "Zoomed Tile", model.KeyURL: srv.URL + "/live.m3u8"}
		ch1 := model.Channel{model.KeyName: "Background Tile", model.KeyURL: srv.URL + "/vod.m3u8"}
		ch0.EnsureKey()
		ch1.EnsureKey()
		s.slots[0].channel = splitChannelPtr(ch0)
		s.slots[1].channel = splitChannelPtr(ch1)
		s.slots[1].startID = 17

		opts := player.StreamOptions{URL: ch1.URL(), HTTPClient: srv.Client(), DisableSystemProxy: true}
		if !a.openSplitNativeSlot(s, 1, ch1.URL(), opts, true) {
			t.Fatal("openSplitNativeSlot() failed")
		}
		if fake.opened {
			t.Fatal("expected async pre-open probe to defer Open")
		}
		// Exit zoom before the probe continuation runs.
		s.zoomedSlot = -1
		select {
		case fn := <-dispatched:
			fn()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for async pre-open probe dispatch")
		}
		if !fake.opened {
			t.Fatal("backend surface was not opened after probe dispatch")
		}
		if !fake.openReq.AutoPlay {
			t.Fatal("tile opened with stale AutoPlay=false after exiting zoom during startup")
		}
		if s.slots[1].zoomPaused {
			t.Fatal("tile stayed zoomPaused after exiting zoom during startup")
		}
	})

	t.Run("async dispatcher pre-open probe resolves HLS VOD before Open", func(t *testing.T) {
		a := splitNativeTestApp(t)
		a.relaySrv = player.NewRelayServer(false)
		defer a.relaySrv.Close()
		fake := newFakeNativePlayerSurface(backendKindLibmpv)
		installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return fake, nil })

		dispatched := make(chan func(), 4)
		a.dispatchMu.Lock()
		a.dispatchFn = func(fn func()) { dispatched <- fn }
		a.dispatchMu.Unlock()
		t.Cleanup(func() {
			a.dispatchMu.Lock()
			a.dispatchFn = nil
			a.dispatchMu.Unlock()
		})

		s := a.splitState()
		ch := model.Channel{
			model.KeyName: "Async Untyped HLS VOD",
			model.KeyURL:  srv.URL + "/vod.m3u8",
		}
		ch.EnsureKey()
		s.slots[0].channel = splitChannelPtr(ch)
		s.slots[0].startID = 14

		opts := player.StreamOptions{URL: ch.URL(), HTTPClient: srv.Client(), DisableSystemProxy: true}
		if !a.openSplitNativeSlot(s, 0, ch.URL(), opts, true) {
			t.Fatal("openSplitNativeSlot() failed")
		}
		if fake.opened {
			t.Fatal("async pre-open probe should defer Open until probe completes")
		}
		select {
		case fn := <-dispatched:
			fn()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for async pre-open probe dispatch")
		}
		if !fake.opened {
			t.Fatal("backend surface was not opened after probe dispatch")
		}
		if fake.openReq.LiveStream {
			t.Fatalf("async HLS VOD opened with LiveStream=true, want false")
		}
		if s.slots[0].nativeHLS != nativeHLSFinite || !splitSlotFinite(&s.slots[0]) {
			t.Fatalf("slot state after async probe: nativeHLS=%v finite=%v, want finite", s.slots[0].nativeHLS, splitSlotFinite(&s.slots[0]))
		}
	})

	t.Run("post-open finishSplitNativeHLSProbe preserves finite verdict", func(t *testing.T) {
		a := splitNativeTestApp(t)
		s := a.splitState()
		ch := model.Channel{
			model.KeyName: "Late Probed VOD",
			model.KeyURL:  "http://example.test/vod/late.m3u8",
		}
		ch.EnsureKey()
		s.slots[0].channel = splitChannelPtr(ch)
		s.slots[0].startID = 13
		s.slots[0].nativeSurf = newFakeNativePlayerSurface(backendKindLibmpv)
		s.slots[0].nativeHLS = nativeHLSChecking

		a.finishSplitNativeHLSProbe(13, s.windowGen, nativeHLSProbeFinite)
		if s.slots[0].nativeHLS != nativeHLSFinite {
			t.Fatalf("slot.nativeHLS = %v, want nativeHLSFinite", s.slots[0].nativeHLS)
		}
		if !splitSlotFinite(&s.slots[0]) {
			t.Fatal("splitSlotFinite() = false after finishSplitNativeHLSProbe(Finite), want true")
		}
	})

	t.Run("exiting split zoom does not restart ended VOD tile while post-open probe is pending", func(t *testing.T) {
		a := splitNativeTestApp(t)
		s := a.splitState()
		s.layoutMode = splitLayoutGrid
		s.zoomedSlot = 0
		s.pauseOthersOnZoom = true

		ch := model.Channel{
			model.KeyName: "Zoom Paused VOD",
			model.KeyURL:  srv.URL + "/vod.m3u8",
		}
		ch.EnsureKey()
		s.slots[1].channel = splitChannelPtr(ch)
		s.slots[1].startID = 19
		s.slots[1].zoomPaused = true
		s.slots[1].nativeSurf = newFakeNativePlayerSurface(backendKindLibmpv)
		s.slots[1].nativeSnap = player.BackendSnapshot{State: "ended", PositionSec: 120, DurationSec: 120}
		s.slots[1].nativeHLS = nativeHLSChecking

		// Exit zoom while the post-open probe is still in flight.
		s.zoomedSlot = -1
		a.resumeSplitZoomPausedSlots(s)
		if s.slots[1].startID != 19 {
			t.Fatalf("zoom exit restarted ended tile while post-open probe was pending (startID=%d, want 19)", s.slots[1].startID)
		}
		if s.slots[1].nativeHLS != nativeHLSChecking {
			t.Fatalf("zoom exit cleared pending nativeHLS state (%v)", s.slots[1].nativeHLS)
		}
		// Now the probe settles as finite VOD: tile stays ended without reconnect.
		a.finishSplitNativeHLSProbe(19, s.windowGen, nativeHLSProbeFinite)
		if s.slots[1].nativeHLS != nativeHLSFinite || !splitSlotFinite(&s.slots[1]) || !splitSlotEnded(&s.slots[1]) {
			t.Fatalf("after probe settled finite: nativeHLS=%v finite=%v ended=%v", s.slots[1].nativeHLS, splitSlotFinite(&s.slots[1]), splitSlotEnded(&s.slots[1]))
		}
	})
}
