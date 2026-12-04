package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/egoist/mygo/netproxy"

	"binggantv/internal/model"
)

func TestDetectURLAndParseCustomHeaders(t *testing.T) {
	if d := DetectURL("http://panel.example:8080/get.php?username=alice&password=secret&type=m3u_plus"); d.Kind != URLKindXtreamList || d.Username != "alice" || d.Password != "secret" {
		t.Fatalf("expected xtream playlist detection, got %+v", d)
	}
	if d := DetectURL("http://panel.example:8080/live/bob/pw123/42.ts"); d.Kind != URLKindXtreamChannel || d.Username != "bob" {
		t.Fatalf("expected xtream channel detection, got %+v", d)
	}
	if d := DetectURL("rtsp://192.168.1.2/live/ch1"); d.Kind != URLKindSingleChannel {
		t.Fatalf("expected single channel for rtsp, got %+v", d)
	}
	if d := DetectURL("https://iptv.example.com/list.m3u"); d.Kind != URLKindRemote {
		t.Fatalf("expected remote subscription, got %+v", d)
	}

	hdrs := ParseCustomHeaders("X-Auth=a=b=c;Referer=https://example.com\nUser-Agent=MyPlayer/2.0")
	if hdrs["X-Auth"] != "a=b=c" || hdrs["Referer"] != "https://example.com" || hdrs["User-Agent"] != "MyPlayer/2.0" {
		t.Fatalf("unexpected parsed headers: %+v", hdrs)
	}
}

func TestFetchRemoteAndMerge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Custom") != "ok" {
			http.Error(w, "missing header", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1 group-title=\"央视\",CCTV-1\nhttp://a.example/1.m3u8\n#EXTINF:-1 group-title=\"卫视\",湖南卫视\nhttp://a.example/hn.m3u8\n")
	}))
	defer srv.Close()

	cfgA := &model.Config{
		ID:        "a",
		Title:     "源 A",
		Type:      model.ConfigTypeRemote,
		RemoteURL: srv.URL,
		Headers:   map[string]string{"X-Custom": "ok"},
	}
	if err := RefreshConfig(context.Background(), srv.Client(), cfgA, nil); err != nil {
		t.Fatalf("RefreshConfig remote failed: %v", err)
	}
	if cfgA.ChannelCount != 2 {
		t.Fatalf("expected 2 channels, got %d", cfgA.ChannelCount)
	}

	cfgB, err := ImportLocalBytes("源 B", []byte("央视,#genre#\ncctv-1,http://b.example/1.m3u8\nCCTV-5,http://b.example/5.m3u8\n"))
	if err != nil {
		t.Fatalf("ImportLocalBytes failed: %v", err)
	}
	cfgB.ID = "b"

	merged, err := NewMergeConfig("聚合源", []string{"a", "b"}, []*model.Config{cfgA, cfgB})
	if err != nil {
		t.Fatalf("NewMergeConfig failed: %v", err)
	}
	if merged.ChannelCount != 3 {
		t.Fatalf("expected 3 merged channels, got %d", merged.ChannelCount)
	}
	if merged.Channels[0].URL() != "http://a.example/1.m3u8" || merged.Channels[0].SubChannelCount() != 1 || merged.Channels[0].SubChannels()[0].URL() != "http://b.example/1.m3u8" {
		t.Fatalf("merged CCTV-1 alternate routes mismatch: %+v", merged.Channels[0])
	}
}

func TestBuildMergeResultOwnsRoutesAndDeduplicatesAlternates(t *testing.T) {
	primary := model.Channel{model.KeyName: "News", model.KeyURL: "https://tv.example/primary"}
	first := model.Channel{model.KeyName: "News", model.KeyURL: "https://tv.example/first"}
	second := model.Channel{model.KeyName: "News", model.KeyURL: "https://tv.example/second"}
	primary.SetSubChannels([]model.Channel{first, first, second})
	src := &model.Config{Channels: []model.Channel{primary, second}, Headers: map[string]string{"X-Source": "Guide"}}
	originalSubs := primary[model.KeySubChannels]
	result, err := BuildMergeResult([]*model.Config{src})
	if err != nil {
		t.Fatal(err)
	}
	merged := result.Channels[0]
	subs := merged.SubChannels()
	if len(subs) != 2 || subs[0].URL() != first.URL() || subs[1].URL() != second.URL() || subs[0][model.KeyHTTPHeader] != "X-Source: Guide" {
		t.Fatalf("unexpected alternate routes: %+v", subs)
	}
	merged[model.KeyName] = "Edited"
	merged.SetSubChannels(subs[:1])
	if primary.Name() != "News" || primary[model.KeySubChannels] != originalSubs || primary[model.KeyHTTPHeader] != "" || second[model.KeyHTTPHeader] != "" {
		t.Fatalf("merge modified its input: primary=%+v second=%+v", primary, second)
	}
}

func TestLANUploadServer(t *testing.T) {
	var uploadedTitle string
	var uploadedBody string

	srv, err := StartLANUploadServer("127.0.0.1:0", func(title string, raw []byte) error {
		uploadedTitle = title
		uploadedBody = string(raw)
		return nil
	})
	if err != nil {
		t.Fatalf("StartLANUploadServer: %v", err)
	}
	defer srv.Close()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("title", "手机传来的源")
	fw, _ := mw.CreateFormFile("file", "tv.m3u")
	_, _ = fw.Write([]byte("#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://example.com/1.m3u8\n"))
	_ = mw.Close()

	target := "http://" + srv.listener.Addr().String() + "/upload?token=" + srv.Token()
	resp, err := http.Post(target, mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatalf("POST /upload failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(b))
	}
	if uploadedTitle != "手机传来的源" || !strings.Contains(uploadedBody, "CCTV-1") {
		t.Fatalf("unexpected uploaded payload: title=%q body=%q", uploadedTitle, uploadedBody)
	}
}

func TestXtreamDirtyJSONAndEPG(t *testing.T) {
	titleB64 := base64.StdEncoding.EncodeToString([]byte("新闻联播"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/player_api.php" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("password") == "bad" {
			_, _ = io.WriteString(w, `{"user_info":{"auth":0,"status":"Expired"}}`)
			return
		}
		switch r.URL.Query().Get("action") {
		case "":
			_, _ = io.WriteString(w, `{"user_info":{"username":"u","auth":1,"status":"Active","exp_date":"1798761600","allowed_output_formats":["m3u8","ts"]},"server_info":{"url":"media.example.com","port":"8080","server_protocol":"http"}}`)
		case "get_live_categories":
			// Deliberately mix numeric category_id to verify lenient ojson parsing.
			_, _ = io.WriteString(w, `[{"category_id":10,"category_name":"体育"},{"category_id":"20","category_name":"新闻"}]`)
		case "get_live_streams":
			_, _ = io.WriteString(w, `[{"stream_id":101,"name":"CCTV-5","category_id":10,"epg_channel_id":"cctv5","stream_icon":"https://img/5.png","tv_archive":1},{"stream_id":"202","name":"CCTV-13","category_id":"20","direct_source":"http://direct.example/13.m3u8"}]`)
		case "get_simple_data_table":
			_, _ = io.WriteString(w, `{"epg_listings":[{"id":"1","title":"`+titleB64+`","start":"2026-11-27 19:00:00","end":"2026-11-27 19:30:00","start_timestamp":1795690800,"stop_timestamp":1795692600}]}`)
		}
	}))
	defer srv.Close()

	xc := &XtreamClient{ServerURL: srv.URL, Username: "u", Password: "p", Client: srv.Client()}
	res, err := xc.FetchLive(context.Background())
	if err != nil {
		t.Fatalf("Xtream FetchLive failed: %v", err)
	}
	if len(res.Channels) != 2 {
		t.Fatalf("expected 2 xtream channels, got %d", len(res.Channels))
	}
	if res.Channels[0].URL() != "http://media.example.com:8080/live/u/p/101.ts" || res.Channels[0].Group() != "体育" || res.Channels[0][model.KeyCatchup] != "xtream" {
		t.Fatalf("unexpected xtream channel 0: %+v", res.Channels[0])
	}
	// APTV Ch. 4.6: epg_channel_id feeds tvg-id only; tvg-name stays the display name.
	if res.Channels[0][model.KeyTvgID] != "cctv5" || res.Channels[0][model.KeyTvgName] != "CCTV-5" {
		t.Fatalf("unexpected xtream EPG keys: %+v", res.Channels[0])
	}
	if res.Channels[1].URL() != "http://direct.example/13.m3u8" {
		t.Fatalf("direct_source should take priority: %+v", res.Channels[1])
	}
	if res.ExpDate != "2027-01-01" {
		t.Fatalf("unexpected expDate: %q", res.ExpDate)
	}

	epg, err := xc.FetchSimpleEPG(context.Background(), "101")
	if err != nil || len(epg) != 1 || epg[0].Title != "新闻联播" {
		t.Fatalf("unexpected xtream EPG: %+v err=%v", epg, err)
	}

	// Auth failure check.
	badXC := &XtreamClient{ServerURL: srv.URL, Username: "u", Password: "bad", Client: srv.Client()}
	_, err = badXC.FetchLive(context.Background())
	var se *model.SourceError
	if !errors.As(err, &se) || se.Kind != model.ErrKindAuth || se.Stage != "account" {
		t.Fatalf("expected stage=account auth error, got %v", err)
	}
}

func TestStalkerHandshakeChannelsAndCreateLink(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/server/load.php" {
			http.NotFound(w, r)
			return
		}
		if !strings.Contains(r.Header.Get("Cookie"), "mac=00%3A1A%3A79%3A11%3A22%3A33") {
			http.Error(w, "missing mac cookie", http.StatusForbidden)
			return
		}
		switch r.URL.Query().Get("action") {
		case "handshake":
			_, _ = io.WriteString(w, `{"js":{"token":"tok-mag250"}}`)
		case "get_profile":
			_, _ = io.WriteString(w, `{"js":{"id":"1"}}`)
		case "get_main_info":
			_, _ = io.WriteString(w, `{"js":{"phone":"2027-12-31"}}`)
		case "get_genres":
			_, _ = io.WriteString(w, `{"js":[{"id":"1","title":"电影"}]}`)
		case "get_all_channels":
			_, _ = io.WriteString(w, `{"js":{"data":[{"id":"9","name":"HBO HD","tv_genre_id":"1","xmltv_id":"hbo.us","cmd":"ffmpeg http://portal.local/ch/9","logo":"hbo.png"}]}}`)
		case "create_link":
			_, _ = io.WriteString(w, `{"js":{"cmd":"ffrt http://cdn.local/live/9.ts?token=xyz"}}`)
		}
	}))
	defer srv.Close()

	cfg := &model.Config{
		Title:     "Stalker 测试",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL + "/c",
		Password:  "00-1a-79-11-22-33",
	}
	if err := RefreshConfig(context.Background(), srv.Client(), cfg, nil); err != nil {
		t.Fatalf("Stalker RefreshConfig failed: %v", err)
	}
	if !cfg.NoPreview || cfg.ChannelCount != 1 || cfg.ExpDate != "2027-12-31" {
		t.Fatalf("unexpected stalker config: noPreview=%v count=%d exp=%q", cfg.NoPreview, cfg.ChannelCount, cfg.ExpDate)
	}
	if cfg.Channels[0].URL() != "http://portal.local/ch/9" || cfg.Channels[0].Group() != "电影" {
		t.Fatalf("unexpected stalker channel: %+v", cfg.Channels[0])
	}

	sc := &StalkerClient{PortalURL: srv.URL + "/c", MAC: "00:1A:79:11:22:33", Client: srv.Client()}
	resolved, err := sc.CreateLink(context.Background(), cfg.Channels[0][model.KeyStalkerCmd])
	if err != nil || resolved != "http://cdn.local/live/9.ts?token=xyz" {
		t.Fatalf("CreateLink mismatch: resolved=%q err=%v", resolved, err)
	}
}

func TestStalkerPaginationContinuesPastFilteredPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		var body string
		switch query.Get("action") {
		case "get_main_info", "get_genres":
			body = `{"js":[]}`
		case "get_all_channels":
			body = `{"js":{"total_items":6,"data":[]}}`
		case "get_ordered_list":
			var items string
			switch query.Get("p") {
			case "1":
				items = `[{"id":"1","cmd":"ffmpeg http://portal.example/1"},{"id":"2","cmd":"ffmpeg http://portal.example/2"}]`
			case "2":
				items = `[{"id":"3"},{"id":"4"}]`
			case "3":
				items = `[{"id":"2","cmd":"ffmpeg http://portal.example/2"},{"id":"5","cmd":"ffmpeg http://portal.example/5"}]`
			case "4":
				items = `[{"id":"6","cmd":"ffmpeg http://portal.example/6"}]`
			}
			if items != "" {
				body = `{"js":{"total_items":6,"max_page_items":2,"data":` + items + `}}`
			}
		}
		if body == "" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	client := &StalkerClient{PortalURL: srv.URL, MAC: "00:1A:79:11:22:33", Client: srv.Client()}
	client.SeedSession(srv.URL+"/server/load.php", "session")
	result, err := client.FetchLive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, ch := range result.Channels {
		ids = append(ids, ch[model.KeyStreamID])
	}
	if strings.Join(ids, ",") != "1,2,5,6" {
		t.Fatalf("channel IDs = %v, want [1 2 5 6]", ids)
	}
}

func TestStalkerPageIgnoresOutOfRangePagination(t *testing.T) {
	var stats stalkerPageStats
	body := `{"js":{"total_items":"9223372036854775808","max_page_items":10,"data":[]}}`
	if _, _, err := decodeStalkerChannelPage(strings.NewReader(body), "https://portal.example", "", nil, 0, 0, &stats); err != nil {
		t.Fatal(err)
	}
	if stats.totalItems != 0 || stats.maxPageItems != 10 {
		t.Fatalf("pagination metadata = %+v", stats)
	}
}

func TestDetectURLXtreamSubpathAndMergePerRouteHeaders(t *testing.T) {
	d1 := DetectURL("http://panel.example:8080/panel/get.php?username=alice&password=secret")
	if d1.Kind != URLKindXtreamList || d1.ServerURL != "http://panel.example:8080/panel" {
		t.Fatalf("expected Xtream subpath preserved, got %+v", d1)
	}
	d2 := DetectURL("https://panel.example/sub/app/live/bob/pw/42.ts")
	if d2.Kind != URLKindXtreamChannel || d2.ServerURL != "https://panel.example/sub/app" {
		t.Fatalf("expected Xtream live subpath preserved, got %+v", d2)
	}

	// Merge must preserve routes that share a URL when headers/proxies differ.
	cfgA := &model.Config{
		ID: "ma",
		Channels: []model.Channel{{
			model.KeyName:          "CCTV-1",
			model.KeyURL:           "http://same.example/1.m3u8",
			model.KeyHTTPUserAgent: "UA-A",
		}},
	}
	cfgB := &model.Config{
		ID: "mb",
		Channels: []model.Channel{{
			model.KeyName:          "CCTV-1",
			model.KeyURL:           "http://same.example/1.m3u8",
			model.KeyHTTPUserAgent: "UA-B",
			model.KeyHTTPProxy:     "127.0.0.1:7890",
		}},
	}
	res, err := BuildMergeResult([]*model.Config{cfgA, cfgB})
	if err != nil {
		t.Fatalf("BuildMergeResult: %v", err)
	}
	if len(res.Channels) != 1 || res.Channels[0].SubChannelCount() != 1 {
		t.Fatalf("expected distinct header route preserved in merge, got %+v", res.Channels)
	}
	if res.Channels[0].SubChannels()[0][model.KeyHTTPUserAgent] != "UA-B" {
		t.Fatalf("unexpected sub route UA: %+v", res.Channels[0].SubChannels()[0])
	}
}

func TestRefreshClearsRemovedMetadataAndStrictLimit(t *testing.T) {
	first := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if first {
			first = false
			_, _ = io.WriteString(w, "#EXTM3U url-tvg=\"https://epg.old/a.xml\" catchup=\"append\" catchup-source=\"?s=1\"\n#EXTINF:-1,CCTV-1\nhttp://a.example/1.m3u8\n")
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://a.example/1.m3u8\n")
	}))
	defer srv.Close()

	cfg := &model.Config{
		ID:        "meta-1",
		Type:      model.ConfigTypeRemote,
		RemoteURL: srv.URL,
		EPGURL:    "https://user-override.example/epg.xml",
	}
	if err := RefreshConfig(context.Background(), srv.Client(), cfg, nil); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	if len(cfg.URLTvgs) != 1 || cfg.Catchup != "append" {
		t.Fatalf("expected initial provider metadata, got urlTvgs=%v catchup=%q", cfg.URLTvgs, cfg.Catchup)
	}
	if err := RefreshConfig(context.Background(), srv.Client(), cfg, nil); err != nil {
		t.Fatalf("second refresh: %v", err)
	}
	if len(cfg.URLTvgs) != 0 || cfg.Catchup != "" || cfg.CatchupSource != "" {
		t.Fatalf("expected removed provider metadata cleared, got urlTvgs=%v catchup=%q source=%q", cfg.URLTvgs, cfg.Catchup, cfg.CatchupSource)
	}
	if cfg.EPGURL != "https://user-override.example/epg.xml" {
		t.Fatalf("user EPGURL override must be preserved, got %q", cfg.EPGURL)
	}

	// readLimitedStrict rejects oversize payloads instead of silently truncating.
	if _, err := readLimitedStrict(strings.NewReader("123456"), 5); !errors.Is(err, errPlaylistTooLarge) {
		t.Fatalf("expected errPlaylistTooLarge, got %v", err)
	}
}

func TestXtreamPanelSubpathStreamsAndLargeLANPaste(t *testing.T) {
	// 1. Xtream provider mounted under /panel returning host-only server_info.url must keep /panel in generated stream & catchup URLs.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/panel/player_api.php" {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Query().Get("action") {
		case "":
			_, _ = io.WriteString(w, `{"user_info":{"username":"u","auth":1,"status":"Active","allowed_output_formats":["m3u8"]},"server_info":{"url":"panel.example.com","port":"8080","server_protocol":"http"}}`)
		case "get_live_categories":
			_, _ = io.WriteString(w, `[{"category_id":"1","category_name":"News"}]`)
		case "get_live_streams":
			_, _ = io.WriteString(w, `[{"stream_id":77,"name":"Panel TV","category_id":"1","tv_archive":1}]`)
		}
	}))
	defer srv.Close()

	xc := &XtreamClient{ServerURL: srv.URL + "/panel", Username: "u", Password: "p", Client: srv.Client()}
	res, err := xc.FetchLive(context.Background())
	if err != nil {
		t.Fatalf("Xtream FetchLive under /panel: %v", err)
	}
	if len(res.Channels) != 1 || res.Channels[0].URL() != "http://panel.example.com:8080/panel/live/u/p/77.m3u8" {
		t.Fatalf("Xtream stream URL dropped /panel prefix: %+v", res.Channels)
	}
	if !strings.HasPrefix(res.Channels[0][model.KeyCatchupSource], "http://panel.example.com:8080/panel/streaming/timeshift.php") {
		t.Fatalf("Xtream catchup URL dropped /panel prefix: %q", res.Channels[0][model.KeyCatchupSource])
	}

	// 2. LAN multipart text paste > 15 MiB (above Go ParseMultipartForm's default text limit) succeeds cleanly.
	var receivedLen int
	lanSrv, err := StartLANUploadServer("127.0.0.1:0", func(title string, raw []byte) error {
		receivedLen = len(raw)
		return nil
	})
	if err != nil {
		t.Fatalf("StartLANUploadServer: %v", err)
	}
	defer lanSrv.Close()

	var payload strings.Builder
	payload.WriteString("#EXTM3U\n")
	line := "#EXTINF:-1,CCTV-1\nhttp://example.com/live/0123456789abcdef0123456789abcdef.m3u8\n"
	for payload.Len() < 16<<20 {
		payload.WriteString(line)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("title", "大文本源")
	_ = mw.WriteField("content", payload.String())
	_ = mw.Close()

	resp, err := http.Post("http://"+lanSrv.listener.Addr().String()+"/upload?token="+lanSrv.Token(), mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatalf("POST large paste: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || receivedLen < 16<<20 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200 for 16 MiB paste, got %d len=%d body=%s", resp.StatusCode, receivedLen, string(b))
	}
}

