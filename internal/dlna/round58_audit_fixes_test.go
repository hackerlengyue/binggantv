package dlna

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func round58aStartReceiver(t *testing.T, receiver *Receiver) string {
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

func round58aRun(t *testing.T, receiver *Receiver) *receiverRun {
	t.Helper()
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	if receiver.run == nil {
		t.Fatal("receiver is not running")
	}
	return receiver.run
}

func round58aWaitFor(t *testing.T, condition func() bool, description string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

// TestRound58AuditUploadConcurrencyCap proves a third simultaneous upload is
// rejected with 429 while two upload slots are held.
func TestRound58AuditUploadConcurrencyCap(t *testing.T) {
	receiver := &Receiver{
		FriendlyName:       "Upload Cap TV",
		ListenAddr:         "127.0.0.1:0",
		DisableSSDP:        true,
		uploadIdleTimeout:  5 * time.Second,
		uploadTotalTimeout: 30 * time.Second,
	}
	addr := round58aStartReceiver(t, receiver)
	run := round58aRun(t, receiver)

	var stalls []*io.PipeWriter
	var uploads sync.WaitGroup
	statuses := make(chan int, maxConcurrentUploads)
	for range maxConcurrentUploads {
		body, writer := io.Pipe()
		stalls = append(stalls, writer)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			"http://"+addr+mediaUploadPath+"?ext=.mp4", body)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		uploads.Go(func() {
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				statuses <- -1
				return
			}
			defer resp.Body.Close()
			_, _ = io.Copy(io.Discard, resp.Body)
			statuses <- resp.StatusCode
		})
		// Feed one byte so the handler is inside its body copy, not just at
		// the request head.
		go func(writer *io.PipeWriter) { _, _ = writer.Write([]byte("x")) }(writer)
	}
	round58aWaitFor(t, func() bool { return len(run.uploadSem) == maxConcurrentUploads },
		"both upload slots to be held")

	third, err := http.Post("http://"+addr+mediaUploadPath+"?ext=.mp4",
		"application/octet-stream", bytes.NewReader([]byte("third")))
	if err != nil {
		t.Fatalf("third POST /media/upload: %v", err)
	}
	thirdRaw, _ := io.ReadAll(third.Body)
	third.Body.Close()
	if third.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("third concurrent upload = %d (%q), want 429", third.StatusCode, thirdRaw)
	}
	if got := third.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("429 response X-Content-Type-Options = %q, want nosniff", got)
	}

	// Finish the two stalled uploads normally so Stop has nothing to abort.
	for _, writer := range stalls {
		_ = writer.Close()
	}
	uploads.Wait()
	close(statuses)
	for status := range statuses {
		if status != http.StatusCreated {
			t.Fatalf("concurrent upload status = %d, want 201", status)
		}
	}
}

// TestRound58AuditUploadIdleDeadline proves a sender that stops mid-body is
// dropped by the rolling idle read deadline and leaves no temp file behind.
func TestRound58AuditUploadIdleDeadline(t *testing.T) {
	receiver := &Receiver{
		FriendlyName:       "Idle Deadline TV",
		ListenAddr:         "127.0.0.1:0",
		DisableSSDP:        true,
		uploadIdleTimeout:  150 * time.Millisecond,
		uploadTotalTimeout: 30 * time.Second,
	}
	addr := round58aStartReceiver(t, receiver)
	run := round58aRun(t, receiver)

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial receiver: %v", err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "POST %s?ext=.mp4 HTTP/1.1\r\nHost: %s\r\nContent-Length: 100000\r\n\r\npartial",
		mediaUploadPath, addr); err != nil {
		t.Fatalf("write partial upload: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read stalled upload response: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestTimeout {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("stalled upload = %d %q, want 408", resp.StatusCode, raw)
	}
	round58aWaitFor(t, func() bool { return len(run.uploadSem) == 0 }, "upload slot release")

	entries, err := os.ReadDir(run.mediaDir)
	if err != nil {
		t.Fatalf("read media dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("timed-out upload left %d files behind", len(entries))
	}
}

// TestRound58AuditStopDuringUpload proves Stop tears down a mid-flight upload
// without deadlocking, deletes the media directory, and never fires onReceive.
func TestRound58AuditStopDuringUpload(t *testing.T) {
	var callbacks atomic.Int32
	receiver := &Receiver{
		FriendlyName:       "Stop During Upload TV",
		ListenAddr:         "127.0.0.1:0",
		DisableSSDP:        true,
		uploadIdleTimeout:  2 * time.Second,
		uploadTotalTimeout: 30 * time.Second,
		OnReceive:          func(ReceivedMedia) { callbacks.Add(1) },
	}
	addr, err := receiver.Start(context.Background())
	if err != nil {
		t.Fatalf("Receiver.Start: %v", err)
	}
	run := round58aRun(t, receiver)
	mediaDir := run.mediaDir

	body, writer := io.Pipe()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"http://"+addr+mediaUploadPath+"?ext=.mp4", body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	requestDone := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		requestDone <- err
	}()
	go func() { _, _ = writer.Write([]byte("first chunk")) }()
	round58aWaitFor(t, func() bool { return len(run.uploadSem) == 1 }, "upload handler to start")

	stopDone := make(chan error, 1)
	go func() { stopDone <- receiver.Stop() }()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop during upload: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Receiver.Stop hung with an upload in flight")
	}
	if got := callbacks.Load(); got != 0 {
		t.Fatalf("onReceive fired %d times for an upload aborted by Stop", got)
	}
	_ = writer.Close()
	select {
	case <-requestDone:
	case <-time.After(5 * time.Second):
		t.Fatal("upload request did not finish after Stop")
	}
	if _, err := os.Stat(mediaDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("media dir still exists after Stop during upload: %v", err)
	}
}

