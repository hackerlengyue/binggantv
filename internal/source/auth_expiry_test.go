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

	"binggantv/internal/model"
)

const (
	seededStaleToken  = "seeded-stale-token"
	rehandshakedToken = "rehandshaked-token"
	seededTestMAC     = "00:1A:79:00:00:01"
)

type staleBody int

const (
	staleRealData staleBody = iota
	staleEmptyJS
	staleBlank
	staleLocalizedAuth
)

func writeStaleBody(w http.ResponseWriter, body staleBody) {
	switch body {
	case staleEmptyJS:
		_, _ = w.Write([]byte(`{"js":[]}`))
	case staleBlank:
		w.WriteHeader(http.StatusOK)
	case staleLocalizedAuth:
		_, _ = w.Write([]byte(`{"js":{"error":"Ошибка авторизации"}}`))
	default:
		_, _ = w.Write([]byte(`{"js":[]}`))
	}
}

func seededStalkerConfig(serverURL string) *model.Config {
	return &model.Config{
		ID:        "stalker-seeded-expiry",
		Type:      model.ConfigTypeStalker,
		RemoteURL: serverURL,
		Password:  seededTestMAC,
		MetaData: map[string]string{
			"endpoint": serverURL + "/server/load.php",
			"token":    seededStaleToken,
		},
	}
}

// TestStalkerSeededExpiredTokenRehandshakesCatalogs covers the P1 regression:
// a persisted token that expired is answered by Ministra portals with an empty
// {"js":[]}, a blank 200, or a localized (unrecognized) auth message instead of
// an English auth error. Without a forced re-handshake the category map stays
// empty (every item collapses into the uncategorized group) and the media page
// is silently empty.
func TestStalkerSeededExpiredTokenRehandshakesCatalogs(t *testing.T) {
	const realCategories = `{"js":[{"id":"1","title":"Movies"}]}`

	kinds := []struct {
		name  string
		fetch func(ctx context.Context, client *http.Client, cfg *model.Config) (items int, categories []string, categoryNames []string, err error)
		page  string
	}{
		{
			name: "vod",
			fetch: func(ctx context.Context, client *http.Client, cfg *model.Config) (int, []string, []string, error) {
				res, err := FetchStalkerVOD(ctx, client, cfg)
				if err != nil {
					return 0, nil, nil, err
				}
				names := make([]string, 0, len(res.Items))
				for _, item := range res.Items {
					names = append(names, item.Group())
				}
				return len(res.Items), res.Categories, names, nil
			},
			page: `{"js":{"total_items":1,"max_page_items":1,"data":[
				{"id":"10","name":"Interstellar","cmd":"/media/file_10.mpg","category_id":"1"}
			]}}`,
		},
		{
			name: "series",
			fetch: func(ctx context.Context, client *http.Client, cfg *model.Config) (int, []string, []string, error) {
				res, err := FetchStalkerSeries(ctx, client, cfg)
				if err != nil {
					return 0, nil, nil, err
				}
				names := make([]string, 0, len(res.Items))
				for _, item := range res.Items {
					names = append(names, item.CategoryName)
				}
				return len(res.Items), res.Categories, names, nil
			},
			page: `{"js":{"total_items":1,"max_page_items":1,"data":[
				{"id":"77","name":"Breaking Bad","category_id":"1"}
			]}}`,
		},
	}

	staleCases := []struct {
		name       string
		categories staleBody
	}{
		{name: "empty_js_categories", categories: staleEmptyJS},
		{name: "blank_categories", categories: staleBlank},
		{name: "localized_auth_categories", categories: staleLocalizedAuth},
	}

	for _, kind := range kinds {
		for _, sc := range staleCases {
			t.Run(kind.name+"/"+sc.name, func(t *testing.T) {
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
						if q.Get("token") == seededStaleToken {
							writeStaleBody(w, sc.categories)
							return
						}
						_, _ = w.Write([]byte(realCategories))
					case "get_ordered_list":
						if q.Get("token") == seededStaleToken {
							writeStaleBody(w, staleEmptyJS)
							return
						}
						_, _ = w.Write([]byte(kind.page))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				cfg := seededStalkerConfig(srv.URL)
				items, categories, groups, err := kind.fetch(context.Background(), srv.Client(), cfg)
				if err != nil {
					t.Fatalf("seeded expired token was not renegotiated: %v", err)
				}
				if items != 1 {
					t.Fatalf("items = %d, want 1 after re-handshake", items)
				}
				if strings.Join(categories, "|") != "Movies" {
					t.Fatalf("categories = %v, want [Movies]", categories)
				}
				if len(groups) != 1 || groups[0] == model.DefaultUncategorizedGroup {
					t.Fatalf("item groups = %v, want the real category (no uncategorized collapse)", groups)
				}
				if got := handshakes.Load(); got != 1 {
					t.Fatalf("handshakes = %d, want exactly one clean re-handshake", got)
				}
				if cfg.MetaData["token"] != rehandshakedToken {
					t.Fatalf("cfg token = %q, want refreshed %q", cfg.MetaData["token"], rehandshakedToken)
				}
				if cfg.MetaData["endpoint"] != srv.URL+"/server/load.php" {
					t.Fatalf("cfg endpoint = %q, want refreshed %q", cfg.MetaData["endpoint"], srv.URL+"/server/load.php")
				}
			})
		}
	}
}

