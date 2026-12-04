package appleplayer

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/native"
)

// liveURL is the stream TestLiveStream opens. Huya's page redirects to an
// FLV over HTTP, which only KSPlayer's in-process FFmpeg decodes: AVPlayer
// cannot open FLV, so a passing run proves the FFmpeg engine works end to
// end without writing HLS segments to disk.
const liveURL = "https://baheyi.pages.dev/huya/159132"

// TestMain runs the app's event loop on the main goroutine, the way an app
// does, so tests may call the player: every method of Player runs on the
// main thread (see the //mygo:mainthread contract), and on macOS Go runs
// the test functions on their own goroutines, not the main one.
func TestMain(m *testing.M) {
	if runtime.GOOS != "darwin" {
		// NewPlayer returns errors.ErrUnsupported (or the load error) here.
		os.Exit(m.Run())
	}
	// No Dock icon or menu bar for a test binary.
	mygo.App.SetActivationPolicy(mygo.ActivationPolicyProhibited)
	done := make(chan int, 1)
	mygo.App.WhenReady(func() {
		go func() {
			code := m.Run()
			done <- code
			mygo.App.Quit()
		}()
	})
	if err := mygo.App.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "appleplayer: App.Run: %v\n", err)
		os.Exit(1)
	}
	select {
	case code := <-done:
		os.Exit(code)
	default:
		// The loop stopped before the tests finished.
		os.Exit(1)
	}
}

