package dlna

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// round58cOpenHome is a strict OpenHome Playlist:1 renderer stub. It rejects
// DeleteAll as well as Play/Pause/Stop carrying arguments, records every SOAP
// action, and can be configured to fail one action or report a fixed
// transport state.
type round58cOpenHome struct {
	t              *testing.T
	server         *httptest.Server
	transportState string
	nextID         uint64

	mu         sync.Mutex
	calls      []round58Call
	failAction string
}

func round58cNewOpenHome(t *testing.T, transportState string) *round58cOpenHome {
	t.Helper()
	r := &round58cOpenHome{t: t, transportState: transportState, nextID: 7}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(io.LimitReader(req.Body, maxXMLSize))
		if err != nil {
			t.Errorf("read SOAP body: %v", err)
			return
		}
		service, action, _ := strings.Cut(strings.Trim(req.Header.Get("SOAPAction"), `"`), "#")
		message, err := decodeSOAP(body)
		if err != nil {
			t.Errorf("decode SOAP envelope: %v\n%s", err, body)
			writeSOAPFault(w, 402, "Invalid Args")
			return
		}
		args, err := decodeArguments(message.Inner)
		if err != nil {
			t.Errorf("decode SOAP arguments: %v\n%s", err, body)
			writeSOAPFault(w, 402, "Invalid Args")
			return
		}
		r.mu.Lock()
		r.calls = append(r.calls, round58Call{service: service, action: action, body: string(body)})
		failAction := r.failAction
		state := r.transportState
		id := r.nextID
		r.mu.Unlock()
		respond := func(inner string) {
			writeXML(w, http.StatusOK, soapEnvelope(`<u:`+action+`Response xmlns:u="`+escapeXML(service)+`">`+inner+`</u:`+action+`Response>`))
		}
		if service != OpenHomePlaylistServiceType {
			writeSOAPFault(w, 501, "Invalid Action")
			return
		}
		switch action {
		case "DeleteAll":
			// Casts must never erase the user's own playlist.
			writeSOAPFault(w, 402, "DeleteAll is forbidden")
		case failAction:
			writeSOAPFault(w, 501, "Action Failed")
		case "Insert":
			if args["AfterId"] == "" || args["Uri"] == "" || args["Metadata"] == "" {
				writeSOAPFault(w, 402, "Invalid Args")
				return
			}
			respond("<NewId>" + strconv.FormatUint(id, 10) + "</NewId>")
		case "SeekId", "DeleteId":
			if strings.TrimSpace(args["Value"]) == "" {
				writeSOAPFault(w, 402, "Invalid Args")
				return
			}
			respond("")
		case "Play", "Pause", "Stop":
			if len(args) != 0 {
				writeSOAPFault(w, 402, action+" takes no arguments")
				return
			}
			respond("")
		case "TransportState":
			respond("<Value>" + escapeXML(state) + "</Value>")
		default:
			writeSOAPFault(w, 501, "Invalid Action")
		}
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *round58cOpenHome) takeCalls() []round58Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	calls := r.calls
	r.calls = nil
	return calls
}

func (r *round58cOpenHome) hasAction(action string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, call := range r.calls {
		if call.action == action {
			return true
		}
	}
	return false
}

func (r *round58cOpenHome) setFailAction(action string) {
	r.mu.Lock()
	r.failAction = action
	r.mu.Unlock()
}

func (r *round58cOpenHome) device() Device {
	return Device{
		ID:                         "uuid:codex-openhome-" + r.server.URL,
		FriendlyName:               "Codex OpenHome",
		OpenHomePlaylistControlURL: r.server.URL + "/playlist",
	}
}

func round58cActions(calls []round58Call) []string {
	actions := make([]string, 0, len(calls))
	for _, call := range calls {
		actions = append(actions, call.action)
	}
	return actions
}

func round58cFind(calls []round58Call, action string) []round58Call {
	var found []round58Call
	for _, call := range calls {
		if call.action == action {
			found = append(found, call)
		}
	}
	return found
}

