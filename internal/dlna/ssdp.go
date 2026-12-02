// Package dlna discovers and controls UPnP renderers and serves a LAN renderer.
package dlna

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"binggantv/internal/netx"
	"binggantv/internal/source"
)

type DiscoveryState string

const (
	DiscoveryIdle     DiscoveryState = "idle"
	DiscoveryScanning DiscoveryState = "scanning"
	// DiscoverySearching is retained for callers that used the earlier name of
	// the in-progress state; it carries the same meaning as DiscoveryScanning.
	DiscoverySearching DiscoveryState = "searching"
	DiscoveryNotFound  DiscoveryState = "notFound"
	// DiscoveryNoLAN reports that the host has no usable LAN interface, so an
	// SSDP scan cannot reach any renderer (APTV Ch. 9.1.1: "未检测到可用局域网").
	DiscoveryNoLAN DiscoveryState = "noLAN"

	ssdpGroup             = "239.255.255.250:1900"
	avTransportType       = "urn:schemas-upnp-org:service:AVTransport:1"
	avTransport2Type      = "urn:schemas-upnp-org:service:AVTransport:2"
	renderingControlType  = "urn:schemas-upnp-org:service:RenderingControl:1"
	renderingControl2Type = "urn:schemas-upnp-org:service:RenderingControl:2"
	connectionManagerType = "urn:schemas-upnp-org:service:ConnectionManager:1"
	mediaRendererType     = "urn:schemas-upnp-org:device:MediaRenderer:1"
	maxXMLSize            = 1 << 20

	maxDescriptionDepth     = 8
	maxDescriptionRenderers = 32
	maxDiscoveredDevices    = 128
)

type Device struct {
	ID                  string
	FriendlyName        string
	Manufacturer        string
	ModelName           string
	Location            string
	AVTransportURL      string
	RenderingControlURL string
	// OpenHomePlaylistControlURL is the control URL of the OpenHome Playlist
	// service. OpenHome renderers control playback through that service instead
	// of AVTransport, so a device may have it while AVTransportURL stays empty.
	OpenHomePlaylistControlURL string
	// AVTransportServiceType and RenderingControlServiceType record the service
	// version the device advertised (:1 or :2) so SOAP calls repeat it back in
	// the SOAPAction header and envelope namespace. They stay empty when a
	// Device is built directly as a struct literal, and such devices default
	// to the UPnP 1.0 service types.
	AVTransportServiceType      string
	RenderingControlServiceType string
	LastSeen                    time.Time
}

// AVTransportService returns the AVTransport service type SOAP calls to this
// device must use, defaulting to AVTransport:1 when the description did not
// advertise a supported version.
func (d Device) AVTransportService() string {
	return avTransportServiceOrDefault(d.AVTransportServiceType)
}

// RenderingControlService returns the RenderingControl service type SOAP calls
// to this device must use, defaulting to RenderingControl:1.
func (d Device) RenderingControlService() string {
	return renderingControlServiceOrDefault(d.RenderingControlServiceType)
}

// usesOpenHomePlaylist reports whether the device must be driven through its
// OpenHome Playlist service because it advertises no AVTransport control URL.
func (d Device) usesOpenHomePlaylist() bool {
	return d.AVTransportURL == "" && d.OpenHomePlaylistControlURL != ""
}

func BuildMSearchPacket(st string, mx int, userAgent string) []byte {
	return []byte(fmt.Sprintf("M-SEARCH * HTTP/1.1\r\nHOST: %s\r\nMAN: \"ssdp:discover\"\r\nMX: %d\r\nST: %s\r\nUSER-AGENT: %s\r\n\r\n",
		ssdpGroup, mx, st, userAgent))
}

const (
	// defaultSSDPMaxAge is the CACHE-CONTROL max-age a renderer advertises in
	// its M-SEARCH responses and ssdp:alive announcements.
	defaultSSDPMaxAge = 30 * time.Minute
	// ssdpAliveRefreshInterval re-announces a receiver at half its advertised
	// max-age, so listeners never let the entry expire between announcements.
	ssdpAliveRefreshInterval = defaultSSDPMaxAge / 2
)

// SSDPAnnouncementKind distinguishes the two multicast NOTIFY announcements a
// renderer broadcasts to the SSDP group.
type SSDPAnnouncementKind uint8

const (
	// SSDPAlive is "NTS: ssdp:alive": the sender is available.
	SSDPAlive SSDPAnnouncementKind = iota + 1
	// SSDPByebye is "NTS: ssdp:byebye": the sender is leaving the network.
	SSDPByebye
)

// String returns the NTS value of the announcement kind.
func (k SSDPAnnouncementKind) String() string {
	switch k {
	case SSDPAlive:
		return "ssdp:alive"
	case SSDPByebye:
		return "ssdp:byebye"
	default:
		return ""
	}
}

// SSDPAnnouncement is one parsed "NOTIFY * HTTP/1.1" multicast packet that a
// renderer broadcasts alongside its M-SEARCH responses (APTV Ch. 9.1.1).
type SSDPAnnouncement struct {
	Kind     SSDPAnnouncementKind
	NT       string
	USN      string
	UDN      string
	Location string
	MaxAge   time.Duration
	Server   string
}

// UDNFromUSN extracts the "uuid:..." device name from an SSDP USN value,
// dropping the "::<notification type>" suffix. It returns "" when usn does not
// start with a UUID device name.
func UDNFromUSN(usn string) string {
	udn, _, _ := strings.Cut(strings.TrimSpace(usn), "::")
	udn = strings.TrimSpace(udn)
	if len(udn) <= len("uuid:") || !strings.EqualFold(udn[:len("uuid:")], "uuid:") {
		return ""
	}
	return udn
}

