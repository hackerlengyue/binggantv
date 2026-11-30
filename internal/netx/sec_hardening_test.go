package netx

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestSecFix05LoopbackProxyAuthentication(t *testing.T) {
	for _, bridgeType := range []string{"socks", "dynamic"} {
		t.Run(bridgeType, func(t *testing.T) {
			var routeCalls atomic.Int32
			var upstreamCalls atomic.Int32
			var originCalls atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				originCalls.Add(1)
				if len(req.Header.Values("Proxy-Authorization")) != 0 {
					t.Error("origin received local proxy credentials")
				}
				_, _ = io.WriteString(w, "origin response")
			}))
			t.Cleanup(origin.Close)

			var bridge interface {
				EnableLocalAuth()
				Start() (string, error)
				Close() error
			}
			switch bridgeType {
			case "socks":
				addr := startFakeSOCKS5Server(t, "upstream-user", "test-upstream-value")
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					t.Fatal(err)
				}
				portNumber, err := strconv.ParseUint(port, 10, 16)
				if err != nil {
					t.Fatal(err)
				}
				socks := NewSocksBridge(host, uint16(portNumber), "upstream-user", "test-upstream-value")
				socks.dialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
					upstreamCalls.Add(1)
					return (&net.Dialer{}).DialContext(ctx, network, address)
				}
				bridge = socks
			case "dynamic":
				dynamic := NewDynamicProxyBridge(func(*http.Request) (*url.URL, error) {
					routeCalls.Add(1)
					return nil, nil
				})
				dynamic.dialer.Control = func(_, _ string, _ syscall.RawConn) error {
					upstreamCalls.Add(1)
					return nil
				}
				bridge = dynamic
			}
			bridge.EnableLocalAuth()
			proxyURL := secFix05StartProxy(t, bridge.Start)
			t.Cleanup(func() { _ = bridge.Close() })
			if again := secFix05StartProxy(t, bridge.Start); again.String() != proxyURL.String() {
				t.Fatal("repeated Start changed the running proxy URL")
			}

			originAddr := strings.TrimPrefix(origin.URL, "http://")
			token, _ := proxyURL.User.Password()
			badToken := strings.Repeat("0", len(token))
			if token == badToken {
				badToken = strings.Repeat("1", len(token))
			}
			badAuth := secFix05BasicAuth(url.UserPassword(proxyURL.User.Username(), badToken))
			for _, method := range []string{http.MethodGet, http.MethodConnect} {
				t.Run(method, func(t *testing.T) {
					target := origin.URL + "/live"
					if method == http.MethodConnect {
						target = originAddr
					}
					for _, tc := range []struct{ name, auth string }{
						{name: "missing"},
						{name: "wrong", auth: badAuth},
					} {
						t.Run(tc.name, func(t *testing.T) {
							conn, _, resp := secFix05ProxyRequest(t, proxyURL.Host, method, target, originAddr, tc.auth)
							defer conn.Close()
							defer resp.Body.Close()
							if resp.StatusCode != http.StatusProxyAuthRequired || !strings.HasPrefix(resp.Header.Get("Proxy-Authenticate"), "Basic ") {
								t.Fatalf("proxy response = %q, want 407 with a Basic challenge", resp.Status)
							}
							if routes, dials, requests := routeCalls.Load(), upstreamCalls.Load(), originCalls.Load(); routes != 0 || dials != 0 || requests != 0 {
								t.Fatalf("rejected request triggered %d routes, %d upstream dials and %d origin requests", routes, dials, requests)
							}
						})
					}
				})
			}

			t.Run("authenticated HTTP", func(t *testing.T) {
				transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
				defer transport.CloseIdleConnections()
				client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
				resp, err := client.Get(origin.URL)
				if err != nil {
					t.Fatalf("GET via loopback proxy: %v", err)
				}
				secFix05CheckOriginResponse(t, resp)
			})
			t.Run("authenticated CONNECT", func(t *testing.T) {
				conn, reader, resp := secFix05ProxyRequest(t, proxyURL.Host, http.MethodConnect, originAddr, originAddr, secFix05BasicAuth(proxyURL.User))
				defer conn.Close()
				defer resp.Body.Close()
				if resp.Status != "200 Connection Established" {
					t.Fatalf("CONNECT response = %q", resp.Status)
				}
				if _, err := fmt.Fprintf(conn, "GET /live HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", originAddr); err != nil {
					t.Fatal(err)
				}
				originResp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
				if err != nil {
					t.Fatalf("read tunneled origin response: %v", err)
				}
				secFix05CheckOriginResponse(t, originResp)
			})
			if dials, requests := upstreamCalls.Load(), originCalls.Load(); dials != 2 || requests != 2 {
				t.Errorf("authenticated requests triggered %d upstream dials and %d origin requests, want 2 each", dials, requests)
			}
		})
	}
}

