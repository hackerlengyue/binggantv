package player

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"binggantv/internal/netx"
	"binggantv/internal/source"
)

// PreferredDPI matches APTV's PreferredDpi enum (Ch. 5.7 & 13.12).
type PreferredDPI string

const (
	DPIMain PreferredDPI = "main"
	DPIHigh PreferredDPI = "high"
	DPILow  PreferredDPI = "low"
)

// ParsePreferredDPI converts UI labels ("默认"/"高清优先"/"流畅优先") to PreferredDPI.
func ParsePreferredDPI(label string) PreferredDPI {
	switch strings.TrimSpace(label) {
	case "高清优先", "high":
		return DPIHigh
	case "流畅优先", "low":
		return DPILow
	default:
		return DPIMain
	}
}

// Variant represents one #EXT-X-STREAM-INF entry inside an HLS master playlist.
type Variant struct {
	StreamInfLine string
	Attributes    map[string]string
	URI           string
	PathwayID     string
	Bandwidth     int64
	Width         int
	Height        int
	FrameRate     float64
}

// Rendition represents one #EXT-X-MEDIA entry.
type Rendition struct {
	Line       string
	Attributes map[string]string
}

// MasterPlaylist holds parsed HLS master playlist metadata.
type MasterPlaylist struct {
	Variants            []Variant
	Renditions          []Rendition
	VersionLine         string
	IndependentSegments bool
	ContentSteering     string
	startLine           string
	sessionKeys         []string
	variables           source.HLSVariables
}

// HLSResolution is the output of HLS master variant preselection (APTV Ch. 5.7).
type HLSResolution struct {
	URL            string
	CookieOrigin   string
	MiniMasterBody string
	IsMiniMaster   bool
	Chosen         Variant
	VariantCount   int
	Cookies        []*http.Cookie
	SkippedReason  string
	variables      source.HLSVariables
}

// ParseMasterPlaylist parses an HLS master playlist. Returns nil, nil if raw is not a master playlist.
func ParseMasterPlaylist(raw string, baseURLs ...*url.URL) (*MasterPlaylist, error) {
	if !strings.Contains(raw, "#EXT-X-STREAM-INF") {
		return nil, nil
	}
	mp := &MasterPlaylist{}
	var baseURL *url.URL
	if len(baseURLs) > 0 {
		baseURL = baseURLs[0]
	}
	expanded, variables, err := source.ExpandHLSPlaylistWithVariablesBounded(raw, baseURL, source.HLSVariables{}, source.MaxExpandedHLSPlaylistBytes)
	if err != nil {
		return nil, err
	}
	mp.variables = variables
	var pendingInf string
	var pendingAttrs map[string]string

	for line := range strings.SplitSeq(expanded, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "#EXT-X-VERSION:"):
			mp.VersionLine = trimmed
		case trimmed == "#EXT-X-INDEPENDENT-SEGMENTS":
			mp.IndependentSegments = true
		case strings.HasPrefix(trimmed, "#EXT-X-START:"):
			mp.startLine = trimmed
		case strings.HasPrefix(trimmed, "#EXT-X-SESSION-KEY:"):
			mp.sessionKeys = append(mp.sessionKeys, trimmed)
		case strings.HasPrefix(trimmed, "#EXT-X-CONTENT-STEERING:"):
			mp.ContentSteering = trimmed
		case strings.HasPrefix(trimmed, "#EXT-X-MEDIA:"):
			attrs := source.ParseHLSAttrList(trimmed[len("#EXT-X-MEDIA:"):])
			mp.Renditions = append(mp.Renditions, Rendition{
				Line:       trimmed,
				Attributes: attrs,
			})
		case strings.HasPrefix(trimmed, "#EXT-X-I-FRAME-STREAM-INF:"):
			// Ignored for playback preselection per APTV Ch. 5.7.
		case strings.HasPrefix(trimmed, streamInfTag):
			pendingInf = trimmed
			pendingAttrs = source.ParseHLSAttrList(trimmed[len(streamInfTag):])
		case strings.HasPrefix(trimmed, "#"):
			// Other tag/comment.
		default:
			if pendingInf != "" {
				v := Variant{
					StreamInfLine: pendingInf,
					Attributes:    pendingAttrs,
					URI:           trimmed,
					PathwayID:     pendingAttrs["PATHWAY-ID"],
				}
				if bw, err := strconv.ParseInt(pendingAttrs["BANDWIDTH"], 10, 64); err == nil {
					v.Bandwidth = bw
				} else if abw, err := strconv.ParseInt(pendingAttrs["AVERAGE-BANDWIDTH"], 10, 64); err == nil {
					v.Bandwidth = abw
				}
				if res := pendingAttrs["RESOLUTION"]; res != "" {
					if ws, hs, ok := strings.Cut(strings.ToLower(res), "x"); ok {
						v.Width, _ = strconv.Atoi(ws)
						v.Height, _ = strconv.Atoi(hs)
					}
				}
				if fr := pendingAttrs["FRAME-RATE"]; fr != "" {
					v.FrameRate, _ = strconv.ParseFloat(fr, 64)
				}
				mp.Variants = append(mp.Variants, v)
				pendingInf = ""
				pendingAttrs = nil
			}
		}
	}
	if len(mp.Variants) == 0 {
		return nil, nil
	}
	return mp, nil
}

