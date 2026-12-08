package source

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/model"
)

// awaitReloadRequest fails the test when the post-recovery reload request never
// reaches the server; a swallowed cancellation would otherwise leave the test
// blocked on the goroutine forever.
func awaitReloadRequest(t *testing.T, reloadStarted <-chan struct{}) {
	t.Helper()
	select {
	case <-reloadStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("post-recovery category reload was never requested")
	}
}

const (
	recoveryLiveBody = `{"js":{"total_items":1,"max_page_items":1,"data":[
		{"id":"9","name":"News 24","cmd":"/media/ch_9.mpg","tv_genre_id":"1"}
	]}}`
	recoveryVODBody = `{"js":{"total_items":1,"max_page_items":1,"data":[
		{"id":"10","name":"Interstellar","cmd":"/media/file_10.mpg","category_id":"1"}
	]}}`
	recoverySeriesBody = `{"js":{"total_items":1,"max_page_items":1,"data":[
		{"id":"77","name":"Breaking Bad","category_id":"1"}
	]}}`
	recoveryCategories = `{"js":[{"id":"1","title":"Movies"}]}`
	recoverySeasons    = `{"js":{"total_items":1,"max_page_items":1,"data":[
		{"id":"s1","name":"Season 1","season_number":1,"is_season":true}
	]}}`
	recoveryEpisodes = `{"js":{"total_items":1,"max_page_items":1,"data":[
		{"id":"e1","name":"Pilot","episode_number":1,"cmd":"ffrt http://media.example/e1.ts"}
	]}}`
)