func TestXtreamResolveStreamBaseEdgeCases(t *testing.T) {
	cases := []struct {
		name       string
		fallback   string
		serverInfo string
		want       string
	}{
		{
			name:       "same host preserves nondefault fallback port and subpath",
			fallback:   "http://127.0.0.1:18080/panel",
			serverInfo: `{"url":"127.0.0.1"}`,
			want:       "http://127.0.0.1:18080/panel",
		},
		{
			name:       "full URL keeps explicit scheme and port over conflicting fields",
			fallback:   "http://panel.example.com:8080/panel",
			serverInfo: `{"url":"https://cdn.example.com:8443/edge","server_protocol":"http","port":"9000"}`,
			want:       "https://cdn.example.com:8443/edge",
		},
		{
			name:       "IPv6 literal preserves brackets and fallback port",
			fallback:   "http://[2001:db8::1]:8080/panel",
			serverInfo: `{"url":"2001:db8::1"}`,
			want:       "http://[2001:db8::1]:8080/panel",
		},
		{
			name:       "IPv6 full URL keeps brackets and port",
			fallback:   "http://[2001:db8::1]:8080/panel",
			serverInfo: `{"url":"http://[2001:db8::2]:9090"}`,
			want:       "http://[2001:db8::2]:9090/panel",
		},
		{
			name:       "IPv6 without port keeps brackets",
			fallback:   "http://[2001:db8::1]/panel",
			serverInfo: `{"url":"http://[2001:db8::2]"}`,
			want:       "http://[2001:db8::2]/panel",
		},
		{
			name:       "host with embedded port never appends a second port",
			fallback:   "http://panel.example.com:8080/panel",
			serverInfo: `{"url":"stream.example.com:9090/livebase","port":"8080"}`,
			want:       "http://stream.example.com:9090/livebase",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveXtreamStreamBase(tc.fallback, ojson.Parse(tc.serverInfo))
			if got != tc.want {
				t.Fatalf("resolveXtreamStreamBase(%q, %s) = %q, want %q", tc.fallback, tc.serverInfo, got, tc.want)
			}
		})
	}
}

func TestStalkerPreservesConfiguredCookieAndDeduplicatesGenres(t *testing.T) {
	var seenCookies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCookies = append(seenCookies, r.Header.Get("Cookie"))
		switch r.URL.Query().Get("action") {
		case "handshake":
			_, _ = w.Write([]byte(`{"js":{"token":"tok-999"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"token":"tok-999"}}`))
		case "get_main_info":
			_, _ = w.Write([]byte(`{"js":{"phone":"2028-01-01"}}`))
		case "get_genres":
			_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"News"},{"id":"2","title":"News"},{"id":"3","title":"Sports"}]}`))
		case "get_all_channels":
			_, _ = w.Write([]byte(`{"js":{"data":[{"id":"10","name":"Ch1","cmd":"ffmpeg http://a.example/1.ts","tv_genre_id":"1"},{"id":"11","name":"Ch2","cmd":"ffmpeg http://a.example/2.ts","tv_genre_id":"2"},{"id":"12","name":"Ch3","cmd":"ffmpeg http://a.example/3.ts","tv_genre_id":"3"}]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sc := &StalkerClient{
		PortalURL: srv.URL + "/server/load.php",
		MAC:       "00:1A:79:AA:BB:CC",
		Headers: map[string]string{
			"Cookie": "session=abc123; cf_clearance=xyz",
		},
		Client: srv.Client(),
	}
	res, err := sc.FetchLive(context.Background())
	if err != nil {
		t.Fatalf("Stalker FetchLive failed: %v", err)
	}
	if len(seenCookies) == 0 {
		t.Fatal("expected Stalker portal requests")
	}
	for _, ck := range seenCookies {
		if !strings.Contains(ck, "mac=00%3A1A%3A79%3AAA%3ABB%3ACC") ||
			!strings.Contains(ck, "session=abc123") ||
			!strings.Contains(ck, "cf_clearance=xyz") {
			t.Fatalf("expected merged Stalker + configured Cookie, got %q", ck)
		}
	}
	if len(res.Categories) != 2 || res.Categories[0] != "News" || res.Categories[1] != "Sports" {
		t.Fatalf("expected deduplicated categories [News Sports], got %v", res.Categories)
	}
}

func TestNewHTTPClientProxyConfig(t *testing.T) {
	clearTestProxyEnv(t)
	// 1. Custom HTTP proxy routes actual requests through the proxy server.
	var proxiedTarget string
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxiedTarget = r.URL.String()
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:-1,ProxiedCh\nhttp://stream.example/live.m3u8\n"))
	}))
	defer proxySrv.Close()

	proxyClient, err := NewHTTPClient(0, ProxyConfig{
		UseCustomProxy:  true,
		CustomProxyType: "HTTP",
		CustomProxyAddr: strings.TrimPrefix(proxySrv.URL, "http://"),
	})
	if err != nil {
		t.Fatalf("NewHTTPClient custom HTTP proxy: %v", err)
	}
	res, err := FetchRemote(context.Background(), proxyClient, "http://remote.invalid/list.m3u", nil)
	if err != nil {
		t.Fatalf("FetchRemote via HTTP proxy failed: %v", err)
	}
	if proxiedTarget != "http://remote.invalid/list.m3u" || len(res.Channels) != 1 || res.Channels[0].Name() != "ProxiedCh" {
		t.Fatalf("expected request routed through HTTP proxy, target=%q channels=%+v", proxiedTarget, res.Channels)
	}

	// 2. Custom SOCKS5 proxy configures socks5:// proxy URL on transport.
	socksClient, err := NewHTTPClient(0, ProxyConfig{
		UseCustomProxy:  true,
		CustomProxyType: "SOCKS5",
		CustomProxyAddr: "127.0.0.1:1080",
	})
	if err != nil {
		t.Fatalf("NewHTTPClient custom SOCKS5 proxy: %v", err)
	}
	req, _ := http.NewRequest(http.MethodGet, "http://remote.invalid/list.m3u", nil)
	pu, err := BaseHTTPTransport(socksClient.Transport).Proxy(req)
	if err != nil || pu == nil || pu.String() != "socks5://127.0.0.1:1080" {
		t.Fatalf("expected socks5://127.0.0.1:1080, got %v err=%v", pu, err)
	}

	// 3. System proxy ON vs OFF respects/ignores HTTP_PROXY env var.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:18888")
	sysOn, err := NewHTTPClient(0, ProxyConfig{UseSystemProxy: true})
	if err != nil {
		t.Fatalf("sysOn client: %v", err)
	}
	puOn, err := BaseHTTPTransport(sysOn.Transport).Proxy(req)
	if err != nil || puOn == nil || puOn.String() != "http://127.0.0.1:18888" {
		t.Fatalf("expected system proxy from HTTP_PROXY, got %v err=%v", puOn, err)
	}
	sysOff, err := NewHTTPClient(0, ProxyConfig{UseSystemProxy: false})
	if err != nil {
		t.Fatalf("sysOff client: %v", err)
	}
	if BaseHTTPTransport(sysOff.Transport).Proxy != nil {
		t.Fatal("expected nil Proxy func when both system and custom proxies are disabled")
	}

	// 4. Invalid/empty custom proxy address returns validation error.
	if _, err := ParseProxyURL("HTTP", ""); err == nil {
		t.Fatal("expected empty proxy addr to fail validation")
	}
	if _, err := ParseProxyURL("HTTP", "127.0.0.1:99999"); err == nil {
		t.Fatal("expected out-of-range proxy port to fail validation")
	}
	if u, err := ParseProxyURL("SOCKS5", "[::1]:1080"); err != nil || u.String() != (&url.URL{Scheme: "socks5", Host: "[::1]:1080"}).String() {
		t.Fatalf("expected IPv6 SOCKS5 proxy to parse, got %v err=%v", u, err)
	}
}

func TestParseProxyURLUsesConfiguredScheme(t *testing.T) {
	for _, tc := range []struct{ proxyType, wantScheme string }{
		{"HTTPS", "https"},
		{" socks5h ", "socks5h"},
	} {
		u, err := ParseProxyURL(tc.proxyType, "[::1]:1080")
		if err != nil || u.Scheme != tc.wantScheme || u.Host != "[::1]:1080" {
			t.Errorf("ParseProxyURL(%q) = %v, %v, want %s://[::1]:1080", tc.proxyType, u, err, tc.wantScheme)
		}
	}
}

func TestRound5XtreamExplicitURLCookieParserNoProxyAndConflictingProxy(t *testing.T) {
	clearTestProxyEnv(t)
	// 1. Xtream explicit :443 and percent-encoded %3F path preserved in BOTH stream & catchup URLs.
	base := resolveXtreamStreamBase("http://panel.example:8080", ojson.Parse(`{"url":"https://edge.example:443/site%3Fgroup"}`))
	if base != "https://edge.example:443/site%3Fgroup" {
		t.Fatalf("Xtream altered explicit URL: got %q, want %q", base, "https://edge.example:443/site%3Fgroup")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "":
			_, _ = w.Write([]byte(`{"user_info":{"auth":1,"status":"Active","allowed_output_formats":["m3u8"]},"server_info":{"url":"https://edge.example:443/site%3Fgroup"}}`))
		case "get_live_categories":
			_, _ = w.Write([]byte(`[{"category_id":"1","category_name":"Live"}]`))
		case "get_live_streams":
			_, _ = w.Write([]byte(`[{"stream_id":7,"name":"Ch7","category_id":"1","tv_archive":1}]`))
		}
	}))
	defer srv.Close()
	xc := &XtreamClient{ServerURL: srv.URL, Username: "u", Password: "p", Client: srv.Client()}
	res, err := xc.FetchLive(context.Background())
	if err != nil || len(res.Channels) != 1 {
		t.Fatalf("Xtream FetchLive failed: err=%v res=%+v", err, res)
	}
	if res.Channels[0].URL() != "https://edge.example:443/site%3Fgroup/live/u/p/7.m3u8" {
		t.Fatalf("Xtream stream URL altered: got %q", res.Channels[0].URL())
	}
	if !strings.HasPrefix(res.Channels[0][model.KeyCatchupSource], "https://edge.example:443/site%3Fgroup/streaming/timeshift.php?") {
		t.Fatalf("Xtream catchup URL altered: got %q", res.Channels[0][model.KeyCatchupSource])
	}

	// 2. ParseCustomHeaders keeps multi-pair Cookie values intact (including Stalker merge).
	hdrs := ParseCustomHeaders("Cookie=session=one; clearance=two")
	if len(hdrs) != 1 || hdrs["Cookie"] != "session=one; clearance=two" {
		t.Fatalf("ParseCustomHeaders split Cookie value: %+v", hdrs)
	}
	hdrsMixed := ParseCustomHeaders("Referer=https://example.com; Cookie=session=one; clearance=two")
	if hdrsMixed["Cookie"] != "session=one; clearance=two" || hdrsMixed["Referer"] != "https://example.com" {
		t.Fatalf("ParseCustomHeaders mixed Referer+Cookie failed: %+v", hdrsMixed)
	}
	mergedCookie := mergeStalkerCookies(hdrs["Cookie"], "00:1A:79:00:00:01")
	if !strings.Contains(mergedCookie, "session=one") || !strings.Contains(mergedCookie, "clearance=two") || !strings.Contains(mergedCookie, "mac=00%3A1A%3A79%3A00%3A00%3A01") {
		t.Fatalf("Stalker merged cookie dropped pair: %q", mergedCookie)
	}

	// 3. Port-qualified NO_PROXY matches implicit default ports (https -> 443, http -> 80).
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:18888")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:18888")
	t.Setenv("NO_PROXY", "origin.example:443,plain.example:80")
	sysClient, err := NewHTTPClient(0, ProxyConfig{UseSystemProxy: true})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	tr := BaseHTTPTransport(sysClient.Transport)
	httpsReq, _ := http.NewRequest(http.MethodGet, "https://origin.example/list.m3u", nil)
	if pu, err := tr.Proxy(httpsReq); err != nil || pu != nil {
		t.Fatalf("expected https://origin.example to match NO_PROXY=origin.example:443, got proxy=%v err=%v", pu, err)
	}
	httpReq, _ := http.NewRequest(http.MethodGet, "http://plain.example/list.m3u", nil)
	if pu, err := tr.Proxy(httpReq); err != nil || pu != nil {
		t.Fatalf("expected http://plain.example to match NO_PROXY=plain.example:80, got proxy=%v err=%v", pu, err)
	}
	otherPortReq, _ := http.NewRequest(http.MethodGet, "https://origin.example:8443/list.m3u", nil)
	if pu, err := tr.Proxy(otherPortReq); err != nil || pu == nil {
		t.Fatalf("expected https://origin.example:8443 NOT to match NO_PROXY=origin.example:443, got proxy=%v err=%v", pu, err)
	}

	// 4. Custom proxy rejects conflicting URL scheme vs selected proxyType.
	if _, err := ParseProxyURL("SOCKS5", "http://proxy.example:8080"); err == nil {
		t.Fatal("expected SOCKS5 + http:// URL to fail validation")
	}
	if _, err := ParseProxyURL("HTTP", "socks5://proxy.example:1080"); err == nil {
		t.Fatal("expected HTTP + socks5:// URL to fail validation")
	}
}