// SelectVariant picks one variant according to PreferredDPI (APTV Ch. 13.12).
func SelectVariant(mp *MasterPlaylist, pref PreferredDPI) (Variant, bool) {
	if mp == nil || len(mp.Variants) == 0 {
		return Variant{}, false
	}
	best := mp.Variants[0]
	bestAudioOnly := best.audioOnly()
	for _, v := range mp.Variants[1:] {
		audioOnly := v.audioOnly()
		if audioOnly != bestAudioOnly {
			if !audioOnly {
				best, bestAudioOnly = v, false
			}
			continue
		}
		quality := compareVariantQuality(v, best)
		if (pref == DPIHigh && quality > 0) || (pref == DPILow && quality < 0) {
			best, bestAudioOnly = v, audioOnly
		}
	}
	return best, true
}

func (v Variant) audioOnly() bool {
	if v.Width > 0 || v.Height > 0 || v.Attributes["RESOLUTION"] != "" || v.Attributes["VIDEO"] != "" {
		return false
	}
	for codec := range strings.SplitSeq(v.Attributes["CODECS"], ",") {
		family, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(codec)), ".")
		switch family {
		case "mp4a", "aac", "ac-3", "ac3", "ec-3", "eac3", "ac-4", "opus", "vorbis", "flac", "alac", "mp2", "mp3",
			"dtsc", "dtse", "dtsh", "dtsl", "dtsx", "mha1", "mha2", "mhm1", "mhm2",
			"samr", "sawb", "lpcm", "ipcm", "fpcm":
		default:
			return false
		}
	}
	return true
}

func compareVariantQuality(a, b Variant) int {
	areaA := a.Width * a.Height
	areaB := b.Width * b.Height
	if areaA > 0 && areaB > 0 && areaA != areaB {
		if areaA > areaB {
			return 1
		}
		return -1
	}
	if a.Bandwidth != b.Bandwidth {
		if a.Bandwidth > b.Bandwidth {
			return 1
		}
		return -1
	}
	return 0
}

// ReferencedRenditions returns the renditions referenced by the chosen variant's group IDs.
func ReferencedRenditions(mp *MasterPlaylist, chosen Variant) []Rendition {
	if mp == nil {
		return nil
	}
	noClosedCaptions := false
	if chosen.Attributes["CLOSED-CAPTIONS"] == "NONE" {
		for attr := range hlsTagAttributes(chosen.StreamInfLine) {
			key, value := streamInfAttribute(attr)
			if key == "CLOSED-CAPTIONS" && value == "NONE" {
				noClosedCaptions = true
				break
			}
		}
	}
	var out []Rendition
	for _, r := range mp.Renditions {
		typ := strings.ToUpper(r.Attributes["TYPE"])
		gid := r.Attributes["GROUP-ID"]
		if isHLSRenditionType(typ) && gid != "" && gid == chosen.Attributes[typ] &&
			!(typ == "CLOSED-CAPTIONS" && noClosedCaptions) {
			out = append(out, r)
		}
	}
	return out
}

func isHLSRenditionType(typ string) bool {
	switch typ {
	case "VIDEO", "AUDIO", "SUBTITLES", "CLOSED-CAPTIONS":
		return true
	default:
		return false
	}
}

const streamInfTag = "#EXT-X-STREAM-INF:"

// hlsTagAttributes splits the list while preserving the spelling, order and quoting of each attribute.
func hlsTagAttributes(line string) iter.Seq[string] {
	_, attrs, _ := strings.Cut(line, ":")
	return func(yield func(string) bool) {
		start, quoted := 0, false
		for i := 0; i < len(attrs); i++ {
			switch {
			case attrs[i] == '"':
				quoted = !quoted
			case attrs[i] == ',' && !quoted:
				if !yield(attrs[start:i]) {
					return
				}
				start = i + 1
			}
		}
		yield(attrs[start:])
	}
}

func streamInfAttribute(attr string) (key, value string) {
	key, value, _ = strings.Cut(attr, "=")
	return strings.ToUpper(strings.TrimSpace(key)), strings.TrimSpace(value)
}

func miniMasterStreamInf(line string, renditions []Rendition) string {
	included := make(map[string]string, len(renditions))
	for _, rendition := range renditions {
		included[strings.ToUpper(rendition.Attributes["TYPE"])] = rendition.Attributes["GROUP-ID"]
	}
	var out strings.Builder
	out.Grow(min(len(line), 256))
	out.WriteString(streamInfTag)
	first := true
	for attr := range hlsTagAttributes(line) {
		key, value := streamInfAttribute(attr)
		group := included[key]
		if !isHLSRenditionType(key) || (group != "" && group == strings.Trim(value, `"`)) ||
			(key == "CLOSED-CAPTIONS" && value == "NONE") {
			if !first {
				out.WriteByte(',')
			}
			first = false
			if key == "FRAME-RATE" {
				writeStreamInfFrameRate(&out, attr)
			} else {
				out.WriteString(attr)
			}
		}
	}
	return out.String()
}

// writeStreamInfFrameRate writes a FRAME-RATE attribute with APTV's fixed
// three-decimal spelling (Ch. 5.7): FRAME-RATE=25 becomes FRAME-RATE=25.000 and
// FRAME-RATE=29.97 becomes FRAME-RATE=29.970. Attributes without a usable
// positive rate are written unchanged so malformed masters still pass through.
func writeStreamInfFrameRate(out *strings.Builder, attr string) {
	_, value, _ := strings.Cut(attr, "=")
	raw := strings.TrimSpace(strings.Trim(value, `"`))
	rate, err := strconv.ParseFloat(raw, 64)
	if err != nil || !(rate > 0) || math.IsInf(rate, 0) {
		out.WriteString(attr)
		return
	}
	var buf [32]byte
	out.WriteString("FRAME-RATE=")
	out.Write(strconv.AppendFloat(buf[:0], rate, 'f', 3, 64))
}

