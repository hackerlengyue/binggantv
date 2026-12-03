package player

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const wave7RecordInputs = `
	while [ "$#" -gt 0 ]; do
		if [ "$1" = "-i" ]; then
			printf '%s\n' "$2" >> "$WAVE7_INPUTS"
			input="$2"
			shift
		fi
		last="$1"
		shift
	done
`

func wave7MediaTool(t *testing.T, body string) (tool, inputLog string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the media tool fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	tool, inputLog = filepath.Join(dir, "media-tool"), filepath.Join(dir, "inputs")
	t.Setenv("WAVE7_INPUTS", inputLog)
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nset -eu\n"+wave7RecordInputs+body), 0700); err != nil {
		t.Fatal(err)
	}
	return tool, inputLog
}

func wave7ReadInputs(t *testing.T, inputLog string) []string {
	t.Helper()
	data, err := os.ReadFile(inputLog)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestWave7FusionAudioScopesProbeAndRelayCredentials(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("curl required by the media tool fixture")
	}
	for _, sameOrigin := range []bool{false, true} {
		t.Run(fmt.Sprintf("sameOrigin=%t", sameOrigin), func(t *testing.T) {
			t.Setenv("WAVE7_CURL", curl)
			ffmpeg, inputLog := wave7MediaTool(t, `
				"$WAVE7_CURL" --fail --silent --show-error --noproxy '*' --max-time 3 "$input" >/dev/null
				exit 1
			`)
			var mu sync.Mutex
			var requests []*http.Request
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/audio.aac" {
					mu.Lock()
					requests = append(requests, r.Clone(r.Context()))
					mu.Unlock()
				}
				w.Header().Set("Content-Type", "audio/aac")
				w.Header().Set("Content-Length", "5")
				_, _ = fmt.Fprint(w, "audio")
			})
			video := httptest.NewServer(handler)
			defer video.Close()
			audio := video
			if !sameOrigin {
				audio = httptest.NewServer(handler)
				defer audio.Close()
			}

			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			relay := NewRelayServer(false)
			defer relay.Close()
			addr, epoch, _, err := relay.ensureStarted()
			if err != nil {
				t.Fatal(err)
			}
			headers := map[string]string{
				"Authorization": "Bearer fixture-token",
				"Cookie":        "fixture=1",
				"X-Api-Key":     "fixture-key",
				"Accept":        "audio/*",
			}
			opts := StreamOptions{
				URL: video.URL + "/video.mp4", FusionAudioURL: audio.URL + "/audio.aac",
				Headers: headers, Referer: video.URL + "/portal",
				FFmpegPath: ffmpeg, TranscodeVideo: true, DisableSystemProxy: true, Timeout: 4 * time.Second,
			}
			// The synthetic FFmpeg fetches the second input and then exits.
			if s, err := relay.startFFmpegHLSSessionWithProbe(ctx, addr, epoch, opts, &httpMediaProbe{}); err == nil {
				s.Stop()
				t.Fatal("synthetic ffmpeg unexpectedly started HLS")
			}
			inputs := wave7ReadInputs(t, inputLog)
			if len(inputs) != 2 || !strings.HasPrefix(inputs[1], "http://"+addr+"/") {
				t.Fatalf("FFmpeg received %v, want an audio relay URL", inputs)
			}

			mu.Lock()
			defer mu.Unlock()
			var sawProbe, sawRelay bool
			for _, req := range requests {
				sawProbe = sawProbe || req.Method == http.MethodHead
				sawRelay = sawRelay || (req.Method == http.MethodGet && req.Header.Get("Range") == "")
				for _, name := range []string{"Authorization", "Cookie", "X-Api-Key", "Referer"} {
					want := ""
					if sameOrigin {
						want = headers[name]
						if name == "Referer" {
							want = opts.Referer
						}
					}
					if got := req.Header.Get(name); got != want {
						t.Errorf("%s range=%q %s = %q, want %q", req.Method, req.Header.Get("Range"), name, got, want)
					}
				}
				if got := req.Header.Get("Accept"); got != headers["Accept"] {
					t.Errorf("safe Accept header = %q", got)
				}
			}
			if !sawProbe || !sawRelay {
				t.Fatalf("audio origin did not receive both probe and relay requests: probe=%t relay=%t", sawProbe, sawRelay)
			}
		})
	}
}

