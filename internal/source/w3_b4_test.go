package source

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/model"
)

// newPublicIPTLSServer starts an httptest.NewTLSServer and returns an *http.Client
// whose Transport dials the public IP literal 93.184.216.34 to the test server's
// loopback listener while still verifying TLS against the server's test certificate.
// Because 93.184.216.34 is a public IP, isRestrictedMediaHost returns false and
// WithRestrictedDialGuard approves it without DNS, exercising the full guarded path.
func newPublicIPTLSServer(t *testing.T, handler http.Handler) (*httptest.Server, *http.Client, *atomic.Int64, string) {
	t.Helper()
	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	baseTr := srv.Client().Transport.(*http.Transport).Clone()
	baseTr.TLSClientConfig = baseTr.TLSClientConfig.Clone()
	baseTr.TLSClientConfig.ServerName = "127.0.0.1"
	srvAddr := srv.Listener.Addr().String()
	dialer := &net.Dialer{}
	baseTr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err == nil && host == "93.184.216.34" {
			return dialer.DialContext(ctx, network, srvAddr)
		}
		return dialer.DialContext(ctx, network, addr)
	}
	client := &http.Client{Transport: baseTr}
	t.Cleanup(client.CloseIdleConnections)
	return srv, client, &newConns, "https://93.184.216.34"
}

