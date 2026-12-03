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
	return rules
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

func matchesDomain(host, domain string) bool {
	host = normalizeSiteHost(host)
	domain = normalizeSiteHost(domain)
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func (r *siteRule) mediaHost(host string) bool {
	host = normalizeSiteHost(host)
	return slices.ContainsFunc(r.Media, func(domain string) bool { return matchesDomain(host, domain) })
}

func siteForPage(page *url.URL) (*siteRule, string) {
	if page == nil {
		return nil, ""
	}
	host := normalizeSiteHost(page.Hostname())
	for i := range siteRules {
		r := &siteRules[i]
		if !slices.Contains(r.Pages, host) {
			continue
		}
		if slices.Contains(r.LiveHosts, host) || hasPrefixIn(page.Path, r.Live) {
			return r, "live"
		}
		if slices.Contains(r.VODHosts, host) || hasPrefixIn(page.Path, r.VOD) {
			return r, "vod"
		}
		return r, ""
	}
	return nil, ""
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
		if !matchesDomain(host, domain) {
			continue
		}
		if hasPrefixIn(host, r.DirectPrefixes) || hasPrefixIn(u.Path, r.DirectPaths) {
			return true
		}
		for _, direct := range r.DirectHosts {
			if matchesDomain(host, direct) {
				return true
			}
		}
	}
	return false
}

func (r *siteRule) exclude(u *url.URL, mime string) bool {
	host := normalizeSiteHost(u.Hostname())
	for _, d := range r.Ads {
		if matchesDomain(host, d) {
			return true
		}
	}
	for _, token := range r.AdPaths {
		if slices.Contains(strings.Split(host, "."), token) || slices.Contains(strings.Split(strings.ToLower(u.Path), "/"), token) {
			return true
		}
	}
	// A dispatch host can serve both playback JSON and actual media. An explicit
	// media path or response type identifies the latter, even on that host.
	if streamExtFormat[pathExtension(u.Path)] != "" || mediaMIMEFormat[strings.ToLower(strings.TrimSpace(strings.SplitN(mime, ";", 2)[0]))] != "" {
		return false
	}
	for _, api := range r.API {
		if matchesDomain(host, api[0]) && (u.Path == api[1] || strings.HasSuffix(api[1], "/") && strings.HasPrefix(u.Path, api[1])) {
			return true
		}
	}
	return false
}

// SafeAudioURL validates a companion track before it enters a channel or collector.
// Both the top page and the requesting frame must be able to reach the destination.
func SafeAudioURL(page, frame, raw string) string {
	if raw == "" || len(raw) > 8192 || raw != stripControlBytes(raw) || webFrameURL(raw) == "" || !SniffTargetAllowed(page, raw) || !SniffTargetAllowed(frame, raw) {
		return ""
	}
	return strings.TrimSpace(raw)
}
