package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/netx"
	"kankan/internal/player"
	"kankan/internal/preview"
	"kankan/internal/store"
)

type round47UnknownDurationDecoder struct{ round46VideoDecoder }

func (*round47UnknownDurationDecoder) Duration() time.Duration { return 0 }

func TestRound47ConsecutiveEnhancementRestartsKeepKnownDuration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		received bool
	}{
		{"progress recording disabled", false},
		{"DLNA received with progress recording enabled", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const stream = "http://127.0.0.1/demo-a.mp4"
			dbPath := filepath.Join(t.TempDir(), "demo-a.db")
			st, err := store.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			db, err := sql.Open("sqlite3", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if _, err := db.Exec(`
				CREATE TABLE demo_writes (id TEXT);
				CREATE TRIGGER demo_bookmarks AFTER INSERT ON playback_progress
				BEGIN
					INSERT INTO demo_writes VALUES (new.id);
				END;
			`); err != nil {
				t.Fatal(err)
			}

			a := &app{disableVideoOpen: true}
			var control string
			client := dlna.NewClient(nil)
			if tc.received {
				var work <-chan func()
				a, control, work = round26Receiver(t)
				if err := client.SetAVTransportURI(t.Context(), control, stream, "demo-a"); err != nil {
					t.Fatal(err)
				}
				round23Await(t, work)()
				if err := client.Play(t.Context(), control); err != nil {
					t.Fatal(err)
				}
				round23Await(t, work)()
				if err := client.Pause(t.Context(), control); err != nil {
					t.Fatal(err)
				}
				round23Await(t, work)()
			} else {
				ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: stream}
				a.openChannelInPlayerWithAutoplay("", ch, []model.Channel{ch}, nil, 0, false)
			}
			a.appCtx = t.Context()
			a.store = st
			a.settings.language = "简体中文"
			a.settings.recordPlaybackProgress = tc.received
			a.settings.clearVideoOnSwitch = true
			a.settings.videoEnhanceEnabled = true
			probeTarget := filepath.Join(t.TempDir(), "demo-a.mp4")
			attach := func(vp *ui.VideoPlayer) {
				a.attachVideoPlayer(vp, nil, nil, nil, probeTarget, "", nil, "", false, false, a.player.loadReqID)
			}
			t.Cleanup(a.closePlayerSession)
			attach(newRound27Video(t, &round46VideoDecoder{}))
			a.seekPlayerTo(round46Seek, round46Duration)
			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 600)
			checkPosition := func(stage string) {
				t.Helper()
				view.Frame()
				if got := a.currentPlayerPosition(); got != round46Seek || a.player.seekPos != 0.4 {
					t.Fatalf("%s: position=%s slider=%v, want 12s and 40%%", stage, got, a.player.seekPos)
				}
				if _, found := view.Find("播放进度"); !found {
					t.Fatalf("%s: playback slider is missing", stage)
				}
				if tc.received {
					info, err := client.GetPositionInfo(t.Context(), control)
					if err != nil || info.RelTime != round46Seek || info.TrackDuration != round46Duration {
						t.Fatalf("%s: GetPositionInfo = %+v, %v, want 12s of 30s", stage, info, err)
					}
				}
			}
			checkPosition("before restarts")
			for _, toggle := range []struct {
				name    string
				enabled *bool
			}{
				{"帧率增强（2x 倍帧）", &a.player.frameInterp},
				{"画质增强 (反交错/硬件超分)", &a.player.qualityEnhance},
			} {
				reqID := a.player.loadReqID
				round46ToggleEnhance(t, view, toggle.name)
				if !*toggle.enabled || a.player.loadReqID == reqID || a.player.video != nil {
					t.Fatalf("%s did not restart playback", toggle.name)
				}
				checkPosition(toggle.name + " before attachment")
				replacement := newRound27Video(t, &round47UnknownDurationDecoder{})
				attach(replacement)
				if replacement.Duration() != 0 || replacement.Position() != round46Seek {
					t.Fatalf("replacement decoder duration=%s position=%s, want unknown duration and 12s",
						replacement.Duration(), replacement.Position())
				}
				checkPosition(toggle.name + " after attachment")
			}
			a.closePlayerSession()
			var writes int
			if err := db.QueryRow("SELECT count(*) FROM demo_writes").Scan(&writes); err != nil || writes != 0 {
				t.Fatalf("bookmark writes = %d, %v, want zero", writes, err)
			}
		})
	}
}

