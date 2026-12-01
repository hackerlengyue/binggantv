package preview

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"testing"
)

func unexpectedLatencyProbeDial(t *testing.T) func(context.Context, string, string) (net.Conn, error) {
	t.Helper()
	return func(_ context.Context, network, addr string) (net.Conn, error) {
		t.Fatalf("unexpected direct dial(%q, %q)", network, addr)
		return nil, nil
	}
}

func TestProbeStreamLatencyRejectsMalformedTCPURLs(t *testing.T) {
	for _, rawURL := range []string{`rtsp://example.test/live\name`, "rtmp://bad\ufffdhost.test/live"} {
		t.Run(rawURL, func(t *testing.T) {
			lookup := func(_ context.Context, network, host string) ([]netip.Addr, error) {
				t.Fatalf("malformed URL reached lookup(%q, %q)", network, host)
				return nil, nil
			}
			entry := probeStreamLatency(t.Context(), nil, rawURL, "", nil, lookup, unexpectedLatencyProbeDial(t))
			if entry.Reachable || entry.ProbedAt.IsZero() {
				t.Fatalf("probe returned %+v for malformed URL", entry)
			}
		})
	}
}

func TestProbeStreamLatencyRejectsRestrictedTCPDNSAnswers(t *testing.T) {
	public := netip.MustParseAddr(previewProxyFixtureIP)
	for _, scheme := range []string{"rtsp", "rtsps", "rtmp", "rtmps"} {
		for _, addr := range []string{"127.0.0.1", "169.254.169.254", "192.168.1.1", "2002:7f00:1::"} {
			t.Run(scheme+"/"+addr, func(t *testing.T) {
				blocked := netip.MustParseAddr(addr)
				for _, answer := range [][]netip.Addr{{blocked}, {public, blocked}} {
					lookup := func(_ context.Context, network, host string) ([]netip.Addr, error) {
						if network != "ip" || host != "example.test" {
							t.Fatalf("lookup(%q, %q), want the fixture stream hostname", network, host)
						}
						return answer, nil
					}
					client := &http.Client{Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
						t.Fatal("restricted DNS answer reached the proxy policy")
						return nil, nil
					}}}
					for _, probeClient := range []*http.Client{nil, client} {
						entry := probeStreamLatency(t.Context(), probeClient, scheme+"://example.test/live", "", nil, lookup, unexpectedLatencyProbeDial(t))
						if entry.Reachable {
							t.Fatalf("probe reachable with DNS answer %v", answer)
						}
					}
				}
			})
		}
	}
}

func TestProbeStreamLatencyDialsValidatedTCPLiterals(t *testing.T) {
	lookupCalls := 0
	lookup := func(_ context.Context, network, host string) ([]netip.Addr, error) {
		lookupCalls++
		if network != "ip" || host != "example.test" {
			t.Fatalf("lookup(%q, %q), want the fixture stream hostname", network, host)
		}
		return []netip.Addr{netip.MustParseAddr("2001:db8::42"), netip.MustParseAddr(previewProxyFixtureIP)}, nil
	}
	var dials []string
	dial := func(_ context.Context, network, target string) (net.Conn, error) {
		if network != "tcp" {
			t.Fatalf("dial network = %q, want tcp", network)
		}
		dials = append(dials, target)
		if len(dials) == 1 {
			return nil, errors.New("fixture IPv6 route unavailable")
		}
		conn, peer := net.Pipe()
		_ = peer.Close()
		return conn, nil
	}
	entry := probeStreamLatency(t.Context(), nil, "rtsps://example.test/live", "", nil, lookup, dial)
	want := []string{"[2001:db8::42]:322", previewProxyFixtureIP + ":322"}
	if !entry.Reachable || lookupCalls != 1 || !slices.Equal(dials, want) {
		t.Fatalf("probe = %+v with %d lookups and dials %v, want reachable after one lookup and dials %v", entry, lookupCalls, dials, want)
	}
}

func TestProbeStreamLatencyHTTPProxyReceivesValidatedIP(t *testing.T) {
	connectRequests := make(chan string, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		connectRequests <- req.Method + " " + req.Host
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: func(req *http.Request) (*url.URL, error) {
		if req.URL.Scheme != "https" || req.URL.Host != "example.test:443" {
			t.Fatalf("proxy policy got %v, want HTTPS policy for the original host", req.URL)
		}
		return proxyURL, nil
	}}}
	entry := probeWithFixtureDNS(t, client, "rtmps://example.test/live")
	if !entry.Reachable {
		t.Fatalf("probe via fixture proxy = %+v, want reachable", entry)
	}
	select {
	case got := <-connectRequests:
		if want := "CONNECT " + previewProxyFixtureIP + ":443"; got != want {
			t.Fatalf("proxy request = %q, want %q", got, want)
		}
	default:
		t.Fatal("fixture proxy did not receive a CONNECT request")
	}
}

func TestProbeStreamLatencyKeepsExplicitLoopbackRTSPDirect(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client := &http.Client{Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
		t.Fatal("explicit loopback origin reached the proxy policy")
		return nil, nil
	}}}
	entry := ProbeStreamLatency(t.Context(), client, "rtsp://"+listener.Addr().String()+"/live", "", nil)
	if !entry.Reachable {
		t.Fatalf("explicit loopback probe = %+v, want reachable", entry)
	}
}

func TestProbeStreamLatencyKeepsExplicitLANRTSPDirect(t *testing.T) {
	for _, host := range []string{"192.168.1.1", "camera.local"} {
		t.Run(host, func(t *testing.T) {
			client := &http.Client{Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
				t.Fatal("explicit LAN origin reached the proxy policy")
				return nil, nil
			}}}
			lookup := func(context.Context, string, string) ([]netip.Addr, error) {
				t.Fatal("explicit LAN origin reached the public DNS guard")
				return nil, nil
			}
			dial := func(_ context.Context, network, target string) (net.Conn, error) {
				if want := net.JoinHostPort(host, "554"); network != "tcp" || target != want {
					t.Fatalf("dial(%q, %q), want tcp and %q", network, target, want)
				}
				conn, peer := net.Pipe()
				_ = peer.Close()
				return conn, nil
			}
			entry := probeStreamLatency(t.Context(), client, "rtsp://"+host+"/live", "", nil, lookup, dial)
			if !entry.Reachable {
				t.Fatalf("explicit LAN probe = %+v, want reachable", entry)
			}
		})
	}
}