// TestStalkerSeededOptionalEndpoint404KeepsWorkingSession covers Codex finding
// #1 (repro A): optional account/genre/category lookups that 404 (or otherwise
// fail) must not discard a working persisted token or abort the catalogue
// fetch, even though a handshake would answer 503. This is the base 6b5f995c
// behaviour the T4 retrySeeded mode regressed.
func TestStalkerSeededOptionalEndpoint404KeepsWorkingSession(t *testing.T) {
	kinds := []struct {
		name  string
		body  string
		fetch func(ctx context.Context, client *http.Client, cfg *model.Config) (int, error)
	}{
		{
			name: "live",
			body: recoveryLiveBody,
			fetch: func(ctx context.Context, client *http.Client, cfg *model.Config) (int, error) {
				sc, err := NewStalkerClientForConfig(client, cfg)
				if err != nil {
					return 0, err
				}
				res, err := sc.FetchLive(ctx)
				if err != nil {
					return 0, err
				}
				return len(res.Channels), nil
			},
		},
		{
			name: "vod",
			body: recoveryVODBody,
			fetch: func(ctx context.Context, client *http.Client, cfg *model.Config) (int, error) {
				res, err := FetchStalkerVOD(ctx, client, cfg)
				if err != nil {
					return 0, err
				}
				return len(res.Items), nil
			},
		},
		{
			name: "series",
			body: recoverySeriesBody,
			fetch: func(ctx context.Context, client *http.Client, cfg *model.Config) (int, error) {
				res, err := FetchStalkerSeries(ctx, client, cfg)
				if err != nil {
					return 0, err
				}
				return len(res.Items), nil
			},
		},
	}

	for _, kind := range kinds {
		t.Run(kind.name, func(t *testing.T) {
			var handshakes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Query().Get("action") {
				case "handshake":
					handshakes.Add(1)
					http.Error(w, "service unavailable", http.StatusServiceUnavailable)
				case "get_main_info", "get_genres", "get_categories":
					http.NotFound(w, r)
				case "get_all_channels", "get_ordered_list":
					_, _ = w.Write([]byte(kind.body))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			cfg := seededStalkerConfig(srv.URL)
			n, err := kind.fetch(context.Background(), srv.Client(), cfg)
			if err != nil {
				t.Fatalf("seeded catalogue fetch failed after optional 404s: %v", err)
			}
			if n != 1 {
				t.Fatalf("catalogue items = %d, want 1 from the seeded session", n)
			}
			if got := handshakes.Load(); got != 0 {
				t.Fatalf("handshakes = %d, want 0 (optional 404 must not renegotiate)", got)
			}
			if cfg.MetaData["endpoint"] != srv.URL+"/server/load.php" || cfg.MetaData["token"] != seededStaleToken {
				t.Fatalf("working seeded session was rewritten: %v", cfg.MetaData)
			}
		})
	}
}

// TestStalkerSeededExplicitEmptyCatalogKeepsSession covers Codex finding #1
// (repro B) and the vod_series_test.go:975 contract: a genuinely empty
// catalogue that explicitly carries total_items/data is the portal's real
// state, so a persisted token must be reused without a handshake.
func TestStalkerSeededExplicitEmptyCatalogKeepsSession(t *testing.T) {
	var handshakes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("action") {
		case "handshake":
			handshakes.Add(1)
			_, _ = w.Write([]byte(`{"js":{"token":"` + rehandshakedToken + `"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_categories":
			_, _ = w.Write([]byte(`{"js":[]}`))
		case "get_ordered_list":
			_, _ = w.Write([]byte(`{"js":{"total_items":0,"data":[]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := seededStalkerConfig(srv.URL)
	res, err := FetchStalkerVOD(context.Background(), srv.Client(), cfg)
	if err != nil {
		t.Fatalf("explicit empty catalogue failed: %v", err)
	}
	if len(res.Items) != 0 {
		t.Fatalf("items = %d, want 0", len(res.Items))
	}
	if got := handshakes.Load(); got != 0 {
		t.Fatalf("handshakes = %d, want 0 for an explicitly empty catalogue", got)
	}
	if cfg.MetaData["token"] != seededStaleToken {
		t.Fatalf("seeded token = %q, want untouched %q", cfg.MetaData["token"], seededStaleToken)
	}
}

// TestStalkerSeededLiveChannelPageExpiryRehandshakes covers Codex finding #2
// (repro C): a stale seeded token answered with a bare {"js":[]} or an HTTP 5xx
// on the live channel request must renegotiate once and return the channels.
func TestStalkerSeededLiveChannelPageExpiryRehandshakes(t *testing.T) {
	for _, variant := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "empty_js_page", body: `{"js":[]}`},
		{name: "http_500", status: http.StatusInternalServerError},
	} {
		t.Run(variant.name, func(t *testing.T) {
			var handshakes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				w.Header().Set("Content-Type", "application/json")
				switch q.Get("action") {
				case "handshake":
					handshakes.Add(1)
					_, _ = w.Write([]byte(`{"js":{"token":"` + rehandshakedToken + `"}}`))
				case "get_profile":
					_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
				case "get_main_info":
					_, _ = w.Write([]byte(`{"js":{"phone":"13800000000"}}`))
				case "get_genres":
					_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"News"}]}`))
				case "get_all_channels":
					if q.Get("token") == seededStaleToken {
						if variant.status != 0 {
							http.Error(w, "stale session", variant.status)
							return
						}
						_, _ = w.Write([]byte(variant.body))
						return
					}
					_, _ = w.Write([]byte(recoveryLiveBody))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			sc := &StalkerClient{PortalURL: srv.URL, MAC: seededTestMAC, Client: srv.Client()}
			sc.SeedSession(srv.URL+"/server/load.php", seededStaleToken)
			res, err := sc.FetchLive(context.Background())
			if err != nil {
				t.Fatalf("live catalogue failed instead of renegotiating: %v", err)
			}
			if len(res.Channels) != 1 || res.Channels[0][model.KeyStreamID] != "9" {
				t.Fatalf("channels = %+v, want the single fresh-token channel", res.Channels)
			}
			if res.Channels[0].Group() != "News" {
				t.Fatalf("channel group = %q, want News", res.Channels[0].Group())
			}
			if got := handshakes.Load(); got != 1 {
				t.Fatalf("handshakes = %d, want exactly one renegotiation", got)
			}
			if _, token := sc.SessionMeta(); token != rehandshakedToken {
				t.Fatalf("active token = %q, want fresh %q", token, rehandshakedToken)
			}
		})
	}
}

// TestStalkerSeededItemPageExpiryRehandshakes covers Codex finding #2
// (repro D): valid categories followed by a bare {"js":[]} item page from the
// stale seeded token must renegotiate once and return the items under their
// real category rather than reporting an empty catalogue.
func TestStalkerSeededItemPageExpiryRehandshakes(t *testing.T) {
	kinds := []struct {
		name  string
		body  string
		fetch func(ctx context.Context, client *http.Client, cfg *model.Config) (int, []string, string, error)
	}{
		{
			name: "vod",
			body: recoveryVODBody,
			fetch: func(ctx context.Context, client *http.Client, cfg *model.Config) (int, []string, string, error) {
				res, err := FetchStalkerVOD(ctx, client, cfg)
				if err != nil {
					return 0, nil, "", err
				}
				if len(res.Items) == 0 {
					return 0, res.Categories, "", nil
				}
				return len(res.Items), res.Categories, res.Items[0].Group(), nil
			},
		},
		{
			name: "series",
			body: recoverySeriesBody,
			fetch: func(ctx context.Context, client *http.Client, cfg *model.Config) (int, []string, string, error) {
				res, err := FetchStalkerSeries(ctx, client, cfg)
				if err != nil {
					return 0, nil, "", err
				}
				if len(res.Items) == 0 {
					return 0, res.Categories, "", nil
				}
				return len(res.Items), res.Categories, res.Items[0].CategoryName, nil
			},
		},
	}

	for _, kind := range kinds {
		t.Run(kind.name, func(t *testing.T) {
			var handshakes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				w.Header().Set("Content-Type", "application/json")
				switch q.Get("action") {
				case "handshake":
					handshakes.Add(1)
					_, _ = w.Write([]byte(`{"js":{"token":"` + rehandshakedToken + `"}}`))
				case "get_profile":
					_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
				case "get_categories":
					_, _ = w.Write([]byte(recoveryCategories))
				case "get_ordered_list":
					if q.Get("token") == seededStaleToken {
						_, _ = w.Write([]byte(`{"js":[]}`))
						return
					}
					_, _ = w.Write([]byte(kind.body))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			cfg := seededStalkerConfig(srv.URL)
			n, cats, group, err := kind.fetch(context.Background(), srv.Client(), cfg)
			if err != nil {
				t.Fatalf("catalogue fetch failed instead of renegotiating: %v", err)
			}
			if n != 1 {
				t.Fatalf("items = %d, want 1 after the re-handshake", n)
			}
			if strings.Join(cats, "|") != "Movies" {
				t.Fatalf("categories = %v, want [Movies] reloaded under the fresh session", cats)
			}
			if group != "Movies" {
				t.Fatalf("item group = %q, want Movies (no uncategorized collapse)", group)
			}
			if got := handshakes.Load(); got != 1 {
				t.Fatalf("handshakes = %d, want exactly one renegotiation", got)
			}
			if cfg.MetaData["token"] != rehandshakedToken {
				t.Fatalf("cfg token = %q, want refreshed %q", cfg.MetaData["token"], rehandshakedToken)
			}
		})
	}
}

// TestStalkerSeededSeriesEpisodeExpiryRehandshakes covers Codex finding #2
// (repro E): a season list served by the seeded token followed by a stale
// empty episode page must renegotiate once and return the episodes. A previous
// non-empty page must not mark the session verified.
func TestStalkerSeededSeriesEpisodeExpiryRehandshakes(t *testing.T) {
	var handshakes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "handshake":
			handshakes.Add(1)
			_, _ = w.Write([]byte(`{"js":{"token":"` + rehandshakedToken + `"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_ordered_list":
			if q.Get("season_id") == "" {
				_, _ = w.Write([]byte(recoverySeasons))
				return
			}
			if q.Get("token") == seededStaleToken {
				_, _ = w.Write([]byte(`{"js":[]}`))
				return
			}
			_, _ = w.Write([]byte(recoveryEpisodes))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := seededStalkerConfig(srv.URL)
	info, err := FetchStalkerSeriesInfo(context.Background(), srv.Client(), cfg, SeriesItem{SeriesID: "77", Name: "Breaking Bad"})
	if err != nil {
		t.Fatalf("series info failed instead of renegotiating the stale episode page: %v", err)
	}
	if len(info.Seasons) != 1 || len(info.Seasons[0].Episodes) != 1 || info.Seasons[0].Episodes[0].Title != "Pilot" {
		t.Fatalf("seasons after renegotiation = %+v, want the Pilot episode", info.Seasons)
	}
	if got := handshakes.Load(); got != 1 {
		t.Fatalf("handshakes = %d, want exactly one renegotiation", got)
	}
	if cfg.MetaData["token"] != rehandshakedToken {
		t.Fatalf("cfg token = %q, want refreshed %q", cfg.MetaData["token"], rehandshakedToken)
	}
}

// TestStalkerSeededNullItemPageStillRenegotiates covers Codex finding #2
// (repro F): a raw {"js":[null]} page carries no usable item, so it must not
// count as catalogue data or mark the seeded session verified; it still
// renegotiates like a bare empty page.
func TestStalkerSeededNullItemPageStillRenegotiates(t *testing.T) {
	var handshakes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "handshake":
			handshakes.Add(1)
			_, _ = w.Write([]byte(`{"js":{"token":"` + rehandshakedToken + `"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_categories":
			_, _ = w.Write([]byte(recoveryCategories))
		case "get_ordered_list":
			if q.Get("token") == seededStaleToken {
				_, _ = w.Write([]byte(`{"js":[null]}`))
				return
			}
			_, _ = w.Write([]byte(recoveryVODBody))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := seededStalkerConfig(srv.URL)
	res, err := FetchStalkerVOD(context.Background(), srv.Client(), cfg)
	if err != nil {
		t.Fatalf("null-page catalogue failed instead of renegotiating: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].Name() != "Interstellar" {
		t.Fatalf("items = %+v, want Interstellar after the re-handshake", res.Items)
	}
	if got := handshakes.Load(); got != 1 {
		t.Fatalf("handshakes = %d, want exactly one renegotiation for a [null] page", got)
	}
}

// TestStalkerSeededVerifiedSessionTrustsEmptyCatalog covers Codex finding #2
// (repro F): a successful Live fetch and a successful playback link both prove
// the seeded token is valid, so a later bare-empty catalogue must be accepted
// as the portal's real state without another handshake.
func TestStalkerSeededVerifiedSessionTrustsEmptyCatalog(t *testing.T) {
	newEmptyCatalogServer := func(t *testing.T, handshakes *atomic.Int32) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			w.Header().Set("Content-Type", "application/json")
			switch q.Get("action") {
			case "handshake":
				handshakes.Add(1)
				_, _ = w.Write([]byte(`{"js":{"token":"` + rehandshakedToken + `"}}`))
			case "get_profile":
				_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
			case "get_main_info":
				_, _ = w.Write([]byte(`{"js":{"phone":"13800000000"}}`))
			case "get_genres":
				_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"News"}]}`))
			case "get_all_channels":
				_, _ = w.Write([]byte(recoveryLiveBody))
			case "create_link":
				_, _ = w.Write([]byte(`{"js":{"cmd":"http://` + r.Host + `/play/x.mp4"}}`))
			case "get_categories", "get_ordered_list":
				_, _ = w.Write([]byte(`{"js":[]}`))
			default:
				http.NotFound(w, r)
			}
		}))
	}

	t.Run("live_success", func(t *testing.T) {
		var handshakes atomic.Int32
		srv := newEmptyCatalogServer(t, &handshakes)
		defer srv.Close()

		sc := &StalkerClient{PortalURL: srv.URL, MAC: seededTestMAC, Client: srv.Client()}
		sc.SeedSession(srv.URL+"/server/load.php", seededStaleToken)
		if _, err := sc.FetchLive(context.Background()); err != nil {
			t.Fatalf("FetchLive on the seeded session: %v", err)
		}
		res, err := sc.FetchVOD(context.Background())
		if err != nil {
			t.Fatalf("FetchVOD after a proven session: %v", err)
		}
		if len(res.Items) != 0 {
			t.Fatalf("items = %d, want the portal's empty catalogue", len(res.Items))
		}
		if got := handshakes.Load(); got != 0 {
			t.Fatalf("handshakes = %d, want 0 once Live proved the seeded token works", got)
		}
	})

	t.Run("playback_success", func(t *testing.T) {
		var handshakes atomic.Int32
		srv := newEmptyCatalogServer(t, &handshakes)
		defer srv.Close()

		sc := &StalkerClient{PortalURL: srv.URL, MAC: seededTestMAC, Client: srv.Client()}
		sc.SeedSession(srv.URL+"/server/load.php", seededStaleToken)
		if _, err := sc.CreateLink(context.Background(), "/media/ch_9.mpg"); err != nil {
			t.Fatalf("CreateLink on the seeded session: %v", err)
		}
		res, err := sc.FetchVOD(context.Background())
		if err != nil {
			t.Fatalf("FetchVOD after a proven session: %v", err)
		}
		if len(res.Items) != 0 {
			t.Fatalf("items = %d, want the portal's empty catalogue", len(res.Items))
		}
		if got := handshakes.Load(); got != 0 {
			t.Fatalf("handshakes = %d, want 0 once playback proved the seeded token works", got)
		}
	})
}

// newCanceledProfileServer serves a seeded-session auth rejection and then a
// handshake whose get_profile blocks until the caller cancels. The provisional
// handshake token must never be committed next to the old endpoint.
func newCanceledProfileServer(t *testing.T) (srv *httptest.Server, profileStarted <-chan struct{}, handshakes *atomic.Int32) {
	t.Helper()
	started := make(chan struct{})
	var once sync.Once
	var count atomic.Int32
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case q.Get("action") == "handshake":
			count.Add(1)
			_, _ = w.Write([]byte(`{"js":{"token":"provisional-token"}}`))
		case q.Get("metrics") != "":
			once.Do(func() { close(started) })
			<-r.Context().Done()
		default:
			// The seeded catalogue request is auth-rejected so the client
			// attempts a renegotiation.
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	return srv, started, &count
}

// TestStalkerCanceledGetProfileKeepsConfigMeta covers Codex finding #3: a
// canceled get_profile must not publish the provisional (endpoint, token) pair
// into cfg.MetaData, and the operation must surface context.Canceled.
func TestStalkerCanceledGetProfileKeepsConfigMeta(t *testing.T) {
	srv, profileStarted, handshakes := newCanceledProfileServer(t)
	defer srv.Close()

	cfg := &model.Config{
		ID:        "stalker-canceled-profile",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL,
		Password:  seededTestMAC,
		MetaData: map[string]string{
			"endpoint": srv.URL + "/old/portal.php",
			"token":    seededStaleToken,
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := FetchStalkerSeriesInfo(ctx, srv.Client(), cfg, SeriesItem{SeriesID: "77"})
		errCh <- err
	}()
	<-profileStarted
	cancel()
	err := <-errCh
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("FetchStalkerSeriesInfo error = %v, want context.Canceled", err)
	}
	if handshakes.Load() != 1 {
		t.Fatalf("handshakes = %d, want the single canceled attempt", handshakes.Load())
	}
	if cfg.MetaData["endpoint"] != srv.URL+"/old/portal.php" || cfg.MetaData["token"] != seededStaleToken {
		t.Fatalf("canceled negotiation mutated cfg.MetaData: %v", cfg.MetaData)
	}
}

// TestStalkerCanceledGetProfileKeepsClientSession pins the same atomicity on
// the client itself: the provisional token must not be committed beside the
// previous endpoint, and the seeded pair must stay usable.
func TestStalkerCanceledGetProfileKeepsClientSession(t *testing.T) {
	srv, profileStarted, _ := newCanceledProfileServer(t)
	defer srv.Close()

	sc := &StalkerClient{PortalURL: srv.URL, MAC: seededTestMAC, Client: srv.Client()}
	sc.SeedSession(srv.URL+"/old/portal.php", seededStaleToken)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := sc.FetchSeriesInfo(ctx, SeriesItem{SeriesID: "77"})
		errCh <- err
	}()
	<-profileStarted
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("FetchSeriesInfo error = %v, want context.Canceled", err)
	}
	endpoint, token := sc.SessionMeta()
	if endpoint != srv.URL+"/old/portal.php" || token != seededStaleToken {
		t.Fatalf("SessionMeta = (%q, %q), want the untouched seeded pair", endpoint, token)
	}
}

