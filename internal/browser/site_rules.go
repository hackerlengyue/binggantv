package browser

import (
	_ "embed"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
)

//go:embed site_rules.json
var siteRulesJSON string

//go:embed site_extractors.js
var siteExtractorsJS string

type siteRule struct {
	ID                                       string
	Pages, VOD, Live, LiveHosts, VODHosts    []string
	Media, Ads, AdPaths                      []string
	DirectHosts, DirectPrefixes, DirectPaths []string
	API                                      [][2]string
}

var siteRules = func() []siteRule {
	var rules []siteRule
	if err := json.Unmarshal([]byte(siteRulesJSON), &rules); err != nil {
		panic(err)
	}
	for i := range rules {
		r := &rules[i]
		for j := range r.Pages {
			r.Pages[j] = normalizeSiteHost(r.Pages[j])
		}
		for j := range r.LiveHosts {
			r.LiveHosts[j] = normalizeSiteHost(r.LiveHosts[j])
		}
		for j := range r.VODHosts {
			r.VODHosts[j] = normalizeSiteHost(r.VODHosts[j])
		}
		for j := range r.Media {
			r.Media[j] = normalizeSiteHost(r.Media[j])
		}
		for j := range r.Ads {
			r.Ads[j] = normalizeSiteHost(r.Ads[j])
		}
		for j := range r.AdPaths {
			r.AdPaths[j] = strings.ToLower(r.AdPaths[j])
		}
		for j := range r.DirectHosts {
			r.DirectHosts[j] = normalizeSiteHost(r.DirectHosts[j])
		}
		for j := range r.API {
			r.API[j][0] = normalizeSiteHost(r.API[j][0])
		}
	}
	return rules
}()

var siteRulesByPageHost = func() map[string]*siteRule {
	m := make(map[string]*siteRule, 64)
	for i := range siteRules {
		r := &siteRules[i]
		for _, host := range r.Pages {
			if _, exists := m[host]; !exists {
				m[host] = r
			}
		}
	}
	return m
}()

func normalizeSiteHost(host string) string {
	host = strings.ToLower(host)
	// Strip a single DNS trailing dot. A hostname that already ends in ".." is
	// malformed; nested domain checks call this repeatedly, and folding one dot
	// per call would let "youku.com.." match "youku.com".
	if strings.HasSuffix(host, ".") && !strings.HasSuffix(host, "..") {
		return host[:len(host)-1]
	}
	return host
}

func matchesNormalizedDomain(host, domain string) bool {
	if len(host) == len(domain) {
		return host == domain
	}
	return len(host) > len(domain) &&
		host[len(host)-len(domain)-1] == '.' &&
		host[len(host)-len(domain):] == domain
}

func hasDotLabel(host, token string) bool {
	for rest := host; ; {
		seg, after, ok := strings.Cut(rest, ".")
		if seg == token {
			return true
		}
		if !ok {
			return false
		}
		rest = after
	}
}

func hasPathSegmentLower(path, lowerToken string) bool {
	for rest := path; ; {
		seg, after, ok := strings.Cut(rest, "/")
		if equalLowerSegment(seg, lowerToken) {
			return true
		}
		if !ok {
			return false
		}
		rest = after
	}
}

func equalLowerSegment(seg, lowerToken string) bool {
	if len(seg) != len(lowerToken) {
		return false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if c >= 0x80 || lowerToken[i] >= 0x80 {
			return strings.ToLower(seg) == lowerToken
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerToken[i] {
			return false
		}
	}
	return true
}

func (r *siteRule) mediaHost(host string) bool {
	host = normalizeSiteHost(host)
	for _, domain := range r.Media {
		if matchesNormalizedDomain(host, domain) {
			return true
		}
	}
	return false
}

func siteForPage(page *url.URL) (*siteRule, string) {
	if page == nil {
		return nil, ""
	}
	host := normalizeSiteHost(page.Hostname())
	r := siteRulesByPageHost[host]
	if r == nil {
		return nil, ""
	}
	if slices.Contains(r.LiveHosts, host) || hasPrefixIn(page.Path, r.Live) {
		return r, "live"
	}
	if slices.Contains(r.VODHosts, host) || hasPrefixIn(page.Path, r.VOD) {
		return r, "vod"
	}
	return r, ""
}

func hasPrefixIn(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func opaqueResponseType(mime string) bool {
	mediaType, _, _ := strings.Cut(mime, ";")
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "", "application/octet-stream", "binary/octet-stream":
		return true
	}
	return false
}

// directMedia recognizes opaque paths only on known playback CDN hosts.
func (r *siteRule) directMedia(u *url.URL) bool {
	if u.Scheme != "http" && u.Scheme != "https" || strings.Trim(u.Path, "/") == "" || pathExtension(u.Path) != "" {
		return false
	}
	host := normalizeSiteHost(u.Hostname())
	for _, domain := range r.Media {
		if !matchesNormalizedDomain(host, domain) {
			continue
		}
		if hasPrefixIn(host, r.DirectPrefixes) || hasPrefixIn(u.Path, r.DirectPaths) {
			return true
		}
		for _, direct := range r.DirectHosts {
			if matchesNormalizedDomain(host, direct) {
				return true
			}
		}
	}
	return false
}

func (r *siteRule) exclude(u *url.URL, mime string) bool {
	host := normalizeSiteHost(u.Hostname())
	for _, d := range r.Ads {
		if matchesNormalizedDomain(host, d) {
			return true
		}
	}
	for _, token := range r.AdPaths {
		if hasDotLabel(host, token) || hasPathSegmentLower(u.Path, token) {
			return true
		}
	}
	if len(r.API) == 0 {
		return false
	}
	matchedAPI := false
	for _, api := range r.API {
		if (u.Path == api[1] || (strings.HasSuffix(api[1], "/") && strings.HasPrefix(u.Path, api[1]))) &&
			matchesNormalizedDomain(host, api[0]) {
			matchedAPI = true
			break
		}
	}
	if !matchedAPI {
		return false
	}
	// A dispatch host can serve both playback JSON and actual media. An explicit
	// media path or response type identifies the latter, even on that host.
	if streamExtFormat[pathExtension(u.Path)] != "" {
		return false
	}
	mediaType, _, _ := strings.Cut(mime, ";")
	return mediaMIMEFormat[strings.ToLower(strings.TrimSpace(mediaType))] == ""
}

// SafeAudioURL validates a companion track before it enters a channel or collector.
// Both the top page and the requesting frame must be able to reach the destination.
func SafeAudioURL(page, frame, raw string) string {
	if raw == "" || len(raw) > 8192 || raw != stripControlBytes(raw) || webFrameURL(raw) == "" || !SniffTargetAllowed(page, raw) || !SniffTargetAllowed(frame, raw) {
		return ""
	}
	return strings.TrimSpace(raw)
}
