package scan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// round59Transport routes HTTP probes through a function instead of the network.
type round59Transport func(*http.Request) (*http.Response, error)

func (f round59Transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestRound59ConfigurationErrorDomains covers APTV Ch. 5.9.3 & 14.2: every
// pre-flight scan failure is a typed ConfigurationError with the documented
// reason, and template/candidate failures carry the localized "备扫链接格式有误".
func TestRound59ConfigurationErrorDomains(t *testing.T) {
	base := scanConfig("http://example.test/(1-2)")
	tests := []struct {
		name   string
		edit   func(*Config)
		reason ConfigurationErrorReason
		want   string
	}{
		{"empty template", func(c *Config) { c.Template = "   " }, ConfigurationReasonEmptyTemplate, scanTemplateErrorMessage},
		{"invalid template", func(c *Config) { c.Template = "http://example.test/no-range" }, ConfigurationReasonInvalidTemplate, scanTemplateErrorMessage},
		{"too many candidates", func(c *Config) { c.MaxCandidates = 1 }, ConfigurationReasonTooManyCandidates, scanTemplateErrorMessage},
		{"invalid candidate URL", func(c *Config) { c.Template = "stream/(1-2)" }, ConfigurationReasonInvalidURL, scanTemplateErrorMessage},
		{"invalid user agent", func(c *Config) { c.UserAgent = "App/[]" }, ConfigurationReasonInvalidUserAgent, "invalid scan user agent"},
		{"invalid proxy", func(c *Config) { c.ProxyURL = "://bad-proxy" }, ConfigurationReasonInvalidProxy, "invalid scan proxy"},
		{"invalid concurrency", func(c *Config) { c.Concurrency = 0 }, ConfigurationReasonInvalidConcurrency, "concurrency"},
		{"invalid timeout", func(c *Config) { c.Timeout = 500 * time.Millisecond }, ConfigurationReasonInvalidTimeout, "timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base
			tt.edit(&cfg)
			progressCalls := 0
			results, phase, err := Run(t.Context(), cfg, func(Progress) { progressCalls++ })
			if err == nil {
				t.Fatal("invalid configuration returned a nil error")
			}
			var configErr *ConfigurationError
			if !errors.As(err, &configErr) {
				t.Fatalf("error = %v (%T), want *ConfigurationError", err, err)
			}
			if configErr.Reason != tt.reason {
				t.Fatalf("reason = %q, want %q", configErr.Reason, tt.reason)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %q does not contain %q", err, tt.want)
			}
			if phase != PhaseIdle || len(results) != 0 || progressCalls != 0 {
				t.Fatalf("invalid run = phase %s, %d results, %d progress calls", phase, len(results), progressCalls)
			}
		})
	}

	// The template expander error must stay reachable through the typed wrapper.
	cfg := base
	cfg.Template = "http://example.test/no-range"
	_, _, err := Run(t.Context(), cfg, nil)
	var expansionErr *ExpansionError
	if !errors.As(err, &expansionErr) || expansionErr.Kind != ExpansionMissingRange {
		t.Fatalf("configuration error lost the ExpansionError cause: %v", err)
	}

	// A valid literal browser UA (with parentheses) must not be rejected.
	cfg = base
	cfg.UserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) KankanScan/[0-9]{2}"
	cfg.Client = &http.Client{Transport: round59Transport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/vnd.apple.mpegurl"}},
			Body:       io.NopCloser(strings.NewReader("#EXTM3U\n#EXTINF:-1,Live\nhttp://live.example/1.ts\n")),
			Request:    r,
		}, nil
	})}
	if _, phase, err := Run(t.Context(), cfg, nil); err != nil || phase == PhaseIdle {
		t.Fatalf("valid UA expression was rejected: %v (phase %s)", err, phase)
	}
}

func round59RunProbe(t *testing.T, client *http.Client, rawURL string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := HTTPProbe(ctx, client, rawURL, "", nil)
	return err
}

