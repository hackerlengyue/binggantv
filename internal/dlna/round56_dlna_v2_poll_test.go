package dlna

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// round56Renderer is a SOAP renderer stub for poll-driven tests. GetTransportInfo
// replies come from a script the test can extend; every other action succeeds
// with an empty body. Requests are counted, never queued, so a monitor polling
// faster than the test drains cannot block the handler.
type round56Renderer struct {
	server *httptest.Server

	mu        sync.Mutex
	states    []string
	polls     int
	actions   []string
	pollReply func(w http.ResponseWriter) bool
}

func round56NewRenderer(t *testing.T) *round56Renderer {
	t.Helper()
	r := &round56Renderer{}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, err := readXMLBody(req.Body); err != nil {
			t.Errorf("read SOAP body: %v", err)
		}
		_, action, _ := strings.Cut(strings.Trim(req.Header.Get("SOAPAction"), `"`), "#")
		if action != "GetTransportInfo" {
			r.mu.Lock()
			r.actions = append(r.actions, action)
			r.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		r.mu.Lock()
		r.polls++
		reply := r.pollReply
		var state string
		if len(r.states) > 0 {
			state = r.states[0]
			r.states = r.states[1:]
		}
		r.actions = append(r.actions, action)
		r.mu.Unlock()
		if reply != nil && reply(w) {
			return
		}
		if state == "" {
			state = "PLAYING"
		}
		writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
			soapArgument("CurrentTransportState", state)+
				"<CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
	}))
	t.Cleanup(r.server.Close)
	return r
}

// push appends transport states served in order by later GetTransportInfo polls.
func (r *round56Renderer) push(states ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.states = append(r.states, states...)
}

func (r *round56Renderer) pollCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.polls
}

func (r *round56Renderer) actionList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.actions...)
}

func (r *round56Renderer) device() Device {
	return Device{
		ID:                  "uuid:" + r.server.URL,
		FriendlyName:        "Round56 TV",
		AVTransportURL:      r.server.URL + "/avt",
		RenderingControlURL: r.server.URL + "/rcs",
	}
}

