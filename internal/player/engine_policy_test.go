package player

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"
)

func TestPlanNativeOpenRequestEngineResolution(t *testing.T) {
	tests := []struct {
		name          string
		defaultPlayer string
		backendKind   string
		want          string
	}{
		{"unset setting defaults to 自动 1", "", "", EngineAuto1},
		{"自动 1", "自动 1", "", EngineAuto1},
		{"自动 2", "自动 2", "", EngineAuto2},
		{"增强播放器 pins KSPlayer", "增强播放器", "", EngineKSPlayer},
		{"系统播放器 pins AVPlayer", "系统播放器", "", EngineAVPlayer},
		{"unknown third-party player falls back to 自动 1", "IINA", "", EngineAuto1},
		{"appleplayer keeps the user preference", "自动 2", "appleplayer", EngineAuto2},
		{"libmpv always plans mpv", "系统播放器", "libmpv", EngineMPV},
		{"libmpv wins over 自动 2", "自动 2", "libmpv", EngineMPV},
		{"libmpv wins over a pinned macOS engine", "增强播放器", "libmpv", EngineMPV},
		{"backend kind is trimmed and case-folded", "自动 1", "  LibMPV ", EngineMPV},
		{"fake surface follows the preference", "自动 2", "fake", EngineAuto2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := PlanNativeOpenRequest(NativeOpenConfig{DefaultPlayer: tc.defaultPlayer, BackendKind: tc.backendKind})
			if req.Engine != tc.want {
				t.Fatalf("Engine = %q, want %q", req.Engine, tc.want)
			}
		})
	}
}

func TestPlanNativeOpenRequestMapsEveryField(t *testing.T) {
	cfg := NativeOpenConfig{
		PlayURL:               "http://example.test/live/1.ts",
		DefaultPlayer:         "自动 1",
		BackendKind:           "appleplayer",
		UserAgent:             "binggantv/1.0",
		Referer:               "http://portal.test/",
		Headers:               map[string]string{"X-Auth": "token"},
		PreferredDPI:          "high",
		TimeoutSec:            3,
		ForceAVSync:           true,
		HardwareDecode:        true,
		SecondOpen:            true,
		MiniBufferSec:         2.5,
		LiveStream:            true,
		AutoDeinterlace:       true,
		DeinterlaceDoubleRate: true,
		RTSPOverTCP:           true,
		HomePodMode:           true,
		AudioOffsetMs:         120,
		QualityEnhance:        true,
		FrameInterp:           true,
		AspectMode:            2,
		AutoPlay:              true,
		Volume:                0.65,
		Muted:                 true,
		Rate:                  1.25,
		AllowVolumeBoost:      true,
		VideoTransform:        VideoTransform{RotateDeg: 90, FlipH: true, Zoom: 1.5},
		VideoColor:            VideoColor{Brightness: 10, Contrast: -20, Saturation: 30},
		LoopFile:              true,
		ABLoopA:               12.5,
		ABLoopB:               45,
	}
	want := BackendOpenRequest{
		URL:                   "http://example.test/live/1.ts",
		Engine:                EngineKSPlayer,
		UserAgent:             "binggantv/1.0",
		Referer:               "http://portal.test/",
		Headers:               map[string]string{"X-Auth": "token"},
		PreferredDPI:          "high",
		TimeoutSec:            3,
		ForceAVSync:           true,
		HardwareDecode:        true,
		SecondOpen:            true,
		MiniBufferSec:         2.5,
		LiveStream:            true,
		AutoDeinterlace:       true,
		DeinterlaceDoubleRate: true,
		RTSPOverTCP:           true,
		AudioDelayMs:          -80, // 120ms saved offset minus HomePod's 200ms advance
		QualityEnhance:        true,
		FrameInterp:           true,
		AspectMode:            2,
		AutoPlay:              true,
		Volume:                0.65,
		Muted:                 true,
		Rate:                  1.25,
		VideoTransform:        VideoTransform{RotateDeg: 90, FlipH: true, Zoom: 1.5},
		VideoColor:            VideoColor{Brightness: 10, Contrast: -20, Saturation: 30},
		LoopFile:              true,
		ABLoopA:               12.5,
		ABLoopB:               45,
	}
	got := PlanNativeOpenRequest(cfg)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("PlanNativeOpenRequest() =\n%+v\nwant\n%+v", got, want)
	}
}

