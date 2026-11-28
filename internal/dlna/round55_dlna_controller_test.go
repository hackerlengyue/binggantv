package dlna

import (
	"context"
	"encoding/xml"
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

const (
	round55Title  = `LIVE & <News> "Q" 'S' ]]> 中文`
	round55Stream = `http://192.0.2.10:8080/live/index.m3u8?a=1&b=2%263&c=%3Cx%3E`
)

type round55Call struct {
	action      string
	body        string
	contentType string
	soapAction  string
}

// round55Device is a SOAP renderer stub that records every control request.
type round55Device struct {
	server *httptest.Server
	calls  chan round55Call
	count  atomic.Int32
}

func round55NewDevice(t *testing.T, reply func(action string, w http.ResponseWriter) bool) *round55Device {
	t.Helper()
	device := &round55Device{calls: make(chan round55Call, 32)}
	device.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		device.count.Add(1)
		body, err := readXMLBody(r.Body)
		if err != nil {
			t.Errorf("read SOAP body: %v", err)
		}
		soapAction := r.Header.Get("SOAPAction")
		_, action, _ := strings.Cut(strings.Trim(soapAction, `"`), "#")
		device.calls <- round55Call{
			action:      action,
			body:        string(body),
			contentType: r.Header.Get("Content-Type"),
			soapAction:  soapAction,
		}
		if reply != nil && reply(action, w) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(device.server.Close)
	return device
}

// device derives a renderer device whose ID is unique to this stub server.
func (d *round55Device) device(transportPath string) Device {
	return Device{
		ID:             "uuid:" + d.server.URL + transportPath,
		FriendlyName:   "Round55 TV",
		AVTransportURL: d.server.URL + transportPath,
	}
}

func round55NextCall(t *testing.T, device *round55Device) round55Call {
	t.Helper()
	return receive(t, device.calls)
}

func round55ExpectCalls(t *testing.T, device *round55Device, actions ...string) []round55Call {
	t.Helper()
	calls := make([]round55Call, 0, len(actions))
	for _, want := range actions {
		call := round55NextCall(t, device)
		if call.action != want {
			t.Fatalf("action = %q, want %q (body %s)", call.action, want, call.body)
		}
		calls = append(calls, call)
	}
	return calls
}

func round55WaitStatus(t *testing.T, ctrl *Controller, state CastState, deviceName string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		status := ctrl.Status()
		if status.State == state && (deviceName == "" || status.DeviceName == deviceName) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("status = %+v, want state %s for %q", ctrl.Status(), state, deviceName)
}

// round55HoldGate takes the controller command gate and returns an idempotent
// release so a failing assertion can never leave cleanup blocked on the gate.
func round55HoldGate(t *testing.T, ctrl *Controller) func() {
	t.Helper()
	if err := ctrl.lockCommands(context.Background()); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	return func() { once.Do(ctrl.unlockCommands) }
}

func round55SOAPBody(fragment string) string {
	return `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" ` +
		`s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>` +
		fragment + `</s:Body></s:Envelope>`
}

// TestRound55CastSOAPEscaping verifies titles and URLs containing XML special
// characters survive the SOAP/DIDL layer intact.
func TestRound55CastSOAPEscaping(t *testing.T) {
	type didl struct {
		Items []struct {
			Title string `xml:"title"`
			Res   struct {
				Protocol string `xml:"protocolInfo,attr"`
				URL      string `xml:",chardata"`
			} `xml:"res"`
		} `xml:"item"`
	}
	device := round55NewDevice(t, nil)
	ctrl := NewController(NewClient(device.server.Client()))
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	dev := device.device("/AVTransport/control")
	if err := ctrl.Cast(t.Context(), dev, round55Title, round55Stream, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	call := round55NextCall(t, device)
	if call.action != "SetAVTransportURI" {
		t.Fatalf("first action = %q", call.action)
	}
	if call.soapAction != `"`+avTransportType+`#SetAVTransportURI"` {
		t.Fatalf("SOAPAction = %q", call.soapAction)
	}
	if call.contentType != `text/xml; charset="utf-8"` {
		t.Fatalf("Content-Type = %q", call.contentType)
	}
	for _, want := range []string{
		`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"`,
		`<u:SetAVTransportURI xmlns:u="` + avTransportType + `">`,
		`<InstanceID>0</InstanceID>`,
	} {
		if !strings.Contains(call.body, want) {
			t.Fatalf("envelope missing %q: %s", want, call.body)
		}
	}
	message, err := decodeSOAP([]byte(call.body))
	if err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if message.XMLName.Local != "SetAVTransportURI" {
		t.Fatalf("body element = %q", message.XMLName.Local)
	}
	args, err := decodeArguments(message.Inner)
	if err != nil {
		t.Fatalf("decode arguments: %v", err)
	}
	if args["CurrentURI"] != round55Stream {
		t.Fatalf("CurrentURI = %q, want %q", args["CurrentURI"], round55Stream)
	}
	metadata := args["CurrentURIMetaData"]
	if strings.Contains(metadata, "&amp;amp;") || strings.Contains(metadata, "&amp;lt;") {
		t.Fatalf("DIDL metadata was double escaped: %q", metadata)
	}
	var decoded didl
	if err := xml.Unmarshal([]byte(metadata), &decoded); err != nil {
		t.Fatalf("DIDL metadata is not well-formed XML: %v\n%s", err, metadata)
	}
	if len(decoded.Items) != 1 {
		t.Fatalf("DIDL items = %d", len(decoded.Items))
	}
	item := decoded.Items[0]
	if item.Title != round55Title {
		t.Fatalf("DIDL title = %q, want %q", item.Title, round55Title)
	}
	if item.Res.URL != round55Stream {
		t.Fatalf("DIDL res = %q, want %q", item.Res.URL, round55Stream)
	}
	if !strings.HasPrefix(item.Res.Protocol, "http-get:*:video/*:") {
		t.Fatalf("DIDL protocol = %q", item.Res.Protocol)
	}
	if play := round55NextCall(t, device); play.action != "Play" {
		t.Fatalf("second action = %q", play.action)
	}
	if status := ctrl.Status(); status.State != CastCasting || status.StreamURL != round55Stream {
		t.Fatalf("status = %+v", status)
	}
}

// TestRound55ReceiverEscapedMetadataRoundTrip drives the built-in renderer to
// prove escaped titles and URLs decode back to the exact original values.
func TestRound55ReceiverEscapedMetadataRoundTrip(t *testing.T) {
	events := make(chan ReceivedMedia, 4)
	dev, _ := startTestReceiver(t, func(media ReceivedMedia) { events <- media })
	ctrl := NewController(nil)
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
	stream := `http://127.0.0.1:9/live/a.m3u8?x=1&y=<2>&z="3"`
	title := `A&B <C> "D" 'E' & <F>`
	if err := ctrl.Cast(t.Context(), dev, title, stream, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	event := receive(t, events)
	if event.Action != "SetAVTransportURI" || event.Title != title || event.URL != stream {
		t.Fatalf("renderer received %+v", event)
	}
	if info, err := NewClient(nil).GetPositionInfo(t.Context(), dev.AVTransportURL); err != nil || info.TrackURI != stream {
		t.Fatalf("position = %+v, %v", info, err)
	}
}

// TestRound55SOAPFaultParsing covers namespaced UPnP faults, fault strings,
// non-SOAP HTTP errors, malformed payloads and unexpected responses.
func TestRound55SOAPFaultParsing(t *testing.T) {
	upnpFault := `<s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail>` +
		`<UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>701</errorCode>` +
		`<errorDescription>Transition not available</errorDescription></UPnPError></detail></s:Fault>`
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantCode   int
		wantDesc   string
		wantFault  bool
		wantErrSub string
	}{
		{
			name:      "namespaced UPnP error",
			status:    http.StatusInternalServerError,
			body:      round55SOAPBody(upnpFault),
			wantFault: true, wantCode: 701, wantDesc: "Transition not available",
		},
		{
			name:   "unprefixed UPnP error",
			status: http.StatusInternalServerError,
			body: round55SOAPBody(`<Fault><faultcode>Client</faultcode><faultstring>UPnPError</faultstring><detail>` +
				`<UPnPError><errorCode>714</errorCode><errorDescription>Illegal MIME-type</errorDescription></UPnPError></detail></Fault>`),
			wantFault: true, wantCode: 714, wantDesc: "Illegal MIME-type",
		},
		{
			name:      "fault string only",
			status:    http.StatusInternalServerError,
			body:      round55SOAPBody(`<s:Fault><faultcode>s:Client</faultcode><faultstring>Action failed</faultstring></s:Fault>`),
			wantFault: true, wantCode: 0, wantDesc: "Action failed",
		},
		{
			name:       "plain HTTP error",
			status:     http.StatusBadGateway,
			body:       "upstream exploded & <broken>",
			wantErrSub: "HTTP 502",
		},
		{
			name:       "malformed XML",
			status:     http.StatusOK,
			body:       "<not-soap",
			wantErrSub: "decode Pause SOAP response",
		},
		{
			name:       "unexpected response element",
			status:     http.StatusOK,
			body:       round55SOAPBody(`<u:SomethingElse xmlns:u="` + avTransportType + `"/>`),
			wantErrSub: "unexpected SOAP response SomethingElse",
		},
		{
			name:   "fault with HTTP 200",
			status: http.StatusOK,
			body: round55SOAPBody(`<s:Fault><faultcode>s:Client</faultcode><detail>` +
				`<UPnPError><errorCode>718</errorCode><errorDescription>Invalid InstanceID</errorDescription></UPnPError></detail></s:Fault>`),
			wantFault: true, wantCode: 718, wantDesc: "Invalid InstanceID",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			err := NewClient(server.Client()).Pause(t.Context(), server.URL)
			if err == nil {
				t.Fatal("expected an error")
			}
			var fault *SOAPFault
			gotFault := errors.As(err, &fault)
			if gotFault != tc.wantFault {
				t.Fatalf("SOAP fault = %v, error = %v", gotFault, err)
			}
			if tc.wantFault {
				if fault.Code != tc.wantCode || fault.Description != tc.wantDesc {
					t.Fatalf("fault = %+v, want code %d description %q", fault, tc.wantCode, tc.wantDesc)
				}
				if !strings.Contains(err.Error(), "UPnP error") {
					t.Fatalf("error = %v, want a UPnP error message", err)
				}
			}
			if tc.wantErrSub != "" && !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErrSub)
			}
		})
	}
}