func round56WaitStatus(t *testing.T, ctrl *Controller, state CastState) CastStatus {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		status := ctrl.Status()
		if status.State == state {
			return status
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("status = %+v, want state %s", ctrl.Status(), state)
	return CastStatus{}
}

func round56WaitPolls(t *testing.T, r *round56Renderer, min int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if r.pollCount() >= min {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("renderer saw %d GetTransportInfo polls, want >= %d", r.pollCount(), min)
}

func round56ExternalCount(external <-chan uint64) int {
	total := 0
	for {
		select {
		case <-external:
			total++
		default:
			return total
		}
	}
}

// round56ExternalIDs drains the callback channel and returns every cast ID it
// delivered, so tests can assert both the count and the IDs without a second
// blocking read.
func round56ExternalIDs(external <-chan uint64) []uint64 {
	var ids []uint64
	for {
		select {
		case id := <-external:
			ids = append(ids, id)
		default:
			return ids
		}
	}
}

// TestRound56QueryAndFragmentControlURLsOnSlashlessURLBase verifies query-only
// and fragment-only control URLs extend a slashless URLBase without inserting
// a spurious separator, while ordinary relative paths keep joining onto it.
func TestRound56QueryAndFragmentControlURLsOnSlashlessURLBase(t *testing.T) {
	const location = "http://192.0.2.10:8080/upnp/description.xml"
	description := func(base, transport, rendering string) string {
		baseXML := ""
		if base != "" {
			baseXML = "<URLBase>" + base + "</URLBase>"
		}
		return `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0">` + baseXML + `<device>` +
			`<friendlyName>Query &amp; TV</friendlyName><UDN>uuid:query</UDN><serviceList>` +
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
			name:    "query-only reference keeps the slashless URLBase path",
			body:    description("http://192.168.1.50:49152/upnp", "?ctl=avt", "?ctl=rcs"),
			wantAVT: "http://192.168.1.50:49152/upnp?ctl=avt",
			wantRCS: "http://192.168.1.50:49152/upnp?ctl=rcs",
		},
		{
			name:    "fragment-only reference keeps the slashless URLBase path",
			body:    description("http://192.168.1.50:49152/upnp", "#frag", "#rcs"),
			wantAVT: "http://192.168.1.50:49152/upnp#frag",
			wantRCS: "http://192.168.1.50:49152/upnp#rcs",
		},
		{
			name:    "path plus query still joins onto the URLBase path",
			body:    description("http://192.168.1.50:49152/upnp", "control?x=1&amp;y=2", "rcs#z"),
			wantAVT: "http://192.168.1.50:49152/upnp/control?x=1&y=2",
			wantRCS: "http://192.168.1.50:49152/upnp/rcs#z",
		},
		{
			name:    "query-only reference on a trailing-slash URLBase",
			body:    description("http://192.0.2.13:9000/base/", "?ctl=avt", "avt"),
			wantAVT: "http://192.0.2.13:9000/base/?ctl=avt",
			wantRCS: "http://192.0.2.13:9000/base/avt",
		},
		{
			name:    "query-only and fragment-only against the description location",
			body:    description("", "?ctl=avt", "#frag"),
			wantAVT: "http://192.0.2.10:8080/upnp/description.xml?ctl=avt",
			wantRCS: "http://192.0.2.10:8080/upnp/description.xml#frag",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dev, err := ParseDeviceDescription(location, []byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if dev.AVTransportURL != tc.wantAVT || dev.RenderingControlURL != tc.wantRCS {
				t.Fatalf("URLs = %q, %q; want %q, %q",
					dev.AVTransportURL, dev.RenderingControlURL, tc.wantAVT, tc.wantRCS)
			}
		})
	}

	for _, ref := range []string{"control", "./avt", "a/b?x=1", "sub/ctl#f"} {
		if !isRelativePathReference(ref) {
			t.Fatalf("isRelativePathReference(%q) = false, want true", ref)
		}
	}
	for _, ref := range []string{"", "?ctl=avt", "#frag", "/root", "//host/x", "http://x/y", "https://x/y"} {
		if isRelativePathReference(ref) {
			t.Fatalf("isRelativePathReference(%q) = true, want false", ref)
		}
	}
}

// TestRound56QueryOnlyControlURLCastIntegration resolves a query-only control
// URL against a live description server and casts through it, proving requests
// land on the exact published endpoint without an inserted slash.
func TestRound56QueryOnlyControlURLCastIntegration(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/upnp/description.xml" {
			writeXML(w, http.StatusOK, []byte(`<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0">`+
				`<URLBase>`+serverURL+`/upnp</URLBase><device>`+
				`<friendlyName>Query TV</friendlyName><UDN>uuid:query-live</UDN><serviceList>`+
				`<service><serviceType>`+avTransportType+`</serviceType><controlURL>?ctl=avt</controlURL></service>`+
				`</serviceList></device></root>`))
			return
		}
		mu.Lock()
		paths = append(paths, r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	serverURL = server.URL

	body := `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0">` +
		`<URLBase>` + server.URL + `/upnp</URLBase><device>` +
		`<friendlyName>Query TV</friendlyName><UDN>uuid:query-live</UDN><serviceList>` +
		`<service><serviceType>` + avTransportType + `</serviceType><controlURL>?ctl=avt</controlURL></service>` +
		`</serviceList></device></root>`
	dev, err := ParseDeviceDescription(server.URL+"/upnp/description.xml", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if want := server.URL + "/upnp?ctl=avt"; dev.AVTransportURL != want {
		t.Fatalf("AVTransport URL = %q, want %q", dev.AVTransportURL, want)
	}
	ctrl := NewController(NewClient(server.Client()))
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
	if err := ctrl.Cast(t.Context(), *dev, "Query", "http://example.test/live.m3u8", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"/upnp?ctl=avt", "/upnp?ctl=avt"}
	if len(paths) != len(want) || paths[0] != want[0] || paths[1] != want[1] {
		t.Fatalf("control paths = %v, want %v", paths, want)
	}
}

// TestRound56ServiceType2DiscoveryAndForwarding covers devices advertising the
// UPnP 2.0 service versions: discovery records the advertised type and every
// SOAP call repeats it in the SOAPAction header and envelope namespace, with
// struct-literal devices still defaulting to the :1 service types.
func TestRound56ServiceType2DiscoveryAndForwarding(t *testing.T) {
	description := func(avtService, rcsService string) string {
		return `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device>` +
			`<friendlyName>V2 TV</friendlyName><UDN>uuid:v2</UDN><serviceList>` +
			`<service><serviceType>` + avtService + `</serviceType><controlURL>avt</controlURL></service>` +
			`<service><serviceType>` + rcsService + `</serviceType><controlURL>rcs</controlURL></service>` +
			`</serviceList></device></root>`
	}

	t.Run("both services v2", func(t *testing.T) {
		device := round55NewDevice(t, func(action string, w http.ResponseWriter) bool {
			switch action {
			case "GetTransportInfo":
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransport2Type, "GetTransportInfoResponse",
					soapArgument("CurrentTransportState", "PLAYING")+
						"<CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
				return true
			case "GetPositionInfo":
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransport2Type, "GetPositionInfoResponse",
					"<TrackDuration>01:00:00</TrackDuration><RelTime>00:10:00</RelTime><TrackURI>http://example.test/live.m3u8</TrackURI>"))
				return true
			}
			return false
		})
		dev, err := ParseDeviceDescription(device.server.URL+"/upnp/description.xml",
			[]byte(description(avTransport2Type, renderingControl2Type)))
		if err != nil {
			t.Fatal(err)
		}
		if dev.AVTransportServiceType != avTransport2Type || dev.RenderingControlServiceType != renderingControl2Type {
			t.Fatalf("advertised service types = %q, %q", dev.AVTransportServiceType, dev.RenderingControlServiceType)
		}
		if dev.AVTransportService() != avTransport2Type || dev.RenderingControlService() != renderingControl2Type {
			t.Fatalf("normalized service types = %q, %q", dev.AVTransportService(), dev.RenderingControlService())
		}
		if want := device.server.URL + "/upnp/avt"; dev.AVTransportURL != want {
			t.Fatalf("AVTransport URL = %q, want %q", dev.AVTransportURL, want)
		}

		client := NewClient(device.server.Client())
		ctrl := NewController(client)
		t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
		if err := ctrl.Cast(t.Context(), *dev, "V2", "http://example.test/live.m3u8", nil, false, nil); err != nil {
			t.Fatal(err)
		}
		calls := round55ExpectCalls(t, device, "SetAVTransportURI", "Play")
		if calls[0].soapAction != `"`+avTransport2Type+`#SetAVTransportURI"` {
			t.Fatalf("SetAVTransportURI SOAPAction = %q", calls[0].soapAction)
		}
		for _, want := range []string{
			`<u:SetAVTransportURI xmlns:u="` + avTransport2Type + `">`,
			`<InstanceID>0</InstanceID>`,
		} {
			if !strings.Contains(calls[0].body, want) {
				t.Fatalf("SetAVTransportURI body missing %q: %s", want, calls[0].body)
			}
		}
		if calls[1].soapAction != `"`+avTransport2Type+`#Play"` {
			t.Fatalf("Play SOAPAction = %q", calls[1].soapAction)
		}

		if err := ctrl.SetVolume(t.Context(), 30); err != nil {
			t.Fatal(err)
		}
		volume := round55ExpectCalls(t, device, "SetVolume")[0]
		if volume.soapAction != `"`+renderingControl2Type+`#SetVolume"` {
			t.Fatalf("SetVolume SOAPAction = %q", volume.soapAction)
		}
		if !strings.Contains(volume.body, `<u:SetVolume xmlns:u="`+renderingControl2Type+`">`) ||
			!strings.Contains(volume.body, "<Channel>Master</Channel>") {
			t.Fatalf("SetVolume body = %s", volume.body)
		}

		info, err := client.GetTransportInfoWithService(t.Context(), dev.AVTransportURL, dev.AVTransportService())
		if err != nil || info != (TransportInfo{"PLAYING", "OK", "1"}) {
			t.Fatalf("GetTransportInfo = %+v, %v", info, err)
		}
		poll := round55ExpectCalls(t, device, "GetTransportInfo")[0]
		if poll.soapAction != `"`+avTransport2Type+`#GetTransportInfo"` {
			t.Fatalf("GetTransportInfo SOAPAction = %q", poll.soapAction)
		}
		if !strings.Contains(poll.body, `<u:GetTransportInfo xmlns:u="`+avTransport2Type+`">`) ||
			!strings.Contains(poll.body, "<InstanceID>0</InstanceID>") {
			t.Fatalf("GetTransportInfo body = %s", poll.body)
		}

		position, err := client.GetPositionInfoWithService(t.Context(), dev.AVTransportURL, dev.AVTransportService())
		if err != nil || position != (PositionInfo{TrackDuration: time.Hour, RelTime: 10 * time.Minute, TrackURI: "http://example.test/live.m3u8"}) {
			t.Fatalf("GetPositionInfo = %+v, %v", position, err)
		}
		if call := round55ExpectCalls(t, device, "GetPositionInfo")[0]; call.soapAction != `"`+avTransport2Type+`#GetPositionInfo"` {
			t.Fatalf("GetPositionInfo SOAPAction = %q", call.soapAction)
		}

		if err := ctrl.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if stop := round55ExpectCalls(t, device, "Stop")[0]; stop.soapAction != `"`+avTransport2Type+`#Stop"` {
			t.Fatalf("Stop SOAPAction = %q", stop.soapAction)
		}
	})

	t.Run("avtransport v2 with rendering control v1", func(t *testing.T) {
		device := round55NewDevice(t, nil)
		dev, err := ParseDeviceDescription(device.server.URL+"/upnp/description.xml",
			[]byte(description(avTransport2Type, renderingControlType)))
		if err != nil {
			t.Fatal(err)
		}
		ctrl := NewController(NewClient(device.server.Client()))
		t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
		if err := ctrl.Cast(t.Context(), *dev, "Mixed", "http://example.test/live.m3u8", nil, false, nil); err != nil {
			t.Fatal(err)
		}
		calls := round55ExpectCalls(t, device, "SetAVTransportURI", "Play")
		if calls[0].soapAction != `"`+avTransport2Type+`#SetAVTransportURI"` {
			t.Fatalf("SetAVTransportURI SOAPAction = %q", calls[0].soapAction)
		}
		if err := ctrl.SetVolume(t.Context(), 10); err != nil {
			t.Fatal(err)
		}
		if volume := round55ExpectCalls(t, device, "SetVolume")[0]; volume.soapAction != `"`+renderingControlType+`#SetVolume"` {
			t.Fatalf("SetVolume SOAPAction = %q, want the advertised :1 rendering service", volume.soapAction)
		}
	})

	t.Run("struct literal device defaults to v1", func(t *testing.T) {
		device := round55NewDevice(t, nil)
		ctrl := NewController(NewClient(device.server.Client()))
		t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
		dev := Device{
			ID:                  "uuid:literal-default",
			FriendlyName:        "Literal TV",
			AVTransportURL:      device.server.URL + "/avt",
			RenderingControlURL: device.server.URL + "/rcs",
		}
		if dev.AVTransportService() != avTransportType || dev.RenderingControlService() != renderingControlType {
			t.Fatalf("literal device services = %q, %q", dev.AVTransportService(), dev.RenderingControlService())
		}
		if err := ctrl.Cast(t.Context(), dev, "Literal", "http://example.test/live.m3u8", nil, false, nil); err != nil {
			t.Fatal(err)
		}
		calls := round55ExpectCalls(t, device, "SetAVTransportURI", "Play")
		if calls[0].soapAction != `"`+avTransportType+`#SetAVTransportURI"` || calls[1].soapAction != `"`+avTransportType+`#Play"` {
			t.Fatalf("default SOAPActions = %q, %q", calls[0].soapAction, calls[1].soapAction)
		}
	})
}

