package dlna

import (
	"context"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"kankan/internal/parser/m3u"
)

const (
	avTransportPath       = "/AVTransport"
	renderingControlPath  = "/RenderingControl"
	connectionManagerPath = "/ConnectionManager"
	descriptionPath       = "/description.xml"
	upnpDeviceNamespace   = "urn:schemas-upnp-org:device-1-0"
	upnpControlNamespace  = "urn:schemas-upnp-org:control-1-0"
	maxURILength          = 8192
)

var ErrSSDPPortInUse = errors.New("SSDP 端口 1900 已被占用，请重新尝试")

// ReceivedMedia is the receiver's current playback state when an action arrives.
// Action is the UPnP action name. Position is the requested playback position.
// HasRenderingState marks Volume (0–100) and Muted as receiver state.
type ReceivedMedia struct {
	Title             string
	URL               string
	Action            string
	Volume            int
	Muted             bool
	HasRenderingState bool
	Position          time.Duration
	MediaGen          uint64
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
	// MediaDurationProvider reports the duration of a specific media generation,
	// including a prepared track while stopped. Return zero until it is known.
	MediaDurationProvider func(mediaGen uint64) time.Duration

	mu  sync.Mutex
	id  string
	run *receiverRun
}

type receiverRun struct {
	server   *http.Server
	httpAddr *net.TCPAddr
	ssdp     []ssdpListener
	cancel   context.CancelFunc
	unwatch  func() bool
	workers  sync.WaitGroup

	udn                   string
	friendlyName          string
	onReceive             func(ReceivedMedia)
	positionProvider      func() (position, duration time.Duration)
	mediaDurationProvider func(mediaGen uint64) time.Duration

	// cmdLock is a capacity-1 semaphore paired with commands so waiting SOAP
	// requests can abort on context cancellation while all SOAP actions,
	// callbacks, providers, and local hooks remain strictly serialized under
	// the same command lock. Acquire cmdLock (when non-nil) before commands,
	// and release commands before cmdLock.
	cmdLock   chan struct{}
	commands  sync.Mutex
	media     ReceivedMedia
	mediaGen  uint64
	duration  time.Duration
	transport string
}

type ssdpListener struct {
	conn *net.UDPConn
	ip   net.IP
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
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return "", fmt.Errorf("启动 DLNA 接收服务: %w", err)
	}
	if r.id == "" {
		r.id = receiverUDN()
	}
	name := strings.TrimSpace(r.FriendlyName)
	if name == "" {
		name = "看看"
	}
	lifetime, cancel := context.WithCancel(ctx)
	run := &receiverRun{
		httpAddr:              listener.Addr().(*net.TCPAddr),
		cancel:                cancel,
		udn:                   r.id,
		friendlyName:          name,
		onReceive:             r.OnReceive,
		positionProvider:      r.PositionProvider,
		mediaDurationProvider: r.MediaDurationProvider,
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
	if !r.DisableSSDP {
		run.ssdp, err = listenSSDP(r.SSDPAddr, interfaces)
	}
	r.run = run
	run.workers.Go(func() { _ = run.server.Serve(listener) })
	for _, socket := range run.ssdp {
		run.workers.Go(func() { run.serveSSDP(socket) })
	}
	run.unwatch = context.AfterFunc(lifetime, func() { _ = r.stop(run) })

	var lanIP net.IP
	if len(run.ssdp) > 0 {
		lanIP = run.ssdp[0].ip
	}
	if lanIP == nil && len(interfaces) > 0 {
		lanIP = net.IP(interfaces[0].ip[:])
	}
	return run.addressFor(lanIP, nil), err
}

// SSDPAddress returns the active UDP socket address, if enabled.
func (r *Receiver) SSDPAddress() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.run == nil || len(r.run.ssdp) == 0 {
		return ""
	}
	return r.run.ssdp[0].conn.LocalAddr().String()
}

// SetTransportState reports a local playback change.
func (r *Receiver) SetTransportState(state string) {
	r.setTransportState(state, nil)
}

