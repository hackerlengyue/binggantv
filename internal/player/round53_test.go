package player

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/preview"
)

func round53Fetch(t *testing.T, ctx context.Context, target string) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: HTTP %d, %v", target, resp.StatusCode, err)
	}
	return body
}

func round53WaitForVOD(t *testing.T, ctx context.Context, sess *Session, wantSeconds float64, wantSegments int) string {
	t.Helper()
	select {
	case <-sess.cmdDone:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	raw, sequence, segments, duration := round51Playlist(t, ctx, sess)
	if !sess.isFinite || sequence != 0 || segments != wantSegments || duration != wantSeconds ||
		!strings.Contains(raw, "#EXT-X-PLAYLIST-TYPE:EVENT\n") || !strings.Contains(raw, "#EXT-X-ENDLIST\n") {
		t.Fatalf("finite=%t sequence=%d segments=%d duration=%v\n%s", sess.isFinite, sequence, segments, duration, raw)
	}
	segment := strings.TrimSuffix(sess.LocalURL, "index.m3u8") + "seg_00000.ts"
	if len(round53Fetch(t, ctx, segment)) == 0 {
		t.Fatal("empty first segment")
	}
	return segment
}

func round53CheckSegment(t *testing.T, ctx context.Context, ffmpeg, ffprobe, segment, codec, profile string, width, height int) {
	t.Helper()
	out, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_entries",
		"stream=codec_type,codec_name,width,height,profile", "-of", "json", segment).Output()
	if err != nil {
		t.Fatalf("FFprobe: %v", err)
	}
	var info struct {
		Streams []struct {
			Type    string `json:"codec_type"`
			Codec   string `json:"codec_name"`
			Profile string `json:"profile"`
			Width   int    `json:"width"`
			Height  int    `json:"height"`
		}
	}
	if err := json.Unmarshal(out, &info); err != nil {
		t.Fatal(err)
	}
	var video, audio int
	for _, stream := range info.Streams {
		switch stream.Type {
		case "video":
			video++
			if stream.Codec != codec || stream.Width != width || stream.Height != height ||
				(profile != "" && stream.Profile != profile) {
				t.Fatalf("video=%+v, want %s %s %dx%d", stream, codec, profile, width, height)
			}
		case "audio":
			audio++
			if stream.Codec != "aac" {
				t.Fatalf("audio=%+v, want AAC", stream)
			}
		default:
			t.Fatalf("unexpected stream %+v", stream)
		}
	}
	if video != 1 || audio != 1 {
		t.Fatalf("expected one video and one audio stream: %s", out)
	}
	if out, err := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-xerror", "-i", segment,
		"-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-").CombinedOutput(); err != nil {
		t.Fatalf("decode segment: %v\n%s", err, out)
	}
}

