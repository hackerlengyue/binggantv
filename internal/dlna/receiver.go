package dlna

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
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
	"syscall"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/parser/m3u"
	"binggantv/internal/winproc"
)

const (
	avTransportPath       = "/AVTransport"
	renderingControlPath  = "/RenderingControl"
	connectionManagerPath = "/ConnectionManager"
	descriptionPath       = "/description.xml"
	mediaUploadPath       = "/media/upload"
	mediaServePrefix      = "/media/"
	upnpDeviceNamespace   = "urn:schemas-upnp-org:device-1-0"
	upnpControlNamespace  = "urn:schemas-upnp-org:control-1-0"
	maxURILength          = 8192

	// defaultReceiverFriendlyName names the receiver when Receiver.FriendlyName
	// is unset, so a discovered device is never advertised under an empty name.
	defaultReceiverFriendlyName = "饼干TV"
	// receiverSSDPServer is the SERVER header the receiver advertises in its
	// SSDP replies and NOTIFY announcements.
	receiverSSDPServer = "UPnP/1.0 binggantv/1.0"

	// defaultMaxUploadBytes caps a local media push when Receiver.MaxUploadBytes
	// is unset. Senders stream the whole file in one request.
	defaultMaxUploadBytes = int64(512 << 20)
	maxUploadTitleRunes   = 120
	defaultUploadTitle    = "本地上传视频"

	// maxConcurrentUploads bounds simultaneous POST /media/upload handlers so a
	// burst cannot fill the disk or pin every request goroutine.
	maxConcurrentUploads = 2
	// maxConcurrentDownloads bounds simultaneous GET /media/<token> handlers so
	// a local burst cannot exhaust file descriptors or the server's write path.
	maxConcurrentDownloads = 32
	// maxMetadataTitleRunes caps the title copied out of DIDL-Lite metadata. A
	// renderer may send megabytes of DIDL, so the stored and re-emitted title
	// must be bounded instead of forwarded verbatim.
	maxMetadataTitleRunes = 512
	// defaultUploadIdleTimeout bounds a single body read of an upload, so a
	// stalled sender is dropped instead of pinning the handler forever.
	defaultUploadIdleTimeout = 30 * time.Second
	// defaultUploadTotalTimeout caps the whole upload even when a sender
	// trickles bytes fast enough to keep refreshing the idle deadline.
	defaultUploadTotalTimeout = 10 * time.Minute
	// defaultDownloadIdleTimeout bounds a single write of a served pushed file,
	// so a stalled player is dropped instead of pinning the handler and the
	// open file descriptor forever.
	defaultDownloadIdleTimeout = 30 * time.Second
	// maxDownloadDuration caps one download even when a peer trickles reads
	// fast enough to keep refreshing the idle write deadline.
	maxDownloadDuration = 30 * time.Minute
	// stopShutdownTimeout bounds the graceful drain in Stop so a stalled peer
	// cannot delay teardown; remaining connections are closed right after.
	stopShutdownTimeout = time.Second

	receiverMediaTempPrefix = "kankan-dlna-media-"
	legacyUploadMaxAge      = time.Hour
	// ssdpRejoinInterval is the fallback SSDP interface scan. OS network-change
	// events call RefreshInterfaces for an immediate re-check, so the periodic
	// scan only has to catch memberships those events miss.
	ssdpRejoinInterval = 30 * time.Second
)

// mediaUploadExtensions whitelists the file types a sender may push. The
// extension chooses the temporary file name and served Content-Type; it never
// comes from the upload's own headers.
var mediaUploadExtensions = map[string]struct{}{
	".mp4": {}, ".m4v": {}, ".mov": {}, ".mkv": {}, ".ts": {},
	".flv": {}, ".webm": {}, ".mp3": {}, ".aac": {},
}

var ErrSSDPPortInUse = errors.New("SSDP 端口 1900 已被占用，请重新尝试")

// ReceivedMedia is the receiver's current playback state when an action arrives.
// Action is the UPnP action name. Position is the requested playback position.
// HasRenderingState marks Volume (0–100) and Muted as receiver state.
// LocalURL is populated only for media uploaded directly to this receiver and
// carries the receiver-owned local URL (loopback on wildcard/loopback binds, or
// the exact bound listener address on interface-specific binds), while URL
// keeps the LAN address returned to the sender.
type ReceivedMedia struct {
	Title             string
	URL               string
	LocalURL          string
	Action            string
	Volume            int
	Muted             bool
	HasRenderingState bool
	Position          time.Duration
	MediaGen          uint64
	CommandSeq        uint64
}

// Receiver serves a MediaRenderer on the LAN. Set its configuration fields
// before calling Start. OnReceive, PositionProvider, and MediaDurationProvider
// run in SOAP command order while holding the SOAP command lock on an HTTP
// handler goroutine. They should return promptly and must not call back into
// the Receiver.
type Receiver struct {
	FriendlyName     string
	ListenAddr       string // HTTP listen address, defaults to 0.0.0.0:0.
	SSDPAddr         string // UDP listen address, defaults to 239.255.255.250:1900.
	DisableSSDP      bool
	OnReceive        func(ReceivedMedia)
	PositionProvider func() (position, duration time.Duration)
	// MediaPositionProvider reports live playback position and duration scoped
	// to a specific media generation so stale updates from an outgoing clip
	// cannot bleed into a newly uploaded or loaded track. Return a negative
	// position and zero duration when the generation is not current or unknown.
	MediaPositionProvider func(mediaGen uint64) (position, duration time.Duration)
	// MediaDurationProvider reports the duration of a specific media generation,
	// including a prepared track while stopped. Return zero until it is known.
	MediaDurationProvider func(mediaGen uint64) time.Duration
	// MaxUploadBytes caps the body of POST /media/upload. Senders that share a
	// local video file upload it to the receiver, which serves it back on the
	// LAN and starts playback. A non-positive value uses the 512 MiB default.
	MaxUploadBytes int64
	// ListenFunc optionally overrides how Start opens the HTTP TCP listener.
	// Production leaves it nil so Start binds ListenAddr directly.
	ListenFunc func(ctx context.Context, addr string) (net.Listener, error)

	// uploadIdleTimeout and uploadTotalTimeout tune the upload read deadlines.
	// Zero values select the production defaults; tests set them before Start.
	// A running receiver keeps the values it started with.
	uploadIdleTimeout  time.Duration
	uploadTotalTimeout time.Duration
	// downloadIdleTimeout tunes the rolling write deadline of served pushed
	// media. A zero value selects defaultDownloadIdleTimeout; tests set it
	// before Start and a running receiver keeps the value it started with.
	downloadIdleTimeout time.Duration
	// listen opens the HTTP listener. Production leaves it nil, which listens
	// on ListenAddr. Tests override it to wrap accepted connections, e.g. to
	// count the bytes the server actually reads from a request body.
	listen func(ctx context.Context, addr string) (net.Listener, error)
	// notifySender overrides the SSDP NOTIFY broadcaster so tests can capture
	// ssdp:alive/byebye announcements without multicast traffic. A non-nil
	// value also enables announcements for a unicast SSDPAddr.
	notifySender func(packets [][]byte, byebye bool) error
	// notifyInterval overrides the alive refresh interval; zero selects half
	// the advertised CACHE-CONTROL max-age (15 minutes).
	notifyInterval time.Duration
	// removeFile overrides os.Remove for uploaded media cleanup so tests on
	// non-Windows hosts can simulate Windows sharing-violation failures.
	removeFile func(string) error

	mu                   sync.Mutex
	id                   string
	run                  *receiverRun
	mediaSequence        atomic.Uint64 // shared across restarts, including overlapping shutdowns
	transportCmdSequence atomic.Uint64 // monotonic across transport-state-changing SOAP/upload commands
	// Runs share a UDN. A replacement advertises only after its predecessor
	// has finished announcing departure.
	lastNotifyDone <-chan struct{}
	shutdown       *receiverShutdown
}

type receiverShutdown struct {
	done chan struct{}
	err  error
}

type receiverRun struct {
	ctx             context.Context
	server          *http.Server
	httpAddr        *net.TCPAddr
	localLoopbackIP net.IP
	ssdpMu          sync.Mutex
	ssdp            []ssdpListener
	ssdpChanged     chan struct{}
	// ssdpRefresh wakes the multicast interface watcher for an immediate scan
	// instead of waiting for the slow fallback tick.
	ssdpRefresh chan struct{}
	cancel      context.CancelFunc
	unwatch     func() bool
	workers     sync.WaitGroup

	// httpWG tracks active HTTP handlers. handlerMu guards handlersClosed so
	// Stop can freeze new handler registrations before waiting on httpWG,
	// making Add and Wait strictly ordered.
	httpWG         sync.WaitGroup
	handlerMu      sync.Mutex
	handlersClosed bool

	udn                   string
	friendlyName          string
	descriptionOnce       sync.Once
	descriptionXML        []byte
	onReceive             func(ReceivedMedia)
	positionProvider      func() (position, duration time.Duration)
	mediaPositionProvider func(mediaGen uint64) (position, duration time.Duration)
	mediaDurationProvider func(mediaGen uint64) time.Duration

	mediaDir       string
	maxUploadBytes int64

	// uploadSem is a capacity-maxConcurrentUploads semaphore; uploadIdleTimeout
	// and uploadTotalTimeout are the per-read and whole-upload deadlines.
	uploadSem           chan struct{}
	uploadIdleTimeout   time.Duration
	uploadTotalTimeout  time.Duration
	downloadIdleTimeout time.Duration
	// downloadSem is a capacity-maxConcurrentDownloads semaphore: a burst of
	// /media/<token> requests past the cap is answered 503 instead of pinning
	// unbounded file descriptors and handler goroutines.
	downloadSem chan struct{}

	// SSDP NOTIFY announcements (APTV Ch. 9.1.1): the run broadcasts an
	// ssdp:alive burst on Start and every notifyInterval, and one ssdp:byebye
	// burst on Stop. Each burst uses the address of its sending interface and
	// the configured multicast group.
	notifyAddr     string
	notifySender   func(packets [][]byte, byebye bool) error
	notifyInterval time.Duration
	notifyDone     chan struct{}

	// pushedMu guards the single locally pushed media file that /media/<token>
	// serves. It is separate from the SOAP command lock so a long upload or
	// download never blocks Play/Pause/Stop.
	pushedMu sync.RWMutex
	pushed   *pushedMedia
	// publishMu serializes install-and-notify of pushed media, so an older
	// upload can never announce a URL a newer upload already replaced.
	publishMu sync.Mutex

	// pendingRemoveMu guards pendingRemovals, paths whose os.Remove failed
	// (such as on Windows while a reader still held a handle). They are retried
	// whenever a download reader closes, on subsequent uploads, and on Stop.
	pendingRemoveMu sync.Mutex
	pendingRemovals []string
	removeFile      func(string) error

	// cmdLock is a capacity-1 semaphore paired with commands so waiting SOAP
	// requests can abort on context cancellation while all SOAP actions,
	// callbacks, providers, and local hooks remain strictly serialized under
	// the same command lock. Acquire cmdLock (when non-nil) before commands,
	// and release commands before cmdLock.
	cmdLock              chan struct{}
	commands             sync.Mutex
	media                ReceivedMedia
	mediaGen             uint64
	mediaSequence        *atomic.Uint64
	transportCmdSeq      uint64
	transportCmdSequence *atomic.Uint64
	duration             time.Duration
	transport            string
}