func TestPlanNativeOpenRequestVolumeBoostClamp(t *testing.T) {
	tests := []struct {
		name  string
		boost bool
		in    float64
		want  float64
	}{
		{"boost disabled clamps at full", false, 1.5, 1},
		{"boost enabled passes 1.5", true, 1.5, 1.5},
		{"boost enabled passes 2.0", true, 2.0, 2},
		{"boost enabled clamps above 2.0", true, 2.5, 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := PlanNativeOpenRequest(NativeOpenConfig{Volume: tc.in, AllowVolumeBoost: tc.boost}).Volume
			if got != tc.want {
				t.Fatalf("Volume(%v, boost=%v) = %v, want %v", tc.in, tc.boost, got, tc.want)
			}
		})
	}
}

func TestPlanNativeOpenRequestNormalizesSessionControls(t *testing.T) {
	req := PlanNativeOpenRequest(NativeOpenConfig{
		VideoTransform: VideoTransform{RotateDeg: -90, Zoom: 9},
		VideoColor:     VideoColor{Brightness: 400, Contrast: -400, Saturation: 25},
		ABLoopA:        -5,
		ABLoopB:        10,
	})
	if req.VideoTransform.RotateDeg != 270 || req.VideoTransform.Zoom != 3 {
		t.Fatalf("VideoTransform = %+v, want rotation 270 zoom 3", req.VideoTransform)
	}
	if req.VideoColor != (VideoColor{Brightness: 100, Contrast: -100, Saturation: 25}) {
		t.Fatalf("VideoColor = %+v, want clamped", req.VideoColor)
	}
	if req.ABLoopA != -1 || req.ABLoopB != 10 {
		t.Fatalf("AB loop = (%v, %v), want (-1, 10)", req.ABLoopA, req.ABLoopB)
	}
}

func TestVideoTransformAndColorNormalization(t *testing.T) {
	tests := []struct {
		in   VideoTransform
		want VideoTransform
	}{
		{VideoTransform{}, VideoTransform{Zoom: 1}},
		{VideoTransform{RotateDeg: 45}, VideoTransform{RotateDeg: 90, Zoom: 1}},
		{VideoTransform{RotateDeg: 44}, VideoTransform{Zoom: 1}},
		{VideoTransform{RotateDeg: -90}, VideoTransform{RotateDeg: 270, Zoom: 1}},
		{VideoTransform{RotateDeg: 360}, VideoTransform{Zoom: 1}},
		{VideoTransform{RotateDeg: 300}, VideoTransform{RotateDeg: 270, Zoom: 1}},
		{VideoTransform{Zoom: 0.1}, VideoTransform{Zoom: 0.5}},
		{VideoTransform{Zoom: 0.5}, VideoTransform{Zoom: 0.5}},
		{VideoTransform{Zoom: 2.25}, VideoTransform{Zoom: 2.25}},
		{VideoTransform{Zoom: 9}, VideoTransform{Zoom: 3}},
		{VideoTransform{Zoom: math.NaN()}, VideoTransform{Zoom: 1}},
		{VideoTransform{Zoom: math.Inf(1)}, VideoTransform{Zoom: 1}},
		{VideoTransform{Zoom: -2}, VideoTransform{Zoom: 1}},
	}
	for _, tc := range tests {
		if got := NormalizeVideoTransform(tc.in); got != tc.want {
			t.Fatalf("NormalizeVideoTransform(%+v) = %+v, want %+v", tc.in, got, tc.want)
		}
	}
	if !(VideoTransform{Zoom: 1}).IsNeutral() {
		t.Fatal("unit transform must be neutral")
	}
	if (VideoTransform{RotateDeg: 90}).IsNeutral() {
		t.Fatal("rotated transform must not be neutral")
	}
	if got := ClampVideoColor(VideoColor{Brightness: 200, Contrast: -200, Saturation: 7}); got != (VideoColor{Brightness: 100, Contrast: -100, Saturation: 7}) {
		t.Fatalf("ClampVideoColor() = %+v", got)
	}
	if !(VideoColor{}).IsNeutral() || (VideoColor{Saturation: 1}).IsNeutral() {
		t.Fatal("VideoColor.IsNeutral() mismatch")
	}
}

