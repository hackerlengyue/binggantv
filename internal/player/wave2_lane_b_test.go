package player

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	_ "time/tzdata"

	"binggantv/internal/model"
)

func TestRelayPlaylistRedirectStreamsMedia(t *testing.T) {
	packet := make([]byte, 188)
	packet[0] = 0x47
	// Larger than the playlist buffering limit.
	stream := bytes.Repeat(packet, (8<<20)/len(packet)+1)
	for _, contentType := range []string{"video/mp2t", "application/octet-stream", "application/vnd.apple.mpegurl"} {
		t.Run(contentType, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/entry.m3u8" {
					http.Redirect(w, r, "/out/live", http.StatusFound)
					return
				}
				w.Header().Set("Content-Type", contentType)
				if r.Method != http.MethodHead {
					_, _ = w.Write(stream)
				}
			}))
			defer origin.Close()
			relay := NewRelayServer(false)
			defer relay.Close()
			session, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{URL: origin.URL + "/entry.m3u8"})
			if err != nil {
				t.Fatal(err)
			}
			resp, body := nativeProxyGet(t, origin.Client(), session.LocalURL)
			if resp.StatusCode != http.StatusOK || !bytes.Equal(body, stream) {
				t.Fatalf("redirected stream = HTTP %d, %d bytes, want HTTP 200 and %d original bytes", resp.StatusCode, len(body), len(stream))
			}
			if contentType != "application/octet-stream" && resp.Header.Get("Content-Type") != "video/mp2t" {
				t.Fatalf("redirected TS Content-Type = %q", resp.Header.Get("Content-Type"))
			}
		})
	}
}

func TestRelayAbortsTruncatedChunkedBody(t *testing.T) {
	payload := strings.Repeat("segment", 100)
	for _, truncated := range []bool{false, true} {
		t.Run(strconv.FormatBool(truncated), func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = io.WriteString(w, payload)
				w.(http.Flusher).Flush()
				if truncated {
					panic(http.ErrAbortHandler)
				}
			}))
			defer origin.Close()
			relay := NewRelayServer(false)
			defer relay.Close()
			session, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{URL: origin.URL + "/media.ts"})
			if err != nil {
				t.Fatal(err)
			}
			resp, err := origin.Client().Get(session.LocalURL)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, readErr := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK || resp.ContentLength != -1 || string(body) != payload || (readErr != nil) != truncated {
				t.Fatalf("truncated=%t: status=%d length=%d bytes=%d read error=%v", truncated, resp.StatusCode, resp.ContentLength, len(body), readErr)
			}
		})
	}
}

func TestFlussonicBoundedArchiveAndRollingTimeshift(t *testing.T) {
	end := time.Unix(1_000_003_600, 0)
	start := end.Add(-time.Hour)
	ch := model.Channel{
		model.KeyCatchup: "flussonic",
		model.KeyURL:     "https://tv.example/a%2Fb/index.m3u8?token=ab%2fcd#live",
	}
	raw, ok := BuildCatchupURL(ch, "", "", start, end, false)
	const archive = "https://tv.example/a%2Fb/index-1000000000-3600.m3u8?token=ab%2fcd#live"
	if !ok || raw != archive {
		t.Fatalf("ended catchup URL = %q, %t, want %q", raw, ok, archive)
	}
	session := LookBackSession{CatchupURL: archive, ProgramStart: start, ProgramEnd: end}
	if !session.IsFinite(end) {
		t.Fatal("bounded archive should be seekable when the programme ends")
	}
	for _, end := range []time.Time{time.Time{}, time.Unix(253402300799, 0)} {
		raw, ok := BuildCatchupURL(ch, "", "", start, end, false)
		const timeshift = "https://tv.example/a%2Fb/timeshift_abs-1000000000.m3u8?token=ab%2fcd#live"
		if !ok || raw != timeshift {
			t.Fatalf("ongoing catchup URL = %q, %t, want %q", raw, ok, timeshift)
		}
		session.CatchupURL = raw
		if session.IsFinite(session.ProgramEnd) {
			t.Fatal("an open timeshift URL should remain live past the programme end")
		}
		// A URL explicitly requesting an open timeshift remains rolling even
		// when the caller sees a completed programme in its guide.
		args := BuildFFmpegHLSArgs(StreamOptions{URL: raw, IsFinite: true}, raw, "seg%d.ts", "index.m3u8", false)
		if !strings.Contains(ffmpegArg(t, args, "-hls_flags"), "delete_segments") || ffmpegArg(t, args, "-hls_list_size") == "0" {
			t.Fatalf("open timeshift must have a bounded rolling output: %v", args)
		}
	}
	args := BuildFFmpegHLSArgs(StreamOptions{URL: archive, IsFinite: true}, archive, "seg%d.ts", "index.m3u8", false)
	if ffmpegArg(t, args, "-hls_playlist_type") != "event" || ffmpegArg(t, args, "-hls_list_size") != "0" {
		t.Fatalf("finite archive needs a growing seekable playlist: %v", args)
	}
}

