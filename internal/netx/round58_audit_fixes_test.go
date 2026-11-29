package netx

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// round58SocksStub starts a minimal one-shot SOCKS5 server. After a successful CONNECT it
// calls handle with the tunneled connection, so the handler can act as the origin server.
func round58SocksStub(t *testing.T, handle func(conn net.Conn)) (host string, port uint16) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen SOCKS stub: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		var greeting [2]byte
		if _, err := io.ReadFull(c, greeting[:]); err != nil || greeting[0] != 0x05 {
			return
		}
		if _, err := io.ReadFull(c, make([]byte, greeting[1])); err != nil {
			return
		}
		if _, err := c.Write([]byte{0x05, 0x00}); err != nil {
			return
		}
		var hdr [4]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil || hdr[1] != 0x01 {
			return
		}
		switch hdr[3] {
		case 0x01:
			if _, err := io.ReadFull(c, make([]byte, 4+2)); err != nil {
				return
			}
		case 0x04:
			if _, err := io.ReadFull(c, make([]byte, 16+2)); err != nil {
				return
			}
		case 0x03:
			var l [1]byte
			if _, err := io.ReadFull(c, l[:]); err != nil {
				return
			}
			if _, err := io.ReadFull(c, make([]byte, int(l[0])+2)); err != nil {
				return
			}
		default:
			return
		}
		if _, err := c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0}); err != nil {
			return
		}
		_ = c.SetDeadline(time.Time{})
		handle(c)
	}()

	h, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split stub address: %v", err)
	}
	p, err := net.LookupPort("tcp", portStr)
	if err != nil {
		t.Fatalf("parse stub port %q: %v", portStr, err)
	}
	return h, uint16(p)
}

func round58DialBridge(t *testing.T, sb *SocksBridge) (net.Conn, *bufio.Reader) {
	t.Helper()
	addr, err := sb.Start()
	if err != nil {
		t.Fatalf("SocksBridge.Start: %v", err)
	}
	t.Cleanup(func() { _ = sb.Close() })
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(addr, "http://"), 2*time.Second)
	if err != nil {
		t.Fatalf("dial SocksBridge: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, bufio.NewReader(conn)
}

// TestRound58SocksBridgeAnswersExpect100Continue verifies a client that waits for
// "100 Continue" before sending its body is unblocked locally, and the expectation is
// stripped before the request reaches the upstream origin.
func TestRound58SocksBridgeAnswersExpect100Continue(t *testing.T) {
	type upstreamSeen struct {
		expect string
		body   string
	}
	seen := make(chan upstreamSeen, 1)
	host, port := round58SocksStub(t, func(conn net.Conn) {
		br := bufio.NewReader(conn)
		req, err := http.ReadRequest(br)
		if err != nil {
			seen <- upstreamSeen{expect: "READ-ERROR: " + err.Error()}
			return
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			seen <- upstreamSeen{expect: "BODY-ERROR: " + err.Error()}
			return
		}
		seen <- upstreamSeen{expect: req.Header.Get("Expect"), body: string(body)}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
	})

	sb := NewSocksBridge(host, port, "", "")
	conn, br := round58DialBridge(t, sb)
	round56Send(t, conn, "POST http://origin.test/upload HTTP/1.1",
		"Host: origin.test", "Content-Length: 5", "Expect: 100-continue")

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("client waiting for 100 Continue was not answered: %v", err)
	}
	if status != "HTTP/1.1 100 Continue\r\n" {
		t.Fatalf("interim status = %q, want %q", status, "HTTP/1.1 100 Continue\r\n")
	}
	if blank, err := br.ReadString('\n'); err != nil || blank != "\r\n" {
		t.Fatalf("interim response terminator = %q, err = %v", blank, err)
	}

	// The client now releases its body, which the bridge must forward upstream.
	if _, err := io.WriteString(conn, "hello"); err != nil {
		t.Fatalf("write request body: %v", err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(round56Wait))
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("read final response through the bridge: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("final status = %q, want 200 OK", resp.Status)
	}
	if body, err := io.ReadAll(resp.Body); err != nil || string(body) != "ok" {
		t.Fatalf("final body = %q, err = %v, want %q", body, err, "ok")
	}

	select {
	case got := <-seen:
		if got.expect != "" {
			t.Fatalf("upstream saw Expect = %q, want it stripped by the bridge", got.expect)
		}
		if got.body != "hello" {
			t.Fatalf("upstream body = %q, want %q", got.body, "hello")
		}
	case <-time.After(round56Wait):
		t.Fatal("upstream never received the forwarded request")
	}
}

// TestRound58SocksBridgeExpectWithoutBodySkipsInterim proves the interim response is only
// fabricated when a body is actually present.
func TestRound58SocksBridgeExpectWithoutBodySkipsInterim(t *testing.T) {
	seen := make(chan string, 1)
	host, port := round58SocksStub(t, func(conn net.Conn) {
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			seen <- "READ-ERROR: " + err.Error()
			return
		}
		seen <- req.Header.Get("Expect")
		_, _ = io.WriteString(conn, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
	})

	sb := NewSocksBridge(host, port, "", "")
	conn, br := round58DialBridge(t, sb)
	round56Send(t, conn, "GET http://origin.test/ping HTTP/1.1",
		"Host: origin.test", "Expect: 100-continue")

	_ = conn.SetReadDeadline(time.Now().Add(round56Wait))
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %q, want 204 No Content (no interim 100 without a body)", resp.Status)
	}
	select {
	case got := <-seen:
		if got != "" {
			t.Fatalf("upstream saw Expect = %q, want it stripped", got)
		}
	case <-time.After(round56Wait):
		t.Fatal("upstream never received the forwarded request")
	}
}

