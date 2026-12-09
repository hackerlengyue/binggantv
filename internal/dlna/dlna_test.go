package dlna

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
)

func TestBuildMSearchPacket(t *testing.T) {
	want := "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\n" +
		"MX: 3\r\nST: urn:schemas-upnp-org:service:AVTransport:1\r\nUSER-AGENT: test/1\r\n\r\n"
	if got := string(BuildMSearchPacket(avTransportType, 3, "test/1")); got != want {
		t.Fatalf("packet = %q, want %q", got, want)
	}
}

func TestParseDeviceDescription(t *testing.T) {
	location := "http://192.0.2.10:8080/upnp/description.xml"
	body := `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device>
		<friendlyName> TV &amp; Box </friendlyName><UDN>uuid:box</UDN><manufacturer>Maker</manufacturer><modelName>Model</modelName>
		<serviceList><service><serviceType>` + avTransportType + `</serviceType><controlURL>./transport?i=0&amp;j=1</controlURL></service>
		<service><serviceType>` + renderingControlType + `</serviceType><controlURL>https://192.0.2.11/render</controlURL></service></serviceList>
		</device></root>`
	dev, err := ParseDeviceDescription(location, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if dev.ID != "uuid:box" || dev.FriendlyName != "TV & Box" || dev.Manufacturer != "Maker" ||
		dev.ModelName != "Model" || dev.Location != location || dev.LastSeen.IsZero() ||
		dev.AVTransportURL != "http://192.0.2.10:8080/upnp/transport?i=0&j=1" ||
		dev.RenderingControlURL != "https://192.0.2.11/render" {
		t.Fatalf("unexpected description: %+v", dev)
	}

	embedded := strings.Replace(body, "<device>", "<URLBase>http://192.0.2.12/base/</URLBase><device><deviceList><device>", 1)
	embedded = strings.Replace(embedded, "</device></root>", "</device></deviceList></device></root>", 1)
	dev, err = ParseDeviceDescription(location, []byte(embedded))
	if err != nil || dev.AVTransportURL != "http://192.0.2.12/base/transport?i=0&j=1" {
		t.Fatalf("embedded device = %+v, %v", dev, err)
	}

	for _, bad := range []string{"<root>", "<root><device/></root>", strings.Replace(body, "./transport", "file:///transport", 1)} {
		if _, err := ParseDeviceDescription(location, []byte(bad)); err == nil {
			t.Fatalf("accepted invalid description %q", bad)
		}
	}
}

func TestParseDeviceDescriptionTruncatesRenderers(t *testing.T) {
	const location = "http://192.0.2.10/description.xml"
	rendererFields := func(id string) string {
		return fmt.Sprintf("<UDN>uuid:%s</UDN><serviceList><service><serviceType>%s</serviceType><controlURL>/control</controlURL></service></serviceList>", id, avTransportType)
	}
	t.Run("depth", func(t *testing.T) {
		const extraDepth = 6000
		body := "<root><device>" + strings.Repeat("<deviceList><device>", 7) +
			rendererFields("depth-7") + "<deviceList><device>" + rendererFields("depth-8") +
			strings.Repeat("<deviceList><device>", extraDepth-1) +
			rendererFields("too-deep") + strings.Repeat("</device></deviceList>", 7+extraDepth) + "</device></root>"
		devices, err := parseDeviceDescriptions(location, []byte(body), nil)
		if err != nil || len(devices) != 1 || devices[0].ID != "uuid:depth-7" {
			t.Fatalf("renderers at depth limit = %+v, %v", devices, err)
		}
	})
	t.Run("count", func(t *testing.T) {
		var body strings.Builder
		body.WriteString("<root><device><deviceList>")
		for i := range 40 {
			body.WriteString("<device>" + rendererFields(fmt.Sprint(i)) + "</device>")
		}
		body.WriteString("</deviceList></device></root>")
		devices, err := parseDeviceDescriptions(location, []byte(body.String()), nil)
		if err != nil || len(devices) != 32 {
			t.Fatalf("renderer count = %d, %v, want 32", len(devices), err)
		}
		for i, device := range devices {
			if want := fmt.Sprintf("uuid:%d", i); device.ID != want {
				t.Fatalf("renderer %d = %q, want %q", i, device.ID, want)
			}
		}
	})
}

func TestDiscoveryCapsUniqueDevicesAndUpdatesDuplicates(t *testing.T) {
	devices := make([]Device, 136)
	for i := range devices {
		devices[i] = Device{ID: fmt.Sprintf("uuid:%d", i), Location: "http://192.0.2.10/z"}
	}
	byID := make(map[string]Device)
	mergeDiscoveredDevices(byID, devices)
	if len(byID) != 128 {
		t.Fatalf("discovered %d devices, want 128", len(byID))
	}
	for i, device := range devices {
		if _, found := byID[device.ID]; found != (i < 128) {
			t.Fatalf("presence of device %q = %t", device.ID, found)
		}
	}
	preferred := devices[0]
	preferred.Location = "http://192.0.2.10/a"
	mergeDiscoveredDevices(byID, []Device{preferred, devices[0]})
	if got := byID[preferred.ID].Location; got != preferred.Location {
		t.Fatalf("deduplicated location = %q, want %q", got, preferred.Location)
	}
}

func TestBuildDIDLLite(t *testing.T) {
	title := `News & <Sports> "live" '频道'`
	const wantHTTP = "http-get:*:video/*:DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000"
	const wantRTSP = "rtsp-rtp-udp:*:video/*:*"
	for _, tc := range []struct {
		url      string
		protocol string
	}{
		{"https://example.test/live?a=1&b=2", wantHTTP},
		{"http://example.test/live", wantHTTP},
		{"rtsp://example.test/live?a=1&b=2", wantRTSP},
		{"RTP://239.10.0.1:1234", wantRTSP},
		{"udp://239.10.0.1:1234", wantRTSP},
	} {
		t.Run(tc.url, func(t *testing.T) {
			body := BuildDIDLLite(title, tc.url)
			var didl struct {
				XMLName xml.Name `xml:"urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/ DIDL-Lite"`
				Item    struct {
					ID         string `xml:"id,attr"`
					ParentID   string `xml:"parentID,attr"`
					Restricted string `xml:"restricted,attr"`
					Title      string `xml:"http://purl.org/dc/elements/1.1/ title"`
					Creator    string `xml:"http://purl.org/dc/elements/1.1/ creator"`
					Class      string `xml:"urn:schemas-upnp-org:metadata-1-0/upnp/ class"`
					Resource   struct {
						Protocol string `xml:"protocolInfo,attr"`
						URL      string `xml:",chardata"`
					} `xml:"res"`
				} `xml:"item"`
			}
			if err := xml.Unmarshal([]byte(body), &didl); err != nil {
				t.Fatal(err)
			}
			item := didl.Item
			if item.Title != title || item.Creator != "APTV" || item.Class != "object.item.videoItem" ||
				item.ID != "f-0" || item.ParentID != "0" || item.Restricted != "0" ||
				item.Resource.Protocol != tc.protocol || item.Resource.URL != tc.url {
				t.Fatalf("unexpected DIDL-Lite: %s", body)
			}
		})
	}
}

func TestControllerReceiverRoundTrip(t *testing.T) {
	ctx := t.Context()
	events := make(chan ReceivedMedia, 16)
	dev, receiver := startTestReceiver(t, func(event ReceivedMedia) { events <- event })
	client := NewClient(nil)
	controller := NewController(client)
	if status := controller.Status(); status.State != CastIdle {
		t.Fatalf("initial status = %+v", status)
	}

	devices, err := discoverAt(ctx, nil, time.Second, receiver.SSDPAddress(), nil)
	if err != nil || len(devices) != 1 || devices[0].ID != dev.ID {
		t.Fatalf("SSDP discovery: %+v, %v", devices, err)
	}
	dev = devices[0]
	title := "体育 & 新闻 <HD>"
	stream := "https://example.test/live?a=1&b=2"
	if err := controller.Cast(ctx, dev, title, stream, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if status := controller.Status(); status != (CastStatus{
		State: CastCasting, DeviceID: dev.ID, DeviceName: dev.FriendlyName, StreamURL: stream,
	}) {
		t.Fatalf("casting status = %+v", status)
	}

	assertTransport := func(want string) {
		t.Helper()
		message, err := client.call(ctx, dev.AVTransportURL, avTransportType, "GetTransportInfo", instanceZero)
		if err != nil || !strings.Contains(message.Inner, soapArgument("CurrentTransportState", want)) {
			t.Fatalf("transport = %s, %v; want %s", message.Inner, err, want)
		}
	}
	assertTransport("PLAYING")
	if err := controller.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	assertTransport("PAUSED_PLAYBACK")
	target := time.Hour + 2*time.Minute + 3*time.Second
	if err := controller.Seek(ctx, target); err != nil {
		t.Fatal(err)
	}
	if position, err := client.GetPositionInfo(ctx, dev.AVTransportURL); err != nil ||
		position != (PositionInfo{RelTime: target}) {
		t.Fatalf("position = %+v, %v", position, err)
	}
	if err := controller.SetVolume(ctx, 42); err != nil {
		t.Fatal(err)
	}
	if err := controller.SetMute(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := controller.Play(ctx); err != nil {
		t.Fatal(err)
	}
	if err := controller.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	assertTransport("STOPPED")
	if status := controller.Status(); status.State != CastIdle || status.DeviceID != "" {
		t.Fatalf("stop status = %+v", status)
	}

	want := []string{"SetAVTransportURI", "Play", "Pause", "Seek", "SetVolume", "SetMute", "Play", "Stop"}
	if len(events) != len(want) {
		t.Fatalf("received %d events, want %d", len(events), len(want))
	}
	for _, action := range want {
		event := <-events
		if event.Action != action || event.Title != title || event.URL != stream {
			t.Fatalf("event = %+v, want action %s and original media", event, action)
		}
		if action == "Seek" && event.Position != target {
			t.Fatalf("seek position = %s, want %s", event.Position, target)
		}
		if action == "SetVolume" && event.Volume != 42 {
			t.Fatalf("volume = %d, want 42", event.Volume)
		}
		if action == "SetMute" && !event.Muted {
			t.Fatal("mute event did not set muted")
		}
	}
}

func TestSOAPClient(t *testing.T) {
	type received struct {
		action string
		body   string
	}
	requests := make(chan received, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := readXMLBody(r.Body)
		if err != nil {
			t.Error(err)
		}
		requests <- received{r.Header.Get("SOAPAction"), string(body)}
		switch r.Header.Get("SOAPAction") {
		case `"` + avTransportType + `#GetPositionInfo"`:
			writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
				"<TrackDuration>25:00:00</TrackDuration><RelTime>02:03:04.125</RelTime><TrackURI>rtsp://example.test/stream</TrackURI>"))
		case `"` + avTransportType + `#Pause"`:
			writeSOAPFault(w, 701, "Transition not available")
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()

	client := NewClient(server.Client())
	if err := client.SetNextAVTransportURI(t.Context(), server.URL, "rtsp://example.test/stream?a=1&b=2", "Next & Live"); err != nil {
		t.Fatal(err)
	}
	next := <-requests
	if next.action != `"`+avTransportType+`#SetNextAVTransportURI"` || !strings.Contains(next.body, "http://schemas.xmlsoap.org/soap/encoding/") {
		t.Fatalf("unexpected SOAP action: %+v", next)
	}
	message, err := decodeSOAP([]byte(next.body))
	if err != nil {
		t.Fatal(err)
	}
	args, err := soapArgumentValues(message.Element)
	if err != nil || args["InstanceID"] != "0" || args["NextURI"] != "rtsp://example.test/stream?a=1&b=2" ||
		metadataTitle(args["NextURIMetaData"]) != "Next & Live" {
		t.Fatalf("invalid SetNextAVTransportURI arguments: %+v, %v", args, err)
	}
	position, err := client.GetPositionInfo(t.Context(), server.URL)
	if err != nil || position != (PositionInfo{TrackDuration: 25 * time.Hour, RelTime: 2*time.Hour + 3*time.Minute + 4125*time.Millisecond, TrackURI: "rtsp://example.test/stream"}) {
		t.Fatalf("position = %+v, %v", position, err)
	}

	err = client.Pause(t.Context(), server.URL)
	var fault *SOAPFault
	if !errors.As(err, &fault) || fault.Code != 701 || fault.Description != "Transition not available" {
		t.Fatalf("expected UPnP fault, got %v", err)
	}
}

func TestEnhancedCastLifetimeAndFallback(t *testing.T) {
	dev, _ := startTestReceiver(t, nil)
	controller := NewController(nil)
	t.Cleanup(func() { _ = controller.Stop(context.Background()) })
	raw := "rtsp://example.test/live"
	lan := "http://192.0.2.20:9000/local.m3u8"
	headers := map[string]string{"User-Agent": "Cast UA"}
	caller, cancel := context.WithCancel(t.Context())
	defer cancel()
	var relayContext context.Context
	var stopped atomic.Int32
	relay := func(ctx context.Context, url string, relayHeaders map[string]string) (string, func(), error) {
		relayContext = ctx
		if status := controller.Status(); status.State != CastPreparing {
			t.Errorf("relay startup status = %+v", status)
		}
		if url != raw || relayHeaders["User-Agent"] != "Cast UA" {
			t.Errorf("relay got %q, %v", url, relayHeaders)
		}
		delete(relayHeaders, "User-Agent")
		return lan, func() { stopped.Add(1) }, nil
	}
	if err := controller.Cast(caller, dev, "Enhanced", raw, headers, true, relay); err != nil {
		t.Fatal(err)
	}
	cancel()
	if relayContext.Err() != nil || stopped.Load() != 0 || headers["User-Agent"] != "Cast UA" {
		t.Fatal("active relay was canceled early or input headers were modified")
	}
	if status := controller.Status(); !status.Enhanced || status.StreamURL != lan || status.Warning != "" {
		t.Fatalf("enhanced status = %+v", status)
	}
	if err := controller.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := controller.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if stopped.Load() != 1 || !errors.Is(relayContext.Err(), context.Canceled) {
		t.Fatalf("cleanup count = %d, relay context = %v", stopped.Load(), relayContext.Err())
	}

	failingRelay := func(context.Context, string, map[string]string) (string, func(), error) {
		return "", func() { stopped.Add(1) }, errors.New("relay failed to start")
	}
	if err := controller.Cast(t.Context(), dev, "Fallback", raw, nil, true, failingRelay); err != nil {
		t.Fatal(err)
	}
	if status := controller.Status(); status.Enhanced || status.StreamURL != raw ||
		!strings.Contains(status.Warning, "增强投屏启动失败") || !strings.Contains(status.Warning, nonHTTPWarning) || stopped.Load() != 2 {
		t.Fatalf("fallback status = %+v, cleanup count = %d", status, stopped.Load())
	}
	if err := controller.Cast(t.Context(), dev, "Plain", raw, nil, false, relay); err != nil {
		t.Fatal(err)
	}
	if status := controller.Status(); status.Enhanced || status.Warning != nonHTTPWarning {
		t.Fatalf("direct cast status = %+v", status)
	}
}

func TestSupersededCastRequest(t *testing.T) {
	dev, _ := startTestReceiver(t, nil)
	controller := NewController(nil)
	t.Cleanup(func() { _ = controller.Stop(context.Background()) })
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	first := make(chan error, 1)
	var stopped atomic.Int32
	go func() {
		first <- controller.Cast(t.Context(), dev, "First", "rtsp://example.test/first", nil, true,
			func(ctx context.Context, _ string, _ map[string]string) (string, func(), error) {
				started <- ctx
				<-release
				return "http://example.test/old-relay", func() { stopped.Add(1) }, nil
			})
	}()
	relayCtx := receive(t, started)
	if err := controller.Cast(t.Context(), dev, "Second", "http://example.test/second", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	receive(t, relayCtx.Done())
	close(release)
	if err := receive(t, first); !errors.Is(err, context.Canceled) {
		t.Fatalf("first cast returned %v", err)
	}
	if status := controller.Status(); status.State != CastCasting || status.StreamURL != "http://example.test/second" ||
		status.Error != "" || stopped.Load() != 1 {
		t.Fatalf("new cast status = %+v, stale cleanup count = %d", status, stopped.Load())
	}
}

func TestSupersededCastStopsOldDeviceBeforeSendingNewURI(t *testing.T) {
	controller := NewController(nil)
	ctx := t.Context()
	actions := make(chan string, 8)
	started := make(chan struct{})
	var plays atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
		actions <- action
		if action == "Play" && plays.Add(1) == 1 {
			close(started)
			// Read the request body so net/http can observe the client closing
			// its connection while this command is in progress.
			_, _ = readXMLBody(r.Body)
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	defer controller.Stop(context.Background())
	dev := Device{ID: "uuid:superseded-soap", AVTransportURL: server.URL}
	first := make(chan error, 1)
	go func() {
		first <- controller.Cast(ctx, dev, "First", "http://example.test/one", nil, false, nil)
	}()
	receive(t, started)
	if status := controller.Status(); status.State != CastConnecting {
		t.Fatalf("first cast status = %+v", status)
	}
	if err := controller.Cast(ctx, dev, "Second", "http://example.test/two", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, first); !errors.Is(err, context.Canceled) {
		t.Fatalf("first cast returned %v", err)
	}
	for _, want := range []string{"SetAVTransportURI", "Play", "Stop", "SetAVTransportURI", "Play"} {
		if got := receive(t, actions); got != want {
			t.Fatalf("action = %q, want %q", got, want)
		}
	}
}

func TestControllerClaimAndFailedCastRollback(t *testing.T) {
	dev, _ := startTestReceiver(t, nil)
	controller, other := NewController(nil), NewController(nil)
	t.Cleanup(func() { _ = controller.Stop(context.Background()); _ = other.Stop(context.Background()) })
	if err := controller.Cast(t.Context(), dev, "One", "http://example.test/one", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	err := other.Cast(t.Context(), dev, "Two", "http://example.test/two", nil, false, nil)
	if status := other.Status(); !errors.Is(err, ErrDeviceClaimed) || status.State != CastIdle || status.Error == "" {
		t.Fatalf("second controller: %+v, %v", status, err)
	}
	if err := controller.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}

	actions := make(chan string, 4)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("SOAPAction")
		actions <- header
		if strings.HasSuffix(header, `#Play"`) {
			writeSOAPFault(w, 701, "Transition not available")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer failing.Close()
	backend := dev
	backend.AVTransportURL = failing.URL
	var cleaned atomic.Int32
	err = controller.Cast(t.Context(), backend, "Failure", "http://example.test/live", nil, true,
		func(context.Context, string, map[string]string) (string, func(), error) {
			return "http://example.test/relay", func() { cleaned.Add(1) }, nil
		})
	var fault *SOAPFault
	status := controller.Status()
	if !errors.As(err, &fault) || status.State != CastIdle || status.Error != castFailure || cleaned.Load() != 1 {
		t.Fatalf("rollback: err=%v status=%+v cleanup=%d", err, status, cleaned.Load())
	}
	for _, action := range []string{"SetAVTransportURI", "Play", "Stop"} {
		if got := receive(t, actions); got != `"`+avTransportType+"#"+action+`"` {
			t.Fatalf("action = %q, want %s", got, action)
		}
	}
	if err := other.Cast(t.Context(), dev, "Two", "http://example.test/two", nil, false, nil); err != nil {
		t.Fatalf("claim was not released after rollback: %v", err)
	}
}

func TestReceiverRejectsLocalFileURI(t *testing.T) {
	var callbacks atomic.Int32
	dev, _ := startTestReceiver(t, func(ReceivedMedia) { callbacks.Add(1) })
	err := NewClient(nil).SetAVTransportURI(t.Context(), dev.AVTransportURL, "file:///local/media", "Local file")
	var fault *SOAPFault
	if !errors.As(err, &fault) || fault.Code != 714 || callbacks.Load() != 0 {
		t.Fatalf("local URI: got %v and %d callbacks", err, callbacks.Load())
	}
}

func TestReceiverSSDPBindErrorKeepsHTTP(t *testing.T) {
	for _, port := range []int{0, 1900} {
		t.Run(fmt.Sprintf("port_%d", port), func(t *testing.T) {
			occupied, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
			if err != nil {
				if port == 1900 {
					t.Skipf("cannot reserve the standard SSDP port for this test: %v", err)
				}
				t.Fatal(err)
			}
			defer occupied.Close()
			receiver := &Receiver{ListenAddr: "127.0.0.1:0", SSDPAddr: occupied.LocalAddr().String()}
			defer receiver.Stop()
			httpAddr, err := receiver.Start(t.Context())
			if !isAddressInUse(err) || httpAddr == "" || receiver.SSDPAddress() != "" {
				t.Fatalf("Start = %q, %v", httpAddr, err)
			}
			if port == 1900 && !errors.Is(err, ErrSSDPPortInUse) {
				t.Fatalf("expected the standard SSDP port diagnostic, got %v", err)
			}
			if _, err := fetchDescription(t.Context(), http.DefaultClient, "http://"+httpAddr+descriptionPath); err != nil {
				t.Fatalf("HTTP fallback: %v", err)
			}
		})
	}
}

func TestDiscoverDeduplicatesAndSorts(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		name := strings.TrimPrefix(r.URL.Path, "/")
		renderer := func(name, endpoint string) string {
			return fmt.Sprintf("<device><UDN>uuid:%s</UDN><friendlyName>%s</friendlyName><serviceList>"+
				"<service><serviceType>%s</serviceType><controlURL>%s</controlURL></service></serviceList></device>", name, name, avTransportType, endpoint)
		}
		if name == "alpha" {
			fmt.Fprint(w, "<root><device><deviceList>",
				renderer("off-peer", "http://192.0.2.1/control"),
				renderer("beta", "/beta-control"), renderer(name, "/control"),
				"</deviceList></device></root>")
			return
		}
		fmt.Fprint(w, "<root>", renderer(name, "/control"), "</root>")
	}))
	defer server.Close()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var targetsMu sync.Mutex
	var targets []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		buffer := make([]byte, 2048)
		for range 2 {
			n, sender, err := conn.ReadFromUDP(buffer)
			if err != nil {
				return
			}
			_, header, err := readSSDPPacket(buffer[:n])
			if err != nil {
				return
			}
			targetsMu.Lock()
			targets = append(targets, header.Get("ST"))
			targetsMu.Unlock()
			for _, suffix := range []string{"/Zebra", "/alpha", "/Zebra"} {
				response := "HTTP/1.1 200 OK\r\nlocation: " + server.URL + suffix + "\r\n\r\n"
				_, _ = conn.WriteToUDP([]byte(response), sender)
			}
		}
	}()

	devices, err := discoverAt(ctx, server.Client(), time.Second, conn.LocalAddr().String(), nil)
	receive(t, done)
	targetsMu.Lock()
	defer targetsMu.Unlock()
	if err != nil || calls.Load() != 2 || len(devices) != 3 ||
		devices[0].FriendlyName != "alpha" || devices[1].FriendlyName != "beta" ||
		devices[1].AVTransportURL != server.URL+"/beta-control" || devices[2].FriendlyName != "Zebra" ||
		!slices.Equal(targets, []string{avTransportType, mediaRendererType}) {
		t.Fatalf("devices = %+v, %v; requests = %d; targets = %v", devices, err, calls.Load(), targets)
	}
}

func TestDiscoverOnSelectedMulticastInterface(t *testing.T) {
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("cannot list interfaces: %v", err)
	}
	var interfaces []ssdpInterface
	for _, iface := range ifaces {
		const flags = net.FlagUp | net.FlagLoopback | net.FlagMulticast
		if iface.Flags&flags == flags {
			interfaces = append(interfaces, ssdpInterface{device: iface, ip: [4]byte{127, 0, 0, 1}})
			break
		}
	}
	if len(interfaces) == 0 {
		t.Skip("no multicast-capable loopback")
	}
	sockets, err := listenSSDP("239.255.255.250:0", interfaces)
	if err != nil {
		t.Skipf("cannot join multicast on loopback: %v", err)
	}
	socket := sockets[0]
	defer socket.conn.Close()
	target := socket.conn.LocalAddr().(*net.UDPAddr)
	group := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: target.Port}
	requireMulticastLoopback(t, socket.conn, &interfaces[0].device, group)
	destination := group.String()

	dev, receiver := startTestReceiver(t, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		receiver.run.serveSSDP(socket)
	}()
	defer func() {
		_ = socket.conn.Close()
		receive(t, done)
	}()
	devices, err := discoverAt(t.Context(), nil, time.Second, destination, interfaces)
	if err != nil || len(devices) != 1 || devices[0].ID != dev.ID {
		t.Fatalf("multicast discovery on %s: %+v, %v", interfaces[0].device.Name, devices, err)
	}
}

