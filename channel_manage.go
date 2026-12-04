package main

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
	_ "golang.org/x/image/webp"
	"golang.org/x/net/http/httpguts"

	"binggantv/internal/browser"
	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/preview"
	"binggantv/internal/source"
	"binggantv/internal/store"
	"binggantv/internal/store/fileops"
)

// resolveUA evaluates User-Agent random expressions once per session (returning plain UAs verbatim).
func (a *app) resolveUA(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		s = defaultPlatformUserAgent()
	}
	if a.uaSession != nil {
		return a.uaSession.Resolve(s)
	}
	return s
}

// resolveProxyURLForChannel returns the effective proxy URL for a channel + config pair
// following APTV Ch. 4.11 inheritance: channel proxy > config.ProxyID > global custom proxy > "".
// Any configured proxy that is malformed fails closed with a non-nil error instead of falling back to direct access.
func (a *app) resolveProxyURLForChannel(cfg *model.Config, ch model.Channel) (string, error) {
	if source.IsDetachedSourceSnapshot(cfg, ch) {
		cfg = nil
	}
	if s5 := strings.TrimSpace(ch[model.KeySOCKS5Proxy]); s5 != "" {
		u, err := source.ParseProxyURL("SOCKS5", s5)
		if err != nil {
			return "", err
		}
		return u.String(), nil
	}
	if hp := strings.TrimSpace(ch[model.KeyHTTPProxy]); hp != "" {
		u, err := source.ParseProxyURL("HTTP", hp)
		if err != nil {
			return "", err
		}
		return u.String(), nil
	}
	if srcPID := strings.TrimSpace(ch[model.KeySourceProxyID]); srcPID != "" {
		for _, p := range a.userProxies {
			if p.ID == srcPID {
				u, err := source.ParseProxyURL(p.Type, p.URLString())
				if err != nil {
					return "", err
				}
				return u.String(), nil
			}
		}
		return "", fmt.Errorf("渠道绑定的代理 %q 不存在或已被删除", srcPID)
	}
	if strings.TrimSpace(ch[model.KeySourceDirectProxy]) == "1" {
		return "", nil
	}
	if cfg != nil && cfg.DirectProxy() {
		return "", nil
	}
	if cfg != nil && strings.TrimSpace(cfg.ProxyID) != "" {
		for _, p := range a.userProxies {
			if p.ID == cfg.ProxyID {
				u, err := source.ParseProxyURL(p.Type, p.URLString())
				if err != nil {
					return "", err
				}
				return u.String(), nil
			}
		}
		return "", fmt.Errorf("配置绑定的代理 %q 不存在或已被删除", cfg.ProxyID)
	}
	if a.settings.useCustomProxy {
		proxyType, proxyAddr := a.resolveGlobalProxyTypeAddr()
		u, err := source.ParseProxyURL(proxyType, proxyAddr)
		if err != nil {
			return "", err
		}
		return u.String(), nil
	}
	return "", nil
}

// disableSystemProxyForChannel reports whether ambient HTTP_PROXY/HTTPS_PROXY must be bypassed
// for this channel (either global system proxy is disabled or the channel/config opted into Direct mode).
func (a *app) disableSystemProxyForChannel(cfg *model.Config, ch model.Channel) bool {
	if source.IsDetachedSourceSnapshot(cfg, ch) {
		cfg = nil
	}
	if !a.settings.useSystemHTTPProxy {
		return true
	}
	if ch != nil && strings.TrimSpace(ch[model.KeySourceDirectProxy]) == "1" {
		return true
	}
	if cfg != nil && cfg.DirectProxy() {
		return true
	}
	return false
}

// probeHeadersForChannel resolves headers for preview thumbnails and latency probes while
// stripping Stalker portal-scoped credentials and Referer whenever the channel media URL
// points to a different canonical origin than the portal (preventing cross-origin leaks).
func (a *app) probeHeadersForChannel(cfg *model.Config, ch model.Channel) (ua, referer string, headers map[string]string) {
	return a.probeHeadersForChannelURL(cfg, ch, ch.URL())
}

func (a *app) probeHeadersForChannelURL(cfg *model.Config, ch model.Channel, streamURL string) (ua, referer string, headers map[string]string) {
	ua, referer, headers = a.resolveChannelHeadersForTarget(cfg, ch, streamURL)
	if stalkerCmd, stalkerPortal, _, _, _ := a.stalkerParamsForChannel(cfg, ch); stalkerCmd != "" {
		portalOrigin := source.CanonicalOrigin(stalkerPortal)
		mediaOrigin := source.CanonicalOrigin(streamURL)
		if portalOrigin == "" || mediaOrigin != portalOrigin {
			headers = source.StripCredentialHeaders(headers)
			referer = ""
		}
	}
	return ua, referer, headers
}

// channelProbeCacheKey scopes preview thumbnail and latency cache entries by effective proxy,
// headers, User-Agent, Referer, and RTSP transport so changing route/network settings never reuses
// stale direct or differently-proxied probe results.
func (a *app) channelProbeCacheKey(cfg *model.Config, ch model.Channel) string {
	return a.channelProbeCacheKeyForURL(cfg, ch, ch.URL())
}

func (a *app) channelProbeCacheKeyForURL(cfg *model.Config, ch model.Channel, streamURL string) string {
	base := ch.Key()
	if base == "" {
		return ""
	}
	ua, ref, hdrs := a.probeHeadersForChannelURL(cfg, ch, streamURL)
	proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, ch)
	proxySig := proxyURL
	if proxyErr != nil {
		_, globalProxyAddr := a.resolveGlobalProxyTypeAddr()
		proxySig = "invalid:" + strings.TrimSpace(ch[model.KeySOCKS5Proxy]) + "|" +
			strings.TrimSpace(ch[model.KeyHTTPProxy]) + "|" +
			strings.TrimSpace(ch[model.KeySourceProxyID]) + "|" +
			strings.TrimSpace(globalProxyAddr)
	} else if proxySig == "" && a.disableSystemProxyForChannel(cfg, ch) {
		proxySig = "no-sys-proxy"
	} else if proxySig == "" {
		proxySig = remoteLogoSysProxyScope()
	}
	isRTSP := strings.HasPrefix(strings.ToLower(strings.TrimSpace(streamURL)), "rtsp://")
	rtspTCP := isRTSP && a.settings.rtspOverTCP
	targetChanged := streamURL != ch.URL()
	if !targetChanged && proxySig == "" && ref == "" && len(hdrs) == 0 && ua == a.resolveUA("") && !rtspTCP {
		return base
	}
	h := sha256.New()
	_, _ = h.Write([]byte(base))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(proxySig))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(ua))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(ref))
	_, _ = h.Write([]byte{0})
	if targetChanged {
		_, _ = h.Write([]byte(streamURL))
		_, _ = h.Write([]byte{0})
	}
	if rtspTCP {
		_, _ = h.Write([]byte("rtsp-tcp"))
	}
	if len(hdrs) > 0 {
		keys := make([]string, 0, len(hdrs))
		for k := range hdrs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(k))
			_, _ = h.Write([]byte{'='})
			_, _ = h.Write([]byte(hdrs[k]))
		}
	}
	sum := h.Sum(nil)
	return base + "#" + hex.EncodeToString(sum[:8])
}

// isCrossOriginXtreamChannel reports whether ch belongs to an Xtream config whose
// playback URL targets a different scheme+host+port origin than the Xtream portal.
// Portal-scoped credentials (Authorization, Cookie, Proxy-Authorization, Referer,
// custom API keys) configured on the Xtream config must not leak to a cross-origin
// direct_source or non-HTTP stream URL.
func isCrossOriginXtreamChannel(cfg *model.Config, ch model.Channel) bool {
	if cfg == nil || cfg.Type != model.ConfigTypeXtream || ch == nil {
		return false
	}
	chURL := strings.TrimSpace(ch[model.KeyURL])
	if chURL == "" {
		return false
	}
	portalURL := strings.TrimSpace(cfg.RemoteURL)
	if portalURL == "" {
		portalURL = strings.TrimSpace(ch[model.KeyXtreamServer])
	}
	portalOrigin := source.CanonicalOrigin(portalURL)
	if portalOrigin == "" {
		return true
	}
	return source.CanonicalOrigin(chURL) != portalOrigin
}

// isCrossOriginStalkerDirectChannel reports whether ch is a direct (non-Stalker-command)
// route inside a Stalker config whose playback URL targets a different canonical origin
// than the Stalker portal. Portal-scoped credentials configured on the Stalker config
// must not follow a direct replacement URL to a third-party origin.
func isCrossOriginStalkerDirectChannel(cfg *model.Config, ch model.Channel, streamURL string) bool {
	if cfg == nil || cfg.Type != model.ConfigTypeStalker || ch == nil {
		return false
	}
	if strings.TrimSpace(ch[model.KeyStalkerCmd]) != "" {
		return false
	}
	targetURL := strings.TrimSpace(streamURL)
	if targetURL == "" {
		targetURL = strings.TrimSpace(ch[model.KeyFusionVideo])
	}
	if targetURL == "" {
		targetURL = strings.TrimSpace(ch[model.KeyURL])
	}
	if targetURL == "" {
		return false
	}
	portalURL := strings.TrimSpace(cfg.RemoteURL)
	if portalURL == "" && cfg.MetaData != nil {
		portalURL = strings.TrimSpace(cfg.MetaData["endpoint"])
	}
	portalOrigin := source.CanonicalOrigin(portalURL)
	if portalOrigin == "" {
		return true
	}
	return source.CanonicalOrigin(targetURL) != portalOrigin
}

// resolveChannelHeaders builds the 4-layer header map: channel > config > global custom > default UA.
// A header given an empty value is an RFC 9110 explicit clear: it removes the inherited value
// instead of being stored as an empty field, so a config or channel can suppress a global
// User-Agent/Referer/custom header. Layer keys are applied in sorted order, so case-insensitive
// duplicates resolve deterministically instead of by Go's randomized map iteration.
func (a *app) resolveChannelHeaders(cfg *model.Config, ch model.Channel) (ua, referer string, headers map[string]string) {
	return a.resolveChannelHeadersForTarget(cfg, ch, ch.URL())
}

func (a *app) resolveChannelHeadersForTarget(cfg *model.Config, ch model.Channel, streamURL string) (ua, referer string, headers map[string]string) {
	ua, referer, headers, _ = a.resolveChannelHeadersWithClearForTarget(cfg, ch, streamURL)
	return ua, referer, headers
}

// resolveChannelHeadersWithClear additionally reports whether User-Agent was
// explicitly cleared (for example, "User-Agent:" or "User-Agent=").
func (a *app) resolveChannelHeadersWithClear(cfg *model.Config, ch model.Channel) (ua, referer string, headers map[string]string, uaCleared bool) {
	return a.resolveChannelHeadersWithClearForTarget(cfg, ch, ch.URL())
}

func (a *app) resolveChannelHeadersWithClearForTarget(cfg *model.Config, ch model.Channel, streamURL string) (ua, referer string, headers map[string]string, uaCleared bool) {
	headers = make(map[string]string)
	deleteCI := func(k string) {
		for existing := range headers {
			if strings.EqualFold(existing, k) {
				delete(headers, existing)
			}
		}
	}
	setCI := func(k, v string) {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" {
			return
		}
		deleteCI(k)
		if v == "" {
			// Explicit clear: drop the inherited field and never store an empty one.
			return
		}
		headers[k] = v
	}
	applyLayer := func(pairs map[string]string, skip func(string) bool) {
		if len(pairs) == 0 {
			return
		}
		keys := make([]string, 0, len(pairs))
		for k := range pairs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if skip != nil && skip(k) {
				continue
			}
			v := pairs[k]
			switch {
			case strings.EqualFold(strings.TrimSpace(k), "User-Agent"):
				deleteCI(k)
				if strings.TrimSpace(v) == "" {
					// A clear suppresses the inherited configured UA; no empty
					// User-Agent field is left for callers to apply next to ua.
					ua = ""
					uaCleared = true
				} else {
					ua = a.resolveUA(v)
					uaCleared = false
				}
			case strings.EqualFold(strings.TrimSpace(k), "Referer"):
				deleteCI(k)
				referer = strings.TrimSpace(v)
			default:
				setCI(k, v)
			}
		}
	}

	// 1. Default / Global UA + global custom headers (skipped for untrusted LAN/DLNA-received URLs).
	if ch != nil && ch[model.KeySkipGlobalHeaders] == "1" {
		ua = defaultPlatformUserAgent()
	} else {
		ua = a.resolveUA(a.settings.customUserAgent)
		applyLayer(source.ParseCustomHeaders(a.settings.customHTTPHeaders), nil)
	}

	// 2. Config-level headers (never apply a live Stalker/Xtream config's headers to a saved
	// snapshot pointing at a different portal/server or account, such as Recently Played after edit,
	// and never attach portal-scoped credentials to an Xtream direct_source or a Stalker direct
	// replacement URL on a different origin).
	if cfg != nil && !source.IsDetachedSourceSnapshot(cfg, ch) {
		crossOriginPortal := isCrossOriginXtreamChannel(cfg, ch) || isCrossOriginStalkerDirectChannel(cfg, ch, streamURL)
		skipCredential := func(k string) bool {
			return crossOriginPortal && source.IsCredentialHeader(k)
		}
		applyLayer(cfg.Headers, skipCredential)
	}

	// 3. Channel-level overrides (highest priority).
	if ch != nil {
		applyLayer(source.ParseCustomHeaders(ch[model.KeyHTTPHeader]), nil)
		if cu := strings.TrimSpace(ch[model.KeyHTTPUserAgent]); cu != "" {
			var override string
			var err error
			if ch[model.KeyHTTPUserAgentLiteral] == "1" {
				override, err = browser.ValidateCustomUA(ch[model.KeyHTTPUserAgent])
			} else {
				override = a.resolveUA(cu)
			}
			if err == nil {
				deleteCI("User-Agent")
				ua = override
				uaCleared = false
			}
		}
		if cr := strings.TrimSpace(ch[model.KeyHTTPReferrer]); cr != "" {
			referer = cr
			setCI("Referer", cr)
		}
	}
	// 4. Origin scoping. SnapshotChannelWithSource materializes the source's
	// origin-scoped credentials onto the channel itself, so Favorites, detached
	// Recently Played snapshots, and Merge-config members carry Authorization,
	// Cookie, Referer, and custom API keys even when cfg is nil or a Merge config.
	// The portal origin is derived from the channel's own Xtream metadata (or its
	// Merge member), and the same credential-header filter used for config headers
	// is applied to the channel layer so a cross-origin direct_source never
	// receives them.
	if ch != nil {
		referer, headers = a.scopePlaybackHeadersForTarget(cfg, ch, streamURL, referer, headers)
	}
	return ua, referer, headers, uaCleared
}

// getCachedBitmap caches GPU ui.Bitmap instances by cacheKey to avoid per-frame pixel re-uploads.
// Eviction is LRU, so a scroll back to a tile just off screen still finds its bitmap.
func (a *app) getThumbBitmap(key string, img image.Image) *ui.Bitmap {
	if img == nil || key == "" {
		return nil
	}
	if a.thumbBitmaps == nil {
		a.thumbBitmaps = make(map[string]*ui.Bitmap)
	}
	extra := a.pagesExtra()
	if bm, ok := a.thumbBitmaps[key]; ok {
		extra.thumbLRU.touch(key)
		return bm
	}
	extra.thumbLRU.evict(a.thumbBitmaps, 120)
	bm := ui.NewBitmap(img)
	a.thumbBitmaps[key] = bm
	extra.thumbLRU.touch(key)
	return bm
}

// applyThumbnailCapture stores one finished preview capture unless the bitmap
// cache was cleared after the capture was queued. bmGen is thumbBitmapGen read
// on the UI thread before the async request; a mismatch means Settings' Clear
// Preview Cache or the memory-pressure guard already dropped this generation,
// so inserting res.Image would recreate a stale bitmap after the clear.
func (a *app) applyThumbnailCapture(bmGen uint64, key string, img image.Image) bool {
	if a.thumbBitmapGen != bmGen || key == "" || img == nil {
		return false
	}
	delete(a.thumbBitmaps, key)
	return a.getThumbBitmap(key, img) != nil
}

func (a *app) needsCustomLogoClient(cfg *model.Config, ch model.Channel) bool {
	if source.IsDetachedSourceSnapshot(cfg, ch) {
		cfg = nil
	}
	if cfg != nil && (cfg.DirectProxy() || strings.TrimSpace(cfg.ProxyID) != "") {
		return true
	}
	if ch != nil && (strings.TrimSpace(ch[model.KeySourceDirectProxy]) == "1" ||
		strings.TrimSpace(ch[model.KeySourceProxyID]) != "" ||
		strings.TrimSpace(ch[model.KeyHTTPProxy]) != "" ||
		strings.TrimSpace(ch[model.KeySOCKS5Proxy]) != "") {
		return true
	}
	return false
}

const (
	// maxRemoteLogoCache bounds the decoded remote logo cache by entry count; the byte budget
	// below bounds it too.
	maxRemoteLogoCache = 1024
	// maxRemoteLogoCacheBytes bounds the approximate RGBA footprint of the decoded remote logo
	// cache, so a set of large logos cannot grow memory without limit.
	maxRemoteLogoCacheBytes int64 = 64 << 20
	// maxRemoteLogoBytes bounds one remote logo download accepted for decoding.
	maxRemoteLogoBytes int64 = 4 << 20
	// maxRemoteLogoDimension bounds one decoded remote logo edge.
	maxRemoteLogoDimension = 4096
	// maxRemoteLogoPixels bounds width*height of a remote logo, so a crafted header declaring
	// enormous dimensions is rejected before image.Decode allocates its pixels. The 8 Mpx
	// dimension limit and the decoded byte budget are checked independently.
	maxRemoteLogoPixels int64 = 8_000_000
	// maxRemoteLogoDecodedBytes bounds the decoded pixel footprint implied by the PNG/JPEG/WebP
	// header, not just its pixel count: a 431 KB 16-bit 4000×2000 PNG decodes to a 64 MiB
	// *image.NRGBA64, which trimTransparentLogoMargins then copies again. Six concurrent workers
	// could therefore hold ~729 MiB of heap from one tiny playlist entry; a bit-depth-aware
	// budget rejects it from the header before image.Decode allocates anything.
	maxRemoteLogoDecodedBytes int64 = 16 << 20
	// maxRemoteLogoTrimDimension bounds the edge of the image handed to trimTransparentLogoMargins.
	// The trim allocates a cropped copy of its input, so trimming a multi-megapixel logo first and
	// downscaling afterwards triples peak heap for no visual gain. Downscaling to this working size
	// first keeps the trim to at most ~1 MiB.
	maxRemoteLogoTrimDimension = 512
	// maxRemoteLogoDisplayDimension bounds the cached logo's longest edge after off-thread
	// downscaling, keeping each cached bitmap at most 256×256 RGBA (~256 KiB).
	maxRemoteLogoDisplayDimension = 256
	// maxConcurrentRemoteLogoFetches caps simultaneous remote logo HTTP downloads, image
	// decodes, and off-thread downscales so rapid scrolling cannot spike memory or CPU.
	maxConcurrentRemoteLogoFetches = 6
	// maxPendingRemoteLogoFetches caps queued remote logo fetches waiting for a worker slot
	// so large bursts cannot grow memory unbounded; excess misses retry on the next repaint.
	maxPendingRemoteLogoFetches = 512
)

// logoHostTier classifies the network reachability class of a URL host, so a logo fetch can be
// checked against the tier of the playlist that supplied it.
type logoHostTier int

const (
	// logoHostPublic is an ordinary internet host (or a name that does not parse as an IP).
	logoHostPublic logoHostTier = iota
	// logoHostPrivate is RFC1918 / IPv6 ULA space: a home LAN.
	logoHostPrivate
	// logoHostLoopback is 127.0.0.0/8, ::1 or *.localhost: this device.
	logoHostLoopback
	// logoHostUnreachable is unspecified, multicast, link-local or cloud metadata space, which a
	// remote logo has no legitimate reason to reach and which must never be probed.
	logoHostUnreachable
)

// metadataHosts are the well-known cloud instance metadata service names and addresses. A remote
// logo URL that resolves to one of these is a blind SSRF probe for instance credentials.
var metadataHosts = map[string]bool{
	"metadata":                   true,
	"metadata.google.internal":   true,
	"metadata.goog":              true,
	"instance-data":              true,
	"instance-data.ec2.internal": true,
	"metadata.azure.internal":    true,
	"169.254.169.254":            true,
	"169.254.170.2":              true,
	"100.100.100.200":            true, // Alibaba Cloud
	"fd00:ec2::254":              true, // AWS IMDS over IPv6
}

var (
	logoNAT64WellKnown   = netip.MustParsePrefix("64:ff9b::/96")
	logoLocalNAT64       = netip.MustParsePrefix("64:ff9b:1::/48")
	logoIPv4Translated   = netip.MustParsePrefix("::ffff:0:0:0/96")
	logoIPv4Compatible   = netip.MustParsePrefix("::/96")
	logoSixToFour        = netip.MustParsePrefix("2002::/16")
	teredoPrefix         = netip.MustParsePrefix("2001::/32")
	ipv4LimitedBroadcast = netip.MustParseAddr("255.255.255.255")
)

// unwrapLogoEmbeddedIPv4s extracts IPv4 addresses from transition formats with fixed layouts.
func unwrapLogoEmbeddedIPv4s(addr netip.Addr) [3]netip.Addr {
	var embedded [3]netip.Addr
	if !addr.Is6() || addr.Is4In6() {
		return embedded
	}
	b := addr.As16()
	switch {
	case logoNAT64WellKnown.Contains(addr), logoIPv4Translated.Contains(addr),
		logoIPv4Compatible.Contains(addr) && !addr.IsUnspecified() && !addr.IsLoopback():
		embedded[0] = netip.AddrFrom4([4]byte(b[12:16]))
	case logoSixToFour.Contains(addr):
		embedded[0] = netip.AddrFrom4([4]byte(b[2:6]))
	case teredoPrefix.Contains(addr):
		// Teredo carries the server address and the bitwise-complemented client address.
		embedded[0] = netip.AddrFrom4([4]byte(b[4:8]))
		embedded[1] = netip.AddrFrom4([4]byte{^b[12], ^b[13], ^b[14], ^b[15]})
	}
	// An ISATAP interface ID can coexist with another transition prefix.
	if (b[8] == 0 || b[8] == 2) && b[9] == 0 && b[10] == 0x5e && b[11] == 0xfe {
		embedded[2] = netip.AddrFrom4([4]byte(b[12:16]))
	}
	return embedded
}

// classifyLogoHost tiers a URL host name. Names without a known tier are
// checked again once their addresses are available at dial time.
func classifyLogoHost(host string) logoHostTier {
	host = source.NormalizeMediaHost(host)
	if host == "" {
		return logoHostUnreachable
	}
	if addr := parseLogoIP(host); addr.IsValid() {
		return classifyLogoAddr(addr)
	}
	if metadataHosts[host] {
		return logoHostUnreachable
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return logoHostLoopback
	}
	if host == "local" || strings.HasSuffix(host, ".local") {
		return logoHostPrivate
	}
	return logoHostPublic
}

// logoLocalNAT64IPv4s returns candidates for each RFC 6052 layout in the local-use prefix.
func logoLocalNAT64IPv4s(addr netip.Addr) [4]netip.Addr {
	var candidates [4]netip.Addr
	b := addr.As16()
	// RFC 6052 reserves byte 8 as zero for all supported prefix lengths.
	if b[8] != 0 {
		return candidates
	}
	for i, raw := range [4][4]byte{
		{b[6], b[7], b[9], b[10]},    // /48
		{b[7], b[9], b[10], b[11]},   // /56
		{b[9], b[10], b[11], b[12]},  // /64
		{b[12], b[13], b[14], b[15]}, // /96
	} {
		// An empty slice is common when a different layout carries the destination.
		if raw != [4]byte{} {
			candidates[i] = netip.AddrFrom4(raw)
		}
	}
	return candidates
}

// classifyLogoLocalNAT64 treats the RFC 8215 allocation as local and uses the most
// restrictive tier among plausible IPv4 destinations when the layout is unknown.
func classifyLogoLocalNAT64(addr netip.Addr) logoHostTier {
	if addr == logoLocalNAT64.Addr() {
		return logoHostUnreachable
	}
	tier := logoHostPrivate
	for _, ip := range logoLocalNAT64IPv4s(addr) {
		tier = max(tier, classifyLogoIP(ip))
	}
	return tier
}

// classifyLogoAddr applies the same transition address policy at admission and after DNS lookup.
func classifyLogoAddr(addr netip.Addr) logoHostTier {
	addr = addr.Unmap().WithZone("")
	tier := classifyLogoIP(addr)
	if logoLocalNAT64.Contains(addr) {
		tier = max(tier, classifyLogoLocalNAT64(addr))
	}
	for _, inner := range unwrapLogoEmbeddedIPv4s(addr) {
		tier = max(tier, classifyLogoIP(inner))
	}
	return tier
}

// classifyLogoIP tiers one concrete address.
func classifyLogoIP(addr netip.Addr) logoHostTier {
	if !addr.IsValid() {
		return logoHostPublic
	}
	if metadataHosts[addr.String()] {
		return logoHostUnreachable
	}
	switch {
	case addr.IsUnspecified(), addr.IsMulticast(), addr.IsLinkLocalUnicast(), addr.IsLinkLocalMulticast(),
		addr.Is4() && addr.As4()[0] == 0, addr == ipv4LimitedBroadcast:
		return logoHostUnreachable
	case addr.IsLoopback():
		return logoHostLoopback
	case addr.IsPrivate():
		return logoHostPrivate
	}
	// RFC1918 only covers IPv4; fc00::/7 is the IPv6 unique-local range netip.IsPrivate also
	// reports, but be explicit in case a Go release changes that.
	if addr.Is6() && addr.As16()[0]&0xfe == 0xfc {
		return logoHostPrivate
	}
	// Carrier-grade NAT addresses reach the provider's internal network.
	if addr.Is4() {
		b := addr.As4()
		if b[0] == 100 && b[1] >= 64 && b[1] <= 127 {
			return logoHostPrivate
		}
	}
	return logoHostPublic
}

// parseLogoIP accepts canonical literals and the short, integer, octal, and
// hexadecimal IPv4 forms some platform resolvers and proxies recognize.
func parseLogoIP(host string) netip.Addr {
	host = strings.TrimSuffix(strings.TrimSpace(host), ".")
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr
	}
	parts := strings.SplitN(strings.ToLower(host), ".", 5)
	if len(parts) > 4 {
		return netip.Addr{}
	}
	var address uint32
	for i, part := range parts {
		base := 10
		if strings.HasPrefix(part, "0x") {
			base, part = 16, part[2:]
		} else if len(part) > 1 && part[0] == '0' {
			base = 8
		}
		value, err := strconv.ParseUint(part, base, 32)
		if err != nil {
			return netip.Addr{}
		}
		if i == len(parts)-1 {
			if value >= 1<<(8*(5-len(parts))) {
				return netip.Addr{}
			}
			address |= uint32(value)
		} else {
			if value > 255 {
				return netip.Addr{}
			}
			address |= uint32(value) << (8 * (3 - i))
		}
	}
	return netip.AddrFrom4([4]byte{byte(address >> 24), byte(address >> 16), byte(address >> 8), byte(address)})
}

// logoOriginTier grants LAN and loopback access to a configured local source. Favorites, history,
// deep links, detached snapshots and merge configs without an explicit local member use the public
// tier whenever the source config is missing or does not match. A remote playlist requires its own
// RemoteURL to establish its origin.
func logoOriginTier(cfg *model.Config, ch model.Channel) logoHostTier {
	if cfg == nil || source.IsDetachedSourceSnapshot(cfg, ch) {
		return logoHostPublic
	}
	switch cfg.Type {
	case model.ConfigTypeLocal:
		return logoHostLoopback
	case model.ConfigTypeMerge:
		return logoHostPublic
	case model.ConfigTypeRemote:
		if strings.TrimSpace(cfg.RemoteURL) == "" {
			return logoHostPublic
		}
	}
	// A channel's playback URL is independent of the source that supplied the logo.
	return logoOriginTierFrom(cfg.RemoteURL, ch[model.KeyStalkerPortal], ch[model.KeyXtreamServer])
}

// logoOriginTierForChannel resolves a merged channel's logo trust tier from its
// owning member config (KeyMergeSourceID), defaulting to logoHostPublic unless
// that owning member establishes local trust.
func (a *app) logoOriginTierForChannel(cfg *model.Config, ch model.Channel) logoHostTier {
	if cfg != nil && cfg.Type == model.ConfigTypeMerge {
		if a == nil || ch == nil {
			return logoHostPublic
		}
		memberID := strings.TrimSpace(ch[model.KeyMergeSourceID])
		if memberID == "" {
			return logoHostPublic
		}
		if len(cfg.MergeSourceIDs) > 0 && !slices.Contains(cfg.MergeSourceIDs, memberID) {
			return logoHostPublic
		}
		memberCfg := a.findConfigByID(memberID)
		if memberCfg == nil || memberCfg.Type == model.ConfigTypeMerge {
			return logoHostPublic
		}
		return logoOriginTier(memberCfg, ch)
	}
	return logoOriginTier(cfg, ch)
}

// logoOriginTierFrom requires at least one local origin URL. Every supplied origin must be local.
func logoOriginTierFrom(evidence ...string) logoHostTier {
	sawLocal := false
	for _, raw := range evidence {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.ContainsRune(raw, '\\') {
			return logoHostPublic
		}
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			return logoHostPublic
		}
		switch classifyLogoHost(u.Hostname()) {
		case logoHostLoopback, logoHostPrivate:
			sawLocal = true
		default:
			return logoHostPublic
		}
	}
	if sawLocal {
		return logoHostLoopback
	}
	return logoHostPublic
}

// remoteLogoRedirectGuard re-runs the target tier check on every hop of a logo fetch, so a public
// logo host cannot redirect the request into loopback, a metadata service or the local LAN.
func remoteLogoRedirectGuard(origin logoHostTier) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, _ []*http.Request) error {
		if req == nil || req.URL == nil {
			return errRemoteLogoBlocked
		}
		if req.Response != nil && strings.ContainsRune(req.Response.Header.Get("Location"), '\\') {
			return errRemoteLogoBlocked
		}
		switch strings.ToLower(req.URL.Scheme) {
		case "http", "https":
		default:
			return errRemoteLogoBlocked
		}
		if !logoHostAllowed(classifyLogoHost(req.URL.Hostname()), origin) {
			return errRemoteLogoBlocked
		}
		return nil
	}
}

// errRemoteLogoBlocked reports a logo fetch or redirect the SSRF guard refused. It is permanent, so
// the cache key is written off like a size refusal instead of retried.
var errRemoteLogoBlocked = errors.New("远程台标地址被拒绝")

type remoteLogoFetchJob struct {
	app           *app
	client        *http.Client
	originTier    logoHostTier
	logoURL       string
	cacheKey      string
	logoEpoch     uint64
	reqCtx        context.Context
	hasDispatcher bool
	services      ui.Services
	systemScope   string
	resolveProxy  func(*http.Request) (*url.URL, error)
	nativeState   *remoteLogoNativeProxyState
}

// logoFetchTargetAllowed re-checks a fetch target against the tier its job was admitted with.
func logoFetchTargetAllowed(logoURL string, origin logoHostTier) bool {
	if strings.ContainsRune(logoURL, '\\') {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(logoURL))
	if err != nil || u.Hostname() == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return false
	}
	return logoHostAllowed(classifyLogoHost(u.Hostname()), origin)
}

func logoHostAllowed(target, origin logoHostTier) bool {
	switch target {
	case logoHostPublic:
		return true
	case logoHostLoopback:
		return origin == logoHostLoopback
	case logoHostPrivate:
		return origin == logoHostLoopback || origin == logoHostPrivate
	}
	return false
}

// remoteLogoDialContext checks every candidate, then passes its literal address
// to the dialer so dialing cannot resolve the hostname again.
func remoteLogoDialContext(
	origin logoHostTier,
	lookupIP func(context.Context, string, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if !logoHostAllowed(classifyLogoHost(host), origin) {
			return nil, errRemoteLogoBlocked
		}
		ip := parseLogoIP(host)
		if ip.IsValid() {
			return dial(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		}
		ips, err := lookupIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		allowed := make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			// A resolved answer is judged by the address it really reaches: a DNS record holding
			// a NAT64 or 6to4 literal must not smuggle in a loopback or metadata target.
			if ip.IsValid() && logoHostAllowed(classifyLogoAddr(ip), origin) {
				allowed = append(allowed, ip.Unmap())
			}
		}
		if len(allowed) == 0 {
			return nil, errRemoteLogoBlocked
		}
		return netx.DialValidatedIPs(ctx, network, port, allowed, dial)
	}
}

