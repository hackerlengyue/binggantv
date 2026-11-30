package scan

// RedTeam-22 (P2): a scan probe launched at a public origin must not be pivoted onto an
// internal destination. Before this guard, HTTPProbe followed a 302 from the scanned host
// to http://127.0.0.1:<port>/ or http://169.254.169.254/latest/meta-data/ and reported the
// internal service's response back to the scan, turning channel scanning into an SSRF
// primitive. A *user-scanned* loopback/LAN URL keeps working unchanged.

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/source"
)

type secProbeTransport func(*http.Request) (*http.Response, error)

func (f secProbeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// secMediaBody is a minimal FLV header: checkHTTPMedia recognizes it as playable media, so
// each probe below reaches the point under test instead of failing on content sniffing.
func secMediaBody() string { return "FLV\x01\x00" + strings.Repeat("\x00", 16) }

// secRedirectingTransport answers the public origin with a 302 to target and anything else
// with playable media, so a probe that follows the hop would succeed.
func secRedirectingTransport(target string, followed *atomic.Bool) *http.Client {
	return &http.Client{Transport: secProbeTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() != "127.0.0.1" && r.URL.Hostname() != "169.254.169.254" {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{target}},
				Body:       io.NopCloser(strings.NewReader(secMediaBody())),
				Request:    r,
			}, nil
		}
		followed.Store(true)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"video/x-flv"}},
			Body:       io.NopCloser(strings.NewReader(secMediaBody())),
			Request:    r,
		}, nil
	})}
}

func secProbe(t *testing.T, client *http.Client, rawURL string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := HTTPProbe(ctx, client, rawURL, "", nil)
	return err
}

// TestSecHardeningProbeRefusesRedirectToRestrictedDestination pins the fix: a public
// origin's 302 towards loopback / cloud metadata is refused with the probe's own error, and
// the restricted hop is never dialled.
func TestSecHardeningProbeRefusesRedirectToRestrictedDestination(t *testing.T) {
	// The restricted listener stands in for the loopback service the probe must not reach.
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/x-flv")
		_, _ = w.Write([]byte(secMediaBody()))
	}))
	defer internal.Close()

	for _, target := range []string{
		internal.URL + "/live.m3u8",
		"http://169.254.169.254/latest/meta-data/iam/security-credentials/",
		"http://[::1]/live.m3u8",
		"http://10.0.0.1/live.m3u8",
		"http://metadata.google.internal/live.m3u8",
		"http://[64:ff9b::7f00:1]/live.m3u8",
		"http://[2002:7f00:1::]/live.m3u8",
	} {
		t.Run(target, func(t *testing.T) {
			var followed atomic.Bool
			err := secProbe(t, secRedirectingTransport(target, &followed), "https://scan.public.example/live.m3u8")
			if err == nil {
				t.Fatalf("public probe followed a redirect to %s and reported playable media", target)
			}
			if !errors.Is(err, errProbeRestrictedRedirect) {
				t.Fatalf("probe error = %v, want errProbeRestrictedRedirect", err)
			}
			var probeErr *ProbeError
			if !errors.As(err, &probeErr) {
				t.Fatalf("probe error %v is not a *ProbeError", err)
			}
			if followed.Load() {
				t.Fatalf("the probe dialled the restricted destination %s", target)
			}
			if meta := probeErr.StatusCode; meta != 0 {
				t.Fatalf("refused redirect reported a status code %d", meta)
			}
		})
	}
}

// TestSecHardeningProbeStillFollowsPublicRedirects keeps the guard narrow: a public origin
// may still redirect to another public origin.
func TestSecHardeningProbeStillFollowsPublicRedirects(t *testing.T) {
	var hops atomic.Int32
	client := &http.Client{Transport: secProbeTransport(func(r *http.Request) (*http.Response, error) {
		hops.Add(1)
		if r.URL.Hostname() == "scan.public.example" {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://media.public.example/live.m3u8"}},
				Body:       io.NopCloser(strings.NewReader(secMediaBody())),
				Request:    r,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"video/x-flv"}},
			Body:       io.NopCloser(strings.NewReader(secMediaBody())),
			Request:    r,
		}, nil
	})}
	meta, err := HTTPProbe(t.Context(), client, "https://scan.public.example/live.m3u8", "", nil)
	if err != nil {
		t.Fatalf("public->public redirect err = %v", err)
	}
	if meta.StatusCode != http.StatusOK || hops.Load() != 2 {
		t.Fatalf("public->public redirect: status = %d, hops = %d, want 200 and 2", meta.StatusCode, hops.Load())
	}
}

