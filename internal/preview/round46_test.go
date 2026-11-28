package preview

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"kankan/internal/scan"
)

func TestRound46LatencyAndScannerRejectXMLPrefixedXHTML(t *testing.T) {
	const xmlStart = `<?xml version="1.0" encoding="UTF-8"`
	const xhtml = `<html xmlns="http://www.w3.org/1999/xhtml"><body>demo-a</body></html>`
	for _, tc := range []struct {
		name   string
		chunks []string
	}{
		{"single chunk XHTML", []string{xmlStart + "?>" + xhtml}},
		{"single chunk doctype", []string{xmlStart + "?><!DOCTYPE html>" + xhtml}},
		{"trickled XHTML", []string{xmlStart, "?", ">", xhtml}},
		{"trickled doctype", []string{xmlStart, "?>", "<!DOC", "TYPE html>" + xhtml}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				for index, chunk := range tc.chunks {
					if _, err := io.WriteString(w, chunk); err != nil {
						return
					}
					w.(http.Flusher).Flush()
					if index+1 < len(tc.chunks) {
						select {
						case <-r.Context().Done():
							return
						case <-time.After(10 * time.Millisecond):
						}
					}
				}
			}))
			t.Cleanup(origin.Close)
			const deadline = 2 * time.Second
			ctx, cancel := context.WithTimeout(t.Context(), deadline)
			defer cancel()
			if got := ProbeStreamLatency(ctx, origin.Client(), origin.URL, "", nil); got.Reachable || got.DelayMs <= 0 {
				t.Fatalf("direct latency = %+v, want unreachable with HTTP response timing", got)
			}

			manager := NewManager(t.TempDir(), "", 1, deadline)
			t.Cleanup(manager.CancelAll)
			callback := make(chan LatencyEntry, 1)
			manager.RequestLatency(t.Context(), origin.Client(), "demo-a", origin.URL, "", nil, func(entry LatencyEntry) {
				callback <- entry
			})
			select {
			case got := <-callback:
				if got.Reachable || got.DelayMs <= 0 {
					t.Fatalf("latency badge = %+v, want unreachable with HTTP response timing", got)
				}
			case <-time.After(deadline):
				t.Fatal("missing latency badge callback")
			}

			ctx, cancelScan := context.WithTimeout(t.Context(), deadline)
			defer cancelScan()
			if meta, err := scan.HTTPProbe(ctx, origin.Client(), origin.URL, "", nil); meta.StatusCode != http.StatusOK || err == nil {
				t.Fatalf("scanner = %+v, %v, want rejection of an HTTP 200 response", meta, err)
			}
		})
	}
}