// TestNewPlayerLifecycle creates and drives a player with no stream: the
// constructor, the view, the snapshots, every setter and the subscription
// must work before Open, and closing must be final.
func TestNewPlayerLifecycle(t *testing.T) {
	p, err := NewPlayer()
	if runtime.GOOS != "darwin" {
		if err == nil {
			if p != nil {
				_ = p.Close()
			}
			t.Fatalf("NewPlayer on %s = %v, want an error: the player is macOS-only", runtime.GOOS, p)
		}
		if p != nil {
			t.Fatalf("NewPlayer on %s returned a player with the error %v", runtime.GOOS, err)
		}
		t.Logf("NewPlayer on %s: %v", runtime.GOOS, err)
		return
	}
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	defer func() {
		_ = p.Close()
	}()

	if v := p.NativeView(); v == 0 {
		t.Fatalf("NativeView = 0 for a new player")
	}

	snap := p.Snapshot()
	if snap.State != "idle" {
		t.Errorf("new player state = %q, want idle", snap.State)
	}
	if snap.ActiveEngine != "" {
		t.Errorf("new player activeEngine = %q, want empty before Open", snap.ActiveEngine)
	}
	if !snap.HardwareDecode {
		t.Errorf("new player hardwareDecode = false, want the default true")
	}

	// Setters before a stream configure it without a player to apply them to.
	p.SetVolume(0.5)
	p.SetMuted(true)
	p.SetRate(1.25)
	p.SetAspectMode(2)
	p.SetAudioDelayMs(120)
	p.SetQualityEnhance(true)
	p.SetFrameInterp(true)
	p.SelectAudioTrack(0)
	p.SelectSubtitleTrack(-1)
	p.Play()
	p.Pause()
	p.Seek(10)
	p.Stop()
	// Picture in Picture needs an attached, playable stream.
	if err := p.TogglePictureInPicture(); err == nil {
		t.Errorf("TogglePictureInPicture before Open = nil error, want one")
	}
	// An empty URL must fail without touching the engine.
	if err := p.Open(OpenRequest{URL: "   "}); err == nil {
		t.Errorf("Open with an empty URL = nil error, want one")
	} else if !strings.Contains(err.Error(), "invalid media URL") {
		t.Errorf("Open with an empty URL error = %q, want it to name the URL", err)
	}

	// A subscription delivers the snapshot Stop emits.
	var got atomic.Int64
	closer := p.OnUpdate(func(PlayerSnapshot) { got.Add(1) })
	if closer == nil {
		t.Fatalf("OnUpdate returned no closer")
	}
	p.Stop()
	waitFor(t, 3*time.Second, "an OnUpdate snapshot", func() bool { return got.Load() > 0 })
	t.Logf("OnUpdate delivered %d snapshot(s) before a stream", got.Load())
	if err := closer.Close(); err != nil {
		t.Fatalf("closing the subscription: %v", err)
	}
	// Give the main thread a beat to remove the listener, then confirm Stop
	// no longer reaches it.
	time.Sleep(200 * time.Millisecond)
	before := got.Load()
	p.Stop()
	time.Sleep(400 * time.Millisecond)
	if n := got.Load(); n != before {
		t.Errorf("OnUpdate delivered %d snapshot(s) after its closer", n-before)
	}

	// A second player is an independent object.
	p2, err := NewPlayer()
	if err != nil {
		t.Fatalf("second NewPlayer: %v", err)
	}
	if p2.NativeView() == 0 || p2.NativeView() == p.NativeView() {
		t.Errorf("second player view = %#x, want a new one, not %#x", p2.NativeView(), p.NativeView())
	}
	if err := p2.Close(); err != nil {
		t.Errorf("closing the second player: %v", err)
	}

	// Close is final: the view is gone, the proxy returns a zero snapshot and
	// closing again reports the closed object.
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if v := p.NativeView(); v != 0 {
		t.Errorf("NativeView after Close = %#x, want 0", v)
	}
	if snap := p.Snapshot(); snap.State != "" || snap.ActiveEngine != "" {
		t.Errorf("Snapshot after Close = %+v, want the zero value", snap)
	}
	if err := p.Close(); !errors.Is(err, native.ErrClosed) {
		t.Errorf("second Close = %v, want native.ErrClosed", err)
	}
	// Every method called after Close must fail closed (or be a safe no-op for
	// void setters) without reaching a freed native object or leaking callbacks.
	if err := p.Open(OpenRequest{URL: "https://example.invalid/stream.m3u8"}); !errors.Is(err, native.ErrClosed) {
		t.Errorf("Open after Close = %v, want native.ErrClosed", err)
	}
	if err := p.TogglePictureInPicture(); !errors.Is(err, native.ErrClosed) {
		t.Errorf("TogglePictureInPicture after Close = %v, want native.ErrClosed", err)
	}
	postCloseFired := make(chan PlayerSnapshot, 1)
	postCloseSub := p.OnUpdate(func(snap PlayerSnapshot) {
		select {
		case postCloseFired <- snap:
		default:
		}
	})
	if postCloseSub == nil {
		t.Errorf("OnUpdate after Close returned nil closer, want closed closer")
	}
	p.Play()
	p.Pause()
	p.Stop()
	p.Seek(1)
	p.SetVolume(0.5)
	p.SetMuted(false)
	p.SetRate(1)
	p.SetAspectMode(0)
	p.SetAudioDelayMs(0)
	p.SelectAudioTrack(0)
	p.SelectSubtitleTrack(-1)
	p.SetQualityEnhance(false)
	p.SetFrameInterp(false)
	p.SetChromeHidden(false)
	// Keep the returned subscription open through a bounded observation window
	// before unsubscribing, so any leaked registration or delayed async callback
	// cannot escape the assertion.
	select {
	case snap := <-postCloseFired:
		t.Errorf("OnUpdate callback registered after Close unexpectedly fired: %+v", snap)
	case <-time.After(400 * time.Millisecond):
	}
	if postCloseSub != nil {
		if err := postCloseSub.Close(); !errors.Is(err, native.ErrClosed) {
			t.Errorf("OnUpdate closer after Close = %v, want native.ErrClosed", err)
		}
	}
}

