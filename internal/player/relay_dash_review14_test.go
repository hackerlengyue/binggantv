package player

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// Codex re-review #14: a scheme-relative xml:base across mixed HTTP and HTTPS
// BaseURL alternatives must inherit the selected alternative's scheme via the
// net-path proxy hop instead of pinning all requests to the first scheme.
func TestDASHSchemeRelativeXMLBasePreservesSelectedScheme(t *testing.T) {
	var seenSchemes []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Host == "origin.example.test" && req.URL.Path == "/live/manifest.mpd":
			const mpd = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
  <BaseURL>http://a.example.test/live/</BaseURL>
  <BaseURL>https://b.example.test/live/</BaseURL>
  <Period><AdaptationSet><Representation id="v" xml:base="//cdn.example.test/video/">
    <SegmentTemplate media="seg.m4s" duration="2"/>
  </Representation></AdaptationSet></Period>
</MPD>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{dashMediaType}},
				Body:       io.NopCloser(strings.NewReader(mpd)),
				Request:    req,
			}, nil
		case req.URL.Host == "cdn.example.test" && req.URL.Path == "/video/seg.m4s":
			seenSchemes = append(seenSchemes, req.URL.Scheme)
			if req.URL.Scheme == "https" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"video/iso.segment"}},
					Body:       io.NopCloser(strings.NewReader("https-segment")),
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("http-404")),
				Request:    req,
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(req.URL.String())),
				Request:    req,
			}, nil
		}
	})

	relay := NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL:                "http://origin.example.test/live/manifest.mpd",
		DisableSystemProxy: true,
		HTTPClient:         &http.Client{Transport: rt},
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession: %v", err)
	}

	client := &http.Client{}
	resp, raw := nativeProxyGet(t, client, sess.LocalURL)
	var rewritten struct {
		Bases  []string `xml:"BaseURL"`
		Period struct {
			Adaptation struct {
				Rep struct {
					XMLBase  string `xml:"base,attr"`
					Template struct {
						Media string `xml:"media,attr"`
					} `xml:"SegmentTemplate"`
				} `xml:"Representation"`
			} `xml:"AdaptationSet"`
		} `xml:"Period"`
	}
	if err := xml.Unmarshal(raw, &rewritten); resp.StatusCode != http.StatusOK || err != nil || len(rewritten.Bases) != 2 {
		t.Fatalf("invalid rewritten manifest: HTTP %d, %v, %s", resp.StatusCode, err, raw)
	}
	rep := rewritten.Period.Adaptation.Rep
	entry := resolveDASHFixtureURL(t, &url.URL{}, sess.LocalURL)
	for i, base := range rewritten.Bases {
		repBase := resolveDASHFixtureURL(t, resolveDASHFixtureURL(t, entry, base), rep.XMLBase)
		target := resolveDASHFixtureURL(t, repBase, rep.Template.Media)
		got, body := nativeProxyGet(t, client, target.String())
		wantCode := []int{http.StatusNotFound, http.StatusOK}[i]
		wantBody := []string{"http-404", "https-segment"}[i]
		if got.StatusCode != wantCode || string(body) != wantBody {
			t.Fatalf("alternative %d returned HTTP %d body %q, want HTTP %d body %q", i+1, got.StatusCode, body, wantCode, wantBody)
		}
	}
	if len(seenSchemes) != 2 || seenSchemes[0] != "http" || seenSchemes[1] != "https" {
		t.Fatalf("upstream schemes = %v, want [http https]", seenSchemes)
	}
}

// Codex re-review #14: <Location> refresh targets must resolve against the
// document's XML Base chain (independent of media BaseURL alternatives).
func TestDASHLocationResolvesXMLBaseChain(t *testing.T) {
	var requested []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.URL.Path)
		switch r.URL.Path {
		case "/live/manifest.mpd":
			w.Header().Set("Content-Type", dashMediaType)
			_, _ = io.WriteString(w, `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xml:base="nested/">
  <BaseURL>https://media.example.test/ignored-for-location/</BaseURL>
  <Location xml:base="refresh/">next</Location>
</MPD>`)
		case "/live/nested/refresh/next":
			w.Header().Set("Content-Type", dashMediaType)
			_, _ = io.WriteString(w, `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>chunks/</BaseURL></MPD>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	local := review12NativeProxy(t, origin, "/live/manifest.mpd")
	resp, raw := nativeProxyGet(t, origin.Client(), local)
	var rewritten struct {
		Location string `xml:"Location"`
	}
	if err := xml.Unmarshal(raw, &rewritten); resp.StatusCode != http.StatusOK || err != nil || rewritten.Location == "" {
		t.Fatalf("invalid rewritten manifest: HTTP %d, %v, %s", resp.StatusCode, err, raw)
	}
	refreshResp, refreshRaw := nativeProxyGet(t, origin.Client(), rewritten.Location)
	if refreshResp.StatusCode != http.StatusOK || !strings.Contains(string(refreshRaw), "<MPD") {
		t.Fatalf("Location refresh returned HTTP %d body %q (requested=%v), want HTTP 200 MPD", refreshResp.StatusCode, refreshRaw, requested)
	}
}