func TestSecFix05SubprocessProxyEnv(t *testing.T) {
	base := []string{"Http_Proxy=http://old-http.invalid", "Https_Proxy=http://old-https.invalid", "No_Proxy=*.local", "KEEP=1"}
	seenTokens := make(map[string]bool)
	for _, scheme := range []string{"https", "socks5"} {
		t.Run(scheme, func(t *testing.T) {
			for range 2 {
				env, cleanup, err := SubprocessProxyEnvWithNoProxy(base, scheme+"://upstream:test-value@127.0.0.1:9", "*.local")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(cleanup)
				vars := make(map[string]string)
				for _, entry := range env {
					key, value, _ := strings.Cut(entry, "=")
					vars[key] = value
				}
				for _, key := range []string{"Http_Proxy", "Https_Proxy", "No_Proxy"} {
					if _, ok := vars[key]; ok {
						t.Errorf("stale environment entry %s survived normalization", key)
					}
				}
				if vars["NO_PROXY"] != "*.local" || vars["no_proxy"] != "*.local" || vars["KEEP"] != "1" {
					t.Fatal("subprocess environment lost the selected bypass list or unrelated entry")
				}
				for _, key := range []string{"HTTP_PROXY", "https_proxy", "HTTPS_PROXY"} {
					if vars[key] != vars["http_proxy"] {
						t.Errorf("%s differs from http_proxy", key)
					}
				}
				proxyURL := secFix05ParseProxy(t, vars["http_proxy"])
				token, _ := proxyURL.User.Password()
				if token == "test-value" || seenTokens[token] {
					t.Fatal("loopback token reused an upstream credential or another bridge's token")
				}
				seenTokens[token] = true
			}
		})
	}
}