// TestRound56GetTransportInfoParsing covers the GetTransportInfo response
// parser: full fields, trimming, missing optional fields, malformed payloads
// and error surfaces, including the :1 default SOAPAction.
func TestRound56GetTransportInfoParsing(t *testing.T) {
	response := func(inner string) string {
		return string(BuildSOAPEnvelope(avTransport2Type, "GetTransportInfoResponse", inner))
	}
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		want       TransportInfo
		wantErrSub string
	}{
		{
			name:   "full response",
			status: http.StatusOK,
			body: response(soapArgument("CurrentTransportState", "PLAYING") +
				"<CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"),
			want: TransportInfo{"PLAYING", "OK", "1"},
		},
		{
			name:   "no media present",
			status: http.StatusOK,
			body: response(soapArgument("CurrentTransportState", "NO_MEDIA_PRESENT") +
				"<CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"),
			want: TransportInfo{"NO_MEDIA_PRESENT", "OK", "1"},
		},
		{
			name:   "whitespace trimmed and optional fields missing",
			status: http.StatusOK,
			body:   response("<CurrentTransportState>  PAUSED_PLAYBACK  </CurrentTransportState>"),
			want:   TransportInfo{"PAUSED_PLAYBACK", "", ""},
		},
		{
			name:   "entity decoded values",
			status: http.StatusOK,
			body:   response("<CurrentTransportState>STOPPED&amp;X</CurrentTransportState><CurrentSpeed> 2 </CurrentSpeed>"),
			want:   TransportInfo{"STOPPED&X", "", "2"},
		},
		{
			name:       "empty successful body",
			status:     http.StatusOK,
			wantErrSub: "no transport information",
		},
		{
			name:       "empty 204 body",
			status:     http.StatusNoContent,
			wantErrSub: "no transport information",
		},
		{
			name:   "soap fault",
			status: http.StatusInternalServerError,
			body: round55SOAPBody(`<s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail>` +
				`<UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>701</errorCode>` +
				`<errorDescription>Transition not available</errorDescription></UPnPError></detail></s:Fault>`),
			wantErrSub: "UPnP error 701",
		},
		{
			name:       "unexpected response element",
			status:     http.StatusOK,
			body:       string(BuildSOAPEnvelope(avTransport2Type, "SomethingElseResponse", "")),
			wantErrSub: "unexpected SOAP response SomethingElse",
		},
		{
			name:       "malformed envelope",
			status:     http.StatusOK,
			body:       "<not-soap",
			wantErrSub: "decode GetTransportInfo SOAP response",
		},
		{
			name:       "plain http error",
			status:     http.StatusBadGateway,
			body:       "boom & <broken>",
			wantErrSub: "HTTP 502",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			info, err := NewClient(server.Client()).GetTransportInfoWithService(t.Context(), server.URL, avTransport2Type)
			if tc.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("GetTransportInfo = %+v, %v; want error containing %q", info, err, tc.wantErrSub)
				}
				if info != (TransportInfo{}) {
					t.Fatalf("partial transport info returned with error: %+v", info)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if info != tc.want {
				t.Fatalf("transport info = %+v, want %+v", info, tc.want)
			}
		})
	}

	t.Run("fault is a typed SOAPFault", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeSOAPFault(w, 701, "Transition not available")
		}))
		defer server.Close()
		_, err := NewClient(server.Client()).GetTransportInfo(t.Context(), server.URL)
		var fault *SOAPFault
		if !errors.As(err, &fault) || fault.Code != 701 || fault.Description != "Transition not available" {
			t.Fatalf("GetTransportInfo fault = %v", err)
		}
	})

	t.Run("default call sends the v1 service type", func(t *testing.T) {
		var action, body string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			action = r.Header.Get("SOAPAction")
			raw, _ := readXMLBody(r.Body)
			body = string(raw)
			writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
				soapArgument("CurrentTransportState", "PLAYING")+
					"<CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
		}))
		defer server.Close()
		info, err := NewClient(server.Client()).GetTransportInfo(t.Context(), server.URL)
		if err != nil || info != (TransportInfo{"PLAYING", "OK", "1"}) {
			t.Fatalf("GetTransportInfo = %+v, %v", info, err)
		}
		if action != `"`+avTransportType+`#GetTransportInfo"` {
			t.Fatalf("SOAPAction = %q", action)
		}
		if !strings.Contains(body, `<u:GetTransportInfo xmlns:u="`+avTransportType+`">`) ||
			!strings.Contains(body, "<InstanceID>0</InstanceID>") {
			t.Fatalf("request body = %s", body)
		}
	})
}

