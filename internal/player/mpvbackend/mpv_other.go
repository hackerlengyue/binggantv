//go:build !linux && !windows

package mpvbackend

import (
	"context"
	"errors"
	"io"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/player"
)

// Backend is the unified Linux/Windows libmpv playback engine. On macOS,
// playback uses modules/appleplayer (KSPlayer + full AVPlayer) instead.
type Backend struct{}

var (
	_ player.PlaybackBackend   = (*Backend)(nil)
	_ player.ScreenshotCapable = (*Backend)(nil)
)

// Available reports whether libmpv can be loaded on this platform.
func Available() bool { return false }

// New returns errors.ErrUnsupported on platforms that do not use libmpv.
func New() (*Backend, error) { return nil, errors.ErrUnsupported }

func (*Backend) Close() error                                    { return nil }
func (*Backend) Open(player.BackendOpenRequest) error            { return errors.ErrUnsupported }
func (*Backend) Play()                                           {}
func (*Backend) Pause()                                          {}
func (*Backend) Stop()                                           {}
func (*Backend) Seek(float64)                                    {}
func (*Backend) SetVolume(float64)                               {}
func (*Backend) SetMuted(bool)                                   {}
func (*Backend) SetRate(float64)                                 {}
func (*Backend) SetAspectMode(int)                               {}
func (*Backend) SetDisplaySize(int, int)                         {}
func (*Backend) SetAudioDelayMs(int)                             {}
func (*Backend) SelectAudioTrack(int)                            {}
func (*Backend) SelectSubtitleTrack(int)                         {}
func (*Backend) SetQualityEnhance(bool)                          {}
func (*Backend) SetFrameInterp(bool)                             {}
func (*Backend) SetVideoTransform(player.VideoTransform)         {}
func (*Backend) SetVideoColor(player.VideoColor)                 {}
func (*Backend) SetLoopFile(bool)                                {}
func (*Backend) SetABLoop(float64, float64)                      {}
func (*Backend) Snapshot() player.BackendSnapshot                { return player.BackendSnapshot{} }
func (*Backend) OnUpdate(func(player.BackendSnapshot)) io.Closer { return nil }
func (*Backend) Bitmap() *ui.Bitmap                              { return nil }
func (*Backend) Frame() *ui.Bitmap                               { return nil }
func (*Backend) CaptureScreenshot(context.Context, string) error { return errors.ErrUnsupported }
