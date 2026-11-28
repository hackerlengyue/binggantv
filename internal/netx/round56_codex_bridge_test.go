package netx

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestRound56CodexProxy407ChunkedStallReturns502Promptly(t *testing.T) {
	// Upstream proxy sends 407 with Transfer-Encoding: chunked and stalls without ending the body.
	proxyAddr := round56Upstream(t, func(conn net.Conn) {
		defer conn.Close()
		if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"x\"\r\nTransfer-Encoding: chunked\r\n\r\n")
		// Keep socket open until closed by the bridge.
		buf := make([]byte, 64)
		for {
			if _, err := conn.Read(buf); err != nil {
				return
			}
		}
	})
	b := round56Bridge(t, round56RouteTo(t, "http://"+proxyAddr))
	conn := round56DialProxy(t, b)
	br := bufio.NewReader(conn)
	round56Send(t, conn, "GET http://example.test/live HTTP/1.1", "Host: example.test")
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	head := new(bytes.Buffer)
	if status := readRound56StatusInto(t, br, head); status != "HTTP/1.1 502 Bad Gateway" {
		t.Fatalf("status = %q, want 502 Bad Gateway", status)
	}
	_ = conn.Close()
	round56WaitNoBridgeGoroutines(t, "after stalled 407 chunked response")
}

func TestRound56CodexSocksConnectBoundedWhenRemoteStaysOpen(t *testing.T) {
	round56ShortTimeouts(t, 200*time.Millisecond)
	remoteClosed := make(chan struct{}, 1)
	socksLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks: %v", err)
	}
	t.Cleanup(func() { _ = socksLn.Close() })
	go func() {
		c, err := socksLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		defer func() { remoteClosed <- struct{}{} }()
		var g [2]byte
		if _, err := io.ReadFull(c, g[:]); err != nil {
			return
		}
		m := make([]byte, g[1])
		_, _ = io.ReadFull(c, m)
		_, _ = c.Write([]byte{0x05, 0x00})
		var h [4]byte
		if _, err := io.ReadFull(c, h[:]); err != nil {
			return
		}
		switch h[3] {
		case 0x01:
			var b [6]byte
			_, _ = io.ReadFull(c, b[:])
		case 0x03:
			var l [1]byte
			_, _ = io.ReadFull(c, l[:])
			_, _ = io.ReadFull(c, make([]byte, int(l[0])+2))
		case 0x04:
			var b [18]byte
			_, _ = io.ReadFull(c, b[:])
		}
		_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
		// Drain client EOF but intentionally keep write half open without sending any bytes.
		_, _ = io.Copy(io.Discard, c)
		// Wait until bridge closes the socket when tunnel drain timeout expires.
		time.Sleep(5 * time.Second)
	}()

	host, portStr, _ := net.SplitHostPort(socksLn.Addr().String())
	port := uint16(0)
	for i := 0; i < len(portStr); i++ {
		port = port*10 + uint16(portStr[i]-'0')
	}
	sb := NewSocksBridge(host, port, "", "")
	addr, err := sb.Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sb.Close()
	c, err := net.DialTimeout("tcp", addr[len("http://"):], 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	br := bufio.NewReader(c)
	round56Send(t, c, "CONNECT example.test:443 HTTP/1.1", "Host: example.test:443")
	if resp := round56ReadHead(t, c, br, http.MethodConnect); resp.StatusCode != 200 {
		t.Fatalf("CONNECT = %q", resp.Status)
	}
	_ = c.Close()

	// Bridge must release the upstream socket once proxyBridgeTunnelDrainTimeout elapses.
	deadline := time.Now().Add(2 * time.Second)
	for {
		sb.mu.Lock()
		n := len(sb.conns)
		sb.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("SocksBridge leaked %d active connection(s) after client closed", n)
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = remoteClosed
}

func TestRound56CodexSocksHTTPStalledRequestBodyTimesOutBoundedly(t *testing.T) {
	round56ShortTimeouts(t, 150*time.Millisecond)
	socksLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks: %v", err)
	}
	t.Cleanup(func() { _ = socksLn.Close() })
	go func() {
		c, err := socksLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var g [2]byte
		if _, err := io.ReadFull(c, g[:]); err != nil {
			return
		}
		_, _ = io.ReadFull(c, make([]byte, g[1]))
		_, _ = c.Write([]byte{0x05, 0x00})
		var h [4]byte
		if _, err := io.ReadFull(c, h[:]); err != nil {
			return
		}
		switch h[3] {
		case 0x01:
			_, _ = io.ReadFull(c, make([]byte, 6))
		case 0x03:
			var l [1]byte
			_, _ = io.ReadFull(c, l[:])
			_, _ = io.ReadFull(c, make([]byte, int(l[0])+2))
		case 0x04:
			_, _ = io.ReadFull(c, make([]byte, 18))
		}
		_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
		_, _ = io.Copy(io.Discard, c)
	}()

	host, portStr, _ := net.SplitHostPort(socksLn.Addr().String())
	port := uint16(0)
	for i := 0; i < len(portStr); i++ {
		port = port*10 + uint16(portStr[i]-'0')
	}
	sb := NewSocksBridge(host, port, "", "")
	addr, err := sb.Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sb.Close()

	c, err := net.DialTimeout("tcp", addr[len("http://"):], 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	// Send headers promising 100 bytes of body, write only 4 bytes, then stall.
	_, _ = io.WriteString(c, "POST http://example.test/upload HTTP/1.1\r\nHost: example.test\r\nContent-Length: 100\r\n\r\nhalf")

	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	head := new(bytes.Buffer)
	if status := readRound56StatusInto(t, bufio.NewReader(c), head); status != "HTTP/1.1 502 Bad Gateway" {
		t.Fatalf("stalled SOCKS HTTP POST status = %q, want 502 Bad Gateway", status)
	}
	_ = c.Close()

	deadline := time.Now().Add(2 * time.Second)
	for {
		sb.mu.Lock()
		n := len(sb.conns)
		sb.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("SocksBridge leaked %d active connection(s) after stalled POST", n)
		}
		time.Sleep(15 * time.Millisecond)
	}
}
