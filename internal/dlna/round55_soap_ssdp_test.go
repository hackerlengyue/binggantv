package dlna

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRound55URLBaseWithoutTrailingSlash covers control URL resolution when a
// device publishes a URLBase whose non-empty path lacks the trailing slash
// UPnP conventions require, without disturbing location-based RFC 3986
// resolution or root-relative and absolute endpoints.
func TestRound55URLBaseWithoutTrailingSlash(t *testing.T) {
	const location = "http://192.0.2.10:8080/upnp/description.xml"
	description := func(base, transport, rendering string) string {
		baseXML := ""
		if base != "" {
			baseXML = "<URLBase>" + base + "</URLBase>"
		}
		return `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0">` + baseXML + `<device>` +
			`<friendlyName>Slashless TV</friendlyName><UDN>uuid:slashless</UDN><serviceList>` +
			`<service><serviceType>` + avTransportType + `</serviceType><controlURL>` + transport + `</controlURL></service>` +
			`<service><serviceType>` + renderingControlType + `</serviceType><controlURL>` + rendering + `</controlURL></service>` +
			`</serviceList></device></root>`
	}
	for _, tc := range []struct {
		name    string
		body    string
		wantAVT string
		wantRCS string
	}{
		{
			name:    "slashless URLBase joins relative control URL",
			body:    description("http://192.168.1.50:49152/upnp", "control", "AVTransport/control"),
			wantAVT: "http://192.168.1.50:49152/upnp/control",
			wantRCS: "http://192.168.1.50:49152/upnp/AVTransport/control",
		},
		{
			name:    "slashless URLBase keeps root-relative control URL",
			body:    description("http://192.168.1.50:49152/upnp", "/ctrl", "/rcs"),
			wantAVT: "http://192.168.1.50:49152/ctrl",
			wantRCS: "http://192.168.1.50:49152/rcs",
		},
		{
			name:    "slashless URLBase with dot segments",
			body:    description("http://192.168.1.50:49152/upnp", "../avt", "./rcs"),
			wantAVT: "http://192.168.1.50:49152/avt",
			wantRCS: "http://192.168.1.50:49152/upnp/rcs",
		},
		{
			name:    "multi-segment slashless URLBase",
			body:    description("http://192.0.2.16:49152/dev/root", "sub/ctl", "../ctl2"),
			wantAVT: "http://192.0.2.16:49152/dev/root/sub/ctl",
			wantRCS: "http://192.0.2.16:49152/dev/ctl2",
		},
		{
			name:    "query survives the join",
			body:    description("http://192.168.1.50:49152/upnp", "avt?x=1&amp;y=2", "rcs"),
			wantAVT: "http://192.168.1.50:49152/upnp/avt?x=1&y=2",
			wantRCS: "http://192.168.1.50:49152/upnp/rcs",
		},
		{
			name:    "absolute endpoints win over slashless URLBase",
			body:    description("http://192.168.1.50:49152/upnp", "https://192.0.2.9:443/avt", "//192.0.2.21/rcs"),
			wantAVT: "https://192.0.2.9:443/avt",
			wantRCS: "http://192.0.2.21/rcs",
		},
		{
			name:    "trailing-slash URLBase keeps standard resolution",
			body:    description("http://192.0.2.13:9000/base/", "avt", "../rcs"),
			wantAVT: "http://192.0.2.13:9000/base/avt",
			wantRCS: "http://192.0.2.13:9000/rcs",
		},
		{
			name:    "URLBase without a path resolves against the root",
			body:    description("http://192.0.2.14:49152", "avt", "/rcs"),
			wantAVT: "http://192.0.2.14:49152/avt",
			wantRCS: "http://192.0.2.14:49152/rcs",
		},
		{
			name:    "whitespace around a slashless URLBase is trimmed",
			body:    description("  http://192.0.2.15:49152/tv  ", "control", "rcs"),
			wantAVT: "http://192.0.2.15:49152/tv/control",
			wantRCS: "http://192.0.2.15:49152/tv/rcs",
		},
		{
			name:    "description location keeps RFC 3986 document semantics",
			body:    description("", "avt", "rcs"),
			wantAVT: "http://192.0.2.10:8080/upnp/avt",
			wantRCS: "http://192.0.2.10:8080/upnp/rcs",
		},
		{
			name: "slashless URLBase reaches embedded devices",
			body: `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0">` +
				`<URLBase>http://192.0.2.17:49152/upnp</URLBase>` +
				`<device><friendlyName>Wrapper</friendlyName><UDN>uuid:wrapper</UDN>` +
				`<deviceList><device><friendlyName>Slashless TV</friendlyName><UDN>uuid:slashless</UDN><serviceList>` +
				`<service><serviceType>` + avTransportType + `</serviceType><controlURL>control</controlURL></service>` +
				`</serviceList></device></deviceList></device></root>`,
			wantAVT: "http://192.0.2.17:49152/upnp/control",
			wantRCS: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dev, err := ParseDeviceDescription(location, []byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if dev.FriendlyName != "Slashless TV" {
				t.Fatalf("friendly name = %q", dev.FriendlyName)
			}
			if dev.AVTransportURL != tc.wantAVT || dev.RenderingControlURL != tc.wantRCS {
				t.Fatalf("URLs = %q, %q; want %q, %q",
					dev.AVTransportURL, dev.RenderingControlURL, tc.wantAVT, tc.wantRCS)
			}
		})
	}
}