// BuildMiniMasterBounded builds a mini-master playlist while bounding resolved URI lengths
// and total output size so long base URL paths cannot amplify memory usage.
func BuildMiniMasterBounded(mp *MasterPlaylist, chosen Variant, baseURL *url.URL, maxBytes int) (string, error) {
	allowRestricted := baseURL != nil && baseURL.Hostname() != "" && source.IsRestrictedMediaHost(baseURL.Hostname())
	return buildMiniMasterBounded(mp, chosen, baseURL, maxBytes, allowRestricted)
}

func buildMiniMasterBounded(mp *MasterPlaylist, chosen Variant, baseURL *url.URL, maxBytes int, allowRestricted bool) (string, error) {
	if maxBytes <= 0 {
		maxBytes = source.MaxExpandedHLSPlaylistBytes
	}
	uri, err := resolveHLSPreselectURI(baseURL, chosen.URI, allowRestricted, false)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	writeLine := func(s string) error {
		if b.Len()+len(s)+1 > maxBytes {
			return source.ErrHLSPlaylistTooLarge
		}
		b.WriteString(s)
		b.WriteByte('\n')
		return nil
	}
	if err := writeLine("#EXTM3U"); err != nil {
		return "", err
	}
	if mp.VersionLine != "" {
		if err := writeLine(mp.VersionLine); err != nil {
			return "", err
		}
	}
	if mp.IndependentSegments {
		if err := writeLine("#EXT-X-INDEPENDENT-SEGMENTS"); err != nil {
			return "", err
		}
	}
	if mp.startLine != "" {
		if err := writeLine(mp.startLine); err != nil {
			return "", err
		}
	}
	if defs := mp.variables.Definitions(); defs != "" {
		if b.Len()+len(defs) > maxBytes {
			return "", source.ErrHLSPlaylistTooLarge
		}
		b.WriteString(defs)
	}
	for _, line := range mp.sessionKeys {
		// A non-positive budget would make source.ResolveHLSURIAttributesBounded
		// fall back to its 16 MiB default per-line cap, so reject the line before
		// it can allocate beyond the caller's bound.
		remaining := maxBytes - b.Len() - 1
		if remaining <= 0 {
			return "", source.ErrHLSPlaylistTooLarge
		}
		resolved, err := resolveHLSPreselectTag(line, baseURL, remaining, allowRestricted, true)
		if err != nil {
			return "", err
		}
		if err := writeLine(resolved); err != nil {
			return "", err
		}
	}
	renditions := ReferencedRenditions(mp, chosen)
	for _, r := range renditions {
		remaining := maxBytes - b.Len() - 1
		if remaining <= 0 {
			return "", source.ErrHLSPlaylistTooLarge
		}
		resolved, err := resolveHLSPreselectTag(r.Line, baseURL, remaining, allowRestricted, false)
		if err != nil {
			return "", err
		}
		if err := writeLine(resolved); err != nil {
			return "", err
		}
	}
	if err := writeLine(miniMasterStreamInf(chosen.StreamInfLine, renditions)); err != nil {
		return "", err
	}
	if err := writeLine(uri); err != nil {
		return "", err
	}
	return b.String(), nil
}

// partialHLSResponse also recognizes origins that send part of a manifest
// with status 200. A range covering the whole representation is usable on 200.
func partialHLSResponse(resp *http.Response) bool {
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode == http.StatusPartialContent
	}
	values := resp.Header.Values("Content-Range")
	if len(values) == 0 {
		return false
	}
	// Repeated Content-Range fields are ambiguous: the origin cannot prove the
	// body is one complete representation. Reject like a partial response
	// instead of trusting the first field (mirrors source.completeResponseRangeSize).
	if len(values) != 1 {
		return true
	}
	// Trim only HTTP optional whitespace; other Unicode spaces are not OWS.
	match := probeContentRange.FindStringSubmatch(strings.ToLower(strings.Trim(values[0], " \t")))
	if match == nil {
		return true
	}
	end, endErr := strconv.ParseInt(match[1], 10, 64)
	total, totalErr := strconv.ParseInt(match[2], 10, 64)
	return endErr != nil || totalErr != nil || total <= 0 || end != total-1 ||
		(resp.ContentLength >= 0 && resp.ContentLength != total)
}

// hlsRangeBodyLengthMismatch reports whether a 200 response that declares a
// complete representation through Content-Range delivered a different number of
// body bytes. partialHLSResponse can only compare the declared total against a
// known Content-Length, so a chunked 200 would otherwise let a short body pass
// as complete. When gzip decoding changed the body length, use the decoder's
// count of the original bytes.
func hlsRangeBodyLengthMismatch(resp *http.Response, bodyLen int) bool {
	if resp == nil || resp.StatusCode != http.StatusOK {
		return false
	}
	values := resp.Header.Values("Content-Range")
	if len(values) != 1 {
		return false
	}
	match := probeContentRange.FindStringSubmatch(strings.ToLower(strings.Trim(values[0], " \t")))
	if match == nil {
		return false
	}
	end, endErr := strconv.ParseInt(match[1], 10, 64)
	total, totalErr := strconv.ParseInt(match[2], 10, 64)
	if endErr != nil || totalErr != nil || total <= 0 || end != total-1 {
		return false
	}
	if resp.Uncompressed {
		wireLen, ok := netx.WireBytesRead(resp.Body)
		return !ok || wireLen != total
	}
	return int64(bodyLen) != total
}

