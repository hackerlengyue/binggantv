package browser

import (
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
)

// MaxTabs is the number of simultaneously open sniffer browser tabs (APTV Ch. 9.4.3).
const MaxTabs = 8

// MaxStreamsPerTab bounds how many candidate streams one tab keeps, so a long-running player
// page that rotates segment URLs cannot grow the collector without limit.
const MaxStreamsPerTab = 64

// StreamKind tells the UI how a detected stream should be offered to the user (APTV Ch. 9.4.3).
type StreamKind string

const (
	// StreamPrimary is the current video source of the page.
	StreamPrimary StreamKind = "primary"
	// StreamBackup is a secondary or segment-level stream kept as a fallback line.
	StreamBackup StreamKind = "backup"
	// StreamAd marks ad, preroll or tracking traffic that should not be offered as a channel.
	StreamAd StreamKind = "ad"
)

// SniffedStream is one media stream discovered while browsing, together with the request
// context needed to play it back (many CDNs require the page as Referer or a specific UA).
type SniffedStream struct {
	URL        string     `json:"url"`
	Referer    string     `json:"referer,omitempty"`
	UserAgent  string     `json:"userAgent,omitempty"`
	PageTitle  string     `json:"pageTitle,omitempty"`
	Format     string     `json:"format"`
	Kind       StreamKind `json:"kind"`
	DetectedAt time.Time  `json:"detectedAt"`
}

// mediaMIMEFormat maps media response MIME types to the stream format they carry.
var mediaMIMEFormat = map[string]string{
	"application/vnd.apple.mpegurl": "hls",
	"application/x-mpegurl":         "hls",
	"application/mpegurl":           "hls",
	"audio/mpegurl":                 "hls",
	"application/dash+xml":          "dash",
	"video/x-flv":                   "flv",
	"video/mp2t":                    "ts",
	"video/mp4":                     "mp4",
	"video/webm":                    "webm",
}

// streamExtFormat maps URL path extensions to the stream format they carry.
var streamExtFormat = map[string]string{
	".m3u8": "hls",
	".mpd":  "dash",
	".flv":  "flv",
	".ts":   "ts",
	".m4s":  "m4s",
	".mp4":  "mp4",
	".webm": "webm",
	".mkv":  "mkv",
	".mov":  "mov",
}

// adSubstrings are matched anywhere in host, path or query. "stat." and "log." are only
// matched as host prefixes so an innocent "catalog." path or "statnews.com" never counts.
var adSubstrings = []string{
	"doubleclick",
	"googlesyndication",
	"adservice",
	"adsystem",
	"/ads/",
	"preroll",
	"tracking",
	"beacon",
	"vast",
	"vmap",
}

// ClassifyStreamURL inspects a URL (and optional response MIME type) and reports the stream
// format, its kind, and whether it is a playable media stream at all. Ad and tracker traffic
// is classified as StreamAd; when it is also a media stream the third result is still true so
// the UI can show it as an ad-labelled source, and non-media ad requests return false.
// Non-media assets (.js, .css, images, fonts, .json, …) and non-web schemes are rejected.
func ClassifyStreamURL(rawURL, mimeType string) (string, StreamKind, bool) {
	trimmed := strings.TrimSpace(stripControlBytes(rawURL))
	if trimmed == "" {
		return "", "", false
	}
	mime := strings.ToLower(strings.TrimSpace(mimeType))
	if idx := strings.IndexByte(mime, ';'); idx >= 0 {
		mime = strings.TrimSpace(mime[:idx])
	}
	mimeFormat, mimeIsMedia := mediaMIMEFormat[mime]

	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", false
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "rtmp", "rtsp":
	default:
		return "", "", false
	}
	host := strings.ToLower(u.Hostname())
	if strings.TrimSpace(host) == "" {
		return "", "", false
	}

	isAd := isAdURL(u, host)

	if scheme == "rtmp" || scheme == "rtsp" {
		if isAd {
			return scheme, StreamAd, true
		}
		return scheme, StreamPrimary, true
	}

	format := ""
	extension := strings.ToLower(pathExtension(u.Path))
	if f, ok := streamExtFormat[extension]; ok {
		format = f
	}
	if format == "" && mimeIsMedia {
		format = mimeFormat
	}
	if format == "" {
		if isAd {
			return "", StreamAd, false
		}
		return "", "", false
	}
	kind := streamKindForFormat(format)
	if isAd {
		kind = StreamAd
	}
	return format, kind, true
}

