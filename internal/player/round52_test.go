package player

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"kankan/internal/preview"
	"kankan/internal/testmedia"
)

// Generate padding as it is read so the large-box cases need no large fixture.
type round52Zeroes struct{}

func (round52Zeroes) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func round52BoxHeader(kind string, size int) []byte {
	header := make([]byte, 8)
	binary.BigEndian.PutUint32(header, uint32(size))
	copy(header[4:], kind)
	return header
}

func TestRound52MP4Layout(t *testing.T) {
	const scanBudget = 4 << 20
	ftyp := append(round52BoxHeader("ftyp", 16), "isom\x00\x00\x00\x00"...)
	for _, tc := range []struct {
		name                           string
		movieSize, leadingSize, cutoff int
		duration                       uint32
		fragmented                     bool
		want                           mp4Layout
	}{
		{name: "30 KiB movie", movieSize: 30 << 10, duration: 240, want: mp4FastStart},
		{name: "large leading boxes", movieSize: 30 << 10, leadingSize: 20 << 10, duration: 240, want: mp4FastStart},
		{name: "movie beyond scan budget", movieSize: scanBudget + 16, duration: 240, want: mp4FastStart},
		{name: "unknown duration beyond scan budget", movieSize: scanBudget + 16, want: mp4Incomplete},
		{name: "complete movie with zero duration", movieSize: 30 << 10, want: mp4Fragmented},
		{name: "large udta before mvex", movieSize: 30 << 10, duration: 240, fragmented: true, want: mp4Fragmented},
		{name: "512-byte partial movie", movieSize: 30 << 10, cutoff: 512, duration: 240, want: mp4Incomplete},
		{name: "512-byte partial movie beyond scan budget", movieSize: scanBudget + 16, cutoff: 512, duration: 240, want: mp4Incomplete},
		{name: "512-byte partial child header", movieSize: 508 + 1024 - len(ftyp), cutoff: 512, duration: 240, fragmented: true, want: mp4Incomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts := []io.Reader{bytes.NewReader(ftyp)}
			if tc.leadingSize != 0 {
				for _, kind := range []string{"free", "meta", "udta"} {
					parts = append(parts, bytes.NewReader(round52BoxHeader(kind, tc.leadingSize)),
						io.LimitReader(round52Zeroes{}, int64(tc.leadingSize-8)))
				}
			}
			mvhd := append(round52BoxHeader("mvhd", 28), make([]byte, 20)...)
			binary.BigEndian.PutUint32(mvhd[24:], tc.duration)
			paddingKind := "trak"
			paddingSize := tc.movieSize - 8 - len(mvhd)
			var trailer []byte
			if tc.fragmented {
				paddingKind = "udta"
				trailer = round52BoxHeader("mvex", 1024)
				paddingSize -= 1024
			}
			parts = append(parts, bytes.NewReader(round52BoxHeader("moov", tc.movieSize)), bytes.NewReader(mvhd),
				bytes.NewReader(round52BoxHeader(paddingKind, paddingSize)), io.LimitReader(round52Zeroes{}, int64(paddingSize-8)),
				bytes.NewReader(trailer), round52Zeroes{})
			var stream io.Reader = io.MultiReader(parts...)
			wantRead := min(len(ftyp)+3*tc.leadingSize+tc.movieSize, scanBudget)
			if tc.fragmented {
				wantRead -= 1024 - len(trailer)
			}
			if tc.cutoff > 0 {
				stream = io.LimitReader(stream, int64(tc.cutoff))
				wantRead = tc.cutoff
			}
			const readLimit = scanBudget + 1
			read := &io.LimitedReader{R: stream, N: readLimit}
			initial, err := io.ReadAll(io.LimitReader(read, 512))
			if err != nil {
				t.Fatal(err)
			}
			prefix := mediaPrefix{data: bytes.Clone(initial), rest: read}
			if got := probeMP4Layout(&prefix); got != tc.want {
				t.Fatalf("layout=%v, want %v", got, tc.want)
			}
			if got := readLimit - read.N; got != int64(wantRead) || !bytes.Equal(prefix.data, initial) {
				t.Fatalf("probe read %d bytes and kept a %d-byte prefix, want %d bytes read and original prefix", got, len(prefix.data), wantRead)
			}
			if tc.cutoff > 0 && !errors.Is(prefix.err, io.EOF) && !errors.Is(prefix.err, io.ErrUnexpectedEOF) {
				t.Fatalf("truncated probe error = %v, want EOF", prefix.err)
			}
		})
	}
}

func round52FindBox(t *testing.T, data []byte, kind string) (offset, size int) {
	t.Helper()
	for offset = 0; len(data)-offset >= 8; offset += size {
		size = int(binary.BigEndian.Uint32(data[offset:]))
		if size < 8 || size > len(data)-offset {
			break
		}
		if string(data[offset+4:offset+8]) == kind {
			return offset, size
		}
	}
	t.Fatalf("missing %s box in fixture", kind)
	return 0, 0
}

