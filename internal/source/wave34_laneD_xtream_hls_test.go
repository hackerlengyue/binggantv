package source

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func TestWave34XtreamPartialCategoriesPreserveGroups(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" || r.Header.Get("Accept-Encoding") != "gzip" {
			t.Errorf("unexpected API request headers %v", r.Header)
		}
		switch r.URL.Query().Get("action") {
		case "":
			io.WriteString(w, `{"user_info":{"auth":1}}`)
		case "get_live_categories":
			w.Header().Set("Content-Range", "bytes 0-1/80")
			io.WriteString(w, "  ")
		case "get_live_streams":
			io.WriteString(w, `[{"stream_id":7,"name":"Station","category_id":"2"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := model.Config{Type: model.ConfigTypeXtream, RemoteURL: server.URL, Username: "user", Password: "pass",
		Headers: map[string]string{"range": "bytes=0-1"}}
	err := wave34RefreshWithSavedCatalog(t, server, &cfg)
	if !errors.Is(err, errIncompleteRange) {
		t.Fatalf("categories error = %v, want incomplete range", err)
	}
}

func TestWave34LateHLSDirective(t *testing.T) {
	playlist := "#EXTM3U\n" + strings.Repeat("# preamble\n", 7000) +
		"#EXT-X-TARGETDURATION:10\n#EXTINF:10,First\nhttps://example.org/1.ts\n#EXTINF:10,Second\nhttps://example.org/2.ts\n"
	t.Run("remote refresh", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, playlist) }))
		defer server.Close()
		cfg := model.Config{Type: model.ConfigTypeRemote, RemoteURL: server.URL}
		err := wave34RefreshWithSavedCatalog(t, server, &cfg)
		if err == nil || !strings.Contains(err.Error(), "HLS") {
			t.Fatalf("remote HLS refresh error = %v", err)
		}
	})
	t.Run("local file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "media.m3u8")
		if err := os.WriteFile(path, []byte(playlist), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := ImportLocalFile(path, "")
		if cfg != nil || err == nil || !strings.Contains(err.Error(), "HLS") {
			t.Fatalf("local HLS import = %v, %v", cfg, err)
		}
	})
}

func wave34RefreshWithSavedCatalog(t *testing.T, server *httptest.Server, cfg *model.Config) error {
	t.Helper()
	cfg.Channels = []model.Channel{{model.KeyName: "Station", model.KeyGroupTitle: "News"}}
	cfg.CategoryList = []string{"News"}
	err := RefreshConfig(t.Context(), server.Client(), cfg, nil)
	if !reflect.DeepEqual(cfg.Channels, []model.Channel{{model.KeyName: "Station", model.KeyGroupTitle: "News"}}) ||
		!reflect.DeepEqual(cfg.CategoryList, []string{"News"}) {
		t.Errorf("refresh changed saved catalog to %v, %v", cfg.Channels, cfg.CategoryList)
	}
	return err
}
