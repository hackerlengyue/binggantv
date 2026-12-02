package source

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"binggantv/internal/model"
)

func TestResolvePortalLogoURL(t *testing.T) {
	for _, tc := range []struct{ name, base, logo, want string }{
		{"absolute", "https://portal.example/c/", "https://img.example/a.png", "https://img.example/a.png"},
		{"relative", "https://portal.example/c/", "logos/a.png", "https://portal.example/c/logos/a.png"},
		{"relative no trailing slash", "https://portal.example/c", "logos/a.png", "https://portal.example/logos/a.png"},
		{"root relative", "https://portal.example/c/", "/logos/a.png", "https://portal.example/logos/a.png"},
		{"file", "https://portal.example/c/", "file:///etc/passwd", ""},
		{"windows", "https://portal.example/c/", `C:\logo.png`, ""},
		{"javascript", "https://portal.example/c/", "javascript:alert(1)", ""},
		{"control", "https://portal.example/c/", "logo\x01.png", ""},
		{"empty", "https://portal.example/c/", "", ""},
		{"non-http base", "file:///portal/", "logos/a.png", ""},
		{"empty base", "", "logos/a.png", ""},
		{"credentials stripped", "http://user:secret@portal.example/stalker_portal/c/",
			"/stalker_portal/misc/logos/320/1.png", "http://portal.example/stalker_portal/misc/logos/320/1.png"},
		{"credentials stripped relative", "http://user:secret@portal.example/c/",
			"logos/a.png", "http://portal.example/c/logos/a.png"},
		{"scheme-less portal", "portal.example/stalker_portal/c/",
			"/stalker_portal/misc/logos/320/1.png", "http://portal.example/stalker_portal/misc/logos/320/1.png"},
		{"scheme-less relative", "portal.example/stalker_portal/c/",
			"misc/logos/320/1.png", "http://portal.example/stalker_portal/c/misc/logos/320/1.png"},
		{"bare ipv6 portal", "2001:db8::1/panel/",
			"logos/1.png", "http://[2001:db8::1]/panel/logos/1.png"},
		{"bare ipv6 portal no trailing slash", "2001:db8::1/panel",
			"logos/1.png", "http://[2001:db8::1]/logos/1.png"},
		{"bracketed ipv6 portal", "http://[2001:db8::1]/panel/",
			"logos/1.png", "http://[2001:db8::1]/panel/logos/1.png"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolvePortalLogoURL(tc.base, tc.logo); got != tc.want {
				t.Errorf("resolvePortalLogoURL(%q, %q) = %q, want %q", tc.base, tc.logo, got, tc.want)
			}
		})
	}
}

func TestXtreamSanitizesStreamIcons(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/player_api.php" {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Query().Get("action") {
		case "":
			_, _ = io.WriteString(w, `{"user_info":{"auth":1,"status":"Active"},"server_info":{}}`)
		case "get_live_categories":
			_, _ = io.WriteString(w, `[{"category_id":"1","category_name":"News"}]`)
		case "get_live_streams":
			_, _ = io.WriteString(w, `[
				{"stream_id":1,"name":"Relative","category_id":"1","stream_icon":"logos/one.png"},
				{"stream_id":2,"name":"File","category_id":"1","stream_icon":"file:///etc/passwd"},
				{"stream_id":3,"name":"Script","category_id":"1","stream_icon":"javascript:alert(1)"},
				{"stream_id":4,"name":"Remote","category_id":"1","stream_icon":"https://img.example/ok.png"},
				{"stream_id":5,"name":"Backslash","category_id":"1","stream_icon":"C:\\logo.png"}
			]`)
		}
	}))
	defer srv.Close()

	xc := &XtreamClient{ServerURL: srv.URL, Username: "u", Password: "p", Client: srv.Client()}
	res, err := xc.FetchLive(context.Background())
	if err != nil {
		t.Fatalf("FetchLive: %v", err)
	}
	if len(res.Channels) != 5 {
		t.Fatalf("channels = %d, want 5", len(res.Channels))
	}
	for i, want := range []string{srv.URL + "/logos/one.png", "", "", "https://img.example/ok.png", ""} {
		if got := res.Channels[i][model.KeyTvgLogo]; got != want {
			t.Errorf("channel %d logo = %q, want %q", i, got, want)
		}
	}
}

