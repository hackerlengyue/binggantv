package player

import (
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/source"
)

func BenchmarkServeLocalHLSSegment(b *testing.B) {
	const size = 256 << 10
	sess := &Session{tempDir: b.TempDir()}
	if err := os.WriteFile(filepath.Join(sess.tempDir, "part.m4s"), make([]byte, size), 0600); err != nil {
		b.Fatal(err)
	}
	relay := &RelayServer{sessions: map[string]*Session{"test": sess}}
	for _, tc := range []struct {
		name, byteRange string
		size, status    int
	}{
		{"full", "", size, http.StatusOK},
		{"range", "bytes=65536-131071", 65536, http.StatusPartialContent},
	} {
		b.Run(tc.name, func(b *testing.B) {
			req := httptest.NewRequest(http.MethodGet, "/hls/test/part.m4s", nil)
			if tc.byteRange != "" {
				req.Header.Set("Range", tc.byteRange)
			}
			w := &relayBenchmarkWriter{header: make(http.Header)}
			startBytes := sess.TotalBytes()
			b.SetBytes(int64(tc.size))
			b.ReportAllocs()
			for b.Loop() {
				clear(w.header)
				w.status, w.bytes = 0, 0
				relay.handleLocalHLS(w, req)
				if w.status != tc.status || w.bytes != tc.size {
					b.Fatalf("HTTP %d, %d bytes", w.status, w.bytes)
				}
			}
			if delta := sess.TotalBytes() - startBytes; delta != int64(b.N)*int64(tc.size) {
				b.Fatalf("counted %d bytes over %d responses", delta, b.N)
			}
		})
	}
}

func BenchmarkRelayMedia(b *testing.B) {
	for _, tc := range []struct {
		name, path, contentType string
		size                    int
	}{
		{"TS", "/segment.ts", "video/mp2t", 256 << 10},
		{"FLV", "/live.flv", "video/x-flv", 1 << 20},
	} {
		b.Run(tc.name, func(b *testing.B) {
			body := strings.Repeat("x", tc.size)
			client := &http.Client{Transport: relayBenchmarkTransport(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"Content-Type": {tc.contentType}},
					ContentLength: int64(len(body)),
					Body:          io.NopCloser(strings.NewReader(body)),
					Request:       req,
				}, nil
			})}
			relay := NewRelayServer(false)
			b.Cleanup(func() { relay.Close() })
			session, err := relay.StartHTTPProxySession(b.Context(), StreamOptions{
				URL: "http://127.0.0.1" + tc.path, HTTPClient: client,
				Headers: map[string]string{
					"Accept": "*/*", "Accept-Language": "en", "X-Provider": "demo",
				},
			})
			if err != nil {
				b.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, session.LocalURL, nil)
			w := &relayBenchmarkWriter{header: make(http.Header)}
			b.SetBytes(int64(tc.size))
			b.ReportAllocs()
			for b.Loop() {
				clear(w.header)
				w.status, w.bytes = 0, 0
				relay.handleProxy(w, req)
				if w.status != http.StatusOK || w.bytes != tc.size {
					b.Fatalf("response status %d, bytes %d", w.status, w.bytes)
				}
			}
		})
	}
}

type relayBenchmarkTransport func(*http.Request) (*http.Response, error)

func (t relayBenchmarkTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t(req)
}

type relayBenchmarkWriter struct {
	header http.Header
	status int
	bytes  int
}

func (w *relayBenchmarkWriter) Header() http.Header              { return w.header }
func (w *relayBenchmarkWriter) WriteHeader(status int)           { w.status = status }
func (w *relayBenchmarkWriter) Flush()                           {}
func (w *relayBenchmarkWriter) SetWriteDeadline(time.Time) error { return nil }

func (w *relayBenchmarkWriter) Write(p []byte) (int, error) {
	w.bytes += len(p)
	return len(p), nil
}