// pathExtension returns the extension of the final path element, ignoring a trailing slash.
func pathExtension(p string) string {
	return strings.ToLower(extOf(strings.TrimRight(p, "/")))
}

// extOf mirrors path.Ext without importing path (URL paths use '/' only).
func extOf(p string) string {
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		p = p[idx+1:]
	}
	if idx := strings.LastIndexByte(p, '.'); idx > 0 {
		return p[idx:]
	}
	return ""
}

func isAdURL(u *url.URL, host string) bool {
	lower := host + strings.ToLower(u.EscapedPath()) + "?" + strings.ToLower(u.RawQuery)
	for _, marker := range adSubstrings {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return strings.HasPrefix(host, "stat.") || strings.HasPrefix(host, "log.")
}

// streamKindForFormat classifies manifests and full streams as primary and raw segments or
// secondary containers as backup lines.
func streamKindForFormat(format string) StreamKind {
	switch format {
	case "hls", "dash", "flv", "mp4", "rtmp", "rtsp":
		return StreamPrimary
	default:
		return StreamBackup
	}
}

// StreamCollector gathers sniffed streams across tabs of one page: thread-safe, deduplicated
// by normalized URL, insertion-ordered, and bounded by MaxStreamsPerTab.
type StreamCollector struct {
	mu      sync.Mutex
	streams []SniffedStream
	index   map[string]int
}

// NewStreamCollector returns an empty collector.
func NewStreamCollector() *StreamCollector {
	return &StreamCollector{index: make(map[string]int)}
}

// streamPriority ranks how much a stream is worth keeping when the collector is full:
// primary manifests (HLS/DASH) can play the page's channel, other primaries are usable
// media, backup lines are only fallbacks, and ad/tracking traffic is disposable.
func streamPriority(s SniffedStream) int {
	switch s.Kind {
	case StreamPrimary:
		switch s.Format {
		case "hls", "dash":
			return 3
		}
		return 2
	case StreamBackup:
		return 1
	case StreamAd:
		return 0
	}
	return 0
}

// evictLowerPriority frees one slot for incoming when it outranks the least valuable
// collected stream. It drops the oldest entry of the lowest priority (ads first, then
// backup segments) so a primary manifest discovered after a flood of `.ts` or ad traffic
// is still offered as a channel.
func (c *StreamCollector) evictLowerPriority(incoming SniffedStream) bool {
	victim := -1
	victimPriority := streamPriority(incoming)
	for i := range c.streams {
		if p := streamPriority(c.streams[i]); p < victimPriority {
			victim = i
			victimPriority = p
		}
	}
	if victim < 0 {
		return false
	}
	delete(c.index, normalizeStreamKey(c.streams[victim].URL))
	c.streams = append(c.streams[:victim], c.streams[victim+1:]...)
	for key, idx := range c.index {
		if idx > victim {
			c.index[key] = idx - 1
		}
	}
	return true
}

// Add records s unless its URL is already collected. A duplicate that arrives as StreamPrimary
// upgrades an earlier StreamBackup entry (and fills any empty context fields); Add reports
// whether the collector changed. When MaxStreamsPerTab streams are held, a new stream
// replaces the oldest entry of lower priority (ads, then backup segments) so a primary
// manifest is never dropped because an ad or segment flood filled the collector; otherwise
// it is dropped.
func (c *StreamCollector) Add(s SniffedStream) bool {
	if c == nil {
		return false
	}
	rawURL := strings.TrimSpace(stripControlBytes(s.URL))
	if rawURL == "" {
		return false
	}
	s.URL = rawURL
	// Context fields come from page scripts and iframe messages, so strip header/log
	// injection bytes before they are stored or later replayed into HTTP requests.
	s.Referer = strings.TrimSpace(stripControlBytes(s.Referer))
	s.UserAgent = strings.TrimSpace(stripControlBytes(s.UserAgent))
	s.PageTitle = strings.TrimSpace(stripControlBytes(s.PageTitle))
	key := normalizeStreamKey(rawURL)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.index == nil {
		c.index = make(map[string]int)
	}
	if idx, exists := c.index[key]; exists {
		existing := &c.streams[idx]
		changed := false
		if existing.Kind != StreamPrimary && s.Kind == StreamPrimary {
			existing.Kind = StreamPrimary
			changed = true
		}
		if existing.Format == "" && s.Format != "" {
			existing.Format = s.Format
			changed = true
		}
		if existing.Referer == "" && s.Referer != "" {
			existing.Referer = s.Referer
			changed = true
		}
		if existing.UserAgent == "" && s.UserAgent != "" && s.UserAgent != existing.UserAgent {
			existing.UserAgent = s.UserAgent
			changed = true
		}
		if existing.PageTitle == "" && s.PageTitle != "" {
			existing.PageTitle = s.PageTitle
			changed = true
		}
		return changed
	}
	if len(c.streams) >= MaxStreamsPerTab && !c.evictLowerPriority(s) {
		return false
	}
	c.index[key] = len(c.streams)
	c.streams = append(c.streams, s)
	return true
}

// List returns a copy of the collected streams in insertion order.
func (c *StreamCollector) List() []SniffedStream {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]SniffedStream, len(c.streams))
	copy(out, c.streams)
	return out
}

