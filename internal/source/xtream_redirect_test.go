package source

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func TestXtreamCatalogsResolveRelativeArtworkAfterAPIRedirect(t *testing.T) {
	const (
		user = "aliceSecretUser"
		pass = "bobSecretPass"
	)

	servedAssets := map[string]string{
		"/v2/catalog/images/logo.png":    "PNG-LOGO",
		"/v2/catalog/posters/movie.jpg":  "JPG-MOVIE",
		"/v2/catalog/covers/series.jpg":  "JPG-SERIES",
		"/v2/catalog/covers/season1.jpg": "JPG-SEASON",
		"/v2/catalog/backdrops/ep.jpg":   "JPG-EP",
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, ok := servedAssets[r.URL.Path]; ok {
			_, _ = io.WriteString(w, body)
			return
		}
		// Redirect the configured root /player_api.php to /v2/catalog/player_api.php,
		// preserving the query credentials just like a real portal migration redirect.
		if r.URL.Path == "/player_api.php" {
			target := "/v2/catalog/player_api.php"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		if r.URL.Path != "/v2/catalog/player_api.php" {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Query().Get("action") {
		case "":
			_, _ = io.WriteString(w, `{"user_info":{"auth":1,"status":"Active","allowed_output_formats":["ts"]},"server_info":{"url":"media.example.com","port":"80","server_protocol":"http"}}`)
		case "get_live_categories":
			_, _ = io.WriteString(w, `[{"category_id":"1","category_name":"News"}]`)
		case "get_live_streams":
			_, _ = io.WriteString(w, `[
				{"stream_id":101,"name":"Live One","category_id":"1","stream_icon":"images/logo.png"},
				{"stream_id":102,"name":"Bad Scheme","category_id":"1","stream_icon":"javascript:alert(1)"},
				{"stream_id":103,"name":"Query Ref","category_id":"1","stream_icon":"?v=1"}
			]`)
		case "get_vod_categories":
			_, _ = io.WriteString(w, `[{"category_id":"10","category_name":"Movies"}]`)
		case "get_vod_streams":
			_, _ = io.WriteString(w, `[
				{"stream_id":201,"name":"Movie One","category_id":"10","container_extension":"mp4","stream_icon":"posters/movie.jpg"},
				{"stream_id":202,"name":"Movie Bad","category_id":"10","container_extension":"mp4","stream_icon":"file:///etc/passwd"}
			]`)
		case "get_series_categories":
			_, _ = io.WriteString(w, `[{"category_id":"20","category_name":"Drama"}]`)
		case "get_series":
			_, _ = io.WriteString(w, `[
				{"series_id":301,"name":"Show One","category_id":"20","cover":"covers/series.jpg"},
				{"series_id":302,"name":"Show Bad","category_id":"20","cover":"data:image/png;base64,AA=="}
			]`)
		case "get_series_info":
			_, _ = io.WriteString(w, `{
				"info":{"name":"Show One","cover":"covers/series.jpg"},
				"seasons":[{"season_number":1,"name":"Season 1","cover":"covers/season1.jpg"}],
				"episodes":{
					"1":[{"id":"401","episode_num":1,"title":"Pilot","container_extension":"mp4","info":{"movie_image":"backdrops/ep.jpg"}}]
				}
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	xc := &XtreamClient{
		ServerURL: srv.URL,
		Username:  user,
		Password:  pass,
		Client:    srv.Client(),
	}

	assertSafeResolved := func(t *testing.T, label, got, wantPath string) {
		t.Helper()
		want := srv.URL + wantPath
		if got != want {
			t.Fatalf("%s = %q, want %q", label, got, want)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("%s invalid URL %q: %v", label, got, err)
		}
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
			strings.Contains(got, user) || strings.Contains(got, pass) {
			t.Fatalf("%s leaked credentials/query/fragment: %q", label, got)
		}
		resp, err := srv.Client().Get(got)
		if err != nil {
			t.Fatalf("%s GET %q failed: %v", label, got, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s GET %q status = %d, want 200", label, got, resp.StatusCode)
		}
	}

	liveRes, err := xc.FetchLive(t.Context())
	if err != nil {
		t.Fatalf("FetchLive: %v", err)
	}
	if len(liveRes.Channels) != 3 {
		t.Fatalf("live channel count = %d, want 3", len(liveRes.Channels))
	}
	assertSafeResolved(t, "live stream_icon", liveRes.Channels[0][model.KeyTvgLogo], "/v2/catalog/images/logo.png")
	if got := liveRes.Channels[1][model.KeyTvgLogo]; got != "" {
		t.Fatalf("javascript: stream_icon must be dropped, got %q", got)
	}
	if got := liveRes.Channels[2][model.KeyTvgLogo]; strings.Contains(got, user) || strings.Contains(got, pass) || got != srv.URL+"/v2/catalog/player_api.php?v=1" {
		t.Fatalf("query-only stream_icon leaked credentials or resolved wrongly: %q", got)
	}

	vodRes, err := xc.FetchVOD(t.Context())
	if err != nil {
		t.Fatalf("FetchVOD: %v", err)
	}
	if len(vodRes.Items) != 2 {
		t.Fatalf("vod item count = %d, want 2", len(vodRes.Items))
	}
	assertSafeResolved(t, "vod stream_icon", vodRes.Items[0][model.KeyTvgLogo], "/v2/catalog/posters/movie.jpg")
	if got := vodRes.Items[1][model.KeyTvgLogo]; got != "" {
		t.Fatalf("file:// vod stream_icon must be dropped, got %q", got)
	}

	seriesRes, err := xc.FetchSeries(t.Context())
	if err != nil {
		t.Fatalf("FetchSeries: %v", err)
	}
	if len(seriesRes.Items) != 2 {
		t.Fatalf("series item count = %d, want 2", len(seriesRes.Items))
	}
	assertSafeResolved(t, "series cover", seriesRes.Items[0].Cover, "/v2/catalog/covers/series.jpg")
	if got := seriesRes.Items[1].Cover; got != "" {
		t.Fatalf("data: series cover must be dropped, got %q", got)
	}

	infoRes, err := xc.FetchSeriesInfo(t.Context(), "301")
	if err != nil {
		t.Fatalf("FetchSeriesInfo: %v", err)
	}
	assertSafeResolved(t, "series_info cover", infoRes.Series.Cover, "/v2/catalog/covers/series.jpg")
	if len(infoRes.Seasons) != 1 || len(infoRes.Seasons[0].Episodes) != 1 {
		t.Fatalf("unexpected series_info seasons/episodes: %+v", infoRes.Seasons)
	}
	assertSafeResolved(t, "season cover", infoRes.Seasons[0].Cover, "/v2/catalog/covers/season1.jpg")
	assertSafeResolved(t, "episode cover", infoRes.Seasons[0].Episodes[0].Cover, "/v2/catalog/backdrops/ep.jpg")
	assertSafeResolved(t, "episode channel logo", infoRes.Seasons[0].Episodes[0].Channel[model.KeyTvgLogo], "/v2/catalog/backdrops/ep.jpg")
}

func TestXtreamResponseLogoBaseSanitization(t *testing.T) {
	const fallback = "https://portal.example/player_api.php"

	if got := xtreamResponseLogoBase(nil, fallback); got != fallback {
		t.Fatalf("nil response = %q, want %q", got, fallback)
	}
	if got := xtreamResponseLogoBase(&http.Response{}, fallback); got != fallback {
		t.Fatalf("nil request = %q, want %q", got, fallback)
	}
	if got := xtreamResponseLogoBase(&http.Response{Request: &http.Request{}}, fallback); got != fallback {
		t.Fatalf("nil URL = %q, want %q", got, fallback)
	}

	redirectedURL, err := url.Parse("https://u:secret@cdn.example/v2/catalog/player_api.php?username=alice&password=pw#frag")
	if err != nil {
		t.Fatal(err)
	}
	got := xtreamResponseLogoBase(&http.Response{Request: &http.Request{URL: redirectedURL}}, fallback)
	if got != "https://cdn.example/v2/catalog/player_api.php" {
		t.Fatalf("sanitized redirected URL = %q", got)
	}
	// Verify original resp.Request.URL was not mutated.
	if redirectedURL.User == nil || redirectedURL.RawQuery == "" || redirectedURL.Fragment == "" {
		t.Fatalf("xtreamResponseLogoBase mutated resp.Request.URL: %q", redirectedURL.String())
	}

	dirURL, _ := url.Parse("https://cdn.example/v2/catalog/?username=alice&password=pw")
	dirBase := xtreamResponseLogoBase(&http.Response{Request: &http.Request{URL: dirURL}}, fallback)
	if dirBase != "https://cdn.example/v2/catalog/" {
		t.Fatalf("trailing-slash directory base = %q", dirBase)
	}
	if resolved := resolvePortalLogoURL(dirBase, "images/logo.png"); resolved != "https://cdn.example/v2/catalog/images/logo.png" {
		t.Fatalf("resolved from trailing-slash dir = %q", resolved)
	}

	cases := []struct {
		name    string
		rawResp string
		rel     string
		want    string
	}{
		{
			name:    "consecutive slashes with script",
			rawResp: "https://cdn.example/v2/catalog//player_api.php?username=alice&password=pw",
			rel:     "images/logo.png",
			want:    "https://cdn.example/v2/catalog//images/logo.png",
		},
		{
			name:    "consecutive trailing slashes directory",
			rawResp: "https://cdn.example/v2/catalog//?username=alice&password=pw#frag",
			rel:     "images/logo.png",
			want:    "https://cdn.example/v2/catalog//images/logo.png",
		},
		{
			name:    "standard subpath script",
			rawResp: "https://cdn.example/v2/catalog/player_api.php?action=get_live_streams",
			rel:     "images/logo.png",
			want:    "https://cdn.example/v2/catalog/images/logo.png",
		},
		{
			name:    "root slash",
			rawResp: "https://cdn.example/?action=get_live_streams",
			rel:     "images/logo.png",
			want:    "https://cdn.example/images/logo.png",
		},
		{
			name:    "escaped slash with consecutive trailing slashes",
			rawResp: "https://cdn.example/v2/a%2Fb//?username=alice&password=pw",
			rel:     "images/logo.png",
			want:    "https://cdn.example/v2/a%2Fb//images/logo.png",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.rawResp)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", tc.rawResp, err)
			}
			base := xtreamResponseLogoBase(&http.Response{Request: &http.Request{URL: u}}, fallback)
			if got := resolvePortalLogoURL(base, tc.rel); got != tc.want {
				t.Fatalf("resolvePortalLogoURL(%q, %q) = %q, want %q", base, tc.rel, got, tc.want)
			}
		})
	}

	fileURL, _ := url.Parse("file:///etc/passwd")
	if got := xtreamResponseLogoBase(&http.Response{Request: &http.Request{URL: fileURL}}, fallback); got != fallback {
		t.Fatalf("non-HTTP scheme = %q, want fallback %q", got, fallback)
	}
}

func TestXtreamRedirectConsecutiveSlashCatalogResolvesRelativeArtwork(t *testing.T) {
	for _, redirectPath := range []string{"/v2/catalog//", "/v2/catalog//player_api.php"} {
		t.Run(redirectPath, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/catalog//images/logo.png" {
					_, _ = io.WriteString(w, "PNG-DOUBLE-SLASH")
					return
				}
				if r.URL.Path == "/player_api.php" {
					target := redirectPath
					if r.URL.RawQuery != "" {
						target += "?" + r.URL.RawQuery
					}
					// Write Location directly because http.Redirect runs path.Clean and collapses "//".
					w.Header().Set("Location", target)
					w.WriteHeader(http.StatusFound)
					return
				}
				if r.URL.Path != redirectPath {
					http.NotFound(w, r)
					return
				}
				switch r.URL.Query().Get("action") {
				case "":
					_, _ = io.WriteString(w, `{"user_info":{"auth":1,"status":"Active","allowed_output_formats":["ts"]},"server_info":{"url":"media.example.com","port":"80","server_protocol":"http"}}`)
				case "get_live_categories":
					_, _ = io.WriteString(w, `[{"category_id":"1","category_name":"News"}]`)
				case "get_live_streams":
					_, _ = io.WriteString(w, `[{"stream_id":101,"name":"Live One","category_id":"1","stream_icon":"images/logo.png"}]`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			xc := &XtreamClient{
				ServerURL: srv.URL,
				Username:  "alice",
				Password:  "secret",
				Client:    srv.Client(),
			}
			res, err := xc.FetchLive(t.Context())
			if err != nil {
				t.Fatalf("FetchLive: %v", err)
			}
			if len(res.Channels) != 1 {
				t.Fatalf("channel count = %d, want 1", len(res.Channels))
			}
			want := srv.URL + "/v2/catalog//images/logo.png"
			got := res.Channels[0][model.KeyTvgLogo]
			if got != want {
				t.Fatalf("stream_icon = %q, want %q", got, want)
			}
			resp, err := srv.Client().Get(got)
			if err != nil {
				t.Fatalf("GET %q: %v", got, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %q status = %d, want 200", got, resp.StatusCode)
			}
		})
	}
}
