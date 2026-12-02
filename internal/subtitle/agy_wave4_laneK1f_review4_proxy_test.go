package subtitle

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"
)

// asrK1eObservation is what the test proxy saw for one tunnel.
type asrK1eObservation struct {
	connectTarget string
	proxyAuth     string
	sni           string
	host          string
}

type asrK1eBufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *asrK1eBufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// serveASROriginTLS terminates origin TLS with cert and answers one model
// download. It reports the SNI and Host header of the inner request.
func serveASROriginTLS(conn net.Conn, cert tls.Certificate, observed chan<- asrK1eObservation, base asrK1eObservation) {
	tlsConn := tls.Server(conn, &tls.Config{
		Certificates: []tls.Certificate{cert},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			base.sni = hello.ServerName
			return nil, nil
		},
	})
	if err := tlsConn.Handshake(); err != nil {
		return
	}
	defer tlsConn.Close()
	req, err := http.ReadRequest(bufio.NewReader(tlsConn))
	if err != nil {
		return
	}
	base.host = req.Host
	_ = req.Body.Close()
	observed <- base
	const body = "model-bytes"
	_, _ = fmt.Fprintf(tlsConn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
}

// newASRDynamicHeaderProxy is a plain HTTP CONNECT proxy that records the
// CONNECT headers and terminates origin TLS for example.com.
func newASRDynamicHeaderProxy(t *testing.T) (*url.URL, *x509.CertPool, <-chan asrK1eObservation) {
	t.Helper()
	originCert, originLeaf := asrTestCert(t, []string{"example.com"}, nil)
	pool := x509.NewCertPool()
	pool.AddCert(originLeaf)
	observed := make(chan asrK1eObservation, 2)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		serveASROriginTLS(conn, originCert, observed, asrK1eObservation{
			connectTarget: r.Host,
			proxyAuth:     r.Header.Get("Proxy-Authorization"),
		})
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	return proxyURL, pool, observed
}

// TestWave4LaneK1eProxyConnectHeaderGetterRuns covers Transport's dynamic
// GetProxyConnectHeader source, which must replace the static header set on the
// CONNECT request.
func TestWave4LaneK1eProxyConnectHeaderGetterRuns(t *testing.T) {
	proxyURL, pool, observed := newASRDynamicHeaderProxy(t)
	oldLookup := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = oldLookup })
	asrDownloadLookupIPFn = asrProxyPublicLookup

	client := &http.Client{Transport: &http.Transport{
		Proxy:           func(*http.Request) (*url.URL, error) { return proxyURL, nil },
		TLSClientConfig: &tls.Config{RootCAs: pool},
		ProxyConnectHeader: http.Header{
			"X-Static": {"ignored"},
		},
		GetProxyConnectHeader: func(context.Context, *url.URL, string) (http.Header, error) {
			return http.Header{"Proxy-Authorization": {"Bearer dynamic-token"}}, nil
		},
	}}
	clientForURL, cleanup, err := asrDownloadClient(client)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := doASRDownload(t, clientForURL, "https://example.com/model.tar.bz2"); err != nil {
		t.Fatalf("download with a dynamic connect header failed: %v", err)
	}
	select {
	case obs := <-observed:
		if obs.proxyAuth != "Bearer dynamic-token" {
			t.Fatalf("CONNECT Proxy-Authorization = %q, want the dynamic header", obs.proxyAuth)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proxy saw no tunnel")
	}
}

func doASRDownload(t *testing.T, clientForURL func(*url.URL) *http.Client, target string) error {
	t.Helper()
	endpoint, err := url.Parse(target)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	resp, err := clientForURL(endpoint).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if string(body) != "model-bytes" {
		return fmt.Errorf("body = %q", body)
	}
	return nil
}

