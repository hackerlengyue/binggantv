package netx

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestWave5LaneW56ProxyEnvDefaultPort covers an HTTP proxy URL with the port
// omitted: FFmpeg rejects "http://proxy.example" with "Port missing in uri", so
// the environment handed to it must spell out :80 while keeping credentials and
// IPv6 brackets intact.
func TestWave5LaneW56ProxyEnvDefaultPort(t *testing.T) {
	tests := []struct{ raw, want string }{
		{"http://proxy.example", "http://proxy.example:80"},
		{"http://user:secret@proxy.example", "http://user:secret@proxy.example:80"},
		{"http://[::1]", "http://[::1]:80"},
		{"http://user:secret@[::1]", "http://user:secret@[::1]:80"},
		{"http://proxy.example:8080", "http://proxy.example:8080"},
		{"http://user:secret@proxy.example:3128", "http://user:secret@proxy.example:3128"},
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			env, cleanup, err := SubprocessProxyEnvWithNoProxy([]string{"KEEP=1"}, tc.raw, "*.local")
			if err != nil {
				t.Fatalf("SubprocessProxyEnv(%q): %v", tc.raw, err)
			}
			t.Cleanup(cleanup)
			vars := make(map[string]string)
			for _, entry := range env {
				key, value, _ := strings.Cut(entry, "=")
				vars[key] = value
			}
			for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
				if vars[key] != tc.want {
					t.Errorf("%s = %q, want %q", key, vars[key], tc.want)
				}
			}
			if vars["KEEP"] != "1" || vars["NO_PROXY"] != "*.local" {
				t.Errorf("environment lost entries: %q", env)
			}
		})
	}
}

// TestWave5LaneW56SocksMappedIPv6Target covers a valid IPv4-mapped IPv6
// CONNECT destination ("[::ffff:192.0.2.4]:443"): the bracketed literal is a
// real IPv6 address and the SOCKS encoder unmaps it to ATYP 0x01. Bracketed
// plain IPv4 and zone identifiers stay rejected.
func TestWave5LaneW56SocksMappedIPv6Target(t *testing.T) {
	target, err := parseProxyConnectTarget("[::ffff:192.0.2.4]:443")
	if err != nil {
		t.Fatalf("parseProxyConnectTarget(mapped IPv6): %v", err)
	}
	if !target.hasIP || target.ip.Unmap().String() != "192.0.2.4" {
		t.Fatalf("target = %+v, want the unmapped 192.0.2.4", target)
	}
	for _, raw := range []string{"[127.0.0.1]:443", "[fe80::1%eth0]:443", "fe80::1%eth0"} {
		if _, err := parseProxyConnectTarget(raw); err == nil {
			t.Errorf("parseProxyConnectTarget(%q) = nil error, want rejection", raw)
		}
	}
	if !validProxyTargetHost(&url.URL{Scheme: "http", Host: "[::ffff:192.0.2.4]:8080"}) {
		t.Error("validProxyTargetHost rejected an IPv4-mapped IPv6 authority")
	}
	if validProxyTargetHost(&url.URL{Scheme: "http", Host: "[127.0.0.1]:8080"}) {
		t.Error("validProxyTargetHost accepted a bracketed plain IPv4 authority")
	}

	// DialSOCKS5 must frame the mapped address as ATYP 0x01 IPv4 192.0.2.4.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	wire := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			errCh <- acceptErr
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		var greeting [2]byte
		if _, err := io.ReadFull(conn, greeting[:]); err != nil {
			errCh <- err
			return
		}
		if _, err := io.ReadFull(conn, make([]byte, greeting[1])); err != nil {
			errCh <- err
			return
		}
		if _, err := conn.Write([]byte{0x05, 0x00}); err != nil {
			errCh <- err
			return
		}
		var req [4]byte
		if _, err := io.ReadFull(conn, req[:]); err != nil {
			errCh <- err
			return
		}
		var host string
		switch req[3] {
		case 0x01:
			var b [4]byte
			if _, err := io.ReadFull(conn, b[:]); err != nil {
				errCh <- err
				return
			}
			host = "ipv4:" + net.IP(b[:]).String()
		case 0x04:
			var b [16]byte
			if _, err := io.ReadFull(conn, b[:]); err != nil {
				errCh <- err
				return
			}
			host = "ipv6:" + net.IP(b[:]).String()
		default:
			host = fmt.Sprintf("atyp:%#x", req[3])
		}
		var port [2]byte
		if _, err := io.ReadFull(conn, port[:]); err != nil {
			errCh <- err
			return
		}
		wire <- host + ":" + strconv.Itoa(int(binary.BigEndian.Uint16(port[:])))
		_, writeErr := conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
		errCh <- writeErr
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := DialSOCKS5(ctx, nil, ln.Addr().String(), "", "", "[::ffff:192.0.2.4]:443")
	if err != nil {
		t.Fatalf("DialSOCKS5 mapped target: %v", err)
	}
	_ = conn.Close()
	if srvErr := <-errCh; srvErr != nil {
		t.Fatalf("fake SOCKS5 peer: %v", srvErr)
	}
	if got := <-wire; got != "ipv4:192.0.2.4:443" {
		t.Fatalf("SOCKS5 CONNECT target = %q, want ipv4:192.0.2.4:443", got)
	}
}