func TestSwitchWhileStreamOpening(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the player is macOS-only")
	}

	started := make(chan struct{}, 1)
	stalled, release := context.WithCancel(t.Context())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/stalled.ts" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		w.(http.Flusher).Flush()
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-stalled.Done():
		}
	}))
	defer server.Close()

	p, err := NewPlayer()
	if err != nil {
		release()
		t.Fatalf("NewPlayer: %v", err)
	}
	defer func() { _ = p.Close() }()
	defer release()

	req := OpenRequest{URL: server.URL + "/stalled.ts", Engine: "ksplayer", AutoPlay: true, SecondOpen: true}
	if err := p.Open(req); err != nil {
		t.Fatalf("open stalled stream: %v", err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("player did not request the stalled stream")
	}

	req.URL = server.URL + "/replacement.ts"
	opened := make(chan error, 1)
	go func() { opened <- p.Open(req) }()
	select {
	case err := <-opened:
		if err != nil {
			t.Fatalf("open replacement stream: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("opening the replacement blocked while the old input was stalled")
	}
}

func TestRotatedVideoSnapshotAfterFirstFrame(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the player is macOS-only")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required to generate the portrait fixture")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "landscape.mp4")
	portrait := filepath.Join(dir, "portrait.mp4")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, args := range [][]string{
		{"-f", "lavfi", "-i", "testsrc2=size=160x96:rate=25", "-t", "3", "-c:v", "mpeg4", source},
		{"-display_rotation", "90", "-i", source, "-c", "copy", portrait},
	} {
		if out, err := exec.CommandContext(ctx, ffmpeg, append([]string{"-hide_banner", "-loglevel", "error"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("generate portrait fixture: %v (%s)", err, out)
		}
	}
	player, err := NewPlayer()
	if err != nil {
		t.Fatal(err)
	}
	defer player.Close()
	if err := player.Open(OpenRequest{URL: portrait, Engine: "ksplayer", AutoPlay: true, Volume: 1}); err != nil {
		t.Fatal(err)
	}
	var snap PlayerSnapshot
	waitFor(t, 8*time.Second, "rotated video playback", func() bool {
		snap = player.Snapshot()
		return snap.State == "failed" || snap.PositionSec >= 0.5
	})
	if snap.State == "failed" || snap.Width != 96 || snap.Height != 160 {
		t.Fatalf("rotated snapshot = %dx%d at %.3fs, state %q, error %q", snap.Width, snap.Height, snap.PositionSec, snap.State, snap.Error)
	}
}

func TestMPEGTSVideoDynamicRange(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the player is macOS-only")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required to generate the HEVC fixture")
	}

	for _, tc := range []struct {
		name, wantRange             string
		primaries, matrix, transfer int
		hardwareDecode              bool
	}{
		{"reserved_BT2020_hardware", "HLG", 9, 9, 0, true},
		{"reserved_BT2020_software", "HLG", 9, 9, 0, false},
		{"explicit_PQ", "HDR10", 9, 9, 16, true},
		{"reserved_BT709", "SDR", 1, 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := fmt.Sprintf("hevc_metadata=colour_primaries=%d:matrix_coefficients=%d:transfer_characteristics=%d",
				tc.primaries, tc.matrix, tc.transfer)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error",
				"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=50", "-t", "3", "-an",
				"-pix_fmt", "yuv420p10le", "-c:v", "libx265", "-preset", "ultrafast",
				"-x265-params", "pools=1:frame-threads=1:keyint=12:log-level=error",
				"-bsf:v", filter, "-f", "mpegts", "pipe:1")
			stream, err := cmd.Output()
			if err != nil {
				var exit *exec.ExitError
				if errors.As(err, &exit) {
					if strings.Contains(string(exit.Stderr), "Unknown encoder 'libx265'") {
						t.Skip("ffmpeg lacks the libx265 fixture encoder")
					}
					t.Fatalf("generate HEVC fixture: %v (%s)", err, exit.Stderr)
				}
				t.Fatalf("generate HEVC fixture: %v", err)
			}

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = w.Write(stream)
			}))
			defer server.Close()

			p, err := NewPlayer()
			if err != nil {
				t.Fatalf("NewPlayer: %v", err)
			}
			defer func() { _ = p.Close() }()
			if err := p.Open(OpenRequest{
				URL: server.URL + "/stream.ts", Engine: "ksplayer", HardwareDecode: tc.hardwareDecode,
				AutoPlay: true, SecondOpen: true, Volume: 1,
			}); err != nil {
				t.Fatalf("Open: %v", err)
			}
			var snap PlayerSnapshot
			waitFor(t, 8*time.Second, "MPEG-TS playback", func() bool {
				snap = p.Snapshot()
				return snap.State == "failed" || (snap.Width > 0 && snap.PositionSec > 0)
			})
			if snap.State == "failed" || snap.DynamicRange != tc.wantRange {
				t.Fatalf("MPEG-TS playback = %q, dynamic range = %q, want %q (%s)",
					snap.State, snap.DynamicRange, tc.wantRange, snap.Error)
			}
		})
	}
}