// ResolveHLSPreselect fetches masterURL and applies APTV's 3-path preselection:
// direct variant, mini-master for rendition groups or master playback tags, or
// fallback on Set-Cookie conflict.
func ResolveHLSPreselect(
	ctx context.Context,
	client *http.Client,
	masterURL string,
	pref PreferredDPI,
	headers map[string]string,
	fallbackUA string,
) (*HLSResolution, error) {
	return resolveHLSPreselectNominated(ctx, client, masterURL, pref, headers, fallbackUA,
		connectionNominatedHeaders(headers))
}

// resolveHLSPreselectNominated is ResolveHLSPreselect with the origin's
// Connection nomination supplied by the caller. The relay captures the
// nomination before a cross-origin strip removes the Connection header, so
// recomputing it from the filtered map would silently restore fields the
// origin declared hop-by-hop — Go re-adds Referer itself on every redirect hop
// and a deleted User-Agent key falls back to the transport's own agent.
func resolveHLSPreselectNominated(
	ctx context.Context,
	client *http.Client,
	masterURL string,
	pref PreferredDPI,
	headers map[string]string,
	fallbackUA string,
	nominated map[string]struct{},
) (*HLSResolution, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, masterURL, nil)
	if err != nil {
		return nil, err
	}
	if !isHLSPreselectHTTPURL(req.URL) {
		return nil, source.ErrHLSDisallowedURI
	}
	initialRestricted := source.IsRestrictedMediaHost(req.URL.Hostname())
	if client == nil {
		client = source.DefaultHTTPClient(10 * time.Second)
	}
	if nominatedHas(nominated, "accept-encoding") {
		if disabled, changed := disableCompressionRoundTripper(client.Transport); changed {
			cp := *client
			cp.Transport = disabled
			defer cp.CloseIdleConnections()
			client = &cp
		} else if disabledClient, changed := source.WithDisabledCompression(client); changed {
			// Preserves source retry/backoff wrappers and restricted-dial guards
			// (including proxy policy and both direct/proxied halves) and handles
			// a replaced non-*http.Transport http.DefaultTransport without panicking.
			defer disabledClient.CloseIdleConnections()
			client = disabledClient
		}
	}
	client = wrapSameOriginClientWithJarNominated(client, nil, masterURL, nominated)
	if !initialRestricted {
		// A relayDialTransport is already a public-dial guard; wrapping it again
		// through source.WithRestrictedDialGuard would unwrap only its direct
		// half and lose the configured proxy policy. A transport with protocols
		// registered through RegisterProtocol is guarded like any other: the
		// guard's transport clones carry those handlers (CloneHTTPTransport),
		// so a registered "http"/"https" handler still answers its scheme and a
		// handler that returns http.ErrSkipAltProtocol falls through to the
		// guarded dialer. The redirect check below still confines every hop.
		if !source.IsRestrictedDialGuarded(client) && !isRelayDialGuarded(client) {
			guarded := source.WithRestrictedDialGuard(client)
			if guarded != client {
				defer guarded.CloseIdleConnections()
				client = guarded
			}
		}
		checkRedirect := client.CheckRedirect
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if !isHLSPreselectHTTPURL(req.URL) || source.IsRestrictedMediaHost(req.URL.Hostname()) {
				return source.ErrHLSDisallowedURI
			}
			return checkRedirect(req, via)
		}
	}
	source.ForwardHLSDeliveryDirectives(req.URL, nil)
	applyRelayRequestHeadersNominated(req, headers, fallbackUA, nominated)
	if _, hopByHop := nominated["user-agent"]; hopByHop {
		// Deleting the key would make net/http fall back to its own
		// "Go-http-client/1.1". An empty value keeps the key present, so no
		// configured, fallback or transport-generated agent is sent on a hop
		// whose origin nominated User-Agent.
		req.Header["User-Agent"] = []string{""}
	}
	// Variant selection needs the complete master playlist.
	req.Header.Del("Range")
	// Let the local decoder count wire bytes for Content-Range validation. The
	// header is set even when an opaque RoundTripper hides the transport:
	// otherwise the inner net/http transport would transparently decode the
	// body without leaving a wire-byte count to verify against.
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	requestExplicitGzip(req, transport, nominated)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	// A 206 can end on a valid variant line while omitting later variants.
	if partialHLSResponse(resp) {
		return nil, fmt.Errorf("partial HLS playlist (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err := netx.DecodeGzipResponse(resp); err != nil {
		return nil, err
	}
	// Sniff the initial bytes first so an extensionless continuous binary stream
	// (e.g. MPEG-TS over HTTP) is rejected immediately without reading 4 MiB.
	head := make([]byte, 512)
	headN, headErr := readPrefix(resp.Body, head, 16)
	if headErr != nil && headErr != io.EOF {
		return nil, headErr
	}
	trimmedHead := bytes.TrimSpace(bytes.TrimPrefix(head[:headN], []byte("\xef\xbb\xbf")))
	if !bytes.HasPrefix(trimmedHead, []byte("#EXTM3U")) {
		return nil, nil
	}
	var bodyBytes []byte
	if headErr == io.EOF {
		bodyBytes = head[:headN]
	} else {
		const maxMasterBytes = 4 << 20
		rest, err := io.ReadAll(io.LimitReader(resp.Body, maxMasterBytes+1-int64(headN)))
		if err != nil {
			return nil, err
		}
		if headN+len(rest) > maxMasterBytes {
			return nil, source.ErrHLSPlaylistTooLarge
		}
		bodyBytes = append(head[:headN], rest...)
	}
	// A 200 that declares the whole representation through Content-Range but
	// streams fewer bytes (a chunked body has no Content-Length to check up
	// front) is a truncated manifest, not a complete one.
	if hlsRangeBodyLengthMismatch(resp, len(bodyBytes)) {
		return nil, fmt.Errorf("partial HLS playlist (HTTP %d)", resp.StatusCode)
	}
	mp, err := ParseMasterPlaylist(string(bodyBytes), resp.Request.URL)
	if err != nil {
		return nil, err
	}
	chosen, _ := SelectVariant(mp, pref)
	return resolveHLSMaster(resp, masterURL, mp, chosen)
}

