package dlna

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// round58Call is one SOAP request recorded by the mock renderer.
type round58Call struct {
	service string
	action  string
	body    string
}

// round58Renderer is a SOAP renderer stub reused by the OpenHome and
// SetNextAVTransportURI tests. It answers every action with a well-formed
// <ActionResponse> and Insert with a configurable NewId.
type round58Renderer struct {
	server *httptest.Server
	newID  string

	mu    sync.Mutex
	calls []round58Call
}

func round58NewRenderer(t *testing.T, newID string) *round58Renderer {
	t.Helper()
	renderer := &round58Renderer{newID: newID}
	renderer.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxXMLSize))
		if err != nil {
			t.Errorf("read SOAP body: %v", err)
		}
		header := strings.Trim(r.Header.Get("SOAPAction"), `"`)
		service, action, _ := strings.Cut(header, "#")
		renderer.mu.Lock()
		renderer.calls = append(renderer.calls, round58Call{service: service, action: action, body: string(body)})
		renderer.mu.Unlock()
		inner := ""
		if action == "Insert" {
			inner = "<NewId>" + renderer.newID + "</NewId>"
		}
		writeXML(w, http.StatusOK, soapEnvelope(`<u:`+action+`Response xmlns:u="`+escapeXML(service)+`">`+inner+`</u:`+action+`Response>`))
	}))
	t.Cleanup(renderer.server.Close)
	return renderer
}

func (r *round58Renderer) takeCalls() []round58Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	calls := r.calls
	r.calls = nil
	return calls
}

func round58SOAPArgs(t *testing.T, body string) map[string]string {
	t.Helper()
	message, err := decodeSOAP([]byte(body))
	if err != nil {
		t.Fatalf("decode SOAP envelope: %v\n%s", err, body)
	}
	args, err := decodeArguments(message.Inner)
	if err != nil {
		t.Fatalf("decode SOAP arguments: %v\n%s", err, body)
	}
	return args
}

func round58DIDLEntry(t *testing.T, metadata string) (title, streamURL string) {
	t.Helper()
	var didl struct {
		Items []struct {
			Title string `xml:"title"`
			Res   struct {
				URL string `xml:",chardata"`
			} `xml:"res"`
		} `xml:"item"`
	}
	if err := xml.Unmarshal([]byte(metadata), &didl); err != nil {
		t.Fatalf("DIDL metadata is not well-formed: %v\n%s", err, metadata)
	}
	if len(didl.Items) != 1 {
		t.Fatalf("DIDL items = %d, want 1", len(didl.Items))
	}
	return didl.Items[0].Title, didl.Items[0].Res.URL
}