func TestPlanNativeOpenRequestVolumeClamp(t *testing.T) {
	tests := []struct {
		name string
		in   float64
		want float64
	}{
		{"negative clamps to silent", -0.5, 0},
		{"zero stays silent", 0, 0},
		{"fraction passes through", 0.42, 0.42},
		{"one stays full", 1, 1},
		{"above one clamps to full", 1.5, 1},
		{"positive infinity clamps to full", math.Inf(1), 1},
		{"negative infinity clamps to silent", math.Inf(-1), 0},
		{"NaN resolves to full volume", math.NaN(), nativeVolumeDefault},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := PlanNativeOpenRequest(NativeOpenConfig{Volume: tc.in}).Volume; got != tc.want {
				t.Fatalf("Volume(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestPlanNativeOpenRequestRateClamp(t *testing.T) {
	tests := []struct {
		name string
		in   float64
		want float64
	}{
		{"unset zero means normal speed", 0, 1},
		{"negative means normal speed", -1, 1},
		{"NaN means normal speed", math.NaN(), 1},
		{"negative infinity means normal speed", math.Inf(-1), 1},
		{"below minimum clamps up", 0.1, 0.25},
		{"minimum passes", 0.25, 0.25},
		{"fraction passes", 1.25, 1.25},
		{"maximum passes", 4, 4},
		{"above maximum clamps down", 5, 4},
		{"positive infinity clamps down", math.Inf(1), 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := PlanNativeOpenRequest(NativeOpenConfig{Rate: tc.in}).Rate; got != tc.want {
				t.Fatalf("Rate(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestPlanNativeOpenRequestMiniBuffer(t *testing.T) {
	tests := []struct {
		name       string
		in         float64
		secondOpen bool
		want       float64
	}{
		{"unset uses the standard buffer", 0, false, nativeMiniBufferDefault},
		{"unset on a second open uses the shorter buffer", 0, true, nativeMiniBufferDefaultSecondOpen},
		{"negative is unset", -1, false, nativeMiniBufferDefault},
		{"NaN is unset", math.NaN(), false, nativeMiniBufferDefault},
		{"NaN on a second open uses the shorter buffer", math.NaN(), true, nativeMiniBufferDefaultSecondOpen},
		{"negative infinity is unset", math.Inf(-1), true, nativeMiniBufferDefaultSecondOpen},
		{"below minimum clamps up", 0.05, false, 0.2},
		{"minimum passes", 0.2, true, 0.2},
		{"fraction passes", 2.5, false, 2.5},
		{"maximum passes", 30, false, 30},
		{"above maximum clamps down", 40, false, 30},
		{"positive infinity clamps down", math.Inf(1), true, 30},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := PlanNativeOpenRequest(NativeOpenConfig{MiniBufferSec: tc.in, SecondOpen: tc.secondOpen}).MiniBufferSec
			if got != tc.want {
				t.Fatalf("MiniBufferSec(%v, secondOpen=%t) = %v, want %v", tc.in, tc.secondOpen, got, tc.want)
			}
		})
	}
}

func TestPlanNativeOpenRequestAudioDelay(t *testing.T) {
	tests := []struct {
		name     string
		offsetMs int
		homePod  bool
		want     int
	}{
		{"no offset stays zero", 0, false, 0},
		{"offset passes through", 500, false, 500},
		{"negative offset passes through", -300, false, -300},
		{"HomePod combines with the saved offset", 500, true, 300},
		{"HomePod on a zero offset advances audio", 0, true, -200},
		{"HomePod keeps a negative offset negative", -300, true, -500},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := PlanNativeOpenRequest(NativeOpenConfig{AudioOffsetMs: tc.offsetMs, HomePodMode: tc.homePod}).AudioDelayMs
			if got != tc.want {
				t.Fatalf("AudioDelayMs(offset=%d, homePod=%t) = %d, want %d", tc.offsetMs, tc.homePod, got, tc.want)
			}
		})
	}
}

func TestPlanNativeOpenRequestHeadersAreCopied(t *testing.T) {
	t.Run("nil headers stay nil", func(t *testing.T) {
		if got := PlanNativeOpenRequest(NativeOpenConfig{}).Headers; got != nil {
			t.Fatalf("Headers = %#v, want nil", got)
		}
	})

	t.Run("empty headers normalize to nil", func(t *testing.T) {
		got := PlanNativeOpenRequest(NativeOpenConfig{Headers: map[string]string{}}).Headers
		if got != nil {
			t.Fatalf("Headers = %#v, want nil", got)
		}
	})

	t.Run("editing the config after planning does not leak", func(t *testing.T) {
		headers := map[string]string{"X-Auth": "token", "User-Agent": "ua"}
		req := PlanNativeOpenRequest(NativeOpenConfig{Headers: headers})
		headers["X-Auth"] = "changed"
		headers["X-New"] = "new"
		if req.Headers["X-Auth"] != "token" {
			t.Fatalf("request header changed with the config map: %q", req.Headers["X-Auth"])
		}
		if _, ok := req.Headers["X-New"]; ok {
			t.Fatalf("request gained a key added to the config map: %#v", req.Headers)
		}
	})

	t.Run("editing the request does not leak into the config", func(t *testing.T) {
		headers := map[string]string{"X-Auth": "token"}
		req := PlanNativeOpenRequest(NativeOpenConfig{Headers: headers})
		req.Headers["X-Auth"] = "changed"
		if headers["X-Auth"] != "token" {
			t.Fatalf("config header changed with the request map: %q", headers["X-Auth"])
		}
	})
}

func TestPlanNativeOpenRequestIsDeterministic(t *testing.T) {
	cfg := NativeOpenConfig{
		PlayURL:       "http://example.test/live.m3u8",
		DefaultPlayer: "自动 2",
		BackendKind:   "libmpv",
		Headers:       map[string]string{"X-Auth": "token"},
		Volume:        0.5,
		Rate:          1.5,
		MiniBufferSec: 1.25,
	}
	first := PlanNativeOpenRequest(cfg)
	second := PlanNativeOpenRequest(cfg)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("two identical configs produced different requests:\n%+v\n%+v", first, second)
	}
}

func TestShouldUseNativeBackend(t *testing.T) {
	tests := []struct {
		name       string
		disable    bool
		liveUI     bool
		split      bool
		local      bool
		stalkerCmd string
		want       bool
	}{
		{"live channel in the player window", false, true, false, false, "", true},
		{"local file also plays natively", false, true, false, true, "", true},
		{"video open disabled", true, true, false, false, "", false},
		{"video open disabled takes precedence over everything", true, true, false, true, "", false},
		{"no live UI", false, false, false, true, "", false},
		{"split fusion channel", false, true, true, false, "", false},
		{"split fusion local file", false, true, true, true, "", false},
		{"Stalker portal command", false, true, false, false, "create_link", false},
		{"whitespace-only Stalker command counts as empty", false, true, false, false, "   ", true},
		{"every veto at once", true, false, true, true, "cmd", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ShouldUseNativeBackend(tc.disable, tc.liveUI, tc.split, tc.local, tc.stalkerCmd)
			if got != tc.want {
				t.Fatalf("ShouldUseNativeBackend(disable=%t, liveUI=%t, split=%t, local=%t, cmd=%q) = %t, want %t",
					tc.disable, tc.liveUI, tc.split, tc.local, tc.stalkerCmd, got, tc.want)
			}
		})
	}
}

func TestNativeFailureShouldFallbackToRelay(t *testing.T) {
	fatal := errors.New("native open failed")
	wrapped := fmt.Errorf("open stream: %w", fatal)
	unsupported := fmt.Errorf("surface: %w", errors.ErrUnsupported)

	tests := []struct {
		name         string
		err          error
		backendKind  string
		alreadyTried bool
		want         bool
	}{
		{"nil error never falls back", nil, "appleplayer", false, false},
		{"fatal init error earns one relay attempt", fatal, "appleplayer", false, true},
		{"wrapped fatal init error earns one relay attempt", wrapped, "libmpv", false, true},
		{"unsupported engine falls back", errors.ErrUnsupported, "libmpv", false, true},
		{"wrapped unsupported engine falls back", unsupported, "appleplayer", false, true},
		{"deadline expiry is a fatal init error", context.DeadlineExceeded, "libmpv", false, true},
		{"cancelled load is a deliberate stop", context.Canceled, "appleplayer", false, false},
		{"wrapped cancellation is a deliberate stop", fmt.Errorf("load: %w", context.Canceled), "libmpv", false, false},
		{"already tried relay with a fatal error", fatal, "appleplayer", true, false},
		{"already tried relay with unsupported", errors.ErrUnsupported, "libmpv", true, false},
		{"already tried relay with a cancellation", context.Canceled, "libmpv", true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NativeFailureShouldFallbackToRelay(tc.err, tc.backendKind, tc.alreadyTried)
			if got != tc.want {
				t.Fatalf("NativeFailureShouldFallbackToRelay(%v, %q, %t) = %t, want %t",
					tc.err, tc.backendKind, tc.alreadyTried, got, tc.want)
			}
		})
	}
}