// TestWave5LaneW56SocksBridgeRoutesMappedTarget is the end-to-end half: a proxied
// request for http://[::ffff:127.0.0.1]:port/ must reach the origin instead of
// failing target validation in the SOCKS route.
func TestWave5LaneW56SocksBridgeRoutesMappedTarget(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "mapped-ok")
	}))
	t.Cleanup(origin.Close)
	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	socksAddr := startFakeSOCKS5Server(t, "", "")
	host, portStr, err := net.SplitHostPort(socksAddr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	bridge := NewSocksBridge(host, uint16(port), "", "")
	bridgeAddr, err := bridge.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Close() })
	bridgeURL, err := url.Parse(bridgeAddr)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(bridgeURL)},
		Timeout:   5 * time.Second,
	}
	target := "http://[::ffff:127.0.0.1]:" + originURL.Port() + "/mapped"
	resp, err := client.Get(target)
	if err != nil {
		t.Fatalf("GET %s via SOCKS bridge: %v", target, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "mapped-ok" {
		t.Fatalf("response = %s %q", resp.Status, body)
	}
}

// TestWave5LaneW56BridgeTrailersStripHopByHop drives both bridges with a raw
// chunked request and a chunked origin response whose trailers are nominated in
// the Connection header: neither the "Trailer:" declaration nor the value may
// cross the bridge, while end-to-end trailers survive.
func TestWave5LaneW56BridgeTrailersStripHopByHop(t *testing.T) {
	type observation struct {
		reqHop   string
		reqKeep  string
		reqBody  string
		reqNames []string
	}
	observations := make(chan observation, 1)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			t.Errorf("origin read request body: %v", readErr)
		}
		var names []string
		for name := range r.Trailer {
			names = append(names, name)
		}
		observations <- observation{
			reqHop:   r.Trailer.Get("Digest"),
			reqKeep:  r.Trailer.Get("Server-Timing"),
			reqBody:  string(body),
			reqNames: names,
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("origin hijack: %v", err)
			return
		}
		defer conn.Close()
		payload := "body=" + string(body)
		if _, err := fmt.Fprintf(buf,
			"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close, Digest\r\nTrailer: Digest, Server-Timing\r\n\r\n",
		); err != nil {
			return
		}
		fmt.Fprintf(buf, "%x\r\n%s\r\n0\r\nDigest: resp-leak\r\nServer-Timing: resp;dur=1\r\n\r\n", len(payload), payload)
		_ = buf.Flush()
	}))
	t.Cleanup(origin.Close)
	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}

	socksAddr := startFakeSOCKS5Server(t, "", "")
	socksHost, socksPortStr, err := net.SplitHostPort(socksAddr)
	if err != nil {
		t.Fatal(err)
	}
	socksPort, err := strconv.ParseUint(socksPortStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	bridges := []struct {
		name   string
		bridge interface {
			Start() (string, error)
			Close() error
		}
	}{
		{"dynamic", NewDynamicProxyBridge(nil)},
		{"socks", NewSocksBridge(socksHost, uint16(socksPort), "", "")},
	}

	const (
		requestHead = "POST %s HTTP/1.1\r\nHost: %s\r\nTransfer-Encoding: chunked\r\n" +
			"Trailer: Digest, Server-Timing\r\nConnection: close, Digest\r\n\r\n" +
			"5\r\nhello\r\n0\r\nDigest: req-leak\r\nServer-Timing: req;dur=1\r\n\r\n"
	)
	for _, tc := range bridges {
		t.Run(tc.name, func(t *testing.T) {
			addr, err := tc.bridge.Start()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tc.bridge.Close() })
			conn, err := net.DialTimeout("tcp", strings.TrimPrefix(addr, "http://"), 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := fmt.Fprintf(conn, requestHead, origin.URL, originURL.Host); err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("read bridge response: %v\n%s", err, raw)
			}
			lower := strings.ToLower(string(raw))
			if strings.Contains(lower, "digest") {
				t.Fatalf("hop-by-hop response trailer leaked:\n%s", raw)
			}
			if !strings.Contains(string(raw), "Server-Timing: resp;dur=1") || !strings.Contains(string(raw), "body=hello") {
				t.Fatalf("end-to-end response trailer or body lost:\n%s", raw)
			}
			select {
			case observed := <-observations:
				if observed.reqHop != "" || observed.reqKeep != "req;dur=1" || observed.reqBody != "hello" {
					t.Fatalf("origin observed request trailers %+v", observed)
				}
				for _, name := range observed.reqNames {
					if strings.EqualFold(name, "Digest") {
						t.Fatalf("hop-by-hop request trailer reached the origin: %q", observed.reqNames)
					}
				}
			case <-time.After(5 * time.Second):
				t.Fatal("origin never observed the request")
			}
		})
	}
}