// TestRound58OpenHomePlaylistDescription covers parsing an OpenHome Playlist
// service both on its own (no AVTransport) and next to AVTransport.
func TestRound58OpenHomePlaylistDescription(t *testing.T) {
	const location = "http://192.0.2.30:49152/description.xml"
	playlist := `<service><serviceType>` + OpenHomePlaylistServiceType + `</serviceType><controlURL>oh/playlist</controlURL></service>`
	transport := `<service><serviceType>` + avTransportType + `</serviceType><controlURL>/AVTransport/control</controlURL></service>`
	description := func(services string) string {
		return `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device>` +
			`<friendlyName>OpenHome Box</friendlyName><UDN>uuid:oh-box</UDN><serviceList>` +
			services + `</serviceList></device></root>`
	}

	dev, err := ParseDeviceDescription(location, []byte(description(playlist)))
	if err != nil {
		t.Fatalf("OpenHome-only description: %v", err)
	}
	if dev.OpenHomePlaylistControlURL != "http://192.0.2.30:49152/oh/playlist" {
		t.Fatalf("OpenHomePlaylistControlURL = %q", dev.OpenHomePlaylistControlURL)
	}
	if dev.AVTransportURL != "" {
		t.Fatalf("AVTransportURL = %q, want empty", dev.AVTransportURL)
	}
	if !dev.usesOpenHomePlaylist() {
		t.Fatal("OpenHome-only device should route through the playlist service")
	}

	dual, err := ParseDeviceDescription(location, []byte(description(playlist+transport)))
	if err != nil || dual.AVTransportURL != "http://192.0.2.30:49152/AVTransport/control" ||
		dual.OpenHomePlaylistControlURL != "http://192.0.2.30:49152/oh/playlist" {
		t.Fatalf("dual-service device = %+v, %v", dual, err)
	}
	if dual.usesOpenHomePlaylist() {
		t.Fatal("dual-service device must keep using AVTransport")
	}

	embedded := `<root xmlns="urn:schemas-upnp-org:device-1-0"><device><friendlyName>Root</friendlyName><UDN>uuid:root</UDN>` +
		`<deviceList><device><friendlyName>Child</friendlyName><UDN>uuid:child</UDN><serviceList>` + playlist +
		`</serviceList></device></deviceList></device></root>`
	child, err := ParseDeviceDescription(location, []byte(embedded))
	if err != nil || child.ID != "uuid:child" || child.OpenHomePlaylistControlURL != "http://192.0.2.30:49152/oh/playlist" {
		t.Fatalf("embedded OpenHome device = %+v, %v", child, err)
	}

	rejected := []string{
		// no UDN
		`<root><device><friendlyName>No UDN</friendlyName><serviceList>` + playlist + `</serviceList></device></root>`,
		// unsupported control URL scheme
		`<root><device><UDN>uuid:file</UDN><serviceList><service><serviceType>` + OpenHomePlaylistServiceType +
			`</serviceType><controlURL>file:///playlist</controlURL></service></serviceList></device></root>`,
		// no renderer controls at all
		`<root><device><UDN>uuid:none</UDN><serviceList><service><serviceType>` + renderingControlType +
			`</serviceType><controlURL>/rcs</controlURL></service></serviceList></device></root>`,
	}
	for _, body := range rejected {
		if dev, err := ParseDeviceDescription(location, []byte(body)); err == nil {
			t.Fatalf("accepted invalid description as %+v: %s", dev, body)
		}
	}
}