// TestStalkerSyncConfigMetaSharesMetaDataMapSafely covers Codex finding #4:
// configs that share one MetaData map must be syncable concurrently (run under
// -race) because SyncConfigMeta replaces the map copy-on-write instead of
// mutating the shared map in place.
func TestStalkerSyncConfigMetaSharesMetaDataMapSafely(t *testing.T) {
	endpoint := "http://portal.example/server/load.php"
	oldEndpoint := "http://old.example/portal.php"
	oldToken := "shared-old-token"
	shared := map[string]string{
		"endpoint": oldEndpoint,
		"token":    oldToken,
		"keep":     "user-value",
	}
	scA := &StalkerClient{resolvedEndpoint: endpoint, token: "token-a"}
	scB := &StalkerClient{resolvedEndpoint: endpoint, token: "token-b"}

	// Every pair shares the one map, and each distinct config struct is synced
	// by exactly one goroutine; the pairs run concurrently so an in-place
	// mutation of the shared map would trip the race detector.
	type pair struct{ a, b *model.Config }
	pairs := make([]pair, 0, 64)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 64 {
		p := pair{
			a: &model.Config{ID: "sync-a", MetaData: shared},
			b: &model.Config{ID: "sync-b", MetaData: shared},
		}
		pairs = append(pairs, p)
		wg.Add(2)
		go func(cfg *model.Config) {
			defer wg.Done()
			<-start
			scA.SyncConfigMeta(cfg)
		}(p.a)
		go func(cfg *model.Config) {
			defer wg.Done()
			<-start
			scB.SyncConfigMeta(cfg)
		}(p.b)
	}
	close(start)
	wg.Wait()

	for _, p := range pairs {
		if p.a.MetaData["token"] != "token-a" || p.a.MetaData["endpoint"] != endpoint {
			t.Fatalf("cfgA metadata = %v, want token-a", p.a.MetaData)
		}
		if p.b.MetaData["token"] != "token-b" || p.b.MetaData["endpoint"] != endpoint {
			t.Fatalf("cfgB metadata = %v, want token-b", p.b.MetaData)
		}
	}
	if shared["token"] != oldToken || shared["endpoint"] != oldEndpoint || shared["keep"] != "user-value" {
		t.Fatalf("shared MetaData map was mutated in place: %v", shared)
	}
	if reflect.ValueOf(pairs[0].a.MetaData).Pointer() == reflect.ValueOf(pairs[0].b.MetaData).Pointer() {
		t.Fatal("both configs kept the shared MetaData map; want per-config copies")
	}
}