// Some hosted adapters advertise multicast but do not deliver local group
// traffic. Check a plain UDP datagram independently of SSDP discovery.
func requireMulticastLoopback(t *testing.T, receiver *net.UDPConn, iface *net.Interface, group *net.UDPAddr) {
	t.Helper()
	sender, err := net.ListenUDP("udp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	out := ipv4.NewPacketConn(sender)
	if err := out.SetMulticastInterface(iface); err != nil {
		t.Skipf("cannot select loopback multicast interface %s: %v", iface.Name, err)
	}
	// Winsock applies IP_MULTICAST_LOOP on the reader, Unix on the writer.
	for _, conn := range []*ipv4.PacketConn{out, ipv4.NewPacketConn(receiver)} {
		if err := conn.SetMulticastLoopback(true); err != nil {
			t.Skipf("cannot enable local multicast on %s: %v", iface.Name, err)
		}
	}
	if _, err := sender.WriteToUDP([]byte("probe"), group); err != nil {
		t.Skipf("cannot send multicast on %s: %v", iface.Name, err)
	}
	if err := receiver.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var buf [16]byte
	n, _, err := receiver.ReadFromUDP(buf[:])
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Skipf("multicast probe did not reach loopback interface %s", iface.Name)
	}
	if err != nil || string(buf[:n]) != "probe" {
		t.Fatalf("loopback multicast probe = %q, %v", buf[:n], err)
	}
	if err := receiver.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentControlsAndLifecycle(t *testing.T) {
	ctx := t.Context()
	var events atomic.Int32
	dev, receiver := startTestReceiver(t, func(ReceivedMedia) { events.Add(1) })
	controller := NewController(nil)
	const stream = "http://example.test/live"
	t.Cleanup(func() { _ = controller.Stop(context.Background()) })
	if err := controller.Cast(ctx, dev, "Concurrent", stream, nil, false, nil); err != nil {
		t.Fatal(err)
	}

	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 5 {
				err := controller.Cast(ctx, dev, "Concurrent", stream, nil, false, nil)
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
				for _, action := range []func(context.Context) error{controller.Play, controller.Pause, controller.Stop} {
					err := action(ctx)
					if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrNoActiveCast) {
						t.Error(err)
					}
				}
				_ = controller.Status()
			}
		})
	}
	workers.Wait()
	if err := controller.Stop(ctx); err != nil || controller.Status().State != CastIdle || events.Load() < 2 {
		t.Fatalf("stop = %v, status = %+v, events = %d", err, controller.Status(), events.Load())
	}

	if err := receiver.Stop(); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	addr, err := receiver.Start(runCtx)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := fetchDescription(ctx, http.DefaultClient, "http://"+addr+descriptionPath)
	if err != nil || restarted.ID != dev.ID {
		t.Fatalf("restarted device = %+v, %v", restarted, err)
	}
	cancel()
	wait := time.NewTimer(3 * time.Second)
	defer wait.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for receiver.SSDPAddress() != "" {
		select {
		case <-wait.C:
			t.Fatal("receiver did not stop after context cancellation")
		case <-tick.C:
		}
	}
}