func TestNativeFailureShouldFallbackToRelayIsEngineAgnostic(t *testing.T) {
	err := errors.New("native open failed")
	for _, kind := range []string{"", "appleplayer", "libmpv", "fake", "hooked"} {
		if !NativeFailureShouldFallbackToRelay(err, kind, false) {
			t.Fatalf("backendKind %q suppressed the relay fallback for a fatal init error", kind)
		}
	}
}

func TestHomePodAudioDelayCompensationIsExported(t *testing.T) {
	// The app-level live-offset path applies the same number to a playing
	// surface, so the exported constant is the single source of truth.
	if HomePodAudioDelayCompensationMs != 200 {
		t.Fatalf("HomePodAudioDelayCompensationMs = %d, want 200", HomePodAudioDelayCompensationMs)
	}
	if got := PlanNativeOpenRequest(NativeOpenConfig{HomePodMode: true}).AudioDelayMs; got != -HomePodAudioDelayCompensationMs {
		t.Fatalf("AudioDelayMs(HomePod) = %d, want %d", got, -HomePodAudioDelayCompensationMs)
	}
}

func TestPlanNativeOpenRequestEngineWithAudioDelay(t *testing.T) {
	tests := []struct {
		name          string
		defaultPlayer string
		backendKind   string
		offsetMs      int
		homePod       bool
		want          string
	}{
		{"no delay keeps the system player", "系统播放器", "appleplayer", 0, false, EngineAVPlayer},
		{"saved offset pins KSPlayer over the system player", "系统播放器", "appleplayer", 120, false, EngineKSPlayer},
		{"negative offset also pins KSPlayer", "系统播放器", "appleplayer", -300, false, EngineKSPlayer},
		{"自动 2 with a delay plans KSPlayer", "自动 2", "appleplayer", 50, false, EngineKSPlayer},
		{"自动 2 without a delay keeps AVPlayer first", "自动 2", "appleplayer", 0, false, EngineAuto2},
		{"HomePod advance pins KSPlayer on 自动 2", "自动 2", "appleplayer", 0, true, EngineKSPlayer},
		{"自动 1 with a delay pins KSPlayer", "自动 1", "appleplayer", 120, false, EngineKSPlayer},
		{"增强播放器 is already KSPlayer", "增强播放器", "appleplayer", 120, false, EngineKSPlayer},
		{"libmpv ignores the Apple engine rule", "系统播放器", "libmpv", 120, false, EngineMPV},
		{"libmpv with HomePod stays mpv", "自动 2", "libmpv", 0, true, EngineMPV},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := PlanNativeOpenRequest(NativeOpenConfig{
				DefaultPlayer: tc.defaultPlayer,
				BackendKind:   tc.backendKind,
				AudioOffsetMs: tc.offsetMs,
				HomePodMode:   tc.homePod,
			})
			if req.Engine != tc.want {
				t.Fatalf("Engine = %q, want %q", req.Engine, tc.want)
			}
		})
	}
}

