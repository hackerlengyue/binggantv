package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestStalkerFetchVODAndCreateLink(t *testing.T) {
	var lastCreateType, lastCreateCmd string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "handshake":
			_, _ = w.Write([]byte(`{"js":{"token":"tok-vod-1"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_categories":
			if q.Get("type") != "vod" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(`{"js":[{"id":"*","title":"All"},{"id":"1","title":"Movies"},{"id":"2","title":"Docs"}]}`))
		case "get_ordered_list":
			if q.Get("type") != "vod" {
				http.NotFound(w, r)
				return
			}
			switch q.Get("p") {
			case "1":
				_, _ = w.Write([]byte(strings.ReplaceAll(`{"js":{"total_items":2,"max_page_items":1,"data":[
					{
						"id":"10",
						"name":"Interstellar",
						"cmd":"/media/file_10.mpg",
						"category_id":"1",
						"screenshot_uri":"/posters/interstellar.jpg",
						"description":"LONG-METADATA",
						"year":"2014",
						"rating_imdb":"LONG-METADATA","added":"LONG-METADATA",
						"time":"169"
					}
				]}}`, "LONG-METADATA", longVODMetadataFixture())))
			case "2":
				_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":1,"data":[
					{
						"id":"11",
						"name":"Planet Earth",
						"cmd":"ffmpeg https://cdn.example.com/planet.mp4",
						"category_id":"2",
						"screenshot_uri":"https://cdn.example.com/planet.jpg",
						"year":"2006",
						"rating_kinopoisk":"9.2",
						"time":9223372036854775807
					}
				]}}`))
			default:
				_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":1,"data":[]}}`))
			}
		case "create_link":
			lastCreateType = q.Get("type")
			lastCreateCmd = q.Get("cmd")
			switch q.Get("type") {
			case "vod":
				fmt.Fprintf(w, `{"js":{"cmd":"ffmpeg %s/stream/vod_10.mp4"}}`, "http://"+r.Host)
			case "itv":
				fmt.Fprintf(w, `{"js":{"cmd":"ffmpeg %s/stream/live_1.ts"}}`, "http://"+r.Host)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &model.Config{
		ID:        "stalker-vod-1",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL + "/c",
		Password:  "00:1A:79:11:22:33",
	}
	res, err := FetchStalkerVOD(context.Background(), srv.Client(), cfg)
	if err != nil {
		t.Fatalf("FetchStalkerVOD error: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("got %d Stalker VOD items, want 2", len(res.Items))
	}
	if strings.Join(res.Categories, "|") != "Movies|Docs" {
		t.Fatalf("Categories = %v, want [Movies Docs]", res.Categories)
	}

	m0 := res.Items[0]
	assertLimitedVODMetadata(t, m0, model.KeyVODPlot, model.KeyVODRating, model.KeyVODAdded)
	if !m0.IsMediaVOD() || m0[model.KeyStalkerMediaType] != "vod" || m0[model.KeyStalkerCmd] != "/media/file_10.mpg" {
		t.Fatalf("unexpected m0 Stalker VOD fields: %+v", m0)
	}
	if m0[model.KeyStalkerPortal] != cfg.RemoteURL || m0[model.KeyStalkerMAC] != "00:1A:79:11:22:33" {
		t.Fatalf("missing portal/MAC on m0: %+v", m0)
	}
	if m0.TvgLogo() != srv.URL+"/posters/interstellar.jpg" || m0[model.KeyVODYear] != "2014" {
		t.Fatalf("unexpected m0 artwork/meta: logo=%q rating=%q year=%q", m0.TvgLogo(), m0[model.KeyVODRating], m0[model.KeyVODYear])
	}
	if m0.MediaDuration() != 169*time.Minute {
		t.Fatalf("m0 MediaDuration = %v, want 169m", m0.MediaDuration())
	}
	if got := res.Items[1][model.KeyMediaDurationSec]; got != "" {
		t.Errorf("out-of-range duration was stored: %q", got)
	}
	// VOD ids are namespaced away from the Live "sid:<id>" seed so a portal that
	// auto-increments itv.id and video.id from the same sequence cannot alias.
	if m0.EntryID() != "svod:10" || res.Items[1].EntryID() != "svod:11" {
		t.Fatalf("unexpected Stalker VOD EntryIDs: %q / %q", m0.EntryID(), res.Items[1].EntryID())
	}

	sc, err := NewStalkerClientForConfig(srv.Client(), cfg)
	if err != nil {
		t.Fatalf("NewStalkerClientForConfig error: %v", err)
	}
	resolvedVOD, err := sc.CreateLinkForMedia(context.Background(), m0[model.KeyStalkerCmd], "vod", "")
	if err != nil {
		t.Fatalf("CreateLinkForMedia(vod) error: %v", err)
	}
	if lastCreateType != "vod" || lastCreateCmd != "/media/file_10.mpg" || !strings.HasSuffix(resolvedVOD, "/stream/vod_10.mp4") {
		t.Fatalf("unexpected VOD create_link: type=%q cmd=%q resolved=%q", lastCreateType, lastCreateCmd, resolvedVOD)
	}

	// Legacy live CreateLink stays 100% backward compatible (type=itv).
	resolvedLive, err := sc.CreateLink(context.Background(), "ffrt http://example.com/ch1")
	if err != nil {
		t.Fatalf("CreateLink(itv) error: %v", err)
	}
	if lastCreateType != "itv" || !strings.HasSuffix(resolvedLive, "/stream/live_1.ts") {
		t.Fatalf("unexpected ITV create_link: type=%q resolved=%q", lastCreateType, resolvedLive)
	}
}

func TestStalkerFetchSeriesEmbeddedArrayAndNestedSeasons(t *testing.T) {
	var gotSeriesCalls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "handshake":
			_, _ = w.Write([]byte(`{"js":{"token":"tok-series-1"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_categories":
			_, _ = w.Write([]byte(`{"js":{"0":{"id":"*","title":"All"},"9":{"id":"9","title":"Crime"}}}`))
		case "get_ordered_list":
			movieID := q.Get("movie_id")
			seasonID := q.Get("season_id")
			switch {
			case movieID == "":
				_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":14,"data":{
					"1": {
						"id":"77",
						"name":"Breaking Bad",
						"category_id":"9",
						"screenshot_uri":"/posters/bb.jpg",
						"description":"Chemistry teacher",
						"actors":"Bryan Cranston",
						"year":"2008",
						"rating_imdb":"9.5"
					},
					"3": {
						"id":"88",
						"name":"Nested Show",
						"category_id":"9"
					}
				}}}`))
			case movieID == "77" && seasonID == "":
				// Pattern A1: seasons carry embedded `series: [1, 2, 3]` episode numbers.
				_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":14,"data":[
					{"id":"77:2","season_id":48291,"name":"Season 2","cmd":"/media/bb_s2.mpg","series":{"1":2,"5":1}},
					{"id":"77:1","name":"Season 1","cmd":"/media/bb_s1.mpg","series":[1,2,3]}
				]}}`))
			case movieID == "88" && seasonID == "":
				// Pattern A2: season container requires a nested `season_id` request.
				_, _ = w.Write([]byte(`{"js":{"total_items":1,"max_page_items":14,"data":[
					{"id":"s1","name":"Season 1","is_season":true,"season_id":48292}
				]}}`))
			case movieID == "88" && seasonID == "s1":
				_, _ = w.Write([]byte(strings.ReplaceAll(`{"js":{"total_items":2,"max_page_items":14,"data":[
					{"id":"ep2","name":"Episode Two","cmd":"/media/n_ep2.mpg","series_number":2},
					{"id":"ep1","name":"Episode One","cmd":"/media/n_ep1.mpg","description":"LONG-METADATA","series":{"5":1},"time":9223372036854775807}
				]}}`, "LONG-METADATA", longVODMetadataFixture())))
			default:
				_, _ = w.Write([]byte(`{"js":{"total_items":0,"data":[]}}`))
			}
		case "create_link":
			gotSeriesCalls = append(gotSeriesCalls, q.Get("type")+":"+q.Get("cmd")+":"+q.Get("series"))
			if q.Get("cmd") == "/media/bb_s1.mpg" && q.Get("type") == "series" {
				fmt.Fprintf(w, `{"js":{"cmd":"http://%s/play/bb_s1_e%s.mp4"}}`, r.Host, q.Get("series"))
				return
			}
			// Simulate a Ministra portal where type=series returns empty and type=vod resolves it.
			if q.Get("cmd") == "/media/fallback_s1.mpg" {
				if q.Get("type") == "series" {
					_, _ = w.Write([]byte(`{"js":{"cmd":""}}`))
					return
				}
				if q.Get("type") == "vod" {
					fmt.Fprintf(w, `{"js":{"cmd":"http://%s/play/fallback_e%s.mp4"}}`, r.Host, q.Get("series"))
					return
				}
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &model.Config{
		ID:        "stalker-series-1",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL,
		Password:  "00:1A:79:AA:BB:CC",
	}

	catalog, err := FetchStalkerSeries(context.Background(), srv.Client(), cfg)
	if err != nil {
		t.Fatalf("FetchStalkerSeries error: %v", err)
	}
	if len(catalog.Items) != 2 || catalog.Items[0].Name != "Breaking Bad" || catalog.Items[0].Cast != "Bryan Cranston" {
		t.Fatalf("unexpected Stalker series catalog: %+v", catalog)
	}

	if catalog.Items[0].CategoryName != "Crime" {
		t.Fatalf("direct category map was ignored: %+v", catalog.Items[0])
	}

	// Test Pattern A1 (embedded series array and object map).
	infoA1, err := FetchStalkerSeriesInfo(context.Background(), srv.Client(), cfg, catalog.Items[0])
	if err != nil {
		t.Fatalf("FetchStalkerSeriesInfo A1 error: %v", err)
	}
	if len(infoA1.Seasons) != 2 || infoA1.Seasons[0].SeasonNumber != 1 || infoA1.Seasons[1].SeasonNumber != 2 {
		t.Fatalf("expected sorted seasons [1,2], got %+v", infoA1.Seasons)
	}
	if len(infoA1.Seasons[0].Episodes) != 3 || len(infoA1.Seasons[1].Episodes) != 2 {
		t.Fatalf("unexpected episode counts: S1=%d S2=%d", len(infoA1.Seasons[0].Episodes), len(infoA1.Seasons[1].Episodes))
	}
	// Verify episodes sharing the same cmd still have distinct Keys and EntryIDs!
	e1 := infoA1.Seasons[0].Episodes[0].Channel
	e2 := infoA1.Seasons[0].Episodes[1].Channel
	if e1[model.KeyStalkerMediaType] != "series" || e1[model.KeyStalkerSeries] != "1" || e2[model.KeyStalkerSeries] != "2" {
		t.Fatalf("unexpected stalker series attrs: e1=%+v e2=%+v", e1, e2)
	}
	if !e1.IsMediaVOD() || e1.Key() == e2.Key() || e1.EntryID() == e2.EntryID() {
		t.Fatalf("episodes with shared cmd must have distinct Key/EntryID: e1=(%s,%s) e2=(%s,%s)", e1.Key(), e1.EntryID(), e2.Key(), e2.EntryID())
	}

	// Test Pattern A2 (nested season_id fetch).
	infoA2, err := FetchStalkerSeriesInfo(context.Background(), srv.Client(), cfg, catalog.Items[1])
	if err != nil {
		t.Fatalf("FetchStalkerSeriesInfo A2 error: %v", err)
	}
	if len(infoA2.Seasons) != 1 || infoA2.Seasons[0].SeasonNumber != 1 || len(infoA2.Seasons[0].Episodes) != 2 || infoA2.Seasons[0].Episodes[0].EpisodeNum != 1 {
		t.Fatalf("unexpected Pattern A2 series info: %+v", infoA2)
	}

	if ep := infoA2.Seasons[0].Episodes[0]; ep.Duration != "" || ep.Channel[model.KeyMediaDurationSec] != "" {
		t.Error("out-of-range duration was stored for a Stalker episode")
	}
	assertLimitedVODMetadata(t, infoA2.Seasons[0].Episodes[0].Channel, model.KeyVODPlot)

	// Test CreateLinkForMedia with type=series & series=<ep>, plus type=vod fallback.
	sc, _ := NewStalkerClientForConfig(srv.Client(), cfg)
	u1, err := sc.CreateLinkForMedia(context.Background(), "/media/bb_s1.mpg", "series", "2")
	if err != nil || !strings.HasSuffix(u1, "/play/bb_s1_e2.mp4") {
		t.Fatalf("CreateLinkForMedia(series, 2) got %q err=%v", u1, err)
	}
	u2, err := sc.CreateLinkForMedia(context.Background(), "/media/fallback_s1.mpg", "series", "3")
	if err != nil || !strings.HasSuffix(u2, "/play/fallback_e3.mp4") {
		t.Fatalf("CreateLinkForMedia(series fallback to vod) got %q err=%v", u2, err)
	}
	if len(gotSeriesCalls) < 3 || gotSeriesCalls[0] != "series:/media/bb_s1.mpg:2" {
		t.Fatalf("unexpected create_link calls: %v", gotSeriesCalls)
	}
}

func TestStalkerVODPaginationBoundsAndAuthRetry(t *testing.T) {
	var pageRequests atomic.Int32
	var createAttempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "handshake":
			_, _ = w.Write([]byte(`{"js":{"token":"fresh-tok"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_categories":
			_, _ = w.Write([]byte(`{"js":[]}`))
		case "get_ordered_list":
			p := pageRequests.Add(1)
			fmt.Fprintf(w, `{"js":{"total_items":9999,"max_page_items":1,"data":[{"id":"%d","name":"Movie %d","cmd":"/media/m%d.mpg"}]}}`, p, p, p)
		case "create_link":
			if createAttempts.Add(1) == 1 {
				_, _ = w.Write([]byte(`"Authorization failed."`))
				return
			}
			fmt.Fprintf(w, `{"js":{"cmd":"http://%s/vod/ok.mp4"}}`, r.Host)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sc := &StalkerClient{
		PortalURL:     srv.URL,
		MAC:           "00:1A:79:00:00:01",
		Client:        srv.Client(),
		maxMediaPages: 3,
	}
	res, err := sc.FetchVOD(context.Background())
	if err != nil {
		t.Fatalf("FetchVOD bounded pagination error: %v", err)
	}
	if len(res.Items) != 3 || pageRequests.Load() != 3 {
		t.Fatalf("expected bounded 3 pages / 3 items, got items=%d requests=%d", len(res.Items), pageRequests.Load())
	}

	// Verify auth error on CreateLinkForMedia renegotiates session and succeeds.
	link, err := sc.CreateLinkForMedia(context.Background(), "/media/m1.mpg", "vod", "")
	if err != nil || !strings.HasSuffix(link, "/vod/ok.mp4") || createAttempts.Load() != 2 {
		t.Fatalf("expected auth retry on CreateLinkForMedia, link=%q attempts=%d err=%v", link, createAttempts.Load(), err)
	}
}

func TestStalkerRawPageByteAccountingAndSharedMediaBudget(t *testing.T) {
	body := `{"js":{"total_items":1,"max_page_items":1,"data":[{"id":"1","name":"Alpha"}]}}`
	page, err := decodeStalkerRawPage(strings.NewReader(body), 10, 1<<20)
	if err != nil {
		t.Fatalf("decodeStalkerRawPage: %v", err)
	}
	if page.entries != 1 || page.totalItems != 1 || page.maxPageItems != 1 {
		t.Fatalf("unexpected page stats: %+v", page)
	}
	if page.bytes != int64(len(body)) {
		t.Fatalf("page.bytes = %d, want %d (byte budget must reflect consumed body)", page.bytes, len(body))
	}

	const pageBody = `{"js":{"total_items":99,"max_page_items":1,"data":[{"id":"1","name":"Alpha"}]}}`
	var pageCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("action") {
		case "handshake":
			_, _ = w.Write([]byte(`{"js":{"token":"tok"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_ordered_list":
			pageCalls.Add(1)
			_, _ = w.Write([]byte(pageBody))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sc := &StalkerClient{
		PortalURL:     srv.URL,
		MAC:           "00:1A:79:00:00:01",
		Client:        srv.Client(),
		maxMediaPages: 5,
	}
	// A budget sized to exactly one page must stop pagination after it, even
	// though the portal keeps reporting total_items=99.
	budget := &stalkerMediaBudget{entriesLeft: 100, bytesLeft: int64(len(pageBody))}
	raw, err := sc.fetchPaginatedMediaRaw(context.Background(), "?type=vod&action=get_ordered_list", 5, budget)
	if err != nil {
		t.Fatalf("fetchPaginatedMediaRaw page 1: %v", err)
	}
	if len(raw.items) != 1 || pageCalls.Load() != 1 || !raw.incomplete {
		t.Fatalf("byte budget did not bound pagination: items=%d requests=%d incomplete=%v", len(raw.items), pageCalls.Load(), raw.incomplete)
	}
	// The same budget is cumulative across related requests (e.g. nested season
	// queries): an exhausted budget must issue no further request.
	rawAgain, err := sc.fetchPaginatedMediaRaw(context.Background(), "?type=vod&action=get_ordered_list", 5, budget)
	if err != nil {
		t.Fatalf("fetchPaginatedMediaRaw second call: %v", err)
	}
	if len(rawAgain.items) != 0 || pageCalls.Load() != 1 || !rawAgain.incomplete {
		t.Fatalf("shared budget was reset between requests: items=%d requests=%d incomplete=%v", len(rawAgain.items), pageCalls.Load(), rawAgain.incomplete)
	}
}

func TestStalkerObjectPageHonorsArrayLimits(t *testing.T) {
	const body = `{"js":{"total_items":2,"max_page_items":2,"data":{"9":{"id":"first"},"2":{"id":"second"}}}}`
	page, err := decodeStalkerRawPage(strings.NewReader(body), 2, int64(len(body)))
	if err != nil || page.entries != 2 || len(page.items) != 2 || page.totalItems != 2 ||
		page.maxPageItems != 2 || page.bytes != int64(len(body)) || string(page.items[0]) != `{"id":"first"}` {
		t.Fatalf("object page = %+v, %v", page, err)
	}
	if _, err := decodeStalkerRawPage(strings.NewReader(body), 1, int64(len(body))); err == nil {
		t.Fatal("object page exceeded entry cap")
	}
	if _, err := decodeStalkerRawPage(strings.NewReader(body), 2, int64(len(body)-1)); !errors.Is(err, errPlaylistTooLarge) {
		t.Fatalf("object page byte cap error = %v, want %v", err, errPlaylistTooLarge)
	}
}

func TestStalkerSeriesFailedSeasonsConsumeSharedBudget(t *testing.T) {
	const top = `{"js":{"total_items":4,"data":[{"id":"s1"},{"id":"s2"},{"id":"s3"},{"id":"s4","cmd":"/media/s4.mpg","series":[1]}]}}`
	const malformed = `{"js":[{"id":"episode"}]} trailing data`
	for _, tc := range []struct {
		name           string
		remainingBytes int64
		entries        int
		secondPage     string
	}{
		{"bytes", int64(len(malformed) + 64), 100, `{"js":[{"name":"` + strings.Repeat("a", 128) + `"}]}`},
		{"entries", 4096, 6, malformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seasonRequests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				switch q.Get("action") {
				case "handshake":
					_, _ = fmt.Fprint(w, `{"js":{"token":"tok"}}`)
				case "get_profile":
					_, _ = fmt.Fprint(w, `{"js":{"id":"1"}}`)
				case "get_ordered_list":
					season := q.Get("season_id")
					if season != "" {
						seasonRequests.Add(1)
					}
					switch season {
					case "":
						_, _ = fmt.Fprint(w, top)
					case "s1":
						_, _ = fmt.Fprint(w, malformed)
					case "s2":
						_, _ = fmt.Fprint(w, tc.secondPage)
					default:
						_, _ = fmt.Fprint(w, `{"js":[{"id":"ep-3","cmd":"/media/ep3.mpg"}]}`)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			sc := &StalkerClient{PortalURL: srv.URL, MAC: "00:1A:79:00:00:01", Client: srv.Client()}
			budget := &stalkerMediaBudget{entriesLeft: tc.entries, bytesLeft: int64(len(top)) + tc.remainingBytes}
			info, err := sc.fetchSeriesInfo(context.Background(), SeriesItem{SeriesID: "show"}, budget)
			if info != nil || !errors.Is(err, errPlaylistTooLarge) {
				t.Fatalf("expected size error after failed seasons, got %v", err)
			}
			if got := seasonRequests.Load(); got != 2 {
				t.Errorf("nested requests = %d, want 2 before the shared budget runs out", got)
			}
			if !budget.exhausted() {
				t.Errorf("expected an exhausted budget, got %+v", budget)
			}
		})
	}
}

func TestStalkerSeriesFallbackAuthErrorRenegotiatesSession(t *testing.T) {
	var handshakes, seriesCalls, vodCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("action") {
		case "handshake":
			n := handshakes.Add(1)
			fmt.Fprintf(w, `{"js":{"token":"tok-%d"}}`, n)
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "create_link":
			switch r.URL.Query().Get("type") {
			case "series":
				seriesCalls.Add(1)
				_, _ = w.Write([]byte(`{"js":{"cmd":""}}`))
			case "vod":
				if vodCalls.Add(1) == 1 {
					_, _ = w.Write([]byte(`"Authorization failed."`))
					return
				}
				fmt.Fprintf(w, `{"js":{"cmd":"http://%s/play/e2.mp4"}}`, r.Host)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sc := &StalkerClient{PortalURL: srv.URL, MAC: "00:1A:79:00:00:01", Client: srv.Client()}
	link, err := sc.CreateLinkForMedia(context.Background(), "/media/s1.mpg", "series", "2")
	if err != nil {
		t.Fatalf("CreateLinkForMedia should renegotiate on fallback auth error, got %v", err)
	}
	if !strings.HasSuffix(link, "/play/e2.mp4") {
		t.Fatalf("resolved link = %q, want /play/e2.mp4", link)
	}
	if handshakes.Load() != 2 || seriesCalls.Load() != 2 || vodCalls.Load() != 2 {
		t.Fatalf("expected one renegotiation retry, got handshakes=%d series=%d vod=%d", handshakes.Load(), seriesCalls.Load(), vodCalls.Load())
	}
}

func TestStalkerEmbeddedSeriesEpisodeBudget(t *testing.T) {
	const embedded = `{"js":{"total_items":1,"data":[{"id":"s1","cmd":"/media/ep.mpg","series":[1,2]}]}}`
	const container = `{"js":{"total_items":1,"data":[{"id":"s1","is_season":1}]}}`
	name := strings.Repeat("剧", 4096)
	for _, nested := range []bool{false, true} {
		t.Run(fmt.Sprintf("nested=%t", nested), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				switch q.Get("action") {
				case "handshake":
					fmt.Fprint(w, `{"js":{"token":"tok"}}`)
				case "get_profile":
					fmt.Fprint(w, `{"js":{"id":"1"}}`)
				case "get_ordered_list":
					if nested && q.Get("season_id") == "" {
						fmt.Fprint(w, container)
					} else {
						fmt.Fprint(w, embedded)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			sc := &StalkerClient{PortalURL: srv.URL, MAC: "00:1A:79:00:00:01", Client: srv.Client()}
			item := SeriesItem{SeriesID: "show", Name: name}
			for _, budget := range []*stalkerMediaBudget{
				{entriesLeft: 4, bytesLeft: maxCatalogParsedBytes},
				{entriesLeft: maxCatalogEntries, bytesLeft: 26 << 10},
			} {
				// One top-level row, an optional nested row, and two episodes.
				if !nested && budget.entriesLeft == 4 {
					budget.entriesLeft--
				}
				info, err := sc.fetchSeriesInfo(t.Context(), item, budget)
				var detail *model.SourceError
				if info != nil || !errors.Is(err, errPlaylistTooLarge) || !errors.As(err, &detail) || detail.Kind != model.ErrKindInvalidContent {
					t.Fatalf("expected a series size error, got %v", err)
				}
			}
			info, err := sc.FetchSeriesInfo(t.Context(), item)
			if err != nil {
				t.Fatal(err)
			}
			want := model.LimitVODMetadata(name) + " S01E02"
			if len(info.Seasons) != 1 || len(info.Seasons[0].Episodes) != 2 || info.Seasons[0].Episodes[1].Title != want {
				t.Fatal("fallback title was not bounded")
			}
		})
	}
}

func TestStalkerFetchSeriesInfoSurfacesAllSeasonFailuresAndKeepsPartialSuccess(t *testing.T) {
	t.Run("sole_season_503_then_retry", func(t *testing.T) {
		var seasonCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			w.Header().Set("Content-Type", "application/json")
			switch q.Get("action") {
			case "handshake":
				_, _ = w.Write([]byte(`{"js":{"token":"tok-retry"}}`))
			case "get_profile":
				_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
			case "get_ordered_list":
				if q.Get("season_id") == "" {
					_, _ = w.Write([]byte(`{"js":{"total_items":1,"data":[{"id":"s1","name":"Season 1","season_number":1,"is_season":true}]}}`))
					return
				}
				if seasonCalls.Add(1) == 1 {
					http.Error(w, "service unavailable", http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(`{"js":{"total_items":2,"data":[
					{"id":"e1","name":"Pilot","episode_number":1,"cmd":"ffrt http://media.example/s1e1.ts"},
					{"id":"e2","name":"Episode 2","episode_number":2,"cmd":"ffrt http://media.example/s1e2.ts"}
				]}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := &StalkerClient{
			PortalURL: srv.URL + "/portal.php",
			MAC:       "00:1A:79:11:22:33",
			Client:    srv.Client(),
		}
		item := SeriesItem{SeriesID: "show-503", Name: "Retry Show"}

		info, err := client.FetchSeriesInfo(t.Context(), item)
		if err == nil {
			t.Fatalf("first FetchSeriesInfo unexpectedly succeeded with %+v; want error when all seasons fail", info)
		}

		info, err = client.FetchSeriesInfo(t.Context(), item)
		if err != nil {
			t.Fatalf("retry FetchSeriesInfo failed: %v", err)
		}
		if len(info.Seasons) != 1 || len(info.Seasons[0].Episodes) != 2 {
			t.Fatalf("retry returned unexpected seasons: %+v", info.Seasons)
		}
		if info.Seasons[0].Episodes[0].Title != "Pilot" || info.Seasons[0].Episodes[1].Title != "Episode 2" {
			t.Fatalf("retry episodes = %+v", info.Seasons[0].Episodes)
		}
	})

	t.Run("partial_season_success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			w.Header().Set("Content-Type", "application/json")
			switch q.Get("action") {
			case "handshake":
				_, _ = w.Write([]byte(`{"js":{"token":"tok-partial"}}`))
			case "get_profile":
				_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
			case "get_ordered_list":
				switch q.Get("season_id") {
				case "":
					_, _ = w.Write([]byte(`{"js":{"total_items":2,"data":[
						{"id":"s1","name":"Season 1","season_number":1,"is_season":true},
						{"id":"s2","name":"Season 2","season_number":2,"is_season":true}
					]}}`))
				case "s1":
					http.Error(w, "service unavailable", http.StatusServiceUnavailable)
				case "s2":
					_, _ = w.Write([]byte(`{"js":{"total_items":1,"data":[
						{"id":"e21","name":"S2 Premiere","episode_number":1,"cmd":"ffrt http://media.example/s2e1.ts"}
					]}}`))
				default:
					http.NotFound(w, r)
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := &StalkerClient{
			PortalURL: srv.URL + "/portal.php",
			MAC:       "00:1A:79:11:22:33",
			Client:    srv.Client(),
		}
		info, err := client.FetchSeriesInfo(t.Context(), SeriesItem{SeriesID: "show-partial", Name: "Partial Show"})
		if err != nil {
			t.Fatalf("FetchSeriesInfo with partial season success failed: %v", err)
		}
		if len(info.Seasons) != 1 || info.Seasons[0].SeasonNumber != 2 || len(info.Seasons[0].Episodes) != 1 || info.Seasons[0].Episodes[0].Title != "S2 Premiere" {
			t.Fatalf("unexpected partial result: %+v", info.Seasons)
		}
	})

	t.Run("BlankSeasonBodyReturnsInvalidContentErrorWhileEmptyArraySucceeds", func(t *testing.T) {
		var serveEmptyJSON atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			switch q.Get("action") {
			case "handshake":
				_, _ = w.Write([]byte(`{"js":{"token":"tok-blank"}}`))
			case "get_profile":
				_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
			case "get_ordered_list":
				switch q.Get("season_id") {
				case "":
					_, _ = w.Write([]byte(`{"js":{"total_items":1,"data":[{"id":"s1","name":"Season 1","season_number":1,"is_season":true}]}}`))
				case "s1":
					if serveEmptyJSON.Load() {
						_, _ = w.Write([]byte(`{"js":{"total_items":0,"data":[]}}`))
						return
					}
					w.WriteHeader(http.StatusOK) // Blank 200 body.
				default:
					http.NotFound(w, r)
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := &StalkerClient{
			PortalURL: srv.URL + "/portal.php",
			MAC:       "00:1A:79:11:22:33",
			Client:    srv.Client(),
		}
		_, err := client.FetchSeriesInfo(t.Context(), SeriesItem{SeriesID: "show-blank", Name: "Blank Show"})
		var srcErr *model.SourceError
		if !errors.As(err, &srcErr) || srcErr.Kind != model.ErrKindInvalidContent {
			t.Fatalf("blank season body error = %v, want SourceError(ErrKindInvalidContent)", err)
		}

		serveEmptyJSON.Store(true)
		info, err := client.FetchSeriesInfo(t.Context(), SeriesItem{SeriesID: "show-blank", Name: "Blank Show"})
		if err != nil {
			t.Fatalf("valid empty episode array failed: %v", err)
		}
		if len(info.Seasons) != 0 {
			t.Fatalf("expected 0 non-empty seasons, got %+v", info.Seasons)
		}
	})

	t.Run("BlankInitialSeasonListReturnsInvalidContentError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("action") {
			case "handshake":
				_, _ = w.Write([]byte(`{"js":{"token":"tok-blank-top"}}`))
			case "get_profile":
				_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
			case "get_ordered_list":
				w.WriteHeader(http.StatusOK) // Blank 200 body for season list.
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := &StalkerClient{
			PortalURL: srv.URL + "/portal.php",
			MAC:       "00:1A:79:11:22:33",
			Client:    srv.Client(),
		}
		_, err := client.FetchSeriesInfo(t.Context(), SeriesItem{SeriesID: "show-blank-top", Name: "Blank Top"})
		var srcErr *model.SourceError
		if !errors.As(err, &srcErr) || srcErr.Kind != model.ErrKindInvalidContent {
			t.Fatalf("blank initial season list error = %v, want SourceError(ErrKindInvalidContent)", err)
		}
	})

	t.Run("BlankSecondPageKeepsValidFirstPage", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			switch q.Get("action") {
			case "handshake":
				_, _ = w.Write([]byte(`{"js":{"token":"tok-p2"}}`))
			case "get_profile":
				_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
			case "get_ordered_list":
				if q.Get("p") == "1" {
					_, _ = w.Write([]byte(`{"js":{"data":[{"id":"e1","name":"Ep 1","cmd":"ffrt http://media.example/e1.ts"}]}}`))
					return
				}
				w.WriteHeader(http.StatusOK) // Blank page 2 terminates pagination without discarding page 1.
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := &StalkerClient{
			PortalURL: srv.URL + "/portal.php",
			MAC:       "00:1A:79:11:22:33",
			Client:    srv.Client(),
		}
		info, err := client.FetchSeriesInfo(t.Context(), SeriesItem{SeriesID: "show-p2", Name: "Page 2 Blank"})
		if err != nil {
			t.Fatalf("FetchSeriesInfo with blank page 2 failed: %v", err)
		}
		if len(info.Seasons) != 1 || len(info.Seasons[0].Episodes) != 1 || info.Seasons[0].Episodes[0].Title != "Ep 1" {
			t.Fatalf("unexpected result: %+v", info.Seasons)
		}
	})
}

func TestStalkerCatalogRejectsBlankPagesAndAcceptsValidEmptyJSON(t *testing.T) {
	type catalogKind struct {
		name      string
		mediaType string
		fetch     func(ctx context.Context, client *http.Client, cfg *model.Config) (int, error)
		page1Item string
	}
	kinds := []catalogKind{
		{
			name:      "vod",
			mediaType: "vod",
			fetch: func(ctx context.Context, client *http.Client, cfg *model.Config) (int, error) {
				res, err := FetchStalkerVOD(ctx, client, cfg)
				if err != nil {
					return 0, err
				}
				return len(res.Items), nil
			},
			page1Item: `{"id":"10","name":"Interstellar","cmd":"/media/file_10.mpg","category_id":"1"}`,
		},
		{
			name:      "series",
			mediaType: "series",
			fetch: func(ctx context.Context, client *http.Client, cfg *model.Config) (int, error) {
				res, err := FetchStalkerSeries(ctx, client, cfg)
				if err != nil {
					return 0, err
				}
				return len(res.Items), nil
			},
			page1Item: `{"id":"77","name":"Breaking Bad","category_id":"1"}`,
		},
	}

	for _, kind := range kinds {
		t.Run(kind.name, func(t *testing.T) {
			t.Run("blank_and_whitespace_first_page", func(t *testing.T) {
				for _, tc := range []struct {
					name string
					body string
				}{
					{name: "empty", body: ""},
					{name: "whitespace", body: "  \r\n\t "},
					{name: "bom_whitespace", body: "\xef\xbb\xbf \n"},
				} {
					t.Run(tc.name, func(t *testing.T) {
						srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							switch r.URL.Query().Get("action") {
							case "handshake":
								_, _ = w.Write([]byte(`{"js":{"token":"tok-blank"}}`))
							case "get_profile":
								_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
							case "get_categories":
								_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Cat"}]}`))
							case "get_ordered_list":
								w.WriteHeader(http.StatusOK)
								_, _ = w.Write([]byte(tc.body))
							default:
								http.NotFound(w, r)
							}
						}))
						defer srv.Close()

						cfg := &model.Config{
							ID:        "stalker-blank-" + kind.name,
							Type:      model.ConfigTypeStalker,
							RemoteURL: srv.URL + "/c",
							Password:  "00:1A:79:11:22:33",
						}
						_, err := kind.fetch(t.Context(), srv.Client(), cfg)
						var srcErr *model.SourceError
						if !errors.As(err, &srcErr) || srcErr.Kind != model.ErrKindInvalidContent {
							t.Fatalf("blank first page error = %v, want SourceError(ErrKindInvalidContent)", err)
						}
					})
				}
			})

			t.Run("blank_second_page_when_total_items_unmet", func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					q := r.URL.Query()
					switch q.Get("action") {
					case "handshake":
						_, _ = w.Write([]byte(`{"js":{"token":"tok-trunc"}}`))
					case "get_profile":
						_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
					case "get_categories":
						_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Cat"}]}`))
					case "get_ordered_list":
						if q.Get("p") == "1" {
							fmt.Fprintf(w, `{"js":{"total_items":2,"max_page_items":1,"data":[%s]}}`, kind.page1Item)
							return
						}
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte("  \n\t "))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				cfg := &model.Config{
					ID:        "stalker-trunc-" + kind.name,
					Type:      model.ConfigTypeStalker,
					RemoteURL: srv.URL + "/c",
					Password:  "00:1A:79:11:22:33",
				}
				_, err := kind.fetch(t.Context(), srv.Client(), cfg)
				var srcErr *model.SourceError
				if !errors.As(err, &srcErr) || srcErr.Kind != model.ErrKindInvalidContent {
					t.Fatalf("blank second page with unmet total_items error = %v, want SourceError(ErrKindInvalidContent)", err)
				}
			})

			t.Run("valid_empty_json_accepted", func(t *testing.T) {
				for _, tc := range []struct {
					name string
					body string
				}{
					{name: "with_zero_total", body: `{"js":{"data":[],"total_items":0}}`},
					{name: "without_total", body: `{"js":{"data":[]}}`},
				} {
					t.Run(tc.name, func(t *testing.T) {
						srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							switch r.URL.Query().Get("action") {
							case "handshake":
								_, _ = w.Write([]byte(`{"js":{"token":"tok-empty"}}`))
							case "get_profile":
								_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
							case "get_categories":
								_, _ = w.Write([]byte(`{"js":[]}`))
							case "get_ordered_list":
								w.Header().Set("Content-Type", "application/json")
								_, _ = w.Write([]byte(tc.body))
							default:
								http.NotFound(w, r)
							}
						}))
						defer srv.Close()

						cfg := &model.Config{
							ID:        "stalker-empty-" + kind.name,
							Type:      model.ConfigTypeStalker,
							RemoteURL: srv.URL + "/c",
							Password:  "00:1A:79:11:22:33",
						}
						n, err := kind.fetch(t.Context(), srv.Client(), cfg)
						if err != nil {
							t.Fatalf("valid empty JSON failed: %v", err)
						}
						if n != 0 {
							t.Fatalf("got %d items, want 0", n)
						}
					})
				}
			})
		})
	}
}

