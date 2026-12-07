package mpvbackend

import (
	"testing"

	"binggantv/internal/player"
)

// TestMediaOptionsCachePauseInitialFollowsLiveStream pins Fix 6's buffer plan:
// a live open must fill mpv's initial cache before advancing playback, and a
// finite/VOD/local open must write the reset explicitly so a reused backend
// never carries a live open's "yes" onto a seekable stream.
func TestMediaOptionsCachePauseInitialFollowsLiveStream(t *testing.T) {
	tests := []struct {
		name string
		req  player.BackendOpenRequest
		want string
	}{
		{
			name: "live HLS open",
			req:  player.BackendOpenRequest{URL: "http://example.test/live/index.m3u8", LiveStream: true},
			want: "yes",
		},
		{
			name: "live TS open",
			req:  player.BackendOpenRequest{URL: "http://example.test/live/1.ts", LiveStream: true},
			want: "yes",
		},
		{
			name: "finite VOD open",
			req:  player.BackendOpenRequest{URL: "http://example.test/movie.mp4"},
			want: "no",
		},
		{
			name: "finite HLS VOD open",
			req:  player.BackendOpenRequest{URL: "http://example.test/vod/index.m3u8"},
			want: "no",
		},
		{
			name: "local file open",
			req:  player.BackendOpenRequest{URL: "/media/movie.mkv"},
			want: "no",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			values := optionValues(t, mediaOptions(tc.req))
			if got := values["cache-pause-initial"]; got != tc.want {
				t.Fatalf("cache-pause-initial = %q, want %q", got, tc.want)
			}
			// The existing live buffer budget must survive the new option.
			if _, ok := values["cache-secs"]; !ok {
				t.Fatal("media plan lost cache-secs")
			}
			if _, ok := values["demuxer-readahead-secs"]; !ok {
				t.Fatal("media plan lost demuxer-readahead-secs")
			}
			if _, ok := values["demuxer-max-bytes"]; !ok {
				t.Fatal("media plan lost demuxer-max-bytes")
			}
		})
	}
}

// TestMediaOptionsLiveToVODReuseResetsCachePauseInitial covers a warm surface:
// the options of two consecutive opens on the same backend must leave a VOD
// load with "no", never the previous live load's "yes".
func TestMediaOptionsLiveToVODReuseResetsCachePauseInitial(t *testing.T) {
	live := optionValues(t, mediaOptions(player.BackendOpenRequest{
		URL: "http://example.test/live/index.m3u8", LiveStream: true,
	}))
	if got := live["cache-pause-initial"]; got != "yes" {
		t.Fatalf("live open cache-pause-initial = %q, want yes", got)
	}
	vod := optionValues(t, mediaOptions(player.BackendOpenRequest{
		URL: "http://example.test/vod/movie.mp4", LiveStream: false,
	}))
	if got := vod["cache-pause-initial"]; got != "no" {
		t.Fatalf("VOD open after live on a reused backend = %q, want an explicit no", got)
	}
}
