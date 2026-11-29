package appleplayer

// Multi-stream live integration suite.
//
// It stays off by default so `go test ./...` is fast and offline. Set
// APPLEPLAYER_LIVE_TEST=1 to open the real upstreams:
//
//	APPLEPLAYER_LIVE_TEST=1 CGO_ENABLED=0 go test -count=1 -v -run TestLiveMultiStream ./modules/appleplayer
//
// The suite covers the formats the macOS app must play with no helper
// binaries: Huya and Douyu FLV through KSPlayer's in-process FFmpeg +
// VideoToolbox, and Migu's HTTP HLS through both engine orders (auto1 puts
// KSPlayer first, auto2 puts AVPlayer first). Every reachable stream must
// reach playing, advance, keep clean telemetry, spawn no ffmpeg/ffprobe
// child, and leave no HLS segment or playlist open on disk. A rapid-switch
// case then opens, plays and stops streams back to back on one player to
// prove teardown neither crashes nor leaks the previous stream's state.
//
// An upstream that is offline at test time is reported and skipped; the
// remaining reachable streams must still pass, so a live run keeps its
// meaning without turning a temporary 404 into a player failure.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	liveHuyaFLVURL  = "https://baheyi.pages.dev/huya/159132"
	liveDouyuFLVURL = "https://baheyi.pages.dev/douyu/11874120"
	liveMiguHLSURL  = "http://8.137.121.66:20241/639731715"

	// liveUserAgent is what a desktop player sends in practice; several
	// Chinese CDNs reject the bare FFmpeg or curl agent on the signed URL.
	liveUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"

	// liveReadyTimeout is generous: redirects, a cold FFmpeg demuxer and
	// the upstream's own startup all happen before "playing".
	liveReadyTimeout = 60 * time.Second
)

// liveStreamCase is one stream/engine combination the suite verifies.
type liveStreamCase struct {
	name       string
	url        string
	engine     string
	wantEngine string
	format     string
	// softTelemetry marks AVPlayer: AVFoundation reports no nominal frame
	// rate for live HLS, so FPS stays 0 and is logged rather than required.
	// Bytes, bitrate, resolution, codec and audio remain hard requirements.
	softTelemetry bool
}

var liveStreamCases = []liveStreamCase{
	{name: "huya-flv-auto1", url: liveHuyaFLVURL, engine: "auto1", wantEngine: "ksplayer", format: "FLV"},
	{name: "douyu-flv-auto1", url: liveDouyuFLVURL, engine: "auto1", wantEngine: "ksplayer", format: "FLV"},
	{name: "migu-hls-auto1", url: liveMiguHLSURL, engine: "auto1", wantEngine: "ksplayer", format: "HLS"},
	{name: "migu-hls-auto2", url: liveMiguHLSURL, engine: "auto2", wantEngine: "avplayer", format: "HLS", softTelemetry: true},
}

// TestLiveMultiStream is the suite entry point. It needs macOS, the real
// network and the device's hardware decoders.
func TestLiveMultiStream(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skipf("the native player is macOS-only; this is %s", runtime.GOOS)
	}
	if os.Getenv("APPLEPLAYER_LIVE_TEST") != "1" {
		t.Skip("set APPLEPLAYER_LIVE_TEST=1 to open the real live streams")
	}

	probes := probeLiveUpstreams(t)
	reachable := 0
	for _, p := range probes {
		if p.reachable() {
			reachable++
		}
	}
	if reachable == 0 {
		t.Skipf("all %d live upstream(s) are unreachable right now; nothing to verify", len(probes))
	}

	var decoded, offline atomic.Int64
	for _, c := range liveStreamCases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			pr := probes[c.url]
			if !pr.reachable() {
				offline.Add(1)
				t.Skipf("upstream is offline at test time (HTTP %d, %d bytes): %v", pr.status, pr.bytes, pr.err)
			}

			p, err := NewPlayer()
			if err != nil {
				t.Fatalf("NewPlayer: %v", err)
			}
			defer func() {
				_ = p.Close()
			}()

			res := openLiveStream(t, p, c)
			assertLivePlayback(t, p, c, res)
			decoded.Add(1)
		})
	}

	t.Run("rapid-switch", func(t *testing.T) {
		pair := liveSwitchPair(probes)
		if len(pair) == 0 {
			t.Skip("no reachable stream to switch between")
		}
		runLiveRapidSwitch(t, pair)
	})

	t.Logf("live summary: %d stream(s) decoded cleanly, %d skipped as offline, %d upstream URL(s)",
		decoded.Load(), offline.Load(), len(probes))
	if decoded.Load() == 0 {
		t.Errorf("no stream decoded cleanly although %d upstream(s) answered the probe", reachable)
	}
	// One last look once every player is closed: no helper may outlive them.
	assertNoChildFFmpeg(t)
}

