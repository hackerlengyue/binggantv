package player

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"kankan/internal/preview"
	"kankan/internal/testmedia"
)

func TestRound47RelayRecoversFromTruncatedGzipHLS(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), FindFFprobe("")
	segment := []byte("demo-b")
	if ffmpeg != "" && ffprobe != "" {
		segment = testmedia.MakeSegment(t, ffmpeg, "mpegts")
	}
	origin, ranges := testmedia.GzipHLSOrigin(t, segment)
	r := NewRelayServer(false)
	t.Cleanup(func() { _ = r.Close() })
	opts := StreamOptions{
		URL: origin.URL + "/demo-long", Timeout: 3 * time.Second, DisableSystemProxy: true,
		Headers: map[string]string{"Accept-Encoding": "gzip", "X-Demo": "sample-header"},
	}
	session, err := r.StartHTTPProxySession(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Stop)
	testmedia.CheckGzipHLS(t, origin.Client(), session.LocalURL, "/proxy/", segment)
	if got := ranges("/demo-long"); !slices.Equal(got, []string{"bytes=0-", ""}) {
		t.Fatalf("relay Range requests = %q", got)
	}
	if probe := probeHTTPMedia(t.Context(), opts); !probe.isPlaylist || !probe.finite || probe.rejectedRange {
		t.Fatalf("media probe = %+v, want finite HLS", probe)
	}
	if got := ranges("/demo-long")[2:]; !slices.Equal(got, []string{"bytes=0-511", ""}) {
		t.Fatalf("media probe Range requests = %q", got)
	}
	t.Run("FFmpeg and FFprobe", func(t *testing.T) {
		if ffmpeg == "" || ffprobe == "" {
			t.Skip("FFmpeg and FFprobe are required")
		}
		testmedia.CheckHLSWithFFTools(t, ffmpeg, ffprobe, session.LocalURL)
	})

	opts.URL = origin.URL + "/demo-long.bin"
	binary, err := r.StartHTTPProxySession(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(binary.Stop)
	testmedia.CheckEncodedPassthrough(t, origin.Client(), opts.URL, binary.LocalURL, opts.Headers)
	if got := ranges("/demo-long.bin"); !slices.Equal(got, []string{"bytes=0-", "bytes=0-", ""}) {
		t.Fatalf("binary Range requests = %q", got)
	}
}

func TestRound47GzipMasterPreselection(t *testing.T) {
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=180000,RESOLUTION=320x180\ndemo-a.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=1200000,RESOLUTION=1280x720\ndemo-b.m3u8\n"
	payload := testmedia.GzipPayload(t, []byte(master), 0, "")
	origin, _ := testmedia.GzipProbeOrigin(t, payload, false)
	result, err := ResolveHLSPreselect(t.Context(), origin.Client(), origin.URL+"/demo-master", DPILow,
		map[string]string{"Accept-Encoding": "gzip"}, "")
	if err != nil || result == nil || result.URL != origin.URL+"/demo-a.m3u8" || result.VariantCount != 2 {
		t.Fatalf("HLS preselection = %+v, %v", result, err)
	}
}

func TestRound47FusionFFmpegInputOffsetAndMapping(t *testing.T) {
	for _, tc := range []struct {
		ms   int
		want []string
	}{
		{0, nil},
		{450, []string{"-itsoffset", "0.450"}},
		{-325, []string{"-itsoffset", "-0.325"}},
	} {
		opts := StreamOptions{
			URL: "http://127.0.0.1/demo-a.mp4", FusionAudioURL: "http://127.0.0.1/demo-b.aac",
			FusionAudioOffsetMs: tc.ms, ExplicitAudioTrack: true, AudioTrackIndex: 1,
		}
		args := BuildFFmpegHLSArgs(opts, "http://127.0.0.1/demo-c.mp4", "seg_%05d.ts", "index.m3u8", true)
		start := slices.Index(args, "-i")
		want := []string{"-i", "http://127.0.0.1/demo-c.mp4"}
		want = append(want, tc.want...)
		want = append(want, "-i", opts.FusionAudioURL, "-map", "0:v:0", "-map", "1:a:1")
		if start < 0 || len(args[start:]) < len(want) || !slices.Equal(args[start:start+len(want)], want) ||
			slices.Contains(args, "0:a:1?") {
			t.Fatalf("arguments for offset %d = %q, want inputs and maps %q", tc.ms, args, want)
		}
	}
}

func TestRound47FusionAudioUsesSameInputValidation(t *testing.T) {
	r := NewRelayServer(false)
	t.Cleanup(func() { _ = r.Close() })
	for _, tc := range []struct{ audio, proxy, detail string }{
		{"file:///demo-b.aac", "", "禁止访问本地文件"},
		{"demo-b.aac", "", "禁止访问本地文件"},
		{"ftp://127.0.0.1/demo-b", "", "不支持的流媒体协议"},
		{"rtsp://127.0.0.1/demo-b", "http://127.0.0.1:8080", "禁止回退直连"},
	} {
		sess, err := r.StartSession(t.Context(), StreamOptions{
			URL: "http://127.0.0.1/demo-a.mp4", FusionAudioURL: tc.audio, ProxyURL: tc.proxy,
		})
		if sess != nil || err == nil || !strings.Contains(err.Error(), "融合音频") || !strings.Contains(err.Error(), tc.detail) {
			t.Fatalf("audio %q: session=%v error=%v, want %q", tc.audio, sess, err, tc.detail)
		}
	}
}

func TestRound47CanceledFusionRelayStopsBothInputProxies(t *testing.T) {
	ffmpeg := preview.FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("FFmpeg is required")
	}
	video := testmedia.MakeSegment(t, ffmpeg, "mp4")
	audioRequested := make(chan struct{}, 1)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/demo-a.mp4" {
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(video)
			return
		}
		// Finish the audio probe before blocking FFmpeg's input request.
		w.Header().Set("Content-Type", "audio/mp4")
		if req.Method == http.MethodHead || req.Header.Get("Range") == "bytes=0-511" {
			return
		}
		w.(http.Flusher).Flush()
		select {
		case audioRequested <- struct{}{}:
		case <-req.Context().Done():
			return
		}
		<-req.Context().Done()
	}))
	t.Cleanup(origin.Close)
	r := NewRelayServer(false)
	t.Cleanup(func() { _ = r.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		sess, err := r.StartSession(ctx, StreamOptions{
			URL: origin.URL + "/demo-a.mp4", FusionAudioURL: origin.URL + "/demo-b.aac",
			DisableSystemProxy: true, FFmpegPath: ffmpeg,
		})
		if sess != nil {
			sess.Stop()
		}
		result <- err
	}()
	select {
	case <-audioRequested:
		r.mu.RLock()
		active := len(r.sessions)
		r.mu.RUnlock()
		if active != 2 {
			t.Errorf("found %d active input proxies, want 2", active)
		}
		cancel()
	case err := <-result:
		t.Fatalf("relay returned before opening Fusion audio: %v", err)
	case <-ctx.Done():
		t.Fatal("FFmpeg did not open the Fusion audio input")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled relay: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("canceled relay did not finish")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if active := len(r.sessions); active != 0 {
		t.Errorf("canceled relay left %d input proxies", active)
	}
}
