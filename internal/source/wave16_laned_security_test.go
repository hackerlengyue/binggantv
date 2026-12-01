package source

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestWave16MediaHostCanonicalization(t *testing.T) {
	for _, host := range []string{"127。0。0。1", "localhost。", "ⓛⓞⓒⓐⓛⓗⓞⓢⓣ", "[::1%接口]"} {
		if !isLoopbackHost(host) || !IsRestrictedMediaHost(host) {
			t.Errorf("loopback host %q was not recognized", host)
		}
	}
	if !IsRestrictedMediaHost("metadata。google。internal") {
		t.Error("metadata hostname with Unicode separators was allowed")
	}
	if !isRestrictedMediaTarget("\ufffd.example") {
		t.Error("media target policy allowed a malformed IDNA hostname")
	}
	if IsRestrictedMediaHost("bücher。example。") {
		t.Error("public IDNA hostname was restricted")
	}
}

func TestWave16MediaHostTeredoEndpoints(t *testing.T) {
	for _, host := range []string{
		"2001:0:a9fe:a9fe::39cc:9bfd", // Link-local server, public client.
		"2001:0:c000:201::80ff:fffe",  // Public server, loopback client.
	} {
		if !IsRestrictedMediaHost(host) {
			t.Errorf("Teredo host %q with a restricted endpoint was allowed", host)
		}
	}
	if IsRestrictedMediaHost("2001:0:c000:201::39cc:9bfd") {
		t.Error("Teredo host with two public endpoints was restricted")
	}
}

func TestWave16ProxyHLSRejectsBackslash(t *testing.T) {
	base := &url.URL{Scheme: "https", Host: "media.example", Path: "/hls/master.m3u8"}
	for _, line := range []string{
		`http://127.0.0.1\@media.example/live.m3u8`,
		`child\index.m3u8`,
		`#EXT-X-KEY:METHOD=AES-128,URI="https://media.example/key\file"`,
	} {
		called := false
		_, err := RewriteProxyHLSPlaylistWithVariablesBoundedErr("#EXTM3U\n"+line, base, HLSVariables{}, 0, func(string, string, HLSVariables) (string, error) {
			called = true
			return "/proxy", nil
		})
		if !errors.Is(err, ErrHLSDisallowedURI) || called {
			t.Errorf("rewrite of %q returned %v, registered target = %v", line, err, called)
		}
	}
	if u, ok := resolveHLSHTTPReference(base, "child/index.m3u8"); !ok || u.String() != "https://media.example/hls/child/index.m3u8" {
		t.Errorf("ordinary relative reference resolved to %v, %v", u, ok)
	}
}

type wave16MediaBody struct {
	io.Reader
	closed bool
}

func (b *wave16MediaBody) Close() error {
	b.closed = true
	return nil
}

func TestWave16RestrictedMediaTransportChecksBeforeProxy(t *testing.T) {
	for _, tc := range []struct {
		name string
		url  *url.URL
		deny bool
	}{
		{"missing URL", nil, true},
		{"loopback", &url.URL{Scheme: "https", Host: "127.0.0.1"}, true},
		{"metadata", &url.URL{Scheme: "https", Host: "metadata.google.internal"}, true},
		{"public", &url.URL{Scheme: "https", Host: "media.example"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var policyCalled, proxyCalled, directCalled bool
			proxy := &url.URL{Scheme: "http", Host: "127.0.0.1:8080"}
			transport := &restrictedDialTransport{
				policy: func(*http.Request) (*url.URL, error) {
					policyCalled = true
					return proxy, nil
				},
				direct: secProxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
					directCalled = true
					return nil, errors.New("unexpected direct transport")
				}),
				proxied: secProxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					proxyCalled = true
					if req.Context().Value(selectedMediaProxyKey{}) != proxy {
						t.Error("selected proxy was not carried to the proxied transport")
					}
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, req.Body.Close()
				}),
			}
			body := &wave16MediaBody{Reader: strings.NewReader("fixture")}
			resp, err := transport.RoundTrip(&http.Request{URL: tc.url, Body: body})
			if tc.deny {
				if resp != nil || !errors.Is(err, errRestrictedMediaDial) || policyCalled || proxyCalled || directCalled || !body.closed {
					t.Errorf("blocked request returned %v, %v, called policy/proxy/direct = %v/%v/%v, closed body = %v",
						resp, err, policyCalled, proxyCalled, directCalled, body.closed)
				}
			} else if err != nil || resp == nil || !policyCalled || !proxyCalled || directCalled || !body.closed {
				t.Errorf("public request returned %v, %v, called policy/proxy/direct = %v/%v/%v, closed body = %v",
					resp, err, policyCalled, proxyCalled, directCalled, body.closed)
			}
		})
	}
}