// TestRound58ProxyConnectivityBoundsMaliciousStatusLine ensures a proxy that streams an
// unterminated response line cannot force unbounded buffering: only the first 8 KiB are
// read, then the probe fails promptly instead of hanging or growing without limit.
func TestRound58ProxyConnectivityBoundsMaliciousStatusLine(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake proxy: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Never send a newline: an unbounded bufio.ReadString would keep allocating.
		_, _ = conn.Write(bytes.Repeat([]byte("A"), 16<<10))
		_, _ = io.Copy(io.Discard, conn)
	}()

	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split fake proxy address: %v", err)
	}
	port, err := net.LookupPort("tcp", portStr)
	if err != nil {
		t.Fatalf("parse fake proxy port %q: %v", portStr, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, probeErr := TestProxyConnectivity(ctx, "HTTP", host, port, "", "", "example.test:443")
	elapsed := time.Since(start)
	if probeErr == nil {
		t.Fatal("expected an error for an unterminated oversized status line")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("probe took %v, want a prompt rejection once the 8 KiB cap was reached", elapsed)
	}
}

// TestRound58UASessionResolvedCacheBounded feeds far more distinct expressions than the cap
// and checks the cache never grows past it while resolution keeps working.
func TestRound58UASessionResolvedCacheBounded(t *testing.T) {
	sess := NewUASession()
	const extra = 50
	for i := 0; i < maxUASessionResolved+extra; i++ {
		expr := fmt.Sprintf("Kankan/(A|B)[a-f]{4}-%d", i)
		got := sess.Resolve(expr)
		if got == "" || got == expr {
			t.Fatalf("Resolve(%q) = %q, want a non-empty evaluated value", expr, got)
		}
		sess.mu.Lock()
		size := len(sess.resolved)
		sess.mu.Unlock()
		if size > maxUASessionResolved {
			t.Fatalf("resolved cache grew to %d entries after %d expressions, want <= %d",
				size, i+1, maxUASessionResolved)
		}
	}
	// Eviction must not break later resolutions.
	if got := sess.Resolve("Kankan/(A|B)[a-f]{4}-0"); got == "" {
		t.Fatal("resolving after a cache reset returned an empty UA")
	}
}

// TestRound58UASessionConcurrentResolve exercises the capped cache from several goroutines
// so the reset path is race-free under -race.
func TestRound58UASessionConcurrentResolve(t *testing.T) {
	sess := NewUASession()
	done := make(chan struct{})
	for g := 0; g < 8; g++ {
		go func(g int) {
			defer func() { done <- struct{}{} }()
			for i := 0; i < 400; i++ {
				expr := fmt.Sprintf("(A|B)[a-z]{2}-%d-%d", g, i)
				if got := sess.Resolve(expr); got == "" || got == expr {
					t.Errorf("Resolve(%q) = %q", expr, got)
					return
				}
			}
		}(g)
	}
	for g := 0; g < 8; g++ {
		<-done
	}
	sess.mu.Lock()
	size := len(sess.resolved)
	sess.mu.Unlock()
	if size > maxUASessionResolved {
		t.Fatalf("resolved cache grew to %d entries, want <= %d", size, maxUASessionResolved)
	}
}

// TestRound58UAKeywordProbeAllocationFree pins the allocation-free keyword scan: probing a
// long literal must not copy the remaining runes into a string per character.
func TestRound58UAKeywordProbeAllocationFree(t *testing.T) {
	p := &uaParser{runes: []rune(strings.Repeat("z", 4096))}
	allocs := testing.AllocsPerRun(100, func() {
		if node, ok, err := p.tryParseKeyword(); ok || err != nil || node != nil {
			panic("tryParseKeyword matched a non-keyword")
		}
	})
	if allocs != 0 {
		t.Fatalf("tryParseKeyword allocated %v times per probe, want 0", allocs)
	}
}

// TestRound58UAKeywordMatchingBehavior keeps the rewritten in-place matching semantically
// identical to the previous string-prefix implementation.
func TestRound58UAKeywordMatchingBehavior(t *testing.T) {
	t.Run("standalone RANDOM", func(t *testing.T) {
		p := &uaParser{runes: []rune("RANDOM")}
		node, ok, err := p.tryParseKeyword()
		if err != nil || !ok {
			t.Fatalf("tryParseKeyword = (%v, %v, %v), want a match", node, ok, err)
		}
		if rn, isRandom := node.(randomTokenNode); !isRandom || rn.length != 8 {
			t.Fatalf("node = %#v, want randomTokenNode{length: 8}", node)
		}
		if p.pos != len(p.runes) {
			t.Fatalf("pos = %d, want %d", p.pos, len(p.runes))
		}
	})
	t.Run("RANDOM with length", func(t *testing.T) {
		p := &uaParser{runes: []rune("RANDOM(4)")}
		node, ok, err := p.tryParseKeyword()
		if err != nil || !ok {
			t.Fatalf("tryParseKeyword = (%v, %v, %v), want a match", node, ok, err)
		}
		if rn, isRandom := node.(randomTokenNode); !isRandom || rn.length != 4 {
			t.Fatalf("node = %#v, want randomTokenNode{length: 4}", node)
		}
	})
	t.Run("RANDOM inside a word is literal", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			p    *uaParser
		}{
			{"preceded by a letter", &uaParser{runes: []rune("XRANDOM"), pos: 1}},
			{"followed by a letter", &uaParser{runes: []rune("RANDOMX")}},
		} {
			node, ok, err := tc.p.tryParseKeyword()
			if ok || err != nil || node != nil {
				t.Fatalf("%s: tryParseKeyword = (%v, %v, %v), want no match", tc.name, node, ok, err)
			}
		}
		if got, err := EvaluateUAExpr("RANDOMIZED", nil, DefaultMaxUAOutputLen); err != nil || got != "RANDOMIZED" {
			t.Fatalf("EvaluateUAExpr(RANDOMIZED) = %q, %v, want literal passthrough", got, err)
		}
	})
	t.Run("SHUFFLE", func(t *testing.T) {
		p := &uaParser{runes: []rune("SHUFFLE(ab)")}
		node, ok, err := p.tryParseKeyword()
		if err != nil || !ok {
			t.Fatalf("tryParseKeyword = (%v, %v, %v), want a match", node, ok, err)
		}
		if _, isShuffle := node.(shuffleNode); !isShuffle {
			t.Fatalf("node = %#v, want shuffleNode", node)
		}
		if p.pos != len(p.runes) {
			t.Fatalf("pos = %d, want %d", p.pos, len(p.runes))
		}
	})
	t.Run("unterminated RANDOM", func(t *testing.T) {
		p := &uaParser{runes: []rune("RANDOM(4")}
		_, ok, err := p.tryParseKeyword()
		if !ok || err == nil {
			t.Fatalf("tryParseKeyword = (ok=%v, err=%v), want a syntax error", ok, err)
		}
	})
}
