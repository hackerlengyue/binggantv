package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"binggantv/internal/model"
)

const stalkerTestChannels = `{"js":{"data":[{"id":"1","name":"Ch","tv_genre_id":"1","cmd":"ffmpeg http://portal.local/1","logo":"https://img.example/1.png"}]}}`

func newStalkerCompletePortal(t *testing.T, channelHandler func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "handshake":
			_, _ = io.WriteString(w, `{"js":{"token":"tok"}}`)
		case "get_profile":
			_, _ = io.WriteString(w, `{"js":{"token":"tok"}}`)
		case "get_main_info":
			_, _ = io.WriteString(w, `{"js":{}}`)
		case "get_genres":
			_, _ = io.WriteString(w, `{"js":[{"id":"1","title":"News"}]}`)
		case "get_all_channels":
			channelHandler(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func refreshStalkerConfig(t *testing.T, srv *httptest.Server, cfg *model.Config) error {
	t.Helper()
	return RefreshConfig(context.Background(), srv.Client(), cfg, nil)
}

func TestStalkerOpenRequestStripsRange(t *testing.T) {
	var mu sync.Mutex
	var ranges, providers []string
	srv := newStalkerCompletePortal(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		providers = append(providers, r.Header.Get("X-Provider"))
		mu.Unlock()
		_, _ = io.WriteString(w, stalkerTestChannels)
	})
	cfg := &model.Config{
		Title:     "Stalker",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL,
		Password:  "00:1A:79:11:22:33",
		Headers:   map[string]string{"Range": "bytes=0-99", "X-Provider": "keep"},
	}
	if err := refreshStalkerConfig(t, srv, cfg); err != nil {
		t.Fatalf("RefreshConfig: %v", err)
	}
	if len(cfg.Channels) != 1 || cfg.Channels[0].Name() != "Ch" {
		t.Fatalf("channels = %+v", cfg.Channels)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ranges) == 0 {
		t.Fatal("portal received no requests")
	}
	for i, value := range ranges {
		if value != "" {
			t.Errorf("request %d sent Range %q", i, value)
		}
	}
	for i, value := range providers {
		if value != "keep" {
			t.Errorf("request %d sent X-Provider %q, want keep", i, value)
		}
	}
}

func TestStalkerRefreshRejectsIncompleteRepresentations(t *testing.T) {
	body := stalkerTestChannels
	full := fmt.Sprintf("bytes 0-%d/%d", len(body)-1, len(body))
	for _, tc := range []struct {
		name    string
		headers http.Header
		body    string
		wantErr bool
	}{
		{"valid complete range", http.Header{"Content-Range": {full}}, body, false},
		{"partial range", http.Header{"Content-Range": {"bytes 0-9/100"}}, body, true},
		{"duplicate range", http.Header{"Content-Range": {full, full}}, body, true},
		{"short ranged body", http.Header{"Content-Range": {full}}, body[:len(body)/2], true},
		{"truncated content length", http.Header{"Content-Length": {fmt.Sprint(len(body) + 10)}}, body, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newStalkerCompletePortal(t, func(w http.ResponseWriter, r *http.Request) {
				for name, values := range tc.headers {
					for _, value := range values {
						w.Header().Add(name, value)
					}
				}
				_, _ = io.WriteString(w, tc.body)
			})
			previous := []model.Channel{{model.KeyName: "Saved", model.KeyURL: "https://example.com/saved"}}
			cfg := &model.Config{
				Title:     "Stalker",
				Type:      model.ConfigTypeStalker,
				RemoteURL: srv.URL,
				Password:  "00:1A:79:11:22:33",
				Channels:  previous,
			}
			err := refreshStalkerConfig(t, srv, cfg)
			if tc.wantErr {
				if err == nil {
					t.Fatal("incomplete representation accepted")
				}
				if !reflect.DeepEqual(cfg.Channels, previous) {
					t.Fatalf("failed refresh replaced saved channels: %+v", cfg.Channels)
				}
				return
			}
			if err != nil || len(cfg.Channels) != 1 || cfg.Channels[0].Name() != "Ch" {
				t.Fatalf("refresh = %+v, %v", cfg.Channels, err)
			}
		})
	}
}

func TestStalkerRefreshRejectsPartialRangeAsInvalidContent(t *testing.T) {
	srv := newStalkerCompletePortal(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-9/100")
		_, _ = io.WriteString(w, stalkerTestChannels)
	})
	cfg := &model.Config{Title: "Stalker", Type: model.ConfigTypeStalker, RemoteURL: srv.URL, Password: "00:1A:79:11:22:33"}
	err := refreshStalkerConfig(t, srv, cfg)
	var sourceErr *model.SourceError
	if err == nil || !strings.Contains(err.Error(), "Content-Range") {
		t.Fatalf("error = %v", err)
	}
	if !errors.As(err, &sourceErr) || sourceErr.Kind != model.ErrKindInvalidContent || sourceErr.Stage != "stalker" {
		t.Fatalf("source error = %+v", sourceErr)
	}
}

// TestStalkerRefreshRejectsChunkedBodyShorterThanContentRange covers a 200 OK
// chunked response whose Content-Range declares 500 bytes while the body sends
// far fewer. There is no Content-Length to compare against, so the range
// metadata itself must make RefreshConfig reject the incomplete catalog and
// keep the saved channels.
func TestStalkerRefreshRejectsChunkedBodyShorterThanContentRange(t *testing.T) {
	const shortBody = `{"js":{"data":[]}}`
	srv := newStalkerCompletePortal(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-499/500")
		w.WriteHeader(http.StatusOK)
		// Flushing before the body forces Transfer-Encoding: chunked and keeps
		// net/http from synthesizing a Content-Length for the short body.
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, shortBody)
	})
	previous := []model.Channel{{model.KeyName: "Saved", model.KeyURL: "https://example.com/saved"}}
	cfg := &model.Config{
		Title:     "Stalker",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL,
		Password:  "00:1A:79:11:22:33",
		Channels:  previous,
	}
	err := refreshStalkerConfig(t, srv, cfg)
	if err == nil {
		t.Fatal("chunked body shorter than its declared Content-Range was accepted")
	}
	var sourceErr *model.SourceError
	if !errors.As(err, &sourceErr) || sourceErr.Detail != "读取 Stalker 频道列表失败" ||
		sourceErr.Err == nil || !strings.Contains(sourceErr.Err.Error(), "响应体长度与声明长度不一致") {
		t.Fatalf("error = %#v, want the declared-length mismatch", err)
	}
	if !reflect.DeepEqual(cfg.Channels, previous) {
		t.Fatalf("failed refresh replaced saved channels: %+v", cfg.Channels)
	}
}