func resolveHLSMaster(resp *http.Response, entryURL string, mp *MasterPlaylist, chosen Variant) (*HLSResolution, error) {
	baseURL := resp.Request.URL
	cookieOrigin := canonicalOrigin(baseURL.String())
	rawSetCookies := resp.Header.Values("Set-Cookie")
	parsedCookies := resp.Cookies()
	var miniBody, resolvedVariant string
	if mp != nil {
		entry, entryErr := url.Parse(entryURL)
		allowRestricted := entryErr == nil && entry.Hostname() != "" && source.IsRestrictedMediaHost(entry.Hostname())
		var err error
		if mp.ContentSteering != "" {
			// Validate SERVER-URI up front, then skip single-variant reduction so
			// steering-capable players retain EXT-X-CONTENT-STEERING and all pathways.
			_, err = resolveHLSContentSteeringTag(mp.ContentSteering, baseURL, source.MaxExpandedHLSPlaylistBytes, allowRestricted)
		} else if mp.startLine != "" || len(mp.sessionKeys) > 0 || len(ReferencedRenditions(mp, chosen)) > 0 {
			miniBody, err = buildMiniMasterBounded(mp, chosen, baseURL, source.MaxExpandedHLSPlaylistBytes, allowRestricted)
		} else {
			resolvedVariant, err = resolveHLSPreselectURI(baseURL, chosen.URI, allowRestricted, false)
		}
		if err != nil {
			return nil, err
		}
	}
	if len(rawSetCookies) > 0 && len(parsedCookies) == 0 {
		// Unparseable Set-Cookie: skip preselection per APTV Ch. 5.7 so auth is never lost.
		return &HLSResolution{
			URL:           entryURL,
			CookieOrigin:  cookieOrigin,
			SkippedReason: "master 响应的 Set-Cookie 无法解析，跳过预选",
		}, nil
	}

	if mp == nil {
		return &HLSResolution{
			URL:          entryURL,
			CookieOrigin: cookieOrigin,
			Cookies:      parsedCookies,
		}, nil
	}
	if mp.ContentSteering != "" {
		return &HLSResolution{
			URL:           entryURL,
			CookieOrigin:  cookieOrigin,
			VariantCount:  len(mp.Variants),
			Cookies:       parsedCookies,
			SkippedReason: "master 响应含 EXT-X-CONTENT-STEERING，保留完整主清单",
		}, nil
	}
	if miniBody != "" {
		if len(rawSetCookies) > 0 {
			// Master sets cookies AND requires mini-master -> skip preselection per APTV Ch. 5.7.
			return &HLSResolution{
				URL:           entryURL,
				CookieOrigin:  cookieOrigin,
				VariantCount:  len(mp.Variants),
				Cookies:       parsedCookies,
				SkippedReason: "master 响应含 Set-Cookie 且需要迷你 master，跳过预选",
			}, nil
		}
		return &HLSResolution{
			URL:            baseURL.String(),
			CookieOrigin:   cookieOrigin,
			MiniMasterBody: miniBody,
			IsMiniMaster:   true,
			Chosen:         chosen,
			VariantCount:   len(mp.Variants),
			Cookies:        parsedCookies,
		}, nil
	}
	return &HLSResolution{
		URL:          resolvedVariant,
		variables:    mp.variables,
		CookieOrigin: cookieOrigin,
		Chosen:       chosen,
		VariantCount: len(mp.Variants),
		Cookies:      parsedCookies,
	}, nil
}

func isHLSPreselectHTTPURL(u *url.URL) bool {
	return u != nil && (u.Scheme == "http" || u.Scheme == "https") && source.NormalizeMediaHost(u.Hostname()) != ""
}

