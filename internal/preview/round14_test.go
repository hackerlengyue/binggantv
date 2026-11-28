package preview

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound14LatencyEntryCannotSurviveClearCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	mgr := NewManager(t.TempDir(), "", 1, 3*time.Second)

	clearEntered := make(chan struct{})
	releaseClear := make(chan struct{})
	mgr.testAfterClearGen = func() {
		close(clearEntered)
		<-releaseClear
	}

	clearDone := make(chan error, 1)
	go func() {
		clearDone <- mgr.ClearCache()
	}()

	<-clearEntered
	// Complete a latency probe AFTER ClearCache's first gen++ and BEFORE ClearCache returns.
	probeDone := make(chan struct{})
	mgr.RequestLatency(context.Background(), srv.Client(), "lat-race", srv.URL+"/live.ts", "", nil, func(_ LatencyEntry) {
		close(probeDone)
	})
	select {
	case <-probeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for mid-clear latency probe")
	}

	close(releaseClear)
	if err := <-clearDone; err != nil {
		t.Fatalf("ClearCache: %v", err)
	}

	if entry, ok := mgr.GetLatency("lat-race"); ok {
		t.Fatalf("latency entry %+v survived ClearCache", entry)
	}
}

func TestRound14RTSPLatencyProbeUsesConfiguredProxyInsteadOfDirectDial(t *testing.T) {
	// Start a local TCP listener representing an RTSP host; verify direct TCP is NEVER hit when a proxy is configured.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	var directAccepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			directAccepted.Add(1)
			_ = c.Close()
		}
	}()

	// Point client's explicit proxy to an unreachable closed port so if proxy is honored, probe returns Reachable=false
	// and directAccepted stays 0!
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("closed listen: %v", err)
	}
	deadProxyAddr := closedLn.Addr().String()
	_ = closedLn.Close()

	pu, _ := url.Parse("http://" + deadProxyAddr)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(pu)},
		Timeout:   2 * time.Second,
	}

	entry := ProbeStreamLatency(context.Background(), client, "rtsp://"+ln.Addr().String()+"/live", "", nil)
	if entry.Reachable {
		t.Fatal("expected RTSP latency probe through dead proxy to fail closed, got Reachable=true")
	}
	if directAccepted.Load() != 0 {
		t.Fatalf("RTSP latency probe bypassed explicit proxy and dialed directly (%d hits)", directAccepted.Load())
	}
}
