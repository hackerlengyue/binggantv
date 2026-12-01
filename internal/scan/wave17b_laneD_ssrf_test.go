package scan

import (
	"errors"
	"net/http"
	"net/url"
	"testing"
)

func TestWave17BScanRejectsMalformedStreamURLs(t *testing.T) {
	for _, target := range []string{
		`http://127.0.0.1\.evil.example/stream`,
		`https://media.example/live\stream`,
		"https://\ufffd.example/stream",
		`rtsp://media.example/live\stream`,
	} {
		for _, mode := range []Mode{ModeHTTP, ModeEnhanced} {
			if u, err := validateStreamURL(target, mode); u != nil || err == nil {
				t.Errorf("validateStreamURL(%q, %v) = %v, %v", target, mode, u, err)
			}
		}
	}
}

func TestWave17BScanRejectsMalformedRedirect(t *testing.T) {
	client := probeClient(&http.Client{}, false)
	defer client.CloseIdleConnections()
	for _, host := range []string{`127.0.0.1\.evil.example`, "\ufffd.example"} {
		req := &http.Request{URL: &url.URL{Scheme: "https", Host: host}}
		if err := client.CheckRedirect(req, nil); !errors.Is(err, errProbeRestrictedRedirect) {
			t.Errorf("scan redirect to %q = %v", host, err)
		}
	}
}