type ssdpListener struct {
	conn *net.UDPConn
	ip   net.IP
	key  ssdpInterfaceKey
}

type ssdpInterfaceKey struct {
	index int
	name  string
	ip    [4]byte
}

func (iface ssdpInterfaceKey) matches(candidate ssdpInterface) bool {
	return iface.index == candidate.device.Index && iface.name == candidate.device.Name && iface.ip == candidate.ip
}

// Start returns the receiver's HTTP host:port. If SSDP fails, Start returns
// both the usable HTTP address and an error. Stop still owns that listener.
func (r *Receiver) Start(ctx context.Context) (addr string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.run != nil {
		return "", fmt.Errorf("DLNA 接收服务已启动")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	addr = r.ListenAddr
	if addr == "" {
		addr = "0.0.0.0:0"
	}
	listen := r.listen
	if listen == nil {
		listen = r.ListenFunc
	}
	if listen == nil {
		listen = func(ctx context.Context, addr string) (net.Listener, error) {
			return (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
		}
	}
	listener, err := listen(ctx, addr)
	if err != nil {
		return "", fmt.Errorf("启动 DLNA 接收服务: %w", err)
	}
	if r.id == "" {
		r.id = receiverUDN()
	}
	name := strings.TrimSpace(r.FriendlyName)
	if name == "" {
		name = defaultReceiverFriendlyName
	}
	// Uploaded media lives in a private temp directory owned by this run, so
	// every upload disappears when the receiver stops.
	tempRoot := os.TempDir()
	cleanupReceiverUploads(tempRoot, time.Now())
	mediaDir, err := os.MkdirTemp(tempRoot, fmt.Sprintf("%s%d-", receiverMediaTempPrefix, os.Getpid()))
	if err != nil {
		_ = listener.Close()
		return "", fmt.Errorf("创建 DLNA 媒体上传目录: %w", err)
	}
	maxUpload := r.MaxUploadBytes
	if maxUpload <= 0 {
		maxUpload = defaultMaxUploadBytes
	}
	uploadIdle, uploadTotal := r.uploadTimeouts()
	downloadIdle := r.downloadIdleTimeout
	if downloadIdle <= 0 {
		downloadIdle = defaultDownloadIdleTimeout
	}
	lifetime, cancel := context.WithCancel(ctx)
	localLoopbackIP := net.IPv4(127, 0, 0, 1)
	if host, _, splitErr := net.SplitHostPort(addr); splitErr == nil {
		if parsedHost, parseErr := netip.ParseAddr(host); parseErr == nil && parsedHost.Is6() && !parsedHost.Is4In6() && parsedHost.IsUnspecified() {
			localLoopbackIP = net.IPv6loopback
		}
	}
	run := &receiverRun{
		ctx:                   lifetime,
		mediaSequence:         &r.mediaSequence,
		transportCmdSequence:  &r.transportCmdSequence,
		httpAddr:              listener.Addr().(*net.TCPAddr),
		localLoopbackIP:       localLoopbackIP,
		cancel:                cancel,
		udn:                   r.id,
		friendlyName:          name,
		onReceive:             r.OnReceive,
		positionProvider:      r.PositionProvider,
		mediaPositionProvider: r.MediaPositionProvider,
		mediaDurationProvider: r.MediaDurationProvider,
		mediaDir:              mediaDir,
		maxUploadBytes:        maxUpload,
		uploadSem:             make(chan struct{}, maxConcurrentUploads),
		uploadIdleTimeout:     uploadIdle,
		uploadTotalTimeout:    uploadTotal,
		downloadIdleTimeout:   downloadIdle,
		downloadSem:           make(chan struct{}, maxConcurrentDownloads),
		removeFile:            r.removeFile,
		cmdLock:               make(chan struct{}, 1),
		media:                 ReceivedMedia{Volume: 100, HasRenderingState: true},
		transport:             "NO_MEDIA_PRESENT",
	}
	run.server = &http.Server{
		Handler:           run,
		BaseContext:       func(net.Listener) context.Context { return lifetime },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	interfaces := ssdpInterfaces()
	multicast := !r.DisableSSDP && ssdpAddrIsMulticast(r.SSDPAddr)
	if !r.DisableSSDP {
		run.ssdp, err = listenSSDP(r.SSDPAddr, interfaces)
	}
	r.run = run
	run.workers.Go(func() { _ = run.server.Serve(listener) })
	for _, socket := range run.ssdp {
		run.workers.Go(func() { run.serveSSDP(socket) })
	}
	if multicast {
		run.ssdpChanged = make(chan struct{}, 1)
		run.ssdpRefresh = make(chan struct{}, 1)
		addr := r.SSDPAddr
		run.workers.Go(func() { run.watchSSDPInterfaces(addr) })
	}
	// Announce the renderer with ssdp:alive so renderer lists populate without
	// waiting for an M-SEARCH, matching APTV Ch. 9.1.1. The sender override in
	// tests both captures the packets and enables announcements for a unicast
	// SSDPAddr without touching the multicast group. The announcement
	// destination is resolved only here: with SSDP disabled a hostname
	// SSDPAddr must not trigger a DNS lookup during Start.
	if !r.DisableSSDP && (r.notifySender != nil || multicast) {
		run.notifyAddr = receiverNotifyAddr(r.SSDPAddr)
		run.notifySender = r.notifySender
		run.notifyInterval = r.notifyInterval
		if run.notifyInterval <= 0 {
			run.notifyInterval = ssdpAliveRefreshInterval
		}
		run.notifyDone = make(chan struct{})
		previous := r.lastNotifyDone
		r.lastNotifyDone = run.notifyDone
		run.workers.Go(func() { run.ssdpNotifyLoop(previous) })
	}
	run.unwatch = context.AfterFunc(lifetime, func() { _ = r.stop(run) })

	return run.addressFor(firstSSDPInterfaceIP(interfaces), nil), err
}

// SetMaxUploadBytes caps the body of POST /media/upload. A non-positive value
// restores the 512 MiB default. Call it before Start; a running receiver keeps
// the limit it started with.
func (r *Receiver) SetMaxUploadBytes(limit int64) {
	r.mu.Lock()
	r.MaxUploadBytes = limit
	r.mu.Unlock()
}

// SSDPAddress returns the active UDP socket address, if enabled.
func (r *Receiver) SSDPAddress() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.run == nil {
		return ""
	}
	r.run.ssdpMu.Lock()
	defer r.run.ssdpMu.Unlock()
	if len(r.run.ssdp) == 0 {
		return ""
	}
	return r.run.ssdp[0].conn.LocalAddr().String()
}

// SetTransportState reports a local playback change.
func (r *Receiver) SetTransportState(state string) {
	r.setTransportState(state, nil, nil)
}

// SetTransportStateForMedia reports a local transport change for the given media generation.
func (r *Receiver) SetTransportStateForMedia(mediaGen uint64, state string) {
	r.setTransportState(state, &mediaGen, nil)
}

// SetTransportStateForCommand reports a local transport change only if the
// receiver is still on the exact (mediaGen, commandSeq) revision. A delayed
// writeback (for example a cast failure or local-playback supersede) can
// therefore never overwrite a newer SOAP Play/Pause/Stop for the same mediaGen.
func (r *Receiver) SetTransportStateForCommand(mediaGen, commandSeq uint64, state string) {
	r.setTransportState(state, &mediaGen, &commandSeq)
}

func (r *Receiver) setTransportState(state string, mediaGen, commandSeq *uint64) {
	switch state {
	case "PLAYING", "PAUSED_PLAYBACK", "STOPPED", "NO_MEDIA_PRESENT":
	default:
		return
	}
	r.mu.Lock()
	run := r.run
	r.mu.Unlock()
	if run == nil {
		return
	}
	run.lockCommands()
	mediaMatch := mediaGen == nil || (run.mediaGen == *mediaGen && run.media.URL != "")
	cmdMatch := commandSeq == nil || run.transportCmdSeq == *commandSeq
	if mediaMatch && cmdMatch {
		run.transport = state
	}
	run.unlockCommands()
}

// SetPosition reports a local seek, including while transport is stopped.
func (r *Receiver) SetPosition(pos time.Duration) {
	r.setPosition(pos, nil, nil)
}

// SetPositionForMedia reports a local seek for the given media generation.
func (r *Receiver) SetPositionForMedia(mediaGen uint64, pos time.Duration) {
	r.SetPositionForMediaWithHook(mediaGen, pos, nil)
}

// SetPositionForMediaWithHook updates the position and runs onApplied while
// holding the SOAP command lock. The hook must not call back into the Receiver.
func (r *Receiver) SetPositionForMediaWithHook(mediaGen uint64, pos time.Duration, onApplied func()) bool {
	return r.setPosition(pos, &mediaGen, onApplied)
}

func (r *Receiver) setPosition(pos time.Duration, mediaGen *uint64, onApplied func()) bool {
	return r.updateMedia(mediaGen, onApplied, func(media *ReceivedMedia) {
		media.Position = max(0, pos)
	})
}

// SetVolumeForMedia reports a local volume change for the given media generation.
func (r *Receiver) SetVolumeForMedia(mediaGen uint64, volume int) {
	r.UpdateRenderingForMedia(mediaGen, &volume, nil, nil)
}

// SetMuteForMedia reports a local mute change for the given media generation.
func (r *Receiver) SetMuteForMedia(mediaGen uint64, muted bool) {
	r.UpdateRenderingForMedia(mediaGen, nil, &muted, nil)
}

// UpdateRenderingForMedia applies the supplied controls and runs onApplied
// under the SOAP command lock. The hook must not call back into the Receiver.
func (r *Receiver) UpdateRenderingForMedia(mediaGen uint64, volume *int, muted *bool, onApplied func()) bool {
	return r.updateMedia(&mediaGen, onApplied, func(media *ReceivedMedia) {
		if volume != nil {
			media.Volume = min(100, max(0, *volume))
		}
		if muted != nil {
			media.Muted = *muted
		}
	})
}

func (r *Receiver) updateMedia(mediaGen *uint64, onApplied func(), update func(*ReceivedMedia)) bool {
	r.mu.Lock()
	run := r.run
	r.mu.Unlock()
	if run == nil {
		return false
	}
	run.lockCommands()
	defer run.unlockCommands()
	if run.media.URL == "" || (mediaGen != nil && run.mediaGen != *mediaGen) {
		return false
	}
	update(&run.media)
	if onApplied != nil {
		onApplied()
	}
	return true
}

func (r *Receiver) Stop() error {
	return r.stop(nil)
}

func (r *Receiver) stop(expected *receiverRun) error {
	r.mu.Lock()
	run := r.run
	previous := r.shutdown
	if run == nil || (expected != nil && expected != run) {
		r.mu.Unlock()
		if expected == nil && previous != nil {
			<-previous.done
			return previous.err
		}
		return nil
	}
	shutdown := &receiverShutdown{done: make(chan struct{})}
	r.shutdown = shutdown
	r.run = nil
	r.mu.Unlock()

	// The run is detached from the Receiver now: every wait below runs without
	// holding r.mu so concurrent Start/Stop and local state setters stay live.
	if run.unwatch != nil {
		run.unwatch()
	}
	run.cancel()
	// Let the notify loop finish its matching ssdp:byebye burst before
	// shutting down the listeners.
	if run.notifyDone != nil {
		<-run.notifyDone
	}
	run.ssdpMu.Lock()
	for _, socket := range run.ssdp {
		_ = socket.conn.Close()
	}
	run.ssdp = nil
	run.ssdpMu.Unlock()
	var err error
	if run.server != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), stopShutdownTimeout)
		_ = run.server.Shutdown(shutdownCtx)
		cancel()
		err = run.server.Close()
	}
	run.workers.Wait()
	// Handlers that outlived the graceful drain are closed now; wait for them
	// before deleting the media directory they may still be writing.
	run.closeHandlers()
	run.clearPushedMedia()
	run.retryPendingRemovals()
	if run.mediaDir != "" {
		if removeErr := winproc.RetrySharingViolation(func() error { return os.RemoveAll(run.mediaDir) }); removeErr != nil {
			err = errors.Join(err, removeErr)
		}
	}
	// A context-triggered Stop can detach a run before an explicit Stop
	// arrives. Join older overlapping shutdowns after releasing our own files.
	if previous != nil {
		<-previous.done
		err = errors.Join(previous.err, err)
	}
	r.mu.Lock()
	shutdown.err = err
	close(shutdown.done)
	if r.shutdown == shutdown {
		r.shutdown = nil
	}
	r.mu.Unlock()
	return err
}

