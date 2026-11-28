package preview

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestRound15HTTPSProxyLatencyDoesNotSendCredentialsOverPlaintext(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	firstBytes := make(chan []byte, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 512)
		n, _ := conn.Read(buf)
		firstBytes <- buf[:n]
	}()

	pu, _ := url.Parse("https://proxyuser:secretpass@" + ln.Addr().String())
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(pu),
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = ProbeStreamLatency(ctx, client, "rtsp://media.example.com:554/live", "TestUA", nil)

	select {
	case got := <-firstBytes:
		if bytes.Contains(got, []byte("Proxy-Authorization")) || bytes.Contains(got, []byte("CONNECT")) {
			t.Fatalf("HTTPS proxy credentials/CONNECT sent over plaintext TCP: %q", string(got))
		}
		if len(got) < 2 || got[0] != 0x16 || got[1] != 0x03 {
			t.Fatalf("expected TLS ClientHello (0x16 0x03) to HTTPS proxy, got %x", got[:min(len(got), 8)])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for HTTPS proxy connection")
	}
}

func TestRound15MemoryOnlyClearCacheEvictsRacedLatency(t *testing.T) {
	mgr := NewManager("", "", 1, 2*time.Second)
	mgr.mu.Lock()
	mgr.latencies["k1"] = LatencyEntry{DelayMs: 42, Reachable: true, ProbedAt: time.Now()}
	mgr.testAfterClearGen = func() {
		mgr.mu.Lock()
		mgr.latencies["raced"] = LatencyEntry{DelayMs: 18, Reachable: true, ProbedAt: time.Now()}
		mgr.mu.Unlock()
	}
	mgr.mu.Unlock()

	if err := mgr.ClearCache(); err != nil {
		t.Fatalf("ClearCache: %v", err)
	}
	if _, ok := mgr.GetLatency("k1"); ok {
		t.Fatal("expected k1 latency entry to be evicted")
	}
	if _, ok := mgr.GetLatency("raced"); ok {
		t.Fatal("expected raced latency entry in memory-only manager to be evicted before ClearCache returned")
	}
}
