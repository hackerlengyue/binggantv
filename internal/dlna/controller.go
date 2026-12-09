package dlna

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type CastState string

const (
	CastIdle       CastState = "idle"
	CastPreparing  CastState = "preparing"
	CastConnecting CastState = "connecting"
	CastCasting    CastState = "casting"
	CastStopping   CastState = "stopping"

	nonHTTPWarning      = "当前频道不是 http/https 地址，多数电视无法直接打开，可能投屏后没有画面。如无法播放请开启「增强投屏」"
	castFailure         = "投屏失败。可能的原因：\n1. 当前频道需要特定的 header 才可以播放；\n2. 投屏设备所使用的播放器不支持解码该频道；\n3. 当前频道只能在特定的网络环境下播放，如 IPv6。\n请检查频道与投屏设备的网络连接，或尝试开启「增强投屏」。"
	cleanupTimeout      = 2 * time.Second
	defaultPollInterval = 4 * time.Second
	monitorPollTimeout  = 3 * time.Second
)

type CastStatus struct {
	State      CastState
	DeviceID   string
	DeviceName string
	StreamURL  string
	Enhanced   bool
	Error      string
	Warning    string
}

// RelayFunc starts a LAN relay. Its context stays active until the cast ends.
// The returned stop function releases the relay's resources.
type RelayFunc func(ctx context.Context, rawURL string, headers map[string]string) (lanURL string, stop func(), err error)

var (
	ErrDeviceClaimed = errors.New("该设备正在被另一个投屏占用")
	ErrNoActiveCast  = errors.New("当前没有正在进行的投屏")
	// ErrRelayRequired indicates enhanced relay startup failed on a proxied/credentialed route
	// that must not fall back to sending the original URL directly to the TV renderer.
	ErrRelayRequired = errors.New("增强投屏中继启动失败，当前频道已配置代理或凭据，禁止回退直连")
	// ErrPreloadQueueFull reports that the renderer cannot report its current
	// track and the session already retains the maximum number of preloaded
	// relays. Queuing another entry would force one that may still be playing to
	// close, so the preload is rejected instead.
	ErrPreloadQueueFull = errors.New("设备暂不支持查询当前曲目，已达到预加载保留上限")
	// ErrStaleTrack reports that a playback command bound with
	// WithExpectedTrackURI arrived after the active cast had already advanced
	// to a different track, so the command was rejected before reaching the
	// renderer.
	ErrStaleTrack = errors.New("投屏曲目已切换，定位请求已取消")

	claimMu          sync.Mutex
	claimedDeviceIDs = make(map[string]struct{})
)

// ResolveCastURL starts the enhanced relay when available. Headerless casts may
// use the original address. A non-nil stop function denotes an active relay.
func ResolveCastURL(ctx context.Context, rawURL string, headers map[string]string, enhanced bool, relay RelayFunc) (address string, stop func(), warning string, err error) {
	if err := ctx.Err(); err != nil {
		return "", nil, "", err
	}
	rawURL = strings.TrimSpace(rawURL)
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || (parsed.Host == "" && parsed.Opaque == "" && parsed.Path == "") {
		return "", nil, "", errors.New("频道播放地址无效")
	}
	if (parsed.Scheme == "http" || parsed.Scheme == "https") && !isHTTPURL(parsed) {
		return "", nil, "", errors.New("频道播放地址无效")
	}
	if enhanced {
		warning = "增强投屏启动失败，已尝试使用原频道地址。"
		if relay != nil {
			lanURL, cleanup, relayErr := relay(ctx, rawURL, maps.Clone(headers))
			relayURL, urlErr := parseHTTPURL(lanURL)
			if relayErr == nil && urlErr == nil && ctx.Err() == nil {
				if !dlnaHostAllowed(relayURL.Hostname(), false) {
					if cleanup != nil {
						cleanup()
					}
					return "", nil, "", errors.New("增强投屏中继未提供电视可访问的局域网地址")
				}
				if cleanup == nil {
					cleanup = func() {}
				}
				return lanURL, cleanup, "", nil
			}
			if cleanup != nil {
				cleanup()
			}
			if err := ctx.Err(); err != nil {
				return "", nil, "", err
			}
			if errors.Is(relayErr, ErrRelayRequired) {
				return "", nil, "", relayErr
			}
		}
	}
	if len(headers) > 0 {
		return "", nil, "", ErrRelayRequired
	}
	if !isHTTPURL(parsed) {
		warning += nonHTTPWarning
	}
	return rawURL, nil, warning, nil
}

// Controller owns one cast at a time. Its zero value is ready to use.
type Controller struct {
	client Client

	mu             sync.Mutex
	status         CastStatus
	castRequestID  uint64
	closedAtID     uint64
	cancelRequest  context.CancelFunc
	cancelCommands context.CancelFunc
	closeCtx       context.Context
	cancelClose    context.CancelFunc
	stopping       *inFlightStop
	pollInterval     time.Duration
	onExternalStop   func(castID uint64)
	onPositionUpdate func(castID uint64, pos PositionInfo)
	positionEpoch    uint64 // monotonic ordering epoch for Cast/Seek/SetNext vs polled PositionInfo, guarded by mu

	// The command gate orders SOAP calls and protects the active session.
	// Holding it across teardown keeps a stale Stop from interrupting a new cast.
	lastContact time.Time // last successful user command, guarded by gate
	gateOnce    sync.Once
	gate        chan struct{}
	active      *castSession
	pending     *sessionResources
	tearingDown *castSession

	// detachedStops keeps explicit Stop owners discoverable by cast session
	// ID from the moment they detach the session until they publish its
	// terminal outcome. A replacement Cast clears c.stopping as soon as it
	// begins, so a later Stop bound to the detached session would otherwise
	// miss the owner that is still running its renderer teardown.
	detachedStops map[uint64]*inFlightStop // guarded by mu

	externalTeardownDone chan struct{} // guarded by mu
}

// castStopOutcome records the terminal result of tearing down one cast
// session. It is shared by the session and by every coalesced stop that
// targets it, so a waiter that misses the attempt which actually finished the
// teardown can still report its result instead of a spurious ErrNoActiveCast.
// The record is garbage collected with the session and its last waiter.
type castStopOutcome struct {
	done bool
	err  error

	// activeStop is the explicit Stop attempt currently tearing this session
	// down. A replacement Cast clears Controller.stopping so stops of the new
	// cast start a fresh attempt, but followers of this session keep waiting
	// on this pointer for the explicit Stop's final wrapped result. Only an
	// attempt that has actually detached the session blocks terminal
	// publication; an attempt still waiting for the command gate leaves the
	// result to whichever path really detaches the session.
	activeStop *inFlightStop

	// replaced records that a newer cast retired this session while no
	// explicit Stop owned its teardown. The old renderer's best-effort Stop
	// error says nothing about the cast the caller asked to stop, so unbound
	// followers report success while bound followers report ErrNoActiveCast.
	replaced bool

	// cleanupDone is set when an external STOPPED retired the session while
	// async cleanup still holds the device claim. Followers wait for it before
	// reporting success, so a returned Stop means the device is free.
	cleanupDone <-chan struct{}
}

// inFlightStop is one coalesced Stop teardown. The leader publishes err for
// every waiter. sessionOriginID names the stable cast session the stop targets
// and outcome receives its terminal teardown result. When the leader is
// canceled while its cast is still live, restoreCanceledStop rewrites the
// session's request generation but leaves both values untouched, so live
// waiters can follow the same session and finish the teardown instead of
// inheriting the canceled leader's error or touching a replacement cast.
type inFlightStop struct {
	sessionOriginID uint64
	outcome         *castStopOutcome
	done            chan struct{}
	err             error
	restored        bool
	// detached records that this attempt actually detached the session it
	// targets. Only such an attempt owns the session's terminal outcome; an
	// attempt that merely registered itself must not block a replacement
	// Cast, an external STOPPED or Close that really detaches the session
	// from publishing its retirement.
	detached bool // guarded by Controller.mu

	// bindingDependent records that this attempt never detached the session and
	// instead resolved through a replacement retirement. That retirement means
	// different things to differently bound callers: a caller bound to the
	// retired session reports ErrNoActiveCast while an unbound caller reports
	// success. Coalesced waiters must apply their own binding instead of
	// inheriting the leader's.
	bindingDependent bool // guarded by Controller.mu

	// retryWaiters records that this attempt exited before detaching the
	// session and without a terminal outcome published yet (for example, the
	// leader's own context was canceled while a pending replacement Cast had
	// already advanced c.castRequestID, preventing restoreCanceledStop). Live
	// waiters must never inherit the leader's cancellation; they re-enter the
	// loop as followers to observe the live controller/retirement state with
	// their own binding.
	retryWaiters bool // guarded by Controller.mu
}

// stopDetachHook, stopGateHook, stopRestoreHook and retireStaleHook are test
// seams for the coalesced-Stop state machine and the canceled replacement
// cleanup. They are nil in production. A test installs one to pause a Stop
// leader or a stale-session cleanup at the exact point an interleaving under
// test requires; the hooks must only block and must never call back into the
// Controller.
var (
	stopDetachHook  func()
	stopGateHook    func()
	stopRestoreHook func()
	retireStaleHook func()
)

// maxRetainedRelays bounds the queued relays a session keeps alive when the
// renderer's current track cannot be confirmed. Retention never evicts an
// older relay: a relay the renderer might still be playing is too expensive to
// close silently, so once the cap is reached a further preload is rejected
// with ErrPreloadQueueFull instead.
const maxRetainedRelays = 3

type sessionResources struct {
	key         string
	releaseOnce sync.Once

	// relayMu guards the session's LAN relays. A relay is closed only once the
	// renderer is confirmed to have left it (or the session ends): the renderer
	// can still be playing a SetNext queue entry when the next one is queued.
	relayMu            sync.Mutex
	closed             bool
	activeRelay        *relayHandle   // relay backing the entry that was cast
	promotedRelay      *relayHandle   // queued relay the renderer has advanced to
	nextRelay          *relayHandle   // relay backing the queued SetNextAVTransportURI entry
	nextURI            string         // renderer URI served by nextRelay
	nextAmbiguous      bool           // nextRelay was installed after an ambiguous SetNext outcome
	ambiguousPrevRelay *relayHandle   // prior queued relay kept when an ambiguous timeout hits retention cap
	ambiguousPrevURI   string         // renderer URI served by ambiguousPrevRelay
	queuedTrackURI     string         // renderer URI last queued via SetNext (relayed or direct)
	retainedRelays     []*relayHandle // queued relays whose transition could not be confirmed

	// openHomeEntryID is the playlist entry a cast inserted on an OpenHome
	// renderer, so teardown removes only that entry instead of clearing the
	// user's playlist.
	openHomeEntryID atomic.Uint64
}

// relayHandle closes a LAN relay exactly once.
type relayHandle struct {
	once sync.Once
	stop func()
}

func (h *relayHandle) close() {
	if h == nil || h.stop == nil {
		return
	}
	h.once.Do(h.stop)
}

func newRelayHandle(stop func()) *relayHandle {
	if stop == nil {
		return nil
	}
	return &relayHandle{stop: stop}
}

// queuedRelay returns the relay backing the queued SetNext entry, if any.
func (r *sessionResources) queuedRelay() (*relayHandle, string) {
	if r == nil {
		return nil, ""
	}
	r.relayMu.Lock()
	defer r.relayMu.Unlock()
	return r.nextRelay, r.nextURI
}

// queuedRelayState returns the queued SetNext relay, its URI, and whether it
// was retained after an ambiguous SetNext outcome.
func (r *sessionResources) queuedRelayState() (*relayHandle, string, bool) {
	if r == nil {
		return nil, "", false
	}
	r.relayMu.Lock()
	defer r.relayMu.Unlock()
	return r.nextRelay, r.nextURI, r.nextAmbiguous
}

// markQueuedRelayAmbiguous flags the current queued relay as ambiguous without
// closing it (for example, when a direct-URL SetNext times out while a prior
// relayed entry is still queued).
func (r *sessionResources) markQueuedRelayAmbiguous() {
	if r == nil {
		return
	}
	r.relayMu.Lock()
	if !r.closed && r.nextRelay != nil {
		r.nextAmbiguous = true
	}
	r.relayMu.Unlock()
}

// ambiguousPreviousRelay returns the prior queued relay preserved in the
// bounded overflow slot after an ambiguous SetNext at retention cap, if any.
func (r *sessionResources) ambiguousPreviousRelay() (*relayHandle, string) {
	if r == nil {
		return nil, ""
	}
	r.relayMu.Lock()
	defer r.relayMu.Unlock()
	return r.ambiguousPrevRelay, r.ambiguousPrevURI
}

// retireAmbiguousPrevious closes and clears the preserved ambiguous previous
// relay once the renderer confirms it is neither playing nor queued.
func (r *sessionResources) retireAmbiguousPrevious() {
	if r == nil {
		return
	}
	r.relayMu.Lock()
	prev := r.ambiguousPrevRelay
	r.ambiguousPrevRelay = nil
	r.ambiguousPrevURI = ""
	r.relayMu.Unlock()
	prev.close()
}

