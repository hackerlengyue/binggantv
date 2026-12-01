package source

import (
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
)

func clearTestProxyEnv(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(name) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
			t.Setenv(name, "")
		}
	}
}

func round32BridgeProxyURL(t *testing.T, env []string) *url.URL {
	t.Helper()
	for _, entry := range env {
		raw, ok := strings.CutPrefix(entry, "http_proxy=")
		if !ok {
			continue
		}
		proxy, err := url.Parse(raw)
		if err != nil || proxy.Scheme != "http" || proxy.Hostname() != "127.0.0.1" || proxy.Port() == "" {
			continue
		}
		if token, ok := proxy.User.Password(); !ok || token == "" || proxy.User.Username() == "" {
			t.Fatal("loopback bridge URL is missing credentials")
		}
		for _, key := range []string{"https_proxy", "HTTPS_PROXY", "HTTP_PROXY"} {
			if !slices.Contains(env, key+"="+raw) {
				t.Errorf("expected %s to use the same loopback bridge", key)
			}
		}
		for _, key := range []string{"NO_PROXY", "no_proxy"} {
			if !slices.Contains(env, key+"="+mediaLoopbackBypass) {
				t.Errorf("expected %s to bypass loopback", key)
			}
		}
		return proxy
	}
	t.Fatal("subprocess environment missing the loopback proxy bridge")
	return nil
}
