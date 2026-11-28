package player

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"kankan/internal/model"
)

func TestRound38RelayRewritesOnlyCompleteHLSManifests(t *testing.T) {
	const manifest = "#EXTM3U\n#EXT-X-TARGETDURATION:5\n#EXTINF:5,\ndemo-a.ts\n#EXTINF:5,\ndemo-b.ts\n#EXT-X-ENDLIST\n"
	const binary = "0123456789abcdefghijklmnopqrstuv"
	const rangeRequest = "bytes=0-15"
	for _, tc := range []struct {
		name, path, contentType, body string
		ranges                        []string
		forcePartial                  bool
		status                        int
	}{
		{"known HLS", "/demo-a.m3u8", "application/octet-stream", manifest, []string{""}, false, http.StatusOK},
		{"sniffed HLS", "/demo-a", "application/octet-stream", manifest, []string{rangeRequest, ""}, false, http.StatusOK},
		{"advertised HLS", "/demo-a", "application/vnd.apple.mpegurl", manifest, []string{rangeRequest, ""}, false, http.StatusOK},
		{"unsolicited partial HLS", "/demo-a.m3u8", "application/vnd.apple.mpegurl", manifest, []string{""}, true, http.StatusBadGateway},
		{"partial after retry", "/demo-a", "application/octet-stream", manifest, []string{rangeRequest, ""}, true, http.StatusBadGateway},
		{"binary media", "/demo-a.mp4", "video/mp4", binary, []string{rangeRequest}, false, http.StatusPartialContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranges := make(chan string, 4)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path {
					t.Errorf("upstream path = %s, want %s", r.URL.Path, tc.path)
				}
				ranges <- r.Header.Get("Range")
				w.Header().Set("Content-Type", tc.contentType)
				if tc.forcePartial {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-15/%d", len(tc.body)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, tc.body[:16])
					return
				}
				http.ServeContent(w, r, tc.path, time.Time{}, strings.NewReader(tc.body))
			}))
			defer origin.Close()
			target := origin.URL + tc.path
			relay := NewRelayServer(false)
			sess := &Session{ID: "demo-a", client: origin.Client(), origOrigin: canonicalOrigin(target)}
			relay.sessions[sess.ID] = sess
			token := sess.registerAllowedURL(target)
			req := httptest.NewRequest(http.MethodGet, "/proxy/demo-a/stream.m3u8?t="+token, nil)
			req.Header.Set("Range", rangeRequest)
			w := httptest.NewRecorder()
			relay.handleProxy(w, req)
			var upstream []string
			for len(ranges) > 0 {
				upstream = append(upstream, <-ranges)
			}
			if w.Code != tc.status || !slices.Equal(upstream, tc.ranges) {
				t.Fatalf("HTTP %d, ranges %q, want HTTP %d and %q", w.Code, upstream, tc.status, tc.ranges)
			}
			switch w.Code {
			case http.StatusOK:
				if w.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) ||
					w.Header().Get("Content-Range") != "" || !strings.Contains(w.Body.String(), "#EXT-X-ENDLIST") {
					t.Fatalf("incomplete rewritten playlist: %v\n%s", w.Header(), w.Body)
				}
				var segments []string
				for _, line := range strings.Split(w.Body.String(), "\n") {
					if line == "" || strings.HasPrefix(line, "#") {
						continue
					}
					u, err := url.Parse(line)
					if err != nil || u.Path != "/proxy/demo-a/seg.ts" {
						t.Fatalf("unrewritten segment URI %q: %v", line, err)
					}
					upstream, ok := sess.lookupAllowedURL(u.Query().Get("t"))
					if !ok {
						t.Fatalf("rewritten segment has no relay token: %s", u)
					}
					segments = append(segments, upstream)
				}
				if !slices.Equal(segments, []string{origin.URL + "/demo-a.ts", origin.URL + "/demo-b.ts"}) {
					t.Fatalf("rewritten segments = %v", segments)
				}
			case http.StatusPartialContent:
				if w.Body.String() != binary[:16] || w.Header().Get("Content-Length") != "16" ||
					w.Header().Get("Content-Range") != fmt.Sprintf("bytes 0-15/%d", len(binary)) {
					t.Fatalf("binary range was changed: %v\n%s", w.Header(), w.Body)
				}
			}
		})
	}
}