// promoteQueuedRelay records that the renderer advanced to the queued entry.
// Every relay the renderer has left (the initially cast one, any previously
// promoted entry, any ambiguous previous relay, and every retained relay whose
// transition stayed unconfirmed earlier) is closed; the promoted relay itself
// stays open. Once the renderer is confirmed on the queued entry, no retained
// relay can still be playing, so keeping them would leak LAN relay servers and
// permanently consume the retention budget.
func (r *sessionResources) promoteQueuedRelay() {
	if r == nil {
		return
	}
	r.relayMu.Lock()
	if r.nextRelay == nil {
		r.relayMu.Unlock()
		return
	}
	previous := r.promotedRelay
	active := r.activeRelay
	ambigPrev := r.ambiguousPrevRelay
	retained := r.retainedRelays
	r.promotedRelay = r.nextRelay
	r.activeRelay = nil
	r.nextRelay = nil
	r.nextURI = ""
	r.nextAmbiguous = false
	r.ambiguousPrevRelay = nil
	r.ambiguousPrevURI = ""
	r.queuedTrackURI = ""
	r.retainedRelays = nil
	r.relayMu.Unlock()
	previous.close()
	active.close()
	ambigPrev.close()
	for _, handle := range retained {
		handle.close()
	}
}

// promoteMatchingRelay promotes whichever tracked candidate relay (queued or
// ambiguous-previous) matches trackURI under normalized URI comparison and
// reports whether a promotion occurred. Promoting ambiguousPrevRelay keeps
// nextRelay open because the renderer may have advanced to the previous item
// while also installing nextRelay as its new NextURI.
func (r *sessionResources) promoteMatchingRelay(trackURI string) bool {
	if r == nil || positionProbeInconclusive(trackURI) {
		return false
	}
	r.relayMu.Lock()
	if r.nextRelay != nil && SameMediaURI(trackURI, r.nextURI) {
		previous := r.promotedRelay
		active := r.activeRelay
		ambigPrev := r.ambiguousPrevRelay
		retained := r.retainedRelays
		r.promotedRelay = r.nextRelay
		r.activeRelay = nil
		r.nextRelay = nil
		r.nextURI = ""
		r.nextAmbiguous = false
		r.ambiguousPrevRelay = nil
		r.ambiguousPrevURI = ""
		r.queuedTrackURI = ""
		r.retainedRelays = nil
		r.relayMu.Unlock()
		previous.close()
		active.close()
		ambigPrev.close()
		for _, handle := range retained {
			handle.close()
		}
		return true
	}
	if r.ambiguousPrevRelay != nil && SameMediaURI(trackURI, r.ambiguousPrevURI) {
		previous := r.promotedRelay
		active := r.activeRelay
		retained := r.retainedRelays
		r.promotedRelay = r.ambiguousPrevRelay
		r.activeRelay = nil
		r.ambiguousPrevRelay = nil
		r.ambiguousPrevURI = ""
		r.retainedRelays = nil
		r.relayMu.Unlock()
		previous.close()
		active.close()
		for _, handle := range retained {
			handle.close()
		}
		return true
	}
	r.relayMu.Unlock()
	return false
}

// retainQueuedRelay keeps a queued relay whose transition could not be
// confirmed alive until the session ends instead of closing a relay the
// renderer might still be playing. It reports ErrPreloadQueueFull — leaving
// the queued relay installed and every retained relay open — once the
// retention cap has been reached.
func (r *sessionResources) retainQueuedRelay() error {
	if r == nil {
		return nil
	}
	r.relayMu.Lock()
	defer r.relayMu.Unlock()
	handle := r.nextRelay
	if handle == nil {
		return nil
	}
	if len(r.retainedRelays) >= maxRetainedRelays {
		return ErrPreloadQueueFull
	}
	r.nextRelay = nil
	r.nextURI = ""
	r.nextAmbiguous = false
	r.retainedRelays = append(r.retainedRelays, handle)
	return nil
}

// retainedCount reports how many unconfirmed queued relays the session keeps
// alive. It never exposes the handles, so callers cannot close them early.
func (r *sessionResources) retainedCount() int {
	if r == nil {
		return 0
	}
	r.relayMu.Lock()
	defer r.relayMu.Unlock()
	return len(r.retainedRelays)
}

// keepAmbiguousRelay installs handle as the ambiguous queued relay while
// preserving previous (when still queued) either in retainedRelays or, if the
// retention cap is already full, in the single bounded ambiguousPrevRelay slot
// so a timed-out SetNext never kills a prior relay the renderer may still need.
func (r *sessionResources) keepAmbiguousRelay(previous, handle *relayHandle, uri string) {
	if r == nil {
		handle.close()
		return
	}
	r.relayMu.Lock()
	if r.closed {
		r.relayMu.Unlock()
		handle.close()
		return
	}
	var displaced *relayHandle
	if r.nextRelay != nil && r.nextRelay == previous {
		if len(r.retainedRelays) < maxRetainedRelays {
			r.retainedRelays = append(r.retainedRelays, r.nextRelay)
		} else if r.ambiguousPrevRelay == nil {
			r.ambiguousPrevRelay = r.nextRelay
			r.ambiguousPrevURI = r.nextURI
		} else {
			displaced = r.nextRelay
		}
	} else {
		displaced = r.nextRelay
	}
	r.nextRelay = handle
	r.nextURI = ""
	if handle != nil {
		r.nextURI = uri
		r.nextAmbiguous = true
	} else {
		r.nextAmbiguous = false
	}
	r.relayMu.Unlock()
	displaced.close()
}

// replaceNextRelay installs handle as the queued entry's relay, closing the
// entry it supersedes. Callers confirm first that the renderer is not playing
// that entry (see Controller.settleQueuedRelay).
func (r *sessionResources) replaceNextRelay(handle *relayHandle, uri string) {
	if r == nil {
		handle.close()
		return
	}
	r.relayMu.Lock()
	if r.closed {
		r.relayMu.Unlock()
		handle.close()
		return
	}
	previous := r.nextRelay
	r.nextRelay = handle
	r.nextURI = ""
	r.nextAmbiguous = false
	if handle != nil {
		r.nextURI = uri
	}
	r.relayMu.Unlock()
	previous.close()
}

func (r *sessionResources) setQueuedTrackURI(uri string) {
	if r == nil {
		return
	}
	r.relayMu.Lock()
	if !r.closed {
		r.queuedTrackURI = strings.TrimSpace(uri)
	}
	r.relayMu.Unlock()
}

func (r *sessionResources) queuedTrack() string {
	if r == nil {
		return ""
	}
	r.relayMu.Lock()
	defer r.relayMu.Unlock()
	return r.queuedTrackURI
}

func (r *sessionResources) setOpenHomeEntry(id uint64) {
	if r == nil {
		return
	}
	r.openHomeEntryID.Store(id)
}

func (r *sessionResources) openHomeEntry() uint64 {
	if r == nil {
		return 0
	}
	return r.openHomeEntryID.Load()
}

func (r *sessionResources) release() {
	if r == nil || r.key == "" {
		return
	}
	r.releaseOnce.Do(func() {
		releaseDevice(r.key)
	})
}

func (r *sessionResources) closeRelay() {
	if r == nil {
		return
	}
	r.relayMu.Lock()
	r.closed = true
	active, promoted, next, ambigPrev := r.activeRelay, r.promotedRelay, r.nextRelay, r.ambiguousPrevRelay
	retained := r.retainedRelays
	r.activeRelay, r.promotedRelay, r.nextRelay, r.ambiguousPrevRelay = nil, nil, nil, nil
	r.nextURI = ""
	r.nextAmbiguous = false
	r.ambiguousPrevURI = ""
	r.queuedTrackURI = ""
	r.retainedRelays = nil
	r.relayMu.Unlock()
	active.close()
	promoted.close()
	next.close()
	ambigPrev.close()
	for _, handle := range retained {
		handle.close()
	}
}

type castSession struct {
	// originID is the session's stable identity, assigned once at activation.
	// restoreCanceledStop never changes it, so bound commands and coalesced
	// stops keep targeting the same cast across a canceled leader's restore.
	originID uint64
	// requestID is the current teardown generation. It is rewritten when a
	// canceled Stop restores the session; monitors and lifecycle checks use it.
	requestID   uint64
	device      Device
	key         string
	stopRelay   func()
	commandsCtx      context.Context
	resources        *sessionResources
	stopOutcome      *castStopOutcome
	lastPosition     PositionInfo
	hasLastPosition  bool
	observedTrackURI string
	trackAdvanced    bool
}

// recordStopOutcome publishes the session's terminal teardown result. The
// caller must hold c.mu. A Stop leader records the result it returns to its
// waiters after the session has been detached, so followers that missed that
// attempt observe the same outcome.
//
// It never overwrites a terminal record: an external STOPPED or Close may have
// published one already, and an explicit Stop leader that already detached the
// session still owns (and wraps) the result while its teardown runs. A
// best-effort renderer error must not replace either. A Stop that has only
// registered itself, without detaching the session yet, does not block this
// publication: the path that actually detaches the session owns the terminal
// result, so a replacement Cast, an external STOPPED or Close can retire a
// session an explicit Stop is still waiting on the command gate to reach.
func (s *castSession) recordStopOutcome(err error) {
	if s == nil || s.stopOutcome == nil {
		return
	}
	outcome := s.stopOutcome
	if outcome.done || outcome.activeStopOwnsTeardown() {
		return
	}
	outcome.done = true
	outcome.err = err
}

// recordRetiredOutcome publishes that the cast lifecycle retired this session
// with a best-effort renderer Stop, not an explicit Stop. The caller must hold
// c.mu. Unbound waiters report success: the replacement cast keeps playing, so
// the old renderer's stop error is not the result they asked for. Bound
// waiters report ErrNoActiveCast. A terminal record already published (by
// Close, an external STOPPED, a finished Stop, or an earlier retirement) is
// kept, and an explicit Stop leader that has already detached the session
// still owns the result while its teardown runs.
func (s *castSession) recordRetiredOutcome() {
	if s == nil || s.stopOutcome == nil {
		return
	}
	outcome := s.stopOutcome
	if outcome.done || outcome.activeStopOwnsTeardown() {
		return
	}
	outcome.replaced = true
	outcome.done = true
	outcome.err = nil
}

// activeStopOwnsTeardown reports whether an explicit Stop that has actually
// detached the session is still running its renderer teardown and will publish
// the terminal result itself. A Stop that only registered before acquiring the
// command gate does not own the result yet.
func (o *castStopOutcome) activeStopOwnsTeardown() bool {
	return o.activeStop != nil && o.activeStop.detached
}

func (s *castSession) release() {
	if s == nil {
		return
	}
	if s.resources != nil {
		s.resources.release()
		return
	}
	if s.key != "" {
		releaseDevice(s.key)
	}
}

func (s *castSession) closeRelay() {
	if s == nil {
		return
	}
	if s.resources != nil {
		s.resources.closeRelay()
		return
	}
	if s.stopRelay != nil {
		s.stopRelay()
	}
}

// openHomeEntry returns the playlist entry this cast inserted, if any.
func (s *castSession) openHomeEntry() uint64 {
	if s == nil || s.resources == nil {
		return 0
	}
	return s.resources.openHomeEntry()
}

func NewController(client *Client) *Controller {
	c := &Controller{}
	if client != nil {
		c.client = *client
	}
	return c
}

func (c *Controller) Status() CastStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	status := c.status
	if status.State == "" {
		status.State = CastIdle
	}
	return status
}

// ActiveCastID returns the active session's stable ID, or zero if there is no
// active cast. The ID survives a canceled Stop restoring the session and is
// never reused by a later cast, so commands bound to it keep targeting the
// same session.
func (c *Controller) ActiveCastID() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		return 0
	}
	return c.active.originID
}

// SetPollInterval sets how often the casting monitor polls the renderer's
// transport state while a cast is active. A non-positive value restores the
// 4 second default. It is safe to call concurrently and between casts.
func (c *Controller) SetPollInterval(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d > 0 {
		c.pollInterval = d
	} else {
		c.pollInterval = 0
	}
}

// SetOnExternalStop registers the callback invoked with the cast ID after the
// renderer reported the cast stopped on its own (remote control, screensaver,
// standby). Callers can use it to release sleep locks and refresh UI state.
// Pass nil to clear the callback.
func (c *Controller) SetOnExternalStop(fn func(castID uint64)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onExternalStop = fn
}

// SetOnPositionUpdate registers the callback invoked with the active cast ID
// and polled renderer position whenever the casting monitor observes a
// GetPositionInfo update. Pass nil to clear the callback.
func (c *Controller) SetOnPositionUpdate(fn func(castID uint64, pos PositionInfo)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onPositionUpdate = fn
}

// LastPosition returns the most recent PositionInfo polled for castID, if that
// cast is still active and has produced at least one sample.
func (c *Controller) LastPosition(castID uint64) (PositionInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil || (castID != 0 && c.active.originID != castID) || !c.active.hasLastPosition {
		return PositionInfo{}, false
	}
	return c.active.lastPosition, true
}

