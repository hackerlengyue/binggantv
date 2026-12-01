package dlna

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestMonitorBackoffRetiresOnlyDisconnectedRenderers(t *testing.T) {
	for _, unreachable := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls atomic.Int32
			transport := round58aRoundTripper(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				if unreachable {
					return nil, io.EOF
				}
				return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("unsupported"))}, nil
			})
			var closed, notified atomic.Bool
			s := &castSession{requestID: 1, device: Device{AVTransportURL: "http://127.0.0.1/control"}, commandsCtx: ctx, stopRelay: func() { closed.Store(true) }}
			c := Controller{client: Client{HTTPClient: &http.Client{Transport: transport}}, castRequestID: 1, active: s, cancelCommands: cancel, onExternalStop: func(uint64) { notified.Store(true) }}
			c.startMonitorLocked()
			retired := func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.active == nil }
			time.Sleep(time.Minute)
			synctest.Wait()
			if retired() || closed.Load() || notified.Load() || calls.Load() > 6 {
				t.Fatalf("grace period: calls=%d, closed=%v, notified=%v", calls.Load(), closed.Load(), notified.Load())
			}
			time.Sleep(2 * time.Minute)
			synctest.Wait()
			if closed.Load() != unreachable || notified.Load() != unreachable || retired() != unreachable {
				t.Fatalf("unreachable=%v, closed=%v, notified=%v", unreachable, closed.Load(), notified.Load())
			}
		})
	}
}
