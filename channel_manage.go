package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
	_ "golang.org/x/image/webp"

	"kankan/internal/model"
	"kankan/internal/parser/m3u"
	"kankan/internal/preview"
	"kankan/internal/source"
	"kankan/internal/store"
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
		u, err := source.ParseProxyURL(a.settings.customProxyType, a.settings.customProxyAddr)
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
	ua, referer, headers = a.resolveChannelHeaders(cfg, ch)
	if stalkerCmd, stalkerPortal, _, _, _ := a.stalkerParamsForChannel(cfg, ch); stalkerCmd != "" {
		portalOrigin := source.CanonicalOrigin(stalkerPortal)
		mediaOrigin := source.CanonicalOrigin(ch.URL())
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
	base := ch.Key()
	if base == "" {
		return ""
	}
	ua, ref, hdrs := a.probeHeadersForChannel(cfg, ch)
	proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, ch)
	proxySig := proxyURL
	if proxyErr != nil {
		proxySig = "invalid:" + strings.TrimSpace(ch[model.KeySOCKS5Proxy]) + "|" +
			strings.TrimSpace(ch[model.KeyHTTPProxy]) + "|" +
			strings.TrimSpace(ch[model.KeySourceProxyID]) + "|" +
			strings.TrimSpace(a.settings.customProxyAddr)
	} else if proxySig == "" && a.disableSystemProxyForChannel(cfg, ch) {
		proxySig = "no-sys-proxy"
	} else if proxySig == "" {
		if sysP := source.EffectiveSystemProxyForURL(ch.URL()); sysP != "" {
			proxySig = "sys:" + sysP
		} else {
			proxySig = "sys:direct"
		}
	}
	isRTSP := strings.HasPrefix(strings.ToLower(strings.TrimSpace(ch.URL())), "rtsp://")
	rtspTCP := isRTSP && a.settings.rtspOverTCP
	if proxySig == "" && ref == "" && len(hdrs) == 0 && ua == a.resolveUA("") && !rtspTCP {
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

// resolveChannelHeaders builds the 4-layer header map: channel > config > global custom > default UA.
func (a *app) resolveChannelHeaders(cfg *model.Config, ch model.Channel) (ua, referer string, headers map[string]string) {
	headers = make(map[string]string)
	setCI := func(k, v string) {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" {
			return
		}
		for existing := range headers {
			if strings.EqualFold(existing, k) {
				delete(headers, existing)
				break
			}
		}
		headers[k] = v
	}

	// 1. Default / Global UA + global custom headers (skipped for untrusted LAN/DLNA-received URLs).
	if ch != nil && ch[model.KeySkipGlobalHeaders] == "1" {
		ua = defaultPlatformUserAgent()
	} else {
		ua = a.resolveUA(a.settings.customUserAgent)
		for k, v := range source.ParseCustomHeaders(a.settings.customHTTPHeaders) {
			if strings.EqualFold(k, "User-Agent") && strings.TrimSpace(v) != "" {
				ua = a.resolveUA(v)
				continue
			}
			if strings.EqualFold(k, "Referer") && strings.TrimSpace(v) != "" {
				referer = strings.TrimSpace(v)
			}
			setCI(k, v)
		}
	}

	// 2. Config-level headers (never apply a live Stalker/Xtream config's headers to a saved
	// snapshot pointing at a different portal/server or account, such as Recently Played after edit).
	if cfg != nil && !source.IsDetachedSourceSnapshot(cfg, ch) {
		for k, v := range cfg.Headers {
			if strings.EqualFold(k, "User-Agent") && strings.TrimSpace(v) != "" {
				ua = a.resolveUA(v)
				continue
			}
			if strings.EqualFold(k, "Referer") && strings.TrimSpace(v) != "" {
				referer = strings.TrimSpace(v)
			}
			setCI(k, v)
		}
	}

	// 3. Channel-level overrides (highest priority).
	if ch != nil {
		for k, v := range source.ParseCustomHeaders(ch[model.KeyHTTPHeader]) {
			if strings.EqualFold(k, "User-Agent") && strings.TrimSpace(v) != "" {
				ua = a.resolveUA(v)
				continue
			}
			if strings.EqualFold(k, "Referer") && strings.TrimSpace(v) != "" {
				referer = strings.TrimSpace(v)
			}
			setCI(k, v)
		}
		if cu := strings.TrimSpace(ch[model.KeyHTTPUserAgent]); cu != "" {
			ua = a.resolveUA(cu)
		}
		if cr := strings.TrimSpace(ch[model.KeyHTTPReferrer]); cr != "" {
			referer = cr
			setCI("Referer", cr)
		}
	}
	return ua, referer, headers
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
	// enormous dimensions is rejected before image.Decode allocates its pixels.
	maxRemoteLogoPixels int64 = 8_000_000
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

type remoteLogoFetchJob struct {
	app           *app
	client        *http.Client
	logoURL       string
	cacheKey      string
	logoEpoch     uint64
	reqCtx        context.Context
	hasDispatcher bool
	services      ui.Services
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
	if job.reqCtx.Err() != nil {
		a.remoteLogoMu.Lock()
		if a.remoteLogoEpoch == job.logoEpoch {
			delete(a.remoteLogoInFlight, job.cacheKey)
		}
		a.remoteLogoMu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(job.reqCtx, 10*time.Second)
	defer cancel()
	var decoded image.Image
	var transient bool
	if req, rErr := http.NewRequestWithContext(ctx, http.MethodGet, job.logoURL, nil); rErr == nil {
		resp, err := job.client.Do(req)
		if err != nil {
			transient = true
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
	commit := func() {
		var bm *ui.Bitmap
		if decoded != nil {
			bm = ui.NewBitmap(decoded)
		}
		a.remoteLogoMu.Lock()
		defer a.remoteLogoMu.Unlock()
		if a.remoteLogoEpoch != job.logoEpoch {
			return
		}
		delete(a.remoteLogoInFlight, job.cacheKey)
		if bm != nil {
			a.storeRemoteLogoLocked(job.cacheKey, bm)
			delete(a.remoteLogoFailCount, job.cacheKey)
			delete(a.remoteLogoRetryAfter, job.cacheKey)
		} else {
			a.recordRemoteLogoFailure(job.cacheKey, transient)
		}
	}
	if job.hasDispatcher {
		a.dispatchTo(winScopeMain, commit)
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

// decodeRemoteLogo decodes a downloaded remote logo with hard bounds on its pixels: the header
// is read first, and an image that declares more than maxRemoteLogoDimension on an edge or
// maxRemoteLogoPixels in all is rejected before any pixel buffer is allocated. A 100 KB PNG
// header claiming 20000×20000 pixels therefore cannot make the app reserve gigabytes.
func decodeRemoteLogo(data []byte) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if !remoteLogoDimensionsOK(cfg.Width, cfg.Height) {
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
	return downscaleRemoteLogo(img, maxRemoteLogoDisplayDimension), nil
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
	if rgba, ok := src.(*image.RGBA); ok {
		for dy := range dstH {
			sy0 := b.Min.Y + dy*srcH/dstH
			sy1 := max(sy0+1, b.Min.Y+(dy+1)*srcH/dstH)
			dstRow := dy * dst.Stride
			for dx := range dstW {
				sx0 := b.Min.X + dx*srcW/dstW
				sx1 := max(sx0+1, b.Min.X+(dx+1)*srcW/dstW)
				var sr, sg, sb, sa uint64
				for sy := sy0; sy < sy1; sy++ {
					rowOff := (sy - rgba.Rect.Min.Y) * rgba.Stride
					for sx := sx0; sx < sx1; sx++ {
						off := rowOff + (sx-rgba.Rect.Min.X)*4
						sr += uint64(rgba.Pix[off+0])
						sg += uint64(rgba.Pix[off+1])
						sb += uint64(rgba.Pix[off+2])
						sa += uint64(rgba.Pix[off+3])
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

// evictRemoteLogos drops the least recently used logos from bitmaps until adding a logo of
// incoming bytes fits both the entry count and the byte budget.
func evictRemoteLogos(bitmaps map[string]*ui.Bitmap, lastUsed map[string]uint64, incoming, budget int64) {
	total := int64(0)
	for _, bm := range bitmaps {
		total += remoteLogoBitmapBytes(bm)
	}
	for len(bitmaps) > 0 && (len(bitmaps) >= maxRemoteLogoCache || total+incoming > budget) {
		oldest, oldestAccess := "", ^uint64(0)
		found := false
		for key, used := range lastUsed {
			if _, ok := bitmaps[key]; !ok {
				continue
			}
			if !found || used < oldestAccess {
				oldest, oldestAccess, found = key, used, true
			}
		}
		if !found {
			for key := range bitmaps {
				oldest = key
				break
			}
		}
		total -= remoteLogoBitmapBytes(bitmaps[oldest])
		delete(bitmaps, oldest)
		delete(lastUsed, oldest)
	}
}

// storeRemoteLogoLocked inserts bm under cacheKey while remoteLogoMu is held, dropping the
// least recently used logos until both the entry count and the approximate RGBA footprint fit
// the cache budget.
func (a *app) storeRemoteLogoLocked(cacheKey string, bm *ui.Bitmap) {
	evictRemoteLogos(a.remoteLogoBitmaps, a.remoteLogoLastUsed, remoteLogoBitmapBytes(bm), maxRemoteLogoCacheBytes)
	a.remoteLogoBitmaps[cacheKey] = bm
	a.remoteLogoAccessSeq++
	a.remoteLogoLastUsed[cacheKey] = a.remoteLogoAccessSeq
}

// getRemoteLogoBitmap fetches remote tvg-logo images through the channel/config's dedicated HTTP client
// (never leaking Direct or Named-Proxy configs through MyGo's global netimage client).
func (a *app) getRemoteLogoBitmap(cfg *model.Config, ch model.Channel, logoURL string) *ui.Bitmap {
	return a.getRemoteLogoBitmapWithContext(nil, cfg, ch, logoURL)
}

func (a *app) getRemoteLogoBitmapWithContext(c *ui.Context, cfg *model.Config, ch model.Channel, logoURL string) *ui.Bitmap {
	logoURL = strings.TrimSpace(logoURL)
	if logoURL == "" {
		return nil
	}
	proxySig, proxyErr := a.resolveProxyURLForChannel(cfg, ch)
	if proxyErr != nil {
		return nil
	}
	if a.disableSystemProxyForChannel(cfg, ch) {
		proxySig += "|nosys"
	} else if proxySig == "" {
		proxySig = "sys:" + source.EffectiveSystemProxyForURL(logoURL)
	}
	cacheKey := proxySig + "|" + logoURL
	a.remoteLogoMu.Lock()
	defer a.remoteLogoMu.Unlock()
	if a.remoteLogoBitmaps == nil {
		a.remoteLogoBitmaps = make(map[string]*ui.Bitmap)
		a.remoteLogoLastUsed = make(map[string]uint64)
	}
	if bm, ok := a.remoteLogoBitmaps[cacheKey]; ok {
		a.remoteLogoAccessSeq++
		a.remoteLogoLastUsed[cacheKey] = a.remoteLogoAccessSeq
		return bm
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
	reqCtx := a.baseContext()
	var services ui.Services
	if !hasDispatcher && c != nil {
		services = c.Services()
	}
	job := remoteLogoFetchJob{
		app:           a,
		client:        client,
		logoURL:       logoURL,
		cacheKey:      cacheKey,
		logoEpoch:     logoEpoch,
		reqCtx:        reqCtx,
		hasDispatcher: hasDispatcher,
		services:      services,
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

// logoDecodeJob resolves one channel's built-in logo (or generated badge) away from the UI
// thread, publishing the decoded image for getLogoBitmap to upload.
type logoDecodeJob struct {
	app        *app
	resolver   *preview.LogoResolver
	cacheKey   string
	chName     string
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

// executeLogoDecode resolves one logo on a worker. ResolveOrGenerateBadge indexes the logo
// directories on first use (on this worker, never the UI thread), prefers an on-disk asset,
// and falls back to the generated station badge the settings describe.
func executeLogoDecode(job logoDecodeJob) {
	a := job.app
	resolver := job.resolver
	if a == nil || resolver == nil || a.isShuttingDown() {
		return
	}
	extra := a.pagesExtra()
	extra.logoDecodeMu.Lock()
	stale := extra.logoDecodeEpoch != job.epoch
	extra.logoDecodeMu.Unlock()
	if stale {
		return
	}
	img, _ := resolver.ResolveOrGenerateBadge(job.chName, job.lightTheme)
	extra.finishLogoDecode(job.cacheKey, job.epoch, img)
	if !job.notify || a.isShuttingDown() {
		return
	}
	// Repaint the main window so getLogoBitmap promotes the decoded image to a bitmap.
	a.dispatchTo(winScopeMain, func() {})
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
	if img := extra.takeLogoDecoded(cacheKey); img != nil {
		return a.storeLogoBitmap(cacheKey, img)
	}
	// GetCachedImage is the non-blocking render-path lookup: it answers from the published
	// index and the decoded cache only, never touching the disk.
	if img, _, ok := a.logoResolver.GetCachedImage(chName, lightTheme); ok && img != nil {
		return a.storeLogoBitmap(cacheKey, img)
	}
	if extra.logoDecodeMissedAt(cacheKey) && a.logoResolver.IsIndexed() {
		extra.logoLRU.evict(a.logoBitmaps, 256)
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

// storeLogoBitmap caches a decoded logo image as a GPU bitmap under the bounded per-name LRU.
func (a *app) storeLogoBitmap(cacheKey string, img image.Image) *ui.Bitmap {
	extra := a.pagesExtra()
	extra.logoLRU.evict(a.logoBitmaps, 256)
	bm := ui.NewBitmap(img)
	a.logoBitmaps[cacheKey] = bm
	extra.logoLRU.touch(cacheKey)
	return bm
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

// applyCustomLogoFile validates path as a channel logo image, stores a copy as
// <NormalizeLogoKey(channelName)>.png in the built-in logo folder and points chFormLogo at the
// stored file, so the channel shows the logo at once. The copy is a decoded, downscaled PNG: a
// huge, corrupt or non-image file is refused before the logo cache ever sees it, and a webp,
// jpeg or non-PNG png becomes a PNG the logo resolver can decode.
func (a *app) applyCustomLogoFile(path, channelName string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("未选择台标文件")
	}
	name := strings.TrimSpace(channelName)
	if name == "" {
		name = strings.TrimSpace(a.chFormName)
	}
	if name == "" {
		return "", errors.New("请先填写频道名称，台标将按名称匹配")
	}
	dir, err := customLogosDir()
	if err != nil {
		return "", err
	}
	dest, err := preview.ImportChannelLogo(name, path, dir)
	if err != nil {
		return "", err
	}
	a.chFormLogo = dest
	// The logo index and the per-name bitmap cache were built before the new file existed;
	// results of decodes started against the old index must not paint over the reloaded one.
	if a.logoResolver != nil {
		a.logoResolver.Reload()
	}
	a.logoBitmaps = make(map[string]*ui.Bitmap)
	extra := a.pagesExtra()
	extra.logoLRU.reset()
	extra.resetLogoDecodes()
	return dest, nil
}

// channelLogoImportScope snapshots, on the UI thread, everything the asynchronous logo import
// needs: the edit form generation and channel identity it was started from, and every localized
// text the picker and its notices show. The worker never reads a.settings or the live form state,
// so a language change or a reset while the picker is up cannot race with it.
type channelLogoImportScope struct {
	gen      uint64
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
	return channelLogoImportScope{
		gen:             a.channelModalGen,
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

// importCustomLogoFromFile opens the image picker and imports the chosen file as the custom logo
// of the channel being edited, setting chFormLogo to the stored PNG. The native dialog blocks
// until it is dismissed, so it runs off the UI thread; the form scope and its localized texts are
// captured first, and the result is dispatched back. Canceled or stale results write nothing.
func (a *app) importCustomLogoFromFile() {
	a.runChannelLogoImport(a.captureChannelLogoImport())
}

// runChannelLogoImport runs the blocking picker for scope and dispatches the chosen file back.
func (a *app) runChannelLogoImport(scope channelLogoImportScope) {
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
	a.dispatch(func() {
		// The picker blocks the window, not the app: the form may have been closed, reopened for
		// another channel, or had its name edited while it was up. Only the exact form that
		// started the import may take the logo, and the name captured then is the one it uses.
		if !a.sameChannelLogoForm(scope) {
			a.setNotice(scope.staleNotice, true)
			return
		}
		if scope.chName == "" {
			a.setNotice(scope.noNameNotice, true)
			return
		}
		dest, applyErr := a.applyCustomLogoFile(paths[0], scope.chName)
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
	btn := action.Button(c.Key("ch-logo-import"), a.locText("导入本地台标..."), action.ButtonProps{
		Variant: action.Default,
		Size:    theme.Small,
	})
	btn.Tooltip(a.locText("从本地选择 png、jpg、jpeg 或 webp 图片，复制到内置台标目录"))
	if btn.Clicked() {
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

// requestChannelPreviewAndLatencyKeyed is requestChannelPreviewAndLatency with the caller's probe
// cache key, so a card render never rebuilds the same SHA-256 key twice. Every cache check runs
// before the header and proxy resolution the request needs: a card whose preview and latency are
// already known (or whose capture is already queued or cooling down) costs no hashing, no
// settings scan and no UI-thread disk read (Perf #7).
func (a *app) requestChannelPreviewAndLatencyKeyed(cfg *model.Config, ch model.Channel, key string, forcePreview, showToast bool) {
	if a.previewMgr == nil || ch.URL() == "" {
		return
	}
	if key == "" {
		key = a.channelProbeCacheKey(cfg, ch)
	}
	needThumb := (a.settings.showPreview || forcePreview) && (cfg == nil || !cfg.NoPreview)
	needRefresh := false
	thumbBusy, latBusy := a.previewMgr.IsPendingOrCooling(key)
	if needThumb && !forcePreview {
		if _, ok := a.previewMgr.GetMemoryThumbnail(key); ok {
			needThumb = false
			if cfg != nil && cfg.AutoRefreshPreview && !a.previewPaused && a.previewMgr.IsThumbnailStale(key, autoRefreshPreviewMaxAge) {
				needRefresh = true
			}
		} else if thumbBusy {
			// A capture is queued/running or the key is cooling down after a failure; asking
			// again this frame cannot change the outcome.
			needThumb = false
		}
	}
	needLatency := a.settings.showDelay && (cfg == nil || !cfg.HideDelay)
	if needLatency && !forcePreview && latBusy {
		needLatency = false
	}
	if !needThumb && !needRefresh && !needLatency {
		return
	}
	// Captures run off the UI thread. Remember which bitmap generation queued
	// this request so a Clear Preview Cache / low-memory flush that lands before
	// the callback cannot be undone by re-inserting the stale capture.
	bmGen := a.thumbBitmapGen

	ua, ref, hdrs := a.probeHeadersForChannel(cfg, ch)
	if needThumb {
		proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, ch)
		if proxyErr != nil {
			if showToast {
				a.setNotice(a.locText("刷新预览图失败：")+proxyErr.Error(), true)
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
			}, func(res preview.ThumbnailResult) {
				a.dispatchTo(winScopeMain, func() {
					if a.thumbBitmapGen != bmGen {
						return
					}
					if res.Err == nil && res.Image != nil {
						_ = a.applyThumbnailCapture(bmGen, res.Key, res.Image)
						if showToast {
							a.setNotice(a.locText("已刷新频道预览图"), false)
						}
					} else if showToast && res.Err != nil {
						a.setNotice(a.locText("刷新预览图失败：")+res.Err.Error(), true)
					}
				})
			})
		}
	} else if needRefresh {
		proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, ch)
		if proxyErr == nil {
			client, clientErr := a.httpClientForChannel(cfg, ch)
			if clientErr == nil {
				disableSysProxy := a.disableSystemProxyForChannel(cfg, ch)
				a.previewMgr.RequestRefresh(key, ch.URL(), ua, hdrs, client, proxyURL, disableSysProxy, a.settings.rtspOverTCP, func(refreshedKey string) {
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
	}
	if needLatency {
		if client, err := a.httpClientForChannel(cfg, ch); err == nil {
			a.previewMgr.RequestLatency(a.baseContext(), client, key, ch.URL(), ua, hdrs, func(_ preview.LatencyEntry) {
				a.dispatchTo(winScopeMain, func() {})
			})
		}
	}
}

// requestChannelPreviewAndLatencyWithToast is requestChannelPreviewAndLatency with the toast
// choice of the caller.
func (a *app) requestChannelPreviewAndLatencyWithToast(cfg *model.Config, ch model.Channel, forcePreview, showToast bool) {
	a.requestChannelPreviewAndLatencyKeyed(cfg, ch, a.channelProbeCacheKey(cfg, ch), forcePreview, showToast)
}

// recordRecentlyPlayed persists a channel visit when showRecently or playback history is active.
// Playback starts from the Player, Quick Play and Scan windows too, so the Channels page, which
// lists 最近播放, is asked to repaint.
func (a *app) recordRecentlyPlayed(cfgID string, ch model.Channel) {
	cfg := a.findConfigByID(cfgID)
	ch = source.SnapshotChannelWithSource(ch, cfg)
	if cfg != nil && cfgID != "" {
		cfg.LastPlay = ch.Clone()
		if a.store != nil {
			_ = a.store.UpdateConfigLastPlay(cfgID, ch)
		}
	}
	maxCount := int(a.settings.recentlyMax)
	if maxCount < 1 {
		maxCount = 10
	}
	if a.store != nil {
		if err := a.store.RecordRecentlyPlayed(cfgID, ch, maxCount); err == nil {
			if list, listErr := a.store.ListRecentlyPlayed(maxCount); listErr == nil {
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
// The Player, Main and Settings windows list the config's channels, so they are asked to repaint.
func (a *app) batchDeleteChannelsFromConfig(cfgID string, entryIDs map[string]bool) error {
	if len(entryIDs) == 0 {
		return nil
	}
	cur := a.findConfigByID(cfgID)
	if cur == nil {
		return errors.New("目标配置不存在")
	}
	if !isConfigWritable(cur) {
		return errors.New("仅本地配置和空白配置支持删除频道")
	}
	const maxAttempts = 4
	for range maxAttempts {
		cp := cloneConfig(cur)
		before := len(cp.Channels)
		cp.Channels = slices.DeleteFunc(cp.Channels, func(ch model.Channel) bool {
			return entryIDs[ch.EntryID()]
		})
		removed := before - len(cp.Channels)
		if removed == 0 {
			return nil
		}
		cp.CategoryList = model.MergeCategoriesPreservingExisting(cp.CategoryList, cp.Channels)
		cp.NormalizeDefaults()

		if a.store == nil {
			cp.Selected = cur.Selected
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.setNotice(fmt.Sprintf(a.locText("已删除 %d 个频道"), removed), false)
			a.invalidateOtherWindows()
			return nil
		}
		prep, err := store.PrepareConfigSaveNormalized(cp)
		if err != nil {
			return err
		}
		newRev, err := a.store.SavePreparedConfigCAS(prep, cur.Rev)
		if err == nil {
			cp.Selected = cur.Selected
			cp.Rev = newRev
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.setNotice(fmt.Sprintf(a.locText("已删除 %d 个频道"), removed), false)
			a.invalidateOtherWindows()
			return nil
		}
		if !errors.Is(err, store.ErrConfigConflict) {
			return err
		}
		fresh, getErr := a.store.GetConfig(cur.ID)
		if getErr != nil {
			return getErr
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cur.Selected
		*cur = *fresh
		a.bumpConfigRev(cur.ID)
	}
	return store.ErrConfigConflict
}

// batchMoveChannelsGroup atomically moves selected channels to targetGroup via SQLite CAS.
// The moved channels change category on every window that lists them, so they are asked to repaint.
func (a *app) batchMoveChannelsGroup(cfgID string, entryIDs map[string]bool, targetGroup string) error {
	targetGroup = strings.TrimSpace(targetGroup)
	if targetGroup == "" {
		targetGroup = model.DefaultUncategorizedGroup
	}
	if len(entryIDs) == 0 {
		return nil
	}
	cur := a.findConfigByID(cfgID)
	if cur == nil {
		return errors.New("目标配置不存在")
	}
	if !isConfigWritable(cur) {
		return errors.New("仅本地配置和空白配置支持批量移动分组")
	}
	const maxAttempts = 4
	for range maxAttempts {
		cp := cloneConfig(cur)
		moved := 0
		for i := range cp.Channels {
			if entryIDs[cp.Channels[i].EntryID()] {
				cp.Channels[i][model.KeyGroupTitle] = targetGroup
				moved++
			}
		}
		if moved == 0 {
			return nil
		}
		cp.CategoryList = model.MergeCategoriesPreservingExisting(cp.CategoryList, cp.Channels)
		cp.NormalizeDefaults()

		if a.store == nil {
			cp.Selected = cur.Selected
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.setNotice(fmt.Sprintf(a.locText("已将 %d 个频道移动到「%s」"), moved, targetGroup), false)
			a.invalidateOtherWindows()
			return nil
		}
		prep, err := store.PrepareConfigSaveNormalized(cp)
		if err != nil {
			return err
		}
		newRev, err := a.store.SavePreparedConfigCAS(prep, cur.Rev)
		if err == nil {
			cp.Selected = cur.Selected
			cp.Rev = newRev
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.setNotice(fmt.Sprintf(a.locText("已将 %d 个频道移动到「%s」"), moved, targetGroup), false)
			a.invalidateOtherWindows()
			return nil
		}
		if !errors.Is(err, store.ErrConfigConflict) {
			return err
		}
		fresh, getErr := a.store.GetConfig(cur.ID)
		if getErr != nil {
			return getErr
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cur.Selected
		*cur = *fresh
		a.bumpConfigRev(cur.ID)
	}
	return store.ErrConfigConflict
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
	for i := idx + step; i >= 0 && i < len(cfg.Channels); i += step {
		if !slices.Contains(cfg.BanCategoryList, cfg.Channels[i].Group()) {
			return i
		}
	}
	return -1
}

// moveChannelOrderInConfig atomically swaps a channel up/down by delta inside a writable config via SQLite CAS.
// The swap partner is the channel listed next to it, stepping over channels hidden by banned categories.
// Every window that lists the config's channels is asked to repaint.
func (a *app) moveChannelOrderInConfig(cfgID, entryID string, delta int) error {
	if delta == 0 || strings.TrimSpace(entryID) == "" {
		return nil
	}
	cur := a.findConfigByID(cfgID)
	if cur == nil {
		return errors.New("目标配置不存在")
	}
	if !isConfigWritable(cur) {
		return errors.New("仅本地配置和空白配置支持调整频道顺序")
	}
	const maxAttempts = 4
	for range maxAttempts {
		cp := cloneConfig(cur)
		idx := -1
		for i, ch := range cp.Channels {
			if ch.EntryID() == entryID {
				idx = i
				break
			}
		}
		target := channelMoveTarget(cp, idx, delta)
		if target < 0 {
			return nil
		}
		cp.Channels[idx], cp.Channels[target] = cp.Channels[target], cp.Channels[idx]
		cp.NormalizeDefaults()

		if a.store == nil {
			cp.Selected = cur.Selected
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.invalidateOtherWindows()
			return nil
		}
		prep, err := store.PrepareConfigSaveNormalized(cp)
		if err != nil {
			return err
		}
		newRev, err := a.store.SavePreparedConfigCAS(prep, cur.Rev)
		if err == nil {
			cp.Selected = cur.Selected
			cp.Rev = newRev
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.invalidateOtherWindows()
			return nil
		}
		if !errors.Is(err, store.ErrConfigConflict) {
			return err
		}
		fresh, getErr := a.store.GetConfig(cur.ID)
		if getErr != nil {
			return getErr
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cur.Selected
		*cur = *fresh
		a.bumpConfigRev(cur.ID)
		if !isConfigWritable(cur) {
			return errors.New("仅本地配置和空白配置支持调整频道顺序")
		}
	}
	return store.ErrConfigConflict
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
	if cfg.Archive && !a.showArchivedConfigs {
		return false
	}
	q := strings.TrimSpace(strings.ToLower(a.cfgSearchQuery))
	return q == "" || strings.Contains(strings.ToLower(cfg.DisplayTitle()), q) || strings.Contains(strings.ToLower(cfg.RemoteURL), q)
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
	if a.store != nil {
		if err := a.store.ReorderConfigs(ids); err != nil {
			a.setNotice(a.locText("保存配置排序失败：")+err.Error(), true)
			return
		}
	}
	a.configs = next
	for i, c := range a.configs {
		c.Seq = i
	}
	a.invalidateOtherWindows()
}

// moveFavoriteOrder shifts a favorite up/down and persists seq to SQLite.
// Every window that marks channels as favorites is asked to repaint.
func (a *app) moveFavoriteOrder(key string, delta int) {
	idx := -1
	for i, f := range a.favorites {
		if f.Key == key {
			idx = i
			break
		}
	}
	target := idx + delta
	if delta == 0 || idx < 0 || target < 0 || target >= len(a.favorites) {
		return
	}
	next := slices.Clone(a.favorites)
	next[idx], next[target] = next[target], next[idx]
	keys := make([]string, len(next))
	for i := range next {
		keys[i] = next[i].Key
	}
	if a.store != nil {
		if err := a.store.ReorderFavorites(keys); err != nil {
			a.setNotice(a.locText("保存收藏排序失败：")+err.Error(), true)
			return
		}
	}
	a.favorites = next
	for i := range a.favorites {
		a.favorites[i].Seq = i
	}
	a.favoritesRev++
	a.invalidateOtherWindows()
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
	var deleted int
	if a.store != nil {
		n, err := a.store.DeleteFavorites(cleanKeys)
		if err != nil {
			a.setNotice(a.locText("批量删除收藏失败：")+err.Error(), true)
			return err
		}
		deleted = n
	}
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
		clear(a.batchSelected)
		if len(a.favorites) == 0 {
			a.batchSelectMode = false
		}
		return nil
	}
	a.favorites = next
	a.rebuildFavoriteIndex()
	a.favoritesRev++
	clear(a.batchSelected)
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
	return nil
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
		if listed[i].Key() != a.favorites[i].Key {
			return false
		}
	}
	next := moveIndicesBefore(a.favorites, from, to)
	if sameOrder(next, a.favorites, func(f model.Favorite) string { return f.Key }) {
		return false
	}
	keys := make([]string, len(next))
	for i := range next {
		keys[i] = next[i].Key
	}
	if a.store != nil {
		if err := a.store.ReorderFavorites(keys); err != nil {
			a.setNotice(a.locText("保存收藏排序失败：")+err.Error(), true)
			return false
		}
	}
	for i := range next {
		next[i].Seq = i
	}
	a.favorites = next
	a.favoritesRev++
	a.invalidateOtherWindows()
	return true
}

// reorderListedChannels moves the listed channels at positions from before listed position to
// inside a writable config, persisting the new order with SQLite CAS as the 上移/下移 menu does.
// The listed positions are mapped to the config's channels by entry id, so channels hidden by a
// banned category keep their relative places.
func (a *app) reorderListedChannels(cfgID string, listed []model.Channel, from []int, to int) bool {
	if len(listed) == 0 || len(from) == 0 || to < 0 || to > len(listed) {
		return false
	}
	movedIDs := make([]string, 0, len(from))
	for _, idx := range from {
		if idx >= 0 && idx < len(listed) {
			movedIDs = append(movedIDs, listed[idx].EntryID())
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
	reloaded := false
	invalidated := false
	defer func() {
		if reloaded && !invalidated {
			a.invalidateOtherWindows()
		}
	}()
	const maxAttempts = 4
	for range maxAttempts {
		cp := cloneConfig(cur)
		fullFrom := make([]int, 0, len(movedIDs))
		for _, id := range movedIDs {
			if i := slices.IndexFunc(cp.Channels, func(ch model.Channel) bool { return ch.EntryID() == id }); i >= 0 {
				fullFrom = append(fullFrom, i)
			}
		}
		if len(fullFrom) == 0 {
			return false
		}
		slices.Sort(fullFrom)
		anchorIdx := slices.IndexFunc(cp.Channels, func(ch model.Channel) bool { return ch.EntryID() == anchorID })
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
			a.setNotice(a.locText("调整频道顺序失败：")+err.Error(), true)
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
			a.setNotice(a.locText("调整频道顺序失败：")+err.Error(), true)
			return false
		}
		fresh, getErr := a.store.GetConfig(cur.ID)
		if getErr != nil {
			a.setNotice(a.locText("调整频道顺序失败：")+getErr.Error(), true)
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
	a.setNotice(a.locText("调整频道顺序失败：")+store.ErrConfigConflict.Error(), true)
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
	if a.store != nil {
		if err := a.store.ReorderConfigs(ids); err != nil {
			a.setNotice(a.locText("保存配置排序失败：")+err.Error(), true)
			return false
		}
	}
	a.configs = next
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
// The Selection is kept on pagesExtraState while a.batchSelected keeps the same fingerprint, so
// a 60fps repaint reuses it instead of allocating a map and walking every listed channel again
// (Perf #7).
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
	sig := a.batchSelectedSignature()
	if cached, ok := extra.gridSelections[gs]; ok && cached.sel != nil && cached.sig == sig {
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
	extra.gridSelections[gs] = pagesGridSelectionCache{sel: sel, sig: sig}
	return sel
}

// applyChannelGridSelection writes the grid's selection back into a.batchSelected. Only the
// listed channels are touched: a channel hidden by a search, the category filter or a banned
// category keeps the selection that the batch bar leaves out of 移动分组 and 删除选中 anyway.
func (a *app) applyChannelGridSelection(sel *ui.Selection[string], gs *ui.GridState, items []model.Channel, isFavList bool) {
	if sel == nil {
		return
	}
	if a.batchSelected == nil {
		a.batchSelected = make(map[string]bool)
	}
	for i := range items {
		eid := itemSelectionID(items[i], isFavList)
		if key, ok := gs.Key(i).(string); ok && sel.Has(key) {
			a.batchSelected[eid] = true
		} else {
			delete(a.batchSelected, eid)
		}
	}
	// The grid's selection is current now; remember the matching fingerprint so the next
	// frame can keep reusing this Selection instead of rebuilding it.
	extra := a.pagesExtra()
	if cached, ok := extra.gridSelections[gs]; ok && cached.sel == sel {
		cached.sig = a.batchSelectedSignature()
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
	if a.batchSelected == nil {
		a.batchSelected = make(map[string]bool)
	}
	a.batchSelected[eid] = !a.batchSelected[eid]
}

// setChannelGridSelection chooses or unchoses listed item i of a batch selection.
func (a *app) setChannelGridSelection(sel *ui.Selection[string], gs *ui.GridState, i int, eid string, on bool) {
	if channelGridSet(sel, gs, i, on) {
		return
	}
	if a.batchSelected == nil {
		a.batchSelected = make(map[string]bool)
	}
	if on {
		a.batchSelected[eid] = true
	} else {
		delete(a.batchSelected, eid)
	}
}

// dragOrderGuard snapshots the rendered item ID order when a primary pointer press starts
// over a reorderable grid/list so a mid-drag refresh, insertion, deletion, or external
// reorder cannot cause MyGo's index-based Reorder callback to move the wrong item on drop.
type dragOrderGuard struct {
	renderedOrder []string
	pressOrder    []string
	hasPressOrder bool
}

func dragOrderGuardState(c *ui.Context, key string) *dragOrderGuard {
	return ui.Local(c.Root(), key, func() dragOrderGuard {
		return dragOrderGuard{}
	})
}

func (g *dragOrderGuard) setRendered(order []string) {
	if g == nil {
		return
	}
	g.renderedOrder = order
}

func (g *dragOrderGuard) observe(ev ui.InputEvent) {
	if g == nil {
		return
	}
	if ev.Kind == ui.InputPointerDown && ev.Button == 0 {
		g.pressOrder = slices.Clone(g.renderedOrder)
		g.hasPressOrder = true
	}
}

func (g *dragOrderGuard) acceptDrop(currentOrder []string) bool {
	if g == nil || !g.hasPressOrder {
		return true
	}
	pressOrder := g.pressOrder
	g.pressOrder = nil
	g.hasPressOrder = false
	return slices.Equal(pressOrder, currentOrder)
}

func channelSelectionIDs(items []model.Channel, isFavList bool) []string {
	ids := make([]string, len(items))
	for i := range items {
		ids[i] = itemSelectionID(items[i], isFavList)
	}
	return ids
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
) {
	if a.pagesExtra().consumeMarqueeClickSuppress() {
		// A drag-box selection just chose the cards under the pointer; the release click of
		// the card it started on must not toggle that card back out.
		*selectedID = eid
		gs.Focus(c)
		return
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
	next := slices.Clone(cfg.BanCategoryList)
	if idx := slices.Index(next, cat); idx >= 0 {
		next = slices.Delete(next, idx, idx+1)
	} else {
		next = append(next, cat)
	}
	if a.store != nil {
		newRev, err := a.store.UpdateConfigBanCategories(cfg.ID, next)
		if err != nil {
			a.setNotice(a.locText("更新分类可见性失败：")+err.Error(), true)
			return
		}
		if newRev != cfg.Rev+1 {
			// A concurrent background refresh committed before this toggle; reload full row so channels stay in sync.
			if fresh, getErr := a.store.GetConfig(cfg.ID); getErr == nil {
				fresh.NormalizeDefaults()
				fresh.Selected = cfg.Selected
				*cfg = *fresh
				a.markConfigChannelsLoaded(cfg.ID)
			} else {
				cfg.BanCategoryList = next
				cfg.Rev = newRev
				// Never keep stale channels under a current revision: a later channel
				// mutation would CAS them over the intervening write. Force a reload.
				cfg.Channels = nil
				delete(a.channelsLoaded, cfg.ID)
			}
		} else {
			cfg.BanCategoryList = next
			cfg.Rev = newRev
		}
	} else {
		cfg.BanCategoryList = next
	}
	a.bumpConfigRev(cfg.ID)
	if a.selectedFilter == cat && slices.Contains(next, cat) {
		a.selectedFilter = ""
	}
	a.invalidateOtherWindows()
}

// refreshMissingPreviewsForActive triggers thumbnail fetches for channels in the active config without cached previews.
func (a *app) refreshMissingPreviewsForActive() {
	cfg := a.activeConfig()
	if cfg == nil || a.previewMgr == nil {
		return
	}
	a.previewPaused = false
	if cfg.NoPreview {
		a.setNotice(a.locText("当前配置已关闭预览图"), false)
		return
	}
	queued := 0
	for _, ch := range cfg.Channels {
		if a.selectedFilter != "" && ch.Group() != a.selectedFilter {
			continue
		}
		key := a.channelProbeCacheKey(cfg, ch)
		if _, ok := a.previewMgr.GetThumbnail(key); ok {
			continue
		}
		a.requestChannelPreviewAndLatencyWithToast(cfg, ch, true, false)
		queued++
		if queued >= 32 {
			break
		}
	}
	if queued == 0 {
		a.setNotice(a.locText("当前列表频道均已有预览图"), false)
	} else {
		a.setInfoNotice(fmt.Sprintf(a.locText("已开始刷新 %d 个无预览频道..."), queued))
	}
}

// stopFetchingPreviews pauses thumbnail scheduling and cancels all in-flight thumbnail and latency probes.
func (a *app) stopFetchingPreviews() {
	a.previewPaused = true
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
	if a.store != nil {
		newRev, next, err := a.store.SetAllCategoriesBanned(cfg.ID, banAll)
		if err != nil {
			a.setNotice(a.locText("更新分类可见性失败：")+err.Error(), true)
			return
		}
		if newRev != cfg.Rev+1 {
			if fresh, getErr := a.store.GetConfig(cfg.ID); getErr == nil {
				fresh.NormalizeDefaults()
				fresh.Selected = cfg.Selected
				*cfg = *fresh
				a.markConfigChannelsLoaded(cfg.ID)
			} else {
				cfg.BanCategoryList = next
				cfg.Rev = newRev
				// Same rule as toggleBanCategory: stale channels must not carry a current rev.
				cfg.Channels = nil
				delete(a.channelsLoaded, cfg.ID)
			}
		} else {
			cfg.BanCategoryList = next
			cfg.Rev = newRev
		}
	} else {
		var next []string
		if banAll {
			cats := cfg.CategoryList
			if len(cats) == 0 {
				cats = model.ExtractCategories(cfg.Channels)
			}
			next = slices.Clone(cats)
		}
		cfg.BanCategoryList = next
	}
	a.bumpConfigRev(cfg.ID)
	if banAll {
		a.selectedFilter = ""
	}
	a.invalidateOtherWindows()
}

// commitConfigMutationCAS applies mutate to a clone of cfg and persists the clone with a
// SQLite compare-and-swap on cfg.Rev. When a concurrent writer (background refresh, another
// edit) bumped the persisted rev first, the fresh row is reloaded into cfg and mutate is
// re-applied on top of it, so the user's change lands exactly once instead of failing with a
// raw ErrConfigConflict. ErrConfigConflict is only returned when the row kept changing
// through all maxAttempts tries.
// A committed change reaches every window that shows the config, so they are asked to repaint.
func (a *app) commitConfigMutationCAS(cfg *model.Config, mutate func(cp *model.Config) error) error {
	if cfg == nil {
		return errors.New("目标配置不存在")
	}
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

func (a *app) addCategoryToConfig(cfg *model.Config, name string) error {
	name = strings.TrimSpace(name)
	if cfg == nil {
		return errors.New("目标配置不存在")
	}
	if err := validateNewCategoryName(name); err != nil {
		return err
	}
	return a.commitConfigMutationCAS(cfg, func(cp *model.Config) error {
		// Re-validate on the reloaded row: a concurrent refresh may have added the same
		// category between the caller's click and this write.
		if slices.Contains(cp.CategoryList, name) {
			return &ChannelCategoryMutationError{Kind: CategoryErrDuplicateName, Category: name}
		}
		cp.CategoryList = append(cp.CategoryList, name)
		return nil
	})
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
		if slices.Contains(cp.CategoryList, newName) {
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
		cp.NormalizeDefaults()
		return nil
	}); err != nil {
		return err
	}
	if a.selectedFilter == oldName {
		a.selectedFilter = newName
	}
	return nil
}

func (a *app) deleteCategoryInConfig(cfg *model.Config, cat string) error {
	if cfg == nil || cat == "" {
		return nil
	}
	if cat == model.FilterAllChannels || cat == model.DefaultUncategorizedGroup {
		return &ChannelCategoryMutationError{Kind: CategoryErrProtected, Category: cat}
	}
	if !isConfigWritable(cfg) {
		return errors.New("仅本地配置和空白配置支持删除分类")
	}
	if err := a.commitConfigMutationCAS(cfg, func(cp *model.Config) error {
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
		cp.NormalizeDefaults()
		return nil
	}); err != nil {
		return err
	}
	if a.selectedFilter == cat {
		a.selectedFilter = ""
	}
	return nil
}

func (a *app) openCategoryManageModal(cfg *model.Config) {
	if cfg == nil {
		return
	}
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
	tk := lobeTokens(c)
	extra := a.pagesExtra()
	// Keep the modal inside a 720×480 window: its width shrinks with the window, and the list
	// shortens so the header, search, add row and buttons all stay on screen.
	winW, winH := c.Size()
	modalW := float32(480)
	if winW > 0 {
		modalW = min(modalW, max(float32(320), winW-48))
	}
	maxListH := float32(280)
	if winH > 0 {
		maxListH = min(maxListH, max(float32(110), winH-220))
	}
	// A new search is a new list: a pending inline delete confirmation belongs to a row the
	// search has just hidden.
	if extra.catSearchSeen != a.catSearchQuery {
		extra.catSearchSeen = a.catSearchQuery
		extra.catDeleteConfirmName = ""
	}
	lobeModalKeyed(c, "modal-cat-manage", &a.catModalOpen, func() {
		cfg := a.findConfigByID(a.catModalCfgID)
		ui.Column(c).Width(modalW).Gap(12).Children(func() {
			lobeModalHeader(c, a.locText("频道分类"), false, "cat-close", a.locText("完成"), func() {
				a.catModalOpen = false
				extra.catDeleteConfirmName = ""
			})
			if cfg == nil {
				ui.Text(c, a.locText("目标配置不存在")).FontSize(13).TextColor(tk.TextDescription)
				return
			}
			cats := cfg.CategoryList
			if len(cats) == 0 {
				cats = model.ExtractCategories(cfg.Channels)
			}
			counts := make(map[string]int, len(cats))
			for _, ch := range cfg.Channels {
				counts[ch.Group()]++
			}
			writable := isConfigWritable(cfg)

			// Search + quick bulk Enable/Disable controls (APTV 24-category-management.png).
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Children(func() {
					field.SearchBar(c.Key("cat-search"), &a.catSearchQuery, field.SearchBarProps{
						Placeholder: a.locText("搜索分类"),
						Variant:     field.InputOutlined,
						Size:        theme.Small,
					}).Label(a.locText("搜索分类"))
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
					if err := a.addCategoryToConfig(cfg, a.catNewName); err != nil {
						a.catModalError = err.Error()
					} else {
						a.catNewName = ""
						a.catModalError = ""
					}
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Children(func() {
						in := lobeInput(c.Key("cat-new-input"), &a.catNewName, a.locText("新增频道分类名称"), false, a.catModalError != "")
						in.AutoFocus()
						if in.Submitted() {
							addCategory()
						}
					})
					if action.Button(c.Key("cat-new-add"), a.locText("新增分类"), action.ButtonProps{
						Variant: action.Primary,
						Size:    theme.Small,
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
						for i, cat := range filtered {
							if i > 0 {
								layout.Divider(c, layout.DividerProps{})
							}
							enabled := !slices.Contains(cfg.BanCategoryList, cat)
							ui.Row(c.Key("cat-row-"+cat)).FillWidth().AlignItems(ui.Center).Gap(8).Padding(5, 0).Children(func() {
								if writable && a.catRenameOrig == cat {
									saveRename := func() {
										if err := a.renameCategoryInConfig(cfg, cat, a.catRenameNew); err != nil {
											a.catModalError = err.Error()
										} else {
											a.catRenameOrig = ""
											a.catRenameNew = ""
											a.catModalError = ""
											extra.catDeleteConfirmName = ""
										}
									}
									ui.Column(c).Grow(1).MinWidth(0).Children(func() {
										in := lobeInput(c.Key("cat-ren-in-"+cat), &a.catRenameNew, a.locText("分类名称"), false, false)
										in.AutoFocus()
										if in.Submitted() {
											saveRename()
										}
										if in.Shortcut(0, ui.KeyEscape) {
											a.catRenameOrig = ""
										}
									})
									if action.Button(c.Key("cat-ren-ok-"+cat), a.locText("保存"), action.ButtonProps{
										Variant: action.Primary,
										Size:    theme.Small,
									}).Clicked() {
										saveRename()
									}
									if action.Button(c.Key("cat-ren-cancel-"+cat), a.locText("取消"), action.ButtonProps{
										Variant: action.Text,
										Size:    theme.Small,
									}).Clicked() {
										a.catRenameOrig = ""
									}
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
								if writable {
									if extra.catDeleteConfirmName == cat {
										// Deleting a category reassigns its channels, so it takes a
										// second, explicit click, with 取消 to back out.
										if action.Button(c.Key("cat-del-confirm-"+cat), a.locText("确认删除"), action.ButtonProps{
											Variant: action.Default,
											Size:    theme.Small,
										}).TextColor(tk.Error).Clicked() {
											if err := a.deleteCategoryInConfig(cfg, cat); err != nil {
												a.catModalError = err.Error()
											} else {
												extra.catDeleteConfirmName = ""
											}
										}
										if action.Button(c.Key("cat-del-cancel-"+cat), a.locText("取消"), action.ButtonProps{
											Variant: action.Text,
											Size:    theme.Small,
										}).Clicked() {
											extra.catDeleteConfirmName = ""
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
								sw := choice.Switch(c.Key("cat-sw-"+cat), &enabled, choice.SwitchProps{Size: 0})
								if sw.Changed() {
									a.toggleBanCategory(cfg, cat)
								}
							})
						}
					})
				}).FillWidth().MaxHeight(maxListH)
			})
		})
	})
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
	tk := lobeTokens(c)
	winW, winH := c.Size()
	modalW := float32(460)
	if winW > 0 {
		modalW = min(modalW, max(float32(320), winW-48))
	}
	maxBodyH := float32(360)
	if winH > 0 {
		maxBodyH = min(maxBodyH, max(float32(160), winH-140))
	}
	lobeModalKeyed(c, "modal-ch-detail", &a.detailChModalOpen, func() {
		ch := a.detailCh
		ui.Column(c).Width(modalW).Gap(12).Children(func() {
			lobeModalHeader(c, a.locText("频道详情"), false, "ch-detail-close", a.locText("关闭"), func() {
				a.detailChModalOpen = false
			})
			if ch == nil {
				return
			}
			rows := [][2]string{
				{a.locText("频道名称"), ch.Name()},
				{a.locText("所属分类"), ch.Group()},
				{"EPG ID", ch.TvgID()},
				{a.locText("EPG 名称"), ch.TvgName()},
				{a.locText("台标链接"), ch.TvgLogo()},
				{a.locText(chDetailURLRowLabel), ch.URL()},
			}
			if ua := strings.TrimSpace(ch[model.KeyHTTPUserAgent]); ua != "" {
				rows = append(rows, [2]string{"User-Agent", ua})
			}
			if ref := strings.TrimSpace(ch[model.KeyHTTPReferrer]); ref != "" {
				rows = append(rows, [2]string{"Referer", ref})
			}
			if cs := strings.TrimSpace(ch[model.KeyCatchupSource]); cs != "" {
				rows = append(rows, [2]string{a.locText("回看规则"), cs})
			}
			if ch.SubChannelCount() > 0 {
				rows = append(rows, [2]string{a.locText("备选线路"), fmt.Sprintf(a.locText("%d 条"), ch.SubChannelCount()+1)})
			}
			layout.Block(c, layout.BlockProps{
				Variant: layout.BlockOutlined,
			}).FillWidth().Radius(tk.BorderRadius).Clip().Children(func() {
				layout.ScrollArea(c.Key("ch-detail-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Children(func() {
						first := true
						for _, r := range rows {
							val := strings.TrimSpace(r[1])
							if val == "" {
								val = "--"
							}
							if !first {
								layout.Divider(c, layout.DividerProps{})
							}
							first = false
							ui.Row(c).FillWidth().Padding(9, 12).Gap(12).AlignItems(ui.Center).Children(func() {
								ui.Text(c, r[0]).FontSize(12).TextColor(tk.TextDescription).Width(76).Shrink(0)
								ui.Text(c, val).FontSize(12.5).TextColor(tk.Text).Selectable().Grow(1).MinWidth(0)
								if r[0] == a.locText(chDetailURLRowLabel) && ch.URL() != "" {
									action.CopyButton(c.Key("ch-detail-copy-url"), ch.URL(), action.CopyButtonProps{Size: theme.Small}).Shrink(0)
								}
							})
						}
					})
				}).FillWidth().MaxHeight(maxBodyH)
			})
		})
	})
}

// chDetailURLRowLabel names the channel detail row whose value the copy button copies; it is
// compared untranslated, and only shown translated.
const chDetailURLRowLabel = "播放地址"

// deepLinkPlayUnsupportedURLNotice is the error shown for a play deep link whose url is not a
// network stream. It names no url: a toast shows its whole title, and reads it aloud.
const deepLinkPlayUnsupportedURLNotice = "深链播放已拒绝：仅支持 http、https、rtsp、rtmp、udp、rtp 等网络直播流地址，不能打开本地文件"

// handleDeepLink handles aptv:// and kankan:// URLs (APTV Ch. 4.10).
func (a *app) handleDeepLink(rawURL string) {
	dl, err := model.ParseDeepLink(rawURL)
	if err != nil {
		a.setNotice(a.locText("深链解析失败：")+err.Error(), true)
		return
	}
	if dl.Action == "play" {
		// A play deep link is handed over by another app, a browser or a script, so the user never
		// chose what it points at. It may only open a network stream: file:// and the other local
		// schemes would play any file on this machine, as the channel has no config of its own.
		if !m3u.IsSupportedStreamURL(dl.URL) {
			a.focusMainWindow()
			a.setNotice(deepLinkPlayUnsupportedURLNotice, true)
			a.invalidateOtherWindows()
			return
		}
		name := dl.Title
		if name == "" {
			name = "深链播放"
		}
		ch := model.Channel{
			model.KeyName:              name,
			model.KeyURL:               dl.URL,
			model.KeyGroupTitle:        "快速播放",
			model.KeyHTTPUserAgent:     dl.UserAgent,
			model.KeyHTTPReferrer:      dl.Referer,
			model.KeyHTTPHeader:        dl.Headers,
			model.KeySkipGlobalHeaders: "1",
		}
		ch.EnsureKey()
		a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
		return
	}
	a.focusMainWindow()
	a.stopLANUploadServer()
	a.closeAddChannelModal()
	a.editCfgModalOpen = false
	a.deleteConfirmOpen = false
	a.editChModalOpen = false
	a.detailChModalOpen = false
	a.catModalOpen = false
	a.batchMoveModalOpen = false
	a.configsBatchDeleteOpen = false
	a.configsBatchDeleteIDs = nil
	a.guideModalOpen = false
	a.channelMenuOpenKey = ""
	a.batchSelectMode = false
	clear(a.batchSelected)
	extra := a.pagesExtra()
	extra.batchDeleteConfirmOpen = false
	extra.batchDeleteIDs = nil
	extra.catDeleteConfirmName = ""
	a.activeTab = "configs"
	switch dl.Type {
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
	a.formUA = dl.UserAgent
	a.formReferer = dl.Referer
	a.formHeaders = dl.Headers
	if a.formEPGURL != "" || a.formUA != "" || a.formReferer != "" || a.formHeaders != "" {
		a.formAdvancedOpen = true
	}
	a.setNotice(a.locText("已从深链预填配置表单"), false)
}