func resolveHLSPreselectURI(base *url.URL, ref string, allowRestricted, sessionKey bool) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.ContainsRune(ref, '\\') {
		return "", source.ErrHLSDisallowedURI
	}
	u, err := url.Parse(ref)
	if err != nil {
		return "", source.ErrHLSDisallowedURI
	}
	if base != nil && u.Scheme == "" {
		u = base.ResolveReference(u)
	}
	if host := u.Hostname(); !allowRestricted && host != "" && source.IsRestrictedMediaHost(host) {
		return "", source.ErrHLSDisallowedURI
	}
	resolved := u.String()
	if !isHLSPreselectHTTPURL(u) {
		if !sessionKey {
			return "", source.ErrHLSDisallowedURI
		}
		switch u.Scheme {
		case "skd", "urn", "blob", "data":
			resolved = ref
		default:
			return "", source.ErrHLSDisallowedURI
		}
	}
	if len(resolved) > source.MaxHLSResolvedURILen {
		return "", source.ErrHLSPlaylistTooLarge
	}
	return resolved, nil
}

// hlsAttributeNameByte reports whether c can continue an HLS attribute name.
// The grammar accepted by source.ResolveHLSURIAttributesBounded names an
// attribute with [A-Za-z0-9-] only; '_' separates attributes but cannot appear
// in a name.
func hlsAttributeNameByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-'
}

// hlsAttributeAnchor reports whether a quoted-attribute match may start at i:
// at the beginning of the text, or on a byte that cannot continue an attribute
// name. The anchor byte is consumed by the match, so the attribute name starts
// at i+1 for i > 0.
func hlsAttributeAnchor(attrs string, i int) bool {
	if i == 0 {
		return true
	}
	switch c := attrs[i]; {
	case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_', c == '-':
		return false
	}
	return true
}

// forEachHLSPreselectURI visits every URI=/SERVER-URI= attribute that the HLS
// attribute grammar recognizes, with the exact shape the previous
// FindAllStringSubmatch implementation matched: an anchor byte (start of text
// or a byte outside [A-Za-z0-9_-]), a name, optional spaces or tabs, '=', and a
// quoted value. The scan is single-pass and allocates nothing per attribute, so
// a multi-megabyte tag packed with unrelated attributes cannot materialize a
// slice for every match. It stops at the first callback error, and when the
// value of one attribute has no closing quote (no later match can succeed
// either) it ends the scan.
func scanHLSPreselectURIs(attrs string, fn func(valueStart, valueEnd int) error) error {
	for m := 0; m < len(attrs); {
		// At the start of the text the zero-width '^' anchor lets the name
		// begin immediately; everywhere else (and at the start when the first
		// byte cannot begin a name) an anchor byte is consumed first.
		var nameStart int
		if m == 0 && hlsAttributeNameByte(attrs[0]) {
			nameStart = 0
		} else {
			if !hlsAttributeAnchor(attrs, m) {
				m++
				continue
			}
			nameStart = m + 1
		}
		nameEnd := nameStart
		for nameEnd < len(attrs) && hlsAttributeNameByte(attrs[nameEnd]) {
			nameEnd++
		}
		if nameEnd == nameStart {
			m++
			continue
		}
		name := attrs[nameStart:nameEnd]
		i := nameEnd
		for i < len(attrs) && (attrs[i] == ' ' || attrs[i] == '\t') {
			i++
		}
		if i >= len(attrs) || attrs[i] != '=' {
			m++
			continue
		}
		i++
		for i < len(attrs) && (attrs[i] == ' ' || attrs[i] == '\t') {
			i++
		}
		if i >= len(attrs) || attrs[i] != '"' {
			m++
			continue
		}
		valueStart := i + 1
		quote := strings.IndexByte(attrs[valueStart:], '"')
		if quote < 0 {
			return nil
		}
		valueEnd := valueStart + quote
		if strings.EqualFold(name, "URI") || strings.EqualFold(name, "SERVER-URI") {
			if err := fn(valueStart, valueEnd); err != nil {
				return err
			}
		}
		m = valueEnd + 1
	}
	return nil
}

func forEachHLSPreselectURI(attrs string, fn func(value string) error) error {
	return scanHLSPreselectURIs(attrs, func(valueStart, valueEnd int) error {
		return fn(attrs[valueStart:valueEnd])
	})
}

