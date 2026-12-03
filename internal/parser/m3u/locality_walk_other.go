//go:build !darwin && !linux && !windows

package m3u

import "os"

// playlistStatNoFollow cannot perform a no-follow, handle-relative walk on this
// platform, so no local path is ever probed. playlistPathLocality also reports
// the location as unknown here, so callers keep the historical last-comma split
// instead of resolving the path.
func playlistStatNoFollow(string) (os.FileInfo, error) {
	return nil, os.ErrPermission
}