// ParseSSDPNotify parses a multicast NOTIFY announcement. It accepts only
// ssdp:alive and ssdp:byebye notifications that carry a USN, and reports false
// for M-SEARCH, M-SEARCH responses, and malformed packets.
func ParseSSDPNotify(packet []byte) (SSDPAnnouncement, bool) {
	line, header, err := readSSDPPacket(packet)
	if err != nil {
		return SSDPAnnouncement{}, false
	}
	fields := strings.Fields(line)
	if len(fields) < 2 || !strings.EqualFold(fields[0], "NOTIFY") || fields[1] != "*" {
		return SSDPAnnouncement{}, false
	}
	announcement := SSDPAnnouncement{
		NT:       strings.TrimSpace(header.Get("NT")),
		USN:      strings.TrimSpace(header.Get("USN")),
		Location: strings.TrimSpace(header.Get("Location")),
		Server:   strings.TrimSpace(header.Get("Server")),
	}
	switch strings.ToLower(strings.TrimSpace(header.Get("NTS"))) {
	case "ssdp:alive":
		announcement.Kind = SSDPAlive
	case "ssdp:byebye":
		announcement.Kind = SSDPByebye
	default:
		return SSDPAnnouncement{}, false
	}
	announcement.UDN = UDNFromUSN(announcement.USN)
	if announcement.UDN == "" {
		if udn := strings.TrimSpace(header.Get("UDN")); udn != "" {
			announcement.UDN = udn
		}
	}
	if announcement.UDN == "" {
		return SSDPAnnouncement{}, false
	}
	if announcement.Kind == SSDPAlive {
		announcement.MaxAge = parseSSDPMaxAge(header.Get("CACHE-CONTROL"))
	}
	return announcement, true
}

// parseSSDPMaxAge reads the max-age directive of a CACHE-CONTROL header,
// returning zero when the header is missing or malformed. Cap the seconds
// before converting them to a duration.
func parseSSDPMaxAge(cacheControl string) time.Duration {
	for directive := range strings.SplitSeq(cacheControl, ",") {
		name, value, ok := strings.Cut(strings.TrimSpace(directive), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(name), "max-age") {
			continue
		}
		value = strings.TrimSpace(value)
		const secondsLimit = int(defaultSSDPMaxAge / time.Second)
		seconds := 0
		for i := 0; i < len(value); i++ {
			digit := value[i]
			if digit < '0' || digit > '9' {
				return 0
			}
			seconds = min(10*seconds+int(digit-'0'), secondsLimit)
		}
		return time.Duration(seconds) * time.Second
	}
	return 0
}

// BuildSSDPNotifyPacket formats one NOTIFY * HTTP/1.1 announcement. Alive
// announcements carry CACHE-CONTROL, LOCATION and SERVER; byebye announcements
// carry only the mandatory header set.
func BuildSSDPNotifyPacket(kind SSDPAnnouncementKind, nt, usn, location, server string, maxAge time.Duration) []byte {
	var b strings.Builder
	b.WriteString("NOTIFY * HTTP/1.1\r\nHOST: " + ssdpGroup + "\r\n")
	if kind == SSDPAlive {
		if maxAge <= 0 {
			maxAge = defaultSSDPMaxAge
		}
		fmt.Fprintf(&b, "CACHE-CONTROL: max-age=%d\r\n", int64(maxAge/time.Second))
		if location != "" {
			b.WriteString("LOCATION: " + location + "\r\n")
		}
		if server != "" {
			b.WriteString("SERVER: " + server + "\r\n")
		}
	}
	b.WriteString("NT: " + nt + "\r\n")
	b.WriteString("NTS: " + kind.String() + "\r\n")
	b.WriteString("USN: " + usn + "\r\n\r\n")
	return []byte(b.String())
}

// DeviceCache maintains the renderers learned from SSDP NOTIFY announcements.
// ssdp:alive adds or refreshes an entry keyed by UDN; ssdp:byebye removes it by
// USN/UDN. It is safe for concurrent use.
type DeviceCache struct {
	mu      sync.Mutex
	nowFn   func() time.Time
	devices map[string]cachedAnnouncement
}

// DeviceCache bounds: any host on the LAN can multicast an ssdp:alive packet,
// so an unbounded map would let a flood of invented UDNs grow the cache (and
// the strings each entry holds) without limit.
const (
	// maxCachedDevices caps the number of announcements kept.
	maxCachedDevices = 256
	// maxCachedUSNLength and maxCachedLocationLength cap the per-entry strings
	// copied out of an announcement. A real USN and LOCATION are far shorter.
	maxCachedUSNLength      = 512
	maxCachedLocationLength = 2048
)

type cachedAnnouncement struct {
	device  Device
	expires time.Time
}

// NewDeviceCache returns an empty announcement cache driven by the wall clock.
func NewDeviceCache() *DeviceCache {
	return &DeviceCache{devices: make(map[string]cachedAnnouncement)}
}

func (c *DeviceCache) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func (c *DeviceCache) ensureLocked() {
	if c.devices == nil {
		c.devices = make(map[string]cachedAnnouncement)
	}
}

// Apply parses packet as an SSDP NOTIFY announcement and folds it into the
// cache. It reports false for packets that are not ssdp:alive/byebye.
func (c *DeviceCache) Apply(packet []byte) bool {
	announcement, ok := ParseSSDPNotify(packet)
	if !ok {
		return false
	}
	return c.ApplyAnnouncement(announcement)
}

// ApplyAnnouncement folds a parsed announcement into the cache. An ssdp:alive
// adds or refreshes the device, an ssdp:byebye removes it.
func (c *DeviceCache) ApplyAnnouncement(announcement SSDPAnnouncement) bool {
	if announcement.UDN == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLocked()
	udn := clampCacheField(announcement.UDN, maxCachedUSNLength)
	if udn == "" {
		return false
	}
	if announcement.Kind == SSDPByebye {
		delete(c.devices, udn)
		return true
	}
	// A sender may advertise any max-age it likes; clamp it so one forged
	// announcement cannot pin a device in the cache indefinitely.
	maxAge := min(max(announcement.MaxAge, 0), defaultSSDPMaxAge)
	if maxAge <= 0 {
		maxAge = defaultSSDPMaxAge
	}
	now := c.now()
	location := clampCacheField(announcement.Location, maxCachedLocationLength)
	device := Device{ID: udn, Location: location, LastSeen: now}
	// Control URLs belong to a live description at its advertised location.
	if previous, ok := c.devices[udn]; ok && now.Before(previous.expires) &&
		(location == "" || previous.device.Location == "" || location == previous.device.Location) {
		device = previous.device
		device.LastSeen = now
		if location != "" {
			device.Location = location
		}
		if device.ID == "" {
			device.ID = udn
		}
	}
	c.devices[udn] = cachedAnnouncement{device: device, expires: now.Add(maxAge)}
	c.evictLocked(now)
	return true
}

