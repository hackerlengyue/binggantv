// Package dlna discovers and controls UPnP renderers and serves a LAN renderer.
package dlna

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

type DiscoveryState string

const (
	DiscoveryIdle      DiscoveryState = "idle"
	DiscoverySearching DiscoveryState = "searching"
	DiscoveryNotFound  DiscoveryState = "notFound"

	ssdpGroup             = "239.255.255.250:1900"
	avTransportType       = "urn:schemas-upnp-org:service:AVTransport:1"
	avTransport2Type      = "urn:schemas-upnp-org:service:AVTransport:2"
	renderingControlType  = "urn:schemas-upnp-org:service:RenderingControl:1"
	renderingControl2Type = "urn:schemas-upnp-org:service:RenderingControl:2"
	connectionManagerType = "urn:schemas-upnp-org:service:ConnectionManager:1"
	mediaRendererType     = "urn:schemas-upnp-org:device:MediaRenderer:1"
	maxXMLSize            = 1 << 20
)

type Device struct {
	ID                  string
	FriendlyName        string
	Manufacturer        string
	ModelName           string
	Location            string
	AVTransportURL      string
	RenderingControlURL string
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

func BuildMSearchPacket(st string, mx int, userAgent string) []byte {
	return []byte(fmt.Sprintf("M-SEARCH * HTTP/1.1\r\nHOST: %s\r\nMAN: \"ssdp:discover\"\r\nMX: %d\r\nST: %s\r\nUSER-AGENT: %s\r\n\r\n",
		ssdpGroup, mx, st, userAgent))
}

type deviceDescription struct {
	FriendlyName string              `xml:"friendlyName"`
	UDN          string              `xml:"UDN"`
	Manufacturer string              `xml:"manufacturer"`
	ModelName    string              `xml:"modelName"`
	Services     []deviceService     `xml:"serviceList>service"`
	Devices      []deviceDescription `xml:"deviceList>device"`
}

type deviceService struct {
	Type       string `xml:"serviceType"`
	ControlURL string `xml:"controlURL"`
}

func ParseDeviceDescription(location string, xmlBody []byte) (*Device, error) {
	base, err := parseHTTPURL(location)
	if err != nil {
		return nil, fmt.Errorf("invalid UPnP description location: %w", err)
	}
	var root struct {
		XMLName xml.Name          `xml:"root"`
		URLBase string            `xml:"URLBase"`
		Device  deviceDescription `xml:"device"`
	}
	if err := xml.Unmarshal(xmlBody, &root); err != nil {
		return nil, fmt.Errorf("decode UPnP description: %w", err)
	}
	baseIsPrefix := false
	if override, err := parseHTTPURL(strings.TrimSpace(root.URLBase)); err == nil {
		base = override
		// Real smart TVs and boxes often publish a URLBase whose non-empty path
		// lacks the trailing slash UPnP conventions require. Their relative
		// control URLs still live inside that path.
		baseIsPrefix = override.Path != "" && !strings.HasSuffix(override.Path, "/")
	}
	device := root.Device.renderer(base, baseIsPrefix)
	if device == nil {
		return nil, fmt.Errorf("UPnP description has no device with a UDN and AVTransport control URL")
	}
	device.Location = location
	device.LastSeen = time.Now()
	return device, nil
}

func (d deviceDescription) renderer(base *url.URL, baseIsPrefix bool) *Device {
	device := &Device{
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
		if err != nil || !isHTTPURL(resolved) {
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
		}
	}
	if device.ID != "" && device.AVTransportURL != "" {
		return device
	}
	for _, child := range d.Devices {
		if device := child.renderer(base, baseIsPrefix); device != nil {
			return device
		}
	}
	return nil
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
	return parsed.Hostname() != "" && (strings.EqualFold(parsed.Scheme, "http") || strings.EqualFold(parsed.Scheme, "https"))
}

// Discover sends IPv4 SSDP queries and returns renderers ordered by name and UDN.
// A timeout limits the entire scan, including device description requests.
func Discover(ctx context.Context, client *http.Client, timeout time.Duration) ([]Device, error) {
	return discoverAt(ctx, client, timeout, ssdpGroup, ssdpInterfaces())
}

func discoverAt(ctx context.Context, client *http.Client, timeout time.Duration, destination string, interfaces []ssdpInterface) ([]Device, error) {
	devices := []Device{}
	if err := ctx.Err(); err != nil {
		return devices, err
	}
	if timeout <= 0 {
		timeout = 4 * time.Second
	}
	if client == nil {
		client = http.DefaultClient
	}
	scan, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	deadline, _ := scan.Deadline()
	window := time.Until(deadline)
	searchWindow := window - min(window/4, time.Second)

	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return devices, ctx.Err()
	}
	defer conn.Close()
	stopRead := context.AfterFunc(scan, func() { _ = conn.Close() })
	defer stopRead()
	target, err := net.ResolveUDPAddr("udp4", destination)
	if err != nil {
		return devices, err
	}
	searchDeadline := time.Now().Add(searchWindow)
	_ = conn.SetDeadline(searchDeadline)
	mx := min(5, max(1, int(searchWindow/time.Second)))
	if !sendMSearch(conn, target, mx, interfaces) {
		return devices, ctx.Err()
	}

	const maxLocations = 256
	locations := make(chan string, maxLocations)
	var workers sync.WaitGroup
	var resultsMu sync.Mutex
	byID := make(map[string]Device)
	for range 8 {
		workers.Go(func() {
			for location := range locations {
				if scan.Err() != nil {
					return
				}
				device, err := fetchDescription(scan, client, location)
				if err == nil {
					resultsMu.Lock()
					existing, found := byID[device.ID]
					if !found || device.Location < existing.Location {
						byID[device.ID] = *device
					}
					resultsMu.Unlock()
				}
			}
		})
	}

	seen := make(map[string]struct{})
	packet := make([]byte, 65535)
	for len(seen) < maxLocations {
		n, _, err := conn.ReadFromUDP(packet)
		if err != nil {
			break
		}
		location := ssdpLocation(packet[:n])
		if _, err := parseHTTPURL(location); err != nil {
			continue
		}
		if _, duplicate := seen[location]; !duplicate {
			seen[location] = struct{}{}
			locations <- location
		}
	}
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

func sendMSearch(conn *net.UDPConn, target *net.UDPAddr, mx int, interfaces []ssdpInterface) bool {
	const userAgent = "kankan/1.0 UPnP/1.0"
	packets := [][]byte{
		BuildMSearchPacket(avTransportType, mx, userAgent),
		BuildMSearchPacket(mediaRendererType, mx, userAgent),
	}
	send := func() bool {
		sent := false
		for _, packet := range packets {
			if _, err := conn.WriteToUDP(packet, target); err == nil {
				sent = true
			}
		}
		return sent
	}
	if !target.IP.IsMulticast() {
		return send()
	}

	sent := false
	for _, iface := range interfaces {
		if err := configureMulticast(conn, iface.ip); err == nil && send() {
			sent = true
		}
	}
	if sent {
		return true
	}
	_ = configureMulticast(conn, [4]byte{})
	return send()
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
	if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || ip4.IsUnspecified() || ip4.IsMulticast() {
		return nil, false
	}
	return ip4, true
}

func selectSSDPInterfaces(candidates []ssdpInterfaceCandidate) []ssdpInterface {
	var private, other []ssdpInterface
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
		if chosen.IsPrivate() {
			private = append(private, entry)
		} else {
			other = append(other, entry)
		}
	}
	return append(private, other...)
}

// LAN interfaces retain their own multicast route when a VPN owns the default.
func ssdpInterfaces() []ssdpInterface {
	ifaces, _ := net.Interfaces()
	candidates := make([]ssdpInterfaceCandidate, 0, len(ifaces))
	for _, iface := range ifaces {
		const required = net.FlagUp | net.FlagMulticast
		if iface.Flags&required != required || iface.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		candidates = append(candidates, ssdpInterfaceCandidate{device: iface, addrs: addrs})
	}
	return selectSSDPInterfaces(candidates)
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
	fields := strings.Fields(line)
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/1.") || fields[1] != "200" {
		return ""
	}
	return header.Get("Location")
}

func readSSDPPacket(packet []byte) (string, textproto.MIMEHeader, error) {
	reader := textproto.NewReader(bufio.NewReader(bytes.NewReader(packet)))
	line, err := reader.ReadLine()
	if err != nil {
		return "", nil, err
	}
	header, err := reader.ReadMIMEHeader()
	return line, header, err
}

func fetchDescription(ctx context.Context, client *http.Client, location string) (*Device, error) {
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
	return ParseDeviceDescription(location, body)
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