func TestRound6CookieHostDetectURLRootPathAndLeadingDotNoProxy(t *testing.T) {
	clearTestProxyEnv(t)
	// 1. Cookie pairs named x-session / origin must NOT be split into standalone headers.
	for _, raw := range []string{
		"Cookie=session=one; x-session=two; origin=three",
		"Cookie: session=one; x-session=two; origin=three",
	} {
		h := ParseCustomHeaders(raw)
		if len(h) != 1 || h["Cookie"] != "session=one; x-session=two; origin=three" {
			t.Fatalf("ParseCustomHeaders(%q) split cookie pairs: %+v", raw, h)
		}
	}
	multi := ParseCustomHeaders("Cookie=session=one; clearance=two\nReferer=https://example.test/")
	if multi["Cookie"] != "session=one; clearance=two" || multi["Referer"] != "https://example.test/" {
		t.Fatalf("multiline Cookie + Referer failed: %+v", multi)
	}

	// 2. Custom Host header overrides req.Host and reaches origin.
	var seenHost string
	hostSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHost = r.Host
		if r.Host != "virtual.example.test" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:-1,VHostCh\nhttp://live.example/v.m3u8\n"))
	}))
	defer hostSrv.Close()
	res, err := FetchRemote(context.Background(), hostSrv.Client(), hostSrv.URL+"/list.m3u", ParseCustomHeaders("Host=virtual.example.test"))
	if err != nil || seenHost != "virtual.example.test" || len(res.Channels) != 1 {
		t.Fatalf("custom Host override failed: err=%v seenHost=%q res=%+v", err, seenHost, res)
	}

	// 3a. DetectURL preserves percent-encoded %3F in Xtream subpath.
	det := DetectURL("https://edge.example.test:443/site%3Fgroup/get.php?username=sample&password=example")
	if det.Kind != URLKindXtreamList || det.ServerURL != "https://edge.example.test:443/site%3Fgroup" {
		t.Fatalf("DetectURL rewrote percent-encoded Xtream path: %+v", det)
	}

	// 3b. Xtream explicit root "/" in server_info.url must NOT inherit fallback "/panel".
	gotRoot := resolveXtreamStreamBase("http://panel.example.test/panel", ojson.Parse(`{"url":"http://edge.example.test:80/"}`))
	if gotRoot != "http://edge.example.test:80" {
		t.Fatalf("expected explicit root '/' not to inherit /panel, got %q", gotRoot)
	}
	gotHostOnly := resolveXtreamStreamBase("http://panel.example.test/panel", ojson.Parse(`{"url":"edge.example.test"}`))
	if gotHostOnly != "http://edge.example.test/panel" {
		t.Fatalf("expected host-only to still inherit /panel, got %q", gotHostOnly)
	}

	// 4. Leading-dot NO_PROXY matches subdomains ONLY, not the parent host.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:18888")
	t.Setenv("NO_PROXY", ".origin.example.test:443")
	sysClient, err := NewHTTPClient(0, ProxyConfig{UseSystemProxy: true})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	tr := BaseHTTPTransport(sysClient.Transport)
	parentReq, _ := http.NewRequest(http.MethodGet, "https://origin.example.test/list.m3u", nil)
	if pu, err := tr.Proxy(parentReq); err != nil || pu == nil {
		t.Fatalf("leading-dot NO_PROXY must NOT bypass parent host, got proxy=%v err=%v", pu, err)
	}
	subReq, _ := http.NewRequest(http.MethodGet, "https://sub.origin.example.test/list.m3u", nil)
	if pu, err := tr.Proxy(subReq); err != nil || pu != nil {
		t.Fatalf("leading-dot NO_PROXY must bypass subdomain, got proxy=%v err=%v", pu, err)
	}
}

func TestRound7HeaderParamsAndScopedIPv6Xtream(t *testing.T) {
	// 1. Header parameters like profile="..." must NOT split into separate headers.
	rawColon := "Content-Type: application/ld+json; profile=\"https://example.test/type\"\nReferer: https://example.test/"
	hColon := ParseCustomHeaders(rawColon)
	if len(hColon) != 2 || hColon["Content-Type"] != `application/ld+json; profile="https://example.test/type"` || hColon["Referer"] != "https://example.test/" {
		t.Fatalf("colon header params split: %+v", hColon)
	}
	rawEq := "Content-Type=application/ld+json; profile=\"https://example.test/type\"\nReferer=https://example.test/"
	hEq := ParseCustomHeaders(rawEq)
	if len(hEq) != 2 || hEq["Content-Type"] != `application/ld+json; profile="https://example.test/type"` || hEq["Referer"] != "https://example.test/" {
		t.Fatalf("equals header params split: %+v", hEq)
	}

	// 2. Scoped IPv6 Xtream conversion preserves RFC 6874 %25 zone escaping.
	det := DetectURL("http://[fe80::1%25en0]:8080/panel/get.php?username=demo&password=test")
	if det.Kind != URLKindXtreamList || det.ServerURL != "http://[fe80::1%25en0]:8080/panel" {
		t.Fatalf("scoped IPv6 DetectURL corrupted zone escape: %+v", det)
	}
	norm, err := normalizeServerURL(det.ServerURL)
	if err != nil || norm != "http://[fe80::1%25en0]:8080/panel" {
		t.Fatalf("normalizeServerURL corrupted scoped IPv6: norm=%q err=%v", norm, err)
	}
	base := resolveXtreamStreamBase(norm, ojson.Parse(`{"url":"fe80::1%en0"}`))
	if base != "http://[fe80::1%25en0]:8080/panel" {
		t.Fatalf("resolveXtreamStreamBase corrupted scoped IPv6: got %q", base)
	}
}

func TestRound8ScopedIPv6ZoneInheritanceAndNativeSystemProxy(t *testing.T) {
	// 1. Xtream configured with scoped IPv6 + port retains BOTH %25en0 interface and :8080 port
	// when server_info.url advertises the matching IPv6 without zone or port.
	gotSame := resolveXtreamStreamBase("http://[fe80::1%25en0]:8080/panel", ojson.Parse(`{"url":"fe80::1"}`))
	if gotSame != "http://[fe80::1%25en0]:8080/panel" {
		t.Fatalf("Xtream dropped configured IPv6 zone/port: got %q, want %q", gotSame, "http://[fe80::1%25en0]:8080/panel")
	}
	gotExplicitPort := resolveXtreamStreamBase("http://[fe80::1%25en0]:8080/panel", ojson.Parse(`{"url":"fe80::1","port":"9090"}`))
	if gotExplicitPort != "http://[fe80::1%25en0]:9090/panel" {
		t.Fatalf("Xtream dropped configured IPv6 zone with explicit port: got %q", gotExplicitPort)
	}
	gotDiffZone := resolveXtreamStreamBase("http://[fe80::1%25en0]:8080/panel", ojson.Parse(`{"url":"http://[fe80::1%25en1]/alt"}`))
	if gotDiffZone != "http://[fe80::1%25en1]/alt" {
		t.Fatalf("Xtream incorrectly inherited zone/port across different interface: got %q", gotDiffZone)
	}
	if normBare, err := normalizeServerURL("fe80::1%25en0"); err != nil || normBare != "http://[fe80::1%25en0]" {
		t.Fatalf("normalizeServerURL bare scoped IPv6 failed: norm=%q err=%v", normBare, err)
	}

	// 2. With all proxy env vars unset, UseSystemProxy delegates to MyGo's native OS proxy resolver.
	clearTestProxyEnv(t)
	req, _ := http.NewRequest(http.MethodGet, "https://subscription.example.test/list.m3u", nil)
	sysClient, err := NewHTTPClient(0, ProxyConfig{UseSystemProxy: true})
	if err != nil {
		t.Fatalf("NewHTTPClient system proxy: %v", err)
	}
	gotProxy, gotErr := BaseHTTPTransport(sysClient.Transport).Proxy(req)
	wantProxy, wantErr := netproxy.Proxy(req)
	if (gotErr != nil) != (wantErr != nil) || fmtURL(gotProxy) != fmtURL(wantProxy) {
		t.Fatalf("system proxy mismatch vs mygo netproxy.Proxy: got=(%v,%v) want=(%v,%v)", gotProxy, gotErr, wantProxy, wantErr)
	}

	// 3. End-to-end verification: when native OS proxy returns a proxy URL and env vars are unset,
	// UseSystemProxy routes live-source fetches through that native proxy.
	proxiedURLs := make(chan string, 2)
	nativeProxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxiedURLs <- r.URL.String()
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:-1,NativeProxiedCh\nhttp://live.example/n.m3u8\n"))
	}))
	defer nativeProxySrv.Close()
	parsedNative, _ := url.Parse(nativeProxySrv.URL)

	savedNative := nativeSystemProxy
	nativeSystemProxy = func(*http.Request) (*url.URL, error) {
		cp := *parsedNative
		return &cp, nil
	}
	t.Cleanup(func() { nativeSystemProxy = savedNative })

	liveClient, err := NewHTTPClient(0, ProxyConfig{UseSystemProxy: true})
	if err != nil {
		t.Fatalf("NewHTTPClient native proxy: %v", err)
	}
	res, err := FetchRemote(context.Background(), liveClient, "http://native-only.invalid/list.m3u", nil)
	if err != nil {
		t.Fatalf("FetchRemote via native OS proxy failed: %v", err)
	}
	if proxiedURL := <-proxiedURLs; proxiedURL != "http://native-only.invalid/list.m3u" || len(res.Channels) != 1 || res.Channels[0].Name() != "NativeProxiedCh" {
		t.Fatalf("expected fetch routed via native system proxy, url=%q channels=%+v", proxiedURL, res.Channels)
	}

	const mediaURL = "http://demo-a/demo-b"
	env, cleanup, err := MediaSubprocessProxyEnv(nil, mediaURL, "", true, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	bridgeURL := round32BridgeProxyURL(t, env)
	transport := &http.Transport{Proxy: http.ProxyURL(bridgeURL)}
	defer transport.CloseIdleConnections()
	mediaClient := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := mediaClient.Get(mediaURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(proxiedURLs) != 1 {
		t.Fatalf("bridge HTTP status = %d, native proxy requests = %d", resp.StatusCode, len(proxiedURLs))
	}
	if got := <-proxiedURLs; got != mediaURL {
		t.Errorf("native proxy received %q, want %q", got, mediaURL)
	}
}

func fmtURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.String()
}