// TestRound59ProbeErrorDomains covers APTV Ch. 5.9.3 & 14.2: HTTP probe failures
// are typed ProbeErrors with the documented reason.
func TestRound59ProbeErrorDomains(t *testing.T) {
	assertProbeReason := func(t *testing.T, err error, want ProbeErrorReason) *ProbeError {
		t.Helper()
		var probeErr *ProbeError
		if !errors.As(err, &probeErr) {
			t.Fatalf("error = %v (%T), want *ProbeError", err, err)
		}
		if probeErr.Reason != want {
			t.Fatalf("reason = %q, want %q (error %v)", probeErr.Reason, want, err)
		}
		return probeErr
	}

	t.Run("httpStatus", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer server.Close()
		probeErr := assertProbeReason(t, round59RunProbe(t, server.Client(), server.URL), ProbeReasonHTTPStatus)
		if probeErr.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("StatusCode = %d, want %d", probeErr.StatusCode, http.StatusServiceUnavailable)
		}
	})

	t.Run("requestFailed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<!DOCTYPE html><html><body>access denied</body></html>")
		}))
		defer server.Close()
		err := round59RunProbe(t, server.Client(), server.URL)
		assertProbeReason(t, err, ProbeReasonRequestFailed)
		if !errors.Is(err, errUnsupportedContent) {
			t.Fatalf("error %v lost the errUnsupportedContent cause", err)
		}
		if !strings.Contains(err.Error(), "playable media") {
			t.Fatalf("error %q lost the human-readable content hint", err)
		}
	})

	t.Run("connectionRefused", func(t *testing.T) {
		client := &http.Client{Transport: round59Transport(func(*http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
		})}
		err := round59RunProbe(t, client, "http://scan-origin.invalid/live.m3u8")
		assertProbeReason(t, err, ProbeReasonConnectionRefused)
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("error %v lost the ECONNREFUSED cause", err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		client := &http.Client{Transport: round59Transport(func(*http.Request) (*http.Response, error) {
			return nil, context.DeadlineExceeded
		})}
		err := round59RunProbe(t, client, "http://scan-origin.invalid/live.m3u8")
		assertProbeReason(t, err, ProbeReasonTimeout)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error %v lost the deadline cause", err)
		}
	})

	t.Run("dnsFailed", func(t *testing.T) {
		client := &http.Client{Transport: round59Transport(func(*http.Request) (*http.Response, error) {
			return nil, &net.DNSError{Err: "no such host", Name: "scan-origin.invalid", IsNotFound: true}
		})}
		assertProbeReason(t, round59RunProbe(t, client, "http://scan-origin.invalid/live.m3u8"), ProbeReasonDNSFailed)
	})

	t.Run("tlsFailed", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n")
		}))
		defer server.Close()
		// A transport with default TLS verification rejects the test certificate.
		client := &http.Client{Transport: &http.Transport{}}
		assertProbeReason(t, round59RunProbe(t, client, server.URL), ProbeReasonTLSFailed)
	})

	t.Run("invalid URL is a configuration error", func(t *testing.T) {
		_, err := HTTPProbe(t.Context(), nil, "rtsp://example.test/live", "", nil)
		var configErr *ConfigurationError
		if !errors.As(err, &configErr) || configErr.Reason != ConfigurationReasonInvalidURL {
			t.Fatalf("HTTPProbe(rtsp) = %v, want invalidURL ConfigurationError", err)
		}
	})
}

// TestRound59MediaProbeErrorDomains covers APTV Ch. 5.9.3 & 14.2: media probe
// failures are typed MediaProbeErrors, and noMediaStream keeps wrapping
// ErrNoMediaStream so errors.Is stays green.
func TestRound59MediaProbeErrorDomains(t *testing.T) {
	const streamURL = "rtmp://example.test/live"

	assertMediaReason := func(t *testing.T, err error, want MediaProbeErrorReason) *MediaProbeError {
		t.Helper()
		var mediaErr *MediaProbeError
		if !errors.As(err, &mediaErr) {
			t.Fatalf("error = %v (%T), want *MediaProbeError", err, err)
		}
		if mediaErr.Reason != want {
			t.Fatalf("reason = %q, want %q (error %v)", mediaErr.Reason, want, err)
		}
		return mediaErr
	}

	t.Run("noMediaStream", func(t *testing.T) {
		ffprobe := fakeFFprobe(t, `printf '%s' '{"streams":[{"codec_type":"subtitle"}]}'`)
		_, err := MediaProbe(t.Context(), ffprobe, streamURL, "", nil, false)
		assertMediaReason(t, err, MediaProbeReasonNoMediaStream)
		if !errors.Is(err, ErrNoMediaStream) {
			t.Fatalf("error %v no longer wraps ErrNoMediaStream", err)
		}
	})

	t.Run("decodeFailed", func(t *testing.T) {
		ffprobe := fakeFFprobe(t, `printf '%s' '{"streams":'`)
		assertMediaReason(t, probeMediaErrorForTest(t, ffprobe, streamURL), MediaProbeReasonDecodeFailed)
	})

	t.Run("execFailed", func(t *testing.T) {
		ffprobe := fakeFFprobe(t, `exit 3`)
		assertMediaReason(t, probeMediaErrorForTest(t, ffprobe, streamURL), MediaProbeReasonExecFailed)
	})

	t.Run("invalidOutput", func(t *testing.T) {
		ffprobe := fakeFFprobe(t, `head -c 5000000 /dev/zero`)
		assertMediaReason(t, probeMediaErrorForTest(t, ffprobe, streamURL), MediaProbeReasonInvalidOutput)
	})

	t.Run("timeout", func(t *testing.T) {
		ffprobe := fakeFFprobe(t, `exec sleep 30`)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		_, err := MediaProbe(ctx, ffprobe, streamURL, "", nil, false)
		assertMediaReason(t, err, MediaProbeReasonTimeout)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error %v lost the deadline cause", err)
		}
	})

	t.Run("ffprobeUnavailable", func(t *testing.T) {
		original := lookPathFFprobe
		lookPathFFprobe = func(string) (string, error) { return "", exec.ErrNotFound }
		defer func() { lookPathFFprobe = original }()
		_, err := MediaProbe(t.Context(), "/missing/ffprobe", streamURL, "", nil, false)
		assertMediaReason(t, err, MediaProbeReasonFFprobeUnavailable)
		if !strings.Contains(err.Error(), "ffprobe is unavailable") {
			t.Fatalf("error %q lost the ffprobe hint", err)
		}
	})
}

// probeMediaErrorForTest runs MediaProbe and returns its error, failing when a
// probe unexpectedly succeeds.
func probeMediaErrorForTest(t *testing.T, ffprobe, streamURL string) error {
	t.Helper()
	meta, err := MediaProbe(t.Context(), ffprobe, streamURL, "", nil, false)
	if err == nil {
		t.Fatalf("expected a media probe failure, got metadata %+v", meta)
	}
	return err
}
