//go:build linux || windows

package main

import (
	"errors"
	"testing"

	"binggantv/internal/player"
)

func TestMPVNativeSurfaceNilAndZeroSafety(t *testing.T) {
	for name, s := range map[string]*mpvNativeSurface{
		"nil":          nil,
		"zero-backend": {},
	} {
		t.Run(name, func(t *testing.T) {
			if err := s.Open(player.BackendOpenRequest{}); !errors.Is(err, errors.ErrUnsupported) {
				t.Fatalf("Open() = %v, want ErrUnsupported", err)
			}
			s.Play()
			s.Pause()
			s.Stop()
			s.Seek(12.5)
			s.SetVolume(0.5)
			s.SetMuted(true)
			s.SetRate(1.5)
			s.SetAspectMode(2)
			s.SetAudioDelayMs(100)
			s.SelectAudioTrack(1)
			s.SelectSubtitleTrack(2)
			s.SetQualityEnhance(true)
			s.SetFrameInterp(true)
			s.SetVideoTransform(player.VideoTransform{RotateDeg: 90, FlipH: true, Zoom: 1.5})
			s.SetVideoColor(player.VideoColor{Brightness: 10, Contrast: -10, Saturation: 5})
			s.SetLoopFile(true)
			s.SetABLoop(10, 20)
			s.Render(nil, "k", 0)
			if snap := s.Snapshot(); snap.State != "" {
				t.Fatalf("Snapshot().State = %q, want empty", snap.State)
			}
			if closer := s.OnUpdate(func(player.BackendSnapshot) {}); closer != nil {
				t.Fatalf("OnUpdate() = %v, want nil", closer)
			}
			if err := s.Close(); err != nil {
				t.Fatalf("Close() = %v, want nil", err)
			}
		})
	}
}