func TestHLSMarkersMustBeDirectiveNames(t *testing.T) {
	const playlist = "#EXTM3U\n# notes about #EXT-X-VERSION\n#EXT-X-KEYWORDS:news\n#EXTINF:-1,News #EXT-X-KEY\nhttps://example.com/news\n"
	if out := ClassifyPrefix("audio/x-mpegurl", []byte(playlist)); out.Kind != SniffOutcomePlaylist {
		t.Errorf("subscription classified as %q", out.Kind)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, playlist)
	}))
	defer server.Close()
	res, err := FetchRemote(t.Context(), server.Client(), server.URL, nil)
	if err != nil || len(res.Channels) != 1 || res.Channels[0].Name() != "News #EXT-X-KEY" {
		t.Fatalf("remote subscription = %+v, %v", res, err)
	}
	for _, tag := range []string{"#ext-x-targetduration:6", "#EXT-X-DISCONTINUITY-SEQUENCE:1", "#EXT-X-ENDLIST"} {
		if !isHLSSingleStreamPlaylist([]byte("#EXTM3U\r\n" + tag + "\r\n")) {
			t.Errorf("missed HLS tag %q", tag)
		}
	}
}

func TestStalkerPaginationCountsEachFilteredIDOnce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		switch query.Get("action") {
		case "get_all_channels":
			io.WriteString(w, `{"js":{"total_items":4,"data":[]}}`)
		case "get_ordered_list":
			pages := map[string]string{
				"1": `[{"id":"1","cmd":"first"},{"id":"2"}]`,
				"2": `[{"id":"2"},{"id":"3","cmd":"third"}]`,
				"3": `[{"id":"4","cmd":"fourth"}]`,
			}
			items, ok := pages[query.Get("p")]
			if !ok {
				http.Error(w, "unexpected page", http.StatusBadRequest)
				return
			}
			io.WriteString(w, `{"js":{"total_items":4,"max_page_items":2,"data":`+items+`}}`)
		default:
			io.WriteString(w, `{"js":[]}`)
		}
	}))
	defer server.Close()
	client := &StalkerClient{PortalURL: server.URL, MAC: "00:1A:79:11:22:33", Client: server.Client()}
	client.SeedSession(server.URL+"/server/load.php", "session")
	res, err := client.FetchLive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if ch := res.Channels; len(ch) != 3 || ch[2][model.KeyStreamID] != "4" {
		t.Fatalf("incomplete paginated catalog: %v", ch)
	}
}

func TestDetectMMSAndSRTStreams(t *testing.T) {
	for _, raw := range []string{"mms://media.example/radio", "mmsh://media.example/live/a/b/station", "mmst://media.example/radio", "srt://media.example:9000"} {
		if got := DetectURL(raw); got.Kind != URLKindSingleChannel {
			t.Errorf("%s detected as %s", raw, got.Kind)
		}
	}
}

func TestXtreamEPGRejectsTruncatedListings(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"epg_listings":[{"title":"Morning"}]`)
	}))
	defer server.Close()
	client := &XtreamClient{ServerURL: server.URL, Client: server.Client()}
	items, err := client.FetchSimpleEPG(t.Context(), "123")
	var panelErr *XtreamError
	if len(items) != 0 || !errors.As(err, &panelErr) || panelErr.Reason != XtreamReasonInvalidJSON {
		t.Fatalf("partial listings = %v, err = %v", items, err)
	}
}

func TestHLSQueryVariableFitsExactOutputBudget(t *testing.T) {
	base, err := url.Parse("https://media.example/live/index.m3u8?q=morning")
	if err != nil {
		t.Fatal(err)
	}
	const header = "#EXTM3U\n#EXT-X-DEFINE:QUERYPARAM=\"q\"\n"
	const input = header + "segment.ts?name={$q}\n"
	const want = header + "segment.ts?name=morning\n"
	got, _, err := ExpandHLSPlaylistWithVariablesBounded(input, base, HLSVariables{}, len(want))
	if err != nil || got != want {
		t.Fatalf("expanded manifest = %q, err = %v", got, err)
	}
	if _, _, err := ExpandHLSPlaylistWithVariablesBounded(input, base, HLSVariables{}, len(want)-1); !errors.Is(err, ErrHLSPlaylistTooLarge) {
		t.Fatalf("over-budget error = %v", err)
	}
}

func TestStalkerStopsOnRepeatedFilteredPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("action") {
		case "get_all_channels":
			io.WriteString(w, `{"js":{"total_items":7,"data":[]}}`)
		case "get_ordered_list":
			switch q.Get("p") {
			case "1":
				io.WriteString(w, `{"js":{"data":[{"id":"1","cmd":"first"}]}}`)
			case "2", "4", "6", "7", "8":
				io.WriteString(w, `{"js":{"data":[{"id":"2"}]}}`)
			case "5":
				io.WriteString(w, `{"js":{"data":[{"id":"4","cmd":"fourth"}]}}`)
			case "3":
				io.WriteString(w, `{"js":{"data":[{"id":"3","cmd":"third"}]}}`)
			default:
				http.Error(w, "read past repeated final page", http.StatusBadRequest)
			}
		default:
			io.WriteString(w, `{"js":[]}`)
		}
	}))
	defer server.Close()
	client := &StalkerClient{PortalURL: server.URL, MAC: "00:1A:79:11:22:33", Client: server.Client()}
	client.SeedSession(server.URL+"/portal.php", "session")
	got, err := client.FetchLive(t.Context())
	var sourceErr *model.SourceError
	if got != nil || !errors.As(err, &sourceErr) || sourceErr.Kind != model.ErrKindInvalidContent ||
		!strings.Contains(sourceErr.Detail, "收到 4，预期 7") {
		t.Fatalf("catalog = %v, err = %v", got, err)
	}
}

func TestProxyJarReusesExpiredOriginCapacity(t *testing.T) {
	jar := newOriginScopedProxyJar()
	token := &http.Cookie{Name: "session", Value: "current"}
	for i := range maxProxyJarOrigins {
		u := &url.URL{Scheme: "https", Host: strconv.Itoa(i) + ".example.com"}
		jar.SetCookies(u, []*http.Cookie{token})
		// Model elapsed time without sleeping in the suite.
		jar.origins[CanonicalOrigin(u.String())][0].expiry = time.Unix(1, 0)
	}
	newOrigin := &url.URL{Scheme: "https", Host: "new.example.com"}
	jar.SetCookies(newOrigin, []*http.Cookie{token})
	if got := jar.Cookies(newOrigin); len(got) != 1 || got[0].Value != token.Value {
		t.Fatalf("fresh origin cookies = %v", got)
	}
}

func TestStalkerProfileFirstAfterUnauthorizedHandshakeAndRepeatedPages(t *testing.T) {
	var incomplete atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("action") {
		case "handshake":
			if r.Header.Get("Authorization") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") != "Bearer profile-token" || q.Get("token") != "profile-token" {
				t.Errorf("follow-up handshake lacks profile token")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			io.WriteString(w, `{"js":{}}`)
		case "get_profile":
			if r.Header.Get("Authorization") != "" {
				t.Errorf("initial profile carried a token")
			}
			io.WriteString(w, `{"js":{"token":"profile-token"}}`)
		case "get_all_channels":
			io.WriteString(w, `{"js":{"total_items":2,"data":[]}}`)
		case "get_ordered_list":
			switch q.Get("p") {
			case "1", "2":
				io.WriteString(w, `{"js":{"data":[{"id":"1","cmd":"https://example.test/one"}]}}`)
			case "3":
				if incomplete.Load() {
					io.WriteString(w, `{"js":{"data":[]}}`)
				} else {
					io.WriteString(w, `{"js":{"data":[{"id":"2","cmd":"https://example.test/two"}]}}`)
				}
			default:
				t.Errorf("unexpected page %s", q.Get("p"))
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			io.WriteString(w, `{"js":[]}`)
		}
	}))
	defer server.Close()
	cfg := &model.Config{Type: model.ConfigTypeStalker, RemoteURL: server.URL + "/portal.php", Password: "00:1A:79:11:22:33"}
	if err := RefreshConfig(t.Context(), server.Client(), cfg, nil); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Channels) != 2 || cfg.Channels[1][model.KeyStreamID] != "2" {
		t.Fatalf("catalog after repeated page = %+v", cfg.Channels)
	}
	incomplete.Store(true)
	var sourceErr *model.SourceError
	if err := RefreshConfig(t.Context(), server.Client(), cfg, nil); !errors.As(err, &sourceErr) || sourceErr.Kind != model.ErrKindInvalidContent {
		t.Fatalf("truncated refresh error = %v", err)
	}
	if len(cfg.Channels) != 2 || cfg.Channels[1][model.KeyStreamID] != "2" {
		t.Fatalf("truncated refresh replaced previous catalog: %+v", cfg.Channels)
	}
}

func TestMergePromotesRemoteRoutesFromLocalPlaylist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "playlist.m3u")
	if err := os.WriteFile(path, []byte("#EXTM3U\n#EXTINF:-1,News\nclip.mp4#https://example.test/one#https://example.test/two|User-Agent=Alternate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ImportLocalFile(path, "Local")
	if err != nil {
		t.Fatal(err)
	}
	got, err := BuildMergeResult([]*model.Config{cfg})
	if err != nil || len(got.Channels) != 1 {
		t.Fatalf("merged playlist = %+v, %v", got, err)
	}
	primary := got.Channels[0]
	subs := primary.SubChannels()
	if primary.URL() != "https://example.test/one" || primary.Name() != "News" || len(subs) != 1 ||
		subs[0].URL() != "https://example.test/two" || subs[0][model.KeyHTTPUserAgent] != "Alternate" {
		t.Fatalf("merged primary = %+v, alternates = %+v", primary, subs)
	}
}

func TestStalkerOverlappingCatalogPagesStillMakeProgress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("action") {
		case "get_all_channels":
			io.WriteString(w, `{"js":{"total_items":4,"data":[{"id":"1","cmd":"one"},{"id":"2","cmd":"two"},{"id":"3","cmd":"three"}]}}`)
		case "get_ordered_list":
			switch q.Get("p") {
			case "1", "2", "3", "4":
				id := q.Get("p")
				fmt.Fprintf(w, `{"js":{"data":[{"id":%q,"cmd":%q}]}}`, id, "stream-"+id)
			default:
				t.Errorf("unexpected page %s", q.Get("p"))
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			io.WriteString(w, `{"js":[]}`)
		}
	}))
	defer server.Close()
	client := &StalkerClient{PortalURL: server.URL, MAC: "00:1A:79:11:22:33", Client: server.Client()}
	client.SeedSession(server.URL+"/portal.php", "session")
	result, err := client.FetchLive(t.Context())
	if err != nil || len(result.Channels) != 4 || result.Channels[3][model.KeyStreamID] != "4" {
		t.Fatalf("overlapping catalog = %+v, %v", result, err)
	}
}

func TestXtreamFetchSimpleEPGAcceptsUnpaddedBase64AndWhitespaceTitles(t *testing.T) {
	padded := base64.StdEncoding.EncodeToString([]byte("Evening\nNews\tNow"))
	unpadded := base64.RawStdEncoding.EncodeToString([]byte("Live at 19"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/player_api.php" || r.URL.Query().Get("action") != "get_simple_data_table" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"epg_listings":[{"id":"1","title":"`+padded+`"},{"id":"2","title":"`+unpadded+`"},{"id":"3","title":"not base64!!"}]}`)
	}))
	defer srv.Close()

	xc := &XtreamClient{ServerURL: srv.URL, Username: "u", Password: "p", Client: srv.Client()}
	items, err := xc.FetchSimpleEPG(context.Background(), "7")
	if err != nil || len(items) != 3 {
		t.Fatalf("FetchSimpleEPG = %+v, %v", items, err)
	}
	if items[0].Title != "Evening\nNews\tNow" || items[1].Title != "Live at 19" || items[2].Title != "not base64!!" {
		t.Fatalf("decoded titles = %q, %q, %q", items[0].Title, items[1].Title, items[2].Title)
	}
}