// Put stores a fully resolved device under its UDN, refreshing its expiry.
func (c *DeviceCache) Put(device Device) bool {
	if device.ID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLocked()
	now := c.now()
	c.devices[device.ID] = cachedAnnouncement{device: device, expires: now.Add(defaultSSDPMaxAge)}
	c.evictLocked(now)
	return true
}

// evictLocked drops expired entries first, then the entries closest to expiry,
// until the cache is back within maxCachedDevices.
func (c *DeviceCache) evictLocked(now time.Time) {
	if len(c.devices) <= maxCachedDevices {
		return
	}
	for udn, entry := range c.devices {
		if !now.Before(entry.expires) {
			delete(c.devices, udn)
		}
	}
	for len(c.devices) > maxCachedDevices {
		oldestUDN, oldest := "", time.Time{}
		for udn, entry := range c.devices {
			if oldestUDN == "" || entry.expires.Before(oldest) {
				oldestUDN, oldest = udn, entry.expires
			}
		}
		delete(c.devices, oldestUDN)
	}
}

// clampCacheField truncates a field copied out of an announcement to at most
// limit bytes without splitting a multi-byte rune.
func clampCacheField(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) > limit {
		value = value[:limit]
		for i := 0; i < len(value); {
			r, size := utf8.DecodeRuneInString(value[i:])
			if r == utf8.RuneError && size == 1 {
				value = value[:i]
				break
			}
			i += size
		}
	}
	return strings.Clone(value)
}

// Devices returns the alive, unexpired devices in name/UDN order.
func (c *DeviceCache) Devices() []Device {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	devices := make([]Device, 0, len(c.devices))
	for udn, entry := range c.devices {
		if !now.Before(entry.expires) {
			delete(c.devices, udn)
			continue
		}
		devices = append(devices, entry.device)
	}
	slices.SortFunc(devices, func(a, b Device) int {
		if byName := strings.Compare(strings.ToLower(a.FriendlyName), strings.ToLower(b.FriendlyName)); byName != 0 {
			return byName
		}
		return strings.Compare(a.ID, b.ID)
	})
	return devices
}