// TestHTTP404ErrorOrdering verifies that neither engine emits an empty
// state="failed", error="", httpStatus=0 snapshot before delivering the real
// HTTP 404 failure from finish().
func TestHTTP404ErrorOrdering(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the player is macOS-only")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "stream missing", http.StatusNotFound)
	}))
	defer server.Close()

	for _, engine := range []string{"ksplayer", "avplayer"} {
		t.Run(engine, func(t *testing.T) {
			p, err := NewPlayer()
			if err != nil {
				t.Fatalf("NewPlayer: %v", err)
			}
			defer func() { _ = p.Close() }()

			var mu sync.Mutex
			var failedSnaps []PlayerSnapshot
			sub := p.OnUpdate(func(s PlayerSnapshot) {
				if s.State == "failed" {
					mu.Lock()
					failedSnaps = append(failedSnaps, s)
					mu.Unlock()
				}
			})
			defer func() { _ = sub.Close() }()

			if err := p.Open(OpenRequest{
				URL:            server.URL + "/missing.m3u8",
				Engine:         engine,
				HardwareDecode: true,
				AutoPlay:       true,
				Volume:         1,
				TimeoutSec:     5,
			}); err != nil {
				t.Fatalf("Open: %v", err)
			}

			waitFor(t, 8*time.Second, "failed snapshot with 404", func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(failedSnaps) > 0
			})

			mu.Lock()
			got := append([]PlayerSnapshot(nil), failedSnaps...)
			mu.Unlock()
			for i, snap := range got {
				if snap.Error == "" || snap.HTTPStatus != http.StatusNotFound {
					t.Errorf("failed snapshot[%d] = (error=%q, httpStatus=%d), want non-empty error and HTTP 404",
						i, snap.Error, snap.HTTPStatus)
				}
			}
		})
	}
}

// TestNonFiniteSeekAndPausedSeek verifies that non-finite seeks (NaN/+Inf/-Inf)
// are safely rejected and seeking while paused restores the paused state instead
// of leaving the engine stuck in .seeking.
func TestNonFiniteSeekAndPausedSeek(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the player is macOS-only")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required to generate the MP4 fixture")
	}

	tmpPath := t.TempDir() + "/clip.mp4"
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "8", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "25",
		"-c:a", "aac", "-movflags", "+faststart", tmpPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("generate MP4 fixture: %v (%s)", err, out)
	}

	for _, engine := range []string{"ksplayer", "avplayer"} {
		t.Run(engine, func(t *testing.T) {
			p, err := NewPlayer()
			if err != nil {
				t.Fatalf("NewPlayer: %v", err)
			}
			defer func() { _ = p.Close() }()

			if err := p.Open(OpenRequest{
				URL:            tmpPath,
				Engine:         engine,
				HardwareDecode: true,
				AutoPlay:       true,
				Volume:         0,
				Muted:          true,
			}); err != nil {
				t.Fatalf("Open: %v", err)
			}
			// An immediate seek can land while the view still reports loading
			// or ready. The request's autoplay intent must survive that window.
			p.Seek(0.5)

			waitFor(t, 8*time.Second, "playing state", func() bool {
				s := p.Snapshot()
				return s.State == "playing" || s.State == "failed"
			})
			if s := p.Snapshot(); s.State == "failed" {
				t.Fatalf("playback failed: %s", s.Error)
			}

			p.Pause()
			waitFor(t, 3*time.Second, "paused state", func() bool {
				return p.Snapshot().State == "paused"
			})

			// Non-finite seeks must be ignored without crashing or changing state.
			p.Seek(math.NaN())
			p.Seek(math.Inf(1))
			p.Seek(math.Inf(-1))

			// Seek to a keyframe so AVPlayer can land on the target. Both
			// engines report the requested position while a seek is in flight,
			// so wait for the completion snapshot while polling is paused.
			const target = 3.0
			settled := make(chan PlayerSnapshot, 1)
			sub := p.OnUpdate(func(s PlayerSnapshot) {
				if s.State == "paused" && math.Abs(s.PositionSec-target) >= 0.1 {
					return
				}
				select {
				case settled <- s:
				default:
				}
			})
			defer func() { _ = sub.Close() }()
			p.Seek(target)
			select {
			case s := <-settled:
				if s.State != "paused" {
					t.Fatalf("state after paused seek = %q at %.2fs, error %q", s.State, s.PositionSec, s.Error)
				}
			case <-time.After(8 * time.Second):
				s := p.Snapshot()
				t.Fatalf("paused seek did not settle at %.2fs (state %q, position %.2fs, error %q)", target, s.State, s.PositionSec, s.Error)
			}

			p.Play()
			waitFor(t, 8*time.Second, "playback to advance after paused seek", func() bool {
				s := p.Snapshot()
				if s.State == "failed" || s.State == "ended" {
					t.Fatalf("playback after paused seek = %q at %.2fs, error %q", s.State, s.PositionSec, s.Error)
				}
				return s.State == "playing" && s.PositionSec > target+0.2
			})
		})
	}

	t.Run("parked_open_nonseekable_stream", func(t *testing.T) {
		clip, err := os.ReadFile(tmpPath)
		if err != nil {
			t.Fatal(err)
		}
		// Flush the headers first to serve the MP4 without a content length
		// or byte ranges. FFmpeg can demux it but cannot seek through HTTP.
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/mp4")
			w.(http.Flusher).Flush()
			_, _ = w.Write(clip)
		}))
		defer server.Close()
		p, err := NewPlayer()
		if err != nil {
			t.Fatalf("NewPlayer: %v", err)
		}
		defer func() { _ = p.Close() }()
		if err := p.Open(OpenRequest{URL: server.URL + "/clip.mp4", Engine: "ksplayer", Muted: true}); err != nil {
			t.Fatalf("Open: %v", err)
		}
		p.Seek(3)
		p.Play()
		waitFor(t, 8*time.Second, "playback after a deferred seek on a nonseekable stream", func() bool {
			s := p.Snapshot()
			if s.State == "failed" || s.State == "ended" {
				t.Fatalf("playback = %q at %.2fs, error %q", s.State, s.PositionSec, s.Error)
			}
			return s.State == "playing" && s.PositionSec > 0.2
		})
	})
}