// TestRound55PositionInfoParsing covers HH:MM:SS values beyond 24h, fractional
// seconds, entity decoding, optional markers and malformed payloads.
func TestRound55PositionInfoParsing(t *testing.T) {
	valid := func(duration, relTime, trackURI string) string {
		return soapArgument("TrackDuration", duration) + soapArgument("RelTime", relTime) +
			soapArgument("TrackURI", trackURI)
	}
	for _, tc := range []struct {
		name    string
		inner   string
		want    PositionInfo
		wantErr bool
	}{
		{
			name:  "over 24 hours",
			inner: valid("25:00:00", "02:03:04.125", "http://h/a"),
			want:  PositionInfo{TrackDuration: 25 * time.Hour, RelTime: 2*time.Hour + 3*time.Minute + 4125*time.Millisecond, TrackURI: "http://h/a"},
		},
		{
			name: "entity decoded track URI",
			inner: `<TrackDuration>00:00:01</TrackDuration><RelTime>00:00:00</RelTime>` +
				`<TrackURI>http://h/a?x=1&amp;y=2&amp;z=%3C</TrackURI>`,
			want: PositionInfo{TrackDuration: time.Second, TrackURI: "http://h/a?x=1&y=2&z=%3C"},
		},
		{
			name:  "subsecond values",
			inner: valid("00:00:00.250", "99:59:59.999", ""),
			want:  PositionInfo{TrackDuration: 250 * time.Millisecond, RelTime: 99*time.Hour + 59*time.Minute + 59*time.Second + 999*time.Millisecond},
		},
		{
			name:  "optional markers",
			inner: valid("NOT_IMPLEMENTED", " ", ""),
		},
		{
			name:  "whitespace padded",
			inner: valid(" 01:02:03 ", "00:00:01", ""),
			want:  PositionInfo{TrackDuration: time.Hour + 2*time.Minute + 3*time.Second, RelTime: time.Second},
		},
		{
			name:  "maximum hour value",
			inner: valid("2562047:00:00", "00:00:00", ""),
			want:  PositionInfo{TrackDuration: 2562047 * time.Hour},
		},
		{name: "minutes 60", inner: valid("00:60:00", "00:00:00", ""), wantErr: true},
		{name: "seconds 60", inner: valid("00:00:60", "00:00:00", ""), wantErr: true},
		{name: "two fields", inner: valid("01:02", "00:00:00", ""), wantErr: true},
		{name: "four fields", inner: valid("01:02:03:04", "00:00:00", ""), wantErr: true},
		{name: "negative", inner: valid("-01:00:00", "00:00:00", ""), wantErr: true},
		{name: "non numeric", inner: valid("aa:bb:cc", "00:00:00", ""), wantErr: true},
		{name: "empty fraction", inner: valid("00:00:01.", "00:00:00", ""), wantErr: true},
		{name: "non numeric fraction", inner: valid("00:00:01.2x", "00:00:00", ""), wantErr: true},
		{name: "hours overflow", inner: valid("2562048:00:00", "00:00:00", ""), wantErr: true},
		{name: "duration plus seconds overflow", inner: valid("2562047:59:59", "00:00:00", ""), wantErr: true},
		{name: "invalid reltime", inner: valid("00:00:01", "00:00:61", ""), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse", tc.inner))
			}))
			defer server.Close()
			got, err := NewClient(server.Client()).GetPositionInfo(t.Context(), server.URL)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("accepted %+v", got)
				}
				if got != (PositionInfo{}) {
					t.Fatalf("partial position returned with error: %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("position = %+v, want %+v", got, tc.want)
			}
		})
	}

	t.Run("empty successful response", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		if _, err := NewClient(server.Client()).GetPositionInfo(t.Context(), server.URL); err == nil {
			t.Fatal("expected an error for an empty 200 response")
		}
	})
	t.Run("empty 204 response", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		defer server.Close()
		if _, err := NewClient(server.Client()).GetPositionInfo(t.Context(), server.URL); err == nil {
			t.Fatal("expected an error for an empty 204 response")
		}
	})
}

