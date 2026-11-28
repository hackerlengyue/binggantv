package player

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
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

	"kankan/internal/netx"
	"kankan/internal/preview"
	"kankan/internal/testmedia"
)

func round51Generate(t *testing.T, ffmpeg, name string, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), name)
	args = append(append([]string{"-nostdin", "-v", "error"}, args...), path)
	if out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("generate %s: %v\n%s", name, err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func round51Relay(t *testing.T, ctx context.Context, opts StreamOptions) *Session {
	t.Helper()
	opts.ForceTransmux = true
	opts.DisableSystemProxy = true
	opts.MiniBufferTimeSec = 1
	opts.Timeout = 12 * time.Second
	relay := NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	sess, err := relay.StartSession(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func round51Playlist(t *testing.T, ctx context.Context, sess *Session) (string, int, int, float64) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sess.LocalURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("playlist HTTP %d: %v\n%s", res.StatusCode, err, raw)
	}
	var sequence, segments int
	var duration float64
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSpace(line)
		if value, ok := strings.CutPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"); ok {
			sequence, err = strconv.Atoi(value)
			if err != nil {
				t.Fatal(err)
			}
		}
		if value, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			value, _, _ = strings.Cut(value, ",")
			seconds, err := strconv.ParseFloat(value, 64)
			if err != nil {
				t.Fatal(err)
			}
			segment := fmt.Sprintf("seg_%05d.ts", sequence+segments)
			if !strings.Contains(string(raw), "\n"+segment+"\n") {
				t.Fatalf("missing %s:\n%s", segment, raw)
			}
			segments++
			duration += seconds
		}
	}
	return string(raw), sequence, segments, duration
}

func round51CheckCompletePlaylist(t *testing.T, ctx context.Context, sess *Session) {
	t.Helper()
	select {
	case <-sess.cmdDone:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	raw, sequence, segments, duration := round51Playlist(t, ctx, sess)
	if !sess.isFinite || sequence != 0 || segments != 15 || duration != 30 ||
		!strings.Contains(raw, "#EXT-X-PLAYLIST-TYPE:EVENT\n") || !strings.Contains(raw, "#EXT-X-ENDLIST\n") {
		t.Fatalf("complete 30-second playlist: sequence=%d segments=%d duration=%v\n%s", sequence, segments, duration, raw)
	}
}

func round51CheckRollingPlaylist(t *testing.T, ctx context.Context, sess *Session) string {
	t.Helper()
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()
	for {
		raw, sequence, segments, _ := round51Playlist(t, ctx, sess)
		if sess.isFinite || strings.Contains(raw, "#EXT-X-PLAYLIST-TYPE:EVENT") ||
			strings.Contains(raw, "#EXT-X-ENDLIST") || segments > 5 {
			t.Fatalf("expected bounded live playlist:\n%s", raw)
		}
		if sequence >= 5 && segments == 5 {
			// Read the newest segment so the live window cannot evict it while testing.
			return strings.TrimSuffix(sess.LocalURL, "index.m3u8") + fmt.Sprintf("seg_%05d.ts", sequence+segments-1)
		}
		select {
		case <-ticker.C:
		case <-sess.cmdDone:
			t.Fatalf("live relay stopped:\n%s", raw)
		case <-ctx.Done():
			t.Fatalf("playlist did not advance: %v\n%s", ctx.Err(), raw)
		}
	}
}

func TestRound51ChunkedLiveWebMTranscodesVideo(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe are required")
	}
	webm := round51Generate(t, ffmpeg, "demo-a.webm",
		"-f", "lavfi", "-i", "testsrc2=s=96x64:r=10:d=28",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=28",
		"-c:v", "libvpx-vp9", "-deadline", "realtime", "-cpu-used", "8", "-c:a", "libopus", "-live", "1")
	for _, tc := range []struct{ name, path, contentType string }{
		{"WebM MIME", "/demo-a", "video/webm"},
		{"WebM URL", "/demo-a.webm", "application/octet-stream"},
		{"EBML DocType", "/demo-a", "application/octet-stream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := round51ChunkedOrigin(t, tc.contentType, webm, true)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			sess := round51Relay(t, ctx, StreamOptions{URL: origin.URL + tc.path, FFmpegPath: ffmpeg})
			segment := round51CheckRollingPlaylist(t, ctx, sess)
			cmd := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_entries",
				"stream=codec_name,codec_type", "-of", "csv=p=0", segment)
			cmd.Env = netx.NoProxyEnv(os.Environ())
			out, err := cmd.CombinedOutput()
			if err != nil || !bytes.Contains(out, []byte("h264,video")) || !bytes.Contains(out, []byte("aac,audio")) ||
				bytes.Contains(out, []byte(",data")) {
				t.Fatalf("probe live TS: %v\n%s", err, out)
			}
			cmd = exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-xerror", "-i", segment,
				"-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-")
			cmd.Env = netx.NoProxyEnv(os.Environ())
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("decode live TS: %v\n%s", err, out)
			}
		})
	}
}