// uploadTimeouts returns the configured upload deadlines, substituting the
// production defaults for zero values.
func (r *Receiver) uploadTimeouts() (idle, total time.Duration) {
	idle, total = r.uploadIdleTimeout, r.uploadTotalTimeout
	if idle <= 0 {
		idle = defaultUploadIdleTimeout
	}
	if total <= 0 {
		total = defaultUploadTotalTimeout
	}
	return idle, total
}

func receiverUDN() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("uuid:%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

// cleanupReceiverUploads removes run directories left by dead processes. The
// legacy format has no owner PID, so only sweep those directories once stale.
func cleanupReceiverUploads(root string, now time.Time) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), receiverMediaTempPrefix)
		if !ok || !entry.IsDir() {
			continue
		}
		if owner, unique, hasOwner := strings.Cut(suffix, "-"); hasOwner {
			pid, pidErr := strconv.ParseInt(owner, 10, 32)
			_, suffixErr := strconv.ParseUint(unique, 10, 64)
			if pidErr != nil || suffixErr != nil || pid <= 0 || winproc.ProcessIsAlive(int(pid)) {
				continue
			}
		} else {
			if _, err := strconv.ParseUint(suffix, 10, 64); err != nil {
				continue
			}
			info, err := entry.Info()
			if err != nil || now.Sub(info.ModTime()) < legacyUploadMaxAge {
				continue
			}
		}
		_ = winproc.RetrySharingViolation(func() error { return os.RemoveAll(filepath.Join(root, entry.Name())) })
	}
}

func listenSSDP(addr string, interfaces []ssdpInterface) ([]ssdpListener, error) {
	if addr == "" {
		addr = ssdpGroup
	}
	bind, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return nil, fmt.Errorf("SSDP 监听地址无效: %w", err)
	}
	if bind.IP.IsMulticast() {
		var listeners []ssdpListener
		for _, iface := range interfaces {
			conn, listenErr := net.ListenMulticastUDP("udp4", &iface.device, bind)
			if listenErr != nil {
				err = listenErr
				continue
			}
			key := ssdpInterfaceKey{index: iface.device.Index, name: iface.device.Name, ip: iface.ip}
			listeners = append(listeners, ssdpListener{conn: conn, ip: net.IP(iface.ip[:]), key: key})
		}
		if len(listeners) > 0 {
			return listeners, nil
		}
		if err == nil {
			var conn *net.UDPConn
			conn, err = net.ListenMulticastUDP("udp4", nil, bind)
			if err == nil {
				return []ssdpListener{{conn: conn}}, nil
			}
		}
	} else {
		var conn *net.UDPConn
		conn, err = net.ListenUDP("udp4", bind)
		if err == nil {
			return []ssdpListener{{conn: conn}}, nil
		}
	}
	if isAddressInUse(err) && bind.Port == 1900 {
		return nil, fmt.Errorf("%w: %w", ErrSSDPPortInUse, err)
	}
	return nil, fmt.Errorf("启动 SSDP 监听失败: %w", err)
}

// RefreshInterfaces asks a running multicast SSDP watcher to re-check the
// host's interfaces immediately, e.g. after a Wi-Fi or Ethernet change reported
// by the OS. It never blocks: the scan runs on the watcher goroutine, and a
// receiver without an SSDP watcher ignores the request.
func (r *Receiver) RefreshInterfaces() {
	r.mu.Lock()
	run := r.run
	r.mu.Unlock()
	if run == nil {
		return
	}
	select {
	case run.ssdpRefresh <- struct{}{}:
	default:
	}
}

func (run *receiverRun) watchSSDPInterfaces(addr string) {
	run.watchSSDPInterfacesWith(addr, ssdpInterfaces, listenSSDP)
}

// watchSSDPInterfacesWith is watchSSDPInterfaces with injectable discovery so
// tests can drive interface changes without multicast sockets.
func (run *receiverRun) watchSSDPInterfacesWith(addr string, interfaces func() []ssdpInterface, listen func(string, []ssdpInterface) ([]ssdpListener, error)) {
	ticker := time.NewTicker(ssdpRejoinInterval)
	defer ticker.Stop()
	refresh := func() {
		if run.refreshSSDP(addr, interfaces(), listen) {
			select {
			case run.ssdpChanged <- struct{}{}:
			default:
			}
		}
	}
	for {
		select {
		case <-run.ctx.Done():
			return
		case <-run.ssdpRefresh:
			refresh()
		case <-ticker.C:
			refresh()
		}
	}
}

// refreshSSDP keeps unchanged memberships live and retries unavailable
// interfaces on the next pass. No-interface hosts retain the default bind.
func (run *receiverRun) refreshSSDP(addr string, interfaces []ssdpInterface, listen func(string, []ssdpInterface) ([]ssdpListener, error)) bool {
	run.ssdpMu.Lock()
	defer run.ssdpMu.Unlock()
	if run.stopped() {
		return false
	}
	run.ssdp = slices.DeleteFunc(run.ssdp, func(socket ssdpListener) bool {
		if len(interfaces) == 0 && socket.key == (ssdpInterfaceKey{}) || slices.ContainsFunc(interfaces, socket.key.matches) {
			return false
		}
		_ = socket.conn.Close()
		return true
	})
	add := func(on []ssdpInterface) bool {
		listeners, _ := listen(addr, on)
		for _, socket := range listeners {
			run.ssdp = append(run.ssdp, socket)
			run.workers.Go(func() { run.serveSSDP(socket) })
		}
		return len(listeners) != 0
	}
	if len(interfaces) == 0 {
		return len(run.ssdp) == 0 && add(nil)
	}
	changed := false
	for _, iface := range interfaces {
		exists := slices.ContainsFunc(run.ssdp, func(socket ssdpListener) bool { return socket.key.matches(iface) })
		if !exists && add([]ssdpInterface{iface}) {
			changed = true
		}
	}
	return changed
}

func isAddressInUse(err error) bool {
	const wsaAddressInUse = syscall.Errno(10048)
	return errors.Is(err, syscall.EADDRINUSE) || (runtime.GOOS == "windows" && errors.Is(err, wsaAddressInUse))
}

func (run *receiverRun) addressFor(ip net.IP, peer *net.UDPAddr) string {
	addr := *run.httpAddr
	if !addr.IP.IsUnspecified() {
		return addr.String()
	}
	if peer != nil {
		if conn, err := net.DialUDP("udp4", nil, peer); err == nil {
			ip = conn.LocalAddr().(*net.UDPAddr).IP
			_ = conn.Close()
		}
	}
	if ip == nil {
		ip = net.IPv4(127, 0, 0, 1)
	}
	addr.IP = ip
	return addr.String()
}

func firstSSDPInterfaceIP(interfaces []ssdpInterface) net.IP {
	if len(interfaces) == 0 {
		return nil
	}
	return net.IP(interfaces[0].ip[:])
}

func (run *receiverRun) uploadAddress(r *http.Request) string {
	// The accepted socket identifies the address the sender already reached.
	// Never derive it from Host or forwarding headers supplied by the sender.
	if addr, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok && !addr.IP.IsUnspecified() {
		return addr.String()
	}
	return run.addressFor(firstSSDPInterfaceIP(ssdpInterfaces()), nil)
}

// localMediaAddress returns the local TCP host:port that connects back to this
// receiver's own HTTP listener. Wildcard binds (0.0.0.0 / ::) map to loopback
// on the same port so local playback works even when the sender uploaded over
// an IPv4 link-local interface; interface-specific binds keep their exact bound
// address because loopback would not reach this listener.
func (run *receiverRun) localMediaAddress() string {
	if run == nil || run.httpAddr == nil {
		return ""
	}
	addr := *run.httpAddr
	if addr.IP == nil || addr.IP.IsUnspecified() {
		if run.localLoopbackIP != nil {
			addr.IP = run.localLoopbackIP
		} else if addr.IP != nil && addr.IP.To4() == nil {
			addr.IP = net.IPv6loopback
		} else {
			addr.IP = net.IPv4(127, 0, 0, 1)
		}
		addr.Zone = ""
	}
	if addr.Zone != "" {
		return net.JoinHostPort(addr.IP.String()+"%25"+addr.Zone, strconv.Itoa(addr.Port))
	}
	return addr.String()
}

func (run *receiverRun) localMediaURL(token string) string {
	if token == "" {
		return ""
	}
	addr := run.localMediaAddress()
	if addr == "" {
		return ""
	}
	return "http://" + addr + mediaServePrefix + token
}

// OwnsUploadedMediaURL reports whether rawURL is the exact local playback URL
// for the media file currently hosted by this running receiver.
func (r *Receiver) OwnsUploadedMediaURL(rawURL string) bool {
	if r == nil || rawURL == "" {
		return false
	}
	r.mu.Lock()
	run := r.run
	r.mu.Unlock()
	if run == nil {
		return false
	}
	run.pushedMu.RLock()
	pushed := run.pushed
	stopped := run.stopped()
	run.pushedMu.RUnlock()
	if stopped || pushed == nil {
		return false
	}
	want := run.localMediaURL(pushed.token)
	return want != "" && rawURL == want
}

// pushedMedia is a local file a sender streamed to the receiver, served back
// on /media/<token>.
type pushedMedia struct {
	token string
	path  string
	ext   string
	title string
	size  int64
}

// mediaUploadResponse is the JSON body returned by a successful upload.
type mediaUploadResponse struct {
	URL   string `json:"url"`
	Title string `json:"title"`
	Bytes int64  `json:"bytes"`
}