func TestStalkerEmptyPageBeforeAdvertisedTotalMarksIncomplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "handshake":
			_, _ = w.Write([]byte(`{"js":{"token":"tok-early-empty"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_categories":
			_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Movies"}]}`))
		case "get_ordered_list":
			switch {
			case q.Get("type") == "vod":
				if q.Get("p") == "1" {
					_, _ = w.Write([]byte(`{"js":{"total_items":3,"max_page_items":1,"data":[{"id":"101","name":"Only Movie","category_id":"1","cmd":"ffmpeg http://127.0.0.1/v/101.mp4"}]}}`))
					return
				}
				_, _ = w.Write([]byte(`{"js":{"total_items":3,"max_page_items":1,"data":[]}}`))
			case q.Get("type") == "series" && q.Get("movie_id") == "":
				if q.Get("p") == "1" {
					_, _ = w.Write([]byte(`{"js":{"total_items":3,"max_page_items":1,"data":[{"id":"201","name":"Only Series","category_id":"1"}]}}`))
					return
				}
				_, _ = w.Write([]byte(`{"js":{"total_items":3,"max_page_items":1,"data":[]}}`))
			case q.Get("type") == "series" && q.Get("season_id") == "":
				if q.Get("p") == "1" {
					_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":2,"data":[{"id":"s1","name":"Season 1","season_number":1,"is_season":true},{"id":"s2","name":"Season 2","season_number":2,"is_season":true}]}}`))
					return
				}
				_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":2,"data":[]}}`))
			case q.Get("season_id") == "s1":
				_, _ = w.Write([]byte(`{"js":{"total_items":1,"max_page_items":2,"data":[{"id":"e1","name":"Ep 1","series_number":"1","cmd":"ffmpeg http://127.0.0.1/s1/e1.mp4"}]}}`))
			case q.Get("season_id") == "s2":
				if q.Get("p") == "1" {
					_, _ = w.Write([]byte(`{"js":{"total_items":3,"max_page_items":1,"data":[{"id":"e2","name":"Ep 1","series_number":"1","cmd":"ffmpeg http://127.0.0.1/s2/e1.mp4"}]}}`))
					return
				}
				_, _ = w.Write([]byte(`{"js":{"total_items":3,"max_page_items":1,"data":[]}}`))
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &model.Config{
		ID:        "stalker-early-empty",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL + "/c",
		Password:  "00:1A:79:11:22:33",
	}

	vodRes, err := FetchStalkerVOD(t.Context(), srv.Client(), cfg)
	if err != nil {
		t.Fatalf("FetchStalkerVOD error: %v", err)
	}
	if !vodRes.Incomplete || vodRes.TotalCount != 3 || len(vodRes.Items) != 1 {
		t.Fatalf("FetchStalkerVOD Incomplete=%v TotalCount=%d len(Items)=%d, want true, 3, 1", vodRes.Incomplete, vodRes.TotalCount, len(vodRes.Items))
	}

	seriesRes, err := FetchStalkerSeries(t.Context(), srv.Client(), cfg)
	if err != nil {
		t.Fatalf("FetchStalkerSeries error: %v", err)
	}
	if !seriesRes.Incomplete || seriesRes.TotalCount != 3 || len(seriesRes.Items) != 1 {
		t.Fatalf("FetchStalkerSeries Incomplete=%v TotalCount=%d len(Items)=%d, want true, 3, 1", seriesRes.Incomplete, seriesRes.TotalCount, len(seriesRes.Items))
	}

	infoRes, err := FetchStalkerSeriesInfo(t.Context(), srv.Client(), cfg, SeriesItem{SeriesID: "201", Name: "Only Series"})
	if err != nil {
		t.Fatalf("FetchStalkerSeriesInfo error: %v", err)
	}
	if !infoRes.Incomplete || infoRes.SeasonsIncomplete || len(infoRes.Seasons) != 2 {
		t.Fatalf("FetchStalkerSeriesInfo Incomplete=%v SeasonsIncomplete=%v len(Seasons)=%d, want true, false, 2",
			infoRes.Incomplete, infoRes.SeasonsIncomplete, len(infoRes.Seasons))
	}
	if infoRes.Seasons[0].Incomplete || len(infoRes.Seasons[0].Episodes) != 1 {
		t.Fatalf("Season 1 Incomplete=%v len(Episodes)=%d, want false, 1", infoRes.Seasons[0].Incomplete, len(infoRes.Seasons[0].Episodes))
	}
	if !infoRes.Seasons[1].Incomplete || infoRes.Seasons[1].TotalCount != 3 || len(infoRes.Seasons[1].Episodes) != 1 {
		t.Fatalf("Season 2 Incomplete=%v TotalCount=%d len(Episodes)=%d, want true, 3, 1",
			infoRes.Seasons[1].Incomplete, infoRes.Seasons[1].TotalCount, len(infoRes.Seasons[1].Episodes))
	}
}