// SetTransportStateForMedia reports a local transport change for the given media generation.
func (r *Receiver) SetTransportStateForMedia(mediaGen uint64, state string) {
	r.setTransportState(state, &mediaGen)
}

func (r *Receiver) setTransportState(state string, mediaGen *uint64) {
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
	if mediaGen == nil || (run.mediaGen == *mediaGen && run.media.URL != "") {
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
	defer r.mu.Unlock()
	run := r.run
	if run == nil || (expected != nil && expected != run) {
		return nil
	}
	r.run = nil
	run.unwatch()
	run.cancel()
	for _, socket := range run.ssdp {
		_ = socket.conn.Close()
	}
	err := run.server.Close()
	run.workers.Wait()
	return err
}

func receiverUDN() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("uuid:%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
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
			listeners = append(listeners, ssdpListener{conn: conn, ip: net.IP(iface.ip[:])})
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

func (run *receiverRun) serveSSDP(socket ssdpListener) {
	packet := make([]byte, 65535)
	for {
		n, peer, err := socket.conn.ReadFromUDP(packet)
		if err != nil {
			return
		}
		line, headers, err := readSSDPPacket(packet[:n])
		if err != nil || line != "M-SEARCH * HTTP/1.1" || !strings.EqualFold(headers.Get("MAN"), `"ssdp:discover"`) {
			continue
		}
		target := headers.Get("ST")
		targets := []string{"upnp:rootdevice", run.udn, mediaRendererType, avTransportType, renderingControlType, connectionManagerType}
		address := run.addressFor(socket.ip, peer)
		for _, supported := range targets {
			if target != supported && target != "ssdp:all" {
				continue
			}
			usn := run.udn
			if supported != run.udn {
				usn += "::" + supported
			}
			response := fmt.Sprintf("HTTP/1.1 200 OK\r\nCACHE-CONTROL: max-age=1800\r\nDATE: %s\r\nEXT:\r\nLOCATION: http://%s%s\r\nSERVER: UPnP/1.0 kankan/1.0\r\nST: %s\r\nUSN: %s\r\n\r\n",
				time.Now().UTC().Format(http.TimeFormat), address, descriptionPath, supported, usn)
			_, _ = socket.conn.WriteToUDP([]byte(response), peer)
		}
	}
}

func (run *receiverRun) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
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

func allowHTTPMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method || (method == http.MethodGet && r.Method == http.MethodHead) {
		return true
	}
	w.Header().Set("Allow", method)
	http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	return false
}

func (run *receiverRun) description() []byte {
	var services strings.Builder
	for _, service := range rendererServices {
		name := strings.TrimPrefix(service.path, "/")
		fmt.Fprintf(&services, `<service><serviceType>%s</serviceType><serviceId>urn:upnp-org:serviceId:%s</serviceId><SCPDURL>%s/scpd.xml</SCPDURL><controlURL>%s/control</controlURL><eventSubURL></eventSubURL></service>`,
			service.serviceType, name, service.path, service.path)
	}
	return []byte(xml.Header + `<root xmlns="` + upnpDeviceNamespace + `"><specVersion><major>1</major><minor>0</minor></specVersion><device>` +
		soapArgument("deviceType", mediaRendererType) + soapArgument("friendlyName", run.friendlyName) +
		"<manufacturer>kankan</manufacturer><modelName>DLNA MediaRenderer</modelName>" +
		soapArgument("UDN", run.udn) + "<serviceList>" + services.String() + "</serviceList></device></root>")
}

func (run *receiverRun) handleSOAP(w http.ResponseWriter, r *http.Request, service rendererService) {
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
		writeSOAPFault(w, 402, "Invalid Args")
		return
	}
	action := message.XMLName.Local
	header := strings.Trim(strings.TrimSpace(r.Header.Get("SOAPAction")), `"`)
	if message.XMLName.Space != service.serviceType || (header != "" && header != service.serviceType+"#"+action) || !service.supports(action) {
		writeSOAPFault(w, 401, "Invalid Action")
		return
	}

	args, err := decodeArguments(message.Inner)
	if err != nil {
		writeSOAPFault(w, 402, "Invalid Args")
		return
	}
	if instance := strings.TrimSpace(args["InstanceID"]); instance != "" && instance != "0" {
		writeSOAPFault(w, 718, "Invalid InstanceID")
		return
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
		run.onReceive(event)
	}
	return response, nil, false
}

