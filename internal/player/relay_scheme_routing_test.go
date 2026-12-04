package player

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestStreamSchemeRequiresFFmpegAlignedWithProtocolsAndTransmux(t *testing.T) {
	allowedProtocols := strings.Split(ffmpegRemoteProtocols, ",")
	for _, prefix := range ffmpegOnlyStreamSchemes {
		proto := strings.TrimSuffix(prefix, "://")
		if !slices.Contains(allowedProtocols, proto) {
			t.Errorf("scheme %q is in ffmpegOnlyStreamSchemes but missing from ffmpegRemoteProtocols", prefix)
		}
		sample := prefix + "stream.example:9000/live"
		if !StreamSchemeRequiresFFmpeg(sample) {
			t.Errorf("StreamSchemeRequiresFFmpeg(%q) = false, want true", sample)
		}
		if !StreamSchemeRequiresFFmpeg(strings.ToUpper(prefix) + "stream.example:9000/live") {
			t.Errorf("StreamSchemeRequiresFFmpeg(uppercase %q) = false, want true", prefix)
		}
		if !NeedsFFmpegTransmux(StreamOptions{URL: sample}) {
			t.Errorf("NeedsFFmpegTransmux(%q) = false, want true", sample)
		}
	}

	for _, httpURL := range []string{
		"http://stream.example/live.m3u8",
		"https://stream.example/live.m3u8",
		"HTTP://stream.example/live.mp4",
		"",
		"/local/file.mp4",
	} {
		if StreamSchemeRequiresFFmpeg(httpURL) {
			t.Errorf("StreamSchemeRequiresFFmpeg(%q) = true, want false", httpURL)
		}
	}
}

func TestBuildFFmpegHLSArgsCanonicalizesUppercaseSchemes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		input     string
		wantInput string
		wantProto string
	}{
		{
			name:      "uppercase SRT preserves case-sensitive streamid",
			input:     "SRT://Stream.Example:9000/Live?streamid=Live/Ch1%20HD",
			wantInput: "srt://Stream.Example:9000/Live?streamid=Live/Ch1%20HD",
			wantProto: "srt",
		},
		{
			name:      "mixed-case MMST preserves path case",
			input:     "MmSt://Stream.Example:1755/Live/ChannelOne",
			wantInput: "mmst://Stream.Example:1755/Live/ChannelOne",
			wantProto: "mmst",
		},
		{
			name:      "uppercase RTSP preserves query",
			input:     "RTSP://Cam.Example:554/H264?Token=AbC%2B123",
			wantInput: "rtsp://Cam.Example:554/H264?Token=AbC%2B123",
			wantProto: "rtsp",
		},
		{
			name:      "uppercase HTTP",
			input:     "HTTP://Origin.Example/Live/Index.m3u8?Key=Val",
			wantInput: "http://Origin.Example/Live/Index.m3u8?Key=Val",
			wantProto: "http",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := BuildFFmpegHLSArgs(StreamOptions{URL: tc.input}, tc.input, "seg_%05d.ts", "index.m3u8", false)
			idx := slices.Index(args, "-i")
			if idx < 0 || idx+1 >= len(args) {
				t.Fatalf("BuildFFmpegHLSArgs(%q) missing -i in %q", tc.input, args)
			}
			if got := args[idx+1]; got != tc.wantInput {
				t.Fatalf("BuildFFmpegHLSArgs(%q) -i = %q, want %q", tc.input, got, tc.wantInput)
			}
			wlIdx := slices.Index(args, "-protocol_whitelist")
			if wlIdx < 0 || wlIdx+1 >= len(args) || !strings.Contains(args[wlIdx+1], tc.wantProto) {
				t.Fatalf("BuildFFmpegHLSArgs(%q) -protocol_whitelist missing %q in %q", tc.input, tc.wantProto, args)
			}
		})
	}

	t.Run("fusion audio input scheme is also canonicalized", func(t *testing.T) {
		opts := StreamOptions{
			URL:            "SRT://video.example:9000/Video",
			FusionAudioURL: "MMST://audio.example:1755/AudioTrack",
		}
		args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)
		var inputs []string
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-i" {
				inputs = append(inputs, args[i+1])
			}
		}
		want := []string{"srt://video.example:9000/Video", "mmst://audio.example:1755/AudioTrack"}
		if !slices.Equal(inputs, want) {
			t.Fatalf("BuildFFmpegHLSArgs -i inputs = %q, want %q", inputs, want)
		}
	})
}

