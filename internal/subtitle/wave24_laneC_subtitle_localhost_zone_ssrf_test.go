package subtitle

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"binggantv/internal/source"
)

const wave24LaneCSubtitleURL = "http://[2001:db8::1%25x.localhost]/sub.srt"

func TestWave24LaneCSubtitleLocalhostZoneDialPolicy(t *testing.T) {
	endpoint, err := url.Parse(wave24LaneCSubtitleURL)
	if err != nil {
		t.Fatal(err)
	}
	if isRestrictedSubtitleHost(endpoint.Hostname()) {
		t.Error("public scoped IPv6 classified as a restricted subtitle origin")
	}
	if !isRestrictedSubtitleHost("::1%x.localhost") {
		t.Error("scoped loopback classified as a public subtitle origin")
	}

	for _, tc := range []struct {
		name   string
		client *http.Client
	}{
		{"default client", nil},
		{"caller client", &http.Client{Transport: &http.Transport{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, cleanup := subtitleURLClient(tc.client, endpoint)
			defer cleanup()
			if !source.IsRestrictedDialGuarded(client) {
				t.Fatal("missing restricted dial guard")
			}
		})
	}
}

func TestWave24LaneCSubtitleLocalhostZoneRedirectPolicy(t *testing.T) {
	for _, tc := range []struct {
		location string
		allowed  bool
	}{
		{"https://captions.example.test/sub.srt", true},
		{"fixture://captions.example.test/sub.srt", false},
	} {
		t.Run(tc.location, func(t *testing.T) {
			client := &http.Client{Transport: providerTestTransport(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case wave24LaneCSubtitleURL:
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     http.Header{"Location": {tc.location}},
						Body:       http.NoBody,
					}, nil
				case tc.location:
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader("1\n00:00:01,000 --> 00:00:02,000\nCaption\n")),
					}, nil
				default:
					t.Fatalf("unexpected fetch URL %s", req.URL)
					return nil, nil
				}
			})}
			cues, err := FetchSubtitleFromURL(t.Context(), client, wave24LaneCSubtitleURL, nil)
			if tc.allowed {
				if err != nil || len(cues) != 1 {
					t.Fatalf("allowed redirect returned %v, %v", cues, err)
				}
			} else if !errors.Is(err, errSubtitleRestrictedRedirect) || len(cues) != 0 {
				t.Fatalf("unsupported redirect returned %v, %v, want restricted redirect error", cues, err)
			}
		})
	}
}