func TestRound47FusionDLNACastRequiresEnhancedAndMuxesBothTracks(t *testing.T) {
	var uriCalls atomic.Int32
	assigned := make(chan string, 4)
	renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("SOAPAction"), `#SetAVTransportURI"`) {
			uriCalls.Add(1)
			var envelope struct {
				URI string `xml:"Body>SetAVTransportURI>CurrentURI"`
			}
			if err := xml.NewDecoder(r.Body).Decode(&envelope); err != nil {
				t.Errorf("decode renderer request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			assigned <- envelope.URI
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(renderer.Close)
	ctrl := dlna.NewController(nil)
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
	work := make(chan func(), 4)
	a := &app{appCtx: t.Context(), dlnaCtrl: ctrl, dispatchFn: func(fn func()) { work <- fn }}
	a.settings.castUserAgent = defaultCastUserAgent
	a.player.channel = model.Channel{
		model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.mp4",
		model.KeyIsFusion: "1", model.KeyFusionAudio: "http://127.0.0.1/demo-b.aac",
	}
	dev := dlna.Device{ID: "demo-b", FriendlyName: "demo-b", AVTransportURL: renderer.URL}

	a.castToDLNADeviceAsync(dev)
	if st := a.player.dlnaStatus; st.State == dlna.CastPreparing || st.State == dlna.CastCasting ||
		!strings.Contains(st.Error, "融合频道") || !strings.Contains(st.Error, "增强投屏") ||
		len(a.pendingToasts) != 1 || a.pendingToasts[0].Title != st.Error || uriCalls.Load() != 0 {
		t.Fatalf("Direct Cast status=%+v notices=%+v renderer URI calls=%d", st, a.pendingToasts, uriCalls.Load())
	}

	a.player.dlnaEnhanced = true
	a.castToDLNADeviceAsync(dev)
	round23Await(t, work)()
	if st := a.player.dlnaStatus; st.State != dlna.CastIdle || st.Error == "" || uriCalls.Load() != 0 {
		t.Fatalf("Enhanced Cast without a relay status=%+v renderer URI calls=%d", st, uriCalls.Load())
	}

	relay := player.NewRelayServer(true)
	t.Cleanup(func() { _ = relay.Close() })
	a.lanRelaySrv = relay
	a.player.channel[model.KeyFusionAudio] = "file:///demo-b.aac"
	a.castToDLNADeviceAsync(dev)
	round23Await(t, work)()
	if st := a.player.dlnaStatus; st.State != dlna.CastIdle || st.Error == "" || uriCalls.Load() != 0 {
		t.Fatalf("Enhanced Cast after relay error status=%+v renderer URI calls=%d", st, uriCalls.Load())
	}

	t.Run("FFmpeg and FFprobe", func(t *testing.T) {
		ffmpeg, ffprobe := preview.FindFFmpeg(""), player.FindFFprobe("")
		if ffmpeg == "" || ffprobe == "" {
			t.Skip("FFmpeg and FFprobe are required")
		}

		generate := func(filename string, args ...string) []byte {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			path := filepath.Join(t.TempDir(), filename)
			args = append([]string{"-nostdin", "-v", "error", "-f", "lavfi"}, args...)
			args = append(args, path)
			if output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
				t.Fatalf("generate %s: %v\n%s", filename, err, output)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
		video := generate("demo-a.mp4", "-i", "color=c=blue:s=160x90:r=10:d=3",
			"-an", "-c:v", "libx264", "-g", "10", "-bf", "0", "-movflags", "+faststart")
		audio := generate("demo-b.aac", "-i", "sine=frequency=440:sample_rate=16000:duration=3", "-vn", "-c:a", "aac")

		startOrigin := func(path, contentType string, media []byte) (string, *atomic.Int32) {
			t.Helper()
			gets := new(atomic.Int32)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != path || req.Header.Get("X-Demo") != "sample-header" {
					t.Errorf("origin path=%q header=%q", req.URL.Path, req.Header.Get("X-Demo"))
					http.Error(w, "demo-a", http.StatusForbidden)
					return
				}
				w.Header().Set("Content-Type", contentType)
				if req.Method == http.MethodGet {
					gets.Add(1)
				}
				http.ServeContent(w, req, path, time.Time{}, bytes.NewReader(media))
			}))
			t.Cleanup(server.Close)
			return server.URL + path, gets
		}
		videoURL, videoGets := startOrigin("/demo-a.mp4", "video/mp4", video)
		audioURL, audioGets := startOrigin("/demo-b.aac", "audio/aac", audio)
		a.player.channel[model.KeyFusionVideo] = videoURL
		a.player.channel[model.KeyFusionAudio] = audioURL
		a.player.channel[model.KeyHTTPHeader] = "X-Demo: sample-header"
		a.player.audioOffsetM = 450
		a.settings.homePodMode = true

		a.castToDLNADeviceAsync(dev)
		// The relay can take up to 12 seconds to produce its first segment,
		// and Cast still needs to complete the renderer requests afterward.
		castTimer := time.NewTimer(25 * time.Second)
		defer castTimer.Stop()
		select {
		case done := <-work:
			done()
		case <-castTimer.C:
			t.Fatalf("Enhanced Cast did not finish: controller=%+v, video GETs=%d, audio GETs=%d",
				ctrl.Status(), videoGets.Load(), audioGets.Load())
		}
		st := a.player.dlnaStatus
		if st.State != dlna.CastCasting || !st.Enhanced || st.Error != "" || uriCalls.Load() != 1 {
			t.Fatalf("Enhanced Cast status=%+v renderer URI calls=%d", st, uriCalls.Load())
		}
		uri := round23Await(t, assigned)
		if uri == "" || uri != st.StreamURL || uri == videoURL || uri == audioURL || videoGets.Load() == 0 || audioGets.Load() == 0 {
			t.Fatalf("renderer URI=%q status=%+v video GETs=%d audio GETs=%d", uri, st, videoGets.Load(), audioGets.Load())
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, ffprobe, "-v", "error", "-read_intervals", "%+1", "-show_packets",
			"-show_entries", "packet=codec_type,pts_time", "-of", "json", uri)
		cmd.Env = netx.NoProxyEnv(os.Environ())
		output, err := cmd.Output()
		if err != nil {
			t.Fatalf("FFprobe %s: %v", uri, err)
		}
		var probe struct {
			Packets []struct {
				CodecType string `json:"codec_type"`
				PTS       string `json:"pts_time"`
			} `json:"packets"`
		}
		if err := json.Unmarshal(output, &probe); err != nil {
			t.Fatalf("decode FFprobe output: %v\n%s", err, output)
		}
		starts := make(map[string]float64)
		for _, packet := range probe.Packets {
			if _, seen := starts[packet.CodecType]; seen {
				continue
			}
			start, err := strconv.ParseFloat(packet.PTS, 64)
			if err != nil {
				t.Fatalf("invalid FFprobe packet timestamp: %v\n%s", err, output)
			}
			starts[packet.CodecType] = start
		}
		videoAt, hasVideo := starts["video"]
		audioAt, hasAudio := starts["audio"]
		if !hasVideo || !hasAudio || audioAt-videoAt < 0.33 || audioAt-videoAt > 0.5 {
			t.Fatalf("first packet timestamps = %v, want video and delayed audio with the channel's 450 ms offset", starts)
		}
		if err := ctrl.Stop(t.Context()); err != nil {
			t.Fatalf("stop Enhanced Cast: %v", err)
		}
	})
}