func round51ChunkedOrigin(t *testing.T, contentType string, media []byte, ongoing bool) *httptest.Server {
	t.Helper()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		if r.Method == http.MethodHead {
			return
		}
		w.(http.Flusher).Flush()
		if _, err := w.Write(media); err == nil && ongoing {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	t.Cleanup(origin.Close)
	return origin
}

func TestRound51EnhancedGzipMP4RangeFallback(t *testing.T) {
	ffmpeg := preview.FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("FFmpeg is required")
	}
	mp4 := round51Generate(t, ffmpeg, "demo-a.mp4",
		"-f", "lavfi", "-i", "color=c=blue:s=64x64:r=10:d=30", "-c:v", "libx264",
		"-g", "20", "-sc_threshold", "0", "-movflags", "+faststart")
	full := testmedia.StoredGzipPayload(t, mp4)
	for _, tc := range []struct{ name, path, total, headType string }{
		{"numeric range total", "/demo-a", "12345", ""},
		{"MP4 URL", "/demo-a.mp4", "*", ""},
		{"MP4 HEAD MIME", "/demo-a", "*", "video/mp4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rangeGets, fullGets atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					if tc.headType == "" {
						w.WriteHeader(http.StatusMethodNotAllowed)
					} else {
						w.Header().Set("Content-Type", tc.headType)
					}
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Encoding", "gzip")
				if r.Header.Get("Range") != "" {
					rangeGets.Add(1)
					w.Header().Set("Content-Range", "bytes 0-511/"+tc.total)
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(full[:512]) // A valid prefix with no gzip trailer.
					return
				}
				fullGets.Add(1)
				w.(http.Flusher).Flush()
				_, _ = w.Write(full)
			}))
			t.Cleanup(origin.Close)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			sess := round51Relay(t, ctx, StreamOptions{URL: origin.URL + tc.path, FFmpegPath: ffmpeg})
			round51CheckCompletePlaylist(t, ctx, sess)
			if got := rangeGets.Load(); got != 1 || fullGets.Load() != 2 {
				t.Fatalf("ranged GETs=%d full GETs=%d, want one range probe, its retry and one FFmpeg GET", got, fullGets.Load())
			}
		})
	}
}

func TestRound51ChunkedMP4PlaylistMode(t *testing.T) {
	ffmpeg := preview.FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("FFmpeg is required")
	}
	for _, tc := range []struct {
		name, path, contentType, flags string
		live                           bool
	}{
		{"fragmented octet stream", "/demo-a", "application/octet-stream", "frag_keyframe+empty_moov+skip_trailer", true},
		{"fragmented MP4", "/demo-a.mp4", "video/mp4", "frag_keyframe+empty_moov+skip_trailer", true},
		{"fast-start MP4", "/demo-a", "application/octet-stream", "+faststart", false},
		{"tail-moov MP4", "/demo-a", "application/octet-stream", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"-f", "lavfi", "-i", "color=c=blue:s=64x64:r=10:d=30", "-c:v", "libx264",
				"-g", "20", "-bf", "0", "-sc_threshold", "0"}
			if tc.flags != "" {
				args = append(args, "-movflags", tc.flags)
			}
			mp4 := round51Generate(t, ffmpeg, "demo-a.mp4", args...)
			origin := round51ChunkedOrigin(t, tc.contentType, mp4, tc.live)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			sess := round51Relay(t, ctx, StreamOptions{URL: origin.URL + tc.path, FFmpegPath: ffmpeg})
			if tc.live {
				round51CheckRollingPlaylist(t, ctx, sess)
			} else {
				round51CheckCompletePlaylist(t, ctx, sess)
			}
		})
	}
}

