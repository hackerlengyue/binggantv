package source

import (
	"testing"

	"kankan/internal/testmedia"
)

func TestRound49SameOriginRelayRejectsInvalidGzipPlaylists(t *testing.T) {
	testmedia.CheckInvalidGzipPlaylists(t, func(t *testing.T, upstream string) string {
		localURL, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), upstream, SameOriginProxyOptions{
			DisableSystemProxy: true, Headers: map[string]string{"Accept-Encoding": "gzip"},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stop)
		return localURL
	})
}