// TestAudioOnlyStreamAVPlayer verifies that KSAVPlayer accepts audio-only
// streams instead of rejecting them with videoTracksUnplayable.
func TestAudioOnlyStreamAVPlayer(t *testing.T) {
	tmpPath := audioOnlyFixture(t, "3")

	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	defer func() { _ = p.Close() }()

	if err := p.Open(OpenRequest{
		URL:      tmpPath,
		Engine:   "avplayer",
		AutoPlay: true,
		Volume:   0,
		Muted:    true,
	}); err != nil {
		t.Fatalf("Open: %v", err)
	}

	var snap PlayerSnapshot
	waitFor(t, 8*time.Second, "audio-only playback", func() bool {
		snap = p.Snapshot()
		return snap.State == "playing" || snap.State == "ended" || snap.State == "failed"
	})
	if snap.State == "failed" {
		t.Fatalf("audio-only stream failed on avplayer: %s", snap.Error)
	}
}

func audioOnlyFixture(t *testing.T, duration string) string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("the player is macOS-only")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required to generate the M4A fixture")
	}

	tmpPath := t.TempDir() + "/audio.m4a"
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", duration, "-c:a", "aac", "-movflags", "+faststart", tmpPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("generate M4A fixture: %v (%s)", err, out)
	}
	return tmpPath
}

func TestAudioOnlyStreamKSPlayerEndsAtEOF(t *testing.T) {
	tmpPath := audioOnlyFixture(t, "0.75")
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	defer func() { _ = p.Close() }()

	if err := p.Open(OpenRequest{
		URL:      tmpPath,
		Engine:   "ksplayer",
		AutoPlay: true,
		Volume:   0,
		Muted:    true,
	}); err != nil {
		t.Fatalf("Open: %v", err)
	}

	var snap PlayerSnapshot
	waitFor(t, 8*time.Second, "KSPlayer audio EOF", func() bool {
		snap = p.Snapshot()
		return snap.State == "ended" || snap.State == "failed"
	})
	if snap.State != "ended" || snap.ActiveEngine != "ksplayer" {
		t.Fatalf("expected KSPlayer to end at EOF, got state %q, engine %q, error %q", snap.State, snap.ActiveEngine, snap.Error)
	}
	if math.Abs(snap.DurationSec-0.75) > 0.01 {
		t.Errorf("duration = %.3fs, want 0.75s", snap.DurationSec)
	}
}

