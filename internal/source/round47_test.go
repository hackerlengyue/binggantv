package source

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"testing"

	"kankan/internal/testmedia"
)

func TestRound47SameOriginProxyRecoversFromTruncatedGzipHLS(t *testing.T) {
	ffmpeg, _ := exec.LookPath("ffmpeg")
	ffprobe, _ := exec.LookPath("ffprobe")
	segment := []byte("demo-b")
	if ffmpeg != "" && ffprobe != "" {
		segment = testmedia.MakeSegment(t, ffmpeg, "mpegts")
	}
	origin, ranges := testmedia.GzipHLSOrigin(t, segment)
	opts := SameOriginProxyOptions{
		Headers: map[string]string{"Accept-Encoding": "gzip", "X-Demo": "sample-header"}, DisableSystemProxy: true,
	}
	localURL, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), origin.URL+"/demo-long", opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	testmedia.CheckGzipHLS(t, origin.Client(), localURL, "/p/", segment)
	if got := ranges("/demo-long"); !slices.Equal(got, []string{"bytes=0-", ""}) {
		t.Fatalf("playlist Range requests = %q", got)
	}
	t.Run("FFmpeg and FFprobe", func(t *testing.T) {
		if ffmpeg == "" || ffprobe == "" {
			t.Skip("FFmpeg and FFprobe are required")
		}
		testmedia.CheckHLSWithFFTools(t, ffmpeg, ffprobe, localURL)
	})

	target := origin.URL + "/demo-long.bin"
	binary, stopBinary, err := StartSameOriginHTTPProxyWithOptions(t.Context(), target, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stopBinary)
	testmedia.CheckEncodedPassthrough(t, origin.Client(), target, binary, opts.Headers)
	if got := ranges("/demo-long.bin"); !slices.Equal(got, []string{"bytes=0-", "bytes=0-", ""}) {
		t.Fatalf("binary Range requests = %q", got)
	}
}

func TestRound47SourceFetchersDecodeExplicitGzip(t *testing.T) {
	const stream = "http://127.0.0.1/demo-a"
	payloads := map[string][]byte{
		"/demo-a.m3u":     testmedia.GzipPayload(t, []byte("#EXTM3U\n#EXTINF:-1,demo-a\n"+stream+"\n"), 0, ""),
		"/player_api.php": testmedia.GzipPayload(t, []byte(`{"epg_listings":[{"id":"demo-a"}]}`), 0, ""),
		"/portal.php":     testmedia.GzipPayload(t, []byte(`{"js":{"cmd":"ffmpeg `+stream+`"}}`), 0, ""),
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "gzip" {
			t.Errorf("Accept-Encoding = %q", r.Header.Get("Accept-Encoding"))
		}
		payload, ok := payloads[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(payload)
	}))
	t.Cleanup(origin.Close)
	headers := map[string]string{"Accept-Encoding": "gzip"}

	playlist, err := FetchRemote(t.Context(), origin.Client(), origin.URL+"/demo-a.m3u", headers)
	if err != nil || len(playlist.Channels) != 1 || playlist.Channels[0].URL() != stream {
		t.Fatalf("remote playlist = %+v, %v", playlist, err)
	}
	xtream := &XtreamClient{ServerURL: origin.URL, Username: "demo-a", Password: "demo-b", Headers: headers, Client: origin.Client()}
	epg, err := xtream.FetchSimpleEPG(t.Context(), "1")
	if err != nil || len(epg) != 1 || epg[0].ID != "demo-a" {
		t.Fatalf("Xtream EPG = %+v, %v", epg, err)
	}
	stalker := &StalkerClient{PortalURL: origin.URL, Headers: headers, Client: origin.Client()}
	stalker.SeedSession(origin.URL+"/portal.php", "demo-a")
	if got, err := stalker.CreateLink(t.Context(), "demo-a"); err != nil || got != stream {
		t.Fatalf("Stalker link = %q, %v", got, err)
	}
}