func TestRound51MatroskaTracksBeyondInitialRange(t *testing.T) {
	ebml := func(id, payload []byte) []byte {
		out := append(bytes.Clone(id), byte(0x40|len(payload)>>8), byte(len(payload)))
		return append(out, payload...)
	}
	header := ebml(ebmlMagic, ebml([]byte{0x42, 0x82}, []byte("matroska")))
	for _, tc := range []struct {
		codec     string
		transcode bool
	}{
		{"V_MPEG4/ISO/AVC", false}, {"V_MPEGH/ISO/HEVC", false}, {"A_OPUS", false},
		{"V_VP8", true}, {"V_VP9", true}, {"V_AV01", true}, {"V_THEORA", true}, {"V_MPEG4/ISO/ASP", true},
	} {
		t.Run(tc.codec, func(t *testing.T) {
			entry := ebml([]byte{0xae}, ebml([]byte{0x86}, []byte(tc.codec)))
			tracks := ebml([]byte{0x16, 0x54, 0xae, 0x6b}, entry)
			payload := append(ebml([]byte{0xec}, make([]byte, 700)), tracks...)
			body := append(bytes.Clone(header), ebml([]byte{0x18, 0x53, 0x80, 0x67}, payload)...)
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				requests.Add(1)
				w.Header().Set("Content-Type", "application/octet-stream")
				if r.Header.Get("Range") != "" {
					w.Header().Set("Content-Range", "bytes 0-511/*")
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(body[:512])
					return
				}
				w.(http.Flusher).Flush()
				_, _ = w.Write(body)
			}))
			defer server.Close()
			probe := probeHTTPMedia(t.Context(), StreamOptions{URL: server.URL + "/demo-a", Timeout: 3 * time.Second})
			if probe.transcodeVideo != tc.transcode || probe.finite || requests.Load() != 2 {
				t.Fatalf("probe=%+v GETs=%d, want live Matroska transcode=%t after extending the range", probe, requests.Load(), tc.transcode)
			}
		})
	}
}

func TestRound51MP4BoxLayout(t *testing.T) {
	box := func(kind string, payload []byte, large bool) []byte {
		header := make([]byte, 8)
		copy(header[4:], kind)
		if large {
			binary.BigEndian.PutUint32(header, 1)
			header = binary.BigEndian.AppendUint64(header, uint64(16+len(payload)))
		} else {
			binary.BigEndian.PutUint32(header, uint32(8+len(payload)))
		}
		return append(header, payload...)
	}
	ftyp := box("ftyp", []byte("isom"), true)
	mvhd := make([]byte, 32)
	mvhd[0] = 1
	binary.BigEndian.PutUint64(mvhd[24:], 30)
	regularMovie := box("mvhd", mvhd, false)
	for _, tc := range []struct {
		name string
		body []byte
		want mp4Layout
	}{
		{"extended moov size and version one duration", box("moov", regularMovie, true), mp4FastStart},
		{"mvex with declared duration", box("moov", append(bytes.Clone(regularMovie), box("mvex", nil, false)...), false), mp4Fragmented},
		{"wide then mdat", append(box("wide", nil, false), box("mdat", nil, false)...), mp4TailMoov},
		{"first fragment", box("moof", nil, false), mp4Fragmented},
		{"oversized moov", box("moov", make([]byte, maxContainerProbeBytes), false), mp4Incomplete},
		{"truncated moov", box("moov", regularMovie, false)[:16], mp4Incomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := mediaPrefix{data: bytes.Clone(ftyp), rest: bytes.NewReader(tc.body)}
			if got := probeMP4Layout(&input); got != tc.want {
				t.Errorf("layout=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestRound51LocalProbeChecksAllVideoTracks(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe are required")
	}
	for _, tc := range []struct {
		name, ext string
		args      []string
		transcode bool
	}{
		{"audio only", ".mka", []string{
			"-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "aac",
		}, false},
		{"H.264", ".mkv", []string{
			"-f", "lavfi", "-i", "color=c=blue:s=64x64:r=10:d=1", "-c:v", "libx264",
		}, false},
		{"H.264 followed by VP9", ".mkv", []string{
			"-f", "lavfi", "-i", "color=c=blue:s=64x64:r=10:d=1",
			"-f", "lavfi", "-i", "color=c=blue:s=96x64:r=10:d=1",
			"-map", "0:v:0", "-map", "1:v:0", "-c:v:0", "libx264", "-c:v:1", "libvpx-vp9",
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "demo-a" + tc.ext
			body := round51Generate(t, ffmpeg, name, tc.args...)
			path := filepath.Join(t.TempDir(), name)
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
			opts := StreamOptions{URL: path, FFprobePath: ffprobe, Timeout: 5 * time.Second}
			if got := localVideoNeedsTranscode(t.Context(), opts); got != tc.transcode {
				t.Fatalf("transcode video = %t, want %t", got, tc.transcode)
			}
		})
	}
}