func TestRound53EnhancedRemoteMP4Codecs(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe are required")
	}
	encoders, err := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-encoders").Output()
	if err != nil {
		t.Fatal(err)
	}
	av1Encoder := []string{"-c:v", "libsvtav1", "-preset", "12", "-svtav1-params", "lp=1"}
	if !bytes.Contains(encoders, []byte(" libsvtav1 ")) {
		av1Encoder = []string{"-c:v", "libaom-av1", "-cpu-used", "8", "-threads", "2"}
	}
	h264Encoder := []string{"-c:v", "libx264", "-profile:v", "high", "-g", "24", "-sc_threshold", "0"}
	for _, tc := range []struct {
		name, tag, outputCodec, outputProfile string
		encoder                               []string
		tail, transcode                       bool
	}{
		{"AV1", "av01", "h264", "Constrained Baseline", av1Encoder, false, true},
		{"MPEG-4 Part 2", "mp4v", "h264", "Constrained Baseline", []string{"-c:v", "mpeg4"}, false, true},
		{"H.264", "avc1", "h264", "High", h264Encoder, false, false},
		{"HEVC", "hvc1", "hevc", "Main", []string{"-c:v", "libx265", "-x265-params", "pools=1:frame-threads=1:keyint=24"}, false, false},
		{"MPEG-4 Part 2 with tail moov", "mp4v", "h264", "Constrained Baseline", []string{"-c:v", "mpeg4"}, true, true},
		{"H.264 with tail moov", "avc1", "h264", "High", h264Encoder, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !bytes.Contains(encoders, []byte(" "+tc.encoder[1]+" ")) {
				t.Skipf("FFmpeg encoder %s is required", tc.encoder[1])
			}
			args := []string{"-f", "lavfi", "-i", "testsrc2=s=128x96:r=12:d=3",
				"-f", "lavfi", "-i", "sine=frequency=440:duration=3"}
			args = append(args, tc.encoder...)
			args = append(args, "-tag:v", tc.tag, "-c:a", "aac")
			if !tc.tail {
				args = append(args, "-movflags", "+faststart")
			}
			mp4 := round51Generate(t, ffmpeg, "demo-a.mp4", args...)
			var ranged, full atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "video/mp4")
				if r.Method == http.MethodGet {
					switch r.Header.Get("Range") {
					case "bytes=0-511":
						ranged.Add(1)
					case "":
						full.Add(1)
					}
				}
				http.ServeContent(w, r, "demo-a.mp4", time.Time{}, bytes.NewReader(mp4))
			}))
			t.Cleanup(origin.Close)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			opts := StreamOptions{URL: origin.URL + "/demo-a.mp4", FFmpegPath: ffmpeg, FFprobePath: ffprobe, Timeout: 3 * time.Second}
			probe := probeHTTPMedia(ctx, opts)
			transcode := tc.transcode || (tc.tag == "hvc1" && runtime.GOOS != "darwin")
			if !probe.finite || probe.unknownMP4Codec != tc.tail || probe.cacheInput ||
				(!tc.tail && (probe.transcodeVideo != transcode || ranged.Load() != 1 || full.Load() != 1)) {
				t.Fatalf("probe=%+v ranged=%d full=%d", probe, ranged.Load(), full.Load())
			}
			sess := round51Relay(t, ctx, opts)
			select {
			case <-sess.cmdDone:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			segment := strings.TrimSuffix(sess.LocalURL, "index.m3u8") + "seg_00000.ts"
			outputCodec, outputProfile := tc.outputCodec, tc.outputProfile
			if tc.tag == "hvc1" {
				if runtime.GOOS == "darwin" {
					segment = sess.LocalURL
				} else {
					outputCodec, outputProfile = "h264", "Constrained Baseline"
				}
			}
			round53CheckSegment(t, ctx, ffmpeg, ffprobe, segment, outputCodec, outputProfile, 128, 96)
		})
	}
}

func TestRound53ShortPartialMP4RetainsAllSegments(t *testing.T) {
	ffmpeg := preview.FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("FFmpeg is required")
	}
	mp4 := round53GenerateMP4(t, ffmpeg, 240, "+faststart")
	var mu sync.Mutex
	var requests []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeHeader := r.Header.Get("Range")
		mu.Lock()
		requests = append(requests, r.Method+" "+rangeHeader)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/octet-stream")
		switch {
		case r.Method == http.MethodHead:
			return
		case rangeHeader == "bytes=0-511":
			w.Header().Set("Content-Range", "bytes 0-255/*")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(mp4[:256])
		case rangeHeader == "":
			w.(http.Flusher).Flush()
			_, _ = w.Write(mp4)
		default:
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		}
	}))
	t.Cleanup(origin.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	sess := round51Relay(t, ctx, StreamOptions{URL: origin.URL + "/demo-a", FFmpegPath: ffmpeg})
	round53WaitForVOD(t, ctx, sess, 240, 120)
	mu.Lock()
	defer mu.Unlock()
	want := []string{"HEAD ", "GET bytes=0-511", "GET "}
	if len(requests) < len(want) || !slices.Equal(requests[:len(want)], want) {
		t.Fatalf("requests %q must start with %q", requests, want)
	}
}

func round53GenerateMP4(t *testing.T, ffmpeg string, seconds int, flags string) []byte {
	t.Helper()
	return round51Generate(t, ffmpeg, "demo-a.mp4", "-f", "lavfi", "-i", fmt.Sprintf("testsrc2=s=64x64:r=10:d=%d", seconds),
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "20", "-bf", "0", "-sc_threshold", "0", "-movflags", flags)
}

