package scan

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"kankan/internal/testmedia"
)

func TestRound42HTTPProbeRejectsHTMLAfterComments(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if retry && r.Header.Get("Range") != "" {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				// A misleading media declaration would otherwise be accepted.
				w.Header().Set("Content-Type", "video/mp2t")
				fmt.Fprint(w, " \xef\xbb\xbf <!--demo-a--><!--"+strings.Repeat("x", 700)+"--><!DOCTYPE html><html>demo-b</html>")
			}))
			defer origin.Close()
			meta, err := HTTPProbe(t.Context(), origin.Client(), origin.URL+"/demo-a.php", "", nil)
			if !errors.Is(err, errUnsupportedContent) || meta.StatusCode != http.StatusOK {
				t.Fatalf("HTTPProbe = %+v, %v, want HTTP 200 with unsupported content", meta, err)
			}
		})
	}
}

func TestRound42FFprobeScansScriptHLSSegments(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("FFmpeg required")
	}
	ffprobe, err := locateFFprobe("")
	if err != nil {
		t.Skip("FFprobe required")
	}
	testmedia.RunScriptHLS(t, ffmpeg, func(t *testing.T, f *testmedia.ScriptHLS) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		u, err := url.Parse(f.URL)
		if err != nil {
			t.Fatal(err)
		}
		meta, err := probeMediaWithProxyOpts(ctx, ffprobe, u, "", f.Headers, f.ProxyURL, true, false)
		if err != nil || meta.Codec != "mpeg2video" || meta.Width != testmedia.Width || meta.Height != testmedia.Height {
			t.Fatalf("FFprobe scan returned %+v, %v", meta, err)
		}
	})
}
