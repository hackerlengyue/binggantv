package source

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWave10RestrictedMediaMetadataAlias(t *testing.T) {
	for _, host := range []string{"metadata", "metadata.", "METADATA."} {
		if !IsRestrictedMediaHost(host) {
			t.Errorf("IsRestrictedMediaHost(%q) = false, want true", host)
		}
	}
	if IsRestrictedMediaHost("metadata.example") {
		t.Error("unrelated public host was restricted")
	}
}

func TestWave10NoProxyNormalizesHosts(t *testing.T) {
	for _, tc := range []struct {
		host, rule string
		bypass     bool
	}{
		{"INTERNAL.corp.", "internal.corp", true},
		{"internal.corp", "internal.corp.", true},
		{"api.internal.corp.:8080", ".internal.corp.:8080", true},
		{"api.internal.corp.:8081", ".internal.corp.:8080", false},
		{"internal.corp.", ".internal.corp.", false},
		{"10.1", "10.0.0.0/8", true},
		{"10.1.", "10.0.0.0/8", true},
		{"0X0A000001", "10.0.0.0/8", true},
		{"012.1", "10.0.0.1", true},
		{"10.1", "10.1", true},
		{"11.1", "10.0.0.0/8", false},
	} {
		t.Run(tc.host+"/"+tc.rule, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://"+tc.host+"/", nil)
			if err != nil {
				t.Fatal(err)
			}
			proxy, err := proxyFromEnvironment(req, func(string) string { return "http://proxy.example:80" }, tc.rule)
			if err != nil || (proxy == nil) != tc.bypass {
				t.Fatalf("proxy = %v, err = %v, want bypass %t", proxy, err, tc.bypass)
			}
		})
	}
}

func TestWave10DetectURLRequiresSupportedScheme(t *testing.T) {
	for _, raw := range []string{
		"file://media.example/live/user/fixture/1.ts",
		"javascript://media.example/live.m3u8",
	} {
		if got := DetectURL(raw); got != (URLDetection{Kind: URLKindRemote}) {
			t.Errorf("DetectURL(%q) = %+v, want unclassified remote URL", raw, got)
		}
	}
	for raw, want := range map[string]URLKind{
		"http://media.example/live/user/fixture/1.ts": URLKindXtreamChannel,
		"https://media.example/live.m3u8":             URLKindSingleChannel,
		"srt://media.example/live/1":                  URLKindSingleChannel,
	} {
		if got := DetectURL(raw); got.Kind != want {
			t.Errorf("DetectURL(%q).Kind = %q, want %q", raw, got.Kind, want)
		}
	}
}

const wave10Playlist = "News,https://media.example/news.ts\n"

func TestWave10PlaylistSnifferRejectsRestrictedRedirects(t *testing.T) {
	const origin = "https://media.example/list.m3u"
	for _, tc := range []struct {
		name, location string
		allowed        bool
	}{
		{name: "loopback", location: "http://127.0.0.1/list.m3u"},
		{name: "link-local", location: "http://169.254.169.254/list.m3u"},
		{name: "public", location: "https://cdn.example/list.m3u", allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			client := &http.Client{Transport: wave6RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.URL.String() == origin {
					return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {tc.location}}, Body: http.NoBody}, nil
				}
				if req.URL.String() != tc.location {
					t.Errorf("unexpected URL %q", req.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(wave10Playlist))}, nil
			})}
			got := NewPlaylistSniffer(client).Sniff(t.Context(), origin, nil, "")
			if tc.allowed {
				if got.Kind != SniffOutcomePlaylist || requests != 2 {
					t.Fatalf("public redirect result = %+v, %d requests", got, requests)
				}
			} else if got.Kind != SniffOutcomeRejected || got.StatusCode != 0 || requests != 1 {
				t.Fatalf("restricted redirect result = %+v, %d requests", got, requests)
			}
		})
	}
}

func TestWave10PlaylistSnifferAllowsLocalOrigin(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/playlist.txt", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, wave10Playlist)
	}))
	defer server.Close()

	if got := NewPlaylistSniffer(server.Client()).Sniff(t.Context(), server.URL, nil, ""); got.Kind != SniffOutcomePlaylist {
		t.Fatalf("local redirect result = %+v, want playlist", got)
	}
}
