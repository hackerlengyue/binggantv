package netx

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDecodeLegacyXGzipEncoding(t *testing.T) {
	var body bytes.Buffer
	writer := gzip.NewWriter(&body)
	_, _ = io.WriteString(writer, "stream content")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{Body: io.NopCloser(&body), Header: http.Header{"Content-Encoding": {"x-GZip"}}}
	if err := DecodeGzipResponse(resp); err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || string(data) != "stream content" || resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("decoded content = %q, %v, headers = %+v", data, err, resp.Header)
	}
}

type temporaryAcceptFailure struct{}

func (temporaryAcceptFailure) Error() string   { return "temporary accept failure" }
func (temporaryAcceptFailure) Temporary() bool { return true }

type failFirstListener struct {
	net.Listener
	failed bool
}

func (l *failFirstListener) Accept() (net.Conn, error) {
	if !l.failed {
		l.failed = true
		return nil, temporaryAcceptFailure{}
	}
	return l.Listener.Accept()
}

func TestLoopbackProxyRetriesTemporaryAccept(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	run := &loopbackProxyRun{ln: &failFirstListener{Listener: ln}, drained: make(chan struct{})}
	b := &loopbackProxy{conns: make(map[net.Conn]struct{})}
	go b.acceptLoop(t.Context(), run, func(_ context.Context, conn net.Conn) {
		_, _ = io.WriteString(conn, "accepted")
	})
	defer func() {
		ln.Close()
		<-run.drained
	}()
	conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if data, err := io.ReadAll(conn); err != nil || string(data) != "accepted" {
		t.Fatalf("after temporary accept failure, read %q: %v", data, err)
	}
}

func TestSocksBridgeForwardsAbsoluteHTTPSUsingTLS(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.RequestURI != "/audio?q=test" {
			t.Errorf("origin TLS = %t, request URI = %q", r.TLS != nil, r.RequestURI)
		}
		fmt.Fprint(w, "secure audio")
	}))
	defer origin.Close()
	socksAddr := startFakeSOCKS5Server(t, "", "")
	host, port, _ := net.SplitHostPort(socksAddr)
	p, _ := strconv.ParseUint(port, 10, 16)
	bridge := NewSocksBridge(host, uint16(p), "", "")
	if _, err := bridge.Start(); err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	previous := proxyBridgeDefaultTLSRootCAs
	defer func() { proxyBridgeDefaultTLSRootCAs = previous }()
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	proxyBridgeDefaultTLSRootCAs = roots
	originHost := strings.TrimPrefix(origin.URL, "https://")
	conn, err := net.DialTimeout("tcp", bridge.LocalAddr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := fmt.Fprintf(conn, "GET %s/audio?q=test HTTP/1.1\r\nHost: %s\r\n\r\n", origin.URL, originHost); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "secure audio" {
		t.Fatalf("proxy response = %d %q, %v", resp.StatusCode, body, err)
	}
}

func TestUASessionKeepsActiveAndOverflowExpressionsStable(t *testing.T) {
	session := NewUASession()
	const active = "Player-RANDOM(32)"
	want := session.Resolve(active)
	for i := range maxUASessionResolved {
		session.Resolve(fmt.Sprintf("Player%d-RANDOM(8)", i))
	}
	if _, present := session.resolved[active]; !present || session.Resolve(active) != want {
		t.Fatalf("active UA was evicted or changed after reaching capacity")
	}
	const overflow = "Alternate-RANDOM(32)"
	value := session.Resolve(overflow)
	if len(session.resolved) != maxUASessionResolved || session.Resolve(overflow) != value {
		t.Fatalf("overflow UA was unstable or cache exceeded its bound")
	}
}