// PositionEpoch returns the controller's current monotonic ordering epoch. It
// advances on Cast activation, successful Seek, and successful SetNext so UI
// callbacks can ignore polled PositionInfo samples captured before a seek.
func (c *Controller) PositionEpoch() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.positionEpoch
}

func (c *Controller) bumpPositionEpoch() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.positionEpoch++
	return c.positionEpoch
}

// QueuedStreamURL returns the renderer URI most recently queued on the active
// cast via SetNext (whether relayed or direct), or "" if none is queued.
func (c *Controller) QueuedStreamURL() string {
	c.mu.Lock()
	session := c.active
	c.mu.Unlock()
	if session == nil || session.resources == nil {
		return ""
	}
	return session.resources.queuedTrack()
}

type expectedCastIDKey struct{}
type expectedTrackURIKey struct{}

// WithExpectedCastID binds a control command to the given cast session.
// A zero ID rejects the command even if a new cast has since started.
func WithExpectedCastID(ctx context.Context, castID uint64) context.Context {
	return context.WithValue(ctx, expectedCastIDKey{}, castID)
}

// WithExpectedTrackURI binds a playback command (such as Seek) to the given
// renderer track URI. Checked under the command gate before sending the SOAP
// command, any observed move to a different track (under SameMediaURI) rejects
// the command with ErrStaleTrack.
func WithExpectedTrackURI(ctx context.Context, trackURI string) context.Context {
	trackURI = strings.TrimSpace(trackURI)
	if trackURI == "" {
		return ctx
	}
	return context.WithValue(ctx, expectedTrackURIKey{}, trackURI)
}

func (c *Controller) Cast(ctx context.Context, dev Device, title, streamURL string, headers map[string]string, enhanced bool, relay RelayFunc) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	status := CastStatus{State: CastPreparing, DeviceID: dev.ID, DeviceName: dev.FriendlyName, StreamURL: streamURL}
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	id, externalTeardownDone, err := c.beginCast(request, status, cancel)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			// A cast that fails or is canceled before retiring the previous
			// session must not leave that session behind: beginLocked already
			// canceled its command context, so it would keep the renderer
			// playing while Status reports idle.
			c.retireStaleSession(id)
			idle := CastStatus{State: CastIdle, Warning: status.Warning}
			if !errors.Is(err, context.Canceled) {
				idle.Error = castFailure
				if errors.Is(err, ErrDeviceClaimed) {
					idle.Error = "该设备正在被另一个投屏占用，请先结束当前投屏。"
				}
				err = fmt.Errorf("%s: %w", idle.Error, err)
			}
			c.setStatus(id, idle)
		}
		c.finish(id)
	}()

	if externalTeardownDone != nil {
		select {
		case <-externalTeardownDone:
		case <-request.Done():
			return request.Err()
		}
	}

	// Retire the previous cast before preparing the relay. Keep relay startup
	// outside the command gate so a superseding cast can proceed after canceling it.
	if err := c.lockCommands(request); err != nil {
		return err
	}
	if c.isCurrent(id) && request.Err() == nil {
		c.retire(id)
	}
	c.unlockCommands()
	if err := request.Err(); err != nil {
		return err
	}
	// OpenHome Playlist-only renderers have no AVTransport service; their
	// playlist control URL is the device address every SOAP call targets.
	controlURL := dev.AVTransportURL
	if dev.usesOpenHomePlaylist() {
		controlURL = dev.OpenHomePlaylistControlURL
	}
	if _, err := parseHTTPURL(controlURL); err != nil {
		return fmt.Errorf("投屏设备控制地址无效: %w", err)
	}

	relayCtx, cancelRelay := context.WithCancel(context.WithoutCancel(ctx))
	forwardCancellation := context.AfterFunc(request, cancelRelay)
	cleanupRelay := func() { cancelRelay() }
	defer func() {
		forwardCancellation()
		if cleanupRelay != nil {
			cleanupRelay()
		}
	}()

	address, stop, warning, err := ResolveCastURL(relayCtx, streamURL, headers, enhanced, relay)
	if err != nil {
		return err
	}
	if stop != nil {
		cleanupRelay = func() {
			cancelRelay()
			stop()
		}
	}
	status.StreamURL = address
	status.Warning = warning
	status.Enhanced = stop != nil

	if err := c.lockCommands(request); err != nil {
		return err
	}
	defer c.unlockCommands()
	status.State = CastConnecting
	if !c.setStatus(id, status) {
		return context.Canceled
	}
	if err := request.Err(); err != nil {
		return err
	}

	key := strings.TrimSpace(dev.ID)
	if key == "" {
		key = controlURL
	}
	res, err := c.claimPending(id, key, cleanupRelay)
	if err != nil {
		return err
	}
	cleanupRelay = res.closeRelay
	connected := false
	var openHomeEntry uint64
	var playbackTouched bool
	defer func() {
		if !connected {
			c.clearPending(res)
			res.release()
			// Remove the cast-owned playlist entry when the cast never became
			// active; a failed renderer start must not leave the entry behind.
			c.deleteOpenHomeEntry(id, dev, openHomeEntry)
		}
	}()
	openHomeEntry, playbackTouched, err = c.connectRenderer(request, dev, address, title)
	if err != nil {
		// Only stop the device when this cast could have started or modified
		// playback: a rejected OpenHome Insert must not interrupt the track the
		// user is already playing.
		if playbackTouched {
			c.stopDevice(id, dev, openHomeEntry)
		}
		return err
	}
	res.setOpenHomeEntry(openHomeEntry)

	// Detach the live relay from the caller's deadline before publishing it.
	forwardCancellation()
	status.State = CastCasting
	if err := c.activate(request, id, status, dev, res); err != nil {
		c.stopDevice(id, dev, openHomeEntry)
		return err
	}
	cleanupRelay = nil
	connected = true
	return nil
}

// connectRenderer loads streamURL into the renderer and starts playback. It
// returns the renderer-owned playlist entry ID for OpenHome devices, or zero
// when the renderer tracks the URI directly. playbackTouched reports whether the
// renderer may have started or modified playback, so a failed cast only stops a
// device it could have disturbed.
func (c *Controller) connectRenderer(ctx context.Context, dev Device, streamURL, title string) (entryID uint64, playbackTouched bool, err error) {
	// Every control request carries the device's verified discovery peer, so
	// the renderer is dialed where it was discovered even if its hostname's DNS
	// record changed since.
	ctx = dev.withPeerPin(ctx)
	if dev.usesOpenHomePlaylist() {
		return c.connectOpenHomeRenderer(ctx, dev, streamURL, title)
	}
	if err := c.client.SetAVTransportURIWithService(ctx, dev.AVTransportURL, dev.AVTransportService(), streamURL, title); err != nil {
		// The renderer may have accepted the URI before failing; the existing
		// recovery stops the device as before.
		return 0, true, err
	}
	return 0, true, c.client.PlayWithService(ctx, dev.AVTransportURL, dev.AVTransportService())
}

// connectOpenHomeRenderer starts a stream on an OpenHome Playlist-only
// renderer. OpenHome's Play, Pause and Stop actions take no arguments, and
// DeleteAll would erase the user's own playlist, so the stream is added as a
// cast-owned entry, selected with SeekId and then played. A failed start
// removes only the entry this cast inserted. When Insert itself is rejected the
// renderer's playlist and playback are untouched, so playbackTouched stays false
// and the caller must not stop the device.
func (c *Controller) connectOpenHomeRenderer(ctx context.Context, dev Device, streamURL, title string) (uint64, bool, error) {
	ctx = dev.withPeerPin(ctx)
	controlURL := dev.OpenHomePlaylistControlURL
	entryID, err := c.client.OpenHomeInsert(ctx, controlURL, 0, streamURL, BuildDIDLLite(title, streamURL))
	if err != nil {
		return 0, false, err
	}
	if err := c.client.OpenHomeSeekID(ctx, controlURL, entryID); err != nil {
		return entryID, true, err
	}
	return entryID, true, c.client.OpenHomePlay(ctx, controlURL)
}

// deleteOpenHomeEntry removes a cast-owned OpenHome playlist entry best
// effort. It uses its own bounded cleanup context because the command that
// created the entry may already be canceled. requestID names the cast session
// that owns the entry: once Close has ended that session the entry is left
// alone, so shutdown never resurrects closeCtx or sends a late DeleteId SOAP
// command to a renderer that is already being torn down locally.
func (c *Controller) deleteOpenHomeEntry(requestID uint64, dev Device, entryID uint64) {
	if entryID == 0 || !dev.usesOpenHomePlaylist() {
		return
	}
	ctx, cancel, ok := c.cleanupContextFor(requestID)
	if !ok {
		return
	}
	defer cancel()
	ctx = dev.withPeerPin(ctx)
	_ = c.client.OpenHomeDeleteID(ctx, dev.OpenHomePlaylistControlURL, entryID)
}

func (c *Controller) Play(ctx context.Context) error {
	return c.runPlaybackCommand(ctx, func(ctx context.Context, dev Device) error {
		return c.client.playDevice(ctx, dev)
	})
}

func (c *Controller) Pause(ctx context.Context) error {
	return c.runPlaybackCommand(ctx, func(ctx context.Context, dev Device) error {
		return c.client.pauseDevice(ctx, dev)
	})
}

func (c *Controller) Seek(ctx context.Context, d time.Duration) error {
	var (
		notifyCastID uint64
		notifyPos    PositionInfo
		notifyFn     func(uint64, PositionInfo)
	)
	err := c.runSessionCommand(ctx, func(ctx context.Context, session *castSession) error {
		dev := session.device
		if dev.usesOpenHomePlaylist() {
			owned, err := c.client.ownsOpenHomeEntry(ctx, dev.OpenHomePlaylistControlURL, session.openHomeEntry())
			if err != nil {
				return err
			}
			if !owned {
				return ErrNoActiveCast
			}
		}
		expectedURI, _ := ctx.Value(expectedTrackURIKey{}).(string)
		if expectedURI != "" {
			if c.hasPublishedTrackAdvanceFrom(session, expectedURI) {
				return ErrStaleTrack
			}
			if !dev.usesOpenHomePlaylist() && dev.AVTransportURL != "" {
				stale, cid, pos, onUpdate, probeErr := c.verifySeekTrackURILocked(ctx, session, expectedURI)
				if probeErr != nil {
					return probeErr
				}
				if stale {
					notifyCastID, notifyPos, notifyFn = cid, pos, onUpdate
					return ErrStaleTrack
				}
			} else if curURI := c.currentObservedTrackURI(); curURI != "" && !SameMediaURI(curURI, expectedURI) {
				return ErrStaleTrack
			}
		}
		var err error
		if dev.usesOpenHomePlaylist() {
			err = c.client.openHomeSeekSecondAbsolute(ctx, dev.OpenHomePlaylistControlURL, d)
		} else {
			seekURI := expectedURI
			if seekURI == "" {
				seekURI = c.currentObservedTrackURI()
			}
			err = c.client.SeekWithService(ctx, dev.AVTransportURL, dev.AVTransportService(), d)
			if isSOAPFaultCode(err, upnpErrorSeekModeNotSupported) {
				fb := c.canFallbackToAbsTimeSeekLocked(ctx, session, seekURI)
				if fb.stale {
					notifyCastID, notifyPos, notifyFn = fb.castID, fb.pos, fb.onUpdate
					return ErrStaleTrack
				}
				if fb.allow {
					err = c.client.seekWithServiceUnit(ctx, dev.AVTransportURL, dev.AVTransportService(), seekUnitAbsTime, d)
				}
			}
		}
		if err == nil {
			c.bumpPositionEpoch()
		}
		return err
	})
	if notifyFn != nil {
		notifyFn(notifyCastID, notifyPos)
	}
	return err
}

type absTimeFallbackResult struct {
	allow    bool
	stale    bool
	castID   uint64
	pos      PositionInfo
	onUpdate func(uint64, PositionInfo)
}