// Count returns how many streams are currently collected.
func (c *StreamCollector) Count() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.streams)
}

// Clear drops every collected stream.
func (c *StreamCollector) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.streams = nil
	c.index = make(map[string]int)
}

// normalizeStreamKey canonicalizes a URL for deduplication: scheme, host and default port
// casing are normalized while the path and query are preserved (they can be case-sensitive
// or carry signed tokens).
func normalizeStreamKey(raw string) string {
	u, err := url.Parse(strings.TrimSpace(stripControlBytes(raw)))
	if err != nil {
		return strings.TrimSpace(raw)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	return u.String()
}

// SnifferPreloadScript returns the JavaScript injected through MyGo's
// PageOptions.PreloadScript with PreloadAllFrames enabled. It wraps fetch, XHR, the
// HTMLMediaElement src setter, setAttribute and a MutationObserver, appends every discovered
// URL to a bounded window.__kankanSniffed array (max 128), and forwards iframe discoveries to
// the top frame with postMessage. Every discovered URL is resolved against the observing
// frame's document.baseURI, and fetch/XHR also report the final response URL plus its
// Content-Type so extensionless HLS/DASH endpoints can be classified in Go. Every hook is
// wrapped in try/catch and the script never throws, so it cannot break a page it is injected
// into.
func SnifferPreloadScript() string {
	return snifferPreloadScript
}

// DrainSniffedJS returns a JavaScript expression for Page.Eval that returns the newly captured
// items as a JSON string and empties window.__kankanSniffed. It relies only on the page's own
// globals, so it works with PageOptions.Untrusted set and needs no trusted Go binding.
// The page controls the buffer, so the expression caps both the item count (128) and the
// serialized size (~256 KiB) before handing anything back to the Go backend.
func DrainSniffedJS() string {
	return drainSniffedJS
}

const drainSniffedJS = `(function () {
  try {
    var items = [];
    if (Object.prototype.toString.call(window.__kankanSniffed) === "[object Array]") {
      items = window.__kankanSniffed.slice(0, 128);
    }
    window.__kankanSniffed = [];
    var MAX_CHARS = 262144;
    var total = 0;
    var parts = [];
    for (var i = 0; i < items.length; i++) {
      var encoded;
      try {
        encoded = JSON.stringify(items[i]);
      } catch (e) {
        continue;
      }
      if (typeof encoded !== "string") { continue; }
      if (total + encoded.length > MAX_CHARS) { break; }
      total += encoded.length + 1;
      parts.push(encoded);
    }
    return "[" + parts.join(",") + "]";
  } catch (e) {
    return "[]";
  }
})()`

// sniffedItem is one raw entry drained from window.__kankanSniffed.
type sniffedItem struct {
	URL      string `json:"url"`
	Mime     string `json:"mime"`
	MimeType string `json:"mimeType"`
	Source   string `json:"source"`
}

func (it sniffedItem) mime() string {
	if strings.TrimSpace(it.Mime) != "" {
		return it.Mime
	}
	return it.MimeType
}

// ParseSniffedJSON takes the JSON string returned by DrainSniffedJS and turns it into
// classified SniffedStream values. Relative URLs are resolved against pageURL, every candidate
// goes through ClassifyStreamURL, non-media and tracking-only entries are dropped, and
// duplicate URLs are emitted once (a primary classification wins over a backup one).
func ParseSniffedJSON(rawJSON, pageURL, pageTitle, userAgent string) []SniffedStream {
	out := make([]SniffedStream, 0)
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" || trimmed == "[]" {
		return out
	}
	// Reject oversized captures before json.Unmarshal: an untrusted page otherwise decides
	// how much memory the Go backend must allocate to decode its sniffed buffer.
	if len(trimmed) > 512<<10 {
		return out
	}
	var items []sniffedItem
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return out
	}
	if len(items) == 0 {
		return out
	}

	pageURL = strings.TrimSpace(stripControlBytes(pageURL))
	pageTitle = strings.TrimSpace(stripControlBytes(pageTitle))
	userAgent = strings.TrimSpace(stripControlBytes(userAgent))
	base, baseErr := url.Parse(pageURL)
	now := time.Now()
	seen := make(map[string]int, len(items))
	for _, item := range items {
		rawURL := strings.TrimSpace(stripControlBytes(item.URL))
		if rawURL == "" {
			continue
		}
		if baseErr == nil && base != nil {
			if ref, err := url.Parse(rawURL); err == nil {
				rawURL = base.ResolveReference(ref).String()
			}
		}
		format, kind, ok := ClassifyStreamURL(rawURL, item.mime())
		if !ok {
			continue
		}
		stream := SniffedStream{
			URL:        rawURL,
			Referer:    pageURL,
			UserAgent:  userAgent,
			PageTitle:  pageTitle,
			Format:     format,
			Kind:       kind,
			DetectedAt: now,
		}
		key := normalizeStreamKey(rawURL)
		if idx, dup := seen[key]; dup {
			if out[idx].Kind != StreamPrimary && kind == StreamPrimary {
				out[idx].Kind = StreamPrimary
			}
			continue
		}
		seen[key] = len(out)
		out = append(out, stream)
	}
	return out
}

