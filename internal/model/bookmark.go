package model

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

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
// different host than the browser visits. The returned string is the canonical u.String() form
// with a lowercase scheme and host and no default HTTP(S) port.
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
		return "", fmt.Errorf("网页地址无效：%w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("仅支持 http/https 网页地址：%q", u.Scheme)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return "", errors.New("网页地址缺少主机名")
	}
	NormalizeURLSchemeHost(u)
	return u.String(), nil
}

// NormalizeURLSchemeHost lowercases the scheme and host and removes an explicit
// default HTTP or HTTPS port. It leaves the path, query and fragment intact.
func NormalizeURLSchemeHost(u *url.URL) {
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	port := u.Port()
	switch {
	case u.Scheme == "http" && strings.TrimLeft(port, "0") == "80",
		u.Scheme == "https" && strings.TrimLeft(port, "0") == "443":
		u.Host = strings.TrimSuffix(u.Host, ":"+port)
	}
}
