package subtitle

import (
	"errors"
	"net/http"
	"net/url"
	"testing"

	"binggantv/internal/source"
)

const zonedSubtitleURL = "http://[2001:db8::1%25x.local]/sub.srt"

func TestWave23SubtitleHostClassification(t *testing.T) {
	for _, tc := range []struct {
		host       string
		restricted bool
	}{
		{"2001:db8::1%x.local", false},
		{"nas.local", true},
		{"local", true},
		{"intranet", true},
	} {
		if got := isRestrictedSubtitleHost(tc.host); got != tc.restricted {
			t.Errorf("isRestrictedSubtitleHost(%q) = %v, want %v", tc.host, got, tc.restricted)
		}
	}
}

func TestWave23SubtitleFetchBlocksRestrictedRedirectsFromZonedIPv6(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "169.254.169.254", "192.168.1.1"} {
		t.Run(host, func(t *testing.T) {
			client := &http.Client{Transport: providerTestTransport(func(req *http.Request) (*http.Response, error) {
				if got := req.URL.String(); got != zonedSubtitleURL {
					t.Fatalf("redirect reached transport: %s", got)
				}
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"http://" + host + "/sub.srt"}},
					Body:       http.NoBody,
				}, nil
			})}
			if cues, err := FetchSubtitleFromURL(t.Context(), client, zonedSubtitleURL, nil); cues != nil || !errors.Is(err, errSubtitleRestrictedRedirect) {
				t.Fatalf("FetchSubtitleFromURL = %v, %v, want restricted redirect error", cues, err)
			}
		})
	}
}

func TestWave23SubtitleFetchClientGuardsZonedIPv6Dials(t *testing.T) {
	endpoint, err := url.Parse(zonedSubtitleURL)
	if err != nil {
		t.Fatal(err)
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
				t.Fatalf("subtitle fetch client for %s is missing its restricted dial guard", endpoint)
			}
		})
	}
}