// guardRemoteLogoTransport installs the tier guard on client and returns the
// cleanup for the transport clone it may build (the caller owns the clone).
func guardRemoteLogoTransport(client *http.Client, origin logoHostTier) func() {
	noop := func() {}
	if client.Transport == nil {
		client.Transport = http.DefaultTransport
	}
	base := source.BaseHTTPTransport(client.Transport)
	if base == nil {
		return noop
	}
	proxy := base.Proxy
	if proxy != nil {
		baseProxy := proxy
		proxy = func(req *http.Request) (*url.URL, error) {
			selected, err := baseProxy(req)
			if err != nil || selected == nil {
				return selected, err
			}
			// A forward proxy resolves destination hostnames on its own side, so
			// this transport cannot enforce the resolved-address guard against
			// DNS rebinding or split-horizon names resolving to loopback, LAN, or
			// metadata endpoints. Refuse forward-proxied logo fetches for
			// restricted origins (public/private); direct routes (selected == nil)
			// continue through remoteLogoDialContext.
			return nil, errRemoteLogoBlocked
		}
	}
	cloned, cleanup := source.CloneClientWithProxy(client, proxy)
	if _, native := cloned.Transport.(*http.Transport); native && client.Transport != base {
		// The clone helper preserves the app's retry wrapper. Keep other
		// wrappers intact when it can only clone their underlying transport.
		return cleanup
	}
	client.Transport = cloned.Transport
	transport := source.BaseHTTPTransport(client.Transport)
	// Each logo fetch owns its clone and has no later callers for its pool.
	transport.DisableKeepAlives = true
	dial := transport.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
		if legacy := transport.Dial; legacy != nil {
			dial = func(_ context.Context, network, addr string) (net.Conn, error) {
				return legacy(network, addr)
			}
		}
	}
	lookup := net.DefaultResolver.LookupNetIP
	transport.DialContext = remoteLogoDialContext(origin, lookup, dial)
	if tlsDial := transport.DialTLSContext; tlsDial != nil {
		transport.DialTLSContext = remoteLogoDialContext(origin, lookup, tlsDial)
	} else if tlsDial := transport.DialTLS; tlsDial != nil {
		transport.DialTLSContext = remoteLogoDialContext(origin, lookup, func(_ context.Context, network, addr string) (net.Conn, error) {
			return tlsDial(network, addr)
		})
	}
	return cleanup
}

// remoteLogoGuardedClient installs request and transport restrictions on clones
// of the shared client for every origin tier (including logoHostLoopback) so
// blocked metadata and link-local destinations can never reach the dialer. The
// returned cleanup releases the transport clone the guard may have built.
func remoteLogoGuardedClient(c *http.Client, origin logoHostTier) (*http.Client, func()) {
	if c == nil {
		c = http.DefaultClient
	}
	cp := *c
	cleanup := guardRemoteLogoTransport(&cp, origin)
	// Chain any guard the client already carries so a proxy client keeps its own restrictions.
	existing := c.CheckRedirect
	guard := remoteLogoRedirectGuard(origin)
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if existing != nil {
			if err := existing(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return guard(req, via)
	}
	return &cp, cleanup
}

type remoteLogoFetchPool struct {
	mu     sync.Mutex
	active int
	queue  []remoteLogoFetchJob
}

var defaultRemoteLogoPool remoteLogoFetchPool

func (p *remoteLogoFetchPool) enqueue(job remoteLogoFetchJob) bool {
	p.mu.Lock()
	if p.active < maxConcurrentRemoteLogoFetches {
		p.active++
		p.mu.Unlock()
		go p.runWorker(job)
		return true
	}
	if len(p.queue) >= maxPendingRemoteLogoFetches {
		p.mu.Unlock()
		return false
	}
	p.queue = append(p.queue, job)
	p.mu.Unlock()
	return true
}

func (p *remoteLogoFetchPool) runWorker(first remoteLogoFetchJob) {
	job := first
	for {
		executeRemoteLogoFetch(job)
		p.mu.Lock()
		if len(p.queue) == 0 {
			p.active--
			p.mu.Unlock()
			return
		}
		job = p.queue[0]
		p.queue[0] = remoteLogoFetchJob{}
		p.queue = p.queue[1:]
		if len(p.queue) == 0 {
			p.queue = nil
		}
		p.mu.Unlock()
	}
}

func executeRemoteLogoFetch(job remoteLogoFetchJob) {
	a := job.app
	a.remoteLogoMu.Lock()
	stale := a.remoteLogoEpoch != job.logoEpoch
	a.remoteLogoMu.Unlock()
	if stale {
		return
	}
	finishWithoutResult := func() {
		a.remoteLogoMu.Lock()
		defer a.remoteLogoMu.Unlock()
		if a.remoteLogoEpoch == job.logoEpoch {
			delete(a.remoteLogoInFlight, job.cacheKey)
		}
	}
	if job.reqCtx.Err() != nil || a.isShuttingDown() {
		finishWithoutResult()
		return
	}
	ctx, cancel := context.WithTimeout(job.reqCtx, 10*time.Second)
	defer cancel()
	// Re-check the target before the request goes out: the config could have been re-pointed at a
	// different playlist while this job sat in the queue, and the guard must see the tier this job
	// was admitted with.
	if !logoFetchTargetAllowed(job.logoURL, job.originTier) {
		a.remoteLogoMu.Lock()
		if a.remoteLogoEpoch == job.logoEpoch {
			delete(a.remoteLogoInFlight, job.cacheKey)
			a.recordRemoteLogoFailure(job.cacheKey, false)
		}
		a.remoteLogoMu.Unlock()
		return
	}
	var decoded image.Image
	var transient bool
	var routes *remoteLogoProxyRoutes
	if job.systemScope != "" {
		routes = &remoteLogoProxyRoutes{scope: job.systemScope, resolve: source.SystemProxyDynamic}
		if job.systemScope == remoteLogoNativeScope {
			routes.resolve = job.resolveProxy
			routes.observed = make(map[string][sha256.Size]byte)
		}
	}
	var unchanged bool
	if job.nativeState != nil && len(job.nativeState.routes) != 0 {
		unchanged = routes.matches(ctx, job.nativeState)
		if !unchanged {
			clear(routes.observed)
		}
	}
	if req, rErr := http.NewRequestWithContext(ctx, http.MethodGet, job.logoURL, nil); rErr == nil && !unchanged && ctx.Err() == nil {
		// Every hop of a logo fetch — including any 30x a public host issues — must stay in the
		// origin's tier, so a logo server cannot redirect the blind GET into 127.0.0.1,
		// 169.254.169.254 or the local router.
		client, cleanup := job.prepareClient(routes)
		defer cleanup()
		resp, err := client.Do(req)
		if err != nil {
			transient = !errors.Is(err, errRemoteLogoBlocked)
		} else {
			switch {
			case resp.StatusCode >= 200 && resp.StatusCode < 300:
				decoded, err = decodeRemoteLogoResponse(resp)
				var netErr net.Error
				transient = errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded)
			case resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
				transient = true
			}
			_ = resp.Body.Close()
		}
	}
	var lightAdapted, darkAdapted image.Image
	if decoded != nil {
		lightAdapted, darkAdapted = adaptExposedTransparentLogoInks(decoded)
	}
	var nativeState *remoteLogoNativeProxyState
	if job.systemScope == remoteLogoNativeScope && (decoded != nil || unchanged) {
		nativeState = &remoteLogoNativeProxyState{
			routes:  routes.observed,
			expires: time.Now().Add(remoteLogoSystemProxyTTL),
		}
	}
	commit := func() {
		a.uiPersistMu.Lock()
		defer a.uiPersistMu.Unlock()
		a.remoteLogoMu.Lock()
		defer a.remoteLogoMu.Unlock()
		if a.remoteLogoEpoch != job.logoEpoch {
			return
		}
		delete(a.remoteLogoInFlight, job.cacheKey)
		if a.shuttingDown || job.reqCtx.Err() != nil ||
			(job.systemScope != "" && remoteLogoSysProxyScope() != job.systemScope) {
			return
		}
		if decoded != nil {
			bm := ui.NewBitmap(decoded)
			recordLogoBitmapTonePrecomputed(bm, lightAdapted, darkAdapted)
			a.storeRemoteLogoLocked(job.cacheKey, bm)
		}
		if decoded != nil || unchanged {
			if nativeState != nil {
				if entry := a.pagesExtra().remoteLogoLRU.index[job.cacheKey]; entry != nil {
					value := entry.Value.(remoteLogoLRUEntry)
					value.nativeState = nativeState
					entry.Value = value
				}
			}
			delete(a.remoteLogoFailCount, job.cacheKey)
			delete(a.remoteLogoRetryAfter, job.cacheKey)
		} else {
			a.recordRemoteLogoFailure(job.cacheKey, transient)
		}
	}
	if job.reqCtx.Err() != nil || a.isShuttingDown() {
		finishWithoutResult()
	} else if job.hasDispatcher {
		a.dispatchTo(winScopeMain|winScopePlayer, commit)
	} else {
		commit()
		job.services.Invalidate()
	}
}

// errRemoteLogoTooLarge reports a remote logo whose body or declared pixels exceed the bounds
// above. A logo that fails it is never retried with backoff: another fetch cannot shrink it.
var errRemoteLogoTooLarge = errors.New("远程台标超出大小限制")

// remoteLogoDimensionsOK reports whether a decoded logo of w×h pixels is within the bounds.
func remoteLogoDimensionsOK(w, h int) bool {
	return w > 0 && h > 0 && w <= maxRemoteLogoDimension && h <= maxRemoteLogoDimension &&
		int64(w)*int64(h) <= maxRemoteLogoPixels
}

// remoteLogoBytesPerPixel accounts for PNG transparency chunks that can
// promote grayscale to four channels after DecodeConfig has read the header.
func remoteLogoBytesPerPixel(cm color.Model) int64 {
	switch cm {
	case color.RGBA64Model, color.NRGBA64Model, color.Gray16Model:
		return 8
	default:
		return 4
	}
}

// remoteLogoDecodedFootprintOK bounds the decoded pixel buffer implied by a header. It is the
// bit-depth-aware companion to remoteLogoDimensionsOK: a 431 KB 16-bit 4000×2000 PNG declares only
// 8 Mpx (inside the pixel budget) but decodes to 64 MiB, and every copy made while trimming or
// downscaling multiplies that again across the concurrent fetch workers.
func remoteLogoDecodedFootprintOK(cfg image.Config) bool {
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return false
	}
	return int64(cfg.Width)*int64(cfg.Height)*remoteLogoBytesPerPixel(cfg.ColorModel) <= maxRemoteLogoDecodedBytes
}

// decodeRemoteLogo decodes a downloaded remote logo with hard bounds on its pixels: the header
// is read first, and an image that declares more than maxRemoteLogoDimension on an edge,
// maxRemoteLogoPixels in all, or more than maxRemoteLogoDecodedBytes once its bit depth is taken
// into account is rejected before any pixel buffer is allocated. A 100 KB PNG header claiming
// 20000×20000 pixels therefore cannot make the app reserve gigabytes.
//
// The logo is then reduced to maxRemoteLogoTrimDimension before the transparent-margin trim runs,
// so the trim's cropped copy is at most ~1 MiB instead of a second multi-megapixel buffer.
func decodeRemoteLogo(data []byte) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if !remoteLogoDimensionsOK(cfg.Width, cfg.Height) {
		return nil, errRemoteLogoTooLarge
	}
	if !remoteLogoDecodedFootprintOK(cfg) {
		return nil, errRemoteLogoTooLarge
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if img == nil {
		return nil, errors.New("远程台标解码为空")
	}
	// DecodeConfig and Decode may disagree on the size when frames differ; bound the pixels
	// actually allocated too.
	if b := img.Bounds(); !remoteLogoDimensionsOK(b.Dx(), b.Dy()) {
		return nil, errRemoteLogoTooLarge
	}
	// Downscale before trimming: the trim allocates a cropped full-size copy, so trimming a
	// 4000×2000 canvas first would hold the decoded image and its copy at once across all six
	// workers. Working on a ≤512px copy keeps the trim cheap, and the final 256px display size is
	// reached from there.
	img = downscaleRemoteLogo(img, maxRemoteLogoTrimDimension)
	img = trimTransparentLogoMargins(img)
	return downscaleRemoteLogo(img, maxRemoteLogoDisplayDimension), nil
}

// trimTransparentLogoMargins crops excessive transparent padding around TV station logos
// (many IPTV repo PNGs place a wide horizontal wordmark like CCTV13 inside a square
// transparent canvas). Solid/opaque images and logos with minimal padding are returned
// unchanged; when cropped, a 2px safety margin preserves antialiased edges.
func trimTransparentLogoMargins(src image.Image) image.Image {
	if src == nil {
		return nil
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 8 || h < 8 {
		return src
	}
	const alphaCutoff = 8
	minX, minY := b.Max.X, b.Max.Y
	maxX, maxY := b.Min.X-1, b.Min.Y-1

	switch im := src.(type) {
	case *image.RGBA:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			row := (y - im.Rect.Min.Y) * im.Stride
			for x := b.Min.X; x < b.Max.X; x++ {
				if im.Pix[row+(x-im.Rect.Min.X)*4+3] > alphaCutoff {
					if x < minX {
						minX = x
					}
					if x > maxX {
						maxX = x
					}
					if y < minY {
						minY = y
					}
					if y > maxY {
						maxY = y
					}
				}
			}
		}
	case *image.NRGBA:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			row := (y - im.Rect.Min.Y) * im.Stride
			for x := b.Min.X; x < b.Max.X; x++ {
				if im.Pix[row+(x-im.Rect.Min.X)*4+3] > alphaCutoff {
					if x < minX {
						minX = x
					}
					if x > maxX {
						maxX = x
					}
					if y < minY {
						minY = y
					}
					if y > maxY {
						maxY = y
					}
				}
			}
		}
	default:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				_, _, _, a := src.At(x, y).RGBA()
				if a > alphaCutoff<<8 {
					if x < minX {
						minX = x
					}
					if x > maxX {
						maxX = x
					}
					if y < minY {
						minY = y
					}
					if y > maxY {
						maxY = y
					}
				}
			}
		}
	}

	if maxX < minX || maxY < minY {
		return src
	}
	if maxX-minX+1 < 4 || maxY-minY+1 < 4 {
		return src
	}
	// Preserve a small antialiased safety margin on all four edges.
	const pad = 2
	crop := image.Rect(
		max(b.Min.X, minX-pad),
		max(b.Min.Y, minY-pad),
		min(b.Max.X, maxX+1+pad),
		min(b.Max.Y, maxY+1+pad),
	)
	// Skip copying when transparent padding is negligible (< 10% on both axes).
	if crop.Dx() > w*9/10 && crop.Dy() > h*9/10 {
		return src
	}
	dst := image.NewRGBA(image.Rect(0, 0, crop.Dx(), crop.Dy()))
	draw.Draw(dst, dst.Bounds(), src, crop.Min, draw.Src)
	return dst
}

