package player

import (
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"kankan/internal/source"
	"kankan/internal/testmedia"
)

func TestRound48HeaderOnlyGzipInMediaProbeAndRelays(t *testing.T) {
	segment := []byte("demo-b")
	origin, ranges := testmedia.GzipHLSOrigin(t, segment)
	const path = "/demo-header"
	opts := StreamOptions{
		URL: origin.URL + path, Timeout: 3 * time.Second, DisableSystemProxy: true,
		Headers: map[string]string{"Accept-Encoding": "gzip", "X-Demo": "sample-header"},
	}
	if probe := probeHTTPMedia(t.Context(), opts); !probe.isPlaylist || !probe.finite || probe.rejectedRange {
		t.Fatalf("media probe = %+v, want finite HLS", probe)
	}

	relay := NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	session, err := relay.StartHTTPProxySession(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Stop)
	testmedia.CheckGzipHLS(t, origin.Client(), session.LocalURL, "/proxy/", segment)

	localURL, stop, err := source.StartSameOriginHTTPProxyWithOptions(t.Context(), opts.URL, source.SameOriginProxyOptions{
		Headers: opts.Headers, DisableSystemProxy: opts.DisableSystemProxy,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	testmedia.CheckGzipHLS(t, origin.Client(), localURL, "/p/", segment)

	want := []string{"bytes=0-511", "", "bytes=0-", "", "bytes=0-", ""}
	if got := ranges(path); !slices.Equal(got, want) {
		t.Fatalf("probe and relay ranges = %q, want %q", got, want)
	}
}

func TestRound48HLSPreselectionReadsFullGzipMaster(t *testing.T) {
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=180000,RESOLUTION=320x180\ndemo-a.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=1200000,RESOLUTION=1280x720\ndemo-b.m3u8\n"
	full := testmedia.StoredGzipPayload(t, []byte(master))
	headers := map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=0-9"}
	origin, ranges := testmedia.GzipPartialProbeOrigin(t, full, full[:10])
	res, err := ResolveHLSPreselect(t.Context(), origin.Client(), origin.URL+"/demo-master", DPILow, headers, "")
	if err != nil || res == nil || res.URL != origin.URL+"/demo-a.m3u8" || res.VariantCount != 2 {
		t.Fatalf("preselection = %+v, %v", res, err)
	}
	if got := ranges(); !slices.Equal(got, []string{""}) {
		t.Fatalf("preselection ranges = %q", got)
	}

	truncated, truncatedRanges := testmedia.GzipPartialProbeOrigin(t, full[:10], nil)
	res, err = ResolveHLSPreselect(t.Context(), truncated.Client(), truncated.URL+"/demo-master", DPILow, headers, "")
	if res != nil || !errors.Is(err, io.ErrUnexpectedEOF) || !slices.Equal(truncatedRanges(), []string{""}) {
		t.Fatalf("truncated full master = %+v, %v, ranges=%q", res, err, truncatedRanges())
	}
}

func TestRound48RelaysKeepTruncatedGzipRangeForNonHLS(t *testing.T) {
	full := testmedia.StoredGzipPayload(t, []byte("<html>demo-a</html>"))
	origin, ranges := testmedia.GzipPartialProbeOrigin(t, full, full[:10])
	opts := StreamOptions{
		URL: origin.URL + "/demo-a", Timeout: 3 * time.Second, DisableSystemProxy: true,
		Headers: map[string]string{"Accept-Encoding": "gzip"},
	}
	relay := NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	session, err := relay.StartHTTPProxySession(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Stop)
	testmedia.CheckEncodedPassthrough(t, origin.Client(), opts.URL, session.LocalURL, opts.Headers)

	localURL, stop, err := source.StartSameOriginHTTPProxyWithOptions(t.Context(), opts.URL, source.SameOriginProxyOptions{
		Headers: opts.Headers, DisableSystemProxy: opts.DisableSystemProxy,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	testmedia.CheckEncodedPassthrough(t, origin.Client(), opts.URL, localURL, opts.Headers)

	want := []string{"bytes=0-", "bytes=0-", "", "bytes=0-", "bytes=0-", ""}
	if got := ranges(); !slices.Equal(got, want) {
		t.Fatalf("relay ranges = %q, want %q", got, want)
	}
}