func TestStalkerShortPageBeforeAdvertisedTotalPreservesPartialResults(t *testing.T) {
	t.Run("short_page_1_stops_before_blank_page_2", func(t *testing.T) {
		var page2Hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			switch q.Get("action") {
			case "handshake":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"js":{"token":"tok-short-page"}}`))
			case "get_profile":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
			case "get_categories":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Movies"}]}`))
			case "get_ordered_list":
				if q.Get("p") != "1" {
					page2Hits.Add(1)
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case q.Get("type") == "vod":
					_, _ = w.Write([]byte(`{"js":{"total_items":3,"max_page_items":2,"data":[{"id":"101","name":"Short VOD","category_id":"1","cmd":"ffmpeg http://127.0.0.1/v/101.mp4"}]}}`))
				case q.Get("type") == "series" && q.Get("movie_id") == "":
					_, _ = w.Write([]byte(`{"js":{"total_items":3,"max_page_items":2,"data":[{"id":"201","name":"Short Series","category_id":"1"}]}}`))
				case q.Get("type") == "series" && q.Get("season_id") == "":
					_, _ = w.Write([]byte(`{"js":{"total_items":3,"max_page_items":2,"data":[{"id":"s1","name":"Season 1","season_number":1,"is_season":true}]}}`))
				case q.Get("season_id") == "s1":
					_, _ = w.Write([]byte(`{"js":{"total_items":3,"max_page_items":2,"data":[{"id":"e1","name":"Ep 1","series_number":"1","cmd":"ffmpeg http://127.0.0.1/s1/e1.mp4"}]}}`))
				default:
					http.NotFound(w, r)
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cfg := &model.Config{
			ID:        "stalker-short-page-1",
			Type:      model.ConfigTypeStalker,
			RemoteURL: srv.URL + "/c",
			Password:  "00:1A:79:11:22:33",
		}

		vodRes, err := FetchStalkerVOD(t.Context(), srv.Client(), cfg)
		if err != nil {
			t.Fatalf("FetchStalkerVOD error: %v", err)
		}
		if !vodRes.Incomplete || vodRes.TotalCount != 3 || len(vodRes.Items) != 1 {
			t.Fatalf("FetchStalkerVOD Incomplete=%v TotalCount=%d len(Items)=%d, want true, 3, 1",
				vodRes.Incomplete, vodRes.TotalCount, len(vodRes.Items))
		}

		seriesRes, err := FetchStalkerSeries(t.Context(), srv.Client(), cfg)
		if err != nil {
			t.Fatalf("FetchStalkerSeries error: %v", err)
		}
		if !seriesRes.Incomplete || seriesRes.TotalCount != 3 || len(seriesRes.Items) != 1 {
			t.Fatalf("FetchStalkerSeries Incomplete=%v TotalCount=%d len(Items)=%d, want true, 3, 1",
				seriesRes.Incomplete, seriesRes.TotalCount, len(seriesRes.Items))
		}

		infoRes, err := FetchStalkerSeriesInfo(t.Context(), srv.Client(), cfg, SeriesItem{SeriesID: "201", Name: "Short Series"})
		if err != nil {
			t.Fatalf("FetchStalkerSeriesInfo error: %v", err)
		}
		if !infoRes.Incomplete || !infoRes.SeasonsIncomplete || infoRes.TotalCount != 3 || len(infoRes.Seasons) != 1 {
			t.Fatalf("FetchStalkerSeriesInfo Incomplete=%v SeasonsIncomplete=%v TotalCount=%d len(Seasons)=%d, want true, true, 3, 1",
				infoRes.Incomplete, infoRes.SeasonsIncomplete, infoRes.TotalCount, len(infoRes.Seasons))
		}
		if !infoRes.Seasons[0].Incomplete || infoRes.Seasons[0].TotalCount != 3 || len(infoRes.Seasons[0].Episodes) != 1 {
			t.Fatalf("Season 1 Incomplete=%v TotalCount=%d len(Episodes)=%d, want true, 3, 1",
				infoRes.Seasons[0].Incomplete, infoRes.Seasons[0].TotalCount, len(infoRes.Seasons[0].Episodes))
		}
		if got := page2Hits.Load(); got != 0 {
			t.Fatalf("page > 1 requested %d times after short page 1, want 0", got)
		}
	})

	t.Run("full_page_1_then_short_page_2_stops_before_blank_page_3", func(t *testing.T) {
		var page3Hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			switch q.Get("action") {
			case "handshake":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"js":{"token":"tok-short-page2"}}`))
			case "get_profile":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
			case "get_categories":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Movies"}]}`))
			case "get_ordered_list":
				switch q.Get("p") {
				case "1":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"js":{"total_items":4,"max_page_items":2,"data":[
						{"id":"101","name":"M1","category_id":"1","cmd":"ffmpeg http://127.0.0.1/v/101.mp4"},
						{"id":"102","name":"M2","category_id":"1","cmd":"ffmpeg http://127.0.0.1/v/102.mp4"}
					]}}`))
				case "2":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"js":{"total_items":4,"max_page_items":2,"data":[
						{"id":"103","name":"M3","category_id":"1","cmd":"ffmpeg http://127.0.0.1/v/103.mp4"}
					]}}`))
				default:
					page3Hits.Add(1)
					w.WriteHeader(http.StatusOK)
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cfg := &model.Config{
			ID:        "stalker-short-page-2",
			Type:      model.ConfigTypeStalker,
			RemoteURL: srv.URL + "/c",
			Password:  "00:1A:79:11:22:33",
		}
		vodRes, err := FetchStalkerVOD(t.Context(), srv.Client(), cfg)
		if err != nil {
			t.Fatalf("FetchStalkerVOD error: %v", err)
		}
		if !vodRes.Incomplete || vodRes.TotalCount != 4 || len(vodRes.Items) != 3 {
			t.Fatalf("FetchStalkerVOD Incomplete=%v TotalCount=%d len(Items)=%d, want true, 4, 3",
				vodRes.Incomplete, vodRes.TotalCount, len(vodRes.Items))
		}
		if got := page3Hits.Load(); got != 0 {
			t.Fatalf("page > 2 requested %d times after short page 2, want 0", got)
		}
	})
}

