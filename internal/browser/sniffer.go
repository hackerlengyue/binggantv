package browser

import (
	"crypto/rand"
	"encoding/hex"
	stdjson "encoding/json"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"binggantv/internal/model"
	"binggantv/internal/netx"

	"github.com/MoeForge/moego/json"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// MaxTabs is the number of simultaneously open sniffer browser tabs (APTV Ch. 9.4.3).
const MaxTabs = 8

// MaxStreamsPerTab bounds how many candidate streams one tab keeps, so a long-running player
// page that rotates segment URLs cannot grow the collector without limit.
const MaxStreamsPerTab = 64

// The preload keeps at most 128 iframe identities, plus the top document.
const maxStreamFrameOwners = 129

// SnifferDrainPayloadLimit is the largest raw drain response Go will parse.
const SnifferDrainPayloadLimit = 512 << 10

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
	MediaMode   string     `json:"mediaMode,omitempty"`
	DurationSec float64    `json:"durationSec,omitempty"`
	AudioURL    string     `json:"audioURL,omitempty"`
	Quality     string     `json:"quality,omitempty"`
	SiteID      string     `json:"siteID,omitempty"`
	MediaID     string     `json:"mediaID,omitempty"`
	URL         string     `json:"url"`
	Referer     string     `json:"referer,omitempty"`
	UserAgent   string     `json:"userAgent,omitempty"`
	PageTitle   string     `json:"pageTitle,omitempty"`
	Format      string     `json:"format"`
	Kind        StreamKind `json:"kind"`
	DetectedAt  time.Time  `json:"detectedAt"`
	frame       string
	frameEpoch  uint64
	// frameReg is the top window's monotonic registration token for the frame that produced this
	// capture. A frame ID evicted and registered again under another origin is a different owner
	// even when its frame ID, URL and epoch match, so captures may never share an owner slot or a
	// dedup/suppression key on the frame ID alone.
	frameReg uint64
	// topFrame carries streams()'s explicit classification of a capture the top document itself
	// made. Ownership must never be inferred from an empty frame ID: an untagged capture (neither
	// "top" nor a frame ID) has no verified scope and must not be able to replace an iframe's.
	topFrame        bool
	hint            bool
	domTimeline     bool
	suppressed      bool
	episodeMismatch bool
	// episodeStale marks an authoritative retraction made after the route's own
	// resolved CID contradicted the capture's recorded CID. The capture's prior
	// confirmation was based on that superseded CID, so the retraction retires it
	// even when the collector still holds it as confirmed.
	episodeStale bool
	// confirmed reports that the preload matched this site.playurl capture to the current
	// route through an explicit request or response episode ID. Only such a capture may
	// clear an episode-mismatch block; a route-derived fallback media ID never confirms.
	confirmed   bool
	omitReferer bool
	refPolicy   string
	pageOrigin  string
	// frameOrigin is the security scope of the frame that requested the stream: the top page's
	// own origin for a top-frame capture, the browser-reported origin of a verified iframe, and ""
	// for an opaque (sandboxed) or unverified subframe. An empty value never stands for the page
	// here: an opaque frame must not inherit the top page's reach over local and LAN targets.
	frameOrigin string
	// unverifiedFrame marks a capture that streams() emitted for a subframe whose origin the
	// browser never reported, so frameOrigin is "" and no Referer fallback may stand in for it.
	// A directly constructed SniffedStream leaves both this flag and frameOrigin unset, which
	// keeps its caller-supplied Referer as its page context.
	unverifiedFrame bool
	// opaqueAncestor is set when any intermediate frame ancestor between the
	// requesting subframe and the top document is opaque or unverifiable.
	opaqueAncestor bool
	// crossSiteAncestor is set when any intermediate frame ancestor between the
	// requesting subframe and the top document has a valid origin that is
	// schemefully cross-site to the top document (RFC 6265bis §5.2.1). It affects
	// SameSite cookie evaluation but does not strip a verified frame's own Origin.
	crossSiteAncestor bool
	chapter        bool
}

// PlaybackContext returns the saved Referer and revalidates the companion URL
// independently of that header, which a document's referrer policy can omit.
// Both the top page and the requesting frame must be able to reach the stream: a capture
// relayed from an opaque or unverified subframe keeps no playback context for a target the
// page alone could reach, so this can never promote such a frame back to the page's Referer.
func (s SniffedStream) PlaybackContext() (referer, audio string) {
	page := s.pageOrigin
	if page == "" {
		page = s.Referer
	}
	frame := ""
	switch {
	case s.unverifiedFrame:
		// An opaque or unverified subframe has no frame scope at all; its Referer must never
		// stand in for one.
	case s.frameOrigin != "":
		frame = s.frameOrigin
	default:
		// Every capture streams() emits catches one of the branches above, so this fallback
		// can only serve a SniffedStream a Go caller built directly: its Referer is the
		// caller-supplied page context and may stand in for the frame without handing an
		// unverified iframe the page's reach.
		frame = s.Referer
	}
	if !SniffTargetAllowed(page, s.URL) || !SniffTargetAllowed(frame, s.URL) {
		return "", ""
	}
	audio = SafeAudioURL(page, frame, s.AudioURL)
	if audio == s.URL {
		audio = ""
	}
	if !s.omitReferer {
		referer = mediaRefererForTargets(s.Referer, s.refPolicy, s.URL, audio)
	}
	return referer, audio
}

// PlaybackOrigin returns the verified HTTP(S) Origin header value
// (<scheme>://<host>[:<port>]) for a cross-origin sniffed stream, or "" when
// the stream is same-origin, the requesting frame is opaque/unverified, or the
// target fails SSRF reachability checks. Per Fetch/CORS rules, cross-origin
// requests still send Origin even when Referrer-Policy omits Referer.
func (s SniffedStream) PlaybackOrigin() string {
	if s.unverifiedFrame || s.opaqueAncestor {
		return ""
	}
	page := s.pageOrigin
	if page == "" {
		page = s.Referer
	}
	frame := s.frameOrigin
	if frame == "" {
		frame = s.Referer
	}
	if !SniffTargetAllowed(page, s.URL) || !SniffTargetAllowed(frame, s.URL) {
		return ""
	}
	reqOrigin, ok := serializedOrigin(frame)
	if !ok || strings.IndexFunc(reqOrigin, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return ""
	}
	crossOrigin := false
	if targetOrigin, ok := serializedOrigin(s.URL); ok && targetOrigin != reqOrigin {
		crossOrigin = true
	}
	if !crossOrigin {
		audio := SafeAudioURL(page, frame, s.AudioURL)
		if audio != "" && audio != s.URL {
			if audioOrigin, ok := serializedOrigin(audio); ok && audioOrigin != reqOrigin {
				crossOrigin = true
			}
		}
	}
	if !crossOrigin {
		return ""
	}
	return reqOrigin
}

func cookieSchemefulSite(rawOrigin string) (scheme, site string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(rawOrigin))
	if err != nil {
		return "", "", false
	}
	scheme = strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", "", false
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" {
		return "", "", false
	}
	if net.ParseIP(host) != nil {
		return scheme, host, true
	}
	if etld, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil && etld != "" {
		return scheme, etld, true
	}
	return scheme, host, true
}

// CookieContext returns the verified top-level document origin and requesting
// frame origin for SameSite cookie evaluation, plus whether the requesting
// frame or any intermediate ancestor is opaque, unverified, or cross-site to
// the top-level document per RFC 6265bis §5.2.1.
func (s SniffedStream) CookieContext() (pageOrigin, frameOrigin string, opaqueFrame bool) {
	if s.unverifiedFrame || s.opaqueAncestor || s.crossSiteAncestor {
		return s.pageOrigin, "", true
	}
	page := s.pageOrigin
	if page == "" {
		page = s.Referer
	}
	frame := s.frameOrigin
	if frame == "" {
		frame = page
	}
	return page, frame, false
}

// verifiedFrameScope reports whether the stream carries a frame scope the browser itself
// reported. A capture streams() emitted without one is explicitly marked unverified, while a
// directly constructed SniffedStream has neither marker and keeps its caller-supplied context.
func (s SniffedStream) verifiedFrameScope() bool {
	return !s.unverifiedFrame && s.frameOrigin != ""
}

// mediaMIMEFormat maps media response MIME types to the stream format they carry.
var mediaMIMEFormat = map[string]string{
	"application/vnd.apple.mpegurl": "hls",
	"application/x-mpegurl":         "hls",
	"application/mpegurl":           "hls",
	"audio/mpegurl":                 "hls",
	"audio/x-mpegurl":               "hls",
	"application/dash+xml":          "dash",
	"video/x-flv":                   "flv",
	"video/flv":                     "flv",
	"flv-application/octet-stream":  "flv",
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
	if strings.ContainsRune(trimmed, '\\') {
		// A browser reads a backslash in the authority as a slash while net/url keeps it there,
		// so "http://127.0.0.1\@evil.example/live.m3u8" names two different hosts depending on
		// who parses it. No reading of such a URL is safe, so it is never a stream.
		return "", "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", false
	}
	return classifyParsedStreamURL(u, mimeType)
}

