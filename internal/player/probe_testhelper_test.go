package player

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
)

type round28ProbeTransport func(*http.Request) (*http.Response, error)

func (fn round28ProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type round28ProbeBody struct {
	*strings.Reader
	closed bool
}

func (b *round28ProbeBody) Close() error {
	b.closed = true
	return nil
}

type recordedCommand struct {
	name string
	args []string
}

type externalTestEnv struct {
	goos     string
	homeDir  string
	homeErr  error
	statSet  map[string]bool
	lookMap  map[string]string
	envMap   map[string]string
	probeFn  func(name string, args ...string) error
	runnerFn func(name string, args ...string) error

	ran    []recordedCommand
	probed []recordedCommand
}

func setupExternalTestEnv(t *testing.T, goos string) *externalTestEnv {
	t.Helper()

	origGOOS := externalGOOS
	origStat := externalStat
	origLookPath := externalLookPath
	origHome := externalUserHomeDir
	origGetenv := externalGetenv
	origProbe := externalCommandProbe
	origRunner := externalCommandRunner

	t.Cleanup(func() {
		externalGOOS = origGOOS
		externalStat = origStat
		externalLookPath = origLookPath
		externalUserHomeDir = origHome
		externalGetenv = origGetenv
		externalCommandProbe = origProbe
		externalCommandRunner = origRunner
	})

	env := &externalTestEnv{
		goos:    goos,
		homeDir: "/Users/tester",
		statSet: make(map[string]bool),
		lookMap: make(map[string]string),
		envMap:  make(map[string]string),
	}

	externalGOOS = env.goos
	externalStat = func(path string) (os.FileInfo, error) {
		if env.statSet[path] {
			return nil, nil
		}
		return nil, os.ErrNotExist
	}
	externalLookPath = func(file string) (string, error) {
		if p, ok := env.lookMap[file]; ok {
			return p, nil
		}
		return "", errors.New("not found: " + file)
	}
	externalUserHomeDir = func() (string, error) {
		if env.homeErr != nil {
			return "", env.homeErr
		}
		return env.homeDir, nil
	}
	externalGetenv = func(key string) string {
		return env.envMap[key]
	}
	externalCommandProbe = func(name string, args ...string) error {
		env.probed = append(env.probed, recordedCommand{name: name, args: append([]string(nil), args...)})
		if env.probeFn != nil {
			return env.probeFn(name, args...)
		}
		return errors.New("probe failed")
	}
	externalCommandRunner = func(name string, args ...string) error {
		env.ran = append(env.ran, recordedCommand{name: name, args: append([]string(nil), args...)})
		if env.runnerFn != nil {
			return env.runnerFn(name, args...)
		}
		return nil
	}

	return env
}

func r56Swap[T any](t *testing.T, dst *T, val T) {
	t.Helper()
	old := *dst
	*dst = val
	t.Cleanup(func() { *dst = old })
}

func r56URL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u
}

func r56CookieNames(cookies []*http.Cookie) string {
	names := make([]string, len(cookies))
	for i, c := range cookies {
		names[i] = c.Name + "=" + c.Value
	}
	return strings.Join(names, ",")
}