// TestSecHardeningProbeKeepsLoopbackOrigins proves the fix is scoped to public origins:
// a user who scans their own loopback service keeps the previous behaviour, including a
// redirect to another loopback port.
func TestSecHardeningProbeKeepsLoopbackOrigins(t *testing.T) {
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/x-flv")
		_, _ = w.Write([]byte(secMediaBody()))
	}))
	defer internal.Close()

	var followed atomic.Bool
	origin := &http.Client{Transport: secProbeTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/hop" {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{internal.URL + "/live.m3u8"}},
				Body:       io.NopCloser(strings.NewReader(secMediaBody())),
				Request:    r,
			}, nil
		}
		followed.Store(true)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"video/x-flv"}},
			Body:       io.NopCloser(strings.NewReader(secMediaBody())),
			Request:    r,
		}, nil
	})}
	if _, err := HTTPProbe(t.Context(), origin, "http://127.0.0.1:9/hop", "", nil); err != nil {
		t.Fatalf("loopback-origin probe err = %v, want success", err)
	}
	if !followed.Load() {
		t.Fatal("loopback origin lost its redirect hop")
	}
}

// TestSecHardeningProbeClientInstallsDialGuard pins the post-DNS half of the fix: the
// probe client for a public origin is wrapped in the restricted-dial guard, whose dialer
// refuses a loopback / RFC1918 / cloud-metadata DNS answer before connecting (that dialer
// itself is pinned by internal/source's proxy SSRF tests). A restricted origin is left
// unguarded, and the caller's transport is never mutated.
func TestSecHardeningProbeClientInstallsDialGuard(t *testing.T) {
	const marker = "unused-dialer"
	dial := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New(marker) }
	caller := &http.Transport{DialContext: dial}
	base := &http.Client{Transport: caller}

	guarded := probeClient(base, false)
	if _, ok := guarded.Transport.(interface{ Unwrap() http.RoundTripper }); !ok {
		t.Fatalf("public-origin probe client transport = %T, want the restricted-dial guard", guarded.Transport)
	}
	if unguarded := probeClient(base, true); unguarded.Transport == guarded.Transport {
		t.Fatal("restricted-origin probe client was dial-guarded too")
	}
	if _, ok := probeClient(base, true).Transport.(interface{ Unwrap() http.RoundTripper }); ok {
		t.Fatal("restricted-origin probe client must keep a plain transport")
	}
	// The caller's own transport keeps its dialer: the guard clones, never mutates.
	if _, err := caller.DialContext(context.Background(), "tcp", "127.0.0.1:9"); err == nil || err.Error() != marker {
		t.Fatalf("caller dialer replaced: %v", err)
	}
}

// TestSecHardeningPublicProbeGuardLeavesCustomTransportAlone records why the guard is a
// no-op for custom RoundTrippers: there is no dialer to guard, and existing scan tests rely
// on fake transports answering for public names.
func TestSecHardeningPublicProbeGuardLeavesCustomTransportAlone(t *testing.T) {
	client := &http.Client{Transport: secProbeTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"video/x-flv"}},
			Body:       io.NopCloser(strings.NewReader(secMediaBody())),
			Request:    r,
		}, nil
	})}
	if source.WithRestrictedDialGuard(client) != client {
		t.Fatal("WithRestrictedDialGuard should return a custom-transport client unchanged")
	}
	if _, err := HTTPProbe(t.Context(), client, "https://scan.public.example/live.m3u8", "", nil); err != nil {
		t.Fatalf("custom transport for a public origin err = %v", err)
	}
}