func TestRound38CatchupURLKeepsQueryBeforeFragment(t *testing.T) {
	requests := make(chan *url.URL, 1)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL
		w.WriteHeader(http.StatusNoContent)
	}))
	defer origin.Close()
	start := time.Unix(1795860000, 0).UTC()
	end := start.Add(time.Hour)
	utc := strconv.FormatInt(start.Unix(), 10)
	playseek := start.Format("20060102150405") + "-" + end.Format("20060102150405")
	for _, tc := range []struct {
		name, path, mode, template, wantPath string
		params                               url.Values
	}{
		{"shift", "/demo-a.ts", "shift", "", "/demo-a.ts", url.Values{"utc": {utc}}},
		{"question-mark append", "/demo-a.ts", "append", "?utc={utc}", "/demo-a.ts", url.Values{"utc": {utc}}},
		{"ampersand append", "/demo-a.ts", "append", "&utc={utc}", "/demo-a.ts", url.Values{"utc": {utc}}},
		{"path append", "/demo-a.ts", "append", "/demo-b?utc={utc}", "/demo-a.ts/demo-b", url.Values{"utc": {utc}}},
		{"path append with fragment override", "/demo-a.ts", "append", "/demo-b?utc={utc}#demo-d", "/demo-a.ts/demo-b", url.Values{"utc": {utc}}},
		{"query append with fragment override", "/demo-a.ts", "append", "?utc={utc}#demo-d", "/demo-a.ts", url.Values{"utc": {utc}}},
		{"PLTV", "/PLTV/demo-a.ts", "", "", "/TVOD/demo-a.ts", url.Values{"playseek": {playseek}}},
		{"flussonic", "/demo-a.ts", "flussonic", "", "/demo-a.ts", url.Values{"utc": {utc}, "duration": {"3600"}}},
		{"flussonic index", "/demo-a/index.m3u8", "flussonic-hls", "", "/demo-a/timeshift_abs-" + utc + ".m3u8", nil},
		{"flussonic archive", "/demo-a/video.m3u8", "flussonic", "", "/demo-a/archive-" + utc + "-3600.m3u8", nil},
	} {
		for _, withQuery := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/query=%t", tc.name, withQuery), func(t *testing.T) {
				base := origin.URL + tc.path
				fragment := "demo-c?ignored=1"
				want := make(url.Values)
				maps.Copy(want, tc.params)
				if withQuery {
					base += "?demo-b=1"
					fragment = "demo-c"
					want.Set("demo-b", "1")
				}
				ch := model.Channel{model.KeyURL: base + "#" + fragment}
				raw, ok := BuildCatchupURL(ch, tc.mode, tc.template, start, end, true)
				if !ok {
					t.Fatalf("failed to build catchup URL for %s", ch.URL())
				}
				if strings.HasSuffix(tc.template, "#demo-d") {
					fragment = "demo-d"
				}
				if !strings.HasSuffix(raw, "#"+fragment) {
					t.Fatalf("catchup URL %s lost fragment %q", raw, fragment)
				}
				resp, err := origin.Client().Get(raw)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				got := <-requests
				if resp.StatusCode != http.StatusNoContent || got.Path != tc.wantPath || got.Fragment != "" {
					t.Fatalf("origin received %s with status %d, want path %s", got, resp.StatusCode, tc.wantPath)
				}
				query := got.Query()
				if tc.mode == "shift" {
					if lutc, err := strconv.ParseInt(query.Get("lutc"), 10, 64); err != nil || lutc <= 0 {
						t.Fatalf("origin received invalid lutc: %s", got)
					}
					query.Del("lutc")
				}
				if !maps.EqualFunc(query, want, slices.Equal[[]string]) {
					t.Errorf("origin received query %v, want %v", query, want)
				}
			})
		}
	}
}
