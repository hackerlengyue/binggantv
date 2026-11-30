package source

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
)

// SystemProxySnapshot binds the environment policy for a lookup and tracks native
// proxy decisions, which the OS may change independently during the request.
type SystemProxySnapshot struct {
	env map[string]string

	mu            sync.Mutex
	nativeInitial map[string]string
	nativeHops    map[string]string
	nativeDrift   bool
}

// CaptureSystemProxySnapshot reads the proxy environment in one operation and
// probes the OS resolver when the environment supplies no proxy policy.
func CaptureSystemProxySnapshot() *SystemProxySnapshot {
	s := &SystemProxySnapshot{env: make(map[string]string)}
	env := os.Environ()
	for _, entry := range env {
		key, val, _ := strings.Cut(entry, "=")
		val = strings.TrimSpace(val)
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		if val != "" && !strings.EqualFold(key, "no_proxy") && slices.Contains(proxyEnvNames[:], key) {
			s.env[key] = val
		}
	}
	if noProxy, found := systemNoProxyEnv(env); found {
		s.env["NO_PROXY"] = noProxy
	}
	if len(s.env) == 0 {
		s.nativeInitial = make(map[string]string)
		s.nativeHops = make(map[string]string)
		s.nativeInitial[httpProxyProbe] = s.probeNative(httpProxyProbe)
		s.nativeInitial[httpsProxyProbe] = s.probeNative(httpsProxyProbe)
	}
	return s
}

func (s *SystemProxySnapshot) getenv(key string) string {
	if runtime.GOOS == "windows" {
		key = strings.ToUpper(key)
	}
	return s.env[key]
}

// HasSystemProxyEnv reports whether any standard proxy environment variable is
// currently set, without invoking the OS/PAC proxy resolver.
func HasSystemProxyEnv() bool {
	return hasAnyProxyEnv()
}

// TransportKey includes the captured proxy environment and initial native decisions.
func (s *SystemProxySnapshot) TransportKey(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	signature := make([]string, 1, len(proxyEnvNames)+3)
	version := "sysproxy:v2"
	for _, name := range proxyEnvNames {
		signature = append(signature, s.getenv(name))
	}
	if len(s.env) == 0 {
		// Older native cache entries did not record the proxy decisions on redirects.
		version = "sysproxy:v3"
		s.mu.Lock()
		initial, ok := s.nativeInitial[rawURL]
		if !ok {
			initial = s.probeNative(rawURL)
			s.nativeInitial[rawURL] = initial
		}
		signature[0] = initial
		signature = append(signature, s.nativeInitial[httpProxyProbe], s.nativeInitial[httpsProxyProbe])
		s.mu.Unlock()
	} else if req, err := http.NewRequest(http.MethodGet, rawURL, nil); err == nil {
		signature[0] = proxyDecisionKey(proxyFromEnvironment(req, s.getenv, s.env["NO_PROXY"]))
	}
	return fmt.Sprintf("%s:%x", version, sha256.Sum256([]byte(strings.Join(signature, "\x00"))))
}

// ProxyFunc resolves every hop against the captured environment. When using the
// OS resolver, it tracks changes in the decision for each individual URL.
func (s *SystemProxySnapshot) ProxyFunc() func(*http.Request) (*url.URL, error) {
	if len(s.env) > 0 {
		return func(req *http.Request) (*url.URL, error) {
			return proxyFromEnvironment(req, s.getenv, s.env["NO_PROXY"])
		}
	}
	return func(req *http.Request) (*url.URL, error) {
		if req == nil || req.URL == nil || isLoopbackHost(req.URL.Hostname()) {
			return nil, nil
		}
		s.mu.Lock()
		defer s.mu.Unlock()

		proxy, err := nativeProxyForSnapshot(req)
		rawURL := req.URL.String()
		actual := proxyDecisionKey(proxy, err)
		expected, probed := s.nativeInitial[rawURL]
		previous, seen := s.nativeHops[rawURL]
		if err != nil || (probed && actual != expected) || (seen && actual != previous) {
			s.nativeDrift = true
		}
		s.nativeHops[rawURL] = actual
		return proxy, err
	}
}

// ObservedNativeHops returns a copy of the native decisions made for non-loopback requests.
func (s *SystemProxySnapshot) ObservedNativeHops() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.nativeHops)
}

// ValidateNativeHops checks whether the OS still routes cached hops the same way.
func (s *SystemProxySnapshot) ValidateNativeHops(hops map[string]string) bool {
	if len(hops) == 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.env) > 0 || hasAnyProxyEnv() {
		return false
	}
	for raw, expected := range hops {
		if s.probeNative(raw) != expected {
			return false
		}
	}
	return !hasAnyProxyEnv()
}

// CacheValid checks that native decisions still agree with the policy used by the lookup.
func (s *SystemProxySnapshot) CacheValid(_ string) bool {
	if len(s.env) > 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nativeDrift || hasAnyProxyEnv() {
		return false
	}
	for raw, expected := range s.nativeInitial {
		if s.probeNative(raw) != expected {
			return false
		}
	}
	for raw, expected := range s.nativeHops {
		if s.probeNative(raw) != expected {
			return false
		}
	}
	return !s.nativeDrift && !hasAnyProxyEnv()
}

// probeNative runs while initializing the snapshot or holding s.mu.
func (s *SystemProxySnapshot) probeNative(rawURL string) string {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil || isLoopbackHost(req.URL.Hostname()) {
		return ""
	}
	proxy, err := nativeProxyForSnapshot(req)
	if err != nil {
		s.nativeDrift = true
	}
	return proxyDecisionKey(proxy, err)
}

func nativeProxyForSnapshot(req *http.Request) (*url.URL, error) {
	// MyGo's native resolver can itself fall back to the process environment.
	if !hasAnyProxyEnv() {
		proxy, err := nativeSystemProxy(req)
		if !hasAnyProxyEnv() {
			return withDefaultSOCKSPort(proxy), err
		}
	}
	return nil, errors.New("system proxy environment changed during native lookup")
}

func proxyDecisionKey(proxy *url.URL, err error) string {
	if err != nil {
		return "error:" + err.Error()
	}
	if proxy != nil {
		return proxy.String()
	}
	return ""
}
