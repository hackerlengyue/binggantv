package model

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// errBookmarkURLMalformed is returned for a URL that cannot be parsed or whose
// canonical form cannot be parsed again. It never repeats the input, which may
// contain plaintext credentials.
var errBookmarkURLMalformed = errors.New("网页地址无效：格式错误")

// BrowserBookmark is one saved page of the built-in web sniffer browser (APTV Ch. 3.6 & 9.4.3).
// Records are keyed by RecordID and ordered by Position; IsRemoved keeps a soft-deleted
// tombstone so a restored backup or iCloud-style sync does not resurrect it.
type BrowserBookmark struct {
	RecordID       string    `json:"recordId"`
	Title          string    `json:"title"`
	URL            string    `json:"url"`
	IconURL        string    `json:"iconUrl,omitempty"`
	Position       float64   `json:"position"`
	IsRemoved      bool      `json:"isRemoved,omitempty"`
	ModifiedAt     time.Time `json:"modifiedAt"`
	IconModifiedAt time.Time `json:"iconModifiedAt,omitempty"`
}

// ValidateBookmarkURL normalizes a bookmark URL for storage. Only http and https pages are
// accepted: control bytes (including CR/LF/NUL) are stripped before parsing, so a URL pasted
// from a browser, a playlist entry or a backup can never smuggle header separators into a
// later request, and javascript:, data: and file: pages are rejected instead of being opened
// with access to the app or the local disk. Backslashes are rejected because browsers treat
// them as slashes while net/url does not, so "https://a.com\@b.com" would otherwise parse to a
// different host than the browser visits. An explicit but empty port and ports outside
// 1-65535 are rejected. Parse failures return a constant error instead of the *url.Error,
// which repeats the raw input and could leak plaintext user:password credentials. The
// returned string is the canonical u.String() form with a lowercase scheme and host (an
// IPv6 zone identifier inside a bracketed literal keeps its case) and no default HTTP(S)
// port. The canonical form is parsed once more before it is returned, so a URL whose
// canonical spelling its own parser rejects (for example an IPv6 zone with non-ASCII
// bytes, which u.String() escapes into a form the zone decoder refuses) is refused here
// instead of failing when it is read back from storage or a backup.
func ValidateBookmarkURL(raw string) (string, error) {
	cleaned := strings.TrimSpace(stripDeepLinkControls(raw))
	if cleaned == "" {
		return "", errors.New("网页地址不能为空")
	}
	if strings.ContainsRune(cleaned, '\\') {
		return "", errors.New("网页地址不能包含反斜杠")
	}
	lower := strings.ToLower(cleaned)
	switch {
	case strings.HasPrefix(lower, "javascript:"):
		return "", errors.New("不支持 javascript: 网页地址")
	case strings.HasPrefix(lower, "data:"):
		return "", errors.New("不支持 data: 网页地址")
	case strings.HasPrefix(lower, "file:"):
		return "", errors.New("不支持 file: 本地文件地址")
	}
	u, err := url.Parse(cleaned)
	if err != nil {
		// Never wrap the *url.Error: its message quotes the raw input, which
		// may contain plaintext user:password credentials.
		return "", errBookmarkURLMalformed
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("仅支持 http/https 网页地址：%q", u.Scheme)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return "", errors.New("网页地址缺少主机名")
	}
	// net/url accepts "example.com:" (no digits after the colon), ":0" and ports
	// above 65535; none of them can address a real page, so reject them here.
	if strings.HasSuffix(u.Host, ":") {
		return "", errors.New("网页地址端口无效")
	}
	if port := u.Port(); port != "" {
		n, convErr := strconv.Atoi(port)
		if convErr != nil || n < 1 || n > 65535 {
			return "", errors.New("网页地址端口无效")
		}
	}
	NormalizeURLSchemeHost(u)
	normalized := u.String()
	// net/url accepts raw non-ASCII bytes in an IPv6 zone identifier but
	// escapes them in the canonical form, which its own zone decoder then
	// rejects. Require the canonical form to parse and validate again so a
	// stored bookmark can always be loaded and re-saved.
	if !canonicalURLRoundTrips(normalized) {
		return "", errBookmarkURLMalformed
	}
	return normalized, nil
}

// canonicalURLRoundTrips reports whether the canonical u.String() form of an
// already-validated URL parses again and is idempotent under re-validation.
// Trailing whitespace exposed after dropping an empty fragment (for example
// "https://example.com/?q=a #") would be trimmed on a second pass and alter the
// query, so reject any canonical output that would change under trimming or
// reparsing. A bracketed IPv6 literal must still be a real address and its zone
// identifier, if any, must stay non-empty ASCII: net/url escapes the zone with
// a stricter escaping mode than it uses to unescape it, so a zone such as "Ä"
// produces a canonical form its own parser rejects ("invalid URL escape \"%C3\"").
func canonicalURLRoundTrips(normalized string) bool {
	if strings.TrimSpace(stripDeepLinkControls(normalized)) != normalized {
		return false
	}
	reparsed, err := url.Parse(normalized)
	if err != nil {
		return false
	}
	NormalizeURLSchemeHost(reparsed)
	if reparsed.String() != normalized {
		return false
	}
	host := reparsed.Host
	if !strings.HasPrefix(host, "[") {
		return true
	}
	closeIdx := strings.IndexByte(host, ']')
	if closeIdx < 0 {
		return false
	}
	hostname := host[1:closeIdx]
	zoneIdx := strings.IndexByte(hostname, '%')
	if zoneIdx < 0 {
		return true
	}
	zone := hostname[zoneIdx+1:]
	if zone == "" {
		return false
	}
	for i := 0; i < len(zone); i++ {
		if zone[i] >= 0x80 {
			return false
		}
	}
	// net/url validates IP literals in current releases; parse explicitly so
	// the zone contract does not depend on that implementation detail.
	_, err = netip.ParseAddr(hostname)
	return err == nil
}

// NormalizeURLSchemeHost lowercases the scheme and host and removes an explicit
// default HTTP or HTTPS port. It leaves the path, query and fragment intact.
func NormalizeURLSchemeHost(u *url.URL) {
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = lowercaseURLHost(u.Host)
	port := u.Port()
	switch {
	case u.Scheme == "http" && strings.TrimLeft(port, "0") == "80",
		u.Scheme == "https" && strings.TrimLeft(port, "0") == "443":
		u.Host = strings.TrimSuffix(u.Host, ":"+port)
	}
}

// lowercaseURLHost lowercases a URL host, except for an IPv6 zone identifier
// inside a bracketed literal: the zone names an interface on the host OS and
// is case-sensitive on some platforms. A percent sign outside brackets is an
// ordinary hostname byte (left over from an escaped "%25") and is lowercased
// with the rest of the host.
func lowercaseURLHost(host string) string {
	if !strings.HasPrefix(host, "[") {
		return strings.ToLower(host)
	}
	closeIdx := strings.IndexByte(host, ']')
	if closeIdx < 0 {
		return strings.ToLower(host)
	}
	if zoneIdx := strings.IndexByte(host[:closeIdx], '%'); zoneIdx >= 0 {
		return strings.ToLower(host[:zoneIdx]) + host[zoneIdx:]
	}
	return strings.ToLower(host)
}
