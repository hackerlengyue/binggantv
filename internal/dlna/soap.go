package dlna

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

const (
	soapNamespace = "http://schemas.xmlsoap.org/soap/envelope/"
	soapPrefix    = xml.Header + `<s:Envelope xmlns:s="` + soapNamespace +
		`" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`
	soapSuffix     = `</s:Body></s:Envelope>`
	httpProtocol   = "http-get:*:video/*:DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000"
	rtspProtocol   = "rtsp-rtp-udp:*:video/*:*"
	commandTimeout = 8 * time.Second
)

func BuildDIDLLite(title, streamURL string) string {
	protocol := httpProtocol
	class := "object.item.videoItem"
	scheme, _, _ := strings.Cut(streamURL, ":")
	switch strings.ToLower(scheme) {
	case "rtsp", "rtp", "udp":
		protocol = rtspProtocol
	}
	if mime := castAudioMIME(streamURL); mime != "" {
		protocol = strings.Replace(protocol, "video/*", mime, 1)
		class = "object.item.audioItem.audioBroadcast"
	}

	return `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/"
           xmlns:dc="http://purl.org/dc/elements/1.1/"
           xmlns:sec="http://www.sec.co.kr/"
           xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/">
  <item id="f-0" parentID="0" restricted="0">
    <dc:title>` + escapeXML(title) + `</dc:title>
    <dc:creator>APTV</dc:creator>
    <upnp:class>` + class + `</upnp:class>
    <res protocolInfo="` + protocol + `">` + escapeXML(streamURL) + `</res>
  </item>
</DIDL-Lite>`
}

func castAudioMIME(streamURL string) string {
	u, err := url.Parse(streamURL)
	if err != nil {
		return ""
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".mp3", ".mp2", ".mpa":
		return "audio/mpeg"
	case ".aac", ".adts":
		return "audio/aac"
	case ".m4a", ".m4b":
		return "audio/mp4"
	case ".ogg", ".oga", ".opus":
		return "audio/ogg"
	case ".flac":
		return "audio/flac"
	case ".wav":
		return "audio/wav"
	case ".wma":
		return "audio/x-ms-wma"
	default:
		return ""
	}
}

func BuildSOAPEnvelope(serviceType, action, bodyXML string) []byte {
	const open, namespace, bodyStart, close = "<u:", ` xmlns:u="`, `">`, "</u:"
	var buf bytes.Buffer
	buf.Grow(len(soapPrefix) + len(soapSuffix) + len(open) + len(namespace) + len(bodyStart) + len(close) +
		len(serviceType) + len(action)*2 + len(bodyXML) + 1)
	buf.WriteString(soapPrefix)
	buf.WriteString(open)
	buf.WriteString(action)
	buf.WriteString(namespace)
	_ = xml.EscapeText(&buf, []byte(serviceType))
	buf.WriteString(bodyStart)
	buf.WriteString(bodyXML)
	buf.WriteString(close)
	buf.WriteString(action)
	buf.WriteByte('>')
	buf.WriteString(soapSuffix)
	return buf.Bytes()
}

func soapEnvelope(body string) []byte {
	return []byte(soapPrefix + body + soapSuffix)
}

func escapeXML(value string) string {
	var escaped strings.Builder
	_ = xml.EscapeText(&escaped, []byte(value))
	return escaped.String()
}

func soapArgument(name, value string) string {
	return "<" + name + ">" + escapeXML(value) + "</" + name + ">"
}

type soapElement struct {
	XMLName xml.Name
	Inner   string `xml:",innerxml"`
}