// startASRTestSOCKS5 runs a minimal RFC 1928/1929 SOCKS5 proxy that reports the
// numeric CONNECT target and then terminates origin TLS. It reports a
// "DOMAIN:<name>" observation if a client ever sends a hostname instead of a
// pinned address.
func startASRTestSOCKS5(t *testing.T, requireAuth bool, wantUser, wantPass string, originCert tls.Certificate) (*url.URL, <-chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	observed := make(chan string, 4)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				var greeting [2]byte
				if _, err := io.ReadFull(reader, greeting[:]); err != nil {
					return
				}
				if greeting[0] != 0x05 {
					return
				}
				methods := make([]byte, int(greeting[1]))
				if _, err := io.ReadFull(reader, methods); err != nil {
					return
				}
				if requireAuth {
					_, _ = conn.Write([]byte{0x05, 0x02})
					var authHead [2]byte
					if _, err := io.ReadFull(reader, authHead[:]); err != nil {
						return
					}
					username := make([]byte, int(authHead[1]))
					if _, err := io.ReadFull(reader, username); err != nil {
						return
					}
					var passLen [1]byte
					if _, err := io.ReadFull(reader, passLen[:]); err != nil {
						return
					}
					pass := make([]byte, int(passLen[0]))
					if _, err := io.ReadFull(reader, pass); err != nil {
						return
					}
					if string(username) != wantUser || string(pass) != wantPass {
						_, _ = conn.Write([]byte{0x01, 0x01})
						return
					}
					_, _ = conn.Write([]byte{0x01, 0x00})
				} else {
					_, _ = conn.Write([]byte{0x05, 0x00})
				}
				var request [4]byte
				if _, err := io.ReadFull(reader, request[:]); err != nil {
					return
				}
				address := ""
				switch request[3] {
				case 0x01:
					raw := make([]byte, 4)
					if _, err := io.ReadFull(reader, raw); err != nil {
						return
					}
					address = net.IP(raw).String()
				case 0x04:
					raw := make([]byte, 16)
					if _, err := io.ReadFull(reader, raw); err != nil {
						return
					}
					address = net.IP(raw).String()
				case 0x03:
					var length [1]byte
					if _, err := io.ReadFull(reader, length[:]); err != nil {
						return
					}
					raw := make([]byte, int(length[0]))
					if _, err := io.ReadFull(reader, raw); err != nil {
						return
					}
					observed <- "DOMAIN:" + string(raw)
					_, _ = conn.Write([]byte{0x05, 0x01, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				default:
					return
				}
				var portRaw [2]byte
				if _, err := io.ReadFull(reader, portRaw[:]); err != nil {
					return
				}
				port := int(portRaw[0])<<8 | int(portRaw[1])
				observed <- net.JoinHostPort(address, strconv.Itoa(port))
				if _, err := conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
					return
				}
				serveASROriginTLS(&asrK1eBufferedConn{Conn: conn, reader: reader}, originCert, make(chan asrK1eObservation, 1), asrK1eObservation{})
			}(conn)
		}
	}()
	proxyURL, err := url.Parse("socks5://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return proxyURL, observed
}

func socks5Client(t *testing.T, proxyURL *url.URL, roots *x509.CertPool) (func(*url.URL) *http.Client, func()) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{
		Proxy:           func(*http.Request) (*url.URL, error) { return proxyURL, nil },
		TLSClientConfig: &tls.Config{RootCAs: roots},
	}}
	clientForURL, cleanup, err := asrDownloadClient(client)
	if err != nil {
		t.Fatal(err)
	}
	return clientForURL, cleanup
}

// TestWave4LaneK1eSOCKS5ProxyTunnel verifies a socks5:// proxy is dialed with
// the locally validated numeric destination, never a hostname.
func TestWave4LaneK1eSOCKS5ProxyTunnel(t *testing.T) {
	originCert, originLeaf := asrTestCert(t, []string{"example.com"}, nil)
	pool := x509.NewCertPool()
	pool.AddCert(originLeaf)
	proxyURL, observed := startASRTestSOCKS5(t, false, "", "", originCert)
	oldLookup := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = oldLookup })
	asrDownloadLookupIPFn = asrProxyPublicLookup

	clientForURL, cleanup := socks5Client(t, proxyURL, pool)
	defer cleanup()
	if err := doASRDownload(t, clientForURL, "https://example.com/model.tar.bz2"); err != nil {
		t.Fatalf("SOCKS5 proxied download failed: %v", err)
	}
	select {
	case target := <-observed:
		if target != "93.184.216.34:443" {
			t.Fatalf("SOCKS5 target = %q, want the validated numeric address", target)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SOCKS5 proxy saw no CONNECT")
	}
}

