package source

import (
	"os"
	"strings"
	"testing"
)

func clearAllNoProxyEnv(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		if name, _, ok := strings.Cut(entry, "="); ok && strings.EqualFold(name, "no_proxy") {
			t.Setenv(name, "")
		}
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
}

func TestRound54MediaProxySystemNoProxyCaseInsensitive(t *testing.T) {
	t.Run("reads mixed-case No_Proxy from process env", func(t *testing.T) {
		clearAllNoProxyEnv(t)
		t.Setenv("No_Proxy", "example.com,*.lan")

		got := mediaSystemNoProxy(nil)
		want := "example.com,*.lan,127.0.0.1,localhost,::1"
		if got != want {
			t.Fatalf("mediaSystemNoProxy(nil) = %q, want %q", got, want)
		}
	})

	t.Run("mixed-case entry in env overrides inherited process env", func(t *testing.T) {
		clearAllNoProxyEnv(t)
		t.Setenv("No_Proxy", "inherited.example,old.lan")

		env := []string{"FOO=bar", "No_Proxy=example.com, *.lan"}
		got := mediaSystemNoProxy(env)
		want := "example.com,*.lan,127.0.0.1,localhost,::1"
		if got != want {
			t.Fatalf("mediaSystemNoProxy(%v) = %q, want %q", env, got, want)
		}
	})

	t.Run("later entry wins when same mixed-case key is repeated in env", func(t *testing.T) {
		clearAllNoProxyEnv(t)

		env := []string{
			"No_Proxy=first.example,stale.lan",
			"No_Proxy=second.example, *.lan",
		}
		got := mediaSystemNoProxy(env)
		want := "second.example,*.lan,127.0.0.1,localhost,::1"
		if got != want {
			t.Fatalf("mediaSystemNoProxy(%v) = %q, want %q", env, got, want)
		}
	})

	t.Run("empty mixed-case override in env clears inherited value while preserving loopback", func(t *testing.T) {
		clearAllNoProxyEnv(t)
		t.Setenv("No_Proxy", "inherited.example")

		got := mediaSystemNoProxy([]string{"No_Proxy="})
		want := "127.0.0.1,localhost,::1"
		if got != want {
			t.Fatalf("mediaSystemNoProxy(clear) = %q, want %q", got, want)
		}
	})

	t.Run("combines distinct no_proxy casings with deduplication and loopback preservation", func(t *testing.T) {
		clearAllNoProxyEnv(t)
		t.Setenv("No_Proxy", "example.com,*.lan")

		env := []string{
			"NO_PROXY=example.com, 127.0.0.1",
			"no_proxy=*.lan, internal.test, localhost",
			"nO_pRoXy=internal.test, extra.test, ::1",
		}
		got := mediaSystemNoProxy(env)
		want := "example.com,127.0.0.1,*.lan,internal.test,localhost,extra.test,::1"
		if got != want {
			t.Fatalf("mediaSystemNoProxy(%v) = %q, want %q", env, got, want)
		}
	})

	t.Run("preserves loopback when no_proxy is unset", func(t *testing.T) {
		clearAllNoProxyEnv(t)

		got := mediaSystemNoProxy([]string{"OTHER=1"})
		want := "127.0.0.1,localhost,::1"
		if got != want {
			t.Fatalf("mediaSystemNoProxy(empty) = %q, want %q", got, want)
		}
	})
}