// handleMediaUpload accepts a sender's local file, stores it privately and
// reports the LAN URL the receiver serves it on. The media callback then
// starts playback of that URL.
func (run *receiverRun) handleMediaUpload(w http.ResponseWriter, r *http.Request) {
	// The upload endpoint is for native senders. Refuse browser Origin and
	// Fetch Metadata headers by presence, before reserving an upload slot.
	if browserHeadersPresent(r) {
		w.Header().Set("Connection", "close")
		http.Error(w, "跨站上传已被拒绝", http.StatusForbidden)
		return
	}
	release, ok := run.acquireUploadSlot()
	if !ok {
		w.Header().Set("Connection", "close")
		http.Error(w, "上传并发数已达上限", http.StatusTooManyRequests)
		return
	}
	defer release()

	query := r.URL.Query()
	ext, ok := normalizeMediaUploadExt(query.Get("ext"))
	if !ok {
		http.Error(w, "不支持的媒体扩展名", http.StatusBadRequest)
		return
	}
	title := sanitizeMediaUploadTitle(query.Get("title"))
	limit := run.maxUploadBytes
	if limit <= 0 {
		limit = defaultMaxUploadBytes
	}
	if r.ContentLength > limit {
		http.Error(w, "媒体文件超过上传大小限制", http.StatusRequestEntityTooLarge)
		return
	}
	// Uploads and downloads can outlast the SOAP-oriented server timeouts. The
	// body limit still bounds them, the write deadline is cleared for the
	// response, and every body read gets a rolling idle deadline plus the hard
	// total deadline so a stalled or trickling sender cannot pin the handler.
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Time{})
	if run.mediaDir == "" {
		http.Error(w, "DLNA 媒体目录不可用", http.StatusInternalServerError)
		return
	}
	run.retryPendingRemovals()

	file, err := os.CreateTemp(run.mediaDir, "upload-*"+ext)
	if err != nil {
		http.Error(w, "创建上传文件失败", http.StatusInternalServerError)
		return
	}
	tempPath := file.Name()
	idle, total := run.uploadTimeouts()
	reader := &uploadDeadlineReader{
		body:       http.MaxBytesReader(w, r.Body, limit),
		controller: controller,
		idle:       idle,
		hard:       time.Now().Add(total),
	}
	buffer := mediaCopyBuffers.Get().(*[32 << 10]byte)
	// The deadline reader requires a buffered copy. Hide File.ReadFrom,
	// which would otherwise allocate its own buffer for this reader.
	written, copyErr := io.CopyBuffer(struct{ io.Writer }{file}, reader, buffer[:])
	mediaCopyBuffers.Put(buffer)
	if closeErr := file.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		run.removeOrDefer(tempPath)
		var maxBytesErr *http.MaxBytesError
		if errors.As(copyErr, &maxBytesErr) {
			http.Error(w, "媒体文件超过上传大小限制", http.StatusRequestEntityTooLarge)
			return
		}
		if isUploadTimeout(copyErr) {
			http.Error(w, "上传超时", http.StatusRequestTimeout)
			return
		}
		http.Error(w, "读取上传内容失败", http.StatusBadRequest)
		return
	}
	if written == 0 {
		run.removeOrDefer(tempPath)
		http.Error(w, "上传内容为空", http.StatusBadRequest)
		return
	}
	token, err := mediaUploadToken()
	if err != nil {
		run.removeOrDefer(tempPath)
		http.Error(w, "生成媒体地址失败", http.StatusInternalServerError)
		return
	}
	path := filepath.Join(run.mediaDir, token+ext)
	if err := os.Rename(tempPath, path); err != nil {
		run.removeOrDefer(tempPath)
		http.Error(w, "保存上传文件失败", http.StatusInternalServerError)
		return
	}

	pushed := &pushedMedia{token: token, path: path, ext: ext, title: title, size: written}
	mediaURL := "http://" + run.uploadAddress(r) + mediaServePrefix + token
	localURL := run.localMediaURL(token)
	// Installing the file and notifying the app are one serialized step: until
	// this upload's callback has run, no later upload can replace and unlink
	// the file the callback is about to announce.
	if !run.publishPushedMedia(pushed, mediaURL, localURL) {
		run.removeOrDefer(path)
		http.Error(w, "接收服务已停止", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(mediaUploadResponse{URL: mediaURL, Title: title, Bytes: written})
}

// publishPushedMedia installs pushed as the run's current media and notifies
// the app while holding publishMu, so uploads publish in replacement order and
// an older upload can never announce a URL a newer upload already unlinked.
// It reports false when the run stopped before publication.
func (run *receiverRun) publishPushedMedia(pushed *pushedMedia, mediaURL, localURL string) bool {
	run.publishMu.Lock()
	defer run.publishMu.Unlock()
	run.pushedMu.Lock()
	if run.stopped() {
		run.pushedMu.Unlock()
		return false
	}
	previous := run.pushed
	run.pushed = pushed
	run.pushedMu.Unlock()
	// One pushed file at a time: the replaced file and its URL are gone.
	// Retry any earlier deferred removals first, then remove (or defer) previous.
	run.retryPendingRemovals()
	if previous != nil {
		run.removeOrDefer(previous.path)
	}
	run.notifyPushedMedia(pushed, mediaURL, localURL)
	return true
}

func (run *receiverRun) doRemove(path string) error {
	if run.removeFile != nil {
		return run.removeFile(path)
	}
	return os.Remove(path)
}

// removeOrDefer deletes path immediately when possible; if removal fails for
// any reason other than already-nonexistent (for example a Windows sharing
// violation), path is recorded in pendingRemovals for retry once active readers
// close, on subsequent uploads, or on Stop.
func (run *receiverRun) removeOrDefer(path string) {
	if path == "" {
		return
	}
	err := run.doRemove(path)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return
	}
	run.pendingRemoveMu.Lock()
	defer run.pendingRemoveMu.Unlock()
	for _, existing := range run.pendingRemovals {
		if existing == path {
			return
		}
	}
	run.pendingRemovals = append(run.pendingRemovals, path)
}

// retryPendingRemovals retries deleting every queued path outside the mutex so
// filesystem operations never block concurrent handlers.
func (run *receiverRun) retryPendingRemovals() {
	run.pendingRemoveMu.Lock()
	if len(run.pendingRemovals) == 0 {
		run.pendingRemoveMu.Unlock()
		return
	}
	pending := run.pendingRemovals
	run.pendingRemovals = nil
	run.pendingRemoveMu.Unlock()

	var stillPending []string
	for _, path := range pending {
		if err := run.doRemove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			stillPending = append(stillPending, path)
		}
	}
	if len(stillPending) == 0 {
		return
	}
	run.pendingRemoveMu.Lock()
	defer run.pendingRemoveMu.Unlock()
	for _, path := range stillPending {
		dup := false
		for _, existing := range run.pendingRemovals {
			if existing == path {
				dup = true
				break
			}
		}
		if !dup {
			run.pendingRemovals = append(run.pendingRemovals, path)
		}
	}
}

// acquireUploadSlot reserves one of the run's upload slots. It reports false
// when the concurrency cap is already reached; release must run when the
// handler returns.
func (run *receiverRun) acquireUploadSlot() (release func(), ok bool) {
	if run.uploadSem == nil {
		return func() {}, true
	}
	select {
	case run.uploadSem <- struct{}{}:
		return func() { <-run.uploadSem }, true
	default:
		return nil, false
	}
}

// uploadTimeouts returns the run's upload deadlines, substituting the
// production defaults for zero values.
func (run *receiverRun) uploadTimeouts() (idle, total time.Duration) {
	idle, total = run.uploadIdleTimeout, run.uploadTotalTimeout
	if idle <= 0 {
		idle = defaultUploadIdleTimeout
	}
	if total <= 0 {
		total = defaultUploadTotalTimeout
	}
	return idle, total
}

// stopped reports whether the run has been torn down.
func (run *receiverRun) stopped() bool {
	return run.ctx != nil && run.ctx.Err() != nil
}

// uploadDeadlineReader refreshes the connection read deadline before every
// body read so a stalled sender is dropped after the idle window, while the
// hard deadline ends uploads that trickle bytes just fast enough.
type uploadDeadlineReader struct {
	body       io.Reader
	controller *http.ResponseController
	idle       time.Duration
	hard       time.Time
}

var mediaCopyBuffers = sync.Pool{New: func() any { return new([32 << 10]byte) }}

func (r *uploadDeadlineReader) Read(p []byte) (int, error) {
	deadline := time.Now().Add(r.idle)
	if r.hard.Before(deadline) {
		deadline = r.hard
	}
	_ = r.controller.SetReadDeadline(deadline)
	return r.body.Read(p)
}