// downscaleRemoteLogo shrinks src off the UI thread when either edge exceeds maxDim,
// preserving aspect ratio via an area-average box filter into an *image.RGBA so cached
// bitmaps stay small and GPU upload on the UI thread is cheap.
func downscaleRemoteLogo(src image.Image, maxDim int) image.Image {
	if src == nil || maxDim <= 0 {
		return src
	}
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 || (srcW <= maxDim && srcH <= maxDim) {
		return src
	}
	var dstW, dstH int
	if srcW >= srcH {
		dstW = maxDim
		dstH = max(1, (srcH*maxDim+srcW/2)/srcW)
	} else {
		dstH = maxDim
		dstW = max(1, (srcW*maxDim+srcH/2)/srcH)
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	switch s := src.(type) {
	case *image.RGBA:
		for dy := range dstH {
			sy0 := b.Min.Y + dy*srcH/dstH
			sy1 := max(sy0+1, b.Min.Y+(dy+1)*srcH/dstH)
			dstRow := dy * dst.Stride
			for dx := range dstW {
				sx0 := b.Min.X + dx*srcW/dstW
				sx1 := max(sx0+1, b.Min.X+(dx+1)*srcW/dstW)
				var sr, sg, sb, sa uint64
				for sy := sy0; sy < sy1; sy++ {
					rowOff := (sy - s.Rect.Min.Y) * s.Stride
					for sx := sx0; sx < sx1; sx++ {
						off := rowOff + (sx-s.Rect.Min.X)*4
						sr += uint64(s.Pix[off+0])
						sg += uint64(s.Pix[off+1])
						sb += uint64(s.Pix[off+2])
						sa += uint64(s.Pix[off+3])
					}
				}
				count := uint64((sx1 - sx0) * (sy1 - sy0))
				half := count / 2
				off := dstRow + dx*4
				dst.Pix[off+0] = uint8((sr + half) / count)
				dst.Pix[off+1] = uint8((sg + half) / count)
				dst.Pix[off+2] = uint8((sb + half) / count)
				dst.Pix[off+3] = uint8((sa + half) / count)
			}
		}
		return dst
	case *image.NRGBA:
		pix := s.Pix
		minX, minY, stride := s.Rect.Min.X, s.Rect.Min.Y, s.Stride
		for dy := range dstH {
			sy0 := b.Min.Y + dy*srcH/dstH
			sy1 := max(sy0+1, b.Min.Y+(dy+1)*srcH/dstH)
			dstRow := dy * dst.Stride
			for dx := range dstW {
				sx0 := b.Min.X + dx*srcW/dstW
				sx1 := max(sx0+1, b.Min.X+(dx+1)*srcW/dstW)
				var sr, sg, sb, sa uint64
				xOff0 := (sx0 - minX) * 4
				xOff1 := (sx1 - minX) * 4
				for sy := sy0; sy < sy1; sy++ {
					row := pix[(sy-minY)*stride:]
					for off := xOff0; off < xOff1; off += 4 {
						p := row[off : off+4 : off+4]
						ca := uint32(p[3])
						if ca == 0 {
							continue
						}
						if ca == 0xff {
							sr += uint64(p[0]) * 0x101
							sg += uint64(p[1]) * 0x101
							sb += uint64(p[2]) * 0x101
							sa += 0xffff
						} else {
							caScale := ca * 0x101
							sr += uint64((uint32(p[0]) * caScale) / 0xff)
							sg += uint64((uint32(p[1]) * caScale) / 0xff)
							sb += uint64((uint32(p[2]) * caScale) / 0xff)
							sa += uint64(caScale)
						}
					}
				}
				count := uint64((sx1 - sx0) * (sy1 - sy0))
				half := count / 2
				off := dstRow + dx*4
				dst.Pix[off+0] = uint8(((sr + half) / count) >> 8)
				dst.Pix[off+1] = uint8(((sg + half) / count) >> 8)
				dst.Pix[off+2] = uint8(((sb + half) / count) >> 8)
				dst.Pix[off+3] = uint8(((sa + half) / count) >> 8)
			}
		}
		return dst
	case *image.YCbCr:
		yPix, cbPix, crPix := s.Y, s.Cb, s.Cr
		minX, minY := s.Rect.Min.X, s.Rect.Min.Y
		yStride, cStride := s.YStride, s.CStride
		ratio := s.SubsampleRatio
		if ratio == image.YCbCrSubsampleRatio420 && minX >= 0 && minY >= 0 {
			minX2, minY2 := minX>>1, minY>>1
			for dy := range dstH {
				sy0 := b.Min.Y + dy*srcH/dstH
				sy1 := max(sy0+1, b.Min.Y+(dy+1)*srcH/dstH)
				dstRow := dy * dst.Stride
				for dx := range dstW {
					sx0 := b.Min.X + dx*srcW/dstW
					sx1 := max(sx0+1, b.Min.X+(dx+1)*srcW/dstW)
					var sr, sg, sb uint64
					for sy := sy0; sy < sy1; sy++ {
						yRow := yPix[(sy-minY)*yStride:]
						cRowOff := (sy>>1 - minY2) * cStride
						cbRow := cbPix[cRowOff:]
						crRow := crPix[cRowOff:]
						sx := sx0
						for sx < sx1 {
							ci := sx>>1 - minX2
							cb1 := int32(cbRow[ci]) - 128
							cr1 := int32(crRow[ci]) - 128
							rC := 91881 * cr1
							gC := -22554*cb1 - 46802*cr1
							bC := 116130 * cb1
							// Process 1 or 2 horizontally adjacent pixels sharing this chroma sample.
							endPair := min(sx1, (sx|1)+1)
							for ; sx < endPair; sx++ {
								yy1 := int32(yRow[sx-minX]) * 0x10101
								r := yy1 + rC
								if uint32(r)&0xff000000 == 0 {
									r >>= 8
								} else {
									r = ^(r >> 31) & 0xffff
								}
								g := yy1 + gC
								if uint32(g)&0xff000000 == 0 {
									g >>= 8
								} else {
									g = ^(g >> 31) & 0xffff
								}
								bVal := yy1 + bC
								if uint32(bVal)&0xff000000 == 0 {
									bVal >>= 8
								} else {
									bVal = ^(bVal >> 31) & 0xffff
								}
								sr += uint64(uint32(r))
								sg += uint64(uint32(g))
								sb += uint64(uint32(bVal))
							}
						}
					}
					count := uint64((sx1 - sx0) * (sy1 - sy0))
					half := count / 2
					off := dstRow + dx*4
					dst.Pix[off+0] = uint8(((sr + half) / count) >> 8)
					dst.Pix[off+1] = uint8(((sg + half) / count) >> 8)
					dst.Pix[off+2] = uint8(((sb + half) / count) >> 8)
					dst.Pix[off+3] = 0xff
				}
			}
			return dst
		}
		for dy := range dstH {
			sy0 := b.Min.Y + dy*srcH/dstH
			sy1 := max(sy0+1, b.Min.Y+(dy+1)*srcH/dstH)
			dstRow := dy * dst.Stride
			for dx := range dstW {
				sx0 := b.Min.X + dx*srcW/dstW
				sx1 := max(sx0+1, b.Min.X+(dx+1)*srcW/dstW)
				var sr, sg, sb uint64
				for sy := sy0; sy < sy1; sy++ {
					yRow := (sy - minY) * yStride
					var cRow int
					switch ratio {
					case image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio440, image.YCbCrSubsampleRatio410:
						cRow = (sy/2 - minY/2) * cStride
					default:
						cRow = (sy - minY) * cStride
					}
					for sx := sx0; sx < sx1; sx++ {
						var ci int
						switch ratio {
						case image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio422:
							ci = cRow + (sx/2 - minX/2)
						case image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410:
							ci = cRow + (sx/4 - minX/4)
						default:
							ci = cRow + (sx - minX)
						}
						yy1 := int32(yPix[yRow+(sx-minX)]) * 0x10101
						cb1 := int32(cbPix[ci]) - 128
						cr1 := int32(crPix[ci]) - 128
						r := yy1 + 91881*cr1
						if uint32(r)&0xff000000 == 0 {
							r >>= 8
						} else {
							r = ^(r >> 31) & 0xffff
						}
						g := yy1 - 22554*cb1 - 46802*cr1
						if uint32(g)&0xff000000 == 0 {
							g >>= 8
						} else {
							g = ^(g >> 31) & 0xffff
						}
						bVal := yy1 + 116130*cb1
						if uint32(bVal)&0xff000000 == 0 {
							bVal >>= 8
						} else {
							bVal = ^(bVal >> 31) & 0xffff
						}
						sr += uint64(uint32(r))
						sg += uint64(uint32(g))
						sb += uint64(uint32(bVal))
					}
				}
				count := uint64((sx1 - sx0) * (sy1 - sy0))
				half := count / 2
				off := dstRow + dx*4
				dst.Pix[off+0] = uint8(((sr + half) / count) >> 8)
				dst.Pix[off+1] = uint8(((sg + half) / count) >> 8)
				dst.Pix[off+2] = uint8(((sb + half) / count) >> 8)
				dst.Pix[off+3] = 0xff
			}
		}
		return dst
	case *image.Paletted:
		if len(s.Palette) > 0 {
			var pal [256][4]uint32
			for i, c := range s.Palette {
				if i >= len(pal) {
					break
				}
				if c != nil {
					cr, cg, cb, ca := c.RGBA()
					pal[i] = [4]uint32{cr, cg, cb, ca}
				}
			}
			pix := s.Pix
			minX, minY, stride := s.Rect.Min.X, s.Rect.Min.Y, s.Stride
			for dy := range dstH {
				sy0 := b.Min.Y + dy*srcH/dstH
				sy1 := max(sy0+1, b.Min.Y+(dy+1)*srcH/dstH)
				dstRow := dy * dst.Stride
				for dx := range dstW {
					sx0 := b.Min.X + dx*srcW/dstW
					sx1 := max(sx0+1, b.Min.X+(dx+1)*srcW/dstW)
					var sr, sg, sb, sa uint64
					for sy := sy0; sy < sy1; sy++ {
						rowOff := (sy - minY) * stride
						for sx := sx0; sx < sx1; sx++ {
							c := pal[pix[rowOff+(sx-minX)]]
							sr += uint64(c[0])
							sg += uint64(c[1])
							sb += uint64(c[2])
							sa += uint64(c[3])
						}
					}
					count := uint64((sx1 - sx0) * (sy1 - sy0))
					half := count / 2
					off := dstRow + dx*4
					dst.Pix[off+0] = uint8(((sr + half) / count) >> 8)
					dst.Pix[off+1] = uint8(((sg + half) / count) >> 8)
					dst.Pix[off+2] = uint8(((sb + half) / count) >> 8)
					dst.Pix[off+3] = uint8(((sa + half) / count) >> 8)
				}
			}
			return dst
		}
	}
	for dy := range dstH {
		sy0 := b.Min.Y + dy*srcH/dstH
		sy1 := max(sy0+1, b.Min.Y+(dy+1)*srcH/dstH)
		dstRow := dy * dst.Stride
		for dx := range dstW {
			sx0 := b.Min.X + dx*srcW/dstW
			sx1 := max(sx0+1, b.Min.X+(dx+1)*srcW/dstW)
			var sr, sg, sb, sa uint64
			for sy := sy0; sy < sy1; sy++ {
				for sx := sx0; sx < sx1; sx++ {
					cr, cg, cb, ca := src.At(sx, sy).RGBA()
					sr += uint64(cr)
					sg += uint64(cg)
					sb += uint64(cb)
					sa += uint64(ca)
				}
			}
			count := uint64((sx1 - sx0) * (sy1 - sy0))
			half := count / 2
			off := dstRow + dx*4
			dst.Pix[off+0] = uint8(((sr + half) / count) >> 8)
			dst.Pix[off+1] = uint8(((sg + half) / count) >> 8)
			dst.Pix[off+2] = uint8(((sb + half) / count) >> 8)
			dst.Pix[off+3] = uint8(((sa + half) / count) >> 8)
		}
	}
	return dst
}

// readRemoteLogoBody reads a response body up to maxRemoteLogoBytes, so a stream that never
// ends cannot exhaust memory.
func readRemoteLogoBody(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxRemoteLogoBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxRemoteLogoBytes {
		return nil, errRemoteLogoTooLarge
	}
	return data, nil
}

// decodeRemoteLogoResponse reads and bounds the logo of an HTTP response.
func decodeRemoteLogoResponse(resp *http.Response) (image.Image, error) {
	data, err := readRemoteLogoBody(resp.Body)
	if err != nil {
		return nil, err
	}
	return decodeRemoteLogo(data)
}

// remoteLogoBitmapBytes approximates the decoded pixel memory held by a cached logo bitmap
// (RGBA, 4 bytes per pixel).
func remoteLogoBitmapBytes(bm *ui.Bitmap) int64 {
	if bm == nil {
		return 0
	}
	w, h := bm.Size()
	if w <= 0 || h <= 0 {
		return 0
	}
	return int64(w) * int64(h) * 4
}

type remoteLogoLRUEntry struct {
	key         string
	bytes       int64
	nativeState *remoteLogoNativeProxyState
}

// remoteLogoLRU tracks recency and incremental RGBA byte footprint of a.remoteLogoBitmaps in
// O(1) per hit, insert, and eviction. All methods are called with a.remoteLogoMu held.
type remoteLogoLRU struct {
	epoch uint64
	bytes int64
	order *list.List // front = MRU, back = LRU; values are remoteLogoLRUEntry
	index map[string]*list.Element
}

func (l *remoteLogoLRU) reset(epoch uint64) {
	l.epoch = epoch
	l.bytes = 0
	l.order = list.New()
	l.index = make(map[string]*list.Element)
}

// syncEpoch reconciles l with external clears (such as Settings' Clear Logo Cache or memory
// pressure trims that bump a.remoteLogoEpoch and clear the maps) or test pre-population.
func (l *remoteLogoLRU) syncEpoch(epoch uint64, bitmaps map[string]*ui.Bitmap, lastUsed map[string]uint64) {
	if l.epoch != epoch || (len(bitmaps) == 0 && (l.bytes != 0 || len(l.index) > 0)) {
		l.reset(epoch)
	}
	if len(l.index) == 0 && len(bitmaps) > 0 {
		l.reset(epoch)
		type seeded struct {
			key  string
			used uint64
			size int64
		}
		items := make([]seeded, 0, len(bitmaps))
		for key, bm := range bitmaps {
			items = append(items, seeded{
				key:  key,
				used: lastUsed[key],
				size: remoteLogoBitmapBytes(bm),
			})
		}
		slices.SortFunc(items, func(a, b seeded) int {
			if a.used < b.used {
				return -1
			}
			if a.used > b.used {
				return 1
			}
			return strings.Compare(a.key, b.key)
		})
		for _, it := range items {
			l.index[it.key] = l.order.PushFront(remoteLogoLRUEntry{key: it.key, bytes: it.size})
			l.bytes += it.size
		}
	}
}

func (l *remoteLogoLRU) touch(key string) {
	if l.index == nil {
		return
	}
	if el, ok := l.index[key]; ok {
		l.order.MoveToFront(el)
	}
}

func (l *remoteLogoLRU) remove(key string) {
	if l.index == nil {
		return
	}
	if el, ok := l.index[key]; ok {
		ent := el.Value.(remoteLogoLRUEntry)
		l.bytes -= ent.bytes
		if l.bytes < 0 {
			l.bytes = 0
		}
		l.order.Remove(el)
		delete(l.index, key)
	}
}

func (l *remoteLogoLRU) put(key string, size int64) {
	if l.order == nil {
		l.order = list.New()
	}
	if l.index == nil {
		l.index = make(map[string]*list.Element)
	}
	if el, ok := l.index[key]; ok {
		ent := el.Value.(remoteLogoLRUEntry)
		l.bytes -= ent.bytes
		ent.bytes = size
		el.Value = ent
		l.bytes += size
		if l.bytes < 0 {
			l.bytes = 0
		}
		l.order.MoveToFront(el)
		return
	}
	l.index[key] = l.order.PushFront(remoteLogoLRUEntry{key: key, bytes: size})
	l.bytes += size
}

func (l *remoteLogoLRU) evictForIncoming(bitmaps map[string]*ui.Bitmap, lastUsed map[string]uint64, incoming, budget int64) {
	if l.order == nil {
		l.order = list.New()
	}
	for len(bitmaps) > 0 && (len(bitmaps) >= maxRemoteLogoCache || l.bytes+incoming > budget) {
		el := l.order.Back()
		if el == nil {
			// Fallback if bitmaps holds entries the LRU never tracked.
			for key, evicted := range bitmaps {
				l.bytes -= remoteLogoBitmapBytes(evicted)
				if l.bytes < 0 {
					l.bytes = 0
				}
				delete(bitmaps, key)
				delete(lastUsed, key)
				deleteLogoAdaptedBitmap(evicted)
				break
			}
			continue
		}
		ent := el.Value.(remoteLogoLRUEntry)
		l.order.Remove(el)
		delete(l.index, ent.key)
		l.bytes -= ent.bytes
		if l.bytes < 0 {
			l.bytes = 0
		}
		if evicted, exists := bitmaps[ent.key]; exists {
			delete(bitmaps, ent.key)
			delete(lastUsed, ent.key)
			deleteLogoAdaptedBitmap(evicted)
		}
	}
}

// storeRemoteLogoLocked inserts bm under cacheKey while remoteLogoMu is held, dropping the
// least recently used logos in O(1) per eviction until both the entry count and the approximate
// RGBA footprint fit the cache budget.
func (a *app) storeRemoteLogoLocked(cacheKey string, bm *ui.Bitmap) {
	if a.remoteLogoBitmaps == nil {
		a.remoteLogoBitmaps = make(map[string]*ui.Bitmap)
	}
	if a.remoteLogoLastUsed == nil {
		a.remoteLogoLastUsed = make(map[string]uint64)
	}
	extra := a.pagesExtra()
	extra.remoteLogoLRU.syncEpoch(a.remoteLogoEpoch, a.remoteLogoBitmaps, a.remoteLogoLastUsed)
	if prev := a.remoteLogoBitmaps[cacheKey]; prev != nil && prev != bm {
		deleteLogoAdaptedBitmap(prev)
	}
	if _, existed := a.remoteLogoBitmaps[cacheKey]; existed {
		extra.remoteLogoLRU.remove(cacheKey)
		delete(a.remoteLogoBitmaps, cacheKey)
		delete(a.remoteLogoLastUsed, cacheKey)
	}
	incoming := remoteLogoBitmapBytes(bm)
	extra.remoteLogoLRU.evictForIncoming(a.remoteLogoBitmaps, a.remoteLogoLastUsed, incoming, maxRemoteLogoCacheBytes)
	a.remoteLogoBitmaps[cacheKey] = bm
	a.remoteLogoAccessSeq++
	a.remoteLogoLastUsed[cacheKey] = a.remoteLogoAccessSeq
	extra.remoteLogoLRU.put(cacheKey, incoming)
}

const (
	remoteLogoNativeScope    = "sys:native"
	remoteLogoSystemProxyTTL = 30 * time.Second
)

// A native bitmap is valid for the routes observed on its actual request and
// redirects. The worker publishes this immutable state under remoteLogoMu.
type remoteLogoNativeProxyState struct {
	routes  map[string][sha256.Size]byte
	expires time.Time
}

var (
	remoteLogoNativeProxyResolver = source.SystemProxyDynamic
	remoteLogoSysProxyScopeCalls  atomic.Int64
)

type remoteLogoPassKey struct {
	cfgID         string
	cfgRev        int64
	memRev        uint64
	netSig        string
	originTier    logoHostTier
	chProxyID     string
	chHTTPProxy   string
	chSOCKS5Proxy string
	chDisableSys  string
	chMergeSrcID  string
	logoURL       string
}

type remoteLogoPassEntry struct {
	cacheKey string
	ok       bool
}

type remoteLogoPassCache struct {
	active      bool
	netSig      string
	sysScope    string
	sysScopeSet bool
	keys        map[remoteLogoPassKey]remoteLogoPassEntry
}

func (a *app) beginRemoteLogoRenderPass() func() {
	if a == nil {
		return func() {}
	}
	extra := a.pagesExtra()
	pass := &extra.remoteLogoPass
	if pass.active {
		return func() {}
	}
	pass.active = true
	pass.netSig = extra.probeNetSig
	pass.sysScope = ""
	pass.sysScopeSet = false
	clear(pass.keys)
	return func() {
		pass.active = false
		pass.sysScope = ""
		pass.sysScopeSet = false
		clear(pass.keys)
	}
}

func (a *app) remoteLogoSysProxyScopeForPass() string {
	if a != nil {
		pass := &a.pagesExtra().remoteLogoPass
		if pass.active {
			if !pass.sysScopeSet {
				pass.sysScope = remoteLogoSysProxyScope()
				pass.sysScopeSet = true
			}
			return pass.sysScope
		}
	}
	return remoteLogoSysProxyScope()
}

// remoteLogoSysProxyScope is safe during paint. Include the full environment
// policy because a redirect can use a different proxy from the starting URL.
func remoteLogoSysProxyScope() string {
	remoteLogoSysProxyScopeCalls.Add(1)
	var policy []byte
	for _, name := range [...]string{
		"HTTP_PROXY", "http_proxy", "Http_Proxy",
		"HTTPS_PROXY", "https_proxy", "Https_Proxy",
		"ALL_PROXY", "all_proxy", "All_Proxy",
		"NO_PROXY", "no_proxy", "No_Proxy", "No_proxy", "no_Proxy",
	} {
		if value := os.Getenv(name); value != "" && (!strings.EqualFold(name, "NO_PROXY") || strings.TrimSpace(value) != "") {
			policy = append(policy, name...)
			policy = append(policy, '=')
			policy = append(policy, value...)
			policy = append(policy, 0)
		}
	}
	if len(policy) == 0 {
		return remoteLogoNativeScope
	}
	return "sys:env:" + fmt.Sprintf("%x", sha256.Sum256(policy))
}

type remoteLogoProxyRoutes struct {
	scope    string
	resolve  func(*http.Request) (*url.URL, error)
	observed map[string][sha256.Size]byte
}

func (r *remoteLogoProxyRoutes) proxy(req *http.Request) (*url.URL, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if remoteLogoSysProxyScope() != r.scope {
		return nil, errors.New("system proxy policy changed during logo request")
	}
	selected, err := r.resolve(req)
	if err != nil {
		return nil, err
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if remoteLogoSysProxyScope() != r.scope {
		return nil, errors.New("system proxy policy changed during logo request")
	}
	if r.observed != nil {
		var decision string
		if selected != nil {
			decision = selected.String()
		}
		key := sha256.Sum256([]byte(decision))
		raw := req.URL.String()
		if previous, seen := r.observed[raw]; seen && previous != key {
			return nil, errors.New("system proxy route changed during logo request")
		}
		r.observed[raw] = key
	}
	return selected, nil
}

func (r *remoteLogoProxyRoutes) matches(ctx context.Context, state *remoteLogoNativeProxyState) bool {
	for raw, expected := range state.routes {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
		if err != nil {
			return false
		}
		if _, err := r.proxy(req); err != nil || r.observed[raw] != expected {
			return false
		}
	}
	return true
}

func (job remoteLogoFetchJob) prepareClient(routes *remoteLogoProxyRoutes) (*http.Client, func()) {
	client := job.client
	if routes == nil {
		return remoteLogoGuardedClient(client, job.originTier)
	}
	if client.Transport == nil {
		withTransport := *client
		withTransport.Transport = http.DefaultTransport
		client = &withTransport
	}
	client, cleanup := source.CloneClientWithProxy(client, routes.proxy)
	guarded, guardedCleanup := remoteLogoGuardedClient(client, job.originTier)
	return guarded, func() {
		guardedCleanup()
		cleanup()
	}
}

// remoteLogoCacheKey scopes one remote logo cache entry by its effective route, so changing the
// proxy never serves a logo fetched through another route. It runs on the UI render thread, so the
// system-proxy branch must stay resolution-free (see remoteLogoSysProxyScope); the returned bool is
// false when the channel's proxy configuration is malformed and the fetch must be refused.
func (a *app) remoteLogoCacheKey(cfg *model.Config, ch model.Channel, logoURL string, originTier logoHostTier) (string, bool) {
	var pass *remoteLogoPassCache
	var pKey remoteLogoPassKey
	if a != nil {
		if p := &a.pagesExtra().remoteLogoPass; p.active {
			pass = p
			var cfgID string
			var cfgRev int64
			var memRev uint64
			if cfg != nil {
				cfgID, cfgRev, memRev = cfg.ID, cfg.Rev, a.configRevs[cfg.ID]
			}
			pKey = remoteLogoPassKey{
				cfgID:         cfgID,
				cfgRev:        cfgRev,
				memRev:        memRev,
				netSig:        pass.netSig,
				originTier:    originTier,
				chProxyID:     ch[model.KeySourceProxyID],
				chHTTPProxy:   ch[model.KeyHTTPProxy],
				chSOCKS5Proxy: ch[model.KeySOCKS5Proxy],
				chDisableSys:  ch[model.KeySourceDirectProxy],
				chMergeSrcID:  ch[model.KeyMergeSourceID],
				logoURL:       logoURL,
			}
			if cached, hit := pass.keys[pKey]; hit {
				return cached.cacheKey, cached.ok
			}
		}
	}
	proxySig, proxyErr := a.resolveProxyURLForChannel(cfg, ch)
	if proxyErr != nil {
		if pass != nil {
			if pass.keys == nil {
				pass.keys = make(map[remoteLogoPassKey]remoteLogoPassEntry, 64)
			}
			if len(pass.keys) < 512 {
				pass.keys[pKey] = remoteLogoPassEntry{ok: false}
			}
		}
		return "", false
	}
	if a.disableSystemProxyForChannel(cfg, ch) {
		proxySig += "|nosys"
	} else if proxySig == "" {
		proxySig = a.remoteLogoSysProxyScopeForPass()
	}
	// Origins with different redirect permissions cannot share bitmaps.
	switch originTier {
	case logoHostPublic:
		proxySig += "|public"
	case logoHostPrivate:
		proxySig += "|private"
	}
	key := proxySig + "|" + logoURL
	if pass != nil {
		if pass.keys == nil {
			pass.keys = make(map[remoteLogoPassKey]remoteLogoPassEntry, 64)
		}
		if len(pass.keys) < 512 {
			pass.keys[pKey] = remoteLogoPassEntry{cacheKey: key, ok: true}
		}
	}
	return key, true
}

func (a *app) getRemoteLogoBitmapWithContext(c *ui.Context, cfg *model.Config, ch model.Channel, logoURL string) *ui.Bitmap {
	logoURL = strings.TrimSpace(logoURL)
	reqCtx := a.baseContext()
	if logoURL == "" || reqCtx.Err() != nil {
		return nil
	}
	// An untrusted public playlist must not be able to make the app send a blind GET to this
	// device (127.0.0.1), the local LAN or a cloud metadata service just because one of its
	// channels carries such a tvg-logo. Refuse before any cache or network work.
	originTier := a.logoOriginTierForChannel(cfg, ch)
	if !logoFetchTargetAllowed(logoURL, originTier) {
		return nil
	}
	cacheKey, ok := a.remoteLogoCacheKey(cfg, ch, logoURL, originTier)
	if !ok {
		return nil
	}
	systemScope, _, _ := strings.Cut(cacheKey, "|")
	if !strings.HasPrefix(systemScope, "sys:") {
		systemScope = ""
	}
	a.remoteLogoMu.Lock()
	defer a.remoteLogoMu.Unlock()
	if a.remoteLogoBitmaps == nil {
		a.remoteLogoBitmaps = make(map[string]*ui.Bitmap)
		a.remoteLogoLastUsed = make(map[string]uint64)
	}
	var nativeState *remoteLogoNativeProxyState
	if bm, ok := a.remoteLogoBitmaps[cacheKey]; ok {
		lru := &a.pagesExtra().remoteLogoLRU
		lru.syncEpoch(a.remoteLogoEpoch, a.remoteLogoBitmaps, a.remoteLogoLastUsed)
		if entry := lru.index[cacheKey]; entry != nil {
			nativeState = entry.Value.(remoteLogoLRUEntry).nativeState
		}
		if systemScope != remoteLogoNativeScope || (nativeState != nil && time.Now().Before(nativeState.expires)) {
			a.remoteLogoAccessSeq++
			a.remoteLogoLastUsed[cacheKey] = a.remoteLogoAccessSeq
			lru.touch(cacheKey)
			return bm
		}
	}
	if a.remoteLogoInFlight == nil {
		a.remoteLogoInFlight = make(map[string]bool)
	}
	hasDispatcher := a.hasDispatcher()
	if a.remoteLogoInFlight[cacheKey] || time.Now().Before(a.remoteLogoRetryAfter[cacheKey]) ||
		(!hasDispatcher && (c == nil || !a.enableAutoProbes)) {
		return nil
	}
	if !a.needsCustomLogoClient(cfg, ch) {
		a.syncManagedHTTPClient()
	}
	client, err := a.httpClientForChannel(cfg, ch)
	if err != nil || client == nil {
		return nil
	}
	logoEpoch := a.remoteLogoEpoch
	var services ui.Services
	if !hasDispatcher && c != nil {
		services = c.Services()
	}
	job := remoteLogoFetchJob{
		app:           a,
		client:        client,
		originTier:    originTier,
		logoURL:       logoURL,
		cacheKey:      cacheKey,
		logoEpoch:     logoEpoch,
		reqCtx:        reqCtx,
		hasDispatcher: hasDispatcher,
		services:      services,
		systemScope:   systemScope,
		resolveProxy:  remoteLogoNativeProxyResolver,
		nativeState:   nativeState,
	}
	if !defaultRemoteLogoPool.enqueue(job) {
		return nil
	}
	a.remoteLogoInFlight[cacheKey] = true
	return nil
}

// recordRemoteLogoFailure updates retry state while remoteLogoMu is held.
func (a *app) recordRemoteLogoFailure(cacheKey string, transient bool) {
	delay := 60 * time.Second
	if transient {
		if a.remoteLogoFailCount == nil {
			a.remoteLogoFailCount = make(map[string]int)
		}
		if len(a.remoteLogoFailCount) >= 256 && a.remoteLogoFailCount[cacheKey] == 0 {
			for key := range a.remoteLogoFailCount {
				delete(a.remoteLogoFailCount, key)
				break
			}
		}
		a.remoteLogoFailCount[cacheKey]++
		failures := a.remoteLogoFailCount[cacheKey]
		if failures == 1 {
			delete(a.remoteLogoRetryAfter, cacheKey)
			return
		}
		backoff := [...]time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, 60 * time.Second}
		delay = backoff[min(failures-2, len(backoff)-1)]
	} else {
		delete(a.remoteLogoFailCount, cacheKey)
	}
	if a.remoteLogoRetryAfter == nil {
		a.remoteLogoRetryAfter = make(map[string]time.Time)
	}
	if len(a.remoteLogoRetryAfter) >= 256 && a.remoteLogoRetryAfter[cacheKey].IsZero() {
		for key := range a.remoteLogoRetryAfter {
			delete(a.remoteLogoRetryAfter, key)
			break
		}
	}
	a.remoteLogoRetryAfter[cacheKey] = time.Now().Add(delay)
}

const (
	// maxConcurrentLogoDecodes caps background built-in logo decodes/badge generations so a
	// fast scroll through a large channel list cannot spike CPU or memory.
	maxConcurrentLogoDecodes = 4
	// maxPendingLogoDecodes bounds the queue waiting for a decode worker; excess misses retry
	// on a later repaint instead of growing the queue.
	maxPendingLogoDecodes = 512
)

// logoDecodeJob resolves one channel's built-in logo (or an explicitly imported
// local custom logo) away from the UI thread, publishing the decoded image for
// getLogoBitmap / getCustomLocalLogoBitmap to upload.
type logoDecodeJob struct {
	app        *app
	resolver   *preview.LogoResolver
	cacheKey   string
	chName     string
	localPath  string
	lightTheme bool
	epoch      uint64
	notify     bool
}

type logoDecodePool struct {
	mu     sync.Mutex
	active int
	queue  []logoDecodeJob
}

var defaultLogoDecodePool logoDecodePool

func (p *logoDecodePool) enqueue(job logoDecodeJob) bool {
	p.mu.Lock()
	if p.active < maxConcurrentLogoDecodes {
		p.active++
		p.mu.Unlock()
		go p.runWorker(job)
		return true
	}
	if len(p.queue) >= maxPendingLogoDecodes {
		p.mu.Unlock()
		return false
	}
	p.queue = append(p.queue, job)
	p.mu.Unlock()
	return true
}

func (p *logoDecodePool) runWorker(first logoDecodeJob) {
	job := first
	for {
		executeLogoDecode(job)
		p.mu.Lock()
		if len(p.queue) == 0 {
			p.active--
			p.mu.Unlock()
			return
		}
		job = p.queue[0]
		p.queue[0] = logoDecodeJob{}
		p.queue = p.queue[1:]
		if len(p.queue) == 0 {
			p.queue = nil
		}
		p.mu.Unlock()
	}
}

// executeLogoDecode resolves one on-disk logo on a worker (APTV Ch. 13.5).
// ResolveImage indexes the logo directories on first use (on this worker, never
// the UI thread) and returns only real station/custom PNGs without fabricating
// synthetic placeholder badges. When job.localPath is set, it decodes that
// validated custom logo file directly without consulting the built-in resolver.
func executeLogoDecode(job logoDecodeJob) {
	a := job.app
	if a == nil || a.isShuttingDown() {
		return
	}
	if job.localPath == "" && job.resolver == nil {
		return
	}
	extra := a.pagesExtra()
	extra.logoDecodeMu.Lock()
	stale := extra.logoDecodeEpoch != job.epoch
	extra.logoDecodeMu.Unlock()
	if stale {
		return
	}
	var img image.Image
	if job.localPath != "" {
		// Lstat refuses symlinks so an attacker cannot plant a symlink inside customLogosDir
		// pointing outside it.
		if fi, err := os.Lstat(job.localPath); err == nil && fi.Mode().IsRegular() {
			img, _ = preview.DecodeLogoAtPath(job.localPath)
		}
	} else {
		img, _ = job.resolver.ResolveImage(job.chName, job.lightTheme)
	}
	var res decodedLogoResult
	if img != nil {
		img = trimTransparentLogoMargins(img)
		img = downscaleRemoteLogo(img, maxRemoteLogoDisplayDimension)
		res.img = img
		res.lightAdapted, res.darkAdapted = adaptExposedTransparentLogoInks(img)
	}
	extra.finishLogoDecode(job.cacheKey, job.epoch, res)
	if !job.notify || a.isShuttingDown() {
		return
	}
	// Repaint both main and player windows so getLogoBitmap promotes the decoded image.
	a.dispatchTo(winScopeMain|winScopePlayer, func() {})
}

// validateCustomLocalLogoPath validates that raw is an absolute PNG path directly inside
// customLogosDir (without any filesystem I/O on the UI thread) so untrusted playlists
// cannot trick the app into reading arbitrary local files.
func validateCustomLocalLogoPath(raw string) (string, bool) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", false
	}
	lower := strings.ToLower(p)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return "", false
	}
	if !filepath.IsAbs(p) {
		return "", false
	}
	dir, err := customLogosDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		return "", false
	}
	cleanDir := filepath.Clean(dir)
	cleanPath := filepath.Clean(p)
	rel, err := filepath.Rel(cleanDir, cleanPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", false
	}
	if strings.ContainsAny(rel, `/\`) {
		return "", false
	}
	if !strings.HasSuffix(strings.ToLower(rel), ".png") {
		return "", false
	}
	return cleanPath, true
}

// getCustomLocalLogoBitmap serves an explicitly imported local custom logo PNG under
// customLogosDir via the async logo decode pool. It intentionally bypasses
// useBuiltinLogo and per-config HideBuiltinLogo so user-imported channel logos stay
// visible even when built-in logos are turned off.
func (a *app) getCustomLocalLogoBitmap(rawPath string) *ui.Bitmap {
	cleanPath, ok := validateCustomLocalLogoPath(rawPath)
	if !ok {
		return nil
	}
	cacheKey := "local:" + cleanPath
	if a.logoBitmaps == nil {
		a.logoBitmaps = make(map[string]*ui.Bitmap)
	}
	extra := a.pagesExtra()
	if bm, exists := a.logoBitmaps[cacheKey]; exists {
		extra.logoLRU.touch(cacheKey)
		return bm
	}
	if res, ok := extra.takeLogoDecoded(cacheKey); ok && res.img != nil {
		return a.storeLogoBitmapWithAdapted(cacheKey, res.img, res.lightAdapted, res.darkAdapted)
	}
	if extra.logoDecodeMissedAt(cacheKey) {
		extra.logoLRU.evictWith(a.logoBitmaps, 256, deleteLogoAdaptedBitmap)
		a.logoBitmaps[cacheKey] = nil
		extra.logoLRU.touch(cacheKey)
		return nil
	}
	if a.isShuttingDown() {
		return nil
	}
	extra.logoDecodeMu.Lock()
	epoch := extra.logoDecodeEpoch
	extra.logoDecodeMu.Unlock()
	if extra.beginLogoDecode(cacheKey, epoch) {
		if !defaultLogoDecodePool.enqueue(logoDecodeJob{
			app:       a,
			cacheKey:  cacheKey,
			localPath: cleanPath,
			epoch:     epoch,
			notify:    a.hasDispatcher(),
		}) {
			extra.logoDecodeMu.Lock()
			if extra.logoDecodeEpoch == epoch {
				delete(extra.logoDecodePending, cacheKey)
			}
			extra.logoDecodeMu.Unlock()
		}
	}
	return nil
}

// resolveChannelLogoBitmap resolves a channel's logo in APTV priority order:
// 1) remote tvg-logo URL (if http/https),
// 2) explicitly imported local custom PNG under customLogosDir (always honored even when built-in logos are disabled),
// 3) real on-disk built-in or custom PNG (respecting useBuiltinLogo and per-config HideBuiltinLogo).
// Returns nil when the channel has no real logo asset.
func (a *app) resolveChannelLogoBitmap(c *ui.Context, cfg *model.Config, ch model.Channel, chName string, lightTheme bool) *ui.Bitmap {
	if ch != nil {
		if logoVal := strings.TrimSpace(ch[model.KeyTvgLogo]); logoVal != "" {
			scheme, _, hasScheme := strings.Cut(logoVal, "://")
			if hasScheme && (strings.EqualFold(scheme, "http") || strings.ToLower(scheme) == "https") {
				if a.isLiveUI() {
					if bm := a.getRemoteLogoBitmapWithContext(c, cfg, ch, logoVal); bm != nil {
						return bm
					}
				}
			} else if bm := a.getCustomLocalLogoBitmap(logoVal); bm != nil {
				return bm
			}
		}
	}
	return a.getLogoBitmapForConfig(cfg, chName, lightTheme)
}

func (a *app) getLogoBitmapForConfig(cfg *model.Config, chName string, lightTheme bool) *ui.Bitmap {
	if cfg != nil && cfg.HideBuiltinLogo() {
		return nil
	}
	return a.getLogoBitmap(chName, lightTheme)
}

// getLogoBitmap serves a channel's built-in logo without ever reading the filesystem on the UI
// thread (APTV Ch. 13.5, Perf #7): the per-name bitmap cache first, then the resolver's decoded
// in-memory cache, and otherwise a bounded background decode/badge generation whose completion
// repaints the main window. A nil result is cached only once the logo index is published, so a
// lookup made before the first scan cannot freeze a channel on the fallback icon forever.
func (a *app) getLogoBitmap(chName string, lightTheme bool) *ui.Bitmap {
	if !a.settings.useBuiltinLogo || a.logoResolver == nil {
		return nil
	}
	cacheKey := chName
	if lightTheme {
		cacheKey += ":light"
	}
	if a.logoBitmaps == nil {
		a.logoBitmaps = make(map[string]*ui.Bitmap)
	}
	extra := a.pagesExtra()
	if bm, ok := a.logoBitmaps[cacheKey]; ok {
		extra.logoLRU.touch(cacheKey)
		return bm
	}
	// A worker may have decoded this logo since the last frame.
	if res, ok := extra.takeLogoDecoded(cacheKey); ok && res.img != nil {
		return a.storeLogoBitmapWithAdapted(cacheKey, res.img, res.lightAdapted, res.darkAdapted)
	}
	// GetCachedImage is the non-blocking render-path lookup: it answers from the published
	// index and the decoded cache only, never touching the disk.
	if img, _, ok := a.logoResolver.GetCachedImage(chName, lightTheme); ok && img != nil {
		return a.storeLogoBitmap(cacheKey, img)
	}
	if extra.logoDecodeMissedAt(cacheKey) && a.logoResolver.IsIndexed() {
		extra.logoLRU.evictWith(a.logoBitmaps, 256, deleteLogoAdaptedBitmap)
		a.logoBitmaps[cacheKey] = nil
		extra.logoLRU.touch(cacheKey)
		return nil
	}
	if a.isShuttingDown() {
		return nil
	}
	extra.logoDecodeMu.Lock()
	epoch := extra.logoDecodeEpoch
	extra.logoDecodeMu.Unlock()
	if extra.beginLogoDecode(cacheKey, epoch) {
		if !defaultLogoDecodePool.enqueue(logoDecodeJob{
			app:        a,
			resolver:   a.logoResolver,
			cacheKey:   cacheKey,
			chName:     chName,
			lightTheme: lightTheme,
			epoch:      epoch,
			notify:     a.hasDispatcher(),
		}) {
			// The queue is full, so no worker will ever run this job. Release the pending
			// marker; otherwise beginLogoDecode would suppress this key for the rest of the
			// epoch and a later repaint could never retry the decode.
			extra.logoDecodeMu.Lock()
			if extra.logoDecodeEpoch == epoch {
				delete(extra.logoDecodePending, cacheKey)
			}
			extra.logoDecodeMu.Unlock()
		}
	}
	return nil
}

// storeLogoBitmap caches a decoded logo image as a GPU bitmap under the bounded per-name LRU,
// computing theme-adapted ink variants synchronously for direct callers/unit tests.
func (a *app) storeLogoBitmap(cacheKey string, img image.Image) *ui.Bitmap {
	lightAdapted, darkAdapted := adaptExposedTransparentLogoInks(img)
	return a.storeLogoBitmapWithAdapted(cacheKey, img, lightAdapted, darkAdapted)
}

// storeLogoBitmapWithAdapted caches a worker-decoded logo bitmap and registers its precomputed
// light/dark ink-adapted variants so the UI thread only performs GPU bitmap upload and map inserts.
func (a *app) storeLogoBitmapWithAdapted(cacheKey string, img, lightAdapted, darkAdapted image.Image) *ui.Bitmap {
	extra := a.pagesExtra()
	if prev := a.logoBitmaps[cacheKey]; prev != nil {
		deleteLogoAdaptedBitmap(prev)
	}
	extra.logoLRU.evictWith(a.logoBitmaps, 256, deleteLogoAdaptedBitmap)
	bm := ui.NewBitmap(img)
	recordLogoBitmapTonePrecomputed(bm, lightAdapted, darkAdapted)
	a.logoBitmaps[cacheKey] = bm
	extra.logoLRU.touch(cacheKey)
	return bm
}

var (
	logoToneMu       sync.RWMutex
	logoLightAdapted = make(map[*ui.Bitmap]*ui.Bitmap)
	logoDarkAdapted  = make(map[*ui.Bitmap]*ui.Bitmap)
)

// clearLogoAdaptedBitmaps releases every cached theme-adapted logo bitmap.
func clearLogoAdaptedBitmaps() {
	logoToneMu.Lock()
	clear(logoLightAdapted)
	clear(logoDarkAdapted)
	logoToneMu.Unlock()
}

// deleteLogoAdaptedBitmap removes any cached theme-adapted variants for bm.
func deleteLogoAdaptedBitmap(bm *ui.Bitmap) {
	if bm == nil {
		return
	}
	logoToneMu.Lock()
	delete(logoLightAdapted, bm)
	delete(logoDarkAdapted, bm)
	logoToneMu.Unlock()
}

func recordLogoBitmapTonePrecomputed(bm *ui.Bitmap, lightAdapted, darkAdapted image.Image) {
	if bm == nil || (lightAdapted == nil && darkAdapted == nil) {
		return
	}
	var lightBm, darkBm *ui.Bitmap
	if lightAdapted != nil {
		lightBm = ui.NewBitmap(lightAdapted)
	}
	if darkAdapted != nil {
		darkBm = ui.NewBitmap(darkAdapted)
	}
	if lightBm == nil && darkBm == nil {
		return
	}
	logoToneMu.Lock()
	if len(logoLightAdapted)+len(logoDarkAdapted) >= 1536 {
		clear(logoLightAdapted)
		clear(logoDarkAdapted)
	}
	if lightBm != nil {
		logoLightAdapted[bm] = lightBm
	}
	if darkBm != nil {
		logoDarkAdapted[bm] = darkBm
	}
	logoToneMu.Unlock()
}

// logoBitmapForSurface returns the theme-adapted logo bitmap when transparent-background
// low-contrast lettering (e.g. white or silver station names beside a colorful emblem on
// Light mode, or black station names on Dark mode) was remapped for legibility.
func logoBitmapForSurface(bm *ui.Bitmap, lightSurface bool) *ui.Bitmap {
	if bm == nil {
		return nil
	}
	logoToneMu.RLock()
	var adapted *ui.Bitmap
	if lightSurface {
		adapted = logoLightAdapted[bm]
	} else {
		adapted = logoDarkAdapted[bm]
	}
	logoToneMu.RUnlock()
	if adapted != nil {
		return adapted
	}
	return bm
}

type logoInkAnalysis struct {
	w, h             int
	pix              []uint8
	lumaArr          []float32
	chromaArr        []float32
	alphaArr         []uint8
	transparentCount int
}

// analyzeExposedTransparentLogo extracts straight RGBA bytes, luma, chroma, and alpha once so
// both light-surface and dark-surface ink adaptation can reuse the same pixel analysis.
// Opaque images and images with <8% transparent pixels return nil without allocating pixel arrays
// on the *image.RGBA / *image.NRGBA fast paths.
func analyzeExposedTransparentLogo(src image.Image) *logoInkAnalysis {
	if src == nil {
		return nil
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	if o, ok := src.(interface{ Opaque() bool }); ok && o.Opaque() {
		return nil
	}
	n := w * h

	// Fast alpha pre-check for *image.RGBA and *image.NRGBA avoids allocating ~13*n bytes when
	// an image has fewer than 8% transparent pixels.
	switch im := src.(type) {
	case *image.RGBA:
		transparentCount := 0
		for y := 0; y < h; y++ {
			rowOff := (b.Min.Y + y - im.Rect.Min.Y) * im.Stride
			xStart := (b.Min.X - im.Rect.Min.X) * 4
			for x := 0; x < w; x++ {
				if im.Pix[rowOff+xStart+x*4+3] < 36 {
					transparentCount++
				}
			}
		}
		if float64(transparentCount)/float64(n) < 0.08 {
			return nil
		}
		pix := make([]uint8, n*4)
		lumaArr := make([]float32, n)
		chromaArr := make([]float32, n)
		alphaArr := make([]uint8, n)
		const inv255 = 1.0 / 255.0
		for y := 0; y < h; y++ {
			rowOff := (b.Min.Y + y - im.Rect.Min.Y) * im.Stride
			xStart := (b.Min.X - im.Rect.Min.X) * 4
			rowIdx := y * w
			for x := 0; x < w; x++ {
				idx := rowIdx + x
				sOff := rowOff + xStart + x*4
				a8 := im.Pix[sOff+3]
				alphaArr[idx] = a8
				if a8 == 0 {
					continue
				}
				r8 := im.Pix[sOff+0]
				g8 := im.Pix[sOff+1]
				b8 := im.Pix[sOff+2]
				var rf, gf, bf float64
				if a8 == 255 {
					rf = float64(r8) * inv255
					gf = float64(g8) * inv255
					bf = float64(b8) * inv255
					dOff := idx * 4
					pix[dOff+0] = r8
					pix[dOff+1] = g8
					pix[dOff+2] = b8
					pix[dOff+3] = 255
				} else {
					invA := 1.0 / float64(a8)
					rf = float64(r8) * invA
					gf = float64(g8) * invA
					bf = float64(b8) * invA
					dOff := idx * 4
					pix[dOff+0] = clampLogoByte(rf)
					pix[dOff+1] = clampLogoByte(gf)
					pix[dOff+2] = clampLogoByte(bf)
					pix[dOff+3] = a8
				}
				mx := max(rf, max(gf, bf))
				mn := min(rf, min(gf, bf))
				chromaArr[idx] = float32(mx - mn)
				lumaArr[idx] = float32(0.2126*rf + 0.7152*gf + 0.0722*bf)
			}
		}
		return &logoInkAnalysis{
			w:                w,
			h:                h,
			pix:              pix,
			lumaArr:          lumaArr,
			chromaArr:        chromaArr,
			alphaArr:         alphaArr,
			transparentCount: transparentCount,
		}
	case *image.NRGBA:
		transparentCount := 0
		for y := 0; y < h; y++ {
			rowOff := (b.Min.Y + y - im.Rect.Min.Y) * im.Stride
			xStart := (b.Min.X - im.Rect.Min.X) * 4
			for x := 0; x < w; x++ {
				if im.Pix[rowOff+xStart+x*4+3] < 36 {
					transparentCount++
				}
			}
		}
		if float64(transparentCount)/float64(n) < 0.08 {
			return nil
		}
		pix := make([]uint8, n*4)
		lumaArr := make([]float32, n)
		chromaArr := make([]float32, n)
		alphaArr := make([]uint8, n)
		const inv255 = 1.0 / 255.0
		for y := 0; y < h; y++ {
			rowOff := (b.Min.Y + y - im.Rect.Min.Y) * im.Stride
			xStart := (b.Min.X - im.Rect.Min.X) * 4
			rowIdx := y * w
			for x := 0; x < w; x++ {
				idx := rowIdx + x
				sOff := rowOff + xStart + x*4
				a8 := im.Pix[sOff+3]
				alphaArr[idx] = a8
				if a8 == 0 {
					continue
				}
				r8 := im.Pix[sOff+0]
				g8 := im.Pix[sOff+1]
				b8 := im.Pix[sOff+2]
				dOff := idx * 4
				pix[dOff+0] = r8
				pix[dOff+1] = g8
				pix[dOff+2] = b8
				pix[dOff+3] = a8
				rf := float64(r8) * inv255
				gf := float64(g8) * inv255
				bf := float64(b8) * inv255
				mx := max(rf, max(gf, bf))
				mn := min(rf, min(gf, bf))
				chromaArr[idx] = float32(mx - mn)
				lumaArr[idx] = float32(0.2126*rf + 0.7152*gf + 0.0722*bf)
			}
		}
		return &logoInkAnalysis{
			w:                w,
			h:                h,
			pix:              pix,
			lumaArr:          lumaArr,
			chromaArr:        chromaArr,
			alphaArr:         alphaArr,
			transparentCount: transparentCount,
		}
	}

	pix := make([]uint8, n*4)
	lumaArr := make([]float32, n)
	chromaArr := make([]float32, n)
	alphaArr := make([]uint8, n)
	transparentCount := 0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			idx := y*w + x
			r16, g16, b16, a16 := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			a8 := uint8(a16 >> 8)
			alphaArr[idx] = a8
			if a16 == 0 {
				transparentCount++
				continue
			}
			if a8 < 36 {
				transparentCount++
			}
			af := float64(a16)
			rf := float64(r16) / af
			gf := float64(g16) / af
			bf := float64(b16) / af
			off := idx * 4
			pix[off+0] = clampLogoByte(rf)
			pix[off+1] = clampLogoByte(gf)
			pix[off+2] = clampLogoByte(bf)
			pix[off+3] = a8
			mx := max(rf, max(gf, bf))
			mn := min(rf, min(gf, bf))
			chromaArr[idx] = float32(mx - mn)
			lumaArr[idx] = float32(0.2126*rf + 0.7152*gf + 0.0722*bf)
		}
	}
	// Opaque avatars/photos do not have a transparent canvas to blend into.
	if float64(transparentCount)/float64(n) < 0.08 {
		return nil
	}
	return &logoInkAnalysis{
		w:                w,
		h:                h,
		pix:              pix,
		lumaArr:          lumaArr,
		chromaArr:        chromaArr,
		alphaArr:         alphaArr,
		transparentCount: transparentCount,
	}
}

func adaptAnalyzedLogoInk(an *logoInkAnalysis, toDark bool) image.Image {
	if an == nil {
		return nil
	}
	w, h := an.w, an.h
	n := w * h
	alphaArr := an.alphaArr
	lumaArr := an.lumaArr
	chromaArr := an.chromaArr

	isCandidate := func(idx int) bool {
		if alphaArr[idx] == 0 {
			return false
		}
		l := lumaArr[idx]
		ch := chromaArr[idx]
		if toDark {
			return l > 0.50 && (ch < 0.22 || (l > 0.78 && ch < 0.30))
		}
		return l < 0.46 && (ch < 0.22 || (l < 0.22 && ch < 0.30))
	}

	// Flood-fill from transparent background pixels ONLY through low-contrast candidate pixels.
	// Any opaque colored emblem acts as a wall, protecting white/black details inside the emblem.
	visited := make([]uint8, n) // 1 = transparent seed, 2 = exposed low-contrast ink
	queue := make([]int, 0, an.transparentCount/2+64)
	for i := 0; i < n; i++ {
		if alphaArr[i] < 36 {
			visited[i] = 1
			queue = append(queue, i)
		}
	}
	// Also seed exposed canvas edges if a candidate glyph touches the trimmed image border.
	for x := 0; x < w; x++ {
		idxTop := x
		if visited[idxTop] == 0 && isCandidate(idxTop) {
			visited[idxTop] = 2
			queue = append(queue, idxTop)
		}
		idxBot := (h-1)*w + x
		if visited[idxBot] == 0 && isCandidate(idxBot) {
			visited[idxBot] = 2
			queue = append(queue, idxBot)
		}
	}
	for y := 1; y < h-1; y++ {
		idxLeft := y * w
		if visited[idxLeft] == 0 && isCandidate(idxLeft) {
			visited[idxLeft] = 2
			queue = append(queue, idxLeft)
		}
		idxRight := y*w + (w - 1)
		if visited[idxRight] == 0 && isCandidate(idxRight) {
			visited[idxRight] = 2
			queue = append(queue, idxRight)
		}
	}

	exposedVisible := 0
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if visited[cur] == 2 && alphaArr[cur] >= 48 {
			exposedVisible++
		}
		cx := cur % w
		cy := cur / w
		if cx > 0 {
			ni := cur - 1
			if visited[ni] == 0 && isCandidate(ni) {
				visited[ni] = 2
				queue = append(queue, ni)
			}
		}
		if cx+1 < w {
			ni := cur + 1
			if visited[ni] == 0 && isCandidate(ni) {
				visited[ni] = 2
				queue = append(queue, ni)
			}
		}
		if cy > 0 {
			ni := cur - w
			if visited[ni] == 0 && isCandidate(ni) {
				visited[ni] = 2
				queue = append(queue, ni)
			}
		}
		if cy+1 < h {
			ni := cur + w
			if visited[ni] == 0 && isCandidate(ni) {
				visited[ni] = 2
				queue = append(queue, ni)
			}
		}
	}
	// Require at least a few real exposed pixels so tiny anti-aliasing specks don't trigger a copy.
	if exposedVisible < 8 {
		return nil
	}

	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	copy(out.Pix, an.pix)
	const inv255 = 1.0 / 255.0
	for i := 0; i < n; i++ {
		if visited[i] != 2 {
			continue
		}
		off := i * 4
		rf := float64(an.pix[off+0]) * inv255
		gf := float64(an.pix[off+1]) * inv255
		bf := float64(an.pix[off+2]) * inv255
		luma := float64(lumaArr[i])
		ch := float64(chromaArr[i])
		wChroma := 1.0
		if ch > 0.14 {
			wChroma = max(0.0, (0.30-ch)/0.16)
		}
		var target float64
		if toDark {
			// Map white/silver (0.50..1.0) cleanly onto crisp dark charcoal (0.14..0.34).
			target = 0.14 + (1.0-luma)*0.40
		} else {
			// Map black/dark-grey (0.0..0.46) cleanly onto crisp off-white (0.76..0.94).
			target = 0.94 - luma*0.38
		}
		out.Pix[off+0] = clampLogoByte(rf*(1-wChroma) + target*wChroma)
		out.Pix[off+1] = clampLogoByte(gf*(1-wChroma) + target*wChroma)
		out.Pix[off+2] = clampLogoByte(bf*(1-wChroma) + target*wChroma)
	}
	return out
}

// adaptExposedTransparentLogoInks computes both the light-surface (toDark=true) and dark-surface
// (toDark=false) exposed-ink adapted logo variants in one shared pixel analysis pass, returning
// (nil, nil) immediately when src is opaque or <8% transparent.
func adaptExposedTransparentLogoInks(src image.Image) (lightImg, darkImg image.Image) {
	an := analyzeExposedTransparentLogo(src)
	if an == nil {
		return nil, nil
	}
	return adaptAnalyzedLogoInk(an, true), adaptAnalyzedLogoInk(an, false)
}

func clampLogoByte(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 1 {
		return 255
	}
	return uint8(v*255 + 0.5)
}

const autoRefreshPreviewMaxAge = 30 * time.Minute

// pickLogoFile opens the native image picker of the 导入本地台标 button; tests replace it with a
// stub so the import flow runs without a window.
var pickLogoFile = func(opts mygo.OpenDialogOptions) ([]string, error) {
	return mygo.Dialog.Open(opts)
}

// userConfigDir resolves the per-user config root that holds the logo folder; tests point it at
// a temporary directory.
var userConfigDir = os.UserConfigDir

// customLogosDir returns <UserConfigDir>/kankan/logos, the first folder the built-in logo
// resolver scans, where an imported channel logo is stored so it also replaces the built-in one.
func customLogosDir() (string, error) {
	base, err := userConfigDir()
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(base) == "" {
		return "", errors.New("无法定位用户配置目录")
	}
	return filepath.Join(base, "kankan", "logos"), nil
}

// prepareCustomLogo encodes the image on the picker worker. Staging on the
// destination filesystem allows the still-current form to publish it atomically.
func prepareCustomLogo(path, name string) (staged, dest string, cleanup func(), err error) {
	dir, err := customLogosDir()
	if err != nil {
		return
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return
	}
	tmp, err := os.MkdirTemp(dir, ".import-")
	if err != nil {
		return
	}
	defer os.RemoveAll(tmp)
	encoded, err := preview.ImportChannelLogo(name, path, tmp)
	if err != nil {
		return
	}
	// The importer chooses the canonical PNG name. Reserve a unique, unindexed
	// filename beside the destination until the form accepts this import.
	f, err := os.CreateTemp(dir, ".logo-stage-*")
	if err != nil {
		return
	}
	staged = f.Name()
	cleanup = func() { _ = os.Remove(staged) }
	if err = f.Close(); err == nil {
		err = fileops.Retry(func() error { return os.Rename(encoded, staged) })
	}
	if err != nil {
		cleanup()
		return
	}
	dest = filepath.Join(dir, filepath.Base(encoded))
	return
}

func (a *app) publishCustomLogo(staged, dest string) error {
	if err := fileops.Replace(staged, dest); err != nil {
		_ = os.Remove(staged)
		return err
	}
	// The logo index and the per-name bitmap cache were built before the new file existed;
	// results of decodes started against the old index must not paint over the reloaded one.
	if resolver := a.logoResolver; resolver != nil {
		if a.hasDispatcher() {
			go func() {
				resolver.Reload()
				a.dispatch(func() {
					if a.logoResolver == resolver {
						a.clearImportedLogoCache()
						a.invalidateOtherWindows()
					}
				})
			}()
		} else {
			resolver.Reload()
		}
	}
	a.clearImportedLogoCache()
	return nil
}

func (a *app) clearImportedLogoCache() {
	for _, bm := range a.logoBitmaps {
		deleteLogoAdaptedBitmap(bm)
	}
	a.logoBitmaps = make(map[string]*ui.Bitmap)
	extra := a.pagesExtra()
	extra.logoLRU.reset()
	extra.resetLogoDecodes()
}

// channelLogoImportScope snapshots, on the UI thread, everything the asynchronous logo import
// needs: the edit form generation and channel identity it was started from, and every localized
// text the picker and its notices show. The worker never reads a.settings or the live form state,
// so a language change or a reset while the picker is up cannot race with it.
type channelLogoImportScope struct {
	gen      uint64
	logoRev  uint64
	formOpen bool
	cfgID    string
	tab      int
	chName   string

	pickerTitle     string
	pickerFilter    string
	pickerErrPrefix string
	importErrPrefix string
	successTemplate string
	staleNotice     string
	noNameNotice    string
}

// captureChannelLogoImport records the scope of an import on the UI thread, before the blocking
// file picker runs on its own goroutine.
func (a *app) captureChannelLogoImport() channelLogoImportScope {
	a.chFormLogoRev++
	return channelLogoImportScope{
		gen:             a.channelModalGen,
		logoRev:         a.chFormLogoRev,
		formOpen:        a.channelModalOpen,
		cfgID:           a.channelModalCfgID,
		tab:             a.channelModalTab,
		chName:          strings.TrimSpace(a.chFormName),
		pickerTitle:     a.locText("选择本地台标图片"),
		pickerFilter:    a.locText("台标图片"),
		pickerErrPrefix: a.locText("打开文件对话框失败："),
		importErrPrefix: a.locText("导入台标失败："),
		successTemplate: a.locText("已导入台标：%s"),
		staleNotice:     a.locText("频道编辑窗口已关闭或已切换，已取消台标导入"),
		noNameNotice:    a.locText("请先填写频道名称，台标将按名称匹配"),
	}
}

// sameChannelLogoForm reports whether scope still names the form that started the import: the same
// form generation and channel name, and, for a form that was open, the same source config and tab.
// A closed form the import was started outside of (tests, tooling) stays valid only while it stays
// closed, and a name edited while the picker was up makes the import stale rather than applying to
// a channel the user did not start it from.
func (a *app) sameChannelLogoForm(scope channelLogoImportScope) bool {
	if a.channelModalGen != scope.gen || strings.TrimSpace(a.chFormName) != scope.chName {
		return false
	}
	if !scope.formOpen {
		return !a.channelModalOpen
	}
	return a.channelModalOpen && a.channelModalCfgID == scope.cfgID && a.channelModalTab == scope.tab
}

// runChannelLogoImport runs the blocking picker for scope and dispatches the chosen file back.
func (a *app) runChannelLogoImport(scope channelLogoImportScope) {
	if strings.TrimSpace(scope.chName) == "" {
		a.dispatch(func() { a.setNotice(scope.noNameNotice, true) })
		return
	}
	paths, err := pickLogoFile(mygo.OpenDialogOptions{
		Parent: a.mainWindow(),
		Title:  scope.pickerTitle,
		Filters: []mygo.FileFilter{
			{Name: scope.pickerFilter, Extensions: []string{"png", "jpg", "jpeg", "webp"}},
		},
	})
	if err != nil {
		a.dispatch(func() {
			a.setNotice(scope.pickerErrPrefix+err.Error(), true)
		})
		return
	}
	if len(paths) == 0 {
		return
	}
	staged, dest, cleanup, applyErr := prepareCustomLogo(paths[0], scope.chName)
	a.dispatch(func() {
		if cleanup != nil {
			defer cleanup()
		}
		if a.chFormLogoRev != scope.logoRev {
			return
		}
		// The picker blocks the window, not the app: the form may have been closed, reopened for
		// another channel, or had its name edited while it was up. Only the exact form that
		// started the import may take the logo, and the name captured then is the one it uses.
		if !a.sameChannelLogoForm(scope) || a.channelModalBusy || a.addChannelModalWriteInFlight() {
			a.setNotice(scope.staleNotice, true)
			return
		}
		if applyErr == nil {
			applyErr = a.publishCustomLogo(staged, dest)
		}
		if applyErr != nil {
			a.setNotice(scope.importErrPrefix+applyErr.Error(), true)
			return
		}
		a.chFormLogo = dest
		a.setNotice(fmt.Sprintf(scope.successTemplate, filepath.Base(dest)), false)
		a.invalidateOtherWindows()
	})
}

// renderChannelLogoImportButton renders the 导入本地台标... button of the channel edit modal's
// logo field, so importing a logo never needs a hand-typed path. The dialog opens on its own
// goroutine because it blocks until dismissed; the form scope and the button's localized texts
// are captured here, on the UI thread, before it starts.
func (a *app) renderChannelLogoImportButton(c *ui.Context) {
	busy := a.channelModalBusy || a.addChannelModalWriteInFlight()
	btn := action.Button(c.Key("ch-logo-import"), a.locText("导入本地台标..."), action.ButtonProps{
		Variant: action.Default,
		Size:    theme.Middle,
	}).Disabled(busy)
	btn.Tooltip(a.locText("从本地选择 png、jpg、jpeg 或 webp 图片，复制到内置台标目录"))
	if !busy && btn.Clicked() {
		scope := a.captureChannelLogoImport()
		go a.runChannelLogoImport(scope)
	}
}

// invalidateConfigThumbnails marks cached thumbnails for cfg's channels as stale when
// cfg.AutoRefreshPreview is enabled so visible channels refresh in the background
// without blanking currently displayed previews.
func (a *app) invalidateConfigThumbnails(cfg *model.Config) {
	if cfg == nil || !cfg.AutoRefreshPreview || cfg.NoPreview || a.previewMgr == nil || len(cfg.Channels) == 0 {
		return
	}
	keys := make([]string, 0, len(cfg.Channels))
	for _, ch := range cfg.Channels {
		if k := a.channelProbeCacheKey(cfg, ch); k != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) > 0 {
		a.previewMgr.InvalidateThumbnails(keys)
	}
}

// requestChannelPreviewAndLatency schedules non-blocking preview grab + latency probe for a visible channel.
// Cache hits are skipped cleanly so render frames never trigger redundant GPU bitmap uploads or redraw loops.
func (a *app) requestChannelPreviewAndLatency(cfg *model.Config, ch model.Channel, forcePreview bool) {
	a.requestChannelPreviewAndLatencyKeyed(cfg, ch, a.channelProbeCacheKey(cfg, ch), forcePreview, forcePreview)
}

// requestChannelLatencyOnlyKeyed schedules only a non-blocking latency probe (never an FFmpeg
// thumbnail capture) for views that display latency badges without thumbnails (such as 简洁 Compact
// view) or manual refresh when preview thumbnails are disabled in Settings.
func (a *app) requestChannelLatencyOnlyKeyed(cfg *model.Config, ch model.Channel, key string, force bool) {
	a.requestChannelProbeKeyed(cfg, ch, key, false, false, false, force, 0)
}

// requestChannelPreviewAndLatencyKeyed is requestChannelPreviewAndLatency with the caller's probe
// cache key, so a card render never rebuilds the same SHA-256 key twice. Every cache check runs
// before the header and proxy resolution the request needs: a card whose preview and latency are
// already known (or whose capture is already queued or cooling down) costs no hashing, no
// settings scan and no UI-thread disk read (Perf #7).
func (a *app) requestChannelPreviewAndLatencyKeyed(cfg *model.Config, ch model.Channel, key string, forcePreview, showToast bool) {
	a.requestChannelProbeKeyed(cfg, ch, key, true, forcePreview, showToast, forcePreview, 0)
}

var (
	channelErrorURL      = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s"'<>\x60]+`)
	channelErrorUserinfo = regexp.MustCompile(`(^|[\s"'(<\[])[^@:/?#\s"'<>]+:[^/?#\s"'<>]+@`)
	channelErrorSecret   = regexp.MustCompile(`(?i)(^|[?&;\s"'(<\[])(token|password|pass|pwd|key|apikey|api_key|auth|sig|secret)=[^&#;\s"'<>]*`)
)