// playerEvent is one snapshot OnUpdate delivered, at the time it arrived.
type playerEvent struct {
	at   time.Duration
	snap PlayerSnapshot
}

// TestLiveStream opens a real live stream and drives it through its states.
// It is off by default because it needs the network:
//
//	APPLEPLAYER_LIVE_TEST=1 go test -v -run TestLiveStream ./modules/appleplayer
func TestLiveStream(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skipf("the player is macOS-only, this is %s", runtime.GOOS)
	}
	if os.Getenv("APPLEPLAYER_LIVE_TEST") != "1" {
		t.Skip("set APPLEPLAYER_LIVE_TEST=1 to open a real stream")
	}
	url := liveURL
	if v := os.Getenv("APPLEPLAYER_LIVE_URL"); v != "" {
		url = v
	}

	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	defer func() {
		_ = p.Close()
	}()

	events := make(chan playerEvent, 4096)
	var updates atomic.Int64
	start := time.Now()
	sub := p.OnUpdate(func(s PlayerSnapshot) {
		updates.Add(1)
		select {
		case events <- playerEvent{at: time.Since(start), snap: s}:
		default:
		}
	})
	defer func() {
		_ = sub.Close()
	}()

	if err := p.Open(OpenRequest{
		URL:            url,
		Engine:         "auto1",
		HardwareDecode: true,
		AutoPlay:       true,
		Volume:         1,
		MiniBufferSec:  1,
	}); err != nil {
		t.Fatalf("Open(%s): %v", url, err)
	}
	t.Logf("Open returned after %v", time.Since(start).Round(time.Millisecond))

	// Walk the states until playing; log each transition with its latency.
	var playing PlayerSnapshot
	seen := map[string]time.Duration{}
	last := ""
	deadline := time.After(45 * time.Second)
waitPlaying:
	for {
		select {
		case e := <-events:
			if e.snap.State != last {
				last = e.snap.State
				seen[e.snap.State] = e.at
				t.Logf("t=%6.2fs state=%-9s engine=%-8s %dx%d codec=%q pos=%.2fs bytes=%d fps=%.1f tracks=%d",
					e.at.Seconds(), e.snap.State, e.snap.ActiveEngine, e.snap.Width, e.snap.Height,
					e.snap.VideoCodec, e.snap.PositionSec, e.snap.BytesRead, e.snap.FPS, len(e.snap.AudioTracks))
			}
			switch e.snap.State {
			case "failed":
				t.Fatalf("stream failed after %v: %s", e.at.Round(time.Millisecond), e.snap.Error)
			case "playing":
				playing = e.snap
				break waitPlaying
			}
		case <-deadline:
			t.Fatalf("stream did not reach playing within 45s: state=%q error=%q", last, p.Snapshot().Error)
		}
	}
	t.Logf("playing after %v (states: %v)", time.Since(start).Round(time.Millisecond), seen)

	// The KSPlayer engine must be the one playing an FLV, decoded in process.
	if playing.ActiveEngine != "ksplayer" {
		t.Errorf("activeEngine = %q, want ksplayer for FLV (AVPlayer cannot open it)", playing.ActiveEngine)
	}
	if playing.Width <= 0 || playing.Height <= 0 {
		t.Errorf("frame size = %dx%d, want a decoded video size", playing.Width, playing.Height)
	}
	if playing.VideoCodec == "" {
		t.Errorf("videoCodec is empty, want the decoded codec")
	}
	if !playing.HardwareDecode {
		t.Errorf("hardwareDecode = false, want true as requested")
	}
	if playing.BytesRead <= 0 {
		t.Errorf("bytesRead = %d, want the FFmpeg demuxer's count", playing.BytesRead)
	}
	if len(playing.AudioTracks) == 0 {
		t.Errorf("audioTracks is empty, want the stream's audio track")
	} else {
		a := playing.AudioTracks[0]
		if a.Codec == "" || a.SampleRate <= 0 || a.Channels <= 0 {
			t.Errorf("audio track = %+v, want codec, sample rate and channels", a)
		}
	}

	// Telemetry from the FFmpeg engine: bitrate and frames per second.
	waitFor(t, 10*time.Second, "bitrate and fps telemetry", func() bool {
		s := p.Snapshot()
		return s.BitrateBps > 0 && s.FPS > 0
	})
	tel := p.Snapshot()
	t.Logf("telemetry: %dx%d %s %.1ffps %s %d kbps %d bytes dropped=%d audio=%s %dch %dHz %q hw=%v",
		tel.Width, tel.Height, tel.VideoCodec, tel.FPS, tel.ActiveEngine, tel.BitrateBps/1000,
		tel.BytesRead, tel.DroppedFrames, tel.AudioCodec, tel.AudioChannels, tel.AudioSampleRate,
		tel.AudioLayout, tel.HardwareDecode)

	// The live position advances.
	pos1 := tel.PositionSec
	waitFor(t, 10*time.Second, "the playback position to advance", func() bool {
		return p.Snapshot().PositionSec > pos1+0.2
	})
	t.Logf("position advanced %.2fs -> %.2fs", pos1, p.Snapshot().PositionSec)

	// Pause and resume: the state must follow the calls.
	p.Pause()
	waitState(t, events, p, "paused", 5*time.Second)
	p.Play()
	waitState(t, events, p, "playing", 10*time.Second)

	// In-process decoding: no ffmpeg child process, and no HLS segments or
	// playlists open in this process.
	assertNoChildFFmpeg(t)
	assertNoOpenHLSFiles(t)

	if n := updates.Load(); n == 0 {
		t.Errorf("OnUpdate delivered no snapshots")
	} else {
		t.Logf("OnUpdate delivered %d snapshots in %v", n, time.Since(start).Round(time.Millisecond))
	}
}

