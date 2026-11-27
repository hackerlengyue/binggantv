package source

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"

	"kankan/internal/model"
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

	target := "http://" + srv.listener.Addr().String() + "/upload"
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
	if res.Channels[0].URL() != "http://media.example.com:8080/live/u/p/101.m3u8" || res.Channels[0].Group() != "体育" || res.Channels[0][model.KeyCatchup] != "xtream" {
		t.Fatalf("unexpected xtream channel 0: %+v", res.Channels[0])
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