// scrubChannelErrorCredentials keeps the diagnostic while hiding URLs and
// credential fragments printed by FFmpeg or the proxy setup.
func scrubChannelErrorCredentials(detail string) string {
	detail = channelErrorURL.ReplaceAllString(detail, "[URL]")
	detail = channelErrorUserinfo.ReplaceAllString(detail, "${1}***@")
	return channelErrorSecret.ReplaceAllString(detail, "${1}${2}=***")
}

type manualPreviewTarget struct {
	cfg          *model.Config
	revision     uint64
	storeEpoch   uint64
	favoritesRev uint64
	configRev    int64
	configMemRev uint64
	netSig       string
}

func (a *app) clearManualPreviewKeys() {
	if a == nil {
		return
	}
	extra := a.pagesExtra()
	extra.manualPreviewRev++
	extra.manualPreviewTarget = manualPreviewTarget{}
	extra.manualPreviewKeys = nil
}

func (a *app) beginManualPreviewRefresh(cfg *model.Config) manualPreviewTarget {
	a.clearManualPreviewKeys()
	target := manualPreviewTarget{
		cfg:          cfg,
		revision:     a.pagesExtra().manualPreviewRev,
		storeEpoch:   a.storeEpoch.Load(),
		favoritesRev: a.favoritesRev,
		netSig:       a.pagesProbeNetSignature(),
	}
	if cfg != nil {
		target.configRev = cfg.Rev
		target.configMemRev = a.configRevs[cfg.ID]
	}
	return target
}

func (target manualPreviewTarget) current(a *app) bool {
	if a.pagesExtra().manualPreviewRev != target.revision || a.storeEpoch.Load() != target.storeEpoch ||
		a.pagesProbeNetSignature() != target.netSig {
		return false
	}
	cfg := target.cfg
	if cfg == nil {
		return a.favoritesRev == target.favoritesRev
	}
	return a.findConfigByID(cfg.ID) == cfg && !cfg.Archive &&
		cfg.Rev == target.configRev && a.configRevs[cfg.ID] == target.configMemRev
}

func (a *app) armManualPreviewKeys(target manualPreviewTarget, keys []string) {
	extra := a.pagesExtra()
	extra.manualPreviewTarget = target
	extra.manualPreviewKeys = make(map[string]struct{}, len(keys))
	for _, key := range keys {
		extra.manualPreviewKeys[key] = struct{}{}
	}
}

func (a *app) hasManualPreviewKey(cfg *model.Config, key string) bool {
	extra := a.pagesExtra()
	_, armed := extra.manualPreviewKeys[key]
	if !armed || extra.manualPreviewTarget.cfg != cfg {
		return false
	}
	if !extra.manualPreviewTarget.current(a) {
		a.clearManualPreviewKeys()
		return false
	}
	return true
}

// Apply cache changes on the UI thread, with the store epoch held stable
// against a concurrent restore. Disk indexing is done by the scan worker.
func (a *app) applyManualPreviewInvalidation(target manualPreviewTarget, mgr *preview.Manager, invalidate func(), latencyKeys []string) bool {
	if !a.storeRestoreMu.TryRLock() {
		return false
	}
	defer a.storeRestoreMu.RUnlock()
	if a.storeRestorePending.Load() || a.previewMgr != mgr || !target.current(a) {
		return false
	}
	if invalidate != nil {
		invalidate()
	}
	mgr.InvalidateLatencies(latencyKeys)
	return true
}

func (a *app) requestChannelProbeKeyed(cfg *model.Config, ch model.Channel, key string, allowPreview, forcePreview, showToast, forceLatency bool, capabilityMask uint8) {
	if a.previewMgr == nil || ch.URL() == "" {
		return
	}
	if key == "" {
		key = a.channelProbeCacheKey(cfg, ch)
	}
	needThumb := (allowPreview && (a.settings.showPreview || forcePreview) || capabilityMask&homeFilterHD != 0) &&
		(cfg == nil || !cfg.NoPreview)
	needRefresh := false
	manualRefresh := needThumb && a.hasManualPreviewKey(cfg, key)
	thumbBusy, latBusy := a.previewMgr.IsPendingOrCooling(key)
	if manualRefresh && !forcePreview {
		// Bypass the old cached frame. Keep the intent through a rejected or
		// evicted enqueue, and let a later render retry the capture.
		forcePreview = true
		needThumb = !thumbBusy
	}
	if needThumb && !forcePreview {
		if _, ok := a.previewMgr.GetMemoryThumbnail(key); ok {
			needThumb = false
			// A refresh only makes sense once this key's previous capture has settled:
			// a queued/running job, or the cooldown after a failure, already owns the
			// answer, so asking again this frame cannot change it (BUG-083a).
			//
			// IsMemoryThumbnailStale, not IsThumbnailStale: the latter falls through to the
			// disk mirror (taking diskMu) and then to os.Stat when the key is not resident,
			// all on the UI render thread. This branch has just seen the key in memory, but
			// an LRU eviction between the two locks would send it down that path every frame.
			if allowPreview && !thumbBusy && cfg != nil && cfg.AutoRefreshPreview && !a.previewPaused &&
				a.previewMgr.IsMemoryThumbnailStale(key, autoRefreshPreviewMaxAge) {
				needRefresh = true
			}
		} else if thumbBusy {
			// A capture is queued/running or the key is cooling down after a failure; asking
			// again this frame cannot change the outcome.
			needThumb = false
		}
	}
	needLatency := capabilityMask&homeFilterReachable != 0 || (capabilityMask == 0 && a.settings.showDelay && (cfg == nil || !cfg.HideDelay))
	if needLatency && !forceLatency && latBusy {
		needLatency = false
	}
	if !needThumb && !needRefresh && !needLatency {
		return
	}
	// Captures run off the UI thread. Remember which bitmap generation queued
	// this request so a Clear Preview Cache / low-memory flush that lands before
	// the callback cannot be undone by re-inserting the stale capture.
	bmGen := a.thumbBitmapGen
	var manualTarget manualPreviewTarget
	if manualRefresh {
		manualTarget = a.pagesExtra().manualPreviewTarget
	}

	ua, ref, hdrs := a.probeHeadersForChannel(cfg, ch)
	if needThumb {
		proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, ch)
		if proxyErr != nil {
			if showToast {
				a.setNotice(a.locText("刷新预览图失败：")+scrubChannelErrorCredentials(proxyErr.Error()), true)
			}
		} else {
			a.previewMgr.RequestThumbnail(a.baseContext(), preview.ThumbnailRequest{
				Key:                key,
				StreamURL:          ch.URL(),
				UserAgent:          ua,
				Referer:            ref,
				Headers:            hdrs,
				ProxyURL:           proxyURL,
				DisableSystemProxy: a.disableSystemProxyForChannel(cfg, ch),
				RTSPOverTCP:        a.settings.rtspOverTCP,
				NoPreview:          cfg != nil && cfg.NoPreview,
				Force:              forcePreview,
				SkipWhenQueueFull:  capabilityMask != 0,
			}, func(res preview.ThumbnailResult) {
				a.dispatchTo(winScopeMain, func() {
					if a.thumbBitmapGen != bmGen {
						return
					}
					if manualRefresh && manualTarget.current(a) {
						extra := a.pagesExtra()
						delete(extra.manualPreviewKeys, key)
						if len(extra.manualPreviewKeys) == 0 {
							extra.manualPreviewKeys = nil
							extra.manualPreviewTarget = manualPreviewTarget{}
						}
					}
					if res.Err == nil && res.Image != nil {
						_ = a.applyThumbnailCapture(bmGen, res.Key, res.Image)
						if showToast {
							a.setNotice(a.locText("已刷新频道预览图"), false)
						}
					} else if showToast && res.Err != nil {
						a.setNotice(a.locText("刷新预览图失败：")+scrubChannelErrorCredentials(res.Err.Error()), true)
					}
				})
			})
		}
	} else if needRefresh {
		proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, ch)
		if proxyErr == nil {
			disableSysProxy := a.disableSystemProxyForChannel(cfg, ch)
			// RequestRefresh builds its own transport from proxyURL and ignores client
			// (it opens with `_ = client`), so resolving a pooled *http.Client here only
			// allocated a proxy config per frame for a value nothing reads (BUG-083b).
			a.previewMgr.RequestRefresh(key, ch.URL(), ua, ref, hdrs, nil, proxyURL, disableSysProxy, a.settings.rtspOverTCP, func(refreshedKey string) {
				a.dispatchTo(winScopeMain, func() {
					if a.thumbBitmapGen != bmGen {
						return
					}
					delete(a.thumbBitmaps, refreshedKey)
					if img, ok := a.previewMgr.GetMemoryThumbnail(refreshedKey); ok && img != nil {
						_ = a.getThumbBitmap(refreshedKey, img)
					}
				})
			})
		}
	}
	if needLatency {
		a.requestChannelLatency(a.baseContext(), cfg, ch, key, ch.URL(), ua, ref, hdrs, forceLatency)
	}
}

func (a *app) requestChannelLatency(ctx context.Context, cfg *model.Config, ch model.Channel, key, streamURL, ua, referer string, headers map[string]string, force bool) bool {
	client, err := a.httpClientForChannel(cfg, ch)
	if err != nil {
		return false
	}
	if referer != "" {
		probeHeaders := make(map[string]string, len(headers)+1)
		maps.Copy(probeHeaders, headers)
		probeHeaders["Referer"] = referer
		headers = probeHeaders
	}
	onDone := func(_ preview.LatencyEntry) {
		a.dispatchTo(winScopeMain|winScopePlayer, func() {})
	}
	if force {
		return a.previewMgr.RefreshLatency(ctx, client, key, streamURL, ua, headers, onDone)
	}
	a.previewMgr.RequestLatency(ctx, client, key, streamURL, ua, headers, onDone)
	return true
}

// startupConfigPlaylist resolves history against the current channels by entry ID.
func (a *app) startupConfigPlaylist(cfg *model.Config) ([]model.Channel, int) {
	banned := groupSet(cfg.BanCategoryList)
	playlist := make([]model.Channel, 0, len(cfg.Channels))
	for _, ch := range cfg.Channels {
		if ch == nil || banned[ch.Group()] ||
			(strings.TrimSpace(ch.URL()) == "" && strings.TrimSpace(ch[model.KeyStalkerCmd]) == "" &&
				strings.TrimSpace(ch[model.KeyFusionVideo]) == "") {
			continue
		}
		playlist = append(playlist, ch)
	}
	if len(playlist) == 0 {
		return nil, -1
	}
	find := func(ch model.Channel) int {
		if len(ch) == 0 {
			return -1
		}
		id := ch.EntryID()
		return slices.IndexFunc(playlist, func(candidate model.Channel) bool { return candidate.EntryID() == id })
	}
	if idx := find(cfg.LastPlay); idx >= 0 {
		return playlist, idx
	}
	for _, rec := range a.recentPlayed {
		if rec.ConfigID == cfg.ID {
			if idx := find(rec.Channel); idx >= 0 {
				return playlist, idx
			}
		}
	}
	return playlist, 0
}

// dlnaReceivedGroupTitle is the group the receiver gives every cast channel.
const dlnaReceivedGroupTitle = "DLNA 接收"

// keyDLNAReceivedHistory marks a Recently Played entry recorded from a DLNA
// receiver cast. The entry keeps the renderer's raw URL (the guard proxy is
// transient), so replay must know to route it through a new destination guard.
const keyDLNAReceivedHistory = "dlna-received-history"

// dlnaGuardLoopbackPlayURL reports whether raw has the shape of a destination-guard
// playback URL (http://127.0.0.1:<port>/p/<token>[.ext]) rather than a user channel.
func dlnaGuardLoopbackPlayURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Opaque != "" || !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	if !dlnaHostIsLoopback(u.Hostname()) {
		return false
	}
	leaf, ok := strings.CutPrefix(u.Path, "/p/")
	return ok && leaf != "" && !strings.Contains(leaf, "/")
}

// dlnaChannelHasCastProvenance reports whether ch was created by the DLNA
// receiver (or recorded from one) rather than being an ordinary channel that
// merely happens to look like a guard proxy URL.
func dlnaChannelHasCastProvenance(ch model.Channel) bool {
	if ch == nil {
		return false
	}
	if strings.TrimSpace(ch[keyDLNAReceivedHistory]) == "1" {
		return true
	}
	return strings.TrimSpace(ch[model.KeyGroupTitle]) == dlnaReceivedGroupTitle &&
		strings.TrimSpace(ch[model.KeySourceDirectProxy]) == "1"
}

// dlnaReceivedHistoryChannel rewrites ch to the renderer's raw URL and records
// explicit cast provenance so replay can reapply the destination guard.
func dlnaReceivedHistoryChannel(ch model.Channel, origin string) model.Channel {
	cp := ch.Clone()
	cp[model.KeyURL] = origin
	cp[keyDLNAReceivedHistory] = "1"
	cp.RecomputeKey()
	return cp
}

// sanitizeDLNARecentlyPlayedChannel replaces the transient loopback guard URL a DLNA
// cast or guarded replay opened with the renderer's raw URL. The guard proxy lives
// only for the active cast or playback session, so persisting 127.0.0.1:<port>/p/
// <token> would leave a dead Recently Played or Favorite entry that cannot be replayed.
func (a *app) sanitizeDLNARecentlyPlayedChannel(ch model.Channel) model.Channel {
	if a == nil || ch == nil {
		return ch
	}
	raw := strings.TrimSpace(ch[model.KeyURL])
	if raw == "" {
		return ch
	}
	if v, ok := dlnaGuardProxies.Load(a); ok {
		if p, ok := v.(*dlnaGuardProxy); ok && p != nil && p.localURL == raw && p.originURL != "" {
			return dlnaReceivedHistoryChannel(ch, p.originURL)
		}
	}
	if ex := a.playerExtra(); ex != nil && ex.dlnaReplayGuard != nil && ex.dlnaReplayGuard.localURL == raw && ex.dlnaReplayGuard.originURL != "" {
		return dlnaReceivedHistoryChannel(ch, ex.dlnaReplayGuard.originURL)
	}
	if s, ok := a.lookupSplitState(); ok && s != nil {
		for i := range s.slots {
			if p := s.slots[i].dlnaReplayGuard; p != nil && p.localURL == raw && p.originURL != "" {
				return dlnaReceivedHistoryChannel(ch, p.originURL)
			}
		}
	}
	// A stopped proxy is dropped from dlnaGuardProxies before the record lands.
	// Only an exact match against the loopback URL the receiver actually served
	// (host+port+path) may redirect the entry to the cast origin: an ordinary
	// local relay can legitimately serve /p/<name>, so the URL shape alone is
	// not proof.
	if v, ok := dlnaGuardLastProxy.Load(a); ok {
		if id, ok := v.(dlnaGuardProxyIdentity); ok && id.localURL == raw && id.originURL != "" {
			return dlnaReceivedHistoryChannel(ch, id.originURL)
		}
	}
	// Explicit cast provenance identifies the channel even after the proxy's
	// exact URL is no longer known (for example a receiver restart).
	if a.dlnaLastReceivedURL != "" && dlnaChannelHasCastProvenance(ch) && dlnaGuardLoopbackPlayURL(raw) {
		return dlnaReceivedHistoryChannel(ch, a.dlnaLastReceivedURL)
	}
	return ch
}

