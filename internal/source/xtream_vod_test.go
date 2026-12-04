package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"

	"binggantv/internal/model"
)

func TestXtreamFetchVODAndMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("username") != "alice" || q.Get("password") != "s3cr3t!" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "":
			fmt.Fprintf(w, `{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":%q,"server_protocol":"http"}}`, r.Host)
		case "get_vod_categories":
			_, _ = w.Write([]byte(`[
				{"category_id":"20","category_name":"Sci-Fi"},
				{"category_id":"10","category_name":"Action"}
			]`))
		case "get_vod_streams":
			_, _ = w.Write([]byte(strings.ReplaceAll(`[
				{
					"stream_id": 101,
					"name": "Blade Runner",
					"category_id": "20",
					"stream_icon": "posters/blade.jpg",
					"container_extension": "MKV",
					"rating": "LONG-METADATA",
					"year": "1982",
					"added": "LONG-METADATA",
					"plot": "LONG-METADATA"
				},
				{
					"stream_id": "102",
					"name": "Die Hard",
					"category_id": "10",
					"stream_icon": "https://cdn.example.com/diehard.png",
					"container_extension": ".mp4",
					"rating_5based": 4.5,
					"added": "1710000000",
					"direct_source": "https://media.example.com/movies/diehard.m3u8"
				},
				{
					"stream_id": 103,
					"name": "Bad Poster & Ext",
					"category_id": "999",
					"stream_icon": "file:///etc/passwd",
					"container_extension": "../etc/passwd"
				}
			]`, "LONG-METADATA", longVODMetadataFixture())))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &model.Config{
		ID:        "xtream-vod-1",
		Type:      model.ConfigTypeXtream,
		RemoteURL: srv.URL + "/panel",
		Username:  "alice",
		Password:  "s3cr3t!",
	}
	res, err := FetchXtreamVOD(context.Background(), srv.Client(), cfg)
	if err != nil {
		t.Fatalf("FetchXtreamVOD error: %v", err)
	}
	if len(res.Items) != 3 {
		t.Fatalf("got %d VOD items, want 3", len(res.Items))
	}
	wantCats := []string{"Sci-Fi", "Action", model.DefaultUncategorizedGroup}
	if strings.Join(res.Categories, "|") != strings.Join(wantCats, "|") {
		t.Fatalf("Categories = %v, want %v", res.Categories, wantCats)
	}

	m0 := res.Items[0]
	assertLimitedVODMetadata(t, m0, model.KeyVODPlot, model.KeyVODRating, model.KeyVODAdded)
	wantURL0 := srv.URL + "/panel/movie/alice/s3cr3t%21/101.mkv"
	if m0.URL() != wantURL0 {
		t.Fatalf("m0.URL() = %q, want %q", m0.URL(), wantURL0)
	}
	if !m0.IsMediaVOD() {
		t.Fatalf("m0.IsMediaVOD() = false, want true")
	}
	if m0.Group() != "Sci-Fi" || m0[model.KeyVODYear] != "1982" || m0[model.KeyStreamID] != "101" || m0[model.KeyVODContainerExt] != "mkv" {
		t.Fatalf("m0 metadata mismatch: %+v", m0)
	}
	if wantLogo0 := srv.URL + "/panel/posters/blade.jpg"; m0.TvgLogo() != wantLogo0 {
		t.Fatalf("m0.TvgLogo() = %q, want %q", m0.TvgLogo(), wantLogo0)
	}
	if m0.MediaID() == "" || m0.EntryID() == "" {
		t.Fatalf("expected MediaID and EntryID on VOD channel: %+v", m0)
	}

	m1 := res.Items[1]
	if m1.URL() != "https://media.example.com/movies/diehard.m3u8" {
		t.Fatalf("m1 direct_source = %q, want https://media.example.com/movies/diehard.m3u8", m1.URL())
	}
	if m1[model.KeyVODRating] != "4.5" || m1[model.KeyVODYear] != "2024" {
		t.Fatalf("m1 rating/year mismatch: rating=%q year=%q added=%q", m1[model.KeyVODRating], m1[model.KeyVODYear], m1[model.KeyVODAdded])
	}

	m2 := res.Items[2]
	if m2.TvgLogo() != "" {
		t.Fatalf("expected file:// poster to be stripped, got %q", m2.TvgLogo())
	}
	if !strings.HasSuffix(m2.URL(), "/movie/alice/s3cr3t%21/103.mp4") || m2[model.KeyVODContainerExt] != "mp4" {
		t.Fatalf("malicious container_extension should default to mp4, got url=%q ext=%q", m2.URL(), m2[model.KeyVODContainerExt])
	}
}

