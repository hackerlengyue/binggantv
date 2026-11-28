package dlna

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strings"
	"sync"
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
			_, urlErr := parseHTTPURL(lanURL)
			if relayErr == nil && urlErr == nil && ctx.Err() == nil {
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
	pollInterval   time.Duration
	onExternalStop func(castID uint64)

	// The command gate orders SOAP calls and protects the active session.
	// Holding it across teardown keeps a stale Stop from interrupting a new cast.
	gateOnce    sync.Once
	gate        chan struct{}
	active      *castSession
	pending     *sessionResources
	tearingDown *castSession
}

type inFlightStop struct {
	done chan struct{}
	err  error
}

type sessionResources struct {
	key         string
	stopRelay   func()
	releaseOnce sync.Once
	relayOnce   sync.Once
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
	if r == nil || r.stopRelay == nil {
		return
	}
	r.relayOnce.Do(r.stopRelay)
}

type castSession struct {
	requestID   uint64
	device      Device
	key         string
	stopRelay   func()
	commandsCtx context.Context
	resources   *sessionResources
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

// ActiveCastID returns the active session's request ID, or zero if there is no active cast.
func (c *Controller) ActiveCastID() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		return 0
	}
	return c.active.requestID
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

type expectedCastIDKey struct{}

// WithExpectedCastID binds a control command to the given cast session.
// A zero ID rejects the command even if a new cast has since started.
func WithExpectedCastID(ctx context.Context, castID uint64) context.Context {
	return context.WithValue(ctx, expectedCastIDKey{}, castID)
}

func (c *Controller) Cast(ctx context.Context, dev Device, title, streamURL string, headers map[string]string, enhanced bool, relay RelayFunc) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	status := CastStatus{State: CastPreparing, DeviceID: dev.ID, DeviceName: dev.FriendlyName, StreamURL: streamURL}
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	id, err := c.beginIfAlive(request, status, cancel)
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

	// Retire the previous cast before preparing the relay. Keep relay startup
	// outside the command gate so a superseding cast can proceed after canceling it.
	if err := c.lockCommands(request); err != nil {
		return err
	}
	if c.isCurrent(id) && request.Err() == nil {
		c.retire()
	}
	c.unlockCommands()
	if err := request.Err(); err != nil {
		return err
	}
	if _, err := parseHTTPURL(dev.AVTransportURL); err != nil {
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
		key = dev.AVTransportURL
	}
	res, err := c.claimPending(id, key, cleanupRelay)
	if err != nil {
		return err
	}
	cleanupRelay = res.closeRelay
	connected := false
	defer func() {
		if !connected {
			c.clearPending(res)
			res.release()
		}
	}()
	if err := c.client.SetAVTransportURIWithService(request, dev.AVTransportURL, dev.AVTransportService(), address, title); err != nil {
		if !c.wasClosedAfter(id) {
			c.stopDevice(dev)
		}
		return err
	}
	if err := c.client.PlayWithService(request, dev.AVTransportURL, dev.AVTransportService()); err != nil {
		if !c.wasClosedAfter(id) {
			c.stopDevice(dev)
		}
		return err
	}

	// Detach the live relay from the caller's deadline before publishing it.
	forwardCancellation()
	status.State = CastCasting
	if err := c.activate(request, id, status, dev, res); err != nil {
		if !c.wasClosedAfter(id) {
			c.stopDevice(dev)
		}
		return err
	}
	cleanupRelay = nil
	connected = true
	return nil
}

func (c *Controller) Play(ctx context.Context) error {
	return c.runCommand(ctx, func(ctx context.Context, dev Device) error {
		return c.client.PlayWithService(ctx, dev.AVTransportURL, dev.AVTransportService())
	})
}

func (c *Controller) Pause(ctx context.Context) error {
	return c.runCommand(ctx, func(ctx context.Context, dev Device) error {
		return c.client.PauseWithService(ctx, dev.AVTransportURL, dev.AVTransportService())
	})
}