// TestRound55SeekValidationAndFormatting verifies Seek rejects invalid targets
// before any network call and formats targets as HH:MM:SS.
func TestRound55SeekValidationAndFormatting(t *testing.T) {
	var calls atomic.Int32
	bodies := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := readXMLBody(r.Body)
		bodies <- string(body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := NewClient(server.Client())

	for _, target := range []time.Duration{-time.Second, -time.Nanosecond} {
		if err := client.Seek(t.Context(), server.URL, target); err == nil {
			t.Fatalf("Seek(%s) was accepted", target)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid seeks sent %d requests", calls.Load())
	}

	if err := client.Seek(t.Context(), server.URL, 25*time.Hour+2*time.Minute+3*time.Second+999*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	body := receive(t, bodies)
	for _, want := range []string{"<Unit>REL_TIME</Unit>", "<Target>25:02:03</Target>"} {
		if !strings.Contains(body, want) {
			t.Fatalf("seek body missing %q: %s", want, body)
		}
	}
	if err := client.Seek(t.Context(), server.URL, 0); err != nil {
		t.Fatal(err)
	}
	if body := receive(t, bodies); !strings.Contains(body, "<Target>00:00:00</Target>") {
		t.Fatalf("zero seek body = %s", body)
	}
	if err := client.Seek(t.Context(), "ftp://192.0.2.1/stream", time.Second); err == nil {
		t.Fatal("non-HTTP control URL accepted")
	}
	if calls.Load() != 2 {
		t.Fatalf("client sent %d requests, want 2", calls.Load())
	}
}

// TestRound55ControllerSeekValidation verifies Seek uses the active session,
// validates its target and rejects missing sessions.
func TestRound55ControllerSeekValidation(t *testing.T) {
	device := round55NewDevice(t, nil)
	ctrl := NewController(NewClient(device.server.Client()))
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
	dev := device.device("/avt")
	if err := ctrl.Cast(t.Context(), dev, "Seek", "http://example.test/live.m3u8", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	round55ExpectCalls(t, device, "SetAVTransportURI", "Play")

	if err := ctrl.Seek(t.Context(), -time.Second); err == nil {
		t.Fatal("negative seek was accepted")
	}
	if device.count.Load() != 2 {
		t.Fatal("invalid seek reached the device")
	}
	if err := ctrl.Seek(t.Context(), 90*time.Second); err != nil {
		t.Fatal(err)
	}
	call := round55ExpectCalls(t, device, "Seek")[0]
	if !strings.Contains(call.body, "<Target>00:01:30</Target>") {
		t.Fatalf("seek body = %s", call.body)
	}
	if err := ctrl.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	round55ExpectCalls(t, device, "Stop")
	if err := ctrl.Seek(t.Context(), time.Second); !errors.Is(err, ErrNoActiveCast) {
		t.Fatalf("seek after stop = %v", err)
	}
}

// TestRound55ExpectedCastIDAndRenderingBounds verifies commands are bound to
// the session they were issued for and that volume bounds are enforced locally.
func TestRound55ExpectedCastIDAndRenderingBounds(t *testing.T) {
	device := round55NewDevice(t, nil)
	ctrl := NewController(NewClient(device.server.Client()))
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
	dev := device.device("/avt")
	dev.RenderingControlURL = device.server.URL + "/rcs"
	if err := ctrl.Cast(t.Context(), dev, "IDs", "http://example.test/live.m3u8", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	round55ExpectCalls(t, device, "SetAVTransportURI", "Play")
	castID := ctrl.ActiveCastID()
	if castID == 0 {
		t.Fatal("active cast ID is zero")
	}

	if err := ctrl.Play(WithExpectedCastID(t.Context(), 0)); !errors.Is(err, ErrNoActiveCast) {
		t.Fatalf("zero cast ID play = %v", err)
	}
	if err := ctrl.Play(WithExpectedCastID(t.Context(), castID+1)); !errors.Is(err, ErrNoActiveCast) {
		t.Fatalf("stale cast ID play = %v", err)
	}
	if device.count.Load() != 2 {
		t.Fatal("rejected commands reached the device")
	}
	if err := ctrl.Pause(WithExpectedCastID(t.Context(), castID)); err != nil {
		t.Fatal(err)
	}
	round55ExpectCalls(t, device, "Pause")

	for _, volume := range []int{-1, 101} {
		if err := ctrl.SetVolume(t.Context(), volume); err == nil {
			t.Fatalf("volume %d was accepted", volume)
		}
	}
	if device.count.Load() != 3 {
		t.Fatal("out-of-range volume reached the device")
	}
	if err := ctrl.SetVolume(t.Context(), 100); err != nil {
		t.Fatal(err)
	}
	call := round55ExpectCalls(t, device, "SetVolume")[0]
	if !strings.Contains(call.body, "<DesiredVolume>100</DesiredVolume>") ||
		!strings.Contains(call.body, "<Channel>Master</Channel>") ||
		!strings.Contains(call.body, "<InstanceID>0</InstanceID>") {
		t.Fatalf("volume body = %s", call.body)
	}
	if err := ctrl.SetMute(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if body := round55ExpectCalls(t, device, "SetMute")[0].body; !strings.Contains(body, "<DesiredMute>1</DesiredMute>") {
		t.Fatalf("mute body = %s", body)
	}
	if err := ctrl.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	round55ExpectCalls(t, device, "Stop")

	noRendering := dev
	noRendering.ID += "-no-rcs"
	noRendering.RenderingControlURL = ""
	if err := ctrl.Cast(t.Context(), noRendering, "NoRCS", "http://example.test/live.m3u8", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	round55ExpectCalls(t, device, "SetAVTransportURI", "Play")
	if err := ctrl.SetVolume(t.Context(), 5); err == nil || !strings.Contains(err.Error(), "音量") {
		t.Fatalf("missing rendering control error = %v", err)
	}
	_ = ctrl.Stop(context.Background())
}

// TestRound55CanceledStopKeepsSessionAndClaim verifies a Stop canceled while
// waiting on the command gate restores the session and keeps its device claim.
func TestRound55CanceledStopKeepsSessionAndClaim(t *testing.T) {
	device := round55NewDevice(t, nil)
	ctrl := NewController(NewClient(device.server.Client()))
	other := NewController(NewClient(device.server.Client()))
	t.Cleanup(func() {
		_ = ctrl.Stop(context.Background())
		_ = other.Stop(context.Background())
	})
	dev := device.device("/avt")
	if err := ctrl.Cast(t.Context(), dev, "Restored", "http://example.test/live.m3u8", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	round55ExpectCalls(t, device, "SetAVTransportURI", "Play")

	releaseGate := round55HoldGate(t, ctrl)
	defer releaseGate()
	stopCtx, cancelStop := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- ctrl.Stop(stopCtx) }()
	round55WaitStatus(t, ctrl, CastStopping, "Round55 TV")
	cancelStop()
	releaseGate()

	if err := receive(t, stopped); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Stop = %v", err)
	}
	if status := ctrl.Status(); status.State != CastCasting || status.DeviceID != dev.ID {
		t.Fatalf("status after canceled Stop = %+v", status)
	}
	if ctrl.ActiveCastID() == 0 {
		t.Fatal("canceled Stop dropped the active session")
	}
	if err := ctrl.Pause(t.Context()); err != nil {
		t.Fatalf("Pause after canceled Stop = %v", err)
	}
	round55ExpectCalls(t, device, "Pause")

	if err := other.Cast(t.Context(), dev, "Intruder", "http://example.test/other.m3u8", nil, false, nil); !errors.Is(err, ErrDeviceClaimed) {
		t.Fatalf("second controller = %v", err)
	}
	if err := ctrl.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	round55ExpectCalls(t, device, "Stop")
	if err := other.Cast(t.Context(), dev, "After", "http://example.test/after.m3u8", nil, false, nil); err != nil {
		t.Fatalf("cast after released claim = %v", err)
	}
	_ = other.Stop(context.Background())
}

// TestRound55CanceledSupersedingCastRetiresPreviousSession verifies a cast
// canceled before it can retire the previous one does not leave a hidden,
// uncontrollable session playing on the renderer.
func TestRound55CanceledSupersedingCastRetiresPreviousSession(t *testing.T) {
	device := round55NewDevice(t, nil)
	ctrl := NewController(NewClient(device.server.Client()))
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
	dev := device.device("/avt")
	var relayStops atomic.Int32
	relayStarted := make(chan struct{})
	releaseRelay := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseRelay:
		default:
			close(releaseRelay)
		}
	})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- ctrl.Cast(t.Context(), dev, "First", "http://example.test/first.m3u8", nil, true,
			func(context.Context, string, map[string]string) (string, func(), error) {
				close(relayStarted)
				<-releaseRelay
				return "http://192.0.2.44:9000/relay.m3u8", func() { relayStops.Add(1) }, nil
			})
	}()
	receive(t, relayStarted)
	close(releaseRelay)
	if err := receive(t, firstDone); err != nil {
		t.Fatal(err)
	}
	round55ExpectCalls(t, device, "SetAVTransportURI", "Play")
	if status := ctrl.Status(); status.State != CastCasting || !status.Enhanced {
		t.Fatalf("first cast status = %+v", status)
	}
	firstID := ctrl.ActiveCastID()

	// Hold the gate so the superseding cast blocks before it can retire the
	// first session, then cancel it exactly in that window.
	releaseGate := round55HoldGate(t, ctrl)
	defer releaseGate()
	castCtx, cancelCast := context.WithCancel(context.Background())
	second := make(chan error, 1)
	go func() {
		second <- ctrl.Cast(castCtx, dev, "Second", "http://example.test/second.m3u8", nil, false, nil)
	}()
	round55WaitStatus(t, ctrl, CastPreparing, "")
	cancelCast()
	releaseGate()

	if err := receive(t, second); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled cast = %v", err)
	}
	if status := ctrl.Status(); status.State != CastIdle {
		t.Fatalf("status after canceled cast = %+v", status)
	}
	if id := ctrl.ActiveCastID(); id != 0 {
		t.Fatalf("active cast ID = %d (first session %d) after canceled superseding cast", id, firstID)
	}
	if relayStops.Load() != 1 {
		t.Fatalf("relay stopped %d times, want 1", relayStops.Load())
	}
	round55ExpectCalls(t, device, "Stop")
	if err := ctrl.Play(t.Context()); !errors.Is(err, ErrNoActiveCast) {
		t.Fatalf("Play after cleanup = %v", err)
	}
}

// TestRound55StopDuringRelayStartup verifies Stop cancels a cast that is still
// preparing its relay without touching the renderer.
func TestRound55StopDuringRelayStartup(t *testing.T) {
	device := round55NewDevice(t, nil)
	ctrl := NewController(NewClient(device.server.Client()))
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
	dev := device.device("/avt")
	relayCtx := make(chan context.Context, 1)
	castDone := make(chan error, 1)
	go func() {
		castDone <- ctrl.Cast(t.Context(), dev, "Preparing", "rtsp://example.test/live", nil, true,
			func(ctx context.Context, _ string, _ map[string]string) (string, func(), error) {
				relayCtx <- ctx
				<-ctx.Done()
				return "", nil, ctx.Err()
			})
	}()
	ctx := receive(t, relayCtx)
	if status := ctrl.Status(); status.State != CastPreparing {
		t.Fatalf("status while relay starts = %+v", status)
	}
	if err := ctrl.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, castDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("preparing cast = %v", err)
	}
	receive(t, ctx.Done())
	if status := ctrl.Status(); status.State != CastIdle || status.Error != "" {
		t.Fatalf("status after Stop = %+v", status)
	}
	if device.count.Load() != 0 {
		t.Fatalf("renderer received %d SOAP calls for a canceled preparing cast", device.count.Load())
	}
}