// TestXtreamResolvesRelativeLogosAgainstCatalogEndpoint covers a panel mounted
// under a subpath whose server_info.url names a separate media host: a relative
// stream_icon is relative to the endpoint that served the catalog
// (/panel/player_api.php), so it must keep both the portal host and /panel
// instead of resolving against the media base.
func TestXtreamResolvesRelativeLogosAgainstCatalogEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/panel/player_api.php" {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Query().Get("action") {
		case "":
			_, _ = io.WriteString(w, `{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":"media.example"}}`)
		case "get_live_categories":
			_, _ = io.WriteString(w, `[{"category_id":"1","category_name":"News"}]`)
		case "get_live_streams":
			_, _ = io.WriteString(w, `[
				{"stream_id":1,"name":"Relative","category_id":"1","stream_icon":"logos/one.png"},
				{"stream_id":2,"name":"Root","category_id":"1","stream_icon":"/icons/1.png"}
			]`)
		}
	}))
	defer srv.Close()

	xc := &XtreamClient{ServerURL: srv.URL + "/panel", Username: "u", Password: "p", Client: srv.Client()}
	res, err := xc.FetchLive(context.Background())
	if err != nil {
		t.Fatalf("FetchLive: %v", err)
	}
	want := []string{srv.URL + "/panel/logos/one.png", srv.URL + "/icons/1.png"}
	if len(res.Channels) != len(want) {
		t.Fatalf("channels = %d, want %d", len(res.Channels), len(want))
	}
	for i := range want {
		if got := res.Channels[i][model.KeyTvgLogo]; got != want[i] {
			t.Errorf("channel %d logo = %q, want %q", i, got, want[i])
		}
	}
}