// canFallbackToAbsTimeSeekLocked verifies under the command gate that the
// renderer is still playing expectedURI on an active single-track medium
// (NrTracks == 1 && CurrentTrack == 1) before retrying a fault-710 REL_TIME
// seek once with ABS_TIME. If the probe discovers the renderer already advanced
// to another track, it promotes any matching relay and records the advance so
// Seek publishes the position update and returns ErrStaleTrack instead of
// masking the track advance as SOAP 710.
func (c *Controller) canFallbackToAbsTimeSeekLocked(ctx context.Context, session *castSession, expectedURI string) absTimeFallbackResult {
	expectedURI = strings.TrimSpace(expectedURI)
	if session == nil || expectedURI == "" || ctx.Err() != nil {
		return absTimeFallbackResult{}
	}
	dev := session.device
	if dev.AVTransportURL == "" {
		return absTimeFallbackResult{}
	}
	media, mErr := c.client.GetMediaInfoWithService(ctx, dev.AVTransportURL, dev.AVTransportService())
	if ctx.Err() != nil {
		return absTimeFallbackResult{}
	}
	pos, posErr := c.client.getPositionTrackInfoWithService(ctx, dev.AVTransportURL, dev.AVTransportService())
	if ctx.Err() != nil {
		return absTimeFallbackResult{}
	}
	var mediaURI, trackURI string
	if mErr == nil {
		mediaURI = strings.TrimSpace(media.CurrentURI)
	}
	if posErr == nil {
		trackURI = strings.TrimSpace(pos.TrackURI)
	}
	if posErr == nil && !positionProbeInconclusive(trackURI) && !SameMediaURI(trackURI, expectedURI) {
		advPos := pos.PositionInfo
		advPos.TrackURI = trackURI
		if advPos.TrackDuration <= 0 && mErr == nil && media.MediaDuration > 0 &&
			(positionProbeInconclusive(mediaURI) || SameMediaURI(mediaURI, trackURI)) {
			advPos.TrackDuration = media.MediaDuration
		}
		session.resources.promoteMatchingRelay(trackURI)
		cid, recorded, fn := c.recordSessionPositionInfo(session, advPos)
		return absTimeFallbackResult{stale: true, castID: cid, pos: recorded, onUpdate: fn}
	}
	if (posErr != nil || positionProbeInconclusive(trackURI)) &&
		mErr == nil && !positionProbeInconclusive(mediaURI) && !SameMediaURI(mediaURI, expectedURI) {
		advPos := PositionInfo{
			TrackURI:        mediaURI,
			TrackDuration:   media.MediaDuration,
			RelTime:         0,
			PositionUnknown: true,
		}
		session.resources.promoteMatchingRelay(mediaURI)
		cid, recorded, fn := c.recordSessionPositionInfo(session, advPos)
		return absTimeFallbackResult{stale: true, castID: cid, pos: recorded, onUpdate: fn}
	}
	if mErr != nil || posErr != nil {
		return absTimeFallbackResult{}
	}
	if media.nrTracksInvalid || media.NrTracks != 1 {
		return absTimeFallbackResult{}
	}
	if pos.trackInvalid || pos.track != 1 {
		return absTimeFallbackResult{}
	}
	matchedURI := false
	if !positionProbeInconclusive(trackURI) {
		if !SameMediaURI(trackURI, expectedURI) {
			return absTimeFallbackResult{}
		}
		matchedURI = true
	}
	if !positionProbeInconclusive(mediaURI) {
		if !SameMediaURI(mediaURI, expectedURI) {
			return absTimeFallbackResult{}
		}
		matchedURI = true
	}
	return absTimeFallbackResult{allow: matchedURI}
}

func (c *Controller) hasPublishedTrackAdvanceFrom(session *castSession, expectedURI string) bool {
	if session == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil || c.active.resources != session.resources || !c.active.hasLastPosition {
		return false
	}
	lastURI := strings.TrimSpace(c.active.lastPosition.TrackURI)
	return !positionProbeInconclusive(lastURI) && !SameMediaURI(lastURI, expectedURI)
}

func (c *Controller) verifySeekTrackURILocked(ctx context.Context, session *castSession, expectedURI string) (bool, uint64, PositionInfo, func(uint64, PositionInfo), error) {
	dev := session.device
	pos, posErr := c.client.GetPositionInfoWithService(ctx, dev.AVTransportURL, dev.AVTransportService())
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, 0, PositionInfo{}, nil, ctxErr
	}
	liveURI := strings.TrimSpace(pos.TrackURI)
	if posErr != nil || positionProbeInconclusive(liveURI) || pos.TrackDuration <= 0 {
		media, mErr := c.client.GetMediaInfoWithService(ctx, dev.AVTransportURL, dev.AVTransportService())
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, 0, PositionInfo{}, nil, ctxErr
		}
		if mErr == nil {
			curURI := strings.TrimSpace(media.CurrentURI)
			if (posErr != nil || positionProbeInconclusive(liveURI)) && !positionProbeInconclusive(curURI) {
				liveURI = curURI
				pos = PositionInfo{
					TrackURI:        curURI,
					TrackDuration:   media.MediaDuration,
					RelTime:         0,
					PositionUnknown: true,
				}
				posErr = nil
			} else if posErr == nil && pos.TrackDuration <= 0 && media.MediaDuration > 0 &&
				(positionProbeInconclusive(curURI) || SameMediaURI(curURI, liveURI)) {
				pos.TrackDuration = media.MediaDuration
			}
		}
	}
	if !positionProbeInconclusive(liveURI) {
		if !SameMediaURI(liveURI, expectedURI) {
			session.resources.promoteMatchingRelay(liveURI)
			pos.TrackURI = liveURI
			cid, recorded, fn := c.recordSessionPositionInfo(session, pos)
			return true, cid, recorded, fn, nil
		}
		c.noteObservedTrackURI(session, liveURI)
		return false, 0, PositionInfo{}, nil, nil
	}
	if curURI := c.currentObservedTrackURI(); curURI != "" && !SameMediaURI(curURI, expectedURI) {
		return true, 0, PositionInfo{}, nil, nil
	}
	return false, 0, PositionInfo{}, nil, nil
}

func (c *Controller) recordSessionPositionInfo(session *castSession, pos PositionInfo) (uint64, PositionInfo, func(uint64, PositionInfo)) {
	if session == nil {
		return 0, PositionInfo{}, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil || c.active.resources != session.resources || c.castRequestID != c.active.requestID {
		return 0, PositionInfo{}, nil
	}
	castID := c.active.originID
	if castID == 0 {
		castID = c.active.requestID
	}
	pos.Epoch = c.positionEpoch
	if !positionProbeInconclusive(pos.TrackURI) {
		prev := strings.TrimSpace(c.active.observedTrackURI)
		if positionProbeInconclusive(prev) {
			prev = strings.TrimSpace(c.status.StreamURL)
		}
		if !positionProbeInconclusive(prev) && !SameMediaURI(pos.TrackURI, prev) {
			c.active.trackAdvanced = true
		}
		c.active.observedTrackURI = strings.TrimSpace(pos.TrackURI)
	}
	c.active.lastPosition = pos
	c.active.hasLastPosition = true
	return castID, pos, c.onPositionUpdate
}

func (c *Controller) currentObservedTrackURI() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		return ""
	}
	if !positionProbeInconclusive(c.active.observedTrackURI) {
		return strings.TrimSpace(c.active.observedTrackURI)
	}
	if c.active.hasLastPosition && !positionProbeInconclusive(c.active.lastPosition.TrackURI) {
		return strings.TrimSpace(c.active.lastPosition.TrackURI)
	}
	return strings.TrimSpace(c.status.StreamURL)
}

func (c *Controller) noteObservedTrackURI(session *castSession, trackURI string) {
	trackURI = strings.TrimSpace(trackURI)
	if session == nil || positionProbeInconclusive(trackURI) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil || c.active.resources != session.resources {
		return
	}
	prev := strings.TrimSpace(c.active.observedTrackURI)
	if positionProbeInconclusive(prev) {
		prev = strings.TrimSpace(c.status.StreamURL)
	}
	if !positionProbeInconclusive(prev) && !SameMediaURI(trackURI, prev) {
		c.active.trackAdvanced = true
	}
	c.active.observedTrackURI = trackURI
}

func (c *Controller) SetVolume(ctx context.Context, volume int) error {
	return c.runCommand(ctx, func(ctx context.Context, dev Device) error {
		if dev.RenderingControlURL == "" {
			return errors.New("投屏设备未提供音量控制")
		}
		return c.client.SetVolumeWithService(ctx, dev.RenderingControlURL, dev.RenderingControlService(), volume)
	})
}

func (c *Controller) SetMute(ctx context.Context, muted bool) error {
	return c.runCommand(ctx, func(ctx context.Context, dev Device) error {
		if dev.RenderingControlURL == "" {
			return errors.New("投屏设备未提供音量控制")
		}
		return c.client.SetMuteWithService(ctx, dev.RenderingControlURL, dev.RenderingControlService(), muted)
	})
}