// Lookup returns the cached device identified by UDN or USN.
func (c *DeviceCache) Lookup(id string) (Device, bool) {
	udn := UDNFromUSN(id)
	if udn == "" {
		udn = strings.TrimSpace(id)
	}
	if udn == "" {
		return Device{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.devices[udn]
	if !ok || !c.now().Before(entry.expires) {
		if ok {
			delete(c.devices, udn)
		}
		return Device{}, false
	}
	return entry.device, true
}

// Remove forgets a device by UDN or USN and reports whether it was cached.
func (c *DeviceCache) Remove(id string) bool {
	udn := UDNFromUSN(id)
	if udn == "" {
		udn = strings.TrimSpace(id)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.devices[udn]; !ok {
		return false
	}
	delete(c.devices, udn)
	return true
}

// Len returns the number of cached (including not-yet-swept expired) devices.
func (c *DeviceCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.devices)
}

type deviceDescription struct {
	FriendlyName string                `xml:"friendlyName"`
	UDN          string                `xml:"UDN"`
	Manufacturer string                `xml:"manufacturer"`
	ModelName    string                `xml:"modelName"`
	Services     []deviceService       `xml:"serviceList>service"`
	Children     deviceDescriptionList `xml:"deviceList"`
}

type deviceDescriptionList struct {
	depth   int
	devices []deviceDescription
}

func (l *deviceDescriptionList) UnmarshalXML(decoder *xml.Decoder, _ xml.StartElement) error {
	if l.depth >= maxDescriptionDepth {
		return decoder.Skip()
	}
	for {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		switch token := token.(type) {
		case xml.StartElement:
			if token.Name.Local != "device" {
				if err := decoder.Skip(); err != nil {
					return err
				}
				continue
			}
			child := deviceDescription{Children: deviceDescriptionList{depth: l.depth + 1}}
			if err := decoder.DecodeElement(&child, &token); err != nil {
				return err
			}
			l.devices = append(l.devices, child)
		case xml.EndElement:
			return nil
		}
	}
}

type deviceService struct {
	Type       string `xml:"serviceType"`
	ControlURL string `xml:"controlURL"`
}

func ParseDeviceDescription(location string, xmlBody []byte) (*Device, error) {
	devices, err := parseDeviceDescriptions(location, xmlBody, nil)
	if err != nil {
		return nil, err
	}
	return &devices[0], nil
}

func parseDeviceDescriptions(location string, xmlBody []byte, allowed func(*url.URL) bool) ([]Device, error) {
	base, err := parseHTTPURL(location)
	if err != nil {
		return nil, fmt.Errorf("invalid UPnP description location: %w", err)
	}
	var root struct {
		XMLName xml.Name          `xml:"root"`
		URLBase string            `xml:"URLBase"`
		Device  deviceDescription `xml:"device"`
	}
	root.Device.Children.depth = 1 // Child devices start one level below the root.
	if err := xml.Unmarshal(xmlBody, &root); err != nil {
		return nil, fmt.Errorf("decode UPnP description: %w", err)
	}
	baseIsPrefix := false
	if override, err := parseHTTPURL(strings.TrimSpace(root.URLBase)); err == nil {
		if allowed != nil && !allowed(override) {
			return nil, errors.New("UPnP URLBase points outside the discovery peer")
		}
		base = override
		// Real smart TVs and boxes often publish a URLBase whose non-empty path
		// lacks the trailing slash UPnP conventions require. Their relative
		// control URLs still live inside that path.
		baseIsPrefix = override.Path != "" && !strings.HasSuffix(override.Path, "/")
	}
	devices := root.Device.appendRenderers(nil, base, baseIsPrefix, allowed)
	if len(devices) == 0 {
		return nil, fmt.Errorf("UPnP description has no device with a UDN and AVTransport or OpenHome Playlist control URL")
	}
	now := time.Now()
	for i := range devices {
		devices[i].Location = location
		devices[i].LastSeen = now
	}
	return devices, nil
}

func (d deviceDescription) appendRenderers(devices []Device, base *url.URL, baseIsPrefix bool, allowed func(*url.URL) bool) []Device {
	device := Device{
		ID:           strings.TrimSpace(d.UDN),
		FriendlyName: strings.TrimSpace(d.FriendlyName),
		Manufacturer: strings.TrimSpace(d.Manufacturer),
		ModelName:    strings.TrimSpace(d.ModelName),
	}
	for _, service := range d.Services {
		endpoint := strings.TrimSpace(service.ControlURL)
		if endpoint == "" {
			continue
		}
		resolved, err := resolveControlURL(base, endpoint, baseIsPrefix)
		if err != nil || !isHTTPURL(resolved) || (allowed != nil && !allowed(resolved)) {
			continue
		}
		// Devices ship both the UPnP 1.0 (AVTransport:1) and MediaServer:4-era
		// (AVTransport:2) service versions; remember the advertised type so
		// later SOAP calls use the matching SOAPAction and namespace.
		switch serviceType := strings.TrimSpace(service.Type); serviceType {
		case avTransportType, avTransport2Type:
			device.AVTransportURL = resolved.String()
			device.AVTransportServiceType = serviceType
		case renderingControlType, renderingControl2Type:
			device.RenderingControlURL = resolved.String()
			device.RenderingControlServiceType = serviceType
		case OpenHomePlaylistServiceType:
			device.OpenHomePlaylistControlURL = resolved.String()
		}
	}
	if device.ID != "" && (device.AVTransportURL != "" || device.OpenHomePlaylistControlURL != "") {
		devices = append(devices, device)
	}
	for _, child := range d.Children.devices {
		if len(devices) == maxDescriptionRenderers {
			break
		}
		devices = child.appendRenderers(devices, base, baseIsPrefix, allowed)
	}
	return devices
}

// resolveControlURL joins a service control URL onto the description base.
// Absolute and root-relative endpoints resolve per RFC 3986. When the base is a
// URLBase whose non-empty path lacks the mandated trailing slash, a plain
// relative endpoint is still served inside that path, so the missing slash is
// restored before resolving it.
func resolveControlURL(base *url.URL, endpoint string, baseIsPrefix bool) (*url.URL, error) {
	if baseIsPrefix && isRelativePathReference(endpoint) {
		prefixed := *base
		prefixed.Path += "/"
		return prefixed.Parse(endpoint)
	}
	return base.Parse(endpoint)
}

// isRelativePathReference reports whether ref is a relative reference whose path
// does not start at the root, so it joins onto the base path. Query-only
// ("?ctl=avt") and fragment-only ("#frag") references carry no path segment:
// they extend the base URI itself and must not make a slashless URLBase gain
// a spurious separator.
func isRelativePathReference(ref string) bool {
	if ref == "" || strings.HasPrefix(ref, "/") {
		return false
	}
	parsed, err := url.Parse(ref)
	return err == nil && !parsed.IsAbs() && parsed.Path != ""
}

func parseHTTPURL(address string) (*url.URL, error) {
	parsed, err := url.Parse(address)
	if err != nil {
		return nil, err
	}
	if !isHTTPURL(parsed) {
		return nil, fmt.Errorf("expected an absolute HTTP or HTTPS address")
	}
	return parsed, nil
}

func isHTTPURL(parsed *url.URL) bool {
	return parsed != nil && parsed.Hostname() != "" && (strings.EqualFold(parsed.Scheme, "http") || strings.EqualFold(parsed.Scheme, "https"))
}

// Discover sends IPv4 SSDP queries and returns renderers ordered by name and UDN.
// A timeout limits the entire scan, including device description requests.
func Discover(ctx context.Context, client *http.Client, timeout time.Duration) ([]Device, error) {
	return discoverScan(ctx, client, timeout, ssdpGroup, ssdpInterfaces(), true)
}

// listenDiscoverySocket opens the IPv4 socket used by SSDP discovery. Tests
// replace it to exercise bind failures.
var listenDiscoverySocket = func() (*net.UDPConn, error) {
	return net.ListenUDP("udp4", nil)
}

// listenAnnouncementSocket is a single-socket override used by serial tests.
// Its nil default selects the per-interface listener in production.
var listenAnnouncementSocket func() (*net.UDPConn, error)

// listenAnnouncementSocketForInterface joins the SSDP group on one interface, so
// a host whose renderers announce on a secondary NIC still hears them. A nil
// device asks the kernel to pick the interface, which is the only option when
// no LAN interface is known.
var listenAnnouncementSocketForInterface = func(iface *net.Interface) (*net.UDPConn, error) {
	group, err := net.ResolveUDPAddr("udp4", ssdpGroup)
	if err != nil {
		return nil, err
	}
	return net.ListenMulticastUDP("udp4", iface, group)
}

// listenAnnouncementSockets opens every announcement listener one scan uses.
// When a test replaces listenAnnouncementSocket it owns the whole set and gets
// exactly the one socket it returned. Otherwise the production default joins the
// group on each discovered interface and falls back to the kernel-chosen
// interface only when no listener could be opened, mirroring listenSSDP.
func listenAnnouncementSockets(interfaces []ssdpInterface) []*net.UDPConn {
	var conns []*net.UDPConn
	add := func(conn *net.UDPConn, err error) {
		if conn == nil {
			return
		}
		if err != nil {
			_ = conn.Close()
			return
		}
		conns = append(conns, conn)
	}
	if announcements := listenAnnouncementSocket; announcements != nil {
		add(announcements())
		return conns
	}
	for _, iface := range interfaces {
		add(listenAnnouncementSocketForInterface(&iface.device))
	}
	if len(conns) == 0 {
		add(listenAnnouncementSocketForInterface(nil))
	}
	return conns
}

// discoverAt performs an SSDP scan without the multicast announcement
// listener. Deterministic tests drive it with fake M-SEARCH sockets.
func discoverAt(ctx context.Context, client *http.Client, timeout time.Duration, destination string, interfaces []ssdpInterface) ([]Device, error) {
	return discoverScan(ctx, client, timeout, destination, interfaces, false)
}

// discoverScan runs one SSDP scan. When watchAnnouncements is set it also
// listens for multicast NOTIFY announcements on the standard SSDP group for the
// scan's lifetime. That listener is best effort: when port 1900 is unavailable
// or cannot be joined, discovery silently continues with M-SEARCH responses.
func discoverScan(ctx context.Context, client *http.Client, timeout time.Duration, destination string, interfaces []ssdpInterface, watchAnnouncements bool) ([]Device, error) {
	devices := []Device{}
	if err := ctx.Err(); err != nil {
		return devices, err
	}
	if timeout <= 0 {
		timeout = 4 * time.Second
	}
	scan, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	deadline, _ := scan.Deadline()
	window := time.Until(deadline)
	searchWindow := window - min(window/4, time.Second)

	conn, err := listenDiscoverySocket()
	if err != nil {
		// A broken socket must surface as an error, not as an empty scan.
		return devices, err
	}
	defer conn.Close()
	stopRead := context.AfterFunc(scan, func() { _ = conn.Close() })
	defer stopRead()
	target, err := net.ResolveUDPAddr("udp4", destination)
	if err != nil {
		return devices, err
	}
	// Explicit loopback probes can discover a locally hosted renderer. The
	// public multicast scan never trusts the local machine's HTTP endpoints.
	allowLoopback := target.IP.IsLoopback() || slices.ContainsFunc(interfaces, func(iface ssdpInterface) bool {
		return net.IP(iface.ip[:]).IsLoopback()
	})
	if client == nil {
		client = remoteLANClient
		if allowLoopback {
			client = directLANClient
		}
	}
	searchDeadline := time.Now().Add(searchWindow)
	_ = conn.SetDeadline(searchDeadline)
	mx := min(5, max(1, int(searchWindow/time.Second)))
	sent, sendErr := sendMSearch(conn, target, mx, interfaces)
	if sent == 0 && sendErr != nil {
		// Every M-SEARCH packet failed while the scan was still live: report
		// the network error instead of masquerading as an empty successful scan.
		return devices, sendErr
	}

	locations := make(chan discoveryCandidate, maxDiscoveryLocations)
	sink := &discoveryLocationSink{ctx: scan, locations: locations, seen: make(map[string]struct{})}
	var workers sync.WaitGroup
	var resultsMu sync.Mutex
	byID := make(map[string]Device)
	for range 8 {
		workers.Go(func() {
			for candidate := range locations {
				if scan.Err() != nil {
					return
				}
				foundDevices, err := fetchDiscoveredDescriptions(scan, client, candidate.location, candidate.peer, allowLoopback)
				if err == nil {
					resultsMu.Lock()
					mergeDiscoveredDevices(byID, foundDevices)
					resultsMu.Unlock()
				}
			}
		})
	}

	// Renderers announce themselves on the multicast group instead of
	// answering the ephemeral M-SEARCH socket, so additional sockets listen for
	// them until the search window ends (APTV Ch. 9.1.1). One socket is opened
	// per LAN interface: an announcement sent on a secondary NIC never arrives
	// on the socket joined through the default route.
	var producers sync.WaitGroup
	var stopSearch context.CancelFunc
	if watchAnnouncements {
		var searchCtx context.Context
		searchCtx, stopSearch = context.WithDeadline(scan, searchDeadline)
		defer stopSearch()
		if searchCtx.Err() == nil {
			for _, announcements := range listenAnnouncementSockets(interfaces) {
				producers.Go(func() { readSSDPAnnouncements(searchCtx, announcements, sink, allowLoopback) })
			}
		}
	}

	packet := make([]byte, 65535)
	for {
		n, from, err := conn.ReadFromUDP(packet)
		if err != nil {
			break
		}
		location := ssdpLocation(packet[:n])
		if location == "" {
			// Some renderers send an ssdp:alive on the search socket.
			announcement, ok := ParseSSDPNotify(packet[:n])
			if !ok || announcement.Kind != SSDPAlive {
				continue
			}
			location = announcement.Location
		}
		// Validate both packet types before the sink deduplicates by LOCATION.
		if from == nil || !dlnaHostAllowed(from.IP.String(), allowLoopback) || !isLANPeerLocation(location, from.IP) {
			continue
		}
		peer := append(net.IP(nil), from.IP...)
		if !sink.offer(discoveryCandidate{location: location, peer: peer}) {
			break
		}
	}
	if stopSearch != nil {
		stopSearch()
	}
	producers.Wait()
	close(locations)
	workers.Wait()
	for _, device := range byID {
		devices = append(devices, device)
	}
	slices.SortFunc(devices, func(a, b Device) int {
		if byName := strings.Compare(strings.ToLower(a.FriendlyName), strings.ToLower(b.FriendlyName)); byName != 0 {
			return byName
		}
		return strings.Compare(a.ID, b.ID)
	})
	return devices, ctx.Err()
}

// mergeDiscoveredDevices admits new IDs up to the scan budget while still
// letting an earlier location replace a duplicate that was already accepted.
func mergeDiscoveredDevices(byID map[string]Device, devices []Device) {
	for _, device := range devices {
		existing, found := byID[device.ID]
		if (found && device.Location < existing.Location) || (!found && len(byID) < maxDiscoveredDevices) {
			byID[device.ID] = device
		}
	}
}

// maxDiscoveryLocations bounds how many distinct description URLs one scan
// fetches, from M-SEARCH responses and multicast announcements together.
const maxDiscoveryLocations = 256

// discoveryCandidate is one description URL found during a scan. peer is the
// LAN host the packet came from: the sender of an unsolicited NOTIFY, or the
// host that answered the multicast M-SEARCH. Every candidate carries it, so the
// description fetch and its control URLs stay pinned to a host that actually
// announced itself on this LAN.
type discoveryCandidate struct {
	location string
	peer     net.IP
}

// discoveryLocationSink deduplicates description URLs produced by the M-SEARCH
// read loop and the multicast announcement listener, and stops accepting them
// once the scan ends or the location budget is exhausted.
type discoveryLocationSink struct {
	ctx       context.Context
	locations chan<- discoveryCandidate
	mu        sync.Mutex
	seen      map[string]struct{}
}

// offer queues one candidate and reports whether the scan should keep going.
// Duplicate locations are accepted silently so the caller keeps reading.
func (s *discoveryLocationSink) offer(candidate discoveryCandidate) bool {
	s.mu.Lock()
	if _, duplicate := s.seen[candidate.location]; duplicate {
		s.mu.Unlock()
		return true
	}
	if len(s.seen) >= maxDiscoveryLocations {
		s.mu.Unlock()
		return false
	}
	s.seen[candidate.location] = struct{}{}
	s.mu.Unlock()
	select {
	case s.locations <- candidate:
		return true
	case <-s.ctx.Done():
		return false
	}
}

// readSSDPAnnouncements reads multicast NOTIFY packets from conn until the scan
// context ends (which closes the socket). Only ssdp:alive announcements from a
// LAN peer whose LOCATION names that same peer are forwarded, so an off-LAN or
// spoofed announcement cannot steer discovery at an arbitrary host.
func readSSDPAnnouncements(ctx context.Context, conn *net.UDPConn, sink *discoveryLocationSink, allowLoopback bool) {
	defer conn.Close()
	if ctx.Err() != nil {
		return
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(deadline)
	}
	packet := make([]byte, 65535)
	for {
		n, from, err := conn.ReadFromUDP(packet)
		if err != nil {
			return
		}
		if ctx.Err() != nil {
			return
		}
		announcement, ok := ParseSSDPNotify(packet[:n])
		if !ok || announcement.Kind != SSDPAlive || strings.TrimSpace(announcement.Location) == "" {
			continue
		}
		if from == nil || !dlnaHostAllowed(from.IP.String(), allowLoopback) || !isLANPeerLocation(announcement.Location, from.IP) {
			continue
		}
		peer := append(net.IP(nil), from.IP...)
		if !sink.offer(discoveryCandidate{location: announcement.Location, peer: peer}) {
			return
		}
	}
}

// sendMSearch broadcasts the discovery packets and reports how many were sent
// along with the last send error. Zero sent packets plus an error means
// discovery could not reach the network at all.
func sendMSearch(conn *net.UDPConn, target *net.UDPAddr, mx int, interfaces []ssdpInterface) (int, error) {
	const userAgent = "binggantv/1.0 UPnP/1.0"
	packets := [][]byte{
		BuildMSearchPacket(avTransportType, mx, userAgent),
		BuildMSearchPacket(mediaRendererType, mx, userAgent),
		BuildMSearchPacket(OpenHomePlaylistServiceType, mx, userAgent),
		BuildMSearchPacket(openHomeMediaRendererType, mx, userAgent),
	}
	send := func() (int, error) {
		sent := 0
		var lastErr error
		for _, packet := range packets {
			if _, err := conn.WriteToUDP(packet, target); err != nil {
				lastErr = err
				continue
			}
			sent++
		}
		return sent, lastErr
	}
	if !target.IP.IsMulticast() {
		return send()
	}

	total := 0
	var lastErr error
	for _, iface := range interfaces {
		if err := configureMulticast(conn, iface.ip); err != nil {
			lastErr = err
			continue
		}
		sent, err := send()
		total += sent
		if err != nil {
			lastErr = err
		}
	}
	if total > 0 {
		return total, nil
	}
	if err := configureMulticast(conn, [4]byte{}); err != nil {
		lastErr = err
	}
	sent, err := send()
	total += sent
	if err != nil {
		lastErr = err
	}
	return total, lastErr
}

type ssdpInterface struct {
	device net.Interface
	ip     [4]byte
}

type ssdpInterfaceCandidate struct {
	device net.Interface
	addrs  []net.Addr
}

func isUsableSSDPIPv4(ip net.IP) (net.IP, bool) {
	ip4 := ip.To4()
	if ip4 == nil || !ip4.IsGlobalUnicast() {
		return nil, false
	}
	return ip4, true
}

func selectSSDPInterfaces(candidates []ssdpInterfaceCandidate) []ssdpInterface {
	var private, other, virtual []ssdpInterface
	for _, candidate := range candidates {
		const required = net.FlagUp | net.FlagMulticast
		if candidate.device.Flags&required != required || candidate.device.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		var chosen net.IP
		for _, addr := range candidate.addrs {
			var raw net.IP
			switch a := addr.(type) {
			case *net.IPNet:
				raw = a.IP
			case *net.IPAddr:
				raw = a.IP
			default:
				continue
			}
			ip4, ok := isUsableSSDPIPv4(raw)
			if !ok {
				continue
			}
			if ip4.IsPrivate() {
				chosen = ip4
				break
			}
			if chosen == nil {
				chosen = ip4
			}
		}
		if chosen == nil {
			continue
		}
		entry := ssdpInterface{device: candidate.device, ip: [4]byte(chosen)}
		if netx.IsVirtualLANInterface(candidate.device.Name) {
			virtual = append(virtual, entry)
		} else if chosen.IsPrivate() {
			private = append(private, entry)
		} else {
			other = append(other, entry)
		}
	}
	// A VM or an external Hyper-V switch may expose the only usable LAN.
	if len(private)+len(other) == 0 {
		return virtual
	}
	return append(private, other...)
}

// listNetworkInterfaces and interfaceAddresses are seams so tests can simulate
// hosts with no usable LAN interface without touching the real network stack.
var (
	listNetworkInterfaces = net.Interfaces
	interfaceAddresses    = func(iface net.Interface) ([]net.Addr, error) { return iface.Addrs() }
)

// LAN interfaces retain their own multicast route when a VPN owns the default.
func ssdpInterfaces() []ssdpInterface {
	ifaces, _ := listNetworkInterfaces()
	candidates := make([]ssdpInterfaceCandidate, 0, len(ifaces))
	for _, iface := range ifaces {
		const required = net.FlagUp | net.FlagMulticast
		if iface.Flags&required != required || iface.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		addrs, _ := interfaceAddresses(iface)
		candidates = append(candidates, ssdpInterfaceCandidate{device: iface, addrs: addrs})
	}
	return selectSSDPInterfaces(candidates)
}

// HasUsableLANInterface reports whether the host has at least one up,
// multicast-capable IPv4 interface that SSDP discovery and announcements can
// use. The cast UI surfaces "未检测到可用局域网" when it returns false
// (APTV Ch. 9.1.1).
func HasUsableLANInterface() bool {
	return len(ssdpInterfaces()) > 0
}

// DiscoveryStateFor classifies one discovery attempt for the cast UI. A host
// without a usable LAN interface can never see a renderer, so NoLAN wins over
// the scan progress and empty results.
func DiscoveryStateFor(scanning bool, deviceCount int) DiscoveryState {
	if !HasUsableLANInterface() {
		return DiscoveryNoLAN
	}
	if scanning {
		return DiscoveryScanning
	}
	if deviceCount == 0 {
		return DiscoveryNotFound
	}
	return DiscoveryIdle
}

// Message returns the user-facing hint for a discovery state. States without a
// dedicated hint return an empty string.
func (s DiscoveryState) Message() string {
	switch s {
	case DiscoveryNoLAN:
		return "未检测到可用局域网"
	case DiscoveryScanning, DiscoverySearching:
		return "正在局域网搜索 UPnP / DLNA 投屏设备..."
	case DiscoveryNotFound:
		return "未发现局域网 DLNA 设备"
	default:
		return ""
	}
}

func configureMulticast(conn *net.UDPConn, ip [4]byte) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var optionErr error
	if err := raw.Control(func(fd uintptr) {
		optionErr = setMulticastInterface(fd, ip)
	}); err != nil {
		return err
	}
	return optionErr
}

func ssdpLocation(packet []byte) string {
	line, header, err := readSSDPPacket(packet)
	if err != nil {
		return ""
	}
	fields := splitHTTPStartLine(line)
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/1.") || fields[1] != "200" {
		return ""
	}
	// textproto.ReadMIMEHeader preserves trailing OWS, which is valid HTTP but
	// does not belong in the URL: an untrimmed LOCATION would be fetched as
	// ".../description.xml%20" and 404. ParseSSDPNotify already trims the same
	// header, so trimming here also keeps M-SEARCH responses and multicast
	// announcements deduplicated by an identical LOCATION. Only SP and HTAB are
	// OWS; a trailing NBSP is part of the value and is not stripped.
	return trimHTTPOWS(header.Get("Location"))
}

