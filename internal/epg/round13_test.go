package epg

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"kankan/internal/model"
	"kankan/internal/source"
)

func TestRound13EPGCrossOriginRedirectStripsReferer(t *testing.T) {
	var mu sync.Mutex
	var gotReferers []string
	targetB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotReferers = append(gotReferers, r.Header.Get("Referer"))
		mu.Unlock()
		_, _ = io.WriteString(w, `{"epg_listings":[]}`)
	}))
	defer targetB.Close()

	originA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetB.URL+"/epg.json", http.StatusFound)
	}))
	defer originA.Close()

	_, _ = FetchXtreamEPG(context.Background(), originA.Client(), originA.URL, "user1", "secret-pass", "42", nil)
	mu.Lock()
	defer mu.Unlock()
	if len(gotReferers) == 0 {
		t.Fatal("targetB received 0 requests")
	}
	for _, ref := range gotReferers {
		if ref != "" {
			t.Fatalf("EPG cross-origin redirect leaked Referer=%q", ref)
		}
	}
}

func TestRound13MergedChannelResolvesXtreamEPG(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	titleB64 := base64.StdEncoding.EncodeToString([]byte("Evening News"))
	xtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/player_api.php" ||
			r.URL.Query().Get("action") != "get_simple_data_table" ||
			r.URL.Query().Get("username") != "alice" ||
			r.URL.Query().Get("password") != "pw123" ||
			r.URL.Query().Get("stream_id") != "77" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"epg_listings":[{"stream_id":"77","title":%q,"start_timestamp":"%d","stop_timestamp":"%d"}]}`,
			titleB64, now.Add(-10*time.Minute).Unix(), now.Add(50*time.Minute).Unix())
	}))
	defer xtSrv.Close()

	xtCfg := &model.Config{
		ID:        "xt-src",
		Title:     "Xtream",
		Type:      model.ConfigTypeXtream,
		RemoteURL: xtSrv.URL,
		Username:  "alice",
		Password:  "pw123",
		Channels: []model.Channel{{
			model.KeyName:     "World News",
			model.KeyURL:      xtSrv.URL + "/live/alice/pw123/77.ts",
			model.KeyStreamID: "77",
		}},
	}
	merged, err := source.NewMergeConfig("Merged", []string{xtCfg.ID}, []*model.Config{xtCfg})
	if err != nil {
		t.Fatalf("NewMergeConfig: %v", err)
	}

	ch := merged.Channels[0]
	sources := BuildSourcePriorityForChannel(merged, ch, "")
	mgr := NewManager("", 0)
	res := mgr.Lookup(context.Background(), xtSrv.Client(), ch, sources, now)
	if len(res.Programs) != 1 || res.Programs[0].Title != "Evening News" {
		t.Fatalf("expected 1 Xtream EPG programme from merged channel, got %+v", res)
	}
}