// TestRound58CodexOpenHomeCastUsesInsertSeekPlay verifies an OpenHome cast
// inserts a cast-owned playlist entry, selects it with SeekId and sends the
// argument-free Play, never calling DeleteAll.
func TestRound58CodexOpenHomeCastUsesInsertSeekPlay(t *testing.T) {
	renderer := round58cNewOpenHome(t, "Playing")
	ctrl := NewController(NewClient(renderer.server.Client()))
	ctrl.SetPollInterval(time.Hour)
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	const (
		stream = "http://192.0.2.5/oh-live.m3u8?a=1&b=2"
		title  = `OpenHome & <Live> "中文"`
	)
	if err := ctrl.Cast(t.Context(), renderer.device(), title, stream, nil, false, nil); err != nil {
		t.Fatalf("Cast through OpenHome: %v", err)
	}
	calls := renderer.takeCalls()
	if got, want := fmt.Sprint(round58cActions(calls)), "[Insert SeekId Play]"; got != want {
		t.Fatalf("Cast actions = %s, want %s", got, want)
	}
	if deleteAll := round58cFind(calls, "DeleteAll"); len(deleteAll) != 0 {
		t.Fatalf("Cast sent DeleteAll: %+v", deleteAll)
	}
	insert := round58SOAPArgs(t, calls[0].body)
	if insert["AfterId"] != "0" || insert["Uri"] != stream {
		t.Fatalf("Insert arguments = %+v", insert)
	}
	if gotTitle, gotURL := round58DIDLEntry(t, insert["Metadata"]); gotTitle != title || gotURL != stream {
		t.Fatalf("Insert metadata = %q @ %q", gotTitle, gotURL)
	}
	if seek := round58SOAPArgs(t, calls[1].body); seek["Value"] != "7" {
		t.Fatalf("SeekId arguments = %+v, want Value 7", seek)
	}
	if play := round58SOAPArgs(t, calls[2].body); len(play) != 0 {
		t.Fatalf("Play arguments = %+v, want none", play)
	}
	if status := ctrl.Status(); status.State != CastCasting || status.DeviceID != renderer.device().ID {
		t.Fatalf("status after Cast = %+v", status)
	}
}

// TestRound58CodexOpenHomeCastFailureRemovesOwnEntry verifies a cast that fails
// after Insert deletes only its own playlist entry, never the whole playlist.
func TestRound58CodexOpenHomeCastFailureRemovesOwnEntry(t *testing.T) {
	renderer := round58cNewOpenHome(t, "Stopped")
	renderer.setFailAction("Play")
	ctrl := NewController(NewClient(renderer.server.Client()))
	ctrl.SetPollInterval(time.Hour)
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	err := ctrl.Cast(t.Context(), renderer.device(), "Broken", "http://192.0.2.5/broken.m3u8", nil, false, nil)
	if err == nil {
		t.Fatal("Cast with a failing Play succeeded")
	}
	calls := renderer.takeCalls()
	if deleteAll := round58cFind(calls, "DeleteAll"); len(deleteAll) != 0 {
		t.Fatalf("failed Cast sent DeleteAll: %+v", deleteAll)
	}
	deletes := round58cFind(calls, "DeleteId")
	if len(deletes) != 1 {
		t.Fatalf("failed Cast DeleteId calls = %d (%v), want 1", len(deletes), round58cActions(calls))
	}
	if args := round58SOAPArgs(t, deletes[0].body); args["Value"] != "7" {
		t.Fatalf("DeleteId arguments = %+v, want the inserted entry ID", args)
	}
	for _, action := range []string{"Play", "Pause", "Stop"} {
		for _, call := range round58cFind(calls, action) {
			if args := round58SOAPArgs(t, call.body); len(args) != 0 {
				t.Fatalf("%s arguments = %+v, want none", action, args)
			}
		}
	}
	if status := ctrl.Status(); status.State != CastIdle {
		t.Fatalf("status after failed Cast = %+v", status)
	}
	if id := ctrl.ActiveCastID(); id != 0 {
		t.Fatalf("active cast ID after failed Cast = %d, want 0", id)
	}
}

