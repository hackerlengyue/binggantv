package scan

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

func TestRound13ScanProbeFailsClosedOnInvalidProxyWithoutCredentials(t *testing.T) {
	ffprobe, err := locateFFprobe("")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL + "/live.ts")
	for _, badProxy := range []string{"://bad-proxy", "socks5://127.0.0.1", "ftp://127.0.0.1:21"} {
		_, err := probeMediaWithProxy(context.Background(), ffprobe, u, "ScanUA", nil, badProxy, false)
		if err == nil {
			t.Fatalf("probeMediaWithProxy accepted invalid proxy %q without credentials", badProxy)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits on invalid proxy, got %d", hits.Load())
	}
}