// TestRound56ExternalStopRetiresSession verifies the casting monitor retires
// the session after two consecutive clean STOPPED reports: the relay stops,
// the device claim is released, the controller returns to idle with a clean
// status and OnExternalStop receives the cast ID — all without sending a
// SOAP Stop to a renderer that already stopped.
func TestRound56ExternalStopRetiresSession(t *testing.T) {
	r := round56NewRenderer(t)
	r.push("STOPPED", "STOPPED")
	ctrl := NewController(NewClient(r.server.Client()))
	ctrl.SetPollInterval(10 * time.Millisecond)
	external := make(chan uint64, 4)
	ctrl.SetOnExternalStop(func(castID uint64) { external <- castID })
	var relayStops atomic.Int32
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	dev := r.device()
	if err := ctrl.Cast(t.Context(), dev, "Round56", "http://example.test/live.m3u8", nil, true,
		func(context.Context, string, map[string]string) (string, func(), error) {
			return "http://192.0.2.60:9000/relay.m3u8", func() { relayStops.Add(1) }, nil
		}); err != nil {
		t.Fatal(err)
	}
	castID := ctrl.ActiveCastID()
	if castID == 0 {
		t.Fatal("active cast ID is zero")
	}

	status := round56WaitStatus(t, ctrl, CastIdle)
	if status != (CastStatus{State: CastIdle}) {
		t.Fatalf("status after external stop = %+v", status)
	}
	if id := receive(t, external); id != castID {
		t.Fatalf("OnExternalStop cast ID = %d, want %d", id, castID)
	}
	if relayStops.Load() != 1 {
		t.Fatalf("relay stopped %d times, want 1", relayStops.Load())
	}
	if ctrl.ActiveCastID() != 0 {
		t.Fatal("session stayed active after external stop")
	}
	if polls := r.pollCount(); polls != 2 {
		t.Fatalf("GetTransportInfo polls = %d, want exactly 2", polls)
	}
	for _, action := range r.actionList() {
		if action == "Stop" {
			t.Fatalf("controller sent SOAP actions %v; external teardown must not Stop the renderer", r.actionList())
		}
	}

	// The device claim was released: a fresh controller can cast immediately.
	other := NewController(NewClient(r.server.Client()))
	t.Cleanup(func() { _ = other.Stop(context.Background()) })
	if err := other.Cast(t.Context(), dev, "Again", "http://example.test/live.m3u8", nil, false, nil); err != nil {
		t.Fatalf("cast after external stop = %v", err)
	}
}

// TestRound56TransientStopDoesNotRetireSession verifies a single STOPPED
// report followed by playback does not tear the cast down: only two
// consecutive clean stop reports retire the session.
func TestRound56TransientStopDoesNotRetireSession(t *testing.T) {
	r := round56NewRenderer(t)
	for range 5 {
		r.push("STOPPED", "PLAYING")
	}
	ctrl := NewController(NewClient(r.server.Client()))
	ctrl.SetPollInterval(10 * time.Millisecond)
	external := make(chan uint64, 4)
	ctrl.SetOnExternalStop(func(castID uint64) { external <- castID })
	var relayStops atomic.Int32
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	if err := ctrl.Cast(t.Context(), r.device(), "Transient", "http://example.test/live.m3u8", nil, true,
		func(context.Context, string, map[string]string) (string, func(), error) {
			return "http://192.0.2.61:9000/relay.m3u8", func() { relayStops.Add(1) }, nil
		}); err != nil {
		t.Fatal(err)
	}
	castID := ctrl.ActiveCastID()

	round56WaitPolls(t, r, 10)
	if status := ctrl.Status(); status.State != CastCasting {
		t.Fatalf("transient stops ended the cast: %+v", status)
	}
	if n := round56ExternalCount(external); n != 0 {
		t.Fatalf("OnExternalStop fired %d times after transient stops", n)
	}
	if relayStops.Load() != 0 {
		t.Fatalf("relay stopped %d times while casting", relayStops.Load())
	}

	r.push("STOPPED", "STOPPED")
	round56WaitStatus(t, ctrl, CastIdle)
	if id := receive(t, external); id != castID {
		t.Fatalf("OnExternalStop cast ID = %d, want %d", id, castID)
	}
	if relayStops.Load() != 1 {
		t.Fatalf("relay stopped %d times, want exactly 1 at teardown", relayStops.Load())
	}
}

// TestRound56PollFailuresNeverRetireSession verifies renderers that answer
// PLAYING, fail with SOAP or HTTP errors, or do not support GetTransportInfo
// never prematurely stop an active cast through the monitor.
func TestRound56PollFailuresNeverRetireSession(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(r *round56Renderer)
	}{
		{
			name:  "renderer always playing",
			setup: nil,
		},
		{
			name: "unsupported empty 204 replies",
			setup: func(r *round56Renderer) {
				r.pollReply = func(w http.ResponseWriter) bool {
					w.WriteHeader(http.StatusNoContent)
					return true
				}
			},
		},
		{
			name: "soap fault on every poll",
			setup: func(r *round56Renderer) {
				r.pollReply = func(w http.ResponseWriter) bool {
					writeSOAPFault(w, 701, "Transition not available")
					return true
				}
			},
		},
		{
			name: "plain http 500 on every poll",
			setup: func(r *round56Renderer) {
				r.pollReply = func(w http.ResponseWriter) bool {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = io.WriteString(w, "boom & <broken>")
					return true
				}
			},
		},
		{
			name: "single stop report then soap errors",
			setup: func(r *round56Renderer) {
				var calls atomic.Int32
				r.push("STOPPED")
				r.pollReply = func(w http.ResponseWriter) bool {
					if calls.Add(1) > 1 {
						writeSOAPFault(w, 701, "Transition not available")
						return true
					}
					return false
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := round56NewRenderer(t)
			if tc.setup != nil {
				tc.setup(r)
			}
			ctrl := NewController(NewClient(r.server.Client()))
			ctrl.SetPollInterval(10 * time.Millisecond)
			external := make(chan uint64, 4)
			ctrl.SetOnExternalStop(func(castID uint64) { external <- castID })
			t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

			if err := ctrl.Cast(t.Context(), r.device(), "Steady", "http://example.test/live.m3u8", nil, false, nil); err != nil {
				t.Fatal(err)
			}
			castID := ctrl.ActiveCastID()
			round56WaitPolls(t, r, 8)
			if status := ctrl.Status(); status.State != CastCasting {
				t.Fatalf("poll failures ended the cast: %+v", status)
			}
			if n := round56ExternalCount(external); n != 0 {
				t.Fatalf("OnExternalStop fired %d times on poll failures", n)
			}
			if ctrl.ActiveCastID() != castID {
				t.Fatal("poll failures dropped the active session")
			}

			// A normal Stop still ends the cast and is the only teardown path.
			if err := ctrl.Stop(t.Context()); err != nil {
				t.Fatal(err)
			}
			round56WaitStatus(t, ctrl, CastIdle)
			if n := round56ExternalCount(external); n != 0 {
				t.Fatalf("OnExternalStop fired %d times after a local Stop", n)
			}
			actions := r.actionList()
			if len(actions) == 0 || actions[len(actions)-1] != "Stop" {
				t.Fatalf("SOAP actions = %v, want a local Stop to end the cast", actions)
			}
		})
	}
}

