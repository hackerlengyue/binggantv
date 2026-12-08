package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"image"
	_ "image/png"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"weak"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/netimage"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/player"
	"binggantv/internal/preview"
	"binggantv/internal/source"
	"binggantv/internal/store"
	"binggantv/internal/subtitle"
)

// defaultMTranServerIndicator mirrors internal/subtitle's built-in MTranServer address so the
// Settings sheet can show it while subMTranCustom is off (APTV Ch. 9.3).
const defaultMTranServerIndicator = "https://mt.aptv.app"

//go:embed resources/icon.png
var embeddedAppIconPNG []byte

type asrDownloadHandle struct {
	id     uint64
	cancel context.CancelFunc
}

type asrDownloadProgressState struct {
	mu      sync.Mutex
	percent float32
	known   bool
}

var (
	aboutAppIconOnce sync.Once
	aboutAppIconBmp  *ui.Bitmap

	// asrDownloadCancels stores the active cancel handle per *app so users can cancel
	// an in-progress ASR model download without touching app's struct layout.
	asrDownloadCancels sync.Map // map[*app]*asrDownloadHandle
	asrDownloadSeq     atomic.Uint64

	// asrDownloadProgress stores the active download progress per *app for feedback.Progress.
	asrDownloadProgress sync.Map // map[*app]*asrDownloadProgressState

	// logoIndexInFlight deduplicates background LogoResolver.Index() triggers from Settings.
	logoIndexInFlight sync.Map // map[*preview.LogoResolver]struct{}

	// A job is both the busy flag and the token required to publish its result.
	settingsAsyncJobs sync.Map // map[settingsJobKey]*settingsJob

	// dlnaGuardProxies holds the active loopback destination-guard proxy per *app for
	// non-loopback HTTP(S) media pushed via the DLNA receiver so private LAN origins
	// cannot pivot via redirects, DNS rebinding, or HLS manifests to loopback/IMDS.
	dlnaGuardProxies sync.Map // map[*app]*dlnaGuardProxy

	// dlnaGuardLastProxy remembers the exact loopback URL and origin of the most
	// recent guard proxy per *app. The live map entry is deleted on Stop, but
	// Recently Played still has to recognize that exact URL (host+port+path)
	// when deciding whether a recorded route belongs to a cast.
	dlnaGuardLastProxy sync.Map // map[*app]dlnaGuardProxyIdentity

	// dlnaCastGuardJobs deduplicates asynchronous guard-proxy setup per receiver
	// run and media generation so SetAVTransportURI and the Play that follows it
	// share one loopback listener.
	dlnaCastGuardJobs sync.Map // map[dlnaCastGuardJobKey]*dlnaCastGuardJob

	// dlnaPendingRenderings tracks the latest receiver rendering state
	// (Volume/Muted) for the active (recvGen, mediaGen) pair. All reads and
	// writes run under app.dlnaPositionMu so SetVolume/SetMute received while an
	// async guard proxy is still opening are faithfully applied when the cast
	// opens, and stale generations can never clobber a newer cast.
	dlnaPendingRenderings sync.Map // map[*app]*dlnaPendingRendering

	// dlnaLocalPlaybackSeqs tracks a monotonic per-app sequence incremented
	// whenever the user initiates local/non-DLNA playback, switches channels,
	// or closes the player. All reads and writes run under app.dlnaPositionMu
	// so any earlier DLNA cast (including an in-flight async guard setup) sees
	// that local playback superseded it and never replaces the newer session.
	dlnaLocalPlaybackSeqs sync.Map // map[*app]uint64

	// pendingRestoreCheckpoints stores the playback_progress snapshot committed by a
	// backup restore while storeRestorePending is true so applyRestoredBackupState
	// can invalidate and roll back any async checkpoint written during the gap.
	pendingRestoreCheckpoints sync.Map // map[*app][]model.PlaybackProgress
)

var (
	dlnaAWSIPv6IMDSAddr = netip.MustParseAddr("fd00:ec2::254")
	errDLNAGuardBlocked = errors.New("DLNA media destination blocked")
)

const maxDLNAGuardPlaylistBytes = 8 << 20

type dlnaGuardProxy struct {
	mu        sync.Mutex
	gen       uint64
	originURL string
	localURL  string
	// allowPrivateLAN records the destination policy the proxy was built with so a
	// hostname-based LAN cast can be distinguished from a public-only one.
	allowPrivateLAN bool
	// stopAfter is the context.AfterFunc handle that re-runs stop when the app or
	// receiver context is canceled. It is written and read under mu because an
	// already-canceled context can fire the callback before the handle is stored.
	stopAfter func() bool
	stopOnce  sync.Once
	stopped   atomic.Bool
	stopFn    func()
}

func (p *dlnaGuardProxy) stop() {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		p.stopped.Store(true)
		p.mu.Lock()
		stopAfter := p.stopAfter
		p.mu.Unlock()
		if stopAfter != nil {
			stopAfter()
		}
		if p.stopFn != nil {
			p.stopFn()
		}
	})
}

// live reports whether the proxy's listener is still serving.
func (p *dlnaGuardProxy) live() bool {
	return p != nil && !p.stopped.Load()
}

// dlnaGuardProxyIdentity is the exact loopback route a guard proxy served.
type dlnaGuardProxyIdentity struct {
	localURL  string
	originURL string
}

// dlnaCastGuardJobKey identifies one asynchronous guard-proxy setup. The media
// generation advances on every SetAVTransportURI and Stop, and localSeq
// advances whenever user-initiated local playback supersedes a pending cast, so
// a fresh Play after local supersede gets its own clean guard job instead of
// reusing an older job's pending seek or pause state.
type dlnaCastGuardJobKey struct {
	app      *app
	recvGen  uint64
	mediaGen uint64
	localSeq uint64
}

// dlnaCastGuardJob carries the latest Play/Pause, Seek, and receiver command
// sequence intent for a SetAVTransportURI that is still resolving its guard
// proxy. The receive callbacks run on the UI thread, so these fields are
// updated on receipt and applied atomically once the proxy finishes opening.
type dlnaCastGuardJob struct {
	play    atomic.Bool
	hasSeek atomic.Bool
	seekPos atomic.Int64 // time.Duration nanoseconds
	cmdSeq  atomic.Uint64
}

func (j *dlnaCastGuardJob) bumpCmdSeq(seq uint64) {
	if j == nil || seq == 0 {
		return
	}
	for {
		prev := j.cmdSeq.Load()
		if seq <= prev || j.cmdSeq.CompareAndSwap(prev, seq) {
			return
		}
	}
}

// dlnaPendingRendering holds the latest rendering controls received for one
// receiver run and media generation. Access is serialized by app.dlnaPositionMu.
type dlnaPendingRendering struct {
	recvGen           uint64
	mediaGen          uint64
	volume            int
	muted             bool
	hasVolume         bool
	hasMuted          bool
	hasRenderingState bool
}

// dlnaCastGuardCreateHook is an optional test seam invoked by the async guard
// setup worker right before createDLNAGuardProxy so tests can hold proxy setup
// open while SOAP transport commands arrive. Nil in production.
var dlnaCastGuardCreateHook func(a *app, rawURL string)

// dlnaCastGuardCreateFunc is an optional test seam replacing createDLNAGuardProxy
// so tests can deterministically simulate guard proxy startup failures. Nil in production.
var dlnaCastGuardCreateFunc func(a *app, rawURL string) (*dlnaGuardProxy, error)

// dlnaCastGuardBeforeApplyHook is an optional test seam invoked on the UI thread
// after async guard completion checks dlnaActiveMediaGen and before
// applyDLNAReceivedCastWithProxy adopts the proxy and opens playback, so tests
// can deterministically inject a superseding Stop or SetAVTransportURI in that
// window. Nil in production.
var dlnaCastGuardBeforeApplyHook func(a *app, rawURL string, proxy *dlnaGuardProxy)

// dlnaCastGuardAfterValidateHook is an optional test seam invoked on the UI
// thread inside applyDLNAReceivedCastWithProxy right before acquiring
// dlnaCastOpenMu, so tests can deterministically inject a superseding Stop or
// SetAVTransportURI right before the serialized cast-open critical section.
// Nil in production.
var dlnaCastGuardAfterValidateHook func(a *app, rawURL string, proxy *dlnaGuardProxy)

// dlnaBeforeTransportStateWritebackHook is an optional test seam invoked right
// before writing transport state back to the DLNA receiver (after app locks
// have been released), so tests can deterministically inject a concurrent SOAP
// Play in that window. Nil in production.
var dlnaBeforeTransportStateWritebackHook func(a *app, mediaGen, cmdSeq uint64, state string)

// dlnaCastOpenChannelFunc is an optional test seam replacing openPlayerChannel
// inside applyDLNAReceivedCastWithProxyForSeq so tests can deterministically
// exercise openPlayerChannel returning false after proxy swap. Nil in production.
var dlnaCastOpenChannelFunc func(a *app, ch model.Channel, play bool, media *dlna.ReceivedMedia) bool

func dlnaISATAPEmbeddedIPv4Addr(ip netip.Addr) (netip.Addr, bool) {
	if !ip.Is6() || ip.Is4In6() {
		return netip.Addr{}, false
	}
	b := ip.As16()
	if (b[8] != 0 && b[8] != 2) || b[9] != 0 || b[10] != 0x5e || b[11] != 0xfe {
		return netip.Addr{}, false
	}
	return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
}

func dlnaHostIsLoopback(host string) bool {
	norm := source.NormalizeMediaHost(host)
	if norm == "" {
		return false
	}
	if ip, err := netip.ParseAddr(norm); err == nil {
		return ip.Unmap().WithZone("").IsLoopback()
	}
	return norm == "localhost" || strings.HasSuffix(norm, ".localhost")
}

func dlnaHostIsPrivateLAN(host string) bool {
	norm := source.NormalizeMediaHost(host)
	if norm == "" {
		return false
	}
	if ip, err := netip.ParseAddr(norm); err == nil {
		ip = ip.Unmap().WithZone("")
		if ip == dlnaAWSIPv6IMDSAddr || !ip.IsPrivate() {
			return false
		}
		if embedded, ok := dlnaISATAPEmbeddedIPv4Addr(ip); ok {
			return !source.IsRestrictedMediaAddr(embedded)
		}
		return true
	}
	return norm == "local" || strings.HasSuffix(norm, ".local")
}

// dlnaGuardResolveHost resolves a DLNA guard destination hostname. It is a package
// variable so tests can inject a resolver, and so the guard proxy's LAN decision and
// its dial-time revalidation use the same lookup path as the rest of the app.
var dlnaGuardResolveHost = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// dlnaPrivateLANHostAllowed reports whether a non-literal hostname (for example
// "nas" or "media.home.arpa") may be treated as a private LAN destination.
//
// The DLNA receiver only reaches this path for a SetAVTransportURI pushed by a
// controller the user authorized on the LAN, so a hostname that resolves solely to
// private addresses is allowed through the same dial-time policy that an RFC 1918
// literal already gets. Loopback, link-local (including the cloud metadata
// endpoints), public, and mixed answers still fail closed: the guard dialer checks
// every resolved address with dlnaDestinationAddrAllowed and rejects the whole
// hostname if any of them is restricted.
func dlnaPrivateLANHostAllowed(host string) bool {
	norm := source.NormalizeMediaHost(host)
	if norm == "" {
		return false
	}
	if ip, err := netip.ParseAddr(norm); err == nil {
		return dlnaHostIsPrivateLAN(ip.String())
	}
	if norm == "localhost" || strings.HasSuffix(norm, ".localhost") {
		return false
	}
	if norm == "local" || strings.HasSuffix(norm, ".local") {
		return true
	}
	if source.IsRestrictedMediaHost(norm) {
		return false
	}
	// Keep the UI-thread pre-check bounded tightly so a slow or hanging
	// resolver never stalls frame handling; dial-time validation in
	// buildDLNAGuardHTTPClient still enforces the full policy off-thread.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	addrs, err := dlnaGuardResolveHost(ctx, norm)
	if err != nil || len(addrs) == 0 {
		return false
	}
	for _, ip := range addrs {
		ip = ip.Unmap().WithZone("")
		if !ip.IsValid() || ip == dlnaAWSIPv6IMDSAddr ||
			ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
			ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() ||
			!ip.IsPrivate() {
			return false
		}
		if embedded, ok := dlnaISATAPEmbeddedIPv4Addr(ip); ok && source.IsRestrictedMediaAddr(embedded) {
			return false
		}
	}
	return true
}

func dlnaDestinationAddrAllowed(ip netip.Addr, allowPrivateLAN bool) bool {
	ip = ip.Unmap().WithZone("")
	if !ip.IsValid() || ip == dlnaAWSIPv6IMDSAddr ||
		ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	if ip.IsPrivate() {
		if !allowPrivateLAN {
			return false
		}
		if embedded, ok := dlnaISATAPEmbeddedIPv4Addr(ip); ok {
			return !source.IsRestrictedMediaAddr(embedded)
		}
		return true
	}
	return !source.IsRestrictedMediaAddr(ip)
}

func dlnaDestinationHostAllowed(host string, allowPrivateLAN bool) bool {
	norm := source.NormalizeMediaHost(host)
	if norm == "" {
		return false
	}
	if ip, err := netip.ParseAddr(norm); err == nil {
		return dlnaDestinationAddrAllowed(ip, allowPrivateLAN)
	}
	if norm == "localhost" || strings.HasSuffix(norm, ".localhost") {
		return false
	}
	if norm == "local" || strings.HasSuffix(norm, ".local") {
		return allowPrivateLAN
	}
	return !source.IsRestrictedMediaHost(norm)
}

func dlnaDestinationURLAllowed(u *url.URL, allowPrivateLAN bool) bool {
	if u == nil || u.Opaque != "" {
		return false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return false
	}
	return dlnaDestinationHostAllowed(u.Hostname(), allowPrivateLAN)
}

// dlnaNonHTTPTargetAllowed validates non-HTTP DLNA receiver/replay media targets.
// Non-HTTP backends resolve hostnames directly without a dial-pinned proxy, so
// hostname-based targets (which could DNS-rebind to loopback, link-local, or
// cloud metadata addresses) are rejected while policy-approved IP literals stay
// playable.
func dlnaNonHTTPTargetAllowed(u *url.URL) bool {
	if u == nil || u.Opaque != "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(u.Scheme)) {
	case "rtsp", "rtsps", "rtmp", "rtmps", "rtp", "udp":
	default:
		return false
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap().WithZone("")
	if ip.IsLoopback() {
		return true
	}
	return dlnaDestinationAddrAllowed(ip, dlnaHostIsPrivateLAN(ip.String()))
}

func dlnaGuardStatusHasBody(code int) bool {
	return code >= 200 && code != http.StatusNoContent && code != http.StatusNotModified
}

func dlnaGuardIsHLSMeta(mediaType, lowerPath string) bool {
	return strings.Contains(mediaType, "mpegurl") ||
		strings.HasSuffix(lowerPath, ".m3u8") ||
		strings.HasSuffix(lowerPath, ".m3u")
}

func dlnaGuardIsDASHMeta(mediaType, lowerPath string) bool {
	return strings.EqualFold(mediaType, "application/dash+xml") ||
		strings.HasSuffix(lowerPath, ".mpd")
}

// dlnaGuardLooksLikeDASHPrefix reports whether body starts with a DASH MPD XML
// document (including a truncated opening <MPD tag within a sniff prefix).
func dlnaGuardLooksLikeDASHPrefix(body []byte) bool {
	if quickPlayLooksLikeDASHManifest(body) {
		return true
	}
	b := bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})
	for {
		b = bytes.TrimLeft(b, " \t\r\n")
		switch {
		case bytes.HasPrefix(b, []byte("<?")):
			end := bytes.Index(b[2:], []byte("?>"))
			if end < 0 {
				return false
			}
			b = b[2+end+2:]
		case bytes.HasPrefix(b, []byte("<!--")):
			end := bytes.Index(b[4:], []byte("-->"))
			if end < 0 {
				return false
			}
			b = b[4+end+3:]
		case bytes.HasPrefix(b, []byte("<!DOCTYPE")):
			end := bytes.IndexByte(b[9:], '>')
			if end < 0 {
				return false
			}
			b = b[9+end+1:]
		default:
			if len(b) < 4 || b[0] != '<' {
				return false
			}
			tag := b[1:]
			// Allow an optional namespace prefix such as <mpd:MPD ...>.
			if colon := bytes.IndexByte(tag, ':'); colon > 0 && colon < 32 {
				validPrefix := true
				for _, ch := range tag[:colon] {
					if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' || ch == '.') {
						validPrefix = false
						break
					}
				}
				if validPrefix {
					tag = tag[colon+1:]
				}
			}
			if !bytes.HasPrefix(tag, []byte("MPD")) {
				return false
			}
			if len(tag) == 3 {
				return true
			}
			switch tag[3] {
			case ' ', '\t', '\r', '\n', '>', '/':
				return true
			}
			return false
		}
	}
}

type dlnaGuardDialFunc func(ctx context.Context, network, addr string) (net.Conn, error)
type dlnaGuardLookupFunc func(ctx context.Context, network, host string) ([]netip.Addr, error)

func buildDLNAGuardHTTPClient(allowPrivateLAN bool, baseDial dlnaGuardDialFunc, lookupIP dlnaGuardLookupFunc) *http.Client {
	if baseDial == nil {
		baseDial = (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	if lookupIP == nil {
		lookupIP = net.DefaultResolver.LookupNetIP
	}
	tr := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if !dlnaDestinationHostAllowed(host, allowPrivateLAN) {
				return nil, errDLNAGuardBlocked
			}
			norm := source.NormalizeMediaHost(host)
			if ip, parseErr := netip.ParseAddr(norm); parseErr == nil {
				ip = ip.Unmap().WithZone("")
				if !dlnaDestinationAddrAllowed(ip, allowPrivateLAN) {
					return nil, errDLNAGuardBlocked
				}
				return baseDial(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			family := "ip"
			switch network {
			case "tcp4":
				family = "ip4"
			case "tcp6":
				family = "ip6"
			}
			ips, err := lookupIP(ctx, family, norm)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, errDLNAGuardBlocked
			}
			allowed := make([]netip.Addr, 0, len(ips))
			for _, ip := range ips {
				ip = ip.Unmap().WithZone("")
				if !dlnaDestinationAddrAllowed(ip, allowPrivateLAN) {
					return nil, errDLNAGuardBlocked
				}
				allowed = append(allowed, ip)
			}
			return netx.DialValidatedIPs(ctx, network, port, allowed, baseDial)
		},
	}
	return &http.Client{
		Transport: tr,
		Timeout:   0,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if !dlnaDestinationURLAllowed(req.URL, allowPrivateLAN) {
				return errDLNAGuardBlocked
			}
			if len(via) > 0 && source.CanonicalOrigin(via[0].URL.String()) != source.CanonicalOrigin(req.URL.String()) {
				for k := range req.Header {
					if !source.IsCrossOriginSafeHeader(k) {
						delete(req.Header, k)
					}
				}
				req.URL.User = nil
				req.Host = ""
			}
			return nil
		},
	}
}

func startDLNAGuardProxyWithPolicy(
	ctx context.Context,
	rawURL string,
	allowPrivateLAN bool,
	baseDial dlnaGuardDialFunc,
	lookupIP dlnaGuardLookupFunc,
) (*dlnaGuardProxy, error) {
	rawURL = strings.TrimSpace(rawURL)
	parsed, err := url.Parse(rawURL)
	if err != nil || !dlnaDestinationURLAllowed(parsed, allowPrivateLAN) {
		return nil, errDLNAGuardBlocked
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	baseAddr := ln.Addr().String()
	client := buildDLNAGuardHTTPClient(allowPrivateLAN, baseDial, lookupIP)
	var allowed source.HLSProxyTargets
	rootToken := allowed.RegisterRoot(rawURL, source.HLSVariables{})
	if ctx == nil {
		ctx = context.Background()
	}
	proxyCtx, proxyCancel := context.WithCancel(ctx)
	ua := defaultPlatformUserAgent()

	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !strings.HasPrefix(req.URL.Path, "/p/") {
			http.Error(w, "forbidden target", http.StatusForbidden)
			return
		}
		leaf := strings.TrimPrefix(req.URL.Path, "/p/")
		if leaf == "" || strings.Contains(leaf, "/") {
			http.Error(w, "forbidden target", http.StatusForbidden)
			return
		}
		tok := leaf
		if dot := strings.IndexByte(tok, '.'); dot > 0 {
			tok = tok[:dot]
		}
		target, inherited, ok := allowed.Lookup(tok)
		if !ok || target == "" {
			http.Error(w, "forbidden target", http.StatusForbidden)
			return
		}
		targetURL, parseErr := url.Parse(target)
		if parseErr != nil || !dlnaDestinationURLAllowed(targetURL, allowPrivateLAN) {
			http.Error(w, "forbidden target", http.StatusForbidden)
			return
		}
		if dlnaGuardIsDASHMeta("", strings.ToLower(targetURL.Path)) {
			http.Error(w, "upstream DASH manifest is not supported", http.StatusBadGateway)
			return
		}
		doUpstream := func(withRange bool) (*http.Response, error) {
			upReq, reqErr := http.NewRequestWithContext(req.Context(), req.Method, target, nil)
			if reqErr != nil {
				return nil, reqErr
			}
			source.ForwardHLSDeliveryDirectives(upReq.URL, req.URL.Query())
			upReq.Header.Set("User-Agent", ua)
			if withRange {
				if rng := strings.TrimSpace(req.Header.Get("Range")); rng != "" {
					upReq.Header.Set("Range", rng)
					if ifRange := strings.TrimSpace(req.Header.Get("If-Range")); ifRange != "" {
						upReq.Header.Set("If-Range", ifRange)
					}
					upReq.Header.Set("Accept-Encoding", "identity")
					return client.Do(upReq)
				}
			}
			upReq.Header.Set("Accept-Encoding", "gzip")
			return client.Do(upReq)
		}
		hadRange := strings.TrimSpace(req.Header.Get("Range")) != ""
		for attempt := 0; attempt < 2; attempt++ {
			resp, doErr := doUpstream(attempt == 0 && hadRange)
			if doErr != nil {
				if errors.Is(doErr, errDLNAGuardBlocked) {
					http.Error(w, "forbidden target", http.StatusForbidden)
					return
				}
				http.Error(w, "upstream media request failed", http.StatusBadGateway)
				return
			}
			if resp.Request != nil && resp.Request.URL != nil && !dlnaDestinationURLAllowed(resp.Request.URL, allowPrivateLAN) {
				_ = resp.Body.Close()
				http.Error(w, "forbidden target", http.StatusForbidden)
				return
			}
			ct := resp.Header.Get("Content-Type")
			mediaType := netx.HTTPMediaType(ct)
			finalURL := targetURL
			if resp.Request != nil && resp.Request.URL != nil {
				finalURL = resp.Request.URL
			}
			lowerPath := strings.ToLower(finalURL.Path)
			if dlnaGuardIsDASHMeta(mediaType, lowerPath) {
				_ = resp.Body.Close()
				http.Error(w, "upstream DASH manifest is not supported", http.StatusBadGateway)
				return
			}
			if req.Method == http.MethodHead {
				for _, h := range []string{"Content-Type", "Content-Length", "Accept-Ranges", "ETag", "Last-Modified"} {
					if v := resp.Header.Get(h); v != "" {
						w.Header().Set(h, v)
					}
				}
				w.WriteHeader(resp.StatusCode)
				_ = resp.Body.Close()
				return
			}
			if !dlnaGuardStatusHasBody(resp.StatusCode) {
				for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
					if v := resp.Header.Get(h); v != "" {
						w.Header().Set(h, v)
					}
				}
				w.WriteHeader(resp.StatusCode)
				_ = resp.Body.Close()
				return
			}
			netx.NormalizeIdentityContentEncoding(resp)
			isPlaylist := dlnaGuardIsHLSMeta(mediaType, lowerPath)
			if resp.StatusCode == http.StatusPartialContent && isPlaylist {
				_ = resp.Body.Close()
				if attempt == 0 && hadRange {
					continue
				}
				http.Error(w, "upstream partial HLS playlist rejected", http.StatusBadGateway)
				return
			}
			if netx.HasGzipEncoding(resp) {
				if resp.StatusCode == http.StatusPartialContent {
					_ = resp.Body.Close()
					if attempt == 0 && hadRange {
						continue
					}
					http.Error(w, "upstream media request failed", http.StatusBadGateway)
					return
				}
				if decErr := netx.DecodeGzipResponse(resp); decErr != nil {
					_ = resp.Body.Close()
					http.Error(w, "upstream media request failed", http.StatusBadGateway)
					return
				}
			} else if netx.HasContentEncoding(resp) {
				_ = resp.Body.Close()
				http.Error(w, "upstream media encoding unsupported", http.StatusBadGateway)
				return
			}

			buf := make([]byte, 64)
			n, _ := io.ReadFull(resp.Body, buf)
			prefix := buf[:n]
			trimmed := bytes.TrimLeft(bytes.TrimPrefix(prefix, []byte{0xEF, 0xBB, 0xBF}), " \t\r\n")
			if bytes.HasPrefix(trimmed, []byte("<")) || strings.EqualFold(mediaType, "application/xml") || strings.EqualFold(mediaType, "text/xml") {
				more := make([]byte, 4096-len(prefix))
				m, _ := io.ReadFull(resp.Body, more)
				if m > 0 {
					prefix = append(prefix, more[:m]...)
				}
			}
			if dlnaGuardLooksLikeDASHPrefix(prefix) {
				_ = resp.Body.Close()
				http.Error(w, "upstream DASH manifest is not supported", http.StatusBadGateway)
				return
			}
			if !isPlaylist && (bytes.HasPrefix(trimmed, []byte("#EXTM3U")) ||
				(resp.StatusCode == http.StatusPartialContent && (bytes.HasPrefix(trimmed, []byte("#EXT-X-")) || bytes.HasPrefix(trimmed, []byte("#EXTINF:"))))) {
				isPlaylist = true
			}
			if isPlaylist {
				if resp.StatusCode == http.StatusPartialContent {
					_ = resp.Body.Close()
					if attempt == 0 && hadRange {
						continue
					}
					http.Error(w, "upstream partial HLS playlist rejected", http.StatusBadGateway)
					return
				}
				var body strings.Builder
				_, _ = body.Write(prefix)
				limit := int64(maxDLNAGuardPlaylistBytes+1) - int64(len(prefix))
				_, cpErr := io.Copy(&body, io.LimitReader(resp.Body, limit))
				_ = resp.Body.Close()
				if cpErr != nil || body.Len() > maxDLNAGuardPlaylistBytes {
					http.Error(w, "upstream HLS playlist read failed", http.StatusBadGateway)
					return
				}
				text := body.String()
				if dlnaGuardLooksLikeDASHPrefix([]byte(text)) {
					http.Error(w, "upstream DASH manifest is not supported", http.StatusBadGateway)
					return
				}
				if strings.Contains(text, "#EXTM3U") {
					if resp.StatusCode < 200 || resp.StatusCode >= 300 {
						http.Error(w, "upstream HLS playlist status rejected", http.StatusBadGateway)
						return
					}
					batch := allowed.NewBatch()
					rewritten, rwErr := source.RewriteProxyHLSPlaylistWithVariablesBoundedErr(
						text,
						finalURL,
						inherited,
						maxDLNAGuardPlaylistBytes,
						func(absURL, ext string, childVars source.HLSVariables) (string, error) {
							childURL, cErr := url.Parse(absURL)
							if cErr != nil || !dlnaDestinationURLAllowed(childURL, allowPrivateLAN) {
								return "", errDLNAGuardBlocked
							}
							childTok, regErr := batch.Register(absURL, childVars)
							if regErr != nil {
								return "", regErr
							}
							return "http://" + baseAddr + "/p/" + childTok + ext, nil
						},
					)
					if rwErr != nil {
						batch.Abort()
						if errors.Is(rwErr, errDLNAGuardBlocked) {
							http.Error(w, "forbidden target", http.StatusForbidden)
							return
						}
						http.Error(w, "upstream HLS playlist rewrite failed", http.StatusBadGateway)
						return
					}
					if cErr := batch.Commit(); cErr != nil {
						batch.Abort()
						http.Error(w, "upstream HLS playlist rewrite failed", http.StatusBadGateway)
						return
					}
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl; charset=utf-8")
					w.Header().Set("Cache-Control", "no-store")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, rewritten)
					return
				}
				if ct != "" {
					w.Header().Set("Content-Type", ct)
				}
				w.WriteHeader(resp.StatusCode)
				_, _ = io.WriteString(w, text)
				return
			}
			for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
				if v := resp.Header.Get(h); v != "" {
					w.Header().Set(h, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			if len(prefix) > 0 {
				if _, wErr := w.Write(prefix); wErr != nil {
					_ = resp.Body.Close()
					return
				}
			}
			_, _ = io.Copy(w, resp.Body)
			_ = resp.Body.Close()
			return
		}
	})

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return proxyCtx },
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	ext := ""
	if lower := strings.ToLower(parsed.Path); strings.HasSuffix(lower, ".m3u8") {
		ext = ".m3u8"
	} else if strings.HasSuffix(lower, ".mp4") {
		ext = ".mp4"
	} else if strings.HasSuffix(lower, ".ts") {
		ext = ".ts"
	}
	localURL := "http://" + baseAddr + "/p/" + rootToken + ext
	p := &dlnaGuardProxy{
		originURL:       rawURL,
		localURL:        localURL,
		allowPrivateLAN: allowPrivateLAN,
	}
	p.stopFn = func() {
		proxyCancel()
		_ = srv.Close()
		client.CloseIdleConnections()
	}
	// A context that is already canceled runs the callback immediately on its own
	// goroutine, so the handle must be published under mu before p.stop can read it.
	stopAfter := context.AfterFunc(ctx, p.stop)
	p.mu.Lock()
	p.stopAfter = stopAfter
	p.mu.Unlock()
	return p, nil
}

func (a *app) stopDLNAGuardProxy() {
	if a == nil {
		return
	}
	if v, ok := dlnaGuardProxies.LoadAndDelete(a); ok {
		if p, ok := v.(*dlnaGuardProxy); ok && p != nil {
			p.stop()
		}
	}
}

func (a *app) stopDLNAGuardProxyIfMatch(gen uint64, localURL string) {
	if a == nil || localURL == "" {
		return
	}
	if v, ok := dlnaGuardProxies.Load(a); ok {
		if p, ok := v.(*dlnaGuardProxy); ok && p != nil && p.gen == gen && p.localURL == localURL {
			if dlnaGuardProxies.CompareAndDelete(a, p) {
				p.stop()
			}
		}
	}
}

func (a *app) currentDLNAGuardProxyURL(gen uint64, originURL string) string {
	if a == nil || originURL == "" {
		return ""
	}
	if v, ok := dlnaGuardProxies.Load(a); ok {
		if p, ok := v.(*dlnaGuardProxy); ok && p != nil {
			if !p.live() {
				// The context that owned the proxy was canceled without going
				// through stopDLNAGuardProxy; drop the dead entry instead of
				// handing the player a closed loopback listener.
				dlnaGuardProxies.CompareAndDelete(a, p)
				return ""
			}
			if p.gen == gen && p.originURL == originURL {
				return p.localURL
			}
		}
	}
	return ""
}

func (a *app) ensureDLNAGuardProxyURL(gen uint64, rawURL string) (string, error) {
	if existing := a.currentDLNAGuardProxyURL(gen, rawURL); existing != "" {
		return existing, nil
	}
	a.stopDLNAGuardProxy()
	p, err := a.createDLNAGuardProxy(rawURL)
	if err != nil {
		return "", err
	}
	if !p.live() {
		p.stop()
		return "", errDLNAGuardBlocked
	}
	localURL := a.adoptDLNAGuardProxy(gen, p)
	if localURL == "" {
		return "", errDLNAGuardBlocked
	}
	return localURL, nil
}

// createDLNAGuardProxy resolves the destination policy and binds the loopback
// listener without publishing the proxy. It does the DNS pre-check, so callers
// on the UI thread must hand it to a worker (the receive path does); the
// synchronous ensure path is for callers that are already off the UI thread or
// have no dispatcher.
func (a *app) createDLNAGuardProxy(rawURL string) (*dlnaGuardProxy, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, errDLNAGuardBlocked
	}
	// A hostname such as "nas" or "media.home.arpa" is not a private IP literal or
	// .local mDNS name, but the receiver already accepted it from an authorized LAN
	// controller. Treat it as private LAN only when the resolver maps every address
	// to private space; the guard dialer still rejects loopback, link-local, IMDS,
	// public, and mixed answers at connection time.
	allowPrivateLAN := dlnaHostIsPrivateLAN(parsed.Hostname())
	if !allowPrivateLAN {
		allowPrivateLAN = dlnaPrivateLANHostAllowed(parsed.Hostname())
	}
	return startDLNAGuardProxyWithPolicy(a.baseContext(), rawURL, allowPrivateLAN, nil, nil)
}

// adoptDLNAGuardProxy publishes a fully-built proxy as the app's active guard,
// replacing and stopping any previous one. It must run on the UI thread so the
// generation check and the publish are ordered with receiver Stop/restart.
func (a *app) adoptDLNAGuardProxy(gen uint64, p *dlnaGuardProxy) string {
	if a == nil || p == nil || !p.live() {
		if p != nil {
			p.stop()
		}
		return ""
	}
	p.gen = gen
	if prev, loaded := dlnaGuardProxies.Swap(a, p); loaded {
		if old, ok := prev.(*dlnaGuardProxy); ok && old != nil && old != p {
			old.stop()
		}
	}
	dlnaGuardLastProxy.Store(a, dlnaGuardProxyIdentity{localURL: p.localURL, originURL: p.originURL})
	a.ensureAppShutdownCleanup()
	return p.localURL
}

// appShutdownCleanupOnce deduplicates the one package-level shutdown cleanup
// registered per app: it stops any live DLNA guard proxy and drops a restore
// checkpoint snapshot left by an import that shutdown interrupted.
var appShutdownCleanupOnce sync.Map // map[*app]struct{}

// ensureAppShutdownCleanup registers the shared per-app shutdown cleanup once.
func (a *app) ensureAppShutdownCleanup() {
	if a == nil {
		return
	}
	if _, loaded := appShutdownCleanupOnce.LoadOrStore(a, struct{}{}); loaded {
		return
	}
	a.registerShutdownCleanup(func(context.Context) {
		a.stopDLNAGuardProxy()
		dlnaGuardLastProxy.Delete(a)
		pendingRestoreCheckpoints.Delete(a)
		dlnaCastGuardJobs.Range(func(k, _ any) bool {
			if key, ok := k.(dlnaCastGuardJobKey); ok && key.app == a {
				dlnaCastGuardJobs.Delete(k)
			}
			return true
		})
		a.dlnaPositionMu.Lock()
		dlnaPendingRenderings.Delete(a)
		dlnaLocalPlaybackSeqs.Delete(a)
		a.dlnaPositionMu.Unlock()
		appShutdownCleanupOnce.Delete(a)
	})
}

type settingsJobKey struct {
	app  *app
	name string
}

type settingsJob struct {
	key         settingsJobKey
	ctx         context.Context
	stopCleanup func() bool
}

func (a *app) settingsJobRunning(name string) bool {
	_, ok := settingsAsyncJobs.Load(settingsJobKey{a, name})
	return ok
}

func (a *app) beginSettingsJob(name string) *settingsJob {
	// baseContext falls back to Background for apps without a lifetime context.
	job := &settingsJob{key: settingsJobKey{a, name}, ctx: a.baseContext()}
	if job.ctx.Err() != nil || a.isShuttingDown() {
		return nil
	}
	if _, busy := settingsAsyncJobs.LoadOrStore(job.key, job); busy {
		return nil
	}
	job.stopCleanup = context.AfterFunc(job.ctx, func() {
		// Shutdown can discard queued UI callbacks.
		settingsAsyncJobs.CompareAndDelete(job.key, job)
	})
	a.publishUI(changeSettings)
	return job
}

func (j *settingsJob) current() bool {
	active, _ := settingsAsyncJobs.Load(j.key)
	return active == j && j.ctx.Err() == nil
}

func (j *settingsJob) finish() {
	j.stopCleanup()
	settingsAsyncJobs.CompareAndDelete(j.key, j)
}

func (j *settingsJob) complete(changes uiChange, apply func()) {
	j.key.app.dispatchUI(changes, func() {
		defer j.finish()
		if apply != nil && j.current() && !j.key.app.isShuttingDown() {
			apply()
		}
	})
}

func (a *app) dlnaRecvTransitioning() bool {
	return a.settingsJobRunning("dlnaRecv")
}

func (a *app) buildDLNAGuardProxy(rawURL string) (*dlnaGuardProxy, error) {
	if fn := dlnaCastGuardCreateFunc; fn != nil {
		return fn(a, rawURL)
	}
	return a.createDLNAGuardProxy(rawURL)
}

// currentDLNALocalPlaybackSeqLocked returns the current local-playback
// superseding sequence for a. Callers must hold a.dlnaPositionMu.
func (a *app) currentDLNALocalPlaybackSeqLocked() uint64 {
	if a == nil {
		return 0
	}
	if v, ok := dlnaLocalPlaybackSeqs.Load(a); ok {
		if seq, ok := v.(uint64); ok {
			return seq
		}
	}
	return 0
}

// isDLNAMediaCurrentLocked reports whether (myGen, mediaGen) is still the
// active DLNA cast and has not been superseded by newer local playback.
// Callers must hold a.dlnaPositionMu.
func (a *app) isDLNAMediaCurrentLocked(myGen, mediaGen, castLocalSeq uint64) bool {
	if a == nil || a.dlnaRecvActiveGen != myGen || a.dlnaActiveMediaGen != mediaGen {
		return false
	}
	return a.currentDLNALocalPlaybackSeqLocked() == castLocalSeq
}

func (a *app) writeDLNAReceivedTransportState(recv *dlna.Receiver, mediaGen, cmdSeq uint64, state string, asyncWhenNoDispatcher bool) {
	if recv == nil || mediaGen == 0 || state == "" {
		return
	}
	apply := func() {
		if hook := dlnaBeforeTransportStateWritebackHook; hook != nil {
			hook(a, mediaGen, cmdSeq, state)
		}
		if cmdSeq != 0 {
			recv.SetTransportStateForCommand(mediaGen, cmdSeq, state)
		} else {
			recv.SetTransportStateForMedia(mediaGen, state)
		}
	}
	if asyncWhenNoDispatcher && a != nil && !a.hasDispatcher() {
		go apply()
		return
	}
	apply()
}

// supersedePendingDLNACast records that user-initiated local playback (or
// explicit player close/channel switch) has superseded any earlier DLNA cast
// that may still be completing async guard setup, and notifies the receiver
// that the superseded (mediaGen, commandSeq) revision is STOPPED without
// violating the lock order (receiver cmdLock -> dlnaCastOpenMu -> dlnaPositionMu).
func (a *app) supersedePendingDLNACast() {
	if a == nil {
		return
	}
	a.ensureAppShutdownCleanup()
	a.clearDLNAPendingSeek()
	if !a.dlnaDeferRecvState {
		a.dlnaCastOpenMu.Lock()
	}
	a.dlnaPositionMu.Lock()
	nextSeq := a.currentDLNALocalPlaybackSeqLocked() + 1
	dlnaLocalPlaybackSeqs.Store(a, nextSeq)
	supersededGen := a.dlnaActiveMediaGen
	supersededCmdSeq := a.dlnaActiveCommandSeq
	recvActive := a.dlnaRecvActiveGen != 0 && supersededGen != 0
	a.dlnaSeekSeq++
	a.dlnaVolumeSeq++
	a.dlnaMuteSeq++
	dlnaPendingRenderings.Delete(a)
	a.resetDLNAReceivedPositionLocked()
	recv := a.dlnaRecv
	a.dlnaPositionMu.Unlock()
	if !a.dlnaDeferRecvState {
		a.dlnaCastOpenMu.Unlock()
	}
	if recvActive && recv != nil {
		if a.dlnaDeferRecvState {
			a.dlnaDeferredRecvState = "STOPPED"
			a.dlnaDeferredRecvMediaGen = supersededGen
			a.dlnaDeferredRecvCmdSeq = supersededCmdSeq
			return
		}
		a.writeDLNAReceivedTransportState(recv, supersededGen, supersededCmdSeq, "STOPPED", false)
	}
}

// failDLNAReceivedCast reports STOPPED to the DLNA receiver when a cast is
// rejected or its guard proxy fails to start, provided that (myGen, mediaGen,
// cmdSeq, castLocalSeq) is still the current non-superseded command revision.
func (a *app) failDLNAReceivedCast(myGen, mediaGen, cmdSeq, castLocalSeq uint64) {
	if a == nil || mediaGen == 0 {
		return
	}
	a.dlnaPositionMu.Lock()
	current := a.dlnaRecvRunning && a.dlnaRecvGen == myGen &&
		a.isDLNAMediaCurrentLocked(myGen, mediaGen, castLocalSeq) &&
		(cmdSeq == 0 || a.dlnaActiveCommandSeq == cmdSeq)
	if current {
		if cmdSeq == 0 {
			cmdSeq = a.dlnaActiveCommandSeq
		}
		a.dlnaSeekSeq++
		a.dlnaVolumeSeq++
		a.dlnaMuteSeq++
		dlnaPendingRenderings.Delete(a)
		a.resetDLNAReceivedPositionLocked()
	}
	recv := a.dlnaRecv
	a.dlnaPositionMu.Unlock()
	if !current {
		return
	}
	a.clearDLNAPendingSeek()
	if recv == nil {
		return
	}
	if a.dlnaDeferRecvState {
		a.dlnaDeferredRecvState = "STOPPED"
		a.dlnaDeferredRecvMediaGen = mediaGen
		a.dlnaDeferredRecvCmdSeq = cmdSeq
		return
	}
	a.writeDLNAReceivedTransportState(recv, mediaGen, cmdSeq, "STOPPED", true)
}

// dlnaReceiverOnReceive builds the DLNA Receive callback for receiver generation myGen.
// It is the same body startDLNAReceiver installs, lifted out so the Settings async
// start path can install it on the UI thread (where it reads live app state) before
// the goroutine calls Receiver.Start. myGen keeps every event from a superseded
// receiver run out of the player.
func (a *app) dlnaReceiverOnReceive(myGen uint64) func(dlna.ReceivedMedia) {
	return func(media dlna.ReceivedMedia) {
		seek := media.Action == "Seek"
		a.dlnaCastOpenMu.Lock()
		a.dlnaPositionMu.Lock()
		if a.dlnaRecvActiveGen != myGen || media.MediaGen < a.dlnaActiveMediaGen {
			a.dlnaPositionMu.Unlock()
			a.dlnaCastOpenMu.Unlock()
			return
		}
		newMedia := media.MediaGen != a.dlnaActiveMediaGen
		a.dlnaActiveMediaGen = media.MediaGen
		if newMedia || media.CommandSeq > a.dlnaActiveCommandSeq {
			a.dlnaActiveCommandSeq = media.CommandSeq
		}
		castLocalSeq := a.currentDLNALocalPlaybackSeqLocked()
		switch media.Action {
		case "Seek":
			// Publish the target before the SOAP handler acknowledges the command.
			a.dlnaSeekSeq++
			a.dlnaPendingSeekCount.Add(1)
			a.dlnaPosNano.Store(int64(media.Position))
			a.dlnaPosKnown.Store(true)
		case "SetAVTransportURI", "Stop":
			a.dlnaSeekSeq++
			a.dlnaVolumeSeq++
			a.dlnaMuteSeq++
			a.resetDLNAReceivedPositionLocked()
		case "Play":
			if newMedia {
				// Direct media uploads emit Action="Play" with a new MediaGen
				// without a preceding SetAVTransportURI; reset position, duration,
				// and pending sequences atomically before the HTTP handler replies.
				a.dlnaSeekSeq++
				a.dlnaVolumeSeq++
				a.dlnaMuteSeq++
				a.resetDLNAReceivedPositionLocked()
			}
		case "SetVolume":
			a.dlnaVolumeSeq++
		case "SetMute":
			a.dlnaMuteSeq++
		}
		a.recordDLNAPendingRenderingLocked(myGen, media)
		seekSeq := a.dlnaSeekSeq
		volSeq, muteSeq := a.dlnaVolumeSeq, a.dlnaMuteSeq
		a.dlnaPositionMu.Unlock()
		a.dlnaCastOpenMu.Unlock()

		a.dispatchUI(changePlayerChrome|changePlayerTransport, func() {
			if seek {
				defer a.dlnaPendingSeekCount.Add(-1)
			}
			if !a.dlnaRecvRunning || a.dlnaRecvGen != myGen {
				return
			}
			switch media.Action {
			case "SetAVTransportURI", "Play":
				play := media.Action == "Play"
				receiverOwnedUpload := false
				u := strings.TrimSpace(media.URL)
				if localUploadURL := strings.TrimSpace(media.LocalURL); localUploadURL != "" {
					// Verify the local playback URL against the running receiver's
					// currently hosted upload token so sender-supplied URLs can never
					// bypass the destination policy.
					if a.dlnaRecv == nil || !a.dlnaRecv.OwnsUploadedMediaURL(localUploadURL) {
						a.failDLNAReceivedCast(myGen, media.MediaGen, media.CommandSeq, castLocalSeq)
						return
					}
					u = localUploadURL
					receiverOwnedUpload = true
				}
				if u == "" {
					if !play {
						if a.player.dlnaMediaGen < media.MediaGen {
							// Tear the player down while the guard proxy still
							// identifies the cast as the active route. Removing the
							// proxy first makes clearDLNAReceivedMedia see an
							// ordinary session and leave it playing.
							a.clearDLNAReceivedMedia(seekSeq)
							a.stopDLNAGuardProxy()
						}
						return
					}
					u = a.dlnaLastReceivedURL
				}
				if u == "" {
					a.failDLNAReceivedCast(myGen, media.MediaGen, media.CommandSeq, castLocalSeq)
					return
				}
				a.dlnaPositionMu.Lock()
				currentMedia := a.isDLNAMediaCurrentLocked(myGen, media.MediaGen, castLocalSeq)
				a.dlnaPositionMu.Unlock()
				if !currentMedia {
					return
				}
				if !play {
					a.clearDLNAPendingSeek()
					a.resetDLNAReceivedPosition()
				}
				sameMedia := u == a.dlnaLastReceivedURL
				title := strings.TrimSpace(media.Title)
				if title == "" && play && sameMedia {
					title = a.dlnaLastReceivedTitle
				}
				if title == "" {
					title = "接收投屏内容"
				}
				guardedURL := a.currentDLNAGuardProxyURL(myGen, u)
				attached := a.activePlayerAttached() && (a.player.videoAttachedURL == u || (guardedURL != "" && a.player.videoAttachedURL == guardedURL))
				if play && sameMedia && a.player.sessionActive && a.isCurrentDLNAReceivedOrGuardedMedia() &&
					a.player.dlnaMediaGen == media.MediaGen && (attached || a.player.loading) {
					if media.CommandSeq > a.player.dlnaCommandSeq {
						a.player.dlnaCommandSeq = media.CommandSeq
					}
					a.setPlayerPlaying(true)
					return
				}
				// Fail closed: a malformed URL or a scheme that names a local file must
				// never reach the player unvalidated.
				parsed, parseErr := url.Parse(u)
				if parseErr != nil {
					a.failDLNAReceivedCast(myGen, media.MediaGen, media.CommandSeq, castLocalSeq)
					return
				}
				scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
				host := parsed.Hostname()
				if scheme == "" || scheme == "file" {
					a.failDLNAReceivedCast(myGen, media.MediaGen, media.CommandSeq, castLocalSeq)
					return
				}
				playURL := u
				if scheme == "http" || scheme == "https" {
					if !receiverOwnedUpload && !dlnaHostIsLoopback(host) {
						allowPrivateLAN := dlnaHostIsPrivateLAN(host)
						if !dlnaDestinationURLAllowed(parsed, allowPrivateLAN) {
							a.failDLNAReceivedCast(myGen, media.MediaGen, media.CommandSeq, castLocalSeq)
							return
						}
						if guardedURL != "" {
							a.applyDLNAReceivedCastForSeq(myGen, media, u, guardedURL, title, play, castLocalSeq)
							return
						}
						if !a.hasDispatcher() {
							// Headless callers keep the deterministic synchronous
							// setup; there is no UI frame to stall.
							p, proxyErr := a.buildDLNAGuardProxy(u)
							if proxyErr != nil || p == nil || !p.live() {
								if p != nil {
									p.stop()
								}
								a.failDLNAReceivedCast(myGen, media.MediaGen, media.CommandSeq, castLocalSeq)
								return
							}
							a.applyDLNAReceivedCastWithProxyForSeq(myGen, media, u, "", p, title, play, false, 0, true, castLocalSeq)
							return
						}
						// DNS policy resolution and listener setup must not run on the
						// UI thread: a resolver that ignores cancellation would stall
						// frame handling for the whole pre-check budget. The worker
						// publishes only after both generations are revalidated.
						a.startDLNAReceivedCastGuardAsync(myGen, media, u, title, play, castLocalSeq)
						return
					}
				} else {
					if !dlnaNonHTTPTargetAllowed(parsed) {
						a.failDLNAReceivedCast(myGen, media.MediaGen, media.CommandSeq, castLocalSeq)
						return
					}
				}
				a.applyDLNAReceivedCastForSeq(myGen, media, u, playURL, title, play, castLocalSeq)
			case "Pause":
				a.dlnaPositionMu.Lock()
				current := a.isDLNAMediaCurrentLocked(myGen, media.MediaGen, castLocalSeq)
				a.dlnaPositionMu.Unlock()
				if !current {
					return
				}
				key := dlnaCastGuardJobKey{app: a, recvGen: myGen, mediaGen: media.MediaGen, localSeq: castLocalSeq}
				if existing, ok := dlnaCastGuardJobs.Load(key); ok {
					if job, ok := existing.(*dlnaCastGuardJob); ok && job != nil {
						job.play.Store(false)
						job.bumpCmdSeq(media.CommandSeq)
					}
				}
				if a.player.sessionActive && a.player.dlnaMediaGen == media.MediaGen && a.isCurrentDLNAReceivedOrGuardedMedia() {
					if media.CommandSeq > a.player.dlnaCommandSeq {
						a.player.dlnaCommandSeq = media.CommandSeq
					}
					a.setPlayerPlaying(false)
				}
			case "Stop":
				if a.player.dlnaMediaGen < media.MediaGen {
					// Same ordering as the empty-URI path: clear the DLNA session
					// while the proxy URL still proves it owns the player route.
					a.clearDLNAReceivedMedia(seekSeq)
					a.stopDLNAGuardProxy()
				}
			case "SetVolume":
				a.dlnaPositionMu.Lock()
				current := a.dlnaVolumeSeq == volSeq
				a.dlnaPositionMu.Unlock()
				if !current || a.player.dlnaMediaGen != media.MediaGen || !a.isCurrentDLNAReceivedOrGuardedMedia() {
					return
				}
				v := float64(media.Volume) / 100.0
				a.player.volume = min(1, max(0, v))
				a.applyPlayerAudio(true, false)
			case "SetMute":
				a.dlnaPositionMu.Lock()
				current := a.dlnaMuteSeq == muteSeq
				a.dlnaPositionMu.Unlock()
				if !current || a.player.dlnaMediaGen != media.MediaGen || !a.isCurrentDLNAReceivedOrGuardedMedia() {
					return
				}
				a.player.muted = media.Muted
				a.applyPlayerAudio(false, true)
			case "Seek":
				a.dlnaPositionMu.Lock()
				stale := a.dlnaSeekSeq != seekSeq || !a.isDLNAMediaCurrentLocked(myGen, media.MediaGen, castLocalSeq)
				a.dlnaPositionMu.Unlock()
				if stale {
					return
				}
				u := strings.TrimSpace(media.URL)
				if u == "" {
					u = a.dlnaLastReceivedURL
				}
				if u == "" {
					return
				}
				pos := media.Position
				sameGen := a.isCurrentDLNAReceivedOrGuardedMedia() && a.player.dlnaMediaGen == media.MediaGen
				if sameGen && a.activePlayerAttached() {
					a.clearPlayerABLoopOutside(pos)
					a.seekPlayer(pos, a.effectivePlayerDuration(), false)
				} else if sameGen {
					a.reportDLNAReceivedPosition(pos, a.player.knownDuration)
					a.setDLNAPendingSeek(myGen, media.MediaGen, pos)
					a.queuePlayerSeek(pos)
					a.applyPlayerSeek(a.player.pendingSeek, a.player.knownDuration)
				} else {
					// Incoming cast B has not replaced cast A in the player yet
					// (for example, its async guard proxy is still opening).
					// Never seek cast A; bind the seek target to B's generation
					// and local playback epoch so it is applied once B opens.
					a.setDLNAPendingSeek(myGen, media.MediaGen, pos)
					key := dlnaCastGuardJobKey{app: a, recvGen: myGen, mediaGen: media.MediaGen, localSeq: castLocalSeq}
					if existing, ok := dlnaCastGuardJobs.Load(key); ok {
						if job, ok := existing.(*dlnaCastGuardJob); ok && job != nil {
							job.seekPos.Store(int64(pos))
							job.hasSeek.Store(true)
						}
					}
				}
			}
		})
	}
}

// recordDLNAPendingRenderingLocked updates the latest rendering state for
// (myGen, media.MediaGen). Callers must hold a.dlnaPositionMu and have already
// verified a.dlnaRecvActiveGen == myGen.
func (a *app) recordDLNAPendingRenderingLocked(myGen uint64, media dlna.ReceivedMedia) {
	if a == nil {
		return
	}
	if media.Action == "Stop" || (media.Action == "SetAVTransportURI" && strings.TrimSpace(media.URL) == "") {
		dlnaPendingRenderings.Delete(a)
		return
	}
	var cur *dlnaPendingRendering
	if v, ok := dlnaPendingRenderings.Load(a); ok {
		cur, _ = v.(*dlnaPendingRendering)
	}
	if cur != nil && cur.recvGen == myGen && media.MediaGen != 0 && cur.mediaGen > media.MediaGen {
		return
	}
	switch media.Action {
	case "SetAVTransportURI":
		dlnaPendingRenderings.Store(a, &dlnaPendingRendering{
			recvGen:           myGen,
			mediaGen:          media.MediaGen,
			volume:            media.Volume,
			muted:             media.Muted,
			hasVolume:         media.HasRenderingState,
			hasMuted:          media.HasRenderingState,
			hasRenderingState: media.HasRenderingState,
		})
	case "Play":
		if cur != nil && cur.recvGen == myGen && cur.mediaGen == media.MediaGen {
			if media.HasRenderingState {
				cur.volume = media.Volume
				cur.muted = media.Muted
				cur.hasVolume = true
				cur.hasMuted = true
				cur.hasRenderingState = true
			}
			return
		}
		dlnaPendingRenderings.Store(a, &dlnaPendingRendering{
			recvGen:           myGen,
			mediaGen:          media.MediaGen,
			volume:            media.Volume,
			muted:             media.Muted,
			hasVolume:         media.HasRenderingState,
			hasMuted:          media.HasRenderingState,
			hasRenderingState: media.HasRenderingState,
		})
	case "SetVolume":
		if cur != nil && cur.recvGen == myGen && cur.mediaGen == media.MediaGen {
			cur.volume = media.Volume
			cur.hasVolume = true
			if media.HasRenderingState {
				if !cur.hasMuted {
					cur.muted = media.Muted
					cur.hasMuted = true
				}
				cur.hasRenderingState = true
			}
			return
		}
		dlnaPendingRenderings.Store(a, &dlnaPendingRendering{
			recvGen:           myGen,
			mediaGen:          media.MediaGen,
			volume:            media.Volume,
			muted:             media.Muted,
			hasVolume:         true,
			hasMuted:          media.HasRenderingState,
			hasRenderingState: media.HasRenderingState,
		})
	case "SetMute":
		if cur != nil && cur.recvGen == myGen && cur.mediaGen == media.MediaGen {
			cur.muted = media.Muted
			cur.hasMuted = true
			if media.HasRenderingState {
				if !cur.hasVolume {
					cur.volume = media.Volume
					cur.hasVolume = true
				}
				cur.hasRenderingState = true
			}
			return
		}
		dlnaPendingRenderings.Store(a, &dlnaPendingRendering{
			recvGen:           myGen,
			mediaGen:          media.MediaGen,
			volume:            media.Volume,
			muted:             media.Muted,
			hasVolume:         media.HasRenderingState,
			hasMuted:          true,
			hasRenderingState: media.HasRenderingState,
		})
	}
}

// mergeDLNAPendingRenderingLocked folds any SetVolume/SetMute received for
// (myGen, media.MediaGen) since media was captured into the returned copy.
// Callers must hold a.dlnaPositionMu.
func (a *app) mergeDLNAPendingRenderingLocked(myGen uint64, media dlna.ReceivedMedia) dlna.ReceivedMedia {
	if a == nil || a.dlnaRecvActiveGen != myGen || media.MediaGen == 0 {
		return media
	}
	v, ok := dlnaPendingRenderings.Load(a)
	if !ok {
		return media
	}
	cur, ok := v.(*dlnaPendingRendering)
	if !ok || cur == nil || cur.recvGen != myGen || cur.mediaGen != media.MediaGen {
		return media
	}
	if cur.hasVolume {
		media.Volume = cur.volume
	}
	if cur.hasMuted {
		media.Muted = cur.muted
	}
	if cur.hasRenderingState || (cur.hasVolume && cur.hasMuted) {
		media.HasRenderingState = true
	}
	return media
}

// applyDLNAReceivedCast records the accepted cast and opens it in the player.
// Both the receiver generation and the active media generation are rechecked
// under dlnaPositionMu before mutating player state or opening playback,
// because a Stop, newer SetAVTransportURI, upload, or receiver restart can
// advance dlnaActiveMediaGen after guard setup finished its earlier check.
func (a *app) applyDLNAReceivedCast(myGen uint64, media dlna.ReceivedMedia, rawURL, playURL, title string, play bool) {
	a.applyDLNAReceivedCastWithProxyForSeq(myGen, media, rawURL, playURL, nil, title, play, false, 0, false, 0)
}

func (a *app) applyDLNAReceivedCastForSeq(myGen uint64, media dlna.ReceivedMedia, rawURL, playURL, title string, play bool, castLocalSeq uint64) {
	a.applyDLNAReceivedCastWithProxyForSeq(myGen, media, rawURL, playURL, nil, title, play, false, 0, true, castLocalSeq)
}

func (a *app) applyDLNAReceivedCastWithProxy(
	myGen uint64,
	media dlna.ReceivedMedia,
	rawURL, playURL string,
	pendingProxy *dlnaGuardProxy,
	title string,
	play bool,
	hasSeek bool,
	seekPos time.Duration,
) bool {
	return a.applyDLNAReceivedCastWithProxyForSeq(myGen, media, rawURL, playURL, pendingProxy, title, play, hasSeek, seekPos, false, 0)
}

func (a *app) applyDLNAReceivedCastWithProxyForSeq(
	myGen uint64,
	media dlna.ReceivedMedia,
	rawURL, playURL string,
	pendingProxy *dlnaGuardProxy,
	title string,
	play bool,
	hasSeek bool,
	seekPos time.Duration,
	checkLocalSeq bool,
	castLocalSeq uint64,
) bool {
	stopPending := func() {
		if pendingProxy != nil {
			pendingProxy.stop()
		}
		if playURL != "" && a != nil && a.activePlayerURL() != playURL {
			a.stopDLNAGuardProxyIfMatch(myGen, playURL)
		}
	}
	if a == nil || a.isShuttingDown() || !a.dlnaRecvRunning || a.dlnaRecvGen != myGen {
		stopPending()
		return false
	}
	a.ensureAppShutdownCleanup()

	if hook := dlnaCastGuardAfterValidateHook; hook != nil {
		hook(a, rawURL, pendingProxy)
	}

	// Hold dlnaCastOpenMu continuously across the generation check, guard-proxy
	// adoption, and openPlayerChannel so a concurrent SOAP Stop, newer
	// SetAVTransportURI, upload, or user-initiated local playback cannot race
	// openPlayerChannel. Transport state writebacks triggered during
	// openPlayerChannel are deferred until after dlnaCastOpenMu unlocks to
	// preserve the strict lock order (receiver cmdLock -> dlnaCastOpenMu ->
	// dlnaPositionMu).
	var prevProxy *dlnaGuardProxy
	var prevLastProxy any
	var hadPrevLastProxy bool
	var swappedProxy bool
	var removedPrevProxy bool
	var deferredState string
	var deferredMediaGen uint64
	var deferredCmdSeq uint64
	var proxyDeadWhileCurrent bool
	var effectiveLocalSeq uint64
	shuttingDown := a.isShuttingDown()

	opened := func() bool {
		a.dlnaCastOpenMu.Lock()
		defer a.dlnaCastOpenMu.Unlock()

		a.dlnaPositionMu.Lock()
		effectiveLocalSeq = a.currentDLNALocalPlaybackSeqLocked()
		stillCurrent := !shuttingDown && a.dlnaRecvRunning && a.dlnaRecvGen == myGen &&
			a.dlnaRecvActiveGen == myGen && a.dlnaActiveMediaGen == media.MediaGen &&
			(!checkLocalSeq || effectiveLocalSeq == castLocalSeq)
		current := stillCurrent
		if current {
			media = a.mergeDLNAPendingRenderingLocked(myGen, media)
			if pendingProxy != nil {
				if !pendingProxy.live() {
					current = false
					proxyDeadWhileCurrent = true
				} else {
					pendingProxy.gen = myGen
					prevLastProxy, hadPrevLastProxy = dlnaGuardLastProxy.Load(a)
					if prev, loaded := dlnaGuardProxies.Swap(a, pendingProxy); loaded {
						if old, ok := prev.(*dlnaGuardProxy); ok && old != nil && old != pendingProxy {
							prevProxy = old
						}
					}
					dlnaGuardLastProxy.Store(a, dlnaGuardProxyIdentity{localURL: pendingProxy.localURL, originURL: pendingProxy.originURL})
					swappedProxy = true
					playURL = pendingProxy.localURL
				}
			} else if !a.ownsDLNAGuardProxyURL(playURL) {
				if prev, loaded := dlnaGuardProxies.LoadAndDelete(a); loaded {
					if old, ok := prev.(*dlnaGuardProxy); ok && old != nil {
						prevProxy = old
						removedPrevProxy = true
					}
				}
			}
		}
		a.dlnaPositionMu.Unlock()
		if !current {
			return false
		}

		prevPendingSeek := a.dlnaPendingSeek
		prevPendingSeekRecvGen := a.dlnaPendingSeekRecvGen
		prevPendingSeekMediaGen := a.dlnaPendingSeekMediaGen
		if hasSeek {
			a.setDLNAPendingSeek(myGen, media.MediaGen, seekPos)
		}
		if a.dlnaPendingSeek != nil && !a.hasDLNAPendingSeekFor(myGen, media.MediaGen) {
			a.clearDLNAPendingSeek()
		}
		prevLastReceivedURL := a.dlnaLastReceivedURL
		prevLastReceivedTitle := a.dlnaLastReceivedTitle
		a.dlnaLastReceivedURL = rawURL
		a.dlnaLastReceivedTitle = title
		ch := model.Channel{
			model.KeyName:               title,
			model.KeyURL:                playURL,
			model.KeyGroupTitle:         dlnaReceivedGroupTitle,
			model.KeySkipGlobalHeaders:  "1",
			model.KeyForceBuiltinPlayer: "1",
			model.KeySourceDirectProxy:  "1",
		}
		ch.EnsureKey()
		a.dlnaDeferRecvState = true
		a.dlnaDeferredRecvState = ""
		a.dlnaDeferredRecvMediaGen = 0
		a.dlnaDeferredRecvCmdSeq = 0
		defer func() {
			deferredState = a.dlnaDeferredRecvState
			deferredMediaGen = a.dlnaDeferredRecvMediaGen
			deferredCmdSeq = a.dlnaDeferredRecvCmdSeq
			a.dlnaDeferRecvState = false
			a.dlnaDeferredRecvState = ""
			a.dlnaDeferredRecvMediaGen = 0
			a.dlnaDeferredRecvCmdSeq = 0
		}()
		openOK := false
		if fn := dlnaCastOpenChannelFunc; fn != nil {
			openOK = fn(a, ch, play, &media)
		} else {
			openOK = a.openPlayerChannel("", ch, []model.Channel{ch}, nil, 0, play, &media)
		}
		if !openOK {
			a.dlnaPendingSeek = prevPendingSeek
			a.dlnaPendingSeekRecvGen = prevPendingSeekRecvGen
			a.dlnaPendingSeekMediaGen = prevPendingSeekMediaGen
			a.dlnaLastReceivedURL = prevLastReceivedURL
			a.dlnaLastReceivedTitle = prevLastReceivedTitle
			if swappedProxy {
				if prevProxy != nil {
					dlnaGuardProxies.Store(a, prevProxy)
				} else {
					dlnaGuardProxies.Delete(a)
				}
				if hadPrevLastProxy {
					dlnaGuardLastProxy.Store(a, prevLastProxy)
				} else {
					dlnaGuardLastProxy.Delete(a)
				}
				prevProxy = nil
			} else if removedPrevProxy && prevProxy != nil {
				dlnaGuardProxies.Store(a, prevProxy)
				prevProxy = nil
			}
			a.dlnaDeferredRecvState = "STOPPED"
			a.dlnaDeferredRecvMediaGen = media.MediaGen
			a.dlnaDeferredRecvCmdSeq = media.CommandSeq
			return false
		}
		return true
	}()
	if !opened {
		stopPending()
		if proxyDeadWhileCurrent {
			a.failDLNAReceivedCast(myGen, media.MediaGen, media.CommandSeq, effectiveLocalSeq)
		} else if deferredState != "" && a.dlnaRecv != nil {
			a.writeDLNAReceivedTransportState(a.dlnaRecv, deferredMediaGen, deferredCmdSeq, deferredState, true)
		}
		return false
	}
	if prevProxy != nil {
		prevProxy.stop()
	}
	if deferredState != "" && a.dlnaRecv != nil {
		a.writeDLNAReceivedTransportState(a.dlnaRecv, deferredMediaGen, deferredCmdSeq, deferredState, true)
	}
	if !play {
		prefix := i18n.T(a.settings.language, "已接收投屏：「")
		a.setNotice(prefix+title+playerClosingQuote(prefix), false)
	}
	return true
}

// startDLNAReceivedCastGuardAsync builds the loopback destination guard for an
// HTTP(S) cast on a worker. A hostname destination resolves through
// dlnaPrivateLANHostAllowed's bounded DNS pre-check, so doing it inline would
// block the UI thread for the full resolver budget. The result is published on
// the UI thread only when the receiver generation, media generation, and local
// playback sequence all still match; a superseded proxy is closed instead of
// leaking its listener.
func (a *app) startDLNAReceivedCastGuardAsync(myGen uint64, media dlna.ReceivedMedia, rawURL, title string, play bool, castLocalSeq uint64) {
	if a == nil {
		return
	}
	key := dlnaCastGuardJobKey{app: a, recvGen: myGen, mediaGen: media.MediaGen, localSeq: castLocalSeq}
	state := &dlnaCastGuardJob{}
	state.play.Store(play)
	state.cmdSeq.Store(media.CommandSeq)
	if existing, loaded := dlnaCastGuardJobs.LoadOrStore(key, state); loaded {
		if job, ok := existing.(*dlnaCastGuardJob); ok && job != nil {
			if play {
				// The Play that follows a SetAVTransportURI for the same media
				// and local playback epoch must autoplay once the pending guard
				// setup completes.
				job.play.Store(true)
			}
			job.bumpCmdSeq(media.CommandSeq)
		}
		return
	}
	stopJobCleanup := context.AfterFunc(a.baseContext(), func() {
		dlnaCastGuardJobs.CompareAndDelete(key, state)
	})
	go func() {
		if hook := dlnaCastGuardCreateHook; hook != nil {
			hook(a, rawURL)
		}
		p, err := a.buildDLNAGuardProxy(rawURL)
		a.dispatchUI(changePlayerChrome|changePlayerTransport|changePlayerGuide, func() {
			stopJobCleanup()
			dlnaCastGuardJobs.CompareAndDelete(key, state)
			jobCmdSeq := state.cmdSeq.Load()
			if p == nil || err != nil || !p.live() {
				if p != nil {
					p.stop()
				}
				a.failDLNAReceivedCast(myGen, media.MediaGen, jobCmdSeq, castLocalSeq)
				return
			}
			if a.isShuttingDown() || !a.dlnaRecvRunning || a.dlnaRecvGen != myGen {
				p.stop()
				return
			}
			a.dlnaPositionMu.Lock()
			current := a.isDLNAMediaCurrentLocked(myGen, media.MediaGen, castLocalSeq)
			a.dlnaPositionMu.Unlock()
			if !current {
				p.stop()
				return
			}
			if hook := dlnaCastGuardBeforeApplyHook; hook != nil {
				hook(a, rawURL, p)
			}
			applyMedia := media
			applyMedia.CommandSeq = state.cmdSeq.Load()
			a.applyDLNAReceivedCastWithProxyForSeq(
				myGen,
				applyMedia,
				rawURL,
				"",
				p,
				title,
				state.play.Load(),
				state.hasSeek.Load(),
				time.Duration(state.seekPos.Load()),
				true,
				castLocalSeq,
			)
		})
	}()
}

// isCurrentDLNAReceivedOrGuardedMedia reports whether the active player route is the
// media the DLNA receiver most recently accepted, either as the raw renderer URL
// (loopback and non-HTTP casts) or as the loopback destination-guard proxy URL the
// player actually opened for an http(s) cast. The guard rewrites private/public media
// to 127.0.0.1:<port>/p/<token>, so comparing activePlayerURL against the raw renderer
// URL alone would incorrectly disable Pause, Volume, Mute, Seek, and Play resume for
// every guarded cast.
func (a *app) isCurrentDLNAReceivedOrGuardedMedia() bool {
	if a == nil || !a.player.isDLNAReceived || a.dlnaLastReceivedURL == "" {
		return false
	}
	cur := a.activePlayerURL()
	if cur == "" {
		return false
	}
	if cur == a.dlnaLastReceivedURL {
		return true
	}
	if v, ok := dlnaGuardProxies.Load(a); ok {
		if p, ok := v.(*dlnaGuardProxy); ok && p != nil && p.live() {
			return p.localURL != "" && cur == p.localURL && p.originURL == a.dlnaLastReceivedURL
		}
	}
	return false
}

// startDLNAReceiverFromSettings starts the DLNA renderer without blocking the click
// frame (BUG-037). Receiver.Start enumerates NICs, binds the HTTP listener and joins
// the SSDP group, which is far too slow for a UI-thread click handler. The receiver is
// wired on the UI thread (its callbacks read app state), started on a background
// goroutine, and only attached to a.dlnaRecv once Start reported an address, so a
// half-started receiver is never visible to the player paths that call a.dlnaRecv.
// Headless apps without a dispatcher keep the synchronous path so existing tests stay
// deterministic.
func (a *app) startDLNAReceiverFromSettings() {
	if a == nil || a.dlnaRecvRunning || a.dlnaRecvTransitioning() {
		return
	}
	if !a.hasDispatcher() {
		a.startDLNAReceiver()
		a.publishUI(changeSettings | changePlayerChrome)
		return
	}
	job := a.beginSettingsJob("dlnaRecv")
	if job == nil {
		return
	}
	// The receiver object is prepared here, not inside the goroutine: every field it
	// starts with has to be captured from live Settings state before Start snapshots it,
	// and tests pre-seed a.dlnaRecv with their own listener/SSDP fault injection.
	recv := a.dlnaRecv
	if recv == nil {
		recv = &dlna.Receiver{FriendlyName: "饼干TV 桌面播放器"}
	}
	a.dlnaRecv = nil
	a.dlnaRecvGen++
	myGen := a.dlnaRecvGen
	recv.PositionProvider = func() (time.Duration, time.Duration) {
		a.dlnaPositionMu.Lock()
		defer a.dlnaPositionMu.Unlock()
		if a.dlnaRecvActiveGen != myGen {
			return -1, 0
		}
		pos := time.Duration(a.dlnaPosNano.Load())
		dur := time.Duration(a.dlnaDurNano.Load())
		if pos == 0 && !a.dlnaPosKnown.Load() {
			return -1, dur
		}
		return pos, dur
	}
	recv.MediaPositionProvider = func(mediaGen uint64) (time.Duration, time.Duration) {
		a.dlnaPositionMu.Lock()
		defer a.dlnaPositionMu.Unlock()
		if a.dlnaRecvActiveGen != myGen || a.dlnaActiveMediaGen != mediaGen {
			return -1, 0
		}
		pos := time.Duration(a.dlnaPosNano.Load())
		dur := time.Duration(a.dlnaDurNano.Load())
		if pos == 0 && !a.dlnaPosKnown.Load() {
			return -1, dur
		}
		return pos, dur
	}
	recv.MediaDurationProvider = func(mediaGen uint64) time.Duration {
		a.dlnaPositionMu.Lock()
		defer a.dlnaPositionMu.Unlock()
		if a.dlnaRecvActiveGen != myGen || a.dlnaActiveMediaGen != mediaGen {
			return 0
		}
		return time.Duration(a.dlnaDurNano.Load())
	}
	recv.OnReceive = a.dlnaReceiverOnReceive(myGen)

	lang := a.settings.language
	release := a.trackDLNAReceiverWorker()
	go func() {
		defer release()
		addr, err := recv.Start(job.ctx)
		decision := make(chan bool, 1)
		// Only the dispatcher may attach the receiver. If app shutdown drops
		// that callback, the worker claims it for teardown instead.
		var claimed atomic.Bool
		a.dispatchUI(changeSettings|changePlayerChrome|changePlayerTransport, func() {
			if !job.current() || a.isShuttingDown() || a.dlnaRecvGen != myGen {
				decision <- false
				return
			}
			if addr == "" {
				if err != nil {
					a.dlnaRecvErr = err.Error()
					a.setNotice(i18n.T(lang, "开启投屏接收失败：")+err.Error(), true)
				}
				decision <- false
				return
			}
			if !claimed.CompareAndSwap(false, true) {
				return
			}
			a.dlnaPositionMu.Lock()
			a.dlnaRecvActiveGen = myGen
			a.dlnaPositionMu.Unlock()
			a.dlnaRecv = recv
			a.dlnaRecvRunning = true
			a.dlnaRecvAddr = addr
			if err != nil {
				a.dlnaRecvErr = err.Error()
			} else {
				a.dlnaRecvErr = ""
			}
			a.setNotice(i18n.T(lang, "已开启局域网 DLNA 投屏接收 (")+addr+")", false)
			job.finish()
			decision <- true
		})
		select {
		case attached := <-decision:
			if attached {
				return
			}
		case <-job.ctx.Done():
			// The dispatch queue may close before it delivers the result.
			if !claimed.CompareAndSwap(false, true) {
				return
			}
		}
		_ = recv.Stop()
		job.complete(changeSettings, nil)
	}()
}

// stopDLNAReceiverFromSettings revokes the receiver before draining it in the
// background. A stop during Start revokes its generation and lets that same
// worker drain the receiver before the switch can start it again.
func (a *app) stopDLNAReceiverFromSettings() {
	if a == nil {
		return
	}
	if a.dlnaRecvTransitioning() {
		// Clear the player while the guard proxy still identifies the cast as its
		// route, then drop the proxy and the receiver state.
		a.detachDLNAReceiverState()
		a.stopDLNAGuardProxy()
		return
	}
	if !a.hasDispatcher() {
		a.stopSettingsDLNAPlayback()
		a.stopDLNAGuardProxy()
		a.stopDLNAReceiver()
		a.publishUI(changeSettings | changePlayerChrome)
		return
	}
	job := a.beginSettingsJob("dlnaRecv")
	if job == nil {
		return
	}
	recv := a.dlnaRecv
	a.detachDLNAReceiverState()
	a.stopDLNAGuardProxy()
	release := a.trackDLNAReceiverWorker()
	go func() {
		defer release()
		if recv != nil {
			_ = recv.Stop()
		}
		job.complete(changeSettings|changePlayerChrome|changePlayerTransport, nil)
	}()
}

func (a *app) stopSettingsDLNAPlayback() {
	if a.player.isDLNAReceived {
		a.dlnaPositionMu.Lock()
		seekSeq := a.dlnaSeekSeq
		a.dlnaPositionMu.Unlock()
		a.clearDLNAReceivedMedia(seekSeq)
	}
}

func (a *app) detachDLNAReceiverState() {
	a.dlnaRecvGen++
	a.dlnaPositionMu.Lock()
	a.dlnaRecvActiveGen = 0
	a.dlnaPositionMu.Unlock()
	a.stopSettingsDLNAPlayback()
	a.dlnaRecvRunning = false
	a.dlnaRecv = nil
	a.dlnaRecvAddr = ""
	a.dlnaRecvErr = ""
	a.dlnaLastReceivedURL = ""
	a.dlnaLastReceivedTitle = ""
	a.clearDLNAPendingSeek()
	a.dlnaPositionMu.Lock()
	a.dlnaActiveMediaGen = 0
	a.dlnaActiveCommandSeq = 0
	a.dlnaSeekSeq++
	a.dlnaVolumeSeq++
	a.dlnaMuteSeq++
	dlnaPendingRenderings.Delete(a)
	a.resetDLNAReceivedPositionLocked()
	a.dlnaPositionMu.Unlock()
}

// toggleDLNAReceiverFromSettings flips the receiver between running and stopped through
// the async helpers, keeping the Settings switch and the player drawer consistent.
func (a *app) toggleDLNAReceiverFromSettings() {
	if a.dlnaRecvRunning {
		a.stopDLNAReceiverFromSettings()
		return
	}
	a.startDLNAReceiverFromSettings()
}

// asrDeleteRunning reports whether a background ASR model deletion is in flight, so the
// model sheet's delete buttons stay disabled instead of queueing a second removal.
func (a *app) asrDeleteRunning() bool {
	return a.settingsJobRunning("asrDelete")
}

// applyDeletedASRModelSelection clears the global ASR model when the deleted catalog
// entry was selected in Settings (BUG-172). The async delete publishes its result through
// job.complete, which runs outside settingsWindowView's prevSettings diff, so the
// side effects that diff normally performs - translator resync, live subtitle session
// restart, settings persistence and the Player/Split repaint - must be repeated here.
// Without them the deleted model stayed selected in kv_settings, kept its stale
// translator config and left a live ASR session capturing with a model file that no
// longer exists.
func (a *app) applyDeletedASRModelSelection(dispName string) {
	if a == nil || a.settings.asrModelName != dispName {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	a.settings.asrModelName = "未选择"
	a.refreshDeletedASRModelSelection()
	if err := a.persistUIState(); err != nil {
		a.setNoticeFor(winScopeSettings, tr("保存设置失败：")+err.Error(), true)
	}
}

func (a *app) refreshDeletedASRModelSelection() {
	// The per-language ASR model changes the translation source language.
	a.syncSubtitleTranslator()
	a.playerExtra().subTransError = ""
	if a.player.sessionActive && (a.player.subSession != nil || a.player.subtitleMode >= 2) {
		a.startCurrentLiveSubtitleSession(a.currentPlayerPosition())
	}
	a.publishUI(changeSettings | changePlayerChrome | changePlayerTransport | changeSplitLayout | changeSplitTiles)
}

func (a *app) reconcileDeletedASRModel(modelID, dispName string, async bool) {
	activeChannelMatched := false
	overridesRemoved := false
	if modelID != "" {
		activeChannelMatched = a.player.sessionActive && a.channelASRModel(a.player.channel) == modelID
		for key, id := range a.channelASRModelMap {
			if id == modelID {
				delete(a.channelASRModelMap, key)
				overridesRemoved = true
			}
		}
		if overridesRemoved {
			a.persistChannelPreferenceMap(kvKeyChannelASRModels, a.channelASRModelMap)
		}
	}
	switch {
	case a.settings.asrModelName == dispName:
		if async {
			a.applyDeletedASRModelSelection(dispName)
		} else {
			// The Settings diff refreshes the active session and persists the global selection.
			a.settings.asrModelName = "未选择"
		}
	case activeChannelMatched:
		a.refreshDeletedASRModelSelection()
	case overridesRemoved:
		a.publishUI(changePlayerChrome | changePlayerTransport | changeSplitLayout | changeSplitTiles)
	}
}

// deleteASRModelAsync removes a downloaded local ASR model without blocking the UI
// thread (BUG-038). DeleteASRModel walks the model directory and deletes hundreds of
// megabytes of files, which used to run inside the confirm dialog's click frame. The
// localized strings are captured here, the filesystem work happens on a goroutine, and
// only the catalog bump plus the notice run back on the UI thread. Headless apps without
// a dispatcher keep the synchronous path so existing tests stay deterministic.
func (a *app) deleteASRModelAsync(mdl subtitle.ASRModelSpec, dispName string) {
	if a == nil || a.asrDownloading || a.asrDeleteRunning() {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if !a.hasDispatcher() {
		if err := subtitle.DeleteASRModel(mdl); err != nil {
			a.asrDownloadMsg = tr("删除失败：") + err.Error()
			a.setNotice(tr("删除 ASR 模型失败：")+err.Error(), true)
		} else {
			a.reconcileDeletedASRModel(mdl.ID, dispName, false)
			// Reach every other open Settings window, not just this one (Agy #2 P0-7).
			asrCatalogRev.Add(1)
			a.asrDownloadMsg = tr("已删除模型：") + dispName
			a.setNotice(fmt.Sprintf(tr("已删除语音识别模型「%s」"), dispName), false)
			// Refresh the Settings catalog even when no saved selection matched.
			a.publishUI(changeSettings)
		}
		return
	}
	job := a.beginSettingsJob("asrDelete")
	if job == nil {
		return
	}
	failed := tr("删除 ASR 模型失败：")
	progress := tr("正在删除模型：") + dispName
	deleted := fmt.Sprintf(tr("已删除语音识别模型「%s」"), dispName)
	doneMsg := tr("已删除模型：") + dispName
	a.asrDownloadMsg = progress
	a.publishUI(changeSettings)
	go func() {
		err := subtitle.DeleteASRModel(mdl)
		job.complete(changeSettings, func() {
			if err != nil {
				a.asrDownloadMsg = tr("删除失败：") + err.Error()
				a.setNotice(failed+err.Error(), true)
				return
			}
			a.reconcileDeletedASRModel(mdl.ID, dispName, true)
			// A revision bump reaches every open Settings probe cache, so the catalog
			// re-scans without waiting out settingsProbeTTL (Agy #2 P0-7).
			asrCatalogRev.Add(1)
			a.asrDownloadMsg = doneMsg
			a.setNotice(deleted, false)
		})
	}()
}

func (a *app) setASRDownloadProgress(percent float32, known bool) {
	if a == nil {
		return
	}
	v, _ := asrDownloadProgress.LoadOrStore(a, &asrDownloadProgressState{})
	st := v.(*asrDownloadProgressState)
	st.mu.Lock()
	st.percent = percent
	st.known = known
	st.mu.Unlock()
}

func (a *app) asrDownloadProgressValue() (percent float32, known bool) {
	if a == nil {
		return 0, false
	}
	v, ok := asrDownloadProgress.Load(a)
	if !ok {
		return 0, false
	}
	st := v.(*asrDownloadProgressState)
	st.mu.Lock()
	percent, known = st.percent, st.known
	st.mu.Unlock()
	return percent, known
}

func aboutAppIconBitmap() *ui.Bitmap {
	aboutAppIconOnce.Do(func() {
		if len(embeddedAppIconPNG) == 0 {
			return
		}
		img, _, err := image.Decode(bytes.NewReader(embeddedAppIconPNG))
		if err != nil {
			return
		}
		aboutAppIconBmp = ui.NewBitmap(img)
	})
	return aboutAppIconBmp
}

func netImageDiskCacheStats() (files int, totalBytes int64) {
	cacheDir, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(cacheDir) == "" {
		return 0, 0
	}
	dir := filepath.Join(cacheDir, "mygo-netimage")
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d == nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			files++
			totalBytes += info.Size()
		}
		return nil
	})
	return files, totalBytes
}

type settingsNavItem struct {
	id       string
	title    string
	subtitle string
	icon     *ui.SVG
	badgeHex string
	danger   bool
}

var aptvSettingsNav = []settingsNavItem{
	{"general", "通用", "外观与基础设置", iconSettings, "#2563EB", false},
	{"language", "语言", "界面语言", iconGlobe, "#0E7490", false},
	{"cache", "缓存", "缓存管理", iconDisk, "#C2410C", false},
	{"video", "视频", "播放器与播放设置", iconQuickPlay, "#5145CD", false},
	{"channel", "频道", "频道列表显示", iconListIcon, "#047857", false},
	{"epg", "EPG", "节目单配置", iconEPG, "#0F766E", false},
	{"advanced", "高级", "高级选项", iconSliders, "#64748B", false},
	{"shortcuts", "快捷键", "自定义快捷键", lucide.Keyboard(), "#4F46E5", false},
	{"ai", "AI 字幕", "实时识别与翻译", iconSubtitle, "#7447D4", false},
	{"lab", "实验室", "实验性功能", iconFlask, "#A45408", false},
	{"about", "关于", "版本与信息", iconInfo, "#71717A", false},
	{"reset", "恢复所有设置", "重置为默认", iconRefresh, "#C93131", true},
}

// pendingProxyDeletePrefix marks a pending named-proxy delete confirmation stored in
// a.settingsSubSheet. It lives with the app's Settings state, so closing the Settings
// window (which clears settingsSubSheet) or deleting the proxy discards it.
const pendingProxyDeletePrefix = "__delete_uproxy__:"

// backupSaveDialog and backupOpenDialog are the native pickers behind the backup
// rows. They are variables so tests can observe the window each sheet attaches to;
// production always uses mygo's dialogs.
var (
	backupSaveDialog = mygo.Dialog.Save
	backupOpenDialog = mygo.Dialog.Open
)

var (
	appOpenAtLogin = func() bool {
		return mygo.App.IsReady() && mygo.App.OpenAtLogin()
	}
	appSetOpenAtLogin = func(enabled bool) error {
		if !mygo.App.IsReady() {
			return errors.ErrUnsupported
		}
		return mygo.App.SetOpenAtLogin(enabled)
	}
)

// settingsHomePodRestart restarts single-stream playback so a HomePod mode change
// takes effect. Tests replace it to observe that only a confirmed change restarts
// playback, never a pending confirmation.
var settingsHomePodRestart = func(a *app) { a.restartPlayerPlayback() }

// settingsProbeTTL bounds how long the Settings view reuses filesystem/PATH probes
// (cache directory sizes, FFmpeg lookup). It is a variable so tests can shorten it.
var settingsProbeTTL = 5 * time.Second

// settingsLocalLANIPv4Fn resolves the machine's local LAN IPv4 address for the
// DLNA receiver card. It is a variable so tests can observe probe caching without
// depending on host network interfaces.
var settingsLocalLANIPv4Fn = netx.LocalLANIPv4

// settingsProbeStats counts real (uncached) probes. Tests read it to prove
// memoization; production behavior never depends on the counters.
var settingsProbeStats struct {
	preview    atomic.Int64
	epg        atomic.Int64
	epgEntries atomic.Int64
	ffmpeg     atomic.Int64
	lanIP      atomic.Int64
}

// asrCatalogRev advances whenever the local ASR model files change: a model finished
// downloading, or a model was deleted from disk. Unlike a plain invalidation it reaches
// every open Settings probe cache, so the model shows as installed (or gone) on the very
// next frame instead of after settingsProbeTTL (Agy #2 P0-7).
var asrCatalogRev atomic.Uint64

// settingsProbeCache memoizes Settings' expensive disk/PATH/network probes. It lives in
// the window root element state (ui.Local), so it is scoped to one Settings window,
// closes when that window closes, and never leaks between app instances or testers.
// When app.hasDispatcher() is true, expired or invalidated probes run off the UI thread
// and publish results back via winScopeSettings; headless tests without a dispatcher
// probe synchronously for deterministic assertions.
type settingsProbeCache struct {
	mu     sync.Mutex
	app    *app
	closed bool

	openAtLogin   bool
	openAtLoginAt time.Time

	previewMgr        *preview.Manager
	previewPendingMgr *preview.Manager
	previewAt         time.Time
	previewFiles      int
	previewBytes      int64
	previewGen        uint64
	previewInFlight   bool

	epgMgr        *epg.Manager
	epgPendingMgr *epg.Manager
	epgAt         time.Time
	epgFiles      int
	epgBytes      int64
	// epgEntries is the per-source listing captured in the same pass as the stats above.
	epgEntries  epgCacheEntries
	epgGen      uint64
	epgInFlight bool

	ffmpegChecked  bool
	ffmpegAt       time.Time
	ffmpegPath     string
	ffmpegGen      uint64
	ffmpegInFlight bool

	logoCacheLoaded bool
	logoCacheAt     time.Time
	logoCacheFiles  int
	logoCacheBytes  int64
	logoGen         uint64
	logoInFlight    bool

	asrLoaded     bool
	asrAt         time.Time
	asrRev        uint64
	asrPendingRev uint64
	asrSpecs      []subtitle.ASRModelSpec
	punctSpec     subtitle.ASRModelSpec
	asrGen        uint64
	asrInFlight   bool

	lanIPLoaded   bool
	lanIPAt       time.Time
	lanIP         string
	lanIPGen      uint64
	lanIPInFlight bool
}

// Close marks the probe cache closed when its Settings window tears down so any
// in-flight background probe discards its result instead of mutating stale state.
func (p *settingsProbeCache) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	p.closed = true
	p.previewGen++
	p.epgGen++
	p.ffmpegGen++
	p.logoGen++
	p.asrGen++
	p.lanIPGen++
	p.mu.Unlock()
	return nil
}

func (p *settingsProbeCache) setApp(a *app) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.app = a
	p.mu.Unlock()
}

func (p *settingsProbeCache) canAsyncLocked() bool {
	return p.app != nil && p.app.hasDispatcher()
}

// epgCacheEntries is a read-only view of the memoized EPG cache listing. Elements are handed
// out as copies, so no frame can mutate what later frames reuse.
type epgCacheEntries struct {
	entries []epg.CacheEntry
}

// Len returns how many cached EPG sources the listing holds.
func (e epgCacheEntries) Len() int { return len(e.entries) }

// At returns the i-th cached EPG source.
func (e epgCacheEntries) At(i int) epg.CacheEntry { return e.entries[i] }

func epgStatsFromEntries(entries []epg.CacheEntry) (files int, totalBytes int64) {
	files = len(entries)
	for _, ent := range entries {
		totalBytes += ent.Size
	}
	return files, totalBytes
}

// cacheStats returns preview and EPG cache sizes, probing each manager at most once
// per settingsProbeTTL (or immediately after a manager swap or explicit invalidation).
func (p *settingsProbeCache) cacheStats(now time.Time, pm *preview.Manager, em *epg.Manager) (previewFiles int, previewBytes int64, epgFiles int, epgBytes int64) {
	var asyncApp *app
	var asyncGen uint64
	launchPreview := false

	p.mu.Lock()
	if pm == nil {
		p.previewGen++
		p.previewInFlight = false
		p.previewPendingMgr = nil
		p.previewMgr, p.previewAt, p.previewFiles, p.previewBytes = nil, time.Time{}, 0, 0
	} else if p.previewMgr != pm || now.Sub(p.previewAt) >= settingsProbeTTL {
		if p.canAsyncLocked() {
			if p.previewInFlight && p.previewPendingMgr == pm {
				// Already probing this manager; return previous cached snapshot.
			} else {
				if p.previewMgr != nil && p.previewMgr != pm {
					p.previewFiles, p.previewBytes = 0, 0
				}
				p.previewGen++
				p.previewInFlight = true
				p.previewPendingMgr = pm
				asyncApp = p.app
				asyncGen = p.previewGen
				launchPreview = true
			}
		} else {
			p.mu.Unlock()
			settingsProbeStats.preview.Add(1)
			files, bytes := pm.CacheStats()
			p.mu.Lock()
			p.previewMgr = pm
			p.previewAt = now
			p.previewFiles = files
			p.previewBytes = bytes
		}
	}
	previewFiles, previewBytes = p.previewFiles, p.previewBytes
	p.mu.Unlock()

	if launchPreview {
		go func(a *app, mgr *preview.Manager, gen uint64) {
			settingsProbeStats.preview.Add(1)
			files, bytes := mgr.CacheStats()
			a.dispatchUI(changeSettings, func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				if p.closed || p.previewGen != gen {
					return
				}
				p.previewInFlight = false
				p.previewPendingMgr = nil
				p.previewMgr = mgr
				p.previewAt = time.Now()
				p.previewFiles = files
				p.previewBytes = bytes
			})
		}(asyncApp, pm, asyncGen)
	}

	// The EPG stats are captured together with the per-source listing.
	p.epgCacheEntries(now, em)
	p.mu.Lock()
	epgFiles, epgBytes = p.epgFiles, p.epgBytes
	p.mu.Unlock()
	return previewFiles, previewBytes, epgFiles, epgBytes
}

// epgCacheEntries returns the per-source EPG cache listing. It re-reads the cache directory at
// most once per settingsProbeTTL, or right after a manager swap or invalidateEPGStats, instead
// of on every Settings frame (Round 56: a listing is a ReadDir plus one ReadFile per source).
// The totals epgFiles / epgBytes are derived directly from the single ListCacheEntries pass
// (eliminating a duplicate directory scan via CacheStats), so the header count and the rows
// under it always describe the exact same snapshot.
func (p *settingsProbeCache) epgCacheEntries(now time.Time, em *epg.Manager) epgCacheEntries {
	var asyncApp *app
	var asyncGen uint64
	launchEPG := false

	p.mu.Lock()
	switch {
	case em == nil:
		p.epgGen++
		p.epgInFlight = false
		p.epgPendingMgr = nil
		p.epgMgr, p.epgAt, p.epgFiles, p.epgBytes, p.epgEntries = nil, time.Time{}, 0, 0, epgCacheEntries{}
	case p.epgMgr != em || now.Sub(p.epgAt) >= settingsProbeTTL:
		if p.canAsyncLocked() {
			if p.epgInFlight && p.epgPendingMgr == em {
				// Already probing this manager; return previous cached snapshot.
			} else {
				if p.epgMgr != nil && p.epgMgr != em {
					p.epgFiles, p.epgBytes, p.epgEntries = 0, 0, epgCacheEntries{}
				}
				p.epgGen++
				p.epgInFlight = true
				p.epgPendingMgr = em
				asyncApp = p.app
				asyncGen = p.epgGen
				launchEPG = true
			}
		} else {
			p.mu.Unlock()
			settingsProbeStats.epg.Add(1)
			settingsProbeStats.epgEntries.Add(1)
			entries := em.ListCacheEntries()
			files, totalBytes := epgStatsFromEntries(entries)
			p.mu.Lock()
			p.epgMgr = em
			p.epgAt = now
			p.epgFiles = files
			p.epgBytes = totalBytes
			p.epgEntries = epgCacheEntries{entries: entries}
		}
	}
	res := p.epgEntries
	p.mu.Unlock()

	if launchEPG {
		go func(a *app, mgr *epg.Manager, gen uint64) {
			settingsProbeStats.epg.Add(1)
			settingsProbeStats.epgEntries.Add(1)
			entries := mgr.ListCacheEntries()
			files, totalBytes := epgStatsFromEntries(entries)
			a.dispatchUI(changeSettings, func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				if p.closed || p.epgGen != gen {
					return
				}
				p.epgInFlight = false
				p.epgPendingMgr = nil
				p.epgMgr = mgr
				p.epgAt = time.Now()
				p.epgFiles = files
				p.epgBytes = totalBytes
				p.epgEntries = epgCacheEntries{entries: entries}
			})
		}(asyncApp, em, asyncGen)
	}
	return res
}

// hasFFmpeg reports FFmpeg availability, re-running the PATH/standard-folder lookup
// at most once per settingsProbeTTL.
func (p *settingsProbeCache) hasFFmpeg(now time.Time) bool {
	var asyncApp *app
	var asyncGen uint64
	launch := false

	p.mu.Lock()
	if !p.ffmpegChecked || now.Sub(p.ffmpegAt) >= settingsProbeTTL {
		if p.canAsyncLocked() {
			if !p.ffmpegInFlight {
				p.ffmpegGen++
				p.ffmpegInFlight = true
				asyncApp = p.app
				asyncGen = p.ffmpegGen
				launch = true
			}
		} else {
			p.mu.Unlock()
			settingsProbeStats.ffmpeg.Add(1)
			path := preview.FindFFmpeg("")
			p.mu.Lock()
			p.ffmpegChecked = true
			p.ffmpegAt = now
			p.ffmpegPath = path
		}
	}
	has := p.ffmpegPath != ""
	p.mu.Unlock()

	if launch {
		go func(a *app, gen uint64) {
			settingsProbeStats.ffmpeg.Add(1)
			path := preview.FindFFmpeg("")
			a.dispatchUI(changeSettings, func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				if p.closed || p.ffmpegGen != gen {
					return
				}
				p.ffmpegInFlight = false
				p.ffmpegChecked = true
				p.ffmpegAt = time.Now()
				p.ffmpegPath = path
			})
		}(asyncApp, asyncGen)
	}
	return has
}

// invalidatePreviewStats makes the next frame re-walk the preview cache directory.
func (p *settingsProbeCache) invalidatePreviewStats() {
	p.mu.Lock()
	p.previewGen++
	p.previewInFlight = false
	p.previewPendingMgr = nil
	p.previewMgr, p.previewAt = nil, time.Time{}
	p.mu.Unlock()
}

// invalidateEPGStats makes the next frame re-walk the EPG cache directory: both the
// totals and the per-source listing.
func (p *settingsProbeCache) invalidateEPGStats() {
	p.mu.Lock()
	p.epgGen++
	p.epgInFlight = false
	p.epgPendingMgr = nil
	p.epgMgr, p.epgAt, p.epgEntries = nil, time.Time{}, epgCacheEntries{}
	p.mu.Unlock()
}

// invalidateFFmpeg makes the next frame re-run the FFmpeg lookup.
func (p *settingsProbeCache) invalidateFFmpeg() {
	p.mu.Lock()
	p.ffmpegGen++
	p.ffmpegInFlight = false
	p.ffmpegChecked, p.ffmpegAt, p.ffmpegPath = false, time.Time{}, ""
	p.mu.Unlock()
}

// logoCacheStats returns the disk usage of mygo's remote logo cache, memoized for
// settingsProbeTTL so Settings frames do not walk the cache directory on every repaint.
func (p *settingsProbeCache) logoCacheStats(now time.Time) (int, int64) {
	var asyncApp *app
	var asyncGen uint64
	launch := false

	p.mu.Lock()
	if !p.logoCacheLoaded || now.Sub(p.logoCacheAt) >= settingsProbeTTL {
		if p.canAsyncLocked() {
			if !p.logoInFlight {
				p.logoGen++
				p.logoInFlight = true
				asyncApp = p.app
				asyncGen = p.logoGen
				launch = true
			}
		} else {
			p.mu.Unlock()
			files, totalBytes := netImageDiskCacheStats()
			p.mu.Lock()
			p.logoCacheLoaded = true
			p.logoCacheAt = now
			p.logoCacheFiles = files
			p.logoCacheBytes = totalBytes
		}
	}
	files, totalBytes := p.logoCacheFiles, p.logoCacheBytes
	p.mu.Unlock()

	if launch {
		go func(a *app, gen uint64) {
			f, b := netImageDiskCacheStats()
			a.dispatchUI(changeSettings, func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				if p.closed || p.logoGen != gen {
					return
				}
				p.logoInFlight = false
				p.logoCacheLoaded = true
				p.logoCacheAt = time.Now()
				p.logoCacheFiles = f
				p.logoCacheBytes = b
			})
		}(asyncApp, asyncGen)
	}
	return files, totalBytes
}

func (p *settingsProbeCache) invalidateLogoStats() {
	p.mu.Lock()
	p.logoGen++
	p.logoInFlight = false
	p.logoCacheLoaded, p.logoCacheAt, p.logoCacheFiles, p.logoCacheBytes = false, time.Time{}, 0, 0
	p.mu.Unlock()
}

// asrModels returns the memoized ASR model catalog, avoiding synchronous filesystem
// scans and temp-dir cleanup on every Settings UI build pass. A catalog revision bump
// (a download completed or a model was deleted) re-scans immediately, whatever the TTL.
func (p *settingsProbeCache) asrModels(now time.Time, rev uint64) []subtitle.ASRModelSpec {
	var asyncApp *app
	var asyncGen uint64
	launch := false

	p.mu.Lock()
	if !p.asrLoaded || p.asrRev != rev || now.Sub(p.asrAt) >= settingsProbeTTL {
		if p.canAsyncLocked() {
			if p.asrInFlight && p.asrPendingRev == rev {
				// Already scanning this catalog revision; return previous cached snapshot.
			} else {
				p.asrGen++
				p.asrInFlight = true
				p.asrPendingRev = rev
				asyncApp = p.app
				asyncGen = p.asrGen
				launch = true
			}
		} else {
			p.mu.Unlock()
			specs := subtitle.BuiltinASRModels()
			punct := subtitle.PunctuationModelSpec()
			p.mu.Lock()
			p.asrLoaded = true
			p.asrAt = now
			p.asrRev = rev
			p.asrSpecs = specs
			p.punctSpec = punct
		}
	}
	specs := p.asrSpecs
	p.mu.Unlock()

	if launch {
		go func(a *app, targetRev, gen uint64) {
			specs := subtitle.BuiltinASRModels()
			punct := subtitle.PunctuationModelSpec()
			a.dispatchUI(changeSettings, func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				if p.closed || p.asrGen != gen {
					return
				}
				p.asrInFlight = false
				p.asrLoaded = true
				p.asrAt = time.Now()
				p.asrRev = targetRev
				p.asrSpecs = specs
				p.punctSpec = punct
			})
		}(asyncApp, rev, asyncGen)
	}
	return specs
}

// punctuationModel returns the memoized punctuation model status captured alongside asrModels.
func (p *settingsProbeCache) punctuationModel(now time.Time, rev uint64) subtitle.ASRModelSpec {
	_ = p.asrModels(now, rev)
	p.mu.Lock()
	spec := p.punctSpec
	p.mu.Unlock()
	return spec
}

// invalidateASRModelsNow drops both the scan schedule and the cached snapshot. It is the
// hard reset for paths that must not keep showing the old catalog at all.
func (p *settingsProbeCache) invalidateASRModelsNow() {
	p.mu.Lock()
	p.asrGen++
	p.asrInFlight = false
	p.asrLoaded, p.asrAt, p.asrSpecs, p.punctSpec = false, time.Time{}, nil, subtitle.ASRModelSpec{}
	p.mu.Unlock()
}

// localLANIPv4 returns the memoized LAN IPv4 address so the Advanced tab does
// not enumerate net.Interfaces() on every frame.
func (p *settingsProbeCache) localLANIPv4(now time.Time) string {
	var asyncApp *app
	var asyncGen uint64
	launch := false

	p.mu.Lock()
	if !p.lanIPLoaded || now.Sub(p.lanIPAt) >= settingsProbeTTL {
		if p.canAsyncLocked() {
			if !p.lanIPInFlight {
				p.lanIPGen++
				p.lanIPInFlight = true
				asyncApp = p.app
				asyncGen = p.lanIPGen
				launch = true
			}
		} else {
			p.mu.Unlock()
			settingsProbeStats.lanIP.Add(1)
			ip := settingsLocalLANIPv4Fn()
			p.mu.Lock()
			p.lanIPLoaded = true
			p.lanIPAt = now
			p.lanIP = ip
		}
	}
	ip := p.lanIP
	p.mu.Unlock()

	if launch {
		go func(a *app, gen uint64) {
			settingsProbeStats.lanIP.Add(1)
			resolved := settingsLocalLANIPv4Fn()
			a.dispatchUI(changeSettings, func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				if p.closed || p.lanIPGen != gen {
					return
				}
				p.lanIPInFlight = false
				p.lanIPLoaded = true
				p.lanIPAt = time.Now()
				p.lanIP = resolved
			})
		}(asyncApp, asyncGen)
	}
	return ip
}

func (p *settingsProbeCache) invalidateLANIP() {
	p.mu.Lock()
	p.lanIPGen++
	p.lanIPInFlight = false
	p.lanIPLoaded = false
	p.lanIPAt = time.Time{}
	p.mu.Unlock()
}

func (p *settingsProbeCache) invalidateAll() {
	p.invalidatePreviewStats()
	p.invalidateEPGStats()
	p.invalidateFFmpeg()
	p.invalidateLogoStats()
	// A settings reset drops every cached probe immediately, including the ASR
	// catalog snapshot: unlike a catalog bump, nothing here should stay on screen.
	p.invalidateASRModelsNow()
	p.invalidateLANIP()
}

// lobeTextToken returns a reactive text color from the window's Lobe tokens, so
// a theme or appearance change restyles the label in place.
func lobeTextToken(pick func(*theme.Tokens) s.Color) s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(pick(tk)) })
}

func lobeHeadingColor() s.Attr {
	return lobeTextToken(func(tk *theme.Tokens) s.Color { return tk.TextHeading })
}

func lobeBodyColor() s.Attr {
	return lobeTextToken(func(tk *theme.Tokens) s.Color { return tk.Text })
}

func lobeSecondaryColor() s.Attr {
	return lobeTextToken(func(tk *theme.Tokens) s.Color { return tk.TextSecondary })
}

func lobeDescriptionColor() s.Attr {
	return lobeTextToken(func(tk *theme.Tokens) s.Color { return tk.TextDescription })
}

func lobeErrorColor() s.Attr {
	return lobeTextToken(func(tk *theme.Tokens) s.Color { return tk.Error })
}

// settingsState is the Settings window's per-mount retained state. It owns the
// write-through form signals (seeded from the committed model as the window
// mounts), the probe cache, and the projection of the app-owned modal and job
// state the sheets follow. Nothing here outlives the mount.
type settingsState struct {
	a      *app
	w      *windowSignals
	probes *settingsProbeCache

	lastSettings uiSettings
	lastEPG      [4]string
	lastEPGReset uint64
	// lastDraftReset / lastCategoryID / lastProxyAddr / lastTranslator track the
	// committed values behind the validated text drafts: project() only rewrites
	// a draft when the committed setting actually moved (or a reset/restore or
	// category switch retired it), so unrelated player/settings UI ticks never
	// clobber an invalid draft the user is still editing.
	lastDraftReset uint64
	lastCategoryID string
	lastProxyAddr  string
	lastTranslator [3]string
	lastASRRev     uint64
	suppressOps    bool

	// 导航
	categoryID *ui.Signal[string]
	subSheet   *ui.Signal[string]

	// 通用
	appearance     *ui.Signal[string]
	language       *ui.Signal[string]
	playOnLaunch   *ui.Signal[bool]
	launchSource   *ui.Signal[string]
	openAtLogin    *ui.Signal[bool]
	showTrayIcon   *ui.Signal[bool]
	minimizeToTray *ui.Signal[bool]
	collapsed      *ui.Signal[bool]
	sidebarWidth   *ui.Signal[float64]

	// WebDAV
	webdavEndpoint *ui.Signal[string]
	webdavUser     *ui.Signal[string]
	webdavPass     *ui.Signal[string]
	webdavRemote   *ui.Signal[string]

	// 视频
	defaultPlayer     *ui.Signal[string]
	preferredDPI      *ui.Signal[string]
	defaultAspect     *ui.Signal[string]
	autoFitWindow     *ui.Signal[bool]
	wheelMode         *ui.Signal[string]
	subtitleSelection *ui.Signal[string]
	videoEnhance      *ui.Signal[bool]
	videoEnhanceKeep  *ui.Signal[bool]
	forceAVSync       *ui.Signal[bool]
	secondOpen        *ui.Signal[bool]
	allowVolumeBoost  *ui.Signal[bool]
	clearOnSwitch     *ui.Signal[bool]
	autoPlayNext      *ui.Signal[bool]
	showChannelInfo   *ui.Signal[bool]
	recordProgress    *ui.Signal[bool]
	playTimeout       *ui.Signal[float64]
	miniBuffer        *ui.Signal[float64]

	// 频道
	showDelay      *ui.Signal[bool]
	showResolution *ui.Signal[bool]
	showPreview    *ui.Signal[bool]
	showGroup      *ui.Signal[bool]
	showIPv6       *ui.Signal[bool]
	useBuiltinLogo *ui.Signal[bool]
	switchReversal *ui.Signal[bool]

	// EPG
	enableEPG       *ui.Signal[bool]
	refreshInterval *ui.Signal[float64]
	epgDraft        [4]*ui.Signal[string]

	// 高级
	hardwareDecode       *ui.Signal[bool]
	autoDeinterlace      *ui.Signal[bool]
	doubleRate           *ui.Signal[bool]
	enhancedSystemPlayer *ui.Signal[bool]
	customUA             *ui.Signal[string]
	castUA               *ui.Signal[string]
	customHeaders        *ui.Signal[string]
	previewConcurrency   *ui.Signal[float64]
	previewTimeout       *ui.Signal[float64]
	useSystemProxy       *ui.Signal[bool]
	rtspRedirect         *ui.Signal[bool]
	rtspOverTCP          *ui.Signal[bool]
	optimizeMulticast    *ui.Signal[bool]
	uaPreview            *ui.Signal[string]

	selectProxyID   *ui.Signal[string]
	useCustomProxy  *ui.Signal[bool]
	customProxyType *ui.Signal[string]
	customProxyAddr *ui.Signal[string]
	proxyFormName   *ui.Signal[string]
	proxyFormHost   *ui.Signal[string]
	proxyFormPort   *ui.Signal[string]
	proxyFormUser   *ui.Signal[string]
	proxyFormPass   *ui.Signal[string]
	proxyFormType   *ui.Signal[string]
	proxyFormErr    *ui.Signal[string]
	proxyRev        *ui.Signal[uint64]

	// AI 字幕
	asrModelName         *ui.Signal[string]
	asrDownloading       *ui.Signal[bool]
	asrMsg               *ui.Signal[string]
	asrProgress          *ui.Signal[float64]
	asrProgressKnown     *ui.Signal[bool]
	asrDeleteBusy        *ui.Signal[bool]
	subDisplayMode       *ui.Signal[string]
	subPunctuation       *ui.Signal[bool]
	autoRealtimeSubtitle *ui.Signal[bool]
	enableSubTranslation *ui.Signal[bool]
	validateTranslation  *ui.Signal[bool]
	subTargetLang        *ui.Signal[string]
	subTranslationMode   *ui.Signal[string]

	// 字幕样式
	subTextColor        *ui.Signal[string]
	subBgMode           *ui.Signal[string]
	subBgColor          *ui.Signal[string]
	subBgOpacity        *ui.Signal[float64]
	subOutlineWidth     *ui.Signal[float64]
	subOutlineColor     *ui.Signal[string]
	subMainBold         *ui.Signal[bool]
	subOrigTextColor    *ui.Signal[string]
	subOrigBold         *ui.Signal[bool]
	subOrigBgColor      *ui.Signal[string]
	subOrigBgOpacity    *ui.Signal[float64]
	subOrigOutlineWidth *ui.Signal[float64]
	subOrigOutlineColor *ui.Signal[string]
	subMainSize         *ui.Signal[float64]
	subOrigSize         *ui.Signal[float64]
	subMainSizeFS       *ui.Signal[float64]
	subOrigSizeFS       *ui.Signal[float64]
	subBilingualSwap    *ui.Signal[bool]
	subFloating         *ui.Signal[bool]
	subTrackIdx         *ui.Signal[int]

	// 翻译服务
	subProvider        *ui.Signal[string]
	subMSCustom        *ui.Signal[bool]
	subMSKey           *ui.Signal[string]
	subMSRegion        *ui.Signal[string]
	subGoogleCustom    *ui.Signal[bool]
	subGoogleKey       *ui.Signal[string]
	subDeepLCustom     *ui.Signal[bool]
	subDeepLKey        *ui.Signal[string]
	subDeepLEndpoint   *ui.Signal[string]
	subTencentID       *ui.Signal[string]
	subTencentKey      *ui.Signal[string]
	subTencentRegion   *ui.Signal[string]
	subMTranCustom     *ui.Signal[bool]
	subMTranURL        *ui.Signal[string]
	subMTranKey        *ui.Signal[string]
	subLLMBaseURL      *ui.Signal[string]
	subLLMKey          *ui.Signal[string]
	subLLMModel        *ui.Signal[string]
	subLLMEnableCtx    *ui.Signal[bool]
	subLLMMaxCtx       *ui.Signal[float64]
	subLLMDisableThink *ui.Signal[bool]
	subTestBusy        *ui.Signal[bool]
	subTestResult      *ui.Signal[string]
	subTestErr         *ui.Signal[string]

	// 实验室
	hlsVariantPreselect *ui.Signal[bool]
	lookBackReplaceTVOD *ui.Signal[bool]
	homePodMode         *ui.Signal[bool]
	floatPlayer         *ui.Signal[bool]
	splitLayoutMode     *ui.Signal[string]

	// 标签栏
	defaultTab      *ui.Signal[string]
	showChannelTab  *ui.Signal[bool]
	showFavoriteTab *ui.Signal[bool]
	showConfigTab   *ui.Signal[bool]
	showSearchTab   *ui.Signal[bool]
	showRecently    *ui.Signal[bool]
	recentlyMax     *ui.Signal[float64]

	// 关于
	checkUpdatesOnLaunch *ui.Signal[bool]

	// 模态状态镜像（w.settings 拥有 reset/updateLog/faq 三个开关）
	backupReplaceOpen  *ui.Signal[bool]
	asrDeleteOpen      *ui.Signal[bool]
	dangerOpen         *ui.Signal[bool]
	backupScopeOpen    *ui.Signal[bool]
	sheetOpen          *ui.Signal[bool]
	backupScopeSel     *ui.Signal[store.BackupSelection]
	backupScopeCounts  *ui.Signal[store.BackupRestoreSummary]
	backupScopeRestore *ui.Signal[bool]
	backupScopeMerge   *ui.Signal[bool]
	proxyDeleteID      *ui.Signal[string]
	proxyDeleteOpen    *ui.Signal[bool]

	// 快捷键界面
	shortcutError    *ui.Signal[string]
	shortcutConflict *ui.Signal[string]

	// 缓存清理与投屏接收的忙碌状态
	previewClearing *ui.Signal[bool]
	logoClearing    *ui.Signal[bool]
	epgClearing     *ui.Signal[bool]
	dlnaRecvOn      *ui.Signal[bool]
	dlnaBusy        *ui.Signal[bool]

	// 外部发布纪元：探测结果、缓存统计、ASR 目录、网络环境等到达时递增，
	// 让派生行重新读取它们。
	opsRev *ui.Signal[uint64]
}

// newSettingsState seeds every editor signal from the committed model and the
// app's Settings-window state. It runs in the mount body, so it only initializes
// signals and never writes one.
func newSettingsState(a *app, w *windowSignals) *settingsState {
	// The stored legacy target language is normalized once here rather than in a
	// view body: the picker must never show a value it cannot hold.
	if a.settings.subTargetLang == "繁體中文" {
		a.settings.subTargetLang = "繁體中文（台灣）"
	}
	defStyle := defaultUISettings()
	a.settings.subTextColor = sanitizeSettingsHexColor(a.settings.subTextColor, defStyle.subTextColor)
	a.settings.subBgColor = sanitizeSettingsHexColor(a.settings.subBgColor, defStyle.subBgColor)
	a.settings.subOutlineColor = sanitizeSettingsHexColor(a.settings.subOutlineColor, defStyle.subOutlineColor)
	a.settings.subOrigTextColor = sanitizeSettingsHexColor(a.settings.subOrigTextColor, defStyle.subOrigTextColor)
	a.settings.subOrigBgColor = sanitizeSettingsHexColor(a.settings.subOrigBgColor, defStyle.subOrigBgColor)
	a.settings.subOrigOutlineColor = sanitizeSettingsHexColor(a.settings.subOrigOutlineColor, defStyle.subOrigOutlineColor)
	switch a.settings.subBgMode {
	case "transparent", "color", "blur":
	default:
		a.settings.subBgMode = defStyle.subBgMode
	}

	probes := &settingsProbeCache{}
	probes.setApp(a)

	openAtLogin := false
	switch runtime.GOOS {
	case "darwin", "linux", "windows":
		openAtLogin = appOpenAtLogin()
	}

	s := a.settings
	st := &settingsState{
		a:      a,
		w:      w,
		probes: probes,

		lastSettings:   s,
		lastEPG:        settingsEPGURLs(s),
		lastEPGReset:   settingsEPGURLResetGen(a),
		lastDraftReset: settingsEPGURLResetGen(a),
		lastCategoryID: a.settingsCategoryID,
		lastProxyAddr:  s.customProxyAddr,
		lastTranslator: settingsTranslatorURLs(s),

		categoryID: w.settings.categoryID,
		subSheet:   w.settings.subSheet,

		appearance:     ui.NewSignal(s.appearance),
		language:       ui.NewSignal(s.language),
		playOnLaunch:   ui.NewSignal(s.playOnLaunch),
		launchSource:   ui.NewSignal(s.launchPlaySource),
		openAtLogin:    ui.NewSignal(openAtLogin),
		showTrayIcon:   ui.NewSignal(s.showTrayIcon),
		minimizeToTray: ui.NewSignal(s.minimizeToTray),
		collapsed:      ui.NewSignal(a.collapsed),
		sidebarWidth:   ui.NewSignal(float64(a.sidebarWidth)),

		webdavEndpoint: ui.NewSignal(s.webdavEndpointURL),
		webdavUser:     ui.NewSignal(s.webdavUsername),
		webdavPass:     ui.NewSignal(s.webdavPassword),
		webdavRemote:   ui.NewSignal(s.webdavRemotePath),

		defaultPlayer:     ui.NewSignal(s.defaultPlayer),
		preferredDPI:      ui.NewSignal(s.preferredDPI),
		defaultAspect:     ui.NewSignal(s.defaultAspect),
		autoFitWindow:     ui.NewSignal(s.autoFitPlayerWindow),
		wheelMode:         ui.NewSignal(s.mouseWheelMode),
		subtitleSelection: ui.NewSignal(s.subtitleSelection),
		videoEnhance:      ui.NewSignal(s.videoEnhanceEnabled),
		videoEnhanceKeep:  ui.NewSignal(s.videoEnhanceKeep),
		forceAVSync:       ui.NewSignal(s.forceAVSync),
		secondOpen:        ui.NewSignal(s.secondOpen),
		allowVolumeBoost:  ui.NewSignal(s.allowVolumeBoost),
		clearOnSwitch:     ui.NewSignal(s.clearVideoOnSwitch),
		autoPlayNext:      ui.NewSignal(s.autoPlayNext),
		showChannelInfo:   ui.NewSignal(s.showChannelInfo),
		recordProgress:    ui.NewSignal(s.recordPlaybackProgress),
		playTimeout:       ui.NewSignal(s.playTimeout),
		miniBuffer:        ui.NewSignal(s.miniBufferTime),

		showDelay:      ui.NewSignal(s.showDelay),
		showResolution: ui.NewSignal(s.showResolution),
		showPreview:    ui.NewSignal(s.showPreview),
		showGroup:      ui.NewSignal(s.showGroup),
		showIPv6:       ui.NewSignal(s.showIPv6Icon),
		useBuiltinLogo: ui.NewSignal(s.useBuiltinLogo),
		switchReversal: ui.NewSignal(s.switchReversal),

		enableEPG:       ui.NewSignal(s.enableEPG),
		refreshInterval: ui.NewSignal(s.refreshInterval),

		hardwareDecode:       ui.NewSignal(s.hardwareDecode),
		autoDeinterlace:      ui.NewSignal(s.autoDeinterlace),
		doubleRate:           ui.NewSignal(s.deinterlaceDoubleRate),
		enhancedSystemPlayer: ui.NewSignal(s.enhancedSystemPlayer),
		customUA:             ui.NewSignal(s.customUserAgent),
		castUA:               ui.NewSignal(s.castUserAgent),
		customHeaders:        ui.NewSignal(s.customHTTPHeaders),
		previewConcurrency:   ui.NewSignal(s.previewConcurrency),
		previewTimeout:       ui.NewSignal(s.previewTimeout),
		useSystemProxy:       ui.NewSignal(s.useSystemHTTPProxy),
		rtspRedirect:         ui.NewSignal(s.rtspRedirect),
		rtspOverTCP:          ui.NewSignal(s.rtspOverTCP),
		optimizeMulticast:    ui.NewSignal(s.optimizeMulticast),
		uaPreview:            ui.NewSignal(a.uaPreviewResult),

		selectProxyID:   ui.NewSignal(s.selectProxyID),
		useCustomProxy:  ui.NewSignal(s.useCustomProxy),
		customProxyType: ui.NewSignal(s.customProxyType),
		customProxyAddr: ui.NewSignal(s.customProxyAddr),
		proxyFormName:   ui.NewSignal(a.proxyFormName),
		proxyFormHost:   ui.NewSignal(a.proxyFormHost),
		proxyFormPort:   ui.NewSignal(a.proxyFormPort),
		proxyFormUser:   ui.NewSignal(a.proxyFormUser),
		proxyFormPass:   ui.NewSignal(a.proxyFormPass),
		proxyFormType:   ui.NewSignal(a.proxyFormType),
		proxyFormErr:    ui.NewSignal(a.proxyFormErr),
		proxyRev:        ui.NewSignal[uint64](1),

		asrModelName:         ui.NewSignal(s.asrModelName),
		asrDownloading:       ui.NewSignal(a.asrDownloading),
		asrMsg:               ui.NewSignal(a.asrDownloadMsg),
		asrProgress:          ui.NewSignal[float64](0),
		asrProgressKnown:     ui.NewSignal(false),
		asrDeleteBusy:        ui.NewSignal(a.asrDeleteRunning()),
		subDisplayMode:       ui.NewSignal(s.subDisplayMode),
		subPunctuation:       ui.NewSignal(s.enableSubPunctuation),
		autoRealtimeSubtitle: ui.NewSignal(s.autoRealtimeSubtitle),
		enableSubTranslation: ui.NewSignal(s.enableSubTranslation),
		validateTranslation:  ui.NewSignal(s.validateTranslation),
		subTargetLang:        ui.NewSignal(s.subTargetLang),
		subTranslationMode:   ui.NewSignal(s.subTranslationMode),

		subTextColor:        ui.NewSignal(s.subTextColor),
		subBgMode:           ui.NewSignal(s.subBgMode),
		subBgColor:          ui.NewSignal(s.subBgColor),
		subBgOpacity:        ui.NewSignal(s.subBgOpacity),
		subOutlineWidth:     ui.NewSignal(s.subOutlineWidth),
		subOutlineColor:     ui.NewSignal(s.subOutlineColor),
		subMainBold:         ui.NewSignal(s.subMainBold),
		subOrigTextColor:    ui.NewSignal(s.subOrigTextColor),
		subOrigBold:         ui.NewSignal(s.subOrigBold),
		subOrigBgColor:      ui.NewSignal(s.subOrigBgColor),
		subOrigBgOpacity:    ui.NewSignal(s.subOrigBgOpacity),
		subOrigOutlineWidth: ui.NewSignal(s.subOrigOutlineWidth),
		subOrigOutlineColor: ui.NewSignal(s.subOrigOutlineColor),
		subMainSize:         ui.NewSignal(s.subMainFontSize),
		subOrigSize:         ui.NewSignal(s.subOrigFontSize),
		subMainSizeFS:       ui.NewSignal(s.subMainFontSizeFullscreen),
		subOrigSizeFS:       ui.NewSignal(s.subOrigFontSizeFullscreen),
		subBilingualSwap:    ui.NewSignal(s.subBilingualSwap),
		subFloating:         ui.NewSignal(s.subFloating),
		subTrackIdx:         ui.NewSignal(0),

		subProvider:        ui.NewSignal(s.subProvider),
		subMSCustom:        ui.NewSignal(s.subMSCustom),
		subMSKey:           ui.NewSignal(s.subMSKey),
		subMSRegion:        ui.NewSignal(s.subMSRegion),
		subGoogleCustom:    ui.NewSignal(s.subGoogleCustom),
		subGoogleKey:       ui.NewSignal(s.subGoogleKey),
		subDeepLCustom:     ui.NewSignal(s.subDeepLCustom),
		subDeepLKey:        ui.NewSignal(s.subDeepLKey),
		subDeepLEndpoint:   ui.NewSignal(s.subDeepLEndpoint),
		subTencentID:       ui.NewSignal(s.subTencentID),
		subTencentKey:      ui.NewSignal(s.subTencentKey),
		subTencentRegion:   ui.NewSignal(s.subTencentRegion),
		subMTranCustom:     ui.NewSignal(s.subMTranCustom),
		subMTranURL:        ui.NewSignal(s.subMTranURL),
		subMTranKey:        ui.NewSignal(s.subMTranKey),
		subLLMBaseURL:      ui.NewSignal(s.subLLMBaseURL),
		subLLMKey:          ui.NewSignal(s.subLLMKey),
		subLLMModel:        ui.NewSignal(s.subLLMModel),
		subLLMEnableCtx:    ui.NewSignal(s.subLLMEnableCtx),
		subLLMMaxCtx:       ui.NewSignal(s.subLLMMaxCtx),
		subLLMDisableThink: ui.NewSignal(s.subLLMDisableThink),
		subTestBusy:        ui.NewSignal(a.subTestBusy),
		subTestResult:      ui.NewSignal(a.subTestResult),
		subTestErr:         ui.NewSignal(a.subTestErr),

		hlsVariantPreselect: ui.NewSignal(s.hlsVariantPreselect),
		lookBackReplaceTVOD: ui.NewSignal(s.lookBackReplacePLTV),
		homePodMode:         ui.NewSignal(s.homePodMode),
		floatPlayer:         ui.NewSignal(s.floatPlayer),
		splitLayoutMode:     ui.NewSignal(s.splitLayoutMode),

		defaultTab:      ui.NewSignal(s.defaultTab),
		showChannelTab:  ui.NewSignal(s.showChannelTab),
		showFavoriteTab: ui.NewSignal(s.showFavoriteTab),
		showConfigTab:   ui.NewSignal(s.showConfigTab),
		showSearchTab:   ui.NewSignal(s.showSearchTab),
		showRecently:    ui.NewSignal(s.showRecently),
		recentlyMax:     ui.NewSignal(s.recentlyMax),

		checkUpdatesOnLaunch: ui.NewSignal(s.checkUpdatesOnLaunch),

		backupReplaceOpen: ui.NewSignal(a.backupReplaceConfirmOpen),
		asrDeleteOpen:     ui.NewSignal(a.asrDeleteConfirmOpen),
		dangerOpen:        ui.NewSignal(a.dangerConfirmKind != ""),
		backupScopeOpen:   ui.NewSignal(a.backupScopeOpen),
		sheetOpen:         ui.NewSignal(a.settingsSubSheet != ""),
		backupScopeSel:    ui.NewSignal(a.backupScopeSel),
		backupScopeCounts: ui.NewSignal(a.backupScopeCounts),
		backupScopeRestore: ui.NewSignal(
			a.backupScopeAction == "restore" && a.backupScopeHasCounts),
		backupScopeMerge: ui.NewSignal(a.backupScopePendingMode == store.BackupRestoreMerge),
		proxyDeleteID:    ui.NewSignal(""),
		proxyDeleteOpen:  ui.NewSignal(false),

		shortcutError:    ui.NewSignal(a.shortcutError),
		shortcutConflict: ui.NewSignal(""),

		previewClearing: ui.NewSignal(a.previewCacheClearing),
		logoClearing:    ui.NewSignal(a.logoCacheClearing()),
		epgClearing:     ui.NewSignal(a.epgCacheClearing()),
		dlnaRecvOn:      ui.NewSignal(a.dlnaRecvRunning),
		dlnaBusy:        ui.NewSignal(a.dlnaRecvTransitioning()),

		opsRev: ui.NewSignal[uint64](0),
	}
	for i := range st.epgDraft {
		st.epgDraft[i] = ui.NewSignal(st.lastEPG[i])
	}
	return st
}

// tr returns a translated label that follows the window's language signal.
func (st *settingsState) tr(key string) func() string {
	return trFunc(st.w)(key)
}

// trs returns the label translated for the language current as the component
// builds; components that must follow a live language change are rebuilt by the
// window's language DynamicOn.
func (st *settingsState) trs(key string) string {
	// The resolved language follows a live OS locale switch under 跟随系统;
	// the stored setting does not change then.
	return i18n.TForLang(st.w.appearance.resolvedLang.Peek(), key)
}

// sheetWidth fits a sheet's desired width inside the Settings window with a
// 24 DIP margin on each side.
func (st *settingsState) sheetWidth(want float32) float32 {
	return st.sheetWidthFor(st.w.size.Peek().Width, want)
}

func (st *settingsState) sheetWidthFor(winW, want float32) float32 {
	if winW <= 0 {
		return want
	}
	return max(340, min(want, winW-48))
}

func (st *settingsState) sheetWidthAttr(want float32) s.Attr {
	return s.Width(func() s.Length {
		return s.Px(st.sheetWidthFor(st.w.size.Get().Width, want))
	})
}

func (st *settingsState) scrollMaxAttr(want, reserve, minH float32) s.Attr {
	return s.MaxHeight(func() s.Length {
		h := st.w.size.Get().Height
		if h <= 0 {
			return s.Px(want)
		}
		return s.Px(max(minH, min(want, h-reserve)))
	})
}

// settingsWindowView mounts the independent Settings window once and keeps its
// tree alive while the window exists.
func (a *app) settingsWindowView() {
	a.mountWindowUI(windowSettings, a.mountSettings)()
}

// mountSettings builds the retained Settings window: it allocates the window's
// signal projection, installs the theme and toast host, subscribes the model
// projection, and finally makes the tree once per language.
// newMountedSettingsState allocates the window's fixed signal projection and
// seeds the write-through form from the committed model. It runs in the mount
// body (or a test's synthetic mount) and only creates signals.
func newMountedSettingsState(a *app, w *windowSignals) *settingsState {
	w.settings.values = ui.NewSignal(a.settings)
	w.settings.categoryID = ui.NewSignal(a.settingsCategoryID)
	w.settings.subSheet = ui.NewSignal(a.settingsSubSheet)
	w.settings.dangerConfirmKind = ui.NewSignal(a.dangerConfirmKind)
	w.settings.updateCheckErr = ui.NewSignal(a.updateCheckErr)
	w.settings.resetConfirmOpen = ui.NewSignal(a.resetConfirmOpen)
	w.settings.backupBusy = ui.NewSignal(a.backupBusy)
	w.settings.webdavTestBusy = ui.NewSignal(a.webdavTestBusy)
	w.settings.updateCheckBusy = ui.NewSignal(a.updateCheckBusy)
	w.settings.updateLogModalOpen = ui.NewSignal(a.updateLogModalOpen)
	w.settings.faqModalOpen = ui.NewSignal(a.faqModalOpen)
	w.settings.updateCheckResult = ui.NewSignal(a.updateCheckResult)
	w.settings.updateCheckLastAt = ui.NewSignal(a.updateCheckLastAt)
	w.settings.userProxies = ui.NewSignalFunc(a.userProxies, slices.Equal)
	w.settings.opsRev = ui.NewSignal[uint64](0)
	return newSettingsState(a, w)
}

func (a *app) mountSettings(w *windowSignals) {
	c := ui.Current()
	st := newMountedSettingsState(a, w)
	applyAPTVTheme(w, false)
	a.mountToastFor(w)
	a.watchWindowUI(w, changeSettings|changeShortcuts|changeCatalog|changePlayerChrome, st.project)
	// Probe-backed rows memoize for settingsProbeTTL; refresh them on that
	// cadence while the window stays open, with one cancellable timer slot. A
	// hidden window never needs the refresh: the next show rebuilds from its
	// revision watch, so the tick skips bumping while hidden.
	var probeTimer func()
	var scheduleProbeTick func()
	scheduleProbeTick = func() {
		probeTimer = c.After(settingsProbeTTL, func() {
			probeTimer = nil
			if w.alive {
				if w.hidden == nil || !w.hidden.Peek() {
					st.bumpOps()
				}
				scheduleProbeTick()
			}
		})
	}
	scheduleProbeTick()
	ui.OnCleanup(func() {
		if probeTimer != nil {
			probeTimer()
			probeTimer = nil
		}
		_ = st.probes.Close()
	})

	// Escape first dismisses the topmost sheet or About modal, and only with
	// nothing open closes the Settings window; confirmation dialogs above it own
	// the key themselves (settingsHandleEscape stands down while one is armed).
	// The recorder consumes the key first while a shortcut is being captured.
	ui.Shortcut(0, ui.KeyEscape, func() {
		if c.ShortcutRepeated() {
			return
		}
		if w.appearance.shortcutRecordingID.Get() != "" {
			a.clearShortcutSettingsUIState()
			return
		}
		a.settingsHandleEscape()
	})
	a.bindSettingsWindowSidebarShortcut(st)

	// Translated text made at build time is remade when the language changes; the
	// signals the tree made itself stay stable otherwise. The key is the resolved
	// language, not the stored setting: under 跟随系统 the setting never changes
	// while a live OS locale switch must still rebuild the translated tree.
	ui.DynamicOn(func() i18n.Lang {
		return w.appearance.resolvedLang.Get()
	}, func(lang i18n.Lang) {
		c.Root().Direction(lobeLangDirection(string(lang)))
		a.buildSettingsWindow(st)
	})
}

// bindSettingsWindowSidebarShortcut registers the 收起左侧菜单 chord shown by the
// row's hint, including the Option+Cmd+S / Ctrl+Alt+S alias while it is free.
// The registry is read in a DynamicOn keyed by the binding, the shortcut epoch
// and the recording state, so a rebind made in the 快捷键 pane reaches this
// window without a remount and the alias is never armed while a chord is being
// recorded (the recorder must see the bare key).
func (a *app) bindSettingsWindowSidebarShortcut(st *settingsState) {
	c := ui.Current()
	toggle := func() {
		if c.ShortcutRepeated() || a.settingsConfirmationOpen() || a.settingsSubSheet != "" ||
			a.updateLogModalOpen || a.faqModalOpen || a.backupScopeOpen {
			return
		}
		a.toggleSidebarCollapsed()
		st.project()
		a.publishUI(changeNavigation | changeSettings)
	}
	type sidebarShortcutKey struct {
		Binding   ShortcutBinding
		Epoch     uint64
		Recording string
	}
	ui.DynamicOn(func() sidebarShortcutKey {
		return sidebarShortcutKey{
			Binding:   a.shortcutReg().BindingFor("main.toggle_sidebar"),
			Epoch:     st.w.appearance.shortcutEpoch.Get(),
			Recording: st.w.appearance.shortcutRecordingID.Get(),
		}
	}, func(key sidebarShortcutKey) {
		b := key.Binding
		if b.IsEmpty() {
			return
		}
		a.bindMainShortcut(st.w, "main.toggle_sidebar", toggle)
		altSidebar := ShortcutBinding{Mods: ui.Cmd | ui.Alt, Key: ui.KeyS}
		if key.Recording == "" && b != altSidebar && a.isShortcutBindingFreeInScope(ScopeMain, altSidebar) {
			ui.Shortcut(altSidebar.Mods, altSidebar.Key, toggle)
		}
	})
}

// selectCategory switches the Settings rail selection. It always retires a
// key-capture recorder or its banners, even when the clicked category is the
// one already selected: clicking anywhere in the rail must end recording
// instead of leaving every shortcut disabled behind a zombie capture.
func (st *settingsState) selectCategory(id string) {
	a := st.a
	a.clearShortcutSettingsUIState()
	a.settingsCategoryID = id
	a.settingsSubSheet = ""
	st.categoryID.Set(id)
	st.subSheet.Set("")
	st.sheetOpen.Set(false)
	a.publishUI(changeSettings)
}

// openSubSheet opens a Settings subpage sheet unless an ASR download locks the
// current one.
func (st *settingsState) openSubSheet(id string) {
	a := st.a
	if a.settingsSubSheet == "asr" && a.asrDownloading {
		return
	}
	a.settingsSubSheet = id
	st.subSheet.Set(id)
	st.sheetOpen.Set(true)
	a.publishUI(changeSettings)
}

// closeSubSheet dismisses the current subpage and drops the transient work it
// owns.
func (st *settingsState) closeSubSheet() {
	a := st.a
	if a.settingsSubSheet == "asr" && a.asrDownloading {
		return
	}
	a.closeSettingsSubSheetState(a.settingsSubSheet)
	st.subSheet.Set("")
	st.sheetOpen.Set(false)
	a.publishUI(changeSettings)
}

// project rewrites the window's signals from the committed model and the app's
// Settings-window state. It is the watch apply target and runs only on the UI
// thread. An external publication bumps the derived-row epoch so probe-backed
// rows re-read their sources.
func (st *settingsState) project() {
	a, w := st.a, st.w
	s := a.settings
	changedSettings := s != st.lastSettings
	st.lastSettings = s
	w.settings.values.Set(s)

	st.appearance.Set(s.appearance)
	st.language.Set(s.language)
	st.playOnLaunch.Set(s.playOnLaunch)
	st.launchSource.Set(s.launchPlaySource)
	st.showTrayIcon.Set(s.showTrayIcon)
	st.minimizeToTray.Set(s.minimizeToTray)
	st.collapsed.Set(a.collapsed)
	st.sidebarWidth.Set(float64(a.sidebarWidth))

	st.webdavEndpoint.Set(s.webdavEndpointURL)
	st.webdavUser.Set(s.webdavUsername)
	st.webdavPass.Set(s.webdavPassword)
	st.webdavRemote.Set(s.webdavRemotePath)

	st.defaultPlayer.Set(s.defaultPlayer)
	st.preferredDPI.Set(s.preferredDPI)
	st.defaultAspect.Set(s.defaultAspect)
	st.autoFitWindow.Set(s.autoFitPlayerWindow)
	st.wheelMode.Set(s.mouseWheelMode)
	st.subtitleSelection.Set(s.subtitleSelection)
	st.videoEnhance.Set(s.videoEnhanceEnabled)
	st.videoEnhanceKeep.Set(s.videoEnhanceKeep)
	st.forceAVSync.Set(s.forceAVSync)
	st.secondOpen.Set(s.secondOpen)
	st.allowVolumeBoost.Set(s.allowVolumeBoost)
	st.clearOnSwitch.Set(s.clearVideoOnSwitch)
	st.autoPlayNext.Set(s.autoPlayNext)
	st.showChannelInfo.Set(s.showChannelInfo)
	st.recordProgress.Set(s.recordPlaybackProgress)
	st.playTimeout.Set(s.playTimeout)
	st.miniBuffer.Set(s.miniBufferTime)

	st.showDelay.Set(s.showDelay)
	st.showResolution.Set(s.showResolution)
	st.showPreview.Set(s.showPreview)
	st.showGroup.Set(s.showGroup)
	st.showIPv6.Set(s.showIPv6Icon)
	st.useBuiltinLogo.Set(s.useBuiltinLogo)
	st.switchReversal.Set(s.switchReversal)

	st.enableEPG.Set(s.enableEPG)
	st.refreshInterval.Set(s.refreshInterval)
	// Reset All and a settings backup restore bump a real reset epoch even when
	// the committed URLs already equal the defaults, so an invalid uncommitted
	// draft is cleared instead of surviving the reset.
	if gen := settingsEPGURLResetGen(a); gen != st.lastEPGReset {
		st.lastEPGReset = gen
		urls := settingsEPGURLs(s)
		st.lastEPG = urls
		for i := range st.epgDraft {
			st.epgDraft[i].Set(urls[i])
		}
	} else if urls := settingsEPGURLs(s); urls != st.lastEPG {
		st.lastEPG = urls
		for i := range st.epgDraft {
			st.epgDraft[i].Set(urls[i])
		}
	}

	st.hardwareDecode.Set(s.hardwareDecode)
	st.autoDeinterlace.Set(s.autoDeinterlace)
	st.doubleRate.Set(s.deinterlaceDoubleRate)
	st.enhancedSystemPlayer.Set(s.enhancedSystemPlayer)
	st.customUA.Set(s.customUserAgent)
	st.castUA.Set(s.castUserAgent)
	st.customHeaders.Set(s.customHTTPHeaders)
	st.previewConcurrency.Set(s.previewConcurrency)
	st.previewTimeout.Set(s.previewTimeout)
	st.useSystemProxy.Set(s.useSystemHTTPProxy)
	st.rtspRedirect.Set(s.rtspRedirect)
	st.rtspOverTCP.Set(s.rtspOverTCP)
	st.optimizeMulticast.Set(s.optimizeMulticast)
	st.uaPreview.Set(a.uaPreviewResult)

	// A reset/restore epoch or a category switch retires an uncommitted draft;
	// an unrelated UI publication does not, or typing an invalid address would
	// be overwritten by the last saved one mid-edit.
	resetGen := settingsEPGURLResetGen(a)
	draftReset := resetGen != st.lastDraftReset
	st.lastDraftReset = resetGen
	if cat := st.categoryID.Peek(); cat != st.lastCategoryID {
		st.lastCategoryID = cat
		draftReset = true
	}
	st.selectProxyID.Set(s.selectProxyID)
	st.useCustomProxy.Set(s.useCustomProxy)
	st.customProxyType.Set(s.customProxyType)
	st.syncValidatedDraft(st.customProxyAddr, &st.lastProxyAddr, s.customProxyAddr, draftReset)
	st.proxyFormName.Set(a.proxyFormName)
	st.proxyFormHost.Set(a.proxyFormHost)
	st.proxyFormPort.Set(a.proxyFormPort)
	st.proxyFormUser.Set(a.proxyFormUser)
	st.proxyFormPass.Set(a.proxyFormPass)
	st.proxyFormType.Set(a.proxyFormType)
	st.proxyFormErr.Set(a.proxyFormErr)
	if cur := w.settings.userProxies.Peek(); !slices.Equal(cur, a.userProxies) {
		w.settings.userProxies.Set(slices.Clone(a.userProxies))
		st.proxyRev.Update(func(v uint64) uint64 { return v + 1 })
	}

	st.asrModelName.Set(s.asrModelName)
	st.asrDownloading.Set(a.asrDownloading)
	st.asrMsg.Set(a.asrDownloadMsg)
	if pct, known := a.asrDownloadProgressValue(); a.asrDownloading || known {
		st.asrProgress.Set(float64(pct))
		st.asrProgressKnown.Set(known)
	}
	st.asrDeleteBusy.Set(a.asrDeleteRunning())
	st.subDisplayMode.Set(s.subDisplayMode)
	st.subPunctuation.Set(s.enableSubPunctuation)
	st.autoRealtimeSubtitle.Set(s.autoRealtimeSubtitle)
	st.enableSubTranslation.Set(s.enableSubTranslation)
	st.validateTranslation.Set(s.validateTranslation)
	st.subTargetLang.Set(s.subTargetLang)
	st.subTranslationMode.Set(s.subTranslationMode)

	st.subTextColor.Set(s.subTextColor)
	st.subBgMode.Set(s.subBgMode)
	st.subBgColor.Set(s.subBgColor)
	st.subBgOpacity.Set(s.subBgOpacity)
	st.subOutlineWidth.Set(s.subOutlineWidth)
	st.subOutlineColor.Set(s.subOutlineColor)
	st.subMainBold.Set(s.subMainBold)
	st.subOrigTextColor.Set(s.subOrigTextColor)
	st.subOrigBold.Set(s.subOrigBold)
	st.subOrigBgColor.Set(s.subOrigBgColor)
	st.subOrigBgOpacity.Set(s.subOrigBgOpacity)
	st.subOrigOutlineWidth.Set(s.subOrigOutlineWidth)
	st.subOrigOutlineColor.Set(s.subOrigOutlineColor)
	st.subMainSize.Set(s.subMainFontSize)
	st.subOrigSize.Set(s.subOrigFontSize)
	st.subMainSizeFS.Set(s.subMainFontSizeFullscreen)
	st.subOrigSizeFS.Set(s.subOrigFontSizeFullscreen)
	st.subBilingualSwap.Set(s.subBilingualSwap)
	st.subFloating.Set(s.subFloating)

	st.subProvider.Set(s.subProvider)
	st.subMSCustom.Set(s.subMSCustom)
	st.subMSKey.Set(s.subMSKey)
	st.subMSRegion.Set(s.subMSRegion)
	st.subGoogleCustom.Set(s.subGoogleCustom)
	st.subGoogleKey.Set(s.subGoogleKey)
	st.subDeepLCustom.Set(s.subDeepLCustom)
	st.subDeepLKey.Set(s.subDeepLKey)
	translators := settingsTranslatorURLs(s)
	st.syncValidatedDraft(st.subDeepLEndpoint, &st.lastTranslator[0], translators[0], draftReset)
	st.subTencentID.Set(s.subTencentID)
	st.subTencentKey.Set(s.subTencentKey)
	st.subTencentRegion.Set(s.subTencentRegion)
	st.subMTranCustom.Set(s.subMTranCustom)
	st.syncValidatedDraft(st.subMTranURL, &st.lastTranslator[1], translators[1], draftReset)
	st.subMTranKey.Set(s.subMTranKey)
	st.syncValidatedDraft(st.subLLMBaseURL, &st.lastTranslator[2], translators[2], draftReset)
	st.subLLMKey.Set(s.subLLMKey)
	st.subLLMModel.Set(s.subLLMModel)
	st.subLLMEnableCtx.Set(s.subLLMEnableCtx)
	st.subLLMMaxCtx.Set(s.subLLMMaxCtx)
	st.subLLMDisableThink.Set(s.subLLMDisableThink)
	st.subTestBusy.Set(a.subTestBusy)
	st.subTestResult.Set(a.subTestResult)
	st.subTestErr.Set(a.subTestErr)

	st.hlsVariantPreselect.Set(s.hlsVariantPreselect)
	st.lookBackReplaceTVOD.Set(s.lookBackReplacePLTV)
	st.homePodMode.Set(s.homePodMode)
	st.floatPlayer.Set(s.floatPlayer)
	st.splitLayoutMode.Set(s.splitLayoutMode)
	st.defaultTab.Set(s.defaultTab)
	st.showChannelTab.Set(s.showChannelTab)
	st.showFavoriteTab.Set(s.showFavoriteTab)
	st.showConfigTab.Set(s.showConfigTab)
	st.showSearchTab.Set(s.showSearchTab)
	st.showRecently.Set(s.showRecently)
	st.recentlyMax.Set(s.recentlyMax)
	st.checkUpdatesOnLaunch.Set(s.checkUpdatesOnLaunch)

	w.settings.categoryID.Set(a.settingsCategoryID)
	w.settings.subSheet.Set(a.settingsSubSheet)
	w.settings.dangerConfirmKind.Set(a.dangerConfirmKind)
	w.settings.updateCheckErr.Set(a.updateCheckErr)
	w.settings.resetConfirmOpen.Set(a.resetConfirmOpen)
	w.settings.backupBusy.Set(a.backupBusy)
	w.settings.webdavTestBusy.Set(a.webdavTestBusy)
	w.settings.updateCheckBusy.Set(a.updateCheckBusy)
	w.settings.updateLogModalOpen.Set(a.updateLogModalOpen)
	w.settings.faqModalOpen.Set(a.faqModalOpen)
	w.settings.updateCheckResult.Set(a.updateCheckResult)
	w.settings.updateCheckLastAt.Set(a.updateCheckLastAt)

	st.backupReplaceOpen.Set(a.backupReplaceConfirmOpen)
	st.asrDeleteOpen.Set(a.asrDeleteConfirmOpen)
	st.dangerOpen.Set(a.dangerConfirmKind != "")
	st.backupScopeOpen.Set(a.backupScopeOpen)
	st.sheetOpen.Set(a.settingsSubSheet != "")
	st.backupScopeSel.Set(a.backupScopeSel)
	st.backupScopeCounts.Set(a.backupScopeCounts)
	st.backupScopeRestore.Set(a.backupScopeAction == "restore" && a.backupScopeHasCounts)
	st.backupScopeMerge.Set(a.backupScopePendingMode == store.BackupRestoreMerge)
	if id, ok := strings.CutPrefix(a.settingsSubSheet, pendingProxyDeletePrefix); ok {
		st.proxyDeleteID.Set(id)
		st.proxyDeleteOpen.Set(true)
	} else {
		st.proxyDeleteID.Set("")
		st.proxyDeleteOpen.Set(false)
	}

	st.shortcutError.Set(a.shortcutError)
	if a.shortcutConflict != nil {
		st.shortcutConflict.Set(a.shortcutConflict.Binding.DisplayString() + "\x00" + a.shortcutConflict.ExistingActionName)
	} else {
		st.shortcutConflict.Set("")
	}

	st.previewClearing.Set(a.previewCacheClearing)
	st.logoClearing.Set(a.logoCacheClearing())
	st.epgClearing.Set(a.epgCacheClearing())
	st.dlnaRecvOn.Set(a.dlnaRecvRunning)
	st.dlnaBusy.Set(a.dlnaRecvTransitioning())

	if rev := asrCatalogRev.Load(); rev != st.lastASRRev {
		st.lastASRRev = rev
		st.bumpOps()
	}
	if !changedSettings {
		if st.suppressOps {
			st.suppressOps = false
		} else {
			st.bumpOps()
		}
	}
}

// syncValidatedDraft mirrors a committed value into its validated text draft.
// A draft that still belongs to the committed value (or one the user has since
// edited into an invalid state) is left alone unless force retires it, so
// unrelated UI ticks cannot overwrite an in-progress edit.
func (st *settingsState) syncValidatedDraft(draft *ui.Signal[string], last *string, committed string, force bool) {
	if !force && *last == committed {
		return
	}
	*last = committed
	draft.Set(committed)
}

// bumpOps announces that an external source a derived row reads has changed.
func (st *settingsState) bumpOps() {
	st.opsRev.Update(func(v uint64) uint64 { return v + 1 })
	st.w.settings.opsRev.Update(func(v uint64) uint64 { return v + 1 })
}

// settingsCommit applies a user edit to the canonical model, runs the settings
// diff effects that editor depends on, and republishes the affected domains.
func (a *app) settingsCommit(st *settingsState, mutate func()) {
	prev := a.settings
	prevCollapsed, prevSideW := a.collapsed, a.sidebarWidth
	mutate()
	a.applySettingsEdit(st, prev, prevCollapsed, prevSideW)
}

// applySettingsEdit is the retained successor of the old per-frame Settings
// diff: it guards dangerous toggles, applies the live side effects a changed
// preference needs, persists, projects the committed values back into the form
// signals, and publishes the UI domains that changed.
func (a *app) applySettingsEdit(st *settingsState, prev uiSettings, prevCollapsed bool, prevSideW float32) {
	if st == nil || st.w == nil {
		return
	}
	cur := a.settings
	// Device-local WebDAV credentials have their own debounced writer. Mask them
	// out of the preference diff so typing them never rewrites ui_state_v1.
	webdavChanged := prev.webdavEndpointURL != cur.webdavEndpointURL ||
		prev.webdavUsername != cur.webdavUsername ||
		prev.webdavPassword != cur.webdavPassword ||
		prev.webdavRemotePath != cur.webdavRemotePath
	if webdavChanged {
		a.scheduleWebDAVLocalPersist()
		prev.webdavEndpointURL = cur.webdavEndpointURL
		prev.webdavUsername = cur.webdavUsername
		prev.webdavPassword = cur.webdavPassword
		prev.webdavRemotePath = cur.webdavRemotePath
	}
	if prev == cur && a.collapsed == prevCollapsed && a.sidebarWidth == prevSideW {
		st.project()
		a.publishUI(changeSettings)
		return
	}
	if a.settings.autoFitPlayerWindow != prev.autoFitPlayerWindow {
		a.consumePlayerChannelSelectionForFit()
	}
	inputSettings := a.settings
	// A guarded toggle turned on is a request, not a change: the stored value
	// goes back to off before anything below persists it or acts on it, and the
	// confirmation is queued instead (Codex sign-off P1).
	if a.dangerConfirmKind == "" {
		switch {
		case !prev.autoDeinterlace && a.settings.autoDeinterlace:
			a.requestDangerToggle("deinterlace")
		case !prev.deinterlaceDoubleRate && a.settings.deinterlaceDoubleRate:
			a.requestDangerToggle("doubleRate")
		case !prev.homePodMode && a.settings.homePodMode:
			a.requestDangerToggle("homePod")
		}
	}
	if a.settings == prev && a.collapsed == prevCollapsed && a.sidebarWidth == prevSideW {
		// The guard put a dangerous toggle back to off: the stored settings did
		// not change, so nothing is persisted; only the confirmation is queued.
		st.project()
		a.publishUI(changeSettings)
		return
	}
	// Keep defaultTab pointing at a visible tab whenever tab visibility changes.
	if !isDefaultTabVisible(a.settings.defaultTab, a.settings.showChannelTab, a.settings.showFavoriteTab, a.settings.showConfigTab, a.settings.showSearchTab) {
		a.settings.defaultTab = firstVisibleDefaultTab(a.settings.showChannelTab, a.settings.showFavoriteTab, a.settings.showConfigTab, a.settings.showSearchTab)
	}
	if prev.videoEnhanceEnabled && !a.settings.videoEnhanceEnabled {
		hadEnhance := a.player.qualityEnhance || a.player.frameInterp
		a.player.qualityEnhance = false
		a.player.frameInterp = false
		if hadEnhance && a.player.sessionActive && a.player.channel != nil {
			if !applyLiveVideoEffects(a.activeNativeSurface(), false, false) && a.player.relaySess != nil {
				a.restartPlayerPlayback()
			}
		}
	} else if !a.settings.videoEnhanceEnabled {
		a.player.qualityEnhance = false
		a.player.frameInterp = false
	}
	if a.settings.defaultAspect != prev.defaultAspect {
		a.player.applyAspectPreference(a.settings.defaultAspect)
		if surf := a.activeNativeSurface(); surf != nil {
			surf.SetAspectMode(a.player.aspectIdx)
		}
	}
	if a.settings.subtitleSelection != prev.subtitleSelection {
		if a.settings.subtitleSelection == "关闭" {
			a.player.subtitleMode = 0
			applyLiveSubtitleTrack(a.activeNativeSurface(), subtitleTrackOffID)
			a.stopPlayerSubtitles()
		} else if a.player.subtitleMode == 0 {
			a.player.subtitleMode = 1
			if a.player.sessionActive && a.embeddedSubtitleTrackCount() > 0 {
				a.restartSettingsEmbeddedSubtitles()
			}
		}
	}
	if a.settings.homePodMode != prev.homePodMode {
		if a.player.fusionEngine != nil {
			a.player.fusionEngine.SetHomePodMode(a.settings.homePodMode)
		} else if a.player.sessionActive && a.player.channel != nil {
			settingsHomePodRestart(a)
		}
	}
	// 帧率翻倍 needs 反交错: turning the base filter off drops the dependent
	// option instead of leaving a disabled switch reading "on".
	if prev.autoDeinterlace && !a.settings.autoDeinterlace {
		a.settings.deinterlaceDoubleRate = false
	}
	// 关闭窗口时最小化到托盘 depends on 显示系统托盘图标.
	if prev.showTrayIcon && !a.settings.showTrayIcon {
		a.settings.minimizeToTray = false
	}
	if a.settings.showTrayIcon != prev.showTrayIcon {
		a.applyTrayToggleFromSettings()
	}
	if settingsChangeDecoderOrEngine(prev, a.settings) {
		a.resetNativeFallbackForSettingsChange()
	}
	if a.settings.allowVolumeBoost != prev.allowVolumeBoost {
		if !a.settings.allowVolumeBoost {
			a.player.volume = clampPlaybackVolume(a.player.volume, false)
			a.settings.playbackVolume = clampPlaybackVolume(a.settings.playbackVolume, false)
		}
		a.reportDLNAReceivedAudio(true, false)
		a.applyPlayerAudio(true, false)
	}
	if a.settings.loopMode != prev.loopMode {
		a.applyPlayerLoopMode()
	}
	if (a.settings.hardwareDecode != prev.hardwareDecode ||
		a.settings.forceAVSync != prev.forceAVSync ||
		(prev.autoDeinterlace && !a.settings.autoDeinterlace) ||
		(prev.deinterlaceDoubleRate && !a.settings.deinterlaceDoubleRate)) &&
		a.player.sessionActive && a.player.channel != nil {
		a.restartPlayerPlayback()
	}
	a.splitApplySettings(prev, a.settings)
	if (a.settings.subDisplayMode != prev.subDisplayMode ||
		a.settings.enableSubPunctuation != prev.enableSubPunctuation) &&
		a.player.sessionActive && a.player.subtitleMode >= 2 && a.player.subSession != nil && !a.hasImportedSubtitleCues() {
		a.startCurrentLiveSubtitleSession(a.currentPlayerPosition())
	}
	if a.settings.recentlyMax != prev.recentlyMax {
		limit := max(1, int(a.settings.recentlyMax))
		if a.settings.recentlyMax > prev.recentlyMax && a.store != nil {
			a.reloadRecentlyPlayedForLimit(limit)
		} else if len(a.recentPlayed) > limit {
			a.recentPlayed = a.recentPlayed[:limit]
		}
	}
	if a.previewMgr != nil && (a.settings.previewConcurrency != prev.previewConcurrency || a.settings.previewTimeout != prev.previewTimeout) {
		a.previewMgr.Configure(int(a.settings.previewConcurrency), time.Duration(max(1, int(a.settings.previewTimeout)))*time.Second)
	}
	if a.epgMgr != nil && a.settings.refreshInterval != prev.refreshInterval {
		a.epgMgr.SetTTL(time.Duration(max(30, int(a.settings.refreshInterval))) * time.Minute)
	}
	if (a.settings.customUserAgent != prev.customUserAgent || a.settings.customHTTPHeaders != prev.customHTTPHeaders) && a.uaSession != nil {
		a.uaSession.Reset()
	}
	if settingsAffectSubtitleTranslator(prev, a.settings) {
		a.syncSubtitleTranslator()
		a.playerExtra().subTransError = ""
	}
	if a.settings.enableSubTranslation != prev.enableSubTranslation {
		a.applySettingsSubtitleTranslationToggle()
	} else if a.settings.asrModelName != prev.asrModelName &&
		a.player.sessionActive && (a.player.subSession != nil || a.player.subtitleMode >= 2) {
		a.startCurrentLiveSubtitleSession(a.currentPlayerPosition())
	}
	if settingsAffectManagedHTTPClient(prev, a.settings) {
		a.syncManagedHTTPClient()
	}
	if a.settings.language != prev.language {
		// Rebuild the OS menu bar and retitle every open window in the new
		// language right away, without restarting the app.
		notifyLanguageChanged(a)
	}
	if a.hasDispatcher() && settingsOnlyTextOrNumericChanged(prev, a.settings, prevCollapsed, a.collapsed, prevSideW, a.sidebarWidth) {
		a.scheduleUIStatePersist()
	} else if err := a.persistUIState(); err != nil {
		a.setNotice(i18n.T(a.settings.language, "保存设置失败：")+err.Error(), true)
	}
	switch {
	case a.settings.enableEPG != prev.enableEPG:
		a.reloadLiveSettingsEPG()
	case settingsEPGURLs(a.settings) != settingsEPGURLs(prev):
		a.scheduleLiveSettingsEPG()
	}
	bits := settingsChangeBits(prev, a.settings, prevCollapsed, a.collapsed, prevSideW, a.sidebarWidth)
	if inputSettings != a.settings {
		bits |= changeSettings
	}
	st.project()
	st.suppressOps = true
	a.publishUI(bits)
}

// settingsChangeBits maps a Settings edit onto the uiChange domains its
// consumers subscribe to. It replaces the old windowScope repaint mapping.
func settingsChangeBits(prev, cur uiSettings, prevCollapsed, curCollapsed bool, prevSideW, curSideW float32) uiChange {
	if prev.appearance != cur.appearance ||
		prev.themeColor != cur.themeColor ||
		prev.language != cur.language {
		return changeAll
	}
	bits := changeSettings
	if prevCollapsed != curCollapsed ||
		prevSideW != curSideW ||
		prev.defaultTab != cur.defaultTab ||
		prev.showChannelTab != cur.showChannelTab ||
		prev.showFavoriteTab != cur.showFavoriteTab ||
		prev.showConfigTab != cur.showConfigTab ||
		prev.showSearchTab != cur.showSearchTab ||
		prev.listStyle != cur.listStyle ||
		prev.showGroup != cur.showGroup ||
		prev.showIPv6Icon != cur.showIPv6Icon ||
		prev.showDelay != cur.showDelay ||
		prev.showResolution != cur.showResolution ||
		prev.showPreview != cur.showPreview ||
		prev.useBuiltinLogo != cur.useBuiltinLogo ||
		prev.showRecently != cur.showRecently ||
		prev.recentlyMax != cur.recentlyMax ||
		prev.previewConcurrency != cur.previewConcurrency ||
		prev.previewTimeout != cur.previewTimeout ||
		settingsGlobalRequestOptionsChanged(prev, cur) ||
		prev.rtspOverTCP != cur.rtspOverTCP ||
		prev.playOnLaunch != cur.playOnLaunch ||
		prev.launchPlaySource != cur.launchPlaySource ||
		prev.showBlankConfigTip != cur.showBlankConfigTip ||
		prev.addConfigAdvancedExpanded != cur.addConfigAdvancedExpanded {
		bits |= changeNavigation | changeCatalog | changeCatalogCards
	}
	if prev.defaultPlayer != cur.defaultPlayer ||
		prev.preferredDPI != cur.preferredDPI ||
		prev.defaultAspect != cur.defaultAspect ||
		prev.subtitleSelection != cur.subtitleSelection ||
		prev.videoEnhanceEnabled != cur.videoEnhanceEnabled ||
		prev.videoEnhanceKeep != cur.videoEnhanceKeep ||
		prev.playTimeout != cur.playTimeout ||
		prev.miniBufferTime != cur.miniBufferTime ||
		prev.secondOpen != cur.secondOpen ||
		prev.clearVideoOnSwitch != cur.clearVideoOnSwitch ||
		prev.autoPlayNext != cur.autoPlayNext ||
		prev.showChannelInfo != cur.showChannelInfo ||
		prev.recordPlaybackProgress != cur.recordPlaybackProgress ||
		prev.switchReversal != cur.switchReversal ||
		prev.enableEPG != cur.enableEPG ||
		prev.epgDefaultURL != cur.epgDefaultURL ||
		prev.epgBackupURL1 != cur.epgBackupURL1 ||
		prev.epgBackupURL2 != cur.epgBackupURL2 ||
		prev.epgBackupURL3 != cur.epgBackupURL3 ||
		prev.refreshInterval != cur.refreshInterval ||
		prev.hardwareDecode != cur.hardwareDecode ||
		prev.autoDeinterlace != cur.autoDeinterlace ||
		prev.deinterlaceDoubleRate != cur.deinterlaceDoubleRate ||
		prev.hlsVariantPreselect != cur.hlsVariantPreselect ||
		prev.rtspRedirect != cur.rtspRedirect ||
		prev.rtspOverTCP != cur.rtspOverTCP ||
		prev.optimizeMulticast != cur.optimizeMulticast ||
		settingsAffectSubtitleTranslator(prev, cur) ||
		prev.autoRealtimeSubtitle != cur.autoRealtimeSubtitle ||
		prev.subMainFontSize != cur.subMainFontSize ||
		prev.subOrigFontSize != cur.subOrigFontSize ||
		prev.subOutlineWidth != cur.subOutlineWidth ||
		prev.homePodMode != cur.homePodMode ||
		prev.floatPlayer != cur.floatPlayer ||
		prev.enhancedSystemPlayer != cur.enhancedSystemPlayer ||
		prev.lookBackReplacePLTV != cur.lookBackReplacePLTV ||
		prev.castUserAgent != cur.castUserAgent ||
		prev.subTextColor != cur.subTextColor ||
		prev.subBgOpacity != cur.subBgOpacity ||
		prev.subTranslationMode != cur.subTranslationMode ||
		prev.subBilingualSwap != cur.subBilingualSwap ||
		prev.subFloating != cur.subFloating ||
		prev.splitLayoutMode != cur.splitLayoutMode ||
		prev.subDisplayMode != cur.subDisplayMode ||
		prev.subMainFontSizeFullscreen != cur.subMainFontSizeFullscreen ||
		prev.subOrigFontSizeFullscreen != cur.subOrigFontSizeFullscreen ||
		prev.subFloatCenterX != cur.subFloatCenterX ||
		prev.subFloatCenterY != cur.subFloatCenterY ||
		prev.subFloatFullCenterX != cur.subFloatFullCenterX ||
		prev.subFloatFullCenterY != cur.subFloatFullCenterY ||
		prev.enableSubPunctuation != cur.enableSubPunctuation ||
		prev.subMainBold != cur.subMainBold ||
		prev.subBgMode != cur.subBgMode ||
		prev.subBgColor != cur.subBgColor ||
		prev.subOutlineColor != cur.subOutlineColor ||
		prev.subOrigTextColor != cur.subOrigTextColor ||
		prev.subOrigBold != cur.subOrigBold ||
		prev.subOrigBgColor != cur.subOrigBgColor ||
		prev.subOrigBgOpacity != cur.subOrigBgOpacity ||
		prev.subOrigOutlineWidth != cur.subOrigOutlineWidth ||
		prev.subOrigOutlineColor != cur.subOrigOutlineColor ||
		prev.playbackVolume != cur.playbackVolume ||
		prev.videoQualityEnhancement != cur.videoQualityEnhancement ||
		prev.videoFrameInterpolation != cur.videoFrameInterpolation ||
		prev.forceAVSync != cur.forceAVSync ||
		prev.allowVolumeBoost != cur.allowVolumeBoost ||
		prev.mouseWheelMode != cur.mouseWheelMode ||
		prev.loopMode != cur.loopMode {
		bits |= changePlayerChrome | changePlayerTransport | changePlayerGuide | changePlayerCaptions |
			changeSplitLayout | changeSplitTiles
	}
	return bits
}

// settingsRailPads returns the physical horizontal padding the rail needs so
// the OS caption buttons never cover its header.
func settingsRailPads(dir ui.Direction, bar ui.TitleBar) (left, right float32) {
	left, right = 12, 12
	if dir == ui.RightToLeft {
		_, r := titleBarEdgeInsets(dir, bar, true)
		right = max(r+8, 14)
		return left, right
	}
	l, _ := titleBarEdgeInsets(dir, bar, true)
	left = max(l+8, 14)
	return left, right
}

// settingsDetailPads returns the physical horizontal padding the detail pane
// needs for the OS caption buttons on its side of the window.
func settingsDetailPads(dir ui.Direction, bar ui.TitleBar) (left, right float32) {
	left, right = 24, 24
	if dir == ui.RightToLeft {
		l, _ := titleBarEdgeInsets(dir, bar, false)
		left = max(l+16, 24)
		return left, right
	}
	_, r := titleBarEdgeInsets(dir, bar, false)
	right = max(r+16, 24)
	return left, right
}

// settingsTitleBarHeight reads the titlebar height the Settings header uses.
func settingsTitleBarHeight(w *windowSignals) float32 {
	return resolvedTitleBarHeight(w.titleBar.Get())
}

// buildSettingsWindow makes the window's rail and detail panes once per
// language. All variable values inside are signal bindings, so ordinary state
// changes never rebuild this tree.
func (a *app) buildSettingsWindow(st *settingsState) {
	w := st.w
	c := ui.Current()
	dir := lobeLangDirection(string(w.appearance.resolvedLang.Peek()))
	tr := st.tr

	vibrant := func() bool {
		return c.Vibrancy().Get() && w.appearance.appearance.Get() == "跟随系统"
	}
	c.Root().Style(theme.Style(func(tk *theme.Tokens) s.Attr {
		if vibrant() {
			return s.Background(s.Transparent)
		}
		return s.Background(tk.BgLayout)
	}))

	ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
		// Left icon-badge rail (no harsh dividers over vibrancy).
		rail := ui.Column()
		rail.Style(
			s.Width(214),
			s.Height(s.Fill),
			s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				if vibrant() {
					return s.Attr{}
				}
				return s.Background(tk.BgContainer)
			}),
		)
		rail.Children(func() {
			railHeader := ui.Row()
			railHeader.Style(
				s.Height(func() s.Length { return s.Px(settingsTitleBarHeight(w)) }),
				s.NoShrink(true),
				s.Align(s.Center),
				s.Padding(func() s.Edges {
					l, r := settingsRailPads(dir, w.titleBar.Get())
					return s.Pad(0, r, 0, l)
				}),
			)
			railHeader.DragWindow()
			railHeader.Children(func() {
				ui.Show(func() bool {
					l, r := settingsRailPads(dir, w.titleBar.Get())
					return l <= 14 && r <= 14
				}, func() {
					ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
						ui.Icon(lucide.Settings()).Style(s.FontSize(14), lobeSecondaryColor())
						ui.Text(tr("设置")).Style(s.FontSize(13.5), s.FontWeight(s.Semibold), lobeHeadingColor(), s.SingleLine(true))
					})
				})
			})

			layout.ScrollArea(layout.ScrollAreaProps{}, func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(4, 10, 10, 10), s.Gap(3)).Children(func() {
					for _, item := range aptvSettingsNav {
						if item.id == "reset" {
							continue
						}
						it := item
						lobeSettingsNavRow("set-nav-"+it.id, it.icon, s.Hex(it.badgeHex),
							tr(it.title), staticStr(""), func() bool {
								return st.categoryID.Get() == it.id && !it.danger
							}, func() bool { return it.danger }, func() {
								st.selectCategory(it.id)
							})
					}
				})
			}).Style(s.Grow(1), s.Width(s.Fill))

			for _, item := range aptvSettingsNav {
				if item.id != "reset" {
					continue
				}
				it := item
				ui.Column().Style(s.Width(s.Fill), s.NoShrink(true)).Children(func() {
					// A subtle translucent inset hairline instead of layout.Divider,
					// whose opaque light-mode BorderSecondary renders as an inverted
					// bright stripe across the macOS light vibrancy sidebar.
					ui.Box().Style(s.Width(s.Fill), s.Padding(0, 14, 0, 14)).Children(func() {
						ui.Box().Style(s.Width(s.Fill), s.Height(1), theme.Style(func(tk *theme.Tokens) s.Attr {
							if tk.Dark {
								return s.Background(s.Hex("#FFFFFF").Alpha(0.08))
							}
							return s.Background(s.Hex("#000000").Alpha(0.07))
						}))
					})
					ui.Column().Style(s.Width(s.Fill), s.Padding(8, 10, 10, 10)).Children(func() {
						lobeSettingsNavRow("set-nav-"+it.id, it.icon, s.Hex(it.badgeHex),
							tr(it.title), staticStr(""), staticBool(false), func() bool { return it.danger }, func() {
								a.clearShortcutSettingsUIState()
								a.resetConfirmOpen = true
								w.settings.resetConfirmOpen.Set(true)
								a.publishUI(changeSettings)
							})
					})
				})
			}
		})

		ui.Box().Style(s.Width(1), s.Height(s.Fill), s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BorderSecondary) }))

		// Right detail pane.
		detail := ui.Column()
		detail.Style(
			s.Grow(1),
			s.Height(s.Fill),
			s.MinWidth(0),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgLayout) }),
		)
		detail.Children(func() {
			header := ui.Row()
			header.Style(
				s.Height(func() s.Length { return s.Px(settingsTitleBarHeight(w)) }),
				s.NoShrink(true),
				s.Align(s.Center),
				s.Padding(func() s.Edges {
					l, r := settingsDetailPads(dir, w.titleBar.Get())
					return s.Pad(0, r, 0, l)
				}),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }),
			)
			header.DragWindow()
			header.Children(func() {
				ui.Text(func() string {
					return tr(settingsTitleForID(st.categoryID.Get()))()
				}).Style(s.FontSize(15), s.FontWeight(s.Semibold), lobeHeadingColor(), s.SingleLine(true))
			})
			layout.Divider(layout.DividerProps{})

			layout.ScrollArea(layout.ScrollAreaProps{}, func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(18, 22, 28, 22), s.Gap(18)).Children(func() {
					ui.DynamicOn(func() string { return st.categoryID.Get() }, func(id string) {
						switch id {
						case "language":
							a.renderAPTVSettingsLanguage(st)
						case "cache":
							a.renderAPTVSettingsCache(st)
						case "video":
							a.renderAPTVSettingsVideo(st)
						case "channel":
							a.renderAPTVSettingsChannel(st)
						case "epg":
							a.renderAPTVSettingsEPG(st)
						case "advanced":
							a.renderAPTVSettingsAdvanced(st)
						case "shortcuts":
							a.renderAPTVSettingsShortcuts(st)
						case "ai":
							a.renderAPTVSettingsAI(st)
						case "lab":
							a.renderAPTVSettingsLab(st)
						case "about":
							a.renderAPTVSettingsAbout(st)
						default:
							a.renderAPTVSettingsGeneral(st)
						}
					})
				})
			}).Style(s.Grow(1), s.Width(s.Fill))
		})
	})

	// Dedicated Settings subpage sheets and About modals.
	a.renderSettingsSubSheets(st)
	a.renderAboutInfoModals(st)
	a.renderBackupScopeModal(st)
	a.renderSettingsConfirmations(st)
}

// settingsConfirmConfig describes one safe Settings confirmation.
type settingsConfirmConfig struct {
	key       string
	open      *ui.Signal[bool]
	title     func() string
	message   func() string
	confirm   func() string
	cancel    func() string
	onConfirm func()
	onDismiss func()
}

// settingsConfirmModal renders a Lobe modal whose 取消 button takes the initial
// focus and is the Enter default, so an accidental Enter cancels safely.
func (a *app) settingsConfirmModal(cfg settingsConfirmConfig) {
	if cfg.open == nil {
		return
	}
	dismiss := func() {
		cfg.open.Set(false)
		if cfg.onDismiss != nil {
			cfg.onDismiss()
		}
	}
	lobeModalKeyed(cfg.key, cfg.open, dismiss, func() {
		ui.Column().Style(s.Width(420), s.Gap(12)).Children(func() {
			ui.Text(cfg.title).Style(s.FontSize(15), s.FontWeight(s.Semibold), lobeHeadingColor())
			ui.Text(cfg.message).Style(s.FontSize(13), lobeSecondaryColor(), s.Width(0), s.MinWidth(s.Percent(100)))
			ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8)).Children(func() {
				cancelLabel := func() string { return "取消" }
				if cfg.cancel != nil {
					cancelLabel = cfg.cancel
				}
				cancel := action.Button(cancelLabel, action.ButtonProps{Variant: action.Filled}).AutoFocus()
				cancel.OnClick(dismiss)
				confirmLabel := func() string { return "确定" }
				if cfg.confirm != nil {
					confirmLabel = cfg.confirm
				}
				confirm := action.Button(confirmLabel, action.ButtonProps{Variant: action.Default})
				confirm.Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(
						s.Background(tk.ErrorFillTertiary),
						s.BorderWidth(1),
						s.BorderColor(tk.ErrorBorder),
						s.TextColor(tk.Error),
					)
				}))
				confirm.OnClick(func() {
					cfg.open.Set(false)
					if cfg.onConfirm != nil {
						cfg.onConfirm()
					}
				})
			})
		})
	})
}

// watchSettingsConfirmDismissal mirrors a confirmation dialog's Escape/backdrop
// close back into the Settings model. The dialog only clears its own open
// signal; the Show branch owning the modal is disposed with the same change, so
// a Watch placed inside that branch never sees the false transition. This watch
// lives outside the Show and owns the model-side dismissal instead.
func watchSettingsConfirmDismissal(open *ui.Signal[bool], dismissed func()) {
	if open == nil || dismissed == nil {
		return
	}
	ui.Watch(open.Get, func(cur, prev bool) {
		if prev && !cur {
			dismissed()
		}
	})
}

// renderSettingsConfirmations mounts the safe confirmations the Settings window
// owns: reset-to-defaults, Replace-mode restore, ASR model deletion, the guarded
// playback toggles, and a pending named-proxy deletion.
func (a *app) renderSettingsConfirmations(st *settingsState) {
	tr := st.tr
	watchSettingsConfirmDismissal(st.w.settings.resetConfirmOpen, func() {
		st.a.resetConfirmOpen = false
		st.a.publishUI(changeSettings)
	})
	watchSettingsConfirmDismissal(st.backupReplaceOpen, func() {
		st.a.backupReplaceConfirmOpen = false
		st.a.clearPendingBackupRestore()
		st.a.publishUI(changeSettings)
	})
	watchSettingsConfirmDismissal(st.asrDeleteOpen, func() {
		st.a.asrDeleteConfirmOpen = false
		st.a.asrDeleteConfirmSpec = subtitle.ASRModelSpec{}
		st.a.asrDeleteConfirmName = ""
		st.a.publishUI(changeSettings)
	})
	watchSettingsConfirmDismissal(st.dangerOpen, func() {
		st.a.dangerConfirmKind = ""
		st.a.publishUI(changeSettings)
	})
	watchSettingsConfirmDismissal(st.proxyDeleteOpen, func() {
		st.a.settingsSubSheet = ""
		st.sheetOpen.Set(false)
		st.a.publishUI(changeSettings)
	})
	ui.Show(st.w.settings.resetConfirmOpen.Get, func() {
		a.settingsConfirmModal(settingsConfirmConfig{
			key:  "alert-reset-settings",
			open: st.w.settings.resetConfirmOpen,
			title: func() string {
				return tr("恢复所有设置")()
			},
			message: func() string {
				return tr("仅重置应用偏好设置与侧边栏布局，不会删除配置源、收藏、最近播放。部分设置需要重启 App 后生效。确定恢复默认吗？")()
			},
			confirm: func() string { return tr("恢复默认")() },
			cancel:  func() string { return tr("取消")() },
			onConfirm: func() {
				st.a.resetConfirmOpen = false
				st.w.settings.resetConfirmOpen.Set(false)
				st.a.performResetSettings()
				st.probes.invalidateAll()
				st.project()
				st.a.publishUI(changeAll)
			},
		})
	})

	ui.Show(st.backupReplaceOpen.Get, func() {
		a.settingsConfirmModal(settingsConfirmConfig{
			key:  "alert-backup-replace",
			open: st.backupReplaceOpen,
			title: func() string {
				return tr("覆盖还原备份")()
			},
			message: func() string {
				return tr("覆盖还原将清空当前所选范围内的数据，且无法撤销。确定继续吗？")()
			},
			confirm: func() string { return tr("确认覆盖还原")() },
			cancel:  func() string { return tr("取消")() },
			onConfirm: func() {
				a := st.a
				path := a.backupScopePendingPath
				sel := a.effectiveBackupSelection()
				a.clearPendingBackupRestore()
				a.backupReplaceConfirmOpen = false
				if path != "" {
					if a.store == nil {
						a.setNotice(tr("恢复备份失败：数据存储未初始化")(), true)
					} else if !a.backupBusy {
						a.backupBusy = true
						a.importBackupFromPathAsync(a.store, path, store.BackupRestoreReplace, a.settings.language, sel)
					}
				}
				st.project()
				a.publishUI(changeSettings)
			},
		})
	})

	ui.Show(func() bool { return st.asrDeleteOpen.Get() }, func() {
		title := func() string {
			return fmt.Sprintf(tr("删除语音识别模型「%s」")(), st.a.asrDeleteConfirmName)
		}
		a.settingsConfirmModal(settingsConfirmConfig{
			key:     "alert-asr-delete",
			open:    st.asrDeleteOpen,
			title:   title,
			message: func() string { return tr("删除后需要重新下载该模型文件，确定删除吗？")() },
			confirm: func() string { return tr("确认删除")() },
			cancel:  func() string { return tr("取消")() },
			onConfirm: func() {
				a := st.a
				a.asrDeleteConfirmOpen = false
				a.deleteASRModelAsync(a.asrDeleteConfirmSpec, a.asrDeleteConfirmName)
				st.project()
				a.publishUI(changeSettings)
			},
		})
	})

	ui.Show(func() bool { return st.dangerOpen.Get() }, func() {
		kind := st.w.settings.dangerConfirmKind.Peek()
		title, message := dangerToggleCopy(func(s string) string { return tr(s)() }, kind)
		a.settingsConfirmModal(settingsConfirmConfig{
			key:     "alert-danger-" + kind,
			open:    st.dangerOpen,
			title:   func() string { return title },
			message: func() string { return message },
			confirm: func() string { return tr("确认开启")() },
			cancel:  func() string { return tr("取消")() },
			onConfirm: func() {
				a := st.a
				a.dangerConfirmKind = ""
				a.applyDangerToggle(kind)
				st.project()
				a.publishUI(changeSettings)
			},
		})
	})

	ui.Show(func() bool { return st.proxyDeleteOpen.Get() }, func() {
		id := st.proxyDeleteID.Peek()
		p, ok := st.a.userProxyByID(id)
		if !ok {
			// The proxy vanished while its confirmation was open: close the
			// pending delete after this build rather than writing signals from
			// a view body.
			st.a.postWindowUI(st.w, ui.Current(), func() {
				st.a.settingsSubSheet = ""
				st.a.publishUI(changeSettings)
			})
			return
		}
		a.settingsConfirmModal(settingsConfirmConfig{
			key:   "alert-delete-uproxy",
			open:  st.proxyDeleteOpen,
			title: func() string { return fmt.Sprintf(tr("删除命名代理「%s」")(), p.DisplayName()) },
			message: func() string {
				return tr("删除后，已绑定该代理的配置、频道与收藏将恢复使用全局代理，且无法恢复。确定删除吗？")()
			},
			confirm: func() string { return tr("确认删除")() },
			cancel:  func() string { return tr("取消")() },
			onConfirm: func() {
				a := st.a
				a.deleteUserProxy(p.ID)
				a.settingsSubSheet = ""
				st.sheetOpen.Set(false)
				st.project()
				a.publishUI(changeAll)
			},
		})
	})
}

func (a *app) reloadRecentlyPlayedForLimit(limit int) {
	finish, err := a.beginUIStoreBarrier("")
	if err != nil {
		return
	}
	defer finish()
	if rec, err := a.store.ListRecentlyPlayed(limit); err == nil {
		a.recentPlayed = rec
	}
}

// embeddedSubtitleTrackCount returns how many embedded subtitle tracks the
// live session can switch between. A native surface resolves the menu index
// against the engine's own snapshot (nativeSubtitleTrackID reads that list), so
// the snapshot is authoritative whenever it has tracks; ffprobe metrics may be
// nil (no bundled ffmpeg, probe still running) or hold a list of its own.
// Without engine tracks the probe metrics list is the only source, and it is
// the one the Go overlay extraction indexes.
func (a *app) embeddedSubtitleTrackCount() int {
	if a.activeNativeSurface() != nil && len(a.player.nativeSnap.SubtitleTracks) > 0 {
		return len(a.player.nativeSnap.SubtitleTracks)
	}
	if a.player.metrics != nil {
		return len(a.player.metrics.SubtitleTracks)
	}
	return 0
}

func (a *app) restartSettingsEmbeddedSubtitles() {
	if count := a.embeddedSubtitleTrackCount(); a.player.subTrackIdx < 0 || (count > 0 && a.player.subTrackIdx >= count) {
		a.player.subTrackIdx = 0
	}
	a.stopPlayerSubtitles()
	playURL := a.activePlayerURL()
	if lb := a.player.lookback; lb != nil && strings.TrimSpace(lb.CatchupURL) != "" {
		playURL = lb.CatchupURL
	}
	target, ua, hdrs, proxyURL, _ := a.currentSubtitleStreamTarget(playURL, false)
	a.extractEmbeddedSubtitlesAsync(target, ua, hdrs, proxyURL, a.player.subTrackIdx, a.player.loadReqID, a.player.subGen)
}

func (a *app) updatePlayerSubtitleTranslationMode(imported bool) {
	switch {
	case !a.settings.enableSubTranslation && a.player.subtitleMode == 3:
		a.player.subtitleMode = 2
		if imported {
			a.player.subtitleMode = 1
		}
	case a.settings.enableSubTranslation && a.player.subtitleMode == 2:
		a.player.subtitleMode = 3
	}
}

// applySettingsSubtitleTranslationToggle mirrors the player menu's subtitle mode
// changes. The Settings diff owns the translator refresh and preference write.
func (a *app) applySettingsSubtitleTranslationToggle() {
	imported := a.player.sessionActive && a.hasImportedSubtitleCues()
	a.updatePlayerSubtitleTranslationMode(imported)
	if !a.player.sessionActive || imported {
		return
	}
	if a.player.subtitleMode >= 2 {
		a.startCurrentLiveSubtitleSession(a.currentPlayerPosition())
	} else if a.player.subtitleMode == 1 && a.activeNativeSurface() != nil &&
		a.embeddedSubtitleTrackCount() > 0 &&
		(a.player.subCues == nil || a.player.subFromEmbedded) {
		// Let the player reselect native rendering or the Go translation overlay.
		// The restart normalizes an out-of-range subTrackIdx (a longer track
		// list from an earlier engine or stream) to the first usable track, so
		// disabling translation must not be gated on the stale index itself:
		// otherwise the engine stays on the off track and captions stay lost.
		a.restartSettingsEmbeddedSubtitles()
	}
}

// settingsAffectSubtitleTranslator reports whether any subtitle/translator/ASR/proxy
// field that buildTranslatorConfig() reads changed between prev and cur.
func settingsAffectSubtitleTranslator(prev, cur uiSettings) bool {
	return prev.asrModelName != cur.asrModelName ||
		prev.enableSubTranslation != cur.enableSubTranslation ||
		prev.validateTranslation != cur.validateTranslation ||
		prev.subTargetLang != cur.subTargetLang ||
		prev.subProvider != cur.subProvider ||
		prev.subMSKey != cur.subMSKey ||
		prev.subMSRegion != cur.subMSRegion ||
		prev.subMSCustom != cur.subMSCustom ||
		prev.subGoogleKey != cur.subGoogleKey ||
		prev.subGoogleCustom != cur.subGoogleCustom ||
		prev.subDeepLKey != cur.subDeepLKey ||
		prev.subDeepLEndpoint != cur.subDeepLEndpoint ||
		prev.subDeepLCustom != cur.subDeepLCustom ||
		prev.subTencentID != cur.subTencentID ||
		prev.subTencentKey != cur.subTencentKey ||
		prev.subTencentRegion != cur.subTencentRegion ||
		prev.subMTranURL != cur.subMTranURL ||
		prev.subMTranKey != cur.subMTranKey ||
		prev.subMTranCustom != cur.subMTranCustom ||
		prev.subLLMBaseURL != cur.subLLMBaseURL ||
		prev.subLLMKey != cur.subLLMKey ||
		prev.subLLMModel != cur.subLLMModel ||
		prev.subLLMDisableThink != cur.subLLMDisableThink ||
		prev.subLLMEnableCtx != cur.subLLMEnableCtx ||
		prev.subLLMMaxCtx != cur.subLLMMaxCtx ||
		prev.useSystemHTTPProxy != cur.useSystemHTTPProxy ||
		prev.useCustomProxy != cur.useCustomProxy ||
		prev.customProxyType != cur.customProxyType ||
		prev.customProxyAddr != cur.customProxyAddr ||
		prev.selectProxyID != cur.selectProxyID
}

// settingsAffectManagedHTTPClient reports whether any proxy/timeout/UA/header/network
// setting changed between prev and cur.
func settingsAffectManagedHTTPClient(prev, cur uiSettings) bool {
	return settingsGlobalRequestOptionsChanged(prev, cur) ||
		prev.playTimeout != cur.playTimeout ||
		prev.previewTimeout != cur.previewTimeout ||
		prev.previewConcurrency != cur.previewConcurrency ||
		prev.rtspRedirect != cur.rtspRedirect ||
		prev.rtspOverTCP != cur.rtspOverTCP ||
		prev.optimizeMulticast != cur.optimizeMulticast
}

func settingsGlobalRequestOptionsChanged(prev, cur uiSettings) bool {
	return prev.useSystemHTTPProxy != cur.useSystemHTTPProxy ||
		prev.useCustomProxy != cur.useCustomProxy ||
		prev.customProxyType != cur.customProxyType ||
		prev.customProxyAddr != cur.customProxyAddr ||
		prev.selectProxyID != cur.selectProxyID ||
		prev.customUserAgent != cur.customUserAgent ||
		prev.customHTTPHeaders != cur.customHTTPHeaders
}

// settingsOnlyTextOrNumericChanged reports whether the Settings diff only touched
// text inputs, numeric controls, or sidebar width (and no discrete toggle/picker),
// so live UI edits can be debounced through scheduleUIStatePersist().
func settingsOnlyTextOrNumericChanged(prev, cur uiSettings, prevCollapsed, curCollapsed bool, prevSideW, curSideW float32) bool {
	if prevCollapsed != curCollapsed {
		return false
	}
	masked := prev
	// Text fields
	masked.epgDefaultURL = cur.epgDefaultURL
	masked.epgBackupURL1 = cur.epgBackupURL1
	masked.epgBackupURL2 = cur.epgBackupURL2
	masked.epgBackupURL3 = cur.epgBackupURL3
	masked.customUserAgent = cur.customUserAgent
	masked.customHTTPHeaders = cur.customHTTPHeaders
	masked.customProxyAddr = cur.customProxyAddr
	masked.castUserAgent = cur.castUserAgent
	masked.subMSKey = cur.subMSKey
	masked.subMSRegion = cur.subMSRegion
	masked.subGoogleKey = cur.subGoogleKey
	masked.subDeepLKey = cur.subDeepLKey
	masked.subDeepLEndpoint = cur.subDeepLEndpoint
	masked.subTencentID = cur.subTencentID
	masked.subTencentKey = cur.subTencentKey
	masked.subTencentRegion = cur.subTencentRegion
	masked.subMTranURL = cur.subMTranURL
	masked.subMTranKey = cur.subMTranKey
	masked.subLLMBaseURL = cur.subLLMBaseURL
	masked.subLLMKey = cur.subLLMKey
	masked.subLLMModel = cur.subLLMModel
	masked.subTextColor = cur.subTextColor
	masked.subBgColor = cur.subBgColor
	masked.subOutlineColor = cur.subOutlineColor
	masked.subOrigTextColor = cur.subOrigTextColor
	masked.subOrigBgColor = cur.subOrigBgColor
	masked.subOrigOutlineColor = cur.subOrigOutlineColor
	// Numeric fields
	masked.playTimeout = cur.playTimeout
	masked.miniBufferTime = cur.miniBufferTime
	masked.recentlyMax = cur.recentlyMax
	masked.refreshInterval = cur.refreshInterval
	masked.previewConcurrency = cur.previewConcurrency
	masked.previewTimeout = cur.previewTimeout
	masked.subMainFontSize = cur.subMainFontSize
	masked.subOrigFontSize = cur.subOrigFontSize
	masked.subOutlineWidth = cur.subOutlineWidth
	masked.subBgOpacity = cur.subBgOpacity
	masked.subLLMMaxCtx = cur.subLLMMaxCtx
	masked.subMainFontSizeFullscreen = cur.subMainFontSizeFullscreen
	masked.subOrigFontSizeFullscreen = cur.subOrigFontSizeFullscreen
	masked.subFloatCenterX = cur.subFloatCenterX
	masked.subFloatCenterY = cur.subFloatCenterY
	masked.subFloatFullCenterX = cur.subFloatFullCenterX
	masked.subFloatFullCenterY = cur.subFloatFullCenterY
	masked.subOrigBgOpacity = cur.subOrigBgOpacity
	masked.subOrigOutlineWidth = cur.subOrigOutlineWidth
	masked.playbackVolume = cur.playbackVolume
	return masked == cur && (prev != cur || prevSideW != curSideW)
}

// settingsChangeWindowScope returns the minimal set of native windows that need
// repainting for a Settings edit, avoiding full-app repaints on every keystroke.
func settingsChangeWindowScope(prev, cur uiSettings, prevCollapsed, curCollapsed bool, prevSideW, curSideW float32) windowScope {
	if prev.appearance != cur.appearance ||
		prev.themeColor != cur.themeColor ||
		prev.language != cur.language {
		return winScopeAll
	}
	var scope windowScope
	if prev.asrModelName != cur.asrModelName || prev.checkUpdatesOnLaunch != cur.checkUpdatesOnLaunch {
		scope |= winScopeSettings
	}
	if prevCollapsed != curCollapsed ||
		prevSideW != curSideW ||
		prev.defaultTab != cur.defaultTab ||
		prev.showChannelTab != cur.showChannelTab ||
		prev.showFavoriteTab != cur.showFavoriteTab ||
		prev.showConfigTab != cur.showConfigTab ||
		prev.showSearchTab != cur.showSearchTab ||
		prev.listStyle != cur.listStyle ||
		prev.showGroup != cur.showGroup ||
		prev.showIPv6Icon != cur.showIPv6Icon ||
		prev.showDelay != cur.showDelay ||
		prev.showResolution != cur.showResolution ||
		prev.showPreview != cur.showPreview ||
		prev.useBuiltinLogo != cur.useBuiltinLogo ||
		prev.showRecently != cur.showRecently ||
		prev.recentlyMax != cur.recentlyMax ||
		prev.previewConcurrency != cur.previewConcurrency ||
		prev.previewTimeout != cur.previewTimeout ||
		settingsGlobalRequestOptionsChanged(prev, cur) ||
		prev.rtspOverTCP != cur.rtspOverTCP ||
		prev.playOnLaunch != cur.playOnLaunch ||
		prev.launchPlaySource != cur.launchPlaySource ||
		prev.showBlankConfigTip != cur.showBlankConfigTip ||
		prev.addConfigAdvancedExpanded != cur.addConfigAdvancedExpanded {
		scope |= winScopeMain
	}
	if prev.defaultPlayer != cur.defaultPlayer ||
		prev.preferredDPI != cur.preferredDPI ||
		prev.defaultAspect != cur.defaultAspect ||
		prev.subtitleSelection != cur.subtitleSelection ||
		prev.videoEnhanceEnabled != cur.videoEnhanceEnabled ||
		prev.videoEnhanceKeep != cur.videoEnhanceKeep ||
		prev.playTimeout != cur.playTimeout ||
		prev.miniBufferTime != cur.miniBufferTime ||
		prev.secondOpen != cur.secondOpen ||
		prev.clearVideoOnSwitch != cur.clearVideoOnSwitch ||
		prev.autoPlayNext != cur.autoPlayNext ||
		prev.showChannelInfo != cur.showChannelInfo ||
		prev.recordPlaybackProgress != cur.recordPlaybackProgress ||
		prev.switchReversal != cur.switchReversal ||
		prev.enableEPG != cur.enableEPG ||
		prev.epgDefaultURL != cur.epgDefaultURL ||
		prev.epgBackupURL1 != cur.epgBackupURL1 ||
		prev.epgBackupURL2 != cur.epgBackupURL2 ||
		prev.epgBackupURL3 != cur.epgBackupURL3 ||
		prev.refreshInterval != cur.refreshInterval ||
		prev.hardwareDecode != cur.hardwareDecode ||
		prev.autoDeinterlace != cur.autoDeinterlace ||
		prev.deinterlaceDoubleRate != cur.deinterlaceDoubleRate ||
		prev.hlsVariantPreselect != cur.hlsVariantPreselect ||
		prev.rtspRedirect != cur.rtspRedirect ||
		prev.rtspOverTCP != cur.rtspOverTCP ||
		prev.optimizeMulticast != cur.optimizeMulticast ||
		settingsAffectSubtitleTranslator(prev, cur) ||
		prev.autoRealtimeSubtitle != cur.autoRealtimeSubtitle ||
		prev.subMainFontSize != cur.subMainFontSize ||
		prev.subOrigFontSize != cur.subOrigFontSize ||
		prev.subOutlineWidth != cur.subOutlineWidth ||
		prev.homePodMode != cur.homePodMode ||
		prev.floatPlayer != cur.floatPlayer ||
		prev.enhancedSystemPlayer != cur.enhancedSystemPlayer ||
		prev.lookBackReplacePLTV != cur.lookBackReplacePLTV ||
		prev.castUserAgent != cur.castUserAgent ||
		prev.subTextColor != cur.subTextColor ||
		prev.subBgOpacity != cur.subBgOpacity ||
		prev.subTranslationMode != cur.subTranslationMode ||
		prev.subBilingualSwap != cur.subBilingualSwap ||
		prev.subFloating != cur.subFloating ||
		prev.splitLayoutMode != cur.splitLayoutMode ||
		prev.subDisplayMode != cur.subDisplayMode ||
		prev.subMainFontSizeFullscreen != cur.subMainFontSizeFullscreen ||
		prev.subOrigFontSizeFullscreen != cur.subOrigFontSizeFullscreen ||
		prev.subFloatCenterX != cur.subFloatCenterX ||
		prev.subFloatCenterY != cur.subFloatCenterY ||
		prev.subFloatFullCenterX != cur.subFloatFullCenterX ||
		prev.subFloatFullCenterY != cur.subFloatFullCenterY ||
		prev.enableSubPunctuation != cur.enableSubPunctuation ||
		prev.subMainBold != cur.subMainBold ||
		prev.subBgMode != cur.subBgMode ||
		prev.subBgColor != cur.subBgColor ||
		prev.subOutlineColor != cur.subOutlineColor ||
		prev.subOrigTextColor != cur.subOrigTextColor ||
		prev.subOrigBold != cur.subOrigBold ||
		prev.subOrigBgColor != cur.subOrigBgColor ||
		prev.subOrigBgOpacity != cur.subOrigBgOpacity ||
		prev.subOrigOutlineWidth != cur.subOrigOutlineWidth ||
		prev.subOrigOutlineColor != cur.subOrigOutlineColor ||
		prev.playbackVolume != cur.playbackVolume ||
		prev.videoQualityEnhancement != cur.videoQualityEnhancement ||
		prev.videoFrameInterpolation != cur.videoFrameInterpolation ||
		prev.forceAVSync != cur.forceAVSync ||
		prev.allowVolumeBoost != cur.allowVolumeBoost ||
		prev.mouseWheelMode != cur.mouseWheelMode ||
		prev.loopMode != cur.loopMode {
		scope |= winScopePlayer | winScopeSplit
	}
	if scope == winScopeNone {
		return winScopeSettings
	}
	return scope
}

// settingsWindowCloser closes the Settings window from its Escape handler. It is
// a variable so tests can observe that Escape reaches the window only when no
// sheet, modal or confirmation dialog is open.
var settingsWindowCloser = func(win *mygo.Window) {
	if win != nil && !win.IsDestroyed() {
		win.Close()
	}
}

// settingsConfirmationOpen reports whether a Settings confirmation dialog is
// armed. Such a dialog owns Escape itself (it cancels safely), so the window-level
// handler must not also dismiss a sheet or close the window.
func (a *app) settingsConfirmationOpen() bool {
	return a.resetConfirmOpen || a.backupReplaceConfirmOpen || a.asrDeleteConfirmOpen ||
		a.dangerConfirmKind != "" || strings.HasPrefix(a.settingsSubSheet, pendingProxyDeletePrefix)
}

// dismissTopSettingsSheet closes the topmost Settings sub-sheet or About modal,
// dropping the transient work it owns, and reports whether anything was open.
func (a *app) dismissTopSettingsSheet() bool {
	switch {
	case a.backupScopeOpen:
		a.closeBackupScopeModal()
		return true
	case a.updateLogModalOpen:
		a.updateLogModalOpen = false
		return true
	case a.faqModalOpen:
		a.faqModalOpen = false
		return true
	case a.settingsSubSheet == "asr" && a.asrDownloading:
		return true
	case a.settingsSubSheet != "":
		a.closeSettingsSubSheetState(a.settingsSubSheet)
		return true
	}
	return false
}

func (a *app) clearSettingsConfirmationAndAboutState() {
	a.resetConfirmOpen = false
	// Replace-mode restore captures no path up front — the file dialog opens only
	// from the confirm action — so disarming the flag fully cancels it.
	a.backupReplaceConfirmOpen = false
	a.asrDeleteConfirmOpen = false
	a.asrDeleteConfirmSpec = subtitle.ASRModelSpec{}
	a.asrDeleteConfirmName = ""
	a.dangerConfirmKind = ""
	a.updateLogModalOpen = false
	a.faqModalOpen = false
	a.closeBackupScopeModal()
}

// dismissSettingsTransientsForNavigation keeps an active model download visible.
func (a *app) dismissSettingsTransientsForNavigation() bool {
	a.clearSettingsConfirmationAndAboutState()
	if a.settingsSubSheet == "asr" && a.asrDownloading {
		return false
	}
	a.closeSettingsSubSheetState(a.settingsSubSheet)
	return true
}

// closeSettingsSubSheetState clears one Settings sub-sheet together with the
// in-flight work and drafts it holds, then closes it.
func (a *app) closeSettingsSubSheetState(id string) {
	switch id {
	case "proxy":
		a.clearProxySheetState()
	case "translator":
		a.subTestGen++
		a.subTestBusy = false
		a.subTestResult = ""
		a.subTestErr = ""
	case "asr":
		if !a.asrDownloading {
			a.asrDownloadMsg = ""
		}
	}
	a.settingsSubSheet = ""
}

// settingsHandleEscape is the Settings window's Escape: with a confirmation open
// the dialog answers it; otherwise the first press dismisses an open sub-sheet or
// About modal, and a press with nothing open closes the Settings window.
func (a *app) settingsHandleEscape() {
	if a.shortcutRecordingID != "" {
		a.clearShortcutSettingsUIState()
		a.publishUI(changeSettings)
		return
	}
	if a.settingsConfirmationOpen() {
		return
	}
	if a.dismissTopSettingsSheet() {
		a.publishUI(changeSettings)
		return
	}
	win := a.settingsWindow()
	if win == nil || win == a.mainWindow() {
		return
	}
	settingsWindowCloser(win)
}

// dangerToggleCopy returns the localized title and consequence message for a guarded
// Settings toggle.
func dangerToggleCopy(tr func(string) string, kind string) (title, message string) {
	switch kind {
	case "deinterlace":
		return tr("开启反交错？"),
			tr("反交错会强制软件解码并升高 CPU 占用，低性能设备可能掉帧或卡顿。确定开启吗？")
	case "doubleRate":
		return tr("开启帧率翻倍？"),
			tr("帧率翻倍会以 50/60fps 输出，CPU 占用约翻倍，可能影响其他应用。确定开启吗？")
	case "homePod":
		return tr("开启 HomePod 模式？"),
			tr("HomePod 模式会补偿 -200ms 无线延迟，切换时需要重新连接播放。确定开启吗？")
	default:
		return "", ""
	}
}

func (a *app) requestDangerToggle(kind string) {
	switch kind {
	case "deinterlace":
		a.settings.autoDeinterlace = false
	case "doubleRate":
		a.settings.deinterlaceDoubleRate = false
	case "homePod":
		a.settings.homePodMode = false
		// The engine never saw the unconfirmed value, but clearing it keeps a stale
		// engine state from an earlier confirmation from outliving the request.
		if a.player.fusionEngine != nil {
			a.player.fusionEngine.SetHomePodMode(false)
		}
	default:
		return
	}
	a.dangerConfirmKind = kind
}

// guardDangerToggle turns a just-flipped guarded switch back off and queues its
// confirmation instead, whether or not a stream is playing: APTV warns about the
// consequences of 反交错 / 帧率翻倍 / HomePod 模式 at the moment they are enabled.
// prev and now bracket the switch constructor, whose input runs as it returns: without
// this, the value would reach the end-of-frame settings diff and be persisted (and
// HomePod would restart playback) before the user answered the dialog (Codex sign-off P1).
func (a *app) guardDangerToggle(kind string, prev, now bool) {
	if !now || prev {
		return
	}
	a.requestDangerToggle(kind)
}

// applyDangerToggle commits a guarded setting once the user confirms it. The
// confirmation runs after this pass's settings diff, so the store and the live
// stream are updated here instead of waiting for a diff the next pass would
// snapshot as its baseline.
func settingsChangeDecoderOrEngine(prev, cur uiSettings) bool {
	return cur.hardwareDecode != prev.hardwareDecode ||
		cur.forceAVSync != prev.forceAVSync ||
		cur.autoDeinterlace != prev.autoDeinterlace ||
		cur.deinterlaceDoubleRate != prev.deinterlaceDoubleRate ||
		cur.defaultPlayer != prev.defaultPlayer ||
		cur.enhancedSystemPlayer != prev.enhancedSystemPlayer
}

// resetNativeFallbackForSettingsChange clears sticky native-to-relay fallback state on the
// active player and split slots whenever decoder or playback-engine settings change so the
// next reload retries the newly configured engine instead of staying pinned to the relay.
func (a *app) resetNativeFallbackForSettingsChange() {
	a.player.nativeFallbackToRelay = false
	a.player.triedEnhancedFallback = false
	a.player.triedSystemFallback = false
	a.player.triedCompatTranscode = false
	a.player.compatTranscodeExhausted = false
	if s, ok := a.lookupSplitState(); ok {
		for i := range s.slots {
			s.slots[i].nativeFallbackToRelay = false
			s.slots[i].triedAltEngine = false
		}
	}
}

func (a *app) applyDangerToggle(kind string) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	prevSettings := a.settings
	switch kind {
	case "deinterlace":
		a.settings.autoDeinterlace = true
		a.resetNativeFallbackForSettingsChange()
		if a.player.sessionActive && a.player.channel != nil {
			a.restartPlayerPlayback()
		}
	case "doubleRate":
		a.settings.deinterlaceDoubleRate = true
		a.resetNativeFallbackForSettingsChange()
		if a.player.sessionActive && a.player.channel != nil {
			a.restartPlayerPlayback()
		}
	case "homePod":
		a.settings.homePodMode = true
		if a.player.fusionEngine != nil {
			a.player.fusionEngine.SetHomePodMode(true)
		} else if a.player.sessionActive && a.player.channel != nil {
			settingsHomePodRestart(a)
		}
	default:
		return
	}
	a.splitApplySettings(prevSettings, a.settings)
	if err := a.persistUIState(); err != nil {
		a.setNotice(tr("保存设置失败：")+err.Error(), true)
	}
	a.publishUI(changeSettings | changePlayerChrome | changePlayerTransport | changeSplitLayout | changeSplitTiles)
}

// resetSubtitlePipelines stops the live ASR capture, any in-flight subtitle translation
// and embedded-subtitle extraction. Settings reset and backup restore replace subtitle
// preferences underneath a running session, so the old pipeline must not keep feeding
// captions with stale options (Codex #2 P0-5).
func (a *app) resetSubtitlePipelines() {
	a.cancelSidecarImport()
	a.stopLiveASRCapture(true)
	a.player.subTransGen++
	if a.player.subEmbedCancel != nil {
		a.player.subEmbedCancel()
		a.player.subEmbedCancel = nil
	}
	a.player.subGen++
}

func (a *app) performResetSettings() {
	finish, err := a.beginUIStoreBarrier("恢复默认设置失败：")
	if err != nil {
		return
	}
	defer finish()
	// A debounced WebDAV field edit holds the newest device-local connection.
	// Commit it before the reset reloads that connection, or the reload can read
	// the stale stored copy while the pending timer later writes the new one.
	a.flushPendingWebDAVLocalPersist()
	// Cancel any pending debounced UI-state write before deleting kvKeyUIState so a
	// 300ms timer cannot re-write pre-reset preferences right after the delete.
	a.cancelUIStatePersist()
	if a.store != nil {
		if err := a.store.ResetUIPreferences(); err != nil {
			a.scheduleUIStatePersist()
			a.setNotice(a.locText("恢复默认设置失败：")+err.Error(), true)
			return
		}
		a.recordCommittedUIState("", false)
	}
	a.clearShortcutSettingsUIState()
	a.shortcutReg().ResetAll()
	prevSettings := a.settings
	hadEmbedded := a.player.subFromEmbedded
	prevSubSel := prevSettings.subtitleSelection
	prevSubMode := a.player.subtitleMode
	prevPlayerVol := a.player.volume
	prevHomePod := a.settings.homePodMode
	prevDeint := a.settings.autoDeinterlace
	prevDoubleRate := a.settings.deinterlaceDoubleRate
	prevHW := a.settings.hardwareDecode
	prevEnhanceActive := a.player.qualityEnhance || a.player.frameInterp
	prevRecentlyMax := a.settings.recentlyMax
	prevAppearance := a.settings.appearance
	prevAutoFit := a.settings.autoFitPlayerWindow
	a.settings = defaultUISettings()
	if a.settings.autoFitPlayerWindow != prevAutoFit || !a.settings.autoFitPlayerWindow {
		a.consumePlayerChannelSelectionForFit()
	}
	// The device-local WebDAV connection is preserved by ResetSettings (it is not part of
	// the preference payload), so reload it instead of leaving the in-memory fields blank.
	a.loadWebDAVLocalSettings()
	a.resetSettingsEPGURLDrafts()
	if a.settings.appearance != prevAppearance {
		a.applyNativeAppearance()
	}
	a.sidebarWidthLoaded = false
	if a.dlnaRecvRunning || a.dlnaRecvTransitioning() {
		// Reset is a click frame too: the receiver teardown (>=1s HTTP drain plus
		// os.RemoveAll of the uploaded-media dir) runs off the UI thread (BUG-037).
		a.stopDLNAReceiverFromSettings()
	}
	// A reset can change the UI language: refresh the OS menu bar and every open
	// window title in the restored default language.
	notifyLanguageChanged(a)
	a.syncTrayFromSettings()
	// The reset can change the ASR model, language, display mode and punctuation under a
	// running live subtitle session: stop it instead of letting it run stale (Codex #2 P0-5).
	a.resetSubtitlePipelines()
	// Transient detection/translation verdicts describe the preferences that were just
	// replaced; they must not survive the reset and reappear as stale feedback.
	a.uaPreviewResult = ""
	a.playerExtra().subTransError = ""
	if a.uaSession != nil {
		a.uaSession.Reset()
	}
	if a.previewMgr != nil {
		a.previewMgr.Configure(int(a.settings.previewConcurrency), time.Duration(max(1, int(a.settings.previewTimeout)))*time.Second)
	}
	if a.epgMgr != nil {
		a.epgMgr.SetTTL(time.Duration(max(30, int(a.settings.refreshInterval))) * time.Minute)
	}
	if a.player.fusionEngine != nil {
		a.player.fusionEngine.SetHomePodMode(a.settings.homePodMode)
	}
	if limit := max(1, int(a.settings.recentlyMax)); a.store != nil && a.settings.recentlyMax > prevRecentlyMax {
		if rec, err := a.store.ListRecentlyPlayed(limit); err == nil {
			a.recentPlayed = rec
		}
	} else if len(a.recentPlayed) > limit {
		a.recentPlayed = a.recentPlayed[:limit]
	}
	a.playerExtra().volumePersistDirty = false
	a.syncSubtitleTranslator()
	a.syncManagedHTTPClient()
	a.sidebarWidth = a.resetWidth()
	a.collapsed = false
	a.notifyCollapsedChange()
	a.player.applyPreferences(a.settings)
	if a.settings.loopMode != prevSettings.loopMode {
		a.applyPlayerLoopMode()
	}
	if a.player.volume != prevPlayerVol || a.settings.allowVolumeBoost != prevSettings.allowVolumeBoost {
		a.applyPlayerEngineAudio(true, false)
		a.reportDLNAReceivedAudio(true, false)
	}
	a.player.qualityEnhance = false
	a.player.frameInterp = false
	if surf := a.activeNativeSurface(); surf != nil {
		surf.SetAspectMode(a.player.aspectIdx)
		_ = applyLiveVideoEffects(surf, false, false)
	}
	if settingsChangeDecoderOrEngine(prevSettings, a.settings) {
		a.resetNativeFallbackForSettingsChange()
	}
	if a.player.sessionActive && a.player.channel != nil {
		decoderChanged := a.settings.autoDeinterlace != prevDeint ||
			a.settings.deinterlaceDoubleRate != prevDoubleRate ||
			a.settings.hardwareDecode != prevHW ||
			a.settings.forceAVSync != prevSettings.forceAVSync ||
			(a.player.fusionEngine == nil && a.settings.homePodMode != prevHomePod) ||
			(prevEnhanceActive && a.player.relaySess != nil)
		if decoderChanged {
			a.restartPlayerPlayback()
		} else if a.player.subtitleMode == 1 && !a.hasImportedSubtitleCues() && (hadEmbedded || prevSubSel == "关闭" || prevSubMode != 1) && a.embeddedSubtitleTrackCount() > 0 {
			a.restartSettingsEmbeddedSubtitles()
		}
	}
	if a.player.volume != prevPlayerVol {
		a.applySplitAudioFocus()
	}
	a.splitApplySettings(prevSettings, a.settings)
	a.reloadLiveSettingsEPG()
	a.setNotice(i18n.T(a.settings.language, "已恢复全部默认设置"), false)
	a.publishUI(changeAll)
}

// effectiveBackupSelection treats the untouched zero value as the complete v2
// backup. The scope sheet disables Continue when the user unchecks every box,
// so a deliberate empty selection can never reach an export or restore.
func (a *app) effectiveBackupSelection() store.BackupSelection {
	if !a.backupScopeSel.Any() {
		return store.AllBackupSections()
	}
	return a.backupScopeSel
}

func selectionFromBackupSummary(s store.BackupRestoreSummary) store.BackupSelection {
	return store.BackupSelection{
		Configs:            s.Configs > 0,
		Favorites:          s.Favorites > 0,
		UserProxies:        s.UserProxies > 0,
		Settings:           s.Settings > 0,
		FusionCalibrations: s.FusionCalibrations > 0,
		RecentlyPlayed:     s.RecentlyPlayed > 0,
		PlaybackProgress:   s.PlaybackProgress > 0,
		BrowserBookmarks:   s.BrowserBookmarks > 0,
	}
}

// openBackupExportScope opens the 8-section picker before exporting a backup.
func (a *app) openBackupExportScope() {
	a.clearSettingsConfirmationAndAboutState()
	a.closeSettingsSubSheetState(a.settingsSubSheet)
	a.clearShortcutSettingsUIState()
	if !a.backupScopeSel.Any() {
		a.backupScopeSel = store.AllBackupSections()
	}
	a.backupScopeAction = "export"
	a.backupScopeHasCounts = false
	a.backupScopeOpen = true
	a.publishUI(changeSettings)
}

// openBackupRestoreScope opens the 8-section picker populated with inspected
// counts from a selected backup file, pre-selecting only non-empty sections.
func (a *app) openBackupRestoreScope(path string, mode store.BackupRestoreMode, counts store.BackupRestoreSummary) {
	a.clearSettingsConfirmationAndAboutState()
	a.closeSettingsSubSheetState(a.settingsSubSheet)
	a.clearShortcutSettingsUIState()
	a.backupScopePendingPath = path
	a.backupScopePendingMode = mode
	a.backupScopeCounts = counts
	a.backupScopeHasCounts = true
	a.backupScopeSel = selectionFromBackupSummary(counts)
	a.backupScopeAction = "restore"
	a.backupScopeOpen = true
	a.publishUI(changeSettings)
}

func (a *app) clearPendingBackupRestore() {
	a.backupScopePendingPath = ""
	a.backupScopePendingMode = ""
	a.backupScopeCounts = store.BackupRestoreSummary{}
	a.backupScopeHasCounts = false
}

func (a *app) closeBackupScopeModal() {
	a.backupScopeOpen = false
	a.backupScopeAction = ""
	a.clearPendingBackupRestore()
	a.publishUI(changeSettings)
}

func (a *app) exportBackupToPath(path string) error {
	return a.exportBackupToPathWithSelection(path, a.effectiveBackupSelection())
}

func (a *app) exportBackupToPathWithSelection(path string, sel store.BackupSelection) error {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if a.store == nil {
		return errors.New(tr("数据存储未初始化"))
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New(tr("备份文件路径不能为空"))
	}
	if err := a.flushUIStatePersist(false); err != nil {
		return err
	}
	data, err := a.store.ExportBackupSelected(sel)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

func (a *app) reconcileRestoredModalState(mode store.BackupRestoreMode, sel store.BackupSelection, prevActiveConfigID string) {
	replaceConfigs := mode == store.BackupRestoreReplace && sel.Configs
	replaceFavorites := mode == store.BackupRestoreReplace && sel.Favorites
	replaceProxies := mode == store.BackupRestoreReplace && sel.UserProxies
	replaceSettings := mode == store.BackupRestoreReplace && sel.Settings
	extra := a.pagesExtra()
	// Close the share-link modal so pre-restore credentials or targets never linger.
	a.closeShareLinkModal()
	// The Share Link dismiss must not retire an incoming deep-link play
	// confirmation, so this restore path cancels it explicitly: the pending
	// link was built against the pre-restore snapshot.
	a.cancelDeepLinkPlay()
	// Confirmations and popovers were built against the pre-restore snapshot.
	a.channelMenuOpenKey = ""
	a.deleteConfirmOpen = false
	a.deleteConfirmTarget = configDeleteTarget{}
	a.deleteConfirmCfgTitle = ""
	a.configsBatchDeleteOpen = false
	a.configsBatchDeleteIDs = nil
	a.configsBatchDeleteTargets = nil
	a.clearBatchDeleteConfirm(extra)
	extra.catDeleteConfirmName = ""
	a.clearFavoriteGroupModal()
	a.resetVODSeriesOnRestore()

	proxy, proxyExists := a.userProxyByID(a.proxyEditID)
	before, editing := proxyEditorOriginals.Load(a)
	staleProxy := a.proxyEditID != "" && (!proxyExists || (editing && before != proxy))
	if (a.settingsSubSheet == "proxy" && (replaceProxies || staleProxy)) ||
		strings.HasPrefix(a.settingsSubSheet, pendingProxyDeletePrefix) {
		a.clearProxySheetState()
		a.settingsSubSheet = ""
	}
	if replaceSettings {
		a.dangerConfirmKind = ""
		a.resetConfirmOpen = false
	}
	if replaceConfigs {
		extra.resetHomeSortAndFilters()
	}
	if replaceFavorites {
		a.favGroupFilter = ""
	}
	if replaceConfigs || replaceFavorites {
		a.resetPrimaryTabSelection()
		a.resetGridSelectionCaches()
	} else {
		for id := range a.configsEditSelected {
			if a.findConfigByID(id) == nil {
				delete(a.configsEditSelected, id)
			}
		}
	}

	if a.catModalOpen {
		cfg := a.findConfigByID(a.catModalCfgID)
		if replaceConfigs || cfg == nil {
			a.catModalOpen = false
		}
		if !a.catModalOpen || !slices.Contains(cfg.CategoryList, a.catRenameOrig) {
			a.catRenameOrig, a.catRenameNew, a.catModalError = "", "", ""
		}
	}
	if a.channelModalOpen && (replaceConfigs || !isConfigWritable(a.findConfigByID(a.channelModalCfgID))) {
		a.closeAddChannelModal()
	}
	if a.editCfgModalOpen && (replaceConfigs || a.findConfigByID(a.editCfgID) == nil) {
		a.closeEditConfigModal()
	}

	channels := func(id string) []model.Channel {
		if cfg := a.findConfigByID(id); cfg != nil && a.ensureConfigChannelsLoaded(id) {
			return cfg.Channels
		}
		return nil
	}
	hasFavorite := func(key string) bool {
		return slices.ContainsFunc(a.favorites, func(fav model.Favorite) bool {
			return fav.Key == key
		})
	}
	if a.editChModalOpen {
		if (a.editChIsFav && (replaceFavorites || !hasFavorite(a.editChOrigKey))) ||
			(!a.editChIsFav && (replaceConfigs || findEntryIndex(channels(a.editChCfgID), a.editChEntryID, false) < 0)) {
			a.editChModalOpen = false
			a.bumpEditChannelModalGen()
			a.clearModalWrites(modalWriteEditChannel)
			a.clearFavoriteEditSnapshot()
		}
	}
	if a.detailChModalOpen {
		var restored model.Channel
		if a.detailChCfgID == "" {
			if !replaceFavorites {
				key := itemSelectionID(a.detailCh, true)
				for _, fav := range a.favorites {
					if fav.Key == key {
						restored = fav.Channel
						break
					}
				}
			}
		} else if !replaceConfigs {
			rows := channels(a.detailChCfgID)
			if idx := findEntryIndex(rows, a.detailCh.EntryID(), false); idx >= 0 {
				restored = rows[idx]
			}
		}
		if restored == nil {
			a.detailChModalOpen = false
		} else {
			a.detailCh = restored.Clone()
		}
	}

	if !(replaceConfigs || replaceFavorites) && (a.batchSelectMode || len(a.batchSelected) != 0 || a.batchMoveModalOpen) {
		var valid map[string]bool
		switch a.activeTab {
		case "favorites":
			valid = make(map[string]bool, len(a.favorites))
			for _, fav := range a.favorites {
				valid[fav.Key] = true
			}
			a.batchMoveModalOpen = false
		case "home", "channels":
			if cfg := a.findConfigByID(a.activeConfigID); cfg != nil && !cfg.Archive && cfg.ID == prevActiveConfigID {
				rows := channels(cfg.ID)
				valid = make(map[string]bool, len(rows))
				for _, ch := range rows {
					valid[ch.EntryID()] = true
				}
			}
		}
		if valid == nil {
			a.batchSelectMode = false
			a.clearBatchSelection()
			a.batchMoveModalOpen = false
		} else {
			for id := range a.batchSelected {
				if !valid[id] {
					a.setBatchSelected(id, false)
					a.batchMoveModalOpen = false
				}
			}
		}
		if len(a.batchSelected) == 0 {
			a.batchMoveModalOpen = false
		}
	}
	if !a.batchMoveModalOpen {
		a.batchMoveGroup = ""
	}
}

func (a *app) applyRestoredBackupState(mode store.BackupRestoreMode, summary store.BackupRestoreSummary) {
	a.applyRestoredBackupStateWithSelection(mode, store.AllBackupSections(), summary)
}

func (a *app) applyRestoredBackupStateWithSelection(mode store.BackupRestoreMode, sel store.BackupSelection, summary store.BackupRestoreSummary) {
	a.clearManualPreviewKeys()
	a.cancelUIStatePersist()
	// A refresh started against the pre-restore snapshot owns a busy latch and
	// network work that no longer describes this store when configs, proxies, or
	// settings changed.
	if sel.Configs || sel.UserProxies || sel.Settings {
		a.cancelActiveRefresh()
		if a.previewMgr != nil {
			a.previewMgr.CancelAll()
		}
		a.clearThumbBitmaps()
	}
	if sel.Settings {
		a.resetSettingsEPGURLDrafts()
	}
	prevActiveConfigID := a.activeConfigID
	prevSettings := a.settings
	prevPlayerVol := a.player.volume
	prevHomePod := a.settings.homePodMode
	prevDeint := a.settings.autoDeinterlace
	prevDoubleRate := a.settings.deinterlaceDoubleRate
	prevHW := a.settings.hardwareDecode
	prevEnhanceActive := a.player.qualityEnhance || a.player.frameInterp
	prevAspect := a.settings.defaultAspect
	prevSubMode := a.player.subtitleMode
	hadLiveASR := a.player.subSession != nil
	hadEmbedded := a.player.subFromEmbedded
	prevSubSel := a.settings.subtitleSelection
	prevAppearance := a.settings.appearance
	if a.addModalOpen && (sel.Configs || sel.UserProxies) {
		// Retire I/O from the previous store snapshot while keeping the draft editable.
		a.addModalGen++
		a.addModalBusy = false
		a.resetConfigFormTransientState()
	}
	if sel.Configs {
		a.stopLANUploadServer()
		clear(a.localPlaylistImports)
		a.browserCreatingConfig = false
		a.browserPendingAdds = nil
	}
	if sel.Settings {
		a.clearShortcutSettingsUIState()
	}
	prevAutoFit := a.settings.autoFitPlayerWindow
	if mode == store.BackupRestoreReplace {
		if sel.Settings {
			a.settings = defaultUISettings()
			a.consumePlayerChannelSelectionForFit()
			a.sidebarWidth = a.resetWidth()
			a.sidebarWidthLoaded = false
			a.collapsed = false
			a.quickPlayHistory = nil
			a.localVideoHistory = nil
			a.channelASRModelMap = nil
			a.channelAudioTrackMap = nil
			a.shortcutsLoaded = false
			if a.shortcuts != nil {
				a.shortcuts.ResetAll()
			}
		}
		if sel.Configs {
			a.setActiveConfigID("")
			a.selectedFilter = ""
		}
	}
	if sel.Settings || (mode == store.BackupRestoreReplace && sel.UserProxies) {
		a.loadPersistedStateFromStore()
		if sel.Settings && (a.settings.autoFitPlayerWindow != prevAutoFit || !a.settings.autoFitPlayerWindow) {
			a.consumePlayerChannelSelectionForFit()
		}
		a.pruneLocalVideoSizeCache()
		if a.settings.appearance != prevAppearance {
			a.applyNativeAppearance()
		}
	}
	a.reloadFromStore()
	closePlayer := (mode == store.BackupRestoreReplace && sel.Configs) ||
		(a.player.configID != "" && a.findConfigByID(a.player.configID) == nil)
	if closePlayer {
		// Pending playback writes belong to the pre-restore store snapshot.
		a.playerExtra().volumePersistDirty = false
		a.player.skipPlaybackProgress = true
		a.cancelSettingsEPGReload()
		a.closePlayerSession()
		a.player.configID = ""
		a.player.channel = nil
		a.player.playlist = nil
		a.closePlayerCompanionWindows()
		applyWindowClose(a.currentPlayerWindow())
	}
	if mode == store.BackupRestoreReplace && sel.Configs {
		a.clearSplitSlots()
	} else if s, ok := a.lookupSplitState(); ok {
		for i := range s.slots {
			if id := s.slots[i].configID; id != "" && a.findConfigByID(id) == nil {
				a.closeSplitSlot(i)
			}
		}
	}
	if sel.UserProxies || sel.Settings || sel.Configs {
		// Named proxies can change even when the managed global route stays the same.
		a.closePooledProxyClients(false)
		validProxyIDs := make(map[string]struct{}, len(a.userProxies))
		for _, proxy := range a.userProxies {
			validProxyIDs[proxy.ID] = struct{}{}
		}
		a.scrubLiveProxyIDs(func(id string) bool {
			_, valid := validProxyIDs[id]
			return !valid
		})
		a.formProxyChoice = a.resolveNamedProxyChoice(a.formProxyChoice)
		a.editCfgProxyID = a.resolveNamedProxyChoice(a.editCfgProxyID)
	}
	if sel.Configs || sel.UserProxies {
		for _, cfg := range a.configs {
			a.bumpConfigRev(cfg.ID)
		}
	}
	if sel.Settings {
		// A restored backup can replace the UI language: rebuild the localized OS
		// chrome at once instead of leaving the menu bar and titles in the old one.
		notifyLanguageChanged(a)
		a.syncTrayFromSettings()
	}
	if sel.Settings || closePlayer {
		// A restore can replace the subtitle preferences under a live session: stop the
		// running ASR capture and cancel in-flight translation/extraction.
		a.resetSubtitlePipelines()
	}
	if sel.Favorites || sel.UserProxies {
		a.favoritesRev++
	}
	if sel.Configs || sel.Favorites {
		a.selectionEpoch++
	}
	if sel.UserProxies {
		clear(a.proxyTestResults)
		clear(a.proxyTestErrors)
		if a.proxyTesting != nil {
			clear(a.proxyTesting)
		}
		for id := range a.proxyTestGen {
			a.proxyTestGen[id]++
		}
	}
	if sel.Settings && ((a.activeTab == "home" && !a.settings.showChannelTab) ||
		(a.activeTab == "favorites" && !a.settings.showFavoriteTab) ||
		(a.activeTab == "configs" && !a.settings.showConfigTab) ||
		(a.activeTab == "search" && !a.settings.showSearchTab) ||
		a.activeTab == "") {
		a.activeTab = a.resolveStartupTab()
	}
	// Finalize any playback_progress snapshot recorded during the commit→reload gap before
	// clearing storeRestorePending so an async checkpoint fired during the gap cannot survive.
	if sel.PlaybackProgress {
		a.finalizeRestoredCheckpoints()
	}
	a.storeRestorePending.Store(false)
	if v, ok := browserStates.Load(a); ok {
		if st, ok := v.(*browserWindowState); ok && st != nil {
			a.ensureBrowserPrefs(st)
			if sel.BrowserBookmarks {
				// A bookmark mutation from the previous store epoch no longer completes.
				st.mu.Lock()
				st.bookmarkWriting = false
				st.mu.Unlock()
				a.refreshBrowserBookmarks(st)
			}
		}
	}
	a.reconcileRestoredModalState(mode, sel, prevActiveConfigID)
	if sel.Settings {
		if a.uaSession != nil {
			a.uaSession.Reset()
		}
		if a.previewMgr != nil {
			a.previewMgr.Configure(int(a.settings.previewConcurrency), time.Duration(max(1, int(a.settings.previewTimeout)))*time.Second)
		}
		if a.epgMgr != nil {
			a.epgMgr.SetTTL(time.Duration(max(30, int(a.settings.refreshInterval))) * time.Minute)
		}
		if a.player.fusionEngine != nil {
			a.player.fusionEngine.SetHomePodMode(a.settings.homePodMode)
		}
		if limit := max(1, int(a.settings.recentlyMax)); len(a.recentPlayed) > limit {
			a.recentPlayed = a.recentPlayed[:limit]
		}
		a.playerExtra().volumePersistDirty = false
		a.player.applyPreferences(a.settings)
		if a.settings.loopMode != prevSettings.loopMode {
			a.applyPlayerLoopMode()
		}
		if a.player.volume != prevPlayerVol || a.settings.allowVolumeBoost != prevSettings.allowVolumeBoost {
			a.applyPlayerEngineAudio(true, false)
			a.reportDLNAReceivedAudio(true, false)
		}
		if a.player.sessionActive && a.settings.subtitleSelection != "关闭" {
			// Keep the player's selected source. Auto-realtime controls startup, so a
			// manually started session also survives a merge with unchanged preferences.
			switch {
			case prevSubMode == 0 && prevSubSel == a.settings.subtitleSelection:
				a.player.subtitleMode = 0
			case prevSubMode >= 2 && (a.hasImportedSubtitleCues() || !prevSettings.autoRealtimeSubtitle || a.settings.autoRealtimeSubtitle):
				a.player.subtitleMode = prevSubMode
				if prevSettings.enableSubTranslation != a.settings.enableSubTranslation {
					a.updatePlayerSubtitleTranslationMode(a.hasImportedSubtitleCues())
				}
			}
		}
		if surf := a.activeNativeSurface(); surf != nil {
			if a.settings.defaultAspect != prevAspect {
				surf.SetAspectMode(a.player.aspectIdx)
			}
			if !a.settings.videoEnhanceEnabled {
				_ = applyLiveVideoEffects(surf, false, false)
			}
			if a.settings.subtitleSelection == "关闭" && prevSubSel != "关闭" {
				applyLiveSubtitleTrack(surf, subtitleTrackOffID)
			}
		}
		if a.settings.subtitleSelection == "关闭" {
			a.stopPlayerSubtitles()
		}
		if settingsChangeDecoderOrEngine(prevSettings, a.settings) {
			a.resetNativeFallbackForSettingsChange()
		}
		if a.player.sessionActive && a.player.channel != nil {
			homePodNeedsRestart := a.player.fusionEngine == nil && a.settings.homePodMode != prevHomePod
			decoderChanged := a.settings.autoDeinterlace != prevDeint ||
				a.settings.deinterlaceDoubleRate != prevDoubleRate ||
				a.settings.hardwareDecode != prevHW ||
				a.settings.forceAVSync != prevSettings.forceAVSync ||
				(prevEnhanceActive && !a.settings.videoEnhanceEnabled && a.player.relaySess != nil)
			if homePodNeedsRestart {
				settingsHomePodRestart(a)
			} else if decoderChanged {
				a.restartPlayerPlayback()
			} else if a.player.subtitleMode >= 2 && hadLiveASR && !a.hasImportedSubtitleCues() {
				a.startCurrentLiveSubtitleSession(a.currentPlayerPosition())
			} else if a.player.subtitleMode == 1 && !a.hasImportedSubtitleCues() &&
				(hadEmbedded || a.embeddedSubtitleTrackCount() > 0) {
				// embeddedSubtitleTrackCount resolves the engine's list only while
				// its surface is attached; a detached snapshot left over from the
				// previous channel must not start an extraction for this one.
				a.restartSettingsEmbeddedSubtitles()
			}
		}
		if a.player.volume != prevPlayerVol {
			a.applySplitAudioFocus()
		}
		a.splitApplySettings(prevSettings, a.settings)
		a.syncSubtitleTranslator()
		a.notifyCollapsedChange()
	}
	if sel.Settings || sel.UserProxies {
		a.syncManagedHTTPClient()
	}
	if !closePlayer && (sel.Settings || sel.Configs) {
		a.reloadLiveSettingsEPG()
	}
	a.setNotice(formatBackupRestoredNotice(a.settings.language, sel, summary), false)
	a.publishUI(changeAll)
}

func formatBackupRestoredNotice(lang string, sel store.BackupSelection, summary store.BackupRestoreSummary) string {
	tr := i18n.Translator(lang)
	if sel == store.AllBackupSections() {
		return fmt.Sprintf(tr("已恢复备份：%d 个配置、%d 个收藏、%d 个代理"), summary.Configs, summary.Favorites, summary.UserProxies)
	}
	var parts []string
	appendPart := func(selected bool, label string, count int) {
		if selected {
			parts = append(parts, fmt.Sprintf("%s %d", tr(label), count))
		}
	}
	appendPart(sel.Configs, "配置源", summary.Configs)
	appendPart(sel.Favorites, "收藏", summary.Favorites)
	appendPart(sel.UserProxies, "命名代理", summary.UserProxies)
	appendPart(sel.Settings, "偏好设置", summary.Settings)
	appendPart(sel.FusionCalibrations, "音画同步校准", summary.FusionCalibrations)
	appendPart(sel.RecentlyPlayed, "最近播放", summary.RecentlyPlayed)
	appendPart(sel.PlaybackProgress, "播放进度", summary.PlaybackProgress)
	appendPart(sel.BrowserBookmarks, "网页书签", summary.BrowserBookmarks)
	return fmt.Sprintf(tr("已恢复备份：%s"), strings.Join(parts, " · "))
}

func (a *app) importBackupFromPath(path string, mode store.BackupRestoreMode) error {
	return a.importBackupFromPathWithSelection(path, mode, a.effectiveBackupSelection())
}

func (a *app) importBackupFromPathWithSelection(path string, mode store.BackupRestoreMode, sel store.BackupSelection) error {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if a.store == nil {
		return errors.New(tr("数据存储未初始化"))
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New(tr("备份文件路径不能为空"))
	}
	raw, err := readBackupFile(path)
	if err != nil {
		return err
	}
	// The restore below reloads the device-local WebDAV connection. Commit a
	// pending debounced edit first so that reload cannot resurrect the stale
	// stored copy while the timer later writes the newer one.
	a.flushPendingWebDAVLocalPersist()
	a.suspendUIStatePersist()
	a.storeRestorePending.Store(true)
	summary, err := a.restoreBackupWithSelection(a.store, raw, mode, sel)
	if err != nil {
		a.storeRestorePending.Store(false)
		a.resumeUIStatePersist(false)
		return err
	}
	if sel.PlaybackProgress {
		a.snapshotRestoredCheckpoints(a.store)
	}
	a.applyRestoredBackupStateWithSelection(mode, sel, summary)
	a.resumeUIStatePersist(true)
	return nil
}

func (a *app) exportBackupDialogAsyncWithSelection(sel store.BackupSelection) {
	lang := a.settings.language
	tr := func(s string) string { return i18n.T(lang, s) }
	if a.backupBusy {
		return
	}
	st := a.store
	if st == nil {
		a.setNotice(tr("导出备份失败：数据存储未初始化"), true)
		return
	}
	a.backupBusy = true
	a.publishUI(changeSettings)
	// Attach the sheet to the Settings window the button lives in (settingsWindow
	// falls back to Main when none is open), captured on the UI thread before the
	// goroutine runs (Codex sign-off P1).
	win := a.settingsWindow()
	defaultName := fmt.Sprintf("binggantv-backup-%s.json", time.Now().Format("20060102-150405"))
	dialogTitle := tr("导出数据备份")
	filterName := tr("JSON 备份文件")
	go func() {
		outPath, err := backupSaveDialog(mygo.SaveDialogOptions{
			Parent:      win,
			Title:       dialogTitle,
			DefaultPath: defaultName,
			Filters:     []mygo.FileFilter{{Name: filterName, Extensions: []string{"json"}}},
		})
		if err != nil {
			a.dispatchUI(changeSettings, func() {
				a.backupBusy = false
				a.setNotice(tr("打开保存对话框失败"), true)
			})
			return
		}
		outPath = strings.TrimSpace(outPath)
		if outPath == "" {
			a.dispatchUI(changeSettings, func() { a.backupBusy = false })
			return
		}
		accepted, writeErr := a.runTrackedBackupExportWithSelection(st, outPath, sel)
		if !accepted {
			a.dispatchUI(changeSettings, func() { a.backupBusy = false })
			return
		}
		a.dispatchUI(changeSettings, func() {
			a.backupBusy = false
			if writeErr != nil {
				a.setNotice(localWebDAVExportErrorText(lang), true)
				return
			}
			a.setNotice(fmt.Sprintf(tr("已导出备份到 %s"), outPath), false)
		})
	}()
}

// pickBackupForRestoreAsync opens the native file picker first, runs read-only
// InspectBackupSummary on the chosen file, and opens the selective scope sheet
// pre-filtered to non-empty sections before any SQLite write or Replace prompt.
func (a *app) pickBackupForRestoreAsync(mode store.BackupRestoreMode) {
	lang := a.settings.language
	tr := func(s string) string { return i18n.T(lang, s) }
	if a.backupBusy {
		return
	}
	if a.store == nil {
		a.setNotice(tr("恢复备份失败：数据存储未初始化"), true)
		return
	}
	win := a.settingsWindow()
	if a.isShuttingDown() || win == nil {
		return
	}
	ctx := a.settingsOperationsContext()
	a.backupBusy = true
	a.publishUI(changeSettings)
	title := tr("选择备份文件（合并导入）")
	if mode == store.BackupRestoreReplace {
		title = tr("选择备份文件（覆盖还原）")
	}
	filterName := tr("JSON 备份文件")
	complete := func(path string, counts store.BackupRestoreSummary, notice string) {
		a.dispatchUI(changeSettings, func() {
			a.backupBusy = false
			if a.isShuttingDown() || ctx.Err() != nil || a.settingsWindow() != win {
				return
			}
			if notice != "" {
				a.setNotice(notice, true)
			} else if path != "" {
				a.openBackupRestoreScope(path, mode, counts)
			}
		})
	}
	go func() {
		paths, err := backupOpenDialog(mygo.OpenDialogOptions{
			Parent: win,
			Title:  title,
			Filters: []mygo.FileFilter{
				{Name: filterName, Extensions: []string{"json"}},
			},
		})
		if ctx.Err() != nil {
			complete("", store.BackupRestoreSummary{}, "")
			return
		}
		if err != nil {
			complete("", store.BackupRestoreSummary{}, tr("打开文件对话框失败"))
			return
		}
		if len(paths) == 0 || strings.TrimSpace(paths[0]) == "" {
			complete("", store.BackupRestoreSummary{}, "")
			return
		}
		inPath := strings.TrimSpace(paths[0])
		raw, err := readBackupFile(inPath)
		if err != nil {
			complete("", store.BackupRestoreSummary{}, tr("读取备份文件失败：")+backupImportErrorText(lang, err))
			return
		}
		counts, err := store.InspectBackupSummary(raw)
		if err != nil {
			complete("", store.BackupRestoreSummary{}, tr("恢复备份失败：")+backupImportErrorText(lang, err))
			return
		}
		complete(inPath, counts, "")
	}()
}

// importBackupFromPathAsync runs the tracked restore on a worker goroutine and
// publishes the restored snapshot on the UI thread. The dialog flow and tests
// share it, so the commit→reload gap (storeRestorePending) is exercised by the
// same code the app runs. lang is captured on the UI thread because the worker
// must not read Settings concurrently with edits.
type backupErrorMessages struct {
	tooLarge           string
	unsupportedVersion string
	invalidFormat      string
	limitsExceeded     string
	invalidData        string
}

var backupErrorMessagesByLanguage = map[i18n.Lang]backupErrorMessages{
	i18n.LangEn: {
		tooLarge:           "Backup file exceeds the maximum size limit (128 MiB).",
		unsupportedVersion: "Unsupported backup file version.",
		invalidFormat:      "Invalid or corrupted backup file format.",
		limitsExceeded:     "Backup data exceeds supported limits.",
		invalidData:        "Backup file contains invalid or unsupported data.",
	},
	i18n.LangZhHant: {
		tooLarge:           "備份內容超過上限（最大 128 MiB）",
		unsupportedVersion: "不支援的備份版本",
		invalidFormat:      "備份檔案格式無效或已損壞",
		limitsExceeded:     "備份資料超出支援上限",
		invalidData:        "備份檔案包含無效或不支援的資料",
	},
	i18n.LangZhHK: {
		tooLarge:           "備份內容超過上限（最大 128 MiB）",
		unsupportedVersion: "不支援的備份版本",
		invalidFormat:      "備份檔案格式無效或已損壞",
		limitsExceeded:     "備份資料超出支援上限",
		invalidData:        "備份檔案包含無效或不支援的資料",
	},
	i18n.LangJa: {
		tooLarge:           "バックアップファイルが最大サイズ上限（128 MiB）を超えています。",
		unsupportedVersion: "サポートされていないバックアップバージョンです。",
		invalidFormat:      "バックアップファイルの形式が無効か破損しています。",
		limitsExceeded:     "バックアップデータがサポート上限を超えています。",
		invalidData:        "バックアップファイルに無効または非対応のデータが含まれています。",
	},
	i18n.LangDe: {
		tooLarge:           "Die Sicherungsdatei überschreitet das maximale Größenlimit (128 MiB).",
		unsupportedVersion: "Nicht unterstützte Version der Sicherungsdatei.",
		invalidFormat:      "Ungültiges oder beschädigtes Format der Sicherungsdatei.",
		limitsExceeded:     "Die Sicherungsdaten überschreiten die unterstützten Grenzwerte.",
		invalidData:        "Die Sicherungsdatei enthält ungültige oder nicht unterstützte Daten.",
	},
	i18n.LangEs: {
		tooLarge:           "El archivo de copia de seguridad supera el límite máximo de tamaño (128 MiB).",
		unsupportedVersion: "Versión de archivo de copia de seguridad no compatible.",
		invalidFormat:      "Formato de archivo de copia de seguridad no válido o dañado.",
		limitsExceeded:     "Los datos de la copia de seguridad superan los límites admitidos.",
		invalidData:        "El archivo de copia de seguridad contiene datos no válidos o no compatibles.",
	},
	i18n.LangPt: {
		tooLarge:           "O arquivo de backup excede o limite máximo de tamanho (128 MiB).",
		unsupportedVersion: "Versão do arquivo de backup não suportada.",
		invalidFormat:      "Formato de arquivo de backup inválido ou corrompido.",
		limitsExceeded:     "Os dados do backup excedem os limites suportados.",
		invalidData:        "O arquivo de backup contém dados inválidos ou não suportados.",
	},
	i18n.LangRu: {
		tooLarge:           "Файл резервной копии превышает максимальный размер (128 МиБ).",
		unsupportedVersion: "Неподдерживаемая версия файла резервной копии.",
		invalidFormat:      "Недопустимый или повреждённый формат файла резервной копии.",
		limitsExceeded:     "Данные резервной копии превышают допустимые пределы.",
		invalidData:        "Файл резервной копии содержит недопустимые или неподдерживаемые данные.",
	},
	i18n.LangAr: {
		tooLarge:           "يتجاوز ملف النسخ الاحتياطي الحد الأقصى للحجم (128 ميغابايت).",
		unsupportedVersion: "إصدار ملف النسخ الاحتياطي غير مدعوم.",
		invalidFormat:      "تنسيق ملف النسخ الاحتياطي غير صالح أو تالف.",
		limitsExceeded:     "تتجاوز بيانات النسخ الاحتياطي الحدود المدعومة.",
		invalidData:        "يحتوي ملف النسخ الاحتياطي على بيانات غير صالحة أو غير مدعومة.",
	},
	i18n.LangTh: {
		tooLarge:           "ไฟล์สำรองข้อมูลมีขนาดเกินขีดจำกัดสูงสุด (128 MiB)",
		unsupportedVersion: "ไม่รองรับเวอร์ชันของไฟล์สำรองข้อมูลนี้",
		invalidFormat:      "รูปแบบไฟล์สำรองข้อมูลไม่ถูกต้องหรือเสียหาย",
		limitsExceeded:     "ข้อมูลในไฟล์สำรองเกินขีดจำกัดที่รองรับ",
		invalidData:        "ไฟล์สำรองข้อมูลมีข้อมูลที่ไม่ถูกต้องหรือไม่รองรับ",
	},
	i18n.LangTr: {
		tooLarge:           "Yedekleme dosyası maksimum boyut sınırını (128 MiB) aşıyor.",
		unsupportedVersion: "Desteklenmeyen yedekleme dosyası sürümü.",
		invalidFormat:      "Geçersiz veya bozuk yedekleme dosyası biçimi.",
		limitsExceeded:     "Yedekleme verileri desteklenen sınırları aşıyor.",
		invalidData:        "Yedekleme dosyası geçersiz veya desteklenmeyen veriler içeriyor.",
	},
	i18n.LangVi: {
		tooLarge:           "Tệp sao lưu vượt quá giới hạn dung lượng tối đa (128 MiB).",
		unsupportedVersion: "Phiên bản tệp sao lưu không được hỗ trợ.",
		invalidFormat:      "Định dạng tệp sao lưu không hợp lệ hoặc bị hỏng.",
		limitsExceeded:     "Dữ liệu sao lưu vượt quá giới hạn được hỗ trợ.",
		invalidData:        "Tệp sao lưu chứa dữ liệu không hợp lệ hoặc không được hỗ trợ.",
	},
}

func containsHanRune(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// backupImportErrorText localizes backup read/import validation errors cleanly
// across all supported UI languages instead of leaking raw Chinese validator text.
func backupImportErrorText(lang string, err error) string {
	if err == nil {
		return ""
	}
	resolved := i18n.ResolveLanguage(lang)
	if resolved == i18n.LangZhHans {
		return err.Error()
	}
	messages, ok := backupErrorMessagesByLanguage[resolved]
	if !ok {
		messages = backupErrorMessagesByLanguage[i18n.LangEn]
	}
	if errors.Is(err, store.ErrBackupTooLarge) {
		return messages.tooLarge
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "不支持的备份版本"):
		return messages.unsupportedVersion
	case strings.Contains(msg, "超过上限") || strings.Contains(msg, "超出上限") || strings.Contains(msg, "过长"):
		return messages.limitsExceeded
	case strings.Contains(msg, "UTF-8") || strings.Contains(msg, "JSON") || strings.Contains(msg, "格式无效") || strings.Contains(msg, "为空"):
		return messages.invalidFormat
	case strings.Contains(msg, "备份") || strings.Contains(msg, "频道") || strings.Contains(msg, "代理") || strings.Contains(msg, "请求头") || strings.Contains(msg, "不支持的恢复模式") || containsHanRune(msg):
		return messages.invalidData
	default:
		return msg
	}
}

func (a *app) discardStalePendingPlaybackProgress(currentEpoch uint64) {
	playerProgressMu.Lock()
	defer playerProgressMu.Unlock()
	if writer := playerProgressWriters[a]; writer != nil {
		for id, entry := range writer.pending {
			if entry.epoch != currentEpoch {
				delete(writer.pending, id)
			}
		}
	}
}

func (a *app) snapshotRestoredCheckpoints(st *store.Store) {
	if a == nil || st == nil {
		return
	}
	// Shutdown drains the cleanup registry before a paused restore can reach
	// this point, so publishing a snapshot afterwards would orphan it in the
	// package-level map forever. Register the cleanup before publishing, and
	// re-read the shutdown flag around the publish; taking the cleanups and
	// registering both run under shutdownCleanupMu, so either the registry sees
	// this cleanup or the flag makes us drop the snapshot ourselves.
	if a.isShuttingDown() {
		return
	}
	a.ensureAppShutdownCleanup()
	a.storeRestoreMu.RLock()
	rows, err := st.ListPlaybackProgress()
	a.storeRestoreMu.RUnlock()
	if err != nil {
		return
	}
	if a.isShuttingDown() {
		pendingRestoreCheckpoints.Delete(a)
		return
	}
	pendingRestoreCheckpoints.Store(a, rows)
	if a.isShuttingDown() {
		pendingRestoreCheckpoints.Delete(a)
	}
}

func (a *app) finalizeRestoredCheckpoints() {
	if a == nil {
		return
	}
	v, ok := pendingRestoreCheckpoints.LoadAndDelete(a)
	if !ok {
		return
	}
	wantRows, _ := v.([]model.PlaybackProgress)
	st := a.store
	a.storeRestoreMu.Lock()
	defer a.storeRestoreMu.Unlock()
	// Advance storeEpoch under the write lock so any async playback-progress drain
	// queued during the commit→reload gap is invalidated immediately.
	nextEpoch := a.storeEpoch.Add(1)
	a.discardStalePendingPlaybackProgress(nextEpoch)
	if st == nil {
		return
	}
	curRows, err := st.ListPlaybackProgress()
	if err != nil {
		return
	}
	wantByID := make(map[string]model.PlaybackProgress, len(wantRows))
	for _, r := range wantRows {
		wantByID[r.ID] = r
	}
	curByID := make(map[string]model.PlaybackProgress, len(curRows))
	for _, r := range curRows {
		curByID[r.ID] = r
		if _, keep := wantByID[r.ID]; !keep {
			_ = st.DeletePlaybackProgress(r.ID)
		}
	}
	for id, want := range wantByID {
		cur, exists := curByID[id]
		if !exists || cur.Kind != want.Kind || cur.PositionSec != want.PositionSec ||
			cur.DurationSec != want.DurationSec || !cur.UpdatedAt.Equal(want.UpdatedAt) {
			_ = st.SavePlaybackProgress(want)
		}
	}
}

func (a *app) importBackupFromPathAsync(st *store.Store, path string, mode store.BackupRestoreMode, lang string, sel store.BackupSelection) {
	// The restored state reloads the device-local WebDAV connection on the UI
	// thread. Commit a pending debounced edit here, before the worker starts, or
	// that reload can read the stale stored copy while the timer later writes
	// the newer one (the same race the synchronous import path already avoids).
	a.flushPendingWebDAVLocalPersist()
	go func() {
		accepted, summary, readErr, importErr := a.runTrackedBackupImportWithSelection(st, path, mode, sel)
		if !accepted {
			a.dispatchUI(changeSettings, func() { a.backupBusy = false })
			return
		}
		if readErr != nil {
			a.dispatchUI(changeSettings, func() {
				a.backupBusy = false
				a.setNotice(i18n.T(lang, "读取备份文件失败：")+backupImportErrorText(lang, readErr), true)
			})
			return
		}
		if importErr != nil {
			a.dispatchUI(changeSettings, func() {
				a.backupBusy = false
				a.setNotice(i18n.T(lang, "恢复备份失败：")+backupImportErrorText(lang, importErr), true)
			})
			return
		}
		a.dispatchUI(changeSettings, func() {
			defer a.resumeUIStatePersist(true)
			a.backupBusy = false
			a.applyRestoredBackupStateWithSelection(mode, sel, summary)
		})
	}()
}

// webdavConfigSnapshot copies the live WebDAV settings for a worker goroutine. Settings
// fields are UI-thread state, so the worker must receive a snapshot captured on the UI
// thread before it starts. The remote path is normalized here as well, matching what the
// Settings field displays and what the device-local store persists.
func (a *app) webdavConfigSnapshot() store.WebDAVConfig {
	remote := strings.TrimSpace(a.settings.webdavRemotePath)
	if normalized, err := store.NormalizeWebDAVRemotePath(remote); err == nil {
		remote = normalized
	}
	return store.WebDAVConfig{
		EndpointURL: strings.TrimSpace(a.settings.webdavEndpointURL),
		Username:    a.settings.webdavUsername,
		Password:    a.settings.webdavPassword,
		RemotePath:  remote,
	}
}

// webDAVErrorText maps the store's WebDAV sentinels to localized feedback. HTTP status
// failures keep their status and never fall through to the backup importer's category
// mapping, which used to relabel a 4xx/5xx as "backup file contains invalid data".
func webDAVErrorText(lang string, err error) string {
	if err == nil {
		return ""
	}
	tr := func(s string) string { return i18n.T(lang, s) }
	switch {
	case errors.Is(err, store.ErrWebDAVInvalidConfig):
		return tr("WebDAV 设置无效，请检查服务器地址、用户名和远程文件名")
	case errors.Is(err, store.ErrWebDAVUnauthorized):
		return tr("WebDAV 认证失败，请检查用户名和密码")
	case errors.Is(err, store.ErrWebDAVForbidden):
		return tr("WebDAV 服务器拒绝访问")
	case errors.Is(err, store.ErrWebDAVEndpointNotFound):
		return tr("WebDAV 服务器上不存在该文件夹")
	case errors.Is(err, store.ErrWebDAVNotFound):
		return tr("WebDAV 服务器上不存在该备份文件")
	case errors.Is(err, store.ErrWebDAVNotWebDAV):
		return tr("服务器不是有效的 WebDAV 服务")
	case errors.Is(err, store.ErrWebDAVUnsafeRedirect):
		return tr("WebDAV 服务器返回了不安全的跳转")
	case errors.Is(err, store.ErrWebDAVRequestFailed):
		var statusErr *store.WebDAVStatusError
		if errors.As(err, &statusErr) && statusErr.Status > 0 {
			return fmt.Sprintf(tr("服务器返回 HTTP %d"), statusErr.Status)
		}
		return tr("WebDAV 请求失败")
	case errors.Is(err, store.ErrWebDAVTooLarge), errors.Is(err, store.ErrBackupTooLarge):
		return tr("WebDAV 备份文件超过大小上限")
	case errors.Is(err, store.ErrWebDAVNetwork):
		return tr("无法连接 WebDAV 服务器，请检查服务器地址与网络连接")
	default:
		return tr("WebDAV 请求失败：") + backupImportErrorText(lang, err)
	}
}

// webDAVLocalExportError marks a failure to serialize the local backup (or flush the
// pending settings snapshot) before upload, so the Settings notice distinguishes it from
// a WebDAV transport failure.
type webDAVLocalExportError struct{ err error }

func (e *webDAVLocalExportError) Error() string { return e.err.Error() }
func (e *webDAVLocalExportError) Unwrap() error { return e.err }

func localWebDAVExportErrorText(lang string) string {
	return i18n.T(lang, "导出本地备份失败")
}

// enqueueNoticeNow queues one toast and wakes the toast hosts without a
// dispatcher hop. It is for completions that already run on the UI thread: the
// completion may be observed as soon as it returns, so its feedback must be in
// the queue by then instead of waiting for another pass of the UI FIFO.
func (a *app) enqueueNoticeNow(scope windowScope, typ, msg string) {
	if strings.TrimSpace(msg) == "" {
		return
	}
	msg = scrubNoticeCredentials(msg)
	toast := ui.Toast{ID: msg, Title: msg, Type: typ}
	if scope == winScopeAll || scope == winScopeNone {
		a.appendPendingToast(toast)
	} else {
		a.appendScopedNotice(scopedNotice{scope: scope, toast: toast})
	}
	a.publishUI(changeNotices)
}

// setNoticeNow is setNotice for a completion that already runs on the UI
// thread: the notice is queued before the completion returns.
func (a *app) setNoticeNow(msg string, isErr bool) {
	typ := "success"
	if isErr {
		typ = "error"
	}
	a.enqueueNoticeNow(winScopeAll, typ, msg)
}

// setInfoNoticeNowFor is setInfoNoticeFor for a completion that already runs on
// the UI thread: the scoped info notice is queued before the completion
// returns.
func (a *app) setInfoNoticeNowFor(scope windowScope, msg string) {
	a.enqueueNoticeNow(scope, "info", msg)
}

func (a *app) testWebDAVConnectionAsync() {
	lang := a.settings.language
	tr := func(s string) string { return i18n.T(lang, s) }
	if a.webdavTestBusy || a.backupBusy {
		return
	}
	a.flushWebDAVLocalPersist()
	cfg := a.webdavConfigSnapshot()
	client, err := a.effectiveHTTPClient()
	if err != nil {
		a.setNotice(tr("WebDAV 连接失败：")+tr("代理配置无效"), true)
		return
	}
	a.webdavTestBusy = true
	a.publishUI(changeSettings)
	ctx := a.settingsOperationsContext()
	go func() {
		err := store.TestWebDAVConnection(ctx, client, cfg)
		a.dispatchUI(changeSettings, func() {
			a.webdavTestBusy = false
			if err != nil {
				if errors.Is(err, context.Canceled) {
					// Settings closed while the probe was in flight.
					return
				}
				a.setNoticeNow(tr("WebDAV 连接失败：")+webDAVErrorText(lang, err), true)
				return
			}
			a.setNoticeNow(tr("WebDAV 连接成功"), false)
		})
	}()
}

func (a *app) uploadWebDAVBackupAsync() {
	lang := a.settings.language
	tr := func(s string) string { return i18n.T(lang, s) }
	if a.backupBusy || a.webdavTestBusy {
		return
	}
	st := a.store
	if st == nil {
		a.setNotice(tr("WebDAV 上传失败：")+tr("数据存储未初始化"), true)
		return
	}
	a.flushWebDAVLocalPersist()
	cfg := a.webdavConfigSnapshot()
	client, err := a.effectiveHTTPClient()
	if err != nil {
		a.setNotice(tr("WebDAV 上传失败：")+tr("代理配置无效"), true)
		return
	}
	a.backupBusy = true
	a.publishUI(changeSettings)
	ctx := a.settingsOperationsContext()
	go func() {
		accepted, uploadErr := a.runTrackedWebDAVUpload(ctx, st, client, cfg)
		if !accepted {
			a.dispatchUI(changeSettings, func() { a.backupBusy = false })
			return
		}
		a.dispatchUI(changeSettings, func() {
			a.backupBusy = false
			if uploadErr != nil {
				var localErr *webDAVLocalExportError
				if errors.As(uploadErr, &localErr) {
					a.setNoticeNow(tr("WebDAV 上传失败：")+localWebDAVExportErrorText(lang), true)
					return
				}
				if errors.Is(uploadErr, context.Canceled) {
					return
				}
				a.setNoticeNow(tr("WebDAV 上传失败：")+webDAVErrorText(lang, uploadErr), true)
				return
			}
			a.setNoticeNow(tr("已上传备份到 WebDAV 服务器"), false)
		})
	}()
}

func (a *app) pullWebDAVMergeAsync() {
	lang := a.settings.language
	tr := func(s string) string { return i18n.T(lang, s) }
	if a.backupBusy || a.webdavTestBusy {
		return
	}
	st := a.store
	if st == nil {
		a.setNotice(tr("WebDAV 拉取失败：")+tr("数据存储未初始化"), true)
		return
	}
	// Persist the connection the user just typed before the restore reloads device-local
	// state; otherwise a pull started within the debounce window would reload stale values.
	a.flushWebDAVLocalPersist()
	cfg := a.webdavConfigSnapshot()
	client, err := a.effectiveHTTPClient()
	if err != nil {
		a.setNotice(tr("WebDAV 拉取失败：")+tr("代理配置无效"), true)
		return
	}
	a.backupBusy = true
	a.publishUI(changeSettings)
	ctx := a.settingsOperationsContext()
	go func() {
		raw, downloadErr := store.DownloadWebDAVBackup(ctx, client, cfg)
		if downloadErr != nil {
			a.dispatchUI(changeSettings, func() {
				a.backupBusy = false
				if errors.Is(downloadErr, context.Canceled) {
					return
				}
				a.setNoticeNow(tr("WebDAV 拉取失败：")+webDAVErrorText(lang, downloadErr), true)
			})
			return
		}
		// Settings may have closed while the download ran: the import must not admit a
		// store write for a window the user already dismissed.
		if err := ctx.Err(); err != nil {
			a.dispatchUI(changeSettings, func() { a.backupBusy = false })
			return
		}
		accepted, summary, importErr := a.runTrackedBackupImportBytes(ctx, st, raw, store.BackupRestoreMerge)
		if !accepted {
			a.dispatchUI(changeSettings, func() { a.backupBusy = false })
			return
		}
		if importErr != nil {
			a.dispatchUI(changeSettings, func() {
				a.backupBusy = false
				if errors.Is(importErr, context.Canceled) {
					return
				}
				a.setNoticeNow(tr("恢复备份失败：")+backupImportErrorText(lang, importErr), true)
			})
			return
		}
		a.dispatchUI(changeAll, func() {
			defer a.resumeUIStatePersist(true)
			a.backupBusy = false
			a.applyRestoredBackupState(store.BackupRestoreMerge, summary)
		})
	}()
}

// runTrackedWebDAVUpload exports under the tracked store-write window so shutdown cannot
// close the store mid-export, and flushes pending UI state first so the uploaded snapshot
// contains the settings the user just typed. Local persistence/export failures are wrapped
// in webDAVLocalExportError so the caller does not report them as WebDAV transport errors.
func (a *app) runTrackedWebDAVUpload(ctx context.Context, st *store.Store, client *http.Client, cfg store.WebDAVConfig) (accepted bool, err error) {
	if !a.beginStoreWrite() {
		return false, nil
	}
	defer a.endStoreWrite()
	if a.testBeforeStoreWrite != nil {
		a.testBeforeStoreWrite()
	}
	if err := a.flushUIStatePersist(false); err != nil {
		return true, &webDAVLocalExportError{err: err}
	}
	data, err := st.ExportBackup()
	if err != nil {
		return true, &webDAVLocalExportError{err: err}
	}
	return true, store.UploadWebDAVBackup(ctx, client, cfg, data)
}

func (a *app) runTrackedBackupExportWithSelection(st *store.Store, outPath string, sel store.BackupSelection) (accepted bool, writeErr error) {
	if !a.beginStoreWrite() {
		return false, nil
	}
	defer a.endStoreWrite()
	if a.testBeforeStoreWrite != nil {
		a.testBeforeStoreWrite()
	}
	if err := a.flushUIStatePersist(false); err != nil {
		return true, err
	}
	data, expErr := st.ExportBackupSelected(sel)
	if expErr != nil {
		return true, expErr
	}
	return true, writeFileAtomic(outPath, data, 0o600)
}

func (a *app) restoreBackup(st *store.Store, raw []byte, mode store.BackupRestoreMode) (store.BackupRestoreSummary, error) {
	return a.restoreBackupWithSelection(st, raw, mode, store.AllBackupSections())
}

func (a *app) restoreBackupWithSelection(st *store.Store, raw []byte, mode store.BackupRestoreMode, sel store.BackupSelection) (store.BackupRestoreSummary, error) {
	a.storeRestoreMu.Lock()
	defer a.storeRestoreMu.Unlock()
	summary, err := st.ImportBackupSelected(raw, mode, sel)
	if err == nil {
		nextEpoch := a.storeEpoch.Add(1)
		a.discardStalePendingPlaybackProgress(nextEpoch)
	}
	return summary, err
}

func (a *app) runTrackedBackupImportWithSelection(st *store.Store, inPath string, mode store.BackupRestoreMode, sel store.BackupSelection) (accepted bool, summary store.BackupRestoreSummary, readErr error, importErr error) {
	if !a.beginStoreWrite() {
		return false, store.BackupRestoreSummary{}, nil, nil
	}
	defer a.endStoreWrite()
	if a.testBeforeStoreWrite != nil {
		a.testBeforeStoreWrite()
	}
	// Hold the UI persistence guard inside the tracked store-write window so shutdown's
	// waitStoreWrites(0) resolves the import outcome before flushSidebarWidthPersist(true).
	a.suspendUIStatePersist()
	raw, rErr := readBackupFile(inPath)
	if rErr != nil {
		a.resumeUIStatePersist(false)
		return true, store.BackupRestoreSummary{}, rErr, nil
	}
	sum, iErr := a.commitTrackedBackupImportWithSelection(st, raw, mode, sel)
	return true, sum, nil, iErr
}

// runTrackedBackupImportBytes is the WebDAV counterpart of runTrackedBackupImport: the
// payload is already in memory, so the same tracked store-write window, restore-pending
// guard and persistence suspension apply without a temp file. ctx is checked after the
// store-write admission so a Settings window closed during the download cannot commit a
// restore the user no longer sees.
func (a *app) runTrackedBackupImportBytes(ctx context.Context, st *store.Store, raw []byte, mode store.BackupRestoreMode) (accepted bool, summary store.BackupRestoreSummary, importErr error) {
	if !a.beginStoreWrite() {
		return false, store.BackupRestoreSummary{}, nil
	}
	defer a.endStoreWrite()
	if a.testBeforeStoreWrite != nil {
		a.testBeforeStoreWrite()
	}
	a.suspendUIStatePersist()
	if err := ctx.Err(); err != nil {
		a.resumeUIStatePersist(false)
		return true, store.BackupRestoreSummary{}, err
	}
	sum, iErr := a.commitTrackedBackupImportWithSelection(st, raw, mode, store.AllBackupSections())
	return true, sum, iErr
}

// commitTrackedBackupImportWithSelection performs the validated restore and the commit→reload gap
// bookkeeping shared by local-file and WebDAV imports. The caller must hold one
// beginStoreWrite admission and have called suspendUIStatePersist. On failure the
// persistence guard is released here; on success the caller owns resumeUIStatePersist(true).
func (a *app) commitTrackedBackupImportWithSelection(st *store.Store, raw []byte, mode store.BackupRestoreMode, sel store.BackupSelection) (store.BackupRestoreSummary, error) {
	// The import runs on a worker goroutine, so the UI thread keeps running
	// with the pre-restore in-memory maps until applyRestoredBackupState. Mark
	// the gap before the commit so a UI-thread audio-track write or refresh
	// admission cannot copy the old snapshot over the restored rows. Setting it
	// before restoreBackup takes storeRestoreMu is what pairs with the
	// under-lock rechecks in persistChannelPreferenceMap/readConfigForEpoch:
	// pending.Store happens-before the write lock, the lock covers the commit
	// and the epoch bump, and any reader admitted after the unlock therefore
	// observes pending==true; a reader admitted before the lock finishes before
	// the import, so the restored rows overwrite it. The flag stays set until
	// the UI-thread reload clears it.
	a.storeRestorePending.Store(true)
	sum, iErr := a.restoreBackupWithSelection(st, raw, mode, sel)
	if iErr != nil {
		a.storeRestorePending.Store(false)
		a.resumeUIStatePersist(false)
		return sum, iErr
	}
	if sel.PlaybackProgress {
		a.snapshotRestoredCheckpoints(st)
	}
	// The backup is now committed: drop any stale pre-restore drag snapshot immediately
	// while keeping uiPersistSuspend active until the caller finishes applyRestoredBackupState
	// and calls resumeUIStatePersist(true).
	a.cancelSidebarWidthPersist()
	return sum, nil
}

func readBackupFile(path string) ([]byte, error) {
	file, err := openBackupFileForRead(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		// A directory, FIFO or device can open successfully and then block the
		// restore's read (FIFO with no writer) or fail halfway; a backup is a
		// regular file.
		return nil, errors.New("备份文件必须是普通文件")
	}
	if info.Size() > store.MaxBackupBytes {
		return nil, store.ErrBackupTooLarge
	}
	raw, err := io.ReadAll(io.LimitReader(file, store.MaxBackupBytes+1))
	if len(raw) > store.MaxBackupBytes {
		return nil, store.ErrBackupTooLarge
	}
	return raw, err
}

func settingsTitleForID(id string) string {
	for _, item := range aptvSettingsNav {
		if item.id == id {
			return item.title
		}
	}
	return "通用"
}

func formatByteSize(b int64) string {
	switch {
	case b >= 1024*1024:
		return fmt.Sprintf("%.2f MB", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.1f KB", float64(b)/1024)
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// playerEngineSettingHint explains what the selected 首选播放器 mode actually runs on the
// current OS. It is display copy only: the persisted value keeps its APTV Ch. 7.1 spelling,
// and macOS users can tell the built-in KSPlayer (FFmpeg/VideoToolbox) apart from the system
// AVPlayer, while Linux/Windows users learn that libmpv is the only engine there.
func playerEngineSettingHint(defaultPlayer, goos string) string {
	switch goos {
	case "darwin":
		switch defaultPlayer {
		case "自动 1":
			return "优先使用 KSPlayer（内置 FFmpeg 硬解），失败时自动回退系统 AVPlayer"
		case "自动 2":
			return "优先使用系统 AVPlayer（支持原生隔空播放），失败时自动回退 KSPlayer"
		case "增强播放器":
			return "固定使用 KSPlayer（内置 FFmpeg + VideoToolbox 硬解，兼容 FLV/HEVC/RTSP/MKV）"
		case "系统播放器":
			return "固定使用系统 AVPlayer（原生低功耗播放与隔空播放）"
		}
	case "linux", "windows":
		return "Linux / Windows 统一使用内置 libmpv 引擎（未安装时自动回退兼容中继）"
	}
	return ""
}

// lobeSelectTranslated renders a select over persisted enum values: the option
// labels are translated, while the original value is what gets written back, so
// saved settings and the switch cases that read them keep working in every UI
// language.
func lobeSelectTranslated(st *settingsState, selected *ui.Signal[string], values []string, width float32, disabled func() bool, onChange func(string)) {
	lobeSelectOptions(selected, func() []field.SelectOption {
		opts := make([]field.SelectOption, len(values))
		for i, v := range values {
			opts[i] = field.SelectOption{Value: v, Label: st.trs(v)}
		}
		return opts
	}, width, disabled, onChange)
}
func (a *app) renderAPTVSettingsGeneral(st *settingsState) {
	tr := st.tr
	resetW := a.resetWidth()

	lobeSettingsGroup(tr("外观"), func() {
		lobeSettingsRow(tr("界面样式"), tr("切换浅色、深色或跟随系统外观"), false, func() {
			// Options are persisted enum values: their display text must stay identical.
			lobeSelectTranslated(st, st.appearance, []string{"跟随系统", "浅色", "深色"}, 156, staticBool(false), func(v string) {
				a.settingsCommit(st, func() { a.settings.appearance = v })
				a.applyNativeAppearance()
			})
		})
		lobeSettingsLinkRow("set-open-tabbar", tr("标签栏"), tr("默认启动页、最近播放与侧边栏可见项"), func() string {
			st.w.settings.values.Get()
			return st.trs(a.settings.defaultTab)
		}, true, func() {
			st.openSubSheet("tabbar")
		})
	})

	// Startup auto-play (APTV Ch. 13.1): open the last used channel right after launch.
	lobeSettingsGroup(tr("启动"), func() {
		lobeSettingsSwitchRow("set-play-on-launch", tr("启动时自动播放"), tr("启动应用后自动播放上次的频道"), st.playOnLaunch, false, func(v bool) {
			a.settingsCommit(st, func() {
				a.settings.playOnLaunch = v
				if v && a.settings.launchPlaySource == "" {
					a.settings.launchPlaySource = "recently"
				}
			})
		})
		ui.Show(func() bool { return st.playOnLaunch.Get() }, func() {
			lobeSettingsRow(tr("启动播放来源"), tr("选择启动自动播放时的频道来源"), true, func() {
				// Bound to the projected setting (not a fresh local signal) so Reset All
				// and a backup restore move the picker with the model.
				lobeSelectOptions(st.launchSource, func() []field.SelectOption {
					return []field.SelectOption{
						{Value: "recently", Label: st.trs("最近播放")},
						{Value: "config", Label: st.trs("当前配置")},
						{Value: "favorite", Label: st.trs("收藏")},
					}
				}, 156, staticBool(false), func(v string) {
					a.settingsCommit(st, func() { a.settings.launchPlaySource = v })
				})
			})
		})
		switch runtime.GOOS {
		case "darwin", "linux", "windows":
			lobeSettingsSwitchRow("set-open-at-login", tr("开机自启动"), tr("登录系统时自动启动 饼干TV"), st.openAtLogin, true, func(v bool) {
				if err := appSetOpenAtLogin(v); err != nil {
					st.openAtLogin.Set(appOpenAtLogin())
					a.setNoticeFor(winScopeSettings, st.trs("保存设置失败：")+st.trs("系统操作失败"), true)
				} else {
					st.openAtLogin.Set(v)
				}
			})
		}
	})

	lobeSettingsGroup(tr("系统托盘"), func() {
		lobeSettingsSwitchRow("set-show-tray-icon", tr("显示系统托盘图标"), tr("在系统菜单栏或通知区域显示托盘图标"), st.showTrayIcon, false, func(v bool) {
			a.settingsCommit(st, func() { a.settings.showTrayIcon = v })
		})
		lobeSettingsSwitchRowDisabled("set-minimize-to-tray", tr("关闭窗口时最小化到托盘"), tr("关闭主窗口时隐藏到系统托盘，不退出应用"), st.minimizeToTray, true, func() bool {
			return !st.showTrayIcon.Get() || !a.isSettingsTrayLive()
		}, func(v bool) {
			a.settingsCommit(st, func() { a.settings.minimizeToTray = v })
		})
	})

	lobeSettingsGroup(tr("侧边栏"), func() {
		lobeSettingsSwitchRow("settings-collapse", tr("收起左侧菜单"), func() string { return a.toggleShortcutHint() }, st.collapsed, false, func(v bool) {
			a.setCollapsed(v)
			st.project()
			a.publishUI(changeNavigation | changeSettings)
		})
		lobeSettingsRow(tr("侧边栏宽度"), tr("调整主窗口左侧导航栏的宽度（像素）"), true, func() {
			lobeNumberInput(st.sidebarWidth, float64(minSidebarWidth), float64(maxSidebarWidth), 2, staticBool(false), func(v float64) {
				a.settingsCommit(st, func() {
					a.sidebarWidth = clampSidebarWidth(float32(v))
				})
			})
			action.Button(tr("恢复默认"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(func() bool {
				return float32(st.sidebarWidth.Get()) == resetW
			}).OnClick(func() {
				a.settingsCommit(st, func() { a.sidebarWidth = resetW })
			})
		})
	})

	lobeSettingsGroup(tr("数据备份与恢复"), func() {
		lobeSettingsRow(tr("导出备份"), tr("备份配置源、收藏、命名代理与偏好设置"), false, func() {
			action.Button(tr("导出备份 (.json)"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(func() bool {
				return a.store == nil || st.w.settings.backupBusy.Get()
			}).OnClick(func() {
				a.openBackupExportScope()
			})
		})
		// Allow the two restore buttons to wrap onto a second line on narrow windows or
		// verbose non-CJK locales so neither button clips off the right edge.
		layout.Divider(layout.DividerProps{})
		ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Padding(11, 14), s.Align(s.Center), s.Gap(10)).Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(180), s.Gap(2)).Children(func() {
				ui.Text(tr("恢复备份")).Style(s.FontSize(13.5), s.FontWeight(s.Medium), lobeBodyColor(), s.SingleLine(true))
				ui.Text(tr("合并保留现有条目；覆盖将清空现有数据后还原")).Style(s.FontSize(11.5), lobeDescriptionColor())
			})
			ui.Row().Style(s.Align(s.Center), s.Gap(8), s.Wrap(true), s.NoShrink(true)).Children(func() {
				action.Button(tr("导入备份 (合并)"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Disabled(func() bool {
					return a.store == nil || st.w.settings.backupBusy.Get()
				}).OnClick(func() {
					a.pickBackupForRestoreAsync(store.BackupRestoreMerge)
				})
				action.Button(tr("导入备份 (覆盖)"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Style(lobeErrorColor()).Disabled(func() bool {
					return a.store == nil || st.w.settings.backupBusy.Get()
				}).OnClick(func() {
					a.pickBackupForRestoreAsync(store.BackupRestoreReplace)
				})
			})
		})
	})

	a.renderAPTVSettingsWebDAV(st)
}

// renderAPTVSettingsWebDAV draws the APTV-style WebDAV cloud-sync card beside the local
// backup card. Every action runs off the UI thread; upload/download share backupBusy with
// local backup so the store is exported/imported by one operation at a time.
func (a *app) renderAPTVSettingsWebDAV(st *settingsState) {
	tr := st.tr
	lang := st.w.appearance.resolvedLang.Peek()
	busy := func() bool {
		return st.w.settings.backupBusy.Get() || st.w.settings.webdavTestBusy.Get()
	}
	lobeSettingsGroup(tr("WebDAV 云同步"), func() {
		ui.Column().Style(s.Width(s.Fill), s.Padding(11, 14), s.Gap(10)).Children(func() {
			ui.Text(tr("通过 WebDAV 服务器在多台设备间同步配置、收藏与偏好设置")).
				Style(s.FontSize(12), lobeDescriptionColor())
			endpoint := st.trs("服务器地址")
			ui.Field(endpoint, func() {
				in := lobeInput(st.webdavEndpoint, staticStr(i18n.IsolateDisplayLTR(lang, "https://example.com/dav/")), busy, staticBool(false))
				in.Label(endpoint)
				in.OnChange(func() {
					a.settingsCommit(st, func() {
						a.settings.webdavEndpointURL = st.webdavEndpoint.Peek()
					})
				})
				in.Style(s.Width(s.Fill))
			}).Style(s.Width(s.Fill))
			username := st.trs("用户名")
			ui.Field(username, func() {
				in := lobeInput(st.webdavUser, staticStr(""), busy, staticBool(false))
				in.Label(username)
				in.OnChange(func() {
					a.settingsCommit(st, func() {
						a.settings.webdavUsername = st.webdavUser.Peek()
					})
				})
				in.Style(s.Width(s.Fill))
			}).Style(s.Width(s.Fill))
			password := st.trs("密码")
			ui.Field(password, func() {
				in := lobePasswordInput(st.webdavPass, staticStr(""), busy, staticBool(false))
				in.Label(password)
				in.OnChange(func() {
					a.settingsCommit(st, func() {
						a.settings.webdavPassword = st.webdavPass.Peek()
					})
				})
				in.Style(s.Width(s.Fill))
			}).Style(s.Width(s.Fill))
			remote := st.trs("远程文件名")
			ui.Field(remote, func() {
				in := lobeInput(st.webdavRemote, staticStr(i18n.IsolateDisplayLTR(lang, store.DefaultWebDAVRemotePath)), busy, staticBool(false))
				in.Label(remote)
				in.OnChange(func() {
					a.settingsCommit(st, func() {
						// The live draft keeps the user's typed slash; the device-local
						// snapshot normalizes it when it is written.
						a.settings.webdavRemotePath = st.webdavRemote.Peek()
					})
				})
				in.Style(s.Width(s.Fill))
			}).Style(s.Width(s.Fill))
			ui.Text(tr("留空使用 binggantv-backup.json")).Style(s.FontSize(12), lobeDescriptionColor())
		})
		layout.Divider(layout.DividerProps{})
		ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Padding(11, 14), s.Align(s.Center), s.Gap(10)).Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(180), s.Gap(2)).Children(func() {
				ui.Text(tr("云同步操作")).Style(s.FontSize(13.5), s.FontWeight(s.Medium), lobeBodyColor(), s.SingleLine(true))
				ui.Text(tr("先测试连接，再上传备份或拉取合并")).Style(s.FontSize(11.5), lobeDescriptionColor())
			})
			ui.Row().Style(s.Align(s.Center), s.Gap(8), s.Wrap(true), s.NoShrink(true)).Children(func() {
				action.Button(tr("测试连接"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Disabled(busy).OnClick(func() {
					a.testWebDAVConnectionAsync()
				})
				action.Button(tr("上传备份"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Disabled(func() bool { return a.store == nil || busy() }).OnClick(func() {
					a.uploadWebDAVBackupAsync()
				})
				action.Button(tr("拉取并合并"), action.ButtonProps{
					Variant: action.Primary,
					Size:    theme.Small,
				}).Disabled(func() bool { return a.store == nil || busy() }).OnClick(func() {
					a.pullWebDAVMergeAsync()
				})
			})
		})
	})
}
func languageDisplayName(code i18n.Lang) string {
	switch code {
	case i18n.LangZhHans:
		return "简体中文 · Simplified Chinese"
	case i18n.LangZhHant:
		return "繁體中文 · Traditional Chinese"
	case i18n.LangZhHK:
		return "繁體中文（香港） · Traditional Chinese (HK)"
	case i18n.LangEn:
		return "English"
	case i18n.LangJa:
		return "日本語 · Japanese"
	case i18n.LangDe:
		return "Deutsch · German"
	case i18n.LangEs:
		return "Español · Spanish"
	case i18n.LangPt:
		return "Português · Portuguese"
	case i18n.LangRu:
		return "Русский · Russian"
	case i18n.LangAr:
		return "العربية · Arabic"
	case i18n.LangTh:
		return "ไทย · Thai"
	case i18n.LangTr:
		return "Türkçe · Turkish"
	case i18n.LangVi:
		return "Tiếng Việt · Vietnamese"
	default:
		return string(code)
	}
}

var settingsLanguageOptions = append([]i18n.LanguageOption{i18n.FollowSystemOption()}, i18n.SupportedLanguages()...)

// settingsLanguageKey remakes the language rows when the projected setting or
// the resolved language moves. Switching 跟随系统 to the OS's own language
// resolves to the same tag, so the stored setting is part of the key too.
type settingsLanguageKey struct {
	Setting  string
	Resolved i18n.Lang
}

func (a *app) renderAPTVSettingsLanguage(st *settingsState) {
	lobeSettingsGroup(st.tr("界面语言"), func() {
		ui.DynamicOn(func() settingsLanguageKey {
			return settingsLanguageKey{
				Setting:  st.language.Get(),
				Resolved: st.w.appearance.resolvedLang.Get(),
			}
		}, func(key settingsLanguageKey) {
			// Translate from the key's own resolved language, not a Peek of the
			// window signal: the apply and the appearance projection can land in
			// either order within one flush.
			tr := func(zhHans string) string { return i18n.TForLang(key.Resolved, zhHans) }
			isFollowSystem := key.Setting == "" || key.Setting == i18n.FollowSystem
			for i, l := range settingsLanguageOptions {
				if i > 0 {
					layout.Divider(layout.DividerProps{})
				}
				var selected bool
				if l.SettingValue == i18n.FollowSystem {
					selected = isFollowSystem
				} else if !isFollowSystem {
					selected = key.Setting == l.SettingValue || l.Code == key.Resolved
				}
				// The stored follow-system value stays "跟随系统" in every language;
				// only its display label follows the current UI language (P0-5).
				label := l.SettingValue
				sub := l.EnglishName
				if l.SettingValue == i18n.FollowSystem {
					label = tr(i18n.FollowSystem)
					systemLang := key.Resolved
					if !isFollowSystem {
						systemLang = i18n.ResolveLanguage(i18n.FollowSystem)
					}
					sub = languageDisplayName(systemLang)
				}
				option := l
				btn := ui.ButtonBase()
				btn.Style(
					s.Width(s.Fill),
					s.Padding(11, 14),
					s.Align(s.Center),
					s.Justify(s.Start),
					s.Gap(10),
					s.Cursor(s.CursorPointer),
					s.Hover(s.Background(s.Palette.SurfaceHover)),
				)
				if selected {
					btn.Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillSecondary) }))
				}
				btn.Label(label)
				btn.Children(func() {
					ui.Column().Style(s.Grow(1), s.Gap(1), s.Align(s.Start)).Children(func() {
						ui.Text(label).Style(s.FontSize(13.5), s.FontWeight(s.Medium), lobeBodyColor())
						ui.Text(sub).Style(s.FontSize(11.5), lobeDescriptionColor())
					})
					if selected {
						ui.Icon(lucide.Check()).Style(s.FontSize(15), theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.TextColor(tk.Primary)
						}))
					}
				})
				btn.OnClick(func() {
					a.settingsCommit(st, func() { a.settings.language = option.SettingValue })
				})
			}
		})
	})
}
func (a *app) renderAPTVSettingsCache(st *settingsState) {
	tr := st.tr
	// The key carries the actual stats: every ops tick re-reads them (they are
	// memoized for settingsProbeTTL), but the group only rebuilds when a number
	// really moved, so unrelated ticks never steal focus from these rows.
	ui.DynamicOn(func() settingsCacheStatsKey {
		_ = st.w.settings.opsRev.Get()
		now := time.Now()
		probes := st.probes
		thumbFiles, thumbBytes, epgFiles, epgBytes := probes.cacheStats(now, a.previewMgr, a.epgMgr)
		logoFiles, logoBytes := probes.logoCacheStats(now)
		var entries strings.Builder
		if a.epgMgr != nil {
			list := probes.epgCacheEntries(now, a.epgMgr)
			for i := 0; i < list.Len(); i++ {
				ent := list.At(i)
				entries.WriteString(ent.Key)
				fmt.Fprintf(&entries, "\x00%d\x00%s\x00", ent.Size, ent.UpdatedAt.Format(time.RFC3339Nano))
			}
		}
		return settingsCacheStatsKey{
			ThumbFiles: thumbFiles, ThumbBytes: thumbBytes,
			EPGFiles: epgFiles, EPGBytes: epgBytes,
			LogoFiles: logoFiles, LogoBytes: logoBytes,
			Entries: entries.String(),
		}
	}, func(key settingsCacheStatsKey) {
		now := time.Now()
		probes := st.probes
		thumbFiles, thumbBytes, epgFiles, epgBytes := key.ThumbFiles, key.ThumbBytes, key.EPGFiles, key.EPGBytes
		logoFiles, logoBytes := key.LogoFiles, key.LogoBytes
		totalCacheBytes := thumbBytes + logoBytes + epgBytes

		// Separate Preview Cache & Icon Cache cards matching real APTV (13-cache.png).
		lobeSettingsGroup(tr("缓存管理"), func() {
			lobeSettingsRow(tr("缓存总计"), tr("预览图、台标与 EPG 磁盘占用合计"), false, func() {
				lobeTag(formatByteSize(totalCacheBytes), display.TagInfo, display.TagFilled)
			})
			lobeSettingsRow(tr("预览图缓存"), func() string { return fmt.Sprintf(st.trs("%d 张 · %s"), thumbFiles, formatByteSize(thumbBytes)) }, true, func() {
				action.Button(tr("清除预览图缓存"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Disabled(func() bool { return st.previewClearing.Get() }).OnClick(func() {
					a.previewCacheClearing = true
					st.previewClearing.Set(true)
					manager := a.previewMgr
					failed, cleared := st.trs("清除预览图缓存失败："), st.trs("已清除预览图与测速缓存")
					clearCache := func() {
						var err error
						if manager != nil {
							err = manager.ClearCache()
						}
						a.dispatchUI(changeCatalog|changeCatalogCards|changeSettings, func() {
							a.previewCacheClearing = false
							a.clearThumbBitmaps()
							probes.invalidatePreviewStats()
							if err != nil {
								a.setNotice(failed+err.Error(), true)
							} else {
								a.setNotice(cleared, false)
							}
						})
					}
					if a.hasDispatcher() {
						go clearCache()
					} else {
						clearCache()
					}
				})
			})
			logoCacheDesc := func() string {
				if logoFiles > 0 || logoBytes > 0 {
					return fmt.Sprintf(st.trs("%d 张 · %s"), logoFiles, formatByteSize(logoBytes))
				}
				return st.trs("清除远程台标与内存图标缓存")
			}
			lobeSettingsRow(tr("台标缓存"), logoCacheDesc, true, func() {
				action.Button(tr("清除台标缓存"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Disabled(func() bool { return st.logoClearing.Get() }).OnClick(func() {
					a.clearLogoCacheAsync(probes)
					st.logoClearing.Set(true)
				})
			})
		})

		// Per-source EPG Cache listing with individual delete + Clear All (APTV 13-cache.png).
		lobeSettingsGroup(tr("EPG 缓存"), func() {
			lobeSettingsRow(tr("全部 EPG 缓存"), func() string {
				return fmt.Sprintf(st.trs("%d 份 · %s"), epgFiles, formatByteSize(epgBytes))
			}, false, func() {
				action.Button(tr("清除 EPG 缓存"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Disabled(func() bool { return st.epgClearing.Get() }).OnClick(func() {
					a.clearEPGCacheAsync(probes)
					st.epgClearing.Set(true)
				})
			})
			if a.epgMgr != nil {
				// Served from the probe cache: the directory is re-listed at most once per
				// settingsProbeTTL, and right after a delete or clear invalidates it.
				entries := probes.epgCacheEntries(now, a.epgMgr)
				for i := 0; i < entries.Len(); i++ {
					ent := entries.At(i)
					layout.Divider(layout.DividerProps{})
					sub := formatByteSize(ent.Size)
					if !ent.UpdatedAt.IsZero() {
						sub += " · " + ent.UpdatedAt.Format("01-02 15:04")
					}
					entryKey := ent.Key
					ui.Row().Key("epg-cache-row-"+entryKey).Style(s.Width(s.Fill), s.Padding(9, 14), s.Align(s.Center), s.Gap(10)).Children(func() {
						ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
							ui.Text(epg.RedactURL(ent.SourceURL)).Style(s.FontSize(12.5), lobeBodyColor(), s.SingleLine(true))
							ui.Text(sub).Style(s.FontSize(11), lobeDescriptionColor(), s.SingleLine(true))
						})
						action.Button(tr("删除"), action.ButtonProps{
							Variant: action.Text,
							Size:    theme.Small,
						}).Style(lobeErrorColor()).Disabled(func() bool { return st.epgClearing.Get() }).OnClick(func() {
							a.deleteEPGCacheEntryAsync(probes, entryKey)
							st.epgClearing.Set(true)
						})
					})
				}
			}
		})
	})
}
func (a *app) logoCacheClearing() bool {
	return a.settingsJobRunning("logoCacheClear")
}

// epgCacheClearing reports whether an EPG cache clear or single-entry delete is still
// running off the UI thread, so both buttons stay disabled until it lands.
func (a *app) epgCacheClearing() bool {
	return a.settingsJobRunning("epgCacheClear")
}

// clearLogoCacheAsync drops UI bitmaps immediately and clears the disk cache
// and re-indexes logo directories off the click frame.
func (a *app) clearLogoCacheAsync(probes *settingsProbeCache) {
	if a == nil {
		return
	}
	resolver := a.logoResolver
	a.clearLogoCache(probes, func() {
		netimage.Clear()
		if resolver != nil {
			resolver.Reload()
		}
	})
}

func (a *app) clearLogoCache(probes *settingsProbeCache, clearDisk func()) {
	if a.logoCacheClearing() {
		return
	}
	done := func() {
		probes.invalidateLogoStats()
		a.setNotice(i18n.T(a.settings.language, "已清除台标缓存"), false)
		a.publishUI(changeAll)
	}
	if !a.hasDispatcher() {
		a.clearLogoUIBitmaps()
		clearDisk()
		done()
		return
	}
	job := a.beginSettingsJob("logoCacheClear")
	if job == nil {
		return
	}
	a.clearLogoUIBitmaps()
	a.publishUI(changeCatalog | changePlayerChrome | changePlayerTransport | changeSplitTiles)
	go func() {
		clearDisk()
		job.complete(changeAll, done)
	}()
}

func (a *app) clearLogoUIBitmaps() {
	clear(a.logoBitmaps)
	extra := a.pagesExtra()
	extra.logoLRU.reset()
	extra.resetLogoDecodes()
	a.remoteLogoMu.Lock()
	a.remoteLogoEpoch++
	clear(a.remoteLogoBitmaps)
	clear(a.remoteLogoLastUsed)
	a.remoteLogoAccessSeq = 0
	clear(a.remoteLogoInFlight)
	clear(a.remoteLogoFailCount)
	clear(a.remoteLogoRetryAfter)
	a.remoteLogoMu.Unlock()
	clearLogoAdaptedBitmaps()
}

// clearEPGCacheAsync empties the EPG memory+disk cache off the UI thread (BUG-038).
// ClearCache unlinks every guide and its sidecars under the manager's disk lock, which
// stalled the click frame on a populated cache directory. The dispatch back refreshes
// the per-source listing, reloads the live programme guide and posts the notice.
func (a *app) clearEPGCacheAsync(probes *settingsProbeCache) {
	if a == nil || a.epgCacheClearing() {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	failed := tr("清除 EPG 缓存失败：")
	cleared := tr("已清除 EPG 节目单内存与磁盘缓存")
	if !a.hasDispatcher() {
		if a.epgMgr != nil {
			if err := a.epgMgr.ClearCache(); err != nil {
				a.setNotice(failed+err.Error(), true)
			} else {
				a.reloadLiveSettingsEPG()
				a.setNotice(cleared, false)
			}
		}
		probes.invalidateEPGStats()
		a.publishUI(changePlayerGuide | changeCatalog | changeSettings)
		return
	}
	mgr := a.epgMgr
	job := a.beginSettingsJob("epgCacheClear")
	if job == nil {
		return
	}
	go func() {
		var err error
		if mgr != nil {
			err = mgr.ClearCache()
		}
		job.complete(changeSettings|changePlayerGuide|changeCatalog, func() {
			// Re-list the directory and rebuild the live guide only after the disk half
			// landed, so the rows never show entries that are already gone.
			probes.invalidateEPGStats()
			if err != nil {
				a.setNotice(failed+err.Error(), true)
			} else if mgr != nil {
				a.reloadLiveSettingsEPG()
				a.setNotice(cleared, false)
			}
		})
	}()
}

// deleteEPGCacheEntryAsync removes one cached guide off the UI thread (BUG-038).
func (a *app) deleteEPGCacheEntryAsync(probes *settingsProbeCache, key string) {
	if a == nil || a.epgCacheClearing() {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	failed := tr("删除 EPG 缓存失败：")
	deleted := tr("已删除该 EPG 缓存")
	mgr := a.epgMgr
	if !a.hasDispatcher() {
		if mgr != nil {
			if err := mgr.DeleteCacheEntry(key); err != nil {
				a.setNotice(failed+err.Error(), true)
			} else {
				a.reloadLiveSettingsEPG()
				a.setNotice(deleted, false)
			}
		}
		probes.invalidateEPGStats()
		a.publishUI(changePlayerGuide | changeCatalog | changeSettings)
		return
	}
	job := a.beginSettingsJob("epgCacheClear")
	if job == nil {
		return
	}
	go func() {
		var err error
		if mgr != nil {
			err = mgr.DeleteCacheEntry(key)
		}
		job.complete(changeSettings|changePlayerGuide|changeCatalog, func() {
			probes.invalidateEPGStats()
			if err != nil {
				a.setNotice(failed+err.Error(), true)
			} else if mgr != nil {
				a.reloadLiveSettingsEPG()
				a.setNotice(deleted, false)
			}
			a.publishUI(changePlayerGuide | changeCatalog | changeSettings)
		})
	}()
}

// settingsEnhanceBackendRelay is the EnhanceCapabilityInput.BackendKind token
// for the FFmpeg relay + ui/video pipeline (matches internal/player).
const settingsEnhanceBackendRelay = "relay"

// settingsEnhanceCapabilityInput describes the playback pipeline the persisted
// player preference will start on goos, enriched with the live session's
// telemetry when one is running. Both filters are evaluated as enabled: the
// 设备支持 tags describe what the device can run, not the current toggle.
func (a *app) settingsEnhanceCapabilityInput(goos string) player.EnhanceCapabilityInput {
	in := player.EnhanceCapabilityInput{Enabled: true}
	if a.hasNativePlayer() {
		in.BackendKind = a.player.nativeSurf.BackendKind()
		snap := a.player.nativeSnap
		in.ActiveEngine = snap.ActiveEngine
		in.HardwareDecode = snap.HardwareDecode
		in.Width, in.Height, in.FPS = snap.Width, snap.Height, snap.FPS
		a.fillSettingsEnhanceStreamFacts(&in)
		return in
	}
	if a.player.video != nil || a.player.relaySess != nil {
		in.BackendKind = settingsEnhanceBackendRelay
		a.fillSettingsEnhanceStreamFacts(&in)
		return in
	}
	// No session yet: describe the engine the saved preference starts on this
	// platform (mirrors playerEngineSettingHint). The last probe still supplies
	// the stream facts the evaluator needs to turn Detecting into a verdict.
	a.fillSettingsEnhanceStreamFacts(&in)
	switch goos {
	case "linux", "windows":
		in.BackendKind = backendKindLibmpv
		in.ActiveEngine = player.EngineMPV
		in.HardwareDecode = true
	case "darwin":
		in.BackendKind = backendKindAppleplayer
		switch a.settings.defaultPlayer {
		case "系统播放器", "自动 2":
			in.ActiveEngine = player.EngineAVPlayer
		case "增强播放器", "自动 1":
			in.ActiveEngine = player.EngineKSPlayer
			in.HardwareDecode = true
		}
	}
	return in
}

// fillSettingsEnhanceStreamFacts copies the probed video description into in,
// without overwriting dimensions or frame rate the live snapshot already
// reported. HardwareDecode is deliberately not filled: the snapshot is the
// authority for whether the engine actually decodes on the GPU.
func (a *app) fillSettingsEnhanceStreamFacts(in *player.EnhanceCapabilityInput) {
	m := a.player.metrics
	if m == nil {
		return
	}
	if in.Width <= 0 {
		in.Width = m.Width
	}
	if in.Height <= 0 {
		in.Height = m.Height
	}
	if in.FPS <= 0 {
		in.FPS = m.FPS
	}
}

// settingsEnhanceStatusTag maps an evaluated capability status onto the
// existing 设备支持 tag wording. internal/i18n has no keys for the
// intermediate statuses, so they fold into 可用 (runs, possibly on the software
// path) or 需 FFmpeg (needs the FFmpeg relay) instead of introducing new
// untranslated literals.
func settingsEnhanceStatusTag(filter player.EnhanceFilter, status player.EnhanceStatus, tr func(string) string) (string, display.TagColor) {
	available, requiresFFmpeg := "画质增强: 可用", "画质增强: 需 FFmpeg"
	if filter == player.EnhanceFilterFrameInterp {
		available, requiresFFmpeg = "帧率增强: 可用", "帧率增强: 需 FFmpeg"
	}
	switch status {
	case player.EnhanceStatusUnsupported, player.EnhanceStatusNeedsNewerOS:
		return tr(requiresFFmpeg), display.TagWarning
	case player.EnhanceStatusFallback:
		// Runs on the software path: available, but warn about the CPU cost.
		return tr(available), display.TagWarning
	default: // Off, Detecting, Active
		return tr(available), display.TagSuccess
	}
}

func (a *app) renderAPTVSettingsVideo(st *settingsState) {
	tr := st.tr

	lobeSettingsGroup(tr("播放器设置"), func() {
		engineDesc := func() string {
			st.w.settings.values.Get()
			if hint := playerEngineSettingHint(a.settings.defaultPlayer, runtime.GOOS); hint != "" {
				return st.trs(hint)
			}
			return st.trs("选择播放频道时默认使用的播放引擎")
		}
		lobeSettingsRow(tr("首选播放器"), engineDesc, false, func() {
			playerOptions := []string{"自动 1", "自动 2", "增强播放器", "系统播放器"}
			if runtime.GOOS == "darwin" || a.settings.defaultPlayer == "IINA" {
				playerOptions = append(playerOptions, "IINA")
			}
			lobeSelectTranslated(st, st.defaultPlayer, playerOptions, 164, staticBool(false), func(v string) {
				a.settingsCommit(st, func() { a.settings.defaultPlayer = v })
			})
		})
		lobeSettingsRow(tr("首选清晰度"), tr("优先挑选高分辨率或更流畅的视频流"), true, func() {
			lobeSelectTranslated(st, st.preferredDPI, []string{"默认", "高清优先", "流畅优先"}, 164, staticBool(false), func(v string) {
				a.settingsCommit(st, func() { a.settings.preferredDPI = v })
			})
		})
		lobeSettingsRow(tr("默认画面比例"), tr("打开频道时默认使用的画面缩放比例"), true, func() {
			lobeSelectTranslated(st, st.defaultAspect, []string{"自动", "16:9", "铺满", "4:3"}, 164, staticBool(false), func(v string) {
				a.settingsCommit(st, func() { a.settings.defaultAspect = v })
			})
		})
		// The switch only records the preference; the player applies it on the next
		// channel switch.
		lobeSettingsSwitchRow("set-auto-fit-window", tr("按视频比例调整窗口"), tr("关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度"), st.autoFitWindow, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.autoFitPlayerWindow = v })
		})
		lobeSettingsRow(tr("播放器滚轮行为"), tr("在播放画面上滚动滚轮时的操作"), true, func() {
			lobeSelectOptions(st.wheelMode, func() []field.SelectOption {
				return []field.SelectOption{
					{Value: "volume", Label: st.trs("调节音量")},
					{Value: "channel", Label: st.trs("切换频道")},
					{Value: "disabled", Label: st.trs("禁用")},
				}
			}, 164, staticBool(false), func(v string) {
				a.settingsCommit(st, func() { a.settings.mouseWheelMode = v })
			})
		})
	})

	lobeSettingsGroup(tr("字幕"), func() {
		lobeSettingsRow(tr("字幕选择"), tr("控制播放时是否自动加载内嵌字幕"), false, func() {
			lobeSelectTranslated(st, st.subtitleSelection, []string{"自动", "关闭"}, 156, staticBool(false), func(v string) {
				a.settingsCommit(st, func() { a.settings.subtitleSelection = v })
			})
		})
	})

	lobeSettingsGroup(tr("画面增强"), func() {
		lobeSettingsSwitchRow("set-enhance", tr("启用画面增强"), tr("开启后将强制软件解码并升高 CPU 占用"), st.videoEnhance, false, func(v bool) {
			a.settingsCommit(st, func() { a.settings.videoEnhanceEnabled = v })
		})
		lobeSettingsSwitchRowDisabled("set-enhance-keep", tr("功能保持"), tr("切换频道时保留增强开关状态"), st.videoEnhanceKeep, true, func() bool {
			return !st.videoEnhance.Get()
		}, func(v bool) {
			a.settingsCommit(st, func() { a.settings.videoEnhanceKeep = v })
		})
		// Label on its own line with the tags wrapping underneath: three tags squeezed into
		// a Shrink(0) trailing row overflowed narrow windows (Agy #2 P2-7).
		layout.Divider(layout.DividerProps{})
		ui.Column().Style(s.Width(s.Fill), s.Padding(11, 14), s.Gap(8)).Children(func() {
			ui.Text(tr("设备支持")).Style(s.FontSize(13.5), s.FontWeight(s.Medium), lobeBodyColor())
			ui.DynamicOn(func() settingsVideoSupportKey {
				return settingsVideoSupportKey{
					Player: st.defaultPlayer.Get(),
					HW:     st.hardwareDecode.Get(),
					Ops:    st.w.settings.opsRev.Get(),
				}
			}, func(settingsVideoSupportKey) {
				hasFFmpeg := st.probes.hasFFmpeg(time.Now())
				enhIn := a.settingsEnhanceCapabilityInput(runtime.GOOS)
				qualStatus := player.EvaluateQualityEnhanceStatus(enhIn)
				fpsStatus := player.EvaluateFrameInterpStatus(enhIn)
				if !hasFFmpeg && enhIn.BackendKind == settingsEnhanceBackendRelay {
					qualStatus, fpsStatus = player.EnhanceStatusUnsupported, player.EnhanceStatusUnsupported
				}
				qualLabel, qualColor := settingsEnhanceStatusTag(player.EnhanceFilterQuality, qualStatus, st.trs)
				fpsLabel, fpsColor := settingsEnhanceStatusTag(player.EnhanceFilterFrameInterp, fpsStatus, st.trs)
				gpuLabel, gpuColor := st.trs("GPU 硬解: 可用"), display.TagSuccess
				if !a.settings.hardwareDecode {
					gpuLabel, gpuColor = st.trs("GPU 硬解: 已关闭"), display.TagWarning
				} else if a.hasNativePlayer() && !a.player.nativeSnap.HardwareDecode {
					gpuLabel, gpuColor = st.trs("GPU 硬解: 软件解码"), display.TagWarning
				}
				ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(6), s.Align(s.Center)).Children(func() {
					lobeTag(gpuLabel, gpuColor, display.TagFilled)
					lobeTag(qualLabel, qualColor, display.TagFilled)
					lobeTag(fpsLabel, fpsColor, display.TagFilled)
				})
			})
		})
	})

	lobeSettingsGroup(tr("播放与缓冲"), func() {
		lobeSettingsRow(tr("播放超时（秒）"), tr("连接或缓冲无响应超过此时长后判定失败"), false, func() {
			lobeNumberInput(st.playTimeout, 1, 99, 1, staticBool(false), func(v float64) {
				a.settingsCommit(st, func() { a.settings.playTimeout = v })
			})
		})
		lobeSettingsRow(tr("最小缓冲（秒）"), tr("起播与卡顿恢复前预加载的最小缓冲时长"), true, func() {
			lobeNumberInput(st.miniBuffer, 0, 30, 1, staticBool(false), func(v float64) {
				a.settingsCommit(st, func() { a.settings.miniBufferTime = v })
			})
		})
		// APTV Ch. 5.9.2 强制音画同步: adds +genpts and a resample/async audio filter in FFmpeg.
		lobeSettingsSwitchRowWithLabel("set-force-avsync", tr("强制音画同步"), tr("强制以音频为基准对齐时间戳，改善音画不同步"), tr("切换强制音画同步"), st.forceAVSync, true, staticBool(false), func(v bool) {
			a.settingsCommit(st, func() { a.settings.forceAVSync = v })
		})
		lobeSettingsSwitchRow("set-second-open", tr("起播秒开"), tr("减少起播探测耗时以加快频道打开速度"), st.secondOpen, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.secondOpen = v })
		})
		lobeSettingsSwitchRow("set-volume-boost", tr("允许音量增益（最高 200％）"), tr("允许播放器音量超过 100％，系统 AVPlayer 播放 HLS 时仍为 100％"), st.allowVolumeBoost, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.allowVolumeBoost = v })
		})
		lobeSettingsSwitchRow("set-clear-switch", tr("换台黑屏"), tr("切换频道时先清空上一帧画面"), st.clearOnSwitch, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.clearVideoOnSwitch = v })
		})
		lobeSettingsSwitchRow("set-auto-next", tr("自动下一频道"), tr("当前频道播放失败时自动切台"), st.autoPlayNext, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.autoPlayNext = v })
		})
		lobeSettingsSwitchRow("set-show-info", tr("显示频道信息卡"), tr("切台或呼出控制栏时显示频道规格浮窗"), st.showChannelInfo, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.showChannelInfo = v })
		})
		lobeSettingsSwitchRow("set-rec-prog", tr("记录播放进度"), tr("回看与本地视频自动续播"), st.recordProgress, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.recordPlaybackProgress = v })
		})
	})
}

// settingsVideoSupportKey remakes the 设备支持 tags only when the engine the
// filters run on, the GPU decode switch, or a probe-backed fact changed.
type settingsVideoSupportKey struct {
	Player string
	HW     bool
	Ops    uint64
}

func (a *app) renderAPTVSettingsChannel(st *settingsState) {
	tr := st.tr

	lobeSettingsGroup(tr("频道列表显示"), func() {
		lobeSettingsSwitchRow("set-show-delay", tr("显示测速延迟"), tr("在频道卡片上显示网络延迟测试结果"), st.showDelay, false, func(v bool) {
			a.settingsCommit(st, func() { a.settings.showDelay = v })
		})
		lobeSettingsSwitchRow("set-show-res", tr("显示分辨率"), tr("在频道卡片上显示探测到的视频清晰度"), st.showResolution, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.showResolution = v })
		})
		lobeSettingsSwitchRow("set-show-preview", tr("显示预览图"), tr("加载并显示频道实时截图预览"), st.showPreview, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.showPreview = v })
		})
		lobeSettingsSwitchRow("set-show-group", tr("显示分组标签"), tr("在频道列表中显示所属分类分组名称"), st.showGroup, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.showGroup = v })
		})
		lobeSettingsSwitchRow("set-show-ipv6", tr("显示 IPv6 标识"), tr("为 IPv6 播放地址显示专属标识徽章"), st.showIPv6, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.showIPv6Icon = v })
		})
	})

	lobeSettingsGroup(tr("其他选项"), func() {
		// Use non-blocking CachedCount in live UI so opening Channel settings never stalls
		// the UI thread while the logo index builds; kick off background indexing once.
		logoDesc := func() string {
			st.w.settings.opsRev.Get()
			base := st.trs("未找到内置台标资源（可将台标放入 resources/logos 目录）") + " · " +
				st.trs("将优先显示订阅源台标与本地导入台标")
			if a.logoResolver == nil {
				return base
			}
			if n, ready := a.logoResolver.CachedCount(); !ready {
				if a.hasDispatcher() {
					r := a.logoResolver
					if _, loaded := logoIndexInFlight.LoadOrStore(r, struct{}{}); !loaded {
						go func() {
							defer logoIndexInFlight.Delete(r)
							r.Index()
							a.dispatchUI(changeSettings, nil)
						}()
					}
					return st.trs("正在索引内置台标...")
				}
				if cnt := a.logoResolver.Count(); cnt > 0 {
					return fmt.Sprintf(st.trs("已加载 %d 个内置台标"), cnt)
				}
				return base
			} else if n > 0 {
				return fmt.Sprintf(st.trs("已加载 %d 个内置台标"), n)
			}
			return base
		}
		lobeSettingsSwitchRow("set-builtin-logo", tr("使用内置台标"), logoDesc, st.useBuiltinLogo, false, func(v bool) {
			a.settingsCommit(st, func() { a.settings.useBuiltinLogo = v })
		})
		lobeSettingsSwitchRow("set-switch-rev", tr("反转上下键换台"), tr("反转播放窗口中方向键与滚轮的换台方向"), st.switchReversal, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.switchReversal = v })
		})
	})
}
func validateOptionalEPGURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Settings must accept exactly what a backup export can persist: a URL that
	// ValidateBackupEPGURL rejects here (encoded or raw control characters,
	// backslashes, parent segments, file:/javascript: schemes) would otherwise
	// block the user's next backup with a confusing error.
	if err := store.ValidateBackupEPGURL(s); err != nil {
		return "请输入有效的 http:// 或 https:// 地址"
	}
	return ""
}

func settingsEPGURLs(s uiSettings) [4]string {
	return [4]string{s.epgDefaultURL, s.epgBackupURL1, s.epgBackupURL2, s.epgBackupURL3}
}

func settingsTranslatorURLs(s uiSettings) [3]string {
	return [3]string{s.subDeepLEndpoint, s.subMTranURL, s.subLLMBaseURL}
}

// settingsFieldHasControlChars mirrors internal/store's backup scan: any ASCII
// control byte or Unicode control rune blocks export/restore.
func settingsFieldHasControlChars(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return r < 0x20 || r == 0x7f || unicode.IsControl(r)
	})
}

// settingsFieldForbiddenURLScheme mirrors the schemes internal/store refuses in
// every stored egress field.
func settingsFieldForbiddenURLScheme(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range []string{"file:", "javascript:", "vbscript:", "data:", "blob:"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// settingsFieldPathTraversal mirrors internal/store's parent-segment scan.
func settingsFieldPathTraversal(path string) bool {
	for part := range strings.FieldsFuncSeq(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return true
		}
	}
	return false
}

// formatValidationMsg translates a validation message template for the
// window's resolved language and formats any placeholder arguments afterward.
func (st *settingsState) formatValidationMsg(tmpl string, args []any) string {
	if tmpl == "" {
		return ""
	}
	lang := i18n.ResolveLanguage(st.a.settings.language)
	if st.w != nil && st.w.appearance.resolvedLang != nil {
		lang = st.w.appearance.resolvedLang.Get()
	}
	translated := i18n.TForLang(lang, tmpl)
	if len(args) == 0 {
		return translated
	}
	return fmt.Sprintf(translated, args...)
}

// settingsTranslatorURLValidation validates one translation endpoint draft with
// the same rules backup restore applies to subDeepLEndpoint, subMTranURL and
// subLLMBaseURL: empty clears, non-empty must be an absolute http(s) URL with a
// hostname, no backslashes, no raw or percent-decoded control characters and no
// traversing path — and never embedded credentials. A draft that fails here
// must stay out of ui_state_v1 or the user's next local/WebDAV backup would be
// rejected on restore. It returns a translatable zh-Hans template plus format
// args so callers can localize before formatting.
func settingsTranslatorURLValidation(raw string) (string, []any) {
	const invalid = "请输入有效的 http:// 或 https:// 地址"
	// backup restore rejects any ui_state_v1 string member above
	// store.MaxBackupStringLen bytes before it even looks at the URL, so a
	// longer draft must never be committed either.
	if len(raw) > store.MaxBackupStringLen {
		return "翻译服务地址过长（最大 %d 字节）", []any{store.MaxBackupStringLen}
	}
	if settingsFieldHasControlChars(raw) {
		return invalid, nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if settingsFieldForbiddenURLScheme(trimmed) {
		return invalid, nil
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return invalid, nil
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return invalid, nil
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return invalid, nil
	}
	if u.User != nil {
		return "翻译服务地址不能包含用户名或口令", nil
	}
	if strings.ContainsRune(trimmed, '\\') || settingsFieldHasControlChars(u.Path) ||
		settingsFieldPathTraversal(u.Path) || !m3u.IsValidHTTPURL(trimmed) {
		return invalid, nil
	}
	return "", nil
}

// settingsTranslatorURLError formats settingsTranslatorURLValidation in zh-Hans
// for non-localized commit gates and tests.
func settingsTranslatorURLError(raw string) string {
	tmpl, args := settingsTranslatorURLValidation(raw)
	if tmpl == "" {
		return ""
	}
	if len(args) == 0 {
		return tmpl
	}
	return fmt.Sprintf(tmpl, args...)
}

// settingsProxyDNSNameValid mirrors internal/store.validateUserProxyDNSName.
func settingsProxyDNSNameValid(host string) bool {
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" || len(trimmed) > 253 {
		return false
	}
	for _, label := range strings.Split(trimmed, ".") {
		if label == "" {
			return false
		}
		if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		isASCII := true
		for _, r := range label {
			if r <= 0x7f {
				if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
					return false
				}
			} else {
				isASCII = false
				if !(unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)) {
					return false
				}
			}
		}
		if isASCII && len(label) > 63 {
			return false
		}
	}
	return true
}

// settingsProxyHostValid mirrors internal/store.validateCanonicalUserProxyHost
// for the hostname net/url hands back. ui_state_v1's customProxyAddr is checked
// with stricter DNS rules than the Add/Edit proxy form, so the Settings input
// must match those here to keep every committed address backup-safe.
func settingsProxyHostValid(host string) bool {
	for _, r := range host {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return false
		}
	}
	trimmed := strings.Trim(host, " ")
	if trimmed == "" {
		return false
	}
	hasOpen := strings.HasPrefix(trimmed, "[")
	hasClose := strings.HasSuffix(trimmed, "]")
	if hasOpen != hasClose {
		return false
	}
	bracketed := hasOpen && hasClose
	unwrapped := trimmed
	if bracketed {
		unwrapped = trimmed[1 : len(trimmed)-1]
		if unwrapped == "" {
			return false
		}
	}
	if strings.ContainsAny(unwrapped, "[]") {
		return false
	}
	if strings.Contains(unwrapped, "://") || strings.ContainsAny(unwrapped, "/\\?#@<>\"`{}|^") {
		return false
	}
	for _, r := range unwrapped {
		if unicode.IsSpace(r) {
			return false
		}
	}
	if bracketed || strings.Contains(unwrapped, ":") {
		addr, err := netip.ParseAddr(unwrapped)
		if err != nil || !addr.Is6() {
			return false
		}
		if z := addr.Zone(); strings.ContainsAny(z, ":%") {
			return false
		}
		return true
	}
	if strings.Contains(unwrapped, "%") {
		return false
	}
	if addr, err := netip.ParseAddr(unwrapped); err == nil && addr.Is4() {
		return true
	}
	return settingsProxyDNSNameValid(unwrapped)
}

// settingsProxyAddrBackupValidation mirrors internal/store.validateBackupProxyAddr
// so a customProxyAddr that Settings persists always survives backup export and
// restore. It accepts a bare host:port or a full http/https/socks5(h) URL and
// returns a translatable zh-Hans template plus optional format args.
func settingsProxyAddrBackupValidation(raw string) (string, []any) {
	// backup restore rejects any ui_state_v1 string member above
	// store.MaxBackupStringLen bytes before it validates the address, so an
	// oversized draft (a huge IPv6 zone, say) must never be committed.
	if len(raw) > store.MaxBackupStringLen {
		return "代理地址过长（最大 %d 字节）", []any{store.MaxBackupStringLen}
	}
	addr := strings.TrimSpace(raw)
	if settingsFieldHasControlChars(raw) {
		return "代理地址包含控制字符", nil
	}
	if addr == "" {
		return "", nil
	}
	if strings.ContainsAny(addr, " \t\r\n") {
		return "代理地址不能包含空白字符", nil
	}
	if settingsFieldForbiddenURLScheme(addr) {
		return "代理地址使用了不支持的 URL 协议", nil
	}
	full := addr
	hostPort := addr
	if idx := strings.Index(addr, "://"); idx >= 0 {
		switch strings.ToLower(addr[:idx]) {
		case "http", "https", "socks5", "socks5h":
		default:
			return "代理地址使用了不支持的代理协议", nil
		}
		hostPort = addr[idx+3:]
	} else {
		full = "http://" + addr
	}
	// A single root slash is legal and dropped when dialing; any other path,
	// query or fragment would be silently dropped by the proxy dialer.
	if strings.HasSuffix(hostPort, "/") {
		hostPort = strings.TrimSuffix(hostPort, "/")
		full = strings.TrimSuffix(full, "/")
	}
	if strings.ContainsAny(hostPort, "/?#") {
		return "代理地址只能包含主机与端口", nil
	}
	// Credentials belong in the named-proxy table; an embedded pair would reach
	// the dialer unseen and break backups.
	if strings.ContainsRune(hostPort, '@') {
		return "代理地址不能包含用户名或口令", nil
	}
	u, err := url.Parse(full)
	if err != nil {
		if strings.Contains(err.Error(), "invalid port") {
			return "代理端口无效", nil
		}
		return "代理主机无效", nil
	}
	if strings.HasSuffix(u.Host, ":") {
		return "代理端口无效", nil
	}
	if u.Host == "" || u.Hostname() == "" ||
		u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "代理主机无效", nil
	}
	if u.User != nil {
		return "代理地址不能包含用户名或口令", nil
	}
	if !settingsProxyHostValid(u.Hostname()) {
		return "代理主机无效", nil
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n <= 0 || n > 65535 || strconv.Itoa(n) != port {
			return "代理端口无效", nil
		}
	}
	return "", nil
}

// settingsProxyAddrBackupError formats settingsProxyAddrBackupValidation in
// zh-Hans for commit gates and tests.
func settingsProxyAddrBackupError(raw string) string {
	tmpl, args := settingsProxyAddrBackupValidation(raw)
	if tmpl == "" {
		return ""
	}
	if len(args) == 0 {
		return tmpl
	}
	return fmt.Sprintf(tmpl, args...)
}

// settingsProxyAddrUIValidation returns the translatable template and args for
// the inline custom proxy error text, including the "enabled but empty" hint
// and protocol-family / missing-port checks enforced by source.ParseProxyURL.
func settingsProxyAddrUIValidation(proxyType, raw string) (string, []any) {
	if tmpl, args := settingsProxyAddrBackupValidation(raw); tmpl != "" {
		return tmpl, args
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "已启用自定义代理，但代理地址为空（请填写 host:port）", nil
	}
	if _, err := source.ParseProxyURL(proxyType, trimmed); err != nil {
		pt := strings.ToUpper(strings.TrimSpace(proxyType))
		defaultScheme := "http"
		switch pt {
		case "HTTPS", "SOCKS5", "SOCKS5H":
			defaultScheme = strings.ToLower(pt)
		}
		full := trimmed
		if !strings.Contains(full, "://") {
			full = defaultScheme + "://" + full
		}
		if u, parseErr := url.Parse(full); parseErr == nil {
			schemeLower := strings.ToLower(u.Scheme)
			switch pt {
			case "SOCKS5", "SOCKS5H":
				if schemeLower != "socks5" && schemeLower != "socks5h" {
					return "当前已选择 %s 代理，地址协议与所选类型冲突：%s", []any{pt, u.Scheme}
				}
			case "HTTP", "HTTPS":
				if schemeLower != "http" && schemeLower != "https" {
					return "当前已选择 %s 代理，地址协议与所选类型冲突：%s", []any{pt, u.Scheme}
				}
			}
			if u.Port() == "" && pt != "" && strings.HasPrefix(schemeLower, "socks5") {
				return "SOCKS5 代理地址必须包含端口号（格式 host:port）", nil
			}
		}
		return err.Error(), nil
	}
	return "", nil
}

// settingsProxyAddrDraftError is the commit gate for the custom proxy address
// draft. Empty is legal so clearing persists cleanly; anything else must be a
// backup-safe address that the runtime dialer also accepts with the selected
// proxy type.
func settingsProxyAddrDraftError(proxyType, raw string) string {
	if msg := settingsProxyAddrBackupError(raw); msg != "" {
		return msg
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if _, err := source.ParseProxyURL(proxyType, trimmed); err != nil {
		return err.Error()
	}
	return ""
}

// settingsProxyAddrUIError adds the "enabled but empty" hint the input shows.
// It never blocks clearing: the draft gate above treats empty as legal.
func settingsProxyAddrUIError(proxyType, raw string) string {
	if msg := settingsProxyAddrDraftError(proxyType, raw); msg != "" {
		return msg
	}
	if strings.TrimSpace(raw) == "" {
		if _, err := source.ParseProxyURL(proxyType, raw); err != nil {
			return err.Error()
		}
	}
	return ""
}

// applyCustomProxyAddrDraft commits the address input only when it is valid;
// invalid in-progress typing stays in the draft and never poisons ui_state_v1.
// The gate validates the raw draft, exactly like the field's inline error, so a
// value the input marks invalid (a leading tab or a trailing NEL, say) can never
// be trimmed into a silent commit. Only the plain whitespace trim applied to a
// value that passed is stored.
func (st *settingsState) applyCustomProxyAddrDraft() {
	raw := st.customProxyAddr.Peek()
	if settingsProxyAddrDraftError(st.customProxyType.Peek(), raw) != "" {
		return
	}
	addr := strings.TrimSpace(raw)
	a := st.a
	prevType, prevAddr := a.settings.customProxyType, a.settings.customProxyAddr
	a.settingsCommit(st, func() { a.settings.customProxyAddr = addr })
	if prevType != a.settings.customProxyType || prevAddr != a.settings.customProxyAddr {
		a.closePooledProxyClients(false)
		a.syncManagedHTTPClient()
		a.syncSubtitleTranslator()
	}
}

// commitTranslatorEndpointDraft commits a translation endpoint input only when
// it is valid; invalid in-progress typing stays in the draft and never poisons
// ui_state_v1 or the next backup. The gate validates the raw draft, exactly
// like the field's inline error, so a leading tab or a trailing control rune
// the input marks invalid can never be trimmed into a silent commit.
func (st *settingsState) commitTranslatorEndpointDraft(draft *ui.Signal[string], apply func(*uiSettings, string)) {
	raw := draft.Peek()
	if settingsTranslatorURLError(raw) != "" {
		return
	}
	value := strings.TrimSpace(raw)
	st.commitTranslator(func() { apply(&st.a.settings, value) })
}

func (a *app) cancelSettingsEPGReload() {
	a.settingsEPGGen++
	if a.settingsEPGTimer != nil {
		a.settingsEPGTimer.Stop()
		a.settingsEPGTimer = nil
	}
}

func (a *app) reloadLiveSettingsEPG() {
	a.cancelSettingsEPGReload()
	a.clearLivePlayerEPG()
	a.player.epgSelectedDay = ""
	a.resetPlayerEPGDateSelection()
	if a.settings.enableEPG && a.player.sessionActive && a.player.channel != nil {
		a.loadPlayerEPGAsyncWithForce(true)
	}
}

func (a *app) scheduleLiveSettingsEPG() {
	a.cancelSettingsEPGReload()
	if !a.settings.enableEPG || !a.player.sessionActive || a.player.channel == nil {
		return
	}
	for _, raw := range settingsEPGURLs(a.settings) {
		if validateOptionalEPGURL(raw) != "" {
			return
		}
	}
	if !a.hasDispatcher() {
		a.reloadLiveSettingsEPG()
		return
	}
	gen := a.settingsEPGGen
	a.settingsEPGTimer = time.AfterFunc(uiStatePersistDebounce, func() {
		a.dispatchUI(changePlayerGuide|changeSettings, func() {
			if a.settingsEPGGen == gen {
				a.reloadLiveSettingsEPG()
			}
		})
	})
}

type settingsEPGURLDraft struct {
	input, committed string
	resetGen         uint64
}

// A weak key lets a draft reset outlive the Settings window without retaining its app.
var settingsEPGURLResetGens sync.Map // weak.Pointer[app] -> uint64

func (a *app) resetSettingsEPGURLDrafts() {
	key := weak.Make(a)
	if gen, ok := settingsEPGURLResetGens.Load(key); ok {
		settingsEPGURLResetGens.Store(key, gen.(uint64)+1)
	} else {
		settingsEPGURLResetGens.Store(key, uint64(1))
		runtime.AddCleanup(a, func(key weak.Pointer[app]) { settingsEPGURLResetGens.Delete(key) }, key)
	}
	runtime.KeepAlive(a)
}

// settingsEPGURLResetGen reads the reset epoch Reset All and a settings backup
// restore bump. project() compares it so the drafts are cleared even when the
// committed URLs already match the restored defaults.
func settingsEPGURLResetGen(a *app) uint64 {
	if a == nil {
		return 0
	}
	if gen, ok := settingsEPGURLResetGens.Load(weak.Make(a)); ok {
		if v, ok := gen.(uint64); ok {
			return v
		}
	}
	return 0
}

func settingsEPGURLField(st *settingsState, key, labelKey string, draft *ui.Signal[string], apply func(*uiSettings, string)) {
	tr := st.tr
	label := st.trs(labelKey)
	invalid := func() bool { return validateOptionalEPGURL(draft.Get()) != "" }
	epgField := ui.Field(label, func() {
		in := lobeInput(draft, staticStr("https://..."), staticBool(false), invalid)
		in.Label(label)
		in.OnChange(func() {
			if raw := strings.TrimSpace(draft.Peek()); validateOptionalEPGURL(raw) == "" {
				st.a.settingsCommit(st, func() { apply(&st.a.settings, raw) })
			}
		})
		in.Style(s.Width(s.Fill))
	})
	epgField.Error(func() string {
		if msg := validateOptionalEPGURL(draft.Get()); msg != "" {
			return tr(msg)()
		}
		return ""
	})
	epgField.Style(s.Width(s.Fill))
	_ = key
}
func (a *app) renderAPTVSettingsEPG(st *settingsState) {
	tr := st.tr
	lobeSettingsGroup(tr("节目单配置"), func() {
		lobeSettingsSwitchRow("set-epg-on", tr("自动加载 EPG"), tr("播放频道时自动拉取并显示当前节目单"), st.enableEPG, false, func(v bool) {
			a.settingsCommit(st, func() { a.settings.enableEPG = v })
		})
		lobeSettingsRow(tr("缓存刷新间隔（分钟）"), tr("本地节目单缓存自动更新的时间间隔"), true, func() {
			lobeNumberInput(st.refreshInterval, 30, 1440, 30, staticBool(false), func(v float64) {
				a.settingsCommit(st, func() { a.settings.refreshInterval = v })
			})
		})
		layout.Divider(layout.DividerProps{})
		ui.Column().Style(s.Width(s.Fill), s.Padding(12, 14), s.Gap(10)).Children(func() {
			settingsEPGURLField(st, "def", "默认 EPG 地址", st.epgDraft[0], func(u *uiSettings, v string) { u.epgDefaultURL = v })
			settingsEPGURLField(st, "b1", "备用地址 1", st.epgDraft[1], func(u *uiSettings, v string) { u.epgBackupURL1 = v })
			settingsEPGURLField(st, "b2", "备用地址 2", st.epgDraft[2], func(u *uiSettings, v string) { u.epgBackupURL2 = v })
			settingsEPGURLField(st, "b3", "备用地址 3", st.epgDraft[3], func(u *uiSettings, v string) { u.epgBackupURL3 = v })
			ui.Row().Style(s.Justify(s.End)).Children(func() {
				action.Button(tr("恢复默认地址"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).OnClick(func() {
					def := defaultUISettings()
					a.settingsCommit(st, func() {
						a.settings.epgDefaultURL = def.epgDefaultURL
						a.settings.epgBackupURL1 = def.epgBackupURL1
						a.settings.epgBackupURL2 = def.epgBackupURL2
						a.settings.epgBackupURL3 = def.epgBackupURL3
					})
					a.resetSettingsEPGURLDrafts()
					urls := settingsEPGURLs(a.settings)
					for i := range st.epgDraft {
						st.epgDraft[i].Set(urls[i])
					}
					a.setNotice(i18n.T(a.settings.language, "已恢复默认 EPG 地址"), false)
				})
			})
		})
	})
}
func validateUserProxyHost(raw string) (string, error) {
	host := strings.TrimSpace(raw)
	if host == "" {
		return "", errors.New("请填写有效的主机地址（仅填主机或 IP，不要包含协议、端口或路径）")
	}
	hasOpen := strings.HasPrefix(host, "[")
	hasClose := strings.HasSuffix(host, "]")
	if hasOpen != hasClose {
		return "", errors.New("代理主机地址方括号不匹配")
	}
	bracketed := hasOpen && hasClose
	unwrapped := host
	if bracketed {
		unwrapped = host[1 : len(host)-1]
	}
	if unwrapped == "" || strings.ContainsAny(unwrapped, "[]") {
		return "", errors.New("代理主机地址格式无效")
	}
	for _, r := range unwrapped {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", errors.New("代理主机地址不能包含空白或控制字符")
		}
	}
	if strings.Contains(unwrapped, "://") || strings.ContainsAny(unwrapped, `/\?#@`) {
		return "", errors.New("代理主机地址格式无效（仅填写主机名或 IP，不要包含协议、认证信息或路径）")
	}
	if bracketed {
		addr, err := netip.ParseAddr(unwrapped)
		if err != nil || !addr.Is6() {
			return "", errors.New("方括号内仅支持有效的 IPv6 地址")
		}
	} else if strings.Contains(unwrapped, ":") {
		addr, err := netip.ParseAddr(unwrapped)
		if err != nil || !addr.Is6() {
			return "", errors.New("代理主机地址不能包含端口，请将端口填写到端口栏")
		}
	}
	return unwrapped, nil
}

var supportedUserProxyTypes = []string{"HTTP", "HTTPS", "SOCKS5", "SOCKS5H"}

func normalizeUserProxyType(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "HTTPS":
		return "HTTPS"
	case "SOCKS5":
		return "SOCKS5"
	case "SOCKS5H":
		return "SOCKS5H"
	default:
		return "HTTP"
	}
}

func (a *app) saveUserProxyForm() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	// Captured before the save clears it: an edit of an existing named proxy leaves
	// keep-alive sockets (and credentials captured at dial time) pinned to its old
	// route, so the pool must be evicted even when the edited proxy is not the global
	// one (BUG-042). A brand-new proxy has nothing pooled.
	editingExisting := a.proxyEditID != ""
	rawHost := strings.TrimSpace(a.proxyFormHost)
	port := strings.TrimSpace(a.proxyFormPort)
	pNum, err := strconv.Atoi(port)
	if rawHost == "" || err != nil || pNum <= 0 || pNum > 65535 {
		a.proxyFormErr = tr("请填写有效的主机地址和端口（1-65535）")
		return
	}
	host, hostErr := validateUserProxyHost(rawHost)
	if hostErr != nil {
		a.proxyFormErr = tr(hostErr.Error())
		return
	}
	pType := normalizeUserProxyType(a.proxyFormType)
	seq := int64(len(a.userProxies))
	if a.proxyEditID != "" {
		if idx := slices.IndexFunc(a.userProxies, func(x model.UserProxy) bool { return x.ID == a.proxyEditID }); idx >= 0 {
			seq = a.userProxies[idx].Seq
		}
	}
	p := model.UserProxy{
		ID:       a.proxyEditID,
		Name:     strings.TrimSpace(a.proxyFormName),
		Type:     pType,
		Host:     host,
		Port:     port,
		Username: a.proxyFormUser,
		Password: a.proxyFormPass,
		Seq:      seq,
	}
	if _, parseErr := source.ParseProxyURL(p.Type, p.URLString()); parseErr != nil {
		a.proxyFormErr = tr("代理地址无效：") + parseErr.Error()
		return
	}
	if a.store != nil {
		if a.isShuttingDown() {
			a.proxyFormErr = tr("应用正在退出")
			return
		}
		if a.storeRestorePending.Load() || !a.storeRestoreMu.TryRLock() {
			a.proxyFormErr = tr("保存代理失败：") + tr("正在导入...")
			return
		}
		defer a.storeRestoreMu.RUnlock()
		if a.storeRestorePending.Load() {
			a.proxyFormErr = tr("保存代理失败：") + tr("正在导入...")
			return
		}
		if !a.beginStoreWrite() {
			a.proxyFormErr = tr("应用正在退出")
			return
		}
		defer a.endStoreWrite()
		// Import releases the store lock before its UI callback reloads userProxies.
		// Compare the editor's original with the committed row under the same
		// restore lock as the write, including in that interval.
		if before, editing := proxyEditorOriginals.Load(a); editing {
			rows, err := a.store.ListUserProxies()
			if err != nil {
				a.proxyFormErr = tr("保存代理失败：") + err.Error()
				return
			}
			if !slices.Contains(rows, before.(model.UserProxy)) {
				a.clearProxySheetState()
				a.settingsSubSheet = ""
				return
			}
		}
		var (
			saved   model.UserProxy
			saveErr error
		)
		if a.proxyEditCanonical {
			saved, saveErr = a.store.SaveUserProxyCanonical(p)
		} else {
			saved, saveErr = a.store.SaveUserProxy(p)
		}
		if saveErr != nil {
			a.proxyFormErr = tr("保存代理失败：") + saveErr.Error()
			return
		}
		p = saved
		if list, lErr := a.store.ListUserProxies(); lErr == nil {
			a.userProxies = list
		}
	} else {
		if p.ID == "" {
			p.ID = store.NewID("proxy")
		}
		idx := slices.IndexFunc(a.userProxies, func(x model.UserProxy) bool { return x.ID == p.ID })
		if idx >= 0 {
			a.userProxies[idx] = p
		} else {
			a.userProxies = append(a.userProxies, p)
		}
	}
	if a.proxyTestGen == nil {
		a.proxyTestGen = make(map[string]uint64)
	}
	a.proxyTestGen[p.ID]++
	delete(a.proxyTesting, p.ID)
	delete(a.proxyTestResults, p.ID)
	delete(a.proxyTestErrors, p.ID)
	a.clearProxySheetState()
	if a.settingsSubSheet == "proxy" {
		a.settingsSubSheet = ""
	}
	if strings.TrimSpace(a.settings.selectProxyID) == p.ID {
		a.applySelectProxySetting()
	}
	// A saved named proxy can back any config or channel, not just the global route, so
	// the whole pool is evicted unconditionally: an edited host/port/credentials must
	// never be served from a keep-alive socket dialled for the old values (BUG-042).
	a.closePooledProxyClients(false)
	if strings.TrimSpace(a.settings.selectProxyID) == p.ID {
		a.syncManagedHTTPClient()
		a.syncSubtitleTranslator()
		_ = a.persistUIState()
	} else if editingExisting {
		// The edited proxy may back a channel or config on another route: rebuild the
		// managed client so any cached ProxyConfig comparison re-resolves.
		a.syncManagedHTTPClient()
	}
	// Round 56: refresh any open Config Form / Main / Player window so its proxy picker
	// immediately reflects the saved named proxy instead of a stale list.
	a.setNotice(fmt.Sprintf(tr("已保存命名代理「%s」"), p.DisplayName()), false)
	a.publishUI(changeAll)
}

// userProxyByID returns the named proxy with id, if it still exists.
func (a *app) userProxyByID(id string) (model.UserProxy, bool) {
	idx := slices.IndexFunc(a.userProxies, func(p model.UserProxy) bool { return p.ID == id })
	if idx < 0 {
		return model.UserProxy{}, false
	}
	return a.userProxies[idx], true
}

// requestDeleteUserProxy opens the safe confirmation dialog instead of deleting at
// once. The pending ID rides in settingsSubSheet, an app-owned Settings field that is
// cleared when the Settings window closes, so it cannot leak between app instances.
func (a *app) requestDeleteUserProxy(id string) {
	if _, ok := a.userProxyByID(id); !ok {
		return
	}
	a.settingsSubSheet = pendingProxyDeletePrefix + id
}

func (a *app) deleteUserProxy(id string) {
	if a.settingsSubSheet == pendingProxyDeletePrefix+id {
		a.settingsSubSheet = ""
	}
	if a.store == nil {
		a.applyDeletedProxy(id, nil, nil)
		return
	}
	hydrated := make(map[string]bool, len(a.channelsLoaded))
	for cfgID, ok := range a.channelsLoaded {
		if ok {
			hydrated[cfgID] = true
		}
	}
	a.runStoreMutation(func(st *store.Store) func() {
		revs, err := st.DeleteUserProxyWithRevs(id)
		loaded := make(map[string]*model.Config, len(hydrated))
		if err == nil {
			for key := range revs {
				if !hydrated[key] {
					continue
				}
				if cfg, e := st.GetConfig(key); e == nil {
					cfg.NormalizeDefaults()
					loaded[key] = cfg
				}
			}
		}
		return func() {
			if err != nil {
				a.setNotice(a.locText("删除代理失败：")+err.Error(), true)
				return
			}
			a.applyDeletedProxy(id, revs, loaded)
		}
	})
}

func (a *app) applyDeletedProxy(id string, updatedRevs map[string]int64, loaded map[string]*model.Config) {
	a.userProxies = slices.DeleteFunc(a.userProxies, func(p model.UserProxy) bool { return p.ID == id })
	for _, cfg := range a.configs {
		changed := false
		if cfg.ProxyID == id {
			cfg.ProxyID = ""
			changed = true
		}
		if a.store == nil && len(cfg.Channels) > 0 {
			var nextChs []model.Channel
			for i, ch := range cfg.Channels {
				cp := ch.Clone()
				if store.StripChannelProxyID(cp, id) {
					if nextChs == nil {
						nextChs = make([]model.Channel, len(cfg.Channels))
						copy(nextChs, cfg.Channels)
					}
					nextChs[i] = cp
					changed = true
				}
			}
			if nextChs != nil {
				cfg.Channels = nextChs
			}
		}
		if newRev, ok := updatedRevs[cfg.ID]; ok && cfg.Rev <= newRev {
			if a.store != nil {
				// Reload full row from SQLite so any concurrently committed refresh channels match newRev (Round 16 P2-1).
				if fresh := loaded[cfg.ID]; fresh != nil {
					fresh.Selected = cfg.Selected
					fresh.Seq = cfg.Seq
					*cfg = *fresh
					a.markConfigChannelsLoaded(cfg.ID)
				} else {
					// The full row could not be reread, so cfg.Channels may predate the write
					// that advanced the revision. Drop them and clear channelsLoaded so the
					// next channel access re-hydrates from SQLite instead of overwriting
					// refreshed channels via CAS.
					cfg.Rev = newRev
					cfg.Channels = nil
					delete(a.channelsLoaded, cfg.ID)
				}
			} else {
				cfg.Rev = newRev
			}
			changed = true
		}
		if changed {
			a.bumpConfigRev(cfg.ID)
		}
	}
	// Round 15 P2-2: scrub deleted proxy ID from in-memory Favorites and Recently Played snapshots too.
	favChanged := false
	for i := range a.favorites {
		cp := a.favorites[i].Channel.Clone()
		if store.StripChannelProxyID(cp, id) {
			a.favorites[i].Channel = cp
			favChanged = true
		}
	}
	if favChanged {
		a.favoritesRev++
	}
	for i := range a.recentPlayed {
		cp := a.recentPlayed[i].Channel.Clone()
		if store.StripChannelProxyID(cp, id) {
			a.recentPlayed[i].Channel = cp
		}
	}
	a.scrubLiveProxyIDs(func(proxyID string) bool { return proxyID == id })
	if a.proxyTestGen == nil {
		a.proxyTestGen = make(map[string]uint64)
	}
	a.proxyTestGen[id]++
	delete(a.proxyTesting, id)
	delete(a.proxyTestResults, id)
	delete(a.proxyTestErrors, id)
	// A deleted proxy may back a config or a single channel, not only the global route,
	// so every pooled connection is dropped: a keep-alive socket dialled through the
	// removed proxy must not outlive it (BUG-042).
	a.closePooledProxyClients(false)
	if strings.TrimSpace(a.settings.selectProxyID) == id {
		a.settings.selectProxyID = ""
		a.settings.useCustomProxy = false
		a.settings.customProxyAddr = ""
		a.syncManagedHTTPClient()
		a.syncSubtitleTranslator()
		_ = a.persistUIState()
	}
	a.setNotice(i18n.T(a.settings.language, "已删除代理"), false)
	// Round 56: an open Add / Edit Config form that still has this proxy selected must not
	// keep a dangling choice, or its picker would come back blank. Fall it back to the global
	// proxy before the other windows are invalidated and rebuilt.
	a.dropDeletedProxyChoice(id)
	// Round 56: drop the deleted proxy from every other open window (Config Form / Main /
	// Player) right away, so no stale choice can be picked and saved back.
	a.publishUI(changeAll)
}

// dropDeletedProxyChoice resets any open Add / Edit Config form selection bound to the named
// proxy id. The picker rebuilt after the delete shows "跟随全局代理" instead of a blank
// trigger for a value that is no longer among its options (Round 56).
func (a *app) dropDeletedProxyChoice(id string) {
	if strings.TrimSpace(a.formProxyChoice) == id {
		a.formProxyChoice = ""
	}
	if strings.TrimSpace(a.editCfgProxyID) == id {
		a.editCfgProxyID = ""
	}
}

// scrubLiveProxyIDs updates player and split snapshots, including alternate
// routes. Callers invalidate the open windows after applying their updates.
func (a *app) scrubLiveProxyIDs(remove func(string) bool) {
	shouldRemove := func(ch model.Channel) bool {
		id := strings.TrimSpace(ch[model.KeySourceProxyID])
		return id != "" && id != proxyChoiceDirect && remove(id)
	}
	var scrub func(model.Channel) (model.Channel, bool)
	scrub = func(ch model.Channel) (model.Channel, bool) {
		clearPrimary := shouldRemove(ch)
		subs := ch.SubChannels()
		subsChanged := false
		for i, sub := range subs {
			if updated, changed := scrub(sub); changed {
				subs[i] = updated
				subsChanged = true
			}
		}
		if !clearPrimary && !subsChanged {
			return ch, false
		}
		ch = ch.Clone()
		if clearPrimary {
			delete(ch, model.KeySourceProxyID)
		}
		if subsChanged {
			ch.SetSubChannels(subs)
		}
		return ch, true
	}
	scrubRoutes := func(routes []model.Channel) []model.Channel {
		var updatedRoutes []model.Channel
		for i, ch := range routes {
			if updated, changed := scrub(ch); changed {
				if updatedRoutes == nil {
					updatedRoutes = slices.Clone(routes)
				}
				updatedRoutes[i] = updated
			}
		}
		return updatedRoutes
	}
	a.player.channel, _ = scrub(a.player.channel)
	if playlist := scrubRoutes(a.player.playlist); playlist != nil {
		a.player.playlist = playlist
		a.playerExtra().invalidateChannelList()
	}
	if s, ok := a.lookupSplitState(); ok {
		for i := range s.slots {
			slot := &s.slots[i]
			if ch := slot.channel; ch != nil {
				if updated, changed := scrub(*ch); changed {
					slot.channel = &updated
				}
			}
			if routes := scrubRoutes(slot.routes); routes != nil {
				slot.routes = routes
			}
		}
	}
}

func (a *app) testUserProxyAsync(p model.UserProxy) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if a.proxyTestResults == nil {
		a.proxyTestResults = make(map[string]string)
	}
	if a.proxyTestErrors == nil {
		a.proxyTestErrors = make(map[string]bool)
	}
	if a.proxyTestGen == nil {
		a.proxyTestGen = make(map[string]uint64)
	}
	if a.proxyTesting == nil {
		a.proxyTesting = make(map[string]bool)
	}
	if a.proxyTesting[p.ID] {
		return
	}
	host, hostErr := validateUserProxyHost(p.Host)
	if hostErr != nil || p.PortInt() <= 0 {
		a.proxyTestErrors[p.ID] = true
		a.proxyTestResults[p.ID] = tr("失败: 代理地址或端口无效")
		a.publishUI(changeSettings)
		return
	}
	if _, parseErr := source.ParseProxyURL(p.Type, p.URLString()); parseErr != nil {
		a.proxyTestErrors[p.ID] = true
		a.proxyTestResults[p.ID] = tr("失败: 代理地址或端口无效")
		a.publishUI(changeSettings)
		return
	}
	a.proxyTestGen[p.ID]++
	gen := a.proxyTestGen[p.ID]
	delete(a.proxyTestErrors, p.ID)
	a.proxyTestResults[p.ID] = tr("测速中...")
	if !a.hasDispatcher() {
		a.publishUI(changeSettings)
		return
	}
	a.proxyTesting[p.ID] = true
	a.publishUI(changeSettings)
	lang := a.settings.language
	go func() {
		ctx, cancel := context.WithTimeout(a.baseContext(), 8*time.Second)
		defer cancel()
		dur, err := netx.TestProxyConnectivity(ctx, p.Type, host, p.PortInt(), p.Username, p.Password, "www.apple.com:443")
		a.dispatchUI(changeSettings, func() {
			if a.proxyTestGen[p.ID] != gen {
				return
			}
			delete(a.proxyTesting, p.ID)
			if _, ok := a.userProxyByID(p.ID); !ok {
				delete(a.proxyTestResults, p.ID)
				delete(a.proxyTestErrors, p.ID)
				return
			}
			if a.proxyTestResults == nil {
				a.proxyTestResults = make(map[string]string)
			}
			a.proxyTestErrors[p.ID] = err != nil
			if err != nil {
				// APTV Ch. 6.4.1: a timed-out probe reads as 连接超时, not as a raw
				// transport error the user cannot interpret.
				if errors.Is(err, context.DeadlineExceeded) {
					a.proxyTestResults[p.ID] = i18n.T(lang, "连接超时")
				} else {
					a.proxyTestResults[p.ID] = i18n.T(lang, "无法连接到服务器")
				}
			} else {
				a.proxyTestResults[p.ID] = fmt.Sprintf(i18n.T(lang, "连接成功，耗时 %.2f 秒"), dur.Seconds())
			}
		})
	}()
}

// The original is independent of edits to the form and refreshes of userProxies.
var proxyEditorOriginals sync.Map // map[*app]model.UserProxy, only while editing

func (a *app) openNewProxySheet() {
	if !a.dismissSettingsTransientsForNavigation() {
		return
	}
	a.clearProxySheetState()
	a.proxyFormType = "HTTP"
	a.settingsCategoryID = "advanced"
	a.settingsSubSheet = "proxy"
}

// clearProxySheetState drops every credential and draft the Add / Edit proxy sheet holds,
// so a passphrase typed for one proxy cannot resurface in the next sheet (Agy #2 P2-4).
func (a *app) clearProxySheetState() {
	proxyEditorOriginals.Delete(a)
	a.proxyEditID = ""
	a.proxyEditCanonical = false
	a.proxyFormName = ""
	a.proxyFormHost = ""
	a.proxyFormPort = ""
	a.proxyFormUser = ""
	a.proxyFormPass = ""
	a.proxyFormErr = ""
}

// dlnaReceiverPort extracts the listening port from the receiver's reported address
// (e.g. "0.0.0.0:53421" or "[::]:53421") so the Settings row can advertise the LAN URL.
func dlnaReceiverPort(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if _, port, err := net.SplitHostPort(addr); err == nil {
		return port
	}
	return ""
}

// applySelectProxySetting resolves settings.selectProxyID against the loaded named proxies
// (APTV Ch. 13.1 selectProxyId): the chosen UserProxy becomes the effective global custom
// proxy, so every currentProxyConfig consumer honors it. A selection that no longer
// resolves is cleared and the legacy customProxyAddr remains the fallback. While the global
// custom proxy switch is off the selection is kept but not applied, so turning the switch
// back on restores the named line instead of an empty address.
func (a *app) applySelectProxySetting() {
	id := strings.TrimSpace(a.settings.selectProxyID)
	if id == "" {
		return
	}
	p, ok := a.userProxyByID(id)
	if !ok {
		a.settings.selectProxyID = ""
		return
	}
	if !a.settings.useCustomProxy {
		return
	}
	typ, addr := p.Type, p.URLString()
	if a.settings.customProxyType == typ && a.settings.customProxyAddr == addr {
		return
	}
	a.settings.customProxyType = typ
	a.settings.customProxyAddr = addr
	a.syncManagedHTTPClient()
	a.syncSubtitleTranslator()
}

// lobeSubtitleColorRow renders a preset color picker for one subtitle track. An
// empty value means "keep the track default" (the fallback is shown as
// selected); picking another swatch stores an explicit per-track color, and
// 默认 clears it again (APTV Ch. 13.1 independent track styling).
func lobeSubtitleColorRow(st *settingsState, key, labelKey, descKey string, val *ui.Signal[string], fallback string, colors [][2]string, apply func(*uiSettings, string)) {
	lobeSubtitleColorRowDisabled(st, key, labelKey, descKey, val, fallback, colors, apply, staticBool(false))
}
func lobeSubtitleColorRowDisabled(st *settingsState, key, labelKey, descKey string, val *ui.Signal[string], fallback string, colors [][2]string, apply func(*uiSettings, string), disabled func() bool) {
	tr := st.tr
	layout.Divider(layout.DividerProps{})
	col := ui.Column()
	col.Key(key + "-row")
	col.Style(s.Width(s.Fill), s.Padding(11, 14), s.Gap(8))
	col.Disabled(disabled)
	col.Style(s.Cursor(func() s.CursorShape {
		if disabled() {
			return s.CursorDefault
		}
		return s.CursorPointer
	}))
	col.Children(func() {
		ui.Column().Style(s.Width(s.Fill), s.Gap(2)).Children(func() {
			ui.Text(st.trs(labelKey)).Style(s.FontSize(13.5), s.FontWeight(s.Medium), lobeBodyColor(), s.SingleLine(true))
			if descKey != "" {
				ui.Text(st.trs(descKey)).Style(s.FontSize(11.5), lobeDescriptionColor())
			}
		})
		ui.DynamicOn(func() string { return strings.TrimSpace(val.Get()) }, func(current string) {
			effective := current
			if effective == "" {
				effective = fallback
			}
			ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(6)).Children(func() {
				for _, clr := range colors {
					cc := clr
					variant := action.Default
					if strings.EqualFold(effective, cc[1]) {
						variant = action.Primary
					}
					b := action.Button("", action.ButtonProps{Variant: variant, Size: theme.Small})
					b.Label(st.trs(cc[0]))
					b.Disabled(disabled)
					b.OnClick(func() {
						if disabled() {
							return
						}
						chosen := cc[1]
						if strings.TrimSpace(val.Peek()) == "" && strings.EqualFold(cc[1], fallback) {
							chosen = ""
						}
						st.a.settingsCommit(st, func() { apply(&st.a.settings, chosen) })
					})
					b.Children(func() {
						ui.Box().Style(s.Width(10), s.Height(10), s.Radius(5), s.NoShrink(true),
							s.Background(s.Hex(cc[1])), s.BorderWidth(1), s.BorderColor(s.RGBA(128, 128, 128, 0.45)))
						ui.Text(st.trs(cc[0])).Style(s.SingleLine(true))
					})
				}
				if strings.TrimSpace(current) != "" {
					action.Button(tr("默认"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Disabled(disabled).OnClick(func() {
						if disabled() {
							return
						}
						st.a.settingsCommit(st, func() { apply(&st.a.settings, "") })
					})
				}
			})
		})
	})
}
func (a *app) renderAPTVSettingsAdvanced(st *settingsState) {
	tr := st.tr
	probes := st.probes

	lobeSettingsGroup(tr("解码"), func() {
		lobeSettingsSwitchRow("set-hwdecode", tr("硬件解码"), tr("优先使用 GPU 硬件加速解码以降低 CPU 占用"), st.hardwareDecode, false, func(v bool) {
			a.settingsCommit(st, func() { a.settings.hardwareDecode = v })
		})
		lobeSettingsSwitchRowWithLabel("set-deint", tr("反交错"), tr("开启后将强制软件解码并升高 CPU 占用"), tr("切换反交错"), st.autoDeinterlace, true, staticBool(false), func(v bool) {
			a.settingsCommit(st, func() { a.settings.autoDeinterlace = v })
		})
		// 帧率翻倍 depends on 反交错: keep its switch disabled until the base filter is on,
		// with prerequisite and CPU consequence combined into one concise description line.
		lobeSettingsSwitchRowWithLabel("set-deint-2x", tr("帧率翻倍"), tr("需先开启反交错；以 50/60fps 倍帧输出，开启后将强制软件解码并升高 CPU 占用"), tr("切换帧率翻倍"), st.doubleRate, true, func() bool {
			return !st.autoDeinterlace.Get()
		}, func(v bool) {
			a.settingsCommit(st, func() { a.settings.deinterlaceDoubleRate = v })
		})
		// APTV Ch. 1.5 lists 增强版系统播放器 under 高级 (增强模式), not 实验室.
		lobeSettingsSwitchRow("set-enh-sys", tr("增强版系统播放器"), tr("系统引擎播流异常时自动回退 FFmpeg 增强转封装"), st.enhancedSystemPlayer, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.enhancedSystemPlayer = v })
		})
	})

	uaInvalid := func() bool { return netx.ValidateUAExpr(st.customUA.Get()) != nil }
	lobeSettingsGroup(staticStr("User-Agent"), func() {
		ui.Column().Style(s.Width(s.Fill), s.Padding(12, 14), s.Gap(10)).Children(func() {
			uaField := ui.Field(st.trs("全局默认 User-Agent"), func() {
				ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
						ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
							in := lobeInput(st.customUA, staticStr(""), staticBool(false), uaInvalid)
							in.Label(st.trs("全局默认 User-Agent"))
							in.OnChange(func() {
								st.uaPreview.Set("")
								a.settingsCommit(st, func() {
									a.settings.customUserAgent = st.customUA.Peek()
									a.uaPreviewResult = ""
								})
							})
							in.Style(s.Width(s.Fill))
						})
						action.Button(tr("预览随机"), action.ButtonProps{
							Variant: action.Default,
							Size:    theme.Small,
						}).OnClick(func() {
							if out, err := previewUserAgentValue(a.settings.customUserAgent); err == nil {
								a.uaPreviewResult = out
							} else {
								a.uaPreviewResult = st.trs("表达式错误：") + err.Error()
							}
							st.uaPreview.Set(a.uaPreviewResult)
						})
						action.Button(tr("重置"), action.ButtonProps{
							Variant: action.Text,
							Size:    theme.Small,
						}).OnClick(func() {
							a.settingsCommit(st, func() {
								a.settings.customUserAgent = defaultPlatformUserAgent()
								a.uaPreviewResult = ""
							})
							st.uaPreview.Set("")
						})
					})
					ui.Show(func() bool { return st.uaPreview.Get() != "" }, func() {
						ui.Text(func() string { return st.uaPreview.Get() }).Style(s.FontSize(11.5), lobeDescriptionColor())
					})
				})
			})
			uaField.Description(tr("支持 (a|b)、[0-9]{4}、RANDOM(8)"))
			uaField.Error(func() string {
				if err := netx.ValidateUAExpr(st.customUA.Get()); err != nil {
					return err.Error()
				}
				return ""
			})
			uaField.Style(s.Width(s.Fill))

			ui.Field(st.trs("增强投屏 User-Agent"), func() {
				in := lobeInput(st.castUA, staticStr(defaultCastUserAgent), staticBool(false), staticBool(false))
				in.Label(st.trs("增强投屏 User-Agent"))
				in.OnChange(func() {
					a.settingsCommit(st, func() { a.settings.castUserAgent = st.castUA.Peek() })
				})
				in.Style(s.Width(s.Fill))
			}).Style(s.Width(s.Fill))
			ui.Field(st.trs("自定义全局 Header"), func() {
				area := lobeTextArea(st.customHeaders, tr("每行一条 Name=Value"), 2, 5, staticBool(false), staticBool(false))
				area.Label(st.trs("自定义全局 Header"))
				area.OnChange(func() {
					a.settingsCommit(st, func() { a.settings.customHTTPHeaders = st.customHeaders.Peek() })
				})
				area.Style(s.Width(s.Fill))
			}).Style(s.Width(s.Fill))
		})
	})

	lobeSettingsGroup(tr("预览图"), func() {
		hint := func() string {
			return fmt.Sprintf("0–%d · %s", preview.MaxConcurrency, st.trs("-1 表示不限"))
		}
		lobeSettingsRow(tr("并发数量"), hint, false, func() {
			lobeNumberInput(st.previewConcurrency, -1, preview.MaxConcurrency, 1, staticBool(false), func(v float64) {
				a.settingsCommit(st, func() { a.settings.previewConcurrency = v })
			})
		})
		lobeSettingsRow(tr("超时时间（秒）"), tr("单次预览图截取与测速探测的超时上限"), true, func() {
			lobeNumberInput(st.previewTimeout, 1, 99, 1, staticBool(false), func(v float64) {
				a.settingsCommit(st, func() { a.settings.previewTimeout = v })
			})
		})
	})

	lobeSettingsGroup(tr("网络"), func() {
		lobeSettingsRow(tr("当前网络类型"), tr("检测当前设备的 IPv4 / IPv6 网络连通环境"), false, func() {
			ui.DynamicOn(st.w.settings.opsRev.Get, func(uint64) {
				lobeTag(st.trs(a.netStatus.DisplayName()), display.TagInfo, display.TagFilled)
			})
			action.Button(tr("重新检测"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).OnClick(func() {
				probes.invalidateLANIP()
				if a.hasDispatcher() {
					a.refreshNetworkStatusAsync()
				} else {
					a.netStatus = netx.DetectNetworkStatus()
				}
				st.bumpOps()
			})
		})
		lobeSettingsSwitchRow("set-sys-proxy", tr("系统 HTTP 代理"), tr("自动读取并使用操作系统配置的 HTTP 代理"), st.useSystemProxy, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.useSystemHTTPProxy = v })
			a.syncManagedHTTPClient()
			a.syncSubtitleTranslator()
		})
		lobeSettingsSwitchRow("set-rtsp-redir", tr("RTSP 重定向检测"), tr("自动跟随 RTSP 301/302 重定向目标地址"), st.rtspRedirect, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.rtspRedirect = v })
		})
		lobeSettingsSwitchRow("set-rtsp-tcp", tr("RTSP over TCP"), tr("强制使用 TCP 传输 RTSP 流以减少花屏丢包"), st.rtspOverTCP, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.rtspOverTCP = v })
		})
		// APTV Ch. 1.5 puts 组播 FCC 优化 under 高级 rather than 实验室.
		lobeSettingsSwitchRow("set-fcc", tr("组播 FCC 优化"), tr("加速 RTP/UDP 组播流起播"), st.optimizeMulticast, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.optimizeMulticast = v })
		})
	})

	// Consolidated Proxy management section matching real APTV (17-advanced-bottom.png).
	lobeSettingsGroup(tr("代理"), func() {
		// APTV Ch. 13.1 selectProxyId: pick a saved named proxy as the global proxy.
		// Selecting one arms 使用全局自定义代理 and resolves its type/address below.
		lobeSettingsRow(tr("全局代理线路"), tr("从命名代理中选择全局代理"), false, func() {
			lobeSelectOptions(st.selectProxyID, func() []field.SelectOption {
				proxies := st.w.settings.userProxies.Get()
				opts := make([]field.SelectOption, 0, len(proxies)+1)
				opts = append(opts, field.SelectOption{Value: "", Label: st.trs("不使用命名代理")})
				for _, p := range proxies {
					opts = append(opts, field.SelectOption{Value: p.ID, Label: p.DisplayName()})
				}
				return opts
			}, 164, staticBool(false), func(cur string) {
				a.settingsCommit(st, func() {
					prevSelected := a.settings.selectProxyID
					a.settings.selectProxyID = cur
					if cur != "" {
						a.settings.useCustomProxy = true
						a.applySelectProxySetting()
					} else if prevSelected != "" {
						// Dropping the selected named proxy clears its resolved address instead
						// of leaving the old server active under manual mode.
						a.settings.useCustomProxy = false
						a.settings.customProxyAddr = ""
					}
				})
				a.closePooledProxyClients(false)
				a.syncManagedHTTPClient()
				a.syncSubtitleTranslator()
			})
		})
		lobeSettingsSwitchRow("set-custom-proxy", tr("使用全局自定义代理"), tr("为订阅更新、预览与播流启用自定义代理"), st.useCustomProxy, true, func(v bool) {
			a.settingsCommit(st, func() {
				a.settings.useCustomProxy = v
				if v {
					a.applySelectProxySetting()
				}
			})
			a.closePooledProxyClients(false)
			a.syncManagedHTTPClient()
			a.syncSubtitleTranslator()
		})
		ui.Show(func() bool { return st.useCustomProxy.Get() && st.selectProxyID.Get() != "" }, func() {
			ui.DynamicOn(func() settingsProxySummaryKey {
				return settingsProxySummaryKey{Rev: st.proxyRev.Get(), ID: st.selectProxyID.Get()}
			}, func(key settingsProxySummaryKey) {
				// A named line owns the address: show host:port read-only (never expose raw
				// credentials in Settings text). The key carries the selected ID so a new
				// pick immediately redraws this summary.
				if p, ok := a.userProxyByID(key.ID); ok {
					pType := normalizeUserProxyType(p.Type)
					scheme := strings.ToLower(pType)
					displayAddr := scheme + "://" + net.JoinHostPort(strings.Trim(strings.TrimSpace(p.Host), "[]"), strings.TrimSpace(p.Port))
					ui.Column().Style(s.Width(s.Fill), s.Padding(0, 14, 12, 14), s.Gap(6)).Children(func() {
						ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
							lobeTag(pType, display.TagInfo, display.TagFilled)
							ui.Text(displayAddr).Style(s.FontSize(12), lobeSecondaryColor(), s.MinWidth(0), s.Shrink(1), s.SingleLine(true))
							if strings.TrimSpace(p.Username) != "" || strings.TrimSpace(p.Password) != "" {
								lobeTag(st.trs("已认证"), "", display.TagFilled)
							}
						})
					})
				}
			})
		})
		ui.Show(func() bool { return st.useCustomProxy.Get() && st.selectProxyID.Get() == "" }, func() {
			customProxyErr := func() string {
				tmpl, args := settingsProxyAddrUIValidation(st.customProxyType.Get(), st.customProxyAddr.Get())
				return st.formatValidationMsg(tmpl, args)
			}
			ui.Column().Style(s.Width(s.Fill), s.Padding(0, 14, 12, 14), s.Gap(6)).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
					lobeSelectString(st.customProxyType, staticStrings(supportedUserProxyTypes), 120, staticBool(false), func(v string) {
						prevType, prevAddr := a.settings.customProxyType, a.settings.customProxyAddr
						a.settingsCommit(st, func() { a.settings.customProxyType = v })
						if prevType != a.settings.customProxyType || prevAddr != a.settings.customProxyAddr {
							a.closePooledProxyClients(false)
							a.syncManagedHTTPClient()
							a.syncSubtitleTranslator()
						}
					})
					ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
						in := lobeInput(st.customProxyAddr, staticStr("host:port"), staticBool(false), func() bool {
							return customProxyErr() != ""
						})
						in.Label(st.trs("代理地址"))
						in.OnChange(func() {
							// Only a valid address reaches the committed model; an
							// invalid in-progress edit stays in the draft input.
							st.applyCustomProxyAddrDraft()
						})
						in.Style(s.Width(s.Fill))
					})
				})
				ui.Show(func() bool { return customProxyErr() != "" }, func() {
					ui.Text(func() string { return customProxyErr() }).Style(s.FontSize(11.5), lobeErrorColor())
				})
			})
		})

		lobeSettingsRow(tr("命名代理服务器"), tr("可供单个配置单独绑定"), true, func() {
			action.Button(tr("+ 添加代理"), action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).OnClick(func() {
				a.openNewProxySheet()
				st.project()
				a.publishUI(changeSettings)
			})
		})

		ui.DynamicOn(func() settingsProxyListKey {
			_ = st.w.settings.opsRev.Get() // re-key on probe ticks without rebuilding on each
			var results strings.Builder
			for _, p := range a.userProxies {
				results.WriteString(p.ID)
				results.WriteByte(0)
				results.WriteString(a.proxyTestResults[p.ID])
				if a.proxyTestErrors[p.ID] {
					results.WriteByte('1')
				} else {
					results.WriteByte('0')
				}
			}
			return settingsProxyListKey{Rev: st.proxyRev.Get(), Results: results.String()}
		}, func(settingsProxyListKey) {
			for _, p := range a.userProxies {
				proxy := p
				layout.Divider(layout.DividerProps{})
				ui.Row().Key("uproxy-row-"+proxy.ID).Style(s.Width(s.Fill), s.Padding(9, 14), s.Align(s.Center), s.Gap(8)).Children(func() {
					ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
						ui.Row().Style(s.Width(s.Fill), s.MinWidth(0), s.Align(s.Center), s.Gap(6)).Children(func() {
							ui.Text(proxy.DisplayName()).Style(s.FontSize(13), s.FontWeight(s.Medium), lobeBodyColor(), s.MinWidth(0), s.Shrink(1), s.SingleLine(true))
							lobeTag(normalizeUserProxyType(proxy.Type), display.TagInfo, display.TagFilled)
						})
						// The test result rides beside host:port on the metadata line, shrinking
						// and eliding instead of pushing the row past a narrow window (Agy #2 P2-7).
						ui.Row().Style(s.Width(s.Fill), s.MinWidth(0), s.Align(s.Center), s.Gap(6)).Children(func() {
							ui.Text(net.JoinHostPort(strings.Trim(strings.TrimSpace(proxy.Host), "[]"), strings.TrimSpace(proxy.Port))).
								Style(s.FontSize(11), lobeDescriptionColor(), s.MinWidth(0), s.Shrink(1), s.SingleLine(true))
							if res := a.proxyTestResults[proxy.ID]; res != "" {
								resColor := lobeDescriptionColor()
								if a.proxyTestErrors[proxy.ID] {
									resColor = lobeErrorColor()
								}
								ui.Text(res).Style(s.FontSize(11), resColor, s.MinWidth(0), s.Shrink(1), s.SingleLine(true))
							}
						})
					})
					action.Button(tr("测速"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Disabled(func() bool { return a.proxyTesting[proxy.ID] }).OnClick(func() {
						a.testUserProxyAsync(proxy)
					})
					action.Button(tr("编辑"), action.ButtonProps{
						Variant: action.Filled,
						Size:    theme.Small,
					}).OnClick(func() {
						proxyEditorOriginals.Store(a, proxy)
						a.proxyEditID = proxy.ID
						a.proxyEditCanonical = true
						a.proxyFormName = proxy.Name
						a.proxyFormType = normalizeUserProxyType(proxy.Type)
						a.proxyFormHost = proxy.Host
						a.proxyFormPort = proxy.Port
						a.proxyFormUser = proxy.Username
						a.proxyFormPass = proxy.Password
						a.proxyFormErr = ""
						a.settingsSubSheet = "proxy"
						st.project()
						a.publishUI(changeSettings)
					})
					action.Button(tr("删除"), action.ButtonProps{
						Variant: action.Text,
						Size:    theme.Small,
					}).Style(lobeErrorColor()).OnClick(func() {
						a.requestDeleteUserProxy(proxy.ID)
						st.project()
						a.publishUI(changeSettings)
					})
				})
			}
		})
	})

	lobeSettingsGroup(tr("DLNA 投屏接收端"), func() {
		ui.DynamicOn(st.w.settings.opsRev.Get, func(uint64) {
			dlnaDesc := a.dlnaRecvErr
			recvBusy := a.dlnaRecvTransitioning()
			switch {
			case recvBusy:
				dlnaDesc = st.trs("正在切换投屏接收状态…")
			case dlnaDesc == "":
				dlnaDesc = st.trs("允许同局域网设备向 饼干TV 投屏播放")
			}
			row := ui.Row()
			row.Key("set-dlna-recv-row")
			row.Style(s.Width(s.Fill), s.Padding(11, 14), s.Align(s.Center), s.Gap(12))
			if !recvBusy {
				row.Style(s.Hover(s.Background(s.Palette.SurfaceHover)))
			}
			row.Disabled(recvBusy)
			row.Children(func() {
				lblBtn := ui.ButtonBase()
				lblBtn.Key("set-dlna-recv-row-lbl")
				lblBtn.Style(s.Grow(1), s.MinWidth(0), s.Align(s.Start), s.Gap(2), s.Cursor(s.CursorPointer))
				lblBtn.TabStop(false)
				lblBtn.Label(st.trs("本机投屏接收"))
				lblBtn.Disabled(recvBusy)
				lblBtn.OnClick(func() {
					if recvBusy {
						return
					}
					probes.invalidateLANIP()
					a.toggleDLNAReceiverFromSettings()
					st.bumpOps()
				})
				lblBtn.Children(func() {
					ui.Text(st.trs("本机投屏接收")).Style(s.FontSize(13.5), s.FontWeight(s.Medium), lobeBodyColor(), s.SingleLine(true))
					if dlnaDesc != "" {
						ui.Text(dlnaDesc).Style(s.FontSize(11.5), lobeDescriptionColor())
					}
				})
				ui.Row().Style(s.Align(s.Center), s.Gap(8), s.NoShrink(true)).Children(func() {
					if a.dlnaRecvRunning {
						lobeTag(st.trs("监听 ")+a.dlnaRecvAddr, display.TagSuccess, display.TagFilled)
					}
					sw := choice.Switch(st.dlnaRecvOn, choice.SwitchProps{Label: st.trs("开启本机投屏接收")})
					sw.Disabled(recvBusy)
					sw.OnChange(func() {
						probes.invalidateLANIP()
						if st.dlnaRecvOn.Peek() {
							a.startDLNAReceiverFromSettings()
						} else {
							a.stopDLNAReceiverFromSettings()
						}
						st.bumpOps()
					})
				})
			})
		})
		// APTV Ch. 9.3: the receiver page names the advertised renderer, its LAN address,
		// and tells the sender to join the same LAN.
		ui.DynamicOn(st.w.settings.opsRev.Get, func(uint64) {
			recvName := "饼干TV 桌面播放器"
			if a.dlnaRecv != nil {
				if n := strings.TrimSpace(a.dlnaRecv.FriendlyName); n != "" {
					recvName = n
				}
			}
			lobeSettingsRow(tr("投屏设备名称"), tr("手机或电脑在投屏列表里看到的名称"), true, func() {
				lobeTag(recvName, display.TagInfo, display.TagFilled)
			})
			lanAddr := "--"
			if port := dlnaReceiverPort(a.dlnaRecvAddr); port != "" {
				if ip := probes.localLANIPv4(time.Now()); ip != "" {
					lanAddr = net.JoinHostPort(ip, port)
				}
			}
			lobeSettingsRow(tr("局域网地址"), tr("将手机或电脑与本机连接到同一局域网"), true, func() {
				ui.Text(lanAddr).Style(s.FontSize(12), lobeSecondaryColor(), s.SingleLine(true))
			})
		})
	})
}

// settingsProxyListKey remakes the named-proxy rows only when the list or a
// row's test result changed. The external publication epoch is read so probe
// ticks re-evaluate the key, but it is not part of it: an unrelated ops tick
// leaves the rows (and any focus inside them) alone.
type settingsProxyListKey struct {
	Rev     uint64
	Results string
}

// settingsProxySummaryKey remakes the selected named line's host:port summary
// when the proxy list or the current selection changes.
type settingsProxySummaryKey struct {
	Rev uint64
	ID  string
}

// settingsCacheStatsKey remakes the cache cards only when a stat really moved.
type settingsCacheStatsKey struct {
	ThumbFiles, EPGFiles, LogoFiles int
	ThumbBytes, EPGBytes, LogoBytes int64
	Entries                         string
}

// staticStrings returns an options function over a fixed list.
func staticStrings(values []string) func() []string {
	return func() []string { return values }
}
func previewUserAgentValue(raw string) (string, error) {
	if err := netx.ValidateUAExpr(raw); err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !netx.HasUAExpressionSyntax(trimmed) {
		return trimmed, nil
	}
	return netx.EvaluateUAExpr(trimmed, nil, netx.DefaultMaxUAOutputLen)
}

func subtitleTestErrorText(lang string, err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return i18n.T(lang, "连接超时")
	}
	var providerErr *subtitle.TranslationRequestError
	if errors.As(err, &providerErr) {
		switch providerErr.Code {
		case subtitle.TransErrTimeout:
			return i18n.T(lang, "连接超时")
		case subtitle.TransErrNetworkError:
			return i18n.T(lang, "无法连接到服务器")
		case subtitle.TransErrInvalidResponse:
			return i18n.T(lang, "服务器返回了无效的 HTTP 响应")
		}
		if providerErr.StatusCode > 0 {
			return i18n.Tf(lang, "服务器返回 HTTP %d", providerErr.StatusCode)
		}
	}
	return i18n.T(lang, "翻译服务检测失败")
}

func (a *app) testSubtitleTranslationAsync() {
	if a.subTestBusy {
		return
	}
	a.subTestGen++
	gen := a.subTestGen
	a.subTestBusy = true
	a.subTestErr = ""
	a.subTestResult = ""
	a.publishUI(changeSettings)
	if !a.hasDispatcher() {
		a.subTestBusy = false
		return
	}
	// Build a standalone translator from the current settings so testing the
	// connection never resets the active playback translator's cache, bumps its
	// generation, or wipes visible live/sidecar caption translations.
	trc := a.newIsolatedSubtitleTranslator()
	lang := a.settings.language
	go func() {
		defer trc.Close()
		ctx, cancel := context.WithTimeout(a.baseContext(), 12*time.Second)
		defer cancel()
		lat, sample, err := trc.TestConnection(ctx)
		a.dispatchUI(changeSettings, func() {
			if a.subTestGen != gen {
				return
			}
			a.subTestBusy = false
			if err != nil {
				a.subTestErr = scrubNoticeCredentials(subtitleTestErrorText(lang, err))
				a.setNotice(a.subTestErr, true)
			} else {
				a.subTestResult = fmt.Sprintf(i18n.T(lang, "连接成功，耗时 %.2f 秒"), lat.Seconds())
				if strings.TrimSpace(sample) != "" {
					a.subTestResult += " · " + fmt.Sprintf(i18n.T(lang, "示例译文：%s"), sample)
				}
				a.setNotice(i18n.T(lang, "翻译服务检测通过"), false)
			}
		})
	}()
}

func (a *app) asrDownloadHTTPClient() (*http.Client, error) {
	baseClient, err := a.effectiveHTTPClient()
	if err != nil {
		return nil, err
	}
	// Clone client with Timeout=0 so the 10-minute download context governs large ASR archives
	// instead of the 15-second metadata client timeout.
	dlClient := *baseClient
	dlClient.Timeout = 0
	return &dlClient, nil
}

func (a *app) cancelASRModelDownload() {
	if v, ok := asrDownloadCancels.LoadAndDelete(a); ok {
		if h, ok := v.(*asrDownloadHandle); ok && h != nil && h.cancel != nil {
			h.cancel()
			a.setWindowProgress(winScopeSettings, 0, mygo.ProgressNone)
		}
	}
}

// dedicatedSettingsWindow returns the live dedicated Settings window, if one
// is open. Unlike settingsWindow it never falls back to the main window, which
// exists for dialog parents but carries no Settings task.
func (a *app) dedicatedSettingsWindow() *mygo.Window {
	a.dispatchMu.RLock()
	fn := a.settingsWinFn
	a.dispatchMu.RUnlock()
	if fn == nil {
		return nil
	}
	if win := fn(); win != nil && !win.IsDestroyed() {
		return win
	}
	return nil
}

// setSettingsWindowProgress applies taskbar/Dock progress for a Settings-window
// task only while that window itself exists to carry it. Closing Settings
// clears its progress; a later download tick must not re-light the app icon
// through settingsWindow's main-window fallback.
func (a *app) setSettingsWindowProgress(value float64, state mygo.ProgressState) {
	if a.dedicatedSettingsWindow() == nil {
		return
	}
	a.setWindowProgress(winScopeSettings, value, state)
}

func (a *app) downloadASRModelAsync(target subtitle.ASRModelSpec, force bool) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if a.asrDownloading || a.asrDeleteRunning() || !a.hasDispatcher() {
		return
	}
	if target.Installed && !force {
		a.asrDownloadMsg = tr("模型已安装：") + target.LocalPath
		a.publishUI(changeSettings)
		return
	}
	dlClient, err := a.asrDownloadHTTPClient()
	if err != nil {
		a.asrDownloadMsg = tr("代理配置错误：") + err.Error()
		a.publishUI(changeSettings)
		return
	}
	a.asrDownloading = true
	a.setASRDownloadProgress(0, false)
	a.setWindowProgress(winScopeSettings, 0, mygo.ProgressIndeterminate)
	a.asrDownloadMsg = tr("正在下载并校验模型 ") + target.Name + "..."
	// Publish after every status field is in place so the sheet's first frame
	// shows the busy row with its message and spinner, never an empty state.
	a.publishUI(changeSettings)
	lang := a.settings.language
	ctx, cancel := context.WithTimeout(a.baseContext(), 10*time.Minute)
	handle := &asrDownloadHandle{
		id:     asrDownloadSeq.Add(1),
		cancel: cancel,
	}
	asrDownloadCancels.Store(a, handle)
	var offClose func()
	if win := a.dedicatedSettingsWindow(); win != nil {
		var offMu sync.Mutex
		var rawOff func()
		offClose = sync.OnceFunc(func() {
			offMu.Lock()
			fn := rawOff
			offMu.Unlock()
			if fn != nil {
				fn()
			}
		})
		offMu.Lock()
		rawOff = win.OnClose(func(*mygo.CloseEvent) {
			offClose()
			a.setWindowProgress(winScopeSettings, 0, mygo.ProgressNone)
		})
		offMu.Unlock()
	}
	done := a.beginShutdownWorker()
	go func() {
		defer done()
		defer func() {
			if offClose != nil {
				offClose()
			}
			asrDownloadCancels.CompareAndDelete(a, handle)
			cancel()
		}()
		var lastReport time.Time
		dir, dlErr := subtitle.DownloadASRModelWithProgress(ctx, dlClient, target, "", func(p subtitle.ASRDownloadProgress) {
			now := time.Now()
			if p.Status == subtitle.ASRStatusDownloading && now.Sub(lastReport) < 200*time.Millisecond {
				return
			}
			lastReport = now
			var msg string
			var pct float32
			var known bool
			switch p.Status {
			case subtitle.ASRStatusDownloading:
				if p.BytesTotal > 0 {
					pct = float32(p.Fraction * 100)
					known = true
					pctInt := int(p.Fraction*100 + 0.5)
					msg = fmt.Sprintf("%s%s (%d%% · %s / %s)", i18n.T(lang, "正在下载并校验模型 "), target.Name, pctInt, formatByteSize(p.BytesDone), formatByteSize(p.BytesTotal))
				} else if p.BytesDone > 0 {
					msg = fmt.Sprintf("%s%s (%s)", i18n.T(lang, "正在下载并校验模型 "), target.Name, formatByteSize(p.BytesDone))
				}
			case subtitle.ASRStatusExtracting:
				pct = 100
				known = true
				msg = i18n.T(lang, "正在解压并校验模型 ") + target.Name + "..."
			}
			if msg == "" {
				return
			}
			a.dispatchUI(changeSettings, func() {
				if active, _ := asrDownloadCancels.Load(a); !a.asrDownloading || active != handle {
					return
				}
				a.asrDownloadMsg = msg
				a.setASRDownloadProgress(pct, known)
				if known {
					a.setSettingsWindowProgress(float64(pct)/100, mygo.ProgressNormal)
				} else {
					a.setSettingsWindowProgress(0, mygo.ProgressIndeterminate)
				}
			})
		})
		// Clear this job's cancel handle before notifying the UI so a newly started
		// download can never have its handle erased by the finishing goroutine.
		asrDownloadCancels.CompareAndDelete(a, handle)
		a.dispatchUI(changeSettings, func() {
			if offClose != nil {
				offClose()
			}
			a.asrDownloading = false
			a.setASRDownloadProgress(0, false)
			a.setWindowProgress(winScopeSettings, 0, mygo.ProgressNone)
			if dlErr != nil {
				if errors.Is(dlErr, context.Canceled) {
					a.asrDownloadMsg = i18n.T(lang, "已取消模型下载")
					a.setNotice(i18n.T(lang, "已取消模型下载"), false)
					return
				}
				a.asrDownloadMsg = i18n.T(lang, "下载失败：") + dlErr.Error()
				a.setNotice(i18n.T(lang, "ASR 模型下载失败：")+dlErr.Error(), true)
			} else {
				// A finished download changes the local catalog: every open Settings window
				// must show the model installed on its next frame, not in five seconds (Agy #2 P0-7).
				asrCatalogRev.Add(1)
				a.asrDownloadMsg = i18n.T(lang, "模型已安装至：") + dir
				a.setNotice(i18n.T(lang, "ASR 语音模型下载完成"), false)
			}
		})
	}()
}

func asrDisplayNameForID(id string) string {
	switch id {
	case "mandarin":
		return "中文流式"
	case "english":
		return "英语流式"
	case "cantonese":
		return "粤语"
	case "japanese":
		return "日语"
	case "korean":
		return "韩语"
	case "spanish":
		return "西班牙语"
	case "german":
		return "德语"
	case "french":
		return "法语"
	case "punctuation":
		return "标点恢复"
	default:
		return id
	}
}

func (a *app) renderAPTVSettingsAI(st *settingsState) {
	tr := st.tr

	lobeSettingsGroup(tr("AI 字幕"), func() {
		ui.DynamicOn(st.w.settings.opsRev.Get, func(uint64) {
			asrModels := st.probes.asrModels(time.Now(), asrCatalogRev.Load())
			installedCount := 0
			for _, m := range asrModels {
				if m.Installed {
					installedCount++
				}
			}
			// Before the first async catalog scan publishes, asrModels is empty. Using its
			// length as the denominator would flash "已安装 0 / 0 个本地模型"; the builtin
			// catalog size needs no disk I/O and is the real denominator (BUG-040).
			asrModelTotal := len(asrModels)
			if asrModelTotal == 0 {
				asrModelTotal = len(subtitle.BuiltinASRModelIDs())
			}
			lobeSettingsLinkRow("ai-open-models", tr("语音识别模型"),
				func() string {
					return fmt.Sprintf(st.trs("已安装 %d / %d 个本地模型"), installedCount, asrModelTotal)
				}, func() string {
					st.w.settings.values.Get()
					return st.trs(a.settings.asrModelName)
				}, false, func() {
					st.openSubSheet("asr")
				})
		})
		lobeSettingsLinkRow("ai-open-style", tr("字幕样式"),
			func() string {
				return fmt.Sprintf(st.trs("主字号 %.0f · 原文 %.0f"), st.subMainSize.Get(), st.subOrigSize.Get())
			}, staticStr(""), true, func() {
				st.openSubSheet("substyle")
			})
		lobeSettingsRow(tr("字幕显示模式"), tr("实时逐字 / 平滑补全 / 稳定整句"), true, func() {
			// Persisted values: 实时模式 / 平滑模式 / 稳定模式.
			lobeSelectTranslated(st, st.subDisplayMode, []string{"实时模式", "平滑模式", "稳定模式"}, 156, staticBool(false), func(v string) {
				a.settingsCommit(st, func() { a.settings.subDisplayMode = v })
			})
		})
		lobeSettingsSwitchRowWithLabel("set-sub-punct", tr("标点恢复"), tr("为识别结果自动补全标点，需下载标点模型"), tr("切换标点恢复"), st.subPunctuation, true, staticBool(false), func(v bool) {
			a.settingsCommit(st, func() { a.settings.enableSubPunctuation = v })
		})
		lobeSettingsSwitchRow("set-ai-auto", tr("起播自动开启实时字幕"), tr("打开频道时自动启动本地语音识别字幕"), st.autoRealtimeSubtitle, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.autoRealtimeSubtitle = v })
		})
	})

	lobeSettingsGroup(tr("实时翻译"), func() {
		lobeSettingsSwitchRow("set-ai-trans", tr("启用字幕翻译"), tr("将实时识别或内嵌字幕自动翻译为目标语言"), st.enableSubTranslation, false, func(v bool) {
			a.settingsCommit(st, func() { a.settings.enableSubTranslation = v })
		})
		lobeSettingsSwitchRow("set-ai-valid", tr("有效性自动检测"), tr("翻译异常时在字幕区域提示"), st.validateTranslation, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.validateTranslation = v })
		})
		lobeSettingsRow(tr("目标语言"), tr("字幕翻译输出的目标语言"), true, func() {
			// The legacy 繁體中文 value was normalized when the window mounted, so the
			// picker never shows a value it cannot hold (Agy #2 P2-5).
			lobeSelectString(st.subTargetLang, staticStrings(subtitleTargetLanguageOptions), 176, func() bool {
				return !st.enableSubTranslation.Get()
			}, func(v string) {
				a.settingsCommit(st, func() { a.settings.subTargetLang = v })
			})
		})
		lobeSettingsRow(tr("翻译模式"), tr("选择同时显示双语或仅显示翻译结果"), true, func() {
			lobeSelectTranslated(st, st.subTranslationMode, []string{"双语", "仅译文"}, 156, func() bool {
				return !st.enableSubTranslation.Get()
			}, func(v string) {
				a.settingsCommit(st, func() { a.settings.subTranslationMode = v })
			})
		})
		lobeSettingsLinkRow("ai-open-translator", tr("翻译服务配置"), tr("配置服务商凭据并检测连通性"), func() string {
			st.w.settings.values.Get()
			return st.trs(a.settings.subProvider)
		}, true, func() {
			st.openSubSheet("translator")
		})
	})
}
func (a *app) renderAPTVSettingsLab(st *settingsState) {
	tr := st.tr
	// APTV Ch. 10.5: the Laboratory category is explicitly labelled as unfinished
	// features offered only for early testing.
	feedback.Alert(tr("暂未完成的新功能，仅为尝鲜使用"), feedback.AlertProps{Type: feedback.Warning})
	// Matches real APTV 19-lab.png: HLS preselection, PLTV->TVOD, HomePod, floating player, scanner.
	lobeSettingsGroup(tr("实验性功能"), func() {
		lobeSettingsSwitchRow("set-hls-pre", tr("多码率 HLS 起播预选"), tr("根据首选清晰度预先挑选 HLS 码流"), st.hlsVariantPreselect, false, func(v bool) {
			a.settingsCommit(st, func() { a.settings.hlsVariantPreselect = v })
		})
		lobeSettingsSwitchRow("set-pltv-tvod", tr("回看地址 PLTV 替换为 TVOD"), staticStr(""), st.lookBackReplaceTVOD, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.lookBackReplacePLTV = v })
		})
		// APTV Ch. 1.5 keeps HomePod 模式 in 实验室.
		lobeSettingsSwitchRowWithLabel("set-homepod", tr("HomePod 模式"), tr("音频偏移 -200ms 补偿无线延迟"), tr("切换 HomePod 模式"), st.homePodMode, true, staticBool(false), func(v bool) {
			a.settingsCommit(st, func() { a.settings.homePodMode = v })
		})
		lobeSettingsSwitchRow("set-lab-float", tr("悬浮播放样式"), tr("打开播放器时默认窗口置顶"), st.floatPlayer, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.floatPlayer = v })
		})
		lobeSettingsRow(tr("扫源工具"), staticStr(""), true, func() {
			action.Button(tr("打开扫源"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).OnClick(func() {
				if !a.hasScanWindow() {
					a.focusMainWindow()
				}
				a.openScanModal()
			})
		})
	})

	// Multi-view split screen (APTV Ch. 13.2): default layout and the split window entry.
	lobeSettingsGroup(tr("多画面分屏"), func() {
		lobeSettingsRow(tr("分屏默认布局"), staticStr(""), false, func() {
			// Toolbar order: 2 tiles, 1+3, 2x2, 3x2 and 3x3. splitLayoutLabels
			// carries the same order as splitLayoutModes, so the picker can never
			// drift from the toolbar switcher. Bound to the projected setting so
			// Reset All and a backup restore move the picker with the model.
			lobeSelectOptions(st.splitLayoutMode, func() []field.SelectOption {
				opts := make([]field.SelectOption, 0, len(splitLayoutModes))
				for i, mode := range splitLayoutModes {
					opts = append(opts, field.SelectOption{Value: mode, Label: st.trs(splitLayoutLabels[i])})
				}
				return opts
			}, 176, staticBool(false), func(mode string) {
				a.settingsCommit(st, func() { a.settings.splitLayoutMode = mode })
			})
		})
		lobeSettingsRow(tr("多屏分屏"), tr("同时观看多个频道"), true, func() {
			action.Button(tr("打开多屏分屏"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).OnClick(func() {
				a.openSplitWindow()
			})
		})
		lobeSettingsRow(tr("内置嗅探浏览器"), tr("打开内置浏览器抓取可播放地址"), true, func() {
			action.Button(tr("打开内置嗅探浏览器"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).OnClick(func() {
				a.openBrowserWindow()
			})
		})
	})
}

type aboutOpenSourceItem struct {
	name    string
	license string
	role    string
	url     string
}

var aboutOpenSourceCredits = []aboutOpenSourceItem{
	{"MyGo", "MIT", "跨平台 GPU 渲染与原生桌面 UI 框架", "https://github.com/egoist/mygo"},
	{"Lobe MyGo", "MIT", "现代化桌面设计系统与组件库", "https://github.com/lobehub/lobe-mygo"},
	{"KSPlayer", "GPL-3.0", "macOS 原生硬件解码与流媒体播放引擎", "https://github.com/kingslay/KSPlayer"},
	{"FFmpegKit", "GPL-3.0", "macOS KSPlayer 集成的 FFmpeg 原生框架封装", "https://github.com/kingslay/FFmpegKit"},
	{"FFmpeg", "LGPL-2.1+ / GPL", "音视频转封装、预览截图、字幕提取与滤镜工具", "https://ffmpeg.org"},
	{"mpv / libmpv", "GPL-2.0 / LGPL-2.1", "Windows 与 Linux 平台原生硬件播放引擎", "https://mpv.io"},
	{"sherpa-onnx", "Apache-2.0", "本地离线与流式语音识别及标点恢复引擎", "https://github.com/k2-fsa/sherpa-onnx"},
	{"go-sqlite3 (WASM)", "MIT", "零 CGO 嵌入式 SQLite 本地数据库引擎", "https://github.com/ncruces/go-sqlite3"},
	{"MoeGo", "MIT", "高性能 JSON 序列化与基础工具库", "https://github.com/MoeForge/moego"},
	{"purego", "Apache-2.0", "零 CGO 动态库调用桥接层", "https://github.com/ebitengine/purego"},
	{"klauspost/compress", "BSD-3-Clause", "EPG 与数据流高性能压缩解压库", "https://github.com/klauspost/compress"},
	{"chardet", "MIT", "播放列表与字幕文本字符编码自动检测", "https://github.com/wlynxg/chardet"},
	{"Lucide Icons", "ISC", "开源矢量界面图标集", "https://lucide.dev"},
}

func aboutEngineLabel() string {
	if runtime.GOOS == "darwin" {
		return "KSPlayer · AVPlayer"
	}
	return "libmpv · FFmpeg"
}

func settingsAppVersion() string {
	// Desktop initialization sets an override on mygo.App. A zero-value Application
	// reads the packaged version without that override.
	var packaged mygo.Application
	version := packaged.Version()
	if version == "" {
		version = mygo.App.Version()
	}
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	switch strings.ToLower(version) {
	case "", "dev", "devel", "(devel)":
		return desktopAppVersion
	}
	return version
}

func (a *app) renderAPTVSettingsAbout(st *settingsState) {
	c := ui.Current()
	tr := st.tr
	version := "v" + settingsAppVersion()

	// Centered Apple-native hero card: real app icon, wordmark, concise tagline, and version badge.
	layout.Block(layout.BlockProps{Variant: layout.BlockOutlined}).Key("about-hero-card").
		Style(s.Width(s.Fill), theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusLG) }), s.Overflow(s.Clip)).
		Children(func() {
			ui.Column().Style(s.Width(s.Fill), s.Padding(24, 20, 20, 20), s.Align(s.Center), s.Gap(10)).Children(func() {
				if bmp := aboutAppIconBitmap(); bmp != nil {
					ui.Box().Key("about-app-icon").Style(s.Width(68), s.Height(68), s.Radius(16), s.Overflow(s.Clip),
						theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(s.BorderWidth(1), s.BorderColor(tk.BorderSecondary))
						})).Children(func() {
						img := ui.Image(bmp)
						img.Fit(ui.Cover)
						img.Style(s.Width(s.Fill), s.Height(s.Fill))
					})
				} else {
					ui.Box().Key("about-app-icon").Style(s.Width(68), s.Height(68), s.Radius(16), s.Align(s.Center), s.Justify(s.Center),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.Primary) })).Children(func() {
						ui.Icon(lucide.Tv()).Style(s.FontSize(32), theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.TextColor(tk.PrimaryForeground)
						}))
					})
				}
				ui.Column().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
					ui.Text(tr("饼干TV")).Style(s.FontSize(20), s.FontWeight(s.Bold), lobeHeadingColor())
					ui.Text(tr("跨平台原生桌面 IPTV 播放器")).Style(s.FontSize(12.5), lobeSecondaryColor())
				})
				ui.Row().Style(s.Wrap(true), s.Justify(s.Center), s.Align(s.Center), s.Gap(6), s.Margin(2, 0, 0, 0)).Children(func() {
					lobeTag(version, display.TagInfo, display.TagFilled)
				})
			})
		})

	lobeSettingsGroup(tr("关于 饼干TV"), func() {
		lobeSettingsRow(tr("版本更新"), tr("查看 饼干TV 的版本更新记录"), false, func() {
			action.Button(tr("检查更新"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Disabled(func() bool { return st.w.settings.updateCheckBusy.Get() }).OnClick(func() {
				a.startUpdateCheck()
			})
			action.Button(tr("更新日志"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).OnClick(func() {
				a.updateLogModalOpen = true
				st.w.settings.updateLogModalOpen.Set(true)
				a.publishUI(changeSettings)
			})
		})
		a.mountUpdateCheckStatus(st.w)
		lobeSettingsSwitchRow("about-check-updates-launch", tr("启动时自动检查更新"), tr("每 24 小时最多自动检查一次更新"), st.checkUpdatesOnLaunch, true, func(v bool) {
			a.settingsCommit(st, func() { a.settings.checkUpdatesOnLaunch = v })
		})
		lobeSettingsRow(tr("帮助与支持"), tr("首次使用、EPG、投屏与代理问题排查"), true, func() {
			action.Button(tr("常见问题 (FAQ)"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).OnClick(func() {
				a.faqModalOpen = true
				st.w.settings.faqModalOpen.Set(true)
				a.publishUI(changeSettings)
			})
		})
		lobeSettingsRow(tr("诊断信息"), tr("复制系统环境、播放引擎与版本信息用于反馈"), true, func() {
			// Built inside the copy callback so an async FFmpeg probe that lands
			// after this pane was built is reflected in what gets copied.
			action.CopyButton(func() string {
				ffmpegState := "not found"
				if st.probes.hasFFmpeg(time.Now()) {
					ffmpegState = "available"
				}
				return fmt.Sprintf(
					"饼干TV (Cookie TV / binggantv) %s\nPlatform: %s/%s\nRuntime: %s\nEngine: %s (Preferred: %s)\nFFmpeg: %s\nLanguage: %s\nAppearance: %s",
					version, runtime.GOOS, runtime.GOARCH, runtime.Version(),
					aboutEngineLabel(), a.settings.defaultPlayer,
					ffmpegState, a.settings.language, a.settings.appearance,
				)
			}, action.CopyButtonProps{
				Variant: action.ActionIconOutlined,
				Size:    theme.Small,
			})
		})
	})

	lobeSettingsGroup(tr("开源致谢"), func() {
		for i, item := range aboutOpenSourceCredits {
			if i > 0 {
				layout.Divider(layout.DividerProps{})
			}
			it := item
			ui.Row().Key("about-oss-"+it.name).Style(s.Width(s.Fill), s.Padding(10, 14), s.Align(s.Center), s.Gap(10)).Children(func() {
				ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(6)).Children(func() {
						ui.Text(it.name).Style(s.FontSize(13), s.FontWeight(s.Semibold), lobeBodyColor(), s.SingleLine(true))
						lobeTag(it.license, "", display.TagFilled)
					})
					ui.Text(tr(it.role)).Style(s.FontSize(11.5), lobeDescriptionColor())
				})
				action.Button(tr("主页"), action.ButtonProps{
					Variant: action.Text,
					Size:    theme.Small,
				}).OnClick(func() {
					c.OpenURL(it.url)
				})
			})
		}
	})
}

// renderAboutInfoModals shows the About page's release notes and self-help FAQ
// sheets. Widths are clamped to the window so they never clip on a narrow
// Settings window. Both dialogs mount directly (DialogBase builds its panel
// lazily): a backdrop/Escape dismissal only clears the open signal, and a
// Watch inside a Show branch would be disposed with that same change before
// it could mirror the dismissal into the app flags.
func (a *app) renderAboutInfoModals(st *settingsState) {
	tr := st.tr
	lang := func() string { return string(st.w.appearance.resolvedLang.Peek()) }

	lobeModalKeyed("modal-update-log", st.w.settings.updateLogModalOpen, func() {
		a.updateLogModalOpen = false
		a.publishUI(changeSettings)
	}, func() {
		version := settingsAppVersion()
		scrollMax := st.scrollMaxAttr(420, 200, 160)
		ui.Column().Style(st.sheetWidthAttr(560), s.Gap(12)).Children(func() {
			lobeModalHeader(tr("更新日志"), staticBool(false), "updatelog-close", tr("完成"), func() {
				a.updateLogModalOpen = false
				st.w.settings.updateLogModalOpen.Set(false)
				a.publishUI(changeSettings)
			})
			layout.ScrollArea(layout.ScrollAreaProps{}, func() {
				ui.Column().Style(s.Width(s.Fill), s.Gap(8), s.Padding(0, 2, 4, 2)).Children(func() {
					for i, release := range aboutReleases {
						if i > 0 {
							layout.Divider(layout.DividerProps{})
						}
						ui.Row().Key("updatelog-release-"+release.Version).Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
							ui.Text("v"+release.Version).Style(s.FontSize(14), s.FontWeight(s.Semibold), lobeHeadingColor())
							ui.Text(release.Date).Style(s.FontSize(11.5), lobeDescriptionColor())
							if release.Version == version {
								lobeTag(tr("当前版本"), display.TagInfo, display.TagFilled)
							}
						})
						for _, line := range aboutReleaseNotesForLanguage(release, lang()) {
							ui.Text("• "+line).Style(s.FontSize(12.5), lobeBodyColor())
						}
					}
				})
			}).Style(s.Width(s.Fill), scrollMax)
		})
	})

	lobeModalKeyed("modal-faq", st.w.settings.faqModalOpen, func() {
		a.faqModalOpen = false
		a.publishUI(changeSettings)
	}, func() {
		scrollMax := st.scrollMaxAttr(420, 200, 160)
		ui.Column().Style(st.sheetWidthAttr(600), s.Gap(12)).Children(func() {
			lobeModalHeader(tr("常见问题 (FAQ)"), staticBool(false), "faq-close", tr("完成"), func() {
				a.faqModalOpen = false
				st.w.settings.faqModalOpen.Set(false)
				a.publishUI(changeSettings)
			})
			layout.ScrollArea(layout.ScrollAreaProps{}, func() {
				ui.Column().Style(s.Width(s.Fill), s.Gap(12), s.Padding(0, 2, 4, 2)).Children(func() {
					for _, qa := range [][2]string{
						{"播放列表显示 0 个频道？", "检查订阅地址是否可访问，确认 UA / Referer 与源站要求一致，然后在「配置中心」重新刷新。"},
						{"EPG 节目单为空？", "确认默认 EPG 地址可用；部分频道需要在频道设置中单独绑定节目单，刷新间隔过短也会被缓存限制。"},
						{"DLNA 投屏找不到设备？", "确保电视与电脑在同一局域网，防火墙放行投屏端口；仍无法发现时改用「增强投屏」重试。"},
						{"代理不生效？", "在「高级 › 代理」中填写 host:port 并先测速；系统代理与自定义代理只会生效一个。"},
					} {
						ui.Column().Style(s.Width(s.Fill), s.Gap(3)).Children(func() {
							ui.Text(st.trs(qa[0])).Style(s.FontSize(13), s.FontWeight(s.Semibold), lobeHeadingColor())
							ui.Text(st.trs(qa[1])).Style(s.FontSize(12), lobeDescriptionColor())
						})
					}
				})
			}).Style(s.Width(s.Fill), scrollMax)
		})
	})
}

// renderBackupScopeModal lets the user choose which of the 8 sections an export
// writes or a restore applies. For restore flows it displays per-section record
// counts inspected from the chosen file and asks for Replace confirmation only
// after the user confirms the target scope.
func (a *app) renderBackupScopeModal(st *settingsState) {
	tr := st.tr
	// Mounted directly: the dialog builds its panel lazily, and a backdrop or
	// Escape dismissal only clears the open signal. The same signal also closes
	// the sheet when the app itself continues to the Replace confirmation, whose
	// flow still needs the pending restore, so only the open flag and the action
	// are mirrored here (the explicit close buttons clear the pending state).
	lobeModalKeyed("modal-backup-scope", st.backupScopeOpen, func() {
		st.a.backupScopeOpen = false
		st.a.backupScopeAction = ""
		st.a.publishUI(changeSettings)
	}, func() {
		isRestore := st.backupScopeRestore.Peek()
		isMergeRestore := isRestore && st.backupScopeMerge.Peek()
		counts := st.backupScopeCounts.Peek()
		sel := st.backupScopeSel.Peek()
		ui.Column().Style(st.sheetWidthAttr(500), s.Gap(12)).Children(func() {
			lobeModalHeader(tr("备份范围"), staticBool(false), "backup-scope-close", tr("关闭"), func() {
				a.closeBackupScopeModal()
				st.backupScopeOpen.Set(false)
				st.project()
				a.publishUI(changeSettings)
			})
			ui.Text(tr("选择要导出或恢复的备份内容")).Style(s.FontSize(12), lobeDescriptionColor())
			type scopeItem struct {
				key     string
				label   string
				val     *ui.Signal[bool]
				count   int
				initial bool
			}
			// A merge restore disables sections the chosen file does not carry;
			// the seed absorbs that so this build never writes a signal.
			enabled := func(on bool, count int) bool {
				return on && !(isMergeRestore && count == 0)
			}
			items := []scopeItem{
				{"backup-scope-configs", "配置源", ui.NewSignal(enabled(sel.Configs, counts.Configs)), counts.Configs, enabled(sel.Configs, counts.Configs)},
				{"backup-scope-favorites", "收藏", ui.NewSignal(enabled(sel.Favorites, counts.Favorites)), counts.Favorites, enabled(sel.Favorites, counts.Favorites)},
				{"backup-scope-proxies", "命名代理", ui.NewSignal(enabled(sel.UserProxies, counts.UserProxies)), counts.UserProxies, enabled(sel.UserProxies, counts.UserProxies)},
				{"backup-scope-prefs", "偏好设置", ui.NewSignal(enabled(sel.Settings, counts.Settings)), counts.Settings, enabled(sel.Settings, counts.Settings)},
				{"backup-scope-calibrations", "音画同步校准", ui.NewSignal(enabled(sel.FusionCalibrations, counts.FusionCalibrations)), counts.FusionCalibrations, enabled(sel.FusionCalibrations, counts.FusionCalibrations)},
				{"backup-scope-recent", "最近播放", ui.NewSignal(enabled(sel.RecentlyPlayed, counts.RecentlyPlayed)), counts.RecentlyPlayed, enabled(sel.RecentlyPlayed, counts.RecentlyPlayed)},
				{"backup-scope-progress", "播放进度", ui.NewSignal(enabled(sel.PlaybackProgress, counts.PlaybackProgress)), counts.PlaybackProgress, enabled(sel.PlaybackProgress, counts.PlaybackProgress)},
				{"backup-scope-bookmarks", "网页书签", ui.NewSignal(enabled(sel.BrowserBookmarks, counts.BrowserBookmarks)), counts.BrowserBookmarks, enabled(sel.BrowserBookmarks, counts.BrowserBookmarks)},
			}
			layout.Block(layout.BlockProps{Variant: layout.BlockOutlined}).Key("backup-scope-options").
				Style(s.Width(s.Fill), theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusLG) }), s.Overflow(s.Clip)).
				Children(func() {
					layout.ScrollArea(layout.ScrollAreaProps{}, func() {
						ui.Column().Style(s.Width(s.Fill)).Children(func() {
							for i, it := range items {
								item := it
								desc := staticStr("")
								if isRestore {
									count := item.count
									desc = func() string { return fmt.Sprintf(st.trs("%d 项"), count) }
								}
								disabled := isMergeRestore && item.count == 0
								lobeSettingsSwitchRowDisabled(item.key, tr(item.label), desc, item.val, i > 0, staticBool(disabled), func(bool) {})
							}
						})
					}).Style(s.Width(s.Fill), st.scrollMaxAttr(340, 240, 140))
				})
			anySelected := func() bool {
				for i := range items {
					if items[i].val.Get() {
						return true
					}
				}
				return false
			}
			ui.Show(func() bool { return !anySelected() }, func() {
				ui.Text(tr("至少选择一项备份内容")).Style(s.FontSize(12), lobeErrorColor())
			})
			ui.Row().Key("backup-scope-actions").Style(s.Width(s.Fill), s.Align(s.Center), s.Justify(s.End), s.Gap(8)).Children(func() {
				action.Button(tr("取消"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).OnClick(func() {
					a.closeBackupScopeModal()
					st.backupScopeOpen.Set(false)
					st.project()
					a.publishUI(changeSettings)
				})
				action.Button(tr("继续"), action.ButtonProps{
					Variant: action.Filled,
					Size:    theme.Small,
				}).Disabled(func() bool { return !anySelected() }).OnClick(func() {
					chosen := store.BackupSelection{}
					chosen.Configs = items[0].val.Peek()
					chosen.Favorites = items[1].val.Peek()
					chosen.UserProxies = items[2].val.Peek()
					chosen.Settings = items[3].val.Peek()
					chosen.FusionCalibrations = items[4].val.Peek()
					chosen.RecentlyPlayed = items[5].val.Peek()
					chosen.PlaybackProgress = items[6].val.Peek()
					chosen.BrowserBookmarks = items[7].val.Peek()
					// Persist the kept-checked scope before the flow branches: the
					// Replace confirmation reads effectiveBackupSelection, so it must
					// restore only what the user left checked here.
					a.backupScopeSel = chosen
					act := a.backupScopeAction
					switch act {
					case "export":
						a.closeBackupScopeModal()
						st.backupScopeOpen.Set(false)
						a.exportBackupDialogAsyncWithSelection(chosen)
					case "restore":
						if a.backupScopePendingMode == store.BackupRestoreReplace {
							// Keep pending path & selection alive until the Replace confirmation resolves.
							a.backupScopeOpen = false
							a.backupScopeAction = ""
							a.backupReplaceConfirmOpen = true
						} else {
							path := a.backupScopePendingPath
							a.closeBackupScopeModal()
							st.backupScopeOpen.Set(false)
							if path != "" {
								if a.store == nil {
									a.setNotice(st.trs("恢复备份失败：数据存储未初始化"), true)
								} else if !a.backupBusy {
									a.backupBusy = true
									a.importBackupFromPathAsync(a.store, path, store.BackupRestoreMerge, a.settings.language, chosen)
								}
							}
						}
					}
					st.project()
					a.publishUI(changeSettings)
				})
			})
		})
	})
}

// renderSettingsSubSheets renders APTV-style dedicated modal sheets for 标签栏, 语音识别模型,
// 字幕样式 (with live bilingual preview), 翻译服务配置, and 添加/编辑代理.
func (a *app) renderSettingsSubSheets(st *settingsState) {
	// A backdrop or Escape dismissal clears the dialog's own open signal, which
	// disposes the Show branch below together with the Watch inside
	// lobeModalKeyed. Mirror the close into the model here, outside the Show, so
	// no later changeSettings tick resurrects the sheet. The ASR download keeps
	// its sheet: the lock holds against a stray dismissal without a flash.
	watchSettingsConfirmDismissal(st.sheetOpen, func() {
		app := st.a
		if app.settingsSubSheet == "" {
			return
		}
		if app.settingsSubSheet == "asr" && app.asrDownloading {
			st.sheetOpen.Set(true)
			return
		}
		app.closeSettingsSubSheetState(app.settingsSubSheet)
		app.publishUI(changeSettings)
	})
	ui.Show(func() bool { return st.sheetOpen.Get() && st.proxyDeleteID.Get() == "" }, func() {
		dismiss := func() {
			if st.a.settingsSubSheet == "asr" && st.a.asrDownloading {
				// A running model download owns the sheet: a stray backdrop click
				// cannot retire the only place its progress is shown.
				st.sheetOpen.Set(true)
				return
			}
			st.a.closeSettingsSubSheetState(st.a.settingsSubSheet)
			st.sheetOpen.Set(false)
			st.a.publishUI(changeSettings)
		}
		lobeModalKeyed("modal-settings-sub-"+st.subSheet.Peek(), st.sheetOpen, dismiss, func() {
			ui.DynamicOn(st.subSheet.Get, func(id string) {
				switch id {
				case "tabbar":
					a.renderSettingsTabbarSheet(st)
				case "asr":
					a.renderSettingsASRSheet(st)
				case "substyle":
					a.renderSettingsSubtitleStyleSheet(st)
				case "translator":
					a.renderSettingsTranslatorSheet(st)
				case "proxy":
					a.renderSettingsProxySheet(st)
				}
			})
		})
	})
}

// settingsTabKey remakes the 标签栏 sheet when a tab visibility switch or the
// projected default tab changes.
type settingsTabKey struct {
	Channel  bool
	Favorite bool
	Config   bool
	Search   bool
	Recent   bool
	Default  string
}

func (a *app) renderAPTVSettingsShortcuts(st *settingsState) {
	tr := st.tr
	isRTL := i18n.IsRTL(st.w.appearance.resolvedLang.Peek())
	reg := a.shortcutReg()
	// The registry is read non-reactively; the shortcut epoch is the signal that
	// marks a rebind. Reading it in each small reactive region refreshes exactly
	// what that edit changed.
	epoch := func() uint64 { return st.w.appearance.shortcutEpoch.Get() }

	// Top description & global Reset-to-Defaults control.
	ui.Row().Key("shortcuts-header").Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(10), s.Wrap(true)).Children(func() {
		ui.Text(tr("点击任意快捷键后按下新组合键，按 Esc 取消。")).
			Style(s.FontSize(12.5), lobeDescriptionColor(), s.Grow(1), s.MinWidth(180))
		action.Button(tr("恢复默认"), action.ButtonProps{
			Variant: action.Default,
			Size:    theme.Small,
		}).Disabled(func() bool {
			_ = epoch()
			return !a.shortcutReg().HasOverrides()
		}).OnClick(func() {
			a.resetAllShortcuts()
			a.setNoticeFor(winScopeSettings, st.trs("已恢复默认快捷键"), false)
		})
	})

	// Inline conflict banner with one-click replace ("替换原有绑定").
	ui.Show(func() bool { return st.shortcutConflict.Get() != "" }, func() {
		parts := strings.SplitN(st.shortcutConflict.Peek(), "\x00", 2)
		conflictDisplay := parts[0]
		existingName := ""
		if len(parts) > 1 {
			existingName = parts[1]
		}
		if isRTL && conflictDisplay != "" {
			conflictDisplay = "⁦" + conflictDisplay + "⁩"
		}
		msg := fmt.Sprintf(st.trs("快捷键「%s」已被「%s」占用"), conflictDisplay, st.trs(existingName))
		ui.Column().Key("shortcuts-conflict-banner").Style(s.Width(s.Fill), s.Padding(10, 12), s.Gap(8), s.Radius(8),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(s.Background(tk.WarningBg), s.BorderWidth(1), s.BorderColor(tk.WarningBorder))
			})).Children(func() {
			ui.Text(msg).Style(s.FontSize(12.5), s.FontWeight(s.Medium), theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.TextColor(tk.WarningText)
			}))
			ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Wrap(true)).Children(func() {
				action.Button(tr("替换原有绑定"), action.ButtonProps{
					Variant: action.Primary,
					Size:    theme.Small,
				}).OnClick(func() {
					a.confirmReplaceShortcutConflict()
				})
				action.Button(tr("取消"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).OnClick(func() {
					a.clearShortcutSettingsUIState()
				})
			})
		})
	})

	// Inline reserved-key validation banner.
	ui.Show(func() bool { return st.shortcutError.Get() != "" }, func() {
		feedback.Alert(func() string { return st.trs(st.shortcutError.Get()) }, feedback.AlertProps{Type: feedback.Error}).
			Key("shortcuts-error-banner")
	})

	renderScopeGroup := func(groupKey, groupTitle string, scope ShortcutScope) {
		actions := reg.Actions(scope)
		lobeSettingsGroup(staticStr(groupTitle), func() {
			for i, act := range actions {
				actionID := act.ID
				if i > 0 {
					layout.Divider(layout.DividerProps{})
				}
				ui.Row().Key("shortcut-row-"+actionID).Style(s.Width(s.Fill), s.Padding(7, 14), s.Align(s.Center), s.Gap(10), s.Wrap(true)).Children(func() {
					ui.Row().Style(s.Grow(1), s.MinWidth(160), s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.Text(st.trs(act.Label)).Style(s.FontSize(13.5), s.FontWeight(s.Medium), lobeBodyColor(), s.SingleLine(true))
						ui.Show(func() bool {
							_ = epoch()
							return a.shortcutReg().IsOverridden(actionID)
						}, func() {
							ui.Box().Style(s.Padding(1, 6), s.Radius(4), theme.Style(func(tk *theme.Tokens) s.Attr {
								return s.Background(tk.PrimaryBg)
							})).Children(func() {
								ui.Text(tr("已自定义")).Style(s.FontSize(10.5), s.FontWeight(s.Medium),
									theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.PrimaryText) }), s.SingleLine(true))
							})
						})
					})
					ui.Row().Style(s.Align(s.Center), s.Gap(6), s.NoShrink(true)).Children(func() {
						// Only this row's badge remakes when its recorder or binding
						// moves, so a blur-driven cancel never rebuilds the sibling
						// buttons of the row the user is clicking. The epoch read is
						// tracked so a registry change re-evaluates this key, but the
						// epoch itself is not part of the key: a sibling row's blur
						// bump must not remake this badge mid-click and swallow the
						// pointer-up that would start its recorder.
						ui.DynamicOn(func() settingsShortcutBadgeKey {
							_ = st.w.appearance.shortcutEpoch.Get()
							return settingsShortcutBadgeKey{
								Recording: st.w.appearance.shortcutRecordingID.Get() == actionID,
								Binding:   a.shortcutReg().BindingFor(actionID),
							}
						}, func(key settingsShortcutBadgeKey) {
							if key.Recording {
								rec := ui.Box()
								rec.Key("shortcut-rec-" + actionID)
								rec.Style(
									s.Padding(5, 10),
									s.MinWidth(120),
									s.Radius(6),
									s.Cursor(s.CursorText),
									theme.Style(func(tk *theme.Tokens) s.Attr {
										return s.Of(
											s.Background(tk.PrimaryBg),
											s.BorderWidth(1.5),
											s.BorderColor(tk.Primary),
										)
									}),
								)
								rec.Role(ui.RoleTextField)
								rec.Label(tr("请按下快捷键…"))
								rec.Focusable()
								rec.AutoFocus()
								// Losing focus mid-window (another widget or blank space)
								// must end the capture, or every shortcut stays disabled
								// behind a recorder the user can no longer see.
								rec.OnFocus(func(in bool) {
									if !in && a.shortcutRecordingID == actionID {
										a.clearShortcutSettingsUIState()
									}
								})
								rec.OnKey(func(ev ui.KeyEvent) bool {
									if a.settingsConfirmationOpen() {
										return false
									}
									if ev.Repeat {
										return true
									}
									if ev.Key == ui.KeyUnknown {
										// Bare modifier key held while composing chord.
										return true
									}
									if isUnsupportedShortcutCaptureModsForOS(shortcutRuntimeOS(), ev.Mods) {
										a.rejectUnsupportedShortcutCapture()
										return true
									}
									mods := normalizeShortcutModifiers(ev.Mods)
									if ev.Key == ui.KeyEscape && mods == 0 {
										a.clearShortcutSettingsUIState()
										return true
									}
									a.applyCapturedShortcut(actionID, ShortcutBinding{Mods: mods, Key: ev.Key})
									return true
								})
								rec.Children(func() {
									ui.Text(tr("请按下快捷键…")).Style(s.FontSize(12), s.FontWeight(s.Semibold),
										theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.PrimaryText) }), s.SingleLine(true))
								})
							} else {
								badgeLabel := key.Binding.DisplayString()
								if badgeLabel == "" {
									badgeLabel = st.trs("未绑定")
								} else if isRTL {
									badgeLabel = "⁦" + badgeLabel + "⁩"
								}
								action.Button(staticStr(badgeLabel), action.ButtonProps{
									Variant: action.Default,
									Size:    theme.Small,
								}).Style(s.MinWidth(88)).OnClick(func() {
									a.startShortcutRecording(actionID)
								})
							}
						})
						action.Button(tr("清除"), action.ButtonProps{
							Variant: action.Default,
							Size:    theme.Small,
						}).Disabled(func() bool {
							_ = epoch()
							return a.shortcutReg().BindingFor(actionID).IsEmpty()
						}).OnClick(func() {
							a.unbindShortcutAction(actionID)
						})
						ui.Show(func() bool {
							_ = epoch()
							return a.shortcutReg().IsOverridden(actionID)
						}, func() {
							action.Button(tr("恢复默认"), action.ButtonProps{
								Variant: action.Default,
								Size:    theme.Small,
							}).OnClick(func() {
								a.resetShortcutAction(actionID)
							})
						})
					})
				})
			}
		})
	}

	renderScopeGroup("fs-shortcuts-main", st.trs("主窗口"), ScopeMain)
	renderScopeGroup("fs-shortcuts-player", st.trs("播放器"), ScopePlayer)
}

func (a *app) renderSettingsTabbarSheet(st *settingsState) {
	tr := st.tr
	ui.Column().Style(st.sheetWidthAttr(460), s.Gap(12)).Children(func() {
		lobeModalHeader(tr("标签栏"), staticBool(false), "sub-tab-close", tr("完成"), func() {
			st.closeSubSheet()
		})
		layout.ScrollArea(layout.ScrollAreaProps{}, func() {
			lobeSettingsGroup(staticStr(""), func() {
				ui.DynamicOn(func() settingsTabKey {
					return settingsTabKey{
						Channel:  st.showChannelTab.Get(),
						Favorite: st.showFavoriteTab.Get(),
						Config:   st.showConfigTab.Get(),
						Search:   st.showSearchTab.Get(),
						Recent:   st.showRecently.Get(),
						Default:  st.defaultTab.Get(),
					}
				}, func(key settingsTabKey) {
					visibleDefaultTabs := make([]string, 0, 4)
					visibleValues := make([]string, 0, 4)
					if key.Channel {
						visibleDefaultTabs = append(visibleDefaultTabs, st.trs("频道"))
						visibleValues = append(visibleValues, "频道")
					}
					if key.Favorite {
						visibleDefaultTabs = append(visibleDefaultTabs, st.trs("收藏"))
						visibleValues = append(visibleValues, "收藏")
					}
					if key.Config {
						visibleDefaultTabs = append(visibleDefaultTabs, st.trs("配置"))
						visibleValues = append(visibleValues, "配置")
					}
					if key.Search {
						visibleDefaultTabs = append(visibleDefaultTabs, st.trs("搜索"))
						visibleValues = append(visibleValues, "搜索")
					}
					if len(visibleDefaultTabs) == 0 {
						visibleDefaultTabs = []string{st.trs("频道")}
						visibleValues = []string{"频道"}
					}
					// The stored default can name a tab hidden by a switch in this same
					// sheet: keep it in the option list so the trigger still shows a
					// label, and bind the picker to the projected signal so Reset All
					// and a backup restore move it with the model.
					if key.Default != "" && slices.Index(visibleValues, key.Default) < 0 {
						visibleDefaultTabs = append([]string{st.trs(key.Default)}, visibleDefaultTabs...)
						visibleValues = append([]string{key.Default}, visibleValues...)
					}
					lobeSettingsRow(tr("默认启动标签页"), tr("打开应用时默认进入的侧边栏页面"), false, func() {
						lobeSelectOptions(st.defaultTab, func() []field.SelectOption {
							opts := make([]field.SelectOption, 0, len(visibleValues))
							for i, v := range visibleValues {
								opts = append(opts, field.SelectOption{Value: v, Label: visibleDefaultTabs[i]})
							}
							return opts
						}, 144, staticBool(false), func(v string) {
							a.settingsCommit(st, func() { a.settings.defaultTab = v })
						})
					})
					lobeSettingsSwitchRow("set-show-recent", tr("显示最近播放"), tr("在侧边栏中显示最近观看的频道记录"), st.showRecently, true, func(v bool) {
						a.settingsCommit(st, func() { a.settings.showRecently = v })
					})
					ui.Show(func() bool { return st.showRecently.Get() }, func() {
						lobeSettingsRow(tr("最近播放上限"), tr("最多保留的最近播放记录条数"), true, func() {
							lobeNumberInput(st.recentlyMax, 1, 50, 1, staticBool(false), func(v float64) {
								a.settingsCommit(st, func() { a.settings.recentlyMax = v })
							})
						})
					})
					visibleTabs := len(visibleDefaultTabs)
					lastTabDesc := func(on bool) string {
						if on && visibleTabs <= 1 {
							return st.trs("至少保留一个可见标签页")
						}
						return st.trs("在侧边栏中显示或隐藏该标签页")
					}
					lobeSettingsSwitchRowWithLabel("set-show-ch-tab", tr("显示「频道」"), func() string {
						return lastTabDesc(key.Channel)
					}, tr("切换「频道」标签页"), st.showChannelTab, true, func() bool {
						return key.Channel && visibleTabs <= 1
					}, func(v bool) {
						a.settingsCommit(st, func() { a.settings.showChannelTab = v })
					})
					lobeSettingsSwitchRowWithLabel("set-show-fav-tab", tr("显示「收藏」"), func() string {
						return lastTabDesc(key.Favorite)
					}, tr("切换「收藏」标签页"), st.showFavoriteTab, true, func() bool {
						return key.Favorite && visibleTabs <= 1
					}, func(v bool) {
						a.settingsCommit(st, func() { a.settings.showFavoriteTab = v })
					})
					lobeSettingsSwitchRowWithLabel("set-show-cfg-tab", tr("显示「配置」"), func() string {
						return lastTabDesc(key.Config)
					}, tr("切换「配置」标签页"), st.showConfigTab, true, func() bool {
						return key.Config && visibleTabs <= 1
					}, func(v bool) {
						a.settingsCommit(st, func() { a.settings.showConfigTab = v })
					})
					locked := ui.NewSignal(true)
					lobeSettingsSwitchRowDisabled("set-show-set-tab", tr("显示「设置」"), tr("始终保留以便随时调整偏好"), locked, true, staticBool(true), func(bool) {})
					lobeSettingsSwitchRowWithLabel("set-show-search-tab", tr("显示「搜索」"), func() string {
						return lastTabDesc(key.Search)
					}, tr("切换「搜索」标签页"), st.showSearchTab, true, func() bool {
						return key.Search && visibleTabs <= 1
					}, func(v bool) {
						a.settingsCommit(st, func() { a.settings.showSearchTab = v })
					})
				})
			})
		}).Style(s.Width(s.Fill), st.scrollMaxAttr(420, 160, 180))
	})
}

// settingsASRListKey remakes the ASR model rows when the catalog/probe epoch
// changes or the selected model moves (a commit that suppresses the ops bump).
type settingsASRListKey struct {
	Ops   uint64
	Model string
}

func (a *app) renderSettingsASRSheet(st *settingsState) {
	tr := st.tr
	ui.Column().Style(st.sheetWidthAttr(540), s.Gap(12)).Children(func() {
		header := ui.Column()
		header.Style(s.Width(s.Fill), s.Gap(12))
		// Reactive, not a frozen Peek: the lock follows the download from the
		// first progress callback through its completion dispatch.
		header.Disabled(func() bool { return st.asrDownloading.Get() })
		header.Children(func() {
			lobeModalHeader(tr("语音识别模型"), func() bool { return st.asrDownloading.Get() }, "sub-asr-close", tr("完成"), func() {
				if st.asrDownloading.Peek() {
					return
				}
				st.closeSubSheet()
			})
		})
		ui.Show(func() bool { return st.asrDownloading.Get() || st.asrMsg.Get() != "" }, func() {
			ui.Column().Key("asr-dl-status").Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
					ui.Text(func() string { return st.asrMsg.Get() }).Style(s.FontSize(12), lobeDescriptionColor(), s.Grow(1), s.MinWidth(0))
					ui.Show(func() bool { return st.asrDownloading.Get() }, func() {
						action.Button(tr("取消下载"), action.ButtonProps{
							Variant: action.Default,
							Size:    theme.Small,
						}).Style(lobeErrorColor()).OnClick(func() {
							a.cancelASRModelDownload()
							st.project()
							a.publishUI(changeSettings)
						})
					})
				})
				ui.Show(func() bool { return st.asrDownloading.Get() }, func() {
					// ShowInfo is a plain bool on the progress; key a small DynamicOn on
					// the known flag so the percentage appears the moment the server
					// reports a total, instead of staying frozen at the sheet's mount.
					ui.DynamicOn(st.asrProgressKnown.Get, func(known bool) {
						feedback.Progress(func() float64 {
							pct := st.asrProgress.Get()
							if !known && pct <= 0 {
								return 15
							}
							return pct
						}, feedback.ProgressProps{
							Status:   feedback.ProgressActive,
							Size:     theme.Middle,
							ShowInfo: known,
						})
					})
				})
			})
		})
		layout.ScrollArea(layout.ScrollAreaProps{}, func() {
			lobeSettingsGroup(staticStr(""), func() {
				// 选用 commits through settingsCommit, whose projection suppresses the
				// ops bump; keying on the projected model name as well keeps the
				// 使用中 / 选用 badges in step with the choice immediately.
				ui.DynamicOn(func() settingsASRListKey {
					return settingsASRListKey{Ops: st.w.settings.opsRev.Get(), Model: st.asrModelName.Get()}
				}, func(settingsASRListKey) {
					models := st.probes.asrModels(time.Now(), asrCatalogRev.Load())
					punct := st.probes.punctuationModel(time.Now(), asrCatalogRev.Load())
					asrDeleteBusy := a.asrDeleteRunning()
					for i, mdl := range models {
						if i > 0 {
							layout.Divider(layout.DividerProps{})
						}
						model := mdl
						dispName := asrDisplayNameForID(model.ID)
						chosen := a.settings.asrModelName == dispName
						ui.Row().Key("asr-row-"+model.ID).Style(s.Width(s.Fill), s.Wrap(true), s.Padding(10, 14), s.Align(s.Center), s.Gap(8)).Children(func() {
							ui.Column().Style(s.Grow(1), s.MinWidth(180), s.Gap(2)).Children(func() {
								ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(6)).Children(func() {
									ui.Text(st.trs(dispName)).Style(s.FontSize(13.5), s.FontWeight(s.Medium), lobeBodyColor())
									lobeTag(model.Runtime, "", display.TagFilled)
									if model.Installed {
										lobeTag(st.trs("已安装"), display.TagSuccess, display.TagFilled)
									}
								})
								ui.Text(model.Name+" · "+model.Language).Style(s.FontSize(11), lobeDescriptionColor())
							})
							ui.Row().Style(s.Align(s.Center), s.Gap(6), s.Wrap(true), s.NoShrink(true)).Children(func() {
								if subtitle.SupportsAutoDownload(model) {
									dlLabel := st.trs("下载")
									if model.Installed {
										dlLabel = st.trs("重新下载")
									}
									action.Button(dlLabel, action.ButtonProps{
										Variant: action.Default,
										Size:    theme.Small,
									}).Disabled(func() bool {
										return st.asrDownloading.Get() || st.asrDeleteBusy.Get() || asrDeleteBusy
									}).OnClick(func() {
										a.downloadASRModelAsync(model, model.Installed)
									})
								} else {
									action.Button(tr("手动下载"), action.ButtonProps{
										Variant: action.Default,
										Size:    theme.Small,
									}).OnClick(func() {
										manualMsg := st.trs("请在浏览器中下载模型文件并放入：") + model.LocalPath
										if model.LocalPath == "" {
											manualMsg = st.trs("已打开模型下载页：") + model.DownloadURL
										}
										if a.isLiveUI() && strings.TrimSpace(model.DownloadURL) != "" {
											// Surface a failed browser launch instead of silently writing
											// the "download page opened" hint (Agy #3 P2-2).
											if err := mygo.Shell.OpenExternal(model.DownloadURL); err != nil {
												manualMsg = st.trs("打开下载页失败：") + err.Error()
											}
										}
										a.asrDownloadMsg = manualMsg
										st.asrMsg.Set(manualMsg)
										a.publishUI(changeSettings)
									})
								}
								if model.Installed {
									action.Button(tr("删除"), action.ButtonProps{
										Variant: action.Text,
										Size:    theme.Small,
									}).Style(lobeErrorColor()).Disabled(func() bool {
										return st.asrDownloading.Get() || st.asrDeleteBusy.Get() || asrDeleteBusy
									}).OnClick(func() {
										a.asrDeleteConfirmSpec = model
										a.asrDeleteConfirmName = dispName
										a.asrDeleteConfirmOpen = true
										st.asrDeleteOpen.Set(true)
										st.project()
										a.publishUI(changeSettings)
									})
								}
								selLbl := st.trs("选用")
								selVar := action.Filled
								if chosen {
									selLbl = st.trs("使用中")
									selVar = action.Primary
								}
								selBtn := action.Button(selLbl, action.ButtonProps{
									Variant: selVar,
									Size:    theme.Small,
								})
								selBtn.Disabled(!model.Installed || asrDeleteBusy)
								if !model.Installed {
									selBtn.DimDisabled(false)
									selBtn.Style(s.Opacity(0.55), s.Cursor(s.CursorDefault))
								}
								selBtn.OnClick(func() {
									if !model.Installed {
										return
									}
									a.settingsCommit(st, func() { a.settings.asrModelName = dispName })
								})
							})
						})
					}
					// The async catalog scan publishes nothing on its first frame, so the
					// sheet must not render an empty list as if no model existed (BUG-040).
					if len(models) == 0 && punct.ID == "" {
						ui.Column().Key("asr-catalog-loading").Style(s.Width(s.Fill), s.Padding(16, 14), s.Gap(4)).Children(func() {
							ui.Text(tr("正在读取本地模型…")).Style(s.FontSize(12.5), lobeSecondaryColor())
							ui.Text(tr("首次打开需要扫描模型目录，请稍候")).Style(s.FontSize(11), lobeDescriptionColor())
						})
					}
					// Optional punctuation-restoration model, listed with the ASR models
					// because it downloads and installs the same way (APTV Ch. 8.2). A zero
					// ASRModelSpec (empty ID) means the scan has not published yet: rendering
					// it would draw a ghost row whose 下载 button always fails (BUG-040).
					if punct.ID != "" {
						layout.Divider(layout.DividerProps{})
						punctModel := punct
						punctName := asrDisplayNameForID(punctModel.ID)
						ui.Row().Key("asr-row-"+punctModel.ID).Style(s.Width(s.Fill), s.Wrap(true), s.Padding(10, 14), s.Align(s.Center), s.Gap(8)).Children(func() {
							ui.Column().Style(s.Grow(1), s.MinWidth(180), s.Gap(2)).Children(func() {
								ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(6)).Children(func() {
									ui.Text(st.trs(punctName)).Style(s.FontSize(13.5), s.FontWeight(s.Medium), lobeBodyColor())
									lobeTag(punctModel.Runtime, "", display.TagFilled)
									if punctModel.Installed {
										lobeTag(st.trs("已安装"), display.TagSuccess, display.TagFilled)
									}
								})
								ui.Text(punctModel.Name+" · "+punctModel.Language).Style(s.FontSize(11), lobeDescriptionColor())
							})
							ui.Row().Style(s.Align(s.Center), s.Gap(6), s.Wrap(true), s.NoShrink(true)).Children(func() {
								dlLabel := st.trs("下载")
								if punctModel.Installed {
									dlLabel = st.trs("重新下载")
								}
								action.Button(dlLabel, action.ButtonProps{
									Variant: action.Default,
									Size:    theme.Small,
								}).Disabled(func() bool {
									return st.asrDownloading.Get() || st.asrDeleteBusy.Get() || asrDeleteBusy
								}).OnClick(func() {
									a.downloadASRModelAsync(punctModel, punctModel.Installed)
								})
								if punctModel.Installed {
									action.Button(tr("删除"), action.ButtonProps{
										Variant: action.Text,
										Size:    theme.Small,
									}).Style(lobeErrorColor()).Disabled(func() bool {
										return st.asrDownloading.Get() || st.asrDeleteBusy.Get() || asrDeleteBusy
									}).OnClick(func() {
										a.asrDeleteConfirmSpec = punctModel
										a.asrDeleteConfirmName = punctName
										a.asrDeleteConfirmOpen = true
										st.asrDeleteOpen.Set(true)
										st.project()
										a.publishUI(changeSettings)
									})
								}
							})
						})
					}
				})
			})
		}).Style(s.Width(s.Fill), st.scrollMaxAttr(360, 180, 160))
	})
}

// settingsSubtitlePreviewKey remakes the live subtitle preview when any style
// the two tracks paint changed.
type settingsSubtitlePreviewKey struct {
	Mode         string
	Swap         bool
	MainSize     float64
	OrigSize     float64
	MainBold     bool
	OrigBold     bool
	TextColor    string
	OrigColor    string
	OutlineW     float64
	OrigOutlineW float64
	OutlineColor string
	OrigOutline  string
	BgMode       string
	BgColor      string
	OrigBgColor  string
	BgOpacity    float64
	OrigBgOp     float64
}

// renderSettingsSubtitlePreview mirrors the playback bubble inside the
// 字幕样式 sheet, so every styling control has a live preview.
func (a *app) renderSettingsSubtitlePreview(st *settingsState, origText, transText string, fullscreen bool) {
	const previewMaxFont float64 = 44
	ui.DynamicOn(func() settingsSubtitlePreviewKey {
		return settingsSubtitlePreviewKey{
			Mode:         st.subTranslationMode.Get(),
			Swap:         st.subBilingualSwap.Get(),
			MainSize:     st.subMainSize.Get(),
			OrigSize:     st.subOrigSize.Get(),
			MainBold:     st.subMainBold.Get(),
			OrigBold:     st.subOrigBold.Get(),
			TextColor:    st.subTextColor.Get(),
			OrigColor:    st.subOrigTextColor.Get(),
			OutlineW:     st.subOutlineWidth.Get(),
			OrigOutlineW: st.subOrigOutlineWidth.Get(),
			OutlineColor: st.subOutlineColor.Get(),
			OrigOutline:  st.subOrigOutlineColor.Get(),
			BgMode:       st.subBgMode.Get(),
			BgColor:      st.subBgColor.Get(),
			OrigBgColor:  st.subOrigBgColor.Get(),
			BgOpacity:    st.subBgOpacity.Get(),
			OrigBgOp:     st.subOrigBgOpacity.Get(),
		}
	}, func(key settingsSubtitlePreviewKey) {
		mainSize := min(key.MainSize, previewMaxFont)
		origSize := min(key.OrigSize, previewMaxFont)
		line := func(text string, size float64, color string, bold bool, outlineW float64, outlineColor string) {
			if text == "" {
				return
			}
			el := ui.Text(text)
			attrs := []s.Attr{
				s.FontSize(float32(size)),
				s.TextColor(s.Hex(sanitizeSettingsHexColor(color, "#FFFFFF"))),
			}
			if bold {
				attrs = append(attrs, s.FontWeight(s.Bold))
			}
			if width := float32(max(0, min(5, outlineW))); width > 0 {
				attrs = append(attrs, ui.TextShadow(0, 1, width*2, s.Hex(sanitizeSettingsHexColor(outlineColor, "#000000"))))
			}
			el.Style(attrs...)
		}
		bubbleBg := func(box ui.Element, color string, opacity float64) {
			switch key.BgMode {
			case "transparent":
			case "blur":
				box.Style(s.Background(s.Hex(sanitizeSettingsHexColor(color, "#000000")).Alpha(float32(max(0, min(1, opacity))))))
			default:
				box.Style(s.Background(s.Hex(sanitizeSettingsHexColor(color, "#000000")).Alpha(float32(max(0, min(1, opacity))))))
			}
		}
		ui.Column().Style(s.Align(s.Center), s.Justify(s.Center), s.Gap(3)).Children(func() {
			mainLine := func() {
				box := ui.Box().Key("sub-main-line")
				box.Style(s.Padding(4, 12), s.Radius(8))
				bubbleBg(box, key.BgColor, key.BgOpacity)
				box.Children(func() {
					line(transText, mainSize, key.TextColor, key.MainBold, key.OutlineW, key.OutlineColor)
				})
			}
			origLine := func() {
				box := ui.Box().Key("sub-original-line")
				box.Style(s.Padding(3, 10), s.Radius(8))
				bubbleBg(box, key.OrigBgColor, key.OrigBgOp)
				box.Children(func() {
					line(origText, origSize, key.OrigColor, key.OrigBold, key.OrigOutlineW, key.OrigOutline)
				})
			}
			switch {
			case transText == "":
				line(origText, mainSize, key.OrigColor, key.OrigBold, key.OrigOutlineW, key.OrigOutline)
			case key.Mode == "仅译文":
				mainLine()
			case key.Swap:
				origLine()
				mainLine()
			default:
				mainLine()
				origLine()
			}
		})
	})
}

func (a *app) renderSettingsSubtitleStyleSheet(st *settingsState) {
	tr := st.tr
	textColors := [][2]string{{"白色", "#FFFFFF"}, {"黄色", "#FDE047"}, {"浅蓝", "#7DD3FC"}, {"浅绿", "#86EFAC"}}
	origTextColors := [][2]string{{"白色", "#FFFFFF"}, {"浅灰", "#D4D4D8"}, {"黄色", "#FDE047"}}
	bgColors := [][2]string{{"黑色", "#000000"}, {"深灰", "#1F2937"}, {"深蓝", "#0F172A"}}
	outlineColors := [][2]string{{"黑色", "#000000"}, {"白色", "#FFFFFF"}, {"深灰", "#374151"}}
	// The preview is a window-sized mock, so its type stays legible at 44pt even when the
	// real fullscreen size is larger; the note below says so (APTV Ch. 8.2). Both the
	// note and the clamped preview follow the size signals, so editing past 44pt
	// toggles the warning without remounting the sheet.
	const previewMaxFont float64 = 44
	original := "Breaking news live tonight"
	if st.w.appearance.resolvedLang.Peek() == i18n.LangEn {
		original = "今晚直播突发新闻"
	}
	ui.Column().Style(st.sheetWidthAttr(520), s.Gap(12)).Children(func() {
		lobeModalHeader(tr("字幕样式"), staticBool(false), "sub-style-close", tr("完成"), func() {
			st.closeSubSheet()
		})
		// Live bilingual subtitle preview sharing the same playback styling.
		ui.Box().Style(
			s.Width(s.Fill),
			s.MinHeight(96),
			s.MaxHeight(168),
			s.Padding(10, 12),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.Radius(tk.BorderRadiusLG),
					s.BorderWidth(1),
					s.BorderColor(tk.Border),
				)
			}),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Overflow(s.Clip),
			s.Background(s.Hex("#141418")),
		).Children(func() {
			a.renderSettingsSubtitlePreview(st, original, st.trs("今晚直播突发新闻"), false)
		})
		ui.Show(func() bool {
			return st.subMainSize.Get() > previewMaxFont || st.subOrigSize.Get() > previewMaxFont
		}, func() {
			ui.Text(tr("预览字号上限 44pt，全屏播放时按实际字号渲染")).Style(s.FontSize(11), lobeDescriptionColor())
		})
		layout.ScrollArea(layout.ScrollAreaProps{}, func() {
			ui.Column().Style(s.Width(s.Fill), s.Padding(0, 0, 2, 0)).Children(func() {
				lobeSettingsGroup(staticStr(""), func() {
					lobeSettingsRow(tr("字幕轨道"), tr("译文与原文可分别设置样式"), false, func() {
						action.Segmented(st.subTrackIdx, []string{st.trs("译文"), st.trs("原文")}, action.SegmentedProps{
							Variant: action.SegmentedOutlined,
							Size:    theme.Small,
						})
					})
					ui.DynamicOn(st.subTrackIdx.Get, func(idx int) {
						if idx == 1 {
							bgDisabled := func() bool { return st.subBgMode.Get() == "transparent" }
							lobeSubtitleColorRow(st, "sub-ocr", "文字颜色", "原文字幕的字体显示颜色", st.subOrigTextColor, "#D4D4D8", origTextColors,
								func(u *uiSettings, v string) { u.subOrigTextColor = v })
							lobeSettingsSwitchRow("set-ai-orig-bold", tr("加粗"), tr("以粗体显示原文字幕"), st.subOrigBold, true, func(v bool) {
								a.settingsCommit(st, func() { a.settings.subOrigBold = v })
							})
							lobeSubtitleColorRowDisabled(st, "sub-obg", "背景颜色", "原文字幕底框的填充颜色", st.subOrigBgColor, "#000000", bgColors,
								func(u *uiSettings, v string) { u.subOrigBgColor = v }, bgDisabled)
							lobeSettingsRow(tr("背景不透明度"), tr("调整原文字幕背景的透明程度"), true, func() {
								lobeNumberInput(st.subOrigBgOpacity, 0, 1, 0.1, bgDisabled, func(v float64) {
									a.settingsCommit(st, func() { a.settings.subOrigBgOpacity = v })
								})
							})
							lobeSettingsRow(tr("描边宽度"), tr("原文字幕描边与阴影的粗细"), true, func() {
								lobeNumberInput(st.subOrigOutlineWidth, 0, 5, 0.5, staticBool(false), func(v float64) {
									a.settingsCommit(st, func() { a.settings.subOrigOutlineWidth = v })
								})
							})
							lobeSubtitleColorRow(st, "sub-ooc", "描边颜色", "原文字幕文字边缘的描边颜色", st.subOrigOutlineColor, "#000000", outlineColors,
								func(u *uiSettings, v string) { u.subOrigOutlineColor = v })
						} else {
							lobeSubtitleColorRow(st, "sub-tcr", "文字颜色", "主字幕的字体显示颜色", st.subTextColor, "#FFFFFF", textColors,
								func(u *uiSettings, v string) { u.subTextColor = v })
							lobeSettingsSwitchRow("set-ai-main-bold", tr("加粗"), tr("以粗体显示主字幕"), st.subMainBold, true, func(v bool) {
								a.settingsCommit(st, func() { a.settings.subMainBold = v })
							})
							lobeSettingsRow(tr("背景样式"), tr("切换透明、纯色或模糊底框"), true, func() {
								lobeSelectOptions(st.subBgMode, func() []field.SelectOption {
									return []field.SelectOption{
										{Value: "transparent", Label: st.trs("透明")},
										{Value: "color", Label: st.trs("纯色")},
										{Value: "blur", Label: st.trs("模糊")},
									}
								}, 140, staticBool(false), func(v string) {
									a.settingsCommit(st, func() { a.settings.subBgMode = v })
								})
							})
							ui.Show(func() bool { return st.subBgMode.Get() != "transparent" }, func() {
								lobeSubtitleColorRow(st, "sub-tbg", "背景颜色", "主字幕底框的填充颜色", st.subBgColor, "#000000", bgColors,
									func(u *uiSettings, v string) { u.subBgColor = v })
								lobeSettingsRow(tr("背景不透明度"), tr("调整主字幕背景的透明程度"), true, func() {
									lobeNumberInput(st.subBgOpacity, 0, 1, 0.1, staticBool(false), func(v float64) {
										a.settingsCommit(st, func() { a.settings.subBgOpacity = v })
									})
								})
							})
							lobeSettingsRow(tr("描边 / 阴影强度"), tr("主字幕文字描边与阴影的强弱"), true, func() {
								lobeNumberInput(st.subOutlineWidth, 0, 5, 0.5, staticBool(false), func(v float64) {
									a.settingsCommit(st, func() { a.settings.subOutlineWidth = v })
								})
							})
							lobeSubtitleColorRow(st, "sub-toc", "描边颜色", "主字幕文字边缘的描边颜色", st.subOutlineColor, "#000000", outlineColors,
								func(u *uiSettings, v string) { u.subOutlineColor = v })
						}
					})
					// Sizes apply to both tracks and stay visible whichever one is selected.
					lobeSettingsRow(tr("主字幕字号"), tr("窗口播放时主字幕的字号"), true, func() {
						lobeNumberInput(st.subMainSize, 10, 150, 2, staticBool(false), func(v float64) {
							a.settingsCommit(st, func() { a.settings.subMainFontSize = v })
						})
					})
					lobeSettingsRow(tr("原文字号"), tr("窗口播放时原文字幕的字号"), true, func() {
						lobeNumberInput(st.subOrigSize, 10, 150, 2, staticBool(false), func(v float64) {
							a.settingsCommit(st, func() { a.settings.subOrigFontSize = v })
						})
					})
					lobeSettingsRow(tr("全屏主字号"), tr("全屏播放时主字幕的字号"), true, func() {
						lobeNumberInput(st.subMainSizeFS, 10, 150, 2, staticBool(false), func(v float64) {
							a.settingsCommit(st, func() { a.settings.subMainFontSizeFullscreen = v })
						})
					})
					lobeSettingsRow(tr("全屏原文字号"), tr("全屏播放时原文字幕的字号"), true, func() {
						lobeNumberInput(st.subOrigSizeFS, 10, 150, 2, staticBool(false), func(v float64) {
							a.settingsCommit(st, func() { a.settings.subOrigFontSizeFullscreen = v })
						})
					})
					lobeSettingsSwitchRow("set-ai-swap", tr("双语轨道上下交换"), tr("互换译文与原文在双语字幕中的上下位置"), st.subBilingualSwap, true, func(v bool) {
						a.settingsCommit(st, func() { a.settings.subBilingualSwap = v })
					})
					lobeSettingsSwitchRow("set-ai-float", tr("悬浮样式"), tr("允许自由拖动调整字幕在画面中的位置"), st.subFloating, true, func(v bool) {
						a.settingsCommit(st, func() { a.settings.subFloating = v })
					})
				})
			})
		}).Style(s.Width(s.Fill), st.scrollMaxAttr(340, 290, 120))
		ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8), s.NoShrink(true), s.Wrap(true)).Children(func() {
			action.Button(tr("重置浮动字幕位置"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).OnClick(func() {
				def := defaultUISettings()
				a.settingsCommit(st, func() {
					a.settings.subFloatCenterX = def.subFloatCenterX
					a.settings.subFloatCenterY = def.subFloatCenterY
					a.settings.subFloatFullCenterX = def.subFloatFullCenterX
					a.settings.subFloatFullCenterY = def.subFloatFullCenterY
				})
			})
			action.Button(tr("恢复默认样式"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).OnClick(func() {
				def := defaultUISettings()
				a.settingsCommit(st, func() {
					a.settings.subTextColor = def.subTextColor
					a.settings.subBgMode = def.subBgMode
					a.settings.subBgColor = def.subBgColor
					a.settings.subBgOpacity = def.subBgOpacity
					a.settings.subOutlineWidth = def.subOutlineWidth
					a.settings.subOutlineColor = def.subOutlineColor
					a.settings.subMainBold = def.subMainBold
					a.settings.subOrigTextColor = def.subOrigTextColor
					a.settings.subOrigBold = def.subOrigBold
					a.settings.subOrigBgColor = def.subOrigBgColor
					a.settings.subOrigBgOpacity = def.subOrigBgOpacity
					a.settings.subOrigOutlineWidth = def.subOrigOutlineWidth
					a.settings.subOrigOutlineColor = def.subOrigOutlineColor
					a.settings.subMainFontSize = def.subMainFontSize
					a.settings.subOrigFontSize = def.subOrigFontSize
					a.settings.subMainFontSizeFullscreen = def.subMainFontSizeFullscreen
					a.settings.subOrigFontSizeFullscreen = def.subOrigFontSizeFullscreen
					a.settings.subBilingualSwap = def.subBilingualSwap
					a.settings.subFloating = def.subFloating
				})
			})
		})
	})
}

// commitTranslator retires any translation test result before committing a
// provider or credential edit, so a stale verdict never outlives its config.
func (st *settingsState) commitTranslator(mutate func()) {
	st.a.settingsCommit(st, func() {
		mutate()
		st.a.subTestGen++
		st.a.subTestBusy = false
		st.a.subTestResult = ""
		st.a.subTestErr = ""
	})
}

func (a *app) renderSettingsTranslatorSheet(st *settingsState) {
	tr := st.tr
	ui.Column().Style(st.sheetWidthAttr(520), s.Gap(12)).Children(func() {
		lobeModalHeader(tr("翻译服务配置"), func() bool { return st.subTestBusy.Get() }, "sub-tr-close", tr("完成"), func() {
			a.subTestGen++
			a.subTestBusy = false
			a.subTestResult = ""
			a.subTestErr = ""
			a.settingsSubSheet = ""
			st.sheetOpen.Set(false)
			a.publishUI(changeSettings)
		})
		layout.ScrollArea(layout.ScrollAreaProps{}, func() {
			ui.Column().Style(s.Width(s.Fill), s.Gap(10), s.Padding(0, 4, 4, 0)).Children(func() {
				// Provider values stay in their persisted Chinese spelling so saved
				// settings keep matching; only the display label is translated.
				providerOpts := make([]field.SelectOption, 0, 7)
				for _, pv := range []string{"免费翻译（Edge 通道）", "微软", "谷歌", "DeepL", "腾讯", "MTranServer", "LLM"} {
					providerOpts = append(providerOpts, field.SelectOption{Value: pv, Label: st.trs(pv)})
				}
				ui.Field(st.trs("翻译服务商"), func() {
					lobeSelectOptions(st.subProvider, func() []field.SelectOption { return providerOpts }, 220, staticBool(false), func(v string) {
						st.commitTranslator(func() { a.settings.subProvider = v })
					})
				})
				ui.DynamicOn(st.subProvider.Get, func(provider string) {
					switch provider {
					case "微软":
						ui.Field(st.trs("使用自定义 Azure Key"), func() {
							sw := choice.Switch(st.subMSCustom, choice.SwitchProps{Label: st.trs("使用自定义 Azure Key")})
							sw.OnChange(func() {
								v := st.subMSCustom.Peek()
								st.commitTranslator(func() { a.settings.subMSCustom = v })
							})
						})
						ui.Show(func() bool { return st.subMSCustom.Get() }, func() {
							ui.Field("Azure API Key", func() {
								in := lobePasswordInput(st.subMSKey, staticStr(""), staticBool(false), staticBool(false))
								in.Label("Azure API Key")
								in.OnChange(func() {
									st.commitTranslator(func() { a.settings.subMSKey = st.subMSKey.Peek() })
								})
								in.Style(s.Width(s.Fill))
							})
							ui.Field(st.trs("区域 (Region)"), func() {
								in := lobeInput(st.subMSRegion, staticStr("global / eastasia"), staticBool(false), staticBool(false))
								in.Label(st.trs("区域 (Region)"))
								in.OnChange(func() {
									st.commitTranslator(func() { a.settings.subMSRegion = st.subMSRegion.Peek() })
								})
								in.Style(s.Width(s.Fill))
							})
						})
					case "谷歌":
						ui.Field(st.trs("使用自定义 Cloud API Key"), func() {
							sw := choice.Switch(st.subGoogleCustom, choice.SwitchProps{Label: st.trs("使用自定义 Cloud API Key")})
							sw.OnChange(func() {
								v := st.subGoogleCustom.Peek()
								st.commitTranslator(func() { a.settings.subGoogleCustom = v })
							})
						})
						ui.Show(func() bool { return st.subGoogleCustom.Get() }, func() {
							ui.Field("Google Translate API Key", func() {
								in := lobePasswordInput(st.subGoogleKey, staticStr(""), staticBool(false), staticBool(false))
								in.Label("Google Translate API Key")
								in.OnChange(func() {
									st.commitTranslator(func() { a.settings.subGoogleKey = st.subGoogleKey.Peek() })
								})
								in.Style(s.Width(s.Fill))
							})
						})
					case "DeepL":
						// APTV Ch. 9.3: DeepL ships a built-in credential; the key fields only
						// appear after the user opts into their own key (subDeepLCustom).
						ui.Field(st.trs("使用自定义 DeepL Key"), func() {
							sw := choice.Switch(st.subDeepLCustom, choice.SwitchProps{Label: st.trs("切换自定义 DeepL Key")})
							sw.OnChange(func() {
								v := st.subDeepLCustom.Peek()
								st.commitTranslator(func() { a.settings.subDeepLCustom = v })
							})
						})
						ui.Show(func() bool { return st.subDeepLCustom.Get() }, func() {
							ui.Field("DeepL Auth Key", func() {
								in := lobePasswordInput(st.subDeepLKey, staticStr("xxxx:fx"), staticBool(false), staticBool(false))
								in.Label("DeepL Auth Key")
								in.OnChange(func() {
									st.commitTranslator(func() { a.settings.subDeepLKey = st.subDeepLKey.Peek() })
								})
								in.Style(s.Width(s.Fill))
							})
							endpointField := ui.Field(st.trs("自定义端点（可选）"), func() {
								in := lobeInput(st.subDeepLEndpoint, staticStr(st.trs("留空自动选择")), staticBool(false), func() bool {
									return settingsTranslatorURLError(st.subDeepLEndpoint.Get()) != ""
								})
								in.Label(st.trs("自定义端点（可选）"))
								in.OnChange(func() {
									st.commitTranslatorEndpointDraft(st.subDeepLEndpoint, func(u *uiSettings, v string) {
										u.subDeepLEndpoint = v
									})
								})
								in.Style(s.Width(s.Fill))
							})
							endpointField.Error(func() string {
								tmpl, args := settingsTranslatorURLValidation(st.subDeepLEndpoint.Get())
								return st.formatValidationMsg(tmpl, args)
							})
						})
						ui.Show(func() bool { return !st.subDeepLCustom.Get() }, func() {
							ui.Field(st.trs("内置翻译服务"), func() {
								ui.Text(tr("使用内置 DeepL 凭据，无需填写 Key")).Style(s.FontSize(12), lobeDescriptionColor())
							})
						})
					case "腾讯":
						ui.Field("SecretId", func() {
							in := lobeInput(st.subTencentID, staticStr(""), staticBool(false), staticBool(false))
							in.Label("SecretId")
							in.OnChange(func() {
								st.commitTranslator(func() { a.settings.subTencentID = st.subTencentID.Peek() })
							})
							in.Style(s.Width(s.Fill))
						})
						ui.Field("SecretKey", func() {
							in := lobePasswordInput(st.subTencentKey, staticStr(""), staticBool(false), staticBool(false))
							in.Label("SecretKey")
							in.OnChange(func() {
								st.commitTranslator(func() { a.settings.subTencentKey = st.subTencentKey.Peek() })
							})
							in.Style(s.Width(s.Fill))
						})
						ui.Field(st.trs("地域"), func() {
							in := lobeInput(st.subTencentRegion, staticStr("ap-guangzhou"), staticBool(false), staticBool(false))
							in.Label(st.trs("地域"))
							in.OnChange(func() {
								st.commitTranslator(func() { a.settings.subTencentRegion = st.subTencentRegion.Peek() })
							})
							in.Style(s.Width(s.Fill))
						})
					case "MTranServer":
						// APTV Ch. 9.3: without a custom server the built-in https://mt.aptv.app
						// is used, so the URL/Token fields stay hidden and the address is shown.
						ui.Field(st.trs("使用自定义 MTranServer"), func() {
							sw := choice.Switch(st.subMTranCustom, choice.SwitchProps{Label: st.trs("切换自定义 MTranServer")})
							sw.OnChange(func() {
								v := st.subMTranCustom.Peek()
								st.commitTranslator(func() { a.settings.subMTranCustom = v })
							})
						})
						ui.Show(func() bool { return st.subMTranCustom.Get() }, func() {
							mtranField := ui.Field(st.trs("服务器地址"), func() {
								in := lobeInput(st.subMTranURL, staticStr("http://127.0.0.1:8989"), staticBool(false), func() bool {
									return settingsTranslatorURLError(st.subMTranURL.Get()) != ""
								})
								in.Label(st.trs("服务器地址"))
								in.OnChange(func() {
									st.commitTranslatorEndpointDraft(st.subMTranURL, func(u *uiSettings, v string) {
										u.subMTranURL = v
									})
								})
								in.Style(s.Width(s.Fill))
							})
							mtranField.Error(func() string {
								tmpl, args := settingsTranslatorURLValidation(st.subMTranURL.Get())
								return st.formatValidationMsg(tmpl, args)
							})
							ui.Field(st.trs("API Token（可选）"), func() {
								in := lobePasswordInput(st.subMTranKey, staticStr(""), staticBool(false), staticBool(false))
								in.Label(st.trs("API Token（可选）"))
								in.OnChange(func() {
									st.commitTranslator(func() { a.settings.subMTranKey = st.subMTranKey.Peek() })
								})
								in.Style(s.Width(s.Fill))
							})
						})
						ui.Show(func() bool { return !st.subMTranCustom.Get() }, func() {
							ui.Field(st.trs("内置服务地址"), func() {
								lobeTag(defaultMTranServerIndicator, display.TagInfo, display.TagFilled)
							})
						})
					case "LLM":
						llmURLField := ui.Field(st.trs("OpenAI 兼容 Base URL"), func() {
							in := lobeInput(st.subLLMBaseURL, staticStr("https://api.openai.com/v1"), staticBool(false), func() bool {
								return settingsTranslatorURLError(st.subLLMBaseURL.Get()) != ""
							})
							in.Label(st.trs("OpenAI 兼容 Base URL"))
							in.OnChange(func() {
								st.commitTranslatorEndpointDraft(st.subLLMBaseURL, func(u *uiSettings, v string) {
									u.subLLMBaseURL = v
								})
							})
							in.Style(s.Width(s.Fill))
						})
						llmURLField.Error(func() string {
							tmpl, args := settingsTranslatorURLValidation(st.subLLMBaseURL.Get())
							return st.formatValidationMsg(tmpl, args)
						})
						ui.Field("API Key", func() {
							in := lobePasswordInput(st.subLLMKey, staticStr(""), staticBool(false), staticBool(false))
							in.Label("API Key")
							in.OnChange(func() {
								st.commitTranslator(func() { a.settings.subLLMKey = st.subLLMKey.Peek() })
							})
							in.Style(s.Width(s.Fill))
						})
						ui.Field(st.trs("模型名称"), func() {
							in := lobeInput(st.subLLMModel, staticStr("gpt-4o-mini / qwen-turbo"), staticBool(false), staticBool(false))
							in.Label(st.trs("模型名称"))
							in.OnChange(func() {
								st.commitTranslator(func() { a.settings.subLLMModel = st.subLLMModel.Peek() })
							})
							in.Style(s.Width(s.Fill))
						})
						ui.Field(st.trs("携带上下文语境"), func() {
							ui.Row().Style(s.Align(s.Center), s.Gap(10)).Children(func() {
								sw := choice.Switch(st.subLLMEnableCtx, choice.SwitchProps{Label: st.trs("携带上下文语境")})
								sw.OnChange(func() {
									v := st.subLLMEnableCtx.Peek()
									st.commitTranslator(func() { a.settings.subLLMEnableCtx = v })
								})
								ui.Show(func() bool { return st.subLLMEnableCtx.Get() }, func() {
									ui.Text(tr("历史行数")).Style(s.FontSize(12), lobeSecondaryColor())
									lobeNumberInput(st.subLLMMaxCtx, 1, 20, 1, staticBool(false), func(v float64) {
										st.commitTranslator(func() { a.settings.subLLMMaxCtx = v })
									})
								})
							})
						})
						ui.Field(st.trs("关闭思考模式"), func() {
							sw := choice.Switch(st.subLLMDisableThink, choice.SwitchProps{Label: st.trs("关闭思考模式")})
							sw.OnChange(func() {
								v := st.subLLMDisableThink.Peek()
								st.commitTranslator(func() { a.settings.subLLMDisableThink = v })
							})
						})
					}
				})
				ui.Show(func() bool { return st.subTestResult.Get() != "" }, func() {
					feedback.Alert(func() string { return st.subTestResult.Get() }, feedback.AlertProps{Type: feedback.Success})
				})
				ui.Show(func() bool { return st.subTestErr.Get() != "" }, func() {
					feedback.Alert(func() string { return st.subTestErr.Get() }, feedback.AlertProps{Type: feedback.Error})
				})
			})
		}).Style(s.Width(s.Fill), st.scrollMaxAttr(340, 220, 160))
		ui.Row().Style(s.Justify(s.End), s.Gap(8), s.NoShrink(true)).Children(func() {
			action.Button(tr("检测翻译服务"), action.ButtonProps{
				Variant: action.Primary,
			}).Disabled(func() bool { return st.subTestBusy.Get() }).OnClick(func() {
				a.testSubtitleTranslationAsync()
			})
		})
	})
}

func (a *app) renderSettingsProxySheet(st *settingsState) {
	tr := st.tr
	title := st.trs("添加代理")
	btnLbl := st.trs("添加代理")
	if a.proxyEditID != "" {
		title = st.trs("编辑代理")
		btnLbl = st.trs("更新代理")
	}
	submit := func() {
		a.saveUserProxyForm()
		st.project()
		a.publishUI(changeSettings)
	}
	clearErr := func() {
		a.proxyFormErr = ""
		st.proxyFormErr.Set("")
	}
	fieldInput := func(label, placeholder string, sig *ui.Signal[string]) {
		ui.Field(label, func() {
			in := lobeInput(sig, staticStr(placeholder), staticBool(false), func() bool { return st.proxyFormErr.Get() != "" })
			in.Label(label)
			in.OnChange(func() {
				switch label {
				case st.trs("名称"):
					a.proxyFormName = sig.Peek()
				case st.trs("服务器地址 *"):
					a.proxyFormHost = sig.Peek()
				case st.trs("端口 *"):
					a.proxyFormPort = sig.Peek()
				case st.trs("用户名"):
					a.proxyFormUser = sig.Peek()
				}
				clearErr()
			})
			in.OnSubmit(submit)
			in.Style(s.Width(s.Fill))
		}).Style(s.Grow(1), s.MinWidth(0))
	}
	ui.Column().Style(st.sheetWidthAttr(460), s.Gap(12)).Children(func() {
		lobeModalHeader(staticStr(title), staticBool(false), "sub-proxy-close", tr("取消"), func() {
			a.clearProxySheetState()
			a.settingsSubSheet = ""
			st.sheetOpen.Set(false)
			a.publishUI(changeSettings)
		})
		// The form scrolls inside a bounded height so a short window never pushes the
		// save button out of reach (Agy #2 P2-4).
		layout.ScrollArea(layout.ScrollAreaProps{}, func() {
			ui.Column().Style(s.Width(s.Fill), s.Gap(10), s.Padding(0, 4, 4, 0)).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
					fieldInput(st.trs("名称"), st.trs("例如：香港线路（可选）"), st.proxyFormName)
					ui.Field(st.trs("类型"), func() {
						lobeSelectString(st.proxyFormType, staticStrings(supportedUserProxyTypes), 120, staticBool(false), func(v string) {
							a.proxyFormType = v
							clearErr()
						})
					}).Style(s.NoShrink(true))
				})
				ui.Row().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
					fieldInput(st.trs("服务器地址 *"), "127.0.0.1", st.proxyFormHost)
					fieldInput(st.trs("端口 *"), "7890", st.proxyFormPort)
				})
				ui.Row().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
					fieldInput(st.trs("用户名"), st.trs("可选"), st.proxyFormUser)
					label := st.trs("密码")
					ui.Field(label, func() {
						in := lobePasswordInput(st.proxyFormPass, staticStr(st.trs("可选")), staticBool(false), func() bool {
							return st.proxyFormErr.Get() != ""
						})
						in.Label(label)
						in.OnChange(func() {
							a.proxyFormPass = st.proxyFormPass.Peek()
							clearErr()
						})
						in.OnSubmit(submit)
						in.Style(s.Width(s.Fill))
					}).Style(s.Grow(1), s.MinWidth(0))
				})
				ui.Show(func() bool { return st.proxyFormErr.Get() != "" }, func() {
					feedback.Alert(func() string { return st.proxyFormErr.Get() }, feedback.AlertProps{Type: feedback.Error})
				})
			})
		}).Style(s.Width(s.Fill), st.scrollMaxAttr(360, 210, 160))
		ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8), s.NoShrink(true)).Children(func() {
			action.Button(staticStr(btnLbl), action.ButtonProps{
				Variant: action.Primary,
			}).OnClick(submit)
		})
	})
}

// settingsShortcutBadgeKey follows one shortcut row's recorder and binding in
// place; a change only remakes that row's badge, never its sibling buttons.
// Epoch is read in the key function so a registry change (恢复默认, 清除,
// ResetAll, conflict replacement) re-evaluates the key and repaints the badge
// even though BindingFor itself is not reactive. Epoch stays out of the struct
// so an unrelated row's recorder blur, which bumps the epoch without moving
// this row's binding, does not remake this badge mid-click.
type settingsShortcutBadgeKey struct {
	Recording bool
	Binding   ShortcutBinding
}