// isUploadTimeout reports whether an upload read failed because its deadline
// expired, either the rolling idle one or the hard total one.
func isUploadTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// handleMediaServe serves the current pushed file. ServeContent implements
// Range requests so players can seek within the uploaded file.
func (run *receiverRun) handleMediaServe(w http.ResponseWriter, r *http.Request) {
	if !allowHTTPMethod(w, r, http.MethodGet) {
		return
	}
	release, ok := run.acquireDownloadSlot()
	if !ok {
		w.Header().Set("Connection", "close")
		http.Error(w, "下载并发数已达上限", http.StatusServiceUnavailable)
		return
	}
	defer release()
	token := strings.TrimPrefix(r.URL.Path, mediaServePrefix)
	if token == "" || strings.ContainsAny(token, `/\`) {
		http.NotFound(w, r)
		return
	}
	run.pushedMu.RLock()
	pushed := run.pushed
	run.pushedMu.RUnlock()
	if pushed == nil || subtle.ConstantTimeCompare([]byte(pushed.token), []byte(token)) != 1 {
		http.NotFound(w, r)
		return
	}
	file, err := openMediaReadShareDelete(pushed.path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() {
		_ = file.Close()
		run.retryPendingRemovals()
	}()
	info, err := file.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// Downloads can outlast the SOAP-oriented server timeouts, so the handler
	// drives its own write deadline: it is refreshed before every write and a
	// stalled peer is dropped after the idle window (or the hard cap) instead
	// of pinning this handler and the file descriptor forever.
	idle := run.downloadIdle()
	hard := time.Now().Add(maxDownloadDuration)
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(clampDeadline(time.Now().Add(idle), hard))
	writer := &downloadDeadlineWriter{
		ResponseWriter: w,
		controller:     controller,
		idle:           idle,
		hard:           hard,
	}
	w.Header().Set("Content-Type", mediaContentType(pushed.ext))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(writer, r, pushed.title+pushed.ext, info.ModTime(), file)
}

// acquireDownloadSlot reserves one of the run's download slots. It reports
// false when the concurrency cap is already reached; release must run when the
// handler returns.
func (run *receiverRun) acquireDownloadSlot() (release func(), ok bool) {
	if run.downloadSem == nil {
		return func() {}, true
	}
	select {
	case run.downloadSem <- struct{}{}:
		return func() { <-run.downloadSem }, true
	default:
		return nil, false
	}
}

// downloadIdle returns the run's download write idle window.
func (run *receiverRun) downloadIdle() time.Duration {
	if run.downloadIdleTimeout > 0 {
		return run.downloadIdleTimeout
	}
	return defaultDownloadIdleTimeout
}

// clampDeadline caps an idle write deadline by the hard download limit.
func clampDeadline(deadline, hard time.Time) time.Time {
	if hard.Before(deadline) {
		return hard
	}
	return deadline
}

// downloadDeadlineWriter refreshes the connection's write deadline before
// every write so a stalled download aborts cleanly and releases its file.
type downloadDeadlineWriter struct {
	http.ResponseWriter
	controller *http.ResponseController
	idle       time.Duration
	hard       time.Time
}

func (w *downloadDeadlineWriter) Write(p []byte) (int, error) {
	deadline := time.Now().Add(w.idle)
	if w.hard.Before(deadline) {
		deadline = w.hard
	}
	_ = w.controller.SetWriteDeadline(deadline)
	return w.ResponseWriter.Write(p)
}

func (w *downloadDeadlineWriter) ReadFrom(r io.Reader) (int64, error) {
	buffer := mediaCopyBuffers.Get().(*[32 << 10]byte)
	defer mediaCopyBuffers.Put(buffer)
	// Keep each write on the deadline-refreshing path and hide ReadFrom
	// from io.CopyBuffer to avoid recursing.
	return io.CopyBuffer(struct{ io.Writer }{w}, r, buffer[:])
}

func (w *downloadDeadlineWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// clearPushedMedia forgets and deletes the current pushed file.
func (run *receiverRun) clearPushedMedia() {
	run.pushedMu.Lock()
	pushed := run.pushed
	run.pushed = nil
	run.pushedMu.Unlock()
	if pushed != nil {
		run.removeOrDefer(pushed.path)
	}
	run.retryPendingRemovals()
}

// notifyPushedMedia publishes the pushed file as the receiver's current media
// and tells the app to start playing it. The SOAP command lock keeps the
// callback ordered with SOAP-driven events, and the current-entry check keeps
// a superseded upload from ever being announced.
func (run *receiverRun) notifyPushedMedia(pushed *pushedMedia, mediaURL, localURL string) {
	run.lockCommands()
	defer run.unlockCommands()
	// Re-check under pushedMu (the same lock that guards the pushed file) and
	// then after acquiring the command lock, so a Stop that raced the upload
	// never fires onReceive for a torn-down run, and an upload replaced in the
	// meantime is not announced with a URL that no longer resolves.
	run.pushedMu.RLock()
	current := run.pushed == pushed
	stopped := run.stopped()
	run.pushedMu.RUnlock()
	if stopped || !current {
		return
	}
	run.advanceMediaGen()
	run.advanceTransportCmdSeq()
	run.media = ReceivedMedia{
		Title:             pushed.title,
		URL:               mediaURL,
		LocalURL:          localURL,
		Volume:            run.media.Volume,
		Muted:             run.media.Muted,
		HasRenderingState: run.media.HasRenderingState,
	}
	run.duration = 0
	run.transport = "PLAYING"
	event := run.media
	event.Action = "Play"
	event.MediaGen = run.mediaGen
	event.CommandSeq = run.transportCmdSeq
	if run.onReceive != nil {
		run.onReceive(event)
	}
}

func mediaUploadToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// normalizeMediaUploadExt validates the requested extension, defaulting to
// .mp4 when the sender names none.
func normalizeMediaUploadExt(raw string) (string, bool) {
	ext := strings.ToLower(strings.TrimSpace(raw))
	if ext == "" {
		return ".mp4", true
	}
	if !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	if _, ok := mediaUploadExtensions[ext]; !ok {
		return "", false
	}
	return ext, true
}

// sanitizeMediaUploadTitle applies the metadata control filter and caps the
// displayed title, falling back to a generic name when nothing usable remains.
func sanitizeMediaUploadTitle(raw string) string {
	var title strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(raw) {
		if isMetadataControlRune(r) {
			continue
		}
		title.WriteRune(r)
		count++
		if count >= maxUploadTitleRunes {
			break
		}
	}
	if cleaned := strings.TrimSpace(title.String()); cleaned != "" {
		return cleaned
	}
	return defaultUploadTitle
}

func mediaContentType(ext string) string {
	if contentType := mime.TypeByExtension(ext); contentType != "" {
		return contentType
	}
	switch ext {
	case ".mkv":
		return "video/x-matroska"
	case ".m4v":
		return "video/x-m4v"
	case ".flv":
		return "video/x-flv"
	case ".ts":
		return "video/mp2t"
	case ".aac":
		return "audio/aac"
	}
	return "application/octet-stream"
}

func (run *receiverRun) serveSSDP(socket ssdpListener) {
	packet := make([]byte, 65535)
	for {
		n, peer, err := socket.conn.ReadFromUDP(packet)
		if err != nil {
			return
		}
		line, headers, err := readSSDPPacket(packet[:n])
		if err != nil {
			continue
		}
		// Header parsing preserves trailing OWS (valid HTTP per RFC 9110 §5.5),
		// so compare the start-line tokens and header values after trimming.
		// Splitting accepts only ASCII SP/HTAB, and HTTP methods and versions
		// are case-sensitive (RFC 9112 §3), so a line separated by Unicode
		// whitespace or a lowercased method/version is not an M-SEARCH.
		fields := splitHTTPStartLine(line)
		if len(fields) != 3 || fields[0] != "M-SEARCH" || fields[1] != "*" || fields[2] != "HTTP/1.1" {
			continue
		}
		if !strings.EqualFold(trimHTTPOWS(headers.Get("MAN")), `"ssdp:discover"`) {
			continue
		}
		target := trimHTTPOWS(headers.Get("ST"))
		targets := run.ssdpNotifyTargets()
		address := run.addressFor(socket.ip, peer)
		for _, supported := range targets {
			if target != supported && target != "ssdp:all" {
				continue
			}
			usn := run.udn
			if supported != run.udn {
				usn += "::" + supported
			}
			response := fmt.Sprintf("HTTP/1.1 200 OK\r\nCACHE-CONTROL: max-age=%d\r\nDATE: %s\r\nEXT:\r\nLOCATION: http://%s%s\r\nSERVER: %s\r\nST: %s\r\nUSN: %s\r\n\r\n",
				int64(defaultSSDPMaxAge/time.Second), time.Now().UTC().Format(http.TimeFormat), address, descriptionPath, receiverSSDPServer, supported, usn)
			_, _ = socket.conn.WriteToUDP([]byte(response), peer)
		}
	}
}

// ssdpNotifyTargets lists the notification types the receiver advertises: the
// root device, its UDN, the MediaRenderer device, and the three services.
func (run *receiverRun) ssdpNotifyTargets() []string {
	return []string{"upnp:rootdevice", run.udn, mediaRendererType, avTransportType, renderingControlType, connectionManagerType}
}

// receiverNotifyAddr selects the multicast destination for NOTIFY
// announcements. Announcements must target the group M-SEARCH listeners are
// bound to: an empty or unicast SSDPAddr keeps the standard group (tests may
// still override the sender), while a configured multicast address is used
// exactly as resolved.
func receiverNotifyAddr(configured string) string {
	if configured = strings.TrimSpace(configured); configured != "" {
		if parsed, err := net.ResolveUDPAddr("udp4", configured); err == nil && parsed.IP.IsMulticast() {
			return parsed.String()
		}
	}
	return ssdpGroup
}

// notifyPackets formats one NOTIFY announcement per advertised target.
func (run *receiverRun) notifyPackets(ip net.IP, byebye bool) [][]byte {
	kind := SSDPAlive
	if byebye {
		kind = SSDPByebye
	}
	location := "http://" + run.addressFor(ip, nil) + descriptionPath
	targets := run.ssdpNotifyTargets()
	packets := make([][]byte, 0, len(targets))
	for _, target := range targets {
		usn := run.udn
		if target != run.udn {
			usn += "::" + target
		}
		packets = append(packets, buildSSDPNotifyPacket(run.notifyAddr, kind, target, usn, location, receiverSSDPServer, defaultSSDPMaxAge))
	}
	return packets
}

// ssdpNotifyLoop owns the ordered alive and byebye announcements for one run.
func (run *receiverRun) ssdpNotifyLoop(previous <-chan struct{}) {
	defer close(run.notifyDone)
	if previous != nil {
		<-previous
	}
	if run.stopped() {
		return
	}
	defer func() { _ = run.sendSSDPNotify(true) }()
	_ = run.sendSSDPNotify(false)
	ticker := time.NewTicker(run.notifyInterval)
	defer ticker.Stop()
	for {
		select {
		case <-run.ctx.Done():
			return
		case <-ticker.C:
			_ = run.sendSSDPNotify(false)
		case <-run.ssdpChanged:
			_ = run.sendSSDPNotify(false)
		}
	}
}

// ssdpAddrIsMulticast reports whether addr is an SSDP multicast bind address.
// An empty address selects the standard multicast group.
func ssdpAddrIsMulticast(addr string) bool {
	if strings.TrimSpace(addr) == "" {
		return true
	}
	parsed, err := net.ResolveUDPAddr("udp4", addr)
	return err == nil && parsed.IP.IsMulticast()
}

// sendSSDPNotify discovers current interfaces for each burst. The location in
// each packet must match the source address of that interface's multicast.
func (run *receiverRun) sendSSDPNotify(byebye bool) error {
	interfaces := ssdpInterfaces()
	if run.notifySender != nil {
		return run.notifySender(run.notifyPackets(firstSSDPInterfaceIP(interfaces), byebye), byebye)
	}
	if len(interfaces) == 0 {
		return nil
	}
	target, err := net.ResolveUDPAddr("udp4", run.notifyAddr)
	if err != nil {
		return err
	}
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	var lastErr error
	for _, iface := range interfaces {
		ip := net.IP(iface.ip[:])
		if !run.httpAddr.IP.IsUnspecified() && !run.httpAddr.IP.Equal(ip) {
			continue
		}
		if err := configureMulticast(conn, iface.ip); err != nil {
			lastErr = err
			continue
		}
		for _, packet := range run.notifyPackets(ip, byebye) {
			if _, err := conn.WriteToUDP(packet, target); err != nil {
				lastErr = err
			}
		}
	}
	return lastErr
}

func (run *receiverRun) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !run.beginHandler() {
		http.Error(w, "接收服务正在停止", http.StatusServiceUnavailable)
		return
	}
	defer run.endHandler()
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// A DNS-rebinding page reaches this socket under its own attacker hostname
	// but resolves it to the receiver's LAN IP, so Origin cannot be trusted to
	// name the victim: the Host header itself must name the address the request
	// actually arrived on. Every endpoint, including the description and SCPD
	// documents a rebinding page reads to learn the control URLs and the
	// /media/<token> download, is gated before dispatch.
	if !run.requestHostAllowed(w, r) {
		return
	}
	switch {
	case r.URL.Path == mediaUploadPath:
		if allowHTTPMethod(w, r, http.MethodPost) {
			run.handleMediaUpload(w, r)
		}
		return
	case strings.HasPrefix(r.URL.Path, mediaServePrefix):
		run.handleMediaServe(w, r)
		return
	}
	if r.URL.Path == descriptionPath {
		if !allowHTTPMethod(w, r, http.MethodGet) {
			return
		}
		writeXML(w, http.StatusOK, run.description())
		return
	}
	for _, service := range rendererServices {
		switch r.URL.Path {
		case service.path + "/scpd.xml":
			if allowHTTPMethod(w, r, http.MethodGet) {
				writeXML(w, http.StatusOK, service.description())
			}
			return
		case service.path + "/control":
			if allowHTTPMethod(w, r, http.MethodPost) {
				run.handleSOAP(w, r, service)
			}
			return
		}
	}
	http.NotFound(w, r)
}

// maxReceiverHostLen bounds the Host value parsed for a request. It is far
// longer than any legitimate receiver address and stops a huge header from
// reaching the parsing helpers.
const maxReceiverHostLen = 255

// requestHostAllowed enforces the DNS-rebinding defense for every receiver
// endpoint. A native UPnP/DLNA control point always addresses the receiver by
// the literal LAN address (or localhost) it was advertised on, while a rebound
// page keeps its attacker hostname in Host and so identifies itself here.
//
// The accepted forms are, after stripping an optional port:
//   - the literal IP of the socket the request arrived on (from
//     http.LocalAddrContextKey), compared after unmapping IPv4-in-IPv6 and
//     dropping IPv6 zones;
//   - "localhost", but only when both that socket address and the peer are
//     loopback, so a remote peer can never reach the receiver under a name
//     browsers treat as local.
//
// The Host port defaults to 80 per UPnP Device Architecture. The connection
// supplies a concrete local IP even when the TCP listener binds a wildcard.
func (run *receiverRun) requestHostAllowed(w http.ResponseWriter, r *http.Request) bool {
	ctx := r.Context()
	local, _ := ctx.Value(http.LocalAddrContextKey).(*net.TCPAddr)
	// net/http always provides ServerContextKey on accepted connections.
	// Direct calls to this private handler can supply a literal without a socket.
	directCall := ctx.Value(http.ServerContextKey) == nil && ctx.Value(http.LocalAddrContextKey) == nil
	if hostMatchesReceiver(r.Host, local, r.RemoteAddr, directCall) {
		return true
	}
	w.Header().Set("Connection", "close")
	http.Error(w, "请求的 Host 不是本接收服务地址", http.StatusForbidden)
	return false
}

func hostMatchesReceiver(host string, local *net.TCPAddr, peerAddr string, directCall bool) bool {
	name, port, ok := splitReceiverHost(host)
	if !ok {
		return false
	}
	socketMatchesPort := local != nil && local.Port == port
	if strings.ToLower(name) == "localhost" {
		return socketMatchesPort && local.IP.IsLoopback() && remoteAddrIsLoopback(peerAddr)
	}
	ip, err := netip.ParseAddr(name)
	if err != nil || ip.Unmap().IsUnspecified() {
		return false
	}
	return directCall || (socketMatchesPort && sameReceiverIP(ip, local.IP))
}

// splitReceiverHost parses the host and port of an HTTP authority.
func splitReceiverHost(host string) (name string, port int, ok bool) {
	if host == "" || len(host) > maxReceiverHostLen || hasControlRune(host) {
		return "", 0, false
	}
	name, port = host, 80
	bracketed := strings.HasPrefix(host, "[")
	switch {
	case bracketed && strings.HasSuffix(host, "]"):
		name = host[1 : len(host)-1]
	case strings.Contains(host, ":"):
		var rawPort string
		var err error
		name, rawPort, err = net.SplitHostPort(host)
		if err != nil {
			return "", 0, false
		}
		number, err := strconv.ParseUint(rawPort, 10, 16)
		if err != nil || number == 0 {
			return "", 0, false
		}
		port = int(number)
	}
	if name == "" || bracketed != strings.Contains(name, ":") {
		return "", 0, false
	}
	if _, zone, scoped := strings.Cut(name, "%"); scoped {
		if zone == "" || strings.IndexFunc(zone, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' ||
				r >= '0' && r <= '9' || strings.ContainsRune("-._~", r))
		}) >= 0 {
			return "", 0, false
		}
	}
	return name, port, true
}

// sameReceiverIP reports whether a parsed Host address names the socket address
// ip, after unmapping IPv4-in-IPv6 forms and ignoring IPv6 zones.
func sameReceiverIP(host netip.Addr, ip net.IP) bool {
	local, isAddr := netip.AddrFromSlice(ip)
	if !isAddr {
		return false
	}
	return host.Unmap().WithZone("") == local.Unmap().WithZone("")
}

// beginHandler registers an active HTTP handler and reports false once Stop
// has frozen new registrations. The handlerMu and handlersClosed pair keeps
// WaitGroup Add calls strictly before the Wait in closeHandlers.
func (run *receiverRun) beginHandler() bool {
	run.handlerMu.Lock()
	defer run.handlerMu.Unlock()
	if run.handlersClosed {
		return false
	}
	run.httpWG.Add(1)
	return true
}

func (run *receiverRun) endHandler() {
	run.httpWG.Done()
}

// closeHandlers stops new handler registrations and waits for every handler
// that already started, so Stop can safely delete the media directory.
func (run *receiverRun) closeHandlers() {
	run.handlerMu.Lock()
	run.handlersClosed = true
	run.handlerMu.Unlock()
	run.httpWG.Wait()
}

func allowHTTPMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method || (method == http.MethodGet && r.Method == http.MethodHead) {
		return true
	}
	w.Header().Set("Allow", method)
	http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	return false
}

func (run *receiverRun) description() []byte {
	run.descriptionOnce.Do(func() {
		run.descriptionXML = run.buildDescription()
	})
	return run.descriptionXML
}

func (run *receiverRun) buildDescription() []byte {
	var services strings.Builder
	for _, service := range rendererServices {
		name := strings.TrimPrefix(service.path, "/")
		fmt.Fprintf(&services, `<service><serviceType>%s</serviceType><serviceId>urn:upnp-org:serviceId:%s</serviceId><SCPDURL>%s/scpd.xml</SCPDURL><controlURL>%s/control</controlURL><eventSubURL></eventSubURL></service>`,
			service.serviceType, name, service.path, service.path)
	}
	return []byte(xml.Header + `<root xmlns="` + upnpDeviceNamespace + `"><specVersion><major>1</major><minor>0</minor></specVersion><device>` +
		soapArgument("deviceType", mediaRendererType) + soapArgument("friendlyName", run.friendlyName) +
		"<manufacturer>binggantv</manufacturer><modelName>DLNA MediaRenderer</modelName>" +
		soapArgument("UDN", run.udn) + "<serviceList>" + services.String() + "</serviceList></device></root>")
}

func (run *receiverRun) handleSOAP(w http.ResponseWriter, r *http.Request, service rendererService) {
	if !soapRequestAllowed(w, r) {
		return
	}
	if r.ContentLength > maxXMLSize {
		w.Header().Set("Connection", "close")
		writeSOAPFaultStatus(w, http.StatusRequestEntityTooLarge, 402, "Request Entity Too Large")
		return
	}
	bodyReader := r.Body
	if bodyReader == nil {
		bodyReader = http.NoBody
	}
	bodyReader = http.MaxBytesReader(w, bodyReader, maxXMLSize)
	body, err := readXMLBody(bodyReader)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeSOAPFaultStatus(w, http.StatusRequestEntityTooLarge, 402, "Request Entity Too Large")
			return
		}
		writeSOAPFault(w, 402, "Invalid Args")
		return
	}
	message, err := decodeSOAP(body)
	if err != nil {
		var mandatory *soapMustUnderstandError
		if errors.As(err, &mandatory) {
			// SOAP 1.1 §4.2.3: a mandatory header entry this node does not
			// support is a MustUnderstand fault, not a generic invalid request.
			writeSOAPMustUnderstandFault(w, mandatory.Entry)
			return
		}
		writeSOAPFault(w, 402, "Invalid Args")
		return
	}
	action := message.XMLName.Local
	header := strings.Trim(strings.TrimSpace(r.Header.Get("SOAPAction")), `"`)
	if message.XMLName.Space != service.serviceType || (header != "" && header != service.serviceType+"#"+action) || !service.supports(action) {
		writeSOAPFault(w, 401, "Invalid Action")
		return
	}

	args, err := soapArgumentValues(message.Element)
	if err != nil {
		writeSOAPFault(w, 402, "Invalid Args")
		return
	}
	if service.requiresInstanceID(action) {
		// UPnP error 402 is Invalid Args: a missing, non-numeric, or
		// out-of-range InstanceID is not a valid ui4 argument. Only a valid ui4
		// that names a nonzero instance is the Invalid InstanceID fault 718.
		instance, exists := args["InstanceID"]
		if !exists {
			writeSOAPFault(w, 402, "Invalid Args")
			return
		}
		value, parseErr := strconv.ParseUint(strings.TrimSpace(instance), 10, 32)
		if parseErr != nil {
			writeSOAPFault(w, 402, "Invalid Args")
			return
		}
		if value != 0 {
			// AVTransport:1 defines 718 Invalid InstanceID while
			// RenderingControl:1 defines 702 Invalid InstanceID. Each service
			// must report its own table's code on a valid nonzero instance.
			writeSOAPFault(w, service.invalidInstanceIDFault(), "Invalid InstanceID")
			return
		}
	}

	if action == "SetAVTransportURI" && !localLoopbackSOAPCaller(r) {
		raw := strings.TrimSpace(args["CurrentURI"])
		if raw != "" && !remoteMediaURIAllowed(r.Context(), raw) {
			writeSOAPFault(w, 714, "Illegal MIME-type")
			return
		}
	}

	response, fault, aborted := run.executeSOAPAction(r.Context(), action, args)
	if aborted {
		return
	}
	if fault != nil {
		writeSOAPFault(w, fault.Code, fault.Description)
		return
	}
	writeXML(w, http.StatusOK, BuildSOAPEnvelope(service.serviceType, action+"Response", response))
}

// soapRequestAllowed checks the SOAP media type before rejecting browser
// requests by header presence, as the media upload endpoint does.
func soapRequestAllowed(w http.ResponseWriter, r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || len(r.Header.Values("Content-Type")) != 1 ||
		(mediaType != "text/xml" && mediaType != "application/xml" && mediaType != "application/soap+xml") {
		http.Error(w, "不支持的 SOAP Content-Type", http.StatusUnsupportedMediaType)
		return false
	}
	if browserHeadersPresent(r) {
		w.Header().Set("Connection", "close")
		http.Error(w, "跨站 SOAP 请求已被拒绝", http.StatusForbidden)
		return false
	}
	return true
}

// browserHeadersPresent reports whether the request carries any header only a
// browser adds: a CORS Origin or a Fetch Metadata Sec-Fetch-* header. Presence
// alone is enough, including an empty value, because no native DLNA sender sets
// either.
func browserHeadersPresent(r *http.Request) bool {
	for name := range r.Header {
		name = http.CanonicalHeaderKey(name)
		if name == "Origin" || strings.HasPrefix(name, "Sec-Fetch-") {
			return true
		}
	}
	return false
}

// localLoopbackSOAPCaller reports whether the request is a genuine local
// integration, which may cast loopback and link-local URIs the receiver would
// otherwise refuse from the LAN. The peer and Host must be loopback addresses,
// and browser origin and fetch metadata must be absent.
func localLoopbackSOAPCaller(r *http.Request) bool {
	return remoteAddrIsLoopback(r.RemoteAddr) &&
		!browserHeadersPresent(r) &&
		hostIsLoopback(r.Host)
}

// hostIsLoopback reports whether an HTTP Host header names a loopback address.
// A hostname other than localhost is never treated as loopback.
func hostIsLoopback(host string) bool {
	name, _, err := net.SplitHostPort(host)
	if err != nil {
		name = host
		if strings.HasPrefix(name, "[") && strings.HasSuffix(name, "]") {
			return net.ParseIP(name[1 : len(name)-1]).IsLoopback()
		}
	}
	if strings.EqualFold(strings.TrimSuffix(name, "."), "localhost") {
		return true
	}
	return net.ParseIP(name).IsLoopback()
}

func (run *receiverRun) lockCommands() {
	if run.cmdLock != nil {
		run.cmdLock <- struct{}{}
	}
	run.commands.Lock()
}

func (run *receiverRun) lockCommandsContext(ctx context.Context) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if run.cmdLock != nil {
		if ctx == nil {
			run.cmdLock <- struct{}{}
		} else {
			select {
			case <-ctx.Done():
				return false
			case run.cmdLock <- struct{}{}:
			}
			if ctx.Err() != nil {
				<-run.cmdLock
				return false
			}
		}
	}
	run.commands.Lock()
	if ctx != nil && ctx.Err() != nil {
		run.unlockCommands()
		return false
	}
	return true
}