// waitState reads OnUpdate events until one reports want.
func waitState(t *testing.T, events <-chan playerEvent, p Player, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case e := <-events:
			if e.snap.State == want {
				t.Logf("t=%6.2fs state=%-9s engine=%-8s pos=%.2fs", e.at.Seconds(), e.snap.State, e.snap.ActiveEngine, e.snap.PositionSec)
				return
			}
		case <-deadline:
			t.Fatalf("no %q state within %v (last snapshot: %+v)", want, timeout, p.Snapshot())
		}
	}
}

// waitFor polls cond until it holds or timeout passes.
func waitFor(t testing.TB, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, what)
}

// assertNoChildFFmpeg fails when the process spawned an ffmpeg binary: the
// module links FFmpeg statically and decodes in process.
func assertNoChildFFmpeg(t *testing.T) {
	t.Helper()
	ps, err := exec.Command("/bin/ps", "-axo", "ppid=,comm=").Output()
	if err != nil {
		t.Logf("ps: %v (skipped the child-process check)", err)
		return
	}
	self := strconv.Itoa(os.Getpid())
	children := 0
	for _, line := range strings.Split(string(ps), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != self {
			continue
		}
		children++
		comm := strings.ToLower(strings.Join(fields[1:], " "))
		if strings.Contains(comm, "ffmpeg") || strings.Contains(comm, "ffprobe") {
			t.Errorf("child process %q: FFmpeg must decode in process, not in a helper", comm)
		}
	}
	t.Logf("child processes of this test binary: %d (no ffmpeg helper)", children)
}

// assertNoOpenHLSFiles fails when the process holds HLS segments or
// playlists open: KSPlayer reads the stream through FFmpeg's network
// demuxer, with no disk HLS.
func assertNoOpenHLSFiles(t *testing.T) {
	t.Helper()
	lsof, err := exec.LookPath("lsof")
	if err != nil {
		t.Logf("lsof not found (skipped the disk HLS check)")
		return
	}
	out, err := exec.Command(lsof, "-nP", "-p", strconv.Itoa(os.Getpid()), "-Fn").Output()
	if err != nil {
		t.Logf("lsof: %v (skipped the disk HLS check)", err)
		return
	}
	files := 0
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "n") {
			continue
		}
		name := strings.ToLower(strings.TrimPrefix(line, "n"))
		files++
		if strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".m3u8") || strings.HasSuffix(name, ".m3u") {
			t.Errorf("open HLS file %q: the stream must not be written to disk", name)
		}
	}
	t.Logf("open files of this test binary: %d (no HLS segments)", files)
}