// liveProbe is what a plain HTTP GET saw before the player touched the URL.
type liveProbe struct {
	url         string
	status      int
	contentType string
	container   string
	bytes       int
	err         error
}

func (p liveProbe) reachable() bool { return p.err == nil && p.bytes > 0 }

// probeLiveUpstreams checks every distinct URL once (twice when the first
// attempt fails) so an offline upstream becomes a clear skip instead of an
// ambiguous player timeout.
func probeLiveUpstreams(t *testing.T) map[string]liveProbe {
	t.Helper()
	probes := map[string]liveProbe{}
	for _, c := range liveStreamCases {
		if _, ok := probes[c.url]; ok {
			continue
		}
		p := probeLiveUpstream(c.url)
		if !p.reachable() {
			time.Sleep(3 * time.Second)
			p = probeLiveUpstream(c.url)
		}
		probes[c.url] = p
		if p.reachable() {
			t.Logf("upstream %s: HTTP %d, %q, %d byte(s), container %s (reachable)",
				c.url, p.status, p.contentType, p.bytes, p.container)
		} else {
			t.Logf("upstream %s: UNREACHABLE after 2 attempts: %v (last HTTP %d)",
				c.url, p.err, p.status)
		}
	}
	return probes
}

// probeLiveUpstream fetches the first bytes of the stream and classifies the
// container. Live bodies never end, so it stops after 4 KiB.
func probeLiveUpstream(rawURL string) liveProbe {
	p := liveProbe{url: rawURL}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		p.err = err
		return p
	}
	req.Header.Set("User-Agent", liveUserAgent)
	req.Header.Set("Accept", "*/*")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.err = err
		return p
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	p.status = resp.StatusCode
	p.contentType = resp.Header.Get("Content-Type")
	if p.status >= 400 {
		p.err = fmt.Errorf("HTTP %s", resp.Status)
		return p
	}
	buf := make([]byte, 4096)
	n, rerr := io.ReadFull(resp.Body, buf)
	p.bytes = n
	if n == 0 {
		if rerr == nil {
			rerr = io.ErrNoProgress
		}
		p.err = rerr
		return p
	}
	p.container = liveContainer(buf[:n])
	return p
}

// liveContainer names the container from its first bytes.
func liveContainer(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("FLV")):
		return "FLV"
	case bytes.HasPrefix(bytes.TrimSpace(b), []byte("#EXTM3U")):
		return "HLS"
	case bytes.HasPrefix(bytes.TrimSpace(b), []byte("#EXTINF")):
		return "HLS"
	}
	return "unknown"
}

// livePlayResult is what one Open..playing cycle produced.
type livePlayResult struct {
	snap    PlayerSnapshot
	latency time.Duration
	states  map[string]time.Duration
	updates int64
}

// openLiveStream subscribes, opens the stream and waits for "playing",
// logging every state transition with its timestamp.
func openLiveStream(t *testing.T, p Player, c liveStreamCase) livePlayResult {
	t.Helper()
	events := make(chan playerEvent, 8192)
	start := time.Now()
	var updates atomic.Int64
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

	req := OpenRequest{
		URL:            c.url,
		Engine:         c.engine,
		UserAgent:      liveUserAgent,
		HardwareDecode: true,
		AutoPlay:       true,
		Volume:         0.2,
		Muted:          true,
		MiniBufferSec:  1,
	}
	if err := p.Open(req); err != nil {
		t.Fatalf("%s: Open(%s, engine=%q): %v", c.name, c.url, c.engine, err)
	}
	snap, latency, states := waitLivePlaying(t, p, c.name, events)
	return livePlayResult{snap: snap, latency: latency, states: states, updates: updates.Load()}
}

