package source

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"binggantv/internal/netx"
)

// MediaSubprocessProxyEnv applies the HTTP client's proxy decision to FFmpeg
// and FFprobe, which rely on lowercase proxy environment variables.
func MediaSubprocessProxyEnv(env []string, targetURL, proxyURL string, isHTTP, disableSystemProxy, useProxyUpstream bool) ([]string, func(), error) {
	noop := func() {}
	if useProxyUpstream {
		return netx.LocalLoopbackDirectEnv(env), noop, nil
	}
	if isHTTP {
		if proxy := strings.TrimSpace(proxyURL); proxy != "" {
			// Normalize so a bare "host:port" becomes a complete proxy URL for
			// the subprocess environment.
			parsed, err := ParseProxyURL("", proxy)
			if err != nil {
				return nil, noop, err
			}
			return netx.SubprocessProxyEnv(env, parsed.String())
		}
		if !disableSystemProxy {
			if isLoopbackURL(targetURL) && !hasProxyEndpointEnv() {
				return netx.LocalLoopbackDirectEnv(env), noop, nil
			}
			noProxy := mediaSystemNoProxy(env)
			if mediaNeedsDynamicProxy(noProxy, targetURL) {
				bridge := netx.NewDynamicProxyBridge(systemProxyResolverFromEnv(env))
				// FFmpeg and FFprobe can mistake an interim response for the final one.
				bridge.SuppressInterimResponses = true
				// This bridge listens on loopback for the whole lifetime of a
				// subprocess, so without credentials every local process could
				// relay through the user's system proxy with it.
				bridge.EnableLocalAuth()
				addr, err := bridge.Start()
				if err != nil {
					return nil, noop, fmt.Errorf("start local system proxy bridge: %w", err)
				}
				out, _, err := netx.SubprocessProxyEnvWithNoProxy(env, addr, mediaLoopbackBypass)
				cleanup := func() { _ = bridge.Close() }
				if err != nil {
					cleanup()
				}
				return out, cleanup, err
			}
			proxy, pErr := EffectiveSystemProxyForURLWithError(targetURL)
			if pErr != nil {
				return nil, noop, pErr
			}
			if proxy == "" {
				target, err := url.Parse(strings.TrimSpace(targetURL))
				if err == nil && ffmpegMatchesNoProxy(target.Hostname(), noProxy) {
					primaryProbe, fallbackProbe := httpProxyProbe, httpsProxyProbe
					if strings.EqualFold(target.Scheme, "https") {
						primaryProbe, fallbackProbe = fallbackProbe, primaryProbe
					}
					proxy, pErr = EffectiveSystemProxyForURLWithError(primaryProbe)
					if pErr != nil {
						return nil, noop, pErr
					}
					if proxy == "" {
						proxy, pErr = EffectiveSystemProxyForURLWithError(fallbackProbe)
						if pErr != nil {
							return nil, noop, pErr
						}
					}
					// FFmpeg compares the original hostname spelling against the rules.
					if !matchesFFmpegHostPattern(target.Hostname(), noProxy) {
						noProxy += "," + target.Hostname()
					}
				}
			}
			if proxy != "" {
				return netx.SubprocessProxyEnvWithNoProxy(env, proxy, noProxy)
			}
		}
	}
	if isHTTP || disableSystemProxy {
		env = netx.NoProxyEnv(env)
	}
	return env, noop, nil
}

const mediaLoopbackBypass = "127.0.0.1,localhost,::1"

func isLoopbackURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil {
		return false
	}
	host := u.Hostname()
	return host != "" && isLoopbackHost(host)
}

func hasProxyEndpointEnv() bool {
	return getEnvAny("HTTP_PROXY", "http_proxy", "Http_Proxy", "HTTPS_PROXY", "https_proxy", "Https_Proxy",
		"ALL_PROXY", "all_proxy", "All_Proxy") != ""
}

func mediaNeedsDynamicProxy(noProxy, targetURL string) bool {
	// Native proxy settings can vary by host, including across redirects.
	if !hasAnyProxyEnv() {
		return true
	}
	httpProxy := getEnvAny("HTTP_PROXY", "http_proxy", "Http_Proxy")
	httpsProxy := getEnvAny("HTTPS_PROXY", "https_proxy", "Https_Proxy")
	if httpProxy != httpsProxy {
		return true
	}
	for rule := range strings.SplitSeq(noProxy, ",") {
		_, port, _ := net.SplitHostPort(rule)
		if port != "" || strings.HasPrefix(rule, ".") || strings.HasPrefix(rule, "*.") || strings.Contains(rule, "/") {
			return httpProxy != "" || httpsProxy != "" || getEnvAny("ALL_PROXY", "all_proxy", "All_Proxy") != "" ||
				EffectiveSystemProxyForURL(targetURL) != "" ||
				EffectiveSystemProxyForURL(httpProxyProbe) != "" || EffectiveSystemProxyForURL(httpsProxyProbe) != ""
		}
	}
	return false
}

func systemProxyResolverFromEnv(env []string) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		host := strings.ToLower(req.URL.Hostname())
		if isLoopbackHost(host) || matchesNoProxy(req.URL.Scheme, req.URL.Host, host, mediaSystemNoProxy(env)) {
			return nil, nil
		}
		// The merged bypass list already includes the subprocess overrides.
		// Resolve environment proxy URLs without testing the parent bypass again.
		if hasAnyProxyEnv() {
			return proxyForSchemeFromEnv(req.URL.Scheme)
		}
		return SystemProxyDynamic(req)
	}
}

func ffmpegMatchesNoProxy(host, noProxy string) bool {
	return matchesFFmpegHostPattern(strings.ToLower(host), strings.ToLower(noProxy))
}

func matchesFFmpegHostPattern(host, noProxy string) bool {
	if host == "" {
		return false
	}
	for _, rule := range strings.FieldsFunc(noProxy, func(r rune) bool { return r == ',' || r == ' ' }) {
		if rule == "*" {
			return true
		}
		rule = strings.TrimPrefix(strings.TrimPrefix(rule, "*"), ".")
		// Port and CIDR rules do not match a bare hostname. An exact match also supports IPv6.
		if rule != "" && (host == rule || strings.HasSuffix(host, "."+rule)) {
			return true
		}
	}
	return false
}

func mediaSystemNoProxy(env []string) string {
	values := make(map[string]string)
	keys := []string{"NO_PROXY", "no_proxy"}
	seenKey := map[string]bool{"NO_PROXY": true, "no_proxy": true}
	record := func(entries []string) {
		for _, entry := range entries {
			name, val, ok := strings.Cut(entry, "=")
			if !ok || !strings.EqualFold(name, "no_proxy") {
				continue
			}
			if !seenKey[name] {
				seenKey[name] = true
				keys = append(keys, name)
			}
			values[name] = val
		}
	}
	record(os.Environ())
	record(env)

	var bypass []string
	for _, key := range keys {
		for rule := range strings.SplitSeq(values[key], ",") {
			if rule = strings.TrimSpace(rule); rule != "" && !slices.Contains(bypass, rule) {
				bypass = append(bypass, rule)
			}
		}
	}
	for rule := range strings.SplitSeq(mediaLoopbackBypass, ",") {
		if !slices.Contains(bypass, rule) {
			bypass = append(bypass, rule)
		}
	}
	return strings.Join(bypass, ",")
}
