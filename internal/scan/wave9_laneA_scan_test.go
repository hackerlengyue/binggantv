package scan

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func TestWave9LaneAEnhancedHTTPUsesSameOriginProxy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		url     string
		headers map[string]string
	}{
		{name: "public HTTP", url: "http://media.example/live"},
		{name: "public HTTPS", url: "https://media.example/live", headers: map[string]string{" user-agent ": "Fixture"}},
		{name: "loopback with userinfo", url: "http://fixture-user:fixture-pass@127.0.0.1/live"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorded := recordProbeArgs(t)
			ffprobe := fakeFFprobe(t, `{"streams":[{"codec_type":"video","codec_name":"h264"}]}`)
			if _, err := MediaProbe(t.Context(), ffprobe, tc.url, "", tc.headers, false); err != nil {
				t.Fatal(err)
			}
			calls := recorded()
			if len(calls) != 1 {
				t.Fatalf("FFprobe ran %d times, want one", len(calls))
			}
			args := calls[0]
			if len(args) < 2 || args[len(args)-2] != "-i" || slices.Contains(args, "-headers") {
				t.Fatalf("unexpected FFprobe arguments %q", args)
			}
			input, err := url.Parse(args[len(args)-1])
			if err != nil || input.Scheme != "http" || input.Hostname() != "127.0.0.1" || input.Port() == "" || input.User != nil {
				t.Fatal("FFprobe input is not a credential-free loopback proxy URL")
			}
		})
	}
}

func TestWave9LaneAHTTPProbeRedactsTransportError(t *testing.T) {
	const streamURL = "https://fixture-user:fixture-pass@media.example/live/panel-user/panel-pass/1.ts?token=fixture-token"
	dialErr := errors.New("fixture transport failure")
	client := &http.Client{Transport: secProbeTransport(func(*http.Request) (*http.Response, error) {
		return nil, dialErr
	})}
	_, err := HTTPProbe(t.Context(), client, streamURL, "", nil)
	assertWave9ProbeErrorURL(t, err, "https://media.example/live/REDACTED/REDACTED/1.ts")
	if !errors.Is(err, dialErr) {
		t.Fatal("probe lost the underlying transport error")
	}
}

func TestWave9LaneAHTTPProbeRedactsRequestError(t *testing.T) {
	const streamURL = "https://fixture-user:fixture-pass@media.example/live/panel-user/panel-pass/bad%zz.ts?token=fixture-token"
	_, err := httpProbeWithClient(t.Context(), nil, streamURL, "", nil)
	assertWave9ProbeErrorURL(t, err, "https://media.example/live/REDACTED/REDACTED/bad%zz.ts")
}

func assertWave9ProbeErrorURL(t *testing.T, err error, wantURL string) {
	t.Helper()
	var probeErr *ProbeError
	var urlErr *url.Error
	if !errors.As(err, &probeErr) || probeErr.Reason != ProbeReasonRequestFailed || !errors.As(err, &urlErr) {
		t.Fatalf("probe error = %v, want requestFailed with *url.Error", err)
	}
	if urlErr.URL != wantURL || !strings.Contains(probeErr.Error(), wantURL) {
		t.Fatal("probe error did not contain the redacted URL")
	}
	for _, secret := range []string{"fixture-user", "fixture-pass", "panel-user", "panel-pass", "fixture-token"} {
		if strings.Contains(probeErr.Error(), secret) || strings.Contains(urlErr.Error(), secret) {
			t.Fatal("probe error contains an unredacted credential")
		}
	}
}