// TestRound58OpenHomeCastAndControls drives Cast/Play/Pause/Stop against an
// OpenHome Playlist-only renderer. The cast inserts a cast-owned entry,
// selects it with SeekId and sends the argument-free Play of the playlist
// service, without ever clearing the user's playlist with DeleteAll.
func TestRound58OpenHomeCastAndControls(t *testing.T) {
	renderer := round58NewRenderer(t, "7")
	dev := Device{
		ID:                         "uuid:openhome-" + renderer.server.URL,
		FriendlyName:               "OpenHome Box",
		OpenHomePlaylistControlURL: renderer.server.URL + "/playlist",
	}
	ctrl := NewController(NewClient(renderer.server.Client()))
	// Keep transport-state polls out of the recorded call sequences.
	ctrl.SetPollInterval(time.Hour)
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	const (
		stream = "http://192.0.2.5/live/stream.m3u8?a=1&b=2"
		title  = `OpenHome & <Live> "中文"`
	)
	if err := ctrl.Cast(t.Context(), dev, title, stream, nil, false, nil); err != nil {
		t.Fatalf("Cast through OpenHome: %v", err)
	}
	calls := renderer.takeCalls()
	if len(calls) != 3 {
		t.Fatalf("Cast calls = %d (%+v), want Insert/SeekId/Play", len(calls), calls)
	}
	for i, want := range []string{"Insert", "SeekId", "Play"} {
		if calls[i].action != want {
			t.Fatalf("call %d action = %q, want %q", i, calls[i].action, want)
		}
		if calls[i].service != OpenHomePlaylistServiceType {
			t.Fatalf("call %d service = %q, want %q", i, calls[i].service, OpenHomePlaylistServiceType)
		}
		if !strings.Contains(calls[i].body, `<u:`+want+` xmlns:u="`+OpenHomePlaylistServiceType+`">`) {
			t.Fatalf("call %d envelope missing OpenHome action: %s", i, calls[i].body)
		}
	}
	insert := round58SOAPArgs(t, calls[0].body)
	if insert["AfterId"] != "0" || insert["Uri"] != stream {
		t.Fatalf("Insert arguments = %+v", insert)
	}
	if gotTitle, gotURL := round58DIDLEntry(t, insert["Metadata"]); gotTitle != title || gotURL != stream {
		t.Fatalf("Insert metadata = %q @ %q", gotTitle, gotURL)
	}
	if seek := round58SOAPArgs(t, calls[1].body); seek["Value"] != "7" {
		t.Fatalf("SeekId arguments = %+v, want the inserted entry ID", seek)
	}
	if play := round58SOAPArgs(t, calls[2].body); len(play) != 0 {
		t.Fatalf("Play arguments = %+v, want none", play)
	}
	if status := ctrl.Status(); status.State != CastCasting || status.DeviceID != dev.ID || status.StreamURL != stream {
		t.Fatalf("status after Cast = %+v", status)
	}

	if err := ctrl.Pause(t.Context()); err != nil {
		t.Fatalf("Pause through OpenHome: %v", err)
	}
	pause := renderer.takeCalls()
	if len(pause) != 1 || pause[0].action != "Pause" || pause[0].service != OpenHomePlaylistServiceType {
		t.Fatalf("Pause calls = %+v", pause)
	}
	if args := round58SOAPArgs(t, pause[0].body); len(args) != 0 {
		t.Fatalf("Pause arguments = %+v, want none", args)
	}

	if err := ctrl.Play(t.Context()); err != nil {
		t.Fatalf("Play through OpenHome: %v", err)
	}
	play := renderer.takeCalls()
	if len(play) != 1 || play[0].action != "Play" {
		t.Fatalf("Play calls = %+v", play)
	}
	if args := round58SOAPArgs(t, play[0].body); len(args) != 0 {
		t.Fatalf("Play arguments = %+v, want none", args)
	}

	if err := ctrl.Stop(t.Context()); err != nil {
		t.Fatalf("Stop through OpenHome: %v", err)
	}
	stop := renderer.takeCalls()
	if len(stop) != 2 || stop[0].action != "Stop" || stop[1].action != "DeleteId" {
		t.Fatalf("Stop calls = %+v, want Stop/DeleteId", stop)
	}
	for i := range stop {
		if stop[i].service != OpenHomePlaylistServiceType {
			t.Fatalf("Stop call %d service = %q", i, stop[i].service)
		}
	}
	if args := round58SOAPArgs(t, stop[0].body); len(args) != 0 {
		t.Fatalf("Stop arguments = %+v, want none", args)
	}
	if args := round58SOAPArgs(t, stop[1].body); args["Value"] != "7" {
		t.Fatalf("DeleteId arguments = %+v, want the cast-owned entry ID", args)
	}
	if status := ctrl.Status(); status.State != CastIdle {
		t.Fatalf("status after Stop = %+v", status)
	}
}