// waitLivePlaying drains OnUpdate events until the stream plays or fails.
func waitLivePlaying(t *testing.T, p Player, name string, events <-chan playerEvent) (PlayerSnapshot, time.Duration, map[string]time.Duration) {
	t.Helper()
	deadline := time.After(liveReadyTimeout)
	states := map[string]time.Duration{}
	last := ""
	for {
		select {
		case e := <-events:
			if e.snap.State != last {
				last = e.snap.State
				states[e.snap.State] = e.at
				t.Logf("%s: t=%6.2fs state=%-9s engine=%-8s %dx%d codec=%q pos=%.2fs bytes=%d fps=%.1f",
					name, e.at.Seconds(), e.snap.State, e.snap.ActiveEngine,
					e.snap.Width, e.snap.Height, e.snap.VideoCodec,
					e.snap.PositionSec, e.snap.BytesRead, e.snap.FPS)
			}
			switch e.snap.State {
			case "failed":
				t.Fatalf("%s: stream failed after %v: %s (engine %q)",
					name, e.at.Round(time.Millisecond), e.snap.Error, e.snap.ActiveEngine)
			case "playing":
				return e.snap, e.at, states
			}
		case <-deadline:
			s := p.Snapshot()
			t.Fatalf("%s: no playing state within %v (state %q, error %q, engine %q)",
				name, liveReadyTimeout, s.State, s.Error, s.ActiveEngine)
		}
	}
}

// assertLivePlayback checks one playing stream end to end and logs its
// measured latency, resolution, codec, frame rate and bitrate.
func assertLivePlayback(t *testing.T, p Player, c liveStreamCase, res livePlayResult) PlayerSnapshot {
	t.Helper()
	if res.snap.ActiveEngine != c.wantEngine {
		t.Errorf("%s: activeEngine = %q, want %q for engine request %q",
			c.name, res.snap.ActiveEngine, c.wantEngine, c.engine)
	}
	if res.snap.Width <= 0 || res.snap.Height <= 0 {
		t.Errorf("%s: frame size = %dx%d, want the decoded video size",
			c.name, res.snap.Width, res.snap.Height)
	}
	if res.snap.VideoCodec == "" {
		t.Errorf("%s: videoCodec is empty, want the decoded codec", c.name)
	}
	if !res.snap.HardwareDecode {
		t.Errorf("%s: hardwareDecode = false, want true as requested", c.name)
	}
	if res.snap.PiPActive {
		t.Errorf("%s: PiP is active without a toggle", c.name)
	}
	if res.updates == 0 {
		t.Errorf("%s: OnUpdate delivered no snapshot", c.name)
	}

	// Wait for the demuxer to have decoded enough for a real frame size,
	// codec and byte count if the first "playing" snapshot raced the tracks.
	tel := waitLiveSnapshot(t, p, 20*time.Second, c.name+" metadata", func(s PlayerSnapshot) bool {
		return s.Width > 0 && s.Height > 0 && s.VideoCodec != "" && s.BytesRead > 0
	})

	tel = waitLiveSnapshot(t, p, 5*time.Second, c.name+" audio track", func(s PlayerSnapshot) bool {
		a := selectedLiveAudio(s)
		return a != nil && a.Codec != "" && a.Channels > 0 && a.SampleRate > 0
	})
	audio := selectedLiveAudio(tel)
	if audio == nil {
		t.Errorf("%s: no audio track in the snapshot (audioCodec=%q)", c.name, tel.AudioCodec)
	} else if audio.Codec == "" || audio.Channels <= 0 || audio.SampleRate <= 0 {
		t.Errorf("%s: audio track = %+v, want codec, channels and sample rate", c.name, *audio)
	}

	startBitrate := res.snap.BitrateBps
	if c.softTelemetry {
		// AVPlayer's access log fills in a moment after playback starts, but
		// AVFoundation reports no nominal frame rate for live HLS (FPS stays
		// 0), so FPS is logged rather than required for this engine.
		tel = waitLiveSnapshot(t, p, 20*time.Second, c.name+" access-log bytes/bitrate", func(s PlayerSnapshot) bool {
			return s.BytesRead > 0 && s.BitrateBps > 0
		})
		if tel.FPS > 0 {
			tel = settleLiveFPS(t, p, tel)
		}
	} else {
		tel = waitLiveSnapshot(t, p, 20*time.Second, c.name+" bitrate/fps/bytes", func(s PlayerSnapshot) bool {
			return s.BytesRead > 0 && s.BitrateBps > 0 && s.FPS > 0
		})
		tel = settleLiveFPS(t, p, tel)
	}

	// A live position must advance, not just render one frozen frame. This is
	// checked on fresh snapshots only: it must not replace the settled
	// telemetry the result reports.
	pos := tel.PositionSec
	waitLiveSnapshot(t, p, 10*time.Second, c.name+" position to advance", func(s PlayerSnapshot) bool {
		return s.PositionSec > pos+0.2
	})

	t.Logf("%s: RESULT engine=%s latency=%v states=%v resolution=%dx%d codec=%s fps=%.1f bitrate=%d kbps (first playing %d) bytes=%d dropped=%d audio=%s/%dch/%dHz/%q hw=%v pip=%v/%v updates=%d",
		c.name, tel.ActiveEngine, res.latency.Round(time.Millisecond), res.states,
		tel.Width, tel.Height, tel.VideoCodec, tel.FPS, tel.BitrateBps/1000,
		startBitrate/1000, tel.BytesRead, tel.DroppedFrames, tel.AudioCodec,
		tel.AudioChannels, tel.AudioSampleRate, tel.AudioLayout, tel.HardwareDecode,
		tel.PiPActive, tel.PiPSupported, res.updates)

	// In-process decoding: no ffmpeg helper and no media/HLS files on disk.
	assertNoChildFFmpeg(t)
	assertNoLiveDiskWrites(t)
	return tel
}