func TestKeepAlivePoolPreservedAcrossXtreamAndStalkerRequests(t *testing.T) {
	t.Run("Xtream reuses single TLS connection across multi-call fetch", func(t *testing.T) {
		var reqCount atomic.Int64
		_, client, newConns, publicBase := newPublicIPTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("action") {
			case "":
				_, _ = io.WriteString(w, `{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":"93.184.216.34","port":"443","https_port":"443","server_protocol":"https"}}`)
			case "get_live_categories":
				_, _ = io.WriteString(w, `[{"category_id":"1","category_name":"News"}]`)
			case "get_live_streams":
				_, _ = io.WriteString(w, `[{"stream_id":101,"name":"Ch1","category_id":"1"}]`)
			case "get_vod_categories":
				_, _ = io.WriteString(w, `[{"category_id":"10","category_name":"Movies"}]`)
			case "get_vod_streams":
				_, _ = io.WriteString(w, `[{"stream_id":201,"name":"Movie 1","category_id":"10","container_extension":"mp4"}]`)
			default:
				http.NotFound(w, r)
			}
		}))

		xc := &XtreamClient{
			ServerURL: publicBase,
			Username:  "u",
			Password:  "p",
			Client:    client,
		}
		defer xc.CloseIdleConnections()

		liveRes, err := xc.FetchLive(context.Background())
		if err != nil {
			t.Fatalf("FetchLive failed: %v", err)
		}
		if len(liveRes.Channels) != 1 {
			t.Fatalf("expected 1 live channel, got %d", len(liveRes.Channels))
		}
		vodRes, err := xc.FetchVOD(context.Background())
		if err != nil {
			t.Fatalf("FetchVOD failed: %v", err)
		}
		if len(vodRes.Items) != 1 {
			t.Fatalf("expected 1 vod item, got %d", len(vodRes.Items))
		}
		if reqCount.Load() < 5 {
			t.Fatalf("expected at least 5 HTTP requests, got %d", reqCount.Load())
		}
		if got := newConns.Load(); got != 1 {
			t.Fatalf("Xtream multi-call fetch opened %d TLS connections, want 1", got)
		}
	})

	t.Run("Stalker reuses single TLS connection across multi-page VOD fetch", func(t *testing.T) {
		var reqCount atomic.Int64
		_, client, newConns, publicBase := newPublicIPTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			q := r.URL.Query()
			switch q.Get("action") {
			case "handshake":
				_, _ = io.WriteString(w, `{"js":{"token":"tok-keepalive"}}`)
			case "get_profile":
				_, _ = io.WriteString(w, `{"js":{"id":"1"}}`)
			case "get_categories":
				_, _ = io.WriteString(w, `{"js":[{"id":"1","title":"Action"}]}`)
			case "get_ordered_list":
				p, _ := strconv.Atoi(q.Get("p"))
				if p < 1 || p > 5 {
					_, _ = io.WriteString(w, `{"js":{"total_items":10,"max_page_items":2,"data":[]}}`)
					return
				}
				id1 := (p-1)*2 + 1
				id2 := id1 + 1
				_, _ = fmt.Fprintf(w, `{"js":{"total_items":10,"max_page_items":2,"data":[{"id":"%d","name":"Movie %d","category_id":"1","cmd":"ffmpeg http://93.184.216.34/v/%d.mp4"},{"id":"%d","name":"Movie %d","category_id":"1","cmd":"ffmpeg http://93.184.216.34/v/%d.mp4"}]}}`, id1, id1, id1, id2, id2, id2)
			default:
				http.NotFound(w, r)
			}
		}))

		sc := &StalkerClient{
			PortalURL: publicBase + "/portal.php",
			MAC:       "00:1A:79:11:22:33",
			Client:    client,
		}
		defer sc.CloseIdleConnections()

		res, err := sc.FetchVOD(context.Background())
		if err != nil {
			t.Fatalf("FetchVOD failed: %v", err)
		}
		if len(res.Items) != 10 {
			t.Fatalf("expected 10 VOD items across 5 pages, got %d", len(res.Items))
		}
		if reqCount.Load() < 7 {
			t.Fatalf("expected at least 7 HTTP requests, got %d", reqCount.Load())
		}
		if got := newConns.Load(); got != 1 {
			t.Fatalf("Stalker multi-page fetch opened %d TLS connections, want 1", got)
		}
	})

	t.Run("Public-to-loopback SSRF redirect remains blocked", func(t *testing.T) {
		var secretHit atomic.Int64
		secretSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			secretHit.Add(1)
			_, _ = io.WriteString(w, `{"secret":true}`)
		}))
		defer secretSrv.Close()

		_, client, _, publicBase := newPublicIPTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, secretSrv.URL+"/secret", http.StatusFound)
		}))

		xc := &XtreamClient{
			ServerURL: publicBase,
			Username:  "u",
			Password:  "p",
			Client:    client,
		}
		defer xc.CloseIdleConnections()
		if _, err := xc.FetchLive(context.Background()); err == nil {
			t.Fatal("expected Xtream redirect to 127.0.0.1 to be blocked")
		}

		sc := &StalkerClient{
			PortalURL: publicBase + "/portal.php",
			MAC:       "00:1A:79:11:22:33",
			Client:    client,
		}
		defer sc.CloseIdleConnections()
		if _, err := sc.FetchVOD(context.Background()); err == nil {
			t.Fatal("expected Stalker redirect to 127.0.0.1 to be blocked")
		}

		if secretHit.Load() != 0 {
			t.Fatalf("loopback SSRF target was reached %d times, want 0", secretHit.Load())
		}
	})

	t.Run("Concurrent XtreamClient calls are race-safe", func(t *testing.T) {
		_, client, _, publicBase := newPublicIPTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("action") {
			case "":
				_, _ = io.WriteString(w, `{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":"93.184.216.34","port":"443","https_port":"443","server_protocol":"https"}}`)
			case "get_live_categories":
				_, _ = io.WriteString(w, `[{"category_id":"1","category_name":"News"}]`)
			case "get_live_streams":
				_, _ = io.WriteString(w, `[{"stream_id":101,"name":"Ch1","category_id":"1"}]`)
			default:
				http.NotFound(w, r)
			}
		}))

		xc := &XtreamClient{
			ServerURL: publicBase,
			Username:  "u",
			Password:  "p",
			Client:    client,
		}
		defer xc.CloseIdleConnections()

		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := xc.FetchLive(context.Background())
				if err != nil {
					errs <- err
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent FetchLive failed: %v", err)
		}
	})
}