// ownsDLNAGuardProxyURL reports whether rawURL is the exact local loopback URL
// of an active app-owned DLNA destination-guard proxy (live receiver cast, main
// player replay session, or split-screen replay slot).
func (a *app) ownsDLNAGuardProxyURL(rawURL string) bool {
	if a == nil {
		return false
	}
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	if v, ok := dlnaGuardProxies.Load(a); ok {
		if p, ok := v.(*dlnaGuardProxy); ok && p != nil && p.live() && p.localURL == trimmed {
			return true
		}
	}
	if ex := a.playerExtra(); ex != nil && ex.dlnaReplayGuard != nil && ex.dlnaReplayGuard.live() && ex.dlnaReplayGuard.localURL == trimmed {
		return true
	}
	if s, ok := a.lookupSplitState(); ok && s != nil {
		for i := range s.slots {
			if p := s.slots[i].dlnaReplayGuard; p != nil && p.live() && p.localURL == trimmed {
				return true
			}
		}
	}
	return false
}

// prepareDLNAReplayGuard validates a DLNA-provenance channel target and creates
// a playback-session-owned destination-guard proxy for non-loopback HTTP(S)
// URLs. Non-HTTP targets are restricted to policy-approved IP literals so
// hostname-based RTSP/RTMP/RTP/UDP URLs cannot DNS-rebind.
func (a *app) prepareDLNAReplayGuard(ch model.Channel, rawURL string) (string, *dlnaGuardProxy, bool) {
	if a == nil || ch == nil || !dlnaChannelHasCastProvenance(ch) {
		return rawURL, nil, true
	}
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return "", nil, false
	}
	if a.isCurrentDLNAReceivedOrGuardedMedia() && a.ownsDLNAGuardProxyURL(raw) {
		return raw, nil, true
	}
	if a.dlnaRecv != nil && a.dlnaRecv.OwnsUploadedMediaURL(raw) {
		return raw, nil, true
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Opaque != "" {
		return "", nil, false
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "http" && scheme != "https" {
		if !dlnaNonHTTPTargetAllowed(parsed) {
			return "", nil, false
		}
		return raw, nil, true
	}
	host := parsed.Hostname()
	if host == "" {
		return "", nil, false
	}
	if dlnaHostIsLoopback(host) {
		// Reject stale ephemeral loopback guard URLs that are no longer live.
		if dlnaGuardLoopbackPlayURL(raw) && !a.ownsDLNAGuardProxyURL(raw) {
			return "", nil, false
		}
		return raw, nil, true
	}
	p, proxyErr := a.createDLNAGuardProxy(raw)
	if proxyErr != nil || p == nil || !p.live() {
		if p != nil {
			p.stop()
		}
		return "", nil, false
	}
	return p.localURL, p, true
}

// guardDLNAHistoryReplayChannel reapplies the DLNA destination guard when a
// Recently Played entry recorded from a receiver cast is launched. The entry
// stores the renderer's raw origin URL, so opening it through the ordinary
// playback path would skip the guard that blocked loopback, link-local, IMDS,
// and DNS-rebinding destinations during the original cast.
func (a *app) guardDLNAHistoryReplayChannel(ch model.Channel) (model.Channel, bool) {
	if a == nil || ch == nil || !dlnaChannelHasCastProvenance(ch) {
		return ch, true
	}
	raw := strings.TrimSpace(ch[model.KeyURL])
	if raw == "" {
		return ch, false
	}
	if a.dlnaRecv != nil && a.dlnaRecv.OwnsUploadedMediaURL(raw) {
		return ch, true
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Opaque != "" {
		a.setNotice(a.locText("播放失败")+": "+redactDisplayURL(raw), true)
		return ch, false
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "http" && scheme != "https" {
		if !dlnaNonHTTPTargetAllowed(parsed) {
			a.setNotice(a.locText("播放失败")+": "+redactDisplayURL(raw), true)
			return ch, false
		}
		return ch, true
	}
	host := parsed.Hostname()
	if host == "" {
		a.setNotice(a.locText("播放失败")+": "+redactDisplayURL(raw), true)
		return ch, false
	}
	if dlnaHostIsLoopback(host) {
		if dlnaGuardLoopbackPlayURL(raw) && !a.ownsDLNAGuardProxyURL(raw) {
			a.setNotice(a.locText("播放失败")+": "+redactDisplayURL(raw), true)
			return ch, false
		}
		return ch, true
	}
	allowPrivateLAN := dlnaHostIsPrivateLAN(host)
	if !allowPrivateLAN {
		allowPrivateLAN = dlnaPrivateLANHostAllowed(host)
	}
	if !dlnaDestinationURLAllowed(parsed, allowPrivateLAN) {
		a.setNotice(a.locText("播放失败")+": "+redactDisplayURL(raw), true)
		return ch, false
	}
	guarded, proxyErr := a.ensureDLNAGuardProxyURL(a.dlnaRecvGen, raw)
	if proxyErr != nil || guarded == "" {
		a.setNotice(a.locText("播放失败")+": "+redactDisplayURL(raw), true)
		return ch, false
	}
	cp := ch.Clone()
	cp[model.KeyURL] = guarded
	cp[keyDLNAReceivedHistory] = "1"
	cp.RecomputeKey()
	return cp, true
}

// recordRecentlyPlayed persists a channel visit when showRecently or playback history is active.
// Playback starts from the Player, Quick Play and Scan windows too, so the Channels page, which
// lists 最近播放, is asked to repaint.
func (a *app) recordRecentlyPlayed(cfgID string, ch model.Channel) {
	if a.isShuttingDown() || a.storeRestorePending.Load() {
		return
	}
	expectedEpoch := a.storeEpoch.Load()
	db := a.store
	if db != nil {
		// History recording must never wait for a restore on the UI thread or overwrite
		// freshly restored rows during the commit→reload gap (storeRestorePending).
		if !a.storeRestoreMu.TryRLock() {
			return
		}
		if a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
			a.storeRestoreMu.RUnlock()
			return
		}
		if !a.beginStoreWrite() {
			a.storeRestoreMu.RUnlock()
			return
		}
		defer func() {
			a.storeRestoreMu.RUnlock()
			a.endStoreWrite()
		}()
	}
	cfg := a.findConfigByID(cfgID)
	ch = a.sanitizeDLNARecentlyPlayedChannel(ch)
	ch = source.SnapshotChannelWithSource(ch, cfg)
	if cfg != nil && cfgID != "" {
		cfg.LastPlay = ch.Clone()
		if db != nil {
			_ = db.UpdateConfigLastPlay(cfgID, ch)
		}
	}
	maxCount := int(a.settings.recentlyMax)
	if maxCount < 1 {
		maxCount = 10
	}
	if db != nil {
		if err := db.RecordRecentlyPlayed(cfgID, ch, maxCount); err == nil {
			if list, listErr := db.ListRecentlyPlayed(maxCount); listErr == nil {
				a.recentPlayed = list
				a.invalidateOtherWindows()
				return
			}
		}
	}
	// In-memory fallback.
	cp := ch.Clone()
	key := cp.RecomputeKey()
	legacyKeys := cp.LegacyStalkerHistoryKeys()
	a.recentPlayed = slices.DeleteFunc(a.recentPlayed, func(r model.RecentlyPlay) bool {
		return r.Key == key || (r.ConfigID == cfgID && slices.Contains(legacyKeys, r.Key))
	})
	a.recentPlayed = append([]model.RecentlyPlay{{Key: key, ConfigID: cfgID, Channel: cp}}, a.recentPlayed...)
	if len(a.recentPlayed) > maxCount {
		a.recentPlayed = a.recentPlayed[:maxCount]
	}
	a.invalidateOtherWindows()
}

// deleteChannelFromConfig atomically removes one channel entry from a writable config via SQLite CAS.
func (a *app) deleteChannelFromConfig(cfgID, entryID string) error {
	return a.batchDeleteChannelsFromConfig(cfgID, map[string]bool{entryID: true})
}

// batchDeleteChannelsFromConfig atomically removes all matching entryIDs from a writable config.
func (a *app) batchDeleteChannelsFromConfig(cfgID string, entryIDs map[string]bool) error {
	return a.applyChannelBatchMutation(cfgID, entryIDs, "仅本地配置和空白配置支持删除频道", func(cp *model.Config) int {
		before := len(cp.Channels)
		cp.Channels = slices.DeleteFunc(cp.Channels, func(ch model.Channel) bool {
			return entryIDs[ch.EntryID()]
		})
		return before - len(cp.Channels)
	}, func(removed int) {
		a.setNotice(fmt.Sprintf(a.locText("已删除 %d 个频道"), removed), false)
	})
}

// batchMoveChannelsGroup atomically moves selected channels to targetGroup via SQLite CAS.
func (a *app) batchMoveChannelsGroup(cfgID string, entryIDs map[string]bool, targetGroup string) error {
	// Keep line breaks for validation, even at the edges of the input.
	targetGroup = strings.TrimFunc(targetGroup, func(r rune) bool {
		return r != '\r' && r != '\n' && unicode.IsSpace(r)
	})
	if targetGroup == "" {
		targetGroup = model.DefaultUncategorizedGroup
	}
	// The built-in uncategorized group is a valid destination for existing channels.
	if targetGroup != model.DefaultUncategorizedGroup {
		if err := validateNewCategoryName(targetGroup); err != nil {
			return err
		}
	}
	selectionRev := a.batchSelectionRev
	return a.applyChannelBatchMutation(cfgID, entryIDs, "仅本地配置和空白配置支持批量移动分组", func(cp *model.Config) int {
		moved := 0
		for _, ch := range cp.Channels {
			if entryIDs[ch.EntryID()] {
				ch[model.KeyGroupTitle] = targetGroup
				moved++
			}
		}
		return moved
	}, func(moved int) {
		if a.activeConfigID == cfgID && a.batchSelectionRev == selectionRev {
			a.clearBatchSelection()
		}
		a.setNotice(fmt.Sprintf(a.locText("已将 %d 个频道移动到「%s」"), moved, targetGroup), false)
	})
}

func (a *app) applyChannelBatchMutation(cfgID string, entryIDs map[string]bool, unsupported string, change func(*model.Config) int, done func(int)) error {
	if len(entryIDs) == 0 {
		return nil
	}
	cfg := a.findConfigByID(cfgID)
	if cfg == nil {
		return errors.New("目标配置不存在")
	}
	if !isConfigWritable(cfg) {
		return errors.New(unsupported)
	}
	count := 0
	mutate := func(cp *model.Config) error {
		count = change(cp)
		if count == 0 {
			return errChannelsUnchanged
		}
		cp.CategoryList = model.MergeCategoriesPreservingExisting(cp.CategoryList, cp.Channels)
		cp.NormalizeDefaults()
		return nil
	}
	if a.store != nil && a.hasDispatcher() {
		a.mutateStoredChannels(cfgID, mutate, func(*model.Config) { done(count) }, channelMutationNotice{readOnly: unsupported})
		return nil
	}
	err := a.commitConfigMutationCAS(cfg, mutate)
	if errors.Is(err, errChannelsUnchanged) {
		return nil
	}
	if err == nil {
		done(count)
	}
	return err
}

// channelMoveTarget returns the index in cfg.Channels of the channel listed directly above
// (delta < 0) or below (delta > 0) the channel at idx on the channels page, or -1 when idx is
// out of range or already the first/last listed channel. Channels hidden by
// cfg.BanCategoryList are stepped over: swapping with one of them changes nothing on screen.
func channelMoveTarget(cfg *model.Config, idx, delta int) int {
	if cfg == nil || idx < 0 || idx >= len(cfg.Channels) || delta == 0 {
		return -1
	}
	step := 1
	if delta < 0 {
		step = -1
	}
	if len(cfg.BanCategoryList) == 0 {
		if target := idx + step; target >= 0 && target < len(cfg.Channels) {
			return target
		}
		return -1
	}
	var bannedSet map[string]struct{}
	for i := idx + step; i >= 0 && i < len(cfg.Channels); i += step {
		grp := cfg.Channels[i].Group()
		if bannedSet != nil {
			if _, banned := bannedSet[grp]; !banned {
				return i
			}
			continue
		}
		if !slices.Contains(cfg.BanCategoryList, grp) {
			return i
		}
		if len(cfg.BanCategoryList) > 4 {
			bannedSet = make(map[string]struct{}, len(cfg.BanCategoryList))
			for _, b := range cfg.BanCategoryList {
				bannedSet[b] = struct{}{}
			}
		}
	}
	return -1
}

const (
	channelOrderReadOnly    = "仅本地配置和空白配置支持调整频道顺序"
	channelOrderErrorPrefix = "调整频道顺序失败："
)

// moveChannelOrderInConfig atomically swaps a channel up/down by delta inside a writable config via SQLite CAS.
// The swap partner is the channel listed next to it, stepping over channels hidden by banned categories.
// Every window that lists the config's channels is asked to repaint.
func (a *app) moveChannelOrderInConfig(cfgID, entryID string, delta int) error {
	if delta == 0 || strings.TrimSpace(entryID) == "" {
		return nil
	}
	cfg := a.findConfigByID(cfgID)
	if cfg == nil {
		return errors.New("目标配置不存在")
	}
	if !isConfigWritable(cfg) {
		return errors.New(channelOrderReadOnly)
	}
	if !a.canReorderHomeChannels(cfg) {
		return nil
	}
	move := func(cp *model.Config) error {
		if !isConfigWritable(cp) {
			return errors.New(channelOrderReadOnly)
		}
		idx := slices.IndexFunc(cp.Channels, func(ch model.Channel) bool { return ch.EntryID() == entryID })
		target := channelMoveTarget(cp, idx, delta)
		if target < 0 {
			return errChannelsUnchanged
		}
		cp.Channels[idx], cp.Channels[target] = cp.Channels[target], cp.Channels[idx]
		return nil
	}
	if a.store != nil && a.hasDispatcher() {
		a.mutateStoredChannels(cfgID, move, nil, channelMutationNotice{readOnly: channelOrderReadOnly, errorPrefix: channelOrderErrorPrefix})
		return nil
	}
	err := a.commitConfigMutationCAS(cfg, func(cp *model.Config) error {
		if err := move(cp); err != nil {
			return err
		}
		cp.NormalizeDefaults()
		return nil
	})
	if errors.Is(err, errChannelsUnchanged) {
		return nil
	}
	return err
}

// pinChannelToTopInConfig atomically moves a channel to the top of the visible list
// inside a writable config via SQLite CAS, preserving relative order of all other channels
// and keeping hidden banned-category channels before the first visible entry undisturbed.
func (a *app) pinChannelToTopInConfig(cfgID, entryID string) error {
	entryID = strings.TrimSpace(entryID)
	if entryID == "" {
		return nil
	}
	if a.storeRestorePending.Load() {
		a.noticeChannelStoreWriteRefusal(errStoreRestorePending)
		return errStoreRestorePending
	}
	cfg := a.findConfigByID(cfgID)
	if cfg == nil {
		return errors.New("目标配置不存在")
	}
	if !isConfigWritable(cfg) {
		return errors.New(channelOrderReadOnly)
	}
	if !a.canReorderHomeChannels(cfg) {
		return nil
	}
	pin := func(cp *model.Config) error {
		if !isConfigWritable(cp) {
			return errors.New(channelOrderReadOnly)
		}
		idx := slices.IndexFunc(cp.Channels, func(ch model.Channel) bool { return ch.EntryID() == entryID })
		if idx <= 0 {
			return errChannelsUnchanged
		}
		firstVisible := 0
		if len(cp.BanCategoryList) > 0 {
			bannedSet := make(map[string]struct{}, len(cp.BanCategoryList))
			for _, b := range cp.BanCategoryList {
				bannedSet[b] = struct{}{}
			}
			for firstVisible < len(cp.Channels) {
				if _, banned := bannedSet[cp.Channels[firstVisible].Group()]; !banned {
					break
				}
				firstVisible++
			}
		}
		if firstVisible >= len(cp.Channels) {
			firstVisible = 0
		}
		if idx <= firstVisible {
			return errChannelsUnchanged
		}
		cp.Channels = moveIndicesBefore(cp.Channels, []int{idx}, firstVisible)
		return nil
	}
	if a.store != nil && a.hasDispatcher() {
		a.mutateStoredChannels(cfgID, pin, nil, channelMutationNotice{readOnly: channelOrderReadOnly, errorPrefix: channelOrderErrorPrefix})
		return nil
	}
	finish, err := a.beginRestoreGuardedUIStoreWrite(channelOrderErrorPrefix)
	if err != nil {
		a.noticeChannelStoreWriteRefusal(err)
		return err
	}
	defer finish()
	err = a.commitConfigMutationCAS(cfg, func(cp *model.Config) error {
		if err := pin(cp); err != nil {
			return err
		}
		cp.NormalizeDefaults()
		return nil
	})
	if errors.Is(err, errChannelsUnchanged) {
		return nil
	}
	return err
}

func (a *app) exportSelectedChannelsM3UAsync(cfg *model.Config, channels []model.Channel) {
	if len(channels) == 0 {
		a.setNotice(a.locText("请先选择要导出的频道"), false)
		return
	}
	clones := make([]model.Channel, len(channels))
	for i, ch := range channels {
		clones[i] = ch.Clone()
	}
	cpCfg := shallowCloneConfig(cfg)
	// Resolve every save dialog string (title, default filename, filter name) on the UI thread:
	// the worker must not read a.settings while the user can change the language or reset
	// Settings.
	dialog := a.captureM3UExportDialog("导出选中频道 M3U", "选中频道.m3u")
	a.runExportSelectedChannelsM3U(a.baseContext(), a.exportRequestSnapshot(), a.mainWindow(), dialog.title, cpCfg, clones, dialog)
}

// runExportSelectedChannelsM3U writes clones to the path chosen by a save dialog on its own
// goroutine. Everything it reads is passed in: the localized dialog scope and the snapshots were
// taken on the UI thread, so the worker never touches a.settings. dialogs carries the save
// dialog's strings; a caller that supplies none keeps just the title argument.
func (a *app) runExportSelectedChannelsM3U(ctx context.Context, requests *app, win *mygo.Window, title string, cpCfg *model.Config, clones []model.Channel, dialogs ...m3uExportDialog) {
	dialog := m3uExportDialog{title: title}
	if len(dialogs) > 0 {
		dialog = dialogs[0]
	}
	go func() {
		if requests != nil {
			defer requests.closeDetachedSnapshotClients()
			defer requests.closePooledProxyClients(true)
		}
		outPath := a.saveM3UExportPath(win, dialog)
		if strings.TrimSpace(outPath) == "" {
			return
		}
		content, exported, skipped, exportErr := requests.buildExportM3U(ctx, cpCfg, clones, nil, nil)
		a.writeM3UExport(outPath, content, exported, skipped, exportErr)
	}()
}

// configShownOnConfigsPage reports whether cfg is listed on the configs page right now:
// archived configs are only listed while they are expanded, and anything not matching the
// config search box is filtered out.
func (a *app) configShownOnConfigsPage(cfg *model.Config) bool {
	return configMatchesPage(cfg, a.showArchivedConfigs, normalizedChannelQuery(a.cfgSearchQuery))
}

func configMatchesPage(cfg *model.Config, showArchived bool, query string) bool {
	return (!cfg.Archive || showArchived) && (query == "" ||
		strings.Contains(strings.ToLower(cfg.DisplayTitle()), query) ||
		strings.Contains(strings.ToLower(cfg.RemoteURL), query))
}

// configMoveTarget returns the index in a.configs of the config listed directly above
// (delta < 0) or below (delta > 0) the config id on the configs page, or -1 when id is
// unknown or already the first/last listed config.
func (a *app) configMoveTarget(id string, delta int) int {
	idx := slices.IndexFunc(a.configs, func(c *model.Config) bool { return c.ID == id })
	if idx < 0 || delta == 0 {
		return -1
	}
	step := 1
	if delta < 0 {
		step = -1
	}
	for i := idx + step; i >= 0 && i < len(a.configs); i += step {
		if a.configShownOnConfigsPage(a.configs[i]) {
			return i
		}
	}
	return -1
}

// moveConfigOrder shifts a config up/down in a.configs and persists seq to SQLite. The swap
// partner is the config listed next to it on the configs page, so rows hidden from that page
// (collapsed archived configs, configs filtered out by the search box) are stepped over
// instead of silently swapped with.
func (a *app) moveConfigOrder(id string, delta int) {
	target := a.configMoveTarget(id, delta)
	if target < 0 {
		return
	}
	idx := slices.IndexFunc(a.configs, func(c *model.Config) bool { return c.ID == id })
	next := slices.Clone(a.configs)
	next[idx], next[target] = next[target], next[idx]
	ids := make([]string, len(next))
	for i, c := range next {
		ids[i] = c.ID
	}
	const errorPrefix = "保存配置排序失败："
	finish, err := a.beginUIStoreWrite(errorPrefix)
	if err != nil {
		return
	}
	defer finish()
	if a.store != nil {
		if err := a.store.ReorderConfigs(ids); err != nil {
			a.setNotice(a.locText(errorPrefix)+err.Error(), true)
			return
		}
	}
	a.setConfigs(next)
	for i, c := range a.configs {
		c.Seq = i
	}
	a.invalidateOtherWindows()
}

func (a *app) noticeChannelStoreWriteRefusal(err error) {
	if errors.Is(err, errStoreRestorePending) {
		msg := a.locText("正在导入...")
		// A mutator and its UI caller may both report the same refusal; keep the
		// standard notice single instead of stacking duplicate toasts.
		if n := len(a.pendingToasts); n > 0 && a.pendingToasts[n-1].Title == msg {
			a.invalidateOtherWindows()
			return
		}
		a.setNotice(msg, true)
		a.invalidateOtherWindows()
		return
	}
	// beginUIStoreWrite already reports restore refusals.
	if err.Error() == a.locText("应用正在退出") {
		a.setNotice(err.Error(), true)
	}
}

// beginRestoreGuardedUIStoreWrite admits a synchronous UI-thread store mutation
// only when no backup restore is pending. beginUIStoreWrite's TryRLock serializes
// against the import itself, but the commit→reload gap keeps storeRestorePending
// true while storeRestoreMu is unlocked; a mutation admitted there would copy the
// stale pre-restore in-memory snapshot over freshly restored rows. The pending flag
// is re-read under the read lock (the same ordering recordRecentlyPlayed uses), so
// a restore that starts mid-check either already published the flag or blocks on
// the write lock until this mutation finishes.
func (a *app) beginRestoreGuardedUIStoreWrite(busyPrefix string) (func(), error) {
	if a == nil || a.storeRestorePending.Load() {
		return nil, errStoreRestorePending
	}
	if a.store == nil {
		return func() {}, nil
	}
	expectedEpoch := a.storeEpoch.Load()
	finish, err := a.beginUIStoreWrite(busyPrefix)
	if err != nil {
		return nil, err
	}
	if a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
		finish()
		return nil, errStoreRestorePending
	}
	return finish, nil
}

// moveFavoriteOrder shifts a favorite up/down and persists seq to SQLite.
// Every window that marks channels as favorites is asked to repaint.
func (a *app) moveFavoriteOrder(key string, delta int) {
	if delta == 0 {
		return
	}
	a.persistFavoriteOrder(func(current []model.Favorite) []model.Favorite {
		idx := slices.IndexFunc(current, func(f model.Favorite) bool { return f.Key == key })
		target := idx + delta
		if idx < 0 || target < 0 || target >= len(current) {
			return current
		}
		next := slices.Clone(current)
		next[idx], next[target] = next[target], next[idx]
		return next
	})
}

// persistFavoriteOrder applies a reorder to the latest list on the same FIFO
// worker as toggles and deletes, then publishes the committed order on the UI thread.
func (a *app) persistFavoriteOrder(reorder func([]model.Favorite) []model.Favorite) bool {
	const errorPrefix = "保存收藏排序失败："
	write := func(st *store.Store, current []model.Favorite) ([]model.Favorite, error) {
		next := reorder(current)
		if sameOrder(next, current, func(f model.Favorite) string { return f.Key }) {
			return nil, nil
		}
		if st != nil {
			keys := make([]string, len(next))
			for i, fav := range next {
				keys[i] = fav.Key
			}
			if err := st.ReorderFavorites(keys); err != nil {
				return nil, err
			}
		}
		for i := range next {
			next[i].Seq = i
		}
		return next, nil
	}
	publish := func(next []model.Favorite, err error) bool {
		if err != nil {
			a.setNotice(a.locText(errorPrefix)+err.Error(), true)
			return false
		}
		if next == nil {
			return false
		}
		a.favorites = next
		a.rebuildFavoriteIndex()
		a.favoritesRev++
		a.invalidateOtherWindows()
		return true
	}
	if a.store != nil && a.hasDispatcher() {
		if a.storeRestorePending.Load() {
			a.noticeChannelStoreWriteRefusal(errStoreRestorePending)
			return false
		}
		a.runSerializedStoreMutation(func(st *store.Store) func() {
			current, err := st.ListFavorites()
			var next []model.Favorite
			if err == nil {
				next, err = write(st, current)
			}
			return func() { publish(next, err) }
		})
		return true
	}
	finish, err := a.beginRestoreGuardedUIStoreWrite(errorPrefix)
	if err != nil {
		a.noticeChannelStoreWriteRefusal(err)
		return false
	}
	defer finish()
	return publish(write(a.store, a.favorites))
}

// pinFavoriteToTop moves a favorite to index 0 while preserving the relative order of all
// other favorites and persists seq to SQLite.
func (a *app) pinFavoriteToTop(key string) {
	a.persistFavoriteOrder(func(current []model.Favorite) []model.Favorite {
		idx := slices.IndexFunc(current, func(f model.Favorite) bool { return f.Key == key })
		if idx <= 0 {
			return current
		}
		return moveIndicesBefore(current, []int{idx}, 0)
	})
}

// moveIndicesBefore returns list with the items at positions from moved together, keeping
// their relative order, to just before position to of the original list (to == len(list) is
// the end). Out-of-range and duplicate positions are ignored.
func moveIndicesBefore[T any](list []T, from []int, to int) []T {
	n := len(list)
	if n == 0 || len(from) == 0 {
		return list
	}
	moved := make(map[int]bool, len(from))
	for _, idx := range from {
		if idx >= 0 && idx < n {
			moved[idx] = true
		}
	}
	if len(moved) == 0 {
		return list
	}
	to = max(0, min(to, n))
	moving := make([]T, 0, len(moved))
	insertAt := to
	for i := range list {
		if !moved[i] {
			continue
		}
		moving = append(moving, list[i])
		if i < to {
			insertAt--
		}
	}
	out := make([]T, 0, n)
	inserted, pos := false, 0
	for i := range list {
		if !inserted && pos == insertAt {
			out = append(out, moving...)
			inserted = true
		}
		if moved[i] {
			continue
		}
		out = append(out, list[i])
		pos++
	}
	if !inserted {
		out = append(out, moving...)
	}
	return out
}

// sameOrder reports whether a and b list the same ids, in the same order.
func sameOrder[T any](a, b []T, id func(T) string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if id(a[i]) != id(b[i]) {
			return false
		}
	}
	return true
}

// reorderListedItems applies a drag on the channels or favorites grid: from are the listed
// positions dragged together and to is the listed position they go before (len(items) is the
// end). The listed positions are mapped back to the persisted order, so channels hidden by a
// banned category keep their places around the dragged ones.
func (a *app) reorderListedItems(cfgID string, items []model.Channel, isFavList bool, from []int, to int) {
	if isFavList {
		a.reorderListedFavorites(items, from, to)
		return
	}
	a.reorderListedChannels(cfgID, items, from, to)
}

// batchDeleteFavorites removes every favorite whose key is in keys from SQLite first,
// leaving in-memory state untouched on persistence error, then updates a.favorites,
// a.favoriteKeys, a.favoritesRev, clears a.batchSelected, repaints other windows, and
// shows a toast.
func (a *app) batchDeleteFavorites(keys []string) error {
	keySet := make(map[string]bool, len(keys))
	cleanKeys := make([]string, 0, len(keys))
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" || keySet[k] {
			continue
		}
		keySet[k] = true
		cleanKeys = append(cleanKeys, k)
	}
	if len(cleanKeys) == 0 {
		return nil
	}
	const errorPrefix = "批量删除收藏失败："
	if a.store != nil && a.hasDispatcher() {
		if a.storeRestorePending.Load() {
			return errStoreRestorePending
		}
		a.runSerializedStoreMutation(func(st *store.Store) func() {
			deleted, err := st.DeleteFavorites(cleanKeys)
			return func() {
				if err != nil {
					a.setNotice(a.locText(errorPrefix)+err.Error(), true)
					return
				}
				a.applyDeletedFavorites(keySet, deleted)
			}
		})
		return nil
	}
	finish, err := a.beginRestoreGuardedUIStoreWrite(errorPrefix)
	if err != nil {
		a.noticeChannelStoreWriteRefusal(err)
		return err
	}
	defer finish()
	var deleted int
	if a.store != nil {
		deleted, err = a.store.DeleteFavorites(cleanKeys)
		if err != nil {
			a.setNotice(a.locText(errorPrefix)+err.Error(), true)
			return err
		}
	}
	a.applyDeletedFavorites(keySet, deleted)
	return nil
}

func (a *app) applyDeletedFavorites(keySet map[string]bool, deleted int) {
	before := len(a.favorites)
	next := make([]model.Favorite, 0, len(a.favorites))
	for _, f := range a.favorites {
		if keySet[f.Key] {
			continue
		}
		next = append(next, f)
	}
	removed := before - len(next)
	if removed == 0 && deleted == 0 {
		a.clearBatchSelection()
		if len(a.favorites) == 0 {
			a.batchSelectMode = false
		}
		return
	}
	a.favorites = next
	a.rebuildFavoriteIndex()
	a.favoritesRev++
	a.clearBatchSelection()
	if len(a.favorites) == 0 {
		a.batchSelectMode = false
	}
	if a.favSelectedID != "" && keySet[a.favSelectedID] {
		a.favSelectedID = ""
	}
	if deleted > removed {
		removed = deleted
	}
	a.setNotice(fmt.Sprintf(a.locText("已取消收藏 %d 个频道"), removed), false)
	a.invalidateOtherWindows()
}

// reorderListedFavorites moves the favorites at the listed positions before listed position
// to, persisting the new seq order before mutating in-memory state so a SQLite error leaves
// memory and other windows untouched. The favorites page lists every favorite while its
// search box is empty; a drag is only wired then, and a listing of another length or order
// is refused so a filtered or mutated page can never scramble the full order.
func (a *app) reorderListedFavorites(listed []model.Channel, from []int, to int) bool {
	if len(from) == 0 || len(a.favorites) == 0 || to < 0 || to > len(listed) {
		return false
	}
	if len(listed) != len(a.favorites) {
		return false
	}
	for i := range listed {
		if itemSelectionID(listed[i], true) != a.favorites[i].Key {
			return false
		}
	}
	if sameOrder(moveIndicesBefore(a.favorites, from, to), a.favorites, func(f model.Favorite) string { return f.Key }) {
		return false
	}
	moved := make(map[string]bool, len(from))
	for _, idx := range from {
		if idx >= 0 && idx < len(listed) {
			moved[a.favorites[idx].Key] = true
		}
	}
	// Store the drop location by key so an earlier queued toggle or delete can
	// change row positions without redirecting the drag to another favorite.
	var anchors []string
	for _, fav := range a.favorites[to:] {
		if !moved[fav.Key] {
			anchors = append(anchors, fav.Key)
		}
	}
	return a.persistFavoriteOrder(func(current []model.Favorite) []model.Favorite {
		positions := make(map[string]int, len(current))
		selected := make([]int, 0, len(moved))
		for i, fav := range current {
			positions[fav.Key] = i
			if moved[fav.Key] {
				selected = append(selected, i)
			}
		}
		target := len(current)
		for _, key := range anchors {
			if i, ok := positions[key]; ok {
				target = i
				break
			}
		}
		return moveIndicesBefore(current, selected, target)
	})
}

