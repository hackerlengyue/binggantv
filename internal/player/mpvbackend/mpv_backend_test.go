package mpvbackend

import (
	"errors"
	"math"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"binggantv/internal/player"
)

func optionValues(t *testing.T, opts []option) map[string]string {
	t.Helper()
	values := make(map[string]string, len(opts))
	for _, opt := range opts {
		if opt.Name == "" {
			t.Fatalf("option with empty name in plan: %#v", opts)
		}
		if _, exists := values[opt.Name]; exists {
			t.Fatalf("duplicate option %q in plan", opt.Name)
		}
		values[opt.Name] = opt.Value
	}
	return values
}

func TestBaseOptions(t *testing.T) {
	values := optionValues(t, baseOptions())

	for name, want := range map[string]string{
		"config":                 "no", // never load a user's mpv.conf
		"load-scripts":           "no",
		"vo":                     "libmpv",
		"hwdec":                  "auto-copy",
		"keep-open":              "yes",
		"idle":                   "yes",
		"demuxer-max-bytes":      "64MiB",
		"demuxer-max-back-bytes": "16MiB",
		"network-timeout":        "10",
		"sub-auto":               "no",
		"sub-visibility":         "no", // mpv starts hidden; SelectSubtitleTrack enables it
	} {
		if got := values[name]; got != want {
			t.Errorf("baseOptions()[%q] = %q, want %q", name, got, want)
		}
	}
	if _, ok := values["cache"]; ok {
		t.Error("baseOptions must not use the removed mpv 'cache' option; use cache-secs instead")
	}
}

func TestMediaOptionsFullRequest(t *testing.T) {
	req := player.BackendOpenRequest{
		URL:             "http://example.test/live.m3u8",
		UserAgent:       "VLC/3.0.20",
		Referer:         "http://portal.test/",
		Headers:         map[string]string{"X-Test": "a,b", "Cookie": "sid=42"},
		PreferredDPI:    "高清优先",
		TimeoutSec:      3,
		ForceAVSync:     true,
		HardwareDecode:  true,
		SecondOpen:      true,
		MiniBufferSec:   6,
		AutoDeinterlace: true,
		RTSPOverTCP:     true,
		AudioDelayMs:    -250,
		QualityEnhance:  true,
		FrameInterp:     true,
		AspectMode:      2,
		AutoPlay:        false,
		Volume:          0.55,
		Muted:           true,
		Rate:            1.5,
	}
	values := optionValues(t, mediaOptions(req))

	want := map[string]string{
		"hwdec":                  "auto-copy",
		"user-agent":             "VLC/3.0.20",
		"referrer":               "http://portal.test/",
		"http-header-fields":     `Cookie: sid=42,X-Test: a\,b`,
		"rtsp-transport":         "tcp",
		"hls-bitrate":            "max",
		"network-timeout":        "3",
		"video-sync":             "audio",
		"cache-secs":             "6.000",
		"demuxer-readahead-secs": "3.000",
		"deinterlace":            "yes",
		"vf":                     qualityEnhanceFilter,
		"interpolation":          "yes",
		"tscale":                 "oversample",
		"video-aspect-override":  "no",
		"panscan":                "1.000",
		"audio-delay":            "-0.250",
		"volume":                 "55.0",
		"mute":                   "yes",
		"speed":                  "1.500",
		"pause":                  "yes",
		"sid":                    "auto",
		"sub-visibility":         "no",
	}
	for name, wantValue := range want {
		if got := values[name]; got != wantValue {
			t.Errorf("Open option %q = %q, want %q", name, got, wantValue)
		}
	}
}

func TestMediaOptionsDefaults(t *testing.T) {
	values := optionValues(t, mediaOptions(player.BackendOpenRequest{URL: "http://example.test/a.ts"}))

	want := map[string]string{
		"hwdec":                  "no",
		"user-agent":             defaultUserAgent,
		"referrer":               "",
		"http-header-fields":     "",
		"rtsp-transport":         "lavf",
		"hls-bitrate":            "max",
		"network-timeout":        "10",
		"cache-secs":             "3.000",
		"demuxer-readahead-secs": "3.000",
		"deinterlace":            "no",
		"vf":                     "",
		"interpolation":          "no",
		"video-aspect-override":  "no",
		"panscan":                "0.000",
		"audio-delay":            "0.000",
		"volume":                 "0.0",
		"mute":                   "no",
		"speed":                  "1.000",
		"pause":                  "yes",
		"sid":                    "auto",
		"sub-visibility":         "no",
	}
	for name, wantValue := range want {
		if got := values[name]; got != wantValue {
			t.Errorf("default Open option %q = %q, want %q", name, got, wantValue)
		}
	}
	if _, ok := values["tscale"]; ok {
		t.Error("tscale must only be set when frame interpolation is enabled")
	}
}

func TestMediaOptionsHardwareDecodeOff(t *testing.T) {
	values := optionValues(t, mediaOptions(player.BackendOpenRequest{HardwareDecode: false}))
	if got := values["hwdec"]; got != "no" {
		t.Fatalf("hwdec = %q, want no", got)
	}
	values = optionValues(t, mediaOptions(player.BackendOpenRequest{HardwareDecode: true}))
	if got := values["hwdec"]; got != "auto-copy" {
		t.Fatalf("hwdec = %q, want auto-copy", got)
	}
}

