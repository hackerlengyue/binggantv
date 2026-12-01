package player

import (
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"binggantv/internal/preview"
	"binggantv/internal/source"
)

func TestWave17BRelayGuardsMalformedHostEvenForMalformedOrigin(t *testing.T) {
	for _, host := range []string{`127.0.0.1\.evil.example`, "\ufffd.example"} {
		for _, useProxy := range []bool{false, true} {
			transport := &http.Transport{}
			if useProxy {
				transport.Proxy = func(*http.Request) (*url.URL, error) {
					t.Fatalf("proxy policy received malformed host %q", host)
					return nil, nil
				}
			}
			client := &http.Client{Transport: transport}
			initial := &url.URL{Scheme: "http", Host: host}
			guardRelayTransportToPublicDial(client, StreamOptions{URL: "http://" + host})
			guard, ok := client.Transport.(*relayDialTransport)
			if !ok {
				t.Fatalf("no relay guard installed for malformed host %q (proxy = %v)", host, useProxy)
			}
			body := &round28ProbeBody{Reader: strings.NewReader("fixture")}
			if resp, err := guard.RoundTrip(&http.Request{URL: initial, Body: body}); resp != nil || !errors.Is(err, errRelayRestrictedTarget) || !body.closed {
				t.Errorf("relay RoundTrip(%q) = %v, %v, body closed = %v", host, resp, err, body.closed)
			}
			client.CloseIdleConnections()
		}
		for _, allowRestricted := range []bool{false, true} {
			client := wrapRelayScopedClient(&http.Client{}, nil, "http://public.example", allowRestricted)
			if err := client.CheckRedirect(&http.Request{URL: &url.URL{Scheme: "http", Host: host}}, nil); !errors.Is(err, errRelayRestrictedTarget) {
				t.Errorf("relay CheckRedirect(%q) = %v", host, err)
			}
		}
	}
}

func TestWave17BHLSAndPreviewRejectMalformedRedirect(t *testing.T) {
	const entry = "https://media.example/master.m3u8"
	newClient := func() *http.Client {
		return &http.Client{Transport: round28ProbeTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != entry {
				t.Fatalf("transport received malformed redirect %v", req.URL)
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": {"https://\ufffd.example/master.m3u8"}},
				Body:       http.NoBody,
			}, nil
		})}
	}
	if res, err := ResolveHLSPreselect(t.Context(), newClient(), entry, DPIMain, nil, ""); res != nil || !errors.Is(err, source.ErrHLSDisallowedURI) {
		t.Errorf("HLS preselection returned %v, %v", res, err)
	}
	if res := preview.ProbeStreamLatency(t.Context(), newClient(), entry, "", nil); res.Reachable {
		t.Errorf("preview probe reported a malformed redirect as reachable: %v", res)
	}
}

func TestWave17BRelayISATAP(t *testing.T) {
	for host, blocked := range map[string]bool{
		"2600::5efe:169.254.169.254":    true,
		"2001:4860::200:5efe:127.0.0.1": true,
		"2001:4860::200:5efe:8.8.8.8":   false,
		"2002:a9fe:a9fe::5efe:8.8.8.8":  true,
		"2002:808:808::5efe:127.0.0.1":  true,
	} {
		if isRelayRestrictedHost(host) != blocked || isRelayRestrictedAddr(netip.MustParseAddr(host)) != blocked {
			t.Errorf("relay host and address checks for %q should both report restricted = %v", host, blocked)
		}
	}
}