func TestScrubURLErrorRedactsWrappedURLTrees(t *testing.T) {
	sentinel := errors.New("dial failed")
	inner := &url.Error{Op: "Get", URL: "http://panel.example:8080/series/alice/pw/show/1.mkv?username=alice&password=pw", Err: sentinel}
	outer := &url.Error{Op: "Get", URL: "http://panel.example:8080/movie/alice/pw/123.mp4?token=abc#frag", Err: inner}
	got := ScrubURLError(fmt.Errorf("fetch catalogue: %w", outer))
	msg := got.Error()
	for _, secret := range []string{"alice", "password=pw", "token=abc", "/pw/"} {
		if strings.Contains(msg, secret) {
			t.Fatalf("scrubbed error still contains %q: %s", secret, msg)
		}
	}
	if !strings.Contains(msg, "/movie/REDACTED/REDACTED/") || !strings.Contains(msg, "/series/REDACTED/REDACTED/") {
		t.Fatalf("scrubbed error lost the redacted provider paths: %s", msg)
	}
	if !errors.Is(got, sentinel) {
		t.Fatal("scrubbing broke errors.Is classification")
	}
	var scrubbed *url.Error
	if !errors.As(got, &scrubbed) {
		t.Fatal("scrubbing broke *url.Error classification")
	}
	if strings.Contains(scrubbed.URL, "alice") || strings.Contains(scrubbed.URL, "token=abc") {
		t.Fatalf("outer url.Error was not redacted: %q", scrubbed.URL)
	}
	nested, ok := scrubbed.Err.(*url.Error)
	if !ok || strings.Contains(nested.URL, "username=alice") {
		t.Fatalf("nested url.Error was not redacted: %#v", scrubbed.Err)
	}
}

func TestXtreamCatchupZoneKeepsIANAZoneName(t *testing.T) {
	info := ojson.ParseBytes([]byte(`{"timezone":"America/New_York","timestamp_now":"1795690800","time_now":"2026-11-27 15:00:00"}`))
	if got := xtreamCatchupZone(info); got != "|America/New_York" {
		t.Fatalf("IANA catchup zone suffix = %q, want |America/New_York", got)
	}
	// Fixed-offset panels still get a static suffix; only named zones stay named.
	fixed := ojson.ParseBytes([]byte(`{"timezone":"UTC+8"}`))
	if got := xtreamCatchupZone(fixed); got != "|+08:00" {
		t.Fatalf("fixed catchup zone suffix = %q, want |+08:00", got)
	}
}

