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
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/ipv4"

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

// PeerLink is the verified network path to a discovered renderer: the address
// of the host that announced it and, on an RFC 3927 Auto-IP link, the local
// interface that received the announcement. Every SOAP control request built
// for the device is dialed to Addr instead of re-resolving the advertised
// hostname, so a DNS change after discovery (or a redirect) cannot move
// control at another host.
type PeerLink struct {
	// Addr is the address of the host that sent the announcement.
	Addr netip.Addr
	// Interface names the local interface that received the announcement. It
	// is retained for Auto-IP peers and private IPv4 peers whenever ingress
	// metadata identifies the announcing link.
	Interface string
	// InterfaceIndex is the OS interface index that received the announcement.
	InterfaceIndex int
	// LocalAddr is the local IPv4 address on Interface that shares the peer's
	// subnet, used to bind the source of a pinned dial. It stays unset when the
	// interface carries no address on that subnet, so the kernel selects the
	// source while the egress interface remains pinned.
	LocalAddr netip.Addr
	// AutoIP reports that the peer was reached through a local Auto-IP
	// interface, which grants the narrow RFC 3927 exemption.
	AutoIP bool
}

// IsValid reports whether the link carries a peer address.
func (p PeerLink) IsValid() bool { return p.Addr.IsValid() }

// AutoIPScoped reports whether the AUTO-IP exemption may be granted at all.
// The exemption requires the verified scope recorded when the announcement
// arrived: the ingress interface and its local Auto-IP address, which pin the
// connection to that DHCP-less link. A link-local address on its own proves
// nothing about which interface a dial would leave through, so it is never
// enough.
func (p PeerLink) AutoIPScoped() bool {
	return p.AutoIP && (p.Interface != "" || p.InterfaceIndex > 0) && p.LocalAddr.IsValid() && isAutoIPAddr(p.LocalAddr)
}

// peerIP returns the announced peer as a 4-byte net.IP, or nil.
func (p PeerLink) peerIP() net.IP {
	if !p.Addr.IsValid() {
		return nil
	}
	return net.IP(p.Addr.Unmap().AsSlice())
}

// dialHost formats the pinned address for net.Dial, keeping the ingress zone
// of a link-local IPv6 peer.
func (p PeerLink) dialHost() string {
	addr := p.Addr.Unmap()
	if addr.Is6() && addr.IsLinkLocalUnicast() && p.Interface != "" {
		addr = addr.WithZone(p.Interface)
	}
	return addr.String()
}

// dedupKey identifies one verified network path, including the ingress
// interface binding and local dial source, so two peers on different attached
// LANs with overlapping addresses never collapse or share a pooled transport.
func (p PeerLink) dedupKey() string {
	return p.Addr.String() + "|" + strconv.Itoa(p.InterfaceIndex) + "|" + p.Interface + "|" + p.LocalAddr.String() + "|" + strconv.FormatBool(p.AutoIP)
}

// peerPathKey identifies one (peer, ingress interface, AutoIP) path without
// multiplying discovery budget slots across same-subnet local source aliases.
func (p PeerLink) peerPathKey() string {
	return p.Addr.String() + "|" + strconv.Itoa(p.InterfaceIndex) + "|" + p.Interface + "|" + strconv.FormatBool(p.AutoIP)
}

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
	// Peer pins control and media requests to the host that announced this
	// renderer. Discovery fills it for every device; a hand-built Device leaves
	// it zero and keeps the plain URL-based behavior.
	Peer     PeerLink
	LastSeen time.Time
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