func (c *Controller) Stop(ctx context.Context) (err error) {
	// A caller bound with WithExpectedCastID targets one stable cast session
	// (originID). A leader canceled while the cast kept playing restores the
	// same session under a new request ID; follow it by origin so the binding
	// survives any number of canceled leaders. Every attempt shares the
	// session's terminal stop outcome, so a waiter that misses the attempt
	// which actually finished the teardown still reports its result instead of
	// failing with a spurious ErrNoActiveCast.
	expected, bound := ctx.Value(expectedCastIDKey{}).(uint64)
	var (
		targetOrigin  uint64
		targetOutcome *castStopOutcome
		following     bool
	)
	for {
		c.mu.Lock()
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return err
		}
		externalTeardownDone := c.externalTeardownDone
		if following {
			// A waiter that already follows a session observes that session's
			// status before the controller's own state. A replacement Cast,
			// Close or an external STOPPED may have retired the session while
			// this waiter was parked, so those outcomes must win over the
			// closed state and over a spurious ErrNoActiveCast.
			if targetOutcome != nil {
				// An explicit Stop owns this session's teardown even if a
				// replacement Cast has since cleared c.stopping. Wait for its
				// final wrapped result; only the attempt that actually detached
				// the session may publish a terminal outcome. A detached owner
				// stays discoverable by session ID until it publishes, so both
				// the outcome's owner pointer and the detached-owner map are
				// consulted.
				active := targetOutcome.activeStop
				if active == nil {
					active = c.detachedStops[targetOrigin]
				}
				if active != nil {
					c.mu.Unlock()
					restored, err := c.awaitExplicitStop(ctx, active, targetOutcome, bound)
					if err != nil || !restored {
						return err
					}
					continue
				}
				if targetOutcome.done {
					waitCleanup := targetOutcome.cleanupDone
					outcomeErr := targetOutcome.err
					replaced := targetOutcome.replaced
					c.mu.Unlock()
					if replaced {
						if bound {
							return ErrNoActiveCast
						}
						return nil
					}
					if waitCleanup != nil {
						// An external STOPPED retired the session; wait until
						// cleanup releases the device claim before reporting.
						select {
						case <-waitCleanup:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return outcomeErr
				}
			}
			if stopping := c.stopping; stopping != nil && stopping.sessionOriginID != targetOrigin {
				// Another session's stop is in flight: the cast this caller was
				// stopping has been replaced or retired. Never touch the new one.
				c.mu.Unlock()
				if bound {
					return ErrNoActiveCast
				}
				return nil
			}
		}
		if !following && bound {
			// An explicit Stop that detached the session keeps running its
			// renderer teardown after a replacement Cast clears c.stopping and
			// even after Close marks the controller closed. A caller bound to
			// that session joins the owner and receives its wrapped result
			// instead of ErrNoActiveCast, so this lookup must precede the
			// closed-state early return below.
			if active := c.detachedStops[expected]; active != nil {
				c.mu.Unlock()
				restored, err := c.awaitExplicitStop(ctx, active, active.outcome, bound)
				if err != nil || !restored {
					return err
				}
				following = true
				continue
			}
		}
		if c.closedAtID != 0 && c.castRequestID == c.closedAtID {
			// Close already detached all sessions for this lifecycle. A fresh
			// bound call has no session left to target; an unbound call is a
			// best-effort shutdown and reports success.
			c.mu.Unlock()
			if bound && !following {
				return ErrNoActiveCast
			}
			if externalTeardownDone != nil {
				select {
				case <-externalTeardownDone:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}
		if !following {
			// First pass: identify the cast session this call stops under the
			// same rules as before, but bind it by stable origin ID.
			var castID uint64
			if c.stopping != nil {
				castID = c.stopping.sessionOriginID
				targetOrigin, targetOutcome = c.stopping.sessionOriginID, c.stopping.outcome
			} else if c.active != nil {
				targetOrigin, targetOutcome = c.active.originID, c.active.stopOutcome
				if c.active.requestID == c.castRequestID {
					castID = c.active.originID
				}
			}
			if bound && (castID == 0 || castID != expected) {
				c.mu.Unlock()
				return ErrNoActiveCast
			}
		}
		if stopping := c.stopping; stopping != nil {
			c.mu.Unlock()
			select {
			case <-stopping.done:
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				if !stopping.restored && !stopping.retryWaiters {
					// The stop completed, failed, or the cast lifecycle was
					// replaced (new Cast, Close): report its outcome as before.
					if stopping.bindingDependent {
						// A replacement retired the session without this attempt
						// detaching it, so the retirement means different things
						// to differently bound callers. Apply this caller's own
						// binding instead of inheriting the leader's.
						if bound {
							return ErrNoActiveCast
						}
						return nil
					}
					return stopping.err
				}
				// Either the leader was canceled while the cast kept playing and
				// restored the session under a new request ID, or the leader
				// aborted before detaching while a newer lifecycle operation
				// (such as a pending replacement Cast) prevented restoration.
				// Re-enter as a follower to apply this caller's own binding to
				// the live state instead of inheriting the leader's cancellation.
				following = true
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if following {
			if c.active == nil || c.active.originID != targetOrigin || c.active.requestID != c.castRequestID {
				// The session was stopped or superseded while this waiter was
				// parked; a replacement cast must not be torn down by a stop
				// that targeted the old one. A bound caller's session is gone.
				// When no session is active and an external STOPPED cleanup
				// still holds the device claim, an unbound follower must wait
				// for externalTeardownDone before reporting success.
				waitExternal := !bound && c.active == nil && externalTeardownDone != nil
				c.mu.Unlock()
				if bound {
					return ErrNoActiveCast
				}
				if waitExternal {
					select {
					case <-externalTeardownDone:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return nil
			}
		}
		if targetOutcome != nil {
			if active := targetOutcome.activeStop; active != nil {
				// A first-pass caller found the session's explicit Stop still
				// in flight even though a replacement Cast cleared c.stopping.
				// Join that attempt instead of overwriting activeStop: the
				// owner alone detaches the session and publishes its result.
				c.mu.Unlock()
				restored, err := c.awaitExplicitStop(ctx, active, targetOutcome, bound)
				if err != nil || !restored {
					return err
				}
				following = true
				continue
			}
		}
		status := c.status
		status.State = CastStopping
		status.Error = ""
		id := c.beginLocked(status, nil)
		lifecycleCtx := c.lifecycleCtxLocked()
		stopping := &inFlightStop{sessionOriginID: targetOrigin, outcome: targetOutcome, done: make(chan struct{})}
		c.stopping = stopping
		if targetOutcome != nil {
			// Followers of this session observe the explicit Stop through the
			// outcome even if a replacement Cast clears c.stopping below. The
			// check above guarantees no other explicit Stop owns it.
			targetOutcome.activeStop = stopping
		}
		c.mu.Unlock()

		var (
			restored bool
			detached bool
		)
		defer func() {
			c.mu.Lock()
			// Publish every result before waking waiters. Clearing c.stopping
			// under the same lock guarantees a waiter that loops back can never
			// observe this already-closed stopping pointer.
			stopping.err = err
			stopping.restored = restored
			if detached && targetOutcome != nil {
				// Only the explicit Stop attempt that actually detached the
				// session publishes the wrapped result; an attempt that found
				// it already gone never overwrites the owner's outcome.
				targetOutcome.done = true
				targetOutcome.err = err
			} else if targetOutcome != nil && targetOutcome.done {
				// Another lifecycle path actually detached the session while
				// this attempt was in flight and published its terminal
				// outcome. Coalesced waiters report that outcome, never this
				// attempt's cancellation.
				if targetOutcome.replaced {
					// The replacement retired the session without an explicit
					// Stop, so its meaning depends on each caller's own binding:
					// a caller bound to this exact session reports
					// ErrNoActiveCast while an unbound caller reports success.
					// Mark the attempt so waiters apply their own binding
					// instead of inheriting the leader's.
					stopping.bindingDependent = true
					if bound {
						stopping.err = ErrNoActiveCast
					} else {
						stopping.err = nil
					}
				} else {
					stopping.err = targetOutcome.err
				}
			} else if !detached && !restored && err != nil {
				// This attempt never detached the session and no terminal
				// outcome was published yet (e.g. the leader's context was
				// canceled while a pending replacement Cast prevented
				// restoration). Live waiters must re-evaluate the live state
				// instead of inheriting the leader's cancellation.
				stopping.retryWaiters = true
			}
			if targetOutcome != nil && targetOutcome.activeStop == stopping {
				targetOutcome.activeStop = nil
			}
			if c.stopping == stopping {
				c.stopping = nil
			}
			if c.detachedStops[targetOrigin] == stopping {
				delete(c.detachedStops, targetOrigin)
			}
			close(stopping.done)
			c.mu.Unlock()
		}()

		stopCtx, cancelStop := context.WithCancel(ctx)
		defer cancelStop()
		stopOnClose := context.AfterFunc(lifecycleCtx, cancelStop)
		defer stopOnClose()

		// Advancing the request ID prevents the old monitor from starting a new
		// teardown. A teardown already registered owns the detached session.
		if externalTeardownDone != nil {
			select {
			case <-externalTeardownDone:
			case <-stopCtx.Done():
				restored = c.restoreCanceledStop(id, stopping)
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				// Close may have retired the targeted session while this attempt
				// waited. Report the published retirement, matching the result
				// this attempt publishes for its coalesced waiters, instead of a
				// cancellation the caller never asked for.
				if !restored {
					if result, retired := c.retiredStopResult(ctx, targetOutcome, bound); retired {
						return result
					}
				}
				return stopCtx.Err()
			}
		}

		if stopGateHook != nil {
			stopGateHook()
		}
		if err := c.lockCommands(stopCtx); err != nil {
			restored = c.restoreCanceledStop(id, stopping)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			// stopCtx is also canceled by Close and by a replacement Cast. When
			// another path already retired the targeted session, the caller must
			// receive that published result, not context.Canceled.
			if !restored {
				if result, retired := c.retiredStopResult(ctx, targetOutcome, bound); retired {
					return result
				}
			}
			return err
		}
		defer c.unlockCommands()
		if err := stopCtx.Err(); err != nil {
			restored = c.restoreCanceledStop(id, stopping)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if !restored {
				if result, retired := c.retiredStopResult(ctx, targetOutcome, bound); retired {
					return result
				}
			}
			return err
		}
		if stopDetachHook != nil {
			stopDetachHook()
		}
		// Re-validate that this attempt still owns the session it targeted and
		// detach it in one critical section. A replacement Cast clears
		// c.stopping as soon as it begins but leaves c.active in place until
		// the command gate frees, so checking and detaching separately would
		// let a later Stop tear down a session it never owned.
		status = CastStatus{State: CastIdle}
		current, detachState := c.detachStopTarget(id, targetOrigin, stopping)
		if detachState == stopDetachOwned {
			detached = true
			err = c.stopDetached(stopCtx, current, false)
			if err != nil {
				err = fmt.Errorf("停止投屏失败。请检查设备网络连接，或在投屏设备上停止播放。: %w", err)
				status.Error = err.Error()
			}
		} else if result, waitCleanup, published := c.publishedRetirement(targetOutcome, bound); published {
			// A replacement Cast, an external STOPPED or Close actually
			// detached the session while this attempt waited for the command
			// gate and published its terminal outcome. Report that outcome to
			// this caller and to every coalesced waiter instead of a spurious
			// cancellation.
			if waitCleanup != nil {
				select {
				case <-waitCleanup:
				case <-stopCtx.Done():
					return stopCtx.Err()
				}
			}
			return result
		} else if detachState == stopDetachForeign || !c.isCurrent(id) {
			// A replacement session now owns the controller, or a later
			// generation owns the lifecycle: this attempt targeted the previous
			// cast and must leave the new one untouched.
			return context.Canceled
		} else if waitCleanup := c.cleanupDoneFor(targetOutcome); waitCleanup != nil {
			// An external STOPPED detached the session and its cleanup still
			// holds the device claim; a returned Stop means the device is free.
			select {
			case <-waitCleanup:
			case <-stopCtx.Done():
				return stopCtx.Err()
			}
		}
		c.setStatus(id, status)
		return err
	}
}

// SetNext queues the next channel or program on the active renderer through
// SetNextAVTransportURI, so the device switches to it without a new cast.
// rawURL is resolved the same way as Cast: enhanced starts a relay that stays
// alive until the session ends or another next entry replaces it, and headers
// without a relay are rejected. OpenHome Playlist-only renderers do not expose
// SetNextAVTransportURI and report an error; cast to them again instead.
func (c *Controller) SetNext(ctx context.Context, title, rawURL string, headers map[string]string, enhanced bool, relay RelayFunc) error {
	return c.runSessionCommand(ctx, func(ctx context.Context, session *castSession) error {
		device := session.device
		if device.AVTransportURL == "" {
			return errors.New("投屏设备不支持设置下一集")
		}
		if _, err := parseHTTPURL(device.AVTransportURL); err != nil {
			return fmt.Errorf("投屏设备控制地址无效: %w", err)
		}

		// The relay outlives this command: the renderer may switch to the
		// queued entry long after SetNext returns. Its startup still follows
		// the command's cancellation so a blocked relay cannot strand the
		// command gate; only an installed entry is detached from it.
		address, handle, detach, err := c.startQueuedRelay(ctx, rawURL, headers, enhanced, relay)
		if err != nil {
			return err
		}
		// Capture the entry the new one supersedes before anything settles it,
		// so an advance that happens during SetNextAVTransportURI can still be
		// attributed to its relay afterwards.
		previous, previousURI := session.resources.queuedRelay()
		// The renderer may already have advanced from the cast entry to the
		// queued one. Confirm that before the queue entry is replaced so its
		// relay is never closed while it is being played. needsRetention reports
		// whether the probe was inconclusive, i.e. whether the superseded relay
		// has to be retained instead of closed with the queue entry.
		needsRetention, err := c.settleQueuedRelay(ctx, session)
		if err != nil {
			detach()
			handle.close()
			return err
		}
		if err := ctx.Err(); err != nil {
			detach()
			handle.close()
			return err
		}
		// When the renderer could not report its current track and the retention
		// cap is already reached, the superseded queued relay could only be kept
		// by evicting one that may be playing. Reject the preload before the
		// renderer is told about it. A conclusive probe either promoted the
		// queued relay or found another track playing, so at this point no
		// retained slot is needed.
		if err := c.checkPreloadCapacity(ctx, session, previous, needsRetention); err != nil {
			detach()
			handle.close()
			return err
		}
		// Detach the relay from the caller's command context before putting
		// NextURI on the wire: if the SOAP call later times out or is canceled
		// after reaching the renderer, the renderer may already have installed
		// NextURI, so automatic context cancellation must not tear the relay down.
		if !detach() {
			handle.close()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return context.Canceled
		}
		var gotConn, everWroteRequest atomic.Bool
		soapCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GetConn:      func(string) { gotConn.Store(true) },
			WroteHeaders: func() { everWroteRequest.Store(true) },
			WroteRequest: func(httptrace.WroteRequestInfo) { everWroteRequest.Store(true) },
		})
		if err := c.client.SetNextAVTransportURIWithService(soapCtx, device.AVTransportURL, device.AVTransportService(), address, title); err != nil {
			if setNextDefinitivelyRejected(err, gotConn.Load(), everWroteRequest.Load()) {
				handle.close()
				return err
			}
			// Ambiguous failure after the request may have reached the renderer
			// (such as a client-side deadline exceeded, plain HTTP 500 without
			// SOAP fault, or post-redirect transport error): keep the candidate
			// relay under bounded session ownership so a renderer that installed
			// NextURI does not advance to a dead URL.
			c.keepAmbiguousNextRelay(session, handle, address, previous)
			return err
		}
		c.bumpPositionEpoch()
		// Only retain the old entry once the renderer has accepted its
		// replacement. Otherwise a rejected replacement would spend a slot
		// while the old relay still backs the renderer's queued entry.
		if needsRetention {
			if err := session.resources.retainQueuedRelay(); err != nil {
				handle.close()
				return err
			}
		} else {
			// The renderer may have advanced during SetNextAVTransportURI.
			// Because SetNextAVTransportURI already succeeded and the pre-call
			// probe confirmed previous was idle, an inconclusive post-call
			// probe at retention cap must not close the newly accepted relay or
			// leave the stale URI tracked; settleReplacedQueuedRelay retains
			// previous best-effort when a slot is free and otherwise falls back
			// to the pre-call verdict so replaceNextRelay tracks handle.
			c.settleReplacedQueuedRelay(ctx, session, previous, previousURI)
		}
		session.resources.replaceNextRelay(handle, address)
		session.resources.setQueuedTrackURI(address)
		if handle != nil && !c.sessionAlive(session) {
			// The session was torn down while the SOAP call was in flight and
			// may have closed the queued relay before it was registered.
			handle.close()
		}
		return nil
	})
}

// setNextDefinitivelyRejected reports whether an error from
// SetNextAVTransportURI proves the renderer did not install NextURI: either
// the request failed before any HTTP headers or body bytes were written on any
// hop, or the renderer explicitly answered with a UPnP SOAP Fault XML. Once a
// request may have reached the renderer (everWroteRequest), plain non-2xx HTTP
// responses (e.g. HTTP 500 after a side effect) and subsequent redirect or
// transport errors are ambiguous and must retain the candidate relay.
func setNextDefinitivelyRejected(err error, gotConn, everWroteRequest bool) bool {
	if err == nil {
		return false
	}
	var preSend *soapPreSendError
	if errors.As(err, &preSend) {
		return true
	}
	var fault *SOAPFault
	if errors.As(err, &fault) {
		return true
	}
	if everWroteRequest {
		return false
	}
	var httpErr *soapHTTPError
	if errors.As(err, &httpErr) {
		// Receiving an HTTP status proves the request reached a server even if
		// a custom RoundTripper bypassed httptrace callbacks.
		return false
	}
	if errors.Is(err, errDisallowedLANHost) || errors.Is(err, errNoLANAddress) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	if gotConn {
		return true
	}
	return false
}

// keepAmbiguousNextRelay places a candidate SetNext relay whose SOAP outcome
// was ambiguous (for example, timed out after request transmission) under
// bounded session ownership without closing a previous queued relay that the
// renderer may still have queued or started playing.
func (c *Controller) keepAmbiguousNextRelay(session *castSession, handle *relayHandle, address string, previous *relayHandle) {
	if !c.sessionAlive(session) {
		handle.close()
		return
	}
	session.resources.setQueuedTrackURI(address)
	if handle == nil {
		session.resources.markQueuedRelayAmbiguous()
		return
	}
	session.resources.keepAmbiguousRelay(previous, handle, address)
	if !c.sessionAlive(session) {
		handle.close()
	}
}

// startQueuedRelay starts the LAN relay for a queued SetNext entry. The
// caller's command cancellation is forwarded while the relay starts, so a
// canceled SetNext returns instead of blocking the command gate forever. Once
// the entry is installed, detach stops forwarding cancellation and reports
// whether the relay now lives with the session; a false result means the relay
// must be closed because the caller's context canceled concurrently.
func (c *Controller) startQueuedRelay(ctx context.Context, rawURL string, headers map[string]string, enhanced bool, relay RelayFunc) (string, *relayHandle, func() bool, error) {
	relayCtx, cancelRelay := context.WithCancel(context.WithoutCancel(ctx))
	stopForwarding := context.AfterFunc(ctx, cancelRelay)
	address, stop, _, err := ResolveCastURL(relayCtx, rawURL, headers, enhanced, relay)
	if err != nil {
		stopForwarding()
		cancelRelay()
		return "", nil, nil, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		stopForwarding()
		cancelRelay()
		if stop != nil {
			stop()
		}
		return "", nil, nil, ctxErr
	}
	var handle *relayHandle
	if stop != nil {
		handle = &relayHandle{stop: func() {
			cancelRelay()
			stop()
		}}
	} else {
		cancelRelay()
	}
	return address, handle, stopForwarding, nil
}

// settleQueuedRelay compares the renderer's current track with the queued
// SetNext URI (and any preserved ambiguous previous relay). A matching URI
// promotes that relay to the playing entry. An inconclusive probe tells the
// caller to retain the relay if SetNext succeeds. A report of another URI
// leaves the queued relay for the post-call probe.
func (c *Controller) settleQueuedRelay(ctx context.Context, session *castSession) (bool, error) {
	handle, uri := session.resources.queuedRelay()
	ambig, _ := session.resources.ambiguousPreviousRelay()
	if (handle == nil || uri == "") && ambig == nil {
		return false, nil
	}
	info, err := c.client.GetPositionInfoWithService(ctx, session.device.AVTransportURL, session.device.AVTransportService())
	if ctxErr := ctx.Err(); ctxErr != nil {
		return true, ctxErr
	}
	if err != nil || positionProbeInconclusive(info.TrackURI) {
		return true, nil
	}
	c.noteObservedTrackURI(session, info.TrackURI)
	session.resources.promoteMatchingRelay(info.TrackURI)
	return false, nil
}

// checkPreloadCapacity rejects a new SetNext entry before touching the renderer
// whenever installing or timing out on it would exceed the bounded retention
// capacity or force closing an unconfirmed/ambiguous relay that the renderer
// may still have queued or playing.
func (c *Controller) checkPreloadCapacity(ctx context.Context, session *castSession, previous *relayHandle, needsRetention bool) error {
	if ambig, ambigURI := session.resources.ambiguousPreviousRelay(); ambig != nil {
		if !needsRetention && c.rendererConfirmsRelayRetired(ctx, session, ambigURI) {
			session.resources.retireAmbiguousPrevious()
		} else {
			return ErrPreloadQueueFull
		}
	}
	if previous == nil || session.resources.retainedCount() < maxRetainedRelays {
		return nil
	}
	current, currentURI, currentAmbiguous := session.resources.queuedRelayState()
	if current != previous {
		return nil
	}
	if needsRetention {
		return ErrPreloadQueueFull
	}
	if currentAmbiguous && !c.rendererConfirmsRelayRetired(ctx, session, currentURI) {
		return ErrPreloadQueueFull
	}
	return nil
}

// rendererConfirmsRelayRetired queries GetMediaInfo to check whether the
// renderer conclusively reports both a current URI and a non-empty next URI
// that differ from uri.
func (c *Controller) rendererConfirmsRelayRetired(ctx context.Context, session *castSession, uri string) bool {
	if positionProbeInconclusive(uri) || ctx.Err() != nil {
		return false
	}
	media, err := c.client.GetMediaInfoWithService(ctx, session.device.AVTransportURL, session.device.AVTransportService())
	if err != nil {
		return false
	}
	curURI := strings.TrimSpace(media.CurrentURI)
	nextURI := strings.TrimSpace(media.NextURI)
	if !positionProbeInconclusive(curURI) {
		c.noteObservedTrackURI(session, curURI)
	}
	if positionProbeInconclusive(curURI) || SameMediaURI(curURI, uri) {
		return false
	}
	if positionProbeInconclusive(nextURI) || SameMediaURI(nextURI, uri) {
		return false
	}
	return true
}

// settleReplacedQueuedRelay re-checks the renderer after a successful
// SetNextAVTransportURI call. The renderer can advance from the previously
// queued entry to the newly queued one while that call is in flight, so a
// pre-call probe alone can misjudge the superseded relay as idle. When the
// renderer is now playing the previous entry its relay is promoted; when the
// post-call probe is inconclusive — it failed, or reported no usable TrackURI
// (empty or NOT_IMPLEMENTED) — the relay is retained best-effort if a slot is
// available. When the retention cap is already full, the caller still installs
// the relay the renderer just accepted rather than closing it and leaving the
// session tracking the superseded URI.
func (c *Controller) settleReplacedQueuedRelay(ctx context.Context, session *castSession, previous *relayHandle, uri string) {
	if previous == nil || uri == "" {
		return
	}
	// A pre-call probe may already have promoted this relay.
	current, currentURI := session.resources.queuedRelay()
	if current != previous || !SameMediaURI(currentURI, uri) {
		return
	}
	info, err := c.client.GetPositionInfoWithService(ctx, session.device.AVTransportURL, session.device.AVTransportService())
	if err != nil || positionProbeInconclusive(info.TrackURI) {
		// Inconclusive: retain the superseded relay when capacity allows; if
		// the retention cap is full, honor the conclusive pre-call idle probe
		// so the newly accepted relay stays open and tracked.
		_ = session.resources.retainQueuedRelay()
		return
	}
	c.noteObservedTrackURI(session, info.TrackURI)
	if SameMediaURI(info.TrackURI, uri) {
		session.resources.promoteQueuedRelay()
	}
}

// positionProbeInconclusive reports whether a GetPositionInfo reply cannot
// identify the track the renderer is playing. Some renderers answer the action
// with no TrackURI, or report "NOT_IMPLEMENTED" instead of failing the call;
// neither response proves the renderer has left a queued entry.
func positionProbeInconclusive(trackURI string) bool {
	uri := strings.TrimSpace(trackURI)
	return uri == "" || strings.EqualFold(uri, "NOT_IMPLEMENTED")
}

// sessionAlive reports whether session still backs the active cast. It runs
// under c.mu. A pending or canceled Stop changes the command generation,
// but the active session still owns its relays until teardown detaches it.
func (c *Controller) sessionAlive(session *castSession) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active != nil && c.active.resources == session.resources
}

// restoreCanceledStop undoes the beginning of a canceled Stop. It reports
// whether it actually restored the active cast. The session's originID and
// stop outcome are copied unchanged, so coalesced waiters keep targeting the
// same cast while requestID names the new monitor generation.
//
// Restoration also hands the session back from the canceled leader: its
// teardown ownership is released and the restarted monitor is started under
// the same lock. The monitor may observe an external STOPPED immediately, and
// recordStopOutcome refuses to publish a terminal result while activeStop is
// still set, so the leader must not keep owning the outcome past this point.
func (c *Controller) restoreCanceledStop(id uint64, stopping *inFlightStop) bool {
	restored := c.restoreCanceledStopLocked(id, stopping)
	if restored && stopRestoreHook != nil {
		stopRestoreHook()
	}
	return restored
}

func (c *Controller) restoreCanceledStopLocked(id uint64, stopping *inFlightStop) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.castRequestID != id || c.closedAtID >= id {
		return false
	}
	if c.active == nil {
		c.status = CastStatus{State: CastIdle}
		return false
	}
	// Refresh session generation & live command context because starting Stop cancelled
	// the previous command context and bumped castRequestID before waiting on the gate.
	// Copy the session so concurrent runCommand readers never race on fields.
	commandsCtx, cancel := context.WithCancel(context.Background())
	restored := *c.active
	restored.requestID = id
	restored.commandsCtx = commandsCtx
	c.active = &restored
	c.cancelCommands = cancel
	if c.status.DeviceID != restored.device.ID {
		c.status = CastStatus{
			State:      CastCasting,
			DeviceID:   restored.device.ID,
			DeviceName: restored.device.FriendlyName,
		}
	} else {
		c.status.State = CastCasting
	}
	// A follower that wakes on stopping.done must know the leader gave the
	// session back instead of finishing it.
	stopping.restored = true
	if outcome := restored.stopOutcome; outcome != nil && outcome.activeStop == stopping {
		outcome.activeStop = nil
	}
	if c.stopping == stopping {
		c.stopping = nil
	}
	// The restored session needs a fresh external-stop monitor: the one
	// started at activation watched the canceled command context. Start it
	// last, so it can never run while the canceled leader still owns the
	// session's terminal result.
	c.startMonitorLocked()
	return true
}

func (c *Controller) beginCast(ctx context.Context, status CastStatus, cancel context.CancelFunc) (uint64, <-chan struct{}, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	// A new Cast supersedes the active session, but that supersession is only
	// provisional until the cast lifecycle actually retires the session
	// (retire or retireStaleSession -> stopActive detaches it). The old
	// session may still be playing: if this Cast is canceled and a coalesced
	// Stop restores the session, its outcome must stay live so parked
	// followers keep working on the real teardown instead of reporting
	// success for a cast that never stopped.
	// Advancing the request ID prevents the previous session's monitor from
	// starting teardown after this snapshot.
	return c.beginLocked(status, cancel), c.externalTeardownDone, nil
}

func (c *Controller) beginLocked(status CastStatus, cancel context.CancelFunc) uint64 {
	c.stopping = nil
	if c.cancelRequest != nil {
		c.cancelRequest()
	}
	if c.cancelCommands != nil {
		c.cancelCommands()
		c.cancelCommands = nil
	}
	c.castRequestID++
	c.status = status
	c.cancelRequest = cancel
	return c.castRequestID
}

func (c *Controller) finish(id uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.castRequestID == id {
		c.cancelRequest = nil
	}
}

func (c *Controller) isCurrent(id uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.castRequestID == id
}

func (c *Controller) setStatus(id uint64, status CastStatus) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.castRequestID != id {
		return false
	}
	c.status = status
	return true
}

func (c *Controller) lifecycleCtxLocked() context.Context {
	if c.closeCtx == nil {
		c.closeCtx, c.cancelClose = context.WithCancel(context.Background())
	}
	return c.closeCtx
}

// cleanupContextFor returns a bounded cleanup context for work owned by
// requestID. Close clears the lifecycle context and cancels admitted cleanup.
// Rejecting earlier requests under the same lock prevents late cleanup from
// recreating the context.
func (c *Controller) cleanupContextFor(requestID uint64) (context.Context, context.CancelFunc, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closedAtID >= requestID {
		return nil, nil, false
	}
	ctx, cancel := context.WithTimeout(c.lifecycleCtxLocked(), cleanupTimeout)
	return ctx, cancel, true
}

func (c *Controller) claimPending(id uint64, key string, stopRelay func()) (*sessionResources, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.castRequestID != id || c.closedAtID >= id {
		return nil, context.Canceled
	}
	if !claimDevice(key) {
		return nil, ErrDeviceClaimed
	}
	res := &sessionResources{key: key, activeRelay: newRelayHandle(stopRelay)}
	c.pending = res
	return res, nil
}

func (c *Controller) clearPending(res *sessionResources) {
	c.mu.Lock()
	if c.pending == res {
		c.pending = nil
	}
	c.mu.Unlock()
}

func (c *Controller) activate(request context.Context, id uint64, status CastStatus, dev Device, res *sessionResources) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := request.Err(); err != nil {
		return err
	}
	if c.castRequestID != id || c.closedAtID >= id {
		return context.Canceled
	}
	if c.pending == res {
		c.pending = nil
	}
	commandsCtx, cancel := context.WithCancel(context.Background())
	c.active = &castSession{
		originID:    id,
		requestID:   id,
		device:      dev,
		key:         res.key,
		stopRelay:   res.closeRelay,
		commandsCtx: commandsCtx,
		resources:   res,
		stopOutcome: &castStopOutcome{},
	}
	c.cancelCommands = cancel
	c.cancelRequest = nil
	c.status = status
	c.positionEpoch++
	// Watch for the renderer stopping the cast on its own (remote control,
	// screensaver, standby) so relays and device claims do not outlive it.
	c.startMonitorLocked()
	return nil
}

func (c *Controller) lockCommands(ctx context.Context) error {
	c.gateOnce.Do(func() { c.gate = make(chan struct{}, 1) })
	select {
	case c.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Controller) unlockCommands() { <-c.gate }

func (c *Controller) retire(id uint64) {
	ctx, cancel, ok := c.cleanupContextFor(id)
	if !ok {
		return
	}
	defer cancel()
	_ = c.stopActive(ctx, id)
}

// retireStaleSession stops a session superseded by cast id when that cast
// never reached retire: its generation was replaced (so its command context
// was canceled) but the session itself is still active.
func (c *Controller) retireStaleSession(id uint64) {
	if !c.hasStaleSession(id) {
		return
	}
	ctx, cancel, ok := c.cleanupContextFor(id)
	if !ok {
		return
	}
	defer cancel()
	if err := c.lockCommands(ctx); err != nil {
		return
	}
	defer c.unlockCommands()
	if !c.hasStaleSession(id) {
		return
	}
	if retireStaleHook != nil {
		retireStaleHook()
	}
	_ = c.stopActive(ctx, id)
}

func (c *Controller) hasStaleSession(id uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.castRequestID == id && c.active != nil && c.active.requestID < id
}

// stopActive detaches the active session and tears it down when that session
// is still the stale one owned by generation expectedID. The ownership check
// and the detach share one critical section: the cleanup of a canceled
// replacement cast runs after the cast generation was superseded, so it must
// not detach a session that a coalesced Stop restored under a newer
// generation.
func (c *Controller) stopActive(ctx context.Context, expectedID uint64) error {
	c.mu.Lock()
	current := c.active
	if current == nil || c.castRequestID != expectedID || current.requestID >= expectedID {
		c.mu.Unlock()
		return nil
	}
	c.active = nil
	c.tearingDown = current
	c.mu.Unlock()
	return c.stopDetached(ctx, current, true)
}

// stopDetached runs the renderer teardown for a session the caller already
// detached from c.active and clears the teardown registration afterwards. The
// cast lifecycle passes recordRetired=true so a best-effort retirement is
// published on the session's outcome; an explicit Stop passes false because
// its leader publishes the wrapped renderer result itself.
func (c *Controller) stopDetached(ctx context.Context, current *castSession, recordRetired bool) (err error) {
	defer func() {
		c.mu.Lock()
		// Publish the session's terminal result after the renderer call so
		// coalesced stops that missed this teardown can report it. An explicit
		// Stop leader owns (and wraps) the result while it is in flight, and a
		// replacement cast records supersession when this best-effort teardown
		// detaches the session; recordRetiredOutcome overwrites neither, so the
		// raw renderer error is never surfaced as the cast's terminal outcome.
		if recordRetired {
			current.recordRetiredOutcome()
		}
		if c.tearingDown == current {
			c.tearingDown = nil
		}
		c.mu.Unlock()
	}()
	defer current.release()
	defer current.closeRelay()
	ctx = current.device.withPeerPin(ctx)
	entryID := current.openHomeEntry()
	err = c.client.stopPlayback(ctx, current.device, entryID)
	// The renderer's playlist is not ours to clear: remove only the entry
	// this cast inserted. Close() ends the session first and never sends a
	// late DeleteId for it.
	c.deleteOpenHomeEntry(current.requestID, current.device, entryID)
	return err
}

// stopDetachState classifies the outcome of a Stop attempt's atomic ownership
// check.
type stopDetachState int

const (
	// stopDetachOwned means this attempt detached the session it targeted.
	stopDetachOwned stopDetachState = iota
	// stopDetachGone means no session is active any more; another attempt
	// already detached the target.
	stopDetachGone
	// stopDetachForeign means a replacement session owns the controller. The
	// Stop attempt must leave it untouched.
	stopDetachForeign
)

// detachStopTarget re-validates that this Stop attempt still owns the session
// identified by originID and detaches it from the controller in one critical
// section. A replacement Cast clears c.stopping as soon as it begins but
// leaves c.active in place until it can retire it, so checking the generation
// and detaching separately would let a later Stop tear down a session it never
// owned. A successful detach registers the owner by session ID so later calls
// bound to that session can join it until it publishes its terminal result.
// The caller must not hold c.mu.
func (c *Controller) detachStopTarget(id, originID uint64, stopping *inFlightStop) (*castSession, stopDetachState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	current := c.active
	if current == nil {
		return nil, stopDetachGone
	}
	if current.originID != originID || current.requestID >= id {
		return nil, stopDetachForeign
	}
	c.active = nil
	c.tearingDown = current
	if stopping != nil {
		stopping.detached = true
		if c.detachedStops == nil {
			c.detachedStops = make(map[uint64]*inFlightStop)
		}
		c.detachedStops[originID] = stopping
	}
	return current, stopDetachOwned
}

// awaitExplicitStop waits for the explicit Stop that owns target's teardown and
// reports the result a coalesced Stop must return. It reports restored=true
// when the owner was canceled and handed the still-live session back, in which
// case the caller must retry the teardown itself. A waiter applies its own
// binding when the owner never detached the session and a replacement retired
// it: the retirement means ErrNoActiveCast to a bound caller and success to an
// unbound one. The caller must not hold c.mu.
func (c *Controller) awaitExplicitStop(ctx context.Context, active *inFlightStop, target *castStopOutcome, bound bool) (restored bool, err error) {
	select {
	case <-active.done:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if active.restored || active.retryWaiters {
		return true, nil
	}
	// The explicit Stop finished. An external STOPPED may have retired the
	// same session while this Stop waited for the gate; in that case cleanup
	// can still hold the device claim, so do not report success before it
	// finishes.
	if waitCleanup := c.cleanupDoneFor(target); waitCleanup != nil {
		select {
		case <-waitCleanup:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	if active.bindingDependent {
		// The owner never detached the session; another lifecycle path retired
		// it as a replacement. Each waiter reports its own binding.
		if bound {
			return false, ErrNoActiveCast
		}
		return false, nil
	}
	return false, active.err
}

// publishedRetirement reports the terminal result another lifecycle path
// published for the session a Stop attempt failed to detach. A replacement
// Cast, an external STOPPED or Close may have detached the session while the
// Stop waited for the command gate; the attempt must then report that
// retirement instead of a spurious cancellation, and coalesced waiters must
// observe it through the attempt. ok is false when the session has no
// published terminal outcome (e.g. a newer cast simply owns the lifecycle).
// The caller must not hold c.mu.
func (c *Controller) publishedRetirement(target *castStopOutcome, bound bool) (err error, waitCleanup <-chan struct{}, ok bool) {
	if target == nil {
		return nil, nil, false
	}
	c.mu.Lock()
	if !target.done {
		c.mu.Unlock()
		return nil, nil, false
	}
	replaced, outcomeErr, cleanup := target.replaced, target.err, target.cleanupDone
	c.mu.Unlock()
	if replaced {
		if bound {
			return ErrNoActiveCast, nil, true
		}
		return nil, nil, true
	}
	return outcomeErr, cleanup, true
}

// retiredStopResult reports the terminal result a Stop attempt must return when
// another lifecycle path retired the session it targeted while the attempt
// could not run and its own caller is still live. Close and a replacement Cast
// cancel the attempt's stop context, but the caller asked to stop a session that
// some other path has already retired; once that retirement is published the
// caller must observe the same result as its coalesced waiters instead of
// context.Canceled. A retirement still waiting on external cleanup is awaited
// only while the caller's own context is live. The caller must not hold c.mu or
// the command gate.
func (c *Controller) retiredStopResult(ctx context.Context, target *castStopOutcome, bound bool) (error, bool) {
	result, waitCleanup, published := c.publishedRetirement(target, bound)
	if !published {
		return nil, false
	}
	if waitCleanup != nil {
		select {
		case <-waitCleanup:
		case <-ctx.Done():
			return ctx.Err(), true
		}
	}
	return result, true
}

// cleanupDoneFor reports the external-cleanup completion channel recorded on
// outcome, if any. The caller must not hold c.mu.
func (c *Controller) cleanupDoneFor(outcome *castStopOutcome) <-chan struct{} {
	if outcome == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return outcome.cleanupDone
}

func (c *Controller) stopDevice(id uint64, dev Device, entryID uint64) {
	ctx, cancel, ok := c.cleanupContextFor(id)
	if !ok {
		return
	}
	defer cancel()
	ctx = dev.withPeerPin(ctx)
	_ = c.client.stopPlayback(ctx, dev, entryID)
}

// Close ends any active cast session without sending SOAP commands to the
// renderer. The relay stops, the device claim is released and the casting
// monitor is canceled. Close also waits for any external-stop cleanup already
// in progress. It is intended for shutdown and is safe to call repeatedly.
func (c *Controller) Close() {
	c.mu.Lock()
	closeID := c.beginLocked(CastStatus{State: CastIdle}, nil)
	c.closedAtID = closeID
	if c.cancelClose != nil {
		c.cancelClose()
		c.closeCtx = nil
		c.cancelClose = nil
	}
	session := c.active
	c.active = nil
	pending := c.pending
	c.pending = nil
	tearingDown := c.tearingDown
	c.tearingDown = nil
	externalTeardownDone := c.externalTeardownDone
	// Release device claims before publishing CastIdle so a caller that
	// immediately re-casts after observing CastIdle cannot hit ErrDeviceClaimed.
	if session != nil {
		// Shutdown ends the session without a renderer Stop; a coalesced stop
		// that was following it sees the same successful terminal result.
		session.recordStopOutcome(nil)
		session.release()
	}
	if pending != nil {
		pending.release()
	}
	if tearingDown != nil {
		tearingDown.release()
	}
	c.mu.Unlock()
	if session != nil {
		session.closeRelay()
	}
	if pending != nil {
		pending.closeRelay()
	}
	if tearingDown != nil {
		tearingDown.closeRelay()
	}
	if externalTeardownDone != nil {
		<-externalTeardownDone
	}
}

// runPlaybackCommand verifies the current OpenHome track under the session
// command gate. The monitor handles teardown if the renderer has advanced.
func (c *Controller) runPlaybackCommand(ctx context.Context, command func(context.Context, Device) error) error {
	return c.runSessionCommand(ctx, func(ctx context.Context, session *castSession) error {
		dev := session.device
		if dev.usesOpenHomePlaylist() {
			owned, err := c.client.ownsOpenHomeEntry(ctx, dev.OpenHomePlaylistControlURL, session.openHomeEntry())
			if err != nil {
				return err
			}
			if !owned {
				return ErrNoActiveCast
			}
		}
		return command(ctx, dev)
	})
}

func (c *Controller) runCommand(ctx context.Context, command func(context.Context, Device) error) error {
	return c.runSessionCommand(ctx, func(ctx context.Context, session *castSession) error {
		return command(ctx, session.device)
	})
}

// runSessionCommand runs command against the active session under the command
// gate, honoring an optional expected cast ID and canceling the command when
// the session ends.
func (c *Controller) runSessionCommand(ctx context.Context, command func(context.Context, *castSession) error) error {
	expectedID, bound := ctx.Value(expectedCastIDKey{}).(uint64)
	if bound && expectedID == 0 {
		return ErrNoActiveCast
	}
	if err := c.lockCommands(ctx); err != nil {
		return err
	}
	defer c.unlockCommands()
	// c.active is also cleared by Close without holding the command gate, so
	// it must be read under the mutex.
	c.mu.Lock()
	current := c.active
	c.mu.Unlock()
	if current == nil || !c.isCurrent(current.requestID) {
		return ErrNoActiveCast
	}
	if bound && current.originID != expectedID {
		return ErrNoActiveCast
	}
	// Bind every command to the renderer's verified discovery peer.
	ctx = current.device.withPeerPin(ctx)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(current.commandsCtx, cancel)
	defer stop()
	if current.commandsCtx.Err() != nil {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := command(ctx, current)
	if err == nil {
		c.lastContact = time.Now()
	}
	return err
}

// castMonitor snapshots the session the external-stop monitor watches. Fields
// are copied under the controller mutex because a canceled Stop rebinds the
// live session to a new request ID and command context. castID is the stable
// session identity reported to SetOnExternalStop callers.
type castMonitor struct {
	castID      uint64
	requestID   uint64
	device      Device
	session     *castSession
	commandsCtx context.Context
}

// startMonitorLocked launches the external-stop monitor for the active
// session. The caller must hold c.mu.
func (c *Controller) startMonitorLocked() {
	session := c.active
	if session == nil || session.commandsCtx == nil || c.closedAtID >= session.requestID {
		return
	}
	// Sessions created by activate always carry an origin ID; fall back to the
	// generation for synthetic sessions built directly by tests.
	castID := session.originID
	if castID == 0 {
		castID = session.requestID
	}
	monitor := &castMonitor{
		castID:      castID,
		requestID:   session.requestID,
		device:      session.device,
		session:     session,
		commandsCtx: session.commandsCtx,
	}
	interval := c.pollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	go c.monitorSession(monitor, interval)
}

// monitorSession polls the renderer's transport state while the session stays
// current. Two consecutive clean stop reports (STOPPED / NO_MEDIA_PRESENT for
// AVTransport, Stopped for OpenHome) retire the session locally so relays,
// device claims and caller sleep locks do not outlive a cast the renderer
// stopped on its own. A transient stop report followed by playback, a SOAP
// fault or a busy command gate never tears the session down. Sustained network
// failures back off and eventually retire a renderer that stays unreachable.
func (c *Controller) monitorSession(monitor *castMonitor, interval time.Duration) {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	delay := interval
	stoppedStreak := 0
	var unreachableSince time.Time
	for {
		select {
		case <-monitor.commandsCtx.Done():
			return
		case <-timer.C:
		}
		if !c.tryLockCommands() {
			timer.Reset(delay)
			continue
		}
		state, err := c.pollTransportStateLocked(monitor)
		if monitor.commandsCtx.Err() != nil {
			c.unlockCommands()
			return
		}

		var (
			posUpdate   PositionInfo
			hasPos      bool
			onPosUpdate func(uint64, PositionInfo)
		)
		disconnected := false
		if err != nil {
			stoppedStreak = 0
			delay = min(delay*2, max(interval, 30*time.Second))
			if rendererTransportFailure(err) {
				now := time.Now()
				if unreachableSince.IsZero() || c.lastContact.After(unreachableSince) {
					unreachableSince = now
				}
				disconnected = now.Sub(unreachableSince) >= 90*time.Second
			} else {
				// A SOAP fault (including unsupported GetTransportInfo) or an HTTP
				// response proves reachability. It cannot retire a playing session.
				unreachableSince = time.Time{}
			}
		} else {
			delay = interval
			unreachableSince = time.Time{}
			if isRendererStoppedState(state) {
				stoppedStreak++
			} else {
				stoppedStreak = 0
				if pos, ok := c.pollPositionInfoLocked(monitor); ok {
					posUpdate, onPosUpdate = c.recordPositionInfoLocked(monitor, pos)
					hasPos = onPosUpdate != nil
				}
			}
		}
		if disconnected || stoppedStreak >= 2 {
			done, onExternalStop := c.retireExternalStopLocked(monitor)
			c.unlockCommands()
			if done == nil {
				return
			}
			c.teardownExternalStop(monitor, done, disconnected)
			if onExternalStop != nil {
				onExternalStop(monitor.castID)
			}
			return
		}
		c.unlockCommands()
		if hasPos && onPosUpdate != nil {
			onPosUpdate(monitor.castID, posUpdate)
		}
		timer.Reset(delay)
	}
}

func (c *Controller) teardownExternalStop(monitor *castMonitor, done chan struct{}, disconnected bool) {
	defer func() {
		monitor.session.release()
		c.mu.Lock()
		if c.externalTeardownDone == done {
			c.externalTeardownDone = nil
		}
		close(done)
		c.mu.Unlock()
		if p := recover(); p != nil {
			log.Printf("dlna: external stop cleanup panicked: %v", p)
		}
	}()
	if !disconnected {
		// Try to remove the cast's playlist entry even if relay cleanup panics.
		defer c.deleteOpenHomeEntry(monitor.requestID, monitor.device, monitor.session.openHomeEntry())
	}
	monitor.session.closeRelay()
}

// rendererTransportFailure distinguishes a lost connection from a responsive
// renderer that rejects a SOAP action or returns malformed metadata.
func rendererTransportFailure(err error) bool {
	var op *net.OpError
	var dns *net.DNSError
	return errors.As(err, &op) || errors.As(err, &dns) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// pollTransportStateLocked performs one transport-state poll while holding the
// command gate. OpenHome Playlist-only renderers answer through their
// playlist service's TransportState action; every other renderer through
// GetTransportInfo. The caller must hold c.gate and remains responsible for
// releasing it. The poll is capped below the default interval so a hung
// renderer cannot pin the gate for a full command timeout on every tick.
func (c *Controller) pollTransportStateLocked(monitor *castMonitor) (string, error) {
	if monitor.commandsCtx.Err() != nil {
		return "", monitor.commandsCtx.Err()
	}
	ctx, cancel := context.WithTimeout(monitor.commandsCtx, monitorPollTimeout)
	defer cancel()
	ctx = monitor.device.withPeerPin(ctx)
	if monitor.device.usesOpenHomePlaylist() {
		controlURL := monitor.device.OpenHomePlaylistControlURL
		id, err := c.client.openHomeID(ctx, controlURL)
		if err == nil && id != monitor.session.openHomeEntry() {
			return "STOPPED", nil
		}
		return c.client.OpenHomeTransportState(ctx, controlURL)
	}
	info, err := c.client.GetTransportInfoWithService(ctx, monitor.device.AVTransportURL, monitor.device.AVTransportService())
	return info.CurrentTransportState, err
}

// pollPositionInfoLocked best-effort polls GetPositionInfo (and falls back to
// GetMediaInfo when GetPositionInfo faults, TrackURI is absent, or
// TrackDuration is still missing) while holding the command gate. Errors never
// retire the cast.
func (c *Controller) pollPositionInfoLocked(monitor *castMonitor) (PositionInfo, bool) {
	if monitor.commandsCtx.Err() != nil || monitor.device.usesOpenHomePlaylist() || monitor.device.AVTransportURL == "" {
		return PositionInfo{}, false
	}
	ctx, cancel := context.WithTimeout(monitor.commandsCtx, monitorPollTimeout)
	defer cancel()
	ctx = monitor.device.withPeerPin(ctx)

	c.mu.Lock()
	castURI := strings.TrimSpace(c.status.StreamURL)
	prevURI := ""
	sessionTrackAdvanced := false
	if c.active != nil && c.active.requestID == monitor.requestID {
		sessionTrackAdvanced = c.active.trackAdvanced
		if !positionProbeInconclusive(c.active.observedTrackURI) {
			prevURI = strings.TrimSpace(c.active.observedTrackURI)
		} else if c.active.hasLastPosition {
			prevURI = strings.TrimSpace(c.active.lastPosition.TrackURI)
		}
	}
	if positionProbeInconclusive(prevURI) && castURI != "" {
		prevURI = castURI
	}
	c.mu.Unlock()

	pos, err := c.client.GetPositionInfoWithService(ctx, monitor.device.AVTransportURL, monitor.device.AVTransportService())
	if err != nil {
		if ctx.Err() != nil {
			return PositionInfo{}, false
		}
		media, mErr := c.client.GetMediaInfoWithService(ctx, monitor.device.AVTransportURL, monitor.device.AVTransportService())
		if mErr != nil {
			return PositionInfo{}, false
		}
		curURI := strings.TrimSpace(media.CurrentURI)
		if positionProbeInconclusive(curURI) && media.MediaDuration <= 0 {
			return PositionInfo{}, false
		}
		out := PositionInfo{
			TrackDuration:   media.MediaDuration,
			RelTime:         0,
			PositionUnknown: true,
		}
		if !positionProbeInconclusive(curURI) {
			out.TrackURI = curURI
			monitor.session.resources.promoteMatchingRelay(curURI)
		}
		return out, true
	}

	trackURI := strings.TrimSpace(pos.TrackURI)
	posURIMissing := positionProbeInconclusive(trackURI)
	if !posURIMissing {
		monitor.session.resources.promoteMatchingRelay(trackURI)
	}
	// Retry GetMediaInfo whenever TrackURI is unidentified OR TrackDuration is
	// still missing, so a track whose first GetMediaInfo failed or returned 0
	// while initializing recovers its duration on subsequent polls.
	needMediaFallback := posURIMissing || pos.TrackDuration <= 0
	var mediaFallbackDur time.Duration
	if needMediaFallback && ctx.Err() == nil {
		if media, mErr := c.client.GetMediaInfoWithService(ctx, monitor.device.AVTransportURL, monitor.device.AVTransportService()); mErr == nil {
			curURI := strings.TrimSpace(media.CurrentURI)
			if posURIMissing && !positionProbeInconclusive(curURI) {
				promoted := monitor.session.resources.promoteMatchingRelay(curURI)
				trackChanged := !positionProbeInconclusive(prevURI) && !SameMediaURI(curURI, prevURI)
				beyondInitialCast := !positionProbeInconclusive(castURI) && !SameMediaURI(curURI, castURI)
				pos.TrackURI = curURI
				trackURI = curURI
				if trackChanged || promoted || beyondInitialCast || sessionTrackAdvanced {
					// GetPositionInfo did not identify the track after the cast
					// advanced past the initial URI, so its RelTime and
					// TrackDuration may still belong to the previous track on
					// both the first and every subsequent URI-less poll. Use
					// only GetMediaInfo's duration and mark position unknown.
					pos.RelTime = 0
					pos.TrackDuration = media.MediaDuration
					pos.PositionUnknown = true
				} else if pos.TrackDuration <= 0 && media.MediaDuration > 0 {
					pos.TrackDuration = media.MediaDuration
				}
			} else if pos.TrackDuration <= 0 && media.MediaDuration > 0 &&
				(positionProbeInconclusive(curURI) || posURIMissing || SameMediaURI(curURI, trackURI)) {
				pos.TrackDuration = media.MediaDuration
			}
			if media.MediaDuration > 0 {
				mediaFallbackDur = media.MediaDuration
			}
		}
	}
	if posURIMissing && positionProbeInconclusive(trackURI) && sessionTrackAdvanced {
		// Neither GetPositionInfo nor GetMediaInfo identified the current track
		// after the cast already advanced past the initial URI. Never publish the
		// unidentified GetPositionInfo's RelTime/TrackDuration as Track B's.
		if mediaFallbackDur > 0 {
			return PositionInfo{TrackDuration: mediaFallbackDur, PositionUnknown: true}, true
		}
		return PositionInfo{}, false
	}
	return pos, true
}

func (c *Controller) recordPositionInfoLocked(monitor *castMonitor, pos PositionInfo) (PositionInfo, func(uint64, PositionInfo)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.castRequestID != monitor.requestID || c.active == nil || c.active.requestID != monitor.requestID {
		return PositionInfo{}, nil
	}
	pos.Epoch = c.positionEpoch
	if !positionProbeInconclusive(pos.TrackURI) {
		prev := strings.TrimSpace(c.active.observedTrackURI)
		if positionProbeInconclusive(prev) {
			prev = strings.TrimSpace(c.status.StreamURL)
		}
		if !positionProbeInconclusive(prev) && !SameMediaURI(pos.TrackURI, prev) {
			c.active.trackAdvanced = true
		}
		c.active.observedTrackURI = strings.TrimSpace(pos.TrackURI)
	}
	c.active.lastPosition = pos
	c.active.hasLastPosition = true
	return pos, c.onPositionUpdate
}

// tryLockCommands acquires the command gate without blocking so the monitor
// can skip a poll while a user command is in flight.
func (c *Controller) tryLockCommands() bool {
	c.gateOnce.Do(func() { c.gate = make(chan struct{}, 1) })
	select {
	case c.gate <- struct{}{}:
		return true
	default:
		return false
	}
}

// retireExternalStopLocked detaches the active cast and registers its cleanup
// before publishing CastIdle. The caller holds the device claim through
// cleanup, which runs after the command gate and mutex have been released.
func (c *Controller) retireExternalStopLocked(monitor *castMonitor) (chan struct{}, func(castID uint64)) {
	c.mu.Lock()
	if c.castRequestID != monitor.requestID || c.active == nil || c.active.requestID != monitor.requestID {
		c.mu.Unlock()
		return nil, nil
	}
	// The renderer ended the session on its own, so any coalesced stop that
	// followed this cast can report a successful terminal result. Cleanup runs
	// after the command gate and mutex are released, so publish its completion
	// channel with the outcome: followers must not report success while
	// cleanup still holds the device claim.
	done := make(chan struct{})
	c.externalTeardownDone = done
	if outcome := c.active.stopOutcome; outcome != nil {
		outcome.cleanupDone = done
	}
	c.active.recordStopOutcome(nil)
	c.active = nil
	if c.cancelCommands != nil {
		c.cancelCommands()
		c.cancelCommands = nil
	}
	c.status = CastStatus{State: CastIdle}
	onExternalStop := c.onExternalStop
	c.mu.Unlock()
	return done, onExternalStop
}

// isRendererStoppedState reports whether a transport state means the renderer
// is no longer playing the cast.
func isRendererStoppedState(state string) bool {
	return strings.EqualFold(state, "STOPPED") || strings.EqualFold(state, "NO_MEDIA_PRESENT")
}

func claimDevice(id string) bool {
	claimMu.Lock()
	defer claimMu.Unlock()
	if _, claimed := claimedDeviceIDs[id]; claimed {
		return false
	}
	claimedDeviceIDs[id] = struct{}{}
	return true
}

func releaseDevice(id string) {
	claimMu.Lock()
	defer claimMu.Unlock()
	delete(claimedDeviceIDs, id)
}