// TestRound58SetNextQueuesNextEntry verifies SetNextAVTransportURI carries the
// next URI and DIDL-Lite metadata of the queued channel.
func TestRound58SetNextQueuesNextEntry(t *testing.T) {
	renderer := round58NewRenderer(t, "1")
	dev := Device{
		ID:             "uuid:av-" + renderer.server.URL,
		FriendlyName:   "AV Renderer",
		AVTransportURL: renderer.server.URL + "/AVTransport/control",
	}
	ctrl := NewController(NewClient(renderer.server.Client()))
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	if err := ctrl.Cast(t.Context(), dev, "Now", "http://192.0.2.5/now.m3u8", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if calls := renderer.takeCalls(); len(calls) != 2 {
		t.Fatalf("Cast calls = %+v, want SetAVTransportURI/Play", calls)
	}

	const (
		nextTitle = `Next & <Show> "中文"`
		nextURL   = "http://192.0.2.5/next.m3u8?x=1&y=2"
	)
	if err := ctrl.SetNext(t.Context(), nextTitle, nextURL, nil, false, nil); err != nil {
		t.Fatalf("SetNext: %v", err)
	}
	calls := renderer.takeCalls()
	if len(calls) != 1 || calls[0].action != "SetNextAVTransportURI" {
		t.Fatalf("SetNext calls = %+v", calls)
	}
	if calls[0].service != avTransportType {
		t.Fatalf("SetNext service = %q, want %q", calls[0].service, avTransportType)
	}
	if !strings.Contains(calls[0].body, `<u:SetNextAVTransportURI xmlns:u="`+avTransportType+`">`) {
		t.Fatalf("SetNext envelope = %s", calls[0].body)
	}
	args := round58SOAPArgs(t, calls[0].body)
	if args["NextURI"] != nextURL {
		t.Fatalf("NextURI = %q, want %q", args["NextURI"], nextURL)
	}
	if gotTitle, gotURL := round58DIDLEntry(t, args["NextURIMetaData"]); gotTitle != nextTitle || gotURL != nextURL {
		t.Fatalf("NextURIMetaData = %q @ %q", gotTitle, gotURL)
	}

	// A command bound to the active cast ID is accepted.
	bound := WithExpectedCastID(t.Context(), ctrl.ActiveCastID())
	if err := ctrl.SetNext(bound, "Bound", "http://192.0.2.5/bound.m3u8", nil, false, nil); err != nil {
		t.Fatalf("SetNext bound to the active cast: %v", err)
	}
	if calls := renderer.takeCalls(); len(calls) != 1 || calls[0].action != "SetNextAVTransportURI" {
		t.Fatalf("bound SetNext calls = %+v", calls)
	}
	if status := ctrl.Status(); status.State != CastCasting {
		t.Fatalf("SetNext changed the cast status: %+v", status)
	}
}

// TestRound58SetNextRelayLifecycleAndErrors covers the error paths of SetNext
// and the LAN relay it keeps alive until the session ends or the entry is
// replaced.
func TestRound58SetNextRelayLifecycleAndErrors(t *testing.T) {
	renderer := round58NewRenderer(t, "1")
	dev := Device{
		ID:             "uuid:av-relay-" + renderer.server.URL,
		FriendlyName:   "AV Renderer",
		AVTransportURL: renderer.server.URL + "/AVTransport/control",
	}
	ctrl := NewController(NewClient(renderer.server.Client()))
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
	ctx := t.Context()

	if err := ctrl.SetNext(ctx, "No Cast", "http://example.test/none", nil, false, nil); !errors.Is(err, ErrNoActiveCast) {
		t.Fatalf("SetNext without a cast = %v, want ErrNoActiveCast", err)
	}
	if calls := renderer.takeCalls(); len(calls) != 0 {
		t.Fatalf("SetNext without a cast sent calls: %+v", calls)
	}
	if err := ctrl.Cast(ctx, dev, "Now", "http://192.0.2.5/now.m3u8", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	renderer.takeCalls()

	var relayStarts, relayStops atomic.Int32
	const relayURL = "http://192.168.1.9:9000/live/next.m3u8"
	relay := func(ctx context.Context, rawURL string, headers map[string]string) (string, func(), error) {
		relayStarts.Add(1)
		return relayURL, func() { relayStops.Add(1) }, nil
	}

	if err := ctrl.SetNext(ctx, "Enhanced", "http://example.test/next", map[string]string{"Referer": "x"}, true, relay); err != nil {
		t.Fatalf("SetNext enhanced: %v", err)
	}
	if relayStarts.Load() != 1 || relayStops.Load() != 0 {
		t.Fatalf("relay starts/stops = %d/%d, want 1/0", relayStarts.Load(), relayStops.Load())
	}
	calls := renderer.takeCalls()
	if len(calls) != 1 || calls[0].action != "SetNextAVTransportURI" {
		t.Fatalf("enhanced SetNext calls = %+v", calls)
	}
	if args := round58SOAPArgs(t, calls[0].body); args["NextURI"] != relayURL {
		t.Fatalf("NextURI = %q, want relay URL %q", args["NextURI"], relayURL)
	}

	// Headers without an enhanced relay must fail closed and send no SOAP.
	if err := ctrl.SetNext(ctx, "Headers", "http://example.test/headers", map[string]string{"Referer": "x"}, false, nil); !errors.Is(err, ErrRelayRequired) {
		t.Fatalf("headerless SetNext = %v, want ErrRelayRequired", err)
	}
	if calls := renderer.takeCalls(); len(calls) != 0 {
		t.Fatalf("rejected SetNext sent calls: %+v", calls)
	}
	if relayStops.Load() != 0 {
		t.Fatalf("rejected SetNext stopped the live relay")
	}

	// Replacing the queued entry cannot confirm where the renderer is: the
	// mock does not answer GetPositionInfo, so the queued relay is retained
	// until the session ends rather than risking a cut-off.
	if err := ctrl.SetNext(ctx, "Direct", "http://example.test/direct", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	renderer.takeCalls()
	if relayStops.Load() != 0 {
		t.Fatalf("relay stops after an unconfirmed replacement = %d, want 0", relayStops.Load())
	}

	// A mismatched cast ID is rejected even though a cast is active.
	if err := ctrl.SetNext(WithExpectedCastID(ctx, 1<<20), "Stale", "http://example.test/stale", nil, false, nil); !errors.Is(err, ErrNoActiveCast) {
		t.Fatalf("SetNext with stale cast ID = %v, want ErrNoActiveCast", err)
	}
	if calls := renderer.takeCalls(); len(calls) != 0 {
		t.Fatalf("stale SetNext sent calls: %+v", calls)
	}

	// Ending the cast stops the queued relay.
	if err := ctrl.SetNext(ctx, "Again", "http://example.test/again", nil, true, relay); err != nil {
		t.Fatal(err)
	}
	renderer.takeCalls()
	if relayStarts.Load() != 2 {
		t.Fatalf("relay starts = %d, want 2", relayStarts.Load())
	}
	if err := ctrl.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	renderer.takeCalls()
	if relayStops.Load() != 2 {
		t.Fatalf("relay stops after Stop = %d, want 2", relayStops.Load())
	}
}

// TestRound58SetNextRejectsOpenHomeOnlyDevice documents that OpenHome Playlist
// devices cannot queue a next entry through the AVTransport action.
func TestRound58SetNextRejectsOpenHomeOnlyDevice(t *testing.T) {
	renderer := round58NewRenderer(t, "3")
	dev := Device{
		ID:                         "uuid:openhome-next-" + renderer.server.URL,
		FriendlyName:               "OpenHome Box",
		OpenHomePlaylistControlURL: renderer.server.URL + "/playlist",
	}
	ctrl := NewController(NewClient(renderer.server.Client()))
	ctrl.SetPollInterval(time.Hour)
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })
	if err := ctrl.Cast(t.Context(), dev, "Now", "http://192.0.2.5/now.m3u8", nil, false, nil); err != nil {
		t.Fatal(err)
	}
	renderer.takeCalls()
	err := ctrl.SetNext(t.Context(), "Next", "http://192.0.2.5/next.m3u8", nil, false, nil)
	if err == nil || !strings.Contains(err.Error(), "不支持") {
		t.Fatalf("SetNext on OpenHome-only device = %v, want an unsupported error", err)
	}
	if calls := renderer.takeCalls(); len(calls) != 0 {
		t.Fatalf("OpenHome SetNext sent calls: %+v", calls)
	}
}

func round58StartReceiver(t *testing.T, receiver *Receiver) string {
	t.Helper()
	if receiver.ListenAddr == "" {
		receiver.ListenAddr = "127.0.0.1:0"
	}
	receiver.DisableSSDP = true
	addr, err := receiver.Start(context.Background())
	if err != nil {
		t.Fatalf("Receiver.Start: %v", err)
	}
	t.Cleanup(func() {
		if err := receiver.Stop(); err != nil {
			t.Errorf("Receiver.Stop: %v", err)
		}
	})
	return addr
}

func round58Upload(t *testing.T, base, query string, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+base+mediaUploadPath+query, body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /media/upload: %v", err)
	}
	return resp
}

