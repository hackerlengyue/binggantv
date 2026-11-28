package player

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"kankan/internal/preview"
	"kankan/internal/testmedia"
)

func TestRound50ChunkedMP4KeepsCompleteHLS(t *testing.T) {
	ffmpeg := preview.FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("FFmpeg is required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "demo-a.mp4")
	cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "color=c=blue:s=64x64:r=25:d=30",
		"-c:v", "libx264", "-g", "50", "-sc_threshold", "0", "-movflags", "+faststart", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate MP4: %v\n%s", err, out)
	}
	mp4, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fullGzip := testmedia.StoredGzipPayload(t, mp4)
	partial := fullGzip[:29]
	reader, err := gzip.NewReader(bytes.NewReader(partial))
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := io.ReadAll(reader)
	_ = reader.Close()
	if !probeHasMP4FileType(prefix) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("fixture doesn't contain a truncated gzip range with valid MP4 magic: %q, %v", prefix, err)
	}

	for _, tc := range []struct {
		name string
		gzip bool
	}{
		{name: "chunked MP4"},
		{name: "truncated gzip range with unknown total", gzip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/demo-a" {
					http.NotFound(w, r)
					return
				}
				rangeHeader := r.Header.Get("Range")
				mu.Lock()
				requests = append(requests, r.Method+" "+rangeHeader)
				mu.Unlock()
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				body, status := mp4, http.StatusOK
				if tc.gzip {
					body = fullGzip
					w.Header().Set("Content-Encoding", "gzip")
					if rangeHeader != "" {
						body, status = partial, http.StatusPartialContent
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/*", len(partial)-1))
					}
				}
				w.WriteHeader(status)
				w.(http.Flusher).Flush()
				_, _ = w.Write(body)
			}))
			t.Cleanup(origin.Close)
			opts := StreamOptions{
				URL: origin.URL + "/demo-a", ForceTransmux: true, FFmpegPath: ffmpeg, Timeout: 5 * time.Second,
				DisableSystemProxy: true, MiniBufferTimeSec: 1,
			}
			probe := probeHTTPMedia(ctx, opts)
			if !probe.finite || probe.isPlaylist {
				t.Fatalf("probe = %+v, want finite MP4", probe)
			}
			mu.Lock()
			probeRequests := slices.Clone(requests)
			requests = nil
			mu.Unlock()
			want := []string{"HEAD ", "GET bytes=0-511"}
			if tc.gzip {
				want = append(want, "GET ")
			}
			if !slices.Equal(probeRequests, want) {
				t.Fatalf("probe requests = %q, want %q", probeRequests, want)
			}

			relay := NewRelayServer(false)
			t.Cleanup(func() { _ = relay.Close() })
			sess, err := relay.StartSession(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(sess.Stop)
			if sess.RelayMode != "ffmpeg-hls" || !sess.isFinite {
				t.Fatalf("mode=%s, finite=%t", sess.RelayMode, sess.isFinite)
			}
			select {
			case <-sess.cmdDone:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			resp, err := origin.Client().Get(sess.LocalURL)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK ||
				!playlistHasTag(raw, "#EXT-X-MEDIA-SEQUENCE:0") || !playlistHasTag(raw, "#EXT-X-ENDLIST") {
				t.Fatalf("incomplete playlist HTTP %d, %v:\n%s", resp.StatusCode, err, raw)
			}
			var seconds float64
			var segments int
			for line := range strings.Lines(string(raw)) {
				line = strings.TrimSpace(line)
				if value, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
					number, _, _ := strings.Cut(value, ",")
					duration, err := strconv.ParseFloat(number, 64)
					if err != nil {
						t.Fatal(err)
					}
					seconds += duration
				}
				if strings.HasSuffix(line, ".ts") {
					if want := fmt.Sprintf("seg_%05d.ts", segments); line != want {
						t.Fatalf("segment %d is %q, want %q", segments, line, want)
					}
					segments++
				}
			}
			if segments != 15 || seconds != 30 {
				t.Fatalf("playlist has %d segments and %.3f seconds, want 15 segments and 30 seconds:\n%s", segments, seconds, raw)
			}
		})
	}
}

func TestRound50FiniteContainerProbeWithoutLength(t *testing.T) {
	for _, tc := range []struct {
		name, suffix, mime, prefix string
		finite, knownLength        bool
	}{
		{name: "ISO BMFF with mdat", prefix: "\x00\x00\x00\x10ftypisom\x00\x00\x00\x00\x00\x00\x00\x08mdat", finite: true},
		{name: "incomplete ISO BMFF large-size header", prefix: "\x00\x00\x00\x01ftyp\x00\x00\x00\x00\x00\x00\x00\x20isom"},
		{name: "QuickTime with mdat", prefix: "\x00\x00\x00\x10ftypqt  \x00\x00\x00\x00\x00\x00\x00\x08mdat", finite: true},
		{name: "M4A with mdat", prefix: "\x00\x00\x00\x10ftypM4A \x00\x00\x00\x00\x00\x00\x00\x08mdat", finite: true},
		{name: "bad ftyp size", prefix: "\x00\x00\x00\x0bftypisom"},
		{name: "bad ftyp brand", prefix: "\x00\x00\x00\x18ftyp\x00som"},
		{name: "short ftyp", prefix: "\x00\x00\x00\x18ftyp"},
		{name: "AVI", prefix: "RIFF\x00\x00\x00\x00AVI ", finite: true},
		{name: "WAV", prefix: "RIFF\x00\x00\x00\x00WAVE", finite: true},
		{name: "FLAC", prefix: "fLaC", finite: true},
		{name: "FLV", mime: "video/x-flv", prefix: "FLV\x01\x05"},
		{name: "MPEG-TS", mime: "video/mp2t", prefix: strings.Repeat("\x47"+strings.Repeat("\x00", 187), 3)},
		{name: "Ogg", mime: "audio/ogg", prefix: "OggS"},
		{name: "ADTS", mime: "audio/aac", prefix: "\xff\xf1\x50\x80\x02\x3f\xfc"},
		{name: "MP3", mime: "audio/mpeg", prefix: "ID3"},
		{name: "live HLS", mime: "application/vnd.apple.mpegurl", prefix: "#EXTM3U\n#EXTINF:2,\ndemo-b.ts\n"},
		{name: "live WebM", suffix: ".webm", mime: "video/webm", prefix: "\x1a\x45\xdf\xa3"},
		{name: "live MKV", suffix: ".mkv", mime: "video/x-matroska", prefix: "\x1a\x45\xdf\xa3"},
		{name: "finite WebM", suffix: ".webm", mime: "video/webm", prefix: "\x1a\x45\xdf\xa3", finite: true, knownLength: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				mime := tc.mime
				if mime == "" {
					mime = "application/octet-stream"
				}
				w.Header().Set("Content-Type", mime)
				if tc.knownLength {
					w.Header().Set("Content-Length", strconv.Itoa(len(tc.prefix)))
				} else {
					w.(http.Flusher).Flush()
				}
				_, _ = io.WriteString(w, tc.prefix)
			}))
			t.Cleanup(origin.Close)
			rawURL := origin.URL + "/demo-a" + tc.suffix
			opts := StreamOptions{URL: rawURL, Timeout: time.Second, DisableSystemProxy: true}
			probe := probeHTTPMedia(t.Context(), opts)
			if got := probe.finite || isLikelyFiniteMedia(rawURL); got != tc.finite {
				t.Fatalf("finite=%t, want %t, probe=%+v", got, tc.finite, probe)
			}
		})
	}
}

func TestRound50ExplicitTrackRelaySupportsAudioOnly(t *testing.T) {
	ffprobe := FindFFprobe("")
	if ffprobe == "" {
		t.Skip("FFprobe is required")
	}
	ffmpeg := preview.FindFFmpeg("")
	path := testmedia.MultiTrackM4A(t, ffmpeg, t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	source, err := ProbeStreamInfo(ctx, ffprobe, path, "", nil, false)
	if err != nil || len(source.AudioTracks) != 2 || source.AudioTracks[0].Language != "deu" || source.AudioTracks[1].Language != "fra" {
		t.Fatalf("multi-track fixture metrics=%+v, error=%v", source, err)
	}
	relay := NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	for _, tc := range []struct {
		index          int
		explicit       bool
		rate, channels int
		language       string
	}{
		{0, true, 32000, 1, "deu"},
		{1, true, 48000, 2, "fra"},
		{1, false, 48000, 2, "fra"},
	} {
		t.Run(fmt.Sprintf("track %d explicit %t", tc.index, tc.explicit), func(t *testing.T) {
			sess, err := relay.StartSession(ctx, StreamOptions{
				URL: path, AllowLocalFile: true, FFmpegPath: ffmpeg,
				AudioTrackIndex: tc.index, ExplicitAudioTrack: tc.explicit, Timeout: 5 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(sess.Stop)
			if sess.RelayMode != "ffmpeg-hls" {
				t.Fatalf("session mode=%s, want ffmpeg-hls", sess.RelayMode)
			}
			got, err := ProbeStreamInfoWithProxyOpts(ctx, ffprobe, sess.LocalURL, "", nil, "", true, false)
			if err != nil || got == nil || got.VideoCodec != "" || len(got.AudioTracks) != 1 ||
				got.AudioTracks[0].Language != tc.language || got.AudioSampleRate != tc.rate || got.AudioChannels != tc.channels {
				t.Fatalf("relayed audio metrics=%+v, error=%v, want %s %d Hz %d channels", got, err, tc.language, tc.rate, tc.channels)
			}
		})
	}
}