func TestMediaOptionsAspectModes(t *testing.T) {
	tests := []struct {
		mode     int
		override string
		panscan  string
	}{
		{mode: 0, override: "no", panscan: "0.000"},
		{mode: 1, override: "16:9", panscan: "0.000"},
		{mode: 2, override: "no", panscan: "1.000"}, // 铺满 crops with panscan
		{mode: 3, override: "4:3", panscan: "0.000"},
		{mode: 99, override: "no", panscan: "0.000"}, // unknown modes keep auto
		{mode: -1, override: "no", panscan: "0.000"},
	}
	for _, tc := range tests {
		values := optionValues(t, mediaOptions(player.BackendOpenRequest{AspectMode: tc.mode}))
		if got := values["video-aspect-override"]; got != tc.override {
			t.Errorf("aspect mode %d: video-aspect-override = %q, want %q", tc.mode, got, tc.override)
		}
		if got := values["panscan"]; got != tc.panscan {
			t.Errorf("aspect mode %d: panscan = %q, want %q", tc.mode, got, tc.panscan)
		}
	}
}

func TestMediaOptionsDeinterlaceAndFilters(t *testing.T) {
	tests := []struct {
		name       string
		req        player.BackendOpenRequest
		wantDeint  string
		wantFilter string
	}{
		{
			name:       "disabled",
			req:        player.BackendOpenRequest{},
			wantDeint:  "no",
			wantFilter: "",
		},
		{
			name:       "single rate",
			req:        player.BackendOpenRequest{AutoDeinterlace: true},
			wantDeint:  "yes",
			wantFilter: "",
		},
		{
			name:       "single rate with quality",
			req:        player.BackendOpenRequest{AutoDeinterlace: true, QualityEnhance: true},
			wantDeint:  "yes",
			wantFilter: qualityEnhanceFilter,
		},
		{
			name:       "double rate uses yadif filter instead of built-in",
			req:        player.BackendOpenRequest{AutoDeinterlace: true, DeinterlaceDoubleRate: true},
			wantDeint:  "no",
			wantFilter: "yadif=mode=send_field:deint=interlaced",
		},
		{
			name:       "double rate plus quality keeps order",
			req:        player.BackendOpenRequest{AutoDeinterlace: true, DeinterlaceDoubleRate: true, QualityEnhance: true},
			wantDeint:  "no",
			wantFilter: "yadif=mode=send_field:deint=interlaced," + qualityEnhanceFilter,
		},
		{
			name:       "double rate without auto deinterlace is ignored",
			req:        player.BackendOpenRequest{DeinterlaceDoubleRate: true, QualityEnhance: true},
			wantDeint:  "no",
			wantFilter: qualityEnhanceFilter,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			values := optionValues(t, mediaOptions(tc.req))
			if got := values["deinterlace"]; got != tc.wantDeint {
				t.Errorf("deinterlace = %q, want %q", got, tc.wantDeint)
			}
			if got := values["vf"]; got != tc.wantFilter {
				t.Errorf("vf = %q, want %q", got, tc.wantFilter)
			}
		})
	}
}

func TestMediaOptionsFrameInterp(t *testing.T) {
	on := optionValues(t, mediaOptions(player.BackendOpenRequest{FrameInterp: true}))
	if on["interpolation"] != "yes" || on["tscale"] != "oversample" {
		t.Fatalf("frame interpolation on: interpolation=%q tscale=%q", on["interpolation"], on["tscale"])
	}
	off := optionValues(t, mediaOptions(player.BackendOpenRequest{FrameInterp: false}))
	if off["interpolation"] != "no" {
		t.Fatalf("frame interpolation off: interpolation=%q", off["interpolation"])
	}
	if _, ok := off["tscale"]; ok {
		t.Fatal("tscale must not be forced when frame interpolation is off")
	}
}