func TestStartSessionRoutesSRTAndMMSTToFFmpegWithoutForceTransmux(t *testing.T) {
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		url       string
		wantInput string
		proto     string
	}{
		{name: "srt", url: "srt://stream.example:9000?streamid=live", wantInput: "srt://stream.example:9000?streamid=live", proto: "srt"},
		{name: "mmst", url: "mmst://stream.example:1755/live", wantInput: "mmst://stream.example:1755/live", proto: "mmst"},
		{name: "uppercase_srt", url: "SRT://stream.example:9000?streamid=Live/Ch1", wantInput: "srt://stream.example:9000?streamid=Live/Ch1", proto: "srt"},
		{name: "uppercase_mmst", url: "MMST://stream.example:1755/Live/Channel", wantInput: "mmst://stream.example:1755/Live/Channel", proto: "mmst"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "ffmpeg-argv.txt")
			t.Setenv("KANKAN_PLAYER_TEST_TOOL_MARKER", marker)

			relay := NewRelayServer(false)
			defer relay.Close()

			sess, err := relay.StartSession(t.Context(), StreamOptions{
				URL:                tc.url,
				ForceTransmux:      false,
				FFmpegPath:         tool,
				FFprobePath:        tool,
				DisableSystemProxy: true,
				Timeout:            2 * time.Second,
			})
			if sess != nil {
				sess.Stop()
				t.Fatalf("StartSession(%q) unexpectedly published session %+v", tc.url, sess)
			}
			var startErr *RelayStartError
			if !errors.As(err, &startErr) {
				t.Fatalf("StartSession(%q) error = %T (%v), want *RelayStartError", tc.url, err, err)
			}
			if startErr.Mode != "ffmpeg-hls" {
				t.Fatalf("StartSession(%q) RelayStartError.Mode = %q, want %q (err=%v)", tc.url, startErr.Mode, "ffmpeg-hls", err)
			}

			rawArgv, readErr := os.ReadFile(marker)
			if readErr != nil {
				t.Fatalf("StartSession(%q) did not invoke FFmpeg transmuxer: %v", tc.url, readErr)
			}
			args := strings.Split(strings.TrimSpace(string(rawArgv)), "\n")
			inIdx := slices.Index(args, "-i")
			if inIdx < 0 || inIdx+1 >= len(args) || args[inIdx+1] != tc.wantInput {
				t.Fatalf("FFmpeg argv %q has -i=%q, want %q", args, func() string {
					if inIdx >= 0 && inIdx+1 < len(args) {
						return args[inIdx+1]
					}
					return ""
				}(), tc.wantInput)
			}
			wlIdx := slices.Index(args, "-protocol_whitelist")
			if wlIdx < 0 || wlIdx+1 >= len(args) || !strings.Contains(args[wlIdx+1], tc.proto) {
				t.Fatalf("FFmpeg -protocol_whitelist missing %q in argv %q", tc.proto, args)
			}

			relay.mu.RLock()
			sessionCount := len(relay.sessions)
			relay.mu.RUnlock()
			if sessionCount != 0 {
				t.Fatalf("relay published %d sessions, want 0", sessionCount)
			}
		})
	}
}

func TestHTTPOnlyRelayRejectsSRTAndMMSTBeforePublishingProxyURL(t *testing.T) {
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		url  string
	}{
		{name: "srt", url: "srt://stream.example:9000?streamid=live"},
		{name: "mmst", url: "mmst://stream.example:1755/live"},
	} {
		t.Run(tc.name+"/system_only_retry", func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "ffmpeg-must-not-run.txt")
			t.Setenv("KANKAN_PLAYER_TEST_TOOL_MARKER", marker)

			relay := NewRelayServer(false)
			defer relay.Close()

			sess, err := relay.StartSession(t.Context(), StreamOptions{
				URL:                    tc.url,
				ForceTransmux:          false,
				DisableProbeEscalation: true,
				FFmpegPath:             tool,
				FFprobePath:            tool,
				DisableSystemProxy:     true,
				Timeout:                2 * time.Second,
			})
			if sess != nil {
				sess.Stop()
				t.Fatalf("HTTP-only retry published proxy URL %q for %q", sess.LocalURL, tc.url)
			}
			var startErr *RelayStartError
			if !errors.As(err, &startErr) {
				t.Fatalf("HTTP-only retry error = %T (%v), want *RelayStartError", err, err)
			}
			if startErr.Mode != "hls-proxy" {
				t.Fatalf("HTTP-only retry RelayStartError.Mode = %q, want %q", startErr.Mode, "hls-proxy")
			}
			if !strings.Contains(err.Error(), "FFmpeg") {
				t.Fatalf("HTTP-only retry error %q does not explain FFmpeg requirement", err.Error())
			}
			if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("HTTP-only retry spawned FFmpeg unexpectedly (stat err=%v)", statErr)
			}
			relay.mu.RLock()
			sessionCount := len(relay.sessions)
			relay.mu.RUnlock()
			if sessionCount != 0 {
				t.Fatalf("HTTP-only retry registered %d sessions, want 0", sessionCount)
			}
		})

		t.Run(tc.name+"/direct_http_proxy", func(t *testing.T) {
			relay := NewRelayServer(false)
			defer relay.Close()

			sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
				URL:                tc.url,
				DisableSystemProxy: true,
				Timeout:            2 * time.Second,
			})
			if sess != nil {
				sess.Stop()
				t.Fatalf("StartHTTPProxySession published proxy URL %q for %q", sess.LocalURL, tc.url)
			}
			var startErr *RelayStartError
			if !errors.As(err, &startErr) {
				t.Fatalf("StartHTTPProxySession error = %T (%v), want *RelayStartError", err, err)
			}
			if startErr.Mode != "hls-proxy" {
				t.Fatalf("StartHTTPProxySession Mode = %q, want %q", startErr.Mode, "hls-proxy")
			}
			if !strings.Contains(err.Error(), "HTTP/HTTPS") || !strings.Contains(err.Error(), tc.name+"://") {
				t.Fatalf("StartHTTPProxySession error %q should clearly name HTTP/HTTPS restriction and scheme %q", err.Error(), tc.name+"://")
			}
			relay.mu.RLock()
			sessionCount := len(relay.sessions)
			relay.mu.RUnlock()
			if sessionCount != 0 {
				t.Fatalf("StartHTTPProxySession registered %d sessions, want 0", sessionCount)
			}
		})
	}
}
