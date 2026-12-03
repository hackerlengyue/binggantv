//go:build !darwin && !linux && !windows

package m3u

// playlistLocalFilesystemTypes is unused on platforms without a mount-table
// implementation: playlistPathLocality reports every location as unknown.
var playlistLocalFilesystemTypes = map[string]struct{}{}

// playlistPathLocality cannot establish filesystem locality on this platform,
// so callers keep the historical last-comma split and never probe the path.
func playlistPathLocality(string) (local, known bool) {
	return false, false
}