// settleLiveFPS samples the engine's displayFPS for a few seconds: KSPlayer
// derives it from decoded frames, so it starts near zero and climbs toward
// the stream's real frame rate. The best sample is reported; a stream that
// never gets past a handful of fps is a real decoding problem, but the test
// still proves playback through position advancement and the other counters.
func settleLiveFPS(t *testing.T, p Player, tel PlayerSnapshot) PlayerSnapshot {
	t.Helper()
	end := time.Now().Add(3 * time.Second)
	best := tel
	minKbps, maxKbps := tel.BitrateBps/1000, tel.BitrateBps/1000
	for {
		s := p.Snapshot()
		if kbps := s.BitrateBps / 1000; kbps > 0 {
			if minKbps == 0 || kbps < minKbps {
				minKbps = kbps
			}
			if kbps > maxKbps {
				maxKbps = kbps
			}
		}
		if s.FPS > best.FPS {
			best = s
		}
		if s.FPS >= 10 || time.Now().After(end) {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if best.FPS > tel.FPS {
		t.Logf("displayFPS settled %.1f -> %.1f", tel.FPS, best.FPS)
	}
	if maxKbps > minKbps {
		t.Logf("engine bitrate estimate ranged %d..%d kbps while settling", minKbps, maxKbps)
	}
	return best
}

// selectedLiveAudio returns the enabled audio track, else the first one.
func selectedLiveAudio(s PlayerSnapshot) *TrackInfo {
	for i := range s.AudioTracks {
		if s.AudioTracks[i].Selected {
			return &s.AudioTracks[i]
		}
	}
	if len(s.AudioTracks) > 0 {
		return &s.AudioTracks[0]
	}
	return nil
}

// waitLiveSnapshot polls Snapshot until cond holds, failing on a late stream
// failure or a timeout.
func waitLiveSnapshot(t *testing.T, p Player, timeout time.Duration, what string, cond func(PlayerSnapshot) bool) PlayerSnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		s := p.Snapshot()
		if s.State == "failed" {
			t.Fatalf("%s: stream failed while waiting: %s", what, s.Error)
		}
		if cond(s) {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s (latest: state=%q engine=%q %dx%d codec=%q fps=%.1f bitrate=%d bytes=%d audio=%d)",
				timeout, what, s.State, s.ActiveEngine, s.Width, s.Height,
				s.VideoCodec, s.FPS, s.BitrateBps, s.BytesRead, len(s.AudioTracks))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// liveSwitchPair picks two reachable cases for the rapid-switch test,
// preferring an AVPlayer leg after a KSPlayer one: that crosses containers
// and exercises both teardown paths.
func liveSwitchPair(probes map[string]liveProbe) []liveStreamCase {
	var reachable []liveStreamCase
	for _, c := range liveStreamCases {
		if probes[c.url].reachable() {
			reachable = append(reachable, c)
		}
	}
	if len(reachable) == 0 {
		return nil
	}
	first := reachable[0]
	for _, c := range reachable {
		if c.url != first.url && c.engine == "auto2" {
			return []liveStreamCase{first, c}
		}
	}
	for _, c := range reachable {
		if c.url != first.url {
			return []liveStreamCase{first, c}
		}
	}
	// One URL only: switch engine order on it if possible.
	for _, c := range reachable {
		if c != first {
			return []liveStreamCase{first, c}
		}
	}
	return []liveStreamCase{first, first}
}

// runLiveRapidSwitch drives one player through A -> B -> A with an immediate
// Stop between streams, the rapid channel-change path that used to crash on
// a stale PiP window, then verifies every Stop leaves no stale telemetry.
func runLiveRapidSwitch(t *testing.T, pair []liveStreamCase) {
	t.Helper()
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	defer func() {
		_ = p.Close()
	}()

	sequence := []liveStreamCase{pair[0], pair[1], pair[0]}
	t.Logf("rapid switch sequence: %s -> %s -> %s", sequence[0].name, sequence[1].name, sequence[2].name)

	var previous PlayerSnapshot
	for i, c := range sequence {
		if i > 0 {
			// No settling delay: Stop and immediately open the next stream.
			p.Stop()
			assertLiveReset(t, p, fmt.Sprintf("after Stop #%d", i))
			assertLivePiPIdle(t, p, fmt.Sprintf("after Stop #%d", i))
		}

		res := openLiveStream(t, p, c)
		tel := assertLivePlayback(t, p, c, res)
		if i > 0 && previous.BytesRead > 0 && tel.BytesRead > 0 {
			t.Logf("switch #%d: %s -> %s, open-to-playing %v, bytes %d -> %d, %dx%d -> %dx%d (no stale state)",
				i, sequence[i-1].name, c.name, res.latency.Round(time.Millisecond),
				previous.BytesRead, tel.BytesRead, previous.Width, previous.Height, tel.Width, tel.Height)
		}
		previous = tel

		if i == len(sequence)-1 {
			// Activate PiP when the headless test process can; the final Stop
			// must close it along with the layer.
			exerciseLivePiP(t, p)
		}
	}

	assertNoChildFFmpeg(t)
	assertNoLiveDiskWrites(t)
	p.Stop()
	assertLiveReset(t, p, "after the final Stop")
	assertLivePiPIdle(t, p, "after the final Stop")
	t.Logf("rapid switch: survived %d consecutive opens with clean resets", len(sequence))
}

// exerciseLivePiP toggles PiP on when the platform allows it, so the final
// Stop exercises closing an active PiP window. Without a window PiP is not
// possible, which is logged rather than failed.
func exerciseLivePiP(t *testing.T, p Player) {
	t.Helper()
	if !p.Snapshot().PiPSupported {
		t.Logf("PiP is not possible in this headless test process (no window); verifying the inactive flag only")
		return
	}
	if err := p.TogglePictureInPicture(); err != nil {
		t.Logf("TogglePictureInPicture: %v (continuing with the inactive-flag check)", err)
		return
	}
	waitFor(t, 3*time.Second, "PiP to become active", func() bool {
		return p.Snapshot().PiPActive
	})
	t.Logf("PiP active; the next Stop must close it")
}

// assertLiveReset requires Stop to clear state, engine, dimensions and every
// telemetry counter.
func assertLiveReset(t *testing.T, p Player, phase string) {
	t.Helper()
	s := waitLiveSnapshot(t, p, 3*time.Second, phase+" to reach idle", func(s PlayerSnapshot) bool {
		return s.State == "idle"
	})
	if s.ActiveEngine != "" {
		t.Errorf("%s: activeEngine = %q, want empty", phase, s.ActiveEngine)
	}
	if s.Error != "" {
		t.Errorf("%s: error = %q, want empty", phase, s.Error)
	}
	if s.Width != 0 || s.Height != 0 || s.FPS != 0 || s.BitrateBps != 0 || s.BytesRead != 0 || s.DroppedFrames != 0 {
		t.Errorf("%s: video telemetry = %dx%d fps=%.1f bitrate=%d bytes=%d dropped=%d, want all zero",
			phase, s.Width, s.Height, s.FPS, s.BitrateBps, s.BytesRead, s.DroppedFrames)
	}
	if s.PositionSec != 0 || s.DurationSec != 0 || s.BufferingProgress != 0 {
		t.Errorf("%s: position=%.2f duration=%.2f buffering=%.1f, want all zero",
			phase, s.PositionSec, s.DurationSec, s.BufferingProgress)
	}
	if len(s.AudioTracks) != 0 || len(s.SubtitleTracks) != 0 {
		t.Errorf("%s: %d audio and %d subtitle track(s) remain, want none",
			phase, len(s.AudioTracks), len(s.SubtitleTracks))
	}
	if s.PiPActive {
		t.Errorf("%s: PiP still active, want it closed with the layer", phase)
	}
	t.Logf("%s: state=idle, engine empty, telemetry cleared, PiP inactive", phase)
}

// assertLivePiPIdle reports the PiP flags without failing, since a headless
// test binary cannot start PiP.
func assertLivePiPIdle(t *testing.T, p Player, phase string) {
	t.Helper()
	s := p.Snapshot()
	if s.PiPActive {
		t.Errorf("%s: PiP is still active", phase)
	}
	t.Logf("%s: pipActive=%v pipSupported=%v", phase, s.PiPActive, s.PiPSupported)
}

// assertNoLiveDiskWrites inspects this process's open descriptors: a media
// file (.ts, .m3u8, .m4s, .flv, ...) open for reading or writing means the
// player fell back to disk instead of demuxing the live stream in memory.
// Other writable regular files are counted and logged for visibility.
func assertNoLiveDiskWrites(t *testing.T) {
	t.Helper()
	lsof, err := exec.LookPath("lsof")
	if err != nil {
		t.Logf("lsof not found (skipped the disk-write check)")
		return
	}
	out, err := exec.Command(lsof, "-nP", "-p", strconv.Itoa(os.Getpid()), "-Ffan").Output()
	if err != nil {
		t.Logf("lsof: %v (skipped the disk-write check)", err)
		return
	}
	var access, name string
	var files, writes, media int
	var offenders []string
	flush := func() {
		defer func() {
			access, name = "", ""
		}()
		if !strings.HasPrefix(name, "/") {
			return
		}
		files++
		writable := access == "w" || access == "rw"
		if writable {
			writes++
		}
		if isLiveMediaPath(name) {
			media++
			offenders = append(offenders, name)
		}
	}
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case 'f':
			flush()
		case 'a':
			access = strings.TrimSpace(line[1:])
		case 'n':
			name = line[1:]
		}
	}
	flush()
	if media > 0 {
		t.Errorf("%d media file(s) open on disk: %s", media, strings.Join(offenders, ", "))
	}
	t.Logf("open files: %d (%d writable), media files on disk: %d (want 0)", files, writes, media)
}

// isLiveMediaPath reports whether a path looks like a media container the
// player could have cached or segmented to disk.
func isLiveMediaPath(path string) bool {
	lower := strings.ToLower(path)
	for _, ext := range []string{".ts", ".m3u8", ".m3u", ".m4s", ".flv", ".mp4", ".aac", ".m4a", ".mp3"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}
