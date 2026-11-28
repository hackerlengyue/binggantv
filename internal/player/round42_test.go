package player

import (
	"context"
	"net/url"
	"runtime"
	"strconv"
	"testing"
	"time"

	"kankan/internal/preview"
	"kankan/internal/testmedia"
)

func TestRound42RelayPlaylistExtensions(t *testing.T) {
	base, err := url.Parse("http://127.0.0.1/demo-a/demo-b.php")
	if err != nil {
		t.Fatal(err)
	}
	playlist := `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=64000
#demo-a
variant.php
#EXTINF:2,
demo-b.php?demo-a=1
#EXT-X-MAP:URI="demo-a.php"
#EXT-X-KEY:METHOD=AES-128,URI="demo-b.asp"
#EXT-X-MEDIA:TYPE=AUDIO,URI="demo-a.cgi"
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=32000,URI="demo-b.jsp"
`
	var urls []string
	actual := rewriteHLSPlaylist(playlist, base, "demo-a", func(abs string) string {
		urls = append(urls, abs)
		return strconv.Itoa(len(urls))
	})
	want := `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=64000
#demo-a
/proxy/demo-a/seg.m3u8?t=1
#EXTINF:2,
/proxy/demo-a/seg.m4s?t=2
#EXT-X-MAP:URI="/proxy/demo-a/seg.mp4?t=3"
#EXT-X-KEY:METHOD=AES-128,URI="/proxy/demo-a/seg.ts?t=4"
#EXT-X-MEDIA:TYPE=AUDIO,URI="/proxy/demo-a/seg.m3u8?t=5"
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=32000,URI="/proxy/demo-a/seg.m3u8?t=6"
`
	if actual != want || len(urls) != 6 || urls[1] != "http://127.0.0.1/demo-a/demo-b.php?demo-a=1" {
		t.Fatalf("rewritten HLS:\n%s\nregistered URLs: %q", actual, urls)
	}
}

func TestRound42PlayerProbesScriptHLSSegments(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe required")
	}
	testmedia.RunScriptHLS(t, ffmpeg, func(t *testing.T, f *testmedia.ScriptHLS) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		meta, err := ProbeStreamInfoWithProxyOpts(ctx, ffprobe, f.URL, "", f.Headers, f.ProxyURL, true, false)
		if err != nil || meta == nil || meta.VideoCodec != "mpeg2video" || meta.AudioCodec != "aac" ||
			meta.Width != testmedia.Width || meta.Height != testmedia.Height {
			t.Fatalf("player metadata = %+v, %v", meta, err)
		}
	})
}

func TestRound42EnhancedPlaybackRelaysScriptHLSSegments(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe required")
	}
	testmedia.RunScriptHLS(t, ffmpeg, func(t *testing.T, f *testmedia.ScriptHLS) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		relay := NewRelayServer(false)
		defer relay.Close()
		sess, err := relay.StartSession(ctx, StreamOptions{
			URL: f.URL, ProxyURL: f.ProxyURL, Headers: f.Headers, DisableSystemProxy: true,
			ForceTransmux: true, FFmpegPath: ffmpeg, Timeout: 5 * time.Second,
		})
		if err != nil || sess.RelayMode != "ffmpeg-hls" || sess.upstreamSess == nil {
			t.Fatalf("enhanced playback session = %+v, %v", sess, err)
		}
		defer sess.Stop()
		meta, err := ProbeStreamInfoWithProxyOpts(ctx, ffprobe, sess.LocalURL, "", nil, "", true, false)
		wantCodec := "mpeg2video"
		if runtime.GOOS != "darwin" {
			wantCodec = "h264"
		}
		if err != nil || meta == nil || meta.VideoCodec != wantCodec || meta.AudioCodec != "aac" ||
			meta.Width != testmedia.Width || meta.Height != testmedia.Height {
			t.Fatalf("relayed media metadata = %+v, %v", meta, err)
		}
	})
}