func startTestReceiver(t *testing.T, onReceive func(ReceivedMedia)) (Device, *Receiver) {
	t.Helper()
	receiver := &Receiver{
		FriendlyName: "Receiver & TV",
		ListenAddr:   "127.0.0.1:0",
		SSDPAddr:     "127.0.0.1:0",
		OnReceive:    onReceive,
	}
	t.Cleanup(func() {
		if err := receiver.Stop(); err != nil {
			t.Error(err)
		}
	})
	addr, err := receiver.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	dev, err := fetchDescription(t.Context(), http.DefaultClient, "http://"+addr+descriptionPath)
	if err != nil {
		t.Fatal(err)
	}
	return *dev, receiver
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for result")
		var zero T
		return zero
	}
}

func TestClientReadsSOAP12Fault(t *testing.T) {
	for _, detail := range []bool{false, true} {
		t.Run(fmt.Sprintf("detail=%t", detail), func(t *testing.T) {
			const reason = "Device is busy"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				body := `<s:Code><s:Value>s:Receiver</s:Value></s:Code><s:Reason><s:Text xml:lang="en">Device is busy</s:Text></s:Reason>`
				if detail {
					body += `<s:Detail><UPnPError><errorCode>701</errorCode><errorDescription>Transition unavailable</errorDescription></UPnPError></s:Detail>`
				}
				fmt.Fprint(w, `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><s:Fault>`+body+`</s:Fault></s:Body></s:Envelope>`)
			}))
			defer srv.Close()
			err := NewClient(srv.Client()).Play(t.Context(), srv.URL)
			var f *SOAPFault
			if !errors.As(err, &f) {
				t.Fatalf("fault = %v", err)
			}
			if detail && (f.Code != 701 || f.Description != "Transition unavailable") || !detail && f.Description != reason {
				t.Fatalf("lost SOAP fault detail: %+v", f)
			}
		})
	}
}

