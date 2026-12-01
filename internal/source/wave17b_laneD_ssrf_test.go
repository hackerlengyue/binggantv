package source

import (
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func TestWave17BMalformedMediaHostsCannotReachTransport(t *testing.T) {
	hosts := []string{
		"", `127.0.0.1\.evil.example`, `169.254.169.254\.evil.example`,
		"\ufffd.example", "xn--.example", " media.example", "a\u00a0b.example",
		"a\tb.example", "a\x00b.example", "a\x7fb.example", "a..example", "a_b.example",
	}
	for _, host := range hosts {
		if got := NormalizeMediaHost(host); got != "" || IsRestrictedMediaHost(host) {
			t.Errorf("malformed host %q normalized to %q or qualified as a LAN origin", host, got)
		}
		transport := &restrictedDialTransport{policy: func(*http.Request) (*url.URL, error) {
			t.Fatalf("proxy policy received malformed host %q", host)
			return nil, nil
		}}
		body := &wave16MediaBody{Reader: strings.NewReader("fixture")}
		target := &url.URL{Scheme: "https", Host: host}
		req := &http.Request{URL: target, Body: body}
		if resp, err := transport.RoundTrip(req); resp != nil || !errors.Is(err, errRestrictedMediaDial) || !body.closed {
			t.Errorf("RoundTrip(%q) = %v, %v, body closed = %v", host, resp, err, body.closed)
		}
	}
}

func TestWave17BSourceRedirectRejectsMalformedHosts(t *testing.T) {
	for _, origin := range []string{"https://media.example", "http://127.0.0.1"} {
		for _, target := range []string{"https://\ufffd.example/playlist.m3u", `https://127.0.0.1\.evil.example/playlist.m3u`} {
			client := &http.Client{Transport: secProxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != origin+"/playlist.m3u" {
					t.Fatalf("transport received unexpected hop to %v", req.URL)
				}
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {target}},
					Body:       http.NoBody,
				}, nil
			})}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/playlist.m3u", nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp, err := doSourceRequest(client, req, false); err == nil {
				resp.Body.Close()
				t.Errorf("source followed malformed redirect %q", target)
			}
		}
	}
}

func TestWave17BMediaISATAP(t *testing.T) {
	for host, blocked := range map[string]bool{
		"2600::5efe:169.254.169.254":    true,
		"2001:4860::200:5efe:127.0.0.1": true,
		"2001:4860::200:5efe:8.8.8.8":   false,
		"2002:a9fe:a9fe::5efe:8.8.8.8":  true,
		"2002:808:808::5efe:127.0.0.1":  true,
	} {
		if IsRestrictedMediaHost(host) != blocked || isRestrictedMediaAddr(netip.MustParseAddr(host)) != blocked {
			t.Errorf("host and address checks for %q should both report restricted = %v", host, blocked)
		}
	}
}

func TestWave17BCanonicalOriginNormalizesHostAndPort(t *testing.T) {
	for raw, want := range map[string]string{
		"https://BÜCHER.Example./dir":        "https://xn--bcher-kva.example:443",
		"https://bücher。example。:00443/dir":  "https://xn--bcher-kva.example:443",
		"http://[::ffff:1.2.3.4]/dir":        "http://1.2.3.4:80",
		"http://[FE80::001%25En0]:65535/dir": "http://[fe80::1%En0]:65535",
		"https://media.example:1":            "https://media.example:1",
		"https://media.example:0":            "",
		"https://media.example:65536":        "",
		"https://media.example:":             "",
		"https://\ufffd.example":             "",
		`https://127.0.0.1\.evil.example`:    "",
		"ftp://media.example":                "",
	} {
		if got := CanonicalOrigin(raw); got != want {
			t.Errorf("CanonicalOrigin(%q) = %q, want %q", raw, got, want)
		}
	}
}
