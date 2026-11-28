package scan

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestRound24RunKeepsClassifiedFailuresOnCancel(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		readAborts bool
		wantError  string
	}{
		{name: "status", status: http.StatusNotFound, wantError: "status 404"},
		{name: "non-media", status: http.StatusOK, wantError: "does not look like playable media"},
		{name: "aborted body read", status: http.StatusOK, readAborts: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cfg := scanConfig("http://demo-a.test/(1-2).ts")
			cfg.Concurrency = 1
			cfg.Client = &http.Client{Transport: round24ProbeTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.status, Header: make(http.Header),
					Body: &round24ProbeResponse{Reader: strings.NewReader("<html>demo-b</html>"), ctx: r.Context(), cancel: cancel, readAborts: tc.readAborts},
				}, nil
			})}

			var final Progress
			results, phase, err := Run(ctx, cfg, func(p Progress) { final = p })
			if err != nil || phase != PhaseCancelled || final.Total != 2 || final.Found != 0 {
				t.Fatalf("cancelled scan returned %s, %+v, %v", phase, final, err)
			}
			if tc.readAborts {
				if len(results) != 0 || final.Completed != 0 {
					t.Fatalf("aborted probe counted as a completed failure: %+v", results)
				}
				return
			}
			if len(results) != 1 || final.Completed != 1 || results[0].Reachable ||
				results[0].Meta.StatusCode != tc.status || !strings.Contains(results[0].Error, tc.wantError) {
				t.Fatalf("completed failure missing from %+v, results %+v", final, results)
			}
		})
	}
}

type round24ProbeTransport func(*http.Request) (*http.Response, error)

func (f round24ProbeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type round24ProbeResponse struct {
	io.Reader
	ctx        context.Context
	cancel     context.CancelFunc
	readAborts bool
}

func (b *round24ProbeResponse) Read(p []byte) (int, error) {
	if b.readAborts {
		b.cancel()
		return 0, b.ctx.Err()
	}
	return b.Reader.Read(p)
}

func (b *round24ProbeResponse) Close() error {
	b.cancel()
	return nil
}
