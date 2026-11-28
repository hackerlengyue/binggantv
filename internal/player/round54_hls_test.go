package player

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"kankan/internal/preview"
)

func TestRound54EnhancedHLSImportsMasterVariables(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe required")
	}
	video := round51Generate(t, ffmpeg, "demo-a.ts", "-f", "lavfi", "-i", "testsrc2=s=128x96:r=12:d=2", "-c:v", "libx264")
	muxed := round51Generate(t, ffmpeg, "demo-a.ts", "-f", "lavfi", "-i", "testsrc2=s=128x96:r=12:d=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-c:v", "libx264", "-c:a", "aac")
	audio := round51Generate(t, ffmpeg, "demo-b.ts", "-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-c:a", "aac")
	for _, definition := range []string{`NAME="stem",VALUE="demo-a"`, `QUERYPARAM="stem"`} {
		for _, withAudio := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/audio=%t", definition, withAudio), func(t *testing.T) {
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/master.m3u8":
						fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:11\n")
						if withAudio {
							fmt.Fprint(w, `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="demo-b",NAME="demo-b",DEFAULT=YES,AUTOSELECT=YES,URI="audio/index.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=160000,RESOLUTION=128x96,AUDIO="{$audioGroup}"
`)
						} else {
							fmt.Fprint(w, "#EXT-X-STREAM-INF:BANDWIDTH=160000,RESOLUTION=128x96\n")
						}
						fmt.Fprintf(w, "video/index.m3u8\n#EXT-X-DEFINE:%s\n#EXT-X-DEFINE:NAME=\"audioGroup\",VALUE=\"demo-b\"\n", definition)
					case "/video/index.m3u8", "/audio/index.m3u8":
						fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:8\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n{$stem}.ts\n#EXT-X-DEFINE:IMPORT=\"stem\"\n#EXT-X-ENDLIST\n")
					case "/video/demo-a.ts":
						if withAudio {
							_, _ = w.Write(video)
						} else {
							_, _ = w.Write(muxed)
						}
					case "/audio/demo-a.ts":
						_, _ = w.Write(audio)
					default:
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(origin.Close)
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				sess := round51Relay(t, ctx, StreamOptions{
					URL: origin.URL + "/master.m3u8?stem=demo-a", HLSPreselect: true, FFmpegPath: ffmpeg,
					DisableSystemProxy: true,
				})
				if sess.upstreamSess == nil || (sess.upstreamSess.miniMasterBody != "") != withAudio {
					t.Fatalf("unexpected HLS preselection path for separate audio=%t", withAudio)
				}
				select {
				case <-sess.cmdDone:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				segment := strings.TrimSuffix(sess.LocalURL, "index.m3u8") + "seg_00000.ts"
				round53CheckSegment(t, ctx, ffmpeg, ffprobe, segment, "h264", "", 128, 96)
			})
		}
	}
}

func TestRound54FFmpegVideoFilters(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe required")
	}
	video := round51Generate(t, ffmpeg, "demo-a.mp4", "-f", "lavfi", "-i", "testsrc2=s=128x96:r=12:d=2", "-c:v", "libx264")
	input := filepath.Join(t.TempDir(), "demo-a.mp4")
	if err := os.WriteFile(input, video, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		opts       StreamOptions
		wantFilter string
		wantRate   string
	}{
		{"copy", StreamOptions{}, "", "12/1"},
		{"legacy single rate", StreamOptions{AutoDeinterlace: true}, "yadif=0:-1:0", "12/1"},
		{"legacy double rate", StreamOptions{AutoDeinterlace: true, DeinterlaceDoubleRate: true}, "yadif=1:-1:0", "24/1"},
		{"legacy double rate alone", StreamOptions{DeinterlaceDoubleRate: true}, "", "12/1"},
		{"quality", StreamOptions{QualityEnhance: true}, "yadif=0:-1:0,unsharp=5:5:0.8:3:3:0.4", "12/1"},
		{"frame interpolation", StreamOptions{FrameInterp: true}, "yadif=1:-1:0", "24/1"},
		{"quality and frame interpolation", StreamOptions{QualityEnhance: true, FrameInterp: true}, "yadif=1:-1:0,unsharp=5:5:0.8:3:3:0.4", "24/1"},
		{"quality and legacy double rate", StreamOptions{QualityEnhance: true, DeinterlaceDoubleRate: true}, "yadif=1:-1:0,unsharp=5:5:0.8:3:3:0.4", "24/1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			playlist := filepath.Join(dir, "demo-a.m3u8")
			opts := tc.opts
			opts.URL, opts.IsFinite = input, true
			args := BuildFFmpegHLSArgs(opts, input, filepath.Join(dir, "demo-b%05d.ts"), playlist, false)
			filterIndex := slices.Index(args, "-vf")
			wantCodec := []string{"-c:v", "copy"}
			if tc.wantFilter == "" {
				if filterIndex != -1 {
					t.Fatalf("unexpected video filter in %v", args)
				}
			} else {
				if filterIndex < 0 || filterIndex+1 >= len(args) || args[filterIndex+1] != tc.wantFilter {
					t.Fatalf("want -vf %s in %v", tc.wantFilter, args)
				}
				wantCodec = []string{"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-pix_fmt", "yuv420p"}
			}
			codecIndex := slices.Index(args, "-c:v")
			codecEnd := codecIndex + len(wantCodec)
			if codecIndex < 0 || codecEnd > len(args) || !slices.Equal(args[codecIndex:codecEnd], wantCodec) {
				t.Fatalf("want codec options %v in %v", wantCodec, args)
			}
			if got := NeedsFFmpegTransmux(opts); got != (tc.wantFilter != "") {
				t.Fatalf("NeedsFFmpegTransmux = %t for %q", got, tc.name)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if out, err := exec.CommandContext(ctx, ffmpeg, append([]string{"-nostdin"}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("FFmpeg: %v\n%s", err, out)
			}
			out, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=r_frame_rate",
				"-of", "default=nw=1:nk=1", playlist).CombinedOutput()
			if err != nil {
				t.Fatalf("FFprobe: %v\n%s", err, out)
			}
			rates := strings.Fields(string(out))
			if len(rates) == 0 {
				t.Fatal("missing output frame rate")
			}
			for _, rate := range rates {
				if rate != tc.wantRate {
					t.Fatalf("output frame rate = %q, want %q", rate, tc.wantRate)
				}
			}
		})
	}
}