func classifyParsedStreamURL(u *url.URL, mimeType string) (string, StreamKind, bool) {
	if u == nil {
		return "", "", false
	}
	mime := strings.ToLower(strings.TrimSpace(mimeType))
	if idx := strings.IndexByte(mime, ';'); idx >= 0 {
		mime = strings.TrimSpace(mime[:idx])
	}
	mimeFormat, mimeIsMedia := mediaMIMEFormat[mime]

	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "rtmp", "rtmps", "rtsp", "rtsps":
	default:
		return "", "", false
	}
	host := strings.ToLower(u.Hostname())
	if strings.TrimSpace(host) == "" {
		return "", "", false
	}

	isAd := isAdURL(u, host)

	if scheme != "http" && scheme != "https" {
		if isAd {
			return scheme, StreamAd, true
		}
		return scheme, StreamPrimary, true
	}

	if mime == "text/html" || mime == "application/xhtml+xml" {
		if isAd {
			return "", StreamAd, false
		}
		return "", "", false
	}
	format := streamExtFormat[pathExtension(u.Path)]
	if format == "" && mimeIsMedia {
		format = mimeFormat
	}
	if format == "" {
		format = queryStreamFormat(u.RawQuery, mime == "binary/octet-stream" || mime == "application/octet-stream")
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

// pathExtension reads the final decoded path element, ignoring trailing slashes and matrix parameters.
func pathExtension(p string) string {
	p = strings.TrimRight(p, "/")
	p = p[strings.LastIndexByte(p, '/')+1:]
	p, _, _ = strings.Cut(p, ";")
	if idx := strings.LastIndexByte(p, '.'); idx > 0 {
		return strings.ToLower(p[idx:])
	}
	return ""
}

func queryStreamFormat(query string, binary bool) string {
	for pair := range strings.SplitSeq(query, "&") {
		key, value, hasValue := strings.Cut(pair, "=")
		if !hasValue {
			// Some endpoints encode the entire key=value pair.
			decoded, err := url.QueryUnescape(key)
			if err != nil {
				continue
			}
			key, value, hasValue = strings.Cut(decoded, "=")
			if !hasValue {
				continue
			}
		} else {
			decoded, err := url.QueryUnescape(value)
			if err != nil {
				continue
			}
			value = decoded
		}
		value = strings.TrimSpace(value)
		// An embedded URL can only have a media extension if its decoded
		// path contains a dot. Keep percent-encoded dots eligible.
		if strings.IndexByte(value, '.') >= 0 || strings.IndexByte(value, '%') >= 0 {
			if embedded, err := url.Parse(value); err == nil {
				if format := streamExtFormat[pathExtension(embedded.Path)]; format != "" {
					return format
				}
			}
		}
		key, _ = url.QueryUnescape(key)
		key = strings.ToLower(key)
		if key == "mime_type" || key == "content_type" || key == "format" || binary {
			switch key {
			case "format", "type", "mime", "mime_type", "content_type":
				hint := strings.ReplaceAll(strings.ToLower(value), "video_", "video/")
				if format := mediaMIMEFormat[hint]; format != "" {
					return format
				}
				if hint == "hls" || hint == "dash" {
					return hint
				}
				if format := streamExtFormat["."+hint]; format != "" {
					return format
				}
			}
		}
	}
	return ""
}

func isAdURL(u *url.URL, host string) bool {
	for label := range strings.SplitSeq(host, ".") {
		switch label {
		case "doubleclick", "googlesyndication", "adservice", "adsystem", "ads",
			"tracking", "beacon", "preroll", "vast", "vmap":
			return true
		}
	}
	for rest := u.Path; ; {
		segment, after, more := strings.Cut(rest, "/")
		segment, _, _ = strings.Cut(segment, ";")
		if idx := strings.LastIndexByte(segment, '.'); idx > 0 {
			segment = segment[:idx]
		}
		if len(segment) >= 3 && len(segment) <= 7 {
			if equalLowerSegment(segment, "ads") ||
				equalLowerSegment(segment, "preroll") ||
				equalLowerSegment(segment, "beacon") ||
				equalLowerSegment(segment, "vast") ||
				equalLowerSegment(segment, "vmap") {
				return true
			}
		}
		if !more {
			break
		}
		rest = after
	}
	return strings.HasPrefix(host, "stat.") || strings.HasPrefix(host, "log.")
}

// streamKindForFormat classifies manifests and full streams as primary and raw segments or
// secondary containers as backup lines.
func streamKindForFormat(format string) StreamKind {
	switch format {
	case "hls", "dash", "flv", "mp4", "rtmp", "rtmps", "rtsp", "rtsps":
		return StreamPrimary
	default:
		return StreamBackup
	}
}

// StreamCollector gathers sniffed streams across tabs of one page: thread-safe, deduplicated
// by normalized URL, insertion-ordered, and bounded by MaxStreamsPerTab.
//
// keys is parallel to streams and holds the normalized dedup key each entry was stored under, so
// eviction and reindexing never re-parse a URL: normalizeStreamKey runs once per capture, and one
// more time only for the single entry that had to be normalized from a URL the collector had not
// yet seen.
type StreamCollector struct {
	mu      sync.Mutex
	streams []SniffedStream
	keys    []string
	owners  [][]SniffedStream // latest observation per frame, parallel to streams
	index   map[string]int
	// blocked retires a capture for its owning route. The bool is the block
	// kind: true is a permanent ad or companion-audio exclusion, false is a
	// reversible episode-mismatch retraction that matching evidence may lift.
	blocked map[streamCaptureKey]bool
}

// streamCaptureKey identifies one capture for deduplication and suppression. frameReg keeps two
// registrations of the same frame ID apart, and top keeps an untagged observation (top:false with
// no frame) from sharing the top document's key.
type streamCaptureKey struct {
	url      string
	frame    string
	epoch    uint64
	frameReg uint64
	top      bool
}

// captureKey builds the dedup/suppression key for one capture of url. Every key includes the
// registration token and top-document identity so one registration's capture can never suppress,
// replace or retire another's.
func captureKey(url string, s SniffedStream) streamCaptureKey {
	return streamCaptureKey{url: url, frame: s.frame, epoch: s.frameEpoch, frameReg: s.frameReg, top: s.topFrame}
}

// matchesCapture reports whether the stream is the exact observation the key identifies: same
// owner identity, exact epoch and exact registration.
func (s SniffedStream) matchesCapture(key streamCaptureKey) bool {
	return s.topFrame == key.top && s.frame == key.frame && s.frameReg == key.frameReg && s.frameEpoch == key.epoch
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
		if s.AudioURL != "" {
			return 3
		}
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
//
// The victim's dedup key is read from the parallel keys slice instead of re-normalizing its URL,
// and only the indices after the victim shift down, so eviction stays O(n) in the shift instead
// of O(n) URL parses on every capture of a full collector.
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
	c.removeStream(victim)
	return true
}

func (c *StreamCollector) removeStream(victim int) {
	delete(c.index, c.keys[victim])
	c.streams = slices.Delete(c.streams, victim, victim+1)
	c.keys = slices.Delete(c.keys, victim, victim+1)
	c.owners = slices.Delete(c.owners, victim, victim+1)
	for i := victim; i < len(c.keys); i++ {
		c.index[c.keys[i]] = i
	}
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
	// The same backslash differential ClassifyStreamURL refuses: a stored URL is later replayed as a
	// request, so a URL the browser and net/url read as two different hosts must never be collected.
	if rawURL == "" || strings.ContainsRune(rawURL, '\\') {
		return false
	}
	s.URL = rawURL
	// Context fields come from page scripts and iframe messages, so strip header/log
	// injection bytes before they are stored or later replayed into HTTP requests.
	var safeAudio string
	s.Referer, safeAudio = s.PlaybackContext()
	s.AudioURL = safeAudio
	s.UserAgent = strings.TrimSpace(stripControlBytes(s.UserAgent))
	s.PageTitle = strings.TrimSpace(stripControlBytes(s.PageTitle))
	var companionKey string
	if safeAudio != "" && (s.SiteID == "ixigua" || s.SiteID == "bilibili") {
		companionKey = canonicalStreamKey(safeAudio)
	}
	// A repeated URL normally arrives in the same spelling as its dedup key.
	// Match the stored URL too so a different spelling still goes through
	// canonicalization before it can match an existing entry.
	c.mu.Lock()
	if idx, exists := c.index[rawURL]; !s.suppressed && companionKey == "" && len(c.blocked) == 0 && exists && c.streams[idx].URL == rawURL {
		changed := c.mergeCapture(idx, s)
		c.mu.Unlock()
		return changed
	}
	c.mu.Unlock()

	key := canonicalStreamKey(rawURL)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.index == nil {
		c.index = make(map[string]int)
	}
	capture := captureKey(key, s)
	if s.suppressed {
		return c.blockStreamWithKind(capture, s.episodeMismatch, s.episodeStale)
	}
	if permanent, blocked := c.blocked[capture]; blocked {
		// Only matching evidence may lift a reversible episode-mismatch block.
		// A permanent ad or companion-audio exclusion is never lifted.
		if !s.confirmed || permanent {
			return false
		}
		delete(c.blocked, capture)
	}
	removed := companionKey != "" && companionKey != key &&
		c.blockStream(captureKey(companionKey, s))
	if idx, exists := c.index[key]; exists {
		return c.mergeCapture(idx, s) || removed
	}
	if len(c.streams) >= MaxStreamsPerTab && !c.evictLowerPriority(s) {
		return removed
	}
	c.index[key] = len(c.streams)
	c.streams = append(c.streams, s)
	c.keys = append(c.keys, key)
	c.owners = append(c.owners, []SniffedStream{s})
	return true
}

// mergeCapture keeps per-frame playback context for when the selected frame
// navigates away. A newer epoch replaces the old owner of that same registration;
// a frame ID re-registered under a new token is a different owner entirely.
func (c *StreamCollector) mergeCapture(idx int, incoming SniffedStream) bool {
	owners := c.owners[idx]
	for i := range owners {
		owner := &owners[i]
		if !sameStreamOwner(*owner, incoming) {
			continue
		}
		if owner.frameEpoch > incoming.frameEpoch {
			return false
		}
		if owner.frameEpoch < incoming.frameEpoch {
			*owner = incoming
		} else {
			mergeSniffedStream(owner, incoming)
		}
		if sameStreamOwner(*owner, c.streams[idx]) {
			return mergeSniffedStream(&c.streams[idx], incoming)
		}
		// The observation updated an owner slot the stream does not currently select. It may
		// still have become the better base: a hint confirmed by its own registration, or an
		// owner whose provenance or priority now outranks the selection, carries context the
		// selected owner's route cannot vouch for. Promote only a strict winner so equal-
		// priority owners keep the earliest observation (selection stability).
		if !ownerSelectionBeats(*owner, c.streams[idx]) {
			return mergeSniffedStream(&c.streams[idx], incoming)
		}
		before := c.streams[idx]
		c.streams[idx] = chooseStreamOwner(c.owners[idx])
		return c.streams[idx] != before
	}
	if len(owners) == maxStreamFrameOwners {
		selected := c.streams[idx]
		victim := unverifiedOwnerSlot(owners, selected)
		// A markup hint is not a capture. At the cap it may never take the selected confirmed
		// owner's slot -- that would clear the companion track its scope validated -- so it may
		// only refine the selected stream's classification.
		if victim < 0 && incoming.hint {
			return mergeSniffedStream(&c.streams[idx], incoming)
		}
		// An untagged observation carries no frame identity and no verified scope of its own. At
		// the cap it may only improve the selected stream's classification: taking an owner slot
		// from a verified capture would silently drop the companion track that capture's scope
		// validated, even though no other capture displaced it. An unverified slot that is not
		// currently selected is still fair game.
		if !incoming.topFrame && incoming.frame == "" && victim < 0 {
			return mergeSniffedStream(&c.streams[idx], incoming)
		}
		if victim < 0 {
			// Keep the top document and replace the oldest known iframe. This also bounds captures
			// left behind by discarded preload frame IDs. The owner the stream currently selects is
			// never the victim: evicting it would drop the context validated for this URL even
			// though no other capture displaced it.
			victim = replaceableOwnerSlot(owners, selected)
			if victim < 0 {
				return mergeSniffedStream(&c.streams[idx], incoming)
			}
		}
		owners = append(slices.Delete(owners, victim, victim+1), incoming)
		c.owners[idx] = owners
		// Replacing an unrelated owner slot must not re-run selection from insertion order: an
		// earlier owner that has since reached the selected owner's priority would win that
		// recomputation and drop the companion track the selected owner's scope validated. The
		// incoming capture merges under the same ownership rules as any other observation.
		return c.mergeNewOwner(idx, incoming)
	}
	c.owners[idx] = append(owners, incoming)
	return c.mergeNewOwner(idx, incoming)
}

// mergeNewOwner merges an observation whose owner slot was just recorded into the stream. A
// confirmed capture takes selection away from a markup hint owned by another registration:
// merging it in place would confirm the hint's context and drop the capture's companion.
// Every other observation takes ownership through mergeSniffedStream's own rules, so adding or
// replacing an unrelated owner slot never churns selection among equal-priority owners.
func (c *StreamCollector) mergeNewOwner(idx int, incoming SniffedStream) bool {
	before := c.streams[idx]
	untagged := !incoming.topFrame && incoming.frame == ""
	if before.hint && !incoming.hint && !sameStreamOwner(before, incoming) &&
		!(untagged && before.verifiedFrameScope()) {
		c.streams[idx] = chooseStreamOwner(c.owners[idx])
		return c.streams[idx] != before
	}
	return mergeSniffedStream(&c.streams[idx], incoming)
}

// sameStreamOwner reports whether two observations describe the same owner identity: the top
// document, or one exact browser-verified iframe registration. A matching frame ID string is not
// enough -- an empty frame ID never equates an untagged observation with the top document, and a
// frame ID re-registered under a new token is a different owner even at the same epoch.
func sameStreamOwner(a, b SniffedStream) bool {
	return a.topFrame == b.topFrame && a.frame == b.frame && a.frameReg == b.frameReg
}

// unverifiedOwnerSlot returns the index of the oldest owner that carries no browser-verified
// frame scope and is not the stream's currently selected owner, or -1 when every owner is
// verified or selected. Such a slot may be reused without trading away a scope and companion
// track the browser itself validated.
func unverifiedOwnerSlot(owners []SniffedStream, selected SniffedStream) int {
	for i := range owners {
		if owners[i].verifiedFrameScope() || sameStreamOwner(owners[i], selected) {
			continue
		}
		return i
	}
	return -1
}

// replaceableOwnerSlot returns the index of the oldest owner that may be replaced at the cap: it
// skips the stream's currently selected owner and the confirmed top-frame owner while any other
// slot remains, so selection and the companion track it validated survive. It returns -1 when
// every owner is protected.
func replaceableOwnerSlot(owners []SniffedStream, selected SniffedStream) int {
	victim := -1
	for i := range owners {
		if sameStreamOwner(owners[i], selected) {
			continue
		}
		if victim < 0 {
			victim = i
		}
		if !owners[i].topFrame {
			return i
		}
	}
	return victim
}

// ownerSelectionBeats reports whether a outranks b as the stream's selection base: a confirmed
// capture outranks a markup hint (which is not a capture at all), a browser-verified capture
// scope outranks an unverified or untagged observation, then the classification priority
// decides, and equal preferences keep insertion order.
//
// Confirmation is checked before scope. A top-frame markup hint carries the page's verified
// scope while an opaque iframe capture has none, so ordering scope first let a *repeated* hint
// take selection from the confirmed capture as soon as it hit the existing-owner update path --
// even though the first arrival could not -- and the capture's companion track was dropped.
func ownerSelectionBeats(a, b SniffedStream) bool {
	if a.hint != b.hint {
		return !a.hint
	}
	if av, bv := a.verifiedFrameScope(), b.verifiedFrameScope(); av != bv {
		return av
	}
	return streamPriority(a) > streamPriority(b)
}

// chooseStreamOwner selects the best-ranked owner as the stream's base -- confirmed before
// hint, verified before unverified, higher priority before lower -- and lets every other owner
// only refine its classification. The earliest observation wins a tie.
func chooseStreamOwner(owners []SniffedStream) SniffedStream {
	base := 0
	for i := 1; i < len(owners); i++ {
		if ownerSelectionBeats(owners[i], owners[base]) {
			base = i
		}
	}
	stream := owners[base]
	for i := range owners {
		if i == base {
			continue
		}
		mergeSniffedStream(&stream, owners[i])
	}
	return stream
}

// blockStream retires a known ad or companion URL for its owning route.
func (c *StreamCollector) blockStream(key streamCaptureKey) bool {
	return c.blockStreamWithKind(key, false, false)
}

// blockStreamWithKind retires a suppressed URL for its owning route. When
// episodeMismatch is true (a reversible episode-mismatch retraction rather than
// a permanent ad or companion-audio exclusion), an already-confirmed capture
// for the same owner and route epoch takes precedence and is neither removed
// nor blocked even if the preload's routeConfirmed cache was full.
//
// stale marks a retraction the route's own resolved CID made authoritative: the
// capture's recorded CID belongs to another part, so its prior confirmation is
// void and the retraction retires it regardless of that confirmation.
//
// The stored kind only ever strengthens: a permanent exclusion upgrades a
// reversible one even at the 512-key cap, and a later reversible retraction
// never downgrades a permanent block.
func (c *StreamCollector) blockStreamWithKind(key streamCaptureKey, episodeMismatch, stale bool) bool {
	if episodeMismatch && !stale {
		if idx, exists := c.index[key.url]; exists {
			for _, owner := range c.owners[idx] {
				if owner.matchesCapture(key) && owner.confirmed {
					return false
				}
			}
		}
	}
	if c.blocked == nil {
		c.blocked = make(map[streamCaptureKey]bool)
	}
	if permanent, exists := c.blocked[key]; exists {
		if !permanent && !episodeMismatch {
			c.blocked[key] = true
		}
	} else if len(c.blocked) < 512 {
		c.blocked[key] = !episodeMismatch
	}
	if idx, exists := c.index[key.url]; exists {
		c.owners[idx] = slices.DeleteFunc(c.owners[idx], func(owner SniffedStream) bool {
			return owner.matchesCapture(key)
		})
		if len(c.owners[idx]) == 0 {
			c.removeStream(idx)
			return true
		}
		stream := &c.streams[idx]
		if !slices.ContainsFunc(c.owners[idx], func(owner SniffedStream) bool {
			return sameStreamOwner(owner, *stream)
		}) {
			*stream = chooseStreamOwner(c.owners[idx])
			return true
		}
	}
	return false
}

// mergeSniffedStream keeps the best classification and the observation that owns the URL.
// Confirmed top-frame ownership persists until the page changes. A markup hint can be superseded
// by a confirmed capture. Iframe ownership follows the frame epoch.
func mergeSniffedStream(existing *SniffedStream, incoming SniffedStream) bool {
	before := *existing
	// sameRegistration is the exact owner identity: the top document, or one iframe
	// registration. Epochs only order observations within one registration; a frame ID
	// re-registered under a new token must not inherit -- or replace -- another's provenance.
	sameRegistration := sameStreamOwner(*existing, incoming)
	// sameFrame is the weaker "same frame slot" test that still lets a capture refine the
	// classification fields of the route it belongs to.
	sameFrame := before.frame == incoming.frame
	if sameRegistration && incoming.frame != "" && incoming.frameEpoch < before.frameEpoch {
		return false
	}
	stronger := streamPriority(incoming) > streamPriority(before)
	if incoming.Format != "" && (before.Format == "" || stronger) {
		existing.Format = incoming.Format
	}
	if incoming.Kind == StreamPrimary {
		existing.Kind = StreamPrimary
	}
	// Only a capture the top document itself made may take ownership from an iframe. A markup
	// hint is not a capture: it may supersede an earlier hint, but it must never displace a
	// confirmed iframe entry or clear the companion track that entry's verified scope validated.
	// An empty frame ID alone proves nothing: an untagged capture (top:false with no frame) is
	// an opaque observation whose context must never stand in for the page's.
	topPromotion := incoming.topFrame && !before.topFrame && (!incoming.hint || before.hint)
	// An untagged opaque capture may upgrade a stream's classification, but it must never replace
	// the provenance of a verified iframe capture or drop the companion that scope validated.
	untagged := !incoming.topFrame && incoming.frame == ""
	frameChange := !topPromotion && !sameFrame && stronger && (before.frame != "" || before.hint) &&
		!(untagged && before.verifiedFrameScope())
	newerEpoch := sameRegistration && incoming.frame != "" && incoming.frameEpoch > before.frameEpoch
	if topPromotion || frameChange || newerEpoch {
		existing.frame, existing.frameEpoch, existing.hint = incoming.frame, incoming.frameEpoch, incoming.hint
		existing.frameReg = incoming.frameReg
		existing.topFrame = incoming.topFrame
	}
	// A markup hint is confirmed only by a capture of its own registration. A capture from a
	// different registration of a reused frame ID describes another owner: clearing the hint here
	// would promote this registration's context to confirmed while dropping the confirmed
	// capture's own provenance and companion track.
	if sameRegistration && incoming.frameEpoch >= before.frameEpoch && !incoming.hint {
		existing.hint = false
	}
	if topPromotion || frameChange || newerEpoch {
		existing.MediaMode, existing.DurationSec = "", 0
		existing.SiteID, existing.MediaID, existing.AudioURL, existing.Quality = "", "", "", ""
		existing.domTimeline, existing.chapter = false, false
		existing.confirmed = incoming.confirmed
		existing.Referer, existing.omitReferer, existing.pageOrigin = incoming.Referer, incoming.omitReferer, incoming.pageOrigin
		existing.refPolicy = incoming.refPolicy
		existing.frameOrigin, existing.unverifiedFrame = incoming.frameOrigin, incoming.unverifiedFrame
		existing.opaqueAncestor, existing.crossSiteAncestor = incoming.opaqueAncestor, incoming.crossSiteAncestor
	}
	// A capture of the same frame route can arrive before the browser has reported that frame's
	// origin, so a later verified observation upgrades the stored provenance. It is adopted
	// atomically with the companion track it validated: the earlier unverified observation's audio
	// belonged to no verified scope, so it is replaced too -- including with an empty value. The
	// reverse never happens, so an unverified observation can neither replace a verified scope nor
	// attach companion audio that scope has not validated.
	if sameRegistration && !topPromotion && !frameChange && !newerEpoch &&
		incoming.verifiedFrameScope() && !existing.verifiedFrameScope() {
		existing.Referer, existing.omitReferer, existing.pageOrigin = incoming.Referer, incoming.omitReferer, incoming.pageOrigin
		existing.refPolicy = incoming.refPolicy
		existing.frameOrigin, existing.unverifiedFrame = incoming.frameOrigin, false
		existing.opaqueAncestor, existing.crossSiteAncestor = incoming.opaqueAncestor, incoming.crossSiteAncestor
		// The upgrade moves the verified scope and the companion track it validated
		// together, but only a confirming observation may attach audio to an already
		// confirmed capture. An unconfirmed upgrade observation's audio belongs to no
		// episode evidence, so it must not inherit the confirmed entry's provenance.
		if !before.confirmed || incoming.confirmed {
			existing.AudioURL = incoming.AudioURL
		}
	}
	// Context from an unverified subframe observation must not overwrite the verified
	// provenance of the entry it merges into, and two different registrations describe
	// different playback contexts even when they share a frame ID: their Referer, policy and
	// companion fields must never be mixed.
	contextRoute := sameRegistration || topPromotion || frameChange
	contextTrusted := contextRoute && (!incoming.unverifiedFrame || !existing.verifiedFrameScope()) &&
		sameVerifiedOrigin(*existing, incoming)
	if sameRegistration && incoming.frameEpoch == before.frameEpoch && contextTrusted && incoming.confirmed {
		existing.confirmed = true
	}
	if sameFrame || topPromotion || frameChange {
		if contextTrusted {
			if incoming.omitReferer {
				existing.Referer, existing.omitReferer = "", true
			} else if !existing.omitReferer && incoming.Referer != "" && incoming.Referer != existing.Referer &&
				(existing.Referer == "" || refererIsOrigin(incoming.Referer) || stronger && !refererIsOrigin(existing.Referer)) {
				existing.Referer = incoming.Referer
				existing.refPolicy = incoming.refPolicy
			}
		}
		if incoming.SiteID != "" {
			existing.SiteID = incoming.SiteID
		}
		if contextRoute {
			switch {
			case !topPromotion && !frameChange && !newerEpoch && incoming.confirmed && !before.confirmed:
				// Upgrading an unconfirmed capture to confirmed: adopt only the
				// confirmed observation's companion audio so unconfirmed audio
				// never inherits episode-confirmed provenance.
				if incoming.AudioURL == "" || audioMergeTrusted(*existing, incoming) {
					existing.AudioURL = incoming.AudioURL
				}
			case !topPromotion && !frameChange && !newerEpoch && before.confirmed && !incoming.confirmed:
				// Never let an unconfirmed observation attach or overwrite
				// companion audio on an episode-confirmed capture. An ownership
				// change is excluded: it already replaced the owner's context, so
				// the new owner's audio and confirmation move together.
			default:
				if audioMergeTrusted(*existing, incoming) {
					existing.AudioURL = incoming.AudioURL
				}
			}
		}
		switch {
		case topPromotion || frameChange || newerEpoch:
			// The new owner's mediaID moves with its context, including when the new
			// owner names none: the previous owner's episode ID does not describe it.
			existing.MediaID = incoming.MediaID
		case sameRegistration && incoming.frameEpoch == before.frameEpoch && contextTrusted:
			if incoming.confirmed && !before.confirmed {
				// The confirming observation owns mediaID, including when it names none.
				existing.MediaID = incoming.MediaID
			} else if incoming.confirmed {
				if incoming.MediaID != "" {
					existing.MediaID = incoming.MediaID
				}
			} else if !before.confirmed && incoming.MediaID != "" {
				// A provisional observation never refills a confirmed observation's
				// mediaID, including when that confirmed observation named none.
				existing.MediaID = incoming.MediaID
			}
		}
		if incoming.Quality != "" {
			existing.Quality = incoming.Quality
		}
		if incoming.chapter {
			existing.chapter = true
			if existing.domTimeline {
				existing.DurationSec, existing.domTimeline = 0, false
			}
		}
		acceptTimeline := !incoming.domTimeline || !existing.chapter && (existing.DurationSec == 0 || existing.domTimeline)
		if incoming.MediaMode != "" && acceptTimeline {
			existing.MediaMode = incoming.MediaMode
		}
		if incoming.DurationSec > 0 && acceptTimeline {
			existing.DurationSec = incoming.DurationSec
			existing.domTimeline = incoming.domTimeline
		}
		if existing.MediaMode == "live" {
			existing.DurationSec = 0
		}
	}
	if before.UserAgent == "" {
		existing.UserAgent = incoming.UserAgent
	}
	if before.PageTitle == "" {
		existing.PageTitle = incoming.PageTitle
	}
	return *existing != before
}

// audioMergeTrusted reports whether incoming's already-validated companion track may be stored
// on the entry. An unverified observation may only feed an entry that has no verified scope
// either, and two different browser-reported origins for one frame route are never merged.
func audioMergeTrusted(existing, incoming SniffedStream) bool {
	if incoming.AudioURL == "" {
		return false
	}
	if incoming.unverifiedFrame {
		return existing.unverifiedFrame || existing.frameOrigin == ""
	}
	if existing.unverifiedFrame {
		return false
	}
	return sameVerifiedOrigin(existing, incoming)
}

// sameVerifiedOrigin reports whether two observations of one URL may share playback context. A
// capture without a browser-reported origin can neither confirm nor contradict a verified one;
// two non-empty origins that differ describe different frame registrations, so their Referer,
// referrer policy and companion fields must never be mixed.
func sameVerifiedOrigin(existing, incoming SniffedStream) bool {
	return existing.frameOrigin == "" || incoming.frameOrigin == "" || existing.frameOrigin == incoming.frameOrigin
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
	c.keys = nil
	c.owners = nil
	c.index = make(map[string]int)
	c.blocked = nil
}

// maxDrainFrameEpochs bounds the frame epoch table one drain record may carry. The preload keeps
// up to 128 live frame records and up to 128 retirements whose registration the frame table has
// already evicted, and merges both into every page record so an eviction can never silence a
// retirement. The record therefore stays within twice the live-table size.
const maxDrainFrameEpochs = 256

// frameEpochKeySeparator joins a frame ID to its registration token. A frame ID accepted from a
// page message never contains a control byte (the preload strips them at receipt), so a composite
// key can never collide with a legacy plain frame ID.
const frameEpochKeySeparator = "\x00"

// frameRetireSyncKey is the sentinel entry a drain's frame epoch table carries when the preload
// armed a full retirement sync: its bounded queue had to drop an unacknowledged retirement, whose
// registration may already be gone from the live frame table, so the record's table is the only
// statement about which registrations still exist. The preload emits the sentinel only together
// with an untrimmed table, and a real frame ID never contains a control byte, so the sentinel can
// never collide with one.
const frameRetireSyncKey = frameEpochKeySeparator + "retireSync"

// frameEpochKey builds the registration-scoped epoch key ParseSnifferDrain derives from the
// preload's frame epoch and registration tables, and RetireFrameEpochs' callers pass back.
func frameEpochKey(frame string, reg uint64) string {
	return frame + frameEpochKeySeparator + strconv.FormatUint(reg, 10)
}

// splitFrameEpochKey divides a registration-scoped epoch key. A plain key, an empty frame, or an
// invalid token is reported as unregistered so it keeps the legacy frame-ID semantics.
func splitFrameEpochKey(key string) (string, uint64, bool) {
	idx := strings.LastIndexByte(key, 0)
	if idx <= 0 || idx == len(key)-1 {
		return key, 0, false
	}
	const maxU64 = ^uint64(0)
	tail := key[idx+1:]
	var reg uint64
	for i := 0; i < len(tail); i++ {
		c := tail[i]
		if c < '0' || c > '9' {
			return key, 0, false
		}
		d := uint64(c - '0')
		if reg > (maxU64-d)/10 {
			return key, 0, false
		}
		reg = reg*10 + d
	}
	if reg == 0 {
		return key, 0, false
	}
	return key[:idx], reg, true
}

// frameEpochMapKey indexes frame epoch retirements by (frame, reg) with zero
// string allocation under StreamCollector.mu. reg 0 is a legacy unregistered key.
type frameEpochMapKey struct {
	frame string
	reg   uint64
}

type frameEpochEntry struct {
	epoch     uint64
	canonical bool
}

var frameEpochMapPool = sync.Pool{
	New: func() any {
		m := make(map[frameEpochMapKey]frameEpochEntry, 128)
		return &m
	},
}

func acquireFrameEpochMap(epochs map[string]uint64) *map[frameEpochMapKey]frameEpochEntry {
	mp := frameEpochMapPool.Get().(*map[frameEpochMapKey]frameEpochEntry)
	out := *mp
	for key, epoch := range epochs {
		// The full-sync sentinel is not a frame.
		if key == frameRetireSyncKey {
			continue
		}
		frame, reg, registered := splitFrameEpochKey(key)
		canonical := false
		if !registered {
			frame = key
		} else {
			// A positive uint64 parsed without leading zero matches frameEpochKey(frame, reg).
			canonical = key[len(frame)+1] != '0'
		}
		mk := frameEpochMapKey{frame: frame, reg: reg}
		if prev, exists := out[mk]; exists {
			if epoch > prev.epoch {
				prev.epoch = epoch
			}
			prev.canonical = prev.canonical || canonical
			out[mk] = prev
		} else {
			out[mk] = frameEpochEntry{epoch: epoch, canonical: canonical}
		}
	}
	return mp
}

func releaseFrameEpochMap(mp *map[frameEpochMapKey]frameEpochEntry) {
	if mp == nil {
		return
	}
	m := *mp
	if len(m) > maxDrainFrameEpochs*2 {
		return
	}
	clear(m)
	frameEpochMapPool.Put(mp)
}

// RetireFrameEpochs drops captures from iframe routes that have since changed. Epochs order
// observations within one registration only: a registration-scoped key (frameEpochKey) retires
// captures and suppression keys of that exact registration, while a legacy plain frame key
// retires only unregistered captures. A frame ID reused by a later registration must therefore
// never retire the previous registration's retained captures or its suppression keys.
//
// A map carrying frameRetireSyncKey is a full sync: the preload lost an unacknowledged retirement
// from its bounded queue, so the table is the complete set of live registrations. Beyond the
// ordinary epoch ordering, every registration-tagged capture whose exact (frame, registration)
// the table does not name is retired -- it cannot be live if the complete table omits it. A
// top-frame capture and an untagged one carry no registration and are never retired this way.
func (c *StreamCollector) RetireFrameEpochs(epochs map[string]uint64) bool {
	if c == nil || len(epochs) == 0 {
		return false
	}
	_, fullSync := epochs[frameRetireSyncKey]
	retireMapPtr := acquireFrameEpochMap(epochs)
	defer releaseFrameEpochMap(retireMapPtr)
	retireMap := *retireMapPtr
	// retired reports whether one owner identity is stale using O(1) map lookups
	// and zero string allocations under c.mu.
	retired := func(frame string, reg, epoch uint64) bool {
		if frame == "" {
			return false
		}
		if entry, ok := retireMap[frameEpochMapKey{frame: frame, reg: reg}]; ok {
			if epoch < entry.epoch {
				return true
			}
			return fullSync && reg != 0 && !entry.canonical
		}
		return fullSync && reg != 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.blocked {
		if retired(key.frame, key.frameReg, key.epoch) {
			delete(c.blocked, key)
		}
	}
	before := len(c.streams)
	changed := false
	kept := 0
	for i := range c.streams {
		owners := c.owners[i]
		anyRetired := false
		for j := range owners {
			o := &owners[j]
			if retired(o.frame, o.frameReg, o.frameEpoch) {
				anyRetired = true
				break
			}
		}
		if !anyRetired {
			if kept != i {
				c.streams[kept] = c.streams[i]
				c.keys[kept] = c.keys[i]
				c.owners[kept] = owners
			}
			kept++
			continue
		}
		owners = slices.DeleteFunc(owners, func(owner SniffedStream) bool {
			return retired(owner.frame, owner.frameReg, owner.frameEpoch)
		})
		if len(owners) == 0 {
			continue
		}
		stream := c.streams[i]
		if !slices.ContainsFunc(owners, func(owner SniffedStream) bool { return sameStreamOwner(owner, stream) }) {
			stream = chooseStreamOwner(owners)
			changed = true
		}
		c.streams[kept] = stream
		c.keys[kept] = c.keys[i]
		c.owners[kept] = owners
		kept++
	}
	if kept == before {
		return changed
	}
	clear(c.streams[kept:before])
	clear(c.keys[kept:before])
	clear(c.owners[kept:before])
	c.streams = c.streams[:kept]
	c.keys = c.keys[:kept]
	c.owners = c.owners[:kept]
	// Stream order survives, so the index rebuilds in one pass over the stored keys: no URL is
	// re-normalized and keys, streams and index stay aligned.
	clear(c.index)
	for i, key := range c.keys {
		c.index[key] = i
	}
	return true
}

// normalizeStreamKey canonicalizes a URL for deduplication: scheme, host and default port
// casing are normalized while the path and query are preserved (they can be case-sensitive
// or carry signed tokens). A port that is the scheme's default carries no information, so
// "https://cdn.example:443/live.m3u8" and "https://cdn.example/live.m3u8" are one stream.
func normalizeStreamKey(raw string) string {
	trimmed := strings.TrimSpace(stripControlBytes(raw))
	if strings.ContainsRune(trimmed, '\\') {
		// Callers that normalize before classifying would otherwise fold an undecidable URL into a
		// key; keep it verbatim so the classifier can refuse it.
		return trimmed
	}
	return canonicalStreamKey(trimmed)
}

func canonicalStreamKey(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	model.NormalizeURLSchemeHost(u)
	return u.String()
}

// SnifferBridge authenticates the host to a tab's preload. The public property name and the
// closure-held authentication secret are generated independently.
type SnifferBridge struct {
	propertyID string
	secret     string
}

// Template placeholders substituted by PreloadScript.
var (
	snifferNonceMarker        = "{{NONCE}}"
	snifferBridgeSecretMarker = "{{BRIDGE_SECRET}}"
	snifferBridgeKeyMarker    = "{{BRIDGE_KEY}}"
)

const snifferBridgePropertyPrefix = "kb-bridge-"

// Each bridge value uses 128 bits of entropy encoded as 32 lowercase hex characters.
const bridgeSecretBytes = 16

// NewSnifferBridge returns a fresh bridge with an independent property ID and secret.
func NewSnifferBridge() *SnifferBridge {
	var buf [2 * bridgeSecretBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// A predictable secret would hand the bridge to the page, so a failing entropy source is
		// not something to paper over with a timestamp or counter.
		panic("browser: crypto/rand failed for the sniffer bridge secret: " + err.Error())
	}
	return &SnifferBridge{
		propertyID: hex.EncodeToString(buf[:bridgeSecretBytes]),
		secret:     hex.EncodeToString(buf[bridgeSecretBytes:]),
	}
}

// Secret returns the bridge secret. Tests inspect it to build a page-side caller; production code
// only needs the scripts below.
func (b *SnifferBridge) Secret() string {
	if b == nil {
		return ""
	}
	return b.secret
}

// PropertyName is the window property the preload installs for this bridge.
func (b *SnifferBridge) PropertyName() string {
	if b == nil {
		return ""
	}
	return snifferBridgePropertyPrefix + b.propertyID
}

// PreloadScript returns the JavaScript injected through MyGo's PageOptions.PreloadScript with
// PreloadAllFrames enabled. It wraps fetch, XHR, the HTMLMediaElement src setter, setAttribute and
// a MutationObserver, appends every discovered URL to a private queue (max 128), and forwards
// iframe discoveries to the top frame with postMessage. Every discovered URL is resolved against
// the observing frame's document.baseURI, and fetch/XHR also report the final response URL plus
// its Content-Type so extensionless HLS/DASH endpoints can be classified in Go. Every hook is
// wrapped in try/catch and the script never throws, so it cannot break a page it is injected
// into. The queue is reachable only through this bridge's authenticated entry point.
func (b *SnifferBridge) PreloadScript() string {
	if !b.Validate() {
		return ""
	}
	return strings.NewReplacer(
		"{{SITE_EXTRACTORS}}", siteExtractorsJS,
		"{{SITE_RULES}}", siteRulesJSON,
		snifferNonceMarker, rand.Text(),
		snifferBridgeSecretMarker, b.secret,
		snifferBridgeKeyMarker, b.PropertyName(),
	).Replace(snifferPreloadScript)
}

// DrainScript applies a pending Clear and acknowledges the previous batch. Until it is
// acknowledged, a batch is returned again with the same trailing __kankanBatch marker.
func (b *SnifferBridge) DrainScript(manual bool, ackID, resetID string) string {
	return b.callScript("drain",
		strconv.FormatBool(manual), "true",
		jsStringLiteral(ackID), jsStringLiteral(resetID))
}

// ResetScript discards queued, delivered and retained captures when the user clears results.
func (b *SnifferBridge) ResetScript(resetID string) string {
	return b.callScript("reset", jsStringLiteral(resetID))
}

// Validate reports whether the bridge has a usable property ID and authentication secret.
func (b *SnifferBridge) Validate() bool {
	return b != nil && b.propertyID != b.secret && validBridgeValue(b.propertyID) && validBridgeValue(b.secret)
}

func validBridgeValue(value string) bool {
	if len(value) != 2*bridgeSecretBytes {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// SnifferPreloadScript returns the preload of a fresh bridge. Callers that drain a page must keep
// the bridge they injected and use its methods, so the scripts share one secret; these
// package-level helpers exist for tests and for the one-shot convenience paths.
func SnifferPreloadScript() string {
	return NewSnifferBridge().PreloadScript()
}

// DrainSniffedJS returns a bounded JSON array string and marks the returned items delivered.
func DrainSniffedJS() string {
	return NewSnifferBridge().DrainScript(false, "", "")
}

// DrainSniffedJSWithAck acknowledges the last batch Go applied and returns the next JSON array.
func DrainSniffedJSWithAck(ackID string) string {
	return NewSnifferBridge().DrainScript(false, ackID, "")
}

// DrainSniffedManualJSWithAck forces a scan while retaining the delivery handshake.
func DrainSniffedManualJSWithAck(ackID string) string {
	return NewSnifferBridge().DrainScript(true, ackID, "")
}

// DrainSniffedPageJS applies a pending Clear before scanning.
func DrainSniffedPageJS(manual bool, ackID, resetID string) string {
	return NewSnifferBridge().DrainScript(manual, ackID, resetID)
}

// ResetSnifferEmittedJS discards queued, delivered and retained captures when the user clears results.
func ResetSnifferEmittedJS() string {
	return NewSnifferBridge().ResetScript("")
}

// callScript wraps one authenticated bridge call: the secret is passed as the first
// argument and the closure returns "[]" to a caller that cannot present it.
func (b *SnifferBridge) callScript(op string, args ...string) string {
	if !b.Validate() {
		return `"[]"`
	}
	var call strings.Builder
	call.WriteString("(function (page) {\n  try {\n    var bridge = page[")
	call.WriteString(jsStringLiteral(b.PropertyName()))
	call.WriteString("];\n    if (typeof bridge === \"function\") {\n      var out = bridge(")
	call.WriteString(jsStringLiteral(b.Secret()))
	call.WriteString(", ")
	call.WriteString(jsStringLiteral(op))
	for _, arg := range args {
		call.WriteString(", ")
		call.WriteString(arg)
	}
	call.WriteString(");\n      if (typeof out === \"string\" && out.length <= ")
	call.WriteString(strconv.Itoa(262144 + 4096))
	call.WriteString(") { return out; }\n    }\n  } catch (e) {}\n  return \"[]\";\n})(this)")
	return call.String()
}

// jsStringLiteral uses the standard JSON encoder's escaping for inline scripts, including HTML
// delimiters and U+2028/U+2029. Its string literals also preserve supplementary Unicode.
func jsStringLiteral(s string) string {
	encoded, _ := stdjson.Marshal(s) // Marshaling a string cannot fail.
	return string(encoded)
}

// sniffedItem is one raw entry from the preload's drain response.
type sniffedItem struct {
	MediaMode   string  `json:"mediaMode,omitempty"`
	DurationSec float64 `json:"durationSec,omitempty"`
	AudioURL    string  `json:"audioURL,omitempty"`
	Quality     string  `json:"quality,omitempty"`
	MediaID     string  `json:"mediaID,omitempty"`
	DOMTimeline bool    `json:"domTimeline,omitempty"`
	RefPolicy   string  `json:"refPolicy,omitempty"`
	// Confirmed marks a playback URL the preload matched to this route through an explicit
	// request or response episode ID. It is the only way a capture may lift a prior
	// episode-mismatch block: the site.playurl source alone is not evidence, because the
	// preload fills a missing episode ID from the page route for display and labeling.
	Confirmed bool `json:"confirmed,omitempty"`
	// EpisodeMismatch distinguishes a reversible episode-mismatch retraction from a
	// permanent ad or companion-audio exclusion so the collector can protect an
	// already-confirmed capture for the same owner and route epoch.
	EpisodeMismatch bool `json:"episodeMismatch,omitempty"`
	// EpisodeStale marks a retraction the preload made authoritative because the
	// route's own resolved CID no longer matches the CID the capture recorded.
	// Unlike a plain episode mismatch it may retire an already-confirmed capture.
	EpisodeStale bool `json:"episodeStale,omitempty"`

	URL      string `json:"url"`
	Mime     string `json:"mime"`
	MimeType string `json:"mimeType"`
	Source   string `json:"source"`
	Href     string `json:"href"`
	Epoch    uint64 `json:"epoch"`
	TopFrame bool   `json:"top"`
	Frame    string `json:"frame"`
	// FrameOrigin is the origin the top-window preload bound to this capture from the browser's
	// MessageEvent.origin at the moment the frame's message arrived. It identifies one exact frame
	// registration, so a frame ID later evicted and re-registered under another origin cannot
	// retroactively authorize this capture. A pointer distinguishes an explicitly bound empty
	// origin (opaque/sandboxed frame) from a legacy payload that only carries the frame map below.
	FrameOrigin *string `json:"frameOrigin,omitempty"`
	// FrameAncestors records verified intermediate ancestor origins between this
	// subframe and the top document; an empty entry marks an opaque/unverifiable
	// intermediate frame so RFC 6265bis §5.2.1 treats the context as cross-site.
	FrameAncestors []string `json:"frameAncestors,omitempty"`
	// FrameReg is the top window's monotonic registration token for the capture's frame. New
	// payloads always carry it for iframe captures; legacy fixtures carry neither it nor
	// FrameOrigin and are resolved through VerifiedFrameOrigins instead.
	FrameReg    uint64            `json:"frameReg,omitempty"`
	Page        *SnifferPage      `json:"__kankanPage"`
	FrameEpochs map[string]uint64 `json:"__kankanFrameEpochs"`
	// FrameRegs pairs each frame in FrameEpochs with the registration token that epoch belongs to.
	// A reused frame ID may keep a capture from an earlier registration, so an epoch without its
	// token cannot say which owner it orders.
	FrameRegs map[string]uint64 `json:"__kankanFrameRegs"`
	// FrameOrigins carries, per posting frame, the origin the browser reported for its message.
	// It is written by the preload into the page state, never by an individual item.
	FrameOrigins map[string]string `json:"__kankanFrameOrigins"`
	// RetireSync marks a page record that carries a full retirement sync: the preload had to drop
	// an unacknowledged retirement from its bounded queue, so the record's frame table is the
	// complete set of live registrations and an omission proves a registration ended.
	RetireSync bool `json:"__kankanRetireSync"`
	Batch      any  `json:"__kankanBatch"`
}

func (it sniffedItem) mime() string {
	if strings.TrimSpace(it.Mime) != "" {
		return it.Mime
	}
	return it.MimeType
}

// isTopFrame reports whether the item is a genuine top-document capture. The preload never
// marks a frame capture with "top", so an item carrying both flags is contradictory and is
// never top-frame: streams() drops it before it can claim the page's scope.
func (it sniffedItem) isTopFrame() bool {
	return it.TopFrame && it.Frame == ""
}

// SnifferPage identifies the top frame's current route, even when no streams were found.
// Epoch is monotonic within Document and starts at zero on a new document or reload.
type SnifferPage struct {
	Href          string `json:"href"`
	Epoch         uint64 `json:"epoch"`
	Document      string `json:"document"`
	FrameRevision uint64 `json:"frameRevision"`
}

// SnifferPageKey compares the route-owning parts of a web address, ignoring ordinary anchors.
func SnifferPageKey(raw string) string {
	u, err := url.Parse(normalizeStreamKey(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	key := u.Scheme + "://" + u.Host + path
	if u.RawQuery != "" {
		key += "?" + u.RawQuery
	}
	if hash := u.EscapedFragment(); strings.HasPrefix(hash, "!") || strings.ContainsAny(hash, "/?") {
		key += "#" + hash
	}
	return key
}

// SnifferDrain contains the current page, its pending delivery ID and its raw captures.
type SnifferDrain struct {
	Page    SnifferPage
	BatchID string
	// FrameEpochs maps a frame owner to the epoch it reported. An entry for a registered frame is
	// keyed by frameEpochKey(frame, reg): epochs only order observations inside one registration,
	// so a frame ID reused by a later registration must not retire the earlier one's captures. A
	// legacy payload without registration tokens keeps the plain frame ID as its key.
	FrameEpochs map[string]uint64
	// VerifiedFrameOrigins holds, per iframe capture key, the origin the browser itself reported
	// for a postMessage from that frame (event.origin). Only an origin recorded here may replace
	// the page Referer with a frame address.
	VerifiedFrameOrigins map[string]string
	items                []sniffedItem
}

// ParseSnifferDrain decodes a bounded payload before the caller applies it to a tab.
func ParseSnifferDrain(rawJSON string) SnifferDrain {
	var drain SnifferDrain
	if len(rawJSON) > SnifferDrainPayloadLimit {
		return drain
	}
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" || trimmed == "[]" {
		return drain
	}
	if err := json.Unmarshal([]byte(trimmed), &drain.items); err != nil {
		return SnifferDrain{}
	}
	for _, item := range drain.items {
		if item.Page != nil && len(item.Page.Document) <= 96 {
			if href := webFrameURL(item.Page.Href); href != "" {
				drain.Page = *item.Page
				drain.Page.Href = href
				drain.FrameEpochs = nil
				if len(item.FrameEpochs) <= maxDrainFrameEpochs {
					drain.FrameEpochs = frameEpochs(item.FrameEpochs, item.FrameRegs)
					// The full-sync sentinel rides inside the epoch table so the host's existing
					// RetireFrameEpochs call carries it without any signature change. It is only
					// honored when the record could carry the whole table: a registration map the
					// parser had to discard would make every live registration look absent.
					if item.RetireSync && len(item.FrameRegs) <= maxDrainFrameEpochs {
						if drain.FrameEpochs == nil {
							drain.FrameEpochs = make(map[string]uint64, 1)
						}
						drain.FrameEpochs[frameRetireSyncKey] = 1
					}
				}
				drain.VerifiedFrameOrigins = sanitizeFrameOrigins(item.FrameOrigins)
			}
		}
		// A batch ID may only come from a bare marker object. A capture carries page-controlled
		// fields, so a page that puts __kankanBatch on its own item must not be able to
		// acknowledge -- and thereby hide -- a batch it never received.
		if drain.BatchID == "" && strings.TrimSpace(item.URL) == "" {
			switch batch := item.Batch.(type) {
			case float64:
				if batch > 0 {
					drain.BatchID = strconv.FormatInt(int64(batch), 10)
				}
			case string:
				if trimmed := strings.TrimSpace(batch); len(trimmed) <= 96 {
					drain.BatchID = trimmed
				}
			}
		}
	}
	return drain
}

// frameEpochs combines the preload's per-frame epoch table with the registration table that
// accompanies it. A frame with a registration token is keyed by frameEpochKey so later stale
// filtering and retirement stay inside that registration; a frame without a token keeps the
// legacy plain key. The cap mirrors the preload's own merged frame-table budget.
func frameEpochs(epochs, regs map[string]uint64) map[string]uint64 {
	if len(epochs) == 0 {
		return nil
	}
	if len(regs) > maxDrainFrameEpochs {
		regs = nil
	}
	combined := make(map[string]uint64, len(epochs)+len(regs))
	for frame, epoch := range epochs {
		// The full-sync sentinel is only ever added here, from the page record's explicit
		// marker: a key that merely looks like it must not arm a full sync on its own.
		if frame == frameRetireSyncKey {
			continue
		}
		// A frame ID Go would reject as an epoch owner must not be left in the table as an
		// unregistered entry: it could never match a sanitized registration key, and
		// frameEpochRetired would then treat the owner as legacy instead of registered.
		if !validFrameEpochOwner(frame) {
			continue
		}
		combined[frame] = epoch
	}
	for frame, reg := range regs {
		epoch, ok := epochs[frame]
		if !ok || reg == 0 || !validFrameEpochOwner(frame) {
			continue
		}
		// The plain entry described the same frame under the registration now reported with it.
		// Leaving it in place would let a token-less observation be judged by a registered
		// owner's epoch, which is exactly the cross-registration comparison this keying prevents.
		delete(combined, frame)
		combined[frameEpochKey(frame, reg)] = epoch
	}
	return combined
}

// validFrameEpochOwner reports whether frame is a canonical frame ID Go may key an epoch
// table by. The preload applies the same trim/control strip and rejects lone UTF-16
// surrogates (which JSON decoding collapses to U+FFFD) as well as U+FFFD itself, so a
// mismatch here can only come from a forged or legacy payload.
func validFrameEpochOwner(frame string) bool {
	return frame != "" && len(frame) <= 96 && utf8.ValidString(frame) &&
		!strings.ContainsRune(frame, utf8.RuneError) &&
		frame == strings.TrimSpace(stripControlBytes(frame))
}

// ParseDrainBatchID returns the batch ID carried by a DrainSniffedJSWithAck answer.
func ParseDrainBatchID(rawJSON string) string {
	return ParseSnifferDrain(rawJSON).BatchID
}

// sanitizeFrameOrigins keeps the frame origins a drain reports, dropping anything that is not a
// plain web origin and capping the map size so a page cannot grow it without bound.
func sanitizeFrameOrigins(raw map[string]string) map[string]string {
	if len(raw) == 0 || len(raw) > 128 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for frame, origin := range raw {
		if !validFrameEpochOwner(frame) {
			continue
		}
		if !bareWebOrigin(origin) {
			continue
		}
		out[frame] = origin
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func bareWebOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https") &&
		raw == u.Scheme+"://"+u.Host
}

func webFrameURL(raw string) string {
	raw = strings.TrimSpace(stripControlBytes(raw))
	if strings.ContainsRune(raw, '\\') {
		// Browsers fold "\" into "/" before parsing, net/url does not: the same text names two
		// different hosts, so it can never be trusted as a frame address.
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return raw
}

// mediaReferer converts a document URL into a Referer header. Fragments are
// browser-local, and HTTP user information must never be replayed in a header.
func mediaReferer(raw string) string {
	raw = strings.TrimSpace(stripControlBytes(raw))
	if raw == "" || strings.ContainsRune(raw, '\\') {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	if u.User == nil && !strings.Contains(raw, "#") {
		return raw
	}
	u.User, u.Fragment, u.RawFragment = nil, "", ""
	return u.String()
}

type originParts struct {
	scheme string
	host   string
	port   string
	valid  bool
}

type cachedReferer struct {
	parts       originParts
	originSlash string
	beforeQuery string
	valid       bool
}

func normalizedDefaultPort(scheme, port string) string {
	if port == "" {
		return ""
	}
	trimmed := strings.TrimLeft(port, "0")
	if (scheme == "http" && trimmed == "80") || (scheme == "https" && trimmed == "443") {
		return ""
	}
	return port
}

func parseOriginParts(u *url.URL) originParts {
	if u == nil {
		return originParts{}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return originParts{}
	}
	host, ok := canonicalHost(u.Hostname())
	if !ok {
		return originParts{}
	}
	return originParts{
		scheme: scheme,
		host:   host,
		port:   normalizedDefaultPort(scheme, u.Port()),
		valid:  true,
	}
}

func formatOrigin(scheme, host, port string) string {
	if strings.ContainsRune(host, ':') {
		host = "[" + host + "]"
	}
	if port != "" {
		return scheme + "://" + host + ":" + port
	}
	return scheme + "://" + host
}

func webOriginFromParsed(u *url.URL, preserveTrailingDot bool) (string, bool) {
	if u == nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host, ok := canonicalHostWithDot(u.Hostname(), preserveTrailingDot)
	if !ok {
		return "", false
	}
	return formatOrigin(scheme, host, normalizedDefaultPort(scheme, u.Port())), true
}

func buildCachedReferer(raw string, parsed *url.URL, parsedErr error) cachedReferer {
	if raw == "" || strings.ContainsRune(raw, '\\') {
		return cachedReferer{}
	}
	ref := ""
	var refURL *url.URL
	if parsed != nil && parsedErr == nil && !hasControlBytes(raw) && raw == strings.TrimSpace(raw) {
		if parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return cachedReferer{}
		}
		if parsed.User == nil && !strings.ContainsRune(raw, '#') {
			ref = raw
			refURL = parsed
		} else {
			uCopy := *parsed
			uCopy.User, uCopy.Fragment, uCopy.RawFragment = nil, "", ""
			ref = uCopy.String()
			refURL = &uCopy
		}
	} else {
		ref = mediaReferer(raw)
		if ref == "" {
			return cachedReferer{}
		}
		var err error
		refURL, err = url.Parse(ref)
		if err != nil {
			return cachedReferer{}
		}
	}
	parts := parseOriginParts(refURL)
	if !parts.valid {
		return cachedReferer{}
	}
	beforeQuery, _, _ := strings.Cut(ref, "?")
	return cachedReferer{
		parts:       parts,
		originSlash: formatOrigin(parts.scheme, parts.host, parts.port) + "/",
		beforeQuery: beforeQuery,
		valid:       true,
	}
}

func mediaRefererForParsed(ref cachedReferer, policy string, targetURL *url.URL, targetCanonHost string, targetCanonOK bool, audioURL *url.URL, audioCanonHost string, audioCanonOK bool) string {
	if !ref.valid || policy == "no-referrer" {
		return ""
	}
	crossOrigin, downgrade := false, false
	checkTarget := func(u *url.URL, canonHost string, canonOK bool) bool {
		if u == nil {
			return true
		}
		scheme := strings.ToLower(u.Scheme)
		if (scheme != "http" && scheme != "https") || !canonOK {
			return false
		}
		port := normalizedDefaultPort(scheme, u.Port())
		if scheme != ref.parts.scheme || canonHost != ref.parts.host || port != ref.parts.port {
			crossOrigin = true
		}
		if ref.parts.scheme == "https" && scheme == "http" {
			downgrade = true
		}
		return true
	}
	if !checkTarget(targetURL, targetCanonHost, targetCanonOK) ||
		!checkTarget(audioURL, audioCanonHost, audioCanonOK) {
		return ""
	}
	switch policy {
	case "same-origin":
		if crossOrigin {
			return ""
		}
	case "origin", "origin-when-cross-origin", "unsafe-url":
		// These policies allow an origin on downgrade.
	default:
		if downgrade {
			return ""
		}
	}
	if crossOrigin || policy == "origin" || policy == "strict-origin" {
		return ref.originSlash
	}
	return ref.beforeQuery
}

func mediaRefererForTargets(raw, policy string, targets ...string) string {
	ref := mediaReferer(raw)
	origin, valid := webOrigin(ref)
	if !valid || policy == "no-referrer" {
		return ""
	}
	crossOrigin, downgrade := false, false
	for _, target := range targets {
		if target == "" {
			continue
		}
		targetOrigin, ok := webOrigin(target)
		if !ok {
			return ""
		}
		crossOrigin = crossOrigin || targetOrigin != origin
		downgrade = downgrade || strings.HasPrefix(origin, "https://") && strings.HasPrefix(targetOrigin, "http://")
	}
	switch policy {
	case "same-origin":
		if crossOrigin {
			return ""
		}
	case "origin", "origin-when-cross-origin", "unsafe-url":
		// These policies allow an origin on downgrade.
	default:
		if downgrade {
			return ""
		}
	}
	if crossOrigin || policy == "origin" || policy == "strict-origin" {
		return origin + "/"
	}
	beforeQuery, _, _ := strings.Cut(ref, "?")
	return beforeQuery
}

func refererIsOrigin(referer string) bool {
	origin, valid := webOrigin(referer)
	return valid && referer == origin+"/"
}

// SameOrigin reports whether two web addresses share scheme, host and port. It is the guard that
// keeps a page script or iframe postMessage from claiming another site's address: an address bar
// or Referer may only be inherited from an address Go's own WebView already observed, or from a
// frame whose postMessage origin the browser itself verified. Unparsable or non-web addresses are
// never the same origin as anything, so they can only fall back to Go's observation.
func SameOrigin(a, b string) bool {
	left, ok := webOrigin(a)
	if !ok {
		return false
	}
	right, ok := webOrigin(b)
	if !ok {
		return false
	}
	return left == right
}

// webOrigin returns the scheme://host:port origin of a web address, with the scheme and host
// lowercased and a scheme-default port dropped so ":443" and the bare host agree. The host goes
// through canonicalHost, the same IDNA/lowercase/trailing-dot pipeline hostTierOf classifies with,
// so a name the browser would resolve to localhost cannot be spelled past an origin comparison.
func webOrigin(raw string) (string, bool) {
	return webOriginWithDot(raw, false)
}

// serializedOrigin returns the HTML ASCII serialization of a web address's
// origin (<scheme>://<host>[:<port>]), preserving a single trailing root dot in
// DNS hostnames per https://html.spec.whatwg.org/multipage/browsers.html#ascii-serialisation-of-an-origin.
func serializedOrigin(raw string) (string, bool) {
	return webOriginWithDot(raw, true)
}

func webOriginWithDot(raw string, preserveTrailingDot bool) (string, bool) {
	if strings.ContainsRune(raw, '\\') {
		// Same parser differential as webFrameURL: a backslash in the authority makes the
		// browser and net/url disagree about which host a URL names, so it is never an origin.
		return "", false
	}
	trimmed := strings.TrimSpace(stripControlBytes(raw))
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", false
	}
	return webOriginFromParsed(u, preserveTrailingDot)
}

// canonicalHost validates an IP literal or normalizes a DNS name to lowercase ASCII with mapped
// label separators and no trailing root dot.
func canonicalHost(host string) (string, bool) {
	return canonicalHostWithDot(host, false)
}

// fastCanonicalASCIIHost handles strictly valid lowercase NR-LDH ASCII hostnames
// (no uppercase, no ':', no '\', no non-ASCII, no leading/trailing hyphen, no
// "--" at label positions 2..3 such as punycode "xn--", labels 1..63, total 1..253).
// Every host accepted here is returned verbatim by idna.Lookup.ToASCII.
func fastCanonicalASCIIHost(host string, preserveTrailingDot bool) (string, bool) {
	if host == "" {
		return "", false
	}
	trailingDot := host[len(host)-1] == '.'
	trimmed := host
	if trailingDot {
		trimmed = host[:len(host)-1]
	}
	if len(trimmed) == 0 || len(trimmed) > 253 {
		return "", false
	}
	labelStart := 0
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if b == '.' {
			labelLen := i - labelStart
			if labelLen == 0 || labelLen > 63 || trimmed[labelStart] == '-' || trimmed[i-1] == '-' {
				return "", false
			}
			if labelLen >= 4 && trimmed[labelStart+2] == '-' && trimmed[labelStart+3] == '-' {
				return "", false
			}
			labelStart = i + 1
			continue
		}
		if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-') {
			return "", false
		}
	}
	labelLen := len(trimmed) - labelStart
	if labelLen == 0 || labelLen > 63 || trimmed[labelStart] == '-' || trimmed[len(trimmed)-1] == '-' {
		return "", false
	}
	if labelLen >= 4 && trimmed[labelStart+2] == '-' && trimmed[labelStart+3] == '-' {
		return "", false
	}
	if preserveTrailingDot && trailingDot {
		return host, true
	}
	return trimmed, true
}

func canonicalHostWithDot(host string, preserveTrailingDot bool) (string, bool) {
	if fast, ok := fastCanonicalASCIIHost(host, preserveTrailingDot); ok {
		return fast, true
	}
	if strings.IndexFunc(host, func(r rune) bool {
		return r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return "", false
	}
	host = strings.ToLower(host)
	if fast, ok := fastCanonicalASCIIHost(host, preserveTrailingDot); ok {
		return fast, true
	}
	if strings.ContainsRune(host, ':') {
		// IPv6 literals and their interface zones are outside the DNS IDNA rules.
		if _, err := netip.ParseAddr(host); err != nil {
			return "", false
		}
		return host, true
	}
	ascii, err := idna.Lookup.ToASCII(host)
	trailingDot := strings.HasSuffix(ascii, ".")
	host = strings.TrimSuffix(ascii, ".")
	if err != nil || host == "" || len(host) > 253 {
		return "", false
	}
	// The lookup profile does not enforce DNS length limits.
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 {
			return "", false
		}
	}
	if preserveTrailingDot && trailingDot {
		return host + ".", true
	}
	return host, true
}

// hostTier classifies where a URL's host lives: loopback, link-local, unspecified, multicast,
// private (RFC1918/ULA), or the public internet. It only reads the literal address, so a public
// name that resolves to a LAN address is still public as far as the sniffer is concerned; the
// point is to stop a public page from steering the user at their own router, cloud metadata
// endpoint, or a machine on the same LAN.
type hostTier int

const (
	tierPublic hostTier = iota
	tierPrivate
	tierLoopback
	tierLinkLocal
)

var (
	carrierGradeNAT      = netip.MustParsePrefix("100.64.0.0/10")
	awsIPv6IMDS          = netip.MustParseAddr("fd00:ec2::254")
	alibabaIPv4IMDS      = netip.MustParseAddr("100.100.100.200")
	ipv4LimitedBroadcast = netip.MustParseAddr("255.255.255.255")
)

var (
	nat64Local = netip.MustParsePrefix("64:ff9b:1::/48")
)

// hostTierOf classifies the literal host of a parsed URL and reports whether the host is valid.
func hostTierOf(u *url.URL) (hostTier, bool) {
	return hostTierFor(u, true)
}

// pageHostTierOf classifies the initiating page without elevating privilege
// from speculative transition/NAT64 embedded IPv4 encodings.
func pageHostTierOf(u *url.URL) (hostTier, bool) {
	return hostTierFor(u, false)
}

func hostTierFor(u *url.URL, conservativeTarget bool) (hostTier, bool) {
	if u == nil {
		return tierPublic, false
	}
	host, ok := canonicalHost(u.Hostname())
	if !ok {
		return tierPublic, false
	}
	return hostTierForCanonicalHost(host, conservativeTarget), true
}

func hostTierForCanonicalHost(host string, conservativeTarget bool) hostTier {
	var addr netip.Addr
	// A DNS hostname starting with an ASCII letter and containing no ':' cannot be
	// an IPv4, IPv6, or legacy IPv4 literal, avoiding netip/strconv work on every domain.
	if len(host) > 0 && (host[0] < 'a' || host[0] > 'z' || strings.IndexByte(host, ':') >= 0) {
		var err error
		addr, err = netip.ParseAddr(host)
		if err != nil {
			addr = parseLegacyIPv4(host)
		}
	}
	if !addr.IsValid() {
		// canonicalHost already rejects malformed IPv6 literals. Apply DNS
		// suffix rules here so an IPv6 zone cannot match them.
		if strings.IndexByte(host, ':') < 0 {
			if host == "localhost" || strings.HasSuffix(host, ".localhost") {
				return tierLoopback
			}
			if netx.IsCloudMetadataHost(host) {
				return tierLinkLocal
			}
			if host == "local" || strings.HasSuffix(host, ".local") {
				return tierPrivate
			}
		}
		return tierPublic
	}
	// An IPv4-mapped IPv6 address (::ffff:127.0.0.1) is the same host as its IPv4 form.
	addr = addr.Unmap().WithZone("")
	tier := addressHostTier(addr)
	if addr.Is6() {
		for _, embedded := range embeddedIPv4(addr, conservativeTarget) {
			if !embedded.IsValid() {
				continue
			}
			if innerTier := addressHostTier(embedded); tierRank(innerTier) > tierRank(tier) {
				tier = innerTier
			}
		}
	}
	return tier
}

func addressHostTier(addr netip.Addr) hostTier {
	switch {
	case addr.IsLoopback():
		return tierLoopback
	case addr.IsUnspecified() || (addr.Is4() && addr.As4()[0] == 0):
		// Unspecified addresses and IPv4's "this network" range can reach the local host.
		return tierLoopback
	case addr.IsLinkLocalUnicast() || addr == awsIPv6IMDS || addr == alibabaIPv4IMDS || addr == ipv4LimitedBroadcast:
		return tierLinkLocal
	case addr.IsMulticast():
		return tierLinkLocal
	case addr.IsPrivate() || carrierGradeNAT.Contains(addr) || nat64Local.Contains(addr):
		return tierPrivate
	}
	return tierPublic
}

// embeddedIPv4 extracts the IPv4 endpoints carried by a transition address.
func embeddedIPv4(addr netip.Addr, includeAmbiguousNAT64 bool) [6]netip.Addr {
	mode := netx.EmbeddedIPv4NAT64LocalCanonical96
	if includeAmbiguousNAT64 {
		mode = netx.EmbeddedIPv4NAT64LocalAmbiguous
	}
	return netx.UnwrapEmbeddedIPv4s(addr, mode)
}

// parseLegacyIPv4 handles the short, integer, octal and hexadecimal forms recognized by the
// browser's URL parser. netip.ParseAddr intentionally accepts only canonical dotted decimal.
func parseLegacyIPv4(host string) netip.Addr {
	return netx.ParseLegacyIPv4(host, true)
}

// tierRank orders how local a tier is, so a page and a capture can be compared.
func tierRank(t hostTier) int {
	switch t {
	case tierLoopback:
		return 3
	case tierLinkLocal:
		return 2
	case tierPrivate:
		return 1
	}
	return 0
}

// SniffTargetAllowed reports whether a stream discovered on pageURL may be collected. A public
// page must not steer the user at loopback, link-local (including the cloud metadata endpoints),
// multicast, unspecified or RFC1918/ULA addresses: that is the classic SSRF pivot from an
// untrusted page into the viewer's own machine and LAN. A page the user opened on a local, LAN or
// loopback address keeps working, including LAN IPTV, because a capture may then reach anything no
// more local than the page itself.
func SniffTargetAllowed(pageURL, streamURL string) bool {
	if strings.ContainsRune(streamURL, '\\') || strings.ContainsRune(pageURL, '\\') {
		// net/url sees the backslash as part of the authority while the browser folds it into a
		// slash, so a target like "http://127.0.0.1\@evil.example/live.m3u8" would be checked as
		// one host and fetched as another. Refuse to reason about it at all.
		return false
	}
	stream, err := url.Parse(strings.TrimSpace(streamURL))
	if err != nil {
		return false
	}
	target, ok := hostTierOf(stream)
	if !ok {
		return false
	}
	if target == tierPublic {
		return true
	}
	page, err := url.Parse(strings.TrimSpace(pageURL))
	if err != nil || (page.Scheme != "http" && page.Scheme != "https") {
		// Without a usable page address nothing local may be reached.
		return false
	}
	pageTier, ok := pageHostTierOf(page)
	return ok && tierRank(target) <= tierRank(pageTier)
}

func sniffParsedTargetAllowed(pageTier hostTier, pageTierOK, pageHasBackslash bool, targetTier hostTier, targetOK bool) bool {
	if pageHasBackslash || !targetOK {
		return false
	}
	if targetTier == tierPublic {
		return true
	}
	return pageTierOK && tierRank(targetTier) <= tierRank(pageTier)
}

var (
	simpleHostByte = func() [256]bool {
		var t [256]bool
		for c := 'a'; c <= 'z'; c++ {
			t[c] = true
		}
		for c := '0'; c <= '9'; c++ {
			t[c] = true
		}
		t['.'] = true
		t['-'] = true
		return t
	}()
	simplePathByte = func() [256]bool {
		var t [256]bool
		for c := 0x21; c < 0x7f; c++ {
			t[c] = true
		}
		for _, bad := range []byte{'%', '#', '?', '[', ']', '"', '<', '>', '^', '`', '{', '|', '}', '\\'} {
			t[bad] = false
		}
		return t
	}()
	simpleQueryByte = func() [256]bool {
		var t [256]bool
		for c := 0x21; c < 0x7f; c++ {
			t[c] = true
		}
		t['#'] = false
		t['\\'] = false
		return t
	}()
)

// parseSimpleHTTPURL parses a clean lowercase absolute http/https URL directly
// into a caller-supplied url.URL without heap allocation. It rejects all leading/
// trailing whitespace, control bytes, backslashes, userinfo, IPv6 brackets,
// percent escapes, fragments, dot-segments, empty queries, uppercase scheme/host,
// and non-ASCII bytes so any such input falls back to the full pipeline + url.Parse.
func parseSimpleHTTPURL(raw string, dst *url.URL) bool {
	var schemeLen int
	if len(raw) > 8 && raw[0] == 'h' && raw[1] == 't' && raw[2] == 't' && raw[3] == 'p' {
		if raw[4] == 's' && raw[5] == ':' && raw[6] == '/' && raw[7] == '/' {
			schemeLen = 5
		} else if raw[4] == ':' && raw[5] == '/' && raw[6] == '/' {
			schemeLen = 4
		} else {
			return false
		}
	} else {
		return false
	}
	scheme := raw[:schemeLen]
	rest := raw[schemeLen+3:]
	if rest == "" {
		return false
	}
	// Scan authority (host[:port]): strictly lowercase [a-z0-9.-], optional :digits.
	hostEnd := 0
	colonPos := -1
	for hostEnd < len(rest) {
		b := rest[hostEnd]
		if b == '/' || b == '?' {
			break
		}
		if b == ':' {
			if colonPos >= 0 || hostEnd == 0 {
				return false
			}
			colonPos = hostEnd
			hostEnd++
			continue
		}
		if colonPos >= 0 {
			if b < '0' || b > '9' {
				return false
			}
		} else if !simpleHostByte[b] {
			return false
		}
		hostEnd++
	}
	if hostEnd == 0 || (colonPos >= 0 && colonPos == hostEnd-1) {
		return false
	}
	host := rest[:hostEnd]
	rem := rest[hostEnd:]

	var path, rawQuery string
	if len(rem) > 0 && rem[0] == '/' {
		pathEnd := 1
		for pathEnd < len(rem) {
			b := rem[pathEnd]
			if !simplePathByte[b] {
				if b == '?' {
					break
				}
				return false
			}
			if b == '.' && rem[pathEnd-1] == '/' {
				return false
			}
			pathEnd++
		}
		path = rem[:pathEnd]
		rem = rem[pathEnd:]
	}
	if len(rem) > 0 {
		if rem[0] != '?' || len(rem) == 1 {
			return false
		}
		q := rem[1:]
		for i := 0; i < len(q); i++ {
			if !simpleQueryByte[q[i]] {
				return false
			}
		}
		rawQuery = q
	}
	*dst = url.URL{
		Scheme:   scheme,
		Host:     host,
		Path:     path,
		RawQuery: rawQuery,
	}
	return true
}

func safeAudioParsed(pageTier hostTier, pageTierOK, pageHasBackslash bool, frameTier hostTier, frameTierOK, frameHasBackslash bool, raw string, dst *url.URL) (string, *url.URL, string, bool) {
	if raw == "" || len(raw) > 8192 || pageHasBackslash || frameHasBackslash {
		return "", nil, "", false
	}
	var (
		trimmed string
		u       *url.URL
	)
	if parseSimpleHTTPURL(raw, dst) {
		trimmed = raw
		u = dst
	} else {
		if hasControlBytes(raw) {
			return "", nil, "", false
		}
		trimmed = strings.TrimSpace(raw)
		if trimmed == "" || strings.ContainsRune(trimmed, '\\') {
			return "", nil, "", false
		}
		var err error
		u, err = url.Parse(trimmed)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return "", nil, "", false
		}
	}
	canonHost, canonOK := canonicalHost(u.Hostname())
	if !canonOK {
		return "", nil, "", false
	}
	tier := hostTierForCanonicalHost(canonHost, true)
	if !sniffParsedTargetAllowed(pageTier, pageTierOK, pageHasBackslash, tier, true) ||
		!sniffParsedTargetAllowed(frameTier, frameTierOK, frameHasBackslash, tier, true) {
		return "", nil, "", false
	}
	return trimmed, u, canonHost, true
}

func canSkipResolveReference(rawURL string, u *url.URL) bool {
	if u.Scheme == "" || u.Opaque != "" || u.User != nil || u.RawPath != "" ||
		u.Fragment != "" || u.RawFragment != "" || u.OmitHost || u.ForceQuery || u.Host == "" {
		return false
	}
	// Verify rawURL has exact lowercase scheme + "://" + u.Host + u.Path [+ "?" + u.RawQuery].
	wantLen := len(u.Scheme) + 3 + len(u.Host) + len(u.Path)
	if u.RawQuery != "" {
		wantLen += 1 + len(u.RawQuery)
	}
	if len(rawURL) != wantLen {
		return false
	}
	if !strings.HasPrefix(rawURL, u.Scheme) || rawURL[len(u.Scheme):len(u.Scheme)+3] != "://" {
		return false
	}
	hostOff := len(u.Scheme) + 3
	if rawURL[hostOff:hostOff+len(u.Host)] != u.Host {
		return false
	}
	pathOff := hostOff + len(u.Host)
	if rawURL[pathOff:pathOff+len(u.Path)] != u.Path {
		return false
	}
	if u.RawQuery != "" && (rawURL[pathOff+len(u.Path)] != '?' || rawURL[pathOff+len(u.Path)+1:] != u.RawQuery) {
		return false
	}
	if u.Path != "" {
		if u.Path[0] != '/' || strings.Contains(u.Path, "/.") {
			return false
		}
		for i := 0; i < len(u.Path); i++ {
			b := u.Path[i]
			// Reject bytes that net/url.EscapedPath would percent-encode or reinterpret.
			if b <= 0x20 || b >= 0x7f || b == '%' || b == '?' || b == '#' || b == '[' || b == ']' || b == '"' || b == '<' || b == '>' || b == '^' || b == '`' || b == '{' || b == '|' || b == '}' || b == '\\' {
				return false
			}
		}
	}
	return true
}

func hostAlreadyNormalized(scheme, host string) bool {
	if host == "" {
		return false
	}
	colonIdx := -1
	if host[0] == '[' {
		closeIdx := strings.IndexByte(host, ']')
		if closeIdx < 0 {
			return false
		}
		// Lowercase check inside IPv6 address (before any zone '%').
		zoneEnd := closeIdx
		if z := strings.IndexByte(host[:closeIdx], '%'); z >= 0 {
			zoneEnd = z
		}
		for i := 1; i < zoneEnd; i++ {
			if host[i] >= 'A' && host[i] <= 'Z' {
				return false
			}
		}
		if closeIdx+1 < len(host) && host[closeIdx+1] == ':' {
			colonIdx = closeIdx + 1
		}
	} else {
		for i := 0; i < len(host); i++ {
			b := host[i]
			if b >= 'A' && b <= 'Z' {
				return false
			}
			if b == ':' {
				colonIdx = i
			}
		}
	}
	if colonIdx >= 0 {
		port := host[colonIdx+1:]
		trimmed := strings.TrimLeft(port, "0")
		if (scheme == "http" && trimmed == "80") || (scheme == "https" && trimmed == "443") {
			return false
		}
	}
	return true
}

func canonicalStreamKeyFromParsed(rawURL string, u *url.URL, cleanRaw bool) string {
	if cleanRaw && hostAlreadyNormalized(u.Scheme, u.Host) {
		return rawURL
	}
	uCopy := *u
	model.NormalizeURLSchemeHost(&uCopy)
	return uCopy.String()
}

type cachedFrameScope struct {
	tier         hostTier
	tierOK       bool
	hasBackslash bool
	origin       string
	parts        originParts
	bareValid    bool
}

type cachedHrefEntry struct {
	href string
	base *url.URL
	rule *siteRule
	mode string
	ref  cachedReferer
}

// ParseSniffedJSON takes the JSON string returned by DrainSniffedJS and turns it into
// classified SniffedStream values. Relative URLs are resolved against the requesting frame,
// with pageURL as a fallback. Non-media and tracking-only entries are dropped, and
// duplicate URLs are emitted once (a primary classification wins over a backup one).
func ParseSniffedJSON(rawJSON, pageURL, pageTitle, userAgent string) []SniffedStream {
	return ParseSnifferDrain(rawJSON).streams(pageURL, pageTitle, userAgent, false)
}

// Streams classifies the drain's media captures using the given fallback
// request context. Keep one observation per URL and frame route so the
// collector can retire each owner independently.
func (drain SnifferDrain) Streams(pageURL, pageTitle, userAgent string) []SniffedStream {
	return drain.streams(pageURL, pageTitle, userAgent, true)
}

func (drain SnifferDrain) streams(pageURL, pageTitle, userAgent string, perFrame bool) []SniffedStream {
	out := make([]SniffedStream, 0, len(drain.items))
	pageURL = strings.TrimSpace(stripControlBytes(pageURL))
	pageTitle = strings.TrimSpace(stripControlBytes(pageTitle))
	userAgent = strings.TrimSpace(stripControlBytes(userAgent))
	pageHasBackslash := strings.ContainsRune(pageURL, '\\')
	base, baseErr := url.Parse(pageURL)
	baseWeb := !pageHasBackslash && baseErr == nil && base != nil && (base.Scheme == "http" || base.Scheme == "https")
	var (
		pageOrigin    string
		pageTier      hostTier
		pageTierOK    bool
		pageParts     originParts
		pageCachedRef cachedReferer
	)
	if baseWeb {
		pageOrigin, _ = webOriginFromParsed(base, true)
		pageTier, pageTierOK = pageHostTierOf(base)
		pageParts = parseOriginParts(base)
		pageCachedRef = buildCachedReferer(pageURL, base, baseErr)
	}
	baseRule, baseMode := siteForPage(base)
	now := time.Now()
	seen := make(map[streamCaptureKey]int, len(drain.items))
	// A full-sync table is the complete statement about live registrations: the host applies
	// RetireFrameEpochs before adding these streams, and that call retires every
	// registration-tagged capture whose exact owner the table omits.
	_, fullSync := drain.FrameEpochs[frameRetireSyncKey]
	var epochMap map[frameEpochMapKey]frameEpochEntry
	if len(drain.FrameEpochs) > 0 {
		epochMapPtr := acquireFrameEpochMap(drain.FrameEpochs)
		defer releaseFrameEpochMap(epochMapPtr)
		epochMap = *epochMapPtr
	}
	var (
		scopeCache map[string]cachedFrameScope
		hrefCache  map[string]cachedHrefEntry
		// Lazily populated only if an iframe item carries FrameAncestors.
		pageSchemefulDone   bool
		pageSchemefulScheme string
		pageSchemefulSite   string
		pageSchemefulOK     bool
	)
	resolveScope := func(scope string) cachedFrameScope {
		if scope == "" {
			return cachedFrameScope{}
		}
		if scope == pageURL {
			return cachedFrameScope{
				tier:         pageTier,
				tierOK:       pageTierOK,
				hasBackslash: pageHasBackslash,
				origin:       pageOrigin,
				parts:        pageParts,
				bareValid:    baseWeb && base.Hostname() != "" && pageURL == base.Scheme+"://"+base.Host,
			}
		}
		if sc, ok := scopeCache[scope]; ok {
			return sc
		}
		var sc cachedFrameScope
		sc.hasBackslash = strings.ContainsRune(scope, '\\')
		if !sc.hasBackslash {
			if su, err := url.Parse(strings.TrimSpace(scope)); err == nil && (su.Scheme == "http" || su.Scheme == "https") {
				sc.tier, sc.tierOK = pageHostTierOf(su)
				sc.origin, _ = webOriginFromParsed(su, true)
				sc.parts = parseOriginParts(su)
				sc.bareValid = su.Hostname() != "" && scope == su.Scheme+"://"+su.Host
			}
		}
		if scopeCache == nil {
			scopeCache = make(map[string]cachedFrameScope, 4)
		}
		scopeCache[scope] = sc
		return sc
	}
	resolveHref := func(rawHref string) (cachedHrefEntry, bool) {
		if rawHref == "" {
			return cachedHrefEntry{}, false
		}
		if rawHref == pageURL && baseWeb && base.Hostname() != "" {
			return cachedHrefEntry{
				href: pageURL,
				base: base,
				rule: baseRule,
				mode: baseMode,
				ref:  pageCachedRef,
			}, true
		}
		if entry, ok := hrefCache[rawHref]; ok {
			return entry, entry.base != nil
		}
		href := webFrameURL(rawHref)
		if href == "" {
			if hrefCache == nil {
				hrefCache = make(map[string]cachedHrefEntry, 4)
			}
			hrefCache[rawHref] = cachedHrefEntry{}
			return cachedHrefEntry{}, false
		}
		parsed, err := url.Parse(href)
		if err != nil {
			if hrefCache == nil {
				hrefCache = make(map[string]cachedHrefEntry, 4)
			}
			hrefCache[rawHref] = cachedHrefEntry{}
			return cachedHrefEntry{}, false
		}
		r, m := siteForPage(parsed)
		entry := cachedHrefEntry{
			href: href,
			base: parsed,
			rule: r,
			mode: m,
			ref:  buildCachedReferer(href, parsed, nil),
		}
		if hrefCache == nil {
			hrefCache = make(map[string]cachedHrefEntry, 4)
		}
		hrefCache[rawHref] = entry
		return entry, true
	}

	for i := range drain.items {
		item := &drain.items[i]
		// The preload never tags a capture both top-frame and inside an iframe, so conflicting
		// metadata can only be forged. Treating it as a top-frame capture would hand it the
		// page's reach over local and LAN targets, so drop it outright.
		if item.TopFrame && item.Frame != "" {
			continue
		}
		top := item.isTopFrame()
		// Emitting an evicted registration's queued capture here would let the caller's Add
		// resurrect the registration RetireFrameEpochs just retired, so mirror that call exactly:
		// a registration tag is live only when its own key is in the complete table (a present
		// key also lets the epoch check below drop an observation the table orders behind).
		var reportedEpoch uint64
		var hasReportedEpoch bool
		if item.Frame != "" {
			if entry, ok := epochMap[frameEpochMapKey{frame: item.Frame, reg: item.FrameReg}]; ok &&
				(item.FrameReg == 0 || entry.canonical) {
				reportedEpoch = entry.epoch
				hasReportedEpoch = true
			}
			if fullSync && item.FrameReg != 0 && !hasReportedEpoch {
				continue
			}
		}
		if (top && drain.Page.Href != "" && item.Epoch != drain.Page.Epoch) ||
			(hasReportedEpoch && reportedEpoch > item.Epoch) {
			continue
		}
		// Fast path: clean absolute http/https URLs carry no control bytes,
		// backslashes, or leading/trailing whitespace and parse directly onto the stack.
		var targetURLBuf url.URL
		var targetURL *url.URL
		var rawURL string
		var cleanRaw bool
		if parseSimpleHTTPURL(item.URL, &targetURLBuf) {
			rawURL = item.URL
			targetURL = &targetURLBuf
			cleanRaw = true
		} else {
			rawURL = strings.TrimSpace(stripControlBytes(item.URL))
			// A backslash URL names one host to the browser and another to net/url, so it is never a
			// capture, whatever the item's other fields claim.
			if rawURL == "" || strings.ContainsRune(rawURL, '\\') {
				continue
			}
		}
		// The frame's own security scope, kept separate from the HTTP Referer fallback below.
		// A top-frame capture belongs to the page the user opened. An iframe may only claim the
		// origin the browser itself reported for its message; an opaque (sandboxed) or unverified
		// frame, including one whose origin trimFrames shed, has no local reach of its own.
		frameScope := pageURL
		frameRecorded := false
		var scopeInfo cachedFrameScope
		if top {
			scopeInfo = resolveScope(pageURL)
		} else {
			frameScope = ""
			if item.Frame != "" {
				if item.FrameOrigin != nil || item.FrameReg != 0 {
					frameRecorded = true
					if item.FrameOrigin != nil && *item.FrameOrigin != "" {
						cand := *item.FrameOrigin
						sc := resolveScope(cand)
						if sc.bareValid {
							frameScope = cand
							scopeInfo = sc
						}
					}
				} else if origin, recorded := drain.VerifiedFrameOrigins[item.Frame]; recorded {
					frameScope = origin
					frameRecorded = true
					scopeInfo = resolveScope(frameScope)
				}
			}
		}

		itemBase := base
		itemBaseErr := baseErr
		rule, mode := baseRule, baseMode
		refCache := pageCachedRef
		if item.Href != "" {
			if entry, ok := resolveHref(item.Href); ok {
				vouched := false
				if !item.TopFrame && item.Frame != "" && frameRecorded {
					vouched = scopeInfo.bareValid && scopeInfo.parts.valid && entry.ref.parts.valid && scopeInfo.parts == entry.ref.parts
				} else {
					vouched = pageParts.valid && entry.ref.parts.valid && pageParts == entry.ref.parts
				}
				if vouched {
					itemBase = entry.base
					itemBaseErr = nil
					rule, mode = entry.rule, entry.mode
					refCache = entry.ref
				}
			}
		}

		// Parse targetURL ONCE per drained item (fallback path for relative or non-simple URLs).
		if targetURL == nil {
			var targetErr error
			targetURL, targetErr = url.Parse(rawURL)
			if targetErr != nil {
				continue
			}
			cleanRaw = canSkipResolveReference(rawURL, targetURL)
			if itemBaseErr == nil && itemBase != nil && !cleanRaw {
				targetURL = itemBase.ResolveReference(targetURL)
				rawURL = targetURL.String()
				cleanRaw = canSkipResolveReference(rawURL, targetURL)
			}
		}

		itemMime := item.mime()
		format, kind, ok := classifyParsedStreamURL(targetURL, itemMime)
		var siteID string
		suppressed := item.Source == "site.suppressed"
		if rule != nil {
			siteID = rule.ID
			if rule.exclude(targetURL, itemMime) {
				continue
			}
			if !ok && opaqueResponseType(itemMime) && rule.directMedia(targetURL) {
				format, kind, ok = classifyParsedStreamURL(targetURL, "video/mp4")
			}
		}
		if suppressed {
			switch siteID {
			case "bilibili", "ixigua", "douyin", "youku", "tencent-video", "mgtv", "xiaohongshu":
			default:
				continue
			}
			if !rule.mediaHost(targetURL.Hostname()) {
				continue
			}
		} else if !ok {
			continue
		}
		// A public page must not be able to steer playback at the viewer's own machine or LAN,
		// and neither may a cross-origin or opaque iframe borrow the top page's reach: the
		// requesting frame's own verified origin has to reach the target too.
		targetCanonHost, targetCanonOK := canonicalHost(targetURL.Hostname())
		var targetTier hostTier
		if targetCanonOK {
			targetTier = hostTierForCanonicalHost(targetCanonHost, true)
		}
		if !sniffParsedTargetAllowed(pageTier, pageTierOK, pageHasBackslash, targetTier, targetCanonOK) ||
			!sniffParsedTargetAllowed(scopeInfo.tier, scopeInfo.tierOK, scopeInfo.hasBackslash, targetTier, targetCanonOK) {
			continue
		}
		hint := item.Source == "media.hint"
		if hint && kind == StreamPrimary {
			kind = StreamBackup
		}
		var (
			audio          string
			audioURLBuf    url.URL
			audioURL       *url.URL
			audioCanonHost string
			audioCanonOK   bool
		)
		if item.AudioURL != "" {
			audio, audioURL, audioCanonHost, audioCanonOK = safeAudioParsed(
				pageTier, pageTierOK, pageHasBackslash,
				scopeInfo.tier, scopeInfo.tierOK, scopeInfo.hasBackslash,
				item.AudioURL, &audioURLBuf,
			)
			if audio == rawURL {
				audio, audioURL, audioCanonHost, audioCanonOK = "", nil, "", false
			}
		}
		if kind != StreamAd && item.Source == "site.dash" && (siteID == "bilibili" || siteID == "ixigua") {
			kind = StreamPrimary
		}
		duration := item.DurationSec
		if !(duration > 0 && duration < time.Duration(1<<63-1).Seconds()) {
			duration = 0
		}
		if mode == "" {
			if item.MediaMode == "live" {
				mode = "live"
			} else if duration > 0 || item.MediaMode == "vod" {
				mode = "vod"
			}
		}
		if mode == "live" {
			duration = 0
		}
		quality := strings.TrimSpace(stripControlBytes(item.Quality))
		if len(quality) > 64 {
			quality = ""
		}
		mediaID := siteMediaID(siteID, item.MediaID)
		safeReferer := mediaRefererForParsed(refCache, item.RefPolicy, targetURL, targetCanonHost, targetCanonOK, audioURL, audioCanonHost, audioCanonOK)
		// The stored frame scope is the verified origin, never the Referer: PlaybackContext
		// re-checks it and must not be able to promote an opaque frame back to the page.
		frameOrigin := scopeInfo.origin
		// Only a capture the preload explicitly confirmed with a matching request or
		// response episode ID may lift an episode-mismatch block. A site.playurl item
		// whose episode ID fell back to the page route is display-only: Go used to treat
		// every site.playurl capture as confirmation, so an ID-less response could
		// restore a stream an explicit mismatched episode had already suppressed.
		confirmed := false
		if !suppressed && item.Confirmed && rule != nil &&
			(item.Source == "site.playurl" || item.Source == "site.dash" || item.Source == "site.chapter") {
			if rule.mediaHost(targetURL.Hostname()) {
				confirmed = true
			}
		}
		opaqueAncestor := false
		crossSiteAncestor := false
		if !top && len(item.FrameAncestors) > 0 {
			if !pageSchemefulDone {
				pageSchemefulScheme, pageSchemefulSite, pageSchemefulOK = cookieSchemefulSite(pageOrigin)
				pageSchemefulDone = true
			}
			if !pageSchemefulOK || len(item.FrameAncestors) > 32 {
				opaqueAncestor = true
			} else {
				for _, rawAnc := range item.FrameAncestors {
					ancOrigin, _ := serializedOrigin(rawAnc)
					if ancOrigin == "" {
						opaqueAncestor = true
						break
					}
					ancScheme, ancSite, ancOK := cookieSchemefulSite(ancOrigin)
					if !ancOK {
						opaqueAncestor = true
						break
					}
					if ancScheme != pageSchemefulScheme || ancSite != pageSchemefulSite {
						crossSiteAncestor = true
					}
				}
			}
		}
		stream := SniffedStream{
			MediaMode:         mode,
			DurationSec:       duration,
			SiteID:            siteID,
			MediaID:           mediaID,
			AudioURL:          audio,
			Quality:           quality,
			URL:               rawURL,
			Referer:           safeReferer,
			UserAgent:         userAgent,
			PageTitle:         pageTitle,
			Format:            format,
			Kind:              kind,
			DetectedAt:        now,
			frame:             item.Frame,
			frameEpoch:        item.Epoch,
			frameReg:          item.FrameReg,
			topFrame:          top,
			hint:              hint,
			domTimeline:       item.DOMTimeline,
			suppressed:        suppressed,
			episodeMismatch:   suppressed && item.EpisodeMismatch,
			episodeStale:      suppressed && item.EpisodeStale,
			confirmed:         confirmed,
			omitReferer:       safeReferer == "",
			refPolicy:         item.RefPolicy,
			pageOrigin:        pageOrigin,
			frameOrigin:       frameOrigin,
			unverifiedFrame:   !top && frameOrigin == "",
			opaqueAncestor:    opaqueAncestor,
			crossSiteAncestor: crossSiteAncestor,
			chapter:           item.Source == "site.chapter" && siteID == "cctv",
		}
		if suppressed {
			out = append(out, stream)
			continue
		}
		key := streamCaptureKey{url: canonicalStreamKeyFromParsed(rawURL, targetURL, cleanRaw)}
		if perFrame {
			// Mirror the preload's capture key: a frame ID re-registered under a new token is a
			// different capture even at the same URL and epoch, and an untagged observation never
			// shares the top document's key.
			key.frame, key.epoch = item.Frame, item.Epoch
			key.frameReg, key.top = item.FrameReg, top
		}
		if idx, dup := seen[key]; dup {
			// URL-only deduplication normally merges into the first observation, but an earlier
			// markup hint is not a capture: merging a confirmed capture of another registration
			// into it would keep the hint's provenance and drop the capture's Referer and
			// companion. Rebase the entry on the confirmed capture and keep the hint only for
			// the classification fields it can still refine. A same-registration confirmation
			// keeps the ordinary in-place merge, which clears the hint itself.
			if out[idx].hint && !stream.hint && !sameStreamOwner(out[idx], stream) &&
				ownerSelectionBeats(stream, out[idx]) {
				merged := stream
				mergeSniffedStream(&merged, out[idx])
				out[idx] = merged
				continue
			}
			mergeSniffedStream(&out[idx], stream)
			continue
		}
		seen[key] = len(out)
		out = append(out, stream)
	}
	return out
}

func siteMediaID(site, raw string) string {
	if site == "tencent-video" {
		site = "tencent"
	}
	id, found := strings.CutPrefix(raw, site+":")
	if site == "" || !found || id == "" || len(raw) > 192 {
		return ""
	}
	for _, c := range id {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
			c == '_' || c == '-' || c == ':' || c == '=') {
			return ""
		}
	}
	return raw
}

// SameOriginOriginString compares a bare origin (scheme://host[:port], as event.origin reports
// it) with a full address.
func SameOriginOriginString(origin, href string) bool {
	return bareWebOrigin(origin) && SameOrigin(origin, href)
}

func isControlByteRune(r rune) bool {
	return r < 0x20 || r >= 0x7f && r <= 0x9f || r == 0x061c ||
		r == 0x200e || r == 0x200f || r >= 0x202a && r <= 0x202e ||
		r >= 0x2066 && r <= 0x206f
}

func hasControlBytes(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			return true
		}
		if b >= 0x80 {
			return strings.IndexFunc(s[i:], isControlByteRune) >= 0
		}
	}
	return false
}