func decodeArguments(inner string) (map[string]string, error) {
	var wrapper struct {
		Elements []struct {
			XMLName xml.Name
			Value   string `xml:",chardata"`
		} `xml:",any"`
	}
	if err := xml.Unmarshal([]byte("<args>"+inner+"</args>"), &wrapper); err != nil {
		return nil, err
	}
	args := make(map[string]string, len(wrapper.Elements))
	for _, arg := range wrapper.Elements {
		if _, exists := args[arg.XMLName.Local]; exists {
			return nil, fmt.Errorf("duplicate SOAP argument %s", arg.XMLName.Local)
		}
		args[arg.XMLName.Local] = arg.Value
	}
	return args, nil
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
		run.mediaGen++
		run.media.URL = uri
		run.media.Title = metadataTitle(args["CurrentURIMetaData"])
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
		run.transport = "PLAYING"
	case "Pause":
		if run.media.URL == "" || run.transport == "STOPPED" || run.transport == "NO_MEDIA_PRESENT" {
			return "", false, &SOAPFault{Code: 701, Description: "Transition not available"}
		}
		run.transport = "PAUSED_PLAYBACK"
	case "Stop":
		run.mediaGen++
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
	case "GetTransportInfo":
		return soapArgument("CurrentTransportState", run.transport) +
			"<CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>", false, nil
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

func canReceiveURI(value string) bool {
	if value == "" || len(value) > maxURILength || hasControlRune(value) {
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

func (run *receiverRun) positionInfoLocked() string {
	media := run.media
	mediaGen := run.mediaGen
	dur := run.duration
	transport := run.transport

	if media.URL != "" && transport != "NO_MEDIA_PRESENT" && run.mediaDurationProvider != nil {
		if fetched := run.mediaDurationProvider(mediaGen); fetched > 0 {
			dur = fetched
			run.duration = dur
		}
	}
	pos := media.Position
	if transport != "STOPPED" && transport != "NO_MEDIA_PRESENT" &&
		run.positionProvider != nil && media.URL != "" {
		livePos, liveDur := run.positionProvider()
		if livePos >= 0 {
			pos = livePos
		}
		if liveDur > 0 {
			dur = liveDur
			run.duration = dur
		}
	}

	didl := ""
	track := "0"
	if media.URL != "" {
		didl = BuildDIDLLite(media.Title, media.URL)
		track = "1"
	}
	return soapArgument("Track", track) + soapArgument("TrackDuration", formatUPnPTime(dur)) +
		soapArgument("TrackMetaData", didl) + soapArgument("TrackURI", media.URL) +
		soapArgument("RelTime", formatUPnPTime(pos)) +
		"<AbsTime>NOT_IMPLEMENTED</AbsTime><RelCount>2147483647</RelCount><AbsCount>2147483647</AbsCount>"
}

func metadataTitle(metadata string) string {
	var didl struct {
		ItemTitle      string `xml:"item>title"`
		ContainerTitle string `xml:"container>title"`
	}
	if err := xml.Unmarshal([]byte(metadata), &didl); err != nil {
		return ""
	}
	if didl.ItemTitle != "" {
		return didl.ItemTitle
	}
	return didl.ContainerTitle
}

func writeSOAPFault(w http.ResponseWriter, code int, description string) {
	writeSOAPFaultStatus(w, http.StatusInternalServerError, code, description)
}

func writeSOAPFaultStatus(w http.ResponseWriter, status, code int, description string) {
	detail := fmt.Sprintf(`<s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns="%s"><errorCode>%d</errorCode>%s</UPnPError></detail></s:Fault>`,
		upnpControlNamespace, code, soapArgument("errorDescription", description))
	writeXML(w, status, soapEnvelope(detail))
}

func writeXML(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "text/xml; charset=\"utf-8\"")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
