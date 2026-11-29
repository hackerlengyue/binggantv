package player

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/preview"
	"kankan/internal/testmedia"
)

func TestRound43FusionInitialCalibration(t *testing.T) {
	for _, tc := range []struct {
		name    string
		offset  int
		homePod bool
		want    time.Duration
	}{
		{"delay", 1500, false, 500 * time.Millisecond},
		{"advance", -500, false, 2500 * time.Millisecond},
		{"HomePod compensation", 0, true, 2200 * time.Millisecond},
		{"combined offsets", 1500, true, 700 * time.Millisecond},
		{"clamped to start", 3000, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			video := &fakePlayable{ready: true, pos: 2 * time.Second}
			audio := &fakePlayable{ready: true, pos: 2 * time.Second}
			engine := NewFusionSyncEngine(video, audio)
			engine.SetOffsetMs(tc.offset)
			engine.SetHomePodMode(tc.homePod)
			if _, corrected := engine.Step(); !corrected || audio.pos != tc.want || video.pos != 2*time.Second {
				t.Fatalf("corrected=%t, video=%s, audio=%s; want video=2s, audio=%s", corrected, video.pos, audio.pos, tc.want)
			}
		})
	}
}

func TestRound43FusionDriftConvergesOnCalibratedTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset int
		target time.Duration
	}{
		{"delay", 1500, 500 * time.Millisecond},
		{"advance", -500, 2500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			video := &fakePlayable{ready: true, pos: 2 * time.Second}
			audio := &fakePlayable{ready: true, pos: 2 * time.Second}
			engine := NewFusionSyncEngine(video, audio)
			engine.SetOffsetMs(tc.offset)
			engine.SetBaseRate(2)
			now := time.Now()
			engine.nowFn = func() time.Time { return now }
			engine.Step()
			now = now.Add(3 * time.Second)

			audio.pos = tc.target + 300*time.Millisecond
			if drift, corrected := engine.Step(); !corrected || drift != 300 || audio.rate != 1.9 || video.rate != 2 {
				t.Fatalf("ahead: drift=%g, corrected=%t, audio rate=%g, video rate=%g", drift, corrected, audio.rate, video.rate)
			}
			audio.pos = tc.target - 250*time.Millisecond
			if drift, corrected := engine.Step(); !corrected || drift != -250 || audio.rate != 2.1 || video.rate != 2 {
				t.Fatalf("behind: drift=%g, corrected=%t, audio rate=%g, video rate=%g", drift, corrected, audio.rate, video.rate)
			}
			audio.pos = tc.target
			if drift, corrected := engine.Step(); corrected || drift != 0 || audio.rate != 2 {
				t.Fatalf("aligned: drift=%g, corrected=%t, audio rate=%g", drift, corrected, audio.rate)
			}
			audio.pos = tc.target + 1600*time.Millisecond
			if drift, corrected := engine.Step(); !corrected || drift != 1600 || audio.pos != tc.target || audio.rate != 2 {
				t.Fatalf("hard seek: drift=%g, corrected=%t, audio=%s, rate=%g", drift, corrected, audio.pos, audio.rate)
			}
			if drift, corrected := engine.Step(); corrected || drift != 0 {
				t.Fatalf("after seeking: drift=%g, corrected=%t", drift, corrected)
			}
			audio.pos = tc.target + 300*time.Millisecond
			for attempt := 1; attempt <= 4; attempt++ {
				// Each attempt evaluates a full 2s micro-rate correction window;
				// rapid ticks inside one window must not count as failures.
				now = now.Add(2 * time.Second)
				if drift, corrected := engine.Step(); !corrected || drift != 300 {
					t.Fatalf("attempt %d at constant drift: drift=%g, corrected=%t", attempt, drift, corrected)
				}
				if attempt < 4 && (audio.pos != tc.target+300*time.Millisecond || audio.rate != 1.9) {
					t.Fatalf("attempt %d at constant drift: audio=%s, rate=%g; want a micro-rate correction", attempt, audio.pos, audio.rate)
				}
			}
			if audio.pos != tc.target || audio.rate != 2 {
				t.Fatalf("after ineffective corrections: audio=%s, rate=%g; want audio=%s at base rate", audio.pos, audio.rate, tc.target)
			}
		})
	}
}