type ssdpPacketBuffer struct {
	input bytes.Reader
	buf   *bufio.Reader
}

var ssdpPacketBuffers = sync.Pool{New: func() any {
	buffer := new(ssdpPacketBuffer)
	buffer.buf = bufio.NewReader(&buffer.input)
	return buffer
}}

// trimHTTPOWS trims only the optional whitespace bytes SP and HTAB defined by
// RFC 9110 §5.6.3. strings.TrimSpace would also strip Unicode whitespace such
// as NBSP and the vertical tab / form feed, which are not OWS and must not be
// silently dropped from start-line tokens or headers such as MAN, ST and
// LOCATION.
func trimHTTPOWS(s string) string {
	return strings.Trim(s, " \t")
}

// splitHTTPStartLine splits an SSDP request or status line on ASCII SP and
// HTAB only. strings.Fields would also split on Unicode whitespace (NBSP and
// friends), accepting a malformed line whose tokens are separated by NBSP as
// well formed. Tokens are returned verbatim so callers can compare them
// case-sensitively.
func splitHTTPStartLine(line string) []string {
	line = trimHTTPOWS(line)
	return strings.FieldsFunc(line, func(r rune) bool {
		return r == ' ' || r == '\t'
	})
}

func readSSDPPacket(packet []byte) (string, textproto.MIMEHeader, error) {
	buffer := ssdpPacketBuffers.Get().(*ssdpPacketBuffer)
	buffer.input.Reset(packet)
	buffer.buf.Reset(&buffer.input)
	defer func() {
		buffer.input.Reset(nil)
		ssdpPacketBuffers.Put(buffer)
	}()
	reader := textproto.NewReader(buffer.buf)
	line, err := reader.ReadLine()
	if err != nil {
		return "", nil, err
	}
	header, err := reader.ReadMIMEHeader()
	return line, header, err
}