// stripControlBytes removes C0 control bytes (0x00–0x1F) and DEL (0x7F) while leaving bytes
// >= 0x80 untouched, so URLs from page scripts and iframe messages cannot carry header or
// log-injection bytes into stored values.
func stripControlBytes(s string) string {
	i := 0
	for i < len(s) && s[i] >= 0x20 && s[i] != 0x7f {
		i++
	}
	if i == len(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	b.WriteString(s[:i])
	for ; i < len(s); i++ {
		if c := s[i]; c >= 0x20 && c != 0x7f {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// snifferPreloadScript is injected before every page script (and every frame when
// PreloadAllFrames is set). It only records candidate URLs; classification happens in Go.
const snifferPreloadScript = `(function () {
  "use strict";
  try {
    if (window.__kankanSnifferInstalled) { return; }
    window.__kankanSnifferInstalled = true;
    var MAX_ITEMS = 128;
    var MAX_URL_LEN = 8192;

    function getBuffer() {
      try {
        if (Object.prototype.toString.call(window.__kankanSniffed) !== "[object Array]") {
          window.__kankanSniffed = [];
        }
        return window.__kankanSniffed;
      } catch (e) {
        return [];
      }
    }

    // absoluteURL resolves value against this frame's document.baseURI. Child
    // frames post discoveries to the top frame, so a relative URL must be made
    // absolute here, in the frame that observed it, before it leaves the frame;
    // otherwise the top frame's URL would be used and the stream would point at
    // the wrong origin. Non-string, empty and unparsable values are returned
    // unchanged so the Go-side fallback still applies.
    function absoluteURL(value) {
      try {
        if (typeof value !== "string") { return value; }
        var raw = value.trim();
        if (!raw) { return raw; }
        // Fragment-only references (seek hints such as "#t=10") are not stream
        // candidates; leave them untouched so the existing filter drops them.
        if (raw.charAt(0) === "#") { return raw; }
        var base = "";
        try {
          if (typeof document !== "undefined" && document && typeof document.baseURI === "string") {
            base = document.baseURI;
          }
        } catch (e1) { base = ""; }
        if (!base) {
          try {
            if (window.location && typeof window.location.href === "string") { base = window.location.href; }
          } catch (e2) { base = ""; }
        }
        if (!base) { return raw; }
        return new URL(raw, base).href;
      } catch (e) {
        return typeof value === "string" ? value.trim() : value;
      }
    }

    // isMediaMime reports whether a Content-Type names a playable stream. An
    // extensionless endpoint may answer a probe with text/plain,
    // application/octet-stream or text/html first and only reveal its real
    // HLS/DASH type on a later response; that later media type must win.
    //
    // The accepted set mirrors the Go-side mediaMIMEFormat table exactly. A MIME
    // type outside it is discarded by ClassifyStreamURL, so it must not count as
    // media here either: audio/mpeg (or any other audio/* or video/* the Go
    // classifier does not map) would otherwise lock the entry and hide a later
    // HLS/DASH/MP4/FLV/TS response that the collector would accept.
    function isMediaMime(value) {
      if (typeof value !== "string") { return false; }
      var v = value.toLowerCase();
      // Content-Type parameters ("; charset=utf-8") are not part of the type.
      var semi = v.indexOf(";");
      if (semi >= 0) { v = v.slice(0, semi); }
      v = v.replace(/^\s+|\s+$/g, "");
      switch (v) {
        case "application/vnd.apple.mpegurl":
        case "application/x-mpegurl":
        case "application/mpegurl":
        case "audio/mpegurl":
        case "application/dash+xml":
        case "video/x-flv":
        case "video/mp2t":
        case "video/mp4":
        case "video/webm":
          return true;
        default:
          return false;
      }
    }

    function remember(url, mime, source) {
      try {
        if (typeof url !== "string") { return; }
        var value = url.trim();
        if (!value || value.length > MAX_URL_LEN) { return; }
        value = absoluteURL(value);
        if (typeof value !== "string" || !value || value.length > MAX_URL_LEN) { return; }
        var lower = value.toLowerCase();
        if (lower.indexOf("javascript:") === 0 || lower.indexOf("data:") === 0 || lower.indexOf("blob:") === 0) { return; }
        if (value.charAt(0) === "#") { return; }
        var buffer = getBuffer();
        for (var i = 0; i < buffer.length; i++) {
          if (buffer[i] && buffer[i].url === value) {
            // A response-header report may be the first one that knows the MIME
            // type; upgrade the existing entry instead of discarding the hint.
            // A recognized media type always replaces an empty or non-media
            // guess (text/plain, application/octet-stream, text/html, ...) so an
            // earlier non-media response cannot hide an extensionless
            // HLS/DASH stream; a media type already recorded is never
            // downgraded by later HTML/error responses.
            if (typeof mime === "string" && mime) {
              if (!buffer[i].mime || (isMediaMime(mime) && !isMediaMime(buffer[i].mime))) {
                buffer[i].mime = mime;
              }
            }
            return;
          }
        }
        buffer.push({
          url: value,
          mime: typeof mime === "string" ? mime : "",
          source: typeof source === "string" ? source : "",
          at: Date.now()
        });
        while (buffer.length > MAX_ITEMS) { buffer.shift(); }
      } catch (e) {}
    }

    function report(url, mime, source) {
      var resolved = absoluteURL(url);
      remember(resolved, mime, source);
      try {
        if (window.top && window.top !== window && window.top.postMessage) {
          window.top.postMessage({
            __kankanSniff: {
              url: typeof resolved === "string" ? resolved : String(resolved == null ? "" : resolved),
              mime: String(mime || ""),
              source: String(source || "")
            }
          }, "*");
        }
      } catch (e) {}
    }

    try {
      window.addEventListener("message", function (event) {
        try {
          var data = event && event.data;
          if (!data || typeof data !== "object" || !data.__kankanSniff) { return; }
          var item = data.__kankanSniff;
          remember(item.url, item.mime, item.source || "frame");
        } catch (e) {}
      }, false);
    } catch (e) {}

    try {
      var originalFetch = window.fetch;
      if (typeof originalFetch === "function") {
        window.fetch = function (input) {
          var requestURL = "";
          try {
            var target = typeof input === "string" ? input : (input && input.url);
            if (target) {
              requestURL = absoluteURL(target);
              report(requestURL, "", "fetch");
            }
          } catch (e) {}
          var result = originalFetch.apply(this, arguments);
          try {
            // Extensionless stream endpoints (/api/live/stream?id=123) are only
            // identifiable as HLS/DASH through the response Content-Type. Observe
            // the response without altering the promise handed to the page.
            if (result && typeof result.then === "function") {
              result.then(function (response) {
                try {
                  if (!response) { return; }
                  var finalURL = response.url || requestURL;
                  var contentType = "";
                  try {
                    if (response.headers && typeof response.headers.get === "function") {
                      contentType = response.headers.get("content-type") || "";
                    }
                  } catch (e1) {}
                  if (finalURL || contentType) { report(finalURL, contentType, "fetch.response"); }
                } catch (e2) {}
              }, function () {});
            }
          } catch (e) {}
          return result;
        };
      }
    } catch (e) {}

    try {
      var xhrProto = window.XMLHttpRequest && window.XMLHttpRequest.prototype;
      if (xhrProto && typeof xhrProto.open === "function") {
        var originalOpen = xhrProto.open;
        xhrProto.open = function (method, url) {
          try {
            var target = typeof url === "string" ? url : (url == null ? "" : String(url));
            var resolved = absoluteURL(target);
            report(resolved, "", "xhr");
            var xhr = this;
            if (xhr && !xhr.__kankanXhrHooked) {
              xhr.__kankanXhrHooked = true;
              if (typeof xhr.addEventListener === "function") {
                // HEADERS_RECEIVED (>= 2) exposes the final response URL and the
                // Content-Type header even for URLs without a media extension.
                xhr.addEventListener("readystatechange", function () {
                  try {
                    var state = xhr.__kankanXhrState;
                    if (!state || state.reported || xhr.readyState < 2) { return; }
                    state.reported = true;
                    var finalURL = "";
                    try { finalURL = xhr.responseURL || state.url || ""; } catch (e1) {}
                    var contentType = "";
                    try {
                      if (typeof xhr.getResponseHeader === "function") {
                        contentType = xhr.getResponseHeader("content-type") || "";
                      }
                    } catch (e2) {}
                    if (finalURL || contentType) { report(finalURL, contentType, "xhr.response"); }
                  } catch (e3) {}
                }, false);
              }
            }
            if (xhr) { xhr.__kankanXhrState = { url: resolved, reported: false }; }
          } catch (e) {}
          return originalOpen.apply(this, arguments);
        };
      }
    } catch (e) {}

    try {
      var mediaProto = window.HTMLMediaElement && window.HTMLMediaElement.prototype;
      if (mediaProto) {
        var srcDescriptor = Object.getOwnPropertyDescriptor(mediaProto, "src");
        if (srcDescriptor && typeof srcDescriptor.get === "function" && typeof srcDescriptor.set === "function") {
          Object.defineProperty(mediaProto, "src", {
            configurable: true,
            enumerable: srcDescriptor.enumerable,
            get: function () { return srcDescriptor.get.call(this); },
            set: function (value) {
              try { if (typeof value === "string") { report(value, "", "media.src"); } } catch (e) {}
              return srcDescriptor.set.call(this, value);
            }
          });
        }
      }
    } catch (e) {}

    try {
      var elementProto = window.Element && window.Element.prototype;
      if (elementProto && typeof elementProto.setAttribute === "function") {
        var originalSetAttribute = elementProto.setAttribute;
        elementProto.setAttribute = function (name, value) {
          try {
            if (typeof name === "string" && name.toLowerCase() === "src" && this && this.tagName) {
              var tag = String(this.tagName).toLowerCase();
              if (tag === "video" || tag === "audio" || tag === "source") {
                report(value, this.type || "", "setAttribute");
              }
            }
          } catch (e) {}
          return originalSetAttribute.apply(this, arguments);
        };
      }
    } catch (e) {}

    function reportMediaElement(node) {
      try {
        if (!node || node.nodeType !== 1) { return; }
        var tag = String(node.tagName || "").toLowerCase();
        if (tag !== "video" && tag !== "audio" && tag !== "source") { return; }
        var src = node.currentSrc || node.src || node.getAttribute("src");
        if (src) { report(src, node.type || "", "dom"); }
      } catch (e) {}
    }

    function scanMedia(root) {
      try {
        if (!root) { return; }
        reportMediaElement(root);
        if (typeof root.querySelectorAll !== "function") { return; }
        var nodes = root.querySelectorAll("video, audio, source");
        for (var i = 0; i < nodes.length; i++) { reportMediaElement(nodes[i]); }
      } catch (e) {}
    }

    try {
      if (window.MutationObserver && document && document.documentElement) {
        var observer = new MutationObserver(function (mutations) {
          for (var i = 0; i < mutations.length; i++) {
            var mutation = mutations[i];
            if (mutation.type === "attributes") {
              // The target is the element whose src attribute changed; inspect it directly
              // instead of running querySelectorAll over the whole document per mutation.
              reportMediaElement(mutation.target);
              continue;
            }
            var added = mutation.addedNodes;
            if (!added) { continue; }
            for (var j = 0; j < added.length; j++) {
              var node = added[j];
              // Text and comment nodes have no tagName and no querySelectorAll.
              if (!node || node.nodeType !== 1) { continue; }
              scanMedia(node);
            }
          }
        });
        observer.observe(document.documentElement, {
          childList: true,
          subtree: true,
          attributes: true,
          attributeFilter: ["src"]
        });
      }
      if (document.readyState === "loading") {
        document.addEventListener("DOMContentLoaded", function () { scanMedia(document); }, false);
      } else {
        scanMedia(document);
      }
    } catch (e) {}
  } catch (e) {}
})();`