func round58UploadJSON(t *testing.T, resp *http.Response) mediaUploadResponse {
	t.Helper()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("upload status = %d, want 201: %s", resp.StatusCode, raw)
	}
	if contentType := resp.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "application/json") {
		t.Fatalf("upload Content-Type = %q", contentType)
	}
	var payload mediaUploadResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	return payload
}

func round58ReceiverDir(t *testing.T, receiver *Receiver) string {
	t.Helper()
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	if receiver.run == nil {
		t.Fatal("receiver is not running")
	}
	return receiver.run.mediaDir
}

// TestRound58ReceiverMediaUploadPlayback covers the local-media push: upload,
// callback, LAN URL serving, and Range seeking.
func TestRound58ReceiverMediaUploadPlayback(t *testing.T) {
	events := make(chan ReceivedMedia, 4)
	receiver := &Receiver{
		FriendlyName:   "Push TV",
		ListenAddr:     "127.0.0.1:0",
		DisableSSDP:    true,
		MaxUploadBytes: 64,
		OnReceive:      func(media ReceivedMedia) { events <- media },
	}
	addr := round58StartReceiver(t, receiver)

	content := []byte("0123456789abcdef")
	title := `本地 & <视频> "直播"`
	resp := round58Upload(t, addr, "?title="+url.QueryEscape(title)+"&ext=.mp4", bytes.NewReader(content))
	payload := round58UploadJSON(t, resp)
	if payload.Bytes != int64(len(content)) || payload.Title != title {
		t.Fatalf("upload payload = %+v", payload)
	}
	if !strings.HasPrefix(payload.URL, "http://127.0.0.1:") || !strings.Contains(payload.URL, mediaServePrefix) {
		t.Fatalf("upload URL = %q, want a LAN /media/<token> URL", payload.URL)
	}

	event := receive(t, events)
	if event.Action != "Play" || event.URL != payload.URL || event.Title != title || event.MediaGen == 0 {
		t.Fatalf("media callback = %+v", event)
	}

	download, err := http.Get(payload.URL)
	if err != nil {
		t.Fatalf("GET pushed media: %v", err)
	}
	defer download.Body.Close()
	body, err := io.ReadAll(download.Body)
	if err != nil {
		t.Fatalf("read pushed media: %v", err)
	}
	if download.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("GET pushed media = %d %q", download.StatusCode, body)
	}
	if contentType := download.Header.Get("Content-Type"); contentType != "video/mp4" {
		t.Fatalf("Content-Type = %q, want video/mp4", contentType)
	}
	if acceptRanges := download.Header.Get("Accept-Ranges"); acceptRanges != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", acceptRanges)
	}

	rangeReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, payload.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	rangeReq.Header.Set("Range", "bytes=2-5")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatalf("range GET: %v", err)
	}
	defer rangeResp.Body.Close()
	rangeBody, err := io.ReadAll(rangeResp.Body)
	if err != nil {
		t.Fatalf("read range response: %v", err)
	}
	if rangeResp.StatusCode != http.StatusPartialContent || string(rangeBody) != "2345" ||
		rangeResp.Header.Get("Content-Range") != "bytes 2-5/16" {
		t.Fatalf("range response = %d %q (%s)", rangeResp.StatusCode, rangeBody, rangeResp.Header.Get("Content-Range"))
	}

	headReq, err := http.NewRequestWithContext(t.Context(), http.MethodHead, payload.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	headResp, err := http.DefaultClient.Do(headReq)
	if err != nil {
		t.Fatalf("HEAD pushed media: %v", err)
	}
	defer headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK || headResp.ContentLength != int64(len(content)) {
		t.Fatalf("HEAD pushed media = %d, length %d", headResp.StatusCode, headResp.ContentLength)
	}

	for _, missing := range []string{"/media/", "/media/unknown-token"} {
		missingResp, err := http.Get("http://" + addr + missing)
		if err != nil {
			t.Fatalf("GET %s: %v", missing, err)
		}
		missingResp.Body.Close()
		if missingResp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", missing, missingResp.StatusCode)
		}
	}
}