// TestSecFix13LocalAuthAfterStart covers EnableLocalAuth being called after the
// listener is already accepting: the bridge must mint the token eagerly rather
// than leaving authUser set with an empty token (which rejected every request).
func TestSecFix13LocalAuthAfterStart(t *testing.T) {
	for _, order := range []string{"before-start", "after-start"} {
		for _, bridgeType := range []string{"socks", "dynamic"} {
			t.Run(order+"/"+bridgeType, func(t *testing.T) {
				var dials atomic.Int32
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					_, _ = io.WriteString(w, "origin response")
				}))
				t.Cleanup(origin.Close)

				var auth *loopbackProxy
				var bridge interface {
					EnableLocalAuth()
					Start() (string, error)
					Close() error
				}
				switch bridgeType {
				case "socks":
					addr := startFakeSOCKS5Server(t, "up", "pw")
					host, port, err := net.SplitHostPort(addr)
					if err != nil {
						t.Fatal(err)
					}
					portNumber, err := strconv.ParseUint(port, 10, 16)
					if err != nil {
						t.Fatal(err)
					}
					socks := NewSocksBridge(host, uint16(portNumber), "up", "pw")
					socks.dialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
						dials.Add(1)
						return (&net.Dialer{}).DialContext(ctx, network, address)
					}
					bridge, auth = socks, &socks.loopbackProxy
				case "dynamic":
					dynamic := NewDynamicProxyBridge(func(*http.Request) (*url.URL, error) { return nil, nil })
					bridge, auth = dynamic, &dynamic.loopbackProxy
				}
				t.Cleanup(func() { _ = bridge.Close() })

				if order == "before-start" {
					bridge.EnableLocalAuth()
				}
				if order == "after-start" {
					// Before auth is enabled the bridge hands out a plain URL; only
					// after EnableLocalAuth must Start report credentials.
					if raw, err := bridge.Start(); err != nil {
						t.Fatal(err)
					} else if parsed, err := url.Parse(raw); err != nil || parsed.User != nil {
						t.Fatalf("pre-auth URL = %q, want no credentials", raw)
					}
					bridge.EnableLocalAuth()
				}
				auth.mu.Lock()
				token := auth.authToken
				auth.mu.Unlock()
				if decoded, err := hex.DecodeString(token); err != nil || len(decoded) != 16 {
					t.Fatal("EnableLocalAuth did not immediately generate a 16-byte hex token")
				}
				proxyURL := secFix05StartProxy(t, bridge.Start)
				if password, _ := proxyURL.User.Password(); password != token {
					t.Fatal("Start did not return the token generated by EnableLocalAuth")
				}

				// Missing credentials are still rejected (auth is active, not bypassed).
				conn, _, resp := secFix05ProxyRequest(t, proxyURL.Host, http.MethodGet, origin.URL, strings.TrimPrefix(origin.URL, "http://"), "")
				if resp.StatusCode != http.StatusProxyAuthRequired {
					t.Fatalf("unauthenticated GET = %q, want 407", resp.Status)
				}
				_ = resp.Body.Close()
				_ = conn.Close()

				// The generated credentials authenticate cleanly.
				transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
				defer transport.CloseIdleConnections()
				client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
				originResp, err := client.Get(origin.URL)
				if err != nil {
					t.Fatalf("GET via loopback proxy: %v", err)
				}
				secFix05CheckOriginResponse(t, originResp)

				// Enabling auth twice must not rotate the token out from under an
				// already handed-out proxy URL.
				bridge.EnableLocalAuth()
				if third := secFix05StartProxy(t, bridge.Start); third.String() != proxyURL.String() {
					t.Fatalf("second EnableLocalAuth changed the proxy URL: %q", third)
				}
				if bridgeType == "socks" && dials.Load() == 0 {
					t.Error("authenticated request never reached the SOCKS dialer")
				}
			})
		}
	}
}

func secFix05StartProxy(t *testing.T, start func() (string, error)) *url.URL {
	t.Helper()
	raw, err := start()
	if err != nil {
		t.Fatalf("start loopback proxy: %v", err)
	}
	return secFix05ParseProxy(t, raw)
}

func secFix05ParseProxy(t *testing.T, raw string) *url.URL {
	t.Helper()
	proxyURL, err := url.Parse(raw)
	if err != nil || proxyURL.Scheme != "http" || proxyURL.Hostname() != "127.0.0.1" || proxyURL.Port() == "" || proxyURL.User == nil || proxyURL.User.Username() == "" {
		t.Fatal("expected an authenticated HTTP proxy URL on loopback")
	}
	if token, ok := proxyURL.User.Password(); !ok || len(token) != localProxyAuthTokenBytes*2 {
		t.Fatal("proxy URL is missing the generated token")
	}
	return proxyURL
}

func secFix05BasicAuth(user *url.Userinfo) string {
	token, _ := user.Password()
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user.Username()+":"+token))
}

func secFix05ProxyRequest(t *testing.T, addr, method, target, host, auth string) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var proxyHeader string
	if auth != "" {
		proxyHeader = "Proxy-Authorization: " + auth + "\r\n"
	}
	if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", method, target, host, proxyHeader); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: method})
	if err != nil {
		t.Fatalf("read proxy response: %v", err)
	}
	return conn, reader, resp
}

func secFix05CheckOriginResponse(t *testing.T, resp *http.Response) {
	t.Helper()
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "origin response" {
		t.Fatalf("origin response = %q, %q, %v", resp.Status, body, err)
	}
}