// TestRound56StopAndCloseCancelTheMonitor verifies the monitor stops polling
// once Stop or Close ends the session, that Close sends no SOAP command and
// releases the device claim, and that neither reports an external stop.
func TestRound56StopAndCloseCancelTheMonitor(t *testing.T) {
	t.Run("Stop cancels the monitor", func(t *testing.T) {
		r := round56NewRenderer(t)
		ctrl := NewController(NewClient(r.server.Client()))
		ctrl.SetPollInterval(10 * time.Millisecond)
		external := make(chan uint64, 4)
		ctrl.SetOnExternalStop(func(castID uint64) { external <- castID })
		t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
		if err := ctrl.Cast(t.Context(), r.device(), "Stopping", "http://example.test/live.m3u8", nil, false, nil); err != nil {
			t.Fatal(err)
		}
		round56WaitPolls(t, r, 3)
		if err := ctrl.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		round56WaitStatus(t, ctrl, CastIdle)
		before := r.pollCount()
		time.Sleep(80 * time.Millisecond)
		if after := r.pollCount(); after != before {
			t.Fatalf("monitor kept polling after Stop: %d -> %d", before, after)
		}
		if n := round56ExternalCount(external); n != 0 {
			t.Fatalf("OnExternalStop fired %d times after a local Stop", n)
		}
	})

	t.Run("Close ends the session without SOAP and releases the claim", func(t *testing.T) {
		r := round56NewRenderer(t)
		ctrl := NewController(NewClient(r.server.Client()))
		ctrl.SetPollInterval(10 * time.Millisecond)
		external := make(chan uint64, 4)
		ctrl.SetOnExternalStop(func(castID uint64) { external <- castID })
		dev := r.device()
		if err := ctrl.Cast(t.Context(), dev, "Closing", "http://example.test/live.m3u8", nil, false, nil); err != nil {
			t.Fatal(err)
		}
		round56WaitPolls(t, r, 3)
		ctrl.Close()
		round56WaitStatus(t, ctrl, CastIdle)
		before := r.pollCount()
		time.Sleep(80 * time.Millisecond)
		if after := r.pollCount(); after != before {
			t.Fatalf("monitor kept polling after Close: %d -> %d", before, after)
		}
		if n := round56ExternalCount(external); n != 0 {
			t.Fatalf("OnExternalStop fired %d times after Close", n)
		}
		for _, action := range r.actionList() {
			if action == "Stop" {
				t.Fatalf("Close sent SOAP actions %v; it must not command the renderer", r.actionList())
			}
		}
		other := NewController(NewClient(r.server.Client()))
		t.Cleanup(other.Close)
		if err := other.Cast(t.Context(), dev, "AfterClose", "http://example.test/live.m3u8", nil, false, nil); err != nil {
			t.Fatalf("cast after Close = %v; the device claim was not released", err)
		}
	})
}

// TestRound56ExternalStopFiresForCurrentCastOnly casts twice: the superseded
// session's monitor is canceled before it can report, and the teardown fires
// exactly once, with the ID of the cast that is actually active.
func TestRound56ExternalStopFiresForCurrentCastOnly(t *testing.T) {
	r := round56NewRenderer(t)
	ctrl := NewController(NewClient(r.server.Client()))
	external := make(chan uint64, 4)
	ctrl.SetOnExternalStop(func(castID uint64) { external <- castID })
	var relayStops atomic.Int32
	relay := func(context.Context, string, map[string]string) (string, func(), error) {
		return "http://192.0.2.62:9000/relay.m3u8", func() { relayStops.Add(1) }, nil
	}
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
	dev := r.device()

	// The first session's monitor ticks too slowly to ever poll before the
	// superseding cast retires it.
	ctrl.SetPollInterval(200 * time.Millisecond)
	if err := ctrl.Cast(t.Context(), dev, "First", "http://example.test/first.m3u8", nil, true, relay); err != nil {
		t.Fatal(err)
	}
	firstID := ctrl.ActiveCastID()

	ctrl.SetPollInterval(10 * time.Millisecond)
	if err := ctrl.Cast(t.Context(), dev, "Second", "http://example.test/second.m3u8", nil, true, relay); err != nil {
		t.Fatal(err)
	}
	secondID := ctrl.ActiveCastID()
	if firstID == 0 || secondID == 0 || firstID == secondID {
		t.Fatalf("cast IDs = %d, %d", firstID, secondID)
	}

	round56WaitPolls(t, r, 2)
	r.push("STOPPED", "STOPPED")
	// Block on the callback first so stopRelay and OnExternalStop have both
	// completed after CastIdle is published (avoiding scheduler-jitter flake).
	gotID := receive(t, external)
	round56WaitStatus(t, ctrl, CastIdle)
	if gotID != secondID {
		t.Fatalf("OnExternalStop cast ID = %d, want the current cast %d", gotID, secondID)
	}
	if extra := round56ExternalCount(external); extra != 0 {
		t.Fatalf("OnExternalStop fired %d extra times, want 0", extra)
	}
	if relayStops.Load() != 2 {
		t.Fatalf("relays stopped %d times, want 2 (superseded session and external teardown)", relayStops.Load())
	}
}