// TestRound58CodexCanceledSetNextReleasesGate proves a SetNext whose relay
// startup blocks is released by the caller's cancellation and does not strand
// the command gate for later commands.
func TestRound58CodexCanceledSetNextReleasesGate(t *testing.T) {
	renderer := round58cNewAVRenderer(t)
	ctrl := NewController(NewClient(renderer.server.Client()))
	ctrl.SetPollInterval(time.Hour)
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	if err := ctrl.Cast(t.Context(), renderer.device(), "Now", "http://192.0.2.5/now.m3u8", nil, false, nil); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	renderer.takeCalls()

	relayStarted := make(chan struct{})
	relay := func(ctx context.Context, rawURL string, headers map[string]string) (string, func(), error) {
		close(relayStarted)
		<-ctx.Done()
		return "", nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- ctrl.SetNext(ctx, "Blocked", "http://example.test/blocked.m3u8", nil, true, relay)
	}()
	receive(t, relayStarted)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled SetNext = %v, want a cancellation error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled SetNext hung on the blocked relay startup and stranded the command gate")
	}
	if calls := renderer.takeCalls(); len(calls) != 0 {
		t.Fatalf("canceled SetNext sent SOAP calls: %+v", calls)
	}

	// A later command must acquire the command gate immediately.
	commandCtx, commandCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer commandCancel()
	if err := ctrl.Play(commandCtx); err != nil {
		t.Fatalf("Play after canceled SetNext: %v", err)
	}
	if calls := renderer.takeCalls(); len(calls) != 1 || calls[0].action != "Play" {
		t.Fatalf("Play calls = %+v", calls)
	}
}

// round58cAVRenderer is an AVTransport renderer stub that reports a
// test-controlled current track URI for GetPositionInfo, so tests can simulate
// the renderer advancing from one queued entry to the next.
type round58cAVRenderer struct {
	server *httptest.Server

	mu               sync.Mutex
	calls            []round58Call
	current          string
	advanceOnSetNext string
	// positionURI, when set, is reported as TrackURI by GetPositionInfo
	// instead of the current track, simulating renderers that cannot report
	// what they are playing (an empty URI or "NOT_IMPLEMENTED").
	positionURI *string
}

func round58cNewAVRenderer(t *testing.T) *round58cAVRenderer {
	t.Helper()
	r := &round58cAVRenderer{}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(io.LimitReader(req.Body, maxXMLSize))
		if err != nil {
			t.Errorf("read SOAP body: %v", err)
			return
		}
		service, action, _ := strings.Cut(strings.Trim(req.Header.Get("SOAPAction"), `"`), "#")
		message, err := decodeSOAP(body)
		if err != nil {
			t.Errorf("decode SOAP envelope: %v\n%s", err, body)
			writeSOAPFault(w, 402, "Invalid Args")
			return
		}
		if _, err := decodeArguments(message.Inner); err != nil {
			t.Errorf("decode SOAP arguments: %v\n%s", err, body)
			writeSOAPFault(w, 402, "Invalid Args")
			return
		}
		r.mu.Lock()
		r.calls = append(r.calls, round58Call{service: service, action: action, body: string(body)})
		if action == "SetNextAVTransportURI" && r.advanceOnSetNext != "" {
			// Simulate a renderer that advances from the queued entry to
			// playback while the SetNextAVTransportURI call is in flight,
			// after any pre-call GetPositionInfo probe has already returned.
			r.current = r.advanceOnSetNext
		}
		current := r.current
		if r.positionURI != nil {
			current = *r.positionURI
		}
		r.mu.Unlock()
		inner := ""
		if action == "GetPositionInfo" {
			inner = "<Track>1</Track><TrackDuration>00:10:00</TrackDuration>" +
				"<TrackURI>" + escapeXML(current) + "</TrackURI><RelTime>00:00:00</RelTime>"
		}
		writeXML(w, http.StatusOK, soapEnvelope(`<u:`+action+`Response xmlns:u="`+escapeXML(service)+`">`+inner+`</u:`+action+`Response>`))
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *round58cAVRenderer) takeCalls() []round58Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	calls := r.calls
	r.calls = nil
	return calls
}

func (r *round58cAVRenderer) setCurrent(uri string) {
	r.mu.Lock()
	r.current = uri
	r.mu.Unlock()
}

func (r *round58cAVRenderer) setAdvanceOnSetNext(uri string) {
	r.mu.Lock()
	r.advanceOnSetNext = uri
	r.mu.Unlock()
}

// setPositionURI makes GetPositionInfo report uri instead of the current
// track, including an empty string or "NOT_IMPLEMENTED".
func (r *round58cAVRenderer) setPositionURI(uri string) {
	r.mu.Lock()
	r.positionURI = &uri
	r.mu.Unlock()
}

