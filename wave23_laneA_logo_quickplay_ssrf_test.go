package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"testing"

	"binggantv/internal/model"
)

func TestWave23LaneALogoAndQuickPlayTargetPolicy(t *testing.T) {
	publicSource := &model.Config{Type: model.ConfigTypeRemote, RemoteURL: "https://playlist.example.test/list"}
	localSource := &model.Config{Type: model.ConfigTypeLocal}
	for _, tc := range []struct {
		name, host string
		logo       logoHostTier
		quickPlay  bool
	}{
		{"public DNS", "stream.example.test", logoHostPublic, true},
		{"public IDNA", "电视。example.test", logoHostPublic, true},
		{"invalid IDNA", "invalid\u200d.example.test", logoHostUnreachable, false},
		{"empty DNS label", "stream..example.test", logoHostUnreachable, false},
		{"localhost DNS", "test.LOCALHOST.", logoHostLoopback, true},
		{"mDNS name", "tuner。LOCAL.", logoHostPrivate, true},
		{"mDNS zone apex", "local", logoHostPrivate, true},
		{"LAN IPv4", "192.168.1.10", logoHostPrivate, true},
		{"LAN IPv6", "[fd00::1234]", logoHostPrivate, true},
		{"IPv4 loopback", "127.0.0.1", logoHostLoopback, true},
		{"IPv6 loopback", "[::1]", logoHostLoopback, true},
		{"IDNA loopback", "127。0。0。1。", logoHostLoopback, true},
		{"IDNA link-local", "169。254。169。254", logoHostUnreachable, false},
		{"IDNA CGNAT metadata", "100。100。100。200", logoHostUnreachable, false},
		{"IDNA metadata name", "metadata。google。internal", logoHostUnreachable, false},
		{"public zone localhost", "[2001:db8::1%25test.localhost]", logoHostPublic, true},
		{"public zone local", "[2001:db8::1%25test.local]", logoHostPublic, true},
		{"metadata zone localhost", "[fd00:ec2::254%25test.localhost]", logoHostUnreachable, false},
		{"link-local zone localhost", "[fe80::1%25test.localhost]", logoHostUnreachable, false},
		{"IPv4 unspecified", "0.0.0.0", logoHostUnreachable, false},
		{"IPv6 unspecified", "[::]", logoHostUnreachable, false},
		{"IPv4 zero network", "0.1.2.3", logoHostUnreachable, false},
		{"limited broadcast", "255.255.255.255", logoHostUnreachable, false},
		{"multicast", "224.0.0.1", logoHostUnreachable, false},
		{"IPv4 mapped broadcast", "[::ffff:255.255.255.255]", logoHostUnreachable, false},
		{"well-known NAT64 link-local", "[64:ff9b::169.254.169.254]", logoHostUnreachable, false},
		{"well-known NAT64 public", "[64:ff9b::8.8.8.8]", logoHostPublic, true},
		{"well-known NAT64 loopback", "[64:ff9b::127.0.0.1]", logoHostLoopback, true},
		{"IPv4 translated metadata", "[::ffff:0:100.100.100.200]", logoHostUnreachable, false},
		{"IPv4 translated LAN", "[::ffff:0:192.168.1.10]", logoHostPrivate, true},
		{"6to4 zero network", "[2002:1:203::1]", logoHostUnreachable, false},
		{"6to4 public", "[2002:808:808::1]", logoHostPublic, true},
		{"Teredo server link-local", "[2001:0:a9fe:a9fe:0:0:f7f7:f7f7]", logoHostUnreachable, false},
		{"Teredo client link-local", "[2001:0:808:808:0:0:5601:5601]", logoHostUnreachable, false},
		{"Teredo public endpoints", "[2001:0:808:808:0:0:f7f7:f7f7]", logoHostPublic, false},
		{"ISATAP local bit clear", "[2001:db8::5efe:169.254.169.254]", logoHostUnreachable, false},
		{"ISATAP local bit set", "[2001:db8::200:5efe:255.255.255.255]", logoHostUnreachable, false},
		{"ISATAP inside 6to4", "[2002:808:808:0:200:5efe:255.255.255.255]", logoHostUnreachable, false},
		{"ISATAP public", "[2001:db8::5efe:8.8.8.8]", logoHostPublic, true},
		{"IPv4 compatible broadcast", "[::255.255.255.255]", logoHostUnreachable, false},
		{"IPv4 compatible loopback", "[::127.0.0.1]", logoHostLoopback, true},
		{"local NAT64 empty destination", "[64:ff9b:1::]", logoHostUnreachable, false},
		{"local NAT64 LAN", "[64:ff9b:1:c0a8:1:900::]", logoHostPrivate, true},
		{"local NAT64 loopback", "[64:ff9b:1:7f01:2:300::]", logoHostLoopback, true},
		// In each fixture only the named layout carries the denied IPv4.
		{"local NAT64 /48 metadata", "[64:ff9b:1:6464:64:c800::]", logoHostUnreachable, false},
		{"local NAT64 /56 metadata", "[64:ff9b:1:864:64:64c8::]", logoHostUnreachable, false},
		{"local NAT64 /64 metadata", "[64:ff9b:1:808:64:6464:c800:0]", logoHostUnreachable, false},
		{"local NAT64 /96 metadata", "[64:ff9b:1:808:8:808:6464:64c8]", logoHostUnreachable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "http://" + tc.host + "/stream"
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			if got := classifyLogoHost(u.Hostname()); got != tc.logo {
				t.Errorf("logo host tier = %v, want %v", got, tc.logo)
			}
			for _, origin := range []struct {
				cfg  *model.Config
				tier logoHostTier
				want bool
			}{
				{publicSource, logoHostPublic, tc.logo == logoHostPublic},
				{localSource, logoHostLoopback, tc.logo != logoHostUnreachable},
			} {
				if got := remoteLogoTargetAllowed(raw, origin.cfg, nil); got != origin.want {
					t.Errorf("logo admission from tier %v = %v, want %v", origin.tier, got, origin.want)
				}
				if got := logoFetchTargetAllowed(raw, origin.tier); got != origin.want {
					t.Errorf("logo fetch from tier %v = %v, want %v", origin.tier, got, origin.want)
				}
				if err := remoteLogoRedirectGuard(origin.tier)(&http.Request{URL: u}, nil); (err == nil) != origin.want {
					t.Errorf("logo redirect from tier %v: %v, want allowed=%v", origin.tier, err, origin.want)
				}
			}
			if got := quickPlayAutoSniffAllowed(raw); got != tc.quickPlay {
				t.Errorf("automatic Quick Play = %v, want %v", got, tc.quickPlay)
			}
		})
	}
}