// TestRound55RelativeControlURLResolution documents controlURL resolution
// against the description location and URLBase overrides.
func TestRound55RelativeControlURLResolution(t *testing.T) {
	const location = "http://192.0.2.10:8080/upnp/description.xml"
	description := func(base, transport, rendering string) string {
		baseXML := ""
		if base != "" {
			baseXML = "<URLBase>" + base + "</URLBase>"
		}
		return `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0">` + baseXML + `<device>` +
			`<friendlyName>Relative &amp; TV</friendlyName><UDN>uuid:relative</UDN><serviceList>` +
			`<service><serviceType>` + avTransportType + `</serviceType><controlURL>` + transport + `</controlURL></service>` +
			`<service><serviceType>` + renderingControlType + `</serviceType><controlURL>` + rendering + `</controlURL></service>` +
			`</serviceList></device></root>`
	}
	for _, tc := range []struct {
		name    string
		body    string
		wantAVT string
		wantRCS string
		wantErr bool
	}{
		{
			name:    "relative to description directory",
			body:    description("", "./avt?x=1&amp;y=2", "render"),
			wantAVT: "http://192.0.2.10:8080/upnp/avt?x=1&y=2",
			wantRCS: "http://192.0.2.10:8080/upnp/render",
		},
		{
			name:    "parent traversal",
			body:    description("", "../../ctl/avt", "/ctl/render"),
			wantAVT: "http://192.0.2.10:8080/ctl/avt",
			wantRCS: "http://192.0.2.10:8080/ctl/render",
		},
		{
			name:    "URLBase override",
			body:    description("http://192.0.2.12:9000/base/", "./avt", "../rcs"),
			wantAVT: "http://192.0.2.12:9000/base/avt",
			wantRCS: "http://192.0.2.12:9000/rcs",
		},
		{
			name:    "URLBase with whitespace",
			body:    description("  http://192.0.2.13/base/  ", "avt", "rcs"),
			wantAVT: "http://192.0.2.13/base/avt",
			wantRCS: "http://192.0.2.13/base/rcs",
		},
		{
			name:    "absolute control URLs win",
			body:    description("http://192.0.2.12/base/", "https://192.0.2.20:443/avt", "//192.0.2.21/rcs"),
			wantAVT: "https://192.0.2.20:443/avt",
			wantRCS: "http://192.0.2.21/rcs",
		},
		{
			name:    "malformed URLBase falls back to location",
			body:    description("not a url", "avt", "rcs"),
			wantAVT: "http://192.0.2.10:8080/upnp/avt",
			wantRCS: "http://192.0.2.10:8080/upnp/rcs",
		},
		{
			name:    "non HTTP control URL rejected",
			body:    description("", "file:///etc/passwd", "rcs"),
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dev, err := ParseDeviceDescription(location, []byte(tc.body))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("accepted device %+v", dev)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if dev.FriendlyName != "Relative & TV" {
				t.Fatalf("friendly name = %q", dev.FriendlyName)
			}
			if dev.AVTransportURL != tc.wantAVT || dev.RenderingControlURL != tc.wantRCS {
				t.Fatalf("URLs = %q, %q; want %q, %q",
					dev.AVTransportURL, dev.RenderingControlURL, tc.wantAVT, tc.wantRCS)
			}
		})
	}
}

