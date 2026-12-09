package mpvbackend

import (
	"strconv"
	"strings"
	"testing"

	"binggantv/internal/player"
)

// TestMediaOptionsCachePauseInitialFollowsLiveStream pins Fix 6's buffer plan:
// a live open must fill mpv's initial cache before advancing playback, and a
// finite/VOD/local open must write the reset explicitly so a reused backend
// never carries a live open's "yes" onto a seekable stream.
func TestMediaOptionsCachePauseInitialFollowsLiveStream(t *testing.T) {
	tests := []struct {
		name string
		req  player.BackendOpenRequest
		want string
	}{
		{
			name: "live HLS open",
			req:  player.BackendOpenRequest{URL: "http://example.test/live/index.m3u8", LiveStream: true},
			want: "yes",
		},
		{
			name: "live TS open",
			req:  player.BackendOpenRequest{URL: "http://example.test/live/1.ts", LiveStream: true},
			want: "yes",
		},
		{
			name: "finite VOD open",
			req:  player.BackendOpenRequest{URL: "http://example.test/movie.mp4"},
			want: "no",
		},
		{
			name: "finite HLS VOD open",
			req:  player.BackendOpenRequest{URL: "http://example.test/vod/index.m3u8"},
			want: "no",
		},
		{
			name: "local file open",
			req:  player.BackendOpenRequest{URL: "/media/movie.mkv"},
			want: "no",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			values := optionValues(t, mediaOptions(tc.req))
			if got := values["cache-pause-initial"]; got != tc.want {
				t.Fatalf("cache-pause-initial = %q, want %q", got, tc.want)
			}
			// The existing live buffer budget must survive the new option.
			if _, ok := values["cache-secs"]; !ok {
				t.Fatal("media plan lost cache-secs")
			}
			if _, ok := values["demuxer-readahead-secs"]; !ok {
				t.Fatal("media plan lost demuxer-readahead-secs")
			}
			if _, ok := values["demuxer-max-bytes"]; !ok {
				t.Fatal("media plan lost demuxer-max-bytes")
			}
		})
	}
}

// TestMediaOptionsLiveToVODReuseResetsCachePauseInitial covers a warm surface:
// the options of two consecutive opens on the same backend must leave a VOD
// load with "no", never the previous live load's "yes".
func TestMediaOptionsLiveToVODReuseResetsCachePauseInitial(t *testing.T) {
	live := optionValues(t, mediaOptions(player.BackendOpenRequest{
		URL: "http://example.test/live/index.m3u8", LiveStream: true,
	}))
	if got := live["cache-pause-initial"]; got != "yes" {
		t.Fatalf("live open cache-pause-initial = %q, want yes", got)
	}
	vod := optionValues(t, mediaOptions(player.BackendOpenRequest{
		URL: "http://example.test/vod/movie.mp4", LiveStream: false,
	}))
	if got := vod["cache-pause-initial"]; got != "no" {
		t.Fatalf("VOD open after live on a reused backend = %q, want an explicit no", got)
	}
}

func TestMediaOptionsSecondOpenLiveFastStart(t *testing.T) {
	fast := optionValues(t, mediaOptions(player.BackendOpenRequest{
		URL:        "http://example.test/live/index.m3u8",
		LiveStream: true,
		SecondOpen: true,
	}))
	if got := fast["cache-pause-wait"]; got != "0.2" {
		t.Fatalf("live SecondOpen cache-pause-wait = %q, want 0.2", got)
	}
	if got := fast["demuxer-lavf-probesize"]; got != "1048576" {
		t.Fatalf("live SecondOpen demuxer-lavf-probesize = %q, want 1048576", got)
	}
	if got := fast["demuxer-lavf-analyzeduration"]; got != "0.8" {
		t.Fatalf("live SecondOpen demuxer-lavf-analyzeduration = %q, want 0.8", got)
	}

	// Non-SecondOpen live and finite VOD opens must explicitly reset all three
	// properties so a warm backend never leaks live probe limits across loadfile.
	for _, tc := range []struct {
		name string
		req  player.BackendOpenRequest
	}{
		{
			name: "live without SecondOpen",
			req:  player.BackendOpenRequest{URL: "http://example.test/live/index.m3u8", LiveStream: true, SecondOpen: false},
		},
		{
			name: "VOD with SecondOpen",
			req:  player.BackendOpenRequest{URL: "http://example.test/vod/movie.mp4", LiveStream: false, SecondOpen: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vals := optionValues(t, mediaOptions(tc.req))
			if got := vals["cache-pause-wait"]; got != "1" {
				t.Fatalf("cache-pause-wait = %q, want 1", got)
			}
			if got := vals["demuxer-lavf-probesize"]; got != "5000000" {
				t.Fatalf("demuxer-lavf-probesize = %q, want 5000000", got)
			}
			if got := vals["demuxer-lavf-analyzeduration"]; got != "0" {
				t.Fatalf("demuxer-lavf-analyzeduration = %q, want 0", got)
			}
		})
	}
}