func TestXtreamCatchupUsesProgrammeTimeZoneAndCoversEnd(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// 01:59:45 EST to 03:00:45 EDT is 60 seconds. The request starts at
	// 01:59:00 EST, so two archive minutes are needed to cover the end.
	start := time.Date(2025, 3, 9, 1, 59, 45, 0, loc)
	end := start.Add(time.Minute)
	ch := model.Channel{model.KeyURL: "https://tv.example/live/user/pass/12.ts", model.KeyCatchup: "xtream"}
	raw, ok := BuildCatchupURL(ch, "", "", start, end, false)
	const want = "https://tv.example/timeshift/user/pass/2/2025-03-09:01-59/12.ts"
	if !ok || raw != want {
		t.Fatalf("Xtream path = %q, %t, want %q", raw, ok, want)
	}
	ch[model.KeyStreamID] = "12"
	ch[model.KeyCatchupSource] = "https://tv.example/streaming/timeshift.php?username=u&password=p&stream=12&start=${(b)yyyy-MM-dd:HH-mm|-04:00}&duration=${duration_min}"
	// EPG wall-time plus epoch provides the per-programme offset even if
	// the original Xtream importer stored only its current offset.
	start = start.In(time.FixedZone("", -5*60*60))
	raw, ok = (LookBackProgram{Start: start, End: end, HasXtreamClock: true}).CatchupURL(ch, "", "", false)
	if !ok {
		t.Fatal("Xtream portal URL rejected")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if q := u.Query(); q.Get("start") != "2025-03-09:01-59" || q.Get("duration") != "2" {
		t.Fatalf("Xtream portal programme window = %s", u.RawQuery)
	}
	// A timestamp without a provider location still has the imported fallback.
	raw, ok = BuildCatchupURL(ch, "", "", start.UTC(), end, false)
	if !ok || !strings.Contains(raw, "start=2025-03-09:02-59&duration=2") {
		t.Fatalf("Xtream portal fallback = %q, %t", raw, ok)
	}
}

type fusionEOFPlayable struct {
	fakePlayable
	ended         bool
	seeks, pauses int
}

func (p *fusionEOFPlayable) Ended() bool   { return p.ended }
func (p *fusionEOFPlayable) Playing() bool { return p.playing && !p.ended }
func (p *fusionEOFPlayable) Seek(d time.Duration) {
	p.seeks++
	p.fakePlayable.Seek(d)
}
func (p *fusionEOFPlayable) Pause() {
	p.pauses++
	p.fakePlayable.Pause()
}

func TestFusionAudioEOFReleasesVideoAndStopsCorrection(t *testing.T) {
	video := &fusionEOFPlayable{fakePlayable: fakePlayable{ready: true}}
	audio := &fusionEOFPlayable{fakePlayable: fakePlayable{ready: true}}
	engine := NewFusionSyncEngine(video, audio)
	clock := &fusionStatusClock{now: time.Unix(1000, 0)}
	engine.nowFn = clock.Now
	engine.Step()
	clock.Advance(engine.initialGrace)
	// A genuine audio stall can still hold video when audio has not ended.
	video.pos, audio.pos = 10*time.Second, time.Second
	engine.Step()
	clock.Advance(fusionHardSeekSettleWindow)
	audio.pos = time.Second
	engine.Step()
	if !engine.Holding() || video.playing || video.pauses != 1 {
		t.Fatal("lagging audio should hold video while recovery is possible")
	}
	audio.ended = true
	seeks := audio.seeks
	for range 4 {
		audio.pos = time.Second
		engine.Step()
		if engine.Holding() || !video.playing {
			t.Fatal("video must resume on the first tick after audio EOF")
		}
		video.pos += fusionHardSeekSettleWindow
		clock.Advance(fusionHardSeekSettleWindow)
	}
	if engine.Holding() || !video.playing || video.pauses != 1 || audio.seeks != seeks {
		t.Fatalf("audio EOF did not release video and stop correction: holding=%t playing=%t pauses=%d seeks=%d (started at %d)", engine.Holding(), video.playing, video.pauses, audio.seeks, seeks)
	}
	// Seeking back and resuming the audio makes it eligible to sync again.
	audio.ended, audio.pos = false, time.Second
	engine.Step()
	if audio.seeks != seeks+1 || engine.Holding() {
		t.Fatalf("new audio position should receive a fresh correction: seeks=%d holding=%t", audio.seeks, engine.Holding())
	}
}

func ffmpegArg(t *testing.T, args []string, flag string) string {
	t.Helper()
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	t.Fatalf("missing %s in %v", flag, args)
	return ""
}

func TestFusionHTTPReconnectFlagsArePerInput(t *testing.T) {
	for _, tc := range []struct {
		name, audio                      string
		finite, audioReconnect, audioEOF bool
	}{
		{"continuous HTTP", "https://origin.example/audio.aac", false, true, true},
		{"HLS audio", "https://origin.example/audio.m3u8", false, true, false},
		{"finite video, continuous HTTP audio", "https://origin.example/audio.aac", true, false, false},
		{"live video, finite HTTP audio", "https://origin.example/audio.m4a", false, false, false},
		{"non HTTP", "rtsp://origin.example/audio", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := StreamOptions{URL: "https://origin.example/video.m3u8", FusionAudioURL: tc.audio, IsFinite: tc.finite}
			args := BuildFFmpegHLSArgs(opts, opts.URL, "seg%d.ts", "index.m3u8", false)
			primaryEnd := slices.Index(args, "-i")
			audioArgs := args[primaryEnd+2:]
			audioArgs = audioArgs[:slices.Index(audioArgs, "-i")]
			for _, flag := range []string{"-reconnect", "-reconnect_streamed", "-reconnect_on_network_error", "-reconnect_delay_max"} {
				if got := slices.Contains(args[:primaryEnd], flag); got == tc.finite {
					t.Errorf("primary %s presence = %t", flag, got)
				}
				if got := slices.Contains(audioArgs, flag); got != tc.audioReconnect {
					t.Errorf("audio %s presence = %t, want %t", flag, got, tc.audioReconnect)
				}
			}
			if slices.Contains(args[:primaryEnd], "-reconnect_at_eof") || slices.Contains(audioArgs, "-reconnect_at_eof") != tc.audioEOF {
				t.Errorf("unexpected reconnect at EOF scoping: %v", args)
			}
		})
	}
}

