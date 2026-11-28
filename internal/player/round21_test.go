package player

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"kankan/internal/source"
)

func TestRound21RelayDynamicLowercaseProxyAndNoProxy(t *testing.T) {
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
	px := httptest.NewServer(http.NotFoundHandler())
	defer px.Close()
	t.Setenv("all_proxy", px.URL)
	t.Setenv("no_proxy", "bypass.fixture.invalid")

	managed, err := source.NewHTTPClient(0, source.ProxyConfig{UseSystemProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, basis := range []*http.Client{nil, {}, managed} {
		c, err := buildStreamHTTPClient(StreamOptions{HTTPClient: basis})
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ host, want string }{
			{"proxy.fixture.invalid", px.URL},
			{"bypass.fixture.invalid", ""},
		} {
			req, _ := http.NewRequest("GET", "http://"+tc.host+"/test", nil)
			p, err := c.Transport.(*http.Transport).Proxy(req)
			got := ""
			if p != nil {
				got = p.String()
			}
			if err != nil || got != tc.want || got != source.EffectiveSystemProxyForURL(req.URL.String()) {
				t.Fatalf("%s proxy=%q err=%v want=%q", tc.host, got, err, tc.want)
			}
		}
	}
}
