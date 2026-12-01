package netx

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestMediaProxyEnvironmentKeepsLowercaseAfterExec(t *testing.T) {
	const proxy = "http://192.0.2.18:8080"
	base := []string{"Http_Proxy=old", "No_Proxy=old", "keep=value"}
	for _, tt := range []struct{ route, bypass string }{
		{route: proxy, bypass: ".example.net"},
		{bypass: "127.0.0.1,localhost,::1"},
	} {
		cmd := exec.Command("ffmpeg.exe")
		if tt.route == "" {
			cmd.Env = LocalLoopbackDirectEnv(base)
		} else {
			env, stop, err := SubprocessProxyEnvWithNoProxy(base, tt.route, tt.bypass)
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			cmd.Env = env
		}
		env := cmd.Environ()
		if !slices.Contains(env, "keep=value") || !slices.Contains(env, "no_proxy="+tt.bypass) {
			t.Errorf("child env = %q", env)
		}
		for _, key := range []string{"http_proxy", "https_proxy"} {
			if tt.route != "" && !slices.Contains(env, key+"="+proxy) {
				t.Errorf("lowercase %s missing from %q", key, env)
			}
			if tt.route == "" && slices.ContainsFunc(env, func(e string) bool { return strings.HasPrefix(strings.ToLower(e), key+"=") }) {
				t.Errorf("loopback child retained %s in %q", key, env)
			}
		}
	}
}