func TestPermanentPlaybackFailure(t *testing.T) {
	tests := []struct {
		name string
		text string
		want bool
	}{
		{"empty text is not a verdict", "", false},
		{"whitespace is not a verdict", "   ", false},
		{"FFmpeg 404", "Server returned 404 Not Found", true},
		{"FFmpeg 403", "Server returned 403 Forbidden", true},
		{"FFmpeg 401", "Server returned 401 Unauthorized", true},
		{"FFmpeg 410", "Server returned 410 Gone", true},
		{"FFmpeg 404 lowercase", "server returned 404 not found", true},
		{"HTTP error 404", "HTTP error 404", true},
		{"HTTP error 403", "http error 403", true},
		{"status 404", "status 404", true},
		{"status=404", "status=404", true},
		{"status 410", "status 410", true},
		{"404 phrase alone", "404 Not Found", true},
		{"403 phrase alone", "403 Forbidden", true},
		{"no such host", `Get "http://nope.invalid/x": dial tcp: lookup nope.invalid: no such host`, true},
		{"glibc resolver failure", "Name or service not known", true},
		{"macOS resolver failure", "nodename nor servname provided, or not known", true},
		{"500 is transient", "Server returned 500 Internal Server Error", false},
		{"502 is transient", "HTTP error 502 Bad Gateway", false},
		{"503 is transient", "status 503 Service Unavailable", false},
		{"timeout is transient", "i/o timeout", false},
		{"EOF is transient", "unexpected EOF", false},
		{"codec failure is engine-specific", "Could not find codec parameters for stream 0", false},
		{"temporary DNS failure is transient", "Temporary failure in name resolution", false},
		{"connection refused is transient", "dial tcp 127.0.0.1:80: connect: connection refused", false},
		{"a URL path mentioning 404 does not match", "http://example.test/channel-404/index.m3u8: connection reset by peer", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := PermanentPlaybackFailure(tc.text); got != tc.want {
				t.Fatalf("PermanentPlaybackFailure(%q) = %t, want %t", tc.text, got, tc.want)
			}
		})
	}
}