// TestWave5LaneW56TrailerPolicyHelpers pins the policy used by both bridge
// paths: the fixed hop-by-hop set plus Connection nominations apply to trailer
// declarations and to values parsed after the head.
func TestWave5LaneW56TrailerPolicyHelpers(t *testing.T) {
	header := http.Header{
		"Connection":  {"close, X-Nominated, Digest"},
		"X-Nominated": {"hop"},
		"X-Keep":      {"ok"},
	}
	drop := proxyBridgeHopByHopDropSet(header, "Proxy-Authenticate")
	for _, name := range []string{"connection", "trailer", "transfer-encoding", "x-nominated", "digest", "proxy-authenticate"} {
		if _, ok := drop[name]; !ok {
			t.Errorf("drop set missing %q: %v", name, drop)
		}
	}
	if _, ok := drop["x-keep"]; ok {
		t.Errorf("drop set kept an end-to-end header: %v", drop)
	}
	trailer := http.Header{
		"X-Nominated":   {"leak"},
		"Digest":        {"nominated-leak"},
		"Server-Timing": {"total;dur=1"},
		"X-Keep":        {"unknown-x-dropped"},
		"Trailer":       {"leak"},
	}
	proxyBridgeStripTrailerFields(trailer, drop)
	if len(trailer) != 1 || trailer.Get("Server-Timing") != "total;dur=1" {
		t.Fatalf("stripped trailer = %v, want only Server-Timing", trailer)
	}

	// A trailer value parsed after the head (net/http merges it into the same
	// map while the body streams) is stripped when the body reaches EOF.
	values := http.Header{
		"X-Nominated":      {"late leak"},
		"Digest":           {"late nominated leak"},
		"X-Accel-Redirect": {"/internal"},
		"Server-Timing":    {"late;dur=2"},
	}
	stripper := &proxyBridgeTrailerStripper{
		ReadCloser: io.NopCloser(strings.NewReader("payload")),
		trailer:    values,
		drop:       drop,
	}
	body, err := io.ReadAll(stripper)
	if err != nil || string(body) != "payload" {
		t.Fatalf("stripper body = %q, %v", body, err)
	}
	if values.Get("X-Nominated") != "" || values.Get("Digest") != "" ||
		values.Get("X-Accel-Redirect") != "" || values.Get("Server-Timing") != "late;dur=2" {
		t.Fatalf("trailer values after EOF = %v", values)
	}

	// The drop set is computed before deletion, so calling it after removing the
	// Connection header must not silently widen or narrow what a prior pass saw.
	proxyBridgeRemoveHopByHop(header)
	for _, name := range []string{"Connection", "X-Nominated"} {
		if header.Get(name) != "" {
			t.Errorf("header %q survived stripping", name)
		}
	}
	if header.Get("X-Keep") != "ok" {
		t.Error("end-to-end header was stripped")
	}
}

// TestWave5LaneW56TrailerForbiddenFields pins the RFC 9110 forbidden-trailer
// policy at helper level: framing, routing, authentication, control and
// payload-processing fields never survive, while explicitly allowlisted
// end-to-end trailers do.
func TestWave5LaneW56TrailerForbiddenFields(t *testing.T) {
	drop := proxyBridgeTrailerDropSet(http.Header{"Connection": {"close, X-Nominated"}})
	for _, name := range []string{
		"proxy-authorization", "proxy-authenticate", "proxy-connection",
		"content-length", "transfer-encoding", "host", "authorization",
		"www-authenticate", "content-encoding", "content-type", "content-range",
		"range", "cache-control", "max-forwards", "trailer", "te",
		"connection", "keep-alive", "upgrade", "expect",
		"if-match", "if-none-match", "if-modified-since", "if-unmodified-since", "if-range",
		"x-nominated",
	} {
		if _, ok := drop[name]; !ok {
			t.Errorf("trailer drop set missing %q", name)
		}
	}
	if _, ok := drop["server-timing"]; ok {
		t.Errorf("trailer drop set dropped an allowlisted end-to-end field")
	}
	trailer := http.Header{
		"Proxy-Authorization": {"leak"},
		"Proxy-Authenticate":  {"leak"},
		"Content-Length":      {"0"},
		"Host":                {"evil.example"},
		"WWW-Authenticate":    {"leak"},
		"Content-Type":        {"text/plain"},
		"X-Accel-Redirect":    {"/secret"},
		"X-Keep":              {"unknown-x"},
		"Server-Timing":       {"ok;dur=1"},
	}
	proxyBridgeStripTrailerFields(trailer, drop)
	if len(trailer) != 1 || trailer.Get("Server-Timing") != "ok;dur=1" {
		t.Fatalf("stripped trailer = %v, want only Server-Timing", trailer)
	}
}