func TestOpenHomeSeekAndStopRespectCastTrack(t *testing.T) {
	for _, current := range []string{"7", "8", "invalid"} {
		t.Run(current, func(t *testing.T) {
			var actions []string
			var mu sync.Mutex
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
				mu.Lock()
				actions = append(actions, action)
				mu.Unlock()
				var reply string
				switch action {
				case "Insert":
					reply = "<NewId>7</NewId>"
				case "Id":
					reply = "<Value>" + current + "</Value>"
				case "SeekSecondAbsolute", "DeleteId":
					body, err := io.ReadAll(r.Body)
					want := "<Value>7</Value>"
					if action == "SeekSecondAbsolute" {
						want = "<Value>65</Value>"
					}
					if err != nil || !strings.Contains(string(body), want) {
						t.Errorf("%s = %q, %v", action, body, err)
					}
				}
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(OpenHomePlaylistServiceType, action+"Response", reply))
			}))
			defer srv.Close()
			c := NewController(NewClient(srv.Client()))
			defer c.Close()
			c.SetPollInterval(time.Hour)
			dev := Device{ID: "uuid:track-" + current, OpenHomePlaylistControlURL: srv.URL}
			if err := c.Cast(t.Context(), dev, "Radio", "http://example.test/radio.mp3", nil, false, nil); err != nil {
				t.Fatal(err)
			}
			if err := c.Seek(t.Context(), 65*time.Second+time.Millisecond); (err != nil) != (current != "7") {
				t.Errorf("seek %s: %v", current, err)
			}
			if err := c.Stop(t.Context()); (err != nil) != (current == "invalid") {
				t.Fatalf("stop %s: %v", current, err)
			}
			want := []string{"Insert", "SeekId", "Play", "Id"}
			if current == "7" {
				want = append(want, "SeekSecondAbsolute")
			}
			want = append(want, "Id")
			if current == "7" {
				want = append(want, "Stop")
			}
			want = append(want, "DeleteId")
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(actions, want) {
				t.Fatalf("SOAP actions = %v, want %v", actions, want)
			}
		})
	}
}