func TestFusionRelayMetricsSumIndependentUpstreams(t *testing.T) {
	synctest.Test(t, testFusionRelayMetricsSumIndependentUpstreams)
}

func testFusionRelayMetricsSumIndependentUpstreams(t *testing.T) {
	now := time.Now()
	video, audio := &Session{}, &Session{}
	video.totalRead.Store(123)
	audio.totalRead.Store(456)
	video.speed.add(now, 123)
	audio.speed.add(now, 456)
	for _, tc := range []struct {
		video, audio *Session
		want         int64
	}{
		{video, audio, 579},
		{nil, audio, 456},
		{video, nil, 123},
		{nil, nil, 9000},
	} {
		session := &Session{upstreamSess: tc.video, audioUpstreamSess: tc.audio}
		session.totalRead.Store(9000)
		session.speed.add(now, 9000)
		if got := session.TotalBytes(); got != tc.want {
			t.Errorf("upstreams (%t, %t) bytes = %d, want %d", tc.video != nil, tc.audio != nil, got, tc.want)
		}
		rate := session.BytesPerSecond()
		if want := float64(tc.want) / 0.35; rate < want*0.999 || rate > want*1.001 {
			t.Errorf("upstreams (%t, %t) bytes/sec = %g, want %g", tc.video != nil, tc.audio != nil, rate, want)
		}
	}
}