// TestWave5LaneW56BridgeTrailersDropProxyAndForbidden drives both bridge paths
// with Proxy-Authorization and other forbidden trailer fields: neither the
// "Trailer:" declaration nor the received values may reach the peer, while
// explicitly allowlisted end-to-end trailers survive.
func TestWave5LaneW56BridgeTrailersDropProxyAndForbidden(t *testing.T) {
	type observation struct {
		proxyAuth string
		host      string
		keep      string
		names     []string
	}
	observations := make(chan observation, 1)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			t.Errorf("origin read request body: %v", readErr)
		}
		var names []string
		for name := range r.Trailer {
			names = append(names, name)
		}
		observations <- observation{
			proxyAuth: r.Trailer.Get("Proxy-Authorization"),
			host:      r.Trailer.Get("Host"),
			keep:      r.Trailer.Get("Server-Timing"),
			names:     names,
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("origin hijack: %v", err)
			return
		}
		defer conn.Close()
		payload := "body=" + string(body)
		if _, err := fmt.Fprintf(buf,
			"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n"+
				"Trailer: Server-Timing, Proxy-Authenticate, WWW-Authenticate\r\n\r\n",
		); err != nil {
			return
		}
		fmt.Fprintf(buf, "%x\r\n%s\r\n0\r\nServer-Timing: resp;dur=1\r\nProxy-Authenticate: Basic leak\r\nWWW-Authenticate: Basic leak2\r\n\r\n", len(payload), payload)
		_ = buf.Flush()
	}))
	t.Cleanup(origin.Close)
	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}

	socksAddr := startFakeSOCKS5Server(t, "", "")
	socksHost, socksPortStr, err := net.SplitHostPort(socksAddr)
	if err != nil {
		t.Fatal(err)
	}
	socksPort, err := strconv.ParseUint(socksPortStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	bridges := []struct {
		name   string
		bridge interface {
			Start() (string, error)
			Close() error
		}
	}{
		{"dynamic", NewDynamicProxyBridge(nil)},
		{"socks", NewSocksBridge(socksHost, uint16(socksPort), "", "")},
	}

	const requestHead = "POST %s HTTP/1.1\r\nHost: %s\r\nTransfer-Encoding: chunked\r\n" +
		"Trailer: Server-Timing, Proxy-Authorization, Host\r\nConnection: close\r\n\r\n" +
		"5\r\nhello\r\n0\r\nServer-Timing: req;dur=1\r\nProxy-Authorization: Basic leak\r\nHost: evil.example\r\n\r\n"
	for _, tc := range bridges {
		t.Run(tc.name, func(t *testing.T) {
			addr, err := tc.bridge.Start()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tc.bridge.Close() })
			conn, err := net.DialTimeout("tcp", strings.TrimPrefix(addr, "http://"), 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := fmt.Fprintf(conn, requestHead, origin.URL, originURL.Host); err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("read bridge response: %v\n%s", err, raw)
			}
			lower := strings.ToLower(string(raw))
			if strings.Contains(lower, "proxy-authenticate") || strings.Contains(lower, "www-authenticate") {
				t.Fatalf("forbidden response trailer leaked:\n%s", raw)
			}
			if !strings.Contains(string(raw), "Server-Timing: resp;dur=1") || !strings.Contains(string(raw), "body=hello") {
				t.Fatalf("end-to-end response trailer or body lost:\n%s", raw)
			}
			select {
			case observed := <-observations:
				if observed.proxyAuth != "" || observed.host != "" || observed.keep != "req;dur=1" {
					t.Fatalf("origin observed request trailers %+v", observed)
				}
				for _, name := range observed.names {
					if strings.EqualFold(name, "Proxy-Authorization") || strings.EqualFold(name, "Host") {
						t.Fatalf("forbidden request trailer reached the origin: %q", observed.names)
					}
				}
			case <-time.After(5 * time.Second):
				t.Fatal("origin never observed the request")
			}
		})
	}
}