func TestWave7FFmpegAndFFprobeUseGuardedHTTPInput(t *testing.T) {
	for _, c := range []struct {
		name, input string
		proxied     bool
	}{
		{"public", "https://stream.example/media.mp4", true},
		{"loopback with userinfo", "http://fixture:password@127.0.0.1:8090/media.mp4", true},
		{"loopback without userinfo", "http://127.0.0.1:8090/media.mp4", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, mode := range []string{"transcode", "probe"} {
				t.Run(mode, func(t *testing.T) {
					tool, inputLog := wave7MediaTool(t, `
						case "$last" in
							index.m3u8) exit 1 ;;
							*) printf '{"streams":[]}\n' ;;
						esac
					`)
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if mode == "probe" {
						if _, err := ProbeStreamInfoWithProxyOpts(ctx, tool, c.input, "", nil, "", true, false); err != nil {
							t.Fatal(err)
						}
					} else {
						relay := NewRelayServer(false)
						defer relay.Close()
						addr, epoch, _, err := relay.ensureStarted()
						if err != nil {
							t.Fatal(err)
						}
						opts := StreamOptions{URL: c.input, FFmpegPath: tool, TranscodeVideo: true, DisableSystemProxy: true}
						if s, err := relay.startFFmpegHLSSessionWithProbe(ctx, addr, epoch, opts, &httpMediaProbe{}); err == nil {
							s.Stop()
							t.Fatal("synthetic ffmpeg unexpectedly started HLS")
						}
					}
					inputs := wave7ReadInputs(t, inputLog)
					if len(inputs) != 1 {
						t.Fatalf("subprocess inputs = %v", inputs)
					}
					if !c.proxied {
						if inputs[0] != c.input {
							t.Fatalf("input = %q, want %q", inputs[0], c.input)
						}
						return
					}
					u, err := url.Parse(inputs[0])
					if err != nil || u.Hostname() != "127.0.0.1" || u.User != nil || inputs[0] == c.input {
						t.Fatalf("input = %q, want a loopback relay URL without userinfo", inputs[0])
					}
				})
			}
		})
	}
}

type wave7FusionSide struct {
	fusionStatusPlayable
	ended, paused bool
	seeks         int
}

func (p *wave7FusionSide) Ended() bool   { return p.ended }
func (p *wave7FusionSide) Playing() bool { return !p.paused && !p.ended }
func (p *wave7FusionSide) Play()         { p.paused = false }
func (p *wave7FusionSide) Pause()        { p.paused = true }
func (p *wave7FusionSide) Seek(d time.Duration) {
	p.seeks++
	p.fusionStatusPlayable.Seek(d)
}

func TestWave7FusionLetsLongerAudioFinishAfterVideoEOF(t *testing.T) {
	video := &wave7FusionSide{fusionStatusPlayable: fusionStatusPlayable{ready: true}}
	audio := &wave7FusionSide{fusionStatusPlayable: fusionStatusPlayable{ready: true}}
	engine := NewFusionSyncEngine(video, audio)
	engine.SetBaseRate(1.25)
	clock := &fusionStatusClock{now: time.Now()}
	engine.nowFn = clock.Now
	if _, started := engine.Step(); !started {
		t.Fatal("Fusion playback did not start")
	}
	clock.Advance(3 * time.Second)
	video.pos, audio.pos = 5*time.Second, 5500*time.Millisecond
	engine.Step()
	if audio.rate == 1.25 {
		t.Fatal("test did not start an audio rate correction")
	}
	audio.Pause()
	engine.heldRole = RoleAudio
	engine.ineffectiveCorrectionCount, engine.seekEscalations = 2, 1
	video.ended = true
	seeks := audio.seeks
	for i := 6; i <= 15; i++ {
		clock.Advance(time.Second)
		audio.pos = time.Duration(i) * time.Second
		drift, corrected := engine.Step()
		if drift != 0 || corrected || audio.seeks != seeks || audio.paused || audio.rate != 1.25 {
			t.Fatalf("audio at %v: drift=%v corrected=%t seeks=%d paused=%t rate=%v", audio.pos, drift, corrected, audio.seeks-seeks, audio.paused, audio.rate)
		}
	}
	audio.ended = true
	engine.Step()
	if engine.heldRole != "" || engine.ineffectiveCorrectionCount != 0 || engine.seekEscalations != 0 {
		t.Fatal("Fusion retained correction state after EOF")
	}
}

func TestWave7FFmpegFusionAudioTrackMappingIsOptional(t *testing.T) {
	opts := StreamOptions{URL: "video.mp4", FusionAudioURL: "audio.aac", AudioTrackIndex: 2}
	args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)
	if !slices.Contains(args, "1:a:2?") || slices.Contains(args, "1:a:2") {
		t.Fatalf("Fusion audio map must allow a missing stream: %v", args)
	}
}
