package appleplayer

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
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
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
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