func TestFFmpegQualityEnhanceDoesNotDeinterlaceProgressiveVideo(t *testing.T) {
	const sharpen = "unsharp=5:5:0.8:3:3:0.4"
	for _, tc := range []struct {
		opts StreamOptions
		want string
	}{
		{StreamOptions{QualityEnhance: true}, sharpen},
		{StreamOptions{QualityEnhance: true, AutoDeinterlace: true}, "yadif=mode=send_frame:deint=interlaced," + sharpen},
		{StreamOptions{AutoDeinterlace: true, DeinterlaceDoubleRate: true}, "yadif=mode=send_field:deint=interlaced"},
	} {
		opts := tc.opts
		opts.URL = "https://tv.example/media"
		args := BuildFFmpegHLSArgs(opts, opts.URL, "seg%d.ts", "index.m3u8", false)
		if got := ffmpegArg(t, args, "-vf"); got != tc.want {
			t.Errorf("filter = %q, want %q", got, tc.want)
		}
	}
}

func TestHLSPreselectionKeepsMasterStartTag(t *testing.T) {
	const start = "#EXT-X-START:TIME-OFFSET=-12.5,PRECISE=YES"
	const master = "#EXTM3U\n#EXT-X-VERSION:6\n" + start + "\n#EXT-X-STREAM-INF:BANDWIDTH=1000,RESOLUTION=1280x720\nvideo.m3u8\n"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/entry.m3u8" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, master)
	}))
	defer origin.Close()
	for _, cookie := range []bool{false, true} {
		t.Run(fmt.Sprint(cookie), func(t *testing.T) {
			// Use a transport response for the separate cookie path so the
			// same origin fixture serves both cases without shared state.
			rt := round28ProbeTransport(func(req *http.Request) (*http.Response, error) {
				resp, err := origin.Client().Transport.RoundTrip(req)
				if err == nil && cookie {
					resp.Header.Add("Set-Cookie", "session=fixture; Path=/")
				}
				return resp, err
			})
			entry := origin.URL + "/entry.m3u8"
			res, err := ResolveHLSPreselect(t.Context(), &http.Client{Transport: rt}, entry, DPIHigh, nil, "")
			if err != nil || res == nil {
				t.Fatalf("HLS preselection = %+v, %v", res, err)
			}
			if cookie {
				if res.IsMiniMaster || res.URL != entry || len(res.Cookies) != 1 || res.SkippedReason == "" {
					t.Fatalf("cookie-bearing master should remain intact: %+v", res)
				}
			} else if !res.IsMiniMaster || !strings.Contains(res.MiniMasterBody, start+"\n") ||
				!strings.Contains(res.MiniMasterBody, origin.URL+"/video.m3u8") {
				t.Fatalf("mini-master lost the publisher's starting offset or variant: %+v", res)
			}
		})
	}
}