// TestRound55DecodeSOAPEnvelopeTolerance covers renderers that omit the SOAP
// 1.1 envelope namespace or spell it with an alternate prefix, default or SOAP
// 1.2 namespace, while payload validation stays intact.
func TestRound55DecodeSOAPEnvelopeTolerance(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		wantLocal string
		wantInner string
	}{
		{
			name:      "soap 1.1 with prefix",
			body:      round55SOAPBody(`<u:PlayResponse xmlns:u="urn:av">OK&amp;well</u:PlayResponse>`),
			wantLocal: "PlayResponse",
			wantInner: "OK&amp;well",
		},
		{
			name:      "soap 1.1 default namespace",
			body:      `<Envelope xmlns="http://schemas.xmlsoap.org/soap/envelope/"><Body><PlayResponse>OK</PlayResponse></Body></Envelope>`,
			wantLocal: "PlayResponse",
			wantInner: "OK",
		},
		{
			name:      "alternate prefix",
			body:      `<SOAP-ENV:Envelope xmlns:SOAP-ENV="http://schemas.xmlsoap.org/soap/envelope/"><SOAP-ENV:Body><PlayResponse>OK</PlayResponse></SOAP-ENV:Body></SOAP-ENV:Envelope>`,
			wantLocal: "PlayResponse",
			wantInner: "OK",
		},
		{
			name:      "soap 1.2 namespace",
			body:      `<Envelope xmlns="http://www.w3.org/2003/05/soap-envelope"><Body><PlayResponse>OK</PlayResponse></Body></Envelope>`,
			wantLocal: "PlayResponse",
			wantInner: "OK",
		},
		{
			name:      "namespace omitted",
			body:      `<Envelope><Body><PlayResponse>OK</PlayResponse></Body></Envelope>`,
			wantLocal: "PlayResponse",
			wantInner: "OK",
		},
		{
			name:      "manufacturer namespace",
			body:      `<tv:Envelope xmlns:tv="urn:vendor:soap"><tv:Body><PlayResponse>OK</PlayResponse></tv:Body></tv:Envelope>`,
			wantLocal: "PlayResponse",
			wantInner: "OK",
		},
		{
			name:      "soap header skipped",
			body:      `<Envelope><Header><seq>1</seq></Header><Body><PlayResponse>OK</PlayResponse></Body></Envelope>`,
			wantLocal: "PlayResponse",
			wantInner: "OK",
		},
		{
			name:      "fault",
			body:      round55SOAPBody(`<s:Fault><faultstring>boom</faultstring></s:Fault>`),
			wantLocal: "Fault",
			wantInner: `<faultstring>boom</faultstring>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message, err := decodeSOAP([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if message.XMLName.Local != tc.wantLocal {
				t.Fatalf("body element = %q, want %q", message.XMLName.Local, tc.wantLocal)
			}
			if message.Inner != tc.wantInner {
				t.Fatalf("inner = %q, want %q", message.Inner, tc.wantInner)
			}
		})
	}

	for _, body := range []string{
		"<not-soap",
		`<html><body>not SOAP</body></html>`,
		`<Envelope/>`,
		`<Envelope><Header>only</Header></Envelope>`,
		`<Envelope><Body></Body></Envelope>`,
		`<Envelope><Body>   </Body></Envelope>`,
		`<Envelope><Body><A/><B/></Body></Envelope>`,
	} {
		if message, err := decodeSOAP([]byte(body)); err == nil {
			t.Fatalf("decodeSOAP(%q) = %+v, want error", body, message)
		}
	}
}

// TestRound55SOAPControlAgainstNamespacelessRenderer drives the full SOAP
// client against a renderer that replies without any envelope namespace and
// verifies responses, faults and unexpected payloads are still validated.
func TestRound55SOAPControlAgainstNamespacelessRenderer(t *testing.T) {
	namespaceless := func(fragment string) string {
		return `<Envelope><Body>` + fragment + `</Body></Envelope>`
	}
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.Path)
		mu.Unlock()
		_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
		switch action {
		case "SetAVTransportURI":
			writeXML(w, http.StatusOK, []byte(namespaceless(`<SetAVTransportURIResponse/>`)))
		case "Play":
			writeXML(w, http.StatusOK, []byte(namespaceless(`<PlayResponse/>`)))
		case "GetPositionInfo":
			writeXML(w, http.StatusOK, []byte(namespaceless(`<GetPositionInfoResponse>`+
				`<TrackDuration>01:00:00</TrackDuration><RelTime>00:10:00.500</RelTime>`+
				`<TrackURI>http://example.test/live.m3u8</TrackURI></GetPositionInfoResponse>`)))
		case "Pause":
			writeXML(w, http.StatusInternalServerError, []byte(namespaceless(`<Fault>`+
				`<faultcode>Client</faultcode><faultstring>Transition not available</faultstring><detail>`+
				`<UPnPError><errorCode>701</errorCode><errorDescription>Transition not available</errorDescription></UPnPError>`+
				`</detail></Fault>`)))
		case "Stop":
			writeXML(w, http.StatusOK, []byte(namespaceless(`<SomethingElse/>`)))
		case "Seek":
			writeXML(w, http.StatusOK, []byte(namespaceless(`<SeekResponse/><Extra/>`)))
		}
	}))
	defer server.Close()

	ctx := t.Context()
	client := NewClient(server.Client())
	control := server.URL + "/control"
	if err := client.SetAVTransportURI(ctx, control, "http://example.test/live.m3u8", "Live & News"); err != nil {
		t.Fatalf("SetAVTransportURI against namespaceless renderer: %v", err)
	}
	if err := client.Play(ctx, control); err != nil {
		t.Fatalf("Play against namespaceless renderer: %v", err)
	}
	position, err := client.GetPositionInfo(ctx, control)
	if err != nil {
		t.Fatalf("GetPositionInfo against namespaceless renderer: %v", err)
	}
	want := PositionInfo{TrackDuration: time.Hour, RelTime: 10*time.Minute + 500*time.Millisecond, TrackURI: "http://example.test/live.m3u8"}
	if position != want {
		t.Fatalf("position = %+v, want %+v", position, want)
	}
	err = client.Pause(ctx, control)
	var fault *SOAPFault
	if !errors.As(err, &fault) || fault.Code != 701 || fault.Description != "Transition not available" {
		t.Fatalf("namespaceless fault = %v", err)
	}
	if !strings.Contains(err.Error(), "UPnP error") {
		t.Fatalf("error = %v", err)
	}
	if err := client.Stop(ctx, control); err == nil || !strings.Contains(err.Error(), "unexpected SOAP response SomethingElse") {
		t.Fatalf("unexpected element error = %v", err)
	}
	if err := client.Seek(ctx, control, 90*time.Second); err == nil ||
		!strings.Contains(err.Error(), "decode Seek SOAP response") || !strings.Contains(err.Error(), "expected one SOAP body element") {
		t.Fatalf("multiple body element error = %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 6 {
		t.Fatalf("requests = %v", requests)
	}
	for _, path := range requests {
		if path != "/control" {
			t.Fatalf("request path = %q", path)
		}
	}
}