// reorderListedChannels moves the listed channels at positions from before listed position to
// inside a writable config, persisting the new order with SQLite CAS as the 上移/下移 menu does.
// The listed positions are mapped to the config's channels by entry id, so channels hidden by a
// banned category keep their relative places.
func (a *app) reorderListedChannels(cfgID string, listed []model.Channel, from []int, to int) bool {
	if len(listed) == 0 || len(from) == 0 || to < 0 || to > len(listed) {
		return false
	}
	movedIDs := make(map[string]bool, len(from))
	for _, idx := range from {
		if idx >= 0 && idx < len(listed) {
			movedIDs[listed[idx].EntryID()] = true
		}
	}
	if len(movedIDs) == 0 {
		return false
	}
	// A drag that does not change the listed order must not reshuffle the channels the
	// page hides: the visible result would be identical while a banned category's channels
	// silently crossed the dragged ones.
	if sameOrder(moveIndicesBefore(listed, from, to), listed, func(ch model.Channel) string { return ch.EntryID() }) {
		return false
	}
	// Anchoring by entry id survives a CAS reload; dropping past the last listed channel
	// anchors just after it, so channels hidden below it stay below.
	anchorID := listed[min(to, len(listed)-1)].EntryID()
	afterLast := to >= len(listed)
	cur := a.findConfigByID(cfgID)
	if cur == nil || !isConfigWritable(cur) {
		return false
	}
	moveListedChannels := func(cp *model.Config) bool {
		fullFrom := make([]int, 0, len(movedIDs))
		anchorIdx := -1
		for i, ch := range cp.Channels {
			id := ch.EntryID()
			if movedIDs[id] {
				fullFrom = append(fullFrom, i)
			}
			if id == anchorID {
				anchorIdx = i
			}
		}
		if len(fullFrom) == 0 {
			return false
		}
		if anchorIdx < 0 {
			// If a concurrent change removed the visible drop anchor (even when dropping
			// after the last visible item), abort cleanly rather than appending past hidden
			// tail rows.
			return false
		}
		anchor := anchorIdx
		if afterLast {
			anchor++
		}
		next := moveIndicesBefore(cp.Channels, fullFrom, anchor)
		if sameOrder(next, cp.Channels, func(ch model.Channel) string { return ch.EntryID() }) {
			return false
		}
		cp.Channels = next
		return true
	}
	if a.store != nil && a.hasDispatcher() {
		a.mutateStoredChannels(cfgID, func(cfg *model.Config) error {
			if !moveListedChannels(cfg) {
				return errChannelsUnchanged
			}
			return nil
		}, nil, channelMutationNotice{readOnly: channelOrderReadOnly, errorPrefix: channelOrderErrorPrefix})
		return true
	}
	finish, err := a.beginUIStoreWrite(channelOrderErrorPrefix)
	if err != nil {
		a.noticeChannelStoreWriteRefusal(err)
		return false
	}
	defer finish()
	reloaded := false
	invalidated := false
	defer func() {
		if reloaded && !invalidated {
			a.invalidateOtherWindows()
		}
	}()
	const maxAttempts = 4
	for range maxAttempts {
		cp := shallowCloneConfig(cur)
		if !moveListedChannels(cp) {
			return false
		}
		cp.NormalizeDefaults()

		if a.store == nil {
			cp.Selected = cur.Selected
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.invalidateOtherWindows()
			invalidated = true
			return true
		}
		prep, err := store.PrepareConfigSaveNormalized(cp)
		if err != nil {
			a.setNotice(a.locText(channelOrderErrorPrefix)+channelStoreErrorText(a.settings.language, err), true)
			return false
		}
		newRev, err := a.store.SavePreparedConfigCAS(prep, cur.Rev)
		if err == nil {
			cp.Selected = cur.Selected
			cp.Rev = newRev
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.invalidateOtherWindows()
			invalidated = true
			return true
		}
		if !errors.Is(err, store.ErrConfigConflict) {
			a.setNotice(a.locText(channelOrderErrorPrefix)+channelStoreErrorText(a.settings.language, err), true)
			return false
		}
		fresh, getErr := a.store.GetConfig(cur.ID)
		if getErr != nil {
			a.setNotice(a.locText(channelOrderErrorPrefix)+getErr.Error(), true)
			return false
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cur.Selected
		*cur = *fresh
		a.bumpConfigRev(cur.ID)
		reloaded = true
		if !isConfigWritable(cur) {
			return false
		}
	}
	a.setNotice(a.locText(channelOrderErrorPrefix)+channelStoreErrorText(a.settings.language, store.ErrConfigConflict), true)
	return false
}

// reorderListedConfigs moves the configs at the listed positions before listed position to,
// persisting the new seq order before mutating in-memory state so a SQLite error leaves
// a.configs, Seq, and other windows untouched. Configs the page hides (archived ones, ones a
// search filtered out) keep their places, as 上移/下移 step over them.
func (a *app) reorderListedConfigs(listed []*model.Config, from []int, to int) bool {
	if len(listed) == 0 || len(from) == 0 || len(a.configs) == 0 || to < 0 || to > len(listed) {
		return false
	}
	fullOf := func(id string) int {
		return slices.IndexFunc(a.configs, func(c *model.Config) bool { return c.ID == id })
	}
	movedIDs := make([]string, 0, len(from))
	for _, idx := range from {
		if idx >= 0 && idx < len(listed) && listed[idx] != nil {
			movedIDs = append(movedIDs, listed[idx].ID)
		}
	}
	if len(movedIDs) == 0 {
		return false
	}
	// As with channels, a drag that leaves the listed order as it was must not reorder the
	// archived or searched-out configs it passed over.
	if sameOrder(moveIndicesBefore(listed, from, to), listed, func(cfg *model.Config) string { return cfg.ID }) {
		return false
	}
	anchorID := listed[min(to, len(listed)-1)].ID
	anchorIdx := fullOf(anchorID)
	if anchorIdx < 0 {
		return false
	}
	anchor := anchorIdx
	if to >= len(listed) {
		anchor++
	}
	fullFrom := make([]int, 0, len(movedIDs))
	for _, id := range movedIDs {
		if i := fullOf(id); i >= 0 {
			fullFrom = append(fullFrom, i)
		}
	}
	if len(fullFrom) == 0 {
		return false
	}
	slices.Sort(fullFrom)
	next := moveIndicesBefore(a.configs, fullFrom, anchor)
	if sameOrder(next, a.configs, func(c *model.Config) string { return c.ID }) {
		return false
	}
	ids := make([]string, len(next))
	for i, cfg := range next {
		ids[i] = cfg.ID
	}
	const errorPrefix = "保存配置排序失败："
	finish, err := a.beginUIStoreWrite(errorPrefix)
	if err != nil {
		return false
	}
	defer finish()
	if a.store != nil {
		if err := a.store.ReorderConfigs(ids); err != nil {
			a.setNotice(a.locText(errorPrefix)+err.Error(), true)
			return false
		}
	}
	a.setConfigs(next)
	for i, cfg := range a.configs {
		cfg.Seq = i
	}
	a.invalidateOtherWindows()
	return true
}

// beginChannelGridSelection returns the grid's multi-selection for the listed channels when
// batch mode is on, preloaded from a.batchSelected so the grid draws the chosen cells. With the
// Selection set the grid itself handles Cmd-click, Shift-click, Shift with the arrows and Cmd+A;
// the play buttons and checkboxes of a cell update the same Selection (channelGridToggle), so
// the two never disagree. It returns nil, leaving the grid without multi-selection, otherwise.
//
// Unchanged selection and projection revisions let repaint frames reuse the
// Selection without allocating a map or walking the listed channels.
func (a *app) beginChannelGridSelection(gs *ui.GridState, items []model.Channel, isFavList, enabled bool) *ui.Selection[string] {
	if gs == nil {
		return nil
	}
	extra := a.pagesExtra()
	if !enabled {
		gs.Selection = nil
		if extra.gridSelections != nil {
			delete(extra.gridSelections, gs)
		}
		return nil
	}
	projRev := extra.homeProj.rev
	if isFavList {
		projRev = extra.favProj.rev
	}
	if cached, ok := extra.gridSelections[gs]; ok && cached.sel != nil &&
		cached.selectionRev == a.batchSelectionRev && cached.projRev == projRev &&
		cached.count == len(items) && cached.selected == len(a.batchSelected) {
		gs.Selection = cached.sel
		return cached.sel
	}
	sel := &ui.Selection[string]{}
	for i := range items {
		if !a.batchSelected[itemSelectionID(items[i], isFavList)] {
			continue
		}
		if key, ok := gs.Key(i).(string); ok {
			sel.Add(key)
		}
	}
	gs.Selection = sel
	if extra.gridSelections == nil {
		extra.gridSelections = make(map[*ui.GridState]pagesGridSelectionCache)
	}
	extra.gridSelections[gs] = pagesGridSelectionCache{
		sel: sel, selectionRev: a.batchSelectionRev, projRev: projRev, count: len(items), selected: len(a.batchSelected),
	}
	return sel
}

// applyChannelGridSelection writes the grid's selection back into a.batchSelected. Only the
// listed channels are touched: a channel hidden by a search, the category filter or a banned
// category keeps the selection that the batch bar leaves out of 移动分组 and 删除选中 anyway.
func (a *app) applyChannelGridSelection(sel *ui.Selection[string], gs *ui.GridState, items []model.Channel, isFavList bool) {
	if sel == nil {
		return
	}
	for i := range items {
		eid := itemSelectionID(items[i], isFavList)
		if key, ok := gs.Key(i).(string); ok && sel.Has(key) {
			a.setBatchSelected(eid, true)
		} else {
			a.setBatchSelected(eid, false)
		}
	}
	// The grid's selection is current now; remember the matching revision so the next
	// frame can keep reusing this Selection instead of rebuilding it.
	extra := a.pagesExtra()
	if cached, ok := extra.gridSelections[gs]; ok && cached.sel == sel {
		cached.selectionRev = a.batchSelectionRev
		cached.count = len(items)
		cached.selected = len(a.batchSelected)
		extra.gridSelections[gs] = cached
	}
}

// channelGridToggle toggles listed item i in the grid's Selection, reporting whether it did.
// Without a Selection, the caller falls back to toggling a.batchSelected itself.
func channelGridToggle(sel *ui.Selection[string], gs *ui.GridState, i int) bool {
	if sel == nil {
		return false
	}
	key, ok := gs.Key(i).(string)
	if !ok {
		return false
	}
	if sel.Has(key) {
		sel.Remove(key)
	} else {
		sel.Add(key)
	}
	return true
}

// channelGridSet chooses or unchoses listed item i in the grid's Selection.
func channelGridSet(sel *ui.Selection[string], gs *ui.GridState, i int, on bool) bool {
	if sel == nil {
		return false
	}
	key, ok := gs.Key(i).(string)
	if !ok {
		return false
	}
	if on {
		sel.Add(key)
	} else {
		sel.Remove(key)
	}
	return true
}

// toggleChannelGridSelection toggles listed item i of a batch selection, keeping a.batchSelected
// authoritative for the next frame when the grid has no Selection.
func (a *app) toggleChannelGridSelection(sel *ui.Selection[string], gs *ui.GridState, i int, eid string) {
	if channelGridToggle(sel, gs, i) {
		return
	}
	a.setBatchSelected(eid, !a.batchSelected[eid])
}

// setChannelGridSelection chooses or unchoses listed item i of a batch selection.
func (a *app) setChannelGridSelection(sel *ui.Selection[string], gs *ui.GridState, i int, eid string, on bool) {
	if channelGridSet(sel, gs, i, on) {
		return
	}
	a.setBatchSelected(eid, on)
}

// dragOrderGuard snapshots the rendered item ID order when a primary pointer press starts
// over a reorderable grid/list so a mid-drag refresh, insertion, deletion, or external
// reorder cannot cause MyGo's index-based Reorder callback to move the wrong item on drop.
// Immutable projection snapshots let the guard verify an unchanged drop in O(1).
type dragOrderGuard struct {
	renderedOrder []string
	renderedRev   uint64
	pressOrder    []string
	pressRev      uint64
	hasPressOrder bool
}

func dragOrderGuardState(c *ui.Context, key string) *dragOrderGuard {
	return ui.Local(c.Root(), key, func() dragOrderGuard {
		return dragOrderGuard{}
	})
}

// setRenderedWithRev registers an immutable ID slice (such as a projection's itemIDs) and
// its monotonic revision so observe records the snapshot in O(1) with zero allocations.
func (g *dragOrderGuard) setRenderedWithRev(order []string, rev uint64) {
	if g == nil {
		return
	}
	g.renderedOrder = order
	g.renderedRev = rev
}

func (g *dragOrderGuard) observe(ev ui.InputEvent) {
	if g == nil {
		return
	}
	if ev.Kind == ui.InputPointerDown && ev.Button == 0 {
		g.pressOrder = g.renderedOrder
		g.pressRev = g.renderedRev
		g.hasPressOrder = true
	}
}

func (g *dragOrderGuard) acceptDrop(currentOrder []string) bool {
	if g == nil || !g.hasPressOrder {
		return true
	}
	pressOrder := g.pressOrder
	pressRev := g.pressRev
	g.pressOrder = nil
	g.hasPressOrder = false
	if pressRev == g.renderedRev &&
		len(pressOrder) == len(currentOrder) && (len(pressOrder) == 0 || &pressOrder[0] == &currentOrder[0]) {
		return true
	}
	return slices.Equal(pressOrder, currentOrder)
}

// batchSessionState tracks batch-mode enter/exit transitions on the window root so exiting
// batch mode in any view or tab invalidates stored Shift-click anchors everywhere.
type batchSessionState struct {
	active bool
	gen    uint64
}

func syncBatchSession(c *ui.Context, active bool) uint64 {
	sess := ui.Local(c.Root(), "kankan:batch-session", func() batchSessionState {
		return batchSessionState{}
	})
	if sess.active != active {
		sess.active = active
		sess.gen++
	}
	return sess.gen
}

func clearChannelGridSelections(states ...*ui.GridState) {
	for _, gs := range states {
		if gs != nil {
			gs.Selection = nil
		}
	}
}

// channelGridBatchPivot tracks the last non-Shift anchor item by stable item ID (plus its
// batch-session generation) so Shift-click survives filtering, deletion, and reordering, and
// resets cleanly across batch-mode exits/re-entries.
type channelGridBatchPivot struct {
	anchorID   string
	sessionGen uint64
}

func channelGridPivotState(c *ui.Context, key string) *channelGridBatchPivot {
	return ui.Local(c.Root(), key, func() channelGridBatchPivot {
		return channelGridBatchPivot{}
	})
}

func prepareChannelGridBatchPivot(c *ui.Context, key string, gs *ui.GridState, batchMode bool) *channelGridBatchPivot {
	gen := syncBatchSession(c, batchMode)
	pivot := channelGridPivotState(c, key)
	if !batchMode || pivot.sessionGen != gen {
		pivot.anchorID = ""
		pivot.sessionGen = gen
	}
	if !batchMode && gs != nil {
		gs.Selection = nil
	}
	return pivot
}

// channelGridSelectAll selects every listed item in gs while leaving the Shift-click anchor
// untouched.
func channelGridSelectAll(sel *ui.Selection[string], gs *ui.GridState, n int) {
	if sel == nil || n <= 0 {
		return
	}
	for j := range n {
		if key, ok := gs.Key(j).(string); ok {
			sel.Add(key)
		}
	}
}

// channelGridSelectRange replaces sel with the inclusive range [min(from,to)..max(from,to)]
// of listed items in gs.
func channelGridSelectRange(sel *ui.Selection[string], gs *ui.GridState, n, from, to int) {
	if sel == nil || n <= 0 {
		return
	}
	if from < 0 || from >= n {
		from = to
	}
	if to < 0 || to >= n {
		return
	}
	lo, hi := min(from, to), max(from, to)
	sel.Clear()
	for j := lo; j <= hi; j++ {
		if key, ok := gs.Key(j).(string); ok {
			sel.Add(key)
		}
	}
}

// applyChannelBatchShiftRange resolves pivot.anchorID in the current visible items slice:
// if present at anchorIdx it selects [min(anchorIdx,targetIdx)..max(anchorIdx,targetIdx)],
// otherwise it treats targetIdx as the fresh anchor and selects only items[targetIdx].
func (a *app) applyChannelBatchShiftRange(
	sel *ui.Selection[string],
	gs *ui.GridState,
	pivot *channelGridBatchPivot,
	items []model.Channel,
	isFavList bool,
	targetIdx int,
) {
	if targetIdx < 0 || targetIdx >= len(items) {
		return
	}
	targetID := itemSelectionID(items[targetIdx], isFavList)
	anchorIdx := -1
	if pivot != nil && pivot.anchorID != "" {
		anchorIdx = findEntryIndex(items, pivot.anchorID, isFavList)
	}
	if anchorIdx < 0 {
		if pivot != nil {
			pivot.anchorID = targetID
		}
		if sel != nil {
			channelGridSelectRange(sel, gs, len(items), targetIdx, targetIdx)
		} else {
			a.setChannelGridSelection(sel, gs, targetIdx, targetID, true)
		}
		return
	}
	if sel != nil {
		channelGridSelectRange(sel, gs, len(items), anchorIdx, targetIdx)
	} else {
		a.setChannelGridSelection(sel, gs, targetIdx, targetID, true)
	}
}

// handleChannelBatchClick handles a click on a channel card/row/thumbnail button while batch
// mode is active: plain/Cmd clicks toggle item i and update the ID anchor, Shift-click selects
// [min(anchor,i)..max(anchor,i)] (or resets anchor to i if the old anchor is absent), and
// every click moves cursor and keyboard focus to GridView.
func (a *app) handleChannelBatchClick(
	c *ui.Context,
	sel *ui.Selection[string],
	gs *ui.GridState,
	pivot *channelGridBatchPivot,
	items []model.Channel,
	isFavList bool,
	selectedID *string,
	i int,
	eid string,
	mods ui.Modifiers,
) bool {
	if a.pagesExtra().consumeMarqueeClickSuppress() {
		// A drag-box selection just chose the cards under the pointer; the release click of
		// the card it started on must not toggle that card back out.
		*selectedID = eid
		gs.Focus(c)
		return false
	}
	if mods&ui.Shift != 0 {
		a.applyChannelBatchShiftRange(sel, gs, pivot, items, isFavList, i)
	} else {
		a.toggleChannelGridSelection(sel, gs, i, eid)
		if pivot != nil {
			pivot.anchorID = eid
		}
	}
	*selectedID = eid
	gs.Focus(c)
	return true
}

// handleChannelBatchCheckbox applies a batch checkbox toggle or Shift-click range extension,
// updating the per-grid ID anchor, selected cursor, and GridView keyboard focus.
func (a *app) handleChannelBatchCheckbox(
	c *ui.Context,
	sel *ui.Selection[string],
	gs *ui.GridState,
	pivot *channelGridBatchPivot,
	items []model.Channel,
	isFavList bool,
	selectedID *string,
	i int,
	eid string,
	checked bool,
	mods ui.Modifiers,
) {
	if mods&ui.Shift != 0 {
		a.applyChannelBatchShiftRange(sel, gs, pivot, items, isFavList, i)
	} else {
		a.setChannelGridSelection(sel, gs, i, eid, checked)
		if pivot != nil {
			pivot.anchorID = eid
		}
	}
	*selectedID = eid
	gs.Focus(c)
}

// syncChannelBatchGridChange reconciles the per-grid ID anchor and Shift range after
// GridView processes a direct cell click or keyboard navigation. Because Cmd+A is handled
// explicitly via gv.Shortcut(ui.Cmd, ui.KeyA) before gv.Changed(), any non-Shift change here
// (including Cmd-clicking the last unselected cell) always updates anchorID to items[selIdx].
func (a *app) syncChannelBatchGridChange(
	c *ui.Context,
	sel *ui.Selection[string],
	gs *ui.GridState,
	pivot *channelGridBatchPivot,
	items []model.Channel,
	isFavList bool,
	selIdx int,
	batchMode bool,
) {
	if pivot == nil {
		return
	}
	if !batchMode || len(items) == 0 {
		pivot.anchorID = ""
		return
	}
	if selIdx < 0 || selIdx >= len(items) {
		return
	}
	mods := c.Modifiers()
	if mods&ui.Shift != 0 {
		a.applyChannelBatchShiftRange(sel, gs, pivot, items, isFavList, selIdx)
		return
	}
	pivot.anchorID = itemSelectionID(items[selIdx], isFavList)
}

// toggleBanCategory enables/disables a category on a Config and persists banCategoryList.
// Every window that lists the config's channels or categories is asked to repaint.
func (a *app) toggleBanCategory(cfg *model.Config, cat string) {
	if cfg == nil || cat == "" {
		return
	}
	const errorPrefix = "更新分类可见性失败："
	if a.store == nil {
		next := slices.Clone(cfg.BanCategoryList)
		if idx := slices.Index(next, cat); idx >= 0 {
			next = slices.Delete(next, idx, idx+1)
		} else {
			next = append(next, cat)
		}
		cfg.BanCategoryList = next
		a.bumpConfigRev(cfg.ID)
		if a.activeConfigID == cfg.ID && a.selectedFilter == cat && slices.Contains(next, cat) {
			a.selectedFilter = ""
		}
		a.invalidateOtherWindows()
		return
	}
	if a.storeRestorePending.Load() {
		a.noticeChannelStoreWriteRefusal(&storeRestorePendingError{message: a.locText("正在导入...")})
		return
	}
	cfgID := cfg.ID
	wasHydrated := a.channelsLoaded[cfgID]
	a.runSerializedStoreMutation(func(st *store.Store) func() {
		var (
			next   []string
			newRev int64
			fresh  *model.Config
			err    error
		)
		base, getErr := st.GetConfig(cfgID)
		if getErr != nil {
			err = getErr
		} else {
			base.NormalizeDefaults()
			next = slices.Clone(base.BanCategoryList)
			if idx := slices.Index(next, cat); idx >= 0 {
				next = slices.Delete(next, idx, idx+1)
			} else {
				next = append(next, cat)
			}
			newRev, err = st.UpdateConfigBanCategories(cfgID, next)
			if err == nil && wasHydrated && newRev != base.Rev+1 {
				if reloaded, rErr := st.GetConfig(cfgID); rErr == nil {
					reloaded.NormalizeDefaults()
					fresh = reloaded
				}
			} else if err == nil && wasHydrated {
				base.BanCategoryList = next
				base.Rev = newRev
				fresh = base
			}
		}
		return func() {
			if err != nil {
				a.setNotice(a.locText(errorPrefix)+err.Error(), true)
				return
			}
			cur := a.findConfigByID(cfgID)
			if cur == nil {
				return
			}
			if cur.Rev < newRev {
				if fresh != nil {
					fresh.Selected = cur.Selected
					fresh.Seq = cur.Seq
					*cur = *fresh
					a.markConfigChannelsLoaded(cfgID)
				} else if newRev != cur.Rev+1 {
					cur.BanCategoryList = next
					cur.Rev = newRev
					cur.Channels = nil
					delete(a.channelsLoaded, cfgID)
				} else {
					cur.BanCategoryList = next
					cur.Rev = newRev
				}
				a.bumpConfigRev(cfgID)
			}
			if a.activeConfigID == cfgID && a.selectedFilter == cat && slices.Contains(cur.BanCategoryList, cat) {
				a.selectedFilter = ""
			}
			a.invalidateOtherWindows()
		}
	})
}

type previewRefreshMode uint8

const (
	previewRefreshAll previewRefreshMode = iota
	previewRefreshMissing
	previewRefreshSelected
)

func (a *app) refreshAllPreviewsForActive() {
	if cfg := a.activeConfig(); cfg != nil {
		a.refreshListedPreviews(cfg, previewRefreshAll)
	}
}

func (a *app) refreshMissingPreviewsForActive() {
	if cfg := a.activeConfig(); cfg != nil {
		a.refreshListedPreviews(cfg, previewRefreshMissing)
	}
}

func (a *app) refreshAllPreviewsForFavorites() {
	a.refreshListedPreviews(nil, previewRefreshAll)
}

func (a *app) refreshMissingPreviewsForFavorites() {
	a.refreshListedPreviews(nil, previewRefreshMissing)
}

// refreshListedPreviews snapshots the Home or Favorites filters and scans the
// listed channels off the UI thread. A nil config selects Favorites, whose
// standalone channel snapshots already carry the source's network settings.
func (a *app) refreshListedPreviews(cfg *model.Config, mode previewRefreshMode) {
	if a.previewMgr == nil {
		return
	}
	if !a.settings.showPreview {
		a.setInfoNotice(a.locText("已在设置中关闭预览图"))
		return
	}
	if cfg != nil && cfg.NoPreview {
		a.setNotice(a.locText("当前配置已关闭预览图"), false)
		return
	}
	if mode != previewRefreshMissing && a.settings.listStyle == "简洁" {
		a.setInfoNotice(a.locText("当前为简洁视图，未展示预览图"))
		return
	}
	a.previewPaused = false
	target := a.beginManualPreviewRefresh(cfg)

	var selected map[string]bool
	selectionRev := a.batchSelectionRev
	if mode == previewRefreshSelected {
		selected = maps.Clone(a.batchSelected)
	}
	cfgSnap := shallowCloneConfig(cfg)
	var favorites []model.Favorite
	var filter, query, favGroup string
	var homeFilterMask uint8
	if cfg == nil {
		favorites = slices.Clone(a.favorites)
		favGroup = a.favGroupFilter
		query = normalizedChannelQuery(a.favSearchQuery)
	} else {
		filter = a.selectedFilter
		query = normalizedChannelQuery(a.searchQuery)
		homeFilterMask = a.pagesExtra().homeFilterMask
		if homeFilterMask != 0 {
			// Reuse the Home list's capability results as they exist at click
			// time. The worker can then scan the same immutable channel list.
			cfgSnap.Channels = a.homeChannelsProjection(cfg).items
		}
	}
	bitmapGen := a.thumbBitmapGen
	probeApp := a.snapshotProbeApp()
	mgr := probeApp.previewMgr
	ctx := a.baseContext()
	const maxBatch = 32
	type missingCandidate struct {
		ch  model.Channel
		key string
	}
	scan := func() {
		var banned map[string]bool
		count := len(favorites)
		if cfgSnap != nil {
			count = len(cfgSnap.Channels)
			banned = groupSet(cfgSnap.BanCategoryList)
		}
		var keys []string
		var missing []missingCandidate
		eligible := 0
		for i := 0; i < count; i++ {
			if ctx.Err() != nil {
				return
			}
			var ch model.Channel
			if cfgSnap == nil {
				ch = favorites[i].Channel
				if favGroup != "" && favoriteGroupBucket(ch) != favGroup {
					continue
				}
			} else {
				ch = cfgSnap.Channels[i]
			}
			if mode == previewRefreshSelected && !selected[itemSelectionID(ch, cfgSnap == nil)] {
				continue
			}
			if group := ch.Group(); banned[group] || (filter != "" && group != filter) {
				continue
			}
			if query != "" && !newPagesLoweredChannel(ch).matches(query) {
				continue
			}
			if strings.TrimSpace(ch.URL()) == "" {
				continue
			}
			key := probeApp.channelProbeCacheKey(cfgSnap, ch)
			if key == "" {
				continue
			}
			eligible++
			if mode != previewRefreshMissing {
				keys = append(keys, key)
				continue
			}
			if _, cached := mgr.GetThumbnail(key); !cached {
				missing = append(missing, missingCandidate{ch: ch, key: key})
				if len(missing) == maxBatch {
					break
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		invalidate := mgr.PrepareThumbnailInvalidation(keys)
		var latencyKeys []string
		if probeApp.settings.showDelay && (cfgSnap == nil || !cfgSnap.HideDelay) {
			latencyKeys = keys
		}
		a.dispatchTo(winScopeMain, func() {
			if ctx.Err() != nil || a.previewPaused || !a.settings.showPreview ||
				(mode != previewRefreshMissing && a.settings.listStyle == "简洁") ||
				(mode == previewRefreshSelected && a.batchSelectionRev != selectionRev) ||
				a.thumbBitmapGen != bitmapGen {
				return
			}
			if cfgSnap == nil {
				if a.activeTab != "favorites" || a.favGroupFilter != favGroup || normalizedChannelQuery(a.favSearchQuery) != query {
					return
				}
			} else {
				if a.activeTab != "home" || a.isVODOrSeriesMode(cfg) ||
					a.activeConfigID != cfgSnap.ID || cfg.NoPreview || a.pagesExtra().homeFilterMask != homeFilterMask ||
					a.selectedFilter != filter || normalizedChannelQuery(a.searchQuery) != query {
					return
				}
			}
			if !a.applyManualPreviewInvalidation(target, mgr, invalidate, latencyKeys) {
				return
			}
			switch {
			case eligible == 0:
				a.setNotice(a.locText("暂无可用线路"), false)
			case mode == previewRefreshMissing:
				for _, cand := range missing {
					a.requestChannelPreviewAndLatencyKeyed(cfg, cand.ch, cand.key, true, false)
				}
				if len(missing) == 0 {
					a.setNotice(a.locText("当前列表频道均已有预览图"), false)
				} else {
					a.setInfoNotice(fmt.Sprintf(a.locText("已开始刷新 %d 个无预览频道..."), len(missing)))
				}
			default:
				a.armManualPreviewKeys(target, keys)
				a.invalidateOtherWindows()
				if mode == previewRefreshSelected {
					a.setInfoNotice(fmt.Sprintf(a.locText("已开始刷新 %d 个选中频道预览图..."), eligible))
				} else {
					a.setInfoNotice(fmt.Sprintf(a.locText("已开始刷新全部 %d 个频道预览图..."), eligible))
				}
			}
		})
	}
	if a.hasDispatcher() {
		done := a.beginShutdownWorker()
		go func() {
			defer done()
			scan()
		}()
	} else {
		scan()
	}
}

// stopFetchingPreviews pauses thumbnail scheduling and cancels all in-flight thumbnail and latency probes.
func (a *app) stopFetchingPreviews() {
	a.previewPaused = true
	a.clearManualPreviewKeys()
	if a.previewMgr != nil {
		a.previewMgr.CancelAll()
	}
	a.setNotice(a.locText("已停止获取预览图"), false)
}

func (a *app) resumeFetchingPreviews() {
	a.previewPaused = false
	a.setNotice(a.locText("已恢复获取预览图"), false)
}

func (a *app) setAllCategoriesBanned(cfg *model.Config, banAll bool) {
	if cfg == nil {
		return
	}
	const errorPrefix = "更新分类可见性失败："
	if a.store == nil {
		var next []string
		if banAll {
			cats := cfg.CategoryList
			if len(cats) == 0 {
				cats = model.ExtractCategories(cfg.Channels)
			}
			next = slices.Clone(cats)
		}
		cfg.BanCategoryList = next
		a.bumpConfigRev(cfg.ID)
		if a.activeConfigID == cfg.ID && banAll {
			a.selectedFilter = ""
		}
		a.invalidateOtherWindows()
		return
	}
	if a.storeRestorePending.Load() {
		a.noticeChannelStoreWriteRefusal(&storeRestorePendingError{message: a.locText("正在导入...")})
		return
	}
	cfgID := cfg.ID
	prevRev := cfg.Rev
	wasHydrated := a.channelsLoaded[cfgID]
	a.runSerializedStoreMutation(func(st *store.Store) func() {
		newRev, next, err := st.SetAllCategoriesBanned(cfgID, banAll)
		var fresh *model.Config
		if err == nil && wasHydrated && newRev != prevRev+1 {
			if reloaded, getErr := st.GetConfig(cfgID); getErr == nil {
				reloaded.NormalizeDefaults()
				fresh = reloaded
			}
		}
		return func() {
			if err != nil {
				a.setNotice(a.locText(errorPrefix)+err.Error(), true)
				return
			}
			cur := a.findConfigByID(cfgID)
			if cur == nil {
				return
			}
			if cur.Rev < newRev {
				if fresh != nil {
					fresh.Selected = cur.Selected
					fresh.Seq = cur.Seq
					*cur = *fresh
					a.markConfigChannelsLoaded(cfgID)
				} else if newRev != cur.Rev+1 {
					cur.BanCategoryList = next
					cur.Rev = newRev
					// Same rule as toggleBanCategory: stale channels must not carry a current rev.
					cur.Channels = nil
					delete(a.channelsLoaded, cfgID)
				} else {
					cur.BanCategoryList = next
					cur.Rev = newRev
				}
				a.bumpConfigRev(cfgID)
			}
			if a.activeConfigID == cfgID && banAll {
				a.selectedFilter = ""
			}
			a.invalidateOtherWindows()
		}
	})
}

// commitCategoryOrderCAS atomically saves a category ordering transformation to SQLite using
// a revision-checked CAS update. On ErrConfigConflict (for example, a concurrent remote refresh
// that added or removed categories), it reloads the latest persisted config and recomputes the
// move against the fresh category list so newly arrived categories are never overwritten or lost.
func (a *app) commitCategoryOrderCAS(cfg *model.Config, compute func(cats []string) ([]string, bool)) {
	if cfg == nil || compute == nil {
		return
	}
	const errorPrefix = "保存分类排序失败："
	finish, err := a.beginRestoreGuardedUIStoreWrite(errorPrefix)
	if err != nil {
		a.noticeChannelStoreWriteRefusal(err)
		return
	}
	defer finish()

	reloaded := false
	const maxAttempts = 4
	for range maxAttempts {
		cats := cfg.OrderedCategories()
		nextCats, changed := compute(cats)
		if !changed || len(nextCats) == 0 {
			if reloaded {
				a.bumpConfigRev(cfg.ID)
				a.invalidateOtherWindows()
			}
			return
		}
		nextMap := model.BuildCategoryOrderMap(nextCats)
		if a.store == nil {
			cfg.CategoryList = nextCats
			cfg.CategoryMap = nextMap
			a.bumpConfigRev(cfg.ID)
			a.invalidateOtherWindows()
			return
		}
		newRev, err := a.store.UpdateConfigCategoryOrderCAS(cfg.ID, cfg.Rev, nextCats, nextMap)
		if err == nil {
			cfg.CategoryList = nextCats
			cfg.CategoryMap = nextMap
			cfg.Rev = newRev
			a.bumpConfigRev(cfg.ID)
			a.invalidateOtherWindows()
			return
		}
		if !errors.Is(err, store.ErrConfigConflict) {
			a.setNotice(a.locText(errorPrefix)+err.Error(), true)
			if reloaded {
				a.invalidateOtherWindows()
			}
			return
		}
		fresh, getErr := a.store.GetConfig(cfg.ID)
		if getErr != nil {
			a.setNotice(a.locText(errorPrefix)+getErr.Error(), true)
			return
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cfg.Selected
		fresh.Seq = cfg.Seq
		*cfg = *fresh
		a.markConfigChannelsLoaded(cfg.ID)
		a.bumpConfigRev(cfg.ID)
		reloaded = true
	}
	a.setNotice(a.locText(errorPrefix)+channelStoreErrorText(a.settings.language, store.ErrConfigConflict), true)
	a.invalidateOtherWindows()
}

// moveCategoryOrder shifts cat up (delta < 0) or down (delta > 0) by one position in cfg's
// category list and persists the explicit order in CategoryList + CategoryMap via CAS.
func (a *app) moveCategoryOrder(cfg *model.Config, cat string, delta int) {
	if cfg == nil || cat == "" || delta == 0 {
		return
	}
	a.commitCategoryOrderCAS(cfg, func(cats []string) ([]string, bool) {
		idx := slices.Index(cats, cat)
		target := idx + delta
		if idx < 0 || target < 0 || target >= len(cats) {
			return nil, false
		}
		next := slices.Clone(cats)
		next[idx], next[target] = next[target], next[idx]
		return next, true
	})
}

// pinCategoryToTop moves cat to position 0 of cfg's category list while preserving the relative
// order of all other categories, persisting the explicit order in CategoryList + CategoryMap via CAS.
func (a *app) pinCategoryToTop(cfg *model.Config, cat string) {
	if cfg == nil || cat == "" {
		return
	}
	a.commitCategoryOrderCAS(cfg, func(cats []string) ([]string, bool) {
		idx := slices.Index(cats, cat)
		if idx <= 0 {
			return nil, false
		}
		return moveIndicesBefore(cats, []int{idx}, 0), true
	})
}

var errChannelsUnchanged = errors.New("channels unchanged")

type channelMutationNotice struct {
	readOnly    string
	errorPrefix string
}

// mutateStoredChannels reads a complete private row on the worker for each
// CAS attempt. A newer committed revision always wins during publication.
// Channel additions use the default notice. Other callers supply the message
// for their operation and may also supply an error prefix key.
func (a *app) mutateStoredChannels(id string, mutate func(*model.Config) error, done func(*model.Config), notices ...channelMutationNotice) {
	notice := channelMutationNotice{readOnly: "仅本地配置和空白配置支持手动添加频道"}
	if len(notices) > 0 {
		notice = notices[0]
	}
	a.runStoreMutation(func(st *store.Store) func() {
		var cfg *model.Config
		var err error
		for range 4 {
			cfg, err = st.GetConfig(id)
			if err != nil {
				break
			}
			if !isConfigWritable(cfg) {
				err = errors.New(notice.readOnly)
				break
			}
			cfg.NormalizeDefaults()
			if err = mutate(cfg); err != nil {
				break
			}
			var prep *store.PreparedConfigSave
			prep, err = store.PrepareConfigSaveNormalized(cfg)
			if err != nil {
				break
			}
			cfg.Rev, err = st.SavePreparedConfigCAS(prep, cfg.Rev)
			if !errors.Is(err, store.ErrConfigConflict) {
				break
			}
		}
		return func() {
			if errors.Is(err, errChannelsUnchanged) {
				return
			}
			if err != nil {
				a.setNotice(a.locText(notice.errorPrefix)+channelStoreErrorText(a.settings.language, err), true)
				return
			}
			cur := a.findConfigByID(id)
			if cur == nil {
				return
			}
			if cur.Rev < cfg.Rev {
				cfg.Selected, cfg.Seq = cur.Selected, cur.Seq
				*cur = *cfg
				a.markConfigChannelsLoaded(id)
				a.bumpConfigRev(id)
			}
			if done != nil {
				done(cur)
			}
			a.invalidateOtherWindows()
		}
	})
}

// commitConfigMutationCAS applies mutate to a clone of cfg and persists the clone with a
// SQLite compare-and-swap on cfg.Rev. When a concurrent writer (background refresh, another
// edit) bumped the persisted rev first, the fresh row is reloaded into cfg and mutate is
// re-applied on top of it, so the user's change lands exactly once instead of failing with a
// raw ErrConfigConflict. ErrConfigConflict is only returned when the row kept changing
// through all maxAttempts tries.
// A committed change reaches every window that shows the config, so they are asked to repaint.
// Async channel edits use mutateStoredChannels, which already runs under the restore lock.
func (a *app) commitConfigMutationCAS(cfg *model.Config, mutate func(cp *model.Config) error) error {
	if cfg == nil {
		return errors.New("目标配置不存在")
	}
	finish, err := a.beginUIStoreWrite("保存配置失败：")
	if err != nil {
		return err
	}
	defer finish()
	// A config listed as a lazy summary carries no channels in memory. Cloning it would
	// wipe the persisted playlist, and its summary rev still matches SQLite so the CAS
	// conflict that would reload the full row never fires. Hydrate before the first
	// attempt; abort visibly when the row cannot be read instead of erasing channels.
	if a.store != nil && cfg.ID != "" && !a.channelsLoaded[cfg.ID] {
		fresh, err := a.store.GetConfig(cfg.ID)
		if err != nil {
			return fmt.Errorf("读取配置失败：%w", err)
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cfg.Selected
		*cfg = *fresh
		if a.channelsLoaded == nil {
			a.channelsLoaded = make(map[string]bool)
		}
		a.channelsLoaded[cfg.ID] = true
	}
	const maxAttempts = 4
	for range maxAttempts {
		cp := cloneConfig(cfg)
		if err := mutate(cp); err != nil {
			return err
		}

		if a.store == nil {
			cp.Selected = cfg.Selected
			*cfg = *cp
			a.bumpConfigRev(cfg.ID)
			a.invalidateOtherWindows()
			return nil
		}
		prep, err := store.PrepareConfigSaveNormalized(cp)
		if err != nil {
			return err
		}
		newRev, err := a.store.SavePreparedConfigCAS(prep, cfg.Rev)
		if err == nil {
			cp.Selected = cfg.Selected
			cp.Rev = newRev
			*cfg = *cp
			a.bumpConfigRev(cfg.ID)
			a.invalidateOtherWindows()
			return nil
		}
		if !errors.Is(err, store.ErrConfigConflict) {
			return err
		}
		fresh, getErr := a.store.GetConfig(cfg.ID)
		if getErr != nil {
			return getErr
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cfg.Selected
		*cfg = *fresh
		a.bumpConfigRev(cfg.ID)
	}
	return store.ErrConfigConflict
}

// ChannelCategoryMutationErrorKind classifies why a category add/rename/delete was refused
// (APTV Ch. 14.2). Callers compare with errors.Is against the sentinel values below.
type ChannelCategoryMutationErrorKind int

const (
	// CategoryErrEmptyName is a blank category name.
	CategoryErrEmptyName ChannelCategoryMutationErrorKind = iota + 1
	// CategoryErrDuplicateName names a category the config already has.
	CategoryErrDuplicateName
	// CategoryErrInvalidSeparator names a category containing a list separator or quote, so
	// the stored group can never be split or exported unambiguously.
	CategoryErrInvalidSeparator
	// CategoryErrProtected names one of the built-in categories APTV keeps in place.
	CategoryErrProtected
	// CategoryErrNotFound names a category the config does not have.
	CategoryErrNotFound
)

// ChannelCategoryMutationError is the typed error every category mutation returns, so a caller
// can tell a duplicate from a blank name without parsing a localized message.
type ChannelCategoryMutationError struct {
	Kind     ChannelCategoryMutationErrorKind
	Category string
}

func (e *ChannelCategoryMutationError) Error() string {
	switch e.Kind {
	case CategoryErrEmptyName:
		return "请输入分类名称"
	case CategoryErrDuplicateName:
		return "分类已存在"
	case CategoryErrInvalidSeparator:
		return "分类名称不能包含逗号、分号、引号或换行"
	case CategoryErrProtected:
		return "内置分类不可修改或删除"
	case CategoryErrNotFound:
		if e.Category != "" {
			return "分类不存在：" + e.Category
		}
		return "分类不存在"
	default:
		return "分类操作失败"
	}
}

// Is reports two category errors of the same kind as equal, so errors.Is(err, ErrCategoryX)
// matches an error that carries the offending category name.
func (e *ChannelCategoryMutationError) Is(target error) bool {
	t, ok := target.(*ChannelCategoryMutationError)
	return ok && t.Kind == e.Kind
}

type categoryMutationMessages struct {
	invalidSeparator string
	protected        string
	notFound         string
	notFoundNamed    string
}

// Category-specific messages without shared dictionary entries.
var categoryMutationMessagesByLanguage = map[i18n.Lang]categoryMutationMessages{
	i18n.LangEn:     {"Category names cannot contain commas, semicolons, quotation marks, or line breaks.", "Built-in categories cannot be renamed or deleted.", "Category not found.", "“%s” not found"},
	i18n.LangZhHant: {"分類名稱不能包含逗號、分號、引號或換行", "內建分類無法重新命名或刪除", "找不到分類", "未找到「%s」"},
	i18n.LangZhHK:   {"分類名稱不能包含逗號、分號、引號或換行", "內置分類無法重新命名或刪除", "找不到分類", "未找到「%s」"},
	i18n.LangJa:     {"カテゴリ名にコンマ、セミコロン、引用符、改行は使えません。", "組み込みカテゴリは名前の変更や削除ができません。", "カテゴリが見つかりません。", "「%s」が見つかりません"},
	i18n.LangDe:     {"Kategorienamen dürfen keine Kommas, Semikolons, Anführungszeichen oder Zeilenumbrüche enthalten.", "Integrierte Kategorien können weder umbenannt noch gelöscht werden.", "Kategorie nicht gefunden.", "„%s“ nicht gefunden"},
	i18n.LangEs:     {"Los nombres de categoría no pueden contener comas, puntos y coma, comillas ni saltos de línea.", "Las categorías integradas no se pueden renombrar ni eliminar.", "Categoría no encontrada.", "No se encontró «%s»"},
	i18n.LangPt:     {"Os nomes das categorias não podem conter vírgulas, pontos e vírgulas, aspas ou quebras de linha.", "As categorias integradas não podem ser renomeadas nem excluídas.", "Categoria não encontrada.", "“%s” não encontrado"},
	i18n.LangRu:     {"Названия категорий не могут содержать запятые, точки с запятой, кавычки или переносы строк.", "Встроенные категории нельзя переименовывать или удалять.", "Категория не найдена.", "Категория «%s» не найдена"},
	i18n.LangAr:     {"لا يجوز أن تتضمن أسماء الفئات فواصل أو فواصل منقوطة أو علامات اقتباس أو فواصل أسطر.", "لا يمكن إعادة تسمية الفئات المضمنة أو حذفها.", "لم يتم العثور على الفئة.", "لم يتم العثور على «%s»"},
	i18n.LangTh:     {"ชื่อหมวดหมู่ต้องไม่มีเครื่องหมายจุลภาค อัฒภาค อัญประกาศ หรือการขึ้นบรรทัดใหม่", "ไม่สามารถเปลี่ยนชื่อหรือลบหมวดหมู่ที่มีมาให้ได้", "ไม่พบหมวดหมู่", "ไม่พบ \"%s\""},
	i18n.LangTr:     {"Kategori adlarında virgül, noktalı virgül, tırnak işareti veya satır sonu kullanılamaz.", "Yerleşik kategoriler yeniden adlandırılamaz veya silinemez.", "Kategori bulunamadı.", "“%s” bulunamadı"},
	i18n.LangVi:     {"Tên danh mục không được chứa dấu phẩy, dấu chấm phẩy, dấu ngoặc kép hoặc dấu xuống dòng.", "Không thể đổi tên hoặc xóa danh mục tích hợp sẵn.", "Không tìm thấy danh mục.", "Không tìm thấy “%s”"},
}

func channelStoreErrorText(lang string, err error) string {
	tr := i18n.Translator(lang)
	switch {
	case errors.Is(err, store.ErrConfigConflict):
		return tr("目标配置在保存期间已变更或被删除，请重试")
	case errors.Is(err, store.ErrFavoriteConflict):
		return tr("收藏已被其他操作修改或恢复，请重新打开编辑")
	case errors.Is(err, store.ErrFavoriteNotFound):
		return tr("目标收藏频道不存在或已被取消收藏")
	case err.Error() == "目标配置不存在":
		return tr("目标配置不存在")
	default:
		return tr(err.Error())
	}
}

// categoryMutationErrorText renders the Category Manager's inline error line.
func categoryMutationErrorText(lang string, err error) string {
	if err == nil {
		return ""
	}
	var ce *ChannelCategoryMutationError
	if !errors.As(err, &ce) {
		return i18n.T(lang, err.Error())
	}
	resolved := i18n.ResolveLanguage(lang)
	if resolved == i18n.LangZhHans {
		return ce.Error()
	}
	messages, ok := categoryMutationMessagesByLanguage[resolved]
	if !ok {
		messages = categoryMutationMessagesByLanguage[i18n.LangEn]
	}
	switch ce.Kind {
	case CategoryErrEmptyName:
		return i18n.T(lang, "请输入分类名称")
	case CategoryErrDuplicateName:
		return i18n.T(lang, "分类已存在")
	case CategoryErrInvalidSeparator:
		return messages.invalidSeparator
	case CategoryErrProtected:
		return messages.protected
	case CategoryErrNotFound:
		if ce.Category != "" {
			if messages.notFoundNamed != "" {
				return fmt.Sprintf(messages.notFoundNamed, ce.Category)
			}
			return i18n.Tf(lang, "未找到「%s」", ce.Category)
		}
		return messages.notFound
	default:
		return i18n.T(lang, "错误")
	}
}

var (
	// ErrCategoryEmptyName is returned for a blank category name.
	ErrCategoryEmptyName = &ChannelCategoryMutationError{Kind: CategoryErrEmptyName}
	// ErrCategoryDuplicateName is returned when the config already has the category.
	ErrCategoryDuplicateName = &ChannelCategoryMutationError{Kind: CategoryErrDuplicateName}
	// ErrCategoryInvalidSeparator is returned for a name with a separator or quote.
	ErrCategoryInvalidSeparator = &ChannelCategoryMutationError{Kind: CategoryErrInvalidSeparator}
	// ErrCategoryProtected is returned for 全部频道 / 未分类.
	ErrCategoryProtected = &ChannelCategoryMutationError{Kind: CategoryErrProtected}
	// ErrCategoryNotFound is returned when the named category is absent.
	ErrCategoryNotFound = &ChannelCategoryMutationError{Kind: CategoryErrNotFound}
)

// validateNewCategoryName checks a trimmed category name shared by add and rename.
func validateNewCategoryName(name string) error {
	if strings.TrimSpace(name) == "" {
		return ErrCategoryEmptyName
	}
	if strings.ContainsAny(name, ",;\"\n\r") {
		return &ChannelCategoryMutationError{Kind: CategoryErrInvalidSeparator, Category: name}
	}
	if name == model.FilterAllChannels || name == model.DefaultUncategorizedGroup {
		return &ChannelCategoryMutationError{Kind: CategoryErrProtected, Category: name}
	}
	return nil
}

// categoryConfigHas reports whether cfg already lists cat, in any of the places the category
// manager shows: the category list, a channel's group, or the banned list.
func categoryConfigHas(cfg *model.Config, cat string) bool {
	if cfg == nil || cat == "" {
		return false
	}
	if slices.Contains(cfg.CategoryList, cat) || slices.Contains(cfg.BanCategoryList, cat) {
		return true
	}
	for i := range cfg.Channels {
		if cfg.Channels[i].Group() == cat {
			return true
		}
	}
	return false
}

func (a *app) renameCategoryInConfig(cfg *model.Config, oldName, newName string) error {
	newName = strings.TrimSpace(newName)
	if cfg == nil || oldName == "" {
		// Nothing named: the historical no-op contract the deeplink tests rely on.
		return nil
	}
	if newName == "" {
		return ErrCategoryEmptyName
	}
	if err := validateNewCategoryName(newName); err != nil {
		return err
	}
	if oldName == newName {
		return nil
	}
	if oldName == model.FilterAllChannels || oldName == model.DefaultUncategorizedGroup {
		return &ChannelCategoryMutationError{Kind: CategoryErrProtected, Category: oldName}
	}
	if !isConfigWritable(cfg) {
		return errors.New("仅本地配置和空白配置支持重命名分类")
	}
	if err := a.commitConfigMutationCAS(cfg, func(cp *model.Config) error {
		if !categoryConfigHas(cp, oldName) {
			return &ChannelCategoryMutationError{Kind: CategoryErrNotFound, Category: oldName}
		}
		if categoryConfigHas(cp, newName) {
			return &ChannelCategoryMutationError{Kind: CategoryErrDuplicateName, Category: newName}
		}
		for i := range cp.Channels {
			if cp.Channels[i].Group() == oldName {
				cp.Channels[i][model.KeyGroupTitle] = newName
			}
		}
		for i, cat := range cp.CategoryList {
			if cat == oldName {
				cp.CategoryList[i] = newName
			}
		}
		for i, cat := range cp.BanCategoryList {
			if cat == oldName {
				cp.BanCategoryList[i] = newName
			}
		}
		// categoryConfigHas also matches a category that only exists on channels, so a rename
		// of such a group must publish the new name here: NormalizeDefaults only extracts
		// categories when the list is empty, leaving the renamed group out of the toolbar
		// filter, the category manager and 全部禁用.
		cp.CategoryList = model.MergeCategoriesPreservingExisting(cp.CategoryList, cp.Channels)
		if len(cp.CategoryMap) > 0 {
			nextMap := make(map[string]int, len(cp.CategoryMap))
			for k, v := range cp.CategoryMap {
				if k == oldName || k == newName {
					continue
				}
				nextMap[k] = v
			}
			if rank, ok := cp.CategoryMap[oldName]; ok {
				nextMap[newName] = rank
			}
			if len(nextMap) == 0 {
				cp.CategoryMap = nil
			} else {
				cp.CategoryMap = nextMap
			}
		}
		cp.NormalizeDefaults()
		return nil
	}); err != nil {
		return err
	}
	if a.activeConfigID == cfg.ID && a.selectedFilter == oldName {
		a.selectedFilter = newName
	}
	return nil
}

// commitCategoryMutationCASAsync executes a category mutation with 4-attempt
// SQLite CAS retry on the serialized store worker when a dispatcher and store
// are active, keeping large-playlist category edits off the UI thread.
func (a *app) commitCategoryMutationCASAsync(cfg *model.Config, readOnlyMsg string, mutate func(cp *model.Config) error, onDone func(err error)) {
	if cfg == nil {
		if onDone != nil {
			onDone(errors.New("目标配置不存在"))
		}
		return
	}
	if a.store == nil || !a.hasDispatcher() {
		err := a.commitConfigMutationCAS(cfg, mutate)
		if onDone != nil {
			onDone(err)
		}
		return
	}
	if a.storeRestorePending.Load() {
		if onDone != nil {
			onDone(&storeRestorePendingError{message: a.locText("正在导入...")})
		}
		return
	}
	cfgID := cfg.ID
	a.runSerializedStoreMutation(func(st *store.Store) func() {
		var updated *model.Config
		var err error
		for range 4 {
			var fresh *model.Config
			fresh, err = st.GetConfig(cfgID)
			if err != nil {
				break
			}
			if !isConfigWritable(fresh) {
				err = errors.New(readOnlyMsg)
				break
			}
			fresh.NormalizeDefaults()
			if err = mutate(fresh); err != nil {
				break
			}
			var prep *store.PreparedConfigSave
			prep, err = store.PrepareConfigSaveNormalized(fresh)
			if err != nil {
				break
			}
			fresh.Rev, err = st.SavePreparedConfigCAS(prep, fresh.Rev)
			if !errors.Is(err, store.ErrConfigConflict) {
				if err == nil {
					updated = fresh
				}
				break
			}
		}
		return func() {
			if err == nil && updated != nil {
				if cur := a.findConfigByID(cfgID); cur != nil && cur.Rev < updated.Rev {
					updated.Selected = cur.Selected
					updated.Seq = cur.Seq
					*cur = *updated
					a.markConfigChannelsLoaded(cfgID)
					a.bumpConfigRev(cfgID)
				}
				a.invalidateOtherWindows()
			}
			if onDone != nil {
				onDone(err)
			}
		}
	})
}

func (a *app) addCategoryToConfigAsync(cfg *model.Config, name string, onDone func(error)) {
	name = strings.TrimSpace(name)
	if cfg == nil {
		if onDone != nil {
			onDone(errors.New("目标配置不存在"))
		}
		return
	}
	const readOnly = "仅本地配置和空白配置支持添加分类"
	if !isConfigWritable(cfg) {
		if onDone != nil {
			onDone(errors.New(readOnly))
		}
		return
	}
	if err := validateNewCategoryName(name); err != nil {
		if onDone != nil {
			onDone(err)
		}
		return
	}
	a.commitCategoryMutationCASAsync(cfg, readOnly, func(cp *model.Config) error {
		if !isConfigWritable(cp) {
			return errors.New(readOnly)
		}
		if categoryConfigHas(cp, name) {
			return &ChannelCategoryMutationError{Kind: CategoryErrDuplicateName, Category: name}
		}
		cp.CategoryList = append(cp.CategoryList, name)
		if len(cp.CategoryMap) > 0 {
			cp.CategoryMap = model.BuildCategoryOrderMap(cp.CategoryList)
		}
		return nil
	}, onDone)
}

func (a *app) renameCategoryInConfigAsync(cfg *model.Config, oldName, newName string, onDone func(error)) {
	newName = strings.TrimSpace(newName)
	if cfg == nil || oldName == "" {
		if onDone != nil {
			onDone(nil)
		}
		return
	}
	if newName == "" {
		if onDone != nil {
			onDone(ErrCategoryEmptyName)
		}
		return
	}
	if err := validateNewCategoryName(newName); err != nil {
		if onDone != nil {
			onDone(err)
		}
		return
	}
	if oldName == newName {
		if onDone != nil {
			onDone(nil)
		}
		return
	}
	if oldName == model.FilterAllChannels || oldName == model.DefaultUncategorizedGroup {
		if onDone != nil {
			onDone(&ChannelCategoryMutationError{Kind: CategoryErrProtected, Category: oldName})
		}
		return
	}
	const readOnly = "仅本地配置和空白配置支持重命名分类"
	if !isConfigWritable(cfg) {
		if onDone != nil {
			onDone(errors.New(readOnly))
		}
		return
	}
	cfgID := cfg.ID
	a.commitCategoryMutationCASAsync(cfg, readOnly, func(cp *model.Config) error {
		if !categoryConfigHas(cp, oldName) {
			return &ChannelCategoryMutationError{Kind: CategoryErrNotFound, Category: oldName}
		}
		if categoryConfigHas(cp, newName) {
			return &ChannelCategoryMutationError{Kind: CategoryErrDuplicateName, Category: newName}
		}
		for i := range cp.Channels {
			if cp.Channels[i].Group() == oldName {
				cp.Channels[i][model.KeyGroupTitle] = newName
			}
		}
		for i, cat := range cp.CategoryList {
			if cat == oldName {
				cp.CategoryList[i] = newName
			}
		}
		for i, cat := range cp.BanCategoryList {
			if cat == oldName {
				cp.BanCategoryList[i] = newName
			}
		}
		cp.CategoryList = model.MergeCategoriesPreservingExisting(cp.CategoryList, cp.Channels)
		if len(cp.CategoryMap) > 0 {
			nextMap := maps.Clone(cp.CategoryMap)
			delete(nextMap, oldName)
			delete(nextMap, newName)
			if rank, ok := cp.CategoryMap[oldName]; ok {
				nextMap[newName] = rank
			}
			if len(nextMap) == 0 {
				nextMap = nil
			}
			cp.CategoryMap = nextMap
		}
		cp.NormalizeDefaults()
		return nil
	}, func(err error) {
		if err == nil && a.activeConfigID == cfgID && a.selectedFilter == oldName {
			a.selectedFilter = newName
		}
		if onDone != nil {
			onDone(err)
		}
	})
}

func (a *app) deleteCategoryInConfigAsync(cfg *model.Config, cat string, onDone func(error)) {
	if cfg == nil || cat == "" {
		if onDone != nil {
			onDone(nil)
		}
		return
	}
	if cat == model.FilterAllChannels || cat == model.DefaultUncategorizedGroup {
		if onDone != nil {
			onDone(&ChannelCategoryMutationError{Kind: CategoryErrProtected, Category: cat})
		}
		return
	}
	const readOnly = "仅本地配置和空白配置支持删除分类"
	if !isConfigWritable(cfg) {
		if onDone != nil {
			onDone(errors.New(readOnly))
		}
		return
	}
	cfgID := cfg.ID
	a.commitCategoryMutationCASAsync(cfg, readOnly, func(cp *model.Config) error {
		if !categoryConfigHas(cp, cat) {
			return &ChannelCategoryMutationError{Kind: CategoryErrNotFound, Category: cat}
		}
		for i := range cp.Channels {
			if cp.Channels[i].Group() == cat {
				cp.Channels[i][model.KeyGroupTitle] = model.DefaultUncategorizedGroup
			}
		}
		cp.CategoryList = slices.DeleteFunc(cp.CategoryList, func(s string) bool { return s == cat })
		cp.BanCategoryList = slices.DeleteFunc(cp.BanCategoryList, func(s string) bool { return s == cat })
		cp.CategoryList = model.MergeCategoriesPreservingExisting(cp.CategoryList, cp.Channels)
		if _, ok := cp.CategoryMap[cat]; ok {
			cp.CategoryMap = maps.Clone(cp.CategoryMap)
			delete(cp.CategoryMap, cat)
		}
		cp.NormalizeDefaults()
		return nil
	}, func(err error) {
		if err == nil && a.activeConfigID == cfgID && a.selectedFilter == cat {
			a.selectedFilter = ""
		}
		if onDone != nil {
			onDone(err)
		}
	})
}

// categoryChannelCounts returns per-group channel counts for cfg, cached by config identity
// and revisions so the category management modal never rescans all N channels every frame.
func (a *app) categoryChannelCounts(cfg *model.Config) map[string]int {
	if cfg == nil {
		return nil
	}
	extra := a.pagesExtra()
	key := pagesCategoryCountsKey{
		cfgID:    cfg.ID,
		cfgRev:   cfg.Rev,
		memRev:   a.configRevs[cfg.ID],
		channels: len(cfg.Channels),
	}
	if extra.catCountsOK && extra.catCountsKey == key {
		return extra.catCounts
	}
	counts := make(map[string]int, len(cfg.CategoryList))
	for _, ch := range cfg.Channels {
		counts[ch.Group()]++
	}
	extra.catCountsKey = key
	extra.catCounts = counts
	extra.catCountsOK = true
	return counts
}

func (a *app) openCategoryManageModal(cfg *model.Config) {
	if cfg == nil {
		return
	}
	a.ensureConfigChannelsLoaded(cfg.ID)
	a.catModalCfgID = cfg.ID
	a.catModalOpen = true
	a.catModalError = ""
	a.catSearchQuery = ""
	a.catNewName = ""
	a.catRenameOrig = ""
	a.catRenameNew = ""
	extra := a.pagesExtra()
	extra.catDeleteConfirmName = ""
	extra.catSearchSeen = ""
}

func (a *app) renderCategoryManageModal(c *ui.Context) {
	if !a.catModalOpen {
		return
	}
	tk := lobeTokens(c)
	extra := a.pagesExtra()
	// Keep the modal inside a 720×480 window: its width shrinks with the window, and the list
	// shortens so the header, search, add row and buttons all stay on screen.
	winW, winH := c.Size()
	modalW := float32(520)
	if winW > 0 {
		modalW = min(modalW, max(float32(320), winW-48))
	}
	cfg := a.findConfigByID(a.catModalCfgID)
	writable := cfg != nil && isConfigWritable(cfg)
	maxListH := float32(280)
	if winH > 0 {
		overhead := float32(220)
		if writable {
			overhead = 256
		}
		maxListH = min(maxListH, max(float32(110), winH-overhead))
	}
	cancelRename := func() {
		a.catRenameOrig = ""
		a.catRenameNew = ""
		a.catModalError = ""
	}
	// A new search is a new list: both inline states belong to a row the search has just
	// hidden. A pending delete confirmation and an open rename editor are keyed by category
	// name, so the filtered list can simply not render them any more; the state would then
	// sit on a row nobody can see or cancel, and its own error line would keep describing a
	// rename that is no longer on screen (BUG-062a).
	if extra.catSearchSeen != a.catSearchQuery {
		extra.catSearchSeen = a.catSearchQuery
		extra.catDeleteConfirmName = ""
		cancelRename()
	}
	closeModal := func() {
		a.catModalOpen = false
		extra.catDeleteConfirmName = ""
		cancelRename()
	}
	// Escape backs out of the inline state before it closes the modal (BUG-062b).
	// Reserve it on the whole content column so it still cancels the inline action
	// after focus moves from the input to another control in the modal.
	inlineActive := func() bool {
		return extra.catDeleteConfirmName != "" || a.catRenameOrig != ""
	}
	reserveInlineEscape := func(e ui.Element) ui.Element {
		if !inlineActive() {
			return e
		}
		return e.OnShortcut(0, ui.KeyEscape, func() {
			if c.ShortcutRepeated() {
				return
			}
			cancelRename()
			extra.catDeleteConfirmName = ""
		})
	}
	footer := func() {
		renderChannelModalFooter(c, func() {
			action.Button(c.Key("cat-close"), a.locText("关闭"), action.ButtonProps{
				Variant: action.Default,
			}).OnClick(closeModal)
		})
	}
	m := lobeModalKeyed(c, "modal-cat-manage", &a.catModalOpen, func() {
		reserveInlineEscape(ui.Column(c).Width(modalW).Gap(12)).Children(func() {
			renderChannelModalTitle(c, a.locText("频道分类"))
			if cfg == nil {
				ui.Text(c, a.locText("目标配置不存在")).FontSize(13).TextColor(tk.TextDescription)
				footer()
				return
			}
			cats := cfg.OrderedCategories()
			counts := a.categoryChannelCounts(cfg)

			// Search + quick bulk Enable/Disable controls (APTV 24-category-management.png).
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Children(func() {
					search := field.SearchBar(c.Key("cat-search"), &a.catSearchQuery, field.SearchBarProps{
						Placeholder: a.locText("搜索分类"),
						Variant:     field.InputOutlined,
						Size:        theme.Small,
					}).Label(a.locText("搜索分类"))
					if a.catSearchQuery != "" {
						search.OnShortcut(0, ui.KeyEscape, func() {
							if c.ShortcutRepeated() {
								return
							}
							a.catSearchQuery = ""
						})
					}
				})
				if action.Button(c.Key("cat-enable-all"), a.locText("全部启用"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Clicked() {
					a.setAllCategoriesBanned(cfg, false)
				}
				if action.Button(c.Key("cat-disable-all"), a.locText("全部禁用"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Clicked() {
					a.setAllCategoriesBanned(cfg, true)
				}
			})

			if writable {
				addCategory := func() {
					a.addCategoryToConfigAsync(cfg, a.catNewName, func(err error) {
						if err != nil {
							a.catModalError = categoryMutationErrorText(a.settings.language, err)
						} else {
							a.catNewName = ""
							a.catModalError = ""
						}
					})
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Children(func() {
						invalid := a.catModalError != "" && a.catRenameOrig == "" && extra.catDeleteConfirmName == ""
						in := lobeInput(c.Key("cat-new-input"), &a.catNewName, a.locText("新增频道分类名称"), false, invalid)
						clearOnChange(in, &a.catModalError)
						if a.catRenameOrig == "" {
							in.AutoFocus()
						}
						if in.Submitted() {
							addCategory()
						}
					})
					if action.Button(c.Key("cat-new-add"), a.locText("新增分类"), action.ButtonProps{
						Variant: action.Primary,
						Size:    theme.Middle,
					}).Clicked() {
						addCategory()
					}
				})
			}
			if a.catModalError != "" {
				ui.Text(c, a.catModalError).FontSize(12).TextColor(tk.Error)
			}

			q := strings.TrimSpace(strings.ToLower(a.catSearchQuery))
			var filtered []string
			for _, cat := range cats {
				if q != "" && !strings.Contains(strings.ToLower(cat), q) {
					continue
				}
				filtered = append(filtered, cat)
			}

			layout.Block(c, layout.BlockProps{
				Variant: layout.BlockOutlined,
			}).FillWidth().Radius(tk.BorderRadius).Clip().Children(func() {
				layout.ScrollArea(c.Key("cat-list-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Padding(6, 12).Gap(4).Children(func() {
						if len(filtered) == 0 {
							ui.Column(c).FillWidth().Padding(24, 8).Center().Children(func() {
								ui.Text(c, a.locText("暂无匹配分类")).FontSize(13).TextColor(tk.TextDescription)
							})
							return
						}
						bannedSet := make(map[string]bool, len(cfg.BanCategoryList))
						for _, b := range cfg.BanCategoryList {
							bannedSet[b] = true
						}
						catIndex := make(map[string]int, len(cats))
						for idx, cName := range cats {
							if _, exists := catIndex[cName]; !exists {
								catIndex[cName] = idx
							}
						}
						for i, cat := range filtered {
							if i > 0 {
								layout.Divider(c, layout.DividerProps{})
							}
							enabled := !bannedSet[cat]
							canEditCategory := writable && cat != model.DefaultUncategorizedGroup && cat != model.FilterAllChannels
							ui.Row(c.Key("cat-row-"+cat)).FillWidth().AlignItems(ui.Center).Gap(8).Padding(5, 0).Children(func() {
								if canEditCategory && a.catRenameOrig == cat {
									saveRename := func() {
										a.renameCategoryInConfigAsync(cfg, cat, a.catRenameNew, func(err error) {
											if err != nil {
												a.catModalError = categoryMutationErrorText(a.settings.language, err)
											} else {
												cancelRename()
												extra.catDeleteConfirmName = ""
											}
										})
									}
									ui.Column(c).Grow(1).MinWidth(0).Children(func() {
										in := lobeInput(c.Key("cat-ren-in-"+cat), &a.catRenameNew, a.locText("分类名称"), false, a.catModalError != "")
										clearOnChange(in, &a.catModalError)
										in.AutoFocus()
										if in.Submitted() {
											saveRename()
										}
									})
									if action.Button(c.Key("cat-ren-ok-"+cat), a.locText("保存"), action.ButtonProps{
										Variant: action.Primary,
										Size:    theme.Middle,
									}).Clicked() {
										saveRename()
									}
									action.Button(c.Key("cat-ren-cancel-"+cat), a.locText("取消"), action.ButtonProps{
										Variant: action.Text,
										Size:    theme.Middle,
									}).OnClick(cancelRename)
									return
								}

								ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
									col := tk.Text
									if !enabled {
										col = tk.TextDisabled
									}
									ui.Text(c, cat).FontSize(13).FontWeight(500).TextColor(col).SingleLine()
									ui.Text(c, fmt.Sprintf(a.locText("%d 个频道"), counts[cat])).FontSize(11).TextColor(tk.TextDescription).SingleLine()
								})
								catIdx, ok := catIndex[cat]
								if !ok {
									catIdx = -1
								}
								inDeleteConfirm := canEditCategory && extra.catDeleteConfirmName == cat
								if !inDeleteConfirm && len(cats) > 1 {
									if lobeActionIcon(c.Key("cat-pin-"+cat), lucide.Pin(), a.locText("置顶分类"), false, catIdx <= 0) {
										a.pinCategoryToTop(cfg, cat)
									}
									if lobeActionIcon(c.Key("cat-up-"+cat), lucide.ChevronUp(), a.locText("上移"), false, q != "" || catIdx <= 0) {
										a.moveCategoryOrder(cfg, cat, -1)
									}
									if lobeActionIcon(c.Key("cat-down-"+cat), lucide.ChevronDown(), a.locText("下移"), false, q != "" || catIdx < 0 || catIdx >= len(cats)-1) {
										a.moveCategoryOrder(cfg, cat, 1)
									}
								}
								if canEditCategory {
									if extra.catDeleteConfirmName == cat {
										// Deleting a category reassigns its channels, so it takes a
										// second, explicit click, with 取消 to back out.
										if action.Button(c.Key("cat-del-confirm-"+cat), a.locText("确认删除"), action.ButtonProps{
											Variant: action.Default,
											Size:    theme.Small,
										}).TextColor(tk.Error).Clicked() {
											a.deleteCategoryInConfigAsync(cfg, cat, func(err error) {
												if err != nil {
													a.catModalError = categoryMutationErrorText(a.settings.language, err)
												} else {
													extra.catDeleteConfirmName = ""
													a.catModalError = ""
												}
											})
										}
										if action.Button(c.Key("cat-del-cancel-"+cat), a.locText("取消"), action.ButtonProps{
											Variant: action.Text,
											Size:    theme.Small,
										}).Clicked() {
											extra.catDeleteConfirmName = ""
											a.catModalError = ""
										}
									} else {
										if lobeActionIcon(c.Key("cat-ren-"+cat), lucide.Pencil(), a.locText("重命名分类"), false, false) {
											a.catRenameOrig = cat
											a.catRenameNew = cat
											a.catModalError = ""
											extra.catDeleteConfirmName = ""
										}
										delBtn := action.ActionIcon(c.Key("cat-del-"+cat), lucide.Trash2(), action.ActionIconProps{
											Variant:   action.ActionIconBorderless,
											BlockSize: 28,
											GlyphSize: 15,
											Danger:    true,
											Title:     a.locText("删除分类"),
										})
										if delBtn.Clicked() {
											extra.catDeleteConfirmName = cat
											a.catModalError = ""
										}
									}
								}
								sw := choice.Switch(c.Key("cat-sw-"+cat), &enabled, choice.SwitchProps{Size: 0}).Label(cat)
								if sw.Changed() {
									a.toggleBanCategory(cfg, cat)
								}
							})
						}
					})
				}).FillWidth().MaxHeight(maxListH)
			})
			footer()
		})
	})
	if dismissedByFreshInput(c, m, &a.catModalOpen) {
		closeModal()
	}
}

func (a *app) clearFavoriteGroupModal() {
	a.favGroupModalOpen = false
	a.favGroupModalKey = ""
	a.favGroupModalName = ""
	a.favGroupModalVal = ""
	a.favGroupModalErr = ""
	a.favGroupModalSnap = model.Favorite{}
	a.favGroupModalHasSnap = false
}

func (a *app) openFavoriteGroupModal(favKey string) {
	favKey = strings.TrimSpace(favKey)
	if favKey == "" {
		return
	}
	idx := slices.IndexFunc(a.favorites, func(f model.Favorite) bool { return f.Key == favKey })
	if idx < 0 {
		return
	}
	fav := a.favorites[idx]
	curGroup := strings.TrimSpace(fav.Channel[model.KeyGroupTitle])
	if curGroup == model.DefaultUncategorizedGroup {
		curGroup = ""
	}
	a.favGroupModalKey = fav.Key
	a.favGroupModalName = fav.Channel.Name()
	a.favGroupModalVal = curGroup
	a.favGroupModalErr = ""
	a.favGroupModalSnap = model.Favorite{
		Key:       fav.Key,
		Channel:   fav.Channel.Clone(),
		Seq:       fav.Seq,
		CreatedAt: fav.CreatedAt,
	}
	a.favGroupModalHasSnap = true
	a.favGroupModalOpen = true
}

func (a *app) updateFavoriteGroup(favKey, newGroup string) error {
	favKey = strings.TrimSpace(favKey)
	if favKey == "" {
		return store.ErrFavoriteNotFound
	}
	newGroup = strings.TrimSpace(newGroup)
	const errorPrefix = "更新收藏分组失败："
	if len(newGroup) > store.MaxBackupStringLen {
		msg := fmt.Sprintf(a.locText("分组名称过长（最大 %d 字节）"), store.MaxBackupStringLen)
		a.setNotice(a.locText(errorPrefix)+msg, true)
		return store.ErrFavoriteGroupTooLong
	}
	useSnap := a.favGroupModalHasSnap && a.favGroupModalKey == favKey
	snap := a.favGroupModalSnap
	update := func(st *store.Store) (model.Favorite, error) {
		if useSnap {
			return st.UpdateFavoriteGroupChecked(favKey, snap, newGroup)
		}
		return st.UpdateFavoriteGroup(favKey, newGroup)
	}
	if a.store != nil && a.hasDispatcher() {
		if a.storeRestorePending.Load() {
			a.noticeChannelStoreWriteRefusal(errStoreRestorePending)
			return errStoreRestorePending
		}
		a.runSerializedStoreMutation(func(st *store.Store) func() {
			_, err := update(st)
			var favs []model.Favorite
			var reloadErr error
			reload := err == nil || errors.Is(err, store.ErrFavoriteConflict) || errors.Is(err, store.ErrFavoriteNotFound)
			if reload {
				favs, reloadErr = st.ListFavorites()
			}
			return func() {
				if reload && reloadErr == nil {
					a.favorites = favs
					a.favoritesRev++
					a.rebuildFavoriteIndex()
					a.invalidateOtherWindows()
				}
				if err := errors.Join(err, reloadErr); err != nil {
					a.setNotice(a.locText(errorPrefix)+channelStoreErrorText(a.settings.language, err), true)
					return
				}
				a.setNotice(a.locText("已更新收藏分组"), false)
			}
		})
		return nil
	}

	finish, err := a.beginRestoreGuardedUIStoreWrite(errorPrefix)
	if err != nil {
		a.noticeChannelStoreWriteRefusal(err)
		return err
	}
	defer finish()

	var persisted model.Favorite
	hasPersisted := false
	if a.store != nil {
		persisted, err = update(a.store)
		if err != nil {
			if errors.Is(err, store.ErrFavoriteConflict) || errors.Is(err, store.ErrFavoriteNotFound) {
				_ = a.reloadFavoritesFromStore()
			}
			a.setNotice(a.locText(errorPrefix)+channelStoreErrorText(a.settings.language, err), true)
			return err
		}
		hasPersisted = true
	}

	idx := slices.IndexFunc(a.favorites, func(f model.Favorite) bool { return f.Key == favKey })
	if idx < 0 {
		if !hasPersisted {
			return store.ErrFavoriteNotFound
		}
		if favs, reloadErr := a.store.ListFavorites(); reloadErr == nil {
			a.favorites = favs
		}
	} else {
		if !hasPersisted && useSnap {
			cur := a.favorites[idx]
			if cur.Seq != a.favGroupModalSnap.Seq ||
				(!a.favGroupModalSnap.CreatedAt.IsZero() && cur.CreatedAt.Unix() != a.favGroupModalSnap.CreatedAt.Unix()) ||
				!maps.Equal(cur.Channel, a.favGroupModalSnap.Channel) {
				a.setNotice(a.locText(errorPrefix)+channelStoreErrorText(a.settings.language, store.ErrFavoriteConflict), true)
				return store.ErrFavoriteConflict
			}
		}
		next := slices.Clone(a.favorites)
		if hasPersisted {
			next[idx] = persisted
		} else {
			ch := next[idx].Channel.Clone()
			if newGroup == "" {
				delete(ch, model.KeyGroupTitle)
			} else {
				ch[model.KeyGroupTitle] = newGroup
			}
			next[idx].Channel = ch
		}
		a.favorites = next
		if useSnap {
			a.favGroupModalSnap = model.Favorite{
				Key:       next[idx].Key,
				Channel:   next[idx].Channel.Clone(),
				Seq:       next[idx].Seq,
				CreatedAt: next[idx].CreatedAt,
			}
		}
	}
	a.favoritesRev++
	a.setNotice(a.locText("已更新收藏分组"), false)
	a.invalidateOtherWindows()
	return nil
}

func (a *app) renderFavoriteGroupModal(c *ui.Context) {
	if !a.favGroupModalOpen {
		return
	}
	tk := lobeTokens(c)
	_, winH := c.Size()
	maxChipsH := float32(180)
	if winH > 0 {
		maxChipsH = min(maxChipsH, max(float32(72), winH-300))
	}
	closeModal := a.clearFavoriteGroupModal
	saveGroup := func() {
		if err := a.updateFavoriteGroup(a.favGroupModalKey, a.favGroupModalVal); err != nil {
			switch {
			case errors.Is(err, store.ErrFavoriteGroupTooLong):
				a.favGroupModalErr = fmt.Sprintf(a.locText("分组名称过长（最大 %d 字节）"), store.MaxBackupStringLen)
			case errors.Is(err, errStoreRestorePending):
				a.favGroupModalErr = a.locText("正在导入...")
			default:
				a.favGroupModalErr = channelStoreErrorText(a.settings.language, err)
			}
			return
		}
		closeModal()
	}
	opts, _ := a.favoriteGroupOptions()
	var existingGroups []string
	for _, opt := range opts {
		if opt.value != "" && opt.value != favGroupUngroupedFilter {
			existingGroups = append(existingGroups, opt.value)
		}
	}
	m := lobeModalKeyed(c, "modal-fav-group", &a.favGroupModalOpen, func() {
		ui.Column(c).Width(modalClampedWidth(c, 420)).Gap(12).Children(func() {
			renderChannelModalTitle(c, a.locText("修改收藏分组"))
			if a.favGroupModalName != "" {
				ui.Text(c, a.favGroupModalName).FontSize(12.5).TextColor(tk.TextDescription).SingleLine()
			}
			in := lobeInput(c.Key("fav-group-input"), &a.favGroupModalVal, a.locText("输入分组名称（留空为未分组）"), false, a.favGroupModalErr != "")
			clearOnChange(in, &a.favGroupModalErr)
			in.AutoFocus()
			if in.Submitted() {
				saveGroup()
			}
			if len(existingGroups) > 0 {
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					ui.Text(c, a.locText("已有分组")).FontSize(11.5).TextColor(tk.TextDescription)
					layout.ScrollArea(c.Key("fav-group-chips-scroll"), layout.ScrollAreaProps{}, func() {
						ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
							for _, g := range existingGroups {
								variant := action.Default
								if strings.TrimSpace(a.favGroupModalVal) == g {
									variant = action.Primary
								}
								if action.Button(c.Key("fav-grp-pick-"+g), g, action.ButtonProps{
									Variant: variant,
									Size:    theme.Small,
								}).Clicked() {
									a.favGroupModalVal = g
									a.favGroupModalErr = ""
								}
							}
						})
					}).FillWidth().MaxHeight(maxChipsH)
				})
			}
			if a.favGroupModalErr != "" {
				ui.Text(c, a.favGroupModalErr).FontSize(12).TextColor(tk.Error)
			}
			renderChannelModalFooter(c, func() {
				action.Button(c.Key("fav-group-cancel"), a.locText("取消"), action.ButtonProps{
					Variant: action.Default,
				}).OnClick(closeModal)
				action.Button(c.Key("fav-group-save"), a.locText("保存"), action.ButtonProps{
					Variant: action.Primary,
				}).OnClick(saveGroup)
			})
		})
	})
	if dismissedByFreshInput(c, m, &a.favGroupModalOpen) {
		closeModal()
	}
}