func TestStalkerNestedEpisodeFailureDistinguishesSeasonFromSeasonListTruncation(t *testing.T) {
	t.Run("known_season_with_embedded_episode_marks_season_incomplete_only", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			w.Header().Set("Content-Type", "application/json")
			switch q.Get("action") {
			case "handshake":
				_, _ = w.Write([]byte(`{"js":{"token":"tok-embed-fail"}}`))
			case "get_profile":
				_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
			case "get_ordered_list":
				if q.Get("season_id") == "" {
					_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":10,"data":[
						{"id":"s1-embed","name":"Season 1","season_number":1,"cmd":"ffmpeg http://127.0.0.1/s1/ep.mp4","series":[1]},
						{"id":"s1-more","name":"Season 1","season_number":1,"is_season":true}
					]}}`))
					return
				}
				http.Error(w, "upstream failure", http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cfg := &model.Config{
			ID:        "stalker-embed-nested-fail",
			Type:      model.ConfigTypeStalker,
			RemoteURL: srv.URL + "/c",
			Password:  "00:1A:79:11:22:33",
		}
		infoRes, err := FetchStalkerSeriesInfo(t.Context(), srv.Client(), cfg, SeriesItem{SeriesID: "500", Name: "Hybrid Season Show"})
		if err != nil {
			t.Fatalf("FetchStalkerSeriesInfo error: %v", err)
		}
		if !infoRes.Incomplete || infoRes.SeasonsIncomplete {
			t.Fatalf("Incomplete=%v SeasonsIncomplete=%v, want Incomplete=true SeasonsIncomplete=false",
				infoRes.Incomplete, infoRes.SeasonsIncomplete)
		}
		if len(infoRes.Seasons) != 1 || !infoRes.Seasons[0].Incomplete || len(infoRes.Seasons[0].Episodes) != 1 {
			t.Fatalf("Seasons=%+v, want 1 season with Incomplete=true and 1 embedded episode", infoRes.Seasons)
		}
	})

	t.Run("known_season_with_zero_embedded_episodes_marks_seasons_incomplete_when_omitted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			w.Header().Set("Content-Type", "application/json")
			switch q.Get("action") {
			case "handshake":
				_, _ = w.Write([]byte(`{"js":{"token":"tok-dropped-season"}}`))
			case "get_profile":
				_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
			case "get_ordered_list":
				switch q.Get("season_id") {
				case "":
					_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":10,"data":[
						{"id":"s1","name":"Season 1","season_number":1,"is_season":true},
						{"id":"s2","name":"Season 2","season_number":2,"is_season":true}
					]}}`))
				case "s1":
					_, _ = w.Write([]byte(`{"js":{"total_items":1,"max_page_items":10,"data":[
						{"id":"e1","name":"S1E1","series_number":"1","cmd":"ffmpeg http://127.0.0.1/s1/e1.mp4"}
					]}}`))
				default:
					http.Error(w, "season 2 broken", http.StatusInternalServerError)
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cfg := &model.Config{
			ID:        "stalker-zero-embed-nested-fail",
			Type:      model.ConfigTypeStalker,
			RemoteURL: srv.URL + "/c",
			Password:  "00:1A:79:11:22:33",
		}
		infoRes, err := FetchStalkerSeriesInfo(t.Context(), srv.Client(), cfg, SeriesItem{SeriesID: "501", Name: "Dropped Season Show"})
		if err != nil {
			t.Fatalf("FetchStalkerSeriesInfo error: %v", err)
		}
		if !infoRes.Incomplete || !infoRes.SeasonsIncomplete {
			t.Fatalf("Incomplete=%v SeasonsIncomplete=%v, want Incomplete=true SeasonsIncomplete=true",
				infoRes.Incomplete, infoRes.SeasonsIncomplete)
		}
		if len(infoRes.Seasons) != 1 || infoRes.Seasons[0].SeasonNumber != 1 || infoRes.Seasons[0].Incomplete {
			t.Fatalf("Seasons=%+v, want only complete Season 1 retained", infoRes.Seasons)
		}
	})
}
