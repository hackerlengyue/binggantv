package player

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"testing"
)

func TestRelaySpecialUseHostsAndRedirects(t *testing.T) {
	const publicOrigin = "http://media.example/live"
	const localOrigin = "http://tv.local/live"
	publicClient := wrapSameOriginClientWithJar(&http.Client{}, nil, publicOrigin)
	localClient := wrapSameOriginClientWithJar(&http.Client{}, nil, localOrigin)
	for host, restricted := range map[string]bool{
		"0.0.0.1":                 true,
		"::ffff:0.0.0.1":          true,
		"64:ff9b::0.0.0.1":        true,
		"2002:0000:0001::":        true,
		"255.255.255.255":         true,
		"::ffff:255.255.255.255":  true,
		"nas.local":               true,
		"local":                   true,
		"NAS.LOCAL.":              true,
		"1.1.1.1":                 false,
		"cdn.local.example":       false,
		"2606:4700::1%test.local": false,
	} {
		t.Run(host, func(t *testing.T) {
			if got := relayHostAllowed(host, false); got != !restricted {
				t.Errorf("relayHostAllowed(%q, false) = %v, want %v", host, got, !restricted)
			}
			if !relayHostAllowed(host, true) {
				t.Errorf("relayHostAllowed(%q, true) = false", host)
			}

			target := &url.URL{Scheme: "http", Host: net.JoinHostPort(host, "8080"), Path: "/live"}
			resp := &http.Response{Header: http.Header{"Location": {target.String()}}}
			if got := relayRedirectPermitted(resp); got != !restricted {
				t.Errorf("relayRedirectPermitted(%q) = %v, want %v", target, got, !restricted)
			}
			if err := publicClient.CheckRedirect(&http.Request{URL: target}, nil); (restricted && !errors.Is(err, errRelayRestrictedTarget)) || (!restricted && err != nil) {
				t.Errorf("public HTTP redirect to %q returned %v, restricted = %v", target, err, restricted)
			}
			if err := localClient.CheckRedirect(&http.Request{URL: target}, nil); err != nil {
				t.Errorf("mDNS HTTP origin rejected redirect to %q: %v", target, err)
			}

			target.Scheme = "rtsp"
			if got := scopeRTSPRedirect("rtsp://media.example/live", target.String(), StreamOptions{}); got.Refused != restricted {
				t.Errorf("public RTSP redirect to %q refused = %v, want %v", target, got.Refused, restricted)
			}
			if got := scopeRTSPRedirect("rtsp://tv.local/live", target.String(), StreamOptions{}); got.Refused || got.URL != target.String() {
				t.Errorf("mDNS RTSP redirect to %q returned %+v", target, got)
			}
		})
	}
}

func TestRelayDialGuardRejectsSpecialUseDestinations(t *testing.T) {
	const dnsHost = "cdn.example"
	noDial := func(_ context.Context, _, addr string) (net.Conn, error) {
		t.Fatalf("unexpected dial to %q", addr)
		return nil, nil
	}
	guard := relayRestrictedDialGuard(noDial, func(_ context.Context, _, host string) ([]netip.Addr, error) {
		t.Fatalf("unexpected DNS lookup of %q", host)
		return nil, nil
	})
	for _, host := range []string{"0.0.0.1", "::ffff:0.0.0.1", "64:ff9b::0.0.0.1", "255.255.255.255", "router.local"} {
		if _, err := guard(t.Context(), "tcp", net.JoinHostPort(host, "443")); !errors.Is(err, errRelayRestrictedTarget) {
			t.Errorf("dial guard for %q returned %v", host, err)
		}
	}
	for _, answer := range []string{"0.0.0.1", "::ffff:0.0.0.1", "64:ff9b::0.0.0.1", "255.255.255.255"} {
		guard := relayRestrictedDialGuard(noDial, func(_ context.Context, _, host string) ([]netip.Addr, error) {
			if host != dnsHost {
				t.Fatalf("DNS lookup used %q, want %q", host, dnsHost)
			}
			return []netip.Addr{netip.MustParseAddr("203.0.113.7"), netip.MustParseAddr(answer)}, nil
		})
		if _, err := guard(t.Context(), "tcp", net.JoinHostPort(dnsHost, "443")); !errors.Is(err, errRelayRestrictedTarget) {
			t.Errorf("dial guard with mixed DNS answers including %q returned %v", answer, err)
		}
	}
}
