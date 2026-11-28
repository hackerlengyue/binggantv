package source

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"kankan/internal/model"
)

func TestRound11MergePreservesConfigHeadersAndDistinctRoutes(t *testing.T) {
	cfgA := &model.Config{
		ID:      "acct-a",
		Title:   "Account A",
		Type:    model.ConfigTypeRemote,
		Headers: map[string]string{"Authorization": "Bearer token-A", "X-Account": "A"},
		ProxyID: "proxy-a",
		Channels: []model.Channel{{
			model.KeyName: "CCTV-1",
			model.KeyURL:  "http://cdn.example.test/cctv1.m3u8",
		}},
	}
	cfgB := &model.Config{
		ID:      "acct-b",
		Title:   "Account B",
		Type:    model.ConfigTypeRemote,
		Headers: map[string]string{"Authorization": "Bearer token-B", "X-Account": "B"},
		ProxyID: "proxy-b",
		Channels: []model.Channel{{
			model.KeyName: "CCTV-1",
			model.KeyURL:  "http://cdn.example.test/cctv1.m3u8",
		}},
	}

	res, err := BuildMergeResult([]*model.Config{cfgA, cfgB})
	if err != nil {
		t.Fatalf("BuildMergeResult: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("expected 1 merged channel, got %d", len(res.Channels))
	}
	primary := res.Channels[0]
	pHdrs := ParseCustomHeaders(primary[model.KeyHTTPHeader])
	if pHdrs["Authorization"] != "Bearer token-A" || pHdrs["X-Account"] != "A" {
		t.Fatalf("primary route lost Account A headers: %+v", pHdrs)
	}
	if primary[model.KeySourceProxyID] != "proxy-a" {
		t.Fatalf("primary route lost proxy-a: %q", primary[model.KeySourceProxyID])
	}

	subs := primary.SubChannels()
	if len(subs) != 1 {
		t.Fatalf("expected distinct Account B route to be preserved as alternate sub-channel, got %d subs", len(subs))
	}
	sHdrs := ParseCustomHeaders(subs[0][model.KeyHTTPHeader])
	if sHdrs["Authorization"] != "Bearer token-B" || sHdrs["X-Account"] != "B" {
		t.Fatalf("alternate route lost Account B headers: %+v", sHdrs)
	}
	if subs[0][model.KeySourceProxyID] != "proxy-b" {
		t.Fatalf("alternate route lost proxy-b: %q", subs[0][model.KeySourceProxyID])
	}
}

func TestRound11StalkerCreateLinkRehandshakesWhenSeededTokenExpires(t *testing.T) {
	var createCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("action") {
		case "handshake":
			_, _ = io.WriteString(w, `{"js":{"token":"fresh-tok"}}`)
		case "get_profile":
			_, _ = io.WriteString(w, `{"js":{"token":"fresh-tok"}}`)
		case "create_link":
			createCalls.Add(1)
			if q.Get("token") != "fresh-tok" {
				http.Error(w, "expired", http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"js":{"cmd":"ffmpeg http://edge.example.test/resolved.ts"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sc := &StalkerClient{
		PortalURL: srv.URL + "/server/load.php",
		MAC:       "00:1A:79:11:22:33",
		Client:    srv.Client(),
	}
	sc.SeedSession(srv.URL+"/server/load.php", "expired-tok")

	got, err := sc.CreateLink(context.Background(), "ffrt http://localhost/ch/42")
	if err != nil {
		t.Fatalf("CreateLink: %v", err)
	}
	if got != "http://edge.example.test/resolved.ts" {
		t.Fatalf("CreateLink resolved = %q", got)
	}
	if createCalls.Load() != 2 {
		t.Fatalf("expected 2 create_link attempts (stale then fresh), got %d", createCalls.Load())
	}
}