func (run *receiverRun) unlockCommands() {
	run.commands.Unlock()
	if run.cmdLock != nil {
		<-run.cmdLock
	}
}

func (run *receiverRun) executeSOAPAction(ctx context.Context, action string, args map[string]string) (response string, fault *SOAPFault, aborted bool) {
	if !run.lockCommandsContext(ctx) {
		return "", nil, true
	}
	defer run.unlockCommands()

	if action == "GetPositionInfo" {
		return run.positionInfoLocked(), nil, false
	}

	if action == "Stop" && run.mediaDurationProvider != nil && run.media.URL != "" && run.transport != "NO_MEDIA_PRESENT" {
		if dur := run.mediaDurationProvider(run.mediaGen); dur > 0 {
			run.duration = dur
		}
	}

	response, changed, fault := run.applyAction(action, args)
	if fault != nil {
		return "", fault, false
	}
	if changed && run.onReceive != nil {
		event := run.media
		event.Action = action
		event.MediaGen = run.mediaGen
		event.CommandSeq = run.transportCmdSeq
		run.onReceive(event)
	}
	return response, nil, false
}

// advanceMediaGen runs under the command lock. A standalone run has its own
// sequence. Runs started by a Receiver share a sequence across restarts.
func (run *receiverRun) advanceMediaGen() {
	if run.mediaSequence == nil {
		run.mediaSequence = new(atomic.Uint64)
	}
	run.mediaGen = run.mediaSequence.Add(1)
}