// TestStalkerSeededExpiredTokenRehandshakesSeriesInfoPageOne covers the same
// staleness through fetchPaginatedMediaRaw's page-1 guard, which is the first
// request of FetchSeriesInfo: an empty, blank, or localized-auth page must not
// surface or drop the seasons.
func TestStalkerSeededExpiredTokenRehandshakesSeriesInfoPageOne(t *testing.T) {
	for _, body := range []staleBody{staleEmptyJS, staleBlank, staleLocalizedAuth} {
		names := map[staleBody]string{
			staleEmptyJS:       "empty_js_page_one",
			staleBlank:         "blank_page_one",
			staleLocalizedAuth: "localized_auth_page_one",
		}
		t.Run(names[body], func(t *testing.T) {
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
					if q.Get("token") == seededStaleToken {
						writeStaleBody(w, body)
						return
					}
					if q.Get("season_id") == "s1" {
						_, _ = w.Write([]byte(`{"js":{"total_items":1,"max_page_items":1,"data":[
							{"id":"e1","name":"Pilot","episode_number":1,"cmd":"ffrt http://media.example/e1.ts"}
						]}}`))
						return
					}
					_, _ = w.Write([]byte(`{"js":{"total_items":1,"max_page_items":1,"data":[
						{"id":"s1","name":"Season 1","season_number":1,"is_season":true}
					]}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			cfg := seededStalkerConfig(srv.URL)
			info, err := FetchStalkerSeriesInfo(context.Background(), srv.Client(), cfg, SeriesItem{SeriesID: "77", Name: "Breaking Bad"})
			if err != nil {
				t.Fatalf("seeded expired token was not renegotiated: %v", err)
			}
			if len(info.Seasons) != 1 || len(info.Seasons[0].Episodes) != 1 || info.Seasons[0].Episodes[0].Title != "Pilot" {
				t.Fatalf("unexpected seasons after re-handshake: %+v", info.Seasons)
			}
			if got := handshakes.Load(); got != 1 {
				t.Fatalf("handshakes = %d, want exactly one clean re-handshake", got)
			}
			if cfg.MetaData["token"] != rehandshakedToken {
				t.Fatalf("cfg token = %q, want refreshed %q", cfg.MetaData["token"], rehandshakedToken)
			}
		})
	}
}

// TestXtreamFetchLiveAcceptsStringTrueAuth covers the P2 regression: panels
// that report user_info.auth as the JSON string "true" (any case) must pass
// FetchLive exactly like FetchVOD/FetchSeries, while "0", "false", 0 and false
// stay rejected with ErrKindAuth.
func TestXtreamFetchLiveAcceptsStringTrueAuth(t *testing.T) {
	cases := []struct {
		name   string
		auth   string
		reject bool
	}{
		{name: "string_true", auth: `"true"`},
		{name: "string_mixed_case_true", auth: `"TrUe"`},
		{name: "string_one", auth: `"1"`},
		{name: "bool_true", auth: `true`},
		{name: "number_one", auth: `1`},
		{name: "string_zero", auth: `"0"`, reject: true},
		{name: "string_false", auth: `"false"`, reject: true},
		{name: "bool_false", auth: `false`, reject: true},
		{name: "number_zero", auth: `0`, reject: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Query().Get("action") {
				case "":
					fmt.Fprintf(w, `{"user_info":{"auth":%s,"status":"Active","allowed_output_formats":["ts"]},"server_info":{"url":%q,"server_protocol":"http"}}`, tc.auth, r.Host)
				case "get_live_categories":
					_, _ = w.Write([]byte(`[{"category_id":"1","category_name":"News"}]`))
				case "get_live_streams":
					_, _ = w.Write([]byte(`[{"stream_id":"1","name":"Channel One","category_id":"1"}]`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			xc := &XtreamClient{ServerURL: srv.URL, Username: "alice", Password: "secret", Client: srv.Client()}
			res, err := xc.FetchLive(context.Background())
			if tc.reject {
				var sourceErr *model.SourceError
				if !errors.As(err, &sourceErr) || sourceErr.Kind != model.ErrKindAuth {
					t.Fatalf("FetchLive(auth=%s) error = %v, want ErrKindAuth", tc.auth, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("FetchLive(auth=%s) error: %v", tc.auth, err)
			}
			if len(res.Channels) != 1 || res.Channels[0].Group() != "News" {
				t.Fatalf("FetchLive(auth=%s) channels = %+v, want one News channel", tc.auth, res.Channels)
			}
		})
	}
}