func TestStalkerRefreshConfigReusesPersistedToken(t *testing.T) {
	var handshakeCount atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch q.Get("action") {
		case "handshake":
			handshakeCount.Add(1)
			_, _ = io.WriteString(w, `{"js":{"token":"new-tok"}}`)
		case "get_profile":
			_, _ = io.WriteString(w, `{"js":{"id":"1"}}`)
		case "get_main_info":
			_, _ = io.WriteString(w, `{"js":{"phone":"2027-01-01"}}`)
		case "get_genres":
			_, _ = io.WriteString(w, `{"js":[{"id":"1","title":"Sports"}]}`)
		case "get_all_channels":
			if r.Header.Get("Authorization") != "Bearer persisted-tok" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"js":{"data":[{"id":"10","name":"CCTV-5","tv_genre_id":"1","cmd":"ffmpeg http://127.0.0.1/live/10.ts"}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &model.Config{
		ID:        "stalker-1",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL,
		Password:  "00:1A:79:AA:BB:CC",
		MetaData: map[string]string{
			"endpoint": srv.URL + "/portal.php",
			"token":    "persisted-tok",
		},
	}

	if err := RefreshConfig(context.Background(), srv.Client(), cfg, nil); err != nil {
		t.Fatalf("RefreshConfig failed: %v", err)
	}
	if got := handshakeCount.Load(); got != 0 {
		t.Fatalf("RefreshConfig performed %d handshakes with a valid persisted token, want 0", got)
	}
	if len(cfg.Channels) != 1 || cfg.Channels[0].Name() != "CCTV-5" {
		t.Fatalf("unexpected refreshed channels: %+v", cfg.Channels)
	}
	if cfg.MetaData["token"] != "persisted-tok" {
		t.Fatalf("persisted token = %q, want persisted-tok", cfg.MetaData["token"])
	}
}

func TestStalkerPaginationIncompleteStatus(t *testing.T) {
	t.Run("Series season hitting 10-page cap sets Incomplete and preserves playable episodes", func(t *testing.T) {
		var maxRequestedPage atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			q := r.URL.Query()
			switch q.Get("action") {
			case "handshake":
				_, _ = io.WriteString(w, `{"js":{"token":"tok-series"}}`)
			case "get_profile":
				_, _ = io.WriteString(w, `{"js":{"id":"1"}}`)
			case "get_ordered_list":
				if q.Get("season_id") == "" {
					_, _ = io.WriteString(w, `{"js":{"total_items":1,"max_page_items":10,"data":[{"id":"s1","name":"Season 1","is_season":true}]}}`)
					return
				}
				p, _ := strconv.Atoi(q.Get("p"))
				for {
					cur := maxRequestedPage.Load()
					if int64(p) <= cur || maxRequestedPage.CompareAndSwap(cur, int64(p)) {
						break
					}
				}
				if p < 1 || p > 11 {
					_, _ = io.WriteString(w, `{"js":{"total_items":22,"max_page_items":2,"data":[]}}`)
					return
				}
				e1 := (p-1)*2 + 1
				e2 := e1 + 1
				_, _ = fmt.Fprintf(w, `{"js":{"total_items":22,"max_page_items":2,"data":[{"id":"ep-%d","name":"Ep %d","series_number":"%d","cmd":"ffmpeg http://127.0.0.1/ep/%d.mp4"},{"id":"ep-%d","name":"Ep %d","series_number":"%d","cmd":"ffmpeg http://127.0.0.1/ep/%d.mp4"}]}}`, e1, e1, e1, e1, e2, e2, e2, e2)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		sc := &StalkerClient{
			PortalURL: srv.URL + "/portal.php",
			MAC:       "00:1A:79:11:22:33",
			Client:    srv.Client(),
		}
		res, err := sc.FetchSeriesInfo(context.Background(), SeriesItem{SeriesID: "show-1", Name: "Long Show"})
		if err != nil {
			t.Fatalf("FetchSeriesInfo failed: %v", err)
		}
		if maxRequestedPage.Load() != 10 {
			t.Fatalf("max requested episode page = %d, want 10 (bounded cap)", maxRequestedPage.Load())
		}
		if !res.Incomplete {
			t.Fatal("expected SeriesInfoResult.Incomplete == true when episode pagination hits 10-page cap")
		}
		if len(res.Seasons) != 1 {
			t.Fatalf("expected 1 season, got %d", len(res.Seasons))
		}
		if !res.Seasons[0].Incomplete || res.Seasons[0].TotalCount != 22 {
			t.Fatalf("season Incomplete=%v TotalCount=%d, want true / 22", res.Seasons[0].Incomplete, res.Seasons[0].TotalCount)
		}
		if len(res.Seasons[0].Episodes) != 20 {
			t.Fatalf("expected 20 playable episodes preserved, got %d", len(res.Seasons[0].Episodes))
		}
	})

	t.Run("VOD catalogue exceeding cap sets Incomplete, complete and empty set Incomplete=false", func(t *testing.T) {
		cases := []struct {
			name           string
			totalPages     int
			totalItems     int
			maxPagesCap    int
			wantItems      int
			wantIncomplete bool
			wantTotal      int
		}{
			{
				name:           "truncated with total_items",
				totalPages:     4,
				totalItems:     8,
				maxPagesCap:    3,
				wantItems:      6,
				wantIncomplete: true,
				wantTotal:      8,
			},
			{
				name:           "truncated without total_items (full page at cap)",
				totalPages:     4,
				totalItems:     0,
				maxPagesCap:    3,
				wantItems:      6,
				wantIncomplete: true,
				wantTotal:      0,
			},
			{
				name:           "complete catalogue",
				totalPages:     2,
				totalItems:     4,
				maxPagesCap:    3,
				wantItems:      4,
				wantIncomplete: false,
				wantTotal:      4,
			},
			{
				name:           "explicitly empty catalogue",
				totalPages:     0,
				totalItems:     0,
				maxPagesCap:    3,
				wantItems:      0,
				wantIncomplete: false,
				wantTotal:      0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var maxRequestedPage atomic.Int64
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					q := r.URL.Query()
					switch q.Get("action") {
					case "handshake":
						_, _ = io.WriteString(w, `{"js":{"token":"tok-vod"}}`)
					case "get_profile":
						_, _ = io.WriteString(w, `{"js":{"id":"1"}}`)
					case "get_categories":
						_, _ = io.WriteString(w, `{"js":[{"id":"1","title":"Movies"}]}`)
					case "get_ordered_list":
						p, _ := strconv.Atoi(q.Get("p"))
						for {
							cur := maxRequestedPage.Load()
							if int64(p) <= cur || maxRequestedPage.CompareAndSwap(cur, int64(p)) {
								break
							}
						}
						if p < 1 || p > tc.totalPages {
							_, _ = fmt.Fprintf(w, `{"js":{"total_items":%d,"max_page_items":2,"data":[]}}`, tc.totalItems)
							return
						}
						id1 := (p-1)*2 + 1
						id2 := id1 + 1
						_, _ = fmt.Fprintf(w, `{"js":{"total_items":%d,"max_page_items":2,"data":[{"id":"%d","name":"M%d","category_id":"1","cmd":"ffmpeg http://127.0.0.1/v/%d.mp4"},{"id":"%d","name":"M%d","category_id":"1","cmd":"ffmpeg http://127.0.0.1/v/%d.mp4"}]}}`, tc.totalItems, id1, id1, id1, id2, id2, id2)
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				sc := &StalkerClient{
					PortalURL:     srv.URL + "/portal.php",
					MAC:           "00:1A:79:11:22:33",
					Client:        srv.Client(),
					maxMediaPages: tc.maxPagesCap,
				}
				res, err := sc.FetchVOD(context.Background())
				if err != nil {
					t.Fatalf("FetchVOD failed: %v", err)
				}
				if int(maxRequestedPage.Load()) > tc.maxPagesCap {
					t.Fatalf("requested page %d exceeded cap %d", maxRequestedPage.Load(), tc.maxPagesCap)
				}
				if len(res.Items) != tc.wantItems {
					t.Fatalf("len(Items) = %d, want %d", len(res.Items), tc.wantItems)
				}
				if res.Incomplete != tc.wantIncomplete {
					t.Fatalf("Incomplete = %v, want %v", res.Incomplete, tc.wantIncomplete)
				}
				if res.TotalCount != tc.wantTotal {
					t.Fatalf("TotalCount = %d, want %d", res.TotalCount, tc.wantTotal)
				}
			})
		}
	})
}

func TestXtreamLiveDecodeTVArchiveDuration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("action") {
		case "":
			_, _ = io.WriteString(w, `{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":"127.0.0.1","port":"80","server_protocol":"http"}}`)
		case "get_live_categories":
			_, _ = io.WriteString(w, `[{"category_id":"1","category_name":"Live"}]`)
		case "get_live_streams":
			_, _ = io.WriteString(w, `[
				{"stream_id":1,"name":"NumDays","category_id":"1","tv_archive":1,"tv_archive_duration":3},
				{"stream_id":2,"name":"StrDays","category_id":"1","tv_archive":"1","tv_archive_duration":"1"},
				{"stream_id":3,"name":"ZeroDays","category_id":"1","tv_archive":1,"tv_archive_duration":0},
				{"stream_id":4,"name":"NegDays","category_id":"1","tv_archive":1,"tv_archive_duration":-2},
				{"stream_id":5,"name":"MissingDays","category_id":"1","tv_archive":1},
				{"stream_id":6,"name":"BadDays","category_id":"1","tv_archive":1,"tv_archive_duration":"abc"},
				{"stream_id":7,"name":"NullDays","category_id":"1","tv_archive":1,"tv_archive_duration":null},
				{"stream_id":8,"name":"ArchiveOff","category_id":"1","tv_archive":0,"tv_archive_duration":7}
			]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	xc := &XtreamClient{
		ServerURL: srv.URL,
		Username:  "u",
		Password:  "p",
		Client:    srv.Client(),
	}
	res, err := xc.FetchLive(context.Background())
	if err != nil {
		t.Fatalf("FetchLive failed: %v", err)
	}
	byName := make(map[string]model.Channel, len(res.Channels))
	for _, ch := range res.Channels {
		byName[ch.Name()] = ch
	}

	if got := byName["NumDays"][KeyCatchupDays]; got != "3" {
		t.Fatalf("NumDays %s = %q, want %q", KeyCatchupDays, got, "3")
	}
	if got := byName["StrDays"][KeyCatchupDays]; got != "1" {
		t.Fatalf("StrDays %s = %q, want %q", KeyCatchupDays, got, "1")
	}
	for _, name := range []string{"ZeroDays", "NegDays", "MissingDays", "BadDays", "NullDays"} {
		ch := byName[name]
		if ch[model.KeyCatchup] != "xtream" {
			t.Fatalf("%s expected catchup=xtream, got %q", name, ch[model.KeyCatchup])
		}
		if got, ok := ch[KeyCatchupDays]; ok || strings.TrimSpace(got) != "" {
			t.Fatalf("%s expected %s unset, got %q", name, KeyCatchupDays, got)
		}
	}
	if ch := byName["ArchiveOff"]; ch[model.KeyCatchup] != "" || ch[KeyCatchupDays] != "" {
		t.Fatalf("ArchiveOff should not set catchup or %s, got catchup=%q days=%q", KeyCatchupDays, ch[model.KeyCatchup], ch[KeyCatchupDays])
	}
}

func TestOneShotStalkerCreateLinkForMediaClosesIdleConnections(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("action") {
		case "handshake":
			_, _ = io.WriteString(w, `{"js":{"token":"tok-oneshot"}}`)
		case "get_profile":
			_, _ = io.WriteString(w, `{"js":{"id":"1"}}`)
		case "create_link":
			_, _ = fmt.Fprintf(w, `{"js":{"cmd":"ffmpeg https://%s/play/movie.mp4"}}`, r.Host)
		default:
			http.NotFound(w, r)
		}
	})

	var openMu sync.Mutex
	openConns := make(map[net.Conn]struct{})
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ConnState = func(c net.Conn, state http.ConnState) {
		openMu.Lock()
		defer openMu.Unlock()
		switch state {
		case http.StateNew:
			openConns[c] = struct{}{}
		case http.StateClosed, http.StateHijacked:
			delete(openConns, c)
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	baseTr := srv.Client().Transport.(*http.Transport).Clone()
	baseTr.TLSClientConfig = baseTr.TLSClientConfig.Clone()
	baseTr.TLSClientConfig.ServerName = "127.0.0.1"
	srvAddr := srv.Listener.Addr().String()
	dialer := &net.Dialer{}
	baseTr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err == nil && host == "93.184.216.34" {
			return dialer.DialContext(ctx, network, srvAddr)
		}
		return dialer.DialContext(ctx, network, addr)
	}
	baseClient := &http.Client{Transport: baseTr}
	t.Cleanup(baseClient.CloseIdleConnections)

	// One-shot StalkerClient on a public host triggers guardedCache transport cloning,
	// mimicking player_window.go calling CreateLinkForMedia and discarding sc.
	sc := &StalkerClient{
		PortalURL: "https://93.184.216.34/portal.php",
		MAC:       "00:1A:79:11:22:33",
		Client:    baseClient,
	}
	gotURL, err := sc.CreateLinkForMedia(context.Background(), "/media/file_1.mpg", "vod", "")
	if err != nil {
		t.Fatalf("CreateLinkForMedia failed: %v", err)
	}
	if gotURL != "https://93.184.216.34/play/movie.mp4" {
		t.Fatalf("resolved URL = %q, want https://93.184.216.34/play/movie.mp4", gotURL)
	}

	baseClient.CloseIdleConnections()

	deadline := time.Now().Add(2 * time.Second)
	for {
		openMu.Lock()
		n := len(openConns)
		openMu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server still has %d open idle connection(s) after one-shot CreateLinkForMedia + baseClient.CloseIdleConnections()", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