// TestStalkerSyncConfigMetaSkipsUnchangedMap pins the change check: syncing an
// already-matching session must not replace the config's map.
func TestStalkerSyncConfigMetaSkipsUnchangedMap(t *testing.T) {
	endpoint := "http://portal.example/server/load.php"
	meta := map[string]string{"endpoint": endpoint, "token": "token"}
	cfg := &model.Config{ID: "sync-unchanged", MetaData: meta}
	sc := &StalkerClient{resolvedEndpoint: endpoint, token: "token"}

	if !sc.SyncConfigMeta(cfg) {
		t.Fatal("SyncConfigMeta reported no session")
	}
	if reflect.ValueOf(cfg.MetaData).Pointer() != reflect.ValueOf(meta).Pointer() {
		t.Fatal("SyncConfigMeta replaced an unchanged MetaData map")
	}
}

// TestStalkerSeededLiveUsesOrderedListFallbackBeforeRehandshake covers Codex
// T4-R3 finding #1: a bare {"js":[]} or a non-auth failure from get_all_channels
// on a seeded session must first fall back to get_ordered_list on that same
// session. The fallback catalogue is real, so the handshake (here a 503) must
// never be attempted and the seeded session must survive untouched.
func TestStalkerSeededLiveUsesOrderedListFallbackBeforeRehandshake(t *testing.T) {
	for _, variant := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "bare_empty_page", body: `{"js":[]}`},
		{name: "http_500", status: http.StatusInternalServerError},
	} {
		t.Run(variant.name, func(t *testing.T) {
			var handshakes, ordered atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Query().Get("action") {
				case "handshake":
					handshakes.Add(1)
					http.Error(w, "service unavailable", http.StatusServiceUnavailable)
				case "get_main_info", "get_genres":
					http.NotFound(w, r)
				case "get_all_channels":
					if variant.status != 0 {
						http.Error(w, "catalogue unavailable", variant.status)
						return
					}
					_, _ = w.Write([]byte(variant.body))
				case "get_ordered_list":
					ordered.Add(1)
					_, _ = w.Write([]byte(`{"js":{"total_items":1,"max_page_items":1,"data":[
						{"id":"9","name":"News 24","cmd":"/media/ch_9.mpg","tv_genre_id":"1"}
					]}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			sc := &StalkerClient{PortalURL: srv.URL, MAC: seededTestMAC, Client: srv.Client()}
			sc.SeedSession(srv.URL+"/server/load.php", seededStaleToken)
			res, err := sc.FetchLive(context.Background())
			if err != nil {
				t.Fatalf("live catalogue should use the get_ordered_list fallback: %v", err)
			}
			if len(res.Channels) != 1 || res.Channels[0][model.KeyStreamID] != "9" {
				t.Fatalf("channels = %+v, want the single ordered-list channel", res.Channels)
			}
			if got := handshakes.Load(); got != 0 {
				t.Fatalf("handshakes = %d, want 0 while get_ordered_list serves the catalogue", got)
			}
			if ordered.Load() == 0 {
				t.Fatal("get_ordered_list fallback was never requested")
			}
			if _, token := sc.SessionMeta(); token != seededStaleToken {
				t.Fatalf("seeded session was renegotiated: token = %q", token)
			}
		})
	}
}

// TestStalkerSameTokenEndpointSwitchReloadsCategories covers Codex T4-R3
// finding #2: when a stale seeded endpoint renegotiates to a new endpoint that
// issues the SAME token string, the catalogue must still reload the genres /
// categories from the new endpoint and group the items under its names. A
// token-only comparison misses this recovery.
func TestStalkerSameTokenEndpointSwitchReloadsCategories(t *testing.T) {
	type kind struct {
		name       string
		itemAction string
		itemBody   string
		fetch      func(t *testing.T, srv *httptest.Server, cfg *model.Config) (items int, categories []string, group, endpoint, token string)
	}
	kinds := []kind{
		{
			name:       "live",
			itemAction: "get_all_channels",
			itemBody:   recoveryLiveBody,
			fetch: func(t *testing.T, srv *httptest.Server, cfg *model.Config) (int, []string, string, string, string) {
				t.Helper()
				sc, err := NewStalkerClientForConfig(srv.Client(), cfg)
				if err != nil {
					t.Fatalf("NewStalkerClientForConfig: %v", err)
				}
				res, err := sc.FetchLive(context.Background())
				if err != nil {
					t.Fatalf("FetchLive after same-token endpoint switch: %v", err)
				}
				endpoint, token := sc.SessionMeta()
				if len(res.Channels) != 1 {
					return len(res.Channels), res.Categories, "", endpoint, token
				}
				return len(res.Channels), res.Categories, res.Channels[0].Group(), endpoint, token
			},
		},
		{
			name:       "vod",
			itemAction: "get_ordered_list",
			itemBody:   recoveryVODBody,
			fetch: func(t *testing.T, srv *httptest.Server, cfg *model.Config) (int, []string, string, string, string) {
				t.Helper()
				res, err := FetchStalkerVOD(context.Background(), srv.Client(), cfg)
				if err != nil {
					t.Fatalf("FetchStalkerVOD after same-token endpoint switch: %v", err)
				}
				if len(res.Items) != 1 {
					return len(res.Items), res.Categories, "", cfg.MetaData["endpoint"], cfg.MetaData["token"]
				}
				return len(res.Items), res.Categories, res.Items[0].Group(), cfg.MetaData["endpoint"], cfg.MetaData["token"]
			},
		},
		{
			name:       "series",
			itemAction: "get_ordered_list",
			itemBody:   recoverySeriesBody,
			fetch: func(t *testing.T, srv *httptest.Server, cfg *model.Config) (int, []string, string, string, string) {
				t.Helper()
				res, err := FetchStalkerSeries(context.Background(), srv.Client(), cfg)
				if err != nil {
					t.Fatalf("FetchStalkerSeries after same-token endpoint switch: %v", err)
				}
				if len(res.Items) != 1 {
					return len(res.Items), res.Categories, "", cfg.MetaData["endpoint"], cfg.MetaData["token"]
				}
				return len(res.Items), res.Categories, res.Items[0].CategoryName, cfg.MetaData["endpoint"], cfg.MetaData["token"]
			},
		},
	}

	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			var handshakes, freshCategories atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				legacy := strings.HasPrefix(r.URL.Path, "/old/")
				w.Header().Set("Content-Type", "application/json")
				switch q.Get("action") {
				case "handshake":
					if legacy {
						t.Errorf("handshake attempted on the seeded legacy endpoint")
					}
					handshakes.Add(1)
					// The new endpoint issues the same token string as the stale one.
					_, _ = w.Write([]byte(`{"js":{"token":"` + seededStaleToken + `"}}`))
				case "get_profile":
					_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
				case "get_genres", "get_categories":
					if legacy {
						_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Old"}]}`))
						return
					}
					freshCategories.Add(1)
					_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Current"}]}`))
				case k.itemAction:
					if legacy {
						_, _ = w.Write([]byte(`{"js":[]}`))
						return
					}
					_, _ = w.Write([]byte(k.itemBody))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			cfg := &model.Config{
				ID:        "stalker-same-token-" + k.name,
				Type:      model.ConfigTypeStalker,
				RemoteURL: srv.URL,
				Password:  seededTestMAC,
				MetaData: map[string]string{
					"endpoint": srv.URL + "/old/portal.php",
					"token":    seededStaleToken,
				},
			}
			n, categories, group, endpoint, token := k.fetch(t, srv, cfg)
			if n != 1 {
				t.Fatalf("items = %d, want 1 after the same-token endpoint switch", n)
			}
			if strings.Join(categories, "|") != "Current" {
				t.Fatalf("categories = %v, want [Current] from the new endpoint", categories)
			}
			if group != "Current" {
				t.Fatalf("item group = %q, want Current (old endpoint categories were kept)", group)
			}
			if got := handshakes.Load(); got != 1 {
				t.Fatalf("handshakes = %d, want exactly one renegotiation", got)
			}
			if freshCategories.Load() == 0 {
				t.Fatal("categories were never reloaded from the new endpoint")
			}
			if endpoint != srv.URL+"/server/load.php" || token != seededStaleToken {
				t.Fatalf("session = (%q, %q), want the recovered endpoint with the same token", endpoint, token)
			}
		})
	}
}