// withPeerPin returns ctx carrying the device's verified discovery peer, so
// every SOAP control request (and every redirect it follows) is dialed to that
// peer instead of resolving the advertised hostname again.
func (d Device) withPeerPin(ctx context.Context) context.Context {
	return withPeerLink(ctx, d.Peer)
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

// BuildSSDPNotifyPacket formats one NOTIFY * HTTP/1.1 announcement for the
// standard SSDP multicast group. Alive announcements carry CACHE-CONTROL,
// LOCATION and SERVER; byebye announcements carry only the mandatory header set.
func BuildSSDPNotifyPacket(kind SSDPAnnouncementKind, nt, usn, location, server string, maxAge time.Duration) []byte {
	return buildSSDPNotifyPacket(ssdpGroup, kind, nt, usn, location, server, maxAge)
}

// buildSSDPNotifyPacket formats one NOTIFY announcement addressed to host. A
// receiver configured with a non-default multicast SSDPAddr must announce on
// that group and spell it in HOST, otherwise M-SEARCH listeners bound to the
// configured group never see it.
func buildSSDPNotifyPacket(host string, kind SSDPAnnouncementKind, nt, usn, location, server string, maxAge time.Duration) []byte {
	if strings.TrimSpace(host) == "" {
		host = ssdpGroup
	}
	var b strings.Builder
	b.WriteString("NOTIFY * HTTP/1.1\r\nHOST: " + host + "\r\n")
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
		// control URLs still live inside that path. The check must look at the
		// escaped path: a terminal %2F decodes to "/" in Path, but it is part of
		// the last segment, not a separator, and treating it as one drops that
		// segment from every relative control URL.
		escaped := override.EscapedPath()
		baseIsPrefix = escaped != "" && !strings.HasSuffix(escaped, "/")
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
		// Filter by service type before touching the control URL. A description
		// can list unrelated services (ContentDirectory, ScheduledRecording,
		// vendor extensions) whose URLs are unresolvable or slow; resolving or
		// verifying them would let a renderer stall discovery for services the
		// receiver never uses.
		serviceType := strings.TrimSpace(service.Type)
		switch serviceType {
		case avTransportType, avTransport2Type, renderingControlType,
			renderingControl2Type, OpenHomePlaylistServiceType:
		default:
			continue
		}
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
		switch serviceType {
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
		// Path and RawPath must stay in sync: appending only to Path leaves a
		// stale RawPath that no longer encodes Path, so EscapedPath silently
		// falls back to Path and turns an encoded %2F into a path separator.
		if prefixed.RawPath != "" {
			prefixed.RawPath += "/"
		}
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
// no LAN interface is known. Ingress metadata is enabled before the join so
// every queued NOTIFY carries its kernel-reported interface.
var listenAnnouncementSocketForInterface = func(iface *net.Interface) (*net.UDPConn, error) {
	group, err := net.ResolveUDPAddr("udp4", ssdpGroup)
	if err != nil {
		return nil, err
	}
	return listenAnnouncementMulticastSocket(iface, group)
}

// ssdpAnnouncementListener is one multicast NOTIFY socket plus the LAN
// interface its group membership was joined on. known is false for a test hook
// or the kernel-chosen fallback, where the scan-wide Auto-IP policy applies
// because the ingress interface is not observable.
type ssdpAnnouncementListener struct {
	conn  *net.UDPConn
	iface ssdpInterface
	known bool
}

// listenAnnouncementListeners opens every announcement listener one scan uses.
// When a test replaces listenAnnouncementSocket it owns the whole set and gets
// exactly the one socket it returned. Otherwise the production default joins the
// group on each discovered interface and falls back to the kernel-chosen
// interface only when no listener could be opened, mirroring listenSSDP.
func listenAnnouncementListeners(interfaces []ssdpInterface) []ssdpAnnouncementListener {
	var listeners []ssdpAnnouncementListener
	add := func(conn *net.UDPConn, err error, iface ssdpInterface, known bool) {
		if conn == nil {
			return
		}
		if err != nil {
			_ = conn.Close()
			return
		}
		listeners = append(listeners, ssdpAnnouncementListener{conn: conn, iface: iface, known: known})
	}
	if announcements := listenAnnouncementSocket; announcements != nil {
		conn, err := announcements()
		add(conn, err, ssdpInterface{}, false)
		return listeners
	}
	for _, iface := range interfaces {
		conn, err := listenAnnouncementSocketForInterface(&iface.device)
		add(conn, err, iface, true)
	}
	if len(listeners) == 0 {
		conn, err := listenAnnouncementSocketForInterface(nil)
		add(conn, err, ssdpInterface{}, false)
	}
	return listeners
}

// listenAnnouncementSockets is the socket-only view of the announcement
// listeners, kept for callers that only need the opened sockets.
func listenAnnouncementSockets(interfaces []ssdpInterface) []*net.UDPConn {
	listeners := listenAnnouncementListeners(interfaces)
	conns := make([]*net.UDPConn, 0, len(listeners))
	for _, listener := range listeners {
		conns = append(conns, listener.conn)
	}
	return conns
}

// ssdpDatagramReader receives SSDP datagrams together with the kernel's
// per-packet ingress interface metadata. ipv4.PacketConn fills ControlMessage
// with ControlMessage.IfIndex when FlagInterface was requested; the plain UDP
// fallback reports no metadata, which withholds the Auto-IP exemption instead
// of guessing the interface from the source address.
type ssdpDatagramReader interface {
	ReadFrom(p []byte) (n int, cm *ipv4.ControlMessage, src net.Addr, err error)
	SetReadDeadline(t time.Time) error
	Close() error
}

// udpDatagramReader is the no-metadata fallback for kernels or platforms that
// reject IP_PKTINFO.
type udpDatagramReader struct{ conn *net.UDPConn }

func (r udpDatagramReader) ReadFrom(p []byte) (int, *ipv4.ControlMessage, net.Addr, error) {
	n, src, err := r.conn.ReadFromUDP(p)
	if src == nil {
		return n, nil, nil, err
	}
	return n, nil, src, err
}

func (r udpDatagramReader) SetReadDeadline(t time.Time) error { return r.conn.SetReadDeadline(t) }
func (r udpDatagramReader) Close() error                      { return r.conn.Close() }

// newSSDPDatagramReader is the seam tests replace to deliver synthetic ingress
// interface metadata. Production asks the kernel for the packet interface
// (IP_PKTINFO / IP_RECVIF via x/net/ipv4 on Unix, or Winsock IP_PKTINFO +
// WSARecvMsg on Windows); a kernel that refuses the option keeps the plain UDP
// reader, and the Auto-IP exemption then stays unavailable on that socket.
var newSSDPDatagramReader = func(conn *net.UDPConn) ssdpDatagramReader {
	if conn == nil {
		return nil
	}
	if reader, err := openPlatformIngressReader(conn); err == nil {
		return reader
	}
	return udpDatagramReader{conn: conn}
}

// discoveryScopeForIngress narrows a socket's packet-source policy to the
// interface that actually received this packet. Per-packet kernel ingress
// metadata is required unless fallback carries an OS-enforced receive scope;
// multicast group membership alone never establishes ingress on a multihomed
// host and never grants Auto-IP scope when ancillary data is missing.
func discoveryScopeForIngress(cm *ipv4.ControlMessage, fallback discoveryScope,
	interfaces []ssdpInterface) discoveryScope {
	if cm == nil || cm.IfIndex <= 0 {
		if fallback.osEnforcedScope {
			return fallback
		}
		return discoveryScope{}
	}
	for _, iface := range interfaces {
		if iface.device.Index == cm.IfIndex {
			return discoveryScope{
				known: true,
				iface: iface,
			}
		}
	}
	return discoveryScope{known: true, iface: ssdpInterface{device: net.Interface{Index: cm.IfIndex}}}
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
	// A scan that selected an Auto-IP interface may hear renderers on the same
	// DHCP-less link. The exemption is granted per packet from the ingress
	// interface metadata below; the search socket never applies a scan-wide
	// Auto-IP policy, because that would accept a link-local source arriving on
	// an unrelated interface of a multihomed host.
	if client == nil {
		client = remoteLANClient
		if allowLoopback {
			client = directLANClient
		}
	}
	searchDeadline := time.Now().Add(searchWindow)
	searchCtx, stopSearch := context.WithDeadline(scan, searchDeadline)
	defer stopSearch()
	_ = conn.SetDeadline(searchDeadline)

	// A multicast scan probes from dedicated sockets bound directly to each
	// source address. On macOS and FreeBSD, IP_MULTICAST_IF alone selects the
	// outgoing NIC but the kernel still uses the NIC's primary address as the
	// packet source, so a renderer on the Auto-IP link never sees the probe.
	// Binding the source address fixes the source and gives every probe its own
	// unicast reply path. A unicast target (loopback tests) keeps the wildcard
	// socket.
	var probes []msearchProbeSocket
	if target.IP.IsMulticast() {
		probes = openMSearchProbeSockets(interfaces)
		defer closeMSearchProbeSockets(probes)
		for _, probe := range probes {
			_ = probe.conn.SetDeadline(searchDeadline)
		}
	}
	// Enable per-packet ingress metadata (IP_PKTINFO / IP_RECVIF) BEFORE
	// transmitting M-SEARCH so replies that queue immediately on fast renderers
	// still carry kernel ingress interface metadata (notably on Darwin).
	searchReader := newSSDPDatagramReader(conn)
	probeReaders := make([]ssdpDatagramReader, len(probes))
	for i, probe := range probes {
		probeReaders[i] = newSSDPDatagramReader(probe.conn)
	}
	mx := min(5, max(1, int(searchWindow/time.Second)))
	var sent int
	var sendErr error
	if len(probes) > 0 {
		sent, sendErr = sendMSearchOnProbeSockets(probes, target, mx)
	} else {
		sent, sendErr = sendMSearch(conn, target, mx, interfaces)
	}
	if sent == 0 && sendErr != nil {
		// Every M-SEARCH packet failed while the scan was still live: report
		// the network error instead of masquerading as an empty successful scan.
		return devices, sendErr
	}

	locations := make(chan *discoveryCandidateEntry, maxDiscoveryLocations)
	sink := newDiscoveryLocationSink(scan, locations)
	var workers sync.WaitGroup
	var resultsMu sync.Mutex
	byID := make(map[string]Device)
	for range 8 {
		workers.Go(func() {
			for entry := range locations {
				for {
					if scan.Err() != nil {
						return
					}
					link, ok := sink.nextLink(entry)
					if !ok {
						break
					}
					foundDevices, err := fetchDiscoveredDescriptionsForLink(scan, client, entry.location, link, allowLoopback)
					if err == nil {
						sink.markSucceeded(entry)
						resultsMu.Lock()
						mergeDiscoveredDevices(byID, foundDevices)
						resultsMu.Unlock()
						break
					}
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
	if watchAnnouncements && searchCtx.Err() == nil {
		for _, listener := range listenAnnouncementListeners(interfaces) {
			// Multicast group membership alone cannot prove ingress on a
			// multihomed host (e.g. Linux IP_MULTICAST_ALL), so announcement
			// sockets never grant Auto-IP scope from fallback membership:
			// per-packet ingress metadata (IP_PKTINFO / IP_RECVIF) decides.
			reader := newSSDPDatagramReader(listener.conn)
			producers.Go(func() {
				readSSDPAnnouncements(searchCtx, reader,
					discoveryScope{}, sink, allowLoopback, interfaces)
			})
		}
	}

	// Read replies from the wildcard socket and every source-bound probe
	// socket: a renderer answers the exact source address that sent the probe,
	// so the reply arrives only on that probe's socket.
	var searchReaders sync.WaitGroup
	searchReaders.Go(func() {
		readSearchResponses(searchCtx, searchReader, sink, allowLoopback, interfaces)
	})
	for i, reader := range probeReaders {
		probe := probes[i]
		searchReaders.Go(func() {
			readSearchResponsesForProbe(searchCtx, reader, probe, sink, allowLoopback, interfaces)
		})
	}
	searchReaders.Wait()
	stopSearch()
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

// mergeDiscoveredDevices admits new IDs up to the scan budget and collapses
// verified duplicates for one UDN to a deterministic entry keyed by location.
// When duplicate results match on UDN, location, and peer IP, a result with a
// verified ingress interface scope always wins over an unscoped one so later
// SOAP control calls keep the interface pin regardless of worker completion
// order.
func mergeDiscoveredDevices(byID map[string]Device, devices []Device) {
	for _, device := range devices {
		existing, found := byID[device.ID]
		if found {
			if device.Location < existing.Location {
				byID[device.ID] = device
			} else if device.Location == existing.Location && peerLinkMoreScoped(device.Peer, existing.Peer) {
				byID[device.ID] = device
			}
			continue
		}
		if len(byID) < maxDiscoveredDevices {
			byID[device.ID] = device
		}
	}
}

func samePeerIP(a, b PeerLink) bool {
	if !a.Addr.IsValid() || !b.Addr.IsValid() {
		return false
	}
	return a.Addr.Unmap().WithZone("") == b.Addr.Unmap().WithZone("")
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	default:
		return -1
	}
}

// peerLinkMoreScoped reports whether candidate carries a stronger verified
// ingress interface pin than existing for the same peer IP.
func peerLinkMoreScoped(candidate, existing PeerLink) bool {
	if !samePeerIP(candidate, existing) {
		return false
	}
	if cmp := compareBool(candidate.AutoIPScoped(), existing.AutoIPScoped()); cmp != 0 {
		return cmp > 0
	}
	if cmp := compareBool(candidate.AutoIP, existing.AutoIP); cmp != 0 {
		return cmp > 0
	}
	candScoped := candidate.InterfaceIndex > 0 || candidate.Interface != ""
	existScoped := existing.InterfaceIndex > 0 || existing.Interface != ""
	if cmp := compareBool(candScoped, existScoped); cmp != 0 {
		return cmp > 0
	}
	if cmp := compareBool(candidate.InterfaceIndex > 0, existing.InterfaceIndex > 0); cmp != 0 {
		return cmp > 0
	}
	if cmp := compareBool(candidate.Interface != "", existing.Interface != ""); cmp != 0 {
		return cmp > 0
	}
	if cmp := compareBool(candidate.LocalAddr.IsValid(), existing.LocalAddr.IsValid()); cmp != 0 {
		return cmp > 0
	}
	return candidate.dedupKey() < existing.dedupKey()
}

// maxDiscoveryLocations bounds how many distinct (location, peer, interface)
// candidates one scan fetches, from M-SEARCH responses and multicast
// announcements together.
const maxDiscoveryLocations = 256

// maxCandidateSourceAlternatives bounds how many distinct LocalAddr source
// alternatives one candidate retains for fallback dialing.
const maxCandidateSourceAlternatives = maxMSearchProbeSourcesPerInterface

// discoveryCandidate is one description URL found during a scan. link is the
// verified network path the packet arrived on: the LAN host that sent it, plus
// the ingress interface scope when verified. Every candidate carries it,
// so the description fetch and its control URLs stay pinned to a host that
// actually announced itself on this LAN, and two peers that advertise the same
// LOCATION are fetched and verified independently.
type discoveryCandidate struct {
	location string
	link     PeerLink
	// probeInterfaceIndex and probeInterfaceName distinguish probe NICs when
	// kernel ingress metadata is unavailable (so link leaves Interface and
	// InterfaceIndex unset). They are used only for discovery budget grouping
	// so overlapping private LANs on separate NICs do not collapse into one
	// entry while same-NIC IPv4 aliases still share a single budget slot.
	probeInterfaceIndex int
	probeInterfaceName  string
}

// budgetKey scopes a candidate budget slot to (location URL, peer address,
// ingress or probe interface, AutoIP) without multiplying slots across local
// IPv4 aliases on the same interface. An unverified sender that advertises a
// hostname LOCATION still gets its own slot separate from the real renderer.
func (c discoveryCandidate) budgetKey() string {
	return c.location + "\x00" + c.link.peerPathKey() + "|" + strconv.Itoa(c.probeInterfaceIndex) + "|" + c.probeInterfaceName
}

// discoveryCandidateEntry aggregates distinct LocalAddr dial alternatives for
// one budgeted (location, peer, interface) candidate. All mutable fields are
// guarded by the owning discoveryLocationSink's mutex.
type discoveryCandidateEntry struct {
	location  string
	links     []PeerLink
	seenLinks map[string]struct{}
	nextIdx   int
	queued    bool
	succeeded bool
}

// discoveryLocationSink deduplicates description URLs produced by the M-SEARCH
// read loops and multicast announcement listeners, budgeting distinct peers and
// locations while retaining bounded source alternatives for dialing.
type discoveryLocationSink struct {
	ctx       context.Context
	locations chan<- *discoveryCandidateEntry
	mu        sync.Mutex
	entries   map[string]*discoveryCandidateEntry
}

func newDiscoveryLocationSink(ctx context.Context, locations chan<- *discoveryCandidateEntry) *discoveryLocationSink {
	return &discoveryLocationSink{
		ctx:       ctx,
		locations: locations,
		entries:   make(map[string]*discoveryCandidateEntry),
	}
}

// offer registers one candidate and reports whether the reader should keep
// reading. Replies from the same (location, peer, interface) across multiple
// local IPv4 aliases share one budget slot while retaining distinct LocalAddr
// alternatives up to maxCandidateSourceAlternatives so alias duplicates never
// starve other renderers. Once maxDiscoveryLocations distinct entries are
// admitted, unseen candidates are dropped silently while offer still returns
// true (until ctx ends) so later source aliases can still reach existing
// entries.
func (s *discoveryLocationSink) offer(candidate discoveryCandidate) bool {
	bkey := candidate.budgetKey()
	lkey := candidate.link.dedupKey()

	s.mu.Lock()
	entry, exists := s.entries[bkey]
	needSend := false
	if !exists {
		if len(s.entries) >= maxDiscoveryLocations {
			s.mu.Unlock()
			return s.ctx.Err() == nil
		}
		entry = &discoveryCandidateEntry{
			location:  candidate.location,
			links:     []PeerLink{candidate.link},
			seenLinks: map[string]struct{}{lkey: {}},
			queued:    true,
		}
		s.entries[bkey] = entry
		needSend = true
	} else if !entry.succeeded {
		if _, dup := entry.seenLinks[lkey]; !dup && len(entry.links) < maxCandidateSourceAlternatives {
			entry.seenLinks[lkey] = struct{}{}
			entry.links = append(entry.links, candidate.link)
			if !entry.queued {
				entry.queued = true
				needSend = true
			}
		}
	}
	s.mu.Unlock()

	if !needSend {
		return s.ctx.Err() == nil
	}
	select {
	case s.locations <- entry:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *discoveryLocationSink) nextLink(entry *discoveryCandidateEntry) (PeerLink, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry.succeeded || entry.nextIdx >= len(entry.links) {
		entry.queued = false
		return PeerLink{}, false
	}
	link := entry.links[entry.nextIdx]
	entry.nextIdx++
	return link, true
}

func (s *discoveryLocationSink) markSucceeded(entry *discoveryCandidateEntry) {
	s.mu.Lock()
	entry.succeeded = true
	entry.queued = false
	s.mu.Unlock()
}

// discoveryScope is the packet-source policy of one discovery socket. A known
// interface confines the Auto-IP exemption to packets that actually arrived
// on a link with a local Auto-IP address. Without per-packet ingress metadata,
// fallback is only honored when osEnforcedScope is true.
type discoveryScope struct {
	iface           ssdpInterface
	known           bool
	osEnforcedScope bool
}

func (s discoveryScope) peerAllowed(peer net.IP, allowLoopback bool) bool {
	if addr, ok := autoIPFromIP(peer); ok {
		return s.known && s.iface.autoIPLocalAddr(addr).IsValid()
	}
	return discoveryPeerAllowed(peer, allowLoopback, false)
}

// peerLinkFor builds the verified path for one packet source. An Auto-IP peer
// carries the verified ingress interface and its local address, so the pinned
// dial binds to the same DHCP-less link. A private IPv4 peer also retains its
// known ingress interface (and local address) so overlapping RFC 1918 LANs do
// not dial the wrong link or share a pooled transport, while keeping the
// Auto-IP exemption strictly separate.
func peerLinkFor(peer net.IP, scope discoveryScope) PeerLink {
	return peerLinkForProbe(peer, scope, msearchProbeSocket{})
}

func peerLinkForProbe(peer net.IP, scope discoveryScope, probe msearchProbeSocket) PeerLink {
	addr, ok := netip.AddrFromSlice(peer.To4())
	if !ok {
		return PeerLink{}
	}
	link := PeerLink{Addr: addr.Unmap()}
	if isAutoIPAddr(link.Addr) {
		if !scope.known {
			return link
		}
		local := scope.iface.autoIPLocalAddr(link.Addr)
		if !local.IsValid() {
			return link
		}
		link.AutoIP = true
		link.Interface = scope.iface.device.Name
		link.InterfaceIndex = scope.iface.device.Index
		link.LocalAddr = local
		return link
	}
	var hint netip.Addr
	if probe.source != [4]byte{} {
		hint = netip.AddrFrom4(probe.source)
	}
	if link.Addr.Is4() && link.Addr.IsPrivate() {
		if scope.known && (scope.iface.device.Index > 0 || scope.iface.device.Name != "") {
			link.Interface = scope.iface.device.Name
			link.InterfaceIndex = scope.iface.device.Index
			if localAddr, ok := scope.iface.localAddrForPeerWithHint(link.Addr, hint); ok {
				link.LocalAddr = localAddr
			}
		} else if !scope.known && hint.IsValid() {
			// When per-packet ingress metadata is unavailable (and the socket
			// does not have an OS-enforced receive interface binding), binding
			// the UDP socket to probe.source establishes the packet's local
			// destination IP rather than verified ingress on a multihomed host
			// with overlapping private subnets. Retain only LocalAddr as the
			// source hint and leave the egress interface pin unset.
			if localAddr, ok := probe.iface.localAddrForPeerWithHint(link.Addr, hint); ok && localAddr == hint {
				link.LocalAddr = localAddr
			}
		}
	}
	return link
}

// autoIPLocalAddr selects the most specific matching Auto-IP source. Auto-IP
// peers are on-link across the RFC 3927 /16, so a usable local address is also
// sufficient when there is no more specific match.
func (iface ssdpInterface) autoIPLocalAddr(peer netip.Addr) netip.Addr {
	var fallback netip.Addr
	if preferred := netip.AddrFrom4(iface.ip); isAutoIPAddr(preferred) {
		fallback = preferred
	}
	var best netip.Prefix
	for _, local := range iface.locals {
		if !local.IsValid() || !isAutoIPAddr(local.Addr()) {
			continue
		}
		if !fallback.IsValid() {
			fallback = local.Addr()
		}
		if local.Contains(peer) && (!best.IsValid() || local.Bits() > best.Bits()) {
			best = local
		}
	}
	if best.IsValid() {
		return best.Addr()
	}
	return fallback
}

// localAddrForPeer returns the local IPv4 address of iface whose subnet is the
// most specific (longest-prefix) match for peer. Binding it as the dial source
// keeps a multi-homed host from answering a renderer from the interface's
// preferred address on an unrelated or broader attached subnet: the renderer
// may have no return route to that source. When no matching prefix can be
// established (including interfaces without prefix info), the source is left
// unset so the kernel picks one while the dial still egresses through the
// pinned interface.
func (iface ssdpInterface) localAddrForPeer(peer netip.Addr) (netip.Addr, bool) {
	return iface.localAddrForPeerWithHint(peer, netip.Addr{})
}

func (iface ssdpInterface) localAddrForPeerWithHint(peer, hint netip.Addr) (netip.Addr, bool) {
	if len(iface.locals) > 0 {
		var best netip.Prefix
		for _, local := range iface.locals {
			if !local.IsValid() || !local.Contains(peer) {
				continue
			}
			if !best.IsValid() || local.Bits() > best.Bits() ||
				(local.Bits() == best.Bits() && hint.IsValid() && local.Addr() == hint) {
				best = local
			}
		}
		if best.IsValid() {
			return best.Addr(), true
		}
		return netip.Addr{}, false
	}
	preferred := netip.AddrFrom4(iface.ip)
	if iface.ip == [4]byte{} || preferred.IsLoopback() {
		return netip.Addr{}, false
	}
	if len(iface.prefixes) > 0 {
		var best netip.Prefix
		for _, prefix := range iface.prefixes {
			if !prefix.IsValid() || !prefix.Contains(peer) {
				continue
			}
			if !best.IsValid() || prefix.Bits() > best.Bits() {
				best = prefix
			}
		}
		if best.IsValid() && best.Contains(preferred) {
			return preferred, true
		}
	}
	return netip.Addr{}, false
}

// readSSDPAnnouncements reads multicast NOTIFY packets from reader until the
// scan context ends (which closes the socket). Only ssdp:alive announcements
// from a LAN peer whose LOCATION names that same peer are forwarded, so an
// off-LAN or spoofed announcement cannot steer discovery at an arbitrary host.
// fallback is the listener's own scope when the kernel reports no ingress
// interface; a matching per-packet ingress interface overrides it.
func readSSDPAnnouncements(ctx context.Context, reader ssdpDatagramReader, fallback discoveryScope,
	sink *discoveryLocationSink, allowLoopback bool, interfaces []ssdpInterface) {
	if reader == nil {
		return
	}
	defer reader.Close()
	if ctx.Err() != nil {
		return
	}
	stop := context.AfterFunc(ctx, func() { _ = reader.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = reader.SetReadDeadline(deadline)
	}
	packet := make([]byte, 65535)
	for {
		n, control, from, err := reader.ReadFrom(packet)
		if err != nil {
			if errors.Is(err, errDatagramTruncated) {
				continue
			}
			return
		}
		fromUDP, ok := from.(*net.UDPAddr)
		if !ok || fromUDP == nil {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		announcement, ok := ParseSSDPNotify(packet[:n])
		if !ok || announcement.Kind != SSDPAlive || strings.TrimSpace(announcement.Location) == "" {
			continue
		}
		scope := discoveryScopeForIngress(control, fallback, interfaces)
		if !scope.peerAllowed(fromUDP.IP, allowLoopback) || !isLANPeerLocation(announcement.Location, fromUDP.IP) {
			continue
		}
		link := peerLinkFor(fromUDP.IP, scope)
		if !sink.offer(discoveryCandidate{location: announcement.Location, link: link}) {
			return
		}
	}
}

// readSearchResponses reads M-SEARCH responses (and ssdp:alive announcements
// some renderers send on the search socket) from one discovery socket until the
// search context ends or the socket closes. Every socket a scan sent probes
// from runs one reader, so a unicast reply is accepted on the exact source
// address the renderer answered.
func readSearchResponses(ctx context.Context, reader ssdpDatagramReader, sink *discoveryLocationSink,
	allowLoopback bool, interfaces []ssdpInterface) {
	readSearchResponsesForProbe(ctx, reader, msearchProbeSocket{}, sink, allowLoopback, interfaces)
}

func readSearchResponsesForProbe(ctx context.Context, reader ssdpDatagramReader, probe msearchProbeSocket, sink *discoveryLocationSink,
	allowLoopback bool, interfaces []ssdpInterface) {
	if reader == nil {
		return
	}
	defer reader.Close()
	if ctx.Err() != nil {
		return
	}
	stop := context.AfterFunc(ctx, func() { _ = reader.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = reader.SetReadDeadline(deadline)
	}
	packet := make([]byte, 65535)
	for {
		n, control, from, err := reader.ReadFrom(packet)
		if err != nil {
			if errors.Is(err, errDatagramTruncated) {
				continue
			}
			return
		}
		fromUDP, ok := from.(*net.UDPAddr)
		if !ok || fromUDP == nil {
			continue
		}
		if ctx.Err() != nil {
			return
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
		// Validate both packet types against the generic host rule before the
		// sink deduplicates by (location, peer, interface). A hostname LOCATION
		// is only a candidate here: the description worker proves through the
		// bounded resolver that it names the announcing peer.
		scope := discoveryScopeForIngress(control, discoveryScope{}, interfaces)
		if !scope.peerAllowed(fromUDP.IP, allowLoopback) || !isLANPeerLocation(location, fromUDP.IP) {
			continue
		}
		link := peerLinkForProbe(fromUDP.IP, scope, probe)
		cand := discoveryCandidate{location: location, link: link}
		if link.InterfaceIndex == 0 && link.Interface == "" {
			cand.probeInterfaceIndex = probe.iface.device.Index
			cand.probeInterfaceName = probe.iface.device.Name
		}
		if !sink.offer(cand) {
			return
		}
	}
}

// msearchProbeSet is the socket surface used to emit one M-SEARCH probe set.
// Production writes through the live discovery socket and configures its
// multicast egress; tests replace both hooks to observe which local sources a
// scan probes from.
type msearchProbeSet struct {
	write     func([]byte, *net.UDPAddr) (int, error)
	configure func([4]byte) error
}

// sendMSearch broadcasts the discovery packets and reports how many were sent
// along with the last send error. Zero sent packets plus an error means
// discovery could not reach the network at all.
func sendMSearch(conn *net.UDPConn, target *net.UDPAddr, mx int, interfaces []ssdpInterface) (int, error) {
	return sendMSearchVia(msearchProbeSet{
		write:     conn.WriteToUDP,
		configure: func(ip [4]byte) error { return configureMulticast(conn, ip) },
	}, target, mx, interfaces)
}

// sendMSearchVia emits the discovery probe sets through probes. A multicast
// target is probed once from every local source of every selected interface
// (see msearchProbeSources); a unicast target (loopback tests) needs one send.
// A source that cannot be configured is skipped, so a failure on an auxiliary
// Auto-IP source never discards probes already sent from the preferred source.
// msearchPackets returns the discovery probe packets sent once per source.
func msearchPackets(mx int) [][]byte {
	const userAgent = "binggantv/1.0 UPnP/1.0"
	return [][]byte{
		BuildMSearchPacket(avTransportType, mx, userAgent),
		BuildMSearchPacket(mediaRendererType, mx, userAgent),
		BuildMSearchPacket(OpenHomePlaylistServiceType, mx, userAgent),
		BuildMSearchPacket(openHomeMediaRendererType, mx, userAgent),
	}
}

func sendMSearchVia(probes msearchProbeSet, target *net.UDPAddr, mx int, interfaces []ssdpInterface) (int, error) {
	packets := msearchPackets(mx)
	send := func() (int, error) {
		sent := 0
		var lastErr error
		for _, packet := range packets {
			if _, err := probes.write(packet, target); err != nil {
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
		for _, source := range msearchProbeSources(iface) {
			if err := probes.configure(source); err != nil {
				lastErr = err
				continue
			}
			sent, err := send()
			total += sent
			if err != nil {
				lastErr = err
			}
		}
	}
	if total > 0 {
		return total, nil
	}
	if err := probes.configure([4]byte{}); err != nil {
		lastErr = err
	}
	sent, err := send()
	total += sent
	if err != nil {
		lastErr = err
	}
	return total, lastErr
}

const (
	// maxMSearchProbeSourcesPerInterface caps how many distinct local IPv4
	// sources one NIC probes from so a host with dozens of virtual aliases
	// cannot exhaust UDP sockets or flood the LAN with M-SEARCH bursts.
	maxMSearchProbeSourcesPerInterface = 16
	// maxMSearchProbeSockets caps total dedicated source-bound M-SEARCH
	// sockets opened across all interfaces during one discovery scan.
	maxMSearchProbeSockets = 32
)

// msearchProbeSocket is one receive-enabled UDP socket bound directly to a
// specific probe source address. Binding the source address (rather than only
// selecting it with IP_MULTICAST_IF on a wildcard socket) is what makes the
// kernel transmit the M-SEARCH from that exact address on macOS and FreeBSD,
// where the interface-selection option alone still uses the NIC's primary
// address. It also gives each source its own unicast reply path, so a renderer
// that answers a secondary-subnet or Auto-IP probe is heard on the socket that
// sent it.
type msearchProbeSocket struct {
	conn   *net.UDPConn
	source [4]byte
	iface  ssdpInterface
}

// listenMSearchProbeSocket opens one dedicated receive-enabled probe socket
// bound to source and selects source as the multicast egress. Tests replace it
// to observe which local sources a scan binds.
var listenMSearchProbeSocket = func(source [4]byte) (*net.UDPConn, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IP(source[:])})
	if err != nil {
		return nil, err
	}
	if err := configureMulticast(conn, source); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// writeMSearchProbePacket transmits one M-SEARCH packet from a source-bound
// probe socket. Tests replace it to observe probes without real multicast I/O.
var writeMSearchProbePacket = func(probe msearchProbeSocket, packet []byte, target *net.UDPAddr) (int, error) {
	return probe.conn.WriteToUDP(packet, target)
}

// openMSearchProbeSockets opens one dedicated socket for every distinct probe
// source of every selected interface (round-robin across interfaces up to
// maxMSearchProbeSockets so no single NIC with many aliases crowds out others).
// A source whose socket cannot be opened is skipped, so one unusable alias
// never takes the remaining probes down with it; when none can be opened the
// caller falls back to the wildcard discovery socket.
func openMSearchProbeSockets(interfaces []ssdpInterface) []msearchProbeSocket {
	perIface := make([][][4]byte, len(interfaces))
	maxRounds := 0
	for i, iface := range interfaces {
		perIface[i] = msearchProbeSources(iface)
		if len(perIface[i]) > maxRounds {
			maxRounds = len(perIface[i])
		}
	}
	var sockets []msearchProbeSocket
	seen := make(map[[4]byte]struct{})
	for round := 0; round < maxRounds && len(sockets) < maxMSearchProbeSockets; round++ {
		for i, iface := range interfaces {
			if len(sockets) >= maxMSearchProbeSockets {
				break
			}
			if round >= len(perIface[i]) {
				continue
			}
			source := perIface[i][round]
			if _, duplicate := seen[source]; duplicate {
				continue
			}
			seen[source] = struct{}{}
			conn, err := listenMSearchProbeSocket(source)
			if err != nil || conn == nil {
				continue
			}
			sockets = append(sockets, msearchProbeSocket{conn: conn, source: source, iface: iface})
		}
	}
	return sockets
}

// closeMSearchProbeSockets closes every probe socket.
func closeMSearchProbeSockets(sockets []msearchProbeSocket) {
	for _, socket := range sockets {
		_ = socket.conn.Close()
	}
}

// sendMSearchOnProbeSockets emits one probe set through each source-bound
// socket and reports how many packets were sent along with the last send error.
func sendMSearchOnProbeSockets(sockets []msearchProbeSocket, target *net.UDPAddr, mx int) (int, error) {
	packets := msearchPackets(mx)
	sent := 0
	var lastErr error
	for _, socket := range sockets {
		for _, packet := range packets {
			if _, err := writeMSearchProbePacket(socket, packet, target); err != nil {
				lastErr = err
				continue
			}
			sent++
		}
	}
	return sent, lastErr
}

// msearchProbeSources returns the distinct usable local IPv4 sources an SSDP
// interface must probe from, preferred address first, bounded to
// maxMSearchProbeSourcesPerInterface. A single NIC can carry multiple
// configured IPv4 subnets (e.g. a primary and secondary private subnet) as well
// as an RFC 3927 Auto-IP alias. Renderers on a secondary subnet with no return
// route to the preferred subnet never answer a probe sent from the primary
// address, so each distinct subnet and usable address gets its own probe set
// (with one source per distinct subnet prioritized before extra aliases on the
// same subnet). Duplicate sources are sent once.
func msearchProbeSources(iface ssdpInterface) [][4]byte {
	sources := make([][4]byte, 0, min(1+len(iface.locals)+len(iface.addrs), maxMSearchProbeSourcesPerInterface))
	seenSubnets := make(map[netip.Prefix]struct{}, len(iface.locals))
	addSource := func(raw [4]byte) bool {
		if raw == [4]byte{} || len(sources) >= maxMSearchProbeSourcesPerInterface {
			return false
		}
		if slices.Contains(sources, raw) {
			return false
		}
		sources = append(sources, raw)
		return true
	}
	if iface.ip != [4]byte{} {
		addSource(iface.ip)
		preferred := netip.AddrFrom4(iface.ip)
		for _, local := range iface.locals {
			if local.IsValid() && local.Addr().Unmap() == preferred {
				seenSubnets[local.Masked()] = struct{}{}
			}
		}
	}
	// Pass 1: ensure one usable address per distinct configured subnet is added
	// first so extra aliases on one subnet cannot crowd out secondary subnets.
	for _, local := range iface.locals {
		if len(sources) >= maxMSearchProbeSourcesPerInterface {
			break
		}
		if !local.IsValid() {
			continue
		}
		addr := local.Addr().Unmap()
		if !addr.Is4() {
			continue
		}
		if _, ok := isUsableSSDPIPv4(net.IP(addr.AsSlice())); !ok {
			continue
		}
		subnet := local.Masked()
		if _, covered := seenSubnets[subnet]; covered {
			continue
		}
		if addSource(addr.As4()) {
			seenSubnets[subnet] = struct{}{}
		}
	}
	// Pass 2: include any remaining distinct usable IPv4 addresses on already
	// covered subnets up to the per-interface cap.
	for _, local := range iface.locals {
		if len(sources) >= maxMSearchProbeSourcesPerInterface {
			break
		}
		if !local.IsValid() {
			continue
		}
		addr := local.Addr().Unmap()
		if !addr.Is4() {
			continue
		}
		if _, ok := isUsableSSDPIPv4(net.IP(addr.AsSlice())); !ok {
			continue
		}
		addSource(addr.As4())
	}
	// Pass 3: include any usable maskless IPv4 addresses (*net.IPAddr) seen on
	// the interface.
	for _, raw := range iface.addrs {
		if len(sources) >= maxMSearchProbeSourcesPerInterface {
			break
		}
		if _, ok := isUsableSSDPIPv4(net.IP(raw[:])); !ok {
			continue
		}
		addSource(raw)
	}
	return sources
}

type ssdpInterface struct {
	device   net.Interface
	ip       [4]byte
	prefixes []netip.Prefix
	// locals are the interface's IPv4 addresses paired with their prefix
	// lengths, host bits preserved. A pinned dial uses the one whose subnet
	// contains the peer, because the preferred ip may belong to a different
	// subnet on a multi-homed NIC.
	locals []netip.Prefix
	// addrs records every usable IPv4 address seen on the interface, including
	// maskless *net.IPAddr entries that cannot participate in prefix matching.
	addrs [][4]byte
}

type ssdpInterfaceCandidate struct {
	device net.Interface
	addrs  []net.Addr
}

// Auto-IP (RFC 3927) puts IPv4 link-local addresses on a network without a
// DHCP server. The usable host range excludes the reserved first and last /24
// and the cloud metadata endpoint, which several providers place inside this
// /16. The exemption applies only to packets received on a link with a local
// Auto-IP address.
var (
	autoIPPrefix        = netip.MustParsePrefix("169.254.0.0/16")
	autoIPReservedFirst = netip.MustParsePrefix("169.254.0.0/24")
	autoIPReservedLast  = netip.MustParsePrefix("169.254.255.0/24")
	autoIPMetadata      = netip.MustParseAddr("169.254.169.254")
)

// isAutoIPAddr reports whether addr is a usable RFC 3927 Auto-IP host address,
// 169.254.1.0 through 169.254.254.255. The cloud metadata endpoint and the two
// reserved /24 ranges are never Auto-IP renderers.
func isAutoIPAddr(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	if !addr.Is4() || !autoIPPrefix.Contains(addr) {
		return false
	}
	return !autoIPReservedFirst.Contains(addr) && !autoIPReservedLast.Contains(addr) && addr != autoIPMetadata
}

// autoIPFromIP converts ip to a usable Auto-IP address.
func autoIPFromIP(ip net.IP) (netip.Addr, bool) {
	addr, ok := netip.AddrFromSlice(ip.To4())
	if !ok || !isAutoIPAddr(addr) {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// discoveryAllowsAutoIP reports whether this scan selected an interface that
// actually carries an Auto-IP address. That is the condition that confines the
// link-local exemption to a DHCP-less network instead of opening it globally.
func discoveryAllowsAutoIP(interfaces []ssdpInterface) bool {
	return slices.ContainsFunc(interfaces, func(iface ssdpInterface) bool {
		return iface.autoIPLocalAddr(netip.Addr{}).IsValid()
	})
}

// discoveryPeerAllowed is the packet-source policy for one discovery scan. An
// Auto-IP sender is accepted only when the scan selected an Auto-IP interface;
// every other sender keeps the general DLNA host rule, which continues to
// reject the cloud metadata endpoint and the reserved /24 ranges.
func discoveryPeerAllowed(peer net.IP, allowLoopback, allowAutoIP bool) bool {
	ip4 := peer.To4()
	if ip4 == nil {
		return false
	}
	if _, auto := autoIPFromIP(ip4); auto {
		return allowAutoIP
	}
	return dlnaHostAllowed(ip4.String(), allowLoopback)
}

func isUsableSSDPIPv4(ip net.IP) (net.IP, bool) {
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, false
	}
	if ip4.IsGlobalUnicast() {
		return ip4, true
	}
	// A host with no DHCP lease still has a working link-local LAN; discovery
	// must use its Auto-IP interface instead of reporting no usable LAN.
	if _, auto := autoIPFromIP(ip4); auto {
		return ip4, true
	}
	return nil, false
}

func selectSSDPInterfaces(candidates []ssdpInterfaceCandidate) []ssdpInterface {
	var private, other, autoIP, virtual []ssdpInterface
	for _, candidate := range candidates {
		const required = net.FlagUp | net.FlagMulticast
		if candidate.device.Flags&required != required || candidate.device.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		var chosen net.IP
		var prefixes, locals []netip.Prefix
		var addrs [][4]byte
		for _, addr := range candidate.addrs {
			var raw net.IP
			var mask net.IPMask
			switch a := addr.(type) {
			case *net.IPNet:
				raw = a.IP
				mask = a.Mask
			case *net.IPAddr:
				raw = a.IP
			default:
				continue
			}
			ip4, ok := isUsableSSDPIPv4(raw)
			if !ok {
				continue
			}
			ones, bits := mask.Size()
			local := netip.AddrFrom4([4]byte(ip4))
			addr4 := local.As4()
			if !slices.Contains(addrs, addr4) {
				addrs = append(addrs, addr4)
			}
			if (bits != 32 || ones == 0) && isAutoIPAddr(local) {
				ones, bits = autoIPPrefix.Bits(), 32
			}
			if bits == 32 && ones > 0 {
				prefix := netip.PrefixFrom(local, ones)
				prefixes = append(prefixes, prefix.Masked())
				locals = append(locals, prefix)
			}
			if ip4.IsPrivate() && (chosen == nil || !chosen.IsPrivate()) {
				chosen = ip4
			} else if chosen == nil {
				chosen = ip4
			}
		}
		if chosen == nil {
			continue
		}
		entry := ssdpInterface{device: candidate.device, ip: [4]byte(chosen), prefixes: prefixes, locals: locals, addrs: addrs}
		switch {
		case netx.IsVirtualLANInterface(candidate.device.Name):
			virtual = append(virtual, entry)
		case chosen.IsPrivate():
			private = append(private, entry)
		case isAutoIPAddr(netip.AddrFrom4([4]byte(chosen))):
			autoIP = append(autoIP, entry)
		default:
			other = append(other, entry)
		}
	}
	// A VM or an external Hyper-V switch may expose the only usable LAN.
	if len(private)+len(other)+len(autoIP) == 0 {
		return virtual
	}
	// Auto-IP is a fallback: prefer configured LAN addresses, but never drop an
	// interface that is the only way to reach renderers on a DHCP-less link.
	return append(append(private, other...), autoIP...)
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
	devices, err := fetchDiscoveredDescriptionsForLink(ctx, client, location, legacyPeerLink(peer), allowLoopback)
	if err != nil {
		return nil, err
	}
	return &devices[0], nil
}

// legacyPeerLink converts a bare peer address into a link for callers that
// still select one explicitly. The Auto-IP exemption is never inferred from
// the address alone: the kernel must route the peer through a local Auto-IP
// interface, whose address and name then become the verified scope. Scan
// candidates use peerLinkFor so the exemption stays tied to the ingress
// interface the announcement actually arrived on.
func legacyPeerLink(peer net.IP) PeerLink {
	addr, ok := netip.AddrFromSlice(peer.To4())
	if !ok {
		return PeerLink{}
	}
	link := PeerLink{Addr: addr.Unmap()}
	if !isAutoIPAddr(link.Addr) {
		return link
	}
	scope, ok := localAutoIPScope(link.Addr)
	if !ok {
		return link
	}
	link.AutoIP = true
	link.Interface = scope.Interface
	link.InterfaceIndex = scope.InterfaceIndex
	link.LocalAddr = scope.LocalAddr
	return link
}

// localAutoIPRouteAddr asks the kernel which local IPv4 address it would use
// to reach peer without sending packets. Tests replace it to exercise local
// Auto-IP route matching deterministically.
var localAutoIPRouteAddr = func(peer netip.Addr) (netip.Addr, bool) {
	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IP(peer.AsSlice())})
	if err != nil {
		return netip.Addr{}, false
	}
	local, ok := conn.LocalAddr().(*net.UDPAddr)
	_ = conn.Close()
	if !ok {
		return netip.Addr{}, false
	}
	localAddr, ok := netip.AddrFromSlice(local.IP.To4())
	if !ok {
		return netip.Addr{}, false
	}
	return localAddr.Unmap(), true
}

// localAutoIPScope asks the kernel which local address it would use to reach
// peer and verifies that address belongs to a selected Auto-IP interface. The
// UDP connect performs no packet exchange; it only selects a route.
func localAutoIPScope(peer netip.Addr) (PeerLink, bool) {
	if !isAutoIPAddr(peer) {
		return PeerLink{}, false
	}
	peer = peer.Unmap().WithZone("")
	localAddr, ok := localAutoIPRouteAddr(peer)
	if !ok {
		return PeerLink{}, false
	}
	return matchLocalAutoIPScope(peer, localAddr, ssdpInterfaces())
}

// matchLocalAutoIPScope verifies that localAddr is a usable Auto-IP address on
// a selected SSDP interface (either its preferred ip or one of its configured
// local addresses, such as on a mixed private+Auto-IP NIC). When multiple
// interfaces match, the one with the longest matching prefix containing peer
// wins.
func matchLocalAutoIPScope(peer, localAddr netip.Addr, interfaces []ssdpInterface) (PeerLink, bool) {
	if !isAutoIPAddr(peer) || !isAutoIPAddr(localAddr) {
		return PeerLink{}, false
	}
	peer = peer.Unmap().WithZone("")
	localAddr = localAddr.Unmap().WithZone("")
	var best PeerLink
	bestBits := -1
	for _, iface := range interfaces {
		if iface.device.Name == "" && iface.device.Index <= 0 {
			continue
		}
		matched, bits := iface.autoIPLocalMatch(peer, localAddr)
		if !matched {
			continue
		}
		if bits > bestBits {
			best = PeerLink{
				Interface:      iface.device.Name,
				InterfaceIndex: iface.device.Index,
				LocalAddr:      localAddr,
			}
			bestBits = bits
		}
	}
	return best, bestBits >= 0
}

func (iface ssdpInterface) autoIPLocalMatch(peer, localAddr netip.Addr) (bool, int) {
	matched := false
	bestBits := -1
	if preferred := netip.AddrFrom4(iface.ip); isAutoIPAddr(preferred) && preferred == localAddr {
		matched = true
		bestBits = 0
	}
	for _, local := range iface.locals {
		if !local.IsValid() || !isAutoIPAddr(local.Addr()) || local.Addr() != localAddr {
			continue
		}
		matched = true
		if local.Contains(peer) && local.Bits() > bestBits {
			bestBits = local.Bits()
		} else if bestBits < 0 {
			bestBits = 0
		}
	}
	return matched, bestBits
}

// fetchDiscoveredDescriptions fetches every renderer in one description.
//
// peer is the LAN host the discovery packet came from and is never nil for a
// candidate produced by a scan: the description, every redirect it leads to,
// and every control URL it publishes must all name that same host. A forged
// LOCATION or controlURL therefore cannot steer this host at an unrelated
// service.
//
// A LOCATION or service URL may name the renderer by hostname (a DHCP name or
// an mDNS .local name). Such a name is only accepted after the bounded resolver
// maps it exclusively to the announcing peer, and the description request is
// then dialed to that verified peer address with the hostname kept in the HTTP
// Host header and the TLS ServerName.
func fetchDiscoveredDescriptions(ctx context.Context, client *http.Client, location string, peer net.IP, allowLoopback bool) ([]Device, error) {
	return fetchDiscoveredDescriptionsForLink(ctx, client, location, legacyPeerLink(peer), allowLoopback)
}

func fetchDiscoveredDescriptionsForLink(ctx context.Context, client *http.Client, location string, link PeerLink, allowLoopback bool) ([]Device, error) {
	var verifier *lanPeerVerifier
	if link.IsValid() {
		verifier = newLANPeerVerifierForLink(ctx, link, allowLoopback)
	}
	allowed := func(target *url.URL) bool {
		if verifier == nil {
			return isHTTPURL(target) && dlnaHostAllowed(target.Hostname(), allowLoopback)
		}
		return verifier.allowed(target)
	}
	parsed, err := parseHTTPURL(location)
	if err != nil || !allowed(parsed) {
		return nil, errors.New("UPnP description points outside the LAN")
	}
	if client == nil {
		client = remoteLANClient
		if allowLoopback {
			client = directLANClient
		}
	}
	if link.IsValid() {
		// Pin the fetch to the peer at the transport level. A caller-supplied
		// ordinary client cannot re-resolve the hostname or route the request
		// through a proxy: the enforced transport dials the verified address and
		// drops any proxy configuration.
		ctx = withPeerLink(ctx, link)
		client = enforcePeerPinnedClient(ctx, client)
	}
	checked := withDLNARedirectCheckHost(client, parsed.Hostname(), allowed)
	devices, err := fetchDescriptionsWithPolicy(ctx, &checked, location, allowed)
	if err != nil {
		return nil, err
	}
	for i := range devices {
		devices[i].Peer = link
	}
	return devices, nil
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
	return withDLNARedirectCheckHost(client, "", allowed)
}

func withDLNARedirectCheckHost(client *http.Client, initialHost string, allowed func(*url.URL) bool) http.Client {
	checked := *client
	callerHook := client.CheckRedirect
	var hostMu sync.Mutex
	capturedByFirst := make(map[*http.Request]string)
	checked.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) == 0 {
			return errors.New("UPnP redirect without a previous request")
		}
		// Capture the original host independently of any mutations a caller
		// hook may perform on via[0] across hops.
		originalHost := initialHost
		if originalHost == "" {
			if via[0] == nil || via[0].URL == nil {
				return errors.New("UPnP redirect without an original request URL")
			}
			hostMu.Lock()
			if recorded, ok := capturedByFirst[via[0]]; ok {
				originalHost = recorded
			} else {
				originalHost = via[0].URL.Hostname()
				capturedByFirst[via[0]] = originalHost
			}
			hostMu.Unlock()
		}
		validate := func(target *url.URL) error {
			if target == nil {
				return errors.New("UPnP redirect removed request URL")
			}
			// Description fetches and SOAP commands both stay on the original
			// host. Renderers may move an endpoint to another port on that host.
			if !allowed(target) {
				return fmt.Errorf("UPnP redirect left the LAN: %s", target.Redacted())
			}
			if !sameDLNAHost(originalHost, target.Hostname()) {
				return fmt.Errorf("UPnP redirect changed hosts: %s", target.Redacted())
			}
			return nil
		}
		// Validate before the caller hook and again after it. The hook can
		// rewrite req.URL, so only the post-hook validation describes the
		// request that would actually be sent; a caller hook can therefore never
		// redirect away from the verified peer or strip the pin.
		if err := validate(req.URL); err != nil {
			return err
		}
		if callerHook != nil {
			// Hand the caller hook shallow-cloned via entries so mutating
			// via[0].URL in one hop cannot alter state observed on the next hop.
			hookVia := make([]*http.Request, len(via))
			for i, prev := range via {
				if prev == nil {
					continue
				}
				copied := *prev
				if prev.URL != nil {
					u := *prev.URL
					copied.URL = &u
				}
				hookVia[i] = &copied
			}
			if err := callerHook(req, hookVia); err != nil {
				return err
			}
			if err := validate(req.URL); err != nil {
				return err
			}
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

// lanPeerLookupTimeout bounds the resolver check that proves a hostname
// LOCATION or control URL names the announcing peer.
const lanPeerLookupTimeout = time.Second

// lookupLANPeerHost is the bounded resolver used to verify renderer hostnames.
// A test replaces it to keep hostname pinning deterministic.
var lookupLANPeerHost = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// lanPeerVerifier checks the description URL, its redirects, and every service
// URL against the announcing peer. Hostname verdicts are cached for one fetch,
// so a description that names its renderer host in many services costs one
// bounded lookup instead of one per service.
type lanPeerVerifier struct {
	ctx           context.Context
	peer          net.IP
	link          PeerLink
	allowLoopback bool
	allowAutoIP   bool
	hostnames     map[string]bool
}

func newLANPeerVerifier(ctx context.Context, peer net.IP, allowLoopback, allowAutoIP bool) *lanPeerVerifier {
	var link PeerLink
	if addr, ok := netip.AddrFromSlice(peer.To4()); ok {
		link = PeerLink{Addr: addr.Unmap(), AutoIP: allowAutoIP}
	}
	return &lanPeerVerifier{
		ctx:           ctx,
		peer:          peer,
		link:          link,
		allowLoopback: allowLoopback,
		allowAutoIP:   allowAutoIP,
		hostnames:     make(map[string]bool),
	}
}

func newLANPeerVerifierForLink(ctx context.Context, link PeerLink, allowLoopback bool) *lanPeerVerifier {
	return &lanPeerVerifier{
		ctx:           ctx,
		peer:          link.peerIP(),
		link:          link,
		allowLoopback: allowLoopback,
		allowAutoIP:   link.AutoIP,
		hostnames:     make(map[string]bool),
	}
}

// allowed reports whether target may be contacted for the verified peer.
func (v *lanPeerVerifier) allowed(target *url.URL) bool {
	if !isLANPeerURL(target, v.peer) || !discoveryPeerAllowed(v.peer, v.allowLoopback, v.allowAutoIP) {
		return false
	}
	host := target.Hostname()
	if net.ParseIP(host) != nil {
		return true
	}
	verdict, seen := v.hostnames[host]
	if !seen {
		verdict = hostnameResolvesOnlyToPeerLink(v.ctx, host, v.link)
		v.hostnames[host] = verdict
	}
	return verdict
}

// verifyLANPeerURL is the uncached form of lanPeerVerifier.allowed.
func verifyLANPeerURL(ctx context.Context, parsed *url.URL, peer net.IP, allowLoopback, allowAutoIP bool) bool {
	return newLANPeerVerifier(ctx, peer, allowLoopback, allowAutoIP).allowed(parsed)
}

// lanPeerSystemGrace is the head start the system resolver gets for a .local
// hostname before the pure-Go mDNS lookup launches concurrently, preventing a
// slow system resolver from starving the mDNS fallback under the shared
// lanPeerLookupTimeout budget.
const lanPeerSystemGrace = 100 * time.Millisecond

// hostnameResolvesOnlyToPeer proves through the bounded resolver, or the
// bounded mDNS fallback for a .local name, that host names the announcing
// peer. The announcing IPv4 address must be one of the answers, every other
// answer must stay on the local network, and a loopback or cloud-metadata
// answer rejects the whole name. Dual-stack renderers also publish IPv6
// addresses; those do not disqualify the name because only the announcing IPv4
// peer is ever dialed.
func hostnameResolvesOnlyToPeer(ctx context.Context, host string, peer net.IP) bool {
	peerAddr, ok := netip.AddrFromSlice(peer.To4())
	if !ok {
		return false
	}
	return hostnameResolvesOnlyToPeerLink(ctx, host, PeerLink{Addr: peerAddr.Unmap()})
}

func hostnameResolvesOnlyToPeerLink(ctx context.Context, host string, link PeerLink) bool {
	if !link.Addr.IsValid() {
		return false
	}
	peerAddr := link.Addr.Unmap().WithZone("")
	if !peerAddr.Is4() {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	lookupCtx, cancel := context.WithTimeout(ctx, lanPeerLookupTimeout)
	defer cancel()

	sysLookup := lookupLANPeerHost
	if !isMDNSHost(host) {
		addresses, err := sysLookup(lookupCtx, host)
		return err == nil && peerAnswersAllowed(addresses, peerAddr)
	}

	// For .local names, run the system resolver with a short head start, then
	// run the link-scoped mDNS lookup concurrently if the system resolver is
	// slow or fails, so a slow DNS server can never consume the entire deadline
	// and starve mDNS. Whichever produces a verified match cancels the other.
	mdnsLookup := lookupMDNSPeer
	sysCtx, sysCancel := context.WithCancel(lookupCtx)
	defer sysCancel()
	sysCh := make(chan bool, 1)
	go func() {
		addresses, err := sysLookup(sysCtx, host)
		sysCh <- (err == nil && peerAnswersAllowed(addresses, peerAddr))
	}()

	grace := lanPeerSystemGrace
	if deadline, ok := lookupCtx.Deadline(); ok {
		if quarter := time.Until(deadline) / 4; quarter < grace {
			grace = max(quarter, 0)
		}
	}
	timer := time.NewTimer(grace)
	sysDone := false
	select {
	case matched := <-sysCh:
		timer.Stop()
		if matched {
			return true
		}
		sysDone = true
	case <-timer.C:
	case <-lookupCtx.Done():
		timer.Stop()
		return false
	}

	mdnsCtx, mdnsCancel := context.WithCancel(lookupCtx)
	defer mdnsCancel()
	if sysDone {
		fallback, err := mdnsLookup(mdnsCtx, host, link)
		return err == nil && peerAnswersAllowed(fallback, peerAddr)
	}

	mdnsCh := make(chan bool, 1)
	go func() {
		fallback, err := mdnsLookup(mdnsCtx, host, link)
		mdnsCh <- (err == nil && peerAnswersAllowed(fallback, peerAddr))
	}()

	sysPending, mdnsPending := true, true
	for sysPending || mdnsPending {
		select {
		case matched := <-sysCh:
			sysPending = false
			if matched {
				mdnsCancel()
				return true
			}
		case matched := <-mdnsCh:
			mdnsPending = false
			if matched {
				sysCancel()
				return true
			}
		case <-lookupCtx.Done():
			sysCancel()
			mdnsCancel()
			return false
		}
	}
	return false
}

// peerAnswersAllowed applies the peer-resolution policy to one answer set.
func peerAnswersAllowed(addresses []netip.Addr, peerAddr netip.Addr) bool {
	if len(addresses) == 0 {
		return false
	}
	foundPeer := false
	for _, address := range addresses {
		address = address.Unmap().WithZone("")
		if !lanPeerResolutionAllowed(address, peerAddr) {
			return false
		}
		if address == peerAddr {
			foundPeer = true
		}
	}
	return foundPeer
}

// lanPeerResolutionAllowed reports whether one resolver answer is acceptable
// next to the announcing peer. Loopback, cloud-metadata, unspecified and
// multicast answers always reject the name. Another IPv4 answer must stay on
// the local network; a public IPv4 answer suggests the name was hijacked. IPv6
// answers are allowed so a dual-stack renderer still verifies, because the
// dial is pinned to the announcing IPv4 peer.
func lanPeerResolutionAllowed(address, peer netip.Addr) bool {
	if !address.IsValid() || address.IsUnspecified() || address.IsMulticast() {
		return false
	}
	if address.IsLoopback() || address == autoIPMetadata || address == dlnaAWSIPv6IMDS {
		return false
	}
	if address == peer {
		return true
	}
	if address.Is4() {
		if isAutoIPAddr(address) {
			return true
		}
		// The reserved /24s and the metadata endpoint live in 169.254/16 but are
		// never renderer answers.
		if autoIPPrefix.Contains(address) {
			return false
		}
		return address.IsPrivate() || address.IsLinkLocalUnicast()
	}
	return true
}

// isLANPeerLocation reports whether location is an HTTP(S) URL on the
// announcing peer's host. It is the scan-time filter: a hostname URL is only a
// candidate, and lanPeerVerifier proves the name maps to the peer before any
// request is issued.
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
//
// A hostname is eligible only when it is a DHCP-style local name (single
// label, mDNS .local, or a special-use local suffix such as .lan or
// .home.arpa); callers must still verify it through the bounded resolver
// (lanPeerVerifier) before letting it steer a request.
func isLANPeerURL(parsed *url.URL, peer net.IP) bool {
	if !isHTTPURL(parsed) {
		return false
	}
	peer4 := peer.To4()
	if peer4 == nil || !isLANPeerHost(peer4) {
		return false
	}
	host := parsed.Hostname()
	if target := net.ParseIP(host); target != nil {
		if target.To4() == nil || !isLANPeerHost(target) {
			return false
		}
		// net.IP.Equal normalizes IPv4-in-IPv6 forms, so ::ffff:192.168.1.20 and
		// 192.168.1.20 count as the same peer.
		return target.To4().Equal(peer4)
	}
	return lanPeerHostnameCandidate(host)
}

// lanPeerHostnameCandidate reports whether host could name the announcing
// renderer: a single-label DHCP hostname, an mDNS .local name, or one of the
// special-use local suffixes (.lan, .internal, .home, .home.arpa) an offline
// router hands out. Anything else is rejected before resolver work, so a public
// or multi-label internet domain cannot steer discovery even if it resolves
// into the LAN.
func lanPeerHostnameCandidate(host string) bool {
	// A zoned IPv6 literal reaches the hostname branch through url.Hostname;
	// never treat it as a DHCP name.
	if host == "" || strings.ContainsAny(host, ":%") || !dlnaHostAllowed(host, false) {
		return false
	}
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	if name == "local" || !strings.Contains(name, ".") {
		return true
	}
	for _, suffix := range []string{".local", ".lan", ".internal", ".home", ".home.arpa"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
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