func (r *round58cAVRenderer) device() Device {
	return Device{
		ID:             "uuid:codex-av-" + r.server.URL,
		FriendlyName:   "Codex AV",
		AVTransportURL: r.server.URL + "/avt",
	}
}

// TestRound58CodexQueuedCastSurvivesThirdSetNext reproduces the three-cast
// queue: after the renderer advances from relay #1 to queued relay #2, a
// SetNext for relay #3 must not close relay #2 because the renderer is playing
// it, while relay #1 may be retired.
func TestRound58CodexQueuedCastSurvivesThirdSetNext(t *testing.T) {
	renderer := round58cNewAVRenderer(t)
	ctrl := NewController(NewClient(renderer.server.Client()))
	ctrl.SetPollInterval(time.Hour)
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	var stops [4]atomic.Int32
	relay := func(index int) RelayFunc {
		return func(ctx context.Context, rawURL string, headers map[string]string) (string, func(), error) {
			return fmt.Sprintf("http://192.0.2.8%d:9000/relay.m3u8", index), func() { stops[index].Add(1) }, nil
		}
	}
	relayURL := func(index int) string {
		return fmt.Sprintf("http://192.0.2.8%d:9000/relay.m3u8", index)
	}

	if err := ctrl.Cast(t.Context(), renderer.device(), "One", "http://example.test/one.m3u8", nil, true, relay(1)); err != nil {
		t.Fatalf("Cast #1: %v", err)
	}
	if err := ctrl.SetNext(t.Context(), "Two", "http://example.test/two.m3u8", nil, true, relay(2)); err != nil {
		t.Fatalf("SetNext #2: %v", err)
	}
	// The renderer advances to the queued relay #2.
	renderer.setCurrent(relayURL(2))
	renderer.takeCalls()

	if err := ctrl.SetNext(t.Context(), "Three", "http://example.test/three.m3u8", nil, true, relay(3)); err != nil {
		t.Fatalf("SetNext #3: %v", err)
	}
	if got := stops[2].Load(); got != 0 {
		t.Fatalf("SetNext #3 closed relay #2 while the renderer was playing it (%d stops)", got)
	}
	if got := stops[1].Load(); got != 1 {
		t.Fatalf("relay #1 was confirmed left but stopped %d times, want 1", got)
	}
	calls := renderer.takeCalls()
	if len(calls) == 0 || calls[0].action != "GetPositionInfo" {
		t.Fatalf("SetNext #3 calls = %v, want a GetPositionInfo probe first", round58cActions(calls))
	}
	next := round58cFind(calls, "SetNextAVTransportURI")
	if len(next) != 1 {
		t.Fatalf("SetNext #3 calls = %v, want one SetNextAVTransportURI", round58cActions(calls))
	}
	if args := round58SOAPArgs(t, next[0].body); args["NextURI"] != relayURL(3) {
		t.Fatalf("NextURI = %q, want %q", args["NextURI"], relayURL(3))
	}

	// Ending the cast closes the promoted relay #2 and the queued relay #3.
	if err := ctrl.Stop(t.Context()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := stops[1].Load(); got != 1 {
		t.Fatalf("relay #1 stops after Stop = %d, want 1", got)
	}
	if got := stops[2].Load(); got != 1 {
		t.Fatalf("relay #2 stops after Stop = %d, want 1", got)
	}
	if got := stops[3].Load(); got != 1 {
		t.Fatalf("relay #3 stops after Stop = %d, want 1", got)
	}
}

// TestRound58CodexOpenHomeExternalStopRetiresSession proves the external-stop
// monitor polls an OpenHome renderer's TransportState and retires the session
// locally when the renderer reports Stopped.
func TestRound58CodexOpenHomeExternalStopRetiresSession(t *testing.T) {
	renderer := round58cNewOpenHome(t, "Stopped")
	ctrl := NewController(NewClient(renderer.server.Client()))
	ctrl.SetPollInterval(10 * time.Millisecond)
	external := make(chan uint64, 4)
	ctrl.SetOnExternalStop(func(castID uint64) { external <- castID })
	var relayStops atomic.Int32
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	dev := renderer.device()
	if err := ctrl.Cast(t.Context(), dev, "Externally Stopped", "http://192.0.2.5/oh-stop.m3u8", nil, true,
		func(context.Context, string, map[string]string) (string, func(), error) {
			return "http://192.0.2.70:9000/oh-relay.m3u8", func() { relayStops.Add(1) }, nil
		}); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	castID := ctrl.ActiveCastID()
	if castID == 0 {
		t.Fatal("active cast ID is zero")
	}

	if status := round56WaitStatus(t, ctrl, CastIdle); status != (CastStatus{State: CastIdle}) {
		t.Fatalf("status after external OpenHome stop = %+v", status)
	}
	if id := receive(t, external); id != castID {
		t.Fatalf("OnExternalStop cast ID = %d, want %d", id, castID)
	}
	if got := relayStops.Load(); got != 1 {
		t.Fatalf("relay stopped %d times, want 1", got)
	}
	if ctrl.ActiveCastID() != 0 {
		t.Fatal("session stayed active after external OpenHome stop")
	}
	calls := renderer.takeCalls()
	polls := 0
	for _, call := range calls {
		switch call.action {
		case "TransportState":
			polls++
		case "DeleteAll":
			t.Fatalf("cast sent DeleteAll")
		case "Stop":
			t.Fatalf("external teardown sent SOAP Stop to a stopped renderer")
		}
	}
	if polls < 2 {
		t.Fatalf("TransportState polls = %d, want at least 2", polls)
	}

	// The device claim was released: a fresh controller can cast immediately.
	other := NewController(NewClient(renderer.server.Client()))
	other.SetPollInterval(time.Hour)
	t.Cleanup(func() { _ = other.Stop(context.Background()) })
	if err := other.Cast(t.Context(), dev, "Again", "http://192.0.2.5/again.m3u8", nil, false, nil); err != nil {
		t.Fatalf("cast after external OpenHome stop: %v", err)
	}
}

// round58cGet serves a pushed media URL and returns its status and body.
func round58cGet(t *testing.T, mediaURL string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(mediaURL)
	if err != nil {
		t.Fatalf("GET %s: %v", mediaURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", mediaURL, err)
	}
	return resp.StatusCode, body
}

// TestRound58CodexConcurrentUploadsAnnounceLiveMedia proves upload publication
// is serialized with the playback notification: while the first upload's
// callback is still running, a second finished upload cannot unlink the first
// file, and the callbacks announce the uploads in replacement order.
func TestRound58CodexConcurrentUploadsAnnounceLiveMedia(t *testing.T) {
	var (
		urlsMu sync.Mutex
		urls   []string
	)
	firstCallback := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFirst()

	receiver := &Receiver{
		FriendlyName: "Upload Order TV",
		ListenAddr:   "127.0.0.1:0",
		DisableSSDP:  true,
		OnReceive: func(media ReceivedMedia) {
			urlsMu.Lock()
			urls = append(urls, media.URL)
			first := len(urls) == 1
			urlsMu.Unlock()
			if first {
				close(firstCallback)
				<-release
			}
		},
	}
	addr := round58aStartReceiver(t, receiver)
	run := round58aRun(t, receiver)

	post := func(query string, content []byte, done chan<- mediaUploadResponse) {
		resp, err := http.Post("http://"+addr+mediaUploadPath+query, "application/octet-stream", bytes.NewReader(content))
		if err != nil {
			done <- mediaUploadResponse{}
			return
		}
		defer resp.Body.Close()
		var payload mediaUploadResponse
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			done <- mediaUploadResponse{}
			return
		}
		done <- payload
	}

	firstDone := make(chan mediaUploadResponse, 1)
	go post("?title=First&ext=.mp4", []byte("first-video"), firstDone)
	receive(t, firstCallback)
	urlsMu.Lock()
	firstURL := urls[0]
	urlsMu.Unlock()
	if status, body := round58cGet(t, firstURL); status != http.StatusOK || string(body) != "first-video" {
		t.Fatalf("first media while its callback runs = %d %q", status, body)
	}

	secondDone := make(chan mediaUploadResponse, 1)
	go post("?title=Second&ext=.mp4", []byte("second-video"), secondDone)

	// Wait until the second upload has written and moved its file into place,
	// or until the first file has already been unlinked (the buggy ordering),
	// then give the second upload time to reach publication.
	firstToken := firstURL[strings.LastIndex(firstURL, "/")+1:]
	firstFile := firstToken + ".mp4"
	round58aWaitFor(t, func() bool {
		entries, err := os.ReadDir(run.mediaDir)
		if err != nil {
			return false
		}
		finals := 0
		firstExists := false
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "upload-") {
				continue
			}
			finals++
			if entry.Name() == firstFile {
				firstExists = true
			}
		}
		return finals >= 2 || !firstExists
	}, "the second upload to reach publication")
	time.Sleep(100 * time.Millisecond)

	// The first callback is still blocked; the second upload must not have
	// replaced and unlinked the first file yet.
	if status, body := round58cGet(t, firstURL); status != http.StatusOK || string(body) != "first-video" {
		t.Fatalf("first media after a later upload finished writing = %d %q", status, body)
	}

	releaseFirst()
	first := receive(t, firstDone)
	second := receive(t, secondDone)
	if first.URL != firstURL || first.URL == "" || second.URL == "" || first.URL == second.URL {
		t.Fatalf("upload responses = %+v / %+v (first callback URL %q)", first, second, firstURL)
	}
	if status, body := round58cGet(t, second.URL); status != http.StatusOK || string(body) != "second-video" {
		t.Fatalf("second media = %d %q", status, body)
	}
	if status, _ := round58cGet(t, first.URL); status != http.StatusNotFound {
		t.Fatalf("replaced media URL = %d, want 404", status)
	}
	urlsMu.Lock()
	announced := append([]string(nil), urls...)
	urlsMu.Unlock()
	if len(announced) != 2 || announced[0] != first.URL || announced[1] != second.URL {
		t.Fatalf("announced URLs = %v, want [%s %s]", announced, first.URL, second.URL)
	}
}