func TestXtreamFetchLivePersistsPanelTimezoneMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("action") {
		case "":
			_, _ = w.Write([]byte(`{
				"user_info":{"auth":1,"status":"Active","allowed_output_formats":["ts"]},
				"server_info":{"timezone":"Asia/Shanghai","timestamp_now":"1796385600","time_now":"2026-12-04 20:00:00"}
			}`))
		case "get_live_categories":
			_, _ = w.Write([]byte(`[{"category_id":"1","category_name":"News"}]`))
		case "get_live_streams":
			_, _ = w.Write([]byte(`[{"stream_id":42,"name":"CCTV-1","category_id":"1"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := &XtreamClient{
		ServerURL: srv.URL,
		Username:  "u",
		Password:  "p",
		Client:    srv.Client(),
	}
	res, err := client.FetchLive(t.Context())
	if err != nil {
		t.Fatalf("FetchLive: %v", err)
	}
	if got := res.MetaData[XtreamTimezoneMetaKey]; got != "Asia/Shanghai" {
		t.Fatalf("MetaData[%q] = %q, want Asia/Shanghai", XtreamTimezoneMetaKey, got)
	}

	cfg := &model.Config{
		ID:        "cfg-xtream-tz",
		Type:      model.ConfigTypeXtream,
		RemoteURL: srv.URL,
		Username:  "u",
		Password:  "p",
		MetaData:  res.MetaData,
	}
	snap := SnapshotChannelWithSource(res.Channels[0], cfg)
	if got := snap[model.KeyXtreamTimezone]; got != "Asia/Shanghai" {
		t.Fatalf("snap[%q] = %q, want Asia/Shanghai", model.KeyXtreamTimezone, got)
	}
}

type scrubWrapperError struct {
	inner    error
	sentinel error
}

func (e *scrubWrapperError) Error() string        { return "catalogue: " + e.inner.Error() }
func (e *scrubWrapperError) Unwrap() error        { return e.inner }
func (e *scrubWrapperError) Is(target error) bool { return target == e.sentinel }

type scrubFailingReader struct{ err error }

func (r scrubFailingReader) Read([]byte) (int, error) { return 0, r.err }

func TestScrubURLErrorJoinsOverlappingURLsLongestFirst(t *testing.T) {
	sentinel := errors.New("dial failed")
	base := "http://panel.example.test/series/alice/hunterpw/show/1.ts"
	shorter := &url.Error{Op: "Get", URL: base + "?start=1", Err: sentinel}
	longer := &url.Error{Op: "Get", URL: base + "?start=1&token=sample", Err: sentinel}
	got := ScrubURLError(errors.Join(shorter, longer))
	msg := got.Error()
	for _, secret := range []string{"alice", "hunterpw", "token=sample", "start=1"} {
		if strings.Contains(msg, secret) {
			t.Fatalf("scrubbed join still contains %q: %s", secret, msg)
		}
	}
	if !strings.Contains(msg, "/series/REDACTED/REDACTED/") {
		t.Fatalf("scrubbed join lost the redacted provider path: %s", msg)
	}
	if !errors.Is(got, sentinel) {
		t.Fatal("scrubbing a joined error broke errors.Is classification")
	}
	var scrubbed *url.Error
	if !errors.As(got, &scrubbed) || strings.Contains(scrubbed.URL, "token=sample") {
		t.Fatalf("joined child URL was not scrubbed: %#v", scrubbed)
	}
}

func TestScrubURLErrorUsesLaterSiblingURLWhenRedactingEarlierWrapper(t *testing.T) {
	const base = "https://panel.example.test/timeshift/alice/pw/60/1.ts"
	shorter := &url.Error{Op: "Get", URL: base + "?start=1", Err: errors.New("dial failed")}
	longer := &url.Error{Op: "Get", URL: shorter.URL + "&token=sibling-secret", Err: errors.New("read failed")}
	earlier := fmt.Errorf("retry %s: %w", longer.URL, shorter)
	leaf := errors.New("previous request " + longer.URL)
	scrubbed := ScrubURLError(errors.Join(earlier, leaf, longer))
	branches := scrubbed.(interface{ Unwrap() []error }).Unwrap()
	for _, err := range append([]error{scrubbed}, branches...) {
		if msg := err.Error(); strings.Contains(msg, "sibling-secret") || strings.Contains(msg, "?start=1") {
			t.Errorf("scrubbed message contains URL credentials: %q", msg)
		}
	}
	if want := "retry https://panel.example.test/timeshift/REDACTED/REDACTED/60/1.ts:"; !strings.HasPrefix(branches[0].Error(), want) {
		t.Errorf("earlier wrapper = %q, want prefix %q", branches[0], want)
	}
}

type scrubErrorClass struct{ code int }

func (e *scrubErrorClass) Error() string { return "classified error" }

type scrubErrorClassification struct {
	message string
	class   *scrubErrorClass
}

func (e scrubErrorClassification) Error() string { return e.message }

func (e scrubErrorClassification) As(target any) bool {
	if class, ok := target.(**scrubErrorClass); ok {
		*class = e.class
		return true
	}
	return false
}

type scrubClassifiedWrapper struct {
	scrubErrorClassification
	inner error
}

func (e scrubClassifiedWrapper) Unwrap() error { return e.inner }

type scrubClassifiedJoin struct {
	scrubErrorClassification
	children []error
}

func (e scrubClassifiedJoin) Unwrap() []error { return e.children }

func TestScrubURLErrorPreservesFallbackWrapperAs(t *testing.T) {
	inner := &url.Error{Op: "Get", URL: "https://panel.example.test/stream?token=fixture", Err: errors.New("dial failed")}
	classification := scrubErrorClassification{message: "stored message " + inner.URL, class: &scrubErrorClass{code: 42}}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"single wrapper", scrubClassifiedWrapper{classification, inner}},
		{"multi wrapper", scrubClassifiedJoin{classification, []error{inner}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ScrubURLError(tc.err)
			if strings.Contains(got.Error(), "token=fixture") {
				t.Fatalf("fallback exposed the original wrapper message: %v", got)
			}
			var classified *scrubErrorClass
			if !errors.As(got, &classified) || classified != classification.class {
				t.Fatalf("errors.As = %v, expected the wrapper's classification", classified)
			}
			var urlErr *url.Error
			if !errors.As(got, &urlErr) || urlErr.URL != "https://panel.example.test/stream" {
				t.Fatalf("errors.As returned an incorrect URL error: %v", urlErr)
			}
		})
	}
}

func TestScrubURLErrorRewritesQuotedURLForms(t *testing.T) {
	const rawURL = "http://panel.example.test/live/alice/hunterpw/1.ts?token=sample\"tail"
	outer := fmt.Errorf("catalogue: %w", &url.Error{Op: "Get", URL: rawURL, Err: errors.New("boom")})
	msg := ScrubURLError(outer).Error()
	for _, secret := range []string{"alice", "hunterpw", "token=sample"} {
		if strings.Contains(msg, secret) {
			t.Fatalf("quoted wrapper message still contains %q: %s", secret, msg)
		}
	}
	if !strings.Contains(msg, "catalogue:") {
		t.Fatalf("wrapper text was lost: %s", msg)
	}
}

func TestScrubURLErrorPreservesWrapperClassification(t *testing.T) {
	sentinel := errors.New("wrapper sentinel")
	inner := &url.Error{Op: "Get", URL: "http://panel.example.test/series/alice/hunterpw/1.ts?token=sample", Err: errors.New("boom")}
	got := ScrubURLError(&scrubWrapperError{inner: inner, sentinel: sentinel})
	if !errors.Is(got, sentinel) {
		t.Fatal("scrubbing lost the wrapper's own Is classification")
	}
	var wrapper *scrubWrapperError
	if !errors.As(got, &wrapper) {
		t.Fatalf("scrubbing lost the wrapper type: %T", got)
	}
	if strings.Contains(wrapper.Error(), "alice") || strings.Contains(wrapper.Error(), "token=sample") {
		t.Fatalf("rebuilt wrapper renders an un-scrubbed URL: %s", wrapper.Error())
	}
	var scrubbed *url.Error
	if !errors.As(wrapper, &scrubbed) || strings.Contains(scrubbed.URL, "token=sample") {
		t.Fatalf("rebuilt wrapper exposes an un-scrubbed child: %#v", scrubbed)
	}
}

func TestXtreamCatalogReadErrorScrubsCredentialURL(t *testing.T) {
	const catalogURL = "http://panel.example.test/player_api.php?username=alice&password=pw&action=get_live_streams"
	readErr := fmt.Errorf("read catalog: %w", &url.Error{Op: "Get", URL: catalogURL, Err: errors.New("connection reset")})
	client := &XtreamClient{Username: "alice", Password: "pw"}
	_, _, err := client.decodeLiveStreamsWithZone(scrubFailingReader{err: readErr},
		"http://panel.example.test", "http://panel.example.test/player_api.php", "ts", nil, 10, 1<<20, "", "panel.example.test")
	if err == nil {
		t.Fatal("expected a catalog read error")
	}
	var scrubbed *url.Error
	if !errors.As(err, &scrubbed) {
		t.Fatalf("catalog error lost its *url.Error: %v", err)
	}
	if strings.Contains(scrubbed.URL, "alice") || strings.Contains(scrubbed.URL, "password") {
		t.Fatalf("catalog read error kept credentials: %q", scrubbed.URL)
	}
}

func TestStalkerCatalogReadErrorScrubsCredentialURL(t *testing.T) {
	const portalURL = "http://portal.example.test/server/load.php?type=itv&action=get_all_channels&token=sample"
	readErr := &url.Error{Op: "Get", URL: portalURL, Err: errors.New("connection reset")}
	_, _, err := decodeStalkerChannels(scrubFailingReader{err: readErr},
		"http://portal.example.test", "00:1A:79:11:22:33", nil, 10, 1<<20)
	if err == nil {
		t.Fatal("expected a catalog read error")
	}
	var scrubbed *url.Error
	if !errors.As(err, &scrubbed) {
		t.Fatalf("catalog error lost its *url.Error: %v", err)
	}
	if strings.Contains(scrubbed.URL, "token=sample") {
		t.Fatalf("catalog read error kept the portal token: %q", scrubbed.URL)
	}
}

func TestXtreamFetchSimpleEPGDecodesURLSafeBase64Titles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/player_api.php" || r.URL.Query().Get("action") != "get_simple_data_table" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"epg_listings":[{"id":"1","title":"8J-MvyBub3c="},{"id":"2","title":"8J-MvyBub3c"}]}`)
	}))
	defer srv.Close()

	xc := &XtreamClient{ServerURL: srv.URL, Username: "u", Password: "p", Client: srv.Client()}
	items, err := xc.FetchSimpleEPG(context.Background(), "7")
	if err != nil || len(items) != 2 {
		t.Fatalf("FetchSimpleEPG = %+v, %v", items, err)
	}
	if items[0].Title != "🌿 now" || items[1].Title != "🌿 now" {
		t.Fatalf("URL-safe titles = %q, %q; want 🌿 now", items[0].Title, items[1].Title)
	}
}