func TestMediaOptionsCachePauseWaitClampedBelowBuffer(t *testing.T) {
	tests := []struct {
		name       string
		mini       float64
		secondOpen bool
		live       bool
		wantWait   string
	}{
		{name: "min buffer without secondOpen", mini: 0.5, secondOpen: false, live: true, wantWait: "0.4"},
		{name: "min buffer fast-start live", mini: 0.5, secondOpen: true, live: true, wantWait: "0.2"},
		{name: "1s buffer with secondOpen VOD", mini: 1.0, secondOpen: true, live: false, wantWait: "0.4"},
		{name: "1s buffer without secondOpen", mini: 1.0, secondOpen: false, live: true, wantWait: "0.8"},
		{name: "0.7s buffer without secondOpen", mini: 0.7, secondOpen: false, live: true, wantWait: "0.56"},
		{name: "1.5s buffer with secondOpen VOD", mini: 1.5, secondOpen: true, live: false, wantWait: "0.6"},
		{name: "default 3s buffer without secondOpen", mini: 3.0, secondOpen: false, live: true, wantWait: "1"},
		{name: "default 3s buffer fast-start live", mini: 3.0, secondOpen: true, live: true, wantWait: "0.2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := player.BackendOpenRequest{
				URL:           "http://example.test/live.ts",
				MiniBufferSec: tc.mini,
				SecondOpen:    tc.secondOpen,
				LiveStream:    tc.live,
			}
			vals := optionValues(t, mediaOptions(req))
			if got := vals["cache-pause-wait"]; got != tc.wantWait {
				t.Fatalf("cache-pause-wait = %q, want %q", got, tc.wantWait)
			}
			wait, err := strconv.ParseFloat(vals["cache-pause-wait"], 64)
			if err != nil {
				t.Fatalf("parse cache-pause-wait: %v", err)
			}
			buf := planBuffer(tc.mini, tc.secondOpen)
			ceiling := min(buf.CacheSecs, buf.ReadaheadSecs) * 0.8
			if wait > ceiling+1e-9 {
				t.Fatalf("cache-pause-wait %v exceeds 0.8*min(cache=%v, readahead=%v)=%v", wait, buf.CacheSecs, buf.ReadaheadSecs, ceiling)
			}
		})
	}
}

func TestMediaOptionsRTSPDemuxerLavfTimeoutAndWarmReset(t *testing.T) {
	rtspDefault := optionValues(t, mediaOptions(player.BackendOpenRequest{
		URL: "rtsp://cam.example/live",
	}))
	if got := rtspDefault["demuxer-lavf-o"]; got != "timeout=10000000" {
		t.Fatalf("rtsp default demuxer-lavf-o = %q, want timeout=10000000", got)
	}

	rtspsCustom := optionValues(t, mediaOptions(player.BackendOpenRequest{
		URL:        "RTSPS://cam.example/live",
		TimeoutSec: 4,
	}))
	if got := rtspsCustom["demuxer-lavf-o"]; got != "timeout=4000000" {
		t.Fatalf("rtsps custom demuxer-lavf-o = %q, want timeout=4000000", got)
	}

	httpReset := optionValues(t, mediaOptions(player.BackendOpenRequest{
		URL:        "http://example.test/live.m3u8",
		TimeoutSec: 4,
	}))
	if got, ok := httpReset["demuxer-lavf-o"]; !ok || got != "" {
		t.Fatalf("http warm reset demuxer-lavf-o = (%q, %v), want empty string", got, ok)
	}
}