// TestRound58CodexStalledDownloadTimesOut proves a peer that stops reading a
// pushed file is dropped by the rolling write deadline instead of pinning the
// handler and the file descriptor, while the file itself stays available.
func TestRound58CodexStalledDownloadTimesOut(t *testing.T) {
	receiver := &Receiver{
		FriendlyName:        "Stalled Download TV",
		ListenAddr:          "127.0.0.1:0",
		DisableSSDP:         true,
		downloadIdleTimeout: 500 * time.Millisecond,
	}
	addr := round58aStartReceiver(t, receiver)

	content := bytes.Repeat([]byte{0x5a}, 8<<20)
	payload := round58UploadJSON(t, round58Upload(t, addr, "?title=Big&ext=.mp4", bytes.NewReader(content)))
	parsed, err := url.Parse(payload.URL)
	if err != nil {
		t.Fatalf("parse media URL: %v", err)
	}

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial receiver: %v", err)
	}
	defer conn.Close()
	if tcp, ok := conn.(*net.TCPConn); ok {
		// Keep the receive window small so the server blocks quickly.
		_ = tcp.SetReadBuffer(4096)
	}
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", parsed.RequestURI(), addr); err != nil {
		t.Fatalf("write GET: %v", err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("read response headers: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.ContentLength != int64(len(content)) {
		t.Fatalf("download response = %d, length %d", response.StatusCode, response.ContentLength)
	}

	// Stop reading: the server's writes fill the socket buffers and its
	// rolling idle deadline must abort the transfer.
	time.Sleep(1500 * time.Millisecond)
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	received, _ := io.Copy(io.Discard, reader)
	if received >= int64(len(content)) {
		t.Fatalf("stalled download delivered all %d bytes; the write deadline never fired", received)
	}

	// Aborting the transfer must not remove or invalidate the pushed file.
	if status, body := round58cGet(t, payload.URL); status != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("pushed media after aborted download = %d (%d bytes)", status, len(body))
	}
}