// TestRound56SetOnExternalStopLiveUpdateAndImmediateRecast verifies that:
// 1. Updating or clearing SetOnExternalStop(nil) while a cast is already active takes effect.
// 2. Observing CastIdle after external teardown or Close immediately allows re-casting
//    without spurious ErrDeviceClaimed even while stopRelay is still blocked.
func TestRound56SetOnExternalStopLiveUpdateAndImmediateRecast(t *testing.T) {
	r := round56NewRenderer(t)
	r.push("PLAYING")
	ctrl := NewController(NewClient(r.server.Client()))
	ctrl.SetPollInterval(10 * time.Millisecond)

	var (
		relay1Once sync.Once
		relay1Gate = make(chan struct{})
		closeGate1 = func() { relay1Once.Do(func() { close(relay1Gate) }) }
		relay2Once sync.Once
		relay2Gate = make(chan struct{})
		closeGate2 = func() { relay2Once.Do(func() { close(relay2Gate) }) }
	)
	// Always unblock relay gates before ctrl.Close cleanup runs so a failure
	// anywhere in the test can never hang t.Cleanup.
	t.Cleanup(func() {
		closeGate1()
		closeGate2()
		ctrl.Close()
	})

	oldCalls := atomic.Int32{}
	newCh := make(chan uint64, 4)
	ctrl.SetOnExternalStop(func(uint64) { oldCalls.Add(1) })

	relay1Entered := make(chan struct{}, 1)
	relay1 := func(context.Context, string, map[string]string) (string, func(), error) {
		return "http://192.0.2.62:9000/live.ts", func() {
			select {
			case relay1Entered <- struct{}{}:
			default:
			}
			<-relay1Gate
		}, nil
	}

	dev := r.device()
	if err := ctrl.Cast(t.Context(), dev, "Live", "http://example.test/live.m3u8", nil, true, relay1); err != nil {
		t.Fatal(err)
	}
	firstID := ctrl.ActiveCastID()

	// 1a. Replace callback while session is already active; old callback must not fire.
	ctrl.SetOnExternalStop(func(id uint64) { newCh <- id })

	r.push("STOPPED", "STOPPED")
	round56WaitStatus(t, ctrl, CastIdle)
	select {
	case <-relay1Entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for external-stop teardown to enter stopRelay")
	}

	// 2a. Even while external-stop's stopRelay is still blocked, CastIdle must
	// already have released the device claim so an immediate re-cast succeeds.
	recastRelay := func(context.Context, string, map[string]string) (string, func(), error) {
		return "http://192.0.2.62:9000/live2.ts", func() {}, nil
	}
	if err := ctrl.Cast(t.Context(), dev, "Recast", "http://example.test/live2.m3u8", nil, true, recastRelay); err != nil {
		t.Fatalf("immediate recast after external CastIdle failed: %v", err)
	}
	closeGate1()

	if got := receive(t, newCh); got != firstID {
		t.Fatalf("updated OnExternalStop cast ID = %d, want %d", got, firstID)
	}
	if oldCalls.Load() != 0 {
		t.Fatalf("replaced old callback fired %d times, want 0", oldCalls.Load())
	}

	// 1b. Clear SetOnExternalStop(nil) while the second cast is active, then
	// trigger an external stop and verify no callback fires.
	ctrl.SetOnExternalStop(nil)
	r.push("STOPPED", "STOPPED")
	round56WaitStatus(t, ctrl, CastIdle)
	time.Sleep(30 * time.Millisecond)
	if extra := round56ExternalCount(newCh); extra != 0 {
		t.Fatalf("cleared OnExternalStop(nil) still fired %d times", extra)
	}

	// 2b. Verify Close() releases the device claim before CastIdle even while
	// Close()'s own stopRelay is blocked.
	relay2Entered := make(chan struct{}, 1)
	relay2 := func(context.Context, string, map[string]string) (string, func(), error) {
		return "http://192.0.2.62:9000/live3.ts", func() {
			select {
			case relay2Entered <- struct{}{}:
			default:
			}
			<-relay2Gate
		}, nil
	}
	if err := ctrl.Cast(t.Context(), dev, "Third", "http://example.test/live3.m3u8", nil, true, relay2); err != nil {
		t.Fatalf("third cast failed: %v", err)
	}
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		ctrl.Close()
	}()
	select {
	case <-relay2Entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Close() to enter stopRelay")
	}
	if ctrl.Status().State != CastIdle {
		t.Fatalf("status while Close stopRelay blocked = %v, want CastIdle", ctrl.Status().State)
	}
	// Immediate re-cast while Close()'s stopRelay is still blocked must succeed.
	if err := ctrl.Cast(t.Context(), dev, "Fourth", "http://example.test/live4.m3u8", nil, true, recastRelay); err != nil {
		t.Fatalf("immediate recast while Close stopRelay blocked failed: %v", err)
	}
	closeGate2()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Close() to return")
	}
}