func fetchDescription(ctx context.Context, client *http.Client, location string) (*Device, error) {
	devices, err := fetchDescriptionsWithPolicy(ctx, client, location, nil)
	if err != nil {
		return nil, err
	}
	return &devices[0], nil
}

func fetchDescriptionsWithPolicy(ctx context.Context, client *http.Client, location string, allowed func(*url.URL) bool) ([]Device, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("UPnP description: HTTP %d", resp.StatusCode)
	}
	body, err := readXMLBody(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.Request != nil {
		location = resp.Request.URL.String()
	}
	return parseDeviceDescriptions(location, body, allowed)
}

// fetchDescriptionForPeer fetches an explicitly selected announcement and
// keeps all redirects pinned to that peer.
func fetchDescriptionForPeer(ctx context.Context, client *http.Client, location string, peer net.IP) (*Device, error) {
	if !isLANPeerHost(peer) {
		return nil, errors.New("UPnP description requires a LAN peer")
	}
	return fetchDiscoveredDescription(ctx, client, location, peer, peer.IsLoopback())
}

func fetchDiscoveredDescription(ctx context.Context, client *http.Client, location string, peer net.IP, allowLoopback bool) (*Device, error) {
	devices, err := fetchDiscoveredDescriptions(ctx, client, location, peer, allowLoopback)
	if err != nil {
		return nil, err
	}
	return &devices[0], nil
}

