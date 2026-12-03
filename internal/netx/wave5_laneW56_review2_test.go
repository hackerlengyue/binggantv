package netx

import (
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

// TestWave5TrailerAllowlistHelpers pins the strict RFC 9110 §6.5.1 allowlist:
// only explicitly named safe trailer fields cross the bridge; response
// controls, routing, caching, authentication, framing, and unknown X-* fields
// (including X-Accel-Redirect) are stripped from both the Trailer declaration
// and EOF-merged trailer values.
func TestWave5TrailerAllowlistHelpers(t *testing.T) {
	for _, name := range []string{
		"server-timing", "grpc-status", "grpc-message", "grpc-status-details-bin",
		"digest", "repr-digest", "content-digest", "signature", "signature-input",
	} {
		if !proxyBridgeAllowsTrailerField(name) {
			t.Errorf("allowlist rejected %q", name)
		}
	}
	for _, name := range []string{
		"retry-after", "vary", "cache-control", "expires", "location",
		"proxy-authenticate", "proxy-authorization", "authorization", "www-authenticate",
		"content-length", "transfer-encoding", "host", "trailer", "connection",
		"content-range", "content-type", "set-cookie",
		"x-accel-redirect", "x-request-id", "x-trace-id", "x-kankan-meta",
		"x-api-key", "x-auth-token", "x-session-id", "x-cache-status",
		"x-forwarded-for", "x-real-ip", "x-proxy-status", "x-http-method-override",
	} {
		if proxyBridgeAllowsTrailerField(name) {
			t.Errorf("allowlist admitted %q", name)
		}
	}

	trailer := http.Header{
		"Retry-After":         {"120"},
		"Vary":                {"Accept-Encoding"},
		"Cache-Control":       {"no-store"},
		"Proxy-Authenticate":  {"Basic leak"},
		"Content-Length":      {"0"},
		"X-Forwarded-For":     {"203.0.113.9"},
		"X-API-Key":           {"secret"},
		"X-Accel-Redirect":    {"/internal/secret"},
		"X-Resp-Keep":         {"unknown-x"},
		"X-Request-Id":        {"abc"},
		"Server-Timing":       {"total;dur=1"},
		"Content-Digest":      {"sha-256=:abc:"},
		"Grpc-Status-Details": {"0"},
	}
	drop := proxyBridgeTrailerDropSet(http.Header{"Connection": {"close"}})
	proxyBridgeStripTrailerFields(trailer, drop)
	want := map[string]string{
		"Server-Timing":  "total;dur=1",
		"Content-Digest": "sha-256=:abc:",
	}
	if len(trailer) != len(want) {
		t.Fatalf("stripped trailer = %v, want %v", trailer, want)
	}
	for name, value := range want {
		if trailer.Get(name) != value {
			t.Fatalf("stripped trailer = %v, want %v", trailer, want)
		}
	}
}

// TestWave5BridgeTrailersDropResponseControls drives both bridges with a raw
// chunked request and a hijacked origin response: Retry-After, Vary,
// X-Accel-Redirect, and unknown X-* fields must not appear in either the
// "Trailer:" declaration or the body-EOF trailer values in either direction,
// while explicitly allowlisted end-to-end trailers survive.
func TestWave5BridgeTrailersDropResponseControls(t *testing.T) {
	type observation struct {
		names         []string
		contentDigest string
		serverTiming  string
		retryAfter    string
		vary          string
		accelRedirect string
		unknownX      string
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
			names:         names,
			contentDigest: r.Trailer.Get("Content-Digest"),
			serverTiming:  r.Trailer.Get("Server-Timing"),
			retryAfter:    r.Trailer.Get("Retry-After"),
			vary:          r.Trailer.Get("Vary"),
			accelRedirect: r.Trailer.Get("X-Accel-Redirect"),
			unknownX:      r.Trailer.Get("X-Req-Unknown"),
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
				"Trailer: Content-Digest, Server-Timing, Retry-After, Vary, Proxy-Authenticate, X-Accel-Redirect, X-Resp-Unknown\r\n\r\n",
		); err != nil {
			return
		}
		fmt.Fprintf(buf, "%x\r\n%s\r\n0\r\n"+
			"Content-Digest: sha-256=:resp:\r\nServer-Timing: total;dur=1\r\n"+
			"Retry-After: 120\r\nVary: Accept-Encoding\r\nProxy-Authenticate: Basic leak\r\n"+
			"X-Accel-Redirect: /internal/secret\r\nX-Resp-Unknown: resp-drop\r\n\r\n",
			len(payload), payload)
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
		"Trailer: Content-Digest, Server-Timing, Retry-After, Vary, Proxy-Authorization, X-Accel-Redirect, X-Req-Unknown\r\n" +
		"Connection: close\r\n\r\n" +
		"5\r\nhello\r\n0\r\n" +
		"Content-Digest: sha-256=:req:\r\nServer-Timing: req;dur=2\r\n" +
		"Retry-After: 30\r\nVary: Origin\r\nProxy-Authorization: Basic leak\r\n" +
		"X-Accel-Redirect: /internal/req\r\nX-Req-Unknown: req-drop\r\n\r\n"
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
			for _, forbidden := range []string{"retry-after", "vary", "proxy-authenticate", "x-accel-redirect", "x-resp-unknown"} {
				if strings.Contains(lower, forbidden) {
					t.Fatalf("disallowed response trailer %q leaked:\n%s", forbidden, raw)
				}
			}
			if !strings.Contains(string(raw), "Content-Digest: sha-256=:resp:") ||
				!strings.Contains(string(raw), "Server-Timing: total;dur=1") ||
				!strings.Contains(string(raw), "body=hello") {
				t.Fatalf("allowlisted response trailer or body lost:\n%s", raw)
			}
			select {
			case observed := <-observations:
				if observed.contentDigest != "sha-256=:req:" || observed.serverTiming != "req;dur=2" {
					t.Fatalf("allowlisted request trailers lost: %+v", observed)
				}
				if observed.retryAfter != "" || observed.vary != "" ||
					observed.accelRedirect != "" || observed.unknownX != "" {
					t.Fatalf("disallowed request trailer reached the origin: %+v", observed)
				}
				for _, name := range observed.names {
					lowerName := strings.ToLower(name)
					if strings.Contains(lowerName, "retry-after") || strings.Contains(lowerName, "vary") ||
						strings.Contains(lowerName, "proxy-") || strings.HasPrefix(lowerName, "x-") {
						t.Fatalf("disallowed request trailer declaration reached the origin: %q", observed.names)
					}
				}
			case <-time.After(5 * time.Second):
				t.Fatal("origin never observed the request")
			}
		})
	}
}
