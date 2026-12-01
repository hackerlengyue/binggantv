package source

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func TestRemoteRefreshRequiresCompleteRepresentation(t *testing.T) {
	const body = "#EXTM3U\n#EXTINF:-1,New\nhttps://example.org/new\n"
	full := fmt.Sprintf("bytes 0-%d/%d", len(body)-1, len(body))
	for _, tc := range []struct {
		name           string
		status         int
		ranges         []string
		chunked, valid bool
	}{
		{"ordinary", 200, nil, false, true},
		{"full chunked", 200, []string{full}, true, true},
		{"partial status", 206, []string{full}, false, false},
		{"prefix", 200, []string{"bytes 0-9/100"}, false, false},
		{"suffix", 200, []string{"bytes 2-99/100"}, false, false},
		{"unknown total", 200, []string{"bytes 0-9/*"}, false, false},
		{"empty field", 200, []string{""}, false, false},
		{"overflow", 200, []string{"bytes 0-9223372036854775807/9223372036854775808"}, false, false},
		{"duplicate", 200, []string{full, full}, false, false},
		{"short chunked body", 200, []string{"bytes 0-199/200"}, true, false},
		{"long chunked body", 200, []string{"bytes 0-1/2"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" || r.Header.Get("X-Provider") != "keep" {
					t.Errorf("subscription request headers = %v", r.Header)
				}
				for _, value := range tc.ranges {
					w.Header().Add("Content-Range", value)
				}
				w.WriteHeader(tc.status)
				if tc.chunked {
					w.(http.Flusher).Flush()
				}
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			previous := []model.Channel{{model.KeyName: "First"}, {model.KeyName: "Second"}}
			cfg := model.Config{Type: model.ConfigTypeRemote, RemoteURL: server.URL, Channels: previous,
				Headers: map[string]string{"rAnGe": "bytes=0-9", "X-Provider": "keep"}}
			err := RefreshConfig(t.Context(), server.Client(), &cfg, nil)
			if tc.valid {
				if err != nil || len(cfg.Channels) != 1 || cfg.Channels[0].Name() != "New" {
					t.Fatalf("refresh = %v, %v", cfg.Channels, err)
				}
			} else if err == nil || !reflect.DeepEqual(cfg.Channels, previous) {
				t.Fatalf("expected failure retaining both channels, got %v, %v", cfg.Channels, err)
			}
		})
	}
}

func TestFetchRemoteCompressedContentRange(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:-1,News\nhttps://example.org/news\n"
	var wire bytes.Buffer
	enc := gzip.NewWriter(&wire)
	if _, err := enc.Write([]byte(playlist)); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{wire.Len(), wire.Len() + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", size-1, size))
				w.(http.Flusher).Flush()
				w.Write(wire.Bytes())
			}))
			defer server.Close()
			got, err := FetchRemote(t.Context(), server.Client(), server.URL, nil)
			if size == wire.Len() {
				if err != nil || len(got.Channels) != 1 {
					t.Fatalf("complete gzip response = %v, %v", got, err)
				}
			} else if err == nil {
				t.Fatal("short gzip representation accepted")
			}
		})
	}
}

func TestRemoteRefreshChecksTransportBodyLength(t *testing.T) {
	const playlist = "News,https://example.org/news\n"
	client := &http.Client{Transport: wave6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{Request: req, StatusCode: http.StatusOK, ContentLength: int64(len(playlist) + 1),
			Body: io.NopCloser(strings.NewReader(playlist))}, nil
	})}
	if got, err := FetchRemote(t.Context(), client, "http://127.0.0.1/guide", nil); err == nil {
		t.Fatalf("accepted short transport body: %+v", got)
	}
}