func TestDIDLLiteAdvertisesAudioBroadcastMIME(t *testing.T) {
	for _, tc := range []struct{ url, mime string }{
		{"https://stream.example/radio.MP3?token=1", "audio/mpeg"},
		{"http://stream.example/listen.aac", "audio/aac"},
		{"rtsp://stream.example/live.m4a", "audio/mp4"},
	} {
		got := BuildDIDLLite("Radio", tc.url)
		if !strings.Contains(got, ":*:"+tc.mime+":") || !strings.Contains(got, "object.item.audioItem.audioBroadcast") {
			t.Fatalf("DIDL-Lite for %s = %s", tc.url, got)
		}
	}
}

func TestSeekVerifiesLiveTrackURIBetweenPolls(t *testing.T) {
	const (
		rawA   = "https://origin.example/ep1.mp4"
		rawB   = "https://origin.example/ep2.mp4"
		relayA = "http://192.168.1.50:19001/a.mp4"
		relayB = "http://192.168.1.50:19002/b.mp4"
	)

	for _, tc := range []struct {
		name               string
		advanceToB         bool
		omitPositionURI    bool
		wantErr            error
		wantSeekCalls      int
		wantPosHookUpdates int
	}{
		{
			name:               "renderer advanced to B via GetPositionInfo",
			advanceToB:         true,
			wantErr:            ErrStaleTrack,
			wantSeekCalls:      0,
			wantPosHookUpdates: 1,
		},
		{
			name:               "renderer advanced to B via GetMediaInfo fallback",
			advanceToB:         true,
			omitPositionURI:    true,
			wantErr:            ErrStaleTrack,
			wantSeekCalls:      0,
			wantPosHookUpdates: 1,
		},
		{
			name:               "renderer still on A allows Seek",
			advanceToB:         false,
			wantErr:            nil,
			wantSeekCalls:      1,
			wantPosHookUpdates: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu          sync.Mutex
				currentURI  string
				nextURI     string
				relTime     = "00:00:12"
				duration    = "00:10:00"
				seekTargets []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
				bodyBytes, _ := io.ReadAll(r.Body)
				body := string(bodyBytes)

				mu.Lock()
				var reply string
				switch action {
				case "SetAVTransportURI":
					if _, after, ok := strings.Cut(body, "<CurrentURI>"); ok {
						uri, _, _ := strings.Cut(after, "</CurrentURI>")
						currentURI = uri
					}
				case "SetNextAVTransportURI":
					if _, after, ok := strings.Cut(body, "<NextURI>"); ok {
						uri, _, _ := strings.Cut(after, "</NextURI>")
						nextURI = uri
					}
				case "GetPositionInfo":
					reportedURI := currentURI
					if tc.omitPositionURI {
						reportedURI = ""
					}
					reply = fmt.Sprintf(
						"<Track>1</Track><TrackDuration>%s</TrackDuration><TrackMetaData></TrackMetaData><TrackURI>%s</TrackURI><RelTime>%s</RelTime><AbsTime>%s</AbsTime><RelCount>0</RelCount><AbsCount>0</AbsCount>",
						duration, reportedURI, relTime, relTime,
					)
				case "GetMediaInfo":
					reply = fmt.Sprintf(
						"<NrTracks>1</NrTracks><MediaDuration>%s</MediaDuration><CurrentURI>%s</CurrentURI><CurrentURIMetaData></CurrentURIMetaData><NextURI>%s</NextURI><NextURIMetaData></NextURIMetaData>",
						duration, currentURI, nextURI,
					)
				case "Seek":
					if _, after, ok := strings.Cut(body, "<Target>"); ok {
						tgt, _, _ := strings.Cut(after, "</Target>")
						seekTargets = append(seekTargets, tgt)
					}
				}
				mu.Unlock()
				writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, action+"Response", reply))
			}))
			t.Cleanup(srv.Close)

			c := NewController(NewClient(srv.Client()))
			defer c.Close()
			c.SetPollInterval(time.Hour)

			var (
				relayAStopped atomic.Bool
				relayBStopped atomic.Bool
			)
			relayFn := func(_ context.Context, rawURL string, _ map[string]string) (string, func(), error) {
				if rawURL == rawA {
					return relayA, func() { relayAStopped.Store(true) }, nil
				}
				return relayB, func() { relayBStopped.Store(true) }, nil
			}

			var (
				hookMu      sync.Mutex
				hookUpdates []PositionInfo
				hookCastIDs []uint64
			)
			c.SetOnPositionUpdate(func(id uint64, pos PositionInfo) {
				_ = c.Status()
				_, _ = c.LastPosition(id)
				hookMu.Lock()
				hookCastIDs = append(hookCastIDs, id)
				hookUpdates = append(hookUpdates, pos)
				hookMu.Unlock()
			})

			dev := Device{ID: "uuid:seek-between-polls-" + tc.name, FriendlyName: "LivingRoomTV", AVTransportURL: srv.URL}
			if err := c.Cast(t.Context(), dev, "Ep 1", rawA, nil, true, relayFn); err != nil {
				t.Fatalf("Cast: %v", err)
			}
			castID := c.ActiveCastID()
			if err := c.SetNext(t.Context(), "Ep 2", rawB, nil, true, relayFn); err != nil {
				t.Fatalf("SetNext: %v", err)
			}

			if tc.advanceToB {
				mu.Lock()
				currentURI = nextURI
				nextURI = ""
				relTime = "00:00:03"
				duration = "00:02:00"
				mu.Unlock()
			}

			seekCtx := WithExpectedTrackURI(WithExpectedCastID(t.Context(), castID), relayA)
			err := c.Seek(seekCtx, 45*time.Second)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Seek error = %v, want %v", err, tc.wantErr)
			}

			mu.Lock()
			gotSeeks := len(seekTargets)
			mu.Unlock()
			if gotSeeks != tc.wantSeekCalls {
				t.Fatalf("renderer Seek calls = %d, want %d", gotSeeks, tc.wantSeekCalls)
			}

			hookMu.Lock()
			gotHooks := len(hookUpdates)
			var lastHook PositionInfo
			var lastHookID uint64
			if gotHooks > 0 {
				lastHook = hookUpdates[gotHooks-1]
				lastHookID = hookCastIDs[gotHooks-1]
			}
			hookMu.Unlock()
			if gotHooks != tc.wantPosHookUpdates {
				t.Fatalf("position hook updates = %d, want %d", gotHooks, tc.wantPosHookUpdates)
			}

			if tc.advanceToB {
				if lastHookID != castID || !SameMediaURI(lastHook.TrackURI, relayB) || lastHook.TrackDuration != 2*time.Minute {
					t.Fatalf("hook update = (id=%d, %+v), want castID=%d TrackURI=%s dur=2m", lastHookID, lastHook, castID, relayB)
				}
				lastPos, ok := c.LastPosition(castID)
				if !ok || !SameMediaURI(lastPos.TrackURI, relayB) {
					t.Fatalf("LastPosition = (%+v, %v), want TrackURI=%s", lastPos, ok, relayB)
				}
				if !relayAStopped.Load() || relayBStopped.Load() {
					t.Fatalf("relay state after promotion: A stopped=%v (want true), B stopped=%v (want false)", relayAStopped.Load(), relayBStopped.Load())
				}
			}
		})
	}
}