// TestRound58ReceiverMediaUploadLimits rejects oversized uploads, unsupported
// extensions, empty bodies and wrong methods.
func TestRound58ReceiverMediaUploadLimits(t *testing.T) {
	receiver := &Receiver{
		FriendlyName:   "Push TV",
		ListenAddr:     "127.0.0.1:0",
		DisableSSDP:    true,
		MaxUploadBytes: 8,
	}
	addr := round58StartReceiver(t, receiver)

	oversized := round58Upload(t, addr, "?title=big", bytes.NewReader(bytes.Repeat([]byte("x"), 64)))
	oversized.Body.Close()
	if oversized.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("known-length oversized upload = %d, want 413", oversized.StatusCode)
	}

	// A chunked body has no Content-Length; MaxBytesReader must still cap it.
	chunked := round58Upload(t, addr, "?title=big", io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("x"), 64))))
	chunked.Body.Close()
	if chunked.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked oversized upload = %d, want 413", chunked.StatusCode)
	}

	unsupported := round58Upload(t, addr, "?ext=.exe", bytes.NewReader([]byte("payload")))
	unsupported.Body.Close()
	if unsupported.StatusCode != http.StatusBadRequest {
		t.Fatalf("unsupported extension = %d, want 400", unsupported.StatusCode)
	}

	empty := round58Upload(t, addr, "?ext=.mp4", bytes.NewReader(nil))
	empty.Body.Close()
	if empty.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty upload = %d, want 400", empty.StatusCode)
	}

	getUpload, err := http.Get("http://" + addr + mediaUploadPath)
	if err != nil {
		t.Fatal(err)
	}
	getUpload.Body.Close()
	if getUpload.StatusCode != http.StatusMethodNotAllowed || getUpload.Header.Get("Allow") != http.MethodPost {
		t.Fatalf("GET %s = %d (Allow %q)", mediaUploadPath, getUpload.StatusCode, getUpload.Header.Get("Allow"))
	}

	entries, err := os.ReadDir(round58ReceiverDir(t, receiver))
	if err != nil {
		t.Fatalf("read media dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("rejected uploads left %d files behind", len(entries))
	}
}