func BenchmarkPlaybackHotPaths(b *testing.B) {
	b.Run("MediaPrefix", func(b *testing.B) {
		data := strings.Repeat("a", 24<<10)
		initial := []byte(data[:512])
		rest := data[512:]
		reader := strings.NewReader(rest)
		b.ReportAllocs()
		for b.Loop() {
			reader.Reset(rest)
			p := mediaPrefix{data: initial[:len(initial):len(initial)], rest: reader}
			for _, size := range [...]int{527, 600, 615, 24 << 10} {
				if !p.readToLimit(size, maxFLVProbeBytes) {
					b.Fatal("incomplete prefix")
				}
			}
		}
	})
	b.Run("MP4Boxes", func(b *testing.B) {
		var box [8]byte
		binary.BigEndian.PutUint32(box[:4], uint32(len(box)))
		copy(box[4:], "skip")
		header := strings.Repeat(string(box[:]), 24)
		copy(box[4:], "mdat")
		data := []byte(header + string(box[:]))
		reader := strings.NewReader("")
		b.ReportAllocs()
		for b.Loop() {
			p := mediaPrefix{data: data, rest: reader}
			if probeMP4Layout(&p) != mp4TailMoov {
				b.Fatal("unexpected MP4 layout")
			}
		}
	})
	b.Run("MasterPlaylist", func(b *testing.B) {
		raw := "#EXTM3U\n" + strings.Repeat("#EXT-X-STREAM-INF:BANDWIDTH=2400000,RESOLUTION=1920x1080\nvariant.m3u8\n", 16)
		b.ReportAllocs()
		for b.Loop() {
			if mp, err := ParseMasterPlaylist(raw); err != nil || len(mp.Variants) != 16 {
				b.Fatal("incomplete master playlist", err)
			}
		}
	})
	b.Run("MiniMasterStreamInf", func(b *testing.B) {
		line := `#EXT-X-STREAM-INF:BANDWIDTH=2400000,CODECS="avc1.640028,mp4a.40.2",RESOLUTION=1920x1080,FRAME-RATE=29.97,AUDIO="en",CLOSED-CAPTIONS=NONE`
		renditions := []Rendition{{Attributes: map[string]string{"TYPE": "AUDIO", "GROUP-ID": "en"}}}
		b.ReportAllocs()
		for b.Loop() {
			if got := miniMasterStreamInf(line, renditions); !strings.Contains(got, "FRAME-RATE=29.970") {
				b.Fatal("unexpected stream attributes", got)
			}
		}
	})
	b.Run("ProxyPlaylist", func(b *testing.B) {
		base, err := url.Parse("https://example.com/live/index.m3u8")
		if err != nil {
			b.Fatal(err)
		}
		var raw strings.Builder
		raw.WriteString("#EXTM3U\n")
		for i := range 64 {
			raw.WriteString("#EXTINF:4,\nsegment" + strconv.Itoa(i) + ".ts\n")
		}
		session := &Session{ID: "session", OriginalURL: base.String()}
		b.ReportAllocs()
		for b.Loop() {
			if _, err := session.rewritePlaylistBounded(raw.String(), base, source.HLSVariables{}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("FirstSegment", func(b *testing.B) {
		raw := []byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:4,\nsegment1.m4s\r\n")
		b.ReportAllocs()
		for b.Loop() {
			if firstHLSSegment(raw, true) != "segment1.m4s" {
				b.Fatal("unexpected first segment")
			}
		}
	})
}

func BenchmarkPlayerRound2(b *testing.B) {
	b.Run("CatchupPLTV", func(b *testing.B) {
		ch := model.Channel{model.KeyURL: "https://example.com/live/%50LTV/123/index.m3u8?key=Test#start"}
		start := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
		end := start.Add(time.Hour)
		for b.Loop() {
			if got, ok := BuildCatchupURL(ch, "", "", start, end, true); !ok || !strings.Contains(got, "/TVOD/") {
				b.Fatal("unexpected catchup URL", got)
			}
		}
	})
	b.Run("ExternalTarget", func(b *testing.B) {
		const stream = "https://example.com/Live/Channel.m3u8?Key=MixedCase"
		for b.Loop() {
			if got, local, err := prepareExternalTarget(stream, "darwin"); err != nil || local || got != stream {
				b.Fatal("unexpected external target", got, local, err)
			}
		}
	})
	b.Run("FFmpegLive", func(b *testing.B) {
		opts := StreamOptions{URL: "https://example.com/Live/Channel.m3u8", SecondOpen: true, UseFMP4HLS: true}
		for b.Loop() {
			if args := BuildFFmpegHLSArgs(opts, opts.URL, "part-%05d.m4s", "index.m3u8", false); len(args) == 0 {
				b.Fatal("missing live arguments")
			}
		}
	})
	b.Run("FFmpegFusionTranscode", func(b *testing.B) {
		opts := StreamOptions{
			URL: "https://example.com/Live/Channel.m3u8", FusionAudioURL: "rtsps://example.com/Audio",
			AudioDelayMs: -200, AudioTrackIndex: 1, ForceAVSync: true, QualityEnhance: true,
			TranscodeVideo: true, FusionAudioOffsetMs: 250, RTSPOverTCP: true, SecondOpen: true,
		}
		for b.Loop() {
			if args := BuildFFmpegHLSArgs(opts, opts.URL, "part-%05d.ts", "index.m3u8", false); len(args) == 0 {
				b.Fatal("missing transcode arguments")
			}
		}
	})
}

func TestPublicHLSAuthorityMatchesURLParsing(t *testing.T) {
	var previous string
	for _, raw := range []string{
		"https://example.com/live/one.ts",
		"https://example.com/live/two.ts?token=MixedCase",
		"https://example.com?",
		"https://example.com/live/%2F.ts?x=%25#part",
		"https://example.com/live/%invalid.ts",
		"https://example.com/live/three.ts?x=\t",
		"https://example.com/live/four.ts#%invalid",
		"https://example.com:8443/live/three.ts",
		"https://example.com:8443/live/four.ts",
		"https://viewer@example.com/live/five.ts",
		"https://viewer@example.com/live/six.ts",
		"//example.com/live/seven.ts",
		"http://example.com/live/eight.ts",
		"http://[::1]/live/nine.ts",
		"http://localhost/live/ten.ts",
	} {
		parsed, err := url.Parse(raw)
		wantAllowed := err == nil && !isRelayRestrictedHost(parsed.Hostname())
		if next, err := checkPublicHLSAuthority(raw, previous); (err == nil) != wantAllowed {
			t.Errorf("checkPublicHLSAuthority(%q, %q) = %v, want allowed: %v", raw, previous, err, wantAllowed)
		} else if err == nil {
			previous = next
		}
	}
}

func TestMediaPrefixPreservesReadErrors(t *testing.T) {
	readErr := errors.New("probe read failed")
	for _, tc := range []struct {
		name     string
		size     int
		err      error
		wantErr  error
		complete bool
	}{
		{"full read with EOF", 4, io.EOF, nil, true},
		{"short read with EOF", 5, io.EOF, io.EOF, false},
		{"full read with failure", 4, readErr, readErr, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := mediaPrefix{data: []byte("a"), rest: mediaPrefixTestReader{err: tc.err}}
			if complete := p.readTo(tc.size); complete != tc.complete || p.err != tc.wantErr || string(p.data) != "abcd" {
				t.Fatalf("readTo(%d) = %v, data %q, err %v", tc.size, complete, p.data, p.err)
			}
		})
	}
}

type mediaPrefixTestReader struct {
	err error
}

func (r mediaPrefixTestReader) Read(p []byte) (int, error) {
	return copy(p, "bcd"), r.err
}

func TestMiniMasterStreamInfPreservesEmptyAndQuotedAttributes(t *testing.T) {
	line := `#EXT-X-STREAM-INF:,AUDIO="missing",CODECS="avc1,mp4a",FRAME-RATE=29.97,,CLOSED-CAPTIONS=NONE,`
	want := `#EXT-X-STREAM-INF:,CODECS="avc1,mp4a",FRAME-RATE=29.970,,CLOSED-CAPTIONS=NONE,`
	if got := miniMasterStreamInf(line, nil); got != want {
		t.Fatalf("miniMasterStreamInf() = %q, want %q", got, want)
	}
}

func BenchmarkParseStreamMetrics(b *testing.B) {
	video := `{"index":0,"codec_type":"video","codec_name":"hevc","width":1920,"height":1080,"avg_frame_rate":"30000/1001","color_transfer":"smpte2084","color_primaries":"bt2020","pix_fmt":"yuv420p10le"}`
	audio := `{"index":1,"codec_type":"audio","codec_name":"aac","channels":2,"sample_rate":"48000","tags":{"language":"eng"}}`
	subtitle := `{"index":2,"codec_type":"subtitle","codec_name":"subrip","tags":{"title":"English SDH"}}`
	out := []byte(`{"format":{"bit_rate":"4200000"},"streams":[` + video + strings.Repeat(","+audio+","+subtitle, 6) + `]}`)
	b.ReportAllocs()
	for b.Loop() {
		m := parseStreamMetrics(out)
		if m.ImageBitDepth != 10 || len(m.AudioTracks) != 6 || len(m.SubtitleTracks) != 6 {
			b.Fatal("incomplete stream metrics")
		}
	}
}
