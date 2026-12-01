// Package browser contains the backend of the built-in web sniffer browser (APTV Ch. 9.4.3):
// preset video sites, address-bar normalization, and stream URL classification for the
// MyGo web view that plays pages in-app and extracts their media streams.
package browser

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"

	"binggantv/internal/model"
	"binggantv/internal/winproc"
)

// PresetSite is one shortcut tile on the built-in browser's start page.
type PresetSite struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	Category string `json:"category"`
}

// DefaultPresets returns the nine video sites APTV ships as built-in browser shortcuts.
// A fresh slice is returned each call so callers can reorder or edit it freely.
func DefaultPresets() []PresetSite {
	return []PresetSite{
		{ID: "bilibili", Name: "哔哩哔哩", URL: "https://www.bilibili.com", Category: "长视频"},
		{ID: "tencent-video", Name: "腾讯视频", URL: "https://v.qq.com", Category: "长视频"},
		{ID: "iqiyi", Name: "爱奇艺", URL: "https://www.iqiyi.com", Category: "长视频"},
		{ID: "youku", Name: "优酷", URL: "https://www.youku.com", Category: "长视频"},
		{ID: "mgtv", Name: "芒果 TV", URL: "https://www.mgtv.com", Category: "长视频"},
		{ID: "cctv", Name: "央视网", URL: "https://tv.cctv.com/live/", Category: "直播"},
		{ID: "ixigua", Name: "西瓜视频", URL: "https://www.ixigua.com", Category: "短视频"},
		{ID: "douyin", Name: "抖音", URL: "https://www.douyin.com", Category: "短视频"},
		{ID: "xiaohongshu", Name: "小红书", URL: "https://www.xiaohongshu.com", Category: "社区"},
	}
}

// searchEnginePrefix is the address bar fallback for text that is not a URL.
const searchEnginePrefix = "https://www.bing.com/search?q="

// dangerousSchemes can run script, read local files, or embed documents inline; the address
// bar never turns them into navigable pages.
var dangerousSchemes = map[string]struct{}{
	"javascript": {},
	"data":       {},
	"vbscript":   {},
	"file":       {},
	"blob":       {},
	"about":      {},
}

// NormalizeAddressInput turns one address-bar entry into a URL to navigate to:
//
//   - "https://…" and "http://…" are validated and returned in canonical form;
//   - dangerous schemes (javascript:, data:, file:, …) are rejected;
//   - other explicit schemes (ftp:, chrome:, …) are rejected rather than handed to a web view;
//   - a bare host such as "bilibili.com", "localhost:8080" or "10.0.0.1:8000/live" gets
//     "https://" prepended;
//   - anything else — words, sentences, queries with spaces — becomes a Bing search URL.
func NormalizeAddressInput(raw string) (string, error) {
	cleaned := strings.TrimSpace(stripControlBytes(raw))
	if cleaned == "" {
		return "", errors.New("请输入网页地址或搜索内容")
	}
	// Explorer's “Copy as path” may include quotes, spaces or a UNC share.
	// Keep local filenames out of the search query.
	path := strings.Trim(cleaned, `"'`)
	homeRelative := strings.HasPrefix(path, "~") && strings.ContainsRune(path, '/')
	if winproc.IsAbsoluteWindowsDrivePath(path) || strings.HasPrefix(path, `\\`) ||
		strings.HasPrefix(path, "/") || homeRelative ||
		strings.HasPrefix(path, "./") || strings.HasPrefix(path, "../") {
		return "", errors.New("不支持本地文件地址")
	}
	lower := strings.ToLower(cleaned)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return model.ValidateBookmarkURL(cleaned)
	}

	if idx := strings.IndexByte(cleaned, ':'); idx > 0 {
		scheme := strings.ToLower(cleaned[:idx])
		if _, dangerous := dangerousSchemes[scheme]; dangerous {
			return "", fmt.Errorf("不支持 %s: 网页地址", scheme)
		}
	}

	if strings.ContainsAny(cleaned, " \t\u3000") {
		return searchURL(cleaned), nil
	}

	// A bare IPv6 literal has colons of its own. Bracket it before interpreting
	// a colon as a scheme separator or as a host's port.
	if !strings.ContainsAny(cleaned, "/?#\\@[]") {
		if addr, err := netip.ParseAddr(cleaned); err == nil && addr.Is6() {
			target := url.URL{Scheme: "https", Host: "[" + addr.String() + "]"}
			return model.ValidateBookmarkURL(target.String())
		}
	}

	if idx := strings.IndexByte(cleaned, ':'); idx > 0 {
		scheme := strings.ToLower(cleaned[:idx])
		rest := cleaned[idx+1:]
		// "example.com:8080" and "localhost:8080" are hosts with ports, not schemes:
		// the text after the colon is all digits and only a path may follow.
		if isASCIIScheme(scheme) && !isPortSuffix(rest) && !strings.Contains(scheme, ".") {
			return "", fmt.Errorf("不支持直接打开 %s: 协议的地址", scheme)
		}
	}

	if looksLikeHost(cleaned) {
		if normalized, err := model.ValidateBookmarkURL("https://" + cleaned); err == nil {
			return normalized, nil
		}
	}
	return searchURL(cleaned), nil
}

// isASCIIScheme reports whether s is a syntactically valid RFC 3986 scheme name: an ASCII
// letter followed by letters, digits, '+', '-' or '.'. Text like "复仇者联盟:" is a search
// phrase, not a scheme, and falls through to the search engine instead of an error.
func isASCIIScheme(s string) bool {
	if s == "" || !isASCIILetter(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if isASCIILetter(c) || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func searchURL(query string) string {
	return searchEnginePrefix + url.QueryEscape(query)
}

// isPortSuffix reports whether s starts with a decimal port and only a path/query/fragment
// follows, as in "8080", "8080/live", "8080?x=1" or "8080#top".
func isPortSuffix(s string) bool {
	digits := 0
	for digits < len(s) && s[digits] >= '0' && s[digits] <= '9' {
		digits++
	}
	if digits == 0 || digits > 5 {
		return false
	}
	if digits == len(s) {
		return true
	}
	switch s[digits] {
	case '/', '?', '#':
		return true
	}
	return false
}

// looksLikeHost reports whether s names a host rather than a search phrase: a dotted domain,
// an IP address, or "localhost", optionally followed by a port, path, query or fragment.
func looksLikeHost(s string) bool {
	host := s
	if idx := strings.IndexAny(host, "/?#"); idx >= 0 {
		host = host[:idx]
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if net.ParseIP(host) != nil {
		return true
	}
	return strings.Contains(host, ".")
}