// TestMaterializeXtreamSnapshotScopesPortalCredentials pins Wave-7 R1-7: an
// Xtream snapshot whose stream left the portal origin must not carry the
// portal's Authorization/Cookie/token headers or Referer, while a route still
// on the portal origin keeps them.
func TestMaterializeXtreamSnapshotScopesPortalCredentials(t *testing.T) {
	headers := map[string]string{
		"Authorization":   "Bearer portal",
		"Cookie":          "session=portal",
		"X-Api-Key":       "portal-key",
		"Referer":         "https://portal.example/ui",
		"User-Agent":      "PortalAgent/1.0",
		"Accept-Language": "en-US",
	}
	xtream := &model.Config{Type: model.ConfigTypeXtream, RemoteURL: "https://portal.example", Headers: headers}
	prep := newMergeSourceHeaders(xtream)
	for _, tc := range []struct {
		name       string
		chURL      string
		keepPortal bool
	}{
		{"portal origin", "https://portal.example/media/1.m3u8", true},
		{"third-party origin", "https://cdn.example/live/1.m3u8", false},
		{"non-HTTP scheme", "rtsp://cdn.example/live", false},
		{"scheme-relative host change", "http://portal.example:8443/live", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := model.Channel{model.KeyName: "News", model.KeyURL: tc.chURL}
			out := materializeSourceContextWithHeaders(cp, xtream, prep)
			parsed := ParseCustomHeaders(out[model.KeyHTTPHeader])
			if tc.keepPortal {
				if parsed["Authorization"] != "Bearer portal" || parsed["Cookie"] != "session=portal" ||
					parsed["X-Api-Key"] != "portal-key" || out[model.KeyHTTPReferrer] != "https://portal.example/ui" {
					t.Fatalf("portal-origin snapshot lost credentials: %v / %q", parsed, out[model.KeyHTTPReferrer])
				}
			} else {
				if len(parsed) != 1 || parsed["Accept-Language"] != "en-US" {
					t.Fatalf("off-portal snapshot kept credential headers: %v", parsed)
				}
				if out[model.KeyHTTPReferrer] != "" {
					t.Fatalf("off-portal snapshot kept Referer %q", out[model.KeyHTTPReferrer])
				}
			}
			if out[model.KeyHTTPUserAgent] != "PortalAgent/1.0" {
				t.Fatalf("cross-origin-safe User-Agent changed: %q", out[model.KeyHTTPUserAgent])
			}
		})
	}

	// Two unknown origins prove nothing: a route whose URL is empty or
	// malformed and a portal whose RemoteURL is likewise unknown must still
	// lose the portal credentials instead of matching on "" == "".
	for _, tc := range []struct{ name, portalURL, chURL string }{
		{"empty portal and route origins", "", ""},
		{"malformed portal and route origins", "not a url", "file:///clip.mp4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uncertain := &model.Config{Type: model.ConfigTypeXtream, RemoteURL: tc.portalURL, Headers: headers}
			out := materializeSourceContextWithHeaders(
				model.Channel{model.KeyName: "News", model.KeyURL: tc.chURL},
				uncertain, newMergeSourceHeaders(uncertain),
			)
			if parsed := ParseCustomHeaders(out[model.KeyHTTPHeader]); len(parsed) != 1 || parsed["Accept-Language"] != "en-US" {
				t.Fatalf("unknown-origin snapshot kept credential headers: %v", parsed)
			}
			if out[model.KeyHTTPReferrer] != "" {
				t.Fatalf("unknown-origin snapshot kept Referer %q", out[model.KeyHTTPReferrer])
			}
		})
	}

	// A non-Xtream source keeps its configured headers on any destination.
	remote := &model.Config{Type: model.ConfigTypeRemote, RemoteURL: "https://example.test/list.m3u8", Headers: headers}
	out := materializeSourceContextWithHeaders(
		model.Channel{model.KeyName: "News", model.KeyURL: "https://cdn.example/live/1.m3u8"},
		remote, newMergeSourceHeaders(remote),
	)
	if parsed := ParseCustomHeaders(out[model.KeyHTTPHeader]); parsed["Authorization"] != "Bearer portal" || out[model.KeyHTTPReferrer] == "" {
		t.Fatalf("non-Xtream source was scoped: %v / %q", parsed, out[model.KeyHTTPReferrer])
	}

	// An Xtream Fusion route whose primary URL stays on the portal but whose
	// fusion-video or fusion-audio leaves the portal origin must also strip
	// materialized portal credentials and Referer.
	for _, tc := range []struct {
		name  string
		video string
		audio string
		keep  bool
	}{
		{"portal video and audio", "https://portal.example/media/v.m3u8", "https://portal.example/media/a.m3u8", true},
		{"cross-origin fusion-video", "https://cdn.example/media/v.m3u8", "https://portal.example/media/a.m3u8", false},
		{"cross-origin fusion-audio", "https://portal.example/media/v.m3u8", "https://cdn.example/media/a.m3u8", false},
	} {
		t.Run("xtream fusion "+tc.name, func(t *testing.T) {
			cp := model.Channel{
				model.KeyName:        "Fusion",
				model.KeyURL:         "https://portal.example/media/1.ts",
				model.KeyIsFusion:    "1",
				model.KeyFusionVideo: tc.video,
				model.KeyFusionAudio: tc.audio,
			}
			got := materializeSourceContextWithHeaders(cp, xtream, prep)
			parsed := ParseCustomHeaders(got[model.KeyHTTPHeader])
			if tc.keep {
				if parsed["Authorization"] != "Bearer portal" || got[model.KeyHTTPReferrer] != "https://portal.example/ui" {
					t.Fatalf("same-origin Xtream fusion lost credentials: %v / %q", parsed, got[model.KeyHTTPReferrer])
				}
			} else {
				if len(parsed) != 1 || parsed["Accept-Language"] != "en-US" || got[model.KeyHTTPReferrer] != "" {
					t.Fatalf("cross-origin Xtream fusion kept portal credentials: %v / %q", parsed, got[model.KeyHTTPReferrer])
				}
			}
		})
	}

	// A direct (non-Stalker-command) cross-origin route inside a Stalker config
	// must not inherit portal credentials/Referer from the Stalker config, while
	// preserving explicit per-channel headers and cross-origin-safe defaults.
	stalker := &model.Config{Type: model.ConfigTypeStalker, RemoteURL: "https://portal.example/c", Headers: headers}
	stalkerPrep := newMergeSourceHeaders(stalker)
	directNoHdrs := materializeSourceContextWithHeaders(
		model.Channel{model.KeyName: "Direct", model.KeyURL: "https://cdn.example/live/1.m3u8"},
		stalker, stalkerPrep,
	)
	if parsed := ParseCustomHeaders(directNoHdrs[model.KeyHTTPHeader]); len(parsed) != 1 || parsed["Accept-Language"] != "en-US" {
		t.Fatalf("Stalker direct cross-origin route inherited portal credentials: %v", parsed)
	}
	if directNoHdrs[model.KeyHTTPReferrer] != "" {
		t.Fatalf("Stalker direct cross-origin route inherited portal Referer: %q", directNoHdrs[model.KeyHTTPReferrer])
	}
	if directNoHdrs[model.KeyHTTPUserAgent] != "PortalAgent/1.0" {
		t.Fatalf("Stalker direct cross-origin route lost safe User-Agent: %q", directNoHdrs[model.KeyHTTPUserAgent])
	}
	directExplicit := materializeSourceContextWithHeaders(
		model.Channel{
			model.KeyName:         "Direct Explicit",
			model.KeyURL:          "https://cdn.example/live/2.m3u8",
			model.KeyHTTPReferrer: "https://cdn.example/embed",
			model.KeyHTTPHeader:   "Authorization: Bearer cdn-tok",
		},
		stalker, stalkerPrep,
	)
	if parsed := ParseCustomHeaders(directExplicit[model.KeyHTTPHeader]); parsed["Authorization"] != "Bearer cdn-tok" ||
		parsed["Cookie"] != "" || parsed["X-Api-Key"] != "" || parsed["Accept-Language"] != "en-US" {
		t.Fatalf("Stalker direct explicit headers mismatch: %v", parsed)
	}
	if directExplicit[model.KeyHTTPReferrer] != "https://cdn.example/embed" {
		t.Fatalf("Stalker direct explicit Referer mismatch: %q", directExplicit[model.KeyHTTPReferrer])
	}

	// A Stalker config configured via MetaData["endpoint"] (empty RemoteURL)
	// must recognize same-origin routes against that endpoint and still strip
	// portal credentials when any route target (URL, fusion-video, fusion-audio)
	// leaves the endpoint origin.
	endpointStalker := &model.Config{
		Type:     model.ConfigTypeStalker,
		Headers:  headers,
		MetaData: map[string]string{"endpoint": "https://portal.example/server/load.php"},
	}
	endpointPrep := newMergeSourceHeaders(endpointStalker)
	sameEndpoint := materializeSourceContextWithHeaders(
		model.Channel{model.KeyName: "Endpoint Same", model.KeyURL: "https://portal.example/live/1.m3u8"},
		endpointStalker, endpointPrep,
	)
	if parsed := ParseCustomHeaders(sameEndpoint[model.KeyHTTPHeader]); parsed["Authorization"] != "Bearer portal" ||
		parsed["Cookie"] != "session=portal" || parsed["X-Api-Key"] != "portal-key" ||
		sameEndpoint[model.KeyHTTPReferrer] != "https://portal.example/ui" {
		t.Fatalf("endpoint-only same-origin Stalker route lost portal credentials: %v / %q", parsed, sameEndpoint[model.KeyHTTPReferrer])
	}
	crossEndpointAudio := materializeSourceContextWithHeaders(
		model.Channel{
			model.KeyName:        "Endpoint Cross Audio",
			model.KeyURL:         "https://portal.example/live/1.m3u8",
			model.KeyIsFusion:    "1",
			model.KeyFusionVideo: "https://portal.example/live/1.m3u8",
			model.KeyFusionAudio: "https://cdn.example/audio/1.aac",
		},
		endpointStalker, endpointPrep,
	)
	if parsed := ParseCustomHeaders(crossEndpointAudio[model.KeyHTTPHeader]); len(parsed) != 1 || parsed["Accept-Language"] != "en-US" ||
		crossEndpointAudio[model.KeyHTTPReferrer] != "" {
		t.Fatalf("endpoint-only Stalker route with cross-origin fusion-audio kept portal credentials: %v / %q",
			parsed, crossEndpointAudio[model.KeyHTTPReferrer])
	}
}

// TestAddSingleChannelAllowsCompleteStalkerIdentityWithoutURL pins Wave-7
// R1-11: a Stalker snapshot resolves its stream from the portal, so an empty
// URL is valid when cmd, portal and MAC are complete. Incomplete or malformed
// snapshots, and a non-empty unsupported URL, are still rejected.
func TestAddSingleChannelAllowsCompleteStalkerIdentityWithoutURL(t *testing.T) {
	complete := model.Channel{
		model.KeyName:          "News",
		model.KeyStalkerCmd:    "ffmpeg http://portal.example/stalker_portal/c/",
		model.KeyStalkerPortal: "http://portal.example/stalker_portal/c/",
		model.KeyStalkerMAC:    "00:1a:79:aa:bb:cc",
	}
	cfg := &model.Config{Type: model.ConfigTypeStalker}
	if err := AddSingleChannel(cfg, complete); err != nil || len(cfg.Channels) != 1 {
		t.Fatalf("complete Stalker snapshot = %d channels, %v", len(cfg.Channels), err)
	}
	if got := cfg.Channels[0].URL(); got != "" {
		t.Fatalf("materialized URL = %q, want empty", got)
	}

	for _, tc := range []struct {
		name string
		edit func(model.Channel)
	}{
		{"missing cmd", func(ch model.Channel) { delete(ch, model.KeyStalkerCmd) }},
		{"missing portal", func(ch model.Channel) { delete(ch, model.KeyStalkerPortal) }},
		{"missing mac", func(ch model.Channel) { delete(ch, model.KeyStalkerMAC) }},
		{"non-HTTP portal", func(ch model.Channel) { ch[model.KeyStalkerPortal] = "ftp://portal.example/" }},
		{"malformed mac", func(ch model.Channel) { ch[model.KeyStalkerMAC] = "00:1A:79:ZZ:BB:CC" }},
		{"URL with unsupported scheme", func(ch model.Channel) { ch[model.KeyURL] = "ftp://cdn.example/live" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := complete.Clone()
			tc.edit(bad)
			if err := AddSingleChannel(&model.Config{}, bad); err == nil {
				t.Fatalf("%s snapshot was accepted", tc.name)
			}
		})
	}
}

func TestIsValidHostHeaderValueAndApplyHeaders(t *testing.T) {
	validHosts := []string{
		"virtual.example.test",
		"virtual.example.test:8080",
		"virtual.example.test:080",
		"virtual.example.test:00443",
		"virtual.example.test.",
		"localhost",
		"127.0.0.1",
		"127.0.0.1:8080",
		"[::1]",
		"[::1]:8080",
		"[::1]:08080",
		"[2001:db8::1]:443",
		"sub_1.live-tv.example.com:8443",
	}
	for _, host := range validHosts {
		if !IsValidHostHeaderValue(host) {
			t.Errorf("IsValidHostHeaderValue(%q) = false, want true", host)
		}
		req, err := http.NewRequest(http.MethodGet, "https://origin.example.test/list.m3u", nil)
		if err != nil {
			t.Fatal(err)
		}
		ApplyHeaders(req, map[string]string{"Host": host}, "")
		if req.Host != host {
			t.Errorf("ApplyHeaders(Host=%q): req.Host = %q, want %q", host, req.Host, host)
		}
	}

	invalidHosts := []string{
		"",
		"evil.com\r\nX-Bad: 1",
		"evil.com\nX-Bad: 1",
		"evil.com\x00",
		" virtual.example.test",
		"virtual.example.test ",
		"bad host.example",
		"bad\thost.example",
		"user@host",
		"user@host/path",
		"host/path",
		`host\path`,
		"http://host.example",
		"host.example?q=1",
		"host.example#frag",
		"host.example:",
		":8080",
		"host.example:0",
		"host.example:000",
		"host.example:65536",
		"host.example:065536",
		"host.example:000000000000000080",
		"host.example:abc",
		"host.example:+80",
		"::1",
		"[::1",
		"::1]",
		"[]",
		"[127.0.0.1]",
		"[fe80::1%eth0]",
		"[fe80::1%25eth0]",
		"example..com",
		".example.com",
		"-bad.example.com",
		"bad-.example.com",
		"127.1",
		"0177.0.0.1",
		"2130706433",
		"例子.测试",
		"a;b=c",
	}
	for _, host := range invalidHosts {
		if IsValidHostHeaderValue(host) {
			t.Errorf("IsValidHostHeaderValue(%q) = true, want false", host)
		}
		if strings.Trim(host, " \t") != host && IsValidHostHeaderValue(strings.Trim(host, " \t")) {
			// ApplyHeaders trims HTTP OWS (SP/HTAB) around header field values before validating Host.
			continue
		}
		req, err := http.NewRequest(http.MethodGet, "https://origin.example.test/list.m3u", nil)
		if err != nil {
			t.Fatal(err)
		}
		origHost := req.Host
		ApplyHeaders(req, map[string]string{"Host": host}, "")
		if req.Host != origHost {
			t.Errorf("ApplyHeaders(invalid Host=%q): req.Host changed to %q", host, req.Host)
		}
	}
}
