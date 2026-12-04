package source_test

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/source"
)

// orderMergeMembers mirrors player_window.go:mergeEPGMembers by putting the
// route's owning member (KeyMergeSourceID) first in the member slice.
func orderMergeMembers(route model.Channel, members ...*model.Config) []*model.Config {
	ownerID := route[model.KeyMergeSourceID]
	ordered := make([]*model.Config, 0, len(members))
	var owner *model.Config
	for _, m := range members {
		if m == nil {
			continue
		}
		if m.ID == ownerID && owner == nil {
			owner = m
			continue
		}
		ordered = append(ordered, m)
	}
	if owner != nil {
		ordered = append([]*model.Config{owner}, ordered...)
	}
	return ordered
}

func TestMergePreservesAlternateRoutesWithDistinctEPGSources(t *testing.T) {
	now := time.Date(2026, 12, 4, 19, 15, 0, 0, time.UTC)

	t.Run("DistinctCustomXMLTVEPGURLs", func(t *testing.T) {
		xmltvFor := func(title string) string {
			return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="cctv1"><display-name>CCTV-1</display-name></channel>
  <programme start="20261204190000 +0000" stop="20261204200000 +0000" channel="cctv1">
    <title>%s</title>
  </programme>
</tv>`, title)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/epg-a.xml":
				_, _ = io.WriteString(w, xmltvFor("Schedule A News"))
			case "/epg-b.xml":
				_, _ = io.WriteString(w, xmltvFor("Schedule B News"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		sharedCh := func() model.Channel {
			return model.Channel{
				model.KeyName:    "CCTV-1",
				model.KeyURL:     "https://cdn.example/simulcast/cctv1.m3u8",
				model.KeyTvgID:   "cctv1",
				model.KeyTvgName: "CCTV-1",
			}
		}
		cfgA := &model.Config{
			ID:       "src-a",
			Title:    "Sub A",
			Type:     model.ConfigTypeRemote,
			EPGURL:   srv.URL + "/epg-a.xml",
			Channels: []model.Channel{sharedCh()},
		}
		cfgB := &model.Config{
			ID:       "src-b",
			Title:    "Sub B",
			Type:     model.ConfigTypeRemote,
			EPGURL:   srv.URL + "/epg-b.xml",
			Channels: []model.Channel{sharedCh()},
		}
		// Identical duplicate of cfgA (same playback URL, TVG fields, and EPGURL) must still collapse.
		cfgADup := &model.Config{
			ID:       "src-a-dup",
			Title:    "Sub A Dup",
			Type:     model.ConfigTypeRemote,
			EPGURL:   srv.URL + "/epg-a.xml",
			Channels: []model.Channel{sharedCh()},
		}

		merged, err := source.NewMergeConfig("Merged", []string{cfgA.ID, cfgB.ID, cfgADup.ID}, []*model.Config{cfgA, cfgB, cfgADup})
		if err != nil {
			t.Fatalf("NewMergeConfig: %v", err)
		}
		if len(merged.Channels) != 1 {
			t.Fatalf("merged channel count = %d, want 1", len(merged.Channels))
		}
		primary := merged.Channels[0]
		subs := primary.SubChannels()
		if len(subs) != 1 {
			t.Fatalf("expected 1 surviving alternate route (2 total, duplicate collapsed), got %d subs: %+v", len(subs), subs)
		}
		routes := []model.Channel{primary, subs[0]}
		if routes[0][model.KeyMergeSourceID] != "src-a" || routes[1][model.KeyMergeSourceID] != "src-b" {
			t.Fatalf("route owners = [%q, %q], want [src-a, src-b]", routes[0][model.KeyMergeSourceID], routes[1][model.KeyMergeSourceID])
		}

		mgr := epg.NewManager("", time.Hour)
		wantTitles := []string{"Schedule A News", "Schedule B News"}
		for i, route := range routes {
			members := orderMergeMembers(route, cfgA, cfgB, cfgADup)
			specs := epg.BuildSourcePriorityWithMergeMembers(merged, route, members, "")
			res := mgr.Lookup(t.Context(), srv.Client(), route, specs, now)
			if res.Current == nil || res.Current.Title != wantTitles[i] {
				t.Fatalf("route %d EPG current = %+v, want %q (attempts=%+v)", i, res.Current, wantTitles[i], res.Attempts)
			}
		}
	})

	t.Run("DistinctDIYPEPGURLs", func(t *testing.T) {
		diypFor := func(title string) string {
			return fmt.Sprintf(`{"channel_name":"CCTV-1","date":"2026-12-04","epg_data":[{"start":"19:00","end":"20:00","title":%q}]}`, title)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/diyp-a":
				_, _ = io.WriteString(w, diypFor("DIYP Guide A"))
			case "/diyp-b":
				_, _ = io.WriteString(w, diypFor("DIYP Guide B"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		sharedCh := func() model.Channel {
			return model.Channel{
				model.KeyName:    "CCTV-1",
				model.KeyURL:     "https://cdn.example/simulcast/cctv1.m3u8",
				model.KeyTvgID:   "cctv1",
				model.KeyTvgName: "CCTV-1",
			}
		}
		cfgA := &model.Config{
			ID:       "diyp-a",
			Title:    "DIYP A",
			Type:     model.ConfigTypeRemote,
			EPGURL:   srv.URL + "/diyp-a",
			Channels: []model.Channel{sharedCh()},
		}
		cfgB := &model.Config{
			ID:       "diyp-b",
			Title:    "DIYP B",
			Type:     model.ConfigTypeRemote,
			EPGURL:   srv.URL + "/diyp-b",
			Channels: []model.Channel{sharedCh()},
		}

		merged, err := source.NewMergeConfig("Merged DIYP", []string{cfgA.ID, cfgB.ID}, []*model.Config{cfgA, cfgB})
		if err != nil {
			t.Fatalf("NewMergeConfig: %v", err)
		}
		primary := merged.Channels[0]
		subs := primary.SubChannels()
		if len(subs) != 1 {
			t.Fatalf("expected 1 alternate route for distinct DIYP EPGURLs, got %d", len(subs))
		}

		mgr := epg.NewManager("", time.Hour)
		localNow := time.Date(2026, 12, 4, 19, 15, 0, 0, time.Local)
		routes := []model.Channel{primary, subs[0]}
		wantTitles := []string{"DIYP Guide A", "DIYP Guide B"}
		for i, route := range routes {
			members := orderMergeMembers(route, cfgA, cfgB)
			specs := epg.BuildSourcePriorityWithMergeMembers(merged, route, members, "")
			res := mgr.Lookup(t.Context(), srv.Client(), route, specs, localNow)
			if res.Current == nil || res.Current.Title != wantTitles[i] {
				t.Fatalf("route %d DIYP current = %+v, want %q (attempts=%+v)", i, res.Current, wantTitles[i], res.Attempts)
			}
		}
	})

	t.Run("DistinctPlaylistURLTvgsAndRelativeEPGURLs", func(t *testing.T) {
		sharedCh := func() model.Channel {
			return model.Channel{
				model.KeyName:    "CCTV-1",
				model.KeyURL:     "https://cdn.example/simulcast/cctv1.m3u8",
				model.KeyTvgID:   "cctv1",
				model.KeyTvgName: "CCTV-1",
			}
		}
		cfgA := &model.Config{
			ID:        "rel-a",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "https://a.example/sub/list.m3u",
			URLTvgs:   []string{"guide.xml"},
			Channels:  []model.Channel{sharedCh()},
		}
		cfgB := &model.Config{
			ID:        "rel-b",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "https://b.example/sub/list.m3u",
			URLTvgs:   []string{"guide.xml"},
			Channels:  []model.Channel{sharedCh()},
		}
		// Third source resolves to the exact same guide URL as cfgA -> must deduplicate.
		cfgADup := &model.Config{
			ID:        "rel-a-dup",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "https://other.example/list.m3u",
			URLTvgs:   []string{"https://a.example/sub/guide.xml"},
			Channels:  []model.Channel{sharedCh()},
		}
		res, err := source.BuildMergeResult([]*model.Config{cfgA, cfgB, cfgADup})
		if err != nil {
			t.Fatalf("BuildMergeResult: %v", err)
		}
		if len(res.Channels) != 1 || res.Channels[0].SubChannelCount() != 1 {
			t.Fatalf("expected 2 surviving routes (1 primary + 1 sub), got %d channels, %d subs", len(res.Channels), res.Channels[0].SubChannelCount())
		}
		if res.Channels[0][model.KeyMergeSourceID] != "rel-a" || res.Channels[0].SubChannels()[0][model.KeyMergeSourceID] != "rel-b" {
			t.Fatalf("unexpected route owners: primary=%q sub=%q", res.Channels[0][model.KeyMergeSourceID], res.Channels[0].SubChannels()[0][model.KeyMergeSourceID])
		}
	})

	t.Run("DistinctXtreamPanelsAndStreamIDs", func(t *testing.T) {
		xtreamBody := func(title string) string {
			enc := base64.StdEncoding.EncodeToString([]byte(title))
			return fmt.Sprintf(`{"epg_listings":[{"id":"1","title":%q,"start":"2026-12-04 19:00:00","end":"2026-12-04 20:00:00","start_timestamp":%d,"stop_timestamp":%d}]}`,
				enc,
				time.Date(2026, 12, 4, 19, 0, 0, 0, time.UTC).Unix(),
				time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC).Unix(),
			)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if q.Get("action") != "get_simple_data_table" {
				http.NotFound(w, r)
				return
			}
			switch r.URL.Path + ":" + q.Get("username") + ":" + q.Get("stream_id") {
			case "/panel-a/player_api.php:userA:101":
				_, _ = io.WriteString(w, xtreamBody("Panel A Stream 101"))
			case "/panel-a/player_api.php:userA:102":
				_, _ = io.WriteString(w, xtreamBody("Panel A Stream 102"))
			case "/panel-b/player_api.php:userB:202":
				_, _ = io.WriteString(w, xtreamBody("Panel B Stream 202"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		const simulcastURL = "https://cdn.example/simulcast/news.m3u8"
		cfgPanelA := &model.Config{
			ID:        "xt-a",
			Title:     "Xtream A",
			Type:      model.ConfigTypeXtream,
			RemoteURL: srv.URL + "/panel-a",
			Username:  "userA",
			Password:  "passA",
			Channels: []model.Channel{
				{
					model.KeyName:     "News",
					model.KeyURL:      simulcastURL,
					model.KeyTvgID:    "news",
					model.KeyTvgName:  "News",
					model.KeyStreamID: "101",
				},
				// Same panel + same playback URL + same TVG fields, DIFFERENT stream_id -> must survive!
				{
					model.KeyName:     "News",
					model.KeyURL:      simulcastURL,
					model.KeyTvgID:    "news",
					model.KeyTvgName:  "News",
					model.KeyStreamID: "102",
				},
				// Exact duplicate of stream 101 -> must deduplicate!
				{
					model.KeyName:     "News",
					model.KeyURL:      simulcastURL,
					model.KeyTvgID:    "news",
					model.KeyTvgName:  "News",
					model.KeyStreamID: "101",
				},
			},
		}
		cfgPanelB := &model.Config{
			ID:        "xt-b",
			Title:     "Xtream B",
			Type:      model.ConfigTypeXtream,
			RemoteURL: srv.URL + "/panel-b",
			Username:  "userB",
			Password:  "passB",
			Channels: []model.Channel{
				{
					model.KeyName:     "News",
					model.KeyURL:      simulcastURL,
					model.KeyTvgID:    "news",
					model.KeyTvgName:  "News",
					model.KeyStreamID: "202",
				},
			},
		}

		merged, err := source.NewMergeConfig("Merged Xtream", []string{cfgPanelA.ID, cfgPanelB.ID}, []*model.Config{cfgPanelA, cfgPanelB})
		if err != nil {
			t.Fatalf("NewMergeConfig: %v", err)
		}
		if len(merged.Channels) != 1 {
			t.Fatalf("merged channel count = %d, want 1", len(merged.Channels))
		}
		primary := merged.Channels[0]
		subs := primary.SubChannels()
		if len(subs) != 2 {
			t.Fatalf("expected 2 alternate routes (3 total: 101, 102, 202), got %d subs: %+v", len(subs), subs)
		}

		mgr := epg.NewManager("", time.Hour)
		routes := []model.Channel{primary, subs[0], subs[1]}
		wantTitles := []string{"Panel A Stream 101", "Panel A Stream 102", "Panel B Stream 202"}
		for i, route := range routes {
			members := orderMergeMembers(route, cfgPanelA, cfgPanelB)
			specs := epg.BuildSourcePriorityWithMergeMembers(merged, route, members, "")
			res := mgr.Lookup(t.Context(), srv.Client(), route, specs, now)
			if res.Current == nil || res.Current.Title != wantTitles[i] {
				t.Fatalf("route %d (stream_id=%q server=%q) current = %+v, want %q (attempts=%+v)",
					i, route[model.KeyStreamID], route[model.KeyXtreamServer], res.Current, wantTitles[i], res.Attempts)
			}
		}
	})

	t.Run("SharedXMLTVURLWithDistinctAuthorizationHeaders", func(t *testing.T) {
		xmltvFor := func(title string) string {
			return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="cctv1"><display-name>CCTV-1</display-name></channel>
  <programme start="20261204190000 +0000" stop="20261204200000 +0000" channel="cctv1">
    <title>%s</title>
  </programme>
</tv>`, title)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/epg.xml" {
				http.NotFound(w, r)
				return
			}
			switch r.Header.Get("Authorization") {
			case "Bearer epg-token-a":
				_, _ = io.WriteString(w, xmltvFor("Schedule Auth A"))
			case "Bearer epg-token-b":
				_, _ = io.WriteString(w, xmltvFor("Schedule Auth B"))
			default:
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			}
		}))
		defer srv.Close()

		// Both channels override playback Authorization to the exact same value,
		// so materialized playback routeIdentity matches across all members.
		sharedCh := func() model.Channel {
			return model.Channel{
				model.KeyName:       "CCTV-1",
				model.KeyURL:        "https://cdn.example/simulcast/cctv1.m3u8",
				model.KeyTvgID:      "cctv1",
				model.KeyTvgName:    "CCTV-1",
				model.KeyHTTPHeader: "Authorization: Bearer playback-shared",
			}
		}
		cfgA := &model.Config{
			ID:        "auth-a",
			Title:     "Auth Sub A",
			Type:      model.ConfigTypeRemote,
			RemoteURL: srv.URL + "/list-a.m3u",
			EPGURL:    srv.URL + "/epg.xml",
			Headers:   map[string]string{"Authorization": "Bearer epg-token-a"},
			Channels:  []model.Channel{sharedCh()},
		}
		cfgB := &model.Config{
			ID:        "auth-b",
			Title:     "Auth Sub B",
			Type:      model.ConfigTypeRemote,
			RemoteURL: srv.URL + "/list-b.m3u",
			EPGURL:    srv.URL + "/epg.xml",
			Headers:   map[string]string{"Authorization": "Bearer epg-token-b"},
			Channels:  []model.Channel{sharedCh()},
		}
		// Identical effective EPG headers (different key casing + surrounding whitespace) must still deduplicate.
		cfgADup := &model.Config{
			ID:        "auth-a-dup",
			Title:     "Auth Sub A Dup",
			Type:      model.ConfigTypeRemote,
			RemoteURL: srv.URL + "/list-a-dup.m3u",
			EPGURL:    srv.URL + "/epg.xml",
			Headers:   map[string]string{"authorization": "  Bearer epg-token-a  "},
			Channels:  []model.Channel{sharedCh()},
		}

		merged, err := source.NewMergeConfig("Merged Auth EPG", []string{cfgA.ID, cfgB.ID, cfgADup.ID}, []*model.Config{cfgA, cfgB, cfgADup})
		if err != nil {
			t.Fatalf("NewMergeConfig: %v", err)
		}
		if len(merged.Channels) != 1 {
			t.Fatalf("merged channel count = %d, want 1", len(merged.Channels))
		}
		primary := merged.Channels[0]
		subs := primary.SubChannels()
		if len(subs) != 1 {
			t.Fatalf("expected 1 surviving alternate route (2 total, case-equivalent duplicate collapsed), got %d subs: %+v", len(subs), subs)
		}
		routes := []model.Channel{primary, subs[0]}
		if routes[0][model.KeyMergeSourceID] != "auth-a" || routes[1][model.KeyMergeSourceID] != "auth-b" {
			t.Fatalf("route owners = [%q, %q], want [auth-a, auth-b]", routes[0][model.KeyMergeSourceID], routes[1][model.KeyMergeSourceID])
		}

		mgr := epg.NewManager("", time.Hour)
		wantTitles := []string{"Schedule Auth A", "Schedule Auth B"}
		for i, route := range routes {
			members := orderMergeMembers(route, cfgA, cfgB, cfgADup)
			specs := epg.BuildSourcePriorityWithMergeMembers(merged, route, members, "")
			res := mgr.Lookup(t.Context(), srv.Client(), route, specs, now)
			if res.Current == nil || res.Current.Title != wantTitles[i] {
				t.Fatalf("route %d EPG current = %+v, want %q (attempts=%+v)", i, res.Current, wantTitles[i], res.Attempts)
			}
		}
	})

	t.Run("SharedXMLTVURLWithDistinctEPGFetchOptionsAndCrossOriginScoping", func(t *testing.T) {
		sharedCh := func() model.Channel {
			return model.Channel{
				model.KeyName:          "CCTV-1",
				model.KeyURL:           "https://cdn.example/simulcast/cctv1.m3u8",
				model.KeyTvgID:         "cctv1",
				model.KeyTvgName:       "CCTV-1",
				model.KeyHTTPUserAgent: "SharedPlayerUA/1.0",
				model.KeyHTTPReferrer:  "https://player.example/",
				model.KeyHTTPHeader:    "Authorization: Bearer playback-shared\nCookie: sid=playback-shared",
				model.KeyHTTPProxy:     "http://127.0.0.1:8080",
			}
		}

		// 1. Explicit EPGURL without RemoteURL keeps credentials/Cookie/Referer/UA, and member ProxyID differs.
		cfgCookieA := &model.Config{
			ID:       "opt-cookie-a",
			Type:     model.ConfigTypeLocal,
			EPGURL:   "https://epg.shared.example/guide.xml",
			Headers:  map[string]string{"Cookie": "region=east", "User-Agent": "GuideUA/A", "Referer": "https://epg.shared.example/a"},
			Channels: []model.Channel{sharedCh()},
		}
		cfgCookieB := &model.Config{
			ID:       "opt-cookie-b",
			Type:     model.ConfigTypeLocal,
			EPGURL:   "https://epg.shared.example/guide.xml",
			Headers:  map[string]string{"Cookie": "region=west", "User-Agent": "GuideUA/A", "Referer": "https://epg.shared.example/a"},
			Channels: []model.Channel{sharedCh()},
		}
		cfgProxyB := &model.Config{
			ID:       "opt-proxy-b",
			Type:     model.ConfigTypeLocal,
			EPGURL:   "https://epg.shared.example/guide.xml",
			Headers:  map[string]string{"Cookie": "region=east", "User-Agent": "GuideUA/A", "Referer": "https://epg.shared.example/a"},
			ProxyID:  "proxy-jp",
			Channels: []model.Channel{sharedCh()},
		}
		res, err := source.BuildMergeResult([]*model.Config{cfgCookieA, cfgCookieB, cfgProxyB})
		if err != nil {
			t.Fatalf("BuildMergeResult: %v", err)
		}
		if len(res.Channels) != 1 || res.Channels[0].SubChannelCount() != 2 {
			t.Fatalf("expected 3 surviving routes for distinct Cookie/ProxyID EPG options, got %d channels, %d subs", len(res.Channels), res.Channels[0].SubChannelCount())
		}

		// 2. Cross-origin credentials are stripped by epg.BuildSourcePriorityWithMergeMembers,
		// so two members with different Authorization headers pointing to a third-party guide still deduplicate.
		cfgCrossA := &model.Config{
			ID:        "cross-a",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "https://sub-a.example/list.m3u",
			EPGURL:    "https://thirdparty-epg.example/guide.xml",
			Headers:   map[string]string{"Authorization": "Bearer sub-a-only"},
			Channels:  []model.Channel{sharedCh()},
		}
		cfgCrossB := &model.Config{
			ID:        "cross-b",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "https://sub-b.example/list.m3u",
			EPGURL:    "https://thirdparty-epg.example/guide.xml",
			Headers:   map[string]string{"Authorization": "Bearer sub-b-only"},
			Channels:  []model.Channel{sharedCh()},
		}
		crossRes, err := source.BuildMergeResult([]*model.Config{cfgCrossA, cfgCrossB})
		if err != nil {
			t.Fatalf("BuildMergeResult cross-origin: %v", err)
		}
		if len(crossRes.Channels) != 1 || crossRes.Channels[0].SubChannelCount() != 0 {
			t.Fatalf("expected cross-origin stripped Authorization routes to deduplicate, got %d subs", crossRes.Channels[0].SubChannelCount())
		}
	})

	t.Run("IdenticalRoutesWithoutEPGStillDeduplicate", func(t *testing.T) {
		ch := func() model.Channel {
			return model.Channel{
				model.KeyName:    "CCTV-1",
				model.KeyURL:     "https://cdn.example/simulcast/cctv1.m3u8",
				model.KeyTvgID:   "cctv1",
				model.KeyTvgName: "CCTV-1",
			}
		}
		cfgA := &model.Config{ID: "plain-a", Type: model.ConfigTypeLocal, Channels: []model.Channel{ch()}}
		cfgB := &model.Config{ID: "plain-b", Type: model.ConfigTypeLocal, Channels: []model.Channel{ch()}}

		res, err := source.BuildMergeResult([]*model.Config{cfgA, cfgB})
		if err != nil {
			t.Fatalf("BuildMergeResult: %v", err)
		}
		if len(res.Channels) != 1 || res.Channels[0].SubChannelCount() != 0 {
			t.Fatalf("expected truly identical routes to deduplicate, got %+v", res.Channels)
		}
	})
}