func (a *app) openChannelDetailModal(cfgID string, ch model.Channel) {
	if ch == nil {
		return
	}
	a.detailChCfgID = cfgID
	a.detailCh = ch.Clone()
	a.detailChModalOpen = true
}

func (a *app) renderChannelDetailModal(c *ui.Context) {
	_, winH := c.Size()
	maxBodyH := float32(360)
	if winH > 0 {
		maxBodyH = min(maxBodyH, max(float32(140), winH-180))
	}
	lobeModalKeyed(c, "modal-ch-detail", &a.detailChModalOpen, func() {
		ch := a.detailCh
		ui.Column(c).Width(modalClampedWidth(c, 460)).Gap(12).Children(func() {
			renderChannelModalTitle(c, a.locText("频道详情"))
			if ch != nil {
				a.renderChannelDetailRows(c, ch, maxBodyH)
			}
			renderChannelModalFooter(c, func() {
				action.Button(c.Key("ch-detail-close"), a.locText("关闭"), action.ButtonProps{
					Variant: action.Default,
				}).OnClick(func() { a.detailChModalOpen = false })
			})
		})
	})
}

// displayXtreamPathCredentials matches the username/password path segments Xtream
// Codes servers embed in stream URLs. It needs a third segment after the pair so a
// plain HLS path such as /live/stream/index.m3u8 is not over-masked.
var displayXtreamPathCredentials = regexp.MustCompile(`(?i)(/(?:live|timeshift|movie|series)/)[^/?#\s]+/[^/?#\s]+/`)