// TestRound55RelativeControlURLCastIntegration casts to a renderer whose
// description carries relative control URLs and verifies requests land on the
// resolved endpoints.
func TestRound55RelativeControlURLCastIntegration(t *testing.T) {
	const body = `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device>` +
		`<friendlyName>Relative TV</friendlyName><UDN>uuid:relative-cast</UDN><serviceList>` +
		`<service><serviceType>` + avTransportType + `</serviceType><controlURL>../ctl/avt?session=1&amp;mode=2</controlURL></service>` +
		`<service><serviceType>` + renderingControlType + `</serviceType><controlURL>/ctl/rcs</controlURL></service>` +
		`</serviceList></device></root>`
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/upnp/description.xml":
			writeXML(w, http.StatusOK, []byte(body))
		case "/ctl/avt", "/ctl/rcs":
			mu.Lock()
			paths = append(paths, r.URL.Path+"?"+r.URL.RawQuery)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	dev, err := ParseDeviceDescription(server.URL+"/upnp/description.xml", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if want := server.URL + "/ctl/avt?session=1&mode=2"; dev.AVTransportURL != want {
		t.Fatalf("AVTransport URL = %q, want %q", dev.AVTransportURL, want)
	}
	ctrl := NewController(NewClient(server.Client()))
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
	if err := ctrl.Cast(t.Context(), *dev, "Relative", "http://example.test/live.m3u8", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := append([]string(nil), paths...)
	mu.Unlock()
	want := []string{"/ctl/avt?session=1&mode=2", "/ctl/avt?session=1&mode=2"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("control paths = %v, want %v", got, want)
	}
}

// TestRound55ResolveCastURLValidation covers stream address validation,
// non-HTTP warnings, relay fallback and fail-closed credential handling.
func TestRound55ResolveCastURLValidation(t *testing.T) {
	for _, raw := range []string{
		"", "   ", "not a url", "http:///path", "http:opaque", "http://:80/x", "://host/path", "http://",
	} {
		if address, stop, _, err := ResolveCastURL(t.Context(), raw, nil, false, nil); err == nil || address != "" || stop != nil {
			t.Fatalf("ResolveCastURL(%q) = %q, stop=%v, %v", raw, address, stop != nil, err)
		}
	}
	for _, tc := range []struct {
		raw      string
		want     string
		wantWarn bool
	}{
		{raw: " http://192.0.2.1/live.m3u8 ", want: "http://192.0.2.1/live.m3u8"},
		{raw: "https://192.0.2.1/live.m3u8", want: "https://192.0.2.1/live.m3u8"},
		{raw: "rtsp://192.0.2.1/live", want: "rtsp://192.0.2.1/live", wantWarn: true},
		{raw: "udp://239.0.0.1:1234", want: "udp://239.0.0.1:1234", wantWarn: true},
	} {
		address, stop, warning, err := ResolveCastURL(t.Context(), tc.raw, nil, false, nil)
		if err != nil || address != tc.want || stop != nil {
			t.Fatalf("ResolveCastURL(%q) = %q, stop=%v, %v", tc.raw, address, stop != nil, err)
		}
		if strings.Contains(warning, nonHTTPWarning) != tc.wantWarn || (warning != "" && !tc.wantWarn) {
			t.Fatalf("ResolveCastURL(%q) warning = %q", tc.raw, warning)
		}
	}
	if _, _, _, err := ResolveCastURL(t.Context(), "http://192.0.2.1/live.m3u8",
		map[string]string{"X-Test": "1"}, false, nil); !errors.Is(err, ErrRelayRequired) {
		t.Fatalf("header cast without relay = %v", err)
	}
	if _, _, _, err := ResolveCastURL(t.Context(), "http://192.0.2.1/live.m3u8", nil, true,
		func(context.Context, string, map[string]string) (string, func(), error) {
			return "", nil, ErrRelayRequired
		}); !errors.Is(err, ErrRelayRequired) {
		t.Fatalf("enhanced relay failure = %v", err)
	}

	var cleaned atomic.Int32
	address, stop, warning, err := ResolveCastURL(t.Context(), "http://192.0.2.1/live.m3u8", nil, true,
		func(context.Context, string, map[string]string) (string, func(), error) {
			return "http://192.0.2.50:9000/relay.m3u8", func() { cleaned.Add(1) }, nil
		})
	if err != nil || address != "http://192.0.2.50:9000/relay.m3u8" || stop == nil || warning != "" {
		t.Fatalf("enhanced relay = %q, stop=%v, %q, %v", address, stop != nil, warning, err)
	}
	stop()
	if cleaned.Load() != 1 {
		t.Fatalf("relay cleanup called %d times", cleaned.Load())
	}

	if _, stop, warning, err := ResolveCastURL(t.Context(), "http://192.0.2.1/live.m3u8", nil, true,
		func(context.Context, string, map[string]string) (string, func(), error) {
			return "http://192.0.2.51:9000/relay.m3u8", func() { cleaned.Add(1) }, nil
		}); err != nil || stop == nil || warning != "" {
		t.Fatalf("relay without cleanup func: stop=%v, %q, %v", stop != nil, warning, err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, _, err := ResolveCastURL(canceled, "http://192.0.2.1/live.m3u8", nil, false, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context = %v", err)
	}
}