func TestCaptureScreenshotIdleAndClosed(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("appleplayer native bridge runs on darwin only")
	}
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	outPath := filepath.Join(t.TempDir(), "idle.png")
	if err := p.CaptureScreenshot(context.Background(), outPath); err == nil {
		t.Fatal("expected idle CaptureScreenshot to return an error")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := p.CaptureScreenshot(context.Background(), outPath); err == nil {
		t.Fatal("expected closed CaptureScreenshot to return an error")
	}
}

func TestInBandClosedCaptionsListedUnselectedAndToggle(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("appleplayer native bridge runs on darwin only")
	}
	fixture := filepath.Join("swift", "Tests", "Fixtures", "cea608-only.mp4")
	absFixture, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatalf("abs fixture path: %v", err)
	}
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	defer func() { _ = p.Close() }()

	if err := p.Open(OpenRequest{
		URL:            absFixture,
		Engine:         "ksplayer",
		HardwareDecode: false,
		AutoPlay:       true,
		Muted:          true,
		Rate:           0.5,
	}); err != nil {
		t.Fatalf("Open: %v", err)
	}

	var snap PlayerSnapshot
	waitFor(t, 8*time.Second, "in-band CEA-608 track discovery", func() bool {
		snap = p.Snapshot()
		return len(snap.SubtitleTracks) > 0
	})
	if len(snap.SubtitleTracks) != 1 {
		t.Fatalf("SubtitleTracks = %+v, want 1 in-band CEA-608 track", snap.SubtitleTracks)
	}
	cc := snap.SubtitleTracks[0]
	if cc.Selected {
		t.Fatalf("initial in-band CEA-608 track Selected = true, want false: %+v", cc)
	}
	if cc.ID <= 0 {
		t.Fatalf("in-band CEA-608 track ID = %d, want stable positive ID", cc.ID)
	}
	if cc.Codec != "eia_608" {
		t.Fatalf("in-band CEA-608 track Codec = %q, want eia_608", cc.Codec)
	}

	p.SelectSubtitleTrack(cc.ID)
	waitFor(t, 5*time.Second, "in-band CEA-608 selection", func() bool {
		snap = p.Snapshot()
		return len(snap.SubtitleTracks) == 1 && snap.SubtitleTracks[0].ID == cc.ID && snap.SubtitleTracks[0].Selected
	})

	p.SelectSubtitleTrack(-1)
	waitFor(t, 5*time.Second, "in-band CEA-608 deselection", func() bool {
		snap = p.Snapshot()
		return len(snap.SubtitleTracks) == 1 && snap.SubtitleTracks[0].ID == cc.ID && !snap.SubtitleTracks[0].Selected
	})
}

func TestInBandClosedCaptionsSurviveLoopAndSeek(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("appleplayer native bridge runs on darwin only")
	}
	fixture := filepath.Join("swift", "Tests", "Fixtures", "cea608-only.mp4")
	absFixture, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatalf("abs fixture path: %v", err)
	}
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	defer func() { _ = p.Close() }()

	if err := p.Open(OpenRequest{
		URL:            absFixture,
		Engine:         "ksplayer",
		HardwareDecode: false,
		AutoPlay:       true,
		Muted:          true,
		Rate:           1.0,
	}); err != nil {
		t.Fatalf("Open: %v", err)
	}

	var snap PlayerSnapshot
	waitFor(t, 8*time.Second, "in-band CEA-608 track discovery", func() bool {
		snap = p.Snapshot()
		return len(snap.SubtitleTracks) == 1
	})
	cc := snap.SubtitleTracks[0]
	p.SetLoopFile(true)
	p.SelectSubtitleTrack(cc.ID)
	waitFor(t, 5*time.Second, "in-band CEA-608 selected before seek/loop", func() bool {
		snap = p.Snapshot()
		return len(snap.SubtitleTracks) == 1 && snap.SubtitleTracks[0].ID == cc.ID && snap.SubtitleTracks[0].Selected
	})

	// Seek and keep looping; the single logical CEA-608 track must remain
	// selected with the exact same stable track ID without errors.
	p.Seek(0.1)
	waitFor(t, 5*time.Second, "playback continues after seek with CEA-608 selected", func() bool {
		snap = p.Snapshot()
		return snap.State != "failed" &&
			len(snap.SubtitleTracks) == 1 &&
			snap.SubtitleTracks[0].ID == cc.ID &&
			snap.SubtitleTracks[0].Selected
	})
}