// TestWave4LaneK1eSOCKS5ProxyAuth verifies RFC 1929 username/password
// authentication against a socks5:// URL carrying credentials.
func TestWave4LaneK1eSOCKS5ProxyAuth(t *testing.T) {
	originCert, originLeaf := asrTestCert(t, []string{"example.com"}, nil)
	pool := x509.NewCertPool()
	pool.AddCert(originLeaf)
	proxyURL, observed := startASRTestSOCKS5(t, true, "kankan", "s3cret", originCert)
	proxyURL.User = url.UserPassword("kankan", "s3cret")
	oldLookup := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = oldLookup })
	asrDownloadLookupIPFn = asrProxyPublicLookup

	clientForURL, cleanup := socks5Client(t, proxyURL, pool)
	defer cleanup()
	if err := doASRDownload(t, clientForURL, "https://example.com/model.tar.bz2"); err != nil {
		t.Fatalf("SOCKS5 authenticated download failed: %v", err)
	}
	select {
	case target := <-observed:
		if target != "93.184.216.34:443" {
			t.Fatalf("authenticated SOCKS5 target = %q", target)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SOCKS5 proxy saw no CONNECT")
	}
}

// TestWave4LaneK1eSOCKS5RejectsPrivateTarget verifies the private-address
// rejection happens before any proxy connection is made.
func TestWave4LaneK1eSOCKS5RejectsPrivateTarget(t *testing.T) {
	originCert, originLeaf := asrTestCert(t, []string{"example.com"}, nil)
	pool := x509.NewCertPool()
	pool.AddCert(originLeaf)
	proxyURL, observed := startASRTestSOCKS5(t, false, "", "", originCert)
	oldLookup := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = oldLookup })
	asrDownloadLookupIPFn = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("10.1.2.3")}}, nil
	}

	clientForURL, cleanup := socks5Client(t, proxyURL, pool)
	defer cleanup()
	err := doASRDownload(t, clientForURL, "https://example.com/model.tar.bz2")
	if !errors.Is(err, asrDownloadRestrictedError) {
		t.Fatalf("private SOCKS5 destination = %v, want restricted", err)
	}
	select {
	case target := <-observed:
		t.Fatalf("private destination reached the SOCKS5 proxy: %q", target)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestWave4LaneK1eTunnelCancelAbortsUnansweredConnect verifies context
// cancellation tears down an unanswered CONNECT immediately instead of waiting
// for the tunnel deadline.
func TestWave4LaneK1eTunnelCancelAbortsUnansweredConnect(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	accepted := make(chan struct{}, 1)
	serverClosed := make(chan struct{}, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		accepted <- struct{}{}
		// Never answer the CONNECT: only closing from the client side ends this.
		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()
		serverClosed <- struct{}{}
	}()
	proxyURL := &url.URL{Scheme: "http", Host: listener.Addr().String()}
	oldLookup := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = oldLookup })
	asrDownloadLookupIPFn = asrProxyPublicLookup

	client := &http.Client{Transport: &http.Transport{
		Proxy: func(*http.Request) (*url.URL, error) { return proxyURL, nil },
	}}
	clientForURL, cleanup, err := asrDownloadClient(client)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	endpoint, err := url.Parse("https://example.com/model.tar.bz2")
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-accepted
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err = clientForURL(endpoint).Do(req)
	if err == nil {
		t.Fatal("unanswered CONNECT unexpectedly succeeded")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("cancellation took %v; the tunnel timeout was not interruptible", elapsed)
	}
	// net/http detaches the request context before DialTLSContext, so the dial
	// itself must carry the live request context: canceling it has to close the
	// proxy-side TCP connection, not just return from Do.
	select {
	case <-serverClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("request cancellation left the proxy-side TCP connection open")
	}
}

// TestWave4LaneK1eTunnelDeadlineCapped verifies the tunnel timeout always caps
// handshake setup, even when the caller context has a much longer deadline.
func TestWave4LaneK1eTunnelDeadlineCapped(t *testing.T) {
	now := time.Now()
	plain := asrTunnelDeadline(context.Background(), now)
	if !plain.Equal(now.Add(asrProxyTunnelTimeout)) {
		t.Fatalf("plain deadline = %v, want now+tunnel timeout", plain)
	}
	longCtx, cancelLong := context.WithDeadline(context.Background(), now.Add(time.Hour))
	defer cancelLong()
	if got := asrTunnelDeadline(longCtx, now); !got.Equal(now.Add(asrProxyTunnelTimeout)) {
		t.Fatalf("long caller deadline = %v, want the tunnel timeout cap", got)
	}
	short := now.Add(5 * time.Second)
	shortCtx, cancelShort := context.WithDeadline(context.Background(), short)
	defer cancelShort()
	if got := asrTunnelDeadline(shortCtx, now); !got.Equal(short) {
		t.Fatalf("short caller deadline = %v, want %v", got, short)
	}
}