// stripControlBytes removes header and log control characters and Unicode bidi controls
// from page-provided URLs, titles and request context.
func stripControlBytes(s string) string {
	if !hasControlBytes(s) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if isControlByteRune(r) {
			return -1
		}
		return r
	}, s)
}

// snifferPreloadScript is injected before every page script (and every frame when
// PreloadAllFrames is set). It only records candidate URLs; classification happens in Go.
const snifferPreloadScript = `(function () {
  "use strict";
  try {
    var pageWindow = window;
    if (pageWindow.__kankanSnifferInstalled) { return; }
    var MAX_ITEMS = 128;
    var MAX_URL_LEN = 8192;
    var MAX_CHARS = 262144;
    var MAX_HARD_CHARS = MAX_CHARS + 4096;
    var nonce = "{{NONCE}}";
    // Keep the secret in this outer closure. The public bridge function's source can be inspected.
    var bridgeSecret = "{{BRIDGE_SECRET}}";
    var topFrame = pageWindow.top === pageWindow;
    var sendToTop = !topFrame && typeof window.postMessage === "function" ?
      window.postMessage.bind(window.top) : null;
    // Keep the data path independent of page overrides of built-in methods.
    var defineProperty = Object.defineProperty;
    var getDescriptor = Object.getOwnPropertyDescriptor;
    var create = Object.create;
    var freeze = Object.freeze;
    var setPrototypeOf = Object.setPrototypeOf;
    var objectKeys = Object.keys;
    var arrayPush = bindCall(Array.prototype.push);
    var arrayShift = bindCall(Array.prototype.shift);
    var arraySlice = bindCall(Array.prototype.slice);
    var arraySplice = bindCall(Array.prototype.splice);
    var arrayJoin = bindCall(Array.prototype.join);
    var weakAdd = bindCall(WeakSet.prototype.add);
    var weakHas = bindCall(WeakSet.prototype.has);
    var hasOwn = bindCall(Object.prototype.hasOwnProperty);
    var charCodeAt = bindCall(String.prototype.charCodeAt);
    var stringSlice = bindCall(String.prototype.slice);
    var stringTrim = bindCall(String.prototype.trim);
    var stringLower = bindCall(String.prototype.toLowerCase);
    var stringIndex = bindCall(String.prototype.indexOf);
    var stringLastIndex = bindCall(String.prototype.lastIndexOf);
    var decodeURLComponent = decodeURIComponent;
    var max = Math.max;
    var stringify = JSON.stringify;
    var parseJSON = JSON.parse;
    var isSafeInteger = Number.isSafeInteger;
    var isFiniteNumber = Number.isFinite;
    // URL and its prototype getters are snapshotted here, before any page script runs: a page
    // that later replaces window.URL must not be able to steer route tracking or URL resolution.
    var nativeURL = URL;
    var urlProtocol = nativeGetter(nativeURL.prototype, "protocol");
    var urlOrigin = nativeGetter(nativeURL.prototype, "origin");
    var urlHostname = nativeGetter(nativeURL.prototype, "hostname");
    var urlHref = nativeGetter(nativeURL.prototype, "href");
    var urlPathname = nativeGetter(nativeURL.prototype, "pathname");
    var urlSearch = nativeGetter(nativeURL.prototype, "search");
    var urlHash = nativeGetter(nativeURL.prototype, "hash");
    var messageProto = window.MessageEvent && window.MessageEvent.prototype;
    var messageOrigin = nativeGetter(messageProto, "origin");
    var messageData = nativeGetter(messageProto, "data");
    var messageSource = nativeGetter(messageProto, "source");
    var windowProto = window.Window && window.Window.prototype;
    var windowParent = nativeGetter(windowProto, "parent");
    var windowLocation = nativeGetter(windowProto, "location");
    var locationProto = window.Location && window.Location.prototype;
    var locationHref = nativeGetter(locationProto, "href");
    var locationAncestorOrigins = nativeGetter(locationProto, "ancestorOrigins") ||
      nativeGetter(pageWindow.location, "ancestorOrigins");
    var stopMessage = window.Event && bindCall(window.Event.prototype.stopImmediatePropagation);
    var wallNow = Date.now.bind(Date);
    var performance = window.performance;
    var perfNow = performance && typeof performance.now === "function" ?
      performance.now.bind(performance) : function () { return 0; };
    var timeOrigin = performance && performance.timeOrigin;

    function bindCall(method) {
      return Function.call.bind(method);
    }

    function nativeGetter(proto, name) {
      var descriptor = proto && getDescriptor(proto, name);
      return descriptor && descriptor.get && bindCall(descriptor.get);
    }

    function defineBridge(name, value) {
      defineProperty(pageWindow, name, {
        __proto__: null, value: value, writable: false, configurable: false, enumerable: false
      });
    }

    function privateList() {
      // Inherited indexed setters and Array species must never observe private entries.
      return setPrototypeOf([], null);
    }

    defineBridge("__kankanSnifferInstalled", true);

    function captureTime() {
      return typeof timeOrigin === "number" ? timeOrigin + perfNow() : wallNow();
    }

    function frameHref() {
      var href = pageWindow.location && pageWindow.location.href;
      return typeof href === "string" && href.length <= MAX_URL_LEN ? href : "";
    }

    function pageKey(href) {
      try {
        // nativeURL, not the global URL: the page may have replaced window.URL to make its own
        // route look like another one.
        var u = new nativeURL(href);
        var hash = stringSlice(urlHash(u), 1);
        return urlOrigin(u) + urlPathname(u) + urlSearch(u) +
          (hash[0] === "!" || stringIndex(hash, "/") >= 0 || stringIndex(hash, "?") >= 0 ? urlHash(u) : "");
      } catch (e) { return href; }
    }

    // webOriginOf returns the scheme://host[:port] origin of a web address, or "" when the value
    // is not http(s). It is the JS twin of the Go-side webOrigin, used to compare a claim against
    // the origin the browser reported.
    function webOriginOf(href) {
      try {
        if (typeof href !== "string" || !href) { return ""; }
        var u = new nativeURL(href);
        var protocol = urlProtocol(u);
        return protocol === "http:" || protocol === "https:" ? urlOrigin(u) : "";
      } catch (e) { return ""; }
    }

    function verifiedFrameOrigin(event) {
      if (!messageOrigin) { return ""; }
      var origin = messageOrigin(event);
      return typeof origin === "string" && origin.length <= 512 ? webOriginOf(origin) : "";
    }

    // verifiedFrameAncestors walks source.parent up to pageWindow to verify the
    // exact ancestor chain length (RFC 6265bis §5.2.1). Same-origin intermediate
    // frames are read directly via cur.location.href; cross-origin intermediate
    // frames (including sibling subdomains such as a.example.com -> b.example.com
    // -> c.example.com, where cur.location.href throws SecurityError) consult the
    // subframe's location.ancestorOrigins (validated against the browser-verified
    // depth and top origin). If ancestorOrigins is unavailable, empty, or invalid,
    // fail closed by pushing "" so Go marks the frame chain opaque.
    function readWindowParent(win) {
      if (!win) { return null; }
      return windowParent ? windowParent(win) : win.parent;
    }
    function readWindowOrigin(win) {
      if (!win) { return ""; }
      var loc = windowLocation ? windowLocation(win) : win.location;
      if (!loc) { return ""; }
      var href = locationHref ? locationHref(loc) : loc.href;
      return webOriginOf(href);
    }
    function frameAncestorOrigins() {
      if (!locationAncestorOrigins) { return undefined; }
      try {
        var loc = windowLocation ? windowLocation(pageWindow) : pageWindow.location;
        var list = loc && locationAncestorOrigins(loc);
        if (list && typeof list.length === "number" && list.length > 0 && list.length <= 32) {
          var out = privateList();
          for (var i = 0; i < list.length; i++) {
            var raw = list[i];
            arrayPush(out, typeof raw === "string" && raw.length <= 512 ? raw : "");
          }
          return out;
        }
      } catch (e) {}
      return undefined;
    }
    function verifiedFrameAncestors(source, item) {
      var out = privateList();
      try {
        var topOrigin = readWindowOrigin(pageWindow);
        var nodes = privateList();
        var cur = readWindowParent(source);
        var depth = 0;
        while (cur && cur !== pageWindow && depth < 32) {
          depth++;
          arrayPush(nodes, cur);
          var next = readWindowParent(cur);
          if (!next || next === cur) { arrayPush(out, ""); return out; }
          cur = next;
        }
        if (cur !== pageWindow) { arrayPush(out, ""); return out; }
        if (nodes.length === 0) { return out; }
        var reported = null;
        var rawList = item && hasOwn(item, "ancestorOrigins") ? item.ancestorOrigins : null;
        if (rawList && typeof rawList.length === "number" && rawList.length === nodes.length + 1) {
          var lastOrigin = typeof rawList[rawList.length - 1] === "string" ? webOriginOf(rawList[rawList.length - 1]) : "";
          if (topOrigin && lastOrigin === topOrigin) {
            reported = rawList;
          }
        }
        for (var i = 0; i < nodes.length; i++) {
          var ancOrigin = "";
          try { ancOrigin = readWindowOrigin(nodes[i]); } catch (e) { ancOrigin = ""; }
          if (!ancOrigin && reported) {
            var cand = reported[i];
            ancOrigin = typeof cand === "string" && cand.length <= 512 ? webOriginOf(cand) : "";
          }
          arrayPush(out, ancOrigin);
          if (!ancOrigin) { return out; }
        }
      } catch (e) {
        arrayPush(out, "");
      }
      return out;
    }

    var lastHref = frameHref();
    var routeKey = pageKey(lastHref);
    var epoch = 0;
    var captureGeneration = 0;
    var routePerfStart = 0;
    var perfSince = 0;
    var perfScanIdx = 0;
    var acceptFrameSince = 0;

    // Resolve relative URLs against the observing frame before forwarding them.
    function absoluteURL(value) {
      if (typeof value !== "string") { return ""; }
      var raw = stringTrim(value);
      // URL construction normalizes backslashes, so reject them before resolution.
      if (stringIndex(raw, "\\") >= 0) { return ""; }
      if (!raw || raw[0] === "#") { return raw; }
      try {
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
        return urlHref(new nativeURL(raw, base));
      } catch (e) { return raw; }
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
    function mimePriority(value, url) {
      if (typeof value !== "string") { return 0; }
      var semicolon = stringIndex(value, ";");
      switch (stringLower(stringTrim(semicolon < 0 ? value : stringSlice(value, 0, semicolon)))) {
        case "application/vnd.apple.mpegurl":
        case "application/x-mpegurl":
        case "application/mpegurl":
        case "audio/mpegurl":
        case "audio/x-mpegurl":
        case "application/dash+xml":
          return 3;
        case "video/x-flv":
        case "video/flv":
        case "flv-application/octet-stream":
        case "video/mp4":
        case "video/webm":
          return 2;
        case "video/mp2t":
          return 1;
        case "application/octet-stream":
        case "binary/octet-stream":
          return url ? queryPriority(url, true) : 0;
        default:
          return 0;
      }
    }

    function isMediaMime(value) {
      return mimePriority(value) > 0;
    }

    function urlPath(value) {
      var path = value;
      var hash = stringIndex(path, "#");
      if (hash >= 0) { path = stringSlice(path, 0, hash); }
      var query = stringIndex(path, "?");
      if (query >= 0) { path = stringSlice(path, 0, query); }
      var scheme = stringIndex(path, "://");
      if (scheme >= 0) {
        var slash = stringIndex(path, "/", scheme + 3);
        path = slash < 0 ? "" : stringSlice(path, slash);
      }
      if (stringIndex(path, "%") >= 0) {
        try { path = decodeURLComponent(path); } catch (e) {}
      }
      var end = path.length;
      while (end > 0 && path[end - 1] === "/") { end--; }
      if (end !== path.length) { path = stringSlice(path, 0, end); }
      var start = stringLastIndex(path, "/") + 1;
      var semicolon = stringIndex(path, ";", start);
      return stringLower(stringSlice(path, start, semicolon < 0 ? path.length : semicolon));
    }

    function pathPriority(path) {
      switch (pathExtension(path)) {
        case "m3u8": case "mpd": return 3;
        case "flv": case "mp4": case "webm": case "mkv": case "mov": return 2;
        case "ts": case "m4s": return 1;
        default: return 0;
      }
    }

    // pathExtension reads the final path segment's extension. A leading dot
    // names a dotfile, not an extension, exactly as Go's pathExtension requires
    // the dot to follow the first character.
    function pathExtension(path) {
      var dot = stringLastIndex(path, ".");
      return dot <= 0 ? "" : stringSlice(path, dot + 1);
    }

    function queryPriority(value, binary) {
      var start = stringIndex(value, "?");
      var end = stringIndex(value, "#");
      if (start < 0 || (end >= 0 && end < start)) { return 0; }
      if (end < 0) { end = value.length; }
      for (var i = start + 1; i < end;) {
        var next = stringIndex(value, "&", i);
        if (next < 0 || next > end) { next = end; }
        var pair = stringSlice(value, i, next);
        i = next + 1;
        var separator = stringIndex(pair, "=");
        var decoded;
        try {
          if (separator < 0) {
            pair = decodeQueryComponent(pair);
            separator = stringIndex(pair, "=");
            if (separator < 0) { continue; }
            decoded = stringSlice(pair, separator + 1);
          } else {
            decoded = decodeQueryComponent(stringSlice(pair, separator + 1));
          }
        } catch (e) { continue; }
        decoded = stringTrim(decoded);
        var priority = pathPriority(urlPath(decoded));
        if (priority) { return priority; }
        var key = stringLower(decodeQueryKey(stringSlice(pair, 0, separator)));
        if (key === "format" || key === "content_type" || key === "mime_type" || binary && (key === "type" || key === "mime")) {
          if (decoded === "video_mp4" || decoded === "video_webm") { return 2; }
          var typed = mimePriority(decoded);
          if (typed) { return typed; }
          var lower = stringLower(decoded);
          if (lower === "hls" || lower === "dash") { return 3; }
          var ext = pathPriority("." + lower);
          if (ext) { return ext; }
        }
      }
      return 0;
    }

    function decodeQueryKey(value) {
      try { return decodeQueryComponent(value); } catch (e) { return ""; }
    }

    function decodeQueryComponent(value) {
      var plus = stringIndex(value, "+");
      var start = 0;
      var out = "";
      while (plus >= 0) {
        out += stringSlice(value, start, plus) + " ";
        start = plus + 1;
        plus = stringIndex(value, "+", start);
      }
      return decodeURLComponent(start ? out + stringSlice(value, start) : value);
    }

    // Match only the supported URL schemes without exposing the input via RegExp statics.
    function streamScheme(value) {
      var colon = stringIndex(value, "://");
      if (colon < 4 || colon > 5) { return ""; }
      var scheme = stringLower(stringSlice(value, 0, colon));
      switch (scheme) {
        case "http": case "https": case "rtmp": case "rtmps": case "rtsp": case "rtsps": return scheme;
        default: return "";
      }
    }

    function urlPriority(value) {
      if (typeof value !== "string" || !value) { return 0; }
      var scheme = streamScheme(value);
      if (scheme && scheme[0] === "r") { return 2; }
      return pathPriority(urlPath(value)) || queryPriority(value, false);
    }

    function looksLikeMediaURL(value) {
      return urlPriority(value) > 0;
    }

    function isStaticAssetURL(value) {
      if (typeof value !== "string" || !value) { return false; }
      switch (pathExtension(urlPath(value))) {
        case "js": case "mjs": case "css": case "png": case "jpg": case "jpeg":
        case "gif": case "webp": case "avif": case "svg": case "ico": case "woff":
        case "woff2": case "ttf": case "otf": case "eot": case "map": case "wasm": case "json":
          return true;
        default:
          return false;
      }
    }

    function isMediaCandidate(url, mime) {
      return mimePriority(mime, url) > 0 || looksLikeMediaURL(url);
    }

    function evidence(url, mime, source) {
      var priority = mimePriority(mime, url);
      if (!priority && !looksLikeMediaURL(url)) { return 0; }
      return (source === "media.hint" ? 1 : 5) + priority;
    }

    function siteExtractorSource(source) {
      return source === "site.playurl" || source === "site.dash" || source === "site.chapter";
    }

    function sourceRank(source) {
      if (source === "site.dash" || source === "site.chapter") { return 4; }
      if (source === "site.playurl") { return 3; }
      if (!source) { return 0; }
      return source === "media.hint" ? 1 : 2;
    }

    // Merge independently observed fields before deduplication. The DOM may
    // announce duration after a DASH pair has already been acknowledged.
    function enrich(entry, prior) {
      if (!prior) { return; }
      if (entry.source === "site.suppressed") {
        if (prior.source === "site.suppressed" && !prior.episodeMismatch) {
          entry.episodeMismatch = undefined;
          entry.episodeStale = undefined;
        }
        return;
      }
      if (prior.source === "site.suppressed") {
        // Only matching episode evidence may lift an episode-mismatch
        // suppression. A permanent ad/companion suppression is never
        // overridden by a site-extractor entry.
        if (!prior.episodeMismatch || !siteExtractorSource(entry.source) || entry.confirmed !== true) {
          entry.source = "site.suppressed";
          entry.episodeMismatch = prior.episodeMismatch;
        }
        return;
      }
      var confirmedSource = entry.confirmed === true && siteExtractorSource(entry.source) ? entry.source :
        prior.confirmed === true && siteExtractorSource(prior.source) ? prior.source : "";
      // Capture both confirmations before sourceRank can overwrite entry.source.
      // confirmedSource already describes the unmutated observation; evaluating
      // entryConfirmed afterwards would see a promoted source and disagree.
      var entryConfirmed = entry.confirmed === true && siteExtractorSource(entry.source);
      var priorConfirmed = prior.confirmed === true && siteExtractorSource(prior.source);
      var chapter = entry.source === "site.chapter" || prior.source === "site.chapter";
      var oldMimeRank = evidence(prior.url, prior.mime, prior.source);
      var newMimeRank = evidence(entry.url, entry.mime, entry.source);
      var oldDirectMime = mimePriority(prior.mime);
      var newDirectMime = mimePriority(entry.mime);
      var keepPriorMime = oldMimeRank > newMimeRank || oldMimeRank === newMimeRank &&
        (oldDirectMime > newDirectMime || oldDirectMime === newDirectMime && (prior.mime || !entry.mime));
      if (keepPriorMime) {
        entry.mime = prior.mime;
      }
      var oldSourceRank = sourceRank(prior.source);
      var newSourceRank = sourceRank(entry.source);
      if (oldSourceRank > newSourceRank || oldSourceRank === newSourceRank && keepPriorMime) {
        entry.source = prior.source;
      }
      if (priorConfirmed && !entryConfirmed) {
        // A confirmed DASH pairing carries episode provenance. An unconfirmed
        // or ID-less observation must neither replace nor attach companion audio
        // onto a confirmed entry.
        entry.audioURL = prior.audioURL;
      } else if (entryConfirmed && !priorConfirmed) {
        // Upgrading an unconfirmed capture to confirmed must not inherit
        // unconfirmed companion audio as if it were episode-confirmed.
      } else if (!entry.audioURL) {
        entry.audioURL = prior.audioURL;
      }
      if (!entry.quality) { entry.quality = prior.quality; }
      if (entryConfirmed && !priorConfirmed) {
        // The confirming observation owns mediaID: an upgrade to confirmed never
        // inherits the provisional observation's mediaID, and an empty value means
        // the confirming observation named no episode, so the display ID is dropped.
        if (!entry.mediaID) { entry.mediaID = undefined; }
      } else if (priorConfirmed && !entryConfirmed) {
        // The confirmed observation owns mediaID, including when it named none: a
        // later provisional observation must not refill it.
        entry.mediaID = prior.mediaID;
      } else if (!entry.mediaID) {
        entry.mediaID = prior.mediaID;
      }
      // MIME can come from a network observation, while only the site extractor
      // can vouch for the episode match.
      entry.confirmed = confirmedSource ? true : undefined;
      if (confirmedSource && !siteExtractorSource(entry.source)) { entry.source = confirmedSource; }
      if (!entry.refPolicy || prior.refPolicy === "no-referrer") { entry.refPolicy = prior.refPolicy; }
      if (!entry.mediaMode || entry.domTimeline && prior.durationSec && !prior.domTimeline ||
          !entry.durationSec && entry.mediaMode !== "live") {
        entry.mediaMode = prior.mediaMode || entry.mediaMode;
        entry.durationSec = prior.durationSec;
        entry.domTimeline = prior.domTimeline;
      }
      if (chapter && entry.domTimeline) {
        entry.mediaMode = "vod";
        entry.durationSec = undefined;
        entry.domTimeline = undefined;
      }
    }

    function changedEntry(entry, prior) {
      return !prior || entry.mime !== prior.mime || entry.source !== prior.source ||
        entry.mediaMode !== prior.mediaMode || entry.durationSec !== prior.durationSec ||
        entry.audioURL !== prior.audioURL || entry.quality !== prior.quality ||
        entry.mediaID !== prior.mediaID || entry.domTimeline !== prior.domTimeline || entry.refPolicy !== prior.refPolicy ||
        entry.confirmed !== prior.confirmed || entry.episodeMismatch !== prior.episodeMismatch ||
        entry.episodeStale !== prior.episodeStale ||
        entry.frameOrigin !== prior.frameOrigin || entry.frameReg !== prior.frameReg;
    }

    function entryPriority(item) {
      if (item.source === "site.suppressed") { return 4; }
      if (item.source === "site.dash" || item.source === "site.chapter") { return 3; }
      return item.source === "media.hint" ? 1 :
        max(urlPriority(item.url), mimePriority(item.mime, item.url));
    }

    // collectorPriority mirrors Go's StreamCollector.streamPriority over exactly
    // the classification the drain applies: ClassifyStreamURL's scheme, host and
    // HTML rejection, format resolution and ad labelling, then the media.hint
    // downgrade, the self-companion clear and the site.dash upgrade. The bounded
    // emission evidence must outlive exactly the entries the collector keeps. A
    // video-only site.dash capture is primary at priority 2, equal to the first
    // MP4 the collector retains, while an audio-paired DASH capture ranks 3.
    function collectorPriority(item) {
      var url = item.url;
      if (typeof url !== "string" || !url || stringIndex(url, "\\") >= 0) { return 0; }
      var scheme = streamScheme(url);
      if (!scheme) { return 0; }
      // Go's url.Parse reads "https:///path" as an empty authority, while the
      // page URL parser folds the first path segment into the host. Go rejects
      // the empty host before any MIME or path resolution.
      if (charCodeAt(url, stringIndex(url, "://") + 3) === 47) { return 0; }
      var host = "";
      try { host = stringLower(urlHostname(new nativeURL(url))); } catch (e) { return 0; }
      if (stringTrim(host) === "") { return 0; }
      var mime = item.mime;
      if (typeof mime !== "string") { mime = ""; }
      var semicolon = stringIndex(mime, ";");
      mime = stringLower(stringTrim(semicolon < 0 ? mime : stringSlice(mime, 0, semicolon)));
      var format;
      if (scheme === "http" || scheme === "https") {
        // A response the browser decoded as HTML is not media, whatever its
        // path extension says: Go rejects it before resolving a format.
        if (mime === "text/html" || mime === "application/xhtml+xml") { return 0; }
        format = streamFormatOf(url, item.mime);
      } else {
        format = scheme;
      }
      if (!format) { return 0; }
      var kind = streamKindOfFormat(format);
      if (isAdStreamURL(url)) { kind = "ad"; }
      if (item.source === "media.hint" && kind === "primary") { kind = "backup"; }
      if (kind !== "ad" && item.source === "site.dash" && site &&
          (site.id === "bilibili" || site.id === "ixigua")) { kind = "primary"; }
      if (kind === "primary") {
        // Go clears a companion equal to the video URL before ranking, so a
        // self-pair is not evidence of a separate audio track.
        if (item.audioURL && item.audioURL !== url) { return 3; }
        return format === "hls" || format === "dash" ? 3 : 2;
      }
      return kind === "backup" ? 1 : 0;
    }

    // streamFormatOf mirrors ClassifyStreamURL's format resolution: the URL path
    // extension first, then the response MIME type, then an embedded or query
    // format hint.
    function streamFormatOf(url, mime) {
      var scheme = streamScheme(url);
      if (scheme && scheme[0] === "r") { return scheme; }
      var format = formatForExtension(pathExtension(urlPath(url)));
      if (format) { return format; }
      format = formatForMime(mime);
      if (format) { return format; }
      return queryMediaFormat(url, isBinaryMime(mime));
    }

    function formatForExtension(ext) {
      switch (ext) {
        case "m3u8": return "hls";
        case "mpd": return "dash";
        case "flv": return "flv";
        case "ts": return "ts";
        case "m4s": return "m4s";
        case "mp4": return "mp4";
        case "webm": return "webm";
        case "mkv": return "mkv";
        case "mov": return "mov";
        default: return "";
      }
    }

    function formatForMime(value) {
      if (typeof value !== "string") { return ""; }
      var semicolon = stringIndex(value, ";");
      switch (stringLower(stringTrim(semicolon < 0 ? value : stringSlice(value, 0, semicolon)))) {
        case "application/vnd.apple.mpegurl":
        case "application/x-mpegurl":
        case "application/mpegurl":
        case "audio/mpegurl":
        case "audio/x-mpegurl": return "hls";
        case "application/dash+xml": return "dash";
        case "video/x-flv":
        case "video/flv":
        case "flv-application/octet-stream": return "flv";
        case "video/mp2t": return "ts";
        case "video/mp4": return "mp4";
        case "video/webm": return "webm";
        default: return "";
      }
    }

    function isBinaryMime(value) {
      if (typeof value !== "string") { return false; }
      var semicolon = stringIndex(value, ";");
      var mime = stringLower(stringTrim(semicolon < 0 ? value : stringSlice(value, 0, semicolon)));
      return mime === "application/octet-stream" || mime === "binary/octet-stream";
    }

    // queryMediaFormat is the format-returning twin of queryPriority, matching
    // Go's queryStreamFormat.
    function queryMediaFormat(value, binary) {
      var start = stringIndex(value, "?");
      var end = stringIndex(value, "#");
      if (start < 0 || (end >= 0 && end < start)) { return ""; }
      if (end < 0) { end = value.length; }
      for (var i = start + 1; i < end;) {
        var next = stringIndex(value, "&", i);
        if (next < 0 || next > end) { next = end; }
        var pair = stringSlice(value, i, next);
        i = next + 1;
        var separator = stringIndex(pair, "=");
        var key, decoded;
        try {
          if (separator < 0) {
            decoded = decodeQueryComponent(pair);
            separator = stringIndex(decoded, "=");
            if (separator < 0) { continue; }
            key = stringSlice(decoded, 0, separator);
            decoded = stringSlice(decoded, separator + 1);
          } else {
            key = stringSlice(pair, 0, separator);
            decoded = decodeQueryComponent(stringSlice(pair, separator + 1));
          }
        } catch (e) { continue; }
        decoded = stringTrim(decoded);
        if (stringIndex(decoded, ".") >= 0 || stringIndex(decoded, "%") >= 0) {
          var embedded = formatForExtension(pathExtension(urlPath(decoded)));
          if (embedded) { return embedded; }
        }
        key = stringLower(decodeQueryKey(key));
        if (key === "mime_type" || key === "content_type" || key === "format" || binary) {
          if (key === "format" || key === "type" || key === "mime" || key === "mime_type" || key === "content_type") {
            var hint = stringLower(decoded);
            var marker = stringIndex(hint, "video_");
            while (marker >= 0) {
              hint = stringSlice(hint, 0, marker) + "video/" + stringSlice(hint, marker + 6);
              marker = stringIndex(hint, "video_", marker + 6);
            }
            var typed = formatForMime(hint);
            if (typed) { return typed; }
            if (hint === "hls" || hint === "dash") { return hint; }
            var ext = formatForExtension(hint);
            if (ext) { return ext; }
          }
        }
      }
      return "";
    }

    function streamKindOfFormat(format) {
      switch (format) {
        case "hls": case "dash": case "flv": case "mp4":
        case "rtmp": case "rtmps": case "rtsp": case "rtsps":
          return "primary";
        default:
          return format ? "backup" : "";
      }
    }

    // isAdStreamURL mirrors Go's isAdURL so ad traffic is ranked as disposable
    // in the emission evidence exactly as the collector ranks it. Go reads the
    // decoded u.Path, so percent-encoded segments such as "/%61ds/" and
    // "%2Fads%2F" are ad paths too; malformed escapes keep the raw path as the
    // other URL helpers do.
    function isAdStreamURL(url) {
      try {
        var u = new nativeURL(url);
        var host = stringLower(urlHostname(u));
        if (startsWith(host, "stat.") || startsWith(host, "log.")) { return true; }
        var start = 0;
        for (var i = 0; i <= host.length; i++) {
          if (i === host.length || charCodeAt(host, i) === 46) {
            if (adHostLabel(stringSlice(host, start, i))) { return true; }
            start = i + 1;
          }
        }
        var path = stringLower(urlPathname(u));
        if (stringIndex(path, "%") >= 0) {
          try { path = stringLower(decodeURLComponent(path)); } catch (e) {}
        }
        start = 0;
        for (var j = 0; j <= path.length; j++) {
          if (j === path.length || charCodeAt(path, j) === 47) {
            if (adPathSegment(stringSlice(path, start, j))) { return true; }
            start = j + 1;
          }
        }
      } catch (e) {}
      return false;
    }

    function adHostLabel(label) {
      switch (label) {
        case "doubleclick": case "googlesyndication": case "adservice": case "adsystem":
        case "ads": case "tracking": case "beacon": case "preroll": case "vast": case "vmap":
          return true;
        default: return false;
      }
    }

    function adPathSegment(segment) {
      var semicolon = stringIndex(segment, ";");
      if (semicolon >= 0) { segment = stringSlice(segment, 0, semicolon); }
      var dot = stringLastIndex(segment, ".");
      if (dot > 0) { segment = stringSlice(segment, 0, dot); }
      switch (segment) {
        case "ads": case "preroll": case "beacon": case "vast": case "vmap":
          return true;
        default: return false;
      }
    }

    var ownEntries = new WeakSet();
    var captures = privateList();
    var seenMap = create(null);
    var MAX_MEDIA_HISTORY = 64;
    var mediaHistory = privateList();
    var mediaHistoryMap = create(null);
    var emittedMedia = create(null);
    var emittedURLs = privateList();
    var mediaLookupEvicted = false;
    var lastBatch = null;
    var frames = create(null);
    var frameKeys = privateList();
    var frameRevision = 0;
    // pendingRetirements keeps the (frame, reg) -> epoch retirements the host has not yet
    // acknowledged. A trimmed retry can omit an epoch, and the frame table can evict the
    // registration that owns it before the next complete drain, so neither the pending batch nor
    // the live table is a reliable carrier on its own. Entries stay here until an acknowledged
    // envelope actually transmitted them, so an evicted registration's retirement cannot be lost
    // and leave its stale capture in the collector forever.
    var pendingRetirements = privateList();
    // retirementSeq numbers every queued (or re-queued) retirement. Acknowledging a full sync
    // clears the retirements its complete table settled, and this boundary keeps a retirement
    // queued after that table was built: its registration may have advanced or been evicted
    // since, and no later record would name it.
    var retirementSeq = 0;
    // retireSyncNeeded records that the bounded queue had to drop an unacknowledged retirement.
    // Its registration may already be gone from the frame table, so no later record would name
    // it and the host could keep its stale capture forever. The next complete page record then
    // asks the host to retire every registration its table omits.
    var retireSyncNeeded = false;
    // retireSyncGen increments on every overflow, so an ack clears retireSyncNeeded only when no
    // newer overflow happened after the envelope it acknowledges was built.
    var retireSyncGen = 0;
    // frameRevShed records that a page record left this preload without the complete current
    // frame-epoch table: trimFrames shed entries to fit its envelope, or an ack left a retirement
    // queued for the next record. The host compares page records by every field, including
    // frameRevision, and skips an unchanged page, so the next record that restores the shed
    // epochs must advertise a strictly newer revision. Otherwise the retirement epoch a trimmed
    // retry omitted would never reach the collector.
    var frameRevShed = false;
    // Every accepted (frame, origin) registration gets a fresh monotonic token. Captures are
    // stamped with it and with the origin the top window verified at receipt, so a capture kept
    // from an earlier registration can never be re-read under a later registration's origin after
    // trimFrames or the frameKeys cap has shed the original record.
    var frameRegistration = 0;

    // The queue is deliberately not published on window. It holds captures that arrived from
    // cross-origin iframes through verified postMessage events, and a page script that could read
    // it would learn those frames' stream URLs and their Referers. The only reader of the private
    // state is the authenticated bridge entry point this IIFE installs at its end.
    // A retained page (including one in BFCache) must never acknowledge a different
    // document's batch. Keep a distinct prefix for each preload instance, spelled with a
    // fixed "kb-" head so a batch ID is recognizable as the preload's own.
    var batchPrefix = "kb-" + wallNow().toString(36) + "-" + Math.random().toString(36).slice(2) + "-";
    var batchSequence = 0;

    function captureKey(item) {
      // Acknowledging a capture from an old frame route must not hide the same URL on a new one.
      // The registration token is part of the route: a frame ID evicted and re-registered under
      // another origin can observe the same (frame, epoch, url), and its capture must neither
      // inherit the earlier registration's companion and policy through the history merge nor be
      // suppressed by the earlier registration's acknowledgement. Top-frame captures have no
      // frame and keep the bare URL key; iframe captures always carry the token the top window
      // assigned when it accepted their message (a child-local capture has none, so 0).
      return item.frame ? item.frame + ":" + item.epoch + ":" + (item.frameReg || 0) + ":" + item.url : item.url;
    }

    function currentFrame(item) {
      var frame = frames[item.frame];
      if (!frame) { return true; }
      // (frame, frameReg) is the owner identity. A frame ID evicted and registered again under a
      // new token is a different owner, so the later registration's epoch may not retire a
      // capture the earlier registration made. Only a capture stamped by the current registration
      // -- or a legacy one without a token -- is ordered by the current epoch.
      if (item.frameReg && frame.reg !== item.frameReg) { return true; }
      return item.epoch >= frame.epoch;
    }

    function retainMatching(items, index, keep) {
      var retained = privateList();
      for (var i = 0; i < items.length; i++) {
        var item = items[i];
        if (!keep(item)) { continue; }
        index[captureKey(item)] = retained.length;
        arrayPush(retained, item);
      }
      return retained;
    }

    function retainCurrent(items, index) {
      return retainMatching(items, index, currentFrame);
    }

    // keepAfterFullSync reports whether an unsent or historical capture may survive an
    // acknowledged full sync. Top-frame captures, untagged captures, and captures from
    // registrations created after the full-sync table was built always survive; any earlier
    // registration-tagged capture whose owner was omitted or ordered behind by the table was
    // retired by the host and must not be emitted on later periodic or manual drains.
    function keepAfterFullSync(item, transmitted) {
      if (!item || !item.frame || !item.frameReg) { return true; }
      if (item.frameReg > transmitted.maxReg) { return true; }
      var live = transmitted.entries[item.frame];
      if (!live || live.reg !== item.frameReg) { return false; }
      return item.epoch >= live.epoch;
    }

    function pruneFullSync(transmitted) {
      if (!transmitted || !transmitted.sync) { return; }
      seenMap = create(null);
      captures = retainMatching(captures, seenMap, function (item) {
        return keepAfterFullSync(item, transmitted);
      });
      mediaHistoryMap = create(null);
      mediaHistory = retainMatching(mediaHistory, mediaHistoryMap, function (item) {
        return keepAfterFullSync(item, transmitted);
      });
    }

    // advanceFrame records one browser-verified frame registration and returns its token, or 0
    // when the message cannot claim the frame route. The token survives epoch advances of the same
    // registration; a record re-created after eviction always receives a new one.
    function advanceFrame(frame, source, origin, epoch) {
      var old = frames[frame];
      if (old && (old.source !== source || old.origin !== origin)) { return 0; }
      if (old && epoch < old.epoch) { return 0; }
      var advanced = old && epoch > old.epoch;
      var reg = old ? old.reg : ++frameRegistration;
      if (!old) {
        arrayPush(frameKeys, frame);
        if (frameKeys.length > MAX_ITEMS) {
          // The evicted record's retirement is safe: an epoch advance queued it in
          // pendingRetirements below, which outlives the frame table.
          delete frames[arrayShift(frameKeys)];
        }
      }
      frames[frame] = { __proto__: null, source: source, origin: origin, epoch: epoch, reg: reg };
      if (epoch > (old ? old.epoch : 0)) {
        // This registration's own advance retires the captures Go already holds for it. Keep the
        // epoch until an acknowledged drain actually carried it: the retry's page record can be
        // trimmed, and the frame record can be evicted before a complete drain restores it.
        if (advanced) { queueRetirement(frame, reg, epoch); }
        frameRevision++;
        seenMap = create(null);
        captures = retainCurrent(captures, seenMap);
        mediaHistoryMap = create(null);
        mediaHistory = retainCurrent(mediaHistory, mediaHistoryMap);
        // An unacknowledged batch is a serialized snapshot kept before this advance. A retry
        // resends it verbatim, so the same registration's now-stale captures have to be dropped
        // from that snapshot too -- the page record that would let Go filter them is exactly the
        // part trimFrames sheds first when the envelope is full.
        retainBatch();
      }
      return reg;
    }

    // queueRetirement records one unacknowledged retirement. Retirements of one registration
    // collapse to its highest epoch; the list is bounded like the frame table so a page that
    // churns registrations cannot grow it without bound.
    function queueRetirement(frame, reg, epoch) {
      if (!frame || !reg || !epoch) { return; }
      retirementSeq++;
      for (var i = 0; i < pendingRetirements.length; i++) {
        var entry = pendingRetirements[i];
        if (entry.frame === frame && entry.reg === reg) {
          if (epoch > entry.epoch) { entry.epoch = epoch; }
          entry.seq = retirementSeq;
          return;
        }
      }
      arrayPush(pendingRetirements, { __proto__: null, frame: frame, reg: reg, epoch: epoch, seq: retirementSeq });
      if (pendingRetirements.length > MAX_ITEMS) {
        // The dropped entry can outlive its frame record, and its stale capture would then never
        // be retired. Arm a full sync so the next complete record retires every registration the
        // live frame table no longer names.
        arrayShift(pendingRetirements);
        markRetireSync();
      }
    }

    // markRetireSync arms a full retirement sync after the queue dropped an unacknowledged
    // retirement. The host skips a page record whose revision did not move, so the revision
    // advances together with the flag; frameRevShed makes drainPage advance it once more when it
    // builds the record that carries the marker.
    function markRetireSync() {
      retireSyncNeeded = true;
      retireSyncGen++;
      frameRevision++;
      frameRevShed = true;
    }

    // pendingRetirement reports the retirement a frame's page record must carry: the oldest
    // entry for that frame ID. A page record can describe only one registration per frame, so a
    // frame reused by several registrations retires them across successive acknowledged drains.
    function pendingRetirement(frame) {
      for (var i = 0; i < pendingRetirements.length; i++) {
        if (pendingRetirements[i].frame === frame) { return pendingRetirements[i]; }
      }
      return null;
    }

    // ackRetirements clears every retirement an acknowledged envelope actually transmitted. The
    // table handed in is built from the encoded page record after trimming, so a retirement the
    // envelope had to shed stays pending for the next drain.
    function ackRetirements(transmitted) {
      if (!transmitted) { return; }
      var entries = transmitted.entries;
      var kept = privateList();
      for (var i = 0; i < pendingRetirements.length; i++) {
        var entry = pendingRetirements[i];
        var sent = entries[entry.frame];
        if (sent && sent.reg === entry.reg && sent.epoch >= entry.epoch) { continue; }
        arrayPush(kept, entry);
      }
      pendingRetirements = kept;
    }

    // transmittedEpochs reads the epoch, registration and full-sync entries of an encoded page
    // record. It runs on the record after trimFrames, so it describes exactly the retirements the
    // envelope delivered; ackDrain clears only those. sync is true only when the record still
    // carries the marker, which trimFrames drops as soon as it narrows the epoch table: a full
    // sync must never describe a trimmed table.
    function transmittedEpochs(encoded) {
      if (!encoded) { return null; }
      var state = pageState(encoded);
      var epochs = state.__kankanFrameEpochs;
      var sync = state.__kankanRetireSync === true;
      if (!epochs && !sync) { return null; }
      var regs = state.__kankanFrameRegs;
      var entries = create(null);
      if (epochs) {
        var keys = objectKeys(epochs);
        for (var i = 0; i < keys.length; i++) {
          var frame = keys[i];
          var reg = regs && hasOwn(regs, frame) && isSafeInteger(regs[frame]) ? regs[frame] : 0;
          entries[frame] = { __proto__: null, epoch: epochs[frame], reg: reg };
        }
      }
      return { __proto__: null, entries: entries, sync: sync, gen: retireSyncGen, seq: retirementSeq, maxReg: frameRegistration };
    }

    function storeEntry(items, index, limit, entry) {
      var key = captureKey(entry);
      var idx = index[key];
      var existing = items[idx];
      if (existing && existing.url === entry.url) {
        if (changedEntry(entry, existing)) {
          items[idx] = entry;
        }
        return;
      }
      if (items.length >= limit) {
        if (items === mediaHistory) { mediaLookupEvicted = true; }
        var lowest = entryPriority(entry);
        var victim = -1;
        for (var i = 0; i < items.length; i++) {
          var item = items[i];
          var priority = item ? entryPriority(item) : 0;
          if (priority < lowest || (priority === lowest && victim < 0)) {
            lowest = priority;
            victim = i;
            if (lowest === 0) { break; }
          }
        }
        if (victim < 0) { return; }
        if (items[victim]) { delete index[captureKey(items[victim])]; }
        arraySplice(items, victim, 1);
        for (var j = victim; j < items.length; j++) {
          if (items[j]) { index[captureKey(items[j])] = j; }
        }
      }
      index[key] = items.length;
      arrayPush(items, entry);
    }

    function isOwn(item) {
      return weakHas(ownEntries, item);
    }

    function shouldEmit(item) {
      if (!isOwn(item) || !currentFrame(item) || item.source !== "site.suppressed" && !isMediaCandidate(item.url, item.mime)) { return false; }
      var prev = emittedMedia[captureKey(item)];
      return changedEntry(item, prev);
    }

    function markEmitted(item) {
      if (!isOwn(item) || !currentFrame(item)) { return; }
      var key = captureKey(item);
      var prev = emittedMedia[key];
      if (prev === undefined) {
        arrayPush(emittedURLs, key);
        if (emittedURLs.length > 512) { delete emittedMedia[arrayShift(emittedURLs)]; mediaLookupEvicted = true; }
      }
      emittedMedia[key] = item;
    }

    // hasInvalidFrameRune reports unpaired UTF-16 surrogates or U+FFFD. Lone surrogates
    // form distinct object keys in JavaScript but all collapse to U+FFFD when JSON crosses
    // into Go, which would let two distinct JS frame keys alias one Go epoch/origin key.
    function hasInvalidFrameRune(value) {
      for (var i = 0; i < value.length; i++) {
        var ch = charCodeAt(value, i);
        if (ch === 0xfffd) { return true; }
        if (ch >= 0xd800 && ch <= 0xdbff) {
          if (i + 1 >= value.length) { return true; }
          var next = charCodeAt(value, i + 1);
          if (next < 0xdc00 || next > 0xdfff) { return true; }
          i++;
        } else if (ch >= 0xdc00 && ch <= 0xdfff) {
          return true;
        }
      }
      return false;
    }

    function utf8Size(encoded) {
      // Exact UTF-8 length: a surrogate pair is one four-byte rune, not two
      // three-byte runes. Go's len() over the decoded frame ID is the same
      // count, so a 24-emoji ID (96 bytes) passes the 96-byte cap on both
      // sides and a 25-emoji ID fails on both. A lone surrogate becomes U+FFFD
      // (three bytes) when the JSON crosses into Go.
      var size = 0;
      for (var i = 0; i < encoded.length; i++) {
        var ch = charCodeAt(encoded, i);
        if (ch < 0x80) {
          size += 1;
        } else if (ch < 0x800) {
          size += 2;
        } else if (ch >= 0xd800 && ch <= 0xdbff && i + 1 < encoded.length) {
          var next = charCodeAt(encoded, i + 1);
          if (next >= 0xdc00 && next <= 0xdfff) { size += 4; i++; } else { size += 3; }
        } else {
          size += 3;
        }
      }
      return size;
    }

    function boundedJSON(out) {
      return utf8Size(out) <= MAX_HARD_CHARS ? out : "[]";
    }

    function keepDrain(body, items, page) {
      var id = batchPrefix + (++batchSequence);
      var marker = stringify({ __proto__: null, __kankanBatch: id });
      lastBatch = {
        __proto__: null,
        id: id, body: body, items: items, page: page, marker: marker,
        envelopeBytes: utf8Size(body) + marker.length + 3,
        // transmitted holds the retirements the last envelope for this batch actually carried.
        // It stays null until pendingDrain builds that envelope, so an ack can never clear a
        // retirement the host did not receive.
        transmitted: null
      };
    }

    // retainBatch drops captures a registration's own epoch advance has retired from the pending
    // unacknowledged batch. The batch body is a serialized snapshot, so without this a retry
    // would resend a capture Go must filter -- and the page record that carries the retirement
    // epoch is exactly the part trimFrames sheds first. The ack marker and the current captures
    // stay intact.
    function retainBatch() {
      if (!lastBatch) { return; }
      var kept = privateList();
      var parts = privateList();
      for (var i = 0; i < lastBatch.items.length; i++) {
        var item = lastBatch.items[i];
        if (!currentFrame(item)) { continue; }
        arrayPush(kept, item);
        arrayPush(parts, stringify(item));
      }
      if (kept.length === lastBatch.items.length) { return; }
      lastBatch.items = kept;
      lastBatch.body = arrayJoin(parts, ",");
      lastBatch.envelopeBytes = utf8Size(lastBatch.body) + lastBatch.marker.length + 3;
    }

    // pendingFrameKeys collects the frame IDs the unacknowledged batch still carries. trimFrames
    // keeps their epoch and registration entries as long as they fit, so a retry can still filter
    // an item whose registration advanced without retainBatch having seen it.
    function pendingFrameKeys() {
      var keep = create(null);
      if (!lastBatch) { return keep; }
      for (var i = 0; i < lastBatch.items.length; i++) {
        var item = lastBatch.items[i];
        if (item && item.frame) { keep[item.frame] = true; }
      }
      return keep;
    }

    // pageState re-reads a serialized page record so trimFrames can rebuild it without the
    // metadata that overflows. Anything unparsable is reported as an empty record.
    function pageState(encoded) {
      try {
        var parsed = parseJSON(encoded);
        setPrototypeOf(parsed, null);
        setPrototypeOf(parsed.__kankanPage, null);
        return parsed;
      } catch (e) { return create(null); }
    }

    // epochTableComplete reports whether the record trimFrames built still carries every frame
    // epoch of the state it was given. A round that sheds any of them marks the frame revision
    // dirty, so the host can tell the trimmed record from a later complete one.
    function epochTableComplete(state, shed) {
      var full = state.__kankanFrameEpochs;
      if (!full) { return true; }
      var keys = objectKeys(full);
      if (!keys.length) { return true; }
      var kept = shed && shed.__kankanFrameEpochs;
      if (!kept) { return false; }
      if (objectKeys(kept).length !== keys.length) { return false; }
      for (var i = 0; i < keys.length; i++) {
        if (!hasOwn(kept, keys[i])) { return false; }
      }
      return true;
    }

    // trimFrames sheds frame metadata from a serialized page record until it fits its budget,
    // returning the record as encoded text. A page can open up to MAX_ITEMS frames whose epochs
    // and origins outweigh a retained batch, so the frame bookkeeping gives way before the
    // captures and the ack marker do.
    //
    // protect names the frame IDs an unacknowledged pending batch still needs. Their epoch and
    // registration entries are kept through every round that still fits, so the retirement epoch
    // a retry needs to filter the batch is the last thing to go.
    //
    // Any round that sheds a frame epoch marks frameRevShed: the record no longer describes the
    // complete frame table, and the host must not treat a later complete record as unchanged.
    function trimFrames(state, budget, protect) {
      var epochs = state.__kankanFrameEpochs;
      var origins = state.__kankanFrameOrigins;
      var regs = state.__kankanFrameRegs;
      // The full-sync marker may travel only with the complete epoch and registration tables: a
      // narrowed table's omissions are trimming artifacts, not proof that a registration ended.
      var syncIntact = state.__kankanRetireSync === true;
      // Drop the browser-reported origins first: they are the only part whose bytes grow with
      // the page's own choice of origin length, and a frame without one still reaches Go as a
      // capture that falls back to the page's own address.
      for (var round = 0; round < 4; round++) {
        if (round === 1) { origins = null; }
        else if (round === 2) { epochs = retainFrames(epochs, protect); regs = retainFrames(regs, protect); syncIntact = false; }
        else if (round === 3) { epochs = null; regs = null; syncIntact = false; }
        var shed = create(null);
        shed.__kankanPage = state.__kankanPage;
        if (syncIntact) { shed.__kankanRetireSync = true; }
        if (epochs) {
          shed.__kankanFrameEpochs = create(null);
          var keys = objectKeys(epochs);
          for (var i = 0; i < keys.length; i++) {
            shed.__kankanFrameEpochs[keys[i]] = epochs[keys[i]];
          }
        }
        // A registration token describes the same frame as its epoch and is shed with it: an
        // epoch without its token, or a token without its epoch, cannot order one registration.
        if (regs) {
          shed.__kankanFrameRegs = create(null);
          var tokens = objectKeys(regs);
          for (var k = 0; k < tokens.length; k++) {
            shed.__kankanFrameRegs[tokens[k]] = regs[tokens[k]];
          }
        }
        if (origins) {
          shed.__kankanFrameOrigins = create(null);
          var names = objectKeys(origins);
          for (var j = 0; j < names.length; j++) {
            shed.__kankanFrameOrigins[names[j]] = origins[names[j]];
          }
        }
        if (!epochTableComplete(state, shed)) { frameRevShed = true; }
        var encoded = stringify(shed);
        if (utf8Size(encoded) <= budget) { return encoded; }
      }
      if (!epochTableComplete(state, null)) { frameRevShed = true; }
      return "";
    }

    // retainFrames narrows a frame table to the entries a pending batch still needs. With no
    // pending batch there is nothing to protect and the table empties, which is the previous
    // behavior for every other trimFrames caller.
    function retainFrames(table, protect) {
      if (!table) { return null; }
      var out = create(null);
      if (!protect) { return out; }
      var keys = objectKeys(table);
      for (var i = 0; i < keys.length; i++) {
        if (protect[keys[i]]) { out[keys[i]] = table[keys[i]]; }
      }
      return out;
    }

    function pendingDrain(page) {
      if (!lastBatch) { return ""; }
      var budget = MAX_HARD_CHARS - lastBatch.envelopeBytes - 1;
      if (page && utf8Size(page) > budget) {
        // The frames opened since the batch was kept, not the captures, are what overflows here.
        // Shed their metadata so the newer epochs still reach the host; only a page record that
        // is oversized on its own is dropped, leaving the captures and the ack marker intact.
        page = trimFrames(pageState(page), budget, pendingFrameKeys());
      }
      // Record the retirements this envelope actually carries, after trimming. The ack this
      // batch will receive describes this record, so pendingRetirements may clear only what the
      // trimmed record transmitted -- an epoch shed here has to wait for the next drain.
      lastBatch.transmitted = transmittedEpochs(page);
      var parts = privateList();
      if (lastBatch.body) { arrayPush(parts, lastBatch.body); }
      if (page) { arrayPush(parts, page); }
      arrayPush(parts, lastBatch.marker);
      return "[" + arrayJoin(parts, ",") + "]";
    }

    function ackDrain(id) {
      if (!lastBatch || lastBatch.id !== id) { return; }
      for (var i = 0; i < lastBatch.items.length; i++) {
        markEmitted(lastBatch.items[i]);
      }
      // Only the retirements the acknowledged envelope actually transmitted may go: an epoch
      // that trimFrames shed was never applied by the host and stays pending.
      ackRetirements(lastBatch.transmitted);
      // An acknowledged untrimmed full sync retired every registration omitted from its complete
      // table. Drop their remaining captures from both the unsent queue (e.g. leftovers from the
      // payload cap) and mediaHistory (replayed by manual drains) before the sentinel clears, so
      // later drains cannot emit them once Streams() no longer sees the full-sync marker.
      if (lastBatch.transmitted && lastBatch.transmitted.sync) {
        pruneFullSync(lastBatch.transmitted);
      }
      // The acknowledged envelope delivered a complete full-sync table, so the host retired every
      // registration it omitted. A newer overflow that bumped the generation after this envelope
      // was built still needs its own sync.
      if (lastBatch.transmitted && lastBatch.transmitted.sync && lastBatch.transmitted.gen === retireSyncGen) {
        retireSyncNeeded = false;
        // The table was complete when it was built, so every retirement queued then is settled:
        // the table names that registration with an epoch at least as new, or omitted it and the
        // host retired it wholesale. Keep only a retirement queued after the table was built --
        // its registration may have advanced or been evicted since, and no later record would
        // name it. Without this, a pre-sync retirement of a reused frame ID would shadow the
        // live registration in the next drain.
        var settled = lastBatch.transmitted.seq;
        var unretired = privateList();
        for (var r = 0; r < pendingRetirements.length; r++) {
          if (pendingRetirements[r].seq > settled) { arrayPush(unretired, pendingRetirements[r]); }
        }
        pendingRetirements = unretired;
      }
      lastBatch = null;
      // A frame reused by several registrations retires them one page record at a time, and the
      // host compares page records by revision alone. Keep the next record strictly newer while
      // a retirement is still waiting, or an idle drain would skip the remaining epoch.
      if (pendingRetirements.length) { frameRevShed = true; }
    }

    // drainCaptures answers one host drain: it acknowledges the previous batch, applies a pending
    // clear, rescans, and returns the next bounded envelope. Only the authenticated bridge entry
    // point reaches it, so only the host can acknowledge or drop captures.
    //
    // A page record (its href plus up to MAX_ITEMS frame epochs and origins) can nearly fill the
    // soft cap on its own, and a batch that could never fit a single capture used to leave the
    // queue unacknowledgeable: every later drain rebuilt the same envelope over the same unread
    // queue. The record now yields to the captures that need its room, and a capture too large to
    // ever fit is retired instead of blocking everything behind it.
    function drainCaptures(force, acknowledged, ackID, resetID) {
      if (typeof resetID === "string" && resetID) { resetEmittedByID(resetID); }
      if (acknowledged === true) { ackDrain(ackID); }
      try { scanNow(force === true); } catch (e) {}
      var page = acknowledged === true ? drainPage() : "";
      if (acknowledged === true && lastBatch) { return pendingDrain(page); }
      var total = 2 + (page ? utf8Size(page) + 1 : 0);
      var parts = privateList();
      var delivered = privateList();
      var unshippable = privateList();
      var i = 0;
      for (; i < captures.length; i++) {
        var item = captures[i];
        if (!shouldEmit(item)) { continue; }
        var encoded = stringify(item);
        var size = utf8Size(encoded) + 1;
        if (!parts.length && page && total + size > MAX_CHARS) {
          // Nothing was taken yet, so the page record is what squeezes the head capture out. A
          // frame's epoch reaches Go only through that record, so it yields its frame metadata
          // first and its own href only if the capture still does not fit.
          page = trimFrames(pageState(page), MAX_CHARS - size - 3);
          total = 2 + (page ? utf8Size(page) + 1 : 0);
        }
        if (total + size > MAX_CHARS) {
          if (parts.length) { break; }
          // This one capture cannot fit an envelope by itself. Retiring it is the only way the
          // queue behind it can ever be delivered.
          arrayPush(unshippable, item);
          continue;
        }
        total += size;
        arrayPush(parts, encoded);
        arrayPush(delivered, item);
      }
      for (var k = 0; k < unshippable.length; k++) { markEmitted(unshippable[k]); }
      seenMap = create(null);
      captures = setPrototypeOf(arraySlice(captures, i), null);
      for (var j = 0; j < captures.length; j++) { seenMap[captureKey(captures[j])] = j; }
      if (acknowledged === true && (parts.length || pendingRetirements.length || retireSyncNeeded)) {
        // Retirements and the full-sync marker need an acknowledged envelope just as captures do:
        // without a batch ID the host could never acknowledge them, and the oldest pending
        // retirement for a reused frame ID would stay queued forever, hiding every later
        // retirement of that frame.
        keepDrain(arrayJoin(parts, ","), delivered, page);
        return pendingDrain(page);
      }
      for (var n = 0; n < delivered.length; n++) { markEmitted(delivered[n]); }
      if (page) { arrayPush(parts, page); }
      return boundedJSON("[" + arrayJoin(parts, ",") + "]");
    }

    function replayMediaHistory() {
      for (var i = 0; i < mediaHistory.length; i++) {
        var item = mediaHistory[i];
        remember(item);
      }
    }

    function resetEmitted() {
      emittedMedia = create(null);
      emittedURLs = privateList();
    }

    function resetCaptures() {
      captureGeneration++;
      blobTimeline = null;
      blobVideo = null;
      resetEmitted();
      // The host clears its collector for this route too, so captures recorded
      // for the old route can no longer be retracted there.
      captureCIDs = create(null);
      captureCIDOrder = privateList();
      resetEmissionEvidence();
      mediaLookupEvicted = false;
      captures = privateList();
      seenMap = create(null);
      mediaHistory = privateList();
      mediaHistoryMap = create(null);
      lastBatch = null;
      // Every capture and its owner identity is discarded with this reset (the host clears its
      // collector for the same route or user clear), so held retirements have nothing to retire
      // and a waiting full sync has nothing to reconcile.
      pendingRetirements = privateList();
      retireSyncNeeded = false;
      retireSyncGen++;
      acceptFrameSince = captureTime();
      perfSince = perfNow();
      perfScanIdx = resourceEntries().length;
      discardSubtreeScans();
    }

    var lastResetID = "";
    function resetEmittedByID(id) {
      if (id !== undefined && (typeof id !== "string" || id.length > 96)) { return; }
      if (id) {
        if (id.length < lastResetID.length || (id.length === lastResetID.length && id <= lastResetID)) { return; }
        lastResetID = id;
      }
      resetCaptures();
    }

    function updateRoute() {
      var href = frameHref();
      if (lastHref === href) { return; }
      lastHref = href;
      var key = pageKey(href);
      if (key === routeKey) { return; }
      routeKey = key;
      epoch++;
      // Keep stateSeen across routes so a retained payload must still match its
      // original media before it can publish into the new capture epoch.
      routeExcluded.clear();
      routeRejected.clear();
      routeConfirmed.clear();
      routePerfStart = perfNow();
      resetCaptures();
      frames = create(null);
      frameKeys = privateList();
      if (sendToTop) {
        postToTop({ __proto__: null, href: href, epoch: epoch, frame: batchPrefix, at: captureTime() });
      }
    }

    function drainPage() {
      var href = frameHref();
      if (!href) { return ""; }
      // This record carries the complete current frame table, including epochs a trimmed
      // envelope had to omit, so it must present a strictly newer revision than that envelope
      // for the host's unchanged-page comparison to dispatch it. While a full sync is still
      // waiting to be transmitted, every attempt must look new so a trimmed attempt cannot let
      // the host skip the retry.
      if (frameRevShed || retireSyncNeeded) { frameRevision++; frameRevShed = false; }
      var state = {
        __proto__: null,
        __kankanPage: { __proto__: null, href: href, epoch: epoch, document: batchPrefix, frameRevision: frameRevision }
      };
      if (retireSyncNeeded) { state.__kankanRetireSync = true; }
      if (frameKeys.length || pendingRetirements.length || retireSyncNeeded) {
        state.__kankanFrameEpochs = create(null);
        state.__kankanFrameRegs = create(null);
        state.__kankanFrameOrigins = create(null);
        var described = create(null);
        // A full-sync table is the complete statement about live registrations, so the live frame
        // table must win over a queued retirement of the same reused frame ID. Writing the pending
        // retirement first would shadow the live registration, and the host's sync would then
        // retire that live registration's captures and suppression keys. The pending retirement
        // needs no entry of its own: the sync retires every registration the table omits.
        if (!retireSyncNeeded) {
          // An unacknowledged retirement goes first: its frame record may already have been
          // evicted, leaving nothing else that carries the epoch, and Go pairs each emitted epoch
          // with the registration that owns it.
          for (var p = 0; p < pendingRetirements.length; p++) {
            var awaiting = pendingRetirements[p];
            if (described[awaiting.frame]) { continue; }
            described[awaiting.frame] = true;
            state.__kankanFrameEpochs[awaiting.frame] = awaiting.epoch;
            state.__kankanFrameRegs[awaiting.frame] = awaiting.reg;
          }
        }
        for (var i = 0; i < frameKeys.length; i++) {
          var frame = frameKeys[i];
          if (described[frame]) { continue; }
          var info = frames[frame];
          if (!info) { continue; }
          described[frame] = true;
          state.__kankanFrameEpochs[frame] = info.epoch;
          // The epoch belongs to this exact registration; Go pairs the two so a later reuse of
          // the frame ID cannot retire captures the earlier registration already delivered.
          if (info.reg) { state.__kankanFrameRegs[frame] = info.reg; }
          if (info.origin) { state.__kankanFrameOrigins[frame] = info.origin; }
        }
      }
      return stringify(state);
    }

    try {
      var history = window.history;
      ["pushState", "replaceState"].forEach(function (name) {
        var original = history && history[name];
        if (typeof original !== "function") { return; }
        history[name] = function () {
          var result = original.apply(this, arguments);
          try { updateRoute(); } catch (e) {}
          return result;
        };
      });
      window.addEventListener("popstate", updateRoute, false);
      window.addEventListener("hashchange", updateRoute, false);
    } catch (e) {}

    function remember(item) {
      try {
        var url = item.url;
        if (typeof url !== "string") { return; }
        var value = stringTrim(url);
        if (!value || value.length > MAX_URL_LEN || stringIndex(value, "\\") >= 0) { return; }
        value = absoluteURL(value);
        if (!value || value.length > MAX_URL_LEN || !streamScheme(value)) { return; }

        var entry = {
          __proto__: null,
          url: value,
          mime: typeof item.mime === "string" ? stringSlice(item.mime, 0, 512) : "",
          source: typeof item.source === "string" ? stringSlice(item.source, 0, 64) : "",
          href: typeof item.href === "string" ? stringSlice(item.href, 0, MAX_URL_LEN) : "",
          epoch: isSafeInteger(item.epoch) && item.epoch >= 0 ? item.epoch : 0,
          top: item.top === true,
          frame: typeof item.frame === "string" ? item.frame : "",
          mediaMode: item.mediaMode === "live" || item.mediaMode === "vod" ? item.mediaMode : undefined,
          durationSec: isFiniteNumber(item.durationSec) && item.durationSec > 0 ? item.durationSec : undefined,
          domTimeline: item.domTimeline === true ? true : undefined,
          mediaID: typeof item.mediaID === "string" && item.mediaID.length <= 192 ? item.mediaID : undefined,
          // confirmed marks a playback URL named by an explicit request or response episode
          // ID matching this route. The host uses it to lift a prior episode-mismatch block;
          // a route-derived fallback mediaID never sets it.
          confirmed: item.confirmed === true ? true : undefined,
          episodeMismatch: item.episodeMismatch === true ? true : undefined,
          // episodeStale marks a retraction the route's own resolved CID made
          // authoritative: the capture's prior confirmation is void, so the
          // collector must retire it even when that confirmation is still held.
          episodeStale: item.episodeStale === true ? true : undefined,
          refPolicy: referrerPolicy(item.refPolicy),
          audioURL: typeof item.audioURL === "string" && item.audioURL.length <= MAX_URL_LEN ? item.audioURL : undefined,
          quality: typeof item.quality === "string" ? stringSlice(item.quality, 0, 32) : undefined,
          // The top-window listener writes these fields from the MessageEvent the browser
          // verified; no iframe-supplied property is ever copied into them. A capture from an
          // earlier registration keeps its own bound origin for its whole lifetime in the queue.
          frameOrigin: typeof item.frame === "string" && item.frame && typeof item.frameOrigin === "string" ?
            stringSlice(item.frameOrigin, 0, 512) : undefined,
          frameAncestors: typeof item.frame === "string" && item.frame && item.frameAncestors &&
            item.frameAncestors.length ? item.frameAncestors : undefined,
          frameReg: typeof item.frame === "string" && item.frame &&
            isSafeInteger(item.frameReg) && item.frameReg > 0 ? item.frameReg : undefined,
          at: item.at
        };
        var key = captureKey(entry);
        var previous = mediaHistory[mediaHistoryMap[key]] || emittedMedia[key];
        if (previous && (entry.source === "site.suppressed" || previous.source === "site.suppressed" ||
            isMediaCandidate(value, entry.mime) || isMediaCandidate(value, previous.mime))) {
          enrich(entry, previous);
        }
        freeze(entry);
        weakAdd(ownEntries, entry);
        if (entry.source === "site.suppressed" || isMediaCandidate(value, entry.mime)) {
          storeEntry(mediaHistory, mediaHistoryMap, MAX_MEDIA_HISTORY, entry);
          if (!shouldEmit(entry)) { return; }
        } else if (isStaticAssetURL(value)) { return; }
        storeEntry(captures, seenMap, MAX_ITEMS, entry);
      } catch (e) {}
    }

    function postToTop(item) {
      try { sendToTop({ __proto__: null, __kankanSniff: item, nonce: nonce }, "*"); } catch (e) {}
    }

    // controlFree mirrors Go's strings.TrimSpace(stripControlBytes(value)) for the frame IDs
    // and hrefs a frame message carries. A frame ID becomes a JSON object key on both sides,
    // so Go's sanitizeFrameOrigins must accept exactly what this produces: strip the C0/C1
    // control bytes, DEL and the Unicode bidi controls Go strips, then trim exactly the
    // whitespace Go's TrimSpace trims. JavaScript's trim() also removes U+FEFF and keeps
    // U+0085, while Go does the reverse, so it cannot be used here: a leading U+FEFF would be
    // trimmed on one side only and the two sides would key the frame differently.
    function goSpace(code) {
      return code === 0x20 || (code >= 0x09 && code <= 0x0d) || code === 0xa0 ||
        code === 0x1680 || (code >= 0x2000 && code <= 0x200a) ||
        code === 0x2028 || code === 0x2029 || code === 0x202f ||
        code === 0x205f || code === 0x3000;
    }

    function goTrim(value) {
      var start = 0, end = value.length;
      while (start < end && goSpace(charCodeAt(value, start))) { start++; }
      while (end > start && goSpace(charCodeAt(value, end - 1))) { end--; }
      return start === 0 && end === value.length ? value : stringSlice(value, start, end);
    }

    function controlFree(value) {
      if (typeof value !== "string") { return ""; }
      var start = 0;
      var out = "";
      for (var i = 0; i < value.length; i++) {
        var code = charCodeAt(value, i);
        if (code < 0x20 || (code >= 0x7f && code <= 0x9f) || code === 0x061c ||
            code === 0x200e || code === 0x200f || (code >= 0x202a && code <= 0x202e) ||
            (code >= 0x2066 && code <= 0x206f)) {
          out += stringSlice(value, start, i);
          start = i + 1;
        }
      }
      return goTrim(start ? out + stringSlice(value, start) : value);
    }

    var rules = {{SITE_RULES}};
    {{SITE_EXTRACTORS}}

    function referrerPolicy(policy) {
      return typeof policy === "string" &&
        /^(no-referrer|no-referrer-when-downgrade|origin|origin-when-cross-origin|same-origin|strict-origin|strict-origin-when-cross-origin|unsafe-url)$/.test(policy) ? policy : undefined;
    }

    function documentReferrerPolicy() {
      var policy = referrerPolicy(document.referrerPolicy);
      if (policy) { return policy; }
      if (typeof document.querySelector !== "function") { return; }
      var meta = document.querySelector('meta[name="referrer" i]');
      return meta && referrerPolicy(stringLower(stringTrim(meta.content || "")));
    }

    function report(url, mime, source, startedAt, metadata, policy) {
      updateRoute();
      var resolved = absoluteURL(url);
      if (!resolved) { return; }
      if (source !== "site.suppressed" && isRouteExcluded(resolved)) { return; }
      if ((!mime || mimePriority(mime, resolved) === 0 && stringIndex(mime, "octet-stream") >= 0) && !looksLikeMediaURL(resolved)) { mime = siteMediaMime(resolved); }
      var timeline = metadata && metadata.mediaMode ? metadata : null;
      if (!timeline && source !== "media.hint" && source !== "site.chapter" &&
          source !== "site.suppressed" && isMediaCandidate(resolved, mime)) { timeline = currentBlobTimeline(); }
      var docPolicy = documentReferrerPolicy();
      var item = {
        __proto__: null,
        mediaMode: timeline && timeline.mediaMode, durationSec: timeline && timeline.durationSec,
        domTimeline: timeline && timeline.domTimeline,
        audioURL: metadata && metadata.audioURL, quality: metadata && metadata.quality,
        mediaID: metadata && metadata.mediaID,
        confirmed: metadata && metadata.confirmed === true ? true : undefined,
        episodeMismatch: metadata && metadata.episodeMismatch === true ? true : undefined,
        episodeStale: metadata && metadata.episodeStale === true ? true : undefined,
        refPolicy: docPolicy === "no-referrer" ? docPolicy : referrerPolicy(policy) || docPolicy,
        url: resolved, mime: mime, source: source, href: frameHref(),
        epoch: epoch, top: topFrame, frame: topFrame ? "" : batchPrefix,
        ancestorOrigins: topFrame ? undefined : frameAncestorOrigins(),
        at: startedAt === undefined ? captureTime() : startedAt
      };
      remember(item);
      // The collector may still hold an earlier emission whose bounded history
      // has already evicted it, so mirror the emissions here for the preload's
      // retraction quota. A retraction forgets the entry; the host retires it.
      if (source === "site.suppressed") {
        forgetEmissionEvidence(resolved);
      } else if (isMediaCandidate(resolved, mime)) {
        recordEmissionEvidence(resolved, collectorPriority(item));
      }
      if (sendToTop && (source === "site.suppressed" || isMediaCandidate(resolved, mime))) { postToTop(item); }
    }

    try {
      if (topFrame) { window.addEventListener("message", function (event) {
        try {
          if (!event || !event.isTrusted) { return; }
          var source = messageSource ? messageSource(event) : event.source;
          if (!source || source === pageWindow) { return; }
          var data = messageData ? messageData(event) : event.data;
          if (!data || !hasOwn(data, "nonce") || data.nonce !== nonce || !hasOwn(data, "__kankanSniff")) { return; }
          if (stopMessage) { stopMessage(event); }
          var item = data.__kankanSniff;
          if (!item || !hasOwn(item, "at") || !hasOwn(item, "frame") || !hasOwn(item, "epoch") ||
              !isFiniteNumber(item.at) || item.at < acceptFrameSince ||
              typeof item.frame !== "string" || !item.frame || item.frame.length > 96 ||
              !isSafeInteger(item.epoch) || item.epoch < 0) { return; }
          var origin = verifiedFrameOrigin(event);
          // A frame ID becomes a JSON object key in Go and the page's own script chooses it, so
          // strip the header/log control bytes Go's sanitizeFrameOrigins strips and reject lone
          // UTF-16 surrogates (which JSON collapses to U+FFFD in Go): both sides must agree on
          // the key, and neither may carry a line break into a log or a header.
          if (hasInvalidFrameRune(item.frame)) { return; }
          var frameID = controlFree(item.frame);
          if (!frameID || hasInvalidFrameRune(frameID) || utf8Size(frameID) > 96) { return; }
          var href = hasOwn(item, "href") && typeof item.href === "string" && item.href.length <= MAX_URL_LEN ?
            controlFree(item.href) : "";
          if (origin && webOriginOf(href) !== origin) { href = origin + "/"; }
          updateRoute();
          if (item.at < acceptFrameSince) { return; }
          var reg = advanceFrame(frameID, source, origin, item.epoch);
          if (!reg) { return; }
          if (!hasOwn(item, "url")) { return; }
          remember({
            __proto__: null,
            url: item.url,
            mime: hasOwn(item, "mime") ? item.mime : "",
            source: hasOwn(item, "source") ? item.source : "",
            mediaMode: hasOwn(item, "mediaMode") ? item.mediaMode : "",
            durationSec: hasOwn(item, "durationSec") ? item.durationSec : 0,
            domTimeline: hasOwn(item, "domTimeline") && item.domTimeline === true,
            mediaID: hasOwn(item, "mediaID") ? item.mediaID : undefined,
            confirmed: hasOwn(item, "confirmed") && item.confirmed === true ? true : undefined,
            episodeMismatch: hasOwn(item, "episodeMismatch") && item.episodeMismatch === true ? true : undefined,
            // episodeStale is the iframe's authoritative part-mismatch retraction. Dropping it
            // here downgraded the retraction to a reversible one, so an already-confirmed
            // wrong-part stream from the frame stayed collected.
            episodeStale: hasOwn(item, "episodeStale") && item.episodeStale === true ? true : undefined,
            refPolicy: hasOwn(item, "refPolicy") ? item.refPolicy : undefined,
            audioURL: hasOwn(item, "audioURL") ? item.audioURL : undefined,
            quality: hasOwn(item, "quality") ? item.quality : undefined,
            href: href, epoch: item.epoch, frame: frameID, at: item.at, top: false,
            frameOrigin: origin, frameAncestors: verifiedFrameAncestors(source, item), frameReg: reg
          });
        } catch (e) {}
      }, true); }
    } catch (e) {}

    try {
      window.addEventListener("pageshow", function (ev) {
        if (ev && ev.persisted) {
          updateRoute();
          resetEmitted();
          // A BFCache restore retains same-route media but must reject old acks.
          if (lastBatch) { keepDrain(lastBatch.body, lastBatch.items, lastBatch.page); }
          replayMediaHistory();
        }
      }, false);
    } catch (e) {}

    try {
      var originalFetch = window.fetch;
      if (typeof originalFetch === "function") {
        window.fetch = function (input) {
          var requestURL = "";
          var policy;
          updateRoute();
          var generation = captureGeneration;
          var startedAt = captureTime();
          try {
            var target = typeof input === "string" ? input : (input && (input.url || input.href));
            policy = arguments[1] && arguments[1].referrerPolicy || input && input.referrerPolicy;
            if (target) {
              requestURL = absoluteURL(target);
              if (looksLikeMediaURL(requestURL)) {
                report(requestURL, "", "fetch", undefined, null, policy);
              }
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
                  updateRoute();
                  if (!response || generation !== captureGeneration) { return; }
                  var finalURL = response.url || requestURL;
                  var contentType = "";
                  try {
                    if (response.headers && typeof response.headers.get === "function") {
                      contentType = response.headers.get("content-type") || "";
                    }
                  } catch (e1) {}
                  if (finalURL) {
                    report(finalURL, contentType, "fetch.response", startedAt, null, policy);
                    inspectFetch(response, finalURL, generation);
                  }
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
            updateRoute();
            var target = typeof url === "string" ? url : (url == null ? "" : String(url));
            var resolved = absoluteURL(target);
            if (looksLikeMediaURL(resolved)) {
              report(resolved, "", "xhr");
            }
            var xhr = this;
            if (xhr && !xhr.__kankanXhrHooked) {
              xhr.__kankanXhrHooked = true;
              if (typeof xhr.addEventListener === "function") {
                // HEADERS_RECEIVED (>= 2) exposes the final response URL and the
                // Content-Type header even for URLs without a media extension.
                xhr.addEventListener("readystatechange", function () {
                  try {
                    updateRoute();
                    var state = xhr.__kankanXhrState;
                    if (state && state.generation === captureGeneration && xhr.readyState === 4 && !state.inspected) {
                      state.inspected = true;
                      try { inspectXHR(xhr, xhr.responseURL || state.url); } catch (e) {}
                    }
                    if (!state || state.generation !== captureGeneration || state.reported || xhr.readyState < 2) { return; }
                    state.reported = true;
                    var finalURL = "";
                    try { finalURL = xhr.responseURL || state.url || ""; } catch (e1) {}
                    var contentType = "";
                    try {
                      if (typeof xhr.getResponseHeader === "function") {
                        contentType = xhr.getResponseHeader("content-type") || "";
                      }
                    } catch (e2) {}
                    if (finalURL) {
                      report(finalURL, contentType, "xhr.response", state.startedAt);
                    }
                  } catch (e3) {}
                }, false);
              }
            }
            if (xhr) {
              xhr.__kankanXhrState = {
                url: resolved, generation: captureGeneration, startedAt: captureTime(), reported: false
              };
            }
          } catch (e) {}
          return originalOpen.apply(this, arguments);
        };
      }
    } catch (e) {}

    var mediaSources = new WeakMap();

    function reportMediaSource(node, value, fresh, verified, manual) {
      if (typeof value !== "string" || !value.trim()) { return; }
      updateRoute();
      var mime = typeof node.type === "string" ? node.type : "";
      var tag = String(node.tagName || "").toLowerCase();
      var inVideo = tag === "video" || (tag === "source" && node.parentElement &&
        String(node.parentElement.tagName || "").toLowerCase() === "video");
      var resolved = absoluteURL(value);
      // A player can leave the previous video's source in the DOM during an SPA
      // transition. A late event for the same source does not establish ownership.
      var prior = mediaSources.get(node);
      if (prior && prior.url === resolved &&
          (prior.epoch !== epoch || (!fresh && !manual && prior.generation !== captureGeneration))) { return; }
      mediaSources.set(node, { url: resolved, epoch: epoch, generation: captureGeneration });
      if (inVideo && (!mime || /^(application|binary)\/octet-stream\b/i.test(mime.trim())) &&
          !mimePriority(mime, resolved) && /^https?:\/\//i.test(resolved) &&
          !looksLikeMediaURL(resolved) && !isStaticAssetURL(resolved)) {
        mime = "video/mp4";
      }
      var timeline = null;
      if (inVideo && verified) {
        var video = tag === "video" ? node : node.parentElement;
        if (blobVideo === video && blobSource !== video.currentSrc) { blobTimeline = null; }
        if (video.currentSrc === resolved && video.readyState >= 1) { timeline = videoTimeline(video); }
        if (stringIndex(resolved, "blob:") === 0) {
          applyBlobTimeline(video, timeline);
          return;
        }
      }
      report(resolved, mime, verified ? "media.active" : "media.hint", undefined, timeline, node.referrerPolicy);
    }

    function hookSourceSetter(proto) {
      try {
        if (!proto) { return; }
        var srcDescriptor = Object.getOwnPropertyDescriptor(proto, "src");
        if (!srcDescriptor || !srcDescriptor.get || !srcDescriptor.set) { return; }
        Object.defineProperty(proto, "src", {
          configurable: true,
          enumerable: srcDescriptor.enumerable,
          get: srcDescriptor.get,
          set: function (value) {
            srcDescriptor.set.call(this, value);
            try { reportMediaSource(this, srcDescriptor.get.call(this), true, false, false); } catch (e) {}
          }
        });
      } catch (e) {}
    }

    hookSourceSetter(window.HTMLMediaElement && window.HTMLMediaElement.prototype);
    hookSourceSetter(window.HTMLSourceElement && window.HTMLSourceElement.prototype);

    try {
      var elementProto = window.Element && window.Element.prototype;
      if (elementProto && typeof elementProto.setAttribute === "function") {
        var originalSetAttribute = elementProto.setAttribute;
        elementProto.setAttribute = function (name, value) {
          var result = originalSetAttribute.apply(this, arguments);
          try {
            if (typeof name === "string" && name.toLowerCase() === "src" && isMediaTag(this)) {
              reportMediaSource(this, this.getAttribute("src"), true, false, false);
            }
          } catch (e) {}
          return result;
        };
      }
    } catch (e) {}

    function isMediaTag(node) {
      if (!node || !node.tagName) { return false; }
      var tag = String(node.tagName).toLowerCase();
      return tag === "video" || tag === "audio" || tag === "source";
    }

    function reportMediaElement(node, eventType, manual) {
      try {
        if (!node || node.nodeType !== 1) { return; }
        if (!isMediaTag(node)) { return; }
        var assigned = node.src || (typeof node.getAttribute === "function" ? node.getAttribute("src") : "");
        if (eventType && assigned && node.currentSrc && absoluteURL(assigned) !== node.currentSrc) { return; }
        var verified = eventType === "loadedmetadata" || eventType === "playing" ||
          (node.readyState >= 1 && node.currentSrc && (!assigned || absoluteURL(assigned) === node.currentSrc));
        var src = eventType || verified ? node.currentSrc || assigned : assigned || node.currentSrc;
        if (src) { reportMediaSource(node, src, !!eventType, verified, manual); }
      } catch (e) {}
    }

    function scanMedia(root, manual) {
      try {
        if (!root) { return; }
        reportMediaElement(root, "", manual);
        if (typeof root.querySelectorAll !== "function") { return; }
        var nodes = root.querySelectorAll("video, audio, source");
        for (var i = 0; i < nodes.length; i++) { reportMediaElement(nodes[i], "", manual); }
      } catch (e) {}
    }

    var pendingScanRoots = [];
    var pendingScanTrees = null;
    var pendingScanTimer = null;

    function discardSubtreeScans() {
      if (pendingScanTimer != null && typeof clearTimeout === "function") { clearTimeout(pendingScanTimer); }
      pendingScanTimer = null;
      pendingScanRoots = [];
      pendingScanTrees = null;
      if (observer && typeof observer.takeRecords === "function") { observer.takeRecords(); }
    }

    function flushPendingSubtreeScans() {
      pendingScanTimer = null;
      var roots = pendingScanTrees || pendingScanRoots;
      pendingScanTrees = null;
      pendingScanRoots = [];
      roots.forEach(function (root) { scanMedia(root, false); });
    }

    function mediaTreeOf(node) {
      return typeof node.getRootNode === "function" ? node.getRootNode() : document;
    }

    function enqueueSubtreeScan(node) {
      if (pendingScanTrees) {
        pendingScanTrees.add(mediaTreeOf(node));
      } else if (pendingScanRoots.length >= 16) {
        // Coalesce bursts into one scan per tree. An open shadow root is
        // separate from the document's querySelectorAll results.
        pendingScanTrees = new Set(pendingScanRoots.map(mediaTreeOf));
        pendingScanTrees.add(mediaTreeOf(node));
        pendingScanRoots = [];
      } else {
        pendingScanRoots.push(node);
      }
      if (!pendingScanTimer && typeof setTimeout === "function") {
        pendingScanTimer = setTimeout(flushPendingSubtreeScans, 150);
      }
    }

    function onMediaEvent(ev) {
      if (ev && ev.isTrusted !== false && ev.target) {
        reportMediaElement(ev.target, ev.type || "loadstart", false);
        scanSiteState(false);
      }
    }

    function observeMediaRoot(root, observer) {
      if (root && typeof root.addEventListener === "function") {
        root.addEventListener("loadstart", onMediaEvent, true);
        root.addEventListener("loadedmetadata", onMediaEvent, true);
        root.addEventListener("playing", onMediaEvent, true);
        root.addEventListener("durationchange", onMediaEvent, true);
      }
      if (!observer || !root) { return false; }
      observer.observe(root, {
        childList: true,
        subtree: true,
        attributes: true,
        attributeFilter: ["src", "type"]
      });
      return true;
    }

    var observer = null;
    try {
      if (window.MutationObserver) {
        observer = new MutationObserver(function (mutations) {
          for (var i = 0; i < mutations.length; i++) {
            var mutation = mutations[i];
            if (mutation.type === "attributes") {
              reportMediaElement(mutation.target);
              continue;
            }
            var added = mutation.addedNodes;
            if (!added) { continue; }
            for (var j = 0; j < added.length; j++) {
              var node = added[j];
              if (!node || node.nodeType !== 1) { continue; }
              if (isMediaTag(node)) {
                reportMediaElement(node);
              } else if (node.firstElementChild) {
                enqueueSubtreeScan(node);
              }
            }
          }
        });
      }
    } catch (e) {}

    var observingDocument = false;
    try { observingDocument = observeMediaRoot(document, observer); } catch (e) {}

    try {
      var originalAttachShadow = elementProto && elementProto.attachShadow;
      if (typeof originalAttachShadow === "function") {
        elementProto.attachShadow = function () {
          var root = originalAttachShadow.apply(this, arguments);
          try {
            if (root && root.mode === "open") { observeMediaRoot(root, observer); }
          } catch (e) {}
          return root;
        };
      }
    } catch (e) {}

    function resourceEntries() {
      try {
        if (performance && typeof performance.getEntriesByType === "function") {
          return performance.getEntriesByType("resource") || [];
        }
      } catch (e) {}
      return [];
    }

    function reportResource(entry, since) {
      if (!entry || !entry.name) { return; }
      if (typeof entry.startTime === "number" && entry.startTime < since) { return; }
      var mime = entry.contentType || "";
      if (!mime || stringIndex(mime, "octet-stream") >= 0) { mime = siteMediaMime(entry.name) || mime; }
      if (isMediaCandidate(entry.name, mime)) {
        var unverified = /^(video|audio)$/.test(entry.initiatorType) && !isMediaMime(mime);
        var startedAt = Number.isFinite(timeOrigin) && Number.isFinite(entry.startTime) ?
          timeOrigin + entry.startTime : undefined;
        report(entry.name, mime, unverified ? "media.hint" : "resource", startedAt);
      }
    }

    try {
      if (typeof window.PerformanceObserver === "function") {
        var perfObs = new window.PerformanceObserver(function (list) {
          try {
            updateRoute();
            var entries = list.getEntries();
            for (var i = 0; i < entries.length; i++) { reportResource(entries[i], perfSince); }
          } catch (e) {}
        });
        try { perfObs.observe({ type: "resource", buffered: true }); }
        catch (e) { perfObs.observe({ entryTypes: ["resource"] }); }
      }
    } catch (e) {}

    try {
      if (document.readyState === "loading") {
        document.addEventListener("DOMContentLoaded", function () {
          if (captureGeneration === 0) { scanMedia(document, false); scanSiteState(false); }
        }, false);
      } else {
        scanMedia(document);
        scanSiteState(false);
      }
    } catch (e) {}

    function scanNow(force) {
      updateRoute();
      if (force) {
        resetEmitted();
        replayMediaHistory();
      }
      if (force || !observingDocument) { scanMedia(document, force); }
      scanSiteState(force);
      var entries = resourceEntries();
      var start = force || entries.length < perfScanIdx ? 0 : perfScanIdx;
      for (var i = start; i < entries.length; i++) {
        reportResource(entries[i], force ? routePerfStart : perfSince);
      }
      perfScanIdx = entries.length;
    }

    // The property is visible to reflection. The operation is gated by the separate secret
    // in the outer closure.
    defineProperty(pageWindow, "{{BRIDGE_KEY}}", {
      __proto__: null,
      value: function (secret, op, a, b, c, d) {
        if (secret !== bridgeSecret) { return "[]"; }
        switch (op) {
          case "drain": return drainCaptures(a === true, b === true, c, d);
          case "pending": return pendingDrain(drainPage());
          case "ack": ackDrain(a); return "";
          // "queue" is a read-only host diagnostic: it shows the private capture list without
          // touching the delivery handshake, and like every other op it needs the secret.
          case "queue": return boundedJSON(stringify(setPrototypeOf(arraySlice(captures, 0, MAX_ITEMS), null)));
          case "reset": resetEmittedByID(a); return "";
          case "scan": try { scanNow(a === true); } catch (e) {} return "";
          default: return "[]";
        }
      },
      writable: false,
      configurable: false,
      enumerable: false
    });
  } catch (e) {}
})();`