// TestStalkerCanceledPostRecoveryCategoryReload covers Codex T4-R3 finding #3:
// after a successful mid-flow recovery, a canceled get_categories / get_genres
// reload must surface context.Canceled instead of being swallowed as an empty
// category map. FetchStalkerVOD/FetchStalkerSeries must then leave the stored
// (endpoint, token) untouched.
func TestStalkerCanceledPostRecoveryCategoryReload(t *testing.T) {
	newCanceledReloadServer := func(t *testing.T, itemAction, itemBody string) (srv *httptest.Server, reloadStarted <-chan struct{}) {
		t.Helper()
		started := make(chan struct{})
		var once sync.Once
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			legacy := strings.HasPrefix(r.URL.Path, "/old/")
			w.Header().Set("Content-Type", "application/json")
			switch q.Get("action") {
			case "handshake":
				_, _ = w.Write([]byte(`{"js":{"token":"` + rehandshakedToken + `"}}`))
			case "get_profile":
				_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
			case "get_genres", "get_categories":
				if legacy {
					_, _ = w.Write([]byte(`{"js":[]}`))
					return
				}
				once.Do(func() { close(started) })
				<-r.Context().Done()
			case itemAction:
				if legacy {
					_, _ = w.Write([]byte(`{"js":[]}`))
					return
				}
				_, _ = w.Write([]byte(itemBody))
			default:
				http.NotFound(w, r)
			}
		}))
		return srv, started
	}

	t.Run("vod", func(t *testing.T) {
		srv, reloadStarted := newCanceledReloadServer(t, "get_ordered_list", recoveryVODBody)
		defer srv.Close()

		cfg := seededStalkerConfigAt(srv.URL, srv.URL+"/old/portal.php")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, err := FetchStalkerVOD(ctx, srv.Client(), cfg)
			errCh <- err
		}()
		awaitReloadRequest(t, reloadStarted)
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("FetchStalkerVOD error = %v, want context.Canceled", err)
		}
		if cfg.MetaData["endpoint"] != srv.URL+"/old/portal.php" || cfg.MetaData["token"] != seededStaleToken {
			t.Fatalf("canceled category reload mutated cfg.MetaData: %v", cfg.MetaData)
		}
	})

	t.Run("series", func(t *testing.T) {
		srv, reloadStarted := newCanceledReloadServer(t, "get_ordered_list", recoverySeriesBody)
		defer srv.Close()

		cfg := seededStalkerConfigAt(srv.URL, srv.URL+"/old/portal.php")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, err := FetchStalkerSeries(ctx, srv.Client(), cfg)
			errCh <- err
		}()
		awaitReloadRequest(t, reloadStarted)
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("FetchStalkerSeries error = %v, want context.Canceled", err)
		}
		if cfg.MetaData["endpoint"] != srv.URL+"/old/portal.php" || cfg.MetaData["token"] != seededStaleToken {
			t.Fatalf("canceled category reload mutated cfg.MetaData: %v", cfg.MetaData)
		}
	})

	t.Run("live", func(t *testing.T) {
		srv, reloadStarted := newCanceledReloadServer(t, "get_all_channels", recoveryLiveBody)
		defer srv.Close()

		sc := &StalkerClient{PortalURL: srv.URL, MAC: seededTestMAC, Client: srv.Client()}
		sc.SeedSession(srv.URL+"/old/portal.php", seededStaleToken)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, err := sc.FetchLive(ctx)
			errCh <- err
		}()
		awaitReloadRequest(t, reloadStarted)
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("FetchLive error = %v, want context.Canceled", err)
		}
	})
}