// TestRound58ReceiverMediaUploadCleanup verifies a new push replaces the old
// file and URL, and Stop removes the private temp directory.
func TestRound58ReceiverMediaUploadCleanup(t *testing.T) {
	events := make(chan ReceivedMedia, 4)
	receiver := &Receiver{
		FriendlyName: "Push TV",
		ListenAddr:   "127.0.0.1:0",
		DisableSSDP:  true,
		OnReceive:    func(media ReceivedMedia) { events <- media },
	}
	addr := round58StartReceiver(t, receiver)
	dir := round58ReceiverDir(t, receiver)
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("media dir = %v, %v; want a 0700 directory", info, err)
	}

	first := round58UploadJSON(t, round58Upload(t, addr, "?title=First&ext=.mkv", bytes.NewReader([]byte("first-video"))))
	receive(t, events)
	second := round58UploadJSON(t, round58Upload(t, addr, "?title=Second&ext=.ts", bytes.NewReader([]byte("second-video"))))
	receive(t, events)
	if first.URL == second.URL || first.Title != "First" || second.Title != "Second" {
		t.Fatalf("uploads = %+v / %+v", first, second)
	}

	stale, err := http.Get(first.URL)
	if err != nil {
		t.Fatalf("GET replaced media: %v", err)
	}
	stale.Body.Close()
	if stale.StatusCode != http.StatusNotFound {
		t.Fatalf("replaced media URL = %d, want 404", stale.StatusCode)
	}

	current, err := http.Get(second.URL)
	if err != nil {
		t.Fatalf("GET current media: %v", err)
	}
	body, err := io.ReadAll(current.Body)
	current.Body.Close()
	if err != nil || current.StatusCode != http.StatusOK || string(body) != "second-video" {
		t.Fatalf("current media = %d %q, %v", current.StatusCode, body, err)
	}
	if contentType := current.Header.Get("Content-Type"); contentType != "video/mp2t" {
		t.Fatalf("current media Content-Type = %q, want video/mp2t", contentType)
	}

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("media dir after replacement has %d entries, %v; want 1", len(entries), err)
	}

	if err := receiver.Stop(); err != nil {
		t.Fatalf("Receiver.Stop: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("media dir still exists after Stop: %v", err)
	}
}