func decodeSOAP(body []byte) (soapElement, error) {
	// Real renderers have shipped envelopes with alternate prefixes, default or
	// SOAP 1.2 namespaces, or no envelope namespace at all, so Envelope and Body
	// are matched by local name. The payload stays validated: the root must be
	// an Envelope, the Body must hold exactly one element, and callers check
	// that element is the expected response or a Fault.
	var envelope struct {
		XMLName xml.Name `xml:"Envelope"`
		Body    struct {
			Elements []soapElement `xml:",any"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(body, &envelope); err != nil {
		return soapElement{}, err
	}
	if len(envelope.Body.Elements) != 1 {
		return soapElement{}, fmt.Errorf("expected one SOAP body element")
	}
	return envelope.Body.Elements[0], nil
}

// SOAPFault contains the error returned by a UPnP control service.
type SOAPFault struct {
	Code        int
	Description string
}

func (f *SOAPFault) Error() string {
	return fmt.Sprintf("UPnP error %d: %s", f.Code, f.Description)
}

var remoteLANClient = NewLANHTTPClient()

// Discovery keeps its own pool and can fetch explicitly selected loopback
// descriptions. Resolved addresses still go through the LAN dial guard.
var directLANClient = newLANHTTPClient(16, true)

var (
	errDisallowedLANHost = errors.New("UPnP HTTP target is not a LAN-reachable host")
	errNoLANAddress      = errors.New("UPnP HTTP target has no LAN-reachable address")
)

type localSOAPHostKey struct{}

// NewLANHTTPClient creates a pooled transport for discovered LAN renderers.
// It bypasses environment proxies and filters DNS results at dial time.
func NewLANHTTPClient() *http.Client {
	return newLANHTTPClient(4, false)
}

func newLANHTTPClient(maxIdleConnsPerHost int, allowLoopbackLiteral bool) *http.Client {
	dialer := &net.Dialer{Timeout: 4 * time.Second, KeepAlive: 15 * time.Second}
	return &http.Client{Transport: &http.Transport{
		IdleConnTimeout:     30 * time.Second,
		MaxIdleConnsPerHost: maxIdleConnsPerHost,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			localSOAPHost, _ := ctx.Value(localSOAPHostKey{}).(string)
			ip, parseErr := netip.ParseAddr(host)
			allowLocal := localSOAPHost == host || (allowLoopbackLiteral && ip.Unmap().IsLoopback())
			if !dlnaHostAllowed(host, allowLocal) {
				return nil, errDisallowedLANHost
			}
			if parseErr == nil {
				return dialer.DialContext(ctx, network, address)
			}
			ctx, cancel := context.WithTimeout(ctx, dialer.Timeout)
			defer cancel()
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			return dialLANIPs(ctx, network, port, ips, dialer.DialContext)
		},
	}}
}

func dialLANIPs(ctx context.Context, network, port string, ips []netip.Addr,
	dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	lastErr := errNoLANAddress
	for _, ip := range ips {
		if !dlnaHostAllowed(ip.String(), false) {
			continue
		}
		conn, err := dial(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// Client sends UPnP SOAP commands. The zero value uses the dial-time checked
// LAN transport. An explicit loopback IP can address a local receiver.
// Set HTTPClient to supply a custom transport.
type Client struct {
	HTTPClient *http.Client
}

func NewClient(client *http.Client) *Client {
	return &Client{HTTPClient: client}
}

type PositionInfo struct {
	TrackDuration time.Duration
	RelTime       time.Duration
	TrackURI      string
}

const instanceZero = "<InstanceID>0</InstanceID>"

// avTransportServiceOrDefault normalizes an advertised AVTransport service type.
// Both UPnP service versions are accepted; empty or unrecognized values (such
// as those of hand-built Device literals) default to AVTransport:1.
func avTransportServiceOrDefault(serviceType string) string {
	if strings.TrimSpace(serviceType) == avTransport2Type {
		return avTransport2Type
	}
	return avTransportType
}

// renderingControlServiceOrDefault normalizes an advertised RenderingControl
// service type the same way, defaulting to RenderingControl:1.
func renderingControlServiceOrDefault(serviceType string) string {
	if strings.TrimSpace(serviceType) == renderingControl2Type {
		return renderingControl2Type
	}
	return renderingControlType
}

func (c *Client) SetAVTransportURI(ctx context.Context, controlURL, streamURL, title string) error {
	return c.SetAVTransportURIWithService(ctx, controlURL, avTransportType, streamURL, title)
}

// SetAVTransportURIWithService targets a device advertising a specific
// AVTransport service version. An empty or unknown service type falls back to
// AVTransport:1.
func (c *Client) SetAVTransportURIWithService(ctx context.Context, controlURL, serviceType, streamURL, title string) error {
	return c.transportService(ctx, controlURL, serviceType, "SetAVTransportURI",
		soapArgument("CurrentURI", streamURL)+soapArgument("CurrentURIMetaData", BuildDIDLLite(title, streamURL)))
}

func (c *Client) SetNextAVTransportURI(ctx context.Context, controlURL, streamURL, title string) error {
	return c.SetNextAVTransportURIWithService(ctx, controlURL, avTransportType, streamURL, title)
}

// SetNextAVTransportURIWithService targets a device advertising a specific
// AVTransport service version.
func (c *Client) SetNextAVTransportURIWithService(ctx context.Context, controlURL, serviceType, streamURL, title string) error {
	return c.transportService(ctx, controlURL, serviceType, "SetNextAVTransportURI",
		soapArgument("NextURI", streamURL)+soapArgument("NextURIMetaData", BuildDIDLLite(title, streamURL)))
}

func (c *Client) Play(ctx context.Context, controlURL string) error {
	return c.PlayWithService(ctx, controlURL, avTransportType)
}

// PlayWithService targets a device advertising a specific AVTransport service
// version.
func (c *Client) PlayWithService(ctx context.Context, controlURL, serviceType string) error {
	return c.transportService(ctx, controlURL, serviceType, "Play", "<Speed>1</Speed>")
}

func (c *Client) Pause(ctx context.Context, controlURL string) error {
	return c.PauseWithService(ctx, controlURL, avTransportType)
}

// PauseWithService targets a device advertising a specific AVTransport service
// version.
func (c *Client) PauseWithService(ctx context.Context, controlURL, serviceType string) error {
	return c.transportService(ctx, controlURL, serviceType, "Pause", "")
}

func (c *Client) Stop(ctx context.Context, controlURL string) error {
	return c.StopWithService(ctx, controlURL, avTransportType)
}

// StopWithService targets a device advertising a specific AVTransport service
// version.
func (c *Client) StopWithService(ctx context.Context, controlURL, serviceType string) error {
	return c.transportService(ctx, controlURL, serviceType, "Stop", "")
}

func (c *Client) Seek(ctx context.Context, controlURL string, target time.Duration) error {
	return c.SeekWithService(ctx, controlURL, avTransportType, target)
}

// SeekWithService targets a device advertising a specific AVTransport service
// version.
func (c *Client) SeekWithService(ctx context.Context, controlURL, serviceType string, target time.Duration) error {
	if target < 0 {
		return fmt.Errorf("seek position must be non-negative")
	}
	return c.transportService(ctx, controlURL, serviceType, "Seek", "<Unit>REL_TIME</Unit>"+soapArgument("Target", formatUPnPTime(target)))
}

func (c *Client) GetPositionInfo(ctx context.Context, controlURL string) (PositionInfo, error) {
	return c.GetPositionInfoWithService(ctx, controlURL, avTransportType)
}

// GetPositionInfoWithService targets a device advertising a specific
// AVTransport service version.
func (c *Client) GetPositionInfoWithService(ctx context.Context, controlURL, serviceType string) (PositionInfo, error) {
	inner, err := c.call(ctx, controlURL, avTransportServiceOrDefault(serviceType), "GetPositionInfo", instanceZero)
	if err != nil {
		return PositionInfo{}, err
	}
	var result struct {
		TrackDuration string `xml:"TrackDuration"`
		RelTime       string `xml:"RelTime"`
		TrackURI      string `xml:"TrackURI"`
	}
	if inner == "" {
		return PositionInfo{}, fmt.Errorf("GetPositionInfo response has no position information")
	}
	if err := xml.Unmarshal([]byte("<result>"+inner+"</result>"), &result); err != nil {
		return PositionInfo{}, fmt.Errorf("decode position information: %w", err)
	}
	duration, err := parseOptionalUPnPTime(result.TrackDuration)
	if err != nil {
		return PositionInfo{}, fmt.Errorf("invalid TrackDuration: %w", err)
	}
	position, err := parseOptionalUPnPTime(result.RelTime)
	if err != nil {
		return PositionInfo{}, fmt.Errorf("invalid RelTime: %w", err)
	}
	return PositionInfo{TrackDuration: duration, RelTime: position, TrackURI: result.TrackURI}, nil
}

// TransportInfo is the renderer playback state reported by GetTransportInfo.
type TransportInfo struct {
	CurrentTransportState  string
	CurrentTransportStatus string
	CurrentSpeed           string
}

// GetTransportInfo asks the renderer for its current transport state, which
// reveals casts the device stopped on its own (STOPPED or NO_MEDIA_PRESENT).
func (c *Client) GetTransportInfo(ctx context.Context, controlURL string) (TransportInfo, error) {
	return c.GetTransportInfoWithService(ctx, controlURL, avTransportType)
}

// GetTransportInfoWithService targets a device advertising a specific
// AVTransport service version.
func (c *Client) GetTransportInfoWithService(ctx context.Context, controlURL, serviceType string) (TransportInfo, error) {
	inner, err := c.call(ctx, controlURL, avTransportServiceOrDefault(serviceType), "GetTransportInfo", instanceZero)
	if err != nil {
		return TransportInfo{}, err
	}
	if inner == "" {
		return TransportInfo{}, fmt.Errorf("GetTransportInfo response has no transport information")
	}
	var result struct {
		CurrentTransportState  string `xml:"CurrentTransportState"`
		CurrentTransportStatus string `xml:"CurrentTransportStatus"`
		CurrentSpeed           string `xml:"CurrentSpeed"`
	}
	if err := xml.Unmarshal([]byte("<result>"+inner+"</result>"), &result); err != nil {
		return TransportInfo{}, fmt.Errorf("decode transport information: %w", err)
	}
	return TransportInfo{
		CurrentTransportState:  strings.TrimSpace(result.CurrentTransportState),
		CurrentTransportStatus: strings.TrimSpace(result.CurrentTransportStatus),
		CurrentSpeed:           strings.TrimSpace(result.CurrentSpeed),
	}, nil
}

func (c *Client) SetVolume(ctx context.Context, renderingURL string, volume0to100 int) error {
	return c.SetVolumeWithService(ctx, renderingURL, renderingControlType, volume0to100)
}

// SetVolumeWithService targets a device advertising a specific
// RenderingControl service version.
func (c *Client) SetVolumeWithService(ctx context.Context, renderingURL, serviceType string, volume0to100 int) error {
	if volume0to100 < 0 || volume0to100 > 100 {
		return fmt.Errorf("volume must be between 0 and 100")
	}
	return c.renderService(ctx, renderingURL, serviceType, "SetVolume", soapArgument("DesiredVolume", strconv.Itoa(volume0to100)))
}

func (c *Client) SetMute(ctx context.Context, renderingURL string, muted bool) error {
	return c.SetMuteWithService(ctx, renderingURL, renderingControlType, muted)
}

// SetMuteWithService targets a device advertising a specific RenderingControl
// service version.
func (c *Client) SetMuteWithService(ctx context.Context, renderingURL, serviceType string, muted bool) error {
	value := "0"
	if muted {
		value = "1"
	}
	return c.renderService(ctx, renderingURL, serviceType, "SetMute", soapArgument("DesiredMute", value))
}

func (c *Client) transport(ctx context.Context, endpoint, action, argumentXML string) error {
	return c.transportService(ctx, endpoint, avTransportType, action, argumentXML)
}

func (c *Client) transportService(ctx context.Context, endpoint, serviceType, action, argumentXML string) error {
	_, err := c.call(ctx, endpoint, avTransportServiceOrDefault(serviceType), action, instanceZero+argumentXML)
	return err
}

func (c *Client) render(ctx context.Context, endpoint, action, argumentXML string) error {
	return c.renderService(ctx, endpoint, renderingControlType, action, argumentXML)
}

func (c *Client) renderService(ctx context.Context, endpoint, serviceType, action, argumentXML string) error {
	_, err := c.call(ctx, endpoint, renderingControlServiceOrDefault(serviceType), action, instanceZero+"<Channel>Master</Channel>"+argumentXML)
	return err
}

func (c *Client) call(ctx context.Context, endpoint, service, action, argumentXML string) (string, error) {
	controlURL, err := parseHTTPURL(endpoint)
	if err != nil {
		return "", fmt.Errorf("%s control URL: %w", action, err)
	}
	if !dlnaHostAllowed(controlURL.Hostname(), true) {
		return "", fmt.Errorf("%s control URL is not a reachable host", action)
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	// A caller can explicitly control a local receiver. SSDP descriptions and
	// redirects still reject loopback targets before issuing a request.
	if ip, err := netip.ParseAddr(controlURL.Hostname()); err == nil && ip.Unmap().IsLoopback() {
		ctx = context.WithValue(ctx, localSOAPHostKey{}, controlURL.Hostname())
	}
	body := BuildSOAPEnvelope(service, action, argumentXML)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("%s: %w", action, err)
	}
	req.Header.Set("Content-Type", "text/xml; charset=\"utf-8\"")
	req.Header.Set("SOAPAction", `"`+service+"#"+action+`"`)
	client := c.HTTPClient
	if client == nil {
		client = remoteLANClient
	}
	checked := withDLNARedirectCheck(client, func(target *url.URL) bool {
		return isHTTPURL(target) && dlnaHostAllowed(target.Hostname(), false)
	})
	resp, err := checked.Do(req)
	if err != nil {
		return "", fmt.Errorf("%s: %w", action, err)
	}
	defer resp.Body.Close()
	response, err := readXMLBody(resp.Body)
	if err != nil {
		return "", fmt.Errorf("%s: %w", action, err)
	}
	success := resp.StatusCode >= 200 && resp.StatusCode < 300
	if len(bytes.TrimSpace(response)) == 0 && success {
		return "", nil
	}
	message, decodeErr := decodeSOAP(response)
	if decodeErr == nil && message.XMLName.Local == "Fault" {
		return "", decodeSOAPFault(action, message)
	}
	if !success {
		return "", fmt.Errorf("%s: HTTP %d", action, resp.StatusCode)
	}
	if decodeErr != nil {
		return "", fmt.Errorf("decode %s SOAP response: %w", action, decodeErr)
	}
	if message.XMLName.Local != action+"Response" {
		return "", fmt.Errorf("%s: unexpected SOAP response %s", action, message.XMLName.Local)
	}
	return message.Inner, nil
}

func decodeSOAPFault(action string, fault soapElement) error {
	type upnpError struct {
		Code        int    `xml:"errorCode"`
		Description string `xml:"errorDescription"`
	}
	var data struct {
		FaultString string     `xml:"faultstring"`
		Reason      string     `xml:"Reason>Text"`
		Detail      *upnpError `xml:"detail>UPnPError"`
		Detail12    *upnpError `xml:"Detail>UPnPError"`
	}
	if err := xml.Unmarshal([]byte("<Fault>"+fault.Inner+"</Fault>"), &data); err != nil {
		return fmt.Errorf("%s: invalid SOAP fault: %w", action, err)
	}
	result := &SOAPFault{}
	if detail := cmp.Or(data.Detail, data.Detail12); detail != nil {
		result.Code, result.Description = detail.Code, detail.Description
	}
	result.Description = cmp.Or(result.Description, data.FaultString, data.Reason)
	return fmt.Errorf("%s: %w", action, result)
}

func formatUPnPTime(d time.Duration) string {
	seconds := int64(d / time.Second)
	return fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
}

func parseOptionalUPnPTime(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" || value == "NOT_IMPLEMENTED" {
		return 0, nil
	}
	return parseUPnPTime(value)
}

func parseUPnPTime(value string) (time.Duration, error) {
	fields := strings.Split(value, ":")
	invalidTime := fmt.Errorf("invalid UPnP time %q", value)
	if len(fields) != 3 {
		return 0, invalidTime
	}
	h, hErr := strconv.ParseUint(fields[0], 10, 32)
	m, mErr := strconv.ParseUint(fields[1], 10, 8)
	wholeSeconds, fraction, fractional := strings.Cut(fields[2], ".")
	s, sErr := strconv.ParseUint(wholeSeconds, 10, 8)
	if hErr != nil || mErr != nil || sErr != nil || m >= 60 || s >= 60 || h > uint64(math.MaxInt64/int64(time.Hour)) {
		return 0, invalidTime
	}
	clock := time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s)*time.Second
	if clock < 0 {
		return 0, invalidTime
	}
	if !fractional {
		return clock, nil
	}
	if fraction == "" || strings.Trim(fraction, "0123456789") != "" {
		return 0, invalidTime
	}
	subsecond, err := time.ParseDuration("0." + fraction + "s")
	if err != nil || clock > math.MaxInt64-subsecond {
		return 0, invalidTime
	}
	return clock + subsecond, nil
}