func rewriteHLSPreselectURIs(attrs string, fn func(value string) (string, error)) (string, bool, error) {
	var b strings.Builder
	last := 0
	changed := false
	err := scanHLSPreselectURIs(attrs, func(valueStart, valueEnd int) error {
		orig := attrs[valueStart:valueEnd]
		repl, err := fn(orig)
		if err != nil {
			return err
		}
		if repl != orig {
			if !changed {
				b.Grow(len(attrs) + max(0, len(repl)-len(orig)))
				changed = true
			}
			b.WriteString(attrs[last:valueStart])
			b.WriteString(repl)
			last = valueEnd
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}
	if !changed {
		return attrs, false, nil
	}
	b.WriteString(attrs[last:])
	return b.String(), true, nil
}

func resolveHLSPreselectTag(line string, base *url.URL, maxBytes int, allowRestricted, sessionKey bool) (string, error) {
	resolved, err := source.ResolveHLSURIAttributesBounded(line, base, maxBytes)
	if err != nil {
		return "", err
	}
	_, attrs, ok := strings.Cut(resolved, ":")
	if !ok {
		attrs = ""
	}
	// Inspect each occurrence with the source package's attribute grammar so
	// duplicate attributes and whitespace-separated spellings cannot hide a URI
	// from validation.
	if err := forEachHLSPreselectURI(attrs, func(value string) error {
		_, err := resolveHLSPreselectURI(base, value, allowRestricted, sessionKey)
		return err
	}); err != nil {
		return "", err
	}
	return resolved, nil
}

func isHLSDataURI(raw string) bool {
	raw = strings.TrimSpace(raw)
	return len(raw) >= len("data:") && strings.EqualFold(raw[:len("data:")], "data:")
}

func isRFC2045Token(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
		switch c {
		case '(', ')', '<', '>', '@', ',', ';', ':', '\\', '"', '/', '[', ']', '?', '=':
			return false
		}
	}
	return true
}

// parseHLSContentSteeringDataURI validates and decodes an inline RFC 2397 data:
// URI for EXT-X-CONTENT-STEERING SERVER-URI per Apple's HLS Content Steering Spec.
func parseHLSContentSteeringDataURI(raw string) (meta string, isBase64 bool, decoded []byte, err error) {
	if len(raw) > source.MaxHLSResolvedURILen {
		return "", false, nil, source.ErrHLSPlaylistTooLarge
	}
	// RFC 2396 §2.4.3 / RFC 2397 §3 forbid unescaped whitespace or control bytes anywhere in the URI.
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return "", false, nil, source.ErrHLSDisallowedURI
		}
	}
	if !isHLSDataURI(raw) {
		return "", false, nil, source.ErrHLSDisallowedURI
	}
	var payload string
	var ok bool
	meta, payload, ok = strings.Cut(raw[len("data:"):], ",")
	if !ok || payload == "" {
		return "", false, nil, source.ErrHLSDisallowedURI
	}
	mediaType := ""
	if meta != "" {
		typePart := meta
		if idx := strings.LastIndexByte(meta, ';'); idx >= 0 && strings.EqualFold(meta[idx+1:], "base64") {
			isBase64 = true
			typePart = meta[:idx]
		}
		if typePart != "" {
			rawSegs := strings.Split(typePart, ";")
			rawType := rawSegs[0]
			if rawType != "" {
				rawMain, rawSub, hasSlash := strings.Cut(rawType, "/")
				if !hasSlash || strings.ContainsRune(rawSub, '/') {
					return "", false, nil, source.ErrHLSDisallowedURI
				}
				decMain, uErr := url.PathUnescape(rawMain)
				if uErr != nil || !isRFC2045Token(decMain) {
					return "", false, nil, source.ErrHLSDisallowedURI
				}
				decSub, uErr := url.PathUnescape(rawSub)
				if uErr != nil || !isRFC2045Token(decSub) {
					return "", false, nil, source.ErrHLSDisallowedURI
				}
				mediaType = strings.ToLower(decMain + "/" + decSub)
			}
			seenParams := make(map[string]struct{}, len(rawSegs)-1)
			for _, seg := range rawSegs[1:] {
				k, v, hasEq := strings.Cut(seg, "=")
				if !hasEq || k == "" || v == "" {
					return "", false, nil, source.ErrHLSDisallowedURI
				}
				decK, uErr := url.PathUnescape(k)
				if uErr != nil || !isRFC2045Token(decK) {
					return "", false, nil, source.ErrHLSDisallowedURI
				}
				decV, uErr := url.PathUnescape(v)
				if uErr != nil || decV == "" || hasControlByte(decV) {
					return "", false, nil, source.ErrHLSDisallowedURI
				}
				lowerK := strings.ToLower(decK)
				if _, dup := seenParams[lowerK]; dup {
					return "", false, nil, source.ErrHLSDisallowedURI
				}
				seenParams[lowerK] = struct{}{}
				if lowerK == "charset" {
					cs := decV
					if len(cs) >= 2 && cs[0] == '"' && cs[len(cs)-1] == '"' {
						cs = cs[1 : len(cs)-1]
					}
					if !strings.EqualFold(cs, "utf-8") && !strings.EqualFold(cs, "utf8") && !strings.EqualFold(cs, "us-ascii") {
						return "", false, nil, source.ErrHLSDisallowedURI
					}
				}
			}
		}
	}
	if mediaType != "" && mediaType != "application/vnd.apple.steering-list" && mediaType != "application/json" {
		return "", false, nil, source.ErrHLSDisallowedURI
	}
	if isBase64 {
		enc := payload
		if strings.ContainsRune(enc, '%') {
			enc, err = url.PathUnescape(enc)
			if err != nil {
				return "", false, nil, source.ErrHLSDisallowedURI
			}
		}
		decoded, err = base64.StdEncoding.DecodeString(enc)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(enc)
			if err != nil {
				return "", false, nil, source.ErrHLSDisallowedURI
			}
		}
	} else {
		unescaped, uErr := url.PathUnescape(payload)
		if uErr != nil {
			return "", false, nil, source.ErrHLSDisallowedURI
		}
		decoded = []byte(unescaped)
	}
	trimmed := bytes.TrimSpace(decoded)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return "", false, nil, source.ErrHLSDisallowedURI
	}
	return meta, isBase64, trimmed, nil
}

func encodeHLSContentSteeringDataURI(meta string, isBase64 bool, payload []byte) (string, error) {
	b64 := base64.StdEncoding.EncodeToString(payload)
	var out string
	if isBase64 {
		out = "data:" + meta + "," + b64
	} else {
		out = "data:" + meta + ";base64," + b64
	}
	if len(out) > source.MaxHLSResolvedURILen {
		return "", source.ErrHLSPlaylistTooLarge
	}
	return out, nil
}