func TestStalkerSanitizesLogos(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "handshake":
			_, _ = io.WriteString(w, `{"js":{"token":"tok"}}`)
		case "get_profile":
			_, _ = io.WriteString(w, `{"js":{"token":"tok"}}`)
		case "get_main_info", "get_genres":
			_, _ = io.WriteString(w, `{"js":[]}`)
		case "get_all_channels":
			_, _ = io.WriteString(w, `{"js":{"data":[
				{"id":"1","name":"Relative","cmd":"ffmpeg http://portal.local/1","logo":"logos/one.png"},
				{"id":"2","name":"File","cmd":"ffmpeg http://portal.local/2","logo":"file:///etc/passwd"},
				{"id":"3","name":"Script","cmd":"ffmpeg http://portal.local/3","logo":"javascript:alert(1)"},
				{"id":"4","name":"Remote","cmd":"ffmpeg http://portal.local/4","logo":"https://img.example/ok.png"}
			]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sc := &StalkerClient{PortalURL: srv.URL, MAC: "00:1A:79:11:22:33", Client: srv.Client()}
	res, err := sc.FetchLive(context.Background())
	if err != nil {
		t.Fatalf("FetchLive: %v", err)
	}
	if len(res.Channels) != 4 {
		t.Fatalf("channels = %d, want 4", len(res.Channels))
	}
	for i, want := range []string{srv.URL + "/logos/one.png", "", "", "https://img.example/ok.png"} {
		if got := res.Channels[i][model.KeyTvgLogo]; got != want {
			t.Errorf("channel %d logo = %q, want %q", i, got, want)
		}
	}
}

func TestBuildMergeResultStripsNonHTTPArtwork(t *testing.T) {
	primary := model.Channel{
		model.KeyName:    "One",
		model.KeyURL:     "https://example.com/one",
		model.KeyTvgLogo: "file:///etc/passwd",
	}
	primary.SetSubChannels([]model.Channel{
		{model.KeyURL: "https://example.com/one-alt", model.KeyTvgLogo: "/local/alt.png"},
		{model.KeyURL: "https://example.com/one-net", model.KeyTvgLogo: "https://img.example/alt.png"},
	})
	src := &model.Config{ID: "src", Channels: []model.Channel{
		primary,
		{model.KeyName: "Two", model.KeyURL: "https://example.com/two", model.KeyTvgLogo: `C:\logo.png`},
		{model.KeyName: "Three", model.KeyURL: "https://example.com/three", model.KeyTvgLogo: `\\nas\share\logo.png`},
		{model.KeyName: "Four", model.KeyURL: "https://example.com/four", model.KeyTvgLogo: "https://img.example/ok.png"},
		{model.KeyName: "Five", model.KeyURL: "https://example.com/five", model.KeyTvgLogo: "logos/rel.png"},
	}}
	res, err := BuildMergeResult([]*model.Config{src})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Channels) != 5 {
		t.Fatalf("merged channels = %d, want 5", len(res.Channels))
	}
	for i, want := range []string{"", "", "", "https://img.example/ok.png", ""} {
		if got := res.Channels[i][model.KeyTvgLogo]; got != want {
			t.Errorf("merged channel %d logo = %q, want %q", i, got, want)
		}
	}
	subs := res.Channels[0].SubChannels()
	if len(subs) != 2 || subs[0][model.KeyTvgLogo] != "" || subs[1][model.KeyTvgLogo] != "https://img.example/alt.png" {
		t.Fatalf("merged alternate artwork = %+v", subs)
	}
	if src.Channels[0][model.KeyTvgLogo] != "file:///etc/passwd" {
		t.Fatalf("merge mutated its input: %+v", src.Channels[0])
	}
}

func TestAddBatchChannelsStripsNonHTTPArtworkForRemoteConfig(t *testing.T) {
	const snippet = "#EXTM3U\n" +
		"#EXTINF:-1 tvg-logo=\"https://img.example/main.png\",Main\nhttps://example.com/main\n" +
		"#EXTINF:-1 x-kankan-route=\"1\" tvg-logo=\"file:///etc/passwd\",Main Alt\nhttps://example.com/alt\n" +
		"#EXTINF:-1 tvg-logo=\"/media/logo.png\",Local\nhttps://example.com/local\n"
	for _, tc := range []struct {
		name     string
		cfgType  model.ConfigType
		wantMain string
		wantSub  string
		wantLoc  string
	}{
		{"remote", model.ConfigTypeRemote, "https://img.example/main.png", "", ""},
		{"local", model.ConfigTypeLocal, "https://img.example/main.png", "file:///etc/passwd", "/media/logo.png"},
		{"blank", model.ConfigTypeBlank, "https://img.example/main.png", "file:///etc/passwd", "/media/logo.png"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &model.Config{ID: tc.name, Type: tc.cfgType}
			count, err := AddBatchChannels(cfg, snippet)
			if err != nil || count != 2 || len(cfg.Channels) != 2 {
				t.Fatalf("AddBatchChannels = %d, %v, channels %d", count, err, len(cfg.Channels))
			}
			if got := cfg.Channels[0][model.KeyTvgLogo]; got != tc.wantMain {
				t.Errorf("primary logo = %q, want %q", got, tc.wantMain)
			}
			subs := cfg.Channels[0].SubChannels()
			if len(subs) != 1 || subs[0][model.KeyTvgLogo] != tc.wantSub {
				t.Fatalf("alternate artwork = %+v, want %q", subs, tc.wantSub)
			}
			if got := cfg.Channels[1][model.KeyTvgLogo]; got != tc.wantLoc {
				t.Errorf("second logo = %q, want %q", got, tc.wantLoc)
			}
		})
	}
}
