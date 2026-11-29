package main

import "testing"

// TestPlayerEngineSettingHint pins the display copy shown under 首选播放器. The hint is
// platform-aware: macOS names the actual KSPlayer/AVPlayer engine behind each persisted
// mode, while Linux and Windows always explain the single libmpv engine. The persisted
// defaultPlayer values themselves must never change.
func TestPlayerEngineSettingHint(t *testing.T) {
	darwin := map[string]string{
		"自动 1":  "优先使用 KSPlayer（内置 FFmpeg 硬解），失败时自动回退系统 AVPlayer",
		"自动 2":  "优先使用系统 AVPlayer（支持原生隔空播放），失败时自动回退 KSPlayer",
		"增强播放器": "固定使用 KSPlayer（内置 FFmpeg + VideoToolbox 硬解，兼容 FLV/HEVC/RTSP/MKV）",
		"系统播放器": "固定使用系统 AVPlayer（原生低功耗播放与隔空播放）",
	}
	libmpv := "Linux / Windows 统一使用内置 libmpv 引擎（未安装时自动回退兼容中继）"

	t.Run("darwin names each engine", func(t *testing.T) {
		for mode, want := range darwin {
			if got := playerEngineSettingHint(mode, "darwin"); got != want {
				t.Errorf("playerEngineSettingHint(%q, darwin) = %q, want %q", mode, got, want)
			}
		}
	})

	for _, goos := range []string{"linux", "windows"} {
		t.Run(goos+" always reports libmpv", func(t *testing.T) {
			for _, mode := range []string{"自动 1", "自动 2", "增强播放器", "系统播放器"} {
				if got := playerEngineSettingHint(mode, goos); got != libmpv {
					t.Errorf("playerEngineSettingHint(%q, %s) = %q, want %q", mode, goos, got, libmpv)
				}
			}
		})
	}

	t.Run("unsupported inputs stay silent", func(t *testing.T) {
		// An empty legacy value or the macOS-only IINA external player has no engine hint;
		// neither is a KSPlayer/AVPlayer fallback mode, so a caption would mislead.
		for _, mode := range []string{"", "IINA", "未知模式"} {
			if got := playerEngineSettingHint(mode, "darwin"); got != "" {
				t.Errorf("playerEngineSettingHint(%q, darwin) = %q, want no hint", mode, got)
			}
		}
		if got := playerEngineSettingHint("自动 1", "freebsd"); got != "" {
			t.Errorf("playerEngineSettingHint(自动 1, freebsd) = %q, want no hint", got)
		}
	})
}