// newASRSplitRootsProxy starts an HTTPS CONNECT proxy whose certificate and
// the origin certificate come from different self-signed roots, so each TLS leg
// can be trusted or rejected independently.
func newASRSplitRootsProxy(t *testing.T) (*url.URL, *x509.CertPool, *x509.CertPool, *x509.CertPool) {
	t.Helper()
	originCert, originLeaf := asrTestCert(t, []string{"example.com"}, nil)
	proxyCert, proxyLeaf := asrTestCert(t, []string{"proxy.invalid"}, []net.IP{net.ParseIP("127.0.0.1")})
	proxyRoots := x509.NewCertPool()
	proxyRoots.AddCert(proxyLeaf)
	originRoots := x509.NewCertPool()
	originRoots.AddCert(originLeaf)
	merged := x509.NewCertPool()
	merged.AddCert(proxyLeaf)
	merged.AddCert(originLeaf)

	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		serveASROriginTLS(conn, originCert, make(chan asrK1eObservation, 1), asrK1eObservation{})
	}))
	proxy.TLS = &tls.Config{Certificates: []tls.Certificate{proxyCert}}
	proxy.StartTLS()
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	return proxyURL, proxyRoots, originRoots, merged
}

// TestWave4LaneK1eTunnelTLSForcesVerification verifies InsecureSkipVerify is
// never inherited by either tunnel TLS leg: an untrusted outer proxy
// certificate and an untrusted origin certificate both fail, while matching
// RootCAs succeed.
func TestWave4LaneK1eTunnelTLSForcesVerification(t *testing.T) {
	proxyURL, proxyRoots, originRoots, merged := newASRSplitRootsProxy(t)
	oldLookup := asrDownloadLookupIPFn
	t.Cleanup(func() { asrDownloadLookupIPFn = oldLookup })
	asrDownloadLookupIPFn = asrProxyPublicLookup

	doWith := func(t *testing.T, cfg *tls.Config) error {
		t.Helper()
		client := &http.Client{Transport: &http.Transport{
			Proxy:           func(*http.Request) (*url.URL, error) { return proxyURL, nil },
			TLSClientConfig: cfg,
		}}
		clientForURL, cleanup, err := asrDownloadClient(client)
		if err != nil {
			return err
		}
		defer cleanup()
		return doASRDownload(t, clientForURL, "https://example.com/model.tar.bz2")
	}

	t.Run("outer proxy certificate untrusted", func(t *testing.T) {
		if err := doWith(t, &tls.Config{InsecureSkipVerify: true}); err == nil {
			t.Fatal("insecure caller config disabled outer proxy verification")
		}
	})

	t.Run("inner origin certificate untrusted", func(t *testing.T) {
		if err := doWith(t, &tls.Config{InsecureSkipVerify: true, RootCAs: proxyRoots}); err == nil {
			t.Fatal("insecure caller config disabled origin verification")
		}
	})

	t.Run("matching roots succeed", func(t *testing.T) {
		if err := doWith(t, &tls.Config{InsecureSkipVerify: true, RootCAs: merged}); err != nil {
			t.Fatalf("trusted proxy and origin failed: %v", err)
		}
	})

	t.Run("clone forces verification and keeps roots", func(t *testing.T) {
		base := &tls.Config{InsecureSkipVerify: true, RootCAs: originRoots}
		clone := cloneASRTLSConfig(base, "example.com")
		if clone.InsecureSkipVerify {
			t.Fatal("clone inherited InsecureSkipVerify")
		}
		if clone.ServerName != "example.com" {
			t.Fatalf("clone ServerName = %q", clone.ServerName)
		}
		if clone.RootCAs != originRoots {
			t.Fatal("clone dropped the caller's trust roots")
		}
		if base.InsecureSkipVerify != true {
			t.Fatal("clone mutated the caller's TLS config")
		}
	})
}