func TestRound52EnhancedChunkedFastStartKeepsAllSegments(t *testing.T) {
	ffmpeg := preview.FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("FFmpeg is required")
	}
	mp4 := round51Generate(t, ffmpeg, "demo-b.mp4",
		"-f", "lavfi", "-i", "testsrc2=s=128x96:r=30:d=240", "-c:v", "libx264", "-preset", "ultrafast",
		"-g", "60", "-bf", "0", "-sc_threshold", "0", "-movflags", "+faststart")
	moov, size := round52FindBox(t, mp4, "moov")
	mdat, _ := round52FindBox(t, mp4, "mdat")
	if size <= maxContainerProbeBytes || moov+8 >= 512 || moov+size > mdat {
		t.Fatalf("expected a large front-loaded moov, got offset=%d size=%d mdat=%d", moov, size, mdat)
	}
	gzipMP4 := testmedia.StoredGzipPayload(t, mp4)
	for _, tc := range []struct {
		name, contentType, encoding string
		body                        []byte
		partial                     bool
	}{
		{name: "chunked 200", contentType: "video/mp4", body: mp4},
		{name: "unknown-total 206 then chunked 200", contentType: "application/octet-stream", body: mp4, partial: true},
		{name: "gzipped chunked 200", contentType: "video/mp4", encoding: "gzip", body: gzipMP4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rangeHeader := r.Header.Get("Range")
				mu.Lock()
				requests = append(requests, r.Method+" "+rangeHeader)
				mu.Unlock()
				w.Header().Set("Content-Type", tc.contentType)
				if r.Method == http.MethodHead {
					w.(http.Flusher).Flush()
					return
				}
				if tc.partial && rangeHeader == "bytes=0-511" {
					w.Header().Set("Content-Range", "bytes 0-511/*")
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(tc.body[:512])
					return
				}
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				w.(http.Flusher).Flush()
				_, _ = w.Write(tc.body)
			}))
			t.Cleanup(origin.Close)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			opts := StreamOptions{URL: origin.URL + "/demo-b.mp4", FFmpegPath: ffmpeg, DisableSystemProxy: true, Timeout: 3 * time.Second}
			probe := probeHTTPMedia(ctx, opts)
			mu.Lock()
			probeRequests := slices.Clone(requests)
			mu.Unlock()
			want := []string{"HEAD ", "GET bytes=0-511"}
			if tc.partial {
				want = append(want, "GET ")
			}
			if !slices.Equal(probeRequests, want) {
				t.Errorf("probe requests = %q, want %q", probeRequests, want)
			}
			if !probe.finite || probe.liveMP4 || probe.cacheInput {
				t.Errorf("probe=%+v, want finite fast-start MP4", probe)
			}

			sess := round51Relay(t, ctx, opts)
			select {
			case <-sess.cmdDone:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			raw, sequence, segments, duration := round51Playlist(t, ctx, sess)
			if sess.RelayMode != "ffmpeg-hls" || !sess.isFinite || sequence != 0 || segments != 120 || duration != 240 ||
				!strings.Contains(raw, "#EXT-X-MEDIA-SEQUENCE:0\n") ||
				!strings.Contains(raw, "#EXT-X-PLAYLIST-TYPE:EVENT\n") || !strings.Contains(raw, "#EXT-X-ENDLIST\n") {
				t.Errorf("mode=%s finite=%t sequence=%d segments=%d duration=%.3f\n%s", sess.RelayMode, sess.isFinite, sequence, segments, duration, raw)
			}
			segmentURL := strings.TrimSuffix(sess.LocalURL, "index.m3u8") + "seg_00000.ts"
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, segmentURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("seg_00000.ts HTTP %d, want 200", resp.StatusCode)
			}
		})
	}
}

func TestRound52EnhancedChunkedFragmentedMP4StaysRolling(t *testing.T) {
	ffmpeg := preview.FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("FFmpeg is required")
	}
	mp4 := round51Generate(t, ffmpeg, "demo-a.mp4",
		"-f", "lavfi", "-i", "testsrc2=s=64x64:r=10:d=30", "-c:v", "libx264", "-preset", "ultrafast",
		"-g", "20", "-bf", "0", "-sc_threshold", "0", "-movflags", "frag_keyframe+empty_moov+skip_trailer+default_base_moof")
	moov, size := round52FindBox(t, mp4, "moov")
	mvex, _ := round52FindBox(t, mp4[moov+8:moov+size], "mvex")
	mvex += moov + 8
	padding := make([]byte, 20<<10)
	copy(padding, round52BoxHeader("udta", len(padding)))
	copy(padding[8:], round52BoxHeader("free", len(padding)-8))
	padded := slices.Concat(mp4[:mvex], padding, mp4[mvex:])
	binary.BigEndian.PutUint32(padded[moov:], uint32(size+len(padding)))
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{name: "small moov", body: mp4},
		{name: "large udta before mvex", body: padded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := round51ChunkedOrigin(t, "video/mp4", tc.body, true)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			sess := round51Relay(t, ctx, StreamOptions{URL: origin.URL + "/demo-a.mp4", FFmpegPath: ffmpeg})
			round51CheckRollingPlaylist(t, ctx, sess)
		})
	}
}