func TestControllerSeekAbsTimeFallbackOnFault710(t *testing.T) {
	const (
		streamA = "http://127.0.0.1:18080/live/streamA.ts"
		streamB = "http://127.0.0.1:18080/live/streamB.ts"
	)

	tests := []struct {
		name           string
		relTimeFault   int    // SOAP fault code returned for REL_TIME Seek (0 = use HTTP 500 or timeout)
		relTimeHTTP500 bool   // plain HTTP 500 without SOAP fault
		relTimeTimeout bool   // delay REL_TIME Seek past context deadline
		nrTracks       string // GetMediaInfo NrTracks
		mediaURI       string // GetMediaInfo CurrentURI
		mediaFault     bool   // GetMediaInfo returns SOAP fault
		trackNum       string // GetPositionInfo Track
		trackURI       string // GetPositionInfo TrackURI
		posFault       bool   // GetPositionInfo returns SOAP fault
		wantErr        bool
		wantErrIs      error
		wantFaultCode  int
		wantUnits      []string
		wantPublished  string
	}{
		{
			name:          "fault 710 retries once with ABS_TIME on verified single-track URI",
			relTimeFault:  710,
			nrTracks:      "1",
			mediaURI:      streamA,
			trackNum:      "1",
			trackURI:      streamA,
			wantErr:       false,
			wantUnits:     []string{"REL_TIME", "ABS_TIME"},
		},
		{
			name:          "fault 710 publishes track advance and returns ErrStaleTrack when renderer TrackURI changed",
			relTimeFault:  710,
			nrTracks:      "1",
			mediaURI:      streamA,
			trackNum:      "1",
			trackURI:      streamB,
			wantErr:       true,
			wantErrIs:     ErrStaleTrack,
			wantUnits:     []string{"REL_TIME"},
			wantPublished: streamB,
		},
		{
			name:          "fault 710 publishes track advance on Track > 1 with new TrackURI",
			relTimeFault:  710,
			nrTracks:      "2",
			mediaURI:      streamB,
			trackNum:      "2",
			trackURI:      streamB,
			wantErr:       true,
			wantErrIs:     ErrStaleTrack,
			wantUnits:     []string{"REL_TIME"},
			wantPublished: streamB,
		},
		{
			name:          "fault 710 does not retry on empty medium NrTracks == 0",
			relTimeFault:  710,
			nrTracks:      "0",
			mediaURI:      streamA,
			trackNum:      "1",
			trackURI:      streamA,
			wantErr:       true,
			wantFaultCode: 710,
			wantUnits:     []string{"REL_TIME"},
		},
		{
			name:          "fault 710 does not retry on stopped track CurrentTrack == 0",
			relTimeFault:  710,
			nrTracks:      "1",
			mediaURI:      streamA,
			trackNum:      "0",
			trackURI:      streamA,
			wantErr:       true,
			wantFaultCode: 710,
			wantUnits:     []string{"REL_TIME"},
		},
		{
			name:          "fault 710 does not retry when renderer CurrentURI changed",
			relTimeFault:  710,
			nrTracks:      "1",
			mediaURI:      streamB,
			trackNum:      "1",
			trackURI:      streamA,
			wantErr:       true,
			wantFaultCode: 710,
			wantUnits:     []string{"REL_TIME"},
		},
		{
			name:          "fault 710 does not retry on multi-track media NrTracks > 1",
			relTimeFault:  710,
			nrTracks:      "2",
			mediaURI:      streamA,
			trackNum:      "1",
			trackURI:      streamA,
			wantErr:       true,
			wantFaultCode: 710,
			wantUnits:     []string{"REL_TIME"},
		},
		{
			name:          "fault 710 does not retry on multi-track Track > 1",
			relTimeFault:  710,
			nrTracks:      "1",
			mediaURI:      streamA,
			trackNum:      "2",
			trackURI:      streamA,
			wantErr:       true,
			wantFaultCode: 710,
			wantUnits:     []string{"REL_TIME"},
		},
		{
			name:          "fault 710 does not retry when GetMediaInfo verification fails",
			relTimeFault:  710,
			mediaFault:    true,
			trackNum:      "1",
			trackURI:      streamA,
			wantErr:       true,
			wantFaultCode: 710,
			wantUnits:     []string{"REL_TIME"},
		},
		{
			name:          "fault 710 does not retry when GetPositionInfo verification fails",
			relTimeFault:  710,
			nrTracks:      "1",
			mediaURI:      streamA,
			posFault:      true,
			wantErr:       true,
			wantFaultCode: 710,
			wantUnits:     []string{"REL_TIME"},
		},
		{
			name:          "non-710 fault 701 does not retry",
			relTimeFault:  701,
			nrTracks:      "1",
			mediaURI:      streamA,
			trackNum:      "1",
			trackURI:      streamA,
			wantErr:       true,
			wantFaultCode: 701,
			wantUnits:     []string{"REL_TIME"},
		},
		{
			name:          "non-710 fault 711 does not retry",
			relTimeFault:  711,
			nrTracks:      "1",
			mediaURI:      streamA,
			trackNum:      "1",
			trackURI:      streamA,
			wantErr:       true,
			wantFaultCode: 711,
			wantUnits:     []string{"REL_TIME"},
		},
		{
			name:           "plain HTTP 500 does not retry",
			relTimeHTTP500: true,
			nrTracks:       "1",
			mediaURI:       streamA,
			trackNum:       "1",
			trackURI:       streamA,
			wantErr:        true,
			wantUnits:      []string{"REL_TIME"},
		},
		{
			name:           "timeout does not retry",
			relTimeTimeout: true,
			nrTracks:       "1",
			mediaURI:       streamA,
			trackNum:       "1",
			trackURI:       streamA,
			wantErr:        true,
			wantUnits:      []string{"REL_TIME"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu        sync.Mutex
				seekUnits []string
				absTarget string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := readXMLBody(r.Body)
				msg, err := decodeSOAP(body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				args, _ := soapArgumentValues(msg.Element)
				switch msg.XMLName.Local {
				case "SetAVTransportURI", "Play", "Stop":
					w.WriteHeader(http.StatusOK)
				case "GetTransportInfo":
					writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetTransportInfoResponse",
						"<CurrentTransportState>PLAYING</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"))
				case "GetMediaInfo":
					if tc.mediaFault {
						writeSOAPFault(w, 501, "Action Failed")
						return
					}
					writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetMediaInfoResponse",
						fmt.Sprintf("<NrTracks>%s</NrTracks><MediaDuration>00:10:00</MediaDuration><CurrentURI>%s</CurrentURI><CurrentURIMetaData></CurrentURIMetaData><NextURI></NextURI><NextURIMetaData></NextURIMetaData>",
							tc.nrTracks, tc.mediaURI)))
				case "GetPositionInfo":
					if tc.posFault {
						writeSOAPFault(w, 501, "Action Failed")
						return
					}
					writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "GetPositionInfoResponse",
						fmt.Sprintf("<Track>%s</Track><TrackDuration>00:10:00</TrackDuration><TrackMetaData></TrackMetaData><TrackURI>%s</TrackURI><RelTime>00:00:10</RelTime>",
							tc.trackNum, tc.trackURI)))
				case "Seek":
					unit := args["Unit"]
					target := args["Target"]
					mu.Lock()
					seekUnits = append(seekUnits, unit)
					if unit == "ABS_TIME" {
						absTarget = target
					}
					mu.Unlock()
					if unit == "REL_TIME" {
						if tc.relTimeTimeout {
							select {
							case <-r.Context().Done():
							case <-time.After(2 * time.Second):
							}
							return
						}
						if tc.relTimeHTTP500 {
							http.Error(w, "internal error", http.StatusInternalServerError)
							return
						}
						if tc.relTimeFault != 0 {
							writeSOAPFault(w, tc.relTimeFault, "Seek fault")
							return
						}
					}
					writeXML(w, http.StatusOK, BuildSOAPEnvelope(avTransportType, "SeekResponse", ""))
				default:
					w.WriteHeader(http.StatusOK)
				}
			}))
			defer srv.Close()

			c := NewController(NewClient(srv.Client()))
			defer c.Close()
			c.SetPollInterval(time.Hour)
			var (
				pubMu   sync.Mutex
				pubURIs []string
			)
			c.SetOnPositionUpdate(func(_ uint64, pos PositionInfo) {
				pubMu.Lock()
				pubURIs = append(pubURIs, pos.TrackURI)
				pubMu.Unlock()
			})

			dev := Device{
				ID:             "dev-abs-seek",
				FriendlyName:   "ABS_TIME Renderer",
				AVTransportURL: srv.URL,
			}
			if err := c.Cast(t.Context(), dev, "Stream A", streamA, nil, false, nil); err != nil {
				t.Fatalf("Cast: %v", err)
			}

			seekCtx := t.Context()
			var cancel context.CancelFunc
			if tc.relTimeTimeout {
				seekCtx, cancel = context.WithTimeout(seekCtx, 80*time.Millisecond)
				defer cancel()
			}
			err := c.Seek(seekCtx, 90*time.Second)

			if tc.wantErr {
				if err == nil {
					t.Fatalf("Seek succeeded, want error")
				}
				if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
					t.Fatalf("Seek error = %v, want %v", err, tc.wantErrIs)
				}
				if tc.wantFaultCode != 0 {
					var fault *SOAPFault
					if !errors.As(err, &fault) || fault.Code != tc.wantFaultCode {
						t.Fatalf("Seek error = %v, want UPnP SOAPFault %d", err, tc.wantFaultCode)
					}
				}
				if tc.relTimeTimeout && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Seek timeout error = %v, want DeadlineExceeded", err)
				}
			} else {
				if err != nil {
					t.Fatalf("Seek error = %v, want nil", err)
				}
				mu.Lock()
				gotTarget := absTarget
				mu.Unlock()
				if gotTarget != "00:01:30" {
					t.Fatalf("ABS_TIME Target = %q, want 00:01:30", gotTarget)
				}
			}
			if tc.wantPublished != "" {
				pubMu.Lock()
				gotPub := append([]string(nil), pubURIs...)
				pubMu.Unlock()
				if len(gotPub) == 0 || !SameMediaURI(gotPub[len(gotPub)-1], tc.wantPublished) {
					t.Fatalf("published track URIs = %v, want %s", gotPub, tc.wantPublished)
				}
			}

			mu.Lock()
			gotUnits := append([]string(nil), seekUnits...)
			mu.Unlock()
			if len(gotUnits) != len(tc.wantUnits) {
				t.Fatalf("Seek units = %v, want %v", gotUnits, tc.wantUnits)
			}
			for i := range tc.wantUnits {
				if gotUnits[i] != tc.wantUnits[i] {
					t.Fatalf("Seek units = %v, want %v", gotUnits, tc.wantUnits)
				}
			}
		})
	}
}
