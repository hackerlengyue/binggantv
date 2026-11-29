//go:build !darwin && !linux && !windows

package main

import "errors"

// createPlatformNativePlayerSurface reports that this platform has no native
// playback engine (appleplayer or libmpv), so callers fall back to the
// RelayServer + ui/video pipeline.
func createPlatformNativePlayerSurface() (nativePlayerSurface, error) {
	return nil, errors.ErrUnsupported
}