func round53PaddedMP4(t *testing.T, mp4 []byte, kind string, bytesOfPadding int) []byte {
	t.Helper()
	moov, size := round52FindBox(t, mp4, "moov")
	padded := bytes.Clone(mp4)
	children := padded[moov+8 : moov+size]
	for _, kind := range []string{"trak", "mdia", "minf", "stbl", "stco"} {
		at, size := round52FindBox(t, children, kind)
		children = children[at+8 : at+size]
	}
	for i := range int(binary.BigEndian.Uint32(children[4:8])) {
		at := 8 + i*4
		binary.BigEndian.PutUint32(children[at:], binary.BigEndian.Uint32(children[at:])+uint32(bytesOfPadding))
	}
	padding := make([]byte, bytesOfPadding)
	copy(padding, round52BoxHeader(kind, bytesOfPadding))
	return slices.Concat(padded[:moov], padding, padded[moov:])
}

func TestRound53EnhancedMP4LayoutKeepsFiniteAndLiveSeparate(t *testing.T) {
	ffmpeg := preview.FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("FFmpeg is required")
	}
	mp4 := round53GenerateMP4(t, ffmpeg, 30, "+faststart")
	mvhd := bytes.Clone(mp4)
	moov, size := round52FindBox(t, mvhd, "moov")
	mvhdOffset, _ := round52FindBox(t, mvhd[moov+8:moov+size], "mvhd")
	mvhdPayload := moov + mvhdOffset + 16
	if mvhd[mvhdPayload] != 0 || binary.BigEndian.Uint32(mvhd[mvhdPayload+16:]) == 0 {
		t.Fatal("expected a version 0 mvhd with nonzero duration")
	}
	clear(mvhd[mvhdPayload+16 : mvhdPayload+20])
	t.Run("zero movie duration", func(t *testing.T) {
		origin := round51ChunkedOrigin(t, "application/octet-stream", mvhd, false)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		sess := round51Relay(t, ctx, StreamOptions{URL: origin.URL + "/demo-a", FFmpegPath: ffmpeg})
		round53WaitForVOD(t, ctx, sess, 30, 15)
	})
	for _, tc := range []struct {
		kind string
		size int
	}{
		{"free", 5 << 20},
		{"skip", 5 << 20},
		{"wide", 5 << 20},
		{"free", maxMP4PaddingBytes + 1024},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.kind, tc.size), func(t *testing.T) {
			padded := round53PaddedMP4(t, mp4, tc.kind, tc.size)
			origin := round51ChunkedOrigin(t, "application/octet-stream", padded, false)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			opts := StreamOptions{URL: origin.URL + "/demo-a", FFmpegPath: ffmpeg, Timeout: 3 * time.Second}
			probe := probeHTTPMedia(ctx, opts)
			if !probe.finite || probe.liveMP4 || probe.unknownMP4Codec != (tc.size > maxMP4PaddingBytes) {
				t.Fatalf("padded finite MP4: %+v", probe)
			}
			round53WaitForVOD(t, ctx, round51Relay(t, ctx, opts), 30, 15)
		})
	}
	t.Run("ongoing fragmented stream", func(t *testing.T) {
		fragmented := round53GenerateMP4(t, ffmpeg, 30, "frag_keyframe+empty_moov+skip_trailer+default_base_moof")
		origin := round51ChunkedOrigin(t, "application/octet-stream", fragmented, true)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		opts := StreamOptions{URL: origin.URL + "/demo-a", FFmpegPath: ffmpeg}
		segment := round51CheckRollingPlaylist(t, ctx, round51Relay(t, ctx, opts))
		round53Fetch(t, ctx, segment)
	})
}