// redactDisplayURL masks userinfo, secret query values and Xtream path credentials
// before a stream URL is shown in a detail row or drawer. The copy buttons keep the
// real value, so inspection and playback still work while the screen (and any
// screenshot or screen share) does not expose the account.
func redactDisplayURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	redacted := epg.RedactURL(trimmed)
	return displayXtreamPathCredentials.ReplaceAllString(redacted, "${1}***/***/")
}

// redactDisplayEndpoint masks the credentials of a proxy endpoint, including the
// bare "user:pass@host:port" spelling that has no URL scheme for url.Parse.
func redactDisplayEndpoint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if at := strings.LastIndexByte(trimmed, '@'); at > 0 && !strings.Contains(trimmed[:at], "/") {
		return "***@" + trimmed[at+1:]
	}
	return redactDisplayURL(trimmed)
}

// redactDisplayHeaders keeps header names readable but masks the value of every
// header the app itself treats as origin-scoped (Authorization, Cookie, API keys
// and other custom credentials). It renders from the shared header parser so
// both ":" and "=" (and semicolon-separated) header syntax are masked consistently.
func redactDisplayHeaders(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return raw
	}
	parsed := source.ParseCustomHeaders(raw)
	if len(parsed) == 0 {
		return "***"
	}
	keys := make([]string, 0, len(parsed))
	for k := range parsed {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		v := strings.TrimSpace(parsed[k])
		if source.IsCredentialHeader(k) && v != "" {
			v = "***"
		}
		if v == "" {
			lines = append(lines, k+":")
		} else {
			lines = append(lines, k+": "+v)
		}
	}
	return strings.Join(lines, "\n")
}

func (a *app) renderChannelDetailRows(c *ui.Context, ch model.Channel, maxBodyH float32) {
	tk := lobeTokens(c)
	type detailRow struct {
		label, value string
		monospace    bool
	}
	rows := []detailRow{
		{a.locText("频道名称"), ch.Name(), false},
		{a.locText("所属分类"), ch.Group(), false},
		{"EPG ID", ch.TvgID(), false},
		{a.locText("EPG 名称"), ch.TvgName(), false},
		{a.locText("台标链接"), redactDisplayURL(ch.TvgLogo()), true},
		{a.locText(chDetailURLRowLabel), redactDisplayURL(ch.URL()), true},
	}
	for _, row := range []detailRow{
		{strings.TrimSuffix(a.locText("融合视频流地址 *"), " *"), redactDisplayURL(ch[model.KeyFusionVideo]), true},
		{strings.TrimSuffix(a.locText("融合音频流地址 *"), " *"), redactDisplayURL(ch[model.KeyFusionAudio]), true},
		{a.locText("视频延迟 (ms)"), ch[model.KeyVideoDelay], true},
		{a.locText("音频延迟 (ms)"), ch[model.KeyAudioDelay], true},
		{"User-Agent", ch[model.KeyHTTPUserAgent], false},
		{"Referer", redactDisplayURL(ch[model.KeyHTTPReferrer]), true},
		{a.locText("HTTP 请求头"), redactDisplayHeaders(ch[model.KeyHTTPHeader]), true},
		{a.locText("HTTP 代理"), redactDisplayEndpoint(ch[model.KeyHTTPProxy]), true},
		{a.locText("SOCKS5 代理"), redactDisplayEndpoint(ch[model.KeySOCKS5Proxy]), true},
		{a.locText("回看规则"), ch[model.KeyCatchupSource], true},
	} {
		if strings.TrimSpace(row.value) != "" {
			rows = append(rows, row)
		}
	}
	if ch.SubChannelCount() > 0 {
		rows = append(rows, detailRow{a.locText("备选线路"), fmt.Sprintf(a.locText("%d 条"), ch.SubChannelCount()), false})
	}
	layout.Block(c, layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).FillWidth().Radius(tk.BorderRadius).Clip().Children(func() {
		layout.ScrollArea(c.Key("ch-detail-scroll"), layout.ScrollAreaProps{}, func() {
			ui.Column(c).FillWidth().Padding(0, 12, 0, 0).Children(func() {
				for i, row := range rows {
					val := strings.TrimSpace(row.value)
					if val == "" {
						val = "--"
					}
					if i > 0 {
						layout.Divider(c, layout.DividerProps{})
					}
					ui.Row(c).FillWidth().Padding(9, 12).Gap(12).AlignItems(ui.Start).Children(func() {
						ui.Text(c, row.label).FontSize(12).TextColor(tk.TextDescription).Width(104).Shrink(0)
						value := ui.Text(c, val).FontSize(12.5).TextColor(tk.Text).Selectable().Grow(1).MinWidth(0)
						if row.monospace {
							value.Font("monospace")
						}
						if row.label == a.locText(chDetailURLRowLabel) && ch.URL() != "" {
							action.CopyButton(c.Key("ch-detail-copy-url"), ch.URL(), action.CopyButtonProps{Size: theme.Small}).Shrink(0)
						}
					})
				}
			})
		}).FillWidth().MaxHeight(maxBodyH)
	})
}

// chDetailURLRowLabel names the channel detail row whose value the copy button copies; it is
// compared untranslated, and only shown translated.
const chDetailURLRowLabel = "播放地址"

// deepLinkPlayUnsupportedURLNotice is the error shown for a play deep link whose url is not a
// network stream. It names no url: a toast shows its whole title, and reads it aloud.
const deepLinkPlayUnsupportedURLNotice = "深链播放已拒绝：仅支持 http、https、rtsp、rtmp、udp、rtp 等网络直播流地址，不能打开本地文件"

func deepLinkRequestHeaderValue(value string) string {
	if strings.ContainsAny(value, "\r\n\x00") || !httpguts.ValidHeaderFieldValue(value) {
		return ""
	}
	return value
}

func (a *app) rejectDeepLinkPlayURL() {
	a.focusMainWindow()
	a.setNotice(a.locText(deepLinkPlayUnsupportedURLNotice), true)
	a.invalidateOtherWindows()
}

// handleDeepLink handles aptv:// and kankan:// URLs (APTV Ch. 4.10).
func (a *app) handleDeepLink(rawURL string) {
	if a.isShuttingDown() {
		return
	}
	a.closeShareLinkModal()
	a.clearShortcutSettingsUIState()
	dl, err := model.ParseDeepLink(rawURL)
	if err != nil {
		// The parser can reject the target before returning a play action.
		// Keep the same static notice as the playback scheme check.
		if err.Error() == "无效深链地址：目标地址格式错误" {
			if parsed, parseErr := url.Parse(strings.TrimSpace(rawURL)); parseErr == nil {
				action := parsed.Host
				if action == "" {
					action = strings.Trim(parsed.Path, "/")
				}
				if strings.EqualFold(strings.TrimSpace(action), "play") ||
					strings.EqualFold(strings.TrimSpace(parsed.Query().Get("type")), "play") {
					a.rejectDeepLinkPlayURL()
					return
				}
			}
		}
		title := strings.TrimSpace(a.locText("深链解析失败："))
		a.setNotice(strings.TrimRight(title, ":："), true)
		a.focusMainWindow()
		a.invalidateOtherWindows()
		return
	}
	ua := deepLinkRequestHeaderValue(dl.UserAgent)
	referer := deepLinkRequestHeaderValue(dl.Referer)
	headers := source.ParseCustomHeaders(dl.Headers)
	for name := range headers {
		if m3u.IsBlockedRequestHeader(name) || strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Cookie") {
			delete(headers, name)
		}
	}
	headerBlock := formatHeadersString(headers)
	if dl.Action == "play" {
		// A play deep link is handed over by another app, a browser or a script, so the user never
		// chose what it points at. It may only open a network stream: file:// and the other local
		// schemes would play any file on this machine, as the channel has no config of its own.
		if !m3u.IsSupportedStreamURL(dl.URL) {
			a.rejectDeepLinkPlayURL()
			return
		}
		name := dl.Title
		if name == "" {
			name = a.locText("深链播放")
		}
		// Never silently drop a link's required proxy and play via the recipient's default route.
		var normalizedProxy string
		if dl.HasProxy {
			if strings.TrimSpace(dl.Proxy) == "" {
				a.focusMainWindow()
				a.setNotice(a.locText("深链播放已拒绝：代理地址格式无效"), true)
				a.invalidateOtherWindows()
				return
			}
			u, proxyErr := source.ParseProxyURL("", dl.Proxy)
			if proxyErr != nil {
				a.focusMainWindow()
				a.setNotice(a.locText("深链播放已拒绝：代理地址格式无效"), true)
				a.invalidateOtherWindows()
				return
			}
			normalizedProxy = u.String()
		}
		sensitiveMap := make(map[string]string)
		if strings.TrimSpace(dl.SensitiveHeaders) != "" {
			for k, v := range source.ParseCustomHeaders(dl.SensitiveHeaders) {
				if m3u.IsBlockedRequestHeader(k) {
					continue
				}
				if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Cookie") {
					if clean := deepLinkRequestHeaderValue(v); clean != "" {
						sensitiveMap[k] = clean
					}
				}
			}
		}
		if normalizedProxy != "" || len(sensitiveMap) > 0 {
			sensitiveNames := make([]string, 0, len(sensitiveMap))
			for k := range sensitiveMap {
				sensitiveNames = append(sensitiveNames, k)
			}
			slices.Sort(sensitiveNames)
			a.deepLinkPlayPending = &pendingDeepLinkPlay{
				title:            name,
				url:              dl.URL,
				userAgent:        ua,
				userAgentLiteral: dl.UserAgentLiteral && ua != "",
				referer:          referer,
				safeHeaders:      headerBlock,
				sensitiveHeaders: formatHeadersString(sensitiveMap),
				sensitiveNames:   sensitiveNames,
				proxy:            normalizedProxy,
			}
			a.deepLinkPlayConfirmOpen = true
			a.focusMainWindow()
			a.invalidateWindowScope(winScopeMain | winScopeSettings)
			return
		}
		ch := model.Channel{
			model.KeyName:          name,
			model.KeyURL:           dl.URL,
			model.KeyGroupTitle:    a.locText("快速播放"),
			model.KeyHTTPUserAgent: ua,
			model.KeyHTTPReferrer:  referer,
			model.KeyHTTPHeader:    headerBlock,
			// Global headers can carry credentials for unrelated services.
			model.KeySkipGlobalHeaders: "1",
		}
		if dl.UserAgentLiteral && ua != "" {
			ch[model.KeyHTTPUserAgentLiteral] = "1"
		}
		ch.EnsureKey()
		a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
		return
	}
	if dl.Type == model.ConfigTypeBlank && a.focusExistingConfigForm() {
		return
	}
	if a.hasUnsavedAddConfigDraft() || a.hasUnsavedEditConfigDraft() {
		a.focusExistingConfigForm()
		a.invalidateWindowScope(winScopeMain | winScopeSettings)
		return
	}
	a.focusMainWindow()
	a.stopLANUploadServer()
	a.closeAddChannelModal()
	a.deleteConfirmOpen = false
	a.deleteConfirmTarget = configDeleteTarget{}
	a.deleteConfirmCfgTitle = ""
	if a.editChModalOpen {
		a.editChModalOpen = false
		a.bumpEditChannelModalGen()
	}
	a.clearModalWrites(modalWriteEditChannel)
	a.clearFavoriteEditSnapshot()
	a.detailChModalOpen = false
	a.catModalOpen = false
	a.catRenameOrig, a.catRenameNew, a.catModalError = "", "", ""
	a.clearFavoriteGroupModal()
	a.batchMoveModalOpen = false
	a.batchMoveGroup = ""
	a.clearConfigsBatchDelete()
	a.guideModalOpen = false
	a.channelMenuOpenKey = ""
	// A deep link switches the browsing context: a Series picker left open would
	// keep showing the previous config's show and block the new context.
	a.resetSeriesModal()
	a.batchSelectMode = false
	a.clearBatchSelection()
	extra := a.pagesExtra()
	a.clearBatchDeleteConfirm(extra)
	extra.catDeleteConfirmName = ""
	if a.settings.showConfigTab {
		a.activeTab = "configs"
	}
	// openAddConfigModal resets the previous config form's transient state.
	// Detect and Submit start requests after the user acts on the prefilled address.
	switch dl.Type {
	case model.ConfigTypeBlank:
		// A blank config needs no source URL, so the Remote Subscription tab the default
		// case lands on would open with an empty 订阅地址 field the user cannot submit.
		// The Blank form (tab 2) is the one that can be saved as-is (BUG-104).
		a.openAddConfigModal(2)
		a.formTitle = dl.Title
	case model.ConfigTypeXtream:
		a.openAddConfigModal(4)
		a.formTitle = dl.Title
		a.formURL = dl.URL
		a.formUsername = dl.Username
		a.formPassword = dl.Password
	case model.ConfigTypeStalker:
		a.openAddConfigModal(5)
		a.formTitle = dl.Title
		a.formURL = dl.URL
		a.formMAC = dl.MAC
	default:
		a.openAddConfigModal(0)
		a.formTitle = dl.Title
		a.formURL = dl.URL
	}
	a.formEPGURL = dl.EPGURL
	a.formUA = ua
	a.formReferer = referer
	a.formHeaders = headerBlock
	if a.formEPGURL != "" || a.formUA != "" || a.formReferer != "" || a.formHeaders != "" {
		a.formAdvancedOpen = true
	}
	// The link's own 更新与显示 prefill flags. Each Has* flag records that the link carried
	// the parameter at all, so an explicit off value prefills off instead of leaving the
	// form's default alone (BUG-165). dl.Proxy is deliberately not applied: a link handed
	// over by another app would otherwise point this config's traffic at a proxy the user
	// never chose, whose operator sees every request.
	a.applyDeepLinkDisplayPrefill(dl)
	a.recordAddConfigDeepLinkBaseline()
	a.setNotice(a.locText("已从深链预填配置表单"), false)
	a.invalidateWindowScope(winScopeMain | winScopeSettings)
}

// deepLinkFormRefreshMins bounds mirror the 刷新间隔（分钟） field of the add-config form
// (lobeNumberInputSized(min=30, max=1440, step=30)); a prefill outside them would leave the
// field showing a value submit then drops.
const (
	deepLinkFormRefreshMinsMin = 30
	deepLinkFormRefreshMinsMax = 1440
)

// applyDeepLinkDisplayPrefill copies the parsed auto-refresh, refresh-interval and display
// switches of a deep link onto the add-config form it just opened.
func (a *app) applyDeepLinkDisplayPrefill(dl *model.ConfigDeepLink) {
	if dl == nil {
		return
	}
	if dl.HasAutoRefresh {
		a.formAutoRefresh = dl.AutoRefresh
	}
	if dl.RefreshInterval > 0 {
		// The 刷新间隔（分钟） field is only rendered while 自动刷新配置 is on, and submit
		// reads it then, so a value from a link that also turns auto-refresh on must land
		// inside the field's own range (30–1440 step 30).
		a.formRefreshMins = float64(min(max(dl.RefreshInterval, deepLinkFormRefreshMinsMin), deepLinkFormRefreshMinsMax))
	}
	if dl.HasDisablePreview {
		a.formNoPreview = dl.DisablePreview
	}
	// A Stalker portal cannot serve preview frames, and applyFormOptionsToConfig forces
	// NoPreview for it; the form must show the value it would save.
	if dl.Type == model.ConfigTypeStalker {
		a.formNoPreview = true
	}
	if dl.HasDisableDelay {
		a.formHideDelay = dl.DisableDelay
	}
}