// fetchDiscoveredDescriptions fetches every renderer in one description.
//
// peer is the LAN host the discovery packet came from and is never nil for a
// candidate produced by a scan: the description, every redirect it leads to,
// and every control URL it publishes must all name that same host. A forged
// LOCATION or controlURL therefore cannot steer this host at an unrelated
// service.
func fetchDiscoveredDescriptions(ctx context.Context, client *http.Client, location string, peer net.IP, allowLoopback bool) ([]Device, error) {
	allowed := func(target *url.URL) bool {
		return isHTTPURL(target) && dlnaHostAllowed(target.Hostname(), allowLoopback) &&
			(peer == nil || isLANPeerURL(target, peer))
	}
	parsed, err := parseHTTPURL(location)
	if err != nil || !allowed(parsed) {
		return nil, errors.New("UPnP description points outside the LAN")
	}
	checked := withDLNARedirectCheck(client, allowed)
	return fetchDescriptionsWithPolicy(ctx, &checked, location, allowed)
}

var legacyDLNAIPv4 = regexp.MustCompile(`^(0x[0-9a-f]+|[0-9]+)(\.(0x[0-9a-f]+|[0-9]+)){0,3}$`)

var dlnaAWSIPv6IMDS = netip.MustParseAddr("fd00:ec2::254")