// TestRound56MonitorSkipsPollsWhileGateHeld verifies the monitor skips ticks
// while a user command holds the gate: skipped ticks neither poll the renderer
// nor count as stop reports, and the stop streak survives them.
func TestRound56MonitorSkipsPollsWhileGateHeld(t *testing.T) {
	r := round56NewRenderer(t)
	for range 20 {
		r.push("STOPPED")
	}
	ctrl := NewController(NewClient(r.server.Client()))
	ctrl.SetPollInterval(100 * time.Millisecond)
	external := make(chan uint64, 4)
	ctrl.SetOnExternalStop(func(castID uint64) { external <- castID })
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	if err := ctrl.Cast(t.Context(), r.device(), "Gated", "http://example.test/live.m3u8", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	castID := ctrl.ActiveCastID()

	releaseGate := round55HoldGate(t, ctrl)
	defer releaseGate()
	// At most one poll can complete before the gate is held; while it is held
	// every tick is skipped, so no second stop report can arrive.
	time.Sleep(220 * time.Millisecond)
	held := r.pollCount()
	if held > 1 {
		t.Fatalf("renderer saw %d polls before the gate was held", held)
	}
	if status := ctrl.Status(); status.State != CastCasting {
		t.Fatalf("status while the gate is held = %+v", status)
	}
	if n := round56ExternalCount(external); n != 0 {
		t.Fatalf("OnExternalStop fired %d times while the gate was held", n)
	}

	releaseGate()
	round56WaitStatus(t, ctrl, CastIdle)
	if id := receive(t, external); id != castID {
		t.Fatalf("OnExternalStop cast ID = %d, want %d", id, castID)
	}
	if polls := r.pollCount(); polls != 2 {
		t.Fatalf("GetTransportInfo polls = %d, want exactly 2 (skipped ticks never reported)", polls)
	}
}

// TestRound56ExternalStopAgainstBuiltInReceiver drives the full SOAP stack
// against the package's own renderer: a locally reported stop retires the cast
// and releases the device for a follow-up cast.
func TestRound56ExternalStopAgainstBuiltInReceiver(t *testing.T) {
	dev, receiver := startTestReceiver(t, nil)
	ctrl := NewController(nil)
	ctrl.SetPollInterval(10 * time.Millisecond)
	external := make(chan uint64, 1)
	ctrl.SetOnExternalStop(func(castID uint64) { external <- castID })
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	if err := ctrl.Cast(t.Context(), dev, "Receiver56", "http://example.test/live.m3u8", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	castID := ctrl.ActiveCastID()

	// The TV stopped playback on its own (remote control or standby).
	receiver.SetTransportState("STOPPED")
	status := round56WaitStatus(t, ctrl, CastIdle)
	if status != (CastStatus{State: CastIdle}) {
		t.Fatalf("status after the receiver stopped = %+v", status)
	}
	if id := receive(t, external); id != castID {
		t.Fatalf("OnExternalStop cast ID = %d, want %d", id, castID)
	}
	if ctrl.ActiveCastID() != 0 {
		t.Fatal("session stayed active after the receiver stopped")
	}
	if err := ctrl.Cast(t.Context(), dev, "Again", "http://example.test/live2.m3u8", nil, false, nil); err != nil {
		t.Fatalf("cast after external stop = %v", err)
	}
}

type round56BlockingTransport struct {
	base         http.RoundTripper
	blockAction  string
	enteredOnce  sync.Once
	entered      chan struct{}
	release      <-chan struct{}
}

func (rt *round56BlockingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	_, action, _ := strings.Cut(strings.Trim(req.Header.Get("SOAPAction"), `"`), "#")
	if action == rt.blockAction {
		rt.enteredOnce.Do(func() { close(rt.entered) })
		<-rt.release
	}
	return rt.base.RoundTrip(req)
}

// TestRound56StopDeadlineWhileGateHeldBySlowSOAP verifies Stop(ctx) honors ctx's
// deadline when a slow or offline TV SOAP request holds the command gate, instead
// of blocking past ctx.Done() for the full SOAP timeout.
func TestRound56StopDeadlineWhileGateHeldBySlowSOAP(t *testing.T) {
	t.Run("active cast with slow SOAP command holding gate", func(t *testing.T) {
		r := round56NewRenderer(t)
		releasePause := make(chan struct{})
		unblockPause := sync.OnceFunc(func() { close(releasePause) })
		t.Cleanup(unblockPause)

		rt := &round56BlockingTransport{
			base:        r.server.Client().Transport,
			blockAction: "Pause",
			entered:     make(chan struct{}),
			release:     releasePause,
		}
		httpClient := &http.Client{Transport: rt}
		ctrl := NewController(NewClient(httpClient))
		ctrl.SetPollInterval(time.Hour)
		t.Cleanup(func() {
			unblockPause()
			ctrl.Close()
		})

		var relayStops atomic.Int32
		dev := r.device()
		if err := ctrl.Cast(t.Context(), dev, "SlowGate", "http://example.test/live.m3u8", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return "http://192.0.2.70:9000/relay.m3u8", func() { relayStops.Add(1) }, nil
			}); err != nil {
			t.Fatal(err)
		}

		pauseDone := make(chan error, 1)
		go func() { pauseDone <- ctrl.Pause(t.Context()) }()
		receive(t, rt.entered)

		stopCtx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := ctrl.Stop(stopCtx)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Stop(short deadline) = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("Stop(short deadline) blocked for %v while slow SOAP held gate, want < 500ms", elapsed)
		}
		if status := ctrl.Status(); status.State != CastCasting || status.DeviceID != dev.ID {
			t.Fatalf("status after timed-out Stop = %+v, want CastCasting", status)
		}
		if ctrl.ActiveCastID() == 0 {
			t.Fatal("active cast ID cleared after timed-out Stop")
		}
		if relayStops.Load() != 0 {
			t.Fatalf("relay stopped %d times after timed-out Stop, want 0", relayStops.Load())
		}

		unblockPause()
		receive(t, pauseDone)
		if err := ctrl.Stop(t.Context()); err != nil {
			t.Fatalf("follow-up Stop failed: %v", err)
		}
		if relayStops.Load() != 1 {
			t.Fatalf("relay stopped %d times after clean Stop, want 1", relayStops.Load())
		}
	})

	t.Run("offline Cast cleanup holding gate", func(t *testing.T) {
		setEntered := make(chan struct{})
		releaseStop := make(chan struct{})
		unblockStop := sync.OnceFunc(func() { close(releaseStop) })
		t.Cleanup(unblockStop)

		var setOnce sync.Once
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(req.Header.Get("SOAPAction"), `"`), "#")
			switch action {
			case "SetAVTransportURI":
				setOnce.Do(func() { close(setEntered) })
				select {
				case <-releaseStop:
				case <-req.Context().Done():
				}
			case "Stop":
				select {
				case <-releaseStop:
				case <-req.Context().Done():
				}
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(server.Close)

		ctrl := NewController(NewClient(server.Client()))
		t.Cleanup(func() {
			unblockStop()
			ctrl.Close()
		})
		dev := Device{
			ID:             "uuid:" + server.URL,
			FriendlyName:   "Offline Cast TV",
			AVTransportURL: server.URL + "/avt",
		}
		castDone := make(chan error, 1)
		go func() {
			castDone <- ctrl.Cast(t.Context(), dev, "Offline", "http://example.test/live.m3u8", nil, false, nil)
		}()
		receive(t, setEntered)

		stopCtx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := ctrl.Stop(stopCtx)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Stop(short deadline) = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("Stop(short deadline) blocked for %v while Cast stopDevice held gate, want < 500ms", elapsed)
		}
		if status := ctrl.Status(); status.State != CastIdle {
			t.Fatalf("status after timed-out Stop with no active cast = %+v, want CastIdle", status)
		}

		unblockStop()
		if err := receive(t, castDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Cast = %v, want context.Canceled", err)
		}
	})
}