type round58aRoundTripper func(*http.Request) (*http.Response, error)

func (f round58aRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// TestRound58AuditDirectLANClientBypassesProxy proves the default UPnP HTTP
// client never consults proxy environment variables while an explicit
// Client.HTTPClient override still wins.
func TestRound58AuditDirectLANClientBypassesProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("https_proxy", "http://127.0.0.1:1")

	transport, ok := directLANClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("directLANClient.Transport = %T, want *http.Transport", directLANClient.Transport)
	}
	if transport.Proxy != nil {
		t.Fatal("directLANClient must not consult proxy environment variables")
	}
	if transport.MaxIdleConnsPerHost != 16 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want 16", transport.MaxIdleConnsPerHost)
	}
	if transport.DialContext == nil {
		t.Fatal("directLANClient must dial with its own bounded DialContext")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == descriptionPath {
			_, _ = w.Write([]byte(`<root><device><UDN>uuid:direct-lan</UDN><friendlyName>Direct LAN</friendlyName>` +
				`<serviceList><service><serviceType>` + avTransportType + `</serviceType>` +
				`<controlURL>/control</controlURL></service></serviceList></device></root>`))
			return
		}
		writeXML(w, http.StatusOK, []byte(`<Envelope><Body><PlayResponse/></Body></Envelope>`))
	}))
	defer server.Close()

	if _, err := fetchDescription(t.Context(), directLANClient, server.URL+descriptionPath); err != nil {
		t.Fatalf("description fetch through the direct LAN client: %v", err)
	}
	if err := NewClient(nil).Play(t.Context(), server.URL+"/control"); err != nil {
		t.Fatalf("SOAP through the direct LAN client: %v", err)
	}

	var overrideUsed atomic.Bool
	override := &http.Client{Transport: round58aRoundTripper(func(req *http.Request) (*http.Response, error) {
		overrideUsed.Store(true)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/xml; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader(`<Envelope><Body><PlayResponse/></Body></Envelope>`)),
			Request:    req,
		}, nil
	})}
	if err := NewClient(override).Play(t.Context(), "http://192.0.2.99/control"); err != nil {
		t.Fatalf("SOAP through an explicit HTTPClient override: %v", err)
	}
	if !overrideUsed.Load() {
		t.Fatal("explicit Client.HTTPClient override was ignored")
	}
}

// TestRound58AuditDiscoveryErrorsSurface proves a failed SSDP bind and a
// socket that cannot send any M-SEARCH both return errors instead of an empty
// successful scan.
func TestRound58AuditDiscoveryErrorsSurface(t *testing.T) {
	original := listenDiscoverySocket
	t.Cleanup(func() { listenDiscoverySocket = original })

	bindErr := errors.New("ssdp bind boom")
	listenDiscoverySocket = func() (*net.UDPConn, error) { return nil, bindErr }
	devices, err := discoverAt(t.Context(), nil, 500*time.Millisecond, "127.0.0.1:1900", nil)
	if !errors.Is(err, bindErr) {
		t.Fatalf("discoverAt bind failure = %v, want %v", err, bindErr)
	}
	if len(devices) != 0 {
		t.Fatalf("bind failure returned devices: %+v", devices)
	}

	listenDiscoverySocket = func() (*net.UDPConn, error) {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		// A closed socket makes every WriteToUDP fail, like a broken route.
		_ = conn.Close()
		return conn, nil
	}
	devices, err = discoverAt(t.Context(), nil, 500*time.Millisecond, "127.0.0.1:1900", nil)
	if err == nil {
		t.Fatalf("zero sent M-SEARCH packets returned an empty successful scan: %+v", devices)
	}
	if len(devices) != 0 {
		t.Fatalf("send failure returned devices: %+v", devices)
	}

	listenDiscoverySocket = original
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen UDP: %v", err)
	}
	target := conn.LocalAddr().(*net.UDPAddr)
	_ = conn.Close()
	sent, sendErr := sendMSearch(conn, target, 1, nil)
	if sent != 0 || sendErr == nil {
		t.Fatalf("sendMSearch on a closed socket = (%d, %v), want (0, non-nil)", sent, sendErr)
	}
}