func TestHeaderFields(t *testing.T) {
	tests := []struct {
		name    string
		headers map[string]string
		want    string
	}{
		{name: "nil", headers: nil, want: ""},
		{name: "empty", headers: map[string]string{}, want: ""},
		{
			name: "sorted and escaped",
			headers: map[string]string{
				"X-Zeta": "last",
				"Accept": "*/*",
				"X-Test": "a,b",
			},
			want: `Accept: */*,X-Test: a\,b,X-Zeta: last`,
		},
		{
			name: "dedicated headers are skipped",
			headers: map[string]string{
				"User-Agent": "ignored",
				"user-agent": "also ignored",
				"Referer":    "ignored",
				"REFERRER":   "ignored",
				"X-Keep":     "yes",
			},
			want: "X-Keep: yes",
		},
		{
			name: "invalid names and values are dropped",
			headers: map[string]string{
				"Bad:Name":   "x",
				"Bad Name":   "x",
				" Bad\tName": "x",
				"X-CRLF":     "line1\r\nline2",
				"X-NUL":      "line1\x00line2",
				"X-Blank":    "   ",
			},
			want: "",
		},
		{
			name:    "backslash escaped before comma",
			headers: map[string]string{"X-Path": `C:\a,b`},
			want:    `X-Path: C:\\a\,b`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := headerFields(tc.headers); got != tc.want {
				t.Fatalf("headerFields() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPlanBuffer(t *testing.T) {
	tests := []struct {
		name       string
		mini       float64
		secondOpen bool
		wantCache  float64
		wantRead   float64
	}{
		{name: "default", mini: 0, wantCache: 3, wantRead: 3},
		{name: "negative default", mini: -2, wantCache: 3, wantRead: 3},
		{name: "NaN default", mini: math.NaN(), wantCache: 3, wantRead: 3},
		{name: "+Inf default", mini: math.Inf(1), wantCache: 3, wantRead: 3},
		{name: "-Inf default", mini: math.Inf(-1), wantCache: 3, wantRead: 3},
		{name: "six seconds", mini: 6, wantCache: 6, wantRead: 6},
		{name: "six seconds fast start", mini: 6, secondOpen: true, wantCache: 6, wantRead: 3},
		{name: "one second fast start", mini: 1, secondOpen: true, wantCache: 1, wantRead: 0.5},
		{name: "clamped low", mini: 0.1, wantCache: 0.5, wantRead: 0.5},
		{name: "clamped high", mini: 100, wantCache: 30, wantRead: 30},
		{name: "clamped high fast start", mini: 100, secondOpen: true, wantCache: 30, wantRead: 15},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := planBuffer(tc.mini, tc.secondOpen)
			if got.CacheSecs != tc.wantCache || got.ReadaheadSecs != tc.wantRead {
				t.Fatalf("planBuffer(%v, %v) = %+v, want cache=%v readahead=%v",
					tc.mini, tc.secondOpen, got, tc.wantCache, tc.wantRead)
			}
		})
	}
}

func TestVolumePercent(t *testing.T) {
	tests := []struct {
		in   float64
		want float64
	}{
		{0, 0},
		{0.5, 50},
		{1, 100},
		{1.5, 150},
		{2, 200},
		{2.5, 200},
		{-1, 0},
		{math.NaN(), 100},
		{math.Inf(1), 100},
		{math.Inf(-1), 100},
	}
	for _, tc := range tests {
		if got := volumePercent(tc.in); got != tc.want {
			t.Errorf("volumePercent(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestRateValue(t *testing.T) {
	tests := []struct {
		in   float64
		want float64
	}{
		{0, 1},
		{-2, 1},
		{math.NaN(), 1},
		{math.Inf(1), 1},
		{0.0001, 0.01},
		{1.25, 1.25},
		{1000, 100},
	}
	for _, tc := range tests {
		if got := rateValue(tc.in); got != tc.want {
			t.Errorf("rateValue(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestSeekSeconds(t *testing.T) {
	tests := []struct {
		in   float64
		want float64
		ok   bool
	}{
		{12.5, 12.5, true},
		{-5, 0, true},
		{0, 0, true},
		{math.NaN(), 0, false},
		{math.Inf(1), 0, false},
		{math.Inf(-1), 0, false},
	}
	for _, tc := range tests {
		got, ok := seekSeconds(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("seekSeconds(%v) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestTrackSelectorValue(t *testing.T) {
	tests := map[int]string{-2: "no", -1: "no", 0: "auto", 1: "1", 7: "7"}
	for in, want := range tests {
		if got := trackSelectorValue(in); got != want {
			t.Errorf("trackSelectorValue(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestAudioDelaySeconds(t *testing.T) {
	if got := audioDelaySeconds(250); got != 0.25 {
		t.Errorf("audioDelaySeconds(250) = %v, want 0.25", got)
	}
	if got := audioDelaySeconds(-1500); got != -1.5 {
		t.Errorf("audioDelaySeconds(-1500) = %v, want -1.5", got)
	}
}

func TestParseTrackList(t *testing.T) {
	raw := `[
		{"id":3,"type":"audio","title":"Commentary","lang":"fre","codec":"ac3","demux-channel-count":6,"demux-samplerate":44100,"selected":false},
		{"id":1,"type":"video","codec":"h264","selected":true,"demux-w":1920,"demux-h":1080},
		{"id":2,"type":"audio","title":"English","lang":"eng","codec":"aac","demux-channel-count":2,"demux-samplerate":48000,"demux-channels":"stereo","selected":true},
		{"id":4,"type":"sub","title":"English SDH","lang":"eng","codec":"subrip","selected":false},
		{"id":5,"type":"sub","description":"Forced","lang":"jpn","codec":"ass","selected":true},
		{"type":"audio","title":"missing id"},
		{"id":0,"type":"audio","title":"zero id"},
		{"id":6,"type":"audio","demux-channel-count":8}
	]`

	audio, subs := parseTrackList(raw)

	wantAudio := []player.BackendTrack{
		{ID: 2, Name: "English", Language: "eng", Codec: "aac", Channels: 2, SampleRate: 48000, ChannelLayout: "stereo", Selected: true},
		{ID: 3, Name: "Commentary", Language: "fre", Codec: "ac3", Channels: 6, SampleRate: 44100, ChannelLayout: "5.1"},
		{ID: 6, Channels: 8, ChannelLayout: "7.1"},
	}
	wantSubs := []player.BackendTrack{
		{ID: 4, Name: "English SDH", Language: "eng", Codec: "subrip"},
		{ID: 5, Name: "Forced", Language: "jpn", Codec: "ass", Selected: true},
	}
	if !reflect.DeepEqual(audio, wantAudio) {
		t.Errorf("audio tracks = %#v, want %#v", audio, wantAudio)
	}
	if !reflect.DeepEqual(subs, wantSubs) {
		t.Errorf("subtitle tracks = %#v, want %#v", subs, wantSubs)
	}
}

func TestParseTrackListLenient(t *testing.T) {
	for _, raw := range []string{
		"",
		"   ",
		"null",
		"[]",
		`{"not":"an array"}`,
		"not json at all",
		`[{"id":"bad","type":"audio"}]`,
	} {
		audio, subs := parseTrackList(raw)
		if len(audio) != 0 || len(subs) != 0 {
			t.Errorf("parseTrackList(%q) = (%#v, %#v), want no tracks", raw, audio, subs)
		}
	}
}

func TestChannelLayoutName(t *testing.T) {
	tests := []struct {
		channels int
		reported string
		want     string
	}{
		{2, "", "stereo"},
		{1, "", "mono"},
		{6, "", "5.1"},
		{8, "", "7.1"},
		{3, "", "2.1"},
		{4, "", "4ch"},
		{0, "", ""},
		{2, "quad", "quad"},
	}
	for _, tc := range tests {
		if got := channelLayoutName(tc.channels, tc.reported); got != tc.want {
			t.Errorf("channelLayoutName(%d, %q) = %q, want %q", tc.channels, tc.reported, got, tc.want)
		}
	}
}

func TestByteEstimator(t *testing.T) {
	var e byteEstimator
	for _, sample := range []struct {
		rate, seconds float64
		want          int64
	}{
		{500_000, 0, 0},
		{500_000, 0.25, 125_000},
		{500_000, 0.25, 250_000},
		{0, 0.25, 250_000},
		{-100, 0.25, 250_000},
		{math.NaN(), 0.25, 250_000},
		{math.Inf(1), 0.25, 250_000},
		{100, math.NaN(), 250_000},
		{500_000, 30, 750_000},
	} {
		if got := e.observe(sample.rate, sample.seconds); got != sample.want {
			t.Fatalf("rate %g over %gs: total = %d, want %d", sample.rate, sample.seconds, got, sample.want)
		}
	}
	e.reset()
	e.observe(2, 0.25)
	if got := e.observe(2, 0.25); got != 1 {
		t.Fatalf("reset and fractional accumulation: total = %d, want 1", got)
	}
}

func TestTotalBitrateBps(t *testing.T) {
	tests := []struct {
		video, audio float64
		want         int64
	}{
		{4_000_000, 192_000, 4_192_000},
		{4_000_000, 0, 4_000_000},
		{0, 128_000, 128_000},
		{0, 0, 0},
		{-1, -1, 0},
		{math.NaN(), 100, 100},
		{math.Inf(1), 192_000, 192_000},
		{192_000, math.Inf(1), 192_000},
		{math.Inf(1), math.Inf(-1), 0},
	}
	for _, tc := range tests {
		if got := totalBitrateBps(tc.video, tc.audio); got != tc.want {
			t.Errorf("totalBitrateBps(%v, %v) = %d, want %d", tc.video, tc.audio, got, tc.want)
		}
	}
}

func TestLoadTimeoutDuration(t *testing.T) {
	if got := loadTimeoutDuration(0); got != loadTimeout {
		t.Errorf("loadTimeoutDuration(0) = %v, want %v", got, loadTimeout)
	}
	if got := loadTimeoutDuration(-5); got != loadTimeout {
		t.Errorf("loadTimeoutDuration(-5) = %v, want %v", got, loadTimeout)
	}
	if got := loadTimeoutDuration(15); got != 15*time.Second {
		t.Errorf("loadTimeoutDuration(15) = %v, want 15s", got)
	}
	if got := loadTimeoutDuration(math.MaxInt); got != time.Duration(math.MaxInt64) {
		t.Errorf("loadTimeoutDuration(MaxInt) = %v, want MaxInt64 duration", got)
	}
}

func TestPlaybackState(t *testing.T) {
	tests := []struct {
		name       string
		flags      playbackFlags
		wantState  string
		wantFailed bool
	}{
		{
			name:      "eof wins over everything",
			flags:     playbackFlags{EOF: true, IdleActive: true, Stopped: true},
			wantState: "ended",
		},
		{
			name:      "explicit stop is idle",
			flags:     playbackFlags{IdleActive: true, Stopped: true, EverStarted: true},
			wantState: "idle",
		},
		{
			name:      "initial idle is loading within the timeout",
			flags:     playbackFlags{IdleActive: true, LoadElapsed: time.Second},
			wantState: "loading",
		},
		{
			name:       "idle past the timeout fails",
			flags:      playbackFlags{IdleActive: true, LoadElapsed: loadTimeout + time.Second},
			wantState:  "failed",
			wantFailed: true,
		},
		{
			name:       "configured timeout expires during startup",
			flags:      playbackFlags{CoreIdle: true, LoadElapsed: 3 * time.Second, LoadTimeout: 3 * time.Second},
			wantState:  "failed",
			wantFailed: true,
		},
		{
			name:       "idle after playback started fails",
			flags:      playbackFlags{IdleActive: true, EverStarted: true, LoadElapsed: time.Second},
			wantState:  "failed",
			wantFailed: true,
		},
		{
			name:      "idle with surviving playlist sibling stays loading within timeout",
			flags:     playbackFlags{IdleActive: true, SawBusy: true, HasPlaylistSibling: true, LoadElapsed: time.Second},
			wantState: "loading",
		},
		{
			name:      "paused playback with sibling stays paused",
			flags:     playbackFlags{Pause: true, CoreIdle: true, EverStarted: true, HasPlaylistSibling: true, Width: 1280, LoadElapsed: loadTimeout + time.Second},
			wantState: "paused",
		},
		{
			name:      "cache pause buffers",
			flags:     playbackFlags{PausedForCache: true, Width: 1280},
			wantState: "buffering",
		},
		{
			name:      "core idle without video is loading",
			flags:     playbackFlags{CoreIdle: true},
			wantState: "loading",
		},
		{
			name:      "pause",
			flags:     playbackFlags{Pause: true, Width: 1280},
			wantState: "paused",
		},
		{
			name:      "playing",
			flags:     playbackFlags{Width: 1280},
			wantState: "playing",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state, failure := playbackState(tc.flags)
			if state != tc.wantState {
				t.Fatalf("playbackState() = %q, want %q", state, tc.wantState)
			}
			if tc.wantFailed && failure == "" {
				t.Fatal("expected a failure message")
			}
			if !tc.wantFailed && failure != "" {
				t.Fatalf("unexpected failure message %q", failure)
			}
		})
	}
}

func TestRenderTargetSize(t *testing.T) {
	tests := []struct {
		w, h, maxW, maxH int
		wantW, wantH     int
	}{
		{1920, 1080, 1920, 1080, 1920, 1080},
		{1280, 720, 1920, 1080, 1280, 720},
		{3840, 2160, 1920, 1080, 1920, 1080},
		{4096, 2160, 1920, 1080, 1920, 1013},
		{8000, 100, 1920, 1080, 1920, 24},
		{0, 1080, 1920, 1080, 0, 0},
		{1920, 0, 1920, 1080, 0, 0},
		{-5, 5, 1920, 1080, 0, 0},
	}
	for _, tc := range tests {
		gotW, gotH := renderTargetSize(tc.w, tc.h, tc.maxW, tc.maxH)
		if gotW != tc.wantW || gotH != tc.wantH {
			t.Errorf("renderTargetSize(%d,%d,%d,%d) = (%d,%d), want (%d,%d)",
				tc.w, tc.h, tc.maxW, tc.maxH, gotW, gotH, tc.wantW, tc.wantH)
		}
	}
}

func TestRenderTargetForAspect(t *testing.T) {
	tests := []struct {
		name         string
		w, h, mode   int
		wantW, wantH int
	}{
		{name: "contain native", w: 1920, h: 1080, mode: 0, wantW: 1920, wantH: 1080},
		{name: "cover native", w: 1280, h: 720, mode: 2, wantW: 1280, wantH: 720},
		{name: "forced 16:9 from 4:3", w: 640, h: 480, mode: 1, wantW: 640, wantH: 360},
		{name: "forced 16:9 capped", w: 3840, h: 2160, mode: 1, wantW: 1920, wantH: 1080},
		{name: "forced 4:3 from 16:9", w: 1920, h: 1080, mode: 3, wantW: 1440, wantH: 1080},
		{name: "forced 4:3 from 4:3", w: 640, h: 480, mode: 3, wantW: 640, wantH: 480},
		{name: "unknown mode native", w: 800, h: 600, mode: 7, wantW: 800, wantH: 600},
		{name: "zero source", w: 0, h: 0, mode: 1, wantW: 0, wantH: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotW, gotH := renderTargetForAspect(tc.w, tc.h, tc.mode)
			if gotW != tc.wantW || gotH != tc.wantH {
				t.Fatalf("renderTargetForAspect(%d,%d,%d) = (%d,%d), want (%d,%d)",
					tc.w, tc.h, tc.mode, gotW, gotH, tc.wantW, tc.wantH)
			}
		})
	}
}

func TestStubBackendOnUnsupportedPlatforms(t *testing.T) {
	if runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		t.Skip("libmpv backend is real on this platform")
	}
	b, err := New()
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("New() error = %v, want errors.ErrUnsupported", err)
	}
	if b != nil {
		t.Fatalf("New() backend = %#v, want nil", b)
	}
	if Available() {
		t.Fatal("Available() = true on a platform without libmpv")
	}

	// The stub must still satisfy the whole contract without panicking.
	stub := &Backend{}
	if err := stub.Open(player.BackendOpenRequest{URL: "http://example.test"}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("stub Open error = %v, want errors.ErrUnsupported", err)
	}
	stub.Play()
	stub.Pause()
	stub.Stop()
	stub.Seek(10)
	stub.SetVolume(0.5)
	stub.SetMuted(true)
	stub.SetRate(1.5)
	stub.SetAspectMode(2)
	stub.SetAudioDelayMs(250)
	stub.SelectAudioTrack(2)
	stub.SelectSubtitleTrack(-1)
	stub.SetQualityEnhance(true)
	stub.SetFrameInterp(true)
	if got := stub.Snapshot(); !reflect.DeepEqual(got, player.BackendSnapshot{}) {
		t.Fatalf("stub Snapshot() = %#v, want zero", got)
	}
	if closer := stub.OnUpdate(func(player.BackendSnapshot) {}); closer != nil {
		t.Fatalf("stub OnUpdate() = %#v, want nil", closer)
	}
	if stub.Bitmap() != nil || stub.Frame() != nil {
		t.Fatal("stub Bitmap()/Frame() must be nil")
	}
	if err := stub.Close(); err != nil {
		t.Fatalf("stub Close() = %v, want nil", err)
	}
}

func TestMediaOptionsNeverEmitEmptyOrDuplicateNames(t *testing.T) {
	requests := []player.BackendOpenRequest{
		{},
		{URL: "rtsp://cam.local/stream", RTSPOverTCP: true, HardwareDecode: true},
		{URL: "http://example.test/a.m3u8", SecondOpen: true, MiniBufferSec: 12, QualityEnhance: true, FrameInterp: true, AspectMode: 3},
		{URL: "udp://239.0.0.1:5000", AutoDeinterlace: true, DeinterlaceDoubleRate: true},
	}
	for _, req := range requests {
		optionValues(t, mediaOptions(req))
	}
}

func TestUserAgentValue(t *testing.T) {
	if got := userAgentValue("  "); got != defaultUserAgent {
		t.Fatalf("blank UA = %q, want %q", got, defaultUserAgent)
	}
	if got := userAgentValue(" VLC "); got != "VLC" {
		t.Fatalf("UA = %q, want VLC", got)
	}
}

func TestRTSPTransportValue(t *testing.T) {
	if got := rtspTransportValue(true); got != "tcp" {
		t.Fatalf("RTSPOverTCP = %q, want tcp", got)
	}
	if got := rtspTransportValue(false); got != "lavf" {
		t.Fatalf("RTSP without TCP = %q, want lavf", got)
	}
}

func TestSecondsValueSanitizesNonFinite(t *testing.T) {
	if got := secondsValue(math.NaN()); got != "0.000" {
		t.Fatalf("secondsValue(NaN) = %q, want 0.000", got)
	}
	if got := secondsValue(math.Inf(-1)); got != "0.000" {
		t.Fatalf("secondsValue(-Inf) = %q, want 0.000", got)
	}
	if got := secondsValue(2.5); !strings.HasPrefix(got, "2.5") {
		t.Fatalf("secondsValue(2.5) = %q", got)
	}
}

func TestFrameDisplaySize(t *testing.T) {
	tests := []struct {
		name                                                     string
		displayW, displayH, videoW, videoH, fallbackW, fallbackH int
		rotate                                                   int
		wantW, wantH                                             int
	}{
		{
			name:     "960x544 uses the display size as-is",
			displayW: 960, displayH: 544, videoW: 960, videoH: 544, fallbackW: 960, fallbackH: 544,
			wantW: 960, wantH: 544,
		},
		{
			name:     "1920x1088 macroblock frame keeps its coded display size",
			displayW: 1920, displayH: 1088, videoW: 1920, videoH: 1088, fallbackW: 1920, fallbackH: 1088,
			wantW: 1920, wantH: 1088,
		},
		{
			name:     "720x576 PAR 64:45 reports 1024x576",
			displayW: 1024, displayH: 576, videoW: 720, videoH: 576, fallbackW: 720, fallbackH: 576,
			wantW: 1024, wantH: 576,
		},
		{
			name:     "display size missing falls back to coded size",
			displayW: 0, displayH: 0, videoW: 720, videoH: 576, fallbackW: 720, fallbackH: 576,
			wantW: 720, wantH: 576,
		},
		{
			name:     "both video-params missing falls back to width/height",
			displayW: 0, displayH: 0, videoW: 0, videoH: 0, fallbackW: 1280, fallbackH: 720,
			wantW: 1280, wantH: 720,
		},
		{
			name:     "rotate 90 swaps the axes",
			displayW: 1920, displayH: 1080, videoW: 1920, videoH: 1080, fallbackW: 1920, fallbackH: 1080,
			rotate: 90, wantW: 1080, wantH: 1920,
		},
		{
			name:     "rotate -90 swaps the axes",
			displayW: 1920, displayH: 1080, videoW: 1920, videoH: 1080, fallbackW: 1920, fallbackH: 1080,
			rotate: -90, wantW: 1080, wantH: 1920,
		},
		{
			name:     "rotate 450 swaps the axes",
			displayW: 1920, displayH: 1080, videoW: 1920, videoH: 1080, fallbackW: 1920, fallbackH: 1080,
			rotate: 450, wantW: 1080, wantH: 1920,
		},
		{
			name:     "rotate 180 keeps the axes",
			displayW: 1920, displayH: 1080, videoW: 1920, videoH: 1080, fallbackW: 1920, fallbackH: 1080,
			rotate: 180, wantW: 1920, wantH: 1080,
		},
		{
			name:     "rotate 270 swaps the axes",
			displayW: 1280, displayH: 720, videoW: 1280, videoH: 720, fallbackW: 1280, fallbackH: 720,
			rotate: 270, wantW: 720, wantH: 1280,
		},
		{
			name:  "no size at all",
			wantW: 0, wantH: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotW, gotH := frameDisplaySize(tc.displayW, tc.displayH, tc.videoW, tc.videoH, tc.fallbackW, tc.fallbackH, tc.rotate)
			if gotW != tc.wantW || gotH != tc.wantH {
				t.Fatalf("frameDisplaySize(...) = (%d,%d), want (%d,%d)", gotW, gotH, tc.wantW, tc.wantH)
			}
		})
	}
}

func TestQuarterTurn(t *testing.T) {
	tests := []struct {
		rotate int
		want   bool
	}{
		{0, false},
		{90, true},
		{180, false},
		{270, true},
		{360, false},
		{-90, true},
		{-270, true},
		{450, true},
		{540, false},
	}
	for _, tc := range tests {
		if got := quarterTurn(tc.rotate); got != tc.want {
			t.Errorf("quarterTurn(%d) = %t, want %t", tc.rotate, got, tc.want)
		}
	}
}

func TestPixelFormatBitDepth(t *testing.T) {
	tests := []struct {
		pixelFormat string
		want        int
	}{
		{"", 0},
		{"yuv420p", 8},
		{"nv12", 8}, // must not read as 12-bit
		{"yuv420p10", 10},
		{"p010", 10},
		{"p210", 10},
		{"yuv420p12", 12},
		{"p016", 16},
		{"gray10", 10},
		{"YUV420P10", 10},
	}
	for _, tc := range tests {
		if got := pixelFormatBitDepth(tc.pixelFormat); got != tc.want {
			t.Errorf("pixelFormatBitDepth(%q) = %d, want %d", tc.pixelFormat, got, tc.want)
		}
	}
}

func TestDynamicRangeKind(t *testing.T) {
	tests := []struct {
		name        string
		gamma       string
		primaries   string
		codec       string
		pixelFormat string
		want        player.DynamicRangeKind
	}{
		{"SDR bt709", "bt.1886", "bt.709", "h264 (High)", "yuv420p", player.DynamicRangeSDR},
		{"HDR10 PQ", "pq", "bt.2020", "hevc (Main 10)", "yuv420p10", player.DynamicRangeHDR10},
		{"HLG", "hlg", "bt.2020", "hevc (Main 10)", "yuv420p10", player.DynamicRangeHLG},
		{"Dolby Vision in the codec string", "pq", "bt.2020", "hevc (Dolby Vision, dvhe.08.06)", "yuv420p10", player.DynamicRangeDolbyVision},
		{"unknown metadata", "", "", "", "", player.DynamicRangeSDR},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := dynamicRangeKind(tc.gamma, tc.primaries, tc.codec, tc.pixelFormat); got != tc.want {
				t.Fatalf("dynamicRangeKind(...) = %q, want %q", got, tc.want)
			}
		})
	}
}

// Selection, visibility and delay survive loadfile. Reset them on every Open
// so the previous channel's embedded subtitles cannot carry into the next one.
func TestMediaOptionsResetsSubtitleProperties(t *testing.T) {
	requests := []player.BackendOpenRequest{
		{},
		{URL: "http://example.test/live.m3u8"},
		{URL: "http://example.test/live.m3u8", AspectMode: 2, QualityEnhance: true, FrameInterp: true, SecondOpen: true},
		{URL: "http://example.test/a.ts", AspectMode: 1, AutoPlay: true, HardwareDecode: true},
	}
	for _, req := range requests {
		values := optionValues(t, mediaOptions(req))
		if got := values["sub-visibility"]; got != "no" {
			t.Errorf("mediaOptions(%q) sub-visibility = %q, want no", req.URL, got)
		}
		if got := values["sid"]; got != "auto" {
			t.Errorf("mediaOptions(%q) sid = %q, want auto", req.URL, got)
		}
		if got := values["sub-delay"]; got != "0" {
			t.Errorf("mediaOptions(%q) sub-delay = %q, want 0", req.URL, got)
		}
	}
}

// TestSubtitleTrackOptionsTogglesVisibility pins BUG-146 for the selection
// half: mpv keeps sid selected but unpainted while sub-visibility is off, so
// the embedded track the user picked was invisible on Linux and Windows.
// A negative id (Off, or a sidecar file taking over) must hide mpv's renderer
// again instead of leaving the previous track burning in.
func TestSubtitleTrackOptionsTogglesVisibility(t *testing.T) {
	tests := []struct {
		trackID     int
		wantSid     string
		wantVisibly string
	}{
		{trackID: 1, wantSid: "1", wantVisibly: "yes"},
		{trackID: 7, wantSid: "7", wantVisibly: "yes"},
		{trackID: 0, wantSid: "auto", wantVisibly: "yes"}, // mpv's automatic pick is still a visible pick
		{trackID: -1, wantSid: "no", wantVisibly: "no"},
		{trackID: -5, wantSid: "no", wantVisibly: "no"},
	}
	for _, tc := range tests {
		opts := subtitleTrackOptions(tc.trackID)
		if len(opts) != 2 {
			t.Fatalf("subtitleTrackOptions(%d) = %#v, want sid + sub-visibility", tc.trackID, opts)
		}
		values := optionValues(t, opts)
		if got := values["sid"]; got != tc.wantSid {
			t.Errorf("trackID %d: sid = %q, want %q", tc.trackID, got, tc.wantSid)
		}
		if got := values["sub-visibility"]; got != tc.wantVisibly {
			t.Errorf("trackID %d: sub-visibility = %q, want %q", tc.trackID, got, tc.wantVisibly)
		}
	}
}

func TestSWTonemapMonitorContinuousPersistence(t *testing.T) {
	base := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)

	t.Run("working graph with slow filter startup survives rapid PQ burst", func(t *testing.T) {
		var mon swTonemapMonitor
		for i := 0; i < 10; i++ {
			now := base.Add(time.Duration(i*40) * time.Millisecond)
			pos := float64(i) * 0.04
			if mon.observe(now, true, "pq", pos, true) {
				t.Fatalf("poll %d at %dms (pos=%.2f) falsely tripped unsupported during startup burst", i+1, i*40, pos)
			}
		}
		if mon.rawHDRPolls != 10 {
			t.Fatalf("rawHDRPolls = %d, want 10", mon.rawHDRPolls)
		}
		// Filtered SDR output arrives -> resets timer without disabling monitoring.
		if mon.observe(base.Add(450*time.Millisecond), true, "bt.1886", 0.45, true) {
			t.Fatal("SDR output gamma tripped unsupported")
		}
		if mon.rawHDRPolls != 0 || !mon.rawHDRSince.IsZero() {
			t.Fatalf("expected SDR output to reset monitor, got polls=%d since=%v", mon.rawHDRPolls, mon.rawHDRSince)
		}
	})

	t.Run("SDR to HLG broken graph detects raw HLG after draining SDR frames", func(t *testing.T) {
		var mon swTonemapMonitor
		// 3 polls while old SDR frame is still draining during SDR -> HLG transition.
		for i := 0; i < 3; i++ {
			now := base.Add(time.Duration(i*50) * time.Millisecond)
			if mon.observe(now, true, "bt.1886", 4.0+float64(i)*0.05, true) {
				t.Fatalf("draining SDR poll %d tripped unsupported", i+1)
			}
		}
		// Raw HLG arrives and persists past the pos+elapsed grace window.
		start := base.Add(200 * time.Millisecond)
		if mon.observe(start, true, "hlg", 4.20, true) {
			t.Fatal("first raw HLG poll tripped unsupported too early")
		}
		if mon.observe(start.Add(300*time.Millisecond), true, "hlg", 4.50, true) {
			t.Fatal("raw HLG at 300ms tripped unsupported too early")
		}
		if mon.observe(start.Add(550*time.Millisecond), true, "hlg", 4.75, true) {
			t.Fatal("raw HLG before 600ms elapsed tripped unsupported too early")
		}
		if !mon.observe(start.Add(750*time.Millisecond), true, "hlg", 4.95, true) {
			t.Fatal("raw HLG persisting 750ms with +0.75s playback did not trip unsupported")
		}
	})

	t.Run("wall clock fallback triggers without time-pos", func(t *testing.T) {
		var mon swTonemapMonitor
		if mon.observe(base, true, "pq", 0, false) {
			t.Fatal("first poll without time-pos tripped unsupported")
		}
		if mon.observe(base.Add(1400*time.Millisecond), true, "pq", 0, false) {
			t.Fatal("poll before 1500ms wall-clock grace tripped unsupported")
		}
		if !mon.observe(base.Add(1500*time.Millisecond), true, "pq", 0, false) {
			t.Fatal("poll at 1500ms wall-clock grace did not trip unsupported")
		}
	})

	t.Run("pause resets raw HDR timer", func(t *testing.T) {
		var mon swTonemapMonitor
		if mon.observe(base, true, "pq", 1.0, true) {
			t.Fatal("first poll tripped unsupported")
		}
		if mon.observe(base.Add(500*time.Millisecond), false, "pq", 1.0, true) {
			t.Fatal("paused poll tripped unsupported")
		}
		if !mon.rawHDRSince.IsZero() || mon.rawHDRPolls != 0 {
			t.Fatalf("paused poll did not reset monitor: polls=%d since=%v", mon.rawHDRPolls, mon.rawHDRSince)
		}
		// Resuming 5 seconds later starts a fresh grace window.
		if mon.observe(base.Add(5*time.Second), true, "pq", 1.0, true) {
			t.Fatal("first poll after resume tripped unsupported")
		}
	})
}