func TestWave23LaneALogoOriginPolicy(t *testing.T) {
	const loopbackLogo = "http://127.0.0.1/logo.png"
	for _, tc := range []struct {
		playlist string
		allowed  bool
	}{
		{"https://playlist.example.test/list", false},
		{"http://[2001:db8::1%25test.localhost]/list", false},
		{"http://[fd00:ec2::254%25test.localhost]/list", false},
		{"http://[fe80::1%25test.localhost]/list", false},
		{`http://127.0.0.1/library\playlist`, false},
		{"http://127.0.0.1/list", true},
		{"http://tuner.local/list", true},
		{"http://192.168.1.10/list", true},
	} {
		cfg := &model.Config{Type: model.ConfigTypeRemote, RemoteURL: tc.playlist}
		if got := remoteLogoTargetAllowed(loopbackLogo, cfg, nil); got != tc.allowed {
			t.Errorf("loopback logo from %q = %v, want %v", tc.playlist, got, tc.allowed)
		}
	}
}

func TestWave23LaneABackslashRejected(t *testing.T) {
	const raw = `https://media.example.test/library\stream`
	localSource := &model.Config{Type: model.ConfigTypeLocal}
	if remoteLogoTargetAllowed(raw, localSource, nil) || logoFetchTargetAllowed(raw, logoHostLoopback) || quickPlayAutoSniffAllowed(raw) {
		t.Error("a raw backslash was accepted")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	req := &http.Request{URL: u, Response: &http.Response{Header: http.Header{"Location": {raw}}}}
	if err := remoteLogoRedirectGuard(logoHostLoopback)(req, nil); !errors.Is(err, errRemoteLogoBlocked) {
		t.Errorf("logo redirect with raw backslash: %v", err)
	}
}

func TestWave23LaneALogoChecksResolvedAddresses(t *testing.T) {
	lookup := func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{
			netip.MustParseAddr("0.1.2.3"),
			netip.MustParseAddr("255.255.255.255"),
			netip.MustParseAddr("2001:db8::5efe:169.254.169.254"),
		}, nil
	}
	dial := func(_ context.Context, _, addr string) (net.Conn, error) {
		t.Fatalf("attempted to dial a blocked address %q", addr)
		return nil, nil
	}
	if _, err := remoteLogoDialContext(logoHostPublic, lookup, dial)(t.Context(), "tcp", "stream.example.test:80"); !errors.Is(err, errRemoteLogoBlocked) {
		t.Errorf("logo dial with blocked DNS results: %v", err)
	}
}