// TestRound56CloseWhileOfflineTVStalledAndRacingStop verifies Close() promptly
// tears down an active session against a stalled/offline TV, releases the device
// claim, closes the relay, leaves state CastIdle, and prevents any racing Stop
// rollback or monitor loop from restarting monitorSession.
func TestRound56CloseWhileOfflineTVStalledAndRacingStop(t *testing.T) {
	t.Run("Close tears down stalled monitor poll without spawning a new monitor", func(t *testing.T) {
		r := round56NewRenderer(t)
		pollEntered := make(chan struct{})
		releasePoll := make(chan struct{})
		unblockPoll := sync.OnceFunc(func() { close(releasePoll) })
		t.Cleanup(unblockPoll)

		var pollOnce sync.Once
		r.pollReply = func(w http.ResponseWriter) bool {
			pollOnce.Do(func() { close(pollEntered) })
			<-releasePoll
			writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
				soapArgument("CurrentTransportState", "STOPPED")+
					"<CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
			return true
		}

		ctrl := NewController(NewClient(r.server.Client()))
		ctrl.SetPollInterval(10 * time.Millisecond)
		external := make(chan uint64, 4)
		ctrl.SetOnExternalStop(func(castID uint64) { external <- castID })
		t.Cleanup(func() {
			unblockPoll()
			ctrl.Close()
		})

		var relayStops atomic.Int32
		dev := r.device()
		if err := ctrl.Cast(t.Context(), dev, "StalledPoll", "http://example.test/live.m3u8", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return "http://192.0.2.71:9000/relay.m3u8", func() { relayStops.Add(1) }, nil
			}); err != nil {
			t.Fatal(err)
		}
		receive(t, pollEntered)

		start := time.Now()
		ctrl.Close()
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("Close() blocked for %v on stalled monitor poll, want < 500ms", elapsed)
		}

		if status := ctrl.Status(); status != (CastStatus{State: CastIdle}) {
			t.Fatalf("status after Close = %+v, want CastIdle", status)
		}
		if ctrl.ActiveCastID() != 0 {
			t.Fatal("active cast ID non-zero after Close")
		}
		if relayStops.Load() != 1 {
			t.Fatalf("relay stopped %d times after Close, want 1", relayStops.Load())
		}

		// Device claim was released immediately even while the stalled poll handler is still blocked.
		other := NewController(NewClient(r.server.Client()))
		other.SetPollInterval(time.Hour)
		t.Cleanup(other.Close)
		if err := other.Cast(t.Context(), dev, "ClaimAfterClose", "http://example.test/live2.m3u8", nil, false, nil); err != nil {
			t.Fatalf("other controller cast after Close failed: %v", err)
		}
		other.Close()

		unblockPoll()
		time.Sleep(60 * time.Millisecond)
		if polls := r.pollCount(); polls != 1 {
			t.Fatalf("GetTransportInfo polls after Close = %d, want 1 (no new monitor spawned)", polls)
		}
		if status := ctrl.Status(); status != (CastStatus{State: CastIdle}) {
			t.Fatalf("status drifted after Close: %+v", status)
		}
		if relayStops.Load() != 1 {
			t.Fatalf("relay stopped %d times, want 1", relayStops.Load())
		}
		if n := round56ExternalCount(external); n != 0 {
			t.Fatalf("OnExternalStop fired %d times after Close, want 0", n)
		}
		for _, action := range r.actionList() {
			if action == "Stop" {
				t.Fatalf("Close sent SOAP actions %v; must not send Stop", r.actionList())
			}
		}
	})

	t.Run("Close prevents racing Stop rollback from restarting monitor", func(t *testing.T) {
		r := round56NewRenderer(t)
		releasePause := make(chan struct{})
		unblockPause := sync.OnceFunc(func() { close(releasePause) })
		t.Cleanup(unblockPause)

		rt := &round56BlockingTransport{
			base:        r.server.Client().Transport,
			blockAction: "Pause",
			entered:     make(chan struct{}),
			release:     releasePause,
		}
		ctrl := NewController(NewClient(&http.Client{Transport: rt}))
		ctrl.SetPollInterval(10 * time.Millisecond)
		t.Cleanup(func() {
			unblockPause()
			ctrl.Close()
		})

		var relayStops atomic.Int32
		dev := r.device()
		if err := ctrl.Cast(t.Context(), dev, "RacingStop", "http://example.test/live.m3u8", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return "http://192.0.2.72:9000/relay.m3u8", func() { relayStops.Add(1) }, nil
			}); err != nil {
			t.Fatal(err)
		}

		pauseDone := make(chan error, 1)
		go func() { pauseDone <- ctrl.Pause(t.Context()) }()
		receive(t, rt.entered)

		stopCtx, cancelStop := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancelStop()
		stopDone := make(chan error, 1)
		go func() { stopDone <- ctrl.Stop(stopCtx) }()
		round56WaitStatus(t, ctrl, CastStopping)

		start := time.Now()
		ctrl.Close()
		stopErr := receive(t, stopDone)
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("Close()+racing Stop took %v, want < 500ms", elapsed)
		}
		if stopErr == nil {
			t.Fatal("racing Stop unexpectedly succeeded after Close")
		}
		if status := ctrl.Status(); status != (CastStatus{State: CastIdle}) {
			t.Fatalf("status after Close with racing Stop = %+v, want CastIdle", status)
		}
		if ctrl.ActiveCastID() != 0 {
			t.Fatal("active cast ID non-zero after Close")
		}
		if relayStops.Load() != 1 {
			t.Fatalf("relay stopped %d times, want 1", relayStops.Load())
		}

		pollsAtClose := r.pollCount()
		unblockPause()
		receive(t, pauseDone)
		time.Sleep(60 * time.Millisecond)
		if after := r.pollCount(); after != pollsAtClose {
			t.Fatalf("monitor polled after Close+racing Stop: %d -> %d", pollsAtClose, after)
		}
		if status := ctrl.Status(); status != (CastStatus{State: CastIdle}) {
			t.Fatalf("status drifted after pause unblocked: %+v", status)
		}

		other := NewController(NewClient(r.server.Client()))
		t.Cleanup(other.Close)
		if err := other.Cast(t.Context(), dev, "AfterRacingClose", "http://example.test/live2.m3u8", nil, false, nil); err != nil {
			t.Fatalf("device claim remained stuck after Close+racing Stop: %v", err)
		}
	})

	t.Run("Close aborts Stop stuck in offline SOAP Stop and releases claim and relay", func(t *testing.T) {
		stopEntered := make(chan struct{})
		releaseStop := make(chan struct{})
		unblockStop := sync.OnceFunc(func() { close(releaseStop) })
		t.Cleanup(unblockStop)

		var stopOnce sync.Once
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			_, action, _ := strings.Cut(strings.Trim(req.Header.Get("SOAPAction"), `"`), "#")
			if action == "Stop" {
				stopOnce.Do(func() { close(stopEntered) })
				select {
				case <-releaseStop:
				case <-req.Context().Done():
				}
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(server.Close)

		ctrl := NewController(NewClient(server.Client()))
		ctrl.SetPollInterval(time.Hour)
		t.Cleanup(func() {
			unblockStop()
			ctrl.Close()
		})

		var relayStops atomic.Int32
		dev := Device{
			ID:             "uuid:" + server.URL,
			FriendlyName:   "StuckStop TV",
			AVTransportURL: server.URL + "/avt",
		}
		if err := ctrl.Cast(t.Context(), dev, "StuckStop", "http://example.test/live.m3u8", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				return "http://192.0.2.73:9000/relay.m3u8", func() { relayStops.Add(1) }, nil
			}); err != nil {
			t.Fatal(err)
		}

		stopDone := make(chan error, 1)
		go func() { stopDone <- ctrl.Stop(context.Background()) }()
		receive(t, stopEntered)

		start := time.Now()
		ctrl.Close()
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("Close() took %v while Stop was stuck on offline TV, want < 500ms", elapsed)
		}
		if err := receive(t, stopDone); err == nil {
			t.Fatal("in-flight Stop unexpectedly succeeded after Close")
		}
		if status := ctrl.Status(); status != (CastStatus{State: CastIdle}) {
			t.Fatalf("status after Close = %+v, want CastIdle", status)
		}
		if relayStops.Load() != 1 {
			t.Fatalf("relay stopped %d times, want 1", relayStops.Load())
		}

		other := NewController(NewClient(server.Client()))
		t.Cleanup(other.Close)
		if err := other.Cast(t.Context(), dev, "ClaimAfterStuckStopClose", "http://example.test/live2.m3u8", nil, false, nil); err != nil {
			t.Fatalf("device claim remained stuck after Close aborted Stop: %v", err)
		}
	})
}