func (c *Controller) Seek(ctx context.Context, d time.Duration) error {
	return c.runCommand(ctx, func(ctx context.Context, dev Device) error {
		return c.client.SeekWithService(ctx, dev.AVTransportURL, dev.AVTransportService(), d)
	})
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
	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	if stopping := c.stopping; stopping != nil {
		c.mu.Unlock()
		select {
		case <-stopping.done:
			return stopping.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	status := c.status
	status.State = CastStopping
	status.Error = ""
	id := c.beginLocked(status, nil)
	lifecycleCtx := c.lifecycleCtxLocked()
	stopping := &inFlightStop{done: make(chan struct{})}
	c.stopping = stopping
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		stopping.err = err
		if c.stopping == stopping {
			c.stopping = nil
		}
		close(stopping.done)
		c.mu.Unlock()
	}()

	stopCtx, cancelStop := context.WithCancel(ctx)
	defer cancelStop()
	stopOnClose := context.AfterFunc(lifecycleCtx, cancelStop)
	defer stopOnClose()

	if err := c.lockCommands(stopCtx); err != nil {
		c.restoreCanceledStop(id)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	defer c.unlockCommands()
	if !c.isCurrent(id) {
		return context.Canceled
	}
	if err := stopCtx.Err(); err != nil {
		c.restoreCanceledStop(id)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	status = CastStatus{State: CastIdle}
	err = c.stopActive(stopCtx)
	if err != nil {
		err = fmt.Errorf("停止投屏失败。请检查设备网络连接，或在投屏设备上停止播放。: %w", err)
		status.Error = err.Error()
	}
	c.setStatus(id, status)
	return err
}

func (c *Controller) restoreCanceledStop(id uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.castRequestID != id || c.closedAtID >= id {
		return
	}
	if c.active != nil {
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
		// The restored session needs a fresh external-stop monitor: the one
		// started at activation watched the canceled command context.
		c.startMonitorLocked()
	} else {
		c.status = CastStatus{State: CastIdle}
	}
}

func (c *Controller) beginIfAlive(ctx context.Context, status CastStatus, cancel context.CancelFunc) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return c.beginLocked(status, cancel), nil
}

func (c *Controller) begin(status CastStatus, cancel context.CancelFunc) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.beginLocked(status, cancel)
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

func (c *Controller) cleanupContext() (context.Context, context.CancelFunc) {
	c.mu.Lock()
	lifecycleCtx := c.lifecycleCtxLocked()
	c.mu.Unlock()
	return context.WithTimeout(lifecycleCtx, cleanupTimeout)
}

func (c *Controller) wasClosedAfter(id uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closedAtID >= id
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
	res := &sessionResources{key: key, stopRelay: stopRelay}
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
		requestID:   id,
		device:      dev,
		key:         res.key,
		stopRelay:   res.closeRelay,
		commandsCtx: commandsCtx,
		resources:   res,
	}
	c.cancelCommands = cancel
	c.cancelRequest = nil
	c.status = status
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

func (c *Controller) retire() {
	ctx, cancel := c.cleanupContext()
	defer cancel()
	_ = c.stopActive(ctx)
}

// retireStaleSession stops a session superseded by cast id when that cast
// never reached retire: its generation was replaced (so its command context
// was canceled) but the session itself is still active.
func (c *Controller) retireStaleSession(id uint64) {
	if !c.hasStaleSession(id) {
		return
	}
	ctx, cancel := c.cleanupContext()
	defer cancel()
	if err := c.lockCommands(ctx); err != nil {
		return
	}
	defer c.unlockCommands()
	if !c.hasStaleSession(id) {
		return
	}
	_ = c.stopActive(ctx)
}

func (c *Controller) hasStaleSession(id uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.castRequestID == id && c.active != nil && c.active.requestID < id
}

func (c *Controller) stopActive(ctx context.Context) error {
	c.mu.Lock()
	current := c.active
	c.active = nil
	if current != nil {
		c.tearingDown = current
	}
	c.mu.Unlock()
	if current != nil {
		defer func() {
			c.mu.Lock()
			if c.tearingDown == current {
				c.tearingDown = nil
			}
			c.mu.Unlock()
		}()
		defer current.release()
		defer current.closeRelay()
		return c.client.StopWithService(ctx, current.device.AVTransportURL, current.device.AVTransportService())
	}
	return nil
}

func (c *Controller) stopDevice(dev Device) {
	ctx, cancel := c.cleanupContext()
	defer cancel()
	_ = c.client.StopWithService(ctx, dev.AVTransportURL, dev.AVTransportService())
}

// Close ends any active cast session without sending SOAP commands to the
// renderer. The relay stops, the device claim is released and the casting
// monitor is canceled. It is intended for shutdown and is safe to call
// repeatedly.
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
	// Release device claims before publishing CastIdle so a caller that
	// immediately re-casts after observing CastIdle cannot hit ErrDeviceClaimed.
	if session != nil {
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
}

func (c *Controller) runCommand(ctx context.Context, command func(context.Context, Device) error) error {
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
	if bound && current.requestID != expectedID {
		return ErrNoActiveCast
	}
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
	return command(ctx, current.device)
}

// castMonitor snapshots the session the external-stop monitor watches. Fields
// are copied under the controller mutex because a canceled Stop rebinds the
// live session to a new request ID and command context.
type castMonitor struct {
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
	monitor := &castMonitor{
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
// current. Two consecutive clean STOPPED or NO_MEDIA_PRESENT reports retire
// the session locally so relays, device claims and caller sleep locks do not
// outlive a cast the renderer stopped on its own. A transient stop report
// followed by playback, a SOAP error or a busy command gate never tears the
// session down.
func (c *Controller) monitorSession(monitor *castMonitor, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	stoppedStreak := 0
	for {
		select {
		case <-monitor.commandsCtx.Done():
			return
		case <-ticker.C:
		}
		if monitor.commandsCtx.Err() != nil {
			return
		}
		if !c.tryLockCommands() {
			// A user command is in flight; skip this tick without
			// changing the stop streak.
			continue
		}
		state, clean := c.pollTransportStateLocked(monitor)
		if !clean {
			c.unlockCommands()
			// The renderer failed to answer or the session was superseded
			// mid-poll: an error report is not a stop report.
			stoppedStreak = 0
			continue
		}
		if isRendererStoppedState(state) {
			stoppedStreak++
			if stoppedStreak >= 2 {
				// Keep the command gate held across the c.mu teardown transition
				// so a concurrent Play/Pause/Seek cannot race between poll and retire.
				retired, onExternalStop := c.retireExternalStopLocked(monitor)
				c.unlockCommands()
				if retired {
					monitor.session.closeRelay()
					if onExternalStop != nil {
						onExternalStop(monitor.requestID)
					}
				}
				return
			}
		} else {
			stoppedStreak = 0
		}
		c.unlockCommands()
	}
}

// pollTransportStateLocked performs one GetTransportInfo poll while holding the
// command gate. The caller must hold c.gate and remains responsible for
// releasing it. The poll is capped below the default interval so a hung
// renderer cannot pin the gate for a full command timeout on every tick.
func (c *Controller) pollTransportStateLocked(monitor *castMonitor) (state string, clean bool) {
	if monitor.commandsCtx.Err() != nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(monitor.commandsCtx, monitorPollTimeout)
	defer cancel()
	info, err := c.client.GetTransportInfoWithService(ctx, monitor.device.AVTransportURL, monitor.device.AVTransportService())
	if err != nil {
		return "", false
	}
	return info.CurrentTransportState, true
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

// retireExternalStopLocked commits the local idle state and releases the device
// claim under c.mu while the caller still holds c.gate (matching the
// c.gate -> c.mu lock order used by Cast/Stop/runCommand). It returns the
// latest registered onExternalStop callback so runtime SetOnExternalStop updates
// take effect for already-active sessions, and callers invoke stopRelay and
// onExternalStop only after releasing both c.mu and c.gate.
func (c *Controller) retireExternalStopLocked(monitor *castMonitor) (bool, func(castID uint64)) {
	c.mu.Lock()
	if c.castRequestID != monitor.requestID || c.active == nil || c.active.requestID != monitor.requestID {
		c.mu.Unlock()
		return false, nil
	}
	session := c.active
	c.active = nil
	if c.cancelCommands != nil {
		c.cancelCommands()
		c.cancelCommands = nil
	}
	// claimMu is a strict leaf lock; release before publishing CastIdle.
	session.release()
	c.status = CastStatus{State: CastIdle}
	onExternalStop := c.onExternalStop
	c.mu.Unlock()
	return true, onExternalStop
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