// TestRound58CodexMidCallAdvanceKeepsQueuedRelay reproduces a renderer that
// advances from the first queued entry into playback while the SetNext for the
// following entry is in flight, after the pre-call probe returned. The relay
// backing the entry the renderer just switched to must be promoted, never
// closed; only the relay the renderer left may be released.
func TestRound58CodexMidCallAdvanceKeepsQueuedRelay(t *testing.T) {
	renderer := round58cNewAVRenderer(t)
	ctrl := NewController(NewClient(renderer.server.Client()))
	ctrl.SetPollInterval(time.Hour)
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	var stops [4]atomic.Int32
	relay := func(index int) RelayFunc {
		return func(ctx context.Context, rawURL string, headers map[string]string) (string, func(), error) {
			return fmt.Sprintf("http://192.0.2.9%d:9000/relay.m3u8", index), func() { stops[index].Add(1) }, nil
		}
	}
	relayURL := func(index int) string {
		return fmt.Sprintf("http://192.0.2.9%d:9000/relay.m3u8", index)
	}

	if err := ctrl.Cast(t.Context(), renderer.device(), "One", "http://example.test/one.m3u8", nil, true, relay(1)); err != nil {
		t.Fatalf("Cast #1: %v", err)
	}
	if err := ctrl.SetNext(t.Context(), "Two", "http://example.test/two.m3u8", nil, true, relay(2)); err != nil {
		t.Fatalf("SetNext #2: %v", err)
	}
	// The renderer is still playing relay #1 when SetNext #3 starts, so the
	// pre-call probe sees no advance; it switches to relay #2 while the
	// SetNextAVTransportURI for relay #3 is being handled.
	renderer.setCurrent(relayURL(1))
	renderer.setAdvanceOnSetNext(relayURL(2))
	renderer.takeCalls()

	if err := ctrl.SetNext(t.Context(), "Three", "http://example.test/three.m3u8", nil, true, relay(3)); err != nil {
		t.Fatalf("SetNext #3: %v", err)
	}
	if got := stops[2].Load(); got != 0 {
		t.Fatalf("SetNext #3 closed relay #2 although the renderer advanced to it mid-call (%d stops)", got)
	}
	if got := stops[1].Load(); got != 1 {
		t.Fatalf("relay #1 was left by the renderer but stopped %d times, want 1", got)
	}
	calls := renderer.takeCalls()
	if got, want := fmt.Sprint(round58cActions(calls)), "[GetPositionInfo SetNextAVTransportURI GetPositionInfo]"; got != want {
		t.Fatalf("SetNext #3 actions = %s, want %s (a probe before and after the queue call)", got, want)
	}
	next := round58cFind(calls, "SetNextAVTransportURI")
	if args := round58SOAPArgs(t, next[0].body); args["NextURI"] != relayURL(3) {
		t.Fatalf("NextURI = %q, want %q", args["NextURI"], relayURL(3))
	}

	// Ending the cast releases the promoted relay #2 and the queued relay #3.
	if err := ctrl.Stop(t.Context()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := stops[2].Load(); got != 1 {
		t.Fatalf("relay #2 stops after Stop = %d, want 1", got)
	}
	if got := stops[3].Load(); got != 1 {
		t.Fatalf("relay #3 stops after Stop = %d, want 1", got)
	}
}

// TestRound58CodexOpenHomeRejectedInsertKeepsPlayback verifies a cast whose
// OpenHome Insert is rejected leaves the renderer alone: nothing was inserted,
// so the failure cleanup must send neither DeleteId nor Stop, which would
// interrupt the track the user is already playing.
func TestRound58CodexOpenHomeRejectedInsertKeepsPlayback(t *testing.T) {
	renderer := round58cNewOpenHome(t, "Playing")
	renderer.setFailAction("Insert")
	ctrl := NewController(NewClient(renderer.server.Client()))
	ctrl.SetPollInterval(time.Hour)
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	err := ctrl.Cast(t.Context(), renderer.device(), "Rejected", "http://192.0.2.5/rejected.m3u8", nil, false, nil)
	if err == nil {
		t.Fatal("Cast with a rejected Insert succeeded")
	}
	calls := renderer.takeCalls()
	if got, want := fmt.Sprint(round58cActions(calls)), "[Insert]"; got != want {
		t.Fatalf("failed Cast actions = %s, want %s (no Stop, no DeleteId)", got, want)
	}
	if status := ctrl.Status(); status.State != CastIdle {
		t.Fatalf("status after rejected Insert = %+v", status)
	}
	if id := ctrl.ActiveCastID(); id != 0 {
		t.Fatalf("active cast ID after rejected Insert = %d, want 0", id)
	}
}

// TestRound58CodexOpenHomeExternalStopDeletesEntry verifies the monitor's
// external-stop teardown removes the cast-owned OpenHome playlist entry, so the
// renderer's playlist does not retain an entry pointing at a dead local relay.
func TestRound58CodexOpenHomeExternalStopDeletesEntry(t *testing.T) {
	renderer := round58cNewOpenHome(t, "Stopped")
	ctrl := NewController(NewClient(renderer.server.Client()))
	ctrl.SetPollInterval(10 * time.Millisecond)
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	if err := ctrl.Cast(t.Context(), renderer.device(), "External", "http://192.0.2.5/oh-external.m3u8", nil, false, nil); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	if status := round56WaitStatus(t, ctrl, CastIdle); status != (CastStatus{State: CastIdle}) {
		t.Fatalf("status after external OpenHome stop = %+v", status)
	}
	round58aWaitFor(t, func() bool { return renderer.hasAction("DeleteId") }, "the external-stop teardown to delete the cast-owned entry")
	calls := renderer.takeCalls()
	deletes := round58cFind(calls, "DeleteId")
	if len(deletes) != 1 {
		t.Fatalf("DeleteId calls = %d (%v), want exactly 1", len(deletes), round58cActions(calls))
	}
	if args := round58SOAPArgs(t, deletes[0].body); args["Value"] != "7" {
		t.Fatalf("DeleteId arguments = %+v, want the cast-owned entry ID 7", args)
	}
	for _, action := range []string{"Stop", "DeleteAll"} {
		if got := round58cFind(calls, action); len(got) != 0 {
			t.Fatalf("external teardown sent %s: %+v", action, got)
		}
	}
}

// TestRound58CodexUnreportableTrackKeepsQueuedRelay reproduces a renderer that
// answers the post-SetNext GetPositionInfo probe without a usable TrackURI: an
// empty value, "NOT_IMPLEMENTED", or its lower-case spelling. Such a reply
// cannot prove the renderer left the superseded queued relay, so that relay
// must be retained (and released only when the session ends), not closed by
// the queue replacement.
func TestRound58CodexUnreportableTrackKeepsQueuedRelay(t *testing.T) {
	for _, report := range []string{"", "NOT_IMPLEMENTED", "not_implemented"} {
		t.Run("track="+report, func(t *testing.T) {
			renderer := round58cNewAVRenderer(t)
			ctrl := NewController(NewClient(renderer.server.Client()))
			ctrl.SetPollInterval(time.Hour)
			t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

			var stops [4]atomic.Int32
			relay := func(index int) RelayFunc {
				return func(ctx context.Context, rawURL string, headers map[string]string) (string, func(), error) {
					return fmt.Sprintf("http://192.0.2.7%d:9000/relay.m3u8", index), func() { stops[index].Add(1) }, nil
				}
			}

			if err := ctrl.Cast(t.Context(), renderer.device(), "One", "http://example.test/one.m3u8", nil, true, relay(1)); err != nil {
				t.Fatalf("Cast #1: %v", err)
			}
			if err := ctrl.SetNext(t.Context(), "Two", "http://example.test/two.m3u8", nil, true, relay(2)); err != nil {
				t.Fatalf("SetNext #2: %v", err)
			}
			// From now on the renderer cannot report its current track.
			renderer.setPositionURI(report)
			renderer.takeCalls()

			if err := ctrl.SetNext(t.Context(), "Three", "http://example.test/three.m3u8", nil, true, relay(3)); err != nil {
				t.Fatalf("SetNext #3: %v", err)
			}
			if got := stops[2].Load(); got != 0 {
				t.Fatalf("SetNext #3 closed relay #2 although the probe reported %q (%d stops)", report, got)
			}
			calls := renderer.takeCalls()
			if got, want := fmt.Sprint(round58cActions(calls)), "[GetPositionInfo SetNextAVTransportURI GetPositionInfo]"; got != want {
				t.Fatalf("SetNext #3 actions = %s, want %s", got, want)
			}

			// The retained relay is still owned by the session and closes once.
			if err := ctrl.Stop(t.Context()); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			for _, index := range []int{1, 2, 3} {
				if got := stops[index].Load(); got != 1 {
					t.Fatalf("relay #%d stops after Stop = %d, want 1", index, got)
				}
			}
		})
	}
}
