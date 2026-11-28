package source

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"kankan/internal/model"
)

func TestRound13CrossOriginRedirectStripsRefererCredentials(t *testing.T) {
	var mu sync.Mutex
	var targetHeaders []http.Header
	targetB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targetHeaders = append(targetHeaders, r.Header.Clone())
		mu.Unlock()
		switch r.URL.Path {
		case "/player_api.php":
			_, _ = io.WriteString(w, `[{"stream_id":1,"name":"X1","category_id":"1"}]`)
		case "/portal":
			_, _ = io.WriteString(w, `{"js":{"token":"tok"}}`)
		default:
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,CH\nhttp://example.invalid/live.ts\n")
		}
	}))
	defer targetB.Close()

	originA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetB.URL+r.URL.Path, http.StatusFound)
	}))
	defer originA.Close()

	assertNoRefererLeak := func(t *testing.T, label string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(targetHeaders) == 0 {
			t.Fatalf("%s: targetB received 0 requests", label)
		}
		for i, h := range targetHeaders {
			if ref := h.Get("Referer"); ref != "" {
				t.Fatalf("%s [req %d]: leaked Referer=%q across cross-origin redirect", label, i, ref)
			}
			for _, k := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
				if got := h.Get(k); got != "" {
					t.Fatalf("%s [req %d]: leaked %s=%q across cross-origin redirect", label, i, k, got)
				}
			}
		}
		targetHeaders = nil
	}

	// 1. Xtream API query credentials must not leak via auto-generated Referer.
	xc := &XtreamClient{
		ServerURL: originA.URL,
		Username:  "xt-user",
		Password:  "xt-secret-pass",
		Client:    originA.Client(),
	}
	_, _ = xc.FetchLive(context.Background())
	assertNoRefererLeak(t, "XtreamClient")

	// 2. Stalker API token/query must not leak via auto-generated Referer.
	sc := &StalkerClient{
		PortalURL: originA.URL + "/portal",
		MAC:       "00:1A:79:11:22:33",
		Client:    originA.Client(),
	}
	_, _ = sc.FetchLive(context.Background())
	assertNoRefererLeak(t, "StalkerClient")

	// 3. FetchRemote with credentials in path/query must not leak via Referer.
	_, _ = FetchRemote(context.Background(), originA.Client(), originA.URL+"/live/user/secret-pass/1.m3u?token=abc", nil)
	assertNoRefererLeak(t, "FetchRemote")
}

func TestRound13MergeMaterializesXtreamAccountContext(t *testing.T) {
	xt1 := &model.Config{
		ID:        "xt-1",
		Title:     "Xtream 1",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "http://xt1.example:8080",
		Username:  "u1",
		Password:  "p1",
		Channels: []model.Channel{{
			model.KeyName:     "News HD",
			model.KeyURL:      "http://cdn.example/live/1.ts",
			model.KeyStreamID: "101",
		}},
	}
	xt2 := &model.Config{
		ID:        "xt-2",
		Title:     "Xtream 2",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "http://xt2.example:8080",
		Username:  "u2",
		Password:  "p2",
		Channels: []model.Channel{{
			model.KeyName:     "News HD",
			model.KeyURL:      "http://cdn.example/live/1.ts",
			model.KeyStreamID: "202",
		}},
	}
	res, err := BuildMergeResult([]*model.Config{xt1, xt2})
	if err != nil {
		t.Fatalf("BuildMergeResult: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("expected 1 merged channel, got %d", len(res.Channels))
	}
	ch := res.Channels[0]
	if ch[model.KeyXtreamServer] != "http://xt1.example:8080" || ch[model.KeyXtreamUser] != "u1" || ch[model.KeyXtreamPass] != "p1" {
		t.Fatalf("primary channel missing Xtream context: %+v", ch)
	}
	subs := ch.SubChannels()
	if len(subs) != 1 {
		t.Fatalf("expected second Xtream account route preserved as sub-channel, got %d", len(subs))
	}
	if subs[0][model.KeyXtreamServer] != "http://xt2.example:8080" || subs[0][model.KeyXtreamUser] != "u2" {
		t.Fatalf("sub-channel missing Xtream context: %+v", subs[0])
	}
}
