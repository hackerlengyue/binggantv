package source

import (
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/MoeForge/moego/regexp"
)

const DefaultUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15"

// DefaultHTTPClient returns a configured HTTP client for live-TV source fetching.
func DefaultHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &http.Client{Timeout: timeout}
}

// ParseCustomHeaders parses APTV-style custom headers ("Name=Value" separated by newline or ';').
func ParseCustomHeaders(raw string) map[string]string {
	out := make(map[string]string)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	replacer := strings.NewReplacer("\r\n", "\n", ";", "\n")
	for _, line := range strings.Split(replacer.Replace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			// Fallback to ':' if user typed standard HTTP header notation.
			k, v, ok = strings.Cut(line, ":")
		}
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" {
			out[k] = v
		}
	}
	return out
}

// ApplyHeaders merges defaults and config-level headers onto an HTTP request.
func ApplyHeaders(req *http.Request, headers map[string]string, fallbackUA string) {
	if fallbackUA == "" {
		fallbackUA = DefaultUserAgent
	}
	req.Header.Set("User-Agent", fallbackUA)
	req.Header.Set("Accept", "*/*")
	for k, v := range headers {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		req.Header.Set(k, strings.TrimSpace(v))
	}
}

// URLKind represents the auto-detected source type when a user pastes a URL.
type URLKind string

const (
	URLKindRemote        URLKind = "remote"
	URLKindXtreamList    URLKind = "xtream_playlist"
	URLKindXtreamChannel URLKind = "xtream_channel"
	URLKindSingleChannel URLKind = "single_channel"
)

// URLDetection holds auto-detected URL classification and prefill credentials.
type URLDetection struct {
	Kind      URLKind
	ServerURL string
	Username  string
	Password  string
	Title     string
}

var reXtreamLivePath = regexp.MustCompile(`^/live/([^/]+)/([^/]+)/([^/]+)$`)

// DetectURL inspects a pasted URL to replicate APTV's smart import decision tree.
func DetectURL(rawURL string) URLDetection {
	raw := strings.TrimSpace(rawURL)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return URLDetection{Kind: URLKindRemote}
	}

	schemeLower := strings.ToLower(u.Scheme)
	// Non-HTTP stream protocols are always single channels.
	if schemeLower == "rtsp" || schemeLower == "rtmp" || schemeLower == "rtmps" || schemeLower == "rtp" || schemeLower == "udp" {
		return URLDetection{
			Kind:  URLKindSingleChannel,
			Title: guessTitleFromURL(u),
		}
	}

	serverBase := u.Scheme + "://" + u.Host
	cleanPath := path.Clean(u.Path)

	// 1. Xtream get.php?username=...&password=...
	if strings.HasSuffix(strings.ToLower(cleanPath), "/get.php") || strings.EqualFold(cleanPath, "get.php") {
		q := u.Query()
		user := strings.TrimSpace(q.Get("username"))
		pass := strings.TrimSpace(q.Get("password"))
		if user != "" && pass != "" {
			return URLDetection{
				Kind:      URLKindXtreamList,
				ServerURL: serverBase,
				Username:  user,
				Password:  pass,
				Title:     u.Host,
			}
		}
	}

	// 2. Xtream single channel: /live/{user}/{pass}/{stream_id}.ts|.m3u8
	if m := reXtreamLivePath.FindStringSubmatch(cleanPath); len(m) == 4 {
		return URLDetection{
			Kind:      URLKindXtreamChannel,
			ServerURL: serverBase,
			Username:  m[1],
			Password:  m[2],
			Title:     u.Host,
		}
	}

	// 3. Direct single media stream extension (.ts, .flv, .mp4, .mkv; note .m3u8 can be a single HLS stream).
	ext := strings.ToLower(path.Ext(cleanPath))
	switch ext {
	case ".ts", ".flv", ".mp4", ".mkv", ".m3u8":
		return URLDetection{
			Kind:  URLKindSingleChannel,
			Title: guessTitleFromURL(u),
		}
	}

	return URLDetection{
		Kind:  URLKindRemote,
		Title: guessTitleFromURL(u),
	}
}

func guessTitleFromURL(u *url.URL) string {
	base := path.Base(u.Path)
	if base != "" && base != "." && base != "/" {
		if ext := path.Ext(base); ext != "" {
			base = strings.TrimSuffix(base, ext)
		}
		if base != "" {
			return base
		}
	}
	return u.Host
}
