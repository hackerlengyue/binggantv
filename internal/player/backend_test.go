package player

import "testing"

func TestBackendSnapshotToStreamMetrics(t *testing.T) {
	t.Run("empty snapshot reports no metrics", func(t *testing.T) {
		if got := (BackendSnapshot{}).ToStreamMetrics(); got != nil {
			t.Fatalf("ToStreamMetrics() = %+v, want nil", got)
		}
	})

	t.Run("bytes read alone does not fabricate metrics", func(t *testing.T) {
		snap := BackendSnapshot{State: "playing", ActiveEngine: EngineMPV, BytesRead: 1 << 20}
		if got := snap.ToStreamMetrics(); got != nil {
			t.Fatalf("ToStreamMetrics() = %+v, want nil for a snapshot with no media description", got)
		}
	})

	t.Run("bitrate alone is treated as media telemetry", func(t *testing.T) {
		snap := BackendSnapshot{BitrateBps: 4_000_000}
		got := snap.ToStreamMetrics()
		if got == nil {
			t.Fatal("ToStreamMetrics() = nil, want metrics for a positive bitrate")
		}
		if got.VideoBitrate != 4_000_000 {
			t.Fatalf("VideoBitrate = %d, want 4000000", got.VideoBitrate)
		}
	})

	t.Run("full telemetry maps every field and track", func(t *testing.T) {
		snap := BackendSnapshot{
			State:           "playing",
			ActiveEngine:    EngineMPV,
			Error:           "ignored by metrics",
			PositionSec:     12.5,
			DurationSec:     3600,
			Width:           1920,
			Height:          1080,
			FPS:             59.94,
			BitrateBps:      12_000_000,
			BytesRead:       8 << 20,
			DroppedFrames:   3,
			VideoCodec:      "hevc",
			AudioCodec:      "aac",
			AudioChannels:   6,
			AudioSampleRate: 48_000,
			AudioLayout:     "5.1",
			HardwareDecode:  true,
			AudioTracks: []BackendTrack{
				{
					ID: 0, Name: "主音轨", Language: "zh", Codec: "aac",
					Channels: 6, SampleRate: 48_000, ChannelLayout: "5.1", Selected: true,
				},
				{
					ID: 1, Name: "English", Language: "en", Codec: "ac3",
					Channels: 2, SampleRate: 44_100, ChannelLayout: "stereo",
				},
			},
			SubtitleTracks: []BackendTrack{
				{ID: 2, Name: "简体中文", Language: "zh", Codec: "subrip", Selected: true},
			},
		}

		got := snap.ToStreamMetrics()
		if got == nil {
			t.Fatal("ToStreamMetrics() = nil, want metrics")
		}
		if got.BytesRead != 8<<20 {
			t.Fatalf("BytesRead = %d, want %d", got.BytesRead, 8<<20)
		}
		if got.Width != 1920 || got.Height != 1080 {
			t.Fatalf("size = %dx%d, want 1920x1080", got.Width, got.Height)
		}
		if got.FPS != 59.94 {
			t.Fatalf("FPS = %f, want 59.94", got.FPS)
		}
		if got.VideoBitrate != 12_000_000 {
			t.Fatalf("VideoBitrate = %d, want 12000000", got.VideoBitrate)
		}
		if got.VideoCodec != "hevc" || got.AudioCodec != "aac" {
			t.Fatalf("codecs = %q/%q, want hevc/aac", got.VideoCodec, got.AudioCodec)
		}
		if got.AudioChannels != 6 || got.AudioSampleRate != 48_000 || got.AudioLayout != "5.1" {
			t.Fatalf("audio = %d ch / %d Hz / %q, want 6 / 48000 / 5.1",
				got.AudioChannels, got.AudioSampleRate, got.AudioLayout)
		}
		if !got.HardwareDecode {
			t.Fatal("HardwareDecode = false, want true")
		}
		if got.RelayMode != EngineMPV {
			t.Fatalf("RelayMode = %q, want the active engine %q", got.RelayMode, EngineMPV)
		}
		if len(got.AudioTracks) != 2 {
			t.Fatalf("AudioTracks = %d, want 2", len(got.AudioTracks))
		}
		first := got.AudioTracks[0]
		if first.Index != 0 || first.Title != "主音轨" || first.Language != "zh" || first.Codec != "aac" ||
			first.Channels != 6 || first.SampleRate != 48_000 || first.ChannelLayout != "5.1" {
			t.Fatalf("AudioTracks[0] = %+v, want the first backend track", first)
		}
		second := got.AudioTracks[1]
		if second.Index != 1 || second.Title != "English" || second.Language != "en" || second.Codec != "ac3" ||
			second.Channels != 2 || second.SampleRate != 44_100 || second.ChannelLayout != "stereo" {
			t.Fatalf("AudioTracks[1] = %+v, want the second backend track", second)
		}
		if len(got.SubtitleTracks) != 1 {
			t.Fatalf("SubtitleTracks = %d, want 1", len(got.SubtitleTracks))
		}
		sub := got.SubtitleTracks[0]
		if sub.Index != 2 || sub.Title != "简体中文" || sub.Language != "zh" || sub.Codec != "subrip" {
			t.Fatalf("SubtitleTracks[0] = %+v, want the backend subtitle track", sub)
		}
	})

	t.Run("audio-only telemetry still maps", func(t *testing.T) {
		snap := BackendSnapshot{
			ActiveEngine:    EngineKSPlayer,
			AudioCodec:      "mp3",
			AudioChannels:   2,
			AudioSampleRate: 44_100,
			AudioTracks:     []BackendTrack{{ID: 3, Name: "Radio", Codec: "mp3", Channels: 2}},
		}
		got := snap.ToStreamMetrics()
		if got == nil {
			t.Fatal("ToStreamMetrics() = nil, want audio-only metrics")
		}
		if got.Width != 0 || got.Height != 0 || got.VideoCodec != "" {
			t.Fatalf("audio-only metrics leaked video fields: %+v", got)
		}
		if len(got.AudioTracks) != 1 || got.AudioTracks[0].Index != 3 {
			t.Fatalf("AudioTracks = %+v, want the single backend track", got.AudioTracks)
		}
	})
}

func TestEnginePreferenceFromSetting(t *testing.T) {
	// The tokens are consumed by the native backends, so pin their literals.
	for token, want := range map[string]string{
		EngineAuto1:    "auto1",
		EngineAuto2:    "auto2",
		EngineKSPlayer: "ksplayer",
		EngineAVPlayer: "avplayer",
		EngineMPV:      "mpv",
	} {
		if token != want {
			t.Fatalf("engine token = %q, want %q", token, want)
		}
	}

	cases := []struct {
		setting string
		want    string
	}{
		{"自动 1", EngineAuto1},
		{"自动 2", EngineAuto2},
		{"增强播放器", EngineKSPlayer},
		{"系统播放器", EngineAVPlayer},
		{"", EngineAuto1},
		{"自动", EngineAuto1},
		{"unknown", EngineAuto1},
		{"自动 3", EngineAuto1},
		{"KSPlayer", EngineAuto1},
	}
	for _, tc := range cases {
		if got := EnginePreferenceFromSetting(tc.setting); got != tc.want {
			t.Fatalf("EnginePreferenceFromSetting(%q) = %q, want %q", tc.setting, got, tc.want)
		}
	}
}