// advanceTransportCmdSeq runs under the command lock on every transport-state-
// changing action (SetAVTransportURI, Play, Pause, Stop, and pushed uploads)
// so delayed app writebacks can never clobber a newer command for the same
// media generation.
func (run *receiverRun) advanceTransportCmdSeq() {
	if run.transportCmdSequence == nil {
		run.transportCmdSequence = new(atomic.Uint64)
	}
	run.transportCmdSeq = run.transportCmdSequence.Add(1)
}

func (run *receiverRun) applyAction(action string, args map[string]string) (response string, changed bool, fault *SOAPFault) {
	switch action {
	case "SetAVTransportURI":
		raw, exists := args["CurrentURI"]
		if !exists {
			return "", false, &SOAPFault{Code: 402, Description: "Invalid Args"}
		}
		if len(raw) > maxURILength || hasControlRune(raw) {
			return "", false, &SOAPFault{Code: 714, Description: "Illegal MIME-type"}
		}
		uri := strings.TrimSpace(raw)
		if uri != "" && !canReceiveURI(uri) {
			return "", false, &SOAPFault{Code: 714, Description: "Illegal MIME-type"}
		}
		// Validate the sender's DIDL-Lite before extracting its title for local
		// UI display via OnReceive. The strict framing checks reject the whole
		// document so malformed DIDL cannot smuggle a title into the app.
		// Unauthenticated SOAP replies never echo URIs, titles, or DIDL-Lite.
		metadata := sanitizeCurrentURIMetaData(args["CurrentURIMetaData"])
		run.advanceMediaGen()
		run.advanceTransportCmdSeq()
		run.media.URL = uri
		run.media.LocalURL = ""
		run.media.Title = metadataTitle(metadata)
		run.media.Position = 0
		run.duration = 0
		run.transport = "STOPPED"
		if uri == "" {
			run.transport = "NO_MEDIA_PRESENT"
		}
	case "Play":
		if run.media.URL == "" {
			return "", false, &SOAPFault{Code: 701, Description: "Transition not available"}
		}
		if speed := strings.TrimSpace(args["Speed"]); speed != "" && speed != "1" {
			return "", false, &SOAPFault{Code: 717, Description: "Play speed not supported"}
		}
		run.advanceTransportCmdSeq()
		run.transport = "PLAYING"
	case "Pause":
		if run.media.URL == "" || run.transport == "STOPPED" || run.transport == "NO_MEDIA_PRESENT" {
			return "", false, &SOAPFault{Code: 701, Description: "Transition not available"}
		}
		run.advanceTransportCmdSeq()
		run.transport = "PAUSED_PLAYBACK"
	case "Stop":
		run.advanceMediaGen()
		run.advanceTransportCmdSeq()
		if run.media.URL != "" {
			run.transport = "STOPPED"
		}
		run.media.Position = 0
	case "Seek":
		unit := args["Unit"]
		if unit != "REL_TIME" && unit != "ABS_TIME" {
			return "", false, &SOAPFault{Code: 710, Description: "Seek mode not supported"}
		}
		target, err := parseUPnPTime(strings.TrimSpace(args["Target"]))
		if err != nil {
			return "", false, &SOAPFault{Code: 711, Description: "Illegal seek target"}
		}
		if run.media.URL == "" {
			return "", false, &SOAPFault{Code: 701, Description: "Transition not available"}
		}
		run.media.Position = target
	case "Next", "Previous":
		// A single-URI renderer has at most one track, so Next/Previous have no
		// valid target beyond the single-track boundary (AVTransport:1 Table 2.13/2.14).
		return "", false, &SOAPFault{Code: 711, Description: "Illegal seek target"}
	case "GetTransportInfo":
		return soapArgument("CurrentTransportState", run.transport) +
			"<CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>", false, nil
	case "GetMediaInfo":
		// GetMediaInfo is mandatory on AVTransport:1. Report the media the
		// receiver currently holds without leaking upload bearer tokens or
		// stream credentials to unrelated peers.
		media := run.media
		_, duration := run.mediaStateLocked()
		playMedium := "NONE"
		tracks := "0"
		if media.URL != "" {
			tracks = "1"
			playMedium = "NETWORK"
		}
		return soapArgument("NrTracks", tracks) +
			soapArgument("MediaDuration", formatUPnPTime(duration)) +
			soapArgument("CurrentURI", run.reportedMediaURILocked()) +
			soapArgument("CurrentURIMetaData", run.reportedMetaDataLocked()) +
			"<NextURI>NOT_IMPLEMENTED</NextURI>" +
			"<NextURIMetaData>NOT_IMPLEMENTED</NextURIMetaData>" +
			soapArgument("PlayMedium", playMedium) +
			soapArgument("RecordMedium", "NOT_IMPLEMENTED") +
			soapArgument("WriteStatus", "NOT_IMPLEMENTED"), false, nil
	case "GetDeviceCapabilities":
		return soapArgument("PlayMedia", "NETWORK") +
			soapArgument("RecMedia", "NOT_IMPLEMENTED") +
			soapArgument("RecQualityModes", "NOT_IMPLEMENTED"), false, nil
	case "GetTransportSettings":
		return soapArgument("PlayMode", "NORMAL") +
			soapArgument("RecQualityMode", "NOT_IMPLEMENTED"), false, nil
	case "SetVolume", "SetMute", "GetVolume", "GetMute":
		return run.renderingAction(action, args)
	case "GetProtocolInfo":
		return "<Source></Source>" + soapArgument("Sink", httpProtocol+","+rtspProtocol), false, nil
	case "GetCurrentConnectionIDs":
		return "<ConnectionIDs>0</ConnectionIDs>", false, nil
	case "GetCurrentConnectionInfo":
		if args["ConnectionID"] != "0" {
			return "", false, &SOAPFault{Code: 706, Description: "No Such Connection"}
		}
		return "<RcsID>0</RcsID><AVTransportID>0</AVTransportID><ProtocolInfo></ProtocolInfo>" +
			"<PeerConnectionManager></PeerConnectionManager><PeerConnectionID>-1</PeerConnectionID>" +
			"<Direction>Input</Direction><Status>OK</Status>", false, nil
	default:
		return "", false, &SOAPFault{Code: 401, Description: "Invalid Action"}
	}
	return "", true, nil
}

func hasControlRune(value string) bool {
	for _, r := range value {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return true
		}
	}
	return false
}

func remoteAddrIsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && net.ParseIP(host).IsLoopback()
}

func remoteMediaURIAllowed(ctx context.Context, raw string) bool {
	if !canReceiveURI(raw) {
		return false
	}
	uri, _ := url.Parse(raw)
	host := uri.Hostname()
	if !dlnaHostAllowed(host, false) {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	// Only HTTP(S) playback can pin a hostname to the address validated here:
	// the app wraps those in a dial-guarded loopback proxy. mpv/FFmpeg resolve
	// an RTSP/RTMP/RTP/UDP hostname again at connect time, so a rebinding
	// answer could reach a private destination after this check passed. A
	// policy-approved IP literal above is still accepted.
	switch strings.ToLower(uri.Scheme) {
	case "rtsp", "rtsps", "rtmp", "rtmps", "rtp", "udp":
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	return err == nil && len(ips) > 0 && !slices.ContainsFunc(ips, func(ip netip.Addr) bool {
		return !dlnaHostAllowed(ip.String(), false)
	})
}

func canReceiveURI(value string) bool {
	// Playback backends can interpret a raw backslash as a URL separator.
	if value == "" || len(value) > maxURILength || hasControlRune(value) || strings.ContainsRune(value, '\\') {
		return false
	}
	if !m3u.IsSupportedStreamURL(value) {
		return false
	}
	uri, err := url.Parse(value)
	if err != nil || uri.Opaque != "" || uri.Hostname() == "" {
		return false
	}
	if port := uri.Port(); port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return false
		}
	}
	switch strings.ToLower(uri.Scheme) {
	case "http", "https", "rtsp", "rtsps", "rtmp", "rtmps", "rtp", "udp":
		return true
	default:
		return false
	}
}

func (run *receiverRun) renderingAction(action string, args map[string]string) (string, bool, *SOAPFault) {
	if channel := args["Channel"]; channel != "" && channel != "Master" {
		return "", false, &SOAPFault{Code: 402, Description: "Invalid Args"}
	}
	switch action {
	case "SetVolume":
		volume, err := strconv.Atoi(strings.TrimSpace(args["DesiredVolume"]))
		if err != nil || volume < 0 || volume > 100 {
			return "", false, &SOAPFault{Code: 601, Description: "Argument Value Out of Range"}
		}
		run.media.Volume = volume
	case "SetMute":
		switch strings.ToLower(strings.TrimSpace(args["DesiredMute"])) {
		case "1", "true":
			run.media.Muted = true
		case "0", "false":
			run.media.Muted = false
		default:
			return "", false, &SOAPFault{Code: 600, Description: "Argument Value Invalid"}
		}
	case "GetVolume":
		return soapArgument("CurrentVolume", strconv.Itoa(run.media.Volume)), false, nil
	case "GetMute":
		if run.media.Muted {
			return "<CurrentMute>1</CurrentMute>", false, nil
		}
		return "<CurrentMute>0</CurrentMute>", false, nil
	}
	return "", true, nil
}

// mediaDurationLocked refreshes the cached duration from the duration provider,
// which may still be preparing a track the renderer already accepted.
func (run *receiverRun) mediaDurationLocked() time.Duration {
	dur := run.duration
	if run.media.URL != "" && run.transport != "NO_MEDIA_PRESENT" && run.mediaDurationProvider != nil {
		if fetched := run.mediaDurationProvider(run.mediaGen); fetched > 0 {
			dur = fetched
			run.duration = dur
		}
	}
	return dur
}