func TestRound53MP4SampleTableSignalAndVideoEntries(t *testing.T) {
	box := func(kind string, payload ...[]byte) []byte {
		body := slices.Concat(payload...)
		return append(round52BoxHeader(kind, len(body)+8), body...)
	}
	ftyp := box("ftyp", []byte("isom"))
	handler := box("hdlr", []byte("\x00\x00\x00\x00\x00\x00\x00\x00vide"))
	stts := box("stts", []byte("\x00\x00\x00\x00\x00\x00\x00\x01"))
	for _, codec := range []string{"avc1", "avc3", "hvc1", "hev1", "av01", "mp4v", "vp09", "vp08"} {
		t.Run(codec, func(t *testing.T) {
			stsd := box("stsd", []byte("\x00\x00\x00\x00\x00\x00\x00\x01"), box(codec))
			moov := box("moov", box("trak", box("mdia", box("minf", box("stbl", stsd, stts)), handler)))
			prefix := mediaPrefix{data: ftyp, rest: bytes.NewReader(moov)}
			got := probeMP4Media(&prefix)
			transcode := !slices.Contains([]string{"avc1", "avc3", "hvc1", "hev1"}, codec)
			if got.layout != mp4FastStart || !got.videoCodecKnown || got.transcodeVideo != transcode {
				t.Fatalf("%s: %+v, want finite, codec known, transcode=%t", codec, got, transcode)
			}
		})
	}
}

func TestRound53MasterPlaylistExpandsVariables(t *testing.T) {
	base, err := url.Parse("http://127.0.0.1/demo-a/master.m3u8?demo=demo-c")
	if err != nil {
		t.Fatal(err)
	}
	master, err := ParseMasterPlaylist(`#EXTM3U
#EXT-X-VERSION:11
#EXT-X-DEFINE:NAME="path",VALUE="demo-b"
#EXT-X-DEFINE:QUERYPARAM="demo"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="demo-a",NAME="demo-a",URI="{$path}/{$demo}-audio.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=160000,RESOLUTION=128x96,AUDIO="demo-a"
{$path}/{$demo}.m3u8
`, base)
	if err != nil || master == nil || len(master.Variants) != 1 || len(master.Renditions) != 1 {
		t.Fatalf("master=%+v err=%v", master, err)
	}
	mini := BuildMiniMaster(master, master.Variants[0], base)
	for _, want := range []string{
		`URI="http://127.0.0.1/demo-a/demo-b/demo-c-audio.m3u8"`,
		"http://127.0.0.1/demo-a/demo-b/demo-c.m3u8",
	} {
		if !strings.Contains(mini, want) {
			t.Errorf("mini master missing %s\n%s", want, mini)
		}
	}
}

func TestRound53EnhancedHLSPreselectsLowQuality(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe are required")
	}
	makeSegment := func(size string) []byte {
		return round51Generate(t, ffmpeg, "demo-a.ts", "-f", "lavfi", "-i", "testsrc2=s="+size+":r=12:d=2",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-c:v", "libx264", "-c:a", "aac")
	}
	high, low := makeSegment("320x240"), makeSegment("128x96")
	var highHits, lowHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/demo-a/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:11
#EXT-X-DEFINE:NAME="high",VALUE="demo-b"
#EXT-X-DEFINE:QUERYPARAM="low"
#EXT-X-STREAM-INF:BANDWIDTH=500000,RESOLUTION=320x240
{$high}/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=100000,RESOLUTION=128x96
{$low}/index.m3u8
`)
		case "/demo-a/demo-b/index.m3u8", "/demo-a/demo-c/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:2,\ndemo-a.ts\n#EXT-X-ENDLIST\n")
		case "/demo-a/demo-b/demo-a.ts":
			highHits.Add(1)
			_, _ = w.Write(high)
		case "/demo-a/demo-c/demo-a.ts":
			lowHits.Add(1)
			_, _ = w.Write(low)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	sess := round51Relay(t, ctx, StreamOptions{
		URL: origin.URL + "/demo-a/master.m3u8?low=demo-c", FFmpegPath: ffmpeg, HLSPreselect: true,
		PreferredDPI: ParsePreferredDPI("流畅优先"),
	})
	select {
	case <-sess.cmdDone:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !sess.isFinite || highHits.Load() != 0 || lowHits.Load() == 0 {
		t.Fatalf("finite=%t high hits=%d low hits=%d", sess.isFinite, highHits.Load(), lowHits.Load())
	}
	segment := strings.TrimSuffix(sess.LocalURL, "index.m3u8") + "seg_00000.ts"
	round53CheckSegment(t, ctx, ffmpeg, ffprobe, segment, "h264", "", 128, 96)
}
