package epg

import (
	"errors"
	"net/http"
	"net/url"
	"testing"

	"binggantv/internal/source"
)

func TestWave17BEPGRejectsMalformedEndpoints(t *testing.T) {
	for _, target := range []string{
		`http://127.0.0.1\.evil.example/guide.xml`,
		`https://media.example/guide\index.xml`,
		"https://\ufffd.example/guide.xml",
	} {
		if u, err := parseEndpoint(target); u != nil || err == nil {
			t.Errorf("parseEndpoint(%q) = %v, %v", target, u, err)
		}
	}
}

func TestWave17BEPGRejectsMalformedRedirectsBeforeAndAfterHook(t *testing.T) {
	for _, host := range []string{`127.0.0.1\.evil.example`, "\ufffd.example"} {
		for _, guardRestricted := range []bool{false, true} {
			for _, mutate := range []bool{false, true} {
				u := &url.URL{Scheme: "https", Host: host}
				req := &http.Request{URL: u}
				base := &http.Client{}
				if mutate {
					req.URL = &url.URL{Scheme: "https", Host: "public.example"}
					base.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
						req.URL = u
						return nil
					}
				}
				client := wrapSameOriginRedirects(base, nil, guardRestricted)
				if err := client.CheckRedirect(req, nil); !errors.Is(err, errEPGRestrictedRedirect) {
					t.Errorf("EPG redirect to %q (public policy = %v, mutate = %v) = %v", host, guardRestricted, mutate, err)
				}
			}
		}
	}
}

func TestWave17BEPGCanonicalOriginMatchesSource(t *testing.T) {
	for raw, want := range map[string]string{
		"https://BÜCHER。EXAMPLE./dir": "https://xn--bcher-kva.example:443",
		"http://[::ffff:1.2.3.4]/dir": "http://1.2.3.4:80",
		"http://[FE80::001%25En0]":    "http://[fe80::1%En0]:80",
		"https://media.example:0":     "",
		`https://127.0.0.1\.example`:  "",
	} {
		if got := canonicalOrigin(raw); got != want || got != source.CanonicalOrigin(raw) {
			t.Errorf("EPG origin for %q = %q, source = %q, want %q", raw, got, source.CanonicalOrigin(raw), want)
		}
	}
}