// mediaStateLocked resolves the live position and duration in one place.
// GetMediaInfo and GetPositionInfo both call it, so a receiver configured only
// with PositionProvider reports the same duration from either action; calling
// GetMediaInfo first must not answer 00:00:00 while GetPositionInfo would
// report the live value.
func (run *receiverRun) mediaStateLocked() (pos, dur time.Duration) {
	dur = run.mediaDurationLocked()
	pos = run.media.Position
	if run.transport != "STOPPED" && run.transport != "NO_MEDIA_PRESENT" && run.media.URL != "" {
		var (
			livePos time.Duration
			liveDur time.Duration
			hasLive bool
		)
		if run.mediaPositionProvider != nil {
			livePos, liveDur = run.mediaPositionProvider(run.mediaGen)
			hasLive = true
		} else if run.positionProvider != nil {
			livePos, liveDur = run.positionProvider()
			hasLive = true
		}
		if hasLive {
			if livePos >= 0 {
				pos = livePos
			}
			if liveDur > 0 {
				dur = liveDur
				run.duration = dur
			}
		}
	}
	return pos, dur
}

// reportedMediaURILocked returns the URI reported in unauthenticated SOAP
// GetMediaInfo and GetPositionInfo responses. Stream URLs, query parameters,
// embedded credentials, and uploaded media tokens are never disclosed over
// unauthenticated SOAP reads — even to controllers sharing a source IP (such as
// same-host, NAT, or proxy peers).
func (run *receiverRun) reportedMediaURILocked() string {
	return ""
}

// reportedMetaDataLocked returns the DIDL-Lite reported in unauthenticated SOAP
// GetMediaInfo and GetPositionInfo responses. Sender-supplied titles and
// metadata are kept strictly for local UI display via OnReceive and are never
// echoed over unauthenticated SOAP reads, preventing credential-bearing URLs or
// sensitive strings embedded in <dc:title> from leaking to other controllers
// sharing the same IP/NAT/host.
func (run *receiverRun) reportedMetaDataLocked() string {
	return ""
}

func (run *receiverRun) positionInfoLocked() string {
	media := run.media
	pos, dur := run.mediaStateLocked()
	track := "0"
	if media.URL != "" {
		track = "1"
	}
	return soapArgument("Track", track) + soapArgument("TrackDuration", formatUPnPTime(dur)) +
		soapArgument("TrackMetaData", run.reportedMetaDataLocked()) +
		soapArgument("TrackURI", run.reportedMediaURILocked()) +
		soapArgument("RelTime", formatUPnPTime(pos)) +
		"<AbsTime>NOT_IMPLEMENTED</AbsTime><RelCount>2147483647</RelCount><AbsCount>2147483647</AbsCount>"
}

// maxStoredMetadataBytes bounds the sender-supplied CurrentURIMetaData the
// receiver keeps and re-emits. Real DIDL-Lite documents are a few kilobytes;
// the SOAP body limit is far larger, so storing it unbounded would let one
// request pin a megabyte in every subsequent GetMediaInfo response.
const maxStoredMetadataBytes = 8192

// isXMLWhitespace reports whether data consists solely of XML 1.0 whitespace
// characters (SP 0x20, HTAB 0x09, LF 0x0A, CR 0x0D). Unlike strings.TrimSpace,
// it rejects Unicode whitespace such as NEL (U+0085) and NBSP (U+00A0).
func isXMLWhitespace(data []byte) bool {
	for _, b := range data {
		if b != 0x20 && b != 0x09 && b != 0x0A && b != 0x0D {
			return false
		}
	}
	return true
}

// trimXMLWhitespace trims leading and trailing XML 1.0 whitespace only.
func trimXMLWhitespace(s string) string {
	return strings.Trim(s, " \t\r\n")
}

// sanitizeCurrentURIMetaData keeps one bounded, well-formed DIDL-Lite document.
// Validation runs on the shared strict XML 1.0 Fifth Edition + Namespaces 1.0
// reader, which enforces namespace scope, the full Fifth Edition name
// repertoire, attribute whitespace separators, valid character references, and
// control-character policy in both the input and decoded content, where
// forbidden runes can appear via references.
func sanitizeCurrentURIMetaData(metadata string) string {
	if len(metadata) > maxStoredMetadataBytes || hasForbiddenMetadataRune(metadata) {
		return ""
	}
	bom := strings.HasPrefix(metadata, utf8BOM)
	metadata = strings.TrimPrefix(metadata, utf8BOM)
	trimmed := trimXMLWhitespace(metadata)
	if trimmed == "" {
		return ""
	}
	// Parse the untrimmed document so a valid XML declaration is only accepted
	// at the very start: trimming first would move a declaration that followed
	// whitespace to offset zero and silently accept it.
	doc, err := parseStrictXMLWithOptions([]byte(metadata), strictXMLOptions{
		forbidRune: hasForbiddenMetadataRune,
		bom:        bom,
	})
	if err != nil || doc.Root == nil || doc.Root.Local != "DIDL-Lite" {
		return ""
	}
	return strings.Clone(trimmed)
}

const (
	xmlNamespaceURI   = "http://www.w3.org/XML/1998/namespace"
	xmlnsNamespaceURI = "http://www.w3.org/2000/xmlns/"
)

// isXMLNCName reports whether name satisfies the Namespaces in XML 1.0 NCName
// production: a NameStartChar without ':' followed by zero or more NameChars
// without ':' (XML 1.0 Fifth Edition §2.3).
func isXMLNCName(name string) bool {
	if name == "" {
		return false
	}
	for offset, r := range name {
		if offset == 0 {
			if !isXMLNCNameStartChar(r) {
				return false
			}
			continue
		}
		if !isXMLNCNameChar(r) {
			return false
		}
	}
	return true
}

// isXMLNCNameStartChar reports whether r may start an NCName. The ranges are
// the XML 1.0 Fifth Edition NameStartChar production without ':'.
func isXMLNCNameStartChar(r rune) bool {
	switch {
	case r == '_' || ('A' <= r && r <= 'Z') || ('a' <= r && r <= 'z'):
		return true
	case 0xC0 <= r && r <= 0xD6,
		0xD8 <= r && r <= 0xF6,
		0xF8 <= r && r <= 0x2FF,
		0x370 <= r && r <= 0x37D,
		0x37F <= r && r <= 0x1FFF,
		0x200C <= r && r <= 0x200D,
		0x2070 <= r && r <= 0x218F,
		0x2C00 <= r && r <= 0x2FEF,
		0x3001 <= r && r <= 0xD7FF,
		0xF900 <= r && r <= 0xFDCF,
		0xFDF0 <= r && r <= 0xFFFD,
		0x10000 <= r && r <= 0xEFFFF:
		return true
	}
	return false
}

// isXMLNCNameChar reports whether r may follow the first character of an
// NCName. The extra characters are the XML 1.0 Fifth Edition NameChar
// additions without ':'.
func isXMLNCNameChar(r rune) bool {
	switch r {
	case '-', '.', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9', 0xB7:
		return true
	}
	return isXMLNCNameStartChar(r) || (0x300 <= r && r <= 0x36F) || (0x203F <= r && r <= 0x2040)
}

// hasForbiddenMetadataRune reports whether value contains a C0/C1 control or
// bidi formatting rune. XML's own whitespace tab, LF, and CR stay allowed.
func hasForbiddenMetadataRune(value string) bool {
	for _, r := range value {
		if (r < 0x20 && r != '\t' && r != '\n' && r != '\r') ||
			(r >= 0x7f && r <= 0x9f) ||
			r == 0x061c || r == 0x200e || r == 0x200f ||
			(r >= 0x202a && r <= 0x202e) ||
			(r >= 0x2066 && r <= 0x206f) {
			return true
		}
	}
	return false
}

// metadataTitle extracts the DIDL-Lite item or container title using the same
// strict XML reader as sanitizeCurrentURIMetaData, so a document that fails
// validation can never smuggle a title out of encoding/xml's more lenient
// parser.
func metadataTitle(metadata string) string {
	if len(metadata) > maxXMLSize {
		return ""
	}
	bom := strings.HasPrefix(metadata, utf8BOM)
	metadata = strings.TrimPrefix(metadata, utf8BOM)
	doc, err := parseStrictXMLWithOptions([]byte(metadata), strictXMLOptions{bom: bom})
	if err != nil || doc.Root == nil {
		return ""
	}
	if title, found := metadataTitleFor(doc.Root, "item"); found && title != "" {
		return clampMetadataTitle(title)
	}
	title, _ := metadataTitleFor(doc.Root, "container")
	return clampMetadataTitle(title)
}

// metadataTitleFor returns the direct character data of the last direct child
// of root named parent that has a direct child named title, mirroring the
// encoding/xml "parent>title" path the extractor used to use: the path matches
// direct children only, and a later match overwrites an earlier one.
func metadataTitleFor(root *strictXMLElement, parent string) (string, bool) {
	var (
		title string
		found bool
	)
	for _, node := range root.Nodes {
		if node.Kind != strictXMLNodeElement || node.Element.Local != parent {
			continue
		}
		for _, nested := range node.Element.Nodes {
			if nested.Kind == strictXMLNodeElement && nested.Element.Local == "title" {
				title, found = nested.Element.textContent(), true
			}
		}
	}
	return title, found
}

// clampMetadataTitle strips control and bidi-control runes from a title decoded
// out of sender-supplied DIDL-Lite, then caps it at maxMetadataTitleRunes runes.
// A renderer may send a megabyte of metadata, and the title is stored,
// re-emitted in GetPositionInfo, and shown by the app, so it must stay bounded
// and must never carry C0/C1 controls, DEL or bidi overrides — XML numeric
// entities such as &#x9B; or &#x202E; decode straight into those runes.
func clampMetadataTitle(title string) string {
	if strings.IndexFunc(title, isMetadataControlRune) >= 0 {
		title = strings.Map(func(r rune) rune {
			if isMetadataControlRune(r) {
				return -1
			}
			return r
		}, title)
	}
	runes := 0
	for end := range title {
		if runes == maxMetadataTitleRunes {
			return strings.Clone(strings.TrimSpace(title[:end]))
		}
		runes++
	}
	return title
}

// isMetadataControlRune reports whether a rune is a control character or a
// bidirectional formatting rune that must never reach now-playing metadata.
func isMetadataControlRune(r rune) bool {
	return r < 0x20 ||
		(r >= 0x7f && r <= 0x9f) ||
		r == 0x061c || r == 0x200e || r == 0x200f ||
		(r >= 0x202a && r <= 0x202e) ||
		(r >= 0x2066 && r <= 0x206f)
}

func writeSOAPFault(w http.ResponseWriter, code int, description string) {
	writeSOAPFaultStatus(w, http.StatusInternalServerError, code, description)
}

func writeSOAPFaultStatus(w http.ResponseWriter, status, code int, description string) {
	detail := fmt.Sprintf(`<s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns="%s"><errorCode>%d</errorCode>%s</UPnPError></detail></s:Fault>`,
		upnpControlNamespace, code, soapArgument("errorDescription", description))
	writeXML(w, status, soapEnvelope(detail))
}

// writeSOAPMustUnderstandFault reports an unsupported mandatory SOAP header
// entry exactly as SOAP 1.1 §4.2.3 requires: HTTP 500 with the qualified
// faultcode s:MustUnderstand.
func writeSOAPMustUnderstandFault(w http.ResponseWriter, entry string) {
	detail := `<s:Fault><faultcode>s:MustUnderstand</faultcode><faultstring>` +
		escapeXML("SOAP Must Understand Error: unsupported header entry "+entry) +
		`</faultstring></s:Fault>`
	writeXML(w, http.StatusInternalServerError, soapEnvelope(detail))
}

func writeXML(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "text/xml; charset=\"utf-8\"")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