// dlnaHostAllowed permits native LAN addresses and mDNS names while applying
// the shared media host guard to other destinations, including IPv6 transition addresses.
func dlnaHostAllowed(host string, allowLoopback bool) bool {
	host = source.NormalizeMediaHost(host)
	if host == "" {
		return false
	}
	// Classify IP literals before DNS suffixes because IPv6 zones can end in .localhost or .local.
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap().WithZone("")
		if ip == dlnaAWSIPv6IMDS {
			return false
		}
		if ip.IsLoopback() {
			return allowLoopback
		}
		if ip.IsPrivate() {
			// A private transition address can still carry a restricted IPv4
			// host in an ISATAP interface ID (RFC 5214); apply the shared media
			// guard to that embedded address before trusting the prefix.
			if embedded, ok := dlnaISATAPEmbeddedIPv4(ip); ok {
				return !source.IsRestrictedMediaAddr(embedded)
			}
			return true
		}
		return !source.IsRestrictedMediaAddr(ip)
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return allowLoopback
	}
	if host == "local" || strings.HasSuffix(host, ".local") {
		return true
	}
	// A native resolver may interpret these spellings as IP literals.
	return !legacyDLNAIPv4.MatchString(host) && !source.IsRestrictedMediaHost(host)
}

// dlnaISATAPEmbeddedIPv4 returns the IPv4 address carried after an ISATAP
// interface marker (0000:5efe or 0200:5efe). The marker lives in the interface
// identifier, so any routing prefix, including a ULA, can carry a restricted
// IPv4 destination.
func dlnaISATAPEmbeddedIPv4(ip netip.Addr) (netip.Addr, bool) {
	if !ip.Is6() || ip.Is4In6() {
		return netip.Addr{}, false
	}
	b := ip.As16()
	if (b[8] != 0 && b[8] != 2) || b[9] != 0 || b[10] != 0x5e || b[11] != 0xfe {
		return netip.Addr{}, false
	}
	return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
}

func withDLNARedirectCheck(client *http.Client, allowed func(*url.URL) bool) http.Client {
	checked := *client
	checked.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// Description fetches and SOAP commands both stay on the original host.
		// Renderers may move an endpoint to another port on that host.
		if !allowed(req.URL) {
			return fmt.Errorf("UPnP redirect left the LAN: %s", req.URL.Redacted())
		}
		if !sameDLNAHost(via[0].URL.Hostname(), req.URL.Hostname()) {
			return fmt.Errorf("UPnP redirect changed hosts: %s", req.URL.Redacted())
		}
		if client.CheckRedirect != nil {
			return client.CheckRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return checked
}

func sameDLNAHost(a, b string) bool {
	if strings.EqualFold(a, b) {
		return true
	}
	ip := net.ParseIP(a)
	return ip != nil && ip.Equal(net.ParseIP(b))
}

// isLANPeerHost reports whether ip identifies a host on the local network:
// loopback, RFC 1918 private space, or an IPv4 link-local (APIPA) address.
// Multicast announcements from anywhere else are ignored by discovery.
func isLANPeerHost(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	return ip4.IsLoopback() || ip4.IsPrivate() || ip4.IsLinkLocalUnicast()
}

// isLANPeerLocation reports whether location is an HTTP(S) URL on the
// announcing peer's host.
func isLANPeerLocation(location string, peer net.IP) bool {
	parsed, err := parseHTTPURL(location)
	if err != nil {
		return false
	}
	return isLANPeerURL(parsed, peer)
}

// isLANPeerURL checks one request URL against the announcing peer. The
// announcement and every redirect it leads to must name the announcing peer's
// own address: another private or link-local host on the same LAN is still a
// different service and may not be substituted (spoofing a renderer's LOCATION
// must not redirect discovery to an unrelated host).
func isLANPeerURL(parsed *url.URL, peer net.IP) bool {
	if !isHTTPURL(parsed) {
		return false
	}
	peer4 := peer.To4()
	if peer4 == nil || !isLANPeerHost(peer4) {
		return false
	}
	target := net.ParseIP(parsed.Hostname())
	if target == nil || !isLANPeerHost(target) {
		return false
	}
	// net.IP.Equal normalizes IPv4-in-IPv6 forms, so ::ffff:192.168.1.20 and
	// 192.168.1.20 count as the same peer.
	return target.To4().Equal(peer4)
}

func readXMLBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxXMLSize+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxXMLSize {
		return nil, fmt.Errorf("UPnP XML exceeds %d bytes", maxXMLSize)
	}
	return body, nil
}
