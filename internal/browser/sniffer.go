package browser

import (
	"crypto/rand"
	"encoding/hex"
	stdjson "encoding/json"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"binggantv/internal/model"

	"github.com/MoeForge/moego/json"
	"golang.org/x/net/idna"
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
	hint        bool
	domTimeline bool
	suppressed  bool
	omitReferer bool
	refPolicy   string
	pageOrigin  string
	frameOrigin string
	chapter     bool
}

// PlaybackContext returns the saved Referer and revalidates the companion URL
// independently of that header, which a document's referrer policy can omit.
func (s SniffedStream) PlaybackContext() (referer, audio string) {
	page := s.pageOrigin
	if page == "" {
		page = s.Referer
	}
	frame := s.frameOrigin
	if frame == "" {
		frame = s.Referer
	}
	if SniffTargetAllowed(page, s.URL) {
		audio = SafeAudioURL(page, frame, s.AudioURL)
		if audio == s.URL {
			audio = ""
		}
	}
	if !s.omitReferer {
		referer = mediaRefererForTargets(s.Referer, s.refPolicy, s.URL, audio)
	}
	return referer, audio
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
	for segment := range strings.SplitSeq(strings.ToLower(u.Path), "/") {
		segment, _, _ = strings.Cut(segment, ";")
		stem := strings.TrimSuffix(segment, pathExtension(segment))
		switch stem {
		case "ads", "preroll", "beacon", "vast", "vmap":
			return true
		}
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
	blocked map[streamCaptureKey]struct{}
}

type streamCaptureKey struct {
	url, frame string
	epoch      uint64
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
	capture := streamCaptureKey{key, s.frame, s.frameEpoch}
	if s.suppressed {
		return c.blockStream(capture)
	}
	if _, blocked := c.blocked[capture]; blocked {
		return false
	}
	removed := companionKey != "" && companionKey != key &&
		c.blockStream(streamCaptureKey{companionKey, s.frame, s.frameEpoch})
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
// navigates away. A newer epoch replaces the old owner of that frame.
func (c *StreamCollector) mergeCapture(idx int, incoming SniffedStream) bool {
	owners := c.owners[idx]
	for i := range owners {
		owner := &owners[i]
		if owner.frame != incoming.frame {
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
		return mergeSniffedStream(&c.streams[idx], incoming)
	}
	if len(owners) == maxStreamFrameOwners {
		// Keep the top document and replace the oldest known iframe. This
		// also bounds captures left behind by discarded preload frame IDs.
		oldest := 0
		if owners[0].frame == "" {
			oldest = 1
		}
		owners = append(slices.Delete(owners, oldest, oldest+1), incoming)
		c.owners[idx] = owners
		before := c.streams[idx]
		c.streams[idx] = chooseStreamOwner(owners)
		return c.streams[idx] != before
	}
	c.owners[idx] = append(owners, incoming)
	return mergeSniffedStream(&c.streams[idx], incoming)
}

func sameStreamOwner(a, b SniffedStream) bool {
	return a.frame == b.frame && a.frameEpoch == b.frameEpoch
}

func chooseStreamOwner(owners []SniffedStream) SniffedStream {
	stream := owners[0]
	for _, owner := range owners[1:] {
		mergeSniffedStream(&stream, owner)
	}
	return stream
}

// blockStream retires a known ad or companion URL for its owning route.
func (c *StreamCollector) blockStream(key streamCaptureKey) bool {
	if c.blocked == nil {
		c.blocked = make(map[streamCaptureKey]struct{})
	}
	if len(c.blocked) < 512 {
		c.blocked[key] = struct{}{}
	}
	if idx, exists := c.index[key.url]; exists {
		c.owners[idx] = slices.DeleteFunc(c.owners[idx], func(owner SniffedStream) bool {
			return owner.frame == key.frame && owner.frameEpoch == key.epoch
		})
		if len(c.owners[idx]) == 0 {
			c.removeStream(idx)
			return true
		}
		stream := &c.streams[idx]
		if stream.frame == key.frame && stream.frameEpoch == key.epoch {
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
	sameFrame := before.frame == incoming.frame
	if sameFrame && incoming.frame != "" && incoming.frameEpoch < before.frameEpoch {
		return false
	}
	stronger := streamPriority(incoming) > streamPriority(before)
	if incoming.Format != "" && (before.Format == "" || stronger) {
		existing.Format = incoming.Format
	}
	if incoming.Kind == StreamPrimary {
		existing.Kind = StreamPrimary
	}
	topPromotion := before.frame != "" && incoming.frame == "" && (!incoming.hint || before.hint)
	frameChange := !sameFrame && stronger && (before.frame != "" || before.hint)
	newerEpoch := sameFrame && incoming.frame != "" && incoming.frameEpoch > before.frameEpoch
	if topPromotion || frameChange || newerEpoch {
		existing.frame, existing.frameEpoch, existing.hint = incoming.frame, incoming.frameEpoch, incoming.hint
	}
	if sameFrame && incoming.frameEpoch >= before.frameEpoch && !incoming.hint {
		existing.hint = false
	}
	if topPromotion || frameChange || newerEpoch {
		existing.MediaMode, existing.DurationSec = "", 0
		existing.SiteID, existing.MediaID, existing.AudioURL, existing.Quality = "", "", "", ""
		existing.domTimeline, existing.chapter = false, false
		existing.Referer, existing.omitReferer, existing.pageOrigin = incoming.Referer, incoming.omitReferer, incoming.pageOrigin
		existing.refPolicy = incoming.refPolicy
		existing.frameOrigin = incoming.frameOrigin
	}
	if sameFrame || topPromotion || frameChange {
		if incoming.omitReferer {
			existing.Referer, existing.omitReferer = "", true
		} else if !existing.omitReferer && incoming.Referer != "" && incoming.Referer != existing.Referer &&
			(existing.Referer == "" || refererIsOrigin(incoming.Referer) || stronger && !refererIsOrigin(existing.Referer)) {
			existing.Referer = incoming.Referer
			existing.refPolicy = incoming.refPolicy
		}
		if incoming.SiteID != "" {
			existing.SiteID = incoming.SiteID
		}
		if incoming.AudioURL != "" {
			existing.AudioURL = incoming.AudioURL
		}
		if incoming.MediaID != "" {
			existing.MediaID = incoming.MediaID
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

// RetireFrameEpochs drops captures from iframe routes that have since changed.
func (c *StreamCollector) RetireFrameEpochs(epochs map[string]uint64) bool {
	if c == nil || len(epochs) == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.blocked {
		if key.frame != "" && epochs[key.frame] > key.epoch {
			delete(c.blocked, key)
		}
	}
	before := len(c.streams)
	changed := false
	keptStreams := c.streams[:0]
	keptKeys := c.keys[:0]
	keptOwners := c.owners[:0]
	for i, stream := range c.streams {
		owners := slices.DeleteFunc(c.owners[i], func(owner SniffedStream) bool {
			return owner.frame != "" && epochs[owner.frame] > owner.frameEpoch
		})
		if len(owners) == 0 {
			continue
		}
		if !slices.ContainsFunc(owners, func(owner SniffedStream) bool { return sameStreamOwner(owner, stream) }) {
			stream = chooseStreamOwner(owners)
			changed = true
		}
		keptStreams = append(keptStreams, stream)
		keptKeys = append(keptKeys, c.keys[i])
		keptOwners = append(keptOwners, owners)
	}
	c.owners = keptOwners
	if len(keptStreams) == before {
		return changed
	}
	clear(c.streams[len(keptStreams):])
	clear(c.keys[len(keptKeys):])
	clear(c.owners[len(keptOwners):before])
	c.streams, c.keys = keptStreams, keptKeys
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
	return drainSniffedScript(b, manual, true, ackID, resetID)
}

// ManualDrainScript forces a DOM and resource scan while retaining the delivery handshake.
func (b *SnifferBridge) ManualDrainScript(ackID, resetID string) string {
	return b.DrainScript(true, ackID, resetID)
}

// PendingScript re-reads the batch that is waiting for acknowledgement, if any.
func (b *SnifferBridge) PendingScript() string {
	return snifferBridgeCallScript(b, "pending")
}

// AckScript acknowledges one batch by ID without draining anything.
func (b *SnifferBridge) AckScript(ackID string) string {
	return snifferBridgeCallScript(b, "ack", jsStringLiteral(ackID))
}

// ScanNowScript rescans the DOM and resource entries without touching the delivery handshake.
func (b *SnifferBridge) ScanNowScript() string {
	return snifferBridgeCallScript(b, "scan", "true")
}

// ResetScript discards queued, delivered and retained captures when the user clears results.
func (b *SnifferBridge) ResetScript(resetID string) string {
	return snifferBridgeCallScript(b, "reset", jsStringLiteral(resetID))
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

// DrainSniffedManualJS rescans DOM and resource entries and replays captures retained for this route.
func DrainSniffedManualJS() string {
	return NewSnifferBridge().DrainScript(true, "", "")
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

// snifferBridgeCallScript wraps one authenticated bridge call: the secret is passed as the first
// argument and the closure returns "[]" or "" to a caller that cannot present it.
func snifferBridgeCallScript(b *SnifferBridge, op string, args ...string) string {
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

// drainSniffedScript renders the internal drain call for one bridge.
func drainSniffedScript(b *SnifferBridge, force, ackMode bool, ackID, resetID string) string {
	return snifferBridgeCallScript(b, "drain",
		strconv.FormatBool(force), strconv.FormatBool(ackMode),
		jsStringLiteral(ackID), jsStringLiteral(resetID))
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

	URL         string            `json:"url"`
	Mime        string            `json:"mime"`
	MimeType    string            `json:"mimeType"`
	Source      string            `json:"source"`
	Href        string            `json:"href"`
	Epoch       uint64            `json:"epoch"`
	TopFrame    bool              `json:"top"`
	Frame       string            `json:"frame"`
	Page        *SnifferPage      `json:"__kankanPage"`
	FrameEpochs map[string]uint64 `json:"__kankanFrameEpochs"`
	// FrameOrigins carries, per posting frame, the origin the browser reported for its message.
	// It is written by the preload into the page state, never by an individual item.
	FrameOrigins map[string]string `json:"__kankanFrameOrigins"`
	Batch        any               `json:"__kankanBatch"`
}

func (it sniffedItem) mime() string {
	if strings.TrimSpace(it.Mime) != "" {
		return it.Mime
	}
	return it.MimeType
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
	Page        SnifferPage
	BatchID     string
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
				if len(item.FrameEpochs) <= 128 {
					drain.FrameEpochs = item.FrameEpochs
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
		if frame == "" || len(frame) > 96 || frame != strings.TrimSpace(stripControlBytes(frame)) {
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
	if strings.ContainsRune(raw, '\\') {
		// Same parser differential as webFrameURL: a backslash in the authority makes the
		// browser and net/url disagree about which host a URL names, so it is never an origin.
		return "", false
	}
	u, err := url.Parse(normalizeStreamKey(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	host, ok := canonicalHost(u.Hostname())
	if !ok {
		return "", false
	}
	if strings.Contains(host, ":") {
		// Hostname() drops the brackets an IPv6 literal needs to stay parseable.
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" {
		host += ":" + port
	}
	return u.Scheme + "://" + host, true
}

// canonicalHost validates an IP literal or normalizes a DNS name to lowercase ASCII with mapped
// label separators and no trailing root dot.
func canonicalHost(host string) (string, bool) {
	if strings.IndexFunc(host, func(r rune) bool {
		return r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return "", false
	}
	host = strings.ToLower(host)
	if strings.ContainsRune(host, ':') {
		// IPv6 literals and their interface zones are outside the DNS IDNA rules.
		if _, err := netip.ParseAddr(host); err != nil {
			return "", false
		}
		return host, true
	}
	ascii, err := idna.Lookup.ToASCII(host)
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
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local     = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour      = netip.MustParsePrefix("2002::/16")
	teredo         = netip.MustParsePrefix("2001::/32")
	ipv4Compatible = netip.MustParsePrefix("::/96")
	ipv4Translated = netip.MustParsePrefix("::ffff:0:0:0/96") // RFC 2765 SIIT
)

// cloudMetadataHosts are the well-known instance-metadata names. They resolve to a link-local
// address on the platform that defines them, so a public page must never point playback at one.
// The list matches the app's other metadata guards, including the bare "metadata" name and the
// AWS internal name that only resolves inside EC2.
var cloudMetadataHosts = map[string]struct{}{
	"metadata":                   {},
	"metadata.google.internal":   {},
	"metadata.goog":              {},
	"metadata.azure.internal":    {},
	"instance-data":              {},
	"instance-data.ec2.internal": {},
}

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
	addr, err := netip.ParseAddr(host)
	if err != nil {
		// canonicalHost already rejects malformed IPv6 literals. Apply DNS
		// suffix rules here so an IPv6 zone cannot match them.
		if host == "localhost" || strings.HasSuffix(host, ".localhost") {
			return tierLoopback, true
		}
		if _, metadata := cloudMetadataHosts[host]; metadata {
			return tierLinkLocal, true
		}
		if host == "local" || strings.HasSuffix(host, ".local") {
			return tierPrivate, true
		}
		addr = parseLegacyIPv4(host)
	}
	if !addr.IsValid() {
		return tierPublic, true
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
	return tier, true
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
// ISATAP lives in embedded[5] so the RFC 6052 prefix-length layouts of the
// local-use NAT64 prefix have room for their own slots.
func embeddedIPv4(addr netip.Addr, includeAmbiguousNAT64 bool) [6]netip.Addr {
	var embedded [6]netip.Addr
	b := addr.As16()
	switch {
	case nat64Local.Contains(addr):
		// 64:ff9b:1::/48 is the local-use prefix. RFC 8215 allows it to be
		// subdivided into a /48, /56, /64 or /96 network, each of which places
		// the IPv4 address at a different offset (RFC 6052 section 2.2).
		// Bytes 6-11 all zero identify the canonical /96 layout
		// (64:ff9b:1::a.b.c.d). Keep the /96 interpretation when bytes 6-11 are
		// all zero: otherwise every /96 address would trivially decode 0.0.0.0
		// (/48) and 0.0.0.b[12] (/64) in 0/8 as loopback, breaking legitimate
		// RFC 8215 /96 LAN/link-local classification (e.g. 64:ff9b:1::192.0.2.1
		// and 64:ff9b:1::169.254.169.254). Only inspect the trailing 32 bits for
		// an initiating page when canonical96 holds, so suffix bytes in a /48,
		// /56, or /64 layout cannot elevate page privileges.
		canonical96 := b[6]|b[7]|b[8]|b[9]|b[10]|b[11] == 0
		if includeAmbiguousNAT64 || canonical96 {
			embedded[0] = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		}
		if includeAmbiguousNAT64 && !canonical96 && b[8] == 0 {
			// The translator's configured prefix length cannot be recovered
			// from the address, and RFC 6052 permits a suffix after every
			// layout. Read all three narrower layouts instead of guessing from
			// suffix bytes: the u octet (b[8]) is the only mandatory zero, and
			// an embedded loopback such as 0.0.1.0 must not slip through just
			// because a later byte happens to be set.
			embedded[1] = netip.AddrFrom4([4]byte{b[6], b[7], b[9], b[10]})
			embedded[2] = netip.AddrFrom4([4]byte{b[7], b[9], b[10], b[11]})
			embedded[3] = netip.AddrFrom4([4]byte{b[9], b[10], b[11], b[12]})
		}
	case nat64WellKnown.Contains(addr), ipv4Translated.Contains(addr),
		ipv4Compatible.Contains(addr) && !addr.IsLoopback() && !addr.IsUnspecified():
		embedded[0] = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	case sixToFour.Contains(addr):
		embedded[0] = netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]})
	case teredo.Contains(addr):
		embedded[0] = netip.AddrFrom4([4]byte{b[4], b[5], b[6], b[7]})
		embedded[1] = netip.AddrFrom4([4]byte{^b[12], ^b[13], ^b[14], ^b[15]})
	}
	// ISATAP's interface ID is independent of the routing prefix (RFC 5214).
	// Skip ISATAP reinterpretation for initiating pages under local-use NAT64
	// so suffix bytes matching 0:5efe:<loopback> cannot elevate page privileges.
	if (includeAmbiguousNAT64 || !nat64Local.Contains(addr)) && (b[8] == 0 || b[8] == 2) && b[9] == 0 && b[10] == 0x5e && b[11] == 0xfe {
		embedded[5] = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	return embedded
}

// parseLegacyIPv4 handles the short, integer, octal and hexadecimal forms recognized by the
// browser's URL parser. netip.ParseAddr intentionally accepts only canonical dotted decimal.
func parseLegacyIPv4(host string) netip.Addr {
	parts := strings.SplitN(host, ".", 5)
	if len(parts) > 4 {
		return netip.Addr{}
	}
	var address uint64
	for i, part := range parts {
		if part == "" {
			return netip.Addr{}
		}
		base := 10
		if strings.HasPrefix(part, "0x") {
			base, part = 16, part[2:]
		} else if len(part) > 1 && part[0] == '0' {
			base, part = 8, part[1:]
		}
		if part == "" {
			part = "0"
		}
		value, err := strconv.ParseUint(part, base, 32)
		if err != nil {
			return netip.Addr{}
		}
		if i == len(parts)-1 {
			if value >= 1<<(8*(5-len(parts))) {
				return netip.Addr{}
			}
			address += value
		} else {
			if value > 255 {
				return netip.Addr{}
			}
			address += value << (8 * (3 - i))
		}
	}
	return netip.AddrFrom4([4]byte{byte(address >> 24), byte(address >> 16), byte(address >> 8), byte(address)})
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
	base, baseErr := url.Parse(pageURL)
	pageOrigin, _ := webOrigin(pageURL)
	now := time.Now()
	seen := make(map[streamCaptureKey]int, len(drain.items))
	for _, item := range drain.items {
		if (item.TopFrame && drain.Page.Href != "" && item.Epoch != drain.Page.Epoch) ||
			(item.Frame != "" && drain.FrameEpochs[item.Frame] > item.Epoch) {
			continue
		}
		rawURL := strings.TrimSpace(stripControlBytes(item.URL))
		// A backslash URL names one host to the browser and another to net/url, so it is never a
		// capture, whatever the item's other fields claim.
		if rawURL == "" || strings.ContainsRune(rawURL, '\\') {
			continue
		}
		referer, itemBase, itemBaseErr := drain.itemContext(item, pageURL, base, baseErr)
		if itemBaseErr == nil && itemBase != nil {
			if ref, err := url.Parse(rawURL); err == nil {
				rawURL = itemBase.ResolveReference(ref).String()
			}
		}
		format, kind, ok := ClassifyStreamURL(rawURL, item.mime())
		rule, mode := siteForPage(itemBase)
		var siteID string
		suppressed := item.Source == "site.suppressed"
		if rule != nil {
			siteID = rule.ID
			target, err := url.Parse(rawURL)
			if err != nil || rule.exclude(target, item.mime()) {
				continue
			}
			if !ok && opaqueResponseType(item.mime()) && rule.directMedia(target) {
				format, kind, ok = ClassifyStreamURL(rawURL, "video/mp4")
			}
		}
		if suppressed {
			if siteID != "bilibili" && siteID != "ixigua" && siteID != "douyin" {
				continue
			}
			target, err := url.Parse(rawURL)
			if err != nil || !rule.mediaHost(target.Hostname()) {
				continue
			}
		} else if !ok {
			continue
		}
		// A public page must not be able to steer playback at the viewer's own machine or LAN.
		if !SniffTargetAllowed(pageURL, rawURL) {
			continue
		}
		hint := item.Source == "media.hint"
		if hint && kind == StreamPrimary {
			kind = StreamBackup
		}
		audio := SafeAudioURL(pageURL, referer, item.AudioURL)
		if audio == rawURL {
			audio = ""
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
		safeReferer := mediaRefererForTargets(referer, item.RefPolicy, rawURL, audio)
		frameOrigin, _ := webOrigin(referer)
		stream := SniffedStream{
			MediaMode:   mode,
			DurationSec: duration,
			SiteID:      siteID,
			MediaID:     mediaID,
			AudioURL:    audio,
			Quality:     quality,
			URL:         rawURL,
			Referer:     safeReferer,
			UserAgent:   userAgent,
			PageTitle:   pageTitle,
			Format:      format,
			Kind:        kind,
			DetectedAt:  now,
			frame:       item.Frame,
			frameEpoch:  item.Epoch,
			hint:        hint,
			domTimeline: item.DOMTimeline,
			suppressed:  suppressed,
			omitReferer: safeReferer == "",
			refPolicy:   item.RefPolicy,
			pageOrigin:  pageOrigin,
			frameOrigin: frameOrigin,
			chapter:     item.Source == "site.chapter" && siteID == "cctv",
		}
		if suppressed {
			out = append(out, stream)
			continue
		}
		key := streamCaptureKey{url: normalizeStreamKey(rawURL)}
		if perFrame {
			key.frame, key.epoch = item.Frame, item.Epoch
		}
		if idx, dup := seen[key]; dup {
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

// itemContext resolves the Referer and URL base for one capture. The Referer and the base a
// capture inherits are attacker-controlled whenever a page script writes an arbitrary "href", so a
// top-frame item may only claim the address Go's own WebView already observed; an iframe capture
// may claim its own frame address, but only the one the browser reported for its message, and a
// claim that disagrees with that reported origin falls back to the observed page URL. This is what
// stops an iframe (or a script) from forging another site as the Referer of a stream kankan plays.
func (drain SnifferDrain) itemContext(item sniffedItem, pageURL string, base *url.URL, baseErr error) (string, *url.URL, error) {
	href := webFrameURL(item.Href)
	if href == "" {
		return pageURL, base, baseErr
	}
	if !drain.frameHrefVouched(item, href, pageURL) {
		return pageURL, base, baseErr
	}
	parsed, err := url.Parse(href)
	if err != nil {
		return pageURL, base, baseErr
	}
	return href, parsed, nil
}

// frameHrefVouched requires a browser-reported frame origin for a cross-origin claim.
func (drain SnifferDrain) frameHrefVouched(item sniffedItem, href, pageURL string) bool {
	if !item.TopFrame && item.Frame != "" {
		if origin, recorded := drain.VerifiedFrameOrigins[item.Frame]; recorded {
			return SameOriginOriginString(origin, href)
		}
	}
	return SameOrigin(href, pageURL)
}

// SameOriginOriginString compares a bare origin (scheme://host[:port], as event.origin reports
// it) with a full address.
func SameOriginOriginString(origin, href string) bool {
	return bareWebOrigin(origin) && SameOrigin(origin, href)
}

// stripControlBytes removes header and log control characters and Unicode bidi controls
// from page-provided URLs, titles and request context.
func stripControlBytes(s string) string {
	control := func(r rune) bool {
		return r < 0x20 || r >= 0x7f && r <= 0x9f || r == 0x061c ||
			r == 0x200e || r == 0x200f || r >= 0x202a && r <= 0x202e ||
			r >= 0x2066 && r <= 0x206f
	}
	if strings.IndexFunc(s, control) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if control(r) {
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

    function pathExtension(path) {
      var dot = stringLastIndex(path, ".");
      return dot < 0 ? "" : stringSlice(path, dot + 1);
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

    // Merge independently observed fields before deduplication. The DOM may
    // announce duration after a DASH pair has already been acknowledged.
    function enrich(entry, prior) {
      if (!prior) { return; }
      if (entry.source === "site.suppressed" || prior.source === "site.suppressed") {
        entry.source = "site.suppressed";
        return;
      }
      var chapter = entry.source === "site.chapter" || prior.source === "site.chapter";
      var oldRank = evidence(prior.url, prior.mime, prior.source);
      var newRank = evidence(entry.url, entry.mime, entry.source);
      if (prior.source === "site.dash" || prior.source === "site.chapter" ||
          entry.source !== "site.dash" && entry.source !== "site.chapter" &&
          (oldRank > newRank || oldRank === newRank && (prior.mime || !entry.mime))) {
        entry.source = prior.source;
        entry.mime = prior.mime;
      }
      if (!entry.audioURL) { entry.audioURL = prior.audioURL; }
      if (!entry.quality) { entry.quality = prior.quality; }
      if (!entry.mediaID) { entry.mediaID = prior.mediaID; }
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
        entry.mediaID !== prior.mediaID || entry.domTimeline !== prior.domTimeline || entry.refPolicy !== prior.refPolicy;
    }

    function entryPriority(item) {
      if (item.source === "site.suppressed") { return 4; }
      if (item.source === "site.dash" || item.source === "site.chapter") { return 3; }
      return item.source === "media.hint" ? 1 :
        max(urlPriority(item.url), mimePriority(item.mime, item.url));
    }

    var ownEntries = new WeakSet();
    var captures = privateList();
    var seenMap = create(null);
    var MAX_MEDIA_HISTORY = 64;
    var mediaHistory = privateList();
    var mediaHistoryMap = create(null);
    var emittedMedia = create(null);
    var emittedURLs = privateList();
    var lastBatch = null;
    var frames = create(null);
    var frameKeys = privateList();
    var frameRevision = 0;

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
      return item.frame ? item.frame + ":" + item.epoch + ":" + item.url : item.url;
    }

    function currentFrame(item) {
      var frame = frames[item.frame];
      return !frame || item.epoch >= frame.epoch;
    }

    function retainCurrent(items, index) {
      var retained = privateList();
      for (var i = 0; i < items.length; i++) {
        var item = items[i];
        if (!currentFrame(item)) { continue; }
        index[captureKey(item)] = retained.length;
        arrayPush(retained, item);
      }
      return retained;
    }

    function advanceFrame(frame, source, origin, epoch) {
      var old = frames[frame];
      if (old && (old.source !== source || old.origin !== origin)) { return false; }
      if (old && epoch < old.epoch) { return false; }
      if (!old) {
        arrayPush(frameKeys, frame);
        if (frameKeys.length > MAX_ITEMS) { delete frames[arrayShift(frameKeys)]; }
      }
      frames[frame] = { __proto__: null, source: source, origin: origin, epoch: epoch };
      if (epoch > (old ? old.epoch : 0)) {
        frameRevision++;
        seenMap = create(null);
        captures = retainCurrent(captures, seenMap);
        mediaHistoryMap = create(null);
        mediaHistory = retainCurrent(mediaHistory, mediaHistoryMap);
      }
      return true;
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
        if (emittedURLs.length > 512) { delete emittedMedia[arrayShift(emittedURLs)]; }
      }
      emittedMedia[key] = item;
    }

    function utf8Size(encoded) {
      // Counting each UTF-16 surrogate separately gives an upper bound on UTF-8.
      var size = encoded.length;
      for (var i = 0; i < encoded.length; i++) {
        var ch = charCodeAt(encoded, i);
        if (ch >= 0x80) { size += ch < 0x800 ? 1 : 2; }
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
        envelopeBytes: utf8Size(body) + marker.length + 3
      };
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

    // trimFrames sheds frame metadata from a serialized page record until it fits its budget,
    // returning the record as encoded text. A page can open up to MAX_ITEMS frames whose epochs
    // and origins outweigh a retained batch, so the frame bookkeeping gives way before the
    // captures and the ack marker do.
    function trimFrames(state, budget) {
      var epochs = state.__kankanFrameEpochs;
      var origins = state.__kankanFrameOrigins;
      // Drop the browser-reported origins first: they are the only part whose bytes grow with
      // the page's own choice of origin length, and a frame without one still reaches Go as a
      // capture that falls back to the page's own address.
      for (var round = 0; round < 4; round++) {
        if (round === 1) { origins = null; }
        else if (round === 2) { epochs = create(null); }
        else if (round === 3) { epochs = null; }
        var shed = create(null);
        shed.__kankanPage = state.__kankanPage;
        if (epochs) {
          shed.__kankanFrameEpochs = create(null);
          var keys = objectKeys(epochs);
          for (var i = 0; i < keys.length; i++) {
            shed.__kankanFrameEpochs[keys[i]] = epochs[keys[i]];
          }
        }
        if (origins) {
          shed.__kankanFrameOrigins = create(null);
          var names = objectKeys(origins);
          for (var j = 0; j < names.length; j++) {
            shed.__kankanFrameOrigins[names[j]] = origins[names[j]];
          }
        }
        var encoded = stringify(shed);
        if (utf8Size(encoded) <= budget) { return encoded; }
      }
      return "";
    }

    function pendingDrain(page) {
      if (!lastBatch) { return ""; }
      var budget = MAX_HARD_CHARS - lastBatch.envelopeBytes - 1;
      if (page && utf8Size(page) > budget) {
        // The frames opened since the batch was kept, not the captures, are what overflows here.
        // Shed their metadata so the newer epochs still reach the host; only a page record that
        // is oversized on its own is dropped, leaving the captures and the ack marker intact.
        page = trimFrames(pageState(page), budget);
      }
      return "[" + lastBatch.body + "," + (page ? page + "," : "") + lastBatch.marker + "]";
    }

    function ackDrain(id) {
      if (!lastBatch || lastBatch.id !== id) { return; }
      for (var i = 0; i < lastBatch.items.length; i++) {
        markEmitted(lastBatch.items[i]);
      }
      lastBatch = null;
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
      if (parts.length && acknowledged === true) {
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
      captures = privateList();
      seenMap = create(null);
      mediaHistory = privateList();
      mediaHistoryMap = create(null);
      lastBatch = null;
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
      var state = {
        __proto__: null,
        __kankanPage: { __proto__: null, href: href, epoch: epoch, document: batchPrefix, frameRevision: frameRevision }
      };
      if (frameKeys.length) {
        state.__kankanFrameEpochs = create(null);
        state.__kankanFrameOrigins = create(null);
        for (var i = 0; i < frameKeys.length; i++) {
          var frame = frameKeys[i];
          var info = frames[frame];
          state.__kankanFrameEpochs[frame] = info.epoch;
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
          refPolicy: referrerPolicy(item.refPolicy),
          audioURL: typeof item.audioURL === "string" && item.audioURL.length <= MAX_URL_LEN ? item.audioURL : undefined,
          quality: typeof item.quality === "string" ? stringSlice(item.quality, 0, 32) : undefined,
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

    // controlFree removes the C0/C1 control bytes (and DEL) a frame message may carry, matching
    // Go's sanitizeFrameOrigins. Frame IDs and hrefs from a cross-origin iframe are page text: they
    // must never carry a line break into a log, a header, or a JSON key Go rejects.
    function controlFree(value) {
      if (typeof value !== "string") { return ""; }
      var start = 0;
      var out = "";
      for (var i = 0; i < value.length; i++) {
        var code = charCodeAt(value, i);
        if (code < 0x20 || (code >= 0x7f && code <= 0x9f)) {
          out += stringSlice(value, start, i);
          start = i + 1;
        }
      }
      return start ? out + stringSlice(value, start) : value;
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
      if (source !== "site.suppressed" && routeExcluded.has(resolved)) { return; }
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
        refPolicy: docPolicy === "no-referrer" ? docPolicy : referrerPolicy(policy) || docPolicy,
        url: resolved, mime: mime, source: source, href: frameHref(),
        epoch: epoch, top: topFrame, frame: topFrame ? "" : batchPrefix,
        at: startedAt === undefined ? captureTime() : startedAt
      };
      remember(item);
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
          // strip the header/log control bytes Go's sanitizeFrameOrigins strips: both sides must
          // agree on the key, and neither may carry a line break into a log or a header.
          var frameID = controlFree(item.frame);
          if (!frameID) { return; }
          var href = hasOwn(item, "href") && typeof item.href === "string" && item.href.length <= MAX_URL_LEN ?
            controlFree(item.href) : "";
          if (origin && webOriginOf(href) !== origin) { href = origin + "/"; }
          updateRoute();
          if (item.at < acceptFrameSince || !advanceFrame(frameID, source, origin, item.epoch)) { return; }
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
            refPolicy: hasOwn(item, "refPolicy") ? item.refPolicy : undefined,
            audioURL: hasOwn(item, "audioURL") ? item.audioURL : undefined,
            quality: hasOwn(item, "quality") ? item.quality : undefined,
            href: href, epoch: item.epoch, frame: frameID, at: item.at, top: false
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