func TestRound43FusionDriftClampsAtStartAndUpdatesCalibration(t *testing.T) {
	video := &fakePlayable{ready: true, pos: 200 * time.Millisecond}
	audio := &fakePlayable{ready: true}
	engine := NewFusionSyncEngine(video, audio)
	engine.SetOffsetMs(2000)
	now := time.Now()
	engine.nowFn = func() time.Time { return now }
	engine.Step()
	now = now.Add(3 * time.Second)
	audio.pos = 2 * time.Second
	if drift, corrected := engine.Step(); !corrected || drift != 2000 || audio.pos != 0 {
		t.Fatalf("clamped hard seek: drift=%g, corrected=%t, audio=%s", drift, corrected, audio.pos)
	}
	for range 4 {
		if drift, corrected := engine.Step(); corrected || drift != 0 {
			t.Fatalf("at start: drift=%g, corrected=%t", drift, corrected)
		}
	}

	video.pos = 2 * time.Second
	engine.SetOffsetMs(-500)
	if drift, corrected := engine.Step(); !corrected || drift != -2500 || audio.pos != 2500*time.Millisecond {
		t.Fatalf("updated calibration: drift=%g, corrected=%t, audio=%s", drift, corrected, audio.pos)
	}
}

func disconnectRound43HEAD(w http.ResponseWriter) error {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return err
	}
	return conn.Close()
}

func TestRound43EnhancedPlaybackAfterHEADDisconnect(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe required")
	}
	segment := testmedia.MakeSegment(t, ffmpeg, "mpegts")
	var heads, variants, segments atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			heads.Add(1)
			if err := disconnectRound43HEAD(w); err != nil {
				t.Errorf("disconnect HEAD: %v", err)
			}
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		switch r.URL.Path {
		case "/demo-a.php":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=64000\ndemo-b.php\n")
		case "/demo-b.php":
			variants.Add(1)
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:3\n#EXTINF:3.0,\ndemo-c.php\n#EXT-X-ENDLIST\n")
		case "/demo-c.php":
			segments.Add(1)
			_, _ = w.Write(segment)
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	opts := StreamOptions{
		URL: origin.URL + "/demo-a.php", DisableSystemProxy: true,
		ForceTransmux: true, FFmpegPath: ffmpeg, Timeout: 5 * time.Second,
	}
	if got := probeHTTPMedia(ctx, opts); got != (httpMediaProbe{isPlaylist: true, finite: true}) {
		t.Fatalf("media probe after HEAD disconnect = %+v, want a finite playlist", got)
	}
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartSession(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()
	if sess.RelayMode != "ffmpeg-hls" || sess.upstreamSess == nil {
		t.Fatalf("enhanced session mode=%q with upstream proxy=%t", sess.RelayMode, sess.upstreamSess != nil)
	}
	upstream, err := url.Parse(sess.upstreamSess.LocalURL)
	if err != nil || path.Ext(upstream.Path) != ".m3u8" {
		t.Fatalf("upstream proxy did not normalize the playlist URL: %q, %v", sess.upstreamSess.LocalURL, err)
	}
	meta, err := ProbeStreamInfoWithProxyOpts(ctx, ffprobe, sess.LocalURL, "", nil, "", true, false)
	wantCodec := "mpeg2video"
	if runtime.GOOS != "darwin" {
		wantCodec = "h264"
	}
	if err != nil || meta == nil || meta.VideoCodec != wantCodec || meta.AudioCodec != "aac" ||
		meta.Width != testmedia.Width || meta.Height != testmedia.Height {
		t.Fatalf("relayed media metadata = %+v, %v", meta, err)
	}
	if heads.Load() < 2 || variants.Load() < 2 || segments.Load() == 0 {
		t.Fatalf("origin received %d HEAD requests, %d variant requests and %d segment requests", heads.Load(), variants.Load(), segments.Load())
	}
}

func TestRound43MediaProbeHEADDisconnectOnNonPlaylist(t *testing.T) {
	var gets atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			if err := disconnectRound43HEAD(w); err != nil {
				t.Errorf("disconnect HEAD: %v", err)
			}
			return
		}
		gets.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte{0x47, 0x1f, 0xff, 0x10})
	}))
	defer origin.Close()
	opts := StreamOptions{URL: origin.URL + "/demo-a.php", DisableSystemProxy: true, Timeout: time.Second}
	if got := probeHTTPMedia(t.Context(), opts); got != (httpMediaProbe{}) || gets.Load() != 1 {
		t.Fatalf("media probe = %+v after %d GET requests; want one GET and no finite playlist", got, gets.Load())
	}
}