func TestCanonicalizeRemoteScheme(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"HTTP://127.0.0.1:1234/Live?Token=AbC#Frag", "http://127.0.0.1:1234/Live?Token=AbC#Frag"},
		{"HTTPS://Example.COM/Path/Index.M3U8", "https://Example.COM/Path/Index.M3U8"},
		{"RtSp://Cam.Local:554/Stream1", "rtsp://Cam.Local:554/Stream1"},
		{"RTSPS://Cam.Local:322/Stream1", "rtsps://Cam.Local:322/Stream1"},
		{"RTMP://Live.Example/App/Key", "rtmp://Live.Example/App/Key"},
		{"RTP://239.0.0.1:5004", "rtp://239.0.0.1:5004"},
		{"UDP://239.0.0.1:5004", "udp://239.0.0.1:5004"},
		{"http://already.lower/Path", "http://already.lower/Path"},
		{`C:\Users\Video\HTTP_file.mp4`, `C:\Users\Video\HTTP_file.mp4`},
		{"/Media/HTTP/Movie.mkv", "/Media/HTTP/Movie.mkv"},
	}
	for _, tc := range tests {
		if got := canonicalizeRemoteScheme(tc.in); got != tc.want {
			t.Errorf("canonicalizeRemoteScheme(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMediaOptionsVideoSyncWarmReset(t *testing.T) {
	on := optionValues(t, mediaOptions(player.BackendOpenRequest{URL: "http://example.test/a.ts", ForceAVSync: true}))
	if got := on["video-sync"]; got != "audio" {
		t.Fatalf("ForceAVSync=true video-sync = %q, want audio", got)
	}
	off := optionValues(t, mediaOptions(player.BackendOpenRequest{URL: "http://example.test/b.ts", ForceAVSync: false}))
	if got, ok := off["video-sync"]; !ok || got != "audio" {
		t.Fatalf("ForceAVSync=false video-sync = (%q, %v), want explicit audio reset", got, ok)
	}
}

func TestWarmRootCAsCallable(t *testing.T) {
	WarmRootCAs()
	WarmRootCAs()
}

func TestSWHDRTonemapPolicyAndFilterChain(t *testing.T) {
	if !needsSWHDRTonemap(string(player.DynamicRangeHDR10), false) {
		t.Fatal("HDR10 normal profile should want SW tonemap")
	}
	if !needsSWHDRTonemap(string(player.DynamicRangeHLG), false) {
		t.Fatal("HLG normal profile should want SW tonemap")
	}
	if needsSWHDRTonemap(string(player.DynamicRangeHDR10), true) {
		t.Fatal("LowMemoryProfile must never enable SW tonemap")
	}
	if needsSWHDRTonemap(string(player.DynamicRangeSDR), false) {
		t.Fatal("SDR must not enable SW tonemap")
	}
	if needsSWHDRTonemap(string(player.DynamicRangeDolbyVision), false) {
		t.Fatal("Dolby Vision must not enable SW tonemap")
	}

	req := player.BackendOpenRequest{QualityEnhance: true}
	if got := videoFilterChain(req); got != qualityEnhanceFilter {
		t.Fatalf("initial videoFilterChain changed: got %q, want %q", got, qualityEnhanceFilter)
	}
	var rs rotationState
	rs.swTonemap = true
	if got := rs.effectiveFilterChain(req); !strings.Contains(got, swHDRTonemapFilter) || !strings.Contains(got, qualityEnhanceFilter) {
		t.Fatalf("effectiveFilterChain with swTonemap = %q, want both tonemap and quality enhance", got)
	}
	rs.reset()
	if rs.swTonemap {
		t.Fatal("rotationState.reset() did not clear swTonemap")
	}
	if got := rs.effectiveFilterChain(req); got != qualityEnhanceFilter {
		t.Fatalf("effectiveFilterChain after reset = %q, want %q", got, qualityEnhanceFilter)
	}
}