// parseAndValidateSteeringManifest parses an HLS Content Steering JSON object,
// rejecting non-objects, non-string RELOAD-URI values, and duplicate RELOAD-URI
// keys (which could otherwise let a first-key-wins client observe an unvalidated
// URL). When RELOAD-URI is present and non-empty, it validates scheme/syntax and
// (when baseURL != nil or requireBase is true) resolves it against baseURL and
// enforces public-authority SSRF checks when publicOrigin is true.
func parseAndValidateSteeringManifest(raw []byte, baseURL *url.URL, publicOrigin, requireBase bool) (map[string]json.RawMessage, string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, "", source.ErrHLSDisallowedURI
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, "", source.ErrHLSDisallowedURI
	}
	manifest := make(map[string]json.RawMessage)
	reloadKeyCount := 0
	for dec.More() {
		kTok, kErr := dec.Token()
		if kErr != nil {
			return nil, "", source.ErrHLSDisallowedURI
		}
		key, ok := kTok.(string)
		if !ok {
			return nil, "", source.ErrHLSDisallowedURI
		}
		if key == "RELOAD-URI" {
			reloadKeyCount++
			if reloadKeyCount > 1 {
				return nil, "", source.ErrHLSDisallowedURI
			}
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, "", source.ErrHLSDisallowedURI
		}
		manifest[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, "", source.ErrHLSDisallowedURI
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return nil, "", source.ErrHLSDisallowedURI
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, "", source.ErrHLSDisallowedURI
	}

	rawReload, hasReload := manifest["RELOAD-URI"]
	if !hasReload {
		return manifest, "", nil
	}
	trimmedReload := bytes.TrimSpace(rawReload)
	if len(trimmedReload) == 0 || trimmedReload[0] != '"' {
		return nil, "", source.ErrHLSDisallowedURI
	}
	var reloadURI string
	if err := json.Unmarshal(trimmedReload, &reloadURI); err != nil {
		return nil, "", source.ErrHLSDisallowedURI
	}
	reloadURI = strings.TrimSpace(reloadURI)
	if reloadURI == "" {
		return manifest, "", nil
	}
	if strings.ContainsRune(reloadURI, '\\') || hasControlByte(reloadURI) {
		return nil, "", source.ErrHLSDisallowedURI
	}
	parsed, err := url.Parse(reloadURI)
	if err != nil {
		return nil, "", source.ErrHLSDisallowedURI
	}
	if parsed.Scheme != "" && !strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https") {
		return nil, "", source.ErrHLSDisallowedURI
	}
	if parsed.Opaque != "" {
		return nil, "", source.ErrHLSDisallowedURI
	}
	if baseURL == nil {
		if requireBase {
			return nil, "", source.ErrHLSDisallowedURI
		}
		if len(reloadURI) > source.MaxHLSResolvedURILen {
			return nil, "", source.ErrHLSPlaylistTooLarge
		}
		if parsed.Scheme != "" {
			if source.NormalizeMediaHost(parsed.Hostname()) == "" {
				return nil, "", source.ErrHLSDisallowedURI
			}
			if publicOrigin {
				if _, err := checkPublicHLSAuthority(reloadURI, ""); err != nil {
					return nil, "", err
				}
			}
		}
		return manifest, "", nil
	}
	resolved := baseURL.ResolveReference(parsed)
	resolved.Fragment = ""
	if !strings.EqualFold(resolved.Scheme, "http") && !strings.EqualFold(resolved.Scheme, "https") {
		return nil, "", source.ErrHLSDisallowedURI
	}
	if resolved.Opaque != "" || source.NormalizeMediaHost(resolved.Hostname()) == "" {
		return nil, "", source.ErrHLSDisallowedURI
	}
	absURL := resolved.String()
	if len(absURL) > source.MaxHLSResolvedURILen {
		return nil, "", source.ErrHLSPlaylistTooLarge
	}
	if publicOrigin {
		if _, err := checkPublicHLSAuthority(absURL, ""); err != nil {
			return nil, "", err
		}
	}
	return manifest, absURL, nil
}

// validateHLSContentSteeringDataURI validates an inline RFC 2397 data: URI for
// EXT-X-CONTENT-STEERING SERVER-URI per Apple's HLS Content Steering Spec.
func validateHLSContentSteeringDataURI(raw string) error {
	_, _, decoded, err := parseHLSContentSteeringDataURI(raw)
	if err != nil {
		return err
	}
	_, _, err = parseAndValidateSteeringManifest(decoded, nil, false, false)
	return err
}

func validateHLSContentSteeringDataURIWithBase(raw string, base *url.URL, allowRestricted bool) error {
	_, _, decoded, err := parseHLSContentSteeringDataURI(raw)
	if err != nil {
		return err
	}
	_, _, err = parseAndValidateSteeringManifest(decoded, base, !allowRestricted, true)
	return err
}

func resolveHLSContentSteeringTag(line string, base *url.URL, maxBytes int, allowRestricted bool) (string, error) {
	resolved, err := source.ResolveHLSURIAttributesBounded(line, base, maxBytes)
	if err != nil {
		return "", err
	}
	_, attrs, ok := strings.Cut(resolved, ":")
	if !ok {
		attrs = ""
	}
	if err := forEachHLSPreselectURI(attrs, func(value string) error {
		if isHLSDataURI(value) {
			return validateHLSContentSteeringDataURIWithBase(value, base, allowRestricted)
		}
		_, err := resolveHLSPreselectURI(base, value, allowRestricted, false)
		return err
	}); err != nil {
		return "", err
	}
	return resolved, nil
}