func TestXtreamVODContainerExtensionAndDirectSourceSecurity(t *testing.T) {
	extCases := []struct {
		in, want string
	}{
		{"mp4", "mp4"},
		{" MKV ", "mkv"},
		{".ts", "ts"},
		{"M3U8", "m3u8"},
		{"", "mp4"},
		{"../passwd", "mp4"},
		{"mp4?token=1", "mp4"},
		{"mp4/evil", "mp4"},
		{"sh", "mp4"},
		{"very_long_extension_name", "mp4"},
	}
	for _, tc := range extCases {
		if got := sanitizeXtreamContainerExt(tc.in); got != tc.want {
			t.Errorf("sanitizeXtreamContainerExt(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Public portal must reject non-HTTP direct_source and restricted-host pivots.
	prefix := "https://portal.example.com/movie/u/p/"
	badDirects := []string{
		"file:///etc/passwd",
		"rtsp://evil.example.com/live",
		"javascript:alert(1)",
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:8080/internal.mp4",
		"http://192.168.1.10/movie.mp4",
		`https://cdn.example.com/a\b.mp4`,
	}
	for _, direct := range badDirects {
		got := resolveXtreamVODPlayURL("portal.example.com", direct, prefix, "42", "mkv")
		want := prefix + "42.mkv"
		if got != want {
			t.Errorf("resolveXtreamVODPlayURL(direct=%q) = %q, want fallback %q", direct, got, want)
		}
	}
	if got := resolveXtreamVODPlayURL("portal.example.com", "https://cdn.example.com/ok.mp4", prefix, "42", "mkv"); got != "https://cdn.example.com/ok.mp4" {
		t.Errorf("valid public HTTPS direct_source should be accepted, got %q", got)
	}
}

func TestXtreamFetchSeriesAndSeriesInfo(t *testing.T) {
	const directEpisode = "https://video.example.test/season-3.mp4"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "":
			fmt.Fprintf(w, `{"user_info":{"auth":"TrUe","status":"Active"},"server_info":{"url":%q,"server_protocol":"http"}}`, r.Host)
		case "get_series_categories":
			_, _ = w.Write([]byte(`[{"category_id":"5","category_name":"Drama"}]`))
		case "get_series":
			_, _ = w.Write([]byte(`[
				{
					"series_id": 500,
					"name": "Dark",
					"category_id": "5",
					"cover": "covers/dark.jpg",
					"plot": "Time travel mystery",
					"cast": "Louis Hofmann",
					"genre": "Sci-Fi / Thriller",
					"releaseDate": "2017-12-01",
					"rating": "8.7"
				}
			]`))
		case "get_series_info":
			switch q.Get("series_id") {
			case "500":
				_, _ = w.Write([]byte(strings.ReplaceAll(`{
					"seasons": {
						"2": {"season_number": 2, "name": "Season 2", "cover": "covers/dark-s2.jpg"},
						"9": {"season_number": 1, "name": "Season 1", "cover": "covers/dark-s1.jpg"}
					},
					"info": {"name": "Dark", "cover": "covers/dark.jpg", "plot": "Time travel mystery", "rating": "8.7"},
					"episodes": {
						"2": {"id": "202", "episode_num": 2, "title": "Dark Matter", "container_extension": "mkv", "info": {"duration": "00:54:00", "plot": "LONG-METADATA"}},
						"1": {
							"2": {"id": "102", "episode_num": 2, "title": "Lies", "container_extension": "mp4", "info": {"duration_secs": 2700}},
							"5": {"id": "101", "episode_num": 1, "title": "Secrets", "container_extension": "bad/ext", "info": {"duration": "00:51:10", "movie_image": "covers/e1.jpg"}}
						}
					}
				}`, "LONG-METADATA", longVODMetadataFixture())))
			case "501":
				// Array-of-arrays episodes shape supported by some panels.
				_, _ = w.Write([]byte(`{
					"info": {"name": "Mini Series"},
					"episodes": [
						[
							{"id": "901", "season": 1, "episode_num": 1, "title": "Part 1", "container_extension": "ts"}
						]
					]
				}`))
			case "502":
				fmt.Fprintf(w, `{"episodes":{"3":{"episode_num":1,"title":"Premiere","direct_source":%q}}}`, directEpisode)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &model.Config{
		ID:        "xtream-series-1",
		Type:      model.ConfigTypeXtream,
		RemoteURL: srv.URL,
		Username:  "bob",
		Password:  "pass123",
	}

	catalog, err := FetchXtreamSeries(context.Background(), srv.Client(), cfg)
	if err != nil {
		t.Fatalf("FetchXtreamSeries error: %v", err)
	}
	if len(catalog.Items) != 1 || catalog.Items[0].SeriesID != "500" || catalog.Items[0].Name != "Dark" || catalog.Items[0].Cast != "Louis Hofmann" {
		t.Fatalf("unexpected series catalog: %+v", catalog)
	}
	if catalog.Items[0].Cover != srv.URL+"/covers/dark.jpg" {
		t.Fatalf("series cover = %q, want %q", catalog.Items[0].Cover, srv.URL+"/covers/dark.jpg")
	}

	info, err := FetchXtreamSeriesInfo(context.Background(), srv.Client(), cfg, "500")
	if err != nil {
		t.Fatalf("FetchXtreamSeriesInfo error: %v", err)
	}
	if len(info.Seasons) != 2 || info.Seasons[0].SeasonNumber != 1 || info.Seasons[1].SeasonNumber != 2 {
		t.Fatalf("expected sorted seasons [1, 2], got %+v", info.Seasons)
	}
	assertLimitedVODMetadata(t, info.Seasons[1].Episodes[0].Channel, model.KeyVODPlot)
	s1 := info.Seasons[0]
	if len(s1.Episodes) != 2 || s1.Episodes[0].EpisodeNum != 1 || s1.Episodes[1].EpisodeNum != 2 {
		t.Fatalf("expected sorted S1 episodes [1, 2], got %+v", s1.Episodes)
	}
	ep1 := s1.Episodes[0]
	if ep1.Channel.URL() != srv.URL+"/series/bob/pass123/101.mp4" {
		t.Fatalf("ep1 URL = %q", ep1.Channel.URL())
	}
	if !ep1.Channel.IsMediaVOD() || ep1.Channel.MediaDuration() != (51*60+10)*time.Second {
		t.Fatalf("ep1 VOD/duration mismatch: vod=%v dur=%v", ep1.Channel.IsMediaVOD(), ep1.Channel.MediaDuration())
	}
	if ep1.Cover != srv.URL+"/covers/e1.jpg" {
		t.Fatalf("ep1 cover = %q", ep1.Cover)
	}
	ep2 := s1.Episodes[1]
	if ep2.Channel.MediaDuration() != 2700*time.Second || ep2.Cover != srv.URL+"/covers/dark-s1.jpg" {
		t.Fatalf("ep2 duration/cover fallback mismatch: dur=%v cover=%q", ep2.Channel.MediaDuration(), ep2.Cover)
	}

	infoArr, err := FetchXtreamSeriesInfo(context.Background(), srv.Client(), cfg, "501")
	if err != nil {
		t.Fatalf("FetchXtreamSeriesInfo array shape error: %v", err)
	}
	if len(infoArr.Seasons) != 1 || len(infoArr.Seasons[0].Episodes) != 1 || !strings.HasSuffix(infoArr.Seasons[0].Episodes[0].Channel.URL(), "/series/bob/pass123/901.ts") {
		t.Fatalf("unexpected array-shaped series info: %+v", infoArr)
	}

	infoDirect, err := FetchXtreamSeriesInfo(context.Background(), srv.Client(), cfg, "502")
	if err != nil {
		t.Fatal(err)
	}
	if len(infoDirect.Seasons) != 1 || infoDirect.Seasons[0].SeasonNumber != 3 || len(infoDirect.Seasons[0].Episodes) != 1 {
		t.Fatalf("unexpected direct-source season: %+v", infoDirect.Seasons)
	}
	if got := infoDirect.Seasons[0].Episodes[0].Channel.URL(); got != directEpisode {
		t.Fatalf("direct-source episode URL = %q, want %q", got, directEpisode)
	}
}

func TestXtreamVODAndSeriesBoundsAndCredentialRedaction(t *testing.T) {
	// Verify /movie/ and /series/ paths are redacted by ScrubURLError.
	for _, raw := range []string{
		"https://panel.example.com/movie/secretUser/secretPass/123.mp4",
		"https://panel.example.com/panel/series/secretUser/secretPass/456.mkv",
	} {
		err := ScrubURLError(&url.Error{Op: "Get", URL: raw, Err: errors.New("boom")})
		if strings.Contains(err.Error(), "secretUser") || strings.Contains(err.Error(), "secretPass") {
			t.Fatalf("ScrubURLError leaked credentials for %q: %v", raw, err)
		}
		if !strings.Contains(err.Error(), "REDACTED/REDACTED") {
			t.Fatalf("ScrubURLError did not redact path for %q: %v", raw, err)
		}
	}

	// Verify entry count cap on VOD streaming decoder.
	xc := &XtreamClient{Username: "u", Password: "p"}
	body := `[{"stream_id":1,"name":"A"},{"stream_id":2,"name":"B"},{"stream_id":3,"name":"C"}]`
	if _, _, err := xc.decodeVODStreams(strings.NewReader(body), "https://p.example", "https://p.example", "https://p.example/player_api.php", nil, 2, 1<<20, "p.example"); err == nil {
		t.Fatal("expected maxEntries cap error on decodeVODStreams")
	}
	seriesBody := `[{"series_id":1,"name":"S1"},{"series_id":2,"name":"S2"}]`
	if _, _, err := xc.decodeSeriesCatalog(strings.NewReader(seriesBody), "https://p.example/player_api.php", nil, 1, 1<<20); err == nil {
		t.Fatal("expected maxEntries cap error on decodeSeriesCatalog")
	}

	// Verify cancelled context does not leak credentials in error message.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	xc2 := &XtreamClient{ServerURL: "https://panel.example.com", Username: "myuser", Password: "mypassword123"}
	_, err := xc2.FetchVOD(ctx)
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if strings.Contains(err.Error(), "myuser") || strings.Contains(err.Error(), "mypassword123") {
		t.Fatalf("error leaked credentials: %v", err)
	}
}

func TestXtreamVODSeriesEntryIDNamespaceAndPanelScopedMediaID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "":
			fmt.Fprintf(w, `{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":%q,"server_protocol":"http"}}`, r.Host)
		case "get_vod_categories", "get_series_categories":
			_, _ = w.Write([]byte(`[]`))
		case "get_vod_streams":
			_, _ = w.Write([]byte(`[
				{"stream_id":10,"name":"Dune","container_extension":"mkv"},
				{"stream_id":10,"name":"Dune (alternate)","container_extension":"mp4"}
			]`))
		case "get_series":
			_, _ = w.Write([]byte(`[{"series_id":"500","name":"Dark"}]`))
		case "get_series_info":
			_, _ = w.Write([]byte(`{"info":{"name":"Dark"},"episodes":{"1":[{"id":"101","episode_num":1,"container_extension":"mp4"}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	makeCfg := func(id, path, user, pass string) *model.Config {
		return &model.Config{
			ID:        id,
			Type:      model.ConfigTypeXtream,
			RemoteURL: srv.URL + path,
			Username:  user,
			Password:  pass,
		}
	}
	type mediaIDs struct {
		vodEntry, vodMedia, epEntry, epMedia string
	}
	fetchIDs := func(cfg *model.Config) mediaIDs {
		t.Helper()
		vod, err := FetchXtreamVOD(context.Background(), srv.Client(), cfg)
		if err != nil {
			t.Fatalf("FetchXtreamVOD(%s): %v", cfg.ID, err)
		}
		if len(vod.Items) != 2 {
			t.Fatalf("FetchXtreamVOD(%s) returned %d items, want 2", cfg.ID, len(vod.Items))
		}
		if got := vod.Items[1].EntryID(); got != "xvod:10#1" {
			t.Fatalf("duplicate Xtream VOD EntryID = %q, want xvod:10#1", got)
		}
		info, err := FetchXtreamSeriesInfo(context.Background(), srv.Client(), cfg, "500")
		if err != nil {
			t.Fatalf("FetchXtreamSeriesInfo(%s): %v", cfg.ID, err)
		}
		if len(info.Seasons) != 1 || len(info.Seasons[0].Episodes) != 1 {
			t.Fatalf("FetchXtreamSeriesInfo(%s) returned unexpected seasons: %+v", cfg.ID, info.Seasons)
		}
		return mediaIDs{
			vodEntry: vod.Items[0].EntryID(),
			vodMedia: vod.Items[0].MediaID(),
			epEntry:  info.Seasons[0].Episodes[0].Channel.EntryID(),
			epMedia:  info.Seasons[0].Episodes[0].Channel.MediaID(),
		}
	}

	panelA := fetchIDs(makeCfg("a", "/panelA", "alice", "secret-one"))
	if panelA.vodEntry != "xvod:10" {
		t.Fatalf("VOD EntryID = %q, want xvod:10 (must not share Live sid namespace)", panelA.vodEntry)
	}
	if !strings.HasPrefix(panelA.epEntry, "xep:") {
		t.Fatalf("episode EntryID = %q, want xep: prefix", panelA.epEntry)
	}
	if !strings.Contains(panelA.vodMedia, "/panelA") || !strings.HasPrefix(panelA.vodMedia, "xtream-vod:") {
		t.Fatalf("VOD MediaID %q must carry the normalized panel base path", panelA.vodMedia)
	}
	if strings.Contains(panelA.vodMedia, "alice") || strings.Contains(panelA.vodMedia, "secret-one") {
		t.Fatalf("VOD MediaID %q leaked the account name or password", panelA.vodMedia)
	}

	// A different panel path on the same host, and a different account on the
	// same panel, must not share playback identities.
	panelB := fetchIDs(makeCfg("b", "/panelB", "alice", "secret-one"))
	userB := fetchIDs(makeCfg("c", "/panelA", "bob", "secret-one"))
	if panelA.vodMedia == panelB.vodMedia || panelA.vodMedia == userB.vodMedia {
		t.Fatalf("MediaID collides across panels/accounts: A=%q B=%q userB=%q", panelA.vodMedia, panelB.vodMedia, userB.vodMedia)
	}
	if panelA.epMedia == panelB.epMedia || panelA.epMedia == userB.epMedia {
		t.Fatalf("episode MediaID collides across panels/accounts: A=%q B=%q userB=%q", panelA.epMedia, panelB.epMedia, userB.epMedia)
	}

	// A password rotation for the same account must preserve resume checkpoints.
	rotated := fetchIDs(makeCfg("d", "/panelA", "alice", "secret-two"))
	if rotated.vodMedia != panelA.vodMedia || rotated.epMedia != panelA.epMedia {
		t.Fatalf("password rotation changed MediaID: before=%q/%q after=%q/%q", panelA.vodMedia, panelA.epMedia, rotated.vodMedia, rotated.epMedia)
	}
}

func TestXtreamCatalogRootDialects(t *testing.T) {
	xc := &XtreamClient{Username: "u", Password: "p"}
	base := "https://panel.example.com"
	logoBase := base + "/player_api.php"

	for _, body := range []string{`{}`, ` {} `, `[]`, ` `, `null`} {
		items, usedCats, err := xc.decodeVODStreams(strings.NewReader(body), base, base, logoBase, nil, 10, 1<<20, "panel.example.com")
		if err != nil {
			t.Fatalf("decodeVODStreams(%q) = %v, want empty catalog", body, err)
		}
		if len(items) != 0 || len(usedCats) != 0 {
			t.Fatalf("decodeVODStreams(%q) returned items=%d cats=%d, want empty", body, len(items), len(usedCats))
		}
		series, seriesCats, err := xc.decodeSeriesCatalog(strings.NewReader(body), logoBase, nil, 10, 1<<20)
		if err != nil {
			t.Fatalf("decodeSeriesCatalog(%q) = %v, want empty catalog", body, err)
		}
		if len(series) != 0 || len(seriesCats) != 0 {
			t.Fatalf("decodeSeriesCatalog(%q) returned items=%d cats=%d, want empty", body, len(series), len(seriesCats))
		}
	}

	for _, body := range []string{`{"error":"boom"}`, `{"user_info":{"auth":0}}`, `{"js":"Authorization failed."}`, `{}{}`, `{} trailing`, `{"data":[]`, `null{}`, `{"1":5}`} {
		if _, _, err := xc.decodeVODStreams(strings.NewReader(body), base, base, logoBase, nil, 10, 1<<20, "panel.example.com"); err == nil {
			t.Fatalf("decodeVODStreams(%q) accepted a nonempty/malformed object", body)
		}
		if _, _, err := xc.decodeSeriesCatalog(strings.NewReader(body), logoBase, nil, 10, 1<<20); err == nil {
			t.Fatalf("decodeSeriesCatalog(%q) accepted a nonempty/malformed object", body)
		}
	}
}

func TestXtreamSparseCatalogsPreserveOrderAndLimits(t *testing.T) {
	xc := &XtreamClient{Username: "u", Password: "p"}
	const base = "https://panel.example.com"
	const vodBody = `{"7":{"stream_id":12,"container_extension":"mp4"},"2":{"stream_id":19,"container_extension":"mkv"}}`
	const seriesBody = `{"5":{"series_id":500,"name":"First"},"8":{"series_id":"901","name":"Second"}}`
	vod, _, err := xc.decodeVODStreams(strings.NewReader(vodBody), base, base, base, nil, 2, 1<<20, "panel.example.com")
	if err != nil || len(vod) != 2 || vod[0][model.KeyStreamID] != "12" || vod[1][model.KeyStreamID] != "19" {
		t.Fatalf("sparse VOD catalog = %v, %v", vod, err)
	}
	series, _, err := xc.decodeSeriesCatalog(strings.NewReader(seriesBody), base, nil, 2, 1<<20)
	if err != nil || len(series) != 2 || series[0].SeriesID != "500" || series[1].SeriesID != "901" {
		t.Fatalf("sparse series catalog = %v, %v", series, err)
	}
	if _, _, err := xc.decodeVODStreams(strings.NewReader(vodBody), base, base, base, nil, 1, 1<<20, "panel.example.com"); err == nil {
		t.Fatal("sparse VOD catalog exceeded entry cap")
	}
	if _, _, err := xc.decodeSeriesCatalog(strings.NewReader(seriesBody), base, nil, 1, 1<<20); err == nil {
		t.Fatal("sparse series catalog exceeded entry cap")
	}
}

func TestCredentialRedactionUsesTerminalProviderRoute(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"https://panel.example.com/movie/xtream/live/secretUser/secretPass/123.ts", "/movie/xtream/live/REDACTED/REDACTED/123.ts"},
		{"https://panel.example.com/series/remote/series/secretUser/secretPass/9.mkv", "/series/remote/series/REDACTED/REDACTED/9.mkv"},
		{"https://panel.example.com/movie/secretUser/secretPass/123.mp4", "/movie/REDACTED/REDACTED/123.mp4"},
		{"https://panel.example.com/panel/live/secretUser/secretPass/7.ts", "/panel/live/REDACTED/REDACTED/7.ts"},
		{"https://panel.example.com/movie/series/secretPass/123.mp4", "/movie/REDACTED/REDACTED/123.mp4"},
		{"https://panel.example.com/portal/movie/movie/secretPass/123.mp4", "/portal/movie/REDACTED/REDACTED/123.mp4"},
		{"https://panel.example.com/series/panel/series/live/secretPass/9", "/series/panel/series/REDACTED/REDACTED/9"},
		{"https://panel.example.com/series/panel/live/timeshift/secretPass/7.ts", "/series/panel/live/REDACTED/REDACTED/7.ts"},
		{"https://panel.example.com/movie/panel/timeshift/series/secretPass/30/2026-12-03%3A15-04/7.ts", "/movie/panel/timeshift/REDACTED/REDACTED/30/2026-12-03%3A15-04/7.ts"},
		{"https://panel.example.com/timeshift/panel/movie/movie/secretPass/123.mp4", "/timeshift/panel/movie/REDACTED/REDACTED/123.mp4"},
		{"https://panel.example.com/movie/%73eries/secretPass%ZZ/123.mp4", "/movie/REDACTED/REDACTED/123.mp4"},
	}
	for _, tc := range cases {
		err := ScrubURLError(&url.Error{Op: "Get", URL: tc.raw, Err: errors.New("boom")})
		msg := err.Error()
		if strings.Contains(msg, "secretUser") || strings.Contains(msg, "secretPass") {
			t.Fatalf("ScrubURLError leaked credentials for %q: %v", tc.raw, msg)
		}
		if got := err.(*url.Error).URL; got != "https://panel.example.com"+tc.want {
			t.Fatalf("ScrubURLError(%q) = %v, want route %q redacted", tc.raw, msg, tc.want)
		}
	}
}

const vodMetadataFixtureBytes = 8 << 10

func longVODMetadataFixture() string {
	return "x" + strings.Repeat("界", vodMetadataFixtureBytes/3+1)
}

func assertLimitedVODMetadata(t *testing.T, ch model.Channel, keys ...string) {
	t.Helper()
	// The next three-byte rune crosses 8192, so the cutoff leaves one unused byte.
	want := longVODMetadataFixture()[:vodMetadataFixtureBytes-1]
	for _, key := range keys {
		if got := ch[key]; got != want {
			t.Errorf("%s: got %d bytes, want exactly %d bytes of the original UTF-8 text", key, len(got), len(want))
		}
	}
}

func TestPanelDurationSecondsRejectsOverflow(t *testing.T) {
	for _, raw := range []string{
		"9223372036854775807:0:0",
		"9223372036854775807:0",
		"0:9223372036854775807",
		fmt.Sprintf("%d:%d", maxPanelDurationSec/60, maxPanelDurationSec%60+1),
	} {
		if got := parseDurationSeconds(raw); got != 0 {
			t.Errorf("parseDurationSeconds(%q) = %d, want 0", raw, got)
		}
	}
	atLimit := fmt.Sprintf("%d:%d", maxPanelDurationSec/60, maxPanelDurationSec%60)
	if got := parseDurationSeconds(atLimit); got != maxPanelDurationSec {
		t.Errorf("parseDurationSeconds(%q) = %d, want %d", atLimit, got, maxPanelDurationSec)
	}
}

func TestXtreamSeriesInfoBudgetsAndFallbackTitle(t *testing.T) {
	name := strings.Repeat("剧", 4096)
	raw := []byte(fmt.Sprintf(`{"info":{"name":%q},"seasons":[{"season_number":1}],"episodes":{"1":[{"id":"1"},{"id":"2"}]}}`, name))
	x := &XtreamClient{Username: "u", Password: "p"}
	const base = "https://example.test"
	for _, tc := range []struct {
		name    string
		entries int
		bytes   int64
	}{
		{"season entries", 0, maxCatalogParsedBytes},
		{"season bytes", 3, 127},
		{"cumulative entries", 2, maxCatalogParsedBytes},
		{"cumulative bytes", 3, 26 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := x.decodeSeriesInfo(raw, base, base, "example.test", "show", tc.entries, tc.bytes)
			var detail *XtreamError
			if got != nil || !errors.Is(err, errPlaylistTooLarge) || !errors.As(err, &detail) ||
				detail.Kind != model.ErrKindInvalidContent || detail.Reason != XtreamReasonIncompatibleData {
				t.Fatalf("expected a series size error, got %v", err)
			}
		})
	}

	got, err := x.decodeSeriesInfo(raw, base, base, "example.test", "show", 3, maxCatalogParsedBytes)
	if err != nil {
		t.Fatal(err)
	}
	wantName := model.LimitVODMetadata(name)
	if got.Series.Name != wantName || got.Seasons[0].Episodes[1].Title != wantName+" S01E02" {
		t.Fatal("series metadata or fallback title was not bounded")
	}
}

func TestXtreamIntegerRejectsOverflow(t *testing.T) {
	for _, raw := range []string{`9223372036854775808`, `-9223372036854775809`, `"9223372036854775808"`, `"-9223372036854775809"`, `1e40`, `1.5`} {
		if got := xtreamInteger(ojson.Parse(raw)); got != 0 {
			t.Errorf("xtreamInteger(%s) = %d, want 0", raw, got)
		}
	}
}

func TestXtreamSeriesInfoPreservesSeasonZeroAndFallsBackInvalidToOne(t *testing.T) {
	raw := []byte(`{
		"info": {"name": "Galaxy Quest", "cover": "https://example.test/series.jpg"},
		"seasons": [
			{"season_number": 0, "name": "Specials", "cover": "https://example.test/s0.jpg"},
			{"season_number": 1, "name": "Season 1", "cover": "https://example.test/s1.jpg"},
			{"season_number": -1, "name": "Invalid", "cover": "https://example.test/bad.jpg"}
		],
		"episodes": {
			"0": [
				{"id": "10", "episode_num": 1, "season": 0, "title": "Holiday Special", "container_extension": "mp4"},
				{"id": "11", "episode_num": 2, "title": "Behind The Scenes", "container_extension": "mp4"}
			],
			"1": [
				{"id": "20", "episode_num": 1, "season": 1, "title": "Pilot", "container_extension": "mp4"}
			],
			"invalid": [
				{"id": "21", "episode_num": 2, "title": "Missing Season Fallback", "container_extension": "mp4"}
			],
			"-2": [
				{"id": "22", "episode_num": 3, "season": -1, "title": "Negative Season Fallback", "container_extension": "mp4"}
			]
		}
	}`)

	x := &XtreamClient{Username: "u", Password: "p"}
	const base = "https://example.test"
	info, err := x.decodeSeriesInfo(raw, base, base, "example.test", "series-42", maxCatalogEntries, maxCatalogParsedBytes)
	if err != nil {
		t.Fatalf("decodeSeriesInfo: %v", err)
	}
	if len(info.Seasons) != 2 {
		t.Fatalf("got %d seasons, want 2: %+v", len(info.Seasons), info.Seasons)
	}

	s0 := info.Seasons[0]
	if s0.SeasonNumber != 0 || s0.Name != "Specials" || s0.Cover != "https://example.test/s0.jpg" {
		t.Fatalf("season 0 metadata = %+v, want SeasonNumber=0 Name=Specials Cover=s0.jpg", s0)
	}
	if len(s0.Episodes) != 2 {
		t.Fatalf("season 0 episodes = %d, want 2: %+v", len(s0.Episodes), s0.Episodes)
	}
	for i, ep := range s0.Episodes {
		if ep.Season != 0 {
			t.Errorf("season 0 episode[%d] Season = %d, want 0", i, ep.Season)
		}
		if ep.Cover != "https://example.test/s0.jpg" {
			t.Errorf("season 0 episode[%d] Cover = %q, want season 0 cover", i, ep.Cover)
		}
	}
	if s0.Episodes[0].Title != "Holiday Special" || s0.Episodes[1].Title != "Behind The Scenes" {
		t.Fatalf("season 0 episode titles = %q, %q", s0.Episodes[0].Title, s0.Episodes[1].Title)
	}

	s1 := info.Seasons[1]
	if s1.SeasonNumber != 1 || s1.Name != "Season 1" || s1.Cover != "https://example.test/s1.jpg" {
		t.Fatalf("season 1 metadata = %+v, want SeasonNumber=1 Name=Season 1 Cover=s1.jpg", s1)
	}
	if len(s1.Episodes) != 3 {
		t.Fatalf("season 1 episodes = %d, want 3 (season 1 + 2 invalid fallbacks): %+v", len(s1.Episodes), s1.Episodes)
	}
	for i, ep := range s1.Episodes {
		if ep.Season != 1 {
			t.Errorf("season 1 episode[%d] Season = %d, want 1", i, ep.Season)
		}
	}

	t.Run("ArrayOfArraysHonorsAdvertisedSeasonZero", func(t *testing.T) {
		arrRaw := `{
			"info": {"name": "Array Show"},
			"seasons": [
				{"season_number": 0, "name": "Specials"},
				{"season_number": 1, "name": "Season 1"}
			],
			"episodes": [
				[{"id": "sp1", "episode_num": 1, "title": "OVA 1", "container_extension": "mp4"}],
				[{"id": "ep1", "episode_num": 1, "title": "Episode 1", "container_extension": "mp4"},
				 {"id": "ep2", "season": 2, "episode_num": 1, "title": "Explicit S2", "container_extension": "mp4"}]
			]
		}`
		arrInfo, err := x.decodeSeriesInfo([]byte(arrRaw), base, base, "example.test", "s-arr", maxCatalogEntries, maxCatalogParsedBytes)
		if err != nil {
			t.Fatalf("decodeSeriesInfo(array) failed: %v", err)
		}
		if len(arrInfo.Seasons) != 3 {
			t.Fatalf("got %d seasons, want 3 (0, 1, 2): %+v", len(arrInfo.Seasons), arrInfo.Seasons)
		}
		if arrInfo.Seasons[0].SeasonNumber != 0 || arrInfo.Seasons[0].Name != "Specials" || arrInfo.Seasons[0].Episodes[0].Title != "OVA 1" {
			t.Fatalf("season 0 = %+v", arrInfo.Seasons[0])
		}
		if arrInfo.Seasons[1].SeasonNumber != 1 || arrInfo.Seasons[1].Name != "Season 1" || arrInfo.Seasons[1].Episodes[0].Title != "Episode 1" {
			t.Fatalf("season 1 = %+v", arrInfo.Seasons[1])
		}
		if arrInfo.Seasons[2].SeasonNumber != 2 || arrInfo.Seasons[2].Episodes[0].Title != "Explicit S2" {
			t.Fatalf("season 2 = %+v", arrInfo.Seasons[2])
		}
	})

	t.Run("ArrayOfArraysWithPartialMetadataKeepsOneBasedFallback", func(t *testing.T) {
		arrRaw := `{
			"info": {"name": "Partial Meta Show"},
			"seasons": [
				{"season_number": 2, "name": "Season 2"}
			],
			"episodes": [
				[{"id": "e1", "episode_num": 1, "title": "First Group", "container_extension": "mp4"}],
				[{"id": "e2", "episode_num": 1, "title": "Second Group", "container_extension": "mp4"}]
			]
		}`
		arrInfo, err := x.decodeSeriesInfo([]byte(arrRaw), base, base, "example.test", "s-partial", maxCatalogEntries, maxCatalogParsedBytes)
		if err != nil {
			t.Fatalf("decodeSeriesInfo(partial array) failed: %v", err)
		}
		if len(arrInfo.Seasons) != 2 || arrInfo.Seasons[0].SeasonNumber != 1 || arrInfo.Seasons[1].SeasonNumber != 2 {
			t.Fatalf("partial metadata seasons = %+v, want [1, 2]", arrInfo.Seasons)
		}
	})

	t.Run("ArrayOfArraysWithContradictingMetadataOrderKeepsOneBasedFallback", func(t *testing.T) {
		arrRaw := `{
			"info": {"name": "Reversed Meta Show"},
			"seasons": [
				{"season_number": 2, "name": "Season 2"},
				{"season_number": 1, "name": "Season 1"}
			],
			"episodes": [
				[{"id": "e1", "season": 1, "episode_num": 1, "title": "S1E1", "container_extension": "mp4"}],
				[{"id": "e2", "episode_num": 1, "title": "S2E1 Untagged", "container_extension": "mp4"}]
			]
		}`
		arrInfo, err := x.decodeSeriesInfo([]byte(arrRaw), base, base, "example.test", "s-rev", maxCatalogEntries, maxCatalogParsedBytes)
		if err != nil {
			t.Fatalf("decodeSeriesInfo(reversed meta) failed: %v", err)
		}
		if len(arrInfo.Seasons) != 2 || arrInfo.Seasons[0].SeasonNumber != 1 || arrInfo.Seasons[1].SeasonNumber != 2 {
			t.Fatalf("reversed metadata seasons = %+v, want [1, 2]", arrInfo.Seasons)
		}
		if arrInfo.Seasons[0].Episodes[0].Title != "S1E1" || arrInfo.Seasons[1].Episodes[0].Title != "S2E1 Untagged" {
			t.Fatalf("episodes misassigned: s1=%+v s2=%+v", arrInfo.Seasons[0].Episodes, arrInfo.Seasons[1].Episodes)
		}
	})
}