// seededStalkerConfigAt builds a Stalker config seeded with the recovered
// endpoint/token under an explicit legacy endpoint.
func seededStalkerConfigAt(portalURL, endpoint string) *model.Config {
	return &model.Config{
		ID:        "stalker-canceled-reload",
		Type:      model.ConfigTypeStalker,
		RemoteURL: portalURL,
		Password:  seededTestMAC,
		MetaData: map[string]string{
			"endpoint": endpoint,
			"token":    seededStaleToken,
		},
	}
}

// TestStalkerLiveKeepsOrderedListRecoveryAcrossGenreReload covers Codex T4-R4
// finding #1: after get_ordered_list recovers a stale seeded session, the genre
// reload must regroup the recovered channels in memory. Re-reading the live
// pages after the reload would hit the recovered endpoint's get_all_channels
// (here HTTP 500) and throw away the catalogue the fallback just recovered.
func TestStalkerLiveKeepsOrderedListRecoveryAcrossGenreReload(t *testing.T) {
	var handshakes, newAllChannels atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		legacy := strings.HasPrefix(r.URL.Path, "/old/")
		w.Header().Set("Content-Type", "application/json")
		switch q.Get("action") {
		case "handshake":
			if legacy {
				t.Errorf("handshake attempted on the seeded legacy endpoint")
			}
			handshakes.Add(1)
			_, _ = w.Write([]byte(`{"js":{"token":"` + rehandshakedToken + `"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_main_info":
			_, _ = w.Write([]byte(`{"js":{"phone":"13800000000"}}`))
		case "get_genres":
			if legacy {
				_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Old"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Current"}]}`))
		case "get_all_channels":
			if legacy {
				// The seeded endpoint lost the probe action...
				http.NotFound(w, r)
				return
			}
			// ...and the recovered endpoint's all-channels action is broken.
			newAllChannels.Add(1)
			http.Error(w, "catalogue unavailable", http.StatusInternalServerError)
		case "get_ordered_list":
			if legacy {
				// The recovered fallback starts from this auth rejection.
				http.Error(w, "token expired", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"js":{"total_items":1,"max_page_items":1,"data":[
				{"id":"9","name":"News 24","cmd":"/media/ch_9.mpg","tv_genre_id":"1"}
			]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sc := &StalkerClient{PortalURL: srv.URL, MAC: seededTestMAC, Client: srv.Client()}
	sc.SeedSession(srv.URL+"/old/portal.php", seededStaleToken)
	res, err := sc.FetchLive(context.Background())
	if err != nil {
		t.Fatalf("FetchLive discarded the recovered get_ordered_list channel: %v", err)
	}
	if len(res.Channels) != 1 || res.Channels[0][model.KeyStreamID] != "9" {
		t.Fatalf("channels = %+v, want the single recovered ordered-list channel", res.Channels)
	}
	if group := res.Channels[0].Group(); group != "Current" {
		t.Fatalf("channel group = %q, want Current from the recovered endpoint's genres", group)
	}
	if strings.Join(res.Categories, "|") != "Current" {
		t.Fatalf("categories = %v, want [Current] reloaded from the recovered endpoint", res.Categories)
	}
	if got := handshakes.Load(); got != 1 {
		t.Fatalf("handshakes = %d, want exactly one renegotiation", got)
	}
	if got := newAllChannels.Load(); got != 0 {
		t.Fatalf("get_all_channels on the recovered endpoint = %d requests, want 0 (regroup in memory)", got)
	}
}

// TestStalkerFreshSessionOrderedListFallback covers the other half of Codex
// T4-R4 finding #1: a freshly negotiated (non-seeded) session whose
// get_all_channels fails with a non-auth HTTP error must still fall back to
// get_ordered_list instead of surfacing the all-channels failure.
func TestStalkerFreshSessionOrderedListFallback(t *testing.T) {
	var handshakes, ordered atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("action") {
		case "handshake":
			handshakes.Add(1)
			_, _ = w.Write([]byte(`{"js":{"token":"` + rehandshakedToken + `"}}`))
		case "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case "get_main_info", "get_genres":
			http.NotFound(w, r)
		case "get_all_channels":
			http.Error(w, "catalogue unavailable", http.StatusInternalServerError)
		case "get_ordered_list":
			ordered.Add(1)
			_, _ = w.Write([]byte(`{"js":{"total_items":1,"max_page_items":1,"data":[
				{"id":"9","name":"News 24","cmd":"/media/ch_9.mpg","tv_genre_id":"1"}
			]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// No seeded session: the client negotiates fresh, then get_all_channels
	// fails with a non-auth HTTP error.
	sc := &StalkerClient{PortalURL: srv.URL, MAC: seededTestMAC, Client: srv.Client()}
	res, err := sc.FetchLive(context.Background())
	if err != nil {
		t.Fatalf("fresh session discarded the get_ordered_list fallback: %v", err)
	}
	if len(res.Channels) != 1 || res.Channels[0][model.KeyStreamID] != "9" {
		t.Fatalf("channels = %+v, want the ordered-list channel", res.Channels)
	}
	if got := handshakes.Load(); got != 1 {
		t.Fatalf("handshakes = %d, want the single fresh negotiation", got)
	}
	if ordered.Load() == 0 {
		t.Fatal("get_ordered_list fallback was never requested on the fresh session")
	}
}

// TestStalkerExplicitlyEmptyOrderedListDoesNotRenegotiate covers Codex T4-R4
// finding #2: when get_ordered_list explicitly confirms an empty catalogue
// (total_items/max_page_items/data markers present), the portal's state is
// real. FetchLive must return ErrKindZeroChannels without a handshake even
// though get_all_channels answered a bare {"js":[]}.
func TestStalkerExplicitlyEmptyOrderedListDoesNotRenegotiate(t *testing.T) {
	var handshakes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("action") {
		case "handshake":
			handshakes.Add(1)
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		case "get_main_info", "get_genres":
			http.NotFound(w, r)
		case "get_all_channels":
			_, _ = w.Write([]byte(`{"js":[]}`))
		case "get_ordered_list":
			_, _ = w.Write([]byte(`{"js":{"total_items":0,"max_page_items":1,"data":[]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sc := &StalkerClient{PortalURL: srv.URL, MAC: seededTestMAC, Client: srv.Client()}
	sc.SeedSession(srv.URL+"/server/load.php", seededStaleToken)
	_, err := sc.FetchLive(context.Background())
	var sourceErr *model.SourceError
	if !errors.As(err, &sourceErr) || sourceErr.Kind != model.ErrKindZeroChannels {
		t.Fatalf("FetchLive error = %v, want ErrKindZeroChannels for an explicitly empty catalogue", err)
	}
	if got := handshakes.Load(); got != 0 {
		t.Fatalf("handshakes = %d, want 0 when get_ordered_list explicitly confirmed an empty catalogue", got)
	}
}

// TestStalkerPaginatedRecoveryShorterNewCatalog covers the Codex XHigh finding
// on T4-R4: page 2 of the old endpoint fails (HTTP 500 for VOD/Series, an auth
// rejection for live because its fallback only renegotiates on auth errors),
// the request renegotiates to an endpoint issuing the SAME token whose
// catalogue is shorter (its page 2 answers HTTP 404 because it only has one
// page), and pagination must still restart from page 1 on the recovered
// session instead of surfacing the new endpoint's page-2 error. VOD, Series and
// the live get_ordered_list fallback all keep the recovered catalogue ([201]
// for a one-page catalogue, [201 202] for a two-page one) under Current.
func TestStalkerPaginatedRecoveryShorterNewCatalog(t *testing.T) {
	mediaItem := func(kind, id, name string) string {
		switch kind {
		case "live":
			return `{"id":"` + id + `","name":"` + name + `","cmd":"/media/ch_` + id + `.mpg","tv_genre_id":"1"}`
		case "series":
			return `{"id":"` + id + `","name":"` + name + `","category_id":"1"}`
		default:
			return `{"id":"` + id + `","name":"` + name + `","cmd":"/media/file_` + id + `.mpg","category_id":"1"}`
		}
	}
	pageBody := func(total int, item string) string {
		return `{"js":{"total_items":` + strconv.Itoa(total) + `,"max_page_items":1,"data":[` + item + `]}}`
	}

	kinds := []struct {
		name     string
		itemKind string
		wantType string
		oldPage2 int
		fetch    func(ctx context.Context, client *http.Client, cfg *model.Config) (ids, groups, categories []string, err error)
	}{
		{
			name:     "vod",
			itemKind: "vod",
			wantType: "vod",
			oldPage2: http.StatusInternalServerError,
			fetch: func(ctx context.Context, client *http.Client, cfg *model.Config) ([]string, []string, []string, error) {
				res, err := FetchStalkerVOD(ctx, client, cfg)
				if err != nil {
					return nil, nil, nil, err
				}
				ids := make([]string, 0, len(res.Items))
				groups := make([]string, 0, len(res.Items))
				for _, item := range res.Items {
					ids = append(ids, item[model.KeyStreamID])
					groups = append(groups, item.Group())
				}
				return ids, groups, res.Categories, nil
			},
		},
		{
			name:     "series",
			itemKind: "series",
			wantType: "series",
			oldPage2: http.StatusInternalServerError,
			fetch: func(ctx context.Context, client *http.Client, cfg *model.Config) ([]string, []string, []string, error) {
				res, err := FetchStalkerSeries(ctx, client, cfg)
				if err != nil {
					return nil, nil, nil, err
				}
				ids := make([]string, 0, len(res.Items))
				groups := make([]string, 0, len(res.Items))
				for _, item := range res.Items {
					ids = append(ids, item.SeriesID)
					groups = append(groups, item.CategoryName)
				}
				return ids, groups, res.Categories, nil
			},
		},
		{
			name:     "live",
			itemKind: "live",
			wantType: "itv",
			oldPage2: http.StatusUnauthorized,
			fetch: func(ctx context.Context, client *http.Client, cfg *model.Config) ([]string, []string, []string, error) {
				sc, err := NewStalkerClientForConfig(client, cfg)
				if err != nil {
					return nil, nil, nil, err
				}
				res, err := sc.FetchLive(ctx)
				if err != nil {
					return nil, nil, nil, err
				}
				ids := make([]string, 0, len(res.Channels))
				groups := make([]string, 0, len(res.Channels))
				for _, ch := range res.Channels {
					ids = append(ids, ch[model.KeyStreamID])
					groups = append(groups, ch.Group())
				}
				return ids, groups, res.Categories, nil
			},
		},
	}

	for _, spec := range kinds {
		for _, newPages := range []int{1, 2} {
			wantIDs := "201"
			wantGroups := "Current"
			if newPages == 2 {
				wantIDs = "201,202"
				wantGroups = "Current,Current"
			}
			t.Run(spec.name+"/new_pages_"+strconv.Itoa(newPages), func(t *testing.T) {
				var handshakes atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					q := r.URL.Query()
					legacy := strings.HasPrefix(r.URL.Path, "/old/")
					w.Header().Set("Content-Type", "application/json")
					switch q.Get("action") {
					case "handshake":
						if legacy {
							t.Errorf("handshake attempted on the seeded legacy endpoint")
						}
						handshakes.Add(1)
						// The recovered endpoint issues the SAME token as the seeded one.
						_, _ = w.Write([]byte(`{"js":{"token":"` + seededStaleToken + `"}}`))
					case "get_profile", "get_main_info":
						_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
					case "get_genres", "get_categories":
						if legacy {
							_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Old"}]}`))
							return
						}
						_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Current"}]}`))
					case "get_all_channels":
						// Live only: both endpoints fail this action, so the
						// get_ordered_list fallback carries the catalogue.
						http.Error(w, "catalogue unavailable", http.StatusInternalServerError)
					case "get_ordered_list":
						if q.Get("type") != spec.wantType {
							http.NotFound(w, r)
							return
						}
						if legacy {
							if q.Get("p") == "1" {
								_, _ = w.Write([]byte(pageBody(2, mediaItem(spec.itemKind, "101", "Old item"))))
								return
							}
							http.Error(w, "page unavailable", spec.oldPage2)
							return
						}
						switch {
						case q.Get("p") == "1":
							_, _ = w.Write([]byte(pageBody(newPages, mediaItem(spec.itemKind, "201", "New item"))))
						case q.Get("p") == "2" && newPages >= 2:
							_, _ = w.Write([]byte(pageBody(newPages, mediaItem(spec.itemKind, "202", "New item 2"))))
						default:
							// The recovered catalogue is shorter: it has no page 2.
							http.NotFound(w, r)
						}
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				cfg := seededStalkerConfigAt(srv.URL, srv.URL+"/old/portal.php")
				ids, groups, categories, err := spec.fetch(context.Background(), srv.Client(), cfg)
				if err != nil {
					t.Fatalf("%s fetch failed instead of restarting on the recovered endpoint: %v", spec.name, err)
				}
				if got := strings.Join(ids, ","); got != wantIDs {
					t.Fatalf("%s ids = %v, want [%s] restarted on the recovered endpoint (not the old page-1 mix)", spec.name, ids, wantIDs)
				}
				if got := strings.Join(groups, ","); got != wantGroups {
					t.Fatalf("%s groups = %v, want [%s] from the recovered endpoint's categories", spec.name, groups, wantGroups)
				}
				if got := strings.Join(categories, "|"); got != "Current" {
					t.Fatalf("%s categories = %v, want [Current] reloaded after recovery", spec.name, categories)
				}
				if got := handshakes.Load(); got != 1 {
					t.Fatalf("%s handshakes = %d, want exactly one renegotiation", spec.name, got)
				}
			})
		}
	}
}

// TestStalkerPaginatedRecoveryRestartsOnNewEndpoint covers Codex T4-R4 finding
// #3: when page 2 of the old endpoint fails and the request renegotiates to a
// new endpoint issuing the SAME token, page 2 of the new endpoint must not be
// stitched onto page 1 of the old one. Pagination restarts from page 1 on the
// recovered session so the catalogue is [new page 1, new page 2].
func TestStalkerPaginatedRecoveryRestartsOnNewEndpoint(t *testing.T) {
	vodItem := func(id, name string) string {
		return `{"id":"` + id + `","name":"` + name + `","cmd":"/media/file_` + id + `.mpg","category_id":"1"}`
	}
	seriesItem := func(id, name string) string {
		return `{"id":"` + id + `","name":"` + name + `","category_id":"1"}`
	}
	pageBody := func(item string) string {
		return `{"js":{"total_items":2,"max_page_items":1,"data":[` + item + `]}}`
	}

	newRecoveryServer := func(t *testing.T, mediaType string, item func(id, name string) string) (*httptest.Server, *atomic.Int32) {
		t.Helper()
		var handshakes atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			legacy := strings.HasPrefix(r.URL.Path, "/old/")
			w.Header().Set("Content-Type", "application/json")
			switch q.Get("action") {
			case "handshake":
				if legacy {
					t.Errorf("handshake attempted on the seeded legacy endpoint")
				}
				handshakes.Add(1)
				// The recovered endpoint issues the SAME token as the seeded one.
				_, _ = w.Write([]byte(`{"js":{"token":"` + seededStaleToken + `"}}`))
			case "get_profile":
				_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
			case "get_categories":
				if legacy {
					_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Old"}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"Current"}]}`))
			case "get_ordered_list":
				if q.Get("type") != mediaType {
					http.NotFound(w, r)
					return
				}
				if legacy {
					if q.Get("p") == "1" {
						_, _ = w.Write([]byte(pageBody(item("101", "Old item"))))
						return
					}
					http.Error(w, "page unavailable", http.StatusInternalServerError)
					return
				}
				switch q.Get("p") {
				case "1":
					_, _ = w.Write([]byte(pageBody(item("201", "New item"))))
				case "2":
					_, _ = w.Write([]byte(pageBody(item("202", "New item 2"))))
				default:
					_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":1,"data":[]}}`))
				}
			default:
				http.NotFound(w, r)
			}
		}))
		return srv, &handshakes
	}

	t.Run("vod", func(t *testing.T) {
		srv, handshakes := newRecoveryServer(t, "vod", vodItem)
		defer srv.Close()

		cfg := seededStalkerConfigAt(srv.URL, srv.URL+"/old/portal.php")
		res, err := FetchStalkerVOD(context.Background(), srv.Client(), cfg)
		if err != nil {
			t.Fatalf("FetchStalkerVOD failed after page-2 recovery: %v", err)
		}
		ids := make([]string, 0, len(res.Items))
		groups := make([]string, 0, len(res.Items))
		for _, item := range res.Items {
			ids = append(ids, item[model.KeyStreamID])
			groups = append(groups, item.Group())
		}
		if strings.Join(ids, ",") != "201,202" {
			t.Fatalf("VOD ids = %v, want [201 202] restarted on the recovered endpoint (not [101 202])", ids)
		}
		if strings.Join(groups, ",") != "Current,Current" {
			t.Fatalf("VOD groups = %v, want the recovered endpoint's Current category", groups)
		}
		if strings.Join(res.Categories, "|") != "Current" {
			t.Fatalf("VOD categories = %v, want [Current] reloaded after recovery", res.Categories)
		}
		if got := handshakes.Load(); got != 1 {
			t.Fatalf("handshakes = %d, want exactly one renegotiation", got)
		}
	})

	t.Run("series", func(t *testing.T) {
		srv, handshakes := newRecoveryServer(t, "series", seriesItem)
		defer srv.Close()

		cfg := seededStalkerConfigAt(srv.URL, srv.URL+"/old/portal.php")
		res, err := FetchStalkerSeries(context.Background(), srv.Client(), cfg)
		if err != nil {
			t.Fatalf("FetchStalkerSeries failed after page-2 recovery: %v", err)
		}
		ids := make([]string, 0, len(res.Items))
		groups := make([]string, 0, len(res.Items))
		for _, item := range res.Items {
			ids = append(ids, item.SeriesID)
			groups = append(groups, item.CategoryName)
		}
		if strings.Join(ids, ",") != "201,202" {
			t.Fatalf("Series ids = %v, want [201 202] restarted on the recovered endpoint (not [101 202])", ids)
		}
		if strings.Join(groups, ",") != "Current,Current" {
			t.Fatalf("Series categories = %v, want the recovered endpoint's Current category", groups)
		}
		if strings.Join(res.Categories, "|") != "Current" {
			t.Fatalf("Series category names = %v, want [Current] reloaded after recovery", res.Categories)
		}
		if got := handshakes.Load(); got != 1 {
			t.Fatalf("handshakes = %d, want exactly one renegotiation", got)
		}
	})
}
